package database

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// A poll whose fields were all placeholder/null drops every scalar. Stamping
// src anyway created a timestamp+src hole row that drew as a phantom bar.
func TestWriteDataEntryPlaceholderOnlyDoesNotCreateChartRow(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 11, 20, 10, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	dw.mu.Lock()
	dw.lastFlushTime["SPX"] = time.Now()
	dw.mu.Unlock()

	if err := dw.WriteDataEntry("SPX", float64(when.Unix()), map[string]interface{}{
		"spot":          0.0, // pre-open placeholder
		"major_pos_vol": 0.0, // level placeholder
	}, false); err != nil {
		t.Fatalf("WriteDataEntry: %v", err)
	}
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatalf("FlushTicker: %v", err)
	}

	path := dw.getDBPath("SPX", date)
	if _, err := os.Stat(path); err == nil {
		db, openErr := sql.Open("sqlite", path)
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer db.Close()
		var rows int
		if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Fatalf("placeholder-only poll wrote %d hole row(s)", rows)
		}
	}
}

// A profile-only sample has no scalar columns. writeChartRows must skip it so
// it never inserts a timestamp-only row; flushProfiles still stores its ladder.
func TestWriteChartRowsSkipsProfileOnlySample(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 11, 20, 10, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	write := &PendingWrite{
		Ticker:    "SPX",
		Timestamp: float64(when.Unix()),
		Scalars:   map[string]interface{}{},
		Profiles:  map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[[6000,1,0]]}`)},
		Date:      date,
	}
	if err := dw.writeChartRows("SPX", date, []*PendingWrite{write}); err != nil {
		t.Fatalf("writeChartRows: %v", err)
	}
	path := dw.getDBPath("SPX", date)
	if _, err := os.Stat(path); err == nil {
		db, openErr := sql.Open("sqlite", path)
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer db.Close()
		var rows int
		if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Fatalf("profile-only sample wrote %d timestamp-only row(s)", rows)
		}
	}
}
