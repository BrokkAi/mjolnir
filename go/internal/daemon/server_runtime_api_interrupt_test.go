package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func legacyInterruptBackend(recovered bool) (*ApiBackend, *parkingScript) {
	view := continuationTestView("child-1", false)
	accepted := uint64(1)
	view.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "original-turn", AcceptedOrdinal: &accepted, TurnStartPosition: 2, StartedAtMs: 1}
	if recovered {
		accepted := uint64(10)
		view.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "newer-turn", AcceptedOrdinal: &accepted, TurnStartPosition: 11, StartedAtMs: 10}
	}
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 3}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, false))
	return &backend, script
}

func TestLegacyChildInterruptIsRejectedWithoutCancellingATurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, script := legacyInterruptBackend(false)
	request := core.SubagentToolRequest{RequestID: "legacy-interrupt", CreatedAtMs: 1, Action: core.SubagentToolActionLegacyInterruptAgent{ChildSessionID: "child-1"}}
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !result.IsError || !strings.Contains(result.Message, "use send_message") {
		t.Fatalf("result = %#v", result)
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("legacy interrupt submitted a command")
	}
}

func TestRecoveredLegacyInterruptIsRejectedAndCachedWithoutCancellingATurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	request := core.SubagentToolRequest{RequestID: "restart-legacy-interrupt", CreatedAtMs: 1, Action: core.SubagentToolActionLegacyInterruptAgent{ChildSessionID: "child-1"}}
	target := "original-turn"
	if _, err := store.PrepareDelegation("parent-1", store.PreparedDelegation{Request: request, TurnTarget: &target}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DelegationDelivering("parent-1", request.RequestID); err != nil {
		t.Fatal(err)
	}
	backend, script := legacyInterruptBackend(true)
	result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.result.IsError || !strings.Contains(result.result.Message, "use send_message") {
		t.Fatalf("result = %#v", result.result)
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("legacy interrupt submitted a command")
	}
	cached, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cached.result.Message != result.result.Message {
		t.Fatalf("cached = %q, first = %q", cached.result.Message, result.result.Message)
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("cached legacy interrupt submitted a command")
	}
}
