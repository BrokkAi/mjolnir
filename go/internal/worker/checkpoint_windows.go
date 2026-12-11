// Port of the Windows branch of rename_directory_without_replacement in
// mj-worker/src/checkpoint.rs.

//go:build windows

package worker

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// renameDirectoryWithoutReplacement publishes source at destination unless
// something already exists there; false when it does. MoveFileEx without
// MOVEFILE_REPLACE_EXISTING refuses an existing file or directory at
// destination in the same call that would move source, as renameat2's
// RENAME_NOREPLACE does. os.Rename asks for replacement, which Windows
// answers for a directory with "Access is denied" rather than "exists".
func renameDirectoryWithoutReplacement(source, destination string) (bool, error) {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return false, fmt.Errorf("publish recovered checkout: %w", err)
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return false, fmt.Errorf("publish recovered checkout: %w", err)
	}
	err = windows.MoveFileEx(from, to, 0)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return false, nil
	}
	return false, fmt.Errorf("publish recovered checkout: %w", &os.LinkError{Op: "rename", Old: source, New: destination, Err: err})
}
