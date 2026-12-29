package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// wakingTopLevelController supplies the same real store and relay as the
// child wake fixtures, but has no subagent row and owns its container. The
// stand-in relay is idle, as the worker of a parked session was.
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
	relay := parkedWorkerRelay(root, false)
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
	controller.Config.Profiles["codex"] = loggedInCodexProfile(t, home)
	stageRelayWorkerRoot(t, root, &controller)
	return controller
}

// moveKeepDirReply is Git's reply to each of resolveMoveKeepDir's commands
// for a session whose directory is the top level of the checkout /source.
// The top level and the prefix are asked for in separate commands (#3297).
func moveKeepDirReply(t *testing.T, command *core.CommandSpec) core.CommandOutput {
	t.Helper()
	if n := len(command.Args); n >= 2 && command.Args[n-2] == "rev-parse" {
		switch command.Args[n-1] {
		case "--show-toplevel":
			return core.CommandOutput{Stdout: []byte("/source\n")}
		case "--show-prefix":
			return core.CommandOutput{Stdout: []byte("\n")}
		}
	}
	t.Errorf("keep-directory lookup ran %q, want rev-parse --show-toplevel or --show-prefix", command.Args)
	return core.CommandOutput{Status: 128, Stderr: []byte("unexpected keep-directory command")}
}

type topLevelWakeTarget struct {
	*wakeTarget
	started     bool
	failCapture bool
	// journal is what the dead worker's journal says, and skew how far its
	// host's clock is ahead of this one.
	journal core.RelayOperationalState
	skew    time.Duration
	// toolRequests is how many unfinished tool requests its queue holds.
	toolRequests int
}

func (w *topLevelWakeTarget) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "inspect local Git checkout":
		w.recordPurpose(command.Purpose)
		return core.ProcessExecutor{}.Execute(command)
	case "resolve checkout top level for session keep directory":
		w.recordPurpose(command.Purpose)
		return moveKeepDirReply(w.t, command), nil
	case "start detached Mjolnir worker":
		if w.failCapture {
			return core.CommandOutput{}, fmt.Errorf("injected parked capture start failure")
		}
	case "check for Mjolnir Docker session container":
		w.recordPurpose(command.Purpose)
		return dockerListing(w.t, core.LatchRelaySession), nil
	case "inspect Mjolnir Docker session container":
		w.recordPurpose(command.Purpose)
		status := "exited"
		if w.started {
			status = "running"
		}
		return recoveryInspect(w.t, core.LatchRelaySession, core.LatchRelaySession, status), nil
	case "start stopped Mjolnir Docker session container":
		w.recordPurpose(command.Purpose)
		w.started = true
		return core.CommandOutput{}, nil
	case "inspect stopped worker":
		if w.journal.Execution != "" {
			w.recordPurpose(command.Purpose)
			data, err := json.Marshal(map[string]any{"operational": w.journal, "worker_time_ms": time.Now().Add(w.skew).UnixMilli(), "unfinished_tool_requests": w.toolRequests})
			return core.CommandOutput{Stdout: data}, err
		}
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
	// Recovery found a dead worker. The park keeps the conversation its
	// journal names, without ever asking the actor for a connection.
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	native, replaced := "retained-conversation", "before-clear"
	session.NativeSessionID = &replaced
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(session))
	executor.deadBeforeStart.Store(true)
	executor.started = true
	parkAdmission := store.SessionAdmission(core.LatchRelaySession)
	minutes := uint32(50)
	controller.Config.Advanced.IdleParkAfterMinutes = &minutes
	deadPark := IdlePark{Mode: IdleParkDeadWorker, Recheck: func() (string, error) { return "", nil },
		TookIn: func(_ string, notices *core.NotificationStack) bool { return len(notices.Entries) == 0 }}
	idle := (&core.RelaySnapshot{Execution: core.RelayExecutionStateIdle, LatestDigest: core.RelayEventGenesisDigest}).OperationalState()
	for _, test := range []struct {
		reason string
		change func(*core.RelayOperationalState)
	}{
		// It accepted something after the last event the daemon stored.
		{"does not end with", func(s *core.RelayOperationalState) { s.LatestOrdinal = 1 }},
		// It ends at the same place in another history.
		{"does not end with", func(s *core.RelayOperationalState) { s.LatestDigest = strings.Repeat("2", 64) }},
		{"not in the Activity feed", func(s *core.RelayOperationalState) {
			s.NotificationStack.Entries = []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}
		}},
		{"a review", func(s *core.RelayOperationalState) { s.ReviewOpen = true }},
		{"the nightly build", func(s *core.RelayOperationalState) {
			s.ParkInquiry = &core.ParkInquiry{State: core.ParkStateWaiting, WaitingFor: "the nightly build"}
		}},
	} {
		executor.journal = idle
		test.change(&executor.journal)
		outcome, why, err := controller.ParkIdleSession(t.Context(), &parkAdmission, session.ID, deadPark, executor, nil)
		if err != nil || outcome != ParkOutcomeBusy || !strings.Contains(why, test.reason) {
			t.Fatalf("dead worker, %s: %v (%s), %v", test.reason, outcome, why, err)
		}
	}
	// Its queue holds a question that only a started worker hands on.
	executor.journal, executor.toolRequests = idle, 1
	if outcome, why, err := controller.ParkIdleSession(t.Context(), &parkAdmission, session.ID, deadPark, executor, nil); err != nil || outcome != ParkOutcomeBusy || !strings.Contains(why, "tool request") {
		t.Fatalf("dead worker with a tool request: %v (%s), %v", outcome, why, err)
	}
	executor.toolRequests = 0
	// A background job ended long after the last turn, at a time that the
	// worker recorded on its own host's clock.
	for _, skew := range []time.Duration{0, time.Hour, -time.Hour} {
		for _, test := range []struct {
			idleFor time.Duration
			want    ParkOutcome
			reason  string
		}{{40 * time.Minute, ParkOutcomeBusy, "idle for the limit"}, {time.Hour, ParkOutcomeParked, ""}} {
			// The park before this one was recorded.
			session := controller.State.Sessions.GetMut(core.LatchRelaySession)
			session.State, session.NativeSessionID = core.SessionStateRunning, &replaced
			requireNoError(t, store.SaveSession(session))
			executor.journal, executor.skew = idle, skew
			executor.journal.NativeSessionID = &native
			since := time.Now().Add(skew - test.idleFor).UnixMilli()
			executor.journal.IdleSinceMs = &since
			outcome, why, err := controller.ParkIdleSession(t.Context(), &parkAdmission, session.ID, deadPark, executor, nil)
			if err != nil || outcome != test.want || !strings.Contains(why, test.reason) || slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
				t.Fatalf("worker's clock ahead by %v, idle for %v: %v (%s), %v, commands %v", skew, test.idleFor, outcome, why, err, executor.recordedPurposes())
			}
		}
	}
	loaded := loadedParkController(t)
	controller.State = loaded.State
	executor = &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
	notice := filepath.Join(workerRoot, core.DaemonReturnNoticeFile)
	requireNoError(t, os.WriteFile(notice, []byte("notice"), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admission := store.SessionAdmission(core.LatchRelaySession)
	launches := 0
	// Whoever waits for the wake's receipt is told it is accepted here, so the
	// next daemon must be able to finish it: the start is stored, and nothing
	// has run yet.
	onLaunched := func() {
		launches++
		accepted, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		intent, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if accepted.State != core.SessionStateRunning || intent == nil || slices.Contains(executor.recordedPurposes(), "start detached Mjolnir worker") {
			t.Errorf("wake accepted with state %v, boot intent %v, commands %v", accepted.State, intent, executor.recordedPurposes())
		}
	}
	requireNoError(t, controller.UnparkSession(ctx, &admission, core.LatchRelaySession, nil, onLaunched, executor, prepareTestWake(t, &controller, ctx, executor), nil))
	if launches != 1 {
		t.Fatalf("the wake was accepted %d times", launches)
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	var launch core.WorkerLaunchConfig
	executor.settings.With(func(data *[]byte) { err = json.Unmarshal(*data, &launch) })
	requireNoError(t, err)
	if !sameOptionalText(launch.NativeSessionID, &native) {
		t.Fatalf("woke with native session %v", launch.NativeSessionID)
	}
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

// Without its container a parked session cannot start. It must not stay
// parked, where every message would fail and nothing offers its recovery copy.
func TestWakeOfATopLevelSessionWhoseContainerIsGoneOffersItsRecoveryCopy(t *testing.T) {
	// A bare target has no container to lose.
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingTopLevelController(t, t.TempDir())
	parked := *controller.State.Sessions.Index(core.LatchRelaySession)
	admission := store.SessionAdmission(core.LatchRelaySession)
	checkpoint := &core.CheckpointMetadata{ArchivePath: "/archive", Sha256: strings.Repeat("a", 64), CreatedAt: parked.CreatedAt}
	for _, test := range []struct {
		container  string
		checkpoint *core.CheckpointMetadata
		state      core.SessionState
		advice     string
	}{
		{"missing", nil, core.SessionStateLost, "Start a new session"},
		{"missing", checkpoint, core.SessionStateError, "Resume the session"},
		{"removing", nil, core.SessionStateLost, "Start a new session"},
		{"removing", checkpoint, core.SessionStateError, "Resume the session"},
	} {
		record := parked
		if test.container == "removing" {
			parkDuringRemoval(&controller, &record)
		}
		record.Checkpoint = test.checkpoint
		requireNoError(t, store.SaveSession(&record))
		controller.State.Sessions.Insert(record.ID, record)
		executor := newWakeTarget(t)
		executor.container.owner = record.ID
		executor.container.setStatus(test.container)
		// Suspend stops at the same container, with the same advice.
		err := controller.ensureSuspendTargetRunning(context.Background(), &admission, record.ID, executor)
		if err == nil || !strings.Contains(err.Error(), test.advice) || errors.Is(err, targets.ErrContainerRemovalInterrupted) != (test.container == "removing") {
			t.Fatalf("suspend of a %s container with a recovery copy %v: %v, want advice %q", test.container, test.checkpoint != nil, err, test.advice)
		}
		err = controller.UnparkSession(context.Background(), &admission, record.ID, nil, nil, executor, prepareTestWake(t, &controller, context.Background(), executor), nil)
		if err == nil || !strings.Contains(err.Error(), test.advice) || errors.Is(err, targets.ErrContainerRemovalInterrupted) != (test.container == "removing") {
			t.Fatalf("wake of a %s container: %v, want advice %q", test.container, err, test.advice)
		}
		stored, err := store.ReadDurableSessionRecord(record.ID)
		requireNoError(t, err)
		if stored.State != test.state || stored.LastError == nil {
			t.Fatalf("the session is %s with failure %v, want %s", stored.State, stored.LastError, test.state)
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
	err = controller.UnparkSession(context.Background(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, context.Background(), executor), nil)
	if err == nil || !strings.Contains(err.Error(), "simulated destination harness startup failure") {
		t.Fatalf("wake error = %v", err)
	}
	// The failure is settled, so no actor takes the wake over: the daemon
	// reports it even when shutdown follows.
	if errors.Is(err, ErrWakeBootPending) {
		t.Fatalf("settled wake error is marked pending: %v", err)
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

func TestParkedTopLevelInPlaceMove(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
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
	err = controller.ExecuteMove(context.Background(), &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Prepared: prepareTestWake(t, &controller, context.Background(), executor)})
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
	err = controller.ExecuteMove(context.Background(), &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Prepared: prepareTestWake(t, &controller, context.Background(), executor)})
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
	_, err := controller.SuspendSessionManagedControlled(context.Background(), &admission, id, core.ProcessExecutor{}, &channels.Control, &consent, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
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
	project := acceptPlainDirectory(t, "folder", root)
	session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
	session.Project = &project
	requireNoError(t, store.SaveSession(session))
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
	_, err = controller.SuspendSessionManagedControlled(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, &consent, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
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
	err = controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{})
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

// idleParkFixture is a running top-level session whose worker serves park
// reservations. processes is how many the worker finds running.
func idleParkFixture(ctx context.Context, t *testing.T, processes string) (string, Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	t.Helper()
	root := t.TempDir()
	controller := wakingTopLevelController(t, root)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateRunning
	stale := "before-clear"
	session.NativeSessionID = &stale
	requireNoError(t, store.SaveSession(session))
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	// It never had a turn, so it is parked without a question to its agent.
	_, err = relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "after-clear"})
	requireNoError(t, err)
	_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	requireNoError(t, err)
	relay.Shutdown()
	requireNoError(t, os.WriteFile(filepath.Join(root, "park-processes"), []byte(processes), 0o600))
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	handle := waitForLatchSession(ctx, t, channels)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	return root, controller, channels, handle
}

// idleParkTarget is the target of a park. onStop, when given, runs in place of
// the worker's stop.
type idleParkTarget struct {
	*topLevelWakeTarget
	onStop func() error
}

func newIdleParkTarget(t *testing.T, onStop func() error) *idleParkTarget {
	return &idleParkTarget{topLevelWakeTarget: &topLevelWakeTarget{wakeTarget: newWakeTarget(t), started: true}, onStop: onStop}
}

func (i *idleParkTarget) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "stop Mjolnir worker daemon" && i.onStop != nil {
		if err := i.onStop(); err != nil {
			return core.CommandOutput{}, err
		}
	}
	return i.topLevelWakeTarget.Execute(command)
}

func (i *idleParkTarget) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return i.Execute(command)
}

func (i *idleParkTarget) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return i.Execute(command)
}

func (i *idleParkTarget) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return i.Execute(command)
}

func TestParkingAnIdleSessionSettlesItsViewThenStopsItAndTurnsAwayARacingPrompt(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	ctx := context.Background()
	_, controller, channels, handle := idleParkFixture(ctx, t, "0")
	defer startTargetRefresher(t, channels, core.SessionStateParked)()
	racedPrompt := make(chan error, 1)
	executor := newIdleParkTarget(t, func() error {
		go func() {
			_, err := handle.Submit(context.Background(), "raced-prompt", core.RelayCommandPrompt{Prompt: textPrompt("one more thing")})
			racedPrompt <- err
		}()
		return nil
	})
	admission := store.SessionAdmission(core.LatchRelaySession)
	settled := false
	outcome, refused, err := controller.ParkIdleSession(ctx, &admission, core.LatchRelaySession, IdlePark{
		Settle: func(_ context.Context, id string, ordinal uint64) error {
			settled = true
			// What the daemon stores is the published view, so the view must
			// show everything up to the reservation before anything is stopped.
			view := handle.CurrentView().Snapshot
			if id != core.LatchRelaySession || view == nil || view.Materialized.AppliedEventOrdinal != ordinal {
				t.Errorf("settle %s at %d saw the view %+v", id, ordinal, view)
			}
			if purposes := executor.recordedPurposes(); slices.Contains(purposes, "stop Mjolnir worker daemon") {
				t.Errorf("the worker was stopped before its view was stored: %v", purposes)
			}
			return nil
		},
	}, executor, &channels.Control)
	requireNoError(t, err)
	if outcome != ParkOutcomeParked || refused != "" || !settled {
		t.Fatalf("outcome = %v, refused %q, settled %v", outcome, refused, settled)
	}
	if !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatalf("worker stop missing: %v", executor.recordedPurposes())
	}
	select {
	case raced := <-racedPrompt:
		var unconfirmed client.DeliveryUnconfirmed
		if raced == nil || errors.As(raced, &unconfirmed) {
			t.Fatalf("a prompt that arrived during the park is known not to be delivered: %v", raced)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stop raced a prompt")
	}
	record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked || record.NativeSessionID == nil || *record.NativeSessionID != "after-clear" {
		t.Fatalf("record = %+v", record)
	}
	if _, err := channels.Control.Session(ctx, core.LatchRelaySession); err == nil {
		t.Fatal("the park returned before the session's actor was gone")
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestAParkThatDoesNotFinishLeavesTheSessionRunningWithoutABarrier(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	ctx := context.Background()
	root, controller, channels, handle := idleParkFixture(ctx, t, "0")
	admission := store.SessionAdmission(core.LatchRelaySession)
	for _, test := range []struct {
		name, processes string
		terms           core.IdleParkTerms
		settle          error
		stopFails       bool
		cancelled       bool
		refused, failed string
	}{
		{name: "not idle long enough", processes: "0", terms: core.IdleParkTerms{MinIdleMs: 3_600_000}, refused: "has been idle for"},
		{name: "a process is running", processes: "1", refused: "still running"},
		{name: "the view could not be stored", processes: "0", settle: errors.New("disk full"), failed: "disk full"},
		// Nothing may go on reading the worker's queue (the shutdown below
		// waits for every connection).
		{name: "the park was cancelled", processes: "0", cancelled: true, failed: context.Canceled.Error()},
		{name: "the stop failed", processes: "0", stopFails: true, failed: "injected stop failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			requireNoError(t, os.WriteFile(filepath.Join(root, "park-processes"), []byte(test.processes), 0o600))
			waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
			executor := newIdleParkTarget(t, func() error {
				if test.stopFails {
					return errors.New("injected stop failure")
				}
				return nil
			})
			parking, cancel := context.WithCancel(ctx)
			defer cancel()
			outcome, refused, err := controller.ParkIdleSession(parking, &admission, core.LatchRelaySession, IdlePark{
				Terms: test.terms,
				Settle: func(context.Context, string, uint64) error {
					if test.cancelled {
						cancel()
						return parking.Err()
					}
					return test.settle
				},
			}, executor, &channels.Control)
			if outcome == ParkOutcomeParked || (err != nil) != (test.failed != "") || !strings.Contains(refused, test.refused) ||
				(refused == "") != (test.refused == "") || (err != nil && !strings.Contains(err.Error(), test.failed)) {
				t.Fatalf("outcome = %v, refused %q, error %v", outcome, refused, err)
			}
			if slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
				t.Fatal("the worker was stopped")
			}
			record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
			requireNoError(t, err)
			if record.State != core.SessionStateRunning {
				t.Fatalf("state = %v", record.State)
			}
			waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
			if barrier := handle.CurrentView().Snapshot.Operational.Get().CheckpointBarrier; barrier != nil {
				t.Fatalf("the barrier %s is still held", *barrier)
			}
		})
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// A worker that cannot look at its processes must not be asked the older,
// weaker question instead.
func TestAnIdleSessionWithAnOlderWorkerIsNotReserved(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayIdleParkProtocol-1))
	ctx := context.Background()
	root, controller, channels, _ := idleParkFixture(ctx, t, "0")
	requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-goal-peer"), []byte("record requests"), 0o600))
	admission := store.SessionAdmission(core.LatchRelaySession)
	outcome, _, err := controller.ParkIdleSession(ctx, &admission, core.LatchRelaySession, IdlePark{
		Settle: func(context.Context, string, uint64) error { return nil },
	}, newIdleParkTarget(t, nil), &channels.Control)
	if outcome == ParkOutcomeParked || !errors.Is(err, sessionruntime.ErrIdleParkUnsupported) {
		t.Fatalf("outcome = %v, error %v", outcome, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "upgrade-requests.log")); err == nil {
		if requests := rustLines(string(data)); slices.Contains(requests, "reserve_idle") || slices.Contains(requests, "begin_checkpoint") {
			t.Fatalf("unexpected requests: %v", requests)
		}
	}
	// The same worker can answer the reservation an upgrade would take.
	defer startTargetRefresher(t, channels, core.SessionStateParked)()
	settled := false
	executor := newIdleParkTarget(t, nil)
	park := IdlePark{
		Mode: IdleParkInsteadOfUpgrade, Recheck: func() (string, error) { return "", nil },
		Settle: func(context.Context, string, uint64) error { settled = true; return nil },
	}
	outcome, why, err := controller.ParkIdleSession(ctx, &admission, core.LatchRelaySession, park, executor, &channels.Control)
	if err != nil || outcome != ParkOutcomeParked || !settled || !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") || slices.Contains(executor.recordedPurposes(), "start detached Mjolnir worker") {
		t.Fatalf("upgrade park %v (%s), settled %v, commands %v, error %v", outcome, why, settled, executor.recordedPurposes(), err)
	}
	shutdownLatchSessionManager(ctx, t, channels)

	// A newer worker can say what it is waiting for. An upgrade must
	// leave such a session running, even when its last turn is old.
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	const waitingFor = "the nightly build"
	requireNoError(t, store.SaveSession(controller.State.Sessions.GetShared(core.LatchRelaySession)))
	requireNoError(t, worker.MutateRelaySnapshot(root, core.LatchRelaySession, func(snapshot *core.RelaySnapshot) { snapshot.RecordParkAnswer(waitingFor) }))
	channels = spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	waitUntilTheActorIsSafeToReplace(ctx, t, waitForLatchSession(ctx, t, channels), core.HarnessKindCodex)
	defer shutdownLatchSessionManager(ctx, t, channels)
	defer startTargetRefresher(t, channels, core.SessionStateParked)()
	executor = newIdleParkTarget(t, nil)
	settled = false
	outcome, why, err = controller.ParkIdleSession(ctx, &admission, core.LatchRelaySession, park, executor, &channels.Control)
	if err != nil || outcome != ParkOutcomeBusy || !strings.Contains(why, waitingFor) || settled || slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatalf("waiting session: outcome %v (%s), settled %v, commands %v, error %v", outcome, why, settled, executor.recordedPurposes(), err)
	}
}

func terminatedEc2ParkSession(t *testing.T, state core.SessionState) core.SessionRecord {
	t.Helper()
	root := core.Ec2RecordsDir()
	operation := strings.Repeat("b", 32)
	instance := "i-1"
	record := Ec2Record{Operation: operation, Target: "spot", Region: "region", InstanceID: &instance, State: Ec2RecordStateActive, InstanceTerminated: true}
	requireNoError(t, RecordEc2HostTermination(&record))
	identity := filepath.Join(root, operation, "id_ed25519")
	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.State = state
	session.NoProjectMemory = true
	session.Checkpoint = nil
	session.TargetTemplateID = "spot"
	container, err := core.ResourceName(session.ID)
	requireNoError(t, err)
	session.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(session.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	session.TargetRuntime = &runtime
	requireNoError(t, store.SaveSession(&session))
	return session
}

func TestUnparkTerminatedEc2HostWithoutSSH(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	session := terminatedEc2ParkSession(t, core.SessionStateParked)
	for _, tc := range []struct {
		mirrored bool
		advice   string
	}{{false, "there is no recovery copy to resume from. Start a new session"}, {true, "Resume the session"}} {
		if tc.mirrored {
			_, err := store.PublishGeneration(session.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
			requireNoError(t, err)
		}
		controller := loadedParkController(t)
		executor := newWakeTarget(t)
		admission := store.SessionAdmission(session.ID)
		err := controller.UnparkSession(t.Context(), &admission, session.ID, nil, nil, executor, controller.PrepareWake(t.Context(), session.ID, executor), nil)
		var refusal core.Refusal
		if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindPrecondition || errors.Is(err, errParkedContainerMissing) || !strings.Contains(err.Error(), "EC2 host for this session was terminated") || !strings.Contains(err.Error(), tc.advice) {
			t.Fatalf("wake: %v", err)
		}
		stored, err := store.ReadDurableSessionRecord(session.ID)
		requireNoError(t, err)
		if stored.State != core.SessionStateParked || stored.Target == nil || core.Ec2AutoResumeEligible(stored) != tc.mirrored {
			t.Fatalf("session after wake: %#v", stored)
		}
		if calls := executor.recordedPurposes(); len(calls) != 0 {
			t.Fatalf("unexpected commands: %v", calls)
		}
	}
}

func TestBorrowedTerminatedEc2HostWakeAndStartupCleanupWithoutSSH(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	parent := terminatedEc2ParkSession(t, core.SessionStateRunning)
	child := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	child.State = core.SessionStateStartupCleanup
	child.TargetTemplateID = parent.TargetTemplateID
	target := parent.Target.(core.TargetLocatorSshPodman)
	target.BorrowedFrom = &parent.ID
	child.Target, child.TargetRuntime = target, parent.TargetRuntime
	relation := failedSubagentRelation(child.ID)
	relation.ParentSessionID = parent.ID
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	controller := loadedParkController(t)
	executor := newWakeTarget(t)
	backend, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: child.Target, Runtime: child.TargetRuntime, SessionID: child.ID})
	requireNoError(t, err)
	// Older borrowers can lack an identity of their own.
	controller.State.Sessions.IndexMut(child.ID).TargetRuntime = nil
	err = controller.startParkedTarget(child.ID, &backend, executor)
	var refusal core.Refusal
	if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindPrecondition || errors.Is(err, errParkedContainerMissing) || !strings.Contains(err.Error(), "EC2 host for this sub-agent was terminated") || !strings.Contains(err.Error(), "Close the sub-agent") {
		t.Fatalf("child wake: %v", err)
	}
	controller.State.Sessions.IndexMut(child.ID).TargetRuntime = child.TargetRuntime
	environments, err := store.WorkerEnvironments(child.ID)
	requireNoError(t, err)
	if len(environments) != 1 || environments[0].OwnerSessionID != parent.ID {
		t.Fatalf("borrowed environments: %#v", environments)
	}
	// A worker's recorded placement also suffices without the environment runtime.
	environments[0].Placement.Runtime = nil
	store.WorkerTestScope(t.Context(), child.ID, func(ctx context.Context) struct{} {
		requireNoError(t, stopWorkersInEnvironmentsWithLoss(ctx, child.ID, &controller.Config, executor, []*store.EnvironmentRecord{&environments[0]}, nil))
		requireNoError(t, controller.CleanupFailedStartupControlled(ctx, child.ID, executor, nil))
		return struct{}{}
	})
	stored, err := store.ReadDurableSessionRecord(child.ID)
	requireNoError(t, err)
	if stored.State != core.SessionStateError {
		t.Fatalf("child after cleanup: %v", stored.State)
	}
	if calls := executor.recordedPurposes(); len(calls) != 0 {
		t.Fatalf("unexpected commands: %v", calls)
	}
}

// Hard-won: #2297: a bare SSH locator names no owner, and asking it for one
// panicked every wake of a parked sub-agent there.
func TestWakeOfABareSSHSubagentAsksTheEnvironmentOwnersHost(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	parent := terminatedEc2ParkSession(t, core.SessionStateRunning)
	bare := core.TargetLocatorSshBare{Host: "host", Workspace: "/srv/workspaces/" + parent.ID}
	parent.Target = bare
	parent.TargetRuntime.Kind = core.LocatorKindName(bare)
	requireNoError(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	child.State = core.SessionStateParked
	child.TargetTemplateID = parent.TargetTemplateID
	target, err := borrowedLocator(bare, parent.ID, child.ID)
	requireNoError(t, err)
	child.Target, child.TargetRuntime = target, parent.TargetRuntime
	relation := failedSubagentRelation(child.ID)
	relation.ParentSessionID = parent.ID
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	controller := loadedParkController(t)
	executor := newWakeTarget(t)
	backend, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: child.Target, Runtime: child.TargetRuntime, SessionID: child.ID})
	requireNoError(t, err)

	// Older borrowers can lack an identity of their own.
	controller.State.Sessions.IndexMut(child.ID).TargetRuntime = nil
	err = controller.startParkedTarget(child.ID, &backend, executor)
	var refusal core.Refusal
	if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "EC2 host for this sub-agent was terminated") {
		t.Fatalf("wake on the terminated host: %v", err)
	}
	// Any other SSH host has no container to start, and the wake goes on.
	controller.State.Sessions.IndexMut(parent.ID).TargetRuntime = nil
	requireNoError(t, controller.startParkedTarget(child.ID, &backend, executor))
	if calls := executor.recordedPurposes(); len(calls) != 0 {
		t.Fatalf("unexpected commands: %v", calls)
	}
}

// Hard-won: #2353: a Move retried after its parked source was woken skipped its capture and lost the newer work
func TestMoveAfterAWakeCapturesTheParkedSourceAgain(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	for _, mode := range []struct {
		name     string
		wakeDies bool
		cleanup  bool
		cause    error
	}{
		{name: "failed Move", cause: errors.New("destination failed")},
		{name: "cancelled Move", cause: core.OperationCancelled("cancelled")},
		{name: "cancelled Move with its destination left to clean up", cause: core.OperationCancelled("cancelled"), cleanup: true},
		{name: "failed wake", cause: errors.New("destination failed"), wakeDies: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("MJ_DATA_DIR", t.TempDir())
			installIsolatedWriter(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			id := core.LatchRelaySession
			controller := wakingTopLevelController(t, t.TempDir())
			_, workerRoot, err := controller.workerPlacement(ctx, id)
			requireNoError(t, err)
			executor := &topLevelWakeTarget{wakeTarget: newWakeTarget(t)}
			if executor.container != nil {
				workerRoot = executor.container.path(workerRoot)
			}
			requireNoError(t, os.MkdirAll(workerRoot, 0o700))
			if mode.wakeDies {
				executor.deadBeforeStart.Store(true)
				executor.failedBootJournal = &failedBootJournal{path: filepath.Join(workerRoot, core.RelayStateFile), marker: failedBootMarkerAbsent}
			}

			// A Move captured the parked source, and failed without returning it.
			source := *controller.State.Sessions.Index(id)
			closing := source
			closing.State = core.SessionStateClosing
			requireNoError(t, store.SaveLifecycleSession(&closing))
			publishTestGeneration(t, id, 1, "capture", "{}")
			requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
			operation := SourceRecoveryOperation(&source)
			operation.RecoverySession = &source
			operation.Phase = core.MovePhaseDestinationStarting
			if mode.cleanup {
				instance := "i-0123456789abcdef0"
				runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS})
				operation.PreparedDestination = &core.PreparedMoveDestination{Runtime: runtime, State: core.PreparedDestinationStateCleanupPending{InstanceID: &instance}}
			}
			requireNoError(t, store.SaveMoveSourceCut(&operation))
			requireNoError(t, store.SaveLifecycleSession(&source))
			var finisher core.CommandExecutor = core.ProcessExecutor{}
			if mode.cleanup {
				finisher = suspendCancellingFailingExecutor{}
			}
			_, err = controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: mode.cause}, finisher)
			requireNoError(t, err)
			reload := func() (*core.MoveOperation, *core.SessionRecord) {
				t.Helper()
				state, err := store.LoadState()
				requireNoError(t, err)
				controller.State = state
				saved, err := store.LoadMoveOperation(id)
				requireNoError(t, err)
				return saved, controller.State.Sessions.GetShared(id)
			}
			saved, record := reload()
			if record.State != core.SessionStateParked || !core.RetryMoveOperation(saved, record, &operation.Selection) {
				t.Fatalf("a %s session offers no retry of %+v", record.State, saved)
			}

			admission := store.SessionAdmission(id)
			err = controller.UnparkSession(ctx, &admission, id, nil, nil, executor, prepareTestWake(t, &controller, ctx, executor), nil)
			if (err != nil) != mode.wakeDies {
				t.Fatalf("wake: %v", err)
			}
			_, record = reload()
			parked := *record
			parked.State = core.SessionStateParked
			requireNoError(t, store.SaveLifecycleSession(&parked))

			saved, record = reload()
			if mode.cleanup {
				if saved.PreparedDestination == nil || !saved.PreparedDestination.OwnsResource() {
					t.Fatalf("the wake lost the pending cleanup: %+v", saved.PreparedDestination)
				}
				saved.PreparedDestination.State = core.PreparedDestinationStateReleased{}
				requireNoError(t, RecordFinishedMoveRecovery(&controller.State, saved))
				saved, record = reload()
			}
			if saved.HoldsSourceEnvironment() || core.RetryMoveOperation(saved, record, &operation.Selection) {
				t.Fatalf("the Move still offers its old capture: %+v", saved)
			}
			if closeRefusedByUnsealedMove(saved) {
				t.Fatal("the Move blocks Suspend of the session it released")
			}
			channels := spawnLatchSessionManager(ctx, t)
			next := SourceRecoveryOperation(record)
			next.OperationID = "next-move"
			err = controller.executeCrossTargetMove(ctx, &admission, &next, nil, suspendCancellingFailingExecutor{}, &channels.Control, &MoveSourceRelay{})
			if err == nil || !strings.Contains(err.Error(), "Move cancelled before source interruption") {
				t.Fatalf("the next Move did not start with a capture: %v", err)
			}
			shutdownLatchSessionManager(ctx, t, channels)
		})
	}
}

func TestStopIdleWorkerSkipsConfirmedTerminatedEc2HostWithoutSSH(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	channels := spawnLatchSessionManager(ctx, t)
	defer shutdownLatchSessionManager(ctx, t, channels)

	parent := terminatedEc2ParkSession(t, core.SessionStateRunning)

	// 1. Top-level IdleParkDeadWorker skips probing a confirmed-terminated EC2 host.
	ctrl := loadedParkController(t)
	exec := newWakeTarget(t)
	parentAdmission := store.SessionAdmission(parent.ID)
	outcome, refused, err := ctrl.ParkIdleSession(ctx, &parentAdmission, parent.ID, IdlePark{
		Mode:    IdleParkDeadWorker,
		Recheck: func() (string, error) { return "", nil },
		TookIn:  func(string, *core.NotificationStack) bool { return true },
	}, exec, &channels.Control)
	requireNoError(t, err)
	if outcome != ParkOutcomeNotRunning || refused != "" {
		t.Fatalf("top-level idle park = (%v, %q), want (NotRunning, \"\")", outcome, refused)
	}

	// 2. Error sub-agent (both direct TargetRuntime and legacy borrower with nil TargetRuntime)
	// settles FailSubagentStartWorker without probing SSH and preserves its original LastError.
	originalErr := "the suspension did not finish"
	errChild := store.CheckpointTestSession("11111111111111111111111111111111")
	errChild.State = core.SessionStateError
	errChild.LastError = &originalErr
	errChild.TargetTemplateID = parent.TargetTemplateID
	borrowedTarget := parent.Target.(core.TargetLocatorSshPodman)
	borrowedTarget.BorrowedFrom = &parent.ID
	errChild.Target, errChild.TargetRuntime = borrowedTarget, parent.TargetRuntime
	errRel := failedSubagentRelation(errChild.ID)
	errRel.ParentSessionID = parent.ID
	errRel.RequestKey = "req-err"
	requireNoError(t, store.SaveSubagentSession(&errChild, &errRel))

	for _, nilRuntime := range []bool{false, true} {
		ctrl = loadedParkController(t)
		if nilRuntime {
			ctrl.State.Sessions.IndexMut(errChild.ID).TargetRuntime = nil
		}
		admission := store.SessionAdmission(errChild.ID)
		outcome, err = ctrl.FailSubagentStartWorker(ctx, &admission, errChild.ID, "later startup rejection", exec, &channels.Control)
		requireNoError(t, err)
		if outcome != ParkOutcomeParked {
			t.Fatalf("error child (nilRuntime=%v) outcome = %v, want Parked", nilRuntime, outcome)
		}
		stored, err := store.ReadDurableSessionRecord(errChild.ID)
		requireNoError(t, err)
		if stored.State != core.SessionStateError || stored.LastError == nil || *stored.LastError != originalErr {
			t.Fatalf("error child (nilRuntime=%v) stored = %v / %v, want Error / %q", nilRuntime, stored.State, stored.LastError, originalErr)
		}
	}

	// 3. Running sub-agent: housekeeping ParkSubagentWorker skips without SSH, while
	// FailSubagentStartWorker records Error with cause without SSH.
	runChild := store.CheckpointTestSession("22222222222222222222222222222222")
	runChild.State = core.SessionStateRunning
	runChild.TargetTemplateID = parent.TargetTemplateID
	runChild.Target, runChild.TargetRuntime = borrowedTarget, parent.TargetRuntime
	runRel := failedSubagentRelation(runChild.ID)
	runRel.ParentSessionID = parent.ID
	runRel.RequestKey = "req-run"
	requireNoError(t, store.SaveSubagentSession(&runChild, &runRel))

	ctrl = loadedParkController(t)
	runAdmission := store.SessionAdmission(runChild.ID)
	outcome, err = ctrl.ParkSubagentWorker(ctx, &runAdmission, runChild.ID, exec, &channels.Control, nil, nil)
	requireNoError(t, err)
	if outcome != ParkOutcomeNotRunning {
		t.Fatalf("running child housekeeping park = %v, want NotRunning", outcome)
	}
	ctrl = loadedParkController(t)
	runCause := "startup config rejected"
	outcome, err = ctrl.FailSubagentStartWorker(ctx, &runAdmission, runChild.ID, runCause, exec, &channels.Control)
	requireNoError(t, err)
	if outcome != ParkOutcomeParked {
		t.Fatalf("running child FailSubagentStartWorker = %v, want Parked", outcome)
	}
	stored, err := store.ReadDurableSessionRecord(runChild.ID)
	requireNoError(t, err)
	if stored.State != core.SessionStateError || stored.LastError == nil || *stored.LastError != runCause {
		t.Fatalf("running child after fail = %v / %v, want Error / %q", stored.State, stored.LastError, runCause)
	}
	if calls := exec.recordedPurposes(); len(calls) != 0 {
		t.Fatalf("unexpected SSH/worker commands on confirmed-terminated EC2 host: %v", calls)
	}
}
