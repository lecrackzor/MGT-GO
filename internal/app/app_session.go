package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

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
	go a.marketCloseLoop(a.ctx)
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	report := a.backfillManager.FillToday(ctx)
	utils.Logf("[system] History gap fill before quit: %d tickers, %d requests, %d rows, %d ladders",
		report.Tickers, report.Requests, report.Scalars, report.Ladders)
}

// watchBackfill recovers the last completed session at startup and runs the
// archive pass after the configured evening time while the app is still open.
func (a *App) watchBackfill() {
	if a.ctx == nil || a.backfillManager == nil {
		return
	}
	go func() {
		// A full disk is why the archive pass is held, not a reason to prune.
		// Skip the recovery work and say so; collection data is never deleted.
		if settings := a.settingsManager.GetSettings(); settings != nil {
			ok, freeGB, minGB, err := database.DiskWatermarkStatus(settings.DataDirectory, settings.MinFreeGB)
			if err != nil {
				utils.Logf("[system] Disk watermark check failed: %v", err)
			} else if !ok {
				utils.Logf("[system] Archive pass held: only %.1f GB free, floor is %d GB. No data was deleted.", freeGB, minGB)
				a.debugPrint(fmt.Sprintf("Archive pass held: %.1f GB free, floor %d GB", freeGB, minGB), "system")
				return
			}
		}
		a.backfillManager.CatchUp(a.ctx)
		// After the archive catch-up, top up the historical major levels for
		// any recent session that still has empty columns. The feed keeps only
		// a few days, so a backlog has to be taken while it is still served;
		// the ledger stops the sweep from asking for a settled day again.
		a.backfillManager.FillMajorsCatchUp(a.ctx)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		nextIngestLog := time.Now().Add(time.Minute)
		for {
			select {
			case <-a.ctx.Done():
				return
			case now := <-ticker.C:
				a.backfillManager.RunEODIfDue(a.ctx, now)
				a.backfillManager.RunIntradayIfDue(a.ctx, now)
				if !now.Before(nextIngestLog) {
					nextIngestLog = now.Add(time.Minute)
					a.logIngestStats()
				}
			}
		}
	}()
}

// backfillAfterEnable attempts archive recovery for tickers that were just
// enabled. It runs in the background and is safe at any time: the manager
// refuses to start while another pass is running, and the ledger skips tickers
// whose session is already recovered.
func (a *App) backfillAfterEnable() {
	if a.backfillManager == nil {
		return
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.backfillManager.CatchUp(ctx)
}

// BackfillStatus is served to the UI so a recovery pass is visible.
func (a *App) BackfillStatus() interface{} {
	if a.backfillManager == nil {
		return nil
	}
	return a.backfillManager.Status()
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
		Writer: database.WriterHealth{
			LastCommitted: map[string]float64{},
			WriteErrors:   map[string]int64{},
		},
		Ingest: newIngestSnapshot(),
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
	if sum(s.RejectedStale)+sum(s.RejectedOutOfSession)+sum(s.RejectedNoTimestamp)+sum(s.PlaceholderZero)+sum(s.OwnerMissing) == 0 {
		return
	}
	utils.Logf("[INGEST] accepted=%d stale=%d out_of_session=%d no_ts=%d placeholder_zero=%d owner_missing=%d",
		sum(s.Accepted), sum(s.RejectedStale), sum(s.RejectedOutOfSession),
		sum(s.RejectedNoTimestamp), sum(s.PlaceholderZero), sum(s.OwnerMissing))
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
	// A save that does not touch this setting must not spawn schtasks: the
	// settings window now closes as soon as the save returns.
	a.autoStartLock.Lock()
	if a.autoStartKnown && a.autoStartEnabled == enabled {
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
	a.autoStartLock.Unlock()
}

// syncArchiveTask keeps the headless archive scheduled task in step with the
// setting, only touching schtasks when the flag or the run time changed.
func (a *App) syncArchiveTask(settings *config.Settings) {
	enabled := settings != nil && settings.ArchiveTaskEnabled
	timeStr := "17:15"
	if settings != nil && strings.TrimSpace(settings.ArchiveTaskTime) != "" {
		timeStr = strings.TrimSpace(settings.ArchiveTaskTime)
	}
	a.archiveTaskLock.Lock()
	if a.archiveTaskKnown && a.archiveTaskEnabled == enabled && a.archiveTaskTime == timeStr {
		a.archiveTaskLock.Unlock()
		return
	}
	a.archiveTaskLock.Unlock()
	if err := platform.SyncArchive(enabled, timeStr); err != nil {
		utils.Logf("[system] scheduled archive run: %v", err)
		return
	}
	a.archiveTaskLock.Lock()
	a.archiveTaskKnown = true
	a.archiveTaskEnabled = enabled
	a.archiveTaskTime = timeStr
	a.archiveTaskLock.Unlock()
}
