// Port of the inline test module `tests` of
// mj-daemon/src/daemon/session_lifecycle.rs.

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// lifecycleTestState is `test_runtime_state()` for a lifecycle test. The
// store is a private directory of the test, so the lifecycle's own reads and
// writes (the failure record, the pending notice delivery) never touch a real
// instance. It skips the test while a function the lifecycle's task reaches
// is still a stub of the port.
func lifecycleTestState(t *testing.T) *RuntimeState {
	t.Helper()
	// Not t.TempDir: a lifecycle's daemon-owned follow-up work (the pending
	// notice delivery) may still be opening the store as the test ends, and
	// it would fail the removal of a directory it writes into.
	root, err := os.MkdirTemp("", "daemon-lifecycle-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	state := testRuntimeState(t)
	// A lifecycle's own task reaches these before it publishes its result.
	skipWhenUnported(t, func() {
		_, _ = blocking(context.Background(), func() (struct{}, error) { return struct{}{}, nil })
		_ = reachTestHook(context.Background(), "lifecycle_reservation_before_result_publication")
	})
	return state
}

// Hard-won: #1507: quit waited for completion instead of daemon ownership transfer.
func TestLifecycleAcceptanceWaitsForPreparationButNotExecution(t *testing.T) {
	ctx := context.Background()
	state := lifecycleTestState(t)
	prepared, preparation := async.NewWatch[*async.Result[struct{}]](nil)
	release := async.NewNotify()
	started, err := state.admitPreparedLifecycle(ctx, "session-acceptance", lifecycleKindResume,
		lifecycleStartRequest("selected-destination", nil, nil), preparation,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			if err := release.Notified(ctx); err != nil {
				return nil, err
			}
			if cancelled.Load() {
				return nil, errors.New("dropping an observer cancelled accepted work")
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	receipt := started.receipt
	// Acceptance is still pending: neither the preparation nor the work has
	// published anything for it to return on.
	if started.acceptance.Borrow() != nil || started.result.Borrow() != nil {
		t.Fatal("acceptance resolved before preparation finished")
	}
	type accepted struct {
		receipt client.LifecycleReceipt
		err     error
	}
	acceptance := make(chan accepted, 1)
	go func() {
		receipt, err := started.accepted(ctx)
		acceptance <- accepted{receipt: receipt, err: err}
	}()
	runtime.Gosched()
	select {
	case early := <-acceptance:
		t.Fatalf("acceptance returned before preparation finished: %+v", early)
	default:
	}
	prepared.SendReplace(&async.Result[struct{}]{})
	confirmed := <-acceptance
	if confirmed.err != nil {
		t.Fatal(confirmed.err)
	}
	if confirmed.receipt != receipt {
		t.Fatalf("receipt = %+v, want %+v", confirmed.receipt, receipt)
	}
	if !withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[receipt.SessionID].isRunning() }) {
		t.Fatal("the accepted lifecycle is not running")
	}
	observerCtx, abort := context.WithCancel(ctx)
	observed := make(chan error, 1)
	go func() {
		_, err := state.waitSessionLifecycle(observerCtx, receipt)
		observed <- err
	}()
	runtime.Gosched()
	abort()
	if err := <-observed; !errors.Is(err, context.Canceled) {
		t.Fatalf("an aborted observer returned %v, want a cancellation", err)
	}
	release.NotifyOne()
	completion, err := state.waitSessionLifecycle(ctx, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, done := completion.(client.LifecycleCompletionDone); !done {
		t.Fatalf("completion = %#v, want Done", completion)
	}
	if withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[receipt.SessionID].isRunning() }) {
		t.Fatal("the completed lifecycle is still running")
	}
	newer, err := state.admitPreparedLifecycle(ctx, receipt.SessionID, lifecycleKindResume,
		lifecycleStartRequest("different-destination", nil, nil), nil,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if newer.receipt.OperationID == receipt.OperationID {
		t.Fatalf("a new request kept the completed operation %s", receipt.OperationID)
	}
	completion, err = state.waitSessionLifecycle(ctx, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, done := completion.(client.LifecycleCompletionDone); !done {
		t.Fatalf("completion = %#v, want original Done", completion)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, newer.result); err != nil {
		t.Fatal(err)
	}
}

func TestUnavailableLifecycleObservationCrossesTheWireAsATypedError(t *testing.T) {
	ctx := context.Background()
	state := lifecycleTestState(t)
	failed, err := state.admitPreparedLifecycle(ctx, "failed-observation", lifecycleKindRestart,
		lifecycleStartRequest("selected-checkpoint", nil, nil), nil,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			reason := sessiontypes.LifecycleFailureReasonRestartCheckpoint
			rejected := &sessionruntime.RelayRejected{Err: core.RelayProtocolError{
				Code:      core.RelayErrorCodeInvalidState,
				Message:   core.PublicRefusalUncertainSteering,
				Retryable: false,
				Detail:    nil,
			}}
			withReason := &errorContext{message: reason.String(), cause: rejected, value: reason}
			return nil, &errorContext{message: "private worker path /secret", cause: withReason}
		})
	if err != nil {
		t.Fatal(err)
	}
	failedReceipt := failed.receipt
	if _, err := runtimeStateWaitLifecycleResult(ctx, failed.result); err == nil {
		t.Fatal("the failing lifecycle reported success")
	}
	api := startTestDashboardHTTPAPI(t, state)
	receipt := client.LifecycleReceipt{SessionID: "session-observation", OperationID: failedReceipt.OperationID}
	unavailable, err := api.HTTP.WaitSessionLifecycle(ctx, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if actual, ok := unavailable.(client.LifecycleCompletionLifecycleObservationUnavailable); !ok || actual.Receipt != receipt {
		t.Fatalf("completion = %#v, want an unavailable observation of %+v", unavailable, receipt)
	}
	failure, err := api.HTTP.WaitSessionLifecycle(ctx, failedReceipt)
	if err != nil {
		t.Fatal(err)
	}
	detail, ok := failure.(client.LifecycleCompletionLifecycleFailed)
	if !ok || !strings.Contains(detail.Detail, "Restart failed: Environment kept; the worker refused the checkpoint: Resolve uncertain steering delivery") || strings.Contains(detail.Detail, "/secret") {
		t.Fatalf("completion = %#v, want the public Restart failure without the private path", failure)
	}
	api.Stop(t)
}

func TestSuspendRefusalCodeSurvivesLifecycleWaitOverHTTP(t *testing.T) {
	ctx := t.Context()
	state := lifecycleTestState(t)
	const message = "Managed checkout is missing"
	started, err := state.admitPreparedLifecycle(ctx, "failed-suspend", lifecycleKindSuspend,
		lifecycleStartRequest("selected-checkpoint", nil, nil), nil,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return nil, core.RefusalPrecondition(message).WithCode(core.SuspendBlockerMissingManagedCheckout).Final()
		})
	if err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	completion, err := api.HTTP.WaitSessionLifecycle(ctx, started.receipt)
	if err != nil {
		t.Fatal(err)
	}
	failure, ok := completion.(client.LifecycleCompletionLifecycleFailed)
	if !ok || failure.Code != core.SuspendBlockerMissingManagedCheckout || !strings.Contains(failure.Detail, message) {
		t.Fatalf("completion = %#v, want the missing checkout refusal and its public detail", completion)
	}
}
