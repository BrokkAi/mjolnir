package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// GitForWindowsShell finds the bin wrapper (bash.exe or sh.exe) belonging
// to git. Running git --exec-path would let GIT_EXEC_PATH choose the root
// and a descendant holding Git's pipes could keep discovery alive.
func GitForWindowsShell(git, name string) (string, error) {
	resolved, err := Canonicalize(git)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(resolved)
	root := filepath.Dir(dir)
	switch strings.ToLower(filepath.Base(dir)) {
	case "cmd":
	case "bin":
		switch strings.ToLower(filepath.Base(root)) {
		case "ucrt64", "mingw64", "mingw32", "clangarm64":
			root = filepath.Dir(root)
		}
	default:
		return "", fmt.Errorf("unrecognized Git for Windows installation at %s", resolved)
	}
	shell := filepath.Join(root, "bin", name)
	info, err := os.Stat(shell)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", shell)
	}
	return shell, nil
}
