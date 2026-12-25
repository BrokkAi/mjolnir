// Go-only: Rust's std::path::absolute, which several ported crates call. It
// has no mj-core module; this file is its one owner in the Go build.

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// AbsolutePath is Rust's std::path::absolute: path made absolute without
// touching the filesystem. On Unix a relative path is joined to the current
// directory, `.` components and repeated separators are dropped, and `..`
// components, a trailing separator and a leading `//` (exactly two) are
// kept, as POSIX resolution needs the filesystem to remove them; unlike
// filepath.Abs it does not clean the path. The current directory is
// getcwd(3)'s, as Rust's env::current_dir, not $PWD, which os.Getwd prefers.
// Windows passes a verbatim (`\\?\`) path through unchanged and resolves
// any other as GetFullPathNameW does, without the cleaning filepath.Abs
// adds (absolutePathWindows).
func AbsolutePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("cannot make an empty path absolute")
	}
	if runtime.GOOS == "windows" {
		return absolutePathWindows(path)
	}
	var absolute string
	rest := path
	switch {
	case strings.HasPrefix(path, "//") && !strings.HasPrefix(path, "///"):
		absolute = "//"
		rest = path[2:]
	case strings.HasPrefix(path, "/"):
		absolute = "/"
	default:
		cwd, err := syscall.Getwd()
		if err != nil {
			return "", err
		}
		absolute = cwd
	}
	for _, part := range strings.Split(rest, "/") {
		if part == "" || part == "." {
			continue
		}
		if !strings.HasSuffix(absolute, "/") {
			absolute += "/"
		}
		absolute += part
	}
	if strings.HasSuffix(path, "/") && !strings.HasSuffix(absolute, "/") {
		absolute += "/"
	}
	return absolute, nil
}

// Canonicalize is Rust's std::fs::canonicalize (realpath): the absolute
// path with every symbolic link, and on Windows every junction, resolved,
// failing when a part of it does not exist. The path is made absolute with AbsolutePath, which keeps `..` and
// takes getcwd(3)'s directory, so filepath.EvalSymlinks steps `..` out of the
// directory a link resolved to rather than undoing the link's name, as
// filepath.Abs's cleaning would, and a symbolic link in $PWD is resolved.
// Like Rust's, an empty path names no file.
func Canonicalize(path string) (string, error) {
	if path == "" {
		return "", &fs.PathError{Op: "canonicalize", Path: path, Err: syscall.ENOENT}
	}
	absolute, err := AbsolutePath(path)
	if err != nil {
		return "", err
	}
	return resolveLinks(absolute)
}

// EvalSymlinks is filepath.EvalSymlinks with Windows junctions resolved too:
// the path with every link in it replaced by what it leads to. Code outside
// this package calls this, never filepath's, which fails on Windows for any
// path that passes through a junction (see that platform's resolveLinks).
func EvalSymlinks(path string) (string, error) { return resolveLinks(path) }

// resolveParentSteps is path with every `..` in it resolved as the system
// resolves it, so that filepath.Join, which removes `name/..` as text, then
// names the same file. Unix follows a link before it steps out with `..`, so
// each part up to the last `..` is resolved against the file system; a part
// that does not exist yet holds no link, so `..` after it only removes it.
// What follows the last `..` stays as written, and so does a path without
// `..`, so a link it names is kept. Windows removes `..` as text itself, so
// there path is returned as written. A path that cannot be resolved, such
// as one with a dangling link, a file or an unreadable directory before
// `..`, is also returned unchanged, so a later filepath.Join removes its
// `..` as text.
func resolveParentSteps(path string) string {
	if runtime.GOOS == "windows" || !strings.Contains(path, "..") {
		return path
	}
	parts := strings.Split(path, "/")
	last := -1
	for i, part := range parts {
		if part == ".." {
			last = i
		}
	}
	if last < 0 {
		return path
	}
	dir := "/"
	if !strings.HasPrefix(path, "/") {
		cwd, err := Canonicalize(".")
		if err != nil {
			return path
		}
		dir = cwd
	}
	// dir is always resolved, so its parent as text is its real parent.
	var missing []string
	for _, part := range parts[:last+1] {
		switch {
		case part == "" || part == ".":
		case part == ".." && len(missing) > 0:
			missing = missing[:len(missing)-1]
		case part == "..":
			dir = filepath.Dir(dir)
		case len(missing) > 0:
			missing = append(missing, part)
		default:
			next := filepath.Join(dir, part)
			resolved, err := Canonicalize(next)
			if err == nil {
				if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
					return path
				}
				dir = resolved
				continue
			}
			if _, err := os.Lstat(next); !errors.Is(err, fs.ErrNotExist) {
				return path
			}
			missing = append(missing, part)
		}
	}
	return filepath.Join(append(append([]string{dir}, missing...), parts[last+1:]...)...)
}
