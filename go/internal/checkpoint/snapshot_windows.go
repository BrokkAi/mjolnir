//go:build windows

package checkpoint

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// openUntrackedFile opens path for reading.
func openUntrackedFile(path string) (*os.File, error) {
	return os.Open(path)
}

// isNonRegistrationLinkError is whether following a link failed because it
// loops (ERROR_CANT_RESOLVE_FILENAME) or leads through something that is not
// a folder (ERROR_DIRECTORY), so it names no worktree registration.
func isNonRegistrationLinkError(err error) bool {
	return errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) || errors.Is(err, windows.ERROR_DIRECTORY)
}
