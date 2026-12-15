package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A non-zip single JSON stream has no endpoint name to attach ladders to; the
// fallback must fail instead of silently dropping them and settling the day.
func TestReadEODArchiveNonZipStreamWithLaddersFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"timestamp":1700000000,"spot":6000,"strikes":[[6000,1,0]]}` + "\n"))
	}))
	defer server.Close()
	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()

	_, err := client.ReadEODArchive(context.Background(), "SPX", "", func(string, HistorySample) error {
		return nil
	})
	if err == nil {
		t.Fatal("non-zip stream with ladders was accepted; the ladder would be silently dropped")
	}
	if !strings.Contains(err.Error(), "ladder") {
		t.Fatalf("error = %v, want ladder refusal", err)
	}
}
