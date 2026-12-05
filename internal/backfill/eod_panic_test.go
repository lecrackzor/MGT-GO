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

// A panic while visiting an archive sample must become that ticker's error, not
// crash the app. The pass must finish and the other tickers must still run.
func TestEODVisitPanicIsContained(t *testing.T) {
	dir := t.TempDir()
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

	settings := eodTestSettings(t, dir, "SPX", "AAPL")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	// The first archive sample panics, as a malformed payload might.
	manager.eodVisitHook = func(endpoint string, sample api.HistorySample) {
		panic("boom in visit")
	}

	done := make(chan Report, 1)
	go func() { done <- manager.RunEOD(context.Background(), date) }()
	select {
	case report := <-done:
		if report.LastError == "" {
			t.Fatal("a panic in visit was swallowed without recording a ticker error")
		}
		if report.Tickers != 2 {
			t.Fatalf("pass processed %d tickers, want 2: a panic must not abort the pass", report.Tickers)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("archive pass hung after a panic in visit")
	}
}
