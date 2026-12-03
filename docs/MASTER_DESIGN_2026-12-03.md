# MGT-GO Master Design and Review — `market-terminal.exe`

| | |
|---|---|
| Document | `docs/MASTER_DESIGN_2026-12-03.md` |
| Branch | `design/master-mgt-20261203` (not pushed) |
| Commit under review | `9851011` ("refactor: split the app package out of the repo root") |
| Reviewed tree | worktree of `lecrackzor/MGT-GO`; data read at `C:\Users\dethrad\Desktop\dev\mgt-data` (read-only) |
| Date | 2026-12-03 |
| Toolchain | `go1.27.4 windows/amd64`, `CGO_ENABLED=0`, no `gcc` on this machine |
| Evidence tags | **VERIFIED** = seen in code or output; **INFERRED** = follows from code/data but not directly executed; **UNMEASURED** = no evidence, with the check that would settle it |

This is a design review, not a change request. No product code was modified. One temporary measurement
test was written under `internal/database/`, run, and deleted; `git status` is clean apart from the
untracked `.commandcode/` session directory. Raw command output is in Appendix A.

---

## 1. One-page verdict

**What it is.** MGT-GO is not a terminal that consumes a vendor file format. It is a *collector and
replay front-end for the Gexbot HTTP API*, written in Go with a Wails/WebView2 UI. It polls snapshot
endpoints (Classic/State chain GEX, and State/Orderflow greeks), stores one SQLite file per ticker per
session (`<TICKER>.db`) plus a sibling `<TICKER>.profiles.db` for option ladders, recovers missed
sessions from the `/hist` and `/hist/eod` routes, and redraws them later without the API. "MGT" is only
the repository name (`lecrackzor/MGT-GO`, see `.reasonix/rules/market-terminal.md:5`); there is **no MGT
surface, calculation, or derived metric anywhere in the tree** (`grep -i mgt` finds only the repo name,
a size-format string in `cmd/trimprofiles/main.go:174`, and the editor rule files). There is no futures
contract-roll or basis model either (§2.5). `mgt-data` is this app's **output**, not an input: 58.30 GiB
in 272 session folders from 2025-10-31 to 2026-12-03.

**What actually works.** The core is in better shape than the changelog prose suggests, and the parts
that are right are right for the right reasons.

- Builds and tests clean: `go build ./...` exit 0, `go vet ./...` exit 0, `go test ./...` all eight
  packages `ok` (VERIFIED, Appendix A.1).
- Writes are idempotent and additive: live rows upsert on `timestamp`; recovery inserts with
  `ON CONFLICT DO NOTHING` (`internal/database/backfill_writer.go:174`); major-level fills never insert
  and never overwrite a known value (`internal/database/major_levels.go:26`, `:84-95`). A recovery pass cannot
  rewrite a live ladder chain — recovered ladders go to a separate table
  (`internal/database/profile_fill.go:15`).
- Timezone handling is correct in the places that decide paths and sessions: `time.LoadLocation`
  with `_ "time/tzdata"` (`main.go:13`), session bounds built in `America/New_York`
  (`internal/utils/market_hours.go:43`), DST-safe because they use `time.Date` in ET, and an explicit
  2026–2028 NYSE closure/early-close table (`internal/utils/market_hours.go:196`).
- Scalar ownership is explicit: a shared column (spot, zero_gamma, major levels) has a ranked owner
  list so State's zeros cannot overwrite Classic (`internal/api/scalar_rank.go:11`). This is the single
  most important correctness mechanism in the collector and it is applied on both the live and
  recovery paths (`internal/coordinator/data_collection.go:350`, `internal/backfill/manager.go:827`).
- Reads are fast: a full 15,774-row session loads in **39–41 ms**, +3.7 MB heap (VERIFIED, §3).

**The single binding constraint.** Storage growth from archive recovery, not read speed. Because every
enabled ticker is recovered from the archive as a **full ladder per endpoint per 5 s**, a 59-ticker
session is ~3.7–4.2 GB (VERIFIED: nine sessions from 2026-11-20 to 2026-12-02 hold 30.2 of the 59.7 GB
in the archive, §3.3). With `data_retention_days: 0` and `eod_max_ladder_mb: 0` in the live config
(0 means "unlimited" in `internal/config/settings.go:570-571`), the tool grows about **4 GB per trading
session, ~1 TB per year**. The second constraint is API budget: at 6 live tickers the app made
**3,528 requests/minute — 1.37 M in one 6.5-hour session, projected 211,680/hour** (VERIFIED from the
app's own log, §3.4). That is the number that decides whether this can be used live.

**Can the numbers be trusted?** Partly. The storage and merge mechanics are sound. But the read path
trusts the file too much, and the archive does not validate what it downloaded. Concretely: **three day
folders contain rows from a different session** (one holds two sessions six days apart), so a chart for
that date draws another day's bars (VERIFIED, §2.4); the main window substitutes a **last-known value
for a missing latest value** without saying so (`internal/database/loader.go:463`); and a recovery pass
**settles a ticker-day even when it recovered zero rows** (`internal/backfill/manager.go:782`), so a
silent parse failure is indistinguishable from a completed download. Those are the three places where a
plausible number can be wrong without an error. Fix those and the tool becomes trustworthy for replay;
until then it is trustworthy only for days you have visually checked.

**The three changes that most improve it.**

1. **Validate every read against the session it claims to be** and publish the result. A day file must
   be checked for rows outside 09:30–16:00 ET, non-monotonic/duplicate timestamps, and rows whose date
   differs from the folder; the chart header should show the check, not hide it. This one change turns
   the three cross-date folders and 78 out-of-session days from invisible corruption into a visible,
   bounded condition (MGT-001, MGT-003).
2. **Make recovery prove success before it settles the ledger.** Require a non-empty recovered set and a
   matching archive date; stream the archive instead of buffering 512 MB; write fills in one
   transaction (MGT-006…MGT-010). This removes the silent-empty-day class and roughly halves the
   recovery wall time (measured 2,730 → 3,767 rows/s, §3.2).
3. **Put a real ceiling on collection cost — disk and requests.** Non-zero default ladder cap, a
   retention/disk watermark, and a rate gate that binds even when the API sends no `X-RateLimit-*`
   headers (MGT-011…MGT-016). Without this, the tool's growth is not the market's growth, it is the
   app's.

Everything else in this document is detail behind those three.

---

## 2. Correctness

### 2.1 The data path, end to end

Every handoff below was read in the code; the "validated / assumed" column is the point of the section.

| Stage | Code | What is validated | What is assumed |
|---|---|---|---|
| HTTP fetch | `internal/api/client.go:134` `FetchEndpoint` | status codes, 3 retries with jittered backoff, `Retry-After` cap, JSON decodes | that `timestamp` is seconds or milliseconds (`unixSeconds`, `data_collection.go:460`); that `200` means a complete body |
| Decode | `internal/api/client.go:309` `decodeResponse` | scalars decode; arrays/objects kept as `json.RawMessage` | that a scalar is a JSON number, not a string |
| Merge endpoints | `internal/coordinator/data_collection.go:376` `aggregateResults` | per-field owner rank (`scalar_rank.go`); newest endpoint timestamp wins | that a newer endpoint timestamp means the payloads belong together |
| Choose write date | `internal/database/writer.go:194` `GetMarketDateForDate(timestampET)` | rolls at 08:30 ET, weekends/closures back to last trading day | that the API timestamp is the bar's session time |
| Chart row insert | `internal/database/writer.go:500` `writeChartRows` | column set built from the sample; `ON CONFLICT(timestamp) DO UPDATE` | that two samples with the same second are the same bar |
| Ladder write | `internal/database/writer.go:629` `flushProfiles` | delta-chained, keyframe every 40, trimmed to drawn fields | that the strike list is stable between samples (`sameStrikeSeq`) |
| Recovery scalars | `internal/database/backfill_writer.go:61` | `ON CONFLICT DO NOTHING` (live wins) | that `sessionBounds(date)` covers every sample the archive carries |
| Recovery ladders | `internal/database/profile_fill.go:96` | normalized + gzipped full ladder; `DO NOTHING` | same, and that the day is not already settled |
| Ledger | `internal/backfill/state.go:79` | atomic rename, pruned to 45 sessions | that one successful request settles the day |
| Read chart | `internal/database/loader.go:83` | explicit column list, NaN for NULL | **that the rows in the file belong to the requested date** |
| Read profile | `internal/database/loader.go:633` | delta replay, keyframe search, widening to 20k rows | that a full ladder exists in range |
| Serve | `main.go:273` `/api/chart-data/`, `main.go:249` `/api/profile/` | ticker in the known list | that a 200 with an empty array is "no data", not "load failed" |

The chain is coherent. The failures are at the boundaries: the write date, the archive date, and the
read validation.

### 2.2 Timezone and session boundaries

**Correct.** `MARKET_TIMEZONE` is loaded once and embedded via `time/tzdata`, so Windows machines
without an IANA database still resolve `America/New_York` (`main.go:13`,
`internal/utils/market_hours.go:15-25`). Session bounds are built with `time.Date` in that location
(`market_hours.go:43`), which is DST-correct. Early closes are 13:00 ET
(`market_hours.go:46-50`). The session rolls at 08:30 ET, one hour before the open
(`market_hours.go:159`), matching the documented expiry/OI refresh window (`internal/api/README.md:158`).

**The 08:30 rollover is effectively dead for writes.** Live polling is gated on `IsMarketOpen`
(09:30–16:00) with `allowAfterHours := false` hard-coded (`internal/app/app.go:184`,
`internal/scheduler/per_ticker_scheduler.go:131`), so no row is written between 08:30 and 09:30 by the
live path. The rollover only matters for which date "Today" resolves to. That is consistent, but it
means a row written at 08:00 belongs to *yesterday* by `GetMarketDateForDate` while the API may have
stamped it at 08:00 — see the stray-row evidence in §2.4.

**2025 is not in the calendar.** `nyseFullClosures` starts at `2026-01-01`
(`market_hours.go:196-230`). Any 2025 date is treated as a session. The archive proves it:
`Tickers 12.25.2025` exists (0 files — Christmas, a full NYSE closure) and `Tickers 11.27.2025` exists
with 26 orphaned `-shm/-wal` files (Thanksgiving). The 2026 fold-up days (§2.4) likewise exist. So the
README statement "weekends and holidays are treated as closed, so no session folder is created"
(README.md:135) is contradicted by the data on disk for every year before 2026.

**The folder/ledger layout is odd but harmless.** `DataRoot("Tickers")` resolves to the configured
directory; day folders are `<root> MM.DD.YYYY` and the ledger is `<root>\eod-state.json`
(`internal/backfill/manager.go:816`). With `data_directory: C:\...\mgt-data\Tickers`, the ledger lands
in `mgt-data\Tickers\eod-state.json` — inside a directory that shares the day-folder prefix but holds
no day data (`Tickers` itself). It is "next to the day folders" only in a loose sense; moving the data
folder does move it, which is the property the code cares about.

### 2.3 Read paths that must not write (and one that does)

`LoadChartData` and `LoadTickerData` open read-only (`internal/database/loader.go:107`, `:353`), but
`LoadProfile` calls `prepareProfileStore(path)`, which opens the file **for writing** and runs
`CREATE TABLE IF NOT EXISTS` (`internal/database/profile_store.go:132-150`). It is memoized in a
process-global `sync.Map`, so it happens once per file per process — but it is still a read request
mutating the archive. Measured on a recovered-only day (only `endpoint_profile_fill` present):
tables before = 1, after one `LoadProfile` = 2 (VERIFIED, Appendix A.3). On a 59-ticker evening this
means the chart window can restructure files it is only supposed to display, and it fails on a
read-only volume (the copy is opened `mode=ro` later, but the `CREATE` needs a writable handle).

Also on the read path: `migrateFile` opens the chart file with `sql.Open` (write-capable) and drops
two indexes on first access (`loader.go:580`). It is idempotent, but a "browse only" session is not
read-only.

### 2.4 Where a wrong number is produced without an error

Ranked by whether the user can see it is wrong.

**(1) A day folder can contain another session's bars.** The reader never checks that a row's
timestamp falls inside the folder's session; `LoadChartData` selects `timestamp, spot, …` with no date
predicate at all (`internal/database/loader.go:161-175`). Measured across 259 `ES_SPX.db` files: two
folders contain rows from more than one ET date —

- `Tickers 01.08.2026`: 5,334 rows at 2026-01-02 09:30 and 4,158 rows at 2026-01-08 09:30 (VERIFIED).
- `Tickers 01.23.2026`: 19,146 rows on 2026-01-23 and 4,318 rows on 2026-01-26 (VERIFIED).
- `Tickers 12.05.2025`: rows from 2025-12-04 and 2025-12-05 (VERIFIED).

Cause is not proven from this tree (the app's logs for those dates are not present), so this is
INFERRED as a date-attribution bug rather than corruption on disk. What is certain is the consequence:
opening `01-23` charts a 16:30 UTC tail from Monday into Friday's view, and every derived read (last
row, session profile) inherits it. The check that settles the cause: re-run a collection for a Monday
with `enable_debug: true` and confirm `WriteDataEntry` logs the same `entryDate` for both sessions.

**(2) The main window shows a stale value under a current timestamp.** If the newest row has a NULL
`spot` (or `zero_gamma` / major volume), `LoadTickerData` runs a second query for the **last non-null
value anywhere in the file** and returns it in the same slot as the current row
(`internal/database/loader.go:463-500`). The UI pairs that value with the newest row's timestamp. A
spot from 09:31 can therefore be displayed as the 15:59 price with no marker. This is the classic
"plausible when wrong" failure in a market tool, and it is 15 lines to fix: return the value with its
own timestamp, or return nothing.

**(3) Recovery settles a day it did not recover.** `recoverTickerEOD` calls `store.set(...)` after
`writeRecovered` with no check that anything was written and no requirement that the archive date
header was present (`internal/backfill/manager.go:782`). If every sample is filtered out (timestamps
outside `sessionBounds`, or a payload shape whose `timestamp` key is absent, which
`decodeHistorySample` silently skips at `internal/api/history.go:244`), the report is 0 scalars / 0
ladders and the ledger still records `Source: "eod", ArchiveDate: <date>`. The next pass skips the
day forever (`manager.go:692`). A silent parse failure is recorded as a completed download. There is a
test-visible path: `archiveDate == ""` (no `Content-Disposition`) also skips the date check entirely
because the mismatch block is guarded on `archiveDate != ""` (`manager.go:754`).

**(4) Zero is used as the "missing" sentinel for major levels.** `major_call_gamma` and
`major_put_gamma` are treated as empty when `NULL **or** 0` (`internal/database/major_levels.go:84,92`;
`loader.go:289`). A genuine 0 level (no long/short gamma) is therefore indistinguishable from a missing
one: it is re-requested on every sweep, rewritten with 0 at
`internal/app/app_majors_store.go:61` (`isLevelValue` excludes 0), and the day can never reach the
"complete" ledger state — it settles as "partial" (`manager.go:535`). The numbers drawn are fine; the
bookkeeping lies, and the feed is asked again for data it already answered. Measured coverage is
otherwise good: 12-02 and 11-24 have non-zero call and put gamma on 23,373/23,375 and
15,933/15,935 rows respectively (VERIFIED), so the Ninja fill does work.

**(5) A day with no recoverable keyframe fails the whole profile read.** `profileAtLive` scans back
for a non-delta row, widening 42 → 168 → … → 20,000 rows (`profile_store.go:266-290`). A chain longer
than that returns an error, and `LoadProfile` propagates it, so the window shows nothing rather than a
partial ladder. The 2026-11-03 log shows this exact failure twice: "profile gamma_zero is missing its
full ladder", "profile classic_zero is missing its full ladder" (VERIFIED, `_tools` log). The widening
loop was added after that date (the regression test at `profile_store_test.go:572` names it), so this
specific instance is likely historical; the unbounded-chain failure mode remains.

**(6) Out-of-session rows exist and are drawn.** 78 of 259 `ES_SPX.db` files contain rows outside
09:30–16:00 ET. In almost all of them it is exactly one row at 07:59:xx–08:00:xx ET — e.g.
`2026-11-24` has one row at 07:59:49 on 11-25; `2026-10-20` has one at 08:00:04 on 10-21. Two files
have ~4,000 (the cross-date files above). A single point 16 hours after the close stretches the chart's
time axis and compresses the session into a band. Current code disables after-hours polling, so these
are likely legacy rows from an earlier build (INFERRED); the reader does not reject them (VERIFIED).

### 2.5 Futures semantics: the docs claim a feature that does not exist

`internal/api/README.md:217` says the chart "has a manual multiplier/offset" and therefore does not use
`GET /futures/conversion`. There is **no multiplier, offset, basis, or conversion code in the
frontend or backend** — `grep -i 'multiplier|basis|additive|future_contract'` finds only that README
line. The two futures symbols (`ES_SPX`, `NQ_NDX`, `internal/config/tickers.go:10`) are stored and
plotted as returned. So either the API already returns ES-adjusted levels for `ES_SPX` (plausible, and
the data would be correct), or ES spot is being drawn against SPX-derived strikes with an unmodelled
basis of tens of index points (plausible, and every level is shifted). The code cannot tell you which.
This is the largest *semantic* unknown in the product, and it is exactly what the brief's "contract
rolls" concern points at. There is no roll logic, no front-contract identity, and no stored basis.

The check that settles it: on one session, compare `ES_SPX.db.spot` against `SPX.db.spot` at the same
`timestamp`. If they differ by the ES/SPX basis, the levels need conversion; if they are equal, the
API has done it. (Neither `SPX.db` nor a second instrument was copied for this review; both exist in
every multi-ticker day folder.)

### 2.6 Concurrency

The pool is deliberately conservative: one underlying connection per file
(`internal/database/connection.go:135`), `_txlock=immediate`, `busy_timeout=10000`, WAL, and separate
reader/writer pools (`connection.go:117-135`). The changelog's account of a lost-ladder bug caused by a
deferred read-then-write upgrade is credible and the fix is the right one. The writer serialises flushes
per ticker with `tickerFlushLock` (`writer.go:365`) and requeues on panic or partial date failure
(`writer.go:451`), which is more care than most collectors take.

**UNMEASURED:** `go test -race ./...` cannot run on this machine — `go: -race requires cgo;
enable cgo by setting CGO_ENABLED=1`, and `gcc` is not on PATH (VERIFIED). CI runs it on Ubuntu
(`.github/workflows/test.yml:27`), so the claim is only as good as CI. The check to settle it: run
`CGO_ENABLED=1 go test -race ./...` on a machine with gcc, or rely on the CI result for the exact
commit.

Two structural concurrency risks remain, by inspection (INFERRED):

- `startMajorLevelsSync` loops over every live ticker **sequentially** inside a 1-minute ticker, each
  call doing a whole-session HTTP fetch with a 30 s client timeout
  (`internal/app/app_majors_store.go:124`, `client.go:50`). With many live tickers this loop cannot
  finish inside a minute; the ticker drops ticks rather than queueing, so the cadence silently
  degrades.
- `stateStore.set` unlocks before `save()`, and `save()` re-locks and marshals the whole map
  (`internal/backfill/state.go:75-105`). Two concurrent setters can interleave their writes; the
  atomic rename prevents a torn file but not a lost update. EOD runs 2 workers, so this is reachable.

---

## 3. Performance (measured)

All numbers below are from this machine against a **copy** of the 2026-10-20 `ES_SPX` session
(`ES_SPX.db` 2.31 MB, `ES_SPX.profiles.db` 113 MB, 15,774 chart rows, 58,685 ladder rows, 14
endpoints). The measurement harness was a temporary `internal/database` test that called the real
`DataLoader`/`DataWriter`; it was deleted after the run. The archive itself was not modified.

### 3.1 Read cost

| Operation | Rows / payload | Wall | Allocs/op | Notes |
|---|---|---|---|---|
| `LoadChartData(maxRows=30000)` | 15,774 rows | **39–41 ms** | 173,742 | +3.6–3.7 MB heap; single query |
| `LoadTickerData` (latest row) | 1 row | **0.24 ms** | — | main-window poll path |
| `LoadProfile`, 1 endpoint | ~5 KB served | **18–21 ms** | — | |
| `LoadProfile`, 14 endpoints | 68,897 B served | **247–337 ms** | **2,533,024** | this is the weak spot |

The profile read is ~18 ms and ~180k allocations **per endpoint**, almost all of it rebuilding
lookback priors: for a trimmed (format v2) ladder, `profileWithPriors` issues one `profileAt` query per
lookback — 5 for Classic, 3 for Greek — and each of those scans and gunzips up to 42 delta rows
(`internal/database/loader.go:824-860`, `profile_store.go:266`). So one 14-endpoint snapshot is
roughly 1 + (3…5 × 42) gunzips × 14 endpoints. The chart polls this every 1.5 s
(`frontend/js/chart/chart-main.js:2102`), so a single chart with the docked profile spends **~17 % of
one core and ~1.7 M allocations per second** sustaining a 69 KB payload. At two or three charts this
is visible GC pressure. INFERRED from code + the measured linear scaling (1 ep ≈ 19 ms, 14 ep ≈ 252 ms).

**Verdict on read speed:** fast enough for live for charts and the main table; the profile viewer is the
one place that is not comfortably fast, and it is fixable without changing storage (cache the
reconstructed ladder keyed by `(file, endpoint, timestamp)`, or store priors instead of rebuilding).

### 3.2 Recovery write cost

`WriteFillLadders` (5,600 full ladders, 4.33 MB gzipped) measured at **1.89–2.05 s → 2,730–2,958
rows/s**. The same inserts in a single transaction measured **1.49 s → 3,767 rows/s**, a **1.38×**
improvement (VERIFIED). The remaining cost is `normalizeProfile` + gzip, not fsync, so the win is real
but not dramatic — I am not going to claim 10×.

Extrapolated to one recovered ticker-day (14 endpoints × ~4,700 samples ≈ 66k rows, as the 217 MB
`SPY.profiles.db` from 2026-11-24 actually holds: 64,764 fill rows), that is **~22 s of CPU per
ticker-day** just to write. For 59 tickers the write phase alone is **~22 minutes per session**,
serialised behind the download (INFERRED from the measured rate; the pass uses 2 download workers but
each ticker's writes are sequential).

### 3.3 Storage cost and growth

- Archive total: **58.30 GiB**, 9,997 files, 272 day folders, 2025-10-31 → 2026-12-03 (VERIFIED).
- Per-session size: min 0 MB, median **9.1 MB**, max **4,223.6 MB** (2026-11-24) (VERIFIED).
- Concentration: the **9 sessions from 2026-11-20 onward hold 30,194 MB = 50.6 %** of the archive
  (VERIFIED). Before 2026-11-17 a session was typically 8–460 MB.
- The growth is entirely `.profiles.db`: on 2026-11-24 the 60 `.db` chart files total ~150 MB while
  the profile files total ~4.0 GB. `ES_SPX.profiles.db` alone is 259 MB for 59,508 rows (910 B/row);
  `SPY.profiles.db` is 217 MB for 64,764 rows (3.3 KB/row) and contains **only**
  `endpoint_profile_fill` — a recovered-only day (VERIFIED).

Why: live ladders are stored as trimmed **deltas** (`profile_store.go:161`), while recovered ladders
are stored as **full ladders** every 5 s (`profile_fill.go:128`). The same data that costs 40–100 MB as
a live chain costs 217–259 MB as a recovered fill table — a 3–5× penalty, and there is no compaction
after recovery (the only compactor is the offline `cmd/trimprofiles`, which the owner must run by
hand).

With `data_retention_days: 0` (verified in the live config at
`C:\Users\dethrad\AppData\Roaming\market-terminal\config.yaml`) and `eod_max_ladder_mb: 0` (**unlimited**,
because 0 means no cap at `profile_fill.go:132`), a 59-ticker evening is ~4 GB and nothing ever removes
it. That is the binding constraint in §1.

### 3.4 Request cost

From the app's own log `_tools/go-worktree-logs/2026-11-02_08-29-00.log` (VERIFIED):

```
2026/11/02 08:29:00 [SCHEDULER-START] Enabled tickers list: [VIX NQ_NDX IWM SPY ES_SPX QQQ]
2026/11/02 08:32:00 [API-USAGE] 6426 requests this session (0.1h) | 3528 in last minute | projected 211680/hour
2026/11/04 12:58:01 [API-USAGE] 3693738 requests this session (52.5h) | 3608 in last minute | projected 216480/hour
```

3,528 requests/minute is **58.8 req/s** for **six** tickers. The same log's 2026-10-30 companion shows
1,373,274 requests in a 6.5-hour session. There are **no 429 responses** in either log (the "429" grep
hits are digits inside request counts). That means the app was allowed to do this — and it did.

The mechanism is in `CalculateInterval`: an open chart pins its ticker to 1.0 s
(`internal/scheduler/scheduler.go:61`), the poll then fans out to every planned endpoint
(14–15 with Classic+State), and the only brake is `GetMinimumInterval`, which returns 0 until a
`X-RateLimit-Limit` header has been seen (`internal/scheduler/rate_limiter.go:155-200`,
`scheduler.go:95`). If the API omits those headers, an open chart polls **all endpoints once per
second, forever**. INFERRED alternative: the limit *was* learned and the observed 58.8/s is exactly
the advertised budget — which is worse, because it means six tickers consume the entire `api_default`
pool and nothing is left for recovery. Either reading is a defect; the check that distinguishes them is
one line: log `BucketSnapshot(endpoint)` once a minute in `usageLogger`.

The current configuration is different and calmer — 2 live tickers (`ES_SPX`, `NQ_NDX`) and 57
`archive_only` tickers out of 59 collection-enabled (VERIFIED from `config.yaml`). So today the live
rate is low and the pressure has moved to the nightly archive pass and to disk.

### 3.5 Large-history behaviour

The reader never loads more than one ticker-day: `LoadChartData` is per file, capped at 30,000 rows
(`internal/app/app_data.go:85`), which is just above a 1 s session (23,400) and below a 4 GB
recovered day's chart rows (23,375 on 12-02). Two cliffs on a large history:

- **`ReadEODArchive` buffers the entire ZIP in RAM**, up to `maxArchiveBytes = 512 MB`
  (`internal/api/history.go:114`), and `RunEOD` runs **2 workers** (`manager.go:637`). Worst case is
  ~1 GB peak RSS plus the decompressed entry; a legitimately larger archive is rejected outright
  ("archive is larger than 512 MB") and the ticker is never recovered.
- **`FetchIntradayHistory` accumulates every sample of an 8-hour range into one slice**
  (`history.go:35-78`) before returning. A full day for one category is ~23,400 decoded maps; this is
  a per-request spike, not a leak, but it is unbounded by anything except the 8 h cap.

Neither is observable in the archive today (all recovered sessions completed), so both are INFERRED.
The check: measure peak RSS of `market-terminal.exe --archive-run` on a 59-ticker evening.

---

## 4. Defects and gaps, ranked by whether they corrupt a number the user reads

Sizes: **S** ≤ half a day, **M** 1–2 days, **L** > 2 days. "Prove it" is the acceptance test.

### D-01 — Day folders can contain another session's bars (corrupts what is drawn) — **M**
- What: no session predicate on read; three folders hold two ET dates each (01-08, 01-23, 12-05-2025).
- Where: `internal/database/loader.go:161-175`; root cause in date attribution
  `internal/database/writer.go:194`.
- Fixed means: `LoadChartData`/`LoadTickerData` exclude (and count) rows outside the requested
  session; the chart header shows an "out-of-session: N" chip; the writer rejects a sample whose ET
  date differs from the target file and logs both.
- Prove it: a unit test with a synthetic DB containing 09:30 and 16:30+1h rows must return only the
  former; re-running against `Tickers 01.23.2026` must return 19,146 rows, not 23,464.
- Note: the count of affected folders and the 07:59 stray rows (§2.4) are measured; the *cause* is not.

### D-02 — Main window substitutes a stale value for a missing one (corrupts a displayed number) — **S**
- Where: `internal/database/loader.go:463-500` ("last known non-null value").
- Fixed means: return the field's own timestamp alongside the value, or return NULL and let the UI show
  "—"; never pair a value from another row with the latest row's timestamp.
- Prove it: seed the latest row with `spot=NULL` and an earlier row with `spot=5000`; `GetTickerData`
  must report either `spot=null` or `spot=5000 @ earlier_ts`, never `spot=5000 @ latest_ts`.

### D-03 — Recovery settles a day it did not recover (silent data loss) — **S**
- Where: `internal/backfill/manager.go:782` (unconditional `store.set`), guard at `:757` skips the
  date check when the header is missing; skip-on-no-timestamp at `internal/api/history.go:244`.
- Fixed means: settle only when `report.Scalars+report.Ladders > 0` **and** `archiveDate == dateStr`;
  otherwise leave the day open with a reason and retry. Also treat a missing `Content-Disposition` as
  an error, not an unknown.
- Prove it: feed `TestRunEOD*` an archive whose samples all have unparsable timestamps; assert the
  ledger has no record and the next pass retries.

### D-04 — 2025 session calendar absent (creates phantom sessions) — **S**
- Where: `internal/utils/market_hours.go:196` (map starts 2026-01-01).
- Evidence: `Tickers 12.25.2025` (Christmas) and `Tickers 11.27.2025` (Thanksgiving) exist; the latter
  has 416 KB of orphaned WAL/SHM files (VERIFIED).
- Fixed means: a generated, tested calendar covering at least 2020–2030, with a unit test for every
  closure and early close used by the app.
- Prove it: `SessionSkipsOpen(2025-12-25)` is true; `MarketDataDir` for that date resolves to 12-24.

### D-05 — Futures basis / contract roll is unmodelled, and the docs say otherwise — **L**
- Where: `internal/config/tickers.go:10`; no conversion code; contradicting claim at
  `internal/api/README.md:217`.
- Fixed means: decide and document whether `ES_SPX`/`NQ_NDX` payloads are already basis-adjusted. If
  not, add a per-instrument multiplier/offset (the unused `/futures/conversion` route provides
  `future_contract`, `multiplier`, `additive`) and store the front contract + basis with each session.
- Prove it: a recorded test that a known ES print maps to the same level a human gets from the vendor
  tool, to within one tick.

### D-06 — `0` used as the "missing" sentinel for major levels (bookkeeping lies; repeat requests) — **M**
- Where: `internal/database/major_levels.go:84,92`; `loader.go:289`; `app_majors_store.go:61`
  (`isLevelValue` treats 0 as absent); settlement at `manager.go:535`.
- Fixed means: `NULL` means unknown, `0` means zero; only `NULL` is refilled; a genuine 0 settles.
- Prove it: a DB row with `major_call_gamma=0` must not appear in `LoadBarsMissingMajorLevels`, and a
  fill must not rewrite it.

### D-07 — A ladder chain with no keyframe in 20k rows fails the whole profile read — **M**
- Where: `internal/database/profile_store.go:266-290`; error propagates to HTTP 500
  (`main.go:259`). Observed in the 2026-11-03 log twice (VERIFIED, historical).
- Fixed means: return the newest resolvable prefix with a `truncated` flag instead of erroring; the UI
  shows the ladder with a gap marker.
- Prove it: a synthetic chain of 25,000 deltas with no keyframe must return a snapshot, not an error.

### D-08 — Reading a recovered-only day writes to it — **S**
- Where: `internal/database/profile_store.go:132-150`, called from `LoadProfile` via `loadProfileFile`.
- Measured: tables 1 → 2 after one read (Appendix A.3). Fails on a read-only volume.
- Fixed means: ensure tables only on the writer; the reader tolerates a missing table (it already
  handles "no such table" in `profileAtLiveWindow`).

### D-09 — Unbounded storage growth from full-ladder recovery — **L**
- Where: `internal/database/profile_fill.go:96-150`; settings defaults `internal/config/settings.go:570`.
- Measured: 217–259 MB per recovered ticker-day vs 40–100 MB live; ~4 GB per 59-ticker session.
- Fixed means: store recovered ladders as deltas/keyframes exactly like live (reuse `encodeProfile`),
  or run `TrimProfileFile` automatically after a recovery pass; enforce a non-zero default cap and a
  disk watermark.
- Prove it: re-encode one existing recovered file with `trimprofiles` and record the ratio; target
  ≤ 1.2× the live bytes/row.

### D-10 — Collection rate is unbounded when the API advertises no limit — **M**
- Where: `internal/scheduler/scheduler.go:61,95`; `rate_limiter.go:155-200`.
- Measured: 3,528 req/min, 211,680/hour at 6 live tickers (VERIFIED from log).
- Fixed means: a hard default ceiling (requests/minute per account) applied when no header is seen;
  an open chart may raise *its* cadence, not the whole fan-out; log the effective limit and interval.
- Prove it: with no headers, `CalculateInterval` must never return below `60/assumedLimit × endpoints`
  for the ticker count; a load test must show ≤ assumedLimit/min.

### D-11 — The headless archive run re-downloads an unpublished archive every 5 minutes — **M**
- Where: `internal/archiverun/run.go:70-95` retries until 19:00; `ReadEODArchive` downloads the body
  before the date is known (`internal/api/history.go:105-120`). Live config has
  `archive_task_time: "15:15"`, two hours before the report exists.
- Fixed means: read `Content-Disposition` from the response headers and abort before `io.ReadAll` when
  the archive is for an older session; schedule the task at/after 17:00 ET.
- Prove it: with a stub server that sets a past date, the run must make one request per ticker, not 20+.

### D-12 — `GetVersion()` disagrees with the release tag — **S**
- Where: `internal/app/app.go:499` returns `"1.2.2"`; latest tag is `v1.3.0` (VERIFIED).
- Fixed means: inject the version at build time (`-ldflags -X`) or read it from `winres.json`; one
  source of truth.
- Prove it: `market-terminal.exe --version` (or the About/UI) equals `git describe --tags`.

### D-13 — `gofmt` fails on a Windows clone (repo hygiene, not code) — **S**
- Evidence: `gofmt -l .` lists essentially every `.go` file; `gofmt -d` shows a whole-file line-ending
  rewrite; `git config core.autocrlf = true`, no `.gitattributes` (VERIFIED). CI on Ubuntu/go 1.25
  passes. So the CHANGELOG's "gofmt is now clean" is true in CI and false in a local clone.
- Fixed means: add `.gitattributes` (`*.go text eol=lf`) and renormalize; then `gofmt -l .` is a
  meaningful local check.
- Prove it: a fresh `git clone` on Windows gives an empty `gofmt -l .`.

### Minor / documentation-only
- README.md:135 "no session folder is created" on holidays — contradicted for ≤2025 (D-04) and by the
  orphan `-shm/-wal` folders for 2026 closures (a read created them; `DBPath` calls `os.MkdirAll`
  unconditionally at `internal/database/paths.go:129`).
- `internal/api/README.md:217` futures-conversion claim (D-05).
- README "a small ledger next to the day folders" — it is in `<root>\eod-state.json`, inside a
  prefix-named directory that holds no data (§2.2).
- `main.go:132` logs every `/api/market-date` request; the frontend polls this on a timer, so a
  debug-level toggle should gate it.

---

## 5. What to stop doing

1. **Stop settling a day you did not verify.** The ledger is the only record of "this session is
   done". Recording success for a zero-row download is worse than recording nothing (D-03).
2. **Stop re-encoding recovered ladders as full ladders.** Storing the same information in the
   cheapest shape is the whole reason the live path uses deltas. Two storage formats for one concept
   is the source of both the 3–5× bloat and the `trimprofiles` tool existing at all (D-09).
3. **Stop polling every endpoint once a second because a chart is open.** A chart should raise the
   cadence of the fields it draws, not of the whole snapshot fan-out (D-10).
4. **Stop treating `0` as null.** It made a valid level impossible to record and a day impossible to
   settle (D-06).
5. **Stop writing during reads.** `LoadProfile` creating tables and `migrateFile` dropping indexes on
   open means the archive cannot be safely mounted read-only (D-08).
6. **Stop buffering whole archives in RAM.** The route streams; read it as a stream (D-09/§3.5).
7. **Stop letting the docs describe features the code does not have.** The multiplier/offset claim and
   the holiday claim are the two that can mislead a user about whether a number is adjusted (D-05,
   §2.2).
8. **Stop keeping every byte forever by default.** Retention 0 + cap 0 is a policy, and it is the
   wrong one for a file-per-session design (D-09).

---

## 6. Forward guidance — the order that gets to a tool the owner can rely on

The goal is not more features. It is: *when I look at a number during a session, it is the number that
was in the feed, for the session I think I am looking at.* That ordering is:

**Phase 1 — Truth on read (no collection changes).** D-01, D-02, D-13. These are small, testable, and
they immediately stop the tool from displaying a number it cannot justify. Ship with a visible
"session validation" badge so the user can see the check ran.

**Phase 2 — Truth in recovery.** D-03, D-08, D-11, then D-07. Recovery is where the archive is built
without anyone watching; make it prove each session before recording it. Add the audit command
(MGT-003) here so every existing folder gets the same verdict retroactively.

**Phase 3 — Cost ceiling.** D-09, D-10, D-06. Fix storage shape and defaults first (they are the
binding constraint), then make the request budget explicit and visible. Only after this is it safe to
turn on more live tickers.

**Phase 4 — Semantics.** D-05. Decide what `ES_SPX` means and make the number mean it. This is last
because it requires the owner's domain decision, not because it is least important.

**Phase 5 — Comfort.** D-04, D-12, the minor items. Do them while Phase 4 is being decided.

Do not reorder Phase 1 behind anything. Every other improvement is measured against a read path that
currently trusts the file.

---

## 7. Decisions

**Defaults I would take without asking (all reversible):**

| Decision | Default | Why reversible |
|---|---|---|
| Add `.gitattributes` for LF | yes | no runtime effect |
| Session predicate on read + badge | yes | additive; can be turned off |
| Remove last-known fallback | yes | UI shows "—" instead of a stale number |
| Settle only on non-zero + date match | yes | stricter ledger; days retry |
| Read-only profile path (no table creation) | yes | reader already tolerates a missing table |
| Stream the archive; abort on old date | yes | same route, less memory |
| One transaction for fill writes | yes | pure throughput win (1.38× measured) |
| Non-zero default ladder cap (e.g. 200 MB) and retention warning | yes | config values, not data |
| Version from build metadata | yes | display only |
| 2025→2030 generated holiday table | yes | pure function, tested |

**Escalate — irreversible, costs money, or changes what the tool is for:**

1. **Reclaiming the 58 GB archive.** Compacting recovered-only days in place or deleting them is
   destructive and not undoable from the app. The owner must choose: keep everything (and accept
   ~1 TB/year), compact in place (needs a verified backup and a window with the app closed), or prune
   old sessions. This review performed no writes to `mgt-data`.
2. **The API plan and the request budget.** The account was driven at 211,680 requests/hour. Whether
   that is within the paid plan, and whether to raise the plan or cap collection, is a money and
   account-standing decision. The owner must confirm the current quota and whether recovery may use the
   history pool nightly.
3. **What `ES_SPX`/`NQ_NDX` are.** If they must be basis-adjusted, that changes what every level means
   and requires a data migration for stored sessions. That is a product decision, not a bug fix.
4. **Whether MGT-GO is an archive or a live screen.** The current config (57 archive-only tickers,
   nightly 4 GB) says "archive". If the intent is a live trading screen, the collection design should
   be cut down instead of capped. These lead to different roadmaps.

---

## 8. Task list for a cheap executor

Each task is self-contained, names its files, states acceptance, and has a size. Groups are
independently shippable. Do not start a group before the previous group's tasks are merged, except
where noted.

### Group A — Truth on read (ship first)

**MGT-001 — Reject out-of-session rows on read.** *Size S.*
Files: `internal/database/loader.go` (`LoadChartData`, `LoadTickerData`).
Change: compute `sessionBounds(date)` via `utils.MarketOpenCloseTimes`; add
`AND timestamp >= ? AND timestamp <= ?` to both queries; count excluded rows and return them in a new
`result["out_of_session"]` integer. Do not change the write path.
Acceptance: a new test in `internal/database` creates a DB with one in-session and one 16 h-later row;
`LoadChartData` returns one row and `out_of_session=1`. Manual: `Tickers 01.23.2026` returns 19,146
rows.

**MGT-002 — Stop the last-known-value substitution.** *Size S.*
Files: `internal/database/loader.go:463-500`, `internal/app/app_data.go`, `frontend/main.js`.
Change: delete the fallback query; return `null` for a NULL latest value and include
`<field>_asof` timestamps in `GetTickerData` so the UI can show the real age if it chooses. UI: render
"—" when null.
Acceptance: regression test seeds `spot=NULL` on the newest row and asserts the response contains no
`5000`; UI shows "—".

**MGT-003 — `dbcheck`: a read-only archive audit.** *Size M.*
Files: new `cmd/dbcheck/main.go` (mirror `cmd/quote-probe` structure); reuse `database.DBPath`,
`utils.ParseDateInET`.
Change: walk `Tickers MM.DD.YYYY`, and for each `<T>.db`/`<T>.profiles.db` report JSON:
`rows, first_ts, last_ts, out_of_session, duplicate_ts, non_monotonic, cross_date, endpoints,
ladder_keyframe_missing`. Exit non-zero if any `cross_date` or `out_of_session>0`.
Acceptance: run against `mgt-data`; it must independently find exactly the three cross-date folders and
78 out-of-session files reported in §2.4 (this is the proof the review's claims are reproducible).
Note: read-only; must not open any file writable.

**MGT-004 — Version from build metadata.** *Size S.*
Files: `internal/app/app.go:499`, `Taskfile.yml`, `.github/workflows/test.yml`.
Change: `var version = "dev"` set with `-ldflags "-X main.version=…"`; `GetVersion` returns it; Taskfile
passes `git describe --tags --dirty`.
Acceptance: local build reports `v1.3.0`; CI build reports the tag.

**MGT-005 — Surface the validation result.** *Size M.*
Files: `main.go` (`/api/chart-data`), `frontend/js/chart/chart-main.js`, `frontend/chart.css`.
Change: if `out_of_session>0` or `cross_date` is true, render a small amber chip in the chart header
with the count and a tooltip. No new data source.
Acceptance: opening `2026-01-23` shows the chip; opening a clean day does not.

### Group B — Truth in recovery

**MGT-006 — Settle only a recovery that recovered.** *Size S.*
Files: `internal/backfill/manager.go` (`recoverTickerEOD`, around :782).
Change: after `writeRecovered`, require `report.Scalars+report.Ladders > 0` before `store.set`; else
return an error carrying the reason and do not settle. Keep the existing transient-error behaviour.
Acceptance: new test in `internal/backfill/manager_test.go` with a stub archive of unparsable samples;
assert `state.record` is absent and a second pass runs.

**MGT-007 — Require the archive date header.** *Size S.*
Files: `internal/backfill/manager.go:754`, `internal/api/history.go` (`archiveDateFromDisposition`).
Change: if `archiveDate == ""`, return an error ("archive date unknown"), do not settle.
Acceptance: stub response without `Content-Disposition`; no ledger record.

**MGT-008 — Abort before downloading an old archive.** *Size M.*
Files: `internal/api/history.go` (`ReadEODArchive`).
Change: read `Content-Disposition` from `resp.Header` immediately after `Do`; if the archive date is
older than the requested session, return a typed `ArchiveNotPublishedError` **without** reading the
body. `RunEOD` maps it to "retry later".
Acceptance: stub server counts bytes written; a request for a future session transfers < 1 KB.

**MGT-009 — Stream the archive ZIP.** *Size M.*
Files: `internal/api/history.go:105-160`.
Change: copy the body to a temp file (bounded), then `zip.NewReader` on the file; delete on return.
Cap peak RSS at 64 MB regardless of archive size.
Acceptance: a 300 MB synthetic archive recovers with peak RSS < 64 MB (measure with
`runtime.MemStats`).

**MGT-010 — One transaction for fill writes.** *Size S.*
Files: `internal/database/profile_fill.go:96-150`.
Change: wrap the prepared inserts in a single transaction (mirror `insertBackfillChunk`). Keep
`ON CONFLICT DO NOTHING`.
Acceptance: the existing recovery test still passes; a benchmark shows ≥ 1.3× the current rows/s
(measured baseline 2,730–2,958 rows/s).

### Group C — Cost ceiling

**MGT-011 — Non-zero default ladder cap; 0 must not mean unlimited.** *Size S.*
Files: `internal/config/settings.go:570`, `internal/config/migration.go:66`,
`internal/database/profile_fill.go:132`.
Change: treat `<=0` as the default 200 MB; log when the cap is hit and surface it in
`BackfillStatus`.
Acceptance: config with `eod_max_ladder_mb: 0` binds at 200 MB; a test asserts the report is not
silently truncated.

**MGT-012 — Store recovered ladders in the live shape.** *Size L.*
Files: `internal/database/profile_fill.go`, `internal/database/profile_store.go` (`encodeProfile`).
Change: for each endpoint, keep a chain head across the fill batch and store keyframes + deltas exactly
as `flushProfiles` does; the read side already knows how to resolve a chain for `endpoint_profile`
— either extend `profileFillAt` to resolve deltas, or write recovered chains into `endpoint_profile`
under a distinct namespace. Do not mix a recovered delta into a live chain.
Acceptance: re-running recovery on `2026-10-20` produces a file ≤ 1.2× the live `ES_SPX.profiles.db`
bytes/row (measured baseline 910 B/row live vs 3.3 KB/row recovered).

**MGT-013 — Retention or a disk watermark, on by default.** *Size M.*
Files: `internal/database/retention.go`, `internal/app/app.go` (startup), `frontend/settings.html`.
Change: keep `DataRetentionDays` but add `MinFreeGB`; at startup, if free space < `MinFreeGB`, stop
starting the archive pass and show a blocking banner; never prune silently.
Acceptance: a test with a fake parent dir asserts no deletion when the watermark is not crossed and a
clear log line when it is.

**MGT-014 — Show disk usage.** *Size S.*
Files: `internal/app/app_market.go` or a new `app_data.go` method, `frontend/settings.html`.
Change: per-day folder size and total; no new collection.
Acceptance: Settings shows the total GB matching `du -sh mgt-data`.

### Group D — Request budget

**MGT-015 — A hard default request ceiling.** *Size M.*
Files: `internal/scheduler/scheduler.go`, `internal/scheduler/rate_limiter.go`,
`internal/config/settings.go`.
Change: add `assumed_limit_per_min` (default, say, 600); `GetMinimumInterval` uses it when no header
has been seen. An open chart raises only the cadence of the ticker whose chart is open, but the
per-ticker fan-out is counted against the ceiling.
Acceptance: with no headers, a load test of 6 tickers × 15 endpoints never exceeds the assumed limit per
minute; the log prints the effective interval once a minute.

**MGT-016 — Log what the limiter believes.** *Size S.*
Files: `internal/api/client.go` (`usageLogger`).
Change: append `limit=… remaining=… interval=…` from `BucketSnapshot` and
`GetMinimumInterval` to the existing `[API-USAGE]` line.
Acceptance: a session log shows a non-zero limit or explicitly `limit=unknown`.

**MGT-017 — Budget dry-run.** *Size S.*
Files: new `cmd/budget/main.go`.
Change: given a config, print requests/day and requests/session for the planned endpoints and tickers;
no network.
Acceptance: for the current config it prints the archive-pass count (59 tickers) and the live count
(2 tickers).

**MGT-018 — Reduce endpoints per tick.** *Size L.*
Files: `internal/coordinator/data_collection.go`, `internal/api/query_system.go`.
Change: fetch the chart-critical endpoints every tick, and the ladders on their own (slower) cadence
— the storage already samples ladders every 5 s, so polling them every 1 s only spends quota.
Acceptance: same stored ladder density, measurably fewer requests/minute.

### Group E — Futures semantics

**MGT-019 — Decide and document `ES_SPX`/`NQ_NDX`.** *Size S (decision) + M (impl).*
Files: `internal/api/README.md`, `internal/config/tickers.go`, `frontend/js/chart/chart-main.js`.
Change: write the answer in the API README with evidence (spot vs SPX spot on the same second). If
conversion is needed, implement `multiplier`/`additive` from `/futures/conversion`, cached per session.
Acceptance: a recorded fingerprint test maps one ES level to the expected SPX-equivalent; the README no
longer claims a nonexistent feature.

**MGT-020 — Store the front contract and basis.** *Size L.*
Files: `internal/database/schema.go`, `internal/coordinator/data_collection.go`.
Change: add `front_contract` (TEXT) — requires a schema-type decision — and `basis` (REAL) per row, or
a per-session sidecar; document the roll rule.
Acceptance: a roll date is visible in the audit output; a chart spanning a roll flags it.

**MGT-021 — Correct the API README.** *Size S.*
Files: `internal/api/README.md:217`.
Change: remove or correct the "manual multiplier/offset" claim today, regardless of MGT-019.

### Group F — Housekeeping

**MGT-022 — `.gitattributes` for Go line endings.** *Size S.*
Files: new `.gitattributes` (`*.go text eol=lf`, `*.md text eol=lf`).
Change: add, `git add --renormalize .`, verify.
Acceptance: fresh Windows clone → `gofmt -l .` is empty.

**MGT-023 — Full NYSE calendar.** *Size S.*
Files: `internal/utils/market_hours.go`, `market_hours_test.go`.
Change: generate closures/early closes for 2020–2030; add a table-driven test.
Acceptance: `SessionSkipsOpen(2025-12-25)` true; `MarketDataDir(2025-12-25)` = `… 12.24.2025`.

**MGT-024 — No directory creation on read.** *Size S.*
Files: `internal/database/paths.go:129`, callers.
Change: split `DBPath` (pure) from `EnsureDBDir` (write path); readers must not `MkdirAll`.
Acceptance: `LoadChartData` on a nonexistent date creates no folder (test with `t.TempDir`).

**MGT-025 — NULL, not 0, for unknown major levels.** *Size M.*
Files: `internal/database/major_levels.go`, `loader.go:289`, `app_majors_store.go:61`.
Change: only `NULL` is refilled; a stored 0 is a real level and settles the day.
Acceptance: D-06's test; a day of all-zero levels reaches `complete`.

---

## Appendix A — Commands and raw output

### A.1 Build, vet, tests, formatting

```
$ go build ./...            → exit 0
$ go vet ./...              → exit 0
$ go test ./...             → exit 0
?    market-terminal                              [no test files]
?    market-terminal/cmd/majors-backfill          [no test files]
?    market-terminal/cmd/migrate-legacy           [no test files]
?    market-terminal/cmd/quote-probe              [no test files]
ok   market-terminal/internal/api
ok   market-terminal/internal/app
?    market-terminal/internal/archiverun          [no test files]
ok   market-terminal/internal/backfill
?    market-terminal/internal/charts              [no test files]
ok   market-terminal/internal/config
ok   market-terminal/internal/coordinator
ok   market-terminal/internal/database
?    market-terminal/internal/platform            [no test files]
ok   market-terminal/internal/scheduler
ok   market-terminal/internal/utils

$ gofmt -l .                → ~80 files listed (all line-ending rewrites)
$ gofmt -d internal/api/endpoints.go → whole-file diff (CRLF → LF)
$ git config --get core.autocrlf → true; no .gitattributes
$ go test -race ./internal/utils → go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
```

No `Taskfile` target produces a test or benchmark; `task windows:build` and `task dev` were not run
(they require `go-winres` and a GUI). The README's table of paths and the Taskfile agree.

### A.2 Read/write measurements (copy of 2026-10-20 `ES_SPX`)

```
MEASURE chart: rows=15774 first=39.4467ms allocs/op=173742 heap_delta=3710KB
MEASURE endpoints=14
MEASURE profile: endpoints_loaded=14 wall=246.6467ms allocs/op=2533017 bytes=68897
MEASURE profile_1_ep: wall=18.9444ms bytes=5348
MEASURE profile_1_ep: wall=17.7146ms bytes=4946
MEASURE profile_14_ep: wall=255.5805ms bytes=68897
MEASURE latest_row wall=235.8µs
MEASURE fill_write: rows=5600/5600 bytes=4333537 wall=1.8934466s rate=2958 rows/s
MEASURE fill_write_tx: rows=5600 wall=1.4865335s rate=3767 rows/s
MEASURE read_mutates: tables_before=1 tables_after=2
```

### A.3 Archive census (read-only)

```
total: 58.30 GiB, 9,997 files, 272 day folders (2025-10-31 .. 2026-12-03)
per day: min 0.0 MB, median 9.1 MB, max 4,223.6 MB (2026-11-24)
2026-11-20 .. 2026-12-02: 30,194 MB = 50.6% of total
folder/data mismatches: 01.08.2026 (01-02 + 01-08), 01.23.2026 (01-23 + 01-26), 12.05.2025 (12-04 + 12-05)
out-of-session files: 78 of 259 (mostly one 07:59:xx row; two ~4,000)
2026-11-24 ES_SPX: 15,935 chart rows; 59,508 ladder rows over 14 endpoints; 259 MB
2026-11-24 SPY.profiles.db: 217 MB, only endpoint_profile_fill, 64,764 rows
2026-12-02: 23,375 ES_SPX rows; major_call_gamma/put_gamma non-zero on 23,373
holiday folders: 12.25.2025 (0 files), 11.27.2025 (26 shm/wal), 05.25.2026 (4 shm/wal)
live config: tiers [classic,state], collect_all=true, 59 enabled, 57 archive_only,
             profile_sample_seconds 0 (→5), eod_max_ladder_mb 0, data_retention_days 0,
             archive_task_time 15:15
```

### A.4 Runtime log evidence

```
2026/11/02 08:29:00 [SCHEDULER-START] Enabled tickers list: [VIX NQ_NDX IWM SPY ES_SPX QQQ]
2026/11/02 08:32:00 [API-USAGE] 6426 requests this session (0.1h) | 3528 in last minute | projected 211680/hour
2026/11/04 12:58:01 [API-USAGE] 3693738 requests this session (52.5h) | 3608 in last minute | projected 216480/hour
2026/11/03 10:35:12 [error] GetProfile: Error loading ES_SPX on 2026-11-03: profile gamma_zero is missing its full ladder
2026/11/03 10:35:14 [error] GetProfile: Error loading ES_SPX on 2026-11-03: profile classic_zero is missing its full ladder
```

## Appendix B — What this review did not do

- Did not modify `mgt-data`; all DB inspection was `mode=ro`, and the one write benchmark used a copy
  in the session scratchpad.
- Did not run the GUI (no `wails3`, no WebView2 interaction), so no screenshot or UX claim.
- Did not call the live Gexbot or Ninja endpoints; every API statement is from code or the archived
  logs, except the request-rate facts, which are from the app's own logs.
- Did not run `-race` (§2.6).
- Did not establish the *cause* of the cross-date folders; the report says what is true and what check
  would settle it.

---

*End of document.*
