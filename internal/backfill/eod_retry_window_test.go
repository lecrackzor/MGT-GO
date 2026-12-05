package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// C1: the archive pass must keep retrying an unsettled session for as long as
// the server still serves that session's archive, not stop at 19:00 ET. The
// production failure was a ticker left unsettled at 20:57 ET that could never be
// retried and, by the next morning, had rolled off the archive.
//
// The old RunEODIfDue returned as soon as now.Hour() >= 19, so every case below
// that runs at or after 19:00 made no request at all. Each case asserts the pass
// asked for the session the server was serving at that moment.
func TestArchivePassRetriesPastNineteen(t *testing.T) {
	et := utils.GetMarketTimezone()
	tuesday := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	friday := time.Date(2026, 11, 13, 0, 0, 0, 0, et)

	cases := []struct {
		name    string
		now     time.Time
		served  time.Time // the session whose archive the server serves; zero = no pass
		comment string
	}{
		{
			name:    "same evening well after 19:00",
			now:     time.Date(2026, 11, 17, 20, 57, 0, 0, et),
			served:  tuesday,
			comment: "the production case: unsettled at 20:57 ET",
		},
		{
			name:    "just after the 19:00 cutoff",
			now:     time.Date(2026, 11, 17, 19, 1, 0, 0, et),
			served:  tuesday,
			comment: "one minute past the old cutoff",
		},
		{
			name:    "next morning before the next export",
			now:     time.Date(2026, 11, 18, 9, 0, 0, 0, et),
			served:  tuesday,
			comment: "an overnight retry still targets yesterday",
		},
		{
			name:    "Saturday still serves Friday",
			now:     time.Date(2026, 11, 14, 12, 0, 0, 0, et),
			served:  friday,
			comment: "Friday's window runs until Monday 17:00",
		},
		{
			name:    "Monday afternoon still serves Friday",
			now:     time.Date(2026, 11, 16, 12, 0, 0, 0, et),
			served:  friday,
			comment: "before Monday's export supersedes it",
		},
		{
			name:    "next trading day at the new export",
			now:     time.Date(2026, 11, 18, 17, 0, 0, 0, et),
			served:  time.Time{},
			comment: "the next session's export supersedes yesterday",
		},
		{
			name:    "publication-lag gap after Monday's window closed",
			now:     time.Date(2026, 11, 17, 17, 5, 0, 0, et),
			served:  time.Time{},
			comment: "Monday's archive ended at 17:00; Tuesday is not eligible until 17:15",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var archive []byte
			if !tc.served.IsZero() {
				open, _ := utils.MarketOpenCloseTimes(tc.served)
				archive = buildArchive(t, "SPX", "classic", "gex_zero", tc.served, open.Unix())
			}

			var requests int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt64(&requests, 1)
				w.Header().Set("Content-Disposition", `attachment; filename="SPX_`+tc.served.Format("2006-01-02")+`.zip"`)
				w.Header().Set("Content-Type", "application/zip")
				w.Write(archive)
			}))
			defer server.Close()

			settings := eodTestSettings(t, t.TempDir(), "SPX")
			client := api.NewClient("test-key", func(string, string) {})
			client.SetBaseURL(server.URL)
			defer client.Close()
			writer := database.NewDataWriter(settings, func(string, string) {})
			defer writer.Close()
			manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

			manager.RunEODIfDue(context.Background(), tc.now)

			if tc.served.IsZero() {
				if got := atomic.LoadInt64(&requests); got != 0 {
					t.Fatalf("%s: pass made %d archive request(s), want none", tc.comment, got)
				}
				return
			}
			if got := atomic.LoadInt64(&requests); got == 0 {
				t.Fatalf("%s: pass made no archive request; the session was never retried", tc.comment)
			}
			if _, ok := manager.state(settings).record(tc.served.Format("2006-01-02"), "SPX"); !ok {
				t.Fatalf("%s: %s was not settled by the retry", tc.comment, tc.served.Format("2006-01-02"))
			}
		})
	}
}

// A settled session must not be downloaded again: the extended window runs all
// night, so without a settled check the pass would re-scan every ticker every
// fifteen minutes until the next export.
func TestArchivePassSkipsAFullySettledSession(t *testing.T) {
	et := utils.GetMarketTimezone()
	session := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(session)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", session, open.Unix())

	var requests int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requests, 1)
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := eodTestSettings(t, t.TempDir(), "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	first := time.Date(2026, 11, 17, 20, 0, 0, 0, et)
	manager.RunEODIfDue(context.Background(), first)
	if atomic.LoadInt64(&requests) == 0 {
		t.Fatal("first attempt made no request")
	}

	// Later the same evening, well past the retry interval: the session is
	// settled, so no further download may happen.
	before := atomic.LoadInt64(&requests)
	manager.RunEODIfDue(context.Background(), first.Add(30*time.Minute))
	if after := atomic.LoadInt64(&requests); after != before {
		t.Fatalf("a settled session was downloaded again: requests %d -> %d", before, after)
	}
}

// The retry interval is enforced against the caller's clock. Two attempts inside
// fifteen minutes must collapse to one, and an attempt outside it must pass.
func TestMarkPassAtUsesTheCallersClock(t *testing.T) {
	manager := New(nil, nil, func() *config.Settings { return nil }, func(string, string) {})
	base := time.Date(2026, 11, 17, 20, 0, 0, 0, utils.GetMarketTimezone())

	if !manager.markPassAt("2026-11-17", base, 15*time.Minute) {
		t.Fatal("first attempt was refused")
	}
	if manager.markPassAt("2026-11-17", base.Add(10*time.Minute), 15*time.Minute) {
		t.Fatal("a second attempt inside the interval was allowed")
	}
	if !manager.markPassAt("2026-11-17", base.Add(16*time.Minute), 15*time.Minute) {
		t.Fatal("an attempt past the interval was refused")
	}
}

// C1: the shipped worker count. 16 regressed ~20% on 16 physical cores, so the
// archive pass default must stay 12 and must be what the pass actually uses.
func TestArchiveWorkerCountDefaultsToTwelve(t *testing.T) {
	if eodWorkers != 12 {
		t.Fatalf("eodWorkers = %d, want 12", eodWorkers)
	}
	if eodConcurrency != eodWorkers {
		t.Fatalf("eodConcurrency = %d, want the default %d; production leaves it at eodWorkers", eodConcurrency, eodWorkers)
	}
}
