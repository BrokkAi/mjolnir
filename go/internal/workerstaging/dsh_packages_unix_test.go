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

func TestDshPatchSymlinksAtReadinessAndStaging(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, patch := range []string{core.DshSdkPatchFile, core.DshHomePatchFile} {
		t.Run(patch, func(t *testing.T) {
			home := t.TempDir()
			profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
			profile.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})
			site := core.ProfileOnlySite(core.ThisMachineOS())
			link := filepath.Join(home, patch)
			const script = "export default 42"
			writeFixture(t, filepath.Join(filepath.Dir(link), "mine.mjs"), []byte(script))
			target := "shared.yml"
			if patch == core.DshSdkPatchFile {
				target = "../../shared.yml"
			}
			writeFixture(t, filepath.Join(home, "shared.yml"), []byte("- insert: [{id: mine, name: ./mine.mjs}]"))
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := profile.EnsureReadyAt("dsh", site); err != nil {
				t.Error(err)
			}
			sdk, err := stageDshPackageFixture(t, home)
			if err != nil {
				t.Fatal(err)
			}
			if got := readFixture(t, filepath.Join(sdk, "mj-plugins", filepath.Dir(patch), "mine.mjs")); got != script {
				t.Errorf("plugin = %q", got)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "outside.yml")
			writeFixture(t, outside, []byte("[]"))
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if err := profile.EnsureReadyAt("dsh", site); err == nil {
				t.Error("readiness accepted external patch")
			}
			if _, err := stageDshPackageFixture(t, home); err == nil {
				t.Error("staging accepted external patch")
			}
		})
	}
}
