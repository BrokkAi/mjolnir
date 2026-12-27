// Port of the close-cut and worker-restart tests of
// mj-controller/src/controller/checkpoint/tests.rs: a live session behind the
// scripted relay (`CloseCutController*`), replaced, upgraded or suspended.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// checkpointTestsInCloseCutChild runs the calling test alone in its own
// process with its own store, behind a scripted worker that makes lateWrite
// just before it reads the Close. It reports true in that child, where the
// caller runs its body.
func checkpointTestsInCloseCutChild(t *testing.T, lateWrite string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(closeCutTestChild); ok {
		return true
	}
	directory := t.TempDir()
	// Rust matches the Rust test names; these are their Go ports.
	needsCurrentWorker := false
	switch t.Name() {
	case "TestAnAutomaticRestartStandsDownInsteadOfCancellingARunningTurn",
		"TestAFailedFinalSyncReturnsTheSessionToRunningAndReleasesItsBarrier",
		"TestRestartSessionWorkerUsesRestartAdmissionAndBusyRefusal",
		"TestSuspendedArchiveSerializesCompactToolAndTerminalBodies":
		needsCurrentWorker = true
	}
	needsWorkerBinary := t.Name() == "TestRestartSessionWorkerUsesRestartAdmissionAndBusyRefusal"
	test := targets.NewIsolatedTest(targets.TestName("controller::checkpoint::tests", t.Name())).
		Env(closeCutTestChild, "1").
		Env(core.LatchRelayJournalsBeforeClose, lateWrite).
		Env("MJ_DATA_DIR", directory)
	if needsCurrentWorker {
		test.Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	}
	if needsWorkerBinary {
		workerSource := filepath.Join(directory, "worker-source")
		if err := os.WriteFile(workerSource, []byte(core.WorkerBuildStamp()), 0o666); err != nil {
			t.Fatal(err)
		}
		test.Env("MJ_WORKER_BINARY", workerSource)
	}
	runIsolatedChild(t, test)
	return false
}

// restartCheckpointExecutor answers the streamed export by writing a real
// archive, and every other command as the host would run it.
type restartCheckpointExecutor struct {
	checkpointTestsExecutor
	mutex                 sync.Mutex
	purposesSeen          []string
	endResumableSeen      []string
	succeedHarnessPrepare bool
	archiveDirectory      string
}

func newRestartCheckpointExecutor(t *testing.T, succeedHarnessPrepare bool, archiveDirectory string) *restartCheckpointExecutor {
	executor := &restartCheckpointExecutor{succeedHarnessPrepare: succeedHarnessPrepare, archiveDirectory: archiveDirectory}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mutex.Lock()
		executor.purposesSeen = append(executor.purposesSeen, command.Purpose)
		executor.mutex.Unlock()
		if executor.succeedHarnessPrepare && command.Purpose == "prepare exact managed harness" {
			return core.CommandOutput{Status: 0}, nil
		}
		return core.ProcessExecutor{}.Execute(command)
	}
	executor.endResumable = func(label string) error {
		executor.mutex.Lock()
		defer executor.mutex.Unlock()
		executor.endResumableSeen = append(executor.endResumableSeen, label)
		return nil
	}
	executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		executor.mutex.Lock()
		executor.purposesSeen = append(executor.purposesSeen, command.Purpose)
		executor.mutex.Unlock()
		if command.Purpose != "export target checkpoint" {
			return core.CommandOutput{}, fmt.Errorf("unexpected streamed command %s", core.RustDebugString(command.Purpose))
		}
		var spec checkpoint.CheckpointExportSpec
		if err := json.NewDecoder(input).Decode(&spec); err != nil {
			return core.CommandOutput{}, err
		}
		canonicalSession := spec.CanonicalSession
		archive := CheckpointArchiveInput(spec.Session.ID, canonicalSession.EventFrontier, nil, nil)
		archive.Session = spec.Session
		archive.Target = spec.Target
		archive.Bundle = spec.Bundle
		archive.CanonicalSession = canonicalSession
		metadata := WriteCheckpointArchiveInput(executor.archiveDirectory, archive.Session.ID, archive)
		parent, ok := core.HostPathParent(spec.OutputPath)
		if !ok {
			return core.CommandOutput{}, errors.New("archive output parent")
		}
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return core.CommandOutput{}, err
		}
		if err := copyFileWithPermissions(metadata.ArchivePath, spec.OutputPath); err != nil {
			return core.CommandOutput{}, err
		}
		encoded, err := core.SerdeJSON(checkpoint.TargetCheckpoint{
			Path:                spec.OutputPath,
			Sha256:              metadata.Sha256,
			EventFrontier:       canonicalSession.EventFrontier,
			EventFrontierDigest: canonicalSession.EventFrontierDigest,
			Timings:             nil,
			Manifest:            nil,
		})
		if err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Status: 0, Stdout: encoded}, nil
	}
	return executor
}

func (e *restartCheckpointExecutor) purposes() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return append([]string(nil), e.purposesSeen...)
}

func (e *restartCheckpointExecutor) endResumableLabels() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return append([]string(nil), e.endResumableSeen...)
}

// requireSameSessionRecord compares two session records by what each
// serializes as: the whole persisted record, where a decoded copy may hold an
// empty collection in place of a nil one.
func requireSameSessionRecord(t *testing.T, got *core.SessionRecord, want *core.SessionRecord) {
	t.Helper()
	gotJSON, err := core.SerdeJSON(got)
	requireNoError(t, err)
	wantJSON, err := core.SerdeJSON(want)
	requireNoError(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("the session record changed:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

// The container recreation an upgrade starts on its own may never cancel
// accepted work. Over a running turn its checkpoint stands down before any
// barrier is admitted: the turn keeps running (the stand-in worker would
// clear it on `CancelTurn`), the session stays live, and nothing is
// recorded as a failure.
func TestAnAutomaticRestartStandsDownInsteadOfCancellingARunningTurn(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, true)
		WaitUntilTheActorServesAgain(ctx, handle)
		admission := store.SessionAdmission(core.LatchRelaySession)
		harness := controller.State.Sessions.GetShared(core.LatchRelaySession).HarnessKind
		_, reserved, err := idleWorkspaceLeaseAcquireForReplacement(ctx, &admission, handle, harness, core.WorkerReplacementOther)
		requireNoError(t, err)
		if reserved {
			t.Fatal("a working session must defer replacement")
		}
		requireNoError(t, handle.SyncNow(ctx))
		snapshot := handle.CurrentView().Snapshot
		if snapshot == nil {
			t.Fatal("live relay view")
		}
		operational := snapshot.Operational.Get()
		if operational.ActivePrompt == nil || operational.ActivePrompt.CommandID != "seed-running-prompt" {
			t.Fatalf("the running turn was interrupted: %+v", operational.ActivePrompt)
		}
		if operational.CheckpointBarrier != nil {
			t.Fatal("a checkpoint barrier was admitted")
		}
		stored, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if stored == nil {
			t.Fatal("the session record is gone")
		}
		for _, record := range []*core.SessionRecord{controller.State.Sessions.GetShared(core.LatchRelaySession), stored} {
			if record.State != core.SessionStateRunning {
				t.Fatalf("state = %v", record.State)
			}
			if record.LastError != nil {
				t.Fatalf("last error = %q", *record.LastError)
			}
			if record.LastCheckpointError != nil {
				t.Fatalf("last checkpoint error = %q", *record.LastCheckpointError)
			}
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// busyEngine is the container engine of a session whose worker is busy: it
// answers the two probes an upgrade starts with and refuses to mutate.
type busyEngine struct {
	checkpointTestsExecutor
	cancel   *atomic.Bool
	admitted atomic.Bool
	mutex    sync.Mutex
	commands []string
	name     string
}

// Hard-won: #1326: an image upgrade stopped accepted work and destroyed its environment.
func TestAQueuedContainerUpgradeYieldsHandoffAndCancelsWithoutInterruptingWork(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	// The upgrade reserves the worker on a goroutine of its own, where a
	// stub's panic cannot be caught by skipWhenUnported.
	skipUntilStubPorted(t, "ctl-u04 workspace_lease.rs", func() {
		_, _, _ = idleWorkspaceLeaseAcquireForReplacement(context.Background(), nil, nil, "", core.WorkerReplacementOther)
	})
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, true)
		WaitUntilTheActorServesAgain(ctx, handle)
		plan := targets.ContainerUpgradeTestPlan(core.LatchRelaySession)
		name, err := core.ResourceName(core.LatchRelaySession)
		requireNoError(t, err)
		record := controller.State.Sessions.GetMut(core.LatchRelaySession)
		record.Target = core.TargetLocatorLocalPodman{
			ContainerID:      name,
			WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: name + "-workspace"},
			BorrowedFrom:     nil,
		}
		var container core.ContainerTemplate
		requireNoError(t, json.Unmarshal([]byte("{}"), &container))
		runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{ContainerTemplate: container})
		record.TargetRuntime = &runtime
		requireNoError(t, store.SaveSession(record))
		original := *record

		engine := &busyEngine{cancel: new(atomic.Bool), name: name}
		engine.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			engine.mutex.Lock()
			engine.commands = append(engine.commands, command.Purpose)
			engine.mutex.Unlock()
			var stdout []byte
			switch command.Purpose {
			case "inspect retained session container":
				encoded, err := json.Marshal([]map[string]any{{
					"Id": "source-container", "Name": engine.name, "Image": "sha256:source", "ImageName": "session-base:2.51.0",
					"Config": map[string]any{
						"Image":  "session-base:2.51.0",
						"Labels": map[string]string{"dev.mj.managed": "true", "dev.mj.session": core.LatchRelaySession},
					},
					"HostConfig": map[string]any{}, "Mounts": []any{}, "State": map[string]any{"Running": true},
				}})
				if err != nil {
					return core.CommandOutput{}, err
				}
				stdout = encoded
			case "probe Mjolnir worker daemon liveness":
				stdout = []byte("alive\n")
			default:
				return core.CommandOutput{}, fmt.Errorf("a pending upgrade tried to mutate its busy environment: %s", command.Purpose)
			}
			return core.CommandOutput{Status: 0, Stdout: stdout}, nil
		}
		engine.cancelled = func() bool { return engine.cancel.Load() }
		engine.beginResumable = func() error {
			engine.admitted.Store(false)
			return nil
		}
		engine.endResumable = func(string) error {
			engine.admitted.Store(true)
			return nil
		}
		slot := channels.Control.SessionGate.ProjectMemorySyncSlot(core.LatchRelaySession)
		var running *core.ProjectMemorySyncGuard
		var turn context.Context
		for started := false; !started; {
			requireNoError(t, slot.WaitAvailable(ctx))
			running, turn, started = slot.StartTurn()
		}
		// A cancelled sync ends, so an upgrade that preempts it goes on.
		context.AfterFunc(turn, running.Release)
		waits := 0
		engine.stageStarted = func(stage core.ProvisionStage) {
			if stage.Kind == core.ProvisionStageWaitingForContainerUpgrade {
				if engine.admitted.Load() {
					t.Error("waiting for idle held daemon handoff admission")
				}
				// The first pass meets the running sync, a later one the busy worker.
				if waits++; waits == 1 {
					if turn.Err() != nil {
						t.Error("the queued upgrade cancelled the running sync")
					}
					running.Release()
					return
				}
				engine.cancel.Store(true)
			}
		}
		intent, err := store.BeginContainerUpgrade(core.LatchRelaySession, "upgrade-test", engine.cancel, plan, nil)
		requireNoError(t, err)
		admission := store.SessionAdmission(core.LatchRelaySession)
		backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		err = controller.UpgradeContainerWorker(ctx, &admission, core.LatchRelaySession, &plan, false, engine, &channels.Control,
			func() (bool, error) { panic("a busy worker cannot commit container replacement") }, LifecycleWorker{Prepared: &PreparedWorker{Backend: backend, ImageWorker: true}, Request: errors.New("unexpected worker preparation")})
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("the upgrade did not report cancellation: %v", err)
		}
		requireNoError(t, handle.SyncNow(ctx))
		snapshot := handle.CurrentView().Snapshot
		if snapshot.Operational.Get().ActivePrompt == nil || snapshot.Operational.Get().ActivePrompt.CommandID != "seed-running-prompt" {
			t.Fatalf("the running turn was interrupted: %+v", snapshot.Operational.Get().ActivePrompt)
		}
		if snapshot.Operational.Get().CheckpointBarrier != nil {
			t.Fatal("a checkpoint barrier was admitted")
		}
		stored, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		requireSameSessionRecord(t, stored, &original)
		restarts, err := store.LoadSessionRestarts()
		requireNoError(t, err)
		if len(restarts) == 0 || !reflect.DeepEqual(restarts[0], intent) {
			t.Fatalf("the restart intent changed: %+v, want %+v", restarts, intent)
		}
		requireNoError(t, store.RequestSessionRestartCancel(core.LatchRelaySession, "upgrade-test"))
		requireNoError(t, store.RecoverCancelledSessionRestart(core.LatchRelaySession, "upgrade-test"))
		restarts, err = store.LoadSessionRestarts()
		requireNoError(t, err)
		if len(restarts) != 0 {
			t.Fatalf("restarts left: %+v", restarts)
		}
		stored, err = store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		requireSameSessionRecord(t, stored, &original)
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// An unavailable replacement keeps its target, native files and queued mail.
func TestRestartRetainsAnErrorSessionWhenWorkerIsUnavailable(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		controller, channels, previousWorker := CloseCutController(t, ctx, core.SessionStateError)
		dataDirectory := os.Getenv("MJ_DATA_DIR")
		relayRoot := filepath.Join(dataDirectory, "relay")
		starts := filepath.Join(dataDirectory, "checkpoint-only-worker-starts")
		archiveDirectory := filepath.Join(dataDirectory, "fresh-checkpoints")
		requireNoError(t, os.MkdirAll(archiveDirectory, 0o777))
		record := controller.State.Sessions.GetMut(core.LatchRelaySession)
		lastError := "the previous suspend lost its worker"
		record.LastError = &lastError
		lastCheckpointError := "worker process is gone"
		record.LastCheckpointError = &lastCheckpointError
		target := record.Target
		if target == nil {
			t.Fatal("retained target")
		}
		oldCheckpoint := *record.Checkpoint
		local, isLocal := target.(core.TargetLocatorLocalBare)
		if !isLocal {
			t.Fatalf("expected the retained local target, got %+v", target)
		}
		workspaceMarker := filepath.Join(local.WorkerRoot, "workspace", "untracked-before-restart")
		project := filepath.Dir(workspaceMarker)
		record.ProjectDirectory = &project
		temporaryMarker := filepath.Join(local.WorkerRoot, "tmp", "temporary-before-restart")
		requireNoError(t, os.MkdirAll(filepath.Dir(workspaceMarker), 0o777))
		requireNoError(t, os.MkdirAll(filepath.Dir(temporaryMarker), 0o777))
		requireNoError(t, os.WriteFile(workspaceMarker, []byte("workspace survives"), 0o666))
		requireNoError(t, os.WriteFile(temporaryMarker, []byte("temporary data survives"), 0o666))
		requireNoError(t, store.SaveSession(record))

		// Mail the worker accepted and never handed to the agent; the daemon has
		// marked it accepted and will not send it again (#1616). Submit it through
		// the live worker before retiring it so only one process ever writes to
		// `relay_root` (a retired actor reaps its stand-in relay asynchronously).
		waiting := core.MailboxEvent{
			Key:         "waiting-message",
			Source:      "parent",
			Wake:        false,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyPlainText{Text: "read this with your next prompt"},
		}
		admission := store.SessionAdmission(core.LatchRelaySession)
		previousLease, err := previousWorker.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		_, err = previousLease.ConnectionMut().Submit(ctx, "deliver-waiting", core.RelayCommandDeliverMailboxEvent{Event: waiting})
		requireNoError(t, err)
		previousLease.Close()

		// The session actor disappears before replacement can reserve the worker.
		channels.Targets.SendReplace(nil)
		deadline := time.Now().Add(5 * time.Second)
		for !previousWorker.IsStopped() {
			if !time.Now().Before(deadline) {
				t.Fatal("the dead worker actor did not retire")
			}
			time.Sleep(10 * time.Millisecond)
		}
		executor := newRestartCheckpointExecutor(t, true, archiveDirectory)
		if err := controller.RestartSessionWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, false, func() {}, preparedRestart(t, ctx, &controller, executor), nil); err == nil {
			t.Fatal("an unavailable worker must not be replaced")
		}
		shutdownLatchSessionManager(ctx, t, channels)

		sealed := controller.State.Sessions.GetShared(core.LatchRelaySession)
		if sealed.State != core.SessionStateError {
			t.Fatalf("state = %v", sealed.State)
		}
		if !reflect.DeepEqual(sealed.Target, target) {
			t.Fatalf("target = %+v, want %+v", sealed.Target, target)
		}
		if sealed.Checkpoint == nil || !reflect.DeepEqual(*sealed.Checkpoint, oldCheckpoint) {
			t.Fatalf("checkpoint = %+v, want %+v", sealed.Checkpoint, oldCheckpoint)
		}
		restart, err := store.LoadSessionRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if restart != nil {
			t.Fatalf("a restart intent remains: %+v", restart)
		}
		relaySnapshot, err := worker.ReadRelaySnapshot(relayRoot)
		requireNoError(t, err)
		if !reflect.DeepEqual(relaySnapshot.PendingMailboxEvents, []core.MailboxEvent{waiting}) {
			t.Fatalf("pending mailbox events = %+v", relaySnapshot.PendingMailboxEvents)
		}
		if contents, err := os.ReadFile(workspaceMarker); err != nil || string(contents) != "workspace survives" {
			t.Fatalf("the workspace marker changed: %q, %v", contents, err)
		}
		if contents, err := os.ReadFile(temporaryMarker); err != nil || string(contents) != "temporary data survives" {
			t.Fatalf("the temporary marker changed: %q, %v", contents, err)
		}
		if _, err := os.Stat(starts); err == nil {
			t.Fatal("a checkpoint-only worker was started")
		}

		purposes := executor.purposes()
		for _, purpose := range purposes {
			lowered := strings.ToLower(purpose)
			if strings.Contains(lowered, "remove exact") || strings.Contains(lowered, "remove container") ||
				strings.Contains(lowered, "temporary volume") || strings.Contains(lowered, "cleanup stopped target") {
				t.Fatalf("failed Restart must retain the target: %v", purposes)
			}
		}
	})
}
