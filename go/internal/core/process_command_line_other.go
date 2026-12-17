//go:build !linux && !darwin && !windows

package core

// ProcessCommandLine has no reader here: every process reads as unreadable.
func ProcessCommandLine(uint32) ([]string, bool) { return nil, false }
