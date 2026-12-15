package database

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// D5: a recovered row must not store a level column's placeholder 0. The live
// path drops it in splitCollectedFields (MGT-004); the backfill writer used to
// skip that drop, so a recovered major_pos_vol: 0 landed on disk. It must be
// stored NULL instead (the column is absent from the inserted row).
func TestBackfillDropsPlaceholderZero(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())

	rows := []BackfillRow{
		{
			Timestamp: base,
			Scalars: map[string]interface{}{
				"spot":          7400.0,
				"major_pos_vol": 0.0,   // placeholder: must become NULL
				"sum_gex_vol":   0.0,   // a real zero on a non-level column: kept
				"zero_gamma":    345.5, // a real level: kept
			},
		},
		{
			// A later row with a real major_pos_vol so the column exists; the
			// placeholder row above must still read NULL in it, not 0.
			Timestamp: base + 60,
			Scalars:   map[string]interface{}{"spot": 7401.0, "major_pos_vol": 1234.0},
		},
		{
			// D6: a recovered spot of 0 is the pre-open placeholder, dropped so
			// the column stays NULL. The later real spot keeps the column alive.
			Timestamp: base + 120,
			Scalars:   map[string]interface{}{"spot": 0.0},
		},
	}
	if _, err := dw.WriteBackfillScalars("SPX", date, rows, RowSourceIntraday); err != nil {
		t.Fatal(err)
	}

	path := dw.getDBPath("SPX", date)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// major_pos_vol is a level column: the placeholder 0 must be absent, so the
	// cell reads back NULL, not 0.
	var majorPosVol sql.NullFloat64
	if err := db.QueryRow(`SELECT major_pos_vol FROM ticker_data WHERE timestamp = ?`, base).Scan(&majorPosVol); err != nil {
		t.Fatalf("read major_pos_vol: %v", err)
	}
	if majorPosVol.Valid {
		t.Fatalf("major_pos_vol = %v, want NULL (a level 0 is a placeholder)", majorPosVol.Float64)
	}

	// The non-level zero and the real level survive untouched.
	var sumGexVol float64
	if err := db.QueryRow(`SELECT sum_gex_vol FROM ticker_data WHERE timestamp = ?`, base).Scan(&sumGexVol); err != nil {
		t.Fatalf("read sum_gex_vol: %v", err)
	}
	if sumGexVol != 0 {
		t.Fatalf("sum_gex_vol = %v, want 0 (a real zero on a non-level column is kept)", sumGexVol)
	}
	var zeroGamma float64
	if err := db.QueryRow(`SELECT zero_gamma FROM ticker_data WHERE timestamp = ?`, base).Scan(&zeroGamma); err != nil {
		t.Fatalf("read zero_gamma: %v", err)
	}
	if zeroGamma != 345.5 {
		t.Fatalf("zero_gamma = %v, want 345.5", zeroGamma)
	}

	// D6/R18-7: the recovered spot of 0 at base+120 is the only field in that
	// sample. It is a placeholder, so the row has no value at all and must be
	// dropped rather than stored as a timestamp-only phantom bar.
	var phantom int
	if err := db.QueryRow(`SELECT count(*) FROM ticker_data WHERE timestamp = ?`, base+120).Scan(&phantom); err != nil {
		t.Fatalf("count row at base+120: %v", err)
	}
	if phantom != 0 {
		t.Fatalf("placeholder-only sample created %d phantom row(s)", phantom)
	}
	// The real recovered spot survives.
	var spotReal float64
	if err := db.QueryRow(`SELECT spot FROM ticker_data WHERE timestamp = ?`, base+60).Scan(&spotReal); err != nil {
		t.Fatalf("read spot at base+60: %v", err)
	}
	if spotReal != 7401 {
		t.Fatalf("recovered spot = %v, want 7401", spotReal)
	}
}
