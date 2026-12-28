package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPOSIXShellSkipsUnusableGitEntriesOnPath(t *testing.T) {
	root, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A forwarding stub: a regular git.exe whose directory is no install
	// layout, so GitForWindowsShell rejects its layout.
	shimGit := filepath.Join(root, "shims", "git.exe")
	write(shimGit)
	// A bin layout with no bin\sh.exe beside it.
	chocoGit := filepath.Join(root, "chocolatey", "bin", "git.exe")
	write(chocoGit)
	realGit := filepath.Join(root, "Git", "cmd", "git.exe")
	realSh := filepath.Join(root, "Git", "bin", "sh.exe")
	write(realGit)
	write(realSh)

	joinPath := func(dirs ...string) string {
		return strings.Join(dirs, string(filepath.ListSeparator))
	}

	t.Setenv("PATH", joinPath(filepath.Dir(shimGit), filepath.Dir(chocoGit), filepath.Dir(realGit)))
	if got, err := POSIXShell(); err != nil || got != realSh {
		t.Fatalf("POSIXShell() = %q, %v, want %q", got, err, realSh)
	}

	// With no suitable shell, the first entry's layout error is retained,
	// not the later entry's missing-sh error.
	_, wantErr := GitForWindowsShell(shimGit, "sh.exe")
	if wantErr == nil {
		t.Fatal("shim layout unexpectedly accepted")
	}
	t.Setenv("PATH", joinPath(filepath.Dir(shimGit), filepath.Dir(chocoGit)))
	got, err := POSIXShell()
	if got != "" || err == nil || err.Error() != wantErr.Error() {
		t.Fatalf("POSIXShell() = %q, %v, want first layout error %v", got, err, wantErr)
	}
}
