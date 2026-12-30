package core

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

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
	// nearest is NearestExistingDirectory's answer where there is one.
	for _, test := range []struct{ path, want, nearest string }{
		{at("directory"), "present", at("directory")},
		{at("directory") + string(filepath.Separator), "present", at("directory") + string(filepath.Separator)},
		{at("link"), "present", at("link")},
		{at("missing"), "absent", root},
		{filepath.Join(at("missing"), "below"), "absent", root},
		{filepath.Join(at("link"), "missing"), "absent", at("link")},
		{at("file"), "error", ""},
		{at("broken"), "error", ""},
		{filepath.Join(at("file"), "below"), "error", ""},
		{filepath.Join(at("broken"), "below", "deeper"), "error", ""},
	} {
		nearest, nearestErr := NearestExistingDirectory(test.path)
		if nearest != test.nearest || (nearestErr != nil) != (test.want == "error") {
			t.Errorf("%s: nearest existing directory %q (%v), want %q", test.path, nearest, nearestErr, test.nearest)
		}
		present, err := DirectoryPresent(test.path)
		got := "absent"
		if err != nil {
			got = "error"
			if !errors.Is(err, ErrPathNotDirectory) || errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: want obstruction without absence, got %v", test.path, err)
			}
		} else if present {
			got = "present"
		}
		if got != test.want {
			t.Errorf("%s: %s (%v), want %s", test.path, got, err, test.want)
		}
	}
}

func TestDirectoryLinkErrorPreservesInspectionFailures(t *testing.T) {
	for _, cause := range []error{fs.ErrPermission, errors.New("I/O failure")} {
		err := directoryLinkError("link", cause)
		if !errors.Is(err, cause) || errors.Is(err, ErrPathNotDirectory) || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("inspection error %v became %v", cause, err)
		}
	}
}
