package api

import (
	"testing"

	"market-terminal/internal/config"
)

// A State-only chart-data account with every plot hidden plans nothing; it
// must not fall back to classic_zero, which would 403 and deny intraday
// recovery account-wide.
func TestPlannedEndpointsEmptyWhenAllPlotsHidden(t *testing.T) {
	hidden := []string{
		"spot", "zero_gamma", "major_pos_vol", "major_neg_vol", "major_pos_oi", "major_neg_oi",
		"major_long_gamma", "major_short_gamma", "major_positive", "major_negative",
	}
	settings := &config.Settings{
		APISubscriptionTiers: []string{"state"},
		CollectAllEndpoints:  false,
		HiddenPlots:          hidden,
	}
	if got := PlannedEndpoints(settings); len(got) != 0 {
		t.Fatalf("planned endpoints = %v, want empty for a state-only account with all plots hidden", got)
	}
}
