// Port of mj-core/src/state/borrow_machine.rs.
//
// Who may attach to, or edit, a workspace owner's shared checkout.
//
// A borrower is a sub-agent whose worker runs in its parent's container and
// edits the parent's files. Three decisions depend on the set of borrowers,
// and each used to be made by its own code from its own snapshot:
//
//   - AdmitRegistration: may a new borrower attach? One decision for the
//     registration gate, the parent's state, the container upgrade fence, the
//     one-live-oracle rule and the live-worker cap.
//   - BorrowersToFence and FenceKindOf: which borrowers must be held still
//     before the checkout is edited, and how each is held.
//   - SlotAvailable: the live-worker cap.
//
// The functions are pure. Production calls them from the controller, the
// store's registration transaction and the daemon; the model in
// borrow_machine/model.rs runs the same functions under every ordering of
// registrations, repairs, wakes, crashes and lost replies.

package core

import (
	"fmt"
	"slices"
)

// RegistrationGate is what suspend-blocker repair does to registration. The
// daemon keeps one read/write lock per workspace owner. A registration holds
// the read side from its first admission check until the child is published;
// repair holds the write side from before it enumerates borrowers until it
// has released every lease. The lock lives only in daemon memory and is lost
// on a crash, which is safe because repair's edits are idempotent and nothing
// durable says a repair is running.
type RegistrationGate int

const (
	// RegistrationGateOpen: no repair excludes registration (the caller
	// holds, or may take, the read side).
	RegistrationGateOpen RegistrationGate = iota
	// RegistrationGateRepairing: a repair holds the write side.
	RegistrationGateRepairing
)

// Member is a session that counts toward a workspace owner's borrower set or
// cap.
type Member struct {
	ID    string
	State SessionState
	// Kind is nil for a borrower with no typed sub-agent relation (a retired
	// one): it is fenced and stopped but never counted against the cap.
	Kind         *SubagentKind
	Orchestrator bool
	// Borrows: the member's worker runs in the owner's environment. An
	// orchestrator owns its own environment and is not a borrower; it counts
	// toward the cap only.
	Borrows   bool
	HasTarget bool
}

// WorkspaceDurable is what the durable store says about one workspace owner.
// The model builds this directly; production builds it with
// WorkspaceDurableOf from the committed state and, inside the registration
// transaction, from the rows it has just read.
type WorkspaceDurable struct {
	ParentState     SessionState
	ParentHasTarget bool
	// EnvironmentUpgrading: a member of the environment is recreating its
	// container.
	EnvironmentUpgrading bool
	// LiveOracles contains live single-mode oracle IDs for this parent.
	LiveOracles []string
	// Members are borrowed members and directly owned orchestrator children.
	Members []Member
	// LiveWorkerCap is the most live workers the owner may have.
	LiveWorkerCap int
}

// WorkspaceDurableOf is the workspace parentSessionID belongs to, as state
// records it. EnvironmentUpgrading is not in State; the registration write
// reads it from its own transaction and sets it.
func WorkspaceDurableOf(state *StateState, parentSessionID string, liveWorkerCap int, poolKeys map[string]struct{}) WorkspaceDurable {
	ownerID, ok := state.EnvironmentOwnerID(parentSessionID)
	if !ok {
		ownerID = parentSessionID
	}
	return WorkspaceDurableOfOwner(state, ownerID, parentSessionID, liveWorkerCap, poolKeys)
}

// WorkspaceDurableOfOwner is the same, for an explicit workspace owner.
// Suspend-blocker repair names the session it repairs as the owner.
func WorkspaceDurableOfOwner(state *StateState, ownerID, parentSessionID string, liveWorkerCap int, poolKeys map[string]struct{}) WorkspaceDurable {
	parent := state.Sessions.GetShared(parentSessionID)
	ids := state.BorrowedMembers(ownerID)
	ids = append(ids, state.DirectOwnedChildIDs(ownerID)...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	members := []Member{}
	for _, id := range ids {
		session := state.Sessions.GetShared(id)
		if session == nil {
			continue
		}
		meta := state.Subagents.GetShared(id)
		member := Member{
			State:     session.State,
			HasTarget: session.Target != nil,
			ID:        id,
		}
		if meta != nil {
			kind := meta.Kind
			member.Kind = &kind
			member.Orchestrator = meta.Orchestrator
		}
		owns, known := state.OwnsEnvironment(id)
		member.Borrows = known && !owns
		members = append(members, member)
	}
	var liveOracles []string
	for relation := range state.Subagents.Values() {
		if relation.ParentSessionID != parentSessionID || relation.Kind != SubagentKindOracle {
			continue
		}
		if _, pool := poolKeys[relation.RequestKey]; pool {
			continue
		}
		if session := state.Sessions.GetShared(relation.ChildSessionID); session != nil && session.State.CanReceiveChildWork() {
			liveOracles = append(liveOracles, relation.ChildSessionID)
		}
	}
	durable := WorkspaceDurable{
		ParentState:     SessionStateStopped,
		ParentHasTarget: false,
		LiveOracles:     liveOracles,
		Members:         members,
		LiveWorkerCap:   liveWorkerCap,
	}
	if parent != nil {
		durable.ParentState = parent.State
		durable.ParentHasTarget = parent.Target != nil
	}
	return durable
}

// BorrowRefusal is why a borrower may not attach, or why the cap refuses a
// worker. Its Error text is what callers show.
//
//sumtype:decl
type BorrowRefusal interface {
	error
	isBorrowRefusal()
}

// BorrowRefusalRepairInProgress: a repair holds the registration gate.
type BorrowRefusalRepairInProgress struct{ Noun string }

type BorrowRefusalParentStartupCleanup struct{}
type BorrowRefusalParentNotActive struct{}
type BorrowRefusalParentHasNoTarget struct{}
type BorrowRefusalParentNotAcceptingWork struct{}
type BorrowRefusalContainerUpgrading struct{}
type BorrowRefusalOracleAlreadyLive struct{}

// BorrowRefusalSlotsFull: the cap is reached. The caller names the live
// children from Live.
type BorrowRefusalSlotsFull struct {
	Live    []string
	Maximum int
}

func (BorrowRefusalRepairInProgress) isBorrowRefusal()       {}
func (BorrowRefusalParentStartupCleanup) isBorrowRefusal()   {}
func (BorrowRefusalParentNotActive) isBorrowRefusal()        {}
func (BorrowRefusalParentHasNoTarget) isBorrowRefusal()      {}
func (BorrowRefusalParentNotAcceptingWork) isBorrowRefusal() {}
func (BorrowRefusalContainerUpgrading) isBorrowRefusal()     {}
func (BorrowRefusalOracleAlreadyLive) isBorrowRefusal()      {}
func (BorrowRefusalSlotsFull) isBorrowRefusal()              {}

func (r BorrowRefusalRepairInProgress) Error() string {
	return fmt.Sprintf("Cannot start a %s while suspend blockers are being repaired on its workspace.", r.Noun)
}
func (BorrowRefusalParentStartupCleanup) Error() string {
	return "parent startup cleanup is pending"
}
func (BorrowRefusalParentNotActive) Error() string { return "parent session is not active" }
func (BorrowRefusalParentHasNoTarget) Error() string {
	return "parent session has no live target"
}
func (BorrowRefusalParentNotAcceptingWork) Error() string {
	return "parent is no longer accepting child work"
}
func (BorrowRefusalContainerUpgrading) Error() string {
	return "the parent container is being upgraded; retry when that upgrade finishes, or open the parent session and use the recovery action it offers if it failed"
}
func (BorrowRefusalOracleAlreadyLive) Error() string {
	return "this session already has a live oracle"
}
func (r BorrowRefusalSlotsFull) Error() string {
	return fmt.Sprintf("this session already has %d live sub-agents and the maximum is %d", len(r.Live), r.Maximum)
}

// RegistrationIsGated: whether a registration takes the registration gate at
// all. An orchestrator owns its environment, so repair of its parent's
// checkout never touches it.
func RegistrationIsGated(orchestrator bool) bool { return !orchestrator }

// RepairRefusal is the refusal a registration gets while a repair holds the
// gate.
func RepairRefusal(kind SubagentKind) BorrowRefusal {
	noun := "sub-agent"
	if kind == SubagentKindReviewer {
		noun = "reviewer"
	}
	return BorrowRefusalRepairInProgress{Noun: noun}
}

// AdmitGate is the gate decision. Callers that must refuse before any side
// effect, such as preparing the report root on the target, ask only this. Nil
// admits.
func AdmitGate(gate RegistrationGate, kind SubagentKind) BorrowRefusal {
	switch gate {
	case RegistrationGateOpen:
		return nil
	case RegistrationGateRepairing:
		return RepairRefusal(kind)
	}
	panic("unclassified registration gate")
}

// AdmitParentSnapshot: the checks a registration can make from the parent's
// session record, before it has any side effect: the parent must be active,
// hold a live target, and not be in startup cleanup. The registration
// transaction decides again, from the parent's row, in AdmitRegistration. Nil
// admits.
func AdmitParentSnapshot(parentState SessionState, parentHasTarget bool) BorrowRefusal {
	if parentState == SessionStateStartupCleanup {
		return BorrowRefusalParentStartupCleanup{}
	}
	if !parentState.IsActive() {
		return BorrowRefusalParentNotActive{}
	}
	if !parentHasTarget {
		return BorrowRefusalParentHasNoTarget{}
	}
	return nil
}

// Registrant is what a new child is, for the checks that depend on it.
type Registrant struct {
	OraclePool     bool
	ReplacesOracle string
	Kind           SubagentKind
	// Borrows: the child will run in the parent's environment (not its own).
	Borrows bool
}

// AdmitRegistration: may a new borrower attach? The one decision, made in the
// serialized registration write: the gate, the cap, the parent's state, the
// container upgrade fence and the one-live-oracle rule, in that order.
// durable is read inside the same write that consumes the slot, so two
// registrations cannot both pass on the same free slot. Nil admits.
func AdmitRegistration(durable *WorkspaceDurable, gate RegistrationGate, registrant Registrant) BorrowRefusal {
	if refusal := AdmitGate(gate, registrant.Kind); refusal != nil {
		return refusal
	}
	if refusal := SlotAvailable(durable, registrant.Kind, nil); refusal != nil {
		return refusal
	}
	if !durable.ParentState.CanReceiveChildWork() {
		return BorrowRefusalParentNotAcceptingWork{}
	}
	if registrant.Borrows && durable.EnvironmentUpgrading {
		return BorrowRefusalContainerUpgrading{}
	}
	// Concurrent replacements may both proceed; each answers its own question.
	if registrant.Kind == SubagentKindOracle && !registrant.OraclePool && len(durable.LiveOracles) > 0 && !slices.Contains(durable.LiveOracles, registrant.ReplacesOracle) {
		return BorrowRefusalOracleAlreadyLive{}
	}
	return nil
}

// LiveSlots are the members that count against the cap: borrowed workers and
// directly owned orchestrators with a live worker, without starting (the
// child being restarted, which holds its own slot; nil for none).
func LiveSlots(durable *WorkspaceDurable, starting *string) []*Member {
	live := []*Member{}
	for index := range durable.Members {
		member := &durable.Members[index]
		var counts bool
		if member.Borrows {
			counts = member.Kind != nil && *member.Kind == SubagentKindWorker
		} else {
			counts = member.Orchestrator
		}
		if counts && (starting == nil || *starting != member.ID) && member.State.HasLiveWorker() {
			live = append(live, member)
		}
	}
	return live
}

// SlotAvailable: whether one more worker of kind fits under the cap. Only
// workers take a slot, and a parked worker holds none. starting is a child
// being woken, which already holds its own slot (nil for none). Nil admits.
func SlotAvailable(durable *WorkspaceDurable, kind SubagentKind, starting *string) BorrowRefusal {
	if kind != SubagentKindWorker {
		return nil
	}
	live := LiveSlots(durable, starting)
	if len(live) < durable.LiveWorkerCap {
		return nil
	}
	ids := make([]string, len(live))
	for index, member := range live {
		ids[index] = member.ID
	}
	return BorrowRefusalSlotsFull{Live: ids, Maximum: durable.LiveWorkerCap}
}

// FenceKind is how a session is held still while the checkout is edited.
type FenceKind int

const (
	// FenceKindLease: a running worker: take its foreground admission and an
	// idle barrier.
	FenceKindLease FenceKind = iota
	// FenceKindAdmissionOnly: nothing to lease: its foreground admission
	// alone keeps it from starting a worker or a turn while the edit runs.
	FenceKindAdmissionOnly
)

// FenceRole is who a fence is for. The session whose checkout is repaired
// keeps its own refusal texts and is never skipped.
type FenceRole int

const (
	FenceRoleParent FenceRole = iota
	FenceRoleBorrower
)

// FenceRefusal is why a session cannot be fenced.
//
//sumtype:decl
type FenceRefusal interface {
	isFenceRefusal()
}

// FenceRefusalUnknown: there is no such session.
type FenceRefusalUnknown struct{}

// FenceRefusalNotFenceable: its state neither leases nor is quiescent.
type FenceRefusalNotFenceable struct{ State SessionState }

func (FenceRefusalUnknown) isFenceRefusal()      {}
func (FenceRefusalNotFenceable) isFenceRefusal() {}

// BorrowersToFence: the borrowers a repair must fence: the owner's active
// borrowers, sorted, the owner itself excluded. Read after the registration
// gate's write side is held, so the set cannot grow while the repair runs.
func BorrowersToFence(durable *WorkspaceDurable) []string {
	ids := []string{}
	for _, member := range durable.Members {
		if member.Borrows && member.State.IsActive() {
			ids = append(ids, member.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// FenceKindOf is `fence_kind`: how to fence one session, from its record read
// after its foreground admission is held (so a concurrent lifecycle
// transition cannot race with the read). record is nil for a session with no
// record. The refusal is nil when the session can be fenced.
func FenceKindOf(record *RecordWithTarget, role FenceRole) (FenceKind, FenceRefusal) {
	if record == nil {
		switch role {
		case FenceRoleBorrower:
			return FenceKindAdmissionOnly, nil
		case FenceRoleParent:
			return 0, FenceRefusalUnknown{}
		}
		panic("unclassified fence role")
	}
	state, hasTarget := record.State, record.HasTarget
	switch {
	case state == SessionStateRunning && hasTarget:
		return FenceKindLease, nil
	case state == SessionStateParked:
		return FenceKindAdmissionOnly, nil
	case role == FenceRoleBorrower &&
		(!state.IsActive() || ((state == SessionStateError || state == SessionStateLost) && !hasTarget)):
		return FenceKindAdmissionOnly, nil
	}
	return 0, FenceRefusalNotFenceable{State: state}
}
