package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A crash after the database commit but before the ledger settled leaves the
// rows on disk with an empty ledger. The retry's writes are all ON CONFLICT
// no-ops, but the retry must settle the day with the on-disk counts instead of
// recording "recovered no rows" and re-downloading the archive forever.
func TestEODRetryAfterCommittedRowsWithoutLedgerSettles(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		requests++
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		ProfileSampleSeconds: 1,
		TickerConfigs:        map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	first := New(client, writer, func() *config.Settings { return settings }, func(string, string) {}).RunEOD(context.Background(), date)
	if first.LastError != "" || first.Scalars != 10 || first.Ladders != 10 {
		t.Fatalf("first pass = scalars %d ladders %d error %q", first.Scalars, first.Ladders, first.LastError)
	}

	ledger := filepath.Join(database.DataRoot(settings.DataDirectory), "eod-state.json")
	if err := os.Remove(ledger); err != nil {
		t.Fatalf("remove ledger to simulate crash before settlement: %v", err)
	}

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	store := manager.state(settings)
	if store.settled("2026-11-17", "SPX") {
		t.Fatal("ledger should be empty after removal")
	}
	retry := manager.RunEOD(context.Background(), date)
	if retry.LastError != "" {
		t.Fatalf("retry reported error: %s", retry.LastError)
	}
	if retry.Scalars != 0 || retry.Ladders != 0 {
		t.Fatalf("retry reported new writes scalars=%d ladders=%d, want conflicts", retry.Scalars, retry.Ladders)
	}
	rec, ok := store.record("2026-11-17", "SPX")
	if !ok || !rec.settled() {
		t.Fatalf("retry did not settle the already-committed day: %+v", rec)
	}
	if rec.Scalars != 10 || rec.Ladders != 10 {
		t.Fatalf("settled counts = %d scalars/%d ladders, want 10/10 from existing rows", rec.Scalars, rec.Ladders)
	}
	if rec.LadderBytes == 0 {
		t.Fatal("settled record lost the on-disk ladder bytes")
	}

	// A settled day must not hit the archive again.
	before := requests
	settled := manager.RunEOD(context.Background(), date)
	if settled.LastError != "" {
		t.Fatalf("settled pass error: %s", settled.LastError)
	}
	if requests != before {
		t.Fatalf("settled day made %d new archive request(s)", requests-before)
	}
}
