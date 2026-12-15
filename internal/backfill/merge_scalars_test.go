package backfill

import "testing"

// R18-7: a sample whose every field is rejected by strict tier ownership must
// not leave an empty row map behind; the writer would stamp it with src and
// create a phantom bar.
func TestMergeScalarsDropsRejectedTimestamp(t *testing.T) {
	into := map[float64]map[string]interface{}{}
	ranks := map[float64]map[string]int{}
	// Classic owns zero_gamma, so a state snapshot cannot write it for a
	// classic-only account.
	mergeScalars(into, ranks, 100, "state_zero", map[string]interface{}{"zero_gamma": 1.0}, []string{"classic"})
	if _, ok := into[100]; ok {
		t.Fatalf("rejected sample left a row: %#v", into[100])
	}
	if _, ok := ranks[100]; ok {
		t.Fatalf("rejected sample left a rank map: %#v", ranks[100])
	}
}
