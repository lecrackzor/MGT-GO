// Command migrate-legacy moves the legacy profiles_blob column out of archived
// chart databases into the sibling .profiles.db file, then drops the column.
// It runs as a dry run by default; pass --apply to write. Each migrated chart
// file keeps a .pre-migrate backup of the original until you delete it.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	"market-terminal/internal/database"
)

func main() {
	apply := flag.Bool("apply", false, "migrate (backups are kept as .pre-migrate)")
	flag.Parse()

	roots := flag.Args()
	if len(roots) == 0 {
		roots = []string{"."}
	}

	files, walkProblems := collectChartFiles(roots)

	migrated, skipped, problems := 0, 0, walkProblems
	if *apply {
		var locks []*database.WriterLock
		seen := make(map[string]bool)
		for _, path := range files {
			lockPath := database.WriterLockPathForTarget(path)
			if seen[lockPath] {
				continue
			}
			seen[lockPath] = true
			lock, err := database.AcquireWriterExclusive(lockPath)
			if err != nil {
				for _, held := range locks {
					held.Release()
				}
				fmt.Fprintf(os.Stderr, "ERROR: refusing migration while a writer may be active: %v\n", err)
				os.Exit(1)
			}
			locks = append(locks, lock)
		}
		defer func() {
			for _, lock := range locks {
				lock.Release()
			}
		}()
	}
	for i, path := range files {
		if *apply {
			rep, err := database.MigrateLegacyChart(path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[%d/%d] %s: ERROR %v\n", i+1, len(files), path, err)
				problems++
				continue
			}
			if rep.Skipped != "" && !rep.OrphanedProfile {
				skipped++
				continue
			}
			if rep.Skipped != "" {
				fmt.Fprintf(os.Stderr, "[%d/%d] %s: ERROR %s\n", i+1, len(files), path, rep.Skipped)
				problems++
				continue
			}
			fmt.Printf("[%d/%d] %s  %d blob rows -> %d ladder rows across %d endpoints (backup: %s)\n",
				i+1, len(files), path, rep.BlobRows, rep.LadderRows, rep.Endpoints, filepath.Base(rep.BackupPath))
			migrated++
			continue
		}
		rep, err := database.InspectLegacyChart(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[%d/%d] %s: ERROR %v\n", i+1, len(files), path, err)
			problems++
			continue
		}
		if rep.Skipped != "" && !rep.OrphanedProfile {
			skipped++
			continue // already clean or unmigratable; not counted as a problem
		}
		if rep.OrphanedProfile {
			fmt.Printf("[%d/%d] %s  (would recover orphaned .migrating profile)\n", i+1, len(files), path)
		} else {
			fmt.Printf("[%d/%d] %s  (would migrate %d blob rows)\n", i+1, len(files), path, rep.BlobRows)
		}
		migrated++
	}

	// The classification loop above already counted every migrated/skipped
	// file; a second inspection pass would only double the I/O.
	if !*apply {
		fmt.Printf("\nDRY RUN: %d chart DBs would be migrated. Rerun with --apply to write.\n", migrated)
	} else {
		fmt.Printf("\nDONE: %d migrated, %d skipped (flat or already clean), %d problems.\n", migrated, skipped, problems)
	}
	if problems > 0 {
		os.Exit(1)
	}
}

// collectChartFiles walks each root directory for chart DBs. A symlinked
// directory root is resolved first: os.Stat follows the link and says it is a
// directory, but filepath.Walk uses Lstat on the root and would walk nothing.
func collectChartFiles(roots []string) ([]string, int) {
	var files []string
	walkProblems := 0
	for _, root := range roots {
		info, err := os.Stat(root)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", root, err)
			walkProblems++
			continue
		}
		if !info.IsDir() {
			if isChartDB(root) {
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
				return nil
			}
			if isChartDB(path) {
				files = append(files, path)
			}
			return nil
		})
	}
	return files, walkProblems
}

func isChartDB(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".db") &&
		!strings.HasSuffix(lower, ".profiles.db") &&
		!strings.HasSuffix(lower, ".pre-migrate")
}
