//go:build !windows

package targets

import (
	"errors"
	"syscall"
)

func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY)
}
