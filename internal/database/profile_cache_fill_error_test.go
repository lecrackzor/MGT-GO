package database

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// A corrupt fill chain must surface through the cached read path too, not fall
// through to live data with a nil error.
func TestProfileCacheReturnsFillChainError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPY.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (
		timestamp REAL, endpoint TEXT, payload BLOB,
		PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile_fill2 (
		timestamp REAL, endpoint TEXT, chain INTEGER, payload BLOB,
		PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	live, err := gzipJSON([]byte(`{"spot":10,"strikes":[[100,1,0]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile VALUES (1000, 'classic_zero', ?)`, live); err != nil {
		t.Fatal(err)
	}
	// Invalid gzip payload in the fill chain: rebuilding it must fail.
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (1010, 'classic_zero', 1, ?)`, []byte("not gzip")); err != nil {
		t.Fatal(err)
	}
	dl := NewDataLoader(nil, func(string, string) {})
	defer dl.Close()
	at := 1020.0
	if _, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at); err == nil {
		t.Fatal("profileAtCached hid a corrupt fill-chain error")
	}
}
