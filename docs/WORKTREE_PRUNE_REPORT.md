# Worktree Prune Report

Date: 2026-12-05
Repository: `C:\Users\dethrad\Desktop\dev\go-revamp` (shared `.git`, 17 worktrees)
Base branch for comparison: `revamp` at `d86c683`

"Commits ahead" is `git rev-list --count revamp..<target>`.
"Merged into revamp" is `git merge-base --is-ancestor <target> revamp`.
"Dirty files" is `git -C <worktree> status --porcelain` line count.
Nothing here was modified, moved, or removed.

## Table

| worktree path | branch | commits ahead of revamp | merged into revamp? | dirty files |
|---|---|---|---|---|
| `C:/Users/dethrad/Desktop/dev/GO` | `main` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/build-release` | detached @ `750a11c5` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/design-master-mgt-20261203` | `design/master-mgt-20261203` | 1 | no | 1 (`.commandcode/`) |
| `.../go-revamp-6bd4b992/design-master-mgt-opus-20261203` | `design/master-mgt-opus-20261203` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/design-mgt-review2-20261203` | `design/mgt-review2-20261203` | 1 | no | 0 |
| `.../go-revamp-6bd4b992/fix-backfill-correctness` | `fix/backfill-correctness` | 0 | yes | 1 (`.commandcode/`) |
| `.../go-revamp-6bd4b992/fix-backfill-retry-window` | `fix/backfill-retry-window` | 1 | no | 0 |
| `.../go-revamp-6bd4b992/fix-backfill-review-followups` | `fix/backfill-review-followups` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/fix-mgt-ledger-cap-and-dedupe` | `fix/mgt-ledger-cap-and-dedupe` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/mgt-c1-verify-rc` | `mgt/c1-verify-rc` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/perf-backfill-profile` | `perf/backfill-profile` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/ui-profile-chart-fallback` | `ui/profile-chart-fallback` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/ui-profile-status-line` | `ui/profile-status-line` | 0 | yes | 0 |
| `.../go-revamp-6bd4b992/verify-mgt-7fb3fad-gate` | detached @ `8b84a1be` | 0 | yes | 1 (`.commandcode/`) |
| `.../go-revamp-6bd4b992/work-mgt-chunk1` | `work/mgt-chunk1` | 0 | yes | 1 (`.commandcode/`) |
| `.../go-revamp-6bd4b992/work-mgt-release-conditions` | `work/mgt-release-conditions` | 0 | yes | 1 (`.commandcode/`) |
| `C:/Users/dethrad/Desktop/dev/go-revamp` | `revamp` (current) | 0 | yes | 0 |

`git worktree prune --dry-run -v` reported no stale administrative records: every
registered worktree directory still exists.

## SAFE-TO-PRUNE

Merged into `revamp`, no dirty files, and a branch/worktree name containing no
live task id.

- `.../go-revamp-6bd4b992/design-master-mgt-opus-20261203` — `design/master-mgt-opus-20261203`
- `.../go-revamp-6bd4b992/fix-backfill-review-followups` — `fix/backfill-review-followups`
- `.../go-revamp-6bd4b992/fix-mgt-ledger-cap-and-dedupe` — `fix/mgt-ledger-cap-and-dedupe`
- `.../go-revamp-6bd4b992/mgt-c1-verify-rc` — `mgt/c1-verify-rc`
- `.../go-revamp-6bd4b992/perf-backfill-profile` — `perf/backfill-profile`
- `.../go-revamp-6bd4b992/ui-profile-chart-fallback` — `ui/profile-chart-fallback`
- `.../go-revamp-6bd4b992/ui-profile-status-line` — `ui/profile-status-line`
- `.../go-revamp-6bd4b992/build-release` — detached @ `750a11c5`, nothing unique to lose (reachable from `revamp`)

Caveat on the task-id criterion: the repository holds no machine-readable task
ledger (no status column in `docs/`, no board file). The gate was applied
literally — a branch name matching `MGT-<digits>` or `DS-<digits>`. None do; the
numbers in `design-master-mgt-20261203` are dates, not task ids. Treat this list
as "no task id found in the name", not as "confirmed no live task".

## NEEDS-A-LOOK

- `.../design-master-mgt-20261203` — unmerged (1 commit ahead) and dirty (`.commandcode/`).
- `.../design-mgt-review2-20261203` — unmerged (1 commit ahead).
- `.../fix-backfill-retry-window` — unmerged (1 commit ahead); head commit is
  `9c9b5b2 wip: preserve uncommitted work from session …`, so real work lives only here.
- `.../fix-backfill-correctness` — dirty (`.commandcode/`).
- `.../verify-mgt-7fb3fad-gate` — dirty (`.commandcode/`), and a detached HEAD.
- `.../work-mgt-chunk1` — dirty (`.commandcode/`).
- `.../work-mgt-release-conditions` — dirty (`.commandcode/`).
- `C:/Users/dethrad/Desktop/dev/GO` — merges clean and is not dirty, but it is the
  primary worktree that holds the `main` branch checkout; removing it deletes a
  working copy, not just a task scratch dir. Owner decision.
- `C:/Users/dethrad/Desktop/dev/go-revamp` — the current worktree; cannot be pruned
  from inside itself.
- Every `.commandcode/` entry above is untracked agent/editor state, not source.
  It is the only reason those worktrees are dirty; excluding it would make
  `fix-backfill-correctness`, `verify-mgt-7fb3fad-gate`, `work-mgt-chunk1` and
  `work-mgt-release-conditions` clean-and-merged. Listed as NEEDS-A-LOOK because
  the rule is literal: dirty files present.

## Close-out verification: C1, C2, C3

### C1 — `eodWorkers = 12`, and the binary is newer than that commit

- `internal/backfill/manager.go:41` — `var eodWorkers = 12`; `manager.go:46` sets
  `eodConcurrency = eodWorkers`, and the worker loop at `manager.go:897` ranges to
  `eodConcurrency`, so production uses 12.
- Commit that introduced it: `f63ca15 perf(backfill): twelve archive workers,
  measured on the merged pipeline`, committed 2026-12-04 19:39:34 -0600. It is an
  ancestor of `revamp`.
- `bin/market-terminal.exe` — 29,860,352 bytes, `LastWriteTime`
  2026-12-05 13:12:41 -0600, i.e. after the commit. **Newer: true.**

### C2 — the ladder cap is visible in the written ledger row

- Guard: `internal/backfill/ledger_cap_test.go:99` reads `eod-state.json` back as
  bytes and requires the literal `"ladder_capped": true` in the row; the JSON key
  is declared at `internal/backfill/state.go:26`.
- `go test ./internal/backfill/ -run TestEODLadderCapIsRecordedInLedger -count=1`
  → PASS (1.12s).
- Proven as a real guard, not a passing test: I temporarily renamed the json tag
  to `ladder_truncated` and re-ran. The test failed and printed the actual on-disk
  row, which then read `"ladder_truncated": true`. Restored immediately; tree
  clean afterwards.

### C3 — exactly one `dropReason` and one `recordDropped`, each called

Repo-wide grep for definitions and call sites:

- `func (g *eodGate) dropReason(ctx context.Context) string` — `manager.go:90`, one definition.
- `func (m *Manager) recordDropped(...)` — `manager.go:153`, one definition.
- Calls: `m.recordDropped(&mu, &report, ticker, "pass cancelled")` at `manager.go:906`,
  `m.recordDropped(&mu, &report, ticker, gate.dropReason(ctx))` at `manager.go:914`,
  and `gate.dropReason(ctx)` at `manager.go:914`.

No second definition or dead duplicate of either name exists anywhere in the repo.

---

Nothing was deleted. The owner prunes.
