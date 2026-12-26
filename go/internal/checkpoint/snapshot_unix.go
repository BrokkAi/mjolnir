//go:build !windows

package checkpoint

import (
	"errors"
	"os"
	"syscall"
)

// openUntrackedFile opens path for reading without following a symlink or
// waiting on a special file.
func openUntrackedFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// isNonRegistrationLinkError is whether following a link failed because it
// loops or leads through something that is not a folder, so it names no
// worktree registration.
func isNonRegistrationLinkError(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR)
}
