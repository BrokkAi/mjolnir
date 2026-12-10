// Port of mj-core/src/state/source_cut_machine/model.rs and the test in
// mj-core/src/state/source_cut_machine.rs.
//
// Bounded source-cut faults; each external effect is a separate action.

package core

import (
	"errors"
	"fmt"
	"testing"
)

func TestHistoricalMoveDoesNotOwnAnUnrelatedClosingSession(t *testing.T) {
	t.Parallel()
	for _, phase := range []MovePhase{MovePhaseFailed, MovePhaseCancelled} {
		if MoveAwaitsSourceStopReconciliation(false, phase, false, SessionStateClosing, false, false, false) {
			t.Fatalf("a %s Move owns an unrelated closing session", phase)
		}
	}
	if !MoveAwaitsSourceStopReconciliation(false, MovePhaseCapturing, false, SessionStateClosing, false, false, false) {
		t.Fatal("a capturing Move does not await the source stop")
	}
	if MoveAwaitsSourceStopReconciliation(false, MovePhaseCapturing, false, SessionStateClosing, false, true, false) {
		t.Fatal("a capturing Move with a checkpoint awaits the source stop")
	}
}

type cutMutant int

const (
	cutMutantNone cutMutant = iota
	// #1758(1): final-sync slot released before the generation pin.
	cutMutantReleaseSlot
	// #1758(2): quota quiescence ignores the barrier cut.
	cutMutantUncheckedStop
	// cac165fda: stop independent children before verifying the parent.
	cutMutantChildrenEarly
	// b93d4ca74 / 458ce2a66: publication alone authorizes cleanup.
	cutMutantUnverifiedCleanup
	// 69a636967: recovery ignores durable rollback intent.
	cutMutantIgnoreRollback
	// 77cc93e54: an unpublished capture is available for recovery.
	cutMutantUnpublished
	// Remove the store's compare-and-set on the current generation.
	cutMutantStalePin
	cutMutantIgnoreSuspendPending
	cutMutantIgnoreDeferredStop
	cutMutantIgnoreUnrequestedQuotaStop
	cutMutantRestoreWithOpenBarrier
	cutMutantRestoreWithRecordedStop
	cutMutantFailWhenStopRecordedWithUnconfirmedBarrier
	cutMutantRefuseDeadCancelled
	cutMutantRequireRequestForReceipt
	cutMutantIgnoreReceiptError
)

func (m cutMutant) String() string {
	return [...]string{
		"None", "ReleaseSlot", "UncheckedStop", "ChildrenEarly", "UnverifiedCleanup",
		"IgnoreRollback", "Unpublished", "StalePin", "IgnoreSuspendPending",
		"IgnoreDeferredStop", "IgnoreUnrequestedQuotaStop", "RestoreWithOpenBarrier",
		"RestoreWithRecordedStop", "FailWhenStopRecordedWithUnconfirmedBarrier",
		"RefuseDeadCancelled", "RequireRequestForReceipt", "IgnoreReceiptError",
	}[m]
}

type cutPhase int

const (
	cutPhaseBarrier cutPhase = iota
	cutPhaseStop
	cutPhaseReceipt
	cutPhaseCapture
	cutPhaseSync
	cutPhasePin
	cutPhaseVerify
	cutPhaseChildren
	cutPhaseSeal
	cutPhaseRollback
	cutPhaseRecover
	cutPhaseRecoverStop
	cutPhaseRecoveryRefused
	cutPhaseRestoredRunning
	cutPhaseDone
	cutPhaseRecoverable
)

type cutState struct {
	phase              cutPhase
	quota              bool
	cut                bool
	work               bool
	source             bool
	relayConnected     bool
	requestRecorded    bool
	receipt            bool
	receiptError       bool
	badReceiptRecovery bool
	barrierOpen        bool
	checkpointOnly     bool
	syncSlot           bool
	published          bool
	current            uint8
	finalGen           uint8
	pinned             bool
	verified           bool
	rollback           bool
	children           bool
	destroyed          bool
	badStop            bool
	unconfirmedStop    bool
	crashUsed          bool
	cancelUsed         bool
	publishUsed        bool
	workUsed           bool
	lossUsed           bool
}

type cutAction int

const (
	cutActionAdvance cutAction = iota
	cutActionCaptureFailed
	cutActionVerifyFailed
	cutActionCrash
	cutActionCancel
	cutActionPublish
	cutActionWork
	cutActionLoseSource
	cutActionStopUnconfirmed
	cutActionStopRejected
	cutActionStopUnrequested
	cutActionCloseBarrier
	cutActionLateStop
	cutActionStartCheckpointOnly
	cutActionCancelRecovery
	cutActionDisconnectRelay
	cutActionForgetRequest
	cutActionErrorReceipt
)

func (a cutAction) String() string {
	return [...]string{
		"Advance", "CaptureFailed", "VerifyFailed", "Crash", "Cancel", "Publish", "Work",
		"LoseSource", "StopUnconfirmed", "StopRejected", "StopUnrequested", "CloseBarrier",
		"LateStop", "StartCheckpointOnly", "CancelRecovery", "DisconnectRelay",
		"ForgetRequest", "ErrorReceipt",
	}[a]
}

type cutModel struct {
	mutant cutMutant
}

func (m cutModel) outcome(stage SourceCutMachineStage, succeeded bool) SourceCutMachineEffect {
	switch {
	case m.mutant == cutMutantChildrenEarly && stage == SourceCutMachineStageCapture && succeeded:
		return SourceCutMachineEffectStopChildren
	case m.mutant == cutMutantUnverifiedCleanup && stage == SourceCutMachineStageCapture && succeeded:
		return SourceCutMachineEffectSeal
	case m.mutant == cutMutantUnpublished && stage == SourceCutMachineStageCapture && !succeeded:
		return SourceCutMachineEffectPin
	}
	return SourceCutMachineAfter(stage, succeeded)
}

func (m cutModel) InitStates() []cutState {
	var states []cutState
	for _, quota := range []bool{false, true} {
		states = append(states, cutState{
			phase:          cutPhaseBarrier,
			quota:          quota,
			source:         true,
			relayConnected: true,
		})
	}
	return states
}

func (m cutModel) Actions(s cutState) []cutAction {
	var a []cutAction
	switch s.phase {
	case cutPhaseDone, cutPhaseRecoverable, cutPhaseRecoveryRefused, cutPhaseRestoredRunning:
		return a
	default:
	}
	a = append(a, cutActionAdvance)
	if s.phase == cutPhaseRecover && s.pinned && s.receipt {
		if s.requestRecorded {
			a = append(a, cutActionForgetRequest)
		}
		if !s.receiptError {
			a = append(a, cutActionErrorReceipt)
		}
	}
	if s.phase == cutPhaseRecoverStop && !s.checkpointOnly {
		a = append(a, cutActionStartCheckpointOnly)
	}
	if s.phase == cutPhaseRecoverStop && !s.cancelUsed {
		a = append(a, cutActionCancelRecovery)
	}
	if s.phase == cutPhaseRecoverStop && s.relayConnected {
		a = append(a, cutActionDisconnectRelay)
	}
	if s.phase == cutPhaseRecoverStop && s.barrierOpen {
		a = append(a, cutActionCloseBarrier)
		if !s.requestRecorded && s.source && (!s.quota || s.cut) {
			a = append(a, cutActionLateStop)
		}
	}
	if s.phase == cutPhaseStop {
		a = append(a, cutActionStopUnconfirmed)
		if s.quota {
			a = append(a, cutActionStopRejected, cutActionStopUnrequested)
		}
	}
	if s.phase == cutPhaseSync {
		a = append(a, cutActionCaptureFailed)
	}
	if s.phase == cutPhaseVerify {
		a = append(a, cutActionVerifyFailed)
	}
	if !s.crashUsed && s.phase != cutPhaseRecover {
		a = append(a, cutActionCrash)
	}
	if !s.cancelUsed && !s.rollback && s.phase != cutPhaseRollback && s.phase != cutPhaseRecover {
		a = append(a, cutActionCancel)
	}
	if !s.publishUsed && !s.syncSlot && !s.pinned {
		a = append(a, cutActionPublish)
	}
	if s.quota && !s.workUsed && (s.phase == cutPhaseBarrier || s.phase == cutPhaseStop) {
		a = append(a, cutActionWork)
	}
	if !s.lossUsed && s.source {
		a = append(a, cutActionLoseSource)
	}
	return a
}

func (m cutModel) NextState(s cutState, action cutAction) (cutState, bool) {
	n := s
	switch action {
	case cutActionForgetRequest:
		n.requestRecorded = false
	case cutActionErrorReceipt:
		n.receiptError = true
	case cutActionCancelRecovery:
		n.cancelUsed = true
	case cutActionDisconnectRelay:
		n.relayConnected = false
	case cutActionStopUnconfirmed:
		n.unconfirmedStop = true
		n.source = false
		switch PostStopError(false, m.mutant != cutMutantIgnoreSuspendPending, false, false, false, PostStopWorkerModeAbsent) {
		case PostStopErrorDecisionReturnError:
			n.phase = cutPhaseRecoverable
		case PostStopErrorDecisionAlreadyStopped:
			n.phase = cutPhaseCapture
		default:
			panic("unreachable")
		}
	case cutActionStopRejected, cutActionStopUnrequested:
		n.unconfirmedStop = true
		n.source = false
		deferred := action == cutActionStopRejected && m.mutant != cutMutantIgnoreDeferredStop
		quotaUnrequested := action == cutActionStopUnrequested && m.mutant != cutMutantIgnoreUnrequestedQuotaStop
		switch PostStopError(false, false, false, deferred, quotaUnrequested, PostStopWorkerModeAbsent) {
		case PostStopErrorDecisionRestartRefusedOriginDelta:
			n.rollback = true
			n.phase = cutPhaseRollback
		case PostStopErrorDecisionAlreadyStopped:
			n.phase = cutPhaseCapture
		default:
			panic("unreachable")
		}
	case cutActionStartCheckpointOnly:
		n.checkpointOnly = true
	case cutActionCloseBarrier:
		n.barrierOpen = false
	case cutActionLateStop:
		n.requestRecorded = true
	case cutActionPublish:
		n.publishUsed = true
		n.current++
	case cutActionWork:
		n.workUsed = true
		n.work = true
		n.cut = false
	case cutActionLoseSource:
		n.lossUsed = true
		n.source = false
	case cutActionCancel:
		n.cancelUsed = true
		n.rollback = true
		n.phase = cutPhaseRollback
	case cutActionCrash:
		n.crashUsed = true
		if s.phase == cutPhaseStop {
			n.phase = cutPhaseRecoverStop
		} else {
			n.phase = cutPhaseRecover
		}
		n.syncSlot = false
	case cutActionCaptureFailed:
		if m.outcome(SourceCutMachineStageCapture, false) == SourceCutMachineEffectPin {
			n.phase = cutPhasePin
			n.finalGen = n.current + 1
			n.syncSlot = true
		} else if m.outcome(SourceCutMachineStageCapture, false) == SourceCutMachineEffectRollback {
			n.rollback = true
			n.phase = cutPhaseRollback
		}
	case cutActionVerifyFailed:
		if SourceCutMachineAfter(SourceCutMachineStageVerify, false) == SourceCutMachineEffectRollback {
			n.rollback = true
			n.phase = cutPhaseRollback
		}
	case cutActionAdvance:
		switch s.phase {
		case cutPhaseBarrier:
			if s.quota && s.work {
				n.rollback = true
				n.phase = cutPhaseRollback
			} else {
				n.cut = true
				n.barrierOpen = true
				n.phase = cutPhaseStop
			}
		case cutPhaseStop:
			var refusal *struct{}
			if !(m.mutant == cutMutantUncheckedStop || s.cut) {
				refusal = &struct{}{}
			}
			switch {
			case !s.source:
				n.phase = cutPhaseRecoverable
			case s.quota && SourceCutMachineQuiescenceOf(false, refusal).Kind == SourceCutMachineQuiescenceRefuse:
				n.rollback = true
				n.phase = cutPhaseRollback
			default:
				n.badStop = n.badStop || (s.quota && !s.cut && s.work)
				n.requestRecorded = true
				n.phase = cutPhaseReceipt
			}
		case cutPhaseReceipt:
			if s.source {
				n.receipt = true
				n.checkpointOnly = true
				n.phase = cutPhaseCapture
			} else {
				n.phase = cutPhaseRecoverable
			}
		case cutPhaseCapture:
			if !s.source {
				n.phase = cutPhaseRecoverable
			} else {
				n.syncSlot = true
				n.phase = cutPhaseSync
			}
		case cutPhaseSync:
			if !s.source {
				n.syncSlot = false
				n.phase = cutPhaseRecoverable
			} else {
				n.current++
				n.finalGen = n.current
				n.published = true
				switch m.outcome(SourceCutMachineStageCapture, true) {
				case SourceCutMachineEffectPin:
					n.phase = cutPhasePin
				case SourceCutMachineEffectStopChildren:
					n.phase = cutPhaseChildren
				case SourceCutMachineEffectSeal:
					n.phase = cutPhaseSeal
				default:
					panic("unreachable")
				}
				if m.mutant == cutMutantReleaseSlot || m.mutant == cutMutantStalePin {
					n.syncSlot = false
				}
			}
		case cutPhasePin:
			if (!s.published || s.current != s.finalGen) &&
				!(m.mutant == cutMutantUnpublished || m.mutant == cutMutantStalePin) {
				n.rollback = true
				n.phase = cutPhaseRollback
			} else {
				n.pinned = true
				if SourceCutMachineAfter(SourceCutMachineStagePin, true) != SourceCutMachineEffectVerify {
					panic("unreachable")
				}
				n.phase = cutPhaseVerify
			}
		case cutPhaseVerify:
			n.verified = true
			if SourceCutMachineAfter(SourceCutMachineStageVerify, true) != SourceCutMachineEffectStopChildren {
				panic("unreachable")
			}
			n.phase = cutPhaseChildren
		case cutPhaseChildren:
			n.children = true
			if SourceCutMachineAfter(SourceCutMachineStageChildren, true) != SourceCutMachineEffectSeal {
				panic("unreachable")
			}
			n.phase = cutPhaseSeal
		case cutPhaseSeal:
			var decision SourceCutMachineCleanup[struct{}]
			if m.mutant == cutMutantUnverifiedCleanup {
				decision = SourceCutMachineCleanup[struct{}]{}
			} else {
				var verification error
				if !s.verified {
					verification = errors.New("unverified")
				}
				decision = SourceCutMachineCleanupOf(verification, func(error) struct{} { return struct{}{} })
			}
			if !decision.Refuse {
				n.destroyed = true
				n.pinned = false
				n.syncSlot = false
				n.phase = cutPhaseDone
			} else {
				n.rollback = true
				n.phase = cutPhaseRollback
			}
		case cutPhaseRollback:
			n.pinned = false
			n.syncSlot = false
			n.phase = cutPhaseDone
		case cutPhaseRecover:
			quiescent := SourceCutMachineRecoveryQuiescence(false, s.receipt) &&
				(m.mutant != cutMutantRequireRequestForReceipt || s.requestRecorded)
			var rollbackReason *struct{}
			if m.mutant != cutMutantIgnoreRollback {
				if s.rollback || (s.receiptError && m.mutant != cutMutantIgnoreReceiptError) {
					rollbackReason = &struct{}{}
				}
			}
			switch {
			case SourceCutMachineRecoveryOf(rollbackReason).Rollback:
				n.phase = cutPhaseRollback
			case s.pinned && quiescent:
				n.badReceiptRecovery = s.receiptError
				n.syncSlot = true
				n.phase = cutPhaseVerify
			case s.pinned || !s.source:
				n.badReceiptRecovery = s.pinned && s.receipt && !s.requestRecorded && !s.receiptError
				n.phase = cutPhaseRecoverable
			case s.requestRecorded && !quiescent:
				n.phase = cutPhaseReceipt
			default:
				n.published = false
				n.phase = cutPhaseBarrier
			}
		case cutPhaseRecoverStop:
			recovery, recoverable := SourceStopRecovery(0), false
			if !(m.mutant == cutMutantFailWhenStopRecordedWithUnconfirmedBarrier && s.barrierOpen) {
				recovery, recoverable = RecoverUnsealedSourceStop(
					!s.barrierOpen || m.mutant == cutMutantRestoreWithOpenBarrier,
					s.requestRecorded && m.mutant != cutMutantRestoreWithRecordedStop,
					s.checkpointOnly,
					!s.source && !(m.mutant == cutMutantRefuseDeadCancelled && s.cancelUsed),
				)
			}
			switch {
			case !recoverable:
				n.phase = cutPhaseRecoveryRefused
			case recovery == SourceStopRecoveryRestoreRunning:
				n.phase = cutPhaseRestoredRunning
			case s.requestRecorded && !s.receipt:
				n.phase = cutPhaseReceipt
			default:
				n.phase = cutPhaseRecoverable
			}
		default:
			panic("unreachable")
		}
	}
	return n, true
}

func (m cutModel) Properties() []ModelProperty[cutState] {
	all := []ModelProperty[cutState]{
		ModelAlwaysProperty("dead cancelled stop settles", func(s cutState) bool {
			return s.phase != cutPhaseRecoveryRefused || s.source || !s.cancelUsed
		}),
		ModelSometimesProperty("disconnected worker drains recorded stop", func(s cutState) bool {
			return !s.relayConnected && s.source && s.requestRecorded && s.phase == cutPhaseReceipt
		}),
		ModelAlwaysProperty("recorded stop settles", func(s cutState) bool {
			return s.phase != cutPhaseRecoveryRefused || !(s.requestRecorded || s.receipt)
		}),
		ModelSometimesProperty("settle after unconfirmed closure", func(s cutState) bool {
			return s.phase == cutPhaseReceipt && s.crashUsed && s.barrierOpen && s.requestRecorded
		}),
		ModelAlwaysProperty("no restore while stopping", func(s cutState) bool {
			return s.phase != cutPhaseRestoredRunning ||
				(!s.barrierOpen && !s.requestRecorded && !s.receipt && !s.checkpointOnly)
		}),
		ModelAlwaysProperty("unconfirmed stop cannot capture", func(s cutState) bool {
			if !s.unconfirmedStop {
				return true
			}
			switch s.phase {
			case cutPhaseCapture, cutPhaseSync, cutPhasePin, cutPhaseVerify, cutPhaseChildren, cutPhaseSeal:
				return false
			default:
			}
			return !s.destroyed
		}),
		ModelAlwaysProperty("receipt recovery", func(s cutState) bool { return !s.badReceiptRecovery }),
		ModelAlwaysProperty("continuous exclusion", func(s cutState) bool {
			switch s.phase {
			case cutPhaseSync, cutPhasePin, cutPhaseVerify, cutPhaseChildren, cutPhaseSeal:
				return s.syncSlot
			default:
			}
			return true
		}),
		ModelAlwaysProperty("quiescence cut", func(s cutState) bool { return !s.badStop }),
		ModelAlwaysProperty("children after verification", func(s cutState) bool { return !s.children || s.verified }),
		ModelAlwaysProperty("verified cleanup", func(s cutState) bool { return !s.destroyed || s.verified }),
		ModelAlwaysProperty("rollback intent", func(s cutState) bool { return !(s.rollback && s.destroyed) }),
		ModelAlwaysProperty("published capture", func(s cutState) bool { return !s.pinned || s.published }),
		ModelAlwaysProperty("no stale generation accepted", func(s cutState) bool { return !s.pinned || s.current == s.finalGen }),
		ModelAlwaysProperty("pin released", func(s cutState) bool { return s.phase != cutPhaseDone || !s.pinned }),
		ModelSometimesProperty("checkpoint-only recovery", func(s cutState) bool {
			return s.phase == cutPhaseRecoverStop && s.checkpointOnly
		}),
		ModelSometimesProperty("recovery before receipt", func(s cutState) bool {
			return s.phase == cutPhaseRecover && s.requestRecorded && !s.receipt
		}),
		ModelAlwaysProperty("settles", func(s cutState) bool {
			if !modelIsTerminal(m, s) {
				return true
			}
			switch s.phase {
			case cutPhaseDone, cutPhaseRecoverable, cutPhaseRecoveryRefused, cutPhaseRestoredRunning:
				return true
			default:
			}
			return false
		}),
	}
	var target string
	switch m.mutant {
	case cutMutantNone:
		return all
	case cutMutantRequireRequestForReceipt, cutMutantIgnoreReceiptError:
		target = "receipt recovery"
	case cutMutantRefuseDeadCancelled:
		target = "dead cancelled stop settles"
	case cutMutantFailWhenStopRecordedWithUnconfirmedBarrier:
		target = "recorded stop settles"
	case cutMutantRestoreWithOpenBarrier, cutMutantRestoreWithRecordedStop:
		target = "no restore while stopping"
	case cutMutantReleaseSlot:
		target = "continuous exclusion"
	case cutMutantUncheckedStop:
		target = "quiescence cut"
	case cutMutantChildrenEarly:
		target = "children after verification"
	case cutMutantUnverifiedCleanup:
		target = "verified cleanup"
	case cutMutantIgnoreRollback:
		target = "rollback intent"
	case cutMutantUnpublished:
		target = "published capture"
	case cutMutantStalePin:
		target = "no stale generation accepted"
	case cutMutantIgnoreSuspendPending, cutMutantIgnoreDeferredStop, cutMutantIgnoreUnrequestedQuotaStop:
		target = "unconfirmed stop cannot capture"
	}
	return modelKeepNamed(all, target)
}

func TestSourceCutMachineModel(t *testing.T) {
	t.Parallel()
	model := cutModel{mutant: cutMutantNone}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	checker.AssertProperties(t)
	t.Logf("states: %d total, %d unique", checker.StateCount(), checker.UniqueStateCount())
}

func TestSourceCutMachineMutants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mutant   cutMutant
		property string
	}{
		{cutMutantRequireRequestForReceipt, "receipt recovery"},
		{cutMutantIgnoreReceiptError, "receipt recovery"},
		{cutMutantRefuseDeadCancelled, "dead cancelled stop settles"},
		{cutMutantFailWhenStopRecordedWithUnconfirmedBarrier, "recorded stop settles"},
		{cutMutantRestoreWithOpenBarrier, "no restore while stopping"},
		{cutMutantRestoreWithRecordedStop, "no restore while stopping"},
		{cutMutantReleaseSlot, "continuous exclusion"},
		{cutMutantUncheckedStop, "quiescence cut"},
		{cutMutantChildrenEarly, "children after verification"},
		{cutMutantUnverifiedCleanup, "verified cleanup"},
		{cutMutantIgnoreRollback, "rollback intent"},
		{cutMutantUnpublished, "published capture"},
		{cutMutantStalePin, "no stale generation accepted"},
		{cutMutantIgnoreSuspendPending, "unconfirmed stop cannot capture"},
		{cutMutantIgnoreDeferredStop, "unconfirmed stop cannot capture"},
		{cutMutantIgnoreUnrequestedQuotaStop, "unconfirmed stop cannot capture"},
	} {
		checker := modelCheck(cutModel{mutant: tc.mutant}, 0)
		t.Logf("%v: %v", tc.mutant, checker.AssertAnyDiscovery(t, tc.property))
	}
}

type reconcilePhase int

const (
	reconcilePhaseFailedStop reconcilePhase = iota
	reconcilePhasePending
	reconcilePhaseRestart
	reconcilePhaseRunning
	reconcilePhaseRunningAfterCrash
	reconcilePhaseContinued
	reconcilePhaseTerminal
)

type reconcileState struct {
	phase      reconcilePhase
	recorded   bool
	workerDead bool
	cancelled  bool
	handoff    bool
	error      bool
	restored   bool
}

type reconcileMutant int

const (
	reconcileMutantNone reconcileMutant = iota
	reconcileMutantTerminalBeforeReconcile
	reconcileMutantContinueAfterFailure
	reconcileMutantResumeFailedAfterCrash
)

func (m reconcileMutant) String() string {
	return [...]string{"None", "TerminalBeforeReconcile", "ContinueAfterFailure", "ResumeFailedAfterCrash"}[m]
}

type reconcileAction int

const (
	reconcileActionAdvance reconcileAction = iota
	reconcileActionCrash
)

func (a reconcileAction) String() string { return [...]string{"Advance", "Crash"}[a] }

type reconcileModel struct {
	mutant reconcileMutant
}

func (m reconcileModel) InitStates() []reconcileState {
	var states []reconcileState
	for _, recorded := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			for _, handoff := range []bool{false, true} {
				for _, workerDead := range []bool{false, true} {
					states = append(states, reconcileState{
						phase:      reconcilePhaseFailedStop,
						recorded:   recorded,
						workerDead: workerDead,
						cancelled:  cancelled,
						handoff:    handoff,
					})
				}
			}
		}
	}
	return states
}

func (m reconcileModel) Actions(s reconcileState) []reconcileAction {
	var actions []reconcileAction
	if s.phase != reconcilePhaseContinued && s.phase != reconcilePhaseTerminal {
		actions = append(actions, reconcileActionAdvance)
		if s.phase == reconcilePhaseRunning {
			actions = append(actions, reconcileActionCrash)
		}
	}
	return actions
}

func (m reconcileModel) NextState(s reconcileState, action reconcileAction) (reconcileState, bool) {
	n := s
	if action == reconcileActionCrash {
		n.phase = reconcilePhaseRunningAfterCrash
		return n, true
	}
	switch s.phase {
	case reconcilePhaseFailedStop:
		awaiting := MoveAwaitsSourceStopReconciliation(
			false, MovePhaseCapturing, false, SessionStateClosing, false, false, false)
		switch FailedSourceCutOutcomeOf(s.handoff, awaiting && m.mutant != reconcileMutantTerminalBeforeReconcile) {
		case FailedSourceCutOutcomeHandoffInterrupted:
			n.phase = reconcilePhasePending
		case FailedSourceCutOutcomeAwaitStopReconciliation:
			n.error = true
			n.phase = reconcilePhasePending
		case FailedSourceCutOutcomePublishTerminal:
			n.phase = reconcilePhaseTerminal
		}
	case reconcilePhasePending:
		recovery, ok := RecoverUnsealedSourceStop(!s.workerDead, s.recorded, false, s.workerDead)
		switch {
		case ok && recovery == SourceStopRecoverySettleAcceptedStop:
			n.phase = reconcilePhaseRestart
		case ok && recovery == SourceStopRecoveryRestoreRunning:
			n.restored = true
			n.phase = reconcilePhaseRunning
		default:
			panic("the model either closes the barrier or proves worker exit")
		}
	case reconcilePhaseRestart:
		n.restored = true
		n.phase = reconcilePhaseRunning
	case reconcilePhaseRunning, reconcilePhaseRunningAfterCrash:
		cancel := s.cancelled && m.mutant != reconcileMutantContinueAfterFailure
		failed := s.error &&
			m.mutant != reconcileMutantContinueAfterFailure &&
			!(m.mutant == reconcileMutantResumeFailedAfterCrash && s.phase == reconcilePhaseRunningAfterCrash)
		switch AfterReconciledSourceStop(true, cancel, failed) {
		case ReconciledSourceStopActionContinueMove:
			n.phase = reconcilePhaseContinued
		case ReconciledSourceStopActionPublishFailure:
			n.phase = reconcilePhaseTerminal
		}
	default:
		return s, false
	}
	return n, true
}

func (m reconcileModel) Properties() []ModelProperty[reconcileState] {
	properties := []ModelProperty[reconcileState]{
		ModelSometimesProperty("dead cancelled stop restarts", func(s reconcileState) bool {
			return s.phase == reconcilePhaseRestart && s.workerDead && s.cancelled && !s.recorded
		}),
		ModelSometimesProperty("dead cancelled stop resolves", func(s reconcileState) bool {
			return s.phase == reconcilePhaseTerminal && s.workerDead && s.cancelled && s.restored
		}),
		ModelAlwaysProperty("terminal only after source restored", func(s reconcileState) bool {
			return s.phase != reconcilePhaseTerminal || s.restored
		}),
		ModelAlwaysProperty("failure does not resume move", func(s reconcileState) bool {
			return s.phase != reconcilePhaseContinued || (!s.error && !s.cancelled)
		}),
		ModelAlwaysProperty("settles", func(s reconcileState) bool {
			return !modelIsTerminal(m, s) || s.phase == reconcilePhaseTerminal || s.phase == reconcilePhaseContinued
		}),
	}
	switch m.mutant {
	case reconcileMutantNone:
		return properties
	case reconcileMutantTerminalBeforeReconcile:
		return modelKeepNamed(properties, "terminal only after source restored")
	case reconcileMutantContinueAfterFailure, reconcileMutantResumeFailedAfterCrash:
		return modelKeepNamed(properties, "failure does not resume move")
	}
	panic(fmt.Sprintf("unclassified reconcile mutant %v", m.mutant))
}

func TestSourceCutMachineReconciliationModel(t *testing.T) {
	t.Parallel()
	model := reconcileModel{mutant: reconcileMutantNone}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	checker.AssertProperties(t)
	t.Logf("reconciliation: %d total, %d unique", checker.StateCount(), checker.UniqueStateCount())
	for _, tc := range []struct {
		mutant   reconcileMutant
		property string
	}{
		{reconcileMutantTerminalBeforeReconcile, "terminal only after source restored"},
		{reconcileMutantContinueAfterFailure, "failure does not resume move"},
		{reconcileMutantResumeFailedAfterCrash, "failure does not resume move"},
	} {
		checker := modelCheck(reconcileModel{mutant: tc.mutant}, 0)
		t.Logf("%v: %v", tc.mutant, checker.AssertAnyDiscovery(t, tc.property))
	}
}

func (m cutModel) Key(s cutState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m cutModel) ValueKey(s cutState) any { return s }

func (m reconcileModel) Key(s reconcileState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m reconcileModel) ValueKey(s reconcileState) any { return s }
