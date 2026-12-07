// Port of `available_bytes` of mj-controller/src/migrate/transfer/fsops.rs on macOS.

//go:build darwin

package controller

import "golang.org/x/sys/unix"

// availableBytesOn is statvfs's f_bavail * f_frsize for the filesystem holding
// path, saturating; false when statfs fails. macOS reports its fragment size
// as the block size.
func availableBytesOn(path string) (uint64, bool) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, false
	}
	fragment := uint64(stat.Bsize)
	if stat.Bavail != 0 && fragment > ^uint64(0)/stat.Bavail {
		return ^uint64(0), true
	}
	return stat.Bavail * fragment, true
}
