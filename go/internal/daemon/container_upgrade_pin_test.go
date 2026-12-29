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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
	core.InstallScriptOnlyFake(dir, "podman", pinTestEngine(t))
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
	core.InstallScriptOnlyFake(dir, "podman", pinTestEngine(t))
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
		id       string
		state    core.SessionState
		kind     core.CloseKind
		intent   string
		stamped  bool
		teardown string
		want     recovery
	}{
		{"test-refused", failed, "", "committed", true, "", recovery{replay: true}},
		{"accepted", failed, "", "committed", true, "destroy", recovery{hold: true}},
		{"unstamped", failed, "", "committed", false, "", recovery{replay: true}},
		{"before-stamp", failed, "", "committed", false, "destroy", recovery{hold: true}},
		{"targetless", failed, "", "pending", true, "destroy", recovery{hold: true}},
		{"test-close", destroying, closeKind, "committed", false, "", recovery{replay: true}},
		{"test-destroy", destroying, closeKind, "committed", false, "destroy", recovery{hold: true}},
		{"test-suspend", destroying, core.CloseKindSuspend, "committed", false, "retire", recovery{replay: true}},
		{"missing-kind", destroying, "", "committed", false, "retire", recovery{replay: true}},
		{"marked-pending", destroying, closeKind, "pending", false, "destroy", recovery{hold: true}},
		{"test-pending", destroying, closeKind, "pending", false, "retire", recovery{replay: true}},
		{"test-running", core.SessionStateRunning, "", "committed", false, "", recovery{replay: true}},
		{"test-plain", failed, "", "restart", true, "destroy", recovery{}},
		{"legacy-plain", failed, "", "restart", true, "retire", recovery{replay: true, destroy: true}},
		{"legacy-no-intent", failed, "", "", true, "retire", recovery{destroy: true}},
		{"no-intent", failed, "", "", true, "destroy", recovery{}},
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
		switch tc.teardown {
		case "retire":
			env, err := store.SessionEnvironment(tc.id)
			resumeMust(t, err)
			_, _, err = store.BeginEnvironmentRetirement(env.ID)
			resumeMust(t, err)
		case "destroy":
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
		skipReplay, err := prepareFailedDestroys()
		resumeMust(t, err)
		state := testRuntimeStateLoadingTheStore(t)
		replay, destroys := state.partitionRestarts(withOwner(state, (*runtimeStateOwner).activeRecords), intents, skipReplay)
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
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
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
			// Every other action on the session is refused the same way: with
			// the one sentence that names Destroy, and before anything is
			// written. A different selection gets it too.
			environment, err := store.SessionEnvironment(tc.id)
			resumeMust(t, err)
			held := map[string]error{"preview": previewErr, "retry": upgradeErr}
			held["other selection"] = state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
				Selection:                    core.ContainerUpgradePreview{SessionID: tc.id, Available: true},
				AcknowledgeWritableLayerLoss: true,
			})
			// A session without a target is a failed first launch, which
			// Resume retries as a create; it is refused before its hosts are
			// checked.
			held["resume"] = state.ResumeSession(t.Context(), client.ResumeSessionRequest{
				SessionID: tc.id, WorkspaceID: before.WorkspaceID, ProfileID: before.LastProfile, TargetTemplateID: before.TargetTemplateID,
			})
			held["restart"] = state.RestartSession(t.Context(), tc.id, false)
			// Both Resume checks say so too, before any host is probed.
			_, held["repository preflight"] = state.ResumeRepositoryPreflight(t.Context(), client.ResumeRepositoryPreflightRequest{
				SessionID: tc.id, TargetID: before.TargetTemplateID,
			})
			backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
			preflight, err := backend.PreflightResume(t.Context(), tc.id, nil, before.TargetTemplateID)
			if unavailable, ok := preflight.Value.(server.PreflightResumeUnavailable); err != nil || preflight.Failed || !ok ||
				unavailable.Detail != held["retry"].Error() {
				t.Errorf("resume preflight = %+v, error %v, want unavailable with %q", preflight, err, held["retry"].Error())
			}
			_, held["move"] = state.PrepareMoveSession(t.Context(), core.MoveSelection{SessionID: tc.id})
			for operation, err := range held {
				refusal, refused := core.RefusalOf(err)
				if !refused || !refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(refusal.Message(), "`mj destroy --session "+tc.id+"`") {
					t.Errorf("%s error = %v, want a final precondition refusal that offers Destroy", operation, err)
					continue
				}
				if refusal.Message() != held["retry"].Error() {
					t.Errorf("%s refusal = %q, want the one wording %q", operation, refusal.Message(), held["retry"].Error())
				}
			}
			if after := resumeDurableRecord(t, tc.id); !reflect.DeepEqual(before, after) {
				t.Errorf("the refusal changed the record\nbefore %+v\n after %+v", before, after)
			}
			if kept, err := store.LoadSessionRestart(tc.id); err != nil || !reflect.DeepEqual(kept, intent) {
				t.Errorf("the refusal changed the upgrade intent to %+v, error %v", kept, err)
			}
			if kept, err := store.SessionEnvironment(tc.id); err != nil || !reflect.DeepEqual(kept, environment) {
				t.Errorf("the refusal changed the environment to %+v, error %v", kept, err)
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
	// A committed upgrade that no teardown holds keeps the session's source and
	// storage: Resume and Restart are refused for good with the way forward,
	// which is to retry that upgrade or to destroy the session.
	for _, id := range []string{"test-refused", "test-running"} {
		t.Run("kept-"+id, func(t *testing.T) {
			before := resumeDurableRecord(t, id)
			errs := map[string]error{
				"resume": state.ResumeSession(t.Context(), client.ResumeSessionRequest{
					SessionID: id, WorkspaceID: before.WorkspaceID, ProfileID: before.LastProfile, TargetTemplateID: before.TargetTemplateID,
				}),
				"restart": state.RestartSession(t.Context(), id, false),
			}
			for operation, err := range errs {
				refusal, refused := core.RefusalOf(err)
				if !refused || !refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition ||
					!strings.Contains(refusal.Message(), "`mj destroy --session "+id+"`") || !strings.Contains(refusal.Message(), "Retry the upgrade") {
					t.Errorf("%s error = %v, want a final precondition refusal that offers a retry and Destroy", operation, err)
				}
			}
			if after := resumeDurableRecord(t, id); !reflect.DeepEqual(before, after) {
				t.Errorf("the refusal changed the record\nbefore %+v\n after %+v", before, after)
			}
		})
	}
	if active := state.ActiveLifecycles(); len(active) != 0 {
		t.Errorf("active lifecycles = %+v, want none", active)
	}
}

// upgradeRetryRace holds upgrade A before it accepts, then sends retry B. It
// releases A once B waits on A's acceptance, or once B has answered by itself,
// and returns both answers. beforeAccept runs in A's work, as A's hold ends.
type upgradeRetryRace struct {
	t                *testing.T
	state            *RuntimeState
	id               string
	request          core.ContainerUpgradeRequest
	retryFromPreview bool

	// cancelled has a person cancel the upgrade while A is held. B then
	// cannot join A, and is released once it has reached admission.
	cancelled bool
	// bPassed counts the admission passes of B alone.
	bPassed atomic.Int32
	// bAnswered is B's answer when it came before A was released.
	bAnswered *error
	a, b      error
}

func (race *upgradeRetryRace) run(beforeAccept func()) {
	t := race.t
	t.Helper()
	var passes atomic.Int32
	lifecycleAdmissionPassStarted = func(sessionID string) {
		// A's first pass is its own; every later one is B's.
		if sessionID == race.id && passes.Add(1) > 1 {
			race.bPassed.Add(1)
		}
	}
	registered := make(chan *async.WatchSender[*async.Result[struct{}]], 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var started sync.Once
	containerUpgradeBeforeAcceptance = func(sessionID string, accepted *async.WatchSender[*async.Result[struct{}]]) {
		if sessionID != race.id {
			return
		}
		started.Do(func() {
			registered <- accepted
			<-release
			beforeAccept()
		})
	}
	defer func() {
		lifecycleAdmissionPassStarted = nil
		containerUpgradeBeforeAcceptance = nil
	}()

	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	aDone := make(chan error, 1)
	go func() { aDone <- race.state.UpgradeContainer(ctx, race.request) }()
	var accepted *async.WatchSender[*async.Result[struct{}]]
	select {
	case accepted = <-registered:
	case err := <-aDone:
		t.Fatalf("retry A answered before its work started: %v", err)
	case <-ctx.Done():
		t.Fatal("retry A never started its work")
	}
	// A registers its lifecycle and its receivers under the owner lock. Once
	// the owner answers, every receiver A has is counted.
	withOwner(race.state, func(*runtimeStateOwner) struct{} { return struct{}{} })
	cancelDone := make(chan error, 1)
	if race.cancelled {
		// A cancel waits for the upgrade to end.
		go func() { cancelDone <- race.state.CancelContainerUpgrade(ctx, race.id) }()
		startupTestWaitUntil(t, daemonTestWait, "the cancel to be accepted", func() bool {
			_, cancelAccepted := fencedActiveState(t, race.state, race.id, "retry A is not registered")
			return cancelAccepted
		})
	}
	before := accepted.ReceiverCount()
	bDone := make(chan error, 1)
	retry := race.request
	if race.retryFromPreview {
		preview, err := race.state.PreviewContainerUpgrade(ctx, race.id)
		resumeMust(t, err)
		requested := race.request.Selection.Settings
		if preview.Settings == nil || requested == nil ||
			!reflect.DeepEqual(preview.Settings.ResourceAllocation, requested.ResourceAllocation) ||
			!slices.Equal(preview.Settings.Mounts, requested.Mounts) || len(preview.Settings.ForgottenMountSources) != 0 {
			t.Fatalf("unexpected retained settings: %+v", preview.Settings)
		}
		retry.Selection = preview
	}
	go func() { bDone <- race.state.UpgradeContainer(ctx, retry) }()
	for race.bAnswered == nil && (race.bPassed.Load() == 0 || (!race.cancelled && accepted.ReceiverCount() <= before)) {
		select {
		case err := <-bDone:
			race.bAnswered = &err
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("retry B neither answered nor waited on A's acceptance")
		}
	}
	unblock()
	race.a = <-aDone
	if race.cancelled {
		if err := <-cancelDone; err != nil {
			t.Errorf("cancel: %v", err)
		}
	}
	if race.bAnswered != nil {
		race.b = *race.bAnswered
	} else {
		race.b = <-bDone
	}
}

// A person's retry of a recorded upgrade is answered as a join would answer
// it: it succeeds only once the upgrade it matches has been accepted, and is
// refused with the refusal that upgrade gets. Recovery carrying out the upgrade
// accepts a retry at once. A retry waits for recovery retiring it.
func TestContainerUpgradeRetryAnswersAsAJoinWould(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	// setup records a session whose upgrade is committed, on a host whose
	// engine holds the upgrade's temporary image tag, and returns the retry.
	setup := func(t *testing.T, id string, committed bool) (*RuntimeState, core.ContainerUpgradeRequest, string) {
		t.Helper()
		dir := t.TempDir()
		// An upgrade that runs reaches the engine by tagging the new image.
		// The engine holds there while the file "stall" exists, and fails the
		// upgrade after, which is as far as these tests need it to go.
		engine := "#!/bin/sh\ncd \"${0%/*}\" || exit 1\n" +
			"case \"$*\" in \"image tag \"*) printf '%s\\n' \"$*\" >>log; touch inspected\n" +
			core.TestShellWait(t, "[ -f stall ]") + "; echo \"tag refused\" >&2; exit 1 ;; esac\n" +
			strings.TrimPrefix(pinTestEngine(t), "#!/bin/sh\n")
		core.InstallScriptOnlyFake(dir, "podman", strings.ReplaceAll(engine, "session-1", id))
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		for _, name := range []string{"pin", "backup"} {
			resumeMust(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
		}
		plan := targets.ContainerUpgradeTestPlan(id)
		plan.ImagePinReserved = true
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		resumeMust(t, store.SaveSession(&session))
		_, err := store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil)
		resumeMust(t, err)
		if committed {
			outcome, err := store.TryCommitContainerUpgrade(id, plan.OperationID, nil)
			resumeMust(t, err)
			if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
				t.Fatalf("commit = %#v", outcome)
			}
		}
		intent, err := store.LoadSessionRestart(id)
		resumeMust(t, err)
		return testRuntimeStateLoadingTheStore(t), core.ContainerUpgradeRequest{
			Selection:                    retainedUpgradePreview(intent.ContainerUpgrade, *resumeDurableRecord(t, id)),
			AcknowledgeWritableLayerLoss: true,
		}, dir
	}
	exists := func(dir, name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }

	// A is refused after B has joined it, so B is refused the same way.
	for _, refused := range []struct {
		id, want  string
		committed bool
		final     bool
		change    func(intent *store.SessionRestartIntent) error
	}{
		{"retry-changed", "Retry the upgrade.", false, false, func(intent *store.SessionRestartIntent) error {
			return store.FinishSessionRestart(intent.SessionID, intent.OperationID)
		}},
		{"retry-destroyed", "`mj destroy --session retry-destroyed`", false, true, func(intent *store.SessionRestartIntent) error {
			outcome, err := store.TryCommitContainerUpgrade(intent.SessionID, intent.OperationID, nil)
			if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); err == nil && !ok {
				err = errors.New("the upgrade did not commit")
			}
			if err != nil {
				return err
			}
			if _, err := store.BeginSessionDestroy(intent.SessionID); err != nil {
				return err
			}
			session := resumeDurableRecord(t, intent.SessionID)
			session.State = core.SessionStateDestroying
			return store.SaveLifecycleSessionWithCloseKind(session, core.CloseKindClose)
		}},
	} {
		t.Run(refused.id, func(t *testing.T) {
			state, request, dir := setup(t, refused.id, refused.committed)
			intent, err := store.LoadSessionRestart(refused.id)
			resumeMust(t, err)
			var changedRecord *core.SessionRecord
			var changedIntent *store.SessionRestartIntent
			race := &upgradeRetryRace{t: t, state: state, id: refused.id, request: request}
			race.run(func() {
				if err := refused.change(intent); err != nil {
					t.Errorf("change the intent: %v", err)
				}
				changedRecord = resumeDurableRecord(t, refused.id)
				changedIntent, err = store.LoadSessionRestart(refused.id)
				resumeMust(t, err)
			})
			t.Logf("retry A answered %v; retry B answered %v", race.a, race.b)
			if race.bAnswered != nil {
				t.Errorf("retry B answered %v before A had accepted or been refused", *race.bAnswered)
			}
			if race.bPassed.Load() == 0 {
				t.Error("retry B never reached admission")
			}
			for name, err := range map[string]error{"A": race.a, "B": race.b} {
				refusal, ok := core.RefusalOf(err)
				if !ok || refusal.IsFinal() != refused.final || !strings.Contains(refusal.Message(), refused.want) {
					t.Errorf("retry %s error = %v, want a refusal containing %q with final = %v", name, err, refused.want, refused.final)
				}
			}
			if exists(dir, "log") {
				t.Error("a refused retry contacted the container engine")
			}
			if after := resumeDurableRecord(t, refused.id); !reflect.DeepEqual(changedRecord, after) {
				t.Errorf("the refusals changed the record\nbefore %+v\n after %+v", changedRecord, after)
			}
			if after, err := store.LoadSessionRestart(refused.id); err != nil || !reflect.DeepEqual(changedIntent, after) {
				t.Errorf("the refusals changed the upgrade intent to %+v, error %v", after, err)
			}
		})
	}

	// stalled holds the engine while tagging an image for an upgrade or
	// inspecting the tag for removal during retirement.
	stalled := func(t *testing.T, dir string) (inspected func() bool, end func()) {
		resumeMust(t, os.WriteFile(filepath.Join(dir, "stall"), nil, 0600))
		end = func() { _ = os.Remove(filepath.Join(dir, "stall")) }
		t.Cleanup(end)
		return func() bool { return exists(dir, "inspected") }, end
	}
	// ended waits for the session's lifecycle to stop running. A failed upgrade
	// stays listed, because its intent is retained for a retry.
	ended := func(t *testing.T, state *RuntimeState, id string) {
		t.Helper()
		startupTestWaitUntil(t, daemonTestWait, "the upgrade to end", func() bool { return !fencedLifecycleRunning(state, id) })
	}

	settingsRequest := func(t *testing.T, id string) (*RuntimeState, core.ContainerUpgradeRequest) {
		t.Helper()
		configureTopLevel(t, core.HarnessKindCodex)
		fakeUpgradeEngine(t, id, "parked-running")
		locator, template := upgradeTestTarget(t, id)
		config, err := core.ConfigLoad()
		resumeMust(t, err)
		config.Targets["podman"] = template
		resumeMust(t, config.Save())
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		runtime.ContainerSettings = &core.ContainerSettings{AdditionalMounts: []core.AdditionalMount{}}
		session.Target, session.TargetTemplateID, session.TargetRuntime = locator, "podman", &runtime
		resumeMust(t, store.SaveSession(&session))
		state := testRuntimeStateLoadingTheStore(t)
		selection, replaces, err := state.SetContainerSettings(t.Context(), id, core.ContainerSettingsChange{
			ResourceAllocation:    core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30},
			Mounts:                []core.AdditionalMount{{Source: t.TempDir(), Destination: "/mnt/attached", Access: core.MountAccessRo}},
			ForgottenMountSources: []string{t.TempDir()},
		})
		resumeMust(t, err)
		if !replaces || selection.Settings.ForgottenMountSources == nil {
			t.Fatal("wanted a replacement with mount history")
		}
		request := core.ContainerUpgradeRequest{Selection: selection, AcknowledgeWritableLayerLoss: true}
		return state, request
	}
	for _, duplicate := range []bool{false, true} {
		id := "different-history"
		if duplicate {
			id = "same-history"
		}
		t.Run(id, func(t *testing.T) {
			state, first := settingsRequest(t, id)
			resumeMust(t, store.RememberMountSources("local", []core.AdditionalMount{{Source: first.Selection.Settings.ForgottenMountSources[0]}}))
			defer ended(t, state, id)
			second := first
			if !duplicate {
				settings := *first.Selection.Settings
				settings.ForgottenMountSources = []string{t.TempDir()}
				second.Selection.Settings = &settings
			}

			// Both confirmations read no intent. Let the first record its
			// selection before the second takes its turn at admission.
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			defer cancel()
			waiting := make(chan struct{})
			admit := make(chan struct{})
			var arrived atomic.Bool
			lifecycleAdmissionPassStarted = func(sessionID string) {
				if sessionID == id && !arrived.Swap(true) {
					close(waiting)
					select {
					case <-admit:
					case <-ctx.Done():
					}
				}
			}
			held := make(chan *async.WatchSender[*async.Result[struct{}]], 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			containerUpgradeBeforeAcceptance = func(sessionID string, accepted *async.WatchSender[*async.Result[struct{}]]) {
				if sessionID == id {
					held <- accepted
					<-release
				}
			}
			defer func() { lifecycleAdmissionPassStarted = nil; containerUpgradeBeforeAcceptance = nil }()
			bCtx, withdraw := context.WithCancel(ctx)
			defer withdraw()
			b := make(chan error, 1)
			go func() { b <- state.UpgradeContainer(bCtx, second) }()
			select {
			case <-waiting:
			case err := <-b:
				t.Fatalf("second confirmation before admission: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			a := make(chan error, 1)
			go func() { a <- state.UpgradeContainer(ctx, first) }()
			var accepted *async.WatchSender[*async.Result[struct{}]]
			select {
			case accepted = <-held:
			case err := <-a:
				t.Fatalf("first confirmation before recording: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			before := accepted.ReceiverCount()
			close(admit)
			startupTestWaitUntil(t, daemonTestWait, "second confirmation to join or queue", func() bool {
				return lifecycleRegistryIntents(state, id) > 0 || accepted.ReceiverCount() > before || len(b) > 0
			})
			if joined := accepted.ReceiverCount() > before; joined != duplicate || len(b) > 0 {
				t.Errorf("second confirmation joined = %v, answered early = %v, identical history = %v", joined, len(b) > 0, duplicate)
			}
			if !duplicate {
				withdraw()
				if err := <-b; !errors.Is(err, context.Canceled) {
					t.Errorf("withdrawn confirmation: %v", err)
				}
			}
			unblock()
			resumeMust(t, <-a)
			if duplicate {
				resumeMust(t, <-b)
			}
			history, err := store.LoadMountHistory()
			resumeMust(t, err)
			if !slices.Contains(history["local"], first.Selection.Settings.Mounts[0].Source) {
				t.Errorf("attached source missing from %v", history)
			}
			if slices.Contains(history["local"], first.Selection.Settings.ForgottenMountSources[0]) {
				t.Errorf("forgotten source still present in %v", history)
			}
		})
	}

	t.Run("settings", func(t *testing.T) {
		const id = "retry-settings"
		state, request := settingsRequest(t, id)
		race := &upgradeRetryRace{t: t, state: state, id: id, request: request, retryFromPreview: true}
		defer ended(t, state, id)
		race.run(func() {})
		if race.bAnswered != nil || race.a != nil || race.b != nil {
			t.Fatalf("upgrade answered %v, retry answered %v (early=%t), want both accepted together", race.a, race.b, race.bAnswered != nil)
		}
	})

	// A is accepted after B has joined it, so both succeed. A retry that meets
	// the accepted upgrade while it runs joins immediately.
	t.Run("accepted", func(t *testing.T) {
		const id = "retry-accepted"
		state, request, dir := setup(t, id, true)
		inspected, end := stalled(t, dir)
		race := &upgradeRetryRace{t: t, state: state, id: id, request: request}
		race.run(func() {})
		if race.bAnswered != nil {
			t.Errorf("retry B answered %v before A had accepted", *race.bAnswered)
		}
		if race.a != nil || race.b != nil {
			t.Fatalf("retry A answered %v, retry B answered %v, want both to succeed", race.a, race.b)
		}
		startupTestWaitUntil(t, daemonTestWait, "the accepted upgrade to reach the engine", inspected)
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		if err := state.UpgradeContainer(ctx, request); err != nil {
			t.Errorf("a retry of the running accepted upgrade answered %v", err)
		}
		end()
		ended(t, state, id)
	})

	// Recovery carrying out the upgrade publishes acceptance at registration.
	// A person's retry succeeds at once and does not cancel it.
	for _, committed := range []bool{true, false} {
		id := "retry-recovery"
		if !committed {
			id += "-pending"
		}
		t.Run(id, func(t *testing.T) {
			state, request, dir := setup(t, id, committed)
			inspected, end := stalled(t, dir)
			intent, err := store.LoadSessionRestart(id)
			resumeMust(t, err)
			if _, err := state.recoverRestarts(t.Context(), []store.SessionRestartIntent{*intent}); err != nil {
				t.Fatal(err)
			}
			startupTestWaitUntil(t, daemonTestWait, "the recovery to reach the engine", inspected)
			checkUpgradeObservation(t, state, id)
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			defer cancel()
			if err := state.UpgradeContainer(ctx, request); err != nil {
				t.Errorf("a retry of the running recovery answered %v", err)
			}
			if running, cancelAccepted := fencedActiveState(t, state, id, "the recovery is not registered"); !running || cancelAccepted {
				t.Errorf("after the retry the recovery is running = %v, cancel accepted = %v", running, cancelAccepted)
			}
			end()
			ended(t, state, id)
		})

	}

	for _, id := range []string{"retry-cancel-requested", "retry-superseded"} {
		t.Run(id, func(t *testing.T) {
			state, request, dir := setup(t, id, false)
			if id == "retry-superseded" {
				session := resumeDurableRecord(t, id)
				session.State = core.SessionStateParked
				resumeMust(t, store.SaveSession(session))
				state = testRuntimeStateLoadingTheStore(t)
			} else {
				resumeMust(t, store.RequestSessionRestartCancel(id, "upgrade-test"))
			}
			inspected, end := stalled(t, dir)
			intent, err := store.LoadSessionRestart(id)
			resumeMust(t, err)
			_, err = state.recoverRestarts(t.Context(), []store.SessionRestartIntent{*intent})
			resumeMust(t, err)
			startupTestWaitUntil(t, daemonTestWait, "retirement to inspect the image", inspected)
			answer := make(chan error, 1)
			go func() { answer <- state.UpgradeContainer(t.Context(), request) }()
			startupTestWaitUntil(t, daemonTestWait, "retry to queue or answer", func() bool {
				return lifecycleRegistryIntents(state, id) > 0 || len(answer) > 0
			})
			if running, cancelled := fencedActiveState(t, state, id, "missing retirement"); !running || cancelled {
				t.Errorf("retirement running = %v, cancel accepted = %v", running, cancelled)
			}
			early := len(answer) > 0
			end()
			err = <-answer
			ended(t, state, id)
			if early {
				t.Errorf("retry answered %v while retirement still ran", err)
			}
			if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "Retry the upgrade.") {
				t.Errorf("retry answered %v, want a refusal to retry the upgrade", err)
			}
			if remaining, err := store.LoadSessionRestart(id); err != nil || remaining != nil {
				t.Errorf("remaining intent = %v, error = %v", remaining, err)
			}
			log, err := os.ReadFile(filepath.Join(dir, "log"))
			resumeMust(t, err)
			if strings.Contains(string(log), "image tag ") {
				t.Errorf("retry started an upgrade: %s", log)
			}
		})
	}

	// A cancelled upgrade cannot be joined, so a retry waits for it to end
	// instead of succeeding.
	t.Run("cancelled", func(t *testing.T) {
		const id = "retry-cancelled"
		state, request, _ := setup(t, id, false)
		race := &upgradeRetryRace{t: t, state: state, id: id, request: request, cancelled: true}
		race.run(func() {})
		if race.bAnswered != nil {
			t.Errorf("retry B answered %v while the cancelled upgrade still ran", *race.bAnswered)
		}
		if race.bPassed.Load() == 0 {
			t.Error("retry B never reached admission")
		}
		if race.b == nil {
			t.Errorf("retry A answered %v; retry B answered %v", race.a, race.b)
		}
		ended(t, state, id)
	})
}

func TestUpgradeRecoveryOffers(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const id = "session-1"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateError)
	plan := targets.ContainerUpgradeTestPlan(id)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	resumeMust(t, store.SaveSession(&session))
	state := testRuntimeState(t)
	var err error
	state.committed, err = store.SubscribeCommittedState()
	resumeMust(t, err)
	var capture, previous wiretypes.RuntimeProjection
	capture.Records.Insert(id, session)
	var prior *store.CommittedState
	read := func() wiretypes.SessionVerdict {
		current := state.committed.Borrow().State
		projectActivity(&capture, &previous, current, prior)
		previous, prior = capture, current
		return verdictOf(t, &capture, id)
	}
	if !read().Resume.Offered() {
		t.Fatal("expected initial resume")
	}
	plan.ImagePinReserved = true
	_, err = store.BeginContainerUpgrade(id, "upgrade-test", new(atomic.Bool), plan, nil)
	resumeMust(t, err)
	_, err = store.TryCommitContainerUpgrade(id, "upgrade-test", nil)
	resumeMust(t, err)
	check := func(label core.RecoveryHold) {
		t.Helper()
		v := read()
		caps := viewerCapabilities(&server.ViewerSession{Verdict: v}, nil, nil, nil)
		if v.ContainerUpgrade != label || caps.RetryContainerUpgrade != (label == core.RecoveryHoldCommittedUpgrade) || !caps.Destroy || caps.Restart || caps.MoveSession || caps.Suspend || caps.ContainerSettings {
			t.Errorf("%s: got disposition %s, capabilities %+v", label, v.ContainerUpgrade, caps)
		}
		if v.Resume.Offered() || v.RecoveryAvailable {
			t.Errorf("%s: Resume=%v RecoveryAvailable=%v", label, v.Resume, v.RecoveryAvailable)
		}
	}
	session.State = core.SessionStateRunning
	resumeMust(t, store.SaveSession(&session))
	capture.Records.Insert(id, session)
	check("committed")

	// Retirement holds the upgrade once the session is in Error.
	session.State = core.SessionStateError
	resumeMust(t, store.SaveSession(&session))
	capture.Records.Insert(id, session)
	check("committed")
	env, err := store.SessionEnvironment(id)
	resumeMust(t, err)
	_, _, err = store.BeginEnvironmentRetirement(env.ID)
	resumeMust(t, err)
	check("held")
}

// #3281: teardown can fail after Destroy took ownership even without an upgrade.
func TestFailedDestroyBlocksRecovery(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const id = "failed-destroy"
	var capture wiretypes.RuntimeProjection
	for _, key := range []string{id, "refused-destroy", "retiring"} {
		session := runtimeTestSession(key, core.DefaultWorkspaceID, core.SessionStateError)
		session.Target = core.TargetLocatorLocalPodman{ContainerID: targets.ContainerUpgradeTestPlan(key).Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		resumeMust(t, store.SaveSession(&session))
		switch key {
		case id:
			_, err := store.BeginSessionDestroy(key)
			resumeMust(t, err)
		case "retiring":
			env, err := store.SessionEnvironment(key)
			resumeMust(t, err)
			_, _, err = store.BeginEnvironmentRetirement(env.ID)
			resumeMust(t, err)
		}
		if key != "retiring" {
			loaded, err := controller.ControllerLoad()
			resumeMust(t, err)
			if key == id {
				loaded.SettleFailedDestroy(key)
			}
			_, err = loaded.RecordFailedClose(key, core.SessionFailureDestruction, core.SessionFailureDestruction.PrefixWords(), nil)
			resumeMust(t, err)
		}
		record := resumeDurableRecord(t, key)
		if record.State != core.SessionStateError {
			t.Fatalf("%s state = %v, want Error", key, record.State)
		}
		capture.Records.Insert(key, *record)
	}
	state := testRuntimeStateLoadingTheStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	projectActivity(&capture, &wiretypes.RuntimeProjection{}, committed.Borrow().State, nil)
	for _, key := range []string{"refused-destroy", "retiring"} {
		if !verdictOf(t, &capture, key).Resume.Offered() {
			t.Errorf("%s should still offer Resume", key)
		}
	}
	v := verdictOf(t, &capture, id)
	caps := viewerCapabilities(&server.ViewerSession{Verdict: v}, nil, nil, nil)
	if !v.FailedDestroy || v.ContainerUpgrade != core.RecoveryHoldNone || v.Resume.Offered() || v.RecoveryAvailable || caps.Resume || caps.Restart || caps.Suspend || caps.MoveSession || caps.RetryContainerUpgrade || !caps.Destroy {
		t.Errorf("failed destroy offers Resume=%v recovery=%v capabilities=%+v", v.Resume, v.RecoveryAvailable, caps)
	}
	const command = "mj destroy --session " + id
	before := resumeDurableRecord(t, id)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	preflight, err := backend.PreflightResume(t.Context(), id, nil, before.TargetTemplateID)
	if unavailable, ok := preflight.Value.(server.PreflightResumeUnavailable); err != nil || preflight.Failed || !ok || !strings.Contains(unavailable.Detail, command) {
		t.Errorf("resume preflight = %+v, error %v, want unavailable with %q", preflight, err, command)
	}
	_, repoErr := state.ResumeRepositoryPreflight(t.Context(), client.ResumeRepositoryPreflightRequest{SessionID: id, TargetID: before.TargetTemplateID})
	_, previewErr := state.PreviewContainerUpgrade(t.Context(), id)
	for op, err := range map[string]error{
		"upgrade preview": previewErr,
		"upgrade": state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
			Selection:                    core.ContainerUpgradePreview{SessionID: id, Available: true},
			AcknowledgeWritableLayerLoss: true,
		}),
		"repository preflight": repoErr,
		"resume":               state.ResumeSession(t.Context(), client.ResumeSessionRequest{SessionID: id, WorkspaceID: before.WorkspaceID, ProfileID: before.LastProfile, TargetTemplateID: before.TargetTemplateID}),
		"restart":              state.RestartSession(t.Context(), id, false),
	} {
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(refusal.Message(), command) {
			t.Errorf("%s = %v, want final precondition refusal with %q", op, err, command)
		}
	}
}

// The worker must remain observable while the engine prepares an image (#2289).
func checkUpgradeObservation(t *testing.T, state *RuntimeState, id string) {
	t.Helper()
	attempt, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkWorkerObservation)
	if refusal != nil {
		t.Errorf("worker observation refused during image preparation: %+v", refusal)
		return
	}
	defer attempt.Release()
	permit, err := store.WorkerPermitAcquire(t.Context(), id, attempt)
	if err != nil {
		t.Errorf("worker permit during image preparation: %v", err)
		return
	}
	permit.Release()
}

func TestContainerUpgradePullAllowsObservation(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const id = "upgrade-pull"
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	core.InstallScriptOnlyFake(dir, "podman", `#!/bin/sh
cd "${0%/*}" || exit 1
case "$1 $2" in
    "pull "*) echo "$*" >>pulls; `+core.TestShellWait(t, "[ -f stall ]")+` ;;
    "image inspect") echo sha256:pulled ;;
    "image tag"|"run --rm") exit 0 ;;
    "container inspect") touch inspecting; `+core.TestShellWait(t, "[ ! -f finish ]")+`; echo "stop before replacement" >&2; exit 1 ;;
    *) exit 1 ;;
esac
`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	resumeMust(t, os.WriteFile(path("stall"), nil, 0600))
	plan := targets.ContainerUpgradeTestPlan(id)
	plan.PreparedImage = nil
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	resumeMust(t, store.SaveSession(&session))
	_, err := store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil)
	resumeMust(t, err)
	state := testRuntimeStateLoadingTheStore(t)
	request := core.ContainerUpgradeRequest{
		Selection:                    retainedUpgradePreview(&plan, session),
		AcknowledgeWritableLayerLoss: true,
	}
	resumeMust(t, state.UpgradeContainer(t.Context(), request))
	defer func() {
		_ = os.Remove(path("stall"))
		resumeMust(t, os.WriteFile(path("finish"), nil, 0600))
		startupTestWaitUntil(t, daemonTestWait, "upgrade to end", func() bool { return !fencedLifecycleRunning(state, id) })
	}()
	waitFor := func(name string) {
		t.Helper()
		startupTestWaitUntil(t, daemonTestWait, name, func() bool {
			_, err := os.Stat(path(name))
			return err == nil || !fencedLifecycleRunning(state, id)
		})
		if _, err := os.Stat(path(name)); err != nil {
			t.Fatal(err)
		}
	}
	waitFor("pulls")
	intent, err := store.LoadSessionRestart(id)
	resumeMust(t, err)
	if intent == nil || intent.ContainerUpgrade == nil || !intent.ContainerUpgrade.ImagePinReserved || intent.ContainerUpgrade.PreparedImage != nil {
		t.Fatalf("expected a reserved pin before pulling: %+v", intent)
	}
	checkUpgradeObservation(t, state, id)
	resumeMust(t, os.Remove(path("stall")))
	waitFor("inspecting")
	if refusal := state.sessionGate().BackgroundRefusal(id, core.BackgroundWorkWorkerObservation); refusal == nil || !refusal.WorkerOwned {
		t.Errorf("source inspection did not reclaim the worker: %+v", refusal)
	}
	intent, err = store.LoadSessionRestart(id)
	resumeMust(t, err)
	if intent == nil || intent.ContainerUpgrade == nil || intent.ContainerUpgrade.PreparedImage == nil || *intent.ContainerUpgrade.PreparedImage != "sha256:pulled" {
		t.Errorf("missing durable pulled image: %+v", intent)
	}
	pulls, err := os.ReadFile(path("pulls"))
	resumeMust(t, err)
	if string(pulls) != "pull "+plan.TargetImage+"\n" {
		t.Errorf("unexpected pulls: %s", pulls)
	}
}
