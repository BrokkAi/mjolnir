//go:build unix

package mjimport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The system follows a link before it steps out with `..`. OpenCode's home
// read from XDG_CONFIG_HOME must be the one core names as the user's own,
// or its sessions are looked for in a staged home's data directory instead
// of the user's XDG data directory.
func TestHarnessConfigHomeStepsOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	for _, dir := range []string{"A", "B/sub", "data"} {
		if err := os.MkdirAll(at(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(at("B", "sub"), at("A", "link")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", at("A", "link")+"/..")
	t.Setenv("XDG_DATA_HOME", at("data"))
	kind := core.HarnessKindOpenCode
	home, err := HarnessConfigHome(kind)
	if err != nil {
		t.Fatal(err)
	}
	if want := at("B", kind.ProductLeaf()); home != want {
		t.Errorf("HarnessConfigHome = %q, want %q", home, want)
	}
	if data, ok := kind.NestedDataDir(home); !ok || data != at("data", kind.ProductLeaf()) {
		t.Errorf("NestedDataDir(%q) = %q, %v; want %q", home, data, ok, at("data", kind.ProductLeaf()))
	}
}
