package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionMarkerCrashVsLiveOwner(t *testing.T) {
	dir := t.TempDir()
	prevPath, prevAlive := sessionMarkerPath, sessionProcessAlive
	t.Cleanup(func() { sessionMarkerPath, sessionProcessAlive = prevPath, prevAlive })
	path := filepath.Join(dir, "session.json")
	sessionMarkerPath = func() string { return path }
	sessionProcessAlive = func(pid int) bool { return pid == 4242 }

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, MARKET_TIMEZONE)
	if SessionRestartPending(now) {
		t.Fatal("no marker must not authorize a mid-session launch")
	}

	// A crashed earlier session today: marker left behind, owner dead.
	if err := os.WriteFile(path, []byte(`{"date":"2026-12-16","pid":9999}`), 0600); err != nil {
		t.Fatal(err)
	}
	if !SessionRestartPending(now) {
		t.Fatal("dead owner marker should be a crash restart")
	}
	if SessionRestartPending(now.AddDate(0, 0, 1)) {
		t.Fatal("an older day's marker must not authorize tomorrow")
	}

	// A live owner: not a restart, so an extra trigger must not start a duplicate.
	if err := os.WriteFile(path, []byte(`{"date":"2026-12-16","pid":4242}`), 0600); err != nil {
		t.Fatal(err)
	}
	if SessionRestartPending(now) {
		t.Fatal("a live owner is not a crash")
	}
}

func TestSessionMarkerStartAndCleanShutdown(t *testing.T) {
	dir := t.TempDir()
	prevPath, prevAlive := sessionMarkerPath, sessionProcessAlive
	t.Cleanup(func() { sessionMarkerPath, sessionProcessAlive = prevPath, prevAlive })
	path := filepath.Join(dir, "session.json")
	sessionMarkerPath = func() string { return path }
	self := os.Getpid()
	sessionProcessAlive = func(pid int) bool { return pid == 4242 || pid == self }

	MarkSessionStart()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("start marker not written: %v", err)
	}
	if SessionRestartPending(time.Now()) {
		t.Fatal("own live process counted as a crash")
	}
	ClearSession()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("clean shutdown did not clear the marker (stat err %v)", err)
	}

	// A second launch must not overwrite a live owner's marker.
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"date":%q,"pid":4242}`, sessionDate(time.Now()))), 0600); err != nil {
		t.Fatal(err)
	}
	MarkSessionStart()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != fmt.Sprintf(`{"date":%q,"pid":4242}`, sessionDate(time.Now())) {
		t.Fatalf("second launch overwrote live owner's marker: %s", raw)
	}
}
