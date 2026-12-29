//go:build windows

package core

import (
	"os"

	"golang.org/x/sys/windows"
)

// OpenForReading is Rust's File::open: read access that shares the file for
// reading, writing and deletion. Go's os.Open leaves FILE_SHARE_DELETE out, so
// a file it holds open cannot be renamed over or removed; a reader of a
// record that is replaced by rename must not hold it that way.
func OpenForReading(path string) (*os.File, error) {
	return OpenWindowsFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
}

// OpenWindowsFile opens an ordinary file with deletion sharing and long-path support.
func OpenWindowsFile(path string, access, disposition, flags uint32) (*os.File, error) {
	return openWindowsFile(path, access, disposition, flags, nil)
}

func openWindowsFile(path string, access, disposition, flags uint32, security *windows.SecurityAttributes) (*os.File, error) {
	extended, err := ExtendedLengthPath(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	name, err := windows.UTF16PtrFromString(extended)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		security, disposition, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}
