package backfill

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// R18-2: a torn or transiently unreadable ledger must not be replaced by this
// process's stale snapshot; another process may own the settlements in it.
func TestSaveRefusesToOverwriteTornLedger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	torn := []byte(`{"dates": {"2026-11-17":`)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	store := newStateStore(path)
	store.set("2026-11-18", "SPX", record{Source: "eod"})
	store.save()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, torn) {
		t.Fatalf("save overwrote a torn ledger:\n got: %s\nwant: %s", raw, torn)
	}
}

func TestSaveRefusesToOverwriteEmptyLedger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	store := newStateStore(path)
	store.set("2026-11-18", "SPX", record{Source: "eod"})
	store.save()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("save replaced an empty ledger with %d bytes", info.Size())
	}
}
