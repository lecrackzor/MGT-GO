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

func TestPermanentProfileStoreErrorClassification(t *testing.T) {
	for _, msg := range []string{
		"file is not a database",
		"database disk image is malformed",
		"file is encrypted or is not a database",
	} {
		if !permanentProfileStoreError(errString(msg)) {
			t.Errorf("%q should be classified permanent", msg)
		}
	}
	for _, msg := range []string{
		"database is locked (5) (SQLITE_BUSY)",
		"context deadline exceeded",
		"no such column: payload",
		"disk I/O error",
	} {
		if permanentProfileStoreError(errString(msg)) {
			t.Errorf("%q should stay retryable", msg)
		}
	}
	if permanentProfileStoreError(nil) {
		t.Fatal("nil error must not be permanent")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// A transient ladder-store failure (FillLadderBytes cannot read the profile
// store even though its coverage query works) must not settle the day complete
// with ladders skipped; the scalar rows stay and the next pass retries.
func TestEODTransientLadderStoreFailureLeavesDayUnsettled(t *testing.T) {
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
	seed, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE endpoint_profile (endpoint TEXT, timestamp REAL)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE endpoint_profile_fill2 (x INTEGER)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	seed.Close()

	report := manager.RunEOD(context.Background(), date)
	if report.Failed != 1 {
		t.Fatalf("failed = %d, want 1 for a transient ladder-store failure", report.Failed)
	}
	if report.Scalars != 10 || report.Ladders != 0 {
		t.Fatalf("scalars=%d ladders=%d, want 10/0", report.Scalars, report.Ladders)
	}
	rec, ok := manager.state(settings).record("2026-11-17", "SPX")
	if !ok || rec.settled() {
		t.Fatalf("record = %+v settled=%v, want unsettled", rec, ok)
	}
	if !strings.Contains(rec.LastError, "ladder recovery incomplete") || rec.Attempts != 1 {
		t.Fatalf("record = %+v, want Attempts=1 with ladder failure text", rec)
	}

	// Drop the broken profile store; the retry can now rebuild it with ladders.
	for _, p := range []string{profilePath, profilePath + "-wal", profilePath + "-shm"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	retry := manager.RunEOD(context.Background(), date)
	if retry.Failed != 0 || retry.LastError != "" {
		t.Fatalf("retry failed=%d lastError=%q, want clean", retry.Failed, retry.LastError)
	}
	if retry.Ladders == 0 {
		t.Fatalf("retry recovered no ladders: %+v", retry)
	}
	rec, ok = manager.state(settings).record("2026-11-17", "SPX")
	if !ok || !rec.settled() || rec.Ladders == 0 {
		t.Fatalf("after retry record = %+v settled=%v, want settled with ladders", rec, ok)
	}
}
