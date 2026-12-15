package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A retry after a partial pass must settle the whole day, not only the rows the
// retry added. The ledger drives the "incomplete day" view, so a resumed day
// that reports half its rows is a false record even when the data is complete.
func TestRunEODAddsResumedCountsToTheLedger(t *testing.T) {
	dir := t.TempDir()
	settings := eodTestSettings(t, dir, "SPX")
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	store := manager.state(settings)
	store.progress("2026-11-17", "SPX", 0, 50, 1234)

	report := manager.RunEOD(context.Background(), date)
	if report.Failed != 0 {
		t.Fatalf("pass failed: %+v", report)
	}
	rec, ok := store.record("2026-11-17", "SPX")
	if !ok {
		t.Fatal("no ledger record after recovery")
	}
	if rec.Scalars != report.Scalars || rec.Ladders != 50+report.Ladders {
		t.Fatalf("ledger = %d/%d, want resumed totals %d/%d", rec.Scalars, rec.Ladders, report.Scalars, 50+report.Ladders)
	}
	if !rec.settled() {
		t.Fatalf("recovered record is not settled: %+v", rec)
	}
}
