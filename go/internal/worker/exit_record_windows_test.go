// The Windows form of the inode check in the exit record's tests.

package worker

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// exitRecordInode is path's file index, which names the file on its volume
// as an inode does on Unix: a file written in place keeps it, a file renamed
// over the path does not.
func exitRecordInode(t *testing.T, path string) (uint64, bool) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
		t.Fatal(err)
	}
	return uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), true
}
