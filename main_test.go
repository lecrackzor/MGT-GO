package main

import (
	"net/http/httptest"
	"testing"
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
