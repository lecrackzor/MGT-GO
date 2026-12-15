package backfill

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A leftover "*.tmp" sibling from a killed process is never a valid ledger and
// must be swept on load, or they accumulate one per kill.
func TestStateStoreCleansOrphanTempsOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	if err := os.WriteFile(path, []byte(`{"dates":{"2026-11-17":{"SPX":{"source":"eod"}}}}`), 0644); err != nil {
		t.Fatal(err)
	}
	orphans := []string{
		path + ".123.tmp",
		path + ".456.tmp",
		path + ".789.tmp",
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, orphan := range orphans {
		if err := os.WriteFile(orphan, []byte(`{"dates":`), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(orphan, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// A sibling that merely shares the prefix must be left alone.
	keep := path + ".keep"
	if err := os.WriteFile(keep, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	store := newStateStore(path)
	if _, ok := store.record("2026-11-17", "SPX"); !ok {
		t.Fatal("the real ledger did not load")
	}
	for _, orphan := range orphans {
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Fatalf("orphan temp %s survived load (err = %v)", filepath.Base(orphan), err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("a non-temp sibling was removed: %v", err)
	}
}

// A rename that cannot land must be logged and must not leave its temp file
// behind. Making the destination a directory forces os.Rename to fail without
// any timing.
func TestStateStoreFailedRenameIsLoggedAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	// A non-empty directory at the destination makes every rename fail.
	if err := os.MkdirAll(filepath.Join(path, "blocker"), 0755); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(previous)

	store := newStateStore(path)
	store.set("2026-11-17", "SPX", record{Source: "eod", At: time.Now()})

	if !strings.Contains(buf.String(), "could not be saved") {
		t.Fatalf("a failed rename was silent; log = %q", buf.String())
	}
	matches, err := filepath.Glob(path + ".*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("failed save orphaned temp file(s): %v", matches)
	}
}

// The rename is retried once, so a single transient failure still lands the
// newest snapshot instead of leaving the on-disk copy stale.
func TestStateStoreRetriesAFailedRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	store := newStateStore(path)

	previous := renameFile
	defer func() { renameFile = previous }()
	failures := 1
	renameFile = func(from, to string) error {
		if failures > 0 {
			failures--
			return os.ErrPermission
		}
		return os.Rename(from, to)
	}

	store.set("2026-11-17", "SPX", record{Source: "eod", At: time.Now()})

	reloaded := newStateStore(path)
	if _, ok := reloaded.record("2026-11-17", "SPX"); !ok {
		t.Fatal("the retry did not land the save; the on-disk ledger is stale")
	}
}

// A stale snapshot must never be renamed over a newer one. That is guaranteed
// structurally: save() holds saveMu across the whole marshal-write-rename, so
// no second save can reach its own rename until the first has finished. This
// pins the invariant at the seam with no timing: inside the rename it tries to
// take saveMu, which must already be held. If a future change moved the rename
// outside the lock — the exact pre-fix shape that let a stale snapshot land
// last — TryLock succeeds and the test fails.
func TestStateStoreHoldsSaveLockAcrossRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	store := newStateStore(path)

	previous := renameFile
	defer func() { renameFile = previous }()

	held := false
	renameFile = func(from, to string) error {
		// If saveMu is held, a non-blocking acquire must fail.
		if store.saveMu.TryLock() {
			store.saveMu.Unlock()
			held = false
		} else {
			held = true
		}
		return os.Rename(from, to)
	}

	store.set("2026-11-17", "SPX", record{Source: "eod", At: time.Now()})

	if !held {
		t.Fatal("saveMu is not held during the rename; a concurrent save could rename a stale snapshot last")
	}
}
