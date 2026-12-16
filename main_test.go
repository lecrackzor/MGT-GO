package main

import (
	"net/http/httptest"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// The API must refuse a non-loopback Host even when Origin matches it (a web
// page rebinding a DNS name to 127.0.0.1 sends both), and refuse a mismatched
// Origin on loopback. It must still accept the Wails hosts and loopback.
func TestAPIRequestAllowedRefusesRebindingAndCrossOrigin(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{"linux localhost", "localhost:34115", "", true},
		{"windows wails host", "wails.localhost:8080", "", true},
		{"loopback ipv4", "127.0.0.1:1234", "", true},
		{"loopback ipv6", "[::1]:1234", "", true},
		{"same-origin header", "localhost:8080", "http://localhost:8080", true},
		{"dns rebinding matching origin", "evil.example:8080", "http://evil.example:8080", false},
		{"remote host", "192.168.1.10:8080", "", false},
		{"cross-origin mismatch", "localhost:8080", "http://evil.example:8080", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "http://"+tc.host+"/api/log", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := apiRequestAllowed(req); got != tc.want {
				t.Fatalf("apiRequestAllowed(host=%q, origin=%q) = %v, want %v", tc.host, tc.origin, got, tc.want)
			}
		})
	}
}

// A --scheduled-start launch must still be refused at an hour a DST-shifted
// trigger can land on, but a restart after the open must run: the unit restarts
// on failure, and refusing it left the terminal dead for the rest of the
// session after the 2026-12-16 08:45 crash.
func TestScheduledStartGate(t *testing.T) {
	et := utils.GetMarketTimezone()
	// Wednesday 2026-12-16: regular 09:30-16:00 ET session.
	day := func(hour, minute int) time.Time {
		return time.Date(2026, 12, 16, hour, minute, 0, 0, et)
	}

	cases := []struct {
		name string
		now  time.Time
		want bool // true = exit without starting
	}{
		{"hour early (DST-shifted trigger)", day(8, 0), true},
		{"one minute before the pre-open window", day(9, 14), true},
		{"pre-open window opens", day(9, 15), false},
		{"just before the open", day(9, 29), false},
		{"restart after the open", day(9, 45), false},
		{"mid-session catch-up", day(14, 0), false},
		{"just before the close", day(15, 59), false},
		{"at the close", day(16, 0), true},
		{"after the close", day(18, 0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := scheduledStartDecision([]string{"--scheduled-start"}, tc.now); got != tc.want {
				t.Fatalf("scheduledStartDecision(%s) = %v, want %v", tc.now.Format(time.RFC3339), got, tc.want)
			}
		})
	}

	t.Run("weekend", func(t *testing.T) {
		saturday := time.Date(2026, 12, 19, 9, 20, 0, 0, et)
		if !scheduledStartDecision([]string{"--scheduled-start"}, saturday) {
			t.Fatal("a weekend scheduled start must exit")
		}
	})
	t.Run("holiday", func(t *testing.T) {
		christmas := time.Date(2026, 12, 25, 9, 20, 0, 0, et)
		if !scheduledStartDecision([]string{"--scheduled-start"}, christmas) {
			t.Fatal("a holiday scheduled start must exit")
		}
	})
	t.Run("no flag", func(t *testing.T) {
		if scheduledStartDecision(nil, day(3, 0)) {
			t.Fatal("a plain launch must never be gated")
		}
	})
	t.Run("early close day", func(t *testing.T) {
		// 2026-11-27 (day after Thanksgiving) closes at 13:00 ET.
		early := time.Date(2026, 11, 27, 14, 0, 0, 0, et)
		if !scheduledStartDecision([]string{"--scheduled-start"}, early) {
			t.Fatal("a launch after an early close must exit")
		}
	})
}
