package platform

import (
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"market-terminal/internal/utils"
)

// ErrScheduleBusy means the Windows archive task is running right now, so its
// definition could not be refreshed; the caller must not cache the requested
// settings as applied.
var ErrScheduleBusy = errors.New("scheduled task is running")

// LaunchedByScheduler reports whether this process was started by one of the
// scheduled entry points. A scheduler launch must not rewrite/restart the very
// timer that launched it.
func LaunchedByScheduler() bool {
	for _, arg := range os.Args[1:] {
		if arg == "--scheduled-start" || arg == "--archive-run" {
			return true
		}
	}
	return false
}

// parseETClock reads "HH:MM" as an Eastern Time clock, falling back to 17:15.
// Both the Windows task and the systemd timer use it, so the archive time a
// user types means the same thing on every platform.
func parseETClock(value string) (int, int) {
	value = strings.TrimSpace(value)
	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 {
		return 17, 15
	}
	hour, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || hour < 0 || hour > 23 {
		return 17, 15
	}
	minute, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || minute < 0 || minute > 59 {
		return 17, 15
	}
	return hour, minute
}

// archiveTimerClock returns the ET archive clock for the scheduled task,
// clamping clocks before 17:00 (before the export exists) to 17:00.
func archiveTimerClock(value string) (int, int) {
	hour, minute := parseETClock(value)
	if hour < 17 {
		return 17, 0
	}
	return hour, minute
}

// PreOpenETClock returns the ET clock time five minutes before the open.
func PreOpenETClock(now time.Time) (hour, minute int) {
	et := now.In(utils.GetMarketTimezone())
	open, _ := utils.MarketOpenCloseTimes(et)
	launch := open.Add(-5 * time.Minute)
	return launch.Hour(), launch.Minute()
}

// NextETWeekdayLaunch returns the next occurrence after now of an ET weekday
// (Monday-Friday) at the given ET clock, expressed in now's local location.
// Windows Task Scheduler triggers are local-time based; computing the next
// launch in ET prevents a timezone ahead of ET from skipping Friday's ET run
// (which can land on local Saturday).
func NextETWeekdayLaunch(now time.Time, hourET, minuteET int) time.Time {
	et := utils.GetMarketTimezone()
	nowET := now.In(et)
	candET := time.Date(nowET.Year(), nowET.Month(), nowET.Day(), hourET, minuteET, 0, 0, et)
	if !now.Before(candET) {
		candET = candET.AddDate(0, 0, 1)
	}
	for candET.Weekday() == time.Saturday || candET.Weekday() == time.Sunday {
		candET = candET.AddDate(0, 0, 1)
	}
	return candET.In(now.Location())
}

// ScheduledTrigger is one local-clock weekly trigger derived from an ET
// schedule.
type ScheduledTrigger struct {
	Hour     int
	Minute   int
	Weekdays []time.Weekday
	Launch   time.Time // next local occurrence after the reference now
}

func offsetOf(t time.Time) int {
	_, off := t.Zone()
	return off
}

func uniqueInts(in []int) []int {
	seen := map[int]bool{}
	out := make([]int, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func weekdaySetContains(days []time.Weekday, day time.Weekday) bool {
	for _, d := range days {
		if d == day {
			return true
		}
	}
	return false
}

func nextLocalOccurrence(now time.Time, hour, minute int, weekdays []time.Weekday) time.Time {
	loc := now.Location()
	cand := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
	if !now.Before(cand) {
		cand = cand.AddDate(0, 0, 1)
	}
	for i := 0; i < 8 && !weekdaySetContains(weekdays, cand.Weekday()); i++ {
		cand = cand.AddDate(0, 0, 1)
	}
	return cand
}

// PreOpenTriggers returns the local weekly triggers for the pre-open launch in
// every ET/local DST offset combination.
func PreOpenTriggers(now time.Time) []ScheduledTrigger {
	hourET, minuteET := PreOpenETClock(now)
	return ETWeeklyTriggers(now, hourET, minuteET)
}

// ETWeeklyTriggers returns every local weekly trigger needed so a task lands
// at the given ET clock in all ET/local DST offset combinations. Windows Task
// Scheduler triggers are local-clock based; registering each possible UTC
// offset difference keeps the run at the right ET moment across DST changes.
// Extra triggers are harmless: the pre-open executable gates by the ET open
// window, and the archive runner targets whichever session the server serves.
func ETWeeklyTriggers(now time.Time, hourET, minuteET int) []ScheduledTrigger {
	et := utils.GetMarketTimezone()
	loc := now.Location()
	type clockKey struct{ hour, minute int }
	byClock := map[clockKey]map[time.Weekday]bool{}

	// Sample the real upcoming year of ET weekday launches and convert each to
	// the user's zone. This keeps only (ET offset, local offset) pairs that can
	// actually coexist, so DST-aligned zones do not get impossible extra
	// clocks (and extra weekly archive runs).
	nowET := now.In(et)
	start := time.Date(nowET.Year(), nowET.Month(), nowET.Day(), hourET, minuteET, 0, 0, et)
	for offset := 0; offset < 370; offset++ {
		etTime := start.AddDate(0, 0, offset)
		if etTime.Weekday() == time.Saturday || etTime.Weekday() == time.Sunday {
			continue
		}
		local := etTime.In(loc)
		key := clockKey{hour: local.Hour(), minute: local.Minute()}
		if byClock[key] == nil {
			byClock[key] = map[time.Weekday]bool{}
		}
		byClock[key][local.Weekday()] = true
	}
	keys := make([]clockKey, 0, len(byClock))
	for key := range byClock {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].hour != keys[j].hour {
			return keys[i].hour < keys[j].hour
		}
		return keys[i].minute < keys[j].minute
	})
	out := make([]ScheduledTrigger, 0, len(keys))
	for _, key := range keys {
		days := make([]time.Weekday, 0, len(byClock[key]))
		for day := time.Sunday; day <= time.Saturday; day++ {
			if byClock[key][day] {
				days = append(days, day)
			}
		}
		out = append(out, ScheduledTrigger{
			Hour:     key.hour,
			Minute:   key.minute,
			Weekdays: days,
			Launch:   nextLocalOccurrence(now, key.hour, key.minute, days),
		})
	}
	return out
}

// ETWeekdaysAsLocal returns the local weekdays on which this week's ET
// Monday-Friday launches occur. Used to write the Windows task's DaysOfWeek
// from the actual local dates instead of assuming local Monday-Friday.
func ETWeekdaysAsLocal(now time.Time, hourET, minuteET int) []time.Weekday {
	et := utils.GetMarketTimezone()
	loc := now.Location()
	nowET := now.In(et)
	// Monday of the current ET week.
	daysSinceMonday := (int(nowET.Weekday()) + 6) % 7
	monday := nowET.AddDate(0, 0, -daysSinceMonday)
	seen := map[time.Weekday]bool{}
	out := make([]time.Weekday, 0, 5)
	for i := 0; i < 5; i++ {
		day := monday.AddDate(0, 0, i)
		etTime := time.Date(day.Year(), day.Month(), day.Day(), hourET, minuteET, 0, 0, et)
		local := etTime.In(loc)
		if !seen[local.Weekday()] {
			seen[local.Weekday()] = true
			out = append(out, local.Weekday())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
