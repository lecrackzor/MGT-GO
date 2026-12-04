package coordinator

import (
	"testing"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

// fixtureTS is a fixed vendor timestamp for fixtures that only exercise merge
// and ownership behaviour. Every real payload carries a timestamp, and D3 drops
// an endpoint that has none, so a fixture without one no longer models a real
// payload. The value itself is never asserted on.
const fixtureTS = 1.7e9

// ownerCoordinator builds a coordinator for one tier combination.
func ownerCoordinator(tiers []string) *DataCollectionCoordinator {
	settings := &config.Settings{CollectAllEndpoints: true, APISubscriptionTiers: tiers}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	return NewDataCollectionCoordinator(qs, nil, nil, []string{"SPX"}, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})
}

// MGT-008 acceptance: when the owning endpoint fails, a lower-ranked fallback
// must NOT write the column. classic_zero fails and state_zero returns
// zero_gamma; the stored value must be absent (NULL), not state_zero's.
func TestOwnerFailureDoesNotLetFallbackWrite(t *testing.T) {
	dcc := ownerCoordinator([]string{"classic", "state"})
	// classic_zero produced nothing this poll; state_zero answered with a value
	// its own comment warns is often 0 or the 1 DTE level.
	state := api.Query{Ticker: "SPX", Endpoint: "state_zero"}
	results := map[api.Query]map[string]interface{}{
		// Every real payload carries a timestamp; D3 drops an endpoint that has
		// none, so the fixture supplies one. The test is about ownership.
		state: {"timestamp": fixtureTS, "zero_gamma": 12.0, "spot": 7400.0},
	}

	got := dcc.aggregateResults([]api.Query{state}, results, nil)["SPX"]
	if _, ok := got["zero_gamma"]; ok {
		t.Fatalf("state_zero wrote zero_gamma behind a failed classic owner: %#v", got["zero_gamma"])
	}
	// The same poll must record the owner as missing.
	if dcc.IngestSnapshot().OwnerMissing["SPX:zero_gamma"] == 0 {
		t.Fatal("owner failure not counted as OwnerMissing")
	}
}

// When the owner answers, its value is kept.
func TestOwnerWritesOwnColumn(t *testing.T) {
	dcc := ownerCoordinator([]string{"classic", "state"})
	classic := api.Query{Ticker: "SPX", Endpoint: "classic_zero"}
	results := map[api.Query]map[string]interface{}{
		classic: {"timestamp": fixtureTS, "zero_gamma": 12.0},
	}
	got := dcc.aggregateResults([]api.Query{classic}, results, nil)["SPX"]
	if got["zero_gamma"] != 12.0 {
		t.Fatalf("owner value dropped: %#v", got["zero_gamma"])
	}
}

// A State-only account has state_zero as the owner, so it must write.
func TestStateOnlyOwnerWrites(t *testing.T) {
	dcc := ownerCoordinator([]string{"state"})
	state := api.Query{Ticker: "SPX", Endpoint: "state_zero"}
	results := map[api.Query]map[string]interface{}{
		state: {"timestamp": fixtureTS, "zero_gamma": 12.0},
	}
	got := dcc.aggregateResults([]api.Query{state}, results, nil)["SPX"]
	if got["zero_gamma"] != 12.0 {
		t.Fatalf("state-only owner value dropped: %#v", got["zero_gamma"])
	}
}

// An Orderflow-only account gets spot from orderflow and no zero_gamma (it has
// no owner for that column at all).
func TestOrderflowOnlyOwnerHasNoZeroGamma(t *testing.T) {
	dcc := ownerCoordinator([]string{"orderflow"})
	flow := api.Query{Ticker: "SPX", Endpoint: "orderflow"}
	results := map[api.Query]map[string]interface{}{
		flow: {"timestamp": fixtureTS, "spot": 7711.0, "zero_gamma": 3.0},
	}
	got := dcc.aggregateResults([]api.Query{flow}, results, nil)["SPX"]
	if got["spot"] != 7711.0 {
		t.Fatalf("orderflow spot dropped: %#v", got["spot"])
	}
	if _, ok := got["zero_gamma"]; ok {
		t.Fatalf("orderflow wrote zero_gamma with no owner: %#v", got["zero_gamma"])
	}
}

// A table of the documented tier behaviour, so the policy is pinned.
func TestOwnerEndpointTable(t *testing.T) {
	cases := []struct {
		field string
		tiers []string
		want  string
	}{
		{"zero_gamma", []string{"classic", "state"}, "classic_zero"},
		{"zero_gamma", []string{"state"}, "state_zero"},
		{"sum_gex_vol", []string{"classic", "state"}, "classic_zero"},
		{"major_long_gamma", []string{"classic", "state"}, "gamma_zero"},
		{"major_long_gamma", []string{"state"}, "gamma_zero"},
		{"spot", []string{"orderflow"}, "orderflow"},
	}
	for _, tc := range cases {
		got, ok := api.OwnerEndpoint(tc.field, tc.tiers)
		if !ok || got != tc.want {
			t.Fatalf("OwnerEndpoint(%q, %v) = %q,%v want %q", tc.field, tc.tiers, got, ok, tc.want)
		}
	}
	// An Orderflow-only account owns no zero_gamma.
	if _, ok := api.OwnerEndpoint("zero_gamma", []string{"orderflow"}); ok {
		t.Fatal("orderflow claimed zero_gamma ownership")
	}
}
