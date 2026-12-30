package buildcache

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// localVolume is the filesystem that holds path, or would hold it once the
// missing rest of it is created: that of path's nearest existing directory,
// following links. A file or a broken link in the way is an error. It says
// which filesystem, not whether the directory could be created there.
func localVolume(path string) (volume, error) {
	directory, err := core.NearestExistingDirectory(path)
	if err != nil {
		return volume{}, err
	}
	var stat unix.Stat_t
	if err := unix.Stat(directory, &stat); err != nil {
		return volume{}, fmt.Errorf("inspect %s: %w", directory, err)
	}
	var filesystem unix.Statfs_t
	if err := unix.Statfs(directory, &filesystem); err != nil {
		return volume{}, fmt.Errorf("read the free space under %s: %w", directory, err)
	}
	return volume{
		directory: directory,
		device:    uint64(stat.Dev),
		free:      availableBytes(&filesystem),
		btrfs:     uint32(filesystem.Type) == unix.BTRFS_SUPER_MAGIC,
	}, nil
}

// sameFilesystem is whether two volumes draw on the same storage.
func sameFilesystem(left, right volume) (bool, error) {
	return sameFilesystemBy(left, right, btrfsFilesystemID)
}

// sameFilesystemBy compares device numbers, and on Btrfs, whose subvolumes
// each have their own, the filesystem UUID filesystemID reads. That is read
// only when the device numbers differ and both volumes are Btrfs.
func sameFilesystemBy(left, right volume, filesystemID func(string) ([16]byte, error)) (bool, error) {
	if left.device == right.device {
		return true, nil
	}
	if !left.btrfs || !right.btrfs {
		return false, nil
	}
	leftID, err := filesystemID(left.directory)
	if err != nil {
		return false, err
	}
	rightID, err := filesystemID(right.directory)
	if err != nil {
		return false, err
	}
	return leftID == rightID, nil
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
