package backfill

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// Golden digests of everything recoverTickerEOD writes for the real NDX
// 2026-12-04 archive fixture: every chart row and every fill row (timestamp,
// endpoint, chain, gzip payload). They were captured before the ladder build was
// moved below the coverage/cadence checks; the test exists to prove the
// reordering changed only when the payload is computed, not what is kept.
//
// wantFillDigest was re-captured when recovery became write-through: ladders are
// now flushed in per-endpoint chunks of ProfileFillChunkRows, so their chain ids
// (derived from each batch's timestamps) and keyframe positions differ from the
// one full-day batch. The ladders themselves are identical, row for row and
// strike for strike; TestFlushedFillsEqualBufferedFills proves that equivalence
// directly, so this digest still pins the content while allowing the encoding
// to change with the chunk size.
//
// The fill digest is taken over the decompressed payload and its decompressed
// length. It used to hash the stored gzip blob, whose framing compress/flate
// does not keep byte-stable across Go releases, so the constant moved between
// the CI's pinned Go and a newer local toolchain for no content reason.
const (
	wantChartDigest = "a4034ba9145022eca26dcc5c055265fdbf22082a4f159dfd6040e8d3113571b0"
	// Re-captured after covered() was fixed to recognize an exact live
	// timestamp: the old search checked only the previous live timestamp, so
	// two ladders whose timestamps already existed live were written again.
	wantFillDigest = "255a2a29c02bff4a6b26e308c3f703822a03a9b3c20c0930f9073a6ae62ba350"
	wantChartRows  = 1200
	wantFillRows   = 199
)

// TestEODRecoveryGoldenOutput pins the exact output of the per-ticker archive
// pipeline. The fixture is the real vendor archive entry for NDX classic/gex_zero
// on 2026-12-04, trimmed to the first 1200 one-second samples. A seeded live
// delta chain makes covered() skip some samples too, so both the coverage and
// the cadence pre-filters are exercised.
func TestEODRecoveryGoldenOutput(t *testing.T) {
	archive, err := os.ReadFile(filepath.Join("testdata", "ndx_2026-12-04_classic_gex_zero.zip"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	date := eodFixtureDate()

	dir := filepath.Join(t.TempDir(), "Tickers")
	settings := &config.Settings{
		DataDirectory:        dir,
		APISubscriptionTiers: []string{"classic", "state"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		TickerConfigs:        map[string]config.TickerConfig{"NDX": {CollectionEnabled: true}},
	}

	// Seed a live delta chain so some archive timestamps are already covered.
	seedLiveLadderTimestamps(t, settings, date, "classic_zero", fixtureBase, 1200, 12)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="NDX_2026-12-04.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(srv.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	store := newStateStore(filepath.Join(dir, "eod-state.json"))

	got := manager.recoverTickerEOD(context.Background(), settings, store, "NDX", date)
	if got.err != nil {
		t.Fatalf("recoverTickerEOD: %v", got.err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	chartPath := database.DBPath(dir, "NDX", date, nil, "backfill")
	fillPath := database.ProfileDBPath(chartPath)

	chartDigest, chartRows := digestChartRows(t, chartPath)
	fillDigest, fillRows := digestFillRows(t, fillPath)
	t.Logf("chart digest=%s rows=%d", chartDigest, chartRows)
	t.Logf("fill  digest=%s rows=%d", fillDigest, fillRows)

	if chartRows != wantChartRows || chartDigest != wantChartDigest {
		t.Fatalf("chart output = %s (%d rows), want %s (%d rows)", chartDigest, chartRows, wantChartDigest, wantChartRows)
	}
	if fillRows != wantFillRows || fillDigest != wantFillDigest {
		t.Fatalf("fill output = %s (%d rows), want %s (%d rows)", fillDigest, fillRows, wantFillDigest, wantFillRows)
	}
}

// fixtureBase is the first timestamp in the committed archive fixture.
const fixtureBase = 1796394616.0

// seedLiveLadderTimestamps creates the live delta chain the pipeline consults
// for coverage, with one ladder every step seconds across the fixture window.
func seedLiveLadderTimestamps(t *testing.T, settings *config.Settings, date time.Time, endpoint string, base float64, span, step int) {
	t.Helper()
	chartPath := database.DBPath(settings.DataDirectory, "NDX", date, nil, "backfill")
	profilePath := database.ProfileDBPath(chartPath)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (timestamp REAL NOT NULL, endpoint TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < span; i += step {
		if _, err := db.Exec(`INSERT INTO endpoint_profile (timestamp, endpoint) VALUES (?, ?)`, base+float64(i), endpoint); err != nil {
			t.Fatal(err)
		}
	}
}

// digestChartRows canonicalises every chart row: columns are sorted by name,
// rows by timestamp, so map iteration order can never affect the digest.
func digestChartRows(t *testing.T, path string) (string, int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT * FROM ticker_data ORDER BY timestamp`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	names := append([]string(nil), columns...)
	sort.Strings(names)
	index := make(map[string]int, len(columns))
	for i, name := range columns {
		index[name] = i
	}

	h := sha256.New()
	count := 0
	for rows.Next() {
		values := make([]interface{}, len(columns))
		ptrs := make([]interface{}, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			fmt.Fprintf(h, "%s=%T:%v\x00", name, values[index[name]], values[index[name]])
		}
		h.Write([]byte{'\n'})
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil)), count
}

// digestFillRows hashes every fill row in write order. The stored payload is
// gzip-framed, and compress/flate is not byte-stable across Go versions, so the
// digest is taken over the decompressed JSON and its decompressed length: the
// content the golden pins, not the encoder's framing.
func digestFillRows(t *testing.T, path string) (string, int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT timestamp, endpoint, chain, payload FROM endpoint_profile_fill2 ORDER BY timestamp, endpoint`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	h := sha256.New()
	count := 0
	for rows.Next() {
		var ts float64
		var endpoint string
		var chain int64
		var payload []byte
		if err := rows.Scan(&ts, &endpoint, &chain, &payload); err != nil {
			t.Fatal(err)
		}
		h.Write(fillRowDigestInput(t, ts, endpoint, chain, payload))
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil)), count
}

// fillRowDigestInput is the bytes one fill row contributes to the golden digest:
// its identity fields, the decompressed JSON length, and the decompressed JSON.
// It is the production path, shared with the compression-invariance test so that
// test cannot drift from what the golden actually hashes.
func fillRowDigestInput(t *testing.T, ts float64, endpoint string, chain int64, payload []byte) []byte {
	t.Helper()
	jsonBytes, err := database.DecompressFillPayload(payload)
	if err != nil {
		t.Fatalf("decompress fill payload (%v %s): %v", ts, endpoint, err)
	}
	buf := []byte(fmt.Sprintf("%v|%s|%d|%d:", ts, endpoint, chain, len(jsonBytes)))
	buf = append(buf, jsonBytes...)
	return append(buf, '\n')
}
