package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// errFlatLegacyBlob marks a pre-namespaced legacy blob. Migration treats it as
// a skip, not a failure.
var errFlatLegacyBlob = errors.New("flat legacy format (no per-endpoint names)")

// MigrateReport summarizes one legacy chart-database migration.
type MigrateReport struct {
	Path            string
	Skipped         string // reason, non-empty when nothing was migrated
	OrphanedProfile bool   // a verified .migrating temp file awaits recovery
	BlobRows        int
	Endpoints       int
	LadderRows      int
	BackupPath      string
	ProfilePath     string
	cleanup         func()
}

// legacyBlobEndpoints decodes one profiles_blob into its endpoint map. The
// values are kept as raw JSON so a re-encode is byte-exact.
func legacyBlobEndpoints(blob []byte) (map[string]json.RawMessage, error) {
	raw, err := gunzipBytes(blob)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("blob is not a JSON object: %w", err)
	}
	return m, nil
}

// InspectLegacyChart reports whether chartPath carries migratable legacy
// profile data, without modifying anything. A non-empty Skipped means it is
// either already clean or cannot be migrated (flat legacy format).
func InspectLegacyChart(chartPath string) (*MigrateReport, error) {
	rep, db, err := openAndInspect(chartPath, true)
	if db != nil {
		db.Close()
	}
	if rep != nil && rep.cleanup != nil {
		rep.cleanup()
	}
	return rep, err
}

// MigrateLegacyChart moves a legacy profiles_blob column into the sibling
// .profiles.db and drops the column from the chart database. The original
// chart file is copied to chartPath+".pre-migrate" first and is never removed,
// so a bad conversion can be rolled back. A flat (pre-namespaced) blob has no
// per-endpoint names and is left untouched.
func MigrateLegacyChart(chartPath string) (*MigrateReport, error) {
	// Skip the inspection-mode full validation scan: migrateBlobsToProfileFile
	// validates every blob itself while streaming, so the --apply path decodes
	// each blob once instead of twice.
	rep, inspect, err := openAndInspect(chartPath, false)
	if err != nil {
		if rep != nil && rep.cleanup != nil {
			rep.cleanup()
		}
		return rep, err
	}
	if inspect == nil || rep.Skipped != "" {
		// A crash after DROP COLUMN but before renaming the verified temp file
		// leaves the chart looking already-migrated while the ladders sit in
		// the .migrating sibling. Recover that verified orphan before reporting
		// a skip, instead of orphaning the profile data forever.
		if inspect != nil {
			var repaired *MigrateReport
			if rep.Skipped == "no profiles_blob column" {
				repaired, err = recoverOrphanedMigration(chartPath)
			}
			inspect.Close()
			if rep.cleanup != nil {
				rep.cleanup()
			}
			if err != nil {
				return rep, err
			}
			if repaired != nil {
				return repaired, nil
			}
		}
		return rep, nil
	}
	// Build and verify the profile temp file from the read-only inspection
	// handle BEFORE opening the chart writable: a flat/corrupt blob or a failed
	// verification then leaves the chart untouched (no checkpoint, no backup),
	// and a busy or read-only chart reports the same skip as the dry run.
	profilePath := ProfileDBPath(chartPath)
	profileTmp := profilePath + ".migrating"
	removeTmp := func() {
		for _, p := range []string{profileTmp, profileTmp + "-wal", profileTmp + "-shm", profileTmp + "-journal"} {
			_ = os.Remove(p)
		}
	}
	// A crash before the column drop can leave a partial temp file while the
	// chart still carries profiles_blob; rebuild it from scratch rather than
	// appending into stale rows.
	removeTmp()
	closeInspect := func() {
		inspect.Close()
		if rep.cleanup != nil {
			rep.cleanup()
		}
	}

	if err := migrateBlobsToProfileFile(inspect, profileTmp); err != nil {
		removeTmp()
		closeInspect()
		if errors.Is(err, errFlatLegacyBlob) {
			rep.Skipped = errFlatLegacyBlob.Error()
			return rep, nil
		}
		return rep, err
	}
	endpoints, ladderRows, err := verifyProfileFile(inspect, profileTmp, rep.BlobRows)
	if err != nil {
		removeTmp()
		closeInspect()
		return rep, fmt.Errorf("verification failed, chart database untouched: %w", err)
	}
	closeInspect()

	// Make the verified temp file durable before the destructive column drop.
	// Open writable: Windows FlushFileBuffers (f.Sync) fails on a read-only
	// handle. A failure must abort before the drop, not be ignored.
	f, err := os.OpenFile(profileTmp, os.O_RDWR, 0)
	if err != nil {
		removeTmp()
		return rep, fmt.Errorf("open verified profile for sync: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		removeTmp()
		return rep, fmt.Errorf("sync verified profile: %w", err)
	}
	if err := f.Close(); err != nil {
		removeTmp()
		return rep, fmt.Errorf("close verified profile: %w", err)
	}

	db, err := sql.Open("sqlite", WritableDSN(chartPath))
	if err != nil {
		removeTmp()
		return rep, err
	}
	defer db.Close()
	if err := CheckpointWAL(db); err != nil {
		removeTmp()
		return rep, fmt.Errorf("checkpoint before migration: %w", err)
	}

	// Backup, then drop the column. A non-empty backup is never overwritten:
	// a second migration keeps the first rollback copy and writes a sibling.
	backupPath := chartPath + ".pre-migrate"
	if info, statErr := os.Stat(backupPath); statErr == nil && info.Size() > 0 {
		backupPath = fmt.Sprintf("%s.pre-migrate-%d", chartPath, time.Now().Unix())
	}
	if err := copyFile(chartPath, backupPath); err != nil {
		removeTmp()
		return rep, fmt.Errorf("backup: %w", err)
	}
	if _, err := db.Exec(`ALTER TABLE ticker_data DROP COLUMN profiles_blob`); err != nil {
		removeTmp()
		return rep, fmt.Errorf("drop column: %w", err)
	}

	if err := os.Rename(profileTmp, profilePath); err != nil {
		return rep, fmt.Errorf("install profile file: %w", err)
	}

	rep.Endpoints = endpoints
	rep.LadderRows = ladderRows
	rep.BackupPath = backupPath
	rep.ProfilePath = profilePath
	return rep, nil
}

// recoverOrphanedMigration installs a verified `<profiles>.migrating` file
// left by an interrupted MigrateLegacyChart. It verifies the orphan against the
// pre-migration backup when that backup still holds profiles_blob, switches the
// orphan to WAL and checkpoints it, and only then renames it into place.
func recoverOrphanedMigration(chartPath string) (*MigrateReport, error) {
	profilePath := ProfileDBPath(chartPath)
	profileTmp := profilePath + ".migrating"
	if _, err := os.Stat(profilePath); err == nil {
		return nil, nil
	}
	if _, err := os.Stat(profileTmp); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	// A second migration keeps the first backup and writes a timestamped
	// sibling, so the backup taken by the interrupted run may be any of them.
	// Try the backups newest first and keep the one that verifies the orphan.
	dir := filepath.Dir(chartPath)
	base := filepath.Base(chartPath) + ".pre-migrate"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("orphaned profile: read backup directory: %w", err)
	}
	var backups []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (name != base && !strings.HasPrefix(name, base+"-")) {
			continue
		}
		backups = append(backups, name)
	}
	sort.Strings(backups)

	var blobRows, endpoints, ladderRows int
	var backupPath string
	verified := false
	var lastErr error
	for i := len(backups) - 1; i >= 0; i-- {
		candidate := filepath.Join(dir, backups[i])
		backup, err := sql.Open("sqlite", ReadOnlyExistingDSN(candidate))
		if err != nil {
			lastErr = err
			continue
		}
		var blobCols int
		if err := backup.QueryRow(`SELECT count(*) FROM pragma_table_info('ticker_data') WHERE name = 'profiles_blob'`).Scan(&blobCols); err != nil {
			backup.Close()
			lastErr = fmt.Errorf("inspect backup %s: %w", backups[i], err)
			continue
		}
		if blobCols == 0 {
			backup.Close()
			lastErr = fmt.Errorf("backup %s has no profiles_blob to verify against", backups[i])
			continue
		}
		var rows int
		if err := backup.QueryRow(`SELECT count(*) FROM ticker_data WHERE profiles_blob IS NOT NULL AND length(profiles_blob) > 0`).Scan(&rows); err != nil {
			backup.Close()
			lastErr = fmt.Errorf("count backup %s rows: %w", backups[i], err)
			continue
		}
		eps, ladders, err := verifyProfileFile(backup, profileTmp, rows)
		backup.Close()
		if err != nil {
			lastErr = fmt.Errorf("backup %s: %w", backups[i], err)
			continue
		}
		blobRows, endpoints, ladderRows = rows, eps, ladders
		backupPath = candidate
		verified = true
		break
	}
	if !verified {
		if lastErr == nil {
			lastErr = fmt.Errorf("no pre-migration backup found")
		}
		return nil, fmt.Errorf("orphaned profile exists but no backup verifies it: %w", lastErr)
	}

	// Merge any WAL frames into the orphan and leave it in WAL mode before the
	// rename; the loader's read-only PRAGMA journal_mode=WAL requires it.
	tmp, err := sql.Open("sqlite", SQLiteURI(profileTmp))
	if err != nil {
		return nil, fmt.Errorf("open orphaned profile: %w", err)
	}
	if _, err := tmp.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("orphaned profile: set WAL: %w", err)
	}
	if err := CheckpointWAL(tmp); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("orphaned profile: checkpoint: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("orphaned profile: close: %w", err)
	}
	_ = os.Remove(profileTmp + "-wal")
	_ = os.Remove(profileTmp + "-shm")
	if err := os.Rename(profileTmp, profilePath); err != nil {
		return nil, fmt.Errorf("install recovered profile: %w", err)
	}
	return &MigrateReport{
		Path:        chartPath,
		BlobRows:    blobRows,
		Endpoints:   endpoints,
		LadderRows:  ladderRows,
		BackupPath:  backupPath,
		ProfilePath: profilePath,
	}, nil
}

// openAndInspect opens the chart database read-only and fills the detection
// fields of the report. A dry run never checkpoints or otherwise mutates the
// archive; MigrateLegacyChart opens a writable handle after this returns.
// validateBlobs makes the inspection scan and decode every blob to reject a
// flat or corrupt row before reporting the file as migratable. The --apply
// path passes false because migrateBlobsToProfileFile validates each row while
// it writes; the dry-run and InspectLegacyChart pass true.
func openAndInspect(chartPath string, validateBlobs bool) (*MigrateReport, *sql.DB, error) {
	rep := &MigrateReport{Path: chartPath}

	db, cleanup, err := openReadOnlyForTool(chartPath)
	if err != nil {
		return rep, nil, err
	}
	rep.cleanup = cleanup

	var blobCols int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('ticker_data') WHERE name = 'profiles_blob'`).Scan(&blobCols); err != nil {
		db.Close()
		return rep, nil, fmt.Errorf("read schema: %w", err)
	}
	if blobCols == 0 {
		rep.Skipped = "no profiles_blob column"
		profilePath := ProfileDBPath(chartPath)
		if _, err := os.Stat(profilePath); os.IsNotExist(err) {
			if _, err := os.Stat(profilePath + ".migrating"); err == nil {
				rep.OrphanedProfile = true
			}
		}
		return rep, db, nil
	}

	if err := db.QueryRow(`SELECT count(*) FROM ticker_data WHERE profiles_blob IS NOT NULL AND length(profiles_blob) > 0`).Scan(&rep.BlobRows); err != nil {
		db.Close()
		return rep, nil, fmt.Errorf("count blob rows: %w", err)
	}
	if rep.BlobRows == 0 {
		rep.Skipped = "profiles_blob column is empty"
		return rep, db, nil
	}

	profilePath := ProfileDBPath(chartPath)
	if _, err := os.Stat(profilePath); err == nil {
		rep.Skipped = "sibling profile file already exists"
		return rep, db, nil
	}

	if validateBlobs {
		// Validate every blob before reporting migratable; a later flat or
		// corrupt row must be rejected in the dry run too, not only under
		// --apply.
		allRows, err := db.Query(`SELECT timestamp, profiles_blob FROM ticker_data WHERE profiles_blob IS NOT NULL AND length(profiles_blob) > 0 ORDER BY timestamp`)
		if err != nil {
			db.Close()
			return rep, nil, fmt.Errorf("scan blobs: %w", err)
		}
		for allRows.Next() {
			var ts float64
			var blob []byte
			if err := allRows.Scan(&ts, &blob); err != nil {
				allRows.Close()
				db.Close()
				return rep, nil, fmt.Errorf("sample blob: %w", err)
			}
			flat, _, err := validateLegacyBlob(ts, blob)
			if err != nil {
				allRows.Close()
				db.Close()
				return rep, nil, err
			}
			if flat {
				allRows.Close()
				rep.Skipped = errFlatLegacyBlob.Error()
				return rep, db, nil
			}
		}
		if err := allRows.Err(); err != nil {
			allRows.Close()
			db.Close()
			return rep, nil, err
		}
		allRows.Close()
	}

	return rep, db, nil
}

// validateLegacyBlob decodes one blob once and returns its endpoint map, so
// the migration can write the values without decoding the blob a second time.
func validateLegacyBlob(ts float64, blob []byte) (bool, map[string]json.RawMessage, error) {
	endpoints, err := legacyBlobEndpoints(blob)
	if err != nil {
		return false, nil, err
	}
	if profilesAreLegacy(endpoints) {
		return true, nil, nil
	}
	for name, raw := range endpoints {
		if !endpointNameOK(name) {
			return false, nil, fmt.Errorf("profiles_blob at %v has invalid endpoint %q; refusing to drop the column", ts, name)
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
			return false, nil, fmt.Errorf("profiles_blob at %v endpoint %q is not a ladder object; refusing to drop the column", ts, name)
		}
	}
	return false, endpoints, nil
}

// migrateBlobsToProfileFile streams every blob row into the endpoint_profile
// table, writing each endpoint's raw value byte-for-byte.
func migrateBlobsToProfileFile(db *sql.DB, profilePath string) error {
	out, err := sql.Open("sqlite", SQLiteURI(profilePath))
	if err != nil {
		return err
	}
	defer out.Close()
	// The loader opens profiles read-only and runs PRAGMA journal_mode=WAL.
	// A DELETE-mode file rejects that as a write to a read-only database, so
	// the migrated file must be created in WAL mode and checkpointed into the
	// main file before it is renamed into place.
	if _, err := out.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return err
	}
	if err := ensureProfileTable(out); err != nil {
		return err
	}

	rows, err := db.Query(`SELECT timestamp, profiles_blob FROM ticker_data WHERE profiles_blob IS NOT NULL AND length(profiles_blob) > 0 ORDER BY timestamp`)
	if err != nil {
		return err
	}
	defer rows.Close()

	tx, err := out.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO endpoint_profile (timestamp, endpoint, payload) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for rows.Next() {
		var ts float64
		var blob []byte
		if err := rows.Scan(&ts, &blob); err != nil {
			return err
		}
		flat, endpoints, err := validateLegacyBlob(ts, blob)
		if err != nil {
			return err
		}
		if flat {
			return errFlatLegacyBlob
		}
		for name, raw := range endpoints {
			// Compress the endpoint value verbatim; json.Marshal would compact
			// whitespace and make verifyProfileFile reject a valid legacy blob.
			payload, err := gzipRaw(raw)
			if err != nil {
				return err
			}
			if _, err := stmt.Exec(ts, name, payload); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Merge the WAL into the main file before the temp file is renamed; a
	// sibling .migrating-wal left behind would hold the only copy of the rows.
	if err := CheckpointWAL(out); err != nil {
		return err
	}
	return nil
}

// verifyProfileFile confirms the sibling file holds exactly the same
// (timestamp, endpoint, value) triples as the source blobs, byte for byte.
func verifyProfileFile(src *sql.DB, profilePath string, blobRows int) (endpoints, ladderRows int, err error) {
	out, err := sql.Open("sqlite", SQLiteURI(profilePath))
	if err != nil {
		return 0, 0, err
	}
	defer out.Close()

	rows, err := src.Query(`SELECT timestamp, profiles_blob FROM ticker_data WHERE profiles_blob IS NOT NULL AND length(profiles_blob) > 0 ORDER BY timestamp`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()

	want := 0
	for rows.Next() {
		var ts float64
		var blob []byte
		if err := rows.Scan(&ts, &blob); err != nil {
			return 0, 0, err
		}
		endpoints, err := legacyBlobEndpoints(blob)
		if err != nil {
			return 0, 0, err
		}
		for name, raw := range endpoints {
			if !endpointNameOK(name) {
				return 0, 0, fmt.Errorf("invalid endpoint %q in profiles_blob", name)
			}
			want++
			var payload []byte
			err := out.QueryRow(`SELECT payload FROM endpoint_profile WHERE timestamp = ? AND endpoint = ?`, ts, name).Scan(&payload)
			if err != nil {
				return 0, 0, fmt.Errorf("row (%v, %s): %w", ts, name, err)
			}
			got, err := gunzipBytes(payload)
			if err != nil {
				return 0, 0, fmt.Errorf("row (%v, %s) decode: %w", ts, name, err)
			}
			if string(got) != string(raw) {
				return 0, 0, fmt.Errorf("row (%v, %s) mismatch", ts, name)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	var distinct int
	if err := out.QueryRow(`SELECT count(DISTINCT endpoint) FROM endpoint_profile`).Scan(&distinct); err != nil {
		return 0, 0, err
	}
	var total int
	if err := out.QueryRow(`SELECT count(*) FROM endpoint_profile`).Scan(&total); err != nil {
		return 0, 0, err
	}
	if total != want {
		return 0, 0, fmt.Errorf("profile rows = %d, want %d", total, want)
	}
	return distinct, total, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	// Write a synced temp sibling and rename it into place, so a crash or a
	// short read never leaves a truncated destination as the only rollback.
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := io.Copy(tmp, in); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
