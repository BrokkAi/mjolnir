package daemon

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A queued request whose cancel was accepted before the lifecycle it waits for
// ended must be refused, even when its admission pass began before the cancel.
func TestQueuedLifecycleCancelledBeforeItsPredecessorEndsIsNotAdmitted(t *testing.T) {
	const child = "MJ_TEST_QUEUED_LIFECYCLE_CANCEL"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "queued-lifecycle-cancel").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	const id = "queued-cancel"
	finish := make(chan struct{})
	first, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindResume,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			select {
			case <-finish:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	var armed atomic.Bool
	paused := make(chan struct{})
	resume := make(chan struct{})
	lifecycleAdmissionPassStarted = func(sessionID string) {
		if sessionID == id && armed.CompareAndSwap(true, false) {
			close(paused)
			<-resume
		}
	}
	t.Cleanup(func() { lifecycleAdmissionPassStarted = nil })
	control := NewLifecycleControl()
	queued := make(chan error, 1)
	goLogged("the queued lifecycle request", func() {
		started, err := state.startOrJoinLifecycleControlled(ctx, id, lifecycleKindSuspend, nil, nil, &control,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				return daemonLifecycleResultDone{}, nil
			})
		if started != nil {
			started.Close()
		}
		queued <- err
	})
	awaitCondition(t, "the request to queue behind the running lifecycle", func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool {
			return len(owner.lifecycleIntents[id]) > 0
		})
	})
	// Wake the waiter for one more pass and hold that pass before its decision.
	armed.Store(true)
	state.publishRevision()
	<-paused
	if !control.RequestCancel("cancel the queued request") {
		t.Fatal("the queued request's cancel was refused")
	}
	close(finish)
	if _, err := runtimeStateWaitLifecycleResult(ctx, first); err != nil {
		t.Fatal(err)
	}
	awaitCondition(t, "the earlier lifecycle to end", func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool {
			active := owner.lifecycle[id]
			return active == nil || !active.isRunning()
		})
	})
	close(resume)
	if err := <-queued; !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("the cancelled queued request was admitted: err = %v", err)
	}
}
