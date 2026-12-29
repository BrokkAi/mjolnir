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

// syncDirectoryChain flushes a canonical path through its filesystem root.
// A mount's parent contains no entries for the mounted filesystem. Check
// the device of the same directory handle we sync, including at the leaf.
func syncDirectoryChain(path string) error {
	var leaf unix.Stat_t
	for dir := path; ; dir = filepath.Dir(dir) {
		directory, err := openSyncDirectory(dir)
		if err != nil {
			return fmt.Errorf("open directory %s for sync: %w", dir, err)
		}
		var stat unix.Stat_t
		err = unix.Fstat(int(directory.Fd()), &stat)
		if dir == path {
			leaf = stat
		}
		if err == nil && stat.Dev == leaf.Dev {
			err = directory.Sync()
		}
		_ = directory.Close() // read-only handle
		if err != nil {
			return fmt.Errorf("sync directory %s: %w", dir, err)
		}
		if stat.Dev != leaf.Dev || filepath.Dir(dir) == dir {
			return nil
		}
	}
}
