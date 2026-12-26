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

// isNonRegistrationLinkError is whether following a path failed because a
// link in it loops or it leads through something that is not a folder, so
// there is no worktree registration, or gitdir file, there.
func isNonRegistrationLinkError(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR)
}
