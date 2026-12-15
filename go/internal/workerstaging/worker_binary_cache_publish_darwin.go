//go:build darwin

package workerstaging

import (
	"errors"

	"golang.org/x/sys/unix"
)

// publishCacheArtifactNoReplace moves source to destination unless something
// already exists there; false when it does. renamex_np with RENAME_EXCL
// publishes the file atomically and never replaces an existing artifact.
func publishCacheArtifactNoReplace(source, destination string) (bool, error) {
	err := unix.RenamexNp(source, destination, unix.RENAME_EXCL)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EEXIST) {
		return false, nil
	}
	return false, err
}
