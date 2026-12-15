package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// When an archive moves past an unsettled day, the skipped record must keep
// the previous capped/attempt evidence instead of erasing it.
func TestSkippedRecordKeepsCappedAndAttempts(t *testing.T) {
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	later := time.Date(2026, 11, 18, 0, 0, 0, 0, et)
	laterOpen, _ := utils.MarketOpenCloseTimes(later)
	ahead := buildArchive(t, "SPX", "classic", "gex_zero", later, laterOpen.Unix())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-18.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(ahead)
	}))
	defer server.Close()

	manager, settings := newEODTestManager(t, t.TempDir(), server.URL, "SPX")
	store := manager.state(settings)
	store.set("2026-11-17", "SPX", record{
		Source:      "eod",
		ArchiveDate: "2026-11-17",
		Scalars:     5,
		Ladders:     6,
		LadderBytes: 7,
		Capped:      true,
		Attempts:    3,
		LastError:   "rate limited",
		Pending:     true,
		At:          time.Now(),
	})

	manager.RunEOD(context.Background(), date)
	rec, ok := store.record("2026-11-17", "SPX")
	if !ok || !rec.Skipped {
		t.Fatalf("record = %+v ok=%v, want skipped", rec, ok)
	}
	if !rec.Capped {
		t.Fatalf("skipped record dropped Capped: %+v", rec)
	}
	if rec.Attempts != 3 {
		t.Fatalf("skipped record attempts = %d, want 3", rec.Attempts)
	}
}
