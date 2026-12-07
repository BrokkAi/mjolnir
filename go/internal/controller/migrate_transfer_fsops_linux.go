// Port of `available_bytes` of mj-controller/src/migrate/transfer/fsops.rs on Linux.

//go:build linux

package controller

import "golang.org/x/sys/unix"

// availableBytesOn is statvfs's f_bavail * f_frsize for the filesystem holding
// path, saturating; false when statvfs fails.
func availableBytesOn(path string) (uint64, bool) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, false
	}
	// statvfs's f_frsize is statfs's, or the block size where that is unset.
	fragment := uint64(stat.Frsize)
	if fragment == 0 {
		fragment = uint64(stat.Bsize)
	}
	return saturatingMultiply(stat.Bavail, fragment), true
}

func saturatingMultiply(a, b uint64) uint64 {
	if a != 0 && b > ^uint64(0)/a {
		return ^uint64(0)
	}
	return a * b
}
