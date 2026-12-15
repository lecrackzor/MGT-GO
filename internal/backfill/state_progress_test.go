package backfill

import (
	"path/filepath"
	"testing"
)

// A partial record is unsettled until a later pass settles it, even when it
// carries committed row counts. Otherwise a resumed day would look complete
// while only half its rows were on disk.
func TestPartialProgressKeepsRecordUnsettled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	store := newStateStore(path)
	store.progress("2026-11-17", "SPX", 0, 123, 456)
	rec, ok := store.record("2026-11-17", "SPX")
	if !ok {
		t.Fatal("progress record was not stored")
	}
	if rec.settled() {
		t.Fatalf("partial record is settled: %+v", rec)
	}
	if rec.Ladders != 123 || rec.LadderBytes != 456 {
		t.Fatalf("progress counters = %d/%d, want 123/456", rec.Ladders, rec.LadderBytes)
	}
	if !rec.Pending {
		t.Fatalf("partial record is not marked pending: %+v", rec)
	}
	store.attempt("2026-11-17", "SPX", "timed out")
	if after, _ := store.record("2026-11-17", "SPX"); !after.Pending || after.settled() {
		t.Fatalf("failed retry cleared pending progress: %+v", after)
	}
	store.set("2026-11-17", "SPX", record{Source: "eod", Ladders: 456})
	if rec, _ := store.record("2026-11-17", "SPX"); !rec.settled() {
		t.Fatalf("settled record still unsettled: %+v", rec)
	}
}
