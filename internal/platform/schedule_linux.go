//go:build linux

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"market-terminal/internal/utils"
)

const (
	autoStartUnit = "market-terminal-autostart"
	archiveUnit   = "market-terminal-archive"
)

// SyncAutoStart installs or removes the systemd user timer that launches the
// app five minutes before the open on weekdays. It is the Linux counterpart of
// the Windows scheduled task: user-level, no root, and enabled only while the
// user's session exists, which matches the task's InteractiveToken logon.
func SyncAutoStart(enabled bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// Keep the calendar in ET. systemd's OnCalendar accepts a timezone suffix,
	// so DST changes and non-US local zones do not shift the weekday or hour.
	open, _ := utils.MarketOpenCloseTimes(utils.NowMarketTime())
	launch := open.Add(-5 * time.Minute)
	t := userTimer{
		name:        autoStartUnit,
		description: "Market Terminal Gexbot pre-open launch",
		exe:         exe,
		arg:         "--scheduled-start",
		hour:        launch.Hour(),
		minute:      launch.Minute(),
		graphical:   true,
	}
	// The timer itself launched this process. A matching unit pair needs no
	// rewrite (and restarting the timer is unnecessary churn), but a stale
	// ExecStart/clock from a moved executable or changed definition must still
	// be updated — writing the units does not stop the running service.
	if enabled && LaunchedByScheduler() && autoStartUnitsExist() && timerUnitsMatch(t) {
		return nil
	}
	return syncUserTimer(t, enabled)
}

// timerUnitsMatch reports whether the installed service/timer pair already has
// exactly the definition this build wants to install.
func timerUnitsMatch(t userTimer) bool {
	dir, err := userUnitDir()
	if err != nil {
		return false
	}
	service, err := os.ReadFile(filepath.Join(dir, t.name+".service"))
	if err != nil || string(service) != t.serviceUnit() {
		return false
	}
	timer, err := os.ReadFile(filepath.Join(dir, t.name+".timer"))
	if err != nil || string(timer) != t.timerUnit() {
		return false
	}
	return true
}

// SyncArchive installs or removes the systemd user timer that starts the
// windowless --archive-run pass at the configured ET time on weekdays.
func autoStartUnitsExist() bool {
	dir, err := userUnitDir()
	if err != nil {
		return false
	}
	for _, suffix := range []string{".service", ".timer"} {
		if _, err := os.Stat(filepath.Join(dir, autoStartUnit+suffix)); err != nil {
			return false
		}
	}
	return true
}

func SyncArchive(enabled bool, timeStr string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	hour, minute := archiveTimerClock(timeStr)
	return syncUserTimer(userTimer{
		name:        archiveUnit,
		description: "Market Terminal Gexbot archive run",
		exe:         exe,
		arg:         "--archive-run",
		hour:        hour,
		minute:      minute,
	}, enabled)
}

type userTimer struct {
	name        string
	description string
	exe         string
	arg         string
	hour        int
	minute      int
	graphical   bool
}

// syncUserTimer writes or removes a .service/.timer pair under the systemd
// user unit directory and applies it. Writing a unit alone does nothing:
// daemon-reload picks up the files and restart reschedules an active timer, so
// a changed clock time takes effect without a re-login.
func syncUserTimer(t userTimer, enabled bool) error {
	dir, err := userUnitDir()
	if err != nil {
		return err
	}
	servicePath := filepath.Join(dir, t.name+".service")
	timerPath := filepath.Join(dir, t.name+".timer")

	if !enabled {
		// Nothing to undo on the common case: the app calls this at every
		// startup, and a user who never turned the schedule on should not pay
		// a systemctl round trip for it.
		_, serviceErr := os.Stat(servicePath)
		_, timerErr := os.Stat(timerPath)
		if os.IsNotExist(serviceErr) && os.IsNotExist(timerErr) {
			return nil
		}
		// Best effort: on a machine without a user bus the files are still
		// removed, so re-enabling later starts from a clean pair.
		_, _ = systemctlUser("disable", "--now", t.name+".timer")
		for _, path := range []string{servicePath, timerPath} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		_, _ = systemctlUser("daemon-reload")
		return nil
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeUnitAtomic(servicePath, []byte(t.serviceUnit())); err != nil {
		return err
	}
	if err := writeUnitAtomic(timerPath, []byte(t.timerUnit())); err != nil {
		return err
	}
	// Make the two renames durable across a power loss where the platform
	// supports directory sync.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	if out, err := systemctlUser("daemon-reload"); err != nil {
		return fmt.Errorf("systemd daemon-reload: %w (%s)", err, out)
	}
	if out, err := systemctlUser("enable", t.name+".timer"); err != nil {
		return fmt.Errorf("enable %s: %w (%s)", t.description, err, out)
	}
	if out, err := systemctlUser("restart", t.name+".timer"); err != nil {
		return fmt.Errorf("start %s: %w (%s)", t.description, err, out)
	}
	return nil
}

// writeUnitAtomic writes one unit file via a synced temp sibling and rename, so
// a crash between the two writes cannot leave a truncated unit that systemd
// loads at the next boot.
func writeUnitAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func userUnitDir() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config directory: %w", err)
	}
	return filepath.Join(configDir, "systemd", "user"), nil
}

func (t userTimer) serviceUnit() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=%s\nStartLimitIntervalSec=300\nStartLimitBurst=3\n", t.description)
	// The pre-open launch draws a window, so it waits for the session's display.
	// The archive pass is headless and must be able to run without one.
	if t.graphical {
		b.WriteString("After=graphical-session.target\n")
	}
	b.WriteString("\n[Service]\nType=simple\n")
	// A crash while the schedule is active should not leave the rest of the
	// session uncollected. systemd's default start limit still stops a crash
	// loop from running forever.
	b.WriteString("Restart=on-failure\nRestartSec=15s\n")
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", unitPath(filepath.Dir(t.exe)))
	fmt.Fprintf(&b, "ExecStart=%s %s\n", unitEscape(t.exe, true), t.arg)
	return b.String()
}

func (t userTimer) timerUnit() string {
	// The explicit ET timezone makes the weekday and hour stable across DST and
	// on machines whose local zone is not US Eastern.
	return fmt.Sprintf(`[Unit]
Description=%s

[Timer]
OnCalendar=Mon..Fri %02d:%02d:00 America/New_York
Persistent=true
Unit=%s.service

[Install]
WantedBy=timers.target
`, t.description, t.hour, t.minute, t.name)
}

// unitPath renders a setting systemd treats as one literal path. Quotes are
// not stripped from WorkingDirectory (systemd rejects them as a non-absolute
// path), and the value runs to end of line, so spaces are safe unquoted. % is
// still a specifier prefix and must be doubled.
func unitPath(value string) string {
	return strings.ReplaceAll(value, `%`, `%%`)
}

// unitEscape renders one value as a quoted systemd word. Backslash and double
// quote keep a path with spaces or quotes intact, and % is the specifier
// prefix, so it must be doubled. ExecStart additionally expands $VAR, hence
// escapeDollar for the command only.
func unitEscape(value string, escapeDollar bool) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	value = strings.ReplaceAll(value, `%`, `%%`)
	if escapeDollar {
		value = strings.ReplaceAll(value, `$`, `$$`)
	}
	return `"` + value + `"`
}

const schedulerCommandTimeout = 15 * time.Second

func systemctlUser(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), schedulerCommandTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
}
