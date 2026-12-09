package daemon

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestCloseResolvesAnOwnedChildPrefixAndPersistsTheFullID(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const child = "84296e42d46364080fb92a03e559d111"
	storeParentAndChild(t, child)
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend, _ := parkedScriptedBackend(exports, "child-1")
	request := core.SubagentToolRequest{RequestID: "close-prefix", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionCloseAgent{ChildSessionID: "84296E42"}}
	result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || result.result.IsError {
		t.Fatalf("result = %#v, %v", result.result, err)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(result.result.Message), &response); err != nil {
		t.Fatal(err)
	}
	if response["child_session_id"] != child || response["closed"] != true {
		t.Fatalf("response = %v", response)
	}
	exports.mu.Lock()
	calls := append([][3]string(nil), exports.closeRequests...)
	exports.mu.Unlock()
	if !reflect.DeepEqual(calls, [][3]string{{child, "parent-1", "close-prefix"}}) {
		t.Fatalf("calls = %v", calls)
	}
	prepared, _, err := store.LoadDelegation("parent-1", "close-prefix")
	if err != nil || prepared == nil {
		t.Fatalf("prepared = %#v, %v", prepared, err)
	}
	action, ok := prepared.Request.Action.(core.SubagentToolActionCloseAgent)
	if !ok || action.ChildSessionID != child {
		t.Fatalf("action = %#v", prepared.Request.Action)
	}
}
