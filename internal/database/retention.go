package database

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"market-terminal/internal/utils"
)

// dayFolderLayout is the "01.02.2006" suffix of a day folder name.
const dayFolderLayout = "01.02.2006"

// FreeBytes returns how many bytes are free on the volume that holds path.
func FreeBytes(path string) (int64, error) {
	// The stat call needs a path that exists; walk up to the nearest existing
	// ancestor so a day folder that has not been created yet still resolves.
	for probe := filepath.Clean(path); ; probe = filepath.Dir(probe) {
		info, err := os.Stat(probe)
		if err == nil && info.IsDir() {
			return freeBytesOnVolume(probe)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return 0, fmt.Errorf("no existing ancestor for %s", path)
		}
	}
}

// DiskWatermarkStatus reports whether the archive pass may start given the
// configured free-space floor. A floor of 0 or less disables the check: the
// pass always starts, and a pause marker left by an earlier run is cleared by
// the gate on the same check. It never deletes anything: a full disk is a
// reason to stop writing, not to prune silently.
func DiskWatermarkStatus(dataDir string, minFreeGB int) (ok bool, freeGB float64, minGB int, err error) {
	if minFreeGB <= 0 {
		return true, 0, 0, nil
	}
	free, err := FreeBytes(DataRoot(dataDir))
	if err != nil {
		return false, 0, minFreeGB, err
	}
	freeGB = float64(free) / (1 << 30)
	return freeGB >= float64(minFreeGB), freeGB, minFreeGB, nil
}

// PruneOldDays removes whole day folders older than keepDays and returns the
// folders it removed. keepDays <= 0 keeps everything. The current market date
// is never removed, and a folder is only removed when its name parses as a day
// folder for this data root, so an unrelated directory is left alone.
func PruneOldDays(dataDir string, keepDays int, now time.Time) ([]string, error) {
	if keepDays <= 0 {
		return nil, nil
	}
	root := DataRoot(dataDir)
	parent := filepath.Dir(root)
	prefix := filepath.Base(root) + " "

	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	location := utils.GetMarketTimezone()
	nowET := now.In(location)
	// Use the market session date (08:30 ET rollover, weekend/holiday rollback),
	// then normalize to ET midnight before subtracting keepDays. The raw
	// calendar date shifted the cutoff forward before the rollover and on
	// weekends, which could delete the current session's folder.
	marketDate := utils.GetMarketDateForDate(nowET)
	today := time.Date(marketDate.Year(), marketDate.Month(), marketDate.Day(), 0, 0, 0, 0, location)
	cutoff := today.AddDate(0, 0, -keepDays)

	var removed []string
	for _, entry := range entries {
		if !entry.IsDir() || !hasPrefixFold(entry.Name(), prefix) {
			continue
		}
		// Slice by the matched prefix length; TrimPrefix is case-sensitive and
		// would leave the whole name on a differently-cased Windows root.
		stamp := entry.Name()[len(prefix):]
		day, parseErr := time.ParseInLocation(dayFolderLayout, stamp, location)
		if parseErr != nil {
			continue
		}
		if !day.Before(cutoff) {
			continue
		}
		// Belt and braces: never remove the session being written right now.
		if day.Format(dayFolderLayout) == today.Format(dayFolderLayout) {
			continue
		}
		full := filepath.Join(parent, entry.Name())
		// filepath.Dir handles a relative root (".") and a filesystem root
		// ("/", "C:\") correctly; comparing string prefixes rejected every
		// candidate for those roots and silently disabled retention.
		if filepath.Dir(full) != filepath.Clean(parent) {
			continue
		}
		if err := os.RemoveAll(full); err != nil {
			return removed, fmt.Errorf("failed to prune %s: %w", full, err)
		}
		removed = append(removed, entry.Name())
	}
	return removed, nil
}
