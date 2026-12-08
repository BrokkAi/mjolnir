//go:build windows

// Port of mj-controller/src/controller/worktree.rs (platform part).

package controller

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isDirectoryNotEmpty is Rust's `ErrorKind::DirectoryNotEmpty`, which std maps
// from ERROR_DIR_NOT_EMPTY: `rmdir` found something in the directory.
func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}
