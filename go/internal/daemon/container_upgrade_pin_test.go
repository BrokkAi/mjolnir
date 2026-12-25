//go:build !windows

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: #2499: ending an upgrade outside its own lifecycle left its
// temporary image tag on the host. The recorded upgrade is what remembers the
// tag, so it stays until the tag was tried, and neither startup nor another
// operation on the session gets ahead of that.
func TestEveryEndOfAContainerUpgradeReleasesItsImageTag(t *testing.T) {
	for _, mode := range []string{"cancelled", "cancelled-stalled", "cancelled-unreachable", "restarted", "restarted-stalled",
		"parked", "parked-stalled", "committed", "suspending", "stopped-stalled", "destroyed", "destroying", "destroying-suspend", "failed", "failed-targetless"} {
		t.Run(mode, func(t *testing.T) { checkContainerUpgradeImageTag(t, mode) })
	}
}

func TestContainerUpgradeDestroyPreemption(t *testing.T) {
	for _, mode := range []string{"destroy", "unreserved", "timeout"} {
		t.Run(mode, func(t *testing.T) { checkContainerUpgradeImageTag(t, "preempt-"+mode) })
	}
}

func checkContainerUpgradeImageTag(t *testing.T, mode string) {
	if !startupPromptTestStore(t) {
		return
	}
	const id, operation = "session-1", "upgrade-test"
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	exists := func(name string) bool { _, err := os.Stat(path(name)); return err == nil }
	must(os.WriteFile(path("podman"), []byte(pinTestEngine), 0700))
	if mode != "preempt-unreserved" {
		must(os.WriteFile(path("pin"), nil, 0600))
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	how, engine, _ := strings.Cut(mode, "-")
	stalled := engine == "stalled"
	if stalled {
		must(os.WriteFile(path("stall"), nil, 0600))
		defer func() { _ = os.Remove(path("stall")) }()
	}
	if engine == "unreachable" {
		must(os.WriteFile(path("unreachable"), nil, 0600))
	}

	plan := targets.ContainerUpgradeTestPlan(id)
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	switch how {
	case "parked", "committed":
		session.State = core.SessionStateParked
	case "destroyed":
		session.State = core.SessionStateLost
	case "failed":
		session.State = core.SessionStateError
		session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	case "suspending", "destroying":
		session.State = core.SessionStateDestroying
	case "stopped":
		// The suspend that ended the session left its container to a cleanup.
		loaded := controller.StoppedPodmanCleanupController(id)
		checkpoint := controller.WriteNetworkCheckpointArchive(dir, id, 7)
		loaded.State.Sessions.GetMut(id).Checkpoint = &checkpoint
		must(loaded.Config.Save())
		session = *loaded.State.Sessions.GetShared(id)
	}
	if how == "destroying" || mode == "failed" {
		session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	}
	must(store.SaveSession(&session))
	if mode == "destroying" {
		must(store.SaveLifecycleSessionWithCloseKind(&session, core.CloseKindClose))
	} else if mode == "destroying-suspend" {
		must(store.SaveLifecycleSessionWithCloseKind(&session, core.CloseKindSuspend))
	}
	if how == "suspending" {
		_, err := store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
		must(err)
		must(store.RecordSuspendGeneration(id, 1, false))
	}
	plan.ImagePinReserved = mode != "preempt-unreserved"
	state := testRuntimeState(t)
	insertTestSession(state, session)
	// These three also run off the test's goroutine, so they return what fails.
	recorded := func() (bool, error) {
		saved, err := store.LoadSessionRestart(id)
		return saved != nil, err
	}
	begin := func() error {
		_, err := store.BeginContainerUpgrade(id, operation, new(atomic.Bool), plan, nil)
		return err
	}
	next := func(kind lifecycleKind) (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, id, kind,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				if upgrading, err := recorded(); err != nil {
					return nil, err
				} else if upgrading || exists("pin") {
					return nil, errors.New("the next operation ran before the upgrade ended")
				}
				return daemonLifecycleResultDone{}, nil
			})
	}

	ended := make(chan error, 1)
	switch how {
	case "preempt":
		started := make(chan LifecycleControl, 1)
		finish := make(chan struct{})
		upgrade, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindUpgradeContainer,
			func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				started <- control
				select {
				case <-finish:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, errors.New("upgrade interrupted")
			})
		must(err)
		control := <-started
		must(begin())
		must(state.bindRestartIntent(id, operation))
		if plan.ImagePinReserved {
			if !control.GrantCommit() {
				t.Fatal("commit refused")
			}
			result, err := store.TryCommitContainerUpgrade(id, operation, nil)
			must(err)
			if _, ok := result.(store.ContainerUpgradeCommitCommitted); !ok {
				t.Fatalf("commit = %#v", result)
			}
			// The source was renamed but no replacement was installed.
			must(os.WriteFile(path("backup"), nil, 0600))
			must(os.WriteFile(path("renamed"), nil, 0600))
		}
		if engine == "timeout" {
			state.forceDestroyPreemptTimeout = 200 * time.Millisecond
			err := state.ForceDestroySession(ctx, id, controller.BranchDispositionKeep)
			close(finish)
			_, _ = runtimeStateWaitLifecycleResult(ctx, upgrade)
			if err == nil || !strings.Contains(err.Error(), "can no longer be cancelled") {
				t.Fatalf("preemption error = %v", err)
			}
			saved, err := recorded()
			must(err)
			if !saved || !exists("backup") || !exists("pin") {
				t.Fatal("timed out destroy lost the upgrade")
			}
			return
		}
		go func() {
			ended <- state.ForceDestroySession(ctx, id, controller.BranchDispositionKeep)
		}()
		startupTestWaitUntil(t, daemonTestWait, "destroy to preempt", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycleIntents[id]) > 0 })
		})
		close(finish)
		upgrade.Close()
	case "cancelled":
		// The upgrade failed before its commit, and its owner has ended.
		const failure = "the new image failed its check"
		failed, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindUpgradeContainer,
			func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				if err := begin(); err != nil {
					return nil, err
				}
				if err := state.bindRestartIntent(id, operation); err != nil {
					return nil, err
				}
				return nil, errors.New(failure)
			})
		must(err)
		if _, err := runtimeStateWaitLifecycleResult(ctx, failed); err == nil || !strings.Contains(err.Error(), failure) {
			t.Fatalf("the failed upgrade ended with %v", err)
		}
		state.removeCompletedLifecycle(failed)
		go func() { ended <- state.CancelContainerUpgrade(ctx, id) }()
	case "restarted", "parked", "committed", "suspending", "stopped", "destroying", "failed", "destroyed":
		// The last daemon stopped before it finished the cancel, or a later
		// operation on the session left the upgrade behind.
		must(begin())
		switch how {
		case "restarted":
			must(store.RequestSessionRestartCancel(id, operation))
		case "committed", "destroying", "failed", "destroyed":
			must(os.WriteFile(path("backup"), nil, 0600))
			outcome, err := store.TryCommitContainerUpgrade(id, operation, nil)
			must(err)
			if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
				t.Fatalf("commit = %#v", outcome)
			}
		}
		if how == "destroyed" {
			_, _, err := state.tearDownStoppedSession(ctx, id, lifecycleKindDestroyStopped, controller.BranchDispositionKeep, controller.CheckoutDispositionRemove, nil, nil)
			ended <- err
			break
		}
		intents, err := store.LoadSessionRestarts()
		must(err)
		active := withOwner(state, func(owner *runtimeStateOwner) iter.Seq[*core.SessionRecord] { return owner.activeRecords() })
		savedState, err := store.LoadState()
		must(err)
		intents = state.replayableRestarts(active, savedState.CloseKinds, intents)
		if mode == "destroying-suspend" {
			if len(intents) != 1 || len(resumeNoticeTexts(state)) != 0 {
				t.Fatalf("suspend replay count %d, notices %v", len(intents), resumeNoticeTexts(state))
			}
			return
		}
		if mode == "failed-targetless" {
			if len(intents) != 1 || len(interruptedDestroySessionIDs(active)) != 0 {
				t.Fatal("a targetless session was handed to destroy recovery")
			}
			return
		}
		owned, err := state.recoverRestarts(ctx, intents)
		must(err)
		if how == "destroying" || how == "failed" {
			saved, err := recorded()
			must(err)
			if len(intents) != 0 || len(owned) != 0 || !saved || resumeDurableRecord(t, id).State != session.State {
				t.Fatalf("restart recovery owned %v, intent present %v", owned, saved)
			}
			destroyIDs := interruptedDestroySessionIDs(active)
			if how == "destroying" {
				notices := strings.Join(resumeNoticeTexts(state), "\n")
				if len(destroyIDs) != 0 || !exists("backup") || !exists("pin") || !strings.Contains(notices, "Use Destroy only if you intend to discard this session.") {
					t.Fatalf("interrupted destroy: auto-destroy %v, backup %v, pin %v, notices %q", destroyIDs, exists("backup"), exists("pin"), notices)
				}
				return
			}
			if len(destroyIDs) != 1 || destroyIDs[0] != id {
				t.Fatalf("destroy recovery selected %v", destroyIDs)
			}
			must(state.recoverDestruction(ctx, id))
			if resumeDurableRecord(t, id) != nil {
				t.Fatal("destroy recovery kept the session")
			}
		} else {
			state.resumeRetainedCleanups(ctx)
		}
		ended <- nil
	}
	if stalled {
		startupTestWaitUntil(t, daemonTestWait, "the engine", func() bool { return exists("inspected") })
		upgrading, err := recorded()
		must(err)
		if !upgrading {
			t.Fatal("a daemon that stops now forgets the tag")
		}
		if how == "stopped" {
			must(os.Remove(path("stall")))
		} else {
			type started struct {
				watch lifecycleWatch
				err   error
			}
			waiting := make(chan started, 1)
			go func() {
				watch, err := next(lifecycleKindSuspend)
				waiting <- started{watch, err}
			}()
			select {
			case early := <-waiting:
				t.Fatalf("another operation did not wait for the stalled engine: %v", early.err)
			case <-time.After(100 * time.Millisecond):
			}
			must(os.Remove(path("stall")))
			suspend := <-waiting
			must(suspend.err)
			_, err := runtimeStateWaitLifecycleResult(ctx, suspend.watch)
			must(err)
		}
	}
	must(<-ended)
	if engine == "unreserved" && exists("log") {
		t.Error("unreserved upgrade contacted host")
	}
	unreachable := engine == "unreachable"
	startupTestWaitUntil(t, daemonTestWait, "the end of the upgrade", func() bool {
		upgrading, err := recorded()
		must(err)
		return !upgrading && !fencedLifecycleRunning(state, id) && exists("pin") == unreachable
	})
	if how == "stopped" {
		startupTestWaitUntil(t, daemonTestWait, "the cleanup that waited for the upgrade", func() bool {
			record := resumeDurableRecord(t, id)
			return record != nil && record.Target == nil && !fencedLifecycleRunning(state, id)
		})
	}
	if how == "suspending" {
		if generation, err := store.LoadSuspendGeneration(id); err != nil || generation == nil {
			t.Errorf("the interrupted suspend lost its saved generation: %v, %v", generation, err)
		}
	}
	if exists("backup") {
		t.Error("backup survived committed upgrade cleanup")
	}
	notices := strings.Join(resumeNoticeTexts(state), "\n")
	for _, failure := range []string{"what the upgrade left on the host", "could not"} {
		if strings.Contains(notices, failure) != unreachable {
			t.Errorf("notices: %q", notices)
		}
	}
	if verdict := state.ActiveLifecycles(); len(verdict) != 0 {
		t.Errorf("active lifecycles = %+v, want none", verdict)
	}
}

func TestFailedDestroyKeepsRetainedContainerUpgrade(t *testing.T) {
	testFailedDestroyKeepsUpgrade(t, core.SessionStateRunning, false)
}

func TestFailedDestroyKeepsRetainedContainerUpgradeInError(t *testing.T) {
	testFailedDestroyKeepsUpgrade(t, core.SessionStateError, false)
}
func TestRejectedPhoneDestroyKeepsFailureKind(t *testing.T) {
	testFailedDestroyKeepsUpgrade(t, core.SessionStateError, true)
}

func testFailedDestroyKeepsUpgrade(t *testing.T, initial core.SessionState, phone bool) {
	if !startupPromptTestStore(t) {
		return
	}
	const id, operation = "session-1", "upgrade-test"
	dir := t.TempDir()
	resumeMust(t, os.WriteFile(filepath.Join(dir, "podman"), []byte(pinTestEngine), 0700))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, name := range []string{"pin", "backup", "renamed"} {
		resumeMust(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
	}
	session := runtimeTestSession(id, core.DefaultWorkspaceID, initial)
	plan := targets.ContainerUpgradeTestPlan(id)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	resumeMust(t, store.SaveSession(&session))
	state := testRuntimeState(t)
	insertTestSession(state, session)
	plan.ImagePinReserved = true
	_, err := store.BeginContainerUpgrade(id, operation, new(atomic.Bool), plan, nil)
	resumeMust(t, err)
	outcome, err := store.TryCommitContainerUpgrade(id, operation, nil)
	resumeMust(t, err)
	if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
		t.Fatalf("commit = %#v", outcome)
	}

	// Fail BeginSessionDestroy before any session teardown.
	raw, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	resumeMust(t, err)
	defer raw.Close()
	_, err = raw.Exec(`CREATE TRIGGER reject_test_destroy BEFORE UPDATE OF state ON sessions
		WHEN NEW.state = 'destroying' BEGIN SELECT RAISE(ABORT, 'test destroy unavailable'); END;`)
	resumeMust(t, err)
	if phone {
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		result, ok := startPhoneDestroy(t, state, id).Recv(ctx)
		if !ok || result.failure == nil {
			t.Fatalf("phone result %+v", result)
		}
		err = errors.New(result.failure.detail)
	} else {
		err = state.ForceDestroySession(t.Context(), id, controller.BranchDispositionKeep)
	}
	if err == nil || !strings.Contains(err.Error(), "test destroy unavailable") {
		t.Fatalf("unexpected destroy result: %v", err)
	}
	retained, err := store.LoadState()
	resumeMust(t, err)
	record, ok := retained.Sessions.Get(id)
	if !ok {
		t.Fatal("failed destroy removed the session")
	}
	if record.FailureKind() == core.SessionFailureDestruction {
		t.Error("rejected destroy recorded a destruction failure")
	}
	if ids := interruptedDestroySessionIDs(retained.Sessions.Values()); len(ids) != 0 {
		t.Errorf("startup would finish rejected destroy: %v", ids)
	}
	intent, err := store.LoadSessionRestart(id)
	resumeMust(t, err)
	if intent == nil || !intent.IsCommittedContainerUpgrade() {
		t.Error("failed destroy removed the upgrade intent")
	} else if replay := state.replayableRestarts(retained.Sessions.Values(), retained.CloseKinds, []store.SessionRestartIntent{*intent}); len(replay) != 1 {
		t.Error("startup would not replay the retained upgrade")
	}
	for _, name := range []string{"backup", "pin"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("failed destroy lost %s: %v", name, err)
		}
	}
}
