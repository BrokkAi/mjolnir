// Port of the tests of mj-daemon/src/daemon/tests.rs at 17251-17524 (dmn-t):
// a sub-agent whose start fails after its registration, lifecycle requests
// that retry or replay a completed request, and a Suspend whose client
// disconnects during its checkpoint, with the test-only controller loader
// `failing_controller_loader` and its switch `FAIL_CONTROLLER_RELOAD`.

package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// failControllerReload is `FAIL_CONTROLLER_RELOAD`: it makes
// failingControllerLoader fail, as a store that cannot be read after a
// registration committed would.
var failControllerReload atomic.Bool

// failingControllerLoader is `failing_controller_loader`.
func failingControllerLoader() (controller.Controller, error) {
	if failControllerReload.Load() {
		return controller.Controller{}, errors.New("injected controller reload failure")
	}
	return controller.ControllerLoad()
}

// A failure after the registration committed must not leave the child
// `Provisioning` with nothing to start it: it becomes `Error`, for an
// ordinary child and for the oracle, whose one-live-oracle rule would
// otherwise refuse every later question.
func TestAFailureAfterASubAgentRegistersMovesItToError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	const child = "MJ_TEST_SUBAGENT_START_FAILURE"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "subagent-start-failure").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	project := t.TempDir()
	output, err := core.RunWithInput(exec.Command("git", "-C", project, "init", "-b", "main"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("git init: %s", output.Stderr)
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(project, "codex-home"))
		config.Targets["localhost"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	const parentID = "0123456789abcdef0123456789abcdef"
	workspace, err := store.CreateWorkspace("Sub-agent start failure")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "localhost"
	parent.ProjectDirectory = &project
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: false}
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(parentID)}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}

	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatalf("remote manager: %v", err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), nil, failingControllerLoader)
	request := func(kind core.SubagentKind, requestKey string) sessiontypes.RegisterSubagentRequest {
		model := "model"
		category := map[core.SubagentKind]string{
			core.SubagentKindOracle:   "oracle",
			core.SubagentKindReviewer: "reviewer",
			core.SubagentKindWorker:   "straightforward",
		}[kind]
		return sessiontypes.RegisterSubagentRequest{
			SpawnWorktree:       nil,
			NoGithubCredentials: false,
			Kind:                kind,
			Orchestrator:        false,
			ReviewerLaunch:      nil,
			ParentSessionID:     parentID,
			TaskName:            "task",
			ProfileID:           "codex",
			Model:               &model,
			Effort:              nil,
			FastMode:            false,
			WorkingDirectory:    "",
			InitialPrompt:       "Question:\nWhich option?",
			RequestKey:          requestKey,
			ReportRoot:          nil,
			Category:            category,
		}
	}

	failControllerReload.Store(true)
	for _, attempt := range []struct {
		kind       core.SubagentKind
		requestKey string
	}{
		{core.SubagentKindOracle, "first-question"},
		{core.SubagentKindWorker, "first-spawn"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		_, err := state.StartSubagentSession(ctx, request(attempt.kind, attempt.requestKey))
		cancel()
		if err == nil {
			t.Fatalf("%v: the sub-agent started although the controller could not be reloaded", attempt.kind)
		}
		if message := errorChainText(err); !strings.Contains(message, "injected controller reload failure") {
			t.Fatalf("%v: %s", attempt.kind, message)
		}
		stored, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		var relation *core.SubagentMetadata
		for candidate := range stored.Subagents.Values() {
			if candidate.Kind == attempt.kind {
				relation = candidate
				break
			}
		}
		if relation == nil {
			t.Fatalf("%v registration committed", attempt.kind)
		}
		session, found := stored.Sessions.Get(relation.ChildSessionID)
		if !found {
			t.Fatalf("%v: the child %s is not stored", attempt.kind, relation.ChildSessionID)
		}
		if session.State != core.SessionStateError {
			t.Fatalf("%v: the child is %v, want Error", attempt.kind, session.State)
		}
		if session.LastError == nil || !strings.Contains(*session.LastError, "injected controller reload failure") {
			t.Fatalf("%v: last error = %v", attempt.kind, session.LastError)
		}
		// The report directory committed with the registration.
		report, err := store.LoadSubagentReport(relation.ChildSessionID)
		if err != nil {
			t.Fatal(err)
		}
		if report.ReportDir == nil {
			t.Fatalf("%v: the registration committed no report directory", attempt.kind)
		}
	}
	failControllerReload.Store(false)

	// The failed oracle no longer blocks the next question's oracle.
	next, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := next.RegisterSubagent(request(core.SubagentKindOracle, "second-question")); err != nil {
		t.Fatalf("a fresh oracle may register once the failed one is in Error: %v", err)
	}
}

// Selection keys join running work; durable caller keys also replay completion.
func TestFreshLifecycleRetriesReplaceCompletedResultsButReplaysKeepThem(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	key := "confirmed-selection"
	first, err := state.admitPreparedLifecycle(ctx, "retry-session", lifecycleKindSuspend,
		lifecycleStartRequest(key, nil, nil), nil,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return nil, errors.New("injected operation failure")
		})
	if err != nil {
		t.Fatal(err)
	}
	old := first.receipt
	if _, err := runtimeStateWaitLifecycleResult(ctx, first.result); err == nil {
		t.Fatal("the failing lifecycle reported success")
	}
	replay, err := state.startOrJoinLifecycleWithKey(ctx, old.SessionID, lifecycleKindSuspend, nil, &key,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			t.Error("replay started duplicate work")
			return nil, errors.New("replay started duplicate work")
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, replay); err == nil {
		t.Fatal("the replayed lifecycle did not report the completed failure")
	}
	release := async.NewNotify()
	next, err := state.admitPreparedLifecycle(ctx, old.SessionID, lifecycleKindSuspend,
		lifecycleStartRequest(key, nil, nil), nil,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := release.Notified(ctx); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if next.receipt.OperationID == old.OperationID {
		t.Fatalf("a fresh request kept the completed operation %s", old.OperationID)
	}
	if _, err := state.admitPreparedLifecycle(ctx, old.SessionID, lifecycleKindSuspend,
		lifecycleStartRequest("different-checkpoint", nil, nil).automatic(), nil,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			t.Error("changed selections were admitted concurrently")
			return nil, errors.New("changed selections were admitted concurrently")
		}); err == nil {
		t.Fatal("a changed selection was admitted beside the running one")
	}
	completion, err := state.waitSessionLifecycle(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, unavailable := completion.(client.LifecycleCompletionLifecycleObservationUnavailable); !unavailable {
		t.Fatalf("completion = %#v, want an unavailable observation", completion)
	}
	release.NotifyOne()
	if _, err := runtimeStateWaitLifecycleResult(ctx, next.result); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1507: the initiating terminal waited through checkpoint and target retirement.
func TestSuspendAcceptanceSurvivesClientDisconnectDuringCheckpoint(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	reached := make(chan struct{})
	continueCapture := make(chan struct{})
	started, err := state.admitPreparedLifecycle(ctx, "session-1", lifecycleKindSuspend,
		lifecycleStartRequest("final-sync", nil, nil), nil,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(reached)
			select {
			case <-continueCapture:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	receipt := started.receipt
	// The initiating client goes away: it drops the result it was waiting on.
	started.result.Close()
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("the checkpoint never started")
	}
	// This synthetic lifecycle has not persisted a suspension intent.
	if state.CloseIsRequested("session-1") {
		t.Fatal("the synthetic Suspend registered a close it never persisted")
	}
	type completed struct {
		completion client.LifecycleCompletion
		err        error
	}
	completion := make(chan completed, 1)
	go func() {
		observed, err := state.waitSessionLifecycle(ctx, receipt)
		completion <- completed{observed, err}
	}()
	select {
	case early := <-completion:
		t.Fatalf("the observation finished before the checkpoint did: %+v", early)
	case <-time.After(100 * time.Millisecond):
	}
	close(continueCapture)
	select {
	case done := <-completion:
		if done.err != nil {
			t.Fatal(done.err)
		}
		if _, isDone := done.completion.(client.LifecycleCompletionDone); !isDone {
			t.Fatalf("completion = %#v, want Done", done.completion)
		}
	case <-ctx.Done():
		t.Fatal("the observation did not finish after the checkpoint")
	}
	if state.CloseIsRequested("session-1") {
		t.Fatal("the finished Suspend still holds the session's close")
	}
}
