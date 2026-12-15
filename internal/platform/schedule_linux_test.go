//go:build linux

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The generated pair is what makes the schedule real on Linux: a weekday
// calendar timer that runs the same arguments the Windows task passes.
func TestUserTimerWritesWeekdaySystemdUnits(t *testing.T) {
	timer := userTimer{
		name:        "market-terminal-archive",
		description: "Market Terminal Gexbot archive run",
		exe:         "/opt/my apps/market-terminal",
		arg:         "--archive-run",
		hour:        16,
		minute:      15,
	}

	service := timer.serviceUnit()
	for _, want := range []string{
		`ExecStart="/opt/my apps/market-terminal" --archive-run`,
		`WorkingDirectory=/opt/my apps`,
		"Type=simple",
		"Restart=on-failure",
		"RestartSec=15s",
		"StartLimitIntervalSec=300",
		"StartLimitBurst=3",
	} {
		if !strings.Contains(service, want) {
			t.Errorf("service unit missing %q:\n%s", want, service)
		}
	}
	if strings.Contains(service, "graphical-session.target") {
		t.Errorf("headless archive service must not wait for a display:\n%s", service)
	}

	unit := timer.timerUnit()
	for _, want := range []string{
		"OnCalendar=Mon..Fri 16:15:00 America/New_York",
		"Persistent=true",
		"Unit=market-terminal-archive.service",
		"WantedBy=timers.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("timer unit missing %q:\n%s", want, unit)
		}
	}
}

// The pre-open launch opens a window, so its service waits for the graphical
// session whose display it will use.
func TestGraphicalTimerWaitsForSession(t *testing.T) {
	timer := userTimer{
		name:        "market-terminal-autostart",
		description: "Market Terminal Gexbot pre-open launch",
		exe:         "/opt/market-terminal",
		arg:         "--scheduled-start",
		hour:        8,
		minute:      25,
		graphical:   true,
	}
	if !strings.Contains(timer.serviceUnit(), "After=graphical-session.target") {
		t.Errorf("pre-open service does not wait for the graphical session:\n%s", timer.serviceUnit())
	}
}

func TestAutoStartUnitsExistTracksBothFiles(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	dir, err := userUnitDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if autoStartUnitsExist() {
		t.Fatal("empty unit dir reported an existing schedule")
	}
	for _, suffix := range []string{".service", ".timer"} {
		if err := os.WriteFile(filepath.Join(dir, autoStartUnit+suffix), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !autoStartUnitsExist() {
		t.Fatal("complete unit pair was not detected")
	}
	if err := os.Remove(filepath.Join(dir, autoStartUnit+".timer")); err != nil {
		t.Fatal(err)
	}
	if autoStartUnitsExist() {
		t.Fatal("half a unit pair was reported as existing")
	}
}

func TestUnitEscapeKeepsPathAndCommandIntact(t *testing.T) {
	got := unitEscape(`/data/100%/a$b\c"d`, true)
	want := `"/data/100%%/a$$b\\c\"d"`
	if got != want {
		t.Fatalf("unitEscape = %s, want %s", got, want)
	}
	if got := unitEscape("/plain/path", false); got != `"/plain/path"` {
		t.Fatalf("unitEscape plain = %s", got)
	}
}

// Exercise the whole write/enable/remove path against a stub systemctl and a
// throwaway config directory, so the test proves the files land in the systemd
// user unit directory and the right commands are issued without touching the
// real user manager.
func TestSyncUserTimerEndToEnd(t *testing.T) {
	configHome := t.TempDir()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "systemctl.log")
	stub := filepath.Join(binDir, "systemctl")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho \"$@\" >> \"$SYSTEMCTL_LOG\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("SYSTEMCTL_LOG", logPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := SyncArchive(true, "16:05"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	unitDir := filepath.Join(configHome, "systemd", "user")
	service, err := os.ReadFile(filepath.Join(unitDir, archiveUnit+".service"))
	if err != nil {
		t.Fatalf("service unit not written: %v", err)
	}
	if !strings.Contains(string(service), "--archive-run") {
		t.Errorf("service does not run the archive pass:\n%s", service)
	}
	unit, err := os.ReadFile(filepath.Join(unitDir, archiveUnit+".timer"))
	if err != nil {
		t.Fatalf("timer unit not written: %v", err)
	}
	if !strings.Contains(string(unit), "OnCalendar=Mon..Fri") {
		t.Errorf("timer is not a weekday calendar timer:\n%s", unit)
	}
	// Let systemd itself parse the pair; asserting the strings only proves what
	// we meant to write, not that systemd accepts it.
	if verify, err := exec.LookPath("systemd-analyze"); err == nil {
		out, err := exec.Command(verify, "verify",
			filepath.Join(unitDir, archiveUnit+".service"),
			filepath.Join(unitDir, archiveUnit+".timer")).CombinedOutput()
		if err != nil {
			t.Errorf("systemd-analyze verify rejected the units: %v\n%s", err, out)
		}
	}

	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"daemon-reload",
		"enable " + archiveUnit + ".timer",
		"restart " + archiveUnit + ".timer",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("systemctl calls missing %q:\n%s", want, calls)
		}
	}

	if err := SyncArchive(false, "16:05"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	for _, name := range []string{archiveUnit + ".service", archiveUnit + ".timer"} {
		if _, err := os.Stat(filepath.Join(unitDir, name)); !os.IsNotExist(err) {
			t.Errorf("%s still present after disabling: %v", name, err)
		}
	}
	calls, _ = os.ReadFile(logPath)
	if !strings.Contains(string(calls), "disable --now "+archiveUnit+".timer") {
		t.Errorf("disable was not issued:\n%s", calls)
	}
}
