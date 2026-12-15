package platform

import (
	"fmt"
	"testing"
	"time"
)

// The archive clock is typed in ET. Both the Windows task and the systemd
// timer read it through this one parser, so they cannot drift apart.
func TestParseETClock(t *testing.T) {
	cases := []struct {
		in        string
		hour, min int
	}{
		{"17:15", 17, 15},
		{" 9:05 ", 9, 5},
		{"00:00", 0, 0},
		{"23:59", 23, 59},
		{"", 17, 15},
		{"nonsense", 17, 15},
		{"17:15abc", 17, 15},
		{"17:15:30", 17, 15},
		{"25:00", 17, 15},
		{"12:61", 17, 15},
	}
	for _, c := range cases {
		hour, min := parseETClock(c.in)
		if hour != c.hour || min != c.min {
			t.Errorf("parseETClock(%q) = %02d:%02d, want %02d:%02d", c.in, hour, min, c.hour, c.min)
		}
	}
}

func weekdayList(days []time.Weekday) string {
	out := ""
	for _, d := range days {
		out += fmt.Sprintf("%d,", int(d))
	}
	return out
}

// A local zone ahead of ET maps Friday's ET archive run to local Saturday.
// The next launch must still be Friday's ET date, not Monday's.
// Pre-open triggers cover every ET/local DST offset pair so a DST mismatch
// still has one trigger at the true 09:25 ET moment; the executable's window
// gate rejects the early/late alternatives.
func TestPreOpenTriggersCoverDSTOffsetPairs(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("Europe/Berlin unavailable: %v", err)
	}
	// 2026-03-16: US is EDT (UTC-4), Europe still CET (UTC+1). 09:25 ET is
	// 14:25 local. Winter and summer normal pairs are 15:25 local.
	now := time.Date(2026, 3, 16, 12, 0, 0, 0, berlin)
	triggers := PreOpenTriggers(now)
	found1425 := false
	for _, tr := range triggers {
		if tr.Hour == 14 && tr.Minute == 25 {
			found1425 = true
			wantLaunch := time.Date(2026, 3, 16, 14, 25, 0, 0, berlin)
			if !tr.Launch.Equal(wantLaunch) {
				t.Fatalf("14:25 trigger launch = %s, want %s", tr.Launch, wantLaunch)
			}
			if len(tr.Weekdays) != 5 || tr.Weekdays[0] != time.Monday || tr.Weekdays[4] != time.Friday {
				t.Fatalf("14:25 trigger weekdays = %v, want Mon-Fri", tr.Weekdays)
			}
		}
	}
	if !found1425 {
		t.Fatalf("DST-gap clock 14:25 local missing from triggers: %+v", triggers)
	}
}

// A zone aligned with or only partly offset from ET must only get clocks for
// real DST combinations, not the full cross-product (which caused extra
// scheduled archive runs at impossible local times).
func TestArchiveTimerClockClampsBeforePublication(t *testing.T) {
	if h, m := archiveTimerClock("16:05"); h != 17 || m != 0 {
		t.Fatalf("archiveTimerClock(16:05) = %02d:%02d, want 17:00", h, m)
	}
	if h, m := archiveTimerClock("17:30"); h != 17 || m != 30 {
		t.Fatalf("archiveTimerClock(17:30) = %02d:%02d, want 17:30", h, m)
	}
}

func TestETWeeklyTriggersOnlyReachableOffsetPairs(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("America/New_York unavailable: %v", err)
	}
	nowNY := time.Date(2026, 3, 16, 12, 0, 0, 0, ny)
	nyTriggers := ETWeeklyTriggers(nowNY, 17, 15)
	if len(nyTriggers) != 1 || nyTriggers[0].Hour != 17 || nyTriggers[0].Minute != 15 {
		t.Fatalf("New York archive triggers = %+v, want only 17:15 local", nyTriggers)
	}

	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("Europe/Berlin unavailable: %v", err)
	}
	nowBerlin := time.Date(2026, 3, 16, 12, 0, 0, 0, berlin)
	clocks := map[string]bool{}
	for _, tr := range ETWeeklyTriggers(nowBerlin, 17, 15) {
		clocks[fmt.Sprintf("%02d:%02d", tr.Hour, tr.Minute)] = true
	}
	// Berlin sees 23:15 normally and 22:15 during the US/EU DST mismatch.
	// 00:15 (EST + CEST) can never occur.
	if !clocks["22:15"] || !clocks["23:15"] {
		t.Fatalf("Berlin triggers missing real clocks: %v", clocks)
	}
	if clocks["00:15"] {
		t.Fatalf("Berlin got impossible 00:15 trigger: %v", clocks)
	}
}

func TestNextETWeekdayLaunchAndLocalWeekdaysAheadOfET(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*3600)
	// Thursday 2026-12-10 20:00 JST = Thursday 06:00 EST.
	now := time.Date(2026, 12, 10, 20, 0, 0, 0, tokyo)
	got := NextETWeekdayLaunch(now, 17, 15)
	want := time.Date(2026, 12, 11, 7, 15, 0, 0, tokyo)
	if !got.Equal(want) {
		t.Fatalf("next archive launch = %s, want %s (ET Thursday 17:15)", got, want)
	}

	// Archive at 17:15 ET in JST lands on Tue..Sat local (Friday ET -> Sat JST).
	days := ETWeekdaysAsLocal(now, 17, 15)
	// time.Weekday: Sun=0, Mon=1, Tue=2, Wed=3, Thu=4, Fri=5, Sat=6.
	if wantDays := "2,3,4,5,6,"; weekdayList(days) != wantDays {
		t.Fatalf("archive local weekdays = %s, want %s", weekdayList(days), wantDays)
	}

	// Pre-open 09:25 ET in Sydney (UTC+11 in December) is 01:25 the next day,
	// so ET Mon..Fri maps to local Tue..Sat rather than Mon..Fri.
	sydney := time.FixedZone("AEDT", 11*3600)
	snow := time.Date(2026, 12, 10, 12, 0, 0, 0, sydney)
	days = ETWeekdaysAsLocal(snow, 9, 25)
	if wantDays := "2,3,4,5,6,"; weekdayList(days) != wantDays {
		t.Fatalf("pre-open local weekdays in Sydney = %s, want %s", weekdayList(days), wantDays)
	}
}
