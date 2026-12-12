// Port of the tests in mj-client/src/settings/edit.rs.

package client

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// settingsJSON reads a test value the way serde_json's json! macro builds
// one.
func settingsJSON(t *testing.T, text string) any {
	t.Helper()
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return value
}

func testProfileKey(id string, profile core.HarnessProfile) string {
	config := core.Config{Profiles: map[string]core.HarnessProfile{id: profile}}
	return core.DaemonCapabilityKeys(&config)[id]
}

func TestProfileToggleNoticeIdentifiesSelectionsThatMustBeRemoved(t *testing.T) {
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindGrok, "/profiles/grok1")
	capabilities := core.ProfileCapabilitiesSnapshot{Profiles: map[string]core.ProfileCapabilities{
		testProfileKey("grok1", profile): {
			Choices: core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStateReady, Value: core.ProfileConfig{
				Models:  []core.SessionConfigChoice{{Value: "grok-4.7", Name: "Grok"}},
				Efforts: []core.SessionConfigChoice{},
			}},
		},
	}}
	config.Profiles = map[string]core.HarnessProfile{"grok1": profile}
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: "grok-4.7"}}
	_, before := DraftOpen(&config)
	after := settingsClone(before)
	if _, err := Toggle(&after, []string{"profiles", "grok1", "enabled"}); err != nil {
		t.Fatal(err)
	}
	notice := ProfileChangeNotice(before, after, &capabilities, core.DaemonCapabilityKeys(&config))
	if notice == nil || *notice != "Remove \"grok-4.7\" from Sub-agents › Straightforward before saving." {
		t.Fatalf("notice %v", notice)
	}
	if !settingsPointerMut(&after, Pointer([]string{"subagents", "straightforward"}), func(value *any) { *value = []any{} }) {
		t.Fatal("the draft has subagents.straightforward")
	}
	if notice := ProfileChangeNotice(before, after, &capabilities, core.DaemonCapabilityKeys(&config)); notice != nil {
		t.Fatalf("notice %q", *notice)
	}
}

// Reviewers are load-balanced across enabled profiles, so disabling one
// leaves `[review]` as it was.
func TestDisablingAProfileLeavesReviewUnchanged(t *testing.T) {
	review := settingsJSON(t, `{"trigger": "push", "reviewers": [{"model": "gpt-6-terra", "effort": "xhigh"}]}`)
	draft := settingsJSON(t, `{"profiles": {"codex": {"enabled": true}}, "review": {"trigger": "push", "reviewers": [{"model": "gpt-6-terra", "effort": "xhigh"}]}}`)
	notice, err := Toggle(&draft, []string{"profiles", "codex", "enabled"})
	if err != nil {
		t.Fatal(err)
	}
	if notice == nil || *notice != `Disabled profile "codex".` {
		t.Fatalf("notice %v", notice)
	}
	if !wiretypes.SettingsEqual(settingsGet(draft, "review"), review) {
		t.Fatalf("review changed: %s", settingsDisplay(settingsGet(draft, "review")))
	}
}

func TestAddingAReviewerToLegacyDraftClearsOldFields(t *testing.T) {
	draft := settingsJSON(t, `{"review": {"trigger": "turn", "count": 3, "profile": "old", "effort": "high"}}`)
	if _, err := EditAddEntry(&draft, []string{"review", "reviewers"}, nil); err != nil {
		t.Fatal(err)
	}
	reviewers, _ := settingsArray(settingsPath(draft, "review", "reviewers"))
	if len(reviewers) != 1 {
		t.Fatalf("reviewers %v", reviewers)
	}
	for _, field := range []string{"count", "profile", "effort"} {
		if settingsHas(settingsGet(draft, "review"), field) {
			t.Errorf("%s survived", field)
		}
	}
}

func TestSwitchingTargetKindDropsGpuAndShmSettings(t *testing.T) {
	for _, kind := range []string{"apple-container", "nitro"} {
		draft := settingsJSON(t, `{"targets":{"example":{"kind":"podman", "gpus":null, "shm_size":null}}}`)
		for _, setting := range [][2]string{{"gpus", "0,2"}, {"shm_size", "16g"}} {
			if _, err := ApplyValue(&draft, []string{"targets", "example", setting[0]}, SettingInputText{Value: setting[1]}); err != nil {
				t.Fatal(err)
			}
		}
		path := []string{"targets", "example", "kind"}
		if _, err := ApplyValue(&draft, path, SettingInputChoice{Value: "docker"}); err != nil {
			t.Fatal(err)
		}
		if got := settingsPath(draft, "targets", "example", "gpus"); got != any("0,2") {
			t.Fatalf("gpus after switching to docker = %v", got)
		}
		if got := settingsPath(draft, "targets", "example", "shm_size"); got != any("16g") {
			t.Fatalf("shm_size after switching to docker = %v", got)
		}
		if _, err := ApplyValue(&draft, path, SettingInputChoice{Value: kind}); err != nil {
			t.Fatal(err)
		}
		target := settingsPath(draft, "targets", "example")
		if _, found := settingsObjectGet(target, "gpus"); found {
			t.Fatalf("%s kept gpus: %s", kind, settingsDisplay(target))
		}
		if _, found := settingsObjectGet(target, "shm_size"); found {
			t.Fatalf("%s kept shm_size: %s", kind, settingsDisplay(target))
		}
	}
}

// The generic list page edits a profile's `models` allow-list as a list of
// strings, and an untouched empty list stays out of the saved file.
func TestAProfileModelsListIsEditedAsAListOfStrings(t *testing.T) {
	config := core.DefaultConfig()
	var profile core.HarnessProfile
	if err := json.Unmarshal([]byte(`{"kind": "open-code", "home": "/home/agent/ds8bit"}`), &profile); err != nil {
		t.Fatal(err)
	}
	config.Profiles["ds8bit"] = profile
	_, draft := DraftOpen(&config)
	if !wiretypes.SettingsEqual(settingsPath(draft, "profiles", "ds8bit", "models"), []any{}) {
		t.Fatalf("models %s", settingsDisplay(settingsPath(draft, "profiles", "ds8bit", "models")))
	}
	opened, err := ConfigFromDraft(settingsClone(draft))
	if err != nil {
		t.Fatal(err)
	}
	if len(opened.Profiles["ds8bit"].Models) != 0 {
		t.Fatalf("models %v", opened.Profiles["ds8bit"].Models)
	}

	list := []string{"profiles", "ds8bit", "models"}
	entry, err := EditAddEntry(&draft, list, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyValue(&draft, entry, SettingInputText{Value: "openrouter/deepseek/deepseek-v4.1-flash-1017"}); err != nil {
		t.Fatal(err)
	}
	saved, err := ConfigFromDraft(draft)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(saved.Profiles["ds8bit"].Models, []string{"openrouter/deepseek/deepseek-v4.1-flash-1017"}) {
		t.Fatalf("models %v", saved.Profiles["ds8bit"].Models)
	}
}

// A machine is added by what a person would type after `ssh`, and Mjolnir
// then hands the stored connection to both ssh and scp. scp reads anything
// after a colon in the host as a path, so a port or a URI kept in the host
// passes a connection check and fails the first upload. Each destination is
// stored so that ssh is handed the same destination and port, and scp names
// the same host and port; one that cannot be is refused with the forms that
// can. The configuration's own rule decides when two machines are one.
func TestAnSSHDestinationIsStoredSoSshAndScpReachTheSameHost(t *testing.T) {
	draft := func() any {
		return settingsJSON(t, `{"machines": {"gpu": {"kind": "ssh", "host": "gpu.lab", "user": "ops", "extra_args": ["-p", "2201"]}}, "targets": {"builder": {"kind": "bare", "machine": "local"}}}`)
	}
	for _, test := range []struct {
		typed, id string
		// ssh is the destination and options ssh gets; scp is the remote
		// argument and port scp gets.
		ssh, scp []string
	}{
		{"ops@builder.example.test", "builder-2", []string{"ops@builder.example.test"}, []string{"ops@builder.example.test:x"}},
		{"ssh://ops@builder.example.test:2222", "builder-2", []string{"-p", "2222", "ops@builder.example.test"}, []string{"-P", "2222", "ops@builder.example.test:x"}},
		{"ssh://builder.example.test/", "builder-2", []string{"builder.example.test"}, []string{"builder.example.test:x"}},
		{"builder.example.test:22", "builder-2", []string{"builder.example.test"}, []string{"builder.example.test:x"}},
		{"ops@[2001:db8::1]:2222", "2001-db8--1", []string{"-p", "2222", "ops@2001:db8::1"}, []string{"-P", "2222", "ops@[2001:db8::1]:x"}},
		{"2001:db8::1", "2001-db8--1", []string{"2001:db8::1"}, []string{"[2001:db8::1]:x"}},
		{"devbox", "devbox", []string{"devbox"}, []string{"devbox:x"}},
		// The same host and user as gpu over another port is another machine.
		{"ops@gpu.lab", "gpu-2", []string{"ops@gpu.lab"}, []string{"ops@gpu.lab:x"}},
	} {
		value := draft()
		path, err := EditAddEntry(&value, []string{"machines"}, &test.typed)
		if err != nil {
			t.Fatalf("%s: %v", test.typed, err)
		}
		if path[1] != test.id {
			t.Fatalf("%s: id %s, want %s", test.typed, path[1], test.id)
		}
		_, machine, ok := MachineOfPage(value, path)
		if !ok {
			t.Fatalf("%s: stored %v is no SSH machine", test.typed, settingsPath(value, path...))
		}
		target := core.SshTargetFromSshConnection(&machine.SSH)
		// The options every connection carries follow the machine's own and
		// are not what this destination decides.
		own := len(target.SSHArgs) - len(core.SSHArgsWithIdentity(nil, nil))
		ssh := append(slices.Clone(target.SSHArgs[:own]), target.Destination)
		if !slices.Equal(ssh, test.ssh) {
			t.Fatalf("%s: ssh gets %q, want %q", test.typed, ssh, test.ssh)
		}
		args := core.SCPDownload(&target, "x", "/tmp/x").Args
		scp := append(slices.Clone(args[:own]), args[len(args)-2])
		if !slices.Equal(scp, test.scp) {
			t.Fatalf("%s: scp gets %q, want %q", test.typed, scp, test.scp)
		}
	}
	for _, typed := range []string{
		"ops@gpu.lab:2201",  // gpu already
		"builder:src/repo",  // an scp path, not a port
		"builder:0",         // no such port
		"ssh://ops:pw@host", // a password, which keys replace
		"ssh://host/path",   // a path
		"-oProxyCommand=x",  // an option
		"x@-oProxyCommand",  // an option as the host
		"ops@",              // no host
		"@builder",          // no user
		"ops@a@b",           // two users
		"two words",         // not one destination
		"fe80::1::2",        // not an address
	} {
		value := draft()
		if path, err := EditAddEntry(&value, []string{"machines"}, &typed); err == nil {
			t.Fatalf("%q was stored as %v", typed, settingsPath(value, path...))
		}
	}
}
