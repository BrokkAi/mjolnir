//go:build unix

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// No Rust counterpart: AbsolutePath stands in for Rust's std::path::absolute,
// whose tests live in the Rust standard library. The expected texts are what
// std::path::absolute returns on Unix; filepath.Abs would clean `..` and the
// trailing separator away.
func TestAbsolutePathKeepsParentComponentsAndTrailingSeparatorsWithoutCleaning(t *testing.T) {
	cwd, err := syscall.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ path, want string }{
		{"/a/../b/./c", "/a/../b/c"},
		{"/a//b/", "/a/b/"},
		{"//host/share", "//host/share"},
		{"///a", "/a"},
		{"/", "/"},
		{"./x/../y", cwd + "/x/../y"},
		{".", cwd},
		{"./", cwd + "/"},
	}
	for _, c := range cases {
		got, err := AbsolutePath(c.path)
		if err != nil {
			t.Fatalf("AbsolutePath(%q): %v", c.path, err)
		}
		if got != c.want {
			t.Errorf("AbsolutePath(%q) = %q, want %q", c.path, got, c.want)
		}
	}
	if _, err := AbsolutePath(""); err == nil {
		t.Fatal("an empty path must not become absolute")
	}
}

// No Rust counterpart: Canonicalize stands in for Rust's std::fs::canonicalize
// (realpath(3)). `link/..` is the parent of the directory the link points to,
// which filepath.Abs followed by filepath.EvalSymlinks would get wrong by
// cleaning `link/..` away first.
func TestCanonicalizeStepsParentOutOfTheLinkTargetLikeRealpath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("a", "b"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// realpath(root/link/..) is root/a: link names root/a/b.
	want := filepath.Join(root, "a")
	got, err := Canonicalize(filepath.Join(root, "link") + "/..")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("Canonicalize(link/..) = %q, want %q", got, want)
	}
	cleaned, err := filepath.Abs(filepath.Join(root, "link") + "/..")
	if err != nil {
		t.Fatal(err)
	}
	if cleaned == want {
		t.Fatalf("filepath.Abs cleaned the path to %q as well; the case proves nothing", cleaned)
	}
	if _, err := Canonicalize(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing path must fail as not found, got %v", err)
	}
	if _, err := Canonicalize(""); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an empty path names no file, got %v", err)
	}
}
