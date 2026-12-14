// Port of the tests in mj-core/src/model_catalog.rs.

package core

import (
	"encoding/json"
	"os"
	"slices"
	"sort"
	"testing"
)

// loadRecordedModels reads tests/fixtures/claude-antigravity-models.json, a
// recording of the models Claude and Antigravity advertise.
func loadRecordedModels(t *testing.T, path string) map[string][]SessionConfigChoice {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string][]SessionConfigChoice
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	return recorded
}

// Hard-won: #1534: independently interpreting a moving alias can mix model versions.
func TestMovingAliasResolvesOnceAndPreservesVersionsContextAndUnknownIDs(t *testing.T) {
	recorded := loadRecordedModels(t, "testdata/model_catalog/claude-antigravity-models.json")
	keys := make([]string, 0, len(recorded))
	for key := range recorded {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var models []SessionConfigChoice
	for _, key := range keys {
		models = append(models, recorded[key]...)
	}
	stale := recorded["claude"][1]
	stale.Name = "Sonnet 5"
	models = append(models, stale)
	// Keep the winning moving alias even when a different spelling of
	// its identity appears before both old and new aliases.
	mixed := []SessionConfigChoice{recorded["antigravity"][2], stale, recorded["claude"][1]}
	if got := ModelID(MergedChoices(mixed), "sonnet"); got != "claude-sonnet-5-5" {
		t.Fatalf("mixed: %q", got)
	}
	for _, reverse := range []bool{false, true} {
		if reverse {
			slices.Reverse(models)
		}
		if got := ModelID(models, "sonnet"); got != "claude-sonnet-5-5" {
			t.Fatalf("reverse=%v: %q", reverse, got)
		}
		if _, ok := Offer([]SessionConfigChoice{stale}, "claude-sonnet-5-5", "sonnet"); ok {
			t.Fatal("stale offered")
		}
		if offer, ok := ModelCatalogResolve(recorded["claude"], "claude-sonnet-5-5"); !ok || offer.Value != "sonnet" {
			t.Fatalf("claude resolve: %+v %v", offer, ok)
		}
		if offer, ok := ModelCatalogResolve(recorded["antigravity"], "sonnet"); !ok || offer.Value != "claude-sonnet-5-5" {
			t.Fatalf("antigravity resolve: %+v %v", offer, ok)
		}
		if got := ModelID(models, "claude-sonnet-5"); got != "claude-sonnet-5" {
			t.Fatalf("explicit: %q", got)
		}
	}
	context := SessionConfigChoice{Value: "sonnet[1m]", Name: "Sonnet 5.5 (1M context)"}
	if got := ChoiceModelID(&context); got != "claude-sonnet-5-5[1m]" {
		t.Fatalf("context: %q", got)
	}
	if _, ok := Offer([]SessionConfigChoice{context}, "claude-sonnet-5-5", "sonnet"); ok {
		t.Fatal("context offered")
	}
	if _, ok := ModelCatalogResolve(models, "claude-sonnet-5-5[1m]"); ok {
		t.Fatal("context resolved")
	}
	opaque := SessionConfigChoice{Value: "private-router-model", Name: "Sonnet 5.5"}
	if got := ChoiceModelID(&opaque); got != "private-router-model" {
		t.Fatalf("opaque: %q", got)
	}
	if _, ok := Offer([]SessionConfigChoice{opaque}, "claude-sonnet-5-5", "sonnet"); ok {
		t.Fatal("opaque offered")
	}
	if got := ModelID(models, "unknown-model"); got != "unknown-model" {
		t.Fatalf("unknown: %q", got)
	}
}

func TestModelIDExactValuePrecedesAnotherHarnessDisplayName(t *testing.T) {
	dsh := HarnessCatalog{Harness: HarnessKindDsh, Models: []SessionConfigChoice{
		{Value: "deepseek-flash", Name: "deepseek-flash"},
	}}
	mcode := HarnessCatalog{Harness: HarnessKindMcode, Models: []SessionConfigChoice{
		{Value: "m:minimax:deepseek-flash:v:thinking", Name: "DeepSeek-Flash"},
	}}
	for _, catalogs := range [][]HarnessCatalog{{dsh, mcode}, {mcode, dsh}} {
		if got := ResolveHarnessModelID(catalogs, nil, "deepseek-flash"); got != "deepseek-flash" {
			t.Fatalf("unqualified resolution = %q", got)
		}
		dshKind, mcodeKind := HarnessKindDsh, HarnessKindMcode
		if got := ResolveHarnessModelID(catalogs, &dshKind, "deepseek-flash"); got != "deepseek-flash" {
			t.Fatalf("DSH resolution = %q", got)
		}
		if got := ResolveHarnessModelID(catalogs, &mcodeKind, "deepseek-flash"); got != "m:minimax:deepseek-flash:v:thinking" {
			t.Fatalf("MiniMax resolution = %q", got)
		}
	}
}

func TestModelIDCanonicalIdentityPrecedesNameAndExactValuePrecedesIdentity(t *testing.T) {
	choices := []SessionConfigChoice{
		{Value: "router/opaque", Name: "claude-sonnet-5-5"},
		{Value: "sonnet", Name: "Sonnet 5.5"},
	}
	if got := ModelID(choices, "claude-sonnet-5-5"); got != "claude-sonnet-5-5" {
		t.Fatalf("canonical identity = %q", got)
	}
	offer, ok := ModelCatalogResolve(choices, "claude-sonnet-5-5")
	if !ok || offer.Value != "sonnet" {
		t.Fatalf("canonical offer = %+v, %v", offer, ok)
	}

	synthetic := []SessionConfigChoice{
		{Value: "anthropic/sonnet[200k]", Name: "sonnet[200k]"},
		{Value: "sonnet[200k]", Name: "Sonnet 5.5 (200k context)"},
	}
	if got := ModelID(synthetic, "sonnet[200k]"); got != "claude-sonnet-5-5[200k]" {
		t.Fatalf("exact synthetic value = %q", got)
	}
	if got := ModelID(synthetic, "anthropic/sonnet[200k]"); got != "sonnet[200k]" {
		t.Fatalf("qualified synthetic value = %q", got)
	}
}

func TestMergeHarnessChoicesKeepsHarnessIdentitiesDistinct(t *testing.T) {
	claude := SessionConfigChoice{Value: "opus", Name: "Opus 5.5"}
	antigravity := SessionConfigChoice{Value: "claude-opus-5-5", Name: "Opus 5.5"}
	merged := MergeHarnessChoices([]HarnessCatalog{
		{Harness: HarnessKindClaude, Models: []SessionConfigChoice{claude}},
		{Harness: HarnessKindClaude, Models: []SessionConfigChoice{claude}},
		{Harness: HarnessKindAntigravity, Models: []SessionConfigChoice{antigravity}},
	})
	if len(merged) != 2 {
		t.Fatalf("merged = %+v", merged)
	}
	if merged[0].Harness != HarnessKindClaude || merged[0].Value != "opus" ||
		merged[1].Harness != HarnessKindAntigravity || merged[1].Value != "claude-opus-5-5" {
		t.Fatalf("merged = %+v", merged)
	}
	for _, option := range merged {
		if option.HarnessName != option.Harness.DisplayName() {
			t.Fatalf("harness name = %q for %q", option.HarnessName, option.Harness)
		}
	}
	encoded, err := json.Marshal(merged[0])
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["harness"] != "claude" || wire["harness_name"] != "Claude Code" || wire["value"] != "opus" {
		t.Fatalf("wire = %s", encoded)
	}
	if _, nested := wire["SessionConfigChoice"]; nested {
		t.Fatalf("model choice was not flattened: %s", encoded)
	}
}

func TestModelIDPrefersValueAndIdentityOverDisplayName(t *testing.T) {
	deepseek := SessionConfigChoice{Value: "deepseek-flash", Name: "deepseek-flash"}
	minimax := SessionConfigChoice{Value: "m:minimax:deepseek-flash:v:thinking", Name: "DeepSeek-Flash"}
	for _, choices := range [][]SessionConfigChoice{{deepseek, minimax}, {minimax, deepseek}} {
		if got := ModelID(choices, "deepseek-flash"); got != "deepseek-flash" {
			t.Fatalf("ModelID(%v, deepseek-flash) = %q", choices, got)
		}
	}

	canonical := SessionConfigChoice{Value: "global.m:minimax:deepseek-flash:v:thinking", Name: "Thinking"}
	displayCollision := SessionConfigChoice{Value: "unrelated-model", Name: "m:minimax:deepseek-flash:v:thinking"}
	for _, choices := range [][]SessionConfigChoice{{displayCollision, canonical}, {canonical, displayCollision}} {
		if got := ModelID(choices, "m:minimax:deepseek-flash:v:thinking"); got != "m:minimax:deepseek-flash:v:thinking" {
			t.Fatalf("canonical identity lookup = %q", got)
		}
	}

	thinking := SessionConfigChoice{Value: "m:minimax:deepseek-flash:v:thinking", Name: "M4"}
	if got := ModelID([]SessionConfigChoice{thinking}, "M4"); got != "m:minimax:deepseek-flash:v:thinking" {
		t.Fatalf("display-name lookup = %q", got)
	}
}
