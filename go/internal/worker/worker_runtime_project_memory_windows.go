// Port of the `cfg(windows)` seed retirement rename in
// mj-worker/src/worker_runtime/project_memory.rs, which renames by path.

//go:build windows

package worker

import (
	"os"
	"path/filepath"
)

// renameIntoDir renames source to name in the destination directory, by
// path.
func renameIntoDir(source string, destinationDir *os.File, name string) error {
	return os.Rename(source, filepath.Join(destinationDir.Name(), name))
}
