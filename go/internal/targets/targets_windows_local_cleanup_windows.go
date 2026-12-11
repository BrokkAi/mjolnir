//go:build windows

package targets

import (
	"errors"

	"golang.org/x/sys/windows"
)

// heldByAnotherProcess is whether a removal failed because another process
// still has the file open (a sharing violation), still runs it as its
// executable (access denied), or still holds a file the directory keeps
// until that handle closes (directory not empty).
func heldByAnotherProcess(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}
