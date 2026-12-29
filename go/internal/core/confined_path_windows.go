// Port of mj-core/src/confined_path.rs: the handle operations on Windows.
//
// Windows has no openat. Each operation resolves the name against the
// directory handle's path and refuses a link or junction it finds there
// (Lstat sees reparse points as links), which keeps reads and writes from
// following one. The check and the open are separate steps, so a link
// swapped in between is not caught as it is with openat; a Windows
// controller's local sessions run an agent on this machine that could try.

//go:build windows

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errConfinedLink = errors.New("refusing to follow a link")

func confinedName(dir *os.File, name string) string { return filepath.Join(dir.Name(), name) }

// notDirectoryError answers as syscall.ENOTDIR and nothing else. Windows
// defines that code as ERROR_PATH_NOT_FOUND, which also matches
// fs.ErrNotExist, so returning it reads a file in a directory's place as
// nothing there.
type notDirectoryError struct{}

func (notDirectoryError) Error() string        { return "not a directory" }
func (notDirectoryError) Is(target error) bool { return target == syscall.ENOTDIR }

func openDirNoFollow(parent *os.File, name string) (*os.File, error) {
	path := confinedName(parent, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if ModeIsLink(info.Mode()) {
		return nil, &os.PathError{Op: "open", Path: path, Err: errConfinedLink}
	}
	if !info.IsDir() {
		// ENOTDIR, as openat with O_DIRECTORY answers on Unix: callers tell a
		// non-directory from a failure by it (openMemoryDirectory).
		return nil, &os.PathError{Op: "open", Path: path, Err: notDirectoryError{}}
	}
	return os.Open(path)
}

func openFileNoFollow(parent *os.File, name string) (*os.File, error) {
	path := confinedName(parent, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if ModeIsLink(info.Mode()) {
		return nil, &os.PathError{Op: "open", Path: path, Err: errConfinedLink}
	}
	return os.Open(path)
}

// Both openers create the temporary file exclusively.
func createFileNoFollow(parent *os.File, name string, publish Publish) (*os.File, error) {
	path := confinedName(parent, name)
	if publish == PublishReplaceOrdinary {
		return createOrdinaryFile(path)
	}
	return CreateOwnerOnlyFile(path)
}

// createFileNoFollow establishes the requested access at creation.
func restrictNewFile(*os.File) error { return nil }

func reopenDir(dir *os.File, _ string) (*os.File, error) { return os.Open(dir.Name()) }

func duplicateDir(dir *os.File, _ string) (*os.File, error) { return os.Open(dir.Name()) }

func lstatAt(dir *os.File, name string) (fs.FileMode, error) {
	info, err := os.Lstat(confinedName(dir, name))
	if err != nil {
		return 0, err
	}
	return info.Mode(), nil
}

func mkdirAt(dir *os.File, name string) error { return os.Mkdir(confinedName(dir, name), 0o777) }

func renameAt(dir *os.File, from, to string) error {
	return os.Rename(confinedName(dir, from), confinedName(dir, to))
}

func linkAt(dir *os.File, from, to string) error {
	return os.Link(confinedName(dir, from), confinedName(dir, to))
}

func removeAt(dir *os.File, name string, directory bool) error {
	path := confinedName(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if directory != info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
		if directory {
			// What RemoveDirectoryW reports for a file (Rust's NotADirectory).
			return &os.PathError{Op: "remove", Path: path, Err: windows.ERROR_DIRECTORY}
		}
		return &os.PathError{Op: "remove", Path: path, Err: fmt.Errorf("is a directory")}
	}
	return os.Remove(path)
}

// syncDir is a no-op: directory fsync is only available on Unix.
func syncDir(*os.File, string) error { return nil }

// setFileReadonly sets or clears a regular file's read-only attribute,
// refusing a link instead of following it. As Rust's set_file_readonly does,
// it opens the file without following a reparse point and changes the
// attribute through that handle, so a link swapped in after the check is
// never followed.
func (d *ConfinedDir) setFileReadonly(name string, readonly bool) error {
	path := confinedName(d.dir, name)
	utf16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	// FILE_FLAG_BACKUP_SEMANTICS lets a directory open, so it is refused
	// below as not a regular file.
	handle, err := windows.CreateFile(utf16,
		windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return &os.PathError{Op: "open", Path: path, Err: errConfinedLink}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("rendered memory entry is not a regular file")
	}
	attributes := info.FileAttributes &^ windows.FILE_ATTRIBUTE_READONLY
	if readonly {
		attributes |= windows.FILE_ATTRIBUTE_READONLY
	}
	// Rust's File::set_permissions: FILE_BASIC_INFO with zero times, which
	// leaves them unchanged, and the new attributes.
	basic := fileBasicInfo{FileAttributes: attributes}
	if err := windows.SetFileInformationByHandle(handle, windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	return nil
}

// fileBasicInfo is Windows' FILE_BASIC_INFO, which x/sys/windows does not
// declare.
type fileBasicInfo struct {
	CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
	FileAttributes                                          uint32
	_                                                       uint32
}

// ModeIsLink reports whether mode, as Lstat or a directory entry gives it,
// is a link that an operation on the name would follow: a symbolic link, a
// junction or a volume mount point. Go reports the last two as irregular
// rather than as symbolic links, and unlike a symbolic link they need no
// privilege to create (#2026), so every check that refuses to follow a link
// asks here instead of testing fs.ModeSymlink itself.
func ModeIsLink(mode fs.FileMode) bool { return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0 }
