package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// An archive 429 must set the shared rateLimitedUntil, the only field the
// periodic intraday sweep consults for its backoff. Before this it paused the
// archive workers and nothing else, so the intraday sweep kept firing inside
// the same window.
func TestArchiveRateLimitSetsSharedBackoff(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	manager.RunEOD(context.Background(), date)

	manager.mu.Lock()
	until := manager.rateLimitedUntil
	manager.mu.Unlock()
	if until.IsZero() {
		t.Fatal("an archive 429 did not set the shared rateLimitedUntil")
	}
	if remaining := time.Until(until); remaining < 9*time.Minute {
		t.Fatalf("shared backoff ends in %v, want about 10 minutes from Retry-After", remaining)
	}
}

// The per-ticker majors fill issues its own requests. It must not fire inside
// the 429 window the archive just opened, so a ticker whose archive call was
// rate limited does not immediately spend a majors request.
func TestMajorsFillSkippedDuring429Window(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	var mu sync.Mutex
	calls := 0
	manager.SetMajorLevelStore(func(context.Context, string, time.Time) (MajorsResult, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return MajorsResult{}, nil
	})
	manager.RunEOD(context.Background(), date)

	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("majors fill ran %d time(s) inside a 429 window", calls)
	}
}

// A stopped pass must not run the end-of-pass majors sweep: the account cannot
// use the route, and the sweep would spend requests after the stop.
func TestMajorsSweepSkippedAfterStop(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	var mu sync.Mutex
	calls := 0
	manager.SetMajorLevelStore(func(context.Context, string, time.Time) (MajorsResult, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return MajorsResult{}, nil
	})
	manager.RunEOD(context.Background(), date)

	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("majors fill ran %d time(s) after the queue was stopped", calls)
	}
}
