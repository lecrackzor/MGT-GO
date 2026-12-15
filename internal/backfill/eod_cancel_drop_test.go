package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A pass whose context is cancelled after it begins must not silently drop the
// tickers it had not reached: the production log showed a ticker failing
// "context canceled" and then vanishing from the report. Every unprocessed
// ticker has to be reported with a reason, stay unsettled in the ledger, and be
// recovered by a later pass.
//
// One worker is forced so request ordering, and therefore which tickers the
// cancel catches, is deterministic.
func TestCancelledPassReportsUnsettledTickersAndRecoversLater(t *testing.T) {
	previous := eodConcurrency
	eodConcurrency = 1
	defer func() { eodConcurrency = previous }()

	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	// Each requested ticker gets an archive whose entries name that ticker;
	// archives for another ticker are rejected by the parser.
	archives := map[string][]byte{}
	for _, ticker := range []string{"SPX", "AAPL", "QQQ", "IWM"} {
		archives[ticker] = buildArchive(t, ticker, "classic", "gex_zero", date, open.Unix())
	}

	// The first ticker's request succeeds; from the second on the server holds
	// it just long enough for the test to cancel the pass, so the remaining
	// tickers are never attempted.
	var mu sync.Mutex
	var served int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served++
		n := served
		mu.Unlock()
		if n >= 2 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		body := archives[strings.TrimPrefix(r.URL.Path, "/hist/eod/")]
		if body == nil {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX", "AAPL", "QQQ", "IWM")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	store := manager.state(settings)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel once the pass is under way: the first archive request has been
	// served, so the remaining tickers are still queued.
	go func() {
		for {
			mu.Lock()
			n := served
			mu.Unlock()
			if n >= 1 {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	first := manager.RunEOD(ctx, date)

	// No ticker may be dropped silently. Each one is either settled in the
	// ledger (recovered) or named in Skipped with a reason. A ticker that is
	// in neither set is one the cancelled pass forgot.
	all := []string{"SPX", "AAPL", "QQQ", "IWM"}
	reported := map[string]bool{}
	for _, entry := range first.Skipped {
		name := entry
		if i := strings.IndexByte(name, ':'); i >= 0 {
			name = name[:i]
		}
		if name == "" || !strings.Contains(entry, ":") {
			t.Fatalf("skipped entry %q does not name the ticker and a reason", entry)
		}
		reported[name] = true
	}
	var unsettled []string
	for _, ticker := range all {
		if store.settled(date.Format("2006-01-02"), ticker) {
			continue
		}
		if !reported[ticker] {
			t.Fatalf("cancelled pass dropped %s: neither settled nor reported; report=%+v", ticker, first)
		}
		unsettled = append(unsettled, ticker)
	}
	if len(unsettled) == 0 {
		t.Fatal("every ticker was settled despite the cancellation; nothing was left to retry")
	}

	// A later pass with a live context must recover every unsettled ticker.
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		body := archives[strings.TrimPrefix(r.URL.Path, "/hist/eod/")]
		if body == nil {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer server2.Close()
	client.SetBaseURL(server2.URL)

	second := manager.RunEOD(context.Background(), date)
	for _, ticker := range unsettled {
		if !store.settled(date.Format("2006-01-02"), ticker) {
			t.Fatalf("a later pass did not recover %s; report=%+v", ticker, second)
		}
	}
}
