// Port of mj-controller/src/controller/checkpoint/workspace_lease.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Preserve the existing upgrade handshake deadline for both connection owners.
const idleWorkerReservationTimeout time.Duration = 30 * time.Second

// An idle workspace operation holds the managed connection and a worker
// barrier. Dropping this value disconnects and cancels the barrier; releasing
// it resumes dispatch without claiming that an archive covers the journal.
//
// Rust moves this value, so exactly one owner ever releases it. Go copies
// structs, so the lease and the worker permit are held by pointer: a copy
// shares them, `Close` and `WorkerPermit.Release` are idempotent, and a
// holder that did not hand the lease on drops it with
// `dropIdleWorkspaceLease`.
type IdleWorkspaceLease struct {
	lease       *sessionruntime.ManagedSessionLease
	commandID   string
	harness     core.HarnessKind
	replacement core.WorkerReplacement
	readyCursor core.RelayCursor
	workerOwner *store.WorkerPermit
	// unverified: the lease's connection is the actor's bare client holding
	// ReserveIdle without any sync. No snapshot verification is possible
	// or needed; the lease is only stopped under, replaced, or dropped.
	unverified bool
}

// holdLiveSyncForWorkerStop keeps live and project-memory syncs away from a
// worker that Restart or Suspend is about to stop: it cancels the running one,
// waits for it to end, and lets none start until the guard is released. The
// session's actor runs a cancelled sync again afterwards. Take it without
// daemon handoff admission, so shutdown can interrupt the wait, and
// before the idle lease, so the lease never takes the connection from a
// running sync. A swap that retries on its own takes the slot only when it is
// free, so that its attempts never keep a sync from finishing.
func holdLiveSyncForWorkerStop(ctx context.Context, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sessionID string) (*core.ProjectMemorySyncGuard, error) {
	// Slot queueing must not spend the worker reservation deadline.
	slotWait := executor.PauseDeadline()
	defer slotWait.End()
	wait, finish := core.CommandExecutorCancellationContext(ctx, executor, "wait for live sync before stopping the worker")
	guard, err := manager.HoldLiveSync(wait, sessionID)
	// A free slot can win even when cancellation is already observable.
	if err == nil {
		err = wait.Err()
	}
	finish(&err)
	if err != nil {
		guard.Release()
		return nil, fmt.Errorf("wait for live sync before stopping the worker: %w", err)
	}
	return guard, nil
}

// withTimeout is `tokio::time::timeout(limit, work).await.context(message)?`:
// work runs on a context that ends at limit, and a failure that comes with
// the end of that deadline reads as the timeout, with the context message
// over "deadline has elapsed" as anyhow chains them. Time spent before work
// starts does not count against it.
func withTimeout[T any](ctx context.Context, limit time.Duration, message string, work func(ctx context.Context) (T, error)) (T, error) {
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	value, err := work(bounded)
	if err != nil && ctx.Err() == nil && bounded.Err() != nil {
		var zero T
		return zero, fmt.Errorf("%s: %w", message, errors.New("deadline has elapsed"))
	}
	return value, err
}

// sleepWithContext waits for d, or returns the error of ctx when it ends first
// (`tokio::time::sleep` inside a future that the caller may drop).
func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reserve an idle worker without taking a busy turn's control channel.
// Rust: `IdleWorkspaceLease::acquire_for_upgrade`.
func IdleWorkspaceLeaseAcquireForUpgrade(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind) (IdleWorkspaceLease, bool, error) {
	return idleWorkspaceLeaseAcquireForReplacement(ctx, admission, handle, harness, core.WorkerReplacementAutomaticUpgrade)
}

// workerNotIdle is the refusal of a worker that has work.
const workerNotIdle = "the session is not idle"

// Rust: `IdleWorkspaceLease::acquire_for_replacement`.
func idleWorkspaceLeaseAcquireForReplacement(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind, replacement core.WorkerReplacement) (IdleWorkspaceLease, bool, error) {
	lease, refused, err := idleWorkspaceLeaseAcquireWithTerms(ctx, admission, handle, harness, replacement, nil)
	return lease, refused == "" && err == nil, err
}

// idleWorkspaceLeaseAcquireWithTerms: refused is empty when the worker holds
// its idle barrier, and otherwise says why it does not. With park the worker
// also applies those terms (ReserveIdleForPark), and a worker that cannot is
// sessionruntime.ErrIdleParkUnsupported.
func idleWorkspaceLeaseAcquireWithTerms(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind, replacement core.WorkerReplacement, park *core.IdleParkTerms) (lease IdleWorkspaceLease, refused string, err error) {
	workerOwner, err := store.WorkerPermitAcquire(ctx, handle.ID(), admission)
	if err != nil {
		return IdleWorkspaceLease{}, "", err
	}
	// The permit goes with every return that does not hand it to the lease.
	handedOn := false
	defer func() {
		if !handedOn {
			workerOwner.Release()
		}
	}()
	acquired, err := withTimeout(ctx, idleWorkerReservationTimeout, "idle worker reservation timed out; worker was left running",
		func(ctx context.Context) (*IdleWorkspaceLease, error) {
			lease, err := handle.LeaseIdleConnection(ctx, harness, replacement, admission)
			if err != nil {
				return nil, err
			}
			if lease == nil {
				refused = workerNotIdle
				return nil, nil
			}
			commandID, readyCursor, refusal, err := idleWorkspaceLeaseReserveConnection(ctx, lease.ConnectionMut(), harness, replacement, park)
			if err != nil {
				lease.Close()
				return nil, err
			}
			if refusal != "" {
				refused = refusal
				// A legacy bootstrap may already hold BeginCheckpoint.
				// Disconnect on deferral so the worker cancels that barrier.
				lease.Close()
				return nil, nil
			}
			return &IdleWorkspaceLease{
				lease:       lease,
				commandID:   commandID,
				harness:     harness,
				replacement: replacement,
				readyCursor: readyCursor,
				workerOwner: workerOwner,
			}, nil
		})
	if err != nil {
		return IdleWorkspaceLease{}, "", err
	}
	if acquired == nil {
		return IdleWorkspaceLease{}, refused, nil
	}
	handedOn = true
	return *acquired, "", nil
}

// IdleWorkspaceLeaseAcquireUnverified reserves an idle worker whose events
// failed verification, without syncing them. The actor takes the ReserveIdle
// hold itself on a bare connection (hello and Status only); this keeps that
// connection open as the lease until the stop is confirmed, and never syncs.
func IdleWorkspaceLeaseAcquireUnverified(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind) (IdleWorkspaceLease, bool, error) {
	workerOwner, err := store.WorkerPermitAcquire(ctx, handle.ID(), admission)
	if err != nil {
		return IdleWorkspaceLease{}, false, err
	}
	handedOn := false
	defer func() {
		if !handedOn {
			workerOwner.Release()
		}
	}()
	acquired, err := withTimeout(ctx, idleWorkerReservationTimeout, "idle worker reservation timed out; worker was left running",
		func(ctx context.Context) (*IdleWorkspaceLease, error) {
			lease, err := handle.LeaseIdleConnectionUnverified(ctx, harness, core.WorkerReplacementAutomaticUpgrade, admission)
			if err != nil {
				return nil, err
			}
			if lease == nil {
				return nil, nil
			}
			if lease.Unverified {
				return &IdleWorkspaceLease{
					lease:       lease,
					commandID:   lease.BarrierCommandID,
					harness:     harness,
					replacement: core.WorkerReplacementAutomaticUpgrade,
					readyCursor: lease.BarrierReadyCursor,
					workerOwner: workerOwner,
					unverified:  true,
				}, nil
			}
			commandID, readyCursor, reserved, err := idleWorkspaceLeaseReserveConnectionForUpgrade(ctx, lease.ConnectionMut(), harness, core.WorkerReplacementAutomaticUpgrade)
			if err != nil {
				lease.Close()
				return nil, err
			}
			if !reserved {
				lease.Close()
				return nil, nil
			}
			return &IdleWorkspaceLease{
				lease:       lease,
				commandID:   commandID,
				harness:     harness,
				replacement: core.WorkerReplacementAutomaticUpgrade,
				readyCursor: readyCursor,
				workerOwner: workerOwner,
			}, nil
		})
	if err != nil {
		return IdleWorkspaceLease{}, false, err
	}
	if acquired == nil {
		return IdleWorkspaceLease{}, false, nil
	}
	handedOn = true
	return *acquired, true, nil
}

// The same atomic idle/barrier handshake for managed and recovery connections.
// Rust: `IdleWorkspaceLease::reserve_connection_for_upgrade`.
func idleWorkspaceLeaseReserveConnectionForUpgrade(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement) (string, core.RelayCursor, bool, error) {
	commandID, readyCursor, refused, err := idleWorkspaceLeaseReserveConnection(ctx, connection, harness, replacement, nil)
	return commandID, readyCursor, refused == "" && err == nil, err
}

func idleWorkspaceLeaseReserveConnection(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement, park *core.IdleParkTerms) (string, core.RelayCursor, string, error) {
	type reservation struct {
		commandID   string
		readyCursor core.RelayCursor
		refused     string
	}
	result, err := withTimeout(ctx, idleWorkerReservationTimeout, "idle worker reservation timed out; worker was left running",
		func(ctx context.Context) (reservation, error) {
			idleContext := core.NewIdleContext(harness, replacement)
			if !connection.OperationalState().IdleFor(&idleContext).IsIdle() {
				return reservation{refused: workerNotIdle}, nil
			}
			label := "worker-upgrade"
			if park != nil {
				label = "idle-park"
			}
			commandID, err := core.NewCommandID(label)
			if err != nil {
				return reservation{}, err
			}
			protocol := connection.ProtocolVersion()
			operational := connection.OperationalState()
			preparationFailed := operational.HarnessPreparationFailed()
			facts := operational.Facts()
			legacyGoal := protocol >= 21 && protocol < core.RelayIdleGoalIntentProtocol && facts.GoalActive
			// A replacement nobody asked for must not end a shell a person
			// holds open in the session terminal. The worker decides that
			// with the reservation, so the reservation says which kind it is.
			unrequested := replacement.Unrequested()
			// Before protocol 136 managed children only have an observed
			// liveness check. Top-level workers publish no liveness.
			observedBusy := func(op *core.RelayOperationalState) bool {
				return unrequested && park == nil && protocol < core.RelayUnrequestedProcessCheckProtocol && op.WorkLiveness != nil && op.WorkLiveness.Alive > 0
			}
			if observedBusy(operational) {
				return reservation{refused: workerNotIdle}, nil
			}
			if park != nil {
				// The terms of an idle park go with the reservation. A
				// reservation without them looks at the processes too, but
				// asks nothing more of the session.
				refused, err := connection.ReserveIdleForPark(ctx, commandID, *park)
				if err != nil || refused != "" {
					return reservation{refused: refused}, err
				}
			} else if !preparationFailed && protocol >= 21 && !legacyGoal {
				reserved, err := connection.ReserveIdle(ctx, commandID, unrequested)
				if err != nil {
					return reservation{}, err
				}
				if !reserved {
					return reservation{refused: workerNotIdle}, nil
				}
			} else {
				// Old ReserveIdle predicates refuse a saved goal even when no
				// work is running. Bootstrap with observed idle and a dispatch
				// barrier, not an atomic idle reservation. Failed preparation
				// also uses this path. Recheck work and the cut before swapping.
				reason := "idle worker replacement"
				if _, err := connection.Submit(ctx, commandID, core.RelayCommandBeginCheckpoint{
					Reason:                     &reason,
					PreservesUncertainSteering: protocol >= core.RelayCheckpointUncertainSteeringProtocol,
				}); err != nil {
					return reservation{}, err
				}
			}
			for {
				snapshot, err := connection.Sync(ctx)
				if err != nil {
					return reservation{}, err
				}
				var readyCursor *core.RelayCursor
				if checkpointBarrierIsReady(&snapshot, commandID) {
					published := snapshot.Operational.Get().CheckpointReady
					if published == nil {
						return reservation{}, errors.New("idle worker barrier lacks its ready cursor")
					}
					cursor := *published
					if err := validateCheckpointBarrierSnapshot(&snapshot, commandID, &cursor); err != nil {
						if CheckpointWasDeferred(err) {
							return reservation{refused: err.Error()}, nil
						}
						return reservation{}, err
					}
					readyCursor = &cursor
				}
				holdingBarrier := idleContext.HoldingBarrier()
				if observedBusy(snapshot.Operational.Get()) || !snapshot.Operational.Get().IdleFor(&holdingBarrier).IsIdle() {
					// Dropping the connection releases the barrier even if its
					// acknowledgement was lost. No worker is stopped.
					return reservation{refused: workerNotIdle}, nil
				}
				if readyCursor != nil {
					// An accepted BeginCheckpoint has the same identity as
					// ReserveIdle's barrier. Confirm it without the old goal
					// predicate, while still checking private reviewer work.
					// The pending/active barrier prevents new reviewer admission.
					// A worker whose harness preparation failed still hosts the
					// session terminal, and took the bootstrap path above,
					// which did not ask it about one.
					terminalUnasked := preparationFailed && unrequested && protocol >= core.RelaySessionTerminalProtocol
					if park == nil && ((legacyGoal && !preparationFailed) || terminalUnasked) {
						confirmed, err := connection.ReserveIdle(ctx, commandID, unrequested)
						if err != nil {
							return reservation{}, err
						}
						if !confirmed {
							// Disconnect so the worker cancels the accepted barrier.
							return reservation{refused: workerNotIdle}, nil
						}
					}
					return reservation{commandID: commandID, readyCursor: *readyCursor}, nil
				}
				if err := sleepWithContext(ctx, 25*time.Millisecond); err != nil {
					return reservation{}, err
				}
			}
		})
	if err != nil {
		return "", core.RelayCursor{}, "", err
	}
	return result.commandID, result.readyCursor, result.refused, nil
}

// commitPark asks the worker to refuse new work before stopping it. Only
// ordinary parking can defer a late tool request until the next wake. Move
// rollback changes profiles and requires the worker's atomic agreement.
func commitPark(ctx context.Context, connection *sessionruntime.StandaloneSession, commandID string, readyCursor core.RelayCursor, allowLegacyFallback bool) (refused string, err error) {
	return withTimeout(ctx, idleWorkerReservationTimeout, "the worker did not decide about its park in time; it was not stopped",
		func(ctx context.Context) (string, error) {
			client := connection.Client
			refused, err := client.CommitPark(ctx, commandID, readyCursor)
			if !allowLegacyFallback || !errors.Is(err, sessionruntime.ErrParkCommitUnsupported) {
				return refused, err
			}
			// An older worker cannot decide. Its queue is read once more, but a
			// request may still arrive before the stop. It is then delivered
			// after the next start.
			unfinished, err := client.UnfinishedToolRequests(ctx)
			if err != nil || unfinished == 0 {
				return "", err
			}
			return fmt.Sprintf("%d tool request(s) of the session are not finished", unfinished), nil
		})
}

func (i *IdleWorkspaceLease) protocolVersion() uint32 {
	return i.lease.ConnectionMut().ProtocolVersion()
}

func (i *IdleWorkspaceLease) verifyForUpgrade(ctx context.Context) (bool, error) {
	_, verified, err := i.reservedSnapshot(ctx)
	return verified, err
}

func (i *IdleWorkspaceLease) reservedSnapshot(ctx context.Context) (core.ManagedSessionSnapshot, bool, error) {
	return idleWorkspaceLeaseVerifyReservedSnapshot(ctx, i.lease.ConnectionMut(), i.harness, i.replacement, i.commandID, &i.readyCursor)
}

// Rust: `IdleWorkspaceLease::verify_reserved_connection`.
func idleWorkspaceLeaseVerifyReservedConnection(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement, commandID string, readyCursor *core.RelayCursor) (bool, error) {
	_, verified, err := idleWorkspaceLeaseVerifyReservedSnapshot(ctx, connection, harness, replacement, commandID, readyCursor)
	return verified, err
}

// Rust: `IdleWorkspaceLease::verify_reserved_snapshot`.
func idleWorkspaceLeaseVerifyReservedSnapshot(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement, commandID string, readyCursor *core.RelayCursor) (core.ManagedSessionSnapshot, bool, error) {
	snapshot, err := connection.Sync(ctx)
	if err != nil {
		return core.ManagedSessionSnapshot{}, false, err
	}
	verified, err := reservedBarrierValid(snapshot.Operational.Get(), harness, replacement, commandID, readyCursor)
	if err != nil {
		return core.ManagedSessionSnapshot{}, false, err
	}
	if !verified {
		return core.ManagedSessionSnapshot{}, false, nil
	}
	// The caller reads the worker's facts, not the barrier that holds them.
	snapshot.Operational.Mut().CheckpointBarrier = nil
	return snapshot, true, nil
}

// reservedBarrierValid is the final check before a reserved worker is
// stopped, over one operational state: the barrier still publishes its
// ready cursor for commandID, no harness turn started after that cursor,
// and the worker is idle behind the holding barrier. The synced verifier
// feeds it a synced snapshot's state; the unverified swap feeds it a
// fresh Status from the lease's bare connection. A false result with no
// error means defer (the worker started work, or its barrier moved); a
// non-deferred validation error propagates, as it always has here.
func reservedBarrierValid(operational *core.RelayOperationalState, harness core.HarnessKind, replacement core.WorkerReplacement, commandID string, readyCursor *core.RelayCursor) (bool, error) {
	if !sessionruntime.CheckpointBarrierReadyOn(operational, commandID) || operational.CheckpointReady == nil || *operational.CheckpointReady != *readyCursor {
		return false, nil
	}
	if err := validateCheckpointBarrierOn(operational, commandID, readyCursor); err != nil {
		if CheckpointWasDeferred(err) {
			return false, nil
		}
		return false, err
	}
	holdingBarrier := core.NewIdleContext(harness, replacement).HoldingBarrier()
	if !operational.IdleFor(&holdingBarrier).IsIdle() {
		return false, nil
	}
	return true, nil
}

// The replacement worker's connection takes the lease's place, the lease goes
// back to its actor, and the worker permit is given up.
func (i *IdleWorkspaceLease) finishReplacement(connection sessionruntime.StandaloneSession) {
	defer i.workerOwner.Release()
	i.lease.ReplaceConnection(&connection)
	i.lease.Release()
}

// Rust: `IdleWorkspaceLease::acquire`.
func IdleWorkspaceLeaseAcquire(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind) (IdleWorkspaceLease, error) {
	workerOwner, err := store.WorkerPermitAcquire(ctx, handle.ID(), admission)
	if err != nil {
		return IdleWorkspaceLease{}, err
	}
	// The permit goes with every return that does not hand it to the lease.
	handedOn := false
	defer func() {
		if !handedOn {
			workerOwner.Release()
		}
	}()
	operation, err := withTimeout(ctx, 30*time.Second, "session did not become available for a file write within 30 seconds",
		func(ctx context.Context) (IdleWorkspaceLease, error) {
			lease, err := handle.LeaseConnection(ctx, admission)
			if err != nil {
				return IdleWorkspaceLease{}, err
			}
			// A lease that is not handed on is dropped: its connection goes,
			// and any barrier it opened with it.
			kept := false
			defer func() {
				if !kept {
					lease.Close()
				}
			}()
			snapshot, err := lease.ConnectionMut().Sync(ctx)
			if err != nil {
				return IdleWorkspaceLease{}, err
			}
			idleContext := core.NewIdleContext(harness, core.WorkerReplacementOther)
			if !snapshot.Operational.Get().IdleFor(&idleContext).IsIdle() {
				return IdleWorkspaceLease{}, core.RefusalPreconditionf("session must be live and idle with no queued or background work")
			}
			commandID, err := core.NewCommandID("workspace-write")
			if err != nil {
				return IdleWorkspaceLease{}, err
			}
			preservesUncertainSteering := lease.ConnectionMut().ProtocolVersion() >= core.RelayCheckpointUncertainSteeringProtocol
			reason := "API workspace file write"
			if _, err := lease.ConnectionMut().Submit(ctx, commandID, core.RelayCommandBeginCheckpoint{
				Reason:                     &reason,
				PreservesUncertainSteering: preservesUncertainSteering,
			}); err != nil {
				return IdleWorkspaceLease{}, err
			}
			for {
				snapshot, err := lease.ConnectionMut().Sync(ctx)
				if err != nil {
					return IdleWorkspaceLease{}, err
				}
				if checkpointBarrierIsReady(&snapshot, commandID) {
					published := snapshot.Operational.Get().CheckpointReady
					if published == nil {
						return IdleWorkspaceLease{}, errors.New("file write barrier lacks its ready cursor")
					}
					operation := IdleWorkspaceLease{
						lease:       lease,
						commandID:   commandID,
						harness:     harness,
						replacement: core.WorkerReplacementOther,
						readyCursor: *published,
						workerOwner: workerOwner,
					}
					if err := operation.Verify(ctx); err != nil {
						return IdleWorkspaceLease{}, err
					}
					kept = true
					return operation, nil
				}
				// The bare flag misses a turn or a tool the projection has
				// not caught up with. The lease already holds the barrier, so
				// ask whether anything *else* is running.
				facts := snapshot.Operational.Get().Facts()
				if core.HasWorkInFlight(&facts) {
					return IdleWorkspaceLease{}, core.RefusalPreconditionf("session started work before the file barrier was ready")
				}
				if err := sleepWithContext(ctx, 25*time.Millisecond); err != nil {
					return IdleWorkspaceLease{}, err
				}
			}
		})
	if err != nil {
		return IdleWorkspaceLease{}, err
	}
	handedOn = true
	return operation, nil
}

func (i *IdleWorkspaceLease) Verify(ctx context.Context) error {
	snapshot, err := i.lease.ConnectionMut().Sync(ctx)
	if err != nil {
		return err
	}
	if err := validateCheckpointBarrierSnapshot(&snapshot, i.commandID, &i.readyCursor); err != nil {
		return err
	}
	// Commands may queue behind this barrier, but cannot begin until it
	// releases. Their arrival does not invalidate an in-progress write.
	idleContext := core.NewIdleContext(i.harness, core.WorkerReplacementOther).HoldingBarrier().ToleratingQueuedPrompts()
	if !snapshot.Operational.Get().IdleFor(&idleContext).IsIdle() {
		return core.RefusalPreconditionf("session is no longer idle for the file write")
	}
	return nil
}

func (i *IdleWorkspaceLease) Release(ctx context.Context) error {
	// Rust consumes the lease here: the worker permit goes with it, and a
	// failure drops the connection, which cancels the barrier.
	defer i.workerOwner.Release()
	_, err := withTimeout(ctx, 30*time.Second, "release file write barrier timed out",
		func(ctx context.Context) (struct{}, error) {
			commandID, err := core.NewCommandID("workspace-release")
			if err != nil {
				return struct{}{}, err
			}
			if _, err := i.lease.ConnectionMut().Submit(ctx, commandID, core.RelayCommandReleaseCheckpoint{BarrierCommandID: i.commandID}); err != nil {
				return struct{}{}, err
			}
			for {
				snapshot, err := i.lease.ConnectionMut().Sync(ctx)
				if err != nil {
					return struct{}{}, err
				}
				barrier := snapshot.Operational.Get().CheckpointBarrier
				if barrier == nil || *barrier != i.commandID {
					return struct{}{}, nil
				}
				if err := sleepWithContext(ctx, 25*time.Millisecond); err != nil {
					return struct{}{}, err
				}
			}
		})
	if err != nil {
		i.lease.Close()
		return err
	}
	i.lease.Release()
	return nil
}

func checkpointBarrierIsReady(snapshot *core.ManagedSessionSnapshot, commandID string) bool {
	return sessionruntime.CheckpointBarrierReadyOn(snapshot.Operational.Get(), commandID)
}
