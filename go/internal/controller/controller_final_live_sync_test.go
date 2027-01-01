package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestFinalLiveSyncShutdown(t *testing.T) {
	for _, test := range []struct {
		name     string
		shutdown bool
		validate bool
	}{
		{"waiting for receipt", true, false},
		{"waiting for validation", true, true},
		{"published before shutdown", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				shutdown, stop := context.WithCancel(ctx)
				defer stop()
				executor := core.NewCancellableProcessExecutor(&atomic.Bool{}).WithShutdownCancellation(shutdown)
				commands, requests := async.NewMpsc[sessionruntime.ManagerCommand](1)
				actor, queued := async.NewMpsc[sessionruntime.ActorCommand](1)
				capture := suspendCapture{manager: &sessionruntime.SessionManagerControl{Commands: commands}}
				if test.validate {
					capture.selection.ValidateBeforePublish = func() error {
						t.Error("validation ran without a publication request")
						return nil
					}
				}
				done := make(chan error, 1)
				go func() {
					_, err := capture.finalLiveSync(ctx, executor, "session", "suspend", nil, test.validate)
					done <- err
				}()
				request, ok := requests.Recv(ctx)
				if !ok {
					t.Fatal("manager never received session lookup")
				}
				request.(sessionruntime.ManagerCommandSession).Reply.Send(&sessionruntime.ManagedSessionHandle{Commands: actor})
				command, ok := queued.Recv(ctx)
				if !ok {
					t.Fatal("actor never received final sync")
				}
				final := command.(sessionruntime.ActorCommandFinalLiveSync)
				if test.shutdown {
					// No actor response. Shutdown alone must unblock both waits.
					stop()
					err := <-done
					if !errors.Is(err, core.ErrOperationCancelled) || ctx.Err() != nil || final.Context.Err() == nil {
						t.Fatalf("sync error %v, parent %v, actor %v", err, ctx.Err(), final.Context.Err())
					}
					return
				}
				slot := &core.ProjectMemorySyncSlot{}
				guard, _ := slot.TryExclusive()
				final.Reply.Send(async.Result[sessionruntime.FinalSyncReceipt]{Value: sessionruntime.FinalSyncReceipt{SyncExclusion: guard}})
				requireNoError(t, <-done)
				stop()
				if _, ok := slot.TryExclusive(); ok {
					t.Fatal("publication lost its exclusion before settlement")
				}
				capture.release()
				next, ok := slot.TryExclusive()
				if !ok {
					t.Fatal("settlement leaked the publication exclusion")
				}
				next.Release()
			})
		})
	}
}

func TestSuspendCaptureSlotWait(t *testing.T) {
	for _, mode := range []string{"caller cancellation", "shutdown", "already cancelled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				shutdown, stop := context.WithCancel(t.Context())
				defer stop()
				executor := core.NewCancellableProcessExecutor(&atomic.Bool{}).WithShutdownCancellation(shutdown)
				capture := suspendCapture{manager: &sessionruntime.SessionManagerControl{SessionGate: core.NewRecoveryGate()}}
				slot := capture.manager.SessionGate.ProjectMemorySyncSlot("session")
				var held *core.ProjectMemorySyncGuard
				want := context.Canceled
				if mode == "already cancelled" {
					cancel()
				} else {
					held, _ = slot.TryExclusive()
				}
				done := make(chan error, 1)
				go func() {
					done <- capture.hold(ctx, core.NewShutdownOnly(executor), "session")
				}()
				synctest.Wait()
				switch mode {
				case "shutdown":
					// The idle reservation deadline only applies after the slot wait.
					time.Sleep(idleWorkerReservationTimeout + time.Second)
					stop()
					want = core.ErrOperationCancelled
				case "caller cancellation":
					cancel()
				}
				err := <-done
				held.Release()
				if !errors.Is(err, want) || capture.selection.Exclusion != nil {
					t.Fatalf("hold returned %v, want %v without a guard", err, want)
				}
				next, ok := slot.TryExclusive()
				if !ok {
					t.Fatal("failed hold leaked the sync slot")
				}
				next.Release()
			})
		})
	}
}

func TestHistoryOnlyPublicationCancelledBeforeValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A detached session would pass without any Git probes. Cancellation
	// must still prevent a successful publication vote.
	err := CheckpointRetryWithoutCheckpoint.validateHistoryOnlyBeforePublish(ctx, &core.SessionRecord{}, &core.Config{}, core.ProcessExecutor{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("validation after cancellation returned %v", err)
	}
}
