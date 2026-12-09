//go:build linux

package worker

import (
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// sandboxMaterializesMissingReadOnly is true on Linux, where bubblewrap creates
// an empty host file to bind-mount /dev/null onto a missing read-only path
// inside a writable directory.
const sandboxMaterializesMissingReadOnly = true

// ensureGitAdminDirs creates each missing directory name inside canonical
// commonDir with commonDir's permission bits, including group-write and setgid,
// which the process umask would otherwise strip. The target directory is opened
// hop-by-hop with O_NOFOLLOW and re-verified on the resulting descriptor so a
// symlink swap after target resolution cannot redirect directory creation
// outside the repository. Anything already there (a directory, a symlink, a
// file) is left untouched so launch never detaches a live bubblewrap bind mount
// in another namespace. Direct mkdirat plus O_NOFOLLOW fchmod works uniformly
// on local filesystems, NFS (which rejects RENAME_NOREPLACE), and
// seccomp-restricted containers (which can reject unshare(CLONE_FS)); a
// same-UID writer able to replace the newly created directory inside commonDir
// already has permission to chmod it. Failures are logged and never fail launch.
func ensureGitAdminDirs(commonDir string, names ...string) {
	dirFD, err := openDirNoSymlinks(commonDir)
	if err != nil {
		slog.Warn("cannot open Git directory to prepare sandbox paths", "path", commonDir, "error", err.Error())
		return
	}
	defer func() { _ = unix.Close(dirFD) }()
	if !isCommonDirFD(dirFD) {
		slog.Warn("skipping sandbox directory preparation for path that is no longer a Git directory", "path", commonDir)
		return
	}
	var stat unix.Stat_t
	if err := unix.Fstat(dirFD, &stat); err != nil {
		slog.Warn("cannot stat Git directory to prepare sandbox paths", "path", commonDir, "error", err.Error())
		return
	}
	mode := uint32(stat.Mode) & (uint32(fs.ModePerm) | unix.S_ISGID)
	for _, name := range names {
		fullPath := filepath.Join(commonDir, name)
		if err := unix.Mkdirat(dirFD, name, mode&uint32(fs.ModePerm)); err != nil {
			if !errors.Is(err, syscall.EEXIST) {
				slog.Warn("cannot create Git directory for sandbox", "path", fullPath, "error", err.Error())
			}
			continue
		}
		// Open without following links so a symlink swap after mkdirat cannot
		// redirect the fchmod.
		childFD, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			slog.Warn("cannot open created Git directory for sandbox", "path", fullPath, "error", err.Error())
			continue
		}
		if err := unix.Fchmod(childFD, mode); err != nil {
			slog.Warn("cannot set mode of created Git directory for sandbox", "path", fullPath, "error", err.Error())
		}
		_ = unix.Close(childFD)
	}
}

func openDirNoSymlinks(path string) (int, error) {
	if !filepath.IsAbs(path) {
		return -1, syscall.EINVAL
	}
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(filepath.Clean(path), "/") {
		if part == "" || part == "." {
			continue
		}
		next, err := unix.Openat(fd, part, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func isCommonDirFD(dirFD int) bool {
	var stat unix.Stat_t
	if err := unix.Fstatat(dirFD, "HEAD", &stat, 0); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	for _, sub := range []string{"objects", "refs"} {
		if err := unix.Fstatat(dirFD, sub, &stat, 0); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			return false
		}
	}
	return true
}
