# Release checklist

Run every step on a clean tracked tree (no uncommitted changes) before tagging. The
machine-local `docs/AUDIT_LOOP_STATE.json` and `run-mgt.sh` stay untracked and do
not block a release.

1. **Gate.** `task release-check` (or the same commands by hand):
   - `go build ./...`
   - `go vet ./...`
   - `go test ./...`
   - `gofmt -l .` — must print nothing. On Windows this needs `git config core.autocrlf false`
     (the repo stores LF; a CRLF checkout makes `gofmt -l` list every file).
   - `node --test frontend/js/shared/` — the level-transform suite.
2. **Archive audit.** Run the read-only audit on the newest five day folders, e.g.
   ```
   go run ./cmd/mgt-audit --data <archive> --from <YYYY-MM-DD> --out report.json
   ```
   Days created after the release that introduced the ingest gate (Chunk B) must
   report **zero warnings** — no `cross_date`, no `out_of_session`, and no
   `keyframe_missing`. Earlier days may carry legacy warnings; they are expected.
3. **Version.** `git describe --tags` must match the binary's `--version`
   (injected via `-ldflags -X market-terminal/internal/app.Version=…`).
4. **Tag and push.** `git tag vX.Y.Z` then `git push origin vX.Y.Z`.
5. **CHANGELOG.** Add the release entry in the same commit as the version bump.
   The v1.4.0 entry is written (`CHANGELOG.md`, `2026-12-17 - v1.4.0`, covering
   the revamp chunks and the hardening audits); keep the heading, date and
   version current in the release commit.

Do not tag with a red step. Do not weaken a test or widen the audit to make a
step pass: if the audit is red on a new day, that day is a data defect, not a
checklist error.
