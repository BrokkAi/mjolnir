// Port of the tests in mj-core/src/target_path.rs.

package core

import (
	"runtime"
	"testing"
)

// The POSIX behavior only differs from the standard library on Windows.
// Hard-won: #1238: home-relative SSH worker roots and remote clones were joined with `\` on Windows.
func TestTargetPathsKeepPosixSeparatorsOnAWindowsController(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("POSIX target paths only differ from host paths on Windows")
	}
	// The raw spelling, not Text, which would hide a `\`.
	for _, row := range [][3]string{
		{".local/share/hel/workers/s", "control.sock", ".local/share/hel/workers/s/control.sock"},
		{"/home/dev/project", `.mj\clones\s`, "/home/dev/project/.mj/clones/s"},
		{"/home/dev/project", "", "/home/dev/project"},
		{"", "memory", "memory"},
		{"/workspace", "/home/dev", "/home/dev"},
		{`C:\Users\dev`, ".codex", `C:\Users\dev\.codex`},
	} {
		if got := Join(row[0], row[1]); got != row[2] {
			t.Errorf("Join(%q, %q) = %q, want %q", row[0], row[1], got, row[2])
		}
	}
	resolved, err := ResolveGitPath("/home/dev/project", ".git/info/exclude")
	if err != nil || resolved != "/home/dev/project/.git/info/exclude" {
		t.Fatalf("resolved = %q, %v", resolved, err)
	}
}

// Rust: the `normalize_tests` module, cfg(unix).
func TestDotDotCannotMakeAnOutsidePathLookInside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix only, as in Rust")
	}
	for _, row := range [][2]string{
		{"/cache/./a/../targets", "/cache/targets"},
		{"/cache/../../x", "/x"},
		{"../a/../../b", "../../b"},
	} {
		if got := Normalize(row[0]); got != row[1] {
			t.Errorf("Normalize(%q) = %q, want %q", row[0], got, row[1])
		}
	}
	if !IsWithin("/cache/views/../targets", "/cache") {
		t.Error("/cache/views/../targets is within /cache")
	}
	if IsWithin("/cache/../outside", "/cache") {
		t.Error("/cache/../outside is not within /cache")
	}
	if IsWithin("/cache2/targets", "/cache") {
		t.Error("/cache2/targets is not within /cache")
	}
}
