package backfill

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A failure to read live profile coverage on a usable profile store (for
// example a transient SQLITE_BUSY) disables ladder writes for the attempt, but
// the scalar rows recovered must not settle the day complete: the archive only
// serves the latest session, so ladders skipped here would be lost for good.
// The day stays unsettled and the next pass retries and recovers the ladders.
func TestEODTransientCoverageFailureLeavesDayUnsettled(t *testing.T) {
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	defer server.Close()

	manager, settings := newEODTestManager(t, t.TempDir(), server.URL, "SPX")
	profilePath := database.ProfileDBPath(database.DBPath(settings.DataDirectory, "SPX", date, nil, "backfill"))
	if err := os.MkdirAll(filepath.Dir(profilePath), 0700); err != nil {
		t.Fatal(err)
	}
	// Valid SQLite file whose coverage table has the wrong schema: the coverage
	// read errors with "no such column", while FillLadderBytes still succeeds
	// (the fill tables are missing and skipped), so the store counts as usable.
	seed, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE endpoint_profile (x INTEGER)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	seed.Close()

	report := manager.RunEOD(context.Background(), date)
	if report.Failed != 1 {
		t.Fatalf("failed = %d, want 1 (coverage failure is this ticker's attempt)", report.Failed)
	}
	if report.Scalars != 10 {
		t.Fatalf("scalars = %d, want 10 recovered even when coverage failed", report.Scalars)
	}
	if report.Ladders != 0 {
		t.Fatalf("ladders = %d, want 0 in the coverage-failed attempt", report.Ladders)
	}
	rec, ok := manager.state(settings).record("2026-11-17", "SPX")
	if !ok || rec.settled() {
		t.Fatalf("ledger record = %+v settled=%v, want an unsettled record", rec, ok)
	}
	if rec.Attempts != 1 || !strings.Contains(rec.LastError, "live profile coverage") {
		t.Fatalf("ledger record = %+v, want Attempts=1 with the coverage error", rec)
	}

	db, err := sql.Open("sqlite", database.DBPath(settings.DataDirectory, "SPX", date, nil, "backfill"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 10 {
		t.Fatalf("chart rows = %d, want 10 scalars kept as partial progress", rows)
	}

	// Once the coverage table is readable again, the retry recovers the ladders
	// and settles the day.
	fix, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fix.Exec(`DROP TABLE endpoint_profile`); err != nil {
		fix.Close()
		t.Fatal(err)
	}
	fix.Close()

	retry := manager.RunEOD(context.Background(), date)
	if retry.Failed != 0 || retry.LastError != "" {
		t.Fatalf("retry failed=%d lastError=%q, want a clean retry", retry.Failed, retry.LastError)
	}
	if retry.Ladders == 0 {
		t.Fatalf("retry recovered no ladders; report = %+v", retry)
	}
	rec, ok = manager.state(settings).record("2026-11-17", "SPX")
	if !ok || !rec.settled() || rec.Ladders == 0 {
		t.Fatalf("after retry record = %+v settled=%v, want settled with ladders", rec, ok)
	}
}
