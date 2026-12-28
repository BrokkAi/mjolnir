package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGitForWindowsShellRequiresAnInstallLayout(t *testing.T) {
	root, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sh := filepath.Join(root, "bin", "sh.exe")
	git := filepath.Join(root, "cmd", "git.exe")
	shim := filepath.Join(root, "shims", "git.exe")
	for _, file := range []string{sh, git, shim} {
		if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A PATH alias can be a junction on Windows or a symlink on Unix.
	alias := filepath.Join(root, "alias")
	if err := InstallDirectoryLink(filepath.Dir(git), alias); err != nil {
		t.Fatal(err)
	}
	if got, err := GitForWindowsShell(filepath.Join(alias, "git.exe"), "sh.exe"); err != nil || got != sh {
		t.Fatalf("fixture shell = %q, %v, want %q", got, err, sh)
	}
	if got, err := GitForWindowsShell(shim, "sh.exe"); err == nil {
		t.Fatalf("unrelated shim selected %q", got)
	}
}
