// The list_agents test of mj-daemon/src/server_runtime/api/tests.rs, which
// drives live_direct_children, live_agent_selection, agent_repo_urls and
// listed_agent_role of api.rs, as of Rust 1087a9799.

package daemon

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// readyViewOperational is the operational state of `ready_view`: a ready
// harness whose one model option currently selects `model`.
func readyViewOperational(t *testing.T, model string) core.RelayOperationalState {
	t.Helper()
	var option acpschema.SessionConfigOption
	encoded, err := json.Marshal(map[string]any{
		"id":           "model",
		"name":         "Model",
		"category":     "model",
		"type":         "select",
		"currentValue": model,
		"options":      []map[string]string{{"value": model, "name": model}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &option); err != nil {
		t.Fatalf("the fixture describes a select the schema accepts: %v", err)
	}
	operational := runtimeTestOperational("session-1")
	nativeSession := "native-1"
	operational.NativeSessionID = &nativeSession
	ready := true
	operational.ACPReady = &ready
	operational.ConfigOptions = []acpschema.SessionConfigOption{option}
	operational.Config = map[string]string{}
	return operational
}

func TestListAgentsUsesCurrentSessionDetailsAndCountsOnlyLiveDirectChildren(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	original, err := store.LoadSubagent("child-1")
	if err != nil || original == nil {
		t.Fatalf("load child-1: %v, %v", original, err)
	}
	child := apiParentRecord("child-1", "new-profile")
	child.TargetTemplateID = "ec2-builder"
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id           string
		parent       string
		state        core.SessionState
		category     string
		orchestrator bool
	}{
		{"child-2", "parent-1", core.SessionStateRunning, "subtle", false},
		{"child-3", "parent-1", core.SessionStateRunning, "supervisor", true},
		{"oracle", "parent-1", core.SessionStateStopped, "oracle", false},
		{"reviewer", "parent-1", core.SessionStateStopped, "reviewer", false},
		{"grandchild-1", "child-3", core.SessionStateRunning, "straightforward", false},
		{"grandchild-2", "child-3", core.SessionStateParked, "straightforward", false},
	} {
		record := apiParentRecord(spec.id, "profile")
		record.State = spec.state
		relation := *original
		switch spec.category {
		case "oracle":
			relation.Kind = core.SubagentKindOracle
		case "reviewer":
			relation.Kind = core.SubagentKindReviewer
		default:
			relation.Kind = core.SubagentKindWorker
		}
		relation.ChildSessionID = spec.id
		relation.ParentSessionID = spec.parent
		relation.RequestKey = spec.id
		relation.ProfileID = "profile"
		spawnModel, low := "spawn-model", "low"
		relation.Model = &spawnModel
		relation.Effort = &low
		relation.Orchestrator = spec.orchestrator
		category := spec.category
		if err := store.RegisterSubagentWithStartup(&record, &relation, nil, nil, &category, false); err != nil {
			t.Fatal(err)
		}
	}
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, statement := range []string{
		`UPDATE subagent_sessions SET record_json = json_set(record_json, '$.model', 'spawn-model', '$.effort', 'low')
         WHERE child_session_id = 'child-1'`,
		`INSERT INTO session_turn_selections(session_id,command_id,profile,model,effort)
         VALUES ('child-1','earlier','helper','first-model','medium'),
                ('child-1','latest','new-profile','turn-model','high')`,
	} {
		if _, err := connection.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	var bundle core.ProjectBundle
	if err := json.Unmarshal([]byte(`{"primary_repo":"hel","repositories":[{"id":"hel","github":"BrokkAi/mjolnir","destination":"hel"}]}`), &bundle); err != nil {
		t.Fatal(err)
	}
	config.Bundles["hel"] = bundle
	projection := client.RuntimeProjection{Records: state.Sessions, Subagents: state.Subagents}
	projection.Metadata.Config = core.NewSharedSnapshot(config)
	view := operationalView("child-1", readyViewOperational(t, "current-model"))
	view.Connected = true
	projection.Sessions.Insert("child-1", view)

	// The listing reads the parent's queue through subagent_input.rs; the
	// test skips while that function is a stub.
	var response core.SubagentToolResult
	skipWhenUnported(t, func() {
		response = runListing(t, projection, core.SubagentToolActionListAgents{})
	})
	if response.IsError {
		t.Fatal(response.Message)
	}
	parsed, err := jsonvalue.Parse([]byte(response.Message))
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := parsed.(jsonvalue.Object).Get("agents")
	agents, ok := listed.([]any)
	if !ok || len(agents) != 3 {
		t.Fatalf("agents = %#v", listed)
	}
	agent := func(index int) jsonvalue.Object { return agents[index].(jsonvalue.Object) }
	field := func(index int, key string) any {
		value, _ := agent(index).Get(key)
		return value
	}
	current := agent(0)
	if _, found := current.Get("message_deliveries"); found {
		t.Errorf("agent 0 message_deliveries = %#v, want absent without a history", field(0, "message_deliveries"))
	}
	if _, found := current.Get("input_deliveries"); found {
		t.Errorf("agent 0 input_deliveries = %#v, want absent without a history", field(0, "input_deliveries"))
	}
	for key, want := range map[string]any{
		"child_session_id": "child-1",
		"task_name":        "audit deps",
		"role":             "straightforward",
		"target":           "ec2-builder",
		"profile_id":       "new-profile",
		"model":            "current-model",
		"effort":           "high",
		"active_children":  int64(0),
	} {
		if got, _ := current.Get(key); got != want {
			t.Errorf("agent 0 %s = %#v, want %#v", key, got, want)
		}
	}
	repos, _ := current.Get("repos")
	if !jsonvalue.Equal(repos, []any{"https://github.com/BrokkAi/mjolnir"}) {
		t.Errorf("agent 0 repos = %#v", repos)
	}
	for _, want := range []struct {
		index  int
		key    string
		expect any
	}{
		{1, "role", "subtle"},
		{1, "model", "spawn-model"},
		{1, "effort", "low"},
		{2, "role", "orchestrator"},
		{2, "active_children", int64(1)},
	} {
		if got := field(want.index, want.key); got != want.expect {
			t.Errorf("agent %d %s = %#v, want %#v", want.index, want.key, got, want.expect)
		}
	}
}
