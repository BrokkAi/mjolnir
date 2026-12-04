// Port of the tests in mj-client/src/settings/save.rs.

package client

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
		before.Profiles["grok1"].CapabilitiesKey("grok1"): entry,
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
	capabilities.Profiles[other.CapabilitiesKey("other")] = entry
	before.Profiles["other"] = other
	if err := before.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	after = disable(before)
	if err := save(encode(before), after); err != nil {
		t.Fatal(err)
	}
}
