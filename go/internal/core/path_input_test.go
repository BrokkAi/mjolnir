// Port of the tests in mj-core/src/path_input.rs.

package core

import "testing"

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
