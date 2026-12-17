package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// A scan error means the handle returned a row that does not match the query
// contract. It must be discarded, not released back to the pool for the next
// reader to pick up.
func TestMissingMajorRowsScanErrorDiscardsHandle(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, utils.GetMarketTimezone())
	dl := NewDataLoader(settings, func(string, string) {})
	defer dl.Close()

	path := DBPath(settings.DataDirectory, "SPY", date, nil, "loader")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	open, _ := utils.MarketOpenCloseTimes(date)
	if _, err := db.Exec(`CREATE TABLE raw_data (ts REAL, call TEXT, put REAL)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO raw_data VALUES (?, 'not-a-number', NULL)`, float64(open.Unix())); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// The view selects the row (put IS NULL satisfies the missing-major clause)
	// but returns a non-numeric call column that sql.NullFloat64 cannot scan.
	if _, err := db.Exec(`CREATE VIEW ticker_data AS SELECT ts AS timestamp, call AS major_call_gamma, put AS major_put_gamma FROM raw_data`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	if _, err := dl.missingMajorRows("SPY", date); err == nil {
		t.Fatal("missingMajorRows accepted a non-numeric timestamp")
	} else if !strings.Contains(err.Error(), "failed to scan timestamp") {
		t.Fatalf("expected the scan error path, got: %v", err)
	}
	dl.pool.mu.RLock()
	_, ok := dl.pool.connections[path]
	dl.pool.mu.RUnlock()
	if ok {
		t.Fatal("handle stayed in the pool after the scan error; it must be discarded")
	}
}
