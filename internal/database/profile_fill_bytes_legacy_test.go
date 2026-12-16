package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// A legacy-only profile file has endpoint_profile_fill but no fill2 table. The
// byte-cap starting spend must still count the legacy mirror instead of
// swallowing the missing table as zero.
func TestFillLadderBytesCountsLegacyOnlyFile(t *testing.T) {
	settings := &config.Settings{DataDirectory: filepath.Join(t.TempDir(), "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	// Close before t.TempDir's cleanup: its writer lock keeps the lock file
	// open, and Windows refuses to delete a file another process holds.
	defer dw.Close()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, utils.GetMarketTimezone())
	path := ProfileDBPath(dw.getDBPath("SPY", date))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile_fill (
		timestamp REAL NOT NULL, endpoint TEXT NOT NULL, payload BLOB NOT NULL,
		PRIMARY KEY (timestamp, endpoint)) WITHOUT ROWID`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	payload := []byte("legacy-payload-bytes")
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill VALUES (1000, 'classic_zero', ?)`, payload); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	got, err := dw.FillLadderBytes("SPY", date)
	if err != nil {
		t.Fatalf("FillLadderBytes: %v", err)
	}
	if got != int64(len(payload)) {
		t.Fatalf("FillLadderBytes = %d, want %d", got, len(payload))
	}
}
