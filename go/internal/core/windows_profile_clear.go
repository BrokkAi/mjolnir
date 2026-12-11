package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ClearWindowsProfile removes staged configuration while retaining protected
// native entries. Paths are relative to the session's private profile home.
func ClearWindowsProfile(home string, clearPaths, protectedPaths []string) error {
	clean := func(path string) (string, error) {
		path = filepath.Clean(filepath.FromSlash(path))
		if path == "." || !filepath.IsLocal(path) {
			return "", fmt.Errorf("invalid profile-relative path %q", path)
		}
		return path, nil
	}
	clears := make([]string, 0, len(clearPaths))
	protects := make([]string, 0, len(protectedPaths))
	for _, input := range clearPaths {
		path, err := clean(input)
		if err != nil {
			return err
		}
		clears = append(clears, path)
	}
	for _, input := range protectedPaths {
		path, err := clean(input)
		if err != nil {
			return err
		}
		protects = append(protects, path)
	}
	for _, path := range clears {
		keep := []string{}
		for _, protected := range protects {
			relative, err := filepath.Rel(path, protected)
			if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				continue
			}
			name, _, _ := strings.Cut(relative, string(filepath.Separator))
			keep = append(keep, name)
		}
		target := filepath.Join(home, path)
		info, err := os.Lstat(target)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect profile path %s: %w", target, err)
		}
		if len(keep) == 0 || ModeIsLink(info.Mode()) {
			if err := os.RemoveAll(target); err != nil {
				return fmt.Errorf("clear profile path %s: %w", target, err)
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			return fmt.Errorf("read profile path %s: %w", target, err)
		}
		for _, entry := range entries {
			protected := false
			for _, name := range keep {
				if name == entry.Name() || (runtime.GOOS == "windows" && strings.EqualFold(name, entry.Name())) {
					protected = true
					break
				}
			}
			if !protected {
				child := filepath.Join(target, entry.Name())
				if err := os.RemoveAll(child); err != nil {
					return fmt.Errorf("clear profile path %s: %w", child, err)
				}
			}
		}
	}
	return nil
}
