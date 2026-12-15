package database

import (
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// A later flat legacy blob must abort migration before the column drop, not be
// written as fake endpoints named strikes/mini_contracts.
func TestMigrateLegacyChartRejectsMixedFlatBlob(t *testing.T) {
	dir := t.TempDir()
	path := legacyChart(t, dir, "SPX")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	writeLegacyBlob(t, db, 1000, map[string]interface{}{
		"classic_zero": map[string]interface{}{
			"spot":    6000.0,
			"strikes": json.RawMessage(`[[6000,1.0,2.0,[1.0,1.0,1.0,1.0]]]`),
		},
	})
	writeLegacyBlob(t, db, 2000, map[string]interface{}{
		"strikes":        []interface{}{[]interface{}{6000.0, 1.0}},
		"mini_contracts": []interface{}{},
	})
	db.Close()

	rep, err := MigrateLegacyChart(path)
	if err != nil {
		t.Fatalf("MigrateLegacyChart returned error for skipped mixed blob: %v", err)
	}
	if !strings.Contains(rep.Skipped, "flat legacy") {
		t.Fatalf("Skipped = %q, want flat legacy refusal", rep.Skipped)
	}
	if _, err := os.Stat(ProfileDBPath(path)); !os.IsNotExist(err) {
		t.Fatalf("migration installed a profile file despite refusing: %v", err)
	}
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var cols int
	if err := check.QueryRow(`SELECT count(*) FROM pragma_table_info('ticker_data') WHERE name = 'profiles_blob'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if cols != 1 {
		t.Fatalf("profiles_blob column count = %d, want still present", cols)
	}
}
