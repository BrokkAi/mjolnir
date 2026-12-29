//go:build !windows

package core

func isWindowsDiskFull(error) bool { return false }
