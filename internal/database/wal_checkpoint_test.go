package database

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

func walTestSettings(dir string) *config.Settings {
	return &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
}

// Closing the writer while a read-only loader still holds the file makes the
// TRUNCATE checkpoint return busy, stranding committed rows in a .db-wal that
// immutable audit tools (and a later copy of only the .db) cannot see. The app
// closes the loader first; this verifies that order merges the rows and clears
// the WAL.
func TestLoaderCloseBeforeWriterCheckpointsWAL(t *testing.T) {
	dir := t.TempDir()
	settings := walTestSettings(dir)
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, et)

	writer := NewDataWriter(settings, func(string, string) {})
	loader := NewDataLoader(settings, func(string, string) {})

	rows := make([]BackfillRow, 0, 50)
	for i := 0; i < 50; i++ {
		rows = append(rows, BackfillRow{
			Timestamp: 1796135400 + float64(i),
			Scalars:   map[string]interface{}{"spot": 100.0 + float64(i)},
		})
	}
	if _, err := writer.WriteBackfillScalars("SPY", date, rows, RowSourceEOD); err != nil {
		t.Fatalf("write rows: %v", err)
	}
	// Open the read-only loader handle and keep it open while closing the
	// writer would reproduce the old order. Here we use the app's order.
	if _, err := loader.LoadBarsMissingMajorLevels("SPY", date); err != nil {
		t.Fatalf("open loader handle: %v", err)
	}
	if err := loader.Close(); err != nil {
		t.Fatalf("close loader: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	path := DBPath(settings.DataDirectory, "SPY", date, nil, "backfill")
	walPath := path + "-wal"
	if info, err := os.Stat(walPath); err == nil && info.Size() > 0 {
		t.Fatalf("WAL still holds %d bytes after orderly shutdown", info.Size())
	}
	db, err := NewDBConnection(path)
	if err != nil {
		t.Fatalf("open immutable: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != len(rows) {
		t.Fatalf("immutable main DB has %d rows, want %d merged from WAL", n, len(rows))
	}
}
