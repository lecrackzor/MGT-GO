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

// A profile insert error must not try to take profileMu again while flushProfiles
// already holds it; that deadlocks the flush goroutine and blocks Close.
func TestFlushProfilesInsertErrorDoesNotSelfDeadlock(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{
		DataDirectory:       filepath.Join(dir, "Tickers"),
		CollectAllEndpoints: true,
	}
	dw := NewDataWriter(settings, func(string, string) {})
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, utils.GetMarketTimezone())
	path := ProfileDBPath(dw.getDBPath("SPX", date))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", SQLiteURI(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureProfileTable(db); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_profile_insert BEFORE INSERT ON endpoint_profile
		BEGIN SELECT RAISE(ABORT, 'profile insert blocked'); END`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	writes := []*PendingWrite{{
		Ticker:    "SPX",
		Timestamp: float64(time.Date(2026, 11, 17, 10, 0, 0, 0, utils.GetMarketTimezone()).Unix()),
		Profiles: map[string]interface{}{
			"classic_zero": json.RawMessage(`{"spot":6000,"strikes":[[6000,1,0]]}`),
		},
	}}
	done := make(chan error, 1)
	go func() {
		done <- dw.flushProfiles("SPX", dw.getDBPath("SPX", date), writes, true)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("triggered profile insert returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("flushProfiles self-deadlocked on the profile insert error path")
	}
	if err := dw.Close(); err != nil {
		t.Fatalf("writer close after failed flush: %v", err)
	}
}
