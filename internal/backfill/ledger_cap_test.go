package backfill

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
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

// C2: a ticker-day whose ladder write stops at the per-day byte cap must be
// recorded as capped in the ledger, so a truncated recovery stays visible and
// distinguishable from a complete day after the pass ends and the ledger is
// read back. The day is left settled on purpose: retrying would re-download the
// archive and keep adding another cap's worth, defeating the cap, so the second
// pass must not request it again.
func TestEODLadderCapIsRecordedInLedger(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)

	// The per-day cap has a 1 MB floor, so the fixture must genuinely exceed it:
	// 2000 one-second samples of a 400-strike ladder whose gex values move every
	// sample, so every delta row is stored.
	archive := buildLargeLadderArchive(t, "SPX", date, open.Unix(), 2000, 400)

	var requests int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt64(&requests, 1)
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
		EODMaxLadderMB:       1,
		ProfileSampleSeconds: 1,
		TickerConfigs:        map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	first := manager.RunEOD(context.Background(), date)
	if first.LadderCapHit == 0 {
		t.Fatalf("pass did not report a ladder cap hit; report=%+v", first)
	}

	ledgerPath := filepath.Join(database.DataRoot(settings.DataDirectory), "eod-state.json")
	rec, ok := manager.state(settings).record("2026-11-17", "SPX")
	if !ok {
		t.Fatalf("a capped day was not settled in the ledger; report=%+v", first)
	}
	if !rec.Capped {
		t.Fatalf("ledger record for a capped day does not say capped: %+v", rec)
	}

	// The flag must survive a reload from disk, so a restart still sees the
	// truncation instead of reading the day as complete.
	reloaded, ok := newStateStore(ledgerPath).record("2026-11-17", "SPX")
	if !ok || !reloaded.Capped {
		t.Fatalf("reloaded ledger record = %+v ok=%v, want Capped=true", reloaded, ok)
	}

	// The truncation must be visible in the written ledger row itself, not only
	// in the pass report or the console log. Read the file back as text so this
	// asserts the persisted key a user or a support dump would actually see.
	raw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("reading the written ledger: %v", err)
	}
	if !strings.Contains(string(raw), `"ladder_capped": true`) {
		t.Fatalf("written ledger row does not show the cap; on-disk row:\n%s", ledgerRowFor(t, raw, "2026-11-17", "SPX"))
	}

	// The capped day stays settled: a second pass must not download it again.
	before := atomic.LoadInt64(&requests)
	manager.RunEOD(context.Background(), date)
	if after := atomic.LoadInt64(&requests); after != before {
		t.Fatalf("a capped day was retried: requests %d -> %d", before, after)
	}
}

// ledgerRowFor returns the raw JSON object the ledger holds for one ticker-day,
// so a failure message shows the row actually written rather than a re-encoded
// struct that could hide a missing field.
func ledgerRowFor(t *testing.T, raw []byte, date, ticker string) string {
	t.Helper()
	var file struct {
		Dates map[string]map[string]json.RawMessage `json:"dates"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return "could not parse ledger: " + err.Error()
	}
	row, ok := file.Dates[date][ticker]
	if !ok {
		return "no ledger row for " + date + " " + ticker
	}
	return string(row)
}

// buildLargeLadderArchive builds a zip with one classic/gex_zero entry whose
// samples each carry a sizeable strike ladder, enough to push the gzipped fill
// bytes past a 1 MB per-day cap. The gex values change every sample so the
// delta encoding still stores every row.
func buildLargeLadderArchive(t *testing.T, ticker string, date time.Time, base int64, samples, strikes int) []byte {
	t.Helper()
	rows := make([]string, strikes)
	prefix := make([]byte, 0)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	name := fmt.Sprintf("%s/classic/gex_zero/%s_gex_zero.json.gz", ticker, date.Format("2006-01-02"))
	entry, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(entry)
	for i := 0; i < samples; i++ {
		for s := 0; s < strikes; s++ {
			// [strike, gex_vol, gex_oi]; gex_vol changes every sample so the
			// row is stored in each delta.
			rows[s] = fmt.Sprintf(`[%d,%d,%d]`, 5000+s, i, s)
		}
		prefix = append(prefix[:0], `{"timestamp":`...)
		prefix = append(prefix, fmt.Sprintf("%d", base+int64(i))...)
		prefix = append(prefix, `,"spot":6000,"zero_gamma":5990,"strikes":[`...)
		prefix = append(prefix, strings.Join(rows, ",")...)
		prefix = append(prefix, `]}`...)
		if _, err := gz.Write(append(prefix, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
