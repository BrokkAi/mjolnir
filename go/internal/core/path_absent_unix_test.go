//go:build unix

package core

import (
	"os"
	"syscall"
	"testing"
)

func TestIsPathNotDirectoryUnix(t *testing.T) {
	for _, cause := range []error{syscall.ENOTDIR, syscall.ENOENT, syscall.EACCES} {
		if got := IsPathNotDirectory(&os.PathError{Op: "stat", Path: "path", Err: cause}); got != (cause == syscall.ENOTDIR) {
			t.Errorf("IsPathNotDirectory(%v) = %v", cause, got)
		}
	}
}
