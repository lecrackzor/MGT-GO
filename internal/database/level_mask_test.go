package database

import (
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// MGT-011: a level column stored as 0 (by an older build) is masked to NaN on
// read, so a chart for a day whose zero_gamma was 0 through the first half hour
// shows a gap there, not a level at 0. Mirrors 2026-11-18 SPX without needing
// the archive: invent rows with zero_gamma=0 for 09:30-09:59 and finite after.
func TestLoadChartDataMasksStoredLevelZero(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 18, 0, 0, 0, 0, et)

	// Seed through the writer with a zero level; MGT-004 drops it at ingest, so
	// write the 0 straight into the DB to imitate an old file.
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	base := float64(time.Date(2026, 11, 18, 9, 30, 0, 0, et).Unix())
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: base, Scalars: map[string]interface{}{"spot": 7400.0}, Date: date},
		{Ticker: "SPX", Timestamp: base + 60, Scalars: map[string]interface{}{"spot": 7401.0}, Date: date},
	}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}
	path := dw.getDBPath("SPX", date)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range []float64{base, base + 60} {
		if _, err := db.Exec(`UPDATE ticker_data SET zero_gamma = 0 WHERE timestamp = ?`, ts); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	chart, _, err := dl.LoadChartData("SPX", date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	zg := chart["zero_gamma"]
	if len(zg) != 2 {
		t.Fatalf("zero_gamma rows = %d, want 2", len(zg))
	}
	for i, v := range zg {
		if !math.IsNaN(v) {
			t.Fatalf("row %d zero_gamma = %v, want NaN (masked placeholder)", i, v)
		}
	}

	// The main window must report NULL, not 0.
	latest, err := dl.LoadTickerData("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	if vals, ok := latest["zero_gamma"].([]interface{}); ok && len(vals) == 1 && vals[0] != nil {
		t.Fatalf("main window zero_gamma = %#v, want nil", vals[0])
	}
}

// A non-level field's real 0 must survive the mask. levelValue is the single
// gate the read paths use, so this pins its contract directly.
func TestLevelValueKeepsNonLevelZero(t *testing.T) {
	for _, field := range []string{"spot", "sum_gex_vol", "delta_risk_reversal", "min_dte"} {
		if got := levelValue(field, 0); got != 0 {
			t.Fatalf("levelValue(%q, 0) = %v, want a real 0 kept", field, got)
		}
	}
	// A level field's 0 is masked; a non-zero level is untouched.
	if !math.IsNaN(levelValue("zero_gamma", 0)) {
		t.Fatal("level zero not masked")
	}
	if got := levelValue("zero_gamma", 5912); got != 5912 {
		t.Fatalf("real level = %v, want 5912", got)
	}
}
