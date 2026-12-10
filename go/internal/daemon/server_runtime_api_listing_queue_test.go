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
	list := core.SubagentToolRequest{RequestID: "fresh-list", CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}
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

// A spawn_request_id lookup loads only that spawn's delegation: the
// other pending spawn's stored preparation is corrupt below, so the
// lookup succeeds only if it is never read, while the unfiltered
// listing (which reads both) fails on it.
func TestListingBySpawnRequestIDLoadsOnlyThatPendingSpawn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "other-child")
	spawnA := core.SubagentToolRequest{RequestID: "request-a", CreatedAtMs: 1, Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "task a", Instructions: "work"}}
	spawnB := core.SubagentToolRequest{RequestID: "request-b", CreatedAtMs: 2, Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "task b", Instructions: "work"}}
	backendFor := func() *ApiBackend {
		view := continuationTestView("parent-1", false)
		view.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{spawnA, spawnB})
		exports := newParkingTestExports(core.SessionStateParked, nil, false)
		if record, err := store.ReadDurableSessionRecord("other-child"); err == nil && record != nil {
			exports.records["other-child"] = *record
		}
		backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
		return &backend
	}
	if _, err := store.PrepareDelegation("parent-1", store.PreparedDelegation{Request: spawnB}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDelegationResult("parent-1", core.SubagentToolResult{RequestID: spawnB.RequestID, CompletedAtMs: 2, IsError: true, Message: "no worker slot"}); err != nil {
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
	if _, err := connection.Exec(`UPDATE delegation_effects SET prepared_json = '{"request":{"request_id":123}}'
         WHERE parent_session_id = 'parent-1' AND request_id = 'request-b'`); err != nil {
		t.Fatal(err)
	}
	list := func(id string, spawnID *string) core.SubagentToolResult {
		t.Helper()
		return backendFor().executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{SpawnRequestID: spawnID}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	text := func(v string) *string { return &v }
	parse := func(answer core.SubagentToolResult) map[string]any {
		t.Helper()
		if answer.IsError {
			t.Fatalf("listing failed: %s", answer.Message)
		}
		var listing map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &listing); err != nil {
			t.Fatal(err)
		}
		return listing
	}

	listing := parse(list("list-a", text("request-a")))
	pending, ok := listing["pending_spawns"].([]any)
	if !ok || len(pending) != 1 || pending[0].(map[string]any)["request_id"] != "request-a" || pending[0].(map[string]any)["status"] != "pending_registration" {
		t.Fatalf("lookup A pending_spawns = %v, want only request-a pending_registration", listing["pending_spawns"])
	}
	listing = parse(list("list-unknown", text("request-unknown")))
	if _, ok := listing["pending_spawns"]; ok {
		t.Fatalf("unknown lookup pending_spawns = %v, want absent", listing["pending_spawns"])
	}
	if answer := list("list-all", nil); !answer.IsError {
		t.Fatalf("unfiltered listing succeeded despite corrupt request-b delegation: %s", answer.Message)
	}
}

// A child_session_id lookup skips pending spawns entirely: a pending
// spawn has no child id and can never match, so no delegation is
// loaded for any of them and no pending_spawns are returned. The
// corrupt request-b delegation below proves it is never read (the
// unfiltered listing, which reads it, fails).
func TestListingByChildSessionIDSkipsPendingSpawns(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "other-child")
	spawnA := core.SubagentToolRequest{RequestID: "request-a", CreatedAtMs: 1, Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "task a", Instructions: "work"}}
	spawnB := core.SubagentToolRequest{RequestID: "request-b", CreatedAtMs: 2, Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "task b", Instructions: "work"}}
	backendFor := func() *ApiBackend {
		view := continuationTestView("parent-1", false)
		view.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{spawnA, spawnB})
		exports := newParkingTestExports(core.SessionStateParked, nil, false)
		if record, err := store.ReadDurableSessionRecord("other-child"); err == nil && record != nil {
			exports.records["other-child"] = *record
		}
		backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
		return &backend
	}
	if _, err := store.PrepareDelegation("parent-1", store.PreparedDelegation{Request: spawnB}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDelegationResult("parent-1", core.SubagentToolResult{RequestID: spawnB.RequestID, CompletedAtMs: 2, IsError: true, Message: "no worker slot"}); err != nil {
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
	if _, err := connection.Exec(`UPDATE delegation_effects SET prepared_json = '{"request":{"request_id":123}}'
         WHERE parent_session_id = 'parent-1' AND request_id = 'request-b'`); err != nil {
		t.Fatal(err)
	}
	list := func(id string, action core.SubagentToolActionListAgents) core.SubagentToolResult {
		t.Helper()
		return backendFor().executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: action}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	parse := func(answer core.SubagentToolResult) map[string]any {
		t.Helper()
		if answer.IsError {
			t.Fatalf("listing failed: %s", answer.Message)
		}
		var listing map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &listing); err != nil {
			t.Fatal(err)
		}
		return listing
	}

	childID := "other-child"
	listing := parse(list("list-child", core.SubagentToolActionListAgents{ChildSessionID: &childID}))
	if _, ok := listing["pending_spawns"]; ok {
		t.Fatalf("child lookup pending_spawns = %v, want absent", listing["pending_spawns"])
	}
	found := listing["agents"].([]any)
	if len(found) != 1 || found[0].(map[string]any)["child_session_id"] != "other-child" {
		t.Fatalf("child lookup agents = %v, want only other-child", listing["agents"])
	}
	if answer := list("list-all", core.SubagentToolActionListAgents{}); !answer.IsError {
		t.Fatalf("unfiltered listing succeeded despite corrupt request-b delegation: %s", answer.Message)
	}
}
