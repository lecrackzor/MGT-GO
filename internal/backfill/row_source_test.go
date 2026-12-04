package backfill

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// MGT-018: rows written by the intraday route carry src=1 and rows written by
// the eod archive carry src=2, while live rows stay src=0. A recovered row never
// overwrites a live one, so the live src survives.
func TestBackfillRowsCarryTheirSource(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := database.NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())

	// One live row at base, intraday at base+1, eod at base+2.
	if err := dw.WriteDataEntry("SPX", base, map[string]interface{}{"spot": 7400.0}, true); err != nil {
		t.Fatal(err)
	}
	intraday := []database.BackfillRow{{Timestamp: base + 1, Scalars: map[string]interface{}{"spot": 7401.0}}}
	if _, err := dw.WriteBackfillScalars("SPX", date, intraday, database.RowSourceIntraday); err != nil {
		t.Fatal(err)
	}
	eod := []database.BackfillRow{{Timestamp: base + 2, Scalars: map[string]interface{}{"spot": 7402.0}}}
	if _, err := dw.WriteBackfillScalars("SPX", date, eod, database.RowSourceEOD); err != nil {
		t.Fatal(err)
	}
	// A recovered row at a live timestamp must not change the live row's src.
	again := []database.BackfillRow{{Timestamp: base, Scalars: map[string]interface{}{"spot": 9999.0}}}
	if _, err := dw.WriteBackfillScalars("SPX", date, again, database.RowSourceEOD); err != nil {
		t.Fatal(err)
	}
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	path := database.DBPath(settings.DataDirectory, "SPX", date, nil, "test")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	want := map[float64]int64{base: 0, base + 1: 1, base + 2: 2}
	for ts, src := range want {
		var got int64
		if err := db.QueryRow(`SELECT src FROM ticker_data WHERE timestamp = ?`, ts).Scan(&got); err != nil {
			t.Fatalf("ts %v: %v", ts, err)
		}
		if got != src {
			t.Fatalf("ts %v src = %d, want %d", ts, got, src)
		}
	}
}
