// Port of the `cfg(windows)` parts of mj-core/src/remove_tree.rs.

//go:build windows

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// RemoveDirAll keeps the standard library's removal semantics on Windows: it
// handles directory links, read-only files, and open handles natively. The
// fuse-overlayfs readdir shift this module exists for is a Unix filesystem
// behavior.
func RemoveDirAll(path string) (RemoveOutcome, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case err != nil:
		return RemoveOutcome{}, err
	case !info.IsDir() && info.Mode()&fs.ModeSymlink == 0:
		return RemoveOutcome{}, removeTreeNotADirectory(path)
	}
	err = os.RemoveAll(path)
	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.Errno(145)):
		// ERROR_DIR_NOT_EMPTY (145) is Rust's DirectoryNotEmpty on Windows.
		return removeOutcomeLeftovers(path), nil
	}
	return RemoveOutcome{}, err
}

// RemoveOwnedDirAllChecked uses the Windows remover's read-only handling.
func RemoveOwnedDirAllChecked(path string) error { return RemoveDirAllChecked(path) }

// OpenDirNoFollow opens path as a directory, refusing a link (Go only: Rust
// builds the handle-anchored removals on Unix only; Go's callers compile on
// every platform, and Windows resolves them by path).
func OpenDirNoFollow(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, removeTreeNotADirectory(path)
	}
	return os.Open(path)
}

// RemoveEntryIn removes a file, symlink, or directory name below parent, by
// path on Windows.
func RemoveEntryIn(parent *os.File, name string) (RemoveOutcome, error) {
	path := filepath.Join(parent.Name(), name)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case err != nil:
		return RemoveOutcome{}, err
	case info.IsDir():
		return RemoveDirAll(path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return RemoveOutcome{}, err
	}
	return RemoveOutcomeRemoved, nil
}

// RemoveDirAllIn removes the directory name below parent, by path on
// Windows.
func RemoveDirAllIn(parent *os.File, name string) (RemoveOutcome, error) {
	return RemoveDirAll(filepath.Join(parent.Name(), name))
}
