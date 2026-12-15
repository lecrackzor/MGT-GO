package database

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
)

// legacyChart creates a ticker_data table that still carries the legacy
// profiles_blob column, with two scalar rows.
func legacyChart(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name+".db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE ticker_data (
			timestamp REAL PRIMARY KEY,
			spot REAL,
			zero_gamma REAL,
			profiles_blob BLOB
		) WITHOUT ROWID
	`); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeLegacyBlob(t *testing.T, db *sql.DB, ts float64, endpoints map[string]interface{}) {
	t.Helper()
	blob, err := gzipJSON(endpoints)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma, profiles_blob) VALUES (?, ?, ?, ?)`,
		ts, 6000.0, 5990.0, blob); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateLegacyChartMovesBlobsToSiblingFile(t *testing.T) {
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
		"classic_one": map[string]interface{}{
			"spot":    6010.0,
			"strikes": json.RawMessage(`[[6010,2.0,3.0,[2.0,2.0,2.0,2.0]]]`),
		},
	})
	writeLegacyBlob(t, db, 1001, map[string]interface{}{
		"classic_zero": map[string]interface{}{
			"spot":    6001.0,
			"strikes": json.RawMessage(`[[6000,1.5,2.5,[1.5,1.5,1.5,1.5]]]`),
		},
	})
	db.Close()

	rep, err := MigrateLegacyChart(path)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Skipped != "" {
		t.Fatalf("unexpected skip: %s", rep.Skipped)
	}
	if rep.BlobRows != 2 || rep.LadderRows != 3 {
		t.Fatalf("report = %+v", rep)
	}

	// The chart DB lost the column but kept its scalar rows.
	cdb, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	var blobCols int
	if err := cdb.QueryRow(`SELECT count(*) FROM pragma_table_info('ticker_data') WHERE name='profiles_blob'`).Scan(&blobCols); err != nil {
		t.Fatal(err)
	}
	if blobCols != 0 {
		t.Fatalf("profiles_blob still present (%d)", blobCols)
	}
	var rows int
	if err := cdb.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("chart rows = %d, want 2", rows)
	}

	// The sibling file has all three endpoint rows.
	pdb, err := sql.Open("sqlite", ProfileDBPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer pdb.Close()
	var total int
	if err := pdb.QueryRow(`SELECT count(*) FROM endpoint_profile`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("endpoint rows = %d, want 3", total)
	}

	// The backup still holds the original column and blob bytes.
	if _, err := os.Stat(path + ".pre-migrate"); err != nil {
		t.Fatalf("backup missing: %v", err)
	}

	// The loader opens the sibling read-only; that fails unless the migrated
	// file was created in WAL mode and checkpointed.
	dl := NewDataLoader(&config.Settings{DataDirectory: dir}, func(string, string) {})
	defer dl.Close()
	rdb, err := dl.pool.GetConnection(ProfileDBPath(path), true)
	if err != nil {
		t.Fatalf("migrated profile is unreadable read-only: %v", err)
	}
	if err := rdb.QueryRow(`SELECT count(*) FROM endpoint_profile`).Scan(&total); err != nil {
		t.Fatalf("read migrated profile read-only: %v", err)
	}
	if total != 3 {
		t.Fatalf("read-only endpoint rows = %d, want 3", total)
	}
}

// An interrupted migration after DROP COLUMN leaves a verified .migrating file
// behind. A rerun must install it instead of reporting "no profiles_blob" and
// leaving the ladder data orphaned.
func TestMigrateLegacyChartRecoversOrphanedMigratingFile(t *testing.T) {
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
	db.Close()
	if _, err := MigrateLegacyChart(path); err != nil {
		t.Fatal(err)
	}
	profilePath := ProfileDBPath(path)
	// Simulate the crash state: sibling missing, .migrating present, chart
	// already has the column dropped, backup still exists.
	if err := os.Rename(profilePath, profilePath+".migrating"); err != nil {
		t.Fatal(err)
	}
	inspect, err := InspectLegacyChart(path)
	if err != nil {
		t.Fatalf("inspect orphan: %v", err)
	}
	if !inspect.OrphanedProfile || inspect.Skipped != "no profiles_blob column" {
		t.Fatalf("inspect orphan report = %+v", inspect)
	}

	rep, err := MigrateLegacyChart(path)
	if err != nil {
		t.Fatalf("rerun failed: %v", err)
	}
	if rep.ProfilePath != profilePath || rep.LadderRows != 1 {
		t.Fatalf("recovery report = %+v", rep)
	}
	if _, err := os.Stat(profilePath); err != nil {
		t.Fatalf("profile was not installed: %v", err)
	}
	if _, err := os.Stat(profilePath + ".migrating"); !os.IsNotExist(err) {
		t.Fatalf(".migrating still present after recovery")
	}
}

// A legacy blob written with spaces/newlines must migrate byte-for-byte; the
// old gzipJSON path compacted it and verification then rejected the migration.
func TestMigrateLegacyChartPreservesWhitespacePayload(t *testing.T) {
	dir := t.TempDir()
	path := legacyChart(t, dir, "SPX")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	inner := []byte(`{
    "spot": 6000.0,
    "strikes": [[6000, 1.0, 2.0]]
  }`)
	raw := append(append([]byte("{\n  \"classic_zero\": "), inner...), []byte("\n}")...)
	blob, err := gzipRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma, profiles_blob) VALUES (?, ?, ?, ?)`,
		1000.0, 6000.0, 5990.0, blob); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	rep, err := MigrateLegacyChart(path)
	if err != nil {
		t.Fatalf("whitespace blob migration: %v", err)
	}
	if rep.Endpoints != 1 || rep.LadderRows != 1 {
		t.Fatalf("report = %+v", rep)
	}
	pdb, err := sql.Open("sqlite", ProfileDBPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer pdb.Close()
	var payload []byte
	if err := pdb.QueryRow(`SELECT payload FROM endpoint_profile WHERE endpoint='classic_zero'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	got, err := gunzipBytes(payload)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(inner) {
		t.Fatalf("payload whitespace changed:\n got: %s\nwant: %s", got, inner)
	}
}

// A dry-run inspection must not checkpoint or otherwise write an archive file.
func TestInspectLegacyChartIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := legacyChart(t, dir, "SPX")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	writeLegacyBlob(t, db, 1000, map[string]interface{}{"classic_zero": map[string]interface{}{"spot": 6000.0}})
	db.Close()
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0o644)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := InspectLegacyChart(path)
	if err != nil {
		t.Fatalf("read-only inspect: %v", err)
	}
	if rep.Skipped != "" || rep.BlobRows != 1 {
		t.Fatalf("inspect report = %+v", rep)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("inspect changed file size %d -> %d", before.Size(), after.Size())
	}
}

func TestMigrateLegacyChartSkipsFlatBlob(t *testing.T) {
	dir := t.TempDir()
	path := legacyChart(t, dir, "SPX")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Flat (pre-namespaced) blob: strikes/mini_contracts/max_priors at top.
	blob, err := gzipJSON(map[string]interface{}{
		"strikes":        json.RawMessage(`[[6000,1.0,2.0,[1.0]]]`),
		"mini_contracts": json.RawMessage(`[[6000,0.4,0.5,1.0,[1.0],0,null]]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, profiles_blob) VALUES (?, ?, ?)`, 1000.0, 6000.0, blob); err != nil {
		t.Fatal(err)
	}
	db.Close()

	rep, err := MigrateLegacyChart(path)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Skipped == "" {
		t.Fatalf("flat blob should be skipped, got %+v", rep)
	}
	if _, err := os.Stat(ProfileDBPath(path)); !os.IsNotExist(err) {
		t.Fatalf("sibling file should not be created for a flat blob")
	}
}

func TestMigrateLegacyChartSkipsEmptyColumn(t *testing.T) {
	dir := t.TempDir()
	path := legacyChart(t, dir, "SPX")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, profiles_blob) VALUES (?, ?, NULL)`, 1000.0, 6000.0); err != nil {
		t.Fatal(err)
	}
	db.Close()

	rep, err := MigrateLegacyChart(path)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Skipped == "" {
		t.Fatalf("empty column should be skipped, got %+v", rep)
	}
}
