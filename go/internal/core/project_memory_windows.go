// Port of the `cfg(not(unix))` parts of mj-core/src/project_memory.rs: the
// read-only attribute of a rendered memory view.

//go:build windows

package core

import (
	"errors"
	"strings"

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

// finishRenderDirectory marks the visible files read-only.
func finishRenderDirectory(directory *ConfinedDir) error {
	entries, err := directory.Entries()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name
		if strings.HasPrefix(name, ".") {
			continue
		}
		switch entry.Kind {
		case EntryKindDirectory:
			child, err := directory.OpenDir(name)
			if err != nil {
				return err
			}
			if child != nil {
				err := finishRenderDirectory(child)
				closeConfinedDir(child)
				if err != nil {
					return err
				}
			}
		case EntryKindFile:
			if err := directory.setFileReadonly(name, true); err != nil {
				return err
			}
		case EntryKindOther:
		}
	}
	return nil
}
