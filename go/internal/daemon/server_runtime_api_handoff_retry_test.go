package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type handoffSpawnExports struct {
	*oracleTestExports
	fail error
}

func (e *handoffSpawnExports) SpawnSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	if e.fail != nil {
		if isUpgradeHandoffRefusal(e.fail) {
			core.UpgradeGate().BeginDraining()
		}
		return core.SubagentRecord{}, e.fail
	}
	return e.oracleTestExports.SpawnSubagent(ctx, request)
}

type handoffCloseExports struct {
	*parkingTestExports
	fail error
}

func (e *handoffCloseExports) CloseSubagentRequest(ctx context.Context, id, parent, request string) error {
	if e.fail != nil {
		if isUpgradeHandoffRefusal(e.fail) {
			core.UpgradeGate().BeginDraining()
		}
		return e.fail
	}
	return e.parkingTestExports.CloseSubagentRequest(ctx, id, parent, request)
}

type handoffWakeExports struct{ *parkingTestExports }

func (e *handoffWakeExports) UnparkSession(ctx context.Context, id string) error {
	if e.deferUnpark.Swap(false) {
		core.UpgradeGate().BeginDraining()
		return core.UpgradeHandoffWaitingRefusal()
	}
	return e.parkingTestExports.UnparkSession(ctx, id)
}

func TestDurableOracleStartHandoffRemainsQueued(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	t.Cleanup(core.UpgradeGate().ExpireDrainForTest)
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	base := newOracleTestExports()
	exports := &handoffSpawnExports{oracleTestExports: base, fail: core.UpgradeHandoffWaitingRefusal()}
	backend := oracleTestBackend(t, base)
	backend.exports = exports
	request := askOracleRequest("handoff-start", "Choose A or B?")
	_, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	var retry *retryableDelegationError
	if !errors.As(err, &retry) {
		t.Fatalf("start = %v", err)
	}
	_, result, err := store.LoadDelegation(parent.ID, request.RequestID)
	if err != nil || result != nil {
		t.Fatalf("stored result = %v, %v", result, err)
	}
	core.UpgradeGate().ExpireDrainForTest()
	exports.fail = nil
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError || len(oracleTestChildren(t, parent.ID)) != 1 {
		t.Fatalf("replay = %v, %v", response.result, err)
	}
}
func TestDurableBorrowedCloseHandoffRemainsQueued(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	t.Cleanup(core.UpgradeGate().ExpireDrainForTest)
	const child = "84296e42d46364080fb92a03e559d111"
	storeParentAndChild(t, child)
	exports := &handoffCloseExports{parkingTestExports: newParkingTestExports(core.SessionStateRunning, nil, false), fail: core.UpgradeHandoffWaitingRefusal()}
	backend := closeDryRunBackend(exports)
	request := core.SubagentToolRequest{RequestID: "handoff-close", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionCloseAgent{ChildSessionID: child}}
	_, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	var retry *retryableDelegationError
	if !errors.As(err, &retry) {
		t.Fatalf("close = %v", err)
	}
	_, result, err := store.LoadDelegation("parent-1", request.RequestID)
	if err != nil || result != nil {
		t.Fatalf("stored result = %v, %v", result, err)
	}
	core.UpgradeGate().ExpireDrainForTest()
	exports.fail = nil
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError || len(exports.closeRequests) != 1 {
		t.Fatalf("replay = %v, %v, calls %v", response.result, err, exports.closeRequests)
	}
	exports.fail = core.RefusalUnusablef("ordinary refusal")
	request.RequestID = "ordinary-close-refusal"
	response, err = backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !response.result.IsError {
		t.Fatalf("ordinary refusal = %v, %v", response.result, err)
	}
	_, result, err = store.LoadDelegation("parent-1", request.RequestID)
	if err != nil || result == nil {
		t.Fatalf("ordinary refusal result = %v, %v", result, err)
	}
}

func TestDurablePeerWakeHandoffRemainsQueued(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	t.Cleanup(core.UpgradeGate().ExpireDrainForTest)
	storeParentAndChild(t, "child-1")
	peer := apiParentRecord("peer-1", "peer")
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	parked := apiParentRecord("child-1", "helper")
	parked.State = core.SessionStateParked
	if err := store.SaveSession(&parked); err != nil {
		t.Fatal(err)
	}
	base := newParkingTestExports(core.SessionStateParked, nil, true)
	exports := &handoffWakeExports{base}
	exports.protocol = core.RelaySessionMessageProtocol
	exports.deferUnpark.Store(true)
	backend, _ := parkedScriptedBackend(base, "child-1")
	backend.exports = exports
	request := core.SubagentToolRequest{RequestID: "handoff-peer", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "hello"}}
	_, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "peer-1", request, core.PeerEvidenceFromMailbox(false), nil)
	var retry *retryableDelegationError
	if !errors.As(err, &retry) {
		t.Fatalf("peer wake = %v", err)
	}
	_, result, err := store.LoadDelegation("peer-1", request.RequestID)
	if err != nil || result != nil {
		t.Fatalf("stored result = %v, %v", result, err)
	}
	core.UpgradeGate().ExpireDrainForTest()
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "peer-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError {
		t.Fatalf("replay = %v, %v", response.result, err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("messages = %v, %v", pending, err)
	}
}

func TestDurableOrchestratorHandoffInterruptsConfiguredGit(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	root, err := core.Canonicalize(t.TempDir())
	resumeMust(t, err)
	store.TestGit(root, []string{"init", "--quiet"})
	f := configuredCapacityCommitFixture(t, core.SessionStateRunning, func(config *core.Config, _ *core.SessionRecord) {
		config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
		config.ReplaceBundle("saved", core.ProjectBundle{PrimaryRepo: "saved", Repositories: []core.ProjectRepository{{ID: "saved", Destination: "saved", Local: &root}}})
	})
	before := restoreConfigContents(t)
	parent := f.session.ID
	backend := NewApiBackend(f.state.sessionManager.Client(), f.state.SessionState, delegationExports{f.state})
	request := core.SubagentToolRequest{RequestID: "spawn", Action: core.SubagentToolActionSpawnOrchestrator{
		TaskName: "orchestrate", Instructions: "coordinate", Target: ptrTo("podman"),
		Repos: &[]string{"https://github.com/example/p1.git"},
	}}
	_, err = store.PrepareDelegation(parent, store.PreparedDelegation{Request: request, Spawn: &store.PreparedSpawn{ProfileID: "codex", Model: "test", Prompt: "work"}})
	resumeMust(t, err)
	execute := func() (delegationResult, error) {
		return backend.executeSubagentToolDurableWithPeer(t.Context(), parent, request, core.PeerEvidenceFromMailbox(false), nil)
	}
	err = drainDuringGit(t, root, func() error {
		_, err := execute()
		return err
	})
	var retry *retryableDelegationError
	if !errors.As(err, &retry) {
		t.Fatalf("expected retryable handoff, got %v", err)
	}
	prepared, result, err := store.LoadDelegation(parent, request.RequestID)
	resumeMust(t, err)
	if prepared == nil || result != nil {
		t.Fatalf("expected queued spawn, got %v, %v", prepared, result)
	}
	catalog, err := store.ReadProjectCatalog()
	resumeMust(t, err)
	state, err := store.LoadState()
	resumeMust(t, err)
	if state.Sessions.Len() != 1 || len(catalog.Projects) != 0 || len(catalog.Locations) != 0 || restoreConfigContents(t) != before {
		t.Fatalf("interrupted spawn changed settings or left %d sessions and catalog %+v", state.Sessions.Len(), catalog)
	}
	for range 2 {
		response, err := execute()
		if err != nil || response.result.IsError || !response.persisted {
			t.Fatalf("replay = %v, %v", response, err)
		}
	}
	children, err := store.ListSubagents(parent)
	resumeMust(t, err)
	if len(children) != 1 {
		t.Fatalf("replay registered %d children", len(children))
	}
}
