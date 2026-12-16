package database

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// Rolled-off date folders are evicted once the head cache exceeds its bound,
// but every head in the live date directory stays even when the live set is
// larger than the bound (many tickers x endpoints).
func TestPruneProfileHeadsKeepsLiveDateAndEvictsOldDates(t *testing.T) {
	dw := &DataWriter{profileHeads: make(map[string]profileHead)}
	// Build the paths with the host separator: pruneProfileHeadsLocked compares
	// against filepath.Dir, which is backslash-separated on Windows.
	oldDir := filepath.Join(string(filepath.Separator), "data", "Tickers 11.16.2026")
	liveDir := filepath.Join(string(filepath.Separator), "data", "Tickers 11.17.2026")
	oldPrefix := oldDir + string(filepath.Separator)
	for i := 0; i < 10; i++ {
		key := profileHeadKey(filepath.Join(oldDir, fmt.Sprintf("OLD%02d.profiles.db", i)), "classic_zero")
		dw.profileHeads[key] = profileHead{}
	}
	livePath := filepath.Join(liveDir, "SPX.profiles.db")
	currentPath := profileHeadKey(livePath, "classic_zero")
	for i := 0; i < profileHeadsMaxEntries+5; i++ {
		path := filepath.Join(liveDir, fmt.Sprintf("TICK%03d.profiles.db", i))
		dw.profileHeads[profileHeadKey(path, "classic_zero")] = profileHead{}
	}
	dw.profileHeads[currentPath] = profileHead{at: 1}

	dw.pruneProfileHeadsLocked(livePath)
	for key := range dw.profileHeads {
		if strings.HasPrefix(key, oldPrefix) {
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
