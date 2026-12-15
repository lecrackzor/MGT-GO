package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

func TestEODTickerBackoffGrowsAndCaps(t *testing.T) {
	if got := eodTickerBackoff(1); got != 0 {
		t.Fatalf("first attempt backoff = %v, want 0", got)
	}
	if got := eodTickerBackoff(2); got != 0 {
		t.Fatalf("second attempt backoff = %v, want 0", got)
	}
	if got := eodTickerBackoff(3); got != 15*time.Minute {
		t.Fatalf("third attempt backoff = %v, want 15m", got)
	}
	if got := eodTickerBackoff(4); got != 30*time.Minute {
		t.Fatalf("fourth attempt backoff = %v, want 30m", got)
	}
	if got := eodTickerBackoff(99); got != eodBackoffMax {
		t.Fatalf("capped backoff = %v, want %v", got, eodBackoffMax)
	}
}

// A repeatedly failing ticker must not make every 15-minute pass download the
// full archive again. After a few attempts it is deferred locally; a later
// pass after the backoff still tries it.
func TestRunEODDefersARepeatedlyFailingTicker(t *testing.T) {
	dir := t.TempDir()
	settings := eodTestSettings(t, dir, "SPX")
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	store := manager.state(settings)
	for i := 0; i < eodBackoffAfterAttempts; i++ {
		store.attempt("2026-11-17", "SPX", "503")
	}

	report := manager.RunEOD(context.Background(), date)
	if report.Deferred != 1 {
		t.Fatalf("report = %+v, want one deferred ticker", report)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("a deferred ticker made %d archive request(s), want 0", got)
	}

	// Move the last attempt beyond the backoff; the next pass must try again.
	rec, _ := store.record("2026-11-17", "SPX")
	old := time.Now().Add(-eodTickerBackoff(rec.Attempts) - time.Minute)
	rec.LastAttempt = &old
	store.set("2026-11-17", "SPX", rec)

	report = manager.RunEOD(context.Background(), date)
	if got := requests.Load(); got != 1 {
		t.Fatalf("after the backoff made %d archive request(s), want 1", got)
	}
	if report.Deferred != 0 {
		t.Fatalf("expired backoff report = %+v, want no deferred ticker", report)
	}
}
