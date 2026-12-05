package api

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// buildSingleEntryArchive builds a zip with one gzipped NDJSON entry holding
// `samples` snapshots. One huge entry is the case where a per-entry ctx check
// is not enough: the parse loop must poll ctx itself.
func buildSingleEntryArchive(t *testing.T, name string, samples int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entry, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(entry)
	for i := 0; i < samples; i++ {
		if _, err := fmt.Fprintf(gz, `{"timestamp":%d,"spot":6000}`+"\n", 1700000000+i); err != nil {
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

// A cancelled context must stop the parse promptly instead of draining the
// current archive entry. Before the fix the parse loop never polled ctx, so a
// quit waited for the whole entry (millions of samples on a real archive).
func TestReadEODArchiveStopsMidEntryOnCancel(t *testing.T) {
	const samples = 200000
	archive := buildSingleEntryArchive(t, "SPX/classic/gex_zero/SPX_2026-11-17.json.gz", samples)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	defer client.Close()
	client.SetBaseURL(server.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	seen := 0
	_, err := client.ReadEODArchive(ctx, "SPX", "", func(endpoint string, sample HistorySample) error {
		seen++
		if seen == 500 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// It must stop soon after the cancel, not drain the entry.
	if seen >= samples/2 {
		t.Fatalf("parse visited %d of %d samples after cancel; it must stop promptly", seen, samples)
	}
}

// Cancelling while the archive body is being parsed must return promptly. The
// body is spooled to a local file first, so the request context no longer
// aborts the read: only a ctx poll inside the parse loop can stop it. Without
// one the parse drains the whole entry, which on a real archive is millions of
// samples. Per-sample work here is sized so a full drain takes far longer than
// the bound below.
func TestReadEODArchiveReturnsPromptlyWhenCancelledMidBody(t *testing.T) {
	const samples = 60000
	archive := buildSingleEntryArchive(t, "SPX/classic/gex_zero/SPX_2026-11-17.json.gz", samples)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	defer client.Close()
	client.SetBaseURL(server.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	seen := 0
	started := time.Now()
	_, err := client.ReadEODArchive(ctx, "SPX", "", func(string, HistorySample) error {
		seen++
		if seen == 50 {
			cancel()
		}
		// 60k samples at 100us each is ~6 s to drain; the poll must stop
		// within a sample or two of the cancel.
		time.Sleep(100 * time.Microsecond)
		return nil
	})
	elapsed := time.Since(started)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled after a mid-body cancel", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("returned after %v; a mid-body cancel must stop the parse promptly, not drain the entry", elapsed)
	}
	if seen >= samples/2 {
		t.Fatalf("visited %d of %d samples after cancel; the parse must stop mid-body", seen, samples)
	}
}
