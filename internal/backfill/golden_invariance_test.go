package backfill

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// legacyFillRowDigestInput reproduces what digestFillRows hashed before the fix:
// the raw gzip blob and its stored length. The invariance test uses it to show
// that the old digest moves when only the compression level changes, while the
// new one does not.
func legacyFillRowDigestInput(ts float64, endpoint string, chain int64, payload []byte) []byte {
	buf := []byte(fmt.Sprintf("%v|%s|%d|%d:", ts, endpoint, chain, len(payload)))
	buf = append(buf, payload...)
	return append(buf, '\n')
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestFillGoldenDigestIsCompressionInvariant proves the golden digest pins the
// decompressed JSON, not the gzip framing. It runs the real recovery pipeline to
// get a genuinely stored payload, decompresses it, re-gzips the same JSON at a
// different compression level, and computes both the old (gzip-bytes) and new
// (decompressed-bytes) digest over the original and re-gzipped blobs. The old
// digest must change with the compression level; the new one must not.
func TestFillGoldenDigestIsCompressionInvariant(t *testing.T) {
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

	if got := manager.recoverTickerEOD(context.Background(), settings, store, "NDX", date); got.err != nil {
		t.Fatalf("recoverTickerEOD: %v", got.err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	fillPath := database.ProfileDBPath(database.DBPath(dir, "NDX", date, nil, "backfill"))
	db, err := sql.Open("sqlite", "file:"+fillPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var ts float64
	var endpoint string
	var chain int64
	var payload []byte
	if err := db.QueryRow(`SELECT timestamp, endpoint, chain, payload FROM endpoint_profile_fill2 ORDER BY timestamp, endpoint LIMIT 1`).Scan(&ts, &endpoint, &chain, &payload); err != nil {
		t.Fatalf("read a stored fill row: %v", err)
	}

	jsonBytes, err := database.DecompressFillPayload(payload)
	if err != nil {
		t.Fatalf("decompress stored payload: %v", err)
	}

	// Re-gzip the identical JSON at a different level. The writer uses the
	// default level, so BestCompression should produce a different blob.
	var rezipped bytes.Buffer
	zw, err := gzip.NewWriterLevel(&rezipped, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(jsonBytes); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	regz := rezipped.Bytes()
	if bytes.Equal(regz, payload) {
		t.Fatalf("re-gzipped payload is byte-identical to the stored one; pick a different level to exercise invariance")
	}
	// The re-gzip must decode back to the same JSON, or the comparison is void.
	roundTrip, err := database.DecompressFillPayload(regz)
	if err != nil {
		t.Fatalf("decompress re-gzipped payload: %v", err)
	}
	if !bytes.Equal(roundTrip, jsonBytes) {
		t.Fatalf("re-gzipped payload does not decode to the original JSON")
	}

	oldOriginal := sha256Hex(legacyFillRowDigestInput(ts, endpoint, chain, payload))
	oldRegz := sha256Hex(legacyFillRowDigestInput(ts, endpoint, chain, regz))
	newOriginal := sha256Hex(fillRowDigestInput(t, ts, endpoint, chain, payload))
	newRegz := sha256Hex(fillRowDigestInput(t, ts, endpoint, chain, regz))

	t.Logf("row ts=%v endpoint=%s chain=%d: stored gzip=%dB, decompressed JSON=%dB, re-gzip(level 9)=%dB",
		ts, endpoint, chain, len(payload), len(jsonBytes), len(regz))
	t.Logf("OLD digest (gzip bytes):    original=%s re-gzip=%s", oldOriginal, oldRegz)
	t.Logf("NEW digest (JSON content):  original=%s re-gzip=%s", newOriginal, newRegz)

	if oldOriginal == oldRegz {
		t.Fatalf("old gzip-bytes digest did not change with compression level: %s", oldOriginal)
	}
	if newOriginal != newRegz {
		t.Fatalf("new content digest changed with compression level: %s vs %s", newOriginal, newRegz)
	}
}
