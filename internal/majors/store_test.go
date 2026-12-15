package majors

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

func TestStoreWithZeroSamplesReportsPending(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := database.NewDataWriter(settings, func(string, string) {})
	defer dw.Close()
	dl := database.NewDataLoader(settings, func(string, string) {})
	defer dl.Close()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, et)
	ts := float64(time.Date(2026, 12, 1, 10, 0, 0, 0, et).Unix())
	if _, err := dw.WriteBackfillScalars("SPY", date, []database.BackfillRow{{
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 100.0},
	}}, database.RowSourceEOD); err != nil {
		t.Fatal(err)
	}
	store := &Store{writer: dw, loader: dl}
	res, err := store.store("SPY", date, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Samples != 0 || res.Pending != 1 {
		t.Fatalf("zero-sample result = %+v, want Samples=0 Pending=1", res)
	}
}

func TestLevelsFromSamplesFillsOnlyTheKnownSide(t *testing.T) {
	levels := levelsFromSamples(database.ChartSeries{100, 200}, []api.HistMajor{
		{Timestamp: 100, Call: 1, Put: 0},
		{Timestamp: 200, Call: 0, Put: 2},
	})
	if len(levels) != 2 {
		t.Fatalf("levels = %d, want 2", len(levels))
	}
	if levels[0].Call != 1 || !math.IsNaN(levels[0].Put) {
		t.Fatalf("first level = %+v, want call 1 and missing put", levels[0])
	}
	if !math.IsNaN(levels[1].Call) || levels[1].Put != 2 {
		t.Fatalf("second level = %+v, want missing call and put 2", levels[1])
	}
}

func TestLevelsFromSamplesSkipsStaleSamples(t *testing.T) {
	// A sample more than five minutes before the bar is not allowed to fill it.
	levels := levelsFromSamples(database.ChartSeries{1000}, []api.HistMajor{{Timestamp: 1, Call: 4, Put: 5}})
	if len(levels) != 0 {
		t.Fatalf("stale sample wrote %d levels", len(levels))
	}
}
