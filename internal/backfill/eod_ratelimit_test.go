package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// eodTestSettings builds a settings value with the given tickers and the
// classic tier, so the archive pass runs with one worker.
func eodTestSettings(t *testing.T, dir string, tickers ...string) *config.Settings {
	t.Helper()
	configs := make(map[string]config.TickerConfig, len(tickers))
	for _, ticker := range tickers {
		configs[ticker] = config.TickerConfig{CollectionEnabled: true}
	}
	return &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		ProfileSampleSeconds: 1,
		TickerConfigs:        configs,
	}
}

// A 429 during the archive pass must pause every worker for the Retry-After
// window. The old worker ignored the rate limit and kept requesting straight
// through it, burning quota. Force one worker so request ordering is exact.
func TestEODPassHonoursRetryAfter(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	const retryAfter = 2 * time.Second

	var mu sync.Mutex
	var starts []time.Time
	var rateLimitedAt time.Time
	var count int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		mu.Lock()
		starts = append(starts, now)
		count++
		n := count
		mu.Unlock()

		// The second request is rate limited; every other request succeeds.
		if n == 2 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			mu.Lock()
			rateLimitedAt = now
			mu.Unlock()
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX", "AAPL", "QQQ", "IWM")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	manager.RunEOD(context.Background(), date)

	mu.Lock()
	defer mu.Unlock()
	if rateLimitedAt.IsZero() {
		t.Fatal("the second request was not rate limited")
	}
	// Every request that started after the 429 must respect the window.
	for _, start := range starts {
		if start.After(rateLimitedAt) && start.Before(rateLimitedAt.Add(retryAfter-200*time.Millisecond)) {
			t.Fatalf("a request started %v after the 429, inside the %v Retry-After window", start.Sub(rateLimitedAt), retryAfter)
		}
	}
}

// A 401/403 stops the queue instead of spending the rest of the day's calls on
// a route the account cannot use. Force one worker so at most the first ticker
// is attempted.
func TestEODPassStopsOnSubscriptionDenied(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX", "AAPL", "QQQ", "IWM")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	manager.RunEOD(context.Background(), date)

	if requests != 1 {
		t.Fatalf("archive made %d requests after a 403; the queue must stop after the first", requests)
	}
}
