package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// R28-9: an archive entry naming another ticker must not land in the requested
// ticker's day.
func TestReadEODArchiveRejectsOtherTickerEntries(t *testing.T) {
	archive := buildTestArchive(t, map[string]string{
		"QQQ/classic/gex_zero/QQQ_2026-11-17.json.gz": `{"timestamp":1700000000,"spot":6000}` + "\n",
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Write(archive)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	visits := 0
	if _, err := client.ReadEODArchive(context.Background(), "SPX", "2026-11-17", func(endpoint string, sample HistorySample) error {
		visits++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if visits != 0 {
		t.Fatalf("visited %d sample(s) from another ticker's archive", visits)
	}
}
