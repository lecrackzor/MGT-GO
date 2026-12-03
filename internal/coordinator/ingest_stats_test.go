package coordinator

import (
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// ingestTestCoordinator builds a coordinator with no writer or scheduler; the
// counters and aggregateResults do not need them.
func ingestTestCoordinator(t *testing.T) *DataCollectionCoordinator {
	t.Helper()
	settings := &config.Settings{CollectAllEndpoints: true, APISubscriptionTiers: []string{"classic"}}
	qs := api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {}))
	return NewDataCollectionCoordinator(qs, nil, nil, []string{"SPX"}, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})
}

// MGT-003: the accepted and no-timestamp counters are driven by the ingest path.
func TestIngestStatsCountsAcceptedAndNoTimestamp(t *testing.T) {
	dcc := ingestTestCoordinator(t)

	// A sample with a vendor timestamp is accepted and written (the writer is
	// nil here, so the write path is not exercised, only the counting).
	dcc.ProcessCompletedTickerData("SPX", map[string]interface{}{
		"timestamp":  float64(time.Now().Unix()),
		"spot":       7400.0,
		"zero_gamma": 42.0,
	})
	// A sample with no timestamp is counted under RejectedNoTimestamp.
	dcc.ProcessCompletedTickerData("SPX", map[string]interface{}{
		"spot":       7400.0,
		"zero_gamma": 42.0,
	})

	s := dcc.IngestSnapshot()
	if s.Accepted["SPX"] != 1 {
		t.Fatalf("accepted = %d, want 1", s.Accepted["SPX"])
	}
	if s.RejectedNoTimestamp["SPX"] != 1 {
		t.Fatalf("no_timestamp = %d, want 1", s.RejectedNoTimestamp["SPX"])
	}
}

// OwnerMissing counts a chart field no endpoint supplied this poll.
func TestIngestStatsCountsOwnerMissing(t *testing.T) {
	dcc := ingestTestCoordinator(t)

	// One endpoint answered with spot but not zero_gamma or the major volumes.
	queries := []api.Query{{Ticker: "SPX", Endpoint: "classic_zero"}}
	results := map[api.Query]map[string]interface{}{
		queries[0]: {"timestamp": float64(1000), "spot": 7400.0},
	}
	_ = dcc.aggregateResults(queries, results, map[api.Query]error{})

	s := dcc.IngestSnapshot()
	if s.OwnerMissing["SPX:zero_gamma"] != 1 {
		t.Fatalf("owner_missing[SPX:zero_gamma] = %d, want 1", s.OwnerMissing["SPX:zero_gamma"])
	}
	if s.OwnerMissing["SPX:major_pos_vol"] != 1 {
		t.Fatalf("owner_missing[SPX:major_pos_vol] = %d, want 1", s.OwnerMissing["SPX:major_pos_vol"])
	}
	if _, ok := s.OwnerMissing["SPX:spot"]; ok {
		t.Fatalf("spot was supplied but counted missing")
	}
}

// MGT-004: placeholder level zeros dropped on the writer reach the ingest stats.
func TestIngestStatsFoldWriterPlaceholderZeros(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := database.NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	dcc := NewDataCollectionCoordinator(
		api.NewQuerySystem(settings, api.NewClient("k", func(string, string) {})),
		dw, nil, []string{"SPX"}, func() bool { return false }, func() []interface{} { return nil }, func(string, string) {})

	// A level field arriving as 0 is dropped and counted by the writer.
	if err := dw.WriteDataEntry("SPX", 1000, map[string]interface{}{"spot": 7400.0, "zero_gamma": 0.0}, false); err != nil {
		t.Fatal(err)
	}
	if got := dcc.IngestSnapshot().PlaceholderZero["SPX"]; got != 1 {
		t.Fatalf("placeholder_zero = %d, want 1", got)
	}
}

// The snapshot is a copy: mutating it must not change the coordinator.
func TestIngestSnapshotIsACopy(t *testing.T) {
	dcc := ingestTestCoordinator(t)
	dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.Accepted }, "SPX")

	s := dcc.IngestSnapshot()
	s.Accepted["SPX"] = 999
	if again := dcc.IngestSnapshot(); again.Accepted["SPX"] != 1 {
		t.Fatalf("snapshot aliased the coordinator: %d", again.Accepted["SPX"])
	}
}
