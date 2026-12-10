package brokksessionwiki

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// longPathName is path with each 8.3 short name (`RUNNER~1`) spelled out
// long, as the filesystem lists it. A tool can record either spelling of one
// directory, and a short name matches no directory entry, so the respelling
// walk would key it apart from its long spelling. A path with no `~` has no
// short name and is returned as it is, as is one Windows cannot resolve.
func longPathName(path string) string {
	if !strings.Contains(path, "~") {
		return path
	}
	native := filepath.FromSlash(path)
	name, err := windows.UTF16PtrFromString(native)
	if err != nil {
		return path
	}
	buffer := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetLongPathName(name, &buffer[0], uint32(len(buffer)))
		if err != nil || n == 0 {
			return path
		}
		if int(n) < len(buffer) {
			return windows.UTF16ToString(buffer[:n])
		}
		// n is the size the long name needs, its terminating NUL included.
		buffer = make([]uint16, n)
	}
}
