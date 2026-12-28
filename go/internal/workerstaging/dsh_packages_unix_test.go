//go:build unix

package workerstaging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDshPackageStagesPrivateExecutableHelpers(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte("- insert:\n    - id: mine\n      name: plugin\n"))
	pkg := filepath.Join("node_modules", "plugin")
	source := filepath.Join(home, "profiles/sdk", pkg)
	writeFixture(t, filepath.Join(source, "package.json"), []byte("{}"))
	for name, mode := range map[string]os.FileMode{"helper": 0o654, "data": 0o644} {
		path := filepath.Join(source, name)
		writeFixture(t, path, []byte(name))
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"helper": 0o700, "data": 0o600} {
		info, err := os.Stat(filepath.Join(sdk, pkg, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", name, got, want)
		}
	}
}
