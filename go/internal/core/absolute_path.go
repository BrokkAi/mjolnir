// Go-only: Rust's std::path::absolute, which several ported crates call. It
// has no mj-core module; this file is its one owner in the Go build.

package core

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// AbsolutePath is Rust's std::path::absolute: path made absolute without
// touching the filesystem. On Unix a relative path is joined to the current
// directory, `.` components and repeated separators are dropped, and `..`
// components, a trailing separator and a leading `//` (exactly two) are
// kept, as POSIX resolution needs the filesystem to remove them; unlike
// filepath.Abs it does not clean the path. Windows resolves the path as
// GetFullPathNameW does, which filepath.Abs calls.
func AbsolutePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("cannot make an empty path absolute")
	}
	if runtime.GOOS == "windows" {
		return filepath.Abs(path)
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
		cwd, err := os.Getwd()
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
