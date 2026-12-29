package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstanceNamesAcceptSingleSegmentIdentifiers(t *testing.T) {
	for _, valid := range []string{"dev", "dev-2", "x.y_z", "A1", strings.Repeat("a", 64)} {
		if !IsValidInstanceName(valid) {
			t.Errorf("rejects valid %q", valid)
		}
	}
}

func TestInstanceNamesRejectEmptyAndPathEscapes(t *testing.T) {
	for _, invalid := range []string{"", "   ", ".", "..", "dev/dev", "../evil", `..\evil`,
		"has space", "semi;colon", "uniçode", strings.Repeat("a", 65)} {
		if IsValidInstanceName(invalid) {
			t.Errorf("accepts invalid %q", invalid)
		}
	}
}

func TestApplyInstanceFlagRejectsBadNamesWithoutTouchingTheEnvironment(t *testing.T) {
	// Validation runs before any environment mutation, so these cases cannot
	// leak state even though the environment is process-global.
	for _, invalid := range []string{"", "../evil", "has space"} {
		err := ApplyInstanceFlag(&invalid)
		if err == nil || !strings.Contains(err.Error(), "invalid instance id") {
			t.Errorf("unexpected error for %q: %v", invalid, err)
		}
	}
}

// Hard-won: 4ce2f9a7: test data directory overrides could read or write the user session index
func TestAnOverriddenDataDirectoryGetsItsOwnSessionIndex(t *testing.T) {
	defaultDir := "/home/user/.local/share/mjolnir"
	if _, ok := sessionIndexDirFor(nil, nil, defaultDir); ok {
		t.Fatal("without the override the user's own index is the right one")
	}
	overridden := "/tmp/lab/data"
	if dir, ok := sessionIndexDirFor(nil, &overridden, defaultDir); !ok || dir != filepath.Join("/tmp/lab/data", "sessionwiki") {
		t.Fatalf("a daemon with its own data directory indexes into its own directory, got %q", dir)
	}
	chosen := "/tmp/elsewhere"
	if _, ok := sessionIndexDirFor(&chosen, &overridden, defaultDir); ok {
		t.Fatal("an explicit choice is never overridden")
	}
}

// Hard-won: a daemon started with MJ_DATA_DIR set to the default directory used a stale private index
func TestAnOverrideNamingTheDefaultDataDirectorySharesTheUserIndex(t *testing.T) {
	defaultDir := "/home/user/.local/share/mjolnir"
	for _, same := range []string{"/home/user/.local/share/mjolnir", "/home/user/.local/share/mjolnir/"} {
		if _, ok := sessionIndexDirFor(nil, &same, defaultDir); ok {
			t.Errorf("%s is the default data directory, not an isolated one", same)
		}
	}
}

// A copied data directory must keep its ownership identity, and an existing
// store that upgrades in place must keep the identity its workers carry.
func TestInstanceIdentityIsSeededOnceAndFollowsACopiedDirectory(t *testing.T) {
	root := t.TempDir()
	fresh := filepath.Join(root, "fresh")
	first, err := EnsureInstanceIdentityAt("", fresh)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 16 {
		t.Fatalf("identity %q", first)
	}
	if string(first) == LegacyInstanceIdentityFor("", fresh) {
		t.Fatal("a new store gets a random identity, not the path hash")
	}
	if again, err := EnsureInstanceIdentityAt("", fresh); err != nil || again != first {
		t.Fatalf("second read %q, %v", again, err)
	}
	if named, err := EnsureInstanceIdentityAt("other-name", fresh); err != nil || named != first {
		t.Fatalf("an existing identity is never replaced: %q, %v", named, err)
	}
	copied := filepath.Join(root, "copy")
	if err := os.Mkdir(copied, 0o777); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(DataLayoutAt(fresh).InstanceIdentity())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DataLayoutAt(copied).InstanceIdentity(), body, 0o666); err != nil {
		t.Fatal(err)
	}
	if got, err := EnsureInstanceIdentityAt("", copied); err != nil || got != first {
		t.Fatalf("copy %q, %v", got, err)
	}

	for _, existing := range []string{"mj.sqlite3", "workers"} {
		store := filepath.Join(root, "store-"+existing)
		if err := os.Mkdir(store, 0o777); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(store, existing)
		if existing == "workers" {
			err = os.Mkdir(marker, 0o777)
		} else {
			err = os.WriteFile(marker, nil, 0o666)
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := EnsureInstanceIdentityAt("", store)
		if err != nil || string(got) != LegacyInstanceIdentityFor("", store) {
			t.Fatalf("an existing store keeps the identity its workers were stamped with: %q, %v", got, err)
		}
	}

	named := filepath.Join(root, "named")
	if got, err := EnsureInstanceIdentityAt("qa0916", named); err != nil || got != "qa0916" {
		t.Fatalf("named %q, %v", got, err)
	}
}

// Hard-won: 18de1bb4: recovery could act on workers belonging to another instance
func TestLegacyInstanceIdentityPrefersAValidInstanceName(t *testing.T) {
	dir := "/home/user/.local/share/mjolnir"
	if got := LegacyInstanceIdentityFor("qa0916", dir); got != "qa0916" {
		t.Fatalf("got %q", got)
	}
	if LegacyInstanceIdentityFor("../escape", dir) != LegacyInstanceIdentityFor("", dir) {
		t.Fatal("an invalid name falls back to the data-dir fingerprint")
	}
}

// Hard-won: 18de1bb4: recovery could act on workers belonging to another instance
func TestLegacyInstanceIdentityFingerprintsTheDataDirStably(t *testing.T) {
	first := LegacyInstanceIdentityFor("", "/srv/mj/one")
	if first != LegacyInstanceIdentityFor("", "/srv/mj/one") || first == LegacyInstanceIdentityFor("", "/srv/mj/two") {
		t.Fatal("fingerprint is not stable and distinct")
	}
	// The value the Rust build produces, so both builds agree on worker ownership.
	if first != "beb5f61489a6a79b" {
		t.Fatalf("unexpected fingerprint %q", first)
	}
}

func TestInstanceDirectoriesNestUnderInstancesAndRejectEscapes(t *testing.T) {
	base := filepath.FromSlash("/base/mjolnir")
	if got := withInstanceDir(base, "dev"); got != filepath.Join(base, "instances", "dev") {
		t.Fatalf("got %q", got)
	}
	// An invalid name never becomes a path segment, even if a future caller
	// skips startup validation: it falls back to the base directory.
	for _, instance := range []string{"", "../evil"} {
		if got := withInstanceDir(base, instance); got != base {
			t.Fatalf("%q: got %q", instance, got)
		}
	}
}

// Hard-won: f7272bb0: a development build migrated the live store and replaced its daemon
func TestDevelopmentBuildsMayNotControlTheDefaultStore(t *testing.T) {
	root := t.TempDir()
	defaultStore := filepath.Join(root, "share", "mjolnir")
	namedStore := filepath.Join(defaultStore, "instances", "dev")
	must(t, os.MkdirAll(namedStore, 0o755))
	buildDir := filepath.Join(root, "checkout", "go", "bin")
	must(t, os.MkdirAll(filepath.Join(buildDir, developmentBuildMarker), 0o755))
	must(t, os.MkdirAll(filepath.Join(buildDir, "deps"), 0o755))
	installed := filepath.Join(root, "local", "bin", "mj")
	must(t, os.MkdirAll(filepath.Dir(installed), 0o755))

	for _, executable := range []string{
		filepath.Join(buildDir, "mj"),
		// Linux names a rebuilt executable this way through /proc/self/exe.
		filepath.Join(buildDir, "mj (deleted)"),
		filepath.Join(buildDir, "deps", "mj"),
	} {
		if dir, ok := developmentBuildControllingDefaultStore(executable, defaultStore, defaultStore); !ok || dir != buildDir {
			t.Errorf("%s: got %q %v", executable, dir, ok)
		}
		// The same store reached through a different spelling is still the default.
		if _, ok := developmentBuildControllingDefaultStore(executable, filepath.Join(defaultStore, "instances", ".."), defaultStore); !ok {
			t.Errorf("%s: a respelled default store was not recognised", executable)
		}
		if _, ok := developmentBuildControllingDefaultStore(executable, namedStore, defaultStore); ok {
			t.Errorf("%s: a named instance was refused", executable)
		}
	}
	if _, ok := developmentBuildControllingDefaultStore(installed, defaultStore, defaultStore); ok {
		t.Error("an installed build was refused")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestConfigLoadFromMissingAndUnreadable(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing.toml")
	config, err := ConfigLoadFrom(missing)
	if err != nil || !ValueEqual(config, DefaultConfig()) {
		t.Fatalf("missing defaults: %v", err)
	}
	directory := filepath.Join(root, "config.toml")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigLoadFrom(directory); err == nil || !strings.Contains(err.Error(), directory) {
		t.Fatalf("read error missing path: %v", err)
	}
}

func TestSameOrOverlappingStoreDirs(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "store")
	if err := os.MkdirAll(filepath.Join(src, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := SameOrOverlappingStoreDirs(src, filepath.Join(src, "instances", "other")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		root,
		src,
		filepath.Join(src, "instances"),
		filepath.Join(src, "instances", "other", "sessions", "s1", "attachments", "export"),
		filepath.Join(src, ".mj-workspace-export-stage.backup"),
		filepath.Join(src, "tool-details", "missing"),
		filepath.Join(src, "sessions"),
	} {
		if SameOrOverlappingStoreDirs(src, path) == nil {
			t.Error(path)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Join(src, "sessions"), alias); err == nil {
		if SameOrOverlappingStoreDirs(src, filepath.Join(alias, "missing", "new")) == nil {
			t.Fatal("accepted symlink into source")
		}
		resolved, err := ResolveStoreRoot(filepath.Join(alias, "missing", "new"))
		if err != nil || !strings.HasSuffix(resolved, filepath.Join("sessions", "missing", "new")) {
			t.Fatalf("ResolveStoreRoot: %q, %v", resolved, err)
		}
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "absent"), dangling); err == nil {
		if _, err := ResolveStoreRoot(filepath.Join(dangling, "child")); err == nil {
			t.Fatal("accepted dangling symlink")
		}
	}
}

func TestNamedInstanceDataLayout(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "source")
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	dst, err := NamedInstanceDataLayout("dst")
	if err != nil || dst.Root() != filepath.Join(defaultDataDir(), "instances", "dst") {
		t.Fatal(dst, err)
	}
}

func TestRecoveryCommandsUseCurrentInstance(t *testing.T) {
	for instance, command := range map[string]string{"": "mj", "-work": "mj --instance=-work"} {
		t.Setenv(InstanceEnv, instance)
		fence := StoreFenced{IsCopy: true}
		if got := fence.Error(); strings.Count(got, "`"+command+" daemon unfence`") != 2 {
			t.Errorf("instance %q, fence instructions and agent warning: %s", instance, got)
		}
		move := MovePreparation{SourceRecovery: &MoveRecoveryNotice{}, SourceTargetTemplateID: "source"}
		move.Selection.SessionID = "s"
		for _, target := range []string{"source", "other"} {
			move.Selection.TargetTemplateID = &target
			want := target
			if target == "source" {
				want = "<target>"
			}
			if got, ok := move.RecoveryHint(); !ok || !strings.Contains(got, "`"+command+" resume --session s --target "+want+"`") {
				t.Errorf("instance %q, target %q, recovery hint: %s", instance, target, got)
			}
		}
	}
}
