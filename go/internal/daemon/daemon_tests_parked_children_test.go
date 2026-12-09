// Port of the parked sub-agent tests of mj-daemon/src/daemon/tests.rs (dmn-t,
// slice D8): `suspending_a_parent_removes_its_parked_sub_agents_without_starting_or_warning`
// (12829), `closing_a_parked_sub_agent_stops_it_without_starting_its_worker`
// (12952) and `child_close_finishes_interrupted_cleanup_without_a_worker_or_checkpoint`
// (14406). `parked_child` is `parkedChild` in daemon_tests_fixtures_test.go.

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// parkedStored is `stored.sessions[id]`: the stored record, which must exist.
func parkedStored(t *testing.T, stored *core.StateState, id string) *core.SessionRecord {
	t.Helper()
	record := stored.Sessions.GetShared(id)
	if record == nil {
		t.Fatalf("the store has no session %s", id)
	}
	return record
}

// parkedLoadState is `load_state().unwrap()`.
func parkedLoadState(t *testing.T) core.StateState {
	t.Helper()
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// parkedMust is `.unwrap()`.
func parkedMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unwrap: %s", errorChainText(err))
	}
}

// parkedFileExists is `path.exists()`.
func parkedFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// #1161: a parent's suspend ends its parked children the way it ends live
// ones, without starting them first, and counts them as handed back, since
// a child is parked only after its parent was told its turn ended.
func TestSuspendingAParentRemovesItsParkedSubAgentsWithoutStartingOrWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedParkedTest(t) {
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parked children")
	parkedMust(t, err)
	root := t.TempDir()
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "44444444444444444444444444444444"
	// A parent with nothing to checkpoint yet, so its own suspend settles
	// without a worker to talk to.
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateProvisioning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	parkedMust(t, store.SaveSession(&parent))
	// No handback tool and no finished turn on record: only being parked
	// says this child's parent already has what it will get from it.
	parkedChild(t, root, childID, parentID, workspace.ID)
	handedBack, err := store.SubagentHasHandedBack(childID, &core.Liveness{Known: true, Liveness: nil})
	parkedMust(t, err)
	if !handedBack {
		t.Fatal("a parked child with no finished turn has not handed back")
	}
	closedID := "closed-borrower"
	closed := runtimeTestSession(closedID, workspace.ID, core.SessionStateStopped)
	closedRelation := runtimeTestSubagent(closedID, parentID)
	parkedMust(t, store.SaveSubagentSession(&closed, &closedRelation))
	item := &core.TranscriptItem{
		StableID:                  "message",
		Position:                  1,
		LatestContentEventOrdinal: nil,
		CreatedAtMs:               0,
		LastChangedAtMs:           0,
		Body:                      core.TranscriptBodySystem{Text: "closed child history"},
	}
	projection := core.MaterializedSessionEmpty(closedID)
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = fmt.Sprintf("%064x", 1)
	projection.Transcript = append(projection.Transcript, item)
	parkedMust(t, store.SaveMaterializedSession(&projection))
	dataDir := core.CurrentDataLayout().Root()
	body, err := core.SerdeJSON(item.Body)
	parkedMust(t, err)
	if _, err := store.AppendToolDetail(dataDir, closedID, item.StableID, string(body)); err != nil {
		t.Fatal(err)
	}
	detail := filepath.Join(dataDir, "tool-details", closedID+".mjtd")
	index, err := brokksessionwiki.Open()
	parkedMust(t, err)
	parkedMust(t, index.Close())

	state := testRuntimeStateLoadingTheStore(t)
	view := readyStartupView()
	view.Snapshot.Window = core.ProjectionWindowOf(&projection)
	view.Snapshot.Materialized = projection
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.publishView(closedID, view)
		return struct{}{}
	})
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	cursor := feedCursor(&replica)
	if cursor == nil {
		t.Fatal("the replica has no cursor")
	}
	reply, err := state.SessionTail(ctx, closedID, *cursor)
	parkedMust(t, err)
	if reply.Kind != wiretypes.SessionTailReplyTail {
		t.Fatalf("session tail kind = %v, want a tail", reply.Kind)
	}
	if !parkedFileExists(detail) {
		t.Fatalf("the tool detail file %s is missing", detail)
	}
	suspendCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	parkedMust(t, state.SuspendSession(suspendCtx, parentID))

	feedApply(t, &replica, feedMustChanges(t, state, cursor, false))
	reply, err = state.SessionTail(ctx, closedID, *replica.Cursor)
	parkedMust(t, err)
	if reply.Kind != wiretypes.SessionTailReplyNoTail {
		t.Fatalf("session tail kind = %v, want no tail", reply.Kind)
	}
	if _, ok := state.SessionRecord(closedID); ok {
		t.Fatal("the closed borrower's record survived the parent's suspend")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if owner.sessions.ContainsKey(closedID) {
			t.Fatal("the closed borrower kept its runtime view")
		}
		if owner.transcripts.ContainsKey(closedID) {
			t.Fatal("the closed borrower kept its transcript tail")
		}
		return struct{}{}
	})
	history, err := store.LoadMaterializedSession(closedID)
	parkedMust(t, err)
	if history != nil {
		t.Fatal("the closed borrower's conversation survived the parent's suspend")
	}
	if parkedFileExists(detail) {
		t.Fatal("the closed borrower's tool detail file survived")
	}

	stored := parkedLoadState(t)
	if got := parkedStored(t, &stored, parentID).State; got != core.SessionStateStopped {
		t.Fatalf("parent state = %v, want Stopped", got)
	}
	if stored.Sessions.ContainsKey(childID) || stored.Subagents.ContainsKey(childID) {
		t.Fatal("the parked child is removed with its parent's suspend")
	}
	stopped, err := store.LoadStoppedSubagents(parentID)
	parkedMust(t, err)
	if len(stopped) != 1 {
		t.Fatalf("stopped sub-agents = %+v, want one", stopped)
	}
	if !stopped[0].HandedBack {
		t.Fatal("a parked child is not warned about")
	}
	if parkedFileExists(filepath.Join(root, "started")) {
		t.Fatal("the parked child's worker was not started")
	}
}

// Closing a parked child ends it as closing an idle one does, so its
// parent's `wait` reads "stopped", without starting its worker first.
func TestClosingAParkedSubAgentStopsItWithoutStartingItsWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedParkedTest(t) {
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parked close")
	parkedMust(t, err)
	root := t.TempDir()
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "55555555555555555555555555555555"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parkedMust(t, store.SaveSession(&parent))
	child := parkedChild(t, root, childID, parentID, workspace.ID)
	bare, ok := child.Target.(core.TargetLocatorLocalBare)
	if !ok {
		t.Fatalf("the parked child's target is %T, want a bare target", child.Target)
	}
	workerRoot := bare.WorkerRoot

	state := testRuntimeStateLoadingTheStore(t)
	suspendCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	parkedMust(t, state.SuspendSession(suspendCtx, childID))

	stored := parkedLoadState(t)
	closed := parkedStored(t, &stored, childID)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("child state = %v, want Stopped", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("the child's private target state is not gone: %+v", closed.Target)
	}
	if !stored.Subagents.ContainsKey(childID) {
		t.Fatal("the relation does not stay")
	}
	if parkedFileExists(workerRoot) {
		t.Fatalf("the worker root %s survived", workerRoot)
	}
	if parkedFileExists(filepath.Join(root, "started")) {
		t.Fatal("the parked child's worker was not started")
	}
	if got := parkedStored(t, &stored, parentID).State; got != core.SessionStateRunning {
		t.Fatalf("parent state = %v, want Running", got)
	}
}

// Hard-won: #1384: interrupted child cleanup wrongly required a workspace checkpoint and a live worker.
func TestChildCloseFinishesInterruptedCleanupWithoutAWorkerOrCheckpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedParkedTest(t) {
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Interrupted child close")
	parkedMust(t, err)
	root := t.TempDir()
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "55555555555555555555555555555555"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parkedMust(t, store.SaveSession(&parent))
	child := parkedChild(t, root, childID, parentID, workspace.ID)
	child.State = core.SessionStateDestroying
	parkedMust(t, store.SaveSession(&child))
	state := testRuntimeStateLoadingTheStore(t)
	parkedMust(t, state.CloseSubagentRequest(ctx, childID, parentID, "retry-child-close"))
	stored := parkedLoadState(t)
	closed := parkedStored(t, &stored, childID)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("child state = %v, want Stopped", closed.State)
	}
	if closed.Checkpoint != nil {
		t.Fatalf("the child kept a checkpoint: %+v", closed.Checkpoint)
	}
	if closed.Target != nil {
		t.Fatalf("the child kept a target: %+v", closed.Target)
	}
	if !reflect.DeepEqual(*parkedStored(t, &stored, parentID), parent) {
		t.Fatalf("parent = %+v, want %+v", *parkedStored(t, &stored, parentID), parent)
	}
	if parkedFileExists(filepath.Join(root, "started")) {
		t.Fatal("a worker was started")
	}
}
