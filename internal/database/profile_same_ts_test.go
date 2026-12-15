package database

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// R15-1: a ladder update stamped at the current head time must be written.
// The cadence check used to see a zero difference and skip the sample after
// the head had already been mutated, so the new ladder was dropped.
func TestProfileSameTimestampUpdateIsStored(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		CollectAllEndpoints:  true,
		ProfileSampleSeconds: 5,
	}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	ts := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	first := json.RawMessage(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`)
	second := json.RawMessage(`{"strikes":[[6100,1,0,[1,2,3,4,5]]]}`)

	for _, ladder := range []json.RawMessage{first, second} {
		dw.mu.Lock()
		dw.pendingWrites["SPX"] = []*PendingWrite{{
			Ticker:     "SPX",
			Timestamp:  ts,
			Scalars:    map[string]interface{}{"spot": 7400.0},
			Profiles:   map[string]interface{}{"classic_zero": ladder},
			Date:       date,
			EndpointTS: map[string]float64{"classic_zero": ts},
		}}
		dw.mu.Unlock()
		if err := dw.FlushTicker("SPX"); err != nil {
			t.Fatal(err)
		}
	}

	path := ProfileDBPath(dw.getDBPath("SPX", date))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var payload []byte
	if err := db.QueryRow(
		`SELECT payload FROM endpoint_profile WHERE endpoint = 'classic_zero' AND timestamp = ?`, ts,
	).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	raw, err := DecompressFillPayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "6100") {
		t.Fatalf("same-timestamp ladder update was dropped: %s", raw)
	}
}
