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

// A setup failure after Pin must release the pin and discard the bad handle.
// Discard alone skips pinned connections, leaving pins stuck and the entry
// permanently unreaped.
func TestOpenFillLadderSessionReleasesPinOnSetupError(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, et)
	chartPath := DBPath(settings.DataDirectory, "SPY", date, nil, "backfill")
	profilePath := ProfileDBPath(chartPath)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o755); err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	// Wrong shape on purpose: CREATE TABLE IF NOT EXISTS succeeds, then the
	// index creation fails because endpoint/timestamp do not exist.
	if _, err := seed.Exec(`CREATE TABLE endpoint_profile_fill (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	seed.Close()

	dw := NewDataWriter(settings, func(string, string) {})
	defer dw.Close()
	if _, err := dw.OpenFillLadderSession("SPY", date, 1, 0); err == nil {
		t.Fatal("expected setup error on malformed fill table")
	}
	dw.pool.mu.RLock()
	pc := dw.pool.connections[profilePath]
	pins := -1
	if pc != nil {
		pins = pc.pins
	}
	dw.pool.mu.RUnlock()
	if pc != nil && pins != 0 {
		t.Fatalf("pin leaked after setup error: pins=%d", pins)
	}
	if pc != nil {
		t.Fatal("failed handle stayed pooled after unpin+discard")
	}
}
