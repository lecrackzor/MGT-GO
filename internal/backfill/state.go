package backfill

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// record is the outcome of one ticker-day recovery, kept so a pass is not
// repeated and so a missing day is visible instead of silent.
type record struct {
	Source      string `json:"source"`
	ArchiveDate string `json:"archive_date,omitempty"`
	Scalars     int    `json:"scalars"`
	Ladders     int    `json:"ladders"`
	LadderBytes int64  `json:"ladder_bytes,omitempty"`
	// Capped records that the ladder write for this ticker-day stopped at the
	// per-day byte cap, so the day was recovered only in part. It is persisted
	// so a truncated recovery stays distinguishable from a complete one after
	// the pass ends and the ledger is read back.
	Capped  bool      `json:"ladder_capped,omitempty"`
	At      time.Time `json:"at"`
	Skipped bool      `json:"skipped,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	// Attempts, LastError and LastAttempt mark a ticker-day that was attempted
	// and did not settle: a rate limit, a not-yet-published archive, an unknown
	// date, or a recovery that produced no rows. They are persisted so such a
	// day is recognisable as "attempted and failing" after a restart instead of
	// looking like one that was never tried. They do not settle the day: the
	// next pass still retries it.
	Attempts    int        `json:"attempts,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
}

// recordStatus is the single answer to "can this ticker-day be trusted?".
type recordStatus string

const (
	// statusComplete: the archive recovered the day in full.
	statusComplete recordStatus = "complete"
	// statusCapped: the day is settled but truncated at the per-day cap.
	statusCapped recordStatus = "capped"
	// statusUnsettled: the day was attempted and is still failing. It remains
	// retryable, unlike the other states.
	statusUnsettled recordStatus = "unsettled"
	// statusSkipped: the archive moved past this session, so the day is
	// permanently unrecoverable, not merely incomplete.
	statusSkipped recordStatus = "skipped"
)

// status derives the one-field answer a reader needs, so nobody has to combine
// Skipped, Capped, LastError and Source by hand. It is computed, never stored:
// the persisted "status" JSON field is written from this method on every save,
// so it cannot drift from the fields it summarises.
func (r record) status() recordStatus {
	switch {
	case r.Skipped:
		return statusSkipped
	case r.LastError != "":
		// A failed attempt wins over Capped: an incomplete-and-failing day is
		// first an unfinished one.
		return statusUnsettled
	case r.Capped:
		return statusCapped
	default:
		return statusComplete
	}
}

// settled reports whether a pass may stop looking at this ticker-day. Only an
// unsettled day is retried; every other state is final.
func (r record) settled() bool {
	return r.status() != statusUnsettled
}

// MarshalJSON writes the derived status alongside the stored fields, so a
// reader of the ledger JSON gets the one-field answer without a second source
// of truth. Unmarshal ignores the field and recomputes it on the next save.
func (r record) MarshalJSON() ([]byte, error) {
	type plain record
	return json.Marshal(struct {
		plain
		Status string `json:"status"`
	}{plain: plain(r), Status: string(r.status())})
}

type stateFile struct {
	Dates map[string]map[string]record `json:"dates"`
	// Majors records the outcome of the historical-majors fill per
	// "date|ticker", so a settled session is not re-requested. It is separate
	// from Dates because the levels are an independent source with its own
	// failure modes: a session can be fully archived and still have no levels.
	Majors map[string]majorsRecord `json:"majors,omitempty"`
}

// majorsRecord is the last majors fill for one ticker-day.
type majorsRecord struct {
	// Reason is "complete" (nothing left to fill), "partial" (the feed only
	// covered part of the session) or "unavailable" (the feed no longer
	// serves it). Any of them settles the day: the feed only shrinks, so a
	// second attempt can only return less.
	Reason  string    `json:"reason"`
	Pending int       `json:"pending,omitempty"`
	At      time.Time `json:"at"`
}

// stateStore is the on-disk coverage ledger. It lives next to the day folders
// so moving the data folder moves the ledger with it.
type stateStore struct {
	mu   sync.Mutex
	path string
	data stateFile
	// saveMu serializes the whole marshal-write-rename so two saves cannot
	// interleave, share a temp file, or rename out of order. It is separate
	// from mu so a writer's disk I/O does not block readers of the in-memory
	// ledger.
	saveMu sync.Mutex
}

func newStateStore(path string) *stateStore {
	store := &stateStore{path: path, data: stateFile{Dates: map[string]map[string]record{}, Majors: map[string]majorsRecord{}}}
	// Sweep leftover temp files from a previous process killed mid-save. Each
	// save writes a unique "*.tmp" sibling and renames it into place; a kill
	// between write and rename leaves that file behind forever otherwise.
	removeOrphanTemps(path)
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return store
	}
	var loaded stateFile
	if json.Unmarshal(raw, &loaded) == nil && loaded.Dates != nil {
		if loaded.Majors == nil {
			loaded.Majors = map[string]majorsRecord{}
		}
		store.data = loaded
		return store
	}
	// The file exists but could not be parsed. Falling back to an empty ledger
	// is silent data loss: every settled ticker looks unrecovered and is
	// downloaded again. Make it loud so a torn or corrupt ledger is visible.
	log.Printf("[backfill] warning: ledger %s exists but could not be parsed; starting with an empty ledger, settled tickers will be re-downloaded", path)
	return store
}

func (s *stateStore) record(date, ticker string) (record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	byTicker, ok := s.data.Dates[date]
	if !ok {
		return record{}, false
	}
	rec, ok := byTicker[ticker]
	return rec, ok
}

func (s *stateStore) set(date, ticker string, rec record) {
	s.mu.Lock()
	byTicker, ok := s.data.Dates[date]
	if !ok {
		byTicker = make(map[string]record)
		s.data.Dates[date] = byTicker
	}
	byTicker[ticker] = rec
	s.mu.Unlock()
	s.save()
}

// attempt marks a ticker-day as attempted and failing, without settling it.
// The day keeps its previous counters (a re-attempt of an already capped day
// still reads as capped once it succeeds) and stays retryable: callers consult
// settled(), which is false for the resulting record. A settled record is never
// turned back into an unsettled one — the write paths settle explicitly — so
// this only ever adds attempt evidence.
func (s *stateStore) attempt(date, ticker, reason string) {
	s.mu.Lock()
	byTicker, ok := s.data.Dates[date]
	if !ok {
		byTicker = make(map[string]record)
		s.data.Dates[date] = byTicker
	}
	rec := byTicker[ticker]
	if _, exists := byTicker[ticker]; exists && rec.settled() {
		s.mu.Unlock()
		return
	}
	rec.Attempts++
	rec.LastError = reason
	now := time.Now()
	rec.LastAttempt = &now
	if rec.Source == "" {
		rec.Source = "eod"
	}
	byTicker[ticker] = rec
	s.mu.Unlock()
	s.save()
}

// settled reports whether this ticker-day is final and must not be retried. A
// day with no record at all is not settled either: it is simply untried, which
// the same retry path covers.
func (s *stateStore) settled(date, ticker string) bool {
	rec, ok := s.record(date, ticker)
	return ok && rec.settled()
}

func majorsKey(date, ticker string) string {
	return date + "|" + ticker
}

// majorsState returns the recorded outcome for one ticker-day, if any.
func (s *stateStore) majorsState(date, ticker string) (majorsRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.data.Majors[majorsKey(date, ticker)]
	return rec, ok
}

// setMajorsState records that a ticker-day needs no further majors request.
func (s *stateStore) setMajorsState(date, ticker string, rec majorsRecord) {
	s.mu.Lock()
	if s.data.Majors == nil {
		s.data.Majors = map[string]majorsRecord{}
	}
	s.data.Majors[majorsKey(date, ticker)] = rec
	s.mu.Unlock()
	s.save()
}

// forgetMajorsState drops a record so the next sweep looks at the day again.
// Used when a fill failed transiently and must not be treated as settled.
func (s *stateStore) forgetMajorsState(date, ticker string) {
	s.mu.Lock()
	delete(s.data.Majors, majorsKey(date, ticker))
	s.mu.Unlock()
	s.save()
}

// renameFile is os.Rename, swapped in tests to force a stale-rename failure
// deterministically instead of racing a real filesystem.
var renameFile = os.Rename

// removeOrphanTemps deletes "*.tmp" siblings a killed save left behind. The
// pattern matches exactly the files save creates (base + ".*.tmp"), so it never
// touches the ledger or an unrelated sibling.
func removeOrphanTemps(path string) {
	matches, err := filepath.Glob(path + ".*.tmp")
	if err != nil {
		return
	}
	for _, match := range matches {
		_ = os.Remove(match)
	}
}

// save writes the ledger atomically and keeps the newest 45 sessions.
//
// The whole marshal-write-rename runs under saveMu with a unique temp file.
// Holding only the data lock for the marshal let two saves write the same
// path+".tmp" and rename out of order, so a stale snapshot could land on disk
// or a torn one could be read back as an empty ledger.
func (s *stateStore) save() {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	// The window is the union of both maps' dates: a majors record can exist
	// for a session the archive ledger has no entry for, and pruning on the
	// archive dates alone would delete it right after it was written.
	seen := make(map[string]bool, len(s.data.Dates)+len(s.data.Majors))
	for date := range s.data.Dates {
		seen[date] = true
	}
	for key := range s.data.Majors {
		if i := strings.IndexByte(key, '|'); i > 0 {
			seen[key[:i]] = true
		}
	}
	dates := make([]string, 0, len(seen))
	for date := range seen {
		dates = append(dates, date)
	}
	sort.Strings(dates)
	kept := make(map[string]bool, len(dates))
	for len(dates) > 45 {
		kept[dates[0]] = false
		delete(seen, dates[0])
		dates = dates[1:]
	}
	for _, date := range dates {
		kept[date] = true
	}
	for date := range s.data.Dates {
		if !kept[date] {
			delete(s.data.Dates, date)
		}
	}
	for key := range s.data.Majors {
		if i := strings.IndexByte(key, '|'); i <= 0 || !kept[key[:i]] {
			delete(s.data.Majors, key)
		}
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	s.mu.Unlock()
	if err != nil {
		// Marshal failures are a programming error, not a transient disk fault;
		// surface them rather than reporting a save that never happened.
		s.warn("could not be saved", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		s.warn("could not be saved", err)
		return
	}
	// A unique temp file per save means a concurrent save can never write into
	// or rename the file this one is about to move into place.
	temp, err := os.CreateTemp(filepath.Dir(s.path), filepath.Base(s.path)+".*.tmp")
	if err != nil {
		s.warn("could not be saved", err)
		return
	}
	tempName := temp.Name()
	if _, err := temp.Write(raw); err != nil {
		temp.Close()
		_ = os.Remove(tempName)
		s.warn("could not be saved", err)
		return
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempName)
		s.warn("could not be saved", err)
		return
	}
	// A transient rename failure (an antivirus lock, a brief Windows sharing
	// violation while a reader has the file open) must not throw the snapshot
	// away: silently dropping it leaves an older ledger on disk, which reads
	// back as "settled days were never recovered". Retry a few times with a
	// short backoff, then give up loudly and remove the temp so it is not left
	// as an orphan.
	if err := s.renameIntoPlace(tempName); err != nil {
		_ = os.Remove(tempName)
		s.warn("could not be saved", err)
	}
}

// renameIntoPlace renames temp onto the ledger path, retrying a few times with
// a short backoff. It returns the last error if every attempt fails.
func (s *stateStore) renameIntoPlace(tempName string) error {
	const attempts = 5
	delay := time.Millisecond
	var err error
	for i := 0; i < attempts; i++ {
		if err = renameFile(tempName, s.path); err == nil {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	return err
}

// warn logs a save failure with the store's path, so a snapshot that did not
// land on disk is visible instead of silently reported as saved.
func (s *stateStore) warn(message string, err error) {
	log.Printf("[backfill] warning: ledger %s %s: %v", s.path, message, err)
}
