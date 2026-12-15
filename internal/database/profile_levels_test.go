package database

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// R15-7: a recovered-only day has ladders but no major-level fields in the
// payload. The chart row still holds them, so the standalone snapshot must
// carry them as direct level columns.
func TestLoadProfileAttachesChartLevelColumns(t *testing.T) {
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
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{{
		Ticker:    "SPX",
		Timestamp: ts,
		Scalars: map[string]interface{}{
			"spot":             7400.0,
			"zero_gamma":       7390.0,
			"major_pos_vol":    6100.0,
			"major_neg_vol":    5900.0,
			"major_long_gamma": 6050.0,
			"major_positive":   0.0, // vendor placeholder, must stay absent
		},
		Profiles:   map[string]interface{}{"classic_zero": json.RawMessage(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`)},
		Date:       date,
		EndpointTS: map[string]float64{"classic_zero": ts},
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	snap, err := dl.LoadProfile("SPX", date, &ts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.MajorPosVol == nil || *snap.MajorPosVol != 6100 {
		t.Fatalf("major_pos_vol = %v, want 6100", snap.MajorPosVol)
	}
	if snap.MajorNegVol == nil || *snap.MajorNegVol != 5900 {
		t.Fatalf("major_neg_vol = %v, want 5900", snap.MajorNegVol)
	}
	if snap.MajorLongGamma == nil || *snap.MajorLongGamma != 6050 {
		t.Fatalf("major_long_gamma = %v, want 6050", snap.MajorLongGamma)
	}
	if snap.MajorPositive != nil {
		t.Fatalf("placeholder major_positive = %v, want absent", *snap.MajorPositive)
	}
	if snap.Spot == nil || *snap.Spot != 7400 {
		t.Fatalf("spot = %v, want 7400", snap.Spot)
	}
}
