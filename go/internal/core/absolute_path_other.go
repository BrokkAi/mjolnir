//go:build !windows

// Go-only: the non-Windows stub of AbsolutePath's Windows half.

package core

func absolutePathWindows(string) (string, error) {
	panic("absolutePathWindows runs only on Windows")
}
