package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// eodArchiveFixture returns the end-of-day archive the benchmarks serve. It is
// the real NDX archive for 2026-12-04 by default, trimmed to its first 1200
// one-second samples (20 minutes) so it can live in testdata. Set
// MGT_EOD_ARCHIVE to serve the full 85 MB archive instead.
func eodArchiveFixture(b *testing.B) []byte {
	b.Helper()
	path := os.Getenv("MGT_EOD_ARCHIVE")
	if path == "" {
		path = filepath.Join("testdata", "ndx_2026-12-04_classic_gex_zero.zip")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		b.Fatalf("read archive fixture %s: %v", path, err)
	}
	return data
}

// eodFixtureDate is the session the saved archive belongs to.
func eodFixtureDate() time.Time {
	return time.Date(2026, 12, 4, 0, 0, 0, 0, utils.GetMarketTimezone())
}

// eodArchiveServer serves one archive for every ticker path the pipeline asks
// for, so a pass-level run needs no network and no quota.
func eodArchiveServer(b *testing.B, archive []byte) *httptest.Server {
	b.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="NDX_2026-12-04.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	b.Cleanup(srv.Close)
	return srv
}

// benchmarkSettings is the recovery configuration the benchmarks use: exactly
// the tiers the archive carries, a fresh data directory, and the default 5 s
// ladder cadence.
func benchmarkSettings(dir, ticker string) *config.Settings {
	return &config.Settings{
		DataDirectory:        dir,
		APISubscriptionTiers: []string{"classic", "state"},
		CollectAllEndpoints:  true,
		EODBackfillEnabled:   true,
		EODMaxLadderMB:       200,
		TickerConfigs:        map[string]config.TickerConfig{ticker: {CollectionEnabled: true}},
	}
}

// heapSampler records the peak in-use heap while a benchmark step runs.
type heapSampler struct {
	stop chan struct{}
	done chan struct{}
	peak uint64
}

func startHeapSampler() *heapSampler {
	s := &heapSampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		var stats runtime.MemStats
		for {
			runtime.ReadMemStats(&stats)
			if stats.HeapAlloc > atomic.LoadUint64(&s.peak) {
				atomic.StoreUint64(&s.peak, stats.HeapAlloc)
			}
			select {
			case <-s.stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	return s
}

func (s *heapSampler) finish() uint64 {
	close(s.stop)
	<-s.done
	return atomic.LoadUint64(&s.peak)
}

// BenchmarkEODTicker times the real per-ticker archive pipeline:
// recoverTickerEOD with no network (the archive comes from an httptest server)
// and no quota, including the ladder decode, the cadence/coverage filter and the
// SQLite writes.
//
//	go test ./internal/backfill -run '^$' -bench BenchmarkEODTicker -benchtime 1x \
//	    -cpuprofile cpu.out -memprofile mem.out
func BenchmarkEODTicker(b *testing.B) {
	archive := eodArchiveFixture(b)
	srv := eodArchiveServer(b, archive)
	date := eodFixtureDate()

	// One client for every iteration; only the per-ticker state is rebuilt.
	client := api.NewClient("bench-key", func(string, string) {})
	client.SetBaseURL(srv.URL)
	b.Cleanup(client.Close)

	b.SetBytes(int64(len(archive)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dir := filepath.Join(b.TempDir(), "Tickers")
		settings := benchmarkSettings(dir, "NDX")
		writer := database.NewDataWriter(settings, func(string, string) {})
		manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
		store := newStateStore(filepath.Join(dir, "eod-state.json"))

		sampler := startHeapSampler()
		got := manager.recoverTickerEOD(context.Background(), settings, store, "NDX", date)
		peak := sampler.finish()

		_ = writer.Close()
		if got.err != nil {
			b.Fatalf("recoverTickerEOD: %v", got.err)
		}
		b.ReportMetric(float64(peak)/(1<<20), "peak-heap-MB")
		b.ReportMetric(float64(got.scalars), "scalars")
		b.ReportMetric(float64(got.ladders), "ladders")
	}
}

// BenchmarkEODPass runs a full archive pass (RunEOD) over N tickers, all served
// from saved archives by an httptest server, so download, decode, parse and
// writes are exercised together. The worker count is eodWorkers.
//
// Reproducible at a chosen worker count, e.g.:
//
//	MGT_EOD_WORKERS=12 MGT_EOD_TICKERS=16 \
//	  go test ./internal/backfill -run '^$' -bench BenchmarkEODPass -benchtime 1x
//
// MGT_EOD_ARCHIVE_DIR, when set, serves one <TICKER>.zip per ticker; otherwise
// every ticker is served the single saved archive.
func BenchmarkEODPass(b *testing.B) {
	if v := os.Getenv("MGT_EOD_WORKERS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			b.Fatalf("MGT_EOD_WORKERS=%q: want a positive integer", v)
		}
		previous := eodWorkers
		eodWorkers = n
		b.Cleanup(func() { eodWorkers = previous })
	}
	date := eodFixtureDate()
	tickers := benchmarkTickers()
	// When one archive is served for every ticker, hold it once. With a
	// per-ticker archive directory it is read from disk per request and never
	// held, so the benchmark measures the pass's memory instead of the
	// harness's: 16 copies of an 85 MB archive would be 1.4 GB of pure test
	// fixture sitting in the heap the whole run.
	totalBytes := int64(0)
	archiveDir := os.Getenv("MGT_EOD_ARCHIVE_DIR")
	shared := []byte(nil)
	if archiveDir == "" {
		shared = eodArchiveFixture(b)
		totalBytes = int64(len(shared)) * int64(len(tickers))
	} else {
		for _, ticker := range tickers {
			info, err := os.Stat(filepath.Join(archiveDir, ticker+".zip"))
			if err != nil {
				b.Fatalf("stat archive for %s: %v", ticker, err)
			}
			totalBytes += info.Size()
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ticker := tickerFromEODPath(r.URL.Path)
		if ticker == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="NDX_2026-12-04.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		if archiveDir == "" {
			_, _ = w.Write(shared)
			return
		}
		http.ServeFile(w, r, filepath.Join(archiveDir, ticker+".zip"))
	}))
	b.Cleanup(srv.Close)

	client := api.NewClient("bench-key", func(string, string) {})
	client.SetBaseURL(srv.URL)
	b.Cleanup(client.Close)

	b.SetBytes(totalBytes)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dir := filepath.Join(b.TempDir(), "Tickers")
		settings := benchmarkSettings(dir, tickers[0])
		settings.TickerConfigs = make(map[string]config.TickerConfig, len(tickers))
		for _, ticker := range tickers {
			settings.TickerConfigs[ticker] = config.TickerConfig{CollectionEnabled: true}
		}
		writer := database.NewDataWriter(settings, func(string, string) {})
		manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

		sampler := startHeapSampler()
		started := time.Now()
		report := manager.RunEOD(context.Background(), date)
		elapsed := time.Since(started)
		peak := sampler.finish()
		_ = writer.Close()

		if report.LastError != "" {
			b.Fatalf("pass: %s", report.LastError)
		}
		if report.Tickers != len(tickers) {
			b.Fatalf("pass tickers = %d, want %d", report.Tickers, len(tickers))
		}
		b.ReportMetric(float64(len(tickers))/elapsed.Seconds(), "tickers/s")
		b.ReportMetric(float64(elapsed.Milliseconds())/float64(len(tickers)), "ms/ticker")
		b.ReportMetric(float64(peak)/(1<<20), "peak-heap-MB")
	}
}

// benchmarkTickers is the pass queue. Real tickers so DBPath accepts them.
func benchmarkTickers() []string {
	return []string{
		"SPX", "NDX", "SPY", "QQQ", "AAPL", "MSFT", "NVDA", "AMZN",
		"META", "GOOGL", "TSLA", "AMD", "AVGO", "IWM", "DIA", "RUT",
	}
}

// tickerFromEODPath reads the ticker out of /hist/eod/{ticker}.
func tickerFromEODPath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 3 && parts[0] == "hist" && parts[1] == "eod" {
		return parts[2]
	}
	return ""
}
