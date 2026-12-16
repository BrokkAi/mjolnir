package core

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestInternalUseConsentDefaultsOffAndRoundTrips(t *testing.T) {
	profile := NewHarnessProfile(HarnessKindMuse, "/profiles/muse")
	for _, purpose := range InternalUsePurposes {
		if profile.AllowsInternalUse(purpose) {
			t.Fatalf("%s allowed by default", purpose)
		}
	}
	profile.AllowInternalGuardian = true
	profile.AllowInternalCompaction = true
	profile.AllowInternalUtility = true
	model := "muse-spark-1.3"
	profile.UtilityModel = &model
	encoded, err := profile.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var decoded HarnessProfile
	if err := decoded.UnmarshalJSON(encoded); err != nil {
		t.Fatal(err)
	}
	for _, purpose := range InternalUsePurposes {
		if !decoded.AllowsInternalUse(purpose) {
			t.Fatalf("%s did not round-trip: %s", purpose, encoded)
		}
	}
	if decoded.UtilityModel == nil || *decoded.UtilityModel != model {
		t.Fatalf("utility_model = %v", decoded.UtilityModel)
	}
}

func TestInternalUseFieldsRoundTripThroughConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	configTestWrite(t, path, fmt.Sprintf(`version = %d
[profiles.muse]
kind = "muse"
home = "/profiles/muse"
allow_internal_guardian = true
allow_internal_compaction = true
allow_internal_utility = true
utility_model = "muse-spark-1.3"
`, ConfigVersion))
	config := configTestLoad(t, path)
	profile := config.Profiles["muse"]
	for _, purpose := range InternalUsePurposes {
		if !profile.AllowsInternalUse(purpose) {
			t.Fatalf("%s not loaded", purpose)
		}
	}
	if profile.UtilityModel == nil || *profile.UtilityModel != "muse-spark-1.3" {
		t.Fatalf("utility_model = %v", profile.UtilityModel)
	}
	configTestSave(t, config, path)
	saved := configTestReadFile(t, path)
	for _, want := range []string{"allow_internal_guardian = true", "allow_internal_compaction = true",
		"allow_internal_utility = true", `utility_model = "muse-spark-1.3"`} {
		if !strings.Contains(saved, want) {
			t.Fatalf("saved config lacks %q:\n%s", want, saved)
		}
	}
	// A profile without the fields keeps them off and out of the file.
	defaultPath := filepath.Join(t.TempDir(), "default.toml")
	configTestWrite(t, defaultPath, fmt.Sprintf("version = %d\n[profiles.muse]\nkind = \"muse\"\nhome = \"/profiles/muse\"\n", ConfigVersion))
	plain := configTestLoad(t, defaultPath)
	for _, purpose := range InternalUsePurposes {
		if plain.Profiles["muse"].AllowsInternalUse(purpose) {
			t.Fatalf("%s defaulted on", purpose)
		}
	}
	configTestSave(t, plain, defaultPath)
	if body := configTestReadFile(t, defaultPath); strings.Contains(body, "allow_internal_") || strings.Contains(body, "utility_model") {
		t.Fatalf("defaults were written:\n%s", body)
	}
}

func TestInternalUseValidationRejectsUnsupportedPurposesAndBlankModel(t *testing.T) {
	config := DefaultConfig()
	muse := NewHarnessProfile(HarnessKindMuse, "/profiles/muse")
	config.Profiles = map[string]HarnessProfile{"muse": muse}
	if err := config.Validate(); err != nil {
		t.Fatalf("default profile rejected: %v", err)
	}
	invalid := []struct {
		name  string
		set   func(*HarnessProfile)
		match string
	}{
		{"guardian on opencode", func(p *HarnessProfile) {
			p.Kind, p.Home, p.AllowInternalGuardian = HarnessKindOpenCode, "/profiles/opencode", true
		}, "allow_internal_guardian"},
		{"compaction on opencode", func(p *HarnessProfile) {
			p.Kind, p.Home, p.AllowInternalCompaction = HarnessKindOpenCode, "/profiles/opencode", true
		}, "allow_internal_compaction"},
		{"utility on claude", func(p *HarnessProfile) {
			p.Kind, p.Home, p.AllowInternalUtility = HarnessKindClaude, "/profiles/claude", true
		}, "allow_internal_utility"},
		{"blank model", func(p *HarnessProfile) { blank := " "; p.UtilityModel = &blank }, "utility_model"},
		{"model on claude", func(p *HarnessProfile) {
			p.Kind, p.Home = HarnessKindClaude, "/profiles/claude"
			model := "sonnet"
			p.UtilityModel = &model
		}, "utility_model"},
	}
	for _, test := range invalid {
		config := DefaultConfig()
		profile := NewHarnessProfile(HarnessKindMuse, "/profiles/muse")
		test.set(&profile)
		config.Profiles = map[string]HarnessProfile{"p": profile}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), test.match) {
			t.Fatalf("%s: error = %v, want %s", test.name, err, test.match)
		}
	}
	// Claude may opt in to print-mode handoff summaries.
	config = DefaultConfig()
	claude := NewHarnessProfile(HarnessKindClaude, "/profiles/claude")
	claude.AllowInternalCompaction = true
	config.Profiles = map[string]HarnessProfile{"claude": claude}
	if err := config.Validate(); err != nil {
		t.Fatalf("Claude compaction consent rejected: %v", err)
	}
}
