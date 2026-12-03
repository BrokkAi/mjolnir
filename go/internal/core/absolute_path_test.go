//go:build unix

package core

import (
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
