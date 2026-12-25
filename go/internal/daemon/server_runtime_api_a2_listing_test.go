// The list_agents test of mj-daemon/src/server_runtime/api/tests.rs, which
// drives live_direct_children, live_agent_selection, agent_repo_urls and
// listed_agent_role of api.rs, as of Rust 1087a9799.

package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
		if spec.id == "child-2" {
			record.Project = listedAgentProject()
		}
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
	projection := wiretypes.RuntimeProjection{Records: state.Sessions, Subagents: state.Subagents}
	projection.Metadata.Config = core.NewSharedSnapshot(config)
	view := operationalView("child-1", readyViewOperational(t, "current-model"))
	view.Connected = true
	projection.Sessions.Insert("child-1", view)

	response := runListing(t, projection, core.SubagentToolActionListAgents{})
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
	if repos := field(1, "repos"); !jsonvalue.Equal(repos, []any{
		"https://github.com/Acme/app",
		"https://gitlab.example.com/acme/lib.git",
		"https://git.example.com/acme/tools.git",
	}) {
		t.Errorf("agent 1 repos = %#v", repos)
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

// listedAgentProject is an accepted project made from a local checkout
// whose origin is on GitHub, a second repository on another host, and a
// local checkout whose origin on another host carries a token in its query.
// The first records its GitHub repository only as its network source, with
// credentials, after an origin repair that left the identity naming the
// old repository (#2924).
func listedAgentProject() *core.ProjectBundleSnapshot {
	local, lib, tools := "/src/app", "https://ci:secret@gitlab.example.com/acme/lib.git", "/src/tools"
	return &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{
			{ID: "app", Local: &local, Destination: "app"},
			{ID: "lib", Github: &lib, Destination: "lib"},
			{ID: "tools", Local: &tools, Destination: "tools"},
		}},
		Identities: map[string]core.RepositoryIdentity{
			"app":   core.RepositoryIdentityGithub{Owner: "Acme", Repository: "old-app"},
			"lib":   core.RepositoryIdentityNetwork{URL: "https://gitlab.example.com/acme/lib.git"},
			"tools": core.RepositoryIdentityNetwork{URL: "https://git.example.com/acme/tools.git"},
		},
		NetworkSources: map[string]core.NetworkGitSource{
			"app":   {FetchURL: "https://x-access-token:secret@github.com/Acme/app.git"},
			"lib":   {FetchURL: lib},
			"tools": {FetchURL: "https://git.example.com/acme/tools.git?access_token=secret"},
		},
	}
}

// The listing's displayed profile and the stored turn selection can come
// from different reads: a profile switch plus a new turn after the
// projection was captured must not attribute the new profile's model and
// effort to the profile the entry displays.
func TestListAgentsChecksStoredSelectionAgainstTheDisplayedProfile(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := connection.Close(); err != nil {
			t.Errorf("close store connection: %v", err)
		}
	}()
	if _, err := connection.Exec(`UPDATE subagent_sessions
         SET record_json = json_set(record_json, '$.model', 'spawn-model', '$.effort', 'low')
         WHERE child_session_id = 'child-1'`); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 5)
	switched := apiParentRecord("child-1", "switched-profile")
	if err := store.SaveSession(&switched); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(`INSERT INTO session_turn_selections(session_id,command_id,profile,model,effort)
         VALUES ('child-1','switched-turn','switched-profile','other-model','high')`); err != nil {
		t.Fatal(err)
	}

	_, agents, _ := parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{}))
	listingWantIDs(t, agents, "child-1")
	for key, want := range map[string]any{
		"profile_id": "helper",
		"model":      "spawn-model",
		"effort":     "low",
	} {
		if got, _ := agents[0].Get(key); got != want {
			t.Errorf("child-1 %s = %#v, want %#v", key, got, want)
		}
	}
}

// listingWorkerChild stores one worker child of parent-1 with the given
// record state and target, its relation cloned from base.
func listingWorkerChild(t *testing.T, base core.SubagentRecord, id string, state core.SessionState, target string, tweak func(*core.SessionRecord)) {
	t.Helper()
	record := apiParentRecord(id, "profile")
	record.State = state
	record.TargetTemplateID = target
	if tweak != nil {
		tweak(&record)
	}
	relation := base
	relation.Kind = core.SubagentKindWorker
	relation.ChildSessionID = id
	relation.ParentSessionID = "parent-1"
	relation.RequestKey = "request-" + id
	relation.ProfileID = "profile"
	category := "straightforward"
	if err := store.RegisterSubagentWithStartup(&record, &relation, nil, nil, &category, false); err != nil {
		t.Fatal(err)
	}
}

// listingProjection is the store's records and sub-agents as a runtime
// projection at the given revision, as the daemon would publish them.
func listingProjection(t *testing.T, revision uint64) wiretypes.RuntimeProjection {
	t.Helper()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	projection := wiretypes.RuntimeProjection{Records: state.Sessions, Subagents: state.Subagents, Revision: revision}
	projection.Metadata.Config = core.NewSharedSnapshot(core.DefaultConfig())
	return projection
}

func parseListing(t *testing.T, response core.SubagentToolResult) (top jsonvalue.Object, agents []jsonvalue.Object, omitted jsonvalue.Object) {
	t.Helper()
	if response.IsError {
		t.Fatal(response.Message)
	}
	parsed, err := jsonvalue.Parse([]byte(response.Message))
	if err != nil {
		t.Fatal(err)
	}
	top, _ = parsed.(jsonvalue.Object)
	listed, _ := top.Get("agents")
	for _, entry := range listed.([]any) {
		agents = append(agents, entry.(jsonvalue.Object))
	}
	if raw, found := top.Get("omitted"); found {
		omitted = raw.(jsonvalue.Object)
	}
	return top, agents, omitted
}

func listingIDs(agents []jsonvalue.Object) []string {
	ids := make([]string, 0, len(agents))
	for _, agent := range agents {
		id, _ := agent.Get("child_session_id")
		ids = append(ids, id.(string))
	}
	return ids
}

func listingWantIDs(t *testing.T, agents []jsonvalue.Object, want ...string) {
	t.Helper()
	got := listingIDs(agents)
	if len(got) != len(want) {
		t.Fatalf("agents = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("agents = %v, want %v", got, want)
		}
	}
}

func listingOmitted(t *testing.T, omitted jsonvalue.Object, key string, want int64) {
	t.Helper()
	got, found := omitted.Get(key)
	if want == 0 {
		if found {
			t.Fatalf("omitted.%s = %#v, want absent", key, got)
		}
		return
	}
	if !found || got != want {
		t.Fatalf("omitted.%s = %#v (found %t), want %d", key, got, found, want)
	}
}

// parkingListingExports reports the given children mid-park, where the
// settled-park defaults of listingExports would say parked.
type parkingListingExports struct {
	listingExports
	parking map[string]bool
}

func (e parkingListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, closeRequested, found := e.listingExports.ChildParkSnapshot(id)
	if found && e.parking[id] {
		return record, core.ChildLifeParking, closeRequested, true
	}
	return record, life, closeRequested, found
}

func runListingWithExports(t *testing.T, action core.SubagentToolAction, exports ExportRuntime) core.SubagentToolResult {
	t.Helper()
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, exports)
	return backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{
		RequestID:   "list",
		CreatedAtMs: 0,
		Action:      action,
	}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
}

func TestListAgentsOmitsStoppedChildrenByDefault(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "stopped-1", core.SessionStateStopped, "podman", nil)
	listingWorkerChild(t, *base, "parked-1", core.SessionStateParked, "podman", nil)
	listingWorkerChild(t, *base, "parking-1", core.SessionStateParked, "podman", nil)
	projection := listingProjection(t, 41)
	exports := parkingListingExports{listingExports: listingExports{projection: projection}, parking: map[string]bool{"parking-1": true}}
	run := func(action core.SubagentToolActionListAgents) (jsonvalue.Object, []jsonvalue.Object, jsonvalue.Object) {
		t.Helper()
		return parseListing(t, runListingWithExports(t, action, exports))
	}

	// Parked children are listed by default, settled or parking;
	// only the stopped child is omitted and counted.
	top, agents, omitted := run(core.SubagentToolActionListAgents{})
	listingWantIDs(t, agents, "child-1", "parked-1", "parking-1")
	// Both parked children carry the flag; the running one does not.
	for index, wantParked := range []bool{false, true, true} {
		got, found := agents[index].Get("parked")
		if found != wantParked || (wantParked && got != true) {
			t.Fatalf("agents[%d] parked = %#v (found %t), want %t", index, got, found, wantParked)
		}
	}
	listingOmitted(t, omitted, "stopped", 1)
	listingOmitted(t, omitted, "filtered", 0)
	listingOmitted(t, omitted, "limit", 0)
	if _, found := omitted.Get("parked"); found {
		t.Fatalf("omitted still carries a parked member: %#v", omitted)
	}
	if got, _ := top.Get("projection_revision"); got != int64(41) {
		t.Fatalf("projection_revision = %#v, want 41", got)
	}
	if got, _ := top.Get("as_of_ms"); got == nil {
		t.Fatal("as_of_ms absent")
	}

	_, agents, omitted = run(core.SubagentToolActionListAgents{IncludeStopped: true})
	listingWantIDs(t, agents, "child-1", "stopped-1", "parked-1", "parking-1")
	listingOmitted(t, omitted, "stopped", 0)

	_, agents, omitted = run(core.SubagentToolActionListAgents{State: []string{"stopped"}})
	listingWantIDs(t, agents, "stopped-1")
	if got, _ := agents[0].Get("state"); got != "stopped" {
		t.Fatalf("stopped-1 state = %#v", got)
	}
	listingOmitted(t, omitted, "filtered", 3)
	listingOmitted(t, omitted, "stopped", 0)
}

func TestListAgentsFiltersByTargetAndLimitKeepsNewest(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	child := apiParentRecord("child-1", "helper")
	child.TargetTemplateID = "target-a"
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "child-b1", core.SessionStateRunning, "target-b", nil)
	listingWorkerChild(t, *base, "child-b2", core.SessionStateRunning, "target-b", nil)
	listingWorkerChild(t, *base, "stopped-a", core.SessionStateStopped, "target-b", nil)
	listingWorkerChild(t, *base, "stopped-b", core.SessionStateStopped, "target-b", nil)
	projection := listingProjection(t, 7)

	targetB := "target-b"
	_, agents, omitted := parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{Target: &targetB}))
	listingWantIDs(t, agents, "child-b1", "child-b2")
	listingOmitted(t, omitted, "filtered", 1)
	listingOmitted(t, omitted, "stopped", 2)

	two := 2
	_, agents, omitted = parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{Limit: &two}))
	listingWantIDs(t, agents, "child-b1", "child-b2")
	listingOmitted(t, omitted, "limit", 1)
	listingOmitted(t, omitted, "stopped", 2)

	one := 1
	_, agents, omitted = parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{State: []string{"stopped"}, Limit: &one}))
	listingWantIDs(t, agents, "stopped-b")
	listingOmitted(t, omitted, "limit", 1)
	listingOmitted(t, omitted, "filtered", 3)
}

// A hidden child's unreadable turn rows must not fail a listing that
// omits it, and must fail a listing that asks for it by state: the
// prefilter, not luck, is what keeps the turn, handback, and report
// reads away.
func TestListAgentsDoesNotReadOmittedChildrenFromTheStore(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "hidden-1", core.SessionStateStopped, "podman", nil)
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := connection.Close(); err != nil {
			t.Errorf("close store connection: %v", err)
		}
	}()
	if _, err := connection.Exec(`INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body)
         VALUES ('hidden-1','turn-1',1,'{}')`); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 3)

	_, agents, omitted := parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{}))
	listingWantIDs(t, agents, "child-1")
	listingOmitted(t, omitted, "stopped", 1)

	response := runListing(t, projection, core.SubagentToolActionListAgents{State: []string{"stopped"}})
	if !response.IsError {
		t.Fatalf("listing the corrupt child by state succeeded: %s", response.Message)
	}
}

func TestListAgentsReportsTitleWorktreeHeadActivityAndQueuedMessages(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "rich-1", core.SessionStateRunning, "podman", func(record *core.SessionRecord) {
		record.Title = "Audit the lockfile"
	})
	listingWorkerChild(t, *base, "plain-1", core.SessionStateRunning, "podman", nil)
	listingWorkerChild(t, *base, "borrowed-1", core.SessionStateRunning, "podman", nil)
	conversation := core.MaterializedSessionEmpty("rich-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	facts := observedWorkFixture()
	turn.WorkFacts = &facts
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	// The borrowed worker owns no checkout; its worker still observed
	// the directory it worked in (its owner's checkout) at turn end.
	borrowedConversation := core.MaterializedSessionEmpty("borrowed-1")
	borrowedConversation.AppliedEventOrdinal = 9
	borrowedConversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	borrowedTurn := finishedTurnOutcome("borrowed-task")
	borrowedFacts := observedWorkFixture()
	borrowedFacts.Worktree.Value.Directory = "/parent/owner/checkout/sub"
	borrowedTurn.WorkFacts = &borrowedFacts
	borrowedConversation.LastTurnOutcome = &borrowedTurn
	if err := store.SaveMaterializedSession(&borrowedConversation); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 97)
	view := operationalView("rich-1", readyViewOperational(t, "model-x"))
	view.Connected = true
	activity := int64(424242)
	materialized := core.NewSharedSnapshot(wiretypes.RuntimeMaterializedSession{
		LastActivityAtMs: &activity,
		QueuedPrompts:    []core.QueuedPrompt{{ID: "q1"}, {ID: "q2"}},
	})
	view.Materialized = &materialized
	projection.Sessions.Insert("rich-1", view)

	top, agents, _ := parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{}))
	listingWantIDs(t, agents, "child-1", "rich-1", "plain-1", "borrowed-1")
	rich := agents[1]
	if got, _ := rich.Get("title"); got != "Audit the lockfile" {
		t.Fatalf("rich-1 title = %#v", got)
	}
	worktree, _ := rich.Get("worktree")
	worktreeObject, ok := worktree.(jsonvalue.Object)
	if !ok {
		t.Fatalf("rich-1 worktree = %#v", worktree)
	}
	if got, _ := worktreeObject.Get("directory"); got != "/work/task" {
		t.Fatalf("rich-1 worktree.directory = %#v", got)
	}
	if got, _ := worktreeObject.Get("head"); got != "1a2b3c4d5e6f" {
		t.Fatalf("rich-1 worktree.head = %#v", got)
	}
	if got, _ := worktreeObject.Get("branch"); got != "task" {
		t.Fatalf("rich-1 worktree.branch = %#v", got)
	}
	if got, _ := worktreeObject.Get("observed_at_ms"); got != int64(facts.ObservedAtMs) {
		t.Fatalf("rich-1 worktree.observed_at_ms = %#v, want %d", got, facts.ObservedAtMs)
	}
	if _, found := rich.Get("head"); found {
		t.Fatalf("rich-1 still carries a separate head key: %#v", rich)
	}
	if got, _ := rich.Get("last_activity_at_ms"); got != int64(424242) {
		t.Fatalf("rich-1 last_activity_at_ms = %#v, want the projection watermark", got)
	}
	if got, _ := rich.Get("queued_messages"); got != int64(2) {
		t.Fatalf("rich-1 queued_messages = %#v, want 2", got)
	}
	plain := agents[2]
	if _, found := plain.Get("worktree"); found {
		t.Fatalf("plain-1 worktree present without an observed finish: %#v", plain)
	}
	if _, found := plain.Get("queued_messages"); found {
		t.Fatalf("plain-1 queued_messages present without a live session: %#v", plain)
	}
	if got, found := plain.Get("last_activity_at_ms"); !found || got != nil {
		t.Fatalf("plain-1 last_activity_at_ms = %#v (found %t), want explicit null", got, found)
	}
	// A borrowed worker owns no checkout: its entry's worktree comes
	// from the facts its own worker recorded in its owner's checkout.
	borrowedWorktree, _ := agents[3].Get("worktree")
	borrowedObject, ok := borrowedWorktree.(jsonvalue.Object)
	if !ok {
		t.Fatalf("borrowed-1 worktree = %#v", borrowedWorktree)
	}
	if got, _ := borrowedObject.Get("directory"); got != "/parent/owner/checkout/sub" {
		t.Fatalf("borrowed-1 worktree.directory = %#v, want the directory its worker observed", got)
	}
	if got, _ := borrowedObject.Get("head"); got != "1a2b3c4d5e6f" {
		t.Fatalf("borrowed-1 worktree.head = %#v", got)
	}
	if got, _ := borrowedObject.Get("branch"); got != "task" {
		t.Fatalf("borrowed-1 worktree.branch = %#v", got)
	}
	if got, _ := top.Get("projection_revision"); got != int64(97) {
		t.Fatalf("projection_revision = %#v, want 97", got)
	}
	if got, _ := top.Get("as_of_ms"); got == nil {
		t.Fatal("as_of_ms absent")
	}
}

func TestListAgentsRejectsAnUnknownStateAndALimitBelowOne(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	projection := listingProjection(t, 1)
	response := runListing(t, projection, core.SubagentToolActionListAgents{State: []string{"bogus"}})
	if !response.IsError || !strings.Contains(response.Message, "bogus") || !strings.Contains(response.Message, "stopped") {
		t.Fatalf("unknown state answered: %+v", response)
	}
	zero := 0
	response = runListing(t, projection, core.SubagentToolActionListAgents{Limit: &zero})
	if !response.IsError || !strings.Contains(response.Message, "limit") {
		t.Fatalf("zero limit answered: %+v", response)
	}
}

// flippingListingExports answers the first lifecycle read for a child
// as a parked child with a close requested, and every later read as
// the same child stopped with the close cleared: a close that
// finished between the listing's visibility read and its progress
// load. A listing that re-reads lifecycle state pairs facts that
// never coexisted (the parked record with the cleared close intent,
// reported as preparing or completed).
type flippingListingExports struct {
	listingExports
	parkCalls atomic.Int32
}

func (e *flippingListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, _, found := e.listingExports.ChildParkSnapshot(id)
	if !found {
		return record, life, false, found
	}
	if e.parkCalls.Add(1) == 1 {
		// The first observation: parked, with a close requested
		// already registered in the same snapshot.
		return record, life, true, true
	}
	record.State = core.SessionStateStopped
	return record, core.ChildLifeOther, false, true
}

// CloseIsRequested disagrees with the first snapshot on purpose: it
// always reports no close requested, so a listing that consulted it
// separately would compute preparing where the snapshot's own close
// intent computes stopping.
func (e *flippingListingExports) CloseIsRequested(string) bool {
	return false
}

func TestListAgentsUsesOneLifecycleObservationForVisibilityAndState(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	child := apiParentRecord("child-1", "helper")
	child.State = core.SessionStateParked
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 11)
	run := func(action core.SubagentToolActionListAgents) (jsonvalue.Object, []jsonvalue.Object, jsonvalue.Object) {
		t.Helper()
		exports := &flippingListingExports{listingExports: listingExports{projection: projection}}
		return parseListing(t, runListingWithExports(t, action, exports))
	}

	// The one observation (parked record, close requested) computes
	// stopping, so the stopping filter finds the child...
	_, agents, _ := run(core.SubagentToolActionListAgents{State: []string{"stopping"}})
	listingWantIDs(t, agents, "child-1")
	if got, _ := agents[0].Get("state"); got != "stopping" {
		t.Fatalf("child-1 state = %#v, want stopping from the single observation", got)
	}
	// The same observation closes the child, so it is not parked:
	// the entry must not pair stopping with parked true.
	if got, found := agents[0].Get("parked"); found {
		t.Fatalf("child-1 parked = %#v with a close requested, want absent", got)
	}
	// ...and the stopped filter misses it: the stopped record and
	// cleared close intent a later read would see are not this
	// listing's facts.
	_, agents, omitted := run(core.SubagentToolActionListAgents{State: []string{"stopped"}})
	listingWantIDs(t, agents)
	listingOmitted(t, omitted, "filtered", 1)
	// The default listing shows the same child with the same
	// observation's stopping state.
	_, agents, _ = run(core.SubagentToolActionListAgents{})
	listingWantIDs(t, agents, "child-1")
	if got, _ := agents[0].Get("state"); got != "stopping" {
		t.Fatalf("default child-1 state = %#v, want stopping from the single observation", got)
	}
}

func TestListAgentsFindsHiddenChildrenByIdentity(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "stopped-1", core.SessionStateStopped, "podman", nil)
	listingWorkerChild(t, *base, "parked-1", core.SessionStateParked, "podman", nil)
	listingWorkerChild(t, *base, "deadbeef0001", core.SessionStateStopped, "podman", nil)
	projection := listingProjection(t, 13)
	run := func(action core.SubagentToolActionListAgents) ([]jsonvalue.Object, jsonvalue.Object) {
		t.Helper()
		_, agents, omitted := parseListing(t, runListing(t, projection, action))
		return agents, omitted
	}
	text := func(value string) *string { return &value }

	// An exact child id finds a stopped child the default listing hides.
	agents, omitted := run(core.SubagentToolActionListAgents{ChildSessionID: text("stopped-1")})
	listingWantIDs(t, agents, "stopped-1")
	listingOmitted(t, omitted, "filtered", 3)
	listingOmitted(t, omitted, "stopped", 0)

	// A hexadecimal prefix (any case) finds it the same way.
	agents, _ = run(core.SubagentToolActionListAgents{ChildSessionID: text("DEADBEEF")})
	listingWantIDs(t, agents, "deadbeef0001")

	// A spawn request id selects exactly its child.
	agents, _ = run(core.SubagentToolActionListAgents{SpawnRequestID: text("request-parked-1")})
	listingWantIDs(t, agents, "parked-1")

	// Identity lookups stand alone: combining one with another
	// identity parameter or with a listing filter is refused.
	one := 1
	for _, action := range []core.SubagentToolActionListAgents{
		{ChildSessionID: text("stopped-1"), State: []string{"running"}},
		{SpawnRequestID: text("request-stopped-1"), Target: text("other-target")},
		{ChildSessionID: text("stopped-1"), SpawnRequestID: text("request-stopped-1")},
		{ChildSessionID: text("stopped-1"), Limit: &one},
		{SpawnRequestID: text("request-stopped-1"), IncludeStopped: true},
	} {
		response := runListing(t, projection, action)
		if !response.IsError || !strings.Contains(response.Message, "cannot be combined") {
			t.Fatalf("combined identity lookup %+v answered: %+v", action, response)
		}
	}

	// An unknown child id is refused the way close refuses it.
	response := runListing(t, projection, core.SubagentToolActionListAgents{ChildSessionID: text("no-such-child")})
	if !response.IsError || !strings.Contains(response.Message, "does not exist or was destroyed") {
		t.Fatalf("unknown child id answered: %+v", response)
	}
}

// The default hiding skips only the cases SubagentStatusFor answers
// stopped without reading the child (missing or cleanly stopped
// record). A stopped record retaining its error is a failed resume:
// it is read, computes error from its failed startup, and stays
// listed. A destroyed child is read too and computes stopped, so
// the post-computation hiding counts it without showing it.
func TestListAgentsShowsAFailedResumeByDefault(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "clean-stopped-1", core.SessionStateStopped, "podman", nil)
	failure := "resume failed: the target is gone"
	listingWorkerChild(t, *base, "failed-resume-1", core.SessionStateStopped, "podman", func(record *core.SessionRecord) {
		record.LastError = &failure
	})
	listingWorkerChild(t, *base, "destroyed-1", core.SessionStateDestroyedWithDataLoss, "podman", nil)
	groupID := "failed-resume-group"
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
		SessionID: "failed-resume-1", CommandID: "failed-resume-cmd", StepJSON: "{}", GroupID: &groupID,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetStartupDeliveryPhase("failed-resume-cmd", "failed", &failure); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 17)
	run := func(action core.SubagentToolActionListAgents) (jsonvalue.Object, []jsonvalue.Object, jsonvalue.Object) {
		t.Helper()
		return parseListing(t, runListing(t, projection, action))
	}

	_, agents, omitted := run(core.SubagentToolActionListAgents{})
	listingWantIDs(t, agents, "child-1", "failed-resume-1")
	if got, _ := agents[1].Get("state"); got != "error" {
		t.Fatalf("failed-resume-1 state = %#v, want error", got)
	}
	listingOmitted(t, omitted, "stopped", 2)

	// The newest child, destroyed-1, passes the cheap pre-read skip and
	// is hidden only once its status computes stopped. The limit counts
	// visible entries, so it cannot take the one slot and leave the
	// listing empty.
	one := 1
	_, agents, omitted = run(core.SubagentToolActionListAgents{Limit: &one})
	listingWantIDs(t, agents, "failed-resume-1")
	listingOmitted(t, omitted, "stopped", 2)
	listingOmitted(t, omitted, "limit", 1)

	_, agents, omitted = run(core.SubagentToolActionListAgents{IncludeStopped: true})
	listingWantIDs(t, agents, "child-1", "clean-stopped-1", "failed-resume-1", "destroyed-1")
	if got, _ := agents[3].Get("state"); got != "stopped" {
		t.Fatalf("destroyed-1 state = %#v, want stopped", got)
	}
	if got, _ := agents[2].Get("state"); got != "error" {
		t.Fatalf("failed-resume-1 state = %#v, want error", got)
	}
	listingOmitted(t, omitted, "stopped", 0)
}

// parkedFlagListingExports reports the given children mid-park and
// the given children with a close requested, over listingExports'
// settled defaults.
type parkedFlagListingExports struct {
	listingExports
	parking map[string]bool
	closing map[string]bool
}

func (e parkedFlagListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, closeRequested, found := e.listingExports.ChildParkSnapshot(id)
	if !found {
		return record, life, closeRequested, found
	}
	if e.parking[id] {
		life = core.ChildLifeParking
	}
	if e.closing[id] {
		closeRequested = true
	}
	return record, life, closeRequested, true
}

// The parked flag follows the observed record, not the life: a
// child still parking (record running) is not parked yet, and a
// parked child whose close is requested is stopping, not parked.
func TestListAgentsParkedFlagFollowsTheObservedRecord(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "settled-1", core.SessionStateParked, "podman", nil)
	listingWorkerChild(t, *base, "parking-1", core.SessionStateRunning, "podman", nil)
	listingWorkerChild(t, *base, "closing-1", core.SessionStateParked, "podman", nil)
	projection := listingProjection(t, 19)
	exports := parkedFlagListingExports{
		listingExports: listingExports{projection: projection},
		parking:        map[string]bool{"parking-1": true},
		closing:        map[string]bool{"closing-1": true},
	}
	_, agents, _ := parseListing(t, runListingWithExports(t, core.SubagentToolActionListAgents{}, exports))
	listingWantIDs(t, agents, "child-1", "settled-1", "parking-1", "closing-1")
	parked := func(index int) (any, bool) {
		got, found := agents[index].Get("parked")
		return got, found
	}
	if got, found := parked(1); !found || got != true {
		t.Fatalf("settled-1 parked = %#v (found %t), want true", got, found)
	}
	if got, found := parked(2); found {
		t.Fatalf("parking-1 parked = %#v, want absent while its record runs", got)
	}
	if got, found := parked(3); found {
		t.Fatalf("closing-1 parked = %#v, want absent with a close requested", got)
	}
	if got, _ := agents[3].Get("state"); got != "stopping" {
		t.Fatalf("closing-1 state = %#v, want stopping", got)
	}
}

// A child_session_id prefix resolves the way close resolves it: a
// unique hexadecimal prefix of at least eight characters among the
// parent's children selects that child, an ambiguous prefix is
// refused naming the matches, and a too-short non-exact prefix is
// refused as too short.
func TestListAgentsChildSessionIDPrefixResolution(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "abcd1234aaaa", core.SessionStateStopped, "podman", nil)
	listingWorkerChild(t, *base, "abcd1234bbbb", core.SessionStateParked, "podman", nil)
	projection := listingProjection(t, 23)
	run := func(action core.SubagentToolActionListAgents) core.SubagentToolResult {
		t.Helper()
		return runListing(t, projection, action)
	}
	text := func(value string) *string { return &value }

	response := run(core.SubagentToolActionListAgents{ChildSessionID: text("abcd1234")})
	if !response.IsError || !strings.Contains(response.Message, "ambiguous") ||
		!strings.Contains(response.Message, "abcd1234aaaa") || !strings.Contains(response.Message, "abcd1234bbbb") {
		t.Fatalf("ambiguous prefix answered: %+v", response)
	}
	response = run(core.SubagentToolActionListAgents{ChildSessionID: text("abcd123")})
	if !response.IsError || !strings.Contains(response.Message, "at least 8") {
		t.Fatalf("too-short prefix answered: %+v", response)
	}

	_, agents, _ := parseListing(t, run(core.SubagentToolActionListAgents{ChildSessionID: text("abcd1234a")}))
	listingWantIDs(t, agents, "abcd1234aaaa")
	_, agents, _ = parseListing(t, run(core.SubagentToolActionListAgents{ChildSessionID: text("ABCD1234B")}))
	listingWantIDs(t, agents, "abcd1234bbbb")
}

// A top-level session sharing the prefix is not a match for a
// list_agents child lookup: the prefix resolves to the parent's
// only matching child, an exact peer id is refused as unknown,
// and ambiguity among children names only children.
func TestListAgentsChildPrefixIgnoresTopLevelPeers(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "beef5678aaaa", core.SessionStateParked, "podman", nil)
	peer := apiParentRecord("beef5678bbbb", "profile")
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 29)
	run := func(action core.SubagentToolActionListAgents) core.SubagentToolResult {
		t.Helper()
		return runListing(t, projection, action)
	}
	text := func(value string) *string { return &value }

	_, agents, _ := parseListing(t, run(core.SubagentToolActionListAgents{ChildSessionID: text("beef5678")}))
	listingWantIDs(t, agents, "beef5678aaaa")

	response := run(core.SubagentToolActionListAgents{ChildSessionID: text("beef5678bbbb")})
	if !response.IsError || !strings.Contains(response.Message, "does not exist or was destroyed") {
		t.Fatalf("exact peer id answered: %+v", response)
	}

	listingWorkerChild(t, *base, "beef5678aa99", core.SessionStateRunning, "podman", nil)
	response = run(core.SubagentToolActionListAgents{ChildSessionID: text("beef5678")})
	if !response.IsError || !strings.Contains(response.Message, "ambiguous") ||
		!strings.Contains(response.Message, "beef5678aaaa") || !strings.Contains(response.Message, "beef5678aa99") ||
		strings.Contains(response.Message, "beef5678bbbb") {
		t.Fatalf("prefix ambiguous among children answered: %+v", response)
	}
}

// wakeErrorListingExports clears LastError in the lifecycle
// observation: the observation is the listing's fact, while the
// store record LoadChildProgressSnapshots loads still carries it.
type wakeErrorListingExports struct {
	listingExports
}

func (e wakeErrorListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, closeRequested, found := e.listingExports.ChildParkSnapshot(id)
	record.LastError = nil
	return record, life, closeRequested, found
}

// The wake error comes from the captured observation's record: a
// child whose store record is parked with an error but whose
// observation is parked without one is not failed, and its
// completed last turn still reports completed.
func TestListAgentsWakeErrorFollowsTheObservedRecord(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	wakeFailure := "wake failed: the target is gone"
	listingWorkerChild(t, *base, "wake-1", core.SessionStateParked, "podman", func(record *core.SessionRecord) {
		record.LastError = &wakeFailure
	})
	conversation := core.MaterializedSessionEmpty("wake-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordSubagentHandback("wake-1", &core.SubagentHandback{CommandID: "task", Message: "done", RecordedAtMs: 2}); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 31)
	exports := wakeErrorListingExports{listingExports: listingExports{projection: projection}}
	run := func(action core.SubagentToolActionListAgents) core.SubagentToolResult {
		t.Helper()
		return runListingWithExports(t, action, exports)
	}

	_, agents, _ := parseListing(t, run(core.SubagentToolActionListAgents{}))
	listingWantIDs(t, agents, "child-1", "wake-1")
	if got, _ := agents[1].Get("state"); got != "completed" {
		t.Fatalf("wake-1 state = %#v, want completed from the observed record", got)
	}
	_, agents, _ = parseListing(t, run(core.SubagentToolActionListAgents{State: []string{"completed"}}))
	listingWantIDs(t, agents, "wake-1")
	_, agents, _ = parseListing(t, run(core.SubagentToolActionListAgents{State: []string{"failed"}}))
	listingWantIDs(t, agents)
}

// switchedProfileListingExports reports a newer profile and target
// in the lifecycle observation than the projection record holds: a
// profile switch landed between the projection and the
// observation, so only one snapshot may describe the entry.
type switchedProfileListingExports struct {
	listingExports
}

func (e switchedProfileListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, closeRequested, found := e.listingExports.ChildParkSnapshot(id)
	record.LastProfile = "profile-b"
	record.TargetTemplateID = "target-b"
	return record, life, closeRequested, found
}

// Identity and display facts follow the projection record while
// lifecycle facts follow the observation: the switched child shows
// profile A's id, model, effort and target under its observed
// parked, completed state, and the target filter follows the
// displayed target.
func TestListAgentsDisplayFactsFollowTheProjectionRecord(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "switch-1", core.SessionStateParked, "podman", func(record *core.SessionRecord) {
		record.LastProfile = "profile-a"
	})
	conversation := core.MaterializedSessionEmpty("switch-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordSubagentHandback("switch-1", &core.SubagentHandback{CommandID: "task", Message: "done", RecordedAtMs: 2}); err != nil {
		t.Fatal(err)
	}
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := connection.Close(); err != nil {
			t.Errorf("close store connection: %v", err)
		}
	}()
	if _, err := connection.Exec(`INSERT INTO session_turn_selections(session_id,command_id,profile,model,effort)
         VALUES ('switch-1','task','profile-a','model-a','high')`); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 37)
	view := operationalView("switch-1", readyViewOperational(t, "model-a"))
	view.Connected = true
	projection.Sessions.Insert("switch-1", view)
	exports := switchedProfileListingExports{listingExports: listingExports{projection: projection}}
	run := func(action core.SubagentToolActionListAgents) core.SubagentToolResult {
		t.Helper()
		return runListingWithExports(t, action, exports)
	}

	_, agents, _ := parseListing(t, run(core.SubagentToolActionListAgents{}))
	listingWantIDs(t, agents, "child-1", "switch-1")
	switched := agents[1]
	if got, _ := switched.Get("profile_id"); got != "profile-a" {
		t.Fatalf("switch-1 profile_id = %#v, want profile-a from the projection record", got)
	}
	if got, _ := switched.Get("model"); got != "model-a" {
		t.Fatalf("switch-1 model = %#v, want model-a", got)
	}
	if got, _ := switched.Get("effort"); got != "high" {
		t.Fatalf("switch-1 effort = %#v, want high", got)
	}
	if got, _ := switched.Get("target"); got != "podman" {
		t.Fatalf("switch-1 target = %#v, want podman from the projection record", got)
	}
	if got, found := switched.Get("parked"); !found || got != true {
		t.Fatalf("switch-1 parked = %#v (found %t), want true from the observation", got, found)
	}
	if got, _ := switched.Get("state"); got != "completed" {
		t.Fatalf("switch-1 state = %#v, want completed from the observation", got)
	}

	podman := "podman"
	_, agents, _ = parseListing(t, run(core.SubagentToolActionListAgents{Target: &podman}))
	listingWantIDs(t, agents, "child-1", "switch-1")
	targetB := "target-b"
	_, agents, _ = parseListing(t, run(core.SubagentToolActionListAgents{Target: &targetB}))
	listingWantIDs(t, agents)
}

func queueEc2ChildResume(t *testing.T) core.SessionRecord {
	t.Helper()
	storeParentAndChild(t, "child-1")
	child := apiParentRecord("child-1", "helper")
	child.State = core.SessionStateError
	child.SetLastFailure("", "Spot interruption")
	if err := store.SaveLifecycleSession(&child); err != nil {
		t.Fatal(err)
	}
	r := core.Ec2HostReplacementRecord{
		TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing,
		StartedAt: child.UpdatedAt, UpdatedAt: child.UpdatedAt,
		SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: child.ID, ExpectedUpdatedAt: child.UpdatedAt}},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(r); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return child
}

func TestListAgentsPendingEc2AutoResume(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	child := queueEc2ChildResume(t)
	projection := listingProjection(t, 17)
	check := func(pending bool, guidance string) {
		t.Helper()
		_, agents, _ := parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{}))
		listingWantIDs(t, agents, child.ID)
		agent := agents[0]
		if got, found := agent.Get("auto_resume_pending"); found != pending || (found && got != true) {
			t.Fatalf("pending=%t: %#v", pending, agent)
		}
		for key, want := range map[string]string{"state": "error", "error": *child.LastError, "next_action": guidance} {
			if got, _ := agent.Get(key); got != want {
				t.Errorf("%s = %v, want %s", key, got, want)
			}
		}
	}
	check(true, core.PendingEc2AutoResumeGuidance)
	if _, ok, err := store.UpdateEc2HostReplacementCAS("host", "replacement", core.Ec2ReplacementPhaseFencing, func(r *core.Ec2HostReplacementRecord) error {
		r.ResumedSessions = map[string]string{child.ID: "failed"}
		return nil
	}); err != nil || !ok {
		t.Fatalf("settle: %v %v", ok, err)
	}
	check(false, core.FailedChildCloseGuidance)
}

func TestSendMessageAndParentMailboxPendingEc2AutoResume(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	child := queueEc2ChildResume(t)
	exports := newParkingTestExports(child.State, nil, true)
	exports.records[child.ID] = child
	backend, _ := parkedScriptedBackend(exports, child.ID)
	request := core.SubagentToolRequest{RequestID: "message", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: child.ID, Message: "hello"}}
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !answer.IsError || !strings.Contains(answer.Message, core.PendingEc2AutoResumeGuidance) || strings.Contains(answer.Message, core.FailedChildCloseGuidance) {
		t.Fatalf("send_message: %s", answer.Message)
	}
	// An unarchived error holds the message for resume. Archiving makes
	// the same recipient refuse delivery while the replacement is queued.
	if err := store.SetSessionArchived(child.ID, true); err != nil {
		t.Fatal(err)
	}
	event := core.MailboxEvent{Key: "queued", Body: core.MailboxEventBodyParentMessage{}}
	machine := core.DeliveryRecover(child.ID, []core.DeliveryRow{{Key: event.Key}})
	core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "attempt"})
	result, err := deliverMailboxEventWithMachine(t.Context(), exports, nil, child.ID, event, true, &machine, struct{ V0, V1 string }{store.MailboxCommandID(event.Key), "attempt"})
	refusal, ok := result.(sweepDeliveryClosed)
	if err != nil || !ok || refusal.reason != *child.LastError+". "+core.PendingEc2AutoResumeGuidance {
		t.Fatalf("parent mailbox: %#v, %v", result, err)
	}
}

type fencedListingExports struct {
	listingExports
	fenced core.SessionRecord
}

func (e fencedListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	if id != e.fenced.ID {
		return e.listingExports.ChildParkSnapshot(id)
	}
	record, life := childParkView(e.fenced, false, false)
	return record, life, false, true
}

func TestListAgentsPendingEc2AutoResumeAfterProjection(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	child := queueEc2ChildResume(t)
	// The projection still shows the running child when the controller
	// observes the newer version fenced for replacement.
	projection := listingProjection(t, 17)
	before := apiParentRecord(child.ID, child.LastProfile)
	before.UpdatedAt = before.CreatedAt
	projection.Records.Insert(child.ID, before)
	exports := fencedListingExports{listingExports: listingExports{projection: projection}, fenced: child}
	_, agents, _ := parseListing(t, runListingWithExports(t, core.SubagentToolActionListAgents{}, exports))
	listingWantIDs(t, agents, child.ID)
	for key, want := range map[string]any{"state": "error", "auto_resume_pending": true, "next_action": core.PendingEc2AutoResumeGuidance} {
		if got, _ := agents[0].Get(key); got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
}
