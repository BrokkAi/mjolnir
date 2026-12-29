// Port of mj-core/src/state/borrow_machine/model.rs.
//
// Bounded model of borrowers, the registration gate, idle leases and the
// idle verdict, run under every ordering of registrations, suspend-blocker
// repair, file uploads, wakes, prompts, replacements and crashes.
//
// The durable store (bmStore) is separate from the volatile world (bmWorld):
// a daemon crash keeps the first and drops the daemon-memory parts of the
// second (gate, admissions, leases, running operations). Worker processes
// survive a daemon crash. Every decision that production makes with the pure
// functions is made here with the same functions: AdmitGate,
// AdmitRegistration, SlotAvailable, BorrowersToFence, FenceKindOf, IdleFor
// and ReservationBarrier. Mutants replace one decision with the defect a past
// fix removed.
//
// Handoff draining only refuses new operations and changes no state. The
// model folds polling into each request. A worker can apply a request before
// its caller hears the result, loses the reply or crashes.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// bmN is the parent (index 0) and two borrower slots.
const bmN = 3

const bmNowMs int64 = 1_000_000

type bmMutant int

const (
	bmMutantNone bmMutant = iota
	// 3cd915963: registration and repair do not exclude each other.
	bmMutantNoRegistrationGate
	// 7a6b0eb91: a reviewer's registration skips the gate.
	bmMutantReviewerBypassesGate
	// edc556e73: an errored borrower that still holds its target is treated
	// as quiescent.
	bmMutantErroredBorrowerQuiescent
	// ca6fa2a7f: a borrower's state is read before its admission is held.
	bmMutantRecordReadBeforeAdmission
	// ca6fa2a7f: repair fences only the parent.
	bmMutantRepairIgnoresBorrowers
	// Before 5a6a9028e: a repair started on a borrower fences that session's
	// own borrowers (none) instead of the workspace owner's.
	bmMutantFenceFromRequester
	// b398b2d6a: repair checks the published verdict and holds no barrier.
	bmMutantVerdictInsteadOfLease
	// 95d83357d: the request owns the repair's guards, and a disconnect drops
	// them while the edit still runs.
	bmMutantGuardsDroppedOnDisconnect
	// A lease marker survives a crash.
	bmMutantLeaseMarkerSurvivesCrash
	// The first prompt commits in a second transaction.
	bmMutantSplitRegistration
	// The cap is checked before the registration write, not inside it.
	bmMutantCapCheckedBeforeWrite
	// 8043956a3: an idle durable goal counts as work in flight.
	bmMutantIdleGoalIsWork
	// b8d19a95f: a running native task is not read as work.
	bmMutantNativeTaskIgnored
	// 70fd2d39c: confirming an accepted legacy barrier submits a fresh one.
	bmMutantConfirmWithFreshBarrier
	// The one-live-oracle rule is not checked.
	bmMutantOracleRuleDropped
	// The container-upgrade fence is not checked.
	bmMutantUpgradeFenceDropped
	// Resuming a stopped borrower does not take the registration gate.
	bmMutantResumeSkipsGate
	// A borrower resume takes the registration gate's read side but drops it
	// before its commit takes effect.
	bmMutantResumeReleasesGuardEarly
	// An abort forgets to drop the connections of the leases it holds.
	bmMutantAbortSkipsRelease
	// After a lost reply the daemon keeps the connection, so the barrier it
	// never learned of stays.
	bmMutantLostReplyKeepsConnection
	// An upload takes no barrier.
	bmMutantUploadSkipsLease
	// The first completed release frees all the repair's admissions.
	bmMutantFirstReleaseEndsRepair
)

var bmMutantNames = [...]string{
	"None", "NoRegistrationGate", "ReviewerBypassesGate", "ErroredBorrowerQuiescent",
	"RecordReadBeforeAdmission", "RepairIgnoresBorrowers", "FenceFromRequester",
	"VerdictInsteadOfLease", "GuardsDroppedOnDisconnect", "LeaseMarkerSurvivesCrash",
	"SplitRegistration", "CapCheckedBeforeWrite", "IdleGoalIsWork", "NativeTaskIgnored",
	"ConfirmWithFreshBarrier", "OracleRuleDropped", "UpgradeFenceDropped", "ResumeSkipsGate",
	"ResumeReleasesGuardEarly", "AbortSkipsRelease", "LostReplyKeepsConnection", "UploadSkipsLease",
	"FirstReleaseEndsRepair",
}

func (m bmMutant) String() string { return bmMutantNames[m] }

type bmRec struct {
	state     SessionState
	hasTarget bool
	kind      SubagentKind
	// prompt: the first prompt was committed with the registration.
	prompt bool
}

// bmOptRec is Option<Rec>; the zero value is None.
type bmOptRec struct {
	some bool
	rec  bmRec
}

func bmSomeRec(rec bmRec) bmOptRec { return bmOptRec{some: true, rec: rec} }

// bmOptU8 is Option<u8>; the zero value is None.
type bmOptU8 struct {
	some bool
	v    uint8
}

func bmSomeU8(v uint8) bmOptU8 { return bmOptU8{some: true, v: v} }

// bmOptRecord is Option<(SessionState, bool)>; the zero value is None.
type bmOptRecord struct {
	some      bool
	state     SessionState
	hasTarget bool
}

func (r bmOptRecord) withTarget() *RecordWithTarget {
	if !r.some {
		return nil
	}
	return &RecordWithTarget{State: r.state, HasTarget: r.hasTarget}
}

// bmStore is what the database says. A lease is never in it, except under
// LeaseMarkerSurvivesCrash.
type bmStore struct {
	rec         [bmN]bmOptRec
	leaseMarker [bmN]bool
	// upgrading: a member of the environment is recreating its container.
	upgrading bool
}

// bmAdm is who holds a session's foreground admission.
type bmAdm uint8

const (
	bmAdmFree bmAdm = iota
	// bmAdmEdit: a repair or an upload.
	bmAdmEdit
	bmAdmWake
	bmAdmReplace
)

type bmEdit uint8

const (
	bmEditRepair bmEdit = iota
	bmEditUpload
)

func (e bmEdit) String() string { return [...]string{"Repair", "Upload"}[e] }

type bmPhase uint8

const (
	bmPhaseLocked bmPhase = iota
	bmPhaseAdmitting
	bmPhaseLeasing
	bmPhaseEditing
	// Each leased connection can release independently until all have replied.
	bmPhaseReleasing
)

// bmOp is the running repair or upload.
type bmOp struct {
	kind      bmEdit
	phase     bmPhase
	holdsGate bool
	// requester is the session the repair was asked for. For a borrower this
	// is not the workspace owner.
	requester uint8
	targets   [bmN]uint8
	count     uint8
	cursor    uint8
	// recs are the records as the repair read them.
	recs          [bmN]bmOptRecord
	enumerated    [bmN]bool
	guardsDropped bool
	// leased: the sessions whose barrier this operation knows it holds.
	leased [bmN]bool
	// failed: the reply for this session's barrier was lost: the worker holds
	// it, the daemon does not know.
	failed bmOptU8
}

type bmRegKind uint8

const (
	bmRegFree bmRegKind = iota
	// bmRegBegun: holding the gate's read side (when guarded); capOK is the
	// cap check made before the write, used only by CapCheckedBeforeWrite.
	bmRegBegun
	// bmRegSent: the commit request took effect (or was refused) and its
	// outcome is in flight. slot is the child's slot when it was committed.
	bmRegSent
	// bmRegReplied: the caller heard the commit succeed and publishes the
	// child (slot is set).
	bmRegReplied
)

type bmReg struct {
	kind    bmRegKind
	sk      SubagentKind
	guarded bool
	capOK   bool
	slot    bmOptU8
}

// bmRepPhase is where a worker replacement's lease stands (the other lease
// flavour).
type bmRepPhase uint8

const (
	// bmRepGranted: the bootstrap or grant reply is in flight.
	bmRepGranted bmRepPhase = iota
	bmRepBootstrapped
	bmRepConfirming
	bmRepHeld
	// A lost reply or failed confirmation requires connection cleanup.
	bmRepFailed
	// bmRepReleased: the worker released the barrier; the reply is in flight.
	bmRepReleased
)

// bmRep is Option<Rep>; the zero value is None.
type bmRep struct {
	some    bool
	session uint8
	phase   bmRepPhase
}

type bmWake uint8

const (
	bmWakeOff bmWake = iota
	// bmWakeChecked: the cap was checked against the state at that moment.
	bmWakeChecked
	bmWakeAdmitted
	// bmWakeSent: the commit request took effect (or was refused) and its
	// outcome is in flight.
	bmWakeSent
)

// bmResuming is a borrower resume, from taking the registration gate's read
// side to the reply of its commit.
type bmResuming struct {
	// state: 0 Off, 1 Begun, 2 Sent.
	state uint8
	// guard says whether the read side is held.
	guard bool
}

const (
	bmResumeOff   uint8 = 0
	bmResumeBegun uint8 = 1
	bmResumeSent  uint8 = 2
)

// bmRequest is every request that crosses a process boundary: the receiver
// acts on it in one transition, and its outcome then sits in flight until a
// reply step delivers it to the caller or a lost-reply or crash step drops
// it. A request has no other way to reach its caller, so none can skip its
// reply phase, whether it succeeded or was refused.
type bmRequest struct {
	kind bmRequestKind
	idx  uint8
}

type bmRequestKind uint8

const (
	bmReqNone bmRequestKind = iota
	bmReqGrant
	bmReqRelease
	bmReqReplaceBootstrap
	bmReqReplaceGrant
	bmReqReplaceRelease
	// bmReqRegister: the store's answer to a registration commit in slot idx.
	bmReqRegister
	bmReqWake
	bmReqResume
)

func (k bmRequestKind) String() string {
	return [...]string{"None", "Grant", "Release", "ReplaceBootstrap", "ReplaceGrant", "ReplaceRelease", "Register", "Wake", "Resume"}[k]
}

type bmOutcome uint8

const (
	bmOutcomeDone bmOutcome = iota
	bmOutcomeRefused
)

type bmFlight struct {
	request bmRequest
	outcome bmOutcome
}

// A worker connection has one request/reply slot shared by all its
// barrier commands. Store commits run independently of those connections.
type bmFlights struct {
	worker [bmN]bmFlight
	store  [bmReqResume - bmReqRegister + 1][bmN]bmFlight
}

func (f *bmFlights) channel(r bmRequest) *bmFlight {
	if r.kind >= bmReqRegister {
		return &f.store[r.kind-bmReqRegister][r.idx]
	}
	return &f.worker[r.idx]
}

func (f bmFlight) replies(out []bmAction, budget bmBudget) []bmAction {
	if f.request.kind != bmReqNone {
		out = append(out, bmAction{kind: bmDeliver, req: f.request})
		if budget.lost > 0 {
			out = append(out, bmAction{kind: bmLose, req: f.request})
		}
	}
	return out
}

type bmWorld struct {
	readers uint8
	writer  bool
	regs    [2]bmReg
	adm     [bmN]bmAdm
	// lease is the worker's barrier for the session: the fence.
	lease [bmN]bool
	// held: the daemon knows it holds the session's lease: it heard the reply.
	held [bmN]bool
	// dropped: the daemon dropped the connection; the worker has not yet
	// cancelled the barrier.
	dropped [bmN]bool
	turn    [bmN]bool
	queued  [bmN]bool
	// inflight: the worker's journal holds an in-flight prompt for the
	// session: its durable relay state, which survives a worker crash.
	inflight [bmN]bool
	alive    [bmN]bool
	task     [bmN]bool
	goal     [bmN]bool
	wake     [bmN]bmWake
	resume   [bmN]bmResuming
	flights  bmFlights
	op       bmOp
	opSome   bool
	// replacing is the worker replacement in flight.
	replacing        bmRep
	firedDaemonCrash bool
	firedWorkerCrash bool
	// lostReplies: which request kinds had a reply lost, and with which
	// outcome: see bmLostBit.
	lostReplies uint16
	// resumedAfterCrash: a turn the crash interrupted ran again after the
	// restart.
	resumedAfterCrash       bool
	registrationOverCap     bool
	wakeOverCap             bool
	woken                   bool
	shapeConflict           bool
	registeredDuringUpgrade bool
	refusedOracle           bool
	refusedUpgrade          bool
}

type bmBudget struct {
	crash, workerCrash, regs, wakes, parks, prompts, ops, replace, resume, disconnect, upgrades uint8
	// lost: replies the environment may lose.
	lost uint8
	// connDrop: lease connections that fail while the worker lives. Not one
	// of the faults every scenario fires: only the known-defect scenarios use
	// it.
	connDrop uint8
}

type bmState struct {
	store  bmStore
	world  bmWorld
	budget bmBudget
}

type bmActionKind uint8

const (
	bmRegisterBegin bmActionKind = iota
	bmRegisterCommit
	bmRegisterFinish
	bmStartupDone
	bmEditBegin
	bmEditEnumerate
	bmEditAdmit
	// bmEditLease: a fence that needs no barrier, or an observed verdict.
	bmEditLease
	// bmEditGrant: the worker grants the barrier.
	bmEditGrant
	bmEditStart
	bmEditDone
	// bmEditNotice: the upload's poll finds its barrier gone.
	bmEditNotice
	bmEditAbort
	bmCancelBarrier
	// bmConnectionDrop: the connection a held lease uses fails; the worker
	// lives and cancels the barrier.
	bmConnectionDrop
	bmWakeCheck
	bmWakeAdmit
	bmWakeCommit
	bmPark
	bmTeardown
	bmResumeBegin
	bmResumeCommit
	bmPrompt
	bmTurnEnds
	bmTaskEnds
	bmReplaceBegin
	bmReplaceConfirm
	bmReplaceAbort
	bmReplaceEnd
	bmWorkerCrash
	bmWorkerRecover
	bmDaemonCrash
	// bmDeliver: a reply reaches its caller.
	bmDeliver
	// bmLose: a reply is lost on the way; the caller sees an error.
	bmLose
	bmClientDisconnect
	bmUpgradeBegin
	bmUpgradeEnd
)

var bmActionNames = [...]string{
	"RegisterBegin", "RegisterCommit", "RegisterFinish", "StartupDone", "EditBegin",
	"EditEnumerate", "EditAdmit", "EditLease", "EditGrant", "EditStart", "EditDone",
	"EditNotice", "EditAbort", "CancelBarrier", "ConnectionDrop",
	"WakeCheck", "WakeAdmit", "WakeCommit", "Park", "Teardown", "ResumeBegin", "ResumeCommit",
	"Prompt", "TurnEnds", "TaskEnds", "ReplaceBegin", "ReplaceConfirm", "ReplaceAbort", "ReplaceEnd",
	"WorkerCrash", "WorkerRecover", "DaemonCrash", "Deliver", "Lose", "ClientDisconnect",
	"UpgradeBegin", "UpgradeEnd",
}

type bmAction struct {
	kind bmActionKind
	// sk is RegisterBegin's kind.
	sk SubagentKind
	// i is the slot, session or index the action names.
	i int
	// edit is EditBegin's kind.
	edit bmEdit
	// flag is TurnEnds' spawns_task.
	flag bool
	// req is Deliver's and Lose's request.
	req bmRequest
}

func (a bmAction) String() string {
	name := bmActionNames[a.kind]
	switch a.kind {
	case bmRegisterBegin:
		return fmt.Sprintf("%s(%s)", name, a.sk)
	case bmEditBegin:
		return fmt.Sprintf("%s(%v, %d)", name, a.edit, a.i)
	case bmTurnEnds:
		return fmt.Sprintf("%s(%d, %v)", name, a.i, a.flag)
	case bmDeliver, bmLose:
		return fmt.Sprintf("%s(%v)", name, a.req)
	case bmRegisterCommit, bmRegisterFinish, bmStartupDone, bmCancelBarrier, bmConnectionDrop,
		bmWakeCheck, bmWakeAdmit, bmWakeCommit, bmPark, bmTeardown, bmResumeBegin, bmResumeCommit,
		bmPrompt, bmTaskEnds, bmReplaceBegin, bmWorkerCrash, bmWorkerRecover:
		return fmt.Sprintf("%s(%d)", name, a.i)
	case bmEditEnumerate, bmEditAdmit, bmEditLease, bmEditGrant, bmEditStart, bmEditDone,
		bmEditNotice, bmEditAbort, bmReplaceConfirm, bmReplaceAbort, bmReplaceEnd,
		bmDaemonCrash, bmClientDisconnect, bmUpgradeBegin, bmUpgradeEnd:
		return name
	}
	panic("unclassified borrow action")
}

type bmSlots [2]bmOptRec

type bmBorrow struct {
	mutant  bmMutant
	harness HarnessKind
	cap     int
	// wakeCapInCommit: production checks the cap before the wake commits,
	// against a separately loaded snapshot. true is the proposed fix: the
	// commit decides.
	wakeCapInCommit bool
	// resumeReachable: whether a stopped borrower can be resumed. The resume
	// attaches the borrower to the owner's checkout, so it takes the
	// registration gate's read side and is refused while a repair holds it.
	resumeReachable bool
	uploads         bool
	// kinds: the kinds of child a registration may ask for.
	kinds []SubagentKind
	init  []bmSlots
	// goalSlot: which borrower slot starts with an idle durable goal (-1 for
	// none).
	goalSlot int
	budget   bmBudget
}

func bmRecOf(state SessionState, kind SubagentKind) bmRec {
	return bmRec{state: state, hasTarget: state != SessionStateStopped, kind: kind, prompt: true}
}

func bmID(index int) string { return [...]string{"p", "b1", "b2"}[index] }

// bmFaults is the environment faults every scenario allows, and no other
// action. A scenario switches on the actions it needs and may raise a fault,
// but never lower one: InitStates refuses a model that does.
func bmFaults() bmBudget {
	return bmBudget{crash: 1, workerCrash: 1, lost: 1}
}

type bmScenario func(bmMutant) *bmBorrow

func bmNewScenario(mutant bmMutant, init []bmSlots, actions func(*bmBudget)) *bmBorrow {
	// Every scenario starts with each environment fault once; actions adds
	// what the scenario does. InitStates refuses a model with a fault at
	// zero, so no scenario or test can turn one off.
	budget := bmFaults()
	actions(&budget)
	return &bmBorrow{
		mutant:   mutant,
		harness:  HarnessKindClaude,
		cap:      1,
		kinds:    []SubagentKind{SubagentKindWorker},
		init:     init,
		goalSlot: 0,
		budget:   budget,
	}
}

// bmGate: registration of workers and reviewers against repair.
func bmGate(mutant bmMutant) *bmBorrow {
	model := bmNewScenario(mutant, []bmSlots{
		// Two free slots: competing registrations.
		{},
	}, func(b *bmBudget) {
		b.regs = 2
		b.ops = 1
	})
	model.kinds = []SubagentKind{SubagentKindWorker, SubagentKindReviewer}
	return model
}

// bmRegistration: the registration fences that need no repair: one live
// oracle and the container-upgrade fence.
func bmRegistration(mutant bmMutant) *bmBorrow {
	model := bmNewScenario(mutant, []bmSlots{{}}, func(b *bmBudget) {
		b.regs = 2
		b.upgrades = 1
	})
	model.kinds = []SubagentKind{SubagentKindWorker, SubagentKindOracle}
	return model
}

// bmRepairScenario: what a repair fences: running, parked and errored
// borrowers, direct prompts, tasks, wakes, replacements, a worker crash and a
// daemon crash.
func bmRepairScenario(mutant bmMutant) *bmBorrow {
	worker := SubagentKindWorker
	model := bmNewScenario(mutant,
		[]bmSlots{{bmSomeRec(bmRecOf(SessionStateRunning, worker)), bmSomeRec(bmRecOf(SessionStateParked, worker))}},
		func(b *bmBudget) {
			b.ops = 1
			b.prompts = 1
			b.wakes = 1
			b.replace = 1
		})
	// Room for a wake next to the running borrower.
	model.cap = 2
	return model
}

// bmErrored: an errored borrower that still holds its target, and a free
// slot: a repair refuses the first and a registration can commit next to it.
func bmErrored(mutant bmMutant) *bmBorrow {
	worker := SubagentKindWorker
	return bmNewScenario(mutant,
		[]bmSlots{{bmSomeRec(bmRecOf(SessionStateError, worker)), {}}},
		func(b *bmBudget) {
			b.regs = 1
			b.ops = 1
		})
}

// bmCap: the live-worker cap: wakes, parks and registrations.
func bmCap(mutant bmMutant) *bmBorrow {
	worker := SubagentKindWorker
	return bmNewScenario(mutant,
		[]bmSlots{
			{bmSomeRec(bmRecOf(SessionStateParked, worker)), bmSomeRec(bmRecOf(SessionStateParked, worker))},
			{},
		},
		func(b *bmBudget) {
			b.regs = 2
			b.wakes = 2
			b.parks = 1
		})
}

// bmResume: a stopped borrower resumed around a repair.
func bmResume(mutant bmMutant) *bmBorrow {
	stopped := bmRec{state: SessionStateStopped, hasTarget: false, kind: SubagentKindWorker, prompt: true}
	model := bmNewScenario(mutant, []bmSlots{{bmSomeRec(stopped), {}}}, func(b *bmBudget) {
		b.ops = 1
		b.resume = 1
	})
	model.resumeReachable = true
	return model
}

// bmUpload: a file upload next to a running sibling. The upload's lease is
// scoped to the target session: it keeps a file from appearing in the middle
// of that session's own turn. Siblings see an upload like any other
// concurrent edit, so the upload takes neither the registration gate nor
// sibling leases, by design (fencing the checkout would refuse uploads
// whenever any sibling runs).
func bmUpload(mutant bmMutant) *bmBorrow {
	worker := SubagentKindWorker
	model := bmNewScenario(mutant,
		[]bmSlots{{bmSomeRec(bmRecOf(SessionStateRunning, worker)), bmSomeRec(bmRecOf(SessionStateParked, worker))}},
		func(b *bmBudget) {
			b.ops = 1
			b.prompts = 1
			b.wakes = 1
			b.regs = 1
		})
	model.uploads = true
	// Room for a wake next to the running borrower.
	model.cap = 2
	return model
}

func (m *bmBorrow) durable(store *bmStore) WorkspaceDurable {
	parent := store.rec[0]
	if !parent.some {
		panic("the parent exists")
	}
	durable := WorkspaceDurable{
		ParentState:          parent.rec.state,
		ParentHasTarget:      parent.rec.hasTarget,
		EnvironmentUpgrading: store.upgrading,
		LiveWorkerCap:        m.cap,
	}
	for index := 1; index < bmN; index++ {
		slot := store.rec[index]
		if !slot.some {
			continue
		}
		if slot.rec.kind == SubagentKindOracle && slot.rec.state.CanReceiveChildWork() {
			durable.LiveOracles = []string{"oracle"}
		}
		kind := slot.rec.kind
		durable.Members = append(durable.Members, Member{
			ID:        bmID(index),
			State:     slot.rec.state,
			Kind:      &kind,
			Borrows:   true,
			HasTarget: slot.rec.hasTarget,
		})
	}
	return durable
}

func bmIndex(name string) int {
	index := slices.Index([]string{"p", "b1", "b2"}, name)
	if index < 0 {
		panic("a model session id")
	}
	return index
}

// facts: the facts the worker reports for session.
func (m *bmBorrow) facts(world *bmWorld, session int) ActivityFacts {
	background := true
	facts := DefaultActivityFacts()
	facts.GoalSynchronized = true
	facts.BackgroundWorkKnown = &background
	if world.turn[session] {
		facts.Execution = RelayExecutionStateRunning
		started := bmNowMs - 1
		facts.PromptStartedAtMs = &started
	}
	if world.queued[session] {
		facts.QueuedCommands = 1
	}
	facts.CheckpointBarrier = world.lease[session]
	facts.GoalActive = world.goal[session]
	if m.mutant == bmMutantIdleGoalIsWork && world.goal[session] {
		facts.GoalRunning = true
	}
	if world.task[session] && m.mutant != bmMutantNativeTaskIgnored {
		facts.BackgroundCommands = 1
		started := bmNowMs - 1
		facts.BackgroundStartedAtMs = &started
	}
	return facts
}

func (m *bmBorrow) idle(world *bmWorld, session int) bool {
	facts := m.facts(world, session)
	context := NewIdleContext(m.harness, WorkerReplacementOther)
	return IdleFor(&facts, &context).IsIdle()
}

func (m *bmBorrow) liveWorkers(store *bmStore) int {
	durable := m.durable(store)
	return len(LiveSlots(&durable, nil))
}

// On success and on partial acquisition failure, wait for every lease the
// daemon obtained. A grant whose reply was lost is cancelled by disconnect.
func (m *bmBorrow) releaseOp(w *bmWorld) {
	op := &w.op
	if op.failed.some {
		i := op.failed.v
		if m.mutant != bmMutantLostReplyKeepsConnection && w.lease[i] {
			w.dropped[i] = true
		}
		op.failed = bmOptU8{}
	}
	abort := op.phase == bmPhaseLeasing && m.mutant == bmMutantAbortSkipsRelease
	if !abort && slices.Contains(op.leased[:], true) {
		// Once the edit ends, acquisition order and record snapshots no
		// longer matter. Keep only the guards and unfinished connections.
		*op = bmOp{kind: op.kind, phase: bmPhaseReleasing, holdsGate: op.holdsGate, leased: op.leased}
		return
	}
	bmEndOp(w)
}

func bmEndOp(w *bmWorld) {
	for target, admission := range w.adm {
		if admission == bmAdmEdit {
			w.adm[target] = bmAdmFree
		}
	}
	if w.op.holdsGate {
		w.writer = false
	}
	w.op = bmOp{}
	w.opSome = false
}

// bmDropLease: the barrier goes away; a prompt queued behind it starts.
func bmDropLease(world *bmWorld, session int) {
	if world.lease[session] {
		world.lease[session] = false
		if world.queued[session] {
			world.queued[session] = false
			world.turn[session] = world.alive[session]
		}
	}
}

// bmSend: a request took effect at its receiver: its outcome is in flight.
func bmSend(world *bmWorld, request bmRequest, outcome bmOutcome) {
	slot := world.flights.channel(request)
	if slot.request.kind != bmReqNone {
		panic("second request on a busy channel")
	}
	*slot = bmFlight{request: request, outcome: outcome}
}

// complete is what a caller does with the outcome of its request: it arrives
// (delivered) or the reply is lost and the caller sees an error. This is the
// only way an outcome, success or refusal, reaches its caller.
func (m *bmBorrow) complete(world *bmWorld, store *bmStore, flight bmFlight, delivered bool) {
	request := flight.request
	switch {
	case request.kind == bmReqGrant && flight.outcome == bmOutcomeDone:
		if !world.opSome {
			return
		}
		op := &world.op
		if delivered {
			target := int(request.idx)
			world.held[target] = true
			op.leased[target] = true
			if m.mutant == bmMutantLeaseMarkerSurvivesCrash {
				store.leaseMarker[target] = true
			}
			op.cursor++
		} else {
			// The worker holds a barrier the daemon never learned of.
			op.failed = bmSomeU8(request.idx)
		}
	case request.kind == bmReqGrant:
		m.releaseOp(world)
	case request.kind == bmReqRelease:
		// A lost reply fails just this connection. Keep the admissions and
		// the registration gate until every sibling has also finished.
		world.held[request.idx] = false
		world.op.leased[request.idx] = false
		store.leaseMarker[request.idx] = false
		if !slices.Contains(world.op.leased[:], true) || m.mutant == bmMutantFirstReleaseEndsRepair {
			bmEndOp(world)
		}
	case (request.kind == bmReqReplaceBootstrap || request.kind == bmReqReplaceGrant) &&
		(flight.outcome == bmOutcomeDone || world.replacing.phase == bmRepConfirming):
		if !world.replacing.some {
			return
		}
		if !delivered || flight.outcome != bmOutcomeDone || !world.lease[request.idx] {
			world.replacing.phase = bmRepFailed
		} else if request.kind == bmReqReplaceBootstrap {
			world.replacing.phase = bmRepBootstrapped
		} else {
			world.replacing.phase = bmRepHeld
			world.held[world.replacing.session] = true
		}
	case request.kind == bmReqReplaceBootstrap || request.kind == bmReqReplaceGrant || request.kind == bmReqReplaceRelease:
		if world.replacing.some {
			index := int(world.replacing.session)
			world.replacing = bmRep{}
			world.adm[index] = bmAdmFree
			world.held[index] = false
		}
	case request.kind == bmReqRegister:
		r := int(request.idx)
		reg := world.regs[r]
		if reg.kind != bmRegSent {
			return
		}
		if flight.outcome == bmOutcomeDone && reg.slot.some && delivered {
			world.regs[r] = bmReg{kind: bmRegReplied, guarded: reg.guarded, slot: reg.slot}
		} else {
			// A refusal, or a commit whose reply was lost: the caller sees an
			// error and lets go of the gate. A committed child is left to
			// startup recovery.
			if reg.guarded {
				world.readers--
			}
			world.regs[r] = bmReg{}
		}
	case request.kind == bmReqWake:
		index := int(request.idx)
		world.adm[index] = bmAdmFree
		world.wake[index] = bmWakeOff
	case request.kind == bmReqResume:
		index := int(request.idx)
		if world.resume[index].state == bmResumeSent {
			if world.resume[index].guard {
				world.readers--
			}
			world.resume[index] = bmResuming{}
		}
	default:
		panic("unclassified borrow request")
	}
}

// bmFenceRole: the session being repaired and the workspace owner keep the
// original refusal texts; the others are sub-agents.
func bmFenceRole(op *bmOp, target int) FenceRole {
	if target == 0 || target == int(op.requester) {
		return FenceRoleParent
	}
	return FenceRoleBorrower
}

func (m *bmBorrow) fence(op *bmOp, target int) (FenceKind, FenceRefusal) {
	fence, refusal := FenceKindOf(op.recs[target].withTarget(), bmFenceRole(op, target))
	if m.mutant == bmMutantErroredBorrowerQuiescent {
		if notFenceable, ok := refusal.(FenceRefusalNotFenceable); ok && notFenceable.State == SessionStateError {
			return FenceKindAdmissionOnly, nil
		}
	}
	return fence, refusal
}

func (m *bmBorrow) gateAdmits(world *bmWorld, kind SubagentKind) bool {
	gate := RegistrationGateOpen
	if world.writer {
		gate = RegistrationGateRepairing
	}
	return AdmitGate(gate, kind) == nil
}

// registrationSkipsGate: the registration does not even take the gate's read
// side.
func (m *bmBorrow) registrationSkipsGate(kind SubagentKind) bool {
	return m.mutant == bmMutantReviewerBypassesGate && kind == SubagentKindReviewer
}

// registrationIgnoresWriter: the registration takes the read side but does
// not look at the writer.
func (m *bmBorrow) registrationIgnoresWriter(kind SubagentKind) bool {
	return m.mutant == bmMutantNoRegistrationGate || m.registrationSkipsGate(kind)
}

func (m *bmBorrow) InitStates() []bmState {
	if m.budget.crash == 0 || m.budget.workerCrash == 0 || m.budget.lost == 0 {
		panic("a scenario may not disable a fault: daemon crash, worker crash or lost reply")
	}
	var states []bmState
	for _, slots := range m.init {
		var recSlots [bmN]bmOptRec
		recSlots[0] = bmSomeRec(bmRecOf(SessionStateRunning, SubagentKindWorker))
		recSlots[1] = slots[0]
		recSlots[2] = slots[1]
		var alive, goal [bmN]bool
		alive[0] = true
		for index := 1; index < bmN; index++ {
			alive[index] = recSlots[index].some &&
				(recSlots[index].rec.state == SessionStateRunning || recSlots[index].rec.state == SessionStateError)
		}
		if m.goalSlot >= 0 && recSlots[m.goalSlot+1].some && recSlots[m.goalSlot+1].rec.state == SessionStateRunning {
			goal[m.goalSlot+1] = true
		}
		states = append(states, bmState{
			store:  bmStore{rec: recSlots},
			world:  bmWorld{alive: alive, goal: goal},
			budget: m.budget,
		})
	}
	return states
}

func (m *bmBorrow) Actions(s bmState) []bmAction {
	var out []bmAction
	w := &s.world
	b := &s.budget
	store := &s.store
	// Registration.
	hasFreeReg := w.regs[0].kind == bmRegFree || w.regs[1].kind == bmRegFree
	if b.regs > 0 && hasFreeReg {
		for _, kind := range m.kinds {
			if m.gateAdmits(w, kind) || m.registrationIgnoresWriter(kind) {
				out = append(out, bmAction{kind: bmRegisterBegin, sk: kind})
			}
		}
	}
	for r, reg := range w.regs {
		switch reg.kind {
		// The store decides at the commit; the caller only sees the outcome
		// in a reply.
		case bmRegBegun:
			out = append(out, bmAction{kind: bmRegisterCommit, i: r})
		case bmRegReplied:
			out = append(out, bmAction{kind: bmRegisterFinish, i: r})
		case bmRegSent, bmRegFree:
		}
	}
	for index := 1; index < bmN; index++ {
		if w.adm[index] == bmAdmFree && store.rec[index].some &&
			store.rec[index].rec.state == SessionStateProvisioning && store.rec[index].rec.prompt {
			out = append(out, bmAction{kind: bmStartupDone, i: index})
		}
	}
	// Repair and upload.
	switch {
	case !w.opSome:
		if b.ops > 0 {
			// A repair can be asked for the owner or for a borrower.
			for requester := 0; requester < bmN; requester++ {
				askable := requester == 0 || (store.rec[requester].some &&
					(store.rec[requester].rec.state == SessionStateRunning || store.rec[requester].rec.state == SessionStateParked))
				if askable &&
					w.adm[requester] == bmAdmFree &&
					!w.writer &&
					(w.readers == 0 || m.mutant == bmMutantNoRegistrationGate) &&
					!(w.replacing.some && int(w.replacing.session) == requester) {
					out = append(out, bmAction{kind: bmEditBegin, edit: bmEditRepair, i: requester})
				}
			}
			if m.uploads {
				for target := 0; target < bmN; target++ {
					running := store.rec[target].some && store.rec[target].rec.state == SessionStateRunning && w.alive[target]
					if running && w.adm[target] == bmAdmFree {
						out = append(out, bmAction{kind: bmEditBegin, edit: bmEditUpload, i: target})
					}
				}
			}
		}
	default:
		op := &w.op
		switch {
		case op.phase == bmPhaseLocked:
			out = append(out, bmAction{kind: bmEditEnumerate})
		case op.phase == bmPhaseAdmitting:
			target := int(op.targets[op.cursor])
			if w.adm[target] == bmAdmFree {
				out = append(out, bmAction{kind: bmEditAdmit})
			} else {
				out = append(out, bmAction{kind: bmEditAbort})
			}
		case op.phase == bmPhaseLeasing && op.failed.some:
			out = append(out, bmAction{kind: bmEditAbort})
		case op.phase == bmPhaseLeasing && op.cursor < op.count:
			target := int(op.targets[op.cursor])
			// Even if a mutant drops admission early, a worker connection
			// remains occupied until its outstanding request completes.
			if w.flights.worker[target].request.kind != bmReqNone || w.adm[target] == bmAdmReplace {
				break
			}
			barrierFree := m.mutant == bmMutantVerdictInsteadOfLease ||
				(m.mutant == bmMutantUploadSkipsLease && op.kind == bmEditUpload)
			fence, refusal := m.fence(op, target)
			switch {
			case refusal != nil:
				out = append(out, bmAction{kind: bmEditAbort})
			case fence == FenceKindAdmissionOnly:
				out = append(out, bmAction{kind: bmEditLease})
			case barrierFree:
				if w.alive[target] && m.idle(w, target) {
					out = append(out, bmAction{kind: bmEditLease})
				} else {
					out = append(out, bmAction{kind: bmEditAbort})
				}
			default:
				out = append(out, bmAction{kind: bmEditGrant})
			}
		case op.phase == bmPhaseLeasing:
			out = append(out, bmAction{kind: bmEditStart})
		case op.phase == bmPhaseEditing:
			out = append(out, bmAction{kind: bmEditDone})
			target := int(op.targets[0])
			if op.kind == bmEditUpload && op.leased[target] && !w.lease[target] {
				out = append(out, bmAction{kind: bmEditNotice})
			}
		case op.phase == bmPhaseReleasing:
			// Only the individual connections move the operation now.
		}
	}
	if m.mutant == bmMutantGuardsDroppedOnDisconnect && b.disconnect > 0 && w.opSome &&
		!w.op.guardsDropped && (w.op.phase == bmPhaseLeasing || w.op.phase == bmPhaseEditing) {
		out = append(out, bmAction{kind: bmClientDisconnect})
	}
	// Wake.
	for index := 1; index < bmN; index++ {
		parked := store.rec[index].some && store.rec[index].rec.state == SessionStateParked
		switch w.wake[index] {
		case bmWakeOff:
			if parked && b.wakes > 0 {
				durable := m.durable(store)
				starting := bmID(index)
				if SlotAvailable(&durable, store.rec[index].rec.kind, &starting) == nil {
					out = append(out, bmAction{kind: bmWakeCheck, i: index})
				}
			}
		case bmWakeChecked:
			if w.adm[index] == bmAdmFree {
				out = append(out, bmAction{kind: bmWakeAdmit, i: index})
			}
		case bmWakeAdmitted:
			out = append(out, bmAction{kind: bmWakeCommit, i: index})
		case bmWakeSent:
		}
	}
	// Everything else the borrowers and workers do on their own.
	for index := 1; index < bmN; index++ {
		if !store.rec[index].some {
			continue
		}
		rec := store.rec[index].rec
		running := rec.state == SessionStateRunning && w.alive[index]
		if running && b.parks > 0 && w.adm[index] == bmAdmFree &&
			!w.turn[index] && !w.task[index] && !w.lease[index] {
			out = append(out, bmAction{kind: bmPark, i: index})
		}
		if rec.state == SessionStateError && rec.hasTarget && w.adm[index] == bmAdmFree {
			out = append(out, bmAction{kind: bmTeardown, i: index})
		}
		if m.resumeReachable && b.resume > 0 && w.resume[index].state == bmResumeOff &&
			rec.state == SessionStateStopped &&
			(m.gateAdmits(w, SubagentKindWorker) || m.mutant == bmMutantResumeSkipsGate) {
			out = append(out, bmAction{kind: bmResumeBegin, i: index})
		}
		if w.resume[index].state == bmResumeBegun {
			out = append(out, bmAction{kind: bmResumeCommit, i: index})
		}
	}
	for session := 0; session < bmN; session++ {
		if !store.rec[session].some {
			continue
		}
		rec := store.rec[session].rec
		running := rec.state == SessionStateRunning && w.alive[session]
		if running && b.prompts > 0 {
			if w.lease[session] {
				if !w.queued[session] {
					out = append(out, bmAction{kind: bmPrompt, i: session})
				}
			} else if !w.turn[session] {
				out = append(out, bmAction{kind: bmPrompt, i: session})
			}
		}
		if w.turn[session] {
			out = append(out, bmAction{kind: bmTurnEnds, i: session, flag: false})
			out = append(out, bmAction{kind: bmTurnEnds, i: session, flag: true})
		}
		if w.task[session] {
			out = append(out, bmAction{kind: bmTaskEnds, i: session})
		}
		if running && b.workerCrash > 0 {
			out = append(out, bmAction{kind: bmWorkerCrash, i: session})
		}
		if !w.alive[session] && rec.state == SessionStateRunning && w.adm[session] == bmAdmFree {
			out = append(out, bmAction{kind: bmWorkerRecover, i: session})
		}
	}
	for session := 0; session < bmN; session++ {
		if w.dropped[session] {
			out = append(out, bmAction{kind: bmCancelBarrier, i: session})
		}
		if b.connDrop > 0 && w.held[session] && w.lease[session] {
			out = append(out, bmAction{kind: bmConnectionDrop, i: session})
		}
	}
	// A worker replacement (park, upgrade, restart) holds a lease of the
	// other flavour.
	switch {
	case !w.replacing.some:
		if b.replace > 0 {
			for index := 1; index < bmN; index++ {
				running := store.rec[index].some && store.rec[index].rec.state == SessionStateRunning && w.alive[index]
				if running && w.adm[index] == bmAdmFree && w.flights.worker[index].request.kind == bmReqNone && !w.op.leased[index] {
					out = append(out, bmAction{kind: bmReplaceBegin, i: index})
				}
			}
		}
	case w.replacing.phase == bmRepBootstrapped:
		out = append(out, bmAction{kind: bmReplaceConfirm})
	case w.replacing.phase == bmRepFailed:
		out = append(out, bmAction{kind: bmReplaceAbort})
	case w.replacing.phase == bmRepHeld:
		out = append(out, bmAction{kind: bmReplaceEnd})
	default:
		// A request is in flight: only its reply moves the replacement.
	}
	for _, commits := range w.flights.store {
		for _, flight := range commits {
			out = flight.replies(out, *b)
		}
	}
	if b.upgrades > 0 && !store.upgrading {
		out = append(out, bmAction{kind: bmUpgradeBegin})
	}
	if store.upgrading {
		out = append(out, bmAction{kind: bmUpgradeEnd})
	}
	if b.crash > 0 {
		out = append(out, bmAction{kind: bmDaemonCrash})
	}
	return out
}

func bmU8(index int) uint8 { return uint8(index) }

func (m *bmBorrow) NextState(s bmState, action bmAction) (bmState, bool) {
	n := s
	w := &n.world
	store := &n.store
	b := &n.budget
	switch action.kind {
	case bmRegisterBegin:
		slot := -1
		for i := range w.regs {
			if w.regs[i].kind == bmRegFree {
				slot = i
				break
			}
		}
		if slot < 0 {
			return bmState{}, false
		}
		b.regs--
		guarded := !m.registrationSkipsGate(action.sk)
		if guarded {
			w.readers++
		}
		durable := m.durable(&s.store)
		capOK := SlotAvailable(&durable, action.sk, nil) == nil
		w.regs[slot] = bmReg{kind: bmRegBegun, sk: action.sk, guarded: guarded, capOK: capOK}
	case bmRegisterCommit:
		// The store decides; the outcome goes back in a reply.
		r := action.i
		reg := w.regs[r]
		if reg.kind != bmRegBegun {
			return bmState{}, false
		}
		registrant := Registrant{Kind: reg.sk, Borrows: true}
		current := m.durable(store)
		switch AdmitRegistration(&current, RegistrationGateOpen, registrant).(type) {
		case BorrowRefusalOracleAlreadyLive:
			w.refusedOracle = true
		case BorrowRefusalContainerUpgrading:
			w.refusedUpgrade = true
		default:
		}
		durable := m.durable(store)
		if m.mutant == bmMutantCapCheckedBeforeWrite {
			durable.LiveWorkerCap = int(^uint(0) >> 1)
		}
		if m.mutant == bmMutantOracleRuleDropped {
			durable.LiveOracles = nil
		}
		if m.mutant == bmMutantUpgradeFenceDropped {
			durable.EnvironmentUpgrading = false
		}
		free := -1
		for index := 1; index < bmN; index++ {
			if !store.rec[index].some {
				free = index
				break
			}
		}
		admitted := AdmitRegistration(&durable, RegistrationGateOpen, registrant) == nil &&
			(m.mutant != bmMutantCapCheckedBeforeWrite || reg.capOK)
		outcome := bmOutcomeRefused
		var slot bmOptU8
		if free >= 0 && admitted {
			prompt := m.mutant != bmMutantSplitRegistration
			store.rec[free] = bmSomeRec(bmRec{state: SessionStateProvisioning, hasTarget: true, kind: reg.sk, prompt: prompt})
			if m.liveWorkers(store) > m.cap {
				w.registrationOverCap = true
			}
			if store.upgrading {
				w.registeredDuringUpgrade = true
			}
			outcome = bmOutcomeDone
			slot = bmSomeU8(bmU8(free))
		}
		bmSend(w, bmRequest{kind: bmReqRegister, idx: bmU8(r)}, outcome)
		w.regs[r] = bmReg{kind: bmRegSent, guarded: reg.guarded, slot: slot}
	case bmRegisterFinish:
		r := action.i
		reg := w.regs[r]
		if reg.kind != bmRegReplied {
			return bmState{}, false
		}
		if m.mutant == bmMutantSplitRegistration {
			// The first prompt is a second write, after the child.
			slot := int(reg.slot.v)
			if store.rec[slot].some {
				store.rec[slot].rec.prompt = true
			}
		}
		if reg.guarded {
			w.readers--
		}
		w.regs[r] = bmReg{}
	case bmStartupDone:
		index := action.i
		if !store.rec[index].some {
			return bmState{}, false
		}
		store.rec[index].rec.state = SessionStateRunning
		w.alive[index] = true
	case bmEditBegin:
		target := action.i
		b.ops--
		if action.edit == bmEditRepair {
			w.adm[target] = bmAdmEdit
			w.writer = true
			if !store.rec[target].some {
				return bmState{}, false
			}
			requested := store.rec[target].rec
			var recs [bmN]bmOptRecord
			recs[target] = bmOptRecord{some: true, state: requested.state, hasTarget: requested.hasTarget}
			var targets [bmN]uint8
			targets[0] = bmU8(target)
			w.op = bmOp{
				kind:      action.edit,
				phase:     bmPhaseLocked,
				holdsGate: true,
				requester: bmU8(target),
				targets:   targets,
				count:     1,
				cursor:    1,
				recs:      recs,
			}
			w.opSome = true
		} else {
			// An upload fences only the session it writes to.
			w.adm[target] = bmAdmEdit
			if !store.rec[target].some {
				return bmState{}, false
			}
			rec := store.rec[target].rec
			var recs [bmN]bmOptRecord
			recs[target] = bmOptRecord{some: true, state: rec.state, hasTarget: rec.hasTarget}
			var targets [bmN]uint8
			targets[0] = bmU8(target)
			w.op = bmOp{
				kind:      action.edit,
				phase:     bmPhaseLeasing,
				holdsGate: false,
				requester: bmU8(target),
				targets:   targets,
				count:     1,
				cursor:    0,
				recs:      recs,
			}
			w.opSome = true
		}
	case bmEditEnumerate:
		if !w.opSome {
			return bmState{}, false
		}
		op := &w.op
		durable := m.durable(store)
		requester := int(op.requester)
		// The workspace owner decides the fence set: its active borrowers,
		// and the owner itself when it is not the session being repaired.
		// FenceFromRequester asks the requester.
		var ids []string
		switch {
		case m.mutant == bmMutantRepairIgnoresBorrowers:
		case m.mutant == bmMutantFenceFromRequester && requester != 0:
		default:
			ids = BorrowersToFence(&durable)
		}
		if requester != 0 && m.mutant != bmMutantFenceFromRequester {
			ids = append(ids, bmID(0))
		}
		ids = slices.DeleteFunc(ids, func(candidate string) bool { return candidate == bmID(requester) })
		op.targets = [bmN]uint8{}
		op.targets[0] = op.requester
		op.count = 1
		for _, name := range ids {
			index := bmIndex(name)
			op.targets[op.count] = bmU8(index)
			op.count++
			op.enumerated[index] = true
			// RecordReadBeforeAdmission keeps this early read.
			op.recs[index] = bmRecordOf(store.rec[index])
		}
		if op.count > 1 {
			op.phase = bmPhaseAdmitting
			op.cursor = 1
		} else {
			op.phase = bmPhaseLeasing
			op.cursor = 0
		}
	case bmEditAdmit:
		if !w.opSome {
			return bmState{}, false
		}
		op := &w.op
		target := int(op.targets[op.cursor])
		w.adm[target] = bmAdmEdit
		if m.mutant != bmMutantRecordReadBeforeAdmission {
			op.recs[target] = bmRecordOf(store.rec[target])
		}
		op.cursor++
		if op.cursor == op.count {
			op.phase = bmPhaseLeasing
			op.cursor = 0
		}
	case bmEditLease:
		// A fence with no barrier: parked, quiescent, or (under a mutant) an
		// observed verdict.
		if !w.opSome {
			return bmState{}, false
		}
		w.op.cursor++
	case bmEditGrant:
		if !w.opSome {
			return bmState{}, false
		}
		targetU8 := w.op.targets[w.op.cursor]
		target := int(targetU8)
		// The worker decides, atomically with the barrier.
		outcome := bmOutcomeRefused
		if w.alive[target] && m.idle(w, target) {
			w.lease[target] = true
			outcome = bmOutcomeDone
		}
		bmSend(w, bmRequest{kind: bmReqGrant, idx: targetU8}, outcome)
	case bmEditStart:
		if !w.opSome {
			return bmState{}, false
		}
		w.op.phase = bmPhaseEditing
	case bmEditDone, bmEditNotice:
		// A notice is the upload's poll finding its barrier gone: it cancels
		// the transfer and releases.
		if !w.opSome {
			return bmState{}, false
		}
		m.releaseOp(w)
	case bmEditAbort:
		m.releaseOp(w)
	case bmConnectionDrop:
		b.connDrop--
		// The worker sees the connection close and cancels the barrier;
		// commands queued behind it start. The daemon has not found out.
		bmDropLease(w, action.i)
	case bmCancelBarrier:
		w.dropped[action.i] = false
		bmDropLease(w, action.i)
	case bmClientDisconnect:
		b.disconnect--
		if !w.opSome {
			return bmState{}, false
		}
		op := &w.op
		op.guardsDropped = true
		holdsGate := op.holdsGate
		op.holdsGate = false
		targets := make([]int, op.count)
		for slot := range targets {
			targets[slot] = int(op.targets[slot])
		}
		leased := op.leased
		op.leased = [bmN]bool{}
		for _, target := range targets {
			if w.adm[target] == bmAdmEdit {
				w.adm[target] = bmAdmFree
			}
			if leased[target] {
				if w.lease[target] {
					w.dropped[target] = true
				}
				w.held[target] = false
			}
		}
		if holdsGate {
			w.writer = false
		}
	case bmWakeCheck:
		b.wakes--
		w.wake[action.i] = bmWakeChecked
	case bmWakeAdmit:
		w.adm[action.i] = bmAdmWake
		w.wake[action.i] = bmWakeAdmitted
	case bmWakeCommit:
		// The store decides; the outcome goes back in a reply.
		index := action.i
		refused := store.upgrading
		if !refused && m.wakeCapInCommit {
			durable := m.durable(store)
			starting := bmID(index)
			refused = SlotAvailable(&durable, store.rec[index].rec.kind, &starting) != nil
		}
		outcome := bmOutcomeDone
		if refused {
			// The container is being upgraded, or the cap is full: the
			// child stays parked.
			outcome = bmOutcomeRefused
		} else {
			if !store.rec[index].some {
				return bmState{}, false
			}
			store.rec[index].rec.state = SessionStateRunning
			w.alive[index] = true
			w.woken = true
			if m.liveWorkers(store) > m.cap {
				w.wakeOverCap = true
			}
		}
		bmSend(w, bmRequest{kind: bmReqWake, idx: bmU8(index)}, outcome)
		w.wake[index] = bmWakeSent
	case bmUpgradeBegin:
		b.upgrades--
		store.upgrading = true
	case bmUpgradeEnd:
		store.upgrading = false
	case bmPark:
		index := action.i
		b.parks--
		if !store.rec[index].some {
			return bmState{}, false
		}
		store.rec[index].rec.state = SessionStateParked
		w.alive[index] = false
	case bmTeardown:
		index := action.i
		if !store.rec[index].some {
			return bmState{}, false
		}
		store.rec[index].rec.hasTarget = false
		w.alive[index] = false
		w.turn[index] = false
		w.task[index] = false
	case bmResumeBegin:
		index := action.i
		b.resume--
		// The gate admitted the resume; it holds the read side until its
		// commit's reply arrives. ResumeSkipsGate never took it, and
		// ResumeReleasesGuardEarly lets go at once.
		guard := m.mutant != bmMutantResumeSkipsGate && m.mutant != bmMutantResumeReleasesGuardEarly
		if guard {
			w.readers++
		}
		w.resume[index] = bmResuming{state: bmResumeBegun, guard: guard}
	case bmResumeCommit:
		index := action.i
		if w.resume[index].state != bmResumeBegun {
			return bmState{}, false
		}
		guard := w.resume[index].guard
		if !store.rec[index].some {
			return bmState{}, false
		}
		store.rec[index].rec.state = SessionStateProvisioning
		store.rec[index].rec.hasTarget = true
		bmSend(w, bmRequest{kind: bmReqResume, idx: bmU8(index)}, bmOutcomeDone)
		w.resume[index] = bmResuming{state: bmResumeSent, guard: guard}
	case bmPrompt:
		session := action.i
		b.prompts--
		if w.lease[session] {
			w.queued[session] = true
		} else {
			w.turn[session] = true
		}
	case bmTurnEnds:
		w.turn[action.i] = false
		w.task[action.i] = action.flag
	case bmTaskEnds:
		w.task[action.i] = false
	case bmReplaceBegin:
		index := action.i
		b.replace--
		w.adm[index] = bmAdmReplace
		kind := bmReqReplaceGrant
		if w.goal[index] {
			kind = bmReqReplaceBootstrap
		}
		outcome := bmOutcomeRefused
		if m.idle(w, index) {
			w.lease[index] = true
			outcome = bmOutcomeDone
		}
		w.replacing = bmRep{some: true, session: bmU8(index), phase: bmRepGranted}
		bmSend(w, bmRequest{kind: kind, idx: bmU8(index)}, outcome)
	case bmReplaceConfirm:
		index := int(w.replacing.session)
		facts := m.facts(w, index)
		context := NewIdleContext(m.harness, WorkerReplacementOther).HoldingBarrier()
		outcome := bmOutcomeRefused
		if !w.lease[index] || !IdleFor(&facts, &context).IsIdle() {
			// The controller did not find the accepted barrier ready and idle.
			w.replacing.phase = bmRepFailed
			break
		}
		// The one active replacement identifies the accepted BeginCheckpoint.
		reason := "idle worker replacement"
		var accepted RelayCommand = RelayCommandBeginCheckpoint{Reason: &reason, PreservesUncertainSteering: false}
		var offered RelayCommand
		if m.mutant != bmMutantConfirmWithFreshBarrier {
			offered = accepted
		}
		confirmed := ReservationBarrier(offered, RelayCheckpointUncertainSteeringProtocol)
		if !reflect.DeepEqual(confirmed, accepted) {
			w.shapeConflict = true
		} else {
			outcome = bmOutcomeDone
		}
		w.replacing.phase = bmRepConfirming
		bmSend(w, bmRequest{kind: bmReqReplaceGrant, idx: w.replacing.session}, outcome)
	case bmReplaceAbort:
		// The worker cancels any accepted barrier when it sees the disconnect.
		if !w.replacing.some {
			return bmState{}, false
		}
		index := int(w.replacing.session)
		w.replacing = bmRep{}
		w.adm[index] = bmAdmFree
		if m.mutant != bmMutantLostReplyKeepsConnection && w.lease[index] {
			w.dropped[index] = true
		}
	case bmReplaceEnd:
		// The worker releases the barrier; the outcome is on its way.
		if !w.replacing.some {
			return bmState{}, false
		}
		w.replacing.phase = bmRepReleased
		bmDropLease(w, int(w.replacing.session))
		bmSend(w, bmRequest{kind: bmReqReplaceRelease, idx: w.replacing.session}, bmOutcomeDone)
	case bmWorkerCrash:
		session := action.i
		b.workerCrash--
		w.firedWorkerCrash = true
		w.alive[session] = false
		// The turn dies with the process; the journal keeps the prompt that
		// was in flight.
		w.inflight[session] = w.turn[session]
		w.turn[session] = false
		w.task[session] = false
		// A barrier is in the worker's memory: the crash takes it.
		w.lease[session] = false
		// A barrier that was waiting to be cancelled is gone too.
		w.dropped[session] = false
	case bmWorkerRecover:
		session := action.i
		w.alive[session] = true
		// The relay's own recovery decides what the journal leaves to run;
		// nothing holds a barrier after a crash, so it starts.
		runs := bmRestartRecovery(w.inflight[session], w.queued[session])
		if runs && w.inflight[session] {
			w.resumedAfterCrash = true
		}
		w.inflight[session] = false
		w.queued[session] = false
		w.turn[session] = runs
	case bmDeliver, bmLose:
		slot := w.flights.channel(action.req)
		flight := *slot
		if flight.request != action.req {
			return bmState{}, false
		}
		*slot = bmFlight{}
		if action.kind == bmDeliver {
			m.complete(w, store, flight, true)
		} else {
			b.lost--
			w.lostReplies |= bmLostBit(flight.request, flight.outcome)
			m.complete(w, store, flight, false)
		}
	case bmDaemonCrash:
		b.crash--
		w.firedDaemonCrash = true
		w.readers = 0
		w.writer = false
		w.regs = [2]bmReg{}
		w.op = bmOp{}
		w.opSome = false
		w.replacing = bmRep{}
		w.wake = [bmN]bmWake{}
		w.resume = [bmN]bmResuming{}
		// Replies to a caller that is gone are never heard.
		w.flights = bmFlights{}
		for session := 0; session < bmN; session++ {
			w.adm[session] = bmAdmFree
			w.held[session] = false
			// Every connection closes; the worker cancels each barrier when
			// it sees that.
			if w.lease[session] {
				w.dropped[session] = true
			}
		}
	default:
		panic("unclassified borrow action")
	}
	return n, true
}

func bmRecordOf(slot bmOptRec) bmOptRecord {
	if !slot.some {
		return bmOptRecord{}
	}
	return bmOptRecord{some: true, state: slot.rec.state, hasTarget: slot.rec.hasTarget}
}

func (s bmState) Clone() bmState { return s }

func (s bmState) Key() string {
	b := make([]byte, 0, 3072)
	b = append(b, "store.rec[0].some="...)
	b = strconv.AppendBool(b, s.store.rec[0].some)
	b = append(b, '\n')
	b = append(b, "store.rec[0].rec.state="...)
	b = strconv.AppendQuote(b, string(s.store.rec[0].rec.state))
	b = append(b, '\n')
	b = append(b, "store.rec[0].rec.hasTarget="...)
	b = strconv.AppendBool(b, s.store.rec[0].rec.hasTarget)
	b = append(b, '\n')
	b = append(b, "store.rec[0].rec.kind="...)
	b = strconv.AppendQuote(b, string(s.store.rec[0].rec.kind))
	b = append(b, '\n')
	b = append(b, "store.rec[0].rec.prompt="...)
	b = strconv.AppendBool(b, s.store.rec[0].rec.prompt)
	b = append(b, '\n')
	b = append(b, "store.rec[1].some="...)
	b = strconv.AppendBool(b, s.store.rec[1].some)
	b = append(b, '\n')
	b = append(b, "store.rec[1].rec.state="...)
	b = strconv.AppendQuote(b, string(s.store.rec[1].rec.state))
	b = append(b, '\n')
	b = append(b, "store.rec[1].rec.hasTarget="...)
	b = strconv.AppendBool(b, s.store.rec[1].rec.hasTarget)
	b = append(b, '\n')
	b = append(b, "store.rec[1].rec.kind="...)
	b = strconv.AppendQuote(b, string(s.store.rec[1].rec.kind))
	b = append(b, '\n')
	b = append(b, "store.rec[1].rec.prompt="...)
	b = strconv.AppendBool(b, s.store.rec[1].rec.prompt)
	b = append(b, '\n')
	b = append(b, "store.rec[2].some="...)
	b = strconv.AppendBool(b, s.store.rec[2].some)
	b = append(b, '\n')
	b = append(b, "store.rec[2].rec.state="...)
	b = strconv.AppendQuote(b, string(s.store.rec[2].rec.state))
	b = append(b, '\n')
	b = append(b, "store.rec[2].rec.hasTarget="...)
	b = strconv.AppendBool(b, s.store.rec[2].rec.hasTarget)
	b = append(b, '\n')
	b = append(b, "store.rec[2].rec.kind="...)
	b = strconv.AppendQuote(b, string(s.store.rec[2].rec.kind))
	b = append(b, '\n')
	b = append(b, "store.rec[2].rec.prompt="...)
	b = strconv.AppendBool(b, s.store.rec[2].rec.prompt)
	b = append(b, '\n')
	b = append(b, "store.leaseMarker[0]="...)
	b = strconv.AppendBool(b, s.store.leaseMarker[0])
	b = append(b, '\n')
	b = append(b, "store.leaseMarker[1]="...)
	b = strconv.AppendBool(b, s.store.leaseMarker[1])
	b = append(b, '\n')
	b = append(b, "store.leaseMarker[2]="...)
	b = strconv.AppendBool(b, s.store.leaseMarker[2])
	b = append(b, '\n')
	b = append(b, "store.upgrading="...)
	b = strconv.AppendBool(b, s.store.upgrading)
	b = append(b, '\n')
	b = append(b, "world.readers="...)
	b = strconv.AppendUint(b, uint64(s.world.readers), 10)
	b = append(b, '\n')
	b = append(b, "world.writer="...)
	b = strconv.AppendBool(b, s.world.writer)
	b = append(b, '\n')
	b = append(b, "world.regs[0].kind="...)
	b = strconv.AppendUint(b, uint64(s.world.regs[0].kind), 10)
	b = append(b, '\n')
	b = append(b, "world.regs[0].sk="...)
	b = strconv.AppendQuote(b, string(s.world.regs[0].sk))
	b = append(b, '\n')
	b = append(b, "world.regs[0].guarded="...)
	b = strconv.AppendBool(b, s.world.regs[0].guarded)
	b = append(b, '\n')
	b = append(b, "world.regs[0].capOK="...)
	b = strconv.AppendBool(b, s.world.regs[0].capOK)
	b = append(b, '\n')
	b = append(b, "world.regs[0].slot.some="...)
	b = strconv.AppendBool(b, s.world.regs[0].slot.some)
	b = append(b, '\n')
	b = append(b, "world.regs[0].slot.v="...)
	b = strconv.AppendUint(b, uint64(s.world.regs[0].slot.v), 10)
	b = append(b, '\n')
	b = append(b, "world.regs[1].kind="...)
	b = strconv.AppendUint(b, uint64(s.world.regs[1].kind), 10)
	b = append(b, '\n')
	b = append(b, "world.regs[1].sk="...)
	b = strconv.AppendQuote(b, string(s.world.regs[1].sk))
	b = append(b, '\n')
	b = append(b, "world.regs[1].guarded="...)
	b = strconv.AppendBool(b, s.world.regs[1].guarded)
	b = append(b, '\n')
	b = append(b, "world.regs[1].capOK="...)
	b = strconv.AppendBool(b, s.world.regs[1].capOK)
	b = append(b, '\n')
	b = append(b, "world.regs[1].slot.some="...)
	b = strconv.AppendBool(b, s.world.regs[1].slot.some)
	b = append(b, '\n')
	b = append(b, "world.regs[1].slot.v="...)
	b = strconv.AppendUint(b, uint64(s.world.regs[1].slot.v), 10)
	b = append(b, '\n')
	b = append(b, "world.adm[0]="...)
	b = strconv.AppendUint(b, uint64(s.world.adm[0]), 10)
	b = append(b, '\n')
	b = append(b, "world.adm[1]="...)
	b = strconv.AppendUint(b, uint64(s.world.adm[1]), 10)
	b = append(b, '\n')
	b = append(b, "world.adm[2]="...)
	b = strconv.AppendUint(b, uint64(s.world.adm[2]), 10)
	b = append(b, '\n')
	b = append(b, "world.lease[0]="...)
	b = strconv.AppendBool(b, s.world.lease[0])
	b = append(b, '\n')
	b = append(b, "world.lease[1]="...)
	b = strconv.AppendBool(b, s.world.lease[1])
	b = append(b, '\n')
	b = append(b, "world.lease[2]="...)
	b = strconv.AppendBool(b, s.world.lease[2])
	b = append(b, '\n')
	b = append(b, "world.held[0]="...)
	b = strconv.AppendBool(b, s.world.held[0])
	b = append(b, '\n')
	b = append(b, "world.held[1]="...)
	b = strconv.AppendBool(b, s.world.held[1])
	b = append(b, '\n')
	b = append(b, "world.held[2]="...)
	b = strconv.AppendBool(b, s.world.held[2])
	b = append(b, '\n')
	b = append(b, "world.dropped[0]="...)
	b = strconv.AppendBool(b, s.world.dropped[0])
	b = append(b, '\n')
	b = append(b, "world.dropped[1]="...)
	b = strconv.AppendBool(b, s.world.dropped[1])
	b = append(b, '\n')
	b = append(b, "world.dropped[2]="...)
	b = strconv.AppendBool(b, s.world.dropped[2])
	b = append(b, '\n')
	b = append(b, "world.turn[0]="...)
	b = strconv.AppendBool(b, s.world.turn[0])
	b = append(b, '\n')
	b = append(b, "world.turn[1]="...)
	b = strconv.AppendBool(b, s.world.turn[1])
	b = append(b, '\n')
	b = append(b, "world.turn[2]="...)
	b = strconv.AppendBool(b, s.world.turn[2])
	b = append(b, '\n')
	b = append(b, "world.queued[0]="...)
	b = strconv.AppendBool(b, s.world.queued[0])
	b = append(b, '\n')
	b = append(b, "world.queued[1]="...)
	b = strconv.AppendBool(b, s.world.queued[1])
	b = append(b, '\n')
	b = append(b, "world.queued[2]="...)
	b = strconv.AppendBool(b, s.world.queued[2])
	b = append(b, '\n')
	b = append(b, "world.inflight[0]="...)
	b = strconv.AppendBool(b, s.world.inflight[0])
	b = append(b, '\n')
	b = append(b, "world.inflight[1]="...)
	b = strconv.AppendBool(b, s.world.inflight[1])
	b = append(b, '\n')
	b = append(b, "world.inflight[2]="...)
	b = strconv.AppendBool(b, s.world.inflight[2])
	b = append(b, '\n')
	b = append(b, "world.alive[0]="...)
	b = strconv.AppendBool(b, s.world.alive[0])
	b = append(b, '\n')
	b = append(b, "world.alive[1]="...)
	b = strconv.AppendBool(b, s.world.alive[1])
	b = append(b, '\n')
	b = append(b, "world.alive[2]="...)
	b = strconv.AppendBool(b, s.world.alive[2])
	b = append(b, '\n')
	b = append(b, "world.task[0]="...)
	b = strconv.AppendBool(b, s.world.task[0])
	b = append(b, '\n')
	b = append(b, "world.task[1]="...)
	b = strconv.AppendBool(b, s.world.task[1])
	b = append(b, '\n')
	b = append(b, "world.task[2]="...)
	b = strconv.AppendBool(b, s.world.task[2])
	b = append(b, '\n')
	b = append(b, "world.goal[0]="...)
	b = strconv.AppendBool(b, s.world.goal[0])
	b = append(b, '\n')
	b = append(b, "world.goal[1]="...)
	b = strconv.AppendBool(b, s.world.goal[1])
	b = append(b, '\n')
	b = append(b, "world.goal[2]="...)
	b = strconv.AppendBool(b, s.world.goal[2])
	b = append(b, '\n')
	b = append(b, "world.wake[0]="...)
	b = strconv.AppendUint(b, uint64(s.world.wake[0]), 10)
	b = append(b, '\n')
	b = append(b, "world.wake[1]="...)
	b = strconv.AppendUint(b, uint64(s.world.wake[1]), 10)
	b = append(b, '\n')
	b = append(b, "world.wake[2]="...)
	b = strconv.AppendUint(b, uint64(s.world.wake[2]), 10)
	b = append(b, '\n')
	b = append(b, "world.resume[0].state="...)
	b = strconv.AppendUint(b, uint64(s.world.resume[0].state), 10)
	b = append(b, '\n')
	b = append(b, "world.resume[0].guard="...)
	b = strconv.AppendBool(b, s.world.resume[0].guard)
	b = append(b, '\n')
	b = append(b, "world.resume[1].state="...)
	b = strconv.AppendUint(b, uint64(s.world.resume[1].state), 10)
	b = append(b, '\n')
	b = append(b, "world.resume[1].guard="...)
	b = strconv.AppendBool(b, s.world.resume[1].guard)
	b = append(b, '\n')
	b = append(b, "world.resume[2].state="...)
	b = strconv.AppendUint(b, uint64(s.world.resume[2].state), 10)
	b = append(b, '\n')
	b = append(b, "world.resume[2].guard="...)
	b = strconv.AppendBool(b, s.world.resume[2].guard)
	b = append(b, '\n')
	b = append(b, "world.flights="...)
	appendFlight := func(f bmFlight) {
		if f.request.kind != bmReqNone {
			b = append(b, f.request.kind.String()...)
			b = append(b, '(', '0'+f.request.idx, ')', '=', '0'+byte(f.outcome), ' ')
		}
	}
	for _, f := range s.world.flights.worker {
		appendFlight(f)
	}
	for _, commits := range s.world.flights.store {
		for _, f := range commits {
			appendFlight(f)
		}
	}
	b = append(b, '\n')
	b = append(b, "world.op.kind="...)
	b = strconv.AppendUint(b, uint64(s.world.op.kind), 10)
	b = append(b, '\n')
	b = append(b, "world.op.phase="...)
	b = strconv.AppendUint(b, uint64(s.world.op.phase), 10)
	b = append(b, '\n')
	b = append(b, "world.op.holdsGate="...)
	b = strconv.AppendBool(b, s.world.op.holdsGate)
	b = append(b, '\n')
	b = append(b, "world.op.requester="...)
	b = strconv.AppendUint(b, uint64(s.world.op.requester), 10)
	b = append(b, '\n')
	b = append(b, "world.op.targets[0]="...)
	b = strconv.AppendUint(b, uint64(s.world.op.targets[0]), 10)
	b = append(b, '\n')
	b = append(b, "world.op.targets[1]="...)
	b = strconv.AppendUint(b, uint64(s.world.op.targets[1]), 10)
	b = append(b, '\n')
	b = append(b, "world.op.targets[2]="...)
	b = strconv.AppendUint(b, uint64(s.world.op.targets[2]), 10)
	b = append(b, '\n')
	b = append(b, "world.op.count="...)
	b = strconv.AppendUint(b, uint64(s.world.op.count), 10)
	b = append(b, '\n')
	b = append(b, "world.op.cursor="...)
	b = strconv.AppendUint(b, uint64(s.world.op.cursor), 10)
	b = append(b, '\n')
	b = append(b, "world.op.recs[0].some="...)
	b = strconv.AppendBool(b, s.world.op.recs[0].some)
	b = append(b, '\n')
	b = append(b, "world.op.recs[0].state="...)
	b = strconv.AppendQuote(b, string(s.world.op.recs[0].state))
	b = append(b, '\n')
	b = append(b, "world.op.recs[0].hasTarget="...)
	b = strconv.AppendBool(b, s.world.op.recs[0].hasTarget)
	b = append(b, '\n')
	b = append(b, "world.op.recs[1].some="...)
	b = strconv.AppendBool(b, s.world.op.recs[1].some)
	b = append(b, '\n')
	b = append(b, "world.op.recs[1].state="...)
	b = strconv.AppendQuote(b, string(s.world.op.recs[1].state))
	b = append(b, '\n')
	b = append(b, "world.op.recs[1].hasTarget="...)
	b = strconv.AppendBool(b, s.world.op.recs[1].hasTarget)
	b = append(b, '\n')
	b = append(b, "world.op.recs[2].some="...)
	b = strconv.AppendBool(b, s.world.op.recs[2].some)
	b = append(b, '\n')
	b = append(b, "world.op.recs[2].state="...)
	b = strconv.AppendQuote(b, string(s.world.op.recs[2].state))
	b = append(b, '\n')
	b = append(b, "world.op.recs[2].hasTarget="...)
	b = strconv.AppendBool(b, s.world.op.recs[2].hasTarget)
	b = append(b, '\n')
	b = append(b, "world.op.enumerated[0]="...)
	b = strconv.AppendBool(b, s.world.op.enumerated[0])
	b = append(b, '\n')
	b = append(b, "world.op.enumerated[1]="...)
	b = strconv.AppendBool(b, s.world.op.enumerated[1])
	b = append(b, '\n')
	b = append(b, "world.op.enumerated[2]="...)
	b = strconv.AppendBool(b, s.world.op.enumerated[2])
	b = append(b, '\n')
	b = append(b, "world.op.guardsDropped="...)
	b = strconv.AppendBool(b, s.world.op.guardsDropped)
	b = append(b, '\n')
	b = append(b, "world.op.leased[0]="...)
	b = strconv.AppendBool(b, s.world.op.leased[0])
	b = append(b, '\n')
	b = append(b, "world.op.leased[1]="...)
	b = strconv.AppendBool(b, s.world.op.leased[1])
	b = append(b, '\n')
	b = append(b, "world.op.leased[2]="...)
	b = strconv.AppendBool(b, s.world.op.leased[2])
	b = append(b, '\n')
	b = append(b, "world.op.failed.some="...)
	b = strconv.AppendBool(b, s.world.op.failed.some)
	b = append(b, '\n')
	b = append(b, "world.op.failed.v="...)
	b = strconv.AppendUint(b, uint64(s.world.op.failed.v), 10)
	b = append(b, '\n')
	b = append(b, "world.opSome="...)
	b = strconv.AppendBool(b, s.world.opSome)
	b = append(b, '\n')
	b = append(b, "world.replacing.some="...)
	b = strconv.AppendBool(b, s.world.replacing.some)
	b = append(b, '\n')
	b = append(b, "world.replacing.session="...)
	b = strconv.AppendUint(b, uint64(s.world.replacing.session), 10)
	b = append(b, '\n')
	b = append(b, "world.replacing.phase="...)
	b = strconv.AppendUint(b, uint64(s.world.replacing.phase), 10)
	b = append(b, '\n')
	b = append(b, "world.firedDaemonCrash="...)
	b = strconv.AppendBool(b, s.world.firedDaemonCrash)
	b = append(b, '\n')
	b = append(b, "world.firedWorkerCrash="...)
	b = strconv.AppendBool(b, s.world.firedWorkerCrash)
	b = append(b, '\n')
	b = append(b, "world.lostReplies="...)
	b = strconv.AppendUint(b, uint64(s.world.lostReplies), 10)
	b = append(b, '\n')
	b = append(b, "world.resumedAfterCrash="...)
	b = strconv.AppendBool(b, s.world.resumedAfterCrash)
	b = append(b, '\n')
	b = append(b, "world.registrationOverCap="...)
	b = strconv.AppendBool(b, s.world.registrationOverCap)
	b = append(b, '\n')
	b = append(b, "world.wakeOverCap="...)
	b = strconv.AppendBool(b, s.world.wakeOverCap)
	b = append(b, '\n')
	b = append(b, "world.woken="...)
	b = strconv.AppendBool(b, s.world.woken)
	b = append(b, '\n')
	b = append(b, "world.shapeConflict="...)
	b = strconv.AppendBool(b, s.world.shapeConflict)
	b = append(b, '\n')
	b = append(b, "world.registeredDuringUpgrade="...)
	b = strconv.AppendBool(b, s.world.registeredDuringUpgrade)
	b = append(b, '\n')
	b = append(b, "world.refusedOracle="...)
	b = strconv.AppendBool(b, s.world.refusedOracle)
	b = append(b, '\n')
	b = append(b, "world.refusedUpgrade="...)
	b = strconv.AppendBool(b, s.world.refusedUpgrade)
	b = append(b, '\n')
	b = append(b, "budget.crash="...)
	b = strconv.AppendUint(b, uint64(s.budget.crash), 10)
	b = append(b, '\n')
	b = append(b, "budget.workerCrash="...)
	b = strconv.AppendUint(b, uint64(s.budget.workerCrash), 10)
	b = append(b, '\n')
	b = append(b, "budget.regs="...)
	b = strconv.AppendUint(b, uint64(s.budget.regs), 10)
	b = append(b, '\n')
	b = append(b, "budget.wakes="...)
	b = strconv.AppendUint(b, uint64(s.budget.wakes), 10)
	b = append(b, '\n')
	b = append(b, "budget.parks="...)
	b = strconv.AppendUint(b, uint64(s.budget.parks), 10)
	b = append(b, '\n')
	b = append(b, "budget.prompts="...)
	b = strconv.AppendUint(b, uint64(s.budget.prompts), 10)
	b = append(b, '\n')
	b = append(b, "budget.ops="...)
	b = strconv.AppendUint(b, uint64(s.budget.ops), 10)
	b = append(b, '\n')
	b = append(b, "budget.replace="...)
	b = strconv.AppendUint(b, uint64(s.budget.replace), 10)
	b = append(b, '\n')
	b = append(b, "budget.resume="...)
	b = strconv.AppendUint(b, uint64(s.budget.resume), 10)
	b = append(b, '\n')
	b = append(b, "budget.disconnect="...)
	b = strconv.AppendUint(b, uint64(s.budget.disconnect), 10)
	b = append(b, '\n')
	b = append(b, "budget.upgrades="...)
	b = strconv.AppendUint(b, uint64(s.budget.upgrades), 10)
	b = append(b, '\n')
	b = append(b, "budget.lost="...)
	b = strconv.AppendUint(b, uint64(s.budget.lost), 10)
	b = append(b, '\n')
	b = append(b, "budget.connDrop="...)
	b = strconv.AppendUint(b, uint64(s.budget.connDrop), 10)
	b = append(b, '\n')
	return string(b)
}

// bmEditFenced: while a repair edits, every active member of the workspace is
// held still: its foreground admission is held by the repair, it is leased,
// parked or has no live worker, and none runs a turn.
func bmEditFenced(s bmState) bool {
	if !s.world.opSome {
		return true
	}
	op := &s.world.op
	if op.kind != bmEditRepair || op.phase != bmPhaseEditing {
		return true
	}
	for index := 0; index < bmN; index++ {
		slot := s.store.rec[index]
		if !slot.some || !slot.rec.state.IsActive() {
			continue
		}
		w := &s.world
		if !(w.adm[index] == bmAdmEdit &&
			(w.lease[index] || slot.rec.state == SessionStateParked || !w.alive[index]) &&
			!w.turn[index]) {
			return false
		}
	}
	return true
}

// bmSettled: nothing is held: the gate is free, no operation runs, every
// admission is free and no lease survives.
func bmSettled(s bmState) bool {
	w := &s.world
	for _, reg := range w.regs {
		if reg.kind != bmRegFree {
			return false
		}
	}
	for index := 0; index < bmN; index++ {
		if w.adm[index] != bmAdmFree || w.lease[index] || w.held[index] || w.dropped[index] ||
			w.resume[index].state != bmResumeOff || w.wake[index] != bmWakeOff || s.store.leaseMarker[index] {
			return false
		}
	}
	return w.readers == 0 && !w.writer && !w.opSome && !w.replacing.some && w.flights == (bmFlights{}) && !s.store.upgrading
}

// bmLostBit: one bit per request kind and outcome, set when a reply of that
// kind is lost on the way to its caller.
func bmLostBit(request bmRequest, outcome bmOutcome) uint16 {
	return 1 << (2*(request.kind-1) + bmRequestKind(outcome))
}

type bmProperty struct {
	Name      string
	invariant bool
	condition func(bmState) bool
}

func bmInvariant(name string, condition func(bmState) bool) bmProperty {
	return bmProperty{name, true, condition}
}

func bmReachable(name string, condition func(bmState) bool) bmProperty {
	return bmProperty{name, false, condition}
}

func (m *bmBorrow) terminal(s bmState) bool {
	for _, action := range m.Actions(s) {
		if _, ok := m.NextState(s, action); ok {
			return false
		}
	}
	for i := range bmN {
		for range (bmConnection{m, i}).Moves(s) {
			return false
		}
	}
	return true
}

// Each worker can apply its release and deliver or lose its reply in either
// order relative to its siblings. The daemon joins them in complete.
type bmConnection struct {
	model   *bmBorrow
	session int
}

func (c bmConnection) Name() string { return "connection " + bmID(c.session) }

func (c bmConnection) Moves(s bmState) iter.Seq2[string, bmState] {
	i := c.session
	w := &s.world
	flight := w.flights.worker[i]
	if w.op.phase == bmPhaseReleasing && w.op.leased[i] && flight.request.kind == bmReqNone {
		return func(yield func(string, bmState) bool) {
			next := s
			outcome := bmOutcomeRefused
			if w.lease[i] {
				bmDropLease(&next.world, i)
				outcome = bmOutcomeDone
			}
			bmSend(&next.world, bmRequest{kind: bmReqRelease, idx: bmU8(i)}, outcome)
			yield("Release", next)
		}
	}
	return c.model.moves(s, flight.replies(nil, s.budget))
}

func (m *bmBorrow) Name() string { return "borrow" }

func (m *bmBorrow) Moves(s bmState) iter.Seq2[string, bmState] {
	return m.moves(s, m.Actions(s))
}

func (m *bmBorrow) moves(s bmState, actions []bmAction) iter.Seq2[string, bmState] {
	return func(yield func(string, bmState) bool) {
		for _, action := range actions {
			next, ok := m.NextState(s, action)
			if ok && !yield(action.String(), next) {
				return
			}
		}
	}
}

func (m *bmBorrow) Properties() []bmProperty {
	regCommitted := func(s bmState) bool {
		for _, reg := range s.world.regs {
			if (reg.kind == bmRegSent && reg.slot.some) || reg.kind == bmRegReplied {
				return true
			}
		}
		return false
	}
	activeRepairPhase := func(op *bmOp) bool {
		return op.kind == bmEditRepair &&
			(op.phase == bmPhaseAdmitting || op.phase == bmPhaseLeasing || op.phase == bmPhaseEditing)
	}
	lostWitness := func(name string, request bmRequest, outcome bmOutcome) bmProperty {
		return bmReachable(name, func(s bmState) bool {
			return s.world.lostReplies&bmLostBit(request, outcome) != 0
		})
	}
	oracleLive := func(s bmState) int {
		count := 0
		for index := 1; index < bmN; index++ {
			slot := s.store.rec[index]
			if slot.some && slot.rec.kind == SubagentKindOracle && slot.rec.state.CanReceiveChildWork() {
				count++
			}
		}
		return count
	}
	all := []bmProperty{
		bmInvariant("registration_excluded_from_repair", func(s bmState) bool {
			if !s.world.opSome || !activeRepairPhase(&s.world.op) {
				return true
			}
			op := &s.world.op
			for index := 1; index < bmN; index++ {
				slot := s.store.rec[index]
				if slot.some && slot.rec.state.IsActive() && !op.enumerated[index] && index != int(op.requester) {
					return false
				}
			}
			return true
		}),
		// The fence set is the workspace owner and every active sibling,
		// whichever session the repair was asked for.
		bmInvariant("repair_fence_set_is_owner_and_siblings", func(s bmState) bool {
			if !s.world.opSome || !activeRepairPhase(&s.world.op) {
				return true
			}
			op := &s.world.op
			for index := 0; index < bmN; index++ {
				if index == int(op.requester) {
					continue
				}
				slot := s.store.rec[index]
				if !slot.some || !slot.rec.state.IsActive() {
					continue
				}
				if !slices.Contains(op.targets[:op.count], bmU8(index)) {
					return false
				}
			}
			return true
		}),
		bmInvariant("no_edit_while_registering", func(s bmState) bool {
			return !s.world.opSome || s.world.op.kind != bmEditRepair || s.world.op.phase != bmPhaseEditing ||
				s.world.readers == 0
		}),
		bmInvariant("repair_fences_checkout", bmEditFenced),
		bmInvariant("upload_fences_its_target", func(s bmState) bool {
			w := &s.world
			if !w.opSome || w.op.kind != bmEditUpload || w.op.phase != bmPhaseEditing {
				return true
			}
			target := int(w.op.targets[0])
			// Fenced by its barrier, or by having no worker; the admission
			// keeps a restarted worker from starting until the write ends.
			return w.adm[target] == bmAdmEdit && (w.lease[target] || !w.alive[target]) && !w.turn[target]
		}),
		// A lease the daemon knows it holds keeps the session's admission.
		bmInvariant("lease_implies_admission", func(s bmState) bool {
			for index := 0; index < bmN; index++ {
				if s.world.held[index] && s.world.adm[index] != bmAdmEdit && s.world.adm[index] != bmAdmReplace {
					return false
				}
			}
			return true
		}),
		// A barrier the daemon does not hold (its reply was lost) stays only
		// until the daemon drops the connection and the worker cancels it: it
		// is never forgotten.
		bmInvariant("orphaned_barrier_is_cancelled", func(s bmState) bool {
			w := &s.world
			for index := 0; index < bmN; index++ {
				indexU8 := bmU8(index)
				if !w.lease[index] || w.held[index] || w.dropped[index] ||
					(w.opSome && w.op.failed.some && w.op.failed.v == indexU8) {
					continue
				}
				flight := w.flights.worker[index]
				inFlight := flight.request.kind == bmReqGrant && flight.outcome == bmOutcomeDone
				if inFlight || (w.replacing.some && int(w.replacing.session) == index &&
					(w.replacing.phase == bmRepGranted || w.replacing.phase == bmRepBootstrapped ||
						w.replacing.phase == bmRepConfirming || w.replacing.phase == bmRepFailed)) {
					continue
				}
				return false
			}
			return true
		}),
		bmInvariant("lease_only_when_quiet", func(s bmState) bool {
			for index := 0; index < bmN; index++ {
				if s.world.lease[index] && (s.world.turn[index] || s.world.task[index]) {
					return false
				}
			}
			return true
		}),
		bmInvariant("no_durable_lease", func(s bmState) bool {
			return s.world.opSome || !slices.Contains(s.store.leaseMarker[:], true)
		}),
		bmInvariant("registration_within_cap", func(s bmState) bool { return !s.world.registrationOverCap }),
		bmInvariant("one_live_oracle", func(s bmState) bool { return oracleLive(s) <= 1 }),
		bmInvariant("no_registration_during_upgrade", func(s bmState) bool { return !s.world.registeredDuringUpgrade }),
		bmInvariant("wake_within_cap", func(s bmState) bool { return !s.world.wakeOverCap }),
		bmInvariant("provisioning_has_first_prompt", func(s bmState) bool {
			// Between the child's write and its prompt's write the
			// registration is still in flight; once it is not, the child has
			// its prompt or does not exist.
			if regCommitted(s) {
				return true
			}
			for index := 1; index < bmN; index++ {
				slot := s.store.rec[index]
				if slot.some && slot.rec.state == SessionStateProvisioning && !slot.rec.prompt {
					return false
				}
			}
			return true
		}),
		bmInvariant("confirm_keeps_barrier", func(s bmState) bool { return !s.world.shapeConflict }),
		bmInvariant("idle_verdicts_agree", func(s bmState) bool {
			for index := 0; index < bmN; index++ {
				facts := m.facts(&s.world, index)
				context := NewIdleContext(m.harness, WorkerReplacementOther)
				verdict := IdleFor(&facts, &context)
				if verdict.IsIdle() != SafeToReplaceFor(&facts, m.harness, WorkerReplacementOther) ||
					verdict.IsIdle() != (len(ReplacementBlockers(&facts, m.harness, WorkerReplacementOther)) == 0) {
					return false
				}
			}
			return true
		}),
		bmInvariant("borrow_settles", func(s bmState) bool {
			return !m.terminal(s) || bmSettled(s)
		}),
		bmReachable("upload_notices_a_lost_barrier", func(s bmState) bool {
			w := &s.world
			target := slices.Index(w.op.leased[:], true)
			return w.op.kind == bmEditUpload && w.op.phase == bmPhaseReleasing && target >= 0 &&
				!w.lease[target] && w.flights.worker[target].request.kind != bmReqRelease
		}),
		bmReachable("confirmation_in_flight", func(s bmState) bool {
			r := s.world.replacing
			f := s.world.flights.worker[r.session]
			return r.phase == bmRepConfirming && f.request.kind == bmReqReplaceGrant && f.outcome == bmOutcomeDone
		}),
		bmReachable("worker_crash_before_confirmation", func(s bmState) bool {
			r := s.world.replacing
			return r.phase == bmRepBootstrapped && !s.world.alive[r.session]
		}),
		bmReachable("partial_repair_release", func(s bmState) bool {
			w := &s.world
			if w.op.kind != bmEditRepair || w.op.phase != bmPhaseReleasing {
				return false
			}
			released, fenced := false, false
			for i, f := range w.flights.worker {
				released = released || (f.request.kind == bmReqRelease && f.outcome == bmOutcomeDone && !w.lease[i])
				fenced = fenced || (w.op.leased[i] && w.lease[i])
			}
			return released && fenced
		}),
		bmReachable("concurrent_release_replies", func(s bmState) bool {
			pending := 0
			for _, f := range s.world.flights.worker {
				if f.request.kind == bmReqRelease {
					pending++
				}
			}
			return pending > 1
		}),
		lostWitness("reply_lost_bootstrap", bmRequest{kind: bmReqReplaceBootstrap}, bmOutcomeDone),
		lostWitness("refusal_lost_bootstrap", bmRequest{kind: bmReqReplaceBootstrap}, bmOutcomeRefused),
		lostWitness("reply_lost_grant", bmRequest{kind: bmReqGrant}, bmOutcomeDone),
		lostWitness("reply_lost_release", bmRequest{kind: bmReqRelease}, bmOutcomeDone),
		lostWitness("reply_lost_replace_grant", bmRequest{kind: bmReqReplaceGrant}, bmOutcomeDone),
		lostWitness("reply_lost_replace_release", bmRequest{kind: bmReqReplaceRelease}, bmOutcomeDone),
		lostWitness("reply_lost_register", bmRequest{kind: bmReqRegister}, bmOutcomeDone),
		lostWitness("reply_lost_wake", bmRequest{kind: bmReqWake}, bmOutcomeDone),
		lostWitness("reply_lost_resume", bmRequest{kind: bmReqResume}, bmOutcomeDone),
		lostWitness("refusal_lost_release", bmRequest{kind: bmReqRelease}, bmOutcomeRefused),
		lostWitness("refusal_lost_grant", bmRequest{kind: bmReqGrant}, bmOutcomeRefused),
		lostWitness("refusal_lost_replace_grant", bmRequest{kind: bmReqReplaceGrant}, bmOutcomeRefused),
		lostWitness("refusal_lost_register", bmRequest{kind: bmReqRegister}, bmOutcomeRefused),
		lostWitness("refusal_lost_wake", bmRequest{kind: bmReqWake}, bmOutcomeRefused),
		bmReachable("daemon_crash_fired", func(s bmState) bool { return s.world.firedDaemonCrash }),
		bmReachable("worker_crash_fired", func(s bmState) bool { return s.world.firedWorkerCrash }),
		bmReachable("interrupted_turn_resumes", func(s bmState) bool { return s.world.resumedAfterCrash }),
		bmReachable("lost_reply_leaves_a_barrier", func(s bmState) bool {
			w := &s.world
			for index := 0; index < bmN; index++ {
				if w.lease[index] && !w.held[index] && w.opSome && w.op.failed.some {
					return true
				}
			}
			return false
		}),
		bmReachable("oracle_registration_refused", func(s bmState) bool { return s.world.refusedOracle }),
		bmReachable("upgrade_registration_refused", func(s bmState) bool { return s.world.refusedUpgrade }),
		bmReachable("goal_session_is_leasable", func(s bmState) bool {
			for index := 0; index < bmN; index++ {
				if s.world.lease[index] && s.world.goal[index] {
					return true
				}
			}
			return false
		}),
		bmReachable("repair_edits", func(s bmState) bool {
			return s.world.opSome && s.world.op.kind == bmEditRepair && s.world.op.phase == bmPhaseEditing
		}),
		bmReachable("repair_on_a_borrower_edits", func(s bmState) bool {
			return s.world.opSome && s.world.op.kind == bmEditRepair && s.world.op.phase == bmPhaseEditing &&
				s.world.op.requester != 0
		}),
		bmReachable("repair_leases_a_borrower", func(s bmState) bool {
			if !s.world.opSome || s.world.op.kind != bmEditRepair || s.world.op.phase != bmPhaseEditing {
				return false
			}
			for index := 1; index < bmN; index++ {
				if s.world.lease[index] {
					return true
				}
			}
			return false
		}),
		bmReachable("repair_edits_with_a_parked_borrower", func(s bmState) bool {
			if !s.world.opSome || s.world.op.kind != bmEditRepair || s.world.op.phase != bmPhaseEditing {
				return false
			}
			for index := 1; index < bmN; index++ {
				if s.store.rec[index].some && s.store.rec[index].rec.state == SessionStateParked {
					return true
				}
			}
			return false
		}),
		bmReachable("registration_commits", regCommitted),
		bmReachable("prompt_queues_behind_barrier", func(s bmState) bool {
			return slices.Contains(s.world.queued[:], true)
		}),
		bmReachable("wake_commits", func(s bmState) bool { return s.world.woken }),
		bmReachable("upload_writes", func(s bmState) bool {
			return s.world.opSome && s.world.op.kind == bmEditUpload && s.world.op.phase == bmPhaseEditing
		}),
	}
	var wanted []string
	switch m.mutant {
	case bmMutantNone:
		return all
	case bmMutantNoRegistrationGate:
		wanted = []string{"registration_excluded_from_repair", "no_edit_while_registering"}
	case bmMutantReviewerBypassesGate:
		wanted = []string{"registration_excluded_from_repair"}
	case bmMutantErroredBorrowerQuiescent, bmMutantRecordReadBeforeAdmission, bmMutantRepairIgnoresBorrowers,
		bmMutantVerdictInsteadOfLease, bmMutantGuardsDroppedOnDisconnect:
		wanted = []string{"repair_fences_checkout"}
	case bmMutantFenceFromRequester:
		wanted = []string{"repair_fence_set_is_owner_and_siblings"}
	case bmMutantLeaseMarkerSurvivesCrash:
		wanted = []string{"no_durable_lease"}
	case bmMutantSplitRegistration:
		wanted = []string{"provisioning_has_first_prompt"}
	case bmMutantCapCheckedBeforeWrite:
		wanted = []string{"registration_within_cap"}
	case bmMutantIdleGoalIsWork:
		wanted = []string{"goal_session_is_leasable"}
	case bmMutantNativeTaskIgnored:
		wanted = []string{"lease_only_when_quiet"}
	case bmMutantConfirmWithFreshBarrier:
		wanted = []string{"confirm_keeps_barrier"}
	case bmMutantOracleRuleDropped:
		wanted = []string{"one_live_oracle"}
	case bmMutantResumeSkipsGate, bmMutantResumeReleasesGuardEarly:
		wanted = []string{"registration_excluded_from_repair"}
	case bmMutantAbortSkipsRelease, bmMutantFirstReleaseEndsRepair:
		wanted = []string{"lease_implies_admission", "borrow_settles"}
	case bmMutantLostReplyKeepsConnection:
		wanted = []string{"orphaned_barrier_is_cancelled", "borrow_settles"}
	case bmMutantUploadSkipsLease:
		wanted = []string{"upload_fences_its_target"}
	case bmMutantUpgradeFenceDropped:
		wanted = []string{"no_registration_during_upgrade"}
	default:
		panic("unclassified borrow mutant")
	}
	var kept []bmProperty
	for _, p := range all {
		if slices.Contains(wanted, p.Name) {
			kept = append(kept, p)
		}
	}
	return kept
}

// bmRestartRecovery is what the worker's journal leaves to run after a
// restart, decided by the relay's own recovery: DispatchRecover picks the
// in-flight prompt, DispatchStep interrupts it with reason WorkerRestarted
// (which queues a restart continuation at the front of the queue), the
// observation is applied to the snapshot, and ApplySessionRestarted settles
// the rest. It returns whether a command is left queued, which the worker
// starts as soon as no barrier holds it back.
func bmRestartRecovery(inFlight, queued bool) bool {
	snapshot := NewRelaySnapshot("model")
	add := func(id string, state RelayDispatchState, ordinal uint64) {
		snapshot.Dispatches[id] = RelayDispatchRecord{
			Command: RelayCommandPrompt{Prompt: assessmentText("work")},
			State:   state,
		}
		snapshot.HandledCommands[id] = HandledRelayCommand{AcceptedOrdinal: ordinal}
	}
	if inFlight {
		add("turn", RelayDispatchStateInFlight, 1)
	}
	if queued {
		add("queued", RelayDispatchStateQueued, 2)
		snapshot.QueuedPrompts = append(snapshot.QueuedPrompts, QueuedRelayPrompt{CommandID: "queued", CreatedAtMs: 0})
	}
	snapshot.LatestOrdinal = 2
	machine, effects := DispatchRecover(DispatchSnapshotOwned(DeepClone(snapshot)))
	recovery, ok := effects[len(effects)-1].(DispatchEffectRecoveryCommands)
	if !ok {
		panic("recovery lists the in-flight commands")
	}
	for _, id := range recovery.CommandIDs {
		DispatchStep(&machine, DispatchEventRecoverCommand{CommandID: id})
		interrupted := DispatchStep(&machine, DispatchEventInterrupt{
			CommandID: id,
			Reason:    OutcomeReasonWorkerRestarted,
			Message:   "worker restarted",
		})
		last, ok := interrupted[len(interrupted)-1].(DispatchEffectInterrupted)
		if !ok || last.Err != nil {
			panic("recovery interrupts the command")
		}
		record, ok := last.Decision.(InterruptDecisionRecord)
		if !ok {
			panic("recovery interrupts the command")
		}
		stateful, ok := RelayObservationStateful(record.Observation)
		if !ok {
			panic("a stateful observation")
		}
		ordinal := snapshot.LatestOrdinal + 1
		if err := snapshot.ApplyStatefulObservation(stateful, ordinal, 0, "digest"); err != nil {
			panic(fmt.Sprintf("the interruption applies: %v", err))
		}
		snapshot.AdvanceFrontier(ordinal, "digest")
	}
	snapshot.ApplySessionRestarted()
	return len(snapshot.QueuedPrompts) != 0
}

// bmKnownDefects are properties that production does not satisfy yet; each
// has a known-defect test below and a variant that fixes it.
var bmKnownDefects = []string{"wake_within_cap"}

// bmRequiredWitnesses are the reachability witnesses a scenario must reach,
// besides the three faults every scenario must fire. A scenario that silently
// disables one of them fails its own test.
func bmRequiredWitnesses(name string) []string {
	switch name {
	case "gate":
		return []string{"registration_commits", "lost_reply_leaves_a_barrier"}
	case "registration":
		return []string{"registration_commits", "oracle_registration_refused", "upgrade_registration_refused"}
	case "errored":
		return []string{"registration_commits", "lost_reply_leaves_a_barrier"}
	case "fence":
		return []string{
			"interrupted_turn_resumes",
			"confirmation_in_flight",
			"worker_crash_before_confirmation",
			"partial_repair_release",
			"concurrent_release_replies",
			"repair_edits",
			"repair_on_a_borrower_edits",
			"repair_leases_a_borrower",
			"repair_edits_with_a_parked_borrower",
			"prompt_queues_behind_barrier",
			"goal_session_is_leasable",
			"wake_commits",
			"lost_reply_leaves_a_barrier",
		}
	case "cap":
		return []string{"registration_commits", "wake_commits"}
	case "upload":
		return []string{"upload_writes", "upload_notices_a_lost_barrier", "lost_reply_leaves_a_barrier"}
	}
	return nil
}

// faultWitnesses are the fault witnesses this scenario must reach, derived
// from what it can do: both crashes, a lost reply for each kind of request it
// can send, and a lost refusal for each kind that can be refused. Adding a
// request to a scenario's budget adds its witness.
func (m *bmBorrow) faultWitnesses() []string {
	b := &m.budget
	anyInit := func(state SessionState) bool {
		for _, slots := range m.init {
			for _, slot := range slots {
				if slot.some && slot.rec.state == state {
					return true
				}
			}
		}
		return false
	}
	witnesses := []string{"daemon_crash_fired", "worker_crash_fired"}
	if b.ops > 0 {
		witnesses = append(witnesses, "reply_lost_grant", "reply_lost_release", "refusal_lost_release")
		if b.prompts > 0 {
			witnesses = append(witnesses, "refusal_lost_grant")
		}
	}
	if b.replace > 0 {
		witnesses = append(witnesses, "reply_lost_replace_grant", "reply_lost_replace_release")
		if m.goalSlot >= 0 {
			witnesses = append(witnesses, "reply_lost_bootstrap")
			if b.prompts > 0 {
				witnesses = append(witnesses, "refusal_lost_bootstrap")
			}
		}
		if b.prompts > 0 {
			witnesses = append(witnesses, "refusal_lost_replace_grant")
		}
	}
	if b.regs > 0 {
		freeSlot, full := false, false
		for _, slots := range m.init {
			if !slots[0].some || !slots[1].some {
				freeSlot = true
			}
			if slots[0].some && slots[1].some {
				full = true
			}
		}
		if freeSlot {
			witnesses = append(witnesses, "reply_lost_register")
		}
		// A full workspace, a second oracle, or an upgrade refuses.
		if full || (b.regs >= 2 && slices.Contains(m.kinds, SubagentKindOracle)) || b.upgrades > 0 {
			witnesses = append(witnesses, "refusal_lost_register")
		}
	}
	// A wake needs a parked child and room under the cap.
	wakeable := false
	for _, slots := range m.init {
		parked, live := false, 0
		for _, slot := range slots {
			if !slot.some {
				continue
			}
			if slot.rec.state == SessionStateParked {
				parked = true
			}
			if slot.rec.state.HasLiveWorker() {
				live++
			}
		}
		if parked && live < m.cap {
			wakeable = true
		}
	}
	if b.wakes > 0 && wakeable {
		witnesses = append(witnesses, "reply_lost_wake")
		if b.upgrades > 0 {
			witnesses = append(witnesses, "refusal_lost_wake")
		}
	}
	if m.resumeReachable && b.resume > 0 && anyInit(SessionStateStopped) {
		witnesses = append(witnesses, "reply_lost_resume")
	}
	return witnesses
}

func bmSystem(model *bmBorrow) *modelcheck.System[bmState] {
	sys := modelcheck.New(model.InitStates()...).Actor(model)
	for i := range bmN {
		sys.Actor(bmConnection{model, i})
	}
	for _, property := range model.Properties() {
		p := property
		if p.invariant {
			sys.Invariant(p.Name, func(s bmState) error {
				if !p.condition(s) {
					return fmt.Errorf("invariant failed")
				}
				return nil
			})
		} else {
			sys.Reachable(p.Name, p.condition)
		}
	}
	return sys
}

func bmRun(model *bmBorrow) modelcheck.Result[bmState] {
	return bmSystem(model).Explore(modelcheck.Options{})
}

func bmFind(model *bmBorrow, property string) modelcheck.Result[bmState] {
	return bmSystem(model).Explore(modelcheck.Options{StopOnProperty: property})
}

func bmAssertViolation(t *testing.T, res modelcheck.Result[bmState], name string) {
	t.Helper()
	if v, ok := res.Violation(name); ok {
		t.Logf("%s", modelcheck.FormatViolation(v))
	} else {
		t.Errorf("expected violation %s (truncated=%v)", name, res.Truncated)
	}
}

func bmAssertNoViolation(t *testing.T, res modelcheck.Result[bmState], name string) {
	t.Helper()
	if v, ok := res.Violation(name); ok {
		t.Errorf("%s", modelcheck.FormatViolation(v))
	}
	if res.Truncated {
		t.Errorf("exploration truncated while checking %s", name)
	}
}

// bmCheckScenario: every property holds on one scenario, except the known
// defect (the wake cap race), and the scenario reaches its witnesses and
// fires every fault.
func bmCheckScenario(t *testing.T, name string, scenario bmScenario) {
	t.Helper()
	started := time.Now()
	model := scenario(bmMutantNone)

	properties := model.Properties()
	faults := model.faultWitnesses()
	checker := bmSystem(model).Acyclic("acyclic").Explore(modelcheck.Options{})
	bmAssertNoViolation(t, checker, "acyclic")
	for _, property := range properties {
		if property.invariant && !slices.Contains(bmKnownDefects, property.Name) {
			bmAssertNoViolation(t, checker, property.Name)
		}
	}
	for _, witness := range append(faults, bmRequiredWitnesses(name)...) {
		if _, ok := checker.Witness(witness); !ok {
			t.Errorf("scenario %s never reaches %s", name, witness)
		}
	}
	t.Logf("%s: %d states, %d unique, %v", name, checker.Edges, checker.States, time.Since(started))
}

// The model relies on the relay's recovery leaving an interrupted turn as a
// queued continuation. If that changes, the model must change with it.
func TestARestartLeavesAnInterruptedTurnQueued(t *testing.T) {
	t.Parallel()
	if !bmRestartRecovery(true, false) {
		t.Error("an interrupted turn is not left queued")
	}
	if !bmRestartRecovery(false, true) {
		t.Error("a queued command is not left queued")
	}
	if bmRestartRecovery(false, false) {
		t.Error("nothing in the journal leaves a command queued")
	}
}

// No scenario or test can turn a fault off: the model refuses to start.
func TestAModelWithAFaultOffIsRefused(t *testing.T) {
	t.Parallel()
	model := bmGate(bmMutantNone)
	model.budget.lost = 0
	defer func() {
		message, _ := recover().(string)
		if !strings.Contains(message, "may not disable a fault") {
			t.Errorf("InitStates panicked with %q, want a refusal to disable a fault", message)
		}
	}()
	model.InitStates()
	t.Error("InitStates accepted a model with a fault off")
}

func TestBorrowMachineRegistrationScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "registration", bmRegistration)
}

func TestBorrowMachineGateScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "gate", bmGate)
}

func TestBorrowMachineFenceScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "fence", bmRepairScenario)
}

func TestBorrowMachineErroredScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "errored", bmErrored)
}

func TestBorrowMachineCapScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "cap", bmCap)
}

func TestBorrowMachineUploadScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "upload", bmUpload)
}

func TestBorrowMachineResumeScenario(t *testing.T) {
	t.Parallel()
	bmCheckScenario(t, "resume", bmResume)
}

// Isolate partial acquisition and release with just two live connections.
func bmTwoLeases(mutant bmMutant) *bmBorrow {
	return bmNewScenario(mutant, []bmSlots{{bmSomeRec(bmRecOf(SessionStateRunning, SubagentKindWorker)), {}}},
		func(b *bmBudget) { b.ops = 1 })
}

// One mutant per catalogued defect that a pure decision can express. Each
// runs on the smallest scenario that can show it.
func TestBorrowMachineMutants(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mutant   bmMutant
		scenario bmScenario
		property string
	}{
		{bmMutantNoRegistrationGate, bmGate, "registration_excluded_from_repair"},
		{bmMutantNoRegistrationGate, bmGate, "no_edit_while_registering"},
		{bmMutantReviewerBypassesGate, bmGate, "registration_excluded_from_repair"},
		{bmMutantErroredBorrowerQuiescent, bmErrored, "repair_fences_checkout"},
		{bmMutantRecordReadBeforeAdmission, bmRepairScenario, "repair_fences_checkout"},
		{bmMutantRepairIgnoresBorrowers, bmRepairScenario, "repair_fences_checkout"},
		{bmMutantFenceFromRequester, bmRepairScenario, "repair_fence_set_is_owner_and_siblings"},
		{bmMutantAbortSkipsRelease, bmTwoLeases, "lease_implies_admission"},
		{bmMutantFirstReleaseEndsRepair, bmTwoLeases, "lease_implies_admission"},
		{bmMutantLostReplyKeepsConnection, bmRepairScenario, "orphaned_barrier_is_cancelled"},
		{bmMutantAbortSkipsRelease, bmTwoLeases, "borrow_settles"},
		{bmMutantUploadSkipsLease, bmUpload, "upload_fences_its_target"},
		{bmMutantVerdictInsteadOfLease, bmRepairScenario, "repair_fences_checkout"},
		{bmMutantLeaseMarkerSurvivesCrash, bmRepairScenario, "no_durable_lease"},
		{bmMutantSplitRegistration, bmGate, "provisioning_has_first_prompt"},
		{bmMutantCapCheckedBeforeWrite, bmCap, "registration_within_cap"},
		{bmMutantNativeTaskIgnored, bmRepairScenario, "lease_only_when_quiet"},
		{bmMutantConfirmWithFreshBarrier, bmRepairScenario, "confirm_keeps_barrier"},
		{bmMutantOracleRuleDropped, bmRegistration, "one_live_oracle"},
		{bmMutantResumeReleasesGuardEarly, bmResume, "registration_excluded_from_repair"},
		{bmMutantResumeSkipsGate, bmResume, "registration_excluded_from_repair"},
		{bmMutantUpgradeFenceDropped, bmRegistration, "no_registration_during_upgrade"},
	} {
		checker := bmFind(c.scenario(c.mutant), c.property)
		bmAssertViolation(t, checker, c.property)
	}
}

// 95d83357d: the request owns the guards; a disconnect drops them while the
// edit still runs.
func TestGuardsDroppedOnDisconnectMutant(t *testing.T) {
	t.Parallel()
	model := bmRepairScenario(bmMutantGuardsDroppedOnDisconnect)
	model.budget.disconnect = 1
	checker := bmFind(model, "repair_fences_checkout")
	bmAssertViolation(t, checker, "repair_fences_checkout")
}

// 8043956a3: an idle goal read as work stops the session being leased. The
// property is a reachability witness, so the mutant makes it unreachable.
func TestIdleGoalIsWorkMutant(t *testing.T) {
	t.Parallel()
	mutant := bmRun(bmRepairScenario(bmMutantIdleGoalIsWork))
	if mutant.Truncated {
		t.Error("mutant exploration truncated")
	}
	bmAssertViolation(t, mutant, "goal_session_is_leasable")
	normal := bmRun(bmRepairScenario(bmMutantNone))
	if normal.Truncated {
		t.Error("normal exploration truncated")
	}
	if _, ok := normal.Witness("goal_session_is_leasable"); !ok {
		t.Error("goal session is not leasable")
	}
}

// b8d19a95f at the verdict itself, for the harness whose provider state
// matters: Antigravity with a running native task.
func TestNativeTaskMutantForAntigravity(t *testing.T) {
	t.Parallel()
	model := bmRepairScenario(bmMutantNativeTaskIgnored)
	model.harness = HarnessKindAntigravity
	checker := bmFind(model, "lease_only_when_quiet")
	bmAssertViolation(t, checker, "lease_only_when_quiet")
}

// Known defect: a wake checks the live-worker cap against a separately loaded
// snapshot, and the commit that makes the child Running does not check it
// again. Two concurrent wakes both pass. The variant that checks inside the
// commit has no counterexample.
func TestKnownDefectWakeCapRace(t *testing.T) {
	t.Parallel()
	model := bmCap(bmMutantNone)
	model.budget.regs = 0
	model.budget.parks = 0
	fixed := *model
	bmAssertViolation(t, bmFind(model, "wake_within_cap"), "wake_within_cap")
	fixed.wakeCapInCommit = true
	bmAssertNoViolation(t, bmRun(&fixed), "wake_within_cap")
}

// Known defect: a repair never looks at its leases again after it holds them.
// When a lease's connection fails while the worker lives, the worker cancels
// the barrier and starts what was queued behind it, and the repair goes on
// editing. See the report.
func TestKnownDefectConnectionDropUnfencesARepair(t *testing.T) {
	t.Parallel()
	model := bmRepairScenario(bmMutantNone)
	// Narrow the other actions, not the faults, so the counterexample reads
	// short: every fault stays on.
	model.budget.connDrop = 1
	model.budget.wakes = 0
	model.budget.replace = 0
	bmAssertViolation(t, bmFind(model, "repair_fences_checkout"), "repair_fences_checkout")
}

// The upload polls its barrier every 250 ms, so it notices a lost barrier and
// stops, but a prompt queued behind the barrier starts a turn before the poll
// runs. The window is the poll interval.
func TestKnownDefectConnectionDropOpensAWindowInAnUpload(t *testing.T) {
	t.Parallel()
	model := bmUpload(bmMutantNone)
	model.budget.connDrop = 1
	model.budget.wakes = 0
	model.budget.regs = 0
	bmAssertViolation(t, bmFind(model, "upload_fences_its_target"), "upload_fences_its_target")
}

// Deeper budgets: a repair and an upload in one run, with a registration and a
// park, in one scenario with a free slot. Rust: #[ignore = "deeper budgets;
// run with --ignored"]; it runs when MJ_RUN_IGNORED_TESTS=1 asks for it.
func TestBorrowMachineModelDeep(t *testing.T) {
	t.Parallel()
	if os.Getenv("MJ_RUN_IGNORED_TESTS") != "1" {
		t.Skip("deeper budgets; run with MJ_RUN_IGNORED_TESTS=1, as Rust's --ignored")
	}
	model := bmRepairScenario(bmMutantNone)
	model.uploads = true
	// One running borrower and a free slot; no wakes or replacements, so the
	// faults can repeat.
	model.init = []bmSlots{{bmSomeRec(bmRecOf(SessionStateRunning, SubagentKindWorker)), {}}}
	model.budget.regs = 1
	model.budget.parks = 1
	model.budget.wakes = 0
	model.budget.replace = 0
	model.budget.ops = 2
	properties := model.Properties()
	faults := model.faultWitnesses()
	checker := bmRun(model)
	for _, witness := range append(faults, "registration_commits", "upload_writes", "repair_edits") {
		if _, ok := checker.Witness(witness); !ok {
			t.Errorf("the deeper run never reaches %s", witness)
		}
	}
	for _, property := range properties {
		if property.invariant && !slices.Contains(bmKnownDefects, property.Name) {
			bmAssertNoViolation(t, checker, property.Name)
		}
	}
	t.Logf("states: %d total, %d unique", checker.Edges, checker.States)
}

func TestOracleReplacementAdmission(t *testing.T) {
	durable := WorkspaceDurable{ParentState: SessionStateRunning, LiveWorkerCap: 100, LiveOracles: []string{"older", "current"}}
	for _, test := range []struct {
		name, replaces string
		want           bool
	}{
		{"no replacement", "", false}, {"foreign", "foreign", false}, {"dead", "dead", false},
		{"current", "current", true}, {"earlier live", "older", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := AdmitRegistration(&durable, RegistrationGateOpen, Registrant{Kind: SubagentKindOracle, ReplacesOracle: test.replaces}) == nil
			if got != test.want {
				t.Fatalf("admitted = %v, want %v", got, test.want)
			}
		})
	}
}
