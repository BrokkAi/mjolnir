// Port of the tests in mj-core/src/state/session_configuration.rs.

package core

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
)

func TestLegacyConfigurationJSONKeepsItsShapeAndSeparatesOwners(t *testing.T) {
	var goal GoalState
	if err := json.Unmarshal([]byte(`{
		"known": true,
		"capability": {"version": 1, "controlMethod": "_session/goal", "actions": ["pause", "resume", "clear"]},
		"snapshot": {"objective": "finish", "status": "paused", "tokensUsed": 42, "tokenBudget": 1000},
		"execution": {"version": 1, "status": "idle"}
	}`), &goal); err != nil {
		t.Fatal(err)
	}
	encodedGoal, err := json.Marshal(goal)
	if err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []string{
		`{}`,
		`{"model": "astra", "adapter_extension": {"enabled": true}}`,
		`{"model": "astra", "mj_goal_state": ` + string(encodedGoal) + `}`,
	} {
		var configuration SessionConfiguration
		if err := json.Unmarshal([]byte(legacy), &configuration); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(configuration)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := jsonvalue.Parse([]byte(legacy))
		got, err := jsonvalue.Parse(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if !draftValueEqual(got, want) {
			t.Fatalf("round trip of %s gave %s", legacy, encoded)
		}
		if _, ok := configuration.Values[ProjectionKey]; ok {
			t.Fatal("goal state leaked into the values")
		}
		_, hasGoal := want.(jsonvalue.Object).Get("mj_goal_state")
		if (configuration.Goal != nil) != hasGoal {
			t.Fatalf("goal presence = %v, want %v", configuration.Goal != nil, hasGoal)
		}
		var legacyReader map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &legacyReader); err != nil {
			t.Fatal(err)
		}
		reencoded, err := json.Marshal(legacyReader)
		if err != nil {
			t.Fatal(err)
		}
		reparsed, _ := jsonvalue.Parse(reencoded)
		if !draftValueEqual(reparsed, want) {
			t.Fatalf("legacy reader of %s gave %s", legacy, reencoded)
		}
	}
}

func TestModelIdentityProjection(t *testing.T) {
	options := []schema.SessionConfigOption{surfaceSelect("model", "Model", "opus", surfaceChoice("opus", "Opus 5.5"), surfaceChoice("other", "opus"))}
	identity := ModelIdentityFromConfigOptions(options, nil)
	if identity == nil || identity.Value != "opus" || identity.Identity != "claude-opus-5-5" {
		t.Fatalf("identity = %+v", identity)
	}
	name := "Opus 5.5"
	if got := ModelIdentityFromConfigOptions(options, &name); got != nil {
		t.Fatalf("matched display name: %+v", got)
	}
	configuration := SessionConfiguration{Goal: &GoalState{Known: true}, ModelIdentity: identity, Values: map[string]any{"model": "opus"}}
	data, err := json.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	var restored SessionConfiguration
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Goal == nil || restored.ModelIdentity == nil || *restored.ModelIdentity != *identity {
		t.Fatalf("restored = %+v", restored)
	}
	if _, ok := restored.Values[ModelIdentityProjectionKey]; ok {
		t.Fatal("identity leaked into values")
	}
	if got := restored.ResolvedModelIdentity(" opus "); got == nil || *got != identity.Identity {
		t.Fatalf("resolved = %v", got)
	}
	if restored.ResolvedModelIdentity("sonnet") != nil {
		t.Fatal("resolved a different selector")
	}
}

func TestCustomModelIdentityOptionID(t *testing.T) {
	var options []schema.SessionConfigOption
	if err := json.Unmarshal([]byte(`[{"id":"llm_model","name":"Model","category":"model","type":"select","currentValue":"opus","options":[{"value":"opus","name":"Opus 5.5"}]}]`), &options); err != nil {
		t.Fatal(err)
	}
	identity := ModelIdentityFromConfigOptions(options, nil)
	if identity == nil || identity.OptionID != "llm_model" || identity.Identity != "claude-opus-5-5" {
		t.Fatalf("identity: %+v", identity)
	}
	unknown := "missing"
	unresolved := ModelIdentityFromConfigOptions(options, &unknown)
	if unresolved == nil || unresolved.OptionID != "llm_model" || unresolved.Identity != "" {
		t.Fatalf("unresolved: %+v", unresolved)
	}
	configuration := SessionConfiguration{ModelIdentity: identity, Values: map[string]any{"model": "opus"}}
	encoded, err := json.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	var restored SessionConfiguration
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.ModelIdentity == nil || *restored.ModelIdentity != *identity {
		t.Fatalf("restored: %+v", restored.ModelIdentity)
	}
}
