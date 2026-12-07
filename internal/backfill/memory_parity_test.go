package backfill

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
)

// TestFlushedFillsEqualBufferedFills is the correctness gate for the write-
// through ring buffer: for one archive, the ladders a write-through recovery
// flushes must be exactly the ladders the old buffer-the-whole-day recovery
// would have written. It runs the real pipeline twice on the NDX fixture, once
// through recoverTickerEOD (which now flushes per endpoint chunk) and once
// through a reference that does what the old code did — collect every kept
// ladder in memory, then write them in one batch at the end — and compares the
// two days as full ladders, not as stored bytes, so the storage encoding (chain
// ids, keyframe positions, delta windows) is allowed to differ while the content
// must not.
func TestFlushedFillsEqualBufferedFills(t *testing.T) {
	archive, err := os.ReadFile(filepath.Join("testdata", "ndx_2026-12-04_classic_gex_zero.zip"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	date := eodFixtureDate()

	// Both runs seed the same live chain, so coverage skips the same timestamps.
	run := func(t *testing.T, buffered bool) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "Tickers")
		settings := &config.Settings{
			DataDirectory:        dir,
			APISubscriptionTiers: []string{"classic", "state"},
			CollectAllEndpoints:  true,
			EODBackfillEnabled:   true,
			EODMaxLadderMB:       200,
			TickerConfigs:        map[string]config.TickerConfig{"NDX": {CollectionEnabled: true}},
		}
		seedLiveLadderTimestamps(t, settings, date, "classic_zero", fixtureBase, 1200, 12)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Disposition", `attachment; filename="NDX_2026-12-04.zip"`)
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(archive)
		}))
		defer srv.Close()

		client := api.NewClient("test-key", func(string, string) {})
		client.SetBaseURL(srv.URL)
		defer client.Close()
		writer := database.NewDataWriter(settings, func(string, string) {})
		manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})
		store := newStateStore(filepath.Join(dir, "eod-state.json"))

		if buffered {
			recoverBufferedForTest(t, manager, settings, store, "NDX", date)
		} else {
			if got := manager.recoverTickerEOD(context.Background(), settings, store, "NDX", date); got.err != nil {
				t.Fatalf("recoverTickerEOD: %v", got.err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close writer: %v", err)
		}
		return database.DBPath(dir, "NDX", date, nil, "backfill")
	}

	chartPath := run(t, false)
	got, err := database.ReadRecoveredFills(chartPath)
	if err != nil {
		t.Fatalf("read flushed fills: %v", err)
	}

	bufferedPath := run(t, true)
	want, err := database.ReadRecoveredFills(bufferedPath)
	if err != nil {
		t.Fatalf("read buffered fills: %v", err)
	}

	if len(want) == 0 {
		t.Fatal("buffered reference wrote no fills; the fixture or the seed is wrong")
	}
	if len(got) != len(want) {
		t.Fatalf("flushed %d ladders, buffered %d: the ring buffer changed the number of kept ladders", len(got), len(want))
	}
	for i := range want {
		if got[i].Endpoint != want[i].Endpoint || got[i].Timestamp != want[i].Timestamp {
			t.Fatalf("ladder %d: flushed %s@%v, buffered %s@%v", i, got[i].Endpoint, got[i].Timestamp, want[i].Endpoint, want[i].Timestamp)
		}
		if !bytes.Equal(got[i].Payload, want[i].Payload) {
			t.Fatalf("ladder %s@%v differs:\n flushed  %s\n buffered %s", want[i].Endpoint, want[i].Timestamp, got[i].Payload, want[i].Payload)
		}
	}
}

// recoverBufferedForTest is the pre-ring-buffer recovery: it parses the whole
// archive, keeps every kept ladder in one slice and writes them in a single
// batch. It mirrors the old recoverTickerEOD body so the parity test compares
// against the actual previous behaviour rather than a re-derivation of it.
func recoverBufferedForTest(t *testing.T, m *Manager, settings *config.Settings, store *stateStore, ticker string, date time.Time) {
	t.Helper()
	open, closeAt := sessionBounds(date)
	cadence := database.ProfileSampleSeconds(settings)
	profilePath := database.ProfileDBPath(database.DBPath(settings.DataDirectory, ticker, date, nil, "backfill"))

	scalars := make(map[float64]map[string]interface{})
	scalarRanks := make(map[float64]map[string]int)
	fills := make(map[string][]database.LadderFill)
	live := make(map[string][]float64)
	lastFill := make(map[string]float64)

	visit := func(endpoint string, sample api.HistorySample) error {
		if sample.Timestamp < open || sample.Timestamp > closeAt {
			return nil
		}
		rowScalars, rowProfiles := database.SplitBackfillSample(sample.Payload)
		mergeScalars(scalars, scalarRanks, sample.Timestamp, endpoint, rowScalars, settings.APISubscriptionTiers)
		if endpoint == "" || !config.KeepProfileEndpoint(settings, endpoint) {
			return nil
		}
		timestamps, known := live[endpoint]
		if !known {
			timestamps, _ = liveProfileTimestamps(profilePath, endpoint, open, closeAt)
			live[endpoint] = timestamps
		}
		if covered(timestamps, sample.Timestamp, cadence) {
			return nil
		}
		if last, ok := lastFill[endpoint]; ok && sample.Timestamp-last < cadence-0.05 {
			return nil
		}
		payload := database.BackfillLadderPayload(rowProfiles)
		if payload == nil {
			return nil
		}
		lastFill[endpoint] = sample.Timestamp
		fills[endpoint] = append(fills[endpoint], database.LadderFill{Timestamp: sample.Timestamp, Endpoint: endpoint, Payload: payload})
		return nil
	}

	if _, err := m.client.ReadEODArchive(context.Background(), ticker, date.Format("2006-01-02"), visit); err != nil {
		t.Fatalf("read archive: %v", err)
	}

	var flat []database.LadderFill
	for _, endpoint := range sortedEndpoints(fills) {
		flat = append(flat, fills[endpoint]...)
	}
	report := &Report{}
	if err := m.writeRecovered(ticker, date, settings, scalars, flat, report, database.RowSourceEOD); err != nil {
		t.Fatalf("write recovered: %v", err)
	}
}

// sortedEndpoints lists the endpoint keys of a fills map in sorted order.
func sortedEndpoints(fills map[string][]database.LadderFill) []string {
	out := make([]string, 0, len(fills))
	for endpoint := range fills {
		out = append(out, endpoint)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
