package database

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// seedMainWindow writes rows (ts, spot or nil) through the writer.
func seedMainWindow(t *testing.T, spotAt map[float64]interface{}) (*DataWriter, *DataLoader, time.Time, string) {
	t.Helper()
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	writes := make([]*PendingWrite, 0)
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	for offset := 0; offset <= 1500; offset += 100 {
		ts := base + float64(offset)
		spot, ok := spotAt[float64(offset)]
		if !ok {
			continue
		}
		scalars := map[string]interface{}{"zero_gamma": 42.0}
		if spot != nil {
			scalars["spot"] = spot
		}
		writes = append(writes, &PendingWrite{Ticker: "SPX", Timestamp: ts, Scalars: scalars, Date: date})
	}
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = writes
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	return dw, dl, date, "SPX"
}

// MGT-013 acceptance: a NULL in the newest row falls back to the last non-null
// value only within 15 minutes, and reports that value's OWN age, not the
// newest row's timestamp.
func TestMainWindowReportsFallbackAge(t *testing.T) {
	base := 0.0
	_ = base
	// spot=5000 at t=0; NULL spot at t=1400 (23m20s later). The fallback is too
	// old, so spot must read null, not 5000.
	dw, dl, date, ticker := seedMainWindow(t, map[float64]interface{}{
		0:    5000.0,
		1400: nil, // newest row: spot NULL
	})
	_ = dw
	data, err := dl.LoadTickerData(ticker, date)
	if err != nil {
		t.Fatal(err)
	}
	if vals, _ := data["spot"].([]interface{}); len(vals) != 1 || vals[0] != nil {
		t.Fatalf("spot = %#v, want nil (fallback older than 15 min dropped)", data["spot"])
	}
}

// A NULL newest row whose last value is within the window returns the value and
// its own as-of timestamp.
func TestMainWindowFallbackWithinWindowCarriesItsAge(t *testing.T) {
	// spot=5000 at t=0; NULL spot at t=600 (10 min later). The fallback is kept
	// and its as-of is t=0 (age 600 s at the newest row).
	_, dl, date, ticker := seedMainWindow(t, map[float64]interface{}{
		0:   5000.0,
		600: nil,
	})
	data, err := dl.LoadTickerData(ticker, date)
	if err != nil {
		t.Fatal(err)
	}
	vals, _ := data["spot"].([]interface{})
	if len(vals) != 1 || vals[0] != 5000.0 {
		t.Fatalf("spot = %#v, want 5000 within the window", data["spot"])
	}
	asof, _ := data["spot_asof"].([]interface{})
	if len(asof) != 1 {
		t.Fatalf("spot_asof missing: %#v", data["spot_asof"])
	}
	baseTS, _ := data["timestamp"].([]interface{})
	newest := baseTS[0].(float64)
	fallbackTS := asof[0].(float64)
	if got := newest - fallbackTS; got != 600 {
		t.Fatalf("fallback age = %v s, want 600", got)
	}
}

// A field present in the newest row reports the newest row's own as-of.
func TestMainWindowPresentFieldAsOfIsNewestRow(t *testing.T) {
	_, dl, date, ticker := seedMainWindow(t, map[float64]interface{}{
		0:   5000.0,
		100: 5010.0,
	})
	data, err := dl.LoadTickerData(ticker, date)
	if err != nil {
		t.Fatal(err)
	}
	newestTS, _ := data["timestamp"].([]interface{})
	asof, _ := data["spot_asof"].([]interface{})
	if len(asof) != 1 || asof[0] != newestTS[0] {
		t.Fatalf("spot_asof = %#v, want newest row %v", data["spot_asof"], newestTS[0])
	}
}
