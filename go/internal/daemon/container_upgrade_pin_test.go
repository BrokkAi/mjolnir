//go:build !windows

package daemon

import (
	"context"
	"database/sql"
	"errors"

	"os"
	"path/filepath"
	"reflect"
	"slices"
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
		"parked", "parked-stalled", "committed", "suspending", "stopped-stalled", "destroyed"} {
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
	core.InstallScriptOnlyFake(dir, "podman", pinTestEngine)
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
	case "suspending":
		session.State = core.SessionStateDestroying
	case "stopped":
		// The suspend that ended the session left its container to a cleanup.
		loaded := controller.StoppedPodmanCleanupController(id)
		checkpoint := controller.WriteNetworkCheckpointArchive(dir, id, 7)
		loaded.State.Sessions.GetMut(id).Checkpoint = &checkpoint
		must(loaded.Config.Save())
		session = *loaded.State.Sessions.GetShared(id)
	}
	must(store.SaveSession(&session))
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
	case "restarted", "parked", "committed", "suspending", "stopped", "destroyed":
		// The last daemon stopped before it finished the cancel, or a later
		// operation on the session left the upgrade behind.
		must(begin())
		switch how {
		case "restarted":
			must(store.RequestSessionRestartCancel(id, operation))
		case "committed", "destroyed":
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
		_, err = state.recoverRestarts(ctx, intents)
		must(err)
		state.resumeRetainedCleanups(ctx)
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
	core.InstallScriptOnlyFake(dir, "podman", pinTestEngine)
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
	intent, err := store.LoadSessionRestart(id)
	resumeMust(t, err)
	if intent == nil || !intent.IsCommittedContainerUpgrade() {
		t.Error("failed destroy removed the upgrade intent")
	}
	for _, name := range []string{"backup", "pin"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("failed destroy lost %s: %v", name, err)
		}
	}
}

func TestStartupContainerUpgradePartition(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const (
		failed     = core.SessionStateError
		destroying = core.SessionStateDestroying
		closeKind  = core.CloseKindClose
	)
	type recovery struct{ replay, hold, destroy bool }
	cases := []struct {
		id                string
		state             core.SessionState
		kind              core.CloseKind
		intent            string
		stamped, retiring bool
		want              recovery
	}{
		{"test-refused", failed, "", "committed", true, false, recovery{replay: true}},
		{"accepted", failed, "", "committed", true, true, recovery{hold: true}},
		{"unstamped", failed, "", "committed", false, false, recovery{replay: true}},
		{"before-stamp", failed, "", "committed", false, true, recovery{hold: true}},
		{"targetless", failed, "", "pending", true, true, recovery{hold: true}},
		{"test-close", destroying, closeKind, "committed", false, false, recovery{replay: true}},
		{"test-destroy", destroying, closeKind, "committed", false, true, recovery{hold: true}},
		{"test-suspend", destroying, core.CloseKindSuspend, "committed", false, true, recovery{replay: true}},
		{"missing-kind", destroying, "", "committed", false, true, recovery{replay: true}},
		{"test-pending", destroying, closeKind, "pending", false, true, recovery{replay: true}},
		{"test-running", core.SessionStateRunning, "", "committed", false, false, recovery{replay: true}},
		{"test-plain", failed, "", "restart", true, true, recovery{replay: true, destroy: true}},
		{"no-intent", failed, "", "", true, true, recovery{destroy: true}},
	}
	for _, tc := range cases {
		session := runtimeTestSession(tc.id, core.DefaultWorkspaceID, core.SessionStateRunning)
		plan := targets.ContainerUpgradeTestPlan(tc.id)
		plan.ImagePinReserved = true
		session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		if tc.id == "targetless" {
			session.Target = nil
		}
		resumeMust(t, store.SaveSession(&session))
		switch tc.intent {
		case "restart":
			_, err := store.BeginSessionRestart(tc.id, "restart", new(atomic.Bool), false)
			resumeMust(t, err)
		case "pending", "committed":
			_, err := store.BeginContainerUpgrade(tc.id, plan.OperationID, new(atomic.Bool), plan, nil)
			resumeMust(t, err)
			if tc.intent == "committed" {
				outcome, err := store.TryCommitContainerUpgrade(tc.id, plan.OperationID, nil)
				resumeMust(t, err)
				if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
					t.Fatalf("commit = %#v", outcome)
				}
			}
		}
		if tc.retiring && tc.state == destroying && tc.kind != closeKind {
			env, err := store.SessionEnvironment(tc.id)
			resumeMust(t, err)
			_, _, err = store.BeginEnvironmentRetirement(env.ID)
			resumeMust(t, err)
		} else if tc.retiring {
			_, err := store.BeginSessionDestroy(tc.id)
			resumeMust(t, err)
		}
		session.State = tc.state
		if tc.stamped {
			session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		}

		if tc.kind != "" {
			resumeMust(t, store.SaveLifecycleSessionWithCloseKind(&session, tc.kind))
		} else {
			resumeMust(t, store.SaveLifecycleSession(&session))
		}
	}
	for startup := 1; startup <= 2; startup++ {
		saved, err := store.LoadState()
		resumeMust(t, err)
		intents, err := store.LoadSessionRestarts()
		resumeMust(t, err)
		state := testRuntimeStateLoadingTheStore(t)
		replay, destroys, err := state.partitionRestarts(t.Context(), saved.Sessions.Values(), saved.CloseKinds, intents)
		resumeMust(t, err)
		notices := strings.Join(resumeNoticeTexts(state), "\n")
		for _, tc := range cases {
			t.Run(tc.id, func(t *testing.T) {
				replayed := slices.ContainsFunc(replay, func(intent store.SessionRestartIntent) bool { return intent.SessionID == tc.id })
				held := strings.Contains(notices, "Session "+tc.id+" stopped during cleanup")
				destroy := slices.Contains(destroys, tc.id)
				if got := (recovery{replayed, held, destroy}); got != tc.want {
					t.Errorf("got %+v, want %+v", got, tc.want)
				}
				if tc.want.hold && tc.state == destroying {
					before := saved.Sessions.GetShared(tc.id)
					durable := resumeDurableRecord(t, tc.id)
					want := "Session " + tc.id + " stopped during cleanup with an unfinished container upgrade. Its upgrade record was kept. Use Destroy only if you intend to discard this session."
					if durable.State != failed || durable.LastError == nil || *durable.LastError != want || durable.FailureKind() == core.SessionFailureDestruction {
						t.Errorf("startup %d: durable state %s, last error %v, failure kind %q", startup, durable.State, durable.LastError, durable.FailureKind())
					}
					live := withOwner(state, func(owner *runtimeStateOwner) core.SessionState {
						return owner.controller().State.Sessions.GetShared(tc.id).State
					})
					if live != failed {
						t.Errorf("startup %d: live state %s, want Error", startup, live)
					}
					if changed := durable.UpdatedAt != before.UpdatedAt; changed != (startup == 1) {
						t.Errorf("startup %d: UpdatedAt changed = %v", startup, changed)
					}
				}
				if tc.want.hold {
					intent, err := store.LoadSessionRestart(tc.id)
					resumeMust(t, err)
					if intent == nil || intent.ContainerUpgrade == nil || !intent.ContainerUpgrade.ImagePinReserved || !strings.Contains(notices, "Use Destroy only if you intend to discard this session.") {
						t.Error("missing retained upgrade or notice")
					}
				}
			})
		}
	}

	// A person's preview and retry of a held upgrade follow the same rule: they
	// are refused with Destroy as the way forward, touch no host and change
	// nothing.
	engine := t.TempDir()
	core.InstallScriptOnlyFake(engine, "podman", "#!/bin/sh\nprintf '%s\\n' \"$*\" >>\"${0%/*}/log\"\nexit 1\n")
	t.Setenv("PATH", engine+":"+os.Getenv("PATH"))
	state := testRuntimeStateLoadingTheStore(t)
	for _, tc := range cases {
		if !tc.want.hold {
			continue
		}
		t.Run("retry-"+tc.id, func(t *testing.T) {
			intent, err := store.LoadSessionRestart(tc.id)
			resumeMust(t, err)
			before := resumeDurableRecord(t, tc.id)
			_, previewErr := state.PreviewContainerUpgrade(t.Context(), tc.id)
			upgradeErr := state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
				Selection:                    retainedUpgradePreview(intent.ContainerUpgrade, *before),
				AcknowledgeWritableLayerLoss: true,
			})
			for operation, err := range map[string]error{"preview": previewErr, "retry": upgradeErr} {
				refusal, refused := core.RefusalOf(err)
				if !refused || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "`mj destroy --session "+tc.id+"`") {
					t.Fatalf("%s error = %v, want a final refusal that offers Destroy", operation, err)
				}
			}
			if after := resumeDurableRecord(t, tc.id); !reflect.DeepEqual(before, after) {
				t.Errorf("the refusal changed the record\nbefore %+v\n after %+v", before, after)
			}
			if kept, err := store.LoadSessionRestart(tc.id); err != nil || !reflect.DeepEqual(kept, intent) {
				t.Errorf("the refusal changed the upgrade intent to %+v, error %v", kept, err)
			}
			if _, err := os.Stat(filepath.Join(engine, "log")); err == nil {
				t.Error("the refused retry contacted the container engine")
			}
		})
	}

	// The intent can change while a retry waits for admission. An upgrade
	// that a teardown now holds still gets the Destroy refusal; any other
	// change gets a refusal that invites a retry.
	for _, stale := range []struct {
		id, want string
		final    bool
		change   func(intent *store.SessionRestartIntent) error
	}{
		{"unstamped", "Retry the upgrade.", false, func(intent *store.SessionRestartIntent) error {
			return store.FinishSessionRestart(intent.SessionID, intent.OperationID)
		}},
		{"test-pending", "`mj destroy --session test-pending`", true, func(intent *store.SessionRestartIntent) error {
			outcome, err := store.TryCommitContainerUpgrade(intent.SessionID, intent.OperationID, nil)
			if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); err == nil && !ok {
				err = errors.New("the upgrade did not commit")
			}
			return err
		}},
	} {
		t.Run("stale-"+stale.id, func(t *testing.T) {
			intent, err := store.LoadSessionRestart(stale.id)
			resumeMust(t, err)
			before := resumeDurableRecord(t, stale.id)
			var armed atomic.Bool
			armed.Store(true)
			lifecycleAdmissionPassStarted = func(sessionID string) {
				if sessionID == stale.id && armed.CompareAndSwap(true, false) {
					if err := stale.change(intent); err != nil {
						t.Errorf("change the intent: %v", err)
					}
				}
			}
			defer func() { lifecycleAdmissionPassStarted = nil }()
			err = state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
				Selection:                    retainedUpgradePreview(intent.ContainerUpgrade, *before),
				AcknowledgeWritableLayerLoss: true,
			})
			if armed.Load() {
				t.Fatal("the retry never reached admission")
			}
			refusal, refused := core.RefusalOf(err)
			if !refused || refusal.IsFinal() != stale.final || !strings.Contains(refusal.Message(), stale.want) {
				t.Fatalf("retry error = %v, want a refusal containing %q with final = %v", err, stale.want, stale.final)
			}
			if after := resumeDurableRecord(t, stale.id); !reflect.DeepEqual(before, after) {
				t.Errorf("the refusal changed the record\nbefore %+v\n after %+v", before, after)
			}
			if _, err := os.Stat(filepath.Join(engine, "log")); err == nil {
				t.Error("the refused retry contacted the container engine")
			}
		})
	}
	if active := state.ActiveLifecycles(); len(active) != 0 {
		t.Errorf("active lifecycles = %+v, want none", active)
	}
}
