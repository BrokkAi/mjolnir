package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestResolveSessionTargetSendMessageFetchRespectsVisibility(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const caller = "0bf0983d000000000000000000000001"
	const unique = "bc87d308410000000000000000000001"
	const exact = "deadbeef000000000000000000000001"
	const ambiguous = "deadbeef000000000000000000000002"
	const own = "f00dba5e000000000000000000000001"
	const foreign = "c0ffee000000000000000000000001"
	const other = "11111111000000000000000000000001"
	const stopped = "51a7ed000000000000000000000001"
	const destroyed = "badc0ffe000000000000000000000001"
	for _, spec := range []struct {
		id, title string
		state     core.SessionState
	}{{caller, "caller", core.SessionStateRunning}, {unique, "unique peer", core.SessionStateRunning}, {exact, "exact peer", core.SessionStateRunning}, {ambiguous, "ambiguous peer", core.SessionStateRunning}, {other, "other parent", core.SessionStateRunning}, {stopped, "stopped peer", core.SessionStateStopped}, {destroyed, "destroyed peer", core.SessionStateDestroyedWithDataLoss}} {
		record := apiParentRecord(spec.id, "peer")
		record.Title = spec.title
		record.State = spec.state
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	saveChild := func(id, parent, title string, kind core.SubagentKind) core.SessionRecord {
		t.Helper()
		record := apiParentRecord(id, "helper")
		record.Title = title
		relation := core.SubagentRecord{Kind: kind, ChildSessionID: id, ParentSessionID: parent, TaskName: "message routing", ProfileID: "helper", InitialPrompt: "check routing", RequestKey: "request-" + id, CreatedAt: "2026-09-24T00:00:00Z", HandbackTool: true}
		if err := store.SaveSubagentSession(&record, &relation); err != nil {
			t.Fatal(err)
		}
		return record
	}
	ownRecord := saveChild(own, caller, "own helper", core.SubagentKindWorker)
	saveChild(foreign, other, "foreign helper", core.SubagentKindWorker)
	hidden := []struct {
		id, owner string
		kind      core.SubagentKind
	}{{"deadbeef100000000000000000000003", caller, core.SubagentKindReviewer}, {"deadbeef200000000000000000000004", other, core.SubagentKindReviewer}, {"deadbeef300000000000000000000005", caller, core.SubagentKindOracle}, {"deadbeef400000000000000000000006", other, core.SubagentKindOracle}}
	for _, h := range hidden {
		saveChild(h.id, h.owner, "hidden", h.kind)
	}
	backendFor := func(id string) *ApiBackend {
		exports := newParkingTestExports(core.SessionStateRunning, nil, true)
		if id == own {
			exports.records[own] = ownRecord
		}
		b, _ := parkedScriptedBackend(exports, id)
		return b
	}
	backend := backendFor(unique)
	send := func(id, target string) core.SubagentToolRequest {
		return core.SubagentToolRequest{RequestID: id, CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: target, Message: "check the routing result"}}
	}
	fetch := func(id, target string) core.SubagentToolRequest {
		return core.SubagentToolRequest{RequestID: id, CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionFetch{SessionID: target, Ls: true}}
	}
	execute := func(b *ApiBackend, request core.SubagentToolRequest) core.SubagentToolResult {
		return b.executeSubagentToolPrepared(t.Context(), caller, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	contentFetch := core.SubagentToolRequest{RequestID: "fetch-prefix", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionFetch{SessionID: "BC87D30841"}}
	fetched, err := backend.executeSubagentToolDurableWithPeer(t.Context(), caller, contentFetch, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !strings.Contains(fetched.result.Message, "path must name") {
		t.Fatalf("fetch = %#v, %v", fetched, err)
	}
	prepared, _, err := store.LoadDelegation(caller, "fetch-prefix")
	if err != nil || prepared == nil {
		t.Fatalf("prepared = %#v, %v", prepared, err)
	}
	action, ok := prepared.Request.Action.(core.SubagentToolActionFetch)
	if !ok || action.SessionID != unique {
		t.Fatalf("action = %#v", prepared.Request.Action)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hidden {
		prefix := h.id[:31]
		for _, target := range []string{h.id, prefix} {
			resolved, err := resolveSessionTarget(&loaded.State, targetResolutionScopeHuman{}, target)
			if err != nil || resolved != h.id {
				t.Fatalf("human %s = %s, %v", target, resolved, err)
			}
			for _, scope := range []targetResolutionScope{targetResolutionScopeAgentPeer{}, targetResolutionScopeAgentChild{owner: caller}} {
				_, err := resolveSessionTarget(&loaded.State, scope, target)
				if err == nil || !strings.Contains(err.Error(), "does not exist or was destroyed") {
					t.Fatalf("%s = %v", target, err)
				}
			}
			for _, req := range []core.SubagentToolRequest{send("hidden-send", target), fetch("hidden-fetch", target)} {
				result := execute(backend, req)
				if !result.IsError || !strings.Contains(result.Message, "does not exist or was destroyed") {
					t.Fatalf("hidden = %#v", result)
				}
			}
		}
		result := execute(backend, core.SubagentToolRequest{RequestID: "hidden-close-" + h.id, Action: core.SubagentToolActionCloseAgent{ChildSessionID: h.id}})
		if !result.IsError || !strings.Contains(result.Message, fmt.Sprintf("target session %s does not exist or was destroyed", h.id)) {
			t.Fatalf("close = %#v", result)
		}
	}
	_, err = resolveSessionTarget(&loaded.State, targetResolutionScopeAgentPeer{}, "deadbeef")
	if err == nil || !strings.Contains(err.Error(), exact) || !strings.Contains(err.Error(), ambiguous) || strings.Contains(err.Error(), "hidden") {
		t.Fatalf("ambiguity = %v", err)
	}
	uniqueResult, err := backend.executeSubagentToolDurableWithPeer(t.Context(), caller, send("unique-prefix", "BC87D30841"), core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || uniqueResult.result.IsError {
		t.Fatalf("unique = %#v, %v", uniqueResult, err)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(uniqueResult.result.Message), &response); err != nil {
		t.Fatal(err)
	}
	if response["session_id"] != unique || response["child_session_id"] != unique || response["session_title"] != "unique peer" {
		t.Fatalf("response = %#v", response)
	}
	prepared, _, err = store.LoadDelegation(caller, "unique-prefix")
	if err != nil || prepared == nil {
		t.Fatalf("prepared = %#v, %v", prepared, err)
	}
	sendAction, ok := prepared.Request.Action.(core.SubagentToolActionSendMessage)
	if !ok || sendAction.ChildSessionID != unique {
		t.Fatalf("action = %#v", prepared.Request.Action)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || pending[0].TargetSessionID != unique {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	for _, spec := range []struct{ id, target, field, want string }{{"exact-wins", exact, "session_id", exact}, {"own-child-prefix", "F00DBA5E", "child_session_id", own}, {"foreign-child", "c0ffee00", "session_id", foreign}} {
		result := execute(backendFor(spec.want), send(spec.id, spec.target))
		if result.IsError {
			t.Fatal(result.Message)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(result.Message), &body); err != nil {
			t.Fatal(err)
		}
		if body[spec.field] != spec.want || (spec.want == own && body["session_title"] != "own helper") {
			t.Fatalf("body = %#v", body)
		}
		rows, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range rows {
			if row.TargetSessionID == spec.want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing %s from %#v", spec.want, rows)
		}
	}
	for _, spec := range []struct {
		id, target string
		contains   []string
	}{{"ambiguous", "deadbeef", []string{"ambiguous", exact, ambiguous, "exact peer", "ambiguous peer"}}, {"too-short", "bc87d30", []string{"at least 8"}}, {"stopped-prefix", "51A7ED00", []string{"stopped (suspended)"}}, {"destroyed-prefix", "badc0ffe", []string{"destroyed and cannot receive messages"}}, {"self-prefix", "0bf0983d", []string{"itself"}}} {
		result := execute(backend, send(spec.id, spec.target))
		if !result.IsError {
			t.Fatalf("%s: %#v", spec.id, result)
		}
		for _, part := range spec.contains {
			if !strings.Contains(result.Message, part) {
				t.Fatalf("%s: %s", spec.id, result.Message)
			}
		}
	}
	closeResult := execute(backend, core.SubagentToolRequest{RequestID: "foreign-child-close", Action: core.SubagentToolActionCloseAgent{ChildSessionID: "c0ffee00"}})
	if !closeResult.IsError {
		t.Fatal("foreign child close allowed")
	}
	resolved, err := backend.ResolveMessageTarget(t.Context(), "C0FFEE00")
	if err != nil || resolved != foreign {
		t.Fatalf("resolved = %s, %v", resolved, err)
	}
	_, err = backend.ResolveMessageTarget(t.Context(), "deadbeef")
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous = %v", err)
	}
}
