package database

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// R13-1: rows stamped outside this date's session cannot be filled from that
// session's major feed. Counting them kept Pending > 0 forever.
func TestLoadBarsMissingMajorLevelsStaysInSession(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	inSession := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	outOfSession := float64(time.Date(2026, 11, 17, 3, 0, 0, 0, et).Unix())

	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: inSession, Scalars: map[string]interface{}{"spot": 7400.0}, Date: date},
		{Ticker: "SPX", Timestamp: outOfSession, Scalars: map[string]interface{}{"spot": 7401.0}, Date: date},
	}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	got, err := dl.LoadBarsMissingMajorLevels("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != inSession {
		t.Fatalf("missing-major timestamps = %v, want only the in-session row %v", got, inSession)
	}
}
