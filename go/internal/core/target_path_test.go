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

func TestWindowsTargetPathsAreReadTheSameOnEveryController(t *testing.T) {
	for path, want := range map[string]bool{
		`C:\Users\dev`:   true,
		"d:/work":        true,
		"/work":          false,
		`C:work`:         false,
		`\\server\share`: false,
	} {
		if got := IsWindowsAbsolute(path); got != want {
			t.Errorf("IsWindowsAbsolute(%q) = %v, want %v", path, got, want)
		}
	}
	for _, escaping := range []string{`C:\a\..\b`, "C:/a/../b", `C:\a/..\b`, `..\x`} {
		if !HasParentDirForSSH(SshHostOsWindows, escaping) {
			t.Errorf("%s: want a parent directory", escaping)
		}
	}
	if HasParentDirForSSH(SshHostOsWindows, `C:\a\..b\c`) {
		t.Error(`C:\a\..b\c has no parent directory`)
	}
	// A backslash is an ordinary name character on a POSIX target.
	if HasParentDirForSSH(SshHostOsPosix, `/a\..\b`) {
		t.Error(`/a\..\b has no parent directory on POSIX`)
	}
	if !HasParentDirForSSH(SshHostOsPosix, "/a/../b") {
		t.Error("/a/../b has a parent directory")
	}
	if got := JoinForSSH(SshHostOsWindows, ".local/share/hel", "workers/s1"); got != `.local\share\hel\workers\s1` {
		t.Errorf("join = %q", got)
	}
	if got := JoinForSSH(SshHostOsWindows, `C:\repo`, `D:\other`); got != `D:\other` {
		t.Errorf("join = %q", got)
	}
	if got := TextForSSH(SshHostOsWindows, "a/b"); got != `a\b` {
		t.Errorf("text = %q", got)
	}
	if got := TextForSSH(SshHostOsPosix, "a/b"); got != "a/b" {
		t.Errorf("text = %q", got)
	}
}

// Rust: the `posix_controller_tests` module, cfg(unix). A POSIX container
// mount source or cache directory stays a POSIX path on a Linux controller;
// only a project path may be a Windows drive path.
func TestADrivePathIsAbsoluteOnlyForAProject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix only, as in Rust")
	}
	for _, path := range []string{"C:/work", `C:\work`, `C:\`} {
		if IsAbsoluteOnHostOrTarget(path) {
			t.Errorf("%q is absolute on the host or target", path)
		}
		if !IsProjectAbsolute(path) {
			t.Errorf("%q is not project-absolute", path)
		}
	}
	if !IsAbsoluteOnHostOrTarget("/work") {
		t.Error("/work is absolute")
	}
	if IsProjectAbsolute("work") {
		t.Error("work is not project-absolute")
	}
	mount := func(source string) []AdditionalMount {
		return []AdditionalMount{{Source: source, Destination: "/mnt/data", Access: MountAccessRo}}
	}
	if err := ValidateAdditionalMounts(mount("/work")); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"C:/work", `C:\work`} {
		if ValidateAdditionalMounts(mount(source)) == nil {
			t.Errorf("%s: want an error", source)
		}
	}
}

// A Windows host's Git prints drive paths with `/`, and a repository can sit
// at a drive root; the helpers read them the same on every controller.
func TestADrivePathKeepsItsRootAndReadsBothSeparators(t *testing.T) {
	type row struct {
		path      string
		parent    string
		hasParent bool
		name      string
		hasName   bool
	}
	for _, r := range []row{
		{"D:/repo/.git", "D:/repo", true, ".git", true},
		{`D:\repo\.git`, `D:\repo`, true, ".git", true},
		{"D:/.git", "D:/", true, ".git", true},
		{`D:\.git`, `D:\`, true, ".git", true},
		{"D:/repo/sub/", "D:/repo", true, "sub", true},
		{"D:/repo", "D:/", true, "repo", true},
		{"D:/", "", false, "", false},
		{`D:\`, "", false, "", false},
		{"D://", "", false, "", false},
		{"/srv/repo/.git", "/srv/repo", true, ".git", true},
	} {
		parent, hasParent := ProjectParent(r.path)
		if parent != r.parent || hasParent != r.hasParent {
			t.Errorf("ProjectParent(%q) = %q, %v; want %q, %v", r.path, parent, hasParent, r.parent, r.hasParent)
		}
		name, hasName := ProjectFileName(r.path)
		if name != r.name || hasName != r.hasName {
			t.Errorf("ProjectFileName(%q) = %q, %v; want %q, %v", r.path, name, hasName, r.name, r.hasName)
		}
	}
	// A parent that is a drive root is still a project path.
	parent, _ := ProjectParent("D:/.git")
	if !IsProjectAbsolute(parent) {
		t.Error("D:/ is not project-absolute")
	}
}

func TestHostPathEqualityAcrossOSRules(t *testing.T) {
	for _, tc := range []struct {
		windows bool
		a, b    string
		equal   bool
	}{
		{true, `\\server\share\repo`, `\server\share\repo`, false},
		{true, `C:\repo`, `\repo`, false},
		{true, `C:\repo\`, `C:\repo`, true},
		{true, `C:/repo/`, `C:\repo`, true},
		{true, `\\?\C:\repo`, `C:\repo`, false},
		{true, `\\server\share\repo`, `//server/share/repo`, true},
		{true, `\\?\C:/repo`, `\\?\C:\repo`, true},
		{true, `\\?\C:\work\.\repo`, `\\?\C:\work\repo`, false},
		{true, `C:\work\.\repo`, `C:\work\repo`, true},
		{true, `\\?\C:`, `\\?\C:\`, false},
		{true, `\\?\UNC\server\share`, `\\?\UNC\server\share\`, false},
		{true, `\\server\share`, `\\server\share\`, true},
		{true, `\\.\COM1`, `\\.\COM1\`, true},
		{true, `\\?\C:/a/b`, `\\?\C:\a\b`, false},
		{true, `C:\repo`, `c:\repo`, true},
		{true, `\\?\C:\repo`, `\\?\c:\repo`, true},
		{true, `\\?\UNC/server\share`, `\\?\UNC\server\share`, true},
		{true, `\\?\C:foo`, `\\?\c:foo`, false},
		{true, `\\?\UNC\server/a\share`, `\\?\UNC\server\a/share`, false},
		{true, `\\.\COM42\x`, `//./COM42/x`, true},
		{false, `/work/proj/`, `/work/proj`, true},
		{false, `/work//proj/.`, `/work/proj`, true},
		{false, `/work/proj`, `/work/other`, false},
	} {
		if got := comparePathsForOS(tc.a, tc.b, tc.windows) == 0; got != tc.equal {
			t.Errorf("windows=%v: %q == %q: got %v, want %v", tc.windows, tc.a, tc.b, got, tc.equal)
		}
	}
}

func TestWindowsVerbatimPathComponentsAndParent(t *testing.T) {
	const path = `\\?\C:/repo`
	if parent, ok := pathParentForOS(path, true); !ok || parent != `\\?\C:/` {
		t.Fatalf("parent = %q, %v", parent, ok)
	}
	components := pathComponentsForOS(`\\?\C:/a/b`, true)
	if len(components) != 3 || components[0].kind != pathComponentPrefix || components[1].kind != pathComponentRootDir || components[2].kind != pathComponentNormal || components[2].text != "a/b" {
		t.Fatalf("components = %#v", components)
	}
	dots := pathComponentsForOS(`\\?\C:\work\.\repo`, true)
	if len(dots) != 5 || dots[3].kind != pathComponentCurDir {
		t.Fatalf("dot components = %#v", dots)
	}
	for path, want := range map[string]int{`\\?\C:`: 6, `\\?\C:/repo`: 6, `\\?\C:\repo`: 6, `\\?\C:foo`: 9} {
		if got := windowsPrefix(path).length; got != want {
			t.Errorf("prefix %q length = %d, want %d", path, got, want)
		}
	}
}

func TestWindowsPathPrefixComparisonAndStrip(t *testing.T) {
	for _, tc := range []struct {
		path, base, rest string
		ok               bool
	}{
		{`//server/share/keys/id`, `//server/share`, `keys/id`, true},
		{`c:\repo\sub`, `C:/repo`, `sub`, true},
		{`\\server\share\repo`, `\server\share`, ``, false},
	} {
		if got := pathStartsWithForOS(tc.path, tc.base, true); got != tc.ok {
			t.Errorf("starts_with(%q, %q) = %v", tc.path, tc.base, got)
		}
		if rest, ok := pathStripPrefixForOS(tc.path, tc.base, true); ok != tc.ok || rest != tc.rest {
			t.Errorf("strip(%q, %q) = %q, %v; want %q, %v", tc.path, tc.base, rest, ok, tc.rest, tc.ok)
		}
	}
}

func TestWindowsVerbatimPathNormalization(t *testing.T) {
	for _, path := range []string{`\\?\C:\cache/sub`, `\\?\C:/cache/sub`} {
		if got := normalizeForOS(path, true); got != `\\?\C:\cache\sub` {
			t.Errorf("normalize(%q) = %q", path, got)
		}
	}
	for _, tc := range []struct {
		path, base string
		want       bool
	}{
		{`\\?\C:\cache/sub`, `\\?\C:\cache`, true},
		{`\\?\C:\cache\.\sub`, `\\?\C:\cache`, true},
		{`\\?\C:\other`, `\\?\C:\cache`, false},
	} {
		if got := isWithinForOS(tc.path, tc.base, true); got != tc.want {
			t.Errorf("within(%q, %q) = %v, want %v", tc.path, tc.base, got, tc.want)
		}
	}
}

func TestPathNormalizationResolvesParentsAfterRebuilding(t *testing.T) {
	for _, tc := range []struct {
		path, want string
		windows    bool
	}{
		{`\\?\C:\cache/sub\..`, `\\?\C:\cache`, true},
		{`\\?\C:\cache/sub\..\other`, `\\?\C:\cache\other`, true},
		{`a/b/../c`, `a/c`, false},
		{`a/..`, ``, false},
		{`../a`, `../a`, false},
		{`../../a`, `../../a`, false},
		{`/../a`, `/a`, false},
	} {
		if got := normalizeForOS(tc.path, tc.windows); got != tc.want {
			t.Errorf("normalize(%q, windows=%v) = %q, want %q", tc.path, tc.windows, got, tc.want)
		}
	}
	if !isWithinForOS(`\\?\C:\cache/sub\..`, `\\?\C:\cache`, true) {
		t.Error("rebuilt parent should remain within cache")
	}
}
