// Package archiverun implements the --archive-run entry point: a windowless
// pass that recovers the latest session from the end-of-day archive.
package archiverun

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/backfill"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/majors"
	"market-terminal/internal/platform"
	"market-terminal/internal/utils"
)

// Run is the --archive-run entry point. It runs with no window: it recovers the
// latest session from the end-of-day archive for every enabled ticker, retrying
// until the archive is published or the 19:00 ET cutoff, then shuts down. The
// scheduled task invokes it so a machine that is normally off after hours still
// gathers the day's data.
func Run() {
	platform.Hide()

	settingsManager := config.NewSettingsManager("")
	settings, err := settingsManager.LoadSettings()
	if err != nil || settings == nil {
		// No logger is initialized yet: print to stderr without lazily creating
		// ./logs, and exit nonzero so systemd Restart=on-failure / the Windows
		// task retries a transient settings read failure instead of treating
		// the skipped pass as a clean success.
		fmt.Fprintf(os.Stderr, "[archive-run] ERROR: failed to load settings: %v\n", err)
		os.Exit(1)
	}
	if settings.EnableLogging {
		utils.InstallCrashOutput()
		if err := utils.InitLogger("./logs"); err == nil {
			utils.Logf("[archive-run] File logger initialized")
		}
	} else {
		// Console-only logger so Logf does not lazily create ./logs when file
		// logging is disabled.
		utils.InitConsoleLogger()
	}
	if !settings.EODBackfillEnabled {
		utils.Logf("[archive-run] EOD backfill is disabled; nothing to do")
		return
	}
	if ok, freeGB, floorGB, err := database.DiskWatermarkStatus(settings.DataDirectory, settings.MinFreeGB); err != nil {
		utils.Logf("[archive-run] disk watermark check failed: %v", err)
	} else if !ok {
		utils.Logf("[archive-run] recovery paused: %.1f GB free, floor is %d GB; exiting", freeGB, floorGB)
		return
	}

	debugOn := func(category string) bool {
		return category == "error" || category == "system" || category == "backfill"
	}
	debugPrint := func(msg, category string) {
		if debugOn(category) {
			utils.Logf("[%s] %s", category, msg)
		}
	}

	client := api.NewClient(settings.APITKey, debugPrint)
	client.SetDebugGate(debugOn)
	defer client.Close()
	writer := database.NewDataWriter(settings, debugPrint)
	writer.SetDebugGate(debugOn)
	defer writer.Close()
	loader := database.NewDataLoader(settings, debugPrint)
	loader.SetDebugGate(debugOn)
	defer loader.Close()

	manager := backfill.New(client, writer, settingsManager.GetSettings, debugPrint)
	majorStore := majors.New(client, writer, loader, settingsManager.GetSettings)
	manager.SetMajorLevelStore(majorStore.Sync)

	// The archive serves exactly one report: the latest completed session. On a
	// weekday after 17:00 ET that is today; on a weekend it is Friday. Recovering
	// anything older is impossible without a Quant key, so only the latest date
	// is attempted here (unlike the interactive CatchUp, which also probes the
	// previous day and records it as unavailable).
	location := utils.GetMarketTimezone()
	now := time.Now().In(location)
	// A Persistent timer or StartWhenAvailable task can catch up hours after
	// its trigger. Target the session the server is serving now, not today's
	// not-yet-published export.
	date, ok := backfill.ArchiveSessionServedAt(now, settings.ArchiveTaskTime)
	if !ok {
		utils.Logf("[archive-run] no archive session is currently in its publication window; exiting")
		return
	}
	deadline := archiveRunDeadline(date, settings.ArchiveTaskTime, location, now)
	dateStr := date.Format("2006-01-02")
	utils.Logf("[archive-run] recovering %s for %d enabled ticker(s)", dateStr, len(config.GetEnabledTickers(settings.TickerConfigs)))

	// systemd stop and Ctrl+C should let the pass abort and run the deferred
	// writer/client/spool cleanup instead of dying mid-transaction.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// incomplete records that this run ended with work left so the scheduler
	// can retry; a silent exit 0 made a failed recovery look successful.
	incomplete := false
retryLoop:
	for {
		now := time.Now().In(location)
		if !now.Before(deadline) {
			utils.Logf("[archive-run] reached the %s ET cutoff before a pass could run; exiting", deadline.Format("15:04"))
			incomplete = true
			break
		}
		report := manager.RunEOD(ctx, date)
		if report.Busy {
			utils.Logf("[archive-run] another recovery process is active; waiting before retrying")
		} else {
			utils.Logf("[archive-run] pass %s: %d tickers processed, %d recovered, %d failed, %d deferred, %d scalars, %d ladders, %d skipped",
				dateStr, report.Tickers, report.Recovered, report.Failed, report.Deferred, report.Scalars, report.Ladders, len(report.Skipped))
		}

		if !report.Busy && report.Failed == 0 && report.Deferred == 0 && len(report.Skipped) == 0 {
			utils.Logf("[archive-run] all tickers recovered; exiting")
			break
		}

		pending := len(report.Skipped) + report.Deferred
		if report.Failed > len(report.Skipped) {
			// Lock/spool failures set Failed without a per-ticker Skipped entry.
			pending += report.Failed - len(report.Skipped)
		}
		now = time.Now().In(location)
		if !now.Before(deadline) {
			if report.Busy {
				utils.Logf("[archive-run] reached the %s ET cutoff while another recovery process was active; exiting",
					deadline.Format("15:04"))
			} else {
				utils.Logf("[archive-run] reached the %s ET cutoff with %d ticker(s) not recovered or deferred; exiting",
					deadline.Format("15:04"), pending)
			}
			incomplete = pending > 0 || report.Failed > 0 || report.Busy
			break
		}

		// The archive may not be published yet, another process may own the
		// pass, or a failing ticker may be in retry backoff. Wait, then retry
		// the tickers the ledger has not recorded, but never sleep past the
		// deadline and start another pass after it.
		wait := 5 * time.Minute
		if until := deadline.Sub(now); until < wait {
			wait = until
		}
		if wait <= 0 {
			break
		}
		if report.Busy {
			utils.Logf("[archive-run] another recovery process is active; retrying in %s", wait.Round(time.Second))
		} else {
			utils.Logf("[archive-run] %d ticker(s) not recovered yet; retrying in %s", pending, wait.Round(time.Second))
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			incomplete = true
			break retryLoop
		}
	}

	// Close the reader pool before the writer so its final TRUNCATE checkpoint
	// is not blocked by a read-only handle still holding a WAL read mark.
	// Attempt both closes even if the first fails: a failed reader close must
	// not skip the writer's WAL checkpoint. A close failure or unfinished work
	// exits non-zero so the scheduler retries.
	closeFailed := false
	if err := loader.Close(); err != nil {
		utils.Logf("[archive-run] ERROR: closing reader pool: %v", err)
		closeFailed = true
	}
	if err := writer.Close(); err != nil {
		utils.Logf("[archive-run] ERROR: closing writer: %v", err)
		closeFailed = true
	}
	if incomplete || closeFailed {
		os.Exit(1)
	}
}

// archiveDeadline keeps the headless retry window aligned with the configured
// start time. The default 17:15 run retries until 19:00 ET; a deliberately
// later configured run gets the same two-hour budget instead of hitting a
// cutoff that is already in its past.
func archiveDeadline(date time.Time, configured string, loc *time.Location) time.Time {
	y, m, d := date.In(loc).Date()
	hour, minute := parseArchiveClock(configured)
	start := time.Date(y, m, d, hour, minute, 0, 0, loc)
	deadline := time.Date(y, m, d, 19, 0, 0, 0, loc)
	if !deadline.After(start) {
		// A run configured at or after 19:00 must not have a zero/negative
		// retry window. The normal 17:15 run keeps the 19:00 cutoff.
		deadline = start.Add(2 * time.Hour)
	}
	return deadline
}

// archiveRunDeadline is the actual deadline for a run starting at now. A
// weekend catch-up or a late same-evening start can begin after the nominal
// 19:00 cutoff; it still gets a two-hour retry window, clamped to the session's
// archive window so it never outlives the report the server is serving.
func archiveRunDeadline(date time.Time, configured string, loc *time.Location, now time.Time) time.Time {
	deadline := archiveDeadline(date, configured, loc)
	if !deadline.After(now) {
		deadline = now.Add(2 * time.Hour)
	}
	if _, end := backfill.ArchiveRetryWindow(date, configured); !end.IsZero() && deadline.After(end) {
		deadline = end
	}
	return deadline
}

func parseArchiveClock(value string) (int, int) {
	parts := strings.SplitN(strings.TrimSpace(value), ":", 2)
	if len(parts) != 2 {
		return 17, 15
	}
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return 17, 15
	}
	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return 17, 15
	}
	return hour, minute
}
