package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// Suspend skips Git capture and removes a managed checkout that is absent, so
// only a path with nothing at it may read as absent.
func TestDirectoryPresentReportsAbsenceOnlyForAnEmptyPath(t *testing.T) {
	root := t.TempDir()
	at := func(name string) string { return filepath.Join(root, name) }
	link := func(target, path string) {
		t.Helper()
		if runtime.GOOS == "windows" {
			// Unlike a symlink, a junction needs no privilege.
			if output, err := exec.Command("cmd", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
				t.Fatalf("make a junction: %v: %s", err, output)
			}
		} else if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"directory", "gone"} {
		if err := os.Mkdir(at(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(at("file"), []byte("unsaved"), 0o600); err != nil {
		t.Fatal(err)
	}
	link(at("directory"), at("link"))
	link(at("gone"), at("broken"))
	if err := os.Remove(at("gone")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ path, want string }{
		{at("directory"), "present"},
		{at("directory") + string(filepath.Separator), "present"},
		{at("link"), "present"},
		{at("missing"), "absent"},
		{filepath.Join(at("missing"), "below"), "absent"},
		{filepath.Join(at("link"), "missing"), "absent"},
		{at("file"), "error"},
		{at("broken"), "error"},
		{filepath.Join(at("file"), "below"), "error"},
		{filepath.Join(at("broken"), "below", "deeper"), "error"},
	} {
		present, err := DirectoryPresent(test.path)
		got := "absent"
		if err != nil {
			got = "error"
		} else if present {
			got = "present"
		}
		if got != test.want {
			t.Errorf("%s: %s (%v), want %s", test.path, got, err, test.want)
		}
	}
}
