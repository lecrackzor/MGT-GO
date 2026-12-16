package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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

// A user-controlled directory may contain URI syntax. The write and read DSNs
// must encode it so SQLite opens the literal path instead of a fragment/query.
func TestSQLiteDSNsEncodeSpecialPaths(t *testing.T) {
	dir := t.TempDir()
	// '?' is a query separator in a URI but illegal in a Windows file name, so
	// the fixture covers the separators each OS can actually create.
	name := "a#b%20c db.db"
	if runtime.GOOS != "windows" {
		name = "a#b?c%d db.db"
	}
	literal := filepath.Join(dir, name)
	w, err := sql.Open("sqlite", WritableDSN(literal))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE t(x)`); err != nil {
		w.Close()
		t.Fatalf("create through writable DSN: %v", err)
	}
	if _, err := w.Exec(`INSERT INTO t VALUES (7)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()
	if _, err := os.Stat(literal); err != nil {
		t.Fatalf("literal path was not created: %v", err)
	}

	ro, err := sql.Open("sqlite", ReadOnlyDSN(literal))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var x int
	if err := ro.QueryRow(`SELECT x FROM t`).Scan(&x); err != nil || x != 7 {
		t.Fatalf("read through read-only DSN = %d, err=%v", x, err)
	}
}

// A DELETE-mode archive is still readable through the loader. A read-only
// connection must not try to switch it to WAL.
func TestReadOnlyPoolReadsDeleteModeDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	w, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE ticker_data(timestamp REAL)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if _, err := w.Exec(`INSERT INTO ticker_data VALUES (1)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()
	pool := NewConnectionPool(2, time.Minute, time.Minute)
	defer pool.Close()
	db, err := pool.GetConnection(path, true)
	if err != nil {
		t.Fatalf("read-only DELETE-mode open: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("read-only DELETE-mode query = %d, %v", n, err)
	}
}

// Audit tools must not silently ignore committed WAL rows.
func TestNewDBConnectionRejectsLiveWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	w, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE t(x)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if _, err := w.Exec(`INSERT INTO t VALUES (1)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		w.Close()
		t.Fatalf("fixture has no live WAL: %v", err)
	}
	db, err := NewDBConnection(path)
	if err == nil {
		db.Close()
		w.Close()
		t.Fatal("NewDBConnection accepted a live WAL sidecar")
	}
	w.Close()
}

// A late HTTP request after shutdown must not reopen a pool whose cleanup
// goroutine has stopped and whose close already checkpointed the WAL.
func TestConnectionPoolRejectsOpenAfterClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SPY.db")
	w, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE t(x)`); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()

	pool := NewConnectionPool(4, time.Minute, time.Minute)
	if _, err := pool.GetConnection(path, true); err != nil {
		pool.Close()
		t.Fatalf("first checkout: %v", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.GetConnection(path, true); err == nil {
		pool.Close()
		t.Fatal("GetConnection after Close reopened the pool")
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
