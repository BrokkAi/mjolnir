package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestResolveWindowsLinksTracesVerbatimJunctions(t *testing.T) {
	root, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = WindowsPathWithoutVerbatimPrefix(root)
	extended, err := ExtendedLengthPath(root)
	if err != nil {
		t.Fatal(err)
	}
	part := strings.Repeat("x", 90)
	suffix := filepath.Join(part, part, part)
	target := filepath.Join(root, "target")
	want := filepath.Join(extended, "target")
	if err := os.MkdirAll(filepath.Join(want, suffix), 0o700); err != nil {
		t.Fatal(err)
	}
	junction := func(target, link string) {
		t.Helper()
		if err := InstallDirectoryLink(target, link); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(link); err != nil {
				t.Error(err)
			}
		})
	}
	junction(target, filepath.Join(root, "inner"))
	junction(filepath.Join(root, "inner"), filepath.Join(root, "outer"))

	check := func(path, want string, links ...string) {
		t.Helper()
		var followed []string
		got, err := ResolveWindowsLinks(path, func(path string) { followed = append(followed, path) })
		if err != nil || got != want || !slices.Equal(followed, links) {
			t.Errorf("ResolveWindowsLinks(%q) = %q, %v via %q, want %q via %q", path, got, err, followed, want, links)
		}
	}
	inner, outer := filepath.Join(extended, "inner"), filepath.Join(extended, "outer")
	check(inner, want, inner)
	check(outer, want, outer, inner)
	check(filepath.Join(outer, suffix), filepath.Join(want, suffix), outer, inner)
	check(filepath.Join(target, suffix), filepath.Join(want, suffix))
	check(target, target)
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
