# Incomplete-day marker — 2026-12-06 (R04)

Scope: branch `mgt/r04-incomplete-marker`. Written in `internal/backfill` and `internal/database` is unchanged; this note records what makes an incomplete ticker-day visible, and what could not be proven here.

This closes the two silent failures the 2026-12-05 post-implementation review named: a day that never settles is abandoned without a trace (section 1 of that review), and a capped day settles looking complete (section 3). The design decision behind both fixes is one derived field, so a reader never has to combine three flags.

---

## The one answer a reader gets

`record` (`internal/backfill/state.go`) now derives a single `status` on every save, written into the ledger JSON so a raw file reader sees it too:

- `complete` — the archive recovered the day in full.
- `capped` — settled, but the ladder write stopped at the per-day byte cap. The day is not retried (retrying would re-add a cap's worth every pass), but it no longer reads as complete.
- `unsettled` — attempted and still failing. Carries `attempts`, `last_error` and `last_attempt`. **Still retryable**: `settled()` is false only for this state, and the per-ticker short-circuit and `allSettled` both consult `settled()` rather than record presence.
- `skipped` — the archive moved past the session; permanently unrecoverable, not merely incomplete.

The field is computed by `record.status()` and never stored as separate state, so it cannot drift from the flags it summarises.

## Mode A — capped day, now named

`Report` gained `Capped []string`, the tickers the existing `LadderCapHit` count refers to. The count said three days were truncated without saying which; the archive rolls off, so a bare count could not point anyone at the incomplete day. The cap itself is unchanged and still settles the day.

## Mode B — attempted-and-failing day, now marked

Every failure return that deliberately leaves the day open now writes attempt evidence through `stateStore.attempt`, without settling:

- archive read error (rate limit, 404, 503),
- no Content-Disposition date,
- server still serves an earlier session,
- recovered zero rows,
- a write error while recovering.

A pass cancellation is **not** marked as an attempt: it is the worker's drop, recorded in `Skipped` with its reason, and the day stays untouched so a later pass recovers it.

A day that fails and later succeeds clears `last_error` on settle (so it derives `complete`/`capped`, not `unsettled`) and keeps its attempt count.

## Evidence

`internal/backfill/ledger_incomplete_marker_test.go` drives both modes and a control on one date and one ledger:

- mode A (SPX, tiny cap): `Report.Capped` names SPX, the record derives `capped`, and the ledger row shows `"status": "capped"`;
- mode B (AAPL, injected 503): the record derives `unsettled` with `attempts`, `last_error` and `last_attempt`, and a second pass retries it exactly once while the capped and complete days are not re-downloaded;
- control (QQQ, normal archive): derives `complete` and carries no capped/unsettled/skipped marker;
- all three statuses survive a reload through `newStateStore`.

Removing the attempt marker makes the mode-B clause fail (`ledger_incomplete_marker_test.go:100`), so the test is discriminating, not a check that marks everything.

## Gate

- Host (Windows, go1.27.4): `go build ./...` clean; `go test ./... -count=1` passing.
- `go test ./... -race` needs cgo, which this host has no C compiler for. Run in WSL (Ubuntu, go1.25.4, gcc) from a native ext4 copy of the tree:
  - `internal/backfill` and `internal/database` pass with `-race`; **no data race reported**.
  - Two golden tests (`TestEODRecoveryGoldenOutput`, `TestIntradayFillGoldenOutput`) fail under go1.25.4 only, on the gzip-compressed fill digest while the chart digest matches exactly. Proven a toolchain artifact, not this change: the same 2000-sample input gzips to 10,267 bytes / `75053577…` on go1.25.4 and 10,274 bytes / `494b39ea…` on go1.27.4. Both pass on the host toolchain.
  - `internal/app` and the root package do not build under WSL: the wails GUI needs GTK/webkit headers that are not installed there.

## Not proven here

- **What the operator sees on screen.** `Report.Capped` and the derived ledger `status` are the durable, machine-readable answer. The header chip (`frontend/main.js:1046-1061`) is outside this item's write scope and still shows only the newest pass; it does not yet surface `Capped` or per-day `status`. Wiring that is the remaining operator-facing step.
- **No `-race` run on the exact host toolchain**, for the cgo reason above.
