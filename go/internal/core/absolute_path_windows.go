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

// resolveJunctions replaces each junction in path, a path
// filepath.EvalSymlinks has already resolved, with the directory it leads
// to. EvalSymlinks stops at a junction: Go reports one as irregular, not as
// a symbolic link. Canonicalize must resolve it all the same, because a
// junction is the directory link an ordinary Windows user can create, and
// two spellings of one directory have to compare equal (#2026).
//
// A volume mounted on a directory is a mount point with no drive letter
// path to substitute, so it stays as written: it is that volume's only name.
func resolveJunctions(path string) (string, error) {
	// The bound filepath.EvalSymlinks itself puts on a chain of links.
	const maxLinks = 255
	for range maxLinks {
		volume := filepath.VolumeName(path)
		names := strings.Split(strings.Trim(path[len(volume):], `\`), `\`)
		current := volume + `\`
		resolved := false
		for index, name := range names {
			if name == "" {
				continue
			}
			current = filepath.Join(current, name)
			info, err := os.Lstat(current)
			if err != nil {
				return "", err
			}
			if info.Mode()&fs.ModeIrregular == 0 {
				continue
			}
			target, err := os.Readlink(current)
			if err != nil {
				// A reparse point that is no link (it has no target to read).
				continue
			}
			if drive := filepath.VolumeName(target); len(drive) != 2 || drive[1] != ':' {
				continue
			}
			next, err := filepath.EvalSymlinks(filepath.Join(append([]string{target}, names[index+1:]...)...))
			if err != nil {
				return "", err
			}
			path, resolved = next, true
			break
		}
		if !resolved {
			return path, nil
		}
	}
	return "", &fs.PathError{Op: "canonicalize", Path: path, Err: errors.New("too many links")}
}
