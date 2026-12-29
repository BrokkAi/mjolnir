// Port of mj-core/src/state/child_park_machine.rs.
//
// Decisions for who owns a sub-agent's worker between the end of its turn and
// its park or its wake, and what a seeded child's own outcome says about its
// start. Callers perform the effects. Each function reads the facts it is given and nothing else: no
// I/O, no clock. See `.agents/plans/model-checked-subagent-lifecycle.md`.

package core

import "strings"

// RecordWithTarget is Rust's `(SessionState, bool)`: a session record's state
// and whether it still names a target.
type RecordWithTarget struct {
	State     SessionState
	HasTarget bool
}

// ---------------------------------------------------------------------------
// Where a child is in its park / wake cycle.
// ---------------------------------------------------------------------------

// ChildLife is what a caller that holds input for a child must do about its
// worker.
type ChildLife int

const (
	// ChildLifeRunning: a running record with no park or wake in flight.
	ChildLifeRunning ChildLife = iota
	// ChildLifeParking: a park is in flight. The record still says Running,
	// or already says Parked while the park finishes.
	ChildLifeParking
	// ChildLifeParked: the record says Parked and nothing is in flight.
	ChildLifeParked
	// ChildLifeClosing: the child is being closed or destroyed.
	ChildLifeClosing
	// ChildLifeOther: any other record state.
	ChildLifeOther
	ChildLifeAutoSuspending
	ChildLifeAutoSuspended
)

// ChildLifeOf is `ChildLife::of`. parkRunning comes from the lifecycle
// registry, the only owner of "a Park is running for this session".
// closeRequested is the registered close intent: it can precede the durable
// close, and a child whose close is registered is closing, so nothing may
// wake it.
func ChildLifeOf(state SessionState, parkRunning, closeRequested bool) ChildLife {
	return ChildLifeOfWithAutoSuspend(state, parkRunning, closeRequested, false, nil)
}
func ChildLifeOfWithAutoSuspend(state SessionState, parkRunning, closeRequested, autoSuspended bool, closeKind *CloseKind) ChildLife {
	if closeKind != nil && *closeKind == CloseKindClose {
		if closeRequested {
			return ChildLifeClosing
		}
		switch state {
		case SessionStateParked, SessionStateRunning, SessionStateClosing, SessionStateDestroying:
			return ChildLifeClosing
		default:
			return ChildLifeOther
		}
	}
	if autoSuspended && (state == SessionStateClosing || state == SessionStateDestroying) {
		return ChildLifeAutoSuspending
	}
	if autoSuspended && state == SessionStateStopped && closeKind != nil && *closeKind == CloseKindSuspend {
		return ChildLifeAutoSuspended
	}

	switch {
	case (state == SessionStateParked || state == SessionStateRunning) && closeRequested:
		return ChildLifeClosing
	case state == SessionStateParked && parkRunning:
		return ChildLifeParking
	case state == SessionStateParked:
		return ChildLifeParked
	case state == SessionStateRunning && parkRunning:
		return ChildLifeParking
	case state == SessionStateRunning:
		return ChildLifeRunning
	case state == SessionStateClosing || state == SessionStateDestroying:
		return ChildLifeClosing
	}
	return ChildLifeOther
}

// WantsWake: input for this child needs a wake, or the end of the park in
// flight, before it can reach a worker. This is the one answer to "is this
// child parked or parking".
func (l ChildLife) WantsWake() bool {
	return l == ChildLifeParked || l == ChildLifeParking || l == ChildLifeAutoSuspended
}

func (l ChildLife) IsTransparentlyParked() bool {
	return l == ChildLifeParked || l == ChildLifeAutoSuspending || l == ChildLifeAutoSuspended
}

// ---------------------------------------------------------------------------
// Park admission.
// ---------------------------------------------------------------------------

// ParkAdmissionInput is the facts that decide whether a housekeeping park may
// start. A park never preempts a worker owner: it defers and the coordinator
// asks again.
type ParkAdmissionInput struct {
	// Owner is the lifecycle registry's view, read under the runtime owner
	// lock before the request queues. Nil once the request is first in line.
	Owner *OwnerFacts
	// Worker is read when the request is first in line.
	Worker WorkerOwnerFacts
}

// OwnerFacts is the lifecycle registry's view of the session.
type OwnerFacts struct {
	// IntentQueued: some lifecycle request is queued for the session.
	IntentQueued bool
	// LifecycleRunning: a lifecycle operation is running for the session.
	LifecycleRunning bool
}

// WorkerOwnerFacts: each fact is nil until the caller has read it. Reading a
// fact takes a resource or does I/O, so the caller asks in the order below and
// stops at the first Defer: a later fact is read only after the earlier ones
// passed.
type WorkerOwnerFacts struct {
	// GateAdmits (1): the recovery gate admitted a foreground entry: no
	// foreground holder, background holder (including a worker replacement)
	// or relay lease.
	GateAdmits *bool
	// RestartIntent (2): a durable worker restart intent exists for the
	// session.
	RestartIntent *bool
	// MemorySlotFree (3): the project-memory sync slot is free.
	MemorySlotFree *bool
	// Draining (4): handoff admission was refused because the daemon is
	// draining.
	Draining *bool
}

// ChildParkDeferReason is why a park defers.
type ChildParkDeferReason int

const (
	ChildParkDeferReasonLifecycleQueued ChildParkDeferReason = iota
	ChildParkDeferReasonLifecycleRunning
	ChildParkDeferReasonGateRefused
	ChildParkDeferReasonWorkerRestartIntent
	ChildParkDeferReasonMemorySyncBusy
	ChildParkDeferReasonDraining
)

// ParkAdmission is whether a housekeeping park may start.
//
//sumtype:decl
type ParkAdmission interface {
	isParkAdmission()
}

// ParkAdmissionAdmit: every fact given passes. With all facts given, the park
// is admitted.
type ParkAdmissionAdmit struct{}

// ParkAdmissionDefer: the park waits.
type ParkAdmissionDefer struct{ Reason ChildParkDeferReason }

func (ParkAdmissionAdmit) isParkAdmission() {}
func (ParkAdmissionDefer) isParkAdmission() {}

func optionIsFalse(fact *bool) bool { return fact != nil && !*fact }
func optionIsTrue(fact *bool) bool  { return fact != nil && *fact }

// ParkAdmissionOf is `park_admission`.
func ParkAdmissionOf(input *ParkAdmissionInput) ParkAdmission {
	if owner := input.Owner; owner != nil {
		if owner.IntentQueued {
			return ParkAdmissionDefer{Reason: ChildParkDeferReasonLifecycleQueued}
		}
		if owner.LifecycleRunning {
			return ParkAdmissionDefer{Reason: ChildParkDeferReasonLifecycleRunning}
		}
	}
	worker := input.Worker
	switch {
	case optionIsFalse(worker.GateAdmits):
		return ParkAdmissionDefer{Reason: ChildParkDeferReasonGateRefused}
	case optionIsTrue(worker.RestartIntent):
		return ParkAdmissionDefer{Reason: ChildParkDeferReasonWorkerRestartIntent}
	case optionIsFalse(worker.MemorySlotFree):
		return ParkAdmissionDefer{Reason: ChildParkDeferReasonMemorySyncBusy}
	case optionIsTrue(worker.Draining):
		return ParkAdmissionDefer{Reason: ChildParkDeferReasonDraining}
	}
	return ParkAdmissionAdmit{}
}

// ---------------------------------------------------------------------------
// Unpark admission.
// ---------------------------------------------------------------------------

// UnparkAdmissionInput is the facts the lifecycle admission reads, under the
// runtime owner lock that also orders a close's registration, when it
// decides to admit a wake.
type UnparkAdmissionInput struct {
	// CloseRequested: a close is registered for the child. It can precede the
	// lifecycle intent and the durable record.
	CloseRequested bool
}

// UnparkAdmission is whether a wake is admitted.
type UnparkAdmission int

const (
	UnparkAdmissionAdmit UnparkAdmission = iota
	// UnparkAdmissionRefuseClosing: the child is being closed: nothing may
	// start its worker.
	UnparkAdmissionRefuseClosing
)

// UnparkAdmissionOf is `unpark_admission`: the admission, not the caller's
// earlier snapshot, decides a wake: a close can register between the
// snapshot and the admission.
func UnparkAdmissionOf(input *UnparkAdmissionInput) UnparkAdmission {
	if input.CloseRequested {
		return UnparkAdmissionRefuseClosing
	}
	return UnparkAdmissionAdmit
}

// ---------------------------------------------------------------------------
// The park itself.
// ---------------------------------------------------------------------------

// ParkOutcome is how one park attempt ended. Only ParkOutcomeParked changed
// anything.
type ParkOutcome int

const (
	// ParkOutcomeParked: the worker was stopped and the record says Parked.
	ParkOutcomeParked ParkOutcome = iota
	// ParkOutcomeBusy: the child had work in flight or queued, such as a
	// prompt its parent sent after the turn ended, so it was left running.
	ParkOutcomeBusy
	// ParkOutcomeNotRunning: the child is not a running sub-agent any more
	// (it is closing, already parked, or gone), so there was nothing to park.
	ParkOutcomeNotRunning
)

// BusyReason is why a park left the child running.
type BusyReason int

const (
	// BusyReasonDeclined: admission deferred the park.
	BusyReasonDeclined BusyReason = iota
	// BusyReasonWorkerBusy: the worker reported work at the idle barrier, or
	// the barrier was refused.
	BusyReasonWorkerBusy
	// BusyReasonUndeliveredMail: the parent's message for the child is in the
	// outbox and undelivered.
	BusyReasonUndeliveredMail
)

// ParkDecision is what a park does next.
//
//sumtype:decl
type ParkDecision interface {
	isParkDecision()
}

// ParkDecisionTakeBarrier: the record says running: take the worker's idle
// barrier.
type ParkDecisionTakeBarrier struct{}

// ParkDecisionStop: the barrier holds: stop the worker, then record the
// child.
type ParkDecisionStop struct{}

// ParkDecisionBusy: leave the child running.
type ParkDecisionBusy struct{ Reason BusyReason }

// ParkDecisionNotRunning: nothing to park.
type ParkDecisionNotRunning struct{}

func (ParkDecisionTakeBarrier) isParkDecision() {}
func (ParkDecisionStop) isParkDecision()        {}
func (ParkDecisionBusy) isParkDecision()        {}
func (ParkDecisionNotRunning) isParkDecision()  {}

// ParkDecisionOutcome is `ParkDecision::outcome`; false for TakeBarrier
// (Rust's None).
func ParkDecisionOutcome(decision ParkDecision) (ParkOutcome, bool) {
	switch decision.(type) {
	case ParkDecisionStop:
		return ParkOutcomeParked, true
	case ParkDecisionBusy:
		return ParkOutcomeBusy, true
	case ParkDecisionNotRunning:
		return ParkOutcomeNotRunning, true
	case ParkDecisionTakeBarrier:
		return 0, false
	}
	panic("unclassified park decision")
}

// ParkPrecheck is what the daemon knows before it loads a controller. Nil
// means go on.
func ParkPrecheck(closeRequested, undeliveredMail bool) ParkDecision {
	if closeRequested {
		return ParkDecisionNotRunning{}
	} else if undeliveredMail {
		return ParkDecisionBusy{Reason: BusyReasonUndeliveredMail}
	}
	return nil
}

// BarrierOutcome is where the worker's idle barrier stands.
//
//sumtype:decl
type BarrierOutcome interface {
	isBarrierOutcome()
}

// BarrierOutcomeNotYet: not taken yet.
type BarrierOutcomeNotYet struct{}

// BarrierOutcomeRefused: the lease or its verified snapshot was refused.
type BarrierOutcomeRefused struct{}

// BarrierOutcomeReached: the worker holds its idle barrier. QuotaDeclined is
// true when the caller required a deferred quota assessment and the worker
// has none. Stale is true when the park was judged on a completed turn and
// the reserved worker has completed a different one since: the newer turn is
// judged on its own.
type BarrierOutcomeReached struct {
	QuotaDeclined bool
	Stale         bool
}

func (BarrierOutcomeNotYet) isBarrierOutcome()  {}
func (BarrierOutcomeRefused) isBarrierOutcome() {}
func (BarrierOutcomeReached) isBarrierOutcome() {}

// ParkInput is what ParkDecisionOf reads.
type ParkInput struct {
	// Record is the record as the controller loaded it; nil if the session is
	// gone.
	Record  *SessionState
	Barrier BarrierOutcome
}

// ParkDecisionOf is `park_decision`.
func ParkDecisionOf(input *ParkInput) ParkDecision {
	if input.Record == nil {
		return ParkDecisionNotRunning{}
	}
	if *input.Record == SessionStateRunning {
		switch barrier := input.Barrier.(type) {
		case BarrierOutcomeNotYet:
			return ParkDecisionTakeBarrier{}
		case BarrierOutcomeRefused:
			return ParkDecisionBusy{Reason: BusyReasonWorkerBusy}
		case BarrierOutcomeReached:
			if barrier.QuotaDeclined || barrier.Stale {
				return ParkDecisionBusy{Reason: BusyReasonWorkerBusy}
			}
			return ParkDecisionStop{}
		}
		panic("unclassified barrier outcome")
	}
	return ParkDecisionNotRunning{}
}

// ---------------------------------------------------------------------------
// A seeded child's start.
// ---------------------------------------------------------------------------

// StartupWorkerIsTerminal: nil is a session that is gone.
func StartupWorkerIsTerminal(state *SessionState) bool {
	if state == nil {
		return true
	}
	switch *state {
	case SessionStateError, SessionStateLost, SessionStateStopped, SessionStateDestroyedWithDataLoss:
		return true
	default:
		return false
	}
}

// SeededStartup is what a seeded child's own outcome says about one of its
// startup steps. The worker owns the decision: it holds the step from its
// seeding, and a required setting it fails makes it exit with a typed
// startup failure before it releases the brief (#1431). The daemon never
// stops the worker over a start; it reads the outcome.
type SeededStartup int

const (
	// SeededStartupPending: no receipt, and the record is not terminal yet.
	SeededStartupPending SeededStartup = iota
	// SeededStartupTaken: the worker's receipt says it took the step. A
	// receipt wins over any record, so a child that took its brief is never
	// published as a failed start.
	SeededStartupTaken
	// SeededStartupFailed: the record says Error, which the worker's typed
	// startup failure records once it has exited (and older daemons'
	// failed-start stop recorded only after the worker was stopped).
	SeededStartupFailed
	// SeededStartupEnded: the child ended for another reason, such as a
	// person closing or destroying it. Its close reports that; it is not a
	// failed start.
	SeededStartupEnded
)

// SeededStartupOf reads the step's receipt and the record, in that order of
// precedence. record is nil when the session is gone. The caller reads the
// record before the receipt, so a receipt projected before the record went
// terminal is seen.
func SeededStartupOf(receipt bool, record *SessionState) SeededStartup {
	switch {
	case receipt:
		return SeededStartupTaken
	case !StartupWorkerIsTerminal(record):
		return SeededStartupPending
	case record != nil && *record == SessionStateError:
		return SeededStartupFailed
	}
	return SeededStartupEnded
}

// ---------------------------------------------------------------------------
// Wake.
// ---------------------------------------------------------------------------

// ChildParkLiveness is what a probe of the child's worker said. Unknown never
// counts as dead: a probe that failed proves nothing (a duplicate worker was
// once admitted because `ps` failing read as dead).
type ChildParkLiveness int

const (
	ChildParkLivenessAlive ChildParkLiveness = iota
	ChildParkLivenessDead
	ChildParkLivenessUnknown
)

// ChildParkLivenessFromProbe reads the liveness script's exit status and
// output.
func ChildParkLivenessFromProbe(status int32, stdout string) ChildParkLiveness {
	if status != 0 {
		return ChildParkLivenessUnknown
	}
	switch strings.TrimSpace(stdout) {
	case "dead":
		return ChildParkLivenessDead
	case "alive", "starting":
		return ChildParkLivenessAlive
	}
	return ChildParkLivenessUnknown
}

// IsDead is `is_dead`.
func (l ChildParkLiveness) IsDead() bool { return l == ChildParkLivenessDead }

// UnparkDecision is what a wake does next.
//
//sumtype:decl
type UnparkDecision interface {
	isUnparkDecision()
}

// UnparkDecisionAlreadyRunning: already running: nothing to do.
type UnparkDecisionAlreadyRunning struct{}

// UnparkDecisionProbeLiveness: an intent row exists: probe the worker before
// deciding.
type UnparkDecisionProbeLiveness struct{}

// UnparkDecisionRetireDeadIntent: the intent's worker is proved dead: retire
// the intent, then begin.
type UnparkDecisionRetireDeadIntent struct{}

// UnparkDecisionRefuseLiveBoot: the intent's worker may be alive.
type UnparkDecisionRefuseLiveBoot struct{}

type UnparkDecisionBegin struct{}

// UnparkDecisionRefuse: the record is in a state that cannot be woken.
type UnparkDecisionRefuse struct{ State SessionState }

func (UnparkDecisionAlreadyRunning) isUnparkDecision()   {}
func (UnparkDecisionProbeLiveness) isUnparkDecision()    {}
func (UnparkDecisionRetireDeadIntent) isUnparkDecision() {}
func (UnparkDecisionRefuseLiveBoot) isUnparkDecision()   {}
func (UnparkDecisionBegin) isUnparkDecision()            {}
func (UnparkDecisionRefuse) isUnparkDecision()           {}

// UnparkDecisionOf is `unpark_decision`. intent says a worker restart intent
// row exists; the phase does not matter because only a proved-dead worker
// lets the wake retire it. liveness is nil until the caller has probed; a
// probe is needed only with an intent.
func UnparkDecisionOf(state SessionState, intent bool, liveness *ChildParkLiveness) UnparkDecision {
	switch {
	case state == SessionStateRunning:
		return UnparkDecisionAlreadyRunning{}
	case state == SessionStateParked && !intent:
		return UnparkDecisionBegin{}
	case state == SessionStateParked && liveness == nil:
		return UnparkDecisionProbeLiveness{}
	case state == SessionStateParked && *liveness == ChildParkLivenessDead:
		return UnparkDecisionRetireDeadIntent{}
	case state == SessionStateParked:
		return UnparkDecisionRefuseLiveBoot{}
	}
	return UnparkDecisionRefuse{State: state}
}

// ChildParkWakeFailure is what a failed wake does.
type ChildParkWakeFailure int

const (
	// ChildParkWakeFailureRollbackToParked: the worker is proved dead: the
	// child returns to Parked, the failure is recorded and the intent released
	// in one transaction.
	ChildParkWakeFailureRollbackToParked ChildParkWakeFailure = iota
	// ChildParkWakeFailureMarkError: the working directory is gone for good,
	// and a plain wake would only repeat the failure: the child is Error.
	ChildParkWakeFailureMarkError
	// ChildParkWakeFailureLeaveForActor: the worker may be alive: leave
	// Running and the intent for the actor, or for Move recovery when the wake
	// belongs to a Move.
	ChildParkWakeFailureLeaveForActor
)

// ChildParkWakeFailureOf is `wake_failure`. A missing working directory
// stops the worker before it opens its relay, so a Move that finds one has not
// taken effect and the child returns to its source profile.
func ChildParkWakeFailureOf(liveness ChildParkLiveness, workingDirectoryMissing, moving bool) ChildParkWakeFailure {
	if workingDirectoryMissing {
		if moving {
			return ChildParkWakeFailureRollbackToParked
		}
		return ChildParkWakeFailureMarkError
	} else if liveness.IsDead() {
		return ChildParkWakeFailureRollbackToParked
	}
	return ChildParkWakeFailureLeaveForActor
}
