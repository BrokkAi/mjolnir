//! Who may attach to, or edit, a workspace owner's shared checkout.
//!
//! A borrower is a sub-agent whose worker runs in its parent's container and
//! edits the parent's files. Three decisions depend on the set of borrowers,
//! and each used to be made by its own code from its own snapshot:
//!
//! * [`admit_registration`]: may a new borrower attach? One decision for the
//!   registration gate, the parent's state, the container upgrade fence, the
//!   one-live-oracle rule and the live-worker cap.
//! * [`borrowers_to_fence`] and [`fence_kind`]: which borrowers must be held
//!   still before the checkout is edited, and how each is held.
//! * [`slot_available`]: the live-worker cap.
//!
//! The functions are pure. Production calls them from the controller, the
//! store's registration transaction and the daemon; the model in
//! `borrow_machine/model.rs` runs the same functions under every ordering of
//! registrations, repairs, wakes, crashes and lost replies.
use std::fmt;

use crate::state::{SessionState, State};
use crate::subagent::SubagentKind;

/// What suspend-blocker repair does to registration. The daemon keeps one
/// read/write lock per workspace owner. A registration holds the read side
/// from its first admission check until the child is published; repair holds
/// the write side from before it enumerates borrowers until it has released
/// every lease. The lock lives only in daemon memory and is lost on a crash,
/// which is safe because repair's edits are idempotent and nothing durable
/// says a repair is running.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum RegistrationGate {
    /// No repair excludes registration (the caller holds, or may take, the
    /// read side).
    Open,
    /// A repair holds the write side.
    Repairing,
}

/// A session that counts toward a workspace owner's borrower set or cap.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Member {
    pub id: String,
    pub state: SessionState,
    /// `None` for a borrower with no typed sub-agent relation (a retired
    /// one): it is fenced and stopped but never counted against the cap.
    pub kind: Option<SubagentKind>,
    pub orchestrator: bool,
    /// The member's worker runs in the owner's environment. An orchestrator
    /// owns its own environment and is not a borrower; it counts toward the
    /// cap only.
    pub borrows: bool,
    pub has_target: bool,
}

/// What the durable store says about one workspace owner. The model builds
/// this directly; production builds it with [`WorkspaceDurable::of`] from
/// the committed state and, inside the registration transaction, from the
/// rows it has just read.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct WorkspaceDurable {
    pub parent_state: SessionState,
    pub parent_has_target: bool,
    /// A member of the environment is recreating its container.
    pub environment_upgrading: bool,
    /// The parent already has a live oracle.
    pub oracle_live: bool,
    /// Borrowed members and directly owned orchestrator children.
    pub members: Vec<Member>,
    /// The most live workers the owner may have.
    pub live_worker_cap: usize,
}

impl WorkspaceDurable {
    /// The workspace `parent_session_id` belongs to, as `state` records it.
    /// `environment_upgrading` is not in `State`; the registration write
    /// reads it from its own transaction and sets it.
    #[must_use]
    pub fn of(state: &State, parent_session_id: &str, live_worker_cap: usize) -> Self {
        let owner_id = state
            .environment_owner_id(parent_session_id)
            .unwrap_or(parent_session_id);
        Self::of_owner(state, owner_id, parent_session_id, live_worker_cap)
    }

    /// The same, for an explicit workspace owner. Suspend-blocker repair names
    /// the session it repairs as the owner.
    #[must_use]
    pub fn of_owner(
        state: &State,
        owner_id: &str,
        parent_session_id: &str,
        live_worker_cap: usize,
    ) -> Self {
        let parent = state.sessions.get(parent_session_id);
        let mut ids = state.borrowed_members(owner_id);
        ids.extend(state.direct_owned_child_ids(owner_id));
        ids.sort_unstable();
        ids.dedup();
        let members: Vec<Member> = ids
            .into_iter()
            .filter_map(|id| {
                let session = state.sessions.get(&id)?;
                let meta = state.subagents.get(&id);
                Some(Member {
                    state: session.state,
                    kind: meta.map(|meta| meta.kind),
                    orchestrator: meta.is_some_and(|meta| meta.orchestrator),
                    borrows: state.owns_environment(&id) == Some(false),
                    has_target: session.target.is_some(),
                    id,
                })
            })
            .collect();
        let oracle_live = state.subagents.values().any(|relation| {
            relation.parent_session_id == parent_session_id
                && relation.kind == SubagentKind::Oracle
                && state
                    .sessions
                    .get(&relation.child_session_id)
                    .is_some_and(|session| session.state.can_receive_child_work())
        });
        Self {
            parent_state: parent.map_or(SessionState::Stopped, |parent| parent.state),
            parent_has_target: parent.is_some_and(|parent| parent.target.is_some()),
            environment_upgrading: false,
            oracle_live,
            members,
            live_worker_cap,
        }
    }
}

/// Why a borrower may not attach, or why the cap refuses a worker. The
/// `Display` text is what callers show.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum BorrowRefusal {
    /// A repair holds the registration gate.
    RepairInProgress {
        noun: &'static str,
    },
    ParentStartupCleanup,
    ParentNotActive,
    ParentHasNoTarget,
    ParentNotAcceptingWork,
    ContainerUpgrading,
    OracleAlreadyLive,
    /// The cap is reached. The caller names the live children from `live`.
    SlotsFull {
        live: Vec<String>,
        maximum: usize,
    },
}

impl fmt::Display for BorrowRefusal {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::RepairInProgress { noun } => write!(
                formatter,
                "Cannot start a {noun} while suspend blockers are being repaired on its workspace."
            ),
            Self::ParentStartupCleanup => formatter.write_str("parent startup cleanup is pending"),
            Self::ParentNotActive => formatter.write_str("parent session is not active"),
            Self::ParentHasNoTarget => formatter.write_str("parent session has no live target"),
            Self::ParentNotAcceptingWork => {
                formatter.write_str("parent is no longer accepting child work")
            }
            Self::ContainerUpgrading => formatter
                .write_str("the parent container is being upgraded; retry after it reconnects"),
            Self::OracleAlreadyLive => {
                formatter.write_str("this session already has a live oracle")
            }
            Self::SlotsFull { live, maximum } => write!(
                formatter,
                "this session already has {} live sub-agents and the maximum is {maximum}",
                live.len()
            ),
        }
    }
}

impl std::error::Error for BorrowRefusal {}

/// Whether a registration takes the registration gate at all. An orchestrator
/// owns its environment, so repair of its parent's checkout never touches it.
#[must_use]
pub const fn registration_is_gated(orchestrator: bool) -> bool {
    !orchestrator
}

/// The refusal a registration gets while a repair holds the gate.
#[must_use]
pub fn repair_refusal(kind: SubagentKind) -> BorrowRefusal {
    BorrowRefusal::RepairInProgress {
        noun: if kind == SubagentKind::Reviewer {
            "reviewer"
        } else {
            "sub-agent"
        },
    }
}

/// The gate decision. Callers that must refuse before any side effect, such
/// as preparing the report root on the target, ask only this.
pub fn admit_gate(gate: RegistrationGate, kind: SubagentKind) -> Result<(), BorrowRefusal> {
    match gate {
        RegistrationGate::Open => Ok(()),
        RegistrationGate::Repairing => Err(repair_refusal(kind)),
    }
}

/// The checks a registration can make from the parent's session record,
/// before it has any side effect: the parent must be active, hold a live
/// target, and not be in startup cleanup. The registration transaction
/// decides again, from the parent's row, in [`admit_registration`].
pub fn admit_parent_snapshot(
    parent_state: SessionState,
    parent_has_target: bool,
) -> Result<(), BorrowRefusal> {
    if parent_state == SessionState::StartupCleanup {
        return Err(BorrowRefusal::ParentStartupCleanup);
    }
    if !parent_state.is_active() {
        return Err(BorrowRefusal::ParentNotActive);
    }
    if !parent_has_target {
        return Err(BorrowRefusal::ParentHasNoTarget);
    }
    Ok(())
}

/// What a new child is, for the checks that depend on it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Registrant {
    pub kind: SubagentKind,
    /// The child will run in the parent's environment (not its own).
    pub borrows: bool,
}

/// May a new borrower attach? The one decision, made in the serialized
/// registration write: the gate, the cap, the parent's state, the container
/// upgrade fence and the one-live-oracle rule, in that order. `durable` is
/// read inside the same write that consumes the slot, so two registrations
/// cannot both pass on the same free slot.
pub fn admit_registration(
    durable: &WorkspaceDurable,
    gate: RegistrationGate,
    registrant: Registrant,
) -> Result<(), BorrowRefusal> {
    admit_gate(gate, registrant.kind)?;
    slot_available(durable, registrant.kind, None)?;
    if !durable.parent_state.can_receive_child_work() {
        return Err(BorrowRefusal::ParentNotAcceptingWork);
    }
    if registrant.borrows && durable.environment_upgrading {
        return Err(BorrowRefusal::ContainerUpgrading);
    }
    if registrant.kind == SubagentKind::Oracle && durable.oracle_live {
        return Err(BorrowRefusal::OracleAlreadyLive);
    }
    Ok(())
}

/// The members that count against the cap: borrowed workers and directly
/// owned orchestrators with a live worker, without `starting` (the child
/// being restarted, which holds its own slot).
#[must_use]
pub fn live_slots<'a>(durable: &'a WorkspaceDurable, starting: Option<&str>) -> Vec<&'a Member> {
    durable
        .members
        .iter()
        .filter(|member| {
            if member.borrows {
                member.kind == Some(SubagentKind::Worker)
            } else {
                member.orchestrator
            }
        })
        .filter(|member| Some(member.id.as_str()) != starting)
        .filter(|member| member.state.has_live_worker())
        .collect()
}

/// Whether one more worker of `kind` fits under the cap. Only workers take a
/// slot, and a parked worker holds none. `starting` is a child being woken,
/// which already holds its own slot.
pub fn slot_available(
    durable: &WorkspaceDurable,
    kind: SubagentKind,
    starting: Option<&str>,
) -> Result<(), BorrowRefusal> {
    if kind != SubagentKind::Worker {
        return Ok(());
    }
    let live = live_slots(durable, starting);
    if live.len() < durable.live_worker_cap {
        return Ok(());
    }
    Err(BorrowRefusal::SlotsFull {
        live: live.into_iter().map(|member| member.id.clone()).collect(),
        maximum: durable.live_worker_cap,
    })
}

/// How a session is held still while the checkout is edited.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum FenceKind {
    /// A running worker: take its foreground admission and an idle barrier.
    Lease,
    /// Nothing to lease: its foreground admission alone keeps it from
    /// starting a worker or a turn while the edit runs.
    AdmissionOnly,
}

/// Who a fence is for. The session whose checkout is repaired keeps its own
/// refusal texts and is never skipped.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FenceRole {
    Parent,
    Borrower,
}

/// Why a session cannot be fenced.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum FenceRefusal {
    /// There is no such session.
    Unknown,
    /// Its state neither leases nor is quiescent.
    NotFenceable(SessionState),
}

/// The borrowers a repair must fence: the owner's active borrowers, sorted,
/// the owner itself excluded. Read after the registration gate's write side
/// is held, so the set cannot grow while the repair runs.
#[must_use]
pub fn borrowers_to_fence(durable: &WorkspaceDurable) -> Vec<String> {
    let mut ids: Vec<String> = durable
        .members
        .iter()
        .filter(|member| member.borrows && member.state.is_active())
        .map(|member| member.id.clone())
        .collect();
    ids.sort();
    ids
}

/// How to fence one session, from its record read after its foreground
/// admission is held (so a concurrent lifecycle transition cannot race with
/// the read). `record` is `(state, has_target)` or `None` for a session with
/// no record.
pub fn fence_kind(
    record: Option<(SessionState, bool)>,
    role: FenceRole,
) -> Result<FenceKind, FenceRefusal> {
    match (record, role) {
        (Some((SessionState::Running, true)), _) => Ok(FenceKind::Lease),
        (Some((SessionState::Parked, _)), _) => Ok(FenceKind::AdmissionOnly),
        (Some((state, has_target)), FenceRole::Borrower)
            if !state.is_active()
                || (matches!(state, SessionState::Error | SessionState::Lost) && !has_target) =>
        {
            Ok(FenceKind::AdmissionOnly)
        }
        (None, FenceRole::Borrower) => Ok(FenceKind::AdmissionOnly),
        (Some((state, _)), _) => Err(FenceRefusal::NotFenceable(state)),
        (None, FenceRole::Parent) => Err(FenceRefusal::Unknown),
    }
}

#[cfg(test)]
mod model;
