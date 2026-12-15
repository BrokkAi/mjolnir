//go:build windows

package targets

import (
	"errors"

	"golang.org/x/sys/windows"
)

func makeManagedTreeWritable(string) error { return nil }

// isDirectoryNotEmpty is Rust's `ErrorKind::DirectoryNotEmpty`, which std maps
// from ERROR_DIR_NOT_EMPTY: `rmdir` found something in the directory.
func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}
