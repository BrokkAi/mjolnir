// Port of the tests in mj-core/src/profile_capabilities.rs.

package core

import (
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func orphanModelChoice(value string) SessionConfigChoice {
	return SessionConfigChoice{Value: value, Name: value}
}

func orphanReady(models ...SessionConfigChoice) CapabilityState[ProfileConfig] {
	return CapabilityState[ProfileConfig]{Kind: CapabilityStateReady, Value: ProfileConfig{
		Models:  models,
		Efforts: []SessionConfigChoice{},
	}}
}

func orphanFixture() (Config, ProfileCapabilitiesSnapshot) {
	config := DefaultConfig()
	config.Profiles = map[string]HarnessProfile{
		"grok1": NewHarnessProfile(HarnessKindGrok, "/profiles/grok1"),
	}
	config.Subagents.Straightforward = []SubagentChoice{{Model: "grok-4.7"}}
	entry := ProfileCapabilities{
		Choices: orphanReady(orphanModelChoice("grok-4.7"), orphanModelChoice("other")),
		Efforts: map[string]CapabilityState[[]SessionConfigChoice]{
			"grok-4.7": {Kind: CapabilityStateReady, Value: []SessionConfigChoice{orphanModelChoice("xhigh")}},
		},
	}
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{
		config.Profiles["grok1"].CapabilitiesKey("grok1"): entry,
	}}
	return config, snapshot
}

func orphanSetProfile(config *Config, id string, edit func(profile *HarnessProfile)) {
	profile := config.Profiles[id]
	edit(&profile)
	config.Profiles[id] = profile
}

func orphanExpectNone(t *testing.T, snapshot *ProfileCapabilitiesSnapshot, before, after *Config) {
	t.Helper()
	if lost := OrphanedModelUses(DaemonCapabilitiesView(snapshot, before), DaemonCapabilitiesView(snapshot, after)); len(lost) != 0 {
		t.Fatalf("lost = %+v", lost)
	}
}

func TestProfileEditsOnlyRefuseKnownLossesStillSelectedInTheDraft(t *testing.T) {
	before, snapshot := orphanFixture()
	after := DeepClone(before)
	orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Enabled = false })
	lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
	want := []OrphanedModelUse{{
		Profiles: []ProfileChange{{ID: "grok1", Kind: ProfileChangeKindDisabled}},
		Section:  l10n.Msg("%s › %s", l10n.Msg("Sub-agents"), l10n.Msg("Straightforward")),
		Model:    "grok-4.7",
	}}
	if !ValueEqual(lost, want) {
		t.Fatalf("lost = %+v", lost)
	}
	if got := OrphanedModelUsesRefusal(lost).Message(); got != "Cannot disable profile \"grok1\": model \"grok-4.7\" is still used by Sub-agents › Straightforward and no other enabled profile offers it. Remove it there or keep a profile offering it enabled." {
		t.Fatal(got)
	}
	after.Subagents.Straightforward = nil
	orphanExpectNone(t, &snapshot, &before, &after)
	after.Subagents = DeepClone(before.Subagents)
	other := NewHarnessProfile(HarnessKindGrok, "/profiles/other")
	key := other.CapabilitiesKey("other")
	after.Profiles["other"] = other
	originalEntry := snapshot.Profiles[before.Profiles["grok1"].CapabilitiesKey("grok1")]
	for _, state := range []CapabilityState[ProfileConfig]{{Kind: CapabilityStatePending}, originalEntry.Choices} {
		entry := DeepClone(originalEntry)
		entry.Choices = state
		snapshot.Profiles[key] = entry
		orphanExpectNone(t, &snapshot, &before, &after)
	}
	delete(snapshot.Profiles, key)
	orphanExpectNone(t, &snapshot, &before, &after)
	snapshot.Profiles[key] = ProfileCapabilities{Choices: CapabilityState[ProfileConfig]{Kind: CapabilityStateFailed, Error: "offline"}}
	if got := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after)); !ValueEqual(got, lost) {
		t.Fatalf("lost = %+v", got)
	}
	stale := DeepClone(before)
	stale.Subagents.Straightforward[0].Model = "stale"
	orphanExpectNone(t, &snapshot, &before, &stale)
	orphanSetProfile(&stale, "grok1", func(profile *HarnessProfile) { profile.Enabled = false })
	orphanExpectNone(t, &snapshot, &before, &stale)
}

func TestRemovedProfilesCoverEveryModelSelectionSectionAndDeduplicate(t *testing.T) {
	before, snapshot := orphanFixture()
	choice := before.Subagents.Straightforward[0]
	before.Subagents.Primary = []SubagentChoice{choice}
	before.Subagents.Subtle = []SubagentChoice{choice}
	before.Subagents.Oracle = []SubagentChoice{choice}
	before.Review.Reviewers = []SubagentChoice{choice, choice}
	before.Review.BriefWriter = &BriefWriterConfig{Enabled: true, Model: choice.Model}
	after := DeepClone(before)
	after.Profiles = map[string]HarnessProfile{}
	lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
	var sections []string
	for _, use := range lost {
		sections = append(sections, use.Section.English())
	}
	if !slices.Equal(sections, []string{
		"Sub-agents › Primary",
		"Sub-agents › Straightforward",
		"Sub-agents › Subtle",
		"Sub-agents › Oracle",
		"Code Review › Reviewers",
		"Code Review › Brief writer",
	}) {
		t.Fatalf("sections = %q", sections)
	}
	for _, use := range lost {
		if !ValueEqual(use.Profiles, []ProfileChange{{ID: "grok1", Kind: ProfileChangeKindRemoved}}) {
			t.Fatalf("%+v", use)
		}
	}
	if !strings.HasPrefix(OrphanedModelUsesRefusal(lost).Message(), "Cannot remove profile") {
		t.Fatal(OrphanedModelUsesRefusal(lost).Message())
	}
}

func TestUnsavedAllowListRestrictionsReuseDiscoveryAndPreserveEfforts(t *testing.T) {
	before, snapshot := orphanFixture()
	after := DeepClone(before)
	orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Models = []string{"other"} })
	lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
	if len(lost) == 0 || !ValueEqual(lost[0].Profiles, []ProfileChange{{ID: "grok1", Kind: ProfileChangeKindRestricted}}) {
		t.Fatalf("lost = %+v", lost)
	}
	orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Models = []string{"grok-4.7"} })
	xhigh := "xhigh"
	after.Subagents.Straightforward[0].Effort = &xhigh
	orphanExpectNone(t, &snapshot, &before, &after)
}

func TestBroadeningAnotherProfilesAllowListInSameEditIsNotRefused(t *testing.T) {
	before, snapshot := orphanFixture()
	other := NewHarnessProfile(HarnessKindGrok, "/profiles/grok2")
	other.Models = []string{"other"}
	snapshot.Profiles[other.CapabilitiesKey("grok2")] = ProfileCapabilities{Choices: orphanReady(orphanModelChoice("other"))}
	before.Profiles["grok2"] = other
	for _, models := range [][]string{{"other", "grok-4.7"}, {}} {
		after := DeepClone(before)
		orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Enabled = false })
		orphanSetProfile(&after, "grok2", func(profile *HarnessProfile) { profile.Models = models })
		orphanExpectNone(t, &snapshot, &before, &after)
	}

	antigravity := NewHarnessProfile(HarnessKindAntigravity, "/profiles/antigravity")
	antigravity.ThirdPartyModels = false
	snapshot.Profiles[antigravity.CapabilitiesKey("antigravity")] = ProfileCapabilities{Choices: orphanReady(orphanModelChoice("gemini-4-carbon"))}
	delete(before.Profiles, "grok2")
	before.Profiles["antigravity"] = antigravity
	before.Subagents.Straightforward[0].Model = "claude-sonnet-5-5"
	key := before.Profiles["grok1"].CapabilitiesKey("grok1")
	entry := snapshot.Profiles[key]
	if entry.Choices.Kind == CapabilityStateReady {
		entry.Choices.Value.Models = []SessionConfigChoice{orphanModelChoice("claude-sonnet-5-5")}
	}
	snapshot.Profiles[key] = entry
	after := DeepClone(before)
	orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Enabled = false })
	// Without broadening, complete discovery proves the model was lost.
	if lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after)); len(lost) != 1 {
		t.Fatalf("lost = %+v", lost)
	}
	orphanSetProfile(&after, "antigravity", func(profile *HarnessProfile) { profile.ThirdPartyModels = true })
	orphanExpectNone(t, &snapshot, &before, &after)
}

func TestDisabledNewerAliasProviderAllowsMovingAliasButRefusesExplicitVersionPin(t *testing.T) {
	before := DefaultConfig()
	before.Profiles = map[string]HarnessProfile{}
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{}}
	for _, entry := range []struct{ id, name string }{{"claude-new", "Sonnet 5.5"}, {"claude-old", "Sonnet 5"}} {
		profile := NewHarnessProfile(HarnessKindClaude, "/profiles/"+entry.id)
		snapshot.Profiles[profile.CapabilitiesKey(entry.id)] = ProfileCapabilities{
			Choices: orphanReady(SessionConfigChoice{Value: "sonnet", Name: entry.name}),
		}
		before.Profiles[entry.id] = profile
	}
	for _, entry := range []struct {
		model    string
		orphaned bool
	}{{"sonnet", false}, {"claude-sonnet-5-5", true}} {
		before.Subagents.Straightforward = []SubagentChoice{{Model: entry.model}}
		after := DeepClone(before)
		orphanSetProfile(&after, "claude-new", func(profile *HarnessProfile) { profile.Enabled = false })
		lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
		if (len(lost) != 0) != entry.orphaned {
			t.Fatalf("%s: lost = %+v", entry.model, lost)
		}
		if entry.orphaned {
			if lost[0].Model != entry.model ||
				!ValueEqual(lost[0].Profiles, []ProfileChange{{ID: "claude-new", Kind: ProfileChangeKindDisabled}}) {
				t.Fatalf("%s: lost = %+v", entry.model, lost)
			}
		}
	}
}

func TestEffortLossRequiresKnownPreviousSupportAndCompleteRemainingDiscovery(t *testing.T) {
	before, snapshot := orphanFixture()
	xhigh := "xhigh"
	before.Subagents.Straightforward[0].Effort = &xhigh
	other := NewHarnessProfile(HarnessKindGrok, "/profiles/other")
	key := other.CapabilitiesKey("other")
	before.Profiles["other"] = other
	entry := DeepClone(snapshot.Profiles[before.Profiles["grok1"].CapabilitiesKey("grok1")])
	entry.Efforts["grok-4.7"] = CapabilityState[[]SessionConfigChoice]{Kind: CapabilityStateReady, Value: []SessionConfigChoice{orphanModelChoice("high")}}
	snapshot.Profiles[key] = entry
	after := DeepClone(before)
	orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Enabled = false })
	lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
	if len(lost) == 0 || lost[0].Effort == nil || *lost[0].Effort != "xhigh" {
		t.Fatalf("lost = %+v", lost)
	}
	if notice := FormatOrphanedModelUsesNotice(l10n.For(l10n.English), lost); notice == nil ||
		*notice != "Remove \"grok-4.7\" (effort \"xhigh\") from Sub-agents › Straightforward before saving." {
		t.Fatalf("notice = %v", notice)
	}
	for _, state := range []CapabilityState[[]SessionConfigChoice]{
		{Kind: CapabilityStatePending},
		{Kind: CapabilityStateFailed, Error: "offline"},
	} {
		snapshot.Profiles[key].Efforts["grok-4.7"] = state
		orphanExpectNone(t, &snapshot, &before, &after)
	}
	clear(snapshot.Profiles[key].Efforts)
	orphanExpectNone(t, &snapshot, &before, &after)
	adaptive := "adaptive"
	after.Subagents.Straightforward[0].Effort = &adaptive
	orphanExpectNone(t, &snapshot, &before, &after)
}

func TestCombinedProfileChangesAreAttributedInProfileIDOrder(t *testing.T) {
	before, snapshot := orphanFixture()
	profile := before.Profiles["grok1"]
	entry := snapshot.Profiles[profile.CapabilitiesKey("grok1")]
	before.Profiles["another"] = profile
	snapshot.Profiles[profile.CapabilitiesKey("another")] = DeepClone(entry)
	after := DeepClone(before)
	orphanSetProfile(&after, "grok1", func(profile *HarnessProfile) { profile.Enabled = false })
	orphanSetProfile(&after, "another", func(profile *HarnessProfile) { profile.Models = []string{"other"} })
	lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
	if len(lost) != 1 || !ValueEqual(lost[0].Profiles, []ProfileChange{
		{ID: "another", Kind: ProfileChangeKindRestricted},
		{ID: "grok1", Kind: ProfileChangeKindDisabled},
	}) {
		t.Fatalf("lost = %+v", lost)
	}
	if got := OrphanedModelUsesRefusal(lost).Message(); !strings.HasPrefix(got,
		"Cannot restrict models on profile \"another\" and disable profile \"grok1\":") {
		t.Fatal(got)
	}
}

func TestRemainingAliasProviderKeepsAConfiguredModelAvailable(t *testing.T) {
	recorded := loadRecordedModels(t, "testdata/profile_capabilities/claude-antigravity-models.json")
	before := DefaultConfig()
	before.Profiles = map[string]HarnessProfile{}
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{}}
	for _, entry := range []struct {
		id   string
		kind HarnessKind
	}{{"claude", HarnessKindClaude}, {"antigravity", HarnessKindAntigravity}} {
		profile := NewHarnessProfile(entry.kind, "/profiles/"+entry.id)
		snapshot.Profiles[profile.CapabilitiesKey(entry.id)] = ProfileCapabilities{
			Choices: orphanReady(slices.Clone(recorded[entry.id])...),
			Efforts: map[string]CapabilityState[[]SessionConfigChoice]{},
		}
		before.Profiles[entry.id] = profile
	}
	before.Subagents.Straightforward = []SubagentChoice{{Model: "sonnet"}}
	after := DeepClone(before)
	delete(after.Profiles, "claude")
	orphanExpectNone(t, &snapshot, &before, &after)
}

// Hard-won: #1534: settings ignored equivalent harness IDs when collecting efforts.
func TestAliasEffortsUseProfileLaunchKeysAndExcludeStaleVersions(t *testing.T) {
	recorded := loadRecordedModels(t, "testdata/profile_capabilities/claude-antigravity-models.json")
	config := DefaultConfig()
	if config.Profiles == nil {
		config.Profiles = map[string]HarnessProfile{}
	}
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{}}
	cases := []struct {
		id     string
		kind   HarnessKind
		models []SessionConfigChoice
		launch string
		state  CapabilityState[[]SessionConfigChoice]
	}{
		{"claude", HarnessKindClaude, slices.Clone(recorded["claude"]), "sonnet", CapabilityState[[]SessionConfigChoice]{}},
		{"gemini", HarnessKindAntigravity, slices.Clone(recorded["antigravity"]), "claude-sonnet-5-5",
			CapabilityState[[]SessionConfigChoice]{Kind: CapabilityStateReady, Value: []SessionConfigChoice{{Value: "high", Name: "High"}}}},
		{"a-stale", HarnessKindClaude, slices.Clone(recorded["claude"]), "sonnet", CapabilityState[[]SessionConfigChoice]{}},
	}
	for _, c := range cases {
		if c.id == "a-stale" {
			c.models[1].Name = "Sonnet 5"
		}
		profile := NewHarnessProfile(c.kind, "/profiles/"+c.id)
		snapshot.Profiles[profile.CapabilitiesKey(c.id)] = ProfileCapabilities{
			Choices: CapabilityState[ProfileConfig]{Kind: CapabilityStateReady, Value: ProfileConfig{
				Models:  c.models,
				Efforts: []SessionConfigChoice{},
			}},
			Efforts: map[string]CapabilityState[[]SessionConfigChoice]{c.launch: c.state},
		}
		config.Profiles[c.id] = profile
	}
	if got := DaemonCapabilitiesView(&snapshot, &config).ModelID(nil, "sonnet"); got != "claude-sonnet-5-5" {
		t.Fatalf("model id %q", got)
	}
	sonnet, high := "sonnet", "high"
	options := DaemonCapabilitiesView(&snapshot, &config).Options(nil, &sonnet)
	if options == nil {
		t.Fatal("no options")
	}
	if err := options.Validate(&SubagentChoice{Model: "sonnet", Effort: &high}); err != nil {
		t.Fatal(err)
	}
	if got := DaemonCapabilitiesView(&snapshot, &config).EffortBlockers(nil, "sonnet"); !slices.Equal(got, []DiscoveryBlocker{{Profile: "claude", Kind: DiscoveryBlockerEffortPending}}) {
		t.Fatalf("blockers %+v", got)
	}
	setEnabled := func(id string, enabled bool) {
		profile := config.Profiles[id]
		profile.Enabled = enabled
		config.Profiles[id] = profile
	}
	setEnabled("claude", false)
	setEnabled("a-stale", false)
	options = DaemonCapabilitiesView(&snapshot, &config).Options(nil, &sonnet)
	if options == nil {
		t.Fatal("no options")
	}
	if err := options.Validate(&SubagentChoice{Model: "sonnet", Effort: &high}); err != nil {
		t.Fatal(err)
	}
	// The older alias sorts first; without identity-preserving merging
	// it would hide the newer profile when Gemini is disabled.
	setEnabled("claude", true)
	setEnabled("a-stale", true)
	setEnabled("gemini", false)
	explicit := "claude-sonnet-5-5"
	options = DaemonCapabilitiesView(&snapshot, &config).Options(nil, &explicit)
	if options == nil {
		t.Fatal("no options")
	}
	if err := options.Validate(&SubagentChoice{Model: "claude-sonnet-5-5"}); err != nil {
		t.Fatal(err)
	}
	var merged []SessionConfigChoice
	for _, option := range options.Models {
		merged = append(merged, option.SessionConfigChoice)
	}
	if got := ModelID(merged, "sonnet"); got != "claude-sonnet-5-5" {
		t.Fatalf("merged model id %q", got)
	}
}

func profileCapabilitiesFixture() (Config, ProfileCapabilitiesSnapshot) {
	profile := NewHarnessProfile(HarnessKindCodex, "/profiles/parent")
	choice := func(value string) SessionConfigChoice {
		return SessionConfigChoice{Value: value, Name: value}
	}
	key := profile.CapabilitiesKey("parent")
	config := DefaultConfig()
	config.Profiles = map[string]HarnessProfile{"parent": profile}
	model := "a"
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{
		key: {
			Choices: CapabilityState[ProfileConfig]{Kind: CapabilityStateReady, Value: ProfileConfig{
				Model:      &model,
				Models:     []SessionConfigChoice{choice("a"), choice("b")},
				Efforts:    []SessionConfigChoice{},
				ObservedAt: 1,
			}},
			Efforts: map[string]CapabilityState[[]SessionConfigChoice]{
				"a": {Kind: CapabilityStateReady, Value: []SessionConfigChoice{}},
				"b": {Kind: CapabilityStatePending},
			},
		},
	}}
	return config, snapshot
}

func TestDefaultsAndEligibilityChangeViewsWithoutChangingProfileIdentity(t *testing.T) {
	config, snapshot := profileCapabilitiesFixture()
	original := config.ProfilesDiscoveryKey()

	config.Subagents.MaxConcurrent = 99
	profile := config.Profiles["parent"]
	contextWindow := 42
	profile.ContextWindowBytes = &contextWindow
	config.Profiles["parent"] = profile
	if config.ProfilesDiscoveryKey() != original {
		t.Fatal("discovery key changed")
	}
	a := "a"
	if DaemonCapabilitiesView(&snapshot, &config).Options(nil, &a) == nil {
		t.Fatal("no options")
	}
	profile = config.Profiles["parent"]
	profile.Home = "/another/home"
	config.Profiles["parent"] = profile
	if config.ProfilesDiscoveryKey() == original {
		t.Fatal("discovery key unchanged")
	}
	if DaemonCapabilitiesView(&snapshot, &config).Options(nil, nil) != nil {
		t.Fatal("options for a changed profile")
	}
}

func TestCompletedProfileRemainsUsableWhileAnotherProfileIsPending(t *testing.T) {
	config, snapshot := profileCapabilitiesFixture()
	config.Profiles["other"] = config.Profiles["parent"]
	models := DaemonCapabilitiesView(&snapshot, &config).Options(nil, nil)
	if models == nil {
		t.Fatal("no options")
	}
	if !slices.ContainsFunc(models.Models, func(choice ModelOption) bool { return choice.Value == "a" }) {
		t.Fatalf("models %+v", models.Models)
	}
	// The English sentence stays on the wire for older readers; the typed
	// lists are what current readers use.
	if !slices.Contains(models.Unavailable, "other: discovery pending") || !slices.Equal(models.Pending, []string{"other"}) || len(models.Failed) != 0 {
		t.Fatalf("unavailable %q, pending %q, failed %q", models.Unavailable, models.Pending, models.Failed)
	}
	a := "a"
	efforts := DaemonCapabilitiesView(&snapshot, &config).Options(nil, &a)
	if efforts == nil || !slices.Equal(efforts.Pending, []string{"other"}) {
		t.Fatalf("efforts %+v", efforts)
	}
}

func TestCapabilityViewWaitsForItsCapturedKeys(t *testing.T) {
	config, snapshot := orphanFixture()
	old := snapshot.Profiles[config.Profiles["grok1"].CapabilitiesKey("grok1")]
	keys := map[string]string{"grok1": "daemon-captured-key"}
	view := ProfileCapabilitiesView{Snapshot: &snapshot, Config: &config, Keys: keys}
	if view.Options(nil, nil) != nil {
		t.Fatal("unsynced catalog did not stay pending")
	}
	snapshot.Profiles["daemon-captured-key"] = old
	if choices := view.Options(nil, nil); choices == nil || len(choices.Models) == 0 {
		t.Fatal("catalog catch-up did not fill captured keys")
	}
	view.Keys = nil
	snapshot.Profiles[""] = old
	if view.Options(nil, nil) != nil {
		t.Fatal("missing key must stay pending")
	}

	// The daemon resolves inherited names, while a draft holds only sources.
	t.Setenv("MJ_TEST_INHERITED_PROVIDER_KEY", "secret")
	resolved := DeepClone(config)
	profile := resolved.Profiles["grok1"]
	profile.Environment.inherit("MJ_TEST_INHERITED_PROVIDER_KEY")
	if _, ok := profile.Environment.Get("MJ_TEST_INHERITED_PROVIDER_KEY", ThisMachineOS()); !ok {
		t.Fatal("provider key was not inherited")
	}
	resolved.Profiles["grok1"] = profile
	if got := CarryCapabilityKeys(&resolved, keys, &config); got["grok1"] != keys["grok1"] {
		t.Fatalf("inherited names prevented key carry: %v", got)
	}
	changed := DeepClone(config)
	profile = changed.Profiles["grok1"]
	profile.Home = "/profiles/changed"
	changed.Profiles["grok1"] = profile
	if got := CarryCapabilityKeys(&resolved, keys, &changed); len(got) != 0 {
		t.Fatalf("changed discovery inputs retained a key: %v", got)
	}
}

func TestOrphanedModelUsesBindsBothVersionsOfSameProfileID(t *testing.T) {
	before, _ := orphanFixture()
	after := DeepClone(before)
	p := after.Profiles["grok1"]
	p.Home = "/profiles/replacement"
	p.Models = []string{"other"}
	after.Profiles["grok1"] = p
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{
		"old": {Choices: orphanReady(orphanModelChoice("grok-4.7"))},
		"new": {Choices: orphanReady(orphanModelChoice("other"))},
	}}
	beforeView := ProfileCapabilitiesView{Snapshot: &snapshot, Config: &before, Keys: map[string]string{"grok1": "old"}}
	afterView := ProfileCapabilitiesView{Snapshot: &snapshot, Config: &after, Keys: map[string]string{"grok1": "new"}}
	lost := OrphanedModelUses(beforeView, afterView)
	if len(lost) != 1 || lost[0].Model != "grok-4.7" {
		t.Fatalf("orphaned selection = %+v", lost)
	}
}

func TestOptionsDistinguishAbsentHarnessFromPendingDiscovery(t *testing.T) {
	config, snapshot := profileCapabilitiesFixture()
	claude, codex := HarnessKindClaude, HarnessKindCodex
	view := DaemonCapabilitiesView(&snapshot, &config)
	if options := view.Options(&claude, nil); options == nil || len(options.Models) != 0 || len(options.Unavailable) != 0 {
		t.Fatalf("absent harness options = %+v", options)
	}
	view.Keys = nil
	if options := view.Options(&codex, nil); options != nil {
		t.Fatalf("pending harness options = %+v", options)
	}
	if options := view.Options(&claude, nil); options == nil || len(options.Models) != 0 {
		t.Fatalf("absent harness with missing keys = %+v", options)
	}
}

func TestOrphanedModelUsesTreatsSameIDHarnessReplacementAsRemoval(t *testing.T) {
	claude, antigravity := HarnessKindClaude, HarnessKindAntigravity
	before := DefaultConfig()
	before.Profiles = map[string]HarnessProfile{
		"shared": NewHarnessProfile(HarnessKindClaude, "/profiles/shared"),
	}
	before.Subagents.Straightforward = []SubagentChoice{{Harness: &claude, Model: "opus"}}
	snapshot := ProfileCapabilitiesSnapshot{Profiles: map[string]ProfileCapabilities{
		before.Profiles["shared"].CapabilitiesKey("shared"): {
			Choices: orphanReady(orphanModelChoice("opus")),
			Efforts: map[string]CapabilityState[[]SessionConfigChoice]{},
		},
	}}
	after := DeepClone(before)
	replacement := NewHarnessProfile(antigravity, "/profiles/shared")
	replacement.Models = []string{"opus"}
	after.Profiles["shared"] = replacement
	after.Profiles["pending"] = NewHarnessProfile(HarnessKindAntigravity, "/profiles/pending")
	snapshot.Profiles[replacement.CapabilitiesKey("shared")] = ProfileCapabilities{
		Choices: orphanReady(orphanModelChoice("opus")),
		Efforts: map[string]CapabilityState[[]SessionConfigChoice]{},
	}

	lost := OrphanedModelUses(DaemonCapabilitiesView(&snapshot, &before), DaemonCapabilitiesView(&snapshot, &after))
	if len(lost) != 1 {
		t.Fatalf("lost = %+v", lost)
	}
	if !HarnessEqual(lost[0].Harness, &claude) || lost[0].Model != "opus" ||
		!ValueEqual(lost[0].Profiles, []ProfileChange{{ID: "shared", Kind: ProfileChangeKindRemoved}}) {
		t.Fatalf("lost = %+v", lost)
	}
	if got := lost[0].selection().English(); got != `"opus [Claude Code]"` {
		t.Fatalf("selection = %q", got)
	}
}
