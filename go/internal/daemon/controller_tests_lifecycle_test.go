// Port of mj-daemon/src/controller_tests/lifecycle.rs: tests of
// `mj_controller::controller::lifecycle` whose checks reach into the daemon
// layer, so they live in mj-daemon. The fixtures come from
// go/internal/controller/controller_lifecycle_test_fixtures.go.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// controllerTestsLifecycleModule is `module_path!()` of
// controller_tests/lifecycle.rs.
const controllerTestsLifecycleModule = "mj_daemon::controller_tests::lifecycle"

// controllerTestsIsolatedStore runs the calling test alone in a child with its
// own store, the variable `child` telling the child from the parent, and
// reports whether the caller is that child (the caller returns when it is
// not). In the child it also installs the database writer, which goes when the
// test ends (Rust: `in_isolated_store_at`, or the test's own `IsolatedTest`
// re-run, then `install_isolated_test_writer`).
func controllerTestsIsolatedStore(t *testing.T, module string, child string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(module, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return false
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	})
	return true
}

// pausedRecoveryExecutor is `PausedRecovery`: the liveness probe waits for the
// test to release it, and the restart records that it ran.
type pausedRecoveryExecutor struct {
	core.CommandExecutorDefaults
	t         *testing.T
	sessionID string
	entered   chan struct{}
	release   chan struct{}
	restarted atomic.Bool
	launch    worker.LaunchRecord
}

func (p *pausedRecoveryExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (p *pausedRecoveryExecutor) CancellationRequestedWithoutDeadline() bool {
	return p.CancellationRequested()
}

func (p *pausedRecoveryExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *pausedRecoveryExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return p.ExecuteWithStdin(command, input)
}

func (p *pausedRecoveryExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !strings.Contains(strings.Join(command.Args, " "), "publish-launch") {
		return p.Execute(command)
	}
	settings, err := io.ReadAll(input)
	if err != nil || string(settings) != `{}` {
		return core.CommandOutput{}, errors.New("fixture received wrong launch settings")
	}
	intent, err := store.LoadWorkerRestart(p.sessionID)
	if err != nil || intent == nil {
		return core.CommandOutput{}, errors.New("fixture missing restart intent")
	}
	p.launch = worker.LaunchRecord{Revision: 1, OperationID: intent.OperationID, State: worker.LaunchPending, BuildID: core.WorkerBuildID(), BootInputs: "/fixture-boot"}
	return core.CommandOutput{Stdout: []byte("published")}, nil
}

func (p *pausedRecoveryExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *pausedRecoveryExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *pausedRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(command.Args, " ")
	if strings.Contains(args, "finish-cutover") {
		return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
	}
	if command.Purpose == "inspect worker launch state" {
		return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, nil
	}
	if strings.Contains(args, "read-launch") {
		data, err := json.Marshal(p.launch)
		return core.CommandOutput{Stdout: data}, err
	}
	if strings.Contains(args, "build-id") {
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	}
	if command.Program == "probe" {
		p.entered <- struct{}{}
		select {
		case <-p.release:
		case <-time.After(5 * time.Second):
			p.t.Errorf("the probe was never released")
			return core.CommandOutput{}, errors.New("the probe was never released")
		}
	} else {
		if command.Purpose != "start detached Mjolnir worker" {
			p.t.Errorf("command = %v, want fenced worker start", command)
		}
		if !strings.Contains(args, p.launch.OperationID) || !strings.Contains(args, p.launch.BootInputs) || !strings.Contains(args, "--launch-revision") {
			p.t.Errorf("start lacks published launch identity: %v", command.Args)
		}
		state, err := store.LoadState()
		if err != nil {
			p.t.Errorf("load the durable state: %v", err)
			return core.CommandOutput{}, err
		}
		if got := state.Sessions.Index(p.sessionID).State; got != core.SessionStateClosing {
			p.t.Errorf("recovery must finish before destruction is persisted: state = %v", got)
		}
		p.restarted.Store(true)
	}
	return core.CommandOutput{Status: 0, Stdout: []byte("dead\n"), Stderr: []byte{}}, nil
}

// deferredCleanupStatuses is `DeferredCleanupExecutor { statuses: Mutex::new(vec![..]) }`.
func deferredCleanupStatuses(statuses ...int32) *controller.DeferredCleanupExecutor {
	executor := &controller.DeferredCleanupExecutor{}
	executor.Statuses.With(func(queued *[]int32) { *queued = statuses })
	return executor
}

// Hard-won: ce3218ad: destroy raced recovery and failed cleanup could restart the target
//
// Rust re-runs the test in a second child named after the controller crate's
// module (`controller::lifecycle::tests::...`), of which mj-daemon's binary has
// no test, so its body never runs there; here the body runs in the isolated
// child.
func TestDestructionWaitsForRecoveryAndFailedCleanupNeverRestartsTheTarget(t *testing.T) {
	if !controllerTestsIsolatedStore(t, controllerTestsLifecycleModule, controller.IsolatedStoreChild) {
		return
	}
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := controller.WriteCheckpointGateArchive(directory, sessionID, 7)
	ctl := controller.StoppedPodmanCleanupController(sessionID)
	record := ctl.State.Sessions.GetMut(sessionID)
	record.State = core.SessionStateClosing
	archive := core.DeepClone(checkpointMetadata)
	record.Checkpoint = &archive
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	locator, err := targets.BackendLocator(record.Target, record, &ctl.Config)
	if err != nil {
		t.Fatal(err)
	}
	root, err := core.WorkerRoot(&locator, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  record.Target,
		LaunchLocator: locator,
		LaunchRoot:    root,
		Target:        nil,
		Workspace:     nil,
		ExitRecord:    nil,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("probe", nil)),
		BinaryRefresh: nil,
		LaunchRefresh: &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte(`{}`)},
		Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
			Description: "restart worker",
			Commands:    []core.CommandSpec{core.NewCommandSpec("restart", nil)},
		}),
	}
	recovery := &pausedRecoveryExecutor{
		t:         t,
		sessionID: sessionID,
		entered:   make(chan struct{}, 1),
		release:   make(chan struct{}, 1),
	}
	persisted := make(chan core.SessionState, 8)

	type recovered struct {
		outcome sessionruntime.WorkerRecoveryOutcome
		err     error
	}
	recovering := make(chan recovered, 1)
	go func() {
		outcome, err := sessionruntime.RecoverWorkerControlled(t.Context(), plan, false, &sessionID, recovery)
		recovering <- recovered{outcome, err}
	}()
	select {
	case <-recovery.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the recovery never reached its liveness probe")
	}
	type closed struct {
		destroyed bool
		err       error
	}
	closing := make(chan closed, 1)
	go func() {
		controller.PersistControllerFixture(&ctl)
		result := store.WorkerTestScope(t.Context(), sessionID, func(ctx context.Context) closed {
			destroyed, err := ctl.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata,
				deferredCleanupStatuses(125),
				func(record *core.SessionRecord) error {
					if !recovery.restarted.Load() {
						t.Errorf("the destruction was persisted before the recovery restarted the worker")
					}
					if err := store.SaveLifecycleSession(record); err != nil {
						return err
					}
					persisted <- record.State
					return nil
				})
			return closed{destroyed, err}
		})
		closing <- result
	}()
	select {
	case state := <-persisted:
		t.Fatalf("destruction was persisted (%v) while the recovery was still running", state)
	case <-time.After(50 * time.Millisecond):
	}
	recovery.release <- struct{}{}
	select {
	case result := <-recovering:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.outcome.Kind != sessionruntime.WorkerRecoveryOutcomeKindRestartedDead {
			t.Fatalf("recovery = %+v, want restarted dead", result.outcome)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the recovery never finished")
	}
	select {
	case result := <-closing:
		if result.err == nil {
			t.Fatalf("called `Result::is_err()` on an `Ok(%v)` value", result.destroyed)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the destruction never finished")
	}

	select {
	case state := <-persisted:
		if state != core.SessionStateDestroying {
			t.Fatalf("persisted state = %v, want destroying", state)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the destruction was never persisted")
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Sessions.Index(sessionID).State; got != core.SessionStateDestroying {
		t.Fatalf("durable state = %v, want destroying", got)
	}
	retained := ctl.State.Sessions.Index(sessionID).Checkpoint
	if retained == nil || !reflect.DeepEqual(*retained, checkpointMetadata) {
		t.Fatalf("checkpoint = %+v, want %+v", retained, checkpointMetadata)
	}
	// An empty executor panics if a stale retry attempts any target command.
	for range 3 {
		if targets := DashboardWorkerTargets(&ctl); len(targets) != 0 {
			t.Fatalf("worker targets = %+v, want none", targets)
		}
		outcome, err := sessionruntime.RecoverWorkerControlled(t.Context(), plan, true, &sessionID, deferredCleanupStatuses())
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Kind != sessionruntime.WorkerRecoveryOutcomeKindSuppressed {
			t.Fatalf("recovery = %+v, want suppressed", outcome)
		}
	}
	controller.PersistControllerFixture(&ctl)
	retried := store.WorkerTestScope(t.Context(), sessionID, func(ctx context.Context) closed {
		destroyed, err := ctl.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata,
			deferredCleanupStatuses(0), store.SaveLifecycleSession)
		return closed{destroyed, err}
	})
	if retried.err != nil {
		t.Fatal(retried.err)
	}
	if !retried.destroyed {
		t.Fatal("the retried destruction did not finish")
	}
	state, err = store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Sessions.Index(sessionID).State; got != core.SessionStateStopped {
		t.Fatalf("durable state = %v, want stopped", got)
	}
	sha, err := checkpoint.CheckpointSha256(checkpointMetadata.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha != checkpointMetadata.Sha256 {
		t.Fatalf("archive sha256 = %s, want %s", sha, checkpointMetadata.Sha256)
	}
}

func TestFailedSuspensionReplacesStaleInternalErrorAndPreservesRecoveryData(t *testing.T) {
	if !controllerTestsIsolatedStore(t, controllerTestsLifecycleModule, "MJ_TEST_SUSPENSION_ERROR_CHILD") {
		return
	}
	root := t.TempDir()
	id := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := controller.WriteCheckpointGateArchive(root, id, 7)
	ctl := controller.StoppedPodmanCleanupController(id)
	record := ctl.State.Sessions.GetMut(id)
	record.State = core.SessionStateRunning
	staleError := "old transport error with secret details"
	record.LastError = &staleError
	archive := core.DeepClone(checkpointMetadata)
	record.Checkpoint = &archive
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	target := core.DeepClone(record.Target)
	reason := core.CloseFailurePrefix + "; see reference suspension-test"
	recorded, err := ctl.RecordFailedClose(id, core.SessionFailureClose, l10n.Msg("%s", reason), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !recorded {
		t.Fatal("the failed close was not recorded")
	}
	restored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	restoredRecord := restored.Sessions.Index(id)
	if public, ok := restoredRecord.PublicError(); !ok || public != reason {
		t.Fatalf("public error = %q (%v), want %q", public, ok, reason)
	}
	if restoredRecord.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want running", restoredRecord.State)
	}
	if !reflect.DeepEqual(restoredRecord.Target, target) {
		t.Fatalf("target = %+v, want %+v", restoredRecord.Target, target)
	}
	if restoredRecord.Checkpoint == nil || !reflect.DeepEqual(*restoredRecord.Checkpoint, checkpointMetadata) {
		t.Fatalf("checkpoint = %+v, want %+v", restoredRecord.Checkpoint, checkpointMetadata)
	}
	if _, err := os.Stat(checkpointMetadata.ArchivePath); err != nil {
		t.Fatalf("the checkpoint archive is gone: %v", err)
	}
	snapshot := server.ViewerSnapshotFromConfigState(&ctl.Config, &restored, 1)
	var first *server.ViewerSession
	for row := range snapshot.Sessions.Iter() {
		first = row
		break
	}
	if first == nil {
		t.Fatal("the snapshot has no sessions")
	}
	if first.LaunchError == nil || *first.LaunchError != reason {
		t.Fatalf("launch error = %v, want %q", first.LaunchError, reason)
	}
}
