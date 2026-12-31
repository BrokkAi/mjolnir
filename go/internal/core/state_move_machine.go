// Port of mj-core/src/state/move_machine.rs.
//
// Pure decisions shared by Move recovery and worker hold repair.

package core

import (
	"bytes"
	"maps"
	"reflect"
	"slices"
)

// CloseKind is what a close intends for a session (serde snake_case).
type CloseKind string

const (
	CloseKindSuspend CloseKind = "suspend"
	CloseKindClose   CloseKind = "close"
	CloseKindRestart CloseKind = "restart"
)

// UnmarshalText rejects what serde rejects.
func (k *CloseKind) UnmarshalText(text []byte) error {
	value, ok := CloseKindFromStored(string(text))
	if !ok {
		return serdeUnknownVariant(string(text), "suspend", "close", "restart")
	}
	*k = value
	return nil
}

// AsStr is the stored spelling.
func (k CloseKind) AsStr() string {
	switch k {
	case CloseKindSuspend:
		return "suspend"
	case CloseKindClose:
		return "close"
	case CloseKindRestart:
		return "restart"
	}
	panic("unclassified close kind " + string(k))
}

// CloseKindFromStored is CloseKind::from_stored.
func CloseKindFromStored(value string) (CloseKind, bool) {
	switch value {
	case "suspend":
		return CloseKindSuspend, true
	case "close":
		return CloseKindClose, true
	case "restart":
		return CloseKindRestart, true
	default:
		return "", false
	}
}

// RecipientDisposition is whether a message recipient can still receive.
type RecipientDisposition int

const (
	RecipientDispositionLive RecipientDisposition = iota
	RecipientDispositionResumable
	RecipientDispositionClosedForGood
)

// RequestCloseKind is move_machine::request_close_kind: a permanent close
// stays one.
func RequestCloseKind(existing *CloseKind, requested CloseKind) CloseKind {
	if existing != nil && *existing == CloseKindClose {
		return CloseKindClose
	}
	return requested
}

// ActiveCloseKind is move_machine::active_close_kind; false for no kinds.
func ActiveCloseKind(kinds ...CloseKind) (CloseKind, bool) {
	var active *CloseKind
	for _, kind := range kinds {
		var next CloseKind
		switch {
		case (active != nil && *active == CloseKindClose) || kind == CloseKindClose:
			next = CloseKindClose
		case (active != nil && *active == CloseKindSuspend) || kind == CloseKindSuspend:
			next = CloseKindSuspend
		default:
			next = CloseKindRestart
		}
		active = &next
	}
	if active == nil {
		return "", false
	}
	return *active, true
}

// InProgressCloseKind is the active close intent, excluding settled durable
// close records. state is nil when the session has none.
func InProgressCloseKind(state *SessionState, durableCloseKind, inFlightCloseKind *CloseKind) (CloseKind, bool) {
	var durable *CloseKind
	if state != nil {
		switch *state {
		case SessionStateClosing:
			kind := CloseKindSuspend
			if durableCloseKind != nil {
				kind = *durableCloseKind
			}
			durable = &kind
		case SessionStateDestroying:
			kind := CloseKindClose
			if durableCloseKind != nil {
				kind = *durableCloseKind
			}
			durable = &kind
		case SessionStateStopped, SessionStateDestroyedWithDataLoss, SessionStateLost,
			SessionStateProvisioning, SessionStateStartupCleanup, SessionStateRunning,
			SessionStateDisconnected, SessionStateCheckpointing, SessionStateParked, SessionStateError:
		}
	}
	var kinds []CloseKind
	if durable != nil {
		kinds = append(kinds, *durable)
	}
	if inFlightCloseKind != nil {
		kinds = append(kinds, *inFlightCloseKind)
	}
	return ActiveCloseKind(kinds...)
}

// RecipientDispositionOf is move_machine::recipient_disposition. state is nil
// when the session has none.
func RecipientDispositionOf(
	state *SessionState,
	durableCloseKind, inFlightCloseKind *CloseKind,
	archived, isSubagent, resumeWithParent bool,
) RecipientDisposition {
	if state == nil {
		return RecipientDispositionClosedForGood
	}
	state0 := *state
	is := func(kind *CloseKind, want CloseKind) bool { return kind != nil && *kind == want }
	if is(inFlightCloseKind, CloseKindClose) || is(durableCloseKind, CloseKindClose) ||
		state0 == SessionStateDestroyedWithDataLoss || state0 == SessionStateLost ||
		(archived && (state0 == SessionStateError || state0 == SessionStateStartupCleanup)) {
		return RecipientDispositionClosedForGood
	}
	switch {
	case state0 == SessionStateStopped && durableCloseKind == nil && isSubagent && !resumeWithParent:
		return RecipientDispositionClosedForGood
	case state0 == SessionStateStopped || state0 == SessionStateClosing:
		return RecipientDispositionResumable
	case state0 == SessionStateDestroying:
		if is(durableCloseKind, CloseKindSuspend) || is(inFlightCloseKind, CloseKindSuspend) {
			return RecipientDispositionResumable
		}
		return RecipientDispositionClosedForGood
	case inFlightCloseKind != nil:
		return RecipientDispositionResumable
	}
	switch state0 {
	case SessionStateError, SessionStateStartupCleanup:
		return RecipientDispositionResumable
	case SessionStateProvisioning, SessionStateRunning, SessionStateDisconnected,
		SessionStateCheckpointing, SessionStateParked:
		return RecipientDispositionLive
	case SessionStateDestroyedWithDataLoss, SessionStateLost:
		return RecipientDispositionClosedForGood
	case SessionStateStopped, SessionStateClosing, SessionStateDestroying:
	}
	panic("unclassified session state " + string(state0))
}

// SubmissionFenceReason is why a submission is refused.
type SubmissionFenceReason int

const (
	SubmissionFenceReasonClosingForGood SubmissionFenceReason = iota
	SubmissionFenceReasonSuspending
	SubmissionFenceReasonRestarting
	SubmissionFenceReasonNotLive
)

// SubmissionFenceDecision is Allow, or Refuse with Reason.
type SubmissionFenceDecision struct {
	Refuse bool
	Reason SubmissionFenceReason
}

// SubmissionFence is move_machine::submission_fence; the command does not
// change the decision.
func SubmissionFence(disposition RecipientDisposition, inFlightClose *CloseKind, _ RelayCommand) SubmissionFenceDecision {
	refuse := func(reason SubmissionFenceReason) SubmissionFenceDecision {
		return SubmissionFenceDecision{Refuse: true, Reason: reason}
	}
	if inFlightClose != nil {
		switch *inFlightClose {
		case CloseKindClose:
			return refuse(SubmissionFenceReasonClosingForGood)
		case CloseKindSuspend:
			return refuse(SubmissionFenceReasonSuspending)
		case CloseKindRestart:
			return refuse(SubmissionFenceReasonRestarting)
		}
		panic("unclassified close kind " + string(*inFlightClose))
	}
	switch disposition {
	case RecipientDispositionClosedForGood:
		return refuse(SubmissionFenceReasonClosingForGood)
	case RecipientDispositionLive:
		return SubmissionFenceDecision{}
	case RecipientDispositionResumable:
		return refuse(SubmissionFenceReasonNotLive)
	}
	panic("unclassified recipient disposition")
}

// MoveRecoveryOwner is the durable owner of an interrupted Move, shared by
// startup and intent GC.
type MoveRecoveryOwner int

const (
	MoveRecoveryOwnerMove MoveRecoveryOwner = iota
	MoveRecoveryOwnerClose
)

// MoveRecoveryOwnerOf is move_machine::move_recovery_owner; false when
// nothing owns the interrupted Move. state is nil when the session has no
// state to read.
func MoveRecoveryOwnerOf(state *SessionState, exactCloseIntent bool) (MoveRecoveryOwner, bool) {
	var session *RecoverySession
	if state != nil {
		session = &RecoverySession{State: *state}
	}
	closeIntent := exactCloseIntent
	plan := MoveMachineRecover(RecoveryImage{Session: session, ExactCloseIntent: &closeIntent})
	if plan.Owner == nil || *plan.Owner == nil {
		return 0, false
	}
	return **plan.Owner, true
}

func recoveryOwner(state *SessionState, exactCloseIntent bool) *MoveRecoveryOwner {
	if exactCloseIntent {
		owner := MoveRecoveryOwnerClose
		return &owner
	} else if state != nil && (*state == SessionStateClosing || *state == SessionStateDestroying) {
		owner := MoveRecoveryOwnerMove
		return &owner
	}
	return nil
}

// OrphanedInPlaceMoveHoldActionKind is what to do with a durable hold after
// its Move is no longer executing.
type OrphanedInPlaceMoveHoldActionKind int

const (
	OrphanedInPlaceMoveHoldOwnedByActiveMove OrphanedInPlaceMoveHoldActionKind = iota
	OrphanedInPlaceMoveHoldRelease
	OrphanedInPlaceMoveHoldKeepUnsettled
)

// OrphanedInPlaceMoveHoldAction is the decision: OperationID is set for
// Release and KeepUnsettled; ExpectedHarnessRestarted for Release only.
type OrphanedInPlaceMoveHoldAction struct {
	Kind                     OrphanedInPlaceMoveHoldActionKind
	OperationID              string
	ExpectedHarnessRestarted *bool
}

func ClassifyOrphanedInPlaceMoveHold(hold *InPlaceMoveHold, currentMove *MoveOperation) OrphanedInPlaceMoveHoldAction {
	var owner *MoveOperation
	if currentMove != nil && currentMove.InPlace && currentMove.OperationID == hold.OperationID {
		owner = currentMove
	}
	// The Move controller settles every active or fenced in-place Move,
	// including a `DispatchReleased` one whose release has not been confirmed.
	if owner != nil && (owner.IsActive() || owner.AwaitsWorkerReload()) {
		return OrphanedInPlaceMoveHoldAction{Kind: OrphanedInPlaceMoveHoldOwnedByActiveMove}
	}
	// A settled record names the destination; a missing fence alone does not
	// prove that a started reload's destination has been recorded. Starting
	// to release the hold does: the destination is recorded before that.
	settled := owner != nil && (owner.Phase == MovePhaseCompleted ||
		(!owner.IsActive() &&
			!owner.InPlaceState.IsFenced() &&
			(owner.QueueAdmissionStarted ||
				(hold.ReloadPhase != nil && hold.ReloadPhase.Phase == InPlaceReloadPhaseFailedAfterCommit))))
	if settled || (!hold.HarnessRestarted && hold.ReloadPhase == nil) {
		action := OrphanedInPlaceMoveHoldAction{Kind: OrphanedInPlaceMoveHoldRelease, OperationID: hold.OperationID}
		if !settled {
			notRestarted := false
			action.ExpectedHarnessRestarted = &notRestarted
		}
		return action
	}
	return OrphanedInPlaceMoveHoldAction{Kind: OrphanedInPlaceMoveHoldKeepUnsettled, OperationID: hold.OperationID}
}

// RecoveryEntry is the first recovery decision, which uses the durable Move
// before consulting any external resource. In-place recovery must precede
// queue recovery because DispatchReleased also marks queue admission as
// started.
type RecoveryEntry int

const (
	RecoveryEntryInPlace RecoveryEntry = iota
	RecoveryEntryDestinationOwned
	RecoveryEntrySourceOwned
)

func RecoveryEntryOf(operation *MoveOperation) RecoveryEntry {
	if operation.InPlace {
		return RecoveryEntryInPlace
	} else if operation.QueueAdmissionStarted || operation.Phase.DestinationOwns() {
		return RecoveryEntryDestinationOwned
	}
	return RecoveryEntrySourceOwned
}

// RetryQueue: a retry without a queue option inherits the durable choice
// after queue admission starts. Before that boundary it uses the usual
// discard default. The second result is whether the choice was locked.
func RetryQueue(requested *ResumeQueueDisposition, retry *MoveOperation) (ResumeQueueDisposition, bool) {
	var locked *ResumeQueueDisposition
	if retry != nil && retry.QueueAdmissionStarted {
		queue := retry.Queue
		locked = &queue
	}
	queue := ResumeQueueDispositionDiscard
	switch {
	case requested != nil:
		queue = *requested
	case locked != nil:
		queue = *locked
	}
	return queue, locked != nil
}

// RecoveryHasReadyDestination: after an interrupted restore a running
// destination is adopted only in the phases where restore could have started
// it. Callers still verify that its profile and target match the accepted
// selection before committing ownership.
func RecoveryHasReadyDestination(phase MovePhase, state SessionState) bool {
	return (phase == MovePhaseRestoring || phase == MovePhaseDestinationStarting) &&
		state == SessionStateRunning
}

// IsParkedMoveStart identifies the attempt even before wake or after a
// failed boot. A live in-place Move holds a dispatch fence at this phase.
func (o *MoveOperation) IsParkedMoveStart() bool {
	return o.InPlace && o.Phase == MovePhaseDestinationStarting && !o.InPlaceState.IsFenced()
}

// StartsParkedSession reports whether this Move has woken the parked session
// and has not settled how its worker started. state is the stored session state.
func (o *MoveOperation) StartsParkedSession(state SessionState) bool {
	return o.IsParkedMoveStart() && state == SessionStateRunning
}

// JoinDecision is the result of joining a lifecycle request to the existing
// owner.
type JoinDecision int

const (
	JoinDecisionJoin JoinDecision = iota
	JoinDecisionDifferentRequest
	JoinDecisionDifferentOperation
	JoinDecisionDifferentWorkspace
)

func AdmitJoin(childClose, sameRequest, sameOperation, sameWorkspace, permanentCloseCompatible bool) JoinDecision {
	if !childClose && !sameRequest {
		return JoinDecisionDifferentRequest
	} else if !sameOperation {
		return JoinDecisionDifferentOperation
	} else if !permanentCloseCompatible {
		return JoinDecisionDifferentRequest
	} else if !sameWorkspace {
		return JoinDecisionDifferentWorkspace
	}
	return JoinDecisionJoin
}

type CancelDecision int

const (
	CancelDecisionRefuse CancelDecision = iota
	CancelDecisionCancel
	CancelDecisionCancelDestination
)

func AdmitCancellation(pendingUpgradeFailed, executing, movingDestination bool) CancelDecision {
	if !pendingUpgradeFailed && !executing && !movingDestination {
		return CancelDecisionRefuse
	} else if movingDestination {
		return CancelDecisionCancelDestination
	}
	return CancelDecisionCancel
}

// RecoveryNeedsFinalCaptureProbe: a pinned final capture is recovered before
// any interrupted source stop.
func RecoveryNeedsFinalCaptureProbe(operation *MoveOperation, session SessionState) bool {
	return !operation.InPlace &&
		operation.Phase == MovePhaseCapturing &&
		session == SessionStateClosing
}

// MoveMachineEventKind is the variant of a MoveMachineEvent.
type MoveMachineEventKind int

const (
	MoveMachineEventKindAccepted MoveMachineEventKind = iota
	MoveMachineEventKindCaptureStarted
	MoveMachineEventKindCapturePublished
	MoveMachineEventKindRestoreStarted
	MoveMachineEventKindDestinationStarting
	MoveMachineEventKindCancellationRequested
	MoveMachineEventKindDestinationIdentified
	MoveMachineEventKindDestinationReady
	MoveMachineEventKindDestinationStorePinned
	MoveMachineEventKindQueueAdmissionFinished
	MoveMachineEventKindSourceRetired
	MoveMachineEventKindQueueAdmitted
	MoveMachineEventKindCompleted
	MoveMachineEventKindSettledCancellation
	MoveMachineEventKindFenceEstablished
	MoveMachineEventKindFenceAborted
	MoveMachineEventKindUnfencedCancellationSettled
	MoveMachineEventKindFencedOutcomeSettled
	MoveMachineEventKindParkedMoveCompleted
	MoveMachineEventKindDeadInPlaceRetired
	MoveMachineEventKindExplicitResumeRetired
	MoveMachineEventKindReloadCommitted
	MoveMachineEventKindReloadFailedAfterCommit
	MoveMachineEventKindHandoffInstalled
	MoveMachineEventKindDispatchReleaseStarted
	MoveMachineEventKindDispatchReleaseCompleted
	MoveMachineEventKindRetry
	MoveMachineEventKindFailed
	// MoveMachineEventKindSourceReleased: the source goes back into service,
	// so what the Move captured no longer describes it. The Move stops
	// holding the source, and a later Move captures it again.
	MoveMachineEventKindSourceReleased
)

// MoveMachineEvent is a cross-target transition after the corresponding
// effect succeeds (move_machine::Event). The caller persists the returned
// operation together with any coupled record. A kind uses only the fields
// its Rust variant carries; the constructors below set them.
type MoveMachineEvent struct {
	Kind MoveMachineEventKind
	// Preparation and AcknowledgeInterruption belong to Accepted.
	Preparation             *MovePreparation
	AcknowledgeInterruption bool
	// Session belongs to DestinationIdentified.
	Session *SessionRecord
	// StoreID belongs to DestinationStorePinned and FenceEstablished.
	StoreID string
	// Phase belongs to FencedOutcomeSettled.
	Phase MovePhase
	// Reason belongs to DeadInPlaceRetired.
	Reason string
	// Queue belongs to Retry.
	Queue ResumeQueueDisposition
	// Cancelled belongs to Failed.
	Cancelled bool
}

func MoveMachineEventAccepted(preparation *MovePreparation, acknowledgeInterruption bool) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindAccepted, Preparation: preparation, AcknowledgeInterruption: acknowledgeInterruption}
}

func MoveMachineEventDestinationIdentified(session *SessionRecord) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindDestinationIdentified, Session: session}
}

func MoveMachineEventDestinationStorePinned(storeID string) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindDestinationStorePinned, StoreID: storeID}
}

func MoveMachineEventFenceEstablished(storeID string) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindFenceEstablished, StoreID: storeID}
}

func MoveMachineEventFencedOutcomeSettled(phase MovePhase) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindFencedOutcomeSettled, Phase: phase}
}

func MoveMachineEventDeadInPlaceRetired(reason string) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindDeadInPlaceRetired, Reason: reason}
}

func MoveMachineEventRetry(queue ResumeQueueDisposition) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindRetry, Queue: queue}
}

func MoveMachineEventFailed(cancelled bool) MoveMachineEvent {
	return MoveMachineEvent{Kind: MoveMachineEventKindFailed, Cancelled: cancelled}
}

// MoveMachineStep applies event to operation (move_machine::step).
func MoveMachineStep(operation *MoveOperation, event MoveMachineEvent) {
	switch event.Kind {
	case MoveMachineEventKindAccepted:
		preparation := *event.Preparation
		// Only the confirmation dialog reads the preflight. It can list every
		// untracked file, so it is not stored.
		preparation.SuspendPreflight = nil
		preparation.SuspendPreflightFailure = nil
		preparation.DroppedSettings = ""
		preparation.DroppedSettingsMessage = nil
		operation.AcceptedPreparation = &preparation
		operation.AcknowledgeInterruption = event.AcknowledgeInterruption
	case MoveMachineEventKindCaptureStarted:
		operation.Phase = MovePhaseCapturing
	case MoveMachineEventKindCapturePublished:
		operation.Phase = MovePhaseTransferring
	case MoveMachineEventKindRestoreStarted:
		operation.Phase = MovePhaseRestoring
	case MoveMachineEventKindDestinationStarting:
		operation.Phase = MovePhaseDestinationStarting
	case MoveMachineEventKindCancellationRequested:
		operation.CancellationRequested = true
	case MoveMachineEventKindDestinationIdentified:
		operation.DestinationTarget = event.Session.Target
		operation.DestinationNativeSessionID = cloneOptionalString(event.Session.NativeSessionID)
	case MoveMachineEventKindDestinationStorePinned:
		storeID := event.StoreID
		operation.DestinationStoreID = &storeID
	case MoveMachineEventKindQueueAdmissionFinished:
		operation.QueueAdmissionFinished = true
	case MoveMachineEventKindDestinationReady:
		operation.Phase = MovePhaseDestinationOwns
		operation.QueueAdmissionStarted = true
	case MoveMachineEventKindSourceRetired:
		operation.Phase = MovePhaseSourceRetired
	case MoveMachineEventKindQueueAdmitted:
		operation.Phase = MovePhaseQueueAdmitted
	case MoveMachineEventKindCompleted:
		operation.Phase = MovePhaseCompleted
		operation.Error = nil
	case MoveMachineEventKindSettledCancellation:
		operation.CancellationRequested = true
		operation.Phase = MovePhaseCancelled
		operation.Error = nil
	case MoveMachineEventKindFenceEstablished:
		operation.InPlaceState.FenceDispatch(event.StoreID)
	case MoveMachineEventKindFenceAborted:
		operation.InPlaceState.AbortFence()
	case MoveMachineEventKindUnfencedCancellationSettled:
		operation.InPlaceState.AbortFence()
		operation.Phase = MovePhaseCancelled
		operation.QueueAdmissionFinished = true
	case MoveMachineEventKindFencedOutcomeSettled:
		operation.InPlaceState.ReleaseFence()
		operation.Phase = event.Phase
		operation.QueueAdmissionFinished = event.Phase == MovePhaseCancelled
	case MoveMachineEventKindParkedMoveCompleted:
		operation.Phase = MovePhaseCompleted
		operation.QueueAdmissionFinished = true
	case MoveMachineEventKindDeadInPlaceRetired:
		if operation.Phase == MovePhaseDispatchReleased || operation.QueueAdmissionStarted {
			operation.Phase = MovePhaseCompleted
			operation.Error = nil
		} else {
			operation.Phase = MovePhaseCancelled
			reason := event.Reason
			operation.Error = &reason
		}
		operation.QueueAdmissionFinished = true
	case MoveMachineEventKindExplicitResumeRetired:
		if operation.QueueAdmissionStarted {
			operation.Phase = MovePhaseCompleted
			operation.Error = nil
		} else {
			operation.Phase = MovePhaseCancelled
			message := "Recovered through an explicit Resume operation"
			operation.Error = &message
		}
		operation.QueueAdmissionFinished = true
	case MoveMachineEventKindReloadCommitted:
		operation.InPlaceState.MarkDestinationCommitted()
	case MoveMachineEventKindReloadFailedAfterCommit:
		operation.InPlaceState.AbortFence()
		operation.Phase = MovePhaseFailed
		// The destination is committed and its worker owns the queue, so the
		// session recovers through Resume or Restart, not a retried Move.
		if operation.QueueAdmissionStarted {
			operation.QueueAdmissionFinished = true
		}
	case MoveMachineEventKindHandoffInstalled:
		operation.InPlaceState.MarkHandoffComplete()
	case MoveMachineEventKindDispatchReleaseStarted:
		operation.Phase = MovePhaseDispatchReleased
		operation.QueueAdmissionStarted = true
	case MoveMachineEventKindDispatchReleaseCompleted:
		operation.Phase = MovePhaseCompleted
		operation.InPlaceState.ReleaseFence()
		operation.QueueAdmissionFinished = true
	case MoveMachineEventKindSourceReleased:
		operation.RecoverySession = nil
		operation.SourceSnapshot = nil
		operation.Checkpoint = nil
		operation.SourceCheckpointOnly = false
		if CancelledMoveLeftSourceIntact(operation, SessionStateRunning, false) {
			operation.QueueAdmissionFinished = true
		}
	case MoveMachineEventKindRetry:
		operation.Queue = event.Queue
		operation.CancellationRequested = false
		operation.Error = nil
		operation.Refusal = nil
	case MoveMachineEventKindFailed:
		if !(operation.InPlace && operation.Phase == MovePhaseDispatchReleased) {
			if event.Cancelled {
				operation.Phase = MovePhaseCancelled
			} else {
				operation.Phase = MovePhaseFailed
			}
		}
		operation.CancellationRequested = event.Cancelled
	}
}

func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// MayRetireDeadInPlace: whether a dead in-place Move still owns a retirement
// decision.
func MayRetireDeadInPlace(operation *MoveOperation) bool {
	return operation.InPlace && !operation.IsResolved()
}

// MayRetireAfterExplicitResume: explicit Resume must not retire an admitted
// queue or a fenced worker reload. An in-place Move whose reload failed after
// its queue was released has neither left.
func MayRetireAfterExplicitResume(operation *MoveOperation) bool {
	releasedInPlace := operation.InPlace && !operation.IsActive() && operation.QueueAdmissionFinished
	return (!operation.QueueAdmissionStarted || releasedInPlace) &&
		!operation.AwaitsWorkerReload() &&
		!operation.IsResolved()
}

// CancellationIsRecordable reports whether the durable row may record a
// cancellation request. Older active phases are accepted for upgrade
// recovery without treating them as forward Move states.
func CancellationIsRecordable(phase string, inPlace, fenced bool) bool {
	var current MovePhase
	if err := current.UnmarshalText([]byte(phase)); err == nil {
		return current.IsActive() || (current == MovePhaseFailed && inPlace && fenced)
	}
	var legacy LegacyMovePhase
	return legacy.UnmarshalText([]byte(phase)) == nil && legacy.IsActive()
}

// DestinationStoreDecision: admission must use the same relay store after its
// identity is durable.
type DestinationStoreDecision int

const (
	DestinationStoreDecisionMissing DestinationStoreDecision = iota
	DestinationStoreDecisionChanged
	DestinationStoreDecisionAlreadyPinned
	DestinationStoreDecisionPin
)

func DestinationStoreDecisionOf(expected, observed *string) DestinationStoreDecision {
	switch {
	case observed == nil:
		return DestinationStoreDecisionMissing
	case expected != nil && *expected != *observed:
		return DestinationStoreDecisionChanged
	case expected != nil:
		return DestinationStoreDecisionAlreadyPinned
	}
	return DestinationStoreDecisionPin
}

// ContendedAdmission is the decision for a queued lifecycle request while
// another owner is running.
type ContendedAdmission int

const (
	ContendedAdmissionJoin ContendedAdmission = iota
	ContendedAdmissionRefuse
	ContendedAdmissionPreempt
	ContendedAdmissionCancelAutomaticAndWait
	ContendedAdmissionWait
)

// LifecycleRequest is the lifecycle requests that can contend with a Move on
// one session.
type LifecycleRequest int

const (
	LifecycleRequestMove LifecycleRequest = iota
	LifecycleRequestSuspend
	LifecycleRequestRestart
	LifecycleRequestForceDestroy
	LifecycleRequestDestroyStopped
	LifecycleRequestStopSubagent
	LifecycleRequestChildHandback
	LifecycleRequestOther
)

type AdmissionInput struct {
	Request         LifecycleRequest
	Identical       bool
	Person          bool
	First           bool
	ActiveAutomatic bool
	ActiveCommitted bool
}

// PreemptionCancelsOwner: a destroy waits for committed or teardown work
// instead of cancelling it.
func PreemptionCancelsOwner(isTeardown, retiringContainer, committed bool) bool {
	return !isTeardown && !retiringContainer && !committed
}

func LifecyclePreempts(person bool, request LifecycleRequest) bool {
	return person && (request == LifecycleRequestForceDestroy || request == LifecycleRequestStopSubagent)
}

func LifecycleAllowedWithPendingMoveQueue(request LifecycleRequest) bool {
	return request == LifecycleRequestMove || request == LifecycleRequestForceDestroy || request == LifecycleRequestStopSubagent
}

// CommitKind is the lifecycle kinds that decide whether an operation starts
// committed.
type CommitKind int

const (
	// CommitKindPark: a sub-agent's worker is being stopped and its record
	// written.
	CommitKindPark CommitKind = iota
	CommitKindCleanup
	CommitKindStartupCleanup
	CommitKindSuspend
	CommitKindRestart
	CommitKindUpgradeContainer
	CommitKindOther
)

// LifecycleStartsCommitted is move_machine::lifecycle_starts_committed:
// whether an operation admitted on a record starts committed, so that nothing
// can cancel it and `admit` waits for it instead of cancelling it.
//
// A park is short and never cancellable: it ends with the worker stopped and
// the record written, so a close that wants the child waits for it. A
// failed startup's teardown and a deferred cleanup cannot be cancelled; only
// an interruption stops their commands (daemon shutdown, EC2 host fencing,
// or a destroy that takes the session over), and their durable record stays
// for whoever finishes them. A close or a Restart admitted on a record
// that already says `Destroying` was past its point of no return before this
// daemon started: its checkpoint is sealed, or a child's final conversation is
// durable, and stopping cleanup now only strands the target.
func LifecycleStartsCommitted(kind CommitKind, recordIsDestroying bool) bool {
	switch kind {
	case CommitKindCleanup, CommitKindStartupCleanup, CommitKindPark:
		return true
	case CommitKindSuspend, CommitKindRestart, CommitKindUpgradeContainer:
		return recordIsDestroying
	case CommitKindOther:
		return false
	}
	panic("unclassified commit kind")
}

func MoveMachineAdmit(input AdmissionInput) ContendedAdmission {
	if input.Identical {
		return ContendedAdmissionJoin
	} else if !input.Person {
		return ContendedAdmissionRefuse
	} else if input.First && LifecyclePreempts(input.Person, input.Request) {
		return ContendedAdmissionPreempt
	} else if input.ActiveAutomatic && !input.ActiveCommitted {
		return ContendedAdmissionCancelAutomaticAndWait
	}
	return ContendedAdmissionWait
}

// CancelTargetKind is the variant of a CancelTarget.
type CancelTargetKind int

const (
	CancelTargetStale CancelTargetKind = iota
	CancelTargetNotRunning
	CancelTargetRunningWithoutID
	CancelTargetOperation
)

// CancelTarget is the identity selected for a Move cancellation, which
// remains fixed through all later store writes and lifecycle control
// requests. OperationID is set for CancelTargetOperation.
type CancelTarget struct {
	Kind        CancelTargetKind
	OperationID string
}

// SelectCancelTarget is move_machine::select_cancel_target. running is nil
// when no Move runs, points at nil when one runs without an ID, and at the ID
// otherwise.
func SelectCancelTarget(expected *string, running **string, durable *string) CancelTarget {
	switch {
	case expected != nil:
		if running == nil && (durable == nil || *durable != *expected) {
			return CancelTarget{Kind: CancelTargetStale}
		}
		return CancelTarget{Kind: CancelTargetOperation, OperationID: *expected}
	case running != nil && *running != nil:
		return CancelTarget{Kind: CancelTargetOperation, OperationID: **running}
	case durable != nil:
		return CancelTarget{Kind: CancelTargetOperation, OperationID: *durable}
	case running != nil:
		return CancelTarget{Kind: CancelTargetRunningWithoutID}
	}
	return CancelTarget{Kind: CancelTargetNotRunning}
}

// CancelRecovery is what a scoped cancellation may do after reloading the
// durable Move.
type CancelRecovery int

const (
	CancelRecoveryStale CancelRecovery = iota
	CancelRecoveryNotRunning
	CancelRecoveryCompleteDispatchRelease
	CancelRecoverySettleWorkerReload
)

func MoveMachineCancelRecovery(target *string, operation *MoveOperation) CancelRecovery {
	if target != nil && operation.OperationID != *target {
		return CancelRecoveryStale
	} else if operation.IsResolved() {
		return CancelRecoveryNotRunning
	} else if operation.InPlace && operation.Phase == MovePhaseDispatchReleased {
		return CancelRecoveryCompleteDispatchRelease
	} else if operation.AwaitsWorkerReload() {
		return CancelRecoverySettleWorkerReload
	}
	return CancelRecoveryNotRunning
}

// DestinationTeardownConfirmed: a source may resume only after both prepared
// destination cleanup and the restored session record confirm teardown of the
// destination.
func DestinationTeardownConfirmed(preparedCleaned bool, current *SessionRecord, previous *SessionRecord) bool {
	return preparedCleaned &&
		current != nil &&
		current.State != SessionStateError &&
		reflect.DeepEqual(current.Target, previous.Target)
}

// MoveSelectionEqual is Rust's derived PartialEq on MoveSelection: two
// selections are equal when they serialize the same.
func MoveSelectionEqual(a, b *MoveSelection) bool {
	left, leftErr := SerdeJSON(a)
	right, rightErr := SerdeJSON(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

// MoveDelegationLocked reports when a retry must keep the accepted grants.
func (o *MoveOperation) MoveDelegationLocked() bool {
	return o.HoldsRetryState() && !FailedMoveHasOnlyItsSource(o)
}

func MatchesMoveRetrySelection(operation *MoveOperation, requested *MoveSelection) bool {
	if MoveSelectionEqual(&operation.Selection, requested) {
		return true
	}
	if !FailedMoveHasOnlyItsSource(operation) {
		return false
	}
	// The requested selection with the Move's own delegation policy.
	adjusted := *requested
	adjusted.Subagents = operation.Selection.Subagents
	return MoveSelectionEqual(&operation.Selection, &adjusted)
}

func RetryMoveOperation(operation *MoveOperation, source *SessionRecord, requested *MoveSelection) bool {
	return !MoveNeedsFreshCapture(operation, source) &&
		MatchesMoveRetrySelection(operation, requested) &&
		(operation.RetryRetained() || source.LifecycleGenerationPinned)
}

// CancelledMoveLeftSourceIntact: a cancelled Move that never sealed its
// source, or that returned a parked sub-agent to its source profile, has
// nothing left to settle.
func CancelledMoveLeftSourceIntact(operation *MoveOperation, state SessionState, hasGeneration bool) bool {
	if operation.Phase != MovePhaseCancelled || operation.QueueAdmissionStarted {
		return false
	}
	if operation.InPlace {
		return state == SessionStateParked && !operation.InPlaceState.IsFenced()
	}
	return operation.RecoverySession == nil &&
		(operation.PreparedDestination == nil || !operation.PreparedDestination.OwnsResource()) &&
		!hasGeneration &&
		(state == SessionStateRunning || state == SessionStateDisconnected || state == SessionStateParked)
}

func FailedMoveHasOnlyItsSource(operation *MoveOperation) bool {
	return operation.HoldsSourceEnvironment() &&
		(operation.Phase == MovePhaseFailed || operation.Phase == MovePhaseCancelled) &&
		operation.DestinationTarget == nil &&
		(operation.PreparedDestination == nil || !operation.PreparedDestination.OwnsResource())
}

// MoveNeedsFreshCapture: a reopened source can have newer files, prompts and
// journal entries. Confirm a fresh Move from that source even if the old
// snapshot still exists.
func MoveNeedsFreshCapture(operation *MoveOperation, source *SessionRecord) bool {
	return operation.SourceSnapshot != nil &&
		FailedMoveHasOnlyItsSource(operation) &&
		source.State == SessionStateRunning &&
		source.LastProfile == operation.SourceProfileID &&
		source.Target != nil && operation.SourceTarget != nil &&
		source.Target.SameResource(operation.SourceTarget)
}

// CompletedReceiptIsSuperseded: a completed lifecycle receipt answers only
// the same replay; a new request must not inherit the old operation's
// ownership.
func CompletedReceiptIsSuperseded(activeRunning, freshRequest, sameKind, sameKey, alwaysFresh bool) bool {
	return !activeRunning && (freshRequest || !sameKind || !sameKey || alwaysFresh)
}

// OutcomeFailsClosingSource: publish an error disposition with the Move
// result when its interrupted source would otherwise remain Closing without a
// lifecycle owner.
func OutcomeFailsClosingSource(operation *MoveOperation, sessionState SessionState, failed, settledCancellation bool) bool {
	return failed &&
		!settledCancellation &&
		(operation.HoldsSourceEnvironment() ||
			(operation.InPlace && !operation.QueueAdmissionStarted)) &&
		sessionState == SessionStateClosing
}

// RecoveryContinuation is the recovery after any interrupted source-stop
// work has settled.
type RecoveryContinuation int

const (
	RecoveryContinuationResumeCapture RecoveryContinuation = iota
	RecoveryContinuationCancelBeforeInterruption
	RecoveryContinuationResumeDestination
	RecoveryContinuationAdoptReadyDestination
	RecoveryContinuationReadyDestinationMismatch
	RecoveryContinuationRollBackDestination
	RecoveryContinuationRecoverCapture
	RecoveryContinuationExplicitRetry
)

// CrossTargetMoveCapturesSource identifies source states inventoried and captured
// during a cross-target Move, including recovery before capture completes.
func CrossTargetMoveCapturesSource(state SessionState) bool {
	return state == SessionStateRunning || state == SessionStateDisconnected || state == SessionStateParked
}

func RecoveryContinuationOf(operation *MoveOperation, sessionState SessionState) RecoveryContinuation {
	sourceLive := sessionState == SessionStateRunning || sessionState == SessionStateDisconnected
	switch {
	case operation.Phase == MovePhaseCapturing && operation.IsActive() && (sourceLive || (!operation.InPlace && CrossTargetMoveCapturesSource(sessionState))) && !operation.CancellationRequested:
		return RecoveryContinuationResumeCapture
	case operation.Phase == MovePhaseCapturing && operation.InPlace && sourceLive && operation.CancellationRequested:
		return RecoveryContinuationCancelBeforeInterruption
	case operation.Phase == MovePhaseDestinationOwns || operation.Phase == MovePhaseSourceRetired || operation.Phase == MovePhaseQueueAdmitted:
		return RecoveryContinuationResumeDestination
	// Without a held source, the Running session is the source itself.
	case operation.RecoverySession != nil && RecoveryHasReadyDestination(operation.Phase, sessionState):
		return RecoveryContinuationAdoptReadyDestination
	case operation.Phase == MovePhaseTransferring || operation.Phase == MovePhaseRestoring || operation.Phase == MovePhaseDestinationStarting:
		return RecoveryContinuationRollBackDestination
	case operation.Phase == MovePhaseCapturing:
		return RecoveryContinuationRecoverCapture
	}
	return RecoveryContinuationExplicitRetry
}

// InPlaceRecovery is in-place recovery after probing the worker for a
// committed reload failure.
type InPlaceRecovery int

const (
	InPlaceRecoveryReleaseDispatch InPlaceRecovery = iota
	InPlaceRecoveryReconcileCancellation
	InPlaceRecoveryReconcileFailedReload
	InPlaceRecoveryCheckStoreAndExecute
)

func InPlaceRecoveryOf(operation *MoveOperation) InPlaceRecovery {
	if operation.Phase == MovePhaseDispatchReleased {
		return InPlaceRecoveryReleaseDispatch
	} else if operation.CancellationRequested || operation.Phase == MovePhaseCancelled {
		return InPlaceRecoveryReconcileCancellation
	} else if operation.Phase == MovePhaseFailed && operation.AwaitsWorkerReload() {
		return InPlaceRecoveryReconcileFailedReload
	}
	return InPlaceRecoveryCheckStoreAndExecute
}

// HoldReleaseStore resolves the worker hold against the store that the Move
// fenced. A hold on a recreated store is releasable only when it names this
// same operation. Foreign is set for ForeignHold; otherwise Store is the
// store to release on, nil when none.
type HoldReleaseStore struct {
	Foreign bool
	Store   *string
}

func HoldReleaseStoreOf(operationID, expectedStoreID string, liveStoreID *string, hold *InPlaceMoveHold) HoldReleaseStore {
	if hold != nil && hold.OperationID != operationID {
		return HoldReleaseStore{Foreign: true}
	} else if liveStoreID != nil && *liveStoreID == expectedStoreID {
		store := expectedStoreID
		return HoldReleaseStore{Store: &store}
	}
	if hold != nil {
		return HoldReleaseStore{Store: cloneOptionalString(liveStoreID)}
	}
	return HoldReleaseStore{}
}

// ExactMoveCloseIntent reads Move and close intent together; an
// unmatched/stale close ID is inert.
func ExactMoveCloseIntent(decodedID, rowID string, closeID *string) bool {
	return decodedID == rowID && closeID != nil && *closeID == rowID
}

// DestinationBlocksSupersedingClose: a starting destination may accept work
// before its Running state is saved. Its durable boot owner therefore also
// prevents a superseding close from treating the retained source as the only
// live copy.
func DestinationBlocksSupersedingClose(current *SessionRecord, operation *MoveOperation, bootTarget TargetLocator) bool {
	return current.State == SessionStateRunning ||
		(current.Target != nil && reflect.DeepEqual(current.Target, operation.DestinationTarget)) ||
		(bootTarget != nil && reflect.DeepEqual(current.Target, bootTarget))
}

// AcceptedStopFailureRecovery: a failed lookup after accepting a source stop
// still belongs to the accepted operation. The owner must wait for a recorded
// stop before restoring it. False when the stop was not accepted.
func AcceptedStopFailureRecovery(accepted, stopRecorded, alreadyQuiescent bool) (waitForStop bool, ok bool) {
	if !accepted {
		return false, false
	}
	return stopRecorded && !alreadyQuiescent, true
}

// ReconciliationReopensChildAdmission: a live, non-checkpoint-only relay must
// reopen its closed child admission when an in-place Move is reconciled.
func ReconciliationReopensChildAdmission(hasRequestQueue, checkpointOnly bool) bool {
	return hasRequestQueue && !checkpointOnly
}

// UnfencedCancelReopenState: a cancelled unfenced Move must reopen a live
// source's child admission before its ownership is settled.
func UnfencedCancelReopenState(hasRequestQueue bool, session *SessionRecord) (SessionState, bool) {
	if session != nil && hasRequestQueue && session.Target != nil {
		return session.State, true
	}
	return "", false
}

// ChildHandbackSupersededContinuation: a child that handed back can reject a
// quota continuation as superseded; the Move can settle without replaying
// that continuation.
func ChildHandbackSupersededContinuation(child bool, rejection *RelayErrorCode) bool {
	return child && rejection != nil && *rejection == RelayErrorCodeInvalidRequest
}

// QuotaRecoveryIsCurrent: quota continuation cannot start after its child
// turn handed back.
func QuotaRecoveryIsCurrent(operational *RelayOperationalState) bool {
	continuation := &operational.Continuation
	if continuation.QuotaSuppressed || continuation.UserCommandID == nil {
		return false
	}
	assessment := operational.Assessment
	if assessment == nil {
		return false
	}
	if !(assessment.Current() && assessment.Action != nil && *assessment.Action == AssessmentActionRecoverQuota) {
		return false
	}
	for index := range operational.RecordedHandbacks {
		if operational.RecordedHandbacks[index].Answers(assessment.TurnID) {
			return false
		}
	}
	if continuation.CompletedCommandID == nil || *continuation.CompletedCommandID != assessment.TurnID {
		return false
	}
	recovery := continuation.QuotaRecovery
	return !(recovery != nil && recovery.Submitted && recovery.CompletedCommandID == assessment.TurnID)
}

// HoldRepairAdmission: hold repair either uses an existing lifecycle owner or
// acquires the worker observation gate before inspecting and mutating the
// worker.
type HoldRepairAdmission int

const (
	HoldRepairAdmissionSkipFailedWorker HoldRepairAdmission = iota
	HoldRepairAdmissionExistingOwner
	HoldRepairAdmissionAcquireObservation
)

func HoldRepairAdmissionOf(workerFailed, hasOwner bool) HoldRepairAdmission {
	if workerFailed {
		return HoldRepairAdmissionSkipFailedWorker
	} else if hasOwner {
		return HoldRepairAdmissionExistingOwner
	}
	return HoldRepairAdmissionAcquireObservation
}

// DestinationQueueMayContinue: cancellation after the destination starts
// retains it without admitting more queued commands.
func DestinationQueueMayContinue(operation *MoveOperation) bool {
	return !operation.CancellationRequested
}

// DispatchReleaseStore determines which live store may receive an idempotent
// dispatch release; nil when none may.
func DispatchReleaseStore(expectedStoreID, liveStoreID *string, hold *InPlaceMoveHold, operationID string) *string {
	switch {
	case expectedStoreID != nil && liveStoreID != nil && *expectedStoreID == *liveStoreID:
		store := *liveStoreID
		return &store
	case hold != nil && hold.OperationID == operationID:
		return cloneOptionalString(liveStoreID)
	}
	return nil
}

// ReloadReconciliationKind is the variant of a ReloadReconciliation.
type ReloadReconciliationKind int

const (
	ReloadReconciliationFailedAfterCommit ReloadReconciliationKind = iota
	ReloadReconciliationStarting
	ReloadReconciliationStarted
	ReloadReconciliationInspectLaunch
	ReloadReconciliationNotStarted
)

// ReloadReconciliation reconciles the controller fence with the worker's
// durable reload outcome. Message is set for FailedAfterCommit.
type ReloadReconciliation struct {
	Kind    ReloadReconciliationKind
	Message string
}

func ReloadReconciliationOf(operation *MoveOperation, hold *InPlaceMoveHold) ReloadReconciliation {
	switch {
	case hold != nil && hold.ReloadPhase != nil && hold.ReloadPhase.Phase == InPlaceReloadPhaseFailedAfterCommit:
		return ReloadReconciliation{Kind: ReloadReconciliationFailedAfterCommit, Message: hold.ReloadPhase.Message}
	case hold != nil && hold.ReloadPhase != nil && hold.ReloadPhase.Phase == InPlaceReloadPhaseCommitted:
		return ReloadReconciliation{Kind: ReloadReconciliationStarting}
	case operation.InPlaceState.DestinationCommitted() ||
		(hold != nil && (hold.HarnessRestarted ||
			(hold.ReloadPhase != nil && hold.ReloadPhase.Phase == InPlaceReloadPhaseStarted))):
		return ReloadReconciliation{Kind: ReloadReconciliationStarted}
	case hold == nil:
		return ReloadReconciliation{Kind: ReloadReconciliationInspectLaunch}
	}
	return ReloadReconciliation{Kind: ReloadReconciliationNotStarted}
}

type RetryRefusal int

const (
	RetryRefusalEnvironmentChanged RetryRefusal = iota
	RetryRefusalQueueChanged
)

// ValidateMoveRetry: a retry can change its queue only before admission
// starts, and cannot change whether it retains the source environment. False
// when the retry is acceptable.
func ValidateMoveRetry(operation *MoveOperation, inPlace bool, queue ResumeQueueDisposition) (RetryRefusal, bool) {
	if operation.InPlace != inPlace {
		return RetryRefusalEnvironmentChanged, true
	} else if operation.QueueAdmissionStarted && operation.Queue != queue {
		return RetryRefusalQueueChanged, true
	}
	return 0, false
}

// RecoverySession is a durable recovery image's session, which can be
// partial: store GC reads close ownership without decoding a Move, while the
// controller has the operation but has already had close ownership decided
// by the daemon. Record is set for the Record variant; State is the variant
// State otherwise.
type RecoverySession struct {
	State  SessionState
	Record *SessionRecord
}

func (s RecoverySession) state() SessionState {
	if s.Record != nil {
		return s.Record.State
	}
	return s.State
}

type RecoveryImage struct {
	Operation        *MoveOperation
	Session          *RecoverySession
	ExactCloseIntent *bool
}

// RecoveryPlan is what a recovery image decides. A nil field means the image
// did not carry what the decision needs.
type RecoveryPlan struct {
	// Owner is nil when the caller did not supply close intent, and points at
	// nil when no one owns the interrupted Move.
	Owner                  **MoveRecoveryOwner
	Entry                  *RecoveryEntry
	Continuation           *RecoveryContinuation
	InPlace                *InPlaceRecovery
	NeedsFinalCaptureProbe bool
}

// MoveMachineRecover is move_machine::recover.
func MoveMachineRecover(image RecoveryImage) RecoveryPlan {
	operation := image.Operation
	var state *SessionState
	if image.Session != nil {
		sessionState := image.Session.state()
		state = &sessionState
	}
	plan := RecoveryPlan{}
	if operation != nil && state != nil {
		continuation := RecoveryContinuationOf(operation, *state)
		if continuation == RecoveryContinuationAdoptReadyDestination && image.Session.Record != nil {
			session := image.Session.Record
			if operation.Selection.ProfileID == nil || *operation.Selection.ProfileID != session.LastProfile ||
				operation.Selection.TargetTemplateID == nil || *operation.Selection.TargetTemplateID != session.TargetTemplateID {
				continuation = RecoveryContinuationReadyDestinationMismatch
			}
		}
		plan.Continuation = &continuation
	}
	if image.ExactCloseIntent != nil {
		owner := recoveryOwner(state, *image.ExactCloseIntent)
		plan.Owner = &owner
	}
	if operation != nil {
		entry := RecoveryEntryOf(operation)
		plan.Entry = &entry
		if operation.InPlace {
			inPlace := InPlaceRecoveryOf(operation)
			plan.InPlace = &inPlace
		}
		if state != nil {
			plan.NeedsFinalCaptureProbe = RecoveryNeedsFinalCaptureProbe(operation, *state)
		}
	}
	return plan
}

// CaptureAuthorization is the authorization sealed into the Move,
// independent of later source state.
type CaptureAuthorization struct {
	Consent *SuspendConsent
	Origins map[string]AcceptedOrigin
}

// MoveMachineCaptureAuthorization: a fresh observation cannot replace the
// authorization accepted for this Move.
func MoveMachineCaptureAuthorization(operation *MoveOperation, observed *CaptureAuthorization) CaptureAuthorization {
	_ = observed
	return CaptureAuthorization{
		Consent: &operation.Selection.Consent,
		Origins: operation.AcceptedOrigins,
	}
}

// Acceptance is the inputs captured at acceptance of a fresh Move. External
// effects and the atomic durable write remain the caller's responsibility.
type Acceptance struct {
	Source      *SessionRecord
	Preparation *MovePreparation
	OperationID string
	Fingerprint string
	Queue       ResumeQueueDisposition
	Timestamp   string
	CarriedKeys []GrantedMoveKey
}

// MoveMachineAccept is move_machine::accept.
func MoveMachineAccept(image Acceptance) MoveOperation {
	source := image.Source
	preparation := image.Preparation
	selection := &preparation.Selection
	var acceptedOrigins map[string]AcceptedOrigin
	if preparation.SuspendPreflight != nil {
		acceptedOrigins = maps.Clone(preparation.SuspendPreflight.AcceptedOrigins)
	}
	return MoveOperation{
		AcceptedOrigins:              acceptedOrigins,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		LoginRecovery:                nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                nil,
		Consent:                      selection.Consent,
		SkipKeepPaths:                slices.Clone(selection.SkipKeepPaths),
		GrantedKeys:                  image.CarriedKeys,
		GrantedEc2Rules:              []GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 InPlaceMoveState{Kind: InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		SourceCheckpointOnly:         false,
		InPlace:                      preparation.InPlace,
		OperationID:                  image.OperationID,
		Selection:                    *selection,
		SourceProfileID:              source.LastProfile,
		SourceTargetTemplateID:       source.TargetTemplateID,
		SourceTarget:                 source.Target,
		SourceNativeSessionID:        cloneOptionalString(source.NativeSessionID),
		InheritedResourceAllocation:  nil,
		InheritedAdditionalMounts:    []AdditionalMount{},
		SourceAdditionalMounts:       []AdditionalMount{},
		SourceResourceAllocation:     nil,
		DestinationTarget:            nil,
		DestinationNativeSessionID:   nil,
		DestinationStoreID:           nil,
		ConfigurationFingerprint:     image.Fingerprint,
		Checkpoint:                   nil,
		RecoverySession:              nil,
		Queue:                        image.Queue,
		Phase:                        MovePhaseCapturing,
		QueueAdmissionStarted:        false,
		QueueAdmissionFinished:       false,
		CancellationRequested:        false,
		CreatedAt:                    image.Timestamp,
		UpdatedAt:                    image.Timestamp,
		Error:                        nil,
	}
}
