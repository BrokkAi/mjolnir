//go:build windows

// Port of the Windows part of mj-core/src/targets/storage.rs.

package core

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func isWindowsDiskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL)
}

// MeasureWindowsFilesystems is what StorageProbeScript reports, measured on
// Windows through the volume APIs, since Windows has no POSIX `df`. Each path
// is measured at its nearest existing ancestor, on the volume it is mounted
// from. A path that is not absolute here, such as a Linux container engine's
// `/var/lib/docker`, lives inside a VM that Windows cannot measure, and is
// left out like a path `df` cannot read.
func MeasureWindowsFilesystems(paths []string) []FilesystemSpace {
	measure := func(path string) (FilesystemSpace, bool) {
		existing := path
		for {
			if _, err := os.Stat(existing); err == nil {
				break
			}
			parent := filepath.Dir(existing)
			if parent == existing {
				return FilesystemSpace{}, false
			}
			existing = parent
		}
		volume, err := windowsVolumeRoot(existing)
		if err != nil {
			return FilesystemSpace{}, false
		}
		var available, total, free uint64
		if err := windows.GetDiskFreeSpaceEx(&volume[0], &available, &total, &free); err != nil {
			return FilesystemSpace{}, false
		}
		reserved := uint64(0)
		// Free space beyond the caller's quota, which it cannot write.
		if free > available {
			reserved = free - available
		}
		return FilesystemSpace{
			Mount:          windows.UTF16ToString(volume),
			AvailableBytes: available,
			TotalBytes:     total,
			ReservedBytes:  reserved,
			Paths:          []string{path},
		}, true
	}
	filesystems := []FilesystemSpace{}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			continue
		}
		if measured, ok := measure(path); ok {
			placeMeasuredPath(&filesystems, measured)
		}
	}
	return filesystems
}

func windowsVolumeRoot(path string) ([]uint16, error) {
	name, err := windows.UTF16FromString(path)
	if err != nil {
		return nil, err
	}
	// The root can include the entire path plus a trailing separator.
	volume := make([]uint16, max(windows.MAX_PATH+1, len(name)+1))
	if err := windows.GetVolumePathName(&name[0], &volume[0], uint32(len(volume))); err != nil {
		return nil, err
	}
	return volume, nil
}

// CheckToolCacheFilesystem follows the directory handle to the storage
// that will coordinate cache locks. A local profile can redirect .nx to
// another volume, and a drive letter can name a mapped share.
func CheckToolCacheFilesystem(path string) error {
	final, err := finalDirectoryPath(path)
	if err != nil {
		return err
	}
	return checkWindowsCacheDrive(final, windows.GetDriveType)
}

func finalDirectoryPath(path string) (string, error) {
	dir, err := OpenWindowsFile(path, 0, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(dir.Fd()), &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

func checkWindowsCacheDrive(final string, driveType func(*uint16) uint32) error {
	if !IsWindowsAbsolute(WindowsPathWithoutVerbatimPrefix(final)) {
		return errors.New("native build cache needs a local filesystem")
	}
	volume, err := windowsVolumeRoot(final)
	if err != nil {
		return err
	}
	switch driveType(&volume[0]) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
		return nil
	default:
		return errors.New("native build cache needs a local filesystem")
	}
}
