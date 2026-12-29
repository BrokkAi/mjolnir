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
	return VerbatimWindowsPath(filepath.Clean(absolute))
}

// VerbatimWindowsPath adds the extended prefix to an already absolute name
// without letting GetFullPathName strip significant trailing dots or spaces
// from a link target returned by os.Readlink.
func VerbatimWindowsPath(absolute string) (string, error) {
	if strings.HasPrefix(absolute, `\\?\`) {
		return absolutePathWindows(absolute)
	}
	if strings.HasPrefix(absolute, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(absolute, `\\`), nil
	}
	if len(absolute) >= 3 && absolute[1] == ':' && absolute[2] == '\\' {
		return `\\?\` + absolute, nil
	}
	return "", fmt.Errorf("cannot form extended-length path for %q", absolute)
}
