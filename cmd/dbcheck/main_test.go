package main

import (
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
