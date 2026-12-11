//go:build !windows

package targets

// heldByAnotherProcess is false off Windows: only a Windows controller has
// local Windows roots, and a POSIX removal is not refused for an open file.
func heldByAnotherProcess(error) bool { return false }
