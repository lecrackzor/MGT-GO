package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"market-terminal/internal/backfill"
	"market-terminal/internal/config"
	"market-terminal/internal/coordinator"
	"market-terminal/internal/database"
	"market-terminal/internal/platform"
	"market-terminal/internal/utils"
)

func (a *App) watchMarketClose() {
	if a.ctx == nil {
		return
	}
	ctx := a.bgCtx
	if ctx == nil {
		ctx = a.ctx
	}
	// This loop is deliberately not in bgWG: on quit it calls app.Quit(), and
	// ServiceShutdown waits for bgWG before returning; waiting for a loop that
	// is itself blocked in Quit deadlocks shutdown. It only touches the writer
	// via fillTodayBeforeQuit, which joins bgWG itself.
	go a.marketCloseLoop(ctx)
}

func (a *App) marketCloseLoop(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	seenOpen := utils.IsMarketOpen()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			settings := a.settingsManager.GetSettings()
			enabled := settings != nil && settings.CloseAfterMarketClose
			open := utils.IsMarketOpen()
			quit, nextSeen := utils.ShouldQuitAfterClose(enabled, seenOpen, open)
			seenOpen = nextSeen
			if quit {
				a.fillTodayBeforeQuit()
				a.requestQuit("Market closed. Close after the market closes is on.")
				return
			}
		}
	}
}

// fillTodayBeforeQuit closes the session's gaps from the intraday history route
// before the app exits. It is bounded so a slow or rate limited API cannot hold
// the quit; the archive pass covers whatever is left on the next start.
func (a *App) fillTodayBeforeQuit() {
	if a.backfillManager == nil {
		return
	}
	settings := a.settingsManager.GetSettings()
	if settings == nil || !settings.EODBackfillEnabled || !settings.IntradayBackfillEnabled {
		return
	}
	if !a.recoveryAllowed() {
		utils.Logf("[system] History gap fill before quit skipped: recovery is paused by the disk floor")
		return
	}
	if !a.addBackground() {
		return
	}
	defer a.bgWG.Done()
	base := a.bgCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, 3*time.Minute)
	defer cancel()
	report := a.backfillManager.FillToday(ctx)
	utils.Logf("[system] History gap fill before quit: %d tickers, %d requests, %d rows, %d ladders",
		report.Tickers, report.Requests, report.Scalars, report.Ladders)
}

// watchBackfill recovers the last completed session at startup and runs the
// archive pass after the configured evening time while the app is still open.
//
// The 30 s loop keeps running even when free space is below the floor (or the
// floor is disabled, which is the default). It holds recovery instead of
// returning, records the pause durably, and resumes the catch-up automatically
// once space returns: a session missed while the disk was full must not be lost
// for the rest of the run.
func (a *App) watchBackfill() {
	if a.ctx == nil || a.backfillManager == nil {
		return
	}
	a.ensureRecoveryController()
	ctx := a.bgCtx
	if ctx == nil {
		ctx = a.ctx
	}
	if !a.addBackground() {
		return
	}
	go func() {
		defer a.bgWG.Done()
		a.backfillLoop(ctx)
	}()
}

// addBackground registers a recovery goroutine unless shutdown has already
// begun. Adding under bgLock makes the Add/Wait handoff safe.
func (a *App) addBackground() bool {
	a.bgLock.Lock()
	defer a.bgLock.Unlock()
	if a.bgStop {
		return false
	}
	a.bgWG.Add(1)
	return true
}

// ensureRecoveryController builds the shared disk-floor gate once. Direct
// recovery entry points (settings enable, fill-before-quit) use the same gate
// as the loop, so the "recovery paused" promise cannot be bypassed.
func (a *App) ensureRecoveryController() *recoveryController {
	a.recoveryLock.Lock()
	defer a.recoveryLock.Unlock()
	if a.recoveryController == nil {
		a.recoveryController = newRecoveryController()
		if settings := a.settingsManager.GetSettings(); settings != nil {
			a.recoveryController.gate.restore(settings.DataDirectory)
		}
	}
	return a.recoveryController
}

// recoveryAllowed probes the configured disk floor without starting a pass. A
// probe error keeps the previous pause state, matching recoveryGate.Check.
func (a *App) recoveryAllowed() bool {
	if a.backfillManager == nil || a.settingsManager == nil {
		return false
	}
	settings := a.settingsManager.GetSettings()
	if settings == nil {
		return false
	}
	controller := a.ensureRecoveryController()
	ok, err := controller.gate.Allowed(settings.DataDirectory, settings.MinFreeGB)
	if err != nil {
		utils.Logf("[system] Disk watermark check failed: %v", err)
	}
	return ok
}

func (a *App) backfillLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	nextIngestLog := time.Now().Add(time.Minute)
	for {
		settings := a.settingsManager.GetSettings()
		dataDir, minGB := "", 0
		if settings != nil {
			dataDir = settings.DataDirectory
			minGB = settings.MinFreeGB
		}
		plan, err := a.recoveryController.plan(dataDir, minGB)
		if err != nil {
			utils.Logf("[system] Disk watermark check failed: %v", err)
		}
		if plan.Paused {
			if plan.JustPaused {
				info := a.recoveryController.gate.Status()
				msg := fmt.Sprintf("Recovery paused: %s. Intraday gap fill and the majors catch-up resume when free space returns. No data was deleted.", info.Reason)
				utils.Logf("[system] %s", msg)
				a.debugPrint(msg, "system")
			}
		} else {
			if plan.RunCatchUp {
				a.backfillManager.CatchUp(ctx)
			}
			// Top up historical major levels on every unpaused iteration. The
			// leader's date-keyed interval gate decides whether it actually
			// runs, so a transient/no-key abort at startup is retried later
			// instead of waiting for the next restart. The feed keeps only a
			// few days, so a backlog has to be taken while it is still served.
			a.backfillManager.FillMajorsCatchUp(ctx)
			now := time.Now()
			// CatchUp already attempted the same archive session in this
			// iteration. Running RunEODIfDue immediately after it would make a
			// second archive request after a startup failure, bypassing the
			// fifteen-minute throttle. The next tick handles retries.
			if !plan.RunCatchUp {
				a.backfillManager.RunEODIfDue(ctx, now)
			}
			a.backfillManager.RunIntradayIfDue(ctx, now)
			if !now.Before(nextIngestLog) {
				nextIngestLog = now.Add(time.Minute)
				a.logIngestStats()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// backfillAfterEnable attempts archive recovery for tickers that were just
// enabled. It runs in the background and is safe at any time: the manager
// refuses to start while another pass is running, and the ledger skips tickers
// whose session is already recovered.
func (a *App) backfillAfterEnable() {
	if a.backfillManager == nil {
		return
	}
	if !a.recoveryAllowed() {
		utils.Logf("[system] Recovery for newly enabled ticker(s) skipped: disk floor is active")
		return
	}
	ctx := a.bgCtx
	if ctx == nil {
		ctx = a.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.backfillManager.CatchUpForced(ctx)
}

// BackfillStatusView flattens the last recovery pass and the disk-floor pause
// into one payload, so the header can say "recovery paused: N GB free" instead
// of showing an idle chip while nothing runs.
type BackfillStatusView struct {
	backfill.Report
	Paused      bool      `json:"paused"`
	PauseReason string    `json:"pause_reason,omitempty"`
	FreeGB      float64   `json:"free_gb,omitempty"`
	MinGB       int       `json:"min_gb,omitempty"`
	PausedSince time.Time `json:"paused_since,omitempty"`
}

// BackfillStatus is served to the UI so a recovery pass or a disk-floor pause
// is visible.
func (a *App) BackfillStatus() interface{} {
	if a.backfillManager == nil {
		return nil
	}
	view := BackfillStatusView{Report: a.backfillManager.Status()}
	a.recoveryLock.Lock()
	controller := a.recoveryController
	a.recoveryLock.Unlock()
	if controller != nil {
		info := controller.gate.Status()
		view.Paused = info.Paused
		view.PauseReason = info.Reason
		view.FreeGB = info.FreeGB
		view.MinGB = info.MinGB
		view.PausedSince = info.Since
	}
	return view
}

// BackfillIncomplete serves /api/ledger-incomplete: the retained ticker-days
// whose ledger record is not complete, so the header badge can show a capped or
// unsettled day from an earlier pass that the current pass's chip would hide.
func (a *App) BackfillIncomplete() []backfill.IncompleteDayView {
	if a.backfillManager == nil {
		return []backfill.IncompleteDayView{}
	}
	return a.backfillManager.IncompleteDays()
}

// IngestStats is served to the UI and logged once a minute: how many samples
// the ingest gate accepted and why it rejected the rest, per ticker. A large
// RejectedOutOfSession for a ticker is the pre-open misfile showing up live.
func (a *App) IngestStats() interface{} {
	if a.coordinator == nil {
		return nil
	}
	return a.coordinator.IngestSnapshot()
}

// WriterHealth reports, per ticker, the newest committed vendor timestamp and
// the write-error count (MGT-019). The main header greys/reds a chip when a
// ticker stops committing during a session.
func (a *App) WriterHealth() interface{} {
	if a.dataWriter == nil {
		return nil
	}
	return a.dataWriter.WriterHealthSnapshot()
}

// HealthStatus is everything the header needs to say whether the feed is
// trustworthy right now: the server clock (so a chart window ages the feed
// against the backend, not its own clock), whether the session is open, the
// per-ticker write health of D1/MGT-019, and the ingest-gate counters of
// MGT-003. It is the one payload both windows poll.
type HealthStatus struct {
	Now        float64                 `json:"now"`
	MarketOpen bool                    `json:"market_open"`
	Tickers    []string                `json:"tickers"`
	Writer     database.WriterHealth   `json:"writer"`
	Ingest     coordinator.IngestStats `json:"ingest"`
}

// HealthStatus serves the feed/write health the header renders. The counters
// already exist; this binding is what puts them on screen instead of leaving
// them in the log.
func (a *App) HealthStatus() HealthStatus {
	h := HealthStatus{
		Now:        float64(time.Now().Unix()),
		MarketOpen: utils.IsMarketOpen(),
		Tickers:    []string{},
		Writer: database.WriterHealth{
			LastCommitted: map[string]float64{},
			WriteErrors:   map[string]int64{},
		},
		Ingest: newIngestSnapshot(),
	}
	if a.settingsManager != nil {
		if settings := a.settingsManager.GetSettings(); settings != nil {
			h.Tickers = getLiveTickers(settings)
		}
	}
	if a.dataWriter != nil {
		h.Writer = a.dataWriter.WriterHealthSnapshot()
	}
	if a.coordinator != nil {
		h.Ingest = a.coordinator.IngestSnapshot()
	}
	return h
}

// newIngestSnapshot allocates the counter maps so an app without a coordinator
// still answers with empty objects instead of JSON null.
func newIngestSnapshot() coordinator.IngestStats {
	empty := func() map[string]int64 { return map[string]int64{} }
	return coordinator.IngestStats{
		Accepted:             empty(),
		RejectedStale:        empty(),
		RejectedOutOfSession: empty(),
		RejectedNoTimestamp:  empty(),
		PlaceholderZero:      empty(),
		OwnerMissing:         empty(),
	}
}

// logIngestStats writes one [INGEST] line when any reject or placeholder count
// is non-zero, so the counters of any ticker with a problem are visible without
// opening the report.
func (a *App) logIngestStats() {
	if a.coordinator == nil {
		return
	}
	s := a.coordinator.IngestSnapshot()
	sum := func(m map[string]int64) int64 {
		var n int64
		for _, v := range m {
			n += v
		}
		return n
	}
	accepted := sum(s.Accepted)
	rejects := [5]int64{
		sum(s.RejectedStale),
		sum(s.RejectedOutOfSession),
		sum(s.RejectedNoTimestamp),
		sum(s.PlaceholderZero),
		sum(s.OwnerMissing),
	}
	if rejects[0]+rejects[1]+rejects[2]+rejects[3]+rejects[4] == 0 {
		return
	}
	a.ingestLogLock.Lock()
	if a.ingestLogKnown && rejects == a.ingestLogTotals {
		a.ingestLogLock.Unlock()
		return
	}
	a.ingestLogTotals = rejects
	a.ingestLogKnown = true
	a.ingestLogLock.Unlock()
	utils.Logf("[INGEST] accepted=%d stale=%d out_of_session=%d no_ts=%d placeholder_zero=%d owner_missing=%d",
		accepted, rejects[0], rejects[1], rejects[2], rejects[3], rejects[4])
}

func (a *App) requestQuit(reason string) {
	a.shutdownLock.Lock()
	if a.shuttingDown {
		a.shutdownLock.Unlock()
		return
	}
	a.shuttingDown = true
	a.shutdownLock.Unlock()
	utils.Logf("[system] %s", reason)
	if app, ok := a.appRef.(*application.App); ok && app != nil {
		app.Quit()
	}
}

func (a *App) syncAutoStart(settings *config.Settings) {
	enabled := settings != nil && settings.StartBeforeMarketOpen
	_, offset := time.Now().Zone()
	// A save that does not touch this setting must not spawn schtasks: the
	// settings window now closes as soon as the save returns. The local UTC
	// offset is part of the cache key because a DST change moves the local
	// clock the Windows task is written in.
	a.autoStartLock.Lock()
	if a.autoStartKnown && a.autoStartEnabled == enabled && a.autoStartOffset == offset {
		a.autoStartLock.Unlock()
		return
	}
	a.autoStartLock.Unlock()
	if err := platform.SyncAutoStart(enabled); err != nil {
		utils.Logf("[system] start before the open: %v", err)
		return
	}
	a.autoStartLock.Lock()
	a.autoStartKnown = true
	a.autoStartEnabled = enabled
	a.autoStartOffset = offset
	a.autoStartLock.Unlock()
}

// syncArchiveTask keeps the headless archive scheduled task in step with the
// setting, only touching schtasks when the flag or the run time changed.
func (a *App) syncArchiveTask(settings *config.Settings) {
	// The headless runner exits immediately when EOD recovery is disabled, so a
	// task enabled in that state would only wake up to do nothing.
	enabled := settings != nil && settings.ArchiveTaskEnabled && settings.EODBackfillEnabled
	timeStr := "17:15"
	if settings != nil && strings.TrimSpace(settings.ArchiveTaskTime) != "" {
		timeStr = strings.TrimSpace(settings.ArchiveTaskTime)
	}
	_, offset := time.Now().Zone()
	a.archiveTaskLock.Lock()
	if a.archiveTaskKnown && a.archiveTaskEnabled == enabled && a.archiveTaskTime == timeStr && a.archiveTaskOffset == offset {
		a.archiveTaskLock.Unlock()
		return
	}
	a.archiveTaskLock.Unlock()
	if err := platform.SyncArchive(enabled, timeStr); err != nil {
		if errors.Is(err, platform.ErrScheduleBusy) {
			// The task is running its pass right now; do not cache the new
			// definition as applied. The next settings save or startup retries.
			utils.Logf("[system] scheduled archive run: task is running; deferring definition refresh")
			return
		}
		utils.Logf("[system] scheduled archive run: %v", err)
		return
	}
	a.archiveTaskLock.Lock()
	a.archiveTaskKnown = true
	a.archiveTaskEnabled = enabled
	a.archiveTaskTime = timeStr
	a.archiveTaskOffset = offset
	a.archiveTaskLock.Unlock()
}
