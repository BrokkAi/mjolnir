package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// DirectoryPresent reports whether path is a directory, following links.
// False means that nothing is at path, because callers may then remove what
// the path stood for. Everything else is an error: a file, a link that leads
// to no directory, a path below one of those, or a volume that is not there.
func DirectoryPresent(path string) (bool, error) {
	current := path
	for {
		info, err := os.Lstat(current)
		if err == nil {
			// A Windows junction is neither a directory nor a symlink here.
			if !info.IsDir() {
				if info, err = os.Stat(current); err != nil {
					// The cause may be ErrNotExist, which would read as absence.
					return false, fmt.Errorf("%s leads to no directory: %s", current, err.Error())
				}
				if !info.IsDir() {
					return false, fmt.Errorf("%s is not a directory", current)
				}
			}
			return current == path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		// Windows also reports a path below a file as not existing.
		parent := filepath.Dir(current)
		if parent == current {
			return false, fmt.Errorf("cannot inspect %s: %s is not available", path, current)
		}
		current = parent
	}
}
