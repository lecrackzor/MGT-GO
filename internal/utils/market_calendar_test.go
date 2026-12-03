package utils

import (
	"testing"
	"time"
)

// MGT-023: the closure table covers 2020-2030, so a holiday in any of those
// years is a session skip and rolls the session date back to the prior trading
// day. The review found 2025 closures missing, which created phantom folders.
func TestFullClosuresAcrossYears(t *testing.T) {
	loc := GetMarketTimezone()
	cases := []struct {
		date     string
		prevDate string
	}{
		{"2020-12-25", "2020-12-24"}, // Christmas
		{"2021-01-01", "2020-12-31"}, // New Year's Day
		{"2022-06-20", "2022-06-17"}, // Juneteenth observed (first NYSE closure)
		{"2023-01-02", "2022-12-30"}, // New Year's observed
		{"2024-07-04", "2024-07-03"}, // Independence Day
		{"2025-12-25", "2025-12-24"}, // Christmas 2025 (missing before this change)
		{"2025-11-27", "2025-11-26"}, // Thanksgiving 2025
		{"2029-11-22", "2029-11-21"}, // Thanksgiving 2029
		{"2030-12-25", "2030-12-24"}, // Christmas 2030
	}
	for _, tc := range cases {
		day, err := time.ParseInLocation("2006-01-02", tc.date, loc)
		if err != nil {
			t.Fatal(err)
		}
		if !IsFullMarketClosure(day) {
			t.Fatalf("%s should be a full closure", tc.date)
		}
		if !SessionSkipsOpen(day) {
			t.Fatalf("SessionSkipsOpen(%s) = false, want true", tc.date)
		}
		got := GetMarketDateForDate(time.Date(day.Year(), day.Month(), day.Day(), 11, 0, 0, 0, loc))
		if got.Format("2006-01-02") != tc.prevDate {
			t.Fatalf("%s session date = %s, want %s", tc.date, got.Format("2006-01-02"), tc.prevDate)
		}
	}
}

// A 2025 holiday now resolves its session date back to the prior trading day.
func TestSessionDateOn2025Closure(t *testing.T) {
	loc := GetMarketTimezone()
	day := time.Date(2025, 12, 25, 12, 0, 0, 0, loc)
	got := GetMarketDateForDate(day)
	if got.Format("2006-01-02") != "2025-12-24" {
		t.Fatalf("session date for 2025-12-25 = %s, want 2025-12-24", got.Format("2006-01-02"))
	}
}

// Early closes across the extended years still end at 13:00 ET.
func TestEarlyClosesAcrossYears(t *testing.T) {
	loc := GetMarketTimezone()
	for _, date := range []string{"2021-11-26", "2024-11-29", "2025-07-03", "2029-12-24", "2030-11-29"} {
		day, err := time.ParseInLocation("2006-01-02", date, loc)
		if err != nil {
			t.Fatal(err)
		}
		_, closeAt := MarketOpenCloseTimes(day)
		if closeAt.Hour() != 13 || closeAt.Minute() != 0 {
			t.Fatalf("%s early close = %v, want 13:00", date, closeAt)
		}
	}
}
