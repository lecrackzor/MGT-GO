package database

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// Close must drain the per-ticker queue workers before the final flush and pool
// close. Samples still in the queue at shutdown used to race the pool close.
func TestCloseDrainsQueuedWrites(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})

	et := utils.GetMarketTimezone()
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, et).Unix()
	const n = 64
	for i := 0; i < n; i++ {
		dw.Enqueue(WriteRequest{
			Ticker:    "SPY",
			Timestamp: float64(base + int64(i)),
			Data:      map[string]interface{}{"spot": 100.0 + float64(i)},
		})
	}
	if err := dw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	day := time.Date(2026, 12, 1, 0, 0, 0, 0, et)
	db, err := NewDBConnection(DBPath(settings.DataDirectory, "SPY", day, nil, "backfill"))
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	defer db.Close()
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != n {
		t.Fatalf("rows on disk = %d, want all %d queued writes", rows, n)
	}
}
