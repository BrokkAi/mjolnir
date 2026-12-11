// Port of the lifecycle control tests of mj-daemon/src/daemon/tests.rs
// (3771-3988): how a cancel, a commit and a shutdown stop decide one winner
// and what each of them reports.

package daemon

import (
	"context"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// lifecycleControlTestTimeout bounds every wait of these tests, so an
// operation that never stops fails the test instead of hanging it.
const lifecycleControlTestTimeout = 60 * time.Second

// lifecycleControlOperation is the `operation` closure of
// `only_a_shutdown_cancel_reports_that_the_daemon_stopped`: a running
// lifecycle of a person over control.
func lifecycleControlOperation(kind lifecycleKind, control LifecycleControl) *activeLifecycle {
	_, result := async.NewWatch[*lifecycleResult](nil)
	_, acceptance := async.NewWatch(&async.Result[struct{}]{})
	return &activeLifecycle{
		origin:                core.LifecycleOriginPerson,
		acceptance:            acceptance,
		moveOperationID:       nil,
		restartIntent:         nil,
		upgradeWork:           async.NewMutex[*core.UpgradeWork](nil),
		phase:                 lifecyclePhaseExecuting{},
		operationID:           "operation",
		control:               control,
		kind:                  kind,
		startedAtEpochSeconds: 1,
		activeStages: map[core.ProvisionStage]struct {
			V0 int
			V1 uint64
		}{},
		progress:          newLifecycleProgress(),
		resumeWorkspaceID: nil,
		resumeDestination: nil,
		notice:            nil,
		requestKey:        nil,
		moveGuard:         nil,
		result:            result,
	}
}

func TestCreateCancellationAndCommitHaveOneWinner(t *testing.T) {
	for range 32 {
		control := NewLifecycleControl()
		var arrived sync.WaitGroup
		arrived.Add(2)
		cancelledResult := make(chan bool, 1)
		go func() {
			arrived.Done()
			arrived.Wait()
			cancelledResult <- control.RequestCancel("test cancellation")
		}()
		arrived.Done()
		arrived.Wait()
		committed := control.GrantCommit()
		var cancelled bool
		select {
		case cancelled = <-cancelledResult:
		case <-time.After(lifecycleControlTestTimeout):
			t.Fatal("the canceller did not finish")
		}
		if committed == cancelled {
			t.Fatalf("committed = %v, cancelled = %v: exactly one must win", committed, cancelled)
		}
		if got := control.Cancelled.Load(); got != cancelled {
			t.Fatalf("the cancel flag = %v, want %v", got, cancelled)
		}
		if control.isCancellable() {
			t.Fatal("a decided control is still cancellable")
		}
		if control.RequestCancel("test cancellation") {
			t.Fatal("a second cancel was accepted")
		}
		if control.GrantCommit() {
			t.Fatal("a second commit was granted")
		}
	}
}

// Failure rollback and a concurrent commit must have one winner, while a
// later real failure still owns the outcome after an external cancellation.
func TestFailureCancellationOwnsOutcomeAndCannotOverrideCommit(t *testing.T) {
	control := NewLifecycleControl()
	if !control.RequestCancel("person cancel") || !control.cancelForFailure("publication failed") {
		t.Fatal("expected cancellation and failure rollback to be accepted")
	}
	if external, failure := control.cancellationDisposition(); external || !failure {
		t.Fatalf("disposition = external %v, failure %v", external, failure)
	}
	if !control.cancelAccepted() || !control.Cancelled.Load() || control.GrantCommit() {
		t.Fatal("failure rollback must stop work and prevent commit")
	}
	for range 32 {
		control := NewLifecycleControl()
		var arrived sync.WaitGroup
		arrived.Add(2)
		failed := make(chan bool, 1)
		go func() {
			arrived.Done()
			arrived.Wait()
			failed <- control.cancelForFailure("publication failed")
		}()
		arrived.Done()
		arrived.Wait()
		committed := control.GrantCommit()
		if failure := <-failed; committed == failure {
			t.Fatalf("commit = %v, failure rollback = %v: exactly one must win", committed, failure)
		}
	}
}

// An operation that sees `cancelled` set by shutdown must also see that
// shutdown stopped it, or it would take the daemon's exit for a person's
// cancel and record a rollback. Shutdown is published before the flag.
func TestAShutdownStopIsVisibleBeforeTheCancelledFlagIs(t *testing.T) {
	for _, committed := range []bool{false, true} {
		for range 200 {
			control := NewLifecycleControl()
			if committed && !control.GrantCommit() {
				t.Fatal("the commit was refused")
			}
			var stop atomic.Bool
			observed := make(chan struct{})
			go func() {
				defer close(observed)
				for !control.Cancelled.Load() {
					if stop.Load() {
						return
					}
					runtime.Gosched()
				}
				if !control.StoppedForShutdown() {
					t.Error("the cancelled flag was visible before the shutdown stop")
				}
			}()
			if committed {
				control.interrupt()
			} else if !control.cancelForShutdown() {
				stop.Store(true)
				<-observed
				t.Fatal("the shutdown cancel of an open control was refused")
			}
			select {
			case <-observed:
			case <-time.After(lifecycleControlTestTimeout):
				stop.Store(true)
				<-observed
				t.Fatal("the observer did not see the cancelled flag")
			}
		}
	}
}

func TestLifecycleCancelCauseIsRecordedOnlyForAcceptedCancel(t *testing.T) {
	control := NewLifecycleControl()
	if !control.RequestCancel("person cancellation") {
		t.Fatal("the first cancel was refused")
	}
	if cause, set := control.cancelCause(); !set || cause != "person cancellation" {
		t.Fatalf("cancel cause = %q (set %v), want the person's", cause, set)
	}
	if control.RequestCancel("shutdown") {
		t.Fatal("a second cancel was accepted")
	}
	if cause, set := control.cancelCause(); !set || cause != "person cancellation" {
		t.Fatalf("cancel cause = %q (set %v), want the first cancel's", cause, set)
	}

	committed := NewLifecycleControl()
	if !committed.GrantCommit() {
		t.Fatal("the commit was refused")
	}
	if committed.RequestCancel("late cancellation") {
		t.Fatal("a cancel after the commit was accepted")
	}
	if cause, set := committed.cancelCause(); set {
		t.Fatalf("a refused cancel recorded the cause %q", cause)
	}
}

// A child launch that an explicit daemon stop cancelled reported only
// "operation cancelled", which its parent could not tell from a fault on the
// target. The control records which cancel won, so a person's cancel that
// came first is never blamed on the shutdown that followed it, except for
// the cleanup that shutdown itself interrupts (#1678).
//
// Hard-won: #1321: a daemon stop cancelled a child launch and the failure did not say so.
func TestOnlyAShutdownCancelReportsThatTheDaemonStopped(t *testing.T) {
	// Windows has no `sh`: the test runs its own binary as the child that
	// sleeps.
	const sleepChild = "MJ_TEST_SHUTDOWN_CANCEL_SLEEP_CHILD"
	if _, isSleepChild := os.LookupEnv(sleepChild); runtime.GOOS == "windows" && isSleepChild {
		time.Sleep(30 * time.Second)
		return
	}

	control := NewLifecycleControl()
	if !lifecycleControlOperation(lifecycleKindCreate, control).interruptForShutdown() {
		t.Fatal("shutdown did not stop an open create")
	}
	if !control.Cancelled.Load() {
		t.Fatal("the shutdown stop of a create did not set the cancel flag")
	}
	if !control.StoppedForShutdown() {
		t.Fatal("a shutdown stop is not reported as the daemon stopping")
	}

	control = NewLifecycleControl()
	cancelled := lifecycleControlOperation(lifecycleKindCreate, control)
	if !cancelled.requestCancel("test-session", "person cancellation") {
		t.Fatal("the person's cancel was refused")
	}
	if cancelled.interruptForShutdown() {
		t.Fatal("shutdown stopped the rollback of a cancelled create")
	}
	if !control.Cancelled.Load() {
		t.Fatal("the cancel flag is not set after the person's cancel")
	}
	if control.StoppedForShutdown() {
		t.Fatal("a person's cancel is blamed on the daemon stopping")
	}

	// A committed create is not stopped by shutdown, so its commands never
	// fail as cancelled and nothing may blame the daemon.
	control = NewLifecycleControl()
	if !control.GrantCommit() {
		t.Fatal("the commit was refused")
	}
	if lifecycleControlOperation(lifecycleKindCreate, control).interruptForShutdown() {
		t.Fatal("shutdown stopped a committed create")
	}
	if control.StoppedForShutdown() {
		t.Fatal("a committed create is blamed on the daemon stopping")
	}

	// Any other committed operation is interrupted, and only shutdown does that.
	control = NewLifecycleControl()
	if !control.GrantCommit() {
		t.Fatal("the commit was refused")
	}
	if !lifecycleControlOperation(lifecycleKindSuspend, control).interruptForShutdown() {
		t.Fatal("shutdown did not interrupt a committed suspend")
	}
	if !control.StoppedForShutdown() {
		t.Fatal("an interrupted suspend is not reported as the daemon stopping")
	}

	// A person's cancel wins first and its cleanup runs; shutdown then still
	// stops that cleanup, and the lost commit decision stays lost.
	control = NewLifecycleControl()
	cancelled = lifecycleControlOperation(lifecycleKindSuspend, control)
	if !cancelled.requestCancel("test-session", "person cancellation") {
		t.Fatal("the person's cancel was refused")
	}
	if control.StoppedForShutdown() {
		t.Fatal("a person's cancel is blamed on the daemon stopping")
	}
	if !cancelled.interruptForShutdown() {
		t.Fatal("shutdown did not stop the cleanup of a cancelled suspend")
	}
	if !control.StoppedForShutdown() {
		t.Fatal("the interrupted cleanup is not reported as the daemon stopping")
	}
	if control.GrantCommit() {
		t.Fatal("a commit was granted after the person's cancel")
	}
	if cause, set := control.cancelCause(); !set || cause != "person cancellation" {
		t.Fatalf("cancel cause = %q (set %v), want the person's", cause, set)
	}
	woken := make(chan struct{})
	waiters, stopWaiters := context.WithCancel(t.Context())
	defer stopWaiters()
	go func() {
		control.shutdownStopped(waiters)
		close(woken)
	}()
	select {
	case <-woken:
	case <-time.After(lifecycleControlTestTimeout):
		t.Fatal("shutdown after a person's cancel must wake its waiters")
	}
	// The executor built from the control sees the shutdown as its own token.
	if executor := control.executor(); !executor.ShutdownInterrupted() {
		t.Fatal("the executor does not see the shutdown")
	}

	// The dashboard moves a cancelled Restart or container upgrade to its own
	// phase; shutdown must still stop that rollback, a Resume's too. Each
	// lifecycle's executor comes from its control, so the shutdown-only view
	// of it ends a stalled command at once.
	for _, step := range []struct {
		kind  lifecycleKind
		phase lifecyclePhase
	}{
		{lifecycleKindRestart, lifecyclePhaseCancellingRestart{}},
		{lifecycleKindUpgradeContainer, lifecyclePhaseCancellingRestart{}},
		{lifecycleKindResume, lifecyclePhaseCancelling{}},
		{lifecycleKindSuspend, lifecyclePhaseExecuting{}},
		{lifecycleKindMove, lifecyclePhaseMovingDestination{}},
	} {
		kind, phase := step.kind, step.phase
		_, restart := phase.(lifecyclePhaseCancellingRestart)
		control := NewLifecycleControl()
		cancelled := lifecycleControlOperation(kind, control)
		switch phase.(type) {
		case lifecyclePhaseExecuting, lifecyclePhaseMovingDestination:
			// A phone action cancels the control and leaves the phase alone.
			if !control.RequestCancel("phone action cancel") {
				t.Fatalf("%s: the phone action's cancel was refused", kind.label())
			}
		default:
			if !cancelled.requestCancel("test-session", "person cancel from dashboard") {
				t.Fatalf("%s: the dashboard's cancel was refused", kind.label())
			}
		}
		cancelled.phase = phase
		if control.StoppedForShutdown() {
			t.Fatalf("%s: a cancel is blamed on the daemon stopping", kind.label())
		}
		if got := cancelled.cancelledRestartReleasesIntent(); got != restart {
			t.Fatalf("%s: cancelled restart releases its intent = %v, want %v", kind.label(), got, restart)
		}

		executor := control.executor()
		command := core.NewCommandSpec("sh", []string{"-c", "sleep 30"})
		if runtime.GOOS == "windows" {
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			command = core.NewCommandSpec(executable, []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$"})
			command.Env[sleepChild] = "1"
		}
		type rollbackOutcome struct {
			err     error
			elapsed time.Duration
		}
		rollback := make(chan rollbackOutcome, 1)
		go func() {
			started := time.Now()
			_, err := core.NewShutdownOnly(executor).Execute(&command)
			rollback <- rollbackOutcome{err: err, elapsed: time.Since(started)}
		}()
		time.Sleep(300 * time.Millisecond)
		if !cancelled.interruptForShutdown() {
			t.Fatalf("%s: shutdown did not stop the rollback", kind.label())
		}
		var outcome rollbackOutcome
		select {
		case outcome = <-rollback:
		case <-time.After(lifecycleControlTestTimeout):
			t.Fatalf("%s: shutdown did not end the stalled rollback command", kind.label())
		}
		if outcome.err == nil || !strings.Contains(outcome.err.Error(), "operation cancelled") {
			t.Fatalf("%s: rollback error = %v, want one saying the operation was cancelled", kind.label(), outcome.err)
		}
		if outcome.elapsed >= 20*time.Second {
			t.Fatalf("%s: the rollback command ran for %v", kind.label(), outcome.elapsed)
		}

		if !control.StoppedForShutdown() {
			t.Fatalf("%s: the stopped rollback is not reported as the daemon stopping", kind.label())
		}
		// The dying daemon leaves the durable intent to its successor.
		if cancelled.cancelledRestartReleasesIntent() {
			t.Fatalf("%s: the dying daemon released the durable intent", kind.label())
		}
		if control.GrantCommit() {
			t.Fatalf("%s: a commit was granted after the cancel", kind.label())
		}
		if !control.executor().ShutdownInterrupted() {
			t.Fatalf("%s: the executor does not see the shutdown", kind.label())
		}
	}
}
