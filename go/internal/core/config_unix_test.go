//go:build unix

// Port of the Unix parts of mj-core/src/config/tests.rs.

package core

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// configTestMkfifo makes a FIFO at path, as the Rust test's `libc::mkfifo`.
func configTestMkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
}

// The system follows a link before it steps out with `..`, and
// filepath.Join removes `link/..` as text, so each directory override
// must name the directory the system reaches, whether it exists yet or
// not, while an override without `..` stays as written.
func TestDirectoryOverridesStepOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"A", filepath.Join("B", "sub")} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "A", "link")
	if err := os.Symlink(filepath.Join(root, "B", "sub"), link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	b := filepath.Join(root, "B")
	cases := []struct{ name, override, want string }{
		{"existing", link + "/..", b},
		{"not made yet", link + "/../new", filepath.Join(b, "new")},
		{"missing part stepped out of", link + "/../new/../other", filepath.Join(b, "other")},
		{"missing part before a link", root + "/A/new/../link/..", b},
		{"relative", "A/link/..", b},
		{"link without parent step", link, link},
	}
	unset := func(name string) {
		t.Helper()
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"MJ_INSTANCE", "MJ_DATA_DIR", "MJ_CONFIG_DIR", SessionIndexEnv} {
		unset(name)
	}
	for _, tc := range cases {
		check := func(what, got, want string) {
			t.Helper()
			if got != want {
				t.Errorf("%s: %s = %q, want %q", tc.name, what, got, want)
			}
		}
		t.Setenv("MJ_DATA_DIR", tc.override)
		check("MJ_DATA_DIR database", CurrentDataLayout().Database(), filepath.Join(tc.want, "mj.sqlite3"))
		index, err := SessionIndexDBPath()
		if err != nil {
			t.Fatal(err)
		}
		check("MJ_DATA_DIR session index", index, filepath.Join(tc.want, "sessionwiki", "index.db"))
		if err := ApplyInstanceFlag(nil); err != nil {
			t.Fatal(err)
		}
		check("MJ_DATA_DIR session index for children", os.Getenv(SessionIndexEnv), filepath.Join(tc.want, "sessionwiki"))
		unset(SessionIndexEnv)
		unset("MJ_DATA_DIR")

		t.Setenv("MJ_CONFIG_DIR", tc.override)
		check("MJ_CONFIG_DIR config.toml", ConfigPath(), filepath.Join(tc.want, "config.toml"))
		unset("MJ_CONFIG_DIR")

		t.Setenv(SessionIndexEnv, tc.override)
		index, err = SessionIndexDBPath()
		if err != nil {
			t.Fatal(err)
		}
		check(SessionIndexEnv, index, filepath.Join(tc.want, "index.db"))
		unset(SessionIndexEnv)

		// macOS keeps both roots under the home directory instead.
		if runtime.GOOS != "darwin" {
			t.Setenv("XDG_DATA_HOME", tc.override)
			if filepath.IsAbs(tc.override) {
				check("XDG_DATA_HOME data directory", CurrentDataLayout().Root(), filepath.Join(tc.want, ProductDir))
			}
			t.Setenv("XDG_CONFIG_HOME", tc.override)
			if filepath.IsAbs(tc.override) {
				check("XDG_CONFIG_HOME config.toml", ConfigPath(), filepath.Join(tc.want, ProductDir, "config.toml"))
			}
		}
	}

	// An override naming the default data directory through a different
	// spelling still shares the user's one session index, before that
	// directory is made and after.
	if runtime.GOOS != "darwin" {
		alias := filepath.Join(root, "alias")
		if err := os.MkdirAll(filepath.Join(root, "real", "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "real"), alias); err != nil {
			t.Fatal(err)
		}
		spellings := []struct{ name, dataHome, override, made, index string }{
			{"parent step in the data home", link + "/..", filepath.Join(b, ProductDir),
				filepath.Join(b, ProductDir), filepath.Join(b, "sessionwiki", "index.db")},
			{"link in the data home", alias, alias + "/sub/../" + ProductDir,
				filepath.Join(root, "real", ProductDir), filepath.Join(alias, "sessionwiki", "index.db")},
		}
		for _, spelling := range spellings {
			for _, stage := range []string{"before it is made", "after it is made"} {
				if stage == "after it is made" {
					if err := os.MkdirAll(spelling.made, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("XDG_DATA_HOME", spelling.dataHome)
				t.Setenv("MJ_DATA_DIR", spelling.override)
				index, err := SessionIndexDBPath()
				if err != nil {
					t.Fatal(err)
				}
				if index != spelling.index {
					t.Errorf("%s, %s: session index = %q, want %q", spelling.name, stage, index, spelling.index)
				}
				if err := ApplyInstanceFlag(nil); err != nil {
					t.Fatal(err)
				}
				if value, ok := os.LookupEnv(SessionIndexEnv); ok {
					t.Errorf("%s, %s: set %s=%q", spelling.name, stage, SessionIndexEnv, value)
				}
				unset(SessionIndexEnv)
				unset("MJ_DATA_DIR")
			}
		}
	}

	// What the system cannot resolve either is left as written rather than
	// stepped out of as though it were a directory.
	file := filepath.Join(root, "A", "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "A", "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	fileLink := filepath.Join(root, "A", "file-link")
	if err := os.Symlink(file, fileLink); err != nil {
		t.Fatal(err)
	}
	for _, unresolvable := range []string{file + "/..", file + "/../new", dangling + "/..", fileLink + "/.."} {
		if got := resolveParentSteps(unresolvable); got != unresolvable {
			t.Errorf("resolveParentSteps(%q) = %q, want it unchanged", unresolvable, got)
		}
	}
}
