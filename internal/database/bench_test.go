package database

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// This harness reproduces the read/write measurements in the Opus design review
// (Appendix A). It is skipped unless MGT_BENCH_DIR points at a copy of one
// "Tickers 12.02.2026" folder holding SPX.{db,profiles.db} and
// ES_SPX.{db,profiles.db}, because it needs ~300 MB of real recorded data.
//
//	MGT_BENCH_DIR=<dir> go test ./internal/database/ -run 'TestMGTMeasure' -v -count=1 -timeout 20m
//
// It opens only the copy under MGT_BENCH_DIR; the archive is never touched.

// benchSettings points the loader at dir, whose day folders sit beside it the
// way the app lays them out ("<root> MM.DD.YYYY").
func benchSettings(dir string) *config.Settings {
	return &config.Settings{
		DataDirectory:        filepath.Join(dir, "Tickers"),
		CollectAllEndpoints:  true,
		ProfileSampleSeconds: 5,
	}
}

// benchDayFolder resolves the day folder for date under the bench dir, so a
// caller can place its copies as "<dir>/Tickers 12.02.2026/…".
func benchDayFolder(t *testing.T, dir string, date time.Time) string {
	t.Helper()
	folder := filepath.Join(dir, "Tickers "+date.Format("01.02.2006"))
	path := filepath.Join(folder, "SPX.db")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("MGT_BENCH_DIR has no %s: %v", path, err)
	}
	return folder
}

// TestMGTMeasureRead reproduces the §3.1 read table: full chart load,
// incremental load, newest profile, replay with 2 layers and all layers, and
// the main-window latest row.
func TestMGTMeasureRead(t *testing.T) {
	dir := os.Getenv("MGT_BENCH_DIR")
	if dir == "" {
		t.Skip("set MGT_BENCH_DIR to a folder holding Tickers 12.02.2026/{SPX,ES_SPX} copies")
	}
	loc := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	benchDayFolder(t, dir, date)

	settings := benchSettings(dir)
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	for _, tk := range []string{"SPX", "ES_SPX"} {
		before := heap()
		start := time.Now()
		full, _, err := dl.LoadChartData(tk, date, 30000, nil)
		if err != nil {
			t.Fatalf("%s LoadChartData: %v", tk, err)
		}
		loadWall := time.Since(start)
		t.Logf("MEASURE %s chart: rows=%d wall=%v heap_delta=%dKB", tk, len(full["timestamp"]), loadWall, heapDelta(before))

		ts := full["timestamp"]
		if len(ts) == 0 {
			t.Fatalf("%s: no timestamps", tk)
		}
		since := ts[len(ts)-1] - 2

		start = time.Now()
		for i := 0; i < 50; i++ {
			if _, _, err := dl.LoadChartData(tk, date, 30000, &since); err != nil {
				t.Fatalf("%s incremental: %v", tk, err)
			}
		}
		t.Logf("MEASURE %s incremental x50: avg=%v", tk, time.Since(start)/50)

		start = time.Now()
		snap, err := dl.LoadProfile(tk, date, nil, nil)
		if err != nil {
			t.Fatalf("%s LoadProfile: %v", tk, err)
		}
		t.Logf("MEASURE %s profile newest: layers=%d wall=%v", tk, len(snap.Profiles), time.Since(start))

		two := measureReplay(dl, tk, date, ts, 200, []string{"classic_zero", "gamma_zero"})
		all := measureReplay(dl, tk, date, ts, 50, nil)
		t.Logf("MEASURE %s replay 2 layers: avg=%v worst=%v", tk, two.avg, two.worst)
		t.Logf("MEASURE %s replay all layers: avg=%v worst=%v", tk, all.avg, all.worst)

		start = time.Now()
		if _, err := dl.LoadTickerData(tk, date); err != nil {
			t.Fatalf("%s LoadTickerData: %v", tk, err)
		}
		t.Logf("MEASURE %s latest row: wall=%v", tk, time.Since(start))
	}
}

type replayTiming struct{ avg, worst time.Duration }

// measureReplay loads a profile at steps evenly spaced across ts.
func measureReplay(dl *DataLoader, ticker string, date time.Time, ts ChartSeries, steps int, endpoints []string) replayTiming {
	if steps > len(ts) {
		steps = len(ts)
	}
	if steps < 1 {
		steps = 1
	}
	stride := len(ts) / steps
	if stride < 1 {
		stride = 1
	}
	var total, worst time.Duration
	n := 0
	for i := 0; i < len(ts); i += stride {
		at := ts[i]
		start := time.Now()
		_, _ = dl.LoadProfile(ticker, date, &at, endpoints)
		d := time.Since(start)
		total += d
		if d > worst {
			worst = d
		}
		n++
	}
	if n == 0 {
		return replayTiming{}
	}
	return replayTiming{avg: total / time.Duration(n), worst: worst}
}

// TestMGTMeasureWrite reproduces the §3.2 write table: 120 one-second samples
// per ticker carrying a real ES_SPX ladder each, for 1, 8 and 30 tickers.
func TestMGTMeasureWrite(t *testing.T) {
	dir := os.Getenv("MGT_BENCH_DIR")
	if dir == "" {
		t.Skip("set MGT_BENCH_DIR to a folder holding Tickers 12.02.2026/{SPX,ES_SPX} copies")
	}
	loc := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	benchDayFolder(t, dir, date)

	// Pull 120 real ladders 7 s apart from the ES_SPX copy, read-only. A full
	// ladder snapshot is ~59 KB of JSON once decoded, and the writer keeps its
	// own copies, so this test is deliberately small: 60 ladders, not 120, and
	// the seed slice is dropped before each write run.
	readSettings := benchSettings(dir)
	reader := NewDataLoader(readSettings, func(string, string) {})
	t.Cleanup(func() { _ = reader.Close() })
	base := float64(time.Date(2026, 12, 2, 15, 0, 0, 0, loc).Unix())
	var snaps []map[string]interface{}
	for i := 0; i < 120 && len(snaps) < 120; i++ {
		at := base + float64(7*i)
		snap, err := reader.LoadProfile("ES_SPX", date, &at, nil)
		if err != nil {
			t.Fatalf("seed ladder %d: %v", i, err)
		}
		if len(snap.Profiles) == 0 {
			continue
		}
		profiles := make(map[string]interface{}, len(snap.Profiles))
		for ep, raw := range snap.Profiles {
			profiles[ep] = raw
		}
		snaps = append(snaps, profiles)
	}
	if len(snaps) == 0 {
		t.Skip("no ladder snapshots could be read from the fixture")
	}
	_ = reader.Close()
	t.Logf("MEASURE seeded %d ladder snapshots", len(snaps))

	// Real ticker names: DBPath rejects anything not in config.KnownTickers.
	allTickers := config.KnownTickerList
	// The Opus §3.2 cases: default 5 s cadence at 1, 8 and 30 tickers, plus the
	// 1 s cadence at 30. The full cross would allocate tens of GB here.
	cases := []struct{ tickers, cadence int }{
		{1, 5}, {8, 5}, {30, 5}, {30, 1},
	}
	for _, c := range cases {
		{
			tickers, cadence := c.tickers, c.cadence
			// A fixed dir under the system temp, not t.TempDir: the writer's
			// background flusher and pool checkpoint touch files after Close
			// returns, and t.TempDir cleanup races that. Removed by cleanup below.
			outDir, err := os.MkdirTemp("", "mgt-bench-write-*")
			if err != nil {
				t.Fatalf("temp dir: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(outDir) })
			settings := benchSettings(outDir)
			settings.ProfileSampleSeconds = cadence
			var writeErrs int
			dw := NewDataWriter(settings, func(msg, cat string) {
				if cat == "error" {
					writeErrs++
					if writeErrs <= 3 {
						t.Logf("writer error: %s", msg)
					}
				}
			})
			names := make([]string, tickers)
			for i := range names {
				names[i] = allTickers[i%len(allTickers)]
			}

			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			// Enqueue every sample, then Close, which flushes synchronously. An
			// active ticker fires an async flush per write, and a synchronous
			// FlushTicker here would then find an empty queue: timing the write
			// means timing enqueue+Close, with the async flushes folded in.
			start := time.Now()
			for i := 0; i < len(snaps); i++ {
				for _, tk := range names {
					data := map[string]interface{}{
						"spot":          7400.0,
						"zero_gamma":    42.0,
						"major_pos_vol": 10.0,
						"profiles":      snaps[i],
					}
					if err := dw.WriteDataEntry(tk, base+float64(i), data, false); err != nil {
						t.Fatalf("write %s: %v", tk, err)
					}
				}
			}
			if err := dw.Close(); err != nil {
				t.Fatalf("close writer: %v", err)
			}
			wall := time.Since(start)
			runtime.ReadMemStats(&after)
			runtime.GC()
			// Day folders are "<root> MM.DD.YYYY" beside the configured root, so
			// the bytes live under outDir, not under "<outDir>/Tickers".
			if _, err := os.Stat(outDir); err != nil {
				t.Fatalf("bench dir missing after writes: %v", err)
			}

			var onDisk int64
			_ = filepath.Walk(outDir, func(_ string, info os.FileInfo, err error) error {
				if err == nil && info != nil && !info.IsDir() {
					onDisk += info.Size()
				}
				return nil
			})
			// Per ticker-second: one sample for one ticker is one ticker-second,
			// so divide the wall by samples × tickers.
			perTickerSec := wall / time.Duration(len(snaps)*tickers)
			t.Logf("MEASURE write cadence=%ds tickers=%d wall=%v per_ticker_sec=%v alloc=%dMB on_disk=%dKB",
				cadence, tickers, wall, perTickerSec, (after.TotalAlloc-before.TotalAlloc)>>20, onDisk>>10)
		}
	}
}

// Close must be idempotent: a test or an error path that closes twice must not
// panic on a closed stop channel. The benchmark harness closes per case, and the
// app closes on shutdown, so a second Close is reachable.
func TestCloseIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	if err := dw.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := dw.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func heap() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func heapDelta(before uint64) int64 {
	return (int64(heap()) - int64(before)) >> 10
}
