package app

import (
	"strings"
	"testing"

	"market-terminal/internal/utils"
)

func TestResolveProfileWindowDate(t *testing.T) {
	today := utils.GetMarketDate().Format("2006-01-02")
	if got := resolveProfileWindowDate(""); got != today {
		t.Fatalf("empty date resolved to %q, want current market date %q", got, today)
	}
	if got := resolveProfileWindowDate(" 2026-12-10 "); got != "2026-12-10" {
		t.Fatalf("explicit date resolved to %q", got)
	}
}

// The standalone profile window has the same live/today URL rule as charts:
// empty date omits &date= so profile.js follows rollover, while the key keeps
// the resolved date and explicit historical dates stay pinned.
func TestProfileWindowPageDateHandling(t *testing.T) {
	today := utils.GetMarketDate().Format("2006-01-02")
	page, resolved, live := profileWindowPage("SPX", "")
	if !live || resolved != today {
		t.Fatalf("empty date = live %v resolved %q, want live %q", live, resolved, today)
	}
	if strings.Contains(page, "date=") {
		t.Fatalf("live profile URL pinned a date: %s", page)
	}
	page, resolved, live = profileWindowPage("SPX", " 2026-12-10 ")
	if live || resolved != "2026-12-10" || !strings.Contains(page, "date=2026-12-10") {
		t.Fatalf("historical profile URL/key = %q / %q / live=%v", page, resolved, live)
	}
}

// A chart opened as "today" omits the date parameter so chart-main.js follows
// the 08:30 ET rollover; the window key still stores the resolved date.
func TestChartWindowPageDateHandling(t *testing.T) {
	today := utils.GetMarketDate().Format("2006-01-02")
	page, resolved, live := chartWindowPage("SPX", "", false)
	if !live || resolved != today {
		t.Fatalf("empty date = live %v key %q, want live %q", live, resolved, today)
	}
	if strings.Contains(page, "date=") {
		t.Fatalf("today chart URL pinned a date: %s", page)
	}
	if !strings.Contains(page, "ticker=SPX") {
		t.Fatalf("chart URL missing ticker: %s", page)
	}

	page, resolved, live = chartWindowPage("SPX", " 2026-12-10 ", true)
	if live || resolved != "2026-12-10" {
		t.Fatalf("explicit date key = %q live=%v", resolved, live)
	}
	if !strings.Contains(page, "date=2026-12-10") || !strings.Contains(page, "dock=1") {
		t.Fatalf("historical docked chart URL = %s", page)
	}
}
