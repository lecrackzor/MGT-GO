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
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile_fill`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != n {
		t.Fatalf("stored rows = %d, want %d", rows, n)
	}

	// A retry with the same fills must add nothing.
	again, err := dw.WriteFillLadders("SPX", date, fills, 0)
	if err != nil {
		t.Fatal(err)
	}
	if again.Written != 0 {
		t.Fatalf("retry wrote %d rows, want 0", again.Written)
	}
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile_fill`).Scan(&rows); err != nil {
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
	// A cap of 1 MB with many large ladders so the batch cannot fit under it.
	// Each row carries 400 strikes so its gzipped payload is a few KB.
	strikes := make([]string, 0, 400)
	for s := 0; s < 400; s++ {
		strikes = append(strikes, fmt.Sprintf(`[%d,0,0,[1,2,3,4,5]]`, 5000+s))
	}
	strikesPayload := `{"strikes":[` + strings.Join(strikes, ",") + `]}`
	fills := make([]LadderFill, 0, 2000)
	for i := 0; i < 2000; i++ {
		fills = append(fills, LadderFill{
			Timestamp: base + float64(i),
			Endpoint:  "classic_zero",
			Payload:   []byte(strikesPayload),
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
