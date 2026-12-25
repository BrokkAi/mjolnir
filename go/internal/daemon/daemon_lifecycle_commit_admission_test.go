package daemon

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A lifecycle that starts committed, run with a control its caller holds, is
// refused when the caller's cancel lands after admission's cancel check but
// before the commit. Once the commit wins, the caller's cancel is refused and
// the lifecycle runs. A refused request leaves the completed lifecycle it
// would have superseded in place.
func TestCallerCancelBeforeAStartsCommittedLifecycleCommitsRefusesAdmission(t *testing.T) {
	const child = "MJ_TEST_COMMIT_ADMISSION_CANCEL"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "commit-admission-cancel").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	const id = "destroying"
	sessions := core.NewStateState()
	// A Suspend of a record already removing its target starts committed.
	sessions.Sessions.Insert(id, runtimeTestSession(id, "workspace", core.SessionStateDestroying))
	state := testRuntimeStateWith(t, controller.Controller{Config: core.DefaultConfig(), State: sessions})
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	ran := make(chan struct{}, 2)
	work := func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		ran <- struct{}{}
		return daemonLifecycleResultDone{}, nil
	}

	cancelled := NewLifecycleControl()
	lifecycleCommitDecided = func(sessionID string) {
		if sessionID == id && !cancelled.RequestCancel("the person cancelled the action") {
			t.Error("the cancel before the commit was refused")
		}
	}
	t.Cleanup(func() { lifecycleCommitDecided = nil })
	started, err := state.startOrJoinLifecycleControlled(ctx, id, lifecycleKindSuspend, nil, nil, &cancelled, work)
	if started != nil {
		started.Close()
	}
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("a lifecycle cancelled before its commit was admitted: err = %v", err)
	}
	if registered := withOwner(state, func(owner *runtimeStateOwner) bool {
		return owner.lifecycle[id] != nil
	}); registered {
		t.Fatal("the refused lifecycle was registered")
	}

	lifecycleCommitDecided = nil
	committed := NewLifecycleControl()
	result, err := state.startOrJoinLifecycleControlled(ctx, id, lifecycleKindSuspend, nil, nil, &committed, work)
	if err != nil {
		t.Fatal(err)
	}
	if committed.RequestCancel("the person cancelled too late") {
		t.Fatal("a cancel after the commit was accepted")
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, result); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 {
		t.Fatalf("the work ran %d times, want once", len(ran))
	}

	// A refused request that would supersede a completed one leaves the
	// completed one, and what it owns, in place.
	retained := func() string {
		return withOwner(state, func(owner *runtimeStateOwner) string {
			if active := owner.lifecycle[id]; active != nil && !active.isRunning() {
				return active.operationID
			}
			return ""
		})
	}
	awaitCondition(t, "the committed lifecycle to complete", func() bool { return retained() != "" })
	completed := retained()
	// The completion reloaded the controller from the store, which never
	// held this record.
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.controller().State.Sessions.Insert(id, runtimeTestSession(id, "workspace", core.SessionStateDestroying))
		return struct{}{}
	})
	superseding := NewLifecycleControl()
	lifecycleCommitDecided = func(sessionID string) {
		if sessionID == id && !superseding.RequestCancel("the person cancelled the action") {
			t.Error("the cancel before the commit was refused")
		}
	}
	key := "another request"
	started, err = state.startOrJoinLifecycleControlled(ctx, id, lifecycleKindSuspend, nil, &key, &superseding, work)
	if started != nil {
		started.Close()
	}
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("a superseding lifecycle cancelled before its commit was admitted: err = %v", err)
	}
	if got := retained(); got != completed {
		t.Fatalf("the refused request replaced the completed lifecycle %q with %q", completed, got)
	}
	if len(ran) != 1 {
		t.Fatalf("the work ran %d times, want once", len(ran))
	}
}
