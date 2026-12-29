package core

import (
	"errors"

	"golang.org/x/sys/windows"
)

// pathNameUnusable is the Windows half of PathAbsent. Windows refuses a name
// no file can have, such as a URL's `https:` component, with
// ERROR_INVALID_NAME, and a path through a file with ERROR_DIRECTORY, ENOTDIR
// elsewhere; Go maps neither to fs.ErrNotExist.
func pathNameUnusable(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_NAME) || IsPathNotDirectory(err)
}

// IsPathNotDirectory reports a native non-directory error. On Windows,
// syscall.ENOTDIR aliases ERROR_PATH_NOT_FOUND, which also covers missing paths.
func IsPathNotDirectory(err error) bool {
	return errors.Is(err, windows.ERROR_DIRECTORY)
}
