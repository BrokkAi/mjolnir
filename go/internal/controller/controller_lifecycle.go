// Port of mj-controller/src/controller/lifecycle.rs.

// Session close, force-stop, and permanent-destruction transitions.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerreview"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type acceptedOrigins = map[string]core.AcceptedOrigin

type preflightCapture = struct {
	retry   CheckpointRetry
	V0      *core.MoveKeepSpec
	V1      *acceptedOrigins
	policy  *checkpointExportPolicy
	rawMove *core.RawMoveInspection
	worker  *PreparedWorker
}

// What destroying a session does with its managed worktree's git branch.
type BranchDisposition int

const (
	// Delete the branch with the rest of the session. Only for a branch
	// nobody has worked on, or when the user asks for it by name.
	BranchDispositionDelete BranchDisposition = iota
	// Leave the branch in the repository. The default for every destroy,
	// because the branch may hold work the user still wants.
	BranchDispositionKeep
	// Delete the branch only when every commit on it is reachable from some
	// other branch, local or remote-tracking, that is not a session branch.
	// Anything else keeps the branch, exactly as [`BranchDisposition::Keep`]
	// would. The archive job uses this so a branch whose work has landed
	// elsewhere does not pile up forever.
	BranchDispositionDeleteIfMerged
)

// What destroying a session does with its managed worktree's checkout.
type CheckoutDisposition int

const (
	// Remove the checkout whatever it holds. Every destroy a person asks for
	// takes this path, because the confirmation already covered the loss.
	CheckoutDispositionRemove CheckoutDisposition = iota
	// Leave the checkout, and its branch, in place when it has uncommitted
	// changes. Destruction Mjolnir decides on its own never discards work the
	// user has not seen.
	CheckoutDispositionKeepWhenDirty
)

// What a verified close does with the target the session was running in.
type SourceTargetDisposition int

const (
	// Verified checkpoint, sealed relay, then destroy the exact target.
	SourceTargetDispositionDestroy SourceTargetDisposition = iota
	// Verified checkpoint, sealed relay; keep the target and its worker
	// daemon alive for an in-place harness replacement.
	SourceTargetDispositionRetainForInPlaceSwap
)

// Work a close runs once the session is about to close: its checkpoint is
// verified and recorded, and its relay is not sealed yet. This is the
// close's point of no return. A daemon suspend commits its lifecycle here,
// so a cancel that arrives later is refused, and stops the session's
// sub-agents, so a close that fails at its checkpoint leaves them running.
// An explicit child close whose barrier cannot settle runs this before
// stopping its worker for checkpoint-only recovery.
// When this fails, the close does not proceed: the session returns to its
// previous state with its relay unsealed.
type BeforeClose = func(ctx context.Context) error

//sumtype:decl
type finalCheckpointOutcome interface{ isFinalCheckpointOutcome() }

type finalCheckpointOutcomeCaptured struct {
	generation int64
}

type finalCheckpointOutcomeLegacySealed struct {
	value bool
}

func (finalCheckpointOutcomeCaptured) isFinalCheckpointOutcome()     {}
func (finalCheckpointOutcomeLegacySealed) isFinalCheckpointOutcome() {}

type checkpointWorkerUpgradeFailure struct{}

// Rust: `Display::fmt`.
func (c *checkpointWorkerUpgradeFailure) Error() string {
	return "checkpoint worker upgrade failed"
}

// checkpointWorkerUpgradeContext is `error.context(CheckpointWorkerUpgradeFailure)`:
// the marker over the failure, which stays on the chain.
type checkpointWorkerUpgradeContext struct {
	source error
}

func (c *checkpointWorkerUpgradeContext) Error() string {
	return (&checkpointWorkerUpgradeFailure{}).Error() + ": " + c.source.Error()
}

func (c *checkpointWorkerUpgradeContext) Unwrap() []error {
	return []error{&checkpointWorkerUpgradeFailure{}, c.source}
}

// CheckpointRetry records the choices available to the caller. A person's
// Suspend and a parent's Close both close a child for good, but only the
// person can choose to skip a checkpoint or keep just the conversation.
type CheckpointRetry int

const (
	// Shared stops and recovered requests can retry after repair.
	CheckpointRetryAfterRepair CheckpointRetry = iota
	// A person running Suspend can also pass --without-checkpoint.
	CheckpointRetryWithoutCheckpoint
)

func (retry CheckpointRetry) explicitSuspend() bool {
	return retry == CheckpointRetryWithoutCheckpoint
}

func isCheckpointWorkerRequest(ctx context.Context, sessionID string, err error) bool {
	w := CheckpointWorker(ctx, sessionID)
	return w != nil && w.Request != nil && errors.Is(err, w.Request)
}

func checkpointWorkerUpgradeError(errorArg error, checkpointing bool, retry CheckpointRetry) error {
	if !checkpointing {
		return errorArg
	}
	cause := &checkpointWorkerUpgradeContext{source: errorArg}
	switch retry {
	case CheckpointRetryWithoutCheckpoint:
		return core.RefusalPreconditionf(
			"Cannot save a checkpoint because the worker could not be upgraded for live sync. Resolve the worker upgrade failure, or pass --without-checkpoint to skip the checkpoint.",
		).Wrap(cause)
	case CheckpointRetryAfterRepair:
		return core.RefusalPreconditionf(
			"Cannot save a checkpoint because the worker could not be upgraded for live sync. Resolve the worker upgrade failure.",
		).Wrap(cause)
	}
	panic(fmt.Sprintf("unclassified checkpoint retry %d", retry))
}

// hasLifecycleFailureReason is Rust's
// `error.downcast_ref::<LifecycleFailureReason>() == Some(&reason)`.
func hasLifecycleFailureReason(errorArg error, reason sessiontypes.LifecycleFailureReason) bool {
	var found sessiontypes.LifecycleFailureReason
	return errors.As(errorArg, &found) && found == reason
}

// The first result is the failure to continue with and the third is the
// failure of the classification itself; exactly one of them is set.
func classifyPostStopError(errorArg error, shutdownOrCancelled bool, moveUnrequested bool, probe func() (core.WorkerRunMode, bool, error)) (error, core.PostStopErrorDecision, error) {
	pending := hasLifecycleFailureReason(errorArg, sessiontypes.LifecycleFailureReasonSuspendPending)
	var upgradeMarker *checkpointWorkerUpgradeFailure
	upgrade := errors.As(errorArg, &upgradeMarker)
	deferred := CheckpointWasDeferred(errorArg)
	if core.PostStopError(
		shutdownOrCancelled,
		pending,
		upgrade,
		deferred,
		moveUnrequested,
		core.PostStopWorkerModeUnchecked,
	) == core.PostStopErrorDecisionReturnError {
		return nil, 0, errorArg
	}
	var mode core.PostStopWorkerMode
	var probeError error
	worker, present, err := probe()
	switch {
	case err != nil:
		mode, probeError = core.PostStopWorkerModeProbeFailed, err
	case !present:
		mode = core.PostStopWorkerModeAbsent
	case worker == core.WorkerRunModeCheckpointOnly:
		mode = core.PostStopWorkerModeCheckpointOnly
	default:
		mode = core.PostStopWorkerModeHarness
	}
	decision := core.PostStopError(
		shutdownOrCancelled,
		pending,
		upgrade,
		deferred,
		moveUnrequested,
		mode,
	)
	if decision == core.PostStopErrorDecisionProbeFailed {
		return nil, 0, fmt.Errorf("could not establish worker liveness after the session failed to stop: %s: %w", alternateErrorText(probeError), errorArg)
	}
	return errorArg, decision, nil
}

// The outermost close owns the slot, including any recovery after capture.
// FinalLiveSync takes the guard when queued and returns one on success.
type suspendCapture struct {
	retry          CheckpointRetry
	manager        *sessionruntime.SessionManagerControl
	selection      sessionruntime.FinalSyncSelection
	harnessFailure *core.WorkerHarnessStartupFailure
	relaySealed    bool
}

func (capture *suspendCapture) release() {
	capture.selection.Exclusion.Release()
}

func (capture *suspendCapture) hold(ctx context.Context, executor core.CommandExecutor, sessionID string) error {
	manager := capture.manager
	if manager == nil || capture.selection.Exclusion != nil {
		return nil
	}
	return suspendResumableWork(executor, "continue suspend capture after live sync", func() error {
		var err error
		capture.selection.Exclusion, err = holdLiveSyncForWorkerStop(ctx, executor, manager, sessionID)
		return err
	})
}

// Shutdown interrupts resumable work through the executor. Share that signal
// with the actor and the caller waiting to validate or receive its publication.
func (capture *suspendCapture) finalLiveSync(ctx context.Context, executor core.CommandExecutor, sessionID, operation string, repositories *[]core.SyncRepository, historyOnly bool) (sessionruntime.FinalSyncReceipt, error) {
	wait, finish := core.CommandExecutorCancellationContext(ctx, executor, "final live sync")
	receipt, err := capture.manager.FinalLiveSync(wait, sessionID, operation, repositories, historyOnly, &capture.selection)
	if err == nil {
		capture.selection.Exclusion = receipt.SyncExclusion
	}
	finish(&err)
	return receipt, err
}

var newHistoryOnlyPublishProbe = func(wait context.Context) core.CommandExecutor {
	return core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(wait)
}

// A legacy checkout probe can stall in path resolution before it starts
// Git. Only the reader's snapshots and its own cancellable Git executor
// may outlive the caller waiting to publish.
func (retry CheckpointRetry) validateHistoryOnlyBeforePublish(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) error {
	const purpose = "validate history-only checkout before publication"
	bounded, cancel := context.WithTimeout(ctx, checkpointBarrierTimeout)
	defer cancel()
	return core.RunWithCommandExecutorContext(bounded, executor, purpose, func(wait context.Context) error {
		record, settings := core.DeepClone(session), core.DeepClone(config)
		probe := newHistoryOnlyPublishProbe(wait)
		_, err := core.FileReadOffRuntime(wait, purpose, func() (struct{}, error) {
			return struct{}{}, retry.ValidateHistoryOnlySuspend(record, settings, probe)
		})
		return err
	})
}

// Take the relay out of its slot, leaving the slot empty (Rust's
// `Option::take`). The caller owns what it took.
func takeHeldRelay(held *controllerRelayLease) controllerRelayLease {
	relay := *held
	*held = nil
	return relay
}

// Rust: `drop(held_relay.take())`.
func dropHeldRelay(held *controllerRelayLease) {
	if relay := takeHeldRelay(held); relay != nil {
		dropSubagentCloseRelay(relay)
	}
}

// Move the reservation's lease out of it (Rust moves `reservation.lease`), so
// that dropping the reservation later closes nothing.
func takeReservationLease(reservation *SuspendRelayReservation) controllerRelayLease {
	if reservation == nil {
		return nil
	}
	lease := reservation.lease
	reservation.lease = nil
	return lease
}

// Rust's `Option<ControllerRelayLease>` slot held through a close: the lease
// is released with `controllerRelayLeaseRelease`, or dropped here.
func readCloseRecoveryRelay(ctx context.Context, manager *sessionruntime.SessionManagerControl, admission *core.SessionAdmission, sessionID string, phase *string) (controllerRelayLease, core.RelayExecutionState, error) {
	*phase = "wait for session actor"
	handle, err := manager.WaitForSession(ctx, sessionID, 5*time.Second)
	if err != nil {
		return nil, "", err
	}
	*phase = "lease worker connection"
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		return nil, "", err
	}
	var relay controllerRelayLease = controllerRelayLeaseManaged{handle: *handle, lease: lease}
	*phase = "read worker execution state"
	snapshot, err := controllerRelayLeaseConnectionMut(&relay).Sync(ctx)
	if err != nil {
		dropSubagentCloseRelay(relay)
		return nil, "", err
	}
	return relay, snapshot.Operational.Get().Execution, nil
}

func suspendReservationOn(relay controllerRelayLease) *SuspendRelayReservation {
	managed, ok := relay.(controllerRelayLeaseManaged)
	if !ok || managed.lease == nil || managed.lease.BarrierCommandID == "" {
		return nil
	}
	return &SuspendRelayReservation{lease: relay, barrierCommandID: managed.lease.BarrierCommandID}
}

// An idle Suspend's barrier belongs to the old worker. Retire it before
// staging an upgrade so the actor can use the connection during downloads.
// On failure the caller still owns the lease through stop classification.
func releaseForSuspendUpgrade(ctx context.Context, held *controllerRelayLease) error {
	relay := *held
	if relay == nil {
		return nil
	}
	if reservation := suspendReservationOn(relay); reservation != nil {
		_, closed, err := closeCheckpointBarrier(ctx, controllerRelayLeaseConnectionMut(&relay), &reservation.barrierCommandID)
		if err != nil || !closed {
			if err == nil {
				err = errors.New("worker did not release the checkpoint barrier before upgrade")
			}
			return err
		}
	}
	controllerRelayLeaseRelease(takeHeldRelay(held))
	return nil
}

func deferBusySuspend(err error) error {
	if refusal, busy := core.RefusalOf(err); busy {
		deferred := CheckpointDeferredHarnessBusy()
		return refusal.Wrap(&deferred)
	}
	return err
}

// The result is the legacy sealed close's outcome when the close was already
// sealed (second result true), and `Ok(None)` otherwise.
func (c *Controller) prepareCheckpointStop(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, originDelta *originDeltaSuspend, previous *core.SessionRecord, heldRelay *controllerRelayLease, hasBeforeClose bool, capture *suspendCapture, owningSuspend, interrupt bool, settlement SuspendSettlement, mirrorSuspend bool, idleMove core.MovePurpose) (bool, bool, error) {
	manager := capture.manager
	userCancelled := func() bool {
		return executor.CancellationRequested() && !executor.ShutdownInterrupted()
	}
	cleanup := core.NewShutdownOnly(executor)
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		panic("closing session disappeared")
	}
	// Persist the close intent before beginning its checkpoint. A process
	// exit anywhere below must leave enough state for the next controller
	// to retry the close, even when no checkpoint has been installed yet.
	applyCloseCheckpointStarted(record, now())
	if err := c.persistSessionTransitionOrRestore(
		sessionID,
		previous,
		"persist closing state before checkpointing the session",
	); err != nil {
		return false, false, err
	}

	recordCancellation := func(attempt *originDeltaSuspend) error {
		if !owningSuspend || !userCancelled() {
			return nil
		}
		return attempt.recordRollback(errors.New(attempt.cancellationReason()))
	}
	liveWorkerMode := func(attempt *originDeltaSuspend) (core.WorkerRunMode, bool, error) {
		if userCancelled() {
			return attempt.liveWorkerMode(cleanup)
		}
		return attempt.liveWorkerMode(executor)
	}

	restart := func(reason error) error {
		if err := originDelta.recordCaptureRollback(executor, reason); err != nil {
			return err
		}
		dropHeldRelay(heldRelay)
		return c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, originDelta, previous, reason)
	}
	if attempt := originDelta; attempt != nil {
		if attempt.move == nil && previous.State == core.SessionStateClosing {
			if err := attempt.loadClosingCancellation(); err != nil {
				return false, false, err
			}
		}
		if err := attempt.promoteRestart(); err != nil {
			return false, false, err
		}
		if core.TestHooksEnabled() {
			if err := core.ReachTestHook("origin_delta_after_preflight"); err != nil {
				return false, false, err
			}
		}
		if attempt.requestRecorded() {
			// The original worker owns the accepted stop. Wait for its
			// identity directly, including recording cancellation.
			if err := attempt.waitForStop(ctx, executor); err != nil {
				return false, false, err
			}
		} else {
			if err := recordCancellation(attempt); err != nil {
				return false, false, err
			}
			if !owningSuspend && attempt.restart != nil {
				reason := *attempt.restart
				return false, false, restart(errors.New(reason))
			}
		}
		// A cancelled Suspend still has to settle its accepted stop.
		// Only resume the wait if this daemon was readmitted.
		wait := executor
		if attempt.restart != nil {
			wait = cleanup
		}
		err := capture.hold(ctx, wait, sessionID)
		if err != nil && !errors.Is(err, core.ErrOperationCancelled) {
			return false, false, err
		}
		if recordErr := recordCancellation(attempt); recordErr != nil {
			return false, false, recordErr
		}
		if err != nil {
			if attempt.restart == nil || executor.ShutdownInterrupted() {
				return false, false, err
			}
			if err := capture.hold(ctx, cleanup, sessionID); err != nil {
				return false, false, err
			}
		}
		// A refused idle cut must leave borrowers running. The live parent
		// drains only its own processes when it has borrowers. Once it has
		// stopped, the scoped checkpoint worker can check the whole tree.
		idleSuspend := owningSuspend && !interrupt
		checkedStop := idleSuspend || idleMove != ""
		manageBorrowers := hasBeforeClose || idleMove != ""
		stopBorrowers := func() error {
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			children := executor.StopBorrowedWorkersBeforeQuiesce(ctx)
			if err := executor.EndResumableWork("continue managed clone quiescence"); err != nil {
				return err
			}
			if children == nil {
				return nil
			}
			if checkedStop || attempt.alreadyQuiescent() {
				return restart(children)
			}
			if err := attempt.recordCaptureRollback(executor, children); err != nil {
				return err
			}
			record := c.State.Sessions.GetMut(sessionID)
			worker, _ := heldRelayWorker(heldRelay)
			applyCloseCheckpointFailure(record, previous, children, now(), capture.harnessFailure, worker)
			return c.persistFailedCheckpointStateOrRestore(sessionID, previous, children)
		}
		if !attempt.requestRecorded() && attempt.restart == nil {
			if manageBorrowers && !checkedStop {
				if err := stopBorrowers(); err != nil {
					return false, false, err
				}
			}
			liveStop := func() error {
				if attempt.alreadyQuiescent() {
					return nil
				}
				if core.TestHooksEnabled() {
					if err := core.ReachTestHook("origin_delta_before_live_stop"); err != nil {
						return err
					}
				}
				// The live/dead decision is taken once, here, and everything
				// after it depends on that answer. A worker found dead goes to
				// the dead-worker capture, whose holder check runs before any
				// upgrade; it is never upgraded.
				mode, present, err := attempt.liveWorkerMode(executor)
				if err != nil {
					return err
				}
				if !present || mode != core.WorkerRunModeHarness {
					return nil
				}
				// Handoff restores consent, but a reservation cannot survive
				// loss of the old daemon connection or worker replacement.
				stopped := func() error {
					if (idleSuspend || attempt.skipCheckoutHolders) && manager == nil {
						return errors.New("stopping the session requires a session manager to verify worker protocol")
					}
					requiredProtocol, hasRequired := core.SourceCutMachineRequiredProtocol(idleMove, mirrorSuspend, idleSuspend, attempt.skipCheckoutHolders)
					capable, err := attempt.workerCapable(executor)
					if err != nil {
						return err
					}
					needsUpgrade := !capable
					if hasRequired && !needsUpgrade && manager != nil {
						if *heldRelay == nil {
							handle, err := manager.WaitForSession(ctx, sessionID, 5*time.Second)
							if err != nil {
								return err
							}
							lease, err := handle.LeaseConnection(ctx, admission)
							if err != nil {
								return err
							}
							*heldRelay = controllerRelayLeaseManaged{handle: *handle, lease: lease}
						}
						needsUpgrade = controllerRelayLeaseConnectionMut(heldRelay).ProtocolVersion() < requiredProtocol
					}
					if needsUpgrade {
						if err := releaseForSuspendUpgrade(ctx, heldRelay); err != nil {
							return err
						}
						upgrade := func() error {
							if manager == nil {
								return errors.New("older worker cannot be upgraded for an origin-delta checkpoint without a session manager")
							}
							pending, err := store.LoadWorkerRestart(sessionID)
							if err != nil {
								return err
							}
							if pending != nil && reflect.DeepEqual(c.State.Sessions.Index(sessionID).Target, pending.Target) {
								// Reattach a live replacement without starting a harness
								// if it has exited since the liveness observation.
								relay, err := attempt.startWorker(
									ctx, c, admission, sessionID, executor, manager,
									core.WorkerRunModeHarness, true, false,
								)(ctx)
								if err != nil {
									return err
								}
								capable, err := attempt.workerCapable(executor)
								if err != nil {
									*heldRelay = relay
									return err
								}
								needsUpgrade = !capable
								if hasRequired && controllerRelayLeaseConnectionMut(&relay).ProtocolVersion() < requiredProtocol {
									needsUpgrade = true
								}
								controllerRelayLeaseRelease(relay)
							}
							if needsUpgrade {
								if err := c.upgradeSessionWorkerForSuspend(ctx, admission, sessionID, executor, manager, capture.selection.Exclusion, !checkedStop, func() {})(ctx); err != nil {
									return err
								}
								capable, err := attempt.workerCapable(executor)
								if err != nil {
									return err
								}
								if !capable {
									return errors.New("upgraded worker did not advertise origin-delta checkpoint capability")
								}
							}
							return nil
						}()
						if upgrade != nil {
							if isCheckpointWorkerRequest(ctx, sessionID, upgrade) || CheckpointWasDeferred(upgrade) {
								return upgrade
							}
							return checkpointWorkerUpgradeError(upgrade, mirrorSuspend, capture.retry)
						}
					}
					reservation := suspendReservationOn(*heldRelay)
					if idleSuspend && reservation == nil {
						// Return a plain protocol probe lease before asking the
						// actor for atomic admission on the current worker.
						if probe := takeHeldRelay(heldRelay); probe != nil {
							controllerRelayLeaseRelease(probe)
						}
						renewed, err := ReserveSuspendIdle(ctx, admission, manager, sessionID, false)
						if err != nil {
							return deferBusySuspend(err)
						}
						reservation = &renewed
						*heldRelay = renewed.lease
					}
					// Move already holds the source lease. Keep it through stop.
					if *heldRelay == nil && manager != nil {
						handle, err := manager.WaitForSession(ctx, sessionID, 5*time.Second)
						if err != nil {
							return err
						}
						lease, err := handle.LeaseConnection(ctx, admission)
						if err != nil {
							return err
						}
						*heldRelay = controllerRelayLeaseManaged{handle: *handle, lease: lease}
					}
					if hasRequired && *heldRelay != nil &&
						controllerRelayLeaseConnectionMut(heldRelay).ProtocolVersion() < requiredProtocol {
						message := "upgraded worker does not support final live sync"
						if requiredProtocol == core.RelayIdleMoveProtocol || requiredProtocol == core.RelayLoginRecoveryMoveProtocol {
							message = "upgraded worker does not support the final Move activity check"
						} else if requiredProtocol == core.RelaySkipCheckoutHoldersProtocol {
							message = "upgraded worker does not support the required stop protocol"
						} else if requiredProtocol == core.RelayCutCheckedQuiesceProtocol {
							message = "upgraded worker does not support cut-checked quiescence"
						}
						return checkpointWorkerUpgradeError(errors.New(message), mirrorSuspend, capture.retry)
					}
					if checkedStop {
						if *heldRelay == nil {
							return errors.New("cut-checked quiescence requires a relay")
						}
						request := core.RelayRequestRequestQuiesce{IdleSuspend: idleSuspend, IdleFor: idleMove}
						if idleSuspend {
							// The actor waited for this exact barrier before
							// handing over the lease. The worker checks it again
							// while closing admission to new work.
							state := controllerRelayLeaseConnectionMut(heldRelay).Operational.Get()
							if !sessionruntime.CheckpointBarrierReadyOn(state, reservation.barrierCommandID) {
								return core.RefusalPreconditionf("the idle session reservation is no longer held")
							}
							request.BarrierCommandID = reservation.barrierCommandID
							request.Expected = *state.CheckpointReady
						} else {
							snapshot, barrierCommandID, err := beginMoveBarrier(
								ctx, admission, heldRelay, sessionID, previous.HarnessKind, idleMove,
							)
							if err != nil {
								return err
							}
							request.BarrierCommandID = barrierCommandID
							request.Expected = core.RelayCursor{
								Ordinal: snapshot.Operational.Get().LatestOrdinal,
								Digest:  snapshot.Operational.Get().LatestDigest,
							}
						}
						if err := attempt.requestCutCheckedStop(ctx, admission, heldRelay, request, executor); err != nil {
							return err
						}
					} else {
						if *heldRelay != nil {
							snapshot, err := controllerRelayLeaseSyncSnapshot(ctx, heldRelay)
							if err != nil {
								return err
							}
							if snapshot.Operational.Get().Execution == core.RelayExecutionStateRunning {
								commandID, err := core.NewCommandID("suspend-interrupt")
								if err != nil {
									return err
								}
								if _, err := controllerRelayLeaseSubmit(ctx, heldRelay, commandID, core.RelayCommandCancelTurn{}); err != nil {
									return err
								}
							}
						}
						if err := attempt.requestStop(executor); err != nil {
							return err
						}
					}
					return attempt.waitForStop(ctx, executor)
				}()
				if stopped == nil || isCheckpointWorkerRequest(ctx, sessionID, stopped) || !executor.HoldsUpgradeAdmission() {
					return stopped
				}
				classified, decision, classifyErr := classifyPostStopError(
					stopped,
					executor.ShutdownInterrupted() || (owningSuspend && userCancelled()),
					idleMove != "" && !attempt.requestRecorded(),
					func() (core.WorkerRunMode, bool, error) { return liveWorkerMode(attempt) },
				)
				if classifyErr != nil {
					// A failed probe cannot undo a definite idle refusal.
					if CheckpointWasDeferred(stopped) {
						if err := attempt.recordCaptureRollback(executor, stopped); err != nil {
							return err
						}
					}
					return classifyErr
				}
				switch decision {
				case core.PostStopErrorDecisionRestartRefusedOriginDelta:
					return c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, classified)
				case core.PostStopErrorDecisionAlreadyStopped:
					return nil
				case core.PostStopErrorDecisionClearAndRollbackDeferred, core.PostStopErrorDecisionClearAndFailCheckpoint:
					if err := attempt.recordCaptureRollback(executor, classified); err != nil {
						return err
					}
					var cleared error
					if userCancelled() {
						cleared = attempt.clearAfterRestart(cleanup)
					} else {
						cleared = attempt.clearAfterRestart(executor)
					}
					if cleared != nil {
						slog.Warn("could not clear an unstarted suspend", "session_id", sessionID, "cleanup", alternateErrorText(cleared))
					}
					if decision == core.PostStopErrorDecisionClearAndRollbackDeferred {
						// Close only our lease. A returned lease belongs to the actor.
						dropHeldRelay(heldRelay)
						return c.restoreLiveHarness(sessionID, previous, classified)
					}
					record := c.State.Sessions.GetMut(sessionID)
					applyCloseCheckpointFailure(record, previous, classified, now(), capture.harnessFailure, closeRollbackHarnessLive)
					return c.persistFailedCheckpointStateOrRestore(sessionID, previous, classified)
				case core.PostStopErrorDecisionReturnError, core.PostStopErrorDecisionProbeWorker, core.PostStopErrorDecisionProbeFailed:
					panic("classification resolved the stop error")
				}
				panic(fmt.Sprintf("unclassified post-stop error decision %v", decision))
			}()
			if liveStop != nil {
				if isCheckpointWorkerRequest(ctx, sessionID, liveStop) || !executor.HoldsUpgradeAdmission() || !owningSuspend || !userCancelled() {
					return false, false, liveStop
				}
				if err := recordCancellation(attempt); err != nil {
					return false, false, err
				}
				// A failed observation may leave the original worker
				// draining. Its next owner must reload REQUEST and wait.
				if hasLifecycleFailureReason(liveStop, sessiontypes.LifecycleFailureReasonSuspendPending) {
					return false, false, liveStop
				}
			}
		}
		if err := recordCancellation(attempt); err != nil {
			return false, false, err
		}
		reader := executor
		if userCancelled() {
			reader = cleanup
		}
		receipt, present, err := attempt.receipt(reader)
		if err != nil {
			return false, false, err
		}
		// If the previous archive might already have been sealed, only the
		// relay can decide whether a recorded rollback is still safe.
		var rollback error
		if attempt.restart != nil && (!owningSuspend || previous.Checkpoint == nil) {
			rollback = errors.New(*attempt.restart)
		} else if present && receipt.Error != nil {
			rollback = core.RefusalPrecondition(*receipt.Error)
		}
		if rollback != nil {
			return false, false, restart(rollback)
		}

		observeOriginal := false
		if attempt.restart != nil && !attempt.requestRecorded() && !attempt.alreadyQuiescent() {
			mode, present, err := liveWorkerMode(attempt)
			if err != nil {
				return false, false, err
			}
			observeOriginal = present && mode == core.WorkerRunModeHarness
		}
		// A recorded restart only needs to inspect the relay. An unsealed
		// parent keeps its borrowers. A sealed one already ran beforeClose.
		if manageBorrowers && checkedStop && attempt.restart == nil {
			if err := stopBorrowers(); err != nil {
				return false, false, err
			}
		}
		if !observeOriginal || *heldRelay == nil {
			dropHeldRelay(heldRelay)
			runMode := core.WorkerRunModeCheckpointOnly
			if observeOriginal {
				runMode = core.WorkerRunModeHarness
			}
			captureManager := manager
			if attempt.alreadyQuiescent() && !mirrorSuspend {
				captureManager = nil
			}
			// `start_worker` brackets its own admission yields, on either
			// executor; bracketing it here would readmit twice.
			var relay controllerRelayLease
			var startErr error
			if userCancelled() {
				relay, startErr = attempt.startWorker(ctx, c, admission, sessionID, cleanup, captureManager, runMode, observeOriginal, false)(ctx)
			} else {
				relay, startErr = attempt.startWorker(ctx, c, admission, sessionID, executor, captureManager, runMode, observeOriginal, false)(ctx)
			}
			if startErr != nil {
				var unsealed sessionruntime.UnsealedSuspendRefusal
				switch {
				case !executor.HoldsUpgradeAdmission() || executor.ShutdownInterrupted():
					return false, false, startErr
				case errors.As(startErr, &unsealed):
					return false, false, c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, attempt, previous, startErr)
				case attempt.alreadyQuiescent() && !userCancelled():
					return false, false, c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, attempt, previous, startErr)
				case owningSuspend:
					if userCancelled() {
						if err := recordCancellation(attempt); err != nil {
							return false, false, err
						}
					}
					return false, false, startErr
				}
				return false, false, withLifecycleFailureReason(startErr, sessiontypes.LifecycleFailureReasonSuspendPending)
			}
			*heldRelay = relay
		}
	}

	if attempt := originDelta; owningSuspend && attempt != nil && *heldRelay != nil {
		snapshot, snapshotErr := controllerRelayLeaseSyncSnapshot(ctx, heldRelay)
		if err := recordCancellation(attempt); err != nil {
			return false, false, err
		}
		if snapshotErr != nil {
			return false, false, snapshotErr
		}
		execution := snapshot.Operational.Get().Execution
		if execution == core.RelayExecutionStateClosing || execution == core.RelayExecutionStateClosed {
			capture.relaySealed = true
			if execution == core.RelayExecutionStateClosing {
				if err := waitForRelayClosed(ctx, controllerRelayLeaseConnectionMut(heldRelay)); err != nil {
					return false, false, err
				}
			}
			dropHeldRelay(heldRelay)
			deferred, err := c.finishObservedSealedSuspend(ctx, sessionID, previous.Checkpoint, executor, settlement)
			if err != nil {
				return false, false, err
			}
			return deferred, true, nil
		}
		if attempt.restart != nil {
			reason := *attempt.restart
			return false, false, restart(errors.New(reason))
		}
	}

	return false, false, nil
}

func (attempt *originDeltaSuspend) recordCaptureRollback(executor core.CommandExecutor, reason error) error {
	if executor.ShutdownInterrupted() || !executor.HoldsUpgradeAdmission() {
		return reason
	}
	if err := attempt.recordRollback(reason); err != nil {
		return fmt.Errorf("record capture rollback: %w: %w", err, reason)
	}
	return nil
}

func (c *Controller) rollbackFinalCapture(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, capture *suspendCapture, attempt *originDeltaSuspend, previous *core.SessionRecord, heldRelay *controllerRelayLease, errorArg error) error {
	if err := attempt.recordCaptureRollback(executor, errorArg); err != nil {
		return err
	}
	if relay := takeHeldRelay(heldRelay); relay != nil {
		if cancel := controllerRelayLeaseCancelAbandonedBarrier(ctx, &relay, admission); cancel != nil {
			slog.Warn("could not release final checkpoint barrier", "session_id", sessionID, "cancel", alternateErrorText(cancel))
		}
		dropSubagentCloseRelay(relay)
	}
	return c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, attempt, previous, errorArg)
}

func (c *Controller) restoreLiveHarness(sessionID string, previous *core.SessionRecord, errorArg error) error {
	current := *c.State.Sessions.Index(sessionID)
	record := c.State.Sessions.GetMut(sessionID)
	if WorkerRestartLeftNoWorkerMarks(errorArg) {
		applyCloseCheckpointFailure(record, previous, errorArg, now(), nil, closeRollbackWorkerUntouched)
	} else {
		restoreRollbackState(record, previous, closeRollbackHarnessLive)
		record.UpdatedAt = now()
	}
	if rollback := persistSessionRecordTransitionOrRestore(
		&c.State,
		sessionID,
		&current,
		"restore unsealed handoff",
		store.SaveCheckpointRollback,
	); rollback != nil {
		return fmt.Errorf("restore retained session: %s: %w", alternateErrorText(rollback), errorArg)
	}
	return errorArg
}

// finalCheckpointWorkerProtocol is the oldest worker protocol the final
// checkpoint accepts. Managed linked-worktree capture needs 106. An
// environment-owning sub-agent needs 114 as well (#1873): a worker kept
// across a daemon upgrade at 106-113 still answers every repository
// borrowed from the managed-subagent launch marker, so replacing it
// here, before the final sync, is what keeps a valid close from rolling
// back after quiescence. Top-level sessions and borrowing sub-agents
// keep the older requirement: their pre-114 workers already capture, or
// borrow, correctly, so they are not sent through an extra restart.
//
// While a Git operation is in progress, a worker before 131 leaves the
// uncommitted changes to tracked files out of the capture (#2505). Before 133, it
// also misses edits set aside by a squash merge (#2695). The stop
// always ends a live worker and starts a checkpoint-only one from the current
// build, so only one that an earlier daemon started can be that old here.
func (c *Controller) finalCheckpointWorkerProtocol(sessionID string, repositories *[]core.SyncRepository, historyOnly, operationInProgress bool) uint32 {
	if historyOnly || repositories != nil && !slices.ContainsFunc(*repositories, func(repository core.SyncRepository) bool { return !repository.Borrowed }) {
		return core.RelayManagedWorktreeSyncProtocol
	}
	if operationInProgress {
		return core.RelayMergeAutostashProtocol
	}
	if !c.State.Subagents.ContainsKey(sessionID) {
		return core.RelayManagedWorktreeSyncProtocol
	}
	if owns, known := c.State.OwnsEnvironment(sessionID); !known || !owns {
		return core.RelayManagedWorktreeSyncProtocol
	}
	return core.RelaySyncRepositoryBorrowedProtocol
}

// Hand back admission during target I/O. Handoff takes precedence over
// the result so a departing daemon cannot commit a lifecycle transition.
func suspendResumableWork(executor core.CommandExecutor, label string, work func() error) error {
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	err := work()
	if readmit := executor.EndResumableWork(label); readmit != nil {
		return readmit
	}
	return err
}

// labelAcceptedOrigins gives each live repository the origin its acceptance
// recorded.
func labelAcceptedOrigins(live []core.SyncRepository, accepted map[string]core.AcceptedOrigin) error {
	for index := range live {
		origin, ok := accepted[live[index].ID]
		if !ok {
			return errors.New("accepted origin is missing for a checkpoint repository")
		}
		live[index].AcceptedOrigin = origin
	}
	return nil
}

func (c *Controller) takeFinalCheckpoint(ctx context.Context, admission *core.SessionAdmission, sessionID string, operation string, repositories *[]core.SyncRepository, historyOnly bool, consent *core.SuspendConsent, moveKeep *core.MoveKeepSpec, acceptedOrigins map[string]core.AcceptedOrigin, executor core.CommandExecutor, originDelta *originDeltaSuspend, previous *core.SessionRecord, heldRelay *controllerRelayLease, beforeClose BeforeClose, capture *suspendCapture, owningSuspend bool, settlement SuspendSettlement, idleMove core.MovePurpose) (finalCheckpointOutcome, error) {
	manager := capture.manager
	move := operation == "move"
	legacy, sealed, err := c.prepareCheckpointStop(
		ctx,
		admission,
		sessionID,
		executor,
		originDelta,
		previous,
		heldRelay,
		beforeClose != nil,
		capture,
		owningSuspend,
		consent.Interrupt,
		settlement,
		true,
		idleMove,
	)
	if err != nil {
		return nil, err
	}
	if sealed {
		return finalCheckpointOutcomeLegacySealed{value: legacy}, nil
	}
	attempt := originDelta
	if attempt == nil {
		return nil, errors.New("final sync requires quiescence")
	}
	if manager == nil {
		err := errors.New("final sync requires a session manager")
		return nil, withLifecycleFailureReason(
			c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err),
			sessiontypes.LifecycleFailureReasonCheckpoint,
		)
	}
	// Select the capture only after writers have drained. The target,
	// local mirror and any recorded source can all block.
	var missing *missingDirectory
	var operationInProgress bool
	selection := &capture.selection
	// The origins a passing preflight observed for repositories labelled
	// without recorded origins.
	var unrecorded map[string]core.AcceptedOrigin
	var observed map[string]core.AcceptedOrigin

	err = suspendResumableWork(executor, "prepare final suspend sync", func() error {
		if historyOnly {
			return nil
		}
		if owningSuspend {
			missing = c.missingCheckout(sessionID, executor)
			if refusal := c.suspendCheckoutRefusal(sessionID, missing, capture.retry, true); refusal != nil {
				return *refusal
			}
		}
		var policy checkpointExportPolicy
		if missing == nil {
			policy, err = c.exportPolicyWithDirectory(sessionID, executor)
			if err != nil {
				return err
			}
			preflight, err := c.checkPreflightForPolicy(sessionID, consent, preflightCapture{retry: capture.retry, V0: moveKeep, V1: &acceptedOrigins, policy: &policy}, executor)
			if err != nil {
				return err
			}
			operationInProgress = len(preflight.Operations) > 0
			observed = preflight.AcceptedOrigins
		}
		if repositories != nil {
			return nil
		}
		live, err := c.LiveSyncRepositories(sessionID, executor)
		if err != nil {
			return err
		}
		repositories = &live
		if missing != nil {
			selection.Prior, err = c.loadSuspendPriorGit(sessionID, missing, live, capture.retry, executor)
			if err == nil && selection.Prior == nil {
				if err := capture.retry.ValidateHistoryOnlySuspend(previous, &c.Config, nil); err != nil {
					if errors.Is(err, errHistoryOnlyOrigin) {
						return missing.rawOriginRefusal(sessionID, capture.retry).Wrap(errHistoryOnlyOrigin)
					}
					return err
				}
				historyOnly = true
				live = nil
			}
			return err
		}
		if len(acceptedOrigins) != 0 {
			return labelAcceptedOrigins(live, acceptedOrigins)
		}
		specs, err := c.suspendRepositorySpecs(sessionID, policy)
		if err != nil {
			return err
		}
		for index := range live {
			repository := &live[index]
			position := slices.IndexFunc(specs, func(spec core.WorkerPreflightRepo) bool { return spec.ID == repository.ID })
			if position < 0 {
				return errors.New("checkpoint repository is missing from the legacy inventory")
			}
			if specs[position].Raw || specs[position].ExcludeCommits != nil {
				repository.AcceptedOrigin = core.AcceptedOrigin{Kind: core.AcceptedOriginKindNotAccepted}
			} else {
				repository.AcceptedOrigin = core.AcceptedOrigin{Kind: core.AcceptedOriginKindPresentURLUnknown}
			}
		}
		unrecorded = observed
		return nil
	})
	// A Suspend accepted without origins (a history-only acceptance a full
	// Suspend retried, or an older intent) records the origins this passing
	// preflight observed, so the capture uses them, not the legacy labels.
	// The first origins recorded stay. The write waits for readmission.
	if err == nil && !move && len(unrecorded) != 0 {
		var recorded map[string]core.AcceptedOrigin
		recorded, err = store.RecordClosingAcceptedOriginsIfUnset(sessionID, unrecorded)
		if err == nil && len(recorded) != 0 {
			err = labelAcceptedOrigins(*repositories, recorded)
		}
	}
	if err != nil {
		return nil, c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err)
	}
	// A standalone capture relay was not registered with the actor and
	// therefore cannot serve its final sync.
	if _, standalone := (*heldRelay).(controllerRelayLeaseStandalone); standalone {
		err := errors.New("checkpoint worker could not be registered with its session actor")
		return nil, withLifecycleFailureReason(
			c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err),
			sessiontypes.LifecycleFailureReasonCheckpoint,
		)
	}
	// Recovery may reattach an older checkpoint-only worker. Replace it
	// with the current build before asking the actor for its final sync.
	requiredProtocol := c.finalCheckpointWorkerProtocol(sessionID, repositories, historyOnly, operationInProgress)
	if *heldRelay != nil && controllerRelayLeaseConnectionMut(heldRelay).ProtocolVersion() < requiredProtocol {
		if relay := takeHeldRelay(heldRelay); relay != nil {
			controllerRelayLeaseRelease(relay)
		}
		relay, err := attempt.startWorker(
			ctx,
			c,
			admission,
			sessionID,
			executor,
			manager,
			core.WorkerRunModeCheckpointOnly,
			false,
			true,
		)(ctx)
		if err != nil {
			err = checkpointWorkerUpgradeError(err, true, capture.retry)
			return nil, withLifecycleFailureReason(
				c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err),
				sessiontypes.LifecycleFailureReasonCheckpoint,
			)
		}
		*heldRelay = relay
		if controllerRelayLeaseConnectionMut(heldRelay).ProtocolVersion() < requiredProtocol {
			err := checkpointWorkerUpgradeError(errors.New("upgraded worker does not support final live sync"), true, capture.retry)
			return nil, withLifecycleFailureReason(
				c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err),
				sessiontypes.LifecycleFailureReasonCheckpoint,
			)
		}
	}
	if missing != nil {
		// The notice is stored for every client, so it names no path; this
		// line keeps it in the daemon log.
		slog.Info("saving a session whose working directory is missing", "session_id", sessionID, "path", missing.path, "ssh_host", missing.sshHost)
		words := l10n.Msg("This session's working directory no longer exists, so Mjolnir is saving the conversation without it.")
		if prior := selection.Prior; prior != nil {
			if prior.Oldest.IsZero() {
				words = l10n.Msg("This session's working directory no longer exists, so Mjolnir is saving the conversation and the Git changes from an earlier checkpoint.")
			} else {
				words = l10n.Msg("This session's working directory no longer exists, so Mjolnir is saving the conversation and the Git changes captured at %s.", core.FormatChronoRFC3339(prior.Oldest))
			}
			words = l10n.Msg("%s %s", words, attachedGitGuidance(sessionID))
		}
		if err := suspendResumableWork(executor, "record missing checkout notice", func() error {
			_, err := controllerRelayLeaseSubmit(ctx, heldRelay, attempt.operation+"-missing-checkout", core.RecordNoticeOf(words))
			return err
		}); err != nil {
			return nil, c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err)
		}
		executor.NotifyNotice(words)
	}
	// The actor needs its relay connection to project through the final frontier.
	if relay := takeHeldRelay(heldRelay); relay != nil {
		controllerRelayLeaseRelease(relay)
	}
	if err := executor.BeginResumableWork(); err != nil {
		return nil, c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, err)
	}
	if historyOnly {
		// A legacy folder may become a checkout during transfer. Reject the
		// new copy before publication replaces the last mirror containing Git.
		selection.ValidateBeforePublish = func() error {
			err := capture.retry.validateHistoryOnlyBeforePublish(ctx, c.State.Sessions.Index(sessionID), &c.Config, executor)
			if executor.ShutdownInterrupted() {
				return core.OperationCancelled("final sync interrupted by daemon shutdown")
			}
			return err
		}
	}
	receipt, failure := capture.finalLiveSync(ctx, executor, sessionID, operation, repositories, historyOnly)
	if _, refused := core.RefusalOf(failure); failure != nil && !refused {
		failure = fmt.Errorf("final live sync failed: %w", failure)
	}
	if err := executor.EndResumableWork("record final suspend sync"); err != nil {
		return nil, err
	}
	checkpointFailure := true
	hasReceipt := failure == nil
	effect := core.SourceCutMachineAfter(core.SourceCutMachineStageCapture, hasReceipt)
	pendingBeforeClose := beforeClose
seal:
	for {
		switch effect {
		case core.SourceCutMachineEffectPin:
			if !hasReceipt {
				return nil, errors.New("final sync receipt is missing")
			}
			if err := store.RecordSuspendGeneration(sessionID, receipt.Generation, historyOnly); err != nil {
				failure = err
				effect = core.SourceCutMachineAfter(core.SourceCutMachineStagePin, false)
			} else {
				effect = core.SourceCutMachineAfter(core.SourceCutMachineStagePin, true)
			}
		case core.SourceCutMachineEffectVerify:
			if !hasReceipt {
				return nil, errors.New("final sync receipt is missing")
			}
			if _, err := c.verifySuspendGeneration(sessionID, receipt.Generation, executor); err != nil {
				failure = err
				effect = core.SourceCutMachineAfter(core.SourceCutMachineStageVerify, false)
			} else {
				if err := core.ReachTestHook("live_suspend_published_intent"); err != nil {
					return nil, err
				}
				if err := core.ReachTestHook("live_suspend_cancel_after_publication"); err != nil {
					return nil, err
				}
				effect = core.SourceCutMachineAfter(core.SourceCutMachineStageVerify, true)
			}
		case core.SourceCutMachineEffectStopChildren:
			var result error
			if pendingBeforeClose != nil {
				run := pendingBeforeClose
				pendingBeforeClose = nil
				result = run(ctx)
			}
			if result != nil {
				failure = result
				checkpointFailure = false
				effect = core.SourceCutMachineAfter(core.SourceCutMachineStageChildren, false)
			} else {
				effect = core.SourceCutMachineAfter(core.SourceCutMachineStageChildren, true)
			}
		case core.SourceCutMachineEffectSeal:
			break seal
		case core.SourceCutMachineEffectRollback:
			if failure == nil {
				return nil, errors.New("source-cut rollback has no failure")
			}
			rolledBack := c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, attempt, previous, heldRelay, failure)
			if checkpointFailure {
				rolledBack = withLifecycleFailureReason(rolledBack, sessiontypes.LifecycleFailureReasonCheckpoint)
			}
			return nil, rolledBack
		}
	}
	if !hasReceipt {
		return nil, errors.New("final sync receipt is missing")
	}
	capture.relaySealed = true
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return nil, err
	}
	stopped := workerstaging.StopWorker(owner, executor, &backend, root)
	if err := executor.EndResumableWork("record final suspend worker stop"); err != nil {
		return nil, err
	}
	if stopped != nil {
		if err := c.recordInterruptedClose(sessionID, stopped); err != nil {
			return nil, err
		}
		return nil, withLifecycleFailureReason(stopped, sessiontypes.LifecycleFailureReasonSuspendPending)
	}
	if err := core.ReachTestHook("live_suspend_worker_stopped"); err != nil {
		return nil, err
	}
	return finalCheckpointOutcomeCaptured{generation: receipt.Generation}, nil
}

// Whether an interrupted suspend of this session is an accepted
// origin-delta suspend. Its worker owns the durable stop request, and the
// wait for its processes can last indefinitely, so startup recovery of
// it must not hold daemon handoff admission.
func (c *Controller) SuspendWaitIsWorkerOwned(sessionID string) bool {
	backend, _, err := c.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return false
	}
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		attempt, err := originDeltaSuspendLoad(c, sessionID, core.ProcessExecutor{})
		return err == nil && attempt.accepted()
	}
	// Remote and container suspend waits are resumable from durable
	// Closing state and must never block daemon startup or hold handoff
	// admission on synchronous SSH/container I/O.
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return false
	}
	switch checkout := checkout.(type) {
	case core.CheckoutManagedWorktree:
		return checkout.Worktree.UsesOriginDeltaSuspend()
	case core.CheckoutManagedWorkspace, core.CheckoutAttached:
		owns, known := c.State.OwnsEnvironment(sessionID)
		return known && owns
	default:
	}
	return false
}

func (c *Controller) explicitSuspendExportPolicyWithExecutor(sessionID string, executor core.CommandExecutor) (checkpointExportPolicy, error) {
	policy, _, err := c.suspendExportPolicy(sessionID, executor)
	return policy, err
}

func (c *Controller) suspendExportPolicy(sessionID string, executor core.CommandExecutor) (checkpointExportPolicy, *missingDirectory, error) {
	if missing := c.missingCheckout(sessionID, executor); missing != nil {
		return checkpointExportPolicyMissingCheckout, missing, nil
	}
	policy, err := c.exportPolicyWithDirectory(sessionID, executor)
	return policy, nil, err
}

func (c *Controller) exportPolicyWithDirectory(sessionID string, executor core.CommandExecutor) (checkpointExportPolicy, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return 0, fmt.Errorf("unknown session %s", sessionID)
	}
	owns, known := c.State.OwnsEnvironment(sessionID)
	if !known {
		return 0, errors.New("session has no environment binding")
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return 0, err
	}
	if owns {
		_, cutoff, err := sessionHistoryCutoff(session)
		if err != nil {
			return 0, err
		}
		if cutoff {
			return checkpointExportPolicyOriginDeltaCutoff, nil
		}
	}
	originDelta := false
	switch checkout := checkout.(type) {
	case core.CheckoutManagedWorktree:
		if checkout.Worktree.UsesOriginDeltaSuspend() {
			originDelta, err = originDeltaSuspendApplies(c, sessionID, executor)
		}
	case core.CheckoutManagedWorkspace:
		if owns && session.Target != nil {
			originDelta, err = originDeltaSuspendApplies(c, sessionID, executor)
		}
	default:
	}
	if err != nil {
		return 0, err
	}
	if originDelta {
		return checkpointExportPolicyOriginDelta, nil
	}
	if _, attached := checkout.(core.CheckoutAttached); attached &&
		!(session.Project != nil && session.Project.PrimaryIsPlainDirectory()) {
		return checkpointExportPolicyOriginDeltaRaw, nil
	}
	return checkpointExportPolicyReuseUnchangedArchive, nil
}

// Rust: the `#[cfg(test)]` `explicit_suspend_export_policy`.
func (c *Controller) explicitSuspendExportPolicy(sessionID string) (checkpointExportPolicy, error) {
	return c.explicitSuspendExportPolicyWithExecutor(sessionID, core.ProcessExecutor{})
}

// Preflight and remediation must inspect the same repository set.
func (c *Controller) suspendRepositorySpecs(sessionID string, exportPolicy checkpointExportPolicy) ([]core.WorkerPreflightRepo, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("unknown session")
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	var repoSpecs []core.WorkerPreflightRepo
	switch exportPolicy {
	case checkpointExportPolicyOriginDelta:
		switch checkout := checkout.(type) {
		case core.CheckoutManagedWorktree:
			keepDir := checkpoint.CheckoutKeepDir(checkout.Worktree.WorktreeRoot)
			repo := core.WorkerPreflightRepo{
				AcceptedOriginOverride: false,
				ID:                     HostCheckoutRepository,
				Path:                   checkout.Worktree.WorktreeRoot,
				Raw:                    false,
				ExcludeCommits:         nil,
				KeepDir:                &keepDir,
			}
			if override, ok := managedOriginOverride(checkout.Worktree); ok {
				repo.OriginOverride = &override
			}
			repoSpecs = []core.WorkerPreflightRepo{repo}
		case core.CheckoutManagedWorkspace:
			bundle := session.ProjectBundle(&c.Config)
			if bundle == nil {
				return nil, core.RefusalPreconditionf("This session's project bundle %s is missing. Restore its original definition in `config.toml` and try again.", core.RustDebugString(session.BundleID))
			}
			backend, _, err := c.workerPlacement(context.Background(), sessionID)
			if err != nil {
				return nil, err
			}
			workspaceRoot := targets.WorkspaceRoot(&backend, session.ContainerWorkspace, session.ID)
			for _, repository := range bundle.Repositories {
				path := core.Join(workspaceRoot, repository.Destination)
				keepDir := checkpoint.CheckoutKeepDir(path)
				repoSpecs = append(repoSpecs, core.WorkerPreflightRepo{
					AcceptedOriginOverride: false,
					ID:                     repository.ID,
					KeepDir:                &keepDir,
					Path:                   path,
					Raw:                    false,
					ExcludeCommits:         nil,
					OriginOverride:         nil,
				})
			}
		default:
		}
	case checkpointExportPolicyOriginDeltaCutoff:
		cutoff, hasCutoff, err := sessionHistoryCutoff(session)
		if err != nil {
			return nil, err
		}
		excludeCommits := []string{}
		if hasCutoff {
			excludeCommits = cutoff.Commits()
		}
		cutoffRepo := func(id string, path string, exclude []string) core.WorkerPreflightRepo {
			keepDir := checkpoint.CheckoutKeepDir(path)
			return core.WorkerPreflightRepo{
				AcceptedOriginOverride: false,
				ID:                     id,
				KeepDir:                &keepDir,
				Path:                   path,
				Raw:                    false,
				ExcludeCommits:         &exclude,
				OriginOverride:         nil,
			}
		}
		switch checkout := checkout.(type) {
		case core.CheckoutManagedWorktree:
			repoSpecs = []core.WorkerPreflightRepo{cutoffRepo(HostCheckoutRepository, checkout.Worktree.WorktreeRoot, excludeCommits)}
		case core.CheckoutAttached:
			repoSpecs = []core.WorkerPreflightRepo{cutoffRepo(HostCheckoutRepository, checkout.Path, excludeCommits)}
		case core.CheckoutManagedWorkspace:
			if bundle := session.ProjectBundle(&c.Config); bundle != nil {
				backend, _, err := c.workerPlacement(context.Background(), sessionID)
				if err != nil {
					return nil, err
				}
				workspaceRoot := targets.WorkspaceRoot(&backend, session.ContainerWorkspace, session.ID)
				for _, repository := range bundle.Repositories {
					repoSpecs = append(repoSpecs, cutoffRepo(repository.ID, core.Join(workspaceRoot, repository.Destination), slices.Clone(excludeCommits)))
				}
			} else {
				fallbackID := "workspace"
				if session.Checkout != nil {
					fallbackID = session.Checkout.RepositoryID
				}
				if session.Target != nil {
					if backend, err := targets.BackendLocator(session.Target, session, &c.Config); err == nil {
						path := targets.WorkspaceRoot(&backend, nil, sessionID)
						repoSpecs = append(repoSpecs, cutoffRepo(fallbackID, path, slices.Clone(excludeCommits)))
					}
				}
			}
		case core.CheckoutBorrowed:
		}
	case checkpointExportPolicyOriginDeltaRaw:
		if directory, ok := checkout.ProjectDirectory(); ok {
			repoSpecs = []core.WorkerPreflightRepo{{
				AcceptedOriginOverride: false,
				ID:                     HostCheckoutRepository,
				Path:                   directory,
				Raw:                    true,
				ExcludeCommits:         nil,
				KeepDir:                nil,
				OriginOverride:         nil,
			}}
		}
	default:
	}
	return repoSpecs, nil
}

// Local checkouts run Git directly, without a worker executable.
func (c *Controller) suspendWorkerTarget(sessionID string) (*core.TargetsTargetLocator, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, core.RefusalPreconditionf("unknown session")
	}
	if _, local := session.Target.(core.TargetLocatorLocalBare); local || session.Target == nil {
		return nil, nil
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	return &backend, err
}

// PrepareSuspendPreflightWorker selects one executable for inventory and
// any preceding repair. Older workers can lack repair or hash every file.
// A current hel needs no pin. Never promote the private copy.
func (c *Controller) PrepareSuspendPreflightWorker(sessionID string, executor core.CommandExecutor) (*PreparedWorker, error) {
	backend, err := c.suspendWorkerTarget(sessionID)
	if err != nil || backend == nil {
		return nil, err
	}
	prepared := &PreparedWorker{Backend: *backend}
	probe, err := targets.OperationsFor(backend, workerstaging.ControlWorker{}).WorkerBuildIDCommand(sessionID)
	if err == nil {
		output, err := executor.Execute(&probe)
		if errors.Is(err, core.ErrOperationCancelled) {
			return nil, err
		}
		if executor.CancellationRequested() {
			return nil, core.OperationCancelled("operation cancelled")
		}
		if err == nil && output.Status == 0 && strings.TrimSpace(core.LossyUTF8(output.Stdout)) == core.WorkerBuildID() {
			return prepared, nil
		}
	}
	worker, err := workerstaging.WorkerInstallForTarget(backend, executor)
	if err != nil {
		return nil, fmt.Errorf("resolve current worker binary for checkpoint preflight: %w", err)
	}
	prepared.Candidate, err = workerstaging.StageWorkerBinaryForUpgrade(executor, backend, sessionID, worker)
	if err != nil {
		return nil, fmt.Errorf("stage current worker binary for checkpoint preflight: %w", err)
	}
	return prepared, nil
}

func (p *PreparedWorker) suspendCommand(sessionID, subcommand string) (core.CommandSpec, error) {
	binary := "hel"
	if p.Candidate != nil {
		binary = p.Candidate.Name()
	}
	return targets.OperationsFor(&p.Backend, workerstaging.ControlWorker{}).WorkerStdinCommand(sessionID, binary, subcommand, false)
}

func (c *Controller) ResolveSuspendBlockers(sessionID string, prepared *PreparedWorker, executor core.CommandExecutor) (core.ResolveSuspendBlockersResponse, error) {
	backend, err := c.suspendWorkerTarget(sessionID)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	if (backend == nil) != (prepared == nil) {
		return core.ResolveSuspendBlockersResponse{}, errors.New("session's placement changed after worker preparation")
	}
	if prepared != nil {
		if err := prepared.checkPlacement(*backend, "session"); err != nil {
			return core.ResolveSuspendBlockersResponse{}, err
		}
	}
	policy, err := c.explicitSuspendExportPolicyWithExecutor(sessionID, executor)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	repositories, err := c.suspendRepositorySpecs(sessionID, policy)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	spec := core.WorkerResolveBlockersSpec{Repositories: repositories}
	var result core.WorkerResolveBlockersResult
	if prepared != nil {
		body, err := core.SerdeJSON(spec)
		if err != nil {
			return core.ResolveSuspendBlockersResponse{}, err
		}
		command, err := prepared.suspendCommand(sessionID, "resolve-suspend-blockers")
		if err != nil {
			return core.ResolveSuspendBlockersResponse{}, err
		}
		output, err := executor.ExecuteWithStdin(&command, bytes.NewReader(body))
		if err != nil {
			return core.ResolveSuspendBlockersResponse{}, err
		}
		if output.Status != 0 {
			return core.ResolveSuspendBlockersResponse{}, fmt.Errorf("resolve suspend blockers failed: %s", core.LossyUTF8(output.Stderr))
		}
		if err := json.Unmarshal(output.Stdout, &result); err != nil {
			return core.ResolveSuspendBlockersResponse{}, fmt.Errorf("decode resolve suspend blockers result: %w", err)
		}
	} else {
		git := executorGitLocal(executor)
		result, err = checkpoint.ResolveWorkerSuspendBlockers(&git, &spec)
		if err != nil {
			return core.ResolveSuspendBlockersResponse{}, err
		}
	}
	preflight, err := c.suspendPreflight(sessionID, false, false, false, preflightCapture{worker: prepared, retry: CheckpointRetryWithoutCheckpoint}, executor)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	return core.ResolveSuspendBlockersResponse{
		ClearedHiddenPaths: result.ClearedHiddenPaths,
		MovedWorktrees:     result.MovedWorktrees,
		SkippedWorktrees:   result.SkippedWorktrees,
		Preflight:          preflight,
	}, nil
}

// CloseRoute describes how to stop a session given its durable record.
type CloseRoute int

const (
	// Stop only the borrowed worker, keeping its conversation in the store.
	CloseRouteBorrower CloseRoute = iota
	// Run the graceful close from the start.
	CloseRouteGraceful
	// A previous close stopped partway; finish it from its checkpoint.
	CloseRouteRecoverInterrupted
	// Nothing to checkpoint: tear down whatever target is left and settle.
	CloseRouteSettleWithoutCheckpoint
	// Already stopped, but the target still has to be removed.
	CloseRouteDeferredCleanup
	// Already stopped with nothing left to do.
	CloseRouteDone
)

// CloseRouteFor selects the same route for close admission, execution and preview.
func CloseRouteFor(session *core.SessionRecord, ownsEnvironment bool) CloseRoute {
	switch {
	case !ownsEnvironment:
		return CloseRouteBorrower
	case IsInterruptedClose(session):
		return CloseRouteRecoverInterrupted
	case session.State == core.SessionStateStopped:
		if session.Target != nil {
			return CloseRouteDeferredCleanup
		}
		return CloseRouteDone
	case HasNothingToCheckpoint(session):
		return CloseRouteSettleWithoutCheckpoint
	default:
		return CloseRouteGraceful
	}
}

// String names the route the way a close preview reports it.
func (r CloseRoute) String() string { //l10n:ignore debug form for logs and test failures
	switch r {
	case CloseRouteBorrower:
		return "borrowed"
	case CloseRouteGraceful:
		return "standalone_orchestrator"
	case CloseRouteRecoverInterrupted:
		return "recover_interrupted"
	case CloseRouteSettleWithoutCheckpoint:
		return "settle_without_checkpoint"
	case CloseRouteDeferredCleanup:
		return "deferred_cleanup"
	case CloseRouteDone:
		return "done"
	}
	panic(fmt.Sprintf("unclassified close route %d", r))
}

// Whether a close stopped partway and left the record mid-close with its
// target still present. Such a record cannot be closed again from the start:
// its worker is gone, so only recovery can finish it.
func IsInterruptedClose(session *core.SessionRecord) bool {
	return (session.State == core.SessionStateClosing || session.State == core.SessionStateDestroying) &&
		session.Target != nil
}

// Only a fresh capture needs a new origin decision. Preview a pinned
// publication without advancing the pin or starting teardown.
func (c *Controller) preflightHistoryOnlySuspend(session *core.SessionRecord, selection *restoreSelection, executor core.CommandExecutor) error {
	owns, known := c.State.OwnsEnvironment(session.ID)
	if !known {
		return errors.New("session has no environment binding")
	}
	switch CloseRouteFor(session, owns) {
	case CloseRouteBorrower, CloseRouteSettleWithoutCheckpoint, CloseRouteDeferredCleanup, CloseRouteDone:
		return nil
	case CloseRouteRecoverInterrupted:
		terminated, err := SessionConfirmedTerminatedEc2(session)
		if err != nil {
			return err
		}
		intent, err := store.LoadSuspendGeneration(session.ID)
		if err != nil {
			return err
		}
		if intent != nil {
			current, err := store.LoadPublishedGeneration(session.ID)
			if err != nil {
				return err
			}
			return c.verifyPinnedClose(session, intent, current, terminated, executor)
		}
		if session.State == core.SessionStateDestroying {
			return nil // Cleanup uses the already verified archive.
		}
		if terminated {
			_, err := verifyUnpinnedClose(session.ID, selection, true)
			return err
		}
		// A live Closing session without a publication can repeat capture.
	case CloseRouteGraceful:
	}
	return CheckpointRetryWithoutCheckpoint.ValidateHistoryOnlySuspend(session, &c.Config, executor)
}

func (c *Controller) SuspendPreflight(sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool, executor core.CommandExecutor) (core.SuspendPreflight, error) {
	return c.suspendPreflight(sessionID, dryRun, withoutCheckpoint, historyOnly, preflightCapture{retry: CheckpointRetryWithoutCheckpoint}, executor)
}

// ClosePreflight previews a parent's Close, whose consent is fixed.
func (c *Controller) ClosePreflight(sessionID string, executor core.CommandExecutor) (core.SuspendPreflight, error) {
	return c.suspendPreflight(sessionID, true, false, false, preflightCapture{retry: CheckpointRetryAfterRepair}, executor)
}

func (c *Controller) suspendPreflight(sessionID string, dryRun, withoutCheckpoint, historyOnly bool, capture preflightCapture, executor core.CommandExecutor) (core.SuspendPreflight, error) {
	preflight, _, err := c.checkpointPreflight(sessionID, dryRun, withoutCheckpoint, historyOnly, capture, executor)
	if err != nil {
		return preflight, err
	}
	// The close refuses this Move before it looks at Git, so a preflight
	// that left it out would report a session ready that cannot suspend.
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	if operation != nil && closeRefusedByUnsealedMove(operation) {
		msg := sessiontypes.UnsealedMoveSourceRemedy()
		preflight.Blockers = append(preflight.Blockers, core.SuspendBlocker{
			Kind:          core.SuspendBlockerUnsealedMoveSource,
			Paths:         []string{},
			Remedy:        msg.English(),
			RemedyMessage: &msg,
		})
	}
	return preflight, nil
}

func acceptedPreflightOrigin(origin *string) core.AcceptedOrigin {
	if origin == nil {
		return core.AcceptedOrigin{Kind: core.AcceptedOriginKindNoOrigin}
	}
	return core.AcceptedOrigin{Kind: core.AcceptedOriginKindURL, URL: *origin}
}

func (c *Controller) checkpointPreflight(sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool, capture preflightCapture, executor core.CommandExecutor) (core.SuspendPreflight, []core.SkipKeepSize, error) {
	if err := c.EnsureSupportedOnWindowsTarget(sessionID, nil, "checkpoint and suspend"); err != nil {
		return core.SuspendPreflight{}, nil, err
	}
	moveKeep, acceptedOrigins := capture.V0, capture.V1
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return core.SuspendPreflight{}, nil, fmt.Errorf("unknown session %s", sessionID)
	}
	session := *current
	selection, err := selectRestoreSource(&session, &c.Config, restoreScopeFullRestore, nil)
	if err != nil {
		return core.SuspendPreflight{}, nil, err
	}

	preflight := core.SuspendPreflight{
		AcceptedOrigins:         map[string]core.AcceptedOrigin{},
		SessionID:               sessionID,
		OwningChildrenToSuspend: uint64(len(c.State.SuspendableOwnedChildIDs(sessionID))),
		ExistingCheckpoint:      existingCheckpointSummary(&session, &selection),
	}

	if historyOnly {
		return preflight, nil, c.preflightHistoryOnlySuspend(&session, &selection, executor)
	}
	if withoutCheckpoint {
		return preflight, nil, nil
	}

	// A missing directory leaves no repositories for the worker to check.
	// Resume can rebuild an Error session, but a live preview leaves the
	// session running, so it must offer repair in place.
	if capture.policy == nil {
		policy, missing, err := c.suspendExportPolicy(sessionID, executor)
		if err != nil {
			return core.SuspendPreflight{}, nil, err
		}
		if moveKeep == nil {
			if refusal := c.suspendCheckoutRefusal(sessionID, missing, capture.retry, session.State == core.SessionStateError); refusal != nil {
				words := refusal.Words()
				preflight.Blockers = []core.SuspendBlocker{{
					Kind:          core.SuspendBlockerMissingManagedCheckout,
					Remedy:        refusal.Message(),
					RemedyMessage: &words,
				}}
				return preflight, nil, nil
			}
		}
		capture.policy = &policy
	}

	repoSpecs, err := c.suspendRepositorySpecs(sessionID, *capture.policy)
	if err != nil {
		return core.SuspendPreflight{}, nil, err
	}
	if acceptedOrigins != nil {
		for index := range repoSpecs {
			if origin, ok := (*acceptedOrigins)[repoSpecs[index].ID]; ok && origin.Kind == core.AcceptedOriginKindURL {
				url := origin.URL
				repoSpecs[index].OriginOverride = &url
				repoSpecs[index].AcceptedOriginOverride = true
			}
		}
	}

	spec := core.WorkerSuspendPreflightSpec{
		SessionID: sessionID, Repositories: repoSpecs, DryRun: dryRun, MoveKeep: moveKeep,
		InspectRawMove: capture.rawMove != nil,
	}
	var workerResult core.WorkerSuspendPreflightResult
	var prepared *PreparedWorker
	if len(repoSpecs) != 0 || moveKeep != nil {
		prepared = capture.worker
		if prepared == nil {
			prepared, err = c.PrepareSuspendPreflightWorker(sessionID, executor)
			if err != nil {
				return core.SuspendPreflight{}, nil, err
			}
			defer prepared.Close()
		}
	}
	if prepared != nil {
		command, err := prepared.suspendCommand(sessionID, "suspend-preflight")
		if err != nil {
			return core.SuspendPreflight{}, nil, err
		}
		specBytes, err := core.SerdeJSON(spec)
		if err != nil {
			return core.SuspendPreflight{}, nil, err
		}
		output, err := executor.ExecuteWithStdin(&command, bytes.NewReader(specBytes))
		if err != nil {
			return core.SuspendPreflight{}, nil, err
		}
		if output.Status != 0 {
			return core.SuspendPreflight{}, nil, fmt.Errorf("target checkpoint preflight failed (status %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}

		if err := json.Unmarshal(output.Stdout, &workerResult); err != nil {
			return core.SuspendPreflight{}, nil, fmt.Errorf("decode target checkpoint preflight result: %w", err)
		}
	} else {
		git := executorGitLocal(executor)
		workerResult, err = checkpoint.SuspendPreflight(&spec, &git)
		if err != nil {
			return core.SuspendPreflight{}, nil, err
		}
	}
	if capture.rawMove != nil {
		if workerResult.RawMove == nil {
			return core.SuspendPreflight{}, nil, errors.New("target checkpoint preflight omitted the raw checkout inspection")
		}
		*capture.rawMove = *workerResult.RawMove
	}
	for _, repo := range repoSpecs {
		reported, present := workerResult.AcceptedOrigins[repo.ID]
		if !present {
			return core.SuspendPreflight{}, nil, fmt.Errorf("target checkpoint preflight omitted the origin for repository %q", repo.ID)
		}
		preflight.AcceptedOrigins[repo.ID] = acceptedPreflightOrigin(reported)
	}
	preflight.Untracked = workerResult.Untracked
	preflight.NestedRepositories = workerResult.NestedRepositories
	preflight.UntrackedStashes = workerResult.UntrackedStashes
	preflight.KeepDirs = workerResult.KeepDirs
	preflight.KeepDirBytes = workerResult.KeepDirBytes
	preflight.KeepSizeGaps = workerResult.KeepSizeGaps
	preflight.Operations = workerResult.Operations
	preflight.Raw = workerResult.Raw
	preflight.Blockers = make([]core.SuspendBlocker, 0, len(workerResult.Blockers))
	for _, blocker := range workerResult.Blockers {
		blocker.Kind = blocker.NormalizedKind()
		preflight.Blockers = append(preflight.Blockers, blocker)
	}
	preflight.DryRun = workerResult.DryRun
	for index := range preflight.KeepDirs {
		dir := &preflight.KeepDirs[index]
		id := dir.SessionID
		switch {
		case id == "":
			msg := l10n.Msg("Loose files in .mj/keep")
			dir.TitleMessage = &msg
		case id == sessionID:
			msg := l10n.Msg("This session")
			dir.TitleMessage = &msg
		default:
			if record := c.State.Sessions.GetShared(id); record != nil {
				dir.Title = record.ListedTitle()
			} else {
				dir.Title = core.ShortID(id)
			}
		}
		if checkout := dir.Checkout.ScopedPath(""); checkout != "" {
			// An agent can keep files in each repository of its session.
			var title any = dir.Title
			if dir.TitleMessage != nil {
				title = *dir.TitleMessage
			}
			msg := l10n.Msg("%s: %s", checkout, title)
			dir.TitleMessage = &msg
		}
	}
	preflight.Localize(l10n.For(l10n.English))
	return preflight, workerResult.SkipKeepSizes, nil
}

func (c *Controller) PreflightOriginDeltaSuspension(ctx context.Context, admission *core.SessionAdmission, sessionID string, consent *core.SuspendConsent, retry CheckpointRetry, executor core.CommandExecutor) (map[string]core.AcceptedOrigin, error) {
	if err := c.ensureSuspendTargetRunning(ctx, admission, sessionID, executor); err != nil {
		return nil, fmt.Errorf("prepare target for checkpoint: %w", err)
	}
	if err := executor.BeginResumableWork(); err != nil {
		return nil, err
	}
	origins, preflightErr := c.checkOriginDeltaPreflight(sessionID, consent, nil, nil, retry, executor)
	if err := executor.EndResumableWork("accept managed clone suspend"); err != nil {
		return nil, err
	}
	return origins, preflightErr
}

func (c *Controller) checkOriginDeltaPreflight(sessionID string, consent *core.SuspendConsent, moveKeep *core.MoveKeepSpec, acceptedOrigins *map[string]core.AcceptedOrigin, retry CheckpointRetry, executor core.CommandExecutor) (map[string]core.AcceptedOrigin, error) {
	if consent.HistoryOnly {
		return map[string]core.AcceptedOrigin{}, retry.ValidateHistoryOnlySuspend(c.State.Sessions.Index(sessionID), &c.Config, executor)
	}
	if consent.WithoutCheckpoint {
		return map[string]core.AcceptedOrigin{}, nil
	}
	if moveKeep == nil && c.missingCheckout(sessionID, executor) != nil {
		return map[string]core.AcceptedOrigin{}, nil
	}
	policy, err := c.exportPolicyWithDirectory(sessionID, executor)
	if err != nil {
		return nil, err
	}
	preflight, err := c.checkPreflightForPolicy(sessionID, consent, preflightCapture{retry: retry, V0: moveKeep, V1: acceptedOrigins, policy: &policy}, executor)
	return preflight.AcceptedOrigins, err
}

func (c *Controller) checkPreflightForPolicy(sessionID string, consent *core.SuspendConsent, capture preflightCapture, executor core.CommandExecutor) (core.SuspendPreflight, error) {
	preflight, _, err := c.checkpointPreflight(sessionID, false, false, false, capture, executor)
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	policy := *capture.policy
	moveKeep := capture.V0
	if policy != checkpointExportPolicyOriginDelta && policy != checkpointExportPolicyOriginDeltaCutoff {
		// A Move was accepted without blockers, so one that appeared since
		// must refuse it before the source stops.
		if moveKeep != nil && preflight.HasBlockers() {
			return core.SuspendPreflight{}, core.MoveBlockedRefusal(preflight.Blockers)
		}
		return preflight, nil
	}
	if preflight.HasBlockers() {
		if moveKeep != nil {
			return core.SuspendPreflight{}, core.MoveBlockedRefusal(preflight.Blockers)
		}
		if capture.retry.explicitSuspend() {
			return core.SuspendPreflight{}, core.SuspendBlockedRefusal(preflight.Blockers)
		}
		return core.SuspendPreflight{}, core.StopBlockedRefusal(preflight.Blockers)
	}
	if refusal, missing := capture.retry.missingCaptureConsent(&preflight, consent, moveKeep != nil); missing {
		return core.SuspendPreflight{}, refusal
	}
	return preflight, nil
}

// Consent covers the session, including anything added after preparation.
func (retry CheckpointRetry) missingCaptureConsent(preflight *core.SuspendPreflight, consent *core.SuspendConsent, moving bool) (core.Refusal, bool) {
	if ops := preflight.OperationsToAbort(); !consent.AbortOperations && len(ops) != 0 {
		operation := ops[0].DisplayName()
		if moving {
			return core.RefusalPreconditionf("in-progress %s requires `--abort-operation` consent before moving", operation), true
		}
		if retry.explicitSuspend() {
			return core.RefusalPreconditionf("in-progress %s requires `--abort-operation` consent before suspending", operation), true
		}
		return core.RefusalPreconditionf("Finish or abort the in-progress %s before stopping the session.", operation), true
	}
	if consent.DiscardUntracked || preflight.UntrackedDiscardCount() == 0 {
		return core.Refusal{}, false
	}
	paths := preflight.UntrackedDisplayPaths()
	seen := make(map[core.CheckoutKey]bool)
	for _, dir := range preflight.KeepDirs {
		if !seen[dir.Checkout] {
			paths = append(paths, dir.Checkout.ScopedPath(".mj/keep/"))
			seen[dir.Checkout] = true
		}
	}
	formatRefusal := core.FormatUntrackedRefusal
	if moving {
		formatRefusal = core.FormatMoveUntrackedRefusal
	}
	return core.RefusalPrecondition(formatRefusal(len(paths), paths)), true
}

func (c *Controller) RecordOriginDeltaSuspendAcceptance(sessionID string, previous core.SessionState, consent *core.SuspendConsent, executor core.CommandExecutor) error {
	parked := previous == core.SessionStateParked
	if !parked && !consent.HistoryOnly {
		policy, err := c.explicitSuspendExportPolicyWithExecutor(sessionID, executor)
		if err != nil {
			return err
		}
		if policy != checkpointExportPolicyOriginDelta && policy != checkpointExportPolicyOriginDeltaCutoff && policy != checkpointExportPolicyMissingCheckout {
			return nil
		}
	}
	attempt, err := originDeltaSuspendLoad(c, sessionID, executor)
	if err != nil {
		return err
	}
	return attempt.accept(executor, parked, true)
}

func (c *Controller) ClearOriginDeltaSuspendAcceptance(sessionID string, executor core.CommandExecutor) error {
	backend, _, err := c.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return err
	}
	return clearSuspendRecordsAtTarget(&backend, sessionID, executor)
}

// Checkpoint, ask the harness to close, and only then tear down the exact
// provisioned target. Checkpoint failure is deliberately non-destructive,
// except when the checkpoint's worker restart left no live worker: that
// records `Error` and keeps the target for a later resume or forced close.
func (c *Controller) SuspendSession(ctx context.Context, admission *core.SessionAdmission, sessionID string) error {
	return c.SuspendSessionControlled(ctx, admission, sessionID, core.ProcessExecutor{})
}

func (c *Controller) SuspendSessionControlled(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	if err := c.EnsureSupportedOnWindowsTarget(sessionID, nil, "suspend"); err != nil {
		return err
	}
	owns, known := c.State.OwnsEnvironment(sessionID)
	if !known {
		return errors.New("session has no environment binding")
	}
	if !owns {
		_, err := c.SuspendSubagentControlled(ctx, admission, sessionID, executor, nil, nil)
		return err
	}
	defaultConsent := core.SuspendConsent{}
	deferred, err := c.suspendSessionControlledWithManager(
		ctx,
		admission,
		sessionID,
		executor,
		nil,
		nil,
		SourceTargetDispositionDestroy,
		&defaultConsent,
		nil,
		nil,
		nil,
		SuspendSettlementSuspend,
		CheckpointRetryWithoutCheckpoint,
	)
	if err != nil {
		return err
	}
	if deferred {
		gate, _ := admission.GateAndSession()
		syncExclusion, err := gate.ProjectMemorySyncSlot(sessionID).Checkpoint(ctx)
		if err != nil {
			return err
		}
		defer syncExclusion.Release()
		return c.CleanupStoppedTarget(ctx, sessionID, executor, syncExclusion)
	}
	return nil
}

func (c *Controller) ensureSuspendTargetRunning(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return errors.New("unknown session")
	}
	if record.Target == nil {
		return nil
	}
	recover := func() (core.TargetRecoveryOutcome, bool, error) {
		backend, err := targets.BackendLocator(record.Target, record, &c.Config)
		if err != nil {
			return 0, false, err
		}
		plan, err := targets.TargetRecoveryPlan(&backend, sessionID)
		if err != nil {
			return 0, false, err
		}
		if plan == nil {
			return 0, false, nil
		}
		owner, err := store.WorkerPermitAcquire(ctx, sessionID, admission)
		if err != nil {
			return 0, false, err
		}
		defer owner.Release()
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return 0, false, err
		}
		if err := executor.BeginResumableWork(); err != nil {
			return 0, false, err
		}
		outcome, err := targets.EnsureRecoveryTargetRunning(executor, plan)
		if err != nil && record.State == core.SessionStateClosing &&
			executor.CancellationRequested() && !executor.ShutdownInterrupted() {
			// The current suspend can settle cancellation once it can
			// read the target's records. Keep target recovery resumable.
			first := err
			outcome, err = targets.EnsureRecoveryTargetRunning(core.NewShutdownOnly(executor), plan)
			if err != nil {
				err = fmt.Errorf("recover target after interrupted probe: %s: %w", alternateErrorText(first), err)
			}
		}
		if ended := executor.EndResumableWork("continue suspend on retained target"); ended != nil {
			return 0, false, ended
		}
		if err != nil {
			return 0, false, err
		}
		return outcome, true, nil
	}
	outcome, recovered, err := recover()
	if errors.Is(err, targets.ErrContainerRemovalInterrupted) {
		return removalInterruptedRefusal(record.HasRecoveryCopy())
	}
	if err != nil && record.State == core.SessionStateClosing {
		err = withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
	}
	if err != nil {
		return err
	}
	if recovered && outcome == core.TargetRecoveryOutcomeMissing {
		return containerMissingRefusal(record.HasRecoveryCopy())
	}
	return nil
}

// Return whether the session's target worker is confirmed dead.
func (c *Controller) WorkerConfirmedDead(sessionID string, executor core.CommandExecutor) (bool, error) {
	backend, workerRoot, err := c.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return false, err
	}
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
	if err != nil {
		return false, err
	}
	return workerProvedDead(liveness), nil
}

func (c *Controller) SuspendSessionManagedControlled(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, retry CheckpointRetry) (bool, error) {
	return c.SuspendSessionManagedControlledReserved(ctx, admission, sessionID, executor, manager, consent, beforeClose, settlement, retry, nil)
}

// Close without a checkpoint, under the session's admission. The reservation
// it was handed is dropped when the stop is done. Nested in the
// `consent.without_checkpoint` branch of `suspend_session_managed_controlled_reserved`
// and `recover_interrupted_close_managed_reserved` in Rust, which repeat it.
func (c *Controller) settleWithoutCheckpointAdmitted(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, heldReservation *SuspendRelayReservation) (bool, error) {
	return store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (bool, error) {
		if heldReservation != nil {
			defer heldReservation.Close()
		}
		// A repeated Suspend can change consent while a cancelled checkpoint
		// stop still owns REQUEST. Recover that close before any teardown.
		if session := c.State.Sessions.GetShared(sessionID); session != nil && session.State == core.SessionStateClosing {
			terminated, err := SessionConfirmedTerminatedEc2(session)
			if err != nil {
				return false, err
			}
			// A terminated worker can no longer own REQUEST.
			if !terminated {
				cancelled, err := store.LoadClosingCancelRequested(sessionID)
				if err != nil {
					return false, err
				}
				if cancelled {
					deferred, err := c.recoverInterruptedCloseAdmitted(ctx, admission, sessionID, executor, manager, consent, beforeClose, settlement, CheckpointRetryAfterRepair, heldReservation)
					if isCheckpointWorkerRequest(ctx, sessionID, err) {
						return false, err
					}
					if err != nil {
						return false, c.pendingSuspendIfClosing(sessionID, err)
					}
					return deferred, nil
				}
			}
		}
		if err := func() error {
			syncExclusion, err := manager.HoldLiveSync(ctx, sessionID)
			if err != nil {
				return err
			}
			defer syncExclusion.Release()
			_, err = c.verifyExistingCheckpointForWithoutCheckpoint(sessionID, consent.ConfirmNoCheckpoint, executor)
			return err
		}(); err != nil {
			return false, err
		}
		if beforeClose != nil {
			if err := beforeClose(ctx); err != nil {
				if executor.CancellationRequested() {
					return false, err
				}
				warning := l10n.Msg(
					"Could not stop sub-agents for session %s: %s. Continuing cleanup without a fresh checkpoint.",
					sessionID, alternateErrorText(err),
				)
				slog.Warn("suspend without checkpoint warning", "session_id", sessionID, "warning", warning)
				executor.NotifyNotice(warning)
			}
		}
		syncExclusion, err := manager.HoldLiveSync(ctx, sessionID)
		if err != nil {
			return false, err
		}
		defer syncExclusion.Release()
		outcome, err := c.suspendWithoutCheckpointWith(ctx, sessionID, consent.ConfirmNoCheckpoint, executor, settlement.IsSuspendLike(), settlement.withoutCheckpoint)
		if err != nil {
			return false, err
		}
		for _, warning := range outcome.Warnings {
			slog.Warn("suspend without checkpoint warning", "session_id", sessionID, "warning", warning)
			executor.NotifyNotice(warning)
		}
		return outcome.Deferred, nil
	})
}

func (c *Controller) SuspendSessionManagedControlledReserved(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, retry CheckpointRetry, heldReservation *SuspendRelayReservation) (bool, error) {
	// An early return drops the reservation, which closes its lease; a lease
	// handed to the close below is taken out of it first.
	defer func() {
		if heldReservation != nil {
			heldReservation.Close()
		}
	}()
	if err := c.EnsureSupportedOnWindowsTarget(sessionID, nil, "suspend"); err != nil {
		return false, err
	}
	if err := consent.Validate(); err != nil {
		return false, err
	}
	if consent.WithoutCheckpoint {
		return c.settleWithoutCheckpointAdmitted(ctx, admission, sessionID, executor, manager, consent, beforeClose, settlement, heldReservation)
	}
	if settlement.IsSuspendLike() {
		if err := c.ensureSuspendTargetRunning(ctx, admission, sessionID, executor); err != nil {
			return false, err
		}
	}
	return c.suspendSessionControlledWithManager(
		ctx,
		admission,
		sessionID,
		executor,
		manager,
		nil,
		SourceTargetDispositionDestroy,
		consent,
		beforeClose,
		takeReservationLease(heldReservation),
		nil,
		settlement,
		retry,
	)
}

func (c *Controller) suspendSessionForMove(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, operation *core.MoveOperation, disposition SourceTargetDisposition, sourceRelay MoveSourceRelay) (bool, error) {
	// The relay is this function's to release: the checkpoint takes only its
	// connection, and the permit and session admission that came with it
	// would otherwise keep every later lifecycle of the session waiting.
	defer sourceRelay.Drop()
	// Rust: `source_relay.owner()`, a clone of the permit the relay holds.
	var retained *store.WorkerPermit
	if sourceRelay.v1 != nil {
		retained = sourceRelay.v1.Clone()
	}
	return store.RunWithOwner(ctx, admission, sessionID, "suspend session for move", executor, retained, func(ctx context.Context) (bool, error) {
		consent := *moveCaptureAuthorization(operation).Consent
		return c.suspendSessionControlledWithManager(
			ctx,
			admission,
			sessionID,
			executor,
			manager,
			&moveSourceCapture{operation: operation, relay: &sourceRelay},
			disposition,
			&consent,
			nil,
			nil,
			nil,
			SuspendSettlementTemporaryStop,
			CheckpointRetryAfterRepair,
		)
	})
}

type moveSourceCapture struct {
	operation *core.MoveOperation
	relay     *MoveSourceRelay
}

func (c *Controller) suspendSessionControlledWithManager(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, moveIntent *moveSourceCapture, disposition SourceTargetDisposition, consent *core.SuspendConsent, beforeClose BeforeClose, heldRelayArg controllerRelayLease, capture *suspendCapture, settlement SuspendSettlement, retry CheckpointRetry) (bool, error) {
	// Move can acquire or replace its source connection after preflight.
	// Keep one slot so refusal recovery also releases an existing lease.
	heldRelay := &heldRelayArg
	if moveIntent != nil && moveIntent.relay != nil {
		heldRelay = &moveIntent.relay.v0
	}
	defer dropHeldRelay(heldRelay)
	if capture == nil {
		capture = &suspendCapture{manager: manager, retry: retry}
		defer capture.release()
	}
	owningSuspend := settlement.IsSuspendLike() && moveIntent == nil && disposition == SourceTargetDispositionDestroy
	plainDirectory := false
	if owningSuspend {
		if session := c.State.Sessions.GetShared(sessionID); session != nil && session.Project != nil {
			plainDirectory = session.Project.PrimaryIsPlainDirectory()
		}
	}
	result, err := store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (bool, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return false, err
		}
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return false, err
		}
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return false, fmt.Errorf("unknown session %s", sessionID)
		}
		previous := *current
		userCancelled := func() bool {
			return executor.CancellationRequested() && !executor.ShutdownInterrupted()
		}
		// After a person cancels, the stop's records and worker still need
		// their cleanup, but daemon shutdown must still be able to end it.
		cleanup := core.NewShutdownOnly(executor)
		// History-only can still need Git to classify a legacy local directory.
		yieldOriginDeltaPreflight := moveIntent != nil || consent.HistoryOnly
		if yieldOriginDeltaPreflight {
			if err := executor.BeginResumableWork(); err != nil {
				return false, err
			}
		}
		var loaded originDeltaSuspend
		var loadErr error
		if userCancelled() {
			loaded, loadErr = originDeltaSuspendLoad(c, sessionID, cleanup)
		} else {
			loaded, loadErr = originDeltaSuspendLoad(c, sessionID, executor)
		}
		if loadErr == nil {
			loadErr = loaded.reconcileAcceptancePolicy(executor, previous.State, owningSuspend)
		}
		preflight := func() (core.CaptureConsent, error) {
			captureConsent := consent.CaptureConsent()
			if moveIntent != nil && !moveIntent.operation.InPlace {
				keep, err := c.moveKeepSelection(&previous, &moveIntent.operation.Selection, executor)
				if err != nil {
					return captureConsent, err
				}
				captureConsent.MoveKeep = &keep
			}
			if loadErr == nil && (!loaded.accepted() || (beforeClose == nil && !loaded.requestRecorded())) {
				var accepted map[string]core.AcceptedOrigin
				if moveIntent != nil {
					accepted = maps.Clone(moveCaptureAuthorization(moveIntent.operation).Origins)
				} else {
					accepted, err = store.LoadClosingAcceptedOrigins(sessionID)
					if err != nil {
						return captureConsent, err
					}
				}
				var acceptedPointer *map[string]core.AcceptedOrigin
				if len(accepted) != 0 {
					acceptedPointer = &accepted
				}
				if _, err := c.checkOriginDeltaPreflight(sessionID, consent, captureConsent.MoveKeep, acceptedPointer, capture.retry, executor); err != nil {
					return captureConsent, err
				}
			}
			return captureConsent, nil
		}
		captureConsent, preflightErr := preflight()
		if yieldOriginDeltaPreflight {
			if err := executor.EndResumableWork("persist source stop"); err != nil {
				return false, err
			}
		}
		if loadErr != nil {
			return false, loadErr
		}
		originDelta := &loaded
		if moveIntent != nil {
			originDelta.move = moveIntent.operation
		}
		if previous.State == core.SessionStateClosing {
			if originDelta.move == nil {
				if err := originDelta.loadClosingCancellation(); err != nil {
					return false, err
				}
			} else if originDelta.move.Error != nil {
				originDelta.restart = originDelta.move.Error
			}
			if err := originDelta.promoteRestart(); err != nil {
				return false, err
			}
		}
		if !owningSuspend && originDelta.alreadyQuiescent() && userCancelled() {
			preflightErr = core.OperationCancelled("operation cancelled before parked capture")
		}
		legacyClosingIntent := previous.State == core.SessionStateClosing && !originDelta.accepted()
		if preflightErr != nil {
			// Outside a Move, no stop is requested until Closing commits.
			// An earlier acceptance can survive cleanup, but a refusal here
			// owes neither a restart nor a new Closing intent.
			if moveIntent == nil && previous.State != core.SessionStateClosing {
				if originDelta.accepted() {
					if err := controllerClearSuspendRecords(originDelta, executor, cleanup); err != nil {
						return false, fmt.Errorf("clear unstarted stop: %w: %w", err, preflightErr)
					}
				}
				return false, preflightErr
			}
			if waitForStop, recovery := core.AcceptedStopFailureRecovery(
				originDelta.accepted(),
				originDelta.requestRecorded(),
				originDelta.alreadyQuiescent(),
			); recovery {
				if err := originDelta.recordRollback(preflightErr); err != nil {
					return false, fmt.Errorf("record preflight rollback: %w: %w", err, preflightErr)
				}
				// The stop request may still be draining the old worker.
				// Keep its durable intent until recovery has settled it.
				if waitForStop {
					if waitErr := originDelta.waitForStop(ctx, executor); waitErr != nil {
						return false, fmt.Errorf("wait for accepted stop: %s: %w", alternateErrorText(waitErr), preflightErr)
					}
				}
				dropHeldRelay(heldRelay)
				return false, c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, originDelta, &previous, preflightErr)
			}
			failure := preflightErr
			if legacyClosingIntent {
				failure = core.RefusalPreconditionf(
					"the stop requested before the upgrade needs consent: %s", alternateErrorText(preflightErr),
				)
			}
			if previous.State == core.SessionStateClosing {
				if err := originDelta.recordCaptureRollback(executor, failure); err != nil {
					return false, err
				}
				record := c.State.Sessions.GetMut(sessionID)
				worker, checkpointOnly := heldRelayWorker(heldRelay)
				applyCloseCheckpointFailure(record, &previous, failure, now(), capture.harnessFailure, worker)
				if checkpointOnly {
					// A checkpoint-only worker cannot take a turn: keep the
					// target for repair instead of returning to a polled state.
					record.State = core.SessionStateError
				}
				return false, c.persistFailedCheckpointStateOrRestore(sessionID, &previous, failure)
			}
			return false, failure
		}
		if !originDelta.accepted() {
			if err := originDelta.accept(executor, previous.State == core.SessionStateParked, owningSuspend); err != nil {
				return false, err
			}
		}

		var acceptedOrigins map[string]core.AcceptedOrigin
		var idleMove core.MovePurpose
		if moveIntent != nil {
			idleMove = idleMovePurpose(moveIntent.operation)
			// Only an interrupting Move can start a recovery worker before
			// the parent stop. An idle Move uses Suspend's live/dead decision
			// and starts the checkpoint worker after the borrowers stop.
			if source := moveIntent.relay; idleMove == "" && source != nil && previous.State != core.SessionStateParked && !originDelta.requestRecorded() {
				if err := capture.hold(ctx, executor, sessionID); err != nil {
					return false, err
				}
				scope := originDelta.captureScope()
				if err := c.prepareMoveSourceCheckpoint(ctx, admission, sessionID, executor, manager, moveIntent.operation, source, &scope, capture.selection.Exclusion); err != nil {
					// The old harness has already stopped if its replacement
					// refused checkout quiescence before sealing the relay.
					var unsealed sessionruntime.UnsealedSuspendRefusal
					if errors.As(err, &unsealed) {
						return false, c.rollbackFinalCapture(ctx, admission, sessionID, executor, capture, originDelta, &previous, heldRelay, err)
					}
					return false, err
				}
			}
			acceptedOrigins = maps.Clone(moveCaptureAuthorization(moveIntent.operation).Origins)
		} else {
			acceptedOrigins, err = store.LoadClosingAcceptedOrigins(sessionID)
			if err != nil {
				return false, err
			}
		}
		closed, closeErr := func() (bool, error) {
			operationName := "suspend"
			if moveIntent != nil {
				operationName = "move"
			}
			var repositories *[]core.SyncRepository
			if plainDirectory || consent.HistoryOnly {
				none := []core.SyncRepository{}
				repositories = &none
			}
			outcome, err := c.takeFinalCheckpoint(
				ctx,
				admission,
				sessionID,
				operationName,
				repositories,
				consent.HistoryOnly,
				consent,
				captureConsent.MoveKeep,
				acceptedOrigins,
				executor,
				originDelta,
				&previous,
				heldRelay,
				beforeClose,
				capture,
				owningSuspend,
				settlement,
				idleMove,
			)
			if err != nil {
				return false, err
			}
			var generation int64
			switch outcome := outcome.(type) {
			case finalCheckpointOutcomeCaptured:
				generation = outcome.generation
			case finalCheckpointOutcomeLegacySealed:
				return outcome.value, nil
			}

			if moveIntent != nil {
				operation := moveIntent.operation
				sealed := previous
				if previous.State != core.SessionStateParked {
					sealed.State = core.SessionStateClosing
				}
				if saved := saveMoveSourceCut(operation, &sealed); saved != nil {
					return false, c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, originDelta, &previous, saved)
				}
				return false, nil
			}
			deferred, err := c.settleFinalGeneration(ctx, sessionID, generation, executor, settlement, capture.selection.Exclusion)
			if err != nil && c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
				err = c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, originDelta, &previous, err)
				if executor.HoldsUpgradeAdmission() && c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
					if recorded := c.recordInterruptedClose(sessionID, err); recorded != nil {
						return false, recorded
					}
				}
				return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
			}
			if err != nil {
				return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
			}
			return deferred, nil
		}()
		if isCheckpointWorkerRequest(ctx, sessionID, closeErr) {
			return false, closeErr
		}
		if closeErr != nil && executor.HoldsUpgradeAdmission() && !owningSuspend && !capture.relaySealed &&
			!hasLifecycleFailureReason(closeErr, sessiontypes.LifecycleFailureReasonSuspendPending) &&
			c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
			if originDelta.alreadyQuiescent() {
				return false, c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, originDelta, &previous, closeErr)
			}
			return false, closeErr
		}
		return closed, closeErr
	})

	// Explicit rollbacks settle Closing themselves. If an owning Suspend
	// cannot prove settlement, its next retry still owns that intent.
	if err != nil && owningSuspend && !isCheckpointWorkerRequest(ctx, sessionID, err) {
		return false, c.pendingSuspendIfClosing(sessionID, err)
	}
	return result, err
}

func (c *Controller) pendingSuspendIfClosing(sessionID string, err error) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session != nil && session.State == core.SessionStateClosing &&
		!hasLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending) {
		return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
	}
	return err
}

// The caller holds live-sync exclusion and has just synced the unsealed
// relay. Only a child proved dead with no journal has no relay at all.
func (c *Controller) rejectUnsealedClose(ctx context.Context, previous *core.SessionRecord, relay *controllerRelayLease, executor core.CommandExecutor, harnessFailure *core.WorkerHarnessStartupFailure, rejection error) error {
	reason, _ := core.RefusalOf(rejection)
	code, _ := reason.Code()
	if code == core.HandoffRefusalCode || (executor.ShutdownInterrupted() && !errors.Is(rejection, ErrCloseCancelledBeforeCommit)) {
		return rejection
	}

	sessionID := previous.ID
	checkpointOnly := *relay != nil && controllerRelayLeaseConnectionMut(relay).OperationalState().CheckpointOnly
	hasHarness := *relay != nil && !checkpointOnly
	dropHeldRelay(relay)

	closing := *c.State.Sessions.Index(sessionID)
	record := c.State.Sessions.GetMut(sessionID)
	if hasHarness || harnessFailure != nil {
		applyCloseCheckpointFailure(record, previous, rejection, now(), harnessFailure, closeRollbackHarnessLive)
	} else {
		// Retain the target and journal for repair. A checkpoint-only
		// worker cannot take a turn even if it survived a handoff.
		record.State = core.SessionStateError
		record.UpdatedAt = now()
	}
	// Once the worker exits, a new daemon may have no relay to inspect.
	// Save the unsealed decision before yielding admission for the stop.
	if err := c.persistSessionTransitionOrRestore(sessionID, &closing, "restore the session after an unsealed close"); err != nil {
		return err
	}
	if checkpointOnly {
		if err := c.stopQuiescentWorker(ctx, sessionID, executor, core.NewShutdownOnly(executor)); err != nil {
			return fmt.Errorf("stop the checkpoint worker after cancellation: %w", err)
		}
	}
	return rejection
}

// Stop the quiescent worker and record the session `Parked`. Admission
// is yielded around the stop, which can wait on a hung target, so a
// handoff does not wait for it; the readmission is required before the
// intent is retired or `Parked` is persisted, so a retired owner never
// writes after the handoff closed admission.
func (c *Controller) parkQuiescentSession(ctx context.Context, sessionID string, executor core.CommandExecutor, cleanup core.CommandExecutor, errorArg error) error {
	return c.settleQuiescentSession(ctx, sessionID, executor, cleanup, errorArg, core.SessionStateParked)
}

func (c *Controller) settleQuiescentSession(ctx context.Context, sessionID string, executor core.CommandExecutor, cleanup core.CommandExecutor, errorArg error, state core.SessionState) error {
	if err := c.stopQuiescentWorker(ctx, sessionID, executor, cleanup); err != nil {
		return err
	}
	previous := *c.State.Sessions.Index(sessionID)
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return errors.New("session disappeared while stopping")
	}
	record.State = state
	detail := alternateErrorText(errorArg)
	if state == core.SessionStateError {
		message := errorArg.Error()
		record.LastError = &message
	}
	record.LastCheckpointError = &detail
	record.UpdatedAt = now()
	return persistSessionRecordTransitionOrRestore(
		&c.State,
		sessionID,
		&previous,
		"settle stopped worker",
		store.SaveCheckpointRollback,
	)
}

// Stop the quiescent worker and retire its restart intent, leaving the
// session's state to the caller.
func (c *Controller) stopQuiescentWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, cleanup core.CommandExecutor) error {
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return err
	}
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	stopped := workerstaging.StopWorker(owner, cleanup, &backend, root)
	if err := executor.EndResumableWork("settle stopped worker"); err != nil {
		return err
	}
	if stopped != nil {
		return stopped
	}
	return retireWorkerRestartIntent(ctx, sessionID)
}

// Remove the stop's records from the target. The session's state is
// already persisted, and the remote removal can stall, so admission is
// yielded around it. A continuing Move must regain admission first.
func controllerClearSuspendRecords(attempt *originDeltaSuspend, executor core.CommandExecutor, cleanup core.CommandExecutor) error {
	return suspendResumableWork(executor, "clear suspend records", func() error { return attempt.clearAfterRestart(cleanup) })
}

// Suspend can keep prior Git for an absent attached checkout. Removing a
// managed workspace could discard changes beside the missing directory.
func (c *Controller) suspendCheckoutRefusal(sessionID string, missing *missingDirectory, retry CheckpointRetry, allowResume bool) *core.Refusal {
	if missing == nil {
		return nil
	}
	if _, attached := c.State.Sessions.Index(sessionID).RecordCheckout().(core.CheckoutAttached); attached {
		return nil
	}
	refusal := c.missingManagedCheckoutRefusal(sessionID, missing, retry, allowResume)
	return &refusal
}

// A retained checkout alone cannot rebuild a missing working directory. The
// refusal names each way on, so it is final. Its words reach every client,
// so they name the SSH host but no path; the trace they point to has it.
func (c *Controller) missingManagedCheckoutRefusal(sessionID string, missing *missingDirectory, retry CheckpointRetry, allowResume bool) core.Refusal {
	advice := c.missingManagedCheckoutAdvice(sessionID, missing, retry, allowResume)
	return core.RefusalPreconditionMsg(advice).WithCode(core.SuspendBlockerMissingManagedCheckout).Final()
}

func (c *Controller) missingManagedCheckoutAdvice(sessionID string, missing *missingDirectory, retry CheckpointRetry, allowResume bool) l10n.Message {
	explicitSuspend := retry.explicitSuspend()
	saved := c.State.Sessions.Index(sessionID).Checkpoint != nil
	if !saved && (allowResume || explicitSuspend) {
		mirror, err := store.LoadPublishedGeneration(sessionID)
		if err == nil && mirror != nil {
			var manifest *checkpoint.Manifest
			manifest, _, err = readPublishedManifest(mirror)
			saved = err == nil && holdsCopiedGit(manifest)
		}
		if err != nil {
			slog.Warn("cannot check saved Git for Resume", "session_id", sessionID, "failure", err)
		}
	}
	if saved && allowResume {
		resume := core.MjCommand("resume --session " + sessionID)
		if explicitSuspend {
			return l10n.Msg("This session's working directory is missing. Run `%s` to rebuild it from the saved copy. Or run Suspend with --history-only to save the conversation alone. Git changes in the workspace and in the saved copy are then lost.", resume)
		}
		return l10n.Msg("This session's working directory is missing. Run `%s` to rebuild it from the saved copy.", resume)
	}
	advice := l10n.Msg("Restore the directory and try again.")
	switch {
	case explicitSuspend && saved:
		advice = l10n.Msg("Restore it or run Suspend with --history-only to save the conversation alone. Git changes in the workspace and in the saved copy are then lost.")
	case explicitSuspend:
		advice = l10n.Msg("Restore it or run Suspend with --history-only to save the conversation alone. Git changes still in the workspace are then lost.")
	}
	return missing.advice(sessionID, advice)
}

// Only the trace may name the path. Keep the host in the public message
// so someone with more than one checkout knows which machine to repair.
func (missing *missingDirectory) advice(sessionID string, remedy l10n.Message) l10n.Message {
	trace := missing.traceCommand(sessionID)
	if missing.sshHost != "" {
		return l10n.Msg("This session's working directory on %s no longer exists. %s Run `%s` on the computer that runs Mjolnir to see which directory that is.", missing.sshHost, remedy, trace)
	}
	return l10n.Msg("This session's working directory no longer exists. %s Run `%s` on the computer that runs Mjolnir to see which directory that is.", remedy, trace)
}

func (missing *missingDirectory) rawOriginRefusal(sessionID string, retry CheckpointRetry) core.Refusal {
	advice := l10n.Msg("Recreate the directory. Any earlier checkpoint was kept. There is no recorded network origin to rebuild the checkout from.")
	if retry.explicitSuspend() {
		advice = l10n.Msg("Recreate the directory. Any earlier checkpoint was kept. Without a recorded network origin, --history-only cannot rebuild the checkout.")
	}
	return core.RefusalPreconditionMsg(missing.advice(sessionID, advice))
}

// A missing origin rules out rebuilding the attached checkout from the
// conversation alone, whether or not we found an earlier copy of its Git.
func (c *Controller) missingAttachedRefusal(sessionID string, missing *missingDirectory, retry CheckpointRetry, advice l10n.Message) core.Refusal {
	if errors.Is(retry.ValidateHistoryOnlySuspend(c.State.Sessions.Index(sessionID), &c.Config, nil), errHistoryOnlyOrigin) {
		return missing.rawOriginRefusal(sessionID, retry)
	}
	return core.RefusalPreconditionMsg(missing.advice(sessionID, advice))
}

// Recreating an attached directory lets the same request go ahead, so the
// published failure supplies the retry advice.
func (c *Controller) missingCheckoutRefusal(sessionID string, missing *missingDirectory, attached bool, retry CheckpointRetry, next error) error {
	if !attached {
		return c.missingManagedCheckoutRefusal(sessionID, missing, retry, true).Wrap(next)
	}
	advice := l10n.Msg("Recreate the directory and resume the session.")
	if retry.explicitSuspend() {
		advice = l10n.Msg("Recreate the directory and resume, or run Suspend to save the conversation. If Suspend cannot keep the earlier Git changes, --history-only replaces them with the conversation alone.")
	}
	return c.missingAttachedRefusal(sessionID, missing, retry, advice).Wrap(next)
}

// missingMoveSource is the failure of a Move whose retained source cannot
// restart because its working directory is gone. The worker is stopped and
// the Move has let go of the source; finishMoveResult records the source's
// Error and the failed Move in one write, then clears the stop's records.
// Until that write, the session stays closing and the next recovery reaches
// the same decision.
type missingMoveSource struct {
	// refusal is the missing-checkout refusal.
	refusal error
	attempt *originDeltaSuspend
}

func (m *missingMoveSource) Error() string { return m.refusal.Error() }

func (m *missingMoveSource) Unwrap() error { return m.refusal }

func (c *Controller) restartAfterRefusedOriginDelta(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, capture *suspendCapture, attempt *originDeltaSuspend, previous *core.SessionRecord, errorArg error) error {
	if executor.ShutdownInterrupted() || !executor.HoldsUpgradeAdmission() {
		return errorArg
	}
	cleanup := core.NewShutdownOnly(executor)
	if err := attempt.recordRollback(errorArg); err != nil {
		return fmt.Errorf("record retained session restart: %w: %w", err, errorArg)
	}
	if *attempt.restart != alternateErrorText(errorArg) {
		errorArg = errors.New(*attempt.restart)
	}
	// A queued final sync consumed our hold. Record the veto above
	// before yielding to join any sync the actor started after failure.
	if err := capture.hold(ctx, cleanup, sessionID); err != nil {
		return fmt.Errorf("wait for live sync before rollback: %w: %w", err, errorArg)
	}
	move, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return fmt.Errorf("check for an active Move: %w: %w", err, errorArg)
	}
	clearRecords := func(reason error) error {
		if err := controllerClearSuspendRecords(attempt, executor, cleanup); err != nil && !executor.ShutdownInterrupted() {
			slog.Warn("could not clear worker suspend records", "session_id", sessionID, "failure", err)
		}
		return reason
	}
	settle := func(refusal error) error {
		if err := c.settleQuiescentSession(ctx, sessionID, executor, cleanup, refusal, core.SessionStateError); err != nil {
			return fmt.Errorf("settle stopped session: %w: %w", err, refusal)
		}
		return clearRecords(refusal)
	}
	// Losing a start reply does not mean the harness is dead. It may
	// already own a turn, or still be recovering its journal.
	reattachOnly := false
	checkWorker := func() error {
		mode, present, err := attempt.liveWorkerMode(cleanup)
		reattachOnly = present && mode == core.WorkerRunModeHarness
		return err
	}
	moving := move != nil && move.IsActive()
	probeCheckout := !attempt.alreadyQuiescent() || !attempt.attached
	if moving && probeCheckout && move.Error != nil && move.RecoverySession == nil && move.Checkpoint == nil && move.SourceSnapshot == nil {
		var missing *missingDirectory
		err := suspendResumableWork(executor, "decide Move rollback", func() error {
			var err error
			missing, err = c.missingMoveSourceDirectory(sessionID, attempt, cleanup)
			return err
		})
		if executor.ShutdownInterrupted() || !executor.HoldsUpgradeAdmission() {
			return errorArg
		}
		if err != nil {
			return fmt.Errorf("decide Move rollback: %w: %w", err, errorArg)
		}
		if missing != nil {
			if err := c.stopQuiescentWorker(ctx, sessionID, executor, cleanup); err != nil {
				return fmt.Errorf("stop retained worker: %w: %w", err, errorArg)
			}
			return &missingMoveSource{refusal: c.missingCheckoutRefusal(sessionID, missing, attempt.attached, CheckpointRetryAfterRepair, errorArg), attempt: attempt}
		}
	}
	if !moving && probeCheckout {
		var refusal error
		err := suspendResumableWork(executor, "decide suspend rollback", func() error {
			missing := c.missingCheckout(sessionID, cleanup)
			if missing == nil {
				return nil
			}
			if err := checkWorker(); err != nil || reattachOnly {
				return err
			}
			// Saved-Git and missing-origin refusals already explain the
			// missing directory and log its path for the session trace.
			reason, _ := core.RefusalOf(errorArg)
			if code, _ := reason.Code(); reason.IsFinal() || code == savedGitRefusal || errors.Is(errorArg, errHistoryOnlyOrigin) {
				refusal = errorArg
			} else {
				refusal = c.missingCheckoutRefusal(sessionID, missing, attempt.attached, capture.retry, errorArg)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("decide stop rollback: %w: %w", err, errorArg)
		}
		if refusal != nil {
			return settle(refusal)
		}
	}
	// Ordinary Resume cannot repair a Parked session. A missing managed
	// checkout therefore settled to Error above, even for a parked source.
	if attempt.alreadyQuiescent() && !reattachOnly {
		parked := c.parkQuiescentSession(ctx, sessionID, executor, cleanup, errorArg)
		if parked == nil {
			parked = controllerClearSuspendRecords(attempt, executor, cleanup)
		}
		switch {
		case parked == nil, executor.ShutdownInterrupted():
			return errorArg
		}
		return fmt.Errorf("restore parked session: %s: %w", alternateErrorText(parked), errorArg)
	}
	exec := executor
	if executor.CancellationRequested() {
		exec = cleanup
	}
	executor.NotifyNotice(l10n.Msg("Restarting the agent in the retained checkout"))
	relay, startErr := attempt.startWorker(ctx, c, admission, sessionID, exec, capture.manager, core.WorkerRunModeHarness, reattachOnly, false)(ctx)
	if startErr != nil {
		failure := fmt.Errorf("restart the retained session: %s: %w", alternateErrorText(startErr), errorArg)
		reason, _ := core.RefusalOf(startErr)
		code, _ := reason.Code()
		if !executor.HoldsUpgradeAdmission() || executor.ShutdownInterrupted() {
			return errorArg
		}
		if moving || code == core.HandoffRefusalCode || !core.UpgradeGate().IsOpen() {
			return failure
		}
		if err := suspendResumableWork(executor, "check failed suspend restart", checkWorker); err != nil {
			return fmt.Errorf("check retained worker: %w: %w", err, failure)
		}
		if reattachOnly || executor.ShutdownInterrupted() {
			return failure
		}
		var historyOnlyEligible bool
		if capture.retry.explicitSuspend() {
			if err := suspendResumableWork(executor, "check history-only suspend eligibility", func() error {
				historyOnlyEligible = capture.retry.ValidateHistoryOnlySuspend(previous, &c.Config, executor) == nil
				return nil
			}); err != nil || executor.ShutdownInterrupted() {
				return failure
			}
		}
		if !historyOnlyEligible {
			// The retained target is a Resume source in Error.
			return settle(core.RestartRefusal(sessionID, core.SessionStateError, false, true).Wrap(failure))
		}
		// Resume and --history-only replace retrying this Suspend, so the
		// refusal is final.
		return settle(core.RefusalPreconditionf("Suspend failed and the agent could not restart. Run `%s` to restart it, or run Suspend with --history-only to save the conversation alone, without its Git changes.", core.MjCommand("resume --session "+sessionID)).Final().Wrap(failure))
	}
	controllerRelayLeaseRelease(relay)
	closing := *c.State.Sessions.Index(sessionID)
	record := c.State.Sessions.IndexMut(sessionID)
	restoreRollbackState(record, previous, closeRollbackHarnessLive)
	detail := alternateErrorText(errorArg)
	record.LastCheckpointError = &detail
	record.UpdatedAt = now()
	if err := persistSessionRecordTransitionOrRestore(&c.State, sessionID, &closing, "restore retained session", store.SaveCheckpointRollback); err != nil {
		return fmt.Errorf("restart the retained session: %s: %w", alternateErrorText(err), errorArg)
	}
	return clearRecords(errorArg)
}

func (c *Controller) missingMoveSourceDirectory(sessionID string, attempt *originDeltaSuspend, cleanup core.CommandExecutor) (*missingDirectory, error) {
	missing := c.missingCheckout(sessionID, cleanup)
	if missing == nil {
		return nil, nil
	}
	mode, present, err := attempt.liveWorkerMode(cleanup)
	if err != nil || (present && mode == core.WorkerRunModeHarness) {
		return nil, err
	}
	return missing, nil
}

// Restart a retained cross-target Move source in place after tearing down
// a failed or interrupted destination (before `DestinationOwns`).
//
// Returns `Ok(true)` when the source is back in service, Running or Parked,
// and the Move has released its hold on it; `Ok(false)` when this session did
// not use `OriginDeltaSuspend` quiescence (e.g. a legacy sealed source).
func (c *Controller) restartRetainedMoveSource(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, previous *core.SessionRecord, executor core.CommandExecutor) (bool, error) {
	sessionID := operation.Selection.SessionID
	released := core.MoveMachineEvent{Kind: core.MoveMachineEventKindSourceReleased}
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return false, nil
	}
	if record.Target == nil {
		return false, nil
	}
	if err := executor.BeginResumableWork(); err != nil {
		return false, err
	}
	handedOff := errors.New("retained Move source restart was handed off")
	cleanup := core.NewShutdownOnly(executor)
	var missing *missingDirectory
	var attempt *originDeltaSuspend
	probed := func() error {
		if executor.ShutdownInterrupted() {
			return handedOff
		}
		applies, err := originDeltaSuspendApplies(c, sessionID, executor)
		if err != nil {
			return err
		}
		if !applies {
			return nil
		}
		loaded, err := originDeltaSuspendLoad(c, sessionID, executor)
		if err != nil {
			return err
		}
		if executor.ShutdownInterrupted() {
			return handedOff
		}
		attempt = &loaded
		// Releasing the source drops what the Move captured. A Move that
		// holds a copy keeps it, as the deleted directory may exist
		// nowhere else.
		if operation.RecoverySession != nil || operation.Checkpoint != nil || operation.SourceSnapshot != nil {
			return nil
		}
		generation, err := store.LoadSuspendGeneration(sessionID)
		if err != nil {
			return err
		}
		if (generation == nil || operation.Error != nil) && (!attempt.alreadyQuiescent() || !attempt.attached) {
			missing, err = c.missingMoveSourceDirectory(sessionID, attempt, cleanup)
			return err
		}
		return nil
	}()
	readmitted := executor.EndResumableWork("restart retained Move source")
	if executor.ShutdownInterrupted() {
		if readmitted != nil {
			return false, readmitted
		}
		return false, handedOff
	}
	if probed != nil {
		return false, probed
	}
	if readmitted != nil {
		return false, readmitted
	}
	if attempt == nil {
		return false, nil
	}
	if missing != nil {
		if err := c.stopQuiescentWorker(ctx, sessionID, executor, cleanup); err != nil {
			return false, err
		}
		core.MoveMachineStep(operation, released)
		return false, &missingMoveSource{refusal: c.missingCheckoutRefusal(sessionID, missing, attempt.attached, CheckpointRetryAfterRepair, nil), attempt: attempt}
	}
	if attempt.alreadyQuiescent() {
		// The source was Parked before the Move: return it to Parked
		// through the one parked-restore path, which stops any
		// checkpoint-only worker the capture launched before publishing.
		// Like the restart below, it changes only the lifecycle state of
		// the current record, whose placement the rollback already restored.
		if err := c.parkQuiescentSession(ctx, sessionID, executor, cleanup, errors.New("Move failed; source returned to Parked")); err != nil {
			return false, err
		}
		core.MoveMachineStep(operation, released)
		if err := controllerClearSuspendRecords(attempt, executor, cleanup); err != nil {
			return false, err
		}
		return true, nil
	}
	executor.NotifyNotice(l10n.Msg("Restarting the source agent in place after failed Move"))
	// The Move owns the source placement until rollback is published.
	// The session manager intentionally excludes that placement while
	// Move owns it. Prove worker readiness on the owner's connection.
	relay, err := attempt.startWorker(ctx, c, admission, sessionID, executor, nil, core.WorkerRunModeHarness, false, false)(ctx)
	if err != nil {
		return false, err
	}
	mutable := c.State.Sessions.GetMut(sessionID)
	if mutable == nil {
		dropSubagentCloseRelay(relay)
		return false, errors.New("session disappeared while restarting Move source")
	}
	closing := *mutable
	restoreRollbackState(mutable, previous, closeRollbackHarnessLive)
	mutable.UpdatedAt = now()
	if err := persistSessionRecordTransitionOrRestore(&c.State, sessionID, &closing, "restore retained Move source", store.SaveCheckpointRollback); err != nil {
		dropSubagentCloseRelay(relay)
		return false, err
	}
	controllerRelayLeaseRelease(relay)
	if cleanup := attempt.clearAfterRestart(executor); cleanup != nil {
		slog.Warn("could not clear worker suspend records after restarting Move source",
			"session_id", sessionID, "cleanup", alternateErrorText(cleanup))
	}
	core.MoveMachineStep(operation, released)
	return true, nil
}

// Resume the durable closing state after a controller restart. If the
// relay had accepted Close, wait for it and destroy through the exact
// installed checkpoint gate. If it had not, take a fresh checkpoint;
// the previously installed archive may have become stale after EOF
// released its barrier.
//
// The daemon also closes every live session this way, because it marks
// the record `Closing` before the close starts. So the fresh checkpoint's
// publication check uses `acknowledge_unpublished_work` as the caller
// sent it. A relay already sealed was checked by the close that sealed
// it, and that close can only go forward.
//
// A worker that died because its harness could not open the session is
// started again without the harness, and the close finishes from there.
// A close that then fails stops that worker, and a failed checkpoint
// leaves the session in `Error` rather than running on a worker that
// cannot run a turn (#1619).
// RecoverInterruptedCloseManaged finishes a close no person is waiting on,
// so a refusal offers no --without-checkpoint.
func (c *Controller) RecoverInterruptedCloseManaged(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	return c.RecoverInterruptedCloseManagedReserved(ctx, admission, sessionID, executor, manager, consent, beforeClose, settlement, CheckpointRetryAfterRepair, nil)
}

func (c *Controller) RecoverInterruptedCloseManagedReserved(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, retry CheckpointRetry, heldReservation *SuspendRelayReservation) (bool, error) {
	// An early return drops the reservation, which closes its lease; a lease
	// handed to the close below is taken out of it first.
	defer func() {
		if heldReservation != nil {
			heldReservation.Close()
		}
	}()
	if err := consent.Validate(); err != nil {
		return false, err
	}
	if consent.WithoutCheckpoint {
		return c.settleWithoutCheckpointAdmitted(ctx, admission, sessionID, executor, manager, consent, beforeClose, settlement, heldReservation)
	}
	return store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (bool, error) {
		return c.recoverInterruptedCloseAdmitted(ctx, admission, sessionID, executor, manager, consent, beforeClose, settlement, retry, heldReservation)
	})
}

// No final generation was recorded. Keep Closing retryable until the
// Stopped commit and leave any periodic mirror unsealed for Resume.
func (c *Controller) recoverUnpinnedClose(ctx context.Context, session *core.SessionRecord, executor core.CommandExecutor, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	id := session.ID
	selection, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
	if err != nil {
		return false, err
	}
	prerequisite, err := verifyUnpinnedClose(id, &selection, consent != nil && consent.HistoryOnly)
	if err != nil {
		return false, err
	}
	if beforeClose != nil {
		if err := beforeClose(ctx); err != nil {
			return false, err
		}
	}
	deferred, err := store.RunBlocking(ctx, id, "close from existing recovery copy", executor, func(ctx context.Context) (bool, error) {
		return c.teardownAndPersistStopped(ctx, *c.State.Sessions.Index(id), executor, prerequisite, settlement.withCheckpoint)
	})
	return c.suspendTeardownResult(id, deferred, err)
}

func verifyUnpinnedClose(id string, selection *restoreSelection, historyOnly bool) (cloneRetirementPrerequisite, error) {
	if len(selection.MissingRepositories) > 0 {
		return cloneRetirementPrerequisiteNone, terminatedSuspendPending(id, nil)
	}
	switch source := selection.Source.(type) {
	case restoreSourceNone:
		return cloneRetirementPrerequisiteNone, terminatedSuspendPending(id, selection.Failures.historyOnlyOriginFailure())
	case restoreSourceLegacyArchive:
		if err := verifyInstalledCheckpointGate(id, &source.value); err != nil {
			return cloneRetirementPrerequisiteNone, terminatedSuspendPending(id, err)
		}
		return cloneRetirementPrerequisiteForCheckpoint(&source.value), nil
	case restoreSourceMirror:
		if selection.Mirror.Manifest().HistoryOnly && !historyOnly {
			return cloneRetirementPrerequisiteNone, terminatedSuspendPending(id, errors.New("mirror history-only intent does not match the accepted checkpoint request"))
		}
	}
	return cloneRetirementPrerequisiteNone, nil
}

func terminatedSuspendPending(id string, cause error) error {
	reason := l10n.Msg("The EC2 host was terminated and no verified recovery copy is available.")
	if errors.Is(cause, errHistoryOnlyOrigin) {
		// Keep the cause without advice to repair a checkout on the lost host.
		cause = errHistoryOnlyOrigin
		reason = l10n.Msg("The EC2 host was terminated and the saved checkout has no recorded network origin to restore it from.")
	}
	refusal := core.RefusalPreconditionf("%s Run `%s` with `--yes` to keep the session without a fresh checkpoint. Work without a verified copy may be lost. To remove the session and its recovery copies, run `%s`.", reason, core.MjCommand("suspend --session "+id+" --without-checkpoint"), core.MjCommand("destroy --session "+id)).Final()
	var err error = refusal
	if cause != nil {
		err = refusal.Wrap(cause)
	}
	return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
}

// A live Closing session must still have its exact pinned generation.
// After host loss or once cleanup began, a newer verified copy can replace it.
func (c *Controller) verifyPinnedClose(session *core.SessionRecord, intent *store.SuspendGeneration, current *store.SessionMirrorRecord, terminated bool, executor core.CommandExecutor) error {
	if current == nil || current.Generation < intent.Generation ||
		(!terminated && session.State == core.SessionStateClosing && current.Generation != intent.Generation) {
		return errors.New("recovery copy changed before teardown")
	}
	use := acceptedSuspendMirror
	if terminated {
		use = portableSuspendMirror
	}
	_, err := verifyPublishedSuspendMirror(session.ID, session, &c.Config, current, intent.HistoryOnly, use, executor)
	return err
}

func (c *Controller) interruptedCleanupFailure(sessionID string, settled error) error {
	// Cleanup cannot silently discard work since an older copy; Suspend owns
	// copy selection and asks for --yes when no copy can restore the workspace.
	return core.RefusalPreconditionf(
		"The live checkpoint could not be verified. Run `%s` to keep the session with the newest copy that still verifies (pass `--yes` if no copy can restore the workspace; later work may not be restored), or `%s` to remove the session.",
		core.MjCommand("suspend --session "+sessionID+" --without-checkpoint"),
		core.MjCommand("destroy --session "+sessionID),
	).Final().Wrap(settled)
}

// The recovery itself, under the session's worker permit. Nested in
// `recover_interrupted_close_managed_reserved` in Rust (the `run_admitted`
// block).
func (c *Controller) recoverInterruptedCloseAdmitted(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, retry CheckpointRetry, heldReservation *SuspendRelayReservation) (bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return false, fmt.Errorf("unknown session %s", sessionID)
	}
	if session.State != core.SessionStateClosing && session.State != core.SessionStateDestroying {
		return false, fmt.Errorf("session %s has no interrupted close to recover", sessionID)
	}
	state, verified := session.State, session.Checkpoint
	terminated, err := SessionConfirmedTerminatedEc2(session)
	if err != nil {
		return false, err
	}
	intent, err := store.LoadSuspendGeneration(sessionID)
	if err != nil {
		return false, err
	}
	var veto bool
	if !terminated && state == core.SessionStateClosing {
		veto, err = store.LoadClosingCancelRequested(sessionID)
		if err != nil {
			return false, err
		}
	}
	capture := &suspendCapture{manager: manager, retry: retry}
	defer capture.release()
	if terminated || intent != nil || state == core.SessionStateDestroying {
		if err := capture.hold(ctx, core.NewShutdownOnly(executor), sessionID); err != nil {
			return false, err
		}
	}
	// A terminated host cannot finish the worker handshake or restart.
	// Keep the live-sync hold from source selection through teardown.
	if terminated && state == core.SessionStateClosing {
		if intent == nil {
			return c.recoverUnpinnedClose(ctx, session, executor, consent, beforeClose, settlement)
		}
		current, err := store.LoadPublishedGeneration(sessionID)
		if err != nil {
			return false, err
		}
		if err := c.verifyPinnedClose(session, intent, current, terminated, executor); err != nil {
			return false, terminatedSuspendPending(sessionID, err)
		}
		if beforeClose != nil {
			if err := beforeClose(ctx); err != nil {
				return false, err
			}
		}
		if current.Generation > intent.Generation {
			if err := store.RecordSuspendGeneration(sessionID, current.Generation, intent.HistoryOnly); err != nil {
				return false, err
			}
		}
		deferred, err := c.settleFinalGeneration(ctx, sessionID, current.Generation, executor, settlement, capture.selection.Exclusion)
		return c.suspendTeardownResult(sessionID, deferred, err)
	}
	if intent != nil {
		generation, historyOnly := intent.Generation, intent.HistoryOnly
		if state == core.SessionStateClosing && c.State.Sessions.Index(sessionID).Target != nil {
			attempt, err := originDeltaSuspendLoad(c, sessionID, executor)
			if err != nil {
				return false, err
			}
			if err := attempt.loadClosingCancellation(); err != nil {
				return false, err
			}
			if attempt.restart != nil {
				if err := attempt.promoteRestart(); err != nil {
					return false, err
				}
				if attempt.requestRecorded() {
					if err := attempt.waitForStop(ctx, executor); err != nil {
						return false, err
					}
				}
				reason := *attempt.restart
				previous := *c.State.Sessions.Index(sessionID)
				restarted := c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, &attempt, &previous, errors.New(reason))
				if c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
					restarted = withLifecycleFailureReason(restarted, sessiontypes.LifecycleFailureReasonSuspendPending)
				}
				return false, restarted
			}
		}
		current, err := store.LoadPublishedGeneration(sessionID)
		if err != nil {
			return false, err
		}
		settled := c.verifyPinnedClose(c.State.Sessions.Index(sessionID), intent, current, terminated, executor)
		if state == core.SessionStateDestroying {
			if settled != nil {
				return false, c.interruptedCleanupFailure(sessionID, settled)
			}
			if current.Generation > generation {
				generation = current.Generation
				if err := store.RecordSuspendGeneration(sessionID, generation, historyOnly); err != nil {
					return false, err
				}
			}
		} else if settled != nil {
			settled = fmt.Errorf("recovery copy failed verification: %s", alternateErrorText(settled))
		}
		var deferred bool
		if settled == nil {
			if beforeClose != nil {
				if err := beforeClose(ctx); err != nil {
					return false, err
				}
			}
			deferred, settled = c.settleFinalGeneration(ctx, sessionID, generation, executor, settlement, capture.selection.Exclusion)
		}
		if settled != nil && state == core.SessionStateClosing && c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
			previous := *c.State.Sessions.Index(sessionID)
			if !executor.HoldsUpgradeAdmission() || executor.ShutdownInterrupted() {
				return false, settled
			}
			if _, owned, err := store.RecordClosingRollback(&previous, alternateErrorText(settled)); err != nil || !owned {
				if err != nil {
					return false, err
				}
				return false, settled
			}
			attempt, err := originDeltaSuspendLoad(c, sessionID, executor)
			if err != nil {
				return false, err
			}
			workerStillRunning := false
			if !attempt.requestRecorded() && !attempt.alreadyQuiescent() {
				mode, present, err := attempt.liveWorkerMode(executor)
				if err != nil {
					return false, err
				}
				workerStillRunning = present && mode == core.WorkerRunModeHarness
			}
			if workerStillRunning {
				if historyOnly {
					relay, err := attempt.startWorker(
						ctx, c, admission, sessionID, executor, manager,
						core.WorkerRunModeHarness, true, false,
					)(ctx)
					if err != nil {
						return false, err
					}
					controllerRelayLeaseRelease(relay)
				}
				if attempt.accepted() {
					if err := attempt.clearAfterRestart(executor); err != nil {
						return false, fmt.Errorf("clear unstarted stop acceptance: %w", err)
					}
				}
				record := c.State.Sessions.GetMut(sessionID)
				applyCloseCheckpointFailure(record, &previous, settled, now(), nil, closeRollbackHarnessLive)
				return false, c.persistFailedCheckpointStateOrRestore(sessionID, &previous, settled)
			}
			restarted := c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, &attempt, &previous, settled)
			reason := sessiontypes.LifecycleFailureReasonCleanup
			if c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
				reason = sessiontypes.LifecycleFailureReasonSuspendPending
			}
			return false, withLifecycleFailureReason(restarted, reason)
		}
		if settled != nil {
			return false, withLifecycleFailureReason(settled, sessiontypes.LifecycleFailureReasonCleanup)
		}
		return deferred, nil
	}
	if state == core.SessionStateDestroying {
		if verified == nil {
			return false, errors.New("destroying session has no verified checkpoint")
		}
		if beforeClose != nil {
			if err := beforeClose(ctx); err != nil {
				return false, err
			}
		}
		deferred, err := c.destroyAfterVerifiedCheckpoint(ctx, sessionID, verified, executor, settlement)
		if err != nil {
			return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
		}
		return deferred, nil
	}
	if state != core.SessionStateClosing {
		return false, fmt.Errorf("session %s has no relay close to recover", sessionID)
	}
	if settlement.IsSuspendLike() {
		if err := c.ensureSuspendTargetRunning(ctx, admission, sessionID, executor); err != nil {
			return false, err
		}
	}
	cancelled := executor.CancellationRequested() && !executor.ShutdownInterrupted()
	cleanup := core.NewShutdownOnly(executor)
	// A durable acceptance identifies a final sync. Older Closing intents
	// may have sealed the relay without one and must first ask its state.
	if (veto || consent.HistoryOnly || consent.WithoutCheckpoint || beforeClose != nil || session.StateBeforeClose() == core.SessionStateParked) && session.Target != nil {
		reader := executor
		if cancelled {
			reader = cleanup
		}
		attempt, err := originDeltaSuspendLoad(c, sessionID, reader)
		if err != nil {
			if settlement.IsSuspendLike() {
				err = withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
			}
			return false, err
		}
		// The daemon can exit between a Parked owner's Closing intent and the
		// target's ACCEPTED. Finish that acceptance with the parked identity,
		// replacing a stale live one left from before the session parked.
		if session.StateBeforeClose() == core.SessionStateParked && !attempt.alreadyQuiescent() {
			pending := func(err error) error {
				if settlement.IsSuspendLike() {
					return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
				}
				return err
			}
			if attempt.accepted() {
				if err := attempt.reconcileAcceptancePolicy(reader, core.SessionStateParked, settlement.IsSuspendLike()); err != nil {
					return false, pending(err)
				}
			}
			if !attempt.accepted() {
				if err := attempt.accept(cleanup, true, settlement.IsSuspendLike()); err != nil {
					return false, pending(err)
				}
			}
		}
		if err := attempt.loadClosingCancellation(); err != nil {
			return false, err
		}
		if err := attempt.promoteRestart(); err != nil {
			return false, err
		}
		if attempt.alreadyQuiescent() || attempt.accepted() {
			return c.suspendSessionControlledWithManager(ctx, admission, sessionID, executor, manager, nil, SourceTargetDispositionDestroy, consent, beforeClose, takeReservationLease(heldReservation), capture, settlement, retry)
		}
	}
	// Legacy recovery can reopen a relay or tear down a sealed target
	// without entering the regular capture.
	if err := capture.hold(ctx, cleanup, sessionID); err != nil {
		return false, err
	}
	started := time.Now()
	phase := "wait for session actor"
	frontier := "None"
	if verified != nil {
		frontier = fmt.Sprintf("Some(%d)", verified.EventFrontier)
	}
	slog.Info("recovering suspension: asking the worker whether its relay was sealed",
		"session_id", sessionID, "state", state, "checkpoint_frontier", frontier)
	var relay controllerRelayLease
	var execution core.RelayExecutionState
	var connectErr error
	if heldReservation != nil {
		held := takeReservationLease(heldReservation)
		snapshot, err := controllerRelayLeaseConnectionMut(&held).Sync(ctx)
		if err == nil {
			relay, execution = held, snapshot.Operational.Get().Execution
		} else {
			dropSubagentCloseRelay(held)
			connectErr = err
		}
	} else {
		relay, execution, connectErr = readCloseRecoveryRelay(ctx, manager, admission, sessionID, &phase)
	}
	// Whatever the close does not hand on or release is dropped.
	defer func() {
		if relay != nil {
			dropSubagentCloseRelay(relay)
		}
	}()
	if connectErr != nil {
		slog.Warn("suspension could not query its worker",
			"session_id", sessionID, "phase", phase, "elapsed_ms", time.Since(started).Milliseconds(),
			"error", alternateErrorText(connectErr))
		probe := c.diagnoseSuspensionWorker(ctx, sessionID, phase)
		// Only a worker proved dead, whose own exit record says its
		// harness could not open the session, is started again here.
		// Anything else keeps its target and checkpoint untouched.
		failure := workerstaging.ReportStartupFailure(sessionID, suspensionReopenFailure(probe, connectErr))
		if failure == nil && probe != nil && probe.Holder != "" {
			return false, withLifecycleFailureReason(fmt.Errorf("cannot tell this launch's records from a previous launch's; destroy the session if it cannot be recovered: %w", connectErr), sessiontypes.LifecycleFailureReasonWorkerContact)
		}
		if failure == nil {
			return false, withLifecycleFailureReason(
				fmt.Errorf("%s while recovering an interrupted stop: %w", phase, connectErr),
				sessiontypes.LifecycleFailureReasonWorkerContact,
			)
		}
		reopened, reopenedExecution, err := func() (controllerRelayLease, core.RelayExecutionState, error) {
			reopened, err := c.reopenClosingRelayWithoutHarness(ctx, admission, sessionID, executor, manager, failure)
			if err != nil {
				return nil, "", err
			}
			snapshot, err := controllerRelayLeaseConnectionMut(&reopened).Sync(ctx)
			if err != nil {
				dropSubagentCloseRelay(reopened)
				return nil, "", err
			}
			return reopened, snapshot.Operational.Get().Execution, nil
		}()
		if err != nil {
			return false, withLifecycleFailureReason(
				fmt.Errorf("start the worker without its harness, which failed to open: %s: %w", failure.Error(), err),
				sessiontypes.LifecycleFailureReasonWorkerContact,
			)
		}
		relay, execution, capture.harnessFailure = reopened, reopenedExecution, failure
	}
	slog.Info("suspension recovery read the worker's execution state",
		"session_id", sessionID, "execution", execution, "elapsed_ms", time.Since(started).Milliseconds())
	if consent.WithoutCheckpoint && (execution == core.RelayExecutionStateIdle || execution == core.RelayExecutionStateRunning) {
		// Rejection owns cleanup even if this daemon reopened the relay.
		return false, c.rejectUnsealedClose(ctx, session, &relay, executor, capture.harnessFailure, ErrCloseCancelledBeforeCommit)
	}
	closed, closeErr := func() (bool, error) {
		// Legacy sealed-intent compatibility branch (removable only once
		// the upgrade floor guarantees no older daemon could have left a
		// sealed legacy Closing intent; also serves crashes after seal on
		// the current release): wait out Closing and complete teardown from
		// the already-installed verified checkpoint without any new export.
		switch execution {
		case core.RelayExecutionStateClosed:
		case core.RelayExecutionStateClosing:
			closing := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageClosing})
			wait := waitForRelayClosed(ctx, controllerRelayLeaseConnectionMut(&relay))
			closing.End()
			if wait != nil {
				if settlement.IsSuspendLike() {
					return false, withLifecycleFailureReason(wait, sessiontypes.LifecycleFailureReasonSuspendPending)
				}
				return false, wait
			}
		case core.RelayExecutionStateIdle, core.RelayExecutionStateRunning:
			moved := relay
			relay = nil
			return c.suspendSessionControlledWithManager(
				ctx, admission, sessionID, executor, manager, nil,
				SourceTargetDispositionDestroy, consent, beforeClose, moved,
				capture, settlement, retry,
			)
		}
		controllerRelayLeaseRelease(relay)
		relay = nil
		if settlement.IsSuspendLike() {
			return c.finishObservedSealedSuspend(ctx, sessionID, verified, executor, settlement)
		}
		if verified == nil {
			return false, errors.New("closed relay has no verified checkpoint")
		}
		// The relay is sealed already, so this close can only go forward.
		if beforeClose != nil {
			if err := beforeClose(ctx); err != nil {
				return false, err
			}
		}
		deferred, err := c.destroyAfterVerifiedCheckpoint(ctx, sessionID, verified, executor, settlement)
		if err != nil {
			return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
		}
		return deferred, nil
	}()
	if closeErr != nil && capture.harnessFailure != nil && !isCheckpointWorkerRequest(ctx, sessionID, closeErr) {
		if err := capture.hold(ctx, cleanup, sessionID); err != nil {
			return false, fmt.Errorf("wait for live sync before cleanup: %w: %w", err, closeErr)
		}
		// The worker started without its harness existed only to finish
		// this close. Left running, a Resume would adopt it instead of
		// starting the harness again, and a running record would point at
		// a worker that cannot run a turn.
		c.stopWorkerStartedWithoutHarness(ctx, sessionID, executor)
	}
	return closed, closeErr
}

// Stop the worker a close started without its harness, once the close
// has failed. Failing to stop it does not change the close's outcome; it
// is reported here.
func (c *Controller) stopWorkerStartedWithoutHarness(ctx context.Context, sessionID string, executor core.CommandExecutor) {
	stopped := func() error {
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return err
		}
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return err
		}
		return workerstaging.StopWorker(owner, executor, &backend, workerRoot)
	}()
	if stopped != nil {
		slog.Warn("could not stop the worker a failed close started without its harness; "+
			"a Resume may attach to it instead of starting the harness",
			"session_id", sessionID, "error", alternateErrorText(stopped))
	}
}

// Start a closing session's worker again without its harness, so the
// close can ask its relay whether it was sealed and checkpoint it if not.
//
// The worker died because its harness could not open the session, and
// starting that harness again would only repeat the failure (#1619). A
// close needs only the relay journal and the files on the target, as a
// checkpoint whose restarted harness did not come back does (R4-3).
func (c *Controller) reopenClosingRelayWithoutHarness(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, failure *core.WorkerHarnessStartupFailure) (controllerRelayLease, error) {
	slog.Warn("the closing session's harness failed to open; finishing the close without it",
		"session_id", sessionID, "failure", failure.Error())
	executor.NotifyNotice(l10n.Msg("Saving the session without starting its harness, which failed to open: %s", failure.Error()))
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	plan, err := targets.ReconnectPlan(&backend, sessionID)
	if err != nil {
		return nil, err
	}
	if len(plan.Commands) == 0 {
		return nil, errors.New("reconnect plan is empty")
	}
	reconnect := plan.Commands[0]
	connection, err := c.restartWorkerForCheckpointOnly(ctx, sessionID, executor, &backend, workerRoot, &reconnect)
	if err != nil {
		return nil, err
	}
	return adoptRestartedCheckpointRelay(ctx, admission, sessionID, manager, connection)
}

// suspensionReopenFailure requires launch-bound evidence before reopening.
func suspensionReopenFailure(probe *workerstaging.WorkerProbe, connectErr error) *core.WorkerHarnessStartupFailure {
	if probe == nil || probe.Holder != "" || probe.Alive() || !sessionruntime.WorkerConnectNeedsRestart(connectErr) || probe.Exit == nil {
		return nil
	}
	return probe.Exit.HarnessFailedToOpen()
}

// A missing socket does not establish worker death or a safe checkpoint
// cut. Gather its own records and process state without changing either,
// and return them for the caller to judge.
func (c *Controller) diagnoseSuspensionWorker(ctx context.Context, sessionID string, phase string) *workerstaging.WorkerProbe {
	var probe *workerstaging.WorkerProbe
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		err = fmt.Errorf("resolve the retained worker: %w", err)
	} else {
		// A diagnosis reports; it never installs or waits on the store.
		bounded := core.NewBoundedProcessExecutor(5 * time.Second)
		probe, err = workerstaging.DiagnoseWorkerEvidence(&bounded, &backend, workerRoot, sessionID)
	}
	if err != nil {
		slog.Warn("suspension failure worker diagnostic was unavailable; worker state remains unknown",
			"session_id", sessionID, "phase", phase, "error", alternateErrorText(err))
		if workerstaging.WindowsHost(&backend) != nil {
			return &workerstaging.WorkerProbe{Holder: "unknown", EvidenceError: err.Error()}
		}
		return nil
	}
	step, _ := probe.Step()
	slog.Warn("suspension failure worker diagnostic",
		"session_id", sessionID, "phase", phase, "worker_pids", probe.Pids,
		"worker_startup_step", step, "worker_state", probe.String())
	return probe
}

// Record that an in-flight lifecycle state has no operation left to
// finish it, so the session stops waiting for one.
//
// The state is re-checked against the freshly loaded record, because the
// caller decided what to reconcile from a startup snapshot. Returns
// whether anything changed.
func (c *Controller) FailInterruptedLifecycle(sessionID string, cause string) (bool, error) {
	return c.failInterruptedLifecycleWith(sessionID, cause, store.SaveLifecycleSession)
}

func (c *Controller) failInterruptedLifecycleWith(sessionID string, cause string, persist func(*core.SessionRecord) error) (bool, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return false, nil
	}
	if _, interrupted := InterruptedLifecycleCause(current); !interrupted {
		if current.State != core.SessionStateDisconnected {
			return false, nil
		}
		pending, err := store.HasSessionCreateIntent(sessionID)
		if err != nil || !pending {
			return false, err
		}
	}
	previous := *current
	record := c.State.Sessions.GetMut(sessionID)
	record.State = core.SessionStateError
	record.UpdatedAt = now()
	record.LastError = &cause
	if err := persistSessionRecordTransitionOrRestore(
		&c.State,
		sessionID,
		&previous,
		"persist the failure of an interrupted lifecycle state",
		persist,
	); err != nil {
		return false, err
	}
	return true, nil
}

// Record that a live session's harness never became usable, so a driver
// can close it and provision a replacement instead of waiting on a
// session that will never take a prompt (#1090).
//
// Only a record that still looks exactly as the daemon observed it is
// failed: a lifecycle operation that started after the observation owns
// the session, and its own outcome must not be overwritten by this one.
// Returns whether the report was handled. A seeded child can stay live.
func (c *Controller) FailUnreadySession(sessionID string, cause string, observedState core.SessionState, observedUpdatedAt string) (bool, error) {
	if record := c.State.Sessions.GetShared(sessionID); record != nil {
		cause = launchFailureText(&c.Config, record, cause, "resume the session in its existing environment")
	}
	record, err := store.FailUnreadySession(sessionID, cause, observedState, observedUpdatedAt)
	if err != nil {
		return false, fmt.Errorf("persist a session whose harness never became usable: %w", err)
	}
	if record == nil {
		return false, nil
	}
	c.State.Sessions.Insert(sessionID, *record)
	return true, nil
}

// Publish a safe lifecycle failure even if a previous internal error exists.
// Detailed diagnostics belong in logs; the stored outcome must be visible
// on all control surfaces. Reports whether the session still exists.
func (c *Controller) RecordFailedClose(sessionID string, kind core.SessionFailureKind, cause l10n.Message, reason *sessiontypes.LifecycleFailureReason) (bool, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return false, nil
	}
	// The supervisor logs the detailed failure. Always publish this safe
	// outcome, including when an older raw error was already recorded.
	record := *current
	record.SetLastFailureWords(kind, cause)
	record.UpdatedAt = now()
	// The writer decides from the durable close owner in the same
	// transaction as failure publication; admission may have been refused.
	saved, err := store.SaveFailedClose(&record, reason != nil && *reason == sessiontypes.LifecycleFailureReasonSuspendPending)
	if err != nil {
		return false, fmt.Errorf("persist the reason a close did not finish: %w", err)
	}
	c.State.Sessions.Insert(sessionID, saved)
	return true, nil
}

// Forget only the public lifecycle failure observed at turn start. Raw
// errors and failures recorded after that observation are left alone.
func (c *Controller) ClearRecordedLifecycleFailure(sessionID string, recordedError string) (bool, error) {
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return false, nil
	}
	if public, ok := record.PublicError(); !ok || public != recordedError {
		return false, nil
	}
	updatedAt := now()
	cleared, err := store.ClearRecordedLifecycleFailure(record, updatedAt)
	if err != nil {
		return false, err
	}
	if !cleared {
		return false, nil
	}
	mutable := c.State.Sessions.GetMut(sessionID)
	mutable.LastError = nil
	mutable.UpdatedAt = updatedAt
	return true, nil
}

// Close a session that has nothing to checkpoint.
// Suspend a session without taking a fresh checkpoint:
//  1. Verify any existing checkpoint first. If verified, keep it as the
//     Resume source; if missing or corrupt, clear it so it is never
//     presented as a Resume source.
//  2. Stop worker and environment with best-effort cleanup (completes with
//     warnings if the target is unreachable; respects cancellation).
//  3. Keep the session record, history, and verified checkpoint (if any),
//     preserving `target` if cleanup failed or was deferred, and settle as `Stopped`.
func (c *Controller) SuspendWithoutCheckpoint(ctx context.Context, sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, guard *core.ProjectMemorySyncGuard) (SuspendWithoutCheckpointOutcome, error) {
	return c.StopWithoutCheckpoint(ctx, sessionID, confirmNoCheckpoint, executor, SuspendSettlementSuspend, guard)
}

func (c *Controller) StopWithoutCheckpoint(ctx context.Context, sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, settlement SuspendSettlement, syncExclusion *core.ProjectMemorySyncGuard) (SuspendWithoutCheckpointOutcome, error) {
	return c.suspendWithoutCheckpointWith(ctx, sessionID, confirmNoCheckpoint, executor, settlement.IsSuspendLike(), settlement.withoutCheckpoint)
}

func (c *Controller) EnsureWithoutCheckpointAllowed(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	_, err := c.verifyExistingCheckpointForWithoutCheckpoint(sessionID, confirmNoCheckpoint, executor)
	return err
}

func (c *Controller) verifyExistingCheckpointForWithoutCheckpoint(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor) (cloneRetirementPrerequisite, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return cloneRetirementPrerequisiteNone, fmt.Errorf("unknown session %s", sessionID)
	}
	if !session.State.IsActive() {
		return cloneRetirementPrerequisiteNone, fmt.Errorf("session %s is already inactive", sessionID)
	}
	verifying := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageVerifying})
	defer verifying.End()
	selection, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
	if err != nil {
		return cloneRetirementPrerequisiteNone, err
	}
	hasVerifiedSource := workspaceRecoveryTimestamp(&selection) != nil
	clonePrerequisite := cloneRetirementPrerequisiteNone
	if source, ok := selection.Source.(restoreSourceLegacyArchive); ok && hasVerifiedSource {
		clonePrerequisite = cloneRetirementPrerequisiteForCheckpoint(&source.value)
	}
	if !hasVerifiedSource && !confirmNoCheckpoint {
		return cloneRetirementPrerequisiteNone, core.RefusalPreconditionf(
			"No verified checkpoint exists for this session. If you stop it without a checkpoint, you cannot resume it. Confirm explicitly (CLI: pass --yes) to proceed.",
		).Final()
	}
	return clonePrerequisite, nil
}

func (c *Controller) suspendWithoutCheckpointWith(ctx context.Context, sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, deleteKeep bool, persist func(*core.SessionRecord) error) (SuspendWithoutCheckpointOutcome, error) {
	clonePrerequisite, err := c.verifyExistingCheckpointForWithoutCheckpoint(sessionID, confirmNoCheckpoint, executor)
	if err != nil {
		return SuspendWithoutCheckpointOutcome{}, err
	}
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return SuspendWithoutCheckpointOutcome{}, fmt.Errorf("unknown session %s", sessionID)
	}
	session := *current
	return store.RunBlocking(ctx, sessionID, "suspend without checkpoint", executor, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		owns, known := c.State.OwnsEnvironment(sessionID)
		if !known {
			return SuspendWithoutCheckpointOutcome{}, errors.New("session has no environment binding")
		}
		inheritedRuntime, err := effectiveRuntimeBeforeTeardown(&session)
		if err != nil {
			return SuspendWithoutCheckpointOutcome{}, err
		}
		deferred, tearDownErr := teardownStoppingSession(ctx, &session, &c.Config, executor, owns, clonePrerequisite)
		cleanupFailed := false
		var warnings []l10n.Message
		if tearDownErr != nil {
			if executor.CancellationRequested() {
				return SuspendWithoutCheckpointOutcome{}, tearDownErr
			}
			slog.Warn("best-effort target cleanup failed during suspend without checkpoint",
				"session_id", sessionID, "target_id", session.TargetTemplateID, "error", alternateErrorText(tearDownErr))
			deferred = false
			cleanupFailed = true
			warnings = []l10n.Message{l10n.Msg(
				"Cleanup on target %s failed while stopping session %s without a fresh checkpoint. Resources may remain. See the daemon logs for details.",
				session.TargetTemplateID, sessionID)}
		}
		record := c.State.Sessions.GetMut(sessionID)
		record.State = core.SessionStateStopped
		if !deferred && !cleanupFailed {
			record.Target = nil
			if record.TargetRuntime == nil {
				record.TargetRuntime = inheritedRuntime
			}
		}
		record.UpdatedAt = now()
		record.LastError = nil
		record.LastCheckpointError = nil
		if err := persistSessionRecordTransitionOrRestore(
			&c.State,
			sessionID,
			&session,
			"persist stopped state without a fresh checkpoint",
			persist,
		); err != nil {
			return SuspendWithoutCheckpointOutcome{}, err
		}
		return SuspendWithoutCheckpointOutcome{Deferred: deferred, Warnings: warnings}, nil
	})
}

func (c *Controller) recordInterruptedClose(sessionID string, errorArg error) error {
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		panic("interrupted close session disappeared")
	}
	applyInterruptedCloseError(record, errorArg, now())
	return c.persistSessionState(sessionID)
}

// Execute cleanup only after the close state machine has installed a
// verified checkpoint on the record.
func (c *Controller) finishObservedSealedSuspend(ctx context.Context, sessionID string, verified *core.CheckpointMetadata, executor core.CommandExecutor, settlement SuspendSettlement) (bool, error) {
	// Close was accepted only after before_close had completed. Replaying
	// that callback cannot change the seal's authority to finish cleanup.
	var deferred bool
	var err error
	switch {
	case verified == nil:
		err = errors.New("sealed relay has no verified checkpoint")
	case executor.CancellationRequested() && !executor.ShutdownInterrupted():
		deferred, err = c.destroyAfterVerifiedCheckpoint(ctx, sessionID, verified, core.NewShutdownOnly(executor), settlement)
	default:
		deferred, err = c.destroyAfterVerifiedCheckpoint(ctx, sessionID, verified, executor, settlement)
	}
	return c.suspendTeardownResult(sessionID, deferred, err)
}

func (c *Controller) suspendTeardownResult(sessionID string, deferred bool, err error) (bool, error) {
	if err == nil {
		return deferred, nil
	}
	reason := sessiontypes.LifecycleFailureReasonCleanup
	if c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
		reason = sessiontypes.LifecycleFailureReasonSuspendPending
	}
	return false, withLifecycleFailureReason(err, reason)
}

// Clear the controller snapshot's archive after the seal deleted its row.
func (c *Controller) recoveryRetired(id string) {
	c.State.Sessions.GetMut(id).Checkpoint = nil
}

func (c *Controller) destroyAfterVerifiedCheckpoint(ctx context.Context, sessionID string, verified *core.CheckpointMetadata, executor core.CommandExecutor, settlement SuspendSettlement) (bool, error) {
	return c.destroyAfterVerifiedSourceWith(ctx, sessionID, verifiedSuspendSourceArchive{value: verified}, executor, settlement.withCheckpoint, settlement.IsSuspendLike())
}

func (c *Controller) verifySuspendGeneration(sessionID string, generation int64, executor core.CommandExecutor) (archiveVerdict, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return archiveVerdict{}, fmt.Errorf("unknown session %s", sessionID)
	}
	intent, err := store.LoadSuspendGeneration(sessionID)
	if err != nil {
		return archiveVerdict{}, err
	}
	if intent == nil {
		return archiveVerdict{}, fmt.Errorf("refusing to destroy session %s: checkpoint generation intent is missing", sessionID)
	}
	mirror, err := store.LoadPublishedGeneration(sessionID)
	if err != nil {
		return archiveVerdict{}, err
	}
	if mirror == nil || mirror.Generation != generation || intent.Generation != generation {
		return archiveVerdict{}, errors.New("refusing to destroy session: checkpoint generation is stale or no longer published")
	}
	verdict, err := verifyPublishedSuspendMirror(sessionID, session, &c.Config, mirror, intent.HistoryOnly, acceptedSuspendMirror, executor)
	if err != nil {
		return archiveVerdict{}, fmt.Errorf("checkpoint mirror failed verification before teardown: %w", err)
	}
	return verdict, nil
}

// Finish an interrupted Move capture without reopening its source harness.
func (c *Controller) recoverMoveFinalCapture(ctx context.Context, admission *core.SessionAdmission, sessionID string, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	intent, err := store.LoadSuspendGeneration(sessionID)
	if err != nil {
		return err
	}
	if intent == nil {
		return errors.New("Move generation intent is missing")
	}
	generation := intent.Generation
	var attempt originDeltaSuspend
	var present bool
	rollback := operation.Error
	err = suspendResumableWork(executor, "read Move source stop", func() error {
		loaded, err := loadMoveSuspend(c, sessionID, executor)
		if err != nil {
			return err
		}
		attempt = loaded
		if rollback != nil {
			attempt.restart = rollback
		}
		if attempt.restart != nil {
			return nil
		}
		receipt, ok, err := attempt.receipt(executor)
		if err == nil && ok {
			present = true
			attempt.restart = receipt.Error
		}
		return err
	})
	if err != nil {
		return err
	}
	attempt.move = operation
	capture := &suspendCapture{manager: manager}
	defer capture.release()
	if recovery := core.SourceCutMachineRecoveryOf(attempt.restart); recovery.Rollback {
		if err := attempt.promoteRestart(); err != nil {
			return err
		}
		if attempt.requestRecorded() {
			if err := attempt.waitForStop(ctx, executor); err != nil {
				return err
			}
		}
		previous := *c.State.Sessions.Index(sessionID)
		return c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, &attempt, &previous, errors.New(recovery.Reason))
	}
	if err := capture.hold(ctx, executor, sessionID); err != nil {
		return err
	}
	if _, err := c.verifySuspendGeneration(sessionID, generation, executor); err != nil {
		return err
	}
	parked := attempt.alreadyQuiescent()
	clean := !parked && present
	if !core.SourceCutMachineRecoveryQuiescence(parked, clean) {
		return errors.New("Move source quiescence cannot be verified; retaining the source")
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return err
	}
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	err = workerstaging.StopWorker(owner, executor, &backend, root)
	if err := executor.EndResumableWork("record recovered Move worker stop"); err != nil {
		return err
	}
	if err != nil {
		return err
	}
	source := *c.State.Sessions.Index(sessionID)
	if parked {
		source.State = core.SessionStateParked
	} else {
		source.State = core.SessionStateClosing
	}
	if err := saveMoveSourceCut(operation, &source); err != nil {
		return c.restartAfterRefusedOriginDelta(ctx, admission, sessionID, executor, capture, &attempt, &source, err)
	}
	return nil
}

func saveMoveSourceCut(operation *core.MoveOperation, source *core.SessionRecord) error {
	cut := *operation
	cut.RecoverySession = source
	cut.Checkpoint = nil
	cut.SourceSnapshot = nil
	cut.UpdatedAt = now()
	if err := store.SaveMoveSourceCut(&cut); err != nil {
		return err
	}
	*operation = cut
	return nil
}

func (c *Controller) destroyAfterVerifiedGeneration(ctx context.Context, sessionID string, generation int64, executor core.CommandExecutor, settlement SuspendSettlement, syncExclusion *core.ProjectMemorySyncGuard) (bool, error) {
	return c.destroyAfterVerifiedSourceWith(ctx, sessionID, verifiedSuspendSourceMirror{value: generation, settlement: settlement}, executor, nil, settlement.IsSuspendLike())
}

func (c *Controller) settleFinalGeneration(ctx context.Context, sessionID string, generation int64, executor core.CommandExecutor, settlement SuspendSettlement, syncExclusion *core.ProjectMemorySyncGuard) (bool, error) {
	return c.destroyAfterVerifiedGeneration(ctx, sessionID, generation, executor, settlement, syncExclusion)
}

func (c *Controller) DestroyAfterVerifiedCheckpointWith(ctx context.Context, sessionID string, verified *core.CheckpointMetadata, executor core.CommandExecutor, persist func(*core.SessionRecord) error) (bool, error) {
	return c.destroyAfterVerifiedSourceWith(ctx, sessionID, verifiedSuspendSourceArchive{value: verified}, executor, persist, true)
}

func (c *Controller) destroyAfterVerifiedSourceWith(ctx context.Context, sessionID string, verified verifiedSuspendSource, executor core.CommandExecutor, persist func(*core.SessionRecord) error, deleteKeep bool) (bool, error) {
	return store.RunBlocking(ctx, sessionID, "destroy after verified checkpoint with", executor, func(ctx context.Context) (bool, error) {
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return false, fmt.Errorf("unknown session %s", sessionID)
		}
		session := *current
		if session.State != core.SessionStateClosing && session.State != core.SessionStateDestroying {
			return false, fmt.Errorf("refusing to destroy session %s: it is not closing or destroying", sessionID)
		}
		switch verified := verified.(type) {
		case verifiedSuspendSourceArchive:
			// Rust compares the records with `PartialEq`.
			if !reflect.DeepEqual(session.Checkpoint, verified.value) {
				return false, fmt.Errorf("refusing to destroy session %s: verified checkpoint gate is stale", sessionID)
			}
		case verifiedSuspendSourceMirror:
			verdict, err := c.verifySuspendGeneration(sessionID, verified.value, executor)
			cleanup := core.SourceCutMachineCleanupOf(err,
				func(err error) error { return err },
			)
			if cleanup.Refuse {
				return false, cleanup.Error
			}
			// The seal is the only place a legacy archive is retired. It
			// keeps the archive whenever it cannot show the mirror replaces it.
			retire := store.RecoveryRetirement{OnCommit: c.recoveryRetired}
			if verdict.retires() {
				retire.Archive = current.Checkpoint
			} else {
				slog.Debug("keeping the legacy archive at the suspend seal", "session_id", sessionID, "reason", verdict.kept.Error())
			}
			persist = verified.settlement.sealing(retire)
		}
		if session.State == core.SessionStateClosing {
			record := c.State.Sessions.GetMut(sessionID)
			record.State = core.SessionStateDestroying
			record.UpdatedAt = now()
			record.LastError = nil
			if err := persistSessionRecordTransitionOrRestore(
				&c.State,
				sessionID,
				&session,
				"persist destroying state before target cleanup",
				persist,
			); err != nil {
				return false, err
			}
		}

		current = c.State.Sessions.GetShared(sessionID)
		if current == nil {
			panic("destroying session disappeared")
		}
		destroying := *current
		if err := func() error {
			verifying := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageVerifying})
			defer verifying.End()
			if archive, ok := verified.(verifiedSuspendSourceArchive); ok {
				return verifyInstalledCheckpointGate(sessionID, archive.value)
			}
			return nil
		}(); err != nil {
			return false, err
		}
		var prerequisite cloneRetirementPrerequisite
		switch verified := verified.(type) {
		case verifiedSuspendSourceArchive:
			prerequisite = cloneRetirementPrerequisiteForCheckpoint(verified.value)
		case verifiedSuspendSourceMirror:
			slog.Debug("tearing down verified suspend generation", "generation", verified.value)
			prerequisite = cloneRetirementPrerequisiteNone
		}
		deferred, err := c.teardownAndPersistStopped(ctx, destroying, executor, prerequisite, persist)
		if err != nil {
			return false, err
		}
		if _, mirror := verified.(verifiedSuspendSourceMirror); mirror {
			if err := core.ReachTestHook("live_suspend_seal_committed"); err != nil {
				return false, err
			}
		}
		return deferred, nil
	})
}

func effectiveRuntimeBeforeTeardown(session *core.SessionRecord) (*core.TargetRuntimeSettings, error) {
	if session.TargetRuntime != nil || session.Target == nil {
		return nil, nil
	}
	runtime, err := EffectiveSessionTargetRuntime(session)
	if err != nil || runtime == nil {
		return nil, err
	}
	copyRuntime := *runtime
	return &copyRuntime, nil
}

func (c *Controller) teardownAndPersistStopped(ctx context.Context, previous core.SessionRecord, executor core.CommandExecutor, prerequisite cloneRetirementPrerequisite, persist func(*core.SessionRecord) error) (bool, error) {
	sessionID := previous.ID
	owns, known := c.State.OwnsEnvironment(sessionID)
	if !known {
		return false, errors.New("session has no environment binding")
	}
	inheritedRuntime, err := effectiveRuntimeBeforeTeardown(&previous)
	if err != nil {
		return false, err
	}
	deferred, err := teardownStoppingSession(ctx, &previous, &c.Config, executor, owns, prerequisite)
	if err != nil {
		return false, err
	}
	record := c.State.Sessions.GetMut(sessionID)
	record.State = core.SessionStateStopped
	if !deferred {
		record.Target = nil
		if record.TargetRuntime == nil {
			record.TargetRuntime = inheritedRuntime
		}
	}
	record.UpdatedAt = now()
	record.LastError = nil
	if err := persistSessionRecordTransitionOrRestore(
		&c.State,
		sessionID,
		&previous,
		"persist stopped state after target cleanup",
		persist,
	); err != nil {
		return false, err
	}
	return deferred, nil
}

// checkoutKeptError is a deferred cleanup's refusal to retire a checkout that
// no verified recovery copy covers. The cleanup records it as
// core.SessionFailureDeferredCleanupKeptCheckout.
type checkoutKeptError struct{ reason string }

func (e checkoutKeptError) Error() string { return checkoutKeptFailure + e.reason }

// checkoutKeptFailure begins the text of a checkoutKeptError. A daemon older
// than core.SessionFailureDeferredCleanupKeptCheckout recorded that text as a
// plain core.SessionFailureDeferredCleanup, and DeferredCleanupFailureUnchanged
// still recognizes such a stored row.
const checkoutKeptFailure = "deferred target cleanup kept the checkout: "

// stoppedCleanupRoute is what the deferred cleanup of a stopped session's
// target does, decided before any command runs.
type stoppedCleanupRoute int

const (
	// stoppedCleanupBorrower stops a borrower's own worker; the checkout
	// belongs to the owner.
	stoppedCleanupBorrower stoppedCleanupRoute = iota
	// stoppedCleanupReclaimed finds the owned environment already reclaimed,
	// with no managed worktree left to retire.
	stoppedCleanupReclaimed
	// stoppedCleanupRetire retires the target, which needs a verified
	// recovery copy of the checkout unless the placement is confirmed lost.
	stoppedCleanupRetire
)

// stoppedCleanupRouteOf is the route the deferred cleanup takes for a session.
// The cleanup and StoppedCheckoutKept both ask it, so they agree on which
// targets need a recovery copy or confirmed discard before retirement.
func (c *Controller) stoppedCleanupRouteOf(sessionID string) (route stoppedCleanupRoute, environment *store.EnvironmentRecord, known bool, err error) {
	owns, known := c.State.OwnsEnvironment(sessionID)
	if known && !owns {
		return stoppedCleanupBorrower, nil, known, nil
	}
	environment, err = store.SessionEnvironment(sessionID)
	if err != nil {
		return stoppedCleanupRetire, nil, known, err
	}
	if environment != nil && environment.OwnerSessionID == sessionID && environment.Phase == store.EnvironmentPhaseReclaimed && environment.Placement.ManagedWorktree == nil {
		return stoppedCleanupReclaimed, environment, known, nil
	}
	return stoppedCleanupRetire, environment, known, nil
}

// StoppedCheckoutKept reports whether a stopped session's target may still
// hold the only complete copy of the work. Cleanup keeps that checkout
// unless a verified copy covers it or the person confirmed its discard.
// It asks what the deferred cleanup asks before it retires the target
// (stoppedCleanupRouteOf, then deferredCleanupRecoveryCopy), whether the
// cleanup has run yet or not and whatever its last failure says. Exports and
// checkout reads of a stopped session that keeps its target ask here. It does
// not probe for a lost placement; only the cleanup does. An error means the
// answer is unknown, never that a copy covers the checkout.
func (c *Controller) StoppedCheckoutKept(ctx context.Context, session *core.SessionRecord) (bool, error) {
	if session.State != core.SessionStateStopped || session.Target == nil {
		return false, nil
	}
	route, _, _, err := c.stoppedCleanupRouteOf(session.ID)
	if err != nil {
		return false, err
	}
	if route != stoppedCleanupRetire {
		return false, nil
	}
	_, kept, err := deferredCleanupRecoveryCopy(ctx, session, &c.Config)
	if err != nil {
		return false, err
	}
	return kept != "", nil
}

// deferredCleanupRecoveryCopy is the shared gate for cleanup, reads and
// retry. Preserve a verified archive's clone prerequisite. Only an explicit
// discard accepted for this stop can waive missing recovery coverage.
func deferredCleanupRecoveryCopy(ctx context.Context, session *core.SessionRecord, config *core.Config) (prerequisite cloneRetirementPrerequisite, kept string, err error) {
	selection, err := selectRestoreSourceContext(ctx, session, config, restoreScopeFullRestore, nil)
	if err != nil {
		return cloneRetirementPrerequisiteNone, "", err
	}
	if len(selection.MissingRepositories) != 0 {
		kept = "recovery copy is missing repositories: " + strings.Join(selection.MissingRepositories, ", ")
	} else {
		switch source := selection.Source.(type) {
		case restoreSourceLegacyArchive:
			checkpointCopy := source.value
			return cloneRetirementPrerequisiteForCheckpoint(&checkpointCopy), "", nil
		case restoreSourceMirror:
			return cloneRetirementPrerequisiteNone, "", nil
		default:
			kept = "no verified recovery copy exists"
		}
	}
	consent, err := store.LoadClosingConsent(session.ID)
	if err != nil {
		return cloneRetirementPrerequisiteNone, "", err
	}
	if consent.ConfirmsWorkspaceDiscard() {
		kept = ""
	}
	return cloneRetirementPrerequisiteNone, kept, nil
}

// Finish cleanup for a stopped target: the worker of a borrower whose stop
// failed, or an owner's target: Podman storage retained by the quiescence
// transition, or any target an older daemon left on a Stopped record. The
// locator stays durable until every command succeeds, making daemon restart
// and explicit retry idempotent.
func (c *Controller) DeferredCleanupFailureUnchanged(sessionID string) bool {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return false
	}
	kind := session.FailureKind()
	keptCheckout := kind == core.SessionFailureDeferredCleanupKeptCheckout ||
		// The same failure as an older daemon recorded it.
		kind == core.SessionFailureDeferredCleanup && strings.Contains(*session.LastError, checkoutKeptFailure)
	if !keptCheckout && kind != core.SessionFailureDeferredCleanup {
		return false
	}
	failure := *session.LastError
	if session.Target == nil {
		return false
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return false
	}
	if keptCheckout {
		// The cleanup asks the same question again, so the answer here is
		// the answer a retry would get.
		kept, err := c.StoppedCheckoutKept(context.Background(), session)
		return err == nil && kept
	}
	if !strings.Contains(failure, "Identity file") {
		return false
	}
	switch backend.Kind {
	case core.TargetsTargetLocatorAwsEc2,
		core.TargetsTargetLocatorSshHostBare,
		core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshPodman,
		core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
	default:
		return false
	}
	for _, path := range core.SSHIdentityFiles(backend.SSH) {
		if !strings.Contains(failure, path) {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

func (c *Controller) CleanupStoppedTarget(ctx context.Context, sessionID string, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	return c.cleanupStoppedTargetWith(ctx, sessionID, executor, store.SaveLifecycleSession, false)
}

// CleanupStoppedTargetForResume is CleanupStoppedTarget for Resume. A target
// that keeps a checkout no verified recovery copy covers stays, as every
// cleanup keeps it, but not as a failure: Resume restarts it in place
// (Controller.reopenKeptTarget). Every other target is retired, so a stopped
// session that still holds its target afterwards is one that kept it.
func (c *Controller) CleanupStoppedTargetForResume(ctx context.Context, sessionID string, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	err := c.cleanupStoppedTargetWith(ctx, sessionID, executor, store.SaveLifecycleSession, true)
	if errors.As(err, new(checkoutKeptError)) {
		return nil
	}
	return err
}

// CleanupStoppedTargetBeforeDestroy revokes grants while the bare SSH worker
// is still available. Ordinary stopped cleanup, including Resume, does not
// depend on reaching previous Move peers.
func (c *Controller) CleanupStoppedTargetBeforeDestroy(ctx context.Context, sessionID string, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	if _, err := store.Require(ctx, sessionID); err != nil {
		return err
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.State != core.SessionStateStopped {
		return fmt.Errorf("session %s is not stopped", sessionID)
	}
	if _, err := c.prepareStoppedMoveForDestroy(session, executor); err != nil {
		return err
	}
	return c.CleanupStoppedTargetResumable(ctx, sessionID, executor, syncExclusion)
}

// Deferred cleanup can restart from the stopped locator. Only the final
// session-record write needs daemon admission.
func (c *Controller) CleanupStoppedTargetResumable(ctx context.Context, sessionID string, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	return c.cleanupStoppedTargetWith(ctx, sessionID, executor, func(record *core.SessionRecord) error {
		if err := executor.EndResumableWork("settle deferred cleanup"); err != nil {
			return err
		}
		if executor.ShutdownInterrupted() {
			return errors.New("deferred cleanup interrupted")
		}
		return store.SaveLifecycleSession(record)
	}, false)
}

// cleanupObservationError is a failure to observe what a deferred cleanup
// must decide on, before it decided to retire anything.
type cleanupObservationError struct{ error }

func (e cleanupObservationError) Unwrap() error { return e.error }

// cleanupStoppedTargetWith retires the target a stopped session kept. For
// Resume (forResume), a kept checkout returns checkoutKeptError and a
// failure to observe the target returns that failure; neither records a
// cleanup failure.
func (c *Controller) cleanupStoppedTargetWith(ctx context.Context, sessionID string, executor core.CommandExecutor, persist func(*core.SessionRecord) error, forResume bool) error {
	_, err := store.RunBlocking(ctx, sessionID, "cleanup stopped target with", executor, func(ctx context.Context) (struct{}, error) {
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return struct{}{}, fmt.Errorf("unknown session %s", sessionID)
		}
		previous := *current
		if previous.State != core.SessionStateStopped {
			return struct{}{}, fmt.Errorf("refusing deferred cleanup for active session %s", sessionID)
		}
		if previous.Target == nil {
			return struct{}{}, nil
		}
		// Resume can reopen the target under this permit
		// (store.ReopenKeptEnvironment) after this controller was loaded;
		// retire only the stopped placement the store still records.
		durable, err := store.ReadDurableSessionRecord(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if durable == nil || durable.State != core.SessionStateStopped || !reflect.DeepEqual(durable.Target, previous.Target) {
			return struct{}{}, fmt.Errorf("refusing deferred cleanup for session %s, whose stopped target changed", sessionID)
		}
		cleanup := func() error {
			route, environment, known, err := c.stoppedCleanupRouteOf(sessionID)
			if err != nil {
				return cleanupObservationError{err}
			}
			switch route {
			case stoppedCleanupBorrower:
				return stopBorrower(ctx, sessionID, &c.Config, executor)
			case stoppedCleanupReclaimed:
				return nil
			case stoppedCleanupRetire:
			}
			loss, err := recordedPlacementLoss(&previous, &c.Config, executor)
			if err != nil {
				return cleanupObservationError{err}
			}
			if loss != nil {
				if environment == nil || environment.OwnerSessionID != sessionID {
					return errors.New("session has no owned environment to reclaim")
				}
				_, _, err = retireOwnedEnvironmentWithLoss(ctx, *environment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove, cloneRetirementPrerequisiteNone, loss)
				return err
			}
			// Every kind retires through the owner Suspend uses
			// (teardownStoppingSession). A Podman target is kept by the
			// quiescence transition; another kind, only by a record an
			// older daemon left Stopped with its target.
			if !known {
				return cleanupObservationError{errors.New("only an environment owner can retire a deferred target")}
			}
			clonePrerequisite, kept, err := deferredCleanupRecoveryCopy(context.Background(), &previous, &c.Config)
			if err != nil {
				return cleanupObservationError{err}
			}
			if kept != "" {
				return checkoutKeptError{reason: kept}
			}
			return retireSessionEnvironmentWithClonePrerequisite(
				ctx,
				&previous,
				&c.Config,
				executor,
				BranchDispositionKeep,
				clonePrerequisite,
			)
		}
		if cleanupErr := cleanup(); cleanupErr != nil {
			// Resume records nothing for a kept checkout, nor for a failure
			// to find out whether there is one: nothing was retired, so
			// there is no cleanup failure to report, and Resume says why
			// it stopped.
			if forResume && (errors.As(cleanupErr, new(checkoutKeptError)) || errors.As(cleanupErr, new(cleanupObservationError))) {
				return struct{}{}, cleanupErr
			}
			record := c.State.Sessions.GetMut(sessionID)
			record.UpdatedAt = now()
			detail := alternateErrorText(cleanupErr)
			remedy := ""
			if strings.Contains(detail, "Identity file") {
				remedy = " Restore the SSH identity before retrying cleanup."
			}
			kind := core.SessionFailureDeferredCleanup
			if errors.As(cleanupErr, new(checkoutKeptError)) {
				kind = core.SessionFailureDeferredCleanupKeptCheckout
			}
			record.SetLastFailure(kind, "deferred target cleanup failed: "+detail+remedy)
			persisted := persistSessionRecordTransitionOrRestore(
				&c.State,
				sessionID,
				&previous,
				"persist deferred target cleanup failure",
				persist,
			)
			if persisted != nil {
				return struct{}{}, fmt.Errorf("also failed to persist deferred target cleanup failure: %s: %w", alternateErrorText(persisted), cleanupErr)
			}
			// The failure record keeps the diagnostic. Give Resume and other
			// callers the same recovery instructions as checkout reads.
			if kind == core.SessionFailureDeferredCleanupKeptCheckout {
				return struct{}{}, previous.KeptCheckoutRefusal()
			}
			return struct{}{}, cleanupErr
		}
		record := c.State.Sessions.GetMut(sessionID)
		record.Target = nil
		record.UpdatedAt = now()
		record.LastError = nil
		return struct{}{}, persistSessionRecordTransitionOrRestore(
			&c.State,
			sessionID,
			&previous,
			"persist completion of deferred target cleanup",
			persist,
		)
	})
	return err
}

// Tear down whatever target the session holds and settle its record in
// `Stopped`.
func (c *Controller) stopTargetAndSettle(ctx context.Context, sessionID string, session *core.SessionRecord, executor core.CommandExecutor, clonePrerequisite cloneRetirementPrerequisite, persist func(*core.SessionRecord) error) (bool, error) {
	return store.RunBlocking(ctx, sessionID, "stop target and settle", executor, func(ctx context.Context) (bool, error) {
		owns, known := c.State.OwnsEnvironment(sessionID)
		if !known {
			return false, errors.New("session has no environment binding")
		}
		inheritedRuntime, err := effectiveRuntimeBeforeTeardown(session)
		if err != nil {
			return false, err
		}
		deferred, err := teardownStoppingSession(ctx, session, &c.Config, executor, owns, clonePrerequisite)
		if err != nil {
			return false, err
		}
		record := c.State.Sessions.GetMut(sessionID)
		record.State = core.SessionStateStopped
		if !deferred {
			record.Target = nil
			if record.TargetRuntime == nil {
				record.TargetRuntime = inheritedRuntime
			}
		}
		record.UpdatedAt = now()
		record.LastError = nil
		record.LastCheckpointError = nil
		if err := persistSessionRecordTransitionOrRestore(
			&c.State,
			sessionID,
			session,
			"persist stopped state after tearing down the current target",
			persist,
		); err != nil {
			return false, err
		}
		return deferred, nil
	})
}

// Permanently destroy an inactive session and every artifact Hel owns for it.
// External cleanup happens before the durable record is dropped so failures
// remain visible and retryable.
func (c *Controller) DestroySessionControlled(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	return c.DestroySessionControlledWith(ctx, sessionID, executor, BranchDispositionKeep)
}

// The same, with a say in what happens to the managed worktree's branch.
//
// A session that is already `Stopped` has had its checkout removed by
// [`super::worktree::retire_managed_worktree`], so usually only the branch is left for
// [`super::worktree::cleanup_managed_worktree`] to take. With [`BranchDisposition::Keep`]
// the record, the checkpoint, and the attachments go and the branch
// stays, which is what a destroy does unless the user asks otherwise.
func (c *Controller) DestroySessionControlledWith(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition) error {
	_, _, err := c.DestroySessionControlledWithCheckout(ctx, sessionID, executor, branch, CheckoutDispositionRemove)
	return err
}

// The same, with a say in whether a checkout holding uncommitted changes
// survives the destruction.
//
// Answers with the checkout path that was kept, so the caller can name it
// where the person will see it.
func (c *Controller) DestroySessionControlledWithCheckout(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition) (string, bool, error) {
	return c.DestroySessionControlledWithCheckoutAndLoss(ctx, sessionID, executor, branch, checkout, nil)
}

// The kept checkout's path, when a checkout was kept.
type keptCheckout struct {
	path string
	kept bool
}

func (c *Controller) DestroySessionControlledWithCheckoutAndLoss(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, loss *ConfirmedTargetLoss) (string, bool, error) {
	retained, err := store.RunBlocking(ctx, sessionID, "destroy stopped session", executor, func(ctx context.Context) (keptCheckout, error) {
		path, kept, err := c.destroyStoppedSessionSteps(ctx, sessionID, executor, branch, checkout, loss)
		return keptCheckout{path: path, kept: kept}, err
	})
	return retained.path, retained.kept, err
}

func (c *Controller) prepareStoppedMoveForDestroy(session *core.SessionRecord, executor core.CommandExecutor) (*core.MoveOperation, error) {
	operation, err := store.LoadMoveOperation(session.ID)
	if err != nil {
		return nil, err
	}
	return operation, c.revokeMoveCredentialsForDestroy(session.ID, session.TargetTemplateID, nil, operation, executor, nil)
}

func (c *Controller) destroyStoppedSessionSteps(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, loss *ConfirmedTargetLoss) (string, bool, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return "", false, fmt.Errorf("unknown session %s", sessionID)
	}
	session := *current
	if session.State.IsActive() {
		return "", false, fmt.Errorf("refusing to destroy active session %s", sessionID)
	}
	if err := retainHistoryBeforeDestroy(sessionID, session.Checkpoint, false); err != nil {
		return "", false, err
	}
	operation, err := c.prepareStoppedMoveForDestroy(&session, executor)
	if err != nil {
		return "", false, err
	}
	if operation != nil {
		if err := c.CleanupPreparedMoveDestination(ctx, operation, executor); err != nil {
			return "", false, err
		}
	}
	if err := retireRestartForDestroy(sessionID, executor, nil); err != nil {
		return "", false, err
	}
	owns, known := c.State.OwnsEnvironment(sessionID)
	if !known {
		return "", false, errors.New("session has no environment binding")
	}
	var retainedCheckout string
	var retained bool
	if !owns {
		// A stopped borrower gives up its target only after its worker is
		// stopped and its private root removed. Nothing is left to do on the
		// host, which may be off or gone by now.
		if session.Target != nil {
			if err := stopBorrower(ctx, sessionID, &c.Config, executor); err != nil {
				return "", false, err
			}
		}
	} else {
		retainedCheckout, retained, err = retireInactiveEnvironments(ctx, &session, &c.Config, executor, branch, checkout, loss)
		if err != nil {
			return "", false, err
		}
	}
	if executor.CancellationRequested() {
		return "", false, errors.New("destroy cancelled before removing session data")
	}
	if err := c.removeRawLaunchRecord(&session, executor); err != nil {
		var lookup rawLaunchLookupError
		if errors.As(err, &lookup) {
			return "", false, err
		}
		slog.Warn("Failed to remove raw launch record during stopped session destroy; continuing",
			"session_id", session.ID, "target_id", session.TargetTemplateID, "error", alternateErrorText(err))
	}
	if executor.CancellationRequested() {
		return "", false, errors.New("destroy cancelled before removing session data")
	}
	if err := c.DeleteSessionKeepFromS3(ctx, sessionID, executor); err != nil {
		slog.Warn("could not delete EC2 keep S3 data during Destroy; the session and its durable record were retained for retry", "session_id", sessionID, "error", err)
		return "", false, err
	}
	if err := removeSessionCheckpointArchives(sessionID, session.Checkpoint); err != nil {
		return "", false, err
	}
	if err := removeSessionMirrorData(sessionID); err != nil {
		return "", false, err
	}
	releaseDestroyedSessionPins(&session, executor)
	attachments, err := core.AttachmentStoreController(sessionID)
	if err != nil {
		return "", false, err
	}
	if err := attachments.RemoveSessionData(); err != nil {
		return "", false, fmt.Errorf("remove session image attachments: %w", err)
	}
	if err := store.DeleteSession(sessionID); err != nil {
		return "", false, fmt.Errorf("destroy stopped session in database: %w", err)
	}
	c.State.Subagents.Remove(sessionID)
	if _, err := c.State.DestroyStoppedSession(sessionID); err != nil {
		return "", false, err
	}
	return retainedCheckout, retained, nil
}

// Permanently destroy a session from any state, without checkpointing
// and without requiring a recovery archive.
//
// Unlike [`Controller::destroy_session_controlled`], this accepts active
// states: it tears the live target down with the same close plan a
// verified close uses, so the owning process group dies before any files
// go. External cleanup is attempted before dropping the durable record;
// failures become warnings. Removing the recovery archive makes the
// destruction irreversible. The managed
// checkout is removed only after target teardown succeeds; its branch
// goes only when `branch` says so.
func (c *Controller) ForceDestroySession(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition) (DestroyOutcome, error) {
	if !c.State.Sessions.ContainsKey(sessionID) {
		retired, err := store.LoadRetiredHarnessSession(sessionID)
		if err != nil {
			return DestroyOutcome{}, err
		}
		if retired != nil {
			if err := c.destroyRetiredHarnessSession(ctx, sessionID, executor, branch); err != nil {
				return DestroyOutcome{}, err
			}
			return DestroyOutcome{}, nil
		}
	}
	return c.forceDestroySessionWith(ctx, sessionID, executor, branch, store.DeleteSession)
}

func (c *Controller) ForceDestroySessionWithLoss(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, loss *ConfirmedTargetLoss) (DestroyOutcome, error) {
	if loss == nil {
		return c.ForceDestroySession(ctx, sessionID, executor, branch)
	}
	return c.destroySessionWithCleanup(ctx, sessionID, executor, branch, store.DeleteSession, destroyCleanupBestEffort, loss)
}

func (c *Controller) destroyRetiredHarnessSession(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition) error {
	_, err := store.RunBlocking(ctx, sessionID, "destroy retired-harness session", executor, func(ctx context.Context) (struct{}, error) {
		order, err := store.RetiredHarnessDestroyOrder(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		admission := owner.Admission()
		gate, _ := admission.GateAndSession()
		for _, id := range order {
			if err := c.destroyRetiredHarnessMember(ctx, gate, owner, id, sessionID, executor, branch); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	return err
}

// One session of a retired-harness destroy, under its own worker permit.
// Nested in `destroy_retired_harness_session` in Rust (the `for` body).
func (c *Controller) destroyRetiredHarnessMember(ctx context.Context, gate *core.RecoveryGate, owner *store.WorkerPermit, id string, sessionID string, executor core.CommandExecutor, branch BranchDisposition) error {
	var permit *store.WorkerPermit
	if id == sessionID {
		permit = owner.Clone()
	} else {
		admission, err := gate.EnterForeground(
			ctx,
			id,
			"destroy retired-harness descendant",
			core.LifecycleOriginPerson,
			&atomic.Bool{},
			executor,
		)
		if err != nil {
			return err
		}
		defer admission.Release()
		permit, err = store.WorkerPermitAcquire(ctx, id, admission)
		if err != nil {
			return err
		}
	}
	defer permit.Release()
	syncExclusion, err := holdLiveSyncOnBlockingThread(ctx, permit)
	if err != nil {
		return err
	}
	defer syncExclusion.Release()
	scoped := permit.ScopeBlocking(ctx)
	destroyed := func() error {
		retired, err := store.LoadRetiredHarnessSession(id)
		if err != nil {
			return err
		}
		if retired == nil {
			return nil
		}
		environments, err := store.WorkerEnvironments(id)
		if err != nil {
			return err
		}
		operation, err := store.LoadMoveOperation(id)
		if err != nil {
			return err
		}
		current, err := retiredCheckpointForDestroy(id)
		if err != nil {
			return err
		}
		if err := c.revokeMoveCredentialsForDestroy(id, retired.TargetTemplateID, environments, operation, executor, nil); err != nil {
			return err
		}
		if err := retireRestartForDestroy(id, executor, nil); err != nil {
			return err
		}
		for _, environment := range environments {
			if environment.OwnerSessionID == id && environment.Phase != store.EnvironmentPhaseReclaimed {
				environmentBranch := BranchDispositionKeep
				if id == sessionID {
					environmentBranch = branch
				}
				if _, _, err := retireOwnedEnvironment(scoped, environment, &c.Config, executor, environmentBranch, CheckoutDispositionRemove); err != nil {
					return err
				}
			}
		}
		if err := stopBorrower(scoped, id, &c.Config, executor); err != nil {
			return err
		}
		if operation != nil {
			if err := c.CleanupPreparedMoveDestination(scoped, operation, executor); err != nil {
				return err
			}
		}
		if err := c.DeleteSessionKeepFromS3(scoped, id, executor); err != nil {
			slog.Warn("could not delete EC2 keep S3 data during retired-session Destroy; its durable record was retained for retry", "session_id", id, "error", err)
			return err
		}
		return finishRetiredSessionDestroy(id, current)
	}()
	if destroyed != nil {
		return core.RefusalPreconditionf(
			"Cleanup of retired-harness session %s is incomplete. Check the daemon log and resolve the failure before running `%s`.", id, core.MjCommand("destroy --session "+sessionID),
		).Final().Wrap(destroyed)
	}
	return nil
}

func (c *Controller) stopRetiredBorrower(ctx context.Context, retired *store.RetiredHarnessSession, executor core.CommandExecutor) error {
	id := retired.SessionID
	_, err := store.RunBlocking(ctx, id, "stop retired sub-agent", executor, func(ctx context.Context) (struct{}, error) {
		owner, err := store.Require(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		syncExclusion, err := holdLiveSyncOnBlockingThread(ctx, owner)
		if err != nil {
			return struct{}{}, err
		}
		defer syncExclusion.Release()
		environments, err := store.WorkerEnvironments(id)
		if err != nil {
			return struct{}{}, err
		}
		var borrowed []*store.EnvironmentRecord
		for index := range environments {
			if environments[index].OwnerSessionID != id {
				borrowed = append(borrowed, &environments[index])
			}
		}
		if err := stopWorkersInEnvironments(ctx, id, &c.Config, executor, borrowed); err != nil {
			return struct{}{}, err
		}
		retained, err := store.RetainStoppedRetiredBorrower(id)
		if err != nil {
			return struct{}{}, err
		}
		if retained {
			return struct{}{}, nil
		}
		operation, err := store.LoadMoveOperation(id)
		if err != nil {
			return struct{}{}, err
		}
		current, err := retiredCheckpointForDestroy(id)
		if err != nil {
			return struct{}{}, err
		}
		if err := c.revokeMoveCredentialsForDestroy(id, retired.TargetTemplateID, environments, operation, executor, nil); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, finishRetiredSessionDestroy(id, current)
	})
	return err
}

// Revoke before retiring either host. Only explicit best-effort destroy can
// discard pending grants, and must tell the caller which ones may remain.
func (c *Controller) revokeMoveCredentialsForDestroy(id, templateID string, environments []store.EnvironmentRecord, operation *core.MoveOperation, executor core.CommandExecutor, warnings *DestroyOutcome) error {
	granted, err := store.LoadMoveGrantedKeys(id)
	if err != nil {
		return err
	}
	if granted == nil || len(granted.Keys) == 0 {
		return nil
	}
	operationID, grantedKeys := granted.OperationID, granted.Keys
	if environments == nil {
		environments, err = store.WorkerEnvironments(id)
		if err != nil {
			return err
		}
	}

	resolve := func(target core.TargetLocator, template string, machine *core.MachineID, runtime *core.TargetRuntimeSettings) *core.TargetsTargetLocator {
		backend, err := targets.RecordedBackendLocator(target, id, template, runtime, machine, &c.Config)
		if err != nil {
			slog.Debug("could not resolve a candidate Move credential host", "session_id", id, "error", err.Error())
			return nil
		}
		return &backend
	}
	var candidates []*core.TargetsTargetLocator
	for index := range environments {
		placement := &environments[index].Placement
		if placement.Target == nil {
			continue
		}
		if backend := resolve(placement.Target, placement.TargetTemplateID, placement.MachineID, placement.Runtime); backend != nil {
			candidates = append(candidates, backend)
		}
	}
	if operation != nil {
		if operation.SourceTarget != nil {
			var machine *core.MachineID
			var runtime *core.TargetRuntimeSettings
			if operation.RecoverySession != nil {
				machine = operation.RecoverySession.MachineID
				runtime = operation.RecoverySession.TargetRuntime
			}
			if backend := resolve(operation.SourceTarget, operation.SourceTargetTemplateID, machine, runtime); backend != nil {
				candidates = append(candidates, backend)
			}
		}
		prepared := operation.PreparedDestination
		destination := operation.DestinationTarget
		if destination == nil && prepared != nil {
			destination = prepared.Target()
		}
		if destination != nil {
			template := templateID
			if operation.Selection.TargetTemplateID != nil {
				template = *operation.Selection.TargetTemplateID
			}
			var runtime *core.TargetRuntimeSettings
			if prepared != nil {
				runtime = &prepared.Runtime
			}
			if backend := resolve(destination, template, nil, runtime); backend != nil {
				candidates = append(candidates, backend)
			}
		}
	}
	remaining := cleanupInterruptedMoveCredentials(operationID, grantedKeys, candidates, executor, nil)
	var revoked []core.GrantedMoveKey
	for _, key := range grantedKeys {
		if !slices.ContainsFunc(remaining, func(left core.GrantedMoveKey) bool { return reflect.DeepEqual(left, key) }) {
			revoked = append(revoked, key)
		}
	}
	// Commit successful revocations before retiring hosts. A later teardown
	// retry may no longer be able to reach them.
	if err := store.RemoveRevokedMoveGrantedKeys(id, revoked, now()); err != nil {
		return err
	}
	if len(remaining) != 0 {
		var keys []string
		for _, key := range remaining {
			host := key.Host
			if key.SSHTarget != nil {
				if name := core.SSHHostName(key.SSHTarget.Destination); name != "" && name != host {
					host = fmt.Sprintf("%s (%s)", name, host)
				}
			}
			entry := fmt.Sprintf("%s on %s", key.Comment, host)
			if key.AuthorizedKeysPath != nil && *key.AuthorizedKeysPath != "" {
				entry += " in " + *key.AuthorizedKeysPath
			}
			keys = append(keys, entry)
		}
		err := fmt.Errorf("could not revoke all temporary Move SSH credentials for session %s: %s", id, strings.Join(keys, ", "))
		if warnings == nil || executor.CancellationRequested() {
			return err
		}
		slog.Warn("Destroy is proceeding with unresolved Move SSH credentials", "session_id", id, "error", err)
		warnings.Warnings = append(warnings.Warnings, err.Error())
	}
	return nil
}

func (c *Controller) forceDestroySessionWith(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, deleteArg func(string) error) (DestroyOutcome, error) {
	return c.destroySessionWithCleanup(ctx, sessionID, executor, branch, deleteArg, destroyCleanupBestEffort, nil)
}

// Automatic child stopping must prove teardown before forgetting its worker.
func (c *Controller) StopSubagent(ctx context.Context, sessionID string, executor core.CommandExecutor) (DestroyOutcome, error) {
	if !c.State.Sessions.ContainsKey(sessionID) {
		retired, err := store.LoadRetiredHarnessSession(sessionID)
		if err != nil {
			return DestroyOutcome{}, err
		}
		if retired != nil {
			if err := c.stopRetiredBorrower(ctx, retired, executor); err != nil {
				return DestroyOutcome{}, err
			}
			return DestroyOutcome{}, nil
		}
	}
	return c.destroySessionWithCleanup(ctx, sessionID, executor, BranchDispositionKeep, store.DeleteSession, destroyCleanupRequired, nil)
}

func (c *Controller) destroySessionWithCleanup(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, deleteArg func(string) error, cleanup destroyCleanup, loss *ConfirmedTargetLoss) (DestroyOutcome, error) {
	outcome, err := c.forceDestroySessionSteps(ctx, sessionID, executor, branch, deleteArg, cleanup, loss)
	if err != nil {
		c.settleFailedDestroy(sessionID)
	}
	return outcome, err
}

// A destroy that stopped partway leaves a record whose worker it may have
// stopped already. The destroy is the decision, so the record stops being
// a live session: `Error` is not polled, so the daemon does not keep
// reconnecting a relay proxy to the worker it stopped (I2-9). The target
// stays recorded, and the next destroy finishes the removal.
func (c *Controller) settleFailedDestroy(sessionID string) {
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return
	}
	if !record.State.IsActive() || record.State == core.SessionStateError {
		return
	}
	previous := *record
	mutable := c.State.Sessions.GetMut(sessionID)
	mutable.State = core.SessionStateError
	mutable.UpdatedAt = now()
	if err := persistSessionRecordTransitionOrRestore(
		&c.State,
		sessionID,
		&previous,
		"persist the failed destroy",
		store.SaveLifecycleSession,
	); err != nil {
		slog.Warn("could not record a failed destroy", "session_id", sessionID, "error", alternateErrorText(err))
	}
}

// SettleFailedDestroy leaves a partially stopped session retryable.
func (c *Controller) SettleFailedDestroy(sessionID string) {
	c.settleFailedDestroy(sessionID)
}

func (c *Controller) forceDestroySessionSteps(ctx context.Context, sessionID string, executor core.CommandExecutor, branch BranchDisposition, deleteArg func(string) error, cleanup destroyCleanup, loss *ConfirmedTargetLoss) (DestroyOutcome, error) {
	return store.RunBlocking(ctx, sessionID, "force destroy session steps", executor, func(ctx context.Context) (DestroyOutcome, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return DestroyOutcome{}, err
		}
		syncExclusion, err := holdLiveSyncOnBlockingThread(ctx, owner)
		if err != nil {
			return DestroyOutcome{}, err
		}
		defer syncExclusion.Release()
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return DestroyOutcome{}, err
		}
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return DestroyOutcome{}, fmt.Errorf("unknown session %s", sessionID)
		}
		session := *current
		if err := retainHistoryBeforeDestroy(sessionID, session.Checkpoint, true); err != nil {
			return DestroyOutcome{}, err
		}
		// Reachable workers may still hold the last refreshed source grant.
		_, terminated, err := placementEc2Terminated(session.TargetRuntime)
		if err != nil {
			return DestroyOutcome{}, err
		}
		placementGone := terminated || loss != nil && loss.StillMatches(&session, &c.Config)
		retired := func() error {
			if placementGone {
				return nil
			}
			pending, err := store.PendingRetiredLogins(sessionID)
			if err != nil {
				return err
			}
			if len(pending) == 0 {
				return nil
			}
			spec, err := c.ReconnectCommand(sessionID)
			if err != nil {
				return err
			}
			client, err := sessionruntime.ConnectRelayClient(ctx, &spec, sessionID)
			if err != nil {
				return err
			}
			_, drained := sessionruntime.DrainRetiredLogins(
				ctx,
				client,
				session.HostOS(&c.Config),
				pending,
				func(id string) (*core.HarnessProfile, bool) {
					profile, ok := c.Config.Profiles[id]
					if !ok {
						return nil, false
					}
					return &profile, true
				},
				func(operationID string) error { return store.ClearPendingRetiredLogin(sessionID, operationID) },
				func(operationID string) (bool, error) {
					active, err := store.RetiredLoginMoveActive(sessionID, operationID)
					return !active, err
				},
			)
			detached := client.Detach(ctx)
			if drained != nil {
				return drained
			}
			return detached
		}()
		if retired != nil {
			slog.Warn("could not adopt retired logins before destroy", "session_id", sessionID, "error", retired.Error())
		}
		var outcome DestroyOutcome
		operation, err := store.LoadMoveOperation(sessionID)
		if err != nil {
			return DestroyOutcome{}, err
		}
		var warnings *DestroyOutcome
		if cleanup == destroyCleanupBestEffort {
			warnings = &outcome
		}
		if err := c.revokeMoveCredentialsForDestroy(sessionID, session.TargetTemplateID, nil, operation, executor, warnings); err != nil {
			return DestroyOutcome{}, err
		}
		if operation != nil {
			moveCleanup := c.CleanupPreparedMoveDestination(ctx, operation, executor)
			if _, err := outcome.cleanup(
				moveCleanup,
				&session,
				"prepared Move destination",
				cleanup,
				executor,
			); err != nil {
				return DestroyOutcome{}, err
			}
		}
		if err := retireRestartForDestroy(sessionID, executor, func(err error) error {
			_, err = outcome.cleanup(err, &session, "retained container upgrade", cleanup, executor)
			return err
		}); err != nil {
			return DestroyOutcome{}, err
		}
		owns, known := c.State.OwnsEnvironment(sessionID)
		if !known {
			return DestroyOutcome{}, errors.New("session has no environment binding")
		}
		var environmentCleanup error
		switch {
		case !owns:
			var onFailure func(environmentWorkerRemoteError) bool
			if loss != nil {
				onFailure = func(remoteErr environmentWorkerRemoteError) bool {
					placement := &remoteErr.environment.Placement
					owner := c.State.Sessions.GetShared(remoteErr.environment.OwnerSessionID)
					matched := owner != nil && loss.StillMatches(owner, &c.Config) &&
						reflect.DeepEqual(placement.Target, loss.target) &&
						optionalMachineIDEqual(placement.MachineID, loss.machineID) &&
						placement.TargetTemplateID == loss.targetTemplateID &&
						workerSharesPlacement(placement, &remoteErr.worker)
					if !matched {
						return false
					}
					_, err := outcome.cleanup(remoteErr, &session, "session environment", cleanup, executor)
					return err == nil
				}
			}
			environmentCleanup = stopBorrowerWithLoss(ctx, sessionID, &c.Config, executor, onFailure)
		case loss != nil:
			_, _, environmentCleanup = retireInactiveEnvironments(ctx, &session, &c.Config, executor, branch, CheckoutDispositionRemove, loss)
		default:
			environmentCleanup = destroySessionEnvironments(ctx, &session, &c.Config, executor, branch)
		}
		if _, err := outcome.cleanup(environmentCleanup, &session, "session environment", cleanup, executor); err != nil {
			return DestroyOutcome{}, err
		}
		if executor.CancellationRequested() {
			return DestroyOutcome{}, errors.New("destroy cancelled before removing session data")
		}
		rawErr := c.removeRawLaunchRecord(&session, executor)
		var lookup rawLaunchLookupError
		if errors.As(rawErr, &lookup) {
			return DestroyOutcome{}, rawErr
		}
		if _, err := outcome.cleanup(rawErr, &session, "raw launch record", cleanup, executor); err != nil {
			return DestroyOutcome{}, err
		}
		if executor.CancellationRequested() {
			return DestroyOutcome{}, errors.New("destroy cancelled before removing session data")
		}
		keepErr := c.DeleteSessionKeepFromS3(ctx, sessionID, executor)
		resource := "EC2 keep S3 data"
		if keepErr != nil && cleanup == destroyCleanupBestEffort {
			if saved, err := store.LoadSessionKeepS3(sessionID); err == nil && saved != nil {
				resource = fmt.Sprintf("EC2 keep S3 data at s3://%s/%s", saved.Bucket, saved.Prefix)
			}
		}
		if _, err := outcome.cleanup(keepErr, &session, resource, cleanup, executor); err != nil {
			return DestroyOutcome{}, err
		}
		if err := retireWorkerRestartIntent(ctx, sessionID); err != nil {
			return DestroyOutcome{}, err
		}
		if err := removeSessionCheckpointArchives(sessionID, session.Checkpoint); err != nil {
			return DestroyOutcome{}, err
		}
		if warnings, err := CleanupSessionHostSnapshotCache(sessionID, executor); err != nil {
			slog.Warn("could not list host snapshot cache entries during Destroy",
				"session_id", sessionID, "error", alternateErrorText(err))
		} else {
			outcome.Warnings = append(outcome.Warnings, warnings...)
		}
		if err := removeSessionMirrorData(sessionID); err != nil {
			return DestroyOutcome{}, err
		}
		releaseDestroyedSessionPins(&session, executor)
		attachments, err := core.AttachmentStoreController(sessionID)
		if err != nil {
			return DestroyOutcome{}, err
		}
		if err := attachments.RemoveSessionData(); err != nil {
			return DestroyOutcome{}, fmt.Errorf("remove session image attachments: %w", err)
		}
		if err := deleteArg(sessionID); err != nil {
			return DestroyOutcome{}, fmt.Errorf("force destroy session in database: %w", err)
		}
		c.State.Subagents.Remove(sessionID)
		if _, err := c.State.DestroySessionForce(sessionID); err != nil {
			return DestroyOutcome{}, err
		}
		return outcome, nil
	})
}

// removeLaunchRecordScript removes a session's raw launch record on a POSIX
// host; its arguments are the project directory and the session id. A record
// that is already gone, and a directory that still holds something, are
// success. A record that cannot be deleted is a failure, which the exit status
// reports; the directory itself is left when it cannot be removed, as the local
// checkpoint.RemoveLaunchRecord leaves it.
const removeLaunchRecordScript = "dir=$1; id=$2; " +
	"[ -d \"$dir\" ] || exit 0; " +
	"common=$(git -C \"$dir\" rev-parse --git-common-dir 2>/dev/null) || exit 0; " +
	"case \"$common\" in /*) ;; *) common=\"$dir/$common\" ;; esac; " +
	"rm -f \"$common/mj/sessions/$id/launch\" || exit 1; " +
	"rmdir \"$common/mj/sessions/$id\" 2>/dev/null || true"

type rawLaunchLookupError struct{ cause error }

func (e rawLaunchLookupError) Error() string { return e.cause.Error() }
func (e rawLaunchLookupError) Unwrap() error { return e.cause }

// RawLaunchRecordBackend resolves the same durable placement used by
// environment retirement, even after the environment has been reclaimed.
func RawLaunchRecordBackend(session *core.SessionRecord, config *core.Config) (core.TargetsTargetLocator, error) {
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return core.TargetsTargetLocator{}, rawLaunchLookupError{cause: err}
	}
	return rawLaunchRecordBackend(session, config, environment)
}

func rawLaunchRecordBackend(session *core.SessionRecord, config *core.Config, environment *store.EnvironmentRecord) (core.TargetsTargetLocator, error) {
	if environment != nil && environment.Placement.Target != nil {
		placement := environment.Placement
		return targets.RecordedBackendLocator(placement.Target, environment.OwnerSessionID, placement.TargetTemplateID, placement.Runtime, placement.MachineID, config)
	}
	if session.Target == nil {
		return core.TargetsTargetLocator{}, fmt.Errorf("session %s has no recorded placement for raw launch record cleanup", session.ID)
	}
	return targets.BackendLocator(session.Target, session, config)
}

// Check cancellation after Git resolves the local launch path and before unlink.
type cancellableLaunchGit struct {
	runner   checkpoint.GitCommandRunner
	executor core.CommandExecutor
}

func (g cancellableLaunchGit) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	if g.executor.CancellationRequested() {
		return checkpoint.GitOutput{}, errors.New("destroy cancelled before removing raw launch record")
	}
	output, err := g.runner.Run(repository, command)
	if g.executor.CancellationRequested() {
		return checkpoint.GitOutput{}, errors.New("destroy cancelled before removing raw launch record")
	}
	return output, err
}

// Only after removing the archives and mirror can Destroy release the
// commits they rely on. An unavailable source need not block deletion now.
func releaseDestroyedSessionPins(session *core.SessionRecord, executor core.CommandExecutor) {
	if err := removeCutoffSourcePins(session, executor); err != nil {
		slog.Warn("could not remove source cutoff pins during Destroy, continuing",
			"session_id", session.ID, "target_id", session.TargetTemplateID, "error", alternateErrorText(err))
	}
}

func removeCutoffSourcePins(session *core.SessionRecord, executor core.CommandExecutor) error {
	cutoff, ok, err := sessionHistoryCutoff(session)
	if err != nil || !ok {
		return err
	}
	refs, err := cutoffSourceRefs(session.ID, cutoff.Commits())
	if err != nil {
		return err
	}
	var seen []*core.ManagedWorktree
	remove := func(worktree *core.ManagedWorktree, runtime *core.TargetRuntimeSettings) error {
		if worktree == nil || worktree.Kind != core.ManagedCheckoutKindClone {
			return nil
		}
		if _, terminated, err := placementEc2Terminated(runtime); err != nil || terminated {
			return err
		}
		if slices.ContainsFunc(seen, func(other *core.ManagedWorktree) bool {
			return other.SourceRepository == worktree.SourceRepository && other.Target.SameLocation(worktree.Target)
		}) {
			return nil
		}
		seen = append(seen, worktree)
		if present, err := sourceRepositoryHoldsGit(executor, worktree); err != nil || !present {
			return err
		}
		return deleteCutoffSourceRefs(executor, worktree, refs)
	}

	// Retrying an interrupted create clears the session's checkout. Its
	// reclaimed environment still records where that attempt wrote pins.
	environments, failures := store.WorkerEnvironments(session.ID)
	for _, env := range slices.Backward(environments) {
		if env.OwnerSessionID == session.ID {
			failures = errors.Join(failures, remove(env.Placement.ManagedWorktree, env.Placement.Runtime))
		}
	}
	return errors.Join(failures, remove(session.ManagedWorktree, session.TargetRuntime))
}

func (c *Controller) removeRawLaunchRecord(session *core.SessionRecord, executor core.CommandExecutor) error {
	if c.State.Subagents.ContainsKey(session.ID) ||
		session.ManagedWorktree != nil {
		return nil
	}
	if session.ProjectDirectory == nil {
		return nil
	}
	projectDirectory := *session.ProjectDirectory
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return rawLaunchLookupError{cause: err}
	}
	runtime := session.TargetRuntime
	if environment != nil && environment.Placement.Target != nil {
		runtime = environment.Placement.Runtime
	}
	if _, terminated, err := placementEc2Terminated(runtime); err != nil {
		return rawLaunchLookupError{cause: err}
	} else if terminated {
		return nil
	}
	if op := core.Ec2RuntimeOperation(runtime); op != "" {
		if _, found := core.LookupEc2HostForIdentity(filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519"), core.Ec2RecordsDir()); !found {
			return fmt.Errorf("EC2 record for operation %s is missing and cannot prove termination", op)
		}
	}
	locator, err := rawLaunchRecordBackend(session, &c.Config, environment)
	if err != nil {
		return err
	}
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		if info, err := os.Stat(projectDirectory); err != nil || !info.IsDir() {
			return nil
		}
		local := executorGitLocal(executor)
		git := cancellableLaunchGit{runner: &local, executor: executor}
		_, repository, err := workerreview.RepositoryRoot(git, projectDirectory)
		if (err == nil && !repository) || errors.Is(err, exec.ErrNotFound) {
			// The session worked in an ordinary folder.
			return nil
		}
		if err != nil {
			return err
		}
		return checkpoint.RemoveLaunchRecord(git, projectDirectory, session.ID)
	case core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		valid := session.ID != "" && !strings.ContainsFunc(session.ID, func(r rune) bool {
			return !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'))
		})
		if !valid {
			return fmt.Errorf("invalid session id %s for remote raw launch record removal", core.RustDebugString(session.ID))
		}
		if _, windows := targets.WindowsTargetOf(&locator); windows {
			output, err := workerstaging.RunWindowsWorkerOperationForRecovery(executor, &locator, []string{"remove-raw-launch-record", "--checkout", projectDirectory, "--session-id", session.ID})
			if err != nil {
				return fmt.Errorf("remove remote raw launch record: %w", err)
			}
			if output.Status != 0 {
				return fmt.Errorf("remote raw launch record removal failed: %s", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
			}
			return nil
		}
		spec := core.SSHCommandOwned(core.SshTrafficClassControl, locator.SSH, []string{
			"sh",
			"-c",
			removeLaunchRecordScript,
			"mj-remove-launch",
			projectDirectory,
			session.ID,
		})
		output, err := executor.Execute(&spec)
		if err != nil {
			return fmt.Errorf("remove remote raw launch record: %w", err)
		}
		if output.Status != 0 {
			return fmt.Errorf("remote raw launch record removal failed: %s", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return nil
	default:
	}
	return nil
}

// Older sessions store these refusal formats in their failure messages.
const (
	_ = l10n.Text("the idle suspend reservation is no longer held")
	_ = l10n.Text("This session's working directory on %s is missing. Restore it or run Suspend with --history-only to save the conversation alone. Git changes still in the workspace are then lost. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory is missing. Restore it or run Suspend with --history-only to save the conversation alone. Git changes still in the workspace are then lost. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory no longer exists. Recreate the directory. Any earlier checkpoint was kept. Without a recorded network origin, --history-only cannot rebuild the checkout. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory on %s no longer exists. Recreate the directory. Any earlier checkpoint was kept. Without a recorded network origin, --history-only cannot rebuild the checkout. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory on %s no longer exists. Recreate the directory and resume, or run Suspend to save the conversation. If Suspend cannot keep the earlier Git changes, --history-only replaces them with the conversation alone. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory no longer exists. Recreate the directory and resume, or run Suspend to save the conversation. If Suspend cannot keep the earlier Git changes, --history-only replaces them with the conversation alone. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("The EC2 host was terminated and no verified recovery copy is available for this suspend. Use %s or %s.")
	_ = l10n.Text("No verified checkpoint exists for this session; suspending without a checkpoint cannot be resumed. Confirm explicitly (CLI: pass --yes) to proceed.")
	_ = l10n.Text("This session's working directory no longer exists. An earlier checkpoint of this session is still saved and may hold Git changes that Suspend cannot carry forward. Recreate the directory. Or run Suspend with --history-only to save the conversation alone. Resume will then not restore those Git changes. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory on %s no longer exists. An earlier checkpoint of this session is still saved and may hold Git changes that Suspend cannot carry forward. Recreate the directory. Or run Suspend with --history-only to save the conversation alone. Resume will then not restore those Git changes. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory no longer exists. Your earlier Git changes are still saved, but Suspend cannot carry them forward. Make sure the source repository is available and complete. Or run Suspend with --history-only to replace the saved Git changes with the conversation alone. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
	_ = l10n.Text("This session's working directory on %s no longer exists. Your earlier Git changes are still saved, but Suspend cannot carry them forward. Make sure the source repository is available and complete. Or run Suspend with --history-only to replace the saved Git changes with the conversation alone. Run `%s` on the computer that runs Mjolnir to see which directory that is.")
)

// Suspend notices stored before #3290 named the missing directory, and
// before #2874 named Suspend. Their keys stay in the catalogs so stored
// notices keep their translations.
var _ = []l10n.Message{
	l10n.Msg("This session's working directory no longer exists, so Suspend is saving the conversation without it."),
	l10n.Msg("This session's working directory no longer exists, so Suspend is saving the conversation and the Git changes from an earlier checkpoint."),
	l10n.Msg("This session's working directory no longer exists, so Suspend is saving the conversation and the Git changes captured at %s.", ""),
	l10n.Msg("The working directory %s no longer exists, so Suspend is saving the conversation without it.", ""),
	l10n.Msg("The working directory %s no longer exists, so Suspend is saving the conversation and the Git changes from an earlier checkpoint.", ""),
	l10n.Msg("The working directory %s no longer exists, so Suspend is saving the conversation and the Git changes captured at %s.", "", ""),
}

const savedGitRefusal = "suspend_saved_git"

// Automatic conversation-only suspension needs both an empty Git inventory
// and no older archive: Resume would prefer the new copy over either.
// The caller excludes live publication through the final sync request.
//
// Recreating the directory lets the same request go ahead, so neither
// refusal is final and the published failure adds the retry advice. Their
// words name the SSH host but no path; the trace they point to has it.
func (c *Controller) loadSuspendPriorGit(sessionID string, missing *missingDirectory, repos []core.SyncRepository, retry CheckpointRetry, executor core.CommandExecutor) (*sessionruntime.PriorGit, error) {
	mirror, err := store.LoadPublishedGeneration(sessionID)
	if err != nil {
		return nil, err
	}
	refused := func(cause error, advice l10n.Message) error {
		return c.missingAttachedRefusal(sessionID, missing, retry, advice).WithCode(savedGitRefusal).Wrap(cause)
	}
	unusable := func(cause error) error {
		advice := l10n.Msg("An earlier checkpoint is still saved and may hold Git changes that Mjolnir cannot carry forward. Recreate the directory.")
		if retry.explicitSuspend() {
			advice = l10n.Msg("An earlier checkpoint of this session is still saved and may hold Git changes that Suspend cannot carry forward. Recreate the directory. Or run Suspend with --history-only to save the conversation alone. Resume will then not restore those Git changes.")
		}
		return refused(cause, advice)
	}
	// The archive is not read here, so one without Git is refused too.
	archived := func() error {
		if c.State.Sessions.Index(sessionID).Checkpoint == nil {
			return nil
		}
		return unusable(errors.New("an older checkpoint archive exists"))
	}
	if mirror == nil {
		return nil, archived()
	}
	refuse := func(cause error) error {
		advice := l10n.Msg("Your earlier Git changes are still saved, but Mjolnir cannot carry them forward. Make sure the source repository is available and complete.")
		if retry.explicitSuspend() {
			advice = l10n.Msg("Your earlier Git changes are still saved, but Suspend cannot carry them forward. Make sure the source repository is available and complete. Or run Suspend with --history-only to replace the saved Git changes with the conversation alone.")
		}
		return refused(cause, advice)
	}
	manifest, digest, err := readPublishedManifest(mirror)
	if err != nil {
		return nil, refuse(err)
	}
	if !holdsCopiedGit(manifest) {
		return nil, archived()
	}
	projection, err := store.LoadMaterializedSession(sessionID)
	if err != nil {
		return nil, err
	}
	cutoff, err := sessionruntime.SyncCheckpointTime(sessionID)
	if err != nil {
		return nil, err
	}
	verified, err := verifyMirrorContents(context.Background(), mirror, restoreScopeFullRestore, *manifest, digest)
	if err != nil {
		return nil, refuse(err)
	}
	// A missing directory cannot supply the Git checkout. Require a portable copy.
	if err := validateSuspendManifest(c.State.Sessions.Index(sessionID), &c.Config, verified, false, executor, projection, portableSuspendMirror); err != nil {
		return nil, refuse(err)
	}
	prior, err := sessionruntime.InheritableGit(manifest, repos, cutoff)
	if err != nil {
		return nil, unusable(err)
	}
	return prior, nil
}

// A daemon upgrade can leave a published close that was accepted before
// history-only required a recorded origin. Finish it on the original host.
// After host loss, even a pinned generation must be portable.
type suspendMirrorUse uint8

const (
	acceptedSuspendMirror suspendMirrorUse = iota
	portableSuspendMirror
)

// archiveVerdict says whether a verified Suspend mirror replaces the legacy
// archive. kept is why it does not; nil means it does.
type archiveVerdict struct{ kept error }

func (v archiveVerdict) retires() bool { return v.kept == nil }

func verifyPublishedSuspendMirror(sessionID string, record *core.SessionRecord, config *core.Config, mirror *store.SessionMirrorRecord, historyOnly bool, use suspendMirrorUse, executor core.CommandExecutor) (archiveVerdict, error) {
	projection, err := store.LoadMaterializedSession(sessionID)
	if err != nil {
		return archiveVerdict{}, err
	}
	verified, err := verifyPublishedMirror(context.Background(), mirror, restoreScopeFullRestore)
	if err != nil {
		return archiveVerdict{}, err
	}
	terminated, err := sessionRecordedEc2Terminated(record)
	if err != nil {
		return archiveVerdict{}, err
	}
	if terminated {
		use = portableSuspendMirror
	}
	git, err := readSuspendMirrorGit(record.ID, verified)
	if err != nil {
		return archiveVerdict{}, err
	}
	if err := validateSuspendManifestWith(record, config, verified, git, historyOnly, executor, projection, use); err != nil {
		return archiveVerdict{}, err
	}
	if historyOnly {
		// The user chose to keep only history; export does not fall back to the old zip.
		return archiveVerdict{}, nil
	}
	// A full seal replaces the archive only when it is a fresh, complete
	// Git capture that any host can restore.
	if _, captured := verified.Manifest().Git.(core.GitCaptureCaptured); !captured {
		return archiveVerdict{kept: errors.New("the seal did not capture Git")}, nil
	}
	for _, repo := range git {
		if repo.metadata.WorkingStateSkipped || slices.ContainsFunc(repo.metadata.Worktrees, func(tree core.SnapshotWorktree) bool { return tree.WorkingStateSkipped }) {
			return archiveVerdict{kept: fmt.Errorf("the seal skipped working state in %s", repo.id)}, nil
		}
	}
	if use != portableSuspendMirror {
		if err := validateSuspendManifestWith(record, config, verified, git, false, executor, projection, portableSuspendMirror); err != nil {
			return archiveVerdict{kept: err}, nil
		}
	}
	return archiveVerdict{}, nil
}

func validateRecoveryMirror(record *core.SessionRecord, config *core.Config, manifest *checkpoint.Manifest, git []mirrorGitRepository, fields *core.SyncWorkerFields, projection *core.MaterializedSession, use suspendMirrorUse, executor core.CommandExecutor) error {
	var destination core.ManagedWorktreeTarget
	if use == acceptedSuspendMirror {
		destination = mirrorOwnerTarget(record, config)
	}
	if manifest.HistoryOnly {
		if len(manifest.RepositoriesCovered) != 0 ||
			len(manifest.GitOrdinals) != 0 ||
			len(manifest.RetainedCheckouts) != 0 ||
			manifest.GitOrdinal != nil ||
			holdsCopiedGit(manifest) {
			return errors.New("history-only mirror contains Git")
		}
		if use == portableSuspendMirror {
			if err := CheckpointRetryAfterRepair.ValidateHistoryOnlySuspend(record, config, nil); err != nil {
				return err
			}
		}
	}
	if projection == nil {
		return errors.New("mirror session projection is missing")
	}
	if projection.AppliedEventOrdinal < fields.Ordinal {
		return errors.New("mirror projection does not cover worker fields")
	}
	return validateMirrorLocation(record, config, record.RecordCheckout(), destination, manifest, git, executor)
}

func validateSuspendManifest(record *core.SessionRecord, config *core.Config, verified *verifiedMirror, historyOnly bool, executor core.CommandExecutor, projection *core.MaterializedSession, use suspendMirrorUse) error {
	git, err := readSuspendMirrorGit(record.ID, verified)
	if err != nil {
		return err
	}
	return validateSuspendManifestWith(record, config, verified, git, historyOnly, executor, projection, use)
}

// Read the verified mirror's Git metadata once for every check of a seal.
func readSuspendMirrorGit(sessionID string, verified *verifiedMirror) ([]mirrorGitRepository, error) {
	manifest := verified.Manifest()
	primary := ""
	if manifest.PrimaryRepository != nil {
		primary = *manifest.PrimaryRepository
	}
	return readMirrorGitPreflight(context.Background(), core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, ""), manifest, primary)
}

func validateSuspendManifestWith(record *core.SessionRecord, config *core.Config, verified *verifiedMirror, git []mirrorGitRepository, historyOnly bool, executor core.CommandExecutor, projection *core.MaterializedSession, use suspendMirrorUse) error {
	manifest := verified.Manifest()
	if manifest.HistoryOnly != historyOnly {
		return errors.New("mirror history-only intent does not match the accepted checkpoint request")
	}
	if err := validateRecoveryMirror(record, config, manifest, git, verified.fields, projection, use, executor); err != nil {
		return err
	}
	if !historyOnly {
		missing := mirrorMissingRepositories(record, config, manifest)
		if len(missing) != 0 {
			// Name them: the repository and its capture are what an
			// operator has to look at (#1873).
			return fmt.Errorf("mirror is missing repositories: %s", strings.Join(missing, ", "))
		}
	}
	return nil
}

//sumtype:decl
type verifiedSuspendSource interface{ isVerifiedSuspendSource() }

type verifiedSuspendSourceArchive struct {
	value *core.CheckpointMetadata
}

type verifiedSuspendSourceMirror struct {
	settlement SuspendSettlement
	value      int64
}

func (verifiedSuspendSourceArchive) isVerifiedSuspendSource() {}
func (verifiedSuspendSourceMirror) isVerifiedSuspendSource()  {}

// Rust derives: Debug, Clone, Default, PartialEq, Eq
type SuspendWithoutCheckpointOutcome struct {
	Deferred bool
	Warnings []l10n.Message
}

// Rust derives: Debug, Default
type DestroyOutcome struct {
	// Safe messages for attached surfaces; diagnostics stay in daemon logs.
	Warnings []string
}

type destroyCleanup int

const (
	destroyCleanupRequired destroyCleanup = iota
	destroyCleanupBestEffort
)

func (d *DestroyOutcome) cleanup(result error, session *core.SessionRecord, resource string, policy destroyCleanup, executor core.CommandExecutor) (bool, error) {
	if result == nil {
		return true, nil
	}
	if policy == destroyCleanupRequired || executor.CancellationRequested() {
		return false, result
	}
	slog.Warn("Destroy is proceeding after cleanup failed; target resources may remain",
		"session_id", session.ID, "target_id", session.TargetTemplateID, "resource", resource, "error", alternateErrorText(result))
	d.Warnings = append(d.Warnings, fmt.Sprintf("Cleanup of the %s on target %s failed during Destroy for session %s. Resources may remain; details are in the daemon logs.", resource, session.TargetTemplateID, session.ID))
	return false, nil
}

// The durable disposition of a session stopped by the close machinery.
type SuspendSettlement int

const (
	SuspendSettlementSuspend SuspendSettlement = iota
	SuspendSettlementPermanentClose
	SuspendSettlementTemporaryStop
)

func (s SuspendSettlement) IsSuspendLike() bool {
	switch s {
	case SuspendSettlementSuspend, SuspendSettlementPermanentClose:
		return true
	case SuspendSettlementTemporaryStop:
		return false
	}
	panic(fmt.Sprintf("unclassified suspend settlement %d", s))
}

func (s SuspendSettlement) CloseKind() core.CloseKind {
	switch s {
	case SuspendSettlementPermanentClose:
		return core.CloseKindClose
	case SuspendSettlementSuspend, SuspendSettlementTemporaryStop:
		return core.CloseKindSuspend
	}
	panic(fmt.Sprintf("unclassified suspend settlement %d", s))
}

func (s SuspendSettlement) withoutCheckpoint(record *core.SessionRecord) error {
	switch s {
	case SuspendSettlementSuspend, SuspendSettlementPermanentClose:
		return store.SaveSuspendedSessionWithCloseKind(record, s.CloseKind())
	case SuspendSettlementTemporaryStop:
		return store.SaveLifecycleSession(record)
	}
	panic(fmt.Sprintf("unclassified suspend settlement %d", s))
}

func (s SuspendSettlement) withCheckpoint(record *core.SessionRecord) error {
	return s.sealing(store.RecoveryRetirement{})(record)
}

// sealing persists the close; a verified Suspend seal also retires the
// archive that it supersedes.
func (s SuspendSettlement) sealing(retire store.RecoveryRetirement) func(*core.SessionRecord) error {
	return func(record *core.SessionRecord) error {
		return retire.SaveSelectedClose(record, s.IsSuspendLike(), s.CloseKind())
	}
}

// Whether an owning session has no workspace to archive. A record still
// `Provisioning` has never had a worker connected, so there is no relay to
// latch and no harness state to capture. A record mid-close or already
// failed, with no target locator left, has no target to read a workspace
// from at all. Every other state may hold work and must take the graceful
// close's checkpoint.
func HasNothingToCheckpoint(session *core.SessionRecord) bool {
	switch session.State {
	case core.SessionStateProvisioning, core.SessionStateStartupCleanup:
		return true
	case core.SessionStateParked,
		core.SessionStateClosing,
		core.SessionStateDestroying,
		core.SessionStateError,
		core.SessionStateLost:
		return session.Target == nil
	case core.SessionStateRunning,
		core.SessionStateDisconnected,
		core.SessionStateCheckpointing,
		core.SessionStateStopped,
		core.SessionStateDestroyedWithDataLoss:
		return false
	}
	panic(fmt.Sprintf("unclassified session state %q", session.State))
}

// The slot is taken on the caller's goroutine, which blocks until the
// checkpoint holder before it lets go (Rust blocks on a runtime handle or
// a futures executor); ctx ends the wait.
func holdLiveSyncOnBlockingThread(ctx context.Context, owner *store.WorkerPermit) (*core.ProjectMemorySyncGuard, error) {
	admission := owner.Admission()
	gate, sessionID := admission.GateAndSession()
	slot := gate.ProjectMemorySyncSlot(sessionID)
	return slot.Checkpoint(ctx)
}

func removeSessionMirrorData(sessionID string) error {
	path := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove session mirror %s: %w", path, err)
	}
	return nil
}

func retiredCheckpointForDestroy(sessionID string) (*core.CheckpointMetadata, error) {
	current, err := store.LoadSessionCheckpoint(sessionID)
	if err != nil {
		return nil, err
	}
	return current, retainHistoryBeforeDestroy(sessionID, current, true)
}

func finishRetiredSessionDestroy(sessionID string, current *core.CheckpointMetadata) error {
	if err := removeSessionCheckpointArchives(sessionID, current); err != nil {
		return err
	}
	if err := removeSessionMirrorData(sessionID); err != nil {
		return err
	}
	attachments, err := core.AttachmentStoreController(sessionID)
	if err != nil {
		return err
	}
	if err := attachments.RemoveSessionData(); err != nil {
		return fmt.Errorf("remove retired-harness session image attachments: %w", err)
	}
	if _, err := store.DeleteRetiredHarnessSession(sessionID); err != nil {
		return err
	}
	return nil
}

// Stop access to a placed environment and report whether retirement was deferred.
func teardownStoppingSession(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, ownsEnvironment bool, clonePrerequisite cloneRetirementPrerequisite) (bool, error) {
	if !ownsEnvironment {
		if err := stopBorrower(ctx, session.ID, config, executor); err != nil {
			return false, err
		}
		if err := retireWorkerRestartIntent(ctx, session.ID); err != nil {
			return false, err
		}
		return false, nil
	}
	if session.Target == nil {
		return false, nil
	}
	terminated, err := SessionConfirmedTerminatedEc2(session)
	if err != nil {
		return false, err
	}
	if !terminated {
		backend, err := targets.BackendLocator(session.Target, session, config)
		if err != nil {
			return false, err
		}
		plan, err := targets.QuiescePlan(&backend, session.ID)
		if err != nil {
			return false, err
		}
		if plan != nil {
			if err := quiesceSessionEnvironment(ctx, session, config, executor); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	if err := retireSessionEnvironmentWithClonePrerequisite(
		ctx,
		session,
		config,
		executor,
		BranchDispositionKeep,
		clonePrerequisite,
	); err != nil {
		return false, err
	}
	return false, nil
}

// retireRestartForDestroy runs after destroy acceptance and before environment
// cleanup because a retained backup can hold volumes. Success finishes the
// exact intent we loaded. Cancellation or required cleanup failure returns
// before that step. After a best-effort warning, session deletion cascades
// to the intent so a later failure still leaves the resources named for retry.
func retireRestartForDestroy(id string, executor core.CommandExecutor, onFailure func(error) error) error {
	intent, err := store.LoadSessionRestart(id)
	if err != nil || intent == nil {
		return err
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled("destroy cancelled before retiring its restart")
	}
	if plan := intent.ContainerUpgrade; plan != nil {
		terminated, err := sshTargetEc2Terminated(plan.Locator.SSH)
		if err != nil {
			return err
		}
		if !terminated {
			if err := plan.RetireForDestroy(id, executor); err != nil {
				if onFailure != nil {
					return onFailure(err)
				}
				return err
			}
		}
	}
	return store.FinishSessionRestart(id, intent.OperationID)
}

// Exact teardown proved there is no process left whose boot must be
// preserved. Retire the intent before publishing a different placement. A
// sub-agent's teardown removes only its own worker and private state, which
// is all its intent covers.
func retireWorkerRestartIntent(ctx context.Context, sessionID string) error {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return err
	}
	if intent != nil {
		return store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
	}
	return nil
}

func applyCloseCheckpointStarted(record *core.SessionRecord, updatedAt string) {
	record.State = core.SessionStateClosing
	record.UpdatedAt = updatedAt
	record.LastCheckpointError = nil
}

// What a failed close knows about the worker when it rolls the session back.
type closeRollbackWorker int

const (
	// The close failed before stopping, starting, or probing the worker, so
	// its pre-close state (or recorded source if Closing) still applies.
	closeRollbackWorkerUntouched closeRollbackWorker = iota
	// The close just observed (probed, synced, started, or reattached) a
	// live harness worker.
	closeRollbackHarnessLive
)

// Record a close whose checkpoint failed.
//
// An ordinary failure is non-destructive: the session returns to the state it
// had. A restart that left no live worker cannot return to Running, because
// nothing is listening there any more; it records `Error` so the session stops
// being polled, and keeps its target for a later resume or forced close.
// Neither can a close running on a worker started without its harness, which
// failed to open (`harness_failure`): nothing there can run a turn.
func applyCloseCheckpointFailure(record *core.SessionRecord, previous *core.SessionRecord, errorArg error, updatedAt string, harnessFailure *core.WorkerHarnessStartupFailure, worker closeRollbackWorker) {
	detail := alternateErrorText(errorArg)
	if harnessFailure != nil {
		record.State = core.SessionStateError
		text := fmt.Sprintf("the harness failed to open the session (%s), and the close could not save "+
			"the session without it; resume to retry the harness, or explicitly destroy it "+
			"with %s: %s", harnessFailure.Error(), core.MjCommand("destroy"), detail)
		record.LastError = &text
	} else if WorkerRestartLeftNoWorkerMarks(errorArg) {
		record.State = core.SessionStateError
		text := fmt.Sprintf("close failed and left the session without a live worker; retry the close, "+
			"resume from its checkpoint, or explicitly destroy it with %s: %s", core.MjCommand("destroy"), detail)
		record.LastError = &text
	} else {
		restoreRollbackState(record, previous, worker)
	}
	record.LastCheckpointError = &detail
	record.UpdatedAt = updatedAt
}

// heldRelayWorker reads what the held lease already says about the worker,
// without another probe. A checkpoint-only worker is reported separately: it
// cannot take a turn, so it is not a live harness.
func heldRelayWorker(held *controllerRelayLease) (worker closeRollbackWorker, checkpointOnly bool) {
	if *held == nil {
		return closeRollbackWorkerUntouched, false
	}
	if controllerRelayLeaseConnectionMut(held).OperationalState().CheckpointOnly {
		return closeRollbackWorkerUntouched, true
	}
	return closeRollbackHarnessLive, false
}

// The state a session goes back to when its close stops without sealing the
// relay.
//
// With a live harness, Disconnected and Checkpointing keep their own state and
// every other state runs again: Error or Lost would keep a live harness out of
// the sessions that are polled, and a Closing row's recorded source does not
// apply to a worker that is running.
//
// Otherwise the worker is as the close found it. A Closing row accepted from
// Error or Lost goes back to that state, which its stored source remembers;
// any other Closing is only the intent of this close, whose relay is still
// open, so the session is running.
func stateAfterCloseRollback(previous *core.SessionRecord, worker closeRollbackWorker) core.SessionState {
	if worker == closeRollbackHarnessLive {
		switch previous.State {
		case core.SessionStateDisconnected, core.SessionStateCheckpointing:
			return previous.State
		default:
			return core.SessionStateRunning
		}
	}
	if previous.State != core.SessionStateClosing {
		return previous.State
	}
	if source := previous.StateBeforeClose(); source == core.SessionStateError || source == core.SessionStateLost {
		return source
	}
	return core.SessionStateRunning
}

// restoreRollbackState sets the rolled-back state. A session that runs again
// out of Error or Lost no longer has that failure to show, so its public
// error goes; any other rollback keeps it.
func restoreRollbackState(record, previous *core.SessionRecord, worker closeRollbackWorker) {
	record.State = stateAfterCloseRollback(previous, worker)
	if record.State != core.SessionStateRunning {
		return
	}
	// StateBeforeClose is the state itself for a row that is not Closing.
	if source := previous.StateBeforeClose(); source == core.SessionStateError || source == core.SessionStateLost {
		record.LastError = nil
	}
}

func applyInterruptedCloseError(record *core.SessionRecord, errorArg error, updatedAt string) {
	destroying := record.State == core.SessionStateDestroying
	if !destroying {
		record.State = core.SessionStateClosing
	}
	record.UpdatedAt = updatedAt
	var text string
	if destroying {
		text = "target cleanup is safely retryable from its verified checkpoint: " + alternateErrorText(errorArg)
	} else {
		text = "close is safely resumable from its verified checkpoint: " + alternateErrorText(errorArg)
	}
	record.LastError = &text
}

// Conversation history alone cannot justify discarding workspace changes.
func workspaceRecoveryTimestamp(selection *restoreSelection) *string {
	if len(selection.MissingRepositories) != 0 {
		return nil
	}
	switch source := selection.Source.(type) {
	case restoreSourceMirror:
		if selection.Mirror != nil && selection.Mirror.Manifest().HistoryOnly {
			return nil
		}
		return &source.value.PublishedAt
	case restoreSourceLegacyArchive:
		return &source.value.CreatedAt
	case restoreSourceNone:
		return nil
	}
	panic(fmt.Sprintf("unknown restore source %T", selection.Source))
}

func existingCheckpointSummary(session *core.SessionRecord, selection *restoreSelection) *core.ExistingCheckpointSummary {
	timestamp := workspaceRecoveryTimestamp(selection)
	summary := core.ExistingCheckpointSummary{CreatedAt: timestamp, Verified: timestamp != nil}
	if !summary.Verified {
		if session.Checkpoint == nil {
			return nil
		}
		summary.CreatedAt = &session.Checkpoint.CreatedAt
	}
	if created, err := time.Parse(time.RFC3339, *summary.CreatedAt); err == nil {
		age := uint64(max(0, time.Since(created)/time.Second))
		summary.AgeSeconds = &age
	}
	return &summary
}
