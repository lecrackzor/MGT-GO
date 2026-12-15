package database

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// R13-3: a placeholder value that is dropped must not leave its <field>_ts
// metadata behind, or an all-null hole row reads as non-empty to mgt-audit.
func TestScalarTimestampOnlyForKeptValues(t *testing.T) {
	scalars, _, placeholders := splitCollectedFieldsCounted(map[string]interface{}{
		"major_positive": 0.0,
		"spot":           0.0,
		"zero_gamma":     1.5,
		"_scalar_ts": map[string]float64{
			"major_positive": 100,
			"spot":           101,
			"zero_gamma":     102,
		},
	})
	if placeholders == 0 {
		t.Fatal("placeholder values were not counted")
	}
	if _, ok := scalars["major_positive_ts"]; ok {
		t.Fatal("dropped level kept its _ts metadata")
	}
	if _, ok := scalars["spot_ts"]; ok {
		t.Fatal("dropped spot kept its _ts metadata")
	}
	if got, ok := scalars["zero_gamma_ts"].(float64); !ok || got != 102 {
		t.Fatalf("zero_gamma_ts = %v, want 102", scalars["zero_gamma_ts"])
	}
}

// MGT-004: a real numeric zero on a non-level count field is kept (the
// sum_gex/delta counts), but a level field's literal 0 is the vendor
// placeholder and is dropped, so its column stays NULL.
//
// D6: spot is a price, not a count. A spot of 0 is the pre-open placeholder the
// corpus has 400 rows of, so it is dropped like a level placeholder. This test
// previously asserted spot=0 was kept; that pinned the defect and is corrected.
func TestSplitKeepsNumericZero(t *testing.T) {
	scalars, profiles, placeholders := splitCollectedFieldsCounted(map[string]interface{}{
		"spot":          0.0, // D6: a price of 0 is a placeholder, dropped
		"zero_gamma":    1.25,
		"major_pos_vol": 0.0, // level field: placeholder dropped
		"sum_gex_vol":   0.0, // not a level field: real 0 kept
		"label":         "",
		"flag":          false,
		"ladder":        json.RawMessage(`[9,8]`),
	})
	if _, ok := scalars["spot"]; ok {
		t.Fatalf("spot 0 was kept: %#v", scalars)
	}
	if scalars["sum_gex_vol"] != 0.0 {
		t.Fatalf("sum_gex_vol zero was dropped: %#v", scalars)
	}
	if scalars["zero_gamma"] != 1.25 {
		t.Fatalf("zero_gamma = %#v", scalars["zero_gamma"])
	}
	if _, ok := scalars["major_pos_vol"]; ok {
		t.Fatalf("level placeholder 0 stored as a value: %#v", scalars["major_pos_vol"])
	}
	if placeholders != 1 {
		t.Fatalf("placeholders = %d, want 1", placeholders)
	}
	if _, ok := scalars["label"]; ok {
		t.Fatal("empty string stored as a scalar")
	}
	if _, ok := scalars["flag"]; ok {
		t.Fatal("false stored as a scalar")
	}
	if _, ok := profiles["ladder"]; !ok {
		t.Fatal("raw profile was decoded or dropped")
	}
}

// D6 acceptance: the ingest split drops a non-positive spot so the column stays
// NULL, while a positive spot and a real zero on a count field are kept.
func TestSplitDropsNonPositiveSpot(t *testing.T) {
	for _, spot := range []float64{0, -1} {
		scalars, _, _ := splitCollectedFieldsCounted(map[string]interface{}{"spot": spot, "sum_gex_vol": 0.0})
		if _, ok := scalars["spot"]; ok {
			t.Fatalf("spot %v was kept: %#v", spot, scalars)
		}
		if scalars["sum_gex_vol"] != 0.0 {
			t.Fatalf("sum_gex_vol zero was dropped: %#v", scalars)
		}
	}
	scalars, _, _ := splitCollectedFieldsCounted(map[string]interface{}{"spot": 7400.0})
	if scalars["spot"] != 7400.0 {
		t.Fatalf("positive spot was dropped: %#v", scalars)
	}
}

func TestFlushKeepsZeroAndDoesNotWipeOtherColumns(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 11, 0, 0, 0, et)
	ts := float64(when.Unix())
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	ticker := "SPX"

	dw.mu.Lock()
	dw.pendingWrites[ticker] = []*PendingWrite{{
		Ticker:    ticker,
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 0.0, "zero_gamma": 1.5},
		Profiles:  map[string]interface{}{"strikes": json.RawMessage(`[1,2,3]`)},
		Date:      date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatal(err)
	}

	dw.mu.Lock()
	dw.pendingWrites[ticker] = []*PendingWrite{{
		Ticker:    ticker,
		Timestamp: ts,
		Scalars:   map[string]interface{}{"major_pos_vol": 4.0},
		Date:      date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatal(err)
	}

	path := dw.getDBPath(ticker, date)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var spot, zeroGamma, posVol sql.NullFloat64
	err = db.QueryRow(
		`SELECT spot, zero_gamma, major_pos_vol FROM ticker_data WHERE timestamp = ?`, ts,
	).Scan(&spot, &zeroGamma, &posVol)
	if err != nil {
		t.Fatal(err)
	}
	// D6: the raw column still holds the 0 that was written straight into the
	// pending queue (the ingest split is bypassed here); the read paths mask it.
	if !spot.Valid || spot.Float64 != 0 {
		t.Fatalf("spot = %+v, want the stored 0 (masked only on read)", spot)
	}
	if !zeroGamma.Valid || zeroGamma.Float64 != 1.5 {
		t.Fatalf("zero_gamma = %+v, want 1.5", zeroGamma)
	}
	if !posVol.Valid || posVol.Float64 != 4 {
		t.Fatalf("major_pos_vol = %+v, want 4", posVol)
	}

	// The legacy profiles_blob column is no longer created for new databases.
	var blobCols int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('ticker_data') WHERE name = 'profiles_blob'`).Scan(&blobCols); err != nil {
		t.Fatal(err)
	}
	if blobCols != 0 {
		t.Fatalf("profiles_blob column still created (%d)", blobCols)
	}
	profileDB, err := sql.Open("sqlite", ProfileDBPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer profileDB.Close()
	var payload []byte
	if err := profileDB.QueryRow(`SELECT payload FROM endpoint_profile WHERE endpoint = ?`, "strikes").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	zr.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`[1,2,3]`)) {
		t.Fatalf("profile payload re-encoded or lost: %s", raw)
	}

	var indexes int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name LIKE 'idx_timestamp%'`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if indexes != 0 {
		t.Fatalf("redundant timestamp indexes still present: %d", indexes)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	loaded, _, err := dl.LoadChartData(ticker, date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	// D6: a stored spot of 0 is masked to NaN on read, so the chart draws a gap
	// instead of a price of 0.
	if len(loaded["spot"]) != 1 || !math.IsNaN(loaded["spot"][0]) {
		t.Fatalf("chart spot = %v, want NaN (masked)", loaded["spot"])
	}
	if len(loaded["major_neg_vol"]) != 1 || !math.IsNaN(loaded["major_neg_vol"][0]) {
		t.Fatalf("missing major_neg_vol = %v, want NaN", loaded["major_neg_vol"])
	}
	encoded, err := loaded["major_neg_vol"].MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != "[null]" {
		t.Fatalf("encoded gap = %s", encoded)
	}
	encodedSpot, err := loaded["spot"].MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(encodedSpot) != "[null]" {
		t.Fatalf("encoded spot = %s, want [null] (masked to a gap)", encodedSpot)
	}

	legacy, err := dl.LoadProfile(ticker, date, &ts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !legacy.Legacy {
		t.Fatal("flat strikes blob should be marked legacy")
	}
	if _, ok := loaded["profiles_blob"]; ok {
		t.Fatal("chart load included the profile blob")
	}
}

func TestProfileEndpointsMergeOnSameTimestamp(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 11, 0, 0, 0, et)
	ts := float64(when.Unix())
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	ticker := "SPX"

	dw.mu.Lock()
	dw.pendingWrites[ticker] = []*PendingWrite{{
		Ticker:    ticker,
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 10.0, "zero_gamma": 2.0},
		Profiles: map[string]interface{}{
			"classic_zero": map[string]interface{}{"strikes": json.RawMessage(`[[100,5]]`), "spot": 10.0},
		},
		Date: date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatal(err)
	}

	dw.mu.Lock()
	dw.pendingWrites[ticker] = []*PendingWrite{{
		Ticker:    ticker,
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 11.0},
		Profiles: map[string]interface{}{
			"classic_one": map[string]interface{}{"strikes": json.RawMessage(`[[200,7]]`)},
		},
		Date: date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	snap, err := dl.LoadProfile(ticker, date, &ts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Missing || snap.Legacy {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !bytes.Contains(snap.Profiles["classic_zero"], []byte(`[[100,5]]`)) {
		t.Fatalf("classic_zero lost: %s", snap.Profiles["classic_zero"])
	}
	if !bytes.Contains(snap.Profiles["classic_one"], []byte(`[[200,7]]`)) {
		t.Fatalf("classic_one lost: %s", snap.Profiles["classic_one"])
	}
	if snap.Spot == nil || *snap.Spot != 11 {
		t.Fatalf("spot = %v", snap.Spot)
	}

	chart, _, err := dl.LoadChartData(ticker, date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(chart["spot"]) != 1 || chart["spot"][0] != 11 {
		t.Fatalf("chart spot = %v", chart["spot"])
	}

	chartDB, err := sql.Open("sqlite", dw.getDBPath(ticker, date))
	if err != nil {
		t.Fatal(err)
	}
	defer chartDB.Close()
	var blobCols int
	if err := chartDB.QueryRow(`SELECT count(*) FROM pragma_table_info('ticker_data') WHERE name = 'profiles_blob'`).Scan(&blobCols); err != nil {
		t.Fatal(err)
	}
	if blobCols != 0 {
		t.Fatalf("profiles_blob column still created (%d)", blobCols)
	}

	var endpoints int
	profileDB, err := sql.Open("sqlite", ProfileDBPath(dw.getDBPath(ticker, date)))
	if err != nil {
		t.Fatal(err)
	}
	defer profileDB.Close()
	if err := profileDB.QueryRow(`SELECT count(*) FROM endpoint_profile WHERE timestamp = ?`, ts).Scan(&endpoints); err != nil {
		t.Fatal(err)
	}
	if endpoints != 2 {
		t.Fatalf("endpoint rows = %d, want 2", endpoints)
	}
	filtered, err := dl.LoadProfile(ticker, date, &ts, []string{"classic_one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := filtered.Profiles["classic_zero"]; ok {
		t.Fatal("endpoint filter returned classic_zero")
	}
	if !bytes.Contains(filtered.Profiles["classic_one"], []byte(`[[200,7]]`)) {
		t.Fatalf("filtered classic_one = %s", filtered.Profiles["classic_one"])
	}
}

func TestLoadProfileFallsBackToNamespacedBlob(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 12, 0, 0, 0, et)
	ts := float64(when.Unix())
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	ticker := "QQQ"

	dw.mu.Lock()
	dw.pendingWrites[ticker] = []*PendingWrite{{
		Ticker:    ticker,
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 4.0},
		Date:      date,
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatal(err)
	}

	blob, err := gzipJSON(map[string]interface{}{
		"classic_zero": map[string]interface{}{"strikes": json.RawMessage(`[[9,1]]`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	chartDB, err := sql.Open("sqlite", dw.getDBPath(ticker, date))
	if err != nil {
		t.Fatal(err)
	}
	defer chartDB.Close()
	// Simulate a database written before the sibling profile file existed.
	if _, err := chartDB.Exec(`ALTER TABLE ticker_data ADD COLUMN profiles_blob BLOB`); err != nil {
		t.Fatal(err)
	}
	if _, err := chartDB.Exec(`UPDATE ticker_data SET profiles_blob = ? WHERE timestamp = ?`, blob, ts); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	snap, err := dl.LoadProfile(ticker, date, &ts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Missing || snap.Legacy {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !bytes.Contains(snap.Profiles["classic_zero"], []byte(`[[9,1]]`)) {
		t.Fatalf("fallback payload = %s", snap.Profiles["classic_zero"])
	}
}

func TestLoadChartDataKeepsNewestRows(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 11, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	base := float64(when.Unix())
	writes := make([]*PendingWrite, 0, 5)
	for i := 0; i < 5; i++ {
		writes = append(writes, &PendingWrite{
			Ticker:    "SPX",
			Timestamp: base + float64(i),
			Scalars:   map[string]interface{}{"spot": float64(i + 1)},
			Date:      date,
		})
	}
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = writes
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	loaded, _, err := dl.LoadChartData("SPX", date, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded["timestamp"]
	if len(got) != 3 || got[0] != base+2 || got[1] != base+3 || got[2] != base+4 {
		t.Fatalf("timestamps = %v, want the newest three ascending", got)
	}
	if loaded["spot"][0] != 3 || loaded["spot"][2] != 5 {
		t.Fatalf("spots = %v", loaded["spot"])
	}
}

// MGT-001: a day folder that holds another session's bars must not draw them
// under this date. One in-session row and one 16 h later: the chart gets the
// first and reports the other as out of session.
func TestLoadChartDataExcludesOutOfSessionRows(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 10, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	inSession := float64(when.Unix())
	outOfSession := float64(when.Add(16 * time.Hour).Unix())

	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: inSession, Scalars: map[string]interface{}{"spot": 5000.0}, Date: date},
		{Ticker: "SPX", Timestamp: outOfSession, Scalars: map[string]interface{}{"spot": 5010.0}, Date: date},
	}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	loaded, excluded, err := dl.LoadChartData("SPX", date, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded["timestamp"]; len(got) != 1 || got[0] != inSession {
		t.Fatalf("timestamps = %v, want only the in-session row", got)
	}
	if got := loaded["spot"]; len(got) != 1 || got[0] != 5000 {
		t.Fatalf("spots = %v, want only the in-session spot", got)
	}
	if excluded != 1 {
		t.Fatalf("out_of_session = %d, want 1", excluded)
	}
}

// MGT-002 + MGT-013: a NULL on the newest row may fall back to an older value,
// but never as if it were current. The value must be paired with its OWN as-of
// timestamp, not the newest row's, and beyond the 15-minute window it is
// dropped entirely (TestMainWindowReportsFallbackAge covers the drop).
func TestLoadTickerDataFallbackCarriesItsOwnAge(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 10, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	early := float64(when.Unix())
	latest := early + 60

	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: early, Scalars: map[string]interface{}{"spot": 5000.0}, Date: date},
		// The newest row carries zero_gamma only, so its spot stays NULL.
		{Ticker: "SPX", Timestamp: latest, Scalars: map[string]interface{}{"zero_gamma": 12.0}, Date: date},
	}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	latestData, err := dl.LoadTickerData("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	spot, _ := latestData["spot"].([]interface{})
	if len(spot) != 1 || spot[0] != 5000.0 {
		t.Fatalf("spot = %#v, want 5000 within the 15-minute window", latestData["spot"])
	}
	// The critical guarantee: 5000 is labelled with the EARLY row's time, so the
	// UI shows its real age, never the newest timestamp.
	asof, _ := latestData["spot_asof"].([]interface{})
	if len(asof) != 1 || asof[0] != early {
		t.Fatalf("spot_asof = %#v, want the early row %v (not the newest %v)", latestData["spot_asof"], early, latest)
	}
}

// MGT-009: a ladder is stored at its own endpoint's vendor timestamp, not the
// merged row timestamp, so a stale ladder is not stamped fresh by a faster
// sibling endpoint.
func TestFlushProfilesStoresEachEndpointAtItsOwnTimestamp(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true, ProfileSampleSeconds: 1}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	ladder := json.RawMessage(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`)

	// The merged row time is base+120, but classic_zero's own ladder is at base,
	// 120 s older. It must be stored at base.
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{{
		Ticker:     "SPX",
		Timestamp:  base + 120,
		Scalars:    map[string]interface{}{"spot": 7400.0},
		Profiles:   map[string]interface{}{"classic_zero": ladder},
		Date:       date,
		EndpointTS: map[string]float64{"classic_zero": base},
	}}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	path := ProfileDBPath(dw.getDBPath("SPX", date))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ts float64
	if err := db.QueryRow(`SELECT timestamp FROM endpoint_profile WHERE endpoint = 'classic_zero'`).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	if ts != base {
		t.Fatalf("ladder stored at %v, want its own vendor time %v (not the merged %v)", ts, base, base+120)
	}
}

// MGT-010 acceptance: three identical ladders 5 s apart store one
// endpoint_profile row (an unchanged ladder is skipped) but endpoint_seen
// advances to the third vendor timestamp, so "unchanged" is distinguishable
// from "no longer collected".
func TestEndpointSeenAdvancesEvenWhenLadderUnchanged(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true, ProfileSampleSeconds: 5}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	ladder := json.RawMessage(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`)

	for i := 0; i < 3; i++ {
		ts := base + float64(5*i)
		dw.mu.Lock()
		dw.pendingWrites["SPX"] = []*PendingWrite{{
			Ticker:     "SPX",
			Timestamp:  ts,
			Scalars:    map[string]interface{}{"spot": 7400.0},
			Profiles:   map[string]interface{}{"classic_zero": ladder},
			Date:       date,
			EndpointTS: map[string]float64{"classic_zero": ts},
		}}
		dw.mu.Unlock()
		if err := dw.FlushTicker("SPX"); err != nil {
			t.Fatal(err)
		}
	}

	path := ProfileDBPath(dw.getDBPath("SPX", date))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile WHERE endpoint = 'classic_zero'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	// The first is a full ladder; the next two are identical and skipped.
	if rows != 1 {
		t.Fatalf("endpoint_profile rows = %d, want 1 (identical ladders skipped)", rows)
	}
	var vendorTS float64
	if err := db.QueryRow(`SELECT vendor_ts FROM endpoint_seen WHERE endpoint = 'classic_zero'`).Scan(&vendorTS); err != nil {
		t.Fatal(err)
	}
	if vendorTS != base+10 {
		t.Fatalf("endpoint_seen vendor_ts = %v, want the third timestamp %v", vendorTS, base+10)
	}
}

// MGT-004: a level field that arrives as 0 is the vendor placeholder and must
// not reach the database. Writing through the ingest path (WriteDataEntry) drops
// it, so the newest row reads back as NULL, not 0. This replaces the assertion
// that a stored 0 is a value, which pinned the vendor placeholder as truth.
func TestLoadTickerDataDropsPlaceholderZeroGamma(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 11, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	base := float64(when.Unix())

	// A real level, then a placeholder zero. isActive flushes each so the newest
	// row is the one with the placeholder.
	if err := dw.WriteDataEntry("SPX", base, map[string]interface{}{"spot": 10.0, "zero_gamma": 12.0}, true); err != nil {
		t.Fatal(err)
	}
	if err := dw.WriteDataEntry("SPX", base+1, map[string]interface{}{"spot": 10.0, "zero_gamma": 0.0}, true); err != nil {
		t.Fatal(err)
	}
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	latest, err := dl.LoadTickerData("SPX", date)
	if err != nil {
		t.Fatal(err)
	}
	// The newest row's zero_gamma is NULL (the placeholder was dropped at
	// ingest), so the main window falls back to the real 12 one second earlier —
	// legitimate under MGT-013 — but must label it with that earlier row's time,
	// never the newest row's.
	zg, _ := latest["zero_gamma"].([]interface{})
	if len(zg) != 1 || zg[0] != 12.0 {
		t.Fatalf("zero_gamma = %#v, want the real 12 within the window", latest["zero_gamma"])
	}
	asof, _ := latest["zero_gamma_asof"].([]interface{})
	if len(asof) != 1 || asof[0] != base {
		t.Fatalf("zero_gamma_asof = %#v, want the real level's row %v", latest["zero_gamma_asof"], base)
	}
	// The first row's real level must still be stored.
	chart, _, err := dl.LoadChartData("SPX", date, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(chart["zero_gamma"]) != 2 {
		t.Fatalf("rows = %d, want 2", len(chart["zero_gamma"]))
	}
	if chart["zero_gamma"][0] != 12.0 {
		t.Fatalf("real level lost: %#v", chart["zero_gamma"])
	}
	if !math.IsNaN(chart["zero_gamma"][1]) {
		t.Fatalf("placeholder stored as %v, want NaN", chart["zero_gamma"][1])
	}
}

func TestLoaderFollowsUpdatedDataDirectory(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "old")
	second := filepath.Join(dir, "new")
	dl := NewDataLoader(&config.Settings{DataDirectory: first}, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	when := time.Date(2026, 10, 16, 12, 0, 0, 0, utils.GetMarketTimezone())

	oldPath := dl.getDBPath("SPX", when)
	if !strings.HasPrefix(oldPath, first) {
		t.Fatalf("startup path = %q", oldPath)
	}
	dl.SetSettings(&config.Settings{DataDirectory: second})
	got := dl.getDBPath("SPX", when)
	if !strings.HasPrefix(got, second) {
		t.Fatalf("updated path = %q, want prefix %q", got, second)
	}
}

func TestLoadStoredSession(t *testing.T) {
	root := filepath.Join("..", "..", "Tickers")
	dbPath := filepath.Join(root+" 10.16.2026", "SPY.db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Skip("local 10/16 session is not in this workspace")
	}
	settings := &config.Settings{DataDirectory: root}
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	when := time.Date(2026, 10, 16, 0, 0, 0, 0, utils.GetMarketTimezone())
	loaded, _, err := dl.LoadChartData("SPY", when, 30000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded["timestamp"]) < 1000 {
		t.Fatalf("expected a full session, got %d rows", len(loaded["timestamp"]))
	}
	latest, err := dl.LoadTickerData("SPY", when)
	if err != nil {
		t.Fatal(err)
	}
	spots, _ := latest["spot"].([]interface{})
	if len(spots) != 1 {
		t.Fatalf("table row spot = %#v", latest["spot"])
	}
	encoded, err := json.Marshal(loaded["spot"])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("NaN")) {
		t.Fatal("spot series encoded NaN")
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var indexes int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name LIKE 'idx_timestamp%'`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if indexes != 0 {
		t.Fatalf("10/16 file still has %d timestamp indexes", indexes)
	}
}

func TestChartRowIsVisibleBeforeCollectionBatch(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 11, 0, 0, 0, et)
	first := float64(when.Unix())
	second := first + 2
	ticker := "ES_SPX"
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)

	if err := dw.WriteDataEntry(ticker, first, map[string]interface{}{
		"spot":         1.0,
		"classic_zero": json.RawMessage(`[1]`),
	}, false); err != nil {
		t.Fatal(err)
	}

	path := dw.getDBPath(ticker, date)
	deadline := time.Now().Add(2 * time.Second)
	for {
		db, err := sql.Open("sqlite", path)
		if err == nil {
			var spot sql.NullFloat64
			err = db.QueryRow(`SELECT spot FROM ticker_data WHERE timestamp = ?`, first).Scan(&spot)
			db.Close()
			if err == nil && spot.Valid && spot.Float64 == 1 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("first row was not flushed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := dw.WriteDataEntry(ticker, second, map[string]interface{}{
		"spot":         2.0,
		"classic_zero": json.RawMessage(`[2]`),
	}, false); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var spot sql.NullFloat64
	if err := db.QueryRow(`SELECT spot FROM ticker_data WHERE timestamp = ?`, second).Scan(&spot); err != nil {
		t.Fatal(err)
	}
	if !spot.Valid || spot.Float64 != 2 {
		t.Fatalf("spot = %+v, want 2 before the collection batch", spot)
	}

	dw.mu.Lock()
	pending := len(dw.pendingWrites[ticker])
	dw.mu.Unlock()
	if pending == 0 {
		t.Fatal("ladder batch was flushed with the chart row")
	}

	if _, err := os.Stat(ProfileDBPath(path)); err == nil {
		profileDB, err := sql.Open("sqlite", ProfileDBPath(path))
		if err != nil {
			t.Fatal(err)
		}
		defer profileDB.Close()
		var n int
		err = profileDB.QueryRow(`SELECT count(*) FROM endpoint_profile WHERE timestamp = ?`, second).Scan(&n)
		if err != nil && !strings.Contains(err.Error(), "no such table") {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("ladder for the new sample was written immediately: %d", n)
		}
	}
}

func TestProfileFlushFailureRetriesSameTimestamp(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 10, 16, 11, 0, 0, 0, et)
	ts := float64(when.Unix())
	ticker := "SPX"
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	write := &PendingWrite{
		Ticker:    ticker,
		Timestamp: ts,
		Scalars:   map[string]interface{}{"spot": 2.0},
		Profiles:  map[string]interface{}{"classic_zero": json.RawMessage(`[2]`)},
		Date:      date,
	}
	dw.mu.Lock()
	dw.lastFlushTime[ticker] = time.Now()
	dw.firstPendingTime[ticker] = time.Now()
	dw.pendingWrites[ticker] = []*PendingWrite{write}
	dw.mu.Unlock()

	if err := dw.commitChartScalars(write); err != nil {
		t.Fatal(err)
	}
	dw.failNextProfileFlush.Store(true)
	if err := dw.FlushTicker(ticker); err == nil {
		t.Fatal("profile commit failure should be returned")
	}

	path := dw.getDBPath(ticker, date)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var spot sql.NullFloat64
	if err := db.QueryRow(`SELECT spot FROM ticker_data WHERE timestamp = ?`, ts).Scan(&spot); err != nil {
		t.Fatal(err)
	}
	if !spot.Valid || spot.Float64 != 2 {
		t.Fatalf("spot = %+v, want the chart row kept after the profile failure", spot)
	}

	dw.mu.Lock()
	pending := len(dw.pendingWrites[ticker])
	dw.mu.Unlock()
	if pending == 0 {
		t.Fatal("failed ladder was dropped instead of requeued")
	}

	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatal(err)
	}
	profileDB, err := sql.Open("sqlite", ProfileDBPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer profileDB.Close()
	var n int
	if err := profileDB.QueryRow(`SELECT count(*) FROM endpoint_profile WHERE timestamp = ? AND endpoint = ?`, ts, "classic_zero").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("retried ladder rows = %d, want 1", n)
	}
}
