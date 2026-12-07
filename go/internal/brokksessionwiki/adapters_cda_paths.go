// Go-only: std::path::Path behaviour (components, parent, join, starts_with,
// ends_with, ordering) that the Claude Code, DSH and Antigravity adapters
// rely on, on text paths. Rust's Path is component based: duplicate
// separators and `.` segments do not count, and starts_with, ends_with and
// ordering compare whole components, never characters.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func cdaIsSeparator(c byte) bool {
	return c == '/' || (runtime.GOOS == "windows" && c == '\\')
}

// cdaComponents is Path::components as text: "/" first for an absolute path,
// then each normal segment and `..`. A leading `.` is a component, a later one
// is not.
func cdaComponents(path string) []string {
	var parts []string
	if path != "" && cdaIsSeparator(path[0]) {
		parts = append(parts, "/")
	}
	start := 0
	first := true
	for i := 0; i <= len(path); i++ {
		if i < len(path) && !cdaIsSeparator(path[i]) {
			continue
		}
		segment := path[start:i]
		start = i + 1
		if segment == "" {
			continue
		}
		if segment == "." && !(first && len(parts) == 0) {
			continue
		}
		first = false
		parts = append(parts, segment)
	}
	return parts
}

// cdaFromComponents joins components as Path::push would.
func cdaFromComponents(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if parts[0] == "/" {
		return "/" + strings.Join(parts[1:], "/")
	}
	return strings.Join(parts, "/")
}

// cdaParent is Path::parent: absent for a root or an empty path, the empty
// path for a single relative component.
func cdaParent(path string) (string, bool) {
	parts := cdaComponents(path)
	if len(parts) == 0 || (len(parts) == 1 && parts[0] == "/") {
		return "", false
	}
	return cdaFromComponents(parts[:len(parts)-1]), true
}

// cdaFileName is Path::file_name.
func cdaFileName(path string) (string, bool) {
	return fileNameOf(path)
}

// cdaJoin is Path::join for a relative name: no normalization.
func cdaJoin(base, name string) string {
	if base == "" {
		return name
	}
	if cdaIsSeparator(base[len(base)-1]) {
		return base + name
	}
	return base + string(filepath.Separator) + name
}

// cdaWithFileName is Path::with_file_name.
func cdaWithFileName(path, name string) string {
	if _, ok := cdaFileName(path); ok {
		if parent, ok := cdaParent(path); ok {
			return cdaJoin(parent, name)
		}
	}
	return cdaJoin(path, name)
}

// cdaStartsWith is Path::starts_with: whole components.
func cdaStartsWith(path, prefix string) bool {
	have, want := cdaComponents(path), cdaComponents(prefix)
	return len(want) <= len(have) && slices.Equal(have[:len(want)], want)
}

// cdaEndsWith is Path::ends_with: whole components.
func cdaEndsWith(path, suffix string) bool {
	have, want := cdaComponents(path), cdaComponents(suffix)
	return len(want) <= len(have) && slices.Equal(have[len(have)-len(want):], want)
}

// cdaSamePath is Path equality: the same components.
func cdaSamePath(a, b string) bool {
	return slices.Equal(cdaComponents(a), cdaComponents(b))
}

// cdaComparePaths is Path's Ord: component by component, a shorter prefix
// first. (A string comparison orders `a-b/x` before `a/x`; Path does not.)
func cdaComparePaths(a, b string) int {
	return slices.Compare(cdaComponents(a), cdaComponents(b))
}

// cdaHasComponent is `path.components().any(|c| c.as_os_str() == name)`.
func cdaHasComponent(path, name string) bool {
	return slices.Contains(cdaComponents(path), name)
}

// cdaExtension is Path::extension.
func cdaExtension(path string) (string, bool) {
	return fileExtensionOf(path)
}

// cdaIsDir is Path::is_dir: follows symlinks.
func cdaIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// cdaLstatIsDir is `fs::symlink_metadata(path).is_dir()` as a boolean (false
// when the call fails).
func cdaLstatIsDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// cdaWalkFiles lists the regular files under root as
// `walkdir::WalkDir::new(root)` yields them with its defaults: a symlink at
// the root is followed, every other symlink is not, and an entry that cannot
// be read sets hadError and is skipped.
func cdaWalkFiles(root string, hadError *bool) []string {
	info, err := os.Stat(root)
	if err != nil {
		*hadError = true
		return nil
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			return []string{root}
		}
		return nil
	}
	var files []string
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			*hadError = true
		}
		for _, entry := range entries {
			path := cdaJoin(dir, entry.Name())
			switch {
			case entry.IsDir():
				walk(path)
			case entry.Type().IsRegular():
				files = append(files, path)
			}
		}
	}
	walk(root)
	return files
}
