package coordinator

import (
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// gateTestCoordinator builds a coordinator whose sample-age limit the test
// controls, with no writer.
func gateTestCoordinator(t *testing.T, maxAgeSeconds int) *DataCollectionCoordinator {
	t.Helper()
	settings := &config.Settings{
		CollectAllEndpoints:  true,
		APISubscriptionTiers: []string{"classic"},
		MaxSampleAgeSeconds:  maxAgeSeconds,
	}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	return NewDataCollectionCoordinator(qs, nil, nil, []string{"SPX"}, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})
}

// atET returns the unix seconds of a wall-clock time on a fixed recent trading
// day, so the tests do not depend on when they run.
func atET(h, m, s int) float64 {
	loc := utils.GetMarketTimezone()
	// A Wednesday in the 2026 calendar, a regular session.
	return float64(time.Date(2026, 10, 14, h, m, s, 0, loc).Unix())
}

// MGT-006 acceptance: a 07:59 ET pre-open snapshot fetched at the 09:30 open is
// out of session and rejected; a 09:30:05 sample fetched a second later is
// accepted. Both are "fresh" in wall-clock terms, so this isolates the session
// test from the age test.
func TestSessionGateRejectsPreOpenSnapshot(t *testing.T) {
	dcc := gateTestCoordinator(t, 1<<30) // age disabled: isolate the session check

	// The pre-open snapshot: vendor time 07:59, fetched at 09:30:01.
	if got := dcc.rejectSample("SPX", atET(7, 59, 0), atET(9, 30, 1)); got != "out_of_session" {
		t.Fatalf("pre-open sample = %q, want out_of_session", got)
	}
	// A fresh in-session sample a second after it was stamped.
	if got := dcc.rejectSample("SPX", atET(9, 30, 5), atET(9, 30, 6)); got != "" {
		t.Fatalf("in-session sample = %q, want accepted", got)
	}
}

// MGT-006 acceptance: a sample older than MaxSampleAgeSeconds is stale even if
// it is in session.
func TestAgeGateRejectsStaleSample(t *testing.T) {
	dcc := gateTestCoordinator(t, 120)
	// 09:30:00 stamped, fetched at 09:33:00: 180 s old.
	if got := dcc.rejectSample("SPX", atET(9, 30, 0), atET(9, 33, 0)); got != "stale" {
		t.Fatalf("3-min-old sample = %q, want stale", got)
	}
	// Exactly at the limit is still accepted.
	if got := dcc.rejectSample("SPX", atET(9, 30, 0), atET(9, 32, 0)); got != "" {
		t.Fatalf("2-min-old sample = %q, want accepted", got)
	}
	// A timestamp ahead of fetch beyond the same limit is rejected too.
	if got := dcc.rejectSample("SPX", atET(9, 33, 0), atET(9, 30, 0)); got != "stale" {
		t.Fatalf("3-min-future sample = %q, want stale", got)
	}
	if got := dcc.rejectSample("SPX", atET(9, 32, 0), atET(9, 30, 0)); got != "" {
		t.Fatalf("2-min-future sample = %q, want accepted", got)
	}
}

// MGT-007: a sample with no vendor timestamp is dropped and counted, never
// stamped with time.Now().
func TestNoTimestampSampleIsDropped(t *testing.T) {
	dcc := gateTestCoordinator(t, 120)
	dcc.ProcessCompletedTickerData("SPX", map[string]interface{}{
		"spot":       7400.0,
		"zero_gamma": 42.0,
	})
	s := dcc.IngestSnapshot()
	if s.RejectedNoTimestamp["SPX"] != 1 {
		t.Fatalf("no_timestamp = %d, want 1", s.RejectedNoTimestamp["SPX"])
	}
	if s.Accepted["SPX"] != 0 {
		t.Fatalf("accepted = %d, want 0 (the sample must not be written)", s.Accepted["SPX"])
	}
}
