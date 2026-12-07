// Port of the `#[cfg(unix)]` inode of mj-controller/src/migrate/pin.rs.

//go:build unix

package controller

import (
	"os"
	"syscall"
)

// walInode is the inode of the WAL file, where the platform has one.
func walInode(metadata os.FileInfo) *uint64 {
	stat, ok := metadata.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	inode := uint64(stat.Ino)
	return &inode
}
