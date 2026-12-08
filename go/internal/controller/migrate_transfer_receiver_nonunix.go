// Port of the `#[cfg(not(unix))]` parts of mj-controller/src/migrate/transfer/receiver.rs.

//go:build !unix

package controller

import "os"

// fileIdentityOf is None where the platform has no device and inode.
func fileIdentityOf(metadata os.FileInfo) (fileIdentity, bool) {
	return fileIdentity{}, false
}

// lockFileIsCurrent is always true where the platform has no inode to compare.
func lockFileIsCurrent(file *os.File, path string) (bool, error) {
	return true, nil
}
