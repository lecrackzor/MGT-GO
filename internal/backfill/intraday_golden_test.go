package backfill

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// Golden digests of everything fillTickerIntraday writes for a synthetic
// session. The archive path has had a golden since the ladder build was moved
// below the coverage/cadence checks (eod_golden_test.go); this is the same pin
// for the intraday reorder, so a change to what that loop keeps — or to the
// order it visits samples in — is caught instead of only the archive side.
//
// The fixture is deliberately shaped to exercise both pre-filters and the
// cadence clock:
//   - classic_zero serves one sample per second; the cadence filter (5 s) keeps
//     one per cadence step.
//   - at base+10 classic serves a scalar-only sample (no ladder). It is not
//     filtered by the cadence check, so the loop pays for its payload and then
//     discards it. The golden pins that this discarded sample does not advance
//     lastFill: the ladder at base+11 is kept, where advancing the clock would
//     drop it.
//   - state_zero serves a sample that a seeded live ladder already covers, so
//     covered() drops it.
//
// Regenerate expected values only by re-running with the digest logged and
// confirming the change is intended. The fill digest is over the decompressed
// payload, so it is toolchain-stable regardless of gzip framing.
const (
	wantIntradayChartDigest = "c08c5ae545d2a15be23a893248ee3c1b973c7ba88b5a16bcfd203b76d102d17f"
	wantIntradayFillDigest  = "539cce297ca5d610f3bbd3d8f49e3a7f546366493b2b68e4c2703e094cc96b0b"
	wantIntradayChartRows   = 20
	wantIntradayFillRows    = 7
)

// sample builds one intraday snapshot in the shape the history route returns:
// scalar fields plus a strikes ladder.
func intradaySample(t *testing.T, ts float64, spot, strike float64) string {
	t.Helper()
	payload := map[string]interface{}{
		"timestamp":  ts,
		"spot":       spot,
		"zero_gamma": 5990.0,
		"strikes":    [][]interface{}{{strike, 11, 0, []int{1, 2, 3, 4, 5}}},
	}
	line, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

// intradayScalarOnly builds a snapshot with no ladder, so BackfillLadderPayload
// returns nil for it. It exists so the fixture can prove a discarded sample
// never advances the cadence clock.
func intradayScalarOnly(t *testing.T, ts float64, spot float64) string {
	t.Helper()
	payload := map[string]interface{}{
		"timestamp":  ts,
		"spot":       spot,
		"zero_gamma": 5990.0,
	}
	line, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

func TestIntradayFillGoldenOutput(t *testing.T) {
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 4, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	// Start a little into the session so open..start is a real gap too.
	base := float64(open.Unix()) + 60

	dir := filepath.Join(t.TempDir(), "Tickers")
	settings := &config.Settings{
		DataDirectory:                      dir,
		APISubscriptionTiers:               []string{"classic", "state"},
		CollectAllEndpoints:                true,
		IntradayFillMinGapSeconds:          45,
		IntradayFillMaxRequestsPerCategory: 0,
		ProfileSampleSeconds:               5,
		TickerConfigs:                      map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}

	// Seed a live ladder for state_zero at base+3 so covered() drops the
	// state sample at base+5 (within one 5 s cadence step of it).
	// classic_zero gets no live coverage, so the cadence filter alone decides
	// which of its 1-second samples are kept.
	seedLiveLadderTimestamp(t, settings, date, "SPX", "state_zero", base+3)

	// classic/gex_zero: one sample per second for 20 s. At base+10 a
	// scalar-only sample (no ladder) replaces the ladder sample. It passes the
	// cadence check against the last kept fill (base+5), so a reorder that
	// advanced the cadence clock for a sample whose payload is nil would drop
	// the next real ladder at base+11; the golden pins that it does not.
	// state/gex_zero: a sample every 5 s, the one at base+5 already covered by
	// the seeded live ladder at base+3.
	var classic, state string
	for i := 0; i < 20; i++ {
		ts := base + float64(i)
		if i == 10 {
			classic += intradayScalarOnly(t, ts, 6000+float64(i))
			continue
		}
		classic += intradaySample(t, ts, 6000+float64(i), 6000+float64(i))
	}
	for i := 0; i < 4; i++ {
		state += intradaySample(t, base+float64(i*5), 6100+float64(i), 6100+float64(i))
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hist/SPX/classic/gex_zero":
			fmt.Fprint(w, classic)
		case r.URL.Path == "/hist/SPX/state/gex_zero":
			fmt.Fprint(w, state)
		default:
			// Any other configured category answers empty.
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	report := &Report{}
	if err := manager.fillTickerIntraday(context.Background(), settings, "SPX", date, base+19, report); err != nil {
		t.Fatalf("fillTickerIntraday: %v", err)
	}
	if report.Scalars != wantIntradayChartRows || report.Ladders != wantIntradayFillRows {
		t.Fatalf("report scalars=%d ladders=%d, want %d and %d", report.Scalars, report.Ladders, wantIntradayChartRows, wantIntradayFillRows)
	}
	if err := writer.FlushTicker("SPX"); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	chartPath := database.DBPath(dir, "SPX", date, nil, "backfill")
	fillPath := database.ProfileDBPath(chartPath)

	chartDigest, chartRows := digestChartRows(t, chartPath)
	fillDigest, fillRows := digestFillRows(t, fillPath)
	t.Logf("intraday chart digest=%s rows=%d", chartDigest, chartRows)
	t.Logf("intraday fill  digest=%s rows=%d", fillDigest, fillRows)

	if chartRows != wantIntradayChartRows || chartDigest != wantIntradayChartDigest {
		t.Fatalf("chart output = %s (%d rows), want %s (%d rows)", chartDigest, chartRows, wantIntradayChartDigest, wantIntradayChartRows)
	}
	if fillRows != wantIntradayFillRows || fillDigest != wantIntradayFillDigest {
		t.Fatalf("fill output = %s (%d rows), want %s (%d rows)", fillDigest, fillRows, wantIntradayFillDigest, wantIntradayFillRows)
	}
}

// seedLiveLadderTimestamp plants one live delta-chain row for an endpoint, so
// covered() treats that second as already recovered.
func seedLiveLadderTimestamp(t *testing.T, settings *config.Settings, date time.Time, ticker, endpoint string, ts float64) {
	t.Helper()
	chartPath := database.DBPath(settings.DataDirectory, ticker, date, nil, "backfill")
	profilePath := database.ProfileDBPath(chartPath)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (timestamp REAL NOT NULL, endpoint TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile (timestamp, endpoint) VALUES (?, ?)`, ts, endpoint); err != nil {
		t.Fatal(err)
	}
}
