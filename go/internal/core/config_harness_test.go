// Port of the tests in mj-core/src/config/harness.rs.

package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeIdentityKey(t *testing.T) {
	if NativeIdentityKey(HarnessKindMuseNative, "Case:ID") != NativeIdentityKey(HarnessKindMuse, "Case:ID") {
		t.Fatal("Muse aliases differ")
	}
	if NativeIdentityKey(HarnessKindDsh, "Case:ID") == NativeIdentityKey(HarnessKindDsh, "case:ID") {
		t.Fatal("native IDs folded case")
	}
	if NativeIdentityKey(HarnessKindDsh, "same") == NativeIdentityKey(HarnessKindMuse, "same") {
		t.Fatal("harness identities collided")
	}
}

// The provider keys are OpenCode's own list, so they must come from the
// version Mjolnir runs.
func TestOpencodeProviderEnvironmentWasGeneratedFromThePinnedOpencode(t *testing.T) {
	header, _, _ := strings.Cut(opencodeProviderEnvironment, "\n")
	if !strings.HasPrefix(header, fmt.Sprintf("# OpenCode %s:", OpencodeVersion)) {
		t.Fatalf("regenerate go/internal/core/assets/opencode-provider-environment.txt with scripts/generate-opencode-provider-environment.py for the pinned OpenCode; it starts %q", header)
	}
}

// Hard-won: b50ff0048: a dashboard started before a Codex pin bump showed every Codex profile as discovery pending.
func TestCapabilitiesKeysDoNotDependOnThisBuildsHarnessPins(t *testing.T) {
	for _, kind := range HarnessKindAll {
		inputs, err := serdeJSON(NewHarnessProfile(kind, "/profiles/"+string(kind)).DiscoveryInputs())
		if err != nil {
			t.Fatal(err)
		}
		if install := Pin(kind).InstallID; install != "" && strings.Contains(string(inputs), install) {
			t.Fatalf("%s discovery inputs name this build's pin %q: %s", kind, install, inputs)
		}
	}
}

func TestCapabilityKeysGolden(t *testing.T) {
	keys := map[string]string{}
	for _, kind := range HarnessKindAll {
		p := NewHarnessProfile(kind, "/profiles/"+string(kind))
		keys[string(kind)] = p.CapabilitiesKey(string(kind))
	}
	p := NewHarnessProfile(HarnessKindOpenCode, "/profiles/sources")
	p.Environment = EnvironmentFromSources(map[string]EnvironmentValue{"API_KEY": EnvironmentValueFromEnv{Value: "PROVIDER_KEY"}, "TOKEN": EnvironmentValueFromSecret{Value: "TOKEN"}})
	keys["sources"] = p.CapabilitiesKey("sources")
	p = NewHarnessProfile(HarnessKindCodex, "/profiles/codex-profile")
	profile := "work"
	p.CodexProfile = &profile
	keys["codex_profile"] = p.CapabilitiesKey("codex_profile")
	t.Setenv("MINIMAX_API_KEY", "golden-value")
	p = NewHarnessProfile(HarnessKindMcode, "/profiles/inherited")
	p.InheritProviderKey()
	if value, ok := p.Environment.Get("MINIMAX_API_KEY", ThisMachineOS()); !ok || value != "golden-value" {
		t.Fatal("the golden profile did not inherit its provider key")
	}
	keys["inherited"] = p.CapabilitiesKey("inherited")
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	path := filepath.Join("testdata", "capability_keys.json")
	if os.Getenv("MJ_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("capability keys changed: every dashboard of an older build will miss every discovery result until it restarts; change only deliberately. Got:\n%s", data)
	}
}
