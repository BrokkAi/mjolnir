//go:build unix

// Port of the tests of mj-daemon/src/daemon/tests.rs that exercise
// mj-daemon/src/daemon/session_move.rs (`recover_moves`): the Suspend that
// supersedes a Move before its worker is installed, and the cancelled
// in-place Move that stayed unresolved. The inline modules of session_move.rs
// itself are in daemon_session_move_admission_test.go and
// daemon_session_move_fenced_test.go.
//
// A stub of a unit that has not landed yet makes a test skip with the stub's
// name (skipWhenUnported for one reached on the test's own goroutine,
// admissionSkipIfUnported for one that arrives as an error from a task).

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// movesMust is `.unwrap()` on a Result.
func movesMust(t *testing.T, err error) {
	t.Helper()
	admissionUnwrap(t, err)
}

// movesLoadSession is `load_session_record(id).unwrap().unwrap()`.
func movesLoadSession(t *testing.T, id string) core.SessionRecord {
	t.Helper()
	record, err := store.LoadSessionRecord(id)
	movesMust(t, err)
	if record == nil {
		t.Fatalf("session %s has no record", id)
	}
	return *record
}

// movesLoadMove is `load_move_operation(id).unwrap().unwrap()`.
func movesLoadMove(t *testing.T, id string) core.MoveOperation {
	t.Helper()
	operation, err := store.LoadMoveOperation(id)
	movesMust(t, err)
	if operation == nil {
		t.Fatalf("session %s has no Move", id)
	}
	return *operation
}

// movesRecoveryCloses is `load_move_recovery().unwrap().1`.
func movesRecoveryCloses(t *testing.T) map[string]struct{} {
	t.Helper()
	_, closes, err := store.LoadMoveRecovery()
	movesMust(t, err)
	return closes
}

func movesContains(set map[string]struct{}, id string) bool {
	_, found := set[id]
	return found
}

// movesRawExec is `rusqlite::Connection::open(database_path())` and one
// `execute`. The daemon's own writer can be committing a background record
// (the review host's startup sweep, for example) when the test opens this
// second connection, so it waits for the write lock like every store
// connection instead of turning that overlap into SQLITE_BUSY.
func movesRawExec(t *testing.T, statement string, args ...any) {
	t.Helper()
	connection, err := store.OpenConnection(store.DatabasePath())
	movesMust(t, err)
	defer connection.Close()
	if _, err := connection.Exec("PRAGMA busy_timeout = 5000;"); err != nil {
		movesMust(t, err)
	}
	_, err = connection.Exec(statement, args...)
	movesMust(t, err)
}

// movesStopped waits at most 30 seconds for work that Rust bounds with
// `tokio::time::timeout`, and fails the test when the bound passes.
func movesBounded(t *testing.T, what string, work func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := work(ctx)
	if ctx.Err() != nil {
		t.Fatalf("%s did not finish within 30 seconds: %v", what, err)
	}
	return err
}

const supersededMoveChild = "MJ_TEST_SUPERSEDED_MOVE_CHILD"

type supersededMoveOrigin int

const (
	supersededMoveSuspend supersededMoveOrigin = iota
	supersededMoveCancel
	supersededMoveStaleCancel
)

// Hard-won: #1542: Suspend superseding a Move mid-clone left the session in Closing indefinitely
func TestSuspendSupersedingMoveBeforeWorkerInstallSettlesTheSource(t *testing.T) {
	if _, isChild := os.LookupEnv(supersededMoveChild); !isChild {
		directory := t.TempDir()
		home := filepath.Join(directory, "home")
		bin := filepath.Join(directory, "bin")
		movesMust(t, os.MkdirAll(home, 0o777))
		movesMust(t, os.MkdirAll(bin, 0o777))
		core.InstallFakeCommand(bin, "aws", `
printf '%s\n' "$*" >> "$MJ_TEST_MOVE_AWS_LOG"
case "$*" in
  *"ec2 terminate-instances"*|*"ec2 wait instance-terminated"*) exit 0 ;;
  *) exit 92 ;;
esac
`)
		path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			IsolatedStore(directory).
			Env(supersededMoveChild, "1").
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")).
			Env("PATH", path).
			Env("MJ_TEST_MOVE_AWS_LOG", filepath.Join(directory, "aws-calls")))
		return
	}
	skipWhenUnported(t, func() {
		ctx := t.Context()
		installIsolatedWriter(t)
		workspace, err := store.CreateWorkspace("Superseded Move")
		movesMust(t, err)
		for index, scenario := range []struct {
			inPlace                bool
			restart                bool
			sealed                 bool
			hasPreparedDestination bool
			checkoutOnly           bool
			origin                 supersededMoveOrigin
		}{
			{false, false, true, false, false, supersededMoveSuspend},
			{true, false, true, false, false, supersededMoveSuspend},
			{false, true, true, true, false, supersededMoveSuspend},
			{true, true, true, false, false, supersededMoveSuspend},
			{false, false, false, false, false, supersededMoveSuspend},
			{false, true, false, false, false, supersededMoveSuspend},
			{false, true, true, true, false, supersededMoveCancel},
			{false, true, true, true, false, supersededMoveStaleCancel},
			{false, false, true, true, false, supersededMoveSuspend},
			// Crash after creating a destination clone and binding its ledger
			// environment, before runtime provisioning sets `destination.target`.
			{false, true, true, false, true, supersededMoveSuspend},
		} {
			inPlace, restart, sealed := scenario.inPlace, scenario.restart, scenario.sealed
			hasPreparedDestination, checkoutOnly, origin := scenario.hasPreparedDestination, scenario.checkoutOnly, scenario.origin
			requestedClose := origin == supersededMoveSuspend
			root := t.TempDir()
			id := fmt.Sprintf("1542%028d", index+1)
			sourceRoot := filepath.Join(root, "source", id)
			destinationRepo := filepath.Join(root, "destination-repo")
			var destinationRoot string
			if checkoutOnly {
				destinationRoot = filepath.Join(destinationRepo, ".mj", "clones", id)
			} else {
				destinationRoot = filepath.Join(root, "destination", id)
			}
			movesMust(t, os.MkdirAll(sourceRoot, 0o777))
			if checkoutOnly {
				movesMust(t, os.MkdirAll(destinationRepo, 0o777))
			}
			if !inPlace {
				movesMust(t, os.MkdirAll(destinationRoot, 0o777))
				movesMust(t, os.WriteFile(filepath.Join(destinationRoot, "clone.partial"), []byte("unfinished checkout"), 0o666))
			}
			movesMust(t, os.WriteFile(filepath.Join(sourceRoot, "uncheckpointed-work"), []byte("keep source workspace"), 0o666))
			checkpoint := controller.WriteCheckpointGateArchive(root, id, 7)
			source := runtimeTestSession(id, workspace.ID, core.SessionStateStopped)
			source.Target = core.TargetLocatorLocalBare{WorkerRoot: sourceRoot}
			sourceCheckpoint := checkpoint
			source.Checkpoint = &sourceCheckpoint
			movesMust(t, store.SaveSession(&source))
			var prepared *core.PreparedMoveDestination
			if hasPreparedDestination {
				runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
				runtime.Kind = "aws-ec2"
				runtime.Connection = core.TargetConnectionAws{
					Profile:      "isolated-fixture",
					Region:       "us-east-1",
					SSHUser:      "fixture",
					IdentityFile: nil,
					SSHArgs:      []string{},
				}
				var destinationState core.PreparedDestinationState
				if restart {
					instance := "i-" + id
					destinationState = core.PreparedDestinationStateCleanupPending{InstanceID: &instance}
				} else {
					destinationState = core.PreparedDestinationStateCreated{InstanceID: "i-" + id}
				}
				prepared = &core.PreparedMoveDestination{
					LaunchArgs: []string{},
					Runtime:    runtime,
					State:      destinationState,
				}
			}
			operationCheckpoint := checkpoint
			var recoverySession *core.SessionRecord
			if sealed {
				recovery := source
				recoverySession = &recovery
			}
			profile := "codex"
			target := "local"
			operation := core.MoveOperation{
				AcceptedOrigins:              nil,
				QuotaStopReason:              nil,
				QuotaCompletedCommandID:      nil,
				QuotaContinuation:            nil,
				PreparedDestination:          prepared,
				AcceptedPreparation:          nil,
				AcknowledgeInterruption:      false,
				TransferRoute:                nil,
				Consent:                      core.SuspendConsent{},
				SkipKeepPaths:                nil,
				GrantedKeys:                  nil,
				GrantedEc2Rules:              nil,
				InPlaceContinuationCommandID: nil,
				InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
				DeferredEnvironmentChanges:   nil,
				SourceSnapshot:               nil,
				SourceCheckpointOnly:         false,
				InPlace:                      inPlace,
				OperationID:                  "mid-clone-" + id,
				Selection: core.MoveSelection{
					SessionID:               id,
					ProfileID:               &profile,
					TargetTemplateID:        &target,
					Consent:                 core.SuspendConsent{},
					SkipKeepPaths:           []string{},
					ClearResourceAllocation: false,
					AdditionalMounts:        nil,
					ResourceAllocation:      nil,
					Subagents:               nil,
					Oracle:                  nil,
					OracleChoice:            nil,
				},
				SourceProfileID:             source.LastProfile,
				SourceTargetTemplateID:      source.TargetTemplateID,
				SourceTarget:                source.Target,
				SourceNativeSessionID:       nil,
				InheritedResourceAllocation: nil,
				InheritedAdditionalMounts:   nil,
				SourceAdditionalMounts:      []core.AdditionalMount{},
				SourceResourceAllocation:    nil,
				DestinationTarget:           nil,
				DestinationNativeSessionID:  nil,
				DestinationStoreID:          nil,
				ConfigurationFingerprint:    "mid-clone",
				Checkpoint:                  &operationCheckpoint,
				RecoverySession:             recoverySession,
				Queue:                       core.ResumeQueueDispositionDiscard,
				Phase:                       core.MovePhaseRestoring,
				QueueAdmissionStarted:       false,
				QueueAdmissionFinished:      false,
				CancellationRequested:       false,
				CreatedAt:                   source.CreatedAt,
				UpdatedAt:                   source.UpdatedAt,
				Error:                       nil,
			}
			movesMust(t, store.SaveMoveOperation(&operation))
			destination := source
			destination.State = core.SessionStateProvisioning
			if checkoutOnly {
				destination.Target = nil
				destinationDirectory := destinationRoot
				destination.ProjectDirectory = &destinationDirectory
				destination.ManagedWorktree = &core.ManagedWorktree{
					Kind:                   core.ManagedCheckoutKindClone,
					SourceProjectDirectory: destinationRepo,
					SourceRepository:       destinationRepo,
					WorktreeRoot:           destinationRoot,
					Branch:                 "mj/" + id,
					Target:                 core.ManagedWorktreeTargetLocal{},
					BaseCommit:             nil,
				}
			} else if !inPlace {
				destination.Target = core.TargetLocatorLocalBare{WorkerRoot: destinationRoot}
			}
			movesMust(t, store.SaveResumedSession(&destination, nil))
			if restart {
				operation.Phase = core.MovePhaseCancelled
				operation.CancellationRequested = true
				movesMust(t, store.SaveMoveOperation(&operation))
				destination.State = core.SessionStateClosing
				movesMust(t, store.SaveLifecycleSession(&destination))
			}
			if requestedClose && restart && sealed && !inPlace && !checkoutOnly {
				// Restore can publish Running just before Move records StartingQueue.
				// Closing and that destination's readiness must become durable together.
				destination.State = core.SessionStateRunning
				movesMust(t, store.SaveLifecycleSession(&destination))
				readyOperation := operation
				readyOperation.PreparedDestination = nil
				movesMust(t, store.SaveMoveOperation(&readyOperation))
				ready := testRuntimeStateLoadingTheStore(t)
				movesMust(t, ready.PrepareSuspension(ctx, id))
				saved := movesLoadSession(t, id)
				savedMove := movesLoadMove(t, id)
				if saved.State != core.SessionStateClosing {
					t.Fatalf("state = %v, want Closing", saved.State)
				}
				if !reflect.DeepEqual(savedMove.DestinationTarget, destination.Target) {
					t.Fatalf("destination target = %+v, want %+v", savedMove.DestinationTarget, destination.Target)
				}
				loaded, err := controller.ControllerLoad()
				movesMust(t, err)
				admission := store.SessionAdmission(id)
				committed := savedMove
				committed.Phase = core.MovePhaseDestinationOwns
				movesMust(t, store.SaveMoveOperation(&committed))
				settled, err := loaded.SettleSupersededMoveForClose(
					ctx,
					&admission,
					id,
					&controller.RefusingExecutor{Value: "a committed destination must never be rolled back"},
					&ready.sessionManager,
					nil,
					controller.SuspendSettlementSuspend,
				)
				movesMust(t, err)
				if settled {
					t.Fatal("a committed destination was rolled back")
				}
				movesMust(t, store.SaveMoveOperation(&savedMove))
				settled, err = loaded.SettleSupersededMoveForClose(
					ctx,
					&admission,
					id,
					&controller.RefusingExecutor{Value: "a ready destination must never be rolled back"},
					&ready.sessionManager,
					nil,
					controller.SuspendSettlementSuspend,
				)
				movesMust(t, err)
				if settled {
					t.Fatal("a ready destination was rolled back")
				}
				destinationArchives := filepath.Join(root, "destination-checkpoints")
				movesMust(t, os.Mkdir(destinationArchives, 0o777))
				destinationCheckpoint := controller.WriteCheckpointGateArchive(destinationArchives, id, 17)
				loaded.State.Sessions.GetMut(id).Checkpoint = &destinationCheckpoint
				movesMust(t, store.SaveCheckpointedSession(loaded.State.Sessions.GetShared(id)))
				// The daemon stopped after committing verified teardown, before
				// publishing Stopped. Startup must give this cut to close, not Move.
				loaded.State.Sessions.GetMut(id).State = core.SessionStateDestroying
				movesMust(t, store.SaveLifecycleSession(loaded.State.Sessions.GetShared(id)))
				_, err = loaded.RecordFailedClose(
					id,
					fmt.Sprintf("%s: Teardown was interrupted; retry suspension.", core.CloseFailurePrefix),
					nil,
				)
				movesMust(t, err)
				teardown := testRuntimeStateLoadingTheStore(t)
				teardownMoves, closeOperations, err := store.LoadMoveRecovery()
				movesMust(t, err)
				owners, err := teardown.recoverMoves(ctx, teardownMoves, closeOperations, map[string]struct{}{})
				admissionUnwrap(t, err)
				if movesContains(owners.moves, id) {
					t.Fatal("startup gave the teardown cut to Move")
				}
				if !movesContains(owners.closes, id) {
					t.Fatal("startup did not give the teardown cut to close")
				}
				err = movesBounded(t, "the teardown suspend", func(ctx context.Context) error {
					return teardown.SuspendSession(ctx, id)
				})
				admissionUnwrap(t, err)
				closed := movesLoadSession(t, id)
				resolved := movesLoadMove(t, id)
				if closed.State != core.SessionStateStopped {
					t.Fatalf("state = %v, want Stopped", closed.State)
				}
				if !reflect.DeepEqual(closed.Checkpoint, &destinationCheckpoint) {
					t.Fatalf("checkpoint = %+v, want %+v", closed.Checkpoint, &destinationCheckpoint)
				}
				if !resolved.IsResolved() {
					t.Fatal("the close left the Move unresolved")
				}
				if resolved.HoldsSourceEnvironment() {
					t.Fatal("Resume must accept the destination checkpoint")
				}
				// Return to the earlier clone cut for the restart assertion below.
				movesMust(t, store.SaveMoveOperation(&operation))
				destinationRoot = filepath.Join(root, "destination-after-close", id)
				destination.Target = core.TargetLocatorLocalBare{WorkerRoot: destinationRoot}
				movesMust(t, os.MkdirAll(destinationRoot, 0o777))
				movesMust(t, os.WriteFile(filepath.Join(destinationRoot, "clone.partial"), []byte("unfinished checkout"), 0o666))
				destination.State = core.SessionStateClosing
				movesMust(t, store.SaveResumedSession(&destination, nil))
			}
			if requestedClose && restart {
				movesMust(t, testRuntimeStateLoadingTheStore(t).PrepareSuspension(ctx, id))
			}
			if requestedClose && restart && hasPreparedDestination {
				movesRawExec(t, `CREATE TRIGGER reject_move_settlement BEFORE UPDATE OF operation_json ON session_moves
                WHEN json_extract(NEW.operation_json, '$.queue_admission_finished')=1
                BEGIN SELECT RAISE(ABORT, 'injected Move resolution failure'); END;`)
				sourceEnvironment, err := store.MoveSourceEnvironment(operation.OperationID)
				movesMust(t, err)
				if sourceEnvironment == nil {
					t.Fatal("the Move has no source environment")
				}
				restored := source
				restored.State = core.SessionStateError
				// Hard-won: 59b3ff0: restoring the source before resolving Move blocked Resume after a crash.
				if err := store.SettleSupersededMoveSource(&restored, &sourceEnvironment.ID, operation.OperationID, true); err == nil {
					t.Fatal("the injected settlement failure did not refuse the source restore")
				}
				unchanged := movesLoadSession(t, id)
				if !reflect.DeepEqual(unchanged.Target, destination.Target) {
					t.Fatalf("target = %+v, want %+v", unchanged.Target, destination.Target)
				}
				if unchanged.State != core.SessionStateClosing {
					t.Fatalf("state = %v, want Closing", unchanged.State)
				}
				if refused := movesLoadMove(t, id); refused.IsResolved() {
					t.Fatal("the refused restore resolved the Move")
				}
				movesRawExec(t, "DROP TRIGGER reject_move_settlement")
			}
			if !requestedClose {
				if movesContains(movesRecoveryCloses(t), operation.OperationID) {
					t.Fatal("NULL grants no close authority")
				}
				if origin == supersededMoveStaleCancel {
					movesRawExec(t, "UPDATE session_moves SET close_requested_operation_id='stale-other-operation' WHERE session_id=?1", id)
				}
				operations, closeOperations, err := store.LoadMoveRecovery()
				movesMust(t, err)
				if movesContains(closeOperations, operation.OperationID) {
					t.Fatal("a stale close marker granted close authority")
				}
				cancelled := testRuntimeStateLoadingTheStore(t)
				// Hard-won: 4c3c932: plain Move cancellation incorrectly granted Suspend authority after restart.
				owners, err := cancelled.recoverMoves(ctx, operations, closeOperations, map[string]struct{}{})
				admissionUnwrap(t, err)
				if !movesContains(owners.moves, id) {
					t.Fatal("startup did not give the cancelled Move to Move")
				}
				if movesContains(owners.closes, id) {
					t.Fatal("startup gave the cancelled Move to close")
				}
				deadline := time.Now().Add(30 * time.Second)
				for fencedLifecycleRunning(cancelled, id) {
					if time.Now().After(deadline) {
						t.Fatal("the recovery lifecycle did not finish within 30 seconds")
					}
					time.Sleep(5 * time.Millisecond)
				}
				kept := movesLoadSession(t, id)
				if kept.State == core.SessionStateStopped {
					t.Fatalf("state = %v, want anything but Stopped", kept.State)
				}
				if !reflect.DeepEqual(kept.Checkpoint, &checkpoint) {
					t.Fatalf("checkpoint = %+v, want %+v", kept.Checkpoint, &checkpoint)
				}
				if _, err := os.Stat(filepath.Join(sourceRoot, "uncheckpointed-work")); err != nil {
					t.Fatalf("the source workspace was not kept: %v", err)
				}
				keptMove := movesLoadMove(t, id)
				if keptMove.IsResolved() {
					t.Fatal("plain cancellation must keep Move retry authority")
				}
				if _, released := keptMove.PreparedDestination.State.(core.PreparedDestinationStateReleased); !released {
					t.Fatalf("prepared destination state = %+v, want Released", keptMove.PreparedDestination.State)
				}
				continue
			}
			state := testRuntimeStateLoadingTheStore(t)
			cloning := make(chan struct{}, 1)
			var activeMove lifecycleWatch
			if restart {
				movesMust(t, state.PrepareSuspension(ctx, id))
				// Even with every archive gone, GC must retain the durable owner
				// until close publishes its terminal outcome.
				beforeGC := movesLoadMove(t, id)
				movesRawExec(t, "UPDATE session_moves SET operation_json=json_set(operation_json, '$.checkpoint', NULL, '$.handoff', NULL, '$.prepared_destination', NULL) WHERE session_id=?1", id)
				_, err := store.ReapFinishedMoveIntents()
				movesMust(t, err)
				retained, err := store.LoadMoveOperation(id)
				movesMust(t, err)
				if retained == nil {
					t.Fatal("pending close must retain its Move even without an archive")
				}
				movesMust(t, store.SaveMoveOperation(&beforeGC))
				operations, closeOperations, err := store.LoadMoveRecovery()
				movesMust(t, err)
				owned, err := state.recoverMoves(ctx, operations, closeOperations, map[string]struct{}{})
				admissionUnwrap(t, err)
				if movesContains(owned.moves, id) {
					t.Fatal("startup must leave superseded Move to close")
				}
				if !movesContains(owned.closes, id) {
					t.Fatal("startup did not give the superseded Move to close")
				}
				if !checkoutOnly {
					loaded, err := controller.ControllerLoad()
					movesMust(t, err)
					if !slices.Contains(InterruptedSuspendSessionIDs(&loaded), id) {
						t.Fatal("the superseded Move's close is not an interrupted suspend")
					}
				}
			} else {
				// A close supersedes an automatic Move, such as quota
				// recovery's; it waits for a Move a person asked for.
				held := operation
				watch, err := state.startAutomaticLifecycle(ctx, id, lifecycleKindMove,
					func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
						cancelled := control.Cancelled
						// Hold the destination-cloning cut before any worker is installed.
						select {
						case cloning <- struct{}{}:
						default:
						}
						for !cancelled.Load() {
							time.Sleep(time.Millisecond)
						}
						held.Phase = core.MovePhaseCancelled
						held.CancellationRequested = true
						if err := store.SaveMoveOperation(&held); err != nil {
							return nil, err
						}
						return nil, fmt.Errorf("clone cancelled by Suspend")
					})
				movesMust(t, err)
				activeMove = watch
			}
			if !restart {
				<-cloning
			}
			result := movesBounded(t, "the suspend", func(ctx context.Context) error {
				return state.SuspendSession(ctx, id)
			})
			admissionSkipIfUnported(t, result)
			if result == nil {
				t.Fatalf("the source needs repair before it can suspend (%s)", id)
			}
			if activeMove != nil {
				_, err := runtimeStateWaitLifecycleResult(ctx, activeMove)
				admissionSkipIfUnported(t, err)
				if err == nil {
					t.Fatal("the cancelled clone reported success")
				}
			}
			stored, err := store.LoadState()
			movesMust(t, err)
			record := stored.Sessions.GetShared(id)
			if record == nil {
				t.Fatalf("session %s is gone", id)
			}
			if record.State != core.SessionStateError {
				t.Fatalf("%s: state = %v, want Error", id, record.State)
			}
			if _, err := os.Stat(checkpoint.ArchivePath); err != nil {
				t.Fatalf("the checkpoint archive is gone: %v", err)
			}
			if !reflect.DeepEqual(record.Checkpoint, &checkpoint) {
				t.Fatalf("checkpoint = %+v, want %+v", record.Checkpoint, &checkpoint)
			}
			_, statErr := os.Stat(destinationRoot)
			if destinationExists := statErr == nil; destinationExists != (!sealed && !inPlace) {
				t.Fatalf("an unsealed source keeps every placement; a sealed source permits destination cleanup (%s): destination exists = %v", id, destinationExists)
			}
			settled := movesLoadMove(t, id)
			if movesContains(movesRecoveryCloses(t), settled.OperationID) {
				t.Fatal("terminal outcome must consume Suspend intent")
			}
			if hasPreparedDestination {
				if _, released := settled.PreparedDestination.State.(core.PreparedDestinationStateReleased); !released {
					t.Fatalf("prepared destination state = %+v, want Released", settled.PreparedDestination.State)
				}
				calls, err := os.ReadFile(os.Getenv("MJ_TEST_MOVE_AWS_LOG"))
				movesMust(t, err)
				lines := strings.Split(string(calls), "\n")
				if !slices.ContainsFunc(lines, func(call string) bool {
					return strings.Contains(call, "terminate-instances") && strings.Contains(call, id)
				}) {
					t.Fatalf("%s", calls)
				}
				if !slices.ContainsFunc(lines, func(call string) bool {
					return strings.Contains(call, "instance-terminated") && strings.Contains(call, id)
				}) {
					t.Fatalf("%s", calls)
				}
			}
			if settled.IsResolved() != sealed {
				t.Fatalf("resolved = %v, want %v", settled.IsResolved(), sealed)
			}
			if settled.HoldsSourceEnvironment() {
				t.Fatal("Resume must not be blocked by Move")
			}
			if !sealed {
				if !reflect.DeepEqual(record.Target, destination.Target) {
					t.Fatalf("target = %+v, want %+v", record.Target, destination.Target)
				}
				if _, err := os.Stat(filepath.Join(sourceRoot, "uncheckpointed-work")); err != nil {
					t.Fatalf("the source workspace was not kept: %v", err)
				}
				message, found := record.PublicError()
				if !found {
					t.Fatal("the record has no public error")
				}
				if !strings.Contains(message, "could not establish a sealed Move checkpoint") {
					t.Fatalf("%s", message)
				}
				if !strings.Contains(message, "Resume the session") {
					t.Fatalf("%s", message)
				}
				if !strings.Contains(message, "Reference ") {
					t.Fatalf("%s", message)
				}
			} else {
				if !reflect.DeepEqual(record.Target, source.Target) {
					t.Fatalf("target = %+v, want %+v", record.Target, source.Target)
				}
				kept, err := os.ReadFile(filepath.Join(sourceRoot, "uncheckpointed-work"))
				movesMust(t, err)
				if string(kept) != "keep source workspace" {
					t.Fatalf("source workspace = %q", kept)
				}
				message, found := record.PublicError()
				if !found {
					t.Fatal("the record has no public error")
				}
				if !strings.Contains(message, "source workspace was kept") {
					t.Fatalf("%s", message)
				}
				if !strings.Contains(message, "Resume the session") {
					t.Fatalf("%s", message)
				}
				if !strings.Contains(message, "Reference ") {
					t.Fatalf("%s", message)
				}
				environment, err := store.SessionEnvironment(id)
				movesMust(t, err)
				if environment == nil {
					t.Fatal("the session has no environment")
				}
				if !reflect.DeepEqual(environment.Placement.Target, source.Target) {
					t.Fatalf("environment target = %+v, want %+v", environment.Placement.Target, source.Target)
				}
				if environment.Phase != store.EnvironmentPhaseActive {
					t.Fatalf("environment phase = %v, want Active", environment.Phase)
				}
				if !inPlace {
					environments, err := store.WorkerEnvironments(id)
					movesMust(t, err)
					index := slices.IndexFunc(environments, func(environment store.EnvironmentRecord) bool {
						return reflect.DeepEqual(environment.Placement.Target, destination.Target)
					})
					if index < 0 {
						t.Fatal("the provisional destination has a ledger entry")
					}
					if environments[index].Phase != store.EnvironmentPhaseReclaimed {
						t.Fatalf("provisional environment phase = %v, want Reclaimed", environments[index].Phase)
					}
				}
			}
		}
		// Historical Moves must not turn a workerless cleanup into interrupted
		// checkpoint recovery merely because their rows are still retained.
		for index, lifecycle := range []core.SessionState{
			core.SessionStateProvisioning,
			core.SessionStateParked,
			core.SessionStateStartupCleanup,
		} {
			for _, phase := range []core.MovePhase{core.MovePhaseCompleted, core.MovePhaseCancelled} {
				root := t.TempDir()
				cancelledPhase := 0
				if phase == core.MovePhaseCancelled {
					cancelledPhase = 1
				}
				id := fmt.Sprintf("1542%028x", 16+2*index+cancelledPhase)
				workerRoot := filepath.Join(root, id)
				movesMust(t, os.Mkdir(workerRoot, 0o777))
				movesMust(t, os.WriteFile(filepath.Join(workerRoot, "partial-checkout"), []byte("unfinished startup"), 0o666))
				record := runtimeTestSession(id, workspace.ID, lifecycle)
				record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
				movesMust(t, store.SaveSession(&record))
				if index == 0 && phase == core.MovePhaseCompleted {
					for _, movingState := range []core.SessionState{core.SessionStateProvisioning, core.SessionStateClosing} {
						record.State = movingState
						movesMust(t, store.SaveLifecycleSession(&record))
						pending := retainedStartupTestMove(&record)
						pending.OperationID = "unaccepted-" + id
						movesMust(t, store.SaveMoveOperation(&pending))
						controller.RestoreMoveQueueHold(&pending)
						refused := testRuntimeStateLoadingTheStore(t)
						started, err := refused.startSuspendSession(ctx, id, core.SuspendConsent{})
						if err == nil {
							_, err = started.confirmAcceptance(ctx)
						}
						admissionSkipIfUnported(t, err)
						if err == nil {
							t.Fatal("a suspend with an incomplete Move queue admission was accepted")
						}
						if !strings.Contains(err.Error(), "Move queue admission") {
							t.Fatalf("error = %v, want Move queue admission", err)
						}
						unchanged := movesLoadSession(t, id)
						if unchanged.State != movingState {
							t.Fatalf("an unaccepted close cannot change another lifecycle's state: state = %v, want %v", unchanged.State, movingState)
						}
						if !reflect.DeepEqual(unchanged.Target, record.Target) {
							t.Fatalf("target = %+v, want %+v", unchanged.Target, record.Target)
						}
						if !reflect.DeepEqual(unchanged.LastError, record.LastError) {
							t.Fatalf("last error = %+v, want %+v", unchanged.LastError, record.LastError)
						}
						if unchanged.UpdatedAt != record.UpdatedAt {
							t.Fatalf("updated at = %q, want %q", unchanged.UpdatedAt, record.UpdatedAt)
						}
						if _, err := os.Stat(workerRoot); err != nil {
							t.Fatalf("the worker root is gone: %v", err)
						}
						sessionruntime.ReleaseMoveQueueHold(id)
					}
					record.State = lifecycle
					movesMust(t, store.SaveLifecycleSession(&record))
				}
				historicalArchive := controller.WriteCheckpointGateArchive(root, id, 7)
				completed := retainedStartupTestMove(&record)
				completed.OperationID = "historical-" + id
				completed.Phase = phase
				completed.QueueAdmissionStarted = false
				completed.QueueAdmissionFinished = true
				completed.CancellationRequested = phase == core.MovePhaseCancelled
				completed.PreparedDestination = nil
				completed.Checkpoint = &historicalArchive
				movesMust(t, store.SaveMoveOperation(&completed))
				// A crash during a later ordinary close must leave close recovery
				// in charge even while its historical Move row remains.
				record.State = core.SessionStateClosing
				movesMust(t, store.SaveLifecycleSession(&record))
				for _, exactHistoricalIntent := range []bool{false, true} {
					recovering := testRuntimeStateLoadingTheStore(t)
					closeIDs := map[string]struct{}{}
					if exactHistoricalIntent {
						closeIDs[completed.OperationID] = struct{}{}
					}
					owners, err := recovering.recoverMoves(ctx, []core.MoveOperation{completed}, closeIDs, map[string]struct{}{})
					admissionUnwrap(t, err)
					if movesContains(owners.moves, id) {
						t.Fatalf("a historical Move owns %s", id)
					}
					if movesContains(owners.closes, id) {
						t.Fatalf("a historical Move's close owns %s", id)
					}
					loaded, err := controller.ControllerLoad()
					movesMust(t, err)
					if !slices.Contains(InterruptedSuspendSessionIDs(&loaded), id) {
						t.Fatalf("%s is not an interrupted suspend", id)
					}
				}
				record.State = lifecycle
				movesMust(t, store.SaveLifecycleSession(&record))
				runtime := testRuntimeStateLoadingTheStore(t)
				if lifecycle == core.SessionStateProvisioning {
					// An older writer can preserve a now-historical exact marker.
					// It cannot authorize a rejected action to fail a new startup.
					movesRawExec(t, "UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id=?1", id)
					before := movesLoadSession(t, id)
					cancelled := NewLifecycleControl()
					cancelled.Cancelled.Store(true)
					if _, err := runtime.startSuspendSessionControlled(ctx, id, core.SuspendConsent{}, cancelled); err == nil {
						t.Fatal("a cancelled suspend was admitted")
					}
					unchanged := movesLoadSession(t, id)
					if unchanged.State != before.State {
						t.Fatalf("state = %v, want %v", unchanged.State, before.State)
					}
					if !reflect.DeepEqual(unchanged.LastError, before.LastError) {
						t.Fatalf("last error = %+v, want %+v", unchanged.LastError, before.LastError)
					}
					if unchanged.UpdatedAt != before.UpdatedAt {
						t.Fatalf("updated at = %q, want %q", unchanged.UpdatedAt, before.UpdatedAt)
					}
					connection, err := store.OpenConnection(store.DatabasePath())
					movesMust(t, err)
					var marker string
					movesMust(t, connection.QueryRow("SELECT close_requested_operation_id FROM session_moves WHERE session_id=?1", id).Scan(&marker))
					connection.Close()
					if marker != completed.OperationID {
						t.Fatalf("close marker = %q, want %q", marker, completed.OperationID)
					}
				}
				admissionUnwrap(t, runtime.PrepareSuspension(ctx, id))
				if movesLoadSession(t, id).State != lifecycle {
					t.Fatalf("resolved Move must preserve the existing cleanup route")
				}
				if movesContains(movesRecoveryCloses(t), completed.OperationID) {
					t.Fatal("a historical Move holds a close request")
				}
				if lifecycle == core.SessionStateParked {
					// Placed Parked owners now checkpoint on ordinary suspend instead of
					// settling workerlessly, while explicit without-checkpoint suspend still
					// cleans up without tripping interrupted Move recovery.
					parked := movesLoadSession(t, id)
					if daemonCloseRoute(&parked, true) != closeRouteGraceful {
						t.Fatal("a placed Parked owner does not close gracefully")
					}
					err := movesBounded(t, "the suspend without a checkpoint", func(ctx context.Context) error {
						return runtime.SuspendSessionWithConsent(ctx, id, core.SuspendConsent{
							WithoutCheckpoint:   true,
							ConfirmNoCheckpoint: true,
							HistoryOnly:         false,
						})
					})
					admissionUnwrap(t, err)
				} else {
					err := movesBounded(t, "the suspend", func(ctx context.Context) error {
						return runtime.SuspendSession(ctx, id)
					})
					admissionUnwrap(t, err)
				}
				closed := movesLoadSession(t, id)
				if closed.State != core.SessionStateStopped {
					t.Fatalf("state = %v, want Stopped", closed.State)
				}
				if closed.Target != nil {
					t.Fatalf("target = %+v, want none", closed.Target)
				}
				if _, err := os.Stat(workerRoot); err == nil {
					t.Fatal("the worker root survived the close")
				}
			}
		}
	})
}

// seedLiveSession is `seed_live_session`: it seeds the stand-in relay of a
// live session that has opened its native session, and gives the controller
// the Codex profile the session uses.
func seedLiveSession(t *testing.T, directory string, relayRoot string) {
	t.Helper()
	seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	movesMust(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "native-session",
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
		Resumed:                       true,
	})
	movesMust(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	movesMust(t, err)
	// Rust's `drop(seed)`.
	seed.Shutdown()
	profileHome := filepath.Join(directory, "profile")
	movesMust(t, os.MkdirAll(profileHome, 0o777))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
		return struct{}{}, nil
	})
	movesMust(t, err)
}

// cancelledMoveWorkerCleanup is `CancelledMoveWorkerCleanup`: it stops the
// test's worker when the test ends.
func cancelledMoveWorkerCleanup(t *testing.T, root string, sessionID string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(root, "hel")); err != nil {
			return
		}
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
		plan, err := targets.StopWorkerPlan(&backend, sessionID, "stop cancelled Move test worker")
		if err == nil {
			_, err = plan.Execute(core.ProcessExecutor{}, workerstaging.ControlWorker{})
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "test worker cleanup failed: %s\n", errorChainText(err))
		}
	})
}

// Hard-won: #1709: Cancelled unfenced in-place Move stayed unresolved forever and blocked sub-agent close and parent handback
//
// Rust marks this test `#[ignore = "requires a matching built mj-worker via
// MJ_WORKER_BINARY"]`; the Go test skips the same way.
func TestStuckCancelledInPlaceMove(t *testing.T) {
	workerBinary := os.Getenv("MJ_WORKER_BINARY")
	if workerBinary == "" {
		t.Skip("requires a matching built mj-worker via MJ_WORKER_BINARY")
	}
	movesMust(t, core.VerifyWorkerBuild(workerBinary))
	const child = "MJ_TEST_STUCK_CANCELLED_IN_PLACE_MOVE"
	scenario, isChild := os.LookupEnv(child)
	if !isChild {
		for _, marker := range []string{"close", "none"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
				Env(child, marker).
				Env("MJ_WORKER_BINARY", workerBinary).
				IsolatedStore(t.TempDir()))
		}
		return
	}
	skipWhenUnported(t, func() {
		ctx := t.Context()
		installIsolatedWriter(t)
		root := t.TempDir()
		childRoot := filepath.Join(root, core.LatchRelaySession)
		cancelledMoveWorkerCleanup(t, childRoot, core.LatchRelaySession)
		seedLiveSession(t, root, childRoot)
		binary, err := os.ReadFile(workerBinary)
		movesMust(t, err)
		movesMust(t, os.WriteFile(filepath.Join(childRoot, "hel"), binary, 0o755))
		_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			config.Targets["local"] = core.TargetTemplateLocalBare{}
			return struct{}{}, nil
		})
		movesMust(t, err)
		finalEvent := strings.Repeat("journal-only child output ", 4096)
		journal, err := worker.DurableRelayOpen(childRoot, core.LatchRelaySession, "1.0.0")
		movesMust(t, err)
		_, err = journal.RecordObservation(core.RelayObservationWarning{Message: finalEvent})
		movesMust(t, err)
		// Rust's `drop(journal)`.
		journal.Shutdown()

		workspace, err := store.CreateWorkspace("Recover dead child close")
		movesMust(t, err)
		parentID := "0123456789abcdef0123456789abcdef"
		parentDir := filepath.Join(root, "parent-workspace")
		movesMust(t, os.Mkdir(parentDir, 0o777))
		movesMust(t, os.WriteFile(filepath.Join(parentDir, "parent-work"), []byte("keep"), 0o666))
		parentRoot := filepath.Join(root, parentID)
		movesMust(t, os.Mkdir(parentRoot, 0o777))
		movesMust(t, os.WriteFile(filepath.Join(parentRoot, "private"), []byte("parent worker"), 0o666))
		parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
		parent.ProjectDirectory = &parentDir
		parent.Target = core.TargetLocatorLocalBare{WorkerRoot: parentRoot}
		movesMust(t, store.SaveSession(&parent))
		childRecord := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateClosing)
		childRecord.ProjectDirectory = &parentDir
		childRecord.Target = core.TargetLocatorLocalBare{WorkerRoot: childRoot}
		relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
		relation.WorkingDirectory = "deleted-child-cwd"
		movesMust(t, store.SaveSubagentSession(&childRecord, &relation))
		operation := retainedStartupTestMove(&childRecord)
		operation.InPlace = true
		operation.RecoverySession = nil
		operation.Phase = core.MovePhaseCancelled
		operation.CancellationRequested = true
		operation.QueueAdmissionStarted = false
		movesMust(t, store.SaveMoveOperation(&operation))
		if scenario == "close" {
			movesRawExec(t, "UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id=?1", core.LatchRelaySession)
		}
		missingCwd := filepath.Join(parentDir, relation.WorkingDirectory)
		if _, err := os.Stat(missingCwd); err == nil {
			t.Fatalf("%s exists", missingCwd)
		}

		loaded, err := controller.ControllerLoad()
		movesMust(t, err)
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: childRoot}
		plan, err := targets.ReconnectPlan(&backend, core.LatchRelaySession)
		movesMust(t, err)
		reconnect := plan.Commands[0]
		channels, err := sessionruntime.SpawnSessionManager(ctx)
		movesMust(t, err)
		t.Cleanup(channels.Shutdown.Close)
		movesMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{{
			SessionID:      core.LatchRelaySession,
			Spec:           reconnect,
			WorkerRecovery: nil,
			ProjectMemory:  nil,
		}}))
		_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
		movesMust(t, err)
		recovery := channels.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
		state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
		operations, closeOperations, err := store.LoadMoveRecovery()
		movesMust(t, err)
		owners, err := state.recoverMoves(ctx, operations, closeOperations, map[string]struct{}{})
		admissionUnwrap(t, err)
		if movesContains(owners.closes, core.LatchRelaySession) {
			admissionUnwrap(t, state.recoverSuspension(ctx, core.LatchRelaySession))
		}
		expectedState := core.SessionStateStopped
		if scenario == "none" {
			expectedState = core.SessionStateError
		}
		settleDeadline := time.Now().Add(90 * time.Second)
		for {
			record := movesLoadSession(t, core.LatchRelaySession)
			if record.State == expectedState {
				break
			}
			if record.State == core.SessionStateError {
				t.Fatalf("startup close failed: %v", record.LastError)
			}
			if time.Now().After(settleDeadline) {
				t.Fatal("startup recovery did not settle child")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if scenario == "none" {
			// Error is persisted before the Move lifecycle releases ownership.
			finishDeadline := time.Now().Add(90 * time.Second)
			for fencedLifecycleRunning(state, core.LatchRelaySession) {
				if time.Now().After(finishDeadline) {
					t.Fatal("startup Move recovery did not finish")
				}
				time.Sleep(20 * time.Millisecond)
			}
			kept := movesLoadSession(t, core.LatchRelaySession)
			if !reflect.DeepEqual(kept.Target, childRecord.Target) {
				t.Fatalf("target = %+v, want %+v", kept.Target, childRecord.Target)
			}
			if _, err := os.Stat(childRoot); err != nil {
				t.Fatalf("the child root is gone: %v", err)
			}
			if _, err := os.Stat(filepath.Join(childRoot, core.RelayStateFile)); err != nil {
				t.Fatalf("the relay state is gone: %v", err)
			}
			if _, err := os.Stat(filepath.Join(childRoot, "relay.db")); err != nil {
				t.Fatalf("the relay journal is gone: %v", err)
			}
			current, err := controller.ControllerLoad()
			movesMust(t, err)
			if slices.Contains(InterruptedSuspendSessionIDs(&current), core.LatchRelaySession) {
				t.Fatal("the child's cleanup is still an interrupted suspend")
			}
			admissionUnwrap(t, state.CloseSubagentRequest(ctx, core.LatchRelaySession, parentID, "explicit-close-after-move"))
		}
		if settled := movesLoadMove(t, core.LatchRelaySession); !settled.IsResolved() {
			t.Fatal("the Move is unresolved")
		}
		stored, err := store.LoadState()
		movesMust(t, err)
		storedChild := stored.Sessions.GetShared(core.LatchRelaySession)
		if storedChild == nil || storedChild.State != core.SessionStateStopped {
			t.Fatalf("child = %+v, want Stopped", storedChild)
		}
		if storedChild.Target != nil {
			t.Fatalf("target = %+v, want none", storedChild.Target)
		}
		if !stored.IsStoppedSubagent(core.LatchRelaySession) {
			t.Fatal("the child is not a stopped sub-agent")
		}
		active, err := orchestratorActiveChildrenSync(parentID)
		movesMust(t, err)
		if len(active) != 0 {
			t.Fatalf("active children = %+v, want none", active)
		}
		if _, err := os.Stat(childRoot); err == nil {
			t.Fatal("private root removed only after final sync")
		}
		if _, err := os.Stat(missingCwd); err == nil {
			t.Fatal("child cwd was not recreated")
		}
		if !reflect.DeepEqual(*stored.Sessions.GetShared(parentID), parent) {
			t.Fatalf("parent = %+v, want %+v", *stored.Sessions.GetShared(parentID), parent)
		}
		private, err := os.ReadFile(filepath.Join(parentRoot, "private"))
		movesMust(t, err)
		if string(private) != "parent worker" {
			t.Fatalf("parent worker file = %q", private)
		}
		work, err := os.ReadFile(filepath.Join(parentDir, "parent-work"))
		movesMust(t, err)
		if string(work) != "keep" {
			t.Fatalf("parent work file = %q", work)
		}
		history, err := store.LoadMaterializedSession(core.LatchRelaySession)
		movesMust(t, err)
		if history == nil {
			t.Fatal("the child has no materialized session")
		}
		if _, closed := history.Execution.(core.MaterializedExecutionStateClosed); !closed {
			t.Fatalf("execution = %+v, want Closed", history.Execution)
		}
		encoded, err := core.SerdeJSON(history)
		movesMust(t, err)
		if !strings.Contains(string(encoded), finalEvent) {
			t.Fatal("the closed child's history lost its final event")
		}
		movesMust(t, upgrades.Shutdown(ctx))
	})
}
