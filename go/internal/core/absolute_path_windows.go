// Go-only: the Windows half of AbsolutePath (absolute_path.go).

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// absolutePathWindows is Rust's std::path::absolute on Windows: a verbatim
// path (`\\?\`, `\\?\UNC\`, `\\?\C:\`) is returned unchanged, refusing a NUL
// as Rust does, and any other path is what GetFullPathNameW makes of it,
// with no further cleaning.
func absolutePathWindows(path string) (string, error) {
	if strings.HasPrefix(path, `\\?\`) {
		if strings.IndexByte(path, 0) >= 0 {
			return "", errors.New("strings passed to WinAPI cannot contain NULs")
		}
		return path, nil
	}
	return syscall.FullPath(path)
}

func resolveLinks(path string) (string, error) {
	return ResolveWindowsLinks(path, nil)
}

// ResolveWindowsLinks resolves path as Canonicalize does. A caller checking
// which directories controlled the result can collect each link followed,
// including intermediate junctions absent from both the input and the result.
// In that case an incomplete walk is an error.
//
// filepath.EvalSymlinks cannot do this on Windows. Go reports a junction as
// irregular, not as a symbolic link, so EvalSymlinks does not resolve one,
// and it fails with ERROR_PATH_NOT_FOUND for any path that passes through
// one. A junction is the directory link an ordinary Windows user can create,
// and it is common on real machines (a profile folder moved to another
// drive), so the walk here resolves both kinds itself (#2026).
//
// A volume mounted on a directory is a mount point with no drive letter path
// to substitute, so it stays as written: it is that volume's only name.
//
// A relative path is resolved from the working directory, so the answer is
// always absolute.
func ResolveWindowsLinks(path string, follow func(link string)) (string, error) {
	absolute, err := AbsolutePath(path)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(absolute, `\\?\`) {
		if follow != nil {
			// EvalSymlinks does not expose its lookups on verbatim paths.
			return "", &fs.PathError{Op: "canonicalize", Path: absolute, Err: fs.ErrInvalid}
		}
		return filepath.EvalSymlinks(absolute)
	}
	// The bound filepath.EvalSymlinks itself puts on a chain of links.
	const maxLinks = 255
	links := 0
	path = absolute
restart:
	volume := filepath.VolumeName(path)
	names := strings.FieldsFunc(path[len(volume):], func(r rune) bool { return r == '\\' || r == '/' })
	resolved := volume + `\`
	mounted := false
	for index, name := range names {
		switch name {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, name)
		info, err := os.Lstat(candidate)
		if err != nil {
			return "", err
		}
		if !ModeIsLink(info.Mode()) {
			resolved = candidate
			continue
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			// Readlink reports ENOENT for non-link reparse points.
			if follow != nil && !errors.Is(err, syscall.ENOENT) {
				return "", err
			}
			resolved = candidate
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(resolved, target)
		}
		if drive := filepath.VolumeName(target); info.Mode()&fs.ModeSymlink == 0 && (len(drive) != 2 || drive[1] != ':') {
			resolved, mounted = candidate, true
			continue
		}
		if links++; links > maxLinks {
			return "", &fs.PathError{Op: "canonicalize", Path: absolute, Err: errors.New("too many links")}
		}
		if follow != nil {
			follow(candidate)
		}
		path = filepath.Join(append([]string{target}, names[index+1:]...)...)
		goto restart
	}
	if mounted {
		return resolved, nil
	}
	// No link is left, so this only gives each name its stored spelling
	// (letter case, long names), as it does off Windows.
	return filepath.EvalSymlinks(resolved)
}
