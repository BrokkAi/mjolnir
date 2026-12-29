package core

import (
	"errors"
	"io/fs"
	"os"
)

const regularFileReadFlags = os.O_RDONLY

func openRefusedNonRegular(path string, err error, stat func(string) (fs.FileInfo, error)) bool {
	if !errors.Is(err, fs.ErrPermission) {
		return false
	}
	info, statErr := stat(path)
	return statErr == nil && !info.Mode().IsRegular()
}
func openSyncDirectory(path string) (*os.File, error) { return os.Open(path) }

// Windows has no directory fsync.
func syncDirectoryChain(path string, _ bool, _ map[string]struct{}) error { return SyncDirectory(path) }
