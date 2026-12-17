package backfill

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// A transient profile-coverage failure must not write the gap's scalar rows:
// doing so would make missingRanges treat the window as complete and no later
// intraday sweep would retry the ladders. The fill aborts before fetching and
// the next sweep retries the same window.
func TestIntradayTransientCoverageFailureDoesNotCloseTheGap(t *testing.T) {
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 12, 4, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	base := float64(open.Unix()) + 60

	dir := filepath.Join(t.TempDir(), "Tickers")
	settings := &config.Settings{
		DataDirectory:                      dir,
		APISubscriptionTiers:               []string{"classic", "state"},
		CollectAllEndpoints:                true,
		IntradayFillMinGapSeconds:          45,
		IntradayFillMaxRequestsPerCategory: 0,
		ProfileSampleSeconds:               5,
		TickerConfigs:                      map[string]config.TickerConfig{"SPX": {CollectionEnabled: true}},
	}
	chartPath := database.DBPath(dir, "SPX", date, nil, "backfill")
	profilePath := database.ProfileDBPath(chartPath)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0700); err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("sqlite", profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE endpoint_profile (x INTEGER)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	seed.Close()

	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	err = manager.fillTickerIntraday(context.Background(), settings, "SPX", date, base+19, &Report{})
	if err == nil || !strings.Contains(err.Error(), "live profile coverage") {
		t.Fatalf("fillTickerIntraday err = %v, want transient coverage failure", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("coverage failure still made %d history request(s)", requests.Load())
	}
	if _, statErr := os.Stat(chartPath); !os.IsNotExist(statErr) {
		t.Fatalf("chart file exists after aborted fill (stat err %v); the gap would look closed", statErr)
	}
}
