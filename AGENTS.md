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

## Checks before calling a change done

`go build ./... && go vet ./... && go test ./... && gofmt -l . && node --test frontend/js/shared/`
(the `task release-check` chain). Run `./bin/market-terminal --archive-run` for a headless pass only
after the two units are stopped, or the writer lock makes it defer every ticker.
