package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

// A fully filled historical day must be marked fresh by the background warmer
// so the next chart poll reads the cache instead of spawning a new warmer and
// a database query every poll.
func TestWarmHistoricalMajorsMarksFilledDayFresh(t *testing.T) {
	app, dw, _, ticker, date := storeTestApp(t)
	sm := config.NewSettingsManager(filepath.Join(t.TempDir(), "config.yaml"))
	sm.SetSettings(&config.Settings{NinjaAPIKey: "ninja-key"})
	app.settingsManager = sm
	app.apiClient = api.NewClient("test-key", func(string, string) {})

	ts := seedBars(t, dw, ticker, date, 20)
	if res, err := app.storeMajorLevels(ticker, date, samplesFor(ts)); err != nil || res.Pending != 0 {
		t.Fatalf("seed majors = (%+v, %v), want 0 pending", res, err)
	}

	fetches := 0
	app.majorsFetch = func(context.Context, string, string, int64, int64) ([]api.HistMajor, error) {
		fetches++
		return nil, nil
	}

	key := majorsCacheKey("ninja-key", ticker, date)
	app.warmHistoricalMajors(key, ticker, date)
	deadline := time.Now().Add(2 * time.Second)
	for {
		app.majorsMu.Lock()
		entry := app.majorsCache[key]
		warming := entry != nil && entry.warming
		app.majorsMu.Unlock()
		if entry != nil && !warming {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("warmer did not finish for a fully filled day")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, fresh := app.cachedHistoricalMajors(key); !fresh {
		t.Fatal("filled day was not marked fresh; the next poll would spawn another warmer")
	}
	if fetches != 0 {
		t.Fatalf("fetch called %d times for a fully filled day", fetches)
	}
}
