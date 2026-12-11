//go:build !windows

// Go-only: the non-Windows stub of AbsolutePath's Windows half.

package core

func absolutePathWindows(string) (string, error) {
	panic("absolutePathWindows runs only on Windows")
}

// resolveJunctions has nothing to do off Windows, where every link is a
// symbolic link and filepath.EvalSymlinks has resolved it.
func resolveJunctions(path string) (string, error) { return path, nil }
