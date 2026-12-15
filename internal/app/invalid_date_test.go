package app

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// MGT-015: a malformed date is an error on every data method, not a silent
// fallback to today; an empty string still means today.
func TestInvalidDateIsAnError(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dl := database.NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	sm := config.NewSettingsManager(filepath.Join(dir, "config.yaml"))
	sm.SetSettings(settings)
	a := &App{dataLoader: dl, settingsManager: sm, debugPrint: func(string, string) {}}

	const bad = "2026-13-40"
	if _, err := a.GetChartData("SPX", bad, ""); err == nil || !strings.Contains(err.Error(), "invalid date") || !errors.Is(err, ErrInvalidDate) {
		t.Fatalf("GetChartData(bad) err = %v, want wrapped ErrInvalidDate", err)
	}
	if _, err := a.GetTickerData("SPX", bad); err == nil || !strings.Contains(err.Error(), "invalid date") || !errors.Is(err, ErrInvalidDate) {
		t.Fatalf("GetTickerData(bad) err = %v, want wrapped ErrInvalidDate", err)
	}
	if _, err := a.GetProfile("SPX", bad, "", ""); err == nil || !strings.Contains(err.Error(), "invalid date") || !errors.Is(err, ErrInvalidDate) {
		t.Fatalf("GetProfile(bad) err = %v, want wrapped ErrInvalidDate", err)
	}

	// An empty date is "today" and must not error on a ticker with no data.
	if _, err := a.GetChartData("SPX", "", ""); err != nil {
		t.Fatalf("GetChartData(today) err = %v, want nil", err)
	}
	if _, err := a.GetTickerData("SPX", ""); err != nil {
		t.Fatalf("GetTickerData(today) err = %v, want nil", err)
	}
	if _, err := a.GetProfile("SPX", "", "", ""); err != nil {
		t.Fatalf("GetProfile(today) err = %v, want nil", err)
	}
}
