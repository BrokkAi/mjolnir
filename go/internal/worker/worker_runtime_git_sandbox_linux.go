//go:build linux

package worker

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// sandboxMaterializesMissingReadOnly is true on Linux, where bubblewrap creates
// an empty host file to bind-mount /dev/null onto a missing read-only path
// inside a writable directory.
const sandboxMaterializesMissingReadOnly = true

// ensureGitAdminDirs creates each missing directory name inside commonDir with
// commonDir's permission bits, including group-write and setgid, which the
// process umask would otherwise strip. Each directory is chmodded under a
// private sibling name anchored to dirFD and published with RENAME_NOREPLACE so
// an existing or concurrently created entry at name (directory, symlink, or
// file) is never modified. Failures are logged and never fail the launch.
func ensureGitAdminDirs(commonDir string, names ...string) {
	dirFD, err := unix.Open(commonDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		slog.Warn("cannot open Git directory to prepare sandbox paths", "path", commonDir, "error", err.Error())
		return
	}
	defer func() { _ = unix.Close(dirFD) }()
	var stat unix.Stat_t
	if err := unix.Fstat(dirFD, &stat); err != nil {
		slog.Warn("cannot stat Git directory to prepare sandbox paths", "path", commonDir, "error", err.Error())
		return
	}
	mode := uint32(stat.Mode) & (uint32(fs.ModePerm) | unix.S_ISGID)
	for _, name := range names {
		ensureGitAdminDir(dirFD, commonDir, name, mode)
	}
}

func ensureGitAdminDir(dirFD int, commonDir, name string, mode uint32) {
	fullPath := filepath.Join(commonDir, name)
	var existing unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &existing, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return
	} else if !errors.Is(err, syscall.ENOENT) {
		slog.Warn("cannot inspect Git directory for sandbox", "path", fullPath, "error", err.Error())
		return
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	tmpName := ".mj-git-sandbox-" + hex.EncodeToString(nonce[:])
	if err := unix.Mkdirat(dirFD, tmpName, 0o700); err != nil {
		slog.Warn("cannot create Git directory for sandbox", "path", fullPath, "error", err.Error())
		return
	}
	published := false
	defer func() {
		if !published {
			_ = unix.Unlinkat(dirFD, tmpName, unix.AT_REMOVEDIR)
		}
	}()
	childFD, err := unix.Openat(dirFD, tmpName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		slog.Warn("cannot open staged Git directory for sandbox", "path", fullPath, "error", err.Error())
		return
	}
	err = unix.Fchmod(childFD, mode)
	_ = unix.Close(childFD)
	if err != nil {
		slog.Warn("cannot set mode of staged Git directory for sandbox", "path", fullPath, "error", err.Error())
		return
	}
	if err := unix.Renameat2(dirFD, tmpName, dirFD, name, unix.RENAME_NOREPLACE); err != nil {
		if !errors.Is(err, syscall.EEXIST) {
			slog.Warn("cannot publish Git directory for sandbox", "path", fullPath, "error", err.Error())
		}
		return
	}
	published = true
}
