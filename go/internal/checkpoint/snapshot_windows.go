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

// isNonRegistrationLinkError is whether following a path failed because a
// link in it loops (ERROR_CANT_RESOLVE_FILENAME) or it leads through
// something that is not a folder (ERROR_DIRECTORY), so there is no worktree
// registration, or gitdir file, there.
func isNonRegistrationLinkError(err error) bool {
	return errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) || errors.Is(err, windows.ERROR_DIRECTORY)
}
