# Changelog

## 2026-12-17 - v1.4.0

The revamp rewrites the read path, the ingest path and the recovery path around
one rule: a number on screen must carry its own age and provenance, and no
missing value may be fabricated into a plausible one. It upgrades a v1.3.0 data
directory in place; existing rows are never rewritten or deleted on launch.

### Audit and truth (Chunk A)

- `cmd/mgt-audit` is a read-only archive audit: chart-row counts, out-of-session
  and cross-date rows, delta-chain keyframes, fill rows and per-endpoint timings,
  emitted as JSON for the release checklist.
- `cmd/dbcheck` audits a data directory without touching it.
- The NYSE calendar is rule-based across 2025–2035 (with explicit tables
  covering 2020–2030) instead of a hand-written 2026–2028 table, so a past
  holiday is not offered as a trading day.

### Ingest gate (Chunk B)

- A level that arrives as 0 is stored as NULL, and the majors fill never writes
  a placeholder 0, so "no level" and "the level is zero" are different things.
- Samples carry their endpoint's own vendor time; a scalar may not borrow a
  sibling's timestamp, and a payload without a timestamp is dropped.
- The session-and-age gate rejects samples outside the ET session and samples
  more than 120 s behind the local clock, and counts why.
- `endpoint_seen` records every endpoint that answered, and the ingest counters
  report accepted/rejected per ticker (`MGT-003`).

### Read-path correctness (Chunk C)

- Stored placeholder zeros are masked to NULL at read time, level averages are
  time-based, and the main window shows a value's age instead of a silent
  last-known-value fallback.
- A malformed date is an error rather than a read of the wrong day.

### Freshness and provenance (Chunk D)

- Profile layers carry the age of their own endpoint, and lookback dots are
  bounded by real stored history.
- Chart rows record their source, write failures are counted and surfaced, and a
  delta chain that cannot find its keyframe is an error instead of a blank layer.

### Calendar and paths (Chunk E)

- The loader never creates a day folder, and the date list only offers days that
  hold data.

### Regression net and speed (Chunks F–H)

- Golden-day fixtures, frontend transform tests and the release checklist pin
  the read path.
- A replay cache, gzip writer pooling and a bindings-drift test keep the hot
  path fast and the committed bindings honest.
- The futures basis/roll probe, the "RTH only" label and the removal of the Net
  chart line complete the chart contract.

### Fixes found by the revamp review (D1–D7)

- **D1** writer health reported success when nothing had been written; the
  per-ticker commit time and error count are now real.
- **D2** one fresh endpoint no longer makes a stale endpoint look current; a
  scalar's age comes from its owner endpoint.
- **D3** an endpoint with no timestamp may not borrow another's time.
- **D4** a stale replay cache can no longer answer a scrubbed instant.
- **D5** recovered rows obey the live ownership and placeholder rules.
- **D6** spot ≤ 0 is treated as missing at ingest, in recovery and on read.
- **D7** `majors-backfill` writes the missing-side sentinel, not 0.

### Audit fixes (A1–A5)

- **A1–A3** audit arithmetic: keyframe counts, `src` exclusion, and head/tail gap
  accounting are correct.
- **A4–A5** the immutable DSN refuses to create a file and does not decode `%xx`
  path escapes.

### Release conditions

- **M2 — health on screen.** A `/api/health` payload carries the server clock,
  session state, writer health and ingest counters; both windows render it as a
  feed chip. A stalled feed or a failing write is red without opening a log, the
  chart greys its spot readout while stalled, and Net greys with its inputs.
- **M3 — the disk floor no longer loses data.** The free-space floor is opt-in
  from Settings and off by default; a positive number of gigabytes holds
  recovery below it. A hold is recorded durably in `recovery-paused.json`,
  surfaced as "Recovery paused: N GB free". The loop keeps running and resumes
  `CatchUp` and the majors catch-up automatically when space returns.
- **Scheduling on Linux.** "Start before the open" and the scheduled headless
  archive run install systemd user timers (weekdays, local clock derived from
  the configured ET time), the Linux counterpart of the Windows scheduled
  tasks. Turning either setting off removes the units. The archive timer is now
  also synced at app startup, not only when settings are saved.
- **Archive reads survive server pauses.** The EOD archive route uses a 60 s
  idle bound instead of the 5 s intraday-stream bound, so large archives no
  longer fail with `archive read failed: context canceled`. A per-request
  idle cancellation while the pass is live is recorded as an attempt instead of
  being mistaken for a cancelled pass.
- **Audit tools read stored ladders.** `dbcheck` and `mgt-audit` decompress
  gzip-framed payloads before deciding whether a chain has a keyframe, and they
  now include revamp's `endpoint_profile_fill2` chains and rows in the audit.
- **Archive recovery is process-safe and disk-backed.** EOD spool files live in
  `data_root/.spool` instead of a RAM-backed system temp, stale files are
  cleaned, and a cross-process lock keeps the GUI and the scheduled headless
  pass from recovering the same ticker-day concurrently. The cached ledger is
  reloaded after the lock is acquired, so one process sees the other's settled
  days instead of re-downloading them.
- **Resumed recoveries record the whole day.** Committed partial ladders are
  carried into the next attempt, the ledger stays visibly unsettled until the
  day settles, and the ladder byte cap counts bytes written by earlier attempts.
  Repeatedly failing ticker-days use a capped exponential retry backoff, so a
  stuck ticker does not download the full archive every fifteen minutes.
- **The headless archive run honors its configured start time.** A run time
  later than 19:00 ET gets a two-hour retry window instead of an already-past
  cutoff; a missed-run catch-up targets the session the server is serving,
  applies the disk floor, fills historical majors through the shared
  `internal/majors` store, and cancels cleanly on SIGTERM/Ctrl+C. Rows recovered
  after a majors fill was recorded clear that stale settlement so their levels
  are picked up.
- **Linux schedules are ET-native.** systemd timers use
  `OnCalendar=... America/New_York`, relative data roots follow the installed
  Linux binary, and scheduled services have a bounded restart policy.
- **The ledger cannot be clobbered by a stale reload.** A reload skips while a
  local mutation is waiting to save, and ledger saves sync their temp file
  before rename. Recovered scalar rows fill NULL columns on conflict instead
  of dropping archive fields. Newly recovered rows invalidate an earlier
  "majors complete" record, so the level fill runs for bars the archive added
  after that record was written.
- **Recovery throughput.** Live profile coverage is loaded in one query per
  ticker instead of one connection per endpoint, the majors catch-up sweeps a
  bounded worker pool, already-normalized ladders skip a second JSON round-trip,
  and recovered-profile reads use endpoint/chain indexes.
- **M1 — rollback is safe.** Recovered ladders are written as tagged chains to
  `endpoint_profile_fill2`, which v1.3.0 does not read; one full ladder per chain
  is mirrored into `endpoint_profile_fill`, so a rollback reads a correct (if
  sparser) ladder and can never serve a delta as a complete profile.
  `trimprofiles` copies both tables.
- **M4 — the untested path is tested.** An intraday fill followed by an EOD fill
  of the same day resolves every recovered instant to the sample its own batch
  wrote; chain tagging keeps the two batches from merging.

### Hardening (audit rounds and v1.4.0 pre-release audit)

- Archive recovery expansion budgets sized for real full-session archives;
  WAL checkpoints scale with the writer lock wait and run over a bounded pool
  off the flush goroutine; archive-run exits nonzero when settings cannot load.
- Scheduled starts accept a mid-session crash restart through a session marker;
  Linux unit definitions and the Windows task definition are refreshed when
  stale; the Windows archive task reports a busy refresh instead of caching it.
- Recovery correctness: transient coverage or ladder-store failures leave the
  day unsettled for retry (intraday gap fills retry the window too); ledger
  saves merge field-level mutations across processes; migration validates and
  verifies from a read-only handle before touching the chart and searches
  timestamped backups; the profile-prior cache keeps multiple snapshots per
  key; the history idle watchdog pauses during visitor writes.
- Pool leases are handle-bound and counted under the pool lock; a failed ping
  never closes a leased handle; Discard blocks Pin; loader scan/iteration error
  paths discard their handle.
- Writer-lock path resolution matches the live app for day folders of any data
  root; trimprofiles maps absolute roots to relative output paths; the ladder
  guard parses JSON-encoded strings and array-shaped profiles.
- Wails upgraded to v3.1.0 (Go 1.26; GTK4/WebKitGTK 6.0 on Linux), fixing the
  repeated native GTK SIGSEGV; CI runs on main/tag pushes, PRs and manual
  dispatch with concurrency cancellation; Windows test portability fixes.
- Windows hardening: command timeouts cancelled, log files opened with
  OPEN_REPARSE_POINT, bounded parallel live majors sync, bounded chart-header
  polling, and single-instance detection before backend construction.

## 2026-11-24 - v1.3.0

### Collection

- Historical major gamma levels are now stored. The major call and put gamma
  lines come from the NinjaTrader majors feed, not from the chain snapshots, and
  were previously only ever held in memory for whichever chart had fetched them.
  They are now written into the day file: during the session for live tickers,
  and by each recovery pass for everything else, including archive-only tickers.
  The feed keeps only a short rolling window, so a session is captured while it
  is still served.
- A day recovered from the archive used to keep those two columns empty for
  good. It now gets them, and `cmd/majors-backfill` recovers what the feed still
  serves for recent days.

### Backfill

- Recovery is ledger-aware. A session that is complete, partially served, or no
  longer available is recorded and not requested again, so a nightly roundup
  asks only for the day that just closed.
- Intraday gap fill now tops up the major levels for every live ticker, not only
  when it recovers rows.
- The nightly archive roundup sweeps the recent sessions after its own pass, so
  a session missed while the app was closed is picked up while the feed still
  serves it.

### Chart

- Auto-follow stays on. Toggling it scrolled the chart, and that scroll was read
  as a manual pan, so the toggle turned itself back off unless the view already
  happened to be in place.

### Storage

- The major levels land only on timestamps that already exist; the fill never
  inserts a row, never rewrites a known level, and is therefore safe to re-run.
- A day is settled once it is complete, partially served (the remainder is
  pre-market rows the feed never carries), or no longer available. Only a failed
  request leaves it open for a retry. A dry run settles nothing.
- `cmd/majors-backfill` runs the same sweep by hand for recent days.

## 2026-11-19 - v1.2.2

### Backfill

- Fix: a trimmed profile copy is left in WAL mode. The loader opens a profile file read-only and then sets `journal_mode=WAL`, which only succeeds when the file is already WAL, so a copy written in the default journal mode made every swapped day unreadable. `trimprofiles` now sets WAL on the copy and fails instead of producing an unopenable file.

## 2026-11-19 - v1.2.1

### Backfill

- Fix: intraday history recovery now calls the versioned `/v2` base URL. The `/hist` routes are only served under `/v2`; the unversioned base answered `401 Unauthorized` for a valid key, so gap-fill silently recovered nothing. Snapshot and end-of-day archive routes are served at both, so the single versioned base covers every endpoint.
- Intraday gap-fill is now enabled by default. It had shipped off because the route looked unavailable without the versioned base; with `/v2` it is part of the subscription, so the during-the-day sweep runs on its own.
- Intraday gap-fill is now configurable in Settings → Data Storage: an enable toggle, the sweep interval, and the minimum gap. The minimum gap defaults to 45 seconds; smaller values recover shorter gaps (more requests), larger values are coarser.
- Fix: `trimprofiles` skips its own output directory while walking for profile databases, so a second run no longer nests `out/out` copies and double-counts them.
- Fix: `trimprofiles --apply` rebuilds a stale destination copy from the source instead of failing on the table the dry run left behind.

## 2026-11-19 - v1.2.0

### Settings window

- Settings move out of the modal that sat inside the main window and into their own resizable window (`/settings.html`) with a sidebar: API, Storage, Tickers, Plots & Colors, General, Profile. The gear button opens it; it re-focuses instead of duplicating when it is already open.
- Plots and colors share one pane. Every series has a color swatch and a `Hide` toggle, laid out in aligned columns that reflow as the window resizes.
- Changes are staged until Save. Save writes through the same backend, broadcasts to the chart windows, and closes the window. Cancel and Escape close it without saving; the footer shows an unsaved-changes dot. Reset to defaults keeps your API keys, tiers, and enabled tickers.
- Fix: subscription tiers and collection mode render from the saved settings every time the window opens instead of appearing unchecked.
- The window reopens on the last pane you used. Enter saves, Escape closes.
- Fix: the intraday gap-fill controls are gone. Only the end-of-day archive recovery pass is exposed, matching the plan that includes `/hist/eod` but not the intraday history route.

### Charts

- Chart header bar: ticker, date, session pill with a countdown to the next open or close, spot with change, the session's API request count, and a Pin button that keeps the window on top.
- Toolbar is grouped into View, Profile, Info, then Reset, Auto-Follow, and Screenshot. Profile layers collapse into a `Layers` menu.
- The series legend is clickable and drives which plots are drawn. The choice is stored with the window.
- The crosshair info box shows per-series values and deltas, resizes with its content, and no longer carries permanent horizontal and vertical scrollbars. It can be pinned so the crosshair does not move it.
- Fix: right-click `Lookback dots` now works when the profile is docked to the side or open in its own window. The setting is written to the chart preferences and broadcast to the profile window.
- Fix: the right-click auto-follow toggle reads the checkbox instead of negating the previous state.
- Fix: opening a chart or profile window twice in quick succession closes the duplicate instead of leaking a second window.

### Main window

- The header shows the live API request count for this session and a backfill status chip that opens the session log when clicked.

### Build

- Windows resource files (`rsrc_windows_amd64.syso`) are generated from `winres/winres.json` so the executable and its shortcuts show the app icon again. Build with `go-winres make`, or `task windows:build` which regenerates the resource first so a fresh clone still gets an icon.
- Version info reads `Market Terminal` 1.2.0.0 with the author and MIT copyright filled in, instead of blank fields.
- Regenerated the Wails bindings so the new window methods are callable; the committed bindings had drifted from the Go settings struct.
- Removed the old in-window settings modal and its dead code from `main.js`, and the superseded `frontend/mock`. Ticker priority values are normalized to `high`/`medium`/`low`.
- Removed the hardcoded ticker fallback from `settings.js` so the ticker list has one source of truth (`/api/tickers`).
- Tidied generated clutter (`bin/`, unused icon PNGs) and ignored `trimmed-out/`.
- Added 13 tickers the API now serves but the app did not know: `BOIL`, `DDOG`, `DIA`, `NVO`, `ORCL`, `PL`, `RDDT`, `SHOP`, `SNDK`, `SPCX`, `UBER`, `UNG`, `ZS`. Verified they return live data.

### Docs and repository

- One `README.md` replaces `SETUP.md` and `QUICK_START.md`, which still described `go mod init` and `cd GO`.
- Added the MIT `LICENSE`; `DISCLAIMER.md` no longer claims "all rights reserved".
- Dropped the unused `package.json`.
- `gofmt` is now clean and CI checks it; CI also builds for Windows.


## 2026-11-18

Existing days are read exactly as they were written. Nothing on disk is rewritten or re-encoded.

### Storage

- Option ladders now store one full copy every 40 samples instead of every sample, and the deltas omit the lookback priors the reader can rebuild. On a recorded SPY session that is 681 bytes per row instead of 784.
- Ladder samples default to one every 5 seconds. The 0/1/90 DTE ladders change slowly and the chart row keeps the poll cadence, so the displayed levels are unaffected. `ProfileSampleSeconds` in Settings sets it back to 1 if you want the old density.
- The stored ladder and the format marker are versioned. A ladder written in the older shape is never diffed against a newer one, so a day cannot mix two layouts.
- Lookback priors are rebuilt when the profile is read, from samples already on disk at 60, 300, 600, 900, and 1800 seconds back (300, 900, and 1800 for greek layers). Old days show the same dots they showed before.
- Chart rows are written in one prepared statement per column set instead of one per row.
- After the last write of a session the file is optimized and its WAL is truncated. Folders older than `DataRetentionDays` are pruned at startup.

### Recovering missing history

- The `/hist` and `/hist/eod` endpoints are used to fill gaps that polling missed. Recovered rows go into their own table in the profile file, so a fill can never alter the live ladder chain.
- A ticker whose requests failed is retried later. A ticker recovered once is skipped on the next pass.
- The fill runs when the app closes after the market close, and the archive pass runs on startup for the previous session plus at 17:15 ET. Both run on Classic, State, or Orderflow access, without a quant key.

### Correctness

- A profile sample is no longer dropped when the chart window reads the same file while it is written. The write transaction took the lock after reading, which SQLite rejects at once instead of waiting; whole charm ladders were lost this way.
- Reading a ladder that has more deltas than expected now widens its search until it finds the full base instead of failing with "missing its full ladder". Older files with gaps from the lost writes open normally again.
- Rate limiting is tracked per endpoint, so a gap in polling scales with the number of tickers rather than the number of endpoints.
- A 5xx answer or a truncated JSON body is retried with backoff.
- State-only and Orderflow-only access still fill spot and the major chart levels.
- Chart levels use the newest row at or before the requested time instead of reporting empty.
- Ninja historical majors are cached for 60 seconds instead of requested on every chart poll.
- Greek and State profile layers are disabled in the window when the key cannot serve them, instead of polling into 403s.

## 2026-10-21

This build is meant to be left running through a normal session.

### Session clock

- A chart or profile opened on Today follows the trading day. After the 8:30 AM ET rollover it moves to the new session instead of staying on yesterday.
- The 8:30 rollover still saves the previous day. It does not start a round of API calls while the market is closed.
- NYSE holidays for 2026 through 2028 are treated as closed, and a holiday uses the previous trading day, so the app does not open an empty session folder or poll until 4:00 PM. A 1:00 PM early close is still a session and is collected through 1:00 PM ET instead of 4:00 PM.
- A custom poll interval shows up on the main window. ES and NQ set to 1 second update about that often, instead of the last-update time jumping forward every few seconds.
- If Gexbot answers with a rate limit, the rest of that request wave stops. Later polls wait out the backoff.

### Charts and profiles

- A profile can sit beside a chart or open in its own window. Layers are Classic, State, Gamma, Delta, Vanna, and Charm, for 0 DTE, 1 DTE, and 90 DTE.
- Those layer checkboxes belong to the window. Turning Classic on in one chart or profile does not change the others. The checkboxes in Settings still choose which ladders are collected.
- Average or Scatter, DTE, price ticks, lookback dots, and the profile side and width stay with that window too. Settings still sets the default for a window that has not chosen its own.
- Option ladders are stored in a file next to the chart database. If that write fails, the same sample is tried again. The chart row is kept.
- A new sample that reuses the last chart timestamp replaces that point. It no longer stays invisible until the chart is reloaded.
- The main table ignores a slow poll that finishes after a newer one, so an older quote cannot paint over a fresh row.

### Settings and the API key

- The API key stays in `%AppData%\market-terminal\config.yaml`. The window, the saved page data, and other windows are told only whether a key is set.
- That config file is readable by your Windows account only.
- A settings change that does not save shows an error in the status line. Closing the window sends a change that was still waiting to be saved.
- The first-run wizard opens on the API key field. Tab stays inside the wizard and inside Settings.

### Log

- The Log button opens the current session log. File logging still has to be on in Settings.
