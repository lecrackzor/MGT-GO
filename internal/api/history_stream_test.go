package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// R15-11: callers that process a long history span incrementally must not be
// forced to hold every decoded sample in memory. The stream form visits each
// sample as it is decoded; the slice form remains a thin wrapper.
func TestFetchIntradayHistoryStreamVisitsSamples(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		fmt.Fprintln(w, `{"timestamp":1700000000,"spot":6000,"strikes":[[6000,1,2,[9,8,7,6,5]]]}`)
		fmt.Fprintln(w, `{"timestamp":1700000001,"spot":6001}`)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)

	var seen []float64
	err := client.FetchIntradayHistoryStream(context.Background(), "SPX", "classic", "gex_zero", 1, 2, func(sample HistorySample) error {
		seen = append(seen, sample.Timestamp)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != 1700000000 || seen[1] != 1700000001 {
		t.Fatalf("visited timestamps = %v, want both samples", seen)
	}

	samples, err := client.FetchIntradayHistory(context.Background(), "SPX", "classic", "gex_zero", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 {
		t.Fatalf("slice form returned %d samples, want 2", len(samples))
	}
}
