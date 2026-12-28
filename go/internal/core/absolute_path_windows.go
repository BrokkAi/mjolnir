// Go-only: the Windows half of AbsolutePath (absolute_path.go).

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"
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
	// The bound filepath.EvalSymlinks itself puts on a chain of links.
	const maxLinks = 255
	links := 0
	path = absolute
restart:
	volume := filepath.VolumeName(path)
	verbatim := strings.HasPrefix(path, `\\?\`)
	ordinaryVolume := WindowsPathWithoutVerbatimPrefix(volume)
	if verbatim && ordinaryVolume == volume {
		// There is no drive or share to walk in other device namespaces.
		if follow != nil {
			return "", &fs.PathError{Op: "canonicalize", Path: path, Err: fs.ErrInvalid}
		}
		return filepath.EvalSymlinks(path)
	}
	names := strings.FieldsFunc(path[len(volume):], func(r rune) bool { return r == '\\' || !verbatim && r == '/' })
	// Verbatim names do not accept slash separators or dot steps. Reject
	// them before Join or EvalSymlinks can silently choose a different path.
	if verbatim && !IsWindowsVerbatimFilesystemPath(path) {
		return "", &fs.PathError{Op: "canonicalize", Path: path, Err: fs.ErrInvalid}
	}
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
		if info.Mode()&fs.ModeSymlink == 0 && !IsWindowsAbsolute(WindowsPathWithoutVerbatimPrefix(target)) {
			if follow != nil {
				return "", &fs.PathError{Op: "canonicalize", Path: candidate, Err: fs.ErrInvalid}
			}
			resolved, mounted = candidate, true
			continue
		}
		// Readlink returns ordinary drive and UNC names even when the
		// caller needs verbatim spelling for the rest of the walk.
		if verbatim {
			target, err = ExtendedLengthPath(target)
			if err != nil {
				return "", err
			}
		}
		if links++; links > maxLinks {
			return "", &fs.PathError{Op: "canonicalize", Path: absolute, Err: errors.New("too many links")}
		}
		if follow != nil {
			follow(candidate)
		}
		path = target
		if index+1 < len(names) {
			path = strings.TrimSuffix(target, `\`) + `\` + strings.Join(names[index+1:], `\`)
		}
		goto restart
	}
	if mounted {
		return resolved, nil
	}
	// EvalSymlinks calls FindFirstFile directly. MAX_PATH counts UTF-16
	// code units including the terminating NUL.
	if !verbatim && len(utf16.Encode([]rune(resolved)))+1 > windows.MAX_PATH {
		resolved, err = ExtendedLengthPath(resolved)
		if err != nil {
			return "", err
		}
	}
	// No link is left, so this only gives each name its stored spelling
	// (letter case, long names), as it does off Windows.
	return filepath.EvalSymlinks(resolved)
}
