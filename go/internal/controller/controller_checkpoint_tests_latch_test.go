// Port of the live-relay latch and reservation tests of
// mj-controller/src/controller/checkpoint/tests.rs.
//
// Each one drives a real session manager against the stand-in relay, which is
// this test binary run again (lib_test.go), so each runs alone in a child
// process with its own data directory.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const (
	latchTestChild    = "MJ_TEST_LATCH_CHILD"
	closeCutTestChild = "MJ_TEST_CLOSE_CUT_CHILD"
)

// checkpointTestsInChild runs the calling test alone in an exact child of this
// test binary with marker set, and reports whether the caller is that child.
// In the parent it runs the child, which fails the parent with its output
// (Rust: `IsolatedTest::run`), and reports false.
func checkpointTestsInChild(t *testing.T, marker string, configure func(test *targets.IsolatedTest, root string)) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	test := targets.NewIsolatedTest(targets.TestName("controller::checkpoint::tests", t.Name())).Env(marker, "1")
	configure(test, t.TempDir())
	runIsolatedChild(t, test)
	return false
}

func textPrompt(text string) []acpschema.ContentBlock {
	return []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}}
}

func relayStarts(path string) int {
	contents, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return len(rustLines(string(contents)))
}

// registerLatchSession registers the session the relay journals for: the
// projection refuses events for sessions the controller does not know.
func registerLatchSession(t *testing.T) {
	t.Helper()
	session := store.CheckpointTestSession(core.LatchRelaySession)
	requireNoError(t, store.SaveSession(&session))
}

func spawnLatchSessionManager(ctx context.Context, t *testing.T) *sessionruntime.SessionManagerChannels {
	t.Helper()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	return channels
}

func sendLatchTargets(t *testing.T, channels *sessionruntime.SessionManagerChannels, targets ...sessiontypes.RelaySessionTarget) {
	t.Helper()
	requireNoError(t, channels.Targets.Send(targets))
}

func waitForLatchSession(ctx context.Context, t *testing.T, channels *sessionruntime.SessionManagerChannels) *sessionruntime.ManagedSessionHandle {
	t.Helper()
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	requireNoError(t, err)
	return handle
}

func shutdownLatchSessionManager(ctx context.Context, t *testing.T, channels *sessionruntime.SessionManagerChannels) {
	t.Helper()
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
}

// latchALiveCheckpoint starts a session manager against a live relay and
// latches a checkpoint on it, exactly as the controller's
// `checkpoint_session_latched` does.
func latchALiveCheckpoint(ctx context.Context, t *testing.T, relayRoot string, starts *string, release ReleaseSupport, running bool) (*sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle, controllerRelayLease, string, core.RelayCursor) {
	t.Helper()
	registerLatchSession(t)
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(relayRoot, starts, release, running))
	handle := waitForLatchSession(ctx, t, channels)

	admission := store.SessionAdmission(handle.SessionID)
	lease, err := handle.LeaseConnection(ctx, &admission)
	requireNoError(t, err)
	var relay controllerRelayLease = controllerRelayLeaseManaged{handle: *handle.Clone(), lease: lease}
	barrierCommandID, err := core.NewCommandID("checkpoint")
	requireNoError(t, err)
	connection := controllerRelayLeaseConnectionMut(&relay)
	_, err = connection.Submit(ctx, barrierCommandID, core.RelayCommandBeginCheckpoint{Reason: nil, PreservesUncertainSteering: false})
	requireNoError(t, err)
	barrier, err := waitForCheckpointBarrier(
		ctx,
		connection,
		core.LatchRelaySession,
		barrierCommandID,
		checkpointBarrierTimeout,
		barrierBusyPolicyInterruptWhileRunning,
		core.HarnessKindCodex,
	)
	requireNoError(t, err)
	if barrier.Materialized.AppliedEventOrdinal != barrier.Operational.Get().LatestOrdinal {
		t.Fatalf("the barrier projected ordinal %d, the relay is at %d", barrier.Materialized.AppliedEventOrdinal, barrier.Operational.Get().LatestOrdinal)
	}
	ready := barrier.Operational.Get().CheckpointReady
	if ready == nil {
		t.Fatal("the barrier has no ready cursor")
	}
	return channels, handle, relay, barrierCommandID, *ready
}

// waitUntilTheActorIsSafeToReplace: `wait_for_session` publishes the actor
// before its first relay sync finishes.
func waitUntilTheActorIsSafeToReplace(ctx context.Context, t *testing.T, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind) {
	t.Helper()
	for attempt := range 1000 {
		served := handle.SyncNow(ctx) == nil
		snapshot := handle.CurrentView().Snapshot
		if served && snapshot != nil && snapshot.Operational.Get().SafeToReplace(harness) {
			return
		}
		if attempt >= 999 {
			var facts core.ActivityFacts
			if snapshot != nil {
				facts = snapshot.Operational.Get().Facts()
			}
			t.Fatalf("worker never became safe to replace: %+v", facts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	panic("the readiness loop returns or fails")
}

// completeHeldBarrier ends a held checkpoint barrier the way a close's
// CompleteCheckpoint decision does, which is what hands ACP dispatch back and
// moves the floor.
func completeHeldBarrier(ctx context.Context, t *testing.T, relay *controllerRelayLease, barrierCommandID string) {
	t.Helper()
	commandID, err := core.NewCommandID("checkpoint-complete")
	requireNoError(t, err)
	_, err = controllerRelayLeaseSubmit(ctx, relay, commandID, core.RelayCommandCompleteCheckpoint{BarrierCommandID: barrierCommandID})
	requireNoError(t, err)
}

func recordLatchSessionOpened(t *testing.T, relay *worker.DurableRelay, nativeSessionID string) {
	t.Helper()
	_, err := relay.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               nativeSessionID,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
		Resumed:                       true,
	})
	requireNoError(t, err)
	_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	requireNoError(t, err)
}

func recordLatchSessionUpdate(t *testing.T, relay *worker.DurableRelay, raw string) {
	t.Helper()
	var update acpschema.SessionUpdate
	requireNoError(t, json.Unmarshal([]byte(raw), &update))
	_, err := relay.RecordSessionUpdate(update)
	requireNoError(t, err)
}

func TestWorkerUpgradeDefersABusyTurnAndKeepsSteeringOnTheSameConnection(t *testing.T) {
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_INSTANCE", "upgrade-in-flight-test").
			Env(core.LatchRelayMaxProtocol, "58").
			Env(core.LatchRejectProjectMemory, "1").
			IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		starts := filepath.Join(root, "starts")
		registerLatchSession(t)
		channels := spawnLatchSessionManager(ctx, t)
		target := LatchRelayTarget(root, &starts, ReleaseSupportSupported, true)
		target.ProjectMemory = &sessiontypes.ProjectMemorySyncTarget{
			CanonicalRoot: filepath.Join(root, "memory"),
			Relay:         target.Spec,
		}
		sendLatchTargets(t, channels, target)
		handle := waitForLatchSession(ctx, t, channels)
		admission := store.SessionAdmission(handle.SessionID)
		_, reserved, err := IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindCodex)
		requireNoError(t, err)
		if reserved {
			t.Fatal("a busy turn must defer the upgrade")
		}
		_, err = handle.Submit(ctx, "steering-input", core.RelayCommandPrompt{Prompt: textPrompt("change direction")})
		requireNoError(t, err)
		_, err = handle.Submit(ctx, "steer-running", core.RelayCommandSteer{
			ActivePromptID: "seed-running-prompt",
			QueuedPromptID: "steering-input",
		})
		requireNoError(t, err)
		requireNoError(t, handle.SyncNow(ctx))
		snapshot := handle.CurrentView().Snapshot
		if snapshot == nil {
			t.Fatal("the actor published no snapshot")
		}
		operational := snapshot.Operational.Get()
		if operational.RelayProtocolVersion == nil || *operational.RelayProtocolVersion != 58 {
			t.Fatalf("relay protocol version = %v, want 58", operational.RelayProtocolVersion)
		}
		if operational.CheckpointBarrier != nil {
			t.Fatalf("a checkpoint barrier is open: %v", *operational.CheckpointBarrier)
		}
		if operational.Steering == nil || operational.Steering.CommandID != "steer-running" {
			t.Fatalf("steering = %+v", operational.Steering)
		}
		contents, err := os.ReadFile(starts)
		requireNoError(t, err)
		if lines := len(rustLines(string(contents))); lines != 1 {
			t.Fatalf("busy deferral must return without detaching or restarting the connection: %d starts", lines)
		}
		lease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		connection := lease.ConnectionMut()
		barrierID, err := core.NewCommandID("checkpoint")
		requireNoError(t, err)
		_, err = connection.Submit(ctx, barrierID, core.RelayCommandBeginCheckpoint{Reason: nil, PreservesUncertainSteering: false})
		requireNoError(t, err)
		cut, err := waitForCheckpointBarrier(
			ctx,
			connection,
			core.LatchRelaySession,
			barrierID,
			checkpointBarrierTimeout,
			barrierBusyPolicyInterruptWhileRunning,
			core.HarnessKindCodex,
		)
		requireNoError(t, err)
		if cut.Operational.Get().CheckpointReady == nil {
			t.Fatal("the cut is not ready")
		}
		if !slices.ContainsFunc(cut.Operational.Get().QueuedPrompts, func(prompt core.QueuedRelayPrompt) bool {
			return prompt.CommandID == "steering-input"
		}) {
			t.Fatal("the steering input left the queue")
		}
		lease.Release()
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// Hard-won: 6984aae: live Resume waited for readiness before discarding queued work.
func TestLiveResumeDiscardsQueueBeforeNativeReadiness(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_RESUME_DISCARD_READY_CHILD", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		directory := t.TempDir()
		root := filepath.Join(directory, core.LatchRelaySession)
		requireNoError(t, os.MkdirAll(root, 0o777))
		requireNoError(t, os.WriteFile(filepath.Join(root, "resume-discard-before-ready"), nil, 0o666))
		session := store.CheckpointTestSession(core.LatchRelaySession)
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
		requireNoError(t, store.SaveSession(&session))
		state := core.NewStateState()
		state.EnvironmentOwners.Insert(core.LatchRelaySession, core.LatchRelaySession)
		state.Sessions.Insert(core.LatchRelaySession, session)
		controller := Controller{Config: core.Config{}, State: state}
		target := LatchRelayTarget(root, nil, ReleaseSupportSupported, false)
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
		owner, err := store.WorkerTestPermit(ctx, core.LatchRelaySession, "test discard readiness")
		requireNoError(t, err)
		if owner == nil {
			t.Fatal("the test gate refused a worker permit")
		}
		discard := "discard-before-ready"
		connection, err := controller.observeStartedWorker(owner.Scope(ctx), core.LatchRelaySession, core.ProcessExecutor{}, installedWorkerRestart{
			Backend:              &backend,
			WorkerRoot:           root,
			Reconnect:            &target.Spec,
			Launch:               nil,
			Prepared:             true,
			DiscardQueuedPrompts: &discard,
			StagedAwsProfile:     nil,
			SwapAdmission:        nil,
			Messages:             &restartForCheckpoint,
		})
		if err != nil {
			t.Fatalf("queue discard must unblock native readiness: %v", err)
		}
		connection.Close()
	})
}

const workerExitChild = "MJ_WORKER_EXIT_DURING_STARTUP_CHILD"

// Re-run the calling test in an isolated store; true in that child.
func inIsolatedWorkerExitChild(t *testing.T) bool {
	t.Helper()
	return checkpointTestsInChild(t, workerExitChild, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	})
}

// Observe a restarted worker that accepts the relay connection, answers
// readiness once, and then exits while its harness starts, leaving refusal as
// the harness startup failure in worker-exit.json under reason.
func observeWorkerThatExitsDuringHarnessStartup(t *testing.T, reason string, refusal string) (*Controller, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	directory := t.TempDir()
	root := filepath.Join(directory, core.LatchRelaySession)
	requireNoError(t, os.MkdirAll(root, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(root, "resume-discard-before-ready"), nil, 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(root, "exit-while-waiting-for-native"), nil, 0o666))
	exit, err := json.Marshal(map[string]any{
		"reason":                  reason,
		"harness_startup_failure": map[string]any{"message": refusal},
	})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerExitFile), exit, 0o666))
	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	requireNoError(t, store.SaveSession(&session))
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(core.LatchRelaySession, core.LatchRelaySession)
	state.Sessions.Insert(core.LatchRelaySession, session)
	controller := &Controller{Config: core.Config{}, State: state}
	target := LatchRelayTarget(root, nil, ReleaseSupportSupported, false)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	owner, err := store.WorkerTestPermit(ctx, core.LatchRelaySession, "test worker exit during harness startup")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("the test gate refused a worker permit")
	}
	// Rust drops the owner when the helper returns, so the next observation
	// in the same test can take the worker again.
	defer owner.Release()
	connection, err := controller.observeStartedWorker(owner.Scope(ctx), core.LatchRelaySession, core.ProcessExecutor{}, installedWorkerRestart{
		Backend:              &backend,
		WorkerRoot:           root,
		Reconnect:            &target.Spec,
		Launch:               nil,
		Prepared:             true,
		DiscardQueuedPrompts: nil,
		StagedAwsProfile:     nil,
		SwapAdmission:        nil,
		Messages:             &restartForCheckpoint,
	})
	if err == nil {
		connection.Close()
		t.Fatal("a worker that exited during startup was observed ready")
	}
	if ctx.Err() != nil {
		t.Fatal("the dead worker must end the readiness wait")
	}
	return controller, err
}

const noNativeHistory = "Claude Code has no native history for session 0123456789abcdef0123456789abcdef; the existing conversation cannot be resumed. The session, checkout, and Mjolnir transcript were kept; read the transcript, export any work, and start a fresh session instead of retrying Resume."

// Hard-won: #1786: a worker that exited during harness startup surfaced as a bare broken pipe.
func TestARestartedWorkerThatDiesDuringHarnessStartupReportsWhy(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedWorkerExitChild(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := observeWorkerThatExitsDuringHarnessStartup(t, noNativeHistory, noNativeHistory)
	// The transport died after the worker had answered, so it left no worker,
	// and the worker's own refusal leads the chain.
	if !WorkerRestartLeftNoWorkerMarks(err) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	var failure core.WorkerHarnessStartupFailure
	if !errors.As(err, &failure) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	if !strings.Contains(failure.Message, "has no native history") {
		t.Fatalf("%s", failure.Message)
	}
	// The recorded failure leads; the probe's account of the exit follows it.
	if outermost := core.ErrorChain(err)[0]; outermost != noNativeHistory {
		t.Fatalf("outermost error text %q, want %q", outermost, noNativeHistory)
	}
	if !strings.Contains(alternateErrorText(err), "the worker exited: Claude Code has no native history") {
		t.Fatalf("%s", alternateErrorText(err))
	}
}

// Hard-won: #1786: Resume repair reported a broken pipe, and told the person to retry, instead of the worker's refusal.
func TestRepairNamesTheMissingNativeHistoryADyingWorkerRecorded(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedWorkerExitChild(t) {
		return
	}
	installIsolatedWriter(t)
	controller, err := observeWorkerThatExitsDuringHarnessStartup(t, noNativeHistory, noNativeHistory)
	err = controller.settleRepairFailure(core.LatchRelaySession, err)
	if !isMissingNativeHistoryError(err) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	stored, loadErr := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, loadErr)
	if stored == nil || stored.State != core.SessionStateError {
		t.Fatalf("stored session %+v", stored)
	}
	for _, text := range []string{alternateErrorText(err), *stored.LastError} {
		if !strings.Contains(text, "Claude Code has no native history") {
			t.Fatalf("%s", text)
		}
		if !strings.Contains(text, "start a fresh session") {
			t.Fatalf("%s", text)
		}
		if strings.Contains(text, "Broken pipe") {
			t.Fatalf("%s", text)
		}
		if strings.Contains(text, "Retry Resume when the target") {
			t.Fatalf("%s", text)
		}
	}
}

// Hard-won: #1786: Resume repair reported a broken pipe, and told the person to retry, instead of the worker's refusal.
func TestRepairNamesAHarnessStartupRefusalWithoutPromisingARetry(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedWorkerExitChild(t) {
		return
	}
	installIsolatedWriter(t)
	refusal := "select required ACP execution mode auto: auto mode unavailable for this model"
	controller, err := observeWorkerThatExitsDuringHarnessStartup(t, refusal, refusal)
	err = controller.settleRepairFailure(core.LatchRelaySession, err)
	var failure core.WorkerHarnessStartupFailure
	if !errors.As(err, &failure) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	stored, loadErr := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, loadErr)
	if stored == nil || stored.State != core.SessionStateError {
		t.Fatalf("stored session %+v", stored)
	}
	for _, text := range []string{alternateErrorText(err), *stored.LastError} {
		if !strings.Contains(text, refusal) {
			t.Fatalf("%s", text)
		}
		if !strings.Contains(text, "The environment was kept") {
			t.Fatalf("%s", text)
		}
		if strings.Contains(text, "Broken pipe") {
			t.Fatalf("%s", text)
		}
		if strings.Contains(text, "Retry Resume when the target") {
			t.Fatalf("%s", text)
		}
	}
}

// Hard-won: #1786: the recorded harness failure was replaced by the exit reason, which can say something else.
func TestRepairJudgesTheRecordedFailureNotTheExitReasonHeader(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedWorkerExitChild(t) {
		return
	}
	installIsolatedWriter(t)
	storedLastError := func() string {
		stored, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if stored == nil || stored.LastError == nil {
			t.Fatal("the session has no stored error")
		}
		return *stored.LastError
	}
	// A full disk named by the recorded failure keeps the exit retryable even
	// when the exit reason leads with something else.
	fullDisk := "write the harness home: No space left on device (os error 28)"
	reason := "ACP cleanup also failed\n" + fullDisk
	controller, err := observeWorkerThatExitsDuringHarnessStartup(t, reason, fullDisk)
	_ = controller.settleRepairFailure(core.LatchRelaySession, err)
	lastError := storedLastError()
	if !strings.Contains(lastError, fullDisk) {
		t.Fatalf("%s", lastError)
	}
	if !strings.HasSuffix(lastError, "Retry Resume when the target is reachable.") {
		t.Fatalf("%s", lastError)
	}

	// A recorded instruction spread over lines survives whole, on one line,
	// under an exit reason whose header and bridge stderr say otherwise.
	split := strings.Replace(noNativeHistory, ". The session", ".\nThe session", 1)
	reason = "ACP cleanup also failed: No space left on device\n" + split
	controller, err = observeWorkerThatExitsDuringHarnessStartup(t, reason, split)
	err = controller.settleRepairFailure(core.LatchRelaySession, err)
	if !isMissingNativeHistoryError(err) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	if lastError := storedLastError(); lastError != noNativeHistory {
		t.Fatalf("stored error %q, want %q", lastError, noNativeHistory)
	}
	if text := alternateErrorText(err); text != noNativeHistory {
		t.Fatalf("error text %q, want %q", text, noNativeHistory)
	}

	// Bridge stderr in exit.reason mentioning an earlier missing-history
	// error must not reclassify a different recorded startup failure (either
	// disk exhaustion or another refusal) as missing native history.
	reasonWithMissingStderr := "ACP bridge stderr:\n" + noNativeHistory
	controller, err = observeWorkerThatExitsDuringHarnessStartup(t, reasonWithMissingStderr, fullDisk)
	if isMissingNativeHistoryError(err) {
		t.Fatalf("stderr must not reclassify a disk-full startup failure: %s", alternateErrorText(err))
	}
	_ = controller.settleRepairFailure(core.LatchRelaySession, err)
	lastError = storedLastError()
	if !strings.Contains(lastError, fullDisk) {
		t.Fatalf("%s", lastError)
	}
	if !strings.HasSuffix(lastError, "Retry Resume when the target is reachable.") {
		t.Fatalf("%s", lastError)
	}

	otherRefusal := "select required ACP execution mode auto: auto mode unavailable"
	controller, err = observeWorkerThatExitsDuringHarnessStartup(t, reasonWithMissingStderr, otherRefusal)
	if isMissingNativeHistoryError(err) {
		t.Fatalf("stderr must not reclassify an unrelated startup refusal: %s", alternateErrorText(err))
	}
	err = controller.settleRepairFailure(core.LatchRelaySession, err)
	if isMissingNativeHistoryError(err) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	var failure core.WorkerHarnessStartupFailure
	if !errors.As(err, &failure) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	lastError = storedLastError()
	if !strings.Contains(lastError, otherRefusal) {
		t.Fatalf("%s", lastError)
	}
	if strings.Contains(lastError, "has no native history") {
		t.Fatalf("%s", lastError)
	}
}

func TestRepairKeepsADiskFullHarnessStartupExitRetryable(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedWorkerExitChild(t) {
		return
	}
	installIsolatedWriter(t)
	refusal := "write the harness home: No space left on device (os error 28)"
	controller, err := observeWorkerThatExitsDuringHarnessStartup(t, refusal, refusal)
	err = controller.settleRepairFailure(core.LatchRelaySession, err)
	stored, loadErr := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, loadErr)
	if stored == nil || stored.LastError == nil {
		t.Fatal("the session has no stored error")
	}
	lastError := *stored.LastError
	if !strings.Contains(lastError, refusal) {
		t.Fatalf("%s", lastError)
	}
	if !strings.HasSuffix(lastError, "Retry Resume when the target is reachable.") {
		t.Fatalf("%s", lastError)
	}
	if !strings.Contains(alternateErrorText(err), refusal) {
		t.Fatalf("%s", alternateErrorText(err))
	}
}

func TestAReadyUnchangedWorkerSettlesAnAbandonedBootOnTheNextSync(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_QUIET_RESTART_READY_CHILD", func(test *targets.IsolatedTest, root string) {
		test.Env(core.LatchCheckpointOnly, "1").
			Env("MJ_INSTANCE", "worker-owner-quiet-readiness").
			IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		directory := t.TempDir()
		root := filepath.Join(directory, core.LatchRelaySession)
		requireNoError(t, os.MkdirAll(root, 0o777))
		opened, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		opened.Shutdown()
		durableTarget := core.TargetLocatorLocalBare{WorkerRoot: root}
		session := store.CheckpointTestSession(core.LatchRelaySession)
		session.Target = durableTarget
		requireNoError(t, store.SaveSession(&session))
		target := LatchRelayTarget(root, nil, ReleaseSupportSupported, false)
		restarted := filepath.Join(root, "unexpected-restart")
		liveness := targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"alive\n"}))
		restart := targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
			Description: "unexpected restart",
			Commands:    []core.CommandSpec{core.NewCommandSpec("touch", []string{restarted})},
		})
		target.WorkerRecovery = &sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  durableTarget,
			Target:        nil,
			Workspace:     nil,
			ExitRecord:    nil,
			LivenessProbe: liveness,
			BinaryRefresh: nil,
			LaunchRefresh: nil,
			Restart:       restart,
		}
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, target)
		handle := waitForLatchSession(ctx, t, channels)
		requireNoError(t, handle.SyncNow(ctx))
		ordinal := handle.CurrentView().Snapshot.Operational.Get().LatestOrdinal
		admission, refusal := channels.Control.SessionGate.TryStart(core.LatchRelaySession, core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("the gate refused the worker replacement: %+v", refusal)
		}
		owner, acquireErr := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, admission)
		requireNoError(t, acquireErr)
		admission.Release()
		scoped := owner.ScopeBlocking(ctx)
		requireNoError(t, owner.BeginRestart(scoped, durableTarget, ""))
		requireNoError(t, store.AdvanceWorkerRestart(scoped, core.LatchRelaySession, owner.OperationID(), store.WorkerRestartPhaseSwapping))
		requireNoError(t, store.AdvanceWorkerRestart(scoped, core.LatchRelaySession, owner.OperationID(), store.WorkerRestartPhaseAwaitingReadiness))
		requireNoError(t, handle.SyncNow(ctx))
		pending, err2 := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err2)
		if pending == nil {
			t.Fatal("the restart was settled while its owner was alive")
		}
		owner.Release()
		requireNoError(t, handle.SyncNow(ctx))
		if got := handle.CurrentView().Snapshot.Operational.Get().LatestOrdinal; got != ordinal {
			t.Fatalf("latest ordinal = %d, want %d", got, ordinal)
		}
		pending, err2 = store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err2)
		if pending != nil {
			t.Fatal("the abandoned boot was not settled")
		}
		if _, err := os.Stat(restarted); err == nil {
			t.Fatal("the worker was restarted")
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// Hard-won: #1611: Suspend could not reserve a legacy Antigravity worker to upgrade its suspend capability.
func TestExplicitSuspendCanReserveAnIdleLegacyAntigravityWorker(t *testing.T) {
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_INSTANCE", "legacy-antigravity-suspend-test").
			Env(core.LatchRelayMaxProtocol, "83").
			IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		session := store.CheckpointTestSession(core.LatchRelaySession)
		session.HarnessKind = core.HarnessKindAntigravity
		requireNoError(t, store.SaveSession(&session))
		relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		recordLatchSessionOpened(t, relay, "legacy-antigravity")
		// The stand-in's internal idle reservation uses the Codex harness policy.
		recordLatchSessionUpdate(t, relay, `{
			"sessionUpdate": "session_info_update",
			"_meta": {"execution": {"version": 1, "status": "idle"}}
		}`)
		relay.Shutdown()
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
		handle := waitForLatchSession(ctx, t, channels)
		WaitUntilTheActorServesAgain(ctx, handle)
		admission := store.SessionAdmission(handle.SessionID)
		_, reserved, err := IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindAntigravity)
		requireNoError(t, err)
		if reserved {
			t.Fatal("the upgrade reserves an idle legacy worker")
		}
		lease, reserved, err := idleWorkspaceLeaseAcquireForReplacement(ctx, &admission, handle, core.HarnessKindAntigravity, core.WorkerReplacementOther)
		requireNoError(t, err)
		if !reserved {
			t.Fatal("explicit Suspend can reserve the quiet old worker")
		}
		verified, err := lease.verifyForUpgrade(ctx)
		requireNoError(t, err)
		if !verified {
			t.Fatal("the reserved lease does not verify")
		}
		requireNoError(t, lease.Release(ctx))
		WaitUntilTheActorServesAgain(ctx, handle)
		write, err := IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindAntigravity)
		if err != nil {
			t.Fatalf("an idle legacy worker can still admit a workspace write: %v", err)
		}
		requireNoError(t, write.Verify(ctx))
		requireNoError(t, write.Release(ctx))
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// Hard-won: #1498: idle goal upgrades must preserve reviewer admission and reject later native turns.
func TestWorkerUpgradeReservationReleasesAfterAbandonment(t *testing.T) {
	protocolText, inChild := os.LookupEnv(latchTestChild)
	if !inChild {
		for _, protocol := range []int{58, 59, 60} {
			test := targets.NewIsolatedTest(targets.TestName("controller::checkpoint::tests", t.Name())).
				Env(latchTestChild, strconv.Itoa(protocol)).
				Env("MJ_INSTANCE", "upgrade-in-flight-test").
				Env(core.LatchRelayMaxProtocol, strconv.Itoa(protocol)).
				Env(core.LatchRejectProjectMemory, "1").
				IsolatedStore(t.TempDir())
			runIsolatedChild(t, test)
		}
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		parsed, err := strconv.ParseUint(protocolText, 10, 32)
		requireNoError(t, err)
		protocol := uint32(parsed)
		requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-goal-peer"), []byte("scoped legacy upgrade peer"), 0o666))
		registerLatchSession(t)
		relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		recordLatchSessionOpened(t, relay, "native-session")
		recordLatchSessionUpdate(t, relay, `{
			"sessionUpdate":"session_info_update", "_meta": {
				"goal":{"objective":"Retain the idle durable goal", "status":"active", "createdAt":42},
				"execution":{"version":1,"status":"idle"}
			}
		}`)
		preservedGoal := relay.OperationalState().Goal
		relay.Shutdown()
		channels := spawnLatchSessionManager(ctx, t)
		target := LatchRelayTarget(root, nil, ReleaseSupportSupported, false)
		target.ProjectMemory = &sessiontypes.ProjectMemorySyncTarget{
			CanonicalRoot: filepath.Join(root, "memory"),
			Relay:         target.Spec,
		}
		sendLatchTargets(t, channels, target)
		handle := waitForLatchSession(ctx, t, channels)
		waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
		// The peer's private reviewer admission is deliberately absent from its
		// public activity snapshot. ReserveIdle must still confirm its absence.
		reviewer := filepath.Join(root, "upgrade-held-reviewer")
		requireNoError(t, os.WriteFile(reviewer, []byte("review capture still running"), 0o666))
		admission := store.SessionAdmission(handle.SessionID)
		_, reserved, err := IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindCodex)
		requireNoError(t, err)
		if reserved {
			t.Fatal("admitted review work must defer the upgrade")
		}
		if _, err := os.Stat(reviewer); err != nil {
			t.Fatal("deferral must leave admitted review work alive")
		}
		requireNoError(t, handle.SyncNow(ctx))
		if !reflect.DeepEqual(handle.CurrentView().Snapshot.Operational.Get().Goal, preservedGoal) {
			t.Fatal("the goal changed")
		}
		requireNoError(t, os.Remove(reviewer))
		waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
		lease, reserved, err := IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindCodex)
		requireNoError(t, err)
		if !reserved {
			t.Fatal("idle worker")
		}
		if lease.protocolVersion() != protocol {
			t.Fatalf("protocol version = %d, want %d", lease.protocolVersion(), protocol)
		}
		verified, err := lease.verifyForUpgrade(ctx)
		requireNoError(t, err)
		if !verified {
			t.Fatal("the reservation does not verify")
		}
		if !reflect.DeepEqual(lease.lease.ConnectionMut().OperationalState().Goal, preservedGoal) {
			t.Fatal("the goal changed under the reservation")
		}
		// Native AIR can arrive while the barrier is held. A start and finish
		// after ready invalidates its original cut even though the worker is idle again.
		requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-late-turn"), []byte("start and finish"), 0o666))
		verified, err = lease.verifyForUpgrade(ctx)
		requireNoError(t, err)
		if verified {
			t.Fatal("a turn that started and finished after ready kept the reservation valid")
		}
		operational := lease.lease.ConnectionMut().OperationalState()
		if operational.CheckpointBarrier == nil {
			t.Fatal("the barrier is gone")
		}
		if operational.Execution != core.RelayExecutionStateIdle {
			t.Fatalf("execution = %v", operational.Execution)
		}
		if operational.HarnessTurn != nil {
			t.Fatal("a harness turn is still open")
		}
		if !reflect.DeepEqual(operational.Goal, preservedGoal) {
			t.Fatal("the goal changed after the late turn")
		}
		dropIdleWorkspaceLease(&lease)
		waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
		lease, reserved, err = IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindCodex)
		requireNoError(t, err)
		if !reserved {
			t.Fatal("abandoned barrier recovered")
		}
		verified, err = lease.verifyForUpgrade(ctx)
		requireNoError(t, err)
		if !verified {
			t.Fatal("the recovered reservation does not verify")
		}
		if !reflect.DeepEqual(lease.lease.ConnectionMut().OperationalState().Goal, preservedGoal) {
			t.Fatal("the goal changed after recovery")
		}
		first, err := handle.EnqueueSubmit(ctx, "first-after-upgrade", core.RelayCommandPrompt{Prompt: textPrompt("first queued turn")})
		requireNoError(t, err)
		second, err := handle.EnqueueSubmit(ctx, "second-after-upgrade", core.RelayCommandPrompt{Prompt: textPrompt("second queued turn")})
		requireNoError(t, err)
		requireNoError(t, lease.Release(ctx))
		firstOrdinal, err := first.Wait(ctx)
		requireNoError(t, err)
		secondOrdinal, err := second.Wait(ctx)
		requireNoError(t, err)
		if firstOrdinal >= secondOrdinal {
			t.Fatalf("queued prompts retain their identity and order: %d, %d", firstOrdinal, secondOrdinal)
		}
		requireNoError(t, handle.SyncNow(ctx))
		if !reflect.DeepEqual(handle.CurrentView().Snapshot.Operational.Get().Goal, preservedGoal) {
			t.Fatal("the goal changed after the queued prompts")
		}
		contents, err := os.ReadFile(filepath.Join(root, "upgrade-requests.log"))
		requireNoError(t, err)
		requests := rustLines(string(contents))
		if !slices.Contains(requests, "reserve_idle") {
			t.Fatal("all versions confirm reviewer admission through ReserveIdle")
		}
		if slices.Contains(requests, "begin_checkpoint") != (protocol < core.RelayIdleGoalIntentProtocol) {
			t.Fatalf("begin_checkpoint requests = %v for protocol %d", requests, protocol)
		}
		if slices.Contains(requests, "cancel_turn") {
			t.Fatalf("a cancel_turn was requested: %v", requests)
		}
		if protocol < core.RelayIdleGoalIntentProtocol {
			begin := slices.Index(requests, "begin_checkpoint")
			confirm := slices.Index(requests, "reserve_idle")
			if begin < 0 || confirm < 0 {
				t.Fatalf("requests = %v", requests)
			}
			if begin >= confirm {
				t.Fatal("legacy admission establishes the barrier before reviewer confirmation")
			}
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// A close checkpoint cancels an active prompt and waits for the prompt's
// terminal event before admitting its barrier. The scripted worker clears
// the prompt only when it receives `CancelTurn`, so a single-start log
// proves that a responsive cancellation did not take restart recovery.
func TestACloseCheckpointCancelsARunningTurnWithoutRestartingTheWorker(t *testing.T) {
	// MJ_DATA_DIR is process-global, so keep the database-backed relay
	// actor isolated from unrelated tests.
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		relayRoot := t.TempDir()
		startLog := filepath.Join(t.TempDir(), "relay-starts")
		_, _, relay, _, _ := latchALiveCheckpoint(ctx, t, relayRoot, &startLog, ReleaseSupportSupported, true)
		snapshot, err := controllerRelayLeaseSyncSnapshot(ctx, &relay)
		requireNoError(t, err)
		operational := snapshot.Operational.Get()
		if operational.Execution != core.RelayExecutionStateIdle {
			t.Fatalf("the close wait returned before the cancelled turn became idle: %v", operational.Execution)
		}
		if operational.ActivePrompt != nil {
			t.Fatal("the close wait returned before the cancelled prompt settled")
		}
		if starts := relayStarts(startLog); starts != 1 {
			t.Fatalf("responsive cancellation restarted worker: %d starts", starts)
		}
	})
}

// Ending the latch is the whole point of the split checkpoint: the actor
// serves the dashboard again while the archive is still being exported,
// and the events it accepts do not invalidate the latched archive.
func TestEndingTheCheckpointLatchReturnsTheConnectionToItsActor(t *testing.T) {
	// MJ_DATA_DIR is process-global, so run the database-backed half in an
	// exact child test instead of racing unrelated tests in this process.
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root)
	}) {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		// A connection that never comes back would hang the suite instead of
		// failing it, so turn a stall into a hard error.
		go func() {
			select {
			case <-ctx.Done():
			case <-time.After(120 * time.Second):
				_, _ = os.Stderr.WriteString("the checkpoint latch never returned its connection\n")
				os.Exit(101)
			}
		}()

		relayRoot := t.TempDir()
		_, handle, relay, barrierCommandID, cursor := latchALiveCheckpoint(ctx, t, relayRoot, nil, ReleaseSupportSupported, false)

		// Latch phase: the projection must be read at the exact ready cursor,
		// so the actor cannot reach the relay at all.
		if handle.SyncNow(ctx) == nil {
			t.Fatal("a latched projection must not be advanced by its own actor")
		}

		controllerRelayLeaseEndLatch(&relay)
		WaitUntilTheActorServesAgain(ctx, handle)

		// Slow phase, before anything else reaches the relay: the controller
		// reads its barrier back through the actor, which must report what the
		// latch already applied.
		latched, err := controllerRelayLeaseSyncSnapshot(ctx, &relay)
		requireNoError(t, err)
		requireNoError(t, validateCheckpointBarrierSnapshot(&latched, barrierCommandID, &cursor))

		// A prompt accepted while the archive transfers moves the frontier past
		// the ready cursor. The barrier still seals the same workspace.
		commandID, err := core.NewCommandID("prompt")
		requireNoError(t, err)
		promptOrdinal, err := controllerRelayLeaseSubmit(ctx, &relay, commandID, core.RelayCommandPrompt{Prompt: textPrompt("hello")})
		requireNoError(t, err)
		if promptOrdinal <= cursor.Ordinal {
			t.Fatalf("prompt ordinal %d is not past the cursor %d", promptOrdinal, cursor.Ordinal)
		}
		snapshot, err := controllerRelayLeaseSyncSnapshot(ctx, &relay)
		requireNoError(t, err)
		if snapshot.Operational.Get().LatestOrdinal <= cursor.Ordinal {
			t.Fatal("the frontier did not move past the cursor")
		}
		requireNoError(t, validateCheckpointBarrierSnapshot(&snapshot, barrierCommandID, &cursor))

		completeHeldBarrier(ctx, t, &relay, barrierCommandID)
		requireNoError(t, handle.SyncNow(ctx))
		published := handle.CurrentView().Snapshot
		if published == nil {
			t.Fatal("the actor published the completed barrier")
		}
		if published.Operational.Get().CheckpointBarrier != nil {
			t.Fatalf("the barrier is still open: %v", *published.Operational.Get().CheckpointBarrier)
		}
	})
}

func TestWorkspaceLeaseBlocksPromptsAndReleasesWithoutAdvancingRecovery(t *testing.T) {
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root).Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}) {
		return
	}
	skipWhenUnported(t, func() {
		ctx := context.Background()
		installIsolatedWriter(t)
		root := t.TempDir()
		_, handle, relay, barrier, _ := latchALiveCheckpoint(ctx, t, root, nil, ReleaseSupportSupported, false)
		releaseID, err := core.NewCommandID("release-initial")
		requireNoError(t, err)
		_, err = controllerRelayLeaseConnectionMut(&relay).Submit(ctx, releaseID, core.RelayCommandReleaseCheckpoint{BarrierCommandID: barrier})
		requireNoError(t, err)
		controllerRelayLeaseRelease(relay)
		WaitUntilTheActorServesAgain(ctx, handle)
		before := handle.CurrentView().Snapshot.Operational.Get().RecoveryFloorOrdinal
		admission := store.SessionAdmission(handle.SessionID)
		workspace, err := IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindCodex)
		requireNoError(t, err)
		requireNoError(t, workspace.Verify(ctx))
		workerRoot := filepath.Join(root, handle.SessionID)
		requireNoError(t, os.MkdirAll(workerRoot, 0700))
		locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
		held, ok, err := core.TryAcquireFileLock(core.WorkspaceEditLockPath(workerRoot))
		requireNoError(t, err)
		if !ok {
			t.Fatal("could not hold edit lock")
		}
		bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		_, err = workspace.BeginEdit(bounded, &locator, handle.SessionID)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("lock wait: %v", err)
		}
		requireNoError(t, workspace.Verify(ctx))
		held.Drop()
		held, ok, err = core.TryAcquireFileLock(core.WorkspaceEditLockPath(workerRoot))
		requireNoError(t, err)
		if !ok {
			t.Fatal("could not rehold edit lock")
		}
		go func() { time.Sleep(150 * time.Millisecond); held.Drop() }()
		acquisition, cancelAcquisition := context.WithTimeout(ctx, time.Second)
		edit, err := workspace.BeginEditWithAcquisition(ctx, acquisition, &locator, handle.SessionID)
		requireNoError(t, err)
		cancelAcquisition()
		if edit.Context().Err() != nil {
			t.Fatalf("acquisition ended live edit: %v", edit.Context().Err())
		}
		edit.End()
		edit, err = workspace.BeginEdit(ctx, &locator, handle.SessionID)
		requireNoError(t, err)
		lock, ok, err := core.TryAcquireFileLock(core.WorkspaceEditLockPath(workerRoot))
		requireNoError(t, err)
		if ok {
			lock.Drop()
			t.Fatal("edit did not hold workspace lock")
		}
		edit.End()
		lock, ok, err = core.TryAcquireFileLock(core.WorkspaceEditLockPath(workerRoot))
		requireNoError(t, err)
		if !ok {
			t.Fatal("edit did not release workspace lock")
		}
		lock.Drop()
		dropIdleWorkspaceLease(&workspace)
		WaitUntilTheActorServesAgain(ctx, handle)
		if handle.CurrentView().Snapshot.Operational.Get().CheckpointBarrier != nil {
			t.Fatal("the dropped workspace lease left its barrier open")
		}
		workspace, err = IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindCodex)
		requireNoError(t, err)
		submitting := handle.Clone()
		promptID, err := core.NewCommandID("after-write")
		requireNoError(t, err)
		prompt := make(chan error, 1)
		go func() {
			_, err := submitting.Submit(ctx, promptID, core.RelayCommandPrompt{Prompt: textPrompt("go")})
			prompt <- err
		}()
		select {
		case err := <-prompt:
			t.Fatalf("prompt must wait for the workspace owner: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		requireNoError(t, workspace.Verify(ctx))
		requireNoError(t, workspace.Release(ctx))
		select {
		case err := <-prompt:
			requireNoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("the prompt never ran after the workspace was released")
		}
		WaitUntilTheActorServesAgain(ctx, handle)
		after := handle.CurrentView().Snapshot
		if after.Operational.Get().CheckpointBarrier != nil {
			t.Fatal("the released workspace lease left its barrier open")
		}
		if after.Operational.Get().RecoveryFloorOrdinal != before {
			t.Fatalf("recovery floor = %d, want %d", after.Operational.Get().RecoveryFloorOrdinal, before)
		}
		if _, err := IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindCodex); err == nil {
			t.Fatal("a queued or running prompt must prevent file injection")
		}
	})
}

func TestWorkspaceEditDisconnectAndNewConnectionGeneration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix worker relay")
	}
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root).Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}) {
		return
	}
	ctx := context.Background()
	installIsolatedWriter(t)
	root := t.TempDir()
	channels, handle, relay, barrier, _ := latchALiveCheckpoint(ctx, t, root, nil, ReleaseSupportSupported, false)
	defer shutdownLatchSessionManager(ctx, t, channels)
	releaseID, err := core.NewCommandID("release-initial")
	requireNoError(t, err)
	_, err = controllerRelayLeaseConnectionMut(&relay).Submit(ctx, releaseID, core.RelayCommandReleaseCheckpoint{BarrierCommandID: barrier})
	requireNoError(t, err)
	controllerRelayLeaseRelease(relay)
	WaitUntilTheActorServesAgain(ctx, handle)
	admission := store.SessionAdmission(handle.SessionID)
	lease, err := IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindCodex)
	requireNoError(t, err)
	workerRoot := filepath.Join(root, handle.SessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	edit, err := lease.BeginEdit(ctx, &locator, handle.SessionID)
	requireNoError(t, err)
	oldEnded := lease.lost
	if oldEnded == nil {
		t.Fatal("lease has no proxy end signal")
	}
	lease.lease.ConnectionMut().Client.Close()
	select {
	case <-edit.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("proxy exit did not cancel edit")
	}
	if !errors.Is(context.Cause(edit.Context()), ErrWorkspaceLeaseLost) {
		t.Fatalf("wrong cause: %v", context.Cause(edit.Context()))
	}
	lock, ok, err := core.TryAcquireFileLock(core.WorkspaceEditLockPath(workerRoot))
	requireNoError(t, err)
	if ok {
		lock.Drop()
		t.Fatal("lost edit released lock before End")
	}
	edit.End()
	lock, ok, err = core.TryAcquireFileLock(core.WorkspaceEditLockPath(workerRoot))
	requireNoError(t, err)
	if !ok {
		t.Fatal("End failed to release lock")
	}
	lock.Drop()
	lease.Drop()
	WaitUntilTheActorServesAgain(ctx, handle)
	next, err := IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindCodex)
	requireNoError(t, err)
	defer next.Drop()
	nextEdit, err := next.BeginEdit(ctx, &locator, handle.SessionID)
	requireNoError(t, err)
	select {
	case <-oldEnded:
	default:
		t.Fatal("old proxy has not ended")
	}
	select {
	case <-nextEdit.Context().Done():
		t.Fatal("old proxy cancelled new lease")
	default:
	}
	nextEdit.End()
	requireNoError(t, next.Release(ctx))
}

func TestWorkspaceEditRejectsLegacyLocalWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix worker relay")
	}
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root).Env(core.LatchRelayMaxProtocol, "116")
	}) {
		return
	}
	ctx := context.Background()
	installIsolatedWriter(t)
	root := t.TempDir()
	channels, handle, relay, barrier, _ := latchALiveCheckpoint(ctx, t, root, nil, ReleaseSupportSupported, false)
	defer shutdownLatchSessionManager(ctx, t, channels)
	id, err := core.NewCommandID("release-initial")
	requireNoError(t, err)
	_, err = controllerRelayLeaseConnectionMut(&relay).Submit(ctx, id, core.RelayCommandReleaseCheckpoint{BarrierCommandID: barrier})
	requireNoError(t, err)
	controllerRelayLeaseRelease(relay)
	WaitUntilTheActorServesAgain(ctx, handle)
	admission := store.SessionAdmission(handle.SessionID)
	lease, err := IdleWorkspaceLeaseAcquire(ctx, &admission, handle, core.HarnessKindCodex)
	requireNoError(t, err)
	if lease.ProtocolVersion() != 116 {
		t.Fatalf("protocol = %d", lease.ProtocolVersion())
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	_, err = lease.BeginEdit(ctx, &locator, handle.SessionID)
	if err == nil || !strings.Contains(err.Error(), "restart or replace the worker while idle") {
		t.Fatalf("legacy edit: %v", err)
	}
	requireNoError(t, lease.Verify(ctx))
	requireNoError(t, lease.Release(ctx))
	replacements := 0
	_, err = IdleWorkspaceLeaseAcquireForEdit(ctx, &admission, handle, core.HarnessKindCodex, &locator, func(ctx context.Context) error {
		replacements++
		// The old barrier must be gone before replacement starts.
		probe, err := handle.LeaseConnection(ctx, &admission)
		if err != nil {
			return err
		}
		probe.Release()
		return nil
	})
	if replacements != 1 || err == nil || !strings.Contains(err.Error(), "predates workspace edit-lock fencing") {
		t.Fatalf("replacement attempts %d, error %v", replacements, err)
	}
}
