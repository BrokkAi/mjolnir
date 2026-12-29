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

// Only the credential leaf is mandatory. Each branch stops at its
// filesystem root or where it meets a chain already walked this call.
func syncDirectoryChain(path string, mandatory bool, visited map[string]struct{}) error {
	var device unix.Stat_t
	for dir := path; ; dir = filepath.Dir(dir) {
		if _, done := visited[dir]; done {
			return nil
		}
		leaf := mandatory && dir == path
		if !leaf {
			// Do not require read access on the far side of a mount.
			var stat unix.Stat_t
			if err := unix.Stat(dir, &stat); err != nil {
				return fmt.Errorf("stat directory %s for sync: %w", dir, err)
			}
			if dir == path {
				device = stat // An alias branch can start on a different device.
			} else if stat.Dev != device.Dev {
				return nil
			}
		}
		visited[dir] = struct{}{}
		directory, err := openSyncDirectory(dir)
		if err != nil {
			if !leaf && errors.Is(err, os.ErrPermission) {
				// We cannot create entries inside a search-only directory,
				// but its own entry in the next parent can still be new.
				accessErr := unix.Access(dir, unix.W_OK)
				if errors.Is(accessErr, unix.EACCES) || errors.Is(accessErr, unix.EROFS) {
					continue
				}
				if accessErr != nil {
					return fmt.Errorf("check write access to %s: %w", dir, accessErr)
				}
			}
			return fmt.Errorf("open directory %s for sync: %w", dir, err)
		}
		if leaf {
			err = unix.Fstat(int(directory.Fd()), &device)
		}
		if err == nil {
			err = directory.Sync()
		}
		_ = directory.Close() // read-only handle
		if err != nil {
			return fmt.Errorf("sync directory %s: %w", dir, err)
		}
	}
}
