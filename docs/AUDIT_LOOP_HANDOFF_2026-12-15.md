# Market Terminal audit loop handoff - 2026-12-15

Repo: `/home/jordanm/projects/dev/go-revamp` (branch `revamp`, remote `origin`).
Loop state: `docs/AUDIT_LOOP_STATE.json` (untracked by design).
Data root: `/home/jordanm/projects/dev/mgt-data` (verify path in config).
Latest verified code is the hardening commit at HEAD on `revamp`.

## Loop status: stopped

- The OpenCode automation `go-revamp audit loop` (`aut_27b2c9c76001pdTMkfw5W1nLtx`) was
  paused with `automation.pause`. There are no active scheduled passes.
- The automation had been elongated from 10 to 20 minutes at the owner's request.
- No new audit rounds were sent to workers after the pause. Existing workers were
  left intact (they signal completion by returning an assistant report and
  becoming `idle`).
- Worker status at handoff:
  - `standalone-46` (broad): idle, last active 2026-12-15T21:18:36Z. Its newest
    report is R40, which was processed (see below).
  - `standalone-47` (recovery/DB): idle, last active 2026-12-15T21:30:33Z.
    Its newest turn is R41 and has NOT been processed; read it with
    `ao session history standalone-47 --limit 1`.
  - `standalone-40` (platform/UI): idle/parked, last active 17:51Z.

## What was completed before stopping

Commits pushed to `origin/revamp` during the last stretch (newest last):

- `c78d227` R31 recovery/DB (10 findings)
- `932776b` R34 broad (4 findings)
- `ddeeef3` R35 broad (6 findings)
- `f3840ea` R39 broad (5 findings)
- `6e40a68` R36 recovery/DB (11 findings)
- `7cf812b` R38 recovery/DB (8 findings)
- hardening pass (this handoff is committed with it; check `git log -1`).

R40 was read after R39 and its new items were folded into the hardening pass,
along with the long-deferred architectural items:

- Archive safety: bounded decompressed gzip/JSON expansion per entry and per
  archive (`internal/api/history.go`), 8 MB per-sample JSON cap, and a shared
  2 GiB active spool budget.
- Online writer guard: `DataWriter` now acquires a shared cross-process lock
  (`internal/database/writer_lock*.go`); `trimprofiles` and
  `migrate-legacy --apply` take an exclusive lock and refuse with
  `ErrWriterBusy` while a writer is active.
- `CompleteSetup` holds `settingsMu` across its clone/save/reload/publish and
  ticker-set update.
- Majors cache refreshes from the newest cached timestamp, replaces
  equal-timestamp samples in `mergeMajors`, and runs the shared fetch detached
  from the caller's context (`internal/app/app_majors_cache.go`); the filled-day
  warmer refreshes `fetched` every time.
- Platform `systemctl`/`schtasks`/PowerShell calls have a 15 s context deadline.
- Log and crash files open with `O_NOFOLLOW` on Unix and verify a regular-file
  descriptor; Windows rejects symlinks and checks `fstat`.
- R40 queue items: coordinator per-ticker reference time comes from the query
  supplying the newest timestamp (not a slow sibling's finish time); window
  open check/create/store paths are serialized by `windowOpenLock`; non-zip
  ladder detection parses JSON arrays/objects (empty/whitespace arrays accepted)
  and checks nested `profiles`.

Latest gate (hardening pass, 2026-12-15): all Go tests, race tests, vet/gofmt,
66 frontend shared node tests, Windows cross-build, rebuild
`v1.3.0-179-g7cf812b-dirty`, archive run exit 0 (59/59 settled), `mgt-audit`
59 tickers / 0 warnings, verifier 59/59 / 0 problems, 0 nonempty WAL files.

## Immediate next steps for the next agent

1. Read `docs/AUDIT_LOOP_STATE.json` and run `ao session ls --json`.
2. Read R41 from `standalone-47` (`ao session history standalone-47 --limit 1`)
   and verify each finding against HEAD before fixing; skip stale/deferred items.
3. If you want to resume auditing, inspect the automation with
   `automation.list`, then `automation.resume` on `aut_27b2c9c76001pdTMkfw5W1nLtx`
   (or create a new longer-interval automation). Keep active workers at 2 max;
   the platform worker is parked. Remember the owner rule: when workers report
   back, process them sooner than the 20-minute timer.
4. Run `python /home/jordanm/audit/model_policy_check.py` before any spawn or
   config change. Its only expected failure is the ignore-approved `opencode:
   no account has room` warning. Command Code default account is Command Code 1
   (`ea4bbb5f-4605-4721-9974-2a6f9a45fa9b` / `burnfailed27wn`); Command Code 2
   is exhausted. AO DeepSeek workers run at model default effort (no `--effort`).
5. Keep `docs/AUDIT_LOOP_STATE.json` and the machine-local `run-mgt.sh`
   untracked. Never force-push, reset, clean, or delete data.

## Remaining known backlog (not all blockers)

- R41 report from `standalone-47` is unprocessed.
- Per-chart migration orphan marker and per-field cross-process ledger merge
  remain deferred (writer lock is now in place for migration/trim).
- Windows absolute roots in `trimprofiles`, multi-entry profile-prior cache,
  full task/unit definition refresh, and intraday transaction batching inside
  the idle-watchdog window remain deferred.
- Worker-role mapping in `docs/AUDIT_LOOP_STATE.json` is keyed by historical
  worker ids: `standalone-32` -> recovery session `standalone-47`,
  `standalone-34` -> broad session `standalone-46`,
  `standalone-33` -> parked platform `standalone-40`.

## Verification commands used for the loop

```bash
gofmt -l .
go test ./... -count=1
go test -race ./internal/... -count=1
go vet ./...
git diff --check
node --check <edited JS>
node --test frontend/js/shared/
GOOS=windows GOARCH=amd64 go build -o /tmp/opencode/market-terminal-check.exe .
# when Go/recovery changed:
VER=$(git describe --tags --dirty)
go build -ldflags "-X market-terminal/internal/app.Version=$VER" -o bin/market-terminal .
(cd bin && ./market-terminal --archive-run)
go run ./cmd/mgt-audit --data /home/jordanm/projects/dev/mgt-data --from 2026-12-14 --to 2026-12-14 --out /tmp/opencode/mgt-audit-loop.json
python3 /tmp/opencode/verify_archive.py 2026-12-14
```

Expected archive facts for 2026-12-14: 59 tickers, 0 warnings, verifier 59/59
with 0 problems, 0 nonempty `-wal` files. State/report history lives in
`docs/AUDIT_LOOP_2026-12-14.md`; automation/worker notes live in
`docs/AUDIT_LOOP_STATE.json`.
