//go:build windows

package worker

import (
	"errors"
	"golang.org/x/sys/windows"
)

func windowsCleanupHeld(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}
