package majors

import (
	"context"
	"errors"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/backfill"
	"market-terminal/internal/config"
)

// R13-10: the headless Store must report the same no-key sentinel as the GUI,
// or the manager logs a failure and forgets the ledger state every sweep.
func TestSyncWithoutNinjaKeyReturnsNoKey(t *testing.T) {
	store := New(
		api.NewClient("test-key", func(string, string) {}),
		nil,
		nil,
		func() *config.Settings { return &config.Settings{} },
	)
	_, err := store.Sync(context.Background(), "SPX", time.Now())
	if !errors.Is(err, backfill.ErrMajorsNoKey) {
		t.Fatalf("Sync err = %v, want backfill.ErrMajorsNoKey", err)
	}
}
