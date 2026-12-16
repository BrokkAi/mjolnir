package client

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestInternalUseSettingsAppearOnlyWhereTheProfileCanServeThem(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"muse":     core.NewHarnessProfile(core.HarnessKindMuse, "/profiles/muse"),
		"claude":   core.NewHarnessProfile(core.HarnessKindClaude, "/profiles/claude"),
		"opencode": core.NewHarnessProfile(core.HarnessKindOpenCode, "/profiles/opencode"),
	}
	_, draft := DraftOpen(&config)
	keysOf := func(id string) []string {
		path := []string{"profiles", id}
		return VisibleKeys(path, settingsGet(settingsGet(draft, "profiles"), id))
	}
	muse := keysOf("muse")
	for _, key := range []string{"allow_internal_guardian", "allow_internal_compaction", "allow_internal_utility", "utility_model"} {
		if !slices.Contains(muse, key) {
			t.Fatalf("muse lacks %s: %v", key, muse)
		}
	}
	claude := keysOf("claude")
	if !slices.Contains(claude, "allow_internal_compaction") {
		t.Fatalf("claude lacks compaction consent: %v", claude)
	}
	for _, key := range []string{"allow_internal_guardian", "allow_internal_utility", "utility_model"} {
		if slices.Contains(claude, key) {
			t.Fatalf("claude offers %s: %v", key, claude)
		}
	}
	opencode := keysOf("opencode")
	for _, key := range []string{"allow_internal_guardian", "allow_internal_compaction", "allow_internal_utility", "utility_model"} {
		if slices.Contains(opencode, key) {
			t.Fatalf("opencode offers %s: %v", key, opencode)
		}
	}
	// The editor shows the consent off by default.
	profile := settingsGet(settingsGet(draft, "profiles"), "muse")
	if got := settingsGet(profile, "allow_internal_guardian"); got != false {
		t.Fatalf("allow_internal_guardian = %v", got)
	}
	if got := settingsGet(profile, "utility_model"); got != nil {
		t.Fatalf("utility_model = %v", got)
	}
}
