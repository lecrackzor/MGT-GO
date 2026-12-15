package app

import (
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// Historical-majors requests must use the real session bounds: 13:00 on an
// early-close day, not a hardcoded 16:00.
func TestUSSessionBoundsUsesEarlyClose(t *testing.T) {
	et := utils.GetMarketTimezone()
	day := time.Date(2026, 11, 27, 0, 0, 0, 0, et) // day after Thanksgiving, 13:00 close
	open, closeAt := usSessionBounds(day)
	wantOpen, wantClose := utils.MarketOpenCloseTimes(day)
	if open != wantOpen.Unix() {
		t.Fatalf("open = %d, want %d", open, wantOpen.Unix())
	}
	if closeAt != wantClose.Unix() {
		t.Fatalf("close = %d, want %d", closeAt, wantClose.Unix())
	}
	if time.Unix(closeAt, 0).In(et).Hour() != 13 {
		t.Fatalf("close hour = %d, want 13", time.Unix(closeAt, 0).In(et).Hour())
	}
}
