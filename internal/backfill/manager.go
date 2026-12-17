package backfill

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// eodWorkers is how many tickers the archive pass works on at once.
//
// The pass is parse-bound, not download-bound: measured 2026-12-04, an 85 MB
// archive fetches in ~3.3 s but expands to 1.94 GB of JSON, and the app spent
// ~123 s on that ticker (roughly 100x the download). Two workers left most of
// this host's cores idle, which is why a 59-ticker day took about an hour.
//
// Pass-level benchmark, 16 tickers through the real pipeline, twice each:
//
//	10 -> 116.4 s / 11.67 MB/s
//	12 -> 110.0 s / 12.34 MB/s   <- chosen
//	14 -> 109.1 s / 12.44 MB/s
//	16 -> 132.1 s / 10.28 MB/s
//
// 12 and 14 tie within noise. 16 is ~20% slower with ~13% more CPU, because this
// host has 24 logical but 16 physical cores and 16 workers oversubscribe them.
// Memory is flat across the range (~15.7 GB peak heap, ~24 GB RSS), so the limit
// is cores, not RAM. Re-measure on a host with more physical cores.
// It is a var (not a const) so a benchmark or test can vary the count without a
// public API; the default is unchanged.
var eodWorkers = 12

// eodConcurrency is the archive pass worker count. It is a variable so a test
// can force serial processing to make request ordering deterministic;
// production always leaves it at eodWorkers.
var eodConcurrency = eodWorkers

// visitCtxCheckEvery is how many archive samples the recovery visit processes
// between context checks, so a quit stops mid-entry instead of after it.
const visitCtxCheckEvery = 256

// archiveRecoveryLockFile serializes archive passes across processes. The GUI
// and the scheduled --archive-run can otherwise recover the same ticker-day at
// the same time and write the same SQLite files independently.
const archiveRecoveryLockFile = "eod-recovery.lock"

// eodGate is the pass-wide rate-limit gate for the archive pass. The archive
// worker used to ignore rateLimitedUntil, so it kept requesting through a 429
// (and through a 403). A 429 pauses every worker for the Retry-After window; a
// 401/403 stops the queue instead of spending the rest of the day's calls.
type eodGate struct {
	mu      sync.Mutex
	stopped bool
	until   time.Time
	// wake is closed by stop. A worker sleeping out a 429 window selects on it
	// so a stop returns at once instead of waiting out the timer, which can be
	// fifteen minutes. It is created lazily under mu so the zero value works.
	wake chan struct{}
}

// pause moves the gate's open time forward by d, never backwards.
func (g *eodGate) pause(d time.Duration) {
	if d <= 0 {
		return
	}
	g.mu.Lock()
	if next := time.Now().Add(d); next.After(g.until) {
		g.until = next
	}
	g.mu.Unlock()
}

// stop closes the gate for the rest of the pass and wakes every sleeper.
func (g *eodGate) stop() {
	g.mu.Lock()
	if !g.stopped {
		g.stopped = true
		close(g.wakeLocked())
	}
	g.mu.Unlock()
}

// dropReason explains why a worker gave a ticker up without attempting it, so
// the report records the cause instead of a bare "skipped".
func (g *eodGate) dropReason(ctx context.Context) string {
	g.mu.Lock()
	stopped := g.stopped
	g.mu.Unlock()
	if stopped {
		return "archive access denied"
	}
	if ctx.Err() != nil {
		return "pass cancelled"
	}
	return "gate closed"
}

// wakeLocked returns the channel stop closes, creating it on first use. Callers
// hold mu, so a waiter can never read a nil channel that stop then replaces.
func (g *eodGate) wakeLocked() chan struct{} {
	if g.wake == nil {
		g.wake = make(chan struct{})
	}
	return g.wake
}

// blocked reports whether the gate would turn a worker away: the queue was
// stopped, or a 429's window is still open. The majors fill consults it before
// spending a request of its own.
func (g *eodGate) blocked() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopped || time.Now().Before(g.until)
}

// wait blocks until a worker may issue another request. It returns false when
// the queue was stopped (a 401/403) or the context was cancelled.
func (g *eodGate) wait(ctx context.Context) bool {
	for {
		g.mu.Lock()
		if g.stopped {
			g.mu.Unlock()
			return false
		}
		delay := time.Until(g.until)
		wake := g.wakeLocked()
		g.mu.Unlock()
		if delay <= 0 {
			return true
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-wake:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// recordDropped appends a ticker the queue did not process to the report, so a
// stopped or cancelled pass shows every ticker it left undone instead of a
// silent shortfall. The ticker has no ledger record, so the next pass retries
// it; only the reason is recorded here.
func (m *Manager) recordDropped(mu *sync.Mutex, report *Report, ticker, reason string) {
	mu.Lock()
	report.Skipped = append(report.Skipped, ticker+": "+reason)
	report.Tickers++
	report.Failed++
	report.LastError = reason
	mu.Unlock()
}

// Report is the outcome of one recovery pass.
type Report struct {
	Phase   string `json:"phase"`
	Date    string `json:"date"`
	Running bool   `json:"running"`
	// Tickers is how many queue entries this pass processed, including ones
	// already settled, deferred by backoff, or dropped.
	Tickers     int       `json:"tickers"`
	Total       int       `json:"total,omitempty"`
	Requests    int       `json:"requests"`
	Scalars     int       `json:"scalars"`
	Ladders     int       `json:"ladders"`
	LadderBytes int64     `json:"ladder_bytes"`
	Skipped     []string  `json:"skipped,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
	// Majors counts bars that gained a historical major level during the pass.
	Majors int `json:"majors"`
	// LadderCapHit counts ticker-days whose ladder write stopped at the per-day
	// byte cap, so a truncated recovery is visible instead of silent.
	LadderCapHit int `json:"ladder_cap_hit,omitempty"`
	// Capped names the ticker-days counted by LadderCapHit. A bare count says
	// three days were truncated without saying which, and the archive rolls off,
	// so the count alone cannot point anyone at the incomplete day.
	Capped []string `json:"capped,omitempty"`
	// Recovered and Failed split the ticks that actually attempted a download
	// (tickers already settled are skipped); Deferred means the ticker-day is
	// in per-ticker retry backoff. Busy means another process owned the archive
	// lock, so no request was made.
	Recovered int  `json:"recovered,omitempty"`
	Failed    int  `json:"failed,omitempty"`
	Deferred  int  `json:"deferred,omitempty"`
	Busy      bool `json:"busy,omitempty"`
	// existingScalars and existingLadders count rows the archive rewrite found
	// already on disk (a retry after a crash lost the ledger, whose retry
	// writes are all no-ops). They are used to settle the day, not reported.
	existingScalars int
	existingLadders int
}

// Manager runs both recovery passes. It never assumes a Quant key: every
// category it requests is one the account's subscription already includes.
type Manager struct {
	client     *api.Client
	writer     *database.DataWriter
	settingsFn func() *config.Settings
	logf       func(string, string)

	mu       sync.Mutex
	running  bool
	report   Report
	states   map[string]*stateStore
	lastPass map[string]time.Time

	// rateLimitedUntil blocks intraday sweeps until this time after a 429,
	// so the periodic sweep backs off instead of hammering the API.
	rateLimitedUntil time.Time

	// intradayDenied is set once when the intraday history route answers 401
	// or 403: the account cannot use it, so the sweep stops for the session
	// instead of logging an error every interval.
	intradayDenied    bool
	intradayDeniedKey string

	// majorsDenied is set when the Ninja majors feed answers 401/403. It stops
	// further majors requests for the pass/session without disabling the
	// separate archive or intraday-history routes.
	majorsDenied    bool
	majorsDeniedKey string

	// storeMajors, when set, writes the session's historical major gamma
	// levels for one ticker. The archive pass runs it for every enabled
	// ticker, including archive-only ones that are never polled live and may
	// never have a chart opened.
	storeMajors func(ctx context.Context, ticker string, date time.Time) (MajorsResult, error)

	// majorsDryRun suppresses ledger writes during a sweep, so a dry run can
	// walk the same code path without settling days it did not write.
	majorsDryRun bool

	// eodVisitHook, when set, is called for every archive sample before the
	// recovery work. It exists only so a test can inject a panic into the
	// per-ticker path and prove the worker turns it into that ticker's error.
	// Production leaves it nil.
	eodVisitHook func(endpoint string, sample api.HistorySample)
}

// MajorsResult is the outcome of one historical-majors fill for a ticker-day.
// The caller uses it to decide whether the day is settled: the feed only
// shrinks, so a day with no samples left will never gain a level.
type MajorsResult struct {
	Filled  int // timestamps that gained a level
	Pending int // timestamps that still have none afterwards
	Samples int // samples the feed returned for the session
}

// majorsLookbackDays bounds the catch-up sweep. The feed keeps roughly a four
// day rolling window; asking for more only spends requests on empty answers.
const majorsLookbackDays = 4

// MajorsLookbackDays exposes the sweep's default window.
func MajorsLookbackDays() int { return majorsLookbackDays }

// majorsSweepInterval keeps the catch-up sweep from running on every startup.
const majorsSweepInterval = 6 * time.Hour

// majorsSweepWorkers bounds the catch-up request pool. Each fill is an
// independent network request; four keeps a fresh install from spending a
// startup's full lookback serially while staying well inside the API budget.
// It is a var so tests can force serial calls when they need to observe order.
var majorsSweepWorkers = 4

// New builds a manager. A nil client or writer disables every pass, so the app
// can run without recovery while the rest of the terminal keeps working.
func New(client *api.Client, writer *database.DataWriter, settingsFn func() *config.Settings, logf func(string, string)) *Manager {
	return &Manager{
		client:     client,
		writer:     writer,
		settingsFn: settingsFn,
		logf:       logf,
		states:     make(map[string]*stateStore),
		lastPass:   make(map[string]time.Time),
	}
}

func (m *Manager) settings() *config.Settings {
	if m == nil || m.settingsFn == nil {
		return nil
	}
	return m.settingsFn()
}

// denialKey fingerprints the credentials and tiers that produced a 401/403, so
// a key or subscription change clears the cached denial without a restart.
func denialKey(settings *config.Settings) string {
	if settings == nil {
		return ""
	}
	parts := []string{strings.TrimSpace(settings.APITKey), strings.TrimSpace(settings.NinjaAPIKey)}
	parts = append(parts, settings.APISubscriptionTiers...)
	return strings.Join(parts, "\x00")
}

func (m *Manager) intradayDeniedNow(settings *config.Settings) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.intradayDenied {
		return false
	}
	if m.intradayDeniedKey == denialKey(settings) {
		return true
	}
	m.intradayDenied = false
	m.intradayDeniedKey = ""
	return false
}

func (m *Manager) majorsDeniedNow(settings *config.Settings) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.majorsDenied {
		return false
	}
	if m.majorsDeniedKey == denialKey(settings) {
		return true
	}
	m.majorsDenied = false
	m.majorsDeniedKey = ""
	return false
}

// configureArchiveSpool keeps archive temp files beside the day folders. On
// Linux /tmp is often a tmpfs, so the old system-temp default made every
// in-flight archive consume RAM twice: once as the zip and once as parse heap.
func (m *Manager) configureArchiveSpool(settings *config.Settings) {
	if m == nil || m.client == nil || settings == nil {
		return
	}
	dir := filepath.Join(database.DataRoot(settings.DataDirectory), ".spool")
	if info, statErr := os.Lstat(dir); statErr == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		m.log("backfill", "archive spool path %s is not a real directory; using system temp", dir)
		m.client.SetArchiveSpoolDir("")
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.log("backfill", "archive spool directory %s unavailable; using system temp: %v", dir, err)
		m.client.SetArchiveSpoolDir("")
		return
	}
	m.client.SetArchiveSpoolDir(dir)
	m.cleanArchiveSpool(dir)
}

// cleanArchiveSpool removes temp archives a killed process left behind. A
// normal request deletes its file; only a crash leaves one, and the 6-hour
// cutoff is far beyond the 10-minute request bound so an active download can
// never be removed.
func (m *Manager) cleanArchiveSpool(dir string) {
	if info, statErr := os.Lstat(dir); statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-6 * time.Hour)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "eod-archive-") || !strings.HasSuffix(name, ".zip") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// SetMajorLevelStore installs the callback the recovery passes use to fill the
// historical major gamma levels for the rows they recover. Without it the
// passes still recover chart rows; only the level fill is skipped.
func (m *Manager) SetMajorLevelStore(fn func(ctx context.Context, ticker string, date time.Time) (MajorsResult, error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.storeMajors = fn
	m.mu.Unlock()
}

// majorLevelStore returns the installed callback under the lock.
func (m *Manager) majorLevelStore() func(ctx context.Context, ticker string, date time.Time) (MajorsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.storeMajors
}

// SetMajorsDryRun makes a sweep report what it would do without recording the
// outcome. The ledger stays untouched, so a dry run cannot settle a day.
func (m *Manager) SetMajorsDryRun(on bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.majorsDryRun = on
	m.mu.Unlock()
}

func (m *Manager) majorsIsDryRun() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.majorsDryRun
}

func (m *Manager) log(category, format string, args ...interface{}) {
	message := fmt.Sprintf(format, args...)
	if m.logf != nil {
		m.logf(message, category)
		return
	}
	log.Printf("[backfill] %s", message)
}

// Status returns the current or last pass.
func (m *Manager) Status() Report {
	if m == nil {
		return Report{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	report := m.report
	report.Running = m.running
	return report
}

// IncompleteDayView is one retained ticker-day whose ledger record is not
// complete. It is the read-only answer the header badge shows, so a capped or
// unsettled day from an earlier pass stays visible after today's pass runs.
type IncompleteDayView struct {
	Date     string `json:"date"`
	Ticker   string `json:"ticker"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
}

// IncompleteDays lists the retained ticker-days that are not complete, newest
// date first and ticker ascending within a date. It only reads the in-memory
// ledger; the save path already keeps the retained window to 45 sessions.
func (m *Manager) IncompleteDays() []IncompleteDayView {
	settings := m.settings()
	if settings == nil {
		return []IncompleteDayView{}
	}
	store := m.state(settings)
	// The scheduled headless process may have settled or failed days since the
	// GUI last ran a pass. This route is polled every few seconds, so refresh
	// the on-disk ledger before answering instead of serving a stale cache.
	store.reload()
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]IncompleteDayView, 0)
	for date, byTicker := range store.data.Dates {
		for ticker, rec := range byTicker {
			st := rec.status()
			if st == statusComplete {
				continue
			}
			view := IncompleteDayView{Date: date, Ticker: ticker, Status: string(st), Attempts: rec.Attempts}
			switch st {
			case statusSkipped:
				view.Reason = rec.Reason
			case statusUnsettled:
				view.Reason = rec.LastError
			}
			out = append(out, view)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date
		}
		return out[i].Ticker < out[j].Ticker
	})
	return out
}

// publishProgress snapshots a running pass into m.report so Status() and the
// log window's progress bar see live counters, not the zeroed report begin()
// installed. It copies only the scalar fields the UI reads; the Skipped list is
// left to finish().
func (m *Manager) publishProgress(phase, date string, started time.Time, done, total, requests, scalars, ladders int, ladderBytes int64) {
	m.mu.Lock()
	m.report = Report{
		Phase:       phase,
		Date:        date,
		Running:     true,
		Tickers:     done,
		Total:       total,
		Requests:    requests,
		Scalars:     scalars,
		Ladders:     ladders,
		LadderBytes: ladderBytes,
		StartedAt:   started,
	}
	m.mu.Unlock()
}

func (m *Manager) begin(phase, date string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return false
	}
	m.running = true
	m.report = Report{Phase: phase, Date: date, Running: true, StartedAt: time.Now()}
	return true
}

func (m *Manager) finish(report Report) Report {
	report.FinishedAt = time.Now()
	report.Running = false
	m.mu.Lock()
	m.report = report
	m.running = false
	m.mu.Unlock()
	return report
}

// enabled reports whether a pass can run at all.
func (m *Manager) enabled(settings *config.Settings) bool {
	return m != nil && settings != nil && settings.EODBackfillEnabled && m.client != nil && m.writer != nil
}

// tickers returns the tickers the user enabled, in a stable order. The
// scheduler owns the same list, so recovery never invents a ticker.
func (m *Manager) tickers(settings *config.Settings) []string {
	tickers := config.GetEnabledTickers(settings.TickerConfigs)
	sort.Strings(tickers)
	return tickers
}

// liveTickers returns only the tickers polled live, excluding archive-only
// tickers. The intraday gap fill uses the quota-limited history route, so an
// archive-only ticker must not spend that quota: the EOD archive covers it.
func (m *Manager) liveTickers(settings *config.Settings) []string {
	tickers := config.GetLiveTickers(settings.TickerConfigs)
	sort.Strings(tickers)
	return tickers
}

// endpoints is the exact endpoint set the account can call, from the same tier
// mapping the live collector uses.
func (m *Manager) endpoints(settings *config.Settings) []string {
	// PlannedEndpoints includes enabled profile ladders in chart-data mode, so
	// intraday gap recovery covers the same endpoints the live planner polls.
	return api.PlannedEndpoints(settings)
}

// intOr reads a positive setting, else the fallback.
func intOr(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

// CatchUp recovers the most recent completed session that is not in the ledger
// yet. The archive serves exactly one report — the latest session whose 17:00
// ET export exists — so exactly one date is attempted, never two.
func (m *Manager) CatchUp(ctx context.Context) {
	m.catchUpAt(ctx, time.Now())
}

// CatchUpForced is CatchUp for an explicit user action such as enabling a new
// ticker. It still targets the served archive session, but bypasses the
// periodic-pass throttle so the newly enabled ticker's rows are recovered now.
func (m *Manager) CatchUpForced(ctx context.Context) {
	m.catchUpAtMode(ctx, time.Now(), true)
}

func (m *Manager) catchUpAt(ctx context.Context, now time.Time) {
	m.catchUpAtMode(ctx, now, false)
}

func (m *Manager) catchUpAtMode(ctx context.Context, now time.Time, force bool) {
	settings := m.settings()
	if !m.enabled(settings) {
		return
	}
	now = now.In(utils.GetMarketTimezone())
	hour, minute := parseClock(settings.EODBackfillTime, 17, 15)

	// Use the same publication window as the periodic retry. The archive for
	// today opens at max(17:00 ET, EODBackfillTime); an app starting in that
	// gap must not attempt today's not-yet-published archive (or yesterday's
	// after its window closed) just because the clock is after 17:00.
	date, ok := archiveSessionServedAt(now, hour, minute)
	if !ok {
		return
	}
	dateStr := date.Format("2006-01-02")
	if !force && !m.passDue(dateStr, now, eodRetryInterval) {
		// Respect the same 15-minute pass throttle the periodic loop observes.
		return
	}
	_, started := m.runEOD(ctx, date)
	if !started {
		// Busy/running/begin refusal must not arm the throttle: the pass did
		// not run, so the next tick should be free to try again.
		return
	}
	m.mu.Lock()
	if m.lastPass == nil {
		m.lastPass = make(map[string]time.Time)
	}
	m.lastPass[dateStr] = now
	m.mu.Unlock()
}

// passDue reports whether date's archive pass interval has elapsed.
func (m *Manager) passDue(date string, now time.Time, interval time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	last, ok := m.lastPass[date]
	return !ok || now.Sub(last) >= interval
}

// eodRetryInterval is the minimum gap between two archive attempts for the same
// session. A failed ticker is retried at this cadence for the whole lifetime of
// its archive, never faster.
const eodRetryInterval = 15 * time.Minute

// eodBackoffAfterAttempts and eodBackoffMax bound the per-ticker backoff. A
// ticker that has already failed several times does not need the whole archive
// downloaded again every fifteen minutes; the publication window is still
// honored, but repeated failures back off geometrically.
const (
	eodBackoffAfterAttempts = 3
	eodBackoffMax           = 4 * time.Hour
)

func eodTickerBackoff(attempts int) time.Duration {
	if attempts < eodBackoffAfterAttempts {
		return 0
	}
	delay := eodRetryInterval
	for i := eodBackoffAfterAttempts; i < attempts; i++ {
		delay *= 2
		if delay >= eodBackoffMax {
			return eodBackoffMax
		}
	}
	return delay
}

// deferTickerRetry reports whether a ticker-day should wait out its backoff
// instead of spending another archive download this pass.
func (m *Manager) deferTickerRetry(store *stateStore, dateStr, ticker string, now time.Time) bool {
	rec, ok := store.record(dateStr, ticker)
	if !ok || rec.settled() || rec.LastAttempt == nil {
		return false
	}
	delay := eodTickerBackoff(rec.Attempts)
	return delay > 0 && now.Before(rec.LastAttempt.Add(delay))
}

// nextTradingDay returns the session after date, skipping weekends and full
// NYSE closures.
func nextTradingDay(date time.Time) time.Time {
	d := date.In(utils.GetMarketTimezone())
	for {
		d = d.AddDate(0, 0, 1)
		if !utils.IsWeekend(d) && !utils.IsFullMarketClosure(d) {
			return d
		}
	}
}

// archiveRetryWindow is the span over which a session's end-of-day archive is
// the latest report the server serves: from the moment it becomes eligible
// (17:00 ET, never earlier than the configured EODBackfillTime, which defaults
// to 17:15 and so also covers a short publication lag) until 17:00 ET on the
// next trading day, when that day's export supersedes it.
func archiveRetryWindow(date time.Time, startHour, startMin int) (time.Time, time.Time) {
	et := utils.GetMarketTimezone()
	y, mo, d := date.Date()
	start := time.Date(y, mo, d, 17, 0, 0, 0, et)
	if configured := time.Date(y, mo, d, startHour, startMin, 0, 0, et); configured.After(start) {
		start = configured
	}
	next := nextTradingDay(date)
	end := time.Date(next.Year(), next.Month(), next.Day(), 17, 0, 0, 0, et)
	return start, end
}

// ArchiveSessionServedAt is the exported form of archiveSessionServedAt for
// the headless archive runner, so it targets the report the server is actually
// serving instead of today's not-yet-published session after a missed run.
func ArchiveSessionServedAt(now time.Time, archiveTime string) (time.Time, bool) {
	hour, minute := parseClock(archiveTime, 17, 15)
	return archiveSessionServedAt(now, hour, minute)
}

// ArchiveRetryWindow is the published window for date's archive at the
// configured ET clock time. It lets the headless runner keep a missed-run
// catch-up alive until the archive is superseded.
func ArchiveRetryWindow(date time.Time, archiveTime string) (time.Time, time.Time) {
	hour, minute := parseClock(archiveTime, 17, 15)
	return archiveRetryWindow(date, hour, minute)
}

// archiveSessionServedAt returns the session whose end-of-day archive the
// server is currently serving, and whether now falls inside that session's
// retry window. Before today's 17:00 export the server still serves the
// previous trading day, so that is the session returned: an attempt must target
// the report that is actually published, never a session that is not out yet.
func archiveSessionServedAt(now time.Time, startHour, startMin int) (time.Time, bool) {
	today := utils.GetMarketDateForDate(now)
	if start, end := archiveRetryWindow(today, startHour, startMin); !now.Before(start) && now.Before(end) {
		return today, true
	}
	previous := utils.GetLastTradingDay(today.AddDate(0, 0, -1))
	if start, end := archiveRetryWindow(previous, startHour, startMin); !now.Before(start) && now.Before(end) {
		return previous, true
	}
	return time.Time{}, false
}

// allSettled reports whether every enabled ticker already has a settled ledger
// record for the session, so a pass would only re-scan settled days. Without
// this the window, which runs until the next trading day's export, would log a
// full "already recovered" pass every fifteen minutes all night. A day that was
// attempted and failed is not settled, so it keeps the pass alive.
func (m *Manager) allSettled(settings *config.Settings, date time.Time) bool {
	store := m.state(settings)
	dateStr := date.Format("2006-01-02")
	for _, ticker := range m.tickers(settings) {
		if !store.settled(dateStr, ticker) {
			return false
		}
	}
	return true
}

// RunEODIfDue retries the session whose archive the server is currently serving,
// at most once every fifteen minutes, for as long as that archive is live. The
// window closes when the next trading day's 17:00 ET export supersedes it, not
// at 19:00 the same evening, so a day left unsettled in the evening is still
// retried overnight and into the next morning.
func (m *Manager) RunEODIfDue(ctx context.Context, now time.Time) {
	settings := m.settings()
	if !m.enabled(settings) {
		return
	}
	now = now.In(utils.GetMarketTimezone())
	hour, minute := parseClock(settings.EODBackfillTime, 17, 15)
	date, ok := archiveSessionServedAt(now, hour, minute)
	if !ok {
		return
	}
	if m.allSettled(settings, date) {
		return
	}
	dateStr := date.Format("2006-01-02")
	if !m.passDue(dateStr, now, eodRetryInterval) {
		return
	}
	if _, started := m.runEOD(ctx, date); started {
		m.markPassAt(dateStr, now, eodRetryInterval)
	}
}

func (m *Manager) markPass(date string, interval time.Duration) bool {
	return m.markPassAt(date, time.Now(), interval)
}

// markPassAt is markPass with the clock supplied by the caller, so the archive
// pass enforces its interval against the same `now` it evaluates its window
// with instead of the wall clock.
func (m *Manager) markPassAt(date string, now time.Time, interval time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, ok := m.lastPass[date]; ok && now.Sub(last) < interval {
		return false
	}
	m.lastPass[date] = now
	return true
}

// FillToday closes today's gaps from the intraday history route. It runs right
// after the close and stops on a rate limit, leaving the archive pass to cover
// whatever is left.
func (m *Manager) FillToday(ctx context.Context) Report {
	_, closeAt := sessionBounds(utils.GetMarketDate())
	report, _ := m.fillToday(ctx, closeAt)
	return report
}

// fillToday sweeps today's gaps up to end (Unix seconds). end is the session
// close at quit, or "now" for an intraday sweep, so a sweep never requests the
// not-yet-elapsed remainder of the session.
func (m *Manager) fillToday(ctx context.Context, end float64) (Report, bool) {
	settings := m.settings()
	if !m.enabled(settings) {
		return Report{}, false
	}
	// FillToday is a second entry point, not a bypass: a quit-time fill must
	// respect the setting, a cached 401/403, and an active Retry-After backoff.
	if !settings.IntradayBackfillEnabled {
		return Report{}, false
	}
	m.mu.Lock()
	backoff := m.rateLimitedUntil
	m.mu.Unlock()
	if m.intradayDeniedNow(settings) || time.Now().Before(backoff) {
		return Report{}, false
	}
	m.configureArchiveSpool(settings)
	date := utils.GetMarketDate()
	dateStr := date.Format("2006-01-02")
	if !m.begin("intraday", dateStr) {
		return m.Status(), false
	}
	report := Report{Phase: "intraday", Date: dateStr, StartedAt: time.Now()}
	tickers := m.liveTickers(settings)
	report.Total = len(tickers)
	m.log("backfill", "intraday gap fill %s starting: %d ticker(s)", dateStr, len(tickers))
	m.publishProgress("intraday", dateStr, report.StartedAt, 0, len(tickers), 0, 0, 0, 0)

	for _, ticker := range tickers {
		if ctx.Err() != nil {
			break
		}
		report.Tickers++
		if err := m.fillTickerIntraday(ctx, settings, ticker, date, end, &report); err != nil {
			if errors.Is(err, errMajorsRateLimited) {
				report.LastError = err.Error()
				break
			}
			if isSubscriptionDenied(err) {
				// The intraday route is not on this account's plan. Stop the
				// sweep, don't mark it as an error, and don't retry it again.
				m.log("backfill", "intraday history is not authorized for this account (%s); archive pass still runs", err)
				m.mu.Lock()
				m.intradayDenied = true
				m.intradayDeniedKey = denialKey(settings)
				m.mu.Unlock()
				break
			}
			report.Skipped = append(report.Skipped, ticker+": "+err.Error())
			report.LastError = err.Error()
			m.log("backfill", "%s history gap fill for %s: %v", ticker, dateStr, err)
			if isRateLimited(err) {
				m.backOff(err)
				break
			}
		}
		m.publishProgress("intraday", dateStr, report.StartedAt, report.Tickers, len(tickers), report.Requests, report.Scalars, report.Ladders, report.LadderBytes)
	}
	m.log("backfill", "intraday gap fill %s: %d tickers, %d requests, %d rows, %d ladders, %d major levels",
		dateStr, report.Tickers, report.Requests, report.Scalars, report.Ladders, report.Majors)
	return m.finish(report), true
}

// RunIntradayIfDue fills today's gaps on an interval while the market is open.
// It is the autonomous counterpart to FillToday (which runs at quit): each sweep
// is small, bounded by IntradayFillMaxRequestsPerCategory, and a rate limit pauses
// the sweep for the Retry-After window so the live poll is not starved.
func (m *Manager) RunIntradayIfDue(ctx context.Context, now time.Time) {
	settings := m.settings()
	if !m.enabled(settings) || !settings.IntradayBackfillEnabled {
		return
	}
	now = now.In(utils.GetMarketTimezone())
	if !utils.IsMarketOpenAt(now) {
		return
	}
	m.mu.Lock()
	backoff := m.rateLimitedUntil
	m.mu.Unlock()
	if m.intradayDeniedNow(settings) || now.Before(backoff) {
		return
	}
	interval := time.Duration(intOr(settings.IntradayBackfillIntervalMinutes, 30)) * time.Minute
	key := "intraday-" + now.Format("2006-01-02")
	if !m.passDue(key, now, interval) {
		return
	}
	// Bound the sweep to the current moment so it only recovers elapsed gaps.
	if _, started := m.fillToday(ctx, float64(now.Unix())); started {
		m.markPassAt(key, now, interval)
	}
}

// backOff pauses the intraday sweep after a rate limit. Retry-After wins when
// the API sent one; otherwise a five minute cool-down applies.
func (m *Manager) backOff(err error) {
	var limited *api.RateLimitError
	if !errors.As(err, &limited) {
		return
	}
	delay := 5 * time.Minute
	if seconds, convErr := strconv.Atoi(strings.TrimSpace(limited.RetryAfter)); convErr == nil && seconds > 0 {
		if seconds > 900 {
			seconds = 900
		}
		delay = time.Duration(seconds) * time.Second
	}
	m.setRateLimitedUntil(delay)
	m.log("backfill", "rate limited on intraday sweep; backing off for %v", delay)
}

// setRateLimitedUntil feeds a 429 into the shared backoff the periodic intraday
// sweep reads. The archive and the intraday route draw on the same account
// quota, so an archive 429 must pause the sweep too.
func (m *Manager) setRateLimitedUntil(delay time.Duration) {
	if delay <= 0 {
		return
	}
	m.mu.Lock()
	if next := time.Now().Add(delay); next.After(m.rateLimitedUntil) {
		m.rateLimitedUntil = next
	}
	m.mu.Unlock()
}

// eodBackoffDelay is the pass-wide pause a 429 imposes on the archive workers.
// Retry-After wins when the API sent one; otherwise a five minute cool-down
// applies. The Retry-After value is capped the same way as backOff so a
// malformed or huge header cannot park the pass for hours.
// permanentProfileStoreError reports whether a profile-store failure means the
// file cannot be used at all (corrupt, not a database, encrypted) so retrying
// cannot succeed; only that case uses the scalar-only recovery fallback. Lock
// contention, timeouts, I/O errors and schema races stay retryable.
func permanentProfileStoreError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{"not a database", "malformed", "encrypted"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func eodBackoffDelay(err error) time.Duration {
	var limited *api.RateLimitError
	if !errors.As(err, &limited) {
		return 0
	}
	delay := 5 * time.Minute
	if seconds, convErr := strconv.Atoi(strings.TrimSpace(limited.RetryAfter)); convErr == nil && seconds > 0 {
		if seconds > 900 {
			seconds = 900
		}
		delay = time.Duration(seconds) * time.Second
	}
	return delay
}

func (m *Manager) fillTickerIntraday(ctx context.Context, settings *config.Settings, ticker string, date time.Time, end float64, report *Report) error {
	chartPath := database.DBPath(settings.DataDirectory, ticker, date, nil, "backfill")
	if chartPath == "" {
		return nil
	}
	open, _ := sessionBounds(date)
	closeAt := end
	minGap := float64(intOr(settings.IntradayFillMinGapSeconds, 45))
	gaps, err := missingRanges(chartPath, open, closeAt, minGap)
	if err != nil {
		return err
	}
	if len(gaps) == 0 {
		// No missing bars to recover, but a bar can exist without its major
		// level. Top those up anyway; the fill only touches empty columns.
		// A majors error is not an intraday-history authorization failure, so
		// handle it here instead of letting fillToday disable that route.
		n, majorsErr := m.fillTickerMajors(ctx, ticker, date, nil)
		if stop := m.handleMajorsFillError(majorsErr); stop != nil {
			return stop
		}
		report.Majors += n
		return nil
	}
	gaps = splitGaps(gaps, 8*3600)
	cadence := database.ProfileSampleSeconds(settings)
	profilePath := database.ProfileDBPath(chartPath)
	budget := settings.IntradayFillMaxRequestsPerCategory
	liveByEndpoint, err := liveProfileTimestampsAll(profilePath, open, closeAt)
	coverageFailed := false
	if err != nil {
		// If the profile store is merely busy/unreadable for now, stop before
		// recovering this window: writing its scalar rows would make the gap
		// disappear and the next sweep would never retry the ladders. The next
		// intraday sweep (or the EOD archive) retries the whole window. Only a
		// store that cannot be used at all keeps the scalar-only recovery.
		if !permanentProfileStoreError(err) {
			return fmt.Errorf("live profile coverage for %s unavailable: %w", date.Format("2006-01-02"), err)
		}
		coverageFailed = true
		m.log("backfill", "live profile coverage for %s on %s: %v", ticker, date.Format("2006-01-02"), err)
		liveByEndpoint = map[string][]float64{}
	}

	scalars := make(map[float64]map[string]interface{})
	scalarRanks := make(map[float64]map[string]int)
	fills := make([]database.LadderFill, 0)
	lastFill := make(map[string]float64)
	beforeScalars, beforeLadders := report.Scalars, report.Ladders
	// Once the per-day ladder cap is hit, keep merging scalars but stop
	// encoding and flushing ladders; otherwise every later chunk pays the
	// encode/transaction cost and logs a fresh cap hit.
	ladderCap := false
	// A corrupt/unreadable sibling profile DB disables ladder writes only;
	// the stream still accumulates chart scalars and writes them below.
	ladderDisabled := coverageFailed
	// Read the day's existing fill bytes lazily on the first ladder chunk and
	// accumulate bytes written. Reading up front abandoned a readable chart
	// gap when the profile DB was unreadable and no profile endpoint was kept.
	var spentBytes int64
	spentReady := false
	writeLadders := func(ladders []database.LadderFill) error {
		if len(ladders) == 0 || ladderCap || ladderDisabled {
			return nil
		}
		if !spentReady {
			existing, err := m.writer.FillLadderBytes(ticker, date)
			if err != nil {
				if !permanentProfileStoreError(err) {
					// Transient: abort before writing scalar rows so the gap
					// stays visible and the next sweep retries the ladders.
					return fmt.Errorf("ladder recovery for %s on %s: read existing bytes: %w", ticker, date.Format("2006-01-02"), err)
				}
				// Profile DB unusable: the chart rows are still recoverable.
				ladderDisabled = true
				m.log("backfill", "ladder recovery disabled for %s on %s: read existing bytes: %v", ticker, date.Format("2006-01-02"), err)
				return nil
			}
			spentBytes = existing
			spentReady = true
		}
		res, err := m.writer.WriteFillLadderChunks(ticker, date, [][]database.LadderFill{ladders}, settings.EODMaxLadderMB, spentBytes)
		if err != nil {
			if !permanentProfileStoreError(err) {
				return fmt.Errorf("ladder recovery for %s on %s: write: %w", ticker, date.Format("2006-01-02"), err)
			}
			ladderDisabled = true
			m.log("backfill", "ladder recovery disabled for %s on %s: write: %v", ticker, date.Format("2006-01-02"), err)
			return nil
		}
		report.Ladders += res.Written
		report.existingLadders += res.Existing
		report.LadderBytes += res.Bytes
		spentBytes += res.Bytes
		if res.CapHit {
			ladderCap = true
			report.LadderCapHit++
			m.log("backfill", "ladder cap hit for %s on %s: kept %d ladders (%d KB), the rest of this day's ladders were dropped",
				ticker, date.Format("2006-01-02"), res.Written, res.Bytes/1024)
		}
		return nil
	}

	flushRecoveredFills := func() error {
		if len(fills) == 0 {
			return nil
		}
		if err := writeLadders(fills); err != nil {
			return err
		}
		fills = nil
		return nil
	}

	for _, category := range api.HistoryCategoriesForEndpoints(m.endpoints(settings)) {
		live := liveByEndpoint[category.Endpoint]
		requests := 0
		for _, span := range gaps {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if budget > 0 && requests >= budget {
				break
			}
			err := m.client.FetchIntradayHistoryStream(ctx, ticker, category.Package, category.Category, int64(span.start), int64(span.end), func(sample api.HistorySample) error {
				if sample.Timestamp < open || sample.Timestamp > closeAt {
					return nil
				}
				rowScalars, rowProfiles := database.SplitBackfillSample(sample.Payload)
				mergeScalars(scalars, scalarRanks, sample.Timestamp, category.Endpoint, rowScalars, settings.APISubscriptionTiers)
				if ladderCap || ladderDisabled || !config.KeepProfileEndpoint(settings, category.Endpoint) {
					return nil
				}
				// Same ordering as the archive pass: drop covered and off-cadence
				// samples before paying for the ladder payload.
				if covered(live, sample.Timestamp, cadence) {
					return nil
				}
				if last, ok := lastFill[category.Endpoint]; ok && sample.Timestamp-last < cadence-0.05 {
					return nil
				}
				payload := database.BackfillLadderPayload(rowProfiles)
				if payload == nil {
					return nil
				}
				lastFill[category.Endpoint] = sample.Timestamp
				fills = append(fills, database.LadderFill{
					Timestamp: sample.Timestamp,
					Endpoint:  category.Endpoint,
					Payload:   payload,
				})
				// Bound the buffer the same way the archive path does; a long
				// full-session gap must not accumulate every ladder in memory.
				if len(fills) >= database.ProfileFillChunkRows {
					if err := writeLadders(fills); err != nil {
						return err
					}
					fills = nil
				}
				return nil
			})
			report.Requests++
			requests++
			if err != nil {
				return err
			}
		}
		// Write this category's ladders before the next one is buffered; one
		// endpoint's ring is bounded, the whole day's set is not.
		if err := flushRecoveredFills(); err != nil {
			return err
		}
	}

	if err := m.writeRecovered(ticker, date, settings, scalars, nil, report, database.RowSourceIntraday); err != nil {
		return err
	}
	if report.Scalars > beforeScalars || report.Ladders > beforeLadders {
		// New bars invalidate an earlier "majors complete" record; the next
		// fill/sweep must see that these rows still need levels. Compare this
		// ticker's delta, not the sweep-wide cumulative counters.
		m.state(settings).forgetMajorsState(date.Format("2006-01-02"), ticker)
	}
	n, majorsErr := m.fillTickerMajors(ctx, ticker, date, nil)
	if stop := m.handleMajorsFillError(majorsErr); stop != nil {
		return stop
	}
	report.Majors += n
	return nil
}

// errMajorsRateLimited tells fillToday to stop the current sweep without
// marking the separate intraday-history route as unauthorized.
var errMajorsRateLimited = errors.New("majors feed rate limited")

// ErrMajorsNoKey reports that the majors store cannot fetch because no Ninja
// key is configured. It is not a fill failure: the ticker-day must stay
// unsettled so a later sweep, after the key is added, still fills it.
var ErrMajorsNoKey = errors.New("majors fill needs a Ninja API key")

// handleMajorsFillError applies a majors-feed failure without treating it as an
// intraday-history authorization failure: a majors 429 backs off the sweep, and
// a majors 401/403 stops further majors requests while leaving the history route
// alone.
func (m *Manager) handleMajorsFillError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMajorsNoKey) {
		// No Ninja key: the day stays unsettled, but this is not a feed error.
		return nil
	}
	if isRateLimited(err) {
		m.backOff(err)
		return errMajorsRateLimited
	}
	if isSubscriptionDenied(err) {
		m.mu.Lock()
		m.majorsDenied = true
		m.majorsDeniedKey = denialKey(m.settings())
		m.mu.Unlock()
		m.log("backfill", "major levels are not authorized for this account: %v", err)
		return nil
	}
	m.log("backfill", "major levels fill failed: %v", err)
	return nil
}

// fillTickerMajors runs the historical majors fill for one ticker and day and
// returns how many timestamps gained a level. A failure here never fails the
// pass: the levels are an addition to the recovered rows, not the recovery
// itself.
//
// A non-nil store records the outcome. Only a completed past session should be
// passed a store: the current session still gains rows, so settling it would
// stop the next sweep from covering them.
func (m *Manager) fillTickerMajors(ctx context.Context, ticker string, date time.Time, store *stateStore) (int, error) {
	fill := m.majorLevelStore()
	if fill == nil || ctx.Err() != nil {
		return 0, nil
	}
	denied := m.majorsDeniedNow(m.settings())
	if denied {
		return 0, nil
	}
	dateStr := date.Format("2006-01-02")
	if store != nil && !m.majorsIsDryRun() {
		// A settled day is not asked for again. The feed only shrinks, so a
		// second request returns the same coverage or less; the remaining
		// empty rows are ones it never served (pre-market, or pruned).
		if _, settled := store.majorsState(dateStr, ticker); settled {
			return 0, nil
		}
	}
	res, err := fill(ctx, ticker, date)
	if err != nil {
		if errors.Is(err, ErrMajorsNoKey) {
			// No key is configured. Leave the day unsettled; the caller decides
			// whether to stay quiet (fill) or abort the sweep's throttle.
			return 0, err
		}
		m.log("backfill", "major levels for %s on %s: %v", ticker, dateStr, err)
		if store != nil && !m.majorsIsDryRun() {
			// Not settled: a transient failure must be retried, unlike a
			// session the feed genuinely no longer serves.
			store.forgetMajorsState(dateStr, ticker)
		}
		return 0, err
	}
	if store != nil && !m.majorsIsDryRun() {
		reason := "complete"
		switch {
		case res.Samples == 0 && res.Pending > 0:
			reason = "unavailable"
		case res.Pending > 0:
			reason = "partial"
		}
		store.setMajorsState(dateStr, ticker, majorsRecord{
			Reason:  reason,
			Pending: res.Pending,
			At:      time.Now(),
		})
	}
	return res.Filled, nil
}

// FillMajorsCatchUp fills historical major levels for every enabled ticker on
// any past session that still has empty rows, at most once per interval. Used
// at startup, where a backlog is taken while the feed still serves it.
func (m *Manager) FillMajorsCatchUp(ctx context.Context) int {
	settings := m.settings()
	if !m.enabled(settings) || m.majorLevelStore() == nil {
		return 0
	}
	key := "majors-catchup-" + utils.GetMarketDate().Format("2006-01-02")
	now := time.Now()
	if !m.passDue(key, now, majorsSweepInterval) {
		return 0
	}
	n, started, aborted := m.sweepMajorsStarted(ctx, majorsLookbackDays)
	if started && !aborted {
		m.markPassAt(key, now, majorsSweepInterval)
	}
	return n
}

// fillMajorsCatchUpLocked is the sweep for a caller that already holds the
// pass (the nightly archive roundup), so it does not need the interval gate.
func (m *Manager) fillMajorsCatchUpLocked(ctx context.Context) int {
	settings := m.settings()
	if !m.enabled(settings) || m.majorLevelStore() == nil {
		return 0
	}
	n, _ := m.sweepMajors(ctx, settings, majorsLookbackDays)
	return n
}

// SweepMajors fills levels for every enabled ticker on each past session within
// the last `days` calendar days that the ledger has not settled, and reports how
// many timestamps gained a value. Weekends are skipped and the current session
// is never touched: it is still gaining rows and the live fill covers it.
func (m *Manager) SweepMajors(ctx context.Context, days int) int {
	n, _, _ := m.sweepMajorsStarted(ctx, days)
	return n
}

// sweepMajorsStarted is SweepMajors plus whether the cross-process lock was
// acquired and whether a rate/subscription limit aborted it, so a caller only
// arms its interval throttle after useful work started and completed.
func (m *Manager) sweepMajorsStarted(ctx context.Context, days int) (int, bool, bool) {
	settings := m.settings()
	if !m.enabled(settings) || m.majorLevelStore() == nil || days <= 0 {
		return 0, false, false
	}
	m.mu.Lock()
	backoff := m.rateLimitedUntil
	m.mu.Unlock()
	if m.majorsDeniedNow(settings) || time.Now().Before(backoff) {
		return 0, false, false
	}
	// The majors ledger lives beside the archive ledger, so a separate process
	// sweeping it at the same time as an archive pass would race the same file.
	// An archive pass already holds this lock and calls sweepMajors directly.
	lockPath := filepath.Join(database.DataRoot(settings.DataDirectory), archiveRecoveryLockFile)
	lock, err := acquireProcessLock(lockPath)
	if err != nil {
		m.log("backfill", "major levels catch-up not started: %v", err)
		return 0, false, false
	}
	defer lock.Release()
	m.state(settings).reload()
	n, aborted := m.sweepMajors(ctx, settings, days)
	if ctx.Err() != nil {
		// A cancelled sweep did not cover the days; do not arm the multi-hour
		// throttle on work that never ran.
		aborted = true
	}
	return n, true, aborted
}

// sweepMajors is the body of the sweep, for callers that already own the
// cross-process recovery lock.
func (m *Manager) sweepMajors(ctx context.Context, settings *config.Settings, days int) (int, bool) {
	if !m.enabled(settings) || m.majorLevelStore() == nil || days <= 0 {
		return 0, false
	}
	if m.majorsDeniedNow(settings) {
		return 0, false
	}
	store := m.state(settings)
	tickers := m.tickers(settings)
	et := utils.GetMarketTimezone()
	now := time.Now().In(et)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, et)

	type majorJob struct {
		ticker string
		day    time.Time
	}
	jobs := make(chan majorJob)
	var wg sync.WaitGroup
	var total atomic.Int64
	var stop atomic.Bool
	var aborted atomic.Bool
	workers := majorsSweepWorkers
	if workers < 1 {
		workers = 1
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if stop.Load() || ctx.Err() != nil {
					continue
				}
				n, err := m.fillTickerMajors(ctx, job.ticker, job.day, store)
				if err != nil {
					if isRateLimited(err) {
						m.setRateLimitedUntil(eodBackoffDelay(err))
						aborted.Store(true)
						stop.Store(true)
					} else if isSubscriptionDenied(err) {
						m.mu.Lock()
						m.majorsDenied = true
						m.majorsDeniedKey = denialKey(settings)
						m.mu.Unlock()
						aborted.Store(true)
						stop.Store(true)
					} else if errors.Is(err, ErrMajorsNoKey) {
						// Nothing can be fetched; leave every day unsettled and
						// do not arm the throttle.
						aborted.Store(true)
						stop.Store(true)
					} else {
						// A transient failure is not a completed sweep; retry on
						// the next scheduler tick instead of hours later.
						aborted.Store(true)
					}
					continue
				}
				if n > 0 {
					total.Add(int64(n))
				}
			}
		}()
	}

	checked := 0
enqueue:
	for offset := 1; offset <= days; offset++ {
		day := today.AddDate(0, 0, -offset)
		if utils.IsWeekend(day) || utils.IsFullMarketClosure(day) {
			continue
		}
		dateStr := day.Format("2006-01-02")
		for _, ticker := range tickers {
			if stop.Load() || ctx.Err() != nil {
				break enqueue
			}
			if _, settled := store.majorsState(dateStr, ticker); settled {
				continue
			}
			checked++
			jobs <- majorJob{ticker: ticker, day: day}
		}
	}
	close(jobs)
	wg.Wait()

	if checked > 0 {
		m.log("backfill", "major levels catch-up: %d ticker-day(s) checked, %d timestamp(s) filled",
			checked, int(total.Load()))
	}
	return int(total.Load()), aborted.Load()
}

// RunEOD recovers one session from the end-of-day archive. It is the authority
// for a day: the archive replaces nothing, it only adds what is missing.
func (m *Manager) RunEOD(ctx context.Context, date time.Time) Report {
	report, _ := m.runEOD(ctx, date)
	return report
}

// runEOD is RunEOD plus whether a pass actually started (false for busy,
// already-running, or lock/spool refusal), used to avoid arming a retry
// throttle for work that never began.
func (m *Manager) runEOD(ctx context.Context, date time.Time) (Report, bool) {
	settings := m.settings()
	if !m.enabled(settings) {
		return Report{}, false
	}
	dateStr := date.Format("2006-01-02")

	// One archive pass per data root, across processes. The in-process
	// `running` flag below cannot see the scheduled headless process.
	lockPath := filepath.Join(database.DataRoot(settings.DataDirectory), archiveRecoveryLockFile)
	lock, err := acquireProcessLock(lockPath)
	if err != nil {
		now := time.Now()
		report := Report{Phase: "eod", Date: dateStr, StartedAt: now, FinishedAt: now, LastError: err.Error()}
		if errors.Is(err, ErrProcessLockBusy) {
			report.Busy = true
		} else {
			report.Failed = 1
		}
		m.mu.Lock()
		m.report = report
		m.mu.Unlock()
		m.log("backfill", "archive pass %s not started: %v", dateStr, err)
		return report, false
	}
	defer lock.Release()
	m.configureArchiveSpool(settings)
	store := m.state(settings)
	store.reload()

	if !m.begin("eod", dateStr) {
		return m.Status(), false
	}
	queue := m.tickers(settings)
	report := Report{Phase: "eod", Date: dateStr, StartedAt: time.Now(), Total: len(queue)}
	m.log("backfill", "archive pass %s starting: %d ticker(s) to check", dateStr, len(queue))
	m.publishProgress("eod", dateStr, report.StartedAt, 0, len(queue), 0, 0, 0, 0)

	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan string)
	gate := &eodGate{}
	passNow := time.Now()
	for worker := 0; worker < eodConcurrency; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ticker := range jobs {
				if ctx.Err() != nil {
					// The pass context is gone, so this ticker was not
					// attempted. Record it: a cancelled pass must never look
					// like a clean run that simply had fewer tickers.
					m.recordDropped(&mu, &report, ticker, "pass cancelled")
					continue
				}
				// The gate holds every worker while a 429's Retry-After window
				// is open, and stops the queue after a 401/403. A worker that
				// cannot proceed keeps draining jobs so the feeder never blocks,
				// and records each ticker it drops so a stopped pass is visible.
				if !gate.wait(ctx) {
					m.recordDropped(&mu, &report, ticker, gate.dropReason(ctx))
					continue
				}
				if m.deferTickerRetry(store, dateStr, ticker, passNow) {
					mu.Lock()
					report.Tickers++
					report.Deferred++
					mu.Unlock()
					continue
				}
				got, majors := m.processTickerEOD(ctx, settings, store, ticker, date, gate)
				scalars, ladders, bytes, requests, err := got.scalars, got.ladders, got.bytes, got.requests, got.err
				mu.Lock()
				report.Majors += majors
				report.Tickers++
				report.Requests += requests
				report.Scalars += scalars
				report.Ladders += ladders
				report.LadderBytes += bytes
				report.LadderCapHit += got.capHit
				if got.capHit > 0 {
					report.Capped = append(report.Capped, ticker)
				}
				done := report.Tickers
				if err != nil {
					report.Skipped = append(report.Skipped, ticker+": "+err.Error())
					report.Failed++
					report.LastError = err.Error()
				} else if scalars > 0 || ladders > 0 {
					report.Recovered++
				}
				m.publishProgress("eod", dateStr, report.StartedAt, done, len(queue), report.Requests, report.Scalars, report.Ladders, report.LadderBytes)
				mu.Unlock()

				if err != nil {
					m.log("backfill", "archive pass %s: %s failed [%d/%d]%s: %v", dateStr, ticker, done, len(queue), etaSuffix(report.StartedAt, done, len(queue)), err)
				} else if scalars > 0 || ladders > 0 {
					m.log("backfill", "archive pass %s: %s recovered %d scalars, %d ladders (%d KB) [%d/%d]%s", dateStr, ticker, scalars, ladders, bytes/1024, done, len(queue), etaSuffix(report.StartedAt, done, len(queue)))
				} else {
					m.log("backfill", "archive pass %s: %s already recovered, skipped [%d/%d]%s", dateStr, ticker, done, len(queue), etaSuffix(report.StartedAt, done, len(queue)))
				}

				// A 429 pauses every worker for the Retry-After window instead
				// of hammering through it, and feeds the same window into the
				// shared backoff the intraday sweep reads: both routes draw on
				// one account quota. A 401/403 stops the queue rather than
				// spending the rest of the day's calls on a route the account
				// cannot use.
				if isRateLimited(err) {
					delay := eodBackoffDelay(err)
					gate.pause(delay)
					m.setRateLimitedUntil(delay)
					m.log("backfill", "archive pass %s: rate limited; pausing all workers and the intraday sweep for %v", dateStr, delay)
				} else if isSubscriptionDenied(err) {
					gate.stop()
					m.log("backfill", "archive pass %s: archive access denied (%v); stopping the queue", dateStr, err)
				}
			}
		}()
	}
	for _, ticker := range queue {
		jobs <- ticker
	}
	close(jobs)
	wg.Wait()

	m.log("backfill", "archive pass %s: %d tickers processed, %d recovered, %d failed, %d deferred, %d scalars, %d ladders (%d KB), %d major levels",
		dateStr, report.Tickers, report.Recovered, report.Failed, report.Deferred, report.Scalars, report.Ladders, report.LadderBytes/1024, report.Majors)
	// The archive only covers its own day. Older sessions that still have
	// empty level columns are picked up here, while the feed still serves
	// them, and each one is settled in the ledger so it is not asked again.
	// The sweep spends its own requests, so a stopped or still-paused pass
	// leaves it to the next sweep rather than firing into a closed gate.
	if !gate.blocked() {
		m.fillMajorsCatchUpLocked(ctx)
	}
	return m.finish(report), true
}

// processTickerEOD is one ticker's unit of archive work: recover the archive,
// then fill its historical levels. A panic anywhere inside is turned into this
// ticker's error so the rest of the pass keeps running instead of the whole app
// dying; a malformed payload is not worth losing 58 other tickers over.
//
// gate is the pass-wide rate-limit gate. The majors fill spends its own request
// on the same quota, so it is skipped while the gate is closed (a 429 window or
// a stop) and whenever this ticker's archive call was itself rate limited or
// denied — otherwise it would fire into the very window the archive just
// opened. A skipped fill is not settled in the ledger, so the next sweep or pass
// retries it once the window has passed.
func (m *Manager) processTickerEOD(ctx context.Context, settings *config.Settings, store *stateStore, ticker string, date time.Time, gate *eodGate) (result recoveryResult, majors int) {
	defer func() {
		if r := recover(); r != nil {
			// Keep whatever the archive already recovered — scalars, ladders,
			// bytes and cap hits were written before the panic — and add the
			// panic as this ticker's error. Zeroing the counts here reported a
			// successful recovery as if it had written nothing.
			result.err = fmt.Errorf("panic recovering %s: %v", ticker, r)
			m.log("backfill", "archive pass: recovered from panic on %s: %v", ticker, r)
		}
	}()
	result = m.recoverTickerEOD(ctx, settings, store, ticker, date)
	if isRateLimited(result.err) || isSubscriptionDenied(result.err) {
		return result, 0
	}
	if gate != nil && gate.blocked() {
		return result, 0
	}
	// The majors feed is independent of the archive, so this runs even when the
	// ledger already considers the day settled: a day recovered before this
	// fill existed still has empty columns.
	majors, majorsErr := m.fillTickerMajors(ctx, ticker, date, store)
	if majorsErr != nil {
		if isRateLimited(majorsErr) {
			delay := eodBackoffDelay(majorsErr)
			if gate != nil {
				gate.pause(delay)
			}
			m.setRateLimitedUntil(delay)
			m.log("backfill", "archive pass %s: majors rate limited for %s; pausing workers for %v", date.Format("2006-01-02"), ticker, delay)
		} else if isSubscriptionDenied(majorsErr) {
			m.mu.Lock()
			m.majorsDenied = true
			m.majorsDeniedKey = denialKey(settings)
			m.mu.Unlock()
			m.log("backfill", "archive pass %s: majors access denied for %s: %v", date.Format("2006-01-02"), ticker, majorsErr)
		}
	}
	return result, majors
}

// recoveryResult is the outcome of one ticker's archive recovery.
type recoveryResult struct {
	scalars  int
	ladders  int
	bytes    int64
	requests int
	capHit   int
	err      error
}

func (m *Manager) recoverTickerEOD(ctx context.Context, settings *config.Settings, store *stateStore, ticker string, date time.Time) (result recoveryResult) {
	dateStr := date.Format("2006-01-02")
	if rec, ok := store.record(dateStr, ticker); ok && rec.Source == "eod" && rec.settled() {
		// A settled ledger record means this ticker-day is done: either
		// recovered successfully, permanently skipped because the archive moved
		// past this session, or recovered in part at the cap. None is worth
		// another download. An unsettled record (attempted, still failing) is
		// deliberately not matched here, so the retry continues.
		return recoveryResult{}
	}
	if ctx.Err() != nil {
		return recoveryResult{err: ctx.Err()}
	}

	// Rows committed by an earlier interrupted pass are already on disk. Keep
	// their totals so settling this day records the whole day, not just the
	// rows the retry happened to add.
	prev, hasPrev := store.record(dateStr, ticker)
	baseScalars, baseLadders, baseBytes := 0, 0, int64(0)
	if hasPrev && !prev.settled() {
		baseScalars, baseLadders, baseBytes = prev.Scalars, prev.Ladders, prev.LadderBytes
	}

	// report is the ticker's running tally for this attempt. Ladders are
	// written as the archive is parsed, so every write below updates it as it
	// happens: a panic or a cancel still reports — and the ledger still
	// records — what reached disk.
	report := &Report{}

	// One fill session per ticker-day holds a single transaction open for the
	// whole parse: the rings are flushed into it as they fill, so the day still
	// commits once — the same commit cost as the old single full-day batch —
	// while only one chunk is ever resident. It is opened lazily, after the
	// archive date has been checked, so a wrong-session download never touches
	// this day's file.
	var session *database.FillLadderSession
	var sessionErr error
	// A session abandoned before Commit (a cancel, a panic, a write error) is
	// rolled back by Close, so a half-written day never becomes visible.
	defer func() {
		if session != nil {
			session.Close()
		}
	}()
	// A panic bypasses fail(), so record whatever the session had already
	// checkpointed before Close rolls back the open tail. The next attempt
	// then resumes from the real committed totals instead of the pre-attempt
	// ledger values. Return the counts to processTickerEOD instead of
	// re-panicking, or the pass report would show zero recovered rows.
	defer func() {
		if r := recover(); r != nil {
			ladders := report.Ladders
			bytes := report.LadderBytes
			if session != nil {
				committed := session.CommittedResult()
				ladders = committed.Written
				bytes = committed.Bytes
			}
			if report.Scalars > 0 || ladders > 0 || bytes > 0 {
				store.progress(dateStr, ticker, report.Scalars, ladders, bytes)
			}
			if report.LadderCapHit > 0 {
				store.markCapped(dateStr, ticker)
			}
			err := fmt.Errorf("panic recovering %s: %v", ticker, r)
			if ctx.Err() == nil {
				store.attempt(dateStr, ticker, err.Error())
			}
			m.log("backfill", "archive pass: recovered from panic on %s: %v", ticker, r)
			result = recoveryResult{
				scalars:  report.Scalars,
				ladders:  ladders,
				bytes:    bytes,
				requests: 1,
				capHit:   report.LadderCapHit,
				err:      err,
			}
		}
	}()

	// fail records that this ticker-day was attempted and did not settle, then
	// returns the error. The day stays retryable: the note only adds evidence.
	// A pass cancellation is not this ticker's failure, so it is left alone and
	// stays a drop in the worker's report instead of a false attempt. A
	// per-request cancellation (for example an idle stream timeout) while the
	// pass context is still live IS this ticker's failure and is recorded, so
	// the attempt remains visible in the ledger. Ladders already flushed
	// before the failure stay on disk; the retry rewrites them as ON CONFLICT
	// DO NOTHING, so the partial write is idempotent.
	fail := func(err error) recoveryResult {
		ladders := report.Ladders
		bytes := report.LadderBytes
		if session != nil {
			committed := session.CommittedResult()
			ladders = committed.Written
			bytes = committed.Bytes
		}
		if report.Scalars > 0 || ladders > 0 || bytes > 0 {
			store.progress(dateStr, ticker, report.Scalars, ladders, bytes)
		}
		if report.LadderCapHit > 0 {
			store.markCapped(dateStr, ticker)
		}
		if ctx.Err() == nil {
			store.attempt(dateStr, ticker, err.Error())
		}
		return recoveryResult{scalars: report.Scalars, ladders: ladders, bytes: bytes, requests: 1, capHit: report.LadderCapHit, err: err}
	}

	open, closeAt := sessionBounds(date)
	cadence := database.ProfileSampleSeconds(settings)
	profilePath := database.ProfileDBPath(database.DBPath(settings.DataDirectory, ticker, date, nil, "backfill"))
	liveByEndpoint, err := liveProfileTimestampsAll(profilePath, open, closeAt)
	coverageFailed := false
	var coverageErr error
	if err != nil {
		// A corrupt profile DB must not abandon a recoverable archive day, but
		// treating coverage as empty could rewrite live ladders; disable them.
		// The day is left unsettled below: settling it here would mark the day
		// complete with the ladders missing and the archive only serves the
		// latest session, so they could never be added later.
		coverageFailed = true
		coverageErr = fmt.Errorf("live profile coverage for %s unavailable: %w", dateStr, err)
		m.log("backfill", "live profile coverage for %s on %s: %v", ticker, date.Format("2006-01-02"), err)
		liveByEndpoint = map[string][]float64{}
	}

	scalars := make(map[float64]map[string]interface{})
	scalarRanks := make(map[float64]map[string]int)
	// fills is a per-endpoint ring, not the whole day. Each endpoint holds at
	// most database.ProfileFillChunkRows ladders; the moment a ring is full its
	// chunk is staged for the next transaction and the ring reset. Buffering
	// every recovered ladder until the archive finished is what made a 12-worker
	// pass peak near 24 GB RSS: ~66k ladders per ticker, each carrying a gzip
	// blob, times 12 tickers in flight.
	fills := make(map[string][]database.LadderFill)
	lastFill := make(map[string]float64)

	var ladderBytes int64
	capHit := false
	// A profile-store failure disables ladder writes for this attempt. Whether
	// the day may still settle depends on the failure: a transient one (lock,
	// timeout, schema race, I/O) leaves the day unsettled so the next pass
	// retries; only a store that cannot be used at all (corrupt/not a database
	// file) falls back to recovering chart scalars alone.
	ladderDisabled := coverageFailed
	ladderFailure := coverageErr
	storeUnusable := false
	noteLadderFailure := func(err error) {
		if permanentProfileStoreError(err) {
			storeUnusable = true
		}
		if ladderFailure == nil {
			ladderFailure = err
		}
	}
	// The cap counts every ladder already on disk for this ticker-day, not just
	// this ledger's share: an intraday fill followed by an archive retry must
	// not get a second full EODMaxLadderMB.
	capBase := baseBytes
	if onDisk, err := m.writer.FillLadderBytes(ticker, date); err != nil {
		ladderDisabled = true
		noteLadderFailure(err)
		m.log("backfill", "ladder recovery disabled for %s on %s: read existing bytes: %v", ticker, dateStr, err)
	} else if onDisk > capBase {
		capBase = onDisk
	}

	// flushFills hands one endpoint's buffered chunk to the session.
	flushFills := func(endpoint string) error {
		chunk := fills[endpoint]
		if capHit || ladderDisabled {
			// Once ladders are unavailable no later chunk can be written; drop
			// the buffered ring so the rest of the parse cannot grow memory.
			fills[endpoint] = nil
			return nil
		}
		if len(chunk) == 0 {
			return nil
		}
		if session == nil {
			session, sessionErr = m.writer.OpenFillLadderSession(ticker, date, settings.EODMaxLadderMB, capBase)
			if sessionErr != nil {
				ladderDisabled = true
				noteLadderFailure(sessionErr)
				m.log("backfill", "ladder recovery disabled for %s on %s: open session: %v", ticker, dateStr, sessionErr)
				fills[endpoint] = nil
				return nil
			}
		}
		res, err := session.WriteChunk(chunk)
		if err != nil {
			// The open transaction is discarded, but any chunk committed by an
			// earlier checkpoint stays on disk; keep that committed prefix in
			// the report/ledger and keep parsing scalars.
			committed := session.CommittedResult()
			ladderDisabled = true
			noteLadderFailure(err)
			m.log("backfill", "ladder recovery disabled for %s on %s: write chunk: %v", ticker, dateStr, err)
			session.Close()
			session = nil
			report.Ladders = committed.Written
			report.LadderBytes = committed.Bytes
			report.existingLadders = committed.Existing
			ladderBytes = committed.Bytes
			fills[endpoint] = nil
			return nil
		}
		// The session's result is cumulative; report the running total.
		report.Ladders = res.Written
		report.LadderBytes = res.Bytes
		report.existingLadders = res.Existing
		ladderBytes = res.Bytes
		if res.CapHit && !capHit {
			capHit = true
			report.LadderCapHit++
			m.log("backfill", "ladder cap hit for %s on %s: kept %d ladders (%d KB), the rest of this day's ladders were dropped",
				ticker, dateStr, report.Ladders, ladderBytes/1024)
		}
		// The ring has been handed to the writer, which encodes it into the open
		// transaction; allocate a fresh one (at most 41 entries) for the next.
		fills[endpoint] = nil
		return nil
	}

	inSessionSamples := 0
	visit := func(endpoint string, sample api.HistorySample) error {
		if sample.Timestamp < open || sample.Timestamp > closeAt {
			return nil
		}
		inSessionSamples++
		rowScalars, rowProfiles := database.SplitBackfillSample(sample.Payload)
		mergeScalars(scalars, scalarRanks, sample.Timestamp, endpoint, rowScalars, settings.APISubscriptionTiers)
		if capHit || ladderDisabled {
			// Ladders are capped or their profile store is unusable; keep
			// merging scalars, but do not build or buffer ladder payloads.
			return nil
		}
		if endpoint == "" || !config.KeepProfileEndpoint(settings, endpoint) {
			return nil
		}
		// The archive is 1 Hz while ladders are sampled on the cadence, so most
		// samples are discarded. Run the cheap coverage and cadence checks first
		// and build the ladder payload only for a sample that is kept.
		if covered(liveByEndpoint[endpoint], sample.Timestamp, cadence) {
			return nil
		}
		if last, ok := lastFill[endpoint]; ok && sample.Timestamp-last < cadence-0.05 {
			return nil
		}
		payload := database.BackfillLadderPayload(rowProfiles)
		if payload == nil {
			return nil
		}
		lastFill[endpoint] = sample.Timestamp
		fills[endpoint] = append(fills[endpoint], database.LadderFill{
			Timestamp: sample.Timestamp,
			Endpoint:  endpoint,
			Payload:   payload,
		})
		if len(fills[endpoint]) >= database.ProfileFillChunkRows {
			if err := flushFills(endpoint); err != nil {
				return err
			}
		}
		return nil
	}

	// Poll ctx every visitCtxCheckEvery samples so a quit stops the parse even
	// inside one long archive entry. The parse loop checks ctx per sample too;
	// this covers the per-sample work the archive hands back in bulk. The
	// test-only hook (nil in production) lets a test drive a panic through the
	// recovery path.
	visitCount := 0
	visitWithHook := func(endpoint string, sample api.HistorySample) error {
		visitCount++
		if visitCount%visitCtxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if m.eodVisitHook != nil {
			m.eodVisitHook(endpoint, sample)
		}
		return visit(endpoint, sample)
	}

	// Reject an archive for the wrong session before a single ladder is written.
	// With ladders written through as they are decoded, the date check can no
	// longer wait until the parse finishes: by then a moved-past or unpublished
	// archive would already have added another day's rows to this one's file.
	rejectDate := func(served string) error {
		if served == "" {
			return fmt.Errorf("archive date unknown for %s", dateStr)
		}
		if served == dateStr {
			return nil
		}
		want, wantErr := time.Parse("2006-01-02", dateStr)
		got, gotErr := time.Parse("2006-01-02", served)
		if wantErr != nil || gotErr != nil {
			return nil
		}
		switch {
		case got.Before(want):
			// The server has not published this session yet. Retry later.
			return fmt.Errorf("archive still serves %s", served)
		case got.After(want):
			// The window closed. This day cannot be recovered without a Quant
			// key, so record it once instead of burning requests. Keep any rows
			// an earlier partial pass already committed.
			store.set(dateStr, ticker, record{
				Source:      "eod",
				ArchiveDate: served,
				Scalars:     baseScalars,
				Ladders:     baseLadders,
				LadderBytes: baseBytes,
				At:          time.Now(),
				Skipped:     true,
				Reason:      "archive moved past this session",
				Capped:      report.LadderCapHit > 0 || (hasPrev && prev.Capped),
				Attempts:    prev.Attempts,
			})
		}
		return fmt.Errorf("archive is for %s", served)
	}

	_, err = m.client.ReadEODArchiveObserved(ctx, ticker, dateStr, rejectDate, visitWithHook)
	if err != nil {
		// A rate limit, a not-yet-published archive, a 404 or a 503 is transient,
		// so the day is not settled and the next scheduled pass retries. The
		// attempt is still marked, so the day reads as failing instead of
		// untried while it waits for that retry.
		return fail(err)
	}

	// Flush whatever each endpoint still holds. Endpoints are visited in sorted
	// order so the last, partial chunk of a day lands in a deterministic order.
	endpoints := make([]string, 0, len(fills))
	for endpoint := range fills {
		endpoints = append(endpoints, endpoint)
	}
	sort.Strings(endpoints)
	for _, endpoint := range endpoints {
		if err := flushFills(endpoint); err != nil {
			return fail(err)
		}
	}
	// Commit the fill session: every chunk flushed during the parse becomes
	// visible at once, exactly as the old single full-day batch did.
	if session != nil {
		res, err := session.Commit()
		report.Ladders = res.Written
		report.LadderBytes = res.Bytes
		report.existingLadders = res.Existing
		if err != nil {
			// A failed ladder commit must not lose the chart scalars or the
			// chunks an earlier checkpoint already committed: keep the
			// committed prefix in the report, log the failure and continue
			// writing the scalar rows.
			committed := session.CommittedResult()
			ladderDisabled = true
			noteLadderFailure(err)
			m.log("backfill", "ladder recovery disabled for %s on %s: commit: %v", ticker, dateStr, err)
			report.Ladders = committed.Written
			report.LadderBytes = committed.Bytes
			report.existingLadders = committed.Existing
			ladderBytes = committed.Bytes
		}
	}
	// The scalars map is small (one row per second, ~20 fields) and is written
	// once here; only the ladders needed streaming.
	if err := m.writeRecovered(ticker, date, settings, scalars, nil, report, database.RowSourceEOD); err != nil {
		return fail(err)
	}
	if report.Scalars > 0 || report.Ladders > 0 || report.existingScalars > 0 || report.existingLadders > 0 {
		// Rows just written (or found already on disk by the retry) did not
		// exist when an earlier majors fill settled this day; clear that record
		// so processTickerEOD fills the new bars.
		store.forgetMajorsState(dateStr, ticker)
	}
	// A transient coverage or ladder-store failure disabled the ladder writes
	// while the scalars (and any committed ladder prefix) were still recovered.
	// That is partial progress, not a complete day: the archive serves only the
	// latest session, so settling without the ladders would lose them for good.
	// Keep what was written, record progress, and leave the day unsettled so the
	// next pass retries. A store that cannot be used at all keeps the
	// scalar-only fallback and settles as before.
	if ladderFailure != nil && !storeUnusable {
		if report.Scalars > 0 || report.Ladders > 0 || report.LadderBytes > 0 {
			store.progress(dateStr, ticker, report.Scalars, report.Ladders, report.LadderBytes)
		}
		failErr := fmt.Errorf("ladder recovery incomplete for %s: %w", dateStr, ladderFailure)
		if ctx.Err() == nil {
			store.attempt(dateStr, ticker, failErr.Error())
		}
		return recoveryResult{scalars: report.Scalars, ladders: report.Ladders, bytes: report.LadderBytes, requests: 1, capHit: report.LadderCapHit, err: failErr}
	}
	// A settled day is never retried. If the pass recovered nothing — every
	// sample filtered out, or a payload whose timestamp key was missing — that
	// is a silent parse failure, not a completed download, so leave the day
	// open and let the next pass retry instead of recording success.
	if report.Scalars+report.Ladders == 0 {
		if inSessionSamples > 0 && (baseScalars > 0 || baseLadders > 0 || report.existingScalars > 0 || report.existingLadders > 0) {
			// The archive carried in-session rows and either the ledger shows
			// earlier progress or the rewrite found those rows already on disk
			// (a crash after commit but before the ledger settled). Settle
			// instead of re-downloading forever. Without ledger progress or
			// existing rows, a rejected/empty archive must not be recorded as
			// complete.
			scalars := baseScalars
			if report.existingScalars > scalars {
				scalars = report.existingScalars
			}
			ladders := baseLadders
			if report.existingLadders > ladders {
				ladders = report.existingLadders
			}
			store.set(dateStr, ticker, record{
				Source:      "eod",
				ArchiveDate: dateStr,
				Scalars:     scalars,
				Ladders:     ladders,
				LadderBytes: capBase,
				Capped:      report.LadderCapHit > 0 || (hasPrev && prev.Capped),
				Attempts:    prev.Attempts,
				At:          time.Now(),
			})
			return recoveryResult{requests: 1}
		}
		err := fmt.Errorf("archive for %s recovered no rows", dateStr)
		if ctx.Err() == nil {
			store.attempt(dateStr, ticker, err.Error())
		}
		return recoveryResult{requests: 1, capHit: report.LadderCapHit, err: err}
	}
	// Preserve how often the day was attempted before it settled, but clear the
	// error: a settled day derives from its counters, and a stale LastError
	// would keep it reading as unsettled.
	attempts := 0
	if prev, ok := store.record(dateStr, ticker); ok {
		attempts = prev.Attempts
	}
	totalScalars := baseScalars
	if report.existingScalars > totalScalars {
		totalScalars = report.existingScalars
	}
	totalLadders := baseLadders
	if report.existingLadders > totalLadders {
		totalLadders = report.existingLadders
	}
	store.set(dateStr, ticker, record{
		Source:      "eod",
		ArchiveDate: dateStr,
		Scalars:     totalScalars + report.Scalars,
		Ladders:     totalLadders + report.Ladders,
		LadderBytes: capBase + report.LadderBytes,
		// A capped day is recorded as capped, not left open. The per-day byte
		// cap is a deliberate bound on how much one ticker-day may add; retrying
		// would download the whole archive again, and because the cap is applied
		// per batch, keep adding another cap's worth until the archive rolls off.
		// So it stays settled, but the record carries the truncation so a capped
		// day is not mistaken for a complete one.
		Capped:   report.LadderCapHit > 0 || (hasPrev && prev.Capped),
		Attempts: attempts,
		At:       time.Now(),
	})
	return recoveryResult{scalars: report.Scalars, ladders: report.Ladders, bytes: report.LadderBytes, requests: 1, capHit: report.LadderCapHit}
}

// writeRecovered writes the chart rows first, then the ladders into the
// additive fill table. Neither write can change a live row or a live chain.
func (m *Manager) writeRecovered(ticker string, date time.Time, settings *config.Settings, scalars map[float64]map[string]interface{}, fills []database.LadderFill, report *Report, source int) error {
	// Ladders first: if the scalar write then fails, the chart still has a gap,
	// so the next intraday sweep retries the pair. The reverse order would make
	// the chart look covered and leave the ladders missing forever.
	if len(fills) > 0 {
		spent, err := m.writer.FillLadderBytes(ticker, date)
		if err != nil {
			return fmt.Errorf("read existing ladder bytes: %w", err)
		}
		res, err := m.writer.WriteFillLadderChunks(ticker, date, [][]database.LadderFill{fills}, settings.EODMaxLadderMB, spent)
		if err != nil {
			// The write is one transaction; a returned error means its rows
			// were rolled back and must not be counted as recovered.
			return fmt.Errorf("ladders: %w", err)
		}
		report.Ladders += res.Written
		report.existingLadders += res.Existing
		report.LadderBytes += res.Bytes
		if res.CapHit {
			report.LadderCapHit += 1
			m.log("backfill", "ladder cap hit for %s on %s: kept %d ladders (%d KB), the rest of this day's ladders were dropped",
				ticker, date.Format("2006-01-02"), res.Written, res.Bytes/1024)
		}
	}
	rows := flattenScalars(scalars)
	if len(rows) > 0 {
		res, err := m.writer.WriteBackfillScalarsResult(ticker, date, rows, source)
		report.Scalars += res.Written
		report.existingScalars += res.Existing
		if err != nil {
			return fmt.Errorf("chart rows: %w", err)
		}
	}
	return nil
}

func (m *Manager) state(settings *config.Settings) *stateStore {
	path := filepath.Join(database.DataRoot(settings.DataDirectory), "eod-state.json")
	m.mu.Lock()
	defer m.mu.Unlock()
	if store, ok := m.states[path]; ok {
		return store
	}
	store := newStateStore(path)
	m.states[path] = store
	return store
}

// mergeScalars folds one recovered snapshot into the rows for a day, applying
// the same shared-column rule the live coordinator uses (keepChartScalar): when
// the account's tiers name a single owner for a chart column, only that
// endpoint may write it. The archive visits classic and state files for the
// same timestamp, and the state model reports these as 0 (or as the 1 DTE
// level), so a rank-only merge lets state fill a column classic failed to
// provide. A field with no fixed owner, or an empty endpoint (the non-zip
// stream fallback), keeps last-write-wins.
func mergeScalars(into map[float64]map[string]interface{}, ranks map[float64]map[string]int, ts float64, endpoint string, scalars map[string]interface{}, tiers []string) {
	if len(scalars) == 0 {
		return
	}
	row, ok := into[ts]
	if !ok {
		row = make(map[string]interface{}, len(scalars))
		into[ts] = row
	}
	rowRanks := ranks[ts]
	if rowRanks == nil {
		rowRanks = make(map[string]int)
		ranks[ts] = rowRanks
	}
	for key, value := range scalars {
		if endpoint != "" {
			if owners, owned := api.ChartScalarSource(key); owned {
				if len(tiers) == 0 {
					// No tier information: fall back to lowest-rank-present-wins,
					// the same fallback keepChartScalar takes for a bare
					// coordinator.
					rank, allowed := owners[endpoint]
					if !allowed {
						continue
					}
					if prev, seen := rowRanks[key]; seen && rank >= prev {
						continue
					}
					rowRanks[key] = rank
				} else {
					// Strict ownership: only the column's owner for these tiers
					// may write it, and it writes each column once per timestamp.
					owner, hasOwner := api.OwnerEndpoint(key, tiers)
					if !hasOwner || endpoint != owner {
						continue
					}
					if _, seen := rowRanks[key]; seen {
						continue
					}
					rowRanks[key] = owners[endpoint]
				}
			}
		}
		row[key] = value
	}
	// Allocating the row before knowing a field is accepted left empty maps in
	// scalars; the writer then stamped them with src and created a hole bar.
	if len(row) == 0 {
		delete(into, ts)
		delete(ranks, ts)
	}
}

func flattenScalars(rows map[float64]map[string]interface{}) []database.BackfillRow {
	out := make([]database.BackfillRow, 0, len(rows))
	for ts, scalars := range rows {
		out = append(out, database.BackfillRow{Timestamp: ts, Scalars: scalars})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp < out[j].Timestamp })
	return out
}

// parseClock reads "HH:MM" in ET, falling back to the default time.
func parseClock(value string, fallbackHour, fallbackMinute int) (int, int) {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallbackHour, fallbackMinute
	}
	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 {
		return fallbackHour, fallbackMinute
	}
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return fallbackHour, fallbackMinute
	}
	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return fallbackHour, fallbackMinute
	}
	return hour, minute
}

func isRateLimited(err error) bool {
	var limited *api.RateLimitError
	return errors.As(err, &limited)
}

func isSubscriptionDenied(err error) bool {
	var denied *api.SubscriptionError
	return errors.As(err, &denied)
}

// etaSuffix projects when the pass finishes from linear progress, formatted for
// a log line. done is the number of tickers completed; total is the queue size.
func etaSuffix(started time.Time, done, total int) string {
	if done <= 0 || total <= 0 || done >= total {
		return ""
	}
	elapsed := time.Since(started)
	if elapsed <= 0 {
		return ""
	}
	eta := started.Add(elapsed * time.Duration(total) / time.Duration(done))
	return fmt.Sprintf(" (ETA %s)", eta.Format("15:04:05 MST"))
}
