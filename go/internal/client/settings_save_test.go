// Port of the tests in mj-client/src/settings/save.rs.

package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestCapabilityAwareSaveRefusesOrphansButAllowsSelectionRemovalOrAnotherProvider(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	before := core.DefaultConfig()
	before.Profiles = map[string]core.HarnessProfile{
		"grok1": core.NewHarnessProfile(core.HarnessKindGrok, filepath.Join(directory, "grok1")),
	}
	before.Subagents.Straightforward = []core.SubagentChoice{{Model: "grok-4.7"}}
	entry := core.ProfileCapabilities{
		Choices: core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStateReady, Value: core.ProfileConfig{
			Models:  []core.SessionConfigChoice{{Value: "grok-4.7", Name: "Grok"}},
			Efforts: []core.SessionConfigChoice{},
		}},
	}
	capabilities := core.ProfileCapabilitiesSnapshot{Profiles: map[string]core.ProfileCapabilities{
		testProfileKey("grok1", before.Profiles["grok1"]): entry,
	}}
	if err := before.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	encode := func(config core.Config) string {
		t.Helper()
		encoded, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	original := encode(before)
	disable := func(config core.Config) core.Config {
		after := core.DeepClone(config)
		profile := after.Profiles["grok1"]
		profile.Enabled = false
		after.Profiles["grok1"] = profile
		return after
	}
	after := disable(before)
	save := func(before string, after core.Config) error {
		_, err := SaveAtWithCapabilities(path, before, encode(after), &core.StateState{}, &capabilities)
		return err
	}
	err := save(original, after)
	if err == nil || !strings.Contains(err.Error(), "Cannot disable profile \"grok1\"") {
		t.Fatalf("%v", err)
	}
	loaded, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Profiles["grok1"].Enabled {
		t.Fatal("a refused save leaves the profile enabled")
	}
	after.Subagents.Straightforward = nil
	if err := save(original, after); err != nil {
		t.Fatal(err)
	}
	other := core.NewHarnessProfile(core.HarnessKindGrok, filepath.Join(directory, "other"))
	capabilities.Profiles[testProfileKey("other", other)] = entry
	before.Profiles["other"] = other
	if err := before.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	after = disable(before)
	if err := save(encode(before), after); err != nil {
		t.Fatal(err)
	}
}

// A bundle's default container size is both-or-neither: saving with them
// unset writes neither field, a half-set pair is refused by validation,
// and a set pair round-trips through the file.
func TestSaveBundleDefaultSizeWritesBothFieldsOrNeither(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	before := core.DefaultConfig()
	github := "BrokkAi/hel"
	before.Bundles = map[string]core.ProjectBundle{"hel": {
		PrimaryRepo:  "hel",
		Repositories: []core.ProjectRepository{{ID: "hel", Github: &github, Destination: "hel"}},
	}}
	if err := before.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	encode := func(config core.Config) string {
		t.Helper()
		encoded, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	original := encode(before)
	withSize := func(cpus, memory *string) core.Config {
		after := core.DeepClone(before)
		bundle := after.Bundles["hel"]
		bundle.CPUs = cpus
		bundle.Memory = memory
		after.Bundles["hel"] = bundle
		return after
	}
	loadBundle := func() core.ProjectBundle {
		t.Helper()
		loaded, err := core.ConfigLoadFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		return loaded.Bundles["hel"]
	}

	// Unset stays unset, and nothing is written for them.
	if _, err := SaveAt(path, original, encode(withSize(nil, nil)), &core.StateState{}); err != nil {
		t.Fatal(err)
	}
	if bundle := loadBundle(); bundle.CPUs != nil || bundle.Memory != nil {
		t.Fatalf("unset bundle size saved as %v/%v", bundle.CPUs, bundle.Memory)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(written), "cpus") || strings.Contains(string(written), "memory") {
		t.Fatalf("unset bundle size wrote a size field:\n%s", written)
	}

	// Half-set is refused and leaves the file alone.
	eight := "8"
	half := withSize(&eight, nil)
	if _, err := SaveAt(path, original, encode(half), &core.StateState{}); err == nil || !strings.Contains(err.Error(), "set both `cpus` and `memory`") {
		t.Fatalf("%v, want the both-or-neither refusal", err)
	}
	if bundle := loadBundle(); bundle.CPUs != nil || bundle.Memory != nil {
		t.Fatal("a refused save wrote a bundle size")
	}

	// Both set round-trips.
	sixteen := "16g"
	both := withSize(&eight, &sixteen)
	if _, err := SaveAt(path, original, encode(both), &core.StateState{}); err != nil {
		t.Fatal(err)
	}
	if bundle := loadBundle(); bundle.CPUs == nil || *bundle.CPUs != "8" || bundle.Memory == nil || *bundle.Memory != "16g" {
		t.Fatalf("saved bundle size %v/%v, want 8/16g", bundle.CPUs, bundle.Memory)
	}
}

// A workspace_prefix the edit changes is held to the rule that creates
// sessions (#2303), judged on the configuration the save would write: here the
// draft alone is fine, but another client has made the machine a Windows one.
// `mj ui settings` refuses the same prefix before it reaches a draft.
func TestSettingsRefuseAWorkspacePrefixNoSessionCanUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	withMachine := func(os core.SshHostOs, prefix string) core.Config {
		config := core.DefaultConfig()
		machine := core.MachineSsh{SSH: core.SshConnection{Host: "box.test", Os: os}, WorkspacePrefix: prefix}
		config.Machines = map[core.MachineID]core.Machine{"box": machine}
		config.Targets = map[string]core.TargetTemplate{"box": core.TargetTemplateSshBare{
			SSH: machine.SSH, Permissions: core.PermissionModeGuardian, WorkspacePrefix: prefix,
		}}
		return config
	}
	encode := func(config core.Config) string {
		t.Helper()
		encoded, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	read := func() string {
		t.Helper()
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	original := withMachine(core.SshHostOsPosix, "~/work")
	for _, tc := range []struct {
		name     string
		inFile   core.Config
		draft    core.Config
		examples string
	}{
		{"changed in this draft", original, withMachine(core.SshHostOsPosix, "./"), "/srv/workspaces"},
		{"wrong for what another client saved", withMachine(core.SshHostOsWindows, "~/work"), withMachine(core.SshHostOsPosix, "/srv/work"), `C:\workspaces`},
	} {
		if err := tc.inFile.SaveTo(path); err != nil {
			t.Fatal(err)
		}
		before := read()
		_, err := SaveAt(path, encode(original), encode(tc.draft), &core.StateState{})
		if _, refused := err.(core.Refusal); !refused || !strings.Contains(err.Error(), tc.examples) {
			t.Fatalf("%s: %#v, want a refusal naming %s", tc.name, err, tc.examples)
		}
		if read() != before {
			t.Fatalf("%s: a refused save wrote the file", tc.name)
		}
	}

	_, draft := DraftOpen(&original)
	opened := settingsClone(draft)
	stage := func(prefix string) error {
		value, err := json.Marshal(prefix)
		if err != nil {
			t.Fatal(err)
		}
		_, err = StageAll(&draft, []wiretypes.SettingEdit{{Path: []string{"machines", "box", "workspace_prefix"}, Value: value}})
		return err
	}
	if err := stage("./"); err == nil || !strings.Contains(err.Error(), "/srv/workspaces") {
		t.Fatalf("staged: %v", err)
	}
	if !wiretypes.SettingsEqual(draft, opened) {
		t.Fatal("a refused edit changed the draft")
	}
	if err := stage("/srv/work"); err != nil {
		t.Fatal(err)
	}
}

// Only Windows ignores the case of a variable's name, and no target is chosen
// while Settings is open, so a profile is saved when some runtime being saved
// could start a session with it (#2532).
func TestSettingsSaveAProfileThatSomeRuntimeCanUse(t *testing.T) {
	const windows, posix = "winbox", "podman"
	t.Setenv("MINIMAX_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	literal := func(value string) core.EnvironmentValue { return core.EnvironmentValueLiteral{Value: value} }
	type entries = map[string]core.EnvironmentValue
	onlyWindows := entries{"MiniMax_Api_Key": literal("key")}
	// Windows reads the spelling that sorts last, which holds no key.
	onlyPosix := entries{"MINIMAX_API_KEY": literal("key"), "minimax_api_key": literal(" ")}
	for _, tc := range []struct {
		name        string
		kind        core.HarnessKind
		environment entries
		// off is the runtimes that are off in the draft, and offNow those that
		// are off in the file by the time it is saved.
		off, offNow []string
		// unready gives the POSIX runtime a reference that does not resolve.
		unready bool
		saved   bool
	}{
		{name: "only Windows reads the key", kind: core.HarnessKindMcode, environment: onlyWindows, saved: true},
		{name: "the Windows runtime is off", kind: core.HarnessKindMcode, environment: onlyWindows, off: []string{windows}, offNow: []string{windows}},
		{name: "only POSIX reads the key", kind: core.HarnessKindMcode, environment: onlyPosix, saved: true},
		{name: "the POSIX runtime is off", kind: core.HarnessKindMcode, environment: onlyPosix, off: []string{posix}, offNow: []string{posix}},
		{name: "another client switched the Windows runtime off", kind: core.HarnessKindMcode, environment: onlyWindows, offNow: []string{windows}},
		{name: "another client switched the Windows runtime on", kind: core.HarnessKindMcode, environment: onlyWindows, off: []string{windows}, saved: true},
		{name: "the harness cannot launch on Windows", kind: core.HarnessKindDsh, environment: entries{"DeepSeek_Api_Key": literal("key")}},
		{name: "the POSIX runtime is not ready", kind: core.HarnessKindMcode, environment: onlyPosix, unready: true},
		{name: "no runtime is ready", kind: core.HarnessKindMcode, environment: entries{"MINIMAX_API_KEY": literal("key")}, unready: true, off: []string{windows}, offNow: []string{windows}, saved: true},
		{name: "the key is a secret beside the configuration", kind: core.HarnessKindMcode, environment: entries{"MINIMAX_API_KEY": core.EnvironmentValueFromSecret{Value: "TEAM_KEY"}}, saved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "config.toml")
			if err := os.WriteFile(core.SecretsPathBeside(path), []byte("TEAM_KEY = \"key\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			container := core.ContainerTemplate{Image: core.DefaultSessionImage, PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}
			if tc.unready {
				container.Environment = core.EnvironmentFromSources(entries{"TOKEN": core.EnvironmentValueFromSecret{Value: "ABSENT"}})
			}
			// The other local runtimes are off, so the test does not depend on
			// the system it runs on.
			config := func(off []string) core.Config {
				config := core.DefaultConfig()
				config.Targets = map[string]core.TargetTemplate{
					posix:   core.TargetTemplateLocalPodman{ContainerTemplate: container},
					windows: core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `C:\work`},
				}
				config = config.WithLocalTargets()
				config.DisabledTargets = map[string]struct{}{}
				for id := range config.Targets {
					if (id != posix && id != windows) || slices.Contains(off, id) {
						config.DisabledTargets[id] = struct{}{}
					}
				}
				return config
			}
			encode := func(config core.Config) string {
				encoded, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				return string(encoded)
			}
			before, after := config(tc.off), config(tc.off)
			profile := core.NewHarnessProfile(tc.kind, filepath.Join(directory, "home"))
			profile.Environment = core.EnvironmentFromSources(tc.environment)
			after.Profiles = map[string]core.HarnessProfile{"edited": profile}
			if err := config(tc.offNow).SaveTo(path); err != nil {
				t.Fatal(err)
			}
			saved, err := SaveAt(path, encode(before), encode(after), &core.StateState{})
			if tc.saved {
				if err != nil {
					t.Fatalf("the profile was refused: %v", err)
				}
				if _, kept := saved.Profiles["edited"]; !kept {
					t.Fatal("the profile was not saved")
				}
			} else if err == nil || !strings.Contains(err.Error(), "_API_KEY") {
				t.Fatalf("a profile no runtime can use was not refused for its key: %v", err)
			}
		})
	}
}
