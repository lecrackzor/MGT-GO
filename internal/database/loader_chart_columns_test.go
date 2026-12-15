package database

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// The chart loader must return the auxiliary columns it advertises, not empty
// series for values already stored in ticker_data.
func TestLoadChartDataReturnsAuxiliaryColumns(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	ts := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	if _, err := dw.WriteBackfillScalars("SPX", date, []BackfillRow{{
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 6000.0, "sum_gex_vol": 42.0, "zgr": 7.0},
	}}, RowSourceEOD); err != nil {
		t.Fatal(err)
	}
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	data, _, err := dl.LoadChartData("SPX", date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if values := data["sum_gex_vol"]; len(values) != 1 || values[0] != 42.0 {
		t.Fatalf("sum_gex_vol = %v, want [42]", values)
	}
	if values := data["zgr"]; len(values) != 1 || values[0] != 7.0 {
		t.Fatalf("zgr = %v, want [7]", values)
	}
}
