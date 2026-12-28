// Port of mj-daemon/src/daemon/tests.rs, lines 15458-15700 (dmn-t): the
// admission resumable lifecycles yield, the published projection after a
// session changes workspace or mutes notifications, and the shutdown join of
// a startup teardown.

package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: 352a87453: a review hold blocked foreground work and daemon handoff.
func TestResumableLifecyclesReleaseAdmissionAndReacquireNamedControl(t *testing.T) {
	const child = "MJ_TEST_RESUMABLE_ADMISSION_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	for _, scenario := range []struct {
		id    string
		kind  lifecycleKind
		label string
	}{
		{"container-upgrade-admission", lifecycleKindUpgradeContainer, "container worker swap"},
		{"move-copy-admission", lifecycleKindMove, "Move control transition"},
		{"unpark-admission", lifecycleKindUnpark, "subagent unpark launch"},
	} {
		id, kind, label := scenario.id, scenario.kind, scenario.label
		state := testRuntimeState(t)
		review, err := state.sessionGate().ReserveWhenIdle(ctx, id, nil)
		if err != nil {
			t.Fatal(err)
		}
		release := async.NewNotify()
		started := async.NewNotify()
		holdsAdmission := func(state *RuntimeState) bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				active, ok := owner.lifecycle[id]
				if !ok {
					t.Errorf("%s: the lifecycle has no entry", id)
					return false
				}
				held := active.upgradeWork.Lock()
				defer active.upgradeWork.Unlock()
				return *held != nil
			})
		}
		result, err := state.startOrJoinLifecycle(ctx, id, kind,
			func(ctx context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				executor := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, sessionID)
				if got, want := holdsAdmission(state), kind != lifecycleKindUnpark; got != want {
					return nil, errors.New("Unpark releases handoff admission before waiting for foreground ownership")
				}
				if err := executor.BeginResumableWork(); err != nil {
					return nil, err
				}
				if holdsAdmission(state) {
					return nil, errors.New("resumable work must release handoff admission")
				}
				started.NotifyOne()
				if err := release.Notified(ctx); err != nil {
					return nil, err
				}
				if err := executor.EndResumableWork(label); err != nil {
					return nil, err
				}
				if !holdsAdmission(state) {
					return nil, errors.New("ending resumable work must reacquire handoff admission")
				}
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		// The first admission can migrate the store. Keep the review held
		// until work starts, using the same watchdog as the rest of the test.
		if err := started.Notified(ctx); err != nil {
			t.Fatalf("a worker-owned review must not hold up foreground lifecycle admission: %v", err)
		}
		if !withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[id].isRunning() }) {
			t.Fatal("resumable work must keep lifecycle ownership while yielding upgrade admission")
		}
		release.NotifyOne()
		if _, err := runtimeStateWaitLifecycleResult(ctx, result); err != nil {
			t.Fatal(err)
		}
		attempt, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkWorkerReplacement)
		if refusal == nil {
			attempt.Release()
			t.Fatal("the review continues across foreground work")
		}
		review.Release()
	}
}

// Changing a live session's workspace is published to every dashboard: the
// runtime row carries the new workspace id, and a dashboard that attaches
// afterwards is given the session under the new workspace only.
func TestChangingASessionsWorkspaceReachesThePublishedProjection(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	destination, err := store.CreateWorkspace("destination")
	if err != nil {
		t.Fatal(err)
	}
	live := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	live.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/session-1")}
	if err := store.SaveSession(&live); err != nil {
		t.Fatal(err)
	}
	if _, found := state.SessionRecord("session-1"); !found {
		t.Fatal("the daemon does not know the saved session")
	}
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	workspaceOf := func() string {
		t.Helper()
		record := replica.Projection.Records.GetShared("session-1")
		if record == nil {
			t.Fatal("the attached dashboard lacks the session")
		}
		return record.WorkspaceID
	}
	if got := workspaceOf(); got != core.DefaultWorkspaceID {
		t.Fatalf("workspace = %q, want the default workspace", got)
	}

	api := startTestDashboardHTTPAPI(t, state)
	moveOwner, err := sessionruntime.ReserveMoveMutation("session-1")
	if err != nil {
		t.Fatal(err)
	}
	refusedErr := api.HTTP.SetSessionWorkspace(ctx, "session-1", destination.ID)
	var refused *client.HttpApiError
	if !errors.As(refusedErr, &refused) {
		t.Fatalf("moving a session during a Move answers %v, want an HTTP API error", refusedErr)
	}
	if refused.Status != http.StatusConflict {
		t.Fatalf("status = %d, want %d", refused.Status, http.StatusConflict)
	}
	if !strings.Contains(refused.Message, "after Move finishes") {
		t.Fatalf("message = %q", refused.Message)
	}
	moveOwner.Close()
	if err := api.HTTP.SetSessionWorkspace(ctx, "session-1", destination.ID); err != nil {
		t.Fatalf("change the workspace: %v", err)
	}

	cursor := feedCursor(&replica)
	feedApply(t, &replica, feedMustChanges(t, state, cursor, false))
	if got := workspaceOf(); got != destination.ID {
		t.Fatalf("the attached dashboard kept the old workspace: %q, want %q", got, destination.ID)
	}
	fresh := feedMustChanges(t, state, nil, false)
	if fresh.Kind != wiretypes.RuntimeFrameSnapshot || fresh.Projection == nil {
		t.Fatalf("a new dashboard is given a snapshot, got %+v", fresh)
	}
	members := func(workspace string) []string {
		var ids []string
		for id, record := range fresh.Projection.Records.All() {
			if record.WorkspaceID == workspace {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	}
	if got := members(destination.ID); !slices.Equal(got, []string{"session-1"}) {
		t.Fatalf("members of the destination = %q", got)
	}
	if got := members(core.DefaultWorkspaceID); len(got) != 0 {
		t.Fatalf("members of the default workspace = %q, want none", got)
	}
	api.Stop(t)
}

// Toggling a session's notification mute persists it and reaches the
// published projection an attached dashboard reads.
func TestIgnoringNotificationsPersistsAndReachesThePublishedProjection(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPI(t, state)
	if err := api.HTTP.SetSessionNotificationsIgnored(ctx, "session-1", core.NotificationIgnoreChange{Ignored: true, WorkCompleteOnly: true}); err != nil {
		t.Fatal(err)
	}
	row := feedMustChanges(t, state, nil, false).Projection.Records.GetShared("session-1")
	if row == nil || row.NotificationsIgnored || !row.WorkCompleteIgnored {
		t.Fatalf("work-only ignore changed the wrong preference: %+v", row)
	}
	if err := api.HTTP.SetSessionNotificationsIgnored(ctx, "session-1", core.NotificationIgnoreChange{Ignored: true}); err != nil {
		t.Fatalf("ignore notifications: %v", err)
	}
	fresh := feedMustChanges(t, state, nil, false)
	if fresh.Kind != wiretypes.RuntimeFrameSnapshot || fresh.Projection == nil {
		t.Fatalf("a new dashboard is given a snapshot, got %+v", fresh)
	}
	published := fresh.Projection.Records.GetShared("session-1")
	if published == nil || !published.NotificationsIgnored {
		t.Fatalf("the published record = %+v, want notifications ignored", published)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if durable := stored.Sessions.GetShared("session-1"); durable == nil || !durable.NotificationsIgnored || !durable.WorkCompleteIgnored {
		t.Fatal("the flag is durable")
	}
	if err := api.HTTP.SetSessionNotificationsIgnored(ctx, "session-1", core.NotificationIgnoreChange{WorkCompleteOnly: true}); err != nil {
		t.Fatal(err)
	}
	row = feedMustChanges(t, state, nil, false).Projection.Records.GetShared("session-1")
	if row == nil || !row.NotificationsIgnored || row.WorkCompleteIgnored {
		t.Fatalf("restoring work completions changed the wrong preference: %+v", row)
	}
	if err := api.HTTP.SetSessionNotificationsIgnored(ctx, "missing", core.NotificationIgnoreChange{Ignored: true}); err == nil {
		t.Fatal("muting a session that does not exist must fail")
	}
	api.Stop(t)
}

func TestShutdownJoinsIndependentStartupTeardownBeforeClosingTheStore(t *testing.T) {
	const child = "MJ_TEST_SHUTDOWN_JOINS_STARTUP_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeState(t)
	started := make(chan struct{})
	result, err := state.startOrJoinLifecycle(ctx, "failed-startup", lifecycleKindStartupCleanup,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			// A process-tree stop exceeds the former one-second join window.
			time.Sleep(1100 * time.Millisecond)
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	// Shutdown interrupts a teardown that still waits for its session, and
	// the next daemon runs it. This one is already stopping the process tree.
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the teardown never started")
	}
	if err := state.cancelAndWaitLifecycles(ctx); err != nil {
		t.Fatal(err)
	}
	outcome, err := runtimeStateWaitLifecycleResult(ctx, result)
	if err != nil {
		t.Fatal(err)
	}
	if _, done := outcome.(daemonLifecycleResultDone); !done {
		t.Fatalf("the teardown ended with %#v, want Done", outcome)
	}
}

func TestSessionAdmissionWaitPublishesPublicBlocker(t *testing.T) {
	const id = "waiting-session"
	for _, tc := range []struct {
		name string
		wait func(context.Context, *RuntimeState) error
	}{
		{"workspace upload", func(ctx context.Context, state *RuntimeState) error {
			admission, err := state.WorkspaceAdmission(ctx, id, new(atomic.Bool))
			if err == nil {
				admission.Release()
			}
			return err
		}},
		{"retained source cleanup", func(ctx context.Context, state *RuntimeState) error {
			op := "cleanup"
			_, err := state.TerminalMoveSources(ctx, id, client.MoveSourcesRequest{CleanupOperationID: &op})
			return err
		}},
		{"recovery destroy", func(ctx context.Context, state *RuntimeState) error {
			_, err := state.destroyAdmittedRecovery(ctx, client.DestroyRecoveryRequest{SessionID: id, Confirmation: id})
			return err
		}},
		{"review", func(ctx context.Context, state *RuntimeState) error {
			env := &ControllerEnvironment{Background: state.sessionGate(), runtimeField: new(async.OnceLock[*RuntimeState])}
			env.runtimeField.Set(state)
			if hold := env.HoldBackgroundWork(ctx, id, time.Time{}); hold != nil {
				hold.Release()
				return errors.New("review acquired a busy session")
			}
			return ctx.Err()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := &RuntimeState{
					sessionGateField: core.NewRecoveryGate(),
					ownerField:       new(async.Mutex[runtimeStateOwner]),
					revisions:        newRuntimeRevisions(0),
				}
				holder, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkDelegationDelivery)
				if refusal != nil {
					t.Fatal(refusal)
				}
				defer holder.Release()
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- tc.wait(ctx, state) }()
				synctest.Wait()
				notices := resumePublicNotices(state)
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel wait: %v", err)
				}
				if len(notices) != 1 || notices[0].SessionID != id || !strings.Contains(notices[0].Text, "delegation delivery") {
					t.Fatalf("want public notice naming delegation delivery for %s, got %+v", id, notices)
				}
			})
		})
	}
}
