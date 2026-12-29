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

func createDirectories(path string, mode os.FileMode) error {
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

// ReadOwnerOnlyFile reads a managed credential without changing its Unix mode.
func ReadOwnerOnlyFile(path string) ([]byte, error) {
	return os.ReadFile(path)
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

// OpenOwnerOnlyAppend reports whether this writer created the file.
func OpenOwnerOnlyAppend(path string) (*os.File, bool, error) {
	const flags = os.O_WRONLY | os.O_APPEND
	file, err := os.OpenFile(path, flags|os.O_CREATE|os.O_EXCL, 0o600)
	if !os.IsExist(err) {
		return file, err == nil, err
	}
	file, err = os.OpenFile(path, flags, 0)
	return file, false, err
}

func createOwnerOnlyDirectoryExclusive(path string) error {
	return os.Mkdir(path, 0o700)
}

// SecretsPermissionProblem says why a secrets file is not private to its
// owner, if it is not.
func SecretsPermissionProblem(path string) (string, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", false, fmt.Errorf("inspect %s: %w", path, err)
	}
	return secretsModeProblem(path, info)
}

func secretsPermissionProblem(file *os.File) (string, bool, error) {
	info, err := file.Stat()
	if err != nil {
		return "", false, err
	}
	return secretsModeProblem(file.Name(), info)
}

func secretsModeProblem(path string, info os.FileInfo) (string, bool, error) {
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s is not a regular file", path)
	}
	mode := info.Mode().Perm()
	if mode&0o077 != 0 {
		return fmt.Sprintf("%s is readable by other users (mode %03o)", path, uint32(mode)), true, nil
	}
	return "", false, nil
}
