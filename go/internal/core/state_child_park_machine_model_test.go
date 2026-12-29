// Port of mj-core/src/state/child_park_machine/model.rs.
//
// Bounded model of one sub-agent's worker ownership: park, wake, close and
// startup-failure stop, under crashes, a draining handoff, worker
// replacement and concurrent input. It runs the production decisions of
// child_park_machine, mailbox_delivery_machine, move_machine and
// worker_restart_machine.
//
// The durable store (record, native id, restart intent, outbox mail, startup
// group) is separate from the volatile daemon world (lifecycle registry,
// recovery-gate holder, close request, draining flag), which a crash drops.
// The worker process is physical: it survives a daemon crash.
//
// Every recurring environment action spends a fault budget. Resolving a
// fault is free. Acyclic then shows every run ends, and the settled
// properties judge every end.

package core

import (
	"fmt"
	"iter"
	"os"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"slices"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Mutants and known defects.
// ---------------------------------------------------------------------------

// cpMutant: each mutant removes one protecting rule, reintroducing a past
// defect.
type cpMutant int

const (
	cpMutantNone cpMutant = iota //nolint:unused // the zero value is the unmutated model
	// 6d36ecf2c: a housekeeping park preempts the worker owner.
	cpMutantParkPreemptsOwner
	// 594ffba6f: the deferring admission also guards the failed-start stop.
	cpMutantDeferFailureStop
	// a69665ce7: a park is admitted while the handoff drains.
	cpMutantParkIgnoresDrain
	// 4ab96beb2: a declined park supersedes the retained owner's intent.
	cpMutantDeferDropsRetainedOwner
	// d18c13c80, 427171943: unknown liveness reads as dead.
	cpMutantUnknownAsDead
	// d18c13c80: a failed wake's rollback and its intent release are two
	// writes.
	cpMutantNonAtomicRollback
	// 5f246a135: Running and the boot intent are two writes.
	cpMutantNonAtomicCommit
	// 5f246a135: an observation timeout stops a live worker.
	cpMutantTimeoutStopsWorker
	// 6a662bf71: an accepted wake that exits is restarted without a backoff.
	cpMutantNoBackoff
	// 85b7869b5: the owner writes Parked after releasing admission.
	cpMutantParkedWriteAfterRelease
	// The park's precheck ignores the parent's undelivered mail.
	cpMutantParkIgnoresMail
	// 88c36a368: failure is published when the park found the worker busy.
	cpMutantFailureOnBusy
	// 88c36a368 follow-ups: Error is recorded before the stop is confirmed.
	cpMutantErrorBeforeStop
	// ba6c34276: a refused first prompt leaves its worker running.
	cpMutantRejectionSkipsStop
	// 406d3add2 and 70bf11c36 residual: nothing restarts the worker of a
	// child whose park stopped it but never recorded Parked.
	cpMutantNoActorRecovery
	// The park control accepts a cancel its work then ignores.
	cpMutantParkCancellable
	// The wake's lifecycle admission does not look at the registered close:
	// only the caller's earlier snapshot does.
	cpMutantAdmissionIgnoresRegisteredClose
	// The coordinator never asks again after a refused park.
	cpMutantParkNeverRetries
	// The park stops a worker without the idle barrier's verdict.
	cpMutantParkWithoutBarrier
	// A busy rejection marks the startup step accepted although the worker
	// refused the brief.
	cpMutantBusyAcceptsTheBrief
	// 1319afce6: the coordinator re-parks a turn it already settled.
	cpMutantReparksSettledTurn
	// The wake commit does not guard on the record still being Parked.
	cpMutantUnparkIgnoresClose
	// 64701b233: teardown does not retire the boot intent.
	cpMutantTeardownKeepsIntent
	// Wake preparation and readiness hold handoff admission.
	cpMutantHoldsAdmissionAcrossWaits
	// #1819: yield between the durable wake write and its reply.
	cpMutantYieldsDuringLaunch
	// #1819: the launch takes admission while a handoff drains.
	cpMutantLaunchIgnoresDrain
	// #1819: a registered close alone settles pending mail.
	cpMutantCloseDropsMail
	// A permanent close reports a fenced attempt as a definite failure.
	cpMutantCloseFailsAttempt
	// A close forgets an attempt recorded before the actor could submit.
	cpMutantCloseForgetsRecordedAttempt
	// A sweep trusts the parked record despite the registered close.
	cpMutantMailIgnoresClose
	// A foreground lifecycle that does not queue behind the park writes the
	// close while the park still holds a stale clone.
	cpMutantCloseBypassesRegistry
)

// ---------------------------------------------------------------------------
// State.
// ---------------------------------------------------------------------------

type cpRec uint8

const (
	cpRecRunning cpRec = iota
	cpRecParked
	cpRecError
	cpRecClosing
	cpRecStopped
)

func (r cpRec) st() SessionState {
	switch r {
	case cpRecRunning:
		return SessionStateRunning
	case cpRecParked:
		return SessionStateParked
	case cpRecError:
		return SessionStateError
	case cpRecClosing:
		return SessionStateClosing
	case cpRecStopped:
		return SessionStateStopped
	}
	panic("unclassified record")
}

type cpWorker uint8

const (
	cpWorkerAlive cpWorker = iota
	cpWorkerDead
)

type cpBrief uint8

const (
	cpBriefNotYet cpBrief = iota
	cpBriefAccepted
	cpBriefDone
	cpBriefRefused
)

type cpGroup uint8

const (
	cpGroupPending cpGroup = iota
	cpGroupAccepted
	cpGroupFailed
)

type cpInp uint8

const (
	cpInpNone cpInp = iota
	cpInpWaiting
	cpInpDelivered
	cpInpRefused
)

type cpMailState uint8

const (
	cpNoMail cpMailState = iota
	cpPendingMail
	cpRecordedMail  // durable attempt with a submit still to run in this daemon
	cpAttemptedMail // durable attempt awaiting another sweep
)

func (mail cpMailState) hasAttempt() bool {
	return mail == cpRecordedMail || mail == cpAttemptedMail
}

func (mail cpMailState) row() OutboxRow {
	if mail.hasAttempt() {
		return OutboxRow{AttemptID: new("attempt")}
	}
	return OutboxRow{}
}

type cpPStep uint8

const (
	cpPStepAdmitted cpPStep = iota
	cpPStepPrechecked
	cpPStepBarrier
	cpPStepStopped
	cpPStepNativeWritten
	cpPStepParkedWritten
)

type cpUStep uint8

const (
	cpUStepAdmitted cpUStep = iota
	cpUStepDecided
	cpUStepLaunching
	cpUStepCommitted
	cpUStepStarted
	// cpUStepRolledBack: rollback written, intent not yet released (only
	// NonAtomicRollback).
	cpUStepRolledBack
	// cpUStepCommitHalf: intent written, record still Parked (only
	// NonAtomicCommit).
	cpUStepCommitHalf
)

type cpCStep uint8

const (
	cpCStepAdmitted cpCStep = iota
	cpCStepCommitted
	cpCStepStopped
)

// cpSent is a request that crossed a process boundary: it took effect at the
// receiver and its reply has not reached the caller yet.
type cpSent uint8

const (
	cpSentNo cpSent = iota
	// cpSentYes: the receiver acted; the reply is in flight.
	cpSentYes
	// cpSentRefused: the receiver refused; the refusal is in flight.
	cpSentRefused
)

type cpLcKind uint8

const (
	cpLcNone cpLcKind = iota
	// cpLcPark: a housekeeping park (failure == false) or a failed-start
	// stop.
	cpLcPark
	cpLcUnpark
	cpLcClose
)

// cpLc is the running lifecycle. Fields that a kind does not use stay zero.
type cpLc struct {
	kind      cpLcKind
	failure   bool
	pstep     cpPStep
	ustep     cpUStep
	cstep     cpCStep
	cancelled bool
	sent      cpSent
	destroy   bool
}

func cpPark(failure bool, step cpPStep, cancelled bool, sent cpSent) cpLc {
	return cpLc{kind: cpLcPark, failure: failure, pstep: step, cancelled: cancelled, sent: sent}
}

func cpUnpark(step cpUStep, cancelled bool, sent cpSent) cpLc {
	return cpLc{kind: cpLcUnpark, ustep: step, cancelled: cancelled, sent: sent}
}

func cpClose(destroy bool, step cpCStep) cpLc {
	return cpLc{kind: cpLcClose, destroy: destroy, cstep: step}
}

// cpBlocker is the reason a park ended without parking: the coordinator
// retries once it no longer holds. The zero value is None.
type cpBlocker uint8

const (
	cpBlockerNone cpBlocker = iota
	// cpBlockerMail: the parent's message for the child was undelivered.
	cpBlockerMail
	// cpBlockerWork: the worker was not idle at the barrier.
	cpBlockerWork
	// cpBlockerAdmission: admission deferred it: the gate, the intent, the
	// memory slot or a drain.
	cpBlockerAdmission
)

type cpBgKind uint8

const (
	cpBgNone cpBgKind = iota
	// cpBgStartup: the startup owner holds the worker until the brief is
	// observed.
	cpBgStartup
	// cpBgReplacement: a worker replacement; committed once its swap began.
	cpBgReplacement
)

type cpBg struct {
	kind      cpBgKind
	committed bool
}

// cpPhase is Option<Phase>; the zero value is None.
type cpPhase uint8

const (
	cpPhaseNone cpPhase = iota
	cpPhasePrepared
	cpPhaseAwaitingReadiness
)

func (p cpPhase) some() bool { return p != cpPhaseNone }

// ptr is the production form of the optional phase.
func (p cpPhase) ptr() *WorkerRestartMachinePhase {
	var phase WorkerRestartMachinePhase
	switch p {
	case cpPhaseNone:
		return nil
	case cpPhasePrepared:
		phase = WorkerRestartMachinePhasePrepared
	case cpPhaseAwaitingReadiness:
		phase = WorkerRestartMachinePhaseAwaitingReadiness
	}
	return &phase
}

// cpOptBool is Option<bool>; the zero value is None.
type cpOptBool uint8

const (
	cpOptNone cpOptBool = iota
	cpOptFalse
	cpOptTrue
)

func cpSomeBool(value bool) cpOptBool {
	if value {
		return cpOptTrue
	}
	return cpOptFalse
}

// cpOptOutcome is Option<ParkOutcome>; the zero value is None.
type cpOptOutcome uint8

func cpSomeOutcome(outcome ParkOutcome) cpOptOutcome { return cpOptOutcome(outcome) + 1 }

func (o cpOptOutcome) value() ParkOutcome { return ParkOutcome(o - 1) }

// Fault budgets and switches, one bit each.
const (
	cpCrash       uint16 = 1 << 0
	cpWorkerCrash uint16 = 1 << 1
	cpDrain       uint16 = 1 << 2
	cpSend        uint16 = 1 << 3
	cpMail        uint16 = 1 << 4
	cpMemory      uint16 = 1 << 5
	cpReplace     uint16 = 1 << 6
	cpForeground  uint16 = 1 << 7
	cpCloseFault  uint16 = 1 << 8
	cpRejectStale uint16 = 1 << 9
	cpWakeFail    uint16 = 1 << 10
	cpProbeFail   uint16 = 1 << 11
	cpReplyLost   uint16 = 1 << 13
)

// Ghost facts: set when an action does something a property forbids.
const (
	cpPreemptedOwner       uint32 = 1 << 0
	cpCancelledCommitted   uint32 = 1 << 1
	cpLostWork             uint32 = 1 << 2
	cpLostMemory           uint32 = 1 << 3
	cpOverwroteNewer       uint32 = 1 << 5
	cpStoppedAfterCancel   uint32 = 1 << 6
	cpWokeClosing          uint32 = 1 << 7
	cpDeferTouchedRegistry uint32 = 1 << 8
	cpTasksWithMail        uint32 = 1 << 9
	cpAdmittedDraining     uint32 = 1 << 10
	cpDuplicateWorker      uint32 = 1 << 11
	cpErrorBeforeStop      uint32 = 1 << 12
	cpWakeStoppedLive      uint32 = 1 << 13
	cpRejectionDropped     uint32 = 1 << 14
	cpWoke                 uint32 = 1 << 15
	cpBusyLeftRunning      uint32 = 1 << 16
	cpMailDroppedOnClose   uint32 = 1 << 17
	cpLostMailUncertainty  uint32 = 1 << 18
	cpWrongCloseSweep      uint32 = 1 << 19
)

type cpState struct {
	// Durable.
	rec    cpRec
	native bool
	intent cpPhase
	mail   cpMailState
	group  cpGroup
	// legacyIntent: the intent predates the wake protocol (a legacy row).
	legacyIntent bool
	// Physical.
	worker cpWorker
	ready  bool
	turn   bool
	queued bool
	// barrier: the worker holds an idle barrier for a lease. It ends with the
	// lease, a stop, or either side crashing.
	barrier bool
	brief   cpBrief
	// dirty: a background task wrote project memory after the last sync.
	dirty bool
	// Volatile: dropped by a daemon crash or replacement.
	up       bool
	lc       cpLc
	bg       cpBg
	closeReq bool
	// closeRegistered: a person's close registered by the action handler but
	// not yet queued for its lifecycle (true = destroy).
	closeRegistered cpOptBool
	// closeWait: a person's close queued behind the running lifecycle (true =
	// destroy).
	closeWait cpOptBool
	draining  bool
	inp       cpInp
	// rejecting: a startup rejection was decided and awaits its stop.
	rejecting bool
	// stopOutcome: how the failed-start stop ended, until the rejection
	// settles.
	stopOutcome cpOptOutcome
	// lateWrite: a park released its admission before its record write
	// (mutant only).
	lateWrite bool
	// wakePending: a caller's snapshot said the child needs a wake; the
	// lifecycle admission has not decided yet, and a close can register in
	// between.
	wakePending bool
	// startupPaused: the startup queue paused on an error
	// (fail_startup_queue): the drain does not observe the step again until
	// the daemon restarts.
	startupPaused bool
	// probeArmed: the next liveness probe fails, once. Spent by the probe
	// that reads it; a daemon restart drops it.
	probeArmed bool
	// retries: failed wakes of a mail delivery; the sender gives up after
	// two.
	retries uint8
	// coordSettled: the coordinator parked the child's last finished turn. It
	// judges again only after a new turn ends or the daemon restarts.
	coordSettled bool
	// parkBlock: why the coordinator's last park of this child ended without
	// parking it. It asks again once that reason no longer holds, as
	// RetryPark does.
	parkBlock cpBlocker
	// Bookkeeping.
	used  uint16
	ghost uint32
}

type cpActionKind uint8

const (
	// Environment.
	cpDaemonCrash cpActionKind = iota
	cpDaemonRestart
	cpWorkerCrashA
	cpWorkerReady
	cpStartTurn
	cpEndTurn
	cpBriefAccept
	cpBriefRefuse
	cpMemoryWrite
	cpMemorySync
	cpDrainStart
	cpHandoffComplete
	cpSendInput
	cpMailArrives
	cpPersonClose
	cpReplaceStart
	cpReplaceCommit
	cpReplaceFinish
	cpForegroundEnter
	cpProbeFails
	// Daemon.
	cpStartupDone
	cpLateParkWrite
	cpObserveAccepted
	cpStartupReject
	cpFailStart
	cpFailSettle
	cpParkRequest
	cpParkPrecheck
	cpParkBarrier
	cpParkStop
	cpParkWriteNative
	cpParkWriteParked
	cpParkRelease
	cpParkFails
	cpParkReply
	cpUnparkReply
	cpUnparkFails
	cpInputDeliver
	cpMailDeliver
	cpMailSubmit
	cpUnparkAdmit
	cpUnparkDecide
	cpUnparkAdmitLaunch
	cpUnparkCommit
	cpUnparkStart
	cpUnparkObserve
	cpWakeError
	cpWakeWorkdirMissing
	cpFinishRollback
	cpFinishCommit
	cpAbortUnpark
	cpCloseQueue
	cpCloseAdmit
	cpCloseRecord
	cpCloseResume
	cpCloseCommit
	cpCloseStop
	cpCloseSettle
	// Actor.
	cpActorRecover
	cpActorObserve
)

// cpAction carries the payload of PersonClose { destroy }, StartupReject {
// stale } and WakeError { probe_unknown, lost }: destroy and stale share
// flag.
type cpAction struct {
	kind         cpActionKind
	flag         bool
	probeUnknown bool
	lost         bool
}

type cpScenario int

const (
	// cpScenarioFinished: a finished, informed, idle child the coordinator
	// wants parked.
	cpScenarioFinished cpScenario = iota
	// cpScenarioStarting: a child still starting: its brief is not yet
	// accepted.
	cpScenarioStarting
	// cpScenarioParked: a parked child that input or mail wakes.
	cpScenarioParked
	// cpScenarioParkedLegacyIntent: a parked child with a legacy boot intent
	// row.
	cpScenarioParkedLegacyIntent
)

type cpChild struct {
	mutant   cpMutant
	scenario cpScenario
	faults   uint16
	// only: property names to keep (a mutant or known-defect run).
	only []string
	// witnesses: the witnesses (sometimes properties) this run must reach.
	witnesses []string
}

func cpNewChild(scenario cpScenario, faults uint16) *cpChild {
	return &cpChild{scenario: scenario, faults: faults}
}

func (c *cpChild) withMutant(mutant cpMutant) *cpChild {
	c.mutant = mutant
	return c
}

func (c *cpChild) witnessing(witnesses ...string) *cpChild {
	c.witnesses = witnesses
	return c
}

func (c *cpChild) withOnly(only ...string) *cpChild {
	c.only = only
	return c
}

func (c *cpChild) fault(s *cpState, bit uint16) bool {
	if c.mutant == cpMutantNoBackoff && bit == cpWorkerCrash {
		return c.faults&bit != 0
	}
	return c.faults&bit != 0 && s.used&bit == 0
}

// -- helpers over production decisions --------------------------------------

func (c *cpChild) life(s *cpState) ChildLife {
	// The registered close intent can precede the durable close.
	return ChildLifeOf(s.rec.st(), s.lc.kind == cpLcPark, s.closeReq)
}

func cpLeased(s *cpState) bool { return s.barrier }

func cpIdle(s *cpState) bool {
	return s.worker == cpWorkerAlive && s.ready && !s.turn && !s.queued && !s.barrier
}

func cpCanSubmit(s *cpState) bool {
	return s.worker == cpWorkerAlive && s.ready && !cpLeased(s)
}

// cpMailDisposition reads the durable snapshot only. The model covers a
// permanent child close and terminal (archived) errors.
func cpMailDisposition(rec cpRec) RecipientDisposition {
	state := rec.st()
	var durable *CloseKind
	if rec == cpRecClosing {
		durable = new(CloseKindClose)
	}
	return RecipientDispositionOf(&state, durable, nil, rec == cpRecError, true, false)
}

// A durable close settles attempted mail as uncertain. Unattempted mail
// waits for a sweep refusal or the final Stopped prune.
func (c *cpChild) settleMail(s *cpState, policy UnattemptedDisposition) {
	if s.mail == cpNoMail {
		return
	}
	row := s.mail.row()
	if c.mutant == cpMutantCloseForgetsRecordedAttempt && s.mail == cpRecordedMail && s.rec == cpRecClosing {
		row.AttemptID = nil
	}
	decision := SettleForRecipient(&row, cpMailDisposition(s.rec), policy, "closed")
	if s.mail.hasAttempt() {
		if c.mutant == cpMutantCloseFailsAttempt && s.mail == cpAttemptedMail {
			decision = RowDecisionFailed{Reason: "closed"}
		}
		// Keep the verdict before collapsing settled rows out of the outbox.
		if _, uncertain := decision.(RowDecisionUncertain); !uncertain {
			s.ghost |= cpLostMailUncertainty
		}
	}
	if _, unchanged := decision.(RowDecisionUnchanged); !unchanged {
		s.mail = cpNoMail
	}
}

// A close may register between the delivery's wake request and admission.
func (s *cpState) requestWake() {
	if s.lc.kind == cpLcNone && !s.draining && s.closeWait == cpOptNone {
		s.wakePending = true
	}
}

// deliverMail models one sweep of a parent's message. The registered close
// suppresses a wake, but only the durable snapshot decides recipient readiness.
func (c *cpChild) deliverMail(s *cpState) {
	d := DeliveryRecover("child", []DeliveryRow{{Key: "mail"}})
	step := func(event DeliveryEvent) DeliveryEffect {
		effects := DeliveryStep(&d, event)
		if len(effects) != 1 {
			panic("expected one mailbox delivery effect")
		}
		return effects[0]
	}
	persist := step(DeliveryEventSweep{AttemptID: "attempt"}).(DeliveryEffectPersistRow)
	closingParked := s.closeReq && s.rec == cpRecParked
	parked := c.life(s).WantsWake()
	if c.mutant == cpMutantMailIgnoresClose && closingParked {
		parked = true
	}
	observed := step(DeliveryEventRecipientObserved{Parked: parked, Unpark: true})
	if !isDeliveryEffect[DeliveryEffectProceed](observed) {
		if closingParked {
			s.ghost |= cpWrongCloseSweep
		}
		if isDeliveryEffect[DeliveryEffectUnpark](observed) {
			s.requestWake()
		}
		return
	}
	disposition := cpMailDisposition(s.rec)
	ready := step(DeliveryEventRecipientReady{State: s.rec.st(), Disposition: disposition, RefuseClosed: true})
	if closingParked && !isDeliveryEffect[DeliveryEffectHold](ready) {
		s.ghost |= cpWrongCloseSweep
	}
	if isDeliveryEffect[DeliveryEffectRefuse](ready) {
		c.settleMail(s, UnattemptedDispositionFail)
		return
	}
	if !isDeliveryEffect[DeliveryEffectProceed](ready) || !cpCanSubmit(s) {
		return
	}
	row := s.mail.row()
	if _, ok := ApplyRow(&row, persist.Event).(RowDecisionBeginAttempt); !ok {
		panic("pending mail must allow an attempt")
	}
	if !isDeliveryEffect[DeliveryEffectSubmit](step(DeliveryEventAttemptRecorded{})) {
		panic("recorded attempt must submit")
	}
	if s.mail == cpPendingMail {
		// BeginMailboxAttempt committed. A close can beat actor submission.
		s.mail = cpRecordedMail
		return
	}
	// Replacing a retry's attempt ID adds no evidence. Collapse it into
	// submission so a persistent fence cannot produce a retry cycle.
	s.submitMail()
}

// SubmitActorCommand checks the gate and recipient again at submission.
func (s *cpState) submitMail() {
	var active *CloseKind
	if s.closeReq {
		active = new(CloseKindClose)
	}
	fence := SubmissionFence(cpMailDisposition(s.rec), active, RelayCommandDeliverMailboxEvent{})
	if fence.Refuse || !s.rec.st().HasLiveWorker() || !cpCanSubmit(s) {
		s.mail = cpAttemptedMail
		return
	}
	s.mail = cpNoMail
	s.queued = true
}

// holdsAdmission: whether a lifecycle step holds daemon-handoff admission.
func (c *cpChild) holdsAdmission(lc cpLc) bool {
	switch lc.kind {
	case cpLcNone:
		return false
	case cpLcUnpark:
		// The lifecycle yields before staging and entering the foreground
		// gate. Launch holds through the start reply, then yields for readiness.
		switch lc.ustep {
		case cpUStepAdmitted, cpUStepDecided, cpUStepStarted:
			return c.mutant == cpMutantHoldsAdmissionAcrossWaits
		case cpUStepLaunching:
			return !(c.mutant == cpMutantYieldsDuringLaunch && lc.sent == cpSentYes)
		case cpUStepCommitHalf, cpUStepCommitted, cpUStepRolledBack:
			return true
		}
	case cpLcPark, cpLcClose:
		return true
	}
	panic("unclassified lifecycle")
}

func cpBoolPtr(value bool) *bool { return &value }

func (c *cpChild) admission(s *cpState) ParkAdmission {
	gateAdmits := s.bg.kind == cpBgNone || c.mutant == cpMutantParkPreemptsOwner
	draining := s.draining && c.mutant != cpMutantParkIgnoresDrain
	return ParkAdmissionOf(&ParkAdmissionInput{
		Owner: &OwnerFacts{
			IntentQueued:     s.closeWait != cpOptNone,
			LifecycleRunning: s.lc.kind != cpLcNone,
		},
		Worker: WorkerOwnerFacts{
			GateAdmits:     cpBoolPtr(gateAdmits),
			RestartIntent:  cpBoolPtr(s.intent.some() && c.mutant != cpMutantParkPreemptsOwner),
			MemorySlotFree: cpBoolPtr(true),
			Draining:       cpBoolPtr(draining),
		},
	})
}

func (c *cpChild) admits(s *cpState) bool {
	_, ok := c.admission(s).(ParkAdmissionAdmit)
	return ok
}

func (c *cpChild) livenessOf(s *cpState, probeFails bool) ChildParkLiveness {
	physical := ChildParkLivenessAlive
	if s.worker == cpWorkerDead {
		physical = ChildParkLivenessDead
	}
	reading := physical
	if probeFails {
		reading = ChildParkLivenessUnknown
	}
	if c.mutant == cpMutantUnknownAsDead && reading == ChildParkLivenessUnknown {
		return ChildParkLivenessDead
	}
	return reading
}

// closeAgainstActive: the registry admits a person's close against an active
// lifecycle.
func (c *cpChild) closeAgainstActive(destroy bool, lc cpLc) (ContendedAdmission, bool) {
	committed := c.startsCommitted(lc)
	request := LifecycleRequestSuspend
	if destroy {
		request = LifecycleRequestStopSubagent
	}
	decision := MoveMachineAdmit(AdmissionInput{
		Request:         request,
		Identical:       false,
		Person:          true,
		First:           true,
		ActiveAutomatic: true,
		ActiveCommitted: committed,
	})
	return decision, committed
}

// startsCommitted: whether the running lifecycle started committed: the
// production rule, LifecycleStartsCommitted, with the daemon's kind. The
// mutant leaves a Park out of it.
func (c *cpChild) startsCommitted(lc cpLc) bool {
	kind := CommitKindOther
	switch {
	case lc.kind == cpLcPark && c.mutant != cpMutantParkCancellable:
		kind = CommitKindPark
	case lc.kind == cpLcClose:
		kind = CommitKindSuspend
	}
	return LifecycleStartsCommitted(kind, false)
}

func cpReleaseWorld(n *cpState) {
	// Only the submit continuation is volatile.
	if n.mail == cpRecordedMail {
		n.mail = cpAttemptedMail
	}
	n.lc = cpLc{}
	// The connection drops with the daemon, and the worker releases its
	// barrier.
	n.barrier = false
	n.bg = cpBg{}
	n.closeReq = false
	n.closeRegistered = cpOptNone
	n.closeWait = cpOptNone
	n.draining = false
	// The startup drain of the next daemon observes the refusal again.
	n.rejecting = false
	n.stopOutcome = 0
	n.lateWrite = false
	n.probeArmed = false
	n.startupPaused = false
	n.wakePending = false
	n.coordSettled = false
	n.parkBlock = cpBlockerNone
}

// parkMayRetry: the coordinator's retry: asked again once the last refusal's
// reason is gone.
func (c *cpChild) parkMayRetry(s *cpState) bool {
	switch {
	case s.parkBlock == cpBlockerNone:
		return true
	case c.mutant == cpMutantParkNeverRetries:
		return false
	case s.parkBlock == cpBlockerMail:
		return s.mail == cpNoMail
	case s.parkBlock == cpBlockerWork:
		return cpIdle(s)
	case s.parkBlock == cpBlockerAdmission:
		return c.admits(s)
	}
	panic("unclassified blocker")
}

// foregroundEnters: a foreground lifecycle enters the recovery gate: it
// preempts background holders, including a worker replacement whose swap
// already committed (#1744 item 1).
func cpForegroundEnters(n *cpState, s *cpState) {
	switch s.bg.kind {
	case cpBgReplacement:
		if s.bg.committed {
			n.ghost |= cpCancelledCommitted
		} else {
			n.intent = cpPhaseNone
		}
	case cpBgStartup, cpBgNone:
	}
	n.bg = cpBg{}
}

func cpStopWorker(n *cpState, s *cpState) {
	if s.turn || s.queued {
		n.ghost |= cpLostWork
	}
	n.worker = cpWorkerDead
	n.ready = false
	n.turn = false
}

func (c *cpChild) InitStates() []cpState {
	s := cpState{
		rec:    cpRecRunning,
		group:  cpGroupAccepted,
		worker: cpWorkerAlive,
		ready:  true,
		brief:  cpBriefDone,
		up:     true,
	}
	switch c.scenario {
	case cpScenarioFinished:
	case cpScenarioStarting:
		s.group = cpGroupPending
		s.brief = cpBriefNotYet
		s.bg = cpBg{kind: cpBgStartup}
	case cpScenarioParked, cpScenarioParkedLegacyIntent:
		s.rec = cpRecParked
		s.native = true
		s.worker = cpWorkerDead
		s.ready = false
		if c.scenario == cpScenarioParkedLegacyIntent {
			s.intent = cpPhaseAwaitingReadiness
			s.legacyIntent = true
			// The legacy boot may or may not still be alive.
			alive := s
			alive.worker = cpWorkerAlive
			alive.ready = false
			return []cpState{s, alive}
		}
	}
	return []cpState{s}
}

func (c *cpChild) Actions(s cpState) []cpAction {
	var a []cpAction
	push := func(kind cpActionKind) { a = append(a, cpAction{kind: kind}) }
	// Physical environment: the worker keeps running when the daemon is
	// down.
	if c.fault(&s, cpWorkerCrash) && s.worker == cpWorkerAlive {
		push(cpWorkerCrashA)
	}
	if s.worker == cpWorkerAlive && !s.ready {
		push(cpWorkerReady)
	}
	if s.worker == cpWorkerAlive && s.ready && s.queued && !s.turn && !cpLeased(&s) {
		push(cpStartTurn)
	}
	if s.turn {
		push(cpEndTurn)
	}
	if s.worker == cpWorkerAlive && s.ready && s.brief == cpBriefNotYet && !cpLeased(&s) {
		push(cpBriefAccept)
		push(cpBriefRefuse)
	}
	if c.fault(&s, cpMemory) && s.worker == cpWorkerAlive && !s.dirty {
		push(cpMemoryWrite)
	}
	if !s.up {
		push(cpDaemonRestart)
		return a
	}
	if c.fault(&s, cpCrash) {
		push(cpDaemonCrash)
	}
	if s.dirty && s.worker == cpWorkerAlive && s.lc.kind == cpLcNone {
		push(cpMemorySync)
	}
	if c.fault(&s, cpDrain) && !s.draining {
		push(cpDrainStart)
	}
	if s.draining && !c.holdsAdmission(s.lc) {
		push(cpHandoffComplete)
	}
	if c.fault(&s, cpSend) && s.inp == cpInpNone {
		push(cpSendInput)
	}
	if c.fault(&s, cpMail) && s.mail == cpNoMail {
		push(cpMailArrives)
	}
	if c.fault(&s, cpCloseFault) &&
		s.closeWait == cpOptNone &&
		!s.closeReq &&
		(s.rec == cpRecRunning || s.rec == cpRecParked || s.rec == cpRecError) &&
		s.lc.kind != cpLcClose {
		a = append(a, cpAction{kind: cpPersonClose, flag: false})
		a = append(a, cpAction{kind: cpPersonClose, flag: true})
	}
	if c.fault(&s, cpReplace) &&
		s.lc.kind == cpLcNone &&
		s.bg.kind == cpBgNone &&
		s.rec == cpRecRunning &&
		s.worker == cpWorkerAlive &&
		!s.intent.some() &&
		cpIdle(&s) &&
		s.closeWait == cpOptNone {
		push(cpReplaceStart)
	}
	if s.bg == (cpBg{kind: cpBgReplacement, committed: false}) {
		push(cpReplaceCommit)
	}
	if s.bg == (cpBg{kind: cpBgReplacement, committed: true}) {
		push(cpReplaceFinish)
	}
	if c.fault(&s, cpForeground) && s.lc.kind == cpLcNone && s.bg.kind == cpBgReplacement {
		push(cpForegroundEnter)
	}
	if c.fault(&s, cpProbeFail) && s.lc.kind == cpLcUnpark &&
		(s.lc.ustep == cpUStepAdmitted || s.lc.ustep == cpUStepStarted) {
		push(cpProbeFails)
	}

	// Startup.
	if s.group == cpGroupPending && !s.rejecting && (s.brief == cpBriefAccepted || s.brief == cpBriefDone) {
		push(cpObserveAccepted)
	}
	if s.lateWrite {
		push(cpLateParkWrite)
	}
	if s.bg.kind == cpBgStartup && s.group != cpGroupPending {
		push(cpStartupDone)
	}
	// The startup drain observes the step. What it concludes (a refusal, a
	// stale rejection, a terminal record) is decided in NextState.
	if s.group == cpGroupPending && !s.rejecting && !s.startupPaused && s.lc.kind == cpLcNone {
		a = append(a, cpAction{kind: cpStartupReject, flag: false})
		if c.fault(&s, cpRejectStale) {
			a = append(a, cpAction{kind: cpStartupReject, flag: true})
		}
	}
	if s.rejecting && s.lc.kind == cpLcNone && s.closeWait == cpOptNone && s.stopOutcome == 0 {
		push(cpFailStart)
	}
	if s.rejecting && s.stopOutcome != 0 && s.lc.kind == cpLcNone {
		push(cpFailSettle)
	}

	// Park. The coordinator asks when it has not been refused, or the
	// refusal's reason is gone; admission itself decides in NextState.
	if s.lc.kind == cpLcNone &&
		s.rec == cpRecRunning &&
		s.brief == cpBriefDone &&
		s.group == cpGroupAccepted &&
		s.worker == cpWorkerAlive &&
		c.parkMayRetry(&s) &&
		!s.closeReq &&
		(!s.coordSettled || c.mutant == cpMutantReparksSettledTurn) {
		push(cpParkRequest)
	}
	if s.lc.kind == cpLcPark {
		if s.lc.sent != cpSentNo {
			// The reply reaches the caller, or it is lost.
			push(cpParkReply)
			if c.fault(&s, cpReplyLost) {
				push(cpParkFails)
			}
		} else {
			switch s.lc.pstep {
			case cpPStepAdmitted:
				push(cpParkPrecheck)
			case cpPStepPrechecked:
				push(cpParkBarrier)
			case cpPStepBarrier:
				push(cpParkStop)
			case cpPStepStopped:
				push(cpParkWriteNative)
			case cpPStepNativeWritten:
				push(cpParkWriteParked)
			case cpPStepParkedWritten:
				push(cpParkRelease)
			}
			if c.mutant == cpMutantParkedWriteAfterRelease && s.lc.pstep == cpPStepNativeWritten {
				push(cpParkRelease)
			}
		}
	}

	// Input and mail.
	if s.inp == cpInpWaiting {
		push(cpInputDeliver)
	}
	switch s.mail {
	case cpNoMail:
	case cpRecordedMail:
		push(cpMailSubmit)
	case cpPendingMail, cpAttemptedMail:
		push(cpMailDeliver)
	}
	if s.wakePending && s.lc.kind == cpLcNone {
		push(cpUnparkAdmit)
	}
	if s.lc.kind == cpLcUnpark {
		step, cancelled, sent := s.lc.ustep, s.lc.cancelled, s.lc.sent
		lost := c.fault(&s, cpReplyLost)
		if sent != cpSentNo {
			push(cpUnparkReply)
			if lost {
				switch step {
				// The commit's reply: a plain error, nothing to probe.
				case cpUStepLaunching:
					push(cpUnparkFails)
				// The start's and the activation's replies: the caller
				// takes its error path and probes the worker.
				case cpUStepAdmitted, cpUStepDecided, cpUStepCommitted, cpUStepStarted, cpUStepRolledBack, cpUStepCommitHalf:
					a = append(a, cpAction{kind: cpWakeError, probeUnknown: false, lost: true})
				}
			}
		}
		switch {
		case step == cpUStepAdmitted && sent == cpSentNo:
			push(cpUnparkDecide)
		case step == cpUStepDecided && sent == cpSentNo:
			// EndResumableWork waits for a drain without holding admission.
			if cancelled {
				push(cpAbortUnpark)
			} else if !s.draining || c.mutant == cpMutantLaunchIgnoresDrain {
				push(cpUnparkAdmitLaunch)
			}
		case step == cpUStepLaunching && sent == cpSentNo:
			// A close can still land after the cancel check, before BeginUnpark.
			push(cpUnparkCommit)
		case step == cpUStepCommitHalf:
			push(cpFinishCommit)
		case step == cpUStepCommitted && sent == cpSentNo:
			if cancelled {
				a = append(a, cpAction{kind: cpWakeError, probeUnknown: false, lost: false})
			} else {
				push(cpUnparkStart)
			}
		case step == cpUStepStarted && sent == cpSentNo:
			if s.worker == cpWorkerAlive && s.ready {
				push(cpUnparkObserve)
			}
			// A worker that died is noticed at once; other failures are
			// faults.
			if c.fault(&s, cpWakeFail) || cancelled || s.worker == cpWorkerDead {
				a = append(a, cpAction{kind: cpWakeError, probeUnknown: false, lost: false})
				push(cpWakeWorkdirMissing)
			}
			if c.mutant == cpMutantTimeoutStopsWorker && s.worker == cpWorkerAlive {
				a = append(a, cpAction{kind: cpWakeError, probeUnknown: true, lost: false})
			}
		case step == cpUStepRolledBack:
			push(cpFinishRollback)
		}
	}

	// Close.
	if s.lc.kind == cpLcNone && s.closeWait != cpOptNone {
		push(cpCloseAdmit)
	}
	// A parked child's close records its intent in one transaction, before it
	// waits for any lifecycle.
	if s.closeReq && (s.closeWait != cpOptNone || s.closeRegistered != cpOptNone) && s.rec == cpRecParked {
		push(cpCloseRecord)
	}
	if s.closeRegistered != cpOptNone {
		push(cpCloseQueue)
	}
	// A close the daemon accepted before it stopped resumes at startup.
	if s.lc.kind == cpLcNone && s.rec == cpRecClosing && s.closeWait == cpOptNone {
		push(cpCloseResume)
	}
	if s.lc.kind == cpLcClose {
		switch s.lc.cstep {
		case cpCStepAdmitted:
			push(cpCloseCommit)
		case cpCStepCommitted:
			push(cpCloseStop)
		case cpCStepStopped:
			push(cpCloseSettle)
		}
	}

	// Actor: recovery and observation of a worker nobody owns.
	if s.lc.kind == cpLcNone &&
		s.bg.kind == cpBgNone &&
		s.rec == cpRecRunning &&
		s.worker == cpWorkerDead &&
		!s.closeReq &&
		c.mutant != cpMutantNoActorRecovery {
		push(cpActorRecover)
	}
	if s.lc.kind == cpLcNone &&
		s.bg.kind == cpBgNone &&
		s.intent.some() &&
		s.worker == cpWorkerAlive &&
		s.ready &&
		s.rec == cpRecRunning {
		push(cpActorObserve)
	}
	return a
}

func (c *cpChild) NextState(s cpState, action cpAction) (cpState, bool) {
	n := s
	none := cpState{}
	switch action.kind {
	// ---- environment --------------------------------------------------
	case cpDaemonCrash:
		n.used |= cpCrash
		n.up = false
		cpReleaseWorld(&n)
		if s.inp == cpInpWaiting {
			n.inp = cpInpRefused
		}
	case cpDaemonRestart:
		n.up = true
	case cpWorkerCrashA:
		n.used |= cpWorkerCrash
		n.barrier = false
		n.worker = cpWorkerDead
		n.ready = false
		// An interrupted turn is a finished turn the coordinator judges.
		n.coordSettled = false
		n.turn = false
	case cpWorkerReady:
		n.ready = true
	case cpStartTurn:
		n.turn = true
		n.queued = false
	case cpEndTurn:
		n.turn = false
		n.coordSettled = false
		if s.brief == cpBriefAccepted {
			n.brief = cpBriefDone
		}
	case cpBriefAccept:
		n.brief = cpBriefAccepted
		n.turn = true
	case cpBriefRefuse:
		n.brief = cpBriefRefused
	case cpMemoryWrite:
		n.used |= cpMemory
		n.dirty = true
	case cpMemorySync:
		n.dirty = false
	case cpDrainStart:
		n.used |= cpDrain
		n.draining = true
	case cpHandoffComplete:
		cpReleaseWorld(&n)
	case cpSendInput:
		n.used |= cpSend
		if (s.rec == cpRecRunning || s.rec == cpRecParked) && !s.closeReq {
			n.inp = cpInpWaiting
		} else {
			n.inp = cpInpRefused
		}
	case cpMailArrives:
		n.used |= cpMail
		n.mail = cpPendingMail
	case cpPersonClose:
		destroy := action.flag
		n.used |= cpCloseFault
		// The action handler registers the close intent first; a parked
		// child's durable close follows in CloseRecord.
		n.closeReq = true
		switch s.lc.kind {
		case cpLcNone:
			n.closeRegistered = cpSomeBool(destroy)
		case cpLcPark, cpLcUnpark:
			decision, committed := c.closeAgainstActive(destroy, s.lc)
			var cancels bool
			switch decision {
			case ContendedAdmissionPreempt:
				cancels = PreemptionCancelsOwner(false, false, committed)
			case ContendedAdmissionCancelAutomaticAndWait:
				cancels = true
			default:
				cancels = false
			}
			if c.mutant == cpMutantCloseBypassesRegistry {
				// The close writes its intent at once, under the park.
				n.rec = cpRecClosing
				n.closeWait = cpSomeBool(destroy)
			} else {
				n.closeWait = cpSomeBool(destroy)
			}
			if cancels {
				n.lc.cancelled = true
			}
		case cpLcClose:
			return none, false
		}
	case cpReplaceStart:
		n.used |= cpReplace
		n.bg = cpBg{kind: cpBgReplacement, committed: false}
		n.intent = cpPhasePrepared
	case cpReplaceCommit:
		n.bg = cpBg{kind: cpBgReplacement, committed: true}
		n.intent = cpPhaseAwaitingReadiness
		// The swap restarts the worker.
		n.ready = false
	case cpReplaceFinish:
		n.bg = cpBg{}
	case cpForegroundEnter:
		n.used |= cpForeground
		cpForegroundEnters(&n, &s)
	case cpProbeFails:
		n.used |= cpProbeFail
		n.probeArmed = true

	// ---- startup ------------------------------------------------------
	case cpObserveAccepted:
		n.group = cpGroupAccepted
	case cpStartupReject:
		if action.flag {
			// The projection lagged the worker when it decided.
			if s.brief != cpBriefAccepted && s.brief != cpBriefDone {
				return none, false
			}
			n.used |= cpRejectStale
		} else {
			state := s.rec.st()
			// The drain reads the worker's refusal again; the stop is
			// retried once the worker is idle, unless a close is registered.
			if !StartupWorkerIsTerminal(&state) &&
				!(s.brief == cpBriefRefused && s.rec == cpRecRunning && !s.closeReq && cpIdle(&s)) {
				return none, false
			}
		}
		n.rejecting = true
	case cpStartupDone:
		n.bg = cpBg{}
	case cpLateParkWrite:
		if s.rec != cpRecRunning {
			n.ghost |= cpOverwroteNewer
		}
		n.rec = cpRecParked
		n.lateWrite = false
	case cpFailStart:
		decision := StartupRejectionOf(&StartupRejectionInput{Record: &RecordWithTarget{State: s.rec.st(), HasTarget: true}})
		if c.mutant == cpMutantRejectionSkipsStop {
			decision = StartupRejectionAlreadyStopped
		}
		switch decision {
		case StartupRejectionAlreadyStopped:
			n.stopOutcome = cpSomeOutcome(ParkOutcomeParked)
		case StartupRejectionStopWithCause:
			if c.mutant == cpMutantDeferFailureStop && !c.admits(&s) {
				// The deferred admission refuses it; the drain gives up.
				n.rejecting = false
				n.ghost |= cpRejectionDropped
				return n, true
			}
			cpForegroundEnters(&n, &s)
			n.lc = cpPark(true, cpPStepAdmitted, false, cpSentNo)
		}
	case cpFailSettle:
		if s.stopOutcome == 0 {
			panic("settling has an outcome")
		}
		settlement := StartupSettlementOf(s.stopOutcome.value())
		if c.mutant == cpMutantFailureOnBusy && settlement == StartupSettlementLeaveRunning {
			settlement = StartupSettlementPublishFailure
		}
		n.rejecting = false
		n.stopOutcome = 0
		switch settlement {
		case StartupSettlementPublishFailure:
			n.group = cpGroupFailed
		// The drain keeps observing the brief. An acceptance receipt settles
		// the step (ObserveAccepted); a refusal or a terminal record enters
		// the rejection again.
		case StartupSettlementLeaveRunning:
			if s.brief == cpBriefRefused {
				n.ghost |= cpBusyLeftRunning
				if c.mutant == cpMutantBusyAcceptsTheBrief {
					n.group = cpGroupAccepted
				}
			}
		case StartupSettlementConfirmStopped:
			stopped := StartupRejectionOf(&StartupRejectionInput{
				Record: &RecordWithTarget{State: s.rec.st(), HasTarget: true},
			}) == StartupRejectionAlreadyStopped
			if stopped {
				n.group = cpGroupFailed
			} else {
				// "child worker termination is still unconfirmed": the
				// drain's error pauses its queue.
				n.startupPaused = true
			}
		}

	// ---- park ---------------------------------------------------------
	case cpParkRequest:
		// The recovery gate, the intent, the memory slot and the handoff
		// decide whether the park starts; a refusal leaves the registry's
		// retained result and its Restart owner alone.
		if !c.admits(&s) {
			n.parkBlock = cpBlockerAdmission
			if c.mutant == cpMutantDeferDropsRetainedOwner {
				n.ghost |= cpDeferTouchedRegistry
			}
			return n, true
		}
		n.parkBlock = cpBlockerNone
		n.lc = cpPark(false, cpPStepAdmitted, false, cpSentNo)
		if s.bg.kind != cpBgNone {
			// Only reachable when the gate check is mutated away.
			n.ghost |= cpPreemptedOwner
			if s.bg == (cpBg{kind: cpBgReplacement, committed: true}) {
				n.ghost |= cpCancelledCommitted
			}
			n.bg = cpBg{}
		}
		if s.draining {
			n.ghost |= cpAdmittedDraining
		}
	case cpParkPrecheck:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		failure, cancelled := s.lc.failure, s.lc.cancelled
		mail := s.mail != cpNoMail && c.mutant != cpMutantParkIgnoresMail
		if decision := ParkPrecheck(s.closeReq, failure, mail); decision != nil {
			n.lc = cpLc{}
			n.parkBlock = cpBlockerNone
			if !failure && mail {
				n.parkBlock = cpBlockerMail
			}
			n.stopOutcome = 0
			if failure {
				outcome, _ := ParkDecisionOutcome(decision)
				n.stopOutcome = cpSomeOutcome(outcome)
			}
		} else {
			if s.mail != cpNoMail && !failure {
				n.ghost |= cpTasksWithMail
			}
			n.lc = cpPark(failure, cpPStepPrechecked, cancelled, cpSentNo)
		}
	// ReserveIdle: the worker takes the barrier (or refuses); the reply
	// follows in ParkReply, where the caller decides.
	case cpParkBarrier:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		failure, cancelled := s.lc.failure, s.lc.cancelled
		record := s.rec.st()
		decision := ParkDecisionOf(&ParkInput{Failure: failure, Record: &record, Barrier: BarrierOutcomeNotYet{}})
		switch decision.(type) {
		case ParkDecisionTakeBarrier:
			granted := cpIdle(&s)
			n.barrier = granted
			sent := cpSentRefused
			if granted {
				sent = cpSentYes
			}
			n.lc = cpPark(failure, cpPStepPrechecked, cancelled, sent)
		case ParkDecisionStopFailedWorker:
			n.worker = cpWorkerDead
			n.ready = false
			n.lc = cpLc{}
			n.stopOutcome = cpSomeOutcome(ParkOutcomeParked)
		default:
			n.lc = cpLc{}
			n.stopOutcome = 0
			if failure {
				outcome, ok := ParkDecisionOutcome(decision)
				if !ok {
					panic("a decision with an outcome")
				}
				n.stopOutcome = cpSomeOutcome(outcome)
			}
		}
	// The worker's stop, a store commit or the reservation's reply reaches
	// the caller.
	case cpParkReply:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		failure, step, cancelled, sent := s.lc.failure, s.lc.pstep, s.lc.cancelled, s.lc.sent
		var next cpPStep
		switch step {
		case cpPStepPrechecked:
			reached := sent == cpSentYes || c.mutant == cpMutantParkWithoutBarrier
			var barrier BarrierOutcome = BarrierOutcomeRefused{}
			if reached {
				barrier = BarrierOutcomeReached{QuotaDeclined: false}
			}
			record := s.rec.st()
			decision := ParkDecisionOf(&ParkInput{Failure: failure, Record: &record, Barrier: barrier})
			if _, stop := decision.(ParkDecisionStop); stop {
				if failure && c.mutant == cpMutantErrorBeforeStop {
					n.rec = cpRecError
					n.ghost |= cpErrorBeforeStop
				}
				next = cpPStepBarrier
			} else {
				n.barrier = false
				n.lc = cpLc{}
				n.parkBlock = cpBlockerNone
				if busy, ok := decision.(ParkDecisionBusy); ok && !failure && busy.Reason == BusyReasonWorkerBusy {
					n.parkBlock = cpBlockerWork
				}
				n.stopOutcome = 0
				if failure {
					outcome, ok := ParkDecisionOutcome(decision)
					if !ok {
						panic("a decision with an outcome")
					}
					n.stopOutcome = cpSomeOutcome(outcome)
				}
				return n, true
			}
		case cpPStepBarrier:
			next = cpPStepStopped
		case cpPStepStopped:
			next = cpPStepNativeWritten
		case cpPStepNativeWritten:
			next = cpPStepParkedWritten
		case cpPStepAdmitted, cpPStepParkedWritten:
			return none, false
		}
		n.lc = cpPark(failure, next, cancelled, cpSentNo)
	// The worker is stopped: it dies with its barrier.
	case cpParkStop:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		if s.dirty {
			n.ghost |= cpLostMemory
		}
		if s.lc.cancelled {
			n.ghost |= cpStoppedAfterCancel
		}
		cpStopWorker(&n, &s)
		n.barrier = false
		n.lc = cpPark(s.lc.failure, s.lc.pstep, s.lc.cancelled, cpSentYes)
	case cpParkWriteNative:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		n.native = true
		n.lc = cpPark(s.lc.failure, s.lc.pstep, s.lc.cancelled, cpSentYes)
	case cpParkWriteParked:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		failure := s.lc.failure
		// The write is from the clone taken when the park began, so it
		// overwrites whatever the record says now.
		if s.rec != cpRecRunning && !(failure && s.rec == cpRecError) {
			n.ghost |= cpOverwroteNewer
		}
		if failure {
			n.rec = cpRecError
		} else {
			n.rec = cpRecParked
		}
		n.coordSettled = true
		n.lc = cpPark(failure, s.lc.pstep, s.lc.cancelled, cpSentYes)
	// A lost reply: the request took effect, the caller gives up, and
	// dropping the lease releases the worker's barrier. The fault is charged
	// to its own budget, so the coordinator asks again at once.
	case cpParkFails:
		n.used |= cpReplyLost
		if s.lc.kind != cpLcPark {
			return none, false
		}
		n.barrier = false
		n.lc = cpLc{}
		n.stopOutcome = 0
		if s.lc.failure {
			n.stopOutcome = cpSomeOutcome(ParkOutcomeBusy)
		}
	case cpParkRelease:
		if s.lc.kind != cpLcPark {
			return none, false
		}
		n.barrier = false
		n.lc = cpLc{}
		n.stopOutcome = 0
		if s.lc.failure {
			n.stopOutcome = cpSomeOutcome(ParkOutcomeParked)
		}
		// The mutant released before the record write; that write lands
		// later under no owner.
		n.lateWrite = s.lc.pstep == cpPStepNativeWritten

	// ---- input and mail -----------------------------------------------
	case cpInputDeliver:
		switch {
		case s.rec == cpRecClosing || s.rec == cpRecStopped || s.rec == cpRecError || s.closeReq:
			n.inp = cpInpRefused
		case c.life(&s).WantsWake():
			n.requestWake()
		case cpCanSubmit(&s):
			n.inp = cpInpDelivered
			n.queued = true
		default:
			return none, false
		}
	case cpMailDeliver:
		if c.mutant == cpMutantCloseDropsMail && s.closeReq {
			n.mail = cpNoMail
		} else {
			c.deliverMail(&n)
		}
	case cpMailSubmit:
		n.submitMail()

	// ---- unpark -------------------------------------------------------
	case cpUnparkAdmit:
		n.wakePending = false
		if s.draining {
			// Handoff refuses the admission; the caller asks again.
			return n, true
		}
		closeVisible := s.closeReq && c.mutant != cpMutantAdmissionIgnoresRegisteredClose
		if UnparkAdmissionOf(&UnparkAdmissionInput{CloseRequested: closeVisible}) != UnparkAdmissionAdmit {
			// A refused wake does not settle the outbox. The next sweep
			// checks the durable recipient.
			if s.inp == cpInpWaiting {
				n.inp = cpInpRefused
			}
			return n, true
		}
		// A wake admitted while a close is registered would start a worker
		// the close is about to stop.
		if s.closeReq {
			n.ghost |= cpWokeClosing
		}
		n.lc = cpUnpark(cpUStepAdmitted, false, cpSentNo)
	case cpUnparkDecide:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		cancelled := s.lc.cancelled
		intent := s.intent.some()
		decision := UnparkDecisionOf(s.rec.st(), intent, nil)
		if _, probe := decision.(UnparkDecisionProbeLiveness); probe {
			// The probe reads the armed failure and spends it.
			liveness := c.livenessOf(&s, s.probeArmed)
			n.probeArmed = false
			decision = UnparkDecisionOf(s.rec.st(), intent, &liveness)
		}
		switch decision.(type) {
		case UnparkDecisionAlreadyRunning:
			n.lc = cpLc{}
		case UnparkDecisionRefuse, UnparkDecisionRefuseLiveBoot:
			n.lc = cpLc{}
			if s.inp == cpInpWaiting {
				n.inp = cpInpRefused
			} else if !s.closeReq {
				// Only count retries while the mailbox still wants a wake.
				// A concurrent close leaves settlement to the durable record.
				n.retries++
				if n.retries >= 2 {
					n.mail = cpNoMail
				}
			}
		case UnparkDecisionRetireDeadIntent:
			n.intent = cpPhaseNone
			n.lc = cpUnpark(cpUStepDecided, cancelled, cpSentNo)
		case UnparkDecisionBegin:
			n.lc = cpUnpark(cpUStepDecided, cancelled, cpSentNo)
		case UnparkDecisionProbeLiveness:
			return none, false
		default:
			panic("unclassified unpark decision")
		}
	case cpUnparkAdmitLaunch:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		if s.draining {
			n.ghost |= cpAdmittedDraining
		}
		n.lc = cpUnpark(cpUStepLaunching, s.lc.cancelled, cpSentNo)
	// BeginUnpark: the store commits, the reply follows.
	case cpUnparkCommit:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		cancelled := s.lc.cancelled
		guard := s.rec == cpRecParked || c.mutant == cpMutantUnparkIgnoresClose
		if !guard || s.intent.some() {
			// Another owner holds the intent, or the record moved on.
			n.lc = cpLc{}
			if s.inp == cpInpWaiting {
				n.inp = cpInpRefused
			}
		} else {
			if s.rec != cpRecParked {
				n.ghost |= cpWokeClosing
			}
			n.ghost |= cpWoke
			n.intent = cpPhasePrepared
			if c.mutant == cpMutantNonAtomicCommit {
				n.lc = cpUnpark(cpUStepCommitHalf, cancelled, cpSentNo)
			} else {
				n.rec = cpRecRunning
				n.lc = cpUnpark(cpUStepLaunching, cancelled, cpSentYes)
			}
		}
	// start_worker_durably: the worker is spawned, the reply follows.
	case cpUnparkStart:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		if s.worker == cpWorkerAlive {
			n.ghost |= cpDuplicateWorker
		}
		n.worker = cpWorkerAlive
		n.ready = false
		n.intent = cpPhaseAwaitingReadiness
		n.lc = cpUnpark(s.lc.ustep, s.lc.cancelled, cpSentYes)
	// Readiness observed: activate_worker_restart commits, the reply
	// follows.
	case cpUnparkObserve:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		effect := WorkerRestartMachineStep(true, true, false, s.intent.ptr(), "", nil)
		if effect != WorkerRestartMachineEffectActivateIntent {
			panic(fmt.Sprintf("restart step is %v, want ActivateIntent", effect))
		}
		n.intent = cpPhaseNone
		n.lc = cpUnpark(s.lc.ustep, s.lc.cancelled, cpSentYes)
	case cpUnparkReply:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		cancelled := s.lc.cancelled
		switch s.lc.ustep {
		case cpUStepLaunching:
			n.lc = cpUnpark(cpUStepCommitted, cancelled, cpSentNo)
		case cpUStepCommitted:
			n.lc = cpUnpark(cpUStepStarted, cancelled, cpSentNo)
		case cpUStepStarted:
			n.lc = cpLc{}
		case cpUStepAdmitted, cpUStepDecided, cpUStepRolledBack, cpUStepCommitHalf:
			return none, false
		}
	// The commit's reply was lost: a plain error. The record says Running and
	// an intent exists; the actor recovers the worker.
	case cpUnparkFails:
		n.used |= cpReplyLost
		n.lc = cpLc{}
		if s.inp == cpInpWaiting {
			n.inp = cpInpRefused
		}
	case cpWakeError:
		probeUnknown, lost := action.probeUnknown, action.lost
		if lost {
			n.used |= cpReplyLost
		} else if c.fault(&s, cpWakeFail) && !probeUnknown {
			n.used |= cpWakeFail
		}
		probe := probeUnknown || s.probeArmed
		n.probeArmed = false
		if c.mutant == cpMutantTimeoutStopsWorker && probeUnknown {
			// A timeout stops the worker it could not observe.
			n.ghost |= cpWakeStoppedLive
			cpStopWorker(&n, &s)
		}
		var liveness ChildParkLiveness
		if c.mutant == cpMutantTimeoutStopsWorker && probeUnknown {
			liveness = ChildParkLivenessDead
		} else {
			liveness = c.livenessOf(&n, probe)
		}
		switch ChildParkWakeFailureOf(liveness, false, false) {
		case ChildParkWakeFailureRollbackToParked:
			n.rec = cpRecParked
			if c.mutant == cpMutantNonAtomicRollback {
				n.lc = cpUnpark(cpUStepRolledBack, false, cpSentNo)
			} else {
				n.intent = cpPhaseNone
				n.lc = cpLc{}
			}
		case ChildParkWakeFailureLeaveForActor:
			n.lc = cpLc{}
		case ChildParkWakeFailureMarkError:
			return none, false
		}
		if s.inp == cpInpWaiting {
			n.inp = cpInpRefused
		}
	case cpWakeWorkdirMissing:
		if c.fault(&s, cpWakeFail) {
			n.used |= cpWakeFail
		}
		// The worker exited with the marker.
		n.worker = cpWorkerDead
		n.ready = false
		switch ChildParkWakeFailureOf(ChildParkLivenessDead, true, false) {
		case ChildParkWakeFailureMarkError:
			n.rec = cpRecError
			n.intent = cpPhaseNone
			n.lc = cpLc{}
		case ChildParkWakeFailureRollbackToParked, ChildParkWakeFailureLeaveForActor:
			return none, false
		}
		if s.inp == cpInpWaiting {
			n.inp = cpInpRefused
		}
	case cpFinishCommit:
		if s.lc.kind != cpLcUnpark {
			return none, false
		}
		n.rec = cpRecRunning
		n.lc = cpUnpark(cpUStepCommitted, s.lc.cancelled, cpSentNo)
	case cpFinishRollback:
		n.intent = cpPhaseNone
		n.lc = cpLc{}
	case cpAbortUnpark:
		n.lc = cpLc{}
		if s.inp == cpInpWaiting {
			n.inp = cpInpRefused
		}

	// ---- close --------------------------------------------------------
	case cpCloseRecord:
		n.rec = cpRecClosing
		c.settleMail(&n, UnattemptedDispositionKeep)
	case cpCloseQueue:
		n.closeWait = s.closeRegistered
		n.closeRegistered = cpOptNone
	case cpCloseAdmit:
		if s.closeWait == cpOptNone {
			panic("a queued close")
		}
		destroy := s.closeWait == cpOptTrue
		cpForegroundEnters(&n, &s)
		n.closeWait = cpOptNone
		n.closeReq = true
		n.lc = cpClose(destroy, cpCStepAdmitted)
	case cpCloseResume:
		cpForegroundEnters(&n, &s)
		n.closeReq = true
		n.lc = cpClose(false, cpCStepCommitted)
	case cpCloseCommit:
		if s.lc.kind != cpLcClose {
			return none, false
		}
		n.rec = cpRecClosing
		c.settleMail(&n, UnattemptedDispositionKeep)
		n.lc = cpClose(s.lc.destroy, cpCStepCommitted)
	case cpCloseStop:
		if s.lc.kind != cpLcClose {
			return none, false
		}
		n.worker = cpWorkerDead
		n.ready = false
		n.turn = false
		n.lc = cpClose(s.lc.destroy, cpCStepStopped)
	case cpCloseSettle:
		n.rec = cpRecStopped
		c.settleMail(&n, UnattemptedDispositionPrune)
		if c.mutant != cpMutantTeardownKeepsIntent {
			n.intent = cpPhaseNone
		}
		n.lc = cpLc{}

	// ---- actor --------------------------------------------------------
	case cpActorRecover:
		// A dead worker under a running record restarts. A boot intent on a
		// dead worker is retired first (proved dead).
		if WorkerRestartMachineRecoveryOf("dead", s.intent.some(), false) != WorkerRestartMachineRecoveryDead {
			return none, false
		}
		n.intent = cpPhaseNone
		n.worker = cpWorkerAlive
		n.ready = false
	case cpActorObserve:
		effect := WorkerRestartMachineStep(true, true, false, s.intent.ptr(), "", nil)
		switch effect {
		case WorkerRestartMachineEffectActivateIntent, WorkerRestartMachineEffectRetireIntent:
			n.intent = cpPhaseNone
		default:
			return none, false
		}
	default:
		panic("unclassified child action")
	}
	if s.mail != cpNoMail && n.mail == cpNoMail && n.closeReq && (n.rec == cpRecRunning || n.rec == cpRecParked) {
		n.ghost |= cpMailDroppedOnClose
	}
	if n == s {
		return none, false
	}
	return n, true
}

func (s cpState) Clone() cpState { return s }

func (s cpState) Key() string {
	b := make([]byte, 0, 512)
	b = append(b, "rec="...)
	b = strconv.AppendUint(b, uint64(s.rec), 10)
	b = append(b, '\n')
	b = append(b, "native="...)
	b = strconv.AppendBool(b, s.native)
	b = append(b, '\n')
	b = append(b, "intent="...)
	b = strconv.AppendUint(b, uint64(s.intent), 10)
	b = append(b, '\n')
	b = append(b, "mail="...)
	b = strconv.AppendUint(b, uint64(s.mail), 10)
	b = append(b, '\n')
	b = append(b, "group="...)
	b = strconv.AppendUint(b, uint64(s.group), 10)
	b = append(b, '\n')
	b = append(b, "legacyIntent="...)
	b = strconv.AppendBool(b, s.legacyIntent)
	b = append(b, '\n')
	b = append(b, "worker="...)
	b = strconv.AppendUint(b, uint64(s.worker), 10)
	b = append(b, '\n')
	b = append(b, "ready="...)
	b = strconv.AppendBool(b, s.ready)
	b = append(b, '\n')
	b = append(b, "turn="...)
	b = strconv.AppendBool(b, s.turn)
	b = append(b, '\n')
	b = append(b, "queued="...)
	b = strconv.AppendBool(b, s.queued)
	b = append(b, '\n')
	b = append(b, "barrier="...)
	b = strconv.AppendBool(b, s.barrier)
	b = append(b, '\n')
	b = append(b, "brief="...)
	b = strconv.AppendUint(b, uint64(s.brief), 10)
	b = append(b, '\n')
	b = append(b, "dirty="...)
	b = strconv.AppendBool(b, s.dirty)
	b = append(b, '\n')
	b = append(b, "up="...)
	b = strconv.AppendBool(b, s.up)
	b = append(b, '\n')
	b = append(b, "lc.kind="...)
	b = strconv.AppendUint(b, uint64(s.lc.kind), 10)
	b = append(b, '\n')
	b = append(b, "lc.failure="...)
	b = strconv.AppendBool(b, s.lc.failure)
	b = append(b, '\n')
	b = append(b, "lc.pstep="...)
	b = strconv.AppendUint(b, uint64(s.lc.pstep), 10)
	b = append(b, '\n')
	b = append(b, "lc.ustep="...)
	b = strconv.AppendUint(b, uint64(s.lc.ustep), 10)
	b = append(b, '\n')
	b = append(b, "lc.cstep="...)
	b = strconv.AppendUint(b, uint64(s.lc.cstep), 10)
	b = append(b, '\n')
	b = append(b, "lc.cancelled="...)
	b = strconv.AppendBool(b, s.lc.cancelled)
	b = append(b, '\n')
	b = append(b, "lc.sent="...)
	b = strconv.AppendUint(b, uint64(s.lc.sent), 10)
	b = append(b, '\n')
	b = append(b, "lc.destroy="...)
	b = strconv.AppendBool(b, s.lc.destroy)
	b = append(b, '\n')
	b = append(b, "bg.kind="...)
	b = strconv.AppendUint(b, uint64(s.bg.kind), 10)
	b = append(b, '\n')
	b = append(b, "bg.committed="...)
	b = strconv.AppendBool(b, s.bg.committed)
	b = append(b, '\n')
	b = append(b, "closeReq="...)
	b = strconv.AppendBool(b, s.closeReq)
	b = append(b, '\n')
	b = append(b, "closeRegistered="...)
	b = strconv.AppendUint(b, uint64(s.closeRegistered), 10)
	b = append(b, '\n')
	b = append(b, "closeWait="...)
	b = strconv.AppendUint(b, uint64(s.closeWait), 10)
	b = append(b, '\n')
	b = append(b, "draining="...)
	b = strconv.AppendBool(b, s.draining)
	b = append(b, '\n')
	b = append(b, "inp="...)
	b = strconv.AppendUint(b, uint64(s.inp), 10)
	b = append(b, '\n')
	b = append(b, "rejecting="...)
	b = strconv.AppendBool(b, s.rejecting)
	b = append(b, '\n')
	b = append(b, "stopOutcome="...)
	b = strconv.AppendUint(b, uint64(s.stopOutcome), 10)
	b = append(b, '\n')
	b = append(b, "lateWrite="...)
	b = strconv.AppendBool(b, s.lateWrite)
	b = append(b, '\n')
	b = append(b, "wakePending="...)
	b = strconv.AppendBool(b, s.wakePending)
	b = append(b, '\n')
	b = append(b, "startupPaused="...)
	b = strconv.AppendBool(b, s.startupPaused)
	b = append(b, '\n')
	b = append(b, "probeArmed="...)
	b = strconv.AppendBool(b, s.probeArmed)
	b = append(b, '\n')
	b = append(b, "retries="...)
	b = strconv.AppendUint(b, uint64(s.retries), 10)
	b = append(b, '\n')
	b = append(b, "coordSettled="...)
	b = strconv.AppendBool(b, s.coordSettled)
	b = append(b, '\n')
	b = append(b, "parkBlock="...)
	b = strconv.AppendUint(b, uint64(s.parkBlock), 10)
	b = append(b, '\n')
	b = append(b, "used="...)
	b = strconv.AppendUint(b, uint64(s.used), 10)
	b = append(b, '\n')
	b = append(b, "ghost="...)
	b = strconv.AppendUint(b, uint64(s.ghost), 10)
	b = append(b, '\n')
	return string(b)
}

type cpProperty struct {
	Name      string
	Condition func(cpState) bool
	reachable bool
}

func cpAlways(name string, condition func(cpState) bool) cpProperty {
	return cpProperty{name, condition, false}
}
func cpReachable(name string, condition func(cpState) bool) cpProperty {
	return cpProperty{name, condition, true}
}

func (c *cpChild) Name() string { return "child" }
func (c *cpChild) Moves(s cpState) iter.Seq2[string, cpState] {
	return func(yield func(string, cpState) bool) {
		for _, action := range c.Actions(s) {
			if next, ok := c.NextState(s, action); ok {
				name := fmt.Sprintf("action %d/%t/%t/%t", action.kind, action.flag, action.probeUnknown, action.lost)
				if !yield(name, next) {
					return
				}
			}
		}
	}
}
func (c *cpChild) system(cycle bool) *modelcheck.System[cpState] {
	sys := modelcheck.New(c.InitStates()...).Actor(c)
	for _, property := range cpProperties(c) {
		if c.only != nil {
			if !slices.Contains(c.only, property.Name) {
				continue
			}
		} else if property.reachable {
			if !slices.Contains(c.witnesses, property.Name) && !slices.Contains(cpFaultWitnesses, property.Name) {
				continue
			}
		} else if slices.Contains(cpKnownDefects, property.Name) {
			continue
		}
		if property.reachable {
			sys.Reachable(property.Name, property.Condition)
		} else {
			sys.Invariant(property.Name, func(s cpState) error {
				if !property.Condition(s) {
					return fmt.Errorf("%s failed", property.Name)
				}
				return nil
			})
		}
	}
	if cycle {
		sys.Acyclic("settles")
	}
	return sys
}

// cpFaultWitnesses: every base scenario must show that each fault kind
// fires, so a scenario cannot silently switch one off.
var cpFaultWitnesses = []string{
	"a_daemon_crash_fires",
	"a_worker_crash_fires",
	"a_lost_reply_fires",
}

// cpKnownDefects are properties the code violates today. Each has a
// known-defect test and is excluded from the base run.
var cpKnownDefects = []string{
	"committed_replacement_never_cancelled",
	"project_memory_synced_before_stop",
	"woken_child_is_parked_again",
	"started_child_never_fails_start",
	"a_close_does_not_strand_a_startup_rejection",
}

// cpStartupResolved: every rejection ends published, or with an accepted
// brief.
func cpStartupResolved(s cpState) bool {
	switch s.brief {
	case cpBriefRefused:
		return s.group == cpGroupFailed
	case cpBriefAccepted, cpBriefDone:
		return s.group != cpGroupPending
	case cpBriefNotYet:
		return true
	}
	panic("unclassified brief")
}

func cpProperties(m *cpChild) []cpProperty {
	// Check ordering witnesses on enabled edges without retaining history
	// in every state. The close here is the non-destroying variant.
	follow := func(s cpState, kinds ...cpActionKind) (cpState, bool) {
		for _, kind := range kinds {
			action := cpAction{kind: kind}
			if !slices.Contains(m.Actions(s), action) {
				return cpState{}, false
			}
			next, ok := m.NextState(s, action)
			if !ok {
				return cpState{}, false
			}
			s = next
		}
		return s, true
	}
	terminal := func(s cpState) bool {
		for _, action := range m.Actions(s) {
			if _, ok := m.NextState(s, action); ok {
				return false
			}
		}
		return true
	}
	finishedAndIdle := func(s cpState) bool {
		return s.rec == cpRecRunning && s.brief == cpBriefDone && s.group == cpGroupAccepted &&
			cpIdle(&s) && s.mail == cpNoMail && s.inp != cpInpWaiting
	}
	return []cpProperty{
		// S1 and its quiescent half.
		cpAlways("parked_has_no_live_worker", func(s cpState) bool {
			return !(s.rec == cpRecParked && s.worker == cpWorkerAlive) || s.legacyIntent
		}),
		cpAlways("quiescent_record_matches_worker", func(s cpState) bool {
			if !terminal(s) {
				return true
			}
			switch s.rec {
			case cpRecRunning:
				return s.worker == cpWorkerAlive || s.brief == cpBriefRefused
			case cpRecParked, cpRecStopped:
				return s.worker == cpWorkerDead || s.legacyIntent
			default:
				return true
			}
		}),
		// S2.
		cpAlways("accepted_work_never_lost", func(s cpState) bool { return s.ghost&cpLostWork == 0 }),
		cpAlways("tasks_not_stopped_while_mail_pending", func(s cpState) bool {
			return s.ghost&cpTasksWithMail == 0
		}),
		// S3, #1744 item 3: what is published, through any settlement path (a
		// stop, a busy outcome, or the already-stopped record).
		cpAlways("started_child_never_fails_start", func(s cpState) bool {
			return !(s.group == cpGroupFailed && (s.brief == cpBriefAccepted || s.brief == cpBriefDone))
		}),
		// S4.
		cpAlways("parked_or_stopped_has_no_intent", func(s cpState) bool {
			return !((s.rec == cpRecParked || s.rec == cpRecStopped) && s.intent.some()) || s.legacyIntent
		}),
		// S5.
		cpAlways("one_owner_of_the_worker", func(s cpState) bool {
			return s.ghost&(cpPreemptedOwner|cpDuplicateWorker) == 0 &&
				!(s.lc.kind != cpLcNone && s.bg.kind == cpBgReplacement)
		}),
		// #1744 item 1.
		cpAlways("committed_replacement_never_cancelled", func(s cpState) bool {
			return s.ghost&cpCancelledCommitted == 0
		}),
		// #1744 item 2.
		cpAlways("project_memory_synced_before_stop", func(s cpState) bool {
			return s.ghost&cpLostMemory == 0
		}),
		// S6, and liveness of input.
		cpAlways("input_resolved", func(s cpState) bool { return !terminal(s) || s.inp != cpInpWaiting }),
		cpAlways("mail_resolved", func(s cpState) bool { return s.mail == cpNoMail || !terminal(s) }),
		cpAlways("registered_close_does_not_settle_mail", func(s cpState) bool {
			return s.ghost&cpMailDroppedOnClose == 0
		}),
		cpAlways("closed_attempt_is_uncertain", func(s cpState) bool {
			return s.ghost&cpLostMailUncertainty == 0
		}),
		cpAlways("parked_close_proceeds_then_holds_mail", func(s cpState) bool {
			return s.ghost&cpWrongCloseSweep == 0
		}),
		// S7.
		cpAlways("admission_not_held_across_waits", func(s cpState) bool {
			waiting := s.lc.ustep == cpUStepAdmitted || s.lc.ustep == cpUStepDecided || s.lc.ustep == cpUStepStarted
			return s.lc.kind != cpLcUnpark || !waiting || !m.holdsAdmission(s.lc)
		}),
		cpAlways("wake_launch_holds_admission", func(s cpState) bool {
			launching := s.lc.ustep == cpUStepLaunching || s.lc.ustep == cpUStepCommitted
			return s.lc.kind != cpLcUnpark || !launching || m.holdsAdmission(s.lc)
		}),
		cpAlways("park_and_wake_defer_while_draining", func(s cpState) bool { return s.ghost&cpAdmittedDraining == 0 }),
		cpAlways("declined_park_leaves_the_registry", func(s cpState) bool {
			return s.ghost&cpDeferTouchedRegistry == 0
		}),
		// S8.
		cpAlways("closing_is_never_woken", func(s cpState) bool { return s.ghost&cpWokeClosing == 0 }),
		cpAlways("closed_child_has_no_worker", func(s cpState) bool {
			return !(s.rec == cpRecStopped && s.worker == cpWorkerAlive)
		}),
		// S11.
		cpAlways("parked_write_never_overwrites_newer", func(s cpState) bool {
			return s.ghost&cpOverwroteNewer == 0
		}),
		// Ignored Park cancel.
		cpAlways("accepted_cancel_is_honoured", func(s cpState) bool {
			return s.ghost&cpStoppedAfterCancel == 0
		}),
		// Startup.
		cpAlways("failure_recorded_after_stop", func(s cpState) bool {
			return s.ghost&cpErrorBeforeStop == 0
		}),
		cpAlways("failed_start_has_a_stopped_worker", func(s cpState) bool {
			return !(s.group == cpGroupFailed && s.worker == cpWorkerAlive)
		}),
		cpAlways("startup_settled", func(s cpState) bool {
			// Every rejection ends published, or with an accepted brief. A
			// registered close is the separate known defect below.
			return !terminal(s) || s.closeReq || cpStartupResolved(s)
		}),
		// A close that registers while a failed-start stop runs makes the stop
		// find the child "not running"; its unconfirmed termination pauses the
		// startup queue, and the rejection stays unpublished after the close.
		cpAlways("a_close_does_not_strand_a_startup_rejection", func(s cpState) bool {
			return !terminal(s) || !s.closeReq || cpStartupResolved(s)
		}),
		// Liveness.
		cpAlways("intent_settled", func(s cpState) bool {
			return !terminal(s) || !s.intent.some() || s.legacyIntent
		}),
		cpAlways("finished_child_is_parked", func(s cpState) bool {
			return !terminal(s) || !(finishedAndIdle(s) && s.ghost&cpWoke == 0) || s.closeReq
		}),
		// A woken child whose input never arrives stays running: the
		// coordinator settled its turn before the park and judges again only
		// after a new turn ends or the daemon restarts.
		cpAlways("woken_child_is_parked_again", func(s cpState) bool {
			return !terminal(s) || !(finishedAndIdle(s) && s.ghost&cpWoke != 0) || s.closeReq
		}),
		cpAlways("wake_never_stops_a_live_worker", func(s cpState) bool {
			return s.ghost&cpWakeStoppedLive == 0
		}),
		cpAlways("rejection_never_dropped", func(s cpState) bool {
			return s.ghost&cpRejectionDropped == 0
		}),
		// Witnesses: the model reaches the interesting endings.
		cpReachable("handoff_during_foreground_wait", func(s cpState) bool {
			return s.lc.kind == cpLcUnpark && s.lc.ustep == cpUStepAdmitted && s.draining &&
				slices.Contains(m.Actions(s), cpAction{kind: cpHandoffComplete})
		}),
		cpReachable("handoff_during_wake_preparation", func(s cpState) bool {
			return s.lc.kind == cpLcUnpark && s.lc.ustep == cpUStepDecided && s.draining &&
				slices.Contains(m.Actions(s), cpAction{kind: cpHandoffComplete})
		}),
		cpReachable("running_close_reaches_mail_submission", func(s cpState) bool {
			if !s.closeReq || s.rec != cpRecRunning || s.mail != cpPendingMail || s.queued {
				return false
			}
			fenced, ok := follow(s, cpMailDeliver, cpMailSubmit)
			return ok && fenced.mail == cpAttemptedMail && !fenced.queued
		}),
		cpReachable("close_fences_recorded_mail", func(s cpState) bool {
			if s.closeReq || s.rec != cpRecRunning || s.mail != cpRecordedMail || s.queued || !cpCanSubmit(&s) {
				return false
			}
			fenced, ok := follow(s, cpPersonClose, cpMailSubmit)
			return ok && fenced.mail == cpAttemptedMail && !fenced.queued
		}),
		cpReachable("mail_submitted_before_close", func(s cpState) bool {
			if s.rec != cpRecRunning || s.mail != cpRecordedMail || s.queued {
				return false
			}
			closed, ok := follow(s, cpMailSubmit, cpPersonClose)
			return ok && closed.queued && closed.mail == cpNoMail
		}),
		cpReachable("parked_close_holds_mail_until_cleanup", func(s cpState) bool {
			if s.rec != cpRecParked || s.mail != cpPendingMail || s.closeRegistered == cpOptNone || s.wakePending {
				return false
			}
			// A sweep that misses Proceed or Hold records a violation.
			sweep := cpAction{kind: cpMailDeliver}
			_, changed := m.NextState(s, sweep)
			return !changed && s.ghost&cpWrongCloseSweep == 0 && slices.Contains(m.Actions(s), sweep)
		}),
		cpReachable("a_daemon_crash_fires", func(s cpState) bool { return s.used&cpCrash != 0 }),
		cpReachable("a_worker_crash_fires", func(s cpState) bool { return s.used&cpWorkerCrash != 0 }),
		cpReachable("a_lost_reply_fires", func(s cpState) bool { return s.used&cpReplyLost != 0 }),
		cpReachable("a_failed_probe_is_retried_and_retires_the_intent", func(s cpState) bool {
			return s.legacyIntent && !s.intent.some() && s.used&cpProbeFail != 0
		}),
		cpReachable("a_busy_rejection_is_published_once_the_worker_is_idle", func(s cpState) bool {
			return s.group == cpGroupFailed && s.ghost&cpBusyLeftRunning != 0
		}),
		cpReachable("a_child_gets_parked", func(s cpState) bool { return s.rec == cpRecParked && s.native }),
		cpReachable("a_parked_child_is_woken", func(s cpState) bool {
			return s.rec == cpRecRunning && s.worker == cpWorkerAlive && s.inp == cpInpDelivered
		}),
		cpReachable("a_wake_rolls_back", func(s cpState) bool {
			return s.rec == cpRecParked && s.used&cpWakeFail != 0
		}),
	}
}

// cpEnvironment is the fault environment every base scenario carries: a
// daemon crash, a worker crash and a lost reply on a request that crosses a
// process boundary.
const cpEnvironment = cpCrash | cpWorkerCrash | cpReplyLost

// cpCheckBase runs a base model: acyclic, every property holds, every witness reached.
func cpCheckBase(t *testing.T, name string, model *cpChild) {
	t.Helper()
	if model.faults&cpEnvironment != cpEnvironment {
		t.Fatalf("%s must allow every fault of the environment", name)
	}
	start := time.Now()
	res := model.system(true).Check(t, modelcheck.Options{MaxStates: 10000000})
	if res.Truncated {
		t.Errorf("%s: exploration truncated", name)
	}
	for _, witness := range append(slices.Clone(cpFaultWitnesses), model.witnesses...) {
		if _, ok := res.Witness(witness); !ok {
			t.Errorf("%s: missing witness %s", name, witness)
		}
	}
	t.Logf("%s: %d states, %d edges, %v", name, res.States, res.Edges, time.Since(start))
}

func cpFinds(t *testing.T, name string, model *cpChild, property string) {
	t.Helper()
	res := model.system(false).Explore(modelcheck.Options{MaxStates: 10000000, StopOnProperty: property})
	violation, found := res.Violation(property)
	if !found {
		t.Fatalf("%s: missing violation %s (truncated=%v)", name, property, res.Truncated)
	}
	t.Logf("%s breaks %s: %s", name, property, modelcheck.FormatViolation(violation))
}

func cpLoops(t *testing.T, name string, model *cpChild) {
	t.Helper()
	// Only the cycle matters; unrelated invariants and reachability do not.
	model.only = []string{}
	res := model.system(true).Explore(modelcheck.Options{MaxStates: 10000000})
	if res.Truncated {
		t.Fatalf("%s: exploration truncated", name)
	}
	violation, found := res.Violation("settles")
	if !found {
		t.Fatalf("%s should loop forever", name)
	}
	t.Logf("%s: %s", name, modelcheck.FormatViolation(violation))
}

// -- base properties --------------------------------------------------------

func TestFinishedChildSurvivesDaemonCrashAndHandoff(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "finished/crash+drain",
		cpNewChild(cpScenarioFinished, cpEnvironment|cpDrain|cpSend|cpMail).
			witnessing("a_child_gets_parked", "a_parked_child_is_woken",
				"handoff_during_foreground_wait", "handoff_during_wake_preparation"))
}

func TestFinishedChildSurvivesWorkerCrashAndReplacement(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "finished/worker+replace",
		cpNewChild(cpScenarioFinished, cpEnvironment|cpReplace|cpForeground|cpSend|cpMail).
			witnessing("a_child_gets_parked", "a_parked_child_is_woken"))
}

func TestFinishedChildSurvivesACloseAtAnyStep(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "finished/close",
		cpNewChild(cpScenarioFinished, cpEnvironment|cpCloseFault|cpSend|cpMail).
			witnessing("a_child_gets_parked", "running_close_reaches_mail_submission",
				"close_fences_recorded_mail", "mail_submitted_before_close"))
}

func TestParkedChildWakesOrRollsBackUnderFaults(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "parked/wake",
		cpNewChild(cpScenarioParked, cpEnvironment|cpSend|cpMail|cpWakeFail|cpProbeFail).
			witnessing("a_parked_child_is_woken", "a_wake_rolls_back"))
}

func TestParkedChildCloseRacesAWake(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "parked/close",
		cpNewChild(cpScenarioParked, cpEnvironment|cpSend|cpMail|cpCloseFault).
			witnessing("a_parked_child_is_woken", "parked_close_holds_mail_until_cleanup"))
}

func TestLegacyBootIntentIsRetiredOnlyWhenTheWorkerIsDead(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "parked/legacy-intent",
		cpNewChild(cpScenarioParkedLegacyIntent, cpEnvironment|cpSend|cpMail|cpProbeFail).
			witnessing("a_failed_probe_is_retried_and_retires_the_intent"))
}

func TestRejectedStartupStopsTheWorkerAndFailsTheGroup(t *testing.T) {
	t.Parallel()
	cpCheckBase(t, "starting/rejection",
		cpNewChild(cpScenarioStarting, cpEnvironment|cpRejectStale|cpCloseFault|cpMail).
			witnessing("a_busy_rejection_is_published_once_the_worker_is_idle"))
}

// cpSkipUnlessIgnored: Rust's #[ignore = "deeper budgets: run with
// --ignored"]. These run when MJ_RUN_IGNORED_TESTS=1 asks for it, as
// `cargo test -- --ignored` does.
func cpSkipUnlessIgnored(t *testing.T) {
	t.Helper()
	if os.Getenv("MJ_RUN_IGNORED_TESTS") != "1" {
		t.Skip("deeper budgets: run with MJ_RUN_IGNORED_TESTS=1, as Rust's --ignored")
	}
}

// Wider fault sets: slow, so they run on request.
func TestDeeperFinishedChild(t *testing.T) {
	t.Parallel()
	cpSkipUnlessIgnored(t)
	cpCheckBase(t, "deeper/finished",
		cpNewChild(cpScenarioFinished, cpEnvironment|cpDrain|cpMail|cpSend|cpCloseFault))
}

func TestDeeperParkedChild(t *testing.T) {
	t.Parallel()
	cpSkipUnlessIgnored(t)
	cpCheckBase(t, "deeper/parked",
		cpNewChild(cpScenarioParked, cpEnvironment|cpDrain|cpMail|cpSend|cpCloseFault|cpWakeFail))
	cpCheckBase(t, "deeper/legacy",
		cpNewChild(cpScenarioParkedLegacyIntent, cpEnvironment|cpMail|cpSend|cpCloseFault|cpWakeFail|cpProbeFail))
}

func TestDeeperStartingChild(t *testing.T) {
	t.Parallel()
	cpSkipUnlessIgnored(t)
	cpCheckBase(t, "deeper/starting",
		cpNewChild(cpScenarioStarting, cpEnvironment|cpDrain|cpCloseFault|cpRejectStale|cpMail))
}

// -- mutants: one removed rule each, a past defect reintroduced -------------

// cpMutantProperties is the property each mutant test below breaks.
var cpMutantProperties = []string{
	"one_owner_of_the_worker",
	"rejection_never_dropped",
	"park_and_wake_defer_while_draining",
	"declined_park_leaves_the_registry",
	"parked_has_no_live_worker",
	"one_owner_of_the_worker",
	"parked_or_stopped_has_no_intent",
	"parked_or_stopped_has_no_intent",
	"wake_never_stops_a_live_worker",
	"parked_write_never_overwrites_newer",
	"parked_write_never_overwrites_newer",
	"tasks_not_stopped_while_mail_pending",
	"failed_start_has_a_stopped_worker",
	"failure_recorded_after_stop",
	"failed_start_has_a_stopped_worker",
	"closing_is_never_woken",
	"quiescent_record_matches_worker",
	"accepted_cancel_is_honoured",
	"startup_settled",
	"accepted_work_never_lost",
	"intent_settled",
	"input_resolved",
	"mail_resolved",
	"finished_child_is_parked",
	"closing_is_never_woken",
	"parked_or_stopped_has_no_intent",
	"admission_not_held_across_waits",
	"wake_launch_holds_admission",
	"registered_close_does_not_settle_mail",
	"closed_attempt_is_uncertain",
	"parked_close_proceeds_then_holds_mail",
}

func cpMutantTest(t *testing.T, mutant cpMutant, scenario cpScenario, faults uint16, property string) {
	t.Helper()
	cpFinds(t, t.Name(), cpNewChild(scenario, faults).withMutant(mutant).withOnly(property), property)
}

// 6d36ecf2c
func TestHousekeepingParkPreemptsWorkerOwnerMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkPreemptsOwner, cpScenarioFinished, cpReplace, "one_owner_of_the_worker")
}

// 594ffba6f
func TestDeferredAdmissionGuardsTheFailedStartStopMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantDeferFailureStop, cpScenarioStarting, 0, "rejection_never_dropped")
}

// a69665ce7
func TestParkAdmittedWhileHandoffDrainsMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkIgnoresDrain, cpScenarioFinished, cpDrain, "park_and_wake_defer_while_draining")
}

// 4ab96beb2
func TestDeclinedParkSupersedesRetainedOwnerMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantDeferDropsRetainedOwner, cpScenarioFinished, cpReplace, "declined_park_leaves_the_registry")
}

// d18c13c80, 427171943
func TestUnknownLivenessReadsAsDeadInAFailedWakeMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantUnknownAsDead, cpScenarioParked, cpSend|cpProbeFail|cpWakeFail, "parked_has_no_live_worker")
}

func TestUnknownLivenessRetiresALiveBootIntentMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantUnknownAsDead, cpScenarioParkedLegacyIntent, cpSend|cpProbeFail, "one_owner_of_the_worker")
}

// d18c13c80
func TestFailedWakeRollbackNotAtomicWithTheIntentMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantNonAtomicRollback, cpScenarioParked, cpSend|cpWakeFail|cpWorkerCrash, "parked_or_stopped_has_no_intent")
}

// 5f246a135
func TestRunningAndBootIntentPublishedSeparatelyMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantNonAtomicCommit, cpScenarioParked, cpSend, "parked_or_stopped_has_no_intent")
}

func TestObservationTimeoutStopsALiveWorkerMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantTimeoutStopsWorker, cpScenarioParked, cpSend, "wake_never_stops_a_live_worker")
}

// 85b7869b5
func TestOwnerWritesParkedAfterReleasingAdmissionMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkedWriteAfterRelease, cpScenarioFinished, cpCloseFault, "parked_write_never_overwrites_newer")
}

func TestCloseWritesUnderARunningParkMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantCloseBypassesRegistry, cpScenarioFinished, cpCloseFault, "parked_write_never_overwrites_newer")
}

func TestParkIgnoresTheParentsUndeliveredMailMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkIgnoresMail, cpScenarioFinished, cpMail, "tasks_not_stopped_while_mail_pending")
}

// 88c36a368 and follow-ups through f952ffd12
func TestFailurePublishedWhenTheStopFoundTheWorkerBusyMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantFailureOnBusy, cpScenarioStarting, cpRejectStale, "failed_start_has_a_stopped_worker")
}

func TestErrorRecordedBeforeTheStopIsConfirmedMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantErrorBeforeStop, cpScenarioStarting, 0, "failure_recorded_after_stop")
}

// ba6c34276
func TestRefusedFirstPromptLeavesALiveIdleChildMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantRejectionSkipsStop, cpScenarioStarting, 0, "failed_start_has_a_stopped_worker")
}

// The wake commit's `WHERE state='parked'` guard.
func TestWakeCommitOverwritesAClosingRecordMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantUnparkIgnoresClose, cpScenarioParked, cpSend|cpCloseFault, "closing_is_never_woken")
}

// 406d3add2, 70bf11c36: a park that stopped the worker but never recorded
// Parked leaves a stopped worker under a running record.
func TestStoppedWorkerUnderARunningRecordIsNeverRecoveredMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantNoActorRecovery, cpScenarioFinished, cpReplyLost, "quiescent_record_matches_worker")
}

// A park is short and never cancellable; its control must not accept a cancel.
func TestParkControlAcceptsACancelItIgnoresMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkCancellable, cpScenarioFinished, cpCloseFault, "accepted_cancel_is_honoured")
}

// A busy rejection of a refused brief must resolve: published once the worker
// is idle, never marked accepted.
func TestBusyRejectionMarksARefusedBriefAcceptedMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantBusyAcceptsTheBrief, cpScenarioStarting, cpMail, "startup_settled")
}

// A park that stops a worker without the idle barrier's verdict loses work.
func TestParkStopsAWorkerTheBarrierRefusedMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkWithoutBarrier, cpScenarioFinished, cpSend|cpMail, "accepted_work_never_lost")
}

// A worker that dies under a running record and is never recovered leaves its
// boot intent, its input and its mail unresolved.
func TestDeadWorkerIsNeverRecoveredLeavesTheIntentMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantNoActorRecovery, cpScenarioFinished, cpReplace|cpWorkerCrash, "intent_settled")
}

func TestDeadWorkerIsNeverRecoveredLeavesTheInputMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantNoActorRecovery, cpScenarioFinished, cpSend|cpWorkerCrash, "input_resolved")
}

func TestDeadWorkerIsNeverRecoveredLeavesTheMailMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantNoActorRecovery, cpScenarioFinished, cpMail|cpWorkerCrash, "mail_resolved")
}

// RetryPark: a refused park is asked again once its reason is gone.
func TestCoordinatorNeverRetriesARefusedParkMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantParkNeverRetries, cpScenarioFinished, cpMail, "finished_child_is_parked")
}

// A close can register between the caller's snapshot and the wake's lifecycle
// admission; the admission, under the owner lock, must refuse it.
func TestWakeAdmittedAfterACloseRegisteredInTheGapMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantAdmissionIgnoresRegisteredClose, cpScenarioParked, cpMail|cpCloseFault, "closing_is_never_woken")
}

// 64701b233
func TestTeardownLeavesTheBootIntentMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantTeardownKeepsIntent, cpScenarioFinished, cpReplace|cpCloseFault, "parked_or_stopped_has_no_intent")
}

func TestHoldingAdmissionAcrossWakeWaitsMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantHoldsAdmissionAcrossWaits, cpScenarioParked, cpSend, "admission_not_held_across_waits")
}

func TestHandoffBeforeWakeCommitReplyMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantYieldsDuringLaunch, cpScenarioParked, cpSend, "wake_launch_holds_admission")
}

func TestWakeLaunchWhileHandoffDrainsMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantLaunchIgnoresDrain, cpScenarioParked, cpSend|cpDrain, "park_and_wake_defer_while_draining")
}

func TestRegisteredCloseDropsPendingMailMutant(t *testing.T) {
	t.Parallel()
	for _, scenario := range []cpScenario{cpScenarioFinished, cpScenarioParked} {
		cpMutantTest(t, cpMutantCloseDropsMail, scenario, cpMail|cpCloseFault, "registered_close_does_not_settle_mail")
	}
}

func TestCloseFailsFencedMailAttemptMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantCloseFailsAttempt, cpScenarioFinished, cpMail|cpCloseFault, "closed_attempt_is_uncertain")
}

func TestCloseForgetsRecordedMailBeforeSubmissionMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantCloseForgetsRecordedAttempt, cpScenarioFinished, cpMail|cpCloseFault, "closed_attempt_is_uncertain")
}

func TestMailboxWakesParkedChildAfterCloseMutant(t *testing.T) {
	t.Parallel()
	cpMutantTest(t, cpMutantMailIgnoresClose, cpScenarioParked, cpMail|cpCloseFault, "parked_close_proceeds_then_holds_mail")
}

// 6a662bf71 and 1319afce6 show up as loops: a recurring action without a
// budget or a state change.
func TestAcceptedWakeRestartedWithoutBackoffMutant(t *testing.T) {
	t.Parallel()
	cpLoops(t, "accepted_wake_restarted_without_backoff_mutant",
		cpNewChild(cpScenarioFinished, cpWorkerCrash).withMutant(cpMutantNoBackoff))
}

func TestCoordinatorReparksATurnItSettledMutant(t *testing.T) {
	t.Parallel()
	cpLoops(t, "coordinator_reparks_a_turn_it_settled_mutant",
		cpNewChild(cpScenarioFinished, cpSend).withMutant(cpMutantReparksSettledTurn))
}

// -- known defects: the code violates these today ---------------------------

// #1744 item 1: a foreground lifecycle cancels a committed worker
// replacement.
func TestKnownDefectForegroundCancelsACommittedWorkerReplacement(t *testing.T) {
	t.Parallel()
	cpFinds(t, "1744-1",
		cpNewChild(cpScenarioFinished, cpReplace|cpForeground).withOnly("committed_replacement_never_cancelled"),
		"committed_replacement_never_cancelled")
}

// #1744 item 2: a background task writes project memory after the last sync
// and before the park stops the worker.
func TestKnownDefectProjectMemoryWrittenAfterTheLastSync(t *testing.T) {
	t.Parallel()
	cpFinds(t, "1744-2",
		cpNewChild(cpScenarioFinished, cpMemory).withOnly("project_memory_synced_before_stop"),
		"project_memory_synced_before_stop")
}

// #1807. Found by the model: a wake that fails after it was accepted can
// leave the child running and idle, and nothing parks it again.
func TestKnownDefectAWokenChildWhoseInputNeverArrivesIsNeverParkedAgain(t *testing.T) {
	t.Parallel()
	cpFinds(t, "woken-never-reparked",
		cpNewChild(cpScenarioParked, cpSend|cpWakeFail).withOnly("woken_child_is_parked_again"),
		"woken_child_is_parked_again")
}

// cpNoMutant lists the properties no mutant can break through a production
// decision, with the reason.
var cpNoMutant = [][2]string{{
	"closed_child_has_no_worker",
	"the close's worker stop is a physical effect with no production decision to remove",
}}

func TestEveryPropertyHasAMutantAKnownDefectOrAReason(t *testing.T) {
	t.Parallel()
	for _, property := range cpProperties(cpNewChild(cpScenarioFinished, 0)) {
		if property.reachable {
			continue
		}
		name := property.Name
		listed := slices.ContainsFunc(cpNoMutant, func(entry [2]string) bool { return entry[0] == name })
		if !slices.Contains(cpMutantProperties, name) && !slices.Contains(cpKnownDefects, name) && !listed {
			t.Errorf("property %s has no mutant, known defect or listed reason", name)
		}
	}
}

// #1744 item 3: a startup rejection decided on a lagging projection
// publishes a child whose brief the worker accepted and finished as a failed
// start. The stop is not what fails the child: the stale rejection reaches a
// settlement path, and the published group says Failed. Fix in a separate
// change.
func TestKnownDefectAStartedChildIsPublishedAsAFailedStart(t *testing.T) {
	t.Parallel()
	cpFinds(t, "1744-3",
		cpNewChild(cpScenarioStarting, cpRejectStale).withOnly("started_child_never_fails_start"),
		"started_child_never_fails_start")
}

// Found by the model, in master's behaviour: a close registers while a
// failed-start stop runs. The stop's precheck finds the close and answers
// "not running", the record does not yet prove the worker stopped, and the
// drain's error pauses its startup queue. The close then ends the child and
// the rejection is never published. Tracked as #1816; no production change
// here.
func TestKnownDefectACloseStrandsAStartupRejection(t *testing.T) {
	t.Parallel()
	cpFinds(t, "close-strands-rejection",
		cpNewChild(cpScenarioStarting, cpCloseFault).withOnly("a_close_does_not_strand_a_startup_rejection"),
		"a_close_does_not_strand_a_startup_rejection")
}
