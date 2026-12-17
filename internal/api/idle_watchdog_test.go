package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A live-but-slow stream must not trip the idle watchdog. The watchdog only
// aborts when no bytes arrive for historyReadIdleTimeout; a stream that keeps
// producing bytes, even slowly, has to be read to completion. Each gap here is
// under the idle limit while the total span is well over it, so a watchdog that
// measured total duration instead of time-since-last-byte would fail this.
func TestIdleWatchdogKeepsSlowButLiveStream(t *testing.T) {
	const chunks = 5
	const gap = 2 * time.Second // < historyReadIdleTimeout (5s)
	if gap >= historyReadIdleTimeout {
		t.Fatalf("test gap %v must stay under the idle limit %v", gap, historyReadIdleTimeout)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("test server cannot flush")
		}
		for i := 0; i < chunks; i++ {
			if i > 0 {
				time.Sleep(gap)
			}
			fmt.Fprintf(w, `{"timestamp":%d,"spot":6000}`+"\n", 1700000000+i)
			flusher.Flush()
		}
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	defer client.Close()
	client.SetBaseURL(server.URL)

	started := time.Now()
	samples, err := client.FetchIntradayHistory(context.Background(), "SPX", "classic", "gex_zero", 1, 2)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("a slow but live stream failed after %v: %v", elapsed, err)
	}
	if len(samples) != chunks {
		t.Fatalf("read %d of %d samples from a live stream", len(samples), chunks)
	}
	// The whole read outlasts the idle limit; only per-chunk spacing keeps it alive.
	if elapsed < historyReadIdleTimeout {
		t.Fatalf("read finished in %v, shorter than the %v idle limit; the test did not exercise it", elapsed, historyReadIdleTimeout)
	}
}

// The EOD archive route gets its own, longer idle bound than the intraday
// stream: the server may need several seconds before it starts sending a large
// zip. A pause longer than the stream limit but shorter than the archive limit
// must still succeed, while a stall past the archive limit is still aborted.
func TestEODArchiveUsesLongerIdleTimeoutThanHistoryStream(t *testing.T) {
	if archiveReadIdleTimeout <= historyReadIdleTimeout {
		t.Fatalf("archive idle timeout %v must exceed the stream idle timeout %v", archiveReadIdleTimeout, historyReadIdleTimeout)
	}
	const historyLimit = 40 * time.Millisecond
	const archiveLimit = 250 * time.Millisecond
	oldHistory := historyReadIdleTimeout
	historyReadIdleTimeout = historyLimit
	t.Cleanup(func() { historyReadIdleTimeout = oldHistory })

	archive := buildSingleEntryArchive(t, "SPX/classic/gex_zero/SPX_2026-11-17.json.gz", 1)
	serve := func(delay time.Duration) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
			w.Header().Set("Content-Type", "application/zip")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush() // send headers now, body later
			}
			time.Sleep(delay)
			w.Write(archive)
		}))
	}

	t.Run("pause past the stream limit is allowed", func(t *testing.T) {
		server := serve(120 * time.Millisecond)
		defer server.Close()

		client := NewClient("test-key", func(string, string) {})
		defer client.Close()
		client.SetBaseURL(server.URL)
		client.SetArchiveIdleTimeout(archiveLimit)

		seen := 0
		if _, err := client.ReadEODArchive(context.Background(), "SPX", "", func(string, HistorySample) error {
			seen++
			return nil
		}); err != nil {
			t.Fatalf("archive with a %v delay was aborted: %v", 120*time.Millisecond, err)
		}
		if seen == 0 {
			t.Fatal("archive read no samples")
		}
	})

	t.Run("stall past the archive limit is aborted", func(t *testing.T) {
		server := serve(400 * time.Millisecond)
		defer server.Close()

		client := NewClient("test-key", func(string, string) {})
		defer client.Close()
		client.SetBaseURL(server.URL)
		client.SetArchiveIdleTimeout(archiveLimit)

		started := time.Now()
		_, err := client.ReadEODArchive(context.Background(), "SPX", "", func(string, HistorySample) error { return nil })
		if err == nil {
			t.Fatal("an archive stalled past the idle limit was accepted")
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want a cancellation from the idle watchdog", err)
		}
		if elapsed := time.Since(started); elapsed < archiveLimit {
			t.Fatalf("aborted after %v, before the %v archive idle limit", elapsed, archiveLimit)
		}
	})
}

// A slow visitor (for example a SQLite chunk write) must not be mistaken for a
// stalled stream: the idle timer is paused while the visitor runs, so a write
// longer than historyReadIdleTimeout does not cancel the rest of the response.
func TestIdleWatchdogPausedDuringSlowVisit(t *testing.T) {
	oldLimit := historyReadIdleTimeout
	historyReadIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { historyReadIdleTimeout = oldLimit })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("test server cannot flush")
		}
		fmt.Fprint(w, `{"timestamp":1700000000,"spot":6000}`+"\n")
		flusher.Flush()
		time.Sleep(300 * time.Millisecond) // gap alone is < idle limit after the visit pause ends
		fmt.Fprint(w, `{"timestamp":1700000001,"spot":6001}`+"\n")
		flusher.Flush()
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	defer client.Close()
	client.SetBaseURL(server.URL)

	var seen int
	err := client.FetchIntradayHistoryStream(context.Background(), "SPX", "classic", "gex_zero", 1, 2, func(HistorySample) error {
		seen++
		if seen == 1 {
			time.Sleep(250 * time.Millisecond) // longer than the idle limit
		}
		return nil
	})
	if err != nil {
		t.Fatalf("slow visitor cancelled the stream: %v", err)
	}
	if seen != 2 {
		t.Fatalf("read %d samples, want 2", seen)
	}
}

// The watchdog's clock starts at the response headers, so a body whose first
// byte is later than the idle limit must be aborted, and one that arrives just
// inside it must be accepted. This pins the 5 s boundary from headers to first
// body byte in both directions.
func TestIdleWatchdogFirstByteDelayBoundary(t *testing.T) {
	serve := func(delay time.Duration) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush() // send headers now, body later
			}
			time.Sleep(delay)
			fmt.Fprint(w, `{"timestamp":1700000000,"spot":6000}`+"\n")
		}))
	}

	t.Run("first byte just inside the limit", func(t *testing.T) {
		server := serve(historyReadIdleTimeout / 2)
		defer server.Close()

		client := NewClient("test-key", func(string, string) {})
		defer client.Close()
		client.SetBaseURL(server.URL)

		samples, err := client.FetchIntradayHistory(context.Background(), "SPX", "classic", "gex_zero", 1, 2)
		if err != nil {
			t.Fatalf("first byte inside the limit was aborted: %v", err)
		}
		if len(samples) != 1 {
			t.Fatalf("read %d samples, want 1", len(samples))
		}
	})

	t.Run("first byte past the limit", func(t *testing.T) {
		server := serve(historyReadIdleTimeout + time.Second)
		defer server.Close()

		client := NewClient("test-key", func(string, string) {})
		defer client.Close()
		client.SetBaseURL(server.URL)

		started := time.Now()
		_, err := client.FetchIntradayHistory(context.Background(), "SPX", "classic", "gex_zero", 1, 2)
		if err == nil {
			t.Fatal("a body whose first byte arrived past the idle limit was accepted")
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want a cancellation from the idle watchdog", err)
		}
		if elapsed := time.Since(started); elapsed < historyReadIdleTimeout {
			t.Fatalf("aborted after %v, before the %v first-byte limit", elapsed, historyReadIdleTimeout)
		}
	})
}
