package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// R15-12: a chart request must not wait on the Ninja feed. A cold cache returns
// immediately and refreshes in the background; the next poll reads the cache.
func TestAttachHistoricalMajorsDoesNotBlockOnFeed(t *testing.T) {
	sm := config.NewSettingsManager(filepath.Join(t.TempDir(), "config.yaml"))
	sm.SetSettings(&config.Settings{NinjaAPIKey: "ninja-key"})
	app := &App{
		apiClient:       api.NewClient("test-key", func(string, string) {}),
		settingsManager: sm,
	}

	release := make(chan struct{})
	started := make(chan struct{}, 1)
	app.majorsFetch = func(ctx context.Context, apiKey, ticker string, start, end int64) ([]api.HistMajor, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return []api.HistMajor{{Timestamp: 1700000000, Call: 6100, Put: 5900}}, nil
	}

	et := time.FixedZone("ET", -5*3600)
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	result := map[string]interface{}{"timestamp": database.ChartSeries{1700000000}}

	done := make(chan struct{})
	go func() {
		app.attachHistoricalMajors("SPY", date, result)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("attachHistoricalMajors blocked on the majors fetch")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("background majors refresh did not start")
	}
	close(release)

	key := majorsCacheKey("ninja-key", "SPY", date)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, fresh := app.cachedHistoricalMajors(key); fresh {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh never populated the cache")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
