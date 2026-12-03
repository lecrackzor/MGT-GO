package main

import (
	"testing"

	"market-terminal/internal/config"
)

// MGT-017: the budget separates one archive download per enabled ticker from
// the live fan-out, which only covers live (non-archive-only) tickers.
func TestComputeBudgetSplitsArchiveAndLive(t *testing.T) {
	configs := map[string]config.TickerConfig{
		"ES_SPX": {CollectionEnabled: true},
		"NQ_NDX": {CollectionEnabled: true},
	}
	// 57 archive-only tickers.
	for i := 0; i < 57; i++ {
		configs[string(rune('A'+i%26))+string(rune('a'+i/26))] = config.TickerConfig{CollectionEnabled: true, ArchiveOnly: true}
	}
	settings := &config.Settings{
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		TickerConfigs:        configs,
		AssumedLimitPerMin:   600,
	}

	b := ComputeBudget(settings, sessionSeconds)
	if b.LiveTickers != 2 {
		t.Fatalf("live tickers = %d, want 2", b.LiveTickers)
	}
	if b.ArchiveTickers != 59 {
		t.Fatalf("archive tickers = %d, want 59", b.ArchiveTickers)
	}
	if b.ArchivePerSession != 59 {
		t.Fatalf("archive per session = %d, want 59", b.ArchivePerSession)
	}
	if b.Endpoints <= 0 {
		t.Fatalf("endpoints = %d, want a positive plan", b.Endpoints)
	}
	// Live per session is tickers x endpoints x polls.
	wantLive := int64(sessionSeconds/liveIntervalSeconds) * 2 * int64(b.Endpoints)
	if b.LivePerSession != wantLive {
		t.Fatalf("live per session = %d, want %d", b.LivePerSession, wantLive)
	}
	if b.PerDay != b.LivePerSession+b.ArchivePerSession {
		t.Fatalf("per day = %d, want live+archive", b.PerDay)
	}
}

// A nil settings value must not panic; it reports the default endpoint plan.
func TestComputeBudgetNilSettings(t *testing.T) {
	b := ComputeBudget(nil, sessionSeconds)
	if b.Endpoints <= 0 {
		t.Fatalf("endpoints = %d, want the default plan", b.Endpoints)
	}
	if b.PerDay != 0 {
		t.Fatalf("per day = %d, want 0 for nil settings", b.PerDay)
	}
}
