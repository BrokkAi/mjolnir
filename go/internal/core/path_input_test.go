// Port of the tests in mj-core/src/path_input.rs.

package core

import (
	"runtime"
	"testing"
)

func TestExpandsOnlyTheLeadingHomeComponent(t *testing.T) {
	home := "/home/test user"
	for _, row := range [][2]string{
		{"~", "/home/test user"},
		{"~/資料/a b", "/home/test user/資料/a b"},
		{"relative/~", "relative/~"},
		{"/absolute/~", "/absolute/~"},
		{"./~", "./~"},
		{"$HOME/file", "$HOME/file"},
		{"~/$(touch nope)", "/home/test user/$(touch nope)"},
	} {
		expanded, err := ExpandHome(row[0], &home)
		if err != nil {
			t.Fatalf("%q: %v", row[0], err)
		}
		// Rust compares the paths, so a trailing separator does not count.
		if comparePaths(expanded, row[1]) != 0 {
			t.Fatalf("%q expanded to %q, want %q", row[0], expanded, row[1])
		}
	}
	if _, err := ExpandHome("~/file", nil); err == nil {
		t.Fatal("expanded without a home")
	}
	if _, err := ExpandHome("~someone/file", &home); err == nil {
		t.Fatal("expanded a named user")
	}
	relative := "relative"
	if _, err := ExpandHome("~/file", &relative); err == nil {
		t.Fatal("expanded onto a relative home")
	}
}

// A Windows target's home is a drive path, which joins with `\` and keeps
// non-ASCII names; a POSIX host's literal backslash stays a name character.
func TestExpandsAWindowsHomeWithItsOwnSeparators(t *testing.T) {
	home := `C:\Users\Jörg`
	for _, row := range [][2]string{
		{"~", `C:\Users\Jörg`},
		{"~/repo", `C:\Users\Jörg\repo`},
		{"~/\\repo", `C:\Users\Jörg\\repo`},
		{"~/dir/日本語/repo", `C:\Users\Jörg\dir\日本語\repo`},
		{"~/a\\b", `C:\Users\Jörg\a\b`},
		{"relative/~", "relative/~"},
	} {
		expanded, err := ExpandHome(row[0], &home)
		if err != nil {
			t.Fatalf("%q: %v", row[0], err)
		}
		if comparePaths(expanded, row[1]) != 0 {
			t.Fatalf("%q expanded to %q, want %q", row[0], expanded, row[1])
		}
	}
	if _, err := ExpandHome("~alice/x", &home); err == nil {
		t.Fatal("expanded a named user")
	}
	posix := "/home/dev"
	expanded, err := ExpandHome("~/foo\\bar", &posix)
	if err != nil || comparePaths(expanded, "/home/dev/foo\\bar") != 0 {
		t.Fatalf("expanded = %q, %v", expanded, err)
	}
}

// An SSH host's separators decide what `~` is, whatever this controller is:
// a Windows host also takes `~\`, and on a POSIX host `\` is a name character.
func TestExpandsHomeByTheSSHHostsSeparators(t *testing.T) {
	windows, posix := `C:\Users\Jörg`, "/home/dev"
	for _, row := range []struct {
		os         SshHostOs
		home, path string
		want       string
	}{
		{SshHostOsWindows, windows, "~", windows},
		{SshHostOsWindows, windows, `~\Doc`, `C:\Users\Jörg\Doc`},
		{SshHostOsWindows, windows, `~\Documents\`, `C:\Users\Jörg\Documents`},
		{SshHostOsWindows, windows, `~/dir\日本語`, `C:\Users\Jörg\dir\日本語`},
		{SshHostOsWindows, windows, `\~\x`, `\~\x`},
		{SshHostOsPosix, posix, "~", posix},
		{SshHostOsPosix, posix, `~/foo\bar`, `/home/dev/foo\bar`},
	} {
		expanded, err := ExpandHomeForSSH(row.os, row.path, &row.home)
		if err != nil || expanded != row.want {
			t.Errorf("%s %q expanded to %q, %v; want %q", row.os, row.path, expanded, err, row.want)
		}
	}
	for _, named := range []string{`~\Doc`, `~alice/x`} {
		if _, err := ExpandHomeForSSH(SshHostOsPosix, named, &posix); err == nil {
			t.Errorf("a POSIX host expanded %q", named)
		}
	}
	if _, err := ExpandHomeForSSH(SshHostOsWindows, `~alice\x`, &windows); err == nil {
		t.Error("a Windows host expanded a named user")
	}
	if expanded, err := ExpandHomeForSSH(SshHostOsPosix, "~/foo:bar", &posix); err != nil || expanded != "/home/dev/foo:bar" {
		t.Errorf("a POSIX host's `:` is a name character: %q, %v", expanded, err)
	}
}

// A drive or stream below a Windows home would leave it (`~/D:/repo` joins
// to `D:\repo`), so it is refused, whichever function expands it.
func TestAWindowsHomeRefusesADriveOrStreamBelowIt(t *testing.T) {
	home := `C:\Users\Jörg`
	expanders := map[string]func(string) (string, error){
		"ExpandHomeForSSH": func(path string) (string, error) { return ExpandHomeForSSH(SshHostOsWindows, path, &home) },
		"ExpandHome":       func(path string) (string, error) { return ExpandHome(path, &home) },
	}
	for name, expand := range expanders {
		for _, path := range []string{"~/D:/repo", "~/a:stream", "~/dir/D:"} {
			if expanded, err := expand(path); err == nil {
				t.Errorf("%s expanded %q to %q", name, path, expanded)
			}
		}
		for path, want := range map[string]string{"~": home, "~/": home, "~/.": home, "~/dir/repo": `C:\Users\Jörg\dir\repo`} {
			if expanded, err := expand(path); err != nil || expanded != want {
				t.Errorf("%s %q = %q, %v; want %q", name, path, expanded, err, want)
			}
		}
	}
	for _, path := range []string{`~\D:\repo`, `~\a:stream`} {
		if expanded, err := ExpandHomeForSSH(SshHostOsWindows, path, &home); err == nil {
			t.Errorf("expanded %q to %q", path, expanded)
		}
	}
	if expanded, err := ExpandHomeForSSH(SshHostOsWindows, `~\`, &home); err != nil || expanded != home {
		t.Errorf("~\\ = %q, %v", expanded, err)
	}
}

// A draft does not yet know its target, so a Windows target's `~\` passes
// as a drive path does, still without `..`. The GitHub token is read on this
// machine, where `~\` names a user unless this machine is Windows.
func TestDraftPathsAcceptAWindowsHomeThatOnlyThisMachineReads(t *testing.T) {
	if err := ValidateAbsoluteInput(`~\dir\repo`); err != nil {
		t.Fatalf("refused ~\\dir\\repo: %v", err)
	}
	for _, path := range []string{`~\dir\..\repo`, `~\dir/../repo`, `~\D:\repo`, `~\a:stream`} {
		if err := ValidateAbsoluteInput(path); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	// `:` is an ordinary character in a POSIX name; a Windows target refuses
	// it when it expands the path.
	if err := ValidateAbsoluteInput("~/foo:bar"); err != nil {
		t.Errorf("refused ~/foo:bar: %v", err)
	}
	token := `~\token`
	err := GithubConfig{SessionTokenPath: &token}.Validate()
	if refused := err != nil; refused != (runtime.GOOS != "windows") {
		t.Fatalf("session_token_path %q on %s: %v", token, runtime.GOOS, err)
	}
}

// The expected texts are what a compiled Rust 1.99.1 prints for
// `format!("{:?}", OsStr::from_bytes(bytes))`.
func TestRustOsStrDebugMatchesWhatRustPrints(t *testing.T) {
	for _, test := range []struct{ name, raw, want string }{
		{"a single quote", "it's", `"it's"`},
		{"invalid bytes around a quote and a double quote", "\xff'\xfe\"", `"\xFF'\xFE\""`},
		{"a backslash", `back\slash`, `"back\\slash"`},
		{"controls", "tab\tnl\ncr\rnul\x00esc\x1b", `"tab\tnl\ncr\rnul\0esc\u{1b}"`},
		{"an emoji and a joiner", "emoji \U0001F600 \U0001F468\u200d\U0001F469", "\"emoji \U0001F600 \U0001F468\\u{200d}\U0001F469\""},
		{"a truncated sequence", "\xe2\x82", `"\xE2\x82"`},
		{"an overlong sequence", "\xc0\xaf", `"\xC0\xAF"`},
		{"a surrogate", "\xed\xa0\x80", `"\xED\xA0\x80"`},
		{"a value above U+10FFFF", "\xf4\x90\x80\x80", `"\xF4\x90\x80\x80"`},
		{"a combining mark", "a\u0301b", `"a\u{301}b"`},
	} {
		if got := RustOsStrDebug(test.raw); got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
	}
}
