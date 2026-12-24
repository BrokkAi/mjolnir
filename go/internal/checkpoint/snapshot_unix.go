//go:build !windows

package checkpoint

import (
	"os"
	"syscall"
)

// openUntrackedFile opens path for reading without following a symlink or
// waiting on a special file.
func openUntrackedFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
