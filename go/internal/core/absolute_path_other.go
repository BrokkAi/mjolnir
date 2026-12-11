//go:build !windows

// Go-only: the non-Windows stub of AbsolutePath's Windows half.

package core

import "path/filepath"

func absolutePathWindows(string) (string, error) {
	panic("absolutePathWindows runs only on Windows")
}

// resolveLinks is absolute with every symbolic link resolved. Off Windows
// every link is a symbolic link, and filepath.EvalSymlinks resolves it.
func resolveLinks(absolute string) (string, error) { return filepath.EvalSymlinks(absolute) }
