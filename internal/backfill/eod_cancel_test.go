package backfill

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A cancelled context must let RunEOD return promptly instead of parsing the
// rest of the current archive entry. A real entry has millions of samples, so a
// quit would otherwise wait for all of them.
func TestRunEODReturnsPromptlyWhenCancelledMidEntry(t *testing.T) {
	dir := t.TempDir()
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)

	// One large entry so cancellation lands mid-entry, not between entries.
	const samples = 400000
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entry, err := zw.Create("SPX/classic/gex_zero/SPX_2026-11-17.json.gz")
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
	archive := buf.Bytes()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	}))
	defer server.Close()

	settings := eodTestSettings(t, dir, "SPX")
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()

	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel once the parse is well into the huge entry. Pre-fix (no ctx poll
	// in the parse loop or the visit) this keeps visiting every one of the 400k
	// samples; post-fix it stops within one check interval.
	visited := 0
	manager.eodVisitHook = func(endpoint string, sample api.HistorySample) {
		visited++
		if visited == 1000 {
			cancel()
		}
	}

	done := make(chan Report, 1)
	go func() { done <- manager.RunEOD(ctx, date) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("RunEOD did not return after cancel; the parse ignored ctx")
	}

	// A prompt stop visits a small prefix of the entry, not the whole thing.
	if visited >= samples/2 {
		t.Fatalf("visited %d of %d samples after cancel; the parse must stop mid-entry", visited, samples)
	}
}
