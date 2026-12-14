//go:build windows

package buildcache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// Go's os package handles long paths and read-only files, which Git's objects
// are; only a handle another process holds needs care here.

func removeCacheTree(tree string) error {
	return retryWhileBusy(func() error { return os.RemoveAll(tree) })
}

func renameCacheEntry(from, to string) error {
	return retryWhileBusy(func() error { return os.Rename(from, to) })
}

// retryWhileBusy repeats an operation Windows refuses while another process,
// often a virus scanner reading a file just written, holds a handle on it, for
// up to two seconds, as Go's own toolchain does (cmd/go's robustio).
func retryWhileBusy(operation func() error) error {
	deadline := time.Now().Add(2 * time.Second)
	wait := time.Millisecond
	for {
		err := operation()
		busy := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
		if !busy || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
		wait = min(2*wait, 100*time.Millisecond)
	}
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
