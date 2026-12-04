package backfill

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A session is recovered once. A second pass must write nothing, so a nightly
// retry cannot duplicate rows or burn requests.
func TestEODPassIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	base := open.Unix()

	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, base)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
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
		EODMaxLadderMB:       200,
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
	if first.LastError != "" {
		t.Fatalf("pass error: %s", first.LastError)
	}
	if first.Scalars != 10 || first.Ladders != 10 {
		t.Fatalf("first pass scalars=%d ladders=%d, want 10 each", first.Scalars, first.Ladders)
	}

	chartPath := database.DBPath(settings.DataDirectory, "SPX", date, nil, "backfill")
	chartDB, err := sql.Open("sqlite", chartPath)
	if err != nil {
		t.Fatal(err)
	}
	defer chartDB.Close()
	var rows int
	if err := chartDB.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 10 {
		t.Fatalf("chart rows = %d", rows)
	}
	var spot sql.NullFloat64
	if err := chartDB.QueryRow(`SELECT spot FROM ticker_data WHERE timestamp = ?`, float64(base)).Scan(&spot); err != nil {
		t.Fatal(err)
	}
	if !spot.Valid || spot.Float64 != 6000 {
		t.Fatalf("recovered spot = %+v", spot)
	}

	fillDB, err := sql.Open("sqlite", database.ProfileDBPath(chartPath))
	if err != nil {
		t.Fatal(err)
	}
	defer fillDB.Close()
	var ladders int
	if err := fillDB.QueryRow(`SELECT count(*) FROM endpoint_profile_fill2 WHERE endpoint = 'classic_zero'`).Scan(&ladders); err != nil {
		t.Fatal(err)
	}
	if ladders != 10 {
		t.Fatalf("filled ladders = %d", ladders)
	}
	// M1: the v1.3.0-compatible table holds full ladders only, and at least the
	// chain's keyframe is mirrored there.
	var legacy int
	if err := fillDB.QueryRow(`SELECT count(*) FROM endpoint_profile_fill WHERE endpoint = 'classic_zero'`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	if legacy < 1 || legacy >= 10 {
		t.Fatalf("legacy mirror rows = %d, want 1..9 full ladders", legacy)
	}
	var live int
	if err := fillDB.QueryRow(`SELECT count(*) FROM endpoint_profile`).Scan(&live); err != nil && !strings.Contains(err.Error(), "no such table") {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("recovery wrote %d rows into the live delta chain", live)
	}

	second := manager.RunEOD(context.Background(), date)
	if second.Scalars != 0 || second.Ladders != 0 {
		t.Fatalf("second pass wrote scalars=%d ladders=%d, want 0", second.Scalars, second.Ladders)
	}
}

// A filled ladder must be readable through the normal profile path without
// touching the live chain.
func TestFilledLadderIsServed(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	base := float64(open.Unix()) + 60

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		CollectAllEndpoints:  true,
		ProfileSampleSeconds: 5,
	}
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	payload := []byte(`{"strikes":[[6000,11,0,[1,2,3,4,5]]]}`)
	if _, err := writer.WriteFillLadders("SPX", date, []database.LadderFill{{
		Timestamp: base,
		Endpoint:  "classic_zero",
		Payload:   payload,
	}}, 0); err != nil {
		t.Fatal(err)
	}

	loader := database.NewDataLoader(settings, func(string, string) {})
	defer loader.Close()
	snap, err := loader.LoadProfile("SPX", date, &base, []string{"classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	body := string(snap.Profiles["classic_zero"])
	if !bytes.Contains([]byte(body), []byte(`[6000,11,0`)) {
		t.Fatalf("filled ladder = %s", body)
	}
	if snap.Timestamp != base {
		t.Fatalf("snapshot timestamp = %v, want %v", snap.Timestamp, base)
	}
}

func TestMissingRangesIgnoresShortGaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPX.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	for _, ts := range []float64{1000, 1001, 1101, 1999} {
		if _, err := db.Exec(`INSERT INTO ticker_data (timestamp) VALUES (?)`, ts); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	gaps, err := missingRanges(path, 1000, 2000, 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 2 {
		t.Fatalf("gaps = %+v", gaps)
	}
	if gaps[0].start != 1002 || gaps[0].end != 1100 {
		t.Fatalf("first gap = %+v", gaps[0])
	}
	if gaps[1].start != 1102 || gaps[1].end != 1998 {
		t.Fatalf("second gap = %+v", gaps[1])
	}

	whole, err := missingRanges(filepath.Join(t.TempDir(), "ABSENT.db"), 1000, 2000, 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(whole) != 1 || whole[0].start != 1000 || whole[0].end != 2000 {
		t.Fatalf("missing file gaps = %+v", whole)
	}
}

// buildArchive builds the gzipped JSON entries the real archive holds.
func buildArchive(t *testing.T, ticker, pkg, category string, date time.Time, base int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	name := fmt.Sprintf("%s/%s/%s/%s_%s.json.gz", ticker, pkg, category, date.Format("2006-01-02"), category)
	entry, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(entry)
	for i := int64(0); i < 10; i++ {
		sample := map[string]interface{}{
			"timestamp":  float64(base + i),
			"spot":       6000.0 + float64(i),
			"zero_gamma": 5990.0,
			"strikes":    json.RawMessage(`[[6000,11,0,[1,2,3,4,5]],[6010,` + fmt.Sprint(i) + `,0,[1,2,3,4,5]]]`),
		}
		line, err := json.Marshal(sample)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gz.Write(append(line, '\n')); err != nil {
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

// buildEmptyArchive builds a zip whose classic entry carries samples the
// decoder skips: every payload lacks a timestamp key, so the pass recovers
// nothing. That is the silent-parse-failure shape.
func buildEmptyArchive(t *testing.T, ticker, pkg, category string, date time.Time) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	name := fmt.Sprintf("%s/%s/%s/%s_%s.json.gz", ticker, pkg, category, date.Format("2006-01-02"), category)
	entry, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(entry)
	for i := int64(0); i < 10; i++ {
		// "time" is not "timestamp": decodeHistorySample skips the line.
		line := fmt.Sprintf(`{"time":%d,"spot":6000.0,"zero_gamma":5990.0}`, i)
		if _, err := gz.Write([]byte(line + "\n")); err != nil {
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

// MGT-006: a pass that recovered zero rows must not settle the day. The next
// pass has to run again instead of trusting a record that says "done".
func TestEODEmptyRecoveryDoesNotSettle(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	archive := buildEmptyArchive(t, "SPX", "classic", "gex_zero", date)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		requests++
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
		EODMaxLadderMB:       200,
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
	if first.Scalars != 0 || first.Ladders != 0 {
		t.Fatalf("empty archive recovered scalars=%d ladders=%d", first.Scalars, first.Ladders)
	}
	if first.LastError == "" {
		t.Fatal("empty recovery reported no error; a settle with zero rows is silent loss")
	}

	store := manager.state(settings)
	if _, ok := store.record("2026-11-17", "SPX"); ok {
		t.Fatal("ledger settled a day that recovered nothing")
	}

	// A second pass must ask the archive again, because the day is still open.
	before := requests
	second := manager.RunEOD(context.Background(), date)
	if requests == before {
		t.Fatalf("second pass made no archive request; the day was treated as settled (last error: %s)", second.LastError)
	}
}

// MGT-007: without a Content-Disposition date the pass cannot prove the archive
// is for the requested session. It must error and leave the day unsettled.
func TestEODMissingArchiveDateDoesNotSettle(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", date, open.Unix())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		// No Content-Disposition: the archive date is unknown.
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		ProfileSampleSeconds: 1,
		TickerConfigs:        map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	report := manager.RunEOD(context.Background(), date)
	if report.LastError == "" {
		t.Fatal("missing archive date reported no error")
	}
	if !strings.Contains(report.LastError, "archive date unknown") {
		t.Fatalf("last error = %q, want an archive-date-unknown error", report.LastError)
	}
	if _, ok := manager.state(settings).record("2026-11-17", "SPX"); ok {
		t.Fatal("ledger settled a day with no known archive date")
	}
}

// The ledger lives next to the day folders and survives a restart.
func TestStateStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	store := newStateStore(path)
	store.set("2026-11-17", "SPX", record{Source: "eod", ArchiveDate: "2026-11-17", Scalars: 3, Ladders: 2, At: time.Now()})

	reloaded := newStateStore(path)
	got, ok := reloaded.record("2026-11-17", "SPX")
	if !ok || got.Scalars != 3 || got.Ladders != 2 {
		t.Fatalf("record = %+v ok=%v", got, ok)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// The archive visits classic and state files for the same timestamp. The state
// model reports zero_gamma as 0, so a plain merge would let state erase the
// classic value. Recovery must keep the classic (lower-rank) value.
func TestArchiveStateDoesNotOverwriteClassicZeroGamma(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	base := open.Unix()

	archive := buildTwoCategoryArchive(t, date, base,
		archiveEntry{"classic", "gex_zero", 342.5},
		archiveEntry{"state", "gex_zero", 0.0},
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hist/eod/SPX" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic", "state"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		ProfileSampleSeconds: 1,
		TickerConfigs:        map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	report := manager.RunEOD(context.Background(), date)
	if report.LastError != "" {
		t.Fatalf("pass error: %s", report.LastError)
	}

	chartPath := database.DBPath(settings.DataDirectory, "SPX", date, nil, "backfill")
	db, err := sql.Open("sqlite", chartPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var zg float64
	if err := db.QueryRow(`SELECT zero_gamma FROM ticker_data WHERE timestamp = ?`, float64(base)).Scan(&zg); err != nil {
		t.Fatal(err)
	}
	if zg != 342.5 {
		t.Fatalf("zero_gamma = %v, want 342.5 (state's 0 must not overwrite classic)", zg)
	}
}

// D5: recovery must share the live ownership rule. With classic+state tiers,
// zero_gamma is owned by classic_zero; state_zero's value must not fill the
// classic column, even when classic supplied nothing at that timestamp.
func TestMergeScalarsDropsNonOwnerValue(t *testing.T) {
	rows := map[float64]map[string]interface{}{}
	ranks := map[float64]map[string]int{}
	const ts = 1000.0
	// Only state_zero reports a value at this timestamp.
	mergeScalars(rows, ranks, ts, "state_zero", map[string]interface{}{"zero_gamma": 7100.0}, []string{"classic", "state"})

	if v, ok := rows[ts]["zero_gamma"]; ok {
		t.Fatalf("zero_gamma = %v, want unset: state_zero is not the classic owner", v)
	}
}

// D5: the owner still writes, and a field with no fixed owner is kept from
// either endpoint. This proves the ownership filter is targeted, not a blanket
// drop.
func TestMergeScalarsKeepsOwnerAndUnsharedFields(t *testing.T) {
	rows := map[float64]map[string]interface{}{}
	ranks := map[float64]map[string]int{}
	const ts = 2000.0
	// put_call_ratio is not in api.ChartScalarSource, so it has no fixed owner.
	mergeScalars(rows, ranks, ts, "state_zero", map[string]interface{}{"zero_gamma": 7100.0, "put_call_ratio": 0.8}, []string{"classic", "state"})
	mergeScalars(rows, ranks, ts, "classic_zero", map[string]interface{}{"zero_gamma": 345.5}, []string{"classic", "state"})

	if got := rows[ts]["zero_gamma"]; got != 345.5 {
		t.Fatalf("zero_gamma = %v, want 345.5 from the classic owner", got)
	}
	if got := rows[ts]["put_call_ratio"]; got != 0.8 {
		t.Fatalf("put_call_ratio = %v, want 0.8 (no fixed owner keeps last-write-wins)", got)
	}
}

// buildTwoCategoryArchive builds an archive zip with one gzipped JSON entry per
// category, so the same timestamp is visited through two endpoints in order.
type archiveEntry struct {
	pkg      string
	category string
	zg       float64
}

func buildTwoCategoryArchive(t *testing.T, date time.Time, base int64, entries ...archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		name := fmt.Sprintf("SPX/%s/%s/%s_SPX_%s_%s.json.gz", e.pkg, e.category, date.Format("2006-01-02"), e.pkg, e.category)
		entry, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(entry)
		for j := int64(0); j < 10; j++ {
			sample := map[string]interface{}{
				"timestamp":  float64(base + j),
				"spot":       6000.0 + float64(j),
				"zero_gamma": e.zg,
			}
			line, err := json.Marshal(sample)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := gz.Write(append(line, '\n')); err != nil {
				t.Fatal(err)
			}
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A ticker-day recorded as "archive moved past this session" is permanent: the
// archive only moves forward. The next pass must short-circuit it instead of
// downloading the archive again to learn the same thing.
func TestSkippedRecordShortCircuits(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 19, 0, 0, 0, 0, et)

	settings := &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		APISubscriptionTiers: []string{"classic"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		ProfileSampleSeconds: 1,
		TickerConfigs:        map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("archive requested for a permanently skipped ticker-day")
	}))
	defer server.Close()
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
	store := manager.state(settings)
	store.set("2026-11-19", "SPX", record{
		Source:      "eod",
		ArchiveDate: "2026-11-20",
		Skipped:     true,
		Reason:      "archive moved past this session",
		At:          time.Now(),
	})

	report := manager.RunEOD(context.Background(), date)
	if report.Requests != 0 {
		t.Fatalf("requests = %d, want 0", report.Requests)
	}
}
