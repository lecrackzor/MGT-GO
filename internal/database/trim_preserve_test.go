package database

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestTrimProfileFilePreservesSeenRowsAndFillIndexes(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "SPY.profiles.db")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	stmts := []string{
		`CREATE TABLE endpoint_profile (timestamp REAL, endpoint TEXT, payload BLOB, PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`,
		`CREATE TABLE endpoint_profile_fill (timestamp REAL NOT NULL, endpoint TEXT NOT NULL, payload BLOB NOT NULL, PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`,
		`CREATE TABLE endpoint_profile_fill2 (timestamp REAL NOT NULL, endpoint TEXT NOT NULL, chain INTEGER NOT NULL, payload BLOB NOT NULL, PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`,
		`CREATE TABLE endpoint_seen (endpoint TEXT PRIMARY KEY, vendor_ts REAL NOT NULL, fetched_at REAL NOT NULL) WITHOUT ROWID`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	payload, err := gzipJSON([]byte(`{"spot":10,"strikes":[[100,1,0]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile VALUES (1000, 'classic_zero', ?)`, payload); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill VALUES (1000, 'classic_zero', ?)`, payload); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (1000, 'classic_zero', 1, ?)`, payload); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_seen VALUES ('classic_zero', 1000, 2000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	dst := filepath.Join(dir, "trimmed.profiles.db")
	if _, err := TrimProfileFile(src, dst, 5.0); err != nil {
		t.Fatalf("trim: %v", err)
	}
	out, err := sql.Open("sqlite", "file:"+dst+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	var endpoint string
	var vendor, fetched float64
	if err := out.QueryRow(`SELECT endpoint, vendor_ts, fetched_at FROM endpoint_seen`).Scan(&endpoint, &vendor, &fetched); err != nil {
		t.Fatalf("endpoint_seen lost by trim: %v", err)
	}
	if endpoint != "classic_zero" || vendor != 1000 || fetched != 2000 {
		t.Fatalf("endpoint_seen = %s %v %v", endpoint, vendor, fetched)
	}
	// Both fill indexes must exist and be used for the probe joins.
	for _, idx := range []string{
		"idx_endpoint_profile_ep_ts",
		"idx_endpoint_profile_fill_ep_ts",
		"idx_endpoint_profile_fill2_ep_chain_ts",
		"idx_endpoint_profile_fill2_ep_ts",
	} {
		var name string
		if err := out.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
			t.Fatalf("index %s missing after trim: %v", idx, err)
		}
	}
}
