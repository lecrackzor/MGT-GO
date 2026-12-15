package api

import (
	"testing"

	"market-terminal/internal/config"
)

// PlannedEndpoints feeds reverse planning directly, bypassing
// validateQueries. A checked profile layer outside the account tier must not
// be planned there.
func TestPlannedEndpointsFiltersProfileLayersByTier(t *testing.T) {
	profileSettings := map[string]interface{}{
		"enabled": true,
		"layers": map[string]interface{}{
			"classic": true,
			"gamma":   true,
		},
	}
	classic := &config.Settings{
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  false,
		ProfileSettings:      profileSettings,
	}
	got := map[string]bool{}
	for _, name := range PlannedEndpoints(classic) {
		got[name] = true
	}
	if !got["classic_zero"] || !got["classic_full"] || !got["classic_one"] {
		t.Fatalf("classic endpoints missing from planned list: %v", got)
	}
	if got["gamma_zero"] || got["gamma_one"] {
		t.Fatalf("classic account planned disallowed gamma layers: %v", got)
	}
	state := &config.Settings{
		APISubscriptionTiers: []string{"classic", "state"},
		CollectAllEndpoints:  false,
		ProfileSettings:      profileSettings,
	}
	got = map[string]bool{}
	for _, name := range PlannedEndpoints(state) {
		got[name] = true
	}
	if !got["gamma_zero"] || !got["gamma_one"] {
		t.Fatalf("state account dropped allowed gamma layers: %v", got)
	}
}
