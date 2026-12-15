package database

import (
	"fmt"
	"testing"
)

// Rolled-off date folders are evicted once the head cache exceeds its bound,
// but every head in the live date directory stays even when the live set is
// larger than the bound (many tickers x endpoints).
func TestPruneProfileHeadsKeepsLiveDateAndEvictsOldDates(t *testing.T) {
	dw := &DataWriter{profileHeads: make(map[string]profileHead)}
	oldDir := "/data/Tickers 11.16.2026"
	liveDir := "/data/Tickers 11.17.2026"
	for i := 0; i < 10; i++ {
		key := profileHeadKey(fmt.Sprintf("%s/OLD%02d.profiles.db", oldDir, i), "classic_zero")
		dw.profileHeads[key] = profileHead{}
	}
	currentPath := profileHeadKey(liveDir+"/SPX.profiles.db", "classic_zero")
	for i := 0; i < profileHeadsMaxEntries+5; i++ {
		path := fmt.Sprintf("%s/TICK%03d.profiles.db", liveDir, i)
		dw.profileHeads[profileHeadKey(path, "classic_zero")] = profileHead{}
	}
	dw.profileHeads[currentPath] = profileHead{at: 1}

	dw.pruneProfileHeadsLocked(liveDir + "/SPX.profiles.db")
	for key := range dw.profileHeads {
		if len(key) > len(oldDir) && key[:len(oldDir)] == oldDir {
			t.Fatalf("old date head was not evicted: %s", key)
		}
	}
	if len(dw.profileHeads) != profileHeadsMaxEntries+6 {
		t.Fatalf("profileHeads size = %d, want all %d live-date heads kept", len(dw.profileHeads), profileHeadsMaxEntries+6)
	}
	if _, ok := dw.profileHeads[currentPath]; !ok {
		t.Fatal("current file head was evicted")
	}
}
