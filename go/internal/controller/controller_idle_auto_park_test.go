package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestIdleAutoParkRejectsOldWorkerWithoutFallback(t *testing.T) {
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env(core.LatchRelayMaxProtocol, "119").Env(core.LatchRejectProjectMemory, "1").IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	root := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-goal-peer"), []byte("record requests"), 0600))
	registerLatchSession(t)
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	recordLatchSessionOpened(t, relay, "native-session")
	relay.Shutdown()
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	admission := store.SessionAdmission(handle.SessionID)
	result, err := AcquireForIdleAutoPark(ctx, &admission, handle, core.HarnessKindCodex, 0)
	requireNoError(t, err)
	if result.Lease != nil || !result.UnsupportedProtocol {
		t.Fatalf("result = %+v", result)
	}
	data, err := os.ReadFile(filepath.Join(root, "upgrade-requests.log"))
	requireNoError(t, err)
	requests := rustLines(string(data))
	if slices.Contains(requests, "reserve_idle") || slices.Contains(requests, "begin_checkpoint") || slices.Contains(requests, "reserve_auto_park_idle") {
		t.Fatalf("unexpected reservation: %v", requests)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestIdleAutoParkDefersForClockAndProcessScanWithPassiveMail(t *testing.T) {
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env(core.LatchRelayMaxProtocol, "120").Env(core.LatchRejectProjectMemory, "1").IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	root := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-goal-peer"), []byte("record requests"), 0600))
	registerLatchSession(t)
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	recordLatchSessionOpened(t, relay, "native-session")
	requireNoError(t, relay.DeliverAgentMessage("project-memory", "passive", "note"))
	relay.Shutdown()
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	admission := store.SessionAdmission(handle.SessionID)
	result, err := AcquireForIdleAutoPark(ctx, &admission, handle, core.HarnessKindCodex, 60000)
	requireNoError(t, err)
	if result.Lease != nil || result.RetryAfterMs == nil || *result.RetryAfterMs <= 0 {
		t.Fatalf("clock deferral = %+v", result)
	}
	data, err := os.ReadFile(filepath.Join(root, "upgrade-requests.log"))
	requireNoError(t, err)
	requests := rustLines(string(data))
	if !slices.Contains(requests, "reserve_auto_park_idle") || slices.Contains(requests, "begin_checkpoint") {
		t.Fatalf("unexpected requests: %v", requests)
	}
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	requireNoError(t, handle.SyncNow(ctx))
	operational := handle.CurrentView().Snapshot.Operational.Get()
	if operational.CheckpointBarrier != nil || len(operational.UndeliveredMailboxEventKeys) == 0 {
		t.Fatalf("clock deferral changed the barrier or lost passive mail: %+v", operational)
	}
	result, err = AcquireForIdleAutoPark(ctx, &admission, handle, core.HarnessKindCodex, 0)
	requireNoError(t, err)
	// The stand-in relay has no process observer, so its process check must
	// refuse, after passive mail has passed the actual reservation.
	if result.Lease != nil || result.Reason != "process checks are served by the worker runtime off the relay writer" {
		t.Fatalf("process deferral = %+v", result)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// wakingTopLevelController supplies the same real store and relay as the
// child wake fixtures, but has no subagent row and owns its container.
func wakingTopLevelController(t *testing.T, root string) Controller {
	t.Helper()
	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.State = core.SessionStateParked
	session.NoProjectMemory = true
	session.ProjectDirectory = &root
	session.TargetTemplateID = "local-bare"
	switch currentParkPlacement(t) {
	case parkOnLocalBare:
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, session.ID)}
	case parkInContainer:
		id, err := core.ResourceName(session.ID)
		requireNoError(t, err)
		session.TargetTemplateID = parkContainerTemplateID
		session.Target = core.TargetLocatorLocalDocker{ContainerID: id}
	}
	requireNoError(t, store.SaveSession(&session))
	relay := LatchRelayTarget(root, nil, ReleaseSupportSupported, true)
	controller := loadedParkController(t)
	controller.Config = ResumeCompatibilityConfig()
	if currentParkPlacement(t) == parkInContainer {
		installParkContainerRelay(t, relay.Spec.Env)
		controller.Config.Targets[parkContainerTemplateID] = parkContainerTemplate()
	} else {
		workerRoot := filepath.Join(root, session.ID)
		requireNoError(t, os.MkdirAll(workerRoot, 0700))
		var script strings.Builder
		script.WriteString("#!/bin/sh\n")
		for _, key := range slices.Sorted(maps.Keys(relay.Spec.Env)) {
			fmt.Fprintf(&script, "export %s=%s\n", key, core.PosixQuote(relay.Spec.Env[key]))
		}
		fmt.Fprintf(&script, "exec %s\n", core.JoinRemoteCommand(append([]string{relay.Spec.Program}, relay.Spec.Args...)))
		core.InstallScriptOnlyFake(workerRoot, "hel", script.String())
	}
	home := filepath.Join(root, "profile")
	requireNoError(t, os.MkdirAll(home, 0700))
	controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	return controller
}

type topLevelWakeTarget struct {
	*wakeTarget
	started     bool
	failCapture bool
}

func (w *topLevelWakeTarget) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "inspect local Git checkout":
		w.recordPurpose(command.Purpose)
		return core.ProcessExecutor{}.Execute(command)
	case "resolve checkout top level for session keep directory":
		w.recordPurpose(command.Purpose)
		return core.CommandOutput{Stdout: []byte("\n/source\n")}, nil
	case "start detached Mjolnir worker":
		if w.failCapture {
			return core.CommandOutput{}, fmt.Errorf("injected parked capture start failure")
		}
	case "check for Mjolnir Docker session container":
		w.recordPurpose(command.Purpose)
		return core.CommandOutput{}, nil
	case "inspect Mjolnir Docker session container":
		w.recordPurpose(command.Purpose)
		status := "exited"
		if w.started {
			status = "running"
		}
		data, err := json.Marshal([]any{map[string]any{"Config": map[string]any{"Labels": map[string]string{core.ManagedLabel: "true", core.SessionLabel: core.LatchRelaySession}}, "State": map[string]string{"Status": status}}})
		return core.CommandOutput{Stdout: data}, err
	case "start stopped Mjolnir Docker session container":
		w.recordPurpose(command.Purpose)
		w.started = true
		return core.CommandOutput{}, nil
	}
	return w.wakeTarget.Execute(command)
}

func TestUnparkTopLevelStartsRetainedTargetAndPreservesNotice(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	if executor.container != nil {
		workerRoot = executor.container.path(workerRoot)
	}
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	notice := filepath.Join(workerRoot, core.DaemonReturnNoticeFile)
	requireNoError(t, os.WriteFile(notice, []byte("notice"), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admission := store.SessionAdmission(core.LatchRelaySession)
	requireNoError(t, controller.UnparkTopLevelWorker(ctx, &admission, core.LatchRelaySession, executor, nil))
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateRunning {
		t.Fatalf("state = %v", record.State)
	}
	if _, err := os.Stat(notice); err != nil {
		t.Fatalf("return notice removed: %v", err)
	}
	if executor.container != nil {
		purposes := executor.recordedPurposes()
		start := slices.Index(purposes, "start stopped Mjolnir Docker session container")
		launch := slices.Index(purposes, "start detached Mjolnir worker")
		if start < 0 || launch <= start {
			t.Fatalf("target not started before worker: %v", purposes)
		}
	}
}

func TestUnparkTopLevelFailureRollsBackWithoutChildRecord(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	executor.deadBeforeStart.Store(true)
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	if executor.container != nil {
		workerRoot = executor.container.path(workerRoot)
	}
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	executor.failedBootJournal = &failedBootJournal{path: filepath.Join(workerRoot, core.RelayStateFile), marker: failedBootMarkerAbsent}
	admission := store.SessionAdmission(core.LatchRelaySession)
	err = controller.UnparkTopLevelWorker(context.Background(), &admission, core.LatchRelaySession, executor, nil)
	if err == nil || !strings.Contains(err.Error(), "simulated destination harness startup failure") {
		t.Fatalf("wake error = %v", err)
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked {
		t.Fatalf("state = %v", record.State)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatalf("boot intent remains: %+v", pending)
	}
}

func TestStopIdleTopLevelPersistsWorkerNativeIdentity(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateRunning
	original := "before-clear"
	session.NativeSessionID = &original
	requireNoError(t, store.SaveSession(session))
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	admission := store.SessionAdmission(core.LatchRelaySession)
	native := "after-clear"
	_, err := store.RunAdmitted(context.Background(), &admission, core.LatchRelaySession, func(ctx context.Context) (struct{}, error) {
		backend, root, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, controller.stopIdleSessionWorker(ctx, core.LatchRelaySession, session, &backend, root, executor, &core.RelayOperationalState{NativeSessionID: &native}, nil, false)
	})
	requireNoError(t, err)
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked || record.NativeSessionID == nil || *record.NativeSessionID != native {
		t.Fatalf("parked record = %+v", record)
	}
	if !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatalf("worker stop missing: %v", executor.recordedPurposes())
	}
}

func TestParkIdleTopLevelDefersWithoutStopping(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, "120")
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(session))
	ctx := context.Background()
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	recordLatchSessionOpened(t, relay, "native")
	relay.Shutdown()
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	executor := newRacingStop(t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	outcome, err := controller.ParkIdleTopLevelWorker(ctx, &admission, core.LatchRelaySession, 60000, executor, &channels.Control)
	requireNoError(t, err)
	if outcome.Busy == nil || outcome.Busy.RetryAfterMs == nil || *outcome.Busy.RetryAfterMs <= 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	if slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatal("worker stopped on deferral")
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateRunning {
		t.Fatalf("state = %v", record.State)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestParkedTopLevelSuspendRefusesUntrackedFiles(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	id := "parked-untracked-suspend"
	origin, clone := initManagedCloneWithOrigin(t, temp, id)
	path := filepath.Join(clone, "untracked.txt")
	requireNoError(t, os.WriteFile(path, []byte("untracked\n"), 0600))
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateParked
	attachLocalManagedClone(&session, clone, origin)
	session.TargetTemplateID = "local-bare"
	root := filepath.Join(temp, "workers", id)
	requireNoError(t, os.MkdirAll(root, 0700))
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	controller := lifecycleCController(lifecycleCLocalBareConfig("local-bare"), id, session)
	PersistControllerFixture(&controller)
	admission := store.SessionAdmission(id)
	err := controller.SuspendSessionControlled(context.Background(), &admission, id, core.ProcessExecutor{})
	if err == nil || !strings.Contains(lifecycleCLossyChain(err), "untracked.txt") {
		t.Fatalf("suspend refusal = %v", err)
	}
	record, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	if record.State != core.SessionStateParked {
		t.Fatalf("state = %v", record.State)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("untracked file lost: %v", err)
	}
}

func TestParkedTopLevelInPlaceMove(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	if currentParkPlacement(t) == parkOnLocalBare {
		path := filepath.Join(root, core.LatchRelaySession, "hel.script")
		script, err := os.ReadFile(path)
		requireNoError(t, err)
		var lines []string
		for _, line := range strings.Split(strings.TrimSuffix(string(script), "\n"), "\n") {
			if !strings.Contains(line, core.LatchRelayRunning) {
				lines = append(lines, line)
			}
		}
		requireNoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600))
	} else {
		env := readParkContainerRelay(t)
		delete(env, core.LatchRelayRunning)
		writeParkContainerRelay(t, env)
	}
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	if executor.container != nil {
		workerRoot = executor.container.path(workerRoot)
	}
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	controller.Config.Profiles["destination"] = controller.Config.Profiles["codex"]
	previous := *controller.State.Sessions.Index(core.LatchRelaySession)
	operation := SourceRecoveryOperation(&previous)
	operation.InPlace = true
	template := previous.TargetTemplateID
	operation.Selection.TargetTemplateID = &template
	channels := spawnLatchSessionManager(context.Background(), t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	err = controller.ExecuteMove(context.Background(), &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{})
	requireNoError(t, err)
	saved, err := store.LoadMoveOperation(core.LatchRelaySession)
	requireNoError(t, err)
	if saved == nil || saved.Phase != core.MovePhaseCompleted {
		t.Fatalf("move = %+v", saved)
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateRunning || record.LastProfile != "destination" {
		t.Fatalf("destination = %+v", record)
	}
	shutdownLatchSessionManager(context.Background(), t, channels)
}

func TestParkedTopLevelInPlaceMoveFailureRestoresSource(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	executor.deadBeforeStart.Store(true)
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	if executor.container != nil {
		workerRoot = executor.container.path(workerRoot)
	}
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	executor.failedBootJournal = &failedBootJournal{path: filepath.Join(workerRoot, core.RelayStateFile), marker: failedBootMarkerAbsent}
	controller.Config.Profiles["destination"] = controller.Config.Profiles["codex"]
	previous := *controller.State.Sessions.Index(core.LatchRelaySession)
	operation := SourceRecoveryOperation(&previous)
	operation.OperationID = "failed-boot-move"
	operation.InPlace = true
	template := previous.TargetTemplateID
	operation.Selection.TargetTemplateID = &template
	channels := spawnLatchSessionManager(context.Background(), t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	err = controller.ExecuteMove(context.Background(), &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{})
	if err == nil || !strings.Contains(err.Error(), "simulated destination harness startup failure") {
		t.Fatalf("move error = %v", err)
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked || record.LastProfile != previous.LastProfile {
		t.Fatalf("source = %+v", record)
	}
	shutdownLatchSessionManager(context.Background(), t, channels)
}

func TestParkIdleTopLevelSealsStopsAndDropsActor(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, "120")
	ctx := context.Background()
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateRunning
	stale := "before-clear"
	session.NativeSessionID = &stale
	requireNoError(t, store.SaveSession(session))
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	recordLatchSessionOpened(t, relay, "after-clear")
	relay.Shutdown()
	requireNoError(t, os.WriteFile(filepath.Join(root, "auto-park-observer"), []byte("clean"), 0600))
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	stopRefresher := startTargetRefresher(t, channels, core.SessionStateParked)
	defer stopRefresher()
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	admission := store.SessionAdmission(core.LatchRelaySession)
	outcome, err := controller.ParkIdleTopLevelWorker(ctx, &admission, core.LatchRelaySession, 0, executor, &channels.Control)
	requireNoError(t, err)
	if !outcome.Parked || outcome.Busy != nil {
		t.Fatalf("outcome = %+v", outcome)
	}
	if _, err := os.Stat(filepath.Join(root, "auto-park-sealed")); err != nil {
		t.Fatalf("confirmation did not seal: %v", err)
	}
	if !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatalf("worker stop missing: %v", executor.recordedPurposes())
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked || record.NativeSessionID == nil || *record.NativeSessionID != "after-clear" {
		t.Fatalf("record = %+v", record)
	}
	if _, err := channels.Control.Session(ctx, core.LatchRelaySession); err == nil {
		t.Fatal("park returned before actor dropped")
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestParkIdleTopLevelSeedsPreUpgradeWorkerState(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, "120")
	ctx := context.Background()
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(session))
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	recordLatchSessionOpened(t, relay, "native")
	_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}})
	requireNoError(t, err)
	supported := true
	_, err = relay.RecordObservation(core.RelayObservationAgentInitialized{
		Capabilities: schema.AgentCapabilities{PromptCapabilities: &schema.PromptCapabilities{Image: &supported}},
	})
	requireNoError(t, err)
	answer := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "submit-pre-upgrade-turn",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestSubmit{CommandID: "pre-upgrade-turn", Command: core.RelayCommandPrompt{Prompt: textPrompt("question")}},
	})
	if body, ok := answer.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("submit = %+v", answer)
	} else if _, accepted := body.Payload.(core.RelayResponsePayloadAccepted); !accepted {
		t.Fatalf("submit = %+v", answer)
	}
	_, err = relay.ClaimPendingCommands(true)
	requireNoError(t, err)
	_, err = relay.RecordCommandCompleted("pre-upgrade-turn", core.RelayCommandOutcomePrompt{StopReason: "EndTurn"})
	requireNoError(t, err)
	assessment := *relay.OperationalState().Assessment
	assessment.Status = core.StatusAssessed
	important := core.AssessmentAttentionImportant
	action := core.AssessmentActionAwaitInput
	message := "agent:pre-upgrade-question"
	assessment.Attention = &important
	assessment.Action = &action
	assessment.QuestionMessage = &message
	_, err = relay.RecordObservation(core.RelayObservationTurnAssessmentUpdated{Assessment: assessment})
	requireNoError(t, err)
	frontier := relay.OperationalState()
	preUpgrade := core.MaterializedSessionEmpty(core.LatchRelaySession)
	preUpgrade.AppliedEventOrdinal = frontier.LatestOrdinal
	preUpgrade.AppliedEventDigest = frontier.LatestDigest
	preUpgrade.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:        "pre-upgrade-turn",
		CompletedOrdinal: assessment.CompletedOrdinal,
		CompletedAtMs:    assessment.CompletedAtMs,
		Outcome:          core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
	}
	requireNoError(t, store.SaveMaterializedSession(&preUpgrade))
	relay.Shutdown()
	requireNoError(t, os.WriteFile(filepath.Join(root, "auto-park-observer"), []byte("clean"), 0600))
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	live := handle.CurrentView().Snapshot.Operational.Get()
	if !live.AcceptsPromptImages() || live.OpenRequest == nil {
		t.Fatalf("live operational state = %+v", live)
	}

	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	admission := store.SessionAdmission(core.LatchRelaySession)
	outcome, err := controller.ParkIdleTopLevelWorker(ctx, &admission, core.LatchRelaySession, 0, executor, &channels.Control)
	requireNoError(t, err)
	if !outcome.Parked {
		t.Fatalf("outcome = %+v", outcome)
	}
	parked, err := store.LoadMaterializedSession(core.LatchRelaySession)
	requireNoError(t, err)
	if supported := parked.Configuration.PromptImagesSupported; supported == nil || !*supported {
		t.Fatalf("image support = %v", supported)
	}
	if stack := parked.Configuration.NotificationStack; stack == nil || len(stack.Entries) != 1 || stack.Entries[0].Kind != core.NotificationKindNeedsInput {
		t.Fatalf("notification stack = %#v", stack)
	}
	outcomeState := parked.LastTurnOutcome
	if outcomeState == nil || outcomeState.AssessmentAttention == nil || *outcomeState.AssessmentAttention != important ||
		outcomeState.AssessmentAction == nil || *outcomeState.AssessmentAction != action || outcomeState.QuestionMessage == nil || *outcomeState.QuestionMessage != message {
		t.Fatalf("outcome = %+v", outcomeState)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestParkIdleTopLevelProcessAndConfirmationDeferrals(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, "120")
	ctx := context.Background()
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(session))
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	recordLatchSessionOpened(t, relay, "native")
	relay.Shutdown()
	requireNoError(t, os.WriteFile(filepath.Join(root, "auto-park-observer"), []byte("clean"), 0600))
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	admission := store.SessionAdmission(core.LatchRelaySession)
	for _, test := range []struct{ marker, reason string }{{"auto-park-running", "independent process is running"}, {"auto-park-reject-confirm", "harness launch changed during the process check"}} {
		t.Run(test.marker, func(t *testing.T) {
			marker := filepath.Join(root, test.marker)
			requireNoError(t, os.WriteFile(marker, []byte("yes"), 0600))
			waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
			outcome, err := controller.ParkIdleTopLevelWorker(ctx, &admission, core.LatchRelaySession, 0, executor, &channels.Control)
			requireNoError(t, err)
			if outcome.Busy == nil || outcome.Busy.Reason != test.reason {
				t.Fatalf("outcome = %+v", outcome)
			}
			if slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
				t.Fatal("worker stopped on deferral")
			}
			requireNoError(t, os.Remove(marker))
		})
	}
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	requireNoError(t, handle.SyncNow(ctx))
	if barrier := handle.CurrentView().Snapshot.Operational.Get().CheckpointBarrier; barrier != nil {
		t.Fatalf("deferred reservation retained barrier %s", *barrier)
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateRunning {
		t.Fatalf("state = %v", record.State)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestParkedTopLevelManualSuspendWithoutCheckpoint(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "parked-manual-suspend"
	root := filepath.Join(t.TempDir(), id)
	requireNoError(t, os.MkdirAll(root, 0700))
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateParked
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	controller := lifecycleCController(lifecycleCLocalBareConfig("local"), id, session)
	PersistControllerFixture(&controller)
	channels := spawnLatchSessionManager(context.Background(), t)
	admission := store.SessionAdmission(id)
	consent := lifecycleCWithoutCheckpointConsent(true)
	_, err := controller.SuspendSessionManagedControlled(context.Background(), &admission, id, core.ProcessExecutor{}, &channels.Control, &consent, nil, SuspendSettlementSuspend)
	requireNoError(t, err)
	record, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	if record.State != core.SessionStateStopped {
		t.Fatalf("state = %v", record.State)
	}
	shutdownLatchSessionManager(context.Background(), t, channels)
}

func TestParkedTopLevelManualSuspendCaptureFailureRollsBack(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t), failCapture: true}
	executor.deadBeforeStart.Store(true)
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	if executor.container != nil {
		workerRoot = executor.container.path(workerRoot)
	}
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	backend, _, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	channels := spawnLatchSessionManager(ctx, t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	consent := core.SuspendConsent{HistoryOnly: true}
	_, err = controller.SuspendSessionManagedControlled(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, &consent, nil, SuspendSettlementSuspend)
	if err == nil || !strings.Contains(err.Error(), "injected parked capture start failure") {
		t.Fatalf("capture error = %v", err)
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked {
		t.Fatalf("state = %v", record.State)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestParkedTopLevelCrossTargetMoveCaptureFailureRollsBack(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, latchTestChild, func(test *targets.IsolatedTest, root string) {
		test.Env(subagentParkPlacementKey, string(parkOnLocalBare)).Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	repository := CommittedRepository(t)
	controller.State.Sessions.GetMut(core.LatchRelaySession).ProjectDirectory = &repository
	requireNoError(t, store.SaveSession(controller.State.Sessions.Index(core.LatchRelaySession)))
	executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t), failCapture: true}
	executor.deadBeforeStart.Store(true)
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	if executor.container != nil {
		workerRoot = executor.container.path(workerRoot)
	}
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	backend, _, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))
	previous := *controller.State.Sessions.Index(core.LatchRelaySession)
	operation := SourceRecoveryOperation(&previous)
	operation.InPlace = false
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	channels := spawnLatchSessionManager(ctx, t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	err = controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{})
	if err == nil || !strings.Contains(err.Error(), "injected parked capture start failure") {
		t.Fatalf("capture error = %v; purposes=%v", err, executor.recordedPurposes())
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked {
		t.Fatalf("state = %v", record.State)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}
