//go:build windows

package daemon

import (
	"testing"

	"golang.org/x/sys/windows"
)

// makeUnreadable makes every read of the file at path fail until the test
// ends: it holds the file open with no sharing. Clearing the mode bits, as on
// Unix, only makes a file read-only here.
func makeUnreadable(t *testing.T, path string) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Errorf("release the unreadable file: %v", err)
		}
	})
}
