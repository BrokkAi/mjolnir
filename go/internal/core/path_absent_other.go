//go:build !windows

package core

// pathNameUnusable is the Windows half of PathAbsent; elsewhere fs.ErrNotExist
// and ENOTDIR cover every absence.
func pathNameUnusable(error) bool { return false }

func windowsNotDirectory(error) bool { return false }
