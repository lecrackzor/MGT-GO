package database

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// A row stamped a few seconds before the open is accepted by ingest's 60 s
// clock-skew slack and must be readable, not hidden as out-of-session.
func TestLoadChartDataAcceptsClockSkewedOpenRow(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	defer dw.Close()
	dl := NewDataLoader(settings, func(string, string) {})
	defer dl.Close()

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, et)
	openAt, _ := utils.MarketOpenCloseTimes(date)
	ts := float64(openAt.Add(-30 * time.Second).Unix())
	dw.mu.Lock()
	dw.pendingWrites["SPY"] = []*PendingWrite{{
		Ticker: "SPY", Timestamp: ts, Scalars: map[string]interface{}{"spot": 100.0}, Date: date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPY"); err != nil {
		t.Fatal(err)
	}
	data, outOfSession, err := dl.LoadChartData("SPY", date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if outOfSession != 0 {
		t.Fatalf("out_of_session = %d, want 0 for an accepted slack row", outOfSession)
	}
	times := data["timestamp"]
	if len(times) != 1 {
		t.Fatalf("loaded %d rows, want the clock-skewed row", len(times))
	}
}
