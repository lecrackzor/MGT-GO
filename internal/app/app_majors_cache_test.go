package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"market-terminal/internal/api"
)

func majorsTestDate() time.Time {
	return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
}

// A transient first-load failure must not set the ten-minute negative cache;
// it retries after a short backoff instead of returning "no data" to every
// chart poll for ten minutes.
func TestHistoricalMajorsTransientFailureRetriesAfterShortBackoff(t *testing.T) {
	app := &App{}
	calls := 0
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("network down")
		}
		return []api.HistMajor{{Timestamp: 100, Call: 5, Put: 6}}, nil
	}
	date := majorsTestDate()
	ctx := context.Background()
	if _, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000); err == nil {
		t.Fatal("first call did not surface the transient error")
	}
	if _, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000); err == nil {
		t.Fatal("call inside backoff did not surface an error")
	}
	if calls != 1 {
		t.Fatalf("backoff allowed %d fetch calls, want 1", calls)
	}
	app.majorsMu.Lock()
	entry := app.majorsCache[majorsCacheKey("key", "SPY", date)]
	if entry.negative {
		t.Fatal("transient error set the 10-minute negative flag")
	}
	entry.retryAt = time.Now().Add(-time.Second)
	app.majorsMu.Unlock()

	got, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000)
	if err != nil {
		t.Fatalf("retry after backoff failed: %v", err)
	}
	if len(got) != 1 || got[0].Call != 5 {
		t.Fatalf("samples after retry = %+v", got)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", calls)
	}
}

// A successful empty response is cache-fresh: an old/pruned session must not
// be re-requested on every chart poll.
func TestHistoricalMajorsEmptySuccessCaches(t *testing.T) {
	app := &App{}
	calls := 0
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		calls++
		return nil, nil
	}
	date := majorsTestDate()
	ctx := context.Background()
	got, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000)
	if err != nil || len(got) != 0 {
		t.Fatalf("first empty fetch = %v, %v", got, err)
	}
	if _, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000); err != nil {
		t.Fatalf("cached empty fetch: %v", err)
	}
	if calls != 1 {
		t.Fatalf("empty success was not cached: %d fetch calls", calls)
	}
}

// A failed refresh after cached samples exist must still answer with the cached
// session instead of making callers drop historical levels for that poll.
func TestHistoricalMajorsTransientRefreshKeepsCachedSamples(t *testing.T) {
	app := &App{}
	calls := 0
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		calls++
		if calls == 1 {
			return []api.HistMajor{{Timestamp: 100, Call: 5, Put: 6}}, nil
		}
		return nil, errors.New("temporary 503")
	}
	date := majorsTestDate()
	ctx := context.Background()
	first, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000)
	if err != nil || len(first) != 1 {
		t.Fatalf("first fetch = %v, %v", first, err)
	}
	// Force the cache past its TTL so the next call attempts a refresh.
	app.majorsMu.Lock()
	app.majorsCache[majorsCacheKey("key", "SPY", date)].fetched = time.Now().Add(-2 * majorsCacheTTL)
	app.majorsMu.Unlock()

	got, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000)
	if err != nil {
		t.Fatalf("failed refresh surfaced error despite cached samples: %v", err)
	}
	if len(got) != 1 || got[0].Call != 5 {
		t.Fatalf("cached samples = %+v, want previous sample", got)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", calls)
	}
	// Inside the 15s backoff another call must use the cache without a request.
	if again, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000); err != nil || len(again) != 1 || calls != 2 {
		t.Fatalf("backoff call = %+v err=%v calls=%d", again, err, calls)
	}
}

// A waiter that joined an in-flight refresh must not lose cached samples to an
// error the owner path already suppresses.
func TestHistoricalMajorsWaiterWithCachedSamplesDropsRefreshError(t *testing.T) {
	app := &App{}
	started := make(chan struct{})
	release := make(chan struct{})
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		close(started)
		<-release
		return nil, errors.New("temporary 503")
	}
	date := majorsTestDate()
	ctx := context.Background()
	firstDone := make(chan error, 1)
	go func() {
		_, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000)
		firstDone <- err
	}()
	<-started
	// Let the waiter block on the in-flight channel, then simulate cached
	// samples being available when the flight finishes with an error.
	go func() {
		time.Sleep(50 * time.Millisecond)
		app.majorsMu.Lock()
		app.majorsCache[majorsCacheKey("key", "SPY", date)].samples = []api.HistMajor{{Timestamp: 100, Call: 5, Put: 6}}
		app.majorsMu.Unlock()
		close(release)
	}()
	got, err := app.historicalMajors(ctx, "key", "SPY", date, 0, 1000)
	if err != nil {
		t.Fatalf("waiter surfaced refresh error despite cached samples: %v", err)
	}
	if len(got) != 1 || got[0].Call != 5 {
		t.Fatalf("waiter samples = %+v", got)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("owner call error = %v, want nil with cached samples", err)
	}
}

// A failed first fetch with no samples still needs its 15s backoff; pruning it
// at the cache cap would defeat the backoff and hammer the feed.
func TestPruneMajorsCacheKeepsFreshFailedEntry(t *testing.T) {
	app := &App{majorsCache: make(map[string]*majorsEntry)}
	base := time.Now().Add(-time.Hour)
	for i := 0; i < majorsCacheMaxKeys; i++ {
		key := fmt.Sprintf("OLD%02d|2026-12-14", i)
		stamp := base.Add(time.Duration(i) * time.Second)
		app.majorsCache[key] = &majorsEntry{
			samples:     []api.HistMajor{{Timestamp: 1}},
			fetched:     stamp,
			lastAttempt: stamp,
		}
	}
	calls := 0
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		calls++
		return nil, errors.New("temporary 503")
	}
	date := majorsTestDate()
	ctx := context.Background()
	if _, err := app.historicalMajors(ctx, "key", "NEW", date, 0, 1000); err == nil {
		t.Fatal("failed first fetch did not surface an error")
	}
	app.majorsMu.Lock()
	_, kept := app.majorsCache[majorsCacheKey("key", "NEW", date)]
	size := len(app.majorsCache)
	app.majorsMu.Unlock()
	if !kept {
		t.Fatal("newly failed entry was pruned; its backoff is defeated")
	}
	if size != majorsCacheMaxKeys {
		t.Fatalf("cache size = %d, want %d", size, majorsCacheMaxKeys)
	}
	if _, err := app.historicalMajors(ctx, "key", "NEW", date, 0, 1000); err == nil {
		t.Fatal("call inside backoff did not surface an error")
	}
	if calls != 1 {
		t.Fatalf("backoff allowed %d fetch calls, want 1", calls)
	}
}

// Changing the Ninja API key in Settings must not let the previous key's
// 10-minute negative cache hide the ticker for the new key.
func TestHistoricalMajorsCacheKeyedByAPIKey(t *testing.T) {
	app := &App{}
	calls := 0
	app.majorsFetch = func(_ context.Context, apiKey, _ string, _, _ int64) ([]api.HistMajor, error) {
		calls++
		if apiKey == "old-key" {
			return nil, &api.RequestError{StatusCode: 404, Message: "not found"}
		}
		return []api.HistMajor{{Timestamp: 100, Call: 5, Put: 6}}, nil
	}
	date := majorsTestDate()
	ctx := context.Background()
	if _, err := app.historicalMajors(ctx, "old-key", "SPY", date, 0, 1000); err == nil {
		t.Fatal("old key 404 did not surface an error")
	}
	got, err := app.historicalMajors(ctx, "new-key", "SPY", date, 0, 1000)
	if err != nil {
		t.Fatalf("new key inherited old key negative cache: %v", err)
	}
	if len(got) != 1 || got[0].Call != 5 {
		t.Fatalf("new key samples = %+v", got)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", calls)
	}
}

func TestHistoricalMajorsNotFoundSetsNegativeCache(t *testing.T) {
	app := &App{}
	calls := 0
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		calls++
		return nil, &api.RequestError{StatusCode: 404, Message: "not found"}
	}
	date := majorsTestDate()
	ctx := context.Background()
	if _, err := app.historicalMajors(ctx, "key", "NOPE", date, 0, 1000); err == nil {
		t.Fatal("first call did not surface 404")
	}
	got, err := app.historicalMajors(ctx, "key", "NOPE", date, 0, 1000)
	if err != nil || got != nil {
		t.Fatalf("negative cached call = %v, %v; want nil nil", got, err)
	}
	if calls != 1 {
		t.Fatalf("negative cache was not respected: %d calls", calls)
	}
}
