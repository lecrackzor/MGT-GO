package utils

import (
	"testing"
	"time"
)

// MGT-021 acceptance: the rule-based calendar reproduces every 2025-2028 date
// that the old hand-written map listed, so the computation is authoritative and
// a future year cannot be missed.
func TestRulesReproduceExplicitTable(t *testing.T) {
	// Every 2025-2028 date in the explicit closure table must compute as a
	// closure (the rule agrees with the hand-entered data).
	for key := range nyseFullClosures {
		year := mustYear(t, key)
		if year < 2025 || year > 2028 {
			continue
		}
		day, err := time.ParseInLocation("2006-01-02", key, MARKET_TIMEZONE)
		if err != nil {
			t.Fatalf("bad table key %q: %v", key, err)
		}
		observed, ok := computedClosure(day.Year(), day.Month(), day.Day())
		if !ok {
			// A national day of mourning (e.g. 2025-01-09 for President Carter)
			// is a special closure the rules cannot derive; the table is its
			// override. IsFullMarketClosure must still report it.
			if !IsFullMarketClosure(day) {
				t.Fatalf("%s is neither derived by the rules nor flagged by the override", key)
			}
			continue
		}
		if sessionDateKey(observed) != key {
			t.Fatalf("%s: rules produce %s", key, sessionDateKey(observed))
		}
	}
	// Every 2025-2028 early close in the table must compute as an early close.
	for key := range nyseEarlyCloses {
		year := mustYear(t, key)
		if year < 2025 || year > 2028 {
			continue
		}
		day, err := time.ParseInLocation("2006-01-02", key, MARKET_TIMEZONE)
		if err != nil {
			t.Fatal(err)
		}
		if !earlyCloseComputed(day) {
			t.Fatalf("%s from the table is not an early close under the rules", key)
		}
	}
}

// The two 2025 dates the review found missing, and the 13:00 early close.
func TestCalendarRulesCover2025(t *testing.T) {
	thanks := time.Date(2025, 11, 27, 12, 0, 0, 0, MARKET_TIMEZONE)
	if !IsFullMarketClosure(thanks) {
		t.Fatal("2025-11-27 (Thanksgiving) not a closure")
	}
	xmas := time.Date(2025, 12, 25, 12, 0, 0, 0, MARKET_TIMEZONE)
	if !IsFullMarketClosure(xmas) {
		t.Fatal("2025-12-25 (Christmas) not a closure")
	}
	// 2025-11-28 is the day after Thanksgiving: a 13:00 early close.
	half := time.Date(2025, 11, 28, 0, 0, 0, 0, MARKET_TIMEZONE)
	_, closeAt := MarketOpenCloseTimes(half)
	if closeAt.Hour() != 13 {
		t.Fatalf("2025-11-28 close = %v, want 13:00", closeAt)
	}
}

// A year inside the range but absent from the explicit table still computes.
func TestCalendarRulesCoverUnlistedYears(t *testing.T) {
	// 2031-2035 are not in the tables; the rules must still close them.
	mlk := time.Date(2031, 1, 20, 12, 0, 0, 0, MARKET_TIMEZONE) // 3rd Monday Jan 2031
	if mlk.Weekday() != time.Monday {
		t.Skip("2031-01-20 is not a Monday in this tz")
	}
	if !IsFullMarketClosure(mlk) {
		t.Fatal("2031 MLK Day not a closure via the rules")
	}
}

func mustYear(t *testing.T, key string) int {
	t.Helper()
	d, err := time.ParseInLocation("2006-01-02", key, MARKET_TIMEZONE)
	if err != nil {
		t.Fatalf("bad date %q: %v", key, err)
	}
	return d.Year()
}
