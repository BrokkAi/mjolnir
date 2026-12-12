//go:build windows

package core

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// replaceFile is Rust's std::fs::rename on Windows, which a file replaced by
// rename depends on. It is os.Rename's MoveFileEx first; when Windows refuses
// that with ERROR_ACCESS_DENIED, as it does for a destination another handle
// holds open, it renames with POSIX semantics, which replaces a destination
// that is open as long as its holders share it for deletion (Rust's
// File::open and openForReading do). A failure of the second attempt reports
// the first one's error, as Rust does.
func replaceFile(from, to string) error {
	renameErr := os.Rename(from, to)
	if !errors.Is(renameErr, windows.ERROR_ACCESS_DENIED) {
		return renameErr
	}
	if err := renameWithPOSIXSemantics(from, to); err != nil {
		return renameErr
	}
	return nil
}

// renameWithPOSIXSemantics is SetFileInformationByHandle(FileRenameInfoEx)
// with FILE_RENAME_FLAG_REPLACE_IF_EXISTS and FILE_RENAME_FLAG_POSIX_SEMANTICS.
func renameWithPOSIXSemantics(from, to string) error {
	destination, err := windows.FullPath(to)
	if err != nil {
		return err
	}
	name, err := windows.UTF16FromString(destination)
	if err != nil {
		return err
	}
	sourcePath, err := ExtendedLengthPath(from)
	if err != nil {
		return err
	}
	source, err := windows.UTF16PtrFromString(sourcePath)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(source, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)

	// FILE_RENAME_INFO: Flags, RootDirectory, FileNameLength (in bytes,
	// without the terminator), then the name itself.
	type fileRenameInfo struct {
		Flags          uint32
		RootDirectory  windows.Handle
		FileNameLength uint32
		FileName       [1]uint16
	}
	nameBytes := (len(name) - 1) * 2
	buffer := make([]byte, int(unsafe.Offsetof(fileRenameInfo{}.FileName))+nameBytes+2)
	info := (*fileRenameInfo)(unsafe.Pointer(&buffer[0]))
	info.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	info.FileNameLength = uint32(nameBytes)
	copy(unsafe.Slice(&info.FileName[0], len(name)), name)
	return windows.SetFileInformationByHandle(handle, windows.FileRenameInfoEx, &buffer[0], uint32(len(buffer)))
}
