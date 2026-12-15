package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	"market-terminal/internal/database"
)

// The legacy fill table has no chain column and the loader only looks back
// ProfileFillLegacyScanRows. A chain whose keyframe is one row outside that
// window must be reported missing, not healthy.
func TestAuditLegacyFillUsesLoaderWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPX.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile_fill (timestamp REAL, endpoint TEXT, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	keyframe := gzipLadder(t, `{"_f":2,"strikes":[]}`)
	delta := gzipLadder(t, `{"_d":1,"_f":2,"n":1}`)
	// One keyframe followed by ProfileFillLegacyScanRows deltas: the newest
	// window holds only deltas.
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill VALUES (100, 'classic_zero', ?)`, keyframe); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= database.ProfileFillLegacyScanRows; i++ {
		if _, err := db.Exec(`INSERT INTO endpoint_profile_fill VALUES (?, 'classic_zero', ?)`, float64(100+i), delta); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	rep := auditProfiles(path, "SPX", dayFolder{})
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.LadderKeyframeMissing != 1 {
		t.Fatalf("keyframe_missing = %d, want 1 (keyframe outside loader window)", rep.LadderKeyframeMissing)
	}
}
