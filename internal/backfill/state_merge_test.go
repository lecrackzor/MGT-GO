package backfill

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A save that failed transiently leaves this store's mutations pending. If
// another process settles the same ticker-day meanwhile, the next save must
// replay only this store's field-level changes over that fresh disk snapshot —
// not overwrite the settlement with its stale whole record.
func TestStateStoreSaveMergeKeepsAnotherProcessesSettlement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	storeA := newStateStore(path)

	previous := renameFile
	defer func() { renameFile = previous }()
	renameFile = func(from, to string) error { return os.ErrPermission }

	// A records an attempt but cannot land its save.
	storeA.attempt("2026-11-17", "SPX", "archive still serves 2026-11-16")
	renameFile = os.Rename

	// B (a separate process view) settles the day on disk.
	storeB := newStateStore(path)
	storeB.set("2026-11-17", "SPX", record{Source: "eod", Scalars: 10, Ladders: 2, At: time.Now()})

	// A's reload saves its pending mutation; the settled record on disk must
	// survive because attempt() never turns a settled day unsettled.
	storeA.reload()

	rec, ok := newStateStore(path).record("2026-11-17", "SPX")
	if !ok {
		t.Fatal("settled record disappeared after the merged save")
	}
	if rec.status() != statusComplete || rec.Scalars != 10 || rec.Ladders != 2 {
		t.Fatalf("record = %+v status=%s, want B's complete settlement (10 scalars, 2 ladders)", rec, rec.status())
	}
	if rec.Attempts != 0 || rec.LastError != "" {
		t.Fatalf("stale attempt leaked into the settled record: %+v", rec)
	}
}
