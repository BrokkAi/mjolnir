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

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// emptyTestController is `empty_test_controller` of daemon/tests.rs, which
// has no Go port yet.
func emptyTestController() (controller.Controller, error) {
	return controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}, nil
}

// testRuntimeState is `test_runtime_state` of daemon/tests.rs, which has no
// Go port yet. It builds the same state: a remote session manager, its gate,
// and a controller that loads empty. It has no worker upgrade coordinator
// (WorkerUpgradeCoordinator::spawn is not ported yet), which the lifecycle
// tests never reach. The store is a private directory of the test, so the
// lifecycle's own reads and writes never touch a real instance.
func testRuntimeState(t *testing.T) *RuntimeState {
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
	remote, err := sessionruntime.SpawnRemoteSessionManager(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := remote.Shutdown.Shutdown(context.Background()); err != nil {
			t.Errorf("shut the session manager down: %v", err)
		}
	})
	initial, _ := emptyTestController()
	var state *RuntimeState
	requirePorted(t, func() {
		state = runtimeStateNewWithControllerLoader(remote.Control, initial, remote.Control.SessionGate, nil, nil, emptyTestController)
	})
	// A lifecycle's own task reaches these before it publishes its result.
	requirePorted(t, func() {
		_, _ = blocking(context.Background(), func() (struct{}, error) { return struct{}{}, nil })
		_ = reachTestHook(context.Background(), "lifecycle_reservation_before_result_publication")
	})
	return state
}

// requirePorted skips the test when what probe calls is still a stub of the
// port, naming the stub, and runs it for real once it is filled in.
func requirePorted(t *testing.T, probe func()) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			if text, ok := recovered.(string); ok && strings.HasPrefix(text, "unported: ") {
				t.Skipf("needs %s (not yet ported)", strings.TrimPrefix(text, "unported: "))
			}
			panic(recovered)
		}
	}()
	probe()
}

// Hard-won: #1507: quit waited for completion instead of daemon ownership transfer.
func TestLifecycleAcceptanceWaitsForPreparationButNotExecution(t *testing.T) {
	ctx := context.Background()
	state := testRuntimeState(t)
	prepared, preparation := sessionruntime.NewWatch[*sessionruntime.Result[struct{}]](nil)
	release := controller.NewNotify()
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
	prepared.SendReplace(&sessionruntime.Result[struct{}]{})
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
	if _, unavailable := completion.(client.LifecycleCompletionLifecycleObservationUnavailable); !unavailable {
		t.Fatalf("completion = %#v, want an unavailable observation", completion)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, newer.result); err != nil {
		t.Fatal(err)
	}
}

func TestUnavailableLifecycleObservationCrossesTheWireAsATypedError(t *testing.T) {
	ctx := context.Background()
	state := testRuntimeState(t)
	// The failed Restart records its public failure on the session.
	requirePorted(t, func() { _, _ = new(controller.Controller).RecordFailedClose("probe", "probe", nil) })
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
	receipt := client.LifecycleReceipt{SessionID: "session-observation", OperationID: "superseded"}
	unavailable, err := state.waitSessionLifecycle(ctx, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if actual, ok := unavailable.(client.LifecycleCompletionLifecycleObservationUnavailable); !ok || actual.Receipt != receipt {
		t.Fatalf("completion = %#v, want an unavailable observation of %+v", unavailable, receipt)
	}
	failure, err := state.waitSessionLifecycle(ctx, failedReceipt)
	if err != nil {
		t.Fatal(err)
	}
	detail, ok := failure.(client.LifecycleCompletionLifecycleFailed)
	if !ok || !strings.Contains(detail.Detail, "Restart failed: Environment kept; the worker refused the checkpoint: Resolve uncertain steering delivery") || strings.Contains(detail.Detail, "/secret") {
		t.Fatalf("completion = %#v, want the public Restart failure without the private path", failure)
	}
	// The rest of the Rust test sends the same two observations through the
	// dashboard HTTP API (`start_test_dashboard_http_api`), which has no Go
	// port yet; the daemon's answers above are what that API carries.
	t.Skip("needs daemon/tests.rs start_test_dashboard_http_api (the HTTP round trip; not yet ported)")
}
