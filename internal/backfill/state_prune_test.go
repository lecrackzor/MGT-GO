package backfill

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A failed save must not prune the in-memory ledger, or older records vanish
// without ever being written to the trimmed snapshot.
func TestFailedSaveDoesNotPruneInMemoryLedger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eod-state.json")
	// Start with no file, then populate 47 dates directly in memory.
	store := newStateStore(path)
	store.mu.Lock()
	store.data.Dates = map[string]map[string]record{}
	for i := 0; i < 47; i++ {
		date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
		store.data.Dates[date] = map[string]record{"SPX": {Source: "eod", At: time.Now()}}
	}
	store.mu.Unlock()

	previous := renameFile
	renameFile = func(string, string) error { return os.ErrPermission }
	defer func() { renameFile = previous }()
	oldest := "2026-01-01"
	store.progress("2026-02-20", "SPX", 1, 0, 0) // triggers a save that fails
	if _, ok := store.record(oldest, "SPX"); !ok {
		t.Fatal("failed save pruned the oldest in-memory ledger date")
	}
}
