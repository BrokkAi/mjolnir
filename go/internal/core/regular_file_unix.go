//go:build unix

package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const regularFileReadFlags = os.O_RDONLY | unix.O_NONBLOCK

func openRefusedNonRegular(_ string, err error, _ func(string) (os.FileInfo, error)) bool {
	return errors.Is(err, unix.ENXIO) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EOPNOTSUPP)
}
func openSyncDirectory(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
}

// syncDirectoryChain flushes a canonical directory and the ancestors
// that can contain new entries on its filesystem.
func syncDirectoryChain(path string) error {
	directory, err := openSyncDirectory(path)
	if err != nil {
		return fmt.Errorf("open directory %s for sync: %w", path, err)
	}
	var leaf unix.Stat_t
	if err := unix.Fstat(int(directory.Fd()), &leaf); err != nil {
		_ = directory.Close()
		return fmt.Errorf("stat directory %s for sync: %w", path, err)
	}
	for {
		err = directory.Sync()
		_ = directory.Close() // read-only handle
		if err != nil {
			return fmt.Errorf("sync directory %s: %w", path, err)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		// The parent of a mount point can belong to an inaccessible
		// filesystem. Check the device before trying to open it.
		var stat unix.Stat_t
		if err := unix.Stat(parent, &stat); err != nil {
			return fmt.Errorf("stat directory %s for sync: %w", parent, err)
		}
		if stat.Dev != leaf.Dev {
			return nil
		}
		directory, err = openSyncDirectory(parent)
		if err != nil {
			// A search-only ancestor such as /home cannot hold an entry
			// created by us or another writer with our permissions.
			if errors.Is(err, os.ErrPermission) && unix.Access(parent, unix.W_OK) != nil {
				return nil
			}
			return fmt.Errorf("open directory %s for sync: %w", parent, err)
		}
		path = parent
	}
}
