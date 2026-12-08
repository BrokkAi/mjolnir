// Port of the close-kind tests that rust 2097d8203 added to
// mj-daemon/src/daemon/tests.rs and mj-daemon/src/daemon/owner.rs: a close
// intent lives in the session gate and the durable record, never in a flag the
// daemon keeps beside them.

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestResumeRefusedUntilEachPermanentCloseHolderReleases(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	first := state.sessionGate().AcquireCloseKind("identity", core.CloseKindClose)
	second := state.sessionGate().AcquireCloseKind("identity", core.CloseKindClose)
	first.Release()
	attempt, err := state.startOrJoinLifecycle(ctx, "identity", lifecycleKindResume, lifecycleDoneWork)
	if err == nil {
		attempt.Close()
		t.Fatal("Resume must refuse while closing")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("typed precondition refusal expected, got %v", err)
	}
	if refusal.Message() != "session is closing; retry Resume after close completes" {
		t.Fatalf("message = %q", refusal.Message())
	}
	if refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("kind = %v", refusal.Kind())
	}
	second.Release()
	admitted, err := state.startOrJoinLifecycle(ctx, "identity", lifecycleKindResume, lifecycleDoneWork)
	if err != nil {
		t.Fatal(err)
	}
	waitLifecycleDone(t, ctx, admitted)
}

func TestRefusedPermanentCloseDoesNotPublishCloseHold(t *testing.T) {
	const session = "refused-destroy-hold"
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	sessionruntime.SetMoveQueueHold(session, true)
	destroyAttempt, destroyErr := state.startOrJoinLifecycle(ctx, session, lifecycleKindDestroyStopped, lifecycleDoneWork)
	archiveAttempt, archiveErr := state.startOrJoinLifecycle(ctx, session, lifecycleKindArchiveStopped, lifecycleDoneWork)
	closeAttempt, closeErr := state.admitPermanentCloseLifecycle(ctx, session, lifecycleKindSuspend,
		lifecycleStartRequest("perm-close", nil, nil), nil, true, lifecycleDoneWork)
	sessionruntime.ReleaseMoveQueueHold(session)
	if destroyErr == nil {
		destroyAttempt.Close()
		t.Error("the destroy is refused")
	}
	if archiveErr == nil {
		archiveAttempt.Close()
		t.Error("the archive is refused")
	}
	if closeErr == nil {
		closeAttempt.result.Close()
		t.Error("the close is refused")
	}
	if _, held := state.sessionGate().CloseKind(session); held {
		t.Fatal("a refused close published a hold")
	}
}

func TestCloseHoldIsNotPublishedByDestroyAdmission(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	for _, tc := range []struct {
		kind         lifecycleKind
		name         string
		sessionState core.SessionState
	}{
		{lifecycleKindForceDestroy, "ForceDestroy", core.SessionStateRunning},
		{lifecycleKindStopSubagent, "StopSubagent", core.SessionStateRunning},
		{lifecycleKindDestroyStopped, "DestroyStopped", core.SessionStateStopped},
		{lifecycleKindArchiveStopped, "ArchiveStopped", core.SessionStateStopped},
	} {
		id := "destroy-admission-" + tc.name
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				sessions.Insert(id, runtimeTestSession(id, "workspace", tc.sessionState))
				return nil
			})
			return struct{}{}
		})
		started := make(chan struct{})
		release := make(chan struct{})
		operation, err := state.startOrJoinLifecycle(ctx, id, tc.kind,
			func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		closeTestReceive(t, started, "the operation to start")
		if _, held := state.sessionGate().CloseKind(id); held {
			t.Fatalf("%s published a close hold", tc.name)
		}
		if state.CloseIsRequested(id) {
			t.Fatalf("%s requested a close", tc.name)
		}
		close(release)
		waitLifecycleDone(t, ctx, operation)
	}
}

func TestPermanentCloseDoesNotJoinNonPermanentSuspend(t *testing.T) {
	isolateTestStore(t)
	loaded := controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	for _, id := range []string{"waiting-child", "permanent-child"} {
		relation := runtimeTestSubagent(id, "parent")
		loaded.State.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
	}
	state := testRuntimeStateWith(t, loaded)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	ready := make(chan struct{})
	release := make(chan struct{})
	first, err := state.admitPreparedLifecycle(ctx, "waiting-child", lifecycleKindSuspend,
		lifecycleStartRequest("same", nil, nil), nil,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(ready)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, ready, "the first suspend to start")
	refused, err := state.admitPermanentCloseLifecycle(ctx, "waiting-child", lifecycleKindSuspend,
		lifecycleStartRequest("same", nil, nil).automatic(), nil, true,
		lifecycleNeverRunsWork(t, "automatic close must be refused"))
	if err == nil {
		refused.result.Close()
		t.Fatal("an automatic permanent close does not join a plain suspend")
	}
	ran := make(chan struct{})
	type admission struct {
		started startedLifecycle
		err     error
	}
	waiting := make(chan admission, 1)
	go func() {
		started, err := state.admitPermanentCloseLifecycle(ctx, "waiting-child", lifecycleKindSuspend,
			lifecycleStartRequest("same", nil, nil), nil, true,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				close(ran)
				return daemonLifecycleResultDone{}, nil
			})
		waiting <- admission{started, err}
	}()
	select {
	case <-waiting:
		t.Fatal("the permanent close waits for the plain suspend")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	waitLifecycleDone(t, ctx, first.result)
	second := closeTestReceive(t, waiting, "the permanent close admission")
	if second.err != nil {
		t.Fatal(second.err)
	}
	closeTestReceive(t, ran, "the permanent close to run")
	waitLifecycleDone(t, ctx, second.started.result)

	loaded = controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	relation := runtimeTestSubagent("permanent-child", "parent")
	loaded.State.Subagents.Insert("permanent-child", core.SubagentMetadataFrom(&relation))
	state = testRuntimeStateWith(t, loaded)
	ready = make(chan struct{})
	release = make(chan struct{})
	permanent, err := state.admitPermanentCloseLifecycle(ctx, "permanent-child", lifecycleKindSuspend,
		lifecycleStartRequest("permanent", nil, nil), nil, true,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(ready)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, ready, "the permanent close to start")
	parentSuspend, err := state.admitPreparedLifecycle(ctx, "permanent-child", lifecycleKindSuspend,
		lifecycleStartRequest("parent", nil, nil).automatic(), nil,
		lifecycleNeverRunsWork(t, "parent suspend must join"))
	if err != nil {
		t.Fatal(err)
	}
	secondClose, err := state.admitPermanentCloseLifecycle(ctx, "permanent-child", lifecycleKindSuspend,
		lifecycleStartRequest("other close", nil, nil).automatic(), nil, true,
		lifecycleNeverRunsWork(t, "permanent close must join"))
	if err != nil {
		t.Fatal(err)
	}
	if permanent.receipt.OperationID != parentSuspend.receipt.OperationID {
		t.Fatalf("the parent's suspend started operation %s, not %s", parentSuspend.receipt.OperationID, permanent.receipt.OperationID)
	}
	if permanent.receipt.OperationID != secondClose.receipt.OperationID {
		t.Fatalf("the second close started operation %s, not %s", secondClose.receipt.OperationID, permanent.receipt.OperationID)
	}
	close(release)
	for _, result := range []lifecycleWatch{permanent.result, parentSuspend.result, secondClose.result} {
		waitLifecycleDone(t, ctx, result)
	}
}

func TestPermanentChildCloseFencesRunningSessionUntilCompletion(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert("child", runtimeTestSession("child", "workspace", core.SessionStateRunning))
			return nil
		})
		return struct{}{}
	})
	reached := make(chan struct{})
	release := make(chan struct{})
	closing, err := state.admitPermanentCloseLifecycle(ctx, "child", lifecycleKindSuspend,
		lifecycleStartRequest("close-child", nil, nil).automatic(), nil, true,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(reached)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, reached, "the close to start")
	if !state.CloseIsRequested("child") {
		t.Fatal("the close is registered")
	}
	kind, held := state.sessionGate().CloseKind("child")
	if !held || kind != core.CloseKindClose {
		t.Fatalf("close kind = %v (held %v), want Close", kind, held)
	}
	if !core.SubmissionFence(core.RecipientDispositionLive, &kind, core.RelayCommandClearContext{}).Refuse {
		t.Fatal("a live recipient under a close takes no command")
	}
	close(release)
	waitLifecycleDone(t, ctx, closing.result)
	if state.CloseIsRequested("child") {
		t.Fatal("the completed close is still registered")
	}
	if _, held := state.sessionGate().CloseKind("child"); held {
		t.Fatal("the completed close still holds the gate")
	}
}

func TestHeldCloseProjectionPreservesMissingAndTerminalSessions(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	hold := state.sessionGate().AcquireCloseKind("missing", core.CloseKindClose)
	if got, found := state.SessionState("missing"); found {
		t.Fatalf("a missing session reads %v", got)
	}
	hold.Release()
	for _, tc := range []struct {
		id    string
		state core.SessionState
	}{
		{"stopped", core.SessionStateStopped},
		{"lost", core.SessionStateLost},
		{"destroying", core.SessionStateDestroying},
	} {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				sessions.Insert(tc.id, runtimeTestSession(tc.id, "workspace", tc.state))
				return nil
			})
			return struct{}{}
		})
		hold := state.sessionGate().AcquireCloseKind(tc.id, core.CloseKindClose)
		if got, found := state.SessionState(tc.id); !found || got != tc.state {
			t.Fatalf("%s reads %v (found %v), want %v", tc.id, got, found, tc.state)
		}
		hold.Release()
	}
}

func TestCloseProjectionAndIndexFollowLiveAndTerminalTransitions(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			for _, entry := range []struct {
				id    string
				state core.SessionState
			}{
				{"running", core.SessionStateRunning},
				{"closing", core.SessionStateClosing},
				{"destroying", core.SessionStateDestroying},
				{"stopped", core.SessionStateStopped},
				{"lost", core.SessionStateLost},
				{"data-loss", core.SessionStateDestroyedWithDataLoss},
			} {
				sessions.Insert(entry.id, runtimeTestSession(entry.id, "workspace", entry.state))
			}
			return nil
		})
		owner.controllerField.State.CloseKinds.Insert("destroying", core.CloseKindSuspend)
		return struct{}{}
	})
	var holds []*core.CloseKindGuard
	for _, id := range []string{"running", "stopped", "lost", "data-loss", "missing"} {
		holds = append(holds, state.sessionGate().AcquireCloseKind(id, core.CloseKindClose))
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		var indexed []string
		for id := range owner.indexes.closing.Keys() {
			indexed = append(indexed, id)
		}
		if len(indexed) != 2 || indexed[0] != "closing" || indexed[1] != "destroying" {
			t.Fatalf("closing index = %v, want [closing destroying]", indexed)
		}
		want := map[string]core.CloseKind{
			"closing":    core.CloseKindSuspend,
			"data-loss":  core.CloseKindClose,
			"destroying": core.CloseKindSuspend,
			"lost":       core.CloseKindClose,
			"missing":    core.CloseKindClose,
			"running":    core.CloseKindClose,
			"stopped":    core.CloseKindClose,
		}
		got := owner.closingSessions().effective
		if len(got) != len(want) {
			t.Fatalf("effective = %v, want %v", got, want)
		}
		for id, kind := range want {
			if got[id] != kind {
				t.Fatalf("effective = %v, want %v", got, want)
			}
		}
		records := owner.projectedRecords()
		for id, expected := range map[string]core.SessionState{
			"running":    core.SessionStateClosing,
			"closing":    core.SessionStateClosing,
			"destroying": core.SessionStateDestroying,
			"stopped":    core.SessionStateStopped,
			"lost":       core.SessionStateLost,
			"data-loss":  core.SessionStateDestroyedWithDataLoss,
		} {
			if projected := records.GetShared(id); projected == nil || projected.State != expected {
				t.Fatalf("projected %s = %v, want %v", id, projected, expected)
			}
		}
		return struct{}{}
	})
	for _, id := range []string{"running", "closing", "destroying", "stopped", "lost", "data-loss"} {
		expected := map[string]core.SessionState{
			"running": core.SessionStateClosing, "closing": core.SessionStateClosing,
			"destroying": core.SessionStateDestroying, "stopped": core.SessionStateStopped,
			"lost": core.SessionStateLost, "data-loss": core.SessionStateDestroyedWithDataLoss,
		}[id]
		if got, found := state.SessionState(id); !found || got != expected {
			t.Fatalf("session_state(%s) = %v (found %v), want %v", id, got, found, expected)
		}
	}
	if got, found := state.SessionState("missing"); found {
		t.Fatalf("session_state(missing) = %v", got)
	}
	for _, hold := range holds {
		hold.Release()
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.GetMut("closing").State = core.SessionStateRunning
			sessions.GetMut("destroying").State = core.SessionStateStopped
			return nil
		})
		return struct{}{}
	})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if !owner.indexes.closing.IsEmpty() {
			t.Fatal("the closing index is not empty")
		}
		if len(owner.closingSessions().effective) != 0 {
			t.Fatal("a session is still closing")
		}
		return struct{}{}
	})
}

func TestRestartFenceKeepsRunningProjectionButBlocksSubmissions(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert("running", runtimeTestSession("running", "workspace", core.SessionStateRunning))
			return nil
		})
		return struct{}{}
	})
	for _, tc := range []struct {
		kind     core.CloseKind
		expected core.SessionState
	}{
		{core.CloseKindRestart, core.SessionStateRunning},
		{core.CloseKindClose, core.SessionStateClosing},
		{core.CloseKindSuspend, core.SessionStateClosing},
	} {
		hold := state.sessionGate().AcquireCloseKind("running", tc.kind)
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			if got, held := owner.inProgressCloseKind("running"); !held || got != tc.kind {
				t.Fatalf("%v: in-progress close = %v (held %v)", tc.kind, got, held)
			}
			if owner.allowsLiveSubmission("running") {
				t.Fatalf("%v: a fenced session takes a submission", tc.kind)
			}
			if projected := owner.projectedRecords().GetShared("running"); projected == nil || projected.State != tc.expected {
				t.Fatalf("%v: projection = %v, want %v", tc.kind, projected, tc.expected)
			}
			return struct{}{}
		})
		if !state.CloseIsRequested("running") {
			t.Fatalf("%v: the fence is a close request", tc.kind)
		}
		if got, found := state.SessionState("running"); !found || got != tc.expected {
			t.Fatalf("%v: session_state = %v (found %v), want %v", tc.kind, got, found, tc.expected)
		}
		hold.Release()
	}
}

func TestSessionMessageIsNotBlockedByUnfencedRestart(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert("target", runtimeTestSession("target", "workspace", core.SessionStateRunning))
			return nil
		})
		return struct{}{}
	})
	started := make(chan struct{})
	release := make(chan struct{})
	restart, err := state.startOrJoinLifecycle(ctx, "target", lifecycleKindRestart,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, started, "the restart to start")
	if _, held := state.sessionGate().CloseKind("target"); held {
		t.Fatal("an unfenced restart holds the gate")
	}
	if state.CloseIsRequested("target") {
		t.Fatal("an unfenced restart is a close request")
	}
	if got, found := state.SessionState("target"); !found || got != core.SessionStateRunning {
		t.Fatalf("session_state = %v (found %v), want Running", got, found)
	}
	if !withOwner(state, func(owner *runtimeStateOwner) bool { return owner.allowsLiveSubmission("target") }) {
		t.Fatal("the session takes a message while its restart is unfenced")
	}
	close(release)
	waitLifecycleDone(t, ctx, restart)
}
