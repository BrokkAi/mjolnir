//go:build unix

package buildcache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func removeCacheTree(tree string) error { return os.RemoveAll(tree) }

func renameCacheEntry(from, to string) error { return os.Rename(from, to) }

// makeReadable is `chmod -R a+rX`: everyone may read every file and search
// every directory.
func makeReadable(root string) error {
	return filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		add := fs.FileMode(0o444)
		if mode.IsDir() || mode&0o111 != 0 {
			add |= 0o111
		}
		if mode&add == add {
			return nil
		}
		return os.Chmod(file, mode|add)
	})
}

// allowSearch is `chmod a+rx` on a directory.
func allowSearch(directory string) error {
	info, err := os.Stat(directory)
	if err != nil {
		return err
	}
	return os.Chmod(directory, info.Mode()|0o555)
}

// cacheUsageKib is the disk space directories take, as `du -sk` counts it:
// allocated blocks, each hard-linked file once.
func cacheUsageKib(directories ...string) (uint64, error) {
	var total uint64
	seen := map[[2]uint64]bool{}
	for _, directory := range directories {
		err := filepath.WalkDir(directory, func(file string, entry fs.DirEntry, err error) error {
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
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return fmt.Errorf("measure the clone cache: no block count for %s", file)
			}
			if !info.IsDir() && stat.Nlink > 1 {
				inode := [2]uint64{uint64(stat.Dev), uint64(stat.Ino)} //nolint:unconvert // the field types differ between Unixes
				if seen[inode] {
					return nil
				}
				seen[inode] = true
			}
			total += uint64(stat.Blocks) * 512
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return (total + 1023) / 1024, nil
}
