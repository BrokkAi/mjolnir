//go:build !windows

package brokksessionwiki

// longPathName is path: only Windows has 8.3 short names.
func longPathName(path string) string { return path }
