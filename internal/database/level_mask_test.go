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

// D6: spot is a price. A stored spot <= 0 is the pre-open placeholder and the
// chart gate masks it to NaN; a positive spot passes through. levelValue itself
// keeps its contract (spot is not a LevelField), so the two gates differ on
// purpose and this pins the difference.
func TestChartValueMasksNonPositiveSpot(t *testing.T) {
	if !math.IsNaN(chartValue("spot", 0)) {
		t.Fatal("spot 0 not masked to NaN")
	}
	if !math.IsNaN(chartValue("spot", -1)) {
		t.Fatal("negative spot not masked to NaN")
	}
	if got := chartValue("spot", 7400); got != 7400 {
		t.Fatalf("real spot = %v, want 7400", got)
	}
	// levelValue, the narrower gate, still keeps spot's 0: it is not a level.
	if got := levelValue("spot", 0); got != 0 {
		t.Fatalf("levelValue(spot,0) = %v, want 0 (spot is not a level field)", got)
	}
}

// D6 acceptance: a row already stored with spot=0 (an old file, or a recovered
// row from before this fix) loads as NaN in the chart data and as nil in the
// main window, never as a price of 0.
func TestLoadMasksStoredSpotZero(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 1, 14, 0, 0, 0, 0, et) // last corpus day with a spot=0 row
	base := float64(time.Date(2026, 1, 14, 10, 0, 0, 0, et).Unix())

	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	// Bypass the ingest split to imitate a row already on disk with spot=0.
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{{
		Ticker: "SPX", Timestamp: base, Scalars: map[string]interface{}{"spot": 0.0}, Date: date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	chart, _, err := dl.LoadChartData("SPX", date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	spot := chart["spot"]
	if len(spot) != 1 || !math.IsNaN(spot[0]) {
		t.Fatalf("chart spot = %v, want a single NaN (masked)", spot)
	}
	if encoded, err := spot.MarshalJSON(); err != nil || string(encoded) != "[null]" {
		t.Fatalf("encoded chart spot = %s err=%v, want [null]", encoded, err)
	}

	latest, err := dl.LoadTickerData("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	if vals, ok := latest["spot"].([]interface{}); ok && len(vals) == 1 && vals[0] != nil {
		t.Fatalf("main window spot = %#v, want nil", vals[0])
	}
}
