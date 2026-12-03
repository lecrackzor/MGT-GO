# MGT-GO work reordering — owner decision, 2026-12-03

Status: planning only. No merge, no push. The 23 chunk-1 commits on
`work/mgt-chunk1` (DeepSeek numbering MGT-001…018, 021…025) stand as valid
work; this document says what runs first and how the rest slots behind it.

Two design documents describe the same repo at `9851011`:

- `docs/MASTER_DESIGN_2026-12-03.md` on `design/master-mgt-20261203`
  (DeepSeek). Its task list is MGT-001…025.
- `docs/MASTER_DESIGN_2026-12-03.md` on `design/master-mgt-opus-20261203`
  (Opus). Its task list is MGT-001…036 across chunks A–H.

Both use the `MGT-0NN` prefix with different meanings. Below, **Opus MGT-0NN**
and **DeepSeek MGT-0NN** are written out every time to avoid a collision.

## Letter vs number in the owner's order

The owner named chunks by letter and pinned each by number range. Two of the
letters point at a different Opus chunk than the range does. The ranges are
unambiguous, so this plan follows the ranges and records the mismatch:

| Owner says | Opus doc chunk for that range | Range used here |
|---|---|---|
| "Opus chunk A — ingest validation gate" | Opus **Chunk B** ("stop new data being wrong") | Opus MGT-004…010 |
| "Opus chunk C — provenance and age" | Opus **Chunk D** ("freshness and provenance") | Opus MGT-016…020 |
| "Opus chunk E — audit tool + golden-day tests" | Opus **Chunk A** (MGT-001 audit) + **Chunk F** (MGT-024…026) | Opus MGT-001, 024…026 |

Opus Chunk A proper (MGT-001…003) and Opus Chunk E proper (MGT-021…023
calendar/paths) appear in Priority 3 and Priority 4 respectively.

## Resulting priority order

1. **Priority 1 — Opus ingest validation gate (Opus MGT-004…010).**
   The foundation: decide validity once, at ingest, so every new day is clean by
   construction. 0-in-a-level-field → NULL, session/age window, no `time.Now()`
   stamp, strict owner-only column writes, majors never zero-padded,
   `endpoint_seen`. Nothing else is measured against a read path until this is
   in.
2. **Priority 2 — Opus provenance and age (Opus MGT-016…020).**
   Per-layer profile age, bounded lookback dots, row `src` column, write-failure
   surfacing, delta-chain-miss is an error. This is the "trustworthy" milestone:
   every displayed number carries its age and source.
3. **Priority 3 — Opus audit tool + golden-day regression net (Opus MGT-001,
   024…026).** `cmd/mgt-audit` (reconciled with the existing `cmd/dbcheck`),
   golden-day fixtures, frontend transform tests, release checklist. Locks in
   Priorities 1–2 against the real recorded days.
4. **Priority 4 — the 23 valid chunk-1 (DeepSeek) tasks, reordered** to fall
   behind Priority 3 and not fight the ingest gate.

## Which Opus Chunk A(=B) tasks MGT-004…010 are already done in chunk-1 work

Short answer: **none of the seven, at ingest.** Two DeepSeek tasks are partial
read-side backstops for the same intent, which is not the same thing.

| Opus task | Done in chunk-1? | Evidence in current tree |
|---|---|---|
| MGT-004 level 0 → NULL at ingest | **No** | `splitCollectedFields` (`internal/database/writer.go:873`) still stores a level 0. DeepSeek MGT-025 changed the *storage/refill* rule (a stored 0 is "real"), the opposite default for level fields. |
| MGT-005 majors never write 0 | **No** | `majorLevelsFromSamples` (`internal/app/app_majors_store.go:50-55`) still sets a missing side to `c=0` / `p=0`. |
| MGT-006 session + age gate at ingest | **No (read-side only)** | DeepSeek MGT-001 rejects out-of-session rows on *read* (`internal/database/loader.go`). There is no ingest rejection and no `MaxSampleAgeSeconds` fetch-age check. |
| MGT-007 no timestamp → drop | **No** | `ProcessCompletedTickerData` still stamps `timestampSeconds = currentTime` (`internal/coordinator/data_collection.go:556-567`). |
| MGT-008 strict scalar ownership | **No** | `keepChartScalar` (`data_collection.go:415`) still lets the best-ranked endpoint *present in this poll* win; a failed owner lets a fallback write. |
| MGT-009 per-endpoint vendor timestamp kept | **No** | `aggregateResults` (`data_collection.go:461-500`) still drops each endpoint's `timestamp` and keeps only the newest. |
| MGT-010 `endpoint_seen` table | **No** | The table does not exist. |

So Priority 1 is unbuilt work, not a re-run.

## Which of the 23 chunk-1 tasks conflict with or contradict chunk A

Contradiction means the two defaults cannot both hold. Overlap means both can
land, one as a backstop or a superseded earlier draft.

### Contradicts (resolve before landing Priority 1)

| DeepSeek task | Why it conflicts | Resolution |
|---|---|---|
| **DeepSeek MGT-025** (NULL, not 0, for unknown major levels) | It defines a *stored* 0 as a real level. Opus MGT-004 (and Opus §7.1 default 1) define a vendor level-field 0 as "undefined" → NULL at ingest. Under the ingest gate no level-field 0 is ever stored, so "a stored 0 is real" is unreachable for level fields, and for the one case where it still bites (majors) Opus MGT-005 removes the zero-padding. | **Re-scope, do not drop.** Keep the storage rule "only NULL is refilled" (it is right and already helps the fill pass); remove the claim that a level-field 0 is a genuine level. Apply the stored-0-is-real reading only to non-level numerics (`sum_gex_*`, `delta_risk_reversal`, `min_dte`), which Opus MGT-004 explicitly keeps as real zeros. |

### Overlaps (both can land; sequence so the Opus version wins)

| DeepSeek task | Opus counterpart | Note |
|---|---|---|
| DeepSeek MGT-001 (reject out-of-session on read) | Opus MGT-006 (reject at ingest) | Keep as a **read-time backstop** for the 59 GB already on disk; the ingest gate is the primary fix. Land after Opus MGT-006. |
| DeepSeek MGT-002 (stop last-known-value substitution) | Opus MGT-013 (main window shows age) | Same direction. DeepSeek returns NULL; Opus additionally returns `(value, ts)` and greys stale values. Land DeepSeek MGT-002 first (small, done), Opus MGT-013 extends it. |
| DeepSeek MGT-003 (`cmd/dbcheck`) | Opus MGT-001 (`cmd/mgt-audit`) | Two audit tools, one job. **Reconcile into one**: extend `cmd/dbcheck` with the Opus report fields (`zero_gamma=0` counts, all-NULL rows, per-endpoint fill stats, `src` counts) instead of adding a second binary. Open files `immutable=1`. |
| DeepSeek MGT-005 (validation chip in chart header) | Opus MGT-011/012 (read-time masking, no forward-fill) | Chip stays; it is the visible half of the same "this row is not clean" signal. |
| DeepSeek MGT-024 (no dir on read) | Opus MGT-022 (same) | Identical. Keep the chunk-1 commit; mark Opus MGT-022 done by it. |
| DeepSeek MGT-023 (table calendar 2020–2030) | Opus MGT-021 (rule-based 2025–2035) | Opus is the target (it cannot miss a year). Keep the DeepSeek table as the **override map** the rule-based function consults for special closures. |
| DeepSeek MGT-022 (.gitattributes) | Opus MGT-032 (same) | Identical. Keep; mark Opus MGT-032 done by it. |
| DeepSeek MGT-021 (correct the futures README claim) | Opus MGT-033 (documentation corrections) + MGT-027/028/029 | Keep; Opus MGT-033 absorbs it and adds the rest of §2.5. |
| DeepSeek MGT-004 (version via ldflags) | — (no Opus counterpart) | Keep as-is. |
| DeepSeek MGT-016 (log what the limiter believes) | Opus MGT-019 (write-failure surfacing) | Different signals (request budget vs write health). Both keep. |

### Independent of chunk A (no conflict; keep for Priority 4)

Recovery correctness and cost control are outside Opus chunks A/C/E and do not
touch ingest: DeepSeek MGT-006, 007, 008, 009 (recovery proves itself, archive
date, abort old archive, stream to disk), MGT-010 (one transaction),
MGT-011 (ladder cap), MGT-012 (delta fill storage), MGT-013 (disk watermark),
MGT-014 (disk usage), MGT-015 (assumed limit), MGT-017 (budget dry-run),
MGT-018 (ladder cadence). One ordering note: Opus MGT-009/010 (per-endpoint
timestamp, `endpoint_seen`) rewrite the ladder write/read path, so land them in
Priority 1 **before** DeepSeek MGT-018 (cadence) and MGT-012 (delta fill), which
touch the same files.

## Priority 4 — the 23 chunk-1 tasks, reordered

Ordered so each lands after the Opus priority that shares its files, and the one
contradiction (DeepSeek MGT-025) is re-scoped first.

**4a. Re-scope first (unblocks the contradiction).**
1. DeepSeek MGT-025 — keep "only NULL is refilled"; drop "level-field 0 is a
   real level"; keep real zeros only for `sum_gex_*`/`delta_*`/`min_dte`.

**4b. Read-layer backstops (after Opus Priority 2 masking, MGT-011/012/013).**
2. DeepSeek MGT-002 — already done; extend to the `(value, ts)` shape of Opus
   MGT-013.
3. DeepSeek MGT-001 — out-of-session read filter, as backstop for history.
4. DeepSeek MGT-005 — validation chip, wired to the read filter.

**4c. Recovery correctness (independent of ingest/display).**
5. DeepSeek MGT-006 — settle only a recovery that recovered.
6. DeepSeek MGT-007 — require the archive date header.
7. DeepSeek MGT-008 — abort before downloading an unpublished archive.
8. DeepSeek MGT-009 — stream the archive ZIP to a temp file.

**4d. Storage and cost (after Opus MGT-009/010 ladder changes).**
9. DeepSeek MGT-010 — one transaction for fill writes.
10. DeepSeek MGT-012 — store recovered ladders in the delta shape.
11. DeepSeek MGT-011 — zero ladder cap means the 200 MB default.
12. DeepSeek MGT-013 — free-space watermark, never silently prune.
13. DeepSeek MGT-014 — show disk usage in Settings.
14. DeepSeek MGT-018 — poll ladders on their own cadence.

**4e. Request budget.**
15. DeepSeek MGT-015 — assumed request ceiling.
16. DeepSeek MGT-016 — log what the limiter believes.
17. DeepSeek MGT-017 — `cmd/budget` dry run.

**4f. Calendar, paths, docs, hygiene (some already satisfy an Opus task).**
18. DeepSeek MGT-023 — calendar table, seeded as the Opus MGT-021 override map.
19. DeepSeek MGT-024 — no directory creation on read (= Opus MGT-022, done).
20. DeepSeek MGT-022 — `.gitattributes` (= Opus MGT-032, done).
21. DeepSeek MGT-021 — futures README correction (feeds Opus MGT-033).
22. DeepSeek MGT-004 — version from build metadata.
23. DeepSeek MGT-003 — `cmd/dbcheck`, extended to the Opus MGT-001 report
    fields (this is the tool Priority 3 builds on).

## Open owner calls this plan does not settle

- The futures basis/roll meaning (Opus MGT-027…029, DeepSeek MGT-019/020) is an
  owner decision; it stays out of Priorities 1–3.
- Any in-place rewrite of the 59 GB history (Opus §7.2 escalation 4) is still
  owner-only; read-time masking and audit flags are the default.
- The API plan/quota and the NinjaTrader ToS question (Opus §7.2 escalations
  1–2) set the caps in DeepSeek MGT-011/015 and Opus MGT-035.
