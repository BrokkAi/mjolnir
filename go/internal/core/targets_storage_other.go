//go:build !windows

package core

// CheckToolCacheFilesystem is already performed by the controller on
// POSIX hosts before it publishes either cache directory.
func CheckToolCacheFilesystem(string) error { return nil }
