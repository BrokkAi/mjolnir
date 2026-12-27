// Recovery of a parked in-place Move whose daemon was replaced after the wake
// committed and before the destination's worker was seen to start.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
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
	// wakeCommitted: only the store knows about the wake.
	wakeCommitted parkedMoveStage = iota
	// launchPublished: the worker's root holds the launch, and the intent waits
	// for a worker that was never started.
	launchPublished
	// workerDied: a worker accepted the launch and exited, because its
	// directory was gone.
	workerDied
)

// interruptParkedMove commits the wake of a Move and stops at the given stage.
// The Move keeps the harness: with another one, running it again would first
// need a handoff from the source's transcript.
func interruptParkedMove(t *testing.T, topLevel bool, stage parkedMoveStage, marker failedBootMarker) interruptedParkedMove {
	t.Helper()
	launched := stage == workerDied
	ctx := context.Background()
	root := t.TempDir()
	target := newWakeTarget(t)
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
	record.OracleChoice = &core.SubagentChoice{Model: "source-oracle", Effort: &effort}
	requireNoError(t, store.SaveSession(controller.State.Sessions.Index(core.LatchRelaySession)))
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
		&store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: source.Target}, &destination, nil))
	if stage != wakeCommitted {
		for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
			requireNoError(t, store.AdvanceWorkerRestart(scoped, core.LatchRelaySession, owner.OperationID(), phase))
		}
		launch, err := moved.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
		requireNoError(t, err)
		launch.ParkedMove = &core.ParkedMoveLaunch{OperationID: operation.OperationID}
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
	target.deadBeforeStart.Store(true)
	target.failedBootJournal = &failedBootJournal{path: filepath.Join(workerRoot, core.RelayStateFile), marker: marker, nextBootStarts: !launched}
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

// Once the journal shows the Move, the destination owns the session. Its worker
// is then an ordinary one, which the session actor starts again when it dies.
func TestSessionActorRestartsADestinationThatTookTheMove(t *testing.T) {
	eachParkedRole(t, func(t *testing.T, topLevel bool) {
		move := interruptParkedMove(t, topLevel, workerDied, failedBootMarkerStarted)
		requireNoError(t, os.Remove(filepath.Join(parkWorkerRootOnHost(t, &move.controller), core.FencedWorkerExitFile)))
		var down atomic.Bool
		move.executor = unreachableTarget{move.executor, &down}
		if outcome := move.recoverMove(t); outcome.Outcome != "interrupted" {
			t.Fatalf("outcome = %+v", outcome)
		}
		before := move.workerStarts()
		move.target.deadBeforeStart.Store(true)
		move.target.failedBootJournal.nextBootStarts = true
		if outcome := move.recoverAsActor(t); outcome.Kind == sessionruntime.WorkerRecoveryOutcomeKindMoveOwnsBoot || move.workerStarts() != before+1 {
			t.Fatalf("the session actor's recovery = %+v after %d more starts", outcome, move.workerStarts()-before)
		}
	})
}
