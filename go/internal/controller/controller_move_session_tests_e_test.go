// Port of the end of mj-controller/src/controller/move_session/tests.rs: the
// recovered parked Moves, the missing-session outcome, the remote source-stop
// probes and the legacy cancelled source stop (Rust lines 4650-4752 and
// 5575-5930). The source-stop quiescence test of lines 4753-5573 is in
// controller_move_session_tests_e_stop_test.go.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The Rust module path of these tests, which names the exact child.
const teModulePath = "controller::move_session::tests"

// teInChild runs the calling test alone in an exact child for each of values,
// with its own store and the marker set to the value (Rust:
// `IsolatedTest::new(test_name(module_path!(), name)).env(MARKER, value)
// .isolated_store(dir).run()`), and reports whether this is that child.
// configure adds the environment of one value to the child.
func teInChild(t *testing.T, marker string, values []string, configure func(test *targets.IsolatedTest, root string, value string)) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	testName := t.Name()
	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			test := targets.NewIsolatedTest(targets.TestName(teModulePath, testName)).
				Env(marker, value).
				IsolatedStore(root)
			if configure != nil {
				configure(test, root, value)
			}
			runIsolatedChild(t, test)
		})
	}
	return false
}

// teTimeout is `tokio::time::timeout(limit, future).await.unwrap()`: the work
// runs under a context that ends at the limit, and the test fails when it has
// not returned by then.
func teTimeout[T any](t *testing.T, limit time.Duration, message string, work func(ctx context.Context) (T, error)) (T, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := work(ctx)
		done <- outcome{value, err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-time.After(limit + 5*time.Second):
		t.Fatalf("%s: timed out after %v", message, limit)
	}
	panic("unreachable")
}

// teRecoveredParkedMoveCase is `recovered_parked_move_case`.
func teRecoveredParkedMoveCase(t *testing.T, kind ParkedMoveCase) {
	t.Helper()
	const marker = "MJ_TEST_REVIEW_PARKED_MOVE"
	if _, ok := os.LookupEnv(marker); !ok {
		// Rust runs the local bare placement, on Unix only.
		for _, placement := range parkPlacements() {
			directory := t.TempDir()
			workerSource := filepath.Join(directory, "worker-source")
			requireNoError(t, os.WriteFile(workerSource, []byte(core.WorkerBuildStamp()), 0o666))
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(teModulePath, t.Name())).
				Env(marker, "1").
				Env(subagentParkPlacementKey, string(placement)).
				Env("MJ_WORKER_BINARY", workerSource).
				Env("MJ_INSTANCE", "review-parked-move").
				IsolatedStore(directory))
		}
		return
	}
	parkedMoveCase(t, kind)
}

func TestRecoveredParkedMoveStartsPendingDeadBootBeforeCompletion(t *testing.T) {
	teRecoveredParkedMoveCase(t, ParkedMoveCaseDeadBoot)
}

func TestRecoveredParkedMoveObservesPendingLiveBootWithoutRestarting(t *testing.T) {
	teRecoveredParkedMoveCase(t, ParkedMoveCaseLiveBoot)
}

func TestParkedMoveSubmitsSavedQuotaContinuationBeforeCompletion(t *testing.T) {
	teRecoveredParkedMoveCase(t, ParkedMoveCaseQuota)
}

func TestRecoveredParkedMoveSubmitsSavedQuotaContinuationBeforeCompletion(t *testing.T) {
	teRecoveredParkedMoveCase(t, ParkedMoveCaseRecoveredQuota)
}

func TestMoveOutcomeMissingSessionReturnsError(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	if !teInChild(t, "MJ_MOVE_MISSING_OUTCOME_CHILD", []string{"1"}, func(test *targets.IsolatedTest, root string, value string) {
		// `isolated_test_child` gives the child the test worker binary.
		test.Env("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	}) {
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("missing-outcome")
	operation := SourceRecoveryOperation(&session)
	controller := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	finalize := func() error {
		t.Helper()
		_, err := controller.FinishMoveResult(
			&operation,
			async.Result[struct{}]{Err: errors.New("recovery session is missing")},
			core.ProcessExecutor{},
		)
		if err == nil {
			t.Fatal("finish_move_result succeeded")
		}
		return err
	}
	if text := alternateErrorText(finalize()); !strings.Contains(text, "Move session disappeared") {
		t.Fatalf("%s", text)
	}

	requireNoError(t, store.SaveSession(&session))
	if text := alternateErrorText(finalize()); !strings.Contains(text, "Move session missing from controller") {
		t.Fatalf("%s", text)
	}
}

func TestRecoverMoveSourceStopRemoteProbeYieldsAdmission(t *testing.T) {
	skipLocalBareOnWindows(t)
	teSourceStopRemoteProbeCase(t, false, false)
}

func TestRestartRetainedMoveSourceRemoteProbeYieldsAdmission(t *testing.T) {
	skipLocalBareOnWindows(t)
	teSourceStopRemoteProbeCase(t, true, false)
}

func TestRestartRetainedParkedMoveStopsCheckpointWorkerBeforePublishing(t *testing.T) {
	skipLocalBareOnWindows(t)
	teSourceStopRemoteProbeCase(t, true, true)
}

func TestParkedMoveContinuesCaptureAfterInterruptedClosing(t *testing.T) {
	skipLocalBareOnWindows(t)
	teSourceStopRemoteProbeCase(t, true, true)
}

// teRemoteProbe is the executor of `source_stop_remote_probe_case`: it
// answers the remote probes of a source stop and checks that each one runs
// while the Move has yielded daemon admission.
type teRemoteProbe struct {
	core.CommandExecutorDefaults
	t            *testing.T
	active       atomic.Bool
	begun        atomic.Int64
	ended        atomic.Int64
	applies      atomic.Int64
	loads        atomic.Int64
	origin       bool
	livenessMode bool
	liveness     atomic.Int64
	checkout     string
	parked       bool
	stopped      bool
	cleared      bool
}

func teProbeFrame(name string, value string, status uint8) string {
	return fmt.Sprintf("__mj_probe_begin__ %s.stderr\n\n__mj_probe_end__\n__mj_probe_begin__ %s.stdout\n%s\n__mj_probe_end__\n__mj_probe_status__ %s %d\n",
		name, name, value, name, status)
}

func (p *teRemoteProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if p.parked {
		switch command.Purpose {
		case "stop Mjolnir worker daemon", "clear worker suspend records":
			// Nothing but daemon shutdown ends these: they have no deadline.
			if !command.IsShutdownOnly() {
				p.t.Errorf("%s stops for more than daemon shutdown", command.Purpose)
			}
		}
		switch command.Purpose {
		case "stop Mjolnir worker daemon":
			record, err := store.LoadSessionRecord(core.LatchRelaySession)
			if err != nil || record == nil || record.State != core.SessionStateClosing {
				p.t.Errorf("worker stopped after parked publication: record=%+v err=%v", record, err)
			}
			p.stopped = true
			return core.CommandOutput{Status: 0}, nil
		case "clear worker suspend records":
			for _, name := range allSuspendWireFiles {
				if !strings.Contains(strings.Join(command.Args, " "), name) {
					p.t.Errorf("suspend cleanup omitted %s", name)
				}
			}
			record, err := store.LoadSessionRecord(core.LatchRelaySession)
			if err != nil || record == nil || record.State != core.SessionStateParked || !p.stopped {
				p.t.Errorf("suspend records cleared before stop and parked publication: record=%+v err=%v", record, err)
			}
			p.cleared = true
			return core.CommandOutput{Status: 0}, nil
		}
	}
	var stdout string
	operation := "test-stop"
	if p.parked {
		operation = "parked-origin-delta-suspend-test"
	}
	switch {
	case command.Purpose == "read suspend acceptance and checkout origins":
		if !p.active.Load() {
			p.t.Error("remote applicability probe held admission")
		}
		p.applies.Add(1)
		if p.origin {
			stdout = teProbeFrame("accepted", strconv.Quote(operation), 0)
		} else {
			stdout = teProbeFrame("accepted", "", 44) + teProbeFrame("origin0", "", 1)
		}
	case command.Purpose == "read suspend acceptance, request and restart":
		if !p.active.Load() {
			p.t.Error("remote wire load held admission")
		}
		p.loads.Add(1)
		request := core.SuspendRequest{
			Operation: operation,
			Worker:    core.WorkerIdentity{Pid: 999_999_999, Start: 1},
			Checkout:  p.checkout,
		}
		encoded, err := core.SerdeJSON(request)
		if err != nil {
			return core.CommandOutput{}, err
		}
		stdout = teProbeFrame(core.WorkerSuspendAccepted, strconv.Quote(operation), 0) +
			teProbeFrame(core.WorkerSuspendRequest, string(encoded), 0) + teProbeFrame(core.WorkerSuspendRestart, "", 44)
	case command.Purpose == "probe Mjolnir worker daemon liveness" && p.livenessMode:
		if !p.active.Load() {
			p.t.Error("liveness probe held admission")
		}
		p.liveness.Add(1)
		stdout = "dead\n"
	default:
		return core.CommandOutput{}, fmt.Errorf("non-origin fallback reached: %s", command.Purpose)
	}
	return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
}

func (p *teRemoteProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *teRemoteProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.ExecuteCleanup(command)
}

func (p *teRemoteProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *teRemoteProbe) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *teRemoteProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *teRemoteProbe) CancellationRequestedWithoutDeadline() bool { return false }

func (p *teRemoteProbe) BeginResumableWork() error {
	if p.active.Swap(true) {
		p.t.Error("probe spans must not nest")
	}
	p.begun.Add(1)
	return nil
}

func (p *teRemoteProbe) EndResumableWork(string) error {
	if !p.active.Swap(false) {
		p.t.Error("resumable work ended without beginning")
	}
	ended := p.ended.Add(1)
	if p.origin && !p.parked && !(p.livenessMode && ended == 1) {
		return errors.New("injected readmission refusal")
	}
	return nil
}

func (p *teRemoteProbe) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func teSourceStopRemoteProbeCase(t *testing.T, restart bool, parked bool) {
	t.Helper()
	const child = "MJ_TEST_MOVE_REMOTE_PROBE_CHILD"
	modes := []string{"origin", "non_origin"}
	if restart {
		modes = []string{"origin", "liveness"}
	}
	if parked {
		modes = []string{"parked"}
	}
	if !teInChild(t, child, modes, nil) {
		return
	}
	mode := os.Getenv(child)
	livenessMode := mode == "liveness"
	origin := mode != "non_origin"
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		controller, channels, _ := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
		id := core.LatchRelaySession
		checkout := "/remote/origin/.mj/clones/" + id
		template := core.TargetTemplateSshBare{
			SSH: core.SshConnection{
				Host:         "test.example",
				User:         nil,
				IdentityFile: nil,
				ExtraArgs:    []string{},
			},
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: "/remote",
		}
		session := controller.State.Sessions.GetMut(id)
		session.TargetTemplateID = "remote"
		runtimeSettings := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtimeSettings
		workerID := id
		session.Target = core.TargetLocatorSshBare{Host: "test.example", Workspace: checkout, WorkerID: &workerID}
		session.ProjectDirectory = &checkout
		session.ManagedWorktree = &core.ManagedWorktree{
			SourceRepository:       "/remote/origin",
			SourceProjectDirectory: "/remote/origin",
			WorktreeRoot:           checkout,
			Branch:                 "main",
			BaseCommit:             nil,
			Kind:                   core.ManagedCheckoutKindClone,
			Target:                 core.ManagedWorktreeTargetSsh{Destination: "test.example", SSHArgs: []string{}},
		}
		requireNoError(t, store.SaveLifecycleSession(session))
		previous := *session
		if parked {
			previous.State = core.SessionStateParked
			// A rename while the Move yielded admission is the owner's write;
			// the rollback's pre-capture snapshot must not undo it.
			previous.Title = "title before the Move"
		}
		operation := SourceRecoveryOperation(session)
		controller.Config.Targets["remote"] = template
		admission := store.SessionAdmission(id)
		probe := &teRemoteProbe{
			t:            t,
			origin:       origin,
			livenessMode: livenessMode,
			checkout:     checkout,
			parked:       parked,
		}
		var err error
		if parked {
			var restarted bool
			restarted, err = store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (bool, error) {
				return controller.restartRetainedMoveSource(ctx, &admission, &operation, &previous, probe)
			})
			if err != nil || !restarted || !probe.stopped || !probe.cleared {
				t.Fatalf("parked rollback: restarted=%v stopped=%v cleared=%v err=%v", restarted, probe.stopped, probe.cleared, err)
			}
			if operation.Checkpoint != nil || operation.SourceSnapshot != nil {
				t.Fatal("fixture unexpectedly has a pinned capture")
			}
			generation, genErr := store.LoadSuspendGeneration(id)
			requireNoError(t, genErr)
			if generation != nil {
				t.Fatal("fixture unexpectedly has a suspend generation")
			}
			state := controller.State.Sessions.Index(id).State
			if !canResumeReconciledCapture(&operation, state, false) || core.RecoveryContinuationOf(&operation, state) != core.RecoveryContinuationResumeCapture {
				t.Fatalf("interrupted Closing did not continue parked capture: state=%v", state)
			}
			operation.CancellationRequested = true
			if canResumeReconciledCapture(&operation, state, false) {
				t.Fatal("cancelled move continued capture")
			}
			operation.CancellationRequested = false
			operation.InPlace = true
			if canResumeReconciledCapture(&operation, state, false) {
				t.Fatal("in-place move continued parked capture")
			}
			operation.InPlace = false
			failure := "source stop failed"
			operation.Error = &failure
			if canResumeReconciledCapture(&operation, state, false) {
				t.Fatal("failed move continued capture")
			}
			record, loadErr := store.LoadSessionRecord(id)
			if loadErr != nil || record == nil || record.State != core.SessionStateParked || !reflect.DeepEqual(record.Target, previous.Target) || record.Title != session.Title {
				t.Fatalf("parked source placement: record=%+v err=%v", record, loadErr)
			}
			return
		} else if restart {
			_, err = controller.restartRetainedMoveSource(ctx, &admission, &operation, &previous, probe)
		} else {
			err = controller.recoverMoveSourceStop(ctx, &admission, &operation, probe, &channels.Control)
		}
		if origin {
			if err == nil {
				t.Fatal("the source stop succeeded")
			}
			if text := alternateErrorText(err); !strings.Contains(text, "injected readmission refusal") {
				t.Fatalf("%s", text)
			}
		} else if err != nil {
			t.Fatalf("non-OriginDelta recovery must fall through after readmission: %s", alternateErrorText(err))
		}
		if got := probe.applies.Load(); got != 1 {
			t.Fatalf("applicability probes = %d, want 1", got)
		}
		wantLoads := int64(0)
		if origin {
			wantLoads = 1
		}
		if got := probe.loads.Load(); got != wantLoads {
			t.Fatalf("wire loads = %d, want %d", got, wantLoads)
		}
		if probe.begun.Load() != probe.ended.Load() {
			t.Fatalf("begun %d != ended %d", probe.begun.Load(), probe.ended.Load())
		}
		if livenessMode {
			if got := probe.liveness.Load(); got != 1 {
				t.Fatalf("liveness probes = %d, want 1", got)
			}
			if got := probe.begun.Load(); got != 2 {
				t.Fatalf("begun = %d, want 2", got)
			}
			if got := probe.ended.Load(); got != 2 {
				t.Fatalf("ended = %d, want 2", got)
			}
		} else if probe.begun.Load() < 1 {
			t.Fatalf("begun = %d, want at least 1", probe.begun.Load())
		}
		if probe.active.Load() {
			t.Fatal("the probe span is still open")
		}
		if origin {
			if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
				t.Fatalf("state = %v, want Closing", got)
			}
		}
	})
}

func TestLegacyCancelledSourceStopSettlesDeadAndLiveWorkers(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_CANCELLED_SOURCE"
	if !teInChild(t, child, []string{"dead", "live"}, func(test *targets.IsolatedTest, root string, value string) {
		test.Env("MJ_TEST_MOVE_RECOVERY_MODE", "legacy_disconnect").
			Env("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT", filepath.Join(root, "data", "workers", core.LatchRelaySession)).
			Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}) {
		return
	}
	dead := os.Getenv(child) == "dead"
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		if !dead {
			relayRoot := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")
			requireNoError(t, os.MkdirAll(relayRoot, 0o777))
			requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "test-native-not-ready"), []byte("not ready"), 0o666))
		}
		controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
		id := core.LatchRelaySession
		root := os.Getenv("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT")
		requireNoError(t, os.MkdirAll(root, 0o777))
		checkout := filepath.Join(root, "plain-checkout")
		requireNoError(t, os.MkdirAll(checkout, 0o777))
		session := controller.State.Sessions.GetMut(id)
		session.ProjectDirectory = &checkout
		session.ManagedWorktree = nil
		session.Checkpoint = nil
		requireNoError(t, store.SaveLifecycleSession(session))
		operation := SourceRecoveryOperation(session)
		operation.CancellationRequested = true
		operation.Checkpoint = nil
		if operation.InPlace || !operation.RetainsSourceEnvironment() {
			t.Fatal("the fixture Move does not retain its source environment")
		}
		requireNoError(t, store.SaveMoveOperation(&operation))
		generation, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if generation != nil {
			t.Fatal("the session has a suspend generation")
		}
		applies, err := originDeltaSuspendApplies(&controller, id, core.ProcessExecutor{})
		requireNoError(t, err)
		if applies {
			t.Fatal("an origin delta suspend applies to a plain checkout")
		}
		if dead {
			core.InstallFakeWorker(root, "hel", "case \"$1 $2\" in 'worker liveness') echo dead;; *) exit 1;; esac")
			requireNoError(t, os.WriteFile(filepath.Join(root, "test-arm-disconnect"), []byte("armed"), 0o666))
		}
		admission := store.SessionAdmission(id)
		if !dead {
			lease, err := handle.LeaseConnection(ctx, &admission)
			requireNoError(t, err)
			snapshot, err := lease.ConnectionMut().Sync(ctx)
			requireNoError(t, err)
			if snapshot.Operational.Get().NativeSessionIsReady() {
				t.Fatal("the native session is ready")
			}
			lease.Release()
		}
		outcome, err := teTimeout(t, 20*time.Second, "legacy cancelled source stop", func(ctx context.Context) (core.MoveOutcome, error) {
			return controller.RecoverMoveManagedControlled(ctx, &admission, operation, core.ProcessExecutor{}, &channels.Control, LifecycleWorker{})
		})
		requireNoError(t, err)
		if outcome.Outcome != "cancelled" {
			t.Fatalf("outcome = %+v", outcome)
		}
		saved, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		if saved == nil {
			t.Fatal("the Move was not saved")
		}
		if saved.Phase != core.MovePhaseCancelled {
			t.Fatalf("phase = %v", saved.Phase)
		}
		loaded, err := store.LoadState()
		requireNoError(t, err)
		recorded := *loaded.Sessions.Index(id)
		want := core.SessionStateRunning
		if dead {
			want = core.SessionStateError
		}
		if recorded.State != want {
			t.Fatalf("state = %v, want %v", recorded.State, want)
		}
		if dead && saved.RecoverySession == nil {
			t.Fatal("the dead source kept no recovery session")
		}
		finalGeneration, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if core.MoveAwaitsSourceStopReconciliation(
			saved.InPlace,
			saved.Phase,
			saved.QueueAdmissionStarted,
			recorded.State,
			saved.RecoverySession != nil,
			saved.Checkpoint != nil,
			finalGeneration != nil,
			saved.Error != nil,
		) {
			t.Fatal("the Move still awaits source stop reconciliation")
		}
	})
}

// Hard-won: #2353: a Move refused after its capture returned the source to Parked, yet kept its hold and told the person to destroy the session
func TestAReturnedMoveSourceIsNoLongerHeld(t *testing.T) {
	t.Parallel()
	const child = "MJ_TEST_RETURNED_MOVE_SOURCE"
	if !teInChild(t, child, []string{"refused", "crash_capturing", "crash_restoring", "crash_running"}, nil) {
		return
	}
	mode := os.Getenv(child)
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	controller, channels, _ := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
	id := core.LatchRelaySession
	checkout := "/remote/origin/.mj/clones/" + id
	template := core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "test.example", ExtraArgs: []string{}},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: "/remote",
	}
	session := controller.State.Sessions.GetMut(id)
	session.TargetTemplateID = "remote"
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &settings
	workerID := id
	session.Target = core.TargetLocatorSshBare{Host: "test.example", Workspace: checkout, WorkerID: &workerID}
	session.ProjectDirectory = &checkout
	session.ManagedWorktree = &core.ManagedWorktree{
		SourceRepository:       "/remote/origin",
		SourceProjectDirectory: "/remote/origin",
		WorktreeRoot:           checkout,
		Branch:                 "main",
		Kind:                   core.ManagedCheckoutKindClone,
		Target:                 core.ManagedWorktreeTargetSsh{Destination: "test.example", SSHArgs: []string{}},
	}
	requireNoError(t, store.SaveLifecycleSession(session))
	controller.Config.Targets["remote"] = template
	publishTestGeneration(t, id, 1, "capture", "{}")
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	source := *session
	source.State = core.SessionStateParked
	operation := SourceRecoveryOperation(session)
	operation.RecoverySession = &source
	requireNoError(t, store.SaveMoveSourceCut(&operation))

	// The destination is refused after the capture, so the source goes back.
	probe := &teRemoteProbe{t: t, origin: true, checkout: checkout, parked: true}
	admission := store.SessionAdmission(id)
	refused := "removed-target"
	operation.Selection.TargetTemplateID = &refused
	_, runErr := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.executeCrossTargetMove(ctx, &admission, &operation, nil, probe, &channels.Control, &MoveSourceRelay{})
	})
	if runErr == nil || !probe.cleared {
		t.Fatalf("the source was not returned: cleared=%v err=%v", probe.cleared, runErr)
	}
	state, phase := core.SessionStateParked, core.MovePhaseFailed
	if mode == "refused" {
		_, err := controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: runErr}, core.ProcessExecutor{})
		requireNoError(t, err)
	} else {
		// The daemon died before it saved the Move beside the returned source.
		stored, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		var executor core.CommandExecutor = probe
		switch mode {
		case "crash_capturing":
			// The Move starts over, and is cancelled before it captures again.
			executor = suspendCancellingFailingExecutor{}
			phase = core.MovePhaseCancelled
		case "crash_restoring":
			stored.Phase = core.MovePhaseRestoring
		case "crash_running":
			// A Move that changes only the size names the source's own profile
			// and target, so nothing but the hold tells the two apart.
			stored.Phase = core.MovePhaseDestinationStarting
			record := controller.State.Sessions.GetMut(id)
			state, record.State = core.SessionStateRunning, core.SessionStateRunning
			requireNoError(t, store.SaveLifecycleSession(record))
			profile, target := record.LastProfile, record.TargetTemplateID
			stored.Selection.ProfileID, stored.Selection.TargetTemplateID = &profile, &target
		}
		requireNoError(t, store.SaveMoveOperation(stored))
		_, err = controller.RecoverMoveManagedControlled(ctx, &admission, *stored, executor, &channels.Control, LifecycleWorker{})
		requireNoError(t, err)
	}
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	record, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	if record.State != state || saved.Phase != phase || saved.QueueAdmissionStarted || closeRefusedByUnsealedMove(saved) || saved.HoldsSourceEnvironment() {
		t.Fatalf("session %s, Move phase %v, source held %v: %v", record.State, saved.Phase, saved.HoldsSourceEnvironment(), record.LastError)
	}
	if record.LastError == nil || strings.Contains(*record.LastError, "destroy the session") {
		t.Fatalf("guidance = %v", record.LastError)
	}
}
