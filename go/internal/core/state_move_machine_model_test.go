// Port of mj-core/src/state/move_machine/model.rs.
//
// Bounded Move models: durable images and independently changing workers,
// lifecycle requests, and daemon recovery. The source capture itself is
// abstract.

package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/bits"
	"reflect"
	"sync"
	"testing"
)

const mmOperationTemplate = `{"operation_id":"%s","selection":{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null},"source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"source_additional_mounts":[],"source_resource_allocation":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"configuration_fingerprint":"f","checkpoint":null,"recovery_session":null,"queue":"start","phase":"dispatch_released","queue_admission_started":true,"queue_admission_finished":false,"cancellation_requested":false,"created_at":"now","updated_at":"now","error":null,"in_place":true}`

// mmOperations caches the parsed operations, which every transition starts
// from; a copy is the Rust clone of a fresh parse.
var mmOperations sync.Map

func mmOperation(id string) MoveOperation {
	if cached, ok := mmOperations.Load(id); ok {
		return cached.(MoveOperation)
	}
	var operation MoveOperation
	if err := json.Unmarshal([]byte(fmt.Sprintf(mmOperationTemplate, id)), &operation); err != nil {
		panic(err)
	}
	mmOperations.Store(id, operation)
	return operation
}

var mmRetainedSource = sync.OnceValue(func() SessionRecord {
	var record SessionRecord
	text := `{"id":"s","title":"session","harness_kind":"codex","last_profile":"p","bundle_id":"b","target_template_id":"t","state":"stopped","created_at":"now","updated_at":"now"}`
	if err := json.Unmarshal([]byte(text), &record); err != nil {
		panic(err)
	}
	return record
})

func retainedSource() SessionRecord { return mmRetainedSource() }

// mmConsentEqual is Rust's derived PartialEq on SuspendConsent: two consents
// are equal when they serialize the same.
func mmConsentEqual(a, b *SuspendConsent) bool {
	left, leftErr := SerdeJSON(a)
	right, rightErr := SerdeJSON(b)
	if leftErr != nil || rightErr != nil {
		panic(fmt.Sprintf("serialize consent: %v, %v", leftErr, rightErr))
	}
	return bytes.Equal(left, right)
}

// Composition of cross-target phase changes, startup routing, and a
// competing lifecycle. It permits one crash, one target partition, one worker
// death, and one competing lifecycle request. The cut is an abstract effect.
// Worker hold/reload faults also have a separate in-place composition.

// storedSession: the session row is durable and changes only on explicit
// store writes.
type storedSession int

const (
	storedSessionSourceRunning storedSession = iota
	storedSessionStopped
	storedSessionDestinationRunning
	storedSessionMismatchedRunning
	storedSessionClosing
	storedSessionError
)

type durableOrigin int

const (
	durableOriginMissing durableOrigin = iota
	durableOriginNoOrigin
	durableOriginURLA
)

type crossStore struct {
	// stage: capture, transfer, restore, ready, owns, retired, admitted,
	// done, cancelled, retry
	stage                        uint8
	exactClose                   bool
	wrongReadyTarget             bool
	acceptedOrigin               durableOrigin
	acceptedOriginCount          int
	acceptedConsent              bool
	session                      storedSession
	destinationPlacementRecorded bool
	quotaChild                   bool
	destinationOwned             bool
	destinationOwnerRecorded     bool
	wrongReadyIdentity           bool
	queueStarted                 bool
	queueFinished                bool
	storePinned                  bool
	destinationStore             uint8
	cancelRequested              bool
}

type teardownState int

const (
	teardownNone teardownState = iota
	teardownUncertain
	teardownConfirmed
)

// mmOptBool is Option<bool>.
type mmOptBool int

const (
	mmOptBoolNone mmOptBool = iota
	mmOptBoolFalse
	mmOptBoolTrue
)

func mmSomeBool(value bool) mmOptBool {
	if value {
		return mmOptBoolTrue
	}
	return mmOptBoolFalse
}

// mmOptLifecycle is Option<LifecycleRequest>.
type mmOptLifecycle struct {
	request LifecycleRequest
	some    bool
}

type crossWorld struct {
	sourceRunning             bool
	sourceOriginChanged       bool
	authorizationLoaded       bool
	rollbackPending           bool
	cleanupSucceeded          mmOptBool
	rollbackRecorded          bool
	lookupPending             bool
	deathPending              bool
	handbackRecorded          bool
	sourceReachable           bool
	destinationReachable      bool
	destinationAlive          bool
	destinationRunning        bool
	destinationTeardown       teardownState
	sourceRestarted           bool
	queueStoreMask            uint8
	queueAckLost              bool
	destinationStoreRecreated bool
	lifecycleWaiting          mmOptLifecycle
	lifecycleRunning          bool
	lifecycleDone             bool
	draining                  bool
	recovering                bool
	crashed                   bool
}

type crossEvidence struct {
	seededRecovery               bool
	recoveryChecked              bool
	recoveryWrongOwner           bool
	recoveryMissing              bool
	recoveryAdoptedWrong         bool
	recoveryLostReady            bool
	closeRecoverySettled         bool
	closeOwnedMoveActed          bool
	expectedNoOrigin             bool
	unauthorizedCapture          bool
	unauthorizedAfterCrash       bool
	policyRetrySeen              bool
	policyRetryRefused           bool
	lookupSeen                   bool
	lookupLostOwner              bool
	supersededBootingDestination bool
	deathSeen                    bool
	staleQuotaPreflight          bool
	handbackLost                 bool
	sourcePartitionSeen          bool
	destinationPartitionSeen     bool
	recoveredStartingBeforeReady bool
	preemptedCommitted           bool
	missedUncommittedPreemption  bool
	targetRetrySeen              bool
	queueRetrySeen               bool
	changedDestination           bool
	changedQueue                 bool
	restartedWithoutTeardown     bool
	lifecycleSeen                bool
	drainSeen                    bool
}

type crossTargetState struct {
	store    crossStore
	world    crossWorld
	evidence crossEvidence
}

type crossTargetAction int

const (
	crossHandbackBeforeAcceptance crossTargetAction = iota
	crossQuotaPreflight
	crossBeginClosing
	crossFinishClosingDisposition
	crossSourceDies
	crossDestinationDies
	crossRecordWorkerDeath
	crossSourceUnreachable
	crossSourceReachable
	crossDestinationUnreachable
	crossDestinationReachable
	crossRetrySealedSourcePolicy
	crossSourceLookupFails
	crossResolveSourceLookup
	crossChangeSourceOrigin
	crossCutSource
	crossRecordSourceStopped
	crossCapture
	crossCaptureFails
	crossTransfer
	crossRecordDestinationPlacement
	crossStartDestination
	crossBootDestinationWorker
	crossReady
	crossRecordDestinationReady
	crossCommit
	crossRetire
	crossPinDestinationStore
	crossQueue
	crossQueueAckLost
	crossRecreateDestinationStore
	crossRetryDifferentTarget
	crossRetryDifferentQueue
	crossComplete
	crossCancel
	crossCleanupOk
	crossCleanupSuccessLive
	crossCleanupUncertain
	crossRecordRollbackSource
	crossRecordRollbackDestination
	crossRecordRollbackError
	crossObserveRollbackRecord
	crossConfirmRollback
	crossSuspend
	crossRestart
	crossDestroy
	crossChildHandback
	crossRetainCancelledDestination
	crossDrain
	crossStartLifecycle
	crossFinishLifecycle
	crossCrash
	crossWrongReadyIdentity
	crossRecover
)

var crossTargetActionNames = [...]string{
	"HandbackBeforeAcceptance", "QuotaPreflight", "BeginClosing", "FinishClosingDisposition",
	"SourceDies", "DestinationDies", "RecordWorkerDeath", "SourceUnreachable", "SourceReachable",
	"DestinationUnreachable", "DestinationReachable", "RetrySealedSourcePolicy", "SourceLookupFails",
	"ResolveSourceLookup", "ChangeSourceOrigin", "CutSource", "RecordSourceStopped", "Capture",
	"CaptureFails", "Transfer", "RecordDestinationPlacement", "StartDestination",
	"BootDestinationWorker", "Ready", "RecordDestinationReady", "Commit", "Retire",
	"PinDestinationStore", "Queue", "QueueAckLost", "RecreateDestinationStore",
	"RetryDifferentTarget", "RetryDifferentQueue", "Complete", "Cancel", "CleanupOk",
	"CleanupSuccessLive", "CleanupUncertain", "RecordRollbackSource", "RecordRollbackDestination",
	"RecordRollbackError", "ObserveRollbackRecord", "ConfirmRollback", "Suspend", "Restart",
	"Destroy", "ChildHandback", "RetainCancelledDestination", "Drain", "StartLifecycle",
	"FinishLifecycle", "Crash", "WrongReadyIdentity", "Recover",
}

func (a crossTargetAction) String() string { return crossTargetActionNames[a] }

type crossMutant int

const (
	crossMutantNone crossMutant = iota
	crossMutantOmitQueueLock
	crossMutantUnlockDestination
	crossMutantIgnoreQueueRefusal
	crossMutantAllowPendingLifecycle
	crossMutantTeardownCleanup
	crossMutantTeardownTarget
	crossMutantTeardownHealth
	crossMutantCancelCommittedPreemption
	crossMutantAdoptUnrecordedDestination
	crossMutantSplitOwnershipCommit
	crossMutantSupersedeBootingDestination
	crossMutantDropAcceptedStopOwner
	crossMutantCaptureObserved
	crossMutantDropNoOrigin
	crossMutantRetryDefaultQueue
	crossMutantAllowChangedStore
	crossMutantSealedPolicy
	crossMutantIgnoreHandbackPreflight
	crossMutantRejectHandbackSettlement
	crossMutantMoveActsOnCloseOwned
	crossMutantMissingRecovery
	crossMutantAdoptWrongDestination
	crossMutantDropStartingRecovery
	crossMutantSplitCancellationDisposition
)

type crossTargetModel struct {
	mutant crossMutant
}

func crossStage(phase MovePhase) uint8 {
	switch phase {
	case MovePhaseCapturing:
		return 0
	case MovePhaseTransferring:
		return 1
	case MovePhaseRestoring:
		return 2
	case MovePhaseDestinationStarting:
		return 3
	case MovePhaseDestinationOwns:
		return 4
	case MovePhaseSourceRetired:
		return 5
	case MovePhaseQueueAdmitted:
		return 6
	case MovePhaseCompleted:
		return 7
	case MovePhaseCancelled:
		return 8
	case MovePhaseFailed:
		return 9
	default:
		return 10
	}
}

func crossOperation(s *crossTargetState) MoveOperation {
	op := mmOperation("original")
	op.InPlace = false
	switch s.store.stage {
	case 0:
		op.Phase = MovePhaseCapturing
	case 1:
		op.Phase = MovePhaseTransferring
	case 2:
		op.Phase = MovePhaseRestoring
	case 3:
		op.Phase = MovePhaseDestinationStarting
	case 4:
		op.Phase = MovePhaseDestinationOwns
	case 5:
		op.Phase = MovePhaseSourceRetired
	case 6:
		op.Phase = MovePhaseQueueAdmitted
	case 7:
		op.Phase = MovePhaseCompleted
	case 8:
		op.Phase = MovePhaseCancelled
	default:
		op.Phase = MovePhaseFailed
	}
	if s.store.quotaChild {
		op.Queue = ResumeQueueDispositionDiscard
		reason := "quota"
		op.QuotaStopReason = &reason
	} else {
		op.Queue = ResumeQueueDispositionStart
		op.QuotaStopReason = nil
	}
	op.QueueAdmissionStarted = s.store.queueStarted
	op.CancellationRequested = s.store.cancelRequested
	if s.store.session == storedSessionClosing {
		source := retainedSource()
		op.RecoverySession = &source
	}
	return op
}

func (m crossTargetModel) InitStates() []crossTargetState {
	var states []crossTargetState
	for _, quotaChild := range []bool{false, true} {
		expectedNoOrigin := quotaChild
		accepted := acceptedFixture(expectedNoOrigin, "original")
		if m.mutant == crossMutantDropNoOrigin && expectedNoOrigin {
			delete(accepted.AcceptedOrigins, "repo")
		}
		durable, err := json.Marshal(accepted)
		if err != nil {
			panic(err)
		}
		var restored MoveOperation
		if err := json.Unmarshal(durable, &restored); err != nil {
			panic(err)
		}
		accepted = restored
		acceptedOrigin := durableOriginMissing
		if origin, ok := accepted.AcceptedOrigins["repo"]; ok {
			switch {
			case origin == (AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin}):
				acceptedOrigin = durableOriginNoOrigin
			case origin == (AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: "origin-a"}):
				acceptedOrigin = durableOriginURLA
			}
		}
		anyConsent := SuspendConsent{DiscardUntracked: UntrackedConsent{Kind: ConsentAny}}
		acceptedConsent := mmConsentEqual(&accepted.Selection.Consent, &anyConsent)
		stage := uint8(0)
		if quotaChild {
			stage = 11
		}
		states = append(states, crossTargetState{
			store: crossStore{
				stage:               stage,
				acceptedOrigin:      acceptedOrigin,
				acceptedOriginCount: len(accepted.AcceptedOrigins),
				acceptedConsent:     acceptedConsent,
				session:             storedSessionSourceRunning,
				quotaChild:          quotaChild,
				destinationStore:    1,
			},
			world: crossWorld{
				sourceRunning:        true,
				authorizationLoaded:  true,
				sourceReachable:      true,
				destinationReachable: true,
			},
			evidence: crossEvidence{expectedNoOrigin: expectedNoOrigin},
		})
	}
	base := states[0]
	for stage := uint8(0); stage <= 9; stage++ {
		for _, image := range []struct {
			ready, closing bool
			mismatch       int
		}{
			{false, false, 0},
			{false, true, 0},
			{true, false, 0},
			{true, false, 1},
			{true, false, 2},
		} {
			if (stage == 8 && image.closing) || (stage < 2 && image.mismatch != 0) {
				continue
			}
			if stage >= 4 && stage <= 6 && (!image.ready || image.mismatch != 0) {
				continue
			}
			for _, exactClose := range []bool{false, true} {
				seeded := base
				seeded.store.stage = stage
				seeded.evidence.seededRecovery = true
				seeded.world.crashed = true
				seeded.world.recovering = true
				seeded.world.authorizationLoaded = false
				seeded.store.exactClose = exactClose
				seeded.store.wrongReadyIdentity = image.mismatch != 0
				seeded.store.wrongReadyTarget = image.mismatch == 2
				switch {
				case image.closing:
					seeded.store.session = storedSessionClosing
				case image.mismatch != 0:
					seeded.store.session = storedSessionMismatchedRunning
				case image.ready && stage < 2:
					seeded.store.session = storedSessionSourceRunning
				case image.ready:
					seeded.store.session = storedSessionDestinationRunning
				default:
					seeded.store.session = storedSessionStopped
				}
				seeded.world.sourceRunning = stage < 2 && image.ready
				seeded.world.destinationAlive = stage >= 2 && image.ready
				seeded.world.destinationRunning = stage >= 2 && image.ready
				seeded.store.destinationOwned = stage >= 4 && stage <= 6
				seeded.store.destinationOwnerRecorded = seeded.store.destinationOwned
				seeded.store.queueStarted = seeded.store.destinationOwned || stage == 7
				seeded.store.queueFinished = stage == 6 || stage == 7
				seeded.world.queueStoreMask = 0
				if stage == 6 || stage == 7 {
					seeded.world.queueStoreMask = 1
				}
				states = append(states, seeded)
			}
		}
	}
	return states
}

func (m crossTargetModel) Actions(s crossTargetState) []crossTargetAction {
	var actions []crossTargetAction
	if s.evidence.seededRecovery {
		if s.evidence.closeRecoverySettled {
			return actions
		}
		if !s.evidence.recoveryChecked {
			return append(actions, crossRecover)
		}
		// Seeded crash images continue under a stable, reachable environment.
		live := s
		live.evidence.seededRecovery = false
		for _, action := range m.Actions(live) {
			if (action == crossCancel && s.store.stage == 0 && s.store.session == storedSessionClosing) ||
				action == crossRetainCancelledDestination ||
				action == crossCleanupOk ||
				action == crossRecordRollbackSource ||
				action == crossConfirmRollback ||
				action == crossCutSource ||
				action == crossRecordSourceStopped ||
				action == crossCapture ||
				action == crossTransfer ||
				action == crossRecordDestinationPlacement ||
				action == crossStartDestination ||
				action == crossBootDestinationWorker ||
				action == crossReady ||
				action == crossRecordDestinationReady ||
				action == crossCommit ||
				action == crossRetire ||
				action == crossPinDestinationStore ||
				action == crossQueue ||
				action == crossComplete ||
				action == crossStartLifecycle ||
				action == crossFinishLifecycle ||
				action == crossFinishClosingDisposition {
				actions = append(actions, action)
				break
			}
		}
		return actions
	}
	if s.store.stage == 11 {
		if !s.world.handbackRecorded {
			actions = append(actions, crossHandbackBeforeAcceptance)
		}
		return append(actions, crossQuotaPreflight)
	}
	// Once the capture mutant's effect is visible, further operations do not
	// change its authorization counterexample.
	if (m.mutant == crossMutantCaptureObserved || m.mutant == crossMutantDropNoOrigin) && !s.world.sourceRunning {
		return actions
	}
	if !s.world.sourceReachable {
		actions = append(actions, crossSourceReachable)
	}
	if !s.world.destinationReachable {
		actions = append(actions, crossDestinationReachable)
	}
	if s.world.recovering {
		if s.store.stage == 3 &&
			s.store.session == storedSessionDestinationRunning &&
			!s.store.wrongReadyIdentity {
			actions = append(actions, crossWrongReadyIdentity)
		}
		if s.world.sourceReachable && s.world.destinationReachable {
			actions = append(actions, crossRecover)
		}
		return actions
	}
	if s.store.stage == 9 &&
		s.store.session == storedSessionStopped &&
		!s.store.queueStarted &&
		!s.evidence.policyRetrySeen {
		actions = append(actions, crossRetrySealedSourcePolicy)
	}
	if s.store.stage == 8 && s.store.session == storedSessionClosing {
		if !s.world.crashed {
			actions = append(actions, crossCrash)
		}
		return append(actions, crossFinishClosingDisposition)
	}
	if s.store.stage == 0 &&
		s.store.session == storedSessionClosing &&
		!s.store.cancelRequested {
		if !s.world.crashed {
			actions = append(actions, crossCrash)
		}
		return append(actions, crossCancel)
	}
	if s.world.deathPending {
		if !s.world.crashed {
			actions = append(actions, crossCrash)
		}
		return append(actions, crossRecordWorkerDeath)
	}
	if s.world.lookupPending {
		if !s.world.crashed {
			actions = append(actions, crossCrash)
		}
		return append(actions, crossResolveSourceLookup)
	}
	if (s.store.cancelRequested || s.world.rollbackPending) && s.store.stage < 4 {
		if !s.world.crashed {
			actions = append(actions, crossCrash)
		}
		if !s.evidence.lifecycleSeen {
			actions = append(actions, crossSuspend, crossRestart, crossDestroy)
			if s.store.quotaChild {
				actions = append(actions, crossChildHandback)
			}
		}
		if !s.evidence.drainSeen && s.world.cleanupSucceeded == mmOptBoolNone {
			actions = append(actions, crossDrain)
		}
		if s.world.sourceReachable && s.world.destinationReachable {
			switch {
			case s.world.cleanupSucceeded == mmOptBoolNone:
				actions = append(actions, crossCleanupOk, crossCleanupUncertain)
				if s.world.destinationAlive {
					actions = append(actions, crossCleanupSuccessLive)
				}
			case s.store.session == storedSessionClosing || s.world.rollbackRecorded:
				actions = append(actions, crossConfirmRollback)
			default:
				cleanupSucceeded := s.world.cleanupSucceeded == mmOptBoolTrue
				if !cleanupSucceeded || !s.world.destinationAlive {
					actions = append(actions, crossRecordRollbackSource)
				}
				actions = append(actions, crossRecordRollbackDestination, crossRecordRollbackError)
				if (s.store.session == storedSessionSourceRunning ||
					s.store.session == storedSessionDestinationRunning ||
					s.store.session == storedSessionMismatchedRunning) &&
					(!cleanupSucceeded ||
						!s.world.destinationAlive ||
						s.store.destinationPlacementRecorded) {
					actions = append(actions, crossObserveRollbackRecord)
				}
			}
		}
		return actions
	}
	if s.store.stage == 0 &&
		s.world.sourceRunning &&
		s.store.session == storedSessionSourceRunning &&
		!s.world.crashed &&
		!s.evidence.lifecycleSeen &&
		!s.world.sourceOriginChanged &&
		!s.evidence.lookupSeen &&
		!s.evidence.sourcePartitionSeen &&
		!s.evidence.drainSeen {
		actions = append(actions, crossBeginClosing)
	}
	if s.store.stage == 0 && s.world.sourceRunning && !s.world.sourceOriginChanged {
		actions = append(actions, crossChangeSourceOrigin)
	}
	if s.store.stage == 0 &&
		s.world.sourceRunning &&
		!s.evidence.lookupSeen &&
		!s.world.sourceOriginChanged &&
		!s.evidence.lifecycleSeen &&
		!s.evidence.sourcePartitionSeen &&
		!s.evidence.drainSeen {
		actions = append(actions, crossSourceLookupFails)
	}
	if !s.evidence.deathSeen && s.world.sourceRunning {
		actions = append(actions, crossSourceDies)
	}
	if !s.evidence.deathSeen && s.world.destinationAlive && s.store.stage < 7 {
		actions = append(actions, crossDestinationDies)
	}
	if !s.evidence.sourcePartitionSeen &&
		!s.evidence.destinationPartitionSeen &&
		s.store.stage < 3 {
		actions = append(actions, crossSourceUnreachable)
	}
	if !s.evidence.destinationPartitionSeen &&
		!s.evidence.sourcePartitionSeen &&
		s.store.stage >= 1 && s.store.stage < 7 {
		actions = append(actions, crossDestinationUnreachable)
	}
	if !s.world.crashed && s.store.stage < 7 {
		actions = append(actions, crossCrash)
	}
	if !s.evidence.drainSeen && s.store.stage < 7 {
		actions = append(actions, crossDrain)
	}
	if !s.evidence.lifecycleSeen && s.store.stage < 7 {
		actions = append(actions, crossSuspend, crossRestart, crossDestroy)
		if s.store.quotaChild {
			actions = append(actions, crossChildHandback)
		}
	}
	if !s.store.cancelRequested && s.store.stage < 7 {
		actions = append(actions, crossCancel)
	}
	if s.store.queueStarted &&
		!s.evidence.targetRetrySeen &&
		!s.evidence.queueRetrySeen &&
		(s.store.stage <= 6 || s.store.stage == 9) {
		actions = append(actions, crossRetryDifferentTarget)
	}
	if s.store.queueStarted &&
		!s.evidence.queueRetrySeen &&
		(s.store.stage <= 6 || s.store.stage == 9) {
		actions = append(actions, crossRetryDifferentQueue)
	}
	if s.world.lifecycleWaiting.some && !s.world.lifecycleDone && s.store.stage >= 7 {
		if s.world.lifecycleRunning {
			actions = append(actions, crossFinishLifecycle)
		} else {
			actions = append(actions, crossStartLifecycle)
		}
	}
	if s.store.cancelRequested && s.store.stage >= 4 && s.store.stage < 7 {
		actions = append(actions, crossRetainCancelledDestination)
		if s.store.stage == 6 {
			actions = append(actions, crossComplete)
		}
		return actions
	}
	switch {
	case s.store.stage == 0 && s.world.sourceReachable && s.world.sourceRunning:
		actions = append(actions, crossCutSource, crossCaptureFails)
	case s.store.stage == 0 && s.world.sourceReachable && s.store.session == storedSessionSourceRunning:
		actions = append(actions, crossRecordSourceStopped)
	case s.store.stage == 0 && s.world.sourceReachable:
		actions = append(actions, crossCapture, crossCaptureFails)
	case s.store.stage == 1 && s.world.sourceReachable && s.world.destinationReachable:
		actions = append(actions, crossTransfer)
	case s.store.stage == 2 && s.world.destinationReachable && !s.store.destinationPlacementRecorded:
		actions = append(actions, crossRecordDestinationPlacement)
	case s.store.stage == 2 && s.world.destinationReachable:
		actions = append(actions, crossStartDestination)
	case s.store.stage == 3 && s.world.destinationReachable && !s.world.destinationAlive:
		actions = append(actions, crossBootDestinationWorker)
	case s.store.stage == 3 && s.world.destinationReachable && !s.world.destinationRunning:
		actions = append(actions, crossReady)
	case s.store.stage == 3 && s.world.destinationReachable && s.store.session == storedSessionStopped:
		actions = append(actions, crossRecordDestinationReady)
	case s.store.stage == 3 && s.world.destinationReachable:
		actions = append(actions, crossCommit)
	case s.store.stage == 4 && s.world.sourceReachable:
		actions = append(actions, crossRetire)
	case s.store.stage == 5 && s.world.destinationReachable && !s.store.storePinned:
		actions = append(actions, crossPinDestinationStore)
	case s.store.stage == 5 && s.world.destinationReachable:
		actions = append(actions, crossQueue)
		if !s.world.queueAckLost {
			actions = append(actions, crossQueueAckLost)
		} else if !s.world.destinationStoreRecreated {
			actions = append(actions, crossRecreateDestinationStore)
		}
	case s.store.stage == 6:
		actions = append(actions, crossComplete)
	}
	return actions
}

func (m crossTargetModel) NextState(s crossTargetState, action crossTargetAction) (crossTargetState, bool) {
	n := s
	op := crossOperation(&s)
	switch action {
	case crossHandbackBeforeAcceptance:
		n.world.handbackRecorded = true
	case crossQuotaPreflight:
		snapshot := NewRelaySnapshot("s")
		operational := snapshot.OperationalState()
		request := "request"
		operational.Continuation.UserCommandID = &request
		completed := "request"
		operational.Continuation.CompletedCommandID = &completed
		assessment := TurnAssessmentPending("request", 17, 1, CompletionEvidenceBounded("QuotaLimit", nil))
		assessment.Status = StatusDeferred
		recoverQuota := AssessmentActionRecoverQuota
		assessment.Action = &recoverQuota
		operational.Assessment = &assessment
		if s.world.handbackRecorded && m.mutant != crossMutantIgnoreHandbackPreflight {
			operational.RecordedHandbacks = append(operational.RecordedHandbacks, SubagentHandback{
				CommandID:    "request",
				Message:      "done",
				RecordedAtMs: 2,
			})
		}
		admitted := QuotaRecoveryIsCurrent(&operational)
		n.evidence.staleQuotaPreflight = s.world.handbackRecorded && admitted
		if admitted {
			n.store.stage = 0
		} else {
			n.store.stage = 8
		}
	case crossBeginClosing:
		n.store.session = storedSessionClosing
	case crossFinishClosingDisposition:
		n.store.session = storedSessionError
	case crossSourceDies:
		n.world.sourceRunning = false
		n.evidence.deathSeen = true
		n.world.deathPending = true
	case crossDestinationDies:
		n.world.destinationAlive = false
		n.world.destinationRunning = false
		n.evidence.deathSeen = true
		n.world.deathPending = true
	case crossRecordWorkerDeath:
		MoveMachineStep(&op, MoveMachineEventFailed(false))
		n.store.stage = crossStage(op.Phase)
		n.world.deathPending = false
	case crossSourceUnreachable:
		n.world.sourceReachable = false
		n.evidence.sourcePartitionSeen = true
	case crossSourceReachable:
		n.world.sourceReachable = true
	case crossDestinationUnreachable:
		n.world.destinationReachable = false
		n.evidence.destinationPartitionSeen = true
	case crossDestinationReachable:
		n.world.destinationReachable = true
	case crossRetrySealedSourcePolicy:
		source := retainedSource()
		op.RecoverySession = &source
		requested := op.Selection
		policy := SubagentPolicy{Mode: SubagentPolicyNone}
		requested.Subagents = &policy
		n.evidence.policyRetryRefused = !MatchesMoveRetrySelection(&op, &requested) ||
			(m.mutant == crossMutantSealedPolicy && !moveSelectionEqual(&op.Selection, &requested))
		n.evidence.policyRetrySeen = true
	case crossSourceLookupFails:
		n.world.lookupPending = true
		n.evidence.lookupSeen = true
	case crossResolveSourceLookup:
		waitForStop, ok := AcceptedStopFailureRecovery(m.mutant != crossMutantDropAcceptedStopOwner, true, false)
		n.evidence.lookupLostOwner = !(ok && waitForStop)
		n.world.lookupPending = false
		n.store.stage = 9
	case crossChangeSourceOrigin:
		n.world.sourceOriginChanged = true
	case crossCutSource:
		accepted := acceptedFixture(s.evidence.expectedNoOrigin, "original")
		accepted.AcceptedOrigins = map[string]AcceptedOrigin{}
		switch s.store.acceptedOrigin {
		case durableOriginNoOrigin:
			accepted.AcceptedOrigins["repo"] = AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin}
		case durableOriginURLA:
			accepted.AcceptedOrigins["repo"] = AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: "origin-a"}
		case durableOriginMissing:
		}
		if !s.store.acceptedConsent {
			accepted.Selection.Consent.DiscardUntracked = UntrackedConsent{Kind: ConsentNone}
		}
		observedOperation := accepted
		observedOperation.Selection = accepted.Selection
		observedOperation.AcceptedOrigins = make(map[string]AcceptedOrigin, len(accepted.AcceptedOrigins)+1)
		for repository, origin := range accepted.AcceptedOrigins {
			observedOperation.AcceptedOrigins[repository] = origin
		}
		if s.world.sourceOriginChanged {
			observedOperation.Selection.Consent.DiscardUntracked = UntrackedConsent{Kind: ConsentNone}
			observedOperation.AcceptedOrigins["repo"] = AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: "origin-b"}
		}
		observed := MoveMachineCaptureAuthorization(&observedOperation, nil)
		var actual CaptureAuthorization
		if m.mutant == crossMutantCaptureObserved {
			actual = observed
		} else {
			actual = MoveMachineCaptureAuthorization(&accepted, &observed)
		}
		consent := SuspendConsent{DiscardUntracked: UntrackedConsent{Kind: ConsentAny}}
		expectedOrigin := AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: "origin-a"}
		if s.evidence.expectedNoOrigin {
			expectedOrigin = AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin}
		}
		repositoryOrigin, hasRepository := actual.Origins["repo"]
		n.evidence.unauthorizedCapture = !s.world.authorizationLoaded ||
			s.store.acceptedOriginCount != 1 ||
			!mmConsentEqual(actual.Consent, &consent) ||
			len(actual.Origins) != 1 ||
			!hasRepository || repositoryOrigin != expectedOrigin
		n.evidence.unauthorizedAfterCrash = s.world.crashed && n.evidence.unauthorizedCapture
		// The live observation has been consumed at the source cut.
		n.world.sourceOriginChanged = false
		n.world.sourceRunning = false
	case crossRecordSourceStopped:
		n.store.session = storedSessionStopped
	case crossCapture:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCapturePublished})
		n.store.stage = crossStage(op.Phase)
	case crossCaptureFails:
		MoveMachineStep(&op, MoveMachineEventFailed(false))
		n.store.stage = crossStage(op.Phase)
	case crossTransfer:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindRestoreStarted})
		n.store.stage = crossStage(op.Phase)
	case crossRecordDestinationPlacement:
		n.store.destinationPlacementRecorded = true
	case crossStartDestination:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDestinationStarting})
		n.store.stage = crossStage(op.Phase)
	case crossBootDestinationWorker:
		n.world.destinationAlive = true
	case crossReady:
		n.world.destinationRunning = true
	case crossRecordDestinationReady:
		n.store.session = storedSessionDestinationRunning
	case crossCommit:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDestinationReady})
		n.store.queueStarted = op.QueueAdmissionStarted && m.mutant != crossMutantOmitQueueLock
		n.store.destinationOwned = op.Phase.DestinationOwns()
		n.store.destinationOwnerRecorded = m.mutant != crossMutantSplitOwnershipCommit
		n.store.stage = crossStage(op.Phase)
	case crossRetire:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindSourceRetired})
		n.store.stage = crossStage(op.Phase)
	case crossPinDestinationStore:
		first := "first"
		if got := DestinationStoreDecisionOf(nil, &first); got != DestinationStoreDecisionPin {
			panic(fmt.Sprintf("destination_store_decision(None, Some(first)) = %v", got))
		}
		MoveMachineStep(&op, MoveMachineEventDestinationStorePinned("first"))
		n.store.storePinned = op.DestinationStoreID != nil && *op.DestinationStoreID == "first"
	case crossQueue:
		observed := "first"
		if s.world.destinationStoreRecreated {
			observed = "second"
		}
		first := "first"
		if DestinationStoreDecisionOf(&first, &observed) == DestinationStoreDecisionChanged &&
			m.mutant != crossMutantAllowChangedStore {
			n.store.stage = 9 // explicit retry after relay-store replacement
			return n, true
		}
		if op.QuotaStopReason != nil && s.world.handbackRecorded {
			rejection := RelayErrorCodeInvalidRequest
			n.evidence.handbackLost = !ChildHandbackSupersededContinuation(
				m.mutant != crossMutantRejectHandbackSettlement, &rejection)
		}
		var retrying *MoveOperation
		if m.mutant != crossMutantRetryDefaultQueue {
			retrying = &op
		}
		queue, _ := RetryQueue(nil, retrying)
		n.evidence.changedQueue = n.evidence.changedQueue || queue != op.Queue
		n.store.queueFinished = true
		if s.world.destinationStoreRecreated {
			n.world.queueStoreMask |= 2
		} else {
			n.world.queueStoreMask |= 1 << (s.store.destinationStore - 1)
		}
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindQueueAdmitted})
		n.store.stage = crossStage(op.Phase)
	case crossQueueAckLost:
		if op.QuotaStopReason != nil && s.world.handbackRecorded {
			rejection := RelayErrorCodeInvalidRequest
			n.evidence.handbackLost = !ChildHandbackSupersededContinuation(
				m.mutant != crossMutantRejectHandbackSettlement, &rejection)
		}
		n.world.queueStoreMask |= 1 << (s.store.destinationStore - 1)
		n.world.queueAckLost = true
	case crossRecreateDestinationStore:
		n.world.destinationStoreRecreated = true
	case crossRetryDifferentTarget:
		requested := op.Selection
		other := "other"
		requested.TargetTemplateID = &other
		var accepted bool
		if m.mutant == crossMutantUnlockDestination {
			accepted = MatchesMoveRetrySelection(&op, &op.Selection)
		} else {
			accepted = MatchesMoveRetrySelection(&op, &requested)
		}
		n.evidence.targetRetrySeen = true
		if accepted {
			n.store.destinationStore = 2
			n.evidence.changedDestination = true
		}
	case crossRetryDifferentQueue:
		requested := ResumeQueueDispositionStart
		if op.Queue == ResumeQueueDispositionStart {
			requested = ResumeQueueDispositionDiscard
		}
		_, refused := ValidateMoveRetry(&op, false, requested)
		n.evidence.queueRetrySeen = true
		if !refused || m.mutant == crossMutantIgnoreQueueRefusal {
			previous := op.Queue
			MoveMachineStep(&op, MoveMachineEventRetry(requested))
			n.evidence.changedQueue = n.evidence.changedQueue || op.Queue != previous
		}
	case crossComplete:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCompleted})
		n.store.stage = crossStage(op.Phase)
	case crossCancel:
		if CancellationIsRecordable(string(op.Phase), false, false) {
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCancellationRequested})
			n.store.cancelRequested = op.CancellationRequested
		}
	case crossCleanupOk, crossCleanupSuccessLive, crossCleanupUncertain:
		n.world.cleanupSucceeded = mmSomeBool(action != crossCleanupUncertain)
		if action == crossCleanupOk {
			n.world.destinationAlive = false
			n.world.destinationRunning = false
		}
	case crossRecordRollbackSource:
		n.store.destinationPlacementRecorded = false
		n.store.session = storedSessionStopped
		n.world.rollbackRecorded = true
	case crossRecordRollbackDestination:
		n.store.destinationPlacementRecorded = true
		n.store.session = storedSessionStopped
		n.world.rollbackRecorded = true
	case crossRecordRollbackError:
		n.store.destinationPlacementRecorded = false
		n.store.session = storedSessionError
		n.world.rollbackRecorded = true
	case crossObserveRollbackRecord:
		n.world.rollbackRecorded = true
	case crossConfirmRollback:
		if s.world.cleanupSucceeded == mmOptBoolNone {
			panic("cleanup was observed")
		}
		cleanupSucceeded := s.world.cleanupSucceeded == mmOptBoolTrue
		sourceRecord := retainedSource()
		currentRecord := retainedSource()
		switch s.store.session {
		case storedSessionSourceRunning, storedSessionDestinationRunning, storedSessionMismatchedRunning:
			currentRecord.State = SessionStateRunning
		case storedSessionStopped:
			currentRecord.State = SessionStateStopped
		case storedSessionClosing:
			currentRecord.State = SessionStateClosing
		case storedSessionError:
			currentRecord.State = SessionStateError
		}
		if s.store.destinationPlacementRecorded {
			currentRecord.Target = TargetLocatorLocalBare{WorkerRoot: "/destination"}
		}
		observed := DestinationTeardownConfirmed(cleanupSucceeded, &currentRecord, &sourceRecord)
		mutantRecord := currentRecord
		if m.mutant == crossMutantTeardownTarget {
			mutantRecord.Target = sourceRecord.Target
		}
		if m.mutant == crossMutantTeardownHealth {
			mutantRecord.State = SessionStateStopped
		}
		decision := DestinationTeardownConfirmed(
			cleanupSucceeded || m.mutant == crossMutantTeardownCleanup,
			&mutantRecord,
			&sourceRecord,
		)
		if decision {
			n.world.sourceRunning = true
		}
		actuallyTornDown := cleanupSucceeded &&
			currentRecord.State != SessionStateError &&
			reflect.DeepEqual(currentRecord.Target, sourceRecord.Target) &&
			!s.world.destinationAlive
		if actuallyTornDown {
			n.world.destinationTeardown = teardownConfirmed
		} else {
			n.world.destinationTeardown = teardownUncertain
		}
		n.world.sourceRestarted = n.world.sourceRestarted || (!s.world.sourceRunning && n.world.sourceRunning)
		n.evidence.restartedWithoutTeardown = n.world.sourceRestarted &&
			(n.world.destinationTeardown != teardownConfirmed || n.world.destinationAlive)
		n.world.rollbackPending = false
		failClosing := OutcomeFailsClosingSource(&op, currentRecord.State, true, false)
		if failClosing && m.mutant != crossMutantSplitCancellationDisposition {
			n.store.session = storedSessionError
		}
		if observed {
			MoveMachineStep(&op, MoveMachineEventFailed(s.store.cancelRequested))
			n.store.stage = crossStage(op.Phase)
		} else {
			n.store.stage = 9
		}
	case crossSuspend, crossRestart, crossDestroy, crossChildHandback:
		n.evidence.lifecycleSeen = true
		if action == crossChildHandback {
			n.world.handbackRecorded = true
		}
		if !s.world.draining {
			if action == crossSuspend &&
				s.store.stage == 3 &&
				s.store.destinationPlacementRecorded {
				session := retainedSource()
				destination := TargetLocator(TargetLocatorLocalBare{WorkerRoot: "/destination"})
				if s.store.destinationPlacementRecorded {
					session.Target = destination
				}
				if s.store.session == storedSessionDestinationRunning {
					session.State = SessionStateRunning
				}
				var boot TargetLocator
				if m.mutant != crossMutantSupersedeBootingDestination {
					boot = destination
				}
				n.evidence.supersededBootingDestination = !DestinationBlocksSupersedingClose(&session, &op, boot)
			}
			var request LifecycleRequest
			switch action {
			case crossSuspend:
				request = LifecycleRequestSuspend
			case crossRestart:
				request = LifecycleRequestRestart
			case crossDestroy:
				request = LifecycleRequestForceDestroy
			case crossChildHandback:
				request = LifecycleRequestChildHandback
			case crossHandbackBeforeAcceptance, crossQuotaPreflight, crossBeginClosing, crossFinishClosingDisposition,
				crossSourceDies, crossDestinationDies, crossRecordWorkerDeath, crossSourceUnreachable,
				crossSourceReachable, crossDestinationUnreachable, crossDestinationReachable, crossRetrySealedSourcePolicy,
				crossSourceLookupFails, crossResolveSourceLookup, crossChangeSourceOrigin, crossCutSource,
				crossRecordSourceStopped, crossCapture, crossCaptureFails, crossTransfer,
				crossRecordDestinationPlacement, crossStartDestination, crossBootDestinationWorker, crossReady,
				crossRecordDestinationReady, crossCommit, crossRetire, crossPinDestinationStore,
				crossQueue, crossQueueAckLost, crossRecreateDestinationStore, crossRetryDifferentTarget,
				crossRetryDifferentQueue, crossComplete, crossCancel, crossCleanupOk,
				crossCleanupSuccessLive, crossCleanupUncertain, crossRecordRollbackSource, crossRecordRollbackDestination,
				crossRecordRollbackError, crossObserveRollbackRecord, crossConfirmRollback, crossRetainCancelledDestination,
				crossDrain, crossStartLifecycle, crossFinishLifecycle, crossCrash,
				crossWrongReadyIdentity, crossRecover:
				panic("unreachable")
			}
			admission := MoveMachineAdmit(AdmissionInput{
				Request:         request,
				Identical:       false,
				Person:          request != LifecycleRequestChildHandback,
				First:           true,
				ActiveAutomatic: false,
				ActiveCommitted: s.store.destinationOwned,
			})
			n.world.lifecycleWaiting = mmOptLifecycle{}
			if admission == ContendedAdmissionWait ||
				admission == ContendedAdmissionPreempt ||
				admission == ContendedAdmissionCancelAutomaticAndWait {
				n.world.lifecycleWaiting = mmOptLifecycle{request: request, some: true}
			}
			n.world.lifecycleDone = admission == ContendedAdmissionRefuse
			if admission == ContendedAdmissionPreempt {
				cancel := PreemptionCancelsOwner(
					false,
					false,
					s.store.destinationOwned && m.mutant != crossMutantCancelCommittedPreemption,
				)
				n.evidence.missedUncommittedPreemption = !s.store.destinationOwned && !cancel
				if cancel {
					n.store.cancelRequested = true
					n.evidence.preemptedCommitted = s.store.destinationOwned
				}
			}
		}
	case crossRetainCancelledDestination:
		if DestinationQueueMayContinue(&op) {
			panic("a cancelled move's destination queue may not continue")
		}
		MoveMachineStep(&op, MoveMachineEventFailed(true))
		n.store.stage = 9
	case crossDrain:
		n.world.draining = true
		n.evidence.drainSeen = true
	case crossStartLifecycle:
		if !s.world.lifecycleWaiting.some {
			panic("waiting lifecycle request")
		}
		request := s.world.lifecycleWaiting.request
		if s.store.queueStarted &&
			!s.store.queueFinished &&
			!LifecycleAllowedWithPendingMoveQueue(request) &&
			m.mutant != crossMutantAllowPendingLifecycle {
			n.world.lifecycleDone = true
		} else {
			n.world.lifecycleRunning = true
		}
	case crossFinishLifecycle:
		n.world.lifecycleRunning = false
		n.world.lifecycleDone = true
	case crossCrash:
		n.world.cleanupSucceeded = mmOptBoolNone
		n.world.rollbackRecorded = false
		n.world.crashed = true
		n.world.authorizationLoaded = false
		n.world.recovering = true
	case crossWrongReadyIdentity:
		n.store.wrongReadyIdentity = true
		n.store.session = storedSessionMismatchedRunning
	case crossRecover:
		return m.recover(s, n, op)
	}
	return n, true
}

// recover is the Recover transition of NextState.
func (m crossTargetModel) recover(s, n crossTargetState, op MoveOperation) (crossTargetState, bool) {
	session := retainedSource()
	switch s.store.session {
	case storedSessionSourceRunning, storedSessionDestinationRunning, storedSessionMismatchedRunning:
		session.State = SessionStateRunning
	case storedSessionStopped:
		session.State = SessionStateStopped
	case storedSessionClosing:
		session.State = SessionStateClosing
	case storedSessionError:
		session.State = SessionStateError
	}
	if s.store.wrongReadyTarget {
		session.TargetTemplateID = "different-target"
	} else if s.store.wrongReadyIdentity {
		session.LastProfile = "different-profile"
	}
	image := RecoveryImage{Operation: &op, Session: &RecoverySession{Record: &session}}
	if s.evidence.seededRecovery {
		exactClose := s.store.exactClose
		image.ExactCloseIntent = &exactClose
	}
	plan := MoveMachineRecover(image)
	if s.evidence.seededRecovery {
		var expectedOwner *MoveRecoveryOwner
		if s.store.exactClose {
			owner := MoveRecoveryOwnerClose
			expectedOwner = &owner
		} else if s.store.session == storedSessionClosing {
			owner := MoveRecoveryOwnerMove
			expectedOwner = &owner
		}
		n.evidence.recoveryWrongOwner = plan.Owner == nil || !reflect.DeepEqual(*plan.Owner, expectedOwner)
		n.evidence.recoveryChecked = true
		n.world.recovering = false
		closeOwned := plan.Owner != nil && *plan.Owner != nil && **plan.Owner == MoveRecoveryOwnerClose
		if closeOwned && m.mutant != crossMutantMoveActsOnCloseOwned {
			n.evidence.closeRecoverySettled = true
			return n, true
		}
		n.evidence.closeOwnedMoveActed = closeOwned
		n.world.authorizationLoaded = true
		continuation := plan.Continuation
		explicitRetry := RecoveryContinuationExplicitRetry
		adoptReady := RecoveryContinuationAdoptReadyDestination
		rollBack := RecoveryContinuationRollBackDestination
		switch {
		case m.mutant == crossMutantMissingRecovery && s.store.stage == 1:
			continuation = &explicitRetry
		case m.mutant == crossMutantAdoptWrongDestination &&
			continuation != nil && *continuation == RecoveryContinuationReadyDestinationMismatch:
			continuation = &adoptReady
		case m.mutant == crossMutantDropStartingRecovery &&
			s.store.stage == 3 &&
			continuation != nil && *continuation == RecoveryContinuationAdoptReadyDestination:
			continuation = &rollBack
		}
		is := func(want RecoveryContinuation) bool { return continuation != nil && *continuation == want }
		n.evidence.recoveryMissing = continuation == nil ||
			((s.store.stage == 0 || s.store.stage == 1) && is(RecoveryContinuationExplicitRetry))
		n.evidence.recoveryAdoptedWrong = s.store.wrongReadyIdentity && is(RecoveryContinuationAdoptReadyDestination)
		n.evidence.recoveryLostReady = !s.store.wrongReadyIdentity &&
			s.store.session == storedSessionDestinationRunning &&
			(s.store.stage == 2 || s.store.stage == 3) &&
			!is(RecoveryContinuationAdoptReadyDestination)
		switch {
		case is(RecoveryContinuationAdoptReadyDestination):
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDestinationReady})
			n.store.stage = crossStage(op.Phase)
			n.store.queueStarted = op.QueueAdmissionStarted
			n.store.destinationOwned = op.Phase.DestinationOwns()
			n.store.destinationOwnerRecorded = true
		case is(RecoveryContinuationRollBackDestination):
			n.world.rollbackPending = true
		case is(RecoveryContinuationRecoverCapture) || is(RecoveryContinuationReadyDestinationMismatch):
			MoveMachineStep(&op, MoveMachineEventFailed(false))
			n.store.stage = crossStage(op.Phase)
			original := crossOperation(&s)
			if OutcomeFailsClosingSource(&original, session.State, true, false) {
				n.store.session = storedSessionError
			}
		case is(RecoveryContinuationExplicitRetry) && s.store.stage < 7:
			n.store.stage = 9
		}
		return n, true
	}
	if s.store.destinationOwned {
		if plan.Entry == nil || *plan.Entry != RecoveryEntryDestinationOwned {
			panic(fmt.Sprintf("recovery entry %v, want DestinationOwned", plan.Entry))
		}
	}
	if s.store.stage == 3 &&
		(s.store.session == storedSessionDestinationRunning || s.store.session == storedSessionMismatchedRunning) {
		if s.store.wrongReadyIdentity {
			if plan.Continuation == nil || *plan.Continuation != RecoveryContinuationReadyDestinationMismatch {
				panic(fmt.Sprintf("recovery continuation %v, want ReadyDestinationMismatch", plan.Continuation))
			}
			n.store.stage = 9
		} else {
			if plan.Continuation == nil || *plan.Continuation != RecoveryContinuationAdoptReadyDestination {
				panic(fmt.Sprintf("recovery continuation %v, want AdoptReadyDestination", plan.Continuation))
			}
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDestinationReady})
			n.store.queueStarted = op.QueueAdmissionStarted
			n.store.destinationOwned = op.Phase.DestinationOwns()
			n.store.destinationOwnerRecorded = m.mutant != crossMutantSplitOwnershipCommit
			if DestinationQueueMayContinue(&op) {
				n.store.stage = crossStage(op.Phase)
			} else {
				n.store.stage = 9
			}
		}
	} else if s.store.stage == 2 || s.store.stage == 3 {
		if plan.Continuation == nil || *plan.Continuation != RecoveryContinuationRollBackDestination {
			panic(fmt.Sprintf("recovery continuation %v, want RollBackDestination", plan.Continuation))
		}
		n.evidence.recoveredStartingBeforeReady = s.store.stage == 3 && !s.world.destinationRunning
		if m.mutant == crossMutantAdoptUnrecordedDestination && s.world.destinationAlive {
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDestinationReady})
			n.store.destinationOwned = true
			n.store.destinationOwnerRecorded = true
			n.store.queueStarted = op.QueueAdmissionStarted
			n.store.stage = crossStage(op.Phase)
		} else {
			n.world.rollbackPending = true
		}
	}
	n.world.authorizationLoaded = true
	n.world.recovering = false
	return n, true
}

func (m crossTargetModel) Properties() []ModelProperty[crossTargetState] {
	return []ModelProperty[crossTargetState]{
		ModelAlwaysProperty("close_owned_skips_move_continuation", func(s crossTargetState) bool {
			return !s.evidence.closeOwnedMoveActed
		}),
		ModelSometimesProperty("close_owned_recovery_settles", func(s crossTargetState) bool {
			return s.evidence.closeRecoverySettled
		}),
		ModelAlwaysProperty("recovery_owner_matches_durable_image", func(s crossTargetState) bool {
			return !s.evidence.recoveryWrongOwner
		}),
		ModelAlwaysProperty("every_phase_has_continuation", func(s crossTargetState) bool {
			return !s.evidence.recoveryMissing
		}),
		ModelAlwaysProperty("wrong_destination_not_adopted", func(s crossTargetState) bool {
			return !s.evidence.recoveryAdoptedWrong
		}),
		ModelAlwaysProperty("ready_destination_adopted", func(s crossTargetState) bool {
			return !s.evidence.recoveryLostReady
		}),
		ModelAlwaysProperty("capture_uses_accepted_operation_consent_and_origin", func(s crossTargetState) bool {
			return !s.evidence.unauthorizedCapture
		}),
		ModelAlwaysProperty("capture_after_crash_uses_accepted_authorization", func(s crossTargetState) bool {
			return !s.evidence.unauthorizedAfterCrash
		}),
		ModelAlwaysProperty("operation_and_session_have_one_owner", func(s crossTargetState) bool {
			return !s.store.destinationOwned || s.store.destinationOwnerRecorded
		}),
		ModelSometimesProperty("unrecorded_live_destination_waits_for_teardown", func(s crossTargetState) bool {
			return s.world.rollbackPending && s.world.destinationAlive && s.store.session == storedSessionStopped
		}),
		ModelAlwaysProperty("ownership_has_durable_destination", func(s crossTargetState) bool {
			return !s.store.destinationOwned || s.store.session == storedSessionDestinationRunning
		}),
		ModelSometimesProperty("recovered_starting_before_ready", func(s crossTargetState) bool {
			return s.evidence.recoveredStartingBeforeReady
		}),
		ModelAlwaysProperty("destroy_never_cancels_committed_move", func(s crossTargetState) bool {
			return !s.evidence.preemptedCommitted
		}),
		ModelAlwaysProperty("destroy_cancels_uncommitted_move", func(s crossTargetState) bool {
			return !s.evidence.missedUncommittedPreemption
		}),
		ModelAlwaysProperty("accepted_stop_retains_owner", func(s crossTargetState) bool {
			return !s.evidence.lookupLostOwner
		}),
		ModelAlwaysProperty("booting_destination_not_superseded", func(s crossTargetState) bool {
			return !s.evidence.supersededBootingDestination
		}),
		ModelAlwaysProperty("handback_invalidates_quota_preflight", func(s crossTargetState) bool {
			return !s.evidence.staleQuotaPreflight
		}),
		ModelAlwaysProperty("child_handback_is_preserved", func(s crossTargetState) bool {
			return !s.evidence.handbackLost
		}),
		ModelAlwaysProperty("lifecycle_owner_is_exclusive", func(s crossTargetState) bool {
			return !s.world.lifecycleRunning || s.store.stage >= 7
		}),
		ModelAlwaysProperty("pending_queue_blocks_disallowed_lifecycle", func(s crossTargetState) bool {
			return !s.world.lifecycleRunning ||
				!s.store.queueStarted ||
				s.store.queueFinished ||
				(s.world.lifecycleWaiting.some && LifecycleAllowedWithPendingMoveQueue(s.world.lifecycleWaiting.request))
		}),
		ModelAlwaysProperty("source_never_restarts_while_destination_alive", func(s crossTargetState) bool {
			return !(s.world.sourceRunning && s.world.destinationAlive)
		}),
		ModelAlwaysProperty("one_harness", func(s crossTargetState) bool {
			return !(s.world.sourceRunning && s.world.destinationRunning)
		}),
		ModelAlwaysProperty("post_commit_source_stopped", func(s crossTargetState) bool {
			return !s.store.destinationOwned || !s.world.sourceRunning
		}),
		ModelAlwaysProperty("settled_cross_cancel_not_closing", func(s crossTargetState) bool {
			return !(s.store.stage == 8 && s.store.session == storedSessionClosing)
		}),
		ModelAlwaysProperty("crash_never_observes_cross_settled_cancel_closing", func(s crossTargetState) bool {
			return !(s.world.crashed && s.store.stage == 8 && s.store.session == storedSessionClosing)
		}),
		ModelAlwaysProperty("safe_rollback", func(s crossTargetState) bool {
			return !s.evidence.restartedWithoutTeardown &&
				(!s.world.sourceRestarted ||
					(s.world.destinationTeardown == teardownConfirmed && !s.world.destinationAlive))
		}),
		ModelAlwaysProperty("sealed_source_allows_policy_change", func(s crossTargetState) bool {
			return !s.evidence.policyRetryRefused
		}),
		ModelAlwaysProperty("locked_destination_unchanged", func(s crossTargetState) bool {
			return !s.evidence.changedDestination
		}),
		ModelAlwaysProperty("queue_stays_on_one_store", func(s crossTargetState) bool {
			return bits.OnesCount8(s.world.queueStoreMask) <= 1
		}),
		ModelAlwaysProperty("completed_queue_has_one_store", func(s crossTargetState) bool {
			return s.store.stage != 7 || bits.OnesCount8(s.world.queueStoreMask) == 1
		}),
		ModelAlwaysProperty("locked_queue_unchanged", func(s crossTargetState) bool {
			return !s.evidence.changedQueue
		}),
		ModelAlwaysProperty("terminal_is_settled", func(s crossTargetState) bool {
			return !modelIsTerminal(m, s) ||
				s.evidence.closeRecoverySettled ||
				(s.store.stage >= 7 && s.store.stage <= 9 &&
					(!s.world.lifecycleWaiting.some || s.world.lifecycleDone))
		}),
	}
}

func TestCrossTargetRecoveryAndLifecycleComposition(t *testing.T) {
	model := crossTargetModel{mutant: crossMutantNone}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	t.Logf("%d states (%d unique)", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

// In-place reload with a worker-owned hold, a controller fence, a changed
// relay store after worker recreation, and lost hold/release replies.

type inPlaceIdentity int

const (
	inPlaceIdentitySource inPlaceIdentity = iota
	inPlaceIdentityDestination
)

type inPlaceStore struct {
	// stage: unfenced, held, committed, handoff, releasing, completed, retry
	stage           uint8
	queueStarted    bool
	durableIdentity inPlaceIdentity
	fenceNew        bool
	cancelled       bool
	closing         bool
}

type inPlaceWorld struct {
	hold                 bool
	foreignHold          bool
	workerAlive          bool
	workerDeathSeen      bool
	reachable            bool
	partitionSeen        bool
	workerReloaded       bool
	workerFailed         bool
	workerIdentity       inPlaceIdentity
	newStore             bool
	holdAckLost          bool
	releaseAckLost       bool
	recovering           bool
	crashed              bool
	crashedAfterReload   bool
	cleanupFailureSeen   bool
	childAdmissionClosed bool
	restartWaiting       bool
	restartSeen          bool
	restartDone          bool
}

type inPlaceEvidence struct {
	foreignHoldReleased         bool
	failedReloadAccepted        bool
	changedStoreReconciled      bool
	unfencedCancelSettled       bool
	settledWithOwnHold          bool
	lostCommittedOutcome        bool
	releaseReversed             bool
	retirementLostQueueBoundary bool
	resumeAttempted             bool
	resumeCancelledQueue        bool
	resumeCancelledReload       bool
}

type inPlaceState struct {
	store    inPlaceStore
	world    inPlaceWorld
	evidence inPlaceEvidence
}

type inPlaceAction int

const (
	inPlaceWorkerDies inPlaceAction = iota
	inPlaceRetireDeadWorker
	inPlaceExplicitResume
	inPlaceRestartSameStore
	inPlaceRestartRecreatedStore
	inPlaceUnreachable
	inPlaceReachable
	inPlaceAcquire
	inPlaceAcquireAckLost
	inPlaceReconcileHoldAck
	inPlaceRecordHold
	inPlaceReloadWorker
	inPlaceReloadWorkerFailed
	inPlaceRecordReload
	inPlaceReleaseFailedHold
	inPlaceReleaseFailedHoldAckLost
	inPlaceHandoff
	inPlaceBeginRelease
	inPlaceRelease
	inPlaceReleaseAckLost
	inPlaceCrash
	inPlaceRecreateStore
	inPlaceForeignHoldAppears
	inPlaceCleanupFailureObserved
	inPlaceRecover
	inPlaceEnterClosing
	inPlaceCancelUnfenced
	inPlaceSettleUnfenced
	inPlaceFinishClosingDisposition
	inPlaceCancel
	inPlaceRestart
	inPlaceFinishRestart
)

var inPlaceActionNames = [...]string{
	"WorkerDies", "RetireDeadWorker", "ExplicitResume", "RestartSameStore", "RestartRecreatedStore",
	"Unreachable", "Reachable", "Acquire", "AcquireAckLost", "ReconcileHoldAck", "RecordHold",
	"ReloadWorker", "ReloadWorkerFailed", "RecordReload", "ReleaseFailedHold",
	"ReleaseFailedHoldAckLost", "Handoff", "BeginRelease", "Release", "ReleaseAckLost", "Crash",
	"RecreateStore", "ForeignHoldAppears", "CleanupFailureObserved", "Recover", "EnterClosing",
	"CancelUnfenced", "SettleUnfenced", "FinishClosingDisposition", "Cancel", "Restart",
	"FinishRestart",
}

func (a inPlaceAction) String() string { return inPlaceActionNames[a] }

type inPlaceMutant int

const (
	inPlaceMutantNone inPlaceMutant = iota
	inPlaceMutantPromoteFailedReload
	inPlaceMutantSkipReopen
	inPlaceMutantLoseRecreatedDestination
	inPlaceMutantOmitClosingDisposition
	inPlaceMutantSplitClosingTransaction
	inPlaceMutantCancelOverridesRelease
	inPlaceMutantLeaveFailedHold
	inPlaceMutantDropRetirementBoundary
	inPlaceMutantResumeIgnoresOwnership
	inPlaceMutantReleaseForeignHold
)

type inPlaceModel struct {
	mutant      inPlaceMutant
	operationID string
}

func (m inPlaceModel) operation(s *inPlaceState) MoveOperation {
	op := mmOperation(m.operationID)
	op.InPlace = true
	op.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	if s.store.stage >= 1 && s.store.stage <= 4 {
		store := "old"
		if s.store.fenceNew {
			store = "new"
		}
		op.InPlaceState.FenceDispatch(store)
	}
	if s.store.stage >= 2 && s.store.stage <= 4 {
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindReloadCommitted})
	}
	if s.store.stage >= 3 && s.store.stage <= 4 {
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindHandoffInstalled})
	}
	switch s.store.stage {
	case 4:
		op.Phase = MovePhaseDispatchReleased
	case 5:
		op.Phase = MovePhaseCompleted
	case 8:
		op.Phase = MovePhaseFailed
	default:
		op.Phase = MovePhaseCapturing
	}
	op.QueueAdmissionStarted = s.store.queueStarted
	op.CancellationRequested = s.store.cancelled
	return op
}

func (m inPlaceModel) hold(s *inPlaceState) *InPlaceMoveHold {
	if !s.world.hold {
		return nil
	}
	hold := &InPlaceMoveHold{
		OperationID:               m.operationID,
		CapturedPendingCommandIDs: []string{"queued"},
		HarnessRestarted:          s.world.workerReloaded,
	}
	if s.world.foreignHold {
		hold.OperationID = "unrelated"
	}
	if s.world.workerFailed {
		hold.ReloadPhase = &InPlaceReloadPhase{Phase: InPlaceReloadPhaseFailedAfterCommit, Message: "failed"}
	} else if s.world.workerReloaded {
		hold.ReloadPhase = &InPlaceReloadPhase{Phase: InPlaceReloadPhaseStarted}
	}
	return hold
}

func (m inPlaceModel) InitStates() []inPlaceState {
	return []inPlaceState{{
		store: inPlaceStore{durableIdentity: inPlaceIdentitySource},
		world: inPlaceWorld{
			workerAlive:    true,
			reachable:      true,
			workerIdentity: inPlaceIdentitySource,
		},
	}}
}

func (m inPlaceModel) Actions(s inPlaceState) []inPlaceAction {
	var actions []inPlaceAction
	if s.store.stage == 0 && !s.world.hold && s.store.closing && !s.store.cancelled {
		return append(actions, inPlaceCancelUnfenced)
	}
	if s.store.stage == 0 && !s.world.hold && s.store.closing && s.store.cancelled {
		return append(actions, inPlaceSettleUnfenced)
	}
	if s.store.stage == 6 &&
		s.store.closing &&
		m.mutant == inPlaceMutantSplitClosingTransaction &&
		!s.world.crashed {
		actions = append(actions, inPlaceCrash, inPlaceFinishClosingDisposition)
	}
	if !s.world.workerAlive && s.store.stage != 5 && s.store.stage != 6 {
		actions = append(actions, inPlaceRetireDeadWorker, inPlaceRestartSameStore)
		if !s.world.newStore {
			actions = append(actions, inPlaceRestartRecreatedStore)
		}
		return actions
	}
	if !s.world.reachable {
		actions = append(actions, inPlaceReachable)
	}
	if s.world.recovering {
		if s.world.newStore &&
			s.world.crashedAfterReload &&
			!s.world.cleanupFailureSeen &&
			!s.world.hold &&
			s.store.stage >= 1 && s.store.stage < 4 {
			actions = append(actions, inPlaceCleanupFailureObserved)
		}
		if s.world.newStore &&
			!s.store.fenceNew &&
			s.store.stage >= 1 && s.store.stage < 4 &&
			!s.world.hold {
			actions = append(actions, inPlaceForeignHoldAppears)
		}
		if s.world.reachable {
			actions = append(actions, inPlaceRecover)
		}
		if !s.world.newStore {
			actions = append(actions, inPlaceRecreateStore)
		}
		return actions
	}
	if !s.world.workerDeathSeen && s.store.stage < 5 {
		actions = append(actions, inPlaceWorkerDies)
	}
	if !s.world.partitionSeen && s.store.stage < 5 {
		actions = append(actions, inPlaceUnreachable)
	}
	if !s.world.crashed && (s.store.stage < 5 || s.store.stage == 8) {
		actions = append(actions, inPlaceCrash)
	}
	if (s.store.stage == 1 || s.store.stage == 4) &&
		!s.evidence.resumeAttempted &&
		!s.world.crashed &&
		!s.world.workerDeathSeen &&
		!s.world.restartSeen &&
		!s.world.partitionSeen &&
		!s.store.cancelled {
		actions = append(actions, inPlaceExplicitResume)
	}
	if !s.world.restartSeen && s.store.stage < 5 {
		actions = append(actions, inPlaceRestart)
	}
	if s.store.stage == 4 && !s.store.cancelled {
		actions = append(actions, inPlaceCancel)
	}
	if s.world.restartWaiting && !s.world.restartDone && (s.store.stage == 5 || s.store.stage == 6) {
		actions = append(actions, inPlaceFinishRestart)
	}
	if !s.world.reachable {
		return actions
	}
	switch {
	case s.store.stage == 0 && !s.world.hold:
		if !s.store.closing && !s.store.cancelled {
			actions = append(actions, inPlaceEnterClosing)
		}
		actions = append(actions, inPlaceAcquire, inPlaceAcquireAckLost)
	case s.store.stage == 0 && s.world.holdAckLost:
		actions = append(actions, inPlaceReconcileHoldAck)
	case s.store.stage == 0:
		actions = append(actions, inPlaceRecordHold)
	case s.store.stage == 1 && !s.world.workerReloaded && !s.world.workerFailed:
		actions = append(actions, inPlaceReloadWorker, inPlaceReloadWorkerFailed)
	case s.store.stage == 1:
		actions = append(actions, inPlaceRecordReload)
	case s.store.stage == 2:
		actions = append(actions, inPlaceHandoff)
	case s.store.stage == 3:
		actions = append(actions, inPlaceBeginRelease)
	case s.store.stage == 4:
		actions = append(actions, inPlaceRelease)
		if !s.world.releaseAckLost && s.world.hold {
			actions = append(actions, inPlaceReleaseAckLost)
		}
	case s.store.stage == 8:
		actions = append(actions, inPlaceReleaseFailedHold)
		if !s.world.releaseAckLost && s.world.hold {
			actions = append(actions, inPlaceReleaseFailedHoldAckLost)
		}
	}
	return actions
}

func (m inPlaceModel) NextState(s inPlaceState, action inPlaceAction) (inPlaceState, bool) {
	n := s
	op := m.operation(&s)
	storeName := "old"
	if s.world.newStore {
		storeName = "new"
	}
	switch action {
	case inPlaceWorkerDies:
		n.world.workerAlive = false
		n.world.workerDeathSeen = true
		n.world.recovering = true
	case inPlaceRetireDeadWorker:
		if MayRetireDeadInPlace(&op) {
			protected := op.Phase == MovePhaseDispatchReleased || op.QueueAdmissionStarted
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindFenceAborted})
			if m.mutant == inPlaceMutantDropRetirementBoundary {
				op.Phase = MovePhaseCapturing
				op.QueueAdmissionStarted = false
			}
			MoveMachineStep(&op, MoveMachineEventDeadInPlaceRetired("worker lost"))
			n.evidence.retirementLostQueueBoundary = protected && op.Phase == MovePhaseCancelled
			if op.Phase == MovePhaseCompleted {
				n.store.stage = 5
			} else {
				n.store.stage = 6
			}
			n.world.hold = false
			n.world.childAdmissionClosed = false
			n.world.recovering = false
			n.world.reachable = true
		}
	case inPlaceExplicitResume:
		queueProtected := op.QueueAdmissionStarted
		reloadProtected := op.AwaitsWorkerReload()
		if MayRetireAfterExplicitResume(&op) || m.mutant == inPlaceMutantResumeIgnoresOwnership {
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindExplicitResumeRetired})
			n.evidence.resumeCancelledQueue = queueProtected && op.Phase == MovePhaseCancelled
			n.evidence.resumeCancelledReload = reloadProtected && op.Phase == MovePhaseCancelled
			n.store.stage = 6
		}
		n.evidence.resumeAttempted = true
	case inPlaceRestartSameStore:
		n.world.workerAlive = true
	case inPlaceRestartRecreatedStore:
		n.world.workerAlive = true
		n.world.newStore = true
		n.world.hold = false
		n.world.foreignHold = false
		n.world.holdAckLost = false
		n.world.workerReloaded = false
		n.world.workerFailed = false
		n.world.workerIdentity = inPlaceIdentitySource
	case inPlaceUnreachable:
		n.world.reachable = false
		n.world.partitionSeen = true
	case inPlaceReachable:
		n.world.reachable = true
	case inPlaceAcquire, inPlaceAcquireAckLost:
		n.world.hold = true
		n.world.childAdmissionClosed = true
		n.world.holdAckLost = action == inPlaceAcquireAckLost
	case inPlaceReconcileHoldAck:
		if got := ClassifyOrphanedInPlaceMoveHold(m.hold(&s), &op); got.Kind != OrphanedInPlaceMoveHoldOwnedByActiveMove {
			panic(fmt.Sprintf("hold classified as %+v, want OwnedByActiveMove", got))
		}
		n.world.holdAckLost = false
	case inPlaceRecordHold:
		MoveMachineStep(&op, MoveMachineEventFenceEstablished(storeName))
		n.store.fenceNew = s.world.newStore
		if op.InPlaceState.IsFenced() {
			n.store.stage = 1
		} else {
			n.store.stage = 0
		}
	case inPlaceReloadWorker:
		n.world.workerReloaded = true
		n.world.workerIdentity = inPlaceIdentityDestination
	case inPlaceReloadWorkerFailed:
		n.world.workerFailed = true
		n.world.workerIdentity = inPlaceIdentityDestination
	case inPlaceRecordReload:
		hold := m.hold(&s)
		observed := ReloadReconciliationOf(&op, hold)
		if m.mutant == inPlaceMutantPromoteFailedReload && observed.Kind == ReloadReconciliationFailedAfterCommit {
			observed = ReloadReconciliation{Kind: ReloadReconciliationStarted}
		}
		switch observed.Kind {
		case ReloadReconciliationStarted:
			n.evidence.failedReloadAccepted = s.world.workerFailed
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindReloadCommitted})
			n.store.durableIdentity = inPlaceIdentityDestination
			if op.InPlaceState.DestinationCommitted() {
				n.store.stage = 2
			} else {
				n.store.stage = 7
			}
		case ReloadReconciliationFailedAfterCommit:
			n.store.durableIdentity = inPlaceIdentityDestination
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindReloadFailedAfterCommit})
			if op.Phase == MovePhaseFailed && !op.InPlaceState.IsFenced() {
				n.store.stage = 8
			} else {
				n.store.stage = 7
			}
		default:
			if ReconciliationReopensChildAdmission(true, false) && m.mutant != inPlaceMutantSkipReopen {
				n.world.childAdmissionClosed = false
			}
			n.store.stage = 6
		}
	case inPlaceReleaseFailedHold, inPlaceReleaseFailedHoldAckLost:
		if hold := m.hold(&s); hold != nil {
			if got := ClassifyOrphanedInPlaceMoveHold(hold, &op); got.Kind != OrphanedInPlaceMoveHoldRelease {
				panic(fmt.Sprintf("hold classified as %+v, want Release", got))
			}
			if m.mutant != inPlaceMutantLeaveFailedHold {
				n.world.hold = false
			}
		}
		if action == inPlaceReleaseFailedHoldAckLost {
			n.world.releaseAckLost = true
		} else {
			if ReconciliationReopensChildAdmission(true, false) && m.mutant != inPlaceMutantSkipReopen {
				n.world.childAdmissionClosed = false
			}
			n.store.stage = 6
		}
	case inPlaceHandoff:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindHandoffInstalled})
		if op.InPlaceState.HandoffComplete() {
			n.store.stage = 3
		} else {
			n.store.stage = 7
		}
	case inPlaceBeginRelease:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDispatchReleaseStarted})
		n.store.queueStarted = op.QueueAdmissionStarted
		if op.Phase == MovePhaseDispatchReleased {
			n.store.stage = 4
		} else {
			n.store.stage = 7
		}
	case inPlaceRelease, inPlaceReleaseAckLost:
		hold := m.hold(&s)
		var expected *string
		if store, ok := op.InPlaceState.ExpectedStoreIDOf(); ok {
			expected = &store
		}
		live := storeName
		release := DispatchReleaseStore(expected, &live, hold, op.OperationID)
		if release != nil {
			n.world.hold = false
		}
		if action == inPlaceReleaseAckLost {
			n.world.releaseAckLost = true
		} else {
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindDispatchReleaseCompleted})
			if op.Phase == MovePhaseCompleted &&
				op.QueueAdmissionFinished &&
				op.InPlaceState.Kind == InPlaceMoveStateSettledOnDestination {
				n.store.stage = 5
			} else {
				n.store.stage = 7
			}
			n.world.childAdmissionClosed = false
			n.evidence.settledWithOwnHold = n.world.hold
		}
	case inPlaceCrash:
		n.world.crashedAfterReload = s.store.durableIdentity == inPlaceIdentityDestination
		n.world.crashed = true
		n.world.recovering = true
	case inPlaceRecreateStore:
		n.world.newStore = true
		n.world.hold = false
		n.world.foreignHold = false
		n.world.holdAckLost = false
		n.world.workerReloaded = false
		n.world.workerFailed = false
		n.world.workerIdentity = inPlaceIdentitySource
	case inPlaceForeignHoldAppears:
		n.world.hold = true
		n.world.foreignHold = true
		n.world.childAdmissionClosed = true
	case inPlaceCleanupFailureObserved:
		n.world.cleanupFailureSeen = true
	case inPlaceRecover:
		if s.world.newStore && !s.store.fenceNew && s.store.stage >= 1 && s.store.stage < 4 {
			operationID := op.OperationID
			if m.mutant == inPlaceMutantReleaseForeignHold && s.world.foreignHold {
				operationID = "unrelated"
			}
			expected, _ := op.InPlaceState.ExpectedStoreIDOf()
			live := "new"
			store := HoldReleaseStoreOf(operationID, expected, &live, m.hold(&s))
			if store.Foreign {
				n.store.stage = 7 // explicit retry: the successor owns the live hold
				n.world.recovering = false
				return n, true
			}
			if s.world.foreignHold && store.Store != nil {
				n.evidence.foreignHoldReleased = true
				n.world.hold = false
			}
			observed := ReloadReconciliationOf(&op, m.hold(&s))
			if s.store.durableIdentity == inPlaceIdentityDestination {
				if observed.Kind != ReloadReconciliationStarted && observed.Kind != ReloadReconciliationInspectLaunch {
					panic(fmt.Sprintf("reload reconciliation %+v, want Started or InspectLaunch", observed))
				}
				if m.mutant == inPlaceMutantLoseRecreatedDestination &&
					s.world.cleanupFailureSeen &&
					s.world.crashedAfterReload {
					n.store.durableIdentity = inPlaceIdentitySource
				}
			}
			if ReconciliationReopensChildAdmission(true, false) && m.mutant != inPlaceMutantSkipReopen {
				n.world.childAdmissionClosed = false
			}
			n.evidence.changedStoreReconciled = true
			n.store.stage = 6
		} else if s.store.stage == 4 {
			running := SessionStateRunning
			plan := MoveMachineRecover(RecoveryImage{Operation: &op, Session: &RecoverySession{State: running}})
			recovery := plan.InPlace
			if m.mutant == inPlaceMutantCancelOverridesRelease && s.store.cancelled {
				reconcile := InPlaceRecoveryReconcileCancellation
				recovery = &reconcile
			}
			n.evidence.releaseReversed = recovery == nil || *recovery != InPlaceRecoveryReleaseDispatch
		} else if s.store.stage == 0 && s.world.hold {
			if got := ClassifyOrphanedInPlaceMoveHold(m.hold(&s), &op); got.Kind != OrphanedInPlaceMoveHoldOwnedByActiveMove {
				panic(fmt.Sprintf("hold classified as %+v, want OwnedByActiveMove", got))
			}
		}
		n.world.recovering = false
	case inPlaceEnterClosing:
		n.store.closing = true
	case inPlaceCancelUnfenced:
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCancellationRequested})
		n.store.cancelled = op.CancellationRequested
	case inPlaceSettleUnfenced:
		session := retainedSource()
		session.State = SessionStateClosing
		session.Target = TargetLocatorLocalBare{WorkerRoot: "/source"}
		if _, reopen := UnfencedCancelReopenState(true, &session); reopen && m.mutant != inPlaceMutantSkipReopen {
			n.world.childAdmissionClosed = false
		}
		outcome := op
		if m.mutant == inPlaceMutantOmitClosingDisposition {
			outcome.InPlace = false
		}
		clearClosing := OutcomeFailsClosingSource(&outcome, SessionStateClosing, true, false)
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindUnfencedCancellationSettled})
		n.evidence.unfencedCancelSettled = true
		if op.Phase == MovePhaseCancelled {
			n.store.stage = 6
		} else {
			n.store.stage = 7
		}
		if clearClosing && m.mutant != inPlaceMutantSplitClosingTransaction {
			n.store.closing = false
		}
	case inPlaceFinishClosingDisposition:
		n.store.closing = false
	case inPlaceCancel:
		if CancellationIsRecordable(string(op.Phase), true, op.InPlaceState.IsFenced()) {
			MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCancellationRequested})
			n.store.cancelled = op.CancellationRequested
		}
	case inPlaceRestart:
		n.world.restartSeen = true
		n.world.restartWaiting = MoveMachineAdmit(AdmissionInput{
			Request:         LifecycleRequestRestart,
			Identical:       false,
			Person:          true,
			First:           true,
			ActiveAutomatic: false,
			ActiveCommitted: true,
		}) == ContendedAdmissionWait
	case inPlaceFinishRestart:
		n.world.restartDone = true
	}
	n.evidence.lostCommittedOutcome = n.evidence.lostCommittedOutcome ||
		(s.store.durableIdentity == inPlaceIdentityDestination && n.store.durableIdentity != inPlaceIdentityDestination)
	return n, true
}

func (m inPlaceModel) Properties() []ModelProperty[inPlaceState] {
	return []ModelProperty[inPlaceState]{
		ModelAlwaysProperty("foreign_hold_not_released", func(s inPlaceState) bool {
			return !s.evidence.foreignHoldReleased
		}),
		ModelAlwaysProperty("dead_worker_preserves_queue_boundary", func(s inPlaceState) bool {
			return !s.evidence.retirementLostQueueBoundary
		}),
		ModelAlwaysProperty("resume_preserves_admitted_queue", func(s inPlaceState) bool {
			return !s.evidence.resumeCancelledQueue
		}),
		ModelAlwaysProperty("resume_preserves_fenced_reload", func(s inPlaceState) bool {
			return !s.evidence.resumeCancelledReload
		}),
		ModelAlwaysProperty("resume_preserves_owned_move", func(s inPlaceState) bool {
			return !s.evidence.resumeCancelledQueue && !s.evidence.resumeCancelledReload
		}),
		ModelAlwaysProperty("settled_cancel_not_closing", func(s inPlaceState) bool {
			return !(s.store.stage == 6 && s.store.cancelled && s.store.closing)
		}),
		ModelAlwaysProperty("crash_never_observes_settled_cancel_closing", func(s inPlaceState) bool {
			return !(s.world.crashed && s.store.stage == 6 && s.store.cancelled && s.store.closing)
		}),
		ModelAlwaysProperty("dispatch_commit_finishes_forward", func(s inPlaceState) bool {
			return !s.evidence.releaseReversed
		}),
		ModelAlwaysProperty("unfenced_cancel_reopens_child_admission", func(s inPlaceState) bool {
			return !s.evidence.unfencedCancelSettled || !s.world.childAdmissionClosed
		}),
		ModelAlwaysProperty("failed_reload_hold_settles", func(s inPlaceState) bool {
			return s.store.stage != 6 || !s.world.hold
		}),
		ModelAlwaysProperty("own_hold_not_left_after_completion", func(s inPlaceState) bool {
			return !s.evidence.settledWithOwnHold
		}),
		ModelAlwaysProperty("failed_reload_not_promoted_to_started", func(s inPlaceState) bool {
			return !s.evidence.failedReloadAccepted
		}),
		ModelAlwaysProperty("worker_reload_reports_destination_identity", func(s inPlaceState) bool {
			return !(s.world.workerReloaded || s.world.workerFailed) ||
				s.world.workerIdentity == inPlaceIdentityDestination
		}),
		ModelSometimesProperty("committed_reload_survives_crash_recreation_and_cleanup_failure", func(s inPlaceState) bool {
			return s.store.durableIdentity == inPlaceIdentityDestination &&
				s.world.crashedAfterReload &&
				s.world.newStore &&
				s.world.cleanupFailureSeen &&
				s.evidence.changedStoreReconciled
		}),
		ModelAlwaysProperty("committed_reload_not_reverted", func(s inPlaceState) bool {
			return !s.evidence.lostCommittedOutcome
		}),
		ModelAlwaysProperty("child_admission_not_left_closed", func(s inPlaceState) bool {
			return !(s.store.stage == 5 || s.store.stage == 6) || !s.world.childAdmissionClosed
		}),
		ModelAlwaysProperty("changed_store_reconciliation_reopens_admission", func(s inPlaceState) bool {
			return !s.evidence.changedStoreReconciled || !s.world.childAdmissionClosed
		}),
		ModelAlwaysProperty("recreated_store_child_admission_reopened", func(s inPlaceState) bool {
			return !(s.world.newStore && s.store.stage == 6 && s.world.childAdmissionClosed)
		}),
		ModelAlwaysProperty("terminal_is_settled", func(s inPlaceState) bool {
			return !modelIsTerminal(m, s) ||
				s.store.stage == 7 ||
				((s.store.stage == 5 || s.store.stage == 6) &&
					(!s.world.restartWaiting || s.world.restartDone))
		}),
	}
}

func TestInPlaceHoldReloadAndRestartComposition(t *testing.T) {
	model := inPlaceModel{mutant: inPlaceMutantNone, operationID: "original"}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	t.Logf("%d states (%d unique)", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

// A successor waits for the prior durable outcome and owns its own hold and
// cancellation identity. Its worker behavior is the same in-place model.
type successorState struct {
	previousCompleted                  bool
	retainedReceipt                    bool
	replaySeen                         bool
	replaySuperseded                   bool
	freshRequestAnsweredByPriorReceipt bool
	cancelled                          bool
	closeID                            uint8
	wrongCloseOwner                    bool
	missedCloseOwner                   bool
	repairGate                         bool
	observeBlockedByMove               bool
	startBlockedByRepair               bool
	repairDone                         bool
	repairReleasedDuringSuccessor      bool
	repairGateRefused                  bool
	successorRequested                 bool
	successorStarted                   bool
	inplace                            inPlaceState
	staleCancelSeen                    bool
	staleCancelAffectedSuccessor       bool
}

type successorActionKind int

const (
	successorCancelPrevious successorActionKind = iota
	successorRequestClose
	successorStaleClose
	successorObserveRepair
	successorReleaseOrphanHold
	successorRequest
	successorCompletePrevious
	successorReplay
	successorStart
	successorInPlace
	successorStaleCancel
)

var successorActionNames = [...]string{
	"CancelPrevious", "RequestClose", "StaleClose", "ObserveRepair", "ReleaseOrphanHold",
	"Request", "CompletePrevious", "Replay", "Start", "InPlace", "StaleCancel",
}

// successorAction is SuccessorAction: inPlace is set for successorInPlace
// (SuccessorAction::InPlace(action)).
type successorAction struct {
	kind    successorActionKind
	inPlace inPlaceAction
}

func (a successorAction) String() string {
	if a.kind == successorInPlace {
		return "InPlace(" + a.inPlace.String() + ")"
	}
	return successorActionNames[a.kind]
}

type successorMutant int

const (
	successorMutantNone successorMutant = iota
	successorMutantIgnoreCancelIdentity
	successorMutantCancelAsClose
	successorMutantIgnoreRepairGate
	successorMutantObserveIgnoresMoveGate
	successorMutantReuseCompletedReceipt
)

type successorModel struct {
	mutant successorMutant
}

func successorActive(s *successorState) bool {
	return s.successorStarted && !(s.inplace.store.stage >= 5 && s.inplace.store.stage <= 7)
}

// gate installs the holders the state implies in a fresh gate; release gives
// them up, as Rust drops them at the end of the scope.
func (m successorModel) gate(s *successorState) (gate *RecoveryGate, release func()) {
	gate = NewRecoveryGate()
	var observation *RecoveryAttempt
	var foreground *ForegroundAdmission
	if s.repairGate {
		attempt, refusal := gate.TryStart("session", BackgroundWorkWorkerObservation)
		if refusal != nil {
			panic("install observation holder")
		}
		observation = attempt
	}
	if successorActive(s) {
		admission, refusal := gate.TryEnterForeground("session", "move", LifecycleOriginPerson)
		if refusal != nil {
			panic("install Move holder")
		}
		foreground = admission
	}
	return gate, func() {
		observation.Release()
		foreground.Release()
	}
}

func (m successorModel) successorInPlace() inPlaceModel {
	return inPlaceModel{mutant: inPlaceMutantNone, operationID: "successor"}
}

func (m successorModel) InitStates() []successorState {
	return []successorState{{inplace: m.successorInPlace().InitStates()[0]}}
}

func (m successorModel) Actions(s successorState) []successorAction {
	var actions []successorAction
	if !s.previousCompleted && !s.cancelled {
		actions = append(actions, successorAction{kind: successorCancelPrevious})
	}
	if !s.previousCompleted && s.closeID == 0 {
		actions = append(actions, successorAction{kind: successorRequestClose}, successorAction{kind: successorStaleClose})
	}
	active := successorActive(&s)
	if s.repairGate && active {
		return append(actions, successorAction{kind: successorReleaseOrphanHold})
	}
	if s.previousCompleted &&
		!s.repairDone &&
		!s.repairGate &&
		!(active && s.observeBlockedByMove) {
		actions = append(actions, successorAction{kind: successorObserveRepair})
	}
	if s.repairGate {
		actions = append(actions, successorAction{kind: successorReleaseOrphanHold})
	}
	if !s.successorRequested {
		actions = append(actions, successorAction{kind: successorRequest})
	}
	if !s.previousCompleted {
		actions = append(actions, successorAction{kind: successorCompletePrevious})
	}
	if s.retainedReceipt && !s.replaySeen {
		actions = append(actions, successorAction{kind: successorReplay})
	}
	if s.successorRequested &&
		s.previousCompleted &&
		!s.freshRequestAnsweredByPriorReceipt &&
		!s.successorStarted &&
		!(s.repairGate && s.startBlockedByRepair) {
		actions = append(actions, successorAction{kind: successorStart})
	}
	if s.successorStarted {
		for _, candidate := range m.successorInPlace().Actions(s.inplace) {
			actions = append(actions, successorAction{kind: successorInPlace, inPlace: candidate})
		}
		if !s.staleCancelSeen && (s.inplace.store.stage == 1 || s.inplace.store.stage == 4) {
			actions = append(actions, successorAction{kind: successorStaleCancel})
		}
	}
	return actions
}

func (m successorModel) NextState(s successorState, action successorAction) (successorState, bool) {
	n := s
	switch action.kind {
	case successorCancelPrevious:
		op := mmOperation("original")
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCancellationRequested})
		n.cancelled = op.CancellationRequested
	case successorRequestClose:
		n.closeID = 1
	case successorStaleClose:
		n.closeID = 2
	case successorObserveRepair:
		decision := HoldRepairAdmissionOf(false, false)
		n.repairGateRefused = decision != HoldRepairAdmissionAcquireObservation
		gate, release := m.gate(&s)
		attempt, refusal := gate.TryStart("session", BackgroundWorkWorkerObservation)
		attempt.Release()
		release()
		admitted := refusal == nil
		if !admitted && m.mutant != successorMutantObserveIgnoresMoveGate {
			n.observeBlockedByMove = true
			return n, true
		}
		n.repairGate = true
		orphan := mmOperation("orphan")
		orphan.Phase = MovePhaseFailed
		orphan.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
		hold := InPlaceMoveHold{
			OperationID:               "orphan",
			CapturedPendingCommandIDs: []string{},
			HarnessRestarted:          false,
		}
		if got := ClassifyOrphanedInPlaceMoveHold(&hold, &orphan); got.Kind != OrphanedInPlaceMoveHoldRelease {
			panic(fmt.Sprintf("orphan hold classified as %+v, want Release", got))
		}
	case successorReleaseOrphanHold:
		n.repairReleasedDuringSuccessor = s.successorStarted && !(s.inplace.store.stage >= 5 && s.inplace.store.stage <= 7)
		n.repairGate = false
		n.repairDone = true
	case successorRequest:
		if !s.previousCompleted {
			if got := MoveMachineAdmit(AdmissionInput{
				Request:         LifecycleRequestMove,
				Identical:       false,
				Person:          true,
				First:           true,
				ActiveAutomatic: false,
				ActiveCommitted: true,
			}); got != ContendedAdmissionWait {
				panic(fmt.Sprintf("a Move request while the previous Move runs: %v, want Wait", got))
			}
		}
		n.successorRequested = true
	case successorCompletePrevious:
		op := mmOperation("original")
		op.InPlace = false
		op.Phase = MovePhaseQueueAdmitted
		MoveMachineStep(&op, MoveMachineEvent{Kind: MoveMachineEventKindCompleted})
		n.previousCompleted = op.Phase == MovePhaseCompleted
		n.retainedReceipt = n.previousCompleted
	case successorReplay:
		n.replaySuperseded = CompletedReceiptIsSuperseded(false, false, true, true, false)
		n.replaySeen = true
	case successorStart:
		gate, release := m.gate(&s)
		admission, refusal := gate.TryEnterForeground("session", "move", LifecycleOriginPerson)
		admission.Release()
		release()
		admitted := refusal == nil
		if !admitted && m.mutant != successorMutantIgnoreRepairGate {
			n.startBlockedByRepair = true
			return n, true
		}
		superseded := CompletedReceiptIsSuperseded(false, true, true, true, false) &&
			m.mutant != successorMutantReuseCompletedReceipt
		if s.retainedReceipt && !superseded {
			n.freshRequestAnsweredByPriorReceipt = true
			return n, true
		}
		n.retainedReceipt = false
		var closeID *string
		switch s.closeID {
		case 1:
			id := "original"
			closeID = &id
		case 2:
			id := "prior"
			closeID = &id
		}
		for _, rowID := range []string{"original", "successor"} {
			exact := ExactMoveCloseIntent("original", rowID, closeID)
			expectedExact := rowID == "original" && closeID != nil && *closeID == "original"
			closing := SessionStateClosing
			owner, owned := MoveRecoveryOwnerOf(&closing, exact || (m.mutant == successorMutantCancelAsClose && s.cancelled))
			n.wrongCloseOwner = n.wrongCloseOwner || (owned && owner == MoveRecoveryOwnerClose && !expectedExact)
			n.missedCloseOwner = n.missedCloseOwner || (!(owned && owner == MoveRecoveryOwnerClose) && expectedExact)
		}
		n.closeID = 0
		n.cancelled = false
		n.successorStarted = true
	case successorInPlace:
		next, ok := m.successorInPlace().NextState(s.inplace, action.inPlace)
		if !ok {
			return s, false
		}
		n.inplace = next
	case successorStaleCancel:
		original := "original"
		successorID := "successor"
		running := &original
		selected := SelectCancelTarget(nil, &running, &successorID)
		if selected != (CancelTarget{Kind: CancelTargetOperation, OperationID: "original"}) {
			panic(fmt.Sprintf("selected cancel target %+v, want Operation(original)", selected))
		}
		inPlaceModel := m.successorInPlace()
		op := inPlaceModel.operation(&s.inplace)
		target := &original
		if m.mutant == successorMutantIgnoreCancelIdentity {
			target = nil
		}
		recovery := MoveMachineCancelRecovery(target, &op)
		n.staleCancelAffectedSuccessor = recovery == CancelRecoveryCompleteDispatchRelease ||
			recovery == CancelRecoverySettleWorkerReload
		n.staleCancelSeen = true
	}
	return n, true
}

func (m successorModel) Properties() []ModelProperty[successorState] {
	return []ModelProperty[successorState]{
		ModelAlwaysProperty("move_and_repair_never_overlap", func(s successorState) bool {
			return !(s.repairGate && successorActive(&s))
		}),
		ModelSometimesProperty("observation_refused_during_move", func(s successorState) bool {
			return s.observeBlockedByMove
		}),
		ModelSometimesProperty("move_refused_during_observation", func(s successorState) bool {
			return s.startBlockedByRepair
		}),
		ModelAlwaysProperty("fresh_request_never_reuses_completed_receipt", func(s successorState) bool {
			return !s.freshRequestAnsweredByPriorReceipt
		}),
		ModelAlwaysProperty("same_key_replay_keeps_completed_receipt", func(s successorState) bool {
			return !s.replaySuperseded
		}),
		ModelSometimesProperty("same_key_replay_is_exercised", func(s successorState) bool {
			return s.replaySeen
		}),
		ModelAlwaysProperty("eligible_repair_acquires_gate", func(s successorState) bool {
			return !s.repairGateRefused
		}),
		ModelAlwaysProperty("hold_repair_respects_lifecycle_owner", func(s successorState) bool {
			return !s.repairReleasedDuringSuccessor
		}),
		ModelAlwaysProperty("cancel_is_not_close_authority", func(s successorState) bool {
			return !s.wrongCloseOwner
		}),
		ModelAlwaysProperty("matching_close_keeps_authority", func(s successorState) bool {
			return !s.missedCloseOwner
		}),
		ModelAlwaysProperty("successor_waits_for_previous_owner", func(s successorState) bool {
			return !s.successorStarted || s.previousCompleted
		}),
		ModelAlwaysProperty("stale_cancel_does_not_affect_successor", func(s successorState) bool {
			return !s.staleCancelAffectedSuccessor
		}),
		ModelAlwaysProperty("successor_hold_released", func(s successorState) bool {
			return !s.inplace.evidence.settledWithOwnHold
		}),
		ModelSometimesProperty("successor_receives_stale_cancel", func(s successorState) bool {
			return s.successorStarted && s.staleCancelSeen
		}),
		ModelAlwaysProperty("terminal_is_settled", func(s successorState) bool {
			return !modelIsTerminal(m, s) ||
				(s.repairDone &&
					s.successorStarted &&
					(s.inplace.store.stage == 7 ||
						((s.inplace.store.stage == 5 || s.inplace.store.stage == 6) &&
							(!s.inplace.world.restartWaiting || s.inplace.world.restartDone))))
		}),
	}
}

func TestCrossTargetMoveThenInPlaceSuccessorModel(t *testing.T) {
	model := successorModel{mutant: successorMutantNone}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	t.Logf("%d states (%d unique)", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func acceptedFixture(noOrigin bool, operationID string) MoveOperation {
	var preparation MovePreparation
	text := `{"selection":{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null},"source_profile_id":"p","source_target_template_id":"t","cross_harness":false,"active":false,"queued_commands":[],"fingerprint":"f","operation_id":"original"}`
	if err := json.Unmarshal([]byte(text), &preparation); err != nil {
		panic(err)
	}
	preparation.OperationID = operationID
	preparation.Selection.Consent.DiscardUntracked = UntrackedConsent{Kind: ConsentAny}
	var preflight SuspendPreflight
	if err := json.Unmarshal([]byte(`{"session_id":"s"}`), &preflight); err != nil {
		panic(err)
	}
	origin := AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: "origin-a"}
	if noOrigin {
		origin = AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin}
	}
	preflight.AcceptedOrigins = map[string]AcceptedOrigin{"repo": origin}
	preparation.SuspendPreflight = &preflight
	source := retainedSource()
	op := MoveMachineAccept(Acceptance{
		Source:      &source,
		Preparation: &preparation,
		OperationID: operationID,
		Fingerprint: "f",
		Queue:       ResumeQueueDispositionStart,
		Timestamp:   "now",
		CarriedKeys: []GrantedMoveKey{},
	})
	MoveMachineStep(&op, MoveMachineEventAccepted(&preparation, true))
	return op
}

// The mutant tests below each change one production decision and must
// produce their named trace. They run beside each other: every one explores
// its whole bounded space, because the model's properties do not depend on
// the mutant.

func crossMutantTest(t *testing.T, mutant crossMutant, properties ...string) {
	t.Parallel()
	depth := 16
	switch mutant {
	case crossMutantMissingRecovery, crossMutantAdoptWrongDestination, crossMutantDropStartingRecovery:
		depth = 4
	case crossMutantIgnoreHandbackPreflight, crossMutantDropAcceptedStopOwner:
		depth = 4
	case crossMutantCaptureObserved, crossMutantDropNoOrigin, crossMutantSplitCancellationDisposition:
		depth = 8
	case crossMutantTeardownCleanup, crossMutantTeardownTarget, crossMutantTeardownHealth,
		crossMutantSealedPolicy, crossMutantSupersedeBootingDestination:
		depth = 10
	case crossMutantAdoptUnrecordedDestination, crossMutantSplitOwnershipCommit:
		depth = 12
	case crossMutantOmitQueueLock, crossMutantUnlockDestination, crossMutantAllowPendingLifecycle,
		crossMutantRetryDefaultQueue, crossMutantAllowChangedStore, crossMutantRejectHandbackSettlement:
		depth = 18
	default:
	}
	checker := modelCheck(crossTargetModel{mutant: mutant}, depth)
	for _, property := range properties {
		trace := checker.AssertAnyDiscovery(t, property).IntoActions()
		t.Logf("%s: %v", property, trace)
	}
}

func inPlaceMutantTest(t *testing.T, mutant inPlaceMutant, properties ...string) {
	t.Parallel()
	checker := modelCheck(inPlaceModel{mutant: mutant, operationID: "original"}, 14)
	for _, property := range properties {
		trace := checker.AssertAnyDiscovery(t, property).IntoActions()
		t.Logf("%s: %v", property, trace)
	}
}

func successorMutantTest(t *testing.T, mutant successorMutant, properties ...string) {
	t.Parallel()
	checker := modelCheck(successorModel{mutant: mutant}, 14)
	for _, property := range properties {
		trace := checker.AssertAnyDiscovery(t, property).IntoActions()
		t.Logf("%s: %v", property, trace)
	}
}

func TestCloseOwnedMoveContinuationMutant(t *testing.T) {
	crossMutantTest(t, crossMutantMoveActsOnCloseOwned, "close_owned_skips_move_continuation")
}

func TestSplitCrossCancelClosingMutant(t *testing.T) {
	crossMutantTest(t, crossMutantSplitCancellationDisposition,
		"settled_cross_cancel_not_closing", "crash_never_observes_cross_settled_cancel_closing")
}

func TestComposedMissingQueueLockMutant(t *testing.T) {
	crossMutantTest(t, crossMutantOmitQueueLock, "locked_queue_unchanged")
}

func TestComposedDestinationChangedAfterQueueStartMutant(t *testing.T) {
	crossMutantTest(t, crossMutantUnlockDestination, "locked_destination_unchanged", "queue_stays_on_one_store")
}

func TestComposedExplicitQueueChangeMutant(t *testing.T) {
	crossMutantTest(t, crossMutantIgnoreQueueRefusal, "locked_queue_unchanged")
}

func TestPendingQueueAdmitsDisallowedLifecycleMutant(t *testing.T) {
	crossMutantTest(t, crossMutantAllowPendingLifecycle, "pending_queue_blocks_disallowed_lifecycle")
}

func TestComposedUnconfirmedTeardownRestartMutant(t *testing.T) {
	crossMutantTest(t, crossMutantTeardownCleanup, "safe_rollback")
}

func TestComposedMismatchedTargetTeardownMutant(t *testing.T) {
	crossMutantTest(t, crossMutantTeardownTarget, "safe_rollback")
}

func TestComposedErrorStateTeardownMutant(t *testing.T) {
	crossMutantTest(t, crossMutantTeardownHealth, "safe_rollback")
}

func TestDestroyPreemptsCommittedMoveMutant(t *testing.T) {
	crossMutantTest(t, crossMutantCancelCommittedPreemption, "destroy_never_cancels_committed_move")
}

func TestLiveUnrecordedDestinationAdoptedMutant(t *testing.T) {
	crossMutantTest(t, crossMutantAdoptUnrecordedDestination, "ownership_has_durable_destination")
}

func TestSplitDestinationOwnershipTransactionMutant(t *testing.T) {
	crossMutantTest(t, crossMutantSplitOwnershipCommit, "operation_and_session_have_one_owner")
}

func TestSuspendSupersedesBootingDestinationMutant(t *testing.T) {
	crossMutantTest(t, crossMutantSupersedeBootingDestination, "booting_destination_not_superseded")
}

func TestAcceptedStopOwnerDroppedOnLookupFailureMutant(t *testing.T) {
	crossMutantTest(t, crossMutantDropAcceptedStopOwner, "accepted_stop_retains_owner")
}

func TestAcceptedOriginChangedMutant(t *testing.T) {
	crossMutantTest(t, crossMutantCaptureObserved, "capture_uses_accepted_operation_consent_and_origin")
}

func TestAcceptedNoOriginLostMutant(t *testing.T) {
	crossMutantTest(t, crossMutantDropNoOrigin, "capture_uses_accepted_operation_consent_and_origin")
}

func TestObservedAuthorizationAfterCrashMutant(t *testing.T) {
	crossMutantTest(t, crossMutantCaptureObserved, "capture_after_crash_uses_accepted_authorization")
}

func TestRetryDefaultQueueMutant(t *testing.T) {
	crossMutantTest(t, crossMutantRetryDefaultQueue, "locked_queue_unchanged")
}

func TestChangedStoreAfterLostQueueAckMutant(t *testing.T) {
	crossMutantTest(t, crossMutantAllowChangedStore, "queue_stays_on_one_store")
}

func TestSealedSourcePolicyMutant(t *testing.T) {
	crossMutantTest(t, crossMutantSealedPolicy, "sealed_source_allows_policy_change")
}

func TestChildHandbackIgnoredInQuotaPreflightMutant(t *testing.T) {
	crossMutantTest(t, crossMutantIgnoreHandbackPreflight, "handback_invalidates_quota_preflight")
}

func TestChildHandbackRejectionFailsMoveMutant(t *testing.T) {
	crossMutantTest(t, crossMutantRejectHandbackSettlement, "child_handback_is_preserved")
}

func TestMissingRecoveryContinuationMutant(t *testing.T) {
	crossMutantTest(t, crossMutantMissingRecovery, "every_phase_has_continuation")
}

func TestWrongReadyDestinationAdoptedMutant(t *testing.T) {
	crossMutantTest(t, crossMutantAdoptWrongDestination, "wrong_destination_not_adopted")
}

func TestDestinationStartingReadyDestinationRollbackMutant(t *testing.T) {
	crossMutantTest(t, crossMutantDropStartingRecovery, "ready_destination_adopted")
}

func TestRecreatedStoreSettlementLeavesChildAdmissionClosedMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantSkipReopen, "child_admission_not_left_closed")
}

func TestRecreatedStoreReconciliationSkipsReopenMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantSkipReopen, "changed_store_reconciliation_reopens_admission")
}

func TestRecreatedStoreLosesDestinationIdentityMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantLoseRecreatedDestination, "committed_reload_not_reverted")
}

func TestFailedReloadPromotedToStartedMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantPromoteFailedReload, "failed_reload_not_promoted_to_started")
}

func TestCancelledUnfencedMoveLeftClosingMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantOmitClosingDisposition, "settled_cancel_not_closing")
}

func TestSplitCancelClosingCrashMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantSplitClosingTransaction, "crash_never_observes_settled_cancel_closing")
}

func TestCommittedDispatchCancellationMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantCancelOverridesRelease, "dispatch_commit_finishes_forward")
}

func TestUnfencedCancelLeavesChildAdmissionClosedMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantSkipReopen, "unfenced_cancel_reopens_child_admission")
}

func TestFailedReloadHoldOutlivesSettlementMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantLeaveFailedHold, "failed_reload_hold_settles")
}

func TestDeadWorkerRetirementDropsQueueBoundaryMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantDropRetirementBoundary, "dead_worker_preserves_queue_boundary")
}

func TestExplicitResumeIgnoresMoveOwnershipMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantResumeIgnoresOwnership,
		"resume_preserves_owned_move", "resume_preserves_admitted_queue", "resume_preserves_fenced_reload")
}

func TestRecreatedStoreForeignHoldMutant(t *testing.T) {
	inPlaceMutantTest(t, inPlaceMutantReleaseForeignHold, "foreign_hold_not_released")
}

func TestWorkerObservationDuringMoveMutant(t *testing.T) {
	successorMutantTest(t, successorMutantObserveIgnoresMoveGate, "move_and_repair_never_overlap")
}

func TestPriorCompletedReceiptReusedMutant(t *testing.T) {
	successorMutantTest(t, successorMutantReuseCompletedReceipt, "fresh_request_never_reuses_completed_receipt")
}

func TestMismatchedCancelIdentityMutant(t *testing.T) {
	successorMutantTest(t, successorMutantIgnoreCancelIdentity, "stale_cancel_does_not_affect_successor")
}

func TestCancellationUsedAsCloseAuthorityMutant(t *testing.T) {
	successorMutantTest(t, successorMutantCancelAsClose, "cancel_is_not_close_authority")
}

func TestHoldRepairWithoutLifecycleGateMutant(t *testing.T) {
	successorMutantTest(t, successorMutantIgnoreRepairGate, "hold_repair_respects_lifecycle_owner")
}

func (m crossTargetModel) Key(s crossTargetState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m crossTargetModel) ValueKey(s crossTargetState) any { return s }

func (m inPlaceModel) Key(s inPlaceState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m inPlaceModel) ValueKey(s inPlaceState) any { return s }

func (m successorModel) Key(s successorState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m successorModel) ValueKey(s successorState) any { return s }

type fenceMutant uint8

const (
	fenceMutantNone fenceMutant = iota
	fenceMutantClearByKind
	fenceMutantIgnoreUncertain
	fenceMutantDestroyingOverwritesSuspend
	fenceMutantReviveClosedRecipient
)

// fenceState holds an absent CloseKind as "".
type fenceState struct {
	recipientCase              uint8
	firstKind                  CloseKind
	first                      CloseKind
	second                     CloseKind
	events                     uint8
	uncertain                  bool
	sent                       bool
	violation                  bool
	suspendMisclassifiedClosed bool
}

type fenceAction uint8

const (
	fenceActionFirst fenceAction = iota
	fenceActionSecond
	fenceActionReleaseFirst
	fenceActionAttempt
	fenceActionReleaseSecond
)

type fenceModel struct{ mutant fenceMutant }

func (fenceModel) Key(s fenceState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (fenceModel) ValueKey(s fenceState) any { return s }

func (fenceModel) InitStates() []fenceState {
	var states []fenceState
	for recipientCase := uint8(0); recipientCase < 8; recipientCase++ {
		for _, firstKind := range []CloseKind{CloseKindClose, CloseKindSuspend, CloseKindRestart} {
			for _, uncertain := range []bool{false, true} {
				states = append(states, fenceState{recipientCase: recipientCase, firstKind: firstKind, uncertain: uncertain})
			}
		}
	}
	return states
}

func (fenceModel) Actions(s fenceState) []fenceAction {
	var out []fenceAction
	if s.events&1 == 0 {
		out = append(out, fenceActionFirst)
	}
	if s.events&2 == 0 {
		out = append(out, fenceActionSecond)
	}
	if s.events&1 != 0 && s.events&4 == 0 {
		out = append(out, fenceActionReleaseFirst)
	}
	if s.events&8 == 0 {
		out = append(out, fenceActionAttempt)
	}
	if s.events&2 != 0 && s.events&16 == 0 {
		out = append(out, fenceActionReleaseSecond)
	}
	return out
}

func (m fenceModel) NextState(s fenceState, action fenceAction) (fenceState, bool) {
	n := s
	switch action {
	case fenceActionFirst:
		n.events |= 1
		n.first = n.firstKind
	case fenceActionSecond:
		n.events |= 2
		n.second = CloseKindClose
	case fenceActionReleaseFirst:
		n.events |= 4
		n.first = ""
		if m.mutant == fenceMutantClearByKind && s.first == s.second {
			n.second = ""
		}
	case fenceActionAttempt:
		n.events |= 8
		var kinds []CloseKind
		for _, kind := range []CloseKind{n.first, n.second} {
			if kind != "" {
				kinds = append(kinds, kind)
			}
		}
		closeKind, hasClose := ActiveCloseKind(kinds...)
		var close *CloseKind
		if hasClose {
			close = &closeKind
		}
		var state *SessionState
		var durable *CloseKind
		var archived, child, resume bool
		pick := func(value SessionState) { state = &value }
		kind := func(value CloseKind) { durable = &value }
		switch n.recipientCase {
		case 0:
			pick(SessionStateRunning)
		case 1:
			pick(SessionStateStopped)
			kind(CloseKindSuspend)
		case 2:
			pick(SessionStateStopped)
			kind(CloseKindClose)
			child = true
		case 3:
			pick(SessionStateStopped)
			child = true
		case 4:
			pick(SessionStateError)
			archived = true
		case 5:
			pick(SessionStateDestroying)
			kind(CloseKindSuspend)
			child, resume = true, true
		case 6:
			pick(SessionStateDestroying)
			kind(CloseKindClose)
			child = true
		}
		if m.mutant == fenceMutantDestroyingOverwritesSuspend && state != nil && *state == SessionStateDestroying {
			kind(CloseKindClose)
		}
		disposition := RecipientDispositionOf(state, durable, close, archived, child, resume)
		if n.recipientCase == 5 && !(close != nil && *close == CloseKindClose) && disposition != RecipientDispositionResumable {
			n.suspendMisclassifiedClosed = true
		}
		if m.mutant == fenceMutantReviveClosedRecipient && n.recipientCase != 0 {
			disposition = RecipientDispositionLive
		}
		decision := SubmissionFence(disposition, close, RelayCommandClearContext{})
		if !decision.Refuse && (!n.uncertain || m.mutant == fenceMutantIgnoreUncertain) {
			n.sent = true
			n.violation = n.uncertain ||
				n.recipientCase != 0 ||
				(s.events&2 != 0 && s.events&16 == 0) ||
				s.first != "" ||
				s.second != ""
		}
	case fenceActionReleaseSecond:
		n.events |= 16
		n.second = ""
	}
	return n, true
}

func (fenceModel) Properties() []ModelProperty[fenceState] {
	return []ModelProperty[fenceState]{
		ModelAlwaysProperty("submission_fenced", func(s fenceState) bool { return !s.violation }),
		ModelAlwaysProperty("destroying_suspend_stays_resumable", func(s fenceState) bool { return !s.suspendMisclassifiedClosed }),
	}
}

func TestDurableCloseDominatesSuspendAndLiveState(t *testing.T) {
	for _, state := range []SessionState{SessionStateDestroying, SessionStateRunning} {
		durable, inFlight := CloseKindClose, CloseKindSuspend
		if got := RecipientDispositionOf(&state, &durable, &inFlight, false, true, false); got != RecipientDispositionClosedForGood {
			t.Errorf("%v: disposition = %v", state, got)
		}
	}
}

func TestPermanentCloseJoinRequiresCompatibleOwner(t *testing.T) {
	if got := AdmitJoin(true, true, true, true, false); got != JoinDecisionDifferentRequest {
		t.Errorf("got %v", got)
	}
	if got := AdmitJoin(true, true, false, true, false); got != JoinDecisionDifferentOperation {
		t.Errorf("got %v", got)
	}
	if got := AdmitJoin(true, true, true, true, true); got != JoinDecisionJoin {
		t.Errorf("got %v", got)
	}
}

func TestCloseHoldsAndSubmissionFenceModel(t *testing.T) {
	model := fenceModel{mutant: fenceMutantNone}
	assertAcyclic[fenceState, fenceAction](t, model)
	checker := ModelCheckBFS[fenceState, fenceAction](model)
	t.Logf("%d states (%d unique)", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestSameKindCloseClearMutant(t *testing.T) {
	ModelCheckBFS[fenceState, fenceAction](fenceModel{mutant: fenceMutantClearByKind}).AssertAnyDiscovery(t, "submission_fenced")
}

func TestUncertainMailboxResendMutant(t *testing.T) {
	ModelCheckBFS[fenceState, fenceAction](fenceModel{mutant: fenceMutantIgnoreUncertain}).AssertAnyDiscovery(t, "submission_fenced")
}

func TestDestroyingSuspendOverwrittenMutant(t *testing.T) {
	ModelCheckBFS[fenceState, fenceAction](fenceModel{mutant: fenceMutantDestroyingOverwritesSuspend}).
		AssertAnyDiscovery(t, "destroying_suspend_stays_resumable")
}

func TestClosedRecipientRevivedMutant(t *testing.T) {
	ModelCheckBFS[fenceState, fenceAction](fenceModel{mutant: fenceMutantReviveClosedRecipient}).AssertAnyDiscovery(t, "submission_fenced")
}
