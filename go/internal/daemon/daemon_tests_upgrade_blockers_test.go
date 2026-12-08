// Port of mj-daemon/src/daemon/tests.rs, lines 1202 to 1440 (dmn-t2): the
// upgrade blocker notice names the daemon-owned work and releases it, and an
// automatic upgrade drains a lifecycle without cancelling it.

package daemon

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// upgradeTestBlockers is the test's `blockers` closure: the labels the
// daemon reports as blocking the handoff.
func upgradeTestBlockers(ctx context.Context, t *testing.T, metadata *client.DaemonMetadata, state *RuntimeState, shutdown context.Context) []string {
	t.Helper()
	reply, err := handleAction(ctx, client.DaemonActionUpgradeBlockers{}, metadata, state, shutdown)
	if err != nil {
		t.Fatalf("upgrade blockers: %v", err)
	}
	named, ok := reply.(client.DaemonReplyUpgradeBlockers)
	if !ok {
		t.Fatalf("expected named blockers, got %#v", reply)
	}
	return named.Blockers
}

// notifyPermit is tokio's `Notify::notify_one`: a notification with no waiter
// is kept for the next waiter, and a second one before then is the same permit.
func notifyPermit(permit chan struct{}) {
	select {
	case permit <- struct{}{}:
	default:
	}
}

// The wait notice names what the daemon is waiting for, so `UpgradeBlockers`
// must report a live gate label and stop reporting it once released. A
// lifecycle hold also names its session, kind and current stage, read from the
// lifecycle registry when the notice renders. The gate is process-wide, so
// the test runs in a child process where no other test holds a label.
func TestUpgradeBlockersNamesTheDaemonOwnedWorkThenReleasesIt(t *testing.T) {
	const child = "MJ_UPGRADE_BLOCKERS_TEST_CHILD"
	const label = "test-only upgrade blocker"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "upgrade-blockers-test").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	metadata := testMetadata(netip.MustParseAddrPort("127.0.0.1:1"))
	shutdown := newCancellationToken(context.Background())
	blockers := func() []string { return upgradeTestBlockers(ctx, t, &metadata, state, shutdown) }
	held, err := core.UpgradeActivity(label)
	if err != nil {
		t.Fatalf("enter the upgrade gate: %v", err)
	}
	named := blockers()
	nameCarriesAge := false
	for _, blocker := range named {
		if age, found := strings.CutPrefix(blocker, label+" ("); found && strings.HasSuffix(age, "s)") {
			nameCarriesAge = true
		}
	}
	if !nameCarriesAge {
		t.Fatalf("the blocker is named with its age: %v", named)
	}
	held.Release()
	released := blockers()
	for _, blocker := range released {
		if strings.HasPrefix(blocker, label) {
			t.Fatalf("released work is still named: %v", released)
		}
	}

	// Four lifecycles hold the handoff; the notice names the oldest three. A
	// running Create holds nothing: the handoff stops it and the next daemon
	// finishes it from its create intent.
	createRelease := make(chan struct{}, 1)
	create, err := state.startOrJoinLifecycle(ctx, "e5dfbd99-create", lifecycleKindCreate,
		func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			<-createRelease
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatalf("start the create: %v", err)
	}
	sessions := []string{"e5dfbd99-a", "e5dfbd99-b", "e5dfbd99-c", "e5dfbd99-d"}
	release := make(chan struct{})
	var operations []lifecycleWatch
	for _, session := range sessions {
		operation, err := state.startOrJoinLifecycle(ctx, session, lifecycleKindResume,
			func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				<-release
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatalf("start the resume of %s: %v", session, err)
		}
		operations = append(operations, operation)
	}
	lifecycleBlocker := func() string {
		t.Helper()
		named := blockers()
		if len(named) != 1 {
			t.Fatalf("only the lifecycles block: %v", named)
		}
		return named[0]
	}
	blocker := lifecycleBlocker()
	if !strings.HasPrefix(blocker, "session lifecycle x4: resume e5dfbd99 (") ||
		strings.Count(blocker, "resume e5dfbd99 (") != 3 ||
		!strings.HasSuffix(blocker, "; and 1 more") {
		t.Fatalf("%s", blocker)
	}
	if strings.Contains(blocker, ",") {
		t.Fatalf("no stage has been reported: %s", blocker)
	}
	// A stage the lifecycle registry records appears in the next notice.
	executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, sessions[0])
	executor.StageStarted(core.ProvisionStage{Kind: core.ProvisionStageCloning})
	executor.StageStarted(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	blocker = lifecycleBlocker()
	if !strings.HasPrefix(blocker, "session lifecycle x4: resume e5dfbd99 (Clone + Sync, ") {
		t.Fatalf("%s", blocker)
	}
	executor.StageFinished(core.ProvisionStage{Kind: core.ProvisionStageCloning})
	executor.StageFinished(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	close(release)
	notifyPermit(createRelease)
	if _, err := runtimeStateWaitLifecycleResult(ctx, create); err != nil {
		t.Fatalf("the create failed: %v", err)
	}
	for _, operation := range operations {
		if _, err := runtimeStateWaitLifecycleResult(ctx, operation); err != nil {
			t.Fatalf("a resume failed: %v", err)
		}
	}
	// Each finished lifecycle starts a pending-notice delivery that holds a
	// "database operation" admission while it reads the store. Rust's
	// current-thread runtime has finished those reads by now; here they end on
	// their own goroutines, so wait for them before asserting that nothing is
	// named any more.
	finished := blockers()
	for deadline := time.Now().Add(30 * time.Second); len(finished) != 0 && time.Now().Before(deadline); finished = blockers() {
		time.Sleep(5 * time.Millisecond)
	}
	if len(finished) != 0 {
		t.Fatalf("finished lifecycles are no longer named: %v", finished)
	}
}

// The handoff waits for a lifecycle across days without cancelling it, keeps
// the daemon's controls available meanwhile, and finishes only once the queued
// session update has been consumed. The paused clock of Rust is a
// `testing/synctest` bubble here.
func TestAutomaticUpgradeDrainsALifecycleWithoutCancellingIt(t *testing.T) {
	const child = "MJ_UPGRADE_DRAIN_TEST_CHILD"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "upgrade-in-flight-test").
			IsolatedStore(t.TempDir()))
		return
	}
	synctest.Test(t, func(t *testing.T) {
		// The writer's replies travel on channels of the bubble, so it is
		// installed in it.
		installIsolatedWriter(t)
		state := bubbleRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
		ctx := t.Context()
		metadata := testMetadata(netip.MustParseAddrPort("127.0.0.1:1"))
		shutdown := newCancellationToken(context.Background())
		release := make(chan struct{}, 1)
		operation, err := state.startOrJoinLifecycle(ctx, "upgrade-provisioning", lifecycleKindResume,
			func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				<-release
				if control.Cancelled.Load() {
					return nil, errors.New("upgrade cancelled provisioning")
				}
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatalf("start the lifecycle: %v", err)
		}
		for range 4 {
			time.Sleep(24 * time.Hour)
			reply, err := handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
			if err != nil {
				t.Fatalf("prepare upgrade: %v", err)
			}
			if _, pending := reply.(client.DaemonReplyUpgradePending); !pending {
				t.Fatalf("prepare upgrade replied %#v, want pending", reply)
			}
			if shutdown.Err() != nil {
				t.Fatal("the daemon stopped under an unfinished lifecycle")
			}
			reply, err = handleAction(ctx, client.DaemonActionPing{}, &metadata, state, shutdown)
			if err != nil {
				t.Fatalf("ping: %v", err)
			}
			if _, pong := reply.(client.DaemonReplyPong); !pong {
				t.Fatalf("ping replied %#v, want pong", reply)
			}
			work, err := core.UpgradeActivity("another control request")
			if err != nil {
				t.Fatalf("waiting must leave controls available: %v", err)
			}
			work.Release()
		}
		notifyPermit(release)
		if _, err := runtimeStateWaitLifecycleResult(ctx, operation); err != nil {
			t.Fatalf("the lifecycle failed: %v", err)
		}
		updates, receiver := sessionruntime.CoalescedUpdateChannel()
		updates.Send(sessionruntime.SessionManagerUpdate{
			RawObservation: nil,
			SessionID:      "completed-turn",
			View:           client.ManagedSessionView{},
		})
		prepare := func() client.DaemonReply {
			t.Helper()
			reply, err := handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
			if err != nil {
				t.Fatalf("prepare upgrade: %v", err)
			}
			return reply
		}
		if _, pending := prepare().(client.DaemonReplyUpgradePending); !pending {
			t.Fatal("a queued completion can still start a review or continuation")
		}
		if _, ok := receiver.Recv(ctx); !ok {
			t.Fatal("the queued completion never arrived")
		}
		if _, pending := prepare().(client.DaemonReplyUpgradePending); !pending {
			t.Fatal("the consumer still owns the completion until it asks for another update")
		}
		if _, ok := receiver.TryRecv(); ok {
			t.Fatal("a second update was queued")
		}
		// Rust's five-second timeout counts on the runtime's clock, which here
		// is the bubble's.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, done := prepare().(client.DaemonReplyDone); done {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the handoff never completed after the completion was consumed")
			}
			time.Sleep(time.Millisecond)
		}
		if shutdown.Err() == nil {
			t.Fatal("the handoff did not stop the daemon")
		}
		if work, err := core.UpgradeActivity("late operation"); err == nil {
			work.Release()
			t.Fatal("an operation was admitted after the handoff")
		}
	})
}
