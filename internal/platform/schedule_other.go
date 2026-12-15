//go:build !windows && !linux

package platform

import "fmt"

// SyncAutoStart reports that the pre-open launch task is Windows-only.
func SyncAutoStart(enabled bool) error {
	if !enabled {
		return nil
	}
	return fmt.Errorf("start before the open is not supported on this platform (Windows and Linux are supported)")
}

// SyncArchive reports that the headless archive task is Windows-only.
func SyncArchive(enabled bool, timeStr string) error {
	if !enabled {
		return nil
	}
	return fmt.Errorf("the scheduled archive run is not supported on this platform (Windows and Linux are supported)")
}
