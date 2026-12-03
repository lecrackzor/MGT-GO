package coordinator

import (
	"testing"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

func TestIsChartCriticalEndpoint(t *testing.T) {
	for _, ep := range []string{"classic_zero", "state_zero", "gamma_zero", "orderflow"} {
		if !IsChartCriticalEndpoint(ep) {
			t.Fatalf("%s should be chart-critical", ep)
		}
	}
	for _, ep := range []string{"classic_full", "classic_one", "state_full", "gamma_one", "vanna_zero", "charm_one"} {
		if IsChartCriticalEndpoint(ep) {
			t.Fatalf("%s should be ladder-only", ep)
		}
	}
}

// MGT-018: the first tick keeps every query; a second tick within the ladder
// cadence keeps only the chart-critical ones.
func TestGateLadderEndpointsDefersLadderWithinCadence(t *testing.T) {
	settings := &config.Settings{
		CollectAllEndpoints:  true,
		APISubscriptionTiers: []string{"classic"},
		ProfileSampleSeconds: 5,
	}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	dcc := NewDataCollectionCoordinator(qs, nil, nil, nil, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})

	queries := []api.Query{
		{Ticker: "SPX", Endpoint: "classic_zero"}, // chart-critical, always kept
		{Ticker: "SPX", Endpoint: "classic_full"}, // ladder-only
		{Ticker: "SPX", Endpoint: "classic_one"},  // ladder-only
	}

	first := dcc.gateLadderEndpoints(queries)
	if len(first) != 3 {
		t.Fatalf("first tick kept %d, want all 3 (ladder due)", len(first))
	}

	second := dcc.gateLadderEndpoints(queries)
	if len(second) != 1 || second[0].Endpoint != "classic_zero" {
		t.Fatalf("second tick kept %v, want only classic_zero within the cadence", second)
	}
}

// With ladders at the poll cadence (<=1s) nothing is deferred.
func TestGateLadderEndpointsKeepsAllAtOneSecond(t *testing.T) {
	settings := &config.Settings{
		CollectAllEndpoints:  true,
		APISubscriptionTiers: []string{"classic"},
		ProfileSampleSeconds: 1,
	}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	dcc := NewDataCollectionCoordinator(qs, nil, nil, nil, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})
	queries := []api.Query{
		{Ticker: "SPX", Endpoint: "classic_zero"},
		{Ticker: "SPX", Endpoint: "classic_full"},
	}
	if got := dcc.gateLadderEndpoints(queries); len(got) != 2 {
		t.Fatalf("kept %d, want 2 with a 1s ladder cadence", len(got))
	}
}

// Two tickers are gated independently.
func TestGateLadderEndpointsPerTicker(t *testing.T) {
	settings := &config.Settings{
		CollectAllEndpoints:  true,
		APISubscriptionTiers: []string{"classic"},
		ProfileSampleSeconds: 5,
	}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	dcc := NewDataCollectionCoordinator(qs, nil, nil, nil, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})

	first := dcc.gateLadderEndpoints([]api.Query{
		{Ticker: "SPX", Endpoint: "classic_full"},
	})
	if len(first) != 1 {
		t.Fatalf("SPX first tick kept %d, want 1", len(first))
	}
	// QQQ has its own clock and has not fetched ladders yet.
	firstQQQ := dcc.gateLadderEndpoints([]api.Query{
		{Ticker: "QQQ", Endpoint: "classic_full"},
	})
	if len(firstQQQ) != 1 {
		t.Fatalf("QQQ first tick kept %d, want 1", len(firstQQQ))
	}
}
