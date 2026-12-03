// Go-only: the Windows half of AbsolutePath (absolute_path.go).

package core

import (
	"errors"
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
