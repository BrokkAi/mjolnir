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

// resolveParentSteps is path with each `..` that directly follows a link
// to a directory resolved as the system resolves it, so that filepath.Join,
// which removes `name/..` as text, then names the same file. Unix follows a
// link before it steps out with `..`, so `link/..` names the parent of the
// link's target. At the last `..` that parent is spelled as the link's own
// parent when both are the same directory, so an alias or a relative
// spelling before the link is kept; an earlier `..` takes the target's
// parent as the file system has it, because a later `..` from a bind
// mount's spelling could reach a different directory. Every other `..`
// (after a directory, a part that does not exist yet, a file or a dangling
// link) and every other part is cleaned as text, as filepath.Join would:
// there the text names what the system names.
// Windows removes `..` as text itself, so there path is returned as written,
// as is a path without a `..` part.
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
	kept := ""
	if strings.HasPrefix(path, "/") {
		kept = "/"
	}
	for i, part := range parts {
		if part == ".." {
			if parent, ok := linkTargetParent(kept, i == last); ok {
				kept = parent
				continue
			}
		}
		kept = filepath.Join(kept, part)
	}
	return kept
}

// linkTargetParent is the parent of the directory the link path leads to,
// spelled as path's own parent when keepSpelling is set and that is the
// same directory; false when path is not a link to a directory.
func linkTargetParent(path string, keepSpelling bool) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	target, err := Canonicalize(path)
	if err != nil {
		return "", false
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		return "", false
	}
	own, parent := filepath.Dir(path), filepath.Dir(target)
	if !keepSpelling {
		return parent, true
	}
	ownInfo, errOwn := os.Stat(own)
	parentInfo, errParent := os.Stat(parent)
	if errOwn == nil && errParent == nil && os.SameFile(ownInfo, parentInfo) {
		return own, true
	}
	return parent, true
}
