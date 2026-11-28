//go:build !windows

package platform

// Hide has nothing to do outside Windows, where the process is started from a
// terminal the user controls.
func Hide() {}
