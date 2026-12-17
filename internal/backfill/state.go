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
	// Pending marks a record that holds partial progress from an interrupted
	// pass. It keeps the day visibly unsettled until a complete pass settles it.
	Pending bool `json:"pending,omitempty"`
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
	case r.Pending || r.LastError != "":
		// A failed or partially written day wins over Capped: an
		// incomplete-and-failing day is first an unfinished one.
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
	// dirty covers the window between an in-memory mutation and its successful
	// save. reload must not lose a mutation that is still waiting to land.
	dirty    bool
	revision uint64
	// epoch increments after every successful save so a reload that raced a
	// save cannot replace the newer in-memory state with its stale read.
	epoch uint64
	// unsaved keeps the ordered field-level mutations made since the last
	// successful save, per record. save replays them over the fresh disk
	// snapshot so a stale full in-memory record cannot overwrite fields another
	// process wrote.
	unsaved map[dirtyEntry][]stateMutation
	// saveMu serializes the whole marshal-write-rename so two saves cannot
	// interleave, share a temp file, or rename out of order. It is separate
	// from mu so a writer's disk I/O does not block readers of the in-memory
	// ledger.
	saveMu sync.Mutex
}

type dirtyEntry struct {
	major  bool
	date   string
	ticker string
}

type mutationKind uint8

const (
	mutationSetRecord mutationKind = iota
	mutationAttempt
	mutationProgress
	mutationCapped
	mutationSetMajors
	mutationForgetMajors
)

// stateMutation is one field-level change made in memory since the last save.
// The mutators append one and save replays them over the fresh disk snapshot,
// so a field written by another process survives this store's overlay instead
// of being overwritten by a stale whole-record copy.
type stateMutation struct {
	kind        mutationKind
	date        string
	ticker      string
	rec         record
	majors      majorsRecord
	reason      string
	scalars     int
	ladders     int
	ladderBytes int64
	at          time.Time
}

// markDirtyLocked records an in-memory mutation of one record. The caller holds s.mu.
func (s *stateStore) markDirtyLocked(entry dirtyEntry, mutation stateMutation) {
	s.revision++
	s.dirty = true
	if s.unsaved == nil {
		s.unsaved = make(map[dirtyEntry][]stateMutation)
	}
	s.unsaved[entry] = append(s.unsaved[entry], mutation)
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

// reload replaces the in-memory ledger with the on-disk one. A second process
// can settle ticker-days, and the GUI's cached store must see that before its
// next pass; otherwise it re-downloads a day the other process already wrote.
// A missing or malformed file leaves the current state untouched.
func (s *stateStore) reload() {
	s.mu.Lock()
	if s.dirty {
		s.mu.Unlock()
		// save() merges the pending records over the disk snapshot and
		// persists them; if it fails we stay visibly dirty and return.
		s.save()
		s.mu.Lock()
		if s.dirty {
			s.mu.Unlock()
			return
		}
	}
	revision := s.revision
	epoch := s.epoch
	s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil || len(raw) == 0 {
		return
	}
	var loaded stateFile
	if json.Unmarshal(raw, &loaded) != nil || loaded.Dates == nil {
		return
	}
	if loaded.Majors == nil {
		loaded.Majors = map[string]majorsRecord{}
	}
	s.mu.Lock()
	// A local mutation or a completed save raced our read; the in-memory
	// state is newer than this snapshot, so keep it and re-read next time.
	if s.dirty || s.revision != revision || s.epoch != epoch {
		s.mu.Unlock()
		return
	}
	s.data = loaded
	s.mu.Unlock()
}

// mergeUnsavedLocked replays this store's pending field-level mutations over a
// fresh disk snapshot. The caller holds s.mu.
func (s *stateStore) mergeUnsavedLocked(loaded *stateFile) {
	if loaded.Dates == nil {
		loaded.Dates = map[string]map[string]record{}
	}
	if loaded.Majors == nil {
		loaded.Majors = map[string]majorsRecord{}
	}
	for entry, mutations := range s.unsaved {
		for _, m := range mutations {
			applyStateMutation(loaded, entry, m)
		}
	}
}

// applyStateMutation replays one pending mutation on a snapshot loaded from
// disk. It mirrors the in-memory mutators' guards (a settled record is never
// made unsettled by attempt/progress/capped), so a settlement another process
// wrote is not reverted by this store's stale view of the same record.
func applyStateMutation(loaded *stateFile, entry dirtyEntry, m stateMutation) {
	switch m.kind {
	case mutationSetMajors, mutationForgetMajors:
		if loaded.Majors == nil {
			loaded.Majors = map[string]majorsRecord{}
		}
		key := majorsKey(m.date, m.ticker)
		if m.kind == mutationSetMajors {
			loaded.Majors[key] = m.majors
		} else {
			delete(loaded.Majors, key)
		}
		return
	}
	if entry.major {
		return
	}
	byTicker := loaded.Dates[m.date]
	rec := record{}
	exists := false
	if byTicker != nil {
		rec, exists = byTicker[m.ticker]
	}
	switch m.kind {
	case mutationSetRecord:
		rec = m.rec
		exists = true
	case mutationAttempt:
		if exists && rec.settled() {
			return
		}
		rec.Attempts++
		rec.LastError = m.reason
		at := m.at
		rec.LastAttempt = &at
		if rec.Source == "" {
			rec.Source = "eod"
		}
		exists = true
	case mutationProgress:
		if exists && rec.settled() {
			return
		}
		if rec.Source == "" {
			rec.Source = "eod"
		}
		rec.Scalars += m.scalars
		rec.Ladders += m.ladders
		rec.LadderBytes += m.ladderBytes
		rec.Pending = true
		rec.At = m.at
		exists = true
	case mutationCapped:
		if !exists || rec.settled() {
			return
		}
		rec.Capped = true
	default:
		return
	}
	if byTicker == nil {
		byTicker = map[string]record{}
		loaded.Dates[m.date] = byTicker
	}
	byTicker[m.ticker] = rec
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
	s.markDirtyLocked(dirtyEntry{date: date, ticker: ticker}, stateMutation{
		kind:   mutationSetRecord,
		date:   date,
		ticker: ticker,
		rec:    rec,
	})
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
	// Pending stays set when this attempt follows committed partial progress;
	// the counters still describe rows on disk. It is cleared only by a fresh
	// settled record.
	now := time.Now()
	rec.LastAttempt = &now
	if rec.Source == "" {
		rec.Source = "eod"
	}
	byTicker[ticker] = rec
	s.markDirtyLocked(dirtyEntry{date: date, ticker: ticker}, stateMutation{
		kind:   mutationAttempt,
		date:   date,
		ticker: ticker,
		reason: reason,
		at:     now,
	})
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

// progress records rows already committed by a pass that did not finish. The
// next attempt adds them to its own counts, so a resumed recovery's ledger row
// describes the whole day rather than only the last attempt. It deliberately
// does not touch Attempts or LastError: attempt() owns those fields.
func (s *stateStore) progress(date, ticker string, scalars, ladders int, ladderBytes int64) {
	if scalars == 0 && ladders == 0 && ladderBytes == 0 {
		return
	}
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
	if rec.Source == "" {
		rec.Source = "eod"
	}
	now := time.Now()
	rec.Scalars += scalars
	rec.Ladders += ladders
	rec.LadderBytes += ladderBytes
	rec.Pending = true
	rec.At = now
	byTicker[ticker] = rec
	s.markDirtyLocked(dirtyEntry{date: date, ticker: ticker}, stateMutation{
		kind:        mutationProgress,
		date:        date,
		ticker:      ticker,
		scalars:     scalars,
		ladders:     ladders,
		ladderBytes: ladderBytes,
		at:          now,
	})
	s.mu.Unlock()
	s.save()
}

func (s *stateStore) markCapped(date, ticker string) {
	s.mu.Lock()
	if byTicker, ok := s.data.Dates[date]; ok {
		if rec, ok := byTicker[ticker]; ok && !rec.settled() {
			rec.Capped = true
			byTicker[ticker] = rec
			s.markDirtyLocked(dirtyEntry{date: date, ticker: ticker}, stateMutation{
				kind:   mutationCapped,
				date:   date,
				ticker: ticker,
			})
		}
	}
	s.mu.Unlock()
	s.save()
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
	s.markDirtyLocked(dirtyEntry{major: true, date: date, ticker: ticker}, stateMutation{
		kind:   mutationSetMajors,
		date:   date,
		ticker: ticker,
		majors: rec,
	})
	s.mu.Unlock()
	s.save()
}

// forgetMajorsState drops a record so the next sweep looks at the day again.
// Used when a fill failed transiently and must not be treated as settled.
func (s *stateStore) forgetMajorsState(date, ticker string) {
	s.mu.Lock()
	delete(s.data.Majors, majorsKey(date, ticker))
	s.markDirtyLocked(dirtyEntry{major: true, date: date, ticker: ticker}, stateMutation{
		kind:   mutationForgetMajors,
		date:   date,
		ticker: ticker,
	})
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
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := filepath.Base(path) + "."
	cutoff := time.Now().Add(-time.Hour)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".tmp") {
			continue
		}
		match := filepath.Join(dir, name)
		if info, err := os.Stat(match); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(match)
		}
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

	// Serialize the read-merge-rename across processes. The archive pass lock
	// covers recovery, but an intraday fill/forget can save outside it; without
	// this lock two processes can each read the same old ledger and rename their
	// stale snapshots over each other, losing a settlement.
	lock, err := acquireProcessLockBlocking(s.path + ".lock")
	if err != nil {
		s.warn("could not lock ledger for save", err)
		return
	}
	defer lock.Release()

	// Start from the latest valid disk snapshot and overlay this store's unsaved
	// records/deletions, so a save cannot discard a settlement another process
	// wrote since this store last reloaded.
	var disk stateFile
	haveDisk := false
	rawDisk, readErr := os.ReadFile(s.path)
	switch {
	case readErr == nil:
		if len(rawDisk) == 0 {
			// An existing empty ledger is torn, not absent. Overwriting it with
			// this process's snapshot would delete another process's records.
			s.warn("ledger is empty; refusing to overwrite it", nil)
			return
		}
		var loaded stateFile
		if json.Unmarshal(rawDisk, &loaded) != nil || loaded.Dates == nil {
			s.warn("ledger could not be parsed; refusing to overwrite it", nil)
			return
		}
		if loaded.Majors == nil {
			loaded.Majors = map[string]majorsRecord{}
		}
		disk = loaded
		haveDisk = true
	case !os.IsNotExist(readErr):
		// A transient read error (for example a Windows sharing violation) is
		// not "no ledger"; writing now would erase another process's state.
		s.warn("could not read ledger for save", readErr)
		return
	}

	s.mu.Lock()
	revision := s.revision
	snapshot := stateFile{
		Dates:  map[string]map[string]record{},
		Majors: map[string]majorsRecord{},
	}
	if haveDisk {
		snapshot = disk
		s.mergeUnsavedLocked(&snapshot)
	} else {
		// Deep-copy the maps so pruning a failed snapshot cannot mutate s.data.
		for date, byTicker := range s.data.Dates {
			cp := make(map[string]record, len(byTicker))
			for ticker, rec := range byTicker {
				cp[ticker] = rec
			}
			snapshot.Dates[date] = cp
		}
		for key, rec := range s.data.Majors {
			snapshot.Majors[key] = rec
		}
	}
	// The window is the union of both maps' dates: a majors record can exist
	// for a session the archive ledger has no entry for, and pruning on the
	// archive dates alone would delete it right after it was written.
	seen := make(map[string]bool, len(snapshot.Dates)+len(snapshot.Majors))
	for date := range snapshot.Dates {
		seen[date] = true
	}
	for key := range snapshot.Majors {
		if i := strings.IndexByte(key, '|'); i > 0 {
			seen[key[:i]] = true
		}
	}
	dates := make([]string, 0, len(seen))
	for date := range seen {
		dates = append(dates, date)
	}
	sort.Strings(dates)
	for len(dates) > 45 {
		seen[dates[0]] = false
		delete(snapshot.Dates, dates[0])
		dates = dates[1:]
	}
	for key := range snapshot.Majors {
		if i := strings.IndexByte(key, '|'); i <= 0 || !seen[key[:i]] {
			delete(snapshot.Majors, key)
		}
	}
	raw, err := json.MarshalIndent(snapshot, "", "  ")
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
	if err := temp.Sync(); err != nil {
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
		return
	}
	s.mu.Lock()
	s.epoch++
	if s.revision == revision {
		s.dirty = false
		s.unsaved = nil
		// The merged/pruned snapshot is now on disk; make memory match it.
		s.data = snapshot
	}
	s.mu.Unlock()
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
	if err != nil {
		log.Printf("[backfill] warning: ledger %s %s: %v", s.path, message, err)
		return
	}
	log.Printf("[backfill] warning: ledger %s %s", s.path, message)
}
