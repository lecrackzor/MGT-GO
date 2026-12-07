package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// R04: an incomplete day must be distinguishable from a complete one in what a
// reader actually sees, for both failure modes, and a complete day must stay
// unmarked. The three cases run on one date, one ledger, one pass each, so the
// control proves the markers are targeted rather than blanket.
func TestIncompleteDaysAreVisiblyMarkedAndCompleteIsNot(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	dateStr := "2026-11-17"
	ledgerPath := filepath.Join(database.DataRoot(filepath.Join(dir, "Tickers")), "eod-state.json")

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       1,
		ProfileSampleSeconds: 1,
		TickerConfigs: map[string]config.TickerConfig{
			"SPX":  {CollectionEnabled: true}, // mode A: capped
			"AAPL": {CollectionEnabled: true}, // mode B: never settles
			"QQQ":  {CollectionEnabled: true}, // control: complete
		},
	}

	open, _ := utils.MarketOpenCloseTimes(date)
	// The SPX has a 1 MB floor, so mode A needs a genuinely oversized ladder.
	cappedArchive := buildLargeLadderArchive(t, "SPX", date, open.Unix(), 2000, 400)
	normalArchive := buildArchive(t, "QQQ", "classic", "gex_zero", date, open.Unix())

	var failRequests int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hist/eod/SPX":
			w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(cappedArchive)
		case "/hist/eod/QQQ":
			w.Header().Set("Content-Disposition", `attachment; filename="QQQ_2026-11-17.zip"`)
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(normalArchive)
		case "/hist/eod/AAPL":
			atomic.AddInt64(&failRequests, 1)
			// A 503 is the transient never-settles shape: no archive, no date,
			// so no record may be written that settles the day.
			http.Error(w, "archive not ready", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	store := manager.state(settings)

	report := manager.RunEOD(context.Background(), date)

	// Mode A: capped, named in the operator-visible report, and in the ledger.
	if report.LadderCapHit == 0 {
		t.Fatalf("mode A: no ladder SPX hit reported; report=%+v", report)
	}
	if !containsTicker(report.Capped, "SPX") {
		t.Fatalf("mode A: the capped ticker is not named in the report; Capped=%v", report.Capped)
	}
	capRec, ok := store.record(dateStr, "SPX")
	if !ok {
		t.Fatalf("mode A: capped day has no ledger record; report=%+v", report)
	}
	if capRec.status() != statusCapped {
		t.Fatalf("mode A: status = %q, want %q (record=%+v)", capRec.status(), statusCapped, capRec)
	}

	// Mode B: unsettled, with the reason, and visibly failed rather than untried.
	failRec, ok := store.record(dateStr, "AAPL")
	if !ok {
		t.Fatal("mode B: a failed attempt wrote no record; the day is indistinguishable from untried")
	}
	if failRec.status() != statusUnsettled {
		t.Fatalf("mode B: status = %q, want %q (record=%+v)", failRec.status(), statusUnsettled, failRec)
	}
	if failRec.Attempts < 1 {
		t.Fatalf("mode B: attempt count = %d, want >= 1", failRec.Attempts)
	}
	if failRec.LastError == "" || !strings.Contains(failRec.LastError, "503") {
		t.Fatalf("mode B: last error = %q, want the 503 reason", failRec.LastError)
	}
	if failRec.LastAttempt == nil || failRec.LastAttempt.IsZero() {
		t.Fatalf("mode B: no last-attempt time; record=%+v", failRec)
	}
	if failRec.settled() {
		t.Fatal("mode B: a failed day was settled; it must stay retryable")
	}

	// Control: a normal settled day reads complete and is not marked.
	normalRec, ok := store.record(dateStr, "QQQ")
	if !ok {
		t.Fatal("control: a normal day was not settled in the ledger")
	}
	if normalRec.status() != statusComplete {
		t.Fatalf("control: status = %q, want %q (record=%+v)", normalRec.status(), statusComplete, normalRec)
	}
	if normalRec.Capped || normalRec.LastError != "" || normalRec.Skipped {
		t.Fatalf("control: a complete day carries a marker: %+v", normalRec)
	}
	if containsTicker(report.Capped, "QQQ") {
		t.Fatalf("control: a complete day is named capped in the report; Capped=%v", report.Capped)
	}

	// The marks must survive a reload: a marker only in memory is not a marker.
	reloaded := newStateStore(ledgerPath)
	if rec, ok := reloaded.record(dateStr, "SPX"); !ok || rec.status() != statusCapped {
		t.Fatalf("mode A: reloaded record = %+v ok=%v, want status capped", rec, ok)
	}
	if rec, ok := reloaded.record(dateStr, "AAPL"); !ok || rec.status() != statusUnsettled || rec.Attempts < 1 || rec.LastError == "" {
		t.Fatalf("mode B: reloaded record = %+v ok=%v, want status unsettled with attempts and reason", rec, ok)
	}
	if rec, ok := reloaded.record(dateStr, "QQQ"); !ok || rec.status() != statusComplete {
		t.Fatalf("control: reloaded record = %+v ok=%v, want status complete", rec, ok)
	}

	// The derived status is what a raw ledger reader sees, so assert it in the
	// written file rather than only through the struct.
	raw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("reading the written ledger: %v", err)
	}
	for ticker, want := range map[string]string{"SPX": `"status": "capped"`, "AAPL": `"status": "unsettled"`, "QQQ": `"status": "complete"`} {
		if !strings.Contains(ledgerRowFor(t, raw, dateStr, ticker), want) {
			t.Fatalf("%s ledger row does not show %s; row:\n%s", ticker, want, ledgerRowFor(t, raw, dateStr, ticker))
		}
	}

	// Mode B must still be retried: a second pass attempts AAPL again and counts
	// another attempt, while the capped day (settled) and the complete day are
	// not downloaded again.
	capBefore := capRec.Attempts
	before := atomic.LoadInt64(&failRequests)
	manager.RunEOD(context.Background(), date)
	if after := atomic.LoadInt64(&failRequests); after != before+1 {
		t.Fatalf("mode B: second pass made %d request(s), want exactly 1 retry", after-before)
	}
	if rec, _ := store.record(dateStr, "AAPL"); rec.Attempts < failRec.Attempts+1 {
		t.Fatalf("mode B: attempt count did not grow on retry: %d -> %d", failRec.Attempts, rec.Attempts)
	}
	if rec, _ := store.record(dateStr, "SPX"); rec.Attempts != capBefore {
		t.Fatalf("mode A: a settled capped day was retried: attempts %d -> %d", capBefore, rec.Attempts)
	}
}

// containsTicker reports whether the list names the ticker, either bare or as
// the "TICKER: reason" form the Skipped list uses.
func containsTicker(list []string, ticker string) bool {
	for _, entry := range list {
		if entry == ticker || strings.HasPrefix(entry, ticker+":") {
			return true
		}
	}
	return false
}
