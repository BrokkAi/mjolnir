//go:build linux

package workerstaging

import (
	"errors"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// publishCacheArtifactNoReplace moves source to destination unless something
// already exists there; false when it does. Renameat2 publishes the file with
// its final inode state in one decision, so cleaning up a staging link cannot
// change the published file's ctime under a concurrent verifier.
func publishCacheArtifactNoReplace(source, destination string) (bool, error) {
	err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, destination, unix.RENAME_NOREPLACE)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EEXIST) {
		return false, nil
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		// Filesystems without RENAME_NOREPLACE fall back to link and unlink.
		if err := unix.Link(source, destination); err != nil {
			if errors.Is(err, unix.EEXIST) {
				return false, nil
			}
			return false, err
		}
		core.RemoveLeftover(source, core.LeftoverScratch)
		return true, nil
	}
	return false, err
}
