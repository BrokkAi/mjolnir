// Port of the `cfg(not(unix))` parts of mj-core/src/project_memory.rs: the
// read-only attribute of a rendered memory view.

//go:build windows

package core

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// memoryRemoveDirRaced reports Rust's io::ErrorKind NotADirectory or
// DirectoryNotEmpty, which Rust's std maps from ERROR_DIRECTORY and
// ERROR_DIR_NOT_EMPTY: the entry changed between the check and the removal.
func memoryRemoveDirRaced(err error) bool {
	return errors.Is(err, windows.ERROR_DIRECTORY) || errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}

func setRenderDirectoryWritable(*ConfinedDir) error { return nil }

func setRenderFileWritable(directory *ConfinedDir, name string) error {
	return directory.setFileReadonly(name, false)
}

// renderedDirectoryFinished: a directory has no read-only state to restore.
func renderedDirectoryFinished(*ConfinedDir) (bool, error) { return true, nil }

func finishRenderedDirectory(*ConfinedDir) error { return nil }

// renderedFileMode leaves a published document writable; finishRenderedFile
// marks it read-only after the rename, which a read-only target would refuse.
func renderedFileMode(bool) fs.FileMode { return 0o600 }

// finishRenderedFile marks a read-only view's file read-only.
func finishRenderedFile(directory *ConfinedDir, name string, readOnly bool) error {
	if !readOnly {
		return nil
	}
	return directory.setFileReadonly(name, true)
}

// renderedFileStampAt: Windows has no file version identity here (as for
// executable identities), so the render publishes every document again.
func renderedFileStampAt(*ConfinedDir, string) (renderedFileStamp, bool, error) {
	return renderedFileStamp{}, false, nil
}

func renderedFileStampOf(*os.File) (renderedFileStamp, bool, error) {
	return renderedFileStamp{}, false, nil
}
