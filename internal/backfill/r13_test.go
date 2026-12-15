package backfill

import (
	"context"
	"testing"

	"market-terminal/internal/config"
)

// R13-2: FillToday is a second entry point into the intraday route and must
// respect the setting instead of bypassing it.
func TestFillTodayHonorsIntradaySetting(t *testing.T) {
	manager, calls := majorsHarness(t, MajorsResult{}, nil)
	report := manager.FillToday(context.Background())
	if report.Total != 0 {
		t.Fatalf("FillToday processed %d tickers with intraday fill disabled", report.Total)
	}
	if len(*calls) != 0 {
		t.Fatalf("FillToday touched the store with intraday fill disabled: %v", *calls)
	}
}

// R13-4: a no-key sweep did no work, so it must not arm the multi-hour pass
// throttle; the next call has to try again.
func TestNoKeySweepDoesNotArmThrottle(t *testing.T) {
	manager, calls := majorsHarness(t, MajorsResult{}, ErrMajorsNoKey)
	manager.FillMajorsCatchUp(context.Background())
	first := len(*calls)
	if first == 0 {
		t.Fatal("first sweep made no calls")
	}
	manager.FillMajorsCatchUp(context.Background())
	if len(*calls) == first {
		t.Fatal("sweep was throttled after a no-key abort")
	}
}

// R13-8: a cached 401/403 belongs to the credentials that produced it. A key
// or tier change must clear the denial without restarting the process.
func TestDenialClearsWhenCredentialsChange(t *testing.T) {
	m := &Manager{}
	old := &config.Settings{APITKey: "old-key", APISubscriptionTiers: []string{"classic"}}
	m.intradayDenied = true
	m.intradayDeniedKey = denialKey(old)
	if !m.intradayDeniedNow(old) {
		t.Fatal("denial did not match the same credentials")
	}
	next := &config.Settings{APITKey: "new-key", APISubscriptionTiers: []string{"classic"}}
	if m.intradayDeniedNow(next) {
		t.Fatal("denial survived an API key change")
	}
	if m.intradayDenied {
		t.Fatal("stale denial flag was not cleared")
	}

	m.majorsDenied = true
	m.majorsDeniedKey = denialKey(old)
	if m.majorsDeniedNow(next) {
		t.Fatal("majors denial survived a Ninja key change")
	}
}
