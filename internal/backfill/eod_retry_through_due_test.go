package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// ledgerSettled reports whether the ledger treats this ticker-day as settled,
// i.e. a later pass may stop retrying it. It deliberately tests "settled", not
// "a record exists".
//
// Before the incomplete-marker change (mgt/r04-incomplete-marker) only a
// recovered, capped or permanently-skipped day had a record, so existence meant
// settled. That change also writes an attempt record for a day that is still
// failing, so existence alone stops meaning settled. The change derives the same
// answer as record.settled() / status() != statusUnsettled.
//
// This helper recomputes that from fields that exist both before and after the
// change, so it compiles unchanged on either branch: a settled day is one that
// recovered rows (Scalars/Ladders), hit the per-day cap, or was skipped as
// archive-moved-past. An attempt-only record of a failing day has none of those
// and is therefore not settled.
func ledgerSettled(store *stateStore, date, ticker string) (record, bool) {
	rec, ok := store.record(date, ticker)
	if !ok {
		return record{}, false
	}
	if rec.Skipped || rec.Capped || rec.Scalars > 0 || rec.Ladders > 0 {
		return rec, true
	}
	return rec, false
}

// newEODTestManager wires a manager against serverURL with one enabled ticker
// set, so every test below drives the real RunEODIfDue path.
func newEODTestManager(t *testing.T, dir, serverURL string, tickers ...string) (*Manager, *config.Settings) {
	t.Helper()
	settings := eodTestSettings(t, dir, tickers...)
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(serverURL)
	t.Cleanup(func() { client.Close() })
	writer := database.NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { writer.Close() })
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	return manager, settings
}

// R05 (1): the fifteen-minute retry interval must stop a repeat request through
// RunEODIfDue, not merely through markPassAt. TestMarkPassAtUsesTheCallersClock
// calls markPassAt directly, so deleting the throttle check at manager.go:512
// leaves that test green: RunEODIfDue would call RunEOD on every pass and no test
// would notice. Here the day never settles (every archive request is a 503), so
// nothing else can short-circuit the second pass; only the throttle can.
func TestRunEODIfDueThrottlesARepeatRequest(t *testing.T) {
	et := utils.GetMarketTimezone()

	var requests int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requests, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	manager, _ := newEODTestManager(t, t.TempDir(), server.URL, "SPX")

	first := time.Date(2026, 11, 17, 20, 0, 0, 0, et)
	manager.RunEODIfDue(context.Background(), first)
	if got := atomic.LoadInt64(&requests); got != 1 {
		t.Fatalf("first pass made %d archive request(s), want 1", got)
	}

	// Ten minutes later, well inside the fifteen-minute interval and with the
	// day still open, the pass must not request the archive again.
	manager.RunEODIfDue(context.Background(), first.Add(10*time.Minute))
	if got := atomic.LoadInt64(&requests); got != 1 {
		t.Fatalf("two passes inside fifteen minutes made %d archive request(s) in total, want 1: the legacy throttle at manager.go:512 did not stop the repeat request", got)
	}
}

// R05 (2): a day that cannot settle must keep the retry machinery honest. Every
// existing case serves a valid archive that settles on the first try, so nothing
// exercises the four return paths in recoverTickerEOD that leave a day open. Each
// subtest drives one of them through RunEODIfDue and asserts:
//
//	(a) the day is not settled after a failure, so a later pass still attempts it;
//	(b) the fifteen-minute throttle still applies between failures (no tight loop);
//	(c) once the server serves a valid archive the day does settle, and no further
//	    request happens — the retry path leads somewhere instead of spinning.
func TestRunEODIfDueRetriesADayThatNeverSettles(t *testing.T) {
	et := utils.GetMarketTimezone()
	session := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(session)
	valid := buildArchive(t, "SPX", "classic", "gex_zero", session, open.Unix())
	emptyArchive := buildEmptyArchive(t, "SPX", "classic", "gex_zero", session)

	cases := []struct {
		name string
		// fail writes the response for one failing pass.
		fail    func(w http.ResponseWriter)
		comment string
	}{
		{
			name: "client error",
			fail: func(w http.ResponseWriter) {
				// manager.go:1104-1107: a transient status is retried, not settled.
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			comment: "a 503 leaves the day open",
		},
		{
			name: "missing archive date",
			fail: func(w http.ResponseWriter) {
				// manager.go:1109-1113: no Content-Disposition date means the pass
				// cannot prove the archive is for this session.
				w.Header().Set("Content-Type", "application/zip")
				w.Write(valid)
			},
			comment: "an archive with no date leaves the day open",
		},
		{
			name: "not published yet",
			fail: func(w http.ResponseWriter) {
				// manager.go:1119-1121: the server still serves an older session.
				w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-16.zip"`)
				w.Header().Set("Content-Type", "application/zip")
				w.Write(valid)
			},
			comment: "an archive that still serves an earlier session leaves the day open",
		},
		{
			name: "recovered zero rows",
			fail: func(w http.ResponseWriter) {
				// manager.go:1143-1148: a download that recovered nothing is a
				// silent parse failure, not a completed day.
				w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
				w.Header().Set("Content-Type", "application/zip")
				w.Write(emptyArchive)
			},
			comment: "an empty recovery leaves the day open",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			failing := true
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				failingNow := failing
				mu.Unlock()
				if failingNow {
					tc.fail(w)
					return
				}
				w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
				w.Header().Set("Content-Type", "application/zip")
				w.Write(valid)
			}))
			defer server.Close()

			manager, settings := newEODTestManager(t, t.TempDir(), server.URL, "SPX")
			store := manager.state(settings)
			now := time.Date(2026, 11, 17, 20, 0, 0, 0, et)

			count := func() int {
				mu.Lock()
				defer mu.Unlock()
				return requests
			}
			settled := func() (record, bool) { return ledgerSettled(store, "2026-11-17", "SPX") }

			// (a) the first failure leaves the day open: not settled, so a later
			// pass still attempts it. A record may exist as attempt evidence, but
			// it must not read as settled.
			manager.RunEODIfDue(context.Background(), now)
			if got := count(); got != 1 {
				t.Fatalf("%s: first pass made %d archive request(s), want 1", tc.comment, got)
			}
			if _, ok := settled(); ok {
				t.Fatalf("%s: the ledger settled the day after a failed download", tc.comment)
			}

			// (b) a pass inside the interval makes no request.
			manager.RunEODIfDue(context.Background(), now.Add(10*time.Minute))
			if got := count(); got != 1 {
				t.Fatalf("%s: a pass inside fifteen minutes made %d request(s) in total, want 1: a failing day became a tight retry loop", tc.comment, got)
			}

			// (a) again, past the interval: the day is still open, so the pass
			// attempts it again.
			manager.RunEODIfDue(context.Background(), now.Add(16*time.Minute))
			if got := count(); got != 2 {
				t.Fatalf("%s: a pass past the interval made %d request(s) in total, want 2: an open day was not retried", tc.comment, got)
			}
			if _, ok := settled(); ok {
				t.Fatalf("%s: the ledger settled the day after a second failed download", tc.comment)
			}

			// (c) the server starts serving the right archive: the day settles.
			mu.Lock()
			failing = false
			mu.Unlock()
			manager.RunEODIfDue(context.Background(), now.Add(40*time.Minute))
			if got := count(); got != 3 {
				t.Fatalf("%s: the recovering pass made %d request(s) in total, want 3", tc.comment, got)
			}
			rec, ok := settled()
			if !ok {
				t.Fatalf("%s: a valid archive did not settle the day; the retry path leads nowhere", tc.comment)
			}
			if rec.Skipped {
				t.Fatalf("%s: the day settled as skipped, not recovered: %+v", tc.comment, rec)
			}

			// (c) a settled day is not downloaded again.
			manager.RunEODIfDue(context.Background(), now.Add(70*time.Minute))
			if got := count(); got != 3 {
				t.Fatalf("%s: a settled day was requested again: %d request(s) in total, want 3", tc.comment, got)
			}
		})
	}
}

// R05 (3): the abandonment producer at manager.go:1122-1125. When the archive has
// moved past the session (got.After(want)), the pass cannot recover the day
// without a Quant key, so it records the ticker-day as permanently skipped and
// stops. An abandoned day must not burn a request on every pass forever, and the
// operator must be able to tell a skipped day from a recovered one in the ledger.
func TestRunEODIfDueRecordsArchiveMovedPastTheSession(t *testing.T) {
	et := utils.GetMarketTimezone()
	later := time.Date(2026, 11, 18, 0, 0, 0, 0, et)
	laterOpen, _ := utils.MarketOpenCloseTimes(later)
	ahead := buildArchive(t, "SPX", "classic", "gex_zero", later, laterOpen.Unix())

	var requests int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requests, 1)
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-18.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(ahead)
	}))
	defer server.Close()

	manager, settings := newEODTestManager(t, t.TempDir(), server.URL, "SPX")
	store := manager.state(settings)

	now := time.Date(2026, 11, 17, 20, 0, 0, 0, et)
	manager.RunEODIfDue(context.Background(), now)
	if got := atomic.LoadInt64(&requests); got != 1 {
		t.Fatalf("first pass made %d archive request(s), want 1", got)
	}

	rec, ok := store.record("2026-11-17", "SPX")
	if !ok {
		t.Fatal("an archive that moved past the session left no ledger record")
	}
	if !rec.Skipped {
		t.Fatalf("record = %+v, want Skipped true: a moved-past day must be distinguishable from a recovered one", rec)
	}
	if rec.Reason != "archive moved past this session" {
		t.Fatalf("reason = %q, want %q", rec.Reason, "archive moved past this session")
	}
	if rec.ArchiveDate != "2026-11-18" {
		t.Fatalf("archive date = %q, want the served session 2026-11-18", rec.ArchiveDate)
	}

	// Past the fifteen-minute interval, so the throttle is not what stops the
	// second pass: the skip record itself must.
	manager.RunEODIfDue(context.Background(), now.Add(30*time.Minute))
	if got := atomic.LoadInt64(&requests); got != 1 {
		t.Fatalf("an abandoned day burned a second request: %d total, want 1", got)
	}
}
