package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Ladder data nested under profiles in a non-zip stream is still ladder data
// that cannot be assigned an endpoint, so it must be refused.
func TestReadEODArchiveNonZipNestedProfilesLadderFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"timestamp":1700000000,"spot":6000,"profiles":{"classic_zero":{"strikes":[[6000,1,0]]}}}` + "\n"))
	}))
	defer server.Close()
	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()

	_, err := client.ReadEODArchive(context.Background(), "SPX", "", func(string, HistorySample) error {
		return nil
	})
	if err == nil {
		t.Fatal("non-zip stream with nested ladder was accepted")
	}
}
