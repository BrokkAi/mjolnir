package controller

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Reconnecting to a checkpoint worker retired the parked
// source and reported a completed Move before the destination harness opened.
func TestCheckpointWorkerCannotCompleteParkedMove(t *testing.T) {
	for _, kind := range []string{"original", "replacement"} {
		t.Run(kind, func(t *testing.T) {
			eachParkedRole(t, func(t *testing.T, topLevel bool) {
				move := interruptParkedMove(t, topLevel, launchPublished, failedBootMarkerAbsent)
				move.target.deadBeforeStart.Store(false)
				id := move.source.ID
				ctx := context.Background()
				seed, err := worker.DurableRelayOpen(*move.source.ProjectDirectory, id, "1.0.0")
				requireNoError(t, err)
				_, err = seed.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: *move.source.NativeSessionID, Resumed: true})
				requireNoError(t, err)
				seed.Shutdown()
				replace := func() {
					t.Helper()
					owner, err := store.WorkerTestPermit(ctx, id, "replace parked Move worker")
					requireNoError(t, err)
					defer owner.Release()
					scoped := owner.ScopeBlocking(ctx)
					target := move.controller.State.Sessions.Index(id).Target
					requireNoError(t, owner.SettleDeadRestart(scoped, target))
					requireNoError(t, owner.BeginRestart(scoped, target, ""))
					for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
						requireNoError(t, store.AdvanceWorkerRestart(scoped, id, owner.BootID(), phase))
					}
				}
				settle := func() error {
					t.Helper()
					admission := store.SessionAdmission(id)
					defer admission.Release()
					returned, err := move.controller.settlePendingParkedMoveBoot(ctx, &admission, id, move.operation.OperationID, move.executor)
					if returned {
						t.Fatalf("returned to source: %v", err)
					}
					return err
				}
				original := kind == "original"
				if !original {
					replace()
				}
				before, err := store.LoadWorkerRestart(id)
				requireNoError(t, err)
				if before == nil || before.HasParkedSource != original {
					t.Fatalf("unexpected initial intent %+v", before)
				}
				t.Setenv(core.LatchCheckpointOnly, "1")
				activation := settle()
				after, err := store.LoadWorkerRestart(id)
				requireNoError(t, err)
				if original {
					if activation == nil || !reflect.DeepEqual(before, after) {
						t.Errorf("checkpoint activation = %v, intent = %+v, want refusal retaining %+v", activation, after, before)
					}
				} else {
					requireNoError(t, activation)
					if after != nil {
						t.Errorf("ordinary checkpoint restart still pending: %+v", after)
					}
				}
				saved, err := store.LoadMoveOperation(id)
				requireNoError(t, err)
				if saved == nil || saved.Phase != core.MovePhaseDestinationStarting {
					t.Fatalf("checkpoint worker settled the Move: %+v", saved)
				}
				requireNoError(t, os.Unsetenv(core.LatchCheckpointOnly))
				if !original {
					replace()
				}
				requireNoError(t, settle())
				saved, err = store.LoadMoveOperation(id)
				requireNoError(t, err)
				if saved == nil || saved.Phase != core.MovePhaseCompleted {
					t.Fatalf("native worker did not complete the Move: %+v", saved)
				}
			})
		})
	}
}
