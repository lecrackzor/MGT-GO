package database

// Offline compaction for archived profile files. A file is copied, its ladder
// chains are replayed and downsample-re-encoded to the current format, and the
// result is verified before it is ever swapped over the original. The source is
// never opened for writing.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// SamePath reports whether a and b name the same file path after cleaning and
// resolving to absolute paths (case-insensitively on Windows).
func SamePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	if errA == nil {
		a = absA
	}
	absB, errB := filepath.Abs(b)
	if errB == nil {
		b = absB
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	if runtime.GOOS == "windows" && strings.EqualFold(a, b) {
		return true
	}
	// Catch symlink and hardlink aliases: os.Stat follows links and SameFile
	// compares the underlying file. Lexical equality alone let a trim delete
	// the source through a symlinked --out tree.
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(infoA, infoB)
	}
	return false
}

// TrimReport is the result of compacting one profile file.
type TrimReport struct {
	Source      string
	Dest        string
	SourceBytes int64
	DestBytes   int64
	FillRows    int
	Fill2Rows   int
	IntegrityOK bool
	Endpoints   []TrimEndpoint
}

// TrimEndpoint is the per-endpoint breakdown of one compaction.
type TrimEndpoint struct {
	Name            string
	SourceRows      int   // gzipped rows read from the source
	Reconstructible int   // rows whose full ladder could be replayed
	Unreadable      int   // rows whose chain was broken and could not be replayed
	KeptRows        int   // rows written after cadence downsampling and dedupe
	DroppedRows     int   // rows discarded by the cadence
	DroppedChanged  int   // dropped rows whose ladder differed from the last kept one
	SourcePayload   int64 // gzipped bytes read
	DestPayload     int64 // gzipped bytes written
	Mismatch        bool  // a kept sample did not reconstruct exactly
	Error           string
}

// TrimProfileFile copies src to dst, replaying each endpoint's ladder chain and
// re-encoding it at cadence seconds. The fill table, when present, is copied
// verbatim. The source is left untouched.
func TrimProfileFile(src, dst string, cadence float64) (*TrimReport, error) {
	if cadence <= 0 {
		cadence = 5.0
	}
	if SamePath(src, dst) {
		return nil, fmt.Errorf("source and destination are the same file: %s", src)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		return nil, fmt.Errorf("stat source: %w", err)
	}

	read, cleanup, err := openReadOnlyForTool(src)
	if err != nil {
		return nil, fmt.Errorf("open source: %w", err)
	}
	defer cleanup()

	// A recovered-only day has only fill tables; listProfileEndpoints would
	// return fill endpoints that trimEndpoint cannot read from
	// endpoint_profile, failing the whole file. Trim the live table only when
	// it exists and still copy the fill tables below.
	liveExists, err := tableExists(read, "endpoint_profile")
	if err != nil {
		return nil, fmt.Errorf("check endpoint_profile table: %w", err)
	}
	var endpoints []string
	if liveExists {
		endpoints, err = listProfileEndpoints(read, nil)
		if err != nil {
			return nil, fmt.Errorf("list endpoints: %w", err)
		}
	}

	if dir := filepath.Dir(dst); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create dest dir: %w", err)
		}
	}

	// A previous dry run leaves its copy here, and the intended flow is to
	// review that report and then rerun the same command with --apply. That
	// rerun rewrites this destination, so start from an empty one: the copy is
	// rebuilt from the source, never appended to or reused.
	for _, stale := range []string{dst, dst + "-wal", dst + "-shm", dst + "-journal"} {
		if err := os.Remove(stale); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove previous dest: %w", err)
		}
	}

	out, err := sql.Open("sqlite", WritableDSN(dst))
	if err != nil {
		return nil, fmt.Errorf("open dest: %w", err)
	}
	out.SetMaxOpenConns(1)
	defer out.Close()

	if liveExists {
		if _, err := out.Exec(`
			CREATE TABLE endpoint_profile (
				timestamp REAL,
				endpoint TEXT,
				payload BLOB,
				PRIMARY KEY (timestamp, endpoint)
			) WITHOUT ROWID`); err != nil {
			return nil, fmt.Errorf("create dest table: %w", err)
		}
		if _, err := out.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_ep_ts ON endpoint_profile(endpoint, timestamp)`); err != nil {
			return nil, fmt.Errorf("create dest index: %w", err)
		}
	}

	report := &TrimReport{Source: src, Dest: dst, SourceBytes: srcInfo.Size()}

	// One transaction for the whole file: per-row autocommit would fsync on
	// every ladder, which is far too slow for a 300k-row archive.
	tx, err := out.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin dest transaction: %w", err)
	}
	defer tx.Rollback()

	if liveExists {
		stmt, err := tx.Prepare(`INSERT INTO endpoint_profile VALUES (?, ?, ?)`)
		if err != nil {
			return nil, fmt.Errorf("prepare dest insert: %w", err)
		}
		sort.Strings(endpoints)
		for _, endpoint := range endpoints {
			report.Endpoints = append(report.Endpoints, trimEndpoint(read, stmt, endpoint, cadence))
		}
		stmt.Close()
	}

	// The fill table is already normalized full ladders; copy it unchanged.
	fillExists, err := tableExists(read, "endpoint_profile_fill")
	if err != nil {
		return nil, fmt.Errorf("check fill table: %w", err)
	}
	if fillExists {
		if _, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS endpoint_profile_fill (
				timestamp REAL NOT NULL,
				endpoint TEXT NOT NULL,
				payload BLOB NOT NULL,
				PRIMARY KEY (timestamp, endpoint)
			) WITHOUT ROWID`); err != nil {
			return nil, fmt.Errorf("create fill table: %w", err)
		}
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_fill_ep_ts ON endpoint_profile_fill(endpoint, timestamp)`); err != nil {
			return nil, fmt.Errorf("create fill index: %w", err)
		}
		fillStmt, err := tx.Prepare(`INSERT INTO endpoint_profile_fill VALUES (?, ?, ?)`)
		if err != nil {
			return nil, fmt.Errorf("prepare fill insert: %w", err)
		}
		rows, err := read.Query(`SELECT timestamp, endpoint, payload FROM endpoint_profile_fill`)
		if err != nil {
			fillStmt.Close()
			return nil, fmt.Errorf("read fill: %w", err)
		}
		for rows.Next() {
			var ts float64
			var endpoint string
			var payload []byte
			if err := rows.Scan(&ts, &endpoint, &payload); err != nil {
				rows.Close()
				fillStmt.Close()
				return nil, fmt.Errorf("scan fill: %w", err)
			}
			if _, err := fillStmt.Exec(ts, endpoint, payload); err != nil {
				rows.Close()
				fillStmt.Close()
				return nil, fmt.Errorf("copy fill: %w", err)
			}
			report.FillRows++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			fillStmt.Close()
			return nil, fmt.Errorf("read fill rows: %w", err)
		}
		rows.Close()
		fillStmt.Close()
	}

	// Revamp's tagged fill chains are copied verbatim too: a trim must not drop
	// the recovered ladders that only fill2 holds.
	fill2Exists, err := tableExists(read, "endpoint_profile_fill2")
	if err != nil {
		return nil, fmt.Errorf("check fill2 table: %w", err)
	}
	if fill2Exists {
		if _, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS endpoint_profile_fill2 (
				timestamp REAL NOT NULL,
				endpoint TEXT NOT NULL,
				chain INTEGER NOT NULL,
				payload BLOB NOT NULL,
				PRIMARY KEY (timestamp, endpoint)
			) WITHOUT ROWID`); err != nil {
			return nil, fmt.Errorf("create fill2 table: %w", err)
		}
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_fill2_ep_chain_ts ON endpoint_profile_fill2(endpoint, chain, timestamp)`); err != nil {
			return nil, fmt.Errorf("create fill2 chain index: %w", err)
		}
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_fill2_ep_ts ON endpoint_profile_fill2(endpoint, timestamp)`); err != nil {
			return nil, fmt.Errorf("create fill2 index: %w", err)
		}
		fillStmt, err := tx.Prepare(`INSERT INTO endpoint_profile_fill2 VALUES (?, ?, ?, ?)`)
		if err != nil {
			return nil, fmt.Errorf("prepare fill2 insert: %w", err)
		}
		rows, err := read.Query(`SELECT timestamp, endpoint, chain, payload FROM endpoint_profile_fill2`)
		if err != nil {
			fillStmt.Close()
			return nil, fmt.Errorf("read fill2: %w", err)
		}
		for rows.Next() {
			var ts float64
			var endpoint string
			var chain int64
			var payload []byte
			if err := rows.Scan(&ts, &endpoint, &chain, &payload); err != nil {
				rows.Close()
				fillStmt.Close()
				return nil, fmt.Errorf("scan fill2: %w", err)
			}
			if _, err := fillStmt.Exec(ts, endpoint, chain, payload); err != nil {
				rows.Close()
				fillStmt.Close()
				return nil, fmt.Errorf("copy fill2: %w", err)
			}
			report.Fill2Rows++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			fillStmt.Close()
			return nil, fmt.Errorf("read fill2 rows: %w", err)
		}
		rows.Close()
		fillStmt.Close()
	}

	// endpoint_seen carries per-endpoint vendor/fetch times used for layer-age
	// and staleness notes. Trimming used to drop it, losing that evidence.
	seenExists, err := tableExists(read, "endpoint_seen")
	if err != nil {
		return nil, fmt.Errorf("check endpoint_seen table: %w", err)
	}
	if seenExists {
		if _, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS endpoint_seen (
				endpoint TEXT PRIMARY KEY,
				vendor_ts REAL NOT NULL,
				fetched_at REAL NOT NULL
			) WITHOUT ROWID`); err != nil {
			return nil, fmt.Errorf("create endpoint_seen table: %w", err)
		}
		rows, err := read.Query(`SELECT endpoint, vendor_ts, fetched_at FROM endpoint_seen`)
		if err != nil {
			return nil, fmt.Errorf("read endpoint_seen: %w", err)
		}
		seenStmt, err := tx.Prepare(`INSERT INTO endpoint_seen (endpoint, vendor_ts, fetched_at) VALUES (?, ?, ?)`)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("prepare endpoint_seen insert: %w", err)
		}
		for rows.Next() {
			var endpoint string
			var vendorTS, fetchedAt float64
			if err := rows.Scan(&endpoint, &vendorTS, &fetchedAt); err != nil {
				rows.Close()
				seenStmt.Close()
				return nil, fmt.Errorf("scan endpoint_seen: %w", err)
			}
			if _, err := seenStmt.Exec(endpoint, vendorTS, fetchedAt); err != nil {
				rows.Close()
				seenStmt.Close()
				return nil, fmt.Errorf("copy endpoint_seen: %w", err)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			seenStmt.Close()
			return nil, fmt.Errorf("read endpoint_seen rows: %w", err)
		}
		rows.Close()
		seenStmt.Close()
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit dest: %w", err)
	}

	// The app opens a profile file read-only and then sets journal_mode=WAL to
	// match the live writer. That pragma only succeeds on a read-only handle
	// when the file is already WAL, so the copy must be left in WAL or every
	// swapped day becomes unreadable.
	var mode string
	if err := out.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return nil, fmt.Errorf("set dest journal mode: %w", err)
	}
	if strings.ToLower(mode) != "wal" {
		return nil, fmt.Errorf("dest journal mode is %q, want wal", mode)
	}

	var integrity string
	if err := out.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return nil, fmt.Errorf("integrity check: %w", err)
	}
	report.IntegrityOK = integrity == "ok"

	if err := out.Close(); err != nil {
		return nil, fmt.Errorf("close dest: %w", err)
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		return nil, fmt.Errorf("stat dest: %w", err)
	}
	report.DestBytes = dstInfo.Size()
	return report, nil
}

func trimEndpoint(read *sql.DB, stmt *sql.Stmt, endpoint string, cadence float64) TrimEndpoint {
	ep := TrimEndpoint{Name: endpoint}
	rows, err := read.Query(`SELECT timestamp, payload FROM endpoint_profile WHERE endpoint = ? ORDER BY timestamp ASC`, endpoint)
	if err != nil {
		ep.Error = err.Error()
		return ep
	}
	defer rows.Close()

	// Reconstruct, downsample, encode, replay and insert each row in one pass.
	// Buffering every reconstructed full ladder first held hundreds of MB per
	// endpoint on 1-second legacy archives.
	var cur []byte
	var prev, replay []byte
	chain := 0
	lastKept := -1e18
	var lastKeptRaw []byte
	for rows.Next() {
		var ts float64
		var payload []byte
		if err := rows.Scan(&ts, &payload); err != nil {
			ep.Error = err.Error()
			return ep
		}
		ep.SourceRows++
		ep.SourcePayload += int64(len(payload))
		raw, err := gunzipBytes(payload)
		if err != nil {
			ep.Unreadable++
			cur = nil
			continue
		}
		if isProfileDelta(raw) {
			if cur == nil {
				ep.Unreadable++
				continue
			}
			merged, err := applyProfileDelta(cur, raw)
			if err != nil {
				ep.Unreadable++
				cur = nil
				continue
			}
			cur = merged
		} else {
			cur = raw
		}
		ep.Reconstructible++
		if ts-lastKept < cadence-profileSampleSlack {
			ep.DroppedRows++
			if lastKeptRaw != nil && !bytes.Equal(compact(lastKeptRaw), compact(cur)) {
				ep.DroppedChanged++
			}
			continue
		}
		next := normalizeProfile(cur)
		stored, nextChain, skip, err := encodeProfile(prev, chain, next)
		if err != nil {
			ep.Error = err.Error()
			return ep
		}
		prev, chain = next, nextChain

		// Replay what we just encoded and confirm it reconstructs the
		// normalized snapshot exactly. This proves the rewrite is lossless.
		if stored != nil {
			if isProfileDelta(stored) {
				merged, err := applyProfileDelta(replay, stored)
				if err != nil {
					ep.Mismatch = true
				} else {
					replay = merged
				}
			} else {
				replay = stored
			}
		}
		if !bytes.Equal(stripProfileMeta(replay), stripProfileMeta(next)) {
			ep.Mismatch = true
		}

		lastKept = ts
		lastKeptRaw = append([]byte(nil), cur...)
		if skip {
			continue
		}
		outPayload, err := gzipJSON(json.RawMessage(stored))
		if err != nil {
			ep.Error = err.Error()
			return ep
		}
		if _, err := stmt.Exec(ts, endpoint, outPayload); err != nil {
			ep.Error = err.Error()
			return ep
		}
		ep.KeptRows++
		ep.DestPayload += int64(len(outPayload))
	}
	if err := rows.Err(); err != nil {
		ep.Error = err.Error()
		return ep
	}
	return ep
}

func tableExists(db *sql.DB, name string) (bool, error) {
	var got string
	err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name = ?`, name).Scan(&got)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
