# MGT-GO release review — revamp vs v1.3.0

Date: 2026-12-04 · Base: `main` = v1.3.0 (`4bc9c43`) · Candidate: `revamp` (`1a9531a`)
Scope: upgrade/rollback, stale data under feed failure, time boundaries. This is not
a review of the D1–D7 / A1–A5 fixes themselves.

Every claim carries a tag:

- **VERIFIED**: read in the code, or run (stated which).
- **INFERRED**: follows from code that was read, but the effect was not observed.
- **CANNOT TELL**: needs a running build or real user data.

Nothing here was measured on a real user's data directory. Two things were run:
the NYSE calendar rules, from a copy of `internal/utils/market_hours.go` in a
scratch module, and read-only SQLite queries on the three fixtures in
`internal/database/testdata/`.

**Source documents.** The brief names `docs/RELEASE_2026-12-03.md` and
`docs/REVIEW_2026-12-03.md`. Neither exists on `revamp`, `main` or
`design/master-mgt-20261203` (VERIFIED, `git ls-tree`). This review used
`docs/RELEASE.md`, `docs/AUDIT_RESULT.md`, `docs/MASTER_DESIGN_2026-12-03.md` and
the code. `CHANGELOG.md` has no entry for revamp; its newest entry is v1.3.0
(VERIFIED). Step 5 of the release checklist is therefore still open.

---

## Verdict: SHIP WITH CONDITIONS

Upgrading over v1.3.0 data is mostly safe. Chart schema changes only add things
(new columns and a new table), nothing is deleted on launch, and v1.3.0 reads
chart files by explicit column lists, so revamp's extra columns do not affect it.

Three problems stand in the way of shipping. **Rolling back** silently corrupts
recovered ladders. Users with under 20 GB free silently **lose recovery** (and so
lose data permanently). The **health signal** that D1 was built to drive never
reaches the screen.

**Conditions (all four must hold):**

1. **M1.** Recovered ladders no longer use the `endpoint_profile_fill` layout that
   v1.3.0 reads (or rollback is formally unsupported and the installer backs up
   the data directory). The acceptance test in §A.5 passes.
2. **M2.** Writer and ingest health are visible in the UI, and the chart window
   shows when the feed has stalled.
3. **M3.** The disk-space floor no longer silently disables intraday gap fill and
   the majors catch-up.
4. **M4.** A test proves that an intraday fill followed by an EOD fill of the same
   day resolves recovered ladders correctly. Fix it if the test fails.

---

## A. Upgrade and rollback (the release blocker)

### A.1 First launch over a v1.3.0 data directory

| File | What revamp does on first launch | Tag |
|---|---|---|
| `config.yaml` | Read without strict field checks. 0 or negative values are replaced in memory: `eod_max_ladder_mb` 0→200, `min_free_gb`→20, `assumed_limit_per_min`→600, `max_sample_age_seconds`→120 (`internal/config/settings.go:254-272`). The **file is rewritten** the next time anything calls `SaveSettings`, and the rewrite carries the replaced values. | VERIFIED (load); INFERRED (what gets persisted) |
| `eod-state.json` (ledger) | Same format as v1.3.0; `internal/backfill/state.go` is unchanged. It is read, then rewritten as revamp settles days. Days that v1.3.0 marked settled are **never recovered again**, even when v1.3.0 recovered them with the pre-D-series bugs. | VERIFIED |
| Day chart `.db`, any day that gets opened | `migrateFile` drops two redundant indexes, which is idempotent and was already done in v1.3.0 (`internal/database/loader.go:693`). Otherwise the file is only read. | VERIFIED |
| Day chart `.db` that revamp **writes** to (today; recovered days) | `ALTER TABLE ADD COLUMN` for `src` and for a `<field>_ts` column next to **every** scalar the poll owns (`writer.go:387`, `writer.go:1178`). A typical 18-column file roughly doubles its column count. Each ALTER is its own statement, and "duplicate column" is ignored (`schema.go:52-61`). | VERIFIED |
| `.profiles.db` that gets opened, **even only to read** | `prepareProfileStore` runs `CREATE TABLE IF NOT EXISTS` for `endpoint_profile` and `endpoint_profile_fill` on the read path (`loader.go:872`). v1.3.0 did the same, so this is not new. Reading a historical day can still modify the file and its mtime, and fails on a read-only volume. | VERIFIED (pre-existing) |
| `.profiles.db` that revamp writes to | Adds `endpoint_seen` (`writer.go:965`). Writes **delta chains into `endpoint_profile_fill`**; v1.3.0 wrote full snapshots there (see A.3). | VERIFIED |
| Legacy `profiles_blob` chart files | Not migrated on launch. Migration exists only in the separate `cmd/migrate-legacy` tool. Revamp reads the blob through the `LoadProfile` fallback. The `spx_2026-11-18` fixture is such a file (it still has `profiles_blob`). | VERIFIED |

No launch path deletes or rewrites existing rows (VERIFIED for the paths above).

### A.2 What is lost or silently changed on upgrade

1. **Rows outside 09:30–16:00 ET stop being shown.** `LoadChartData` and
   `LoadTickerData` now filter on `sessionBounds(date)` (`loader.go:171`,
   `loader.go:288`) and count the excluded rows for a chip. The rows remain on
   disk. The fixtures hold 1 such row each (VERIFIED by query: a 07:59
   next-morning pre-open row). The change is intentional, and the chip announces
   it.
2. **A stored 0 on a level column now reads as a gap.** In the `spx_2026-11-18`
   fixture, 1,563 of 2,491 rows have `zero_gamma = 0` (VERIFIED by query). v1.3.0
   showed those rows as 0; revamp shows "—" or draws a gap (`level_fields.go:66`).
   This is intentional.
3. **Major levels that v1.3.0 stored as 0 are never repaired.** `major_call_gamma`
   and `major_put_gamma` are LevelFields (`level_fields.go:25`), so a stored 0
   reads as a gap. But the fill now selects only NULL as "missing"
   (`loader.go:340`, `major_levels.go:113`), and its comment calls a stored 0 "a
   real level". The two rules contradict each other. v1.3.0's fabricated 0s
   (the D7 defect) therefore stay as permanent gaps that the feed is never asked
   to fill again. VERIFIED (code); the size of the impact is CANNOT TELL.
4. **Config semantics change and survive a rollback.** `eod_max_ladder_mb: 0` used
   to mean unlimited and now means 200 MB. If revamp saves settings, the file
   says 200, and v1.3.0 then honours 200 too. INFERRED.
5. **Recovery is disabled outright below 20 GB free (M3).** `watchBackfill` checks
   the floor once at startup and **returns**. That skips `CatchUp`,
   `FillMajorsCatchUp`, and the 30-second loop that runs the EOD and intraday
   passes (`internal/app/app_session.go:75-82`). The only trace is a log line.
   The majors feed and the intraday route keep only a few days, so any session
   missed during that time is **lost permanently**. A v1.3.0 user with 15 GB free
   upgrades and silently loses all gap fill. VERIFIED (code).
6. **Holiday folders from before 2026 now open the wrong day.** v1.3.0's calendar
   knew only 2026–2028, so a 2020–2025 holiday could have received a folder.
   `GetAvailableDates` filters weekends, not closures (`app_market.go:153`), so
   that folder is still offered. Opening it, `MarketDataDir` maps the date to the
   previous trading day (`paths.go:111`). The result is that day's folder,
   filtered by the holiday's session bounds: an empty chart with an
   "Out-of-session: N" chip. The holiday folder's own rows cannot be reached.
   VERIFIED (code); whether any user has such folders is CANNOT TELL.

### A.3 Rollback: v1.3.0 reading what revamp wrote

| Artifact | v1.3.0 behaviour | Tag |
|---|---|---|
| New chart columns (`src`, `*_ts`) | Ignored: v1.3.0 selects explicit column lists (`main:internal/database/loader.go`, no `SELECT *`). When v1.3.0 writes after a rollback, those columns are left NULL, which revamp reads as "unknown" and as falling back to the row time. | VERIFIED |
| `endpoint_seen` table | Ignored by v1.3.0. **After a rollback and then a second upgrade**, v1.3.0 has written newer ladders while `endpoint_seen` stayed old. `staleLayerNote` (`profile.js:727`) then flags every layer of that day as "Stale … (collection paused)" until revamp writes the endpoint again. For a past day, that never happens. | VERIFIED (code); INFERRED (scenario) |
| **`endpoint_profile_fill` (M1)** | **Broken.** Revamp now stores a keyframe followed by up to 39 deltas (`profile_fill.go:215-245`). v1.3.0 reads `ORDER BY timestamp DESC LIMIT 1` and returns the gunzipped row **as a full ladder** (`main:internal/database/profile_fill.go:36,54`). After a rollback, most recovered instants serve a delta (`{"_d":1,"_f":2,"n":k,"strikes":[changed only],…}`) as if it were a complete ladder. Recovered profile panes show partial or wrong ladders, with no error. Revamp writes fill rows on **first launch** (startup `CatchUp` recovers the last session), so one launch is enough. | VERIFIED (both read and write paths); INFERRED (how it renders) |
| `config.yaml` | yaml.v3 without `KnownFields`: unknown keys are ignored (VERIFIED on `main`). The persisted 200 MB cap applies (A.2 #4). | VERIFIED/INFERRED |
| `eod-state.json` | Same format. Days that revamp settled are not re-recovered by v1.3.0, and that is correct. | VERIFIED |
| Placeholder zeros | v1.3.0 writes level 0s and spot 0 again. After a second upgrade, revamp masks them on read. Not harmful. | INFERRED |

### A.4 Interrupted or repeated migration

- **Launch-time steps** (DROP INDEX IF EXISTS, ADD COLUMN with duplicate ignored,
  CREATE TABLE IF NOT EXISTS): each is idempotent, and a crash between them
  leaves a file that the next launch completes. VERIFIED.
- **`cmd/migrate-legacy`, interrupted.** The steps run in this order: write
  `.profiles.db.migrating` → verify → copy to `.pre-migrate` → `DROP COLUMN
  profiles_blob` (`migrate.go:88`) → rename `.migrating` (`migrate.go:93`). If
  the process dies after the DROP and before the rename, the chart has no blob
  and the ladders sit in an orphaned `.migrating` file. A **rerun** reports
  "no profiles_blob column" and skips (`migrate.go:126`), so the orphan is never
  installed. The ladders for that day vanish until someone restores
  `.pre-migrate` by hand. VERIFIED (code). The window is small, and the tool is
  run manually.
- **`cmd/migrate-legacy`, run twice.** The second run skips with "sibling profile
  file already exists" (`migrate.go:141`). Idempotent. VERIFIED.
- **Run while the app is collecting.** The tool opens the file read-write and does
  not coordinate with the app's pool. CANNOT TELL whether the backup copy can
  catch a torn WAL state.

### A.5 Acceptance test (written, not run)

`internal/upgrade/upgrade_rollback_test.go`, with build tag `upgrade`. It needs
a v1.3.0 binary of the loader, built from a `git worktree` of `main` as a small
`cmd/v130-dump` that prints JSON.

```go
//go:build upgrade

// Proves: a v1.3.0 data directory loads in revamp without loss beyond the
// documented masks, and v1.3.0 still reads everything revamp wrote.
func TestUpgradeThenRollback(t *testing.T) {
	dir := t.TempDir()
	// 1. A v1.3.0 data dir: the three testdata fixtures placed as day folders
	//    (spx 11-18 with profiles_blob; es_spx 12-02 chart + profiles), a
	//    config.yaml with eod_max_ladder_mb: 0, and an eod-state.json with one
	//    settled day.
	seedV130Dir(t, dir)
	before := v130Dump(t, dir) // v1.3.0 binary: LoadChartData, LoadTickerData,
	                           // LoadProfile at 5 instants per day, as JSON.
	shaBefore := hashTree(t, dir)

	// 2. A revamp first launch: load everything, then run one intraday fill and
	//    one EOD fill against a fake API client serving fixture ladders for the
	//    es_spx day (same instants, some overlapping), then Close.
	after := revampDump(t, dir)
	runRevampRecovery(t, dir, fakeClientFromFixtures(t))

	// 3. Upgrade without loss: every v1.3.0 value equals revamp's value, except
	//    (a) rows outside 09:30-16:00 (count == out_of_session),
	//    (b) a level column whose v1.3.0 value is 0 -> revamp nil,
	//    (c) spot <= 0 -> nil.
	assertEqualModuloMasks(t, before, after)
	// No pre-existing row changed: compare every pre-existing (timestamp, col)
	// in every .db against shaBefore's row dump.
	assertNoExistingRowChanged(t, dir, shaBefore)

	// 4. Rollback: the v1.3.0 binary reads the directory revamp wrote.
	rolled := v130Dump(t, dir)
	// The ladder at every recovered instant must equal revamp's rebuilt ladder.
	// FAILS TODAY (M1): v1.3.0 returns the delta row as the ladder.
	assertRecoveredLaddersEqual(t, rolled, revampDump(t, dir))
	// And a v1.3.0 chart load must not error on the new columns or tables.
	assertNoErrors(t, rolled)

	// 5. Second upgrade after v1.3.0 wrote: v1.3.0 appends ladders to the es_spx
	//    day, then revamp loads it. Expect no "Stale" note on a day whose newest
	//    ladder is newer than endpoint_seen (fails today; see A.3).
	v130Append(t, dir)
	assertNoFalseStale(t, revampDump(t, dir))

	// 6. Repeat and interrupt: run the revamp launch twice -> identical
	//    hashTree. Kill migrate-legacy after the DROP COLUMN via a test hook ->
	//    the rerun must install or restore, not skip (fails today; A.4).
}
```

M4 needs a smaller unit test in `internal/database`. Write an intraday
`WriteFillLadders` batch at t=10:00:00..10:05:00, then an EOD batch for the
whole day at a different cadence. Compare `profileFillAt` at every EOD instant
with the EOD source ladder.

---

## B. Stale data under feed failure

How the age system works today:

- The ingest gate rejects any endpoint whose vendor time is more than 120 s
  behind **the local clock** (`data_collection.go:650`, `:812`).
- The main window greys a cell once its own `_asof` is more than 15 s old
  (`frontend/main.js:1230`).
- The chart's stale-layer note compares each layer's `endpoint_seen` with the
  **snapshot's own timestamp**, not with now (`profile.js:727`).
- `WriterHealth()` and `IngestStats()` are bound to the frontend, but **no
  frontend code calls them** (VERIFIED: `grep` finds them only in
  `frontend/bindings/`). The red header chip in
  `MASTER_DESIGN_2026-12-03.md:507` does not exist. D1 fixed the counter, but the
  count is only ever written to the log (`app_session.go:145`, `:155`).

| Failure | Number that can go stale with no signal | Why | What the UI should show | Tag |
|---|---|---|---|---|
| **API stalls / stops mid-session** | Chart window: the **spot readout** (`chart-main.js:1870`), the **zero-gamma and major level lines**, and **every profile layer**. Main window: **Net gamma** (`main.js:1190` passes `null` as its age, so it is never greyed). | Spot readout has no age. When all endpoints stop together, `at - seen` stays 0, so `staleLayerNote` is silent. The market pill keeps saying "Open". | A header chip computed against **now**: "Feed stalled 0:42 — last data 10:31:07 ET". It should come from `WriterHealth.last_committed` and the newest vendor time. Grey the spot readout and the layers past 2× cadence. Grey Net whenever any input is grey. | VERIFIED (code); INFERRED (what the user sees) |
| **Local clock fast or slow by more than 120 s** | **Everything**: every sample is rejected as `stale` (or `out_of_session`). The DB stops growing, and the main window greys every value. | The gate ages vendor time against `time.Now()` on the user's PC. The only trace is the `RejectedStale` counter in the log. The main window shows grey values, but nothing says *why*, and a restart does not help. | An ingest chip: "All samples rejected: clock differs from vendor by N s". Better still, age against the HTTP `Date` header. | VERIFIED (code); INFERRED (effect) |
| **Out-of-order ticks** (within 120 s) | Chart bars at the late timestamps; `endpoint_seen`. | The chart's incremental load asks for `timestamp >= since` (`loader.go:193`), so a late row older than the last bar is never fetched until a full reload. The `endpoint_seen` upsert overwrites unconditionally (`writer.go:976`) with the batch's *last-arrived* timestamp (`writer.go:987`), not the maximum, so it can move backwards and raise a false "Stale" note. | Use `vendor_ts = max(vendor_ts, excluded.vendor_ts)`. Do a periodic full reload, or fetch with `since − window`. | VERIFIED (code) |
| **Writes failing (disk, lock)** | Everything after the last commit, in both windows. | `writeErrors` is counted but not shown (above). | The same chip, red: "SPX: 37 write errors, last commit 10:29:55". | VERIFIED |
| **No timestamp in the main-window payload** | "Last update" cell. | Falls back to `new Date()`, which looks fresh (`main.js:1201`). This was already true in v1.3.0. | Show "—". | VERIFIED (pre-existing) |
| **Shutdown while samples are queued** | The last samples of the session. | `close()` closes each queue's `done` channel (`writer.go:1444`) and immediately flushes `pendingWrites`, without waiting for `runWriteQueue` (`writer.go:146`) to drain. Samples it drains afterwards land in `pendingWrites` after the final flush, or hit a closed pool. | Wait for each worker to finish before the final flush. | VERIFIED (code); INFERRED (loss is at most the queued samples, usually few) |

---

## C. Time boundaries

**Timezone source.** It is explicit: `America/New_York` with the IANA database
embedded via `main.go:11` (VERIFIED). If loading fails, the code falls back to
UTC with only a log line (`market_hours.go:19`). The app binary cannot reach that
fallback, but **none of the `cmd/*` tools import `time/tzdata`** (VERIFIED:
`grep -L` over `cmd/*/main.go`). That includes `mgt-audit`, which step 2 of the
release checklist depends on, and `majors-backfill`, which writes to day files.
On a Windows machine without a Go installation they run on UTC: session bounds
shift by 4–5 h. Ingest is unaffected; the audit verdict and the targets of
majors-backfill are not. INFERRED.

**DST.** Vendor timestamps are Unix seconds. Every boundary is built with
`time.Date(..., MARKET_TIMEZONE)` (the 8:30 rollover, 09:30 and 16:00). DST
switches at 02:00 on a Sunday, which is never inside a session, so filing and
session bounds are correct across both transitions (INFERRED; not run). The
chart's market pill is the exception. It fetches open and close **once** per
window (`chart-main.js:1912-1915`), converts them to local time on that day, and
then compares local clock time every second. A chart window left open across a
DST weekend, on a PC outside the ET zone, is 1 h wrong until reopened.

**Session rollover.** Live filing uses `GetMarketDateForDate(vendor time)`, and
the ingest gate only admits vendor times within [open − 60 s, close + 60 s] of
the market date at fetch time. A live sample therefore cannot be filed under the
wrong trading date (VERIFIED, `data_collection.go:806-818`, `writer.go:398-405`).
**But the 60 s slack is not mirrored on the read side.** The writer accepts
09:29:00–09:29:59 and 16:00:01–16:01:00. The loader (`loader.go:288`) and the
audit (`cmd/mgt-audit/main.go:624`) use strict [09:30, 16:00]. Rows from the
slack window are stored, then hidden from the chart, and raise the chip
"Out-of-session: N … the folder may hold another session's bars" on a normal day.
The audit also counts them as `out_of_session`, and the release checklist step 2
requires zero of those. VERIFIED (code). How often vendor times fall in the
slack window is CANNOT TELL.

**Holidays.** The rules agree with the explicit tables for every weekday from
2025 to 2030 (VERIFIED by running the code; the 2025-01-09 special closure is
caught by the table). Defects found:

- **An observed New Year's Monday is missed.** When Jan 1 is a Sunday, the check
  at `market_hours.go:418` only matches `day == 1`, so Monday Jan 2 is not a
  closure. 2034-01-02 returns `false` (VERIFIED by run), and the app would
  collect and create a folder that day. No year from 2026 to 2033 is affected.
- **`isEarlyClose` is true on full-closure days.** For 2026-07-03 and 2027-12-24
  it returns true (VERIFIED by run). `MarketOpenCloseTimes` then reports a 13:00
  close for a day with no session. This is harmless while callers check the
  closure first, which `IsMarketOpenAt` does.
- **The chart market pill ignores weekends and closures.** On a Saturday or a
  holiday morning it shows "Open · … to close", because `GetMarketHoursLocal`
  returns the previous session's hours (`app_market.go:201`) and the pill checks
  only the clock (`chart-main.js:1826`). This was already true in v1.3.0.

**Derived figures.** The writer-health and ingest maps are never reset at
rollover. They are cumulative per process, so "write errors" after a multi-day
run mixes several sessions (INFERRED). The chart's spot change is a tick-to-tick
delta, not a change on the day, so it has no reset to get wrong.

---

## Ranked list

### Must fix before shipping

| # | Finding | Where | Tag |
|---|---|---|---|
| **M1** | After a rollback, v1.3.0 serves revamp's delta-encoded recovered ladders as full ladders, so recovered profiles are silently wrong. Triggered by a single revamp launch. **Fix:** write delta fills to a new table (e.g. `endpoint_profile_fill2`), so v1.3.0 sees no fill instead of a corrupt one, and keep reading the old table as full rows. Alternatively, declare rollback unsupported and back up the data directory on first launch. | `profile_fill.go:215-245`; `main:profile_fill.go:36,54` | VERIFIED |
| **M2** | No feed or write health on screen. `WriterHealth()` and `IngestStats()` are never called by the UI. The chart window has no stalled-feed signal. A clock skew over 120 s silently rejects every sample. **Fix:** a header chip in both windows, aged against now, that names the reason (stalled, clock skew, write errors). Grey Net gamma with its inputs. | `app_session.go:135-150`; `profile.js:727`; `chart-main.js:1870`; `main.js:1190`; `data_collection.go:812` | VERIFIED |
| **M3** | With less than 20 GB free, all recovery is skipped for the whole run, including intraday gap fill and the majors catch-up (data that is then lost for good). This is new behaviour for v1.3.0 users, and only a log line records it. **Fix:** gate only the EOD ladder download on the floor. Keep the scalar and majors recovery running. Surface the hold in the UI. | `app_session.go:73-82`; `settings.go:262` | VERIFIED |
| **M4** | An intraday fill followed by an EOD fill of the same day can interleave two delta chains in `endpoint_profile_fill`. Coverage checks only live rows (`backfill/session.go:124`), and `profileFillAt` walks back by timestamp, so a delta may be applied onto the other batch's keyframe. `applyProfileDelta` merges without checking, so the wrong ladder is served silently. **Must be tested (§A.5) and fixed if it fails.** | `profile_fill.go:82-97, 188, 225`; `backfill/manager.go:742-756` | INFERRED |

### Should fix (can ship with a release note; fix next)

1. The ingest gate allows ±60 s around the session, but the loader and the audit
   use strict bounds. The result is a false "Out-of-session" chip and audit
   failures on new days. Use one shared bound
   (`data_collection.go:790`, `loader.go:288`, `mgt-audit/main.go:624`).
2. The shutdown drain does not wait for the queue workers (`writer.go:1440-1446`).
3. The `endpoint_seen` upsert is not monotonic, and there is a false "Stale" note
   after a rollback and second upgrade (`writer.go:976,987`).
4. `cmd/*` tools lack `time/tzdata`, so the audit and majors-backfill run on UTC
   on machines without Go.
5. Major levels that v1.3.0 stored as 0 are masked but never refilled. Pick one
   rule: either 0 is a placeholder (refill it) or it is real (show it)
   (`major_levels.go:113` vs `level_fields.go:25`).
6. A `config.yaml` saved by revamp persists the 200 MB cap where the user had 0
   (unlimited). Put this in the release note.
7. CHANGELOG entry for the release (checklist step 5).

### Can wait

- Pre-2026 holiday folders are offered in the date list and then open the
  previous day (`app_market.go:153`, `paths.go:111`).
- 2034-01-02 is not detected as a closure (`market_hours.go:418`).
- `isEarlyClose` returns true on full-closure days.
- The market pill shows "Open" on weekends and holidays, and is not refreshed
  across DST or after midnight (pre-existing).
- "Last update" falls back to now (`main.js:1201`, pre-existing).
- If `migrate-legacy` is interrupted between the DROP and the rename, a rerun
  leaves an orphaned `.migrating` file (`migrate.go:88-93,126`).
- Reading a profile file creates tables on it (`loader.go:872`, pre-existing).
- The chart's incremental load misses late rows (`loader.go:193`).

---

## What could not be determined

- **The real v1.3.0 data directories of real users.** Their column sets, whether
  their `.profiles.db` files already hold `endpoint_profile_fill` rows, whether
  they have holiday folders from before 2026, and how many vendor timestamps fall
  in the ±60 s slack. Only the three repo fixtures were inspected.
- **What v1.3.0 actually renders** for a delta fill row (partial ladder, empty
  pane, or JS error). This needs a v1.3.0 build opening a day that revamp
  recovered. M1 is certain at the data layer; the exact symptom is not.
- **Whether M4 happens in practice.** It depends on how intraday-gap timestamps
  and EOD archive timestamps overlap on a real day.
- **Free disk space on user machines**, i.e. how many users M3 affects.
- **Anything at runtime**: the Wails app was not launched, no feed failure was
  injected, and no DST transition was simulated end to end. The calendar was run
  in isolation; nothing else was executed.
