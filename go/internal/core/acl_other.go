//go:build !windows

package core

import (
	"fmt"
	"os"
)

// CreateOwnerOnlyTempDir creates a private temporary directory.
func CreateOwnerOnlyTempDir(parent, prefix string) (string, error) {
	return os.MkdirTemp(parent, prefix)
}

func createDirectories(path string, mode os.FileMode, _ bool) error {
	return os.MkdirAll(path, mode)
}

// CreateOwnerOnlyFile creates a new private file for writing.
func CreateOwnerOnlyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

// OpenOwnerOnlyFile opens a private file for writing, creating it if missing.
func OpenOwnerOnlyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
}

// CheckOwnerOnlyPath verifies the expected private mode on a file or directory.
func CheckOwnerOnlyPath(path string, want os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if mode := info.Mode().Perm(); mode != want {
		return fmt.Errorf("%s mode = %o, want %o", path, mode, want)
	}
	return nil
}

// RestrictExistingPrivateFile is only needed for files created by earlier
// Windows versions that relied on the profile's inherited permissions.
func RestrictExistingPrivateFile(string) error { return nil }
