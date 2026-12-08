// Port of the tests of mj-daemon/src/daemon/tests.rs that exercise resume.rs
// (it has no inline test module; its only `cfg(test)` item is
// `preempt_active_lifecycle`): the destroy preemption of a running lifecycle,
// resume, archive, lost-session cleanup and the destroy tree.

package daemon

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// preemptActiveLifecycle is `RuntimeState::preempt_active_lifecycle`, a
// `cfg(test)` item of resume.rs: cancel any in-flight lifecycle for the
// session and wait for it to finish, as a force destroy does.
//
// Force destruction is the escape hatch for a wedged operation, so it takes
// over rather than queueing behind one, but only after the running task has
// stopped. A lifecycle that ignores cancellation for longer than
// `forceDestroyPreemptTimeout` is reported instead of destroyed under. A
// teardown, and an operation that has committed, is waited for rather than
// cancelled; one that has committed is never cancelled.
func (r *RuntimeState) preemptActiveLifecycle(ctx context.Context, sessionID string) error {
	preemption := withOwner(r, func(owner *runtimeStateOwner) *lifecyclePreemption {
		active, ok := owner.lifecycle[sessionID]
		if !ok || !active.isRunning() {
			return nil
		}
		begun := lifecyclePreemptionBegin(active, sessionID)
		return &begun
	})
	if preemption != nil {
		return preemption.wait(ctx, r, sessionID)
	}
	return nil
}

// resumeTestTimeout bounds every wait of these tests, so a lifecycle that
// never answers fails the test instead of hanging it. The preemption wait
// itself lasts `forceDestroyPreemptTimeout`, which is real time here.
const resumeTestTimeout = 60 * time.Second

// waitResumeTest waits for a signal of a test's lifecycle work, or fails the
// test after the bound. Rust's `yield_now` lets a spawned lifecycle run to
// its first await; Go has no such point, so the work says when it began.
func waitResumeTest(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(resumeTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A second destroy of a session that is already being destroyed (a person's
// `mj destroy` of a sub-agent while its parent's destroy is destroying it)
// waits for that teardown instead of cancelling it half way (I2-9).
//
// Hard-won: 4119688f: a second destroy cancelled the first midway and broke child cleanup.
func TestForceDestructionWaitsForATeardownAlreadyRunningInsteadOfCancellingIt(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	release := make(chan struct{})
	started := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if cancelled.Load() {
				t.Error("a second destroy must not cancel a teardown in progress")
			}
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	waitResumeTest(t, started, "the teardown to start")

	waited := make(chan error, 1)
	go func() { waited <- state.preemptActiveLifecycle(ctx, "session-1") }()
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-waited:
		t.Fatalf("the second destroy waits, but it ended with %v", err)
	default:
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		active, ok := owner.lifecycle["session-1"]
		if !ok {
			t.Error("lifecycle entry")
			return struct{}{}
		}
		if active.control.Cancelled.Load() {
			t.Error("the waiting destroy cancelled the teardown")
		}
		return struct{}{}
	})

	close(release)
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("teardown finished: %v", err)
		}
	case <-time.After(resumeTestTimeout):
		t.Fatal("the second destroy did not finish once the teardown did")
	}
}

// A teardown that never finishes is still cancelled, after the wait: force
// destruction remains the escape hatch for a wedged operation.
func TestForceDestructionCancelsATeardownThatOutlivesTheWait(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	started := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			close(started)
			for !cancelled.Load() {
				select {
				case <-time.After(100 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	waitResumeTest(t, started, "the teardown to start")

	if err := state.preemptActiveLifecycle(ctx, "session-1"); err != nil {
		t.Fatalf("the wedged teardown is cancelled and stops: %v", err)
	}
}

// A destroy that meets a close past its commit (#1218) treats it as the
// teardown it is: it waits, and when the close outlives the wait it reports
// that instead of cancelling a stop that can no longer be undone.
func TestForceDestructionWaitsForACommittedCloseAndNeverCancelsIt(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	control := NewLifecycleControl()
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	// Rust's work is `std::future::pending()`: it ends only when the test's
	// runtime does.
	done := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() { close(done) })
	if _, err := state.startOrJoinLifecycleControlled(ctx, "session-1", lifecycleKindSuspend, nil, nil, &control,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			<-done
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	if !control.GrantCommit() {
		t.Fatal("the commit was refused")
	}
	waitResumeTest(t, started, "the close to start")

	err := state.preemptActiveLifecycle(ctx, "session-1")
	if err == nil || !strings.Contains(err.Error(), "can no longer be cancelled") {
		t.Fatalf("preemption error = %v, want one saying the close can no longer be cancelled", err)
	}
	if control.Cancelled.Load() {
		t.Fatal("a committed close was cancelled")
	}
}

// Hard-won: 6c9e3f638: registry admission must preserve the bounded destroy escape hatch.
func TestForceDestructionPreemptionTimesOutWithoutDestroying(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	// A lifecycle that ignores cancellation forever.
	done := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() { close(done) })
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindCreate,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			<-done
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	waitResumeTest(t, started, "the lifecycle to start")

	var ran atomic.Bool
	_, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			ran.Store(true)
			return daemonLifecycleResultDone{}, nil
		})
	if err == nil || !strings.Contains(errorChainText(err), "did not stop after cancellation") {
		t.Fatalf("destroy error = %v, want one saying the operation did not stop after cancellation", err)
	}
	if ran.Load() {
		t.Fatal("destroy must not run beneath a lifecycle that ignores cancellation")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if len(owner.lifecycleIntents) != 0 {
			t.Errorf("lifecycle intents left behind: %d", len(owner.lifecycleIntents))
		}
		return struct{}{}
	})
}
