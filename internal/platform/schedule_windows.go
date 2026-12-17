//go:build windows

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

const autoStartTaskName = "Market Terminal Gexbot"

// SyncAutoStart registers or removes the logon task that launches the app
// before the open. It returns nil on the platforms where that task exists.
func SyncAutoStart(enabled bool) error {
	if !enabled {
		return deleteScheduledTask(autoStartTaskName, "start")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	now := time.Now()
	triggers := PreOpenTriggers(now)
	if launchedByScheduler() && scheduledTaskExists(autoStartTaskName) {
		if taskDefinitionMatches(autoStartTaskName, exe, "--scheduled-start", triggers) {
			return nil
		}
		// This process is the running task, and replacing the task now stops
		// that run, closing the window a moment after it appears. Defer the
		// install until after this process exits so a stale executable or
		// trigger definition is still fixed for the next scheduled launch.
		xmlPath, err := writeAutoStartTask(exe, triggers)
		if err != nil {
			return nil
		}
		if !scheduleDeferredTaskInstall(autoStartTaskName, xmlPath, os.Getpid()) {
			_ = os.Remove(xmlPath)
		}
		return nil
	}
	xmlPath, err := writeAutoStartTask(exe, triggers)
	if err != nil {
		return err
	}
	defer os.Remove(xmlPath)
	cmd, cancel := hiddenCommand("schtasks", "/Create", "/F", "/TN", autoStartTaskName, "/XML", xmlPath)
	defer cancel()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("create start task: %w (%s)", err, out)
	}
	return nil
}

func nextWeekdayLaunch(now time.Time) time.Time {
	hour, minute := PreOpenETClock(now)
	return NextETWeekdayLaunch(now, hour, minute)
}

func weekdayXMLLines(days []time.Weekday) string {
	var b strings.Builder
	for _, day := range days {
		b.WriteString("          <")
		b.WriteString(day.String())
		b.WriteString(" />\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func calendarTriggerXML(launch time.Time, days []time.Weekday) string {
	return fmt.Sprintf(`    <CalendarTrigger>
      <StartBoundary>%s</StartBoundary>
      <ScheduleByWeek>
        <WeeksInterval>1</WeeksInterval>
        <DaysOfWeek>
%s
        </DaysOfWeek>
      </ScheduleByWeek>
    </CalendarTrigger>`, launch.Format("2006-01-02T15:04:05"), weekdayXMLLines(days))
}

func writeAutoStartTask(exe string, triggers []ScheduledTrigger) (string, error) {
	blocks := make([]string, 0, len(triggers))
	for _, trigger := range triggers {
		blocks = append(blocks, calendarTriggerXML(trigger.Launch, trigger.Weekdays))
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <URI>\Market Terminal Gexbot</URI>
  </RegistrationInfo>
  <Principals>
    <Principal id="Author">
      <LogonType>InteractiveToken</LogonType>
    </Principal>
  </Principals>
  <Settings>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <AllowHardTerminate>true</AllowHardTerminate>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>3</Count>
    </RestartOnFailure>
    <Enabled>true</Enabled>
  </Settings>
  <Triggers>
%s
  </Triggers>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>--scheduled-start</Arguments>
      <WorkingDirectory>%s</WorkingDirectory>
    </Exec>
  </Actions>
</Task>
`, strings.Join(blocks, "\n"), xmlText(exe), xmlText(filepath.Dir(exe)))
	encoded := utf16LEBOM(body)
	f, err := os.CreateTemp("", "market-terminal-autostart-*.xml")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func xmlText(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
	)
	return replacer.Replace(value)
}

func utf16LEBOM(text string) []byte {
	units := utf16.Encode([]rune(text))
	out := make([]byte, 2+len(units)*2)
	out[0], out[1] = 0xFF, 0xFE
	for i, unit := range units {
		out[2+i*2] = byte(unit)
		out[3+i*2] = byte(unit >> 8)
	}
	return out
}

const schedulerCommandTimeout = 15 * time.Second

func hiddenCommand(name string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), schedulerCommandTimeout)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	return cmd, cancel
}

func launchedByScheduler() bool {
	return hasArg("--scheduled-start") || hasArg("--archive-run")
}

func hasArg(arg string) bool {
	for _, a := range os.Args[1:] {
		if a == arg {
			return true
		}
	}
	return false
}

// deleteScheduledTask removes a task without depending on localized schtasks
// error text. It queries existence first and verifies absence after a failure.
func deleteScheduledTask(name, label string) error {
	if !scheduledTaskExists(name) {
		return nil
	}
	cmd, cancel := hiddenCommand("schtasks", "/Delete", "/TN", name, "/F")
	defer cancel()
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if !scheduledTaskExists(name) {
		// The delete may have succeeded but returned a localized diagnostic.
		return nil
	}
	return fmt.Errorf("remove %s task: %w (%s)", label, err, out)
}

func scheduledTaskExists(name string) bool {
	cmd, cancel := hiddenCommand("schtasks", "/Query", "/TN", name)
	defer cancel()
	return cmd.Run() == nil
}

// scheduledTaskRunning reports whether the named task is currently executing.
// Replacing a running task stops it, so a startup refresh must not recreate the
// archive task while its pass is retrying. schtasks output is localized, so ask
// the Task Scheduler API through PowerShell for an invariant state first.
func scheduledTaskRunning(name string) bool {
	script := fmt.Sprintf("(Get-ScheduledTask -TaskName '%s' -ErrorAction Stop).State", name)
	cmd, cancel := hiddenCommand("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	if out, err := cmd.CombinedOutput(); err == nil {
		cancel()
		return strings.Contains(strings.ToLower(string(out)), "running")
	}
	cancel()
	cmd, cancel = hiddenCommand("schtasks", "/Query", "/TN", name, "/FO", "LIST", "/V")
	out, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		return false
	}
	text := strings.ToLower(string(out))
	return strings.Contains(text, "status:") && strings.Contains(text, "running")
}

// psQuote escapes a value for a single-quoted PowerShell literal.
func psQuote(value string) string { return strings.ReplaceAll(value, "'", "''") }

// scheduleDeferredTaskInstall starts a detached PowerShell that waits for pid
// to exit, replaces the task with xmlPath and removes the XML. It returns
// whether the helper process started.
func scheduleDeferredTaskInstall(name, xmlPath string, pid int) bool {
	script := fmt.Sprintf(`$p = Get-Process -Id %d -ErrorAction SilentlyContinue
if ($p) { $p.WaitForExit() }
& schtasks /Create /F /TN '%s' /XML '%s' | Out-Null
Remove-Item -LiteralPath '%s' -Force -ErrorAction SilentlyContinue`, pid, psQuote(name), psQuote(xmlPath), psQuote(xmlPath))
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000 | 0x00000200, // CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP
	}
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = cmd.Process.Release()
	return true
}

// taskDefinitionMatches reports whether the installed Windows task runs the
// given executable/arguments and has the same calendar trigger clocks. It asks
// PowerShell (invariant task object) rather than parsing localized schtasks
// text. Unknown/unavailable task APIs answer false, which only means the
// caller treats the definition as stale.
func taskDefinitionMatches(name, exe, args string, triggers []ScheduledTrigger) bool {
	script := fmt.Sprintf(`$t = Get-ScheduledTask -TaskName '%s' -ErrorAction Stop
$a = $t.Actions | Select-Object -First 1
Write-Output ("EXE=" + $a.Execute)
Write-Output ("ARGS=" + $a.Arguments)
foreach ($g in $t.Triggers) { Write-Output ("TRIG=" + $g.StartBoundary) }`, strings.ReplaceAll(name, "'", "''"))
	cmd, cancel := hiddenCommand("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	out, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		return false
	}
	var gotExe, gotArgs string
	gotTriggers := map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "EXE="):
			gotExe = strings.TrimPrefix(line, "EXE=")
		case strings.HasPrefix(line, "ARGS="):
			gotArgs = strings.TrimPrefix(line, "ARGS=")
		case strings.HasPrefix(line, "TRIG="):
			gotTriggers[strings.TrimPrefix(line, "TRIG=")] = true
		}
	}
	if !strings.EqualFold(gotExe, exe) || gotArgs != args {
		return false
	}
	if len(gotTriggers) != len(triggers) {
		return false
	}
	for _, trigger := range triggers {
		if !gotTriggers[trigger.Launch.Format("2006-01-02T15:04:05")] {
			return false
		}
	}
	return true
}

const archiveTaskName = "Market Terminal Gexbot Archive"

// SyncArchive registers or removes the headless archive task. It starts the
// executable with --archive-run at the configured ET time on weekdays, and the
// process downloads the day's archive for every enabled ticker then exits.
func SyncArchive(enabled bool, timeStr string) error {
	if !enabled {
		return deleteScheduledTask(archiveTaskName, "archive")
	}
	if scheduledTaskExists(archiveTaskName) && scheduledTaskRunning(archiveTaskName) {
		// The pass is active (it retries through 19:00); replacing the task
		// would stop it. Tell the caller so it does not cache the requested
		// definition as installed; the next attempt retries.
		return ErrScheduleBusy
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	now := time.Now()
	hourET, minuteET := archiveTimerClock(timeStr)
	triggers := ETWeeklyTriggers(now, hourET, minuteET)
	xmlPath, err := writeArchiveTask(exe, triggers)
	if err != nil {
		return err
	}
	defer os.Remove(xmlPath)
	cmd, cancel := hiddenCommand("schtasks", "/Create", "/F", "/TN", archiveTaskName, "/XML", xmlPath)
	defer cancel()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("create archive task: %w (%s)", err, out)
	}
	return nil
}

// nextArchiveLaunch is the next ET-weekday occurrence of the archive clock
// time, expressed in local time.
func nextArchiveLaunch(now time.Time, hourET, minuteET int) time.Time {
	return NextETWeekdayLaunch(now, hourET, minuteET)
}

func writeArchiveTask(exe string, triggers []ScheduledTrigger) (string, error) {
	blocks := make([]string, 0, len(triggers))
	for _, trigger := range triggers {
		blocks = append(blocks, calendarTriggerXML(trigger.Launch, trigger.Weekdays))
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <URI>\Market Terminal Gexbot Archive</URI>
  </RegistrationInfo>
  <Principals>
    <Principal id="Author">
      <LogonType>InteractiveToken</LogonType>
    </Principal>
  </Principals>
  <Settings>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <AllowHardTerminate>true</AllowHardTerminate>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>3</Count>
    </RestartOnFailure>
    <Enabled>true</Enabled>
  </Settings>
  <Triggers>
%s
  </Triggers>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>--archive-run</Arguments>
      <WorkingDirectory>%s</WorkingDirectory>
    </Exec>
  </Actions>
</Task>
`, strings.Join(blocks, "\n"), xmlText(exe), xmlText(filepath.Dir(exe)))
	encoded := utf16LEBOM(body)
	f, err := os.CreateTemp("", "market-terminal-archive-task-*.xml")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}
