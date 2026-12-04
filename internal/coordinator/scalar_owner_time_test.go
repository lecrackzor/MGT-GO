package coordinator

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// D2 display: the merge must carry each scalar's OWN endpoint time through the
// writer and back out of the loader, so the main window can show a field's age
// from the endpoint that wrote it rather than from the newest sample.
//
// classic_zero supplies spot at now-90 s; gamma_zero is stamped now. spot is
// stored, and spot_asof at read time must be classic's time, not gamma's.
func TestScalarOwnerTimeReachesTheMainWindow(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		CollectAllEndpoints:  true,
		APISubscriptionTiers: []string{"classic"},
		MaxSampleAgeSeconds:  120,
	}
	dw := database.NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	dcc := NewDataCollectionCoordinator(qs, dw, nil, []string{"SPX"},
		func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})

	et := utils.GetMarketTimezone()
	// A fixed in-session instant so the whole-sample gate accepts the row.
	now := time.Date(2026, 11, 17, 11, 0, 0, 0, et)
	classicTS := now.Unix() - 90
	gammaTS := now.Unix()

	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	gamma := api.Query{Ticker: "SPX", Endpoint: "gamma_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {"timestamp": float64(classicTS), "spot": 7400.0},
		gamma:   {"timestamp": float64(gammaTS), "major_long_gamma": 7410.0},
	}

	got := dcc.aggregateResultsAt([]api.Query{classic, gamma}, results, nil, now)["SPX"]

	// The merge carried spot's owner time, and it is classic's, not the row's.
	m, _ := got["_scalar_ts"].(map[string]float64)
	if m["spot"] != float64(classicTS) {
		t.Fatalf("_scalar_ts[spot] = %v, want %d", m["spot"], classicTS)
	}
	// The private key must not survive as a scalar: only "<field>_ts" is stored.
	// SplitBackfillSample is the exported face of the same split the writer uses.
	scalars, _ := database.SplitBackfillSample(got)
	for field := range scalars {
		if field == "_scalar_ts" || field == "_endpoint_ts" {
			t.Fatalf("private key %q was split into a scalar column", field)
		}
	}
	if scalars["spot_ts"] != float64(classicTS) {
		t.Fatalf("spot_ts = %v, want %d", scalars["spot_ts"], classicTS)
	}
	if got["timestamp"] != float64(gammaTS) {
		t.Fatalf("row timestamp = %v, want the newest %d", got["timestamp"], gammaTS)
	}

	// Write it through the real split path (WriteDataEntry expands _scalar_ts
	// into "<field>_ts"), then flush synchronously and read it back.
	// Enqueue would hand the row to the ticker's goroutine, and a FlushTicker
	// racing that goroutine could flush an empty queue.
	if err := dw.WriteDataEntry("SPX", got["timestamp"].(float64), got, true); err != nil {
		t.Fatal(err)
	}
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := database.NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	data, err := dl.LoadTickerData("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	asof, _ := data["spot_asof"].([]interface{})
	if len(asof) != 1 {
		t.Fatalf("spot_asof missing: %#v", data["spot_asof"])
	}
	if gotTS := asof[0].(float64); gotTS != float64(classicTS) {
		t.Fatalf("spot_asof = %v, want the owner's time %d (row time %d)", gotTS, classicTS, gammaTS)
	}
}
