package coordinator

import (
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

// staleTestCoordinator builds a coordinator whose tier set makes classic_zero
// the owner of zero_gamma (classic tier) and whose sample-age limit is 120 s,
// the production default.
func staleTestCoordinator() *DataCollectionCoordinator {
	settings := &config.Settings{
		CollectAllEndpoints:  true,
		APISubscriptionTiers: []string{"classic"},
		MaxSampleAgeSeconds:  120,
	}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	return NewDataCollectionCoordinator(qs, nil, nil, []string{"SPX"},
		func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})
}

// D2 acceptance: one fresh endpoint must not make a stale endpoint look current.
//
// classic_zero is stamped now-600 s and gamma_zero now. The merge runs with the
// batch's fetch time (now), so classic's zero_gamma is 10 minutes old and must
// be dropped; the row time may stay the newest endpoint's, but zero_gamma must
// not be stored at it.
func TestStaleEndpointDoesNotWriteAtFreshRowTime(t *testing.T) {
	dcc := staleTestCoordinator()
	now := time.Now()

	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	gamma := api.Query{Ticker: "SPX", Endpoint: "gamma_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {
			"timestamp":  float64(now.Unix() - 600),
			"spot":       7400.0,
			"zero_gamma": 7350.0,
		},
		gamma: {
			"timestamp": float64(now.Unix()),
			"strikes":   []interface{}{[]interface{}{1.0, 2.0}},
		},
	}

	got := dcc.aggregateResultsAt(
		[]api.Query{classic, gamma}, results, nil, now,
	)["SPX"]

	if _, ok := got["zero_gamma"]; ok {
		t.Fatalf("zero_gamma stored at the fresh row time from a 600s-stale endpoint: %#v", got["zero_gamma"])
	}
	if _, ok := got["spot"]; ok {
		t.Fatalf("spot from the stale endpoint was stored: %#v", got["spot"])
	}
	profs, _ := got["profiles"].(map[string]interface{})
	if _, ok := profs["classic_zero"]; ok {
		t.Fatal("a stale endpoint's ladder was stored")
	}
	if got["timestamp"] != float64(now.Unix()) {
		t.Fatalf("row timestamp = %#v, want the newest endpoint's %d", got["timestamp"], now.Unix())
	}
	if n := dcc.IngestSnapshot().RejectedStale["SPX:classic_zero"]; n != 1 {
		t.Fatalf("RejectedStale[SPX:classic_zero] = %d, want 1", n)
	}
}

// The same poll with classic only 5 s old keeps its zero_gamma: the gate must
// not reject a merely slightly-behind endpoint.
func TestFreshEndpointWithinAgeWrites(t *testing.T) {
	dcc := staleTestCoordinator()
	now := time.Now()

	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	gamma := api.Query{Ticker: "SPX", Endpoint: "gamma_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {
			"timestamp":  float64(now.Unix() - 5),
			"spot":       7400.0,
			"zero_gamma": 7350.0,
		},
		gamma: {
			"timestamp": float64(now.Unix()),
			"strikes":   []interface{}{[]interface{}{1.0, 2.0}},
		},
	}

	got := dcc.aggregateResultsAt(
		[]api.Query{classic, gamma}, results, nil, now,
	)["SPX"]

	if got["zero_gamma"] != 7350.0 {
		t.Fatalf("zero_gamma = %#v, want 7350 (5s old is within the 120s limit)", got["zero_gamma"])
	}
	if got["spot"] != 7400.0 {
		t.Fatalf("spot = %#v, want 7400", got["spot"])
	}
	if n := dcc.IngestSnapshot().RejectedStale["SPX:classic_zero"]; n != 0 {
		t.Fatalf("RejectedStale[SPX:classic_zero] = %d, want 0", n)
	}
}

// A future-dated endpoint snapshot is as invalid as an old one and must not be
// written at its future timestamp.
func TestFutureDatedEndpointIsRejected(t *testing.T) {
	dcc := staleTestCoordinator()
	now := time.Now()
	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {
			"timestamp":  float64(now.Unix() + 600),
			"spot":       7400.0,
			"zero_gamma": 7350.0,
		},
	}
	got := dcc.aggregateResultsAt([]api.Query{classic}, results, nil, now)["SPX"]
	if _, ok := got["spot"]; ok {
		t.Fatalf("future-dated endpoint spot stored: %#v", got["spot"])
	}
	if _, ok := got["zero_gamma"]; ok {
		t.Fatalf("future-dated endpoint zero_gamma stored: %#v", got["zero_gamma"])
	}
	if n := dcc.IngestSnapshot().RejectedStale["SPX:classic_zero"]; n != 1 {
		t.Fatalf("RejectedStale[SPX:classic_zero] = %d, want 1", n)
	}
}

// A stale endpoint alone leaves the ticker with no timestamp, so the sample is
// rejected downstream rather than written at a time the data does not have.
func TestOnlyStaleEndpointLeavesNoRowTime(t *testing.T) {
	dcc := staleTestCoordinator()
	now := time.Now()

	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {
			"timestamp":  float64(now.Unix() - 600),
			"zero_gamma": 7350.0,
		},
	}

	got := dcc.aggregateResultsAt([]api.Query{classic}, results, nil, now)["SPX"]
	if _, ok := got["timestamp"]; ok {
		t.Fatalf("a gated-out endpoint still set the row time: %#v", got["timestamp"])
	}
	if _, ok := got["zero_gamma"]; ok {
		t.Fatalf("zero_gamma stored: %#v", got["zero_gamma"])
	}
}
