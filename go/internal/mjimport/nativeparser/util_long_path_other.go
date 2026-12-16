//go:build !windows

package nativeparser

// longPathName is path: only Windows has 8.3 short names.
func longPathName(path string) string { return path }
