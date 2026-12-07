package backfill

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
// two days ladder by ladder.
//
// The comparison is on decoded content, not stored bytes: every kept ladder is
// matched by endpoint and timestamp, its full JSON is unmarshalled, and the two
// values are compared with reflect.DeepEqual, so every strike row and every
// field in it must agree. Storage encoding (chain ids, keyframe positions,
// delta windows) is allowed to differ; content is not.
// TestFillComparisonDetectsOneStrikeChange proves the comparison fails when a
// single strike value differs, so it cannot pass by comparing nothing.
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

	ladders, values, err := compareRecoveredFills(got, want)
	if err != nil {
		t.Fatal(err)
	}
	if ladders < 200 {
		t.Fatalf("compared only %d ladders; want the fixture's full set (>=200)", ladders)
	}
	if values < 20000 {
		t.Fatalf("compared only %d decoded values across the ladders; want the full strike data (>=20000)", values)
	}
	t.Logf("write-through and buffered recovery agree on %d ladders and %d decoded values", ladders, values)
}

// compareRecoveredFills compares two recovered-fill sets ladder by ladder and
// value by value, returning how many ladders and how many leaf values were
// compared. A ladder is identified by endpoint and timestamp; its payloads are
// unmarshalled and compared with reflect.DeepEqual, so any difference in any
// strike row or field is an error.
func compareRecoveredFills(got, want []database.RecoveredFill) (ladders, values int, err error) {
	if len(want) == 0 {
		return 0, 0, fmt.Errorf("buffered reference wrote no fills; the fixture or the seed is wrong")
	}
	if len(got) != len(want) {
		return 0, 0, fmt.Errorf("flushed %d ladders, buffered %d: the ring buffer changed the number of kept ladders", len(got), len(want))
	}
	for i := range want {
		if got[i].Endpoint != want[i].Endpoint || got[i].Timestamp != want[i].Timestamp {
			return 0, 0, fmt.Errorf("ladder %d: flushed %s@%v, buffered %s@%v", i, got[i].Endpoint, got[i].Timestamp, want[i].Endpoint, want[i].Timestamp)
		}
		gotValue, err := decodeJSONValue(got[i].Payload)
		if err != nil {
			return 0, 0, fmt.Errorf("decode flushed ladder %s@%v: %w", got[i].Endpoint, got[i].Timestamp, err)
		}
		wantValue, err := decodeJSONValue(want[i].Payload)
		if err != nil {
			return 0, 0, fmt.Errorf("decode buffered ladder %s@%v: %w", want[i].Endpoint, want[i].Timestamp, err)
		}
		if !reflect.DeepEqual(gotValue, wantValue) {
			return 0, 0, fmt.Errorf("ladder %s@%v differs:\n flushed  %s\n buffered %s", want[i].Endpoint, want[i].Timestamp, got[i].Payload, want[i].Payload)
		}
		ladders++
		values += countLeaves(gotValue)
	}
	return ladders, values, nil
}

// decodeJSONValue unmarshals a ladder payload into plain Go values so two
// encodings of the same ladder compare structurally. Numbers are decoded as
// float64; both sides come from the same encoder, so the choice is consistent.
func decodeJSONValue(raw []byte) (interface{}, error) {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// countLeaves counts the scalar leaves of a decoded JSON value, i.e. the
// individual numbers and strings, which is what "every strike and every value"
// means for a ladder.
func countLeaves(v interface{}) int {
	switch t := v.(type) {
	case map[string]interface{}:
		n := 0
		for _, child := range t {
			n += countLeaves(child)
		}
		return n
	case []interface{}:
		n := 0
		for _, child := range t {
			n += countLeaves(child)
		}
		return n
	default:
		return 1
	}
}

// TestFillComparisonDetectsOneStrikeChange proves the parity comparison is not
// vacuous: it takes two identical recovered ladders, changes exactly one strike
// value in one, and asserts compareRecoveredFills reports the difference. Without
// this, a comparison that silently compared nothing would let
// TestFlushedFillsEqualBufferedFills pass against any output.
func TestFillComparisonDetectsOneStrikeChange(t *testing.T) {
	const ladder = `{"timestamp":1796394616,"spot":21000.5,"strikes":[[21000,100,200],[21005,101,201],[21010,102,202]]}`
	base := []database.RecoveredFill{{Timestamp: 1796394616, Endpoint: "classic_zero", Payload: []byte(ladder)}}
	same := []database.RecoveredFill{{Timestamp: 1796394616, Endpoint: "classic_zero", Payload: []byte(ladder)}}

	if _, _, err := compareRecoveredFills(same, base); err != nil {
		t.Fatalf("identical ladders reported a difference: %v", err)
	}

	// One strike's middle value, 101 -> 102. Nothing else changes.
	changed := []database.RecoveredFill{{Timestamp: 1796394616, Endpoint: "classic_zero", Payload: []byte(`{"timestamp":1796394616,"spot":21000.5,"strikes":[[21000,100,200],[21005,102,201],[21010,102,202]]}`)}}
	if _, _, err := compareRecoveredFills(changed, base); err == nil {
		t.Fatal("a single changed strike value was not detected: the parity comparison is vacuous")
	}

	// A dropped strike must also be caught.
	dropped := []database.RecoveredFill{{Timestamp: 1796394616, Endpoint: "classic_zero", Payload: []byte(`{"timestamp":1796394616,"spot":21000.5,"strikes":[[21000,100,200],[21010,102,202]]}`)}}
	if _, _, err := compareRecoveredFills(dropped, base); err == nil {
		t.Fatal("a dropped strike row was not detected: the parity comparison ignores ladder length")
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
