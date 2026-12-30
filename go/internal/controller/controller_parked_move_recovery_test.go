// Recovery of a parked in-place Move whose daemon was replaced after the wake
// committed and before the destination's worker was seen to start.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// interruptedParkedMove is the state one daemon leaves for the next: the wake
// is committed, and the next daemon has loaded its own state from the store.
type interruptedParkedMove struct {
	controller Controller
	source     core.SessionRecord
	operation  core.MoveOperation
	target     *wakeTarget
	executor   core.CommandExecutor
}

// parkedMoveStage is how far the replaced daemon got with the wake.
type parkedMoveStage int

const (
	// beforeWake: the foreground Move has saved its operation.
	beforeWake parkedMoveStage = iota
	// wakeCommitted: only the store knows about the wake.
	wakeCommitted
	// launchPublished: the worker's root holds the launch, and the intent waits
	// for a worker that was never started.
	launchPublished
	launchWithoutSourceNative
	// The source accepted a prompt before wake and left it queued.
	launchWithQueuedPrompt
	launchWithUnusedNative
	launchWithoutCut
	// workerDied: a worker accepted the launch and exited, because its
	// directory was gone.
	workerDied
)

// interruptParkedMove prepares a parked Move and stops at the given stage.
// The Move keeps the harness: with another one, running it again would first
// need a handoff from the source's transcript.
func interruptParkedMove(t *testing.T, topLevel bool, stage parkedMoveStage, marker failedBootMarker) interruptedParkedMove {
	t.Helper()
	launched := stage == workerDied
	ctx := context.Background()
	root := t.TempDir()
	target := newWakeTarget(t)
	target.relayRoot = root
	requireNoError(t, os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600))
	requireNoError(t, os.WriteFile(filepath.Join(root, "park-processes"), []byte("0"), 0o600))
	var controller Controller
	var executor core.CommandExecutor = target
	if topLevel {
		controller = wakingTopLevelController(t, root)
		executor = &topLevelWakeTarget{wakeTarget: target, started: true}
	} else {
		controller = wakingControllerWithRelay(t, root, 0, false)
	}
	workerRoot := parkWorkerRootOnHost(t, &controller)
	requireNoError(t, os.MkdirAll(workerRoot, 0o700))

	thread, effort := "source-thread", "high"
	record := controller.State.Sessions.GetMut(core.LatchRelaySession)
	record.NativeSessionID = &thread
	if stage == launchWithoutSourceNative {
		record.NativeSessionID = nil
	}
	record.OracleChoice = &core.SubagentChoice{Model: "source-oracle", Effort: &effort}
	requireNoError(t, store.SaveSession(controller.State.Sessions.Index(core.LatchRelaySession)))
	var parkedAt *core.ParkedMoveCut
	switch stage {
	case beforeWake, wakeCommitted, launchPublished, launchWithoutSourceNative, workerDied:
		parkedAt = emptyParkedMoveCut()
	case launchWithoutCut:
		// An older daemon left no journal cut.
	case launchWithQueuedPrompt, launchWithUnusedNative:
		relay := openUnusedParkedRelay(t, root, thread)
		if stage == launchWithQueuedPrompt {
			reply := relay.Handle(core.RelayRequestEnvelope{
				RequestID: queuedBeforeWake, ProtocolVersion: core.RelayProtocolVersion,
				Request: core.RelayRequestSubmit{CommandID: queuedBeforeWake, Command: core.RelayCommandPrompt{Prompt: textPrompt("Finish the queued assignment.")}},
			})
			if _, ok := reply.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("queue prompt: %+v", reply.Body)
			}
		}
		saveParkedRelayHistory(t, relay)
		relay.Shutdown()
		parkedAt = parkedRelayCut(t, root)
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	controller.State = state
	source := *controller.State.Sessions.Index(core.LatchRelaySession)

	operation := SourceRecoveryOperation(&source)
	operation.OperationID = "failed-boot-move"
	operation.InPlace = true
	operation.Phase = core.MovePhaseDestinationStarting
	template := source.TargetTemplateID
	if currentParkPlacement(t) == parkOnLocalBare {
		// Two templates of one bare machine share the environment.
		template = "other-bare"
		controller.Config.Targets[template] = controller.Config.Targets[source.TargetTemplateID]
	}
	operation.Selection.TargetTemplateID = &template
	operation.Selection.OracleChoice = &core.SubagentChoice{Model: "destination-oracle", Effort: &effort}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	if source.Subagents != nil && reflect.DeepEqual(*source.Subagents, policy) {
		t.Fatal("the fixture must change the sub-agent policy")
	}
	operation.Selection.Subagents = &policy
	destinationProfile := controller.Config.Profiles["codex"]
	requireNoError(t, os.WriteFile(filepath.Join(destinationProfile.Home, "auth.json"), []byte("{}"), 0o600))
	controller.Config.Profiles["destination"] = destinationProfile
	requireNoError(t, store.SaveMoveOperation(&operation))

	target.deadBeforeStart.Store(true)
	target.failedBootJournal = &failedBootJournal{path: filepath.Join(workerRoot, core.RelayStateFile), marker: marker, nextBootStarts: !launched}
	if stage == beforeWake {
		return interruptedParkedMove{controller: controller, source: source, operation: operation, target: target, executor: executor}
	}

	backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	parkedWith, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	moved := Controller{Config: controller.Config, State: controller.State}
	requireNoError(t, moved.applyInPlaceDestination(&operation))
	destination := *moved.State.Sessions.Index(core.LatchRelaySession)
	controller.State.Sessions.Insert(core.LatchRelaySession, source)

	owner, err := store.WorkerTestPermit(ctx, core.LatchRelaySession, "the replaced daemon's parked Move")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no worker permit")
	}
	scoped := owner.ScopeBlocking(ctx)
	requireNoError(t, store.BeginSessionUnpark(scoped, core.LatchRelaySession,
		&store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: source.Target, ParkedAt: parkedAt}, &destination, nil))
	if stage != wakeCommitted {
		for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
			requireNoError(t, store.AdvanceWorkerRestart(scoped, core.LatchRelaySession, owner.OperationID(), phase))
		}
		launch, err := moved.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
		requireNoError(t, err)
		launch.ParkedMove = &core.ParkedMoveLaunch{OperationID: operation.OperationID}
		if marker == failedBootMarkerStarted {
			handoff := "continue testing the previous implementation"
			launch.ParkedMove.PromptContext = &handoff
			launch.ParkedMove.DiscardNativeSessionID = &thread
			launch.ParkedMove.DiscardQueuedPrompts = true
			launch.ParkedMove.QuotaContinuation = &core.InitialWorkerCommand{
				CommandID: "saved-quota-continuation",
				Command:   core.RelayCommandPrompt{Prompt: core.PromptBlocks()},
			}
		}
		settings, err := json.Marshal(launch)
		requireNoError(t, err)
		published := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending, BuildID: core.WorkerBuildID(), BootInputs: "/fixture/boot.json"}
		files := map[string][]byte{core.FencedWorkerSettingsFile: settings}
		if launched {
			published.State = worker.LaunchAccepted
			files[core.FencedWorkerExitFile], err = json.Marshal(map[string]any{"launch_id": owner.OperationID(), "reason": "startup failed",
				"harness_startup_failure": map[string]string{"message": "workspace disappeared", "kind": "working_directory_unavailable"}})
			requireNoError(t, err)
		}
		files[core.WorkerLaunchStateFile], err = json.Marshal(published)
		requireNoError(t, err)
		for name, data := range files {
			requireNoError(t, os.WriteFile(filepath.Join(workerRoot, name), data, 0o600))
		}
		target.launch.With(func(record *worker.LaunchRecord) { *record = published })
	} else {
		requireNoError(t, parkedWith.Write(filepath.Join(workerRoot, "launch.json")))
	}
	owner.Release()

	// The next daemon knows only what the store and the target hold.
	state, err = store.LoadState()
	requireNoError(t, err)
	controller.State = state
	requireNoError(t, executor.EndResumableWork("recover parked Move"))
	return interruptedParkedMove{controller: controller, source: source, operation: operation, target: target, executor: executor}
}

// recoverMove runs what the next daemon's startup runs for the Move.
func (m *interruptedParkedMove) recoverMove(t *testing.T) core.MoveOutcome {
	t.Helper()
	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	request := errors.New("prepare worker")
	outcome, err := m.controller.RecoverMoveManagedControlled(ctx, &admission, m.operation, m.executor, &channels.Control, LifecycleWorker{Request: request})
	if errors.Is(err, request) {
		op, loadErr := store.LoadMoveOperation(core.LatchRelaySession)
		requireNoError(t, loadErr)
		outcome, err = m.controller.RecoverMoveManagedControlled(ctx, &admission, *op, m.executor, &channels.Control, LifecycleWorker{Prepared: prepareTestWake(t, &m.controller, ctx, m.executor)})
	}
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	return outcome
}

func (m *interruptedParkedMove) workerStarts() int {
	starts := 0
	for _, purpose := range m.target.recordedPurposes() {
		if purpose == "start detached Mjolnir worker" {
			starts++
		}
	}
	return starts
}

// requireParkedOnSource checks that the session is as it was before the Move.
func (m *interruptedParkedMove) requireParkedOnSource(t *testing.T) *core.SessionRecord {
	t.Helper()
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateParked {
		t.Fatalf("state = %q, want parked", record.State)
	}
	for _, field := range []struct {
		name      string
		got, want any
	}{
		{"last_profile", record.LastProfile, m.source.LastProfile},
		{"harness_kind", record.HarnessKind, m.source.HarnessKind},
		{"target_template_id", record.TargetTemplateID, m.source.TargetTemplateID},
		{"native_session_id", record.NativeSessionID, m.source.NativeSessionID},
		{"subagents", record.Subagents, m.source.Subagents},
		{"oracle_choice", record.OracleChoice, m.source.OracleChoice},
	} {
		if !reflect.DeepEqual(field.got, field.want) {
			t.Errorf("%s = %#v, want the source's %#v", field.name, field.got, field.want)
		}
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatalf("the settled boot's intent survived: %+v", pending)
	}
	return record
}

func eachParkedRole(t *testing.T, run func(t *testing.T, topLevel bool)) {
	for _, role := range []struct {
		name     string
		topLevel bool
	}{{"child", false}, {"top-level", true}} {
		t.Run(role.name, func(t *testing.T) {
			if !subagentParkInChild(t) {
				return
			}
			installIsolatedWriter(t)
			run(t, role.topLevel)
		})
	}
}

// Hard-won: #2228: a daemon replaced during the boot of a parked Move restarted the dead destination forever instead of returning to the source.
func TestRecoveredParkedMoveWhoseWorkerDiedReturnsToTheSource(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerAbsent)
		outcome := move.recoverMove(t)
		if outcome.Outcome != "failed" || !strings.Contains(optionalString(outcome.Error), "simulated destination harness startup failure") {
			t.Fatalf("outcome = %+v, error %s", outcome, optionalString(outcome.Error))
		}
		move.requireParkedOnSource(t)
		saved, err := store.LoadMoveOperation(core.LatchRelaySession)
		requireNoError(t, err)
		if saved == nil || saved.IsActive() {
			t.Fatalf("the Move still owns the session: %+v", saved)
		}
		// The container fixture opens a host checkout, which only a bare
		// target can prepare.
		if currentParkPlacement(t) == parkInContainer {
			return
		}
		state, err := store.LoadState()
		requireNoError(t, err)
		move.controller.State = state
		selection := move.operation.Selection
		selection.TargetTemplateID = &move.source.TargetTemplateID
		// A child may not change these.
		selection.Subagents, selection.OracleChoice = nil, nil
		catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
		if _, err := move.controller.PrepareMoveSessionControlled(context.Background(), catalog, selection, newWakeTarget(t), nil, nil); err != nil {
			t.Fatalf("a new Move is refused: %v", err)
		}
	})
}

// workerDiesWhileObserved is a target whose worker lives until the daemon
// starts to observe it.
type workerDiesWhileObserved struct {
	core.CommandExecutor
	target *wakeTarget
}

func (w workerDiesWhileObserved) BeginResumableWork() error {
	w.target.deadBeforeStart.Store(true)
	return w.CommandExecutor.BeginResumableWork()
}

func TestRecoveredParkedMoveWhoseWorkerDiesWhileObservedReturnsToTheSource(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		if currentParkPlacement(t) == parkInContainer {
			// The container's stand-in relay always answers.
			return
		}
		move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerAbsent)
		// The root has no holder and refuses every connection.
		core.InstallScriptOnlyFake(parkWorkerRootOnHost(t, &move.controller), "hel",
			"#!/bin/sh\ncase \" $* \" in *\" holder \"*) exit 0 ;; esac\nexit 1\n")
		move.target.deadBeforeStart.Store(false)
		move.executor = workerDiesWhileObserved{CommandExecutor: move.executor, target: move.target}
		if outcome := move.recoverMove(t); outcome.Outcome != "failed" {
			t.Fatalf("outcome = %+v, error %s", outcome, optionalString(outcome.Error))
		}
		move.requireParkedOnSource(t)
	})
}

func TestRecoveredParkedMoveThatTookEffectKeepsTheDestination(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerStarted)
		if outcome := move.recoverMove(t); outcome.Outcome != "interrupted" {
			t.Fatalf("outcome = %+v", outcome)
		}
		if move.workerStarts() == 0 {
			t.Fatal("recovery did not start the destination again")
		}
		record, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if record.State != core.SessionStateRunning || record.LastProfile != "destination" {
			t.Fatalf("the session is %s on %s", record.State, record.LastProfile)
		}
	})
}

func TestForeignWorkerStartCannotReplaceDeadParkedMoveBoot(t *testing.T) {
	for _, path := range []string{"durable start", "checkpoint restart", "installed worker fallback"} {
		t.Run(path, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerAbsent)
				move.requireForeignStartRefused(t, func(ctx context.Context, owner *store.WorkerPermit) error {
					id := move.source.ID
					backend, root, err := move.controller.workerPlacement(ctx, id)
					requireNoError(t, err)
					plan, err := targets.ReconnectPlan(&backend, id)
					requireNoError(t, err)
					reconnect := &plan.Commands[0]
					launch, settings, err := readLaunchConfig(&backend, id, root, move.executor)
					requireNoError(t, err)
					if path == "durable start" {
						return workerstaging.StartWorkerDurably(ctx, owner, move.source.Target, move.executor, &backend, root, &move.controller.Config.Github, settings)
					}
					var relay sessionruntime.StandaloneSession
					if path == "checkpoint restart" {
						relay, err = move.controller.restartWorkerForCheckpointOnly(ctx, id, move.executor, &backend, root, reconnect)
					} else {
						launch.RunMode = core.WorkerRunModeCheckpointOnly
						relay, err = move.controller.startInstalledWorker(ctx, id, move.executor, installedWorkerRestart{
							Backend: &backend, WorkerRoot: root, Reconnect: reconnect,
							Launch: &launch, Prepared: true, Messages: &restartForCheckpoint,
						})
					}
					if err == nil {
						relay.Close()
					}
					return err
				})
			})
		})
	}
}

func TestCheckoutRestartCannotReplaceLiveParkedMoveBoot(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
		move.requireForeignStartRefused(t, func(ctx context.Context, _ *store.WorkerPermit) error {
			_, err := move.controller.restartWorkerAfterCheckoutRecovery(ctx, move.source.ID, resumeRepair{}, &workerlaunch.StagedWorkerProfile{}, move.executor)
			return err
		})
	})
}

func (m *interruptedParkedMove) requireForeignStartRefused(t *testing.T, start func(context.Context, *store.WorkerPermit) error) {
	t.Helper()
	id := m.source.ID
	ctx := t.Context()
	owner, err := store.WorkerTestPermit(ctx, id, "unrelated worker start")
	requireNoError(t, err)
	defer owner.Release()
	before, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	if before == nil || !before.HasParkedSource || owner.OwnsBoot(before.OperationID) {
		t.Fatalf("expected a foreign parked Move boot, got %+v", before)
	}
	var published worker.LaunchRecord
	m.target.launch.With(func(record *worker.LaunchRecord) { published = *record })
	startErr := start(owner.ScopeBlocking(ctx), owner)
	after, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	if _, refused := core.RefusalOf(startErr); !refused || !reflect.DeepEqual(after, before) || m.workerStarts() != 0 {
		t.Errorf("start error = %v, boot = %+v after %d starts, want refusal preserving %+v", startErr, after, m.workerStarts(), before)
	}
	m.target.launch.With(func(record *worker.LaunchRecord) {
		if !reflect.DeepEqual(*record, published) {
			t.Errorf("launch changed from %+v to %+v", published, *record)
		}
	})
}

// A journal that cannot be read says nothing about who owns the session, so
// the boot stays as it is for a recovery that can read it.
func TestRecoveredParkedMoveWithAnUnreadableJournalStaysPending(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerUnreadable)
		before, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if outcome := move.recoverMove(t); outcome.Outcome != "interrupted" {
			t.Fatalf("outcome = %+v", outcome)
		}
		after, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if !reflect.DeepEqual(after, before) || move.workerStarts() != 0 {
			t.Fatalf("boot = %+v after %d starts, want %+v", after, move.workerStarts(), before)
		}
	})
}

// A daemon can stop at any point between the wake's commit and the worker's
// start. Before the launch is published, the root still holds the settings the
// session parked with, and starting those would run the source under a record
// that names the destination.
func TestRecoveredParkedMoveThatNeverLaunchedRunsAgainWithItsOwnSettings(t *testing.T) {
	for _, stage := range []struct {
		name  string
		stage parkedMoveStage
	}{{"wake committed", wakeCommitted}, {"launch published", launchPublished}} {
		t.Run(stage.name, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				move := interruptParkedMove(t, topLevel, stage.stage, failedBootMarkerAbsent)
				var published worker.LaunchRecord
				move.target.launch.With(func(record *worker.LaunchRecord) { published = *record })
				outcome := move.recoverMove(t)
				var read *worker.LaunchRecord
				move.target.launchAtReceiptCheck.With(func(first **worker.LaunchRecord) { read = *first })
				if read == nil {
					t.Fatalf("recovery did not read the journal for the Move; purposes %v", move.target.recordedPurposes())
				}
				// A worker can still accept a pending launch and take the Move
				// after the journal was read without it.
				if stage.stage == launchPublished && (read.OperationID != published.OperationID || read.State != worker.LaunchRevoked) {
					t.Fatalf("recovery read the journal while the launch was %+v, want %s revoked", *read, published.OperationID)
				}
				if outcome.Outcome != "completed" {
					t.Fatalf("outcome = %+v, error %s, purposes %v", outcome, optionalString(outcome.Error), move.target.recordedPurposes())
				}
				if starts := move.workerStarts(); starts != 1 {
					t.Fatalf("recovery started the destination %d times, want 1", starts)
				}
				var launch core.WorkerLaunchConfig
				var err error
				move.target.settings.With(func(data *[]byte) { err = json.Unmarshal(*data, &launch) })
				requireNoError(t, err)
				if launch.ParkedMove == nil || launch.ParkedMove.OperationID != move.operation.OperationID {
					t.Fatalf("the launch does not carry the Move: %+v", launch.ParkedMove)
				}
				record, err := store.LoadSessionRecord(core.LatchRelaySession)
				requireNoError(t, err)
				if record.State != core.SessionStateRunning || record.LastProfile != "destination" {
					t.Fatalf("the session is %s on %s", record.State, record.LastProfile)
				}
			})
		})
	}
}

// unreachableTarget is a target that does not answer while down is set. Once
// it answers, the worker's exit record is read from its real files.
type unreachableTarget struct {
	core.CommandExecutor
	down *atomic.Bool
}

func (u unreachableTarget) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if u.down.Load() {
		return core.CommandOutput{}, errors.New("ssh: connect to host: No route to host")
	}
	if command.Purpose == "read the Mjolnir worker's exit record" {
		return core.ProcessExecutor{}.Execute(command)
	}
	return u.CommandExecutor.Execute(command)
}

// recoverAsActor runs what the session actor runs when it cannot connect.
func (m *interruptedParkedMove) recoverAsActor(t *testing.T) sessionruntime.WorkerRecoveryOutcome {
	t.Helper()
	ctx := context.Background()
	state, err := store.LoadState()
	requireNoError(t, err)
	m.controller.State = state
	saved, err := store.LoadMoveOperation(core.LatchRelaySession)
	requireNoError(t, err)
	plan, err := m.controller.WorkerRecoveryPlan(ctx, core.LatchRelaySession, saved)
	requireNoError(t, err)
	id := core.LatchRelaySession
	outcome, err := sessionruntime.RecoverWorkerControlledPrepared(ctx, plan, false, &id, m.executor)
	requireNoError(t, err)
	return outcome
}

// The session actor may see the target again before Move recovery does. The
// start is still the Move's, so a destination that fails then has a source to
// return to.
//
// Hard-won: #2280: the session actor settled a start that Move recovery had left pending, which lost the source.
func TestSessionActorLeavesAPendingParkedMoveToMoveRecovery(t *testing.T) {
	for _, boot := range []struct {
		name  string
		stage parkedMoveStage
		// exitRecord: the dead worker recorded why it did not start.
		exitRecord bool
		// unreadable: the target answers, and the worker's journal does not.
		unreadable bool
	}{
		{"died with a startup failure", workerDied, true, false},
		{"died without a record", workerDied, false, false},
		{"launch pending", launchPublished, false, false},
		{"never launched", wakeCommitted, false, false},
		{"journal unreadable", launchPublished, false, true},
	} {
		t.Run(boot.name, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				move := interruptParkedMove(t, topLevel, boot.stage, failedBootMarkerUnreadable)
				if !boot.exitRecord {
					err := os.Remove(filepath.Join(parkWorkerRootOnHost(t, &move.controller), core.FencedWorkerExitFile))
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				}
				var down atomic.Bool
				down.Store(!boot.unreadable)
				move.executor = unreachableTarget{move.executor, &down}
				if outcome := move.recoverMove(t); outcome.Outcome != "interrupted" {
					t.Fatalf("outcome = %+v, error %s", outcome, optionalString(outcome.Error))
				}
				down.Store(false)
				move.target.failedBootJournal.marker = failedBootMarkerAbsent

				before, err := store.LoadWorkerRestart(core.LatchRelaySession)
				requireNoError(t, err)
				if before == nil || !before.HasParkedSource {
					t.Fatalf("Move recovery did not keep the start: %+v", before)
				}
				if outcome := move.recoverAsActor(t); outcome.Kind != sessionruntime.WorkerRecoveryOutcomeKindMoveOwnsBoot {
					t.Errorf("the session actor's recovery = %+v", outcome)
				}
				after, err := store.LoadWorkerRestart(core.LatchRelaySession)
				requireNoError(t, err)
				record, err := store.LoadSessionRecord(core.LatchRelaySession)
				requireNoError(t, err)
				if !reflect.DeepEqual(after, before) || move.workerStarts() != 0 || record.State != core.SessionStateRunning {
					t.Fatalf("the session actor left a %s session and start %+v after %d worker starts, want %+v",
						record.State, after, move.workerStarts(), before)
				}

				// The Move runs once more, and the destination fails again.
				move.target.failedBootJournal.nextBootStarts = false
				move.controller.State, err = store.LoadState()
				requireNoError(t, err)
				if outcome := move.recoverMove(t); outcome.Outcome != "failed" {
					t.Fatalf("outcome = %+v, error %s", outcome, optionalString(outcome.Error))
				}
				move.requireParkedOnSource(t)
			})
		})
	}
}

// actorLaunchTarget runs fencing and publication against the same root
// that Move recovery left behind, including the started-only journal.
type actorLaunchTarget struct {
	core.CommandExecutor
	target *wakeTarget
}

func (a actorLaunchTarget) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "read the Mjolnir worker's exit record" {
		root := filepath.Dir(a.target.failedBootJournal.path)
		data, err := os.ReadFile(filepath.Join(root, core.FencedWorkerExitFile))
		if errors.Is(err, os.ErrNotExist) {
			return core.CommandOutput{Stdout: []byte("null")}, nil
		}
		return core.CommandOutput{Stdout: data}, err
	}
	if slices.Contains(command.Args, "revoke-launch") {
		return a.launchCommand(command, nil)
	}
	return a.CommandExecutor.Execute(command)
}

func (a actorLaunchTarget) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !slices.Contains(command.Args, "publish-launch") {
		return a.CommandExecutor.ExecuteWithStdin(command, input)
	}
	return a.launchCommand(command, input)
}

func (a actorLaunchTarget) launchCommand(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	arg := func(name string) string { return command.Args[slices.Index(command.Args, name)+1] }
	root := filepath.Dir(a.target.failedBootJournal.path)
	revision, err := strconv.ParseUint(arg("--expected-revision"), 10, 64)
	if err != nil {
		return core.CommandOutput{}, err
	}
	state, id := worker.LaunchState(arg("--expected-state")), arg("--operation-id")
	var result worker.LaunchResult
	if input == nil {
		result, err = worker.RevokeLaunch(root, revision, state, id)
	} else {
		data, readErr := io.ReadAll(input)
		if readErr != nil {
			return core.CommandOutput{}, readErr
		}
		result, err = worker.PublishSettingsLaunch(root, revision, state, id, arg("--build-id"), data, arg("--settings-digest"))
	}
	if err != nil {
		return core.CommandOutput{}, err
	}
	record, err := worker.ReadLaunchRecord(root)
	a.target.launch.With(func(current *worker.LaunchRecord) { *current = record })
	return core.CommandOutput{Stdout: []byte(result)}, err
}

// Hard-won: #2324: the started receipt transfers ownership before the worker
// applies the handoff, queue disposition and quota continuation. The actor
// lost all three when the replacement worker also died before completion.
func TestSessionActorRestartsADestinationThatTookTheMove(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerStarted)
		requireNoError(t, os.Remove(filepath.Join(parkWorkerRootOnHost(t, &move.controller), core.FencedWorkerExitFile)))
		if outcome := move.recoverMove(t); outcome.Outcome != "interrupted" {
			t.Fatalf("outcome = %+v", outcome)
		}
		root := filepath.Dir(move.target.failedBootJournal.path)
		publishedMove := func(path string) *core.ParkedMoveLaunch {
			t.Helper()
			data, err := os.ReadFile(path)
			requireNoError(t, err)
			var launch core.WorkerLaunchConfig
			requireNoError(t, json.Unmarshal(data, &launch))
			return launch.ParkedMove
		}
		// The replacement accepted the launch before dying. A pending launch
		// would just be dispatched again with the original settings.
		record, err := worker.ReadLaunchRecord(root)
		requireNoError(t, err)
		owner, err := worker.WorkerRootOwnerAcquire(root)
		requireNoError(t, err)
		result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
		owner.Release()
		requireNoError(t, err)
		if result != worker.LaunchDidAccept {
			t.Fatalf("accept replacement: %s", result)
		}
		record, err = worker.ReadLaunchRecord(root)
		requireNoError(t, err)
		move.target.launch.With(func(current *worker.LaunchRecord) { *current = record })
		settings := filepath.Join(root, core.FencedWorkerSettingsFile)
		want := publishedMove(settings)
		if want == nil || want.PromptContext == nil || want.DiscardNativeSessionID == nil || !want.DiscardQueuedPrompts || want.QuotaContinuation == nil {
			t.Fatalf("Move recovery lost the launch inputs: %+v", want)
		}
		before := move.workerStarts()
		move.target.deadBeforeStart.Store(true)
		move.target.failedBootJournal.nextBootStarts = true
		move.executor = actorLaunchTarget{move.executor, move.target}
		if outcome := move.recoverAsActor(t); outcome.Kind == sessionruntime.WorkerRecoveryOutcomeKindMoveOwnsBoot || move.workerStarts() != before+1 {
			t.Fatalf("the session actor's recovery = %+v after %d more starts", outcome, move.workerStarts()-before)
		}
		actor, err := worker.ReadLaunchRecord(root)
		requireNoError(t, err)
		for _, path := range []string{settings, actor.BootInputs} {
			if got := publishedMove(path); !reflect.DeepEqual(got, want) {
				t.Errorf("actor published parked Move %+v in %s, want %+v", got, filepath.Base(path), want)
			}
		}
	})
}

func TestParkedMoveFailureSettlementPreservesConfirmedTargetLoss(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := interruptParkedMove(t, topLevel, wakeCommitted, failedBootMarkerAbsent)
		id := move.source.ID
		const detail = "destination target disappeared during boot"
		state, marked, err := store.MarkSessionTargetMissingIfCurrent(id, detail, now(), move.controller.State.Sessions.Index(id).UpdatedAt)
		requireNoError(t, err)
		saved, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		if !marked || saved == nil || saved.Phase != core.MovePhaseFailed || optionalString(saved.Error) != detail {
			t.Fatalf("target loss marked=%t, Move=%+v", marked, saved)
		}
		for _, cancelled := range []bool{false, true} {
			stale := move.operation
			stale.CancellationRequested = cancelled
			result := async.Result[struct{}]{Err: errors.New("temporary readiness disconnect")}
			got, err := move.controller.FinishMoveResult(&stale, result, move.executor)
			requireNoError(t, err)
			if got.Outcome != "failed" || optionalString(got.Error) != detail || move.controller.State.Sessions.Index(id).State != state {
				t.Fatalf("cancelled=%t, got %+v", cancelled, got)
			}
			after, err := store.LoadMoveOperation(id)
			requireNoError(t, err)
			if !reflect.DeepEqual(&stale, saved) || !reflect.DeepEqual(after, saved) {
				t.Fatalf("cancelled=%t, want %+v, adopted %+v, stored %+v", cancelled, saved, stale, after)
			}
		}
	})
}

func TestInterruptedParkedMoveFinalizer(t *testing.T) {
	for _, event := range []string{"target loss", "activation", "replacement"} {
		for _, order := range []string{"before", "after"} {
			t.Run(order+" "+event, func(t *testing.T) {
				eachParkedRole(t, func(t *testing.T, topLevel bool) {
					move := interruptParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
					id := move.source.ID
					observed := move.controller.State.Sessions.Index(id).UpdatedAt
					const detail = "destination target disappeared during boot"
					const disconnect = "temporary readiness disconnect"
					settle := func() {
						switch event {
						case "target loss":
							t.Helper()
							_, marked, err := store.MarkSessionTargetMissingIfCurrent(id, detail, now(), observed)
							requireNoError(t, err)
							if !marked {
								t.Fatal("interruption invalidated the target observation")
							}
						case "activation":
							intent, err := store.LoadWorkerRestart(id)
							requireNoError(t, err)
							owner, err := store.WorkerTestPermit(context.Background(), id, "activate parked Move")
							requireNoError(t, err)
							defer owner.Release()
							_, err = store.ActivateWorkerRestart(owner.ScopeBlocking(context.Background()), id, intent.OperationID, &core.RelayOperationalState{NativeSessionID: new("destination-thread")},
								&store.ParkedMoveReceipt{MoveID: move.operation.OperationID, BootID: intent.OperationID, State: store.ParkedMoveApplied})
							requireNoError(t, err)
						case "replacement":
							next := move.operation
							next.OperationID = "replacement"
							requireNoError(t, store.SaveMoveOperation(&next))
						}
					}
					if order == "after" {
						settle()
					}
					before, err := store.LoadSessionRecord(id)
					requireNoError(t, err)
					saved, err := store.LoadMoveOperation(id)
					requireNoError(t, err)
					notices, err := store.LoadSessionNotices(id)
					requireNoError(t, err)
					stale := move.operation
					stale.CancellationRequested = true
					got, err := move.controller.FinishMoveResult(&stale, async.Result[struct{}]{Err: errors.New(disconnect)}, move.executor)
					if order == "after" && event == "replacement" {
						if err == nil {
							t.Errorf("accepted obsolete Move: %+v", got)
						}
					} else {
						requireNoError(t, err)
					}
					after, err := store.LoadSessionRecord(id)
					requireNoError(t, err)
					if after.UpdatedAt != before.UpdatedAt || !reflect.DeepEqual(after.LastError, before.LastError) {
						t.Errorf("session changed from %s %q to %s %q", before.UpdatedAt, optionalString(before.LastError), after.UpdatedAt, optionalString(after.LastError))
					}
					pending, err := store.LoadSessionNotices(id)
					requireNoError(t, err)
					if !reflect.DeepEqual(pending, notices) {
						t.Errorf("notices changed from %+v to %+v", notices, pending)
					}
					row, err := store.LoadMoveOperation(id)
					requireNoError(t, err)
					if order == "before" {
						saved.Error = moveFinishPtr(disconnect)
						saved.UpdatedAt = row.UpdatedAt
						if got.Outcome != "interrupted" || !reflect.DeepEqual(row, saved) {
							t.Errorf("interrupted Move returned %q, stored error %q, cancellation %t (want %t)", got.Outcome, optionalString(row.Error), row.CancellationRequested, saved.CancellationRequested)
						}
						settle()
						row, err = store.LoadMoveOperation(id)
						requireNoError(t, err)
						pending, err = store.LoadSessionNotices(id)
						requireNoError(t, err)
					} else {
						if !reflect.DeepEqual(row, saved) || (event != "replacement" && !reflect.DeepEqual(&stale, saved)) {
							t.Errorf("finalizer failed to preserve winning Move %s/%s, stored %s/%s", saved.OperationID, saved.Phase, row.OperationID, row.Phase)
						}
					}
					switch event {
					case "replacement":
						if row.OperationID != "replacement" || row.Error != nil {
							t.Errorf("replacement changed: %s %q", row.OperationID, optionalString(row.Error))
						}
					case "activation":
						if row.Phase != core.MovePhaseCompleted || row.Error != nil || (order == "after" && got.Outcome != "completed") {
							t.Errorf("activation lost: %+v", got)
						}
					case "target loss":
						if order == "after" && (got.Outcome != "failed" || optionalString(got.Error) != detail) {
							t.Errorf("wrong target loss result: %+v", got)
						}
						if row.Phase != core.MovePhaseFailed || optionalString(row.Error) != detail || len(pending) != 1 || pending[0].Text != row.SwitchedInPlaceNotice(core.InPlaceMoveFailedAfterSwitch).English() {
							t.Errorf("Move %s error %q notices %+v", row.Phase, optionalString(row.Error), pending)
						}
					}
				})
			})
		}
	}
}

// #2324: repeated observations of a ready worker without Move receipts
// left the original parked source held indefinitely.
func TestNativeReadyParkedMoveWithoutReceipts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stage  parkedMoveStage
		marker failedBootMarker
	}{
		{"foreground", beforeWake, failedBootMarkerAbsent},
		{"recovery", launchPublished, failedBootMarkerAbsent},
		{"started during stop", launchPublished, failedBootMarkerStarted},
		{"applied during stop", launchPublished, failedBootMarkerPresent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				m := unclaimedParkedMove(t, topLevel, tc.stage, tc.marker)
				m.target.checkMoveAdmission = true
				if tc.stage == beforeWake {
					ctx := context.Background()
					prepared := prepareTestWake(t, &m.controller, ctx, m.executor)
					admission := store.SessionAdmission(m.source.ID)
					defer admission.Release()
					if err := m.controller.executeParkedInPlaceMove(ctx, &admission, &m.operation, m.executor, LifecycleWorker{Prepared: prepared}); err == nil {
						t.Fatal("foreground Move succeeded without receipts")
					}
				} else {
					outcome := m.recoverMove(t)
					want := "failed"
					if tc.marker != failedBootMarkerAbsent {
						want = "interrupted"
					}
					if outcome.Outcome != want {
						t.Fatalf("outcome %s, want %s: %s", outcome.Outcome, want, optionalString(outcome.Error))
					}
				}
				purposes := m.target.recordedPurposes()
				stop := slices.Index(purposes, "stop Mjolnir worker daemon")
				if stop < 0 || !slices.Contains(purposes[stop+1:], "probe Mjolnir worker daemon liveness") {
					t.Fatalf("expected stop followed by a death probe: %v", purposes)
				}
				var read *worker.LaunchRecord
				m.target.launchAtReceiptCheck.With(func(first **worker.LaunchRecord) { read = *first })
				if read == nil || read.State != worker.LaunchRevoked {
					t.Fatalf("expected receipt check after fencing, got %+v", read)
				}
				saved, err := store.LoadMoveOperation(m.source.ID)
				requireNoError(t, err)
				if tc.marker == failedBootMarkerAbsent {
					if m.target.moveExports.Load() == 0 {
						t.Error("missing stopped journal export")
					}
					record := m.requireParkedOnSource(t)
					failure := record.LastFailureFact()
					if saved.Phase != core.MovePhaseFailed || failure == nil || failure.Kind != core.SessionFailureMove ||
						!strings.Contains(failure.Text, "without the Move handoff") || optionalString(saved.Error) != failure.Text {
						t.Fatalf("expected a failed Move with the missing handoff diagnosis, got %+v, %+v", saved, failure)
					}
					return
				}
				requireAwake(t, "receipt during stop", "destination")
				intent, err := store.LoadWorkerRestart(m.source.ID)
				requireNoError(t, err)
				if saved.Phase != core.MovePhaseDestinationStarting || intent == nil || !intent.HasParkedSource {
					t.Fatalf("expected pending Move, got phase %s, intent %+v", saved.Phase, intent)
				}
			})
		})
	}
}

func unclaimedParkedMove(t *testing.T, topLevel bool, stage parkedMoveStage, marker failedBootMarker) interruptedParkedMove {
	t.Helper()
	m := interruptParkedMove(t, topLevel, stage, failedBootMarkerAbsent)
	// The live relay opens the native session without applying the Move.
	// Only the stopped-worker inspection sees receipts written during stop.
	requireNoError(t, os.Remove(filepath.Join(*m.source.ProjectDirectory, "staged-worker-root")))
	if stage != launchWithQueuedPrompt && stage != launchWithUnusedNative {
		// The latch defaults to a resumed session. A fresh, unused one
		// with the original identity is safe to roll back.
		openUnusedParkedRelay(t, m.target.relayRoot, *m.source.NativeSessionID).Shutdown()
	}
	m.target.failedBootJournal.marker = marker
	m.target.deadBeforeStart.Store(stage == beforeWake)
	return m
}

func TestUnclaimedParkedMoveRecoveryAfterUnreadableJournal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker failedBootMarker
	}{
		{"absent", failedBootMarkerAbsent}, {"started", failedBootMarkerStarted}, {"applied", failedBootMarkerPresent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				m := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerUnreadable)
				m.target.checkMoveAdmission = true
				first := m.recoverMove(t)
				if first.Outcome != "interrupted" || !m.target.deadBeforeStart.Load() || !slices.Contains(m.target.recordedPurposes(), "inspect stopped worker") {
					t.Fatalf("expected interrupted inspection after stop, got %+v, %v", first, m.target.recordedPurposes())
				}
				intent, err := store.LoadWorkerRestart(m.source.ID)
				requireNoError(t, err)
				if intent == nil || optionalString(intent.UnclaimedMoveID) != m.operation.OperationID {
					t.Fatalf("missing rollback decision on boot: %+v", intent)
				}
				// Each new daemon starts recovery with fresh admission.
				restart := func() {
					requireNoError(t, m.executor.EndResumableWork("recover parked Move"))
					state, err := store.LoadState()
					requireNoError(t, err)
					m.controller.State = state
					saved, err := store.LoadMoveOperation(m.source.ID)
					requireNoError(t, err)
					m.operation = *saved
				}
				requireNoError(t, m.executor.BeginResumableWork())
				restart()
				m.target.failedBootJournal.marker = tc.marker
				if tc.marker == failedBootMarkerAbsent {
					m.target.refuseSettlement.Store(true)
					interrupted := m.recoverMove(t)
					pending, err := store.LoadWorkerRestart(m.source.ID)
					requireNoError(t, err)
					if interrupted.Outcome != "interrupted" || m.target.refuseSettlement.Load() || pending == nil || pending.OperationID != intent.OperationID || !pending.HasParkedSource || optionalString(pending.UnclaimedMoveID) != m.operation.OperationID {
						t.Fatalf("handoff after export lost pending boot %s: %+v, %+v", intent.OperationID, interrupted, pending)
					}
					restart()
				}
				stageRelayWorkerRoot(t, *m.source.ProjectDirectory, &m.controller)
				outcome := m.recoverMove(t)
				if tc.marker != failedBootMarkerAbsent {
					requireAwake(t, "late Move receipt", "destination")
					if m.workerStarts() != 1 {
						t.Fatalf("expected one destination restart after a late receipt, got %d", m.workerStarts())
					}
					return
				}
				if stops := m.target.moveStops.Load(); stops != 1 {
					t.Errorf("got %d stops, want one", stops)
				}
				if m.workerStarts() != 0 || outcome.Outcome != "failed" || !strings.Contains(optionalString(outcome.Error), "without the Move handoff") {
					t.Fatalf("after journal recovery got %d starts and %s (%s), want no starts and missing handoff failure", m.workerStarts(), outcome.Outcome, optionalString(outcome.Error))
				}
				m.requireParkedOnSource(t)
			})
		})
	}
}

func TestUnclaimedParkedMoveRequiresDurableEvidenceBeforeStop(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		m := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
		db, err := store.OpenConnection(store.DatabasePath())
		requireNoError(t, err)
		defer db.Close()
		_, err = db.Exec(`CREATE TRIGGER refuse_evidence BEFORE UPDATE OF parked_source_json ON worker_restart_intents
			BEGIN SELECT RAISE(ABORT, 'cannot record missing receipts'); END;`)
		requireNoError(t, err)
		outcome := m.recoverMove(t)
		intent, err := store.LoadWorkerRestart(m.source.ID)
		requireNoError(t, err)
		stopped := slices.Contains(m.target.recordedPurposes(), "stop Mjolnir worker daemon")
		if stopped || intent == nil || !intent.HasParkedSource || intent.UnclaimedMoveID != nil || outcome.Outcome != "interrupted" || !strings.Contains(optionalString(outcome.Error), "cannot record missing receipts") {
			t.Fatalf("stop=%t, intent=%+v, outcome=%s (%s)", stopped, intent, outcome.Outcome, optionalString(outcome.Error))
		}
	})
}

func emptyParkedMoveCut() *core.ParkedMoveCut {
	return &core.ParkedMoveCut{Cursor: core.RelayCursor{Digest: core.RelayEventGenesisDigest}}
}

func parkedRelayCut(t *testing.T, root string) *core.ParkedMoveCut {
	t.Helper()
	data, err := worker.InspectRoot(root, "summary", nil)
	requireNoError(t, err)
	var summary struct {
		Operational       *core.RelayOperationalState    `json:"operational"`
		NativeUseEvidence *core.NativeSessionUseEvidence `json:"native_use_evidence"`
	}
	requireNoError(t, json.Unmarshal(data, &summary))
	state := summary.Operational
	if state == nil {
		t.Fatal("missing seeded relay")
	}
	return &core.ParkedMoveCut{
		Cursor:            core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest},
		StoreID:           state.StoreID,
		NativeSessionID:   state.NativeSessionID,
		NativeUseEvidence: summary.NativeUseEvidence,
	}
}

func openUnusedParkedRelay(t *testing.T, root, thread string) *worker.DurableRelay {
	t.Helper()
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	_, err = relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: thread})
	requireNoError(t, err)
	return relay
}

const queuedBeforeWake = "queued-before-wake"

// A worker can be idle by the time recovery sees it and still have
// completed a turn on the destination without claiming the Move.
func TestUnclaimedParkedMoveKeepsCompletedDestinationTurn(t *testing.T) {
	for _, state := range []string{"live", "dead"} {
		t.Run(state, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				m := unclaimedParkedMove(t, topLevel, launchWithQueuedPrompt, failedBootMarkerAbsent)
				id := m.source.ID
				relay, err := worker.DurableRelayOpen(*m.source.ProjectDirectory, id, "1.0.0")
				requireNoError(t, err)
				relay.SetTurnVerdictHarness(core.HarnessKindCodex)
				_, err = relay.RecordObservation(core.RelayObservationSessionRestarted{})
				requireNoError(t, err)
				const destinationThread = "destination-thread"
				_, err = relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: destinationThread})
				requireNoError(t, err)
				_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{})
				requireNoError(t, err)
				claimed, err := relay.ClaimPendingCommands(true)
				requireNoError(t, err)
				if len(claimed) != 1 || claimed[0].CommandID != queuedBeforeWake {
					t.Fatalf("claimed %+v", claimed)
				}
				_, err = relay.RecordCommandCompleted(queuedBeforeWake, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
				requireNoError(t, err)
				relay.Shutdown()

				m.target.deadBeforeStart.Store(state == "dead")
				// The completed turn advanced the journal, but the stopped
				// snapshot alone proves the destination must be kept.
				m.target.refuseEventExport.Store(state == "dead")
				m.requireFailedOnDestination(t, destinationThread, false)
				// The dead worker's events are projected only when the actor returns.
				if state == "dead" {
					return
				}
				history, err := store.LoadMaterializedSession(id)
				requireNoError(t, err)
				if history == nil || history.LastTurnOutcome == nil || history.LastTurnOutcome.CommandID != queuedBeforeWake {
					t.Fatalf("missing completed prompt: %+v", history)
				}
				if _, ok := history.LastTurnOutcome.Outcome.(core.TurnOutcomeKindCompleted); !ok {
					t.Fatalf("turn outcome %+v", history.LastTurnOutcome)
				}
			})
		})
	}
}

func TestUnclaimedParkedMoveKeepsDestinationWithoutCut(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		m := unclaimedParkedMove(t, topLevel, launchWithoutCut, failedBootMarkerAbsent)
		m.requireFailedOnDestination(t, *m.source.NativeSessionID, false)
	})
}

func TestUnclaimedParkedMoveKeepsSnapshotOnlyNativeUse(t *testing.T) {
	for _, state := range []string{"live", "dead"} {
		t.Run(state, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				m := unclaimedParkedMove(t, topLevel, launchWithUnusedNative, failedBootMarkerAbsent)
				root := m.target.relayRoot
				before := parkedRelayCut(t, root)
				relay, err := worker.DurableRelayOpen(root, m.source.ID, "1.0.0")
				requireNoError(t, err)
				requireNoError(t, relay.MarkNativeSessionUsed())
				relay.Shutdown()
				after := parkedRelayCut(t, root)
				if before.Cursor != after.Cursor ||
					before.NativeUseEvidence == nil || before.NativeUseEvidence.Usage != core.NativeSessionUseUnused ||
					after.NativeUseEvidence == nil || after.NativeUseEvidence.Usage != core.NativeSessionUseUsed {
					t.Fatalf("expected only native use to change, got %+v -> %+v", before, after)
				}
				m.target.deadBeforeStart.Store(state == "dead")
				m.requireFailedOnDestination(t, *m.source.NativeSessionID, false)
			})
		})
	}
}

func (m *interruptedParkedMove) requireFailedOnDestination(t *testing.T, nativeID string, wantStop bool) {
	t.Helper()
	outcome := m.recoverMove(t)
	saved, err := store.LoadMoveOperation(m.source.ID)
	requireNoError(t, err)
	record, err := store.LoadSessionRecord(m.source.ID)
	requireNoError(t, err)
	notice := m.operation.SwitchedInPlaceNotice(core.InPlaceMoveHandoffMissing).English()
	if outcome.Outcome != "failed" || saved == nil || saved.Phase != core.MovePhaseFailed || optionalString(saved.Error) != notice {
		t.Errorf("expected failed Move with missing handoff notice, got %s (%s)", outcome.Outcome, optionalString(outcome.Error))
	}
	stopped := slices.Contains(m.target.recordedPurposes(), "stop Mjolnir worker daemon")
	if record.State != core.SessionStateRunning || record.LastProfile != "destination" || optionalString(record.NativeSessionID) != nativeID ||
		m.workerStarts() != 0 || stopped != wantStop {
		t.Fatalf("expected destination on %s with no starts and stop=%t, got %s on %s, starts=%d stopped=%t", nativeID, wantStop, record.LastProfile, optionalString(record.NativeSessionID), m.workerStarts(), stopped)
	}
	intent, err := store.LoadWorkerRestart(m.source.ID)
	requireNoError(t, err)
	if intent != nil {
		t.Fatalf("failed Move still holds boot %+v", intent)
	}
	requireSwitchedInPlaceNotice(t, m.operation.OperationID, notice)
}

// Unused says nothing about whether the worker opened the source thread.
func TestUnclaimedParkedMoveDifferentUnusedThread(t *testing.T) {
	for _, tc := range []struct {
		name             string
		stage            parkedMoveStage
		dead, duringStop bool
	}{
		{"saved-thread-live", launchPublished, false, false},
		{"saved-thread-dead", launchPublished, true, false},
		{"no-source-live", launchWithoutSourceNative, false, false},
		{"no-source-dead", launchWithoutSourceNative, true, false},
		{"during-stop", launchPublished, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				m := interruptParkedMove(t, topLevel, tc.stage, failedBootMarkerAbsent)
				requireNoError(t, os.Remove(filepath.Join(m.target.relayRoot, "staged-worker-root")))
				m.target.deadBeforeStart.Store(tc.dead)
				if tc.duringStop {
					// The live connection sees the expected thread. The fenced inspection
					// sees a replacement journal with one open since the empty cut.
					openUnusedParkedRelay(t, m.target.relayRoot, *m.source.NativeSessionID).Shutdown()
					m.target.relayRoot = t.TempDir()
					requireNoError(t, os.WriteFile(filepath.Join(m.target.relayRoot, "worker.lock"), nil, 0o600))
				}
				const destinationThread = "different-unused-thread"
				openUnusedParkedRelay(t, m.target.relayRoot, destinationThread).Shutdown()
				m.requireFailedOnDestination(t, destinationThread, tc.duringStop)
			})
		})
	}
}

func TestUnclaimedParkedMoveSameThreadNextWake(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		m := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
		if outcome := m.recoverMove(t); outcome.Outcome != "failed" {
			t.Fatalf("expected failed Move, got %+v", outcome)
		}
		m.requireParkedOnSource(t)
		state, err := store.LoadState()
		requireNoError(t, err)
		m.controller.State = state
		// Release the recovery operation's admission before the independent wake.
		requireNoError(t, m.executor.BeginResumableWork())
		stageRelayWorkerRoot(t, m.target.relayRoot, &m.controller)
		ctx := context.Background()
		id := m.source.ID
		admission := store.SessionAdmission(id)
		requireNoError(t, m.controller.UnparkSession(ctx, &admission, id, nil, nil, m.executor, prepareTestWake(t, &m.controller, ctx, m.executor), nil))
		requireAwake(t, "next wake", m.source.LastProfile)
		var launch core.WorkerLaunchConfig
		m.target.settings.With(func(data *[]byte) { err = json.Unmarshal(*data, &launch) })
		requireNoError(t, err)
		journal, err := worker.ReadRelaySnapshot(m.target.relayRoot)
		requireNoError(t, err)
		if m.workerStarts() != 1 || launch.ParkedMove != nil || !sameOptionalText(launch.NativeSessionID, m.source.NativeSessionID) || !sameOptionalText(journal.NativeSessionID, m.source.NativeSessionID) {
			t.Fatalf("starts=%d, launch=%s, journal=%s", m.workerStarts(), optionalString(launch.NativeSessionID), optionalString(journal.NativeSessionID))
		}
	})
}

func TestUnclaimedParkedMoveLeavesDetachedJobRunning(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		m := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
		// The relay is idle, but the worker's process scan sees a detached job.
		requireNoError(t, os.WriteFile(filepath.Join(m.target.relayRoot, "park-processes"), []byte("1"), 0o600))
		m.requireFailedOnDestination(t, *m.source.NativeSessionID, false)
	})
}

// The tool requests of a dead worker are durable in its root, outside the
// journal. One that has an effect is work the agent may already have started.
func TestUnclaimedParkedMoveKeepsUnfinishedToolRequest(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		m := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
		m.target.deadBeforeStart.Store(true)
		// The stopped worker's inspection reads its own root, not the live
		// stand-in's separate queue.
		request := parkDecisionRequest()
		queue, err := json.Marshal(map[string]any{
			"requests": map[string]core.SubagentToolRequest{request.RequestID: request},
			"results":  map[string]any{},
		})
		requireNoError(t, err)
		requireNoError(t, core.AtomicWrite(filepath.Join(m.target.relayRoot, "subagents.json"), queue))
		data, err := worker.InspectRoot(m.target.relayRoot, "summary", nil)
		requireNoError(t, err)
		var stopped struct {
			UnfinishedToolRequests int `json:"unfinished_tool_requests"`
		}
		requireNoError(t, json.Unmarshal(data, &stopped))
		if stopped.UnfinishedToolRequests != 1 {
			t.Fatalf("expected one unfinished tool request, got %d", stopped.UnfinishedToolRequests)
		}
		m.requireFailedOnDestination(t, *m.source.NativeSessionID, false)
		if !slices.Contains(m.target.recordedPurposes(), "inspect stopped worker") {
			t.Fatalf("the stopped worker was not inspected: %v", m.target.recordedPurposes())
		}
	})
}

func TestUnclaimedParkedMoveRequiresAtomicParkCommit(t *testing.T) {
	for _, protocol := range []uint32{129, 130, 131, 132, 133} {
		version := strconv.FormatUint(uint64(protocol), 10)
		t.Run(version, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				t.Setenv(core.LatchRelayMaxProtocol, version)
				m := unclaimedParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
				if protocol >= core.RelayParkCommitProtocol {
					outcome := m.recoverMove(t)
					if outcome.Outcome != "failed" {
						t.Fatalf("outcome = %+v, error %s, purposes %v", outcome, optionalString(outcome.Error), m.target.recordedPurposes())
					}
					if !slices.Contains(m.target.recordedPurposes(), "stop Mjolnir worker daemon") {
						t.Fatalf("worker was not stopped: %v", m.target.recordedPurposes())
					}
					m.requireParkedOnSource(t)
					return
				}
				m.requireFailedOnDestination(t, *m.source.NativeSessionID, false)
			})
		})
	}
}

type wakeShutdownExecutor struct {
	core.CommandExecutor
	shutdown atomic.Bool
}

func (e *wakeShutdownExecutor) ShutdownInterrupted() bool { return e.shutdown.Load() }

func TestUnclaimedParkedMoveHistoryHandoff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stage    parkedMoveStage
		shutdown bool
	}{
		{"foreground", beforeWake, false},
		{"recovery", launchPublished, false},
		{"shutdown", launchPublished, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !subagentParkInChild(t, parkInContainer) {
				return
			}
			installIsolatedWriter(t)
			m := unclaimedParkedMove(t, true, tc.stage, failedBootMarkerAbsent)
			executor := &wakeShutdownExecutor{CommandExecutor: m.executor}
			m.executor = executor
			root := m.target.relayRoot
			hold := filepath.Join(root, "history")
			t.Setenv(core.LatchRelayHoldCommand, "read_checkpoint_native_use")
			t.Setenv(core.LatchRelayHoldPath, hold)
			requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-goal-peer"), nil, 0o600))

			// The proxy holds the read while the worker still owns the idle reservation.
			finished, drained := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(drained)
				poll := time.NewTicker(10 * time.Millisecond)
				defer poll.Stop()
				for {
					select {
					case <-finished:
						t.Error("Move ended before the live history read")
						return
					case <-poll.C:
						if _, err := os.Stat(hold + ".reached"); errors.Is(err, os.ErrNotExist) {
							continue
						} else if err != nil {
							t.Error(err)
							return
						}
					}
					break
				}
				closeGate := func(label string, gate *core.Gate) {
					gate.BeginDraining()
					if !gate.TryClose() {
						t.Errorf("%s admission blocks handoff during history read: %v", label, gate.ActiveLabels())
					}
				}
				if tc.shutdown {
					executor.shutdown.Store(true)
				} else {
					closeGate("global", core.UpgradeGate())
					closeGate("lifecycle", m.target.gate)
				}
				if tc.stage == launchPublished {
					// The caller must return even if the relay never answers.
					select {
					case <-finished:
					case <-time.After(5 * time.Second):
						t.Error("handoff did not interrupt the live history read")
					}
				}
				if err := os.WriteFile(hold+".release", nil, 0o600); err != nil {
					t.Error(err)
				}
			}()
			defer func() { close(finished); <-drained }()
			if tc.stage == beforeWake {
				ctx := context.Background()
				prepared := prepareTestWake(t, &m.controller, ctx, m.executor)
				admission := store.SessionAdmission(m.source.ID)
				defer admission.Release()
				if err := m.controller.executeParkedInPlaceMove(ctx, &admission, &m.operation, m.executor, LifecycleWorker{Prepared: prepared}); err == nil {
					t.Error("foreground Move succeeded during handoff")
				}
			} else if got := m.recoverMove(t); got.Outcome != "interrupted" {
				t.Errorf("expected interrupted recovery, got %+v", got)
			}
			data, err := os.ReadFile(filepath.Join(root, "upgrade-requests.log"))
			requireNoError(t, err)
			before, _, ok := strings.Cut(string(data), "read_checkpoint_native_use")
			if !ok || !strings.Contains(before, "reserve_idle") || strings.Contains(string(data), "request_quiesce") || slices.Contains(m.target.recordedPurposes(), "stop Mjolnir worker daemon") {
				t.Errorf("expected reserved read without park commit or stop, got %s", data)
			}
			intent, err := store.LoadWorkerRestart(m.source.ID)
			requireNoError(t, err)
			op, err := store.LoadMoveOperation(m.source.ID)
			requireNoError(t, err)
			if intent == nil || !intent.HasParkedSource || optionalString(intent.UnclaimedMoveID) != m.operation.OperationID || op == nil || op.Phase != core.MovePhaseDestinationStarting {
				t.Errorf("lost pending Move or unclaimed source: %+v, %+v", op, intent)
			}
		})
	}
}

func TestRepairPreservesParkedMoveReplacement(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	m := interruptParkedMove(t, true, workerDied, failedBootMarkerStarted)
	checkParkedMoveRepair(t, "replacement", &m.controller, m.executor)
}
