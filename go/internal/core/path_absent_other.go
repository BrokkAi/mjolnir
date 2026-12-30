//go:build !windows

package core

import (
	"errors"
	"syscall"
)

// pathNameUnusable is the Windows half of PathAbsent; elsewhere fs.ErrNotExist
// and ENOTDIR cover every absence.
func pathNameUnusable(error) bool { return false }

// IsPathNotDirectory reports a native non-directory error.
func IsPathNotDirectory(err error) bool { return errors.Is(err, syscall.ENOTDIR) }
