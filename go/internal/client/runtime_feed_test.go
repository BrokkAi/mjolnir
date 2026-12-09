package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A daemon newer than this client serves configuration keys the client has
// no field for, at any depth. The client still reads the feed. Only the file
// loader refuses an unread key, because a person wrote it.
// Hard-won: #1557: an older TUI stopped refreshing sessions once a profile set a newer field
func TestAClientReadsConfigurationKeysAddedAfterItWasBuilt(t *testing.T) {
	var profile core.HarnessProfile
	if err := json.Unmarshal([]byte(`{"kind": "codex", "home": "/home/agent/codex"}`), &profile); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = profile
	metadata := wiretypes.RuntimeMetadata{Config: core.NewSharedSnapshot(config)}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	settingsSet(&value, settingsJSON(t, `{"setting": 1}`), "config", "a_later_section")
	settingsSet(&value, true, "config", "profiles", "codex", "a_later_profile_field")
	settingsSet(&value, "on", "config", "review", "a_later_review_field")
	settingsSet(&value, uint64(1), "config", "targets", "docker", "a_later_runtime_setting")
	settingsSet(&value, settingsJSON(t, `{"a_later_cache_field": 1}`), "config", "targets", "docker", "build_cache")
	var received wiretypes.RuntimeMetadata
	if err := settingsFromValue(value, &received); err != nil {
		t.Fatal(err)
	}
	if !runtimeJSONEqual(&received.Config.Get().Profiles, &config.Profiles) {
		t.Fatal("the profiles changed")
	}
	if !runtimeJSONEqual(&received.Config.Get().Review, &config.Review) {
		t.Fatal("the review settings changed")
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(
		"version = %d\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/agent/codex\"\na_later_profile_field = true\n",
		core.ConfigVersion)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = core.ConfigLoadFrom(path)
	if err == nil || !strings.Contains(err.Error(), "`profiles.codex.a_later_profile_field`") {
		t.Fatalf("refusal %v", err)
	}
}

func TestDefaultTargetOriginSurvivesTheWireAndAnOlderDaemonSendsNone(t *testing.T) {
	metadata := wiretypes.RuntimeMetadata{Config: core.NewSharedSnapshot(core.DefaultConfig().WithLocalTargets())}
	metadata.FormHolders.Insert("parent", "child")
	metadata.DefaultTargets = wiretypes.SortedStringSet(metadata.Config.Get().DefaultTargets)
	if _, ok := metadata.DefaultTargets["docker"]; !ok {
		t.Fatal("docker is not a default target")
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var received wiretypes.RuntimeMetadata
	if err := json.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	if holder, _ := received.FormHolders.Get("parent"); holder != "child" {
		t.Fatalf("holder %q", holder)
	}
	// The config alone loses the origin; the field restores it.
	if received.Config.Get().IsDefaultTarget("docker") {
		t.Fatal("the config alone kept the origin")
	}
	installed := received.InstalledConfig()
	if !installed.IsDefaultTarget("docker") {
		t.Fatal("the installed config lost the origin")
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	object := value.(jsonvalue.Object)
	object.SwapDelete("default_targets")
	object.SwapDelete("form_holders")
	var older wiretypes.RuntimeMetadata
	if err := settingsFromValue(object, &older); err != nil {
		t.Fatal(err)
	}
	if !older.FormHolders.IsEmpty() {
		t.Fatal("an older daemon's holders are not empty")
	}
	olderInstalled := older.InstalledConfig()
	if olderInstalled.IsDefaultTarget("docker") {
		t.Fatal("an older daemon's config has a default origin")
	}
	held := metadata
	metadata.Config.Mut().Advanced.AutoAfkMinutes = 3
	if held.Config.Get().Advanced.AutoAfkMinutes != 0 {
		t.Fatal("editing the metadata changed a held copy")
	}
	if metadata.Config.Get().Advanced.AutoAfkMinutes != 3 {
		t.Fatal("the edit was lost")
	}
}

func TestRememberedSubagentPoliciesAcceptOldScalarAndNewProfileMap(t *testing.T) {
	encoded, err := json.Marshal(wiretypes.RuntimeMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	oldValue, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	object := oldValue.(jsonvalue.Object)
	object.SwapDelete("last_subagent_policies")
	object.Set("last_subagent_policy", settingsJSON(t, `{"mode": "mjolnir"}`))
	var old wiretypes.RuntimeMetadata
	if err := settingsFromValue(object, &old); err != nil {
		t.Fatal(err)
	}
	if policy, ok := old.LaunchPreferences.LastSubagentPolicies[""]; !ok || !policy.UsesMjolnir() {
		t.Fatalf("old policies %+v", old.LaunchPreferences.LastSubagentPolicies)
	}

	newValue, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	settingsSet(&newValue, settingsJSON(t, `{"mode": {"mode": "none"}}`), "last_subagent_policies")
	var updated wiretypes.RuntimeMetadata
	if err := settingsFromValue(newValue, &updated); err != nil {
		t.Fatal(err)
	}
	if policy := updated.LaunchPreferences.LastSubagentPolicies["mode"]; policy.Mode != core.SubagentPolicyNone {
		t.Fatalf("new policies %+v", updated.LaunchPreferences.LastSubagentPolicies)
	}
}

func TestBrowserPromptBodiesCannotExhaustTheControlFrame(t *testing.T) {
	var first wiretypes.RuntimeProjection
	view := wiretypes.RuntimeSessionView{SessionID: "queued", PolicyConfigKeys: []string{}}
	materialized := core.NewSharedSnapshot(wiretypes.RuntimeMaterializedSession{
		QueuedPrompts: []core.QueuedPrompt{{
			ID:          "large",
			Kind:        core.QueuedCommandKindPrompt{},
			Text:        strings.Repeat("x", MaxFrameBytes+1),
			Attachments: []core.Attachment{},
			CreatedAtMs: 8,
		}},
	})
	view.Materialized = &materialized
	first.Sessions.Insert("queued", view)
	second := first
	second.Sessions.GetMut("queued").Connected = true
	replacement := wiretypes.RuntimeDeltaBetween(&first, &second)
	encoded, err := json.Marshal(replacement)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) >= MaxFrameBytes {
		t.Fatalf("delta is %d bytes", len(encoded))
	}
	var delivered wiretypes.RuntimeDelta
	if err := json.Unmarshal(encoded, &delivered); err != nil {
		t.Fatal(err)
	}
	delivery := delivered.Sessions[0].Value
	if delivery == nil {
		t.Fatal("the session change was lost")
	}
	if delivery.Materialized != nil {
		t.Fatal("prompt bodies crossed the control frame")
	}
	if !delivery.Connected {
		t.Fatal("the connection change was lost")
	}
}

// runtimeJSONEqual compares two values as their serialized forms, as the feed's
// PartialEq does.
func runtimeJSONEqual[T any](a, b *T) bool {
	left, leftErr := wiretypes.SettingsToValue(a)
	right, rightErr := wiretypes.SettingsToValue(b)
	return leftErr == nil && rightErr == nil && wiretypes.SettingsEqual(left, right)
}
