// Port of the inline test module `tests` of
// mj-daemon/src/daemon/verdicts.rs, with its test-only `project`.

package daemon

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// verdProject is the test-only `project` of verdicts.rs: the activity
// verdicts, then the person stamp.
func verdProject(runtime *wiretypes.RuntimeProjection, previous *wiretypes.RuntimeProjection, committed *store.CommittedState, previousCommitted *store.CommittedState) {
	projectActivity(runtime, previous, committed, previousCommitted)
	stampNeedsPerson(runtime, previous)
}

func verdNative(id string, cancellable bool, state core.NativeAgentState) core.NativeAgentSummary {
	return core.NativeAgentSummary{
		Agent: core.NativeAgent{
			OwnerSessionID: "parent",
			SessionID:      id,
			State:          state,
			Capabilities:   core.NativeAgentCapabilities{Cancel: cancellable},
			Name:           id,
		},
		GenerationOrdinal: 1,
	}
}

// verdictOf is `capture.verdicts[id]`, which panics when absent.
func verdictOf(t *testing.T, capture *wiretypes.RuntimeProjection, id string) wiretypes.SessionVerdict {
	t.Helper()
	verdict := capture.Verdicts.GetShared(id)
	if verdict == nil {
		t.Fatalf("no verdict for %s", id)
	}
	return *verdict
}

func TestRetainedMoveDoesNotMaskDestroyRecovery(t *testing.T) {
	const id = "interrupted"
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateError)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: "/interrupted"}
	record.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	var capture wiretypes.RuntimeProjection
	capture.Records.Insert(id, record)
	capture.EnvironmentOwners.Insert(id, id)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if !verdictOf(t, &capture, id).PushBranch.Offered() {
		t.Fatal("an Error session with a live checkout should allow Push without a worker")
	}

	before := capture
	capture.Moves.Insert(id, retainedStartupTestMove(&record))
	verdProject(&capture, &before, nil, nil)
	if transition := verdictOf(t, &capture, id).Transition; transition == nil || *transition != core.SessionTransitionKindMoving {
		t.Fatal("the active Move should supply the transition before Destroy")
	}

	before = capture
	var committed store.CommittedState
	committed.RecoveryHolds.Insert(id, core.RecoveryHoldFailedDestroy)
	verdProject(&capture, &before, &committed, nil)
	verdict := verdictOf(t, &capture, id)
	if verdict.Transition != nil || verdict.Working || !verdict.RecoveryHold().DestroyOnly() || verdict.Resume.Offered() || verdict.MoveRetry {
		t.Errorf("expected only Destroy recovery, got %+v", verdict)
	}
	if !verdict.LiveCheckout || verdict.PushBranch != wiretypes.SessionOfferHidden {
		t.Errorf("retained Move checkout should hide Push, live=%v offer=%v", verdict.LiveCheckout, verdict.PushBranch)
	}
	for kind, want := range map[wiretypes.RuntimeLifecycleKind]core.SessionTransitionKind{
		wiretypes.RuntimeLifecycleKindForceDestroy: core.SessionTransitionKindDestroying,
		wiretypes.RuntimeLifecycleKindStopSubagent: core.SessionTransitionKindStopping,
	} {
		before = capture
		capture.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{{SessionID: id, Kind: kind}}
		verdProject(&capture, &before, &committed, &committed)
		verdict = verdictOf(t, &capture, id)
		if verdict.Transition == nil || *verdict.Transition != want || verdict.PushBranch != wiretypes.SessionOfferTransitioning {
			t.Errorf("%v should show %v", kind, want)
		}
	}
	if move := capture.Moves.GetShared(id); move == nil || !move.IsActive() {
		t.Fatal("lost the Move retained for Destroy")
	}
	before = capture
	capture.Metadata.Lifecycles = nil
	capture.Moves.Remove(id)
	verdProject(&capture, &before, &committed, &committed)
	if !verdictOf(t, &capture, id).PushBranch.Offered() {
		t.Fatal("Destroy recovery alone should not block Push from a remaining checkout")
	}
}

func verdInsertRunningSession(capture *wiretypes.RuntimeProjection, id string) {
	capture.Records.Insert(id, runtimeTestSession(id, "default", core.SessionStateRunning))
	live := runtimeTestOperational(id)
	live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
	capture.Sessions.Insert(id, operationalView(id, live))
}

func verdSubagentLink(parent string, child string) core.SubagentMetadata {
	return core.SubagentMetadata{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  child,
		ParentSessionID: parent,
		ProfileID:       "default",
	}
}

func verdInsertManagedChild(capture *wiretypes.RuntimeProjection) {
	verdInsertRunningSession(capture, "child")
	capture.Subagents.Insert("child", verdSubagentLink("parent", "child"))
}

func verdInsertSubagentLink(capture *wiretypes.RuntimeProjection, parent string, child string) {
	capture.Subagents.Insert(child, verdSubagentLink(parent, child))
}

func verdStoreParentAndChild(t *testing.T) {
	t.Helper()
	parent := apiParentRecord("parent", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := apiParentRecord("child", "helper")
	relation := core.SubagentRecord{
		Kind: core.SubagentKindWorker, ChildSessionID: "child", ParentSessionID: "parent",
		TaskName: "task", ProfileID: "helper", InitialPrompt: "work", RequestKey: "child",
		CreatedAt: "2026-11-21T00:00:00Z",
	}
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
}

func verdQuietInterrupts(t *testing.T) map[string]string {
	t.Helper()
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	rows, err := connection.Query("SELECT command_id, turn_id FROM descendant_interrupts WHERE child_id = ?1", "child")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	intents := map[string]string{}
	for rows.Next() {
		var commandID, turnID string
		if err := rows.Scan(&commandID, &turnID); err != nil {
			t.Fatal(err)
		}
		intents[commandID] = turnID
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return intents
}

func verdInsertActivePromptSession(capture *wiretypes.RuntimeProjection, id string, promptID string, turnControls core.TurnControls) {
	capture.Records.Insert(id, runtimeTestSession(id, "default", core.SessionStateRunning))
	live := runtimeTestOperational(id)
	live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: promptID, CreatedAtMs: 1, StartedAtMs: 1}
	live.TurnControls = &turnControls
	capture.Sessions.Insert(id, operationalView(id, live))
}

// verdSetBusy is the `set_busy` closure of the suspend test.
func verdSetBusy(t *testing.T, capture *wiretypes.RuntimeProjection, id string, busy bool) {
	t.Helper()
	editOperational(t, capture, id, func(live *core.RelayOperationalState) {
		live.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
		live.HarnessTurn = nil
		if busy {
			live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
		}
	})
}

// verdJoinSubmissions is `tokio::join!(calls..., manager.answer_submissions(
// failures))`: the calls run beside the manager answering what they submit,
// and every call has returned when it does.
func verdJoinSubmissions(manager *testRemoteManager, failures []client.SubmitFailure, calls ...func()) []acceptedSubmission {
	var group sync.WaitGroup
	for _, call := range calls {
		group.Add(1)
		go func() {
			defer group.Done()
			call()
		}()
	}
	done := make(chan struct{})
	go func() {
		group.Wait()
		close(done)
	}()
	accepted := manager.answerSubmissionsUntil(failures, done)
	<-done
	return accepted
}

// verdJoinHeldSubmissions is verdJoinSubmissions, but it answers nothing until
// no submission has arrived for 300 ms. Rust's `tokio::join!` polls the
// first caller up to its submission and the second one into the in-flight
// entry before the manager is polled at all; goroutines have no such order,
// so the replies are held until every caller has had the quiet period to
// join the leader's in-flight submission (a caller that did not would submit
// a second command, which the tests count).
func verdJoinHeldSubmissions(manager *testRemoteManager, failures []client.SubmitFailure, calls ...func()) []acceptedSubmission {
	var group sync.WaitGroup
	for _, call := range calls {
		group.Add(1)
		go func() {
			defer group.Done()
			call()
		}()
	}
	var held []sessionruntime.RemoteSessionRequestSubmit
	for {
		ctx, cancel := context.WithTimeout(manager.t.Context(), 300*time.Millisecond)
		request, ok := manager.requests.Recv(ctx)
		cancel()
		if !ok {
			break
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestSubmit:
			held = append(held, request)
		case sessionruntime.RemoteSessionRequestStopBackgroundTask:
			manager.stoppedTasks = append(manager.stoppedTasks, request.BackgroundTaskID)
			request.Reply.Send(nil)
		default:
		}
	}
	var accepted []acceptedSubmission
	for _, request := range held {
		reply := sessionruntime.ClientSubmitReply{Ordinal: 99}
		if len(failures) > 0 {
			failure := failures[0]
			failures = failures[1:]
			reply = sessionruntime.ClientSubmitReply{Failure: &failure}
		}
		request.Reply.Send(reply)
		accepted = append(accepted, acceptedSubmission{request.SessionID, request.CommandID, request.Command})
	}
	group.Wait()
	return accepted
}

func TestRetainedNativeChildrenOnlyCountAsWorkingWhenRunning(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	verdInsertRunningSession(&capture, "parent")
	for _, entry := range []struct {
		id    string
		state core.NativeAgentState
	}{
		{"active", core.NativeAgentStateRunning},
		{"finished", core.NativeAgentStateCompleted},
		{"failed", core.NativeAgentStateFailed},
	} {
		child := verdNative(entry.id, true, entry.state)
		capture.NativeAgents.Insert(child.Agent.ViewID(), child)
	}
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if got := verdictOf(t, &capture, "parent").WorkingChildren; got != 1 {
		t.Fatalf("working children = %d, want 1", got)
	}
	if got, want := unfinishedSuspendChildren(&capture, "parent"), []string{core.ViewID("parent", "active")}; !slices.Equal(got, want) {
		t.Fatalf("unfinished suspend children = %v, want %v", got, want)
	}

	before := capture
	capture.Records.GetMut("parent").LastProfile = "destination-profile"
	retained := verdNative("active", true, core.NativeAgentStateDisconnected)
	id := retained.Agent.ViewID()
	capture.NativeAgents.Insert(id, retained)
	verdProject(&capture, &before, nil, nil)
	if got := verdictOf(t, &capture, "parent").WorkingChildren; got != 0 {
		t.Fatalf("working children = %d, want 0", got)
	}
	if got := unfinishedSuspendChildren(&capture, "parent"); len(got) != 0 {
		t.Fatalf("unfinished suspend children = %v, want none", got)
	}

	before = capture
	active := capture.NativeAgents.GetMut(id)
	active.Agent.State = core.NativeAgentStateRunning
	active.Agent.Availability = core.NativeAgentAvailabilityAvailable
	verdProject(&capture, &before, nil, nil)
	if got := verdictOf(t, &capture, "parent").WorkingChildren; got != 1 {
		t.Fatalf("working children = %d, want 1", got)
	}

	before = capture
	descendant := verdNative("descendant", true, core.NativeAgentStateRunning)
	parent := "finished"
	descendant.Agent.ParentSessionID = &parent
	capture.NativeAgents.Insert(descendant.Agent.ViewID(), descendant)
	verdProject(&capture, &before, nil, nil)
	if got, want := unfinishedSuspendChildren(&capture, "parent"), []string{id, core.ViewID("parent", "descendant")}; !slices.Equal(got, want) {
		t.Fatalf("unfinished suspend children = %v, want %v", got, want)
	}
}

func TestSuspendNamesTheUnfinishedDescendantNotTheBranchThatHandedBack(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	capture.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
	for _, id := range []string{"parent", "child", "grandchild", "sibling"} {
		verdInsertRunningSession(&capture, id)
		capture.Sessions.GetMut(id).Connected = true
		verdSetBusy(t, &capture, id, false)
		capture.EnvironmentOwners.Insert(id, "parent")
	}
	capture.Records.GetMut("child").State = core.SessionStateParked
	verdInsertSubagentLink(&capture, "parent", "child")
	verdInsertSubagentLink(&capture, "parent", "sibling")
	verdInsertSubagentLink(&capture, "child", "grandchild")
	var previous wiretypes.RuntimeProjection
	var observed [][]string
	for _, busy := range []struct{ grandchild, sibling bool }{{false, false}, {true, false}, {true, true}} {
		verdSetBusy(t, &capture, "grandchild", busy.grandchild)
		verdSetBusy(t, &capture, "sibling", busy.sibling)
		verdProject(&capture, &previous, nil, nil)
		observed = append(observed, unfinishedSuspendChildren(&capture, "parent"))
		previous = capture
	}
	// Parked and idle children stay silent; a busy grandchild is named
	// without its finished parent, beside any other unfinished branch
	// and in a stable order.
	want := [][]string{{}, {"grandchild"}, {"grandchild", "sibling"}}
	if len(observed) != len(want) {
		t.Fatalf("observed %v, want %v", observed, want)
	}
	for i := range want {
		if !slices.Equal(observed[i], want[i]) {
			t.Fatalf("observed %v, want %v", observed, want)
		}
	}
}

func TestNativeDescendantAliasesAreDeduplicatedWithinEachOwner(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	verdInsertRunningSession(&capture, "parent")
	verdInsertManagedChild(&capture)
	capture.Subagents.GetMut("child").Kind = core.SubagentKindOracle
	for _, entry := range []struct {
		id     string
		owner  string
		parent *string
	}{
		{"direct", "parent", nil},
		{"direct-alias", "parent", nil},
		{"nested-alias", "parent", new("direct")},
		{"another-owner", "child", nil},
	} {
		agent := verdNative(entry.id, true, core.NativeAgentStateRunning)
		agent.Agent.OwnerSessionID = entry.owner
		agent.Agent.ParentSessionID = entry.parent
		stable := "shared"
		agent.Agent.StableID = &stable
		capture.NativeAgents.Insert(agent.Agent.ViewID(), agent)
	}

	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	parent := verdictOf(t, &capture, "parent")
	if parent.WorkingDescendants != 2 || parent.WorkingChildren != 2 || parent.UnfinishedChildren != 2 {
		t.Fatalf("parent verdict = descendants %d, children %d, unfinished %d; want 2, 2, 2",
			parent.WorkingDescendants, parent.WorkingChildren, parent.UnfinishedChildren)
	}

	previous := capture
	capture.NativeAgents.Remove(core.ViewID("parent", "direct-alias"))
	verdProject(&capture, &previous, nil, nil)
	parent = verdictOf(t, &capture, "parent")
	if parent.WorkingDescendants != 2 || parent.WorkingChildren != 2 {
		t.Fatalf("parent verdict = descendants %d, children %d; want 2, 2", parent.WorkingDescendants, parent.WorkingChildren)
	}
}

func TestAParkedIntermediateRollsUpOnlyCurrentDescendantWork(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	capture.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
	for _, id := range []string{"parent", "child", "grandchild"} {
		verdInsertRunningSession(&capture, id)
		capture.Sessions.GetMut(id).Connected = true
		verdSetBusy(t, &capture, id, false)
	}
	capture.Records.GetMut("child").State = core.SessionStateParked
	verdInsertSubagentLink(&capture, "parent", "child")
	verdInsertSubagentLink(&capture, "child", "grandchild")
	capture.Subagents.GetMut("grandchild").Kind = core.SubagentKindReviewer
	materialized := core.MaterializedSessionEmpty("parent")
	unread := uint64(10)
	window := core.ProjectionWindow{LatestUnreadEventOrdinal: &unread}
	capture.Transcripts.Insert("parent", wiretypes.SessionTailOf(&materialized, &window, 0))

	var previous wiretypes.RuntimeProjection
	for _, busy := range []bool{false, true, false} {
		verdSetBusy(t, &capture, "grandchild", busy)
		projectActivity(&capture, &previous, nil, nil)
		update(&previous, &capture, nil)
		stampNeedsPerson(&capture, &previous)

		count := 0
		if busy {
			count = 1
		}
		for _, id := range []string{"parent", "child"} {
			verdict := verdictOf(t, &capture, id)
			if !verdict.OwnIdle {
				t.Fatalf("%s is not idle (busy=%v)", id, busy)
			}
			if verdict.SubtreeIdle == busy {
				t.Fatalf("%s subtree idle = %v with busy=%v", id, verdict.SubtreeIdle, busy)
			}
			if verdict.Working != busy {
				t.Fatalf("%s working = %v, want %v", id, verdict.Working, busy)
			}
			if verdict.WorkingDescendants != count {
				t.Fatalf("%s working descendants = %d, want %d", id, verdict.WorkingDescendants, count)
			}
			if verdict.UnfinishedChildren != count {
				t.Fatalf("%s unfinished children = %d, want %d", id, verdict.UnfinishedChildren, count)
			}
			want := core.SessionAttentionIdle
			switch {
			case busy:
				want = core.SessionAttentionWorking
			case id == "parent":
				want = core.SessionAttentionUnread
			}
			if got := capture.Metadata.SessionAttention.GetShared(id); got == nil || *got != want {
				t.Fatalf("%s attention = %v, want %v (busy=%v)", id, got, want, busy)
			}
		}
		if got := verdictOf(t, &capture, "parent").WorkingChildren; got != count {
			t.Fatalf("parent working children = %d, want %d", got, count)
		}
		if got := verdictOf(t, &capture, "child").WorkingChildren; got != 0 {
			t.Fatalf("child working children = %d, want 0", got)
		}
		if got := verdictOf(t, &capture, "parent").NeedsPerson; got != !busy {
			t.Fatalf("parent needs person = %v, want %v", got, !busy)
		}
		previous = capture
	}
}

func TestInterruptAllOfferAndExecutionCoverTheOnlyCancellableNativeChild(t *testing.T) {
	manager := newTestRemoteManager(t, "parent")
	isolateTestStore(t)
	runtime := testRuntimeStateWithManager(t, manager)
	var capture wiretypes.RuntimeProjection
	capture.Records.Insert("parent", runtimeTestSession("parent", "default", core.SessionStateRunning))
	for _, summary := range []core.NativeAgentSummary{
		verdNative("running", true, core.NativeAgentStateRunning),
		verdNative("finished", true, core.NativeAgentStateCancelled),
		verdNative("unsupported", false, core.NativeAgentStateRunning),
	} {
		capture.NativeAgents.Insert(summary.Agent.ViewID(), summary)
	}
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	scoped := capture.ForSubagentParents(map[string]struct{}{})
	scopedParent := scoped.Verdicts.GetShared("parent")
	if scopedParent == nil || !scopedParent.Equal(verdictOf(t, &capture, "parent")) {
		t.Fatalf("scoped verdict = %+v, want %+v", scopedParent, verdictOf(t, &capture, "parent"))
	}
	if parent := verdictOf(t, &capture, "parent"); !parent.InterruptAll || parent.InterruptCount != 1 {
		t.Fatalf("parent interrupt all = %v, count = %d; want true, 1", parent.InterruptAll, parent.InterruptCount)
	}
	var result client.InterruptAllResult
	var outcomeErr error
	commands := verdJoinSubmissions(manager, nil, func() {
		result, outcomeErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if result.Requested != 1 || len(result.Failures) != 0 {
		t.Fatalf("result = %+v, want one request and no failures", result)
	}
	if len(commands) != 0 {
		t.Fatalf("commands = %v, want none", commands)
	}
	if !slices.Equal(manager.stoppedTasks, []string{"native-agent:running"}) {
		t.Fatalf("stopped tasks = %v", manager.stoppedTasks)
	}

	before := capture
	finished := verdNative("running", true, core.NativeAgentStateCancelled)
	capture.NativeAgents.Insert(finished.Agent.ViewID(), finished)
	verdProject(&capture, &before, nil, nil)
	if verdictOf(t, &capture, "parent").InterruptAll {
		t.Fatal("interrupt all is still offered with no running native child")
	}

	before = capture
	live := runtimeTestOperational("parent")
	one := int64(1)
	live.Activity = core.ActivityState{Kind: core.ActivityStateTool, ToolCallID: "standalone-tool", StartedAtMs: &one}
	capture.Sessions.Insert("parent", operationalView("parent", live))
	verdProject(&capture, &before, nil, nil)
	parent := verdictOf(t, &capture, "parent")
	if !parent.ActiveWork || !parent.Unfinished || parent.InterruptAll {
		t.Fatalf("parent = active work %v, unfinished %v, interrupt all %v; want true, true, false",
			parent.ActiveWork, parent.Unfinished, parent.InterruptAll)
	}

	for _, activity := range []core.ActivityState{
		{Kind: core.ActivityStateExpecting, SinceMs: &one},
		{Kind: core.ActivityStateGoal},
	} {
		before := capture
		editOperational(t, &capture, "parent", func(live *core.RelayOperationalState) { live.Activity = activity })
		verdProject(&capture, &before, nil, nil)
		parent := verdictOf(t, &capture, "parent")
		if parent.ActiveWork || parent.Unfinished {
			t.Fatalf("%s: parent active work %v, unfinished %v; want false, false", activity.Kind, parent.ActiveWork, parent.Unfinished)
		}
	}
}

func TestBorrowedRecoveryCopyDoesNotOfferResume(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	for _, id := range []string{"parent", "child"} {
		record := runtimeTestSession(id, "default", core.SessionStateStopped)
		record.Checkpoint = &core.CheckpointMetadata{}
		capture.Records.Insert(id, record)
		capture.EnvironmentOwners.Insert(id, "parent")
	}
	verdInsertSubagentLink(&capture, "parent", "child")
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if got := verdictOf(t, &capture, "child"); got.Resume != wiretypes.SessionOfferNoRecoveryCopy || got.RecoveryAvailable {
		t.Errorf("borrowed resume = %v, recovery available = %v", got.Resume, got.RecoveryAvailable)
	}
	if got := verdictOf(t, &capture, "parent"); got.Resume != wiretypes.SessionOfferReady || !got.RecoveryAvailable {
		t.Errorf("owner resume = %v, recovery available = %v", got.Resume, got.RecoveryAvailable)
	}
	before := capture
	child := capture.Records.GetMut("child")
	child.State = core.SessionStateError
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: t.TempDir()}
	verdProject(&capture, &before, nil, nil)
	if got := verdictOf(t, &capture, "child"); got.Resume != wiretypes.SessionOfferReady || !got.RecoveryAvailable {
		t.Errorf("repair resume = %v, recovery available = %v", got.Resume, got.RecoveryAvailable)
	}
}

// Hard-won: #2378: Restart was offered in states whose worker it cannot reach.
func TestMirrorOnlyErrorSessionOffersRecovery(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	record := runtimeTestSession("mirror", "default", core.SessionStateError)
	record.Target = nil
	record.Checkpoint = nil
	capture.Records.Insert("mirror", record)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if got := verdictOf(t, &capture, "mirror").Resume; got != wiretypes.SessionOfferNoRecoveryCopy {
		t.Fatalf("resume = %v, want NoRecoveryCopy", got)
	}
	before := capture
	zero := int64(0)
	capture.Records.GetMut("mirror").PublishedMirrorAtMs = &zero
	verdProject(&capture, &before, nil, nil)
	mirror := verdictOf(t, &capture, "mirror")
	if mirror.Resume != wiretypes.SessionOfferReady || mirror.Restart != wiretypes.SessionOfferHidden {
		t.Fatalf("resume = %v, restart = %v; want Ready, Hidden", mirror.Resume, mirror.Restart)
	}
	encoded, err := json.Marshal(capture)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	wireVerdict := wire["verdicts"].(map[string]any)["mirror"].(map[string]any)
	if got, ok := wireVerdict["published_mirror_at_ms"].(float64); !ok || got != 0 {
		t.Fatalf("published_mirror_at_ms = %v, want 0", wireVerdict["published_mirror_at_ms"])
	}
	if wireVerdict["recovery_available"] != true {
		t.Fatalf("recovery_available = %v, want true", wireVerdict["recovery_available"])
	}
	if _, present := wire["records"].(map[string]any)["mirror"].(map[string]any)["published_mirror_at_ms"]; present {
		t.Fatal("the record carries published_mirror_at_ms")
	}
	var decoded wiretypes.RuntimeProjection
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Verdicts.GetShared("mirror"); got == nil || got.PublishedMirrorAtMs == nil || *got.PublishedMirrorAtMs != 0 {
		t.Fatalf("decoded verdict = %+v, want published_mirror_at_ms 0", got)
	}
	before = capture
	capture.Records.GetMut("mirror").State = core.SessionStateStopped
	verdProject(&capture, &before, nil, nil)
	// Restart needs the environment a stopped session gave up (#2352).
	stopped := verdictOf(t, &capture, "mirror")
	if stopped.Resume != wiretypes.SessionOfferReady || stopped.Restart != wiretypes.SessionOfferHidden {
		t.Fatalf("stopped: resume = %v, restart = %v; want Ready, Hidden", stopped.Resume, stopped.Restart)
	}
	before = capture
	capture.Records.GetMut("mirror").State = core.SessionStateParked
	capture.Records.GetMut("mirror").PublishedMirrorAtMs = nil
	verdProject(&capture, &before, nil, nil)
	if got := verdictOf(t, &capture, "mirror").Restart; got != wiretypes.SessionOfferReady {
		t.Fatalf("parked without a recovery copy: restart = %v, want Ready", got)
	}
	// A recorded failure ends the transition these states otherwise show.
	failure := "the launch failed"
	for _, state := range []core.SessionState{core.SessionStateProvisioning, core.SessionStateStartupCleanup, core.SessionStateDestroying} {
		before = capture
		capture.Records.GetMut("mirror").State = state
		capture.Records.GetMut("mirror").LastError = &failure
		verdProject(&capture, &before, nil, nil)
		if got := verdictOf(t, &capture, "mirror").Restart; got != wiretypes.SessionOfferHidden {
			t.Fatalf("failed %s: restart = %v, want Hidden", state, got)
		}
	}
}

// A running goal needs a worker target. An older worker may have none.
func TestSingleInterruptExcludesUntargetableAutonomousGoal(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	manager := newTestRemoteManager(t, "parent", "child")
	runtime := testRuntimeStateWithManager(t, manager)
	var capture wiretypes.RuntimeProjection
	capture.Records.Insert("parent", runtimeTestSession("parent", "default", core.SessionStateRunning))
	live := runtimeTestOperational("parent")
	turnID := "goal"
	live.Goal.Execution = &core.GoalExecution{Version: 1, Status: "running", TurnID: &turnID}
	capture.Sessions.Insert("parent", operationalView("parent", live))
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	parent := verdictOf(t, &capture, "parent")
	if parent.Interrupt || !parent.Unfinished || parent.InterruptAll || parent.InterruptCount != 0 {
		t.Fatalf("parent = %+v; want no interrupt, unfinished, no interrupt all", parent)
	}
	result, err := runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	if err != nil {
		t.Fatal(err)
	}
	if result.Requested != 0 {
		t.Fatalf("requested = %d, want 0", result.Requested)
	}

	before := capture
	verdInsertManagedChild(&capture)
	verdProject(&capture, &before, nil, nil)
	parent = verdictOf(t, &capture, "parent")
	if !parent.InterruptAll || parent.InterruptCount != 1 {
		t.Fatalf("parent interrupt all = %v, count = %d; want true, 1", parent.InterruptAll, parent.InterruptCount)
	}
	var outcomeErr error
	commands := verdJoinSubmissions(manager, nil, func() {
		result, outcomeErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if result.Requested != 1 || len(result.Failures) != 0 {
		t.Fatalf("result = %+v, want one request and no failures", result)
	}
	if len(commands) != 1 || commands[0].sessionID != "child" {
		t.Fatalf("commands = %v, want one for child", commands)
	}

	before = capture
	var exactInterrupt core.RelayCommand = core.RelayCommandCancelTurnFor{ActivePromptID: "goal"}
	editOperational(t, &capture, "parent", func(live *core.RelayOperationalState) {
		live.TurnControls = &core.TurnControls{Status: core.TurnControlStatusReady, Interrupt: exactInterrupt}
	})
	verdProject(&capture, &before, nil, nil)
	parent = verdictOf(t, &capture, "parent")
	if !parent.Interrupt || parent.InterruptCount != 2 {
		t.Fatalf("parent interrupt = %v, count = %d; want true, 2", parent.Interrupt, parent.InterruptCount)
	}
	commands = verdJoinSubmissions(manager, nil, func() {
		outcomeErr = runtime.submitTurnInterrupt(t.Context(), &capture, "parent", "")
	})
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if len(commands) != 1 || !equalCommands(commands[0].command, exactInterrupt) {
		t.Fatalf("commands = %v, want one %v", commands, exactInterrupt)
	}
}

// equalCommands is `RelayCommand: PartialEq` for the commands these tests send.
func equalCommands(a, b core.RelayCommand) bool {
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && string(left) == string(right)
}

// Hard-won: f1947384e: Interrupt All skipped independent children of a parent with a held Move.
func TestInterruptAllVisitsManagedChildUnderHeldMove(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	manager := newTestRemoteManager(t, "parent", "child")
	runtime := testRuntimeStateWithManager(t, manager)
	var capture wiretypes.RuntimeProjection
	verdInsertRunningSession(&capture, "parent")
	verdInsertManagedChild(&capture)
	native := verdNative("native", true, core.NativeAgentStateRunning)
	capture.NativeAgents.Insert(native.Agent.ViewID(), native)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if got := verdictOf(t, &capture, "parent").InterruptCount; got != 3 {
		t.Fatalf("interrupt count = %d, want 3", got)
	}

	before := capture
	operation := retainedStartupTestMove(capture.Records.GetShared("parent"))
	operation.Phase = core.MovePhaseFailed
	capture.Moves.Insert("parent", operation)
	verdProject(&capture, &before, nil, nil)
	parent := verdictOf(t, &capture, "parent")
	if parent.InterruptMember || !parent.Unfinished || !parent.InterruptAll || parent.InterruptCount != 1 {
		t.Fatalf("parent = %+v; want no interrupt member, unfinished, interrupt all of 1", parent)
	}

	var result client.InterruptAllResult
	var outcomeErr error
	commands := verdJoinSubmissions(manager, nil, func() {
		result, outcomeErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if result.Requested != 1 || len(result.Failures) != 0 {
		t.Fatalf("result = %+v, want one request and no failures", result)
	}
	if len(commands) != 1 || commands[0].sessionID != "child" {
		t.Fatalf("commands = %v, want one for child", commands)
	}
	if len(manager.stoppedTasks) != 0 {
		t.Fatalf("stopped tasks = %v, want none", manager.stoppedTasks)
	}

	one := int64(1)
	for _, activity := range []core.ActivityState{
		{Kind: core.ActivityStateExpecting, SinceMs: &one},
		{Kind: core.ActivityStateGoal},
	} {
		before := capture
		editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
			live.HarnessTurn = nil
			live.ActiveAgentTerminals = nil
			live.Activity = activity
		})
		verdProject(&capture, &before, nil, nil)
		if verdictOf(t, &capture, "child").Unfinished {
			t.Fatalf("%s: child is unfinished", activity.Kind)
		}
		// Only the native child still counts toward lifecycle warnings.
		if got := verdictOf(t, &capture, "parent").UnfinishedChildren; got != 1 {
			t.Fatalf("%s: unfinished children = %d, want 1", activity.Kind, got)
		}

		before = capture
		editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
			live.ActiveAgentTerminals = append(slices.Clone(live.ActiveAgentTerminals), core.ActiveAgentTerminal{
				TerminalID: "terminal", Command: "sleep 10", StartedAtMs: 1,
			})
		})
		verdProject(&capture, &before, nil, nil)
		if !verdictOf(t, &capture, "child").ActiveWork {
			t.Fatalf("%s: child has no active work", activity.Kind)
		}
		if got := verdictOf(t, &capture, "parent").UnfinishedChildren; got != 2 {
			t.Fatalf("%s: unfinished children = %d, want 2", activity.Kind, got)
		}
	}
}

func TestNonpromptInterruptUsesTheCurrentWorkerOffer(t *testing.T) {
	for _, target := range []core.TurnInterruptTarget{
		core.TurnInterruptTargetQueuedRestart{CommandID: "auto-continue-restart-1-prompt-1"},
		core.TurnInterruptTargetAutonomous{StartOrdinal: 42},
		core.TurnInterruptTargetCapacityRetry{CommandID: "server-retry-12"},
		core.TurnInterruptTargetQuotaRecovery{CompletedCommandID: "previous-prompt"},
		core.TurnInterruptTargetGoalResume{CommandID: "resume-goal"},
	} {
		manager := newTestRemoteManager(t, "child")
		isolateTestStore(t)
		runtime := testRuntimeStateWithManager(t, manager)
		var capture wiretypes.RuntimeProjection
		var command core.RelayCommand = core.RelayCommandCancelTurnTarget{Target: target}
		verdInsertActivePromptSession(&capture, "child", "unused", core.TurnControls{
			Status: core.TurnControlStatusReady, Interrupt: command,
		})
		editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
			live.ActivePrompt = nil
			if _, autonomous := target.(core.TurnInterruptTargetAutonomous); autonomous {
				live.Goal.Execution = &core.GoalExecution{Version: 1, Status: "running"}
			}
			version := uint32(86)
			live.RelayProtocolVersion = &version
		})
		verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
		child := verdictOf(t, &capture, "child")
		if !child.Interrupt || !child.InterruptMember {
			t.Fatalf("%T: child interrupt = %v, member = %v; want true, true", target, child.Interrupt, child.InterruptMember)
		}
		var outcomeErr error
		commands := verdJoinSubmissions(manager, nil, func() {
			outcomeErr = runtime.submitTurnInterrupt(t.Context(), &capture, "child", "")
		})
		if outcomeErr != nil {
			t.Fatal(outcomeErr)
		}
		if len(commands) != 1 || !equalCommands(commands[0].command, command) {
			t.Fatalf("%T: commands = %v, want one %v", target, commands, command)
		}

		before := capture
		editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
			live.Goal.Execution = nil
			live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "next-prompt", CreatedAtMs: 1, StartedAtMs: 1}
			live.TurnControls = nil
		})
		verdProject(&capture, &before, nil, nil)
		if verdictOf(t, &capture, "child").Interrupt {
			t.Fatalf("%T: child is still interruptible", target)
		}
		before = capture
		editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
			version := uint32(85)
			live.RelayProtocolVersion = &version
			got, err := turnInterruptCommand(live)
			if err != nil {
				t.Fatalf("%T: turn interrupt command: %v", target, err)
			}
			if !equalCommands(got, core.RelayCommandCancelTurn{}) {
				t.Fatalf("%T: turn interrupt command = %v, want CancelTurn", target, got)
			}
		})
		verdProject(&capture, &before, nil, nil)
		if !verdictOf(t, &capture, "child").Interrupt {
			t.Fatalf("%T: child is not interruptible", target)
		}
	}
}

// Hard-won: #1624: Pending turn_controls with interrupt: None fell back to raw CancelTurn.
func TestPendingCancellationWithActivePromptNeverFallsBackToRawCancel(t *testing.T) {
	manager := newTestRemoteManager(t, "child")
	isolateTestStore(t)
	runtime := testRuntimeStateWithManager(t, manager)
	var capture wiretypes.RuntimeProjection
	interrupting := "Interrupting…"
	verdInsertActivePromptSession(&capture, "child", "p1", core.TurnControls{
		Status: core.TurnControlStatusPending, Message: &interrupting,
	})
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	child := verdictOf(t, &capture, "child")
	if child.Interrupt || child.InterruptMember || child.InterruptAll || child.InterruptCount != 0 {
		t.Fatalf("child = %+v; want no interrupt offers", child)
	}

	var outcomeErr error
	commands := verdJoinSubmissions(manager, nil, func() {
		outcomeErr = runtime.submitTurnInterrupt(t.Context(), &capture, "child", "")
	})
	if outcomeErr == nil {
		t.Fatal("a pending cancellation was submitted")
	}
	if len(commands) != 0 {
		t.Fatalf("commands = %v, want none", commands)
	}

	// Steering also sets status: Pending, but publishes an explicit
	// CancelTurnFor interrupt command that must remain targetable.
	before := capture
	var exact core.RelayCommand = core.RelayCommandCancelTurnFor{ActivePromptID: "p1"}
	steering := "Steering…"
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		live.TurnControls = &core.TurnControls{Status: core.TurnControlStatusPending, Interrupt: exact, Message: &steering}
	})
	verdProject(&capture, &before, nil, nil)
	child = verdictOf(t, &capture, "child")
	if !child.Interrupt || !child.InterruptMember {
		t.Fatalf("child interrupt = %v, member = %v; want true, true", child.Interrupt, child.InterruptMember)
	}
	commands = verdJoinSubmissions(manager, nil, func() {
		outcomeErr = runtime.submitTurnInterrupt(t.Context(), &capture, "child", "")
	})
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if len(commands) != 1 || !equalCommands(commands[0].command, exact) {
		t.Fatalf("commands = %v, want one %v", commands, exact)
	}
}

// verdOverlapCapture is the projection the overlapping Interrupt All tests
// share: grandparent, parent and a child running prompt p1 with interrupt.
func verdOverlapCapture(interrupt core.RelayCommand) wiretypes.RuntimeProjection {
	var capture wiretypes.RuntimeProjection
	for _, id := range []string{"grandparent", "parent"} {
		capture.Records.Insert(id, runtimeTestSession(id, "default", core.SessionStateRunning))
		capture.Sessions.Insert(id, operationalView(id, runtimeTestOperational(id)))
	}
	verdInsertActivePromptSession(&capture, "child", "p1", core.TurnControls{
		Status: core.TurnControlStatusReady, Interrupt: interrupt,
	})
	verdInsertSubagentLink(&capture, "grandparent", "parent")
	verdInsertSubagentLink(&capture, "parent", "child")
	return capture
}

func TestInterruptAllRecordsOnlyDescendantTurnIntent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	for _, tc := range []struct {
		name, target, root string
		turn               core.TurnInterruptTarget
		markedID           string
	}{
		{name: "descendant", target: "child", root: "parent", turn: core.TurnInterruptTargetActivePrompt{CommandID: "p1"}, markedID: "p1"},
		{name: "root", target: "child", root: "child", turn: core.TurnInterruptTargetActivePrompt{CommandID: "p1"}},
		{name: "single", target: "child", turn: core.TurnInterruptTargetActivePrompt{CommandID: "p1"}},
		{name: "autonomous descendant", target: "child", root: "parent", turn: core.TurnInterruptTargetAutonomous{StartOrdinal: 42}, markedID: core.HarnessTurnID(42)},
		{name: "autonomous root", target: "child", root: "child", turn: core.TurnInterruptTargetAutonomous{StartOrdinal: 42}},
		{name: "autonomous single", target: "child", turn: core.TurnInterruptTargetAutonomous{StartOrdinal: 42}},
		{name: "other target", target: "child", root: "parent", turn: core.TurnInterruptTargetGoalResume{CommandID: "goal"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newTestRemoteManager(t, "parent", "child")
			runtime := testRuntimeStateWithManager(t, manager)
			var cancel core.RelayCommand = core.RelayCommandCancelTurnTarget{Target: tc.turn}
			var capture wiretypes.RuntimeProjection
			verdInsertActivePromptSession(&capture, tc.target, "p1", core.TurnControls{Status: core.TurnControlStatusReady, Interrupt: cancel})
			if _, active := tc.turn.(core.TurnInterruptTargetActivePrompt); !active {
				editOperational(t, &capture, tc.target, func(live *core.RelayOperationalState) { live.ActivePrompt = nil })
			}
			var submitErr error
			commands := verdJoinSubmissions(manager, nil, func() {
				submitErr = runtime.submitTurnInterrupt(t.Context(), &capture, tc.target, tc.root)
			})
			if submitErr != nil {
				t.Fatal(submitErr)
			}
			if len(commands) != 1 || commands[0].sessionID != tc.target || !equalCommands(commands[0].command, cancel) {
				t.Fatalf("commands = %v, want one cancel for %s", commands, tc.target)
			}
			if !strings.HasPrefix(commands[0].commandID, core.OperatorInterruptPrefix+"-") {
				t.Fatalf("command ID %q lacks the operator interrupt prefix", commands[0].commandID)
			}
			got, found := verdQuietInterrupts(t)[commands[0].commandID]
			if found != (tc.markedID != "") || got != tc.markedID {
				t.Fatalf("quiet intent for %q = %q, %v; want %q", commands[0].commandID, got, found, tc.markedID)
			}
		})
	}
}

func TestAncestorInterruptAllJoinsExistingChildInterrupt(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	for _, root := range []string{"", "child"} {
		t.Run("leader="+root, func(t *testing.T) {
			manager := newTestRemoteManager(t, "parent", "child")
			runtime := testRuntimeStateWithManager(t, manager)
			cancel := core.RelayCommandCancelTurnTarget{Target: core.TurnInterruptTargetActivePrompt{CommandID: "p1"}}
			capture := verdOverlapCapture(cancel)
			leader := make(chan error, 1)
			go func() { leader <- runtime.submitTurnInterrupt(t.Context(), &capture, "child", root) }()
			ctx, cancelWait := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancelWait()
			raw, ok := manager.requests.Recv(ctx)
			if !ok {
				t.Fatal("leader did not submit its interrupt")
			}
			request, ok := raw.(sessionruntime.RemoteSessionRequestSubmit)
			if !ok {
				t.Fatalf("request = %T, want interrupt submission", raw)
			}
			if !strings.HasPrefix(request.CommandID, core.OperatorInterruptPrefix+"-") {
				t.Fatalf("leader command ID %q lacks the operator interrupt prefix", request.CommandID)
			}
			replied := false
			defer func() {
				if !replied {
					request.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 99})
				}
			}()
			follower := make(chan error, 1)
			go func() { follower <- runtime.submitTurnInterrupt(t.Context(), &capture, "child", "parent") }()
			for {
				if verdQuietInterrupts(t)[request.CommandID] == "p1" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("ancestor did not persist the existing interrupt's intent")
				case <-time.After(10 * time.Millisecond):
				}
			}
			request.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 99})
			replied = true
			if err := <-leader; err != nil {
				t.Fatal(err)
			}
			if err := <-follower; err != nil {
				t.Fatal(err)
			}
			ctx2, cancelPoll := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancelPoll()
			if extra, ok := manager.requests.Recv(ctx2); ok {
				t.Fatalf("ancestor submitted a second interrupt: %v", extra)
			}
		})
	}
}

// Hard-won: #1624: overlapping Interrupt All from different roots sent duplicate cancels to a shared child.
func TestOverlappingInterruptAllFromDifferentRootsDeduplicatesSharedChild(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	manager := newTestRemoteManager(t, "grandparent", "parent", "child")
	runtime := testRuntimeStateWithManager(t, manager)
	var cancelP1 core.RelayCommand = core.RelayCommandCancelTurnTarget{Target: core.TurnInterruptTargetActivePrompt{CommandID: "p1"}}
	capture := verdOverlapCapture(cancelP1)
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		version := core.RelayCancelTurnTargetProtocol
		live.RelayProtocolVersion = &version
	})
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if got := verdictOf(t, &capture, "grandparent").InterruptCount; got != 1 {
		t.Fatalf("grandparent interrupt count = %d, want 1", got)
	}
	if got := verdictOf(t, &capture, "parent").InterruptCount; got != 1 {
		t.Fatalf("parent interrupt count = %d, want 1", got)
	}

	// Concurrent in-flight overlap from two different roots.
	var grandparentResult, parentResult client.InterruptAllResult
	var grandparentErr, parentErr error
	commands := verdJoinSubmissions(manager, nil,
		func() {
			grandparentResult, grandparentErr = runtime.interruptAllInCapture(t.Context(), &capture, "grandparent")
		},
		func() { parentResult, parentErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent") },
	)
	if grandparentErr != nil || parentErr != nil {
		t.Fatalf("interrupt all: %v, %v", grandparentErr, parentErr)
	}
	if grandparentResult.Requested != 1 || parentResult.Requested != 1 {
		t.Fatalf("requested = %d, %d; want 1, 1", grandparentResult.Requested, parentResult.Requested)
	}
	if len(grandparentResult.Failures) != 0 || len(parentResult.Failures) != 0 {
		t.Fatalf("failures = %v, %v; want none", grandparentResult.Failures, parentResult.Failures)
	}
	if len(commands) != 1 || commands[0].sessionID != "child" || !equalCommands(commands[0].command, cancelP1) {
		t.Fatalf("commands = %v, want one %v for child", commands, cancelP1)
	}
	if got := verdQuietInterrupts(t)[commands[0].commandID]; got != "p1" {
		t.Fatalf("quiet interrupt = %q, want p1", got)
	}

	// Back-to-back call against the same stale pre-update projection is also deduplicated.
	var repeatResult client.InterruptAllResult
	var repeatErr error
	repeatCommands := verdJoinSubmissions(manager, nil, func() {
		repeatResult, repeatErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if repeatErr != nil {
		t.Fatal(repeatErr)
	}
	if repeatResult.Requested != 1 || len(repeatResult.Failures) != 0 {
		t.Fatalf("repeat result = %+v, want one request and no failures", repeatResult)
	}
	if len(repeatCommands) != 0 {
		t.Fatalf("repeat commands = %v, want none", repeatCommands)
	}

	// Once the child advances to a new turn (p2), a fresh Interrupt All is admitted.
	before := capture
	var cancelP2 core.RelayCommand = core.RelayCommandCancelTurnTarget{Target: core.TurnInterruptTargetActivePrompt{CommandID: "p2"}}
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "p2", CreatedAtMs: 2, StartedAtMs: 2}
		live.TurnControls = &core.TurnControls{Status: core.TurnControlStatusReady, Interrupt: cancelP2}
	})
	verdProject(&capture, &before, nil, nil)
	var p2Result client.InterruptAllResult
	var p2Err error
	p2Commands := verdJoinSubmissions(manager, nil, func() {
		p2Result, p2Err = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if p2Err != nil {
		t.Fatal(p2Err)
	}
	if p2Result.Requested != 1 || len(p2Result.Failures) != 0 {
		t.Fatalf("p2 result = %+v, want one request and no failures", p2Result)
	}
	if len(p2Commands) != 1 || !equalCommands(p2Commands[0].command, cancelP2) {
		t.Fatalf("p2 commands = %v, want one %v", p2Commands, cancelP2)
	}
}

// Hard-won: #1624: overlapping Interrupt All during p1 cancellation must leave queued p2 running.
func TestOverlappingInterruptAllLeavesChildQueuedPromptRunning(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	manager := newTestRemoteManager(t, "grandparent", "parent", "child")
	runtime := testRuntimeStateWithManager(t, manager)
	var cancelP1 core.RelayCommand = core.RelayCommandCancelTurnFor{ActivePromptID: "p1"}
	capture := verdOverlapCapture(cancelP1)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)

	// First Interrupt All from grandparent cancels p1 with CancelTurnFor("p1").
	var grandparentResult client.InterruptAllResult
	var grandparentErr error
	commands := verdJoinSubmissions(manager, nil, func() {
		grandparentResult, grandparentErr = runtime.interruptAllInCapture(t.Context(), &capture, "grandparent")
	})
	if grandparentErr != nil || len(grandparentResult.Failures) != 0 {
		t.Fatalf("grandparent result = %+v, %v", grandparentResult, grandparentErr)
	}
	if len(commands) != 1 || !equalCommands(commands[0].command, cancelP1) {
		t.Fatalf("commands = %v, want one %v", commands, cancelP1)
	}

	// Worker marks p1 cancellation pending (interrupt: None) before p1 finishes
	// and queued p2 starts. A second Interrupt All from parent must NOT emit raw CancelTurn.
	before := capture
	interrupting := "Interrupting…"
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		live.TurnControls = &core.TurnControls{Status: core.TurnControlStatusPending, Message: &interrupting}
	})
	verdProject(&capture, &before, nil, nil)
	var parentResult client.InterruptAllResult
	var parentErr error
	secondCommands := verdJoinSubmissions(manager, nil, func() {
		parentResult, parentErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if parentErr != nil {
		t.Fatal(parentErr)
	}
	if parentResult.Requested != 0 || len(parentResult.Failures) != 0 {
		t.Fatalf("parent result = %+v, want no requests and no failures", parentResult)
	}
	if len(secondCommands) != 0 {
		t.Fatalf("second commands = %v, want none", secondCommands)
	}
}

// Protects overlapping callers from receiving a false success when the
// leading in-flight interrupt submission fails.
func TestOverlappingInterruptAllPropagatesInFlightFailureToDuplicateCallers(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	verdStoreParentAndChild(t)
	manager := newTestRemoteManager(t, "grandparent", "parent", "child")
	runtime := testRuntimeStateWithManager(t, manager)
	var cancelP1 core.RelayCommand = core.RelayCommandCancelTurnFor{ActivePromptID: "p1"}
	capture := verdOverlapCapture(cancelP1)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)

	var grandparentResult, parentResult client.InterruptAllResult
	var grandparentErr, parentErr error
	commands := verdJoinHeldSubmissions(manager, []client.SubmitFailure{client.SubmitFailureFrom("worker disconnected")},
		func() {
			grandparentResult, grandparentErr = runtime.interruptAllInCapture(t.Context(), &capture, "grandparent")
		},
		func() { parentResult, parentErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent") },
	)
	if grandparentErr != nil || parentErr != nil {
		t.Fatalf("interrupt all: %v, %v", grandparentErr, parentErr)
	}
	if len(commands) != 1 {
		t.Fatalf("commands = %v, want one", commands)
	}
	for name, result := range map[string]client.InterruptAllResult{"grandparent": grandparentResult, "parent": parentResult} {
		if len(result.Failures) != 1 || !strings.Contains(result.Failures[0].Second, "worker disconnected") {
			t.Fatalf("%s failures = %v, want one naming the disconnect", name, result.Failures)
		}
	}

	// After a failed attempt, a retry submits fresh and succeeds.
	var retryResult client.InterruptAllResult
	var retryErr error
	retryCommands := verdJoinSubmissions(manager, nil, func() {
		retryResult, retryErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if retryErr != nil || len(retryResult.Failures) != 0 {
		t.Fatalf("retry result = %+v, %v", retryResult, retryErr)
	}
	if len(retryCommands) != 1 || !equalCommands(retryCommands[0].command, cancelP1) {
		t.Fatalf("retry commands = %v, want one %v", retryCommands, cancelP1)
	}

	// A delayed interrupt captured for an earlier turn (p1) must not evict
	// a newer turn's (p2) admission and let p2 be cancelled twice.
	staleP1Capture := capture
	before := capture
	var cancelP2 core.RelayCommand = core.RelayCommandCancelTurnFor{ActivePromptID: "p2"}
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "p2", CreatedAtMs: 2, StartedAtMs: 2}
		live.TurnControls = &core.TurnControls{Status: core.TurnControlStatusReady, Interrupt: cancelP2}
	})
	verdProject(&capture, &before, nil, nil)
	var p2First client.InterruptAllResult
	var p2FirstErr error
	p2FirstCommands := verdJoinSubmissions(manager, nil, func() {
		p2First, p2FirstErr = runtime.interruptAllInCapture(t.Context(), &capture, "parent")
	})
	if p2FirstErr != nil || len(p2First.Failures) != 0 {
		t.Fatalf("p2 result = %+v, %v", p2First, p2FirstErr)
	}
	if len(p2FirstCommands) != 1 {
		t.Fatalf("p2 commands = %v, want one", p2FirstCommands)
	}
	// Delayed p1 snapshot is already admitted and must not disturb p2.
	var delayedP1 client.InterruptAllResult
	var delayedErr error
	delayedCommands := verdJoinSubmissions(manager, nil, func() {
		delayedP1, delayedErr = runtime.interruptAllInCapture(t.Context(), &staleP1Capture, "grandparent")
	})
	if delayedErr != nil || len(delayedP1.Failures) != 0 {
		t.Fatalf("delayed p1 result = %+v, %v", delayedP1, delayedErr)
	}
	if len(delayedCommands) != 0 {
		t.Fatalf("delayed commands = %v, want none", delayedCommands)
	}
	// Second p2 call remains deduplicated.
	var p2Second client.InterruptAllResult
	var p2SecondErr error
	p2SecondCommands := verdJoinSubmissions(manager, nil, func() {
		p2Second, p2SecondErr = runtime.interruptAllInCapture(t.Context(), &capture, "grandparent")
	})
	if p2SecondErr != nil || len(p2Second.Failures) != 0 {
		t.Fatalf("second p2 result = %+v, %v", p2Second, p2SecondErr)
	}
	if len(p2SecondCommands) != 0 {
		t.Fatalf("second p2 commands = %v, want none", p2SecondCommands)
	}
}

func TestHeldSubagentWaitingForBackgroundProcessesCountsAsWorking(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	verdInsertRunningSession(&capture, "parent")
	liveness := func(live *core.RelayOperationalState) {
		live.HarnessTurn = nil
		live.WorkLiveness = &core.WorkLiveness{CompletedOrdinal: 12, Alive: 1, CheckedAtMs: 100}
	}
	capture.Sessions.GetMut("parent").Connected = true
	editOperational(t, &capture, "parent", liveness)
	verdInsertManagedChild(&capture)
	capture.Subagents.GetMut("child").HandbackTool = true
	capture.Sessions.GetMut("child").Connected = true
	editOperational(t, &capture, "child", liveness)

	reminderID := core.HandbackReminderCommandID(7)
	turn := core.MaterializedTurnOutcome{
		CommandID:         reminderID,
		AcceptedOrdinal:   new(uint64(11)),
		TurnStartPosition: new(uint64(11)),
		CompletedOrdinal:  12,
		CompletedAtMs:     core.EpochMillis(),
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	committed := store.CommittedState{Sequence: 1}
	committed.Turns.Insert("child", store.CommittedTurn{
		State: store.MaterializedTurnState{
			Execution:       core.MaterializedExecutionStateIdle{},
			LastTurnOutcome: &turn,
		},
	})

	verdProject(&capture, &wiretypes.RuntimeProjection{}, &committed, nil)
	if parent := verdictOf(t, &capture, "parent"); !parent.Working || parent.WorkingDescendants != 1 || parent.WorkingChildren != 1 {
		t.Fatalf("parent = working %v, descendants %d, children %d; want true, 1, 1",
			parent.Working, parent.WorkingDescendants, parent.WorkingChildren)
	}
	if !verdictOf(t, &capture, "child").Working {
		t.Fatal("the held child is not working")
	}

	// Delivering a handback ends the hold even if a background process remains alive.
	before := capture
	previousCommitted := committed
	committed.SubagentReports.Insert("child", core.SubagentReport{
		Handback: &core.SubagentHandback{CommandID: reminderID, Message: "done", RecordedAtMs: core.EpochMillis()},
	})
	verdProject(&capture, &before, &committed, &previousCommitted)
	if verdictOf(t, &capture, "child").Working {
		t.Fatal("the child still works after its handback")
	}
	if got := verdictOf(t, &capture, "parent").WorkingChildren; got != 0 {
		t.Fatalf("parent working children = %d, want 0", got)
	}
	if verdictOf(t, &capture, "parent").Working {
		t.Fatal("a top-level session with leftover work_liveness is not held")
	}

	// Re-entering held state and then clearing work_liveness drops the count back to 0.
	before = capture
	previousCommitted = committed
	committed.SubagentReports.Insert("child", core.SubagentReport{})
	verdProject(&capture, &before, &committed, &previousCommitted)
	if !verdictOf(t, &capture, "child").Working {
		t.Fatal("the child is not held again")
	}
	if got := verdictOf(t, &capture, "parent").WorkingChildren; got != 1 {
		t.Fatalf("parent working children = %d, want 1", got)
	}

	before = capture
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) { live.WorkLiveness = nil })
	verdProject(&capture, &before, &committed, &committed)
	if verdictOf(t, &capture, "child").Working {
		t.Fatal("the child still works after its liveness cleared")
	}
	if got := verdictOf(t, &capture, "parent").WorkingChildren; got != 0 {
		t.Fatalf("parent working children = %d, want 0", got)
	}
}

func TestSubtreeIdleIgnoresRetiredChild(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	capture.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
	for _, id := range []string{"parent", "child"} {
		verdInsertRunningSession(&capture, id)
		capture.Sessions.GetMut(id).Connected = true
		verdSetBusy(t, &capture, id, false)
	}
	capture.Records.GetMut("child").State = core.SessionStateStopped
	verdInsertSubagentLink(&capture, "parent", "child")
	projectActivity(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if verdict := verdictOf(t, &capture, "parent"); !verdict.OwnIdle || !verdict.SubtreeIdle || verdict.DescendantsIdleBlocked {
		t.Fatalf("parent verdict = %+v", verdict)
	}
}

func TestDescendantsIdleBlockedTracksNonWorkingDescendantBlockers(t *testing.T) {
	var capture wiretypes.RuntimeProjection
	capture.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
	for _, id := range []string{"parent", "child"} {
		verdInsertRunningSession(&capture, id)
		capture.Sessions.GetMut(id).Connected = true
		verdSetBusy(t, &capture, id, false)
	}
	verdInsertSubagentLink(&capture, "parent", "child")

	// Disconnected active child blocks subtree idle without WorkingDescendants.
	capture.Sessions.GetMut("child").Connected = false
	projectActivity(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	v := verdictOf(t, &capture, "parent")
	if !v.OwnIdle || v.SubtreeIdle || v.WorkingDescendants != 0 || !v.DescendantsIdleBlocked {
		t.Fatalf("disconnected child parent verdict = %+v, want Idle=true SubtreeIdle=false WorkingDescendants=0 DescendantsIdleBlocked=true", v)
	}

	// Connected child with an open user shell blocks subtree idle too.
	before := capture
	capture.Sessions.GetMut("child").Connected = true
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		live.ActiveUserShells = []core.ActiveUserShell{{Command: "bash"}}
	})
	projectActivity(&capture, &before, nil, nil)
	v = verdictOf(t, &capture, "parent")
	if !v.OwnIdle || v.SubtreeIdle || !v.DescendantsIdleBlocked {
		t.Fatalf("user-shell child parent verdict = %+v, want Idle=true SubtreeIdle=false DescendantsIdleBlocked=true", v)
	}

	// Clearing the child blocker clears DescendantsIdleBlocked and restores SubtreeIdle.
	before = capture
	editOperational(t, &capture, "child", func(live *core.RelayOperationalState) {
		live.ActiveUserShells = nil
	})
	projectActivity(&capture, &before, nil, nil)
	v = verdictOf(t, &capture, "parent")
	if !v.OwnIdle || !v.SubtreeIdle || v.DescendantsIdleBlocked {
		t.Fatalf("settled child parent verdict = %+v, want Idle=true SubtreeIdle=true DescendantsIdleBlocked=false", v)
	}

	// While the parent is temporarily disconnected (OwnState == Unknown), an
	// observable busy child still marks SubtreeState == Busy so completion
	// tracking arms for the child's work instead of skipping it.
	before = capture
	capture.Sessions.GetMut("parent").Connected = false
	verdSetBusy(t, &capture, "child", true)
	projectActivity(&capture, &before, nil, nil)
	dash := capture.DashboardIdle.GetShared("parent")
	if dash == nil || dash.OwnState != core.DashboardIdleUnknown || dash.SubtreeState != core.DashboardIdleBusy || !dash.SubtreeAgentBusy {
		t.Fatalf("disconnected parent with busy child dashboard idle = %+v, want Own=Unknown Subtree=Busy SubtreeAgentBusy=true", dash)
	}
	if v = verdictOf(t, &capture, "parent"); v.OwnIdle || v.SubtreeIdle || !v.DescendantsIdleBlocked {
		t.Fatalf("disconnected parent with busy child verdict = %+v, want Idle=false SubtreeIdle=false DescendantsIdleBlocked=true", v)
	}
}

// The dashboard offers and probes a session's checkout by its verdict.
// Removing the machine of a failed session that keeps its locator, or adding
// it back, changes no record and no runtime, and the verdict follows the
// configuration alone (#3152).
func TestAFailedSessionsLiveCheckoutVerdictFollowsItsMachine(t *testing.T) {
	machine, err := core.NewMachineID("builder")
	if err != nil {
		t.Fatal(err)
	}
	configured := func(present bool) core.SharedSnapshot[core.Config] {
		config := runtimeTestConfig()
		config.Machines = maps.Clone(config.Machines)
		if present {
			config.Machines[machine] = core.MachineSsh{SSH: core.SshConnection{Host: "host.test"}}
		}
		return core.NewSharedSnapshot(config)
	}
	record := runtimeTestSession("failed", "default", core.SessionStateError)
	record.MachineID = &machine
	record.Target = core.TargetLocatorSshBare{Host: "host.test", Workspace: ".local/share/hel/workspaces/failed"}
	var capture wiretypes.RuntimeProjection
	capture.Metadata.Config = configured(true)
	capture.Records.Insert("failed", record)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if !verdictOf(t, &capture, "failed").LiveCheckout {
		t.Fatal("a failed session on a configured machine has no live checkout")
	}
	for _, present := range []bool{false, true} {
		before := capture
		capture.Metadata.Config = configured(present)
		verdProject(&capture, &before, nil, nil)
		if got := verdictOf(t, &capture, "failed").LiveCheckout; got != present {
			t.Errorf("machine configured %v: live checkout = %v", present, got)
		}
	}
}

func TestReviewOfferTracksEffectiveReviewersAndWorker(t *testing.T) {
	var capture, before wiretypes.RuntimeProjection
	verdInsertRunningSession(&capture, "parent")
	verdInsertManagedChild(&capture)
	for _, id := range []string{"parent", "child"} {
		capture.EnvironmentOwners.Insert(id, "parent")
		live := runtimeTestOperational(id)
		protocol := core.RelayProtocolVersion
		live.RelayProtocolVersion = &protocol
		view := operationalView(id, live)
		view.Connected = true
		materialized := core.NewSharedSnapshot(wiretypes.RuntimeMaterializedSession{QueuedPrompts: []core.QueuedPrompt{{Text: "later"}}})
		view.Materialized = &materialized
		capture.Sessions.Insert(id, view)
	}
	capture.Metadata.Reviews = []wiretypes.RuntimeReviewView{{SessionID: "parent", Phase: core.TurnReviewPhaseCapturingDelta{}, Roots: []string{"other"}}}
	check := func(want wiretypes.SessionOffer) {
		t.Helper()
		verdProject(&capture, &before, nil, nil)
		before = capture
		for _, id := range []string{"parent", "child"} {
			if got := verdictOf(t, &capture, id).StartReview; got != want {
				t.Errorf("%s review offer = %v, want %v", id, got, want)
			}
		}
	}
	check(wiretypes.SessionOfferNoReviewers)
	capture.Metadata.Config.Mut().Review = core.ReviewConfig{Disabled: true, Reviewers: []core.SubagentChoice{{Model: "reviewer"}}}
	check(wiretypes.SessionOfferReady)
	if !verdictOf(t, &capture, "parent").ReviewWorking {
		t.Fatal("expected concurrent review")
	}
	var override core.SessionReview = core.SessionReviewPush{Reviewers: &[]core.SubagentChoice{}}
	capture.Records.GetMut("parent").Review = &override
	check(wiretypes.SessionOfferNoReviewers)
	capture.Records.GetMut("parent").Review = nil
	capture.Metadata.Config.Mut().Review = core.ReviewConfigLegacyDefault()
	check(wiretypes.SessionOfferReady)
	capture.Records.GetMut("parent").State = core.SessionStateParked
	capture.Sessions.Remove("parent")
	capture.Sessions.GetMut("child").Connected = false
	verdProject(&capture, &before, nil, nil)
	if !verdictOf(t, &capture, "parent").StartReview.Offered() || verdictOf(t, &capture, "child").StartReview.Offered() {
		t.Fatal("only the parked primary can wake for review")
	}
}

func TestReviewOfferTracksBorrowerOwnerAvailability(t *testing.T) {
	var capture, before wiretypes.RuntimeProjection
	parent := runtimeTestSession("parent", "default", core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: "/parent"}
	capture.Records.Insert("parent", parent)
	capture.EnvironmentOwners.Insert("parent", "parent")
	verdInsertManagedChild(&capture)
	capture.Records.GetMut("child").Target = parent.Target
	live := runtimeTestOperational("child")
	protocol := core.RelayProtocolVersion
	live.RelayProtocolVersion = &protocol
	view := operationalView("child", live)
	view.Connected = true
	capture.Sessions.Insert("child", view)
	capture.Metadata.Config.Mut().Review = core.ReviewConfig{Reviewers: []core.SubagentChoice{{Model: "reviewer"}}}

	check := func(want, push wiretypes.SessionOffer) {
		t.Helper()
		projectActivity(&capture, &before, nil, nil)
		before = capture
		verdict := verdictOf(t, &capture, "child")
		if verdict.PushBranch != push {
			t.Errorf("child push offer = %v, want %v", verdict.PushBranch, push)
		}
		if got := verdict.StartReview; got != want {
			t.Errorf("child review offer = %v, want %v", got, want)
		}
	}
	check(wiretypes.SessionOfferHidden, wiretypes.SessionOfferNoLiveCheckout)
	capture.EnvironmentOwners.Insert("child", "parent")
	check(wiretypes.SessionOfferReady, wiretypes.SessionOfferReady)
	capture.Records.Remove("parent")
	check(wiretypes.SessionOfferHidden, wiretypes.SessionOfferNoLiveCheckout)
	capture.Records.Insert("parent", parent)
	check(wiretypes.SessionOfferReady, wiretypes.SessionOfferReady)
	var off core.SessionReview = core.SessionReviewOff{}
	capture.Records.GetMut("parent").Review = &off
	check(wiretypes.SessionOfferReady, wiretypes.SessionOfferReady)
}
