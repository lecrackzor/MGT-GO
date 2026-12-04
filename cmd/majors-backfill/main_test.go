package main

import (
	"math"
	"testing"

	"market-terminal/internal/api"
	"market-terminal/internal/database"
)

// D7: a side the feed did not give a value for must be the MajorLevelMissing
// sentinel (NaN), not a fabricated 0. FillMajorLevels only touches NULL columns,
// so a stored 0 could never be replaced; the sentinel becomes NULL and a later
// sample can fill it.
func TestAlignToRowsMissingSideIsNaN(t *testing.T) {
	ts := database.ChartSeries{1000.0}
	// Call present, Put zero (the feed's "no value").
	samples := []api.HistMajor{{Timestamp: 1000, Call: 55.5, Put: 0}}

	got := alignToRows(ts, samples)
	if len(got) != 1 {
		t.Fatalf("levels = %d, want 1", len(got))
	}
	if got[0].Call != 55.5 {
		t.Fatalf("call = %v, want 55.5", got[0].Call)
	}
	// NaN == NaN is false, so compare via math.IsNaN; the value must be the
	// MajorLevelMissing sentinel, not a fabricated 0.
	if !math.IsNaN(got[0].Put) {
		t.Fatalf("missing put = %v, want NaN (MajorLevelMissing), not a fabricated 0", got[0].Put)
	}
}

// D7: the mirrored case — put present, call missing — and a both-present sample
// keeps both real values.
func TestAlignToRowsCallMissingAndBothPresent(t *testing.T) {
	ts := database.ChartSeries{2000.0, 2001.0}
	samples := []api.HistMajor{
		{Timestamp: 2000, Call: 0, Put: 70.0},
		{Timestamp: 2001, Call: 11.0, Put: 22.0},
	}
	got := alignToRows(ts, samples)
	if len(got) != 2 {
		t.Fatalf("levels = %d, want 2", len(got))
	}
	if !math.IsNaN(got[0].Call) {
		t.Fatalf("missing call = %v, want NaN", got[0].Call)
	}
	if got[0].Put != 70 {
		t.Fatalf("put = %v, want 70", got[0].Put)
	}
	if got[1].Call != 11 || got[1].Put != 22 {
		t.Fatalf("both-present = %+v, want 11/22", got[1])
	}
}

// A sample with neither side is skipped: nothing to say for that bar.
func TestAlignToRowsBothMissingSkips(t *testing.T) {
	ts := database.ChartSeries{3000.0}
	got := alignToRows(ts, []api.HistMajor{{Timestamp: 3000, Call: 0, Put: 0}})
	if len(got) != 0 {
		t.Fatalf("levels = %+v, want none when both sides are missing", got)
	}
}
