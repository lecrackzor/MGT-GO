package utils

import (
	"log"
	"sync"
	"time"
)

// MARKET_TIMEZONE represents US Eastern Time (where market operates)
// Go uses "America/New_York" for Eastern Time
var MARKET_TIMEZONE *time.Location

func init() {
	var err error
	MARKET_TIMEZONE, err = time.LoadLocation("America/New_York")
	if err != nil {
		// Log warning - this should not happen if time/tzdata is imported in main.go
		log.Printf("WARNING: Failed to load America/New_York timezone: %v - falling back to UTC (market hours will be incorrect!)", err)
		MARKET_TIMEZONE = time.UTC
	} else {
		log.Printf("[TIMEZONE] Successfully loaded America/New_York timezone")
	}
}

// GetMarketTimezone returns the market timezone (Eastern Time)
// This allows other packages to access MARKET_TIMEZONE
func GetMarketTimezone() *time.Location {
	return MARKET_TIMEZONE
}

// NowMarketTime returns current time in market timezone (Eastern Time)
func NowMarketTime() time.Time {
	return time.Now().In(MARKET_TIMEZONE)
}

// MarketOpenCloseTimes returns market open and close times for a given date in Eastern Time.
// A regular session is 9:30 AM–4:00 PM ET. An NYSE early close ends at 1:00 PM ET.
func MarketOpenCloseTimes(date time.Time) (time.Time, time.Time) {
	date = date.In(MARKET_TIMEZONE)

	marketOpen := time.Date(date.Year(), date.Month(), date.Day(), 9, 30, 0, 0, MARKET_TIMEZONE)
	closeHour, closeMin := 16, 0
	if isEarlyClose(date) {
		closeHour, closeMin = 13, 0
	}
	marketClose := time.Date(date.Year(), date.Month(), date.Day(), closeHour, closeMin, 0, 0, MARKET_TIMEZONE)

	return marketOpen, marketClose
}

// ShouldQuitAfterClose reports whether to exit, and the seen-open flag for the next check.
// The app quits only after a session it observed while the option was on has ended.
func ShouldQuitAfterClose(enabled, seenOpen, marketOpen bool) (bool, bool) {
	if !enabled {
		return false, marketOpen
	}
	if marketOpen {
		return false, true
	}
	return seenOpen, seenOpen
}

// SessionSkipsOpen reports a weekend or a full NYSE closure, when the cash session does not open.
func SessionSkipsOpen(now time.Time) bool {
	now = now.In(MARKET_TIMEZONE)
	return IsWeekend(now) || IsFullMarketClosure(now)
}

// PreOpenLaunchClock is the local clock time five minutes before the 9:30 ET open.
func PreOpenLaunchClock(now time.Time) (hour, minute int) {
	et := now.In(MARKET_TIMEZONE)
	open, _ := MarketOpenCloseTimes(et)
	launch := open.Add(-5 * time.Minute).In(now.Location())
	return launch.Hour(), launch.Minute()
}

// ArchiveTaskClock converts an "HH:MM" ET clock time to the equivalent local
// clock time, so a scheduled task configured in ET fires at the right local
// moment on a machine outside Eastern time.
func ArchiveTaskClock(now time.Time, hourET, minuteET int) (int, int) {
	et := now.In(MARKET_TIMEZONE)
	t := time.Date(et.Year(), et.Month(), et.Day(), hourET, minuteET, 0, 0, MARKET_TIMEZONE)
	local := t.In(now.Location())
	return local.Hour(), local.Minute()
}

// IsMarketOpen reports whether the US stock market is open right now.
func IsMarketOpen() bool {
	return IsMarketOpenAt(NowMarketTime())
}

// IsMarketOpenAt reports whether the market is open at a specific Eastern Time.
// Weekends and full NYSE closures are closed. The open and close minutes count as open.
func IsMarketOpenAt(now time.Time) bool {
	now = now.In(MARKET_TIMEZONE)
	if IsWeekend(now) || IsFullMarketClosure(now) {
		return false
	}
	marketOpen, marketClose := MarketOpenCloseTimes(now)
	return !now.Before(marketOpen) && !now.After(marketClose)
}

// IsAfterHours checks if current time is after hours.
// SessionSlackSeconds is how far outside [open, close] a vendor timestamp may
// be stamped and still count as that session's bar. The first poll after the
// open lands a second or two before 09:30 by clock skew; the ingest gate, the
// loader and the audit tools must agree on the same window.
const SessionSlackSeconds = 60

// SessionBoundsWithSkew returns the session window in unix seconds widened by
// SessionSlackSeconds on both ends.
func SessionBoundsWithSkew(date time.Time) (float64, float64) {
	openAt, closeAt := MarketOpenCloseTimes(date)
	return float64(openAt.Unix()) - SessionSlackSeconds, float64(closeAt.Unix()) + SessionSlackSeconds
}

// After hours includes pre-market (before 9:25 AM), post-market (after 5 minutes past the close), weekends, and full closures.
func IsAfterHours() bool {
	now := NowMarketTime()

	if IsWeekend(now) || IsFullMarketClosure(now) {
		return true
	}

	marketOpen, marketClose := MarketOpenCloseTimes(now)
	extendedOpen := marketOpen.Add(-5 * time.Minute)  // 5 minutes before open
	extendedClose := marketClose.Add(5 * time.Minute) // 5 minutes after close

	return now.Before(extendedOpen) || now.After(extendedClose)
}

// IsWeekend checks if a date falls on a weekend (Saturday or Sunday)
func IsWeekend(date time.Time) bool {
	date = date.In(MARKET_TIMEZONE)
	weekday := date.Weekday()
	return weekday == time.Saturday || weekday == time.Sunday
}

// GetLastTradingDay walks backward over weekends and full NYSE closures.
// A weekday that is not a closure is returned unchanged.
func GetLastTradingDay(date time.Time) time.Time {
	date = date.In(MARKET_TIMEZONE)
	for IsWeekend(date) || IsFullMarketClosure(date) {
		date = date.AddDate(0, 0, -1)
	}
	return date
}

// NextSessionOpen is the next 9:30 ET open at or after now.
// A full closure and a session that has already closed are skipped.
func NextSessionOpen(now time.Time) time.Time {
	now = now.In(MARKET_TIMEZONE)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, MARKET_TIMEZONE)
	for i := 0; i < 14; i++ {
		day := start.AddDate(0, 0, i)
		if IsWeekend(day) || IsFullMarketClosure(day) {
			continue
		}
		open, _ := MarketOpenCloseTimes(day)
		// "At or after now": during the session today's 9:30 is already past.
		// Only skip it once now is after the open; equality still returns it.
		if i == 0 && now.After(open) {
			continue
		}
		return open
	}
	return time.Time{}
}

// GetMarketDate returns the session date in Eastern Time.
// The session rolls at 8:30 AM ET. Weekends and full NYSE closures use the previous trading day,
// and so does the morning before the rollover.
func GetMarketDate() time.Time {
	now := NowMarketTime()
	rolloverTime := time.Date(now.Year(), now.Month(), now.Day(), 8, 30, 0, 0, MARKET_TIMEZONE)
	if now.Before(rolloverTime) {
		now = now.AddDate(0, 0, -1)
	}
	return GetLastTradingDay(now)
}

// GetMarketDateForDate converts any date to the session date.
// Before 8:30 AM ET belongs to the previous day. Weekends and full closures belong to the previous trading day.
func GetMarketDateForDate(date time.Time) time.Time {
	date = date.In(MARKET_TIMEZONE)

	rolloverTime := time.Date(date.Year(), date.Month(), date.Day(), 8, 30, 0, 0, MARKET_TIMEZONE)
	if date.Before(rolloverTime) {
		date = date.AddDate(0, 0, -1)
	}
	return GetLastTradingDay(date)
}

// ParseDateInET parses a date string in "YYYY-MM-DD" format, assuming it's in Eastern Time
// This ensures date strings are interpreted as ET dates, not UTC
// Returns a time.Time at midnight ET for the given date
func ParseDateInET(dateStr string) (time.Time, error) {
	// Parse the date string to extract year, month, day components
	// Use ParseInLocation to parse directly in ET timezone, avoiding UTC conversion
	// Format: "2006-01-02" (YYYY-MM-DD)
	layout := "2006-01-02"
	t, err := time.ParseInLocation(layout, dateStr, MARKET_TIMEZONE)
	if err != nil {
		return time.Time{}, err
	}
	// Return the date at midnight ET (ParseInLocation already creates it in the correct timezone)
	return t, nil
}

// NYSE cash-session closures and 1:00 PM ET early closes, 2020–2030.
// Source: NYSE Group holiday calendar announced for those years. A date not in
// this table is treated as a session, so every full closure the app could see
// must be listed or a phantom day folder is created for it.
var nyseFullClosures = map[string]struct{}{
	// 2020 (Juneteenth not yet an NYSE closure).
	"2020-01-01": {},
	"2020-01-20": {},
	"2020-02-17": {},
	"2020-04-10": {},
	"2020-05-25": {},
	"2020-07-03": {},
	"2020-09-07": {},
	"2020-11-26": {},
	"2020-12-25": {},

	// 2021.
	"2021-01-01": {},
	"2021-01-18": {},
	"2021-02-15": {},
	"2021-04-02": {},
	"2021-05-31": {},
	"2021-07-05": {},
	"2021-09-06": {},
	"2021-11-25": {},
	"2021-12-24": {},

	// 2022 (Juneteenth is an NYSE closure from 2022).
	"2022-01-17": {},
	"2022-02-21": {},
	"2022-04-15": {},
	"2022-05-30": {},
	"2022-06-20": {},
	"2022-07-04": {},
	"2022-09-05": {},
	"2022-11-24": {},
	"2022-12-26": {},

	// 2023.
	"2023-01-02": {},
	"2023-01-16": {},
	"2023-02-20": {},
	"2023-04-07": {},
	"2023-05-29": {},
	"2023-06-19": {},
	"2023-07-04": {},
	"2023-09-04": {},
	"2023-11-23": {},
	"2023-12-25": {},

	// 2024.
	"2024-01-01": {},
	"2024-01-15": {},
	"2024-02-19": {},
	"2024-03-29": {},
	"2024-05-27": {},
	"2024-06-19": {},
	"2024-07-04": {},
	"2024-09-02": {},
	"2024-11-28": {},
	"2024-12-25": {},

	// 2025.
	"2025-01-01": {},
	"2025-01-09": {},
	"2025-01-20": {},
	"2025-02-17": {},
	"2025-04-18": {},
	"2025-05-26": {},
	"2025-06-19": {},
	"2025-07-04": {},
	"2025-09-01": {},
	"2025-11-27": {},
	"2025-12-25": {},

	"2026-01-01": {},
	"2026-01-19": {},
	"2026-02-16": {},
	"2026-04-03": {},
	"2026-05-25": {},
	"2026-06-19": {},
	"2026-07-03": {},
	"2026-09-07": {},
	"2026-11-26": {},
	"2026-12-25": {},

	"2027-01-01": {},
	"2027-01-18": {},
	"2027-02-15": {},
	"2027-03-26": {},
	"2027-05-31": {},
	"2027-06-18": {},
	"2027-07-05": {},
	"2027-09-06": {},
	"2027-11-25": {},
	"2027-12-24": {},

	"2028-01-17": {},
	"2028-02-21": {},
	"2028-04-14": {},
	"2028-05-29": {},
	"2028-06-19": {},
	"2028-07-04": {},
	"2028-09-04": {},
	"2028-11-23": {},
	"2028-12-25": {},

	// 2029.
	"2029-01-01": {},
	"2029-01-15": {},
	"2029-02-19": {},
	"2029-03-30": {},
	"2029-05-28": {},
	"2029-06-19": {},
	"2029-07-04": {},
	"2029-09-03": {},
	"2029-11-22": {},
	"2029-12-25": {},

	// 2030.
	"2030-01-01": {},
	"2030-01-21": {},
	"2030-02-18": {},
	"2030-04-19": {},
	"2030-05-27": {},
	"2030-06-19": {},
	"2030-07-04": {},
	"2030-09-02": {},
	"2030-11-28": {},
	"2030-12-25": {},
}

var nyseEarlyCloses = map[string]struct{}{
	"2020-11-27": {},
	"2020-12-24": {},
	"2021-11-26": {},
	"2022-11-25": {},
	"2023-07-03": {},
	"2023-11-24": {},
	"2024-07-03": {},
	"2024-11-29": {},
	"2024-12-24": {},
	"2025-07-03": {},
	"2025-11-28": {},
	"2025-12-24": {},
	"2026-11-27": {},
	"2026-12-24": {},
	"2027-11-26": {},
	"2028-07-03": {},
	"2028-11-24": {},
	"2029-07-03": {},
	"2029-11-23": {},
	"2029-12-24": {},
	"2030-07-03": {},
	"2030-11-29": {},
	"2030-12-24": {},
}

func sessionDateKey(date time.Time) string {
	date = date.In(MARKET_TIMEZONE)
	return date.Format("2006-01-02")
}

// calendarFirstYear and calendarLastYear bound the rule-based NYSE calendar.
// Inside them the closures are computed, so no year is missed as 2025 once was.
// Outside them the app falls back to the explicit tables and logs a warning.
const (
	calendarFirstYear = 2025
	calendarLastYear  = 2035
)

// nthWeekday returns the day-of-month of the n-th weekday (0=Sunday) in a month.
func nthWeekday(year int, month time.Month, weekday time.Weekday, n int) int {
	first := time.Date(year, month, 1, 0, 0, 0, 0, MARKET_TIMEZONE)
	delta := (int(weekday) - int(first.Weekday()) + 7) % 7
	return 1 + delta + (n-1)*7
}

// lastWeekday returns the day-of-month of the last weekday in a month.
func lastWeekday(year int, month time.Month, weekday time.Weekday) int {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, MARKET_TIMEZONE) // day 0 of next month = last of this
	delta := (int(last.Weekday()) - int(weekday) + 7) % 7
	return last.Day() - delta
}

// observedWeekday applies the NYSE observance rule: Saturday -> Friday,
// Sunday -> Monday. It returns the observed date's year/month/day.
func observedWeekday(year int, month time.Month, day int) time.Time {
	d := time.Date(year, month, day, 0, 0, 0, 0, MARKET_TIMEZONE)
	switch d.Weekday() {
	case time.Saturday:
		return d.AddDate(0, 0, -1)
	case time.Sunday:
		return d.AddDate(0, 0, 1)
	}
	return d
}

// easterSunday returns Easter Sunday for a year (anonymous Gregorian algorithm).
func easterSunday(year int) time.Time {
	a := year % 19
	b := year / 100
	c := year % 100
	d := b / 4
	e := b % 4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i := c / 4
	k := c % 4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := ((h + l - 7*m + 114) % 31) + 1
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, MARKET_TIMEZONE)
}

// computedClosure returns whether year has a full NYSE closure on this date and,
// when it does, the observed date. It follows the NYSE rules; the explicit
// tables below are the override for one-off special closures.
func computedClosure(year int, month time.Month, day int) (time.Time, bool) {
	// New Year's Day: observed. A Saturday Jan 1 has no Friday observance (the
	// market is closed on the preceding Friday only when Jan 1 itself is Sunday).
	if month == time.January && day == 1 {
		if time.Date(year, 1, 1, 0, 0, 0, 0, MARKET_TIMEZONE).Weekday() == time.Saturday {
			return time.Date(year, 1, 1, 0, 0, 0, 0, MARKET_TIMEZONE), true // no observance: the day itself
		}
		return observedWeekday(year, 1, 1), true
	}
	// New Year's Day observed when Jan 1 is a Sunday (Jan 2). A Saturday Jan 1
	// has no Friday observance and is handled by the exact-date branch above.
	if obs := observedWeekday(year, 1, 1); obs.Year() == year && obs.Day() != 1 && obs.Month() == month && obs.Day() == day {
		return obs, true
	}
	// MLK Day: 3rd Monday of January.
	if month == time.January && day == nthWeekday(year, time.January, time.Monday, 3) {
		return time.Date(year, 1, day, 0, 0, 0, 0, MARKET_TIMEZONE), true
	}
	// Presidents' Day: 3rd Monday of February.
	if month == time.February && day == nthWeekday(year, time.February, time.Monday, 3) {
		return time.Date(year, 2, day, 0, 0, 0, 0, MARKET_TIMEZONE), true
	}
	// Good Friday: Easter Sunday - 2 days.
	if gf := easterSunday(year).AddDate(0, 0, -2); month == gf.Month() && day == gf.Day() {
		return gf, true
	}
	// Memorial Day: last Monday of May.
	if month == time.May && day == lastWeekday(year, time.May, time.Monday) {
		return time.Date(year, 5, day, 0, 0, 0, 0, MARKET_TIMEZONE), true
	}
	// Juneteenth (from 2022): observed. The check is on the observed date, which
	// can fall on Jun 18 (Saturday) or Jun 20 (Sunday).
	if year >= 2022 {
		if obs := observedWeekday(year, 6, 19); obs.Month() == month && obs.Day() == day {
			return obs, true
		}
	}
	// Independence Day: observed (Jul 3 when Jul 4 is Saturday, Jul 5 when it is
	// Sunday).
	if obs := observedWeekday(year, 7, 4); obs.Month() == month && obs.Day() == day {
		return obs, true
	}
	// Labor Day: 1st Monday of September.
	if month == time.September && day == nthWeekday(year, time.September, time.Monday, 1) {
		return time.Date(year, 9, day, 0, 0, 0, 0, MARKET_TIMEZONE), true
	}
	// Thanksgiving: 4th Thursday of November.
	if month == time.November && day == nthWeekday(year, time.November, time.Thursday, 4) {
		return time.Date(year, 11, day, 0, 0, 0, 0, MARKET_TIMEZONE), true
	}
	// Christmas: observed (Dec 24 when Dec 25 is Saturday, Dec 26 when Sunday).
	if obs := observedWeekday(year, 12, 25); obs.Month() == month && obs.Day() == day {
		return obs, true
	}
	return time.Time{}, false
}

// IsFullMarketClosure reports an NYSE session that does not open at all.
func IsFullMarketClosure(date time.Time) bool {
	date = date.In(MARKET_TIMEZONE)
	key := sessionDateKey(date)
	// The rules are authoritative inside their range, so a year the tables do
	// not list is still handled. Outside the range the explicit tables are all
	// that remain, and the app warns once per year.
	if date.Year() >= calendarFirstYear && date.Year() <= calendarLastYear {
		if observed, ok := computedClosure(date.Year(), date.Month(), date.Day()); ok {
			return sessionDateKey(observed) == key
		}
		// A special closure (a national day of mourning, say) is not derivable;
		// the explicit table still flags it.
		if _, ok := nyseFullClosures[key]; ok {
			return true
		}
		return false
	}
	warnCalendarOutOfRange(date.Year())
	_, ok := nyseFullClosures[key]
	return ok
}

// earlyCloseComputed reports whether a market day closes at 13:00 ET under the
// rules: the day after Thanksgiving, Dec 24 when it is a weekday and Dec 25 is
// not a Monday, and Jul 3 when it is a weekday and Jul 4 is not a Monday.
func earlyCloseComputed(date time.Time) bool {
	year := date.Year()
	// Day after Thanksgiving (4th Thursday of November + 1).
	thanks := time.Date(year, 11, nthWeekday(year, time.November, time.Thursday, 4), 0, 0, 0, 0, MARKET_TIMEZONE)
	if sessionDateKey(date) == sessionDateKey(thanks.AddDate(0, 0, 1)) {
		return true
	}
	// Dec 24, weekday, and Dec 25 is not a Monday.
	if date.Month() == time.December && date.Day() == 24 && date.Weekday() != time.Saturday && date.Weekday() != time.Sunday {
		if time.Date(year, 12, 25, 0, 0, 0, 0, MARKET_TIMEZONE).Weekday() != time.Monday {
			return true
		}
	}
	// Jul 3, weekday, and Jul 4 is not a Monday.
	if date.Month() == time.July && date.Day() == 3 && date.Weekday() != time.Saturday && date.Weekday() != time.Sunday {
		if time.Date(year, 7, 4, 0, 0, 0, 0, MARKET_TIMEZONE).Weekday() != time.Monday {
			return true
		}
	}
	return false
}

func isEarlyClose(date time.Time) bool {
	date = date.In(MARKET_TIMEZONE)
	if date.Year() >= calendarFirstYear && date.Year() <= calendarLastYear {
		if earlyCloseComputed(date) {
			return true
		}
		if _, ok := nyseEarlyCloses[sessionDateKey(date)]; ok {
			return true
		}
		return false
	}
	warnCalendarOutOfRange(date.Year())
	_, ok := nyseEarlyCloses[sessionDateKey(date)]
	return ok
}

// warnedYears remembers which out-of-range years have already logged, so the
// warning is printed once per year instead of on every session check.
var warnedYears sync.Map

func warnCalendarOutOfRange(year int) {
	if _, seen := warnedYears.LoadOrStore(year, struct{}{}); seen {
		return
	}
	log.Printf("[CALENDAR] NYSE calendar has no rules for %d (range %d-%d); using the explicit tables only",
		year, calendarFirstYear, calendarLastYear)
}
