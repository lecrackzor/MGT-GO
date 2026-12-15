package api

import (
	"math"
	"testing"
)

// R25-1: ParseFloat accepts "Inf"/"NaN"; an infinite timestamp used to loop
// forever in normalizeEpoch.
func TestToSecondsRejectsNonFinite(t *testing.T) {
	for _, v := range []interface{}{"Inf", "+Inf", "Infinity", "NaN", math.Inf(1), math.NaN()} {
		if _, ok := toSeconds(v); ok {
			t.Fatalf("toSeconds(%v) accepted a non-finite value", v)
		}
	}
	if got := normalizeEpoch(1700000000000); got != 1700000000 {
		t.Fatalf("normalizeEpoch(ms) = %v, want seconds", got)
	}
}
