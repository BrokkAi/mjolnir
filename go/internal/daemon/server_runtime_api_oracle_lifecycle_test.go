package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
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
	primary := apiParentRecord("parent-1", "parent")
	exports.mu.Lock()
	exports.records["parent-1"] = primary
	exports.mu.Unlock()
	answer := call("parent-1", askOracleRequest("p", "Help?"))
	if !answer.IsError || !strings.Contains(answer.Message, "The oracle is not configured for this session.") {
		t.Fatalf("answer = %#v", answer)
	}
	if len(exports.captured()) != 0 {
		t.Fatal("oracle was started")
	}
}

func TestDisabledSubagentsRefuseNewOracleQuestions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     core.SubagentOracleMode
		policy   core.SubagentPolicyMode
		harness  core.HarnessKind
		explicit bool
	}{
		{"none", core.OracleModeBalance, core.SubagentPolicyNone, core.HarnessKindCodex, false},
		{"native", core.OracleModePool, core.SubagentPolicyNative, core.HarnessKindCodex, true},
		{"legacy_kimi_balance", core.OracleModeBalance, core.SubagentPolicyMjolnir, core.HarnessKindKimi, true},
		{"legacy_kimi_pool", core.OracleModePool, core.SubagentPolicyMjolnir, core.HarnessKindKimi, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !isolatedTestStore(t, apiTestsModule) {
				return
			}
			parent := apiParentRecord("parent-1", "parent")
			if err := store.SaveSession(&parent); err != nil {
				t.Fatal(err)
			}
			exports := newOracleTestExports()
			config := core.DefaultSubagentConfig()
			config.OracleMode = tc.mode
			config.Oracle = []core.SubagentChoice{{Model: "luna"}}
			exports.config = &config
			exports.mu.Lock()
			primary := exports.records[parent.ID]
			if !tc.explicit {
				primary.OracleChoice = nil
			}
			primary.Subagents = &core.SubagentPolicy{Mode: tc.policy}
			primary.HarnessKind = tc.harness
			exports.records[parent.ID] = primary
			exports.mu.Unlock()
			backend := oracleTestBackend(t, exports)
			call := func(id string) core.SubagentToolResult {
				return backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest(id, "Question?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
			}
			if result := call("disabled-first"); !result.IsError || !strings.Contains(result.Message, "not configured") {
				t.Fatalf("new oracle: %+v", result)
			}
			if len(exports.captured()) != 0 {
				t.Fatal("disabled session started an oracle")
			}
			exports.mu.Lock()
			primary.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
			primary.HarnessKind = core.HarnessKindCodex
			exports.records[parent.ID] = primary
			exports.mu.Unlock()
			if result := call("accepted"); result.IsError {
				t.Fatal(result.Message)
			}
			exports.mu.Lock()
			primary.Subagents = &core.SubagentPolicy{Mode: tc.policy}
			primary.HarnessKind = tc.harness
			exports.records[parent.ID] = primary
			exports.mu.Unlock()
			before, err := store.PendingMailboxEvents(10)
			if err != nil {
				t.Fatal(err)
			}
			if result := call("disabled-followup"); !result.IsError || !strings.Contains(result.Message, "not configured") {
				t.Fatalf("existing oracle: %+v", result)
			}
			after, err := store.PendingMailboxEvents(10)
			if err != nil || len(after) != len(before) || len(exports.captured()) != 1 {
				t.Fatalf("disabled followup contacted oracle: events %d -> %d, starts %d, error %v", len(before), len(after), len(exports.captured()), err)
			}
		})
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

func TestOraclePoolRetryAndConcurrentQuestionRefusal(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	exports.mu.Lock()
	primary := exports.records["parent-1"]
	primary.OracleChoice = nil
	exports.records["parent-1"] = primary
	exports.mu.Unlock()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	config.Oracle = []core.SubagentChoice{{Model: "luna"}, {Model: "nova"}}
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	request := askOracleRequest("pool-first", "First?")
	for range 2 {
		result := backend.executeSubagentToolPrepared(t.Context(), parent.ID, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if result.IsError {
			t.Fatal(result.Message)
		}
	}
	if len(exports.captured()) != 2 {
		t.Fatalf("dispatches = %d", len(exports.captured()))
	}
	for _, dispatch := range exports.captured() {
		if !core.ValidCommandID(dispatch.RequestKey) {
			t.Fatalf("invalid command key %q", dispatch.RequestKey)
		}
	}
	second := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-second", "Next?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !second.IsError || !strings.Contains(second.Message, "oracles are still answering your previous question") {
		t.Fatalf("second question: %+v", second)
	}
}

func TestOraclePoolFollowupReusesAnsweredChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	first := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-first", "First?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if first.IsError {
		t.Fatal(first.Message)
	}
	round, found, err := store.LoadOraclePoolRound(parent.ID, "pool-first")
	if err != nil || !found || len(round.Members) != 1 {
		t.Fatalf("round = %+v, %v", round, err)
	}
	if err := store.SettleOraclePoolMember(round.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "answer"}); err != nil {
		t.Fatal(err)
	}
	second := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-second", "Follow-up?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if second.IsError || strings.Contains(second.Message, "context_lost") || len(exports.captured()) != 1 {
		t.Fatalf("follow-up = %+v; dispatches = %d", second, len(exports.captured()))
	}
}

func TestOraclePoolNonAnswerRetiresChildBeforeNextRound(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	first := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-first", "First?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if first.IsError {
		t.Fatal(first.Message)
	}
	round, found, err := store.LoadOraclePoolRound(parent.ID, "pool-first")
	if err != nil || !found {
		t.Fatalf("round = %+v, %v", round, err)
	}
	if err := store.SettleOraclePoolMember(round.Members[0].DispatchKey, core.OraclePoolOutcome{State: "failed", Failure: "not sent"}); err != nil {
		t.Fatal(err)
	}
	second := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-second", "Next?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if second.IsError || !strings.Contains(second.Message, "context_lost") || len(exports.captured()) != 2 {
		t.Fatalf("next = %+v; dispatches = %d", second, len(exports.captured()))
	}
}

func TestOraclePoolDispatchesMembersConcurrently(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	exports.mu.Lock()
	primary := exports.records["parent-1"]
	primary.OracleChoice = nil
	exports.records["parent-1"] = primary
	exports.mu.Unlock()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	config.Oracle = []core.SubagentChoice{{Model: "luna"}, {Model: "nova"}}
	exports.config = &config
	entered, release := make(chan struct{}, 2), make(chan struct{})
	exports.spawnBarrier = func() { entered <- struct{}{}; <-release }
	backend := oracleTestBackend(t, exports)
	result := make(chan core.SubagentToolResult, 1)
	go func() {
		result <- backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-parallel", "Question?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("first oracle did not start")
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		<-result
		t.Fatal("second oracle waited for the first to finish")
	}
	close(release)
	if reply := <-result; reply.IsError || strings.Contains(reply.Message, "context_lost") {
		t.Fatalf("first pool reply: %+v", reply)
	}
	if len(exports.captured()) != 2 {
		t.Fatalf("dispatches = %d", len(exports.captured()))
	}
}

func TestOraclePoolParallelFailureSettlesOnlyItsMember(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	exports.mu.Lock()
	primary := exports.records["parent-1"]
	primary.OracleChoice = nil
	exports.records["parent-1"] = primary
	exports.mu.Unlock()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	config.Oracle = []core.SubagentChoice{{Model: "luna"}, {Model: "nova"}}
	exports.config = &config
	exports.failModel = "nova"
	backend := oracleTestBackend(t, exports)
	reply := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("pool-partial", "Question?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if reply.IsError {
		t.Fatal(reply.Message)
	}
	round, found, err := store.LoadOraclePoolRound(parent.ID, "pool-partial")
	if err != nil || !found || len(round.Members) != 2 {
		t.Fatalf("round = %+v, %v", round, err)
	}
	for _, member := range round.Members {
		switch member.Choice.Model {
		case "luna":
			if member.OutcomeJSON != nil || member.ChildSessionID == nil {
				t.Fatalf("luna = %+v", member)
			}
		case "nova":
			if member.OutcomeJSON == nil || !strings.Contains(*member.OutcomeJSON, "injected oracle start failure") {
				t.Fatalf("nova = %+v", member)
			}
		default:
			t.Fatalf("unexpected member = %+v", member)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("early answer = %+v, %v", pending, err)
	}
}

// A store failure must leave the request replayable without repeating accepted dispatches.
func TestOraclePoolRetryAfterPartialDispatchAndSettlementFailure(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	exports.mu.Lock()
	primary := exports.records[parent.ID]
	primary.OracleChoice = nil
	exports.records[parent.ID] = primary
	exports.mu.Unlock()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	config.Oracle = []core.SubagentChoice{{Model: "luna"}, {Model: "nova"}, {Model: "flash"}}
	exports.config = &config
	exports.failModel = "nova"
	backend := oracleTestBackend(t, exports)
	request := askOracleRequest("partial-retry", "Question?")
	round, _, err := store.OpenOraclePoolRound(parent.ID, request.RequestID, config.Oracle)
	if err != nil {
		t.Fatal(err)
	}
	var novaKey, flashKey string
	for _, member := range round.Members {
		switch member.Choice.Model {
		case "nova":
			novaKey = member.DispatchKey
		case "flash":
			flashKey = member.DispatchKey
		}
	}
	if novaKey == "" || flashKey == "" {
		t.Fatal("missing expected choices")
	}
	if err := store.SettleOraclePoolMember(flashKey, core.OraclePoolOutcome{State: "failed", Failure: "already failed"}); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	trigger := fmt.Sprintf(`CREATE TRIGGER fail_pool_outcome BEFORE UPDATE OF outcome_json ON oracle_pool_members WHEN OLD.dispatch_key = '%s' BEGIN SELECT RAISE(ABORT, 'injected pool write failure'); END`, novaKey)
	if _, err := conn.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	_, err = backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	var retryable *retryableDelegationError
	if !errors.As(err, &retryable) {
		t.Fatalf("expected retryable error, got %v", err)
	}
	prepared, stored, err := store.LoadDelegation(parent.ID, request.RequestID)
	if err != nil || prepared == nil || stored != nil {
		t.Fatalf("delegation after failure = %+v, %+v, %v", prepared, stored, err)
	}
	if len(exports.captured()) != 1 {
		t.Fatalf("initial successful dispatches = %+v", exports.captured())
	}
	if _, err := conn.Exec("DROP TRIGGER fail_pool_outcome"); err != nil {
		t.Fatal(err)
	}
	exports.failModel = ""
	reply, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || reply.result.IsError {
		t.Fatalf("retry = %+v, %v", reply, err)
	}
	requests := exports.captured()
	if len(requests) != 2 || requests[0].RequestKey == requests[1].RequestKey {
		t.Fatalf("retry repeated an accepted dispatch: %+v", requests)
	}
	for _, child := range oracleTestChildren(t, parent.ID) {
		output := "answer " + child.ChildSessionID
		identity := core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, State: "completed", StartPosition: 1, CompletedOrdinal: 2}
		report := core.SubagentFinishedReport{Oracle: true, ChildSessionID: child.ChildSessionID, State: "completed", Finished: true, Output: &output}
		if err := store.EnqueueSubagentReports(parent.ID, []store.SubagentFinishReport{{Identity: identity, Report: report}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || !strings.Contains(pending[0].EventJSON, "already failed") {
		t.Fatalf("combined answer = %+v, %v", pending, err)
	}
}

// provisioningOracleReplay is a test lifecycle owner that finishes an
// interrupted registration after applying the real startup recovery rule.
type provisioningOracleReplay struct {
	*oracleTestExports
	request *sessiontypes.RegisterSubagentRequest
}

func (e *provisioningOracleReplay) SpawnSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	relation, err := store.LookupSubagentRequest(request.ParentSessionID, request.Kind.RequestKey(request.RequestKey))
	if err != nil {
		return core.SubagentRecord{}, err
	}
	if relation == nil {
		return e.oracleTestExports.SpawnSubagent(ctx, request)
	}
	e.request = &request
	if err := controller.RecoverRegisteredSubagentStartup(relation, request.FastMode); err != nil {
		return core.SubagentRecord{}, err
	}
	record, err := store.LoadSessionRecord(relation.ChildSessionID)
	if err != nil {
		return core.SubagentRecord{}, err
	}
	if record == nil {
		return core.SubagentRecord{}, errors.New("provisioning child disappeared")
	}
	record.State = core.SessionStateRunning
	if err := store.SaveSession(record); err != nil {
		return core.SubagentRecord{}, err
	}
	return *relation, nil
}

func TestOraclePoolReplayRecoversRegisteredProvisioningChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	base := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	base.config = &config
	backend := oracleTestBackend(t, base)
	exports := &provisioningOracleReplay{oracleTestExports: base}
	backend.exports = exports
	request := askOracleRequest("pool-provisioning-replay", "Question?")
	choice := *base.records[parent.ID].OracleChoice
	round, _, err := store.OpenOraclePoolRound(parent.ID, request.RequestID, []core.SubagentChoice{choice})
	if err != nil {
		t.Fatal(err)
	}
	child := apiParentRecord("pool-provisioning-child", "original-profile")
	child.State = core.SessionStateProvisioning
	model, effort, category := "original-model", "high", "oracle"
	relation := core.SubagentRecord{Kind: core.SubagentKindOracle, ChildSessionID: child.ID, ParentSessionID: parent.ID, TaskName: "oracle", ProfileID: "original-profile", Model: &model, Effort: &effort, InitialPrompt: "original question", RequestKey: round.Members[0].DispatchKey, CreatedAt: "2026-09-24T00:00:00Z", TaskType: &category}
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	if err := controller.RecoverRegisteredSubagentStartup(&relation, true); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadStartupGroup(child.ID, relation.StartupGroupID())
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("expected durable startup group")
	}
	answer := backend.executeSubagentToolPrepared(t.Context(), parent.ID, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	if exports.request == nil || exports.request.RequestKey != relation.RequestKey || exports.request.ParentSessionID != parent.ID || exports.request.Kind != relation.Kind || exports.request.ProfileID != relation.ProfileID || !reflect.DeepEqual(exports.request.Model, relation.Model) || !reflect.DeepEqual(exports.request.Effort, relation.Effort) || exports.request.InitialPrompt != relation.InitialPrompt {
		t.Fatalf("replayed request = %+v", exports.request)
	}
	if len(base.captured()) != 0 {
		t.Fatal("selected a replacement instead of replaying the registration")
	}
	after, err := store.LoadStartupGroup(child.ID, relation.StartupGroupID())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("replay changed startup steps: before=%+v after=%+v", before, after)
	}
	fast := false
	for _, step := range after {
		if step.CommandID == store.StartupStepID(relation.StartupGroupID(), "fast-mode") {
			fast = true
		}
	}
	if !fast {
		t.Fatal("replay lost the original fast-mode step")
	}
	stored, err := store.LoadSessionRecord(child.ID)
	if err != nil || stored == nil || stored.State != core.SessionStateRunning {
		t.Fatalf("child after replay = %+v, %v", stored, err)
	}
	resumed, found, err := store.LoadOraclePoolRound(parent.ID, request.RequestID)
	if err != nil || !found || resumed.Members[0].ChildSessionID == nil || *resumed.Members[0].ChildSessionID != child.ID {
		t.Fatalf("bound round = %+v, %v", resumed, err)
	}
}

func TestOraclePoolRoundStoreErrorsRetryButOpenRoundRefuses(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	attempt := func(request core.SubagentToolRequest) {
		t.Helper()
		_, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
		var retryable *retryableDelegationError
		if !errors.As(err, &retryable) {
			t.Fatalf("expected retryable store error, got %v", err)
		}
		prepared, result, err := store.LoadDelegation(parent.ID, request.RequestID)
		if err != nil || prepared == nil || result != nil {
			t.Fatalf("request must stay queued: %+v %+v %v", prepared, result, err)
		}
	}
	retry := func(request core.SubagentToolRequest) {
		t.Helper()
		result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil || result.result.IsError {
			t.Fatalf("replay failed: %+v %v", result, err)
		}
	}
	if _, err := conn.Exec("ALTER TABLE oracle_pool_rounds RENAME TO oracle_pool_rounds_unavailable"); err != nil {
		t.Fatal(err)
	}
	lookup := askOracleRequest("lookup-failure", "First?")
	attempt(lookup)
	if _, err := conn.Exec("ALTER TABLE oracle_pool_rounds_unavailable RENAME TO oracle_pool_rounds"); err != nil {
		t.Fatal(err)
	}
	retry(lookup)
	first, found, err := store.LoadOraclePoolRound(parent.ID, lookup.RequestID)
	if err != nil || !found {
		t.Fatalf("first round = %+v %v", first, err)
	}
	if err := store.SettleOraclePoolMember(first.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "answer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`CREATE TRIGGER fail_pool_open BEFORE INSERT ON oracle_pool_rounds BEGIN SELECT RAISE(ABORT, 'injected pool open failure'); END`); err != nil {
		t.Fatal(err)
	}
	opening := askOracleRequest("open-failure", "Next?")
	attempt(opening)
	if _, err := conn.Exec("DROP TRIGGER fail_pool_open"); err != nil {
		t.Fatal(err)
	}
	retry(opening)
	refused := askOracleRequest("other-question", "Another?")
	answer, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, refused, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !answer.result.IsError || !strings.Contains(answer.result.Message, "oracles are still answering") {
		t.Fatalf("open round refusal = %+v, %v", answer, err)
	}
}

func TestOraclePoolBindingStoreFailureRetriesRegisteredChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`CREATE TRIGGER fail_pool_bind BEFORE UPDATE OF child_session_id ON oracle_pool_members BEGIN SELECT RAISE(ABORT, 'injected bind failure'); END`); err != nil {
		t.Fatal(err)
	}
	request := askOracleRequest("bind-failure", "Question?")
	_, err = backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	var retryable *retryableDelegationError
	if !errors.As(err, &retryable) {
		t.Fatalf("expected retryable bind failure, got %v", err)
	}
	round, found, err := store.LoadOraclePoolRound(parent.ID, request.RequestID)
	if err != nil || !found || round.Members[0].OutcomeJSON != nil || len(exports.captured()) != 1 {
		t.Fatalf("bind failure settled or duplicated dispatch: %+v, %v", round, err)
	}
	if _, err := conn.Exec("DROP TRIGGER fail_pool_bind"); err != nil {
		t.Fatal(err)
	}
	reply, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || reply.result.IsError || len(exports.captured()) != 1 {
		t.Fatalf("replay = %+v, %v; requests=%+v", reply, err, exports.captured())
	}
	round, found, err = store.LoadOraclePoolRound(parent.ID, request.RequestID)
	if err != nil || !found || round.Members[0].ChildSessionID == nil || round.Members[0].OutcomeJSON != nil {
		t.Fatalf("bound replay = %+v, %v", round, err)
	}
}

func TestOraclePoolFollowupHandoffRefusalRetriesDelivery(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	firstRequest := askOracleRequest("pool-first", "First?")
	first, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, firstRequest, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || first.result.IsError {
		t.Fatalf("first question = %+v, %v", first, err)
	}
	firstRound, found, err := store.LoadOraclePoolRound(parent.ID, firstRequest.RequestID)
	if err != nil || !found || len(firstRound.Members) != 1 {
		t.Fatalf("first round = %+v, %v", firstRound, err)
	}
	if err := store.SettleOraclePoolMember(firstRound.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "first answer"}); err != nil {
		t.Fatal(err)
	}
	firstRound, found, err = store.LoadOraclePoolRound(parent.ID, firstRequest.RequestID)
	if err != nil || !found || firstRound.DeliveredEventKey == nil {
		t.Fatalf("settled first round = %+v, %v", firstRound, err)
	}
	request := askOracleRequest("pool-handoff", "Follow-up?")
	gate := core.UpgradeGate()
	gate.BeginDraining()
	defer gate.ExpireDrainForTest()
	_, err = backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	var retryable *retryableDelegationError
	var delivery *inputDeliveryFailure
	if !errors.As(err, &retryable) || !errors.As(err, &delivery) || delivery.Via != "mailbox" || !isUpgradeHandoffRefusal(err) {
		t.Fatalf("expected wrapped retryable mailbox handoff refusal, got %v", err)
	}
	round, found, err := store.LoadOraclePoolRound(parent.ID, request.RequestID)
	if err != nil || !found || len(round.Members) != 1 || round.Members[0].OutcomeJSON != nil || round.DeliveredEventKey != nil {
		t.Fatalf("round after refusal = %+v, %v", round, err)
	}
	prepared, stored, err := store.LoadDelegation(parent.ID, request.RequestID)
	if err != nil || prepared == nil || stored != nil {
		t.Fatalf("request after refusal = %+v, %+v, %v", prepared, stored, err)
	}
	messageKey := core.ParentMessageEventKey(round.Members[0].DispatchKey)
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range pending {
		if event.EventKey == messageKey || (event.TargetSessionID == parent.ID && event.EventKey != *firstRound.DeliveredEventKey) {
			t.Fatalf("handoff sent a question or combined answer: %+v", pending)
		}
	}
	gate.ExpireDrainForTest()
	replayed, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || replayed.result.IsError {
		t.Fatalf("replayed question = %+v, %v", replayed, err)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	deliveries := 0
	for _, event := range pending {
		if event.TargetSessionID == "oracle-1" {
			if event.EventKey != messageKey {
				t.Fatalf("unexpected oracle delivery: %+v", event)
			}
			deliveries++
		}
	}
	if deliveries != 1 {
		t.Fatalf("follow-up deliveries = %d, events=%+v", deliveries, pending)
	}
	output := "follow-up answer"
	identity := core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, State: "completed", StartPosition: 1, CompletedOrdinal: 2}
	report := core.SubagentFinishedReport{Oracle: true, ChildSessionID: "oracle-1", State: "completed", Finished: true, Output: &output}
	if err := store.EnqueueSubagentReports(parent.ID, []store.SubagentFinishReport{{Identity: identity, Report: report}}, nil); err != nil {
		t.Fatal(err)
	}
	round, found, err = store.LoadOraclePoolRound(parent.ID, request.RequestID)
	if err != nil || !found || round.DeliveredEventKey == nil {
		t.Fatalf("round after answer = %+v, %v", round, err)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	combined, parentEvents := 0, 0
	for _, event := range pending {
		if event.TargetSessionID == parent.ID {
			parentEvents++
		}
		if event.EventKey == *round.DeliveredEventKey && event.TargetSessionID == parent.ID && strings.Contains(event.EventJSON, output) {
			combined++
		}
	}
	if combined != 1 || parentEvents != 2 {
		t.Fatalf("follow-up combined answers = %d, parent events = %d, events=%+v", combined, parentEvents, pending)
	}
}

func TestQuotaHealthOracleReplacement(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	health := accounts.ProfileHealthShared()
	health.Lock()
	health.Health = accounts.ProfileHealth{}
	health.Unlock()
	t.Cleanup(func() { health.Lock(); health.Health = accounts.ProfileHealth{}; health.Unlock() })
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	call := func(id string) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest(id, "Question?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	if result := call("first"); result.IsError {
		t.Fatal(result.Message)
	}
	exports.setState(t, "oracle-1", core.SessionStateParked)
	if result := call("accepted"); result.IsError {
		t.Fatal(result.Message)
	}
	mark := func() {
		health.Lock()
		health.Health.Record("codex-high", "luna", accounts.ProfileFaultQuotaExhausted, &core.TurnDiagnostic{Message: "quota exhausted"}, time.Now())
		health.Unlock()
	}
	mark()
	if result := call("accepted"); result.IsError {
		t.Fatal(result.Message)
	}
	if len(exports.captured()) != 1 {
		t.Fatal("accepted request started a replacement")
	}
	originalCatalog := backend.profileCatalogField
	onlyExhausted, _ := selectionBackend(t, map[string][]string{"codex-high": {"luna"}})
	backend.profileCatalogField = onlyExhausted.profileCatalogField
	if result := call("no-alternative"); result.IsError {
		t.Fatal(result.Message)
	}
	if len(exports.captured()) != 1 {
		t.Fatal("no eligible choice started a replacement")
	}
	backend.profileCatalogField = originalCatalog
	refillParent(backend)
	health.Lock()
	health.Health.RecordSuccess("codex-high", "luna", time.Now().Add(time.Second))
	health.Unlock()
	if result := call("recovered"); result.IsError {
		t.Fatal(result.Message)
	}
	if len(exports.captured()) != 1 {
		t.Fatal("healthy oracle was replaced")
	}
	mark()
	result := call("replacement")
	if result.IsError || !strings.Contains(result.Message, `"context_lost": true`) {
		t.Fatalf("replacement: %#v", result)
	}
	requests := exports.captured()
	if len(requests) != 2 || requests[1].ReplacesOracle != "oracle-1" || requests[1].ProfileID != "parent" {
		t.Fatalf("requests: %#v", requests)
	}
}

func TestConcurrentOracleReplacementsKeepBothQuestions(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	first := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("first", "First?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if first.IsError {
		t.Fatal(first.Message)
	}
	exports.setState(t, "oracle-1", core.SessionStateParked)
	results := make(chan error, 2)
	for _, name := range []string{"one", "two"} {
		go func() {
			_, err := backend.StartSubagent(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindOracle, ParentSessionID: parent.ID, RequestKey: name, TaskName: "oracle", ProfileID: "codex-high", ReplacesOracle: "oracle-1", InitialPrompt: name})
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	children := oracleTestChildren(t, parent.ID)
	if len(children) != 3 || children[1].InitialPrompt == children[2].InitialPrompt {
		t.Fatalf("children = %#v", children)
	}
	newest, found, err := backend.liveOracle(t.Context(), parent.ID)
	if err != nil || !found || newest != children[2].ChildSessionID {
		t.Fatalf("newest = %q, found %v, err %v", newest, found, err)
	}
	for _, replacement := range []string{"", "foreign-or-dead"} {
		_, err := backend.StartSubagent(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindOracle, ParentSessionID: parent.ID, RequestKey: "refused-" + replacement, TaskName: "oracle", ProfileID: "codex-high", ReplacesOracle: replacement})
		var already store.OracleAlreadyLive
		if !errors.As(err, &already) {
			t.Fatalf("replacement %q: expected OracleAlreadyLive, got %v", replacement, err)
		}
	}
	_, err = backend.StartSubagent(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindOracle, ParentSessionID: parent.ID, RequestKey: "third", TaskName: "oracle", ProfileID: "codex-high", ReplacesOracle: newest, InitialPrompt: "third"})
	if err != nil {
		t.Fatalf("next generation: %v", err)
	}

}

func TestOracleReplacementPreparedSpawnReplay(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	first := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("first-replay", "First?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if first.IsError {
		t.Fatal(first.Message)
	}
	exports.setState(t, "oracle-1", core.SessionStateParked)
	request := askOracleRequest("replay", "Next?")
	if _, err := store.PrepareDelegation(parent.ID, store.PreparedDelegation{Request: request}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareDelegationSpawn(parent.ID, request.RequestID, store.PreparedSpawn{ProfileID: "parent", Model: "luna", Prompt: "Question:\nNext?", ReplacesOracle: "oracle-1"}); err != nil {
		t.Fatal(err)
	}
	prepared, _, err := store.LoadDelegation(parent.ID, request.RequestID)
	if err != nil || prepared == nil || prepared.Spawn == nil || prepared.Spawn.ReplacesOracle != "oracle-1" {
		t.Fatalf("prepared = %#v, %v", prepared, err)
	}
	result := backend.executeSubagentToolPrepared(t.Context(), parent.ID, request, prepared, nil, core.PeerEvidenceFromMailbox(false), nil)
	if result.IsError || !strings.Contains(result.Message, `"context_lost": true`) {
		t.Fatalf("replay = %#v", result)
	}
	requests := exports.captured()
	if len(requests) != 2 || requests[1].ReplacesOracle != "oracle-1" {
		t.Fatalf("requests = %#v", requests)
	}
}

func TestStaleOracleInstructionsRefresh(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	backend := oracleTestBackend(t, exports)
	ask := func(id string) core.SubagentToolResult {
		result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, askOracleRequest(id, "Question?"), core.PeerEvidenceFromMailbox(false), nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.result
	}
	if result := ask("first"); result.IsError {
		t.Fatal(result.Message)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("UPDATE subagent_sessions SET oracle_instructions_digest=NULL WHERE child_session_id=?", "oracle-1"); err != nil {
		t.Fatal(err)
	}
	exports.setState(t, "oracle-1", core.SessionStateRunning)
	if result := ask("running"); result.IsError || len(exports.captured()) != 1 {
		t.Fatalf("running: %+v", result)
	}
	exports.setState(t, "oracle-1", core.SessionStateParked)
	retry := backend.executeSubagentToolPrepared(t.Context(), parent.ID, askOracleRequest("running", "Question?"), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if retry.IsError || len(exports.captured()) != 1 {
		t.Fatalf("accepted replay: %+v", retry)
	}
	result := ask("replacement")
	if result.IsError || !strings.Contains(result.Message, "context_lost") || len(exports.captured()) != 2 {
		t.Fatalf("replacement: %+v", result)
	}
	digest, err := store.SubagentOracleInstructionsDigest("oracle-2")
	if err != nil || digest != core.OracleInstructionsDigest() {
		t.Fatalf("digest: %q %v", digest, err)
	}
	view := continuationTestView("oracle-2", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "oracle-2", view: view}, script: script, ordinal: 9}
	backend.sessions = client.NewSessionControl(parkingScriptedControl{session: session})
	exports.setState(t, "oracle-2", core.SessionStateParked)
	result = ask("followup")
	if result.IsError || strings.Contains(result.Message, "context_lost") || len(exports.captured()) != 2 {
		t.Fatalf("followup: %+v", result)
	}
}

func TestStalePoolOracleInstructionsRefresh(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	exports := newOracleTestExports()
	config := core.DefaultSubagentConfig()
	config.OracleMode = core.OracleModePool
	exports.config = &config
	backend := oracleTestBackend(t, exports)
	ask := func(id string) core.SubagentToolResult {
		result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, askOracleRequest(id, "Question?"), core.PeerEvidenceFromMailbox(false), nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.result
	}
	if result := ask("first"); result.IsError {
		t.Fatal(result.Message)
	}
	settle := func(id string) {
		round, found, err := store.LoadOraclePoolRound(parent.ID, id)
		if err != nil || !found {
			t.Fatalf("round: %v", err)
		}
		if err := store.SettleOraclePoolMember(round.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "answer"}); err != nil {
			t.Fatal(err)
		}
	}
	settle("first")
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("UPDATE subagent_sessions SET oracle_instructions_digest=NULL WHERE child_session_id=?", "oracle-1"); err != nil {
		t.Fatal(err)
	}
	exports.setState(t, "oracle-1", core.SessionStateRunning)
	if result := ask("running"); result.IsError || strings.Contains(result.Message, "context_lost") || len(exports.captured()) != 1 {
		t.Fatalf("running: %+v", result)
	}
	settle("running")
	exports.setState(t, "oracle-1", core.SessionStateParked)
	result := ask("replacement")
	if result.IsError || !strings.Contains(result.Message, "context_lost") || len(exports.captured()) != 2 {
		t.Fatalf("replacement: %+v", result)
	}
	digest, err := store.SubagentOracleInstructionsDigest("oracle-2")
	if err != nil || digest != core.OracleInstructionsDigest() {
		t.Fatalf("digest: %q %v", digest, err)
	}
	settle("replacement")
	view := continuationTestView("oracle-2", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "oracle-2", view: view}, script: script, ordinal: 9}
	backend.sessions = client.NewSessionControl(parkingScriptedControl{session: session})
	exports.setState(t, "oracle-2", core.SessionStateParked)
	result = ask("followup")
	if result.IsError || strings.Contains(result.Message, "context_lost") || len(exports.captured()) != 2 {
		t.Fatalf("followup: %+v", result)
	}
}
