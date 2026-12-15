package main

import (
	"math"
	"testing"

	"market-terminal/internal/api"
	"market-terminal/internal/database"
)

func TestAlignToRowsWithMaskOnlyFillsMissingSides(t *testing.T) {
	ts := database.ChartSeries{100}
	samples := []api.HistMajor{{Timestamp: 100, Call: 5, Put: 6}}
	callPresent := map[float64]bool{}
	putMissing := map[float64]bool{100: true}
	got := alignToRowsWithMask(ts, samples, callPresent, putMissing)
	if len(got) != 1 {
		t.Fatalf("levels = %v, want one level for the missing put side", got)
	}
	if !math.IsNaN(got[0].Call) || got[0].Put != 6 {
		t.Fatalf("level = %+v, want call sentinel and put 6", got[0])
	}
	emptyCall := []api.HistMajor{{Timestamp: 100, Call: 0, Put: 6}}
	none := alignToRowsWithMask(ts, emptyCall, map[float64]bool{100: true}, map[float64]bool{})
	if len(none) != 0 {
		t.Fatalf("dry-run counted a level for an absent feed side: %v", none)
	}
}
