package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolveWindowsLinksTracesVerbatimJunctions(t *testing.T) {
	root := t.TempDir()
	target, link := filepath.Join(root, "target"), filepath.Join(root, "alias")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := InstallDirectoryLink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
	})
	extended, err := ExtendedLengthPath(link)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Canonicalize(filepath.Join(target, "child"))
	if err != nil {
		t.Fatal(err)
	}
	var followed []string
	got, err := ResolveWindowsLinks(extended+`\child`, func(path string) { followed = append(followed, path) })
	if err != nil || got != want || !slices.Contains(followed, extended) {
		t.Fatalf("resolved %q, %v via %q, want %q via %q", got, err, followed, want, extended)
	}
}

func TestResolveWindowsLinksRefusesDeviceAndInvalidVerbatimNames(t *testing.T) {
	for _, path := range []string{
		`\\?\PIPE\mbx`, `\\?\GLOBALROOT\Device`, `\\?\Volume{abc}\cache`,
		`\\?\C:`, `\\?\C:\cache\..\outside`, `\\?\UNC\server\share\cache/child`,
	} {
		if _, err := ResolveWindowsLinks(path, func(string) {}); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("ResolveWindowsLinks(%q) error = %v, want invalid path", path, err)
		}
	}
}
