// Port of the `cfg(unix)` rename_into_dir in
// mj-worker/src/worker_runtime/project_memory.rs.

//go:build unix

package worker

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameIntoDir renames source to name in an open destination directory.
// The source path resolves from the working directory (AT_FDCWD): unlike
// opening its parent as a readable directory, this needs only write and
// search permission on the profile directory.
func renameIntoDir(source string, destinationDir *os.File, name string) error {
	if err := unix.Renameat(unix.AT_FDCWD, source, int(destinationDir.Fd()), name); err != nil {
		return &os.LinkError{Op: "renameat", Old: source, New: name, Err: err}
	}
	return nil
}
