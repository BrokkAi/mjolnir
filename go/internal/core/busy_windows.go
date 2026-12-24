//go:build windows

package core

import (
	"errors"

	"golang.org/x/sys/windows"
)

// heldByAnotherProcess is whether err is a refusal that can end when another
// process closes its handle. A file waiting to be deleted answers access
// denied, as a real lack of permission does, so that one is repeated too.
func heldByAnotherProcess(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
