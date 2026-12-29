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
	root, ok := gitForWindowsRoot(resolved)
	if !ok {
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

// gitForWindowsRoot recognizes both the PATH wrappers and the toolchain
// binary. The path may be local or reported by a Windows SSH target.
func gitForWindowsRoot(git string) (string, bool) {
	dir, _ := ProjectParentForSSH(SshHostOsWindows, git)
	root, ok := ProjectParentForSSH(SshHostOsWindows, dir)
	if !ok {
		return "", false
	}
	name, _ := ProjectFileNameForSSH(SshHostOsWindows, dir)
	switch strings.ToLower(name) {
	case "cmd":
	case "bin":
		toolchain, _ := ProjectFileNameForSSH(SshHostOsWindows, root)
		switch strings.ToLower(toolchain) {
		case "ucrt64", "mingw64", "mingw32", "clangarm64":
			return ProjectParentForSSH(SshHostOsWindows, root)
		}
	default:
		return "", false
	}
	return root, true
}
