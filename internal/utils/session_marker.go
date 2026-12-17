package utils

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// sessionMarker records the process that last started a live market-terminal
// GUI session. It is written on every accepted launch and removed on a clean
// shutdown, so a marker left behind with a dead PID means the session crashed.
// The scheduled-start gate uses that to tell a crash restart (wanted) from an
// extra DST-shifted Windows trigger firing mid-session (not wanted).
type sessionMarker struct {
	Date string `json:"date"`
	PID  int    `json:"pid"`
}

var sessionMarkerPath = defaultSessionMarkerPath
var sessionProcessAlive = processAlive

func defaultSessionMarkerPath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "market-terminal", "session.json")
}

func sessionDate(now time.Time) string {
	return now.In(MARKET_TIMEZONE).Format("2006-01-02")
}

func readSessionMarker() (sessionMarker, bool) {
	raw, err := os.ReadFile(sessionMarkerPath())
	if err != nil {
		return sessionMarker{}, false
	}
	var m sessionMarker
	if json.Unmarshal(raw, &m) != nil || m.PID <= 0 || m.Date == "" {
		return sessionMarker{}, false
	}
	return m, true
}

// MarkSessionStart records this process as the live session owner. A second
// launch must not overwrite a marker whose owner is still alive.
func MarkSessionStart() {
	now := time.Now()
	m, ok := readSessionMarker()
	if ok && m.Date == sessionDate(now) && m.PID != os.Getpid() && sessionProcessAlive(m.PID) {
		return
	}
	path := sessionMarkerPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	raw, err := json.Marshal(sessionMarker{Date: sessionDate(now), PID: os.Getpid()})
	if err != nil {
		return
	}
	_ = os.WriteFile(path, raw, 0o600)
}

// ClearSession removes the marker only when this process wrote it, so a clean
// shutdown is distinguishable from a crash (whose marker stays with a dead PID).
func ClearSession() {
	m, ok := readSessionMarker()
	if !ok || m.PID != os.Getpid() {
		return
	}
	_ = os.Remove(sessionMarkerPath())
}

// SessionRestartPending reports whether a scheduled start inside the session
// is a crash restart: today's marker exists and its process is gone. A live
// owner returns false (do not start a duplicate), and no marker returns false
// (the app did not run today or shut down cleanly).
func SessionRestartPending(now time.Time) bool {
	m, ok := readSessionMarker()
	if !ok || m.Date != sessionDate(now) {
		return false
	}
	return !sessionProcessAlive(m.PID)
}
