package backfill

import (
	"context"
	"errors"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// R15-2: a store with no Ninja key must leave the ticker-day unsettled. The
// app used to return an empty success, which the ledger recorded as "complete",
// so adding the key later never filled that day.
func TestFillTickerMajorsWithoutKeyDoesNotSettle(t *testing.T) {
	manager, calls := majorsHarness(t, MajorsResult{}, ErrMajorsNoKey)

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 23, 12, 0, 0, 0, et)
	store := manager.state(manager.settings())
	if _, err := manager.fillTickerMajors(context.Background(), "AAPL", date, store); !errors.Is(err, ErrMajorsNoKey) {
		t.Fatalf("fill err = %v, want ErrMajorsNoKey", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("fill calls = %v, want the store asked once", *calls)
	}
	if rec, settled := store.majorsState(date.Format("2006-01-02"), "AAPL"); settled {
		t.Fatalf("day settled without a key: %+v", rec)
	}

	// With a store that can fetch, the same day is requested and settled.
	manager.SetMajorLevelStore(func(ctx context.Context, ticker string, day time.Time) (MajorsResult, error) {
		return MajorsResult{Filled: 1}, nil
	})
	if _, err := manager.fillTickerMajors(context.Background(), "AAPL", date, store); err != nil {
		t.Fatal(err)
	}
	if _, settled := store.majorsState(date.Format("2006-01-02"), "AAPL"); !settled {
		t.Fatal("day was not settled after a successful fill")
	}
}
