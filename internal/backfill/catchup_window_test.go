package backfill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// The startup catch-up uses the same publication window as the periodic retry.
// Between 17:00 and the configured 17:15 archive time, today's archive is not
// published, and yesterday's window has already closed; startup must wait for
// the periodic loop instead of spending a request on a session that cannot be
// served yet.
func TestCatchUpWaitsForTheConfiguredArchiveWindow(t *testing.T) {
	dir := t.TempDir()
	settings := eodTestSettings(t, dir, "SPX")
	et := utils.GetMarketTimezone()
	session := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(session)
	archive := buildArchive(t, "SPX", "classic", "gex_zero", session, open.Unix())

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	defer server.Close()

	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	manager.catchUpAt(context.Background(), time.Date(2026, 11, 17, 17, 5, 0, 0, et))
	if requests != 0 {
		t.Fatalf("startup at 17:05 made %d archive request(s), want none before the configured 17:15 window", requests)
	}

	manager.catchUpAt(context.Background(), time.Date(2026, 11, 17, 17, 16, 0, 0, et))
	if requests == 0 {
		t.Fatal("startup at 17:16 made no archive request after the window opened")
	}
}

// CatchUp must count as the session's archive pass so RunEODIfDue's next tick
// cannot bypass the 15-minute retry interval after a failed startup attempt.
func TestCatchUpMarksPassThrottle(t *testing.T) {
	dir := t.TempDir()
	settings := eodTestSettings(t, dir, "SPX")
	et := utils.GetMarketTimezone()
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "not published", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	now := time.Date(2026, 11, 17, 17, 16, 0, 0, et)
	manager.catchUpAt(context.Background(), now)
	if requests == 0 {
		t.Fatal("first catch-up made no request")
	}
	first := requests
	manager.catchUpAt(context.Background(), now.Add(4*time.Minute))
	manager.RunEODIfDue(context.Background(), now.Add(4*time.Minute))
	if requests != first {
		t.Fatalf("second pass inside 15 minutes made requests: %d -> %d", first, requests)
	}
	manager.RunEODIfDue(context.Background(), now.Add(16*time.Minute))
	if requests == first {
		t.Fatal("RunEODIfDue did not retry after the 15-minute interval")
	}
}

// Explicit recovery for a newly enabled ticker must not be swallowed by the
// periodic throttle, while the next loop tick should still be throttled.
func TestCatchUpForcedBypassesThrottle(t *testing.T) {
	dir := t.TempDir()
	settings := eodTestSettings(t, dir, "SPX")
	et := utils.GetMarketTimezone()
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "not published", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := api.NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	defer client.Close()
	writer := database.NewDataWriter(settings, func(string, string) {})
	defer writer.Close()
	manager := New(client, writer, func() *config.Settings { return settings }, func(string, string) {})

	now := time.Date(2026, 11, 17, 17, 16, 0, 0, et)
	manager.catchUpAt(context.Background(), now)
	first := requests
	if first == 0 {
		t.Fatal("initial catch-up made no request")
	}
	manager.catchUpAtMode(context.Background(), now.Add(2*time.Minute), true)
	if requests <= first {
		t.Fatalf("forced catch-up was throttled: requests stayed %d", requests)
	}
	forced := requests
	manager.RunEODIfDue(context.Background(), now.Add(time.Minute))
	if requests != forced {
		t.Fatalf("forced catch-up did not reset the loop throttle: %d -> %d", forced, requests)
	}
}
