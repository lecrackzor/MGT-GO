package archiverun

import (
	"testing"
	"time"

	"market-terminal/internal/utils"
)

func TestArchiveDeadlineUsesConfiguredStart(t *testing.T) {
	loc := time.FixedZone("EST", -5*3600)
	date := time.Date(2026, 12, 14, 0, 0, 0, 0, loc)

	deadline := archiveDeadline(date, "17:15", loc)
	want := time.Date(2026, 12, 14, 19, 0, 0, 0, loc)
	if !deadline.Equal(want) {
		t.Fatalf("deadline = %s, want %s", deadline, want)
	}

	deadline = archiveDeadline(date, "20:30", loc)
	want = time.Date(2026, 12, 14, 22, 30, 0, 0, loc)
	if !deadline.Equal(want) {
		t.Fatalf("late configured deadline = %s, want %s", deadline, want)
	}

	// Exactly 19:00 is the boundary that used to leave zero retry time.
	deadline = archiveDeadline(date, "19:00", loc)
	want = time.Date(2026, 12, 14, 21, 0, 0, 0, loc)
	if !deadline.Equal(want) {
		t.Fatalf("19:00 boundary deadline = %s, want %s", deadline, want)
	}
}

func TestArchiveRunDeadlineGivesLateAndWeekendCatchupsRetryTime(t *testing.T) {
	et := utils.GetMarketTimezone()

	// A late same-evening run (20:30) starts after the nominal 19:00 cutoff.
	date := time.Date(2026, 12, 14, 0, 0, 0, 0, et)
	now := time.Date(2026, 12, 14, 20, 30, 0, 0, et)
	got := archiveRunDeadline(date, "17:15", et, now)
	want := now.Add(2 * time.Hour)
	if !got.Equal(want) {
		t.Fatalf("late deadline = %s, want %s", got, want)
	}

	// Saturday catch-up for Friday's session: Friday 19:00 is already past,
	// but the archive window runs until Monday 17:00.
	fri := time.Date(2026, 12, 11, 0, 0, 0, 0, et)
	satNow := time.Date(2026, 12, 12, 10, 0, 0, 0, et)
	got = archiveRunDeadline(fri, "17:15", et, satNow)
	want = satNow.Add(2 * time.Hour)
	if !got.Equal(want) {
		t.Fatalf("weekend deadline = %s, want %s", got, want)
	}
}
