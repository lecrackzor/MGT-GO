package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	"market-terminal/internal/database"
)

// The legacy fill table must be audited with the loader's own row window; a
// wider search reports chains healthy that profileFillLegacyAt cannot read.
func TestAuditLegacyFillUsesLoaderWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPX.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile_fill (timestamp REAL, endpoint TEXT, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	keyframe := gzipAuditLadder(t, `{"_f":2,"strikes":[]}`)
	delta := gzipAuditLadder(t, `{"_d":1,"_f":2,"n":1}`)
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill VALUES (100, 'classic_zero', ?)`, keyframe); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= database.ProfileFillLegacyScanRows; i++ {
		if _, err := db.Exec(`INSERT INTO endpoint_profile_fill VALUES (?, 'classic_zero', ?)`, float64(100+i), delta); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	rep := auditProfiles(path, "SPX")
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.KeyframeMissing != 1 {
		t.Fatalf("keyframe_missing = %d, want 1 (keyframe outside loader window)", rep.KeyframeMissing)
	}
}
