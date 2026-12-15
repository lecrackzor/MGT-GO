package database

import (
	"fmt"
	"testing"
)

// Rolled-off date folders must not leave one full uncompressed ladder per
// endpoint per day cached forever.
func TestPruneProfileHeadsEvictsOldFiles(t *testing.T) {
	dw := &DataWriter{profileHeads: make(map[string]profileHead)}
	for i := 0; i < profileHeadsMaxEntries; i++ {
		key := profileHeadKey(fmt.Sprintf("/data/old-%d.profiles.db", i), "classic_zero")
		dw.profileHeads[key] = profileHead{}
	}
	currentPath := "/data/Tickers 11.17.2026/SPX.db"
	current := profileHeadKey(currentPath, "classic_zero")
	dw.profileHeads[current] = profileHead{at: 1, body: []byte(`{"strikes":[]}`)}

	dw.pruneProfileHeadsLocked(currentPath)
	if _, ok := dw.profileHeads[current]; !ok {
		t.Fatal("current file head was evicted")
	}
	if len(dw.profileHeads) > profileHeadsMaxEntries {
		t.Fatalf("profileHeads size = %d, want <= %d", len(dw.profileHeads), profileHeadsMaxEntries)
	}
	if len(dw.profileHeads) != profileHeadsMaxEntries {
		t.Fatalf("profileHeads size = %d, want %d after evicting the oldest file", len(dw.profileHeads), profileHeadsMaxEntries)
	}
}
