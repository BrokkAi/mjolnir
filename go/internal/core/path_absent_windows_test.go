package core

import (
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestIsPathNotDirectoryWindows(t *testing.T) {
	if !IsPathNotDirectory(&os.PathError{Op: "stat", Path: "file", Err: windows.ERROR_DIRECTORY}) {
		t.Fatal("expected ERROR_DIRECTORY to identify a non-directory")
	}
	for _, cause := range []error{windows.ERROR_PATH_NOT_FOUND, syscall.ENOTDIR, windows.ERROR_INVALID_NAME, windows.ERROR_ACCESS_DENIED} {
		if IsPathNotDirectory(&os.PathError{Op: "stat", Path: "missing", Err: cause}) {
			t.Errorf("classified %v as a non-directory", cause)
		}
	}
}
