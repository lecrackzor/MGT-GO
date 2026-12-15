package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	// The gate must reopen when the window ends, not stay closed forever. A
	// request must start after the window elapses; a gate that never reopens
	// makes no further requests and would satisfy the loop above vacuously.
	afterWindow := false
	for _, start := range starts {
		if !start.Before(rateLimitedAt.Add(retryAfter)) {
			afterWindow = true
			break
		}
	}
	if !afterWindow {
		t.Fatalf("no request started after the %v Retry-After window; the gate never reopened", retryAfter)
	}
}

// A 500 is a transient server fault, not a subscription denial or a rate limit.
// It must fail only its own ticker and leave the gate open, so every remaining
// ticker is still attempted. Force one worker so the request order is exact.
func TestEODPassContinuesAfterServerError(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n == 1 {
			// The first ticker's archive is a 500.
			w.WriteHeader(http.StatusInternalServerError)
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
	report := manager.RunEOD(context.Background(), date)

	mu.Lock()
	got := requests
	mu.Unlock()
	if got < 2 {
		t.Fatalf("a 500 stopped the pass after %d request(s); it must not close the gate", got)
	}
	if report.Scalars == 0 {
		t.Fatalf("a 500 on the first ticker left nothing recovered; the pass must continue: %+v", report)
	}
}

// A stop must wake a worker that is sleeping out a 429 window. Before the fix
// the sleeper waited for the timer, so a 401 landing during a 15 minute pause
// held the pass open for the rest of it.
func TestEODGateStopWakesASleeper(t *testing.T) {
	gate := &eodGate{}
	gate.pause(15 * time.Minute)

	started := make(chan struct{})
	returned := make(chan bool, 1)
	go func() {
		close(started)
		returned <- gate.wait(context.Background())
	}()
	<-started
	// Let wait reach its select on the timer.
	time.Sleep(50 * time.Millisecond)
	gate.stop()

	select {
	case allowed := <-returned:
		if allowed {
			t.Fatal("wait returned true after a stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a stopped gate left a worker sleeping out a 15 minute 429 window")
	}
}

// Tickers the queue drops after a stop must be visible in the report, not
// silently omitted from the pass.
func TestEODStoppedPassRecordsSkippedTickers(t *testing.T) {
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

	settings := eodTestSettings(t, dir, "SPX", "AAPL", "QQQ", "IWM")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	report := manager.RunEOD(context.Background(), date)

	// SPX is attempted and fails; the other three are dropped by the stop.
	skipped := strings.Join(report.Skipped, "\n")
	for _, ticker := range []string{"AAPL", "IWM", "QQQ"} {
		if !strings.Contains(skipped, ticker) {
			t.Fatalf("%s is missing from Skipped after a stop; skipped = %v", ticker, report.Skipped)
		}
	}
	if report.Tickers != 4 {
		t.Fatalf("report.Tickers = %d, want 4 including dropped tickers", report.Tickers)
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

// A 401 is also a stop: the key is rejected, so retrying every remaining
// ticker only spends requests. Force one worker so at most one is attempted.
func TestEODPassStopsOnUnauthorized(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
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
	got := requests
	mu.Unlock()
	if got != 1 {
		t.Fatalf("archive made %d requests after a 401; the queue must stop after the first", got)
	}
}
