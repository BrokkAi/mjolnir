// Port of mj-daemon/src/daemon/tests.rs, lines 55-700 (dmn-t, D1): the
// protocol-compatibility check, the lifecycle failure's refusal, the worker
// polling owner, the failed-lifecycle notice, the cancellation gate of a close,
// the interrupted-lifecycle report, and the close route.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestNewerDaemonProtocolRequiresUpdatingTheClient(t *testing.T) {
	metadata := func(protocolVersion uint32) client.DaemonMetadata {
		return client.DaemonMetadata{
			ProtocolVersion: protocolVersion,
			Pid:             uint32(os.Getpid()),
			Address:         netip.MustParseAddrPort("127.0.0.1:1"),
			Token:           "tok",
			StartedAt:       "2026-09-01T07:48:14Z",
			BuildVersion:    "9.9.9",
			InstanceID:      "",
			Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
		}
	}
	if err := client.EnsureSupportedDaemonProtocol(metadata(client.ProtocolVersion)); err != nil {
		t.Fatalf("the current protocol was refused: %v", err)
	}
	if err := client.EnsureSupportedDaemonProtocol(metadata(client.ProtocolVersion - 1)); err != nil {
		t.Fatalf("the previous protocol was refused: %v", err)
	}
	err := client.EnsureSupportedDaemonProtocol(metadata(client.ProtocolVersion + 1))
	if err == nil {
		t.Fatal("a newer protocol was accepted")
	}
	message := err.Error()
	// The two protocol numbers are not enough to find the stale binary.
	if !strings.Contains(message, "version 9.9.9") {
		t.Fatalf("the message does not name the daemon's version: %s", message)
	}
	if !strings.Contains(message, "first on PATH") {
		t.Fatalf("the message does not say how to find the right binary: %s", message)
	}
}

// Hard-won: 796d055c: actionable lifecycle refusals became generic HTTP 500 responses.
func TestALifecycleFailureCarriesARefusalAcrossItsResultChannel(t *testing.T) {
	refusal := core.RefusalPrecondition("repository \"app\" needs a network Git remote")
	refused := lifecycleFailureOf(fmt.Errorf("provision the session target: %w", refusal))
	rebuilt := refused.intoError()
	got, ok := core.RefusalOf(rebuilt)
	if !ok {
		t.Fatal("a waiter reading the channel must still see the reason, not a bare string")
	}
	if got.Message() != "repository \"app\" needs a network Git remote" {
		t.Fatalf("a waiter reading the channel must still see the reason, not a bare string: %q", got.Message())
	}

	final := core.RefusalPrecondition("Start a new session.").Final()
	failure := lifecycleFailureOf(final.Wrap(fmt.Errorf("target missing")))
	got, ok = core.RefusalOf(failure.intoError())
	if !ok || !got.IsFinal() {
		t.Fatal("the waiter lost the final refusal")
	}
	if text := failure.publicMessage("Wake failed", "123"); text != "Wake failed: Start a new session. Reference 123." {
		t.Fatalf("unexpected final guidance: %q", text)
	}

	internal := lifecycleFailureOf(fmt.Errorf("ssh host build-07 refused"))
	if internal.refusal != nil {
		t.Fatalf("an internal failure carries a refusal: %v", internal.refusal)
	}
	if !strings.Contains(internal.detail, "build-07") {
		t.Fatalf("the detail lost the host: %q", internal.detail)
	}
}

// A waiter's error reads as the failure's detail, which already holds the
// text of every layer, refusal and reason included: rebuilding the error must
// not add them a second time (#3023).
func TestARebuiltLifecycleFailureReadsAsItsDetail(t *testing.T) {
	refusal := core.RefusalPrecondition(`profile "codex": Codex login file auth.json is missing; run ` + "`mj login --profile codex`")
	reason := sessiontypes.LifecycleFailureReasonSuspendPending
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"wrapped refusal", fmt.Errorf("stage the current worker and profile login for the parked session: %w", refusal),
			"stage the current worker and profile login for the parked session: " + refusal.Message()},
		{"refusal with a cause", fmt.Errorf("wake: %w", refusal.Wrap(errors.New("auth.json: no such file"))),
			"wake: " + refusal.Message() + ": auth.json: no such file"},
		{"reason over a refusal", &errorContext{message: reason.String(), cause: fmt.Errorf("stop: %w", refusal), value: reason},
			reason.String() + ": stop: " + refusal.Message()},
		{"local store failure", &store.LocalFailure{Cause: fmt.Errorf("record the wake: %w", refusal)},
			"record the wake: " + refusal.Message()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := lifecycleFailureOf(tc.err)
			rebuilt := failure.intoError()
			for _, got := range []string{failure.detail, errorChainText(rebuilt), phoneActionFailureOf(rebuilt).detail} {
				if got != tc.want {
					t.Fatalf("detail = %q, want %q", got, tc.want)
				}
			}
			if _, ok := core.RefusalOf(rebuilt); !ok {
				t.Fatal("the rebuilt error lost its refusal")
			}
			var carried sessiontypes.LifecycleFailureReason
			if errors.As(tc.err, &carried) != errors.As(rebuilt, &carried) {
				t.Fatal("the rebuilt error does not carry the same reason")
			}
			if store.IsLocalFailure(tc.err) != store.IsLocalFailure(rebuilt) {
				t.Fatal("the rebuilt error does not carry the same local store failure")
			}
		})
	}
}

func TestGracefulCloseRetiresWorkerPollingOnlyDuringTargetTeardown(t *testing.T) {
	state := func(s core.SessionState) *core.SessionState { return &s }
	for _, tc := range []struct {
		kind    lifecycleKind
		durable core.SessionState
		owns    bool
	}{
		{lifecycleKindSuspend, core.SessionStateRunning, false},
		{lifecycleKindSuspend, core.SessionStateCheckpointing, false},
		{lifecycleKindSuspend, core.SessionStateClosing, false},
		{lifecycleKindSuspend, core.SessionStateDestroying, true},
		{lifecycleKindForceDestroy, core.SessionStateRunning, true},
	} {
		if got := lifecycleOwnsWorkerTarget(tc.kind, state(tc.durable)); got != tc.owns {
			t.Errorf("lifecycleOwnsWorkerTarget(%v, %s) = %v, want %v", tc.kind, tc.durable, got, tc.owns)
		}
	}
}

func TestRestartKeepsRelayOwnershipThroughCheckpointAndCanRecoverClosingState(t *testing.T) {
	state := func(s core.SessionState) *core.SessionState { return &s }
	for _, tc := range []struct {
		durable core.SessionState
		owns    bool
	}{
		{core.SessionStateRunning, false},
		{core.SessionStateCheckpointing, false},
		{core.SessionStateClosing, false},
		{core.SessionStateError, true},
	} {
		if got := lifecycleOwnsWorkerTarget(lifecycleKindRestart, state(tc.durable)); got != tc.owns {
			t.Errorf("lifecycleOwnsWorkerTarget(Restart, %s) = %v, want %v", tc.durable, got, tc.owns)
		}
	}
	if got := fromRuntimeLifecycleKindFrom(lifecycleKindRestart); got != wiretypes.RuntimeLifecycleKindResume {
		t.Fatalf("surfaces continue to present Restart as a resume-style operation: got %v", got)
	}
}

// testRuntimeStateWithStoppedManager is `test_runtime_state()` as Rust leaves
// it: the helper drops every handle of the remote session manager but
// `control`, which ends the manager's task, so a call to it fails at once with
// "session manager stopped". Go has no drop, so the manager is shut down and
// awaited here. (`testRuntimeState` keeps its manager running until the test
// ends, which a call that waits for a session would never leave.)
func testRuntimeStateWithStoppedManager(t *testing.T) *RuntimeState {
	t.Helper()
	var state *RuntimeState
	skipWhenUnported(t, func() {
		remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
		if err != nil {
			t.Fatalf("remote manager: %v", err)
		}
		recovery := remote.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
		state = runtimeStateNewWithControllerLoader(
			remote.Control, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
			recovery, upgrades.Observer(), testControllerLoader,
		)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := remote.Shutdown.Shutdown(ctx); err != nil {
			t.Fatalf("stop the remote manager: %v", err)
		}
	})
	return state
}

// Hard-won: 7b694803: Alt-X cancelled target teardown after its verified-checkpoint gate.
// A failed lifecycle commits its conversation notice before the result is
// visible, so a following operation can replace the worker without losing it.
func TestAFailedLifecyclePersistsItsConversationNotice(t *testing.T) {
	const child = "MJ_NOTICE_PERSISTENCE_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "notice-persistence").
			IsolatedStore(t.TempDir()))
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	state := testRuntimeStateWithStoppedManager(t)
	session := runtimeTestSession("notice-session", "default", core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	insertTestSession(state, session)
	refused, err := state.startRestartSession(ctx, "notice-session", false, nil)
	if err != nil {
		t.Fatalf("start the restart: %v", err)
	}
	if _, err := refused.confirmAcceptance(ctx); err == nil {
		t.Fatal("the restart of a session without a target was accepted")
	}
	notices, err := store.LoadSessionNotices("notice-session")
	if err != nil {
		t.Fatal(err)
	}
	if len(notices) != 0 {
		t.Fatalf("a failed preflight left notices: %+v", notices)
	}
	// A failed preflight is returned to the caller before acceptance. Exercise
	// notice persistence after acceptance, when the caller may have detached.
	started, err := state.admitPreparedLifecycle(ctx, "notice-session", lifecycleKindRestart,
		lifecycleStartRequest("notice", nil, nil), nil,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return nil, fmt.Errorf("restart failed after acceptance")
		})
	if err != nil {
		t.Fatalf("restart admitted: %v", err)
	}
	if result, err := started.wait(ctx); err == nil {
		t.Fatalf("the accepted restart failed: %#v", result)
	}
	notices, err = store.LoadSessionNotices("notice-session")
	if err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 {
		t.Fatalf("the failed restart left %d notices, want one: %+v", len(notices), notices)
	}
	if !strings.HasPrefix(notices[0].Text, "Restart failed:") {
		t.Fatalf("notice text = %q", notices[0].Text)
	}
	if !strings.HasPrefix(notices[0].CommandID, "action-notice-") {
		t.Fatalf("notice command id = %q", notices[0].CommandID)
	}
	if notices[0].SessionID != "notice-session" {
		t.Fatalf("notice session = %q", notices[0].SessionID)
	}
	// No worker is attached, so a delivery round must keep the row.
	deliverPendingNoticesWith(ctx, state, "notice-session", 1, nil)
	notices, err = store.LoadSessionNotices("notice-session")
	if err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 {
		t.Fatalf("a delivery round without a worker dropped the notice: %+v", notices)
	}
}

func TestAClosePastItsVerifiedCheckpointCannotBeCancelled(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	// Whether a person may cancel an operation admitted on a record in this
	// state, before the operation itself commits.
	cancellableOn := func(kind lifecycleKind, durable *core.SessionState) bool {
		t.Helper()
		state := testRuntimeState(t)
		if durable != nil {
			session := runtimeTestSession("session-1", "default", *durable)
			if session.State == core.SessionStateClosing {
				// Suspend persists cancellation even when closing_consent starts NULL.
				if err := store.SaveSession(&session); err != nil {
					t.Fatal(err)
				}
			}
			insertTestSession(state, session)
		}
		if kind == lifecycleKindPark || kind == lifecycleKindUnpark {
			// Only a sub-agent's park and unpark are published as operations.
			withOwner(state, func(owner *runtimeStateOwner) struct{} {
				before := owner.controllerField.State
				owner.controllerField.State.Subagents.Insert("session-1", attnSubagent("session-1", "parent"))
				owner.recordsChanged(&before)
				return struct{}{}
			})
		}
		release := make(chan struct{})
		result, err := state.startOrJoinLifecycle(ctx, "session-1", kind, closeTestWaiter(release))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			close(release)
			_, _ = runtimeStateWaitLifecycleResult(ctx, result)
		}()
		active := state.ActiveLifecycles()
		if len(active) == 0 {
			t.Fatalf("%v on %v: no active lifecycle", kind, durable)
		}
		cancellable := active[0].Cancellable
		_, cancelErr := state.CancelLifecycleIfActive(ctx, "session-1")
		if (cancelErr == nil) != cancellable {
			t.Fatalf("%v on %v: cancel error = %v, cancellable = %v", kind, durable, cancelErr, cancellable)
		}
		return cancellable
	}
	some := func(s core.SessionState) *core.SessionState { return &s }

	for _, durable := range []*core.SessionState{
		nil,
		some(core.SessionStateRunning),
		some(core.SessionStateCheckpointing),
		some(core.SessionStateClosing),
	} {
		if !cancellableOn(lifecycleKindSuspend, durable) {
			t.Errorf("a Suspend on %v is not cancellable", durable)
		}
	}
	// A close or Restart admitted on a record already removing its target
	// (a recovery after a daemon restart) starts committed.
	for _, kind := range []lifecycleKind{lifecycleKindSuspend, lifecycleKindRestart} {
		if cancellableOn(kind, some(core.SessionStateDestroying)) {
			t.Errorf("a %v on a Destroying record is cancellable", kind)
		}
	}
	// Only a graceful close has this gate; a forced teardown keeps none.
	for _, kind := range []lifecycleKind{lifecycleKindCreate} {
		if !cancellableOn(kind, some(core.SessionStateDestroying)) {
			t.Errorf("a %v on a Destroying record is not cancellable", kind)
		}
	}
	// A failed startup's cleanup finishes whichever operation runs it.
	for _, kind := range []lifecycleKind{lifecycleKindCreate, lifecycleKindStartupCleanup} {
		if cancellableOn(kind, some(core.SessionStateStartupCleanup)) {
			t.Errorf("a %v on a StartupCleanup record is cancellable", kind)
		}
	}
	// A sub-agent's stop, park and unpark belong to another operation.
	for _, kind := range []lifecycleKind{lifecycleKindStopSubagent, lifecycleKindPark, lifecycleKindUnpark} {
		if cancellableOn(kind, some(core.SessionStateRunning)) {
			t.Errorf("a %v on a Running record is cancellable", kind)
		}
	}
}

// After a restart, every in-flight lifecycle state is either owned by
// something that resumes it or reported to the user. Nothing stays in flight
// with nobody behind it (#1070).
//
// Hard-won: 7aea6c5c: an interrupted provision remained stuck and invisible to recovery.
func TestStartupReportsEveryInFlightStateThatNoOperationOwns(t *testing.T) {
	target := func() core.TargetLocator {
		return core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64)}
	}
	state := core.NewStateState()
	for _, entry := range []struct {
		id           string
		sessionState core.SessionState
		target       core.TargetLocator
	}{
		{"provisioning", core.SessionStateProvisioning, nil},
		{"closing-orphan", core.SessionStateClosing, nil},
		{"destroying-orphan", core.SessionStateDestroying, nil},
		{"closing-owned", core.SessionStateClosing, target()},
		{"destroying-owned", core.SessionStateDestroying, target()},
		{"running", core.SessionStateRunning, target()},
		{"stopped", core.SessionStateStopped, nil},
		{"moving", core.SessionStateProvisioning, nil},
	} {
		session := runtimeTestSession(entry.id, "workspace", entry.sessionState)
		session.Target = entry.target
		state.Sessions.Insert(entry.id, session)
	}
	controllerValue := controller.Controller{Config: core.DefaultConfig(), State: state}

	// A durable move intent owns its session, so reconciliation leaves it be.
	owned := map[string]struct{}{"moving": {}}
	reconciled := UnownedInterruptedLifecycles(&controllerValue, owned)
	ids := make([]string, 0, len(reconciled))
	for _, entry := range reconciled {
		ids = append(ids, entry.V0)
	}
	if want := []string{"closing-orphan", "destroying-orphan", "provisioning"}; !slices.Equal(ids, want) {
		t.Fatalf("unowned interrupted lifecycles = %v, want %v", ids, want)
	}
	index := slices.IndexFunc(reconciled, func(entry struct{ V0, V1 string }) bool { return entry.V0 == "provisioning" })
	if index < 0 {
		t.Fatal("the interrupted provision is reported")
	}
	provisioningCause := reconciled[index].V1
	if !strings.Contains(provisioningCause, "provisioning") || !strings.Contains(provisioningCause, "recover scan") {
		t.Fatalf("the cause tells the user what happened and where the container went: %s", provisioningCause)
	}
}

// Hard-won: 7b694803: a cancelled close stranded a Destroying session without a retry path.
func TestAStopOnARecordLeftMidCloseRoutesToRecovery(t *testing.T) {
	target := func() core.TargetLocator {
		return core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64)}
	}
	for _, mid := range []core.SessionState{core.SessionStateClosing, core.SessionStateDestroying} {
		session := runtimeTestSession("session", "workspace", mid)
		session.Target = target()
		if got := controller.CloseRouteFor(&session, true); got != controller.CloseRouteRecoverInterrupted {
			t.Errorf("%s with a target: route = %v, want RecoverInterrupted", mid, got)
		}
		// Without a target there is nothing left for recovery to finish, and
		// nothing to checkpoint either: the close settles instead of waiting
		// on a relay that does not exist.
		session.Target = nil
		if got := controller.CloseRouteFor(&session, true); got != controller.CloseRouteSettleWithoutCheckpoint {
			t.Errorf("%s without a target: route = %v, want SettleWithoutCheckpoint", mid, got)
		}
	}

	running := runtimeTestSession("session", "workspace", core.SessionStateRunning)
	running.Target = target()
	if got := controller.CloseRouteFor(&running, true); got != controller.CloseRouteGraceful {
		t.Errorf("running: route = %v, want Graceful", got)
	}

	// A session wedged in provisioning has no harness state and no relay, with
	// or without the container it managed to create (#1059).
	provisioning := runtimeTestSession("session", "workspace", core.SessionStateProvisioning)
	if got := controller.CloseRouteFor(&provisioning, true); got != controller.CloseRouteSettleWithoutCheckpoint {
		t.Errorf("provisioning: route = %v, want SettleWithoutCheckpoint", got)
	}
	provisioning.Target = target()
	if got := controller.CloseRouteFor(&provisioning, true); got != controller.CloseRouteSettleWithoutCheckpoint {
		t.Errorf("provisioning with a target: route = %v, want SettleWithoutCheckpoint", got)
	}

	// The same session once startup reconciliation has failed it (#1070).
	failed := runtimeTestSession("session", "workspace", core.SessionStateError)
	if got := controller.CloseRouteFor(&failed, true); got != controller.CloseRouteSettleWithoutCheckpoint {
		t.Errorf("failed: route = %v, want SettleWithoutCheckpoint", got)
	}
	// A failed session that still names its target keeps a workspace worth
	// checkpointing, so it takes the graceful close.
	failedWithTarget := failed
	failedWithTarget.Target = target()
	if got := controller.CloseRouteFor(&failedWithTarget, true); got != controller.CloseRouteGraceful {
		t.Errorf("failed with a target: route = %v, want Graceful", got)
	}
	// Every child takes the ownership-aware close, including recovery of an
	// interrupted teardown; none needs its parent's workspace checkpoint.
	if got := controller.CloseRouteFor(&failedWithTarget, false); got != controller.CloseRouteBorrower {
		t.Errorf("failed child with a target: route = %v, want Borrower", got)
	}
	for _, childState := range []core.SessionState{
		core.SessionStateRunning,
		core.SessionStateDisconnected,
		core.SessionStateCheckpointing,
		core.SessionStateClosing,
		core.SessionStateDestroying,
		core.SessionStateParked,
		core.SessionStateStopped,
	} {
		child := running
		child.State = childState
		if got := controller.CloseRouteFor(&child, false); got != controller.CloseRouteBorrower {
			t.Errorf("%s child: route = %v, want Borrower", childState, got)
		}
	}

	stopped := runtimeTestSession("session", "workspace", core.SessionStateStopped)
	if got := controller.CloseRouteFor(&stopped, true); got != controller.CloseRouteDone {
		t.Errorf("stopped: route = %v, want Done", got)
	}
	stopped.Target = target()
	if got := controller.CloseRouteFor(&stopped, true); got != controller.CloseRouteDeferredCleanup {
		t.Errorf("stopped with a target: route = %v, want DeferredCleanup", got)
	}
}
