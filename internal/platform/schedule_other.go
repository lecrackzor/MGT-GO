//go:build !windows

package platform

import "fmt"

// SyncAutoStart reports that the pre-open launch task is Windows-only.
func SyncAutoStart(enabled bool) error {
	if !enabled {
		return nil
	}
	return fmt.Errorf("start before the open is only available on Windows")
}

// SyncArchive reports that the headless archive task is Windows-only.
func SyncArchive(enabled bool, timeStr string) error {
	if !enabled {
		return nil
	}
	return fmt.Errorf("the scheduled archive run is only available on Windows")
}
