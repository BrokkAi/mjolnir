package buildcache

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// localVolume is the filesystem that holds path on this machine, following
// symlinks. A path that does not exist yet is on its nearest existing
// ancestor's, where `mkdir -p` would create it.
func localVolume(path string) (volume, bool, error) {
	for current := path; ; {
		var stat unix.Stat_t
		err := unix.Stat(current, &stat)
		if err == nil {
			var filesystem unix.Statfs_t
			if err := unix.Statfs(current, &filesystem); err != nil {
				return volume{}, false, fmt.Errorf("read the free space under %s: %w", current, err)
			}
			return volume{device: uint64(stat.Dev), free: availableBytes(&filesystem)}, true, nil
		}
		parent := filepath.Dir(current)
		if (!errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTDIR)) || parent == current {
			return volume{}, false, fmt.Errorf("inspect %s: %w", current, err)
		}
		current = parent
	}
}

// availableBytes is the space an unprivileged user can still write, saturating.
// statvfs's f_frsize is statfs's, or the block size where that is unset.
func availableBytes(filesystem *unix.Statfs_t) uint64 {
	fragment := int64(filesystem.Frsize)
	if fragment <= 0 {
		fragment = int64(filesystem.Bsize)
	}
	if fragment <= 0 {
		return 0
	}
	unit := uint64(fragment)
	if filesystem.Bavail != 0 && unit > ^uint64(0)/filesystem.Bavail {
		return ^uint64(0)
	}
	return filesystem.Bavail * unit
}
