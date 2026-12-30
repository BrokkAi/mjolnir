package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrPathNotDirectory marks a file or dangling link at or above a directory path.
var ErrPathNotDirectory = errors.New("not a directory")

// DirectoryPresent reports whether path is a directory, following links.
// False means that nothing is at path, because callers may then remove what
// the path stood for. Everything else is an error: a file, a link that leads
// to no directory, a path below one of those, or a volume that is not there.
func DirectoryPresent(path string) (bool, error) {
	directory, err := NearestExistingDirectory(path)
	return err == nil && directory == path, err
}

// NearestExistingDirectory is path when it is a directory, following links,
// or else its deepest ancestor that exists, which must be a directory: where
// the missing rest of path would go. It fails as DirectoryPresent does on a
// file, a link that leads to no directory, or a volume that is not there.
func NearestExistingDirectory(path string) (string, error) {
	current := path
	for {
		info, err := os.Lstat(current)
		if err == nil {
			// A Windows junction is neither a directory nor a symlink here.
			if ModeIsLink(info.Mode()) {
				if info, err = os.Stat(current); err != nil {
					return "", directoryLinkError(current, err)
				}
			}
			if !info.IsDir() {
				return "", fmt.Errorf("%s is %w", current, ErrPathNotDirectory)
			}
			return current, nil
		}
		if IsPathNotDirectory(err) {
			return "", fmt.Errorf("%w: %w", ErrPathNotDirectory, err)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// Windows also reports a path below a file as not existing.
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("cannot inspect %s: %s is not available", path, current)
		}
		current = parent
	}
}

func directoryLinkError(path string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		// A link to an unavailable drive is inconclusive.
		target, readErr := os.Readlink(path)
		if readErr != nil {
			return fmt.Errorf("cannot inspect %s: %s", path, readErr)
		}
		if volume := filepath.VolumeName(target); volume != "" {
			if _, volumeErr := os.Stat(volume + string(filepath.Separator)); volumeErr != nil {
				return fmt.Errorf("cannot inspect %s: %s", path, volumeErr)
			}
		}
	} else if !IsPathNotDirectory(err) {
		return fmt.Errorf("cannot inspect %s: %w", path, err)
	}
	// Never expose the link target's ErrNotExist as absence.
	return fmt.Errorf("%s leads to no directory: %s (%w)", path, err, ErrPathNotDirectory)
}
