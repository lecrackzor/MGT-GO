package database

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// MGT-016: the profile snapshot reports, per layer, the served row's timestamp
// and the newest endpoint_seen timestamp. When gamma_zero stops being collected
// at 10:02 while the others continue, its LayerSeen is left at 10:02 and a
// request at 10:30 yields an age of ~28 minutes, which the UI flags stale.
func TestProfileSnapshotReportsLayerAge(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true, ProfileSampleSeconds: 5}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	at1002 := float64(time.Date(2026, 11, 17, 10, 2, 0, 0, et).Unix())
	at1030 := float64(time.Date(2026, 11, 17, 10, 30, 0, 0, et).Unix())

	gamma := `{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`
	classic := `{"strikes":[[6000,2,0,[1,2,3,4,5]]]}`

	// gamma_zero last written at 10:02; classic_zero written through 10:30.
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: at1002, Scalars: map[string]interface{}{"spot": 7400.0},
			Profiles: map[string]interface{}{"gamma_zero": []byte(gamma)}, Date: date,
			EndpointTS: map[string]float64{"gamma_zero": at1002}},
		{Ticker: "SPX", Timestamp: at1030, Scalars: map[string]interface{}{"spot": 7401.0},
			Profiles: map[string]interface{}{"classic_zero": []byte(classic)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": at1030}},
	}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	// A leftover endpoint not in the requested layer set must not leak into
	// layer_seen and keep the stale note alive.
	profilePath := ProfileDBPath(dw.getDBPath("SPX", date))
	pdb, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pdb.Exec(`PRAGMA busy_timeout=10000`); err != nil {
		pdb.Close()
		t.Fatal(err)
	}
	if _, err := pdb.Exec(`INSERT OR REPLACE INTO endpoint_seen (endpoint, vendor_ts, fetched_at) VALUES ('ghost_zero', ?, ?)`, at1002, at1030); err != nil {
		pdb.Close()
		t.Fatal(err)
	}
	pdb.Close()

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	snap, err := dl.LoadProfile("SPX", date, &at1030, []string{"gamma_zero", "classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	if snap == nil || snap.LayerSeen == nil {
		t.Fatalf("snapshot/layer_seen missing: %+v", snap)
	}
	gammaSeen, ok := snap.LayerSeen["gamma_zero"]
	if !ok {
		t.Fatalf("gamma_zero not in layer_seen: %#v", snap.LayerSeen)
	}
	if gammaSeen != at1002 {
		t.Fatalf("gamma_zero layer_seen = %v, want 10:02 %v", gammaSeen, at1002)
	}
	if age := at1030 - gammaSeen; int(age/60) != 28 {
		t.Fatalf("gamma_zero age = %v s, want ~28m", age)
	}
	if classicSeen := snap.LayerSeen["classic_zero"]; classicSeen != at1030 {
		t.Fatalf("classic_zero layer_seen = %v, want 10:30", classicSeen)
	}
	if _, ok := snap.LayerSeen["ghost_zero"]; ok {
		t.Fatalf("unrequested endpoint leaked into layer_seen: %#v", snap.LayerSeen)
	}
	// LayerTS records the served row for each.
	if snap.LayerTS["gamma_zero"] != at1002 || snap.LayerTS["classic_zero"] != at1030 {
		t.Fatalf("layer_ts = %#v", snap.LayerTS)
	}
}
