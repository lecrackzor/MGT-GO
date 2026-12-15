package backfill

import "testing"

func TestCoveredHandlesExactTimestamp(t *testing.T) {
	if !covered([]float64{1000}, 1000, 5) {
		t.Fatal("an exact live timestamp was reported as uncovered")
	}
	if !covered([]float64{1000, 2000}, 2000, 5) {
		t.Fatal("a non-first exact live timestamp was reported as uncovered")
	}
	if covered([]float64{1000}, 1006, 5) {
		t.Fatal("a sample beyond cadence was reported as covered")
	}
}
