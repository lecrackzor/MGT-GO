package utils

import (
	"testing"
	"time"
)

// R16-5: when Jan 1 falls on a Sunday the observed closure is Monday Jan 2.
func TestObservedNewYearMonday(t *testing.T) {
	day := time.Date(2034, 1, 2, 12, 0, 0, 0, MARKET_TIMEZONE)
	if day.Weekday() != time.Monday {
		t.Fatalf("fixture day is %v, want Monday", day.Weekday())
	}
	if !IsFullMarketClosure(day) {
		t.Fatal("observed New Year's Monday was treated as a trading day")
	}
	// A Saturday Jan 1 has no Friday observance.
	if IsFullMarketClosure(time.Date(2032, 12, 31, 12, 0, 0, 0, MARKET_TIMEZONE)) {
		t.Fatal("Dec 31 before a Saturday New Year's Day was treated as a closure")
	}
}

// R16-11: during the session the "next open" must be tomorrow's, not today's
// already-past open. Exactly at the open, today's is still correct.
func TestNextSessionOpenSkipsPastOpen(t *testing.T) {
	open := time.Date(2026, 12, 15, 9, 30, 0, 0, MARKET_TIMEZONE)
	if got := NextSessionOpen(open); !got.Equal(open) {
		t.Fatalf("NextSessionOpen(at open) = %v, want %v", got, open)
	}
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, MARKET_TIMEZONE)
	got := NextSessionOpen(now)
	if !got.After(now) {
		t.Fatalf("NextSessionOpen(11:00) = %v, want a future open", got)
	}
	if got.Format("2006-01-02") != "2026-12-16" {
		t.Fatalf("NextSessionOpen(11:00) = %v, want the next session", got)
	}
}
