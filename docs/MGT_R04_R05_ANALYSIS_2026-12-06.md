# MGT R04/R05 failure analysis — 2026-12-06

**What were R04 and R05?**

R04 and R05 are likely the fourth and fifth recovery/retry paths in the backfill system, referring to the incomplete-day scenario that the owner was asking about ("working for a while"). Based on the MGT_POST_IMPLEMENTATION_REVIEW_2026-12-05.md findings:

- **R04:** The retry path when a session never settles during its window (17:15 to 17:00 next day)
- **R05:** The capped-day path when the ladder cap is hit and settles looking complete

---

## Why they failed (no commits)

### R04 — Abandoned days are silent

**The issue:** A day that never settles inside its window is retried for about 95 attempts (weekday) or 287 attempts (weekend). But when the window closes, it is abandoned silently.

**What happens:**
- `RunEODIfDue` retries only while the window is open (`manager.go:449-459`)
- At the next trading day's 17:00, the server serves the new day
- `archiveSessionServedAt` now returns the new session, so the old one is never attempted again
- `CatchUp` only attempts market date or previous trading day (`manager.go:402-424`)
- Nothing re-targets the abandoned session
- **No record is written** — the "archive moved past" record is only written if a pass targets an older date than the server serves
- **Result:** The ticker-day stays unsettled in the ledger with no marker, no log line at close, header chip goes back to normal

**Why no fix commits:**
- Fixing R04 requires marking or final-retrying an abandoned day
- This is a data-integrity finding, not a performance tuning
- The owner stated "the project had been working for a while" — this was the production scenario, the unrecovered gap
- No code fix was attempted in this cycle

**Code locations:**
- Window logic: `internal/backfill/manager.go:430, 449-459, 466-476, 482-491, 498-516, 525-536`
- Per-ticker outcomes: `internal/backfill/manager.go:1026-1034, 1107, 1113, 1121-1125, 1148, 1154-1164`
- Operator signal (silent): `internal/app/app_session.go:88, 111, 120, 147`; `frontend/main.js:1046-1061`

**Test coverage:**
- `TestArchivePassRetriesPastNineteen` protects the 19:00 cutoff (passes)
- **No test drives the never-settling window:** Every case in that test serves a valid archive that settles on first attempt
- **Missing: test that calls `RunEODIfDue` through a failing archive, through "still serves", and across window close**

---

### R05 — Capped days look complete

**The issue:** When the ladder cap is hit (200 MB by default), the day settles as if complete. No signal tells the user the data is permanently truncated.

**What happens:**
- `WriteFillLadders` sorts each endpoint's fills by time and breaks at the cap (`profile_fill.go:395-397`)
- Endpoints are processed in name order; once the cap is hit, every later endpoint gets zero ladders
- Afternoon fills are lost first; alphabetically-late endpoints lose their fills entirely
- `Capped: report.LadderCapHit > 0` is stored and the settled check returns early whether `Capped` is set (`manager.go:1027-1034`)
- **The day is never retried**
- `Capped` flag is persisted as `ladder_capped` in `eod-state.json` (`state.go:22-26`)
- **Nothing downstream can tell:** No code path reads `ladder_capped` except state.go, manager.go, and ledger_cap_test.go
- Profile fill tables carry no marker; header chip does not show LadderCapHit; only one log line at write time
- **Result:** Capped days are indistinguishable from complete days for any reader of the data

**Why no fix commits:**
- Fixing R05 requires a visible flag in the data or UI, or a warning that cannot be missed
- This is a data-integrity and observability finding
- No visible fix was merged in this cycle

**Code locations:**
- Cap enforcement: `internal/database/profile_fill.go:368, 373, 395-397, 426-428`
- Cap recording: `internal/backfill/manager.go:1162, 1186-1190`
- Cap state: `internal/backfill/state.go:22-26`
- Operator signal (missing): `frontend/main.js` (no `LadderCapHit` display)

**Test coverage:**
- `ledger_cap_test.go` checks the ledger record and no-retry rule, not what a reader sees
- The owner's commit `ce4b9e8` asserts the ledger row, not the data itself
- **No test verifies that capped days cannot be distinguished from complete days by a downstream reader**

---

## Incomplete-day marker: what remains

### Entry point: `incomplete-day` marker not written
- When R04 abandons a day: no marker written (`manager.go:1122-1125` only writes if pass targets an older date)
- When R05 caps a day: `Capped` flag written but not surfaced
- **Missing:** A permanent record on abandoned/capped days that says "this day is incomplete"

### Three untested retry paths remain
1. **The 15-minute throttle through `RunEODIfDue`** — `markPassAt` call at `manager.go:512` has no regression test. Removing it would loop every 30 s during the window.
2. **The never-settling path** — No test drives `RunEODIfDue` through a failing archive, "still serves", or window close. This is the production scenario in question.
3. **The abandonment producer** — The "archive moved past" branch (`manager.go:1122-1125`) has no test that produces it. `TestSkippedRecordShortCircuits` seeds the record but only checks short-circuit.

---

## Current state on `revamp` branch

- **19:00 cutoff:** FIXED and protected by test (`TestArchivePassRetriesPastNineteen`)
- **R04 (abandoned days):** Still silent; incomplete-day marker not written
- **R05 (capped days):** Still look complete; `Capped` flag buried in ledger JSON
- **Memory:** Unbounded per ticker; can OOM the live process (24 GB RSS observed on bench)
- **Observability:** Last-pass only; no view of "unsettled ticker-days across the window"
- **Temp files on crash:** Archive temp files (up to 512 MB) may be left in OS temp on hard kill

---

## Blockers to shipping on live data (from MGT_POST_IMPLEMENTATION_REVIEW_2026-12-05.md §5)

1. **Abandoned days are silent.** A bad session leaves a permanent gap with no marker and no visible signal once its window closes.
2. **Capped days look complete.** A permanently truncated day is presented as a normal day.
3. **Memory is unbounded per ticker.** Recovery runs inside the live process; `scalars` holds every 1 Hz sample and `fills` holds every kept ladder as uncompressed JSON until parsing is done. 24 GB RSS observed with 12 workers. OOM kill takes the live feed down.
4. **The throttle is untested.** A regression to "stop at close" or "no throttle" would pass the suite.
5. **The benchmark is not reproducible.** Worker choice rests on numbers nobody can re-run from the repo.

---

## What was needed to change the answer

From review §5:

- A close marker or final retry for an abandoned day
- A visible flag on capped days (in the data or in the chip)
- Memory bounded per ticker (write ladders as they are kept, or per endpoint chunk)
- A test that drives the throttle and the never-settling window
- A full-day memory measurement on a machine the owner actually runs

**None of these were done in this cycle.** R04 and R05 remain incomplete-day paths that fail silently or invisibly.

---

## Why this matters

**Single biggest risk (from review §6):** A day can be incomplete, and nothing in the product says so. A session that cannot settle inside its window is dropped without a marker. A session that hits the ladder cap settles as if complete. Both are permanent and silent, and both are the failure the owner was asking about when they said the project had been "working for a while."
