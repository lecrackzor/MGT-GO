package backfill

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A second process must not start an archive pass while the first owns the
// data root. The in-process running flag cannot see the scheduled headless
// process, so the OS lock is the only thing that keeps their SQLite writes
// from overlapping.
func TestRunEODReportsBusyWhenAnotherProcessOwnsTheLock(t *testing.T) {
	dir := t.TempDir()
	settings := eodTestSettings(t, dir, "SPX")
	lock, err := acquireProcessLock(filepath.Join(database.DataRoot(settings.DataDirectory), archiveRecoveryLockFile))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	client := api.NewClient("test-key", func(string, string) {})
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	report := manager.RunEOD(context.Background(), date)
	if !report.Busy {
		t.Fatalf("report = %+v, want Busy true", report)
	}
	if report.Tickers != 0 || report.Scalars != 0 || report.Ladders != 0 {
		t.Fatalf("busy pass did work: %+v", report)
	}
	if !manager.Status().Busy {
		t.Fatalf("status = %+v, want the busy report visible to BackfillStatus", manager.Status())
	}
}
