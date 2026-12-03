package database

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// seedTwoLadders writes classic_zero at two timestamps and returns a loader and
// the later timestamp.
func seedTwoLadders(t *testing.T, first, second float64, v1, v2 int) (*DataLoader, time.Time, float64) {
	t.Helper()
	settings := &config.Settings{DataDirectory: filepath.Join(t.TempDir(), "Tickers"), CollectAllEndpoints: true, ProfileSampleSeconds: 5}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	ladder := func(v int) json.RawMessage {
		return json.RawMessage(`{"strikes":[[6000,` + strconv.Itoa(v) + `,0]]}`)
	}
	dw.mu.Lock()
	dw.pendingWrites["SPX"] = []*PendingWrite{
		{Ticker: "SPX", Timestamp: first, Scalars: map[string]interface{}{"spot": 7400.0},
			Profiles: map[string]interface{}{"classic_zero": ladder(v1)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": first}},
		{Ticker: "SPX", Timestamp: second, Scalars: map[string]interface{}{"spot": 7401.0},
			Profiles: map[string]interface{}{"classic_zero": ladder(v2)}, Date: date,
			EndpointTS: map[string]float64{"classic_zero": second}},
	}
	dw.mu.Unlock()
	if err := dw.FlushTicker("SPX"); err != nil {
		t.Fatal(err)
	}
	return dl, date, second
}

// hasPriors reports whether the first strike row carries a trailing priors
// array. A trimmed row is [strike, value, one extra] = 3 fields; a row with
// priors is [strike, value, one extra, [...]] = 4.
func hasPriors(t *testing.T, body json.RawMessage) bool {
	t.Helper()
	var doc struct {
		Strikes []json.RawMessage `json:"strikes"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	if len(doc.Strikes) == 0 {
		t.Fatal("no strikes")
	}
	var row []json.RawMessage
	if err := json.Unmarshal(doc.Strikes[0], &row); err != nil {
		t.Fatal(err)
	}
	return len(row) >= 4
}

// MGT-017: a prior row is used only within offset/2 of its target. After a
// one-hour gap, the nearest row is far earlier than any lookback/2, so no prior
// is appended (no hour-old dot under a "5 minute" label).
func TestProfilePriorsBoundedByHalfOffset(t *testing.T) {
	et := utils.GetMarketTimezone()
	t0 := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, et).Unix())
	dl, date, latest := seedTwoLadders(t, t0, t0+3600, 1, 2)
	at := latest
	snap, err := dl.LoadProfile("SPX", date, &at, []string{"classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	if hasPriors(t, snap.Profiles["classic_zero"]) {
		t.Fatalf("priors were appended across an hour gap: %s", snap.Profiles["classic_zero"])
	}
}

// The 60 s classic lookback fills when a row sits within 30 s of its target.
// The target is latest-60; a row at latest-80 is 20 s before that target (20 s
// off, <= 30), so it is accepted and a prior is appended — proving the bound is
// not "never fill priors".
func TestProfilePriorsFillWithinHalfOffset(t *testing.T) {
	et := utils.GetMarketTimezone()
	latest := float64(time.Date(2026, 11, 17, 10, 5, 0, 0, et).Unix())
	dl, date, at := seedTwoLadders(t, latest-80, latest, 1, 2)
	snap, err := dl.LoadProfile("SPX", date, &at, []string{"classic_zero"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("served: %s", snap.Profiles["classic_zero"])
	if !hasPriors(t, snap.Profiles["classic_zero"]) {
		t.Fatalf("no prior within offset/2 was appended: %s", snap.Profiles["classic_zero"])
	}
}
