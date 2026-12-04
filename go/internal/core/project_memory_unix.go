// Port of the `cfg(unix)` parts of mj-core/src/project_memory.rs: the
// permissions of a rendered memory view.

//go:build unix

package core

import (
	"errors"
	"strings"
	"syscall"
)

// memoryRemoveDirRaced reports Rust's io::ErrorKind NotADirectory or
// DirectoryNotEmpty: the entry changed between the check and the removal.
func memoryRemoveDirRaced(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENOTEMPTY)
}

func setRenderDirectoryWritable(directory *ConfinedDir) error {
	return directory.setDirectoryPermissions(0o700)
}

// setRenderFileWritable does nothing: Rust clears a file's read-only
// attribute before removing it only on Windows.
func setRenderFileWritable(*ConfinedDir, string) error { return nil }

// finishRenderDirectory makes the visible files owner-read-only (0400) and
// the directories owner-read-only and searchable (0500).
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
			if err := directory.setFilePermissions(name, 0o400); err != nil {
				return err
			}
		case EntryKindOther:
		}
	}
	return directory.setDirectoryPermissions(0o500)
}
