package database

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

func TestLoadBarsMissingMajorLevelsTreatsAbsentColumnAsMissing(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	ts := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	if _, err := dw.WriteBackfillScalars("SPX", date, []BackfillRow{{
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 6000.0, "major_call_gamma": 6100.0},
	}}, RowSourceEOD); err != nil {
		t.Fatal(err)
	}
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	got, err := dl.LoadBarsMissingMajorLevels("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != ts {
		t.Fatalf("pending = %v, want [%v] because the put column is absent", got, ts)
	}
	callMissing, putMissing, err := dl.LoadMissingMajorSides("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	if callMissing[ts] || !putMissing[ts] {
		t.Fatalf("sides callMissing=%v putMissing=%v, want call present and put missing", callMissing[ts], putMissing[ts])
	}
}
