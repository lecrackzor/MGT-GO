package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A4: NewDBConnection on a missing path must error and must not create a file.
// Before the fix the immutable DSN created a 0-byte database at the path.
func TestNewDBConnectionMissingPathCreatesNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.db")
	db, err := NewDBConnection(missing)
	if err == nil {
		db.Close()
		t.Fatal("NewDBConnection accepted a missing path")
	}
	if _, statErr := os.Stat(missing); statErr == nil {
		t.Fatal("NewDBConnection created a file at a missing path")
	}
}

// A5: a literal %xx in a filename must survive, not be percent-decoded. The DSN
// escapes % as %25, so a file named a%41b.db is opened as that exact name, not
// aAb.db.
func TestImmutableDSNDoesNotDecodePercent(t *testing.T) {
	dir := t.TempDir()
	literal := filepath.Join(dir, "a%41b.db")
	if _, err := os.Stat(literal); err == nil {
		t.Fatal("fixture already exists")
	}
	w, err := sql.Open("sqlite", literal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE t(x)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()

	// Opening through the immutable DSN must reach a%41b.db, not aAb.db.
	db, err := NewDBConnection(literal)
	if err != nil {
		t.Fatalf("open literal %%41 path: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 't'`).Scan(&n); err != nil || n != 1 {
		db.Close()
		t.Fatalf("read literal %%41 path: n=%d err=%v", n, err)
	}
	db.Close()

	if _, err := os.Stat(filepath.Join(dir, "aAb.db")); err == nil {
		t.Fatal("a%%41b.db was decoded to aAb.db")
	}

	// The DSN itself must contain the escaped percent, never the raw literal.
	dsn := ImmutableDSN(literal)
	if strings.Contains(dsn, "%41") {
		t.Fatalf("dsn left %%41 unescaped: %s", dsn)
	}
	if !strings.Contains(dsn, "%2541") {
		t.Fatalf("dsn did not escape %% to %%25: %s", dsn)
	}
}

// The read-only guarantee is unchanged: every mode=ro&immutable=1 handle refuses
// a write, and a real file still reads.
func TestImmutableDSNStillReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "real.db")
	w, _ := sql.Open("sqlite", path)
	if _, err := w.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`INSERT INTO t VALUES (7)`); err != nil {
		t.Fatal(err)
	}
	w.Close()

	db, err := NewDBConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var x int
	if err := db.QueryRow(`SELECT x FROM t`).Scan(&x); err != nil || x != 7 {
		t.Fatalf("read = %d err=%v, want 7", x, err)
	}
	if _, err := db.Exec(`INSERT INTO t VALUES (8)`); err == nil {
		t.Fatal("immutable handle accepted a write")
	}
}
