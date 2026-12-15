package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A panic after a checkpoint commit must leave that progress in the ledger so
// the next pass resumes from the real counts.
func TestEODVisitPanicRecordsCommittedProgress(t *testing.T) {
	// Force a checkpoint after the first 41-ladder chunk. A panic on the next
	// sample must leave that committed prefix recorded in the ledger, not only
	// on disk; otherwise the retry's base counts under-report the day.
	restore := database.SetFillSessionCommitBytesForTest(1)
	defer restore()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildLargeLadderArchive(t, "SPX", date, open.Unix(), 90, 5)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	visited := 0
	manager.eodVisitHook = func(endpoint string, sample api.HistorySample) {
		visited++
		if visited == 42 {
			panic("boom after committed checkpoint")
		}
	}

	report := manager.RunEOD(context.Background(), date)
	if report.Failed == 0 {
		t.Fatalf("panic did not fail the ticker: %+v", report)
	}
	rec, ok := manager.state(settings).record("2026-11-17", "SPX")
	if !ok {
		t.Fatalf("no ledger record after panic; report=%+v", report)
	}
	if rec.Ladders == 0 || rec.LadderBytes == 0 {
		t.Fatalf("committed checkpoint progress was not recorded in the ledger: %+v", rec)
	}
	if !rec.Pending {
		t.Fatalf("pending progress flag lost after panic: %+v", rec)
	}
	if rec.Attempts == 0 || !strings.Contains(rec.LastError, "panic recovering SPX") {
		t.Fatalf("panic attempt not recorded in the ledger: %+v", rec)
	}
	diskBytes, err := writer.FillLadderBytes("SPX", date)
	if err != nil {
		t.Fatalf("reading committed ladder bytes: %v", err)
	}
	if diskBytes != rec.LadderBytes {
		t.Fatalf("ledger ladder bytes = %d, disk has %d", rec.LadderBytes, diskBytes)
	}
	if report.Ladders != rec.Ladders || report.LadderBytes != rec.LadderBytes {
		t.Fatalf("pass report = %d ladders/%d bytes, want committed %d/%d", report.Ladders, report.LadderBytes, rec.Ladders, rec.LadderBytes)
	}
	if report.Failed != 1 || report.Tickers != 1 {
		t.Fatalf("pass report failed=%d tickers=%d, want 1/1", report.Failed, report.Tickers)
	}
}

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
