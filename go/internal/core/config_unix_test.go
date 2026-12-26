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
// not. Any other `..` is removed as text, as before, so a spelling that
// does not step out of a link stays as it was.
func TestDirectoryOverridesStepOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	for _, dir := range []string{"A", "B/sub", "real/sub", "rel/sub"} {
		must(t, os.MkdirAll(at(dir), 0o755))
	}
	must(t, os.WriteFile(at("A", "file"), nil, 0o644))
	for link, target := range map[string]string{
		"A/link":      at("B", "sub"),
		"alias":       at("real"),
		"real/l2":     at("real", "sub"),
		"rel/link":    "sub",
		"A/dangling":  at("missing"),
		"A/file-link": at("A", "file"),
	} {
		must(t, os.Symlink(target, at(link)))
	}
	t.Chdir(root)
	link, alias, b := at("A", "link"), at("alias"), at("B")

	// How each spelling resolves. Where the input names something that
	// exists, the system must agree that both name the same file.
	for _, tc := range []struct{ input, want string }{
		{link + "/..", b},
		{link + "/../new", at("B", "new")},
		{link + "/../new/../other", at("B", "other")},
		{root + "/A/new/../link/..", b},
		{"A/link/..", b},
		{"rel/link/..", at("rel")},
		{alias + "/l2/../x", at("real", "x")},
		{alias + "/l2/../../x", at("x")},
		// No link directly before `..`: the text is cleaned, as before.
		{alias + "/sub/../x", at("alias", "x")},
		{alias + "/missing/../x", at("alias", "x")},
		{link + "/deep/..", link},
		{at("A", "file") + "/..", at("A")},
		{at("A", "file") + "/../new", at("A", "new")},
		{at("A", "dangling") + "/..", at("A")},
		{at("A", "file-link") + "/..", at("A")},
		{"./a..b/", "./a..b/"},
		{link, link},
	} {
		got := ResolveParentSteps(tc.input)
		if got != tc.want {
			t.Errorf("ResolveParentSteps(%q) = %q, want %q", tc.input, got, tc.want)
		}
		if raw, err := os.Stat(tc.input); err == nil {
			if resolved, err := os.Stat(got); err != nil || !os.SameFile(raw, resolved) {
				t.Errorf("%q and its resolution %q name different files (%v)", tc.input, got, err)
			}
		}
	}

	// On a volume that ignores case, a link whose target spells its own
	// parent in another case steps to the parent as the target spells it.
	must(t, os.MkdirAll(at("Case", "sub"), 0o755))
	if info, err := os.Stat(at("case")); err == nil && info.IsDir() {
		must(t, os.Symlink(at("case", "sub"), at("Case", "link")))
		if got, want := ResolveParentSteps(at("Case")+"/link/.."), at("case"); got != want {
			t.Errorf("ResolveParentSteps through a link spelled in another case = %q, want %q", got, want)
		}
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

	// Every override reads its value through the same resolution.
	for _, tc := range []struct{ name, override, want string }{
		{"existing", link + "/..", b},
		{"not made yet", link + "/../new", at("B", "new")},
		{"relative", "A/link/..", b},
		{"link without parent step", link, link},
	} {
		check := func(what, got, want string) {
			t.Helper()
			if got != want {
				t.Errorf("%s: %s = %q, want %q", tc.name, what, got, want)
			}
		}
		t.Setenv("MJ_DATA_DIR", tc.override)
		check("MJ_DATA_DIR database", CurrentDataLayout().Database(), filepath.Join(tc.want, "mj.sqlite3"))
		unset("MJ_DATA_DIR")

		t.Setenv("MJ_CONFIG_DIR", tc.override)
		check("MJ_CONFIG_DIR config.toml", ConfigPath(), filepath.Join(tc.want, "config.toml"))
		unset("MJ_CONFIG_DIR")

		t.Setenv(SessionIndexEnv, tc.override)
		index, err := SessionIndexDBPath()
		if err != nil {
			t.Fatal(err)
		}
		check(SessionIndexEnv, index, filepath.Join(tc.want, "index.db"))
		unset(SessionIndexEnv)

		// macOS keeps both roots under the home directory instead.
		if runtime.GOOS != "darwin" && filepath.IsAbs(tc.override) {
			t.Setenv("XDG_DATA_HOME", tc.override)
			check("XDG_DATA_HOME data directory", CurrentDataLayout().Root(), filepath.Join(tc.want, ProductDir))
			t.Setenv("XDG_CONFIG_HOME", tc.override)
			check("XDG_CONFIG_HOME config.toml", ConfigPath(), filepath.Join(tc.want, ProductDir, "config.toml"))
		}

		// XDG ignores a relative runtime directory, so the control sockets
		// fall back to the data directory.
		t.Setenv("XDG_RUNTIME_DIR", tc.override)
		if filepath.IsAbs(tc.override) {
			check("XDG_RUNTIME_DIR control sockets", defaultControlDir("default"), filepath.Join(tc.want, "mjolnir", "default"))
		} else {
			check("relative XDG_RUNTIME_DIR control sockets", defaultControlDir("default"), CurrentDataLayout().SSHDir())
		}

		// The home directory, and the skills and harness homes under it. A
		// relative home is returned as set: it depends on the working
		// directory, and ExpandHome refuses it.
		t.Setenv("HOME", tc.override)
		home, _ := UserHome()
		if !filepath.IsAbs(tc.override) {
			check("relative HOME", home, tc.override)
		} else {
			check("HOME", home, tc.want)
			skills := CanonicalSkillSources(HarnessKindClaude)
			check("HOME shared skills", *skills.SharedDir, filepath.Join(tc.want, ".agents", "skills"))
			check("HOME Claude home", *skills.HarnessHome, filepath.Join(tc.want, ".claude"))
			t.Setenv("XDG_CONFIG_HOME", tc.override)
			check("XDG_CONFIG_HOME OpenCode skills home", *CanonicalSkillSources(HarnessKindOpenCode).HarnessHome,
				filepath.Join(tc.want, HarnessKindOpenCode.ProductLeaf()))
		}
		t.Setenv("HOME", root)
	}

	// A test hook marks the directory the system reaches.
	const hook = "parent_step"
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK_DIR", link+"/..")
	EnableTestHooks()
	t.Cleanup(func() { testHooksEnabled.Store(false) })
	for _, dir := range []string{at("A"), b} {
		must(t, os.WriteFile(filepath.Join(dir, hook+".continue"), nil, 0o644))
	}
	must(t, ReachTestHook(hook))
	if _, err := os.Stat(filepath.Join(b, hook+".reached")); err != nil {
		t.Errorf("test hook marker not in the directory MJ_TEST_HOOK_DIR names: %v", err)
	}

	// The resolved home is remembered until HOME changes, so a link
	// retargeted while mj runs does not move it, and a path without `~`
	// expands without asking for the home.
	t.Setenv("HOME", link+"/..")
	if home, _ := UserHome(); home != b {
		t.Fatalf("UserHome = %q, want %q", home, b)
	}
	must(t, os.MkdirAll(at("C", "sub"), 0o755))
	must(t, os.Remove(link))
	must(t, os.Symlink(at("C", "sub"), link))
	if home, _ := UserHome(); home != b {
		t.Errorf("UserHome after the link moved = %q, want the remembered %q", home, b)
	}
	t.Setenv("HOME", link+"/../")
	if home, _ := UserHome(); home != at("C") {
		t.Errorf("UserHome after HOME changed = %q, want %q", home, at("C"))
	}
	must(t, os.Remove(link))
	must(t, os.Symlink(at("B", "sub"), link))
	t.Setenv("HOME", "")
	must(t, os.Unsetenv("HOME"))
	if got, err := ExpandLocal(at("A", "x")); err != nil || got != at("A", "x") {
		t.Errorf("ExpandLocal of a path without ~ = %q, %v", got, err)
	}
	t.Setenv("HOME", root)

	// AWS credentials staged at a path relative to `$HOME` are found there.
	profile := filepath.Join(b, "profile")
	must(t, os.MkdirAll(profile, 0o755))
	if _, err := awsTestCredentials(t).Install(profile, "profile"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link+"/..")
	if state, err := AwsCredentialsState(profile); err != nil || !state.Present {
		t.Errorf("AWS credentials under HOME = %q: present %v, error %v", link+"/..", state.Present, err)
	}
	t.Setenv("HOME", root)

	// Slopcop's stored login is read from the configuration directory the
	// system reaches. macOS keeps that directory under the home directory.
	if runtime.GOOS != "darwin" {
		unset(TokenEnv)
		unset(ServiceEnv)
		t.Setenv("XDG_CONFIG_HOME", link+"/..")
		must(t, os.MkdirAll(filepath.Join(b, "slopcop"), 0o755))
		must(t, os.WriteFile(filepath.Join(b, "slopcop", "config.json"), []byte(`{"token":"stored"}`), 0o600))
		if login, err := HostLogin(); err != nil || login == nil {
			t.Errorf("slopcop login under XDG_CONFIG_HOME = %q: %v, error %v", link+"/..", login, err)
		}
	}

	// Whether a data directory override shares the user's session index,
	// before the directory is made and after, and whether a development
	// build is refused it as the default store.
	if runtime.GOOS == "darwin" {
		return
	}
	buildDir := at("checkout", "go", "bin")
	must(t, os.MkdirAll(filepath.Join(buildDir, developmentBuildMarker), 0o755))
	const (
		guardNever = iota
		guardOnceMade
		guardAlways
	)
	for _, tc := range []struct {
		name, dataHome, override, made, root string
		shared                               bool
		guard                                int
	}{
		{"parent step out of a link in the data home", link + "/..", filepath.Join(b, ProductDir),
			at("B", ProductDir), at("B", ProductDir), true, guardAlways},
		{"parent step after a directory through an alias", alias, alias + "/sub/../" + ProductDir,
			at("real", ProductDir), at("alias", ProductDir), true, guardAlways},
		{"link beside itself through an alias", alias, alias + "/l2/../" + ProductDir,
			at("real", ProductDir), at("real", ProductDir), false, guardOnceMade},
		{"parent step after a directory, other spelling", alias, at("real", "sub") + "/../" + ProductDir,
			at("real", ProductDir), at("real", ProductDir), false, guardOnceMade},
		{"link to the default", at("real"), filepath.Join(alias, ProductDir),
			at("real", ProductDir), filepath.Join(alias, ProductDir), false, guardOnceMade},
		{"relative spelling of the default", at("real"), filepath.Join("real", ProductDir),
			at("real", ProductDir), filepath.Join("real", ProductDir), false, guardOnceMade},
		{"parent step out of a link elsewhere", at("A"), link + "/../" + ProductDir,
			at("B", ProductDir), at("B", ProductDir), false, guardNever},
		{"parent step out of a link to the default", b, link + "/../" + ProductDir,
			at("B", ProductDir), at("B", ProductDir), true, guardAlways},
	} {
		must(t, os.RemoveAll(tc.made))
		for _, made := range []bool{false, true} {
			if made {
				must(t, os.MkdirAll(tc.made, 0o755))
			}
			stage := map[bool]string{false: "before it is made", true: "after it is made"}[made]
			t.Setenv("XDG_DATA_HOME", tc.dataHome)
			t.Setenv("MJ_DATA_DIR", tc.override)
			if got := CurrentDataLayout().Root(); got != tc.root {
				t.Errorf("%s, %s: data directory = %q, want %q", tc.name, stage, got, tc.root)
			}
			wantIndex := filepath.Join(tc.root, "sessionwiki", "index.db")
			if tc.shared {
				dataHome, _ := userDataDir()
				wantIndex = filepath.Join(dataHome, "sessionwiki", "index.db")
			}
			index, err := SessionIndexDBPath()
			if err != nil {
				t.Fatal(err)
			}
			if index != wantIndex {
				t.Errorf("%s, %s: session index = %q, want %q", tc.name, stage, index, wantIndex)
			}
			if err := ApplyInstanceFlag(nil); err != nil {
				t.Fatal(err)
			}
			value, set := os.LookupEnv(SessionIndexEnv)
			if tc.shared && set {
				t.Errorf("%s, %s: set %s=%q for a shared index", tc.name, stage, SessionIndexEnv, value)
			}
			if !tc.shared && value != filepath.Dir(wantIndex) {
				t.Errorf("%s, %s: %s = %q, want %q", tc.name, stage, SessionIndexEnv, value, filepath.Dir(wantIndex))
			}
			_, refused := developmentBuildControllingDefaultStore(filepath.Join(buildDir, "mj"), CurrentDataLayout().Root(), defaultDataDir())
			if want := tc.guard == guardAlways || tc.guard == guardOnceMade && made; refused != want {
				t.Errorf("%s, %s: development build refused = %v, want %v", tc.name, stage, refused, want)
			}
			unset(SessionIndexEnv)
			unset("MJ_DATA_DIR")
		}
	}
}

// The rename that stores a token file replaces a FIFO at the path without
// opening it, so the check before a sign-in lets one through (#2892) and the
// write leaves a regular file in its place.
func TestTokenFileWriteReplacesAFIFOThePreflightAllows(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "profiles", "claude")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "claude-oauth-token")
	configTestMkfifo(t, path)

	if err := PrepareClaudeOauthTokenPath(path); err != nil {
		t.Fatal(err)
	}
	if err := WriteClaudeOauthToken(path, []byte("sk-ant-oat01-example")); err != nil {
		t.Fatal(err)
	}
	if token, ok, err := ReadClaudeOauthToken(path); err != nil || !ok || token != "sk-ant-oat01-example" {
		t.Fatalf("read %q %v %v", token, ok, err)
	}
}

// The managed cache root is joined under HOME or XDG_CACHE_HOME, so a `..`
// after a link in either must step out of the link's target as the system
// does, as the directory overrides do.
func TestManagedCacheRootStepsOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must(t, os.MkdirAll(filepath.Join(root, "A"), 0o755))
	must(t, os.MkdirAll(filepath.Join(root, "B", "sub"), 0o755))
	must(t, os.Symlink(filepath.Join(root, "B", "sub"), filepath.Join(root, "A", "link")))
	named := filepath.Join(root, "A", "link") + "/.."
	b := filepath.Join(root, "B")
	for _, tc := range []struct {
		name        string
		environment map[string]string
		want        string
	}{
		{"HOME", map[string]string{"HOME": named}, filepath.Join(b, ".cache", managedRuntimesDir, managedHarnessesDir)},
		{"XDG_CACHE_HOME", map[string]string{"HOME": "/unused", "XDG_CACHE_HOME": named}, filepath.Join(b, managedRuntimesDir, managedHarnessesDir)},
	} {
		got, err := ManagedHarnessCacheRoot(tc.environment)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: ManagedHarnessCacheRoot = %q, want %q", tc.name, got, tc.want)
		}
	}
}
