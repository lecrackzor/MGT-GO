package coordinator

import (
	"encoding/json"
	"testing"
	"time"

	"market-terminal/internal/api"
)

// D3 acceptance: an endpoint with no timestamp of its own must not borrow a
// sibling's time. classic_zero carries zero_gamma and a ladder but no
// timestamp; gamma_zero is stamped. classic's zero_gamma and its
// profiles.classic_zero ladder must both be absent, and the rejection must be
// counted against the endpoint that lacked the time.
func TestUntimestampedEndpointContributesNothing(t *testing.T) {
	dcc := staleTestCoordinator()
	now := time.Now()

	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	gamma := api.Query{Ticker: "SPX", Endpoint: "gamma_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {
			// No "timestamp" key at all.
			"spot":       7400.0,
			"zero_gamma": 7350.0,
			"strikes":    json.RawMessage(`[[1,2]]`),
		},
		gamma: {
			"timestamp": float64(now.Unix()),
			"strikes":   json.RawMessage(`[[3,4]]`),
		},
	}

	got := dcc.aggregateResultsAt(
		[]api.Query{classic, gamma}, results, nil, now,
	)["SPX"]

	if _, ok := got["zero_gamma"]; ok {
		t.Fatalf("zero_gamma stored from an untimestamped endpoint: %#v", got["zero_gamma"])
	}
	if _, ok := got["spot"]; ok {
		t.Fatalf("spot stored from an untimestamped endpoint: %#v", got["spot"])
	}
	profs, _ := got["profiles"].(map[string]interface{})
	if _, ok := profs["classic_zero"]; ok {
		t.Fatal("an untimestamped endpoint's ladder was stored")
	}
	// The stamped endpoint still contributes normally.
	if _, ok := profs["gamma_zero"]; !ok {
		t.Fatalf("the timestamped endpoint's ladder was dropped too: %#v", profs)
	}
	if got["timestamp"] != float64(now.Unix()) {
		t.Fatalf("row timestamp = %#v, want gamma's %d", got["timestamp"], now.Unix())
	}
	if n := dcc.IngestSnapshot().RejectedNoTimestamp["SPX:classic_zero"]; n != 1 {
		t.Fatalf("RejectedNoTimestamp[SPX:classic_zero] = %d, want 1", n)
	}
}

// A stamped endpoint is unaffected by the no-timestamp gate.
func TestTimestampedEndpointStillContributes(t *testing.T) {
	dcc := staleTestCoordinator()
	now := time.Now()

	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {
			"timestamp":  float64(now.Unix()),
			"zero_gamma": 7350.0,
		},
	}
	got := dcc.aggregateResultsAt([]api.Query{classic}, results, nil, now)["SPX"]
	if got["zero_gamma"] != 7350.0 {
		t.Fatalf("zero_gamma = %#v, want 7350", got["zero_gamma"])
	}
	if n := dcc.IngestSnapshot().RejectedNoTimestamp["SPX:classic_zero"]; n != 0 {
		t.Fatalf("RejectedNoTimestamp[SPX:classic_zero] = %d, want 0", n)
	}
}
