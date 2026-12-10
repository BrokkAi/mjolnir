package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestTheFirstQuestionStartsOneOracleLikeASpawnAndALaterOneAsksTheSameOracle(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	first := askOracleRequest("ask-1", "Choose A or B?")
	for range 2 {
		result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", first, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil || result.result.IsError {
			t.Fatalf("result = %#v, %v", result.result, err)
		}
		var reply map[string]any
		if err := json.Unmarshal([]byte(result.result.Message), &reply); err != nil {
			t.Fatal(err)
		}
		if reply["status"] != "accepted" || reply["context_lost"] != nil || strings.Contains(result.result.Message, "oracle-1") {
			t.Fatalf("reply = %v", reply)
		}
	}
	requests := exports.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %#v", requests)
	}
	r := requests[0]
	if r.Kind != core.SubagentKindOracle || r.TaskName != "oracle" || r.Model == nil || *r.Model != "luna" || r.Effort == nil || *r.Effort != "low" || r.ProfileID != "codex-high" || r.InitialPrompt != "Question:\nChoose A or B?" || r.RequestKey != "ask-1" {
		t.Fatalf("request = %#v", r)
	}
	if len(oracleTestChildren(t, "parent-1")) != 1 {
		t.Fatal("expected one oracle")
	}
	low := "low"
	prepared := store.PreparedDelegation{Request: first, Spawn: &store.PreparedSpawn{ProfileID: "codex-high", Model: "luna", Effort: &low, Prompt: "Question:\nChoose A or B?"}}
	replay := backend.executeSubagentToolPrepared(t.Context(), "parent-1", first, &prepared, nil, core.PeerEvidenceFromMailbox(false), nil)
	if replay.IsError {
		t.Fatal(replay.Message)
	}
	if len(exports.captured()) != 1 || len(oracleTestChildren(t, "parent-1")) != 1 {
		t.Fatal("replay started another oracle")
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	exports.setState(t, "oracle-1", core.SessionStateParked)
	second := askOracleRequest("ask-2", "And C?")
	for range 2 {
		answer, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", second, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil || answer.result.IsError {
			t.Fatalf("answer = %#v, %v", answer.result, err)
		}
	}
	if len(exports.captured()) != 1 || len(oracleTestChildren(t, "parent-1")) != 1 || exports.unparks.Load() != 0 {
		t.Fatal("replay restarted oracle")
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || pending[0].TargetSessionID != "oracle-1" || !pending[0].Unpark {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	if event.Key != "subagent-message-ask-2" || !reflect.DeepEqual(event.Body, core.MailboxEventBodyParentMessage{Text: "Question:\nAnd C?"}) {
		t.Fatalf("event = %#v", event)
	}
	exports.setState(t, "oracle-1", core.SessionStateRunning)
	third := backend.executeSubagentToolPrepared(t.Context(), "parent-1", askOracleRequest("ask-3", "Why not D?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if third.IsError {
		t.Fatal(third.Message)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
func TestADeadOracleIsReplacedAndTheReplySaysItsContextWasLost(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	call := func(request core.SubagentToolRequest) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	if first := call(askOracleRequest("ask-1", "One?")); first.IsError {
		t.Fatal(first.Message)
	}
	for _, dead := range []core.SessionState{core.SessionStateError, core.SessionStateLost, core.SessionStateStopped} {
		children := oracleTestChildren(t, "parent-1")
		before := len(children)
		exports.setState(t, children[len(children)-1].ChildSessionID, dead)
		answer := call(askOracleRequest(fmt.Sprintf("ask-after-%v", dead), "Again?"))
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		var reply map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &reply); err != nil {
			t.Fatal(err)
		}
		notice, ok := reply["notice"].(string)
		if reply["context_lost"] != true || !ok || !strings.Contains(notice, "fresh oracle") || len(oracleTestChildren(t, "parent-1")) != before+1 {
			t.Fatalf("reply = %v", reply)
		}
	}
}
func TestAskOracleRefusesAChildAndASessionWithoutAnOracle(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newOracleTestExports()
	exports.mu.Lock()
	exports.records["child-1"] = apiParentRecord("child-1", "helper")
	exports.mu.Unlock()
	backend := oracleTestBackend(t, exports)
	call := func(id string, request core.SubagentToolRequest) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), id, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	child := call("child-1", askOracleRequest("c", "Help?"))
	if !child.IsError || !strings.Contains(child.Message, "workspace owners") {
		t.Fatalf("child = %#v", child)
	}
	for _, spec := range []struct{ oracle, choice bool }{{false, true}, {true, false}} {
		primary := apiParentRecord("parent-1", "parent")
		primary.Oracle = spec.oracle
		if spec.choice {
			primary.OracleChoice = &core.SubagentChoice{Model: "luna"}
		}
		exports.mu.Lock()
		exports.records["parent-1"] = primary
		exports.mu.Unlock()
		answer := call("parent-1", askOracleRequest("p", "Help?"))
		if !answer.IsError || !strings.Contains(answer.Message, "The oracle is not configured for this session.") {
			t.Fatalf("answer = %#v", answer)
		}
	}
	if len(exports.captured()) != 0 {
		t.Fatal("oracle was started")
	}
}
func TestAskOracleStartsAnAdvisorForAnOwningOrchestrator(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	root := apiParentRecord("root-agents", "parent")
	if err := store.SaveSession(&root); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	owner, _ := exports.SessionRecord("parent-1")
	relation := runtimeTestSubagent(owner.ID, root.ID)
	relation.Orchestrator = true
	if err := store.RegisterSubagentWithStartup(&owner, &relation, nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	backend := oracleTestBackend(t, exports)
	answer := backend.executeSubagentToolPrepared(t.Context(), owner.ID, askOracleRequest("owner-question", "What are the tradeoffs?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	requests := exports.captured()
	if len(requests) != 1 || requests[0].ParentSessionID != owner.ID || requests[0].Kind != core.SubagentKindOracle {
		t.Fatalf("requests = %#v", requests)
	}
}

func TestTheOracleIsHiddenFromThePrimarysOrdinaryChildTools(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	call := func(id string, action core.SubagentToolAction) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: id, Action: action}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	asked := call("ask-1", core.SubagentToolActionAskOracle{Message: "Which?"})
	if asked.IsError {
		t.Fatal(asked.Message)
	}
	exports.setState(t, "oracle-1", core.SessionStateParked)
	listed := call("list", core.SubagentToolActionListAgents{})
	if listed.IsError {
		t.Fatalf("list_agents failed: %s", listed.Message)
	}
	if !strings.Contains(listed.Message, "child-1") || strings.Contains(listed.Message, "oracle") {
		t.Fatalf("listing = %s, want child-1 visible and oracle hidden", listed.Message)
	}
	for _, spec := range []struct {
		name   string
		action core.SubagentToolAction
	}{{"send_message", core.SubagentToolActionSendMessage{ChildSessionID: "oracle-1", Message: "hello"}}, {"close", core.SubagentToolActionCloseAgent{ChildSessionID: "oracle-1"}}, {"fetch", core.SubagentToolActionFetch{SessionID: "oracle-1", Path: "notes.md"}}, {"read_remote", core.SubagentToolActionReadRemote{SessionID: "oracle-1", Path: "notes.md"}}} {
		answer := call("hidden-"+spec.name, spec.action)
		if !answer.IsError || (!strings.Contains(answer.Message, "does not exist") && !strings.Contains(answer.Message, "does not belong")) {
			t.Fatalf("%s = %#v", spec.name, answer)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
func TestAFirstQuestionThatLosesTheRegistrationAsksTheWinningOracle(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	exports.winnerFirst.Store(true)
	backend := oracleTestBackend(t, exports)
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", askOracleRequest("late", "Me too?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var reply map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &reply); err != nil {
		t.Fatal(err)
	}
	if reply["status"] != "accepted" || reply["context_lost"] != nil || len(oracleTestChildren(t, "parent-1")) != 1 {
		t.Fatalf("reply = %v", reply)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || pending[0].TargetSessionID != "oracle-1" {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(event.Body, core.MailboxEventBodyParentMessage{Text: "Question:\nMe too?"}) {
		t.Fatalf("event = %#v", event)
	}
}
