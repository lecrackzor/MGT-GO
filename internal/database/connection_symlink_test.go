package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Sidecar checks must follow a symlinked database to its real -wal file;
// otherwise NewDBConnection opens immutable=1 and silently reads stale data.
func TestNewDBConnectionFollowsSymlinkForWAL(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.db")
	db, err := sql.Open("sqlite", real)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot) VALUES (1, 6000)`); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if info, err := os.Stat(real + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("test setup: real WAL is empty: info=%v err=%v", info, err)
	}
	readOnly, err := NewDBConnection(link)
	if err == nil {
		readOnly.Close()
		t.Fatal("NewDBConnection opened a symlinked DB with a live WAL (would read stale data)")
	}
	if !strings.Contains(err.Error(), "live WAL") {
		t.Fatalf("error = %v, want live WAL refusal", err)
	}
}
