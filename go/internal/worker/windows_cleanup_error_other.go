//go:build !windows

package worker

func windowsCleanupHeld(error) bool { return false }
