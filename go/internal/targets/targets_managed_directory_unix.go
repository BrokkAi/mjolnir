//go:build !windows

package targets

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// makeManagedTreeWritable adds the owner-write bit to directories in the
// tree owned by this user, without following symlinks or changing file
// modes. Unlinking files requires write permission on their parent directory.
func makeManagedTreeWritable(root string) error {
	owner := uint32(os.Getuid())
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != owner || info.Mode().Perm()&0o200 != 0 {
			return nil
		}
		return os.Chmod(path, info.Mode().Perm()|0o200)
	})
}

func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY)
}
