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

func TestListAgentsOmitsStoppedAndSettledParkedChildrenByDefault(t *testing.T) {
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
	listingWorkerChild(t, *base, "parked-msg", core.SessionStateParked, "podman", nil)
	listingWorkerChild(t, *base, "parking-1", core.SessionStateParked, "podman", nil)
	event := core.MailboxEvent{Key: "subagent-message-req-parked-msg", Source: "parent", Wake: true, CreatedAtMs: 123, Body: core.MailboxEventBodyParentMessage{Text: "wake up"}}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, "parked-msg", string(data), true, false); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 41)
	exports := parkingListingExports{listingExports: listingExports{projection: projection}, parking: map[string]bool{"parking-1": true}}
	run := func(action core.SubagentToolActionListAgents) (jsonvalue.Object, []jsonvalue.Object, jsonvalue.Object) {
		t.Helper()
		return parseListing(t, runListingWithExports(t, action, exports))
	}

	top, agents, omitted := run(core.SubagentToolActionListAgents{})
	listingWantIDs(t, agents, "child-1", "parked-msg", "parking-1")
	listingOmitted(t, omitted, "stopped", 1)
	listingOmitted(t, omitted, "parked", 1)
	listingOmitted(t, omitted, "filtered", 0)
	listingOmitted(t, omitted, "limit", 0)
	if got, _ := top.Get("projection_revision"); got != int64(41) {
		t.Fatalf("projection_revision = %#v, want 41", got)
	}
	if got, _ := top.Get("as_of_ms"); got == nil {
		t.Fatal("as_of_ms absent")
	}

	_, agents, omitted = run(core.SubagentToolActionListAgents{IncludeParked: true})
	listingWantIDs(t, agents, "child-1", "parked-1", "parked-msg", "parking-1")
	listingOmitted(t, omitted, "stopped", 1)
	listingOmitted(t, omitted, "parked", 0)

	_, agents, omitted = run(core.SubagentToolActionListAgents{State: []string{"stopped"}})
	listingWantIDs(t, agents, "stopped-1")
	if got, _ := agents[0].Get("state"); got != "stopped" {
		t.Fatalf("stopped-1 state = %#v", got)
	}
	listingOmitted(t, omitted, "filtered", 4)
	listingOmitted(t, omitted, "stopped", 0)
	listingOmitted(t, omitted, "parked", 0)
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
// reads away. (The one store read a settled parked candidate can
// still cause is the batched undelivered-outbox existence check;
// this hidden child is stopped, so it is not even a candidate for
// that.)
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

// The recent-messages list behind mailbox annotation is windowed to the
// 64 newest parent messages across all children. A settled parked
// child's undelivered message must keep it listed even when newer
// messages to other children have pushed it out of that window.
func TestListAgentsKeepsAParkedChildWhoseUndeliveredMessageFellOutOfTheRecentWindow(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("load child-1: %v, %v", base, err)
	}
	listingWorkerChild(t, *base, "parked-old", core.SessionStateParked, "podman", nil)
	enqueue := func(key, target string) {
		t.Helper()
		event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 123, Body: core.MailboxEventBodyParentMessage{Text: "wake up"}}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(event.Key, target, string(data), true, false); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("subagent-message-req-parked-old", "parked-old")
	for index := 0; index < 70; index++ {
		enqueue(fmt.Sprintf("subagent-message-req-newer-%02d", index), "child-1")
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
	if _, err := connection.Exec(`UPDATE mailbox_outbox SET created_at = '2020-01-01T00:00:00Z'
         WHERE event_key = 'subagent-message-req-parked-old'`); err != nil {
		t.Fatal(err)
	}
	projection := listingProjection(t, 5)

	_, agents, omitted := parseListing(t, runListing(t, projection, core.SubagentToolActionListAgents{}))
	listingWantIDs(t, agents, "child-1", "parked-old")
	listingOmitted(t, omitted, "parked", 0)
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
	// ...and the stopped filter misses it: the stopped record and
	// cleared close intent a later read would see are not this
	// listing's facts.
	_, agents, omitted := run(core.SubagentToolActionListAgents{State: []string{"stopped"}})
	listingWantIDs(t, agents)
	listingOmitted(t, omitted, "filtered", 1)
	// The default listing hides the settled parked child, as the
	// same observation decides.
	_, agents, omitted = run(core.SubagentToolActionListAgents{})
	listingWantIDs(t, agents)
	listingOmitted(t, omitted, "parked", 1)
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
	listingOmitted(t, omitted, "parked", 0)

	// A hexadecimal prefix (any case) finds it the same way.
	agents, _ = run(core.SubagentToolActionListAgents{ChildSessionID: text("DEADBEEF")})
	listingWantIDs(t, agents, "deadbeef0001")

	// A spawn request id finds a settled parked child.
	agents, _ = run(core.SubagentToolActionListAgents{SpawnRequestID: text("request-parked-1")})
	listingWantIDs(t, agents, "parked-1")

	// Identity and state combine as AND: the stopped child's
	// computed state is not running, so nothing matches.
	agents, omitted = run(core.SubagentToolActionListAgents{ChildSessionID: text("stopped-1"), State: []string{"running"}})
	listingWantIDs(t, agents)
	listingOmitted(t, omitted, "filtered", 4)

	// Identity and target combine as AND too.
	agents, _ = run(core.SubagentToolActionListAgents{SpawnRequestID: text("request-stopped-1"), Target: text("other-target")})
	listingWantIDs(t, agents)

	// An identity that matches nothing lists nothing.
	agents, omitted = run(core.SubagentToolActionListAgents{ChildSessionID: text("no-such-child")})
	listingWantIDs(t, agents)
	listingOmitted(t, omitted, "filtered", 4)
}
