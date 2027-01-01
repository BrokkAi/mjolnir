package workerstaging

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A profile's file is the harness's own format, so what is left out has to
// match how each harness writes a path, and the rest has to survive: a
// denial, a command that mentions a path, a rule relative to the project, and
// comments and rule order where the harness reads them.
func TestProfilePathGrantsStayOnTheProfilesOwnMachine(t *testing.T) {
	for _, test := range []struct {
		name          string
		harness       core.HarnessKind
		file          string
		profile, want string
		omitted       []string
	}{
		{
			"Claude", core.HarnessKindClaude, "settings.json", `{
  "model": "opus",
  "permissions": {
    "allow": ["Read(//etc/**)", "Read(/src/**)", "Edit(~/notes/*.md)", "Bash(cat /home/me/x)", "Edit(docs/**)", "Read", "Read(//c/Users/me/**)"],
    "deny": ["Read(//etc/shadow)", "Read(~/.ssh/**)"],
    "ask": ["Edit(//srv/**)"],
    "additionalDirectories": ["/data", "../sibling", "C:\\work"]
  },
  "sandbox": {
    "filesystem": {
      "allowWrite": ["/var/cache", "./out"],
      "allowRead": ["~/.cache"],
      "allow": ["/opt/tool", {"path": ["/mixed", "./tmp"]}, {"path": ["/one", "/two"]}, {"path": "~/three"}],
      "denyWrite": ["/etc"]
    },
    "network": {"allowUnixSockets": ["/var/run/docker.sock"], "allowAllUnixSockets": false}
  }
}
`, `{
  "model": "opus",
  "permissions": {
    "allow": [ "Read(/src/**)", "Bash(cat /home/me/x)", "Edit(docs/**)", "Read"],
    "deny": ["Read(//etc/shadow)", "Read(~/.ssh/**)"],
    "ask": ["Edit(//srv/**)"],
    "additionalDirectories": [ "../sibling"]
  },
  "sandbox": {
    "filesystem": {
      "allowWrite": [ "./out"],
      "allowRead": [],
      "allow": [ {"path": [ "./tmp"]}],
      "denyWrite": ["/etc"]
    },
    "network": {"allowUnixSockets": [], "allowAllUnixSockets": false}
  }
}
`, []string{"//c/Users/me/**", "//etc/**", "/data", "/mixed", "/one, /two", "/opt/tool", "/var/cache", "/var/run/docker.sock", `C:\work`, "~/.cache", "~/notes/*.md", "~/three"},
		},
		{
			"OpenCode", core.HarnessKindOpenCode, "opencode.jsonc", `{
  // The last matching rule decides.
  "timeout": {env:TIMEOUT},
  "username": "90817263545000000",
  "permission": {
    "read": {"*": "ask", "/tmp/*": "allow", "src/*": "allow", "src/data:/notes/*": "allow", "~/.ssh/*": "deny"},
    "external_directory": {"$HOME/share/*": "allow", "local:C:/data/*": "allow", "{env:DATA_DIR}/*": "allow", "/maybe/*": "{env:ACCESS}"},
    "bash": {"cat /tmp/*": "allow"},
    "edit": "allow",
  },
  "permissions": [
    {"effect": "deny", "action": "read", "resource": "/secret/*"},
    {"effect": "allow", "action": "read", "resource": "*"}, // everything here
    {"effect": "allow", "action": "shell", "resource": "/usr/bin/make"},
    {"effect": "allow", "action": "external_directory", "resource": "/data/*"}
  ],
  "agent": {"build": {"permission": {"write": {"/out/*": "allow", "z/*": "allow", "a/*": "ask"}}}},
  "agents": {"plan": {"permissions": [{"effect": "allow", "action": "edit", "resource": "~/plans/*"}]}},
  "mode": {"plan": {"permission": {"patch": {"/patches/*": "allow"}}}}
}
`, `{
  // The last matching rule decides.
  "timeout": {env:TIMEOUT},
  "username": "90817263545000000",
  "permission": {
    "read": {"*": "ask", "src/*": "allow", "src/data:/notes/*": "allow", "~/.ssh/*": "deny"},
    "external_directory": { "/maybe/*": "{env:ACCESS}"},
    "bash": {"cat /tmp/*": "allow"},
    "edit": "allow",
  },
  "permissions": [
    {"effect": "deny", "action": "read", "resource": "/secret/*"},
    {"effect": "allow", "action": "read", "resource": "*"}, // everything here
    {"effect": "allow", "action": "shell", "resource": "/usr/bin/make"}
  ],
  "agent": {"build": {"permission": {"write": { "z/*": "allow", "a/*": "ask"}}}},
  "agents": {"plan": {"permissions": []}},
  "mode": {"plan": {"permission": {"patch": {}}}}
}
`, []string{"$HOME/share/*", "/data/*", "/out/*", "/patches/*", "/tmp/*", "local:C:/data/*", "{env:DATA_DIR}/*", "~/plans/*"},
		},
		{
			"Antigravity settings", core.HarnessKindAntigravity, "antigravity-cli/settings.json",
			`{"permissions":{"allow":["read_file(/data/)","write_file(*)","command(cat /data/x)"],"deny":["read_file(/etc/)"]}}`,
			`{"permissions":{"allow":["write_file(*)","command(cat /data/x)"],"deny":["read_file(/etc/)"]}}`,
			[]string{"/data/"},
		},
		{
			"Antigravity project", core.HarnessKindAntigravity, "config/projects/default-cli-project.json",
			`{"id":9007199254740993,"permissionGrants":{"permissionGrants":{"allow":["mcp(a/b)","write_file(/data/)"],"ask":["write_file(/srv/)"]}}}`,
			`{"id":9007199254740993,"permissionGrants":{"permissionGrants":{"allow":["mcp(a/b)"],"ask":["write_file(/srv/)"]}}}`,
			[]string{"/data/"},
		},
		{
			"Copilot", core.HarnessKindCopilot, "settings.json",
			`{"sandbox":{"userPolicy":{"filesystem":{"readwritePaths":["~/cache","./out"],"readonlyPaths":["/ro"],"deniedPaths":["/no"],"platforms":{"linux":{"enumeratePaths":["${XDG_CACHE_HOME}/x"],"deniedPaths":["/no"]}}}}}}`,
			`{"sandbox":{"userPolicy":{"filesystem":{"readwritePaths":["./out"],"readonlyPaths":["/ro"],"deniedPaths":["/no"],"platforms":{"linux":{"enumeratePaths":[],"deniedPaths":["/no"]}}}}}}`,
			[]string{"${XDG_CACHE_HOME}/x", "~/cache"},
		},
		{
			"Vibe", core.HarnessKindVibe, "config.toml", `
since = 2026-12-24
[tools.read_file]
allowlist = ["/tmp/*", "src/*", 'vibe-path-read:directory_recursive:C:\data']
denylist = ["/etc/*"]
[tools.edit]
allowlist_extra = ["~/notes.md"]
[tools.bash]
allowlist = ["vibe-path:exact:/data/x"]
allowlist_extra = ["cat /tmp/x", "/usr/bin/make", "vibe-path:other:/data"]
`, `
since = 2026-12-24
[tools.read_file]
allowlist = ["src/*"]
denylist = ["/etc/*"]
[tools.edit]
allowlist_extra = []
[tools.bash]
allowlist = []
allowlist_extra = ["cat /tmp/x", "/usr/bin/make", "vibe-path:other:/data"]
`, []string{"/data/x", "/tmp/*", `C:\data`, "~/notes.md"},
		},
		{
			"Kimi", core.HarnessKindKimi, "config.toml", `
[[permission.rules]]
decision = "allow"
pattern = "Read(/data/**)"
[[permission.rules]]
decision = "deny"
pattern = "Read(/etc/**)"
[[permission.rules]]
decision = "allow"
tool = "Write"
match = "~/out/**"
[[permission.rules]]
decision = "allow"
pattern = "Bash(cat /data/x)"
[permission.allow]
pattern = "Edit(/one/table)"
[[permission.ask]]
pattern = "Write(/srv/**)"
`, `
[[permission.rules]]
decision = "deny"
pattern = "Read(/etc/**)"
[[permission.rules]]
decision = "allow"
pattern = "Bash(cat /data/x)"
[[permission.ask]]
pattern = "Write(/srv/**)"
`, []string{"/data/**", "/one/table", "~/out/**"},
		},
		{
			"Grok", core.HarnessKindGrok, "config.toml", `
[permission]
allow = ["Read(/home/me/**)", "Grep(src/**)", "Bash(cat /home/me/x)", "Read"]
deny = ["Read(/etc/**)"]
[[permission.rules]]
action = "allow"
tool = "edit"
pattern = "/data/**"
[[permission.rules]]
action = "deny"
tool = "edit"
pattern = "/etc/**"
`, `
[permission]
allow = ["Grep(src/**)", "Bash(cat /home/me/x)", "Read"]
deny = ["Read(/etc/**)"]
[[permission.rules]]
action = "deny"
tool = "edit"
pattern = "/etc/**"
`, []string{"/data/**", "/home/me/**"},
		},
		{
			"DSH", core.HarnessKindDsh, core.HarnessKindDsh.StagedUserPath(core.DshSdkPatchFile), `# mine
- id: cache
  config: {root: &scratch /scratch, roots: &roots [/shared, ./out]}
- id: sandbox-policy
  config:
    additionalWritableRoots: [&data /data, !!js "process.env.CACHE", *scratch]
- insert:
    - id: sandbox-policy
      config: {additionalWritableRoots: *roots}
- id: other
  config:
    root: *data
    additionalWritableRoots: [/kept]
    example: {id: sandbox-policy, config: {additionalWritableRoots: [/kept]}}
- id: rows
  config: [{id: sandbox-policy, config: {additionalWritableRoots: [/kept]}}]
- id: tools
  group: True
  config:
    - id: sandbox-policy
      config: {additionalWritableRoots: [/group, ./out]}
`, `# mine
- id: cache
  config: {root: /scratch, roots: [/shared, ./out]}
- id: sandbox-policy
  config:
    additionalWritableRoots: [!!js "process.env.CACHE"]
- insert:
    - id: sandbox-policy
      config: {additionalWritableRoots: [./out]}
- id: other
  config:
    root: /data
    additionalWritableRoots: [/kept]
    example: {id: sandbox-policy, config: {additionalWritableRoots: [/kept]}}
- id: rows
  config: [{id: sandbox-policy, config: {additionalWritableRoots: [/kept]}}]
- id: tools
  group: True
  config:
    - id: sandbox-policy
      config: {additionalWritableRoots: [./out]}
`, []string{"/data", "/group", "/scratch", "/shared"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, filepath.FromSlash(test.file))
			writeFixture(t, path, []byte(test.profile))
			local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
			if omitted, err := OmitProfilePathGrants(test.harness, home, &local); err != nil || len(omitted) != 0 || readFixture(t, path) != test.profile {
				t.Fatalf("a session on the profile's own machine lost %q, %v", omitted, err)
			}
			for _, os := range []core.SshHostOs{core.SshHostOsPosix, core.SshHostOsWindows} {
				writeFixture(t, path, []byte(test.profile))
				target := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: os})
				backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &target}
				omitted, err := OmitProfilePathGrants(test.harness, home, &backend)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(omitted, test.omitted) {
					t.Errorf("omitted %q, want %q", omitted, test.omitted)
				}
				requireStagedProfileFile(t, path, test.want)
				staged := readFixture(t, path)
				if omitted, err := OmitProfilePathGrants(test.harness, home, &backend); err != nil || len(omitted) != 0 || readFixture(t, path) != staged {
					t.Errorf("a file with nothing to leave out changed: %q, %v", omitted, err)
				}
			}
		})
	}
}

// requireStagedProfileFile compares a staged file with the text it should
// have, or a TOML file, which is written anew, with the values.
func requireStagedProfileFile(t *testing.T, path, text string) {
	t.Helper()
	staged := readFixture(t, path)
	if !strings.HasSuffix(path, ".toml") {
		if staged != text {
			t.Errorf("staged:\n%s\nwant:\n%s", staged, text)
		}
		return
	}
	var got, want map[string]any
	if _, err := toml.Decode(staged, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := toml.Decode(text, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("staged %v\nwant %v", got, want)
	}
}

// Trust in a folder is given to a path on the profile's own machine. What
// surrounds it has to survive: a refusal to trust, and a project's other data.
func TestProfileFolderTrustStaysOnTheProfilesOwnMachine(t *testing.T) {
	muse := `{"schema_version":1,"projects":{"/home/me/app":{"decision":"trusted"},"/home/me/bad":{"decision":"untrusted"}}}`
	museWant := `{"schema_version":1,"projects":{"/home/me/bad":{"decision":"untrusted"}}}`
	for _, test := range []struct {
		name          string
		harness       core.HarnessKind
		file          string
		profile, want string
		omitted       int
	}{
		{
			"Codex", core.HarnessKindCodex, "config.toml", `
model = "m"
[projects."/home/me/app"]
trust_level = "trusted"
[projects."/home/me/bad"]
trust_level = "untrusted"
[projects.'C:\work']
trust_level = "trusted"
note = "kept"
[hooks.state."/home/me/app/.codex/hooks.json:stop:0:0"]
trusted_hash = "sha256:1"
`, `
model = "m"
[projects."/home/me/bad"]
trust_level = "untrusted"
[projects.'C:\work']
note = "kept"
[hooks.state."/home/me/app/.codex/hooks.json:stop:0:0"]
trusted_hash = "sha256:1"
`, 2,
		},
		{
			"Claude", core.HarnessKindClaude, ".claude.json", `{
  "numStartups": 9007199254740993,
  "projects": {
    "/home/me/app": {
      "allowedTools": [],
      "mcpServers": {"notes": {"command": "notes", "hasTrustDialogAccepted": true}},
      "hasTrustDialogAccepted": true,
      "hasClaudeMdExternalIncludesApproved": true
    },
    "C:/work": {"hasTrustDialogAccepted": true, "projectOnboardingSeenCount": 4},
    "/home/me/new": {"hasTrustDialogAccepted": false, "hasClaudeMdExternalIncludesApproved": false}
  },
  "hasTrustDialogAccepted": true
}
`, `{
  "numStartups": 9007199254740993,
  "projects": {
    "/home/me/app": {
      "allowedTools": [],
      "mcpServers": {"notes": {"command": "notes", "hasTrustDialogAccepted": true}}
    },
    "C:/work": { "projectOnboardingSeenCount": 4},
    "/home/me/new": {"hasTrustDialogAccepted": false, "hasClaudeMdExternalIncludesApproved": false}
  },
  "hasTrustDialogAccepted": true
}
`, 3,
		},
		{
			"Copilot", core.HarnessKindCopilot, "config.json",
			"// Managed by Copilot.\n// Do not edit.\n" + `{"trustedFolders":["/home/me/app","C:\\work"],"trusted_folders":["/home/me/old"],"firstLaunchAt":"2026-12-24"}`,
			"// Managed by Copilot.\n// Do not edit.\n" + `{"trustedFolders":[],"trusted_folders":[],"firstLaunchAt":"2026-12-24"}`, 3,
		},
		{"Muse", core.HarnessKindMuse, "trust.json", muse, museWant, 1},
		{"Muse, native ACP", core.HarnessKindMuseNative, "trust.json", muse, museWant, 1},
		{
			"Antigravity", core.HarnessKindAntigravity, "antigravity-cli/settings.json",
			`{"trustedWorkspaces":["/home/me/app"],"model":"m"}`, `{"trustedWorkspaces":[],"model":"m"}`, 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, filepath.FromSlash(test.file))
			ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test"})
			for _, backend := range []core.TargetsTargetLocator{
				{Kind: core.TargetsTargetLocatorLocalBare},
				{Kind: core.TargetsTargetLocatorLocalPodman},
				{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh},
			} {
				writeFixture(t, path, []byte(test.profile))
				want, count := test.want, test.omitted
				if backend.Kind == core.TargetsTargetLocatorLocalBare {
					want, count = test.profile, 0
				}
				if omitted, err := OmitProfileFolderTrust(test.harness, home, &backend); err != nil || omitted != count {
					t.Fatalf("%v: omitted %d, %v, want %d", backend.Kind, omitted, err, count)
				}
				requireStagedProfileFile(t, path, want)
				staged := readFixture(t, path)
				if omitted, err := OmitProfileFolderTrust(test.harness, home, &backend); err != nil || omitted != 0 || readFixture(t, path) != staged {
					t.Errorf("%v: a file with nothing to leave out changed: %d, %v", backend.Kind, omitted, err)
				}
			}
		})
	}
}

// Hard-won: #2269: a patch in DSH's own home, `~/.dsh`, never reached sessions,
// which read only a `dsh-home` directory inside the profile home. Both places
// give a session its patch, whole and never combined, and leave out the same
// grants. The empty list that DSH generates does not hide the other place.
func TestADshProfilePatchIsStagedFromEitherPlaceWithoutItsPathGrants(t *testing.T) {
	const native, earlier = "profiles/sdk/cordis.patch.yml", "dsh-home/profiles/sdk/cordis.patch.yml"
	const generated = "# Your patch layer for this dsh profile\n[]\n"
	patch := func(name, root string) string {
		return "- id: llm-deepseek\n  config: {baseURL: 'https://" + name + ".invalid'}\n" +
			"- id: sandbox-policy\n  config: {additionalWritableRoots: [" + root + "./out]}\n"
	}
	ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix})
	for _, profileCase := range []struct {
		files map[string]string
		used  string
	}{
		{map[string]string{native: patch("native", "/data, ")}, "native"},
		{map[string]string{earlier: patch("earlier", "/data, ")}, "earlier"},
		{map[string]string{native: patch("native", "/data, "), earlier: patch("earlier", "/data, ")}, "native"},
		{map[string]string{native: generated, earlier: patch("earlier", "/data, ")}, "earlier"},
	} {
		home := t.TempDir()
		for place, text := range profileCase.files {
			writeFixture(t, filepath.Join(home, place), []byte(text))
		}
		profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
		for _, test := range []struct {
			backend core.TargetsTargetLocator
			want    string
		}{
			{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, patch(profileCase.used, "/data, ")},
			{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman}, patch(profileCase.used, "")},
			{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}, patch(profileCase.used, "")},
		} {
			staged := t.TempDir()
			if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSources{}, staged); err != nil {
				t.Fatal(err)
			}
			if _, err := OmitProfilePathGrants(core.HarnessKindDsh, staged, &test.backend); err != nil {
				t.Fatal(err)
			}
			if got := filesUnder(t, staged); !slices.Equal(got, []string{earlier}) {
				t.Errorf("%q staged %q", profileCase.files, got)
			}
			if got := readFixture(t, filepath.Join(staged, earlier)); got != test.want {
				t.Errorf("%q on %v staged:\n%s\nwant:\n%s", profileCase.files, test.backend.Kind, got, test.want)
			}
		}
		for place, text := range profileCase.files {
			if got := readFixture(t, filepath.Join(home, place)); got != text {
				t.Errorf("the profile's own %s changed:\n%s", place, got)
			}
		}
	}
}

// The harness may read a file Mjolnir cannot, or start without it, so the
// session must start too: a directory, a syntax error, and TOML 1.1.
func TestAProfileFileMjolnirCannotReadDoesNotStopTheSession(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "opencode.jsonc"), 0o755); err != nil {
		t.Fatal(err)
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman}
	for _, test := range []struct {
		harness       core.HarnessKind
		file, profile string
	}{
		{core.HarnessKindOpenCode, "opencode.json", `{"timeout": , "permission": {"read": {"/data/*": "allow"}}}`},
		{core.HarnessKindGrok, "config.toml", "permission = {\n  allow = [\"Read(/data/**)\"],\n}\n"},
		{core.HarnessKindClaude, ".claude.json", `{"projects": {"/data": {"hasTrustDialogAccepted": true}`},
	} {
		path := filepath.Join(home, test.file)
		writeFixture(t, path, []byte(test.profile))
		if omitted, err := OmitProfilePathGrants(test.harness, home, &backend); err != nil || len(omitted) != 0 || readFixture(t, path) != test.profile {
			t.Errorf("%s: omitted %q, %v; the file is now %s", test.file, omitted, err, readFixture(t, path))
		}
		if omitted, err := OmitProfileFolderTrust(test.harness, home, &backend); err != nil || omitted != 0 || readFixture(t, path) != test.profile {
			t.Errorf("%s: omitted %d trusted folders, %v; the file is now %s", test.file, omitted, err, readFixture(t, path))
		}
	}
}

func OmitProfilePathGrants(harness core.HarnessKind, home string, backend *core.TargetsTargetLocator) ([]string, error) {
	return StagedProfile{harness: harness, home: home}.OmitProfilePathGrants(backend)
}

func TestDshOnlySelectedBundlePatchesLoseHostPathGrants(t *testing.T) {
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
	const first = "node_modules/bundle/first.yml"
	const second = "node_modules/bundle/layers/second.yml"
	const retained = "- id: sandbox-policy\n  config: {additionalWritableRoots: [./out, !!js \"process.env.CACHE\"]}\n"
	patch := func(roots string) string {
		return strings.Replace(retained, "./out", roots+", ./out", 1)
	}
	files := map[string]string{
		"profiles/sdk/package.json":        `{"dsh":{"profile":{"bundles":["bundle"]}}}`,
		"node_modules/bundle/package.json": `{"dependencies":{"other":"*"},"dsh":{"bundle":{"patch":["first.yml","layers/second.yml"]}}}`,
		first:                              patch("/shared"),
		second:                             patch("/shared, /data"),
		"node_modules/other/package.json":  `{"dsh":{"bundle":{"patch":"unused.yml"}}}`,
		"node_modules/other/unused.yml":    patch("/unused"),
	}
	for path, content := range files {
		writeFixture(t, filepath.Join(home, path), []byte(content))
	}
	ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix})
	for _, backend := range []core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalBare},
		{Kind: core.TargetsTargetLocatorLocalPodman},
		{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh},
	} {
		destination := t.TempDir()
		staged, err := StageProfileWithCatalog("dsh", &profile, core.SkillSources{}, destination, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if backend.Kind != core.TargetsTargetLocatorLocalBare {
			want = []string{"/data", "/shared"}
		}
		for pass := range 2 {
			got, err := staged.OmitProfilePathGrants(&backend)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("%v pass %d omitted %q, want %q, error %v", backend.Kind, pass, got, want, err)
			}
			want = nil
			for path, original := range files {
				expected := original
				if backend.Kind != core.TargetsTargetLocatorLocalBare && (path == first || path == second) {
					expected = retained
				}
				if got := readFixture(t, filepath.Join(destination, core.DshHomeDirectory, path)); got != expected {
					t.Errorf("%v staged %s = %q, want %q", backend.Kind, path, got, expected)
				}
				if got := readFixture(t, filepath.Join(home, path)); got != original {
					t.Errorf("original %s changed to %q", path, got)
				}
			}
		}
	}
}
