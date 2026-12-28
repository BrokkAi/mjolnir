package workerstaging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func stageDshPackageFixture(t *testing.T, home string) (string, error) {
	t.Helper()
	profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
	staged := t.TempDir()
	err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSources{}, staged)
	return filepath.Dir(filepath.Join(staged, profile.Kind.StagedUserPath(core.DshSdkPatchFile))), err
}

func TestDshProfileStagesInstalledPluginDependencies(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte(`- insert:
    - id: mine
      name: "@mine/plugin/lib/start"
    - id: missing
      name: not-installed
`))
	modules := filepath.Join(home, "profiles/sdk/node_modules")
	selected := map[string]string{
		"@mine/plugin/package.json":                  `{"dependencies":{"lib":"2"},"peerDependencies":{"peer":"*"},"optionalDependencies":{"optional":"*","absent":"*"}}`,
		"@mine/plugin/lib/start.js":                  "export default 42",
		"@mine/plugin/node_modules/lib/package.json": `{"version":"2","dependencies":{"peer":"*"}}`,
		"peer/package.json":                          `{"dependencies":{"lib":"1","@mine/plugin":"*"}}`,
		"lib/package.json":                           `{"version":"1"}`,
		"optional/package.json":                      "{}",
	}
	for path, content := range selected {
		writeFixture(t, filepath.Join(modules, path), []byte(content))
	}
	omitted := []string{"@mine/other/package.json", "@mine/plugin/node_modules/other/package.json", "@mine/plugin/.npmrc", "unrelated/package.json"}
	for _, path := range omitted {
		writeFixture(t, filepath.Join(modules, path), []byte("{}"))
	}
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range selected {
		if got := readFixture(t, filepath.Join(sdk, "node_modules", path)); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	for _, path := range omitted {
		if _, err := os.Stat(filepath.Join(sdk, "node_modules", path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s absent, stat error %v", path, err)
		}
	}
}

func TestDshProfileStagesBundleWithoutPatch(t *testing.T) {
	home := t.TempDir()
	empty, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(empty); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged an empty SDK directory: %v", err)
	}
	files := map[string]string{
		"package.json":                     `{"dsh":{"profile":{"bundles":["bundle"]}},"dependencies":{"bundle":"*","unused":"*"}}`,
		"node_modules/bundle/package.json": `{"dsh":{"bundle":{"patch":"layer.yml"}}}`,
		"node_modules/bundle/layer.yml":    "[]",
	}
	for path, content := range files {
		writeFixture(t, filepath.Join(home, "profiles/sdk", path), []byte(content))
	}
	writeFixture(t, filepath.Join(home, "profiles/sdk/node_modules/unused/package.json"), []byte("{}"))
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range files {
		if got := readFixture(t, filepath.Join(sdk, path)); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(sdk, "node_modules/unused")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected unused module absent, stat error %v", err)
	}
}

func TestDshProfileRejectsUnsafeInstalledPackage(t *testing.T) {
	for _, kind := range []string{"traversal", "link"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, "profiles/sdk/package.json"), []byte(`{"dsh":{"profile":{"bundles":["bundle"]}}}`))
			pkg := filepath.Join(home, "profiles/sdk/node_modules/bundle")
			if kind == "traversal" {
				writeFixture(t, filepath.Join(pkg, "package.json"), []byte(`{"dependencies":{"@bad/..":"*"}}`))
			} else {
				writeFixture(t, filepath.Join(pkg, "package.json"), []byte("{}"))
				if err := core.InstallDirectoryLink(t.TempDir(), filepath.Join(pkg, "external")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stageDshPackageFixture(t, home); err == nil {
				t.Fatalf("accepted unsafe package %s", kind)
			}
		})
	}
}

func TestDshStagesCompatibilityGrantsWithoutAManifest(t *testing.T) {
	home := t.TempDir()
	const grants = `{"mine@1.0.0":["0.2.2-rc.5"]}`
	writeFixture(t, filepath.Join(home, core.DshSdkDirectory, "compatibility.json"), []byte(grants))
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, filepath.Join(sdk, "compatibility.json")); got != grants {
		t.Fatalf("staged grants = %q", got)
	}
}

func TestDshProfileTakesPackagesFromTheSelectedLegacySDK(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte("[]"))
	legacy := filepath.Join(home, core.DshHomeDirectory, core.DshSdkDirectory)
	writeFixture(t, filepath.Join(legacy, core.DshHomePatchFile), []byte("- insert: [{name: mine}]"))
	writeFixture(t, filepath.Join(home, core.DshSdkDirectory, "compatibility.json"), []byte(`{"mine@2.0.0":["0.2.2-rc.5"]}`))
	writeFixture(t, filepath.Join(legacy, "compatibility.json"), []byte(`{"mine@1.0.0":["0.2.2-rc.5"]}`))
	writeFixture(t, filepath.Join(legacy, "package.json"), []byte(`{"dependencies":{"mine":"*"}}`))
	writeFixture(t, filepath.Join(legacy, "node_modules/mine/package.json"), []byte(`{"name":"mine"}`))
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"package.json", "compatibility.json", "node_modules/mine/package.json"} {
		if readFixture(t, filepath.Join(sdk, path)) != readFixture(t, filepath.Join(legacy, path)) {
			t.Errorf("legacy SDK lost %s", path)
		}
	}
}

func TestDshHomeInsertPrefersSDKPackage(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte("- insert: [{name: personal}]"))
	const pkg = "node_modules/personal/package.json"
	const selected = `{"version":"2"}`
	writeFixture(t, filepath.Join(home, pkg), []byte(`{"version":"1"}`))
	writeFixture(t, filepath.Join(home, core.DshSdkDirectory, pkg), []byte(selected))
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, filepath.Join(sdk, pkg)); got != selected {
		t.Errorf("SDK package = %q", got)
	}
	if _, err := os.Stat(filepath.Join(sdk, "../..", pkg)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected shadowed package absent, stat error %v", err)
	}
}

func TestDshProfilePreservesPackageResolutionHierarchy(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte("- insert: [{name: personal}]"))
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte("- insert: [{name: shared}, {name: middle}]"))
	files := map[string]string{
		"profiles/sdk/package.json":                                  `{"dsh":{"profile":{"bundles":["bundle"]}}}`,
		"profiles/sdk/node_modules/shared/package.json":              `{"dependencies":{"lib":"2"}}`,
		"profiles/sdk/node_modules/lib/package.json":                 `{"version":"2"}`,
		"profiles/node_modules/middle/package.json":                  `{"dependencies":{"lib":"3"}}`,
		"profiles/node_modules/middle/node_modules/lib/package.json": `{"version":"3"}`,
		"node_modules/personal/package.json":                         `{"dependencies":{"lib":"1"}}`,
		"node_modules/lib/package.json":                              `{"version":"1"}`,
		"node_modules/bundle/package.json":                           `{"dsh":{"bundle":{"patch":"layer.yml"}}}`,
		"node_modules/bundle/layer.yml":                              "[]",
	}
	for path, content := range files {
		writeFixture(t, filepath.Join(home, path), []byte(content))
	}
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range files {
		if got := readFixture(t, filepath.Join(sdk, "../..", path)); got != want {
			t.Errorf("staged %s = %q, want %q", path, got, want)
		}
	}
}

func TestDshLegacySDKResolvesOuterPackage(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshHomeDirectory, core.DshSdkPatchFile), []byte("- insert: [{name: outer}]"))
	const pkg = "node_modules/outer/package.json"
	const manifest = `{"name":"outer"}`
	writeFixture(t, filepath.Join(home, pkg), []byte(manifest))
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, filepath.Join(sdk, "../../..", pkg)); got != manifest {
		t.Errorf("outer package = %q", got)
	}
}

func TestDshProfileValidatesSelectedBundlePatches(t *testing.T) {
	for _, tc := range []struct{ name, bundles, patch, want string }{
		{"single", `"bundle"`, `"reserved.yml"`, "subagent"},
		{"plugin subpath", `"bundle/plugin"`, `"layers/mine.yml"`, "bundle/plugin"},
		{"already copied", `"first","bundle"`, `["./layers/mine.yml","reserved.yml"]`, "subagent"},
		{"ordinary dependency", `"first"`, `"reserved.yml"`, ""},
		{"allowed", `"bundle"`, `"./layers/mine.yml"`, ""},
		{"escape", `"first","bundle"`, ` "../first/outside.yml"`, "outside.yml"},
		{"pinned base", `"@deepseek-ai/dsh-base"`, `"reserved.yml"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			for path, content := range map[string]string{
				"package.json":                                    `{"dsh":{"profile":{"bundles":[` + tc.bundles + `]}}}`,
				"node_modules/first/outside.yml":                  "[]",
				"node_modules/first/package.json":                 `{"dependencies":{"bundle":"*"}}`,
				"node_modules/bundle/package.json":                `{"dsh":{"bundle":{"patch":` + tc.patch + `}}}`,
				"node_modules/bundle/layers/mine.yml":             "- insert: [{id: mine, name: plugin}]",
				"node_modules/bundle/reserved.yml":                "- insert: [{id: subagent, name: plugin}]",
				"node_modules/@deepseek-ai/dsh-base/package.json": `{"dsh":{"bundle":{"patch":"reserved.yml"}}}`,
				"node_modules/@deepseek-ai/dsh-base/reserved.yml": "- insert: [{id: agent-instructions, name: plugin}]",
			} {
				writeFixture(t, filepath.Join(home, core.DshSdkDirectory, path), []byte(content))
			}
			_, err := stageDshPackageFixture(t, home)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDshProfileSkipsIgnoredTopLevelInserts(t *testing.T) {
	home := t.TempDir()
	const patch = `- insert: [{id: plain, name: plain}]
- id: absent
  insert: [{name: ./missing.mjs}, {name: ./ignored.mjs}, {name: ignored}]
- id: plain
  insert: [{name: ./missing.mjs}, {name: ./ignored.mjs}, {name: ignored}]
`
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(patch))
	writeFixture(t, filepath.Join(home, "ignored.mjs"), []byte("ignored"))
	writeFixture(t, filepath.Join(home, core.DshSdkDirectory, "node_modules/ignored/package.json"), []byte("{}"))
	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, filepath.Join(sdk, core.DshHomePatchFile)); got != patch {
		t.Fatalf("ignored inserts rewrote patch:\n%s", got)
	}
	for _, path := range []string{"mj-plugins/ignored.mjs", "node_modules/ignored/package.json"} {
		if _, err := os.Stat(filepath.Join(sdk, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ignored insert staged %s (stat error %v)", path, err)
		}
	}

	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(`- insert: [{id: active, group: true}]
- id: active
  insert: [{name: ./missing.mjs}]`))
	if _, err := stageDshPackageFixture(t, home); err == nil || !strings.Contains(err.Error(), "missing.mjs") {
		t.Fatalf("missing active script error = %v", err)
	}
}

func TestDshProfileIndexesNestedAndOptionalGroupsInOrder(t *testing.T) {
	home := t.TempDir()
	sdk := filepath.Join(home, core.DshSdkDirectory)
	writeFixture(t, filepath.Join(sdk, "package.json"), []byte(`{"dsh":{"profile":{"bundles":["bundle",
	"@deepseek-ai/dsh-experimental-session-search","@deepseek-ai/dsh-experimental-ralph-bundle",
	"@deepseek-ai/dsh-experimental-terminal-bundle"]}}}`))
	bundle := filepath.Join(sdk, "node_modules/bundle")
	writeFixture(t, filepath.Join(bundle, "package.json"), []byte(`{"dsh":{"bundle":{"patch":"layer.yml"}}}`))
	writeFixture(t, filepath.Join(bundle, "layer.yml"), []byte(`- insert: [{id: outer, group: true, config: [{id: nested, group: true}]}]`))
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte(`- id: nested
  insert: [{id: child, group: true}]
- insert: [{id: duplicate, name: first}, {id: duplicate, name: second}]
`))
	patch := "- {id: duplicate, name: second, group: true}\n"
	groups := []string{"child", "optional-session-search", "optional-ralph", "optional-persistent-terminals", "duplicate"}
	for _, id := range groups {
		patch += "- id: " + id + "\n  insert: [{name: ./" + id + ".mjs}]\n"
		writeFixture(t, filepath.Join(home, id+".mjs"), []byte(id))
	}
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(patch))
	staged, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range groups {
		if got := readFixture(t, filepath.Join(staged, "mj-plugins", id+".mjs")); got != id {
			t.Errorf("script for %s = %q", id, got)
		}
	}
}
