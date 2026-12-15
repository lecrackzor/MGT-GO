package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Empty ladder arrays in a non-zip stream carry no ladder data; they must not
// be refused as if a ladder would be dropped.
func TestReadEODArchiveNonZipStreamWithEmptyLadders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"timestamp":1700000000,"spot":6000,"strikes":[],"mini_contracts":[]}` + "\n"))
	}))
	defer server.Close()
	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()

	visited := 0
	_, err := client.ReadEODArchive(context.Background(), "SPX", "", func(string, HistorySample) error {
		visited++
		return nil
	})
	if err != nil {
		t.Fatalf("empty ladder arrays refused: %v", err)
	}
	if visited != 1 {
		t.Fatalf("visited = %d, want 1", visited)
	}
}
