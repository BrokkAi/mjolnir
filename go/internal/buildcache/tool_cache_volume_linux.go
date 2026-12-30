package buildcache

import (
	"errors"
	"fmt"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// localVolume is the filesystem that holds path on this machine, following
// symlinks. A path that does not exist yet is on its nearest existing
// ancestor's, where `mkdir -p` would create it. A file in the way is an
// error, because `mkdir -p` would fail there.
func localVolume(path string) (volume, bool, error) {
	for current := path; ; {
		var stat unix.Stat_t
		err := unix.Stat(current, &stat)
		if err == nil {
			var filesystem unix.Statfs_t
			if err := unix.Statfs(current, &filesystem); err != nil {
				return volume{}, false, fmt.Errorf("read the free space under %s: %w", current, err)
			}
			found := volume{device: uint64(stat.Dev), free: availableBytes(&filesystem)}
			if uint32(filesystem.Type) == unix.BTRFS_SUPER_MAGIC {
				fsid, err := btrfsFilesystemID(current)
				if err != nil {
					return volume{}, false, err
				}
				found.btrfsFSID = &fsid
			}
			return found, true, nil
		}
		parent := filepath.Dir(current)
		if !errors.Is(err, unix.ENOENT) || parent == current {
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

// btrfsFSInfoArgs is struct btrfs_ioctl_fs_info_args from linux/btrfs.h:
// max_id, num_devices and the 16-byte fsid, then fields this code does not
// read, padded to 1024 bytes.
type btrfsFSInfoArgs struct {
	maxID      uint64
	numDevices uint64
	fsid       [16]byte
	rest       [992]byte
}

// btrfsIocFsInfo is BTRFS_IOC_FS_INFO, _IOR(0x94, 31, struct
// btrfs_ioctl_fs_info_args) in linux/btrfs.h, encoded as asm-generic/ioctl.h
// does for the architectures Mjolnir builds for Linux (amd64 and arm64).
const btrfsIocFsInfo = uintptr(0x8400941f)

// btrfsFilesystemID is the UUID of the Btrfs filesystem that holds path. statfs
// cannot give it, because the kernel mixes each subvolume's root ID into
// f_fsid (btrfs_statfs in fs/btrfs/super.c).
func btrfsFilesystemID(path string) ([16]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return [16]byte{}, fmt.Errorf("open %s to read its Btrfs filesystem: %w", path, err)
	}
	defer unix.Close(fd) //nolint:errcheck // a read-only descriptor
	var info btrfsFSInfoArgs
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), btrfsIocFsInfo, uintptr(unsafe.Pointer(&info))); errno != 0 {
		return [16]byte{}, fmt.Errorf("read the Btrfs filesystem of %s: %w", path, errno)
	}
	return info.fsid, nil
}
