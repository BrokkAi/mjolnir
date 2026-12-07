// Port of the `#[cfg(not(unix))]` inode of mj-controller/src/migrate/pin.rs.

//go:build !unix

package controller

import "os"

// walInode is None where the platform has no inode.
func walInode(metadata os.FileInfo) *uint64 {
	return nil
}
