//go:build windows

package workerstaging

import (
	"errors"

	"golang.org/x/sys/windows"
)

// publishCacheArtifactNoReplace moves source to destination unless something
// already exists there; false when it does. MoveFileEx without
// MOVEFILE_REPLACE_EXISTING publishes the file atomically and never replaces
// an existing artifact.
func publishCacheArtifactNoReplace(source, destination string) (bool, error) {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return false, err
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return false, err
	}
	err = windows.MoveFileEx(from, to, 0)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return false, nil
	}
	return false, err
}
