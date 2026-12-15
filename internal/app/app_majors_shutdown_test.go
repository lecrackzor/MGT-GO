package app

import (
	"testing"
	"time"
)

// R19-1: a chart request arriving during shutdown must not start a warmer that
// can outlive Wait or race its Add/Wait handoff.
func TestWarmHistoricalMajorsSkipsAfterShutdown(t *testing.T) {
	a := &App{}
	a.bgStop = true
	a.warmHistoricalMajors("key", "SPY", time.Now())

	a.majorsMu.Lock()
	entry := a.majorsCache["key"]
	a.majorsMu.Unlock()
	if entry == nil {
		t.Fatal("warmer did not create its cache entry")
	}
	if entry.warming {
		t.Fatal("warmer stayed marked after shutdown refused it")
	}
}
