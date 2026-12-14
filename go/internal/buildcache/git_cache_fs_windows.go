//go:build windows

package buildcache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Go's os package handles long paths and read-only files, which Git's objects
// are; only a handle another process holds needs care here.

func removeCacheTree(tree string) error {
	return core.RetryWhileBusy(func() error { return os.RemoveAll(tree) })
}

func renameCacheEntry(from, to string) error {
	return core.RetryWhileBusy(func() error { return os.Rename(from, to) })
}

// Files here have no Unix read and search bits: what reaches them is decided
// by the share the Podman machine mounts them through.
func makeReadable(string) error { return nil }

func allowSearch(string) error { return nil }

// cacheUsageKib is the size of the files under directories. Mirrors and
// cutoffs share no hard links with each other.
func cacheUsageKib(directories ...string) (uint64, error) {
	var total uint64
	for _, directory := range directories {
		err := filepath.WalkDir(directory, func(_ string, entry fs.DirEntry, err error) error {
			var info fs.FileInfo
			if err == nil {
				info, err = entry.Info()
			}
			// A preparation may remove its own staging while this walks.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				total += uint64(info.Size())
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return (total + 1023) / 1024, nil
}
