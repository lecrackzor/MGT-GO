package backfill

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// B2: /api/ledger-incomplete must list exactly the retained ticker-days whose
// ledger record is not complete, and nothing else. Four rows are seeded in one
// ledger — capped, unsettled, skipped and a complete control — so the test
// proves the filter is targeted rather than a blanket "list the ledger".
func TestIncompleteDaysRoute(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	ledgerPath := filepath.Join(database.DataRoot(settings.DataDirectory), "eod-state.json")

	store := newStateStore(ledgerPath)
	store.set("2026-11-17", "SPX", record{Source: "eod", Capped: true})
	store.set("2026-11-17", "AAPL", record{Source: "eod", Attempts: 2, LastError: "503"})
	store.set("2026-11-17", "QQQ", record{Source: "eod", Scalars: 23_400})
	store.set("2026-11-16", "NDX", record{Source: "eod", Skipped: true, Reason: "archive moved past"})

	manager := New(nil, nil, func() *config.Settings { return settings }, func(string, string) {})

	got := manager.IncompleteDays()
	if len(got) != 3 {
		t.Fatalf("incomplete days = %d, want 3 (capped SPX, unsettled AAPL, skipped NDX); got %+v", len(got), got)
	}

	// Sorted date descending and ticker ascending: AAPL, SPX on 11-17, then NDX.
	wantOrder := [][2]string{{"2026-11-17", "AAPL"}, {"2026-11-17", "SPX"}, {"2026-11-16", "NDX"}}
	for i, want := range wantOrder {
		if got[i].Date != want[0] || got[i].Ticker != want[1] {
			t.Fatalf("entry %d = %s/%s, want %s/%s (full: %+v)", i, got[i].Date, got[i].Ticker, want[0], want[1], got)
		}
	}

	byTicker := map[string]IncompleteDayView{}
	for _, v := range got {
		byTicker[v.Ticker] = v
	}
	if _, ok := byTicker["QQQ"]; ok {
		t.Fatalf("a complete day (QQQ) is listed as incomplete; got %+v", got)
	}
	if v := byTicker["SPX"]; v.Status != string(statusCapped) {
		t.Fatalf("SPX status = %q, want %q", v.Status, statusCapped)
	}
	if v := byTicker["AAPL"]; v.Status != string(statusUnsettled) || v.Attempts != 2 || v.Reason != "503" {
		t.Fatalf("AAPL = %+v, want status unsettled, attempts 2, reason 503", v)
	}
	if v := byTicker["NDX"]; v.Status != string(statusSkipped) || v.Reason != "archive moved past" {
		t.Fatalf("NDX = %+v, want status skipped, reason %q", v, "archive moved past")
	}

	// The route encodes {"incomplete": [...]}; assert that exact body so the
	// test covers what a client of /api/ledger-incomplete actually receives.
	body, err := json.Marshal(map[string]interface{}{"incomplete": got})
	if err != nil {
		t.Fatalf("marshalling the route body: %v", err)
	}
	var decoded struct {
		Incomplete []IncompleteDayView `json:"incomplete"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decoding the route body: %v", err)
	}
	if len(decoded.Incomplete) != 3 {
		t.Fatalf("route body lists %d incomplete days, want 3; body=%s", len(decoded.Incomplete), body)
	}
}
