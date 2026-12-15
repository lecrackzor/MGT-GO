package scheduler

import (
	"math"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

func TestClosedMarketIntervalWakesAtOpen(t *testing.T) {
	et := utils.GetMarketTimezone()
	justBefore := time.Date(2026, 11, 17, 9, 29, 30, 0, et)
	got := closedMarketInterval(justBefore)
	want := 30.05
	if math.Abs(got-want) > 0.01 {
		t.Fatalf("closedMarketInterval before open = %.2f, want %.2f", got, want)
	}
	early := time.Date(2026, 11, 17, 6, 0, 0, 0, et)
	if got := closedMarketInterval(early); got != 60 {
		t.Fatalf("closedMarketInterval early = %.2f, want 60", got)
	}
}
