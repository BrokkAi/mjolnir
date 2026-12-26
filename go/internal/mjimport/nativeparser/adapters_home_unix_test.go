//go:build unix

package nativeparser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The system follows a link before it steps out with `..`, so the native
// stores found under HOME and the XDG directories are the ones the system
// reaches, and Muse's own home, as core names it, is still recognized as
// native.
func TestNativeStoresStepOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	for _, dir := range []string{"A", "B/sub"} {
		if err := os.MkdirAll(at(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(at("B", "sub"), at("A", "link")); err != nil {
		t.Fatal(err)
	}
	stepOut := at("A", "link") + "/.."
	unset := func(name string) {
		t.Helper()
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %q, want %q", what, got, want)
		}
	}

	t.Setenv("HOME", stepOut)
	unset("XDG_CONFIG_HOME")
	unset("XDG_DATA_HOME")
	opencode, _ := (&OpenCode{}).Root()
	check("OpenCode root under HOME", opencode, at("B", ".local", "share", "opencode"))

	t.Setenv("XDG_DATA_HOME", stepOut)
	opencode, _ = (&OpenCode{}).Root()
	check("OpenCode root under XDG_DATA_HOME", opencode, at("B", "opencode"))

	t.Setenv("XDG_CONFIG_HOME", stepOut)
	t.Setenv("XDG_DATA_HOME", stepOut+"/data")
	home, ok := core.HarnessKindMuse.CanonicalHome()
	if !ok {
		t.Fatal("no Muse home")
	}
	museRoot := MuseInHome(home).sessionsRoot
	if museRoot == nil {
		t.Fatal("no Muse sessions root")
	}
	check("Muse sessions root of its own home", *museRoot, rustJoinPath(at("B", "data"), "muse/sessions"))
}
