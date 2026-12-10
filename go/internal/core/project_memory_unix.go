// Port of the `cfg(unix)` parts of mj-core/src/project_memory.rs: the
// permissions of a rendered memory view.

//go:build unix

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// memoryRemoveDirRaced reports Rust's io::ErrorKind NotADirectory or
// DirectoryNotEmpty: the entry changed between the check and the removal.
func memoryRemoveDirRaced(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENOTEMPTY)
}

func setRenderDirectoryWritable(directory *ConfinedDir) error {
	return directory.setDirectoryPermissions(0o700)
}

// setRenderFileWritable does nothing: Rust clears a file's read-only
// attribute before removing it only on Windows.
func setRenderFileWritable(*ConfinedDir, string) error { return nil }

// renderedDirectoryFinished reports whether a read-only view's directory
// is owner-read-only and searchable (0500).
func renderedDirectoryFinished(directory *ConfinedDir) (bool, error) {
	info, err := directory.dir.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", directory.Path(), err)
	}
	return info.Mode().Perm() == 0o500, nil
}

// finishRenderedDirectory makes a read-only view's directory owner-read-only
// and searchable (0500).
func finishRenderedDirectory(directory *ConfinedDir) error {
	return directory.setDirectoryPermissions(0o500)
}

// renderedFileMode is the permissions of a published view document:
// owner-read-only (0400) for a read-only view, owner-only otherwise.
func renderedFileMode(readOnly bool) fs.FileMode {
	if readOnly {
		return 0o400
	}
	return 0o600
}

// finishRenderedFile does nothing: renderedFileMode already set the mode.
func finishRenderedFile(*ConfinedDir, string, bool) error { return nil }

// renderedFileStampAt reads the stamp of name without following a link or
// opening it, so a document that lost its read permission is still
// inspected. ok is false when name is missing or not a regular file.
func renderedFileStampAt(directory *ConfinedDir, name string) (renderedFileStamp, bool, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(int(directory.dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return renderedFileStamp{}, false, nil
	}
	if err != nil {
		return renderedFileStamp{}, false, fmt.Errorf("inspect %s: %w", rustPathPush(directory.Path(), name), err)
	}
	return renderedFileStampFrom(&stat)
}

// renderedFileStampOf is the stamp of an open file.
func renderedFileStampOf(file *os.File) (renderedFileStamp, bool, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return renderedFileStamp{}, false, err
	}
	return renderedFileStampFrom(&stat)
}

func renderedFileStampFrom(stat *unix.Stat_t) (renderedFileStamp, bool, error) {
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return renderedFileStamp{}, false, nil
	}
	return renderedFileStamp{
		Device:   uint64(stat.Dev),
		Inode:    uint64(stat.Ino),
		Size:     uint64(stat.Size),
		Modified: [2]int64{int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec)},
		Changed:  [2]int64{int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec)},
		Mode:     uint32(stat.Mode & 0o7777),
		Links:    uint64(stat.Nlink),
	}, true, nil
}
