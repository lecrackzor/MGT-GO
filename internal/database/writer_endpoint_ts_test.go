package database

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

func TestDeduplicateWritesMergesEndpointTimestamps(t *testing.T) {
	writes := []*PendingWrite{
		{
			Timestamp:  1000.0,
			Profiles:   map[string]interface{}{"gamma_zero": json.RawMessage(`{"strikes":[]}`)},
			EndpointTS: map[string]float64{"gamma_zero": 950},
		},
		{
			Timestamp:  1000.05,
			Profiles:   map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[]}`)},
			EndpointTS: map[string]float64{"classic_zero": 1000},
		},
	}
	dw := &DataWriter{}
	out := dw.deduplicateWrites(writes, 0.1)
	if len(out) != 1 {
		t.Fatalf("deduplicated writes = %d, want 1", len(out))
	}
	if out[0].EndpointTS["gamma_zero"] != 950 {
		t.Fatalf("earlier endpoint timestamp lost: %#v", out[0].EndpointTS)
	}
	if out[0].EndpointTS["classic_zero"] != 1000 {
		t.Fatalf("later endpoint timestamp wrong: %#v", out[0].EndpointTS)
	}
}

// Per-endpoint timestamps are sorted before encoding so an out-of-order later
// sample cannot write a delta older than its keyframe.
func TestFlushProfilesSortsEndpointTimestamps(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true, ProfileSampleSeconds: 1}
	dw := NewDataWriter(settings, func(string, string) {})
	defer dw.Close()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, et)

	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: 1000, Scalars: map[string]interface{}{"spot": 1.0},
			Profiles: map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[[6000,1,0]]}`)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": 1200}},
		{Ticker: "SPX", Timestamp: 1001, Scalars: map[string]interface{}{"spot": 2.0},
			Profiles: map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[[6000,2,0]]}`)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": 900}},
	}
	dw.mu.Unlock()
	if err := dw.flushTicker("SPX", true); err != nil {
		t.Fatal(err)
	}
	path := ProfileDBPath(dw.getDBPath("SPX", date))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := 900.0
	body, ts, _, err := profileAtLive(db, "classic_zero", &at)
	if err != nil {
		t.Fatalf("profile at older timestamp unreadable: %v", err)
	}
	if ts != 900 || len(body) == 0 {
		t.Fatalf("profile at 900 = ts %v body %s, want keyframe at 900", ts, body)
	}
}

// endpoint_seen.vendor_ts must not move backwards when a stale batch flushes,
// and the newest value must be the maximum across the batch rather than the
// last list entry.
func TestEndpointSeenKeepsNewestVendorTimestamp(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true, ProfileSampleSeconds: 1}
	dw := NewDataWriter(settings, func(string, string) {})
	defer dw.Close()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, et)
	raw := json.RawMessage(`{"strikes":[[6000,1,0]]}`)

	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: 1000, Scalars: map[string]interface{}{"spot": 1.0},
			Profiles: map[string]interface{}{"classic_zero": raw}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": 1200}},
		{Ticker: "SPX", Timestamp: 1001, Scalars: map[string]interface{}{"spot": 2.0},
			Profiles: map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[[6000,2,0]]}`)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": 900}},
	}
	dw.mu.Unlock()
	if err := dw.flushTicker("SPX", true); err != nil {
		t.Fatal(err)
	}
	check := func(want float64) {
		t.Helper()
		path := ProfileDBPath(dw.getDBPath("SPX", date))
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var got float64
		if err := db.QueryRow(`SELECT vendor_ts FROM endpoint_seen WHERE endpoint='classic_zero'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("endpoint_seen vendor_ts = %v, want %v", got, want)
		}
	}
	check(1200)

	// A later stale batch with an older vendor timestamp must not lower it.
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: 1100, Scalars: map[string]interface{}{"spot": 3.0},
			Profiles: map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[[6000,3,0]]}`)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": 1000}},
	}
	dw.mu.Unlock()
	if err := dw.flushTicker("SPX", true); err != nil {
		t.Fatal(err)
	}
	check(1200)
}
