package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A panic in the majors fill must not erase the archive result that already
// succeeded. Before this the recover handler replaced the whole result with a
// zero-value one, so the pass reported no scalars and no ladders for a ticker
// whose rows were in fact written.
func TestMajorsPanicKeepsArchiveCounts(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	// Panic on the per-ticker fill only. The end-of-pass catch-up sweep calls
	// the same store; it is a different code path (not the one under test) and
	// is left alone so this test isolates processTickerEOD.
	var calls atomic.Int32
	manager.SetMajorLevelStore(func(context.Context, string, time.Time) (MajorsResult, error) {
		if calls.Add(1) == 1 {
			panic("boom in majors")
		}
		return MajorsResult{}, nil
	})

	report := manager.RunEOD(context.Background(), date)

	if report.Scalars == 0 {
		t.Fatalf("a majors panic zeroed the recovered scalars: %+v", report)
	}
	if report.Ladders == 0 {
		t.Fatalf("a majors panic zeroed the recovered ladders: %+v", report)
	}
	if !strings.Contains(report.LastError, "panic") {
		t.Fatalf("the majors panic was not reported as the ticker's error: %q", report.LastError)
	}
}
