# MGT-GO master design review — 2026-12-03

Scope: `market-terminal` at commit `9851011` (branch `design/master-mgt-opus-20261203`), the data folder `C:\Users\dethrad\Desktop\dev\mgt-data` (59 GB), `C:\Users\dethrad\Desktop\dev\_tools`, and the app's own session logs in `go-revamp\bin\logs`. This is a review only. No code was changed. All data was read through copies or through SQLite `immutable=1` URIs, so nothing in `mgt-data` was written.

Evidence tags:
- **VERIFIED**: a file:line, a command with its output, or a number measured during this review.
- **INFERRED**: follows from verified facts, but was not observed directly.
- **UNMEASURED**: not known. The check that would settle it is given.

Where a document and the code disagree, the code wins, and the document is named.

---

## 1. One-page verdict

**What it is.** A Windows desktop app (Go + Wails v3 + WebView2) that polls the Gexbot REST API once a second per ticker, up to 14 endpoints per ticker. It stores the vendor's numbers in one SQLite file per ticker per day: chart scalars in `T.db` and option-profile ladders as gzip'd delta chains in `T.profiles.db`. It also backfills gaps from Gexbot's intraday and end-of-day archives and from a NinjaTrader "majors" feed, then draws all of it.

**It derives nothing.** There is no gamma, GEX or greek arithmetic anywhere in the Go code (VERIFIED: `grep -rniE "math\.(Exp|Sqrt|Log)|norm.?cdf|implied" --include=*.go` returns nothing). Every level the user reads (zero gamma, major levels, ladders) is Gexbot's number, passed through. The app does three things to those numbers, and each can change what the user sees: it merges several endpoints into one row, it forward-fills, and it averages. "Correct" for this tool therefore means: the number on screen is the number the vendor published for that moment, labelled with its real age.

**What works (VERIFIED).** It builds in 7.9 s and `go vet` is clean. All 8 test packages pass: 109 test functions, `internal/database` 67.6 % coverage, `internal/coordinator` 68.9 %. On recent days it collects at 1 Hz with no gaps longer than 2 s (SPX 2026-12-02: 23,374 rows, max gap 2.0 s). Recovery never overwrites a live row (`ON CONFLICT DO NOTHING`, `internal/database/backfill_writer.go:174`). Reads are fast: a full-day chart load takes 72–76 ms, the incremental poll 0.36 ms, and writes cost 4–5 ms per ticker-second.

**The single binding constraint is not speed. The app has no notion of whether a value is valid or how old it is.** It stores whatever the vendor returns as truth: placeholder zeros, a stale pre-open snapshot, a fallback endpoint's value. Then each display layer applies its own undocumented repair. The chart forward-fills zeros with the last non-zero value. The main window shows the 0, or the last non-NULL value of any age. The profile pane takes each layer's newest ladder with no age limit. The same moment can therefore show three different "zero gamma" values, and the plausible-looking one is the wrong one.

**Can the numbers be trusted?** Not without checking them against the vendor's own display. Five verified ways a wrong number reaches the screen without any error:

1. **The vendor's "no flip point" zero is stored as a level.** 14,231 RTH rows on 44 of 173 SPX days have `zero_gamma = 0`. On 2026-11-18 it is 0 for the whole first 30 minutes (1,243/1,243 rows). The chart covers it with a stale level; the main window shows 0. (§2.3-A)
2. **A stale pre-open snapshot lands in the previous session.** The first poll at 09:30 gets a 07:59 ET vendor snapshot, which is filed into yesterday's file with zeros. This happened on 15 SPX days and was seen live on 2026-12-03. (§2.3-B)
3. **Per-endpoint timestamps are thrown away.** A stale ladder or scalar from one endpoint is stamped with the newest timestamp of the others. (§2.3-C)
4. **A failed owner endpoint lets a lower-ranked one write the column.** For example, `state_zero` can write `zero_gamma`, and its own code comment says it "often reports them as 0 (or as the 1 DTE level)". (§2.3-D)
5. **The "average" level line is a 300-sample average, not a 5-minute one.** Its real window was 5.0 min on one measured day and about 8.4 min on another. (§2.3-H)

**Is it fast enough to use live?** Yes, for chart and main window (VERIFIED, §3). The live costs that matter are API volume, storage and replay:
- ~1,680 requests/min (~100k/hour) for just 2 tickers (VERIFIED, log of 2026-12-03).
- 3.7–4.2 GB of disk per day (VERIFIED), about 1 TB/year with the default retention of 0 (INFERRED).
- Profile replay on live-chain days: 30 ms per step for 2 layers, 243–306 ms for all 14 (VERIFIED). That cannot keep up with the 64× replay setting (16 ms per step).

**The three changes that most improve it:**
1. **An ingest validation gate (§8 chunk A).**
   - Level fields equal to 0 become NULL ("undefined", drawn as a gap).
   - A sample whose vendor timestamp is outside the current session, or older than a maximum age, is rejected and counted.
   - A sample with no timestamp is never stamped with `time.Now()`.
   - A column is written only by its owning endpoint.
2. **Provenance and age on every displayed number (§8 chunk C).**
   - Store each endpoint's own vendor timestamp and a per-endpoint "last seen" record, even when the ladder did not change.
   - Store each row's source (live, intraday or EOD).
   - Show the age of each number and grey out stale ones, instead of falling back silently.
3. **A read-only audit tool plus golden-day regression tests on real recorded days (§8 chunk E).** These make every claim above re-checkable, and stop the current test suite from pinning vendor placeholders as real values (`internal/database/pipeline_test.go:387`).

**Escalations (owner only, §7):**
- The NinjaTrader majors feed is called with a spoofed `User-Agent: NinjaTrader 8` and plugin header. This is an account and terms-of-service risk.
- The API request budget (~100k/hour for 2 tickers) against an unknown plan quota.
- Storage of about 1 TB/year with retention 0.
- Any in-place rewrite of the 59 GB history.
- Whether futures should be collected outside the cash session. The app is RTH-only today.

---

## 2. Correctness

### 2.0 Build, tests, tooling — what was run

| Check | Command | Result | Tag |
|---|---|---|---|
| Toolchain | `go version` | `go1.27.4 windows/amd64` (go.mod says `go 1.25`) | VERIFIED |
| Build | `go build ./...` | ok, 7.9 s wall | VERIFIED |
| Release build | `go build -ldflags="-H=windowsgui" -o …/mt.exe .` | ok, 1.8 s warm, 29,541,888 bytes | VERIFIED |
| Vet | `go vet ./...` | no output (clean) | VERIFIED |
| Format | `gofmt -l .` | 82 files listed. Cause: `core.autocrlf=true` and no `.gitattributes`, so Windows checkouts are CRLF. The CI on Linux is unaffected. | VERIFIED |
| Tests | `go test ./...` | all 8 packages `ok`; `internal/database` 26.7 s | VERIFIED |
| Coverage | `go test -cover ./...` | api 65.6 %, app 5.6 %, backfill 54.7 %, config 38.2 %, coordinator 68.9 %, database 67.6 %, scheduler 33.4 %, utils 49.4 %; `main`, `cmd/*`, `archiverun`, `charts`, `platform` 0 % | VERIFIED |
| Race | `go test -race ./internal/...` | `-race requires cgo` locally; CI runs it on Linux (`.github/workflows/test.yml`) | VERIFIED |
| Taskfile | `task` | not installed. `windows:build` = `go-winres make` + the build above. `go-winres make` was not run because it writes `rsrc_windows_*.syso` into the tree. | VERIFIED |
| Frontend tests | — | none. `frontend/js/chart/*.js` is 8,289 lines and `frontend/main.js` 1,549 lines, with zero tests | VERIFIED |
| Test count | `grep -rhoE "^func Test" --include=*_test.go` | 109 | VERIFIED |

README contradiction (VERIFIED). README says "`internal/app/bindings_test.go` fails if the committed bindings no longer match the Go methods". The file does not exist, and `git log --all --name-status | grep bindings_test` finds nothing. So the bindings-drift guard the README promises has never existed.

### 2.1 What the data on disk looks like (sampled, VERIFIED)

- **Layout.** 273 folders `Tickers MM.DD.YYYY` from `10.31.2025` to `12.03.2026`, plus a `Tickers/` folder holding the recovery ledger `eod-state.json` (178 KB, 10 dates, 517 records, all `source: eod`). That is 2,776 chart `.db` files and 619 `.profiles.db` files. Profile files exist from `10.19.2026` onward. `10.31.2025` holds legacy CSV `.txt` files (`Timestamp,Price,Zero,PosGamma,…`).
- **Day size.** 2025-11 to 2026-10 folders hold 6–16 tickers and mostly no profile files. From 10.14.2026 they are 300–420 MB/day; from late November, 118 files and **3,694–4,179 MB per day** (`du -sm`, 11.30, 12.01, 12.02). Profiles dominate: SPX 12.02 is 2.5 MB of chart rows against 183 MB of ladders.
- **Chart schema.** `ticker_data(timestamp REAL PRIMARY KEY, <one REAL column per vendor scalar>) WITHOUT ROWID`. Columns are added on demand, so their order differs between files. There is no column recording the row's source or the vendor timestamp of each endpoint.
- **Profile schema.** `endpoint_profile(timestamp, endpoint, payload BLOB)` is the live delta chain. `endpoint_profile_fill(...)` holds recovered snapshots. SPX 12.02 has only the fill table (4,679 rows per endpoint). ES_SPX 12.02 has both (3,248 live plus 1,622 fill per endpoint).
- **Coverage varies by day and by source.**

  | Day | Ticker | Rows/hour | Max gap | Source |
  |---|---|---|---|---|
  | 12.02 | SPX | 3,596 | 2 s | full 1 Hz |
  | 12.01 | SPX | ~2,150 | 2–3 s | every row archive-recovered: ledger `scalars: 14155` = all 14,155 rows |
  | 12.01 | SPY | ~3,360 | — | — |

- **SPX history.** 173 day files, 1,461,094 rows. The whole history scans in 9.3 s.

### 2.2 The data path, handoff by handoff

| # | Handoff | Code | What is validated | What is assumed |
|---|---|---|---|---|
| 1 | Scheduler → fetch | `internal/scheduler/per_ticker_scheduler.go:247-345` | Polls only while `utils.IsMarketOpen()` (09:30–16:00 ET cash session) unless `allowAfterHours`. Skips while rate limited. Never stacks two fetches for one ticker. | The cash session is the only session that matters, including for ES_SPX and NQ_NDX. |
| 2 | HTTP → map | `internal/api/client.go:139-330` | Status codes: 401/403 → `SubscriptionError`; 429 → `RateLimitError`; 5xx, transport errors and invalid JSON are retried ×3 with backoff. JSON must parse. | Field names, types and meanings. No range check, no sentinel check, no schema check. Arrays and objects are kept raw. |
| 3 | Endpoints → one ticker row | `internal/coordinator/data_collection.go:376-442` | Scalar ownership by rank (`internal/api/scalar_rank.go`). Nulls do not erase. | The row timestamp is the **newest** `timestamp` across endpoints (`:396-435`). Each endpoint's own `timestamp` is dropped (`:406`). |
| 4 | Row → timestamp | `data_collection.go:489-502` | ms vs s normalisation (`> 1e10`). | No vendor timestamp → `time.Now()` (`:501`). |
| 5 | Row → day file | `internal/database/writer.go:187-198` | The day is computed from the vendor timestamp with `GetMarketDateForDate` (8:30 ET rollover, weekends and closures roll back). | Any timestamp is legitimate. There is no check that it falls inside the session it is filed into. |
| 6 | Scalars → SQLite | `writer.go:500-619`, `upsertSQL` `:918-950` | Dedup within 100 ms (`:1053-1089`). Column names sanitised. Upsert updates only the columns present. | Numeric zeros are real (`splitCollectedFields` `:870-905`; pinned by `pipeline_test.go:20,387`). |
| 7 | Ladders → SQLite | `writer.go:629-792`, `profile_store.go:161-245` | Ladders stored every `ProfileSampleSeconds` (default 5). Full keyframe every 40. A delta is used only if the strike sequence is identical. Identical samples are **not stored** (`skip`). | The ladder timestamp is the merged row timestamp from step 3, not the endpoint's own. "No new row" is taken to mean "unchanged", but it can also mean "not collected". |
| 8 | Recovery → SQLite | `internal/backfill/*`, `backfill_writer.go:174`, `profile_fill.go:113` | `INSERT … ON CONFLICT DO NOTHING`. A ledger stops repeat requests. | Recovered rows look the same as live rows. Nothing records their source. |
| 9 | Majors feed → SQLite | `internal/app/app_data.go:250-279`, `app_majors_store.go:39-60` | A sample is used only if it is at most 300 s older than the bar. Only empty cells are filled. | If one side is missing, the other is written as **0** (`app_majors_store.go:51,54`). Because only empty cells are ever filled, that 0 is permanent. |
| 10 | SQLite → chart | `database/loader.go:83-254`, `app_data.go:68-149` | Keeps the newest 30,000 rows (`app_data.go:85`, `loader.go:169-173`). NaN/Inf → NaN. | — |
| 11 | Chart JS | `frontend/js/chart/chart-main.js:974-988, 1005-1033, 1488-1499` | — | `forwardFillZeros` replaces 0 with the last non-zero. Leading zeros stay 0. Level lines are drawn with `movingAverage(…, 300)`, counted in **samples**. |
| 12 | SQLite → main window | `loader.go:323-507` | Latest row. | A NULL falls back to the last non-NULL value of **any age** (`:478-505`). A stored 0 is shown as 0 (`:481` comment). |
| 13 | SQLite → profile pane | `loader.go:633-822, 953-1002`, `profile_store.go:251-288` | Spot and zero gamma for the pane must lie within 10 s of the ladder (`:986-990`). | Each layer uses its own newest row ≤ `at`, with no age limit. Lookback dots use the nearest row ≤ `t − offset`, with no age limit. |

### 2.3 Places a wrong number is produced without an error

**A. Vendor placeholder zero stored and displayed as a level.**
- **Data (VERIFIED).**
  - SPX: 14,231 rows inside 09:30–16:00 ET on 44 of 173 days have `zero_gamma = 0`. ES_SPX: 18,106 such rows on 70 of 259 days (whole-file scan).
  - On 2026-11-18 SPX, `zero_gamma` is 0 for all 1,243 rows of 09:30–09:59 and 328 rows of 10:xx, while `sum_gex_vol` is negative (−309 to −393).
  - The first row at 09:30:02 carries `zero_gamma = 0` on every recent day checked: SPX 12.01 and 12.02 (exactly one such row each), ES_SPX 12.01, 12.02 and 12.03. On ES_SPX 12.02 and 12.03 that row also has `major_pos_vol = 0`.
- **Interpretation (INFERRED).** 0 is Gexbot's "no zero-gamma crossing / not computed yet" placeholder, not a price. This is UNVERIFIED against vendor documentation. Check: Gexbot API docs, or the vendor UI at 2026-11-18 09:35 ET.
- **Code (VERIFIED).** The three views disagree:
  - The writer keeps zeros (`writer.go:870-903`).
  - The chart forward-fills zeros with the last non-zero level (`chart-main.js:974-988`, applied at `:1042,1488`). After a mid-day placeholder run the chart therefore shows an old level as current. A leading run with no earlier value stays at 0 and pulls the price scale to 0.
  - The main window shows 0 (`loader.go:481-484`).
  - The profile pane receives `ZeroGamma = 0` (`loader.go:997-1000`).
  - The comment at `loader.go:481-482` says the main window "shows it the same way the chart does". **That comment is false**; the code wins.
- **Majors.** `app_majors_store.go:50-55` writes 0 for a missing call or put side. Fills only target NULL cells, so that 0 is never replaced.

**B. A stale pre-open snapshot is filed into the previous session.**
- **Data (VERIFIED).**
  - 15 SPX day files (2026-04-02 through 2026-11-19) end with one row stamped ~07:59 ET of the *next* calendar day. ES_SPX 12.01 and 12.02 do the same.
  - The ES_SPX 12.02 file contains a row `2026-12-03 07:59:34 ET, spot 7411.96, zero_gamma 0.0`, and live ladders at the same timestamp. That file's mtime is `Dec 3 08:31` local CST = 09:31 ET.
  - The 2026-12-03 session log shows the market opened at 08:30 CST (09:30 ET), and nothing was collected before that.
  - The next rows in the 12.03 file are 09:30:02 (`zero_gamma 0.0`), 09:30:03 (7315.7), 09:30:04 (7405.7), 09:30:05 (7355.7).
- **Mechanism (INFERRED, strongly).** The first poll after open receives the vendor's last pre-open snapshot (vendor timestamp 07:59 ET). `GetMarketDateForDate` (`internal/utils/market_hours.go:168-176`) puts anything before 08:30 into the previous day, so `writer.go:194` files it there. That day's chart and replay then get a point 16 hours after the close.
- **Then the opening seconds swing by about 90 points.** These may be real vendor output, but nothing marks them as warm-up.

**C. Per-endpoint staleness is invisible (VERIFIED code, impact UNMEASURED).**
- `aggregateResults` keeps only the newest timestamp per ticker (`data_collection.go:396-401, 431-435`) and skips each endpoint's `timestamp` (`:406`).
- Ladders are then written at that merged timestamp (`writer.go:740-775`).
- If `gamma_zero` returns a snapshot that is 2 minutes old while `classic_zero` is fresh, the 2-minute-old ladder is stored and served as current.
- Check: log each endpoint's vendor timestamp alongside the merged one for one session, and histogram `merged − endpoint`.

**D. A fallback endpoint writes a column when its owner fails (VERIFIED code).**
- `keepChartScalar` (`data_collection.go:350-369`) lets the best-ranked endpoint *present in this poll* win.
- If `classic_zero` errored (`fetchErrors`, `:288-292`), then `state_zero` (rank 3) writes `zero_gamma`, `major_pos_vol` and the others.
- The table's own comment (`internal/api/scalar_rank.go:3-8`) says State "often reports them as 0 (or as the 1 DTE level)". A 1-DTE level would then be stored as 0-DTE zero gamma, at 1 Hz, with no error.
- Frequency is UNMEASURED. Check: count polls where `classic_zero` failed and `state_zero` succeeded, from a debug log with the `api` category on.

**E. A missing vendor timestamp becomes "now" (VERIFIED code).** `data_collection.go:491-502`. How often the vendor omits it is UNMEASURED. Check: count with a log line.

**F. The main window shows the last known value with no age limit (VERIFIED code).** `loader.go:478-505` queries the last non-NULL value in the day file whenever the newest row has NULL, whatever its age. Combined with B, before 08:30 ET the main window shows yesterday's file, whose newest row is the 07:59 placeholder.

**G. A profile snapshot mixes ages (VERIFIED code).**
- `loadProfileFile` (`loader.go:748-801`) takes each layer's newest row ≤ `at` with no age bound, and reports the snapshot `Timestamp` as the newest of them.
- Because unchanged samples are not stored (`profile_store.go:171-173, 236-238`), the reader cannot tell "unchanged since 10:02" from "collection of this layer stopped at 10:02".
- Lookback dots (`profileWithPriors`, `loader.go:824-866`) take the nearest row ≤ `t−60…t−1800`, also unbounded. After a gap, the "5-minute-ago" dot can be an hour old.

**H. The "average" level line has a variable window (VERIFIED code and data).** `movingAverage(filled, 300, …)` (`chart-main.js:1043,1499`) counts samples, not seconds. Measured density:

| Day / source | Rows per hour | Real window |
|---|---|---|
| SPX 12.02 | 3,596 | 300 samples ≈ 5.0 min |
| SPX 12.01 (archive) | ~2,150 | ≈ 8.4 min |
| Non-chart tickers | lower poll rate | wider still |

The same label therefore means different things on different days.

**I. Holiday calendar ends after 2028 and misses 2025 (VERIFIED).**
- `market_hours.go:194-236` lists 2026–2028 only. Spot-checked against the NYSE rules: all 2026–2028 dates are correct (Good Friday 2026-04-03, 2027-03-26, 2028-04-14; observed Juneteenth 2027-06-18; and so on).
- `Tickers 11.27.2025` and `Tickers 12.25.2025` exist (Thanksgiving and Christmas 2025) and hold only orphan `-shm`/`-wal` files. From 2029 every holiday is silently treated as a session, with no warning.
- README ("weekends and holidays are treated as closed") holds only for 2026–2028.

**J. Reads create day folders, and the date list offers them (VERIFIED code).**
- `DBPath` calls `os.MkdirAll` (`internal/database/paths.go:129`), and the loader uses it (`loader.go:1071`). Opening any date creates `Tickers MM.DD.YYYY`.
- `GetAvailableDates` (`internal/app/app_market.go`) lists every folder that parses as a date, so empty dates are offered.

**K. A bad date silently becomes today (VERIFIED code).** `app_data.go:73-81` and `GetProfile`: if parsing fails, the current market date is used and the data is returned as if it answered the request.

**L. Legacy damage already on disk, found by the scan (VERIFIED; cause UNVERIFIED, older builds).**

| Folder | Damage |
|---|---|
| `Tickers 01.23.2026` (a Friday) | 512 rows dated Monday 2026-01-26 09:30–11:29 ET |
| `Tickers 01.08.2026` | 4,386 rows outside 09:30–16:00 |
| `Tickers 06.23.2026` | 10,473 rows (10:49–13:5x ET) where every column except `timestamp` is NULL: a 2.5-hour hole that looks like data |
| 38,412 SPX rows on 10 days | `major_call_gamma IS NULL` (2026-11-20: 6,705) |

Nothing in the app or in `_tools` detects any of this. `_tools/strip_flat_profiles.py` only clears legacy blobs.

**M. Futures: contract basis and rolls are not recorded (VERIFIED data, risk INFERRED).**
- `ES_SPX` spot minus `SPX` spot at the same timestamp is +10.87 on average on 12.02 (min 8.99, max 12.99) and +10.30 on 12.01. `zero_gamma` differs by the same 10.87, so ES_SPX levels are SPX levels shifted by the basis, and that shift is computed by the vendor.
- No column records the contract or the basis. A quarterly roll (ES Dec-2026 roll is around 2026-12-10/11) steps the basis by tens of points, and the stored series has no marker for it.
- It could not be measured across the September 2026 roll: the Aug–Oct 2026 folders hold ES_SPX but no SPX.
- Overnight futures sessions are never collected, because polling is gated on the cash session (`per_ticker_scheduler.go:257,281,325`).

**N. A broken delta chain makes a layer disappear silently (VERIFIED code).** `profileAtLive` widens its search up to 20,000 rows (`profile_store.go:273-288`). If no keyframe is found it returns `nil` with no error, and the layer is simply absent.

**O. Write failures surface only in a log (VERIFIED code).**
- `ProcessCompletedTickerData` writes from a fire-and-forget goroutine and only logs errors (`data_collection.go:525-529`). Flushes are asynchronous too (`writer.go:260-266`).
- A full disk or a locked file shows up as a gap in the chart and an "error" line in a log file the user does not watch.

### 2.4 Concurrency between reader and UI

- Readers use a separate read-only (`mode=ro`) connection. Writers use `_txlock=immediate` with `busy_timeout(10000)` (`internal/database/connection.go:115-124`). WAL is used throughout.
- Per-ticker flushes are serialised (`writer.go:365-372`), and `profileMu` is held for the whole profile transaction (`:708-709`). That serialises ladder writes across **all** tickers, which is correct but caps throughput (§3).
- The pool's `maxSize` is "stored and not enforced" (`connection.go:31`). With 59 tickers × 2 files plus readers, the open-handle count is UNMEASURED. Check: `handle.exe -p market-terminal` during a session.
- No races were found by reading the code. `go test -race` cannot run on this machine (no cgo); CI runs it. Status: UNMEASURED locally.

### 2.5 Documents contradicted by the code

| Document | Claim | Code |
|---|---|---|
| README | `internal/app/bindings_test.go` guards binding drift | the file never existed (`git log --all`) |
| README | weekends **and holidays** are closed | only 2026–2028 (`market_hours.go:194-236`) |
| `loader.go:481-482` comment | the main window shows a 0 "the same way the chart does" | the chart forward-fills zeros (`chart-main.js:974`) |
| `app_majors_store.go:18` comment | "pre-created columns stay zero" | the columns are NULL until filled (SPX 11.20: 6,705 NULL) |
| Task brief | the app "derives GEX/MGT/profile surfaces" | no derivation exists; all values come from the vendor |
| `chart-main.js:1471` | `'net', // Net gamma (computed)` | never populated (`net: []` at `:1262`) |

---

## 3. Performance (measured)

Machine: the owner's Windows 11 desktop. Method: a test harness was placed in a scratch copy of the repo (`git archive HEAD`). It read copies of `Tickers 12.02.2026/{SPX,ES_SPX}{.db,.profiles.db}` and wrote to a temp dir. The harness code is in Appendix A, so it can be re-run (MGT-022).

### 3.1 Read path (VERIFIED)

| Operation | SPX 12.02 (fill-only profiles) | ES_SPX 12.02 (live delta chain) |
|---|---|---|
| `LoadChartData` full day, 23.4k rows, 13 columns | 72–74 ms, +3.2 MB heap | 69–76 ms, +3.2 MB heap |
| `LoadChartData` incremental (`since`), the 1.5 s chart poll | 0.36 ms | 0.38 ms |
| `LoadTickerData` (main window, newest row) | 0.4–0.5 ms | < 1 ms |
| `LoadProfile` newest, all 14 layers | 53 ms | 119–122 ms |
| Replay step, 2 layers (`classic_zero`, `gamma_zero`) | avg 3.2 ms, worst 5.2 ms | **avg 30 ms, worst 130–157 ms** |
| Replay step, all 14 layers | avg 32 ms, worst 44–51 ms | **avg 243–306 ms, worst 474–864 ms** |

What this means:
- The chart and main window are not a bottleneck.
- Replay on live-chain days is. The player steps every `max(16, 1000/speed)` ms (`frontend/js/chart/profile.js:1383`), so 64× needs ≤ 16 ms per step. Each step decompresses up to 42 chain rows per layer and repeats that for 3–5 lookback dots.
- Whether frontend steps overlap or queue is UNMEASURED. Check: log the step duration in `playStep` at 64× on ES_SPX 12.02.

### 3.2 Write path (VERIFIED)

120 one-second samples per ticker. Each sample carried 14 real ES_SPX ladders, 59 KB of JSON per sample.

| Ladder cadence | Tickers | Wall time | Per ticker-second | Allocated | On disk |
|---|---|---|---|---|---|
| 5 s (default) | 1 | 0.61 s | 5.1 ms | 651 MB | 1.1 MB |
| 5 s | 8 | 4.35 s | 4.5 ms | 4.7 GB | 8.8 MB cumulative |
| 5 s | 30 | 13.96 s | 3.9 ms | 15.0 GB | 33.2 MB cumulative |
| 1 s | 30 | 30.2 s | 8.4 ms | 57.1 GB | 112 MB cumulative |

At the default cadence, 59 tickers at 1 Hz would need about 59 × 4 ms ≈ 0.24 s of every second, serialised under `profileMu` (INFERRED). That fits today, but it does not scale linearly beyond about 200 ticker-Hz. Allocation churn is about 4–5 MB per ticker-second, dominated by a new `gzip.Writer` per ladder (`writer.go:967-981`). GC pressure and RSS of the live process are UNMEASURED; check with `Get-Process market-terminal | select WS,PM` hourly through a session.

### 3.3 Long history (VERIFIED, plus INFERRED projection)

- Today's footprint is 59 GB over 273 folders. Current full days are 3.7–4.2 GB (118 files). At 252 sessions a year that is **about 1 TB/year** (INFERRED), and the default `DataRetentionDays: 0` keeps everything (`internal/config/settings.go:571`).
- There is no cross-day query. Every view reads one day file, so a long history costs disk, not latency. `GetAvailableDates` is one `ReadDir`.
- A full-history scan in Python with SQLite, 173 SPX days and 1.46 M rows, took 9.3 s. Any future multi-day feature (term-structure of levels, for example) is feasible without a new store (INFERRED).
- `LoadChartData` keeps the newest 30,000 rows (`app_data.go:85`). A 1 Hz RTH day is 23,400, so this is safe. Collecting futures overnight at 1 Hz (about 82,800 rows) would silently cut the start of the session (INFERRED).

### 3.4 API volume (VERIFIED from `bin/logs/2026-12-03_08-25-00.log`)

- 2 enabled tickers (ES_SPX, NQ_NDX) on Classic and State:
  - `08:31 … 1670 in last minute | projected 100200/hour`
  - `12:14 … 372347 requests this session (3.8h)`
- That is 14 endpoints × 1 Hz × 2 tickers, plus the majors and backfill calls.
- The archive pass at 08:25 the next morning wrote 1,333,791 major-level cells into 59 ticker files of the previous day.
- Whether this is within the Gexbot plan is UNMEASURED. Check: the plan's documented quota, or the `X-RateLimit-*` headers already captured in `client.go:286-296`.

---

## 4. Defects and gaps, ranked by whether they corrupt a number the user reads

Size key: S ≤ 1 day, M 2–4 days, L > 1 week.

| # | Defect | Where | What fixed means | How to prove it | Size |
|---|---|---|---|---|---|
| D1 | Vendor 0 stored and shown as a level. The chart forward-fills a stale level, the main window shows 0, and majors write 0 for a missing side | `writer.go:870-903`; `loader.go:481-505, 997-1000`; `chart-main.js:974-988`; `app_majors_store.go:50-55`; `pipeline_test.go:20,387` | Level fields (`zero_gamma`, `major_*`, `major_call_gamma`, `major_put_gamma`) equal to 0 are stored as NULL and drawn as gaps. Old files are masked at read time. No view forward-fills | Golden test on the 2026-11-18 SPX fixture: no `zero_gamma` point in 09:30–09:59, and main window, chart and profile agree. The audit tool reports 0 placeholder rows for new days | M |
| D2 | Stale pre-open snapshot filed into the previous session | `writer.go:187-198`; `data_collection.go:489-502` | A sample whose vendor timestamp is outside `[open−60s, close+60s]` of the current market date, or more than `MaxSampleAge` (default 120 s) older than its fetch time, is rejected and counted | Fixture with a 07:59 snapshot fetched at 09:30 is rejected. Audit shows 0 rows outside the session for new days | S |
| D3 | Per-endpoint timestamps discarded, so stale ladders and scalars look fresh | `data_collection.go:396-435`; `writer.go:740-775` | Each endpoint's vendor timestamp is kept. Ladder rows use their own timestamp. A per-endpoint `last_seen` row is updated even when the ladder is unchanged | Unit test: two endpoints with timestamps 120 s apart produce two different stored timestamps. The profile snapshot reports per-layer age | M |
| D4 | A non-owner endpoint writes a column when the owner fails | `data_collection.go:350-369`; `scalar_rank.go` | Each field accepts only the endpoints of the same DTE and the same model as its rank-0 owner. If the owner is absent, the field is NULL for that row | Test: `classic_zero` fails and `state_zero` returns `zero_gamma: 0` → the stored value is NULL | S |
| D5 | No vendor timestamp → `time.Now()` | `data_collection.go:491-502` | The sample is dropped and counted as `no_timestamp` | Unit test | S |
| D6 | Main window shows the last non-NULL value of any age, with no age shown | `loader.go:478-505`; `frontend/main.js` row render | Each field returns `(value, ts)`. The UI shows age and greys values older than 3 × the poll interval. Before 08:30 ET it shows "closed", not yesterday's placeholder | Test: a NULL newest row with the last value 10 min old → the binding returns age 600 s. Visual check in the main window | M |
| D7 | Profile layers mix ages; lookback dots unbounded | `loader.go:748-866`; `profile_store.go:161-245` | Needs D3. The snapshot carries per-layer age. Layers older than `2×ProfileSampleSeconds + poll` are flagged stale. Lookback rows more than `offset/2` away from target are not drawn | Fixture with a 1-hour gap: the 5-min dot is absent, not an hour old | M |
| D8 | "Average" level line is 300 samples, not 300 s | `chart-main.js:1005-1033, 1043, 1499` | The window is time-based (300 s) | Node test: series at 0.5 Hz and 1 Hz give the same average at the same timestamps | S |
| D9 | Holiday calendar only 2026–2028 | `market_hours.go:194-236` | Rule-based NYSE calendar (fixed dates, observed-weekend rules, Easter-derived Good Friday, early closes) for 2025–2035, plus a startup warning beyond its range | Table test against the published 2025–2028 lists. 2025-11-27 and 2025-12-25 count as closed | S |
| D10 | Futures basis and rolls not recorded; RTH only | data; `per_ticker_scheduler.go:257-325` | Store `basis = ES_SPX.spot − SPX.spot` when both are collected (or the vendor's contract field, if the API has one: UNVERIFIED). Mark roll days. Label the window "RTH only" | Audit shows basis per day. A roll day is flagged | M |
| D11 | Write errors are log-only; writes fire-and-forget | `data_collection.go:525-529`; `writer.go:260-266` | One bounded writer queue per ticker. A per-ticker `last_committed` time and an error count are exposed through a binding and shown in the header | Test: injected write failure → the count rises and the binding reports it | S |
| D12 | Legacy damaged days are undetected | data (§2.3-L) | `cmd/mgt-audit` lists them. The chart shows a banner on days with audit warnings. No rewrite | Audit output reproduces §2.3-L | M |
| D13 | Reads create day folders; the date list offers empty days | `paths.go:118-133`; `app_market.go GetAvailableDates` | Path lookup and folder creation are split. The loader never creates. Dates are listed only if they contain a non-empty `*.db` | Test: `LoadChartData` on a missing date leaves no folder | S |
| D14 | A bad date silently becomes today | `app_data.go:73-81`; `GetProfile` | An error is returned to the UI | Unit test | S |
| D15 | Broken delta chain → layer silently absent | `profile_store.go:273-288` | An error naming the endpoint and the timestamp | Unit test with a chain of more than 20,000 rows and no keyframe | S |
| D16 | Replay too slow on live-chain days | `loader.go:748-866`; `profile_store.go:290-357` | Cache the rebuilt ladder per (path, endpoint) and step forward by applying one delta, rather than rebuilding up to 42 rows per step. Prior lookups go through the same cache | Benchmark (Appendix A): ES_SPX replay with 2 layers ≤ 5 ms average, all layers ≤ 40 ms | M |
| D17 | Allocation churn on writes (~4–5 MB per ticker-second) | `writer.go:967-981` | `sync.Pool` of `gzip.Writer` and buffers | Appendix A write benchmark: allocation down ≥ 5× | S |
| D18 | README and comment contradictions (§2.5) | README, `loader.go:481`, `app_majors_store.go:18` | Corrected | Review | S |
| D19 | No frontend tests for value transforms | `frontend/js/chart/*` | The pure transforms (fill, average, level history) live in `frontend/js/shared/levels.js`, tested with `node --test`, in CI | CI step green | M |
| D20 | CRLF noise in `gofmt -l` on Windows | repo root | `.gitattributes`: `*.go text eol=lf` | `gofmt -l .` is empty on a fresh Windows clone | S |
| D21 | Dead `net` series | `chart-main.js:1262,1471` | Removed | grep | S |
| D22 | No bindings-drift guard (README promises one) | `frontend/bindings` | Either a test that diffs `wails3 generate bindings` output, or remove the claim | CI | S |

---

## 5. What to stop doing

1. **Repairing numbers in the display layer.** `forwardFillZeros`, the "last known value" fallback and the unbounded "newest ≤ at" profile lookups each hide a different problem in a different way. Decide validity once, at ingest, and draw NULL as a gap.
2. **Writing tests that pin vendor placeholders as truth.** `TestLoadTickerDataKeepsStoredZeroGamma` (`pipeline_test.go:387`) and the level-field half of `TestSplitKeepsNumericZero` (`:20`) assert the bug. Replace them with tests that assert the policy.
3. **Shipping UI and features ahead of data checks.** v1.2.0 to v1.3.0 (CHANGELOG) added a settings window, a toolbar, pins, colours and 13 tickers. No release added a check that a stored number is valid or fresh.
4. **Adding tickers by default.** Each ticker costs about 50k requests/hour at 1 Hz (§3.4) and about 70 MB/day of ladders. Enable a ticker because it is watched, not because the API serves it.
5. **Treating comments as specifications.** Several comments state behaviour the code does not have (§2.5). A behaviour claim belongs in a test.
6. **Running a subset of tests and calling it verified.** The refactor commit `9851011` says "go test ./internal/config/ ./internal/app/ all pass". `internal/app` coverage is 5.6 %. Run `go test ./...` and the audit tool before every release.
7. **Hard-coded date tables without an expiry check.** That is how 2025's holidays were missed.
8. **Fire-and-forget goroutines whose only error path is a log line.**

---

## 6. Forward guidance: the order that gets to a tool the owner can rely on during a session

Each step leaves the app shippable.

1. **Baseline (MGT-001 to 003).** Build `cmd/mgt-audit` first, so every later fix is measured against the same report. Commit the benchmark harness. Write the first report; it should reproduce the numbers in §2.1 and §2.3-L.
2. **Stop new data being wrong (MGT-004 to 010).** Ingest gate: placeholders → NULL, session and age window, no `time.Now()` stamps, strict ownership, majors not zero-padded, ingest counters. After this, every new day is clean by construction, and the audit proves it.
3. **Stop old data being shown wrongly (MGT-011 to 015).** Read-time masking of stored placeholders. No forward-fill. Time-based average. Age shown in the main window. Bad-date error.
4. **Freshness and provenance (MGT-016 to 020).** Per-endpoint timestamps, `endpoint_seen`, row source, per-layer profile age, write-failure surfacing. After this, the owner can see during a session whether each number is live, how old it is and where it came from. **This is the "trustworthy" milestone.**
5. **Calendar and paths (MGT-021 to 023).**
6. **Regression net (MGT-024 to 026).** Golden-day fixtures, frontend transform tests, CI wiring. These lock in steps 2–5.
7. **Futures specifics (MGT-027 to 029).** Basis and roll marking, an "RTH only" label, a probe for a contract field.
8. **Speed and hygiene (MGT-030 to 036).** Replay cache, gzip pooling, the rest.

Don't start step 7 or 8 before step 4 is done.

---

## 7. Decisions

### 7.1 Defaults taken (reversible; the executor proceeds without asking)

| Decision | Default | Why |
|---|---|---|
| Meaning of a vendor 0 in a level field | "undefined" → NULL, drawn as a gap | It cannot be a price. Reversible: the raw value is still in old files, and new files can keep it in a `raw_zero` counter if wanted |
| Stored placeholders in existing files | masked at read time, **not** rewritten | Keeps the 59 GB as-is |
| Max sample age | 120 s; session window ±60 s | Generous at a 1 s cadence. Configurable |
| Stale threshold in the UI | 3 × the ticker's poll interval; profile layer 2 × `ProfileSampleSeconds` + poll | Simple and visible |
| Level average window | 300 s, time-based | Matches what "5-min average" implies |
| Calendar | rule-based 2025–2035, warn outside | |
| Row source | new `src` column (0 live, 1 intraday, 2 eod); old rows NULL = unknown | Additive |
| Per-endpoint seen | new table `endpoint_seen(endpoint TEXT PRIMARY KEY, vendor_ts REAL, fetched_at REAL)` in `T.profiles.db` | Additive; old files lack it, and age shows "unknown" |
| Empty-folder creation by reads | stop | |
| Test harness location | `internal/database/bench_test.go`, skipped unless `MGT_BENCH_DIR` is set | Doesn't slow CI |

### 7.2 Escalations (the owner decides; the executor must not act on these alone)

1. **NinjaTrader majors feed access.**
   - `internal/api/hist_majors.go:33-46` calls `https://api.gex.bot/v2/ninja/hist/...` with `User-Agent: NinjaTrader 8` and `X-gexbot-plugin: v2.2026.07.07`, presenting the app as the vendor's NinjaTrader plugin.
   - If Gexbot's terms don't allow it, the account is at risk, and the stored `major_call_gamma` / `major_put_gamma` history depends on it.
   - Options:
     - Confirm with Gexbot that this use is permitted.
     - Drop the spoofed headers and send this app's own User-Agent.
     - Stop using the feed. Those two levels are then not collected from then on.
   - No default; this is a ToS and account question.
2. **API request budget.**
   - About 100k requests/hour for 2 tickers (§3.4), and roughly 50k/hour for each extra live ticker at 1 Hz (INFERRED).
   - If the plan meters or caps this, it is money or a lockout.
   - Options: confirm the quota; lower non-charted tickers to 5 s; drop unused endpoints (`*_full`, `*_one` if never drawn).
   - MGT-035 was dropped by the owner on 2026-12-03: a cap nobody would set. MGT-003's counters cover the need.
3. **Storage and retention.**
   - 3.7–4.2 GB/day now, about 1 TB/year, with retention 0.
   - Pruning is irreversible.
   - Options: keep everything (buy disk); prune ladders but keep chart rows past N days; move old days to cold storage.
4. **In-place repair of history.** Any rewrite of existing day files is irreversible: removing the 07:59 rows, the 06.23 all-NULL rows, the 01.23 misfiled Monday rows, or converting stored zeros. The default is no rewrite, read-time masking only, and audit flags. If the owner wants repair, it must run on a copy with a verified diff first.
5. **What the tool is for: futures overnight.** Collection is cash-session only, so ES_SPX and NQ_NDX overnight levels are never stored. Collecting the futures session changes API cost (×3.5 hours), storage, the 30,000-row cap (§3.3) and the session model (the 8:30 ET rollover). The default is unchanged (RTH only) plus a visible label.

---

## 8. Task list for a cheap executor

Rules for every task:
- Branch per chunk.
- Run `go build ./... && go vet ./... && go test ./...` before committing.
- Never write to `C:\Users\dethrad\Desktop\dev\mgt-data`. Read it only with `file:<path>?immutable=1` or from copies.
- Each task's acceptance is the merge gate.

**Progress, reconciled 2026-12-03.** MGT-001 is implemented (`7c3abc0`, `b6b9842`) and merged to
`revamp` at `d19f237`. `main` is still v1.3.0: none of the defects below are fixed on the released
branch yet.

**Namespace warning for the executor.** Commits `a3d05a9`, `7ef3aa3`, `d683454` and `6ff2287` on
`work/mgt-chunk1` cite `MGT-021`…`MGT-025` but implement the *DeepSeek* tasks of those numbers
(README correction, `.gitattributes`, NYSE calendar, no directory creation, NULL levels), not the
tasks numbered the same here. In this document `MGT-021` is the rule-based NYSE calendar under
Chunk E and `MGT-024` is golden-day fixtures under Chunk F. Treat those four commits as `DS-021`…
`DS-025`; do not count them as progress on Chunk E/F.

### Chunk A — baseline and measurement (ship first)

**MGT-001 — `cmd/mgt-audit`, a read-only data audit.** Size M.
- **Inputs:** `--data <dir>` (the folder containing `Tickers *`), `--ticker SPX,ES_SPX` (default: all), `--from/--to` dates, `--out report.md|.csv`.
- **Opening files:** every file via `sql.Open("sqlite", "file:"+path+"?immutable=1")`.
- **Per file and day, report:**
  - row count, rows per ET hour, and max gap inside 09:30–16:00 ET;
  - rows outside `[open, close]` of the folder date (the folder date comes from its name; DST through `utils.MarketOpenCloseTimes`);
  - rows where every value column is NULL;
  - rows with `zero_gamma = 0`, and with any `major_* = 0`;
  - NULL counts of `spot`, `zero_gamma`, `major_call_gamma`, `major_put_gamma`;
  - for `*.profiles.db`: rows per endpoint in `endpoint_profile` and `endpoint_profile_fill`, and min/max timestamps;
  - folders with no `*.db`.
- **Summary section:** totals per ticker, and the list of days with warnings.
- **Acceptance:** run on the real data folder, it reproduces for SPX:
  - 173 days and 1,461,094 rows;
  - 44 days and 14,231 RTH rows with `zero_gamma=0`;
  - 20 days with rows outside the session, including the four §2.3-L cases;
  - `Tickers 11.27.2025` and `12.25.2025` listed as having no db.
- It must not change any file. Proof: record the mtimes of the target folder before and after; they are identical.

**MGT-002 — Commit the benchmark harness.** Size S.
- Move Appendix A into `internal/database/bench_test.go`, gated on `MGT_BENCH_DIR`. Add `task bench` to the Taskfile.
- **Acceptance:** with `MGT_BENCH_DIR` pointing at a folder holding a copy of `Tickers 12.02.2026/{SPX,ES_SPX}*`, it prints the same rows as §3.1 and §3.2, within ±50 %. Without the variable, `go test ./...` time is unchanged.

**MGT-003 — Ingest counters.** Size S.
- Add `type IngestStats struct{ Accepted, RejectedStale, RejectedOutOfSession, RejectedNoTimestamp, PlaceholderZero, OwnerMissing map[string]int64 }`, keyed per ticker. Count in the coordinator. Expose it through an `App.IngestStats()` binding. Log one summary line per minute when non-zero.
- **Acceptance:** unit test drives each counter. Regenerate the bindings (`wails3 generate bindings`).

### Chunk B — stop new data being wrong

**MGT-004 — Level placeholder → NULL at ingest.** Size S.
- Add `var levelFields = map[string]bool{"zero_gamma":true,"major_pos_vol":true,"major_neg_vol":true,"major_pos_oi":true,"major_neg_oi":true,"major_long_gamma":true,"major_short_gamma":true,"major_positive":true,"major_negative":true,"major_call_gamma":true,"major_put_gamma":true}` in `internal/database`.
- In `splitCollectedFields` (`writer.go:873`), a level field equal to 0 is dropped (the column stays NULL), and `PlaceholderZero` is incremented. `sum_gex_*`, `delta_risk_reversal`, `min_dte` and the like keep real zeros.
- Rewrite `TestLoadTickerDataKeepsStoredZeroGamma` and the level part of `TestSplitKeepsNumericZero` to assert NULL.
- **Acceptance:** tests pass. A row written with `zero_gamma: 0, spot: 7400` has NULL `zero_gamma`.

**MGT-005 — Majors fill never writes 0.** Size S.
- In `majorLevelsFromSamples` (`app_majors_store.go:39-60`), a missing side is not written. Change `database.MajorLevel` to carry `Call, Put *float64` (or a NaN sentinel) so that `FillMajorLevels` writes only the present side.
- **Acceptance:** test where the feed has only `major_put_gamma` → the call column stays NULL and a later sample can fill it.

**MGT-006 — Session and age gate.** Size S.
- In `ProcessCompletedTickerData` (`data_collection.go:489`), reject a sample (count it, write nothing) when either:
  - the vendor timestamp is outside `[open−60, close+60]` of `utils.GetMarketDate()` for a live poll; or
  - `fetchTime − vendorTs > MaxSampleAge` (a new setting `MaxSampleAgeSeconds`, default 120).
- Recovery passes are exempt; they carry their own date.
- **Acceptance:** a test with a 07:59 ET vendor timestamp fetched at 09:30 ET is rejected and counted under `RejectedOutOfSession`. A 09:30:05 sample fetched at 09:30:06 is accepted.

**MGT-007 — No timestamp → drop.** Size S.
- `data_collection.go:491-502`: if there is no vendor timestamp, return without writing and increment `RejectedNoTimestamp`.
- **Acceptance:** unit test.

**MGT-008 — Strict scalar ownership.** Size S.
- In `keepChartScalar` (`data_collection.go:350`), accept a field only from endpoints listed as owners for the account's tiers. Concretely: when the account has `classic`, only `classic_zero` may write the 0-DTE classic fields and `state_*` may not; when it does not, `state_zero` may. `gamma_zero` alone owns `major_long_gamma` and the other gamma fields; `orderflow` is allowed only when neither State nor Classic is present.
- If the owner is missing in a poll, leave the column NULL and increment `OwnerMissing[field]`.
- Pass the account's tiers in through the coordinator constructor.
- **Acceptance:** table test with each tier combination, and with the owner failed and the fallback present.

**MGT-009 — Per-endpoint vendor timestamp kept.** Size M.
- In `aggregateResults` (`data_collection.go:376`), record `endpointTS[endpoint] = unixSeconds(result.timestamp)`. Pass it in the `profiles` map as `{"_ts": ts, …payload}`, or as a parallel map on `PendingWrite` (preferred: add `EndpointTS map[string]float64` to `PendingWrite`).
- In `flushProfiles`, store each ladder at its own endpoint timestamp, falling back to the row timestamp if missing.
- **Acceptance:** a test with two endpoints 120 s apart writes `endpoint_profile` rows at the two different timestamps.

**MGT-010 — `endpoint_seen` table.** Size S.
- In `T.profiles.db`, create `endpoint_seen(endpoint TEXT PRIMARY KEY, vendor_ts REAL NOT NULL, fetched_at REAL NOT NULL) WITHOUT ROWID`.
- Upsert it on every flush for every endpoint present in the batch, **including skipped (unchanged) ladders**.
- **Acceptance:** after writing 3 identical ladders 5 s apart, `endpoint_profile` has 1 row and `endpoint_seen.vendor_ts` is the third timestamp.

### Chunk C — stop old data being shown wrongly

**MGT-011 — Read-time placeholder masking.** Size S.
- Add `func levelValue(field string, v float64) float64` in `internal/database`. It returns NaN when `levelFields[field] && v == 0`.
- Apply it in:
  - `LoadChartData` (`loader.go:224-231`);
  - `LoadTickerData`: a 0 is treated like NULL, and the fallback is changed by MGT-013;
  - `attachChartLevels` (`loader.go:997-1000`);
  - `LoadProfile`'s legacy path.
- **Acceptance:** on a copy of 2026-11-18 SPX, `LoadChartData` returns NaN for `zero_gamma` for every row in 09:30–09:59.

**MGT-012 — Remove `forwardFillZeros` for level series.** Size S.
- In `chart-main.js:974-988, 1042, 1488`, stop forward-filling. NaN/null values become lightweight-charts whitespace points (`{time}` with no value), so the line breaks. `movingAverage` must skip nulls without carrying the last value across them: reset the window when the gap is longer than 60 s.
- **Acceptance:** manual check on 2026-11-18 SPX. The zero-gamma line starts after 09:59 and does not touch 0, and the price axis does not include 0. Plus the node test from MGT-025.

**MGT-013 — Main window shows age, not a silent fallback.** Size M.
- `LoadTickerData` returns `timestamp` for the newest row and, for each field, `{value, ts}`. The fallback query (`loader.go:487-505`) also returns its row timestamp.
- `frontend/main.js` shows the value with an age suffix when older than 3 × the ticker's interval, greys it out, and shows "—" for NULL with no fallback older than 15 min.
- **Acceptance:** binding unit test. Screenshot in `docs/screenshots/` showing a stale cell.

**MGT-014 — Time-based level average.** Size S.
- Replace `movingAverage(values, 300, …)` with `movingAverageSeconds(times, values, 300, …)`: a sliding window over the timestamps.
- **Acceptance:** node test (MGT-025) — a 1 Hz series and the same series decimated to 0.5 Hz give averages within 1e-9 at shared timestamps, for constant input, and within tolerance for a ramp.

**MGT-015 — Bad date → error.** Size S.
- `GetChartData`, `GetTickerData` and `GetProfile` (`app_data.go:28-39, 73-81`) return `fmt.Errorf("invalid date %q", dateStr)` instead of falling back. An empty string still means today.
- **Acceptance:** unit test. The frontend shows the error in its status line.

### Chunk D — freshness and provenance

**MGT-016 — Per-layer profile age.** Size M. Depends on MGT-010.
- `ProfileSnapshot` gains `LayerTS map[string]float64` (the timestamp of the row served) and `LayerSeen map[string]float64` (from `endpoint_seen`).
- `profile.js` greys a layer whose `at − LayerSeen > 2×ProfileSampleSeconds + pollInterval`, and labels it with its age.
- **Acceptance:** fixture where `gamma_zero` stops at 10:02 while the others continue. At 10:30 the gamma layer is greyed and labelled "28m".

**MGT-017 — Bounded lookback dots.** Size S.
- In `profileWithPriors` (`loader.go:824-866`), accept a prior row only if `target − priorTS ≤ offset/2`. Otherwise stop adding priors for that strike set.
- **Acceptance:** test with a 1-hour gap — no 5-minute dot is produced.

**MGT-018 — Row source column.** Size S.
- Add a `src INTEGER` column to `ticker_data` (0 live, 1 intraday, 2 eod). The writer sets 0; `backfill_writer.go` sets 1 or 2.
- The audit tool (MGT-001) reports counts by source. `LoadChartData` returns `src`, and the chart's crosshair shows "recovered" for src > 0.
- **Acceptance:** tests in `internal/backfill` assert the source.

**MGT-019 — Write-failure surfacing.** Size S.
- Replace the `go func(){ WriteDataEntry }` in `data_collection.go:525` with a bounded per-ticker channel (capacity 64) drained by one goroutine per ticker. Track `lastCommitted[ticker]` and `writeErrors[ticker]` in `DataWriter`. Expose both through `App.WriterHealth()`. The main header shows a red chip when any ticker has `now − lastCommitted > 10 s` during market hours.
- **Acceptance:** test with `failNextProfileFlush`, plus an injected chart-write failure — the counter increments and `lastCommitted` does not advance.

**MGT-020 — Delta-chain miss is an error.** Size S.
- `profileAtLive` (`profile_store.go:273-288`): when `limit >= maxScanRows && !found`, return `fmt.Errorf("profile %s: no keyframe within %d rows before %v", …)`.
- **Acceptance:** unit test.

### Chunk E — calendar and paths

**MGT-021 — Rule-based NYSE calendar.** Size S.
- Replace the maps in `market_hours.go:194-236` with a function computing:
  - New Year's Day (no Friday observance when Jan 1 is a Saturday);
  - MLK Day (3rd Monday of January) and Presidents' Day (3rd Monday of February);
  - Good Friday (Easter −2, using the anonymous Gregorian algorithm);
  - Memorial Day (last Monday of May);
  - Juneteenth (from 2022) and Independence Day, with the Saturday→Friday and Sunday→Monday observance rule;
  - Labor Day (1st Monday of September), Thanksgiving (4th Thursday of November), Christmas (same observance rule);
  - early closes at 13:00: the day after Thanksgiving; Dec 24 when it is a weekday and Dec 25 is not a Monday; Jul 3 when it is a weekday and Jul 4 is not a Monday.
- Keep an override map for special closures. Log a warning when the date is outside 2025–2035.
- **Acceptance:** a table test containing every 2025–2028 date in the old map, plus 2025-11-27, 2025-12-25 and 2025-11-28 (early close). All existing tests pass.

**MGT-022 — Loader never creates folders.** Size S.
- Split `DBPath` (`paths.go:118`) into `DBPathFor(dataDir, ticker, date) string` (pure) and `EnsureDayDir(path) error`. The writer calls both; the loader and backfill readers call only the first.
- **Acceptance:** test — `LoadChartData` on 2030-01-02 leaves no new directory.

**MGT-023 — Date list only offers days with data.** Size S.
- `GetAvailableDates` includes a folder only if it has at least one `*.db` larger than 0 bytes.
- **Acceptance:** test with an empty folder and a folder holding only `-shm`/`-wal` files — neither is listed.

### Chunk F — regression net

**MGT-024 — Golden-day fixtures.** Size M.
- Build a fixture extractor: `cmd/mgt-audit --extract`, or a separate script under `internal/database/testdata/make_fixtures.go` behind a build tag. It reads `immutable=1` and writes small SQLite files into `internal/database/testdata/`:
  - (a) SPX 2026-11-18, 09:30–10:30 ET, chart rows only;
  - (b) ES_SPX 2026-12-02, 15:50–16:00 plus the 07:59 next-day row, chart rows and live profile rows for `classic_zero` and `gamma_zero`.
- Each fixture is ≤ 2 MB.
- Tests:
  - (a) after MGT-011, `zero_gamma` is NaN for 09:30–09:59 and finite for ≥ 99 % of 10:00–10:30;
  - (b) the audit flags the 07:59 row, and `LoadProfile` at 15:59:59 returns 2 layers whose age is ≤ 10 s.
- **Acceptance:** `go test ./internal/database/` passes and the fixtures are committed.

**MGT-025 — Frontend transform tests.** Size M.
- Move `forwardFillZeros` (deleted by MGT-012), `movingAverage`/`movingAverageSeconds` and the point builder of `levelHistoryPoints` into `frontend/js/shared/levels.js` as a UMD/IIFE that attaches to `window` and also `module.exports`. Write `frontend/js/shared/levels.test.js` for `node --test`. Add a CI step `node --test frontend/js/shared/`.
- **Acceptance:** CI green. At least 8 cases, including null gaps, a time-based window, and an all-null series.

**MGT-026 — Release checklist.** Size S.
- Add a `docs/RELEASE.md` checklist and a `task release-check` target that runs: `go build ./...`, `go vet ./...`, `go test ./...`, `gofmt -l .` (must be empty), and `mgt-audit` on the newest 5 days of the configured data folder, with zero warnings for days after the release that introduced chunk B.
- **Acceptance:** the task exists and passes on a clean tree.

### Chunk G — futures specifics

**MGT-027 — Probe for a contract field.** Size S.
- Extend `cmd/quote-probe` to dump the full JSON keys of `classic_zero` for `ES_SPX` and `NQ_NDX`. Record in `docs/` whether a contract, expiry or basis field exists. The answer is UNVERIFIED today.
- **Acceptance:** a doc section with the key list and the date it was captured.

**MGT-028 — Basis and roll flag.** Size M. Depends on MGT-027.
- If the vendor exposes a contract, store it in a `contract TEXT` column. Otherwise, when both `ES_SPX` and `SPX` (or `NQ_NDX` and `NDX`) are enabled, `mgt-audit` computes the daily mean basis and flags days where it moves more than 5 points from the previous day as `possible_roll`.
- **Acceptance:** the audit lists the 12.01 and 12.02 basis (10.30, 10.87). A synthetic fixture with a 25-point step is flagged.

**MGT-029 — "RTH only" label.** Size S.
- The chart header pill for futures tickers (`ES_SPX`, `NQ_NDX`, or any `*_*` ticker) shows "RTH 09:30–16:00 ET". README says futures are collected for the cash session only.
- **Acceptance:** screenshot.

### Chunk H — speed and hygiene

**MGT-030 — Replay cache.** Size M.
- In `DataLoader`, keep an LRU (size 32) of `(profilePath, endpoint) → {ts, chainRows, rebuilt}`. A `LoadProfile` at `at` that is ≥ the cached ts and within the same keyframe applies only the newer deltas. Prior lookups (`profileWithPriors`) reuse the cache.
- **Acceptance:** Appendix A benchmark on ES_SPX 12.02 — 2-layer replay ≤ 5 ms average, all layers ≤ 40 ms average. Output is byte-identical to the uncached path for 200 sampled timestamps (test).

**MGT-031 — gzip writer pooling.** Size S.
- Use `sync.Pool` for `*gzip.Writer` and `*bytes.Buffer` in `gzipJSON` (`writer.go:967`).
- **Acceptance:** the write benchmark's allocation per ticker-second drops ≥ 5×, and all tests pass.

**MGT-032 — `.gitattributes`.** Size S.
- Add `*.go text eol=lf`, `*.js text eol=lf` and `*.md text eol=lf`.
- **Acceptance:** after `git add --renormalize .`, `gofmt -l .` is empty on Windows.

**MGT-033 — Documentation corrections.** Size S.
- Fix each row of §2.5:
  - remove or implement the `bindings_test.go` claim (pairs with MGT-036);
  - state the calendar range;
  - correct the `loader.go:481` and `app_majors_store.go:18` comments.
- Add a "Data size" section to the README: about 4 GB/day at 59 tickers.
- **Acceptance:** review.

**MGT-034 — Remove the dead `net` series.** Size S.
- `chart-main.js:1239,1262,1471`.
- **Acceptance:** grep shows no `'net'` in the series lists; the chart still loads.

**MGT-035 — API budget guard. DROPPED by the owner, 2026-12-03.** A per-hour request cap is something nobody would set or use; it was insurance against a bug already fixed by MGT-006/007 (session and age gate) and MGT-010 (`endpoint_seen`). Not implemented, not queued. If request runaway returns, the counter in MGT-003 reports it without needing a cap.
- Add a setting `MaxRequestsPerHour` (0 = off). When the projected hourly rate (already computed in `client.go:usageLogger`) exceeds it, the scheduler doubles the interval of non-charted tickers and shows a header warning.
- **Acceptance:** unit test on the scheduler interval.

**MGT-036 — Bindings drift test.** Size S.
- Add `internal/app/bindings_test.go`. It reflects over the exported `*App` methods and asserts each one has a function in `frontend/bindings/**/app.js` with the same name. This needs no `wails3` in CI.
- **Acceptance:** the test fails when a method is renamed without regenerating the bindings.

Chunk dependencies:
- A → B → C → D.
- E and H can run in parallel with C and D.
- F needs B and C.
- G needs A (MGT-001).

---

## Appendix A — measurement harness used for §3

It was placed in a scratch copy of the repo (`git archive HEAD | tar -x`) as `internal/database/zz_bench_test.go` and `zz_write_test.go`. It was run with:

```
MGT_BENCH_DIR=<dir containing "Tickers 12.02.2026/{SPX,ES_SPX}{.db,.profiles.db}" copies> \
  go test ./internal/database/ -run 'TestZZMeasure|TestZZWrite' -v -count=1 -timeout 20m
```

Read harness (abridged; this is the logic MGT-002 should commit):

```go
s := &config.Settings{DataDirectory: dir + "/Tickers"}
dl := NewDataLoader(s, func(string, string) {})
date := time.Date(2026, 12, 2, 0, 0, 0, 0, utils.GetMarketTimezone())
for _, tk := range []string{"SPX", "ES_SPX"} {
    d, _ := dl.LoadChartData(tk, date, 30000, nil)          // full load, timed, heap delta
    since := d["timestamp"][len(d["timestamp"])-1] - 2
    dl.LoadChartData(tk, date, 30000, &since)               // incremental, ×50
    dl.LoadProfile(tk, date, nil, nil)                      // newest, all layers
    for i := 0; i < len(ts); i += len(ts)/200 {             // replay, 2 layers
        dl.LoadProfile(tk, date, &ts[i], []string{"classic_zero", "gamma_zero"}) }
    for i := 0; i < len(ts); i += len(ts)/50 {              // replay, all layers
        dl.LoadProfile(tk, date, &ts[i], nil) }
    dl.LoadTickerData(tk, date)
}
```

Write harness: 120 real ES_SPX ladder snapshots taken 7 s apart (`LoadProfile` at `ts[3000] + 7i`). For 1, 8 and 30 tickers, call `WriteDataEntry(tk, base+i, {spot, zero_gamma, major_pos_vol, profiles: snaps[i]}, tk=="ES_SPX")` for i in 0..119, then `FlushAllTickers()`. The settings are `CollectAllEndpoints: true` and `ProfileSampleSeconds` of 5 and 1. Record wall time, `TotalAlloc` delta and bytes on disk.

Data scans (read-only):

```
# per-day SPX/ES_SPX summary (bash + sqlite3, immutable)
sqlite3 "file:$f?immutable=1" "select count(*), sum(zero_gamma=0), sum(spot is null or spot=0), sum(major_call_gamma is null), ..."
# DST-correct session checks: Python with a hand-written US/Eastern tzinfo
# (no tzdata on this machine). Output columns: day|rows|first ET|last ET|rows outside session|zg0 total|zg0 in RTH|zero_gamma jumps >1% of spot within 5 s
```

The zero-gamma jump count (3,560 jumps of more than 1 % of spot within 5 s, on 64 of 173 SPX days; worst day 2026-05-08 with 462) was recorded but not classified. Whether these are vendor behaviour or artefacts is UNMEASURED. Check: compare against the vendor UI for 2026-05-08.
