package backfill

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A corrupt sibling profile database must not discard chart scalars from the
// archive. Ladder writes are disabled for the day; the chart rows still land.
func TestEODCorruptProfileStoreStillRecoversScalars(t *testing.T) {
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
	if err := os.WriteFile(profilePath, []byte("not a sqlite database"), 0600); err != nil {
		t.Fatal(err)
	}

	report := manager.RunEOD(context.Background(), date)
	if report.LastError != "" {
		t.Fatalf("pass error: %s", report.LastError)
	}
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0", report.Failed)
	}
	if report.Scalars != 10 {
		t.Fatalf("scalars = %d, want 10 despite corrupt profile store", report.Scalars)
	}
	if report.Ladders != 0 {
		t.Fatalf("ladders = %d, want 0 with profile store disabled", report.Ladders)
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
		t.Fatalf("chart rows = %d, want 10", rows)
	}
	rec, ok := manager.state(settings).record("2026-11-17", "SPX")
	if !ok || !rec.settled() || rec.Scalars != 10 {
		t.Fatalf("ledger record = %+v settled=%v, want settled with 10 scalars", rec, ok)
	}
}
