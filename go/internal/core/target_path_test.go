// Port of the tests in mj-core/src/target_path.rs.

package core

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	resolved, err := ResolveGitPath(SshHostOsPosix, "/home/dev/project", ".git/info/exclude")
	if err != nil || resolved != "/home/dev/project/.git/info/exclude" {
		t.Fatalf("resolved = %q, %v", resolved, err)
	}
}

// Rust: the `normalize_tests` module, cfg(unix).
func TestDotDotCannotMakeAnOutsidePathLookInside(t *testing.T) {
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
		`C:\Users\dev`:        true,
		"d:/work":             true,
		"/work":               false,
		`C:work`:              false,
		`\\server\share`:      false,
		`//server/share/repo`: false,
		`\\?\C:\repo`:         false,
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
	// Any path Windows reads as absolute replaces the base, not only a drive.
	for _, absolute := range []string{`D:\other`, `\\server\share\x`, `//server/share/x`, `\\?\C:\x`, `\\?\UNC\server\share\x`, `\\?\Volume{abc}\x`, `\\.\C:\x`} {
		if got, want := JoinForSSH(SshHostOsWindows, `C:\repo`, absolute), TextForSSH(SshHostOsWindows, absolute); got != want {
			t.Errorf("JoinForSSH(Windows, C:\\repo, %q) = %q, want %q", absolute, got, want)
		}
	}

	if got := TextForSSH(SshHostOsWindows, "a/b"); got != `a\b` {
		t.Errorf("text = %q", got)
	}
	if got := TextForSSH(SshHostOsPosix, "a/b"); got != "a/b" {
		t.Errorf("text = %q", got)
	}
	if got := TextForSSH(SshHostOsPosix, `a\b`); got != `a\b` {
		t.Errorf("POSIX target backslash: %q", got)
	}
}

// A POSIX container mount source or cache directory stays a POSIX path on a
// Linux controller; only a project path may be a Windows drive path. On a
// Windows controller a drive path is this controller's own, so it is absolute
// on the host there.
func TestADrivePathIsAbsoluteOnlyForAProject(t *testing.T) {
	for _, path := range []string{"C:/work", `C:\work`, `C:\`} {
		if got, want := IsAbsoluteOnHostOrTarget(path), runtime.GOOS == "windows"; got != want {
			t.Errorf("%q absolute on the host or target = %v, want %v", path, got, want)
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
	// A drive path is a mount source only on the controller it belongs to: a
	// Windows controller's local engine mounts it, a POSIX one has none.
	for _, source := range []string{"C:/work", `C:\work`} {
		if accepted, want := ValidateAdditionalMounts(mount(source)) == nil, runtime.GOOS == "windows"; accepted != want {
			t.Errorf("%s: mount source accepted = %v, want %v", source, accepted, want)
		}
	}
}

// An engine reads `:` and `,` in a mount path as separators, and an unknown
// access must not turn into a writable mount; a stored record keeps loading
// either way, so the refusal comes when the mount is next used.
func TestAdditionalMountsRefuseTextAnEngineWouldSplit(t *testing.T) {
	onWindows := runtime.GOOS == "windows"
	for _, row := range []struct {
		name   string
		mount  AdditionalMount
		wantOk bool
	}{
		{"posix", AdditionalMount{Source: "/data/my dir", Destination: "/mnt/data", Access: MountAccessCow}, true},
		{"read-write", AdditionalMount{Source: "/data", Destination: "/mnt/data", Access: MountAccessRw}, true},
		{"drive source", AdditionalMount{Source: `C:\work\dir`, Destination: "/mnt/data", Access: MountAccessRo}, onWindows},
		{"drive source with options", AdditionalMount{Source: `C:\work:rw`, Destination: "/mnt/data", Access: MountAccessRo}, false},
		{"unknown access", AdditionalMount{Source: "/data", Destination: "/mnt/data", Access: "readonly"}, false},
		{"empty access", AdditionalMount{Source: "/data", Destination: "/mnt/data"}, false},
		{"colon in source", AdditionalMount{Source: "/data:rw", Destination: "/mnt/data", Access: MountAccessRo}, false},
		{"comma in source", AdditionalMount{Source: "/data,readonly", Destination: "/mnt/data", Access: MountAccessRo}, false},
		{"colon in destination", AdditionalMount{Source: "/data", Destination: "/mnt/data:rshared", Access: MountAccessRw}, false},
		{"comma in destination", AdditionalMount{Source: "/data", Destination: "/mnt/data,target=/etc", Access: MountAccessRw}, false},
		{"newline in source", AdditionalMount{Source: "/data\n--privileged", Destination: "/mnt/data", Access: MountAccessRo}, false},
		{"NUL in destination", AdditionalMount{Source: "/data", Destination: "/mnt/da\x00ta", Access: MountAccessRo}, false},
		{"DEL in destination", AdditionalMount{Source: "/data", Destination: "/mnt/da\x7fta", Access: MountAccessRo}, false},
		{"parent in source", AdditionalMount{Source: "/data/../etc", Destination: "/mnt/data", Access: MountAccessRo}, false},
		{"parent in destination", AdditionalMount{Source: "/data", Destination: "/mnt/../etc", Access: MountAccessRo}, false},
	} {
		err := ValidateAdditionalMounts([]AdditionalMount{row.mount})
		if (err == nil) != row.wantOk {
			t.Errorf("%s: ValidateAdditionalMounts = %v, accepted should be %v", row.name, err, row.wantOk)
		}
		if err != nil {
			if _, refusal := RefusalOf(err); !refusal {
				t.Errorf("%s: %v is not a refusal a person can read", row.name, err)
			}
		}
		if stored := validateStoredAdditionalMounts([]AdditionalMount{row.mount}); stored != nil && IsAbsoluteOnHostOrTarget(row.mount.Source) && IsAbsolute(row.mount.Destination) && !slices.Contains(targetsPathComponents(row.mount.Destination), "..") {
			t.Errorf("%s: a stored mount with absolute paths must keep loading: %v", row.name, stored)
		}
	}
}

// A Windows host's Git prints drive paths with `/`, and a repository can sit
// at a drive, share, verbatim or device root; the helpers read them the same
// on every controller. A POSIX target's `//srv` is a directory, not a share,
// and keeps `\` in its names (#1974).
func TestAProjectPathKeepsItsRootAndFollowsItsTargetsSystem(t *testing.T) {
	type row struct {
		os        SshHostOs
		path      string
		parent    string
		hasParent bool
		name      string
		hasName   bool
	}
	windows, posix := SshHostOsWindows, SshHostOsPosix
	for _, r := range []row{
		{windows, "D:/repo/.git", "D:/repo", true, ".git", true},
		{windows, `D:\repo\.git`, `D:\repo`, true, ".git", true},
		{windows, "D:/.git", "D:/", true, ".git", true},
		{windows, `D:\.git`, `D:\`, true, ".git", true},
		{windows, "D:/repo/sub/", "D:/repo", true, "sub", true},
		{windows, "D:/repo", "D:/", true, "repo", true},
		{windows, "D:/", "", false, "", false},
		{windows, `D:\`, "", false, "", false},
		{windows, `D:\x`, `D:\`, true, "x", true},
		{windows, "D://", "", false, "", false},
		{windows, `\\server\share`, "", false, "share", true},
		{windows, `\\server\share\`, "", false, "share", true},
		{windows, `\\server\share\checkout`, `\\server\share`, true, "checkout", true},
		{windows, `//server/share/checkout`, `//server/share`, true, "checkout", true},
		{windows, `\\server\share\a\checkout`, `\\server\share\a`, true, "checkout", true},
		{windows, `\\?\C:\checkout`, `\\?\C:\`, true, "checkout", true},
		{windows, `\\?\C:\`, "", false, "", false},
		{windows, `\\?\UNC\server\share\checkout`, `\\?\UNC\server\share\`, true, "checkout", true},
		{windows, `\\?\UNC\server\share\`, "", false, "share", true},
		{windows, `\\?\Volume{abc}\checkout`, `\\?\Volume{abc}\`, true, "checkout", true},
		{windows, `\\?\Volume{abc}\`, "", false, "", false},
		{windows, `\\.\C:\checkout`, `\\.\C:\`, true, "checkout", true},
		{windows, `\\.\C:\`, "", false, "", false},
		{posix, "/srv/repo/.git", "/srv/repo", true, ".git", true},
		{posix, "//srv/users/alice", "//srv/users", true, "alice", true},
		{posix, "//srv/users", "//srv", true, "users", true},
		{posix, "//srv", "/", true, "srv", true},
		{posix, `/srv/a\b`, "/srv", true, `a\b`, true},
		{posix, `//srv/a\b/.git`, `//srv/a\b`, true, ".git", true},
		{posix, "/", "", false, "", false},
	} {
		parent, hasParent := ProjectParentForSSH(r.os, r.path)
		if parent != r.parent || hasParent != r.hasParent {
			t.Errorf("ProjectParentForSSH(%s, %q) = %q, %v; want %q, %v", r.os, r.path, parent, hasParent, r.parent, r.hasParent)
		}
		name, hasName := ProjectFileNameForSSH(r.os, r.path)
		if name != r.name || hasName != r.hasName {
			t.Errorf("ProjectFileNameForSSH(%s, %q) = %q, %v; want %q, %v", r.os, r.path, name, hasName, r.name, r.hasName)
		}
		// Without a target, text Windows reads as absolute is a Windows path.
		if r.os.IsWindows() {
			if got, ok := ProjectFileName(r.path); got != r.name || ok != r.hasName {
				t.Errorf("ProjectFileName(%q) = %q, %v; want %q, %v", r.path, got, ok, r.name, r.hasName)
			}
		}
	}
	// A parent that is a drive root is still a project path.
	parent, _ := ProjectParentForSSH(SshHostOsWindows, "D:/.git")
	if !IsProjectAbsolute(parent) {
		t.Error("D:/ is not project-absolute")
	}
}

func TestPathCanonicalWindowsPrefix(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		verbatim    bool
	}{
		{`//server/share`, `\\server\share`, false},
		{`\\server\share`, `\\server\share`, false},
		{`//./COM1`, `\\.\COM1`, false},
		{`c:`, `C:`, false},
		{`\\?\c:`, `\\?\C:`, true},
		{`//?/C:`, `\\?\C:`, false},
		{`\\?\UNC\server/a\share`, `\\?\UNC\server/a\share`, true},
	} {
		verbatim, got := canonicalWindowsPrefix(tc.input)
		if verbatim != tc.verbatim || got != tc.want {
			t.Errorf("canonical(%q) = %v, %q; want %v, %q", tc.input, verbatim, got, tc.verbatim, tc.want)
		}
	}
}

// Two spellings of one Windows path are one path to every comparison: a UNC
// root with or without the separator after it, and a prefix in either case
// or separator.
func TestWindowsPathSpellingsCompareTheSameEverywhere(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows prefixes exist only on Windows")
	}
	for _, pair := range [][2]string{
		{`\\server\share`, `\\server\share\`},
		{`//server/share`, `\\server\share\`},
		{`\\.\COM1`, `\\.\COM1\`},
		{`c:\repo`, `C:/repo/`},
	} {
		if !HostPathEqual(pair[0], pair[1]) {
			t.Errorf("%q and %q are not equal", pair[0], pair[1])
		}
		for _, base := range pair {
			for _, path := range pair {
				if !pathStartsWith(path+`\sub`, base) {
					t.Errorf("%q does not start with %q", path+`\sub`, base)
				}
				if rest, ok := pathStripPrefix(path+`\sub`, base); !ok || rest != "sub" {
					t.Errorf("strip %q from %q = %q, %v", base, path+`\sub`, rest, ok)
				}
			}
		}
	}
	// A drive is relative to its current directory, and a verbatim path is
	// taken as written: neither gains a root.
	for _, pair := range [][2]string{
		{`C:`, `C:\`},
		{`\\?\C:`, `\\?\C:\`},
	} {
		if HostPathEqual(pair[0], pair[1]) {
			t.Errorf("%q and %q are equal", pair[0], pair[1])
		}
	}
}

func TestHostPathKeyEquivalence(t *testing.T) {
	paths := []string{"", "/", "//", "/a", "/a/.", "/a//b", "/a/b/", "a", "a/../b", "a/b", "a\x00b", "a/b\x00c", `C:\a`, `c:/a`, `\\server\share`, `\\?\C:\a`, ".", ".."}
	for _, a := range paths {
		for _, b := range paths {
			if got, want := HostPathKey(a) == HostPathKey(b), HostPathEqual(a, b); got != want {
				t.Errorf("key equality for %q and %q = %v, want %v", a, b, got, want)
			}
		}
	}
}

func TestParentForSSHUsesTargetSeparators(t *testing.T) {
	for _, tc := range []struct {
		os         SshHostOs
		path, want string
	}{
		{SshHostOsWindows, `.local\profiles\id\muse`, `.local\profiles\id`},
		{SshHostOsWindows, `C:\profile\muse`, `C:\profile`},
		{SshHostOsWindows, `C:\muse`, `C:\`},
		{SshHostOsWindows, `C:/profile/muse`, `C:\profile`},
		{SshHostOsPosix, `/profile\\name/muse`, `/profile\\name`},
		{SshHostOsPosix, `/work/link/../muse/`, `/work/link/..`},
		{SshHostOsPosix, `/work/./muse`, `/work/.`},
		{SshHostOsPosix, `/`, `/`},
		{SshHostOsWindows, `C:\work\link\..\muse\`, `C:\work\link\..`},
		{SshHostOsWindows, `C:\work\.\muse`, `C:\work\.`},
		{SshHostOsWindows, `C:\`, `C:\`},
		{SshHostOsWindows, `\\server\share\`, `\\server\share\`},
		{SshHostOsWindows, `\\server\share\repo`, `\\server\share\`},
		{SshHostOsWindows, `//server/share/repo`, `\\server\share\`},
		{SshHostOsWindows, `\\?\C:\`, `\\?\C:\`},
		{SshHostOsWindows, `\\?\Volume{abc}\muse`, `\\?\Volume{abc}\`},
		{SshHostOsWindows, `\\.\C:\muse`, `\\.\C:\`},
		{SshHostOsWindows, `\\?\UNC\server\share\muse`, `\\?\UNC\server\share\`},
		{SshHostOsWindows, `\\?\UNC\server\share\folder\muse`, `\\?\UNC\server\share\folder`},
	} {
		if got := ParentForSSH(tc.os, tc.path); got != tc.want {
			t.Errorf("ParentForSSH(%s, %q) = %q, want %q", tc.os, tc.path, got, tc.want)
		}
	}
}

func TestJoinAndStripForSSHPreserveComponents(t *testing.T) {
	for _, tc := range []struct {
		os                             SshHostOs
		base, relative, joined, suffix string
	}{
		{SshHostOsPosix, `/work/link/..`, `./muse/.data`, `/work/link/.././muse/.data`, `./muse/.data`},
		{SshHostOsWindows, `C:\work\link\..`, `.\muse\.data`, `C:\work\link\..\.\muse\.data`, `./muse/.data`},
		{SshHostOsWindows, `\\server\share`, `repo`, `\\server\share\repo`, `repo`},
		{SshHostOsWindows, `\\?\C:\work`, `repo`, `\\?\C:\work\repo`, `repo`},
		{SshHostOsWindows, `\\?\UNC\server\share`, `repo`, `\\?\UNC\server\share\repo`, `repo`},
	} {
		if got := JoinForSSH(tc.os, tc.base, tc.relative); got != tc.joined {
			t.Errorf("JoinForSSH(%q, %q) = %q, want %q", tc.base, tc.relative, got, tc.joined)
		}
		if got, ok := StripPrefixForSSH(tc.os, tc.joined, tc.base); !ok || got != tc.suffix {
			t.Errorf("StripPrefixForSSH(%q, %q) = %q, %v", tc.joined, tc.base, got, ok)
		}
	}
}

// These outcomes are also compared with a Windows build's Join below.
func TestWindowsTargetJoinMatchesWindowsComponentOutcomes(t *testing.T) {
	for _, tc := range []struct{ base, relative, want string }{
		{`C:\repo`, `x`, `C:\repo\x`},
		{`C:\repo`, `\other`, `C:\other`},
		{`C:\repo`, `C:child`, `C:\child`},
		{`C:\repo`, `D:\other`, `D:\other`},
		{`C:\repo`, `\\server\share\x`, `\\server\share\x`},
		{`C:\repo`, `//server/share/x`, `\\server\share/x`},
		{`C:\parent`, `//server/share/repo`, `\\server\share/repo`},
		{`C:\repo`, `\\?\C:\x`, `\\?\C:\x`},
		// A verbatim path takes no `/`, so none may follow its `\\?\` (#2044).
		{`C:\repo`, `//?/C:/x/y`, `\\?\C:\x\y`},
		{`C:\repo`, `//?/UNC/server/share/repo`, `\\?\UNC\server\share\repo`},
		{`\\?\C:\repo`, `/other/x`, `\\?\C:\other\x`},
		{`C:\repo`, `.\child`, `C:\repo\.\child`},
		{`C:\repo`, `link\..\x`, `C:\repo\link\..\x`},
	} {
		if got := ResolveChildDirectoryForSSH(SshHostOsWindows, tc.base, tc.relative); got != tc.want {
			t.Errorf("join %q + %q = %q, want %q", tc.base, tc.relative, got, tc.want)
		}
	}
}

func TestNestedHomeForSSHPreservesTextualParents(t *testing.T) {
	for _, tc := range []struct {
		os                 SshHostOs
		home, config, data string
	}{
		{SshHostOsPosix, `/work/link/../muse`, `/work/link/..`, `/work/link/../muse/.data`},
		{SshHostOsWindows, `C:\work\link\..\muse`, `C:\work\link\..`, `C:\work\link\..\muse\.data`},
	} {
		environment := map[string]string{}
		HarnessKindMuseNative.ConfigureHomeEnvironmentForTarget(tc.home, tc.os, environment)
		if environment["XDG_CONFIG_HOME"] != tc.config || environment["XDG_DATA_HOME"] != tc.data {
			t.Errorf("%s home %q: config=%q data=%q", tc.os, tc.home, environment["XDG_CONFIG_HOME"], environment["XDG_DATA_HOME"])
		}
	}
}

func TestNestedHomeForSSHFollowsSymlinkBeforeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture exercises POSIX symlink resolution")
	}
	root := t.TempDir()
	work, child := filepath.Join(root, "work"), filepath.Join(root, "data", "child")
	for _, dir := range []string{work, child} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(child, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	home := work + "/link/../muse"
	environment := map[string]string{}
	HarnessKindMuseNative.ConfigureHomeEnvironmentForTarget(home, SshHostOsPosix, environment)
	// The temporary directory can itself lie behind a link, as /var does on
	// macOS, so the expected parent is resolved the same way.
	want, err := filepath.EvalSymlinks(filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(environment["XDG_CONFIG_HOME"])
	if err != nil || resolved != want {
		t.Fatalf("config parent %q resolved to %q, want %q: %v", environment["XDG_CONFIG_HOME"], resolved, want, err)
	}
}

func TestWindowsVerbatimFilesystemVolumes(t *testing.T) {
	for _, tc := range []struct{ path, volume, ordinary string }{
		{`\\?\C:\cache`, `\\?\C:`, `C:`},
		{`\\?\UNC\host\share\cache`, `\\?\UNC\host\share`, `\\host\share`},
		{`\\?\unc\host\share`, `\\?\unc\host\share`, `\\host\share`},
		{`\\?\UNC\host`, `\\?\UNC\host`, `\\?\UNC\host`},
		{`\\?\PIPE\mbx`, `\\?\PIPE`, `\\?\PIPE`},
		{`\\?\Volume{abc}\cache`, `\\?\Volume{abc}`, `\\?\Volume{abc}`},
	} {
		volume := tc.path[:windowsVolumeNameLen(tc.path)]
		if got := WindowsPathWithoutVerbatimPrefix(volume); volume != tc.volume || got != tc.ordinary {
			t.Errorf("%q has volume %q, ordinary spelling %q, want %q and %q", tc.path, volume, got, tc.volume, tc.ordinary)
		}
	}
}

func TestWindowsVerbatimFilesystemPath(t *testing.T) {
	for path, want := range map[string]bool{
		`\\?\C:\`:                     true,
		`\\?\UNC\server\share`:        true,
		`\\?\unc\server\share\.cache`: true,
		`\\?\C:`:                      false,
		`\\?\C:\cache\..\other`:       false,
		`\\?\C:\cache\.\other`:        false,
		`\\?\UNC\server\share\a/b`:    false,
		`\\?\PIPE\mbx`:                false,
		`C:\cache`:                    false,
	} {
		if got := IsWindowsVerbatimFilesystemPath(path); got != want {
			t.Errorf("IsWindowsVerbatimFilesystemPath(%q) = %v, want %v", path, got, want)
		}
	}
}
