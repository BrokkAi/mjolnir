package workerstaging

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #2328: the home patch never reached the staged profile.
func TestDshProfileHomePatchKeepsEndpointWhenContainerRootsAreOmitted(t *testing.T) {
	const endpoint = "https://deepseek.example.invalid"
	const hostRoot = "/host/profile/data"
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(
		"- id: llm-deepseek\n  config: {baseURL: '"+endpoint+"'}\n"+
			"- id: sandbox-policy\n  config: {additionalWritableRoots: ["+hostRoot+", ./out]}\n",
	))

	profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
	ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix})
	for _, backend := range []core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalBare},
		{Kind: core.TargetsTargetLocatorLocalPodman},
		{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh},
		{Kind: core.TargetsTargetLocatorSshPodman, SSH: &ssh},
	} {
		staged := t.TempDir()
		files, err := StageProfileWithCatalog("dsh", &profile, core.SkillSources{}, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := files.OmitProfilePathGrants(&backend); err != nil {
			t.Fatal(err)
		}
		patch := readFixture(t, filepath.Join(staged, profile.Kind.StagedUserPath(core.DshSdkPatchFile)))
		if !strings.Contains(patch, endpoint) || strings.Contains(patch, hostRoot) != (backend.Kind == core.TargetsTargetLocatorLocalBare) {
			t.Errorf("%s got the wrong endpoint or writable roots: %s", backend.Kind, patch)
		}
	}
}

// Hard-won: #2329: a relative insert lost the module beside its patch.
func TestDshProfileStagesReferencedPatchFileOnly(t *testing.T) {
	const script = "export default 'profile-owned script';\n"
	const unrelated = "not referenced by the patch\n"
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte(
		"- insert:\n"+
			"    - id: mine\n"+
			"      name: ./mine.MjS\n",
	))
	writeFixture(t, filepath.Join(home, "profiles", "sdk", "mine.MjS"), []byte(script))
	writeFixture(t, filepath.Join(home, "profiles", "sdk", "unrelated.mjs"), []byte(unrelated))

	sdk, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	for _, file := range filesUnder(t, sdk) {
		content += readFixture(t, filepath.Join(sdk, file))
	}
	if !strings.Contains(content, script) || strings.Contains(content, unrelated) {
		t.Fatalf("wrong plugin selection in staged profile: %s", content)
	}
}

func TestDshProfileStagesAbsoluteInsertFromSymlinkedHome(t *testing.T) {
	for _, rootName := range []string{"configured link", "resolved root"} {
		t.Run(rootName, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "profile")
			link := filepath.Join(root, "configured-home")
			if err := os.MkdirAll(home, 0o777); err != nil {
				t.Fatal(err)
			}
			if err := core.InstallDirectoryLink(home, link); err != nil {
				t.Fatal(err)
			}
			resolvedHome, err := filepath.EvalSymlinks(home)
			if err != nil {
				t.Fatal(err)
			}
			const script = "export default 'absolute profile script';\n"
			writeFixture(t, filepath.Join(home, "mine.mjs"), []byte(script))
			insertRoot := link
			if rootName == "resolved root" {
				insertRoot = resolvedHome
			}
			writeFixture(t, filepath.Join(link, core.DshHomePatchFile), []byte(
				"- insert: [{id: mine, name: "+strconv.Quote(filepath.Join(insertRoot, "mine.mjs"))+"}]\n",
			))

			sdk, err := stageDshPackageFixture(t, link)
			if err != nil {
				t.Fatal(err)
			}
			patch := readFixture(t, filepath.Join(sdk, core.DshHomePatchFile))
			if !strings.Contains(patch, "./mj-plugins/mine.mjs") || readFixture(t, filepath.Join(sdk, "mj-plugins", "mine.mjs")) != script {
				t.Fatalf("absolute insert was not staged from the %s: %s", rootName, patch)
			}
		})
	}
}

func TestDshProfileStagesNestedGroupInsertAndOmitsRemoteWritableRoots(t *testing.T) {
	const script = "export default 'nested profile script';\n"
	const hostRoot = "/host/profile/data"
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(
		"- insert:\n"+
			"    - group: true\n"+
			"      config:\n"+
			"        - insert:\n"+
			"            - id: sandbox-policy\n"+
			"              config: {additionalWritableRoots: ["+hostRoot+", ./out]}\n"+
			"            - name: ./ignored.mjs\n"+
			"        - id: mine\n"+
			"          name: ./mine.mjs\n",
	))
	writeFixture(t, filepath.Join(home, "mine.mjs"), []byte(script))
	ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix})
	for _, backend := range []core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalPodman},
		{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh},
	} {
		staged := t.TempDir()
		profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
		files, err := StageProfileWithCatalog("dsh", &profile, core.SkillSources{}, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := files.OmitProfilePathGrants(&backend); err != nil {
			t.Fatal(err)
		}
		patch := readFixture(t, filepath.Join(staged, profile.Kind.StagedUserPath(core.DshSdkPatchFile)))
		if strings.Contains(patch, hostRoot) || !strings.Contains(patch, "./out") {
			t.Errorf("%s retained incorrect writable roots: %s", backend.Kind, patch)
		}
		sdk := filepath.Dir(filepath.Join(staged, profile.Kind.StagedUserPath(core.DshSdkPatchFile)))
		if got := readFixture(t, filepath.Join(sdk, "mj-plugins", "mine.mjs")); got != script {
			t.Errorf("%s nested plugin = %q, want %q", backend.Kind, got, script)
		}
	}
}

// DSH resolves insert names beside their own patch and replaces a row's
// whole config on each matching patch. Exercise both after relocation.
func TestDshProfileKeepsLayerOrderAndPluginOriginsAfterTransfer(t *testing.T) {
	home := t.TempDir()
	sdk := filepath.Join(home, core.DshSdkDirectory)
	writeFixture(t, filepath.Join(sdk, "mine.mjs"), []byte("sdk"))
	writeFixture(t, filepath.Join(home, "mine.mjs"), []byte("home"))
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte(`- id: agent-instructions
  config: {projectRootMarkers: [.sdk]}
- insert: [{id: sdk, name: ./mine.mjs}]
`))
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(`- id: agent-instructions
  config: {projectRootMarkers: [.home], maxBytes: 1}
- insert:
    - group: true
      config:
        - id: home
          name: `+strconv.Quote(filepath.Join(home, "mine.mjs"))+`
- id: assertion
  name: ./not-a-file.mjs
  config: {name: ./not-a-file.mjs}
`))
	staged, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(t.TempDir(), "other machine")
	if err := CopyProfileEntry(staged, moved); err != nil {
		t.Fatal(err)
	}
	patch := readFixture(t, filepath.Join(moved, core.DshHomePatchFile))
	policy, err := core.DshSessionHomePatch([]byte(patch), true)
	if err != nil || !strings.Contains(policy, ".home") || strings.Contains(policy, ".sdk") || !strings.Contains(policy, core.DshNativeSubagentsPatch()) {
		t.Fatalf("worker policy %s, %v", policy, err)
	}
	type plugin struct {
		Name   string
		Config []struct{ Name string }
	}
	var rows []struct {
		Insert []plugin
		Name   string
	}
	if err := yaml.Unmarshal([]byte(patch), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 || rows[4].Name != "./not-a-file.mjs" || len(rows[1].Insert) != 1 || len(rows[3].Insert) != 1 || len(rows[3].Insert[0].Config) != 1 {
		t.Fatal(patch)
	}
	for origin, name := range map[string]string{"sdk": rows[1].Insert[0].Name, "home": rows[3].Insert[0].Config[0].Name} {
		if !strings.HasPrefix(name, "./") || !filepath.IsLocal(name) || readFixture(t, filepath.Join(moved, name)) != origin {
			t.Errorf("insert %s lost its %s module", name, origin)
		}
	}
}

func TestDshProfileRejectsUnsafePluginFiles(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	writeFixture(t, filepath.Join(root, "other.mjs"), []byte("outside"))
	writeFixture(t, filepath.Join(home, ".credentials.yaml"), []byte("secret"))
	for _, name := range []string{"../other.mjs", filepath.Join(root, "other.mjs"), "./.credentials.yaml", "./missing.mjs"} {
		writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte("- insert: [{name: "+strconv.Quote(name)+"}]"))
		if _, err := stageDshPackageFixture(t, home); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if err := core.InstallDirectoryLink(root, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte("- insert: [{name: ./link/other.mjs}]"))
	if _, err := stageDshPackageFixture(t, home); err == nil {
		t.Error("followed a symlink outside the profile")
	}
}

func TestDshProfileRefusesInsertsShadowingLaunchPolicy(t *testing.T) {
	home := t.TempDir()
	for _, id := range []string{"agent-instructions", "subagent"} {
		writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte("- insert: [{group: true, config: [{id: "+id+", name: mine}]}]"))
		if _, err := stageDshPackageFixture(t, home); err == nil || !strings.Contains(err.Error(), id) {
			t.Errorf("inserting another %s gave %v", id, err)
		}
	}
}

// DSH anchors inserts beside the patch, then compares names literally.
// The worker's absolute SDK directory is unknown until after transfer.
func TestDshProfileKeepsOnlyUnmatchedNameAssertionsAfterTransfer(t *testing.T) {
	home := t.TempDir()
	sdk := filepath.Join(home, core.DshSdkDirectory)
	writeFixture(t, filepath.Join(sdk, "a #~.mjs"), []byte("export default 1"))
	path := filepath.ToSlash(sdk)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	url := "file://" + strings.NewReplacer(" ", "%20", "~", "%7E").Replace(path) + "/a%20%23%7E.mjs"
	writeFixture(t, filepath.Join(home, core.DshSdkPatchFile), []byte(`- insert:
    - id: group
      group: true
      config:
        - {id: local, name: './a #~.mjs'}
- id: local
  name: '`+url+`'
  config: {value: sdk}
- id: group
  insert: [{id: explicit, name: '`+url+`'}]
`))
	writeFixture(t, filepath.Join(home, core.DshHomePatchFile), []byte(`- {id: local, name: '`+url+`', disabled: true}
- {id: explicit, name: '`+url+`', disabled: true}
- {id: local, name: '`+url+`?wrong', disabled: false}
- insert: [{id: local, name: different-package}]
- {id: local, name: '`+url+`', disabled: true}
- id: missing-group
  insert: [{id: local, name: '`+url+`'}]
- {id: local, name: '`+url+`', disabled: true}
`))
	staged, err := stageDshPackageFixture(t, home)
	if err != nil {
		t.Fatal(err)
	}
	patch := readFixture(t, filepath.Join(staged, core.DshHomePatchFile))
	var rows []struct {
		Name     string
		Disabled bool
		Config   struct{ Value string }
	}
	if err := yaml.Unmarshal([]byte(patch), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 || rows[1].Name != "" || rows[1].Config.Value != "sdk" ||
		rows[3].Name != "" || !rows[3].Disabled || rows[4].Name != "" || !rows[4].Disabled ||
		rows[5].Name != url+"?wrong" || rows[7].Name != url || rows[9].Name != url {
		t.Fatal(patch)
	}
}
