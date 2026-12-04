package database

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

func fillTestSettings(t *testing.T) *config.Settings {
	t.Helper()
	dir := t.TempDir()
	return &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
}

// MGT-010: the batch write runs in one transaction, so every row lands and a
// retry with the same fills adds nothing (ON CONFLICT DO NOTHING).
func TestWriteFillLaddersIsAtomicAndIdempotent(t *testing.T) {
	settings := fillTestSettings(t)
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())

	const n = 500
	fills := make([]LadderFill, 0, n)
	for i := 0; i < n; i++ {
		fills = append(fills, LadderFill{
			Timestamp: base + float64(i),
			Endpoint:  "classic_zero",
			Payload:   []byte(fmt.Sprintf(`{"strikes":[[6000,%d,0,[1,2,3,4,5]]]}`, i)),
		})
	}

	res, err := dw.WriteFillLadders("SPX", date, fills, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Written != n || res.Bytes == 0 {
		t.Fatalf("first write: written=%d bytes=%d, want %d rows", res.Written, res.Bytes, n)
	}

	path := ProfileDBPath(dw.getDBPath("SPX", date))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile_fill2`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != n {
		t.Fatalf("stored rows = %d, want %d", rows, n)
	}

	// M1: the v1.3.0-readable table receives full ladders only, so a rollback
	// cannot serve a delta as a complete profile. It is intentionally sparser.
	legacyRows, err := db.Query(`SELECT payload FROM endpoint_profile_fill`)
	if err != nil {
		t.Fatal(err)
	}
	legacyCount := 0
	for legacyRows.Next() {
		var payload []byte
		if err := legacyRows.Scan(&payload); err != nil {
			legacyRows.Close()
			t.Fatal(err)
		}
		raw, err := gunzipBytes(payload)
		if err != nil {
			legacyRows.Close()
			t.Fatal(err)
		}
		if isProfileDelta(raw) {
			legacyRows.Close()
			t.Fatalf("delta row mirrored into endpoint_profile_fill: %s", raw)
		}
		legacyCount++
	}
	legacyRows.Close()
	if legacyCount == 0 {
		t.Fatal("no full ladder mirrored into endpoint_profile_fill; a rollback would read nothing")
	}
	if legacyCount >= n {
		t.Fatalf("legacy mirror stored %d rows, want fewer than %d (full ladders only)", legacyCount, n)
	}

	// A retry with the same fills must add nothing.
	again, err := dw.WriteFillLadders("SPX", date, fills, 0)
	if err != nil {
		t.Fatal(err)
	}
	if again.Written != 0 {
		t.Fatalf("retry wrote %d rows, want 0", again.Written)
	}
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile_fill2`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != n {
		t.Fatalf("rows after retry = %d, want %d", rows, n)
	}
}

// A payload without a strike ladder is skipped and never breaks the batch.
func TestWriteFillLaddersSkipsNonLadder(t *testing.T) {
	settings := fillTestSettings(t)
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())
	fills := []LadderFill{
		{Timestamp: base, Endpoint: "classic_zero", Payload: json.RawMessage(`{"spot":6000}`)},
		{Timestamp: base + 1, Endpoint: "classic_zero", Payload: json.RawMessage(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`)},
	}
	res, err := dw.WriteFillLadders("SPX", date, fills, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Written != 1 {
		t.Fatalf("written = %d, want 1 (the non-ladder payload skipped)", res.Written)
	}
}

// MGT-011: a fill batch that would exceed the cap stops at it and says so,
// rather than growing without limit or reporting a complete write.
func TestWriteFillLaddersReportsCapHit(t *testing.T) {
	settings := fillTestSettings(t)
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())
	// A cap of 1 MB with ladders that change enough row to row that the delta
	// encoding still writes real bytes. Each row carries 400 strikes whose
	// values all move, so a delta holds nearly every row.
	fills := make([]LadderFill, 0, 2000)
	for i := 0; i < 2000; i++ {
		strikes := make([]string, 0, 400)
		for s := 0; s < 400; s++ {
			strikes = append(strikes, fmt.Sprintf(`[%d,%d,%d,[%d,%d,%d,%d,%d]]`, 5000+s, i, s, i, s, i, s, i))
		}
		payload := `{"strikes":[` + strings.Join(strikes, ",") + `]}`
		fills = append(fills, LadderFill{
			Timestamp: base + float64(i),
			Endpoint:  "classic_zero",
			Payload:   []byte(payload),
		})
	}
	res, err := dw.WriteFillLadders("SPX", date, fills, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.CapHit {
		t.Fatal("CapHit false; the cap stopped the batch but was not reported")
	}
	if res.Written == 0 || res.Written >= len(fills) {
		t.Fatalf("written = %d, want a partial batch under the cap", res.Written)
	}
	if res.Bytes > 1<<20 {
		t.Fatalf("wrote %d bytes, over the 1 MB cap", res.Bytes)
	}
}

// MGT-012: a delta-encoded fill chain must resolve back to the exact ladder on
// read, including the newest row and an earlier timestamp.
func TestFillLadderDeltaRoundTrip(t *testing.T) {
	settings := fillTestSettings(t)
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())

	const rows = 120 // spans several keyframes
	fills := make([]LadderFill, 0, rows)
	for i := 0; i < rows; i++ {
		strikes := fmt.Sprintf(`[[6000,%d,0,[1,2,3,4,5]],[6010,%d,0,[1,2,3,4,5]]]`, i, i*2)
		payload := fmt.Sprintf(`{"spot":6000,"strikes":%s}`, strikes)
		fills = append(fills, LadderFill{Timestamp: base + float64(i), Endpoint: "classic_zero", Payload: []byte(payload)})
	}
	if _, err := dw.WriteFillLadders("SPX", date, fills, 0); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	// The newest sample must be rebuilt and match the last written ladder.
	at := base + float64(rows-1)
	snap, err := dl.LoadProfile("SPX", date, &at, []string{"classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	body := string(snap.Profiles["classic_zero"])
	if !strings.Contains(body, fmt.Sprintf(`[6000,%d,0`, rows-1)) {
		t.Fatalf("newest ladder not rebuilt at %v: %s", at, body)
	}

	// An earlier timestamp inside a delta run must also resolve.
	mid := base + float64(75)
	snapMid, err := dl.LoadProfile("SPX", date, &mid, []string{"classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	midBody := string(snapMid.Profiles["classic_zero"])
	if !strings.Contains(midBody, `[6000,75,0`) {
		t.Fatalf("mid ladder not rebuilt at %v: %s", mid, midBody)
	}
}

// M4: an intraday fill followed by an EOD fill of the same day must resolve
// both ladders correctly. Each WriteFillLadders batch opens its own chain, and
// the two overlap in time, so a reader that walks raw timestamps could apply an
// intraday delta onto the EOD keyframe. The chain tag keeps them apart.
func TestIntradayThenEODFillResolvesEachChain(t *testing.T) {
	settings := fillTestSettings(t)
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	openTS := float64(open.Unix())

	ladder := func(v int) []byte {
		return []byte(fmt.Sprintf(`{"spot":6000,"strikes":[[6000,%d,0,[1,2,3,4,5]],[6010,%d,0,[1,2,3,4,5]]]}`, v, v+1))
	}

	// Intraday sweep: 10:00:01 through 10:05:01 every 5 seconds. These deltas
	// fall inside the EOD chain's first keyframe window (09:30 -> 10:10).
	intraday := make([]LadderFill, 0, 61)
	intradayStart := openTS + 30*60 + 1 // 10:00:01 ET
	for i := 0; i < 61; i++ {
		intraday = append(intraday, LadderFill{
			Timestamp: intradayStart + float64(i*5),
			Endpoint:  "classic_zero",
			Payload:   ladder(500000 + i),
		})
	}
	if _, err := dw.WriteFillLadders("SPX", date, intraday, 0); err != nil {
		t.Fatal(err)
	}

	// EOD archive: the whole session every 60 seconds, at a different cadence
	// and offset so no timestamp collides with the intraday sweep.
	eod := make([]LadderFill, 0, 391)
	eodValue := make(map[float64]int, 391)
	for i := 0; i < 391; i++ {
		ts := openTS + float64(i*60)
		v := 100000 + i
		eodValue[ts] = v
		eod = append(eod, LadderFill{Timestamp: ts, Endpoint: "classic_zero", Payload: ladder(v)})
	}
	if _, err := dw.WriteFillLadders("SPX", date, eod, 0); err != nil {
		t.Fatal(err)
	}

	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	// Every EOD instant must resolve to that EOD sample, never to an intraday
	// delta merged onto the EOD keyframe.
	for ts, v := range eodValue {
		snap, err := dl.LoadProfile("SPX", date, &ts, []string{"classic_zero"})
		if err != nil {
			t.Fatalf("EOD instant %v: %v", ts, err)
		}
		body := string(snap.Profiles["classic_zero"])
		if !strings.Contains(body, fmt.Sprintf(`[6000,%d,0`, v)) {
			t.Fatalf("EOD instant %v resolved to the wrong ladder: %s (want value %d)", ts, body, v)
		}
	}

	// And an intraday instant must resolve to the intraday sample.
	at := intradayStart + 30 // 10:00:31
	snap, err := dl.LoadProfile("SPX", date, &at, []string{"classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	// 10:00:31 is 30s into the 5s sweep: sample index 6.
	want := 500000 + 6
	if body := string(snap.Profiles["classic_zero"]); !strings.Contains(body, fmt.Sprintf(`[6000,%d,0`, want)) {
		t.Fatalf("intraday instant %v resolved to the wrong ladder: %s (want value %d)", at, body, want)
	}
}

// MGT-012: delta-encoding the fill chain must bring a recovered row close to
// the live bytes/row. The live path stores the same ladders as deltas; compare
// the fill table's bytes against the same ladders stored in full.
func TestFillLadderStorageIsNearLive(t *testing.T) {
	settings := fillTestSettings(t)
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())

	const rows = 200
	fills := make([]LadderFill, 0, rows)
	var fullBytes int64
	for i := 0; i < rows; i++ {
		// A 60-strike ladder where only a few strikes move between samples, which
		// is the realistic shape a recovered day has.
		strikes := make([]string, 0, 60)
		for s := 0; s < 60; s++ {
			g := i
			if s%10 != 0 {
				g = i / 5 * 5 // most strikes hold their values
			}
			strikes = append(strikes, fmt.Sprintf(`[%d,%d,0,[1,2,3,4,5]]`, 5000+s, g))
		}
		payload := []byte(`{"strikes":[` + strings.Join(strikes, ",") + `]}`)
		norm := normalizeProfile(payload)
		z, err := gzipJSON(json.RawMessage(norm))
		if err != nil {
			t.Fatal(err)
		}
		fullBytes += int64(len(z))
		fills = append(fills, LadderFill{Timestamp: base + float64(i), Endpoint: "classic_zero", Payload: payload})
	}

	res, err := dw.WriteFillLadders("SPX", date, fills, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Written == 0 {
		t.Fatal("no rows written")
	}
	// Compare bytes per stored row, not per input row: skipped identical samples
	// are a further saving, but the acceptance is bytes per stored row.
	fillPerRow := float64(res.Bytes) / float64(res.Written)
	fullPerRow := float64(fullBytes) / float64(rows)
	ratio := fillPerRow / fullPerRow
	t.Logf("fill bytes/row=%.0f live-shaped bytes/row=%.0f ratio=%.2f (rows=%d stored=%d)",
		fillPerRow, fullPerRow, ratio, rows, res.Written)
	if ratio > 1.2 {
		t.Fatalf("fill row is %.2fx the full-ladder bytes, want <= 1.2x", ratio)
	}
}

// BenchmarkWriteFillLadders reports rows/s for a recovered ticker-day batch.
// Baseline before MGT-010 was 2,730-2,958 rows/s (per-item commit); the target
// is >= 1.3x that.
func BenchmarkWriteFillLadders(b *testing.B) {
	dir := b.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	b.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	const n = 5600
	fills := make([]LadderFill, 0, n)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())
	for i := 0; i < n; i++ {
		fills = append(fills, LadderFill{
			Timestamp: base + float64(i),
			Endpoint:  "classic_zero",
			Payload:   []byte(fmt.Sprintf(`{"strikes":[[6000,%d,0,[1,2,3,4,5]],[6010,%d,0,[1,2,3,4,5]],[6020,%d,0,[1,2,3,4,5]]]}`, i, i, i)),
		})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		date := time.Date(2026, 11, 17, 10, 0, 0, 0, et).AddDate(0, 0, i)
		if _, err := dw.WriteFillLadders("SPX", date, fills, 0); err != nil {
			b.Fatal(err)
		}
	}
}
