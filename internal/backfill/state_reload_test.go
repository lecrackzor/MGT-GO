package backfill

import (
	"os"
	"path/filepath"
	"testing"
)

// A failed save must not leave dirty=true permanently blocking reload. Once
// the disk recovers, reload merges the unsaved local records over any external
// settlements and persists them, rather than losing either side.
func TestStateStoreReloadMergesUnsavedAfterSaveFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	seed := newStateStore(path)
	seed.set("2026-11-17", "AMD", record{Source: "eod", Scalars: 1})

	store := newStateStore(path)
	previous := renameFile
	renameFile = func(string, string) error { return os.ErrPermission }
	store.set("2026-11-17", "SPX", record{Source: "eod", Scalars: 10})
	store.setMajorsState("2026-11-17", "SPX", majorsRecord{Reason: "partial", Pending: 2})
	renameFile = previous
	defer func() { renameFile = previous }()

	if !stateStoreDirty(store) {
		t.Fatal("failed save did not leave the local store dirty")
	}
	// Another process settles a different ticker while this store is dirty.
	external := newStateStore(path)
	external.set("2026-11-18", "QQQ", record{Source: "eod", Scalars: 2})
	external.setMajorsState("2026-11-18", "QQQ", majorsRecord{Reason: "complete"})

	store.reload()
	if stateStoreDirty(store) {
		t.Fatal("reload did not persist the merged ledger after disk recovered")
	}
	for _, want := range []struct {
		date, ticker string
		scalars      int
	}{{"2026-11-17", "AMD", 1}, {"2026-11-17", "SPX", 10}, {"2026-11-18", "QQQ", 2}} {
		rec, ok := store.record(want.date, want.ticker)
		if !ok || rec.Scalars != want.scalars {
			t.Fatalf("store record %s/%s = %+v ok=%v, want scalars %d", want.date, want.ticker, rec, ok, want.scalars)
		}
	}
	if _, ok := store.majorsState("2026-11-17", "SPX"); !ok {
		t.Fatal("local majors mutation lost in merge")
	}
	if _, ok := store.majorsState("2026-11-18", "QQQ"); !ok {
		t.Fatal("external majors settlement lost in merge")
	}
	// The merged snapshot must be on disk, not only in memory.
	final := newStateStore(path)
	if rec, ok := final.record("2026-11-17", "SPX"); !ok || rec.Scalars != 10 {
		t.Fatalf("merged local record not on disk: %+v ok=%v", rec, ok)
	}
	if rec, ok := final.record("2026-11-18", "QQQ"); !ok || rec.Scalars != 2 {
		t.Fatalf("merged external record not on disk: %+v ok=%v", rec, ok)
	}
}

func stateStoreDirty(s *stateStore) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dirty
}

// A save must merge over remote settlements it never reloaded instead of
// overwriting them with a stale full snapshot.
func TestStateStoreSaveMergesRemoteSettlements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	first := newStateStore(path)
	first.set("2026-12-14", "SPX", record{Source: "eod", Scalars: 10})

	second := newStateStore(path)
	second.set("2026-12-14", "AMD", record{Source: "eod", Scalars: 20})

	// first has not reloaded, so its in-memory snapshot lacks AMD.
	first.set("2026-12-14", "QQQ", record{Source: "eod", Scalars: 30})

	final := newStateStore(path)
	for ticker, want := range map[string]int{"SPX": 10, "AMD": 20, "QQQ": 30} {
		rec, ok := final.record("2026-12-14", ticker)
		if !ok || rec.Scalars != want {
			t.Fatalf("record %s = %+v ok=%v, want scalars %d", ticker, rec, ok, want)
		}
	}
}

func TestStateStoreReloadSeesAnotherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	first := newStateStore(path)
	first.set("2026-12-14", "SPX", record{Source: "eod", Scalars: 23375, Ladders: 65519})

	// The second process starts after that record exists, then writes its own.
	second := newStateStore(path)
	second.set("2026-12-14", "AMD", record{Source: "eod", Scalars: 1})

	// second's save landed on disk after the first store loaded its snapshot.
	first.reload()
	if rec, ok := first.record("2026-12-14", "AMD"); !ok || rec.Scalars != 1 {
		t.Fatalf("reload did not see the later record: %+v ok=%v", rec, ok)
	}
	if rec, ok := first.record("2026-12-14", "SPX"); !ok || rec.Scalars != 23375 {
		t.Fatalf("reload lost the earlier record: %+v ok=%v", rec, ok)
	}
}
