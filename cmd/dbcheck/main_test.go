package main

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// openForSeed opens a chart file read-write and creates the minimal schema.
func openForSeed(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}

func insertTS(t *testing.T, db *sql.DB, unix int64, spot float64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot) VALUES (?, ?)`, float64(unix), spot); err != nil {
		t.Fatal(err)
	}
}

// MGT-003: a folder that holds two ET dates is reported as cross_date, and its
// rows outside the folder's session are counted, without writing to the file.
func TestAuditChartFindsCrossDateAndOutOfSession(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()

	folderDay := time.Date(2026, 1, 23, 0, 0, 0, 0, loc)
	folderName := "Tickers " + folderDay.Format("01.02.2006")
	folderPath := filepath.Join(root, folderName)
	if err := os.MkdirAll(folderPath, 0755); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(folderPath, "ES_SPX.db")
	db := openForSeed(t, path)
	// Two in-session rows on Friday 01-23 and one on Monday 01-26.
	insertTS(t, db, time.Date(2026, 1, 23, 10, 0, 0, 0, loc).Unix(), 6000)
	insertTS(t, db, time.Date(2026, 1, 23, 15, 0, 0, 0, loc).Unix(), 6005)
	insertTS(t, db, time.Date(2026, 1, 26, 9, 30, 0, 0, loc).Unix(), 6010)
	db.Close()

	folders, err := dayFolders(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 || folders[0].dateS != "2026-01-23" {
		t.Fatalf("folders = %+v", folders)
	}

	rep := auditChart(path, "ES_SPX", folders[0])
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if !rep.CrossDate || rep.CrossDateRows != 1 {
		t.Fatalf("cross_date=%v rows=%d, want one Monday row", rep.CrossDate, rep.CrossDateRows)
	}
	if rep.OutOfSession != 1 {
		t.Fatalf("out_of_session=%d, want 1", rep.OutOfSession)
	}
	if rep.Rows != 3 {
		t.Fatalf("rows=%d, want 3", rep.Rows)
	}

	// The audit must not have written to the file: the row count is unchanged
	// and no table was created.
	check, err := openReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var n int
	if err := check.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("row count changed to %d", n)
	}
}

func gzipLadder(t *testing.T, raw string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Stored ladders are gzip-framed. The keyframe check has to decompress them:
// unmarshalling the raw blob treated every row as a keyframe, so a delta-only
// chain was never reported. It must also cover the revamp fill2 table.
func TestAuditProfilesChecksCompressedKeyframesAndFill2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPX.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (timestamp REAL, endpoint TEXT, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile_fill2 (timestamp REAL, endpoint TEXT, chain INTEGER, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	delta := gzipLadder(t, `{"_d":1,"_f":2,"n":1}`)
	keyframe := gzipLadder(t, `{"_f":2,"strikes":[]}`)
	// Live chain: deltas only, no keyframe.
	for _, ts := range []float64{200, 201} {
		if _, err := db.Exec(`INSERT INTO endpoint_profile VALUES (?, 'classic_zero', ?)`, ts, delta); err != nil {
			t.Fatal(err)
		}
	}
	// Fill2: chain 1 has no keyframe; chain 2 starts with a keyframe then a delta.
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (300, 'classic_zero', 1, ?)`, delta); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (400, 'classic_zero', 2, ?)`, keyframe); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (401, 'classic_zero', 2, ?)`, delta); err != nil {
		t.Fatal(err)
	}
	db.Close()

	rep := auditProfiles(path, "SPX", dayFolder{})
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.LadderKeyframeMissing != 2 {
		t.Fatalf("keyframe_missing = %d, want 2 (live chain + fill2 chain 1)", rep.LadderKeyframeMissing)
	}
	if rep.Rows != 5 {
		t.Fatalf("rows = %d, want 5 across live and fill2 tables", rep.Rows)
	}
}

// A rowid-backed chart inserted out of timestamp order must report
// non_monotonic; ordering the scan by timestamp used to hide it.
func TestAuditChartDetectsStoredNonMonotonicRows(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	folderDay := time.Date(2026, 10, 19, 0, 0, 0, 0, loc)
	folderPath := filepath.Join(root, "Tickers "+folderDay.Format("01.02.2006"))
	if err := os.MkdirAll(folderPath, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folderPath, "SPY.db")
	db := openForSeed(t, path)
	at := func(s int) int64 { return time.Date(2026, 10, 19, 10, 0, s, 0, loc).Unix() }
	insertTS(t, db, at(2), 500)
	insertTS(t, db, at(1), 501)
	insertTS(t, db, at(3), 502)
	db.Close()

	folders, err := dayFolders(root)
	if err != nil {
		t.Fatal(err)
	}
	rep := auditChart(path, "SPY", folders[0])
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.NonMonotonic != 1 {
		t.Fatalf("non_monotonic = %d, want 1", rep.NonMonotonic)
	}
}

// A folder whose rows all fall inside its own session is clean.
func TestAuditChartCleanSession(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	folderDay := time.Date(2026, 10, 16, 0, 0, 0, 0, loc)
	folderPath := filepath.Join(root, "Tickers "+folderDay.Format("01.02.2006"))
	if err := os.MkdirAll(folderPath, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folderPath, "SPY.db")
	db := openForSeed(t, path)
	insertTS(t, db, time.Date(2026, 10, 16, 10, 0, 0, 0, loc).Unix(), 500)
	insertTS(t, db, time.Date(2026, 10, 16, 15, 30, 0, 0, loc).Unix(), 501)
	db.Close()

	folders, err := dayFolders(root)
	if err != nil {
		t.Fatal(err)
	}
	rep := auditChart(path, "SPY", folders[0])
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.CrossDate || rep.OutOfSession != 0 || rep.NonMonotonic != 0 || rep.DuplicateTS != 0 {
		t.Fatalf("clean session flagged: %+v", rep)
	}
	if rep.Rows != 2 {
		t.Fatalf("rows=%d, want 2", rep.Rows)
	}
}
