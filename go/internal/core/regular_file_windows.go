package core

import (
	"errors"
	"io/fs"
	"os"
)

func openRegularFile(path string) (*os.File, error) { return os.Open(path) }
func openRefusedNonRegular(path string, err error) bool {
	if !errors.Is(err, fs.ErrPermission) {
		return false
	}
	info, statErr := os.Stat(path)
	return statErr == nil && !info.Mode().IsRegular()
}
func openSyncDirectory(path string) (*os.File, error) { return os.Open(path) }
