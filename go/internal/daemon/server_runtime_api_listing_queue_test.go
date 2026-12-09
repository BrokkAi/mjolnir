package daemon

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestListingCorrelatesSpawnRequestsAndSurvivesAnUnavailableQueue(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "other-child")
	spawn := core.SubagentToolRequest{RequestID: "request-new-child", CreatedAtMs: 1, Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "audit deps", Instructions: "work"}}
	// The fixture children are settled parked, which the default listing omits.
	list := core.SubagentToolRequest{RequestID: "fresh-list", CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{IncludeParked: true}}
	backendFor := func(queueError *string) *ApiBackend {
		view := continuationTestView("parent-1", false)
		view.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{spawn})
		view.Snapshot.SubagentQueueError = queueError
		exports := newParkingTestExports(core.SessionStateParked, nil, false)
		// The daemon's records cover every stored child, not only child-1.
		for _, id := range []string{"other-child", "new-child"} {
			if record, err := store.ReadDurableSessionRecord(id); err == nil && record != nil {
				exports.records[id] = *record
			}
		}
		backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
		return &backend
	}
	observe := func(backend *ApiBackend) map[string]any {
		t.Helper()
		answer, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", list, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil || answer.persisted || answer.result.IsError {
			t.Fatalf("answer = %#v, %v", answer, err)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(answer.result.Message), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := observe(backendFor(nil))
	agents := before["agents"].([]any)
	pending := before["pending_spawns"].([]any)
	if agents[0].(map[string]any)["spawn_request_id"] != "request-other-child" || pending[0].(map[string]any)["request_id"] != spawn.RequestID || pending[0].(map[string]any)["status"] != "pending_registration" {
		t.Fatalf("before = %v", before)
	}
	if _, err := store.PrepareDelegation("parent-1", store.PreparedDelegation{Request: spawn}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDelegationResult("parent-1", core.SubagentToolResult{RequestID: spawn.RequestID, CompletedAtMs: 2, IsError: true, Message: "no worker slot"}); err != nil {
		t.Fatal(err)
	}
	failed := observe(backendFor(nil))
	row := failed["pending_spawns"].([]any)[0].(map[string]any)
	if row["status"] != "failed" || row["error"] != "no worker slot" {
		t.Fatalf("failed = %v", failed)
	}
	if err := store.AcknowledgeDelegation("parent-1", spawn.RequestID); err != nil {
		t.Fatal(err)
	}
	storeParentAndChild(t, "new-child")
	registered := observe(backendFor(nil))
	if _, ok := registered["pending_spawns"]; ok {
		t.Fatalf("registered = %v", registered)
	}
	found := false
	for _, item := range registered["agents"].([]any) {
		if item.(map[string]any)["spawn_request_id"] == spawn.RequestID {
			found = true
		}
	}
	if !found {
		t.Fatalf("registered = %v", registered)
	}
	queueError := "parent queue timed out"
	degraded := observe(backendFor(&queueError))
	if degraded["queue_status"] != "unavailable" || !reflect.DeepEqual(degraded["agents"], registered["agents"]) {
		t.Fatalf("degraded = %v, registered = %v", degraded, registered)
	}
	prepared, _, err := store.LoadDelegation("parent-1", list.RequestID)
	if err != nil || prepared != nil {
		t.Fatalf("list delegation = %#v, %v", prepared, err)
	}
	if _, err := store.PrepareDelegation("parent-1", store.PreparedDelegation{Request: list}); err != nil {
		t.Fatal(err)
	}
	previous := core.SubagentToolResult{RequestID: list.RequestID, CompletedAtMs: 3, Message: `{"agents":[]}`}
	if err := store.RecordDelegationResult("parent-1", previous); err != nil {
		t.Fatal(err)
	}
	replayed, err := backendFor(nil).executeSubagentToolDurableWithPeer(t.Context(), "parent-1", list, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !replayed.persisted || !reflect.DeepEqual(replayed.result, previous) {
		t.Fatalf("replayed = %#v, %v", replayed, err)
	}
}
