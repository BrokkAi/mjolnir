//go:build !windows

// Port of mj-controller/src/controller/worktree.rs (platform part).

package controller

import (
	"errors"
	"syscall"
)

// isDirectoryNotEmpty is Rust's `ErrorKind::DirectoryNotEmpty`: `rmdir` found
// something in the directory.
func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY)
}
