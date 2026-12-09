//go:build windows

package core

import (
	"os"

	"golang.org/x/sys/windows"
)

// openForReading is Rust's File::open: read access that shares the file for
// reading, writing and deletion. Go's os.Open leaves FILE_SHARE_DELETE out, so
// a file it holds open cannot be renamed over or removed; a reader of a
// record that is replaced by rename must not hold it that way.
func openForReading(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}
