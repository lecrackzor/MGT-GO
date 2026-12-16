# go-revamp (Market Terminal)

## Rebuild the binary after every Go change

`bin/market-terminal` is the only thing that actually runs. The Desktop shortcut and
`market-terminal-archive.service` both execute that file, so **a source edit changes nothing until
you rebuild it** — and a stale binary does not fail loudly, it keeps running the old logic.

- Build (Linux, this machine): `go build -ldflags "-X market-terminal/internal/app.Version=$(git describe --tags --dirty)" -o bin/market-terminal .`
  `task` / the Taskfile and the README build only the Windows `.exe`; neither writes `bin/market-terminal`.
- Prove the file is yours: `stat -c '%y' bin/market-terminal` (newer than the file you edited) and
  `go version -m bin/market-terminal | head -3` (module line carries the commit plus `+dirty`).
- Rebuilding does not affect a process already running. Restart the unit when the change matters:
  `systemctl --user restart market-terminal-archive.service`.
- Incident 2026-12-15: the archive run failed all 59 tickers for four hours with
  `archive expanded size exceeds budget` because the binary was 3 h 49 min older than the limit fix
  in `internal/api/history.go`. Check the binary timestamp before debugging the symptom.

## Running pieces

- `market-terminal-archive.timer` → `market-terminal-archive.service` →
  `bin/market-terminal --archive-run`: headless EOD archive recovery for every enabled ticker,
  `Restart=on-failure` (a failing pass restarts 15 s later, so a broken build loops all evening).
- Logs: `bin/logs/<start-time>.log` (the unit's `WorkingDirectory` is `bin`), panics in `logs/crash.log`.
- One writer at a time: `.Tickers.writer.lock` in the data root; a second instance reports `Busy` and
  defers tickers instead of writing.

## Wails / GTK

- Wails v3.1.0 (Go 1.26; pulls modernc.org/sqlite 1.44.3 through its own graph). The old
  `v3.0.0-alpha.57` is the source of the repeated native SIGSEGV: it completed
  `WebKitURISchemeRequest`s and their final `g_object_unref` from asset-server worker goroutines, off
  the GTK main thread. Every frontend `/api/*` poll is such a request, so a long session crashed every
  7–60 min inside `g_application_run`. Upstream fixed it in alpha.101 (#5557) and alpha2.105 (#5631).
- `GOTRACEBACK=crash` is set for the autostart unit via
  `~/.config/systemd/user/market-terminal-autostart.service.d/gotraceback.conf`: without it the Go
  runtime handles the SIGSEGV and exits 2 with no core. `coredumpctl info market-terminal` after a
  crash gives the C backtrace.
- **Launching from a temp or worktree path rewrites both unit files** (`ExecStart` and
  `WorkingDirectory`) to that path, because the app refreshes its own scheduled-task definitions from
  `os.Executable()`. Always launch `bin/market-terminal`; after any other path, check
  `systemctl --user show market-terminal-autostart.service -p ExecStart`.

## Checks before calling a change done

`go build ./... && go vet ./... && go test ./... && gofmt -l . && node --test frontend/js/shared/`
(the `task release-check` chain). Run `./bin/market-terminal --archive-run` for a headless pass only
after the two units are stopped, or the writer lock makes it defer every ticker.
