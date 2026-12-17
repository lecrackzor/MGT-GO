// Command trimprofiles compacts archived profile files to the current storage
// format. It writes trimmed copies to an output directory and never touches the
// originals. Pass --apply to swap a verified copy over its source after backup.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	"market-terminal/internal/database"
)

func main() {
	cadence := flag.Float64("cadence", 5.0, "sample cadence in seconds")
	outDir := flag.String("out", "trimmed-out", "directory that receives the trimmed copies")
	apply := flag.Bool("apply", false, "swap each verified copy over its source (source is backed up to .pre-trim)")
	flag.Parse()

	roots := flag.Args()
	if len(roots) == 0 {
		roots = []string{"."}
	}

	files, walkProblems := collectProfileFiles(roots, *outDir)

	if len(files) == 0 {
		fmt.Println("no *.profiles.db files found")
		if walkProblems > 0 {
			os.Exit(1)
		}
		return
	}

	locks := make(map[string]*database.WriterLock)
	defer func() {
		for _, lock := range locks {
			lock.Release()
		}
	}()
	lockTargets := append([]string{}, roots...)
	lockTargets = append(lockTargets, files...)
	for _, target := range lockTargets {
		lockPath := database.WriterLockPathForTarget(target)
		if _, ok := locks[lockPath]; ok {
			continue
		}
		lock, err := database.AcquireWriterExclusive(lockPath)
		if err != nil {
			for _, held := range locks {
				held.Release()
			}
			fmt.Fprintf(os.Stderr, "ERROR: refusing offline trim while a writer may be active: %v\n", err)
			os.Exit(1)
		}
		locks[lockPath] = lock
	}

	var totalSource, totalDest int64
	var totalDropped, totalDroppedChanged int
	problems := walkProblems
	for i, src := range files {
		dst := destPathFor(*outDir, src, roots)
		if !insideOutDir(*outDir, dst) {
			fmt.Fprintf(os.Stderr, "[%d/%d] %s: skipped (destination escapes --out)\n", i+1, len(files), src)
			problems++
			continue
		}
		if database.SamePath(src, dst) {
			fmt.Fprintf(os.Stderr, "[%d/%d] %s: skipped (destination is the source)\n", i+1, len(files), src)
			problems++
			continue
		}
		report, err := database.TrimProfileFile(src, dst, *cadence)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[%d/%d] %s: ERROR %v\n", i+1, len(files), src, err)
			problems++
			continue
		}
		totalSource += report.SourceBytes
		totalDest += report.DestBytes

		verified := report.IntegrityOK && !reportFailed(report)
		if reportFailed(report) {
			problems++
		}

		fmt.Printf("[%d/%d] %s\n", i+1, len(files), src)
		for _, ep := range report.Endpoints {
			var flags string
			if ep.Mismatch {
				flags += " MISMATCH"
			}
			if ep.Unreadable > 0 {
				flags += fmt.Sprintf(" UNREADABLE=%d", ep.Unreadable)
			}
			totalDropped += ep.DroppedRows
			totalDroppedChanged += ep.DroppedChanged
			if flags != "" || ep.Error != "" {
				fmt.Printf("   %-14s rows=%d kept=%d dropped=%d(diff=%d) unreadable=%d%s %s\n",
					ep.Name, ep.SourceRows, ep.KeptRows, ep.DroppedRows, ep.DroppedChanged, ep.Unreadable, flags, ep.Error)
			} else {
				fmt.Printf("   %-14s rows=%d kept=%d dropped=%d(diff=%d)\n",
					ep.Name, ep.SourceRows, ep.KeptRows, ep.DroppedRows, ep.DroppedChanged)
			}
		}
		fmt.Printf("   integrity=%v  %s -> %s (%.1fx smaller)\n",
			report.IntegrityOK, human(report.SourceBytes), human(report.DestBytes), ratio(report.SourceBytes, report.DestBytes))

		if *apply && verified {
			if err := applySwap(src, dst); err != nil {
				fmt.Fprintf(os.Stderr, "   swap failed: %v\n", err)
				problems++
			} else {
				fmt.Printf("   swapped %s over source\n", filepath.Base(src))
			}
		} else if *apply {
			fmt.Printf("   not swapped: verification failed\n")
		}
	}

	fmt.Printf("\nTOTAL: %d files, %s -> %s (%.1fx smaller), %d dropped (%d differed), %d problems\n",
		len(files), human(totalSource), human(totalDest), ratio(totalSource, totalDest),
		totalDropped, totalDroppedChanged, problems)
	if !*apply {
		fmt.Printf("dry run: trimmed copies are in %q; nothing was replaced.\n", *outDir)
		fmt.Println("review the report, then rerun with --apply to swap verified copies over the originals.")
	}
	if problems > 0 {
		os.Exit(1)
	}
}

// insideOutDir reports whether path lies inside outDir. The output directory
// holds copies from an earlier run; walking it would re-compress those copies
// into out/out and count them twice.
// destPathFor maps a collected source file to its output path, preserving the
// path relative to the input root it was found under. Joining an absolute src
// directly onto --out embeds a volume in the path on Windows (invalid) and
// nests the whole absolute tree under the output directory on Unix.
func destPathFor(outDir, src string, roots []string) string {
	absSrc, err := filepath.Abs(src)
	if err != nil {
		absSrc = src
	}
	if resolved, rerr := filepath.EvalSymlinks(absSrc); rerr == nil {
		absSrc = resolved
	}
	for _, root := range roots {
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		absRoot, rerr := filepath.Abs(root)
		if rerr != nil {
			absRoot = root
		}
		if resolved, e := filepath.EvalSymlinks(absRoot); e == nil {
			absRoot = resolved
		}
		if !info.IsDir() {
			if database.SamePath(absRoot, absSrc) {
				return filepath.Join(outDir, filepath.Base(src))
			}
			continue
		}
		rel, rerr := filepath.Rel(absRoot, absSrc)
		if rerr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		return filepath.Join(outDir, rel)
	}
	return filepath.Join(outDir, filepath.Base(src))
}

func insideOutDir(outDir, path string) bool {
	outAbs, err := filepath.Abs(outDir)
	if err != nil || outAbs == "" {
		return false
	}
	outAbs = resolveLongestExisting(outAbs)
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	abs = resolveLongestExisting(abs)
	// filepath.Rel handles a filesystem root (no "//" prefix to get wrong) and
	// compares Windows path elements case-insensitively.
	rel, err := filepath.Rel(outAbs, abs)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// resolveLongestExisting resolves symlinks in the longest existing ancestor
// and re-appends the not-yet-created tail, so a destination that does not
// exist yet still compares against the resolved output root.
func resolveLongestExisting(path string) string {
	current := path
	var tail string
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			if tail == "" {
				return resolved
			}
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return path
		}
		if tail == "" {
			tail = filepath.Base(current)
		} else {
			tail = filepath.Join(filepath.Base(current), tail)
		}
		current = parent
	}
}

// collectProfileFiles walks each root directory for *.profiles.db files. A
// symlinked directory root is resolved first: os.Stat says it is a directory,
// but filepath.Walk uses Lstat on the root and would silently walk nothing.
func collectProfileFiles(roots []string, outDir string) ([]string, int) {
	insideOut := func(path string) bool { return insideOutDir(outDir, path) }

	var files []string
	var walkProblems int
	for _, root := range roots {
		info, err := os.Stat(root)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", root, err)
			walkProblems++
			continue
		}
		if !info.IsDir() {
			if strings.HasSuffix(strings.ToLower(root), ".profiles.db") {
				files = append(files, root)
			}
			continue
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: resolve root: %v\n", root, err)
			walkProblems++
			continue
		}
		root = resolved
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				fmt.Fprintf(os.Stderr, "walk %s: %v\n", path, err)
				walkProblems++
				return nil
			}
			if info.IsDir() {
				if insideOut(path) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(strings.ToLower(path), ".profiles.db") && !insideOut(path) {
				files = append(files, path)
			}
			return nil
		})
	}
	return files, walkProblems
}

func reportFailed(r *database.TrimReport) bool {
	if !r.IntegrityOK {
		return true
	}
	for _, ep := range r.Endpoints {
		if ep.Mismatch || ep.Error != "" || ep.Unreadable > 0 {
			return true
		}
	}
	return false
}

func applySwap(src, dst string) error {
	backup := src + ".pre-trim"
	if _, err := os.Stat(backup); err == nil {
		return fmt.Errorf("backup already exists: %s", backup)
	}
	// A committed row can live only in a sidecar. If either file still has WAL
	// frames, swapping only the .db file would apply the source's old WAL to the
	// trimmed database (or lose the trimmed WAL). Refuse rather than corrupt.
	if err := checkpointForSwap(dst); err != nil {
		return fmt.Errorf("checkpoint trimmed copy: %w", err)
	}
	if err := checkpointForSwap(src); err != nil {
		return fmt.Errorf("checkpoint source (close the app and archive run first): %w", err)
	}
	if err := removeEmptySidecars(src); err != nil {
		return err
	}
	if err := removeEmptySidecars(dst); err != nil {
		return err
	}
	// Stage the verified copy beside src so the final rename stays on src's
	// volume even when --out is on another drive/mount.
	staged, err := os.CreateTemp(filepath.Dir(src), filepath.Base(src)+".trim-*")
	if err != nil {
		return err
	}
	stagedPath := staged.Name()
	cleanup := func() {
		_ = staged.Close()
		_ = os.Remove(stagedPath)
	}
	in, err := os.Open(dst)
	if err != nil {
		cleanup()
		return err
	}
	_, copyErr := io.Copy(staged, in)
	closeErr := in.Close()
	if copyErr != nil {
		cleanup()
		return copyErr
	}
	if closeErr != nil {
		cleanup()
		return closeErr
	}
	if info, statErr := os.Stat(dst); statErr == nil {
		_ = os.Chmod(stagedPath, info.Mode().Perm())
	}
	if err := staged.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := staged.Close(); err != nil {
		_ = os.Remove(stagedPath)
		return err
	}
	if err := os.Rename(src, backup); err != nil {
		_ = os.Remove(stagedPath)
		return err
	}
	if err := os.Rename(stagedPath, src); err != nil {
		_ = os.Rename(backup, src)
		_ = os.Remove(stagedPath)
		return err
	}
	_ = os.Remove(dst)
	return nil
}

// checkpointForSwap opens path read-write, verifies a full TRUNCATE checkpoint
// and closes the handle before any file is renamed.
func checkpointForSwap(path string) error {
	db, err := sql.Open("sqlite", database.WritableDSN(path))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`PRAGMA busy_timeout=10000`); err != nil {
		return err
	}
	return database.CheckpointWAL(db)
}

// removeEmptySidecars removes zero-length WAL/SHM/journal files. A non-empty
// sidecar after a verified checkpoint would mean committed data is outside the
// main file, so the swap is refused.
func removeEmptySidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		sidecar := path + suffix
		info, err := os.Stat(sidecar)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Size() > 0 {
			return fmt.Errorf("%s still holds %d bytes after checkpoint", sidecar, info.Size())
		}
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func ratio(before, after int64) float64 {
	if after == 0 {
		return 0
	}
	return float64(before) / float64(after)
}
