// Port of mj-daemon/src/daemon/tests.rs, lines 18706 to 18911 (dmn-t): the
// FIFO turnover of identical lifecycle requests, and the queued lifecycle
// requests that release client admission for a handoff or a stop.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: 8481d8a51: an identical join could lose the owner lock to a queued differing request.
func TestIdenticalLifecycleRequestsDoNotConflictDuringFifoTurnover(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	type admitted struct {
		watch lifecycleWatch
		err   error
	}
	// start is a spawned `start_or_join_lifecycle` that finishes at once.
	start := func(session string, kind lifecycleKind) <-chan admitted {
		result := make(chan admitted, 1)
		go func() {
			watch, err := state.startOrJoinLifecycle(ctx, session, kind,
				func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
					return daemonLifecycleResultDone{}, nil
				})
			result <- admitted{watch, err}
		}()
		return result
	}
	finished := func(what string, pending <-chan admitted) {
		t.Helper()
		var result admitted
		select {
		case result = <-pending:
		case <-time.After(60 * time.Second):
			t.Fatalf("the %s request was never admitted", what)
		}
		if result.err != nil {
			t.Fatalf("the %s request was refused: %v", what, result.err)
		}
		if _, err := runtimeStateWaitLifecycleResult(ctx, result.watch); err != nil {
			t.Fatalf("the %s lifecycle failed: %v", what, err)
		}
	}
	for ordinal := range 32 {
		session := fmt.Sprintf("fifo-turnover-%d", ordinal)
		release := make(chan struct{})
		first, err := state.startOrJoinLifecycle(ctx, session, lifecycleKindSuspend,
			func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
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
		queued := start(session, lifecycleKindResume)
		awaitCondition(t, "the differing request to queue behind the first operation", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				_, waiting := owner.lifecycleIntents[session]
				return waiting
			})
		})
		identical := start(session, lifecycleKindSuspend)
		close(release)
		if _, err := runtimeStateWaitLifecycleResult(ctx, first); err != nil {
			t.Fatalf("the first lifecycle failed: %v", err)
		}
		finished("queued", queued)
		finished("identical", identical)
	}
}

// Hard-won: 5b46f3845: queued client work held daemon handoff through a resumable image pull.
// Hard-won: 0e8fdc505: bounded destroy preemption bypassed daemon draining.
func TestQueuedLifecycleRequestsReleaseClientAdmissionForHandoffAndStop(t *testing.T) {
	const phaseVariable = "MJ_TEST_QUEUED_LIFECYCLE_HANDOFF_PHASE"
	phase, isChild := os.LookupEnv(phaseVariable)
	if !isChild {
		for _, phase := range []string{"handoff", "stop", "destroy-handoff", "destroy-stop"} {
			directory := t.TempDir()
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
				Env(phaseVariable, phase).
				Env("MJ_INSTANCE", "queued-lifecycle-handoff").
				IsolatedStore(directory))
		}
		return
	}
	destroy := strings.HasPrefix(phase, "destroy-")
	handoff := strings.HasSuffix(phase, "handoff")
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	control := NewLifecycleControl()
	// release is tokio's `Notify`: a notification with no waiter is kept for
	// the next one, and a second one before then is the same permit.
	release := make(chan struct{}, 1)
	notify := func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}
	started := make(chan struct{})
	upgrade, err := state.startOrJoinLifecycleControlled(ctx, "queued-upgrade", lifecycleKindUpgradeContainer, nil, nil, &control,
		func(_ context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			executor := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, id)
			if err := executor.BeginResumableWork(); err != nil {
				return nil, err
			}
			stage := core.ProvisionStage{Kind: core.ProvisionStageCloning}
			executor.StageStarted(stage)
			close(started)
			// Rust's select waits for the release, and also for the
			// cancellation unless this is a destroy.
			cancelled := make(chan struct{})
			stopWatching, watcherEnded := context.WithCancel(context.Background())
			var watcher sync.WaitGroup
			if !destroy {
				watcher.Add(1)
				go func() {
					defer watcher.Done()
					if core.WaitUntilCancelled(stopWatching, control.Cancelled) == nil {
						close(cancelled)
					}
				}()
			}
			select {
			case <-release:
			case <-cancelled:
			}
			watcherEnded()
			watcher.Wait()
			executor.StageFinished(stage)
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(60 * time.Second):
		t.Fatal("the resumable preparation never started")
	}
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("resumable preparation holds no daemon admission, but holds %v", labels)
	}
	metadata := testMetadata(netip.MustParseAddrPort("127.0.0.1:0"))
	api := startTestDashboardHTTPAPI(t, state)
	var request client.SessionLifecycleRequest
	if destroy {
		request = client.SessionLifecycleRequestForceDestroy{SessionID: "queued-upgrade"}
	} else {
		request = client.SessionLifecycleRequestResume{Request: client.ResumeSessionRequest{
			SessionID:           "queued-upgrade",
			WorkspaceID:         "workspace",
			ProfileID:           "unconfigured",
			TargetTemplateID:    "unconfigured",
			AdditionalMounts:    nil,
			DiscardQueue:        false,
			RepositoryPreflight: nil,
		}}
	}
	response := make(chan error, 1)
	go func() {
		_, err := api.HTTP.StartSessionLifecycle(ctx, request)
		response <- err
	}()
	awaitCondition(t, "the authenticated request to queue behind resumable preparation", func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool {
			_, waiting := owner.lifecycleIntents["queued-upgrade"]
			return waiting
		})
	})
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("a queued request holds daemon admission: %v", labels)
	}
	shutdown := newCancellationToken(context.Background())
	var action client.DaemonAction = client.DaemonActionStop{}
	if handoff {
		action = client.DaemonActionPrepareUpgrade{}
	}
	if _, err := handleAction(ctx, action, &metadata, state, shutdown); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-response:
		var refusal *client.HttpApiError
		if !errors.As(err, &refusal) || !refusal.IsHandoff() {
			t.Fatalf("the queued request ended with %v, want a handoff refusal", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the queued request was not refused")
	}
	if pending := withOwner(state, func(owner *runtimeStateOwner) int { return len(owner.lifecycleIntents) }); pending != 0 {
		t.Fatalf("%d lifecycle intents remain queued", pending)
	}
	if got := control.Cancelled.Load(); got != destroy {
		t.Fatalf("cancelled = %v, want %v: only destroy requests cancellation before waiting; draining does not cancel the upgrade", got, destroy)
	}
	api.Stop(t)
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("client request admission is not released after the refusal acknowledgement: %v", labels)
	}
	if handoff {
		reply, err := handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
		if err != nil {
			t.Fatal(err)
		}
		if _, done := reply.(client.DaemonReplyDone); !done {
			t.Fatalf("the second handoff replied %#v, want done", reply)
		}
	}
	if shutdown.Err() == nil {
		t.Fatal("the daemon was not asked to shut down")
	}
	found, running := withOwner2(state, func(owner *runtimeStateOwner) (bool, bool) {
		active, found := owner.lifecycle["queued-upgrade"]
		return found, found && active.isRunning()
	})
	if !found {
		t.Fatal("the resumable preparation is no longer tracked")
	}
	if !running {
		t.Fatal("handoff never waited for the resumable preparation")
	}
	if destroy {
		notify()
	}
	if err := state.cancelAndWaitLifecycles(ctx); err != nil {
		t.Fatal(err)
	}
	notify()
	if _, err := runtimeStateWaitLifecycleResult(ctx, upgrade); err != nil && !control.StoppedForShutdown() {
		t.Fatalf("unexpected lifecycle failure: %v", err)
	}
}
