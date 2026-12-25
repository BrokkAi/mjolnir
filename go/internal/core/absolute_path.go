// Go-only: Rust's std::path::absolute, which several ported crates call. It
// has no mj-core module; this file is its one owner in the Go build.

package core

import (
	"errors"
	"io/fs"
	"os"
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

// CanonicalizeMissingPath canonicalizes as much of `path` as exists on disk,
// so a missing checkout under a symlinked parent (such as `/var` against
// `/private/var`) compares equal to the path Git recorded for it.
func CanonicalizeMissingPath(path string) string {
	existing := path
	var suffix []string
	for {
		if _, err := os.Stat(existing); err == nil {
			break
		}
		name, ok := HostPathFileName(existing)
		if !ok {
			break
		}
		suffix = append(suffix, name)
		parent, ok := HostPathParent(existing)
		if !ok {
			break
		}
		existing = parent
	}
	resolved := existing
	if canonical, err := Canonicalize(existing); err == nil {
		resolved = canonical
	}
	for i := len(suffix) - 1; i >= 0; i-- {
		resolved = Join(resolved, suffix[i])
	}
	return resolved
}

// EvalSymlinks is filepath.EvalSymlinks with Windows junctions resolved too:
// the path with every link in it replaced by what it leads to. Code outside
// this package calls this, never filepath's, which fails on Windows for any
// path that passes through a junction (see that platform's resolveLinks).
func EvalSymlinks(path string) (string, error) { return resolveLinks(path) }
