// Port of mj-core/src/state/source_cut_machine.rs.
//
// Decisions for cutting a recoverable source.

package core

import "fmt"

// MoveAwaitsSourceStopReconciliation is
// source_cut_machine::move_awaits_source_stop_reconciliation.
func MoveAwaitsSourceStopReconciliation(
	inPlace bool,
	phase MovePhase,
	queueAdmissionStarted bool,
	sessionState SessionState,
	hasRecoverySession bool,
	hasCheckpoint bool,
	hasSuspendGeneration, hasRollbackDecision bool,
) bool {
	return !inPlace &&
		phase == MovePhaseCapturing &&
		!queueAdmissionStarted &&
		sessionState == SessionStateClosing &&
		!hasRecoverySession &&
		!hasCheckpoint &&
		(!hasSuspendGeneration || hasRollbackDecision)
}

type FailedSourceCutOutcome int

const (
	FailedSourceCutOutcomeHandoffInterrupted FailedSourceCutOutcome = iota
	FailedSourceCutOutcomeAwaitStopReconciliation
	FailedSourceCutOutcomePublishTerminal
)

func FailedSourceCutOutcomeOf(shutdownInterrupted, awaiting bool) FailedSourceCutOutcome {
	if shutdownInterrupted {
		return FailedSourceCutOutcomeHandoffInterrupted
	} else if awaiting {
		return FailedSourceCutOutcomeAwaitStopReconciliation
	}
	return FailedSourceCutOutcomePublishTerminal
}

type ReconciledSourceStopAction int

const (
	ReconciledSourceStopActionContinueMove ReconciledSourceStopAction = iota
	ReconciledSourceStopActionPublishFailure
)

func AfterReconciledSourceStop(activeCapturing, cancellationRequested, priorErrorRecorded bool) ReconciledSourceStopAction {
	if activeCapturing && !cancellationRequested && !priorErrorRecorded {
		return ReconciledSourceStopActionContinueMove
	}
	return ReconciledSourceStopActionPublishFailure
}

type SourceStopRecovery int

const (
	SourceStopRecoveryRestoreRunning SourceStopRecovery = iota
	SourceStopRecoverySettleAcceptedStop
)

// RecoverUnsealedSourceStop decides how to recover an unsealed source after
// its stop; false when no recovery applies.
func RecoverUnsealedSourceStop(barrierClosed, stopRecorded, checkpointOnly, workerDead bool) (SourceStopRecovery, bool) {
	if stopRecorded || checkpointOnly || workerDead {
		return SourceStopRecoverySettleAcceptedStop, true
	} else if barrierClosed {
		return SourceStopRecoveryRestoreRunning, true
	}
	return 0, false
}

type PostStopWorkerMode int

const (
	PostStopWorkerModeUnchecked PostStopWorkerMode = iota
	PostStopWorkerModeProbeFailed
	PostStopWorkerModeAbsent
	PostStopWorkerModeCheckpointOnly
	PostStopWorkerModeHarness
)

type PostStopErrorDecision int

const (
	PostStopErrorDecisionReturnError PostStopErrorDecision = iota
	PostStopErrorDecisionProbeWorker
	PostStopErrorDecisionProbeFailed
	PostStopErrorDecisionRestartRefusedOriginDelta
	PostStopErrorDecisionAlreadyStopped
	PostStopErrorDecisionClearAndRollbackDeferred
	PostStopErrorDecisionClearAndFailCheckpoint
)

// PostStopError classifies a failed stop without losing an unresolved
// durable operation.
func PostStopError(
	shutdownOrCancelled bool,
	suspendPending bool,
	upgradeFailure bool,
	deferred bool,
	moveUnrequested bool,
	mode PostStopWorkerMode,
) PostStopErrorDecision {
	if shutdownOrCancelled || suspendPending {
		return PostStopErrorDecisionReturnError
	}
	switch mode {
	case PostStopWorkerModeUnchecked:
		return PostStopErrorDecisionProbeWorker
	case PostStopWorkerModeProbeFailed:
		return PostStopErrorDecisionProbeFailed
	case PostStopWorkerModeAbsent, PostStopWorkerModeCheckpointOnly:
		if upgradeFailure || deferred || moveUnrequested {
			return PostStopErrorDecisionRestartRefusedOriginDelta
		}
		return PostStopErrorDecisionAlreadyStopped
	case PostStopWorkerModeHarness:
		if deferred {
			return PostStopErrorDecisionClearAndRollbackDeferred
		}
		return PostStopErrorDecisionClearAndFailCheckpoint
	}
	panic(fmt.Sprintf("unclassified post-stop worker mode %d", mode))
}

// SourceCutMachineRequiredProtocol selects the strongest worker capability needed by
// this cut; false when none is.
func SourceCutMachineRequiredProtocol(idleMove, mirrorSuspend, idleSuspend, skipCheckoutHolders bool) (uint32, bool) {
	if idleMove {
		return RelayIdleMoveProtocol, true
	}
	if idleSuspend || skipCheckoutHolders {
		return RelaySkipCheckoutHoldersProtocol, true
	}
	if mirrorSuspend {
		return RelayManagedWorktreeSyncProtocol, true
	}
	return 0, false
}

// SourceCutMachineQuotaRecovery: a quota cut must still name the continuation that
// the worker owns. Nil when it does not.
func SourceCutMachineQuotaRecovery(operational *RelayOperationalState) *QuotaRecovery {
	continuation := &operational.Continuation
	recovery := continuation.QuotaRecovery
	if recovery == nil {
		return nil
	}
	if !continuation.QuotaSuppressed &&
		!recovery.Submitted &&
		continuation.UserCommandID != nil && *continuation.UserCommandID == recovery.UserCommandID &&
		continuation.CompletedCommandID != nil && *continuation.CompletedCommandID == recovery.CompletedCommandID {
		return recovery
	}
	return nil
}

// SourceCutMachineRecoveryQuiescence: a recovered cut can stop its source only with
// a quiescence receipt or a source that was already parked when the
// operation began.
func SourceCutMachineRecoveryQuiescence(parked, receipt bool) bool {
	return parked || receipt
}

// SourceCutMachineRecovery is source_cut_machine::Recovery<T>: roll back for
// a reason, or verify.
type SourceCutMachineRecovery[T any] struct {
	// Rollback is set for Rollback(Reason) and clear for Verify.
	Rollback bool
	Reason   T
}

// SourceCutMachineRecoveryOf is source_cut_machine::recovery.
func SourceCutMachineRecoveryOf[T any](rollbackReason *T) SourceCutMachineRecovery[T] {
	if rollbackReason != nil {
		return SourceCutMachineRecovery[T]{Rollback: true, Reason: *rollbackReason}
	}
	return SourceCutMachineRecovery[T]{}
}

// SourceCutMachineQuiescenceKind is the variant of a SourceCutMachineQuiescence.
type SourceCutMachineQuiescenceKind int

const (
	SourceCutMachineQuiescenceAlreadyComplete SourceCutMachineQuiescenceKind = iota
	SourceCutMachineQuiescenceRefuse
	SourceCutMachineQuiescenceRequestStop
)

// SourceCutMachineQuiescence is source_cut_machine::Quiescence<T>; Reason is
// set for Refuse.
type SourceCutMachineQuiescence[T any] struct {
	Kind   SourceCutMachineQuiescenceKind
	Reason T
}

// SourceCutMachineQuiescenceOf is source_cut_machine::quiescence.
func SourceCutMachineQuiescenceOf[T any](completed bool, cutRefusal *T) SourceCutMachineQuiescence[T] {
	if completed {
		return SourceCutMachineQuiescence[T]{Kind: SourceCutMachineQuiescenceAlreadyComplete}
	} else if cutRefusal != nil {
		return SourceCutMachineQuiescence[T]{Kind: SourceCutMachineQuiescenceRefuse, Reason: *cutRefusal}
	}
	return SourceCutMachineQuiescence[T]{Kind: SourceCutMachineQuiescenceRequestStop}
}

// SourceCutMachineCleanup is source_cut_machine::Cleanup<E>: tear down, or
// refuse with the verification's error.
type SourceCutMachineCleanup[E any] struct {
	// Refuse is set for Refuse(Error) and clear for Teardown.
	Refuse bool
	Error  E
}

// SourceCutMachineCleanupOf is source_cut_machine::cleanup: teardown
// consumes the result of verifying the recovery copy.
func SourceCutMachineCleanupOf[E any](verification error, errorOf func(error) E) SourceCutMachineCleanup[E] {
	if verification == nil {
		return SourceCutMachineCleanup[E]{}
	}
	return SourceCutMachineCleanup[E]{Refuse: true, Error: errorOf(verification)}
}

type SourceCutMachineStage int

const (
	SourceCutMachineStageCapture SourceCutMachineStage = iota
	SourceCutMachineStagePin
	SourceCutMachineStageVerify
	SourceCutMachineStageChildren
)

type SourceCutMachineEffect int

const (
	SourceCutMachineEffectPin SourceCutMachineEffect = iota
	SourceCutMachineEffectVerify
	SourceCutMachineEffectStopChildren
	SourceCutMachineEffectSeal
	SourceCutMachineEffectRollback
)

// SourceCutMachineAfter decides the next effect at an external or durable
// boundary.
func SourceCutMachineAfter(stage SourceCutMachineStage, succeeded bool) SourceCutMachineEffect {
	if !succeeded {
		return SourceCutMachineEffectRollback
	}
	switch stage {
	case SourceCutMachineStageCapture:
		return SourceCutMachineEffectPin
	case SourceCutMachineStagePin:
		return SourceCutMachineEffectVerify
	case SourceCutMachineStageVerify:
		return SourceCutMachineEffectStopChildren
	case SourceCutMachineStageChildren:
		return SourceCutMachineEffectSeal
	}
	panic(fmt.Sprintf("unclassified source cut stage %d", stage))
}
