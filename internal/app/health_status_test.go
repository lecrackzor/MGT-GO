package app

import (
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"market-terminal/internal/config"
)

// The header health chip needs the live ticker set so it can spot one stalled
// ticker without flagging disabled or archive-only ones.
func TestHealthStatusListsLiveTickers(t *testing.T) {
	sm := config.NewSettingsManager(filepath.Join(t.TempDir(), "config.yaml"))
	sm.SetSettings(&config.Settings{
		TickerConfigs: map[string]config.TickerConfig{
			"SPX": {CollectionEnabled: true, Display: true},
			"SPY": {CollectionEnabled: true, ArchiveOnly: true},
			"QQQ": {CollectionEnabled: false, Display: true},
		},
	})
	a := &App{settingsManager: sm}
	h := a.HealthStatus()
	sort.Strings(h.Tickers)
	if !reflect.DeepEqual(h.Tickers, []string{"SPX"}) {
		t.Fatalf("health tickers = %v, want [SPX]", h.Tickers)
	}
	if h.Writer.LastCommitted == nil || h.Writer.WriteErrors == nil {
		t.Fatalf("health writer maps must not be nil: %+v", h.Writer)
	}
}
