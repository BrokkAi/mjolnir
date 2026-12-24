//go:build !windows

package core

// heldByAnotherProcess is always false: only Windows refuses an operation
// because another process holds the file open.
func heldByAnotherProcess(error) bool { return false }
