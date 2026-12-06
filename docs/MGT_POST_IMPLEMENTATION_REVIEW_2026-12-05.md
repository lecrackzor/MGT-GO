# MGT post-implementation review — 2026-12-05

Scope: branch `revamp` at `622a99c`, tree clean. Read-only: no code changed, the gate was not run, and no test or mutation was executed in this review. Build and test status is taken from the owner's report (`go build ./...` clean, `go test ./...` passing), not re-run here.

Bottom line: the 19:00 cutoff is fixed and pinned by tests. The two paths that matter most when a day goes wrong are not. A day that never settles is abandoned silently when its window closes, and a capped day settles looking complete. The project is closed on the items it tracked, but it is not yet trustworthy as "the backfill recovers every session".

Line references are `path:line` in this worktree. **INFERRED** marks reasoning I did not verify by running code.

---

## 1. What the backfill does on a day that never settles

**Entry.** The backfill loop ticks every 30 s (`internal/app/app_session.go:88`) and calls `RunEODIfDue(ctx, now)` each tick (`app_session.go:120`).

**Which day is attempted.** `RunEODIfDue` (`internal/backfill/manager.go:498`) asks `archiveSessionServedAt` (`manager.go:466-476`) which session the server is serving right now. Each session has a window from `max(17:00 ET, EODBackfillTime)` to 17:00 ET on the next trading day (`manager.go:449-459`). A day that is still unsettled is therefore retried for the whole window, not for a fixed number of attempts.

**Throttle.** At most one attempt per 15 minutes per session (`manager.go:430`, enforced at `manager.go:512` via `markPassAt`, `manager.go:525-536`). A settled session is skipped entirely (`manager.go:509`, `allSettled` at `manager.go:482-491`).

**One pass.** `RunEOD` (`manager.go:878`) refuses to overlap (`begin`, `manager.go:884`) and runs all tickers on 12 workers (`manager.go:41`, `manager.go:897`).

**Per ticker.** `recoverTickerEOD` (`manager.go:1026`):
- A ticker with a ledger record of `Source == "eod"` returns immediately (`manager.go:1027-1034`). This is the only thing that stops re-downloading a settled ticker.
- Otherwise it downloads the full archive. Every failure below returns an error with **no ledger write**, so the ticker stays unsettled:
  - transient request error (`manager.go:1107`);
  - archive date missing from the response (`manager.go:1113`);
  - server still serves an earlier session (`manager.go:1121`);
  - zero rows recovered (`manager.go:1148`).

**What that means in practice.**
- It does **not** retry forever. It retries only while the window is open. A weekday session gets about 95 attempts (Mon 17:15 to Tue 17:00). A Friday session over the weekend gets about 287 (Fri 17:15 to Mon 17:00, roughly 72 h at 15 min).
- It has **no attempt cap and no backoff** inside the window. Each attempt re-downloads the whole archive for each unsettled ticker. The bench comment records an archive of about 85 MB (`manager.go:23-24`). Over a weekend that is on the order of 287 × 85 MB ≈ 24 GB of transfer per stuck ticker (**INFERRED**: the bench size, not a measured figure for a stuck day).
- The download is streamed to a temp file, capped at 512 MB (`internal/api/history.go:188`), and removed by a `defer` (`history.go:196-199`).

**What the operator sees.**
- **Logs.** Each pass writes one line per ticker: `failed [i/n]` for errors (`manager.go:936`) and `already recovered, skipped` for every settled ticker (the `else` branch, `manager.go:938-942`). So with one stuck ticker, every 15 minutes logs every ticker in the universe. Over a weekend that is thousands of lines.
- **Header chip.** `frontend/main.js:1046-1061` reads `/api/backfill-status`. If `last_error` is set it shows `Backfill: error` with the last error as the tooltip (`main.js:1050-1053`). That value comes from the most recent pass only: `begin` replaces the report (`manager.go:339-348`), and so does `finish` (`manager.go:350-358`). The intraday sweep also calls `begin` (`manager.go:553-556`), and it runs every 30 min during market hours (`manager.go:596-620`). So the error is replaced during the next session's market hours.

**What happens when the window closes (the silent part).**
- At the next trading day's 17:00 the server serves that day. `archiveSessionServedAt` now returns the new session, so the old one is never attempted again.
- Nothing re-targets it. `CatchUp` only attempts the market date or the previous trading day (`manager.go:402-424`). `SweepMajors` is majors-only. `RunEODIfDue` only attempts the served day.
- No record is written for the abandoned ticker-days. The "archive moved past this session" record (`manager.go:1122-1125`) is only written if a pass targets an older date than the server serves. The window logic never does that.
- Result: the ticker-day stays unsettled in the ledger, with no marker, no log line at close, and the header chip goes back to showing the newest pass (`Backfill: <date> recovered` or `idle`). The gap is invisible.

**Publication-lag variant (INFERRED).** If Monday's export is published after 17:00 (Friday's window end) but before 17:15 (Monday's window start), there is no attempt for Friday. Monday's pass then sees "still serves Friday" (`manager.go:1121`) and only retries Monday. Friday's unsettled tickers get no further attempts even though the server may still serve Friday until Monday's export lands.

## 2. Is the retry fix protected?

**Protected.** `TestArchivePassRetriesPastNineteen` (`internal/backfill/eod_retry_window_test.go:25-121`) fails if the 19:00 cutoff comes back:
- `20:57` on the production day (`eod_retry_window_test.go:36-41`),
- `19:01` (`:43-47`),
- next morning `09:00` (`:48-53`, which would also catch an end-of-window regression),
- Saturday and Monday still serving Friday (`:54-65`).

The 19:00 regression is protected.

**Not protected** (each of these could regress with the suite still green):
1. **The 15-minute throttle through `RunEODIfDue`.** Removing the `markPassAt` call at `manager.go:512` would turn the loop into an archive request every 30 s. `TestMarkPassAtUsesTheCallersClock` (`eod_retry_window_test.go:166-179`) tests the helper, not the call site. The only test that calls `RunEODIfDue` twice (`:150`, `:158`) makes the second call 30 minutes later on an already settled day, so `allSettled` (`manager.go:509`) returns first. **INFERRED** from reading: no test fails if line 512 is removed. I did not run a mutation to confirm.
2. **The never-settling path.** Every case in `TestArchivePassRetriesPastNineteen` serves a valid archive that settles on the first attempt. No test drives `RunEODIfDue` through a failing archive, through "still serves", or across window close. This is the production scenario in question 1, and it has no test.
3. **The abandonment producer.** The "archive moved past" branch (`manager.go:1122-1125`) has no test that produces it. `TestSkippedRecordShortCircuits` (`internal/backfill/manager_test.go:529-570`) seeds the record and checks the short-circuit only.
4. **The worker count** is pinned (`eod_retry_window_test.go:183-190`), so that one is protected.

So the fix's headline behaviour is protected, but the behaviour that determines whether a bad day gets recovered is not. A regression to "stop at the close" or "no throttle" would pass the suite.

## 3. Can a day settle truncated and look complete?

**Yes.** Three facts combine:

- **The cap keeps the earliest ladders and drops the rest, and it truncates by endpoint name.** `WriteFillLadders` sorts each endpoint's fills by time (`internal/database/profile_fill.go:373`) and breaks at the cap (`profile_fill.go:395-397`). Endpoints are processed in sorted name order (`profile_fill.go:368`), and once the cap is hit the loop stops for every later endpoint (`profile_fill.go:426-428`). So the afternoon of the session is lost first, and the alphabetically-late endpoints can end up with zero ladders in a capped day.
- **A capped day settles.** `Capped: report.LadderCapHit > 0` (`manager.go:1162`) is stored, and the settled check at `manager.go:1027-1034` returns early whether or not `Capped` is set. The day is never retried.
- **Nothing downstream can tell.** The `Capped` flag is persisted as `ladder_capped` in `eod-state.json` (`internal/backfill/state.go:22-26`). A grep of the repository shows nothing reads it except `state.go`, `manager.go` and `ledger_cap_test.go`. The profile fill tables carry no marker: `WriteFillLadders` writes none (`profile_fill.go:305-430`), and the only other code that names those tables is `trim.go`. The header chip does not show `LadderCapHit`. The only operator signal is one log line at the time of the write (`manager.go:1186-1190`).
- Scalars are written without the cap (`writeRecovered`, `manager.go:1170-1185`), so the chart rows look complete even when the ladders are not.

**Verdict: a capped day is indistinguishable from a complete day for any reader of the data.** The only record of truncation is a JSON flag in the ledger that no code path surfaces. `ledger_cap_test.go` (`:72-107`) checks the ledger record and the no-retry rule, not what a reader sees. The owner's commit `ce4b9e8` asserts the ledger row, not the data.

This is a data-integrity finding. A capped day is permanently incomplete (the archive rolls off, and the cap is deliberate so it is not retried), and nothing in the product says so.

## 4. Dead code

- **Unreachable code: none found.** Every function in `manager.go`, `state.go` and `session.go` has at least one non-definition reference in production code. This is a word-level grep, so comments can inflate the count (**INFERRED**). The lowest-count functions (`flattenScalars`, `newStateStore`) are worth a look but are reachable.
- **Duplicated logic: "when does the archive open" is defined twice.** `CatchUp` hard-codes 17:00 (`manager.go:415`), while `archiveRetryWindow` uses `max(17:00, EODBackfillTime)` (`manager.go:449-455`). A startup between 17:00 and the configured time attempts the new session before the window opens, and that attempt is logged as an error on the chip.
- **Three entry points with different rules.** `RunEODIfDue` (window and throttle), `CatchUp` (neither, calls `RunEOD` directly) and `archiverun/run.go:71` (`RunEOD`, manual). All three share one `begin` guard, so they cannot overlap, but they do not share the window rule.
- **Minor redundancy.** `flat` (`manager.go:1131-1139`) rebuilds a slice from `fills` (`manager.go:1044`). It copies slice headers, not bytes, so the cost is small.
- **Test-only seams.** `eodConcurrency` (`manager.go:46`) and the visit hook are set only by tests, and both are documented as such. Acceptable.

## 5. Ship readiness

**No, I would not run this against live data tonight unattended.** These are the blockers, in order:

1. **Abandoned days are silent** (section 1). A bad session leaves a permanent gap with no marker and no visible signal once its window closes.
2. **Capped days look complete** (section 3). A permanently truncated day is presented as a normal day.
3. **Memory is unbounded per ticker, and the recovery runs inside the live process.** `scalars` (`manager.go:1042`, `mergeScalars` at `manager.go:1053`) holds every 1 Hz sample of the session in memory, and `fills` (`manager.go:1044`, `:1076`) holds every kept ladder payload as uncompressed JSON until the whole archive is parsed. The 200 MB cap (`internal/config/constants.go:41`) limits bytes written to disk after that, not RAM. The bench comment records about 15.7 GB peak heap and about 24 GB RSS with 12 workers (`manager.go:37-38`). This is the same process as the live collector (`app_session.go:88`), so an out-of-memory kill during a pass takes the live feed down with it. Which of the two buffers dominates is **INFERRED** and was not profiled.
4. **The throttle is untested** (section 2). A regression would hammer the archive every 30 s during the window.
5. **The benchmark is not reproducible from the repo.** The in-repo fixture is a 20-minute trim (`internal/backfill/bench_test.go:20-24`). The full-day runs need `MGT_EOD_ARCHIVE_DIR` (`bench_test.go:232-243`), and those archives are not in the repository. The worker choice rests on numbers nobody can re-run from here.

To change my answer I would need: a close marker or a final retry for an abandoned day, a visible flag on capped days (in the data or in the chip), memory bounded per ticker (write ladders as they are kept, or per endpoint chunk), a test that drives the throttle and the never-settling window, and a full-day memory measurement on a machine the owner actually runs.

## 6. What the close-out did not look at

- **Memory versus the worker count.** The close-out decided 12 workers on throughput and wrote "limit is cores, not RAM" (`manager.go:37-38`), while the same comment records about 24 GB RSS. Nobody checked whether the owner's host has that memory, or whether the recovery should be isolated from the live collector. The worker count was measured and the memory was not put in the decision.
- **Observability is last-pass only.** The chip and `Status()` describe the most recent pass, and every pass replaces the report. No view of "unsettled ticker-days across the window" exists anywhere in the product.
- **Temp files on crash.** The archive temp file is removed by `defer` (`internal/api/history.go:196-199`). A hard kill mid-parse leaves an `eod-archive-*.zip` of up to 512 MB in the OS temp directory. `removeOrphanTemps` (`internal/backfill/state.go:152`) only cleans ledger temp files. **INFERRED** from code: not observed.

---

## Single biggest risk

**A day can be incomplete, and nothing in the product says so.** A session that cannot settle inside its window is dropped without a marker (section 1). A session that hits the ladder cap settles as if complete, and its missing afternoon and late endpoints are unrecoverable once the archive rolls off (section 3). Both are permanent and silent, and both are the failure the owner was asking about when they said the project had been "working for a while".

## Evidence index

- Retry window and throttle: `internal/backfill/manager.go:430, 449-459, 466-476, 482-491, 498-516, 525-536`
- Per-ticker outcomes and settling: `internal/backfill/manager.go:1026-1034, 1107, 1113, 1121-1125, 1148, 1154-1164`
- Cap: `internal/database/profile_fill.go:368, 373, 395-397, 426-428`; `internal/backfill/manager.go:1162, 1186-1190`; `internal/backfill/state.go:22-26`
- Memory: `internal/backfill/manager.go:23-38, 1042-1053, 1076, 1131-1139`; `internal/api/history.go:188, 196-199`
- Operator surface: `internal/app/app_session.go:88, 111, 120, 147`; `internal/app/recovery_gate.go:148-160`; `frontend/main.js:1046-1061`; `internal/backfill/manager.go:339-358, 553-556`
- Tests: `internal/backfill/eod_retry_window_test.go:25-190`; `internal/backfill/ledger_cap_test.go:26-107`; `internal/backfill/manager_test.go:529-570`; `internal/backfill/bench_test.go:20-24, 232-243`
