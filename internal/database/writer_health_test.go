package database

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// MGT-019: a successful write advances lastCommitted; a failed write increments
// writeErrors and leaves lastCommitted where it was, so a stopped writer is
// visible instead of silent.
func TestWriterHealthTracksCommitAndErrors(t *testing.T) {
	dir, err := os.MkdirTemp("", "writer-health-*")
	if err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() {
		_ = dw.Close()
		_ = os.RemoveAll(dir)
	})
	et := utils.GetMarketTimezone()
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())

	// A successful write through the queue.
	dw.Enqueue(WriteRequest{Ticker: "SPX", Timestamp: base, Data: map[string]interface{}{"spot": 7400.0}})
	waitCommitted(t, dw, "SPX", base)

	h := dw.WriterHealthSnapshot()
	if h.LastCommitted["SPX"] != base {
		t.Fatalf("lastCommitted = %v, want %v", h.LastCommitted["SPX"], base)
	}
	if h.WriteErrors["SPX"] != 0 {
		t.Fatalf("writeErrors = %d, want 0", h.WriteErrors["SPX"])
	}

	// Inject a chart-write failure: writeAndRecord (the queue worker's path)
	// records it and must not advance lastCommitted.
	dw.failNextWrite.Store(true)
	dw.writeAndRecord(WriteRequest{Ticker: "SPX", Timestamp: base + 1, Data: map[string]interface{}{"spot": 7401.0}})
	if dw.WriterHealthSnapshot().WriteErrors["SPX"] == 0 {
		t.Fatal("write error was not recorded")
	}
	// lastCommitted must not have advanced past the last successful commit.
	if got := dw.WriterHealthSnapshot().LastCommitted["SPX"]; got > base {
		t.Fatalf("lastCommitted advanced to %v on a failed write (base %v)", got, base)
	}
}

// D1: a real flush failure must reach the health counters. The injected-failure
// test above proves the counters move when WriteDataEntry itself errors, but the
// live path queues the sample and flushes asynchronously, so a flush that cannot
// create its file used to be logged and nothing more: lastCommitted advanced on
// queueing and writeErrors stayed 0, and the health chip never turned red.
//
// The data root's parent is a file, so the day folder cannot be created and
// every flush is a genuine failure. After 1.5 s the failure must be counted and
// no sample may be reported committed.
func TestWriterHealthReportsRealFlushFailures(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{DataDirectory: filepath.Join(blocker, "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	for i := 0; i < 3; i++ {
		dw.Enqueue(WriteRequest{
			Ticker:    "SPX",
			Timestamp: base + float64(i),
			Data:      map[string]interface{}{"spot": 7400.0 + float64(i)},
			IsActive:  true,
		})
	}

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) && dw.WriterHealthSnapshot().WriteErrors["SPX"] == 0 {
		time.Sleep(10 * time.Millisecond)
	}

	h := dw.WriterHealthSnapshot()
	if h.WriteErrors["SPX"] == 0 {
		t.Fatalf("writeErrors = 0 after 1.5s with an unwritable root: a failed flush was logged but not counted")
	}
	if ts, ok := h.LastCommitted["SPX"]; ok {
		t.Fatalf("lastCommitted = %v, want unset: no sample reached disk, so none is committed", ts)
	}
}

func waitCommitted(t *testing.T, dw *DataWriter, ticker string, want float64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if dw.WriterHealthSnapshot().LastCommitted[ticker] >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lastCommitted for %s never reached %v", ticker, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
