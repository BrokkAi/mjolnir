//go:build linux

package worker

import (
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"syscall"
)

// sandboxMaterializesMissingReadOnly is true on Linux, where bubblewrap creates
// an empty host file to bind-mount /dev/null onto a missing read-only path
// inside a writable directory.
const sandboxMaterializesMissingReadOnly = true

// ensureGitAdminDirs creates each missing directory name inside commonDir with
// commonDir's permission bits, including group-write and setgid, which the
// process umask would otherwise strip. Anything already there (a directory, a
// symlink, a file) is left untouched so launch never detaches a live bubblewrap
// bind mount in another namespace. Direct mkdirat plus O_NOFOLLOW fchmod works
// uniformly on local filesystems, NFS (which rejects RENAME_NOREPLACE), and
// seccomp-restricted containers (which can reject unshare(CLONE_FS)); a
// same-UID writer able to replace the newly created directory inside commonDir
// already has permission to chmod it. Failures are logged and never fail launch.
func ensureGitAdminDirs(commonDir string, names ...string) {
	dirFD, err := syscall.Open(commonDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		slog.Warn("cannot open Git directory to prepare sandbox paths", "path", commonDir, "error", err.Error())
		return
	}
	defer func() { _ = syscall.Close(dirFD) }()
	var stat syscall.Stat_t
	if err := syscall.Fstat(dirFD, &stat); err != nil {
		slog.Warn("cannot stat Git directory to prepare sandbox paths", "path", commonDir, "error", err.Error())
		return
	}
	mode := uint32(stat.Mode) & (uint32(fs.ModePerm) | syscall.S_ISGID)
	for _, name := range names {
		fullPath := filepath.Join(commonDir, name)
		if err := syscall.Mkdirat(dirFD, name, mode&uint32(fs.ModePerm)); err != nil {
			if !errors.Is(err, syscall.EEXIST) {
				slog.Warn("cannot create Git directory for sandbox", "path", fullPath, "error", err.Error())
			}
			continue
		}
		// Open without following links so a symlink swap after mkdirat cannot
		// redirect the fchmod.
		childFD, err := syscall.Openat(dirFD, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			slog.Warn("cannot open created Git directory for sandbox", "path", fullPath, "error", err.Error())
			continue
		}
		if err := syscall.Fchmod(childFD, mode); err != nil {
			slog.Warn("cannot set mode of created Git directory for sandbox", "path", fullPath, "error", err.Error())
		}
		_ = syscall.Close(childFD)
	}
}
