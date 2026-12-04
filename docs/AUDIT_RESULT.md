# MGT-AUDIT — first run of `cmd/mgt-audit` against the real corpus

The instrument built by MGT-001 had never been pointed at the archive. This is
its first real run. Nothing was changed to make the numbers come out; where the
report cannot answer a claim, that is stated rather than inferred.

## Command

```powershell
go build -o "$env:TEMP\mgt-audit.exe" ./cmd/mgt-audit
& "$env:TEMP\mgt-audit.exe" -data "C:\Users\dethrad\Desktop\dev\mgt-data" `
    -ticker SPX,ES_SPX -out "$env:TEMP\audit-full.json"
```

- **Date:** 2026-12-03, 18:48 CST (start).
- **Corpus:** `C:\Users\dethrad\Desktop\dev\mgt-data`, 61.8 GiB.
- **Scope:** the full corpus. It finished in **18.6 s**, so the `-from
  2026-11-01` narrowing in the task was **not needed**.
- **Read-only proof:** a manifest of every file (path, size, mtime) was taken
  before and after. 10,223 files, 66,366,777,221 bytes in both, and a
  `Compare-Object` of the two manifests is empty. Every SQLite file is opened
  with `immutable=1`; nothing under `mgt-data` was written, moved or deleted.

## Counts

| Measure | Value |
|---|---|
| Day folders audited | **272** (plus 1 non-day `Tickers` ledger folder = 273 directories) |
| Day folders that hold no `*.db` | 13 |
| Chart files | 433 (SPX 174, ES_SPX 259) |
| Chart rows audited | **5,536,168** (SPX 1,484,468; ES_SPX 4,051,700) |
| `zero_gamma = 0` in 09:30–16:00 ET | SPX **14,232** on **45** days; ES_SPX **17,312** on **68** days |
| `zero_gamma = 0` anywhere in the file | SPX 14,916 on 45 files; ES_SPX 18,106 on 70 files |
| Days with any row outside the session | SPX **20**; ES_SPX 78 |
| Max in-session gap, SPX | **9,002 s (2 h 30 m)**, 2026-07-17 |
| Max in-session gap, ES_SPX | **18,002 s (5 h 0 m)**, 2026-08-31 |
| Profile files | 43 (each carries exactly 14 endpoints) |
| Duplicate / non-monotonic timestamps | 0 / 0 |
| Files the tool could not open | 0 |

The two large gaps are real, not a tool artefact: `Tickers 08.31.2026/ES_SPX.db`
has 3,141 rows, the last collected sample is 09:31:38 ET, and the next row is
the 16:00 close bar — collection stopped for the day. The 09:30–09:31 window
has 1 Hz data, so the gap is a collection outage, not a burst of missing rows.

### Per-endpoint coverage (2026-12-02)

All 14 endpoints are present on both files:

`charm_one, charm_zero, classic_full, classic_one, classic_zero, delta_one,
delta_zero, gamma_one, gamma_zero, state_full, state_one, state_zero,
vanna_one, vanna_zero`

| File | Live rows/endpoint | Fill rows/endpoint |
|---|---|---|
| SPX (fill-only day) | 0 | 4,679 |
| ES_SPX (live chain) | 3,248 | 1,622 |

**Per-endpoint last-seen is NOT in this report.** `mgt-audit` reads
`endpoint_profile` and `endpoint_profile_fill` and reports per-endpoint row
counts plus one file-wide min/max timestamp (`first_endpoint_ts`,
`last_endpoint_ts`). It does not read the `endpoint_seen` table (MGT-010), so it
cannot say when each endpoint was last **seen** as opposed to last **stored**.
Adding that is a tool change, not a re-run, and was out of scope here.

## Opus claims, one line each

The design note was written at commit `9851011`, before the 2026-12-03 session
was collected. That single extra session explains every small delta below; it is
shown explicitly rather than hand-waved.

| Claim (docs/MASTER_DESIGN_2026-12-03.md) | Verdict |
|---|---|
| §2.1: SPX history is **173 day files, 1,461,094 rows** | **CONFIRMED.** The corpus now has 174 files / 1,484,468 rows; excluding the 2026-12-03 session gives exactly 173 / 1,461,094. |
| §2.3-A / MGT-001: **14,231 RTH rows on 44 of 173 SPX days** with `zero_gamma = 0` | **CONFIRMED.** Now 14,232 on 45 days; excluding 2026-12-03 gives exactly 14,231 on 44. |
| §2.3-A: ES_SPX **18,106 rows on 70 of 259 days** (whole-file) | **CONFIRMED.** A whole-file read reproduces 18,106 on 70 of 259 exactly. Note this uses the whole-file definition, not the in-session one above (17,312). |
| MGT-001: **20 days** with rows outside the session | **CONFIRMED** for SPX: exactly 20 day files have `out_of_session > 0`. |
| MGT-001: those 20 days **include the four §2.3-L cases** | **PARTLY — 2 of 4.** 2026-01-23 (512) and 2026-01-08 (4,386) are in the 20. 2026-06-23 is not out-of-session; it is 10,473 all-NULL rows, a different flag. The majors-NULL case is spread over days, none of them out-of-session. |
| §2.3-L: `Tickers 01.23.2026` has **512 rows** dated Monday 2026-01-26 | **CONFIRMED** for the count and cross-date flag (512 out-of-session, 512 cross-date). The exact clock range 09:30–11:29 is **CANNOT TELL FROM THE REPORT** — it carries counts, not first/last ET times. |
| §2.3-L: `Tickers 01.08.2026` has **4,386 rows outside** 09:30–16:00 | **CONFIRMED.** Exactly 4,386. |
| §2.3-L: `Tickers 06.23.2026` has **10,473 all-NULL rows** | **CONFIRMED.** Exactly 10,473. |
| §2.3-L: **38,412 SPX rows on 10 days** with `major_call_gamma IS NULL`, 6,705 on 2026-11-20 | **CONFIRMED.** Now 38,413 on 11 days; excluding 2026-12-03 gives exactly 38,412 on 10. 2026-11-20 is 6,705. |
| §2.3-A: on **2026-11-18** `zero_gamma` is 0 for the whole first 30 min (1,243/1,243) | **CANNOT TELL FROM THE REPORT.** The tool reports the day total (1,679 of 15,890) but not a per-minute breakdown, so the 09:30–09:59 subset is not in it. |
| Appendix A: **3,560 zero-gamma jumps** >1 % of spot within 5 s, on 64 of 173 days, worst 2026-05-08 (462) | **CANNOT TELL FROM THE REPORT.** The tool does not compute inter-row jumps. |
| §3.1: SPX 2026-12-02 max gap **2.0 s** | **CONFIRMED.** 2,000 ms. |
| §2.1: SPX 12.02 has **23,374 rows** | **CONFIRMED.** |
| §2.1: **273 folders** named `Tickers MM.DD.YYYY` | **NOT FOUND as stated.** There are **272** day folders; the 273rd directory is the `Tickers` ledger folder, which has no date. |
| §2.3-I: `Tickers 11.27.2025` and `12.25.2025` exist and hold no db | **CONFIRMED.** Both are listed in `folders_with_no_db`. |

## What the data supports, in short

Opus's headline SPX numbers are **right**, and right to the row once the one
session collected after the note was written is excluded: 173 files,
1,461,094 rows, 14,231 in-session zero-gamma rows on 44 days, 20 out-of-session
days, 38,412 major-NULL rows on 10 days, and the three §2.3-L row counts of
512 / 4,386 / 10,473. The ES_SPX whole-file count of 18,106 on 70 days also
reproduces exactly.

Three things in the note are **not** supported as written: the "273 day
folders" (272), the claim that all four §2.3-L cases are among the 20
out-of-session days (two of them are not), and — a limit of the instrument, not
of the claim — nothing here can confirm the 11-18 first-30-minutes figure or the
3,560 zero-gamma jumps, because the report does not carry per-minute data or
jump counts.

Nothing was rewritten in `mgt-data` to make any of this true.
