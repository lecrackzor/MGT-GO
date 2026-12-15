# Audit loop — 2026-12-14

Scope: recovery, ledger, archive scheduling, Linux/Windows platform paths, and
the audit tools. The loop was: read/measure → fix the smallest complete change →
run the narrow check → run the full gate and real archive entry point.
Verification is read-only except for the explicit majors-state repair recorded
below (the pre-repair ledger was backed up before that repair) and checkpointing
27 nonempty legacy WAL sidecars into their databases (standard SQLite merge; no
rows were deleted or rewritten by hand).

## Fixes in this loop

- **Archive spool is disk-backed.** EOD archive temp files use
  `data_root/.spool`, not the system temp directory (which is tmpfs on this
  Linux host). Stale files older than six hours are removed; the 10-minute
  request bound means an active download cannot be selected.
- **Cross-process recovery lock.** `eod-recovery.lock` beside `eod-state.json`
  serializes archive recovery and the majors sweep across the GUI and scheduled
  `--archive-run`. The ledger is reloaded after the lock, so a second process
  sees settled days instead of re-downloading them.
- **Resumed recovery accounting.** Committed partial ladders are carried into a
  retry, the ledger stays visibly unsettled while a day is pending, and the
  per-day ladder cap counts bytes written by earlier attempts. The fill session
  reports only committed rows on failure, not the rolled-back tail.
- **Startup catch-up uses the publication window.** `CatchUp` no longer treats
  17:00 as published when `EODBackfillTime` is later; it uses the same
  `archiveSessionServedAt` window as the periodic retry.
- **Headless archive deadline follows the configured run time.** A start after
  19:00 ET gets a two-hour retry window instead of an already-past cutoff.
- **Repeated-failure backoff.** A ticker-day already attempted three times is
  deferred locally with a capped exponential backoff instead of re-downloading
  the full archive every fifteen minutes. The publication window is unchanged.
- **Recovery reports split attempted/recovered/failed/deferred/busy.**
  The header shows `Backfill: waiting` when the current pass only deferred
  ticker-days, rather than claiming the pass recovered them.
- **Linux scheduled services retry a crash.** Both user services carry
  `Restart=on-failure` / `RestartSec=15s`; systemd's start limit still stops a
  crash loop.
- **Audit tools.** `dbcheck` and `mgt-audit` decompress gzip-framed ladders
  before keyframe checks and audit `endpoint_profile_fill2` as well;
  `dbcheck` now uses the market-date rollover and immutable read DSN.
- **Linux scheduling is ET-native.** Scheduled unit files use
  `OnCalendar=... America/New_York`, so DST and non-US local zones cannot shift
  the weekday/hour; relative data roots resolve beside the installed Linux
  binary; services have a bounded restart policy.
- **Headless archive targets the served session.** A persistent catch-up run no
  longer treats today's unpublished export as its target after 08:30; it uses
  the same `archiveSessionServedAt` window as the GUI, applies the disk floor,
  fills historical majors through the shared `internal/majors` store, and
  responds to SIGTERM/Ctrl+C. Newly written archive/intraday bars clear an
  earlier majors-complete record so their levels are actually filled.
- **UI/report consistency.** Busy/deferred/no-op passes now show meaningful
  chips; incomplete badges reload cross-process ledger state and reject malformed
  payloads; Settings cannot crash on a ticker-list error; time fields are
  validated; `/api/settings` is no-store; the main window seeds and refreshes
  its settings cache; no-ticker installs still initialize dates/header polling.
- **Shutdown ordering.** Backfill and major-sync goroutines are registered,
  cancelled and waited before the writer/API handles close; the pre-quit gap
  fill participates in the same shutdown group.
- **Scheduled-start and Windows task cleanup.** A persistent pre-open task
  launched after the open now exits instead of opening the full terminal;
  Windows task deletion checks task existence by exit status instead of
  localized English text. Profile windows replace an existing window when the
  requested date differs.
- **Corrupt fill chains self-heal to the legacy mirror.** A bad tagged chain
  falls back to the full-ladder mirror before returning an error; it is no
  longer silently ignored while serving stale live data.
- **Throughput work.** One live-profile query per ticker instead of one
  connection per endpoint; bounded parallel majors sweep; already-normalized
  ladders skip a second JSON round-trip; fill2 endpoint/timestamp and legacy
  endpoint indexes; recovery scalar writes fill NULL columns instead of
  dropping archive fields on conflict; long scalar/ladder writes pin their pool
  handles; intraday ladders are written before scalars so a failed scalar write
  leaves a retryable chart gap; the intraday cap starts from existing day bytes.
- **AO worker audit loop (database/recovery).** Two independent AO worker
  audits were run against the current tree and their findings fixed:
  - legacy profile migration now creates and checkpoints a WAL-mode file (the
    read-only loader could not open a DELETE-mode migrated file) and recovers a
    verified `.migrating` orphan after an interrupted migration;
  - the cached profile path propagates corrupt fill-chain errors instead of
    serving stale live data, and its freshness fingerprint uses
    `PRAGMA data_version` plus row/byte totals so same-timestamp rewrites are
    noticed;
  - `DataWriter.Close` stops queue intake, drains queue workers and async
    flushes, then performs the final flush and pool close; `WriteBackfillScalars`
    no longer counts no-op COALESCE conflicts as recovered rows;
  - fill-session setup errors release the pool pin (previously leaked), and
    `FillMajorLevels` pins its handle across a full-session update;
  - major-level placeholder `0` is treated as missing for refill, matching the
    read-side LevelField mask, so legacy fabricated zeros can be repaired while
    the feed still serves them;
  - `TrimProfileFile` preserves `endpoint_seen`, recreates the fill/fill2
    indexes, and checks `rows.Err()` in every copy loop;
  - `endpoint_seen.vendor_ts` is monotonic and takes the batch maximum; write
    dedup merges earlier `EndpointTS` maps; fill byte-cap checks include the
    legacy mirror payload;
  - failed ledger saves now merge the pending per-record mutations over the
    disk snapshot on reload and persist the merged ledger instead of leaving
    `dirty` stuck forever; retries no longer clear `pending` progress;
  - a panic after a committed fill checkpoint records committed progress and an
    attempt in the ledger; `majors.Store` reports pending rows when the feed
    returns zero samples; `covered()` recognizes an exact live timestamp;
    dropped queue entries increment `Report.Tickers`; audit tools share the
    ingest 60 s clock-skew window and embed `time/tzdata`.
- **AO worker audit loop (platform/UI).** Fixes from the platform/UI worker:
  - Profile windows resolve the empty "today" date to the current market date
    before comparing/storing, so Today↔historical switches replace the window;
  - the headless archive computes its retry deadline from the actual start,
    preserving a two-hour window for weekend catch-ups and late same-evening
    starts (clamped to the archive retry window);
  - all startup, market-close, enable-backfill and major-sync goroutines are in
    the shutdown wait group; `recoveryAllowed()` is a pure disk probe so it no
    longer consumes the gate's one-shot resume transition; `CatchUp` records the
    15-minute pass throttle;
  - the majors cache does not set the 10-minute negative flag on transient
    failures and backs off 15 s between retries; only explicit 400/404 responses
    mark a ticker unavailable;
  - Windows scheduled tasks derive local weekdays from ET weekdays and register
    the local clock variants for ET/local DST offset pairs; the pre-open window
    gate rejects early/late variants, and Windows tasks carry
    `RestartOnFailure` (`PT1M`, 3 attempts);
  - frontend: Settings renders and preserves `TickerOrder`, syncs order via
    broadcast, skips the error-placeholder row in search/bulk actions and marks
    drag reorders dirty; the ticker update path null-guards rebuilt cells;
    malformed incomplete-badge entries are rejected; level averages skip
    non-finite timestamps and restart warm-up after a gap; `/api/market-hours-local`
    is no-store.
- **Second AO audit round (three workers: recovery/DB, platform/UI, broad).**
  The second pass audited the fixes from the first round and the untouched
  scheduler/coordinator/loader/chart paths. Additional fixes:
  - profile replay cache now keys coverage to the pooled `*sql.DB` handle (so a
    reopened connection's fresh `PRAGMA data_version` cannot match an old
    entry) and captures `data_version` before the ladder read and verifies it
    after the coverage read so a concurrent commit cannot poison the cached
    body; same-length rewrites after a handle reopen are covered;
  - `stateStore.save` merges unsaved per-record mutations over the latest disk
    snapshot before writing, `save` epoch prevents a stale `reload` from
    replacing newer memory, and save pruning no longer mutates memory before
    the rename succeeds;
  - fill-cap checks probe existing duplicate rows before declaring `CapHit`;
    scalar upsert repairs legacy placeholder-zero level/spot cells without
    counting provenance-only `src` changes; `TrimProfileFile` restores the
    live `endpoint_profile(endpoint,timestamp)` index; `FillLadderSession.Commit`
    keeps its pool pin until the transaction commits;
  - per-endpoint profile samples are sorted by vendor timestamp and stale rows
    older than the chain head are skipped (and same-timestamp updates emit a
    full keyframe), preventing unreadable older deltas; profile loads honor
    session bounds for both sibling and legacy blob rows; `WriteDataEntry`
    rejects direct writes after shutdown closes; `majors.Store` surfaces a
    post-fill pending-read error instead of recording `complete`; archive-run
    checks its deadline before starting each pass and clamps the retry sleep;
  - scheduled archive time is normalized/clamped to >= 17:00 ET in config and
    scheduler helpers; `CatchUp` records the throttle only after a pass
    actually starts, while explicit newly-enabled recovery uses `CatchUpForced`
    to bypass an idle throttle (but not a busy/running one);
  - Windows scheduled triggers now sample the real ET weekday launches across
    the upcoming year and emit only reachable local clock/weekday pairs, so
    ET-aligned zones get one pre-open/archive trigger instead of impossible
    extra clocks; the pre-open gate rejects early/late DST variants;
  - scheduler ticker loops wake at the next open instead of polling every 60 s
    across the open, and `Wait` joins loop goroutines before in-flight fetches;
  - `recoveryAllowed()` uses a non-mutating gate probe; `AttachProfileToChart`
    tracks chart dates and replaces a chart showing another date; profile/chart
    URLs use the resolved date;
  - chart session bounds/filtering use exact ET-date instants (early closes and
    non-US timezones), `/api/market-hours-local` accepts `?date=`, chart
    incremental updates detect changed tail/cache-window changes instead of
    early-returning on point count, `numberOr(null, ...)` preserves null,
    Orderflow-only tier gating matches Go's endpoint lists (Gamma/Delta require
    State), and major-level sync skips polls when no Ninja key is configured.
- **WAL durability and audit visibility.** Root cause of stale audit NULL counts
  on older days: the app closed the writer before the read-only loader, so the
  writer's `TRUNCATE` checkpoint returned busy and committed rows stayed only in
  `.db-wal` files that immutable audit tools cannot read. Shutdown now closes
  the loader first. The 27 nonempty WAL sidecars already on disk were
  checkpointed (0 failures); the 2026-12-11 audit NULL count dropped from
  142,798 to 393, matching the data. `--archive-run` now leaves zero nonempty
  WAL files. `--archive-run` still flushes and checkpoints on exit.

- **Third AO audit round (platform/UI worker, round 3).** Fixes from the
  platform/UI worker's third-pass report:
  - chart normal-data x-axis now uses the chart date's ET session bounds
    (`marketSessionBounds(dateStr, marketHoursET)`) instead of the racing
    local-hours fetch and local midnight; an historical chart no longer errors
    when `marketHoursLocal` is still null;
  - "today" chart windows omit the resolved `&date=` URL parameter again so
    `chart-main.js` follows the 08:30 ET rollover (the window key still stores
    the resolved date for AttachProfileToChart);
  - State profile gating no longer includes Orderflow (`state: ['state']`),
    matching the Go endpoint map; wizard and settings tier text now state that
    Orderflow covers orderflow/charm/vanna and gamma/delta require State;
  - `EODBackfillTime` is clamped to >=17:00 ET on load, save and new-config
    creation just like `ArchiveTaskTime`, and the settings UI clamps both clocks;
  - `SaveWindowDimensions` creating a new config clears env-only in-memory keys
    before writing while keeping them in memory; legacy localStorage caches
    carrying only `NinjaAPIKey` are now rewritten redacted too;
  - majors-cache waiters suppress a transient refresh error when cached samples
    exist, and prune ordering uses the last attempt completion time so a fresh
    failed no-sample entry keeps its 15 s backoff instead of being evicted at
    the cache cap;
  - the feed-health chip ages every live ticker in the payload (the backend now
    includes the expected live ticker list) and names stalled tickers instead of
    masking a single stall behind the newest commit;
  - date-rollover polling is only triggered when the market is actually open;
    at the 08:30 ET rollover the log says the ticker loops will wake at the
    session open instead of claiming an immediate poll that is skipped.

- **Third AO audit round (broad worker, round 3).** Fixes from the broad
  worker's report:
  - legacy JSON migration now passes the migrated API key to
    `SaveSettingsWithOptions`, so the first YAML config keeps it;
  - `profileWithPriors` compares a legacy ladder against its trimmed width, so
    an already-present lookback array is not overwritten by recomputed history;
  - `FillLadderBytes` queries fill2 and the legacy fill table separately,
    counting a legacy-only profile file instead of treating the missing fill2
    table as zero spend;
  - `migrate-legacy` reports and recovers a verified orphaned `.migrating`
    profile even when the chart no longer has `profiles_blob`;
  - `TrimProfileFile` rejects a source/destination alias before deleting
    anything, `trimprofiles --apply` now checkpoints both files and refuses a
    non-empty sidecar (the old swap could apply the source WAL to the trimmed
    file), and unreadable rows block the automatic swap;
  - coordinator gates reject timestamps more than `MaxSampleAgeSeconds` in the
    future as well as the past;
  - profile stale-note age follows `ProfileSampleSeconds`, and `layer_seen` is
    filtered to the endpoints actually served for the request;
  - expected-move bands use the sample date's true session close (13:00 on
    early closes) and stop after the close;
  - chart-only hidden-plot pruning covers `state_zero` and `orderflow`;
  - historical majors cache keys include a short Ninja-key fingerprint so a
    saved new key does not inherit the old key's negative cache;
  - every production SQLite open uses a percent-encoded URI helper, so a data
    directory containing `#`, `?` or `%` opens the literal path.
- **Opus review (one-off, standalone-35).** The independent review reported no
  style items and prioritised: WAL checkpoint result handling, safe
  `trimprofiles --apply` swap, ledger save serialization outside the archive
  lock, crash capture, pool-close behaviour and atomic config writes. Those
  fixes are now in the tree: verified `PRAGMA wal_checkpoint(TRUNCATE)` helper,
  checkpointed/sidecar-checked trim swap, blocking ledger `.lock` inside
  `stateStore.save`, `runtime/debug.SetCrashOutput`, a closed-pool guard, and
  temp-file+rename config saves. Remaining Opus notes are the exit-status-2
  crash cause (now capturable), Windows runtime/fault-injection coverage, and
  the longer-term suggestion to move the shared JSON ledger to SQLite.

- **Later AO rounds (recovery/DB, platform/UI).** Additional fixes:
  - read-only loader handles no longer try to set WAL on DELETE-mode archives;
    dry-run inspect/trim copy a live-WAL database to a temporary directory
    instead of creating a sidecar beside the source; orphan verification opens
    a checkpointed backup immutably; audit tools reject a live WAL rather than
    silently reading only the main file; major-feed 429/401/403 stop the sweep
    and intraday backoff without disabling history; a rate-limited sweep no
    longer arms the 6-hour throttle; invalid endpoint filters return no ladders;
  - empty chart responses clear the header date, spot/crosshair, and stale
    values; market pill follows server `market_open` on weekends/holidays;
    reset-defaults now resets retention/collection/logging/profile layers and
    archive scheduling; first-run setup kicks archive recovery after enabling
    tickers; live chart updates re-check their generation after awaited work;
    profile date invalidation works while cached is null; standalone rollover
    resets zoom/pan/notes; archive-run honors `EnableLogging`; malformed
    `/api/market-hours-local?date=` is a 400; headless retry logs include
    lock/spool failures and Busy passes.
- **Follow-up AO rounds (recovery/DB, platform/UI, broad).**
  - `writer.flushProfiles` no longer self-deadlocks on an insert error; fill
    rings are cleared and ladder payloads stop after a cap hit; `Pin` now checks
    handle identity; shutdown reports flush errors; migration preserves
    whitespace blobs and dry-run inspection is read-only; `trimprofiles`
    rejects destinations escaping `--out`; `mgt-audit` anchors glob suffixes and
    does not call filtered days empty folders; pass throttles arm only after a
    pass actually starts; majors fill checks pending bars before fetching,
    classifies HTTP 429/401/403, stops sweeps on a rate limit, and no longer
    disables intraday history; empty successful majors responses cache for TTL;
  - `ImmutableDSN` resolves relative paths; read-only archive tools use the
    immutable DSN when no live WAL sidecar exists; SQLite URI opens remain
    percent-encoded;
  - platform/UI: scheduler-launched autostart re-enable recreates deleted units;
    live chart/profile windows and detach/attach paths follow session rollover;
    chart profile cache invalidates on date rollover and queued live refreshes
    are not dropped; full chart reloads redraw corrected older bars and new
    columns are aligned; expected-move/stale-note/majors/health/data-usage fixes
    remain in place; error/no-data table rows clear all stale cells; reset
    defaults disables the archive task; archive scheduling requires EOD recovery;
    env-only Ninja keys are not persisted even on setup saves; `profile.js` uses
    the date's session close for move bands; Windows cross-build still passes.
  - Opus follow-up notes remain: the exit-status-2 root cause (crash output now
    captured), live Windows/fault-injection coverage, and moving the shared
    ledger to SQLite as the longer-term shape.
  - Command Code broad R15: a ladder update stamped at the current head time is
    stored (the due gate and the inner cadence check both treated the in-place
    update as a duplicate); a missing Ninja key returns `ErrMajorsNoKey` and
    leaves the ticker-day unsettled instead of recording "complete"; config
    load and migration seed defaults before unmarshal, keep the renamed intraday
    cap precedence, and a first run applies the Ninja environment key plus the
    rate/sample defaults; `dbcheck` and the connection pool close no longer
    ignore live-WAL data or checkpoint errors; recovered-only profile snapshots
    attach the chart level columns; saved label-follows-crosshair prefs re-apply
    on load; intraday history has a streaming form used by the fill path (no
    whole-span decoded buffer); a chart request serves cached majors and warms
    the cache in the background; `DataWriter` publishes `DataDirectory`
    atomically to avoid lock re-entry in flush paths; `trimprofiles` exits 1
    when problems remain and reports a rejected swap.
  - Command Code platform/UI R14: profile and chart prefs no longer clobber
    each other (profile writes sync the live prefs and chart saves preserve
    newer profile keys); chart polling re-checks its generation after every
    await (HTTP error, series add, catch); the chart filter uses the loader's
    60 s session skew; chart wheel/pointer handlers ignore the side
    profile/metrics/info-box surfaces; an empty response resets the crosshair
    overlays and spot delta classes; a failed profile fetch clears the previous
    ladder; standalone rollover discards stale clock responses; "Show all" uses
    `every`; a failed market-hours fetch no longer caches a fake 16:00 close;
    Enter on a focused button activates it instead of saving settings; invalid
    dates answer 400 and non-finite `since`/`at` are ignored; `CheckFirstRun`
    accepts an environment-only API key; the early chart log no longer yields
    into temporal-dead-zone bindings.
  - Command Code recovery/database R13: `LoadBarsMissingMajorLevels` stays
    inside the session; `FillToday` respects the intraday setting, a cached
    denial and an active backoff; dropped placeholders no longer leave
    `<field>_ts` metadata (and `mgt-audit` ignores it); no-key, cancelled and
    transient majors sweeps do not arm the 6 h throttle; incremental chart
    loads keep the newest rows; the EOD ladder cap counts on-disk fill bytes;
    a retry whose rows are already committed settles instead of re-downloading;
    denial flags clear when the API/Ninja key or tiers change; profile priors
    use the replay cache; the headless majors store returns the no-key
    sentinel; intraday ladders flush per category instead of buffering the
    day; `dbcheck` counts a missing keyframe as a problem; ad-hoc read-only
    readers use a 10 s busy timeout; an empty `LoadTickerData` still reports
    its out-of-session count; the audit summary counts profile-file errors; the
    writer publishes its data directory inside the settings lock. Streaming
    the trim-endpoint reconstruction remains open (memory only, not data loss).
  - Command Code broad R16: data roots are cleaned so a trailing separator no
    longer moves day folders inside the root; retention accepts relative and
    root-level roots; reserved or empty vendor keys can no longer emit invalid
    SQL; coordinator shutdown cancels in-flight batches instead of waiting out
    API retries; an observed New Year's Monday is a closure; the manual majors
    harvest ignores the EOD-disabled gate; a short concurrent 429 cannot shorten
    an active backoff; the migration backup is synced, atomic and never
    clobbers a non-empty copy; unreadable day folders count as audit problems;
    keyframe audits now include the legacy fill table (per-endpoint window,
    since it has no chain column); `NextSessionOpen` skips today's past open
    during the session.
  - Command Code platform/UI R17: an empty-chart reset clears only the
    crosshair title and keeps the pin/collapse controls; chart polling re-checks
    its generation after the live-resolution, received-data and merge awaits;
    background majors warmers are tracked by the app wait group and shutdown
    context, pruning skips a warming entry, and a warmer only clears its own
    entry; the standalone clock allows one refresh in flight so a slow response
    is not discarded; an empty expected-ticker list is a neutral health state;
    Settings Save/Reset stay inert until settings load and Reset deep-clones and
    reports failures; the main window saves only the ticker order through a new
    `SaveTickerOrder` binding (bindings regenerated); the archive-task checkbox
    follows the EOD-recovery dependency; the session-validity tooltip is neutral;
    the Settings sidebar is keyboard operable. Scheduled task/unit definition
    refresh on a scheduled-only upgrade remains open (platform).
  - Command Code recovery/database R18: the missing-majors query uses the
    feed's exact session window; the ledger refuses to overwrite a torn, empty
    or transiently unreadable file; failed COMMITs discard the pooled handle;
    the archive majors 403 records its credential key; a no-op retry settles
    only when the ledger has prior progress; hot rollback journals are rejected
    like a live WAL; rejected scalars no longer create timestamp+src hole rows;
    the profile cache rechecks `data_version` on an empty extension; the EOD cap
    fails on a byte-read error; trim aborts on a `sqlite_master` error instead
    of omitting a table; migration refuses invalid endpoint names and syncs the
    temp file; retention prefix matching is case-insensitive; `migrate-legacy`
    no longer double-counts and exits 1 on problems; `budget` embeds tzdata and
    the tool suffix checks are case-insensitive; the basis join keeps exact
    sub-second timestamps. Deferred: per-field cross-process ledger merge,
    consistent online backup/swap guard, Windows trim path roots, and a
    multi-entry prior cache.
  - Command Code broad R19: majors warmers register through `addBackground` so
    a chart request during shutdown cannot race the Add/Wait handoff; scheduled
    task XML is written through O_EXCL temp files and synced; App-level settings
    saves are serialized; invalid ticker config keys are dropped on load/save
    and `ProfileDBPath` rejects an empty chart path; the long-request transport
    bounds response-header waits and the history watchdog covers status-error
    bodies; duplicate-config migration is atomic and refuses symlinks;
    `archive-run` attempts both pool closes and exits non-zero when tickers
    remain or a close fails. Deferred: task/unit definition refresh on
    scheduled-only upgrades, an aggregate spool budget, and compressed/JSON
    expansion limits.
  - Command Code platform/UI R20: the main ticker and header polls are
    single-flight so a slow batch cannot be superseded by every tick; a running
    Windows archive task is not replaced at startup; recovered level columns
    feed the Information panel; profile and clock fetches carry abort timeouts
    under their single-flight locks; a post-save reload failure is reported as
    saved and a load failure disables Save/Reset; crosshair deltas reset on a
    date change or empty response; a filtered-empty chart clears its cache;
    chart-data debug uses a lightweight flag (new `DebugEnabled` binding); the
    archive checkbox keeps its preference while EOD recovery is off. Deferred:
    full task/unit definition comparison and refresh, profile time-label
    settings, and the R19 compression/spool limits.
  - Command Code platform/UI R23: settings field updates go through one locked
    clone-mutate-save helper; Windows running-task detection prefers the Task
    Scheduler API through PowerShell instead of localized `schtasks` text; a
    missing level-history sample clears the series instead of forward-filling
    it; Reset and ticker-order saves no longer report a post-save reload failure
    as a save failure; the main ticker and header polls queue one follow-up and
    bound their HTTP fetches; `/api/chart-data` sets `no-store`; WebKit drag
    data is set for ticker reordering; empty/error rows use the full column
    span. Deferred: aggregate spool/expansion limits, full task/unit definition
    comparison and refresh, profile time-label settings, and applying runtime
    ticker lists when a post-save reload fails.
  - Command Code broad R22: snapshot success/error bodies and the majors feed
    are size-capped and the majors status is checked before reading; the long
    transport bounds dial and TLS handshakes and the EOD watchdog wraps the
    status read; `archive-run` exits non-zero for a Busy cutoff or a
    cancellation; every config write refuses to replace a symlink;
    `/api/profile-layers` requires the full layer set and answers 400 for a bad
    body; debug gates read live settings; the chart majors store is registered
    with the shutdown wait group. Deferred: zip/gzip/JSON expansion limits, an
    aggregate spool budget, same-timestamp majors-cache refresh and flight
    results, and scheduled task/unit definition refresh.
  - Command Code recovery/database R21: the profile commit-error path uses the
    locked head-forget helper (no self-deadlock); a discard requested while a
    handle is pinned is deferred to the last Unpin; dedup merges scalars from
    both samples; retention slices by the matched prefix length and normalizes
    the boundary to ET midnight; `migrate-legacy` counts skipped files once and
    reports walk errors/exit status; `trimprofiles` reports walk errors; audit
    tools strip uppercase suffixes by length; the majors sweep skips full NYSE
    closures; intraday ladder fills flush at the chunk bound; read paths no
    longer run index DDL or create profile tables. Deferred: trim online
    backup/swap guard, concurrent-migration lock, orphan-backup marker,
    per-field ledger merge, Windows trim roots, multi-entry prior cache, and
    spool/expansion limits.
  - Command Code platform/UI R24: a failed post-save reload publishes the saved
    snapshot to runtime components and ticker lists; the date selector
    invalidates an in-flight ticker poll; a reload failure still broadcasts a
    committed ticker order and keeps the committed Reset snapshot; cleared
    level-history series drop their last value/time; systemd unit writes are
    synced and atomic; profile-layer validation errors are 400 while storage
    errors stay 500; the ticker search filter survives `renderAll`. Deferred:
    zip/gzip/JSON expansion and spool budgets, task/unit definition refresh,
    profile time labels, timeout wrappers for Wails bindings/chart polls, and a
    standalone full-reload cycle.
  - Command Code broad R25: non-finite timestamps are rejected and epoch
    normalization is bounded; an empty archive retry with prior ledger progress
    settles only when in-session samples were seen; `SaveWindowSize` takes the
    settings save lock; intraday fills stop encoding/flushing ladders after the
    cap is hit; profile-priors requires the field; logger and crash paths reject
    symlinks with owner-only permissions; migrated legacy JSON is chmod 0600;
    atomic config writes sync the parent directory. Deferred: zip/gzip/JSON
    expansion and spool budgets, same-timestamp majors-cache refresh and flight
    results, task/unit definition refresh, platform command timeouts, and
    standalone full reload/profile time labels.
  - Command Code recovery/database R26: fill-session commit/checkpoint discards
    are requested before releasing the pool pin; retention uses the market date
    normalized to midnight; a pool checkout never hands out a discard-pending
    handle; trim handles fill-only profile files; intraday chunk writes read
    spent bytes once and accumulate; `trimprofiles` counts root/unsafe skips
    and exits on walk-only failures; prefix matching is exact on Unix and
    folded on Windows; the basis audit warns on skipped joins and ignores
    non-positive spots. Deferred: trim online swap guard, migration lock and
    orphan marker, per-field ledger merge, Windows trim roots, multi-entry
    prior cache, and expansion/spool limits.
  - Command Code platform/UI R27: partial ticker-order broadcasts are tagged so
    chart/profile listeners no longer reset settings or tier gating; the bulk
    checkbox state is recomputed after reapplying the ticker search; the Linux
    unit directory is synced after the atomic renames. Deferred: zip/gzip/JSON
    and spool budgets, task/unit definition comparison, platform command
    timeouts, Wails binding/chart poll timeouts, profile time labels, and a
    standalone full reload.
  - Command Code recovery/database R29: trim wraps the live prepare/loop in
    the table-exists guard (fill-only days); the post-open pool publication
    never returns a discard-pending handle; `SamePath` detects symlink and
    hardlink aliases; fill-session reopen/rollback failures discard the handle;
    intraday fill reads existing fill bytes only on the first ladder write; the
    basis audit restricts both legs to the session skew window. Deferred: trim
    swap guard, migration lock and orphan marker, per-field ledger merge,
    multi-entry cache, expansion/spool limits, Windows trim roots, and intraday
    transaction batching inside the watchdog window.
  - Command Code broad R28: a routine save refuses to overwrite a corrupt or
    unreadable config; archive entries naming another ticker are rejected; a
    failed post-save reload uses normalized caps instead of the raw object;
    capped archive state persists through progress and no-op settlement;
    mutating profile routes require JSON and same-origin; frontend log messages
    strip control characters and bound level/length; log and crash directories
    reject symlinks. Deferred: zip/gzip/JSON expansion and spool budgets,
    same-timestamp majors-cache refresh and flight results, full task/unit
    definition refresh, platform command timeouts, trim/migration online
    guards, and log-file O_NOFOLLOW.
  - Command Code platform/UI R30: the main window ignores partial ticker-order
    broadcasts so its settings cache is not replaced by a two-field object;
    level-history endpoints with present-but-empty columns clear their last
    value/time and plotted series. Deferred: zip/gzip/JSON and spool budgets,
    platform command timeouts, task/unit definition refresh, binding/chart poll
    timeouts, profile time labels, standalone full reload, and periodic
    market-hours refresh.
  - Command Code platform/UI R33: a failed post-save reload reuses the
    normalized snapshot published by the save instead of the raw caller object;
    an all-null or absent column clears its last value/time and rendered series
    for every endpoint, not only level-history. Deferred: expansion/spool
    budgets, platform command timeouts, task/unit definition refresh,
    binding/chart poll timeouts, profile time labels, standalone full reload,
    and market-hours refresh.
  - Command Code broad R32: `/api/frontend-log` requires JSON and same-origin;
    save normalization is applied before publishing the snapshot; an unreadable
    profile-coverage read no longer blocks chart recovery; an explicit majors
    "not carried" negative-caches even with cached samples and serves those
    samples; `.spool` symlinks are refused; the pause marker is atomic and
    symlink-safe; legacy JSON chmod skips symlinks; archive entries require a
    non-empty matching ticker path; majors catch-up runs every unpaused loop
    iteration under its interval gate; `syncMajorLevels` checks pending bars
    before fetching. Deferred: `CompleteSetup` serialization, expansion/spool
    budgets, platform command timeouts, task definition refresh, binding/chart
    poll timeouts, profile time labels, standalone full reload, market-hours
    refresh, and trim/migration online guards.
  - Command Code broad R34: a retry after rows were committed but a crash lost
    the ledger now settles using the rows the archive rewrite found already on
    disk (writer `Existing` counts) instead of recording "recovered no rows" and
    re-downloading forever; `EnableLogging=false` installs a console-only global
    logger and skips crash-output file creation, so `./logs` is never created;
    `/api/*` routes (including `/api/log`) require a loopback Host
    (`localhost`, `127.0.0.1`, `::1`, `wails.localhost`) and a matching Origin
    when present, blocking DNS-rebinding and cross-origin reads; the majors
    warmer marks a fully filled day fresh and prunes on the warm path so chart
    polls do not respawn a warmer every 1.5 s. Deferred: zip/gzip/JSON expansion
    and spool budgets, trim/migration online guards, `CompleteSetup`
    serialization, same-timestamp majors-cache refresh/flight snapshots,
    platform command timeouts, and log `O_NOFOLLOW`.
  - Command Code recovery R31: live placeholder-only polls are dropped and
    profile-only samples no longer insert timestamp-only rows; a corrupt
    sibling profile database disables ladder writes but still recovers chart
    scalars for EOD and intraday fills; legacy migration opens the verified
    temp profile read-write and aborts on sync/close failure (Windows
    FlushFileBuffers); trim streams reconstruct/encode/replay/insert in one
    pass instead of buffering every full ladder; dbcheck and mgt-audit audit
    `endpoint_profile_fill` with the loader's 42-row window; connection PRAGMAs
    receive the 5 s context deadline; skipped records keep Capped and Attempts
    history; trimprofiles/migrate-legacy resolve symlinked roots; the
    profile-head cache is bounded to 128 entries and evicts rolled-off date
    folders; migrate-legacy `--apply` no longer runs a duplicate inspection
    before migration. Deferred: zip/gzip/JSON expansion and spool budgets,
    trim/migration online guards, per-chart
    migration lock/orphan-backup marker, per-field cross-process ledger merge,
    Windows absolute roots, multi-entry profile-prior cache, expansion/spool
    budgets, and intraday transaction batching.
  - Command Code broad R35: PlannedEndpoints filters checked profile layers by
    subscription tier so intraday backfill cannot request a forbidden layer;
    archive-run installs crash output through the shared utils helper; the
    market pill uses absolute session instants and trusts the server
    market_open flag; per-ticker write errors clear on successful commit;
    `[INGEST]` logs only when reject counts change; pinned historical profile
    windows back off chart-data polling to 60 s; repeat majors stores are
    skipped when cached samples are unchanged; and corrupt duplicate configs
    are validated before migration. Deferred: expansion/spool budgets,
    trim/migration online guards, `CompleteSetup` serialization,
    same-timestamp majors refresh/flight snapshots, platform command timeouts,
    log `O_NOFOLLOW`, migration lock/orphan-backup marker, per-field ledger
    merge, Windows absolute roots, multi-entry prior cache, and intraday
    transaction batching.
  - Command Code recovery R36: a table with only one major-level column now
    treats its absent side as missing for every row; sidecar checks and
    read-only DSNs resolve symlinked database paths; LoadChartData returns the
    auxiliary columns it advertises; mixed flat/namespaced legacy blobs abort
    migration before the column drop; majors-backfill returns pending-read
    errors, masks dry-run alignment to missing sides and uses early-close
    session times; EOD ladder failures keep checkpointed committed-prefix
    counts; crash-settlement clears stale majors-complete records; trimprofiles
    --apply stages copies beside the source and resolves symlinked --out; a
    non-zip archive carrying ladders now fails instead of dropping them; and
    the profile-head cache evicts only rolled-off date folders.
  - Command Code broad R37: the majors store dedupe now includes the chart
    row-set fingerprint and records only after a store leaves nothing pending
    (and clears with cache eviction); PlannedEndpoints returns an empty plan
    instead of unauthorized classic_zero when every plot is hidden for a
    State/Orderflow account; profile-only samples no longer advance
    lastCommitted or clear write errors; live chart polling is single-flight
    with one queued follow-up; and the main table caches parsed settings in
    memory instead of re-reading localStorage per cell per tick. Deferred:
    expansion/spool budgets, online trim/migration guards, CompleteSetup
    serialization, same-timestamp majors refresh/flight snapshots, platform
    command timeouts, log O_NOFOLLOW, migration lock/orphan-backup marker,
    per-field ledger merge, Windows absolute roots, multi-entry prior cache,
    and intraday transaction batching.
  - Command Code broad R39: missing-major scans push the NULL/zero predicate
    into SQL when both columns exist; majors dedupe hashes every chart timestamp
    and the stored call/put missing mask; coordinator staleness gates use each
    query own post-semaphore start time and per-ticker finish time; empty
    ladder arrays in a non-zip stream are accepted; and mgt-fixtures checks
    rows.Err before committing. Deferred: expansion/spool budgets, online
    trim/migration guards, CompleteSetup serialization, same-timestamp majors
    refresh/flight snapshots, platform command timeouts, log O_NOFOLLOW,
    migration lock/orphan-backup marker, per-field ledger merge, Windows
    absolute roots, multi-entry prior cache, and intraday transaction batching.
  - Command Code recovery R38: trimprofiles resolves the longest existing
    symlink ancestor so non-existent destinations under a symlinked --out are
    recognized; pooled handles are reference-counted so Discard/idle cleanup
    does not close a handle while another borrower uses it and loader error
    paths check the table before discarding; coverage-read failures disable
    ladder writes instead of assuming empty coverage; mgt-audit counts a
    timestamp/src-only table as all-null; migration dry-run inspects every blob;
    orphan-temp cleanup reads the directory instead of globbing the ledger
    path; and non-zip stream ladder detection handles empty arrays and nested
    profile objects. Deferred: expansion/spool budgets, online trim/migration
    guards, CompleteSetup serialization, same-timestamp majors refresh/flight
    snapshots, platform command timeouts, log O_NOFOLLOW, migration
    lock/orphan-backup marker, per-field ledger merge, Windows absolute roots,
    multi-entry prior cache, and intraday transaction batching.

## Verification

- `go test ./... -count=1` — pass.
- `go test -race ./internal/... -count=1` — pass.
- `go vet ./...`, `gofmt -l .`, `git diff --check` — clean.
- Frontend `node --check` on edited JS and `node --test frontend/js/shared/` —
  61 pass (including ET session-instant, early-close move, tier-gating,
  cache-redaction and per-ticker stall tests).
- `GOOS=windows GOARCH=amd64 go build` — pass; Windows lock/task paths compile.
- `bin/market-terminal --archive-run` — exit 0; all 59 tickers settled; zero
  nonempty WAL files remain.
- `mgt-audit` on 2026-12-14: 59 tickers, 118 files, zero problems/warnings;
  remaining 191 major NULL cells are premarket/feed partial coverage.
- Deep fill2 verifier on 2026-12-14: 59/59 tickers, zero chain/keyframe/payload
  problems; chart and ladder totals match the ledger.
- After the majors-state repair, 2026-12-14 has 36 complete / 23 partial majors
  records; the remaining 191 NULL level cells are the feed's partial/premarket
  coverage, not missing archive rows.
- Linux timers remain active: autostart on weekdays at 08:25 CST, headless
  archive at 16:15 CST (17:15 ET), both ET-native.
- R15 gate (2026-12-15): the same list re-run after the same-timestamp ladder,
  config-default, WAL-close, profile-level, history-stream and majors-async
  fixes — pass; the archive pass found 59/59 already settled, `mgt-audit`
  reported 59 tickers with zero warnings, the verifier reported 59/59 with zero
  problems, and no nonempty WAL remained.
- R14 gate (2026-12-15): full Go tests, race tests, vet/gofmt, 62 frontend node
  tests and the Windows cross-build pass; the archive pass again settled 59/59,
  `mgt-audit` reported zero warnings and the verifier 59/59 with zero problems.
- R13 gate (2026-12-15): full Go tests and race tests, vet/gofmt, 62 frontend
  node tests and the Windows cross-build pass; the archive pass settled 59/59,
  `mgt-audit` reported zero warnings and the verifier 59/59 with zero problems.
  The profile-cache timing test now checks that a cached replay is at least 2x
  faster than an uncached rebuild instead of an absolute floor that failed on a
  loaded host.
- R16 gate (2026-12-15): full Go and race tests, vet/gofmt, 62 frontend node
  tests and the Windows cross-build pass; `mgt-audit` reports zero warnings and
  `dbcheck` zero problems on 2026-12-14 (the legacy fill table is now checked
  per endpoint); the archive pass settled 59/59 and the verifier 59/59.
- R17 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass (the new binding is included);
  `mgt-audit` reports zero warnings, `dbcheck` zero problems on 2026-12-14, the
  archive pass settled 59/59 and the verifier 59/59.
- R18 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59,
  `mgt-audit` reported zero warnings, the verifier 59/59 and no nonempty WAL
  remained.
- R19 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R20 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass (including the new binding); the
  archive pass settled 59/59 and exited 0, `mgt-audit` reported zero warnings,
  the verifier 59/59 and no nonempty WAL remained.
- R23 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R22 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R21 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R24 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R25 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R26 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R27 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R29 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R28 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R30 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass (frontend-only change; archive data
  untouched).
- R33 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass (frontend/app settings path only;
  archive data untouched).
- R32 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; the archive pass settled 59/59 and
  exited 0, `mgt-audit` reported zero warnings, the verifier 59/59 and no
  nonempty WAL remained.
- R34 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-172-g3cadba0-dirty`, the archive pass settled 59/59 and exited 0,
  `mgt-audit` reported 59 tickers with zero warnings, the verifier 59/59 with
  zero problems and no nonempty WAL remained.
- R31 gate (2026-12-15): full Go and race tests, vet/gofmt, 63 frontend node
  tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-173-g932776b-dirty`, the archive pass settled 59/59 and exited 0,
  `mgt-audit` reported 59 tickers with zero warnings, the verifier 59/59 with
  zero problems and no nonempty WAL remained.
- R35 gate (2026-12-15): full Go and race tests, vet/gofmt, 66 frontend node
  tests (including 3 new market-pill tests) and the Windows cross-build pass;
  binary rebuilt with `v1.3.0-174-gc78d227-dirty`, the archive pass exited 0
  with 59 tickers settled, `mgt-audit` reported 59 tickers with zero warnings,
  the verifier 59/59 with 0 problems and no nonempty WAL remained.
- R36 gate (2026-12-15): full Go and race tests, vet/gofmt, 66 frontend node
  tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-175-gddeeef3-dirty`, the archive pass exited 0 with 59 tickers
  settled, `mgt-audit` reported 59 tickers with zero warnings, the verifier
  59/59 with zero problems and no nonempty WAL remained.
- R37 gate (2026-12-15): full Go and race tests, vet/gofmt, 66 frontend node
  tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-176-g6e40a68-dirty`, the archive pass exited 0 with 59 tickers
  settled, `mgt-audit` reported 59 tickers with zero warnings, the verifier
  59/59 with zero problems and no nonempty WAL remained.
- R39 gate (2026-12-15): full Go and race tests, vet/gofmt, 66 frontend node
  tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-177-g4d17d2d-dirty`, the archive pass exited 0 with 59 tickers
  settled, `mgt-audit` reported 59 tickers with zero warnings, the verifier
  59/59 with zero problems and no nonempty WAL remained.
- R38 gate (2026-12-15): full Go and race tests, vet/gofmt, 66 frontend node
  tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-178-gf3840ea-dirty`, the archive pass exited 0 with 59 tickers
  settled, `mgt-audit` reported 59 tickers with zero warnings, the verifier
  59/59 with zero problems and no nonempty WAL remained.

## Hardening pass (2026-12-15, loop stopped)

- Archive expansion limits: gzip/JSON entries are bounded per entry and per
  archive, individual JSON array samples are capped at 8 MB, and active spool
  temp bytes share a 2 GiB budget.
- Online writer guard: DataWriter holds a shared OS lock for its lifetime;
  trimprofiles and migrate-legacy --apply take an exclusive lock and refuse
  while any writer is active.
- CompleteSetup now holds settingsMu for its full clone-save-reload-publish
  and ticker-set update.
- Majors refresh re-fetches the newest cached timestamp, replaces
  equal-timestamp samples during merge, and runs the shared fetch on a detached
  context; the filled-day warmer refreshes fetched every time.
- Platform systemctl/schtasks/PowerShell commands have a 15 s deadline.
- Log and crash files open with O_NOFOLLOW (Unix) and verify the opened
  descriptor is a regular file; Windows rejects symlinks and checks fstat.
- R40 queue items: coordinator per-ticker staleness reference uses the query
  supplying the newest timestamp; window open paths are serialized; non-zip
  ladder arrays with whitespace are parsed as JSON instead of byte-compared.

- Hardening gate (2026-12-15): full Go and race tests, vet/gofmt, 66 frontend
  node tests and the Windows cross-build pass; binary rebuilt with
  `v1.3.0-179-g7cf812b-dirty`, the archive pass exited 0 with 59 tickers
  settled, `mgt-audit` reported 59 tickers with zero warnings, the verifier
  59/59 with zero problems and no nonempty WAL remained.

## Remaining audit notes

- The auto-start service's 2026-12-14 exit-status-2 crash remains undiagnosed;
  the current mitigation is bounded systemd restart, not a root-cause fix.
- Historical ledger records written before the resumed-count fix keep their old
  counts; the archive data itself was verified.
- The older majors `complete` records on 2026-12-01 and 2026-12-09 with remaining
  NULL cells predate the fill fixes; the Ninja majors feed now returns zero
  samples for those sessions, so those gaps cannot be refilled (they read as
  gaps, not fabricated zeros).
- Windows scheduled tasks are still local-time triggers; DST offset variants are
  registered for both pre-open and archive, and extra archive triggers are
  idempotent skip-only passes when the session is already settled.
- `trimprofiles` still copies only the current schema/index set it knows about;
  a future profile table addition must be added there as well.
- The feed-health chip now ages live tickers individually; a ticker that has
  never committed this session still reports under the aggregate "no commits
  yet" state until one ticker commits.
- Opus review remains open on the exit-status-2 root cause (crash output now
  captures it), live Windows runtime behaviour (only a cross-build is checked),
  and fault injection (`kill -9` during a fill/ledger save, app plus archive-run
  contention). The one-off review did not recommend changing the audit loop
  itself, only moving the shared ledger to SQLite as the longer-term shape.
- The ledger save/reload path now merges disk snapshots and guards stale
  reloads with a save epoch; cross-process simultaneous writes remain serialized
  by the recovery pass lock rather than a separate ledger lock.

## Continuous audit loop

The audit loop is automated in OpenCode as `go-revamp audit loop`
(`aut_2781bc127001RwST4rtElh7fsI`): every 10 minutes it checks the three AO
standalone workers (`standalone-32` recovery/database, `standalone-33`
platform/UI, `standalone-34` broad), reads new reports, fixes confirmed findings,
runs the gate, and sends each idle worker a fresh read-only audit round. State
lives in `docs/AUDIT_LOOP_STATE.json`; worker prompts carry round markers
`[GO-REVAMP-AUDIT-R<N>]` so reports are processed once. The automation expires
2026-12-21. When the OpenCode quota was exhausted on 2026-12-15 the three
roles were replaced with Command Code DeepSeek 4.1 Flash workers
(`standalone-37` recovery, `standalone-38` platform/UI, `standalone-36` broad);
the old OpenCode sessions remain idle for history. The audit changes are
committed and pushed to `origin/revamp` (`74e3385`); only the loop state file
and the machine-local launcher remain untracked.
