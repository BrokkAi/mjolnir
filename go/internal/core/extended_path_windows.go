//go:build windows

package core

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ExtendedLengthPath makes a path suitable for raw Win32 calls, including
// paths longer than MAX_PATH. Verbatim paths retain their original spelling.
func ExtendedLengthPath(path string) (string, error) {
	if strings.HasPrefix(path, `\\?\`) {
		return absolutePathWindows(path)
	}
	absolute, err := absolutePathWindows(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.Clean(absolute)
	if strings.HasPrefix(absolute, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(absolute, `\\`), nil
	}
	if len(absolute) >= 3 && absolute[1] == ':' && absolute[2] == '\\' {
		return `\\?\` + absolute, nil
	}
	return "", fmt.Errorf("cannot form extended-length path for %q", path)
}
