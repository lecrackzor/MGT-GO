package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A stalled archive stream must not hold the pass open. The read watchdog
// aborts it, the pass returns, and a second pass can start instead of begin()
// refusing forever because `running` was never cleared.
func TestStalledArchiveDoesNotLockThePass(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	var requests atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		if requests.Add(1) == 1 {
			// Headers only, then no bytes: the shape of a stalled stream.
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Write(archive)
	}))
	defer server.Close()
	defer close(release)

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		ProfileSampleSeconds: 1,
		TickerConfigs:        map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	client.SetArchiveIdleTimeout(100 * time.Millisecond)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	done := make(chan Report, 1)
	go func() { done <- manager.RunEOD(context.Background(), date) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("archive pass did not return after the stream stalled")
	}

	// The pass must be startable again: `running` is false and begin() allows it.
	second := make(chan Report, 1)
	go func() { second <- manager.RunEOD(context.Background(), date) }()
	select {
	case report := <-second:
		if report.LastError != "" {
			t.Fatalf("second pass error: %s", report.LastError)
		}
		if report.Scalars == 0 {
			t.Fatalf("second pass recovered nothing: %+v", report)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second archive pass could not start")
	}
}
