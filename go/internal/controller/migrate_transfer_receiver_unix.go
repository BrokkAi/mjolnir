// Port of the `#[cfg(unix)]` parts of mj-controller/src/migrate/transfer/receiver.rs.

//go:build unix

package controller

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// fileIdentityOf is the device and inode of a path. The device is widened
// to 64 bits; a platform whose device number is narrower still gives the
// same answer for the same file.
func fileIdentityOf(metadata os.FileInfo) (fileIdentity, bool) {
	stat, ok := metadata.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, false
	}
	return fileIdentity{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)}, true
}

// lockFileIsCurrent is whether `path` still names the file the lock was
// taken on.
func lockFileIsCurrent(file *os.File, path string) (bool, error) {
	onDisk, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	held, err := file.Stat()
	if err != nil {
		return false, err
	}
	onDiskStat, onDiskOK := onDisk.Sys().(*syscall.Stat_t)
	heldStat, heldOK := held.Sys().(*syscall.Stat_t)
	if !onDiskOK || !heldOK {
		return true, nil
	}
	return uint64(onDiskStat.Ino) == uint64(heldStat.Ino), nil
}
