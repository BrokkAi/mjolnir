//go:build !windows

package core

// RetryWhileBusy runs operation once: only Windows refuses one because another
// process holds the file open.
func RetryWhileBusy(operation func() error) error { return operation() }
