// Port of the tests in mj-client/src/settings/save.rs.

package client

import (
	"encoding/json"
	"os"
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

func TestSaveIdleParkAfterMinutesPreservesZeroAndCustomValues(t *testing.T) {
	for _, test := range []struct {
		name       string
		minutes    uint32
		serialized bool
	}{
		{name: "disabled", minutes: 0, serialized: true},
		{name: "five minutes", minutes: 5, serialized: true},
		{name: "default", minutes: core.DefaultIdleParkAfterMinutes},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			before := core.DefaultConfig()
			original, err := json.Marshal(before)
			if err != nil {
				t.Fatal(err)
			}
			after := core.DeepClone(before)
			after.Advanced.IdleParkAfterMinutes = test.minutes
			updated, err := json.Marshal(after)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := SaveAt(path, string(original), string(updated), &core.StateState{}); err != nil {
				t.Fatal(err)
			}
			loaded, err := core.ConfigLoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := loaded.Advanced.IdleParkAfterMinutes; got != test.minutes {
				t.Fatalf("idle park minutes = %d, want %d", got, test.minutes)
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(saved), "idle_park_after_minutes"); got != test.serialized {
				t.Fatalf("saved %s: idle park field present = %t, want %t", saved, got, test.serialized)
			}
		})
	}
}
