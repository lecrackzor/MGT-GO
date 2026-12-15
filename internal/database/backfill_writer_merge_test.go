package database

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// A live or intraday row may exist at a timestamp before the EOD archive
// arrives. Recovery must fill only the columns the live row lacks, never
// overwrite a known live value with the archive's older copy.
func TestWriteBackfillScalarsFillsNullsWithoutReplacingLiveValues(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	date := time.Date(2026, 11, 17, 10, 0, 0, 0, utils.GetMarketTimezone())
	ts := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, utils.GetMarketTimezone()).Unix())
	path := dw.getDBPath("SPX", date)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL, zero_gamma REAL, src INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma, src) VALUES (?, 6000, NULL, 0)`, ts); err != nil {
		t.Fatal(err)
	}
	db.Close()

	written, err := dw.WriteBackfillScalars("SPX", date, []BackfillRow{{
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 5999.0, "zero_gamma": 6100.0},
	}}, RowSourceEOD)
	if err != nil {
		t.Fatal(err)
	}
	if written != 1 {
		t.Fatalf("written = %d, want 1 updated row", written)
	}
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var spot, zero float64
	var src int
	if err := check.QueryRow(`SELECT spot, zero_gamma, src FROM ticker_data WHERE timestamp = ?`, ts).Scan(&spot, &zero, &src); err != nil {
		t.Fatal(err)
	}
	if spot != 6000 {
		t.Fatalf("spot = %v, want live value 6000", spot)
	}
	if zero != 6100 {
		t.Fatalf("zero_gamma = %v, want archive fill 6100", zero)
	}
	if src != 0 {
		t.Fatalf("src = %d, want live source preserved", src)
	}

	// A retry with nothing left to fill must not be counted as recovered.
	again, err := dw.WriteBackfillScalars("SPX", date, []BackfillRow{{
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 5999.0, "zero_gamma": 6100.0},
	}}, RowSourceEOD)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("no-op retry counted %d recovered rows, want 0", again)
	}
}

// A legacy row with placeholder zeros is repaired by archive merge without
// relabeling its provenance.
func TestWriteBackfillScalarsRepairsLegacyZeros(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	date := time.Date(2026, 11, 17, 10, 0, 0, 0, utils.GetMarketTimezone())
	ts := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, utils.GetMarketTimezone()).Unix())
	path := dw.getDBPath("SPX", date)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL, zero_gamma REAL, src INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma, src) VALUES (?, 0, 0, NULL)`, ts); err != nil {
		t.Fatal(err)
	}
	db.Close()

	written, err := dw.WriteBackfillScalars("SPX", date, []BackfillRow{{
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 6000.0, "zero_gamma": 5990.0},
	}}, RowSourceEOD)
	if err != nil {
		t.Fatal(err)
	}
	if written != 1 {
		t.Fatalf("written = %d, want 1 repaired row", written)
	}
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var spot, zero float64
	var src sql.NullInt64
	if err := check.QueryRow(`SELECT spot, zero_gamma, src FROM ticker_data WHERE timestamp = ?`, ts).Scan(&spot, &zero, &src); err != nil {
		t.Fatal(err)
	}
	if spot != 6000 || zero != 5990 {
		t.Fatalf("repaired = spot %v zero %v, want 6000/5990", spot, zero)
	}
	if src.Valid {
		t.Fatalf("existing row src was relabeled to %d", src.Int64)
	}
}
