//! Bounded model of borrowers, the registration gate, idle leases and the
//! idle verdict, run under every ordering of registrations, suspend-blocker
//! repair, file uploads, wakes, prompts, replacements and crashes.
//!
//! The durable store (`Store`) is separate from the volatile world (`World`):
//! a daemon crash keeps the first and drops the daemon-memory parts of the
//! second (gate, admissions, leases, running operations). Worker processes
//! survive a daemon crash. Every decision that production makes with the pure
//! functions is made here with the same functions: `admit_gate`,
//! `admit_registration`, `slot_available`, `borrowers_to_fence`, `fence_kind`,
//! `idle_for` and `reservation_barrier`. Mutants replace one decision with the
//! defect a past fix removed.
//!
//! Not modelled, and why: handoff draining only refuses new operations (a
//! refusal changes no state); a lost reply to `ReserveIdle` or
//! `ReleaseCheckpoint` ends on the same path as any failed step, because every
//! failure drops the connection and the worker cancels its barrier, so the
//! model's abort path covers them.
use super::*;
use crate::activity::{
    ActivityFacts, IdleContext, WorkerReplacement, idle_for, replacement_blockers,
    reservation_barrier, safe_to_replace_for,
};
use crate::config::HarnessKind;
use crate::relay::{
    RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL, RelayCommand, RelayExecutionState,
};
use stateright::{Checker, Model, Property};

/// The parent (index 0) and two borrower slots.
const N: usize = 3;
const NOW_MS: i64 = 1_000_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Mutant {
    None,
    /// 3cd915963: registration and repair do not exclude each other.
    NoRegistrationGate,
    /// 7a6b0eb91: a reviewer's registration skips the gate.
    ReviewerBypassesGate,
    /// edc556e73: an errored borrower that still holds its target is
    /// treated as quiescent.
    ErroredBorrowerQuiescent,
    /// ca6fa2a7f: a borrower's state is read before its admission is held.
    RecordReadBeforeAdmission,
    /// ca6fa2a7f: repair fences only the parent.
    RepairIgnoresBorrowers,
    /// Before 5a6a9028e: a repair started on a borrower fences that session's
    /// own borrowers (none) instead of the workspace owner's.
    FenceFromRequester,
    /// b398b2d6a: repair checks the published verdict and holds no barrier.
    VerdictInsteadOfLease,
    /// 95d83357d: the request owns the repair's guards, and a disconnect
    /// drops them while the edit still runs.
    GuardsDroppedOnDisconnect,
    /// A lease marker survives a crash.
    LeaseMarkerSurvivesCrash,
    /// The first prompt commits in a second transaction.
    SplitRegistration,
    /// The cap is checked before the registration write, not inside it.
    CapCheckedBeforeWrite,
    /// 8043956a3: an idle durable goal counts as work in flight.
    IdleGoalIsWork,
    /// b8d19a95f: a running native task is not read as work.
    NativeTaskIgnored,
    /// 70fd2d39c: confirming an accepted legacy barrier submits a fresh one.
    ConfirmWithFreshBarrier,
    /// The one-live-oracle rule is not checked.
    OracleRuleDropped,
    /// The container-upgrade fence is not checked.
    UpgradeFenceDropped,
    /// Resuming a stopped borrower does not take the registration gate.
    ResumeSkipsGate,
    /// A borrower resume takes the registration gate's read side but drops it
    /// before its commit takes effect.
    ResumeReleasesGuardEarly,
    /// An abort forgets to drop the connections of the leases it holds.
    AbortSkipsRelease,
    /// After a lost reply the daemon keeps the connection, so the barrier it
    /// never learned of stays.
    LostReplyKeepsConnection,
    /// An upload takes no barrier.
    UploadSkipsLease,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Rec {
    state: SessionState,
    has_target: bool,
    kind: SubagentKind,
    /// The first prompt was committed with the registration.
    prompt: bool,
}

/// What the database says. A lease is never in it, except under
/// `LeaseMarkerSurvivesCrash`.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Store {
    rec: [Option<Rec>; N],
    lease_marker: [bool; N],
    /// A member of the environment is recreating its container.
    upgrading: bool,
}

/// Who holds a session's foreground admission.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Adm {
    Free,
    /// A repair or an upload.
    Edit,
    Wake,
    Replace,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Edit {
    Repair,
    Upload,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Phase {
    Locked,
    Admitting,
    Leasing,
    Editing,
    Done,
    /// The worker has released the barriers; the daemon has not heard yet.
    Releasing,
}

/// The running repair or upload.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Op {
    kind: Edit,
    phase: Phase,
    holds_gate: bool,
    /// The session the repair was asked for. For a borrower this is not the
    /// workspace owner.
    requester: u8,
    targets: [u8; N],
    count: u8,
    cursor: u8,
    /// Records as the repair read them: `(state, has_target)`.
    recs: [Option<(SessionState, bool)>; N],
    enumerated: [bool; N],
    guards_dropped: bool,
    /// The sessions whose barrier this operation knows it holds.
    leased: [bool; N],
    /// The reply for this session's barrier was lost: the worker holds it,
    /// the daemon does not know.
    failed: Option<u8>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Reg {
    Free,
    /// Holding the gate's read side (when `guarded`); `cap_ok` is the cap
    /// check made before the write, used only by `CapCheckedBeforeWrite`.
    Begun {
        kind: SubagentKind,
        guarded: bool,
        cap_ok: bool,
    },
    /// The commit request took effect (or was refused) and its outcome is in
    /// flight. `slot` is the child's slot when it was committed.
    Sent {
        guarded: bool,
        slot: Option<u8>,
    },
    /// The caller heard the commit succeed and publishes the child.
    Replied {
        guarded: bool,
        slot: u8,
    },
}

/// Where a worker replacement's lease stands (the other lease flavour).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum RepPhase {
    /// The worker granted the barrier; the reply is in flight.
    Granted,
    Held,
    /// The reply was lost: the worker holds the barrier, the daemon does not
    /// know.
    Failed,
    /// The worker released the barrier; the reply is in flight.
    Released,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Rep {
    session: u8,
    phase: RepPhase,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Wake {
    Off,
    /// The cap was checked against the state at that moment.
    Checked,
    Admitted,
    /// The commit request took effect (or was refused) and its outcome is in
    /// flight.
    Sent,
}

/// A borrower resume, from taking the registration gate's read side to the
/// reply of its commit.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Resuming {
    Off,
    /// The gate was admitted; `guard` says whether the read side is held.
    Begun {
        guard: bool,
    },
    /// The commit request took effect and its outcome is in flight.
    Sent {
        guard: bool,
    },
}

/// Every request that crosses a process boundary: the receiver acts on it in
/// one transition, and its outcome then sits in flight until a reply step
/// delivers it to the caller or a lost-reply or crash step drops it. A
/// request has no other way to reach its caller, so none can skip its reply
/// phase, whether it succeeded or was refused.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
enum Request {
    /// The worker's answer to an idle-barrier request for a session.
    Grant(u8),
    Release,
    ReplaceGrant,
    ReplaceRelease,
    /// The store's answer to a registration commit in slot `r`.
    Register(u8),
    Wake(u8),
    Resume(u8),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
enum Outcome {
    Done,
    Refused,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
struct Flight {
    request: Request,
    outcome: Outcome,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct World {
    readers: u8,
    writer: bool,
    regs: [Reg; 2],
    adm: [Adm; N],
    /// The worker's barrier for the session: the fence.
    lease: [bool; N],
    /// The daemon knows it holds the session's lease: it heard the reply.
    held: [bool; N],
    /// The daemon dropped the connection; the worker has not yet cancelled
    /// the barrier.
    dropped: [bool; N],
    turn: [bool; N],
    queued: [bool; N],
    /// The worker's journal holds an in-flight prompt for the session: its
    /// durable relay state, which survives a worker crash.
    inflight: [bool; N],
    alive: [bool; N],
    task: [bool; N],
    goal: [bool; N],
    wake: [Wake; N],
    resume: [Resuming; N],
    /// Outcomes on their way to their callers, sorted.
    flights: Vec<Flight>,
    op: Option<Op>,
    replacing: Option<Rep>,
    fired_daemon_crash: bool,
    fired_worker_crash: bool,
    /// Which request kinds had a reply lost, and with which outcome: see
    /// [`lost_bit`].
    lost_replies: u16,
    /// A turn the crash interrupted ran again after the restart.
    resumed_after_crash: bool,
    registration_over_cap: bool,
    wake_over_cap: bool,
    woken: bool,
    shape_conflict: bool,
    registered_during_upgrade: bool,
    refused_oracle: bool,
    refused_upgrade: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Budget {
    crash: u8,
    worker_crash: u8,
    regs: u8,
    wakes: u8,
    parks: u8,
    prompts: u8,
    ops: u8,
    replace: u8,
    resume: u8,
    disconnect: u8,
    upgrades: u8,
    /// Replies the environment may lose.
    lost: u8,
    /// Lease connections that fail while the worker lives. Not one of the
    /// faults every scenario fires: only the known-defect scenarios use it.
    conn_drop: u8,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    store: Store,
    world: World,
    budget: Budget,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Action {
    RegisterBegin(SubagentKind),
    RegisterCommit(usize),
    RegisterFinish(usize),
    StartupDone(usize),
    EditBegin(Edit, usize),
    EditEnumerate,
    EditAdmit,
    /// A fence that needs no barrier, or an observed verdict.
    EditLease,
    /// The worker grants the barrier.
    EditGrant,
    EditStart,
    EditDone,
    /// The upload's poll finds its barrier gone.
    EditNotice,
    /// The worker releases the barriers.
    EditReleaseApply,
    EditAbort,
    CancelBarrier(usize),
    /// The connection a held lease uses fails; the worker lives and cancels
    /// the barrier.
    ConnectionDrop(usize),
    WakeCheck(usize),
    WakeAdmit(usize),
    WakeCommit(usize),
    Park(usize),
    Teardown(usize),
    ResumeBegin(usize),
    ResumeCommit(usize),
    Prompt(usize),
    TurnEnds(usize, bool),
    TaskEnds(usize),
    ReplaceBegin(usize),
    ReplaceAbort,
    ReplaceEnd,
    WorkerCrash(usize),
    WorkerRecover(usize),
    DaemonCrash,
    /// A reply reaches its caller.
    Deliver(Request),
    /// A reply is lost on the way; the caller sees an error.
    Lose(Request),
    ClientDisconnect,
    UpgradeBegin,
    UpgradeEnd,
}

#[derive(Clone)]
struct Borrow {
    mutant: Mutant,
    harness: HarnessKind,
    cap: usize,
    /// Production: a wake checks the cap before it commits, against a
    /// separately loaded snapshot. `true` is the proposed fix: the commit
    /// decides.
    wake_cap_in_commit: bool,
    /// Whether a stopped borrower can be resumed. The resume attaches the
    /// borrower to the owner's checkout, so it takes the registration gate's
    /// read side and is refused while a repair holds it.
    resume_reachable: bool,
    uploads: bool,
    /// The kinds of child a registration may ask for.
    kinds: Vec<SubagentKind>,
    init: Vec<[Option<Rec>; 2]>,
    /// Which borrower slot starts with an idle durable goal.
    goal_slot: Option<usize>,
    budget: Budget,
}

fn rec(state: SessionState, kind: SubagentKind) -> Rec {
    Rec {
        state,
        has_target: !matches!(state, SessionState::Stopped),
        kind,
        prompt: true,
    }
}

fn id(index: usize) -> String {
    ["p", "b1", "b2"][index].to_owned()
}

impl Budget {
    /// The environment faults every scenario allows, and no other action. A
    /// scenario switches on the actions it needs and may raise a fault, but
    /// never lower one: `init_states` refuses a model that does.
    fn faults() -> Self {
        Self {
            crash: 1,
            worker_crash: 1,
            lost: 1,
            regs: 0,
            wakes: 0,
            parks: 0,
            prompts: 0,
            ops: 0,
            replace: 0,
            resume: 0,
            disconnect: 0,
            upgrades: 0,
            conn_drop: 0,
        }
    }
}

type Slots = [Option<Rec>; 2];

/// A constructor for one scenario of the model.
type Scenario = fn(Mutant) -> Borrow;

impl Borrow {
    fn scenario(mutant: Mutant, init: Vec<Slots>, actions: impl FnOnce(&mut Budget)) -> Self {
        // Every scenario starts with each environment fault once; `actions`
        // adds what the scenario does. `init_states` refuses a model with a
        // fault at zero, so no scenario or test can turn one off.
        let mut budget = Budget::faults();
        actions(&mut budget);
        Self {
            mutant,
            harness: HarnessKind::Claude,
            cap: 1,
            wake_cap_in_commit: false,
            resume_reachable: false,
            uploads: false,
            kinds: vec![SubagentKind::Worker],
            init,
            goal_slot: Some(0),
            budget,
        }
    }

    /// Registration of workers and reviewers against repair.
    fn gate(mutant: Mutant) -> Self {
        let mut model = Self::scenario(
            mutant,
            vec![
                // Two free slots: competing registrations.
                [None, None],
            ],
            |b| {
                b.regs = 2;
                b.ops = 1;
            },
        );
        model.kinds = vec![SubagentKind::Worker, SubagentKind::Reviewer];
        model
    }

    /// The registration fences that need no repair: one live oracle and the
    /// container-upgrade fence.
    fn registration(mutant: Mutant) -> Self {
        let mut model = Self::scenario(mutant, vec![[None, None]], |b| {
            b.regs = 2;
            b.upgrades = 1;
        });
        model.kinds = vec![SubagentKind::Worker, SubagentKind::Oracle];
        model
    }

    /// What a repair fences: running, parked and errored borrowers, direct
    /// prompts, tasks, wakes, replacements, a worker crash and a daemon crash.
    fn repair_scenario(mutant: Mutant) -> Self {
        use SessionState::{Parked, Running};
        let worker = SubagentKind::Worker;
        let mut model = Self::scenario(
            mutant,
            vec![[Some(rec(Running, worker)), Some(rec(Parked, worker))]],
            |b| {
                b.ops = 1;
                b.prompts = 1;
                b.wakes = 1;
                b.replace = 1;
            },
        );
        // Room for a wake next to the running borrower.
        model.cap = 2;
        model
    }

    /// An errored borrower that still holds its target, and a free slot: a
    /// repair refuses the first and a registration can commit next to it.
    fn errored(mutant: Mutant) -> Self {
        let worker = SubagentKind::Worker;
        Self::scenario(
            mutant,
            vec![[Some(rec(SessionState::Error, worker)), None]],
            |b| {
                b.regs = 1;
                b.ops = 1;
            },
        )
    }

    /// The live-worker cap: wakes, parks and registrations.
    fn cap(mutant: Mutant) -> Self {
        let worker = SubagentKind::Worker;
        Self::scenario(
            mutant,
            vec![
                [
                    Some(rec(SessionState::Parked, worker)),
                    Some(rec(SessionState::Parked, worker)),
                ],
                [None, None],
            ],
            |b| {
                b.regs = 2;
                b.wakes = 2;
                b.parks = 1;
            },
        )
    }

    /// A stopped borrower resumed around a repair.
    fn resume(mutant: Mutant) -> Self {
        let stopped = Rec {
            state: SessionState::Stopped,
            has_target: false,
            kind: SubagentKind::Worker,
            prompt: true,
        };
        let mut model = Self::scenario(mutant, vec![[Some(stopped), None]], |b| {
            b.ops = 1;
            b.resume = 1;
        });
        model.resume_reachable = true;
        model
    }

    /// A file upload next to a running sibling. The upload's lease is scoped
    /// to the target session: it keeps a file from appearing in the middle of
    /// that session's own turn. Siblings see an upload like any other
    /// concurrent edit, so the upload takes neither the registration gate nor
    /// sibling leases, by design (fencing the checkout would refuse uploads
    /// whenever any sibling runs).
    fn upload(mutant: Mutant) -> Self {
        let worker = SubagentKind::Worker;
        let mut model = Self::scenario(
            mutant,
            vec![[
                Some(rec(SessionState::Running, worker)),
                Some(rec(SessionState::Parked, worker)),
            ]],
            |b| {
                b.ops = 1;
                b.prompts = 1;
                b.wakes = 1;
                b.regs = 1;
            },
        );
        model.uploads = true;
        // Room for a wake next to the running borrower.
        model.cap = 2;
        model
    }

    fn durable(&self, store: &Store) -> WorkspaceDurable {
        let parent = store.rec[0].expect("the parent exists");
        WorkspaceDurable {
            parent_state: parent.state,
            parent_has_target: parent.has_target,
            environment_upgrading: store.upgrading,
            oracle_live: (1..N).any(|index| {
                store.rec[index].is_some_and(|rec| {
                    rec.kind == SubagentKind::Oracle && rec.state.can_receive_child_work()
                })
            }),
            members: (1..N)
                .filter_map(|index| {
                    store.rec[index].map(|rec| Member {
                        id: id(index),
                        state: rec.state,
                        kind: Some(rec.kind),
                        orchestrator: false,
                        borrows: true,
                        has_target: rec.has_target,
                    })
                })
                .collect(),
            live_worker_cap: self.cap,
        }
    }

    fn index(name: &str) -> usize {
        ["p", "b1", "b2"]
            .iter()
            .position(|candidate| *candidate == name)
            .expect("a model session id")
    }

    /// The facts the worker reports for `session`.
    fn facts(&self, world: &World, session: usize) -> ActivityFacts {
        let mut facts = ActivityFacts {
            goal_synchronized: true,
            background_work_known: Some(true),
            ..ActivityFacts::default()
        };
        if world.turn[session] {
            facts.execution = RelayExecutionState::Running;
            facts.prompt_started_at_ms = Some(NOW_MS - 1);
        }
        facts.queued_commands = usize::from(world.queued[session]);
        facts.checkpoint_barrier = world.lease[session];
        facts.goal_active = world.goal[session];
        if self.mutant == Mutant::IdleGoalIsWork && world.goal[session] {
            facts.goal_running = true;
        }
        if world.task[session] && self.mutant != Mutant::NativeTaskIgnored {
            facts.background_commands = 1;
            facts.background_started_at_ms = Some(NOW_MS - 1);
        }
        facts
    }

    fn idle(&self, world: &World, session: usize) -> bool {
        idle_for(
            &self.facts(world, session),
            &IdleContext::new(self.harness, WorkerReplacement::Other),
            NOW_MS,
        )
        .is_idle()
    }

    fn live_workers(&self, store: &Store) -> usize {
        crate::state::borrow_machine::live_slots(&self.durable(store), None).len()
    }

    /// End a repair or upload on the daemon's side: its admissions and gate
    /// go, and it drops the connection of every barrier it holds or never
    /// learned it was granted. The worker cancels a barrier when it sees the
    /// connection close (`CancelBarrier`), not before.
    fn end_op(&self, world: &mut World) {
        let Some(op) = world.op.take() else { return };
        for slot in 0..usize::from(op.count) {
            let target = usize::from(op.targets[slot]);
            if world.adm[target] == Adm::Edit {
                world.adm[target] = Adm::Free;
            }
            let unknown_to_daemon = op.failed == Some(op.targets[slot]);
            let held_by_op = op.leased[target];
            let forgets = match self.mutant {
                Mutant::AbortSkipsRelease => held_by_op,
                Mutant::LostReplyKeepsConnection => unknown_to_daemon,
                _ => false,
            };
            if (held_by_op || unknown_to_daemon) && !forgets && world.lease[target] {
                world.dropped[target] = true;
            }
            if held_by_op && (!forgets || unknown_to_daemon) {
                world.held[target] = false;
            }
        }
        if op.holds_gate {
            world.writer = false;
        }
    }

    /// The barrier goes away; a prompt queued behind it starts.
    fn drop_lease(world: &mut World, session: usize) {
        if world.lease[session] {
            world.lease[session] = false;
            if world.queued[session] {
                world.queued[session] = false;
                world.turn[session] = world.alive[session];
            }
        }
    }

    /// A request took effect at its receiver: its outcome is in flight.
    fn send(world: &mut World, request: Request, outcome: Outcome) {
        world.flights.push(Flight { request, outcome });
        world.flights.sort();
    }

    /// What a caller does with the outcome of its request: it arrives
    /// (`delivered`) or the reply is lost and the caller sees an error. This
    /// is the only way an outcome, success or refusal, reaches its caller.
    fn complete(&self, world: &mut World, store: &mut Store, flight: Flight, delivered: bool) {
        match (flight.request, flight.outcome) {
            (Request::Grant(target), Outcome::Done) => {
                let Some(op) = world.op.as_mut() else { return };
                if delivered {
                    let target = usize::from(target);
                    world.held[target] = true;
                    op.leased[target] = true;
                    if self.mutant == Mutant::LeaseMarkerSurvivesCrash {
                        store.lease_marker[target] = true;
                    }
                    op.cursor += 1;
                } else {
                    // The worker holds a barrier the daemon never learned of.
                    op.failed = Some(target);
                }
            }
            (Request::Grant(_) | Request::Release, _) => {
                // A refused grant or the release's reply: the operation ends.
                self.end_op(world);
                store.lease_marker = [false; N];
            }
            (Request::ReplaceGrant, Outcome::Done) => {
                let Some(rep) = world.replacing.as_mut() else {
                    return;
                };
                if delivered {
                    rep.phase = RepPhase::Held;
                    world.held[usize::from(rep.session)] = true;
                } else {
                    rep.phase = RepPhase::Failed;
                }
            }
            (Request::ReplaceGrant | Request::ReplaceRelease, _) => {
                if let Some(rep) = world.replacing.take() {
                    let index = usize::from(rep.session);
                    world.adm[index] = Adm::Free;
                    world.held[index] = false;
                }
            }
            (Request::Register(r), outcome) => {
                let r = usize::from(r);
                let Reg::Sent { guarded, slot } = world.regs[r] else {
                    return;
                };
                match (outcome, slot) {
                    (Outcome::Done, Some(slot)) if delivered => {
                        world.regs[r] = Reg::Replied { guarded, slot };
                    }
                    // A refusal, or a commit whose reply was lost: the caller
                    // sees an error and lets go of the gate. A committed
                    // child is left to startup recovery.
                    _ => {
                        if guarded {
                            world.readers -= 1;
                        }
                        world.regs[r] = Reg::Free;
                    }
                }
            }
            (Request::Wake(index), _) => {
                let index = usize::from(index);
                world.adm[index] = Adm::Free;
                world.wake[index] = Wake::Off;
            }
            (Request::Resume(index), _) => {
                let index = usize::from(index);
                if let Resuming::Sent { guard } = world.resume[index] {
                    if guard {
                        world.readers -= 1;
                    }
                    world.resume[index] = Resuming::Off;
                }
            }
        }
    }

    /// The session being repaired and the workspace owner keep the original
    /// refusal texts; the others are sub-agents.
    fn fence_role(op: &Op, target: usize) -> FenceRole {
        if target == 0 || target == usize::from(op.requester) {
            FenceRole::Parent
        } else {
            FenceRole::Borrower
        }
    }

    fn fence(&self, op: &Op, target: usize) -> Result<FenceKind, FenceRefusal> {
        let fence = fence_kind(op.recs[target], Self::fence_role(op, target));
        if self.mutant == Mutant::ErroredBorrowerQuiescent
            && matches!(fence, Err(FenceRefusal::NotFenceable(SessionState::Error)))
        {
            return Ok(FenceKind::AdmissionOnly);
        }
        fence
    }

    fn gate_admits(&self, world: &World, kind: SubagentKind) -> bool {
        let gate = if world.writer {
            RegistrationGate::Repairing
        } else {
            RegistrationGate::Open
        };
        admit_gate(gate, kind).is_ok()
    }

    /// The registration does not even take the gate's read side.
    fn registration_skips_gate(&self, kind: SubagentKind) -> bool {
        self.mutant == Mutant::ReviewerBypassesGate && kind == SubagentKind::Reviewer
    }

    /// The registration takes the read side but does not look at the writer.
    fn registration_ignores_writer(&self, kind: SubagentKind) -> bool {
        self.mutant == Mutant::NoRegistrationGate || self.registration_skips_gate(kind)
    }
}

impl Model for Borrow {
    type State = State;
    type Action = Action;

    fn init_states(&self) -> Vec<State> {
        assert!(
            self.budget.crash > 0 && self.budget.worker_crash > 0 && self.budget.lost > 0,
            "a scenario may not disable a fault: daemon crash, worker crash or lost reply"
        );
        self.init
            .iter()
            .map(|slots| {
                let mut rec_slots = [None; N];
                rec_slots[0] = Some(rec(SessionState::Running, SubagentKind::Worker));
                rec_slots[1] = slots[0];
                rec_slots[2] = slots[1];
                let mut alive = [false; N];
                let mut goal = [false; N];
                alive[0] = true;
                for index in 1..N {
                    alive[index] = rec_slots[index].is_some_and(|rec| {
                        matches!(rec.state, SessionState::Running | SessionState::Error)
                    });
                }
                if let Some(slot) = self.goal_slot
                    && rec_slots[slot + 1].is_some_and(|rec| rec.state == SessionState::Running)
                {
                    goal[slot + 1] = true;
                }
                State {
                    store: Store {
                        rec: rec_slots,
                        lease_marker: [false; N],
                        upgrading: false,
                    },
                    world: World {
                        readers: 0,
                        writer: false,
                        regs: [Reg::Free; 2],
                        adm: [Adm::Free; N],
                        lease: [false; N],
                        held: [false; N],
                        dropped: [false; N],
                        turn: [false; N],
                        queued: [false; N],
                        inflight: [false; N],
                        alive,
                        task: [false; N],
                        goal,
                        wake: [Wake::Off; N],
                        resume: [Resuming::Off; N],
                        flights: Vec::new(),
                        op: None,
                        replacing: None,
                        fired_daemon_crash: false,
                        fired_worker_crash: false,
                        lost_replies: 0,
                        resumed_after_crash: false,
                        registration_over_cap: false,
                        wake_over_cap: false,
                        woken: false,
                        shape_conflict: false,
                        registered_during_upgrade: false,
                        refused_oracle: false,
                        refused_upgrade: false,
                    },
                    budget: self.budget.clone(),
                }
            })
            .collect()
    }

    #[allow(clippy::too_many_lines)]
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        let w = &s.world;
        let b = &s.budget;
        let store = &s.store;
        // Registration.
        if b.regs > 0 && w.regs.contains(&Reg::Free) {
            for kind in self.kinds.iter().copied() {
                if self.gate_admits(w, kind) || self.registration_ignores_writer(kind) {
                    out.push(Action::RegisterBegin(kind));
                }
            }
        }
        for (r, reg) in w.regs.iter().enumerate() {
            match reg {
                // The store decides at the commit; the caller only sees the
                // outcome in a reply.
                Reg::Begun { .. } => out.push(Action::RegisterCommit(r)),
                Reg::Replied { .. } => out.push(Action::RegisterFinish(r)),
                Reg::Sent { .. } | Reg::Free => {}
            }
        }
        for index in 1..N {
            if w.adm[index] == Adm::Free
                && store.rec[index]
                    .is_some_and(|rec| rec.state == SessionState::Provisioning && rec.prompt)
            {
                out.push(Action::StartupDone(index));
            }
        }
        // Repair and upload.
        match &w.op {
            None if b.ops > 0 => {
                // A repair can be asked for the owner or for a borrower.
                for requester in 0..N {
                    let askable = requester == 0
                        || store.rec[requester].is_some_and(|rec| {
                            matches!(rec.state, SessionState::Running | SessionState::Parked)
                        });
                    if askable
                        && w.adm[requester] == Adm::Free
                        && !w.writer
                        && (w.readers == 0 || self.mutant == Mutant::NoRegistrationGate)
                        && w.replacing.map(|rep| usize::from(rep.session)) != Some(requester)
                    {
                        out.push(Action::EditBegin(Edit::Repair, requester));
                    }
                }
                if self.uploads {
                    for target in 0..N {
                        let running = store.rec[target]
                            .is_some_and(|rec| rec.state == SessionState::Running)
                            && w.alive[target];
                        if running && w.adm[target] == Adm::Free {
                            out.push(Action::EditBegin(Edit::Upload, target));
                        }
                    }
                }
            }
            Some(op) => match op.phase {
                Phase::Locked => out.push(Action::EditEnumerate),
                Phase::Admitting => {
                    let target = usize::from(op.targets[usize::from(op.cursor)]);
                    out.push(if w.adm[target] == Adm::Free {
                        Action::EditAdmit
                    } else {
                        Action::EditAbort
                    });
                }
                Phase::Leasing if op.failed.is_some() => out.push(Action::EditAbort),
                // The request is in flight: only its reply moves the op.
                Phase::Leasing
                    if w.flights
                        .iter()
                        .any(|flight| matches!(flight.request, Request::Grant(_))) => {}
                Phase::Leasing if op.cursor < op.count => {
                    let target = usize::from(op.targets[usize::from(op.cursor)]);
                    let barrier_free = self.mutant == Mutant::VerdictInsteadOfLease
                        || (self.mutant == Mutant::UploadSkipsLease && op.kind == Edit::Upload);
                    out.push(match self.fence(op, target) {
                        Err(_) => Action::EditAbort,
                        Ok(FenceKind::AdmissionOnly) => Action::EditLease,
                        Ok(FenceKind::Lease) if barrier_free => {
                            if w.alive[target] && self.idle(w, target) {
                                Action::EditLease
                            } else {
                                Action::EditAbort
                            }
                        }
                        Ok(FenceKind::Lease) => Action::EditGrant,
                    });
                }
                Phase::Leasing => out.push(Action::EditStart),
                Phase::Editing => {
                    out.push(Action::EditDone);
                    let target = usize::from(op.targets[0]);
                    if op.kind == Edit::Upload && op.leased[target] && !w.lease[target] {
                        out.push(Action::EditNotice);
                    }
                }
                Phase::Done => out.push(Action::EditReleaseApply),
                // The release is in flight: only its reply moves the op.
                Phase::Releasing => {}
            },
            None => {}
        }
        if self.mutant == Mutant::GuardsDroppedOnDisconnect
            && b.disconnect > 0
            && w.op.as_ref().is_some_and(|op| {
                !op.guards_dropped && matches!(op.phase, Phase::Leasing | Phase::Editing)
            })
        {
            out.push(Action::ClientDisconnect);
        }
        // Wake.
        for index in 1..N {
            let parked = store.rec[index].is_some_and(|rec| rec.state == SessionState::Parked);
            match w.wake[index] {
                Wake::Off if parked && b.wakes > 0 => {
                    if crate::state::borrow_machine::slot_available(
                        &self.durable(store),
                        SubagentKind::Worker,
                        Some(&id(index)),
                    )
                    .is_ok()
                    {
                        out.push(Action::WakeCheck(index));
                    }
                }
                Wake::Checked if w.adm[index] == Adm::Free => out.push(Action::WakeAdmit(index)),
                Wake::Admitted => out.push(Action::WakeCommit(index)),
                Wake::Sent => {}
                _ => {}
            }
        }
        // Everything else the borrowers and workers do on their own.
        for index in 1..N {
            let Some(rec) = store.rec[index] else {
                continue;
            };
            let running = rec.state == SessionState::Running && w.alive[index];
            if running
                && b.parks > 0
                && w.adm[index] == Adm::Free
                && !w.turn[index]
                && !w.task[index]
                && !w.lease[index]
            {
                out.push(Action::Park(index));
            }
            if rec.state == SessionState::Error && rec.has_target && w.adm[index] == Adm::Free {
                out.push(Action::Teardown(index));
            }
            if self.resume_reachable
                && b.resume > 0
                && w.resume[index] == Resuming::Off
                && rec.state == SessionState::Stopped
                && (self.gate_admits(w, SubagentKind::Worker)
                    || self.mutant == Mutant::ResumeSkipsGate)
            {
                out.push(Action::ResumeBegin(index));
            }
            if matches!(w.resume[index], Resuming::Begun { .. }) {
                out.push(Action::ResumeCommit(index));
            }
        }
        for session in 0..N {
            let Some(rec) = store.rec[session] else {
                continue;
            };
            let running = rec.state == SessionState::Running && w.alive[session];
            if running && b.prompts > 0 {
                if w.lease[session] {
                    if !w.queued[session] {
                        out.push(Action::Prompt(session));
                    }
                } else if !w.turn[session] {
                    out.push(Action::Prompt(session));
                }
            }
            if w.turn[session] {
                out.push(Action::TurnEnds(session, false));
                out.push(Action::TurnEnds(session, true));
            }
            if w.task[session] {
                out.push(Action::TaskEnds(session));
            }
            if running && b.worker_crash > 0 {
                out.push(Action::WorkerCrash(session));
            }
            if !w.alive[session]
                && matches!(rec.state, SessionState::Running)
                && w.adm[session] == Adm::Free
            {
                out.push(Action::WorkerRecover(session));
            }
        }
        for session in 0..N {
            if w.dropped[session] {
                out.push(Action::CancelBarrier(session));
            }
            if b.conn_drop > 0 && w.held[session] && w.lease[session] {
                out.push(Action::ConnectionDrop(session));
            }
        }
        // A worker replacement (park, upgrade, restart) holds a lease of the
        // other flavour.
        match w.replacing {
            None if b.replace > 0 => {
                for index in 1..N {
                    let running = store.rec[index]
                        .is_some_and(|rec| rec.state == SessionState::Running)
                        && w.alive[index];
                    if running && w.adm[index] == Adm::Free {
                        out.push(Action::ReplaceBegin(index));
                    }
                }
            }
            Some(Rep {
                phase: RepPhase::Failed,
                ..
            }) => out.push(Action::ReplaceAbort),
            Some(Rep {
                phase: RepPhase::Held,
                ..
            }) => out.push(Action::ReplaceEnd),
            // A request is in flight: only its reply moves the replacement.
            Some(_) | None => {}
        }
        // Replies on their way.
        for flight in &w.flights {
            out.push(Action::Deliver(flight.request));
            if b.lost > 0 {
                out.push(Action::Lose(flight.request));
            }
        }
        if b.upgrades > 0 && !store.upgrading {
            out.push(Action::UpgradeBegin);
        }
        if store.upgrading {
            out.push(Action::UpgradeEnd);
        }
        if b.crash > 0 {
            out.push(Action::DaemonCrash);
        }
    }

    #[allow(clippy::too_many_lines)]
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        let w = &mut n.world;
        let store = &mut n.store;
        let b = &mut n.budget;
        match action {
            Action::RegisterBegin(kind) => {
                let slot = w.regs.iter().position(|reg| *reg == Reg::Free)?;
                b.regs -= 1;
                let guarded = !self.registration_skips_gate(kind);
                if guarded {
                    w.readers += 1;
                }
                let cap_ok = slot_available(&self.durable(&s.store), kind, None).is_ok();
                w.regs[slot] = Reg::Begun {
                    kind,
                    guarded,
                    cap_ok,
                };
            }
            Action::RegisterCommit(r) => {
                // The store decides; the outcome goes back in a reply.
                let Reg::Begun {
                    kind,
                    guarded,
                    cap_ok,
                } = w.regs[r]
                else {
                    return None;
                };
                let registrant = Registrant {
                    kind,
                    borrows: true,
                };
                match admit_registration(&self.durable(store), RegistrationGate::Open, registrant) {
                    Err(BorrowRefusal::OracleAlreadyLive) => w.refused_oracle = true,
                    Err(BorrowRefusal::ContainerUpgrading) => w.refused_upgrade = true,
                    _ => {}
                }
                let mut durable = self.durable(store);
                if self.mutant == Mutant::CapCheckedBeforeWrite {
                    durable.live_worker_cap = usize::MAX;
                }
                if self.mutant == Mutant::OracleRuleDropped {
                    durable.oracle_live = false;
                }
                if self.mutant == Mutant::UpgradeFenceDropped {
                    durable.environment_upgrading = false;
                }
                let free = (1..N).find(|index| store.rec[*index].is_none());
                let admitted = admit_registration(&durable, RegistrationGate::Open, registrant)
                    .is_ok()
                    && (self.mutant != Mutant::CapCheckedBeforeWrite || cap_ok);
                let (outcome, slot) = match free {
                    Some(index) if admitted => {
                        store.rec[index] = Some(Rec {
                            state: SessionState::Provisioning,
                            has_target: true,
                            kind,
                            prompt: self.mutant != Mutant::SplitRegistration,
                        });
                        if self.live_workers(store) > self.cap {
                            w.registration_over_cap = true;
                        }
                        if store.upgrading {
                            w.registered_during_upgrade = true;
                        }
                        (Outcome::Done, u8::try_from(index).ok())
                    }
                    _ => (Outcome::Refused, None),
                };
                Self::send(w, Request::Register(u8::try_from(r).ok()?), outcome);
                w.regs[r] = Reg::Sent { guarded, slot };
            }
            Action::RegisterFinish(r) => {
                let Reg::Replied { guarded, slot } = w.regs[r] else {
                    return None;
                };
                if self.mutant == Mutant::SplitRegistration {
                    // The first prompt is a second write, after the child.
                    let slot = usize::from(slot);
                    store.rec[slot] = store.rec[slot].map(|rec| Rec {
                        prompt: true,
                        ..rec
                    });
                }
                if guarded {
                    w.readers -= 1;
                }
                w.regs[r] = Reg::Free;
            }
            Action::StartupDone(index) => {
                let rec = store.rec[index]?;
                store.rec[index] = Some(Rec {
                    state: SessionState::Running,
                    ..rec
                });
                w.alive[index] = true;
            }
            Action::EditBegin(kind, target) => {
                b.ops -= 1;
                if kind == Edit::Repair {
                    w.adm[target] = Adm::Edit;
                    w.writer = true;
                    let requested = store.rec[target]?;
                    let mut recs = [None; N];
                    recs[target] = Some((requested.state, requested.has_target));
                    let mut targets = [0; N];
                    targets[0] = u8::try_from(target).ok()?;
                    w.op = Some(Op {
                        kind,
                        phase: Phase::Locked,
                        holds_gate: true,
                        requester: u8::try_from(target).ok()?,
                        targets,
                        count: 1,
                        cursor: 1,
                        recs,
                        enumerated: [false; N],
                        guards_dropped: false,
                        leased: [false; N],
                        failed: None,
                    });
                } else {
                    // An upload fences only the session it writes to.
                    w.adm[target] = Adm::Edit;
                    let rec = store.rec[target]?;
                    let mut recs = [None; N];
                    recs[target] = Some((rec.state, rec.has_target));
                    let mut targets = [0; N];
                    targets[0] = u8::try_from(target).ok()?;
                    w.op = Some(Op {
                        kind,
                        phase: Phase::Leasing,
                        holds_gate: false,
                        requester: u8::try_from(target).ok()?,
                        targets,
                        count: 1,
                        cursor: 0,
                        recs,
                        enumerated: [false; N],
                        guards_dropped: false,
                        leased: [false; N],
                        failed: None,
                    });
                }
            }
            Action::EditEnumerate => {
                let op = w.op.as_mut()?;
                let durable = self.durable(store);
                let requester = usize::from(op.requester);
                // The workspace owner decides the fence set: its active
                // borrowers, and the owner itself when it is not the session
                // being repaired. `FenceFromRequester` asks the requester.
                let mut ids = match self.mutant {
                    Mutant::RepairIgnoresBorrowers => Vec::new(),
                    Mutant::FenceFromRequester if requester != 0 => Vec::new(),
                    _ => borrowers_to_fence(&durable),
                };
                if requester != 0 && self.mutant != Mutant::FenceFromRequester {
                    ids.push(id(0));
                }
                ids.retain(|candidate| *candidate != id(requester));
                op.targets = [0; N];
                op.targets[0] = op.requester;
                op.count = 1;
                for name in ids {
                    let index = Self::index(&name);
                    op.targets[usize::from(op.count)] = u8::try_from(index).ok()?;
                    op.count += 1;
                    op.enumerated[index] = true;
                    // `RecordReadBeforeAdmission` keeps this early read.
                    op.recs[index] = store.rec[index].map(|rec| (rec.state, rec.has_target));
                }
                op.phase = if op.count > 1 {
                    Phase::Admitting
                } else {
                    Phase::Leasing
                };
                op.cursor = if op.count > 1 { 1 } else { 0 };
            }
            Action::EditAdmit => {
                let op = w.op.as_mut()?;
                let target = usize::from(op.targets[usize::from(op.cursor)]);
                w.adm[target] = Adm::Edit;
                if self.mutant != Mutant::RecordReadBeforeAdmission {
                    op.recs[target] = store.rec[target].map(|rec| (rec.state, rec.has_target));
                }
                op.cursor += 1;
                if op.cursor == op.count {
                    op.phase = Phase::Leasing;
                    op.cursor = 0;
                }
            }
            Action::EditLease => {
                // A fence with no barrier: parked, quiescent, or (under a
                // mutant) an observed verdict.
                w.op.as_mut()?.cursor += 1;
            }
            Action::EditGrant => {
                let op = w.op.as_ref()?;
                let target_u8 = op.targets[usize::from(op.cursor)];
                let target = usize::from(target_u8);
                // The worker decides, atomically with the barrier.
                let outcome = if w.alive[target] && self.idle(w, target) {
                    w.lease[target] = true;
                    Outcome::Done
                } else {
                    Outcome::Refused
                };
                Self::send(w, Request::Grant(target_u8), outcome);
            }
            Action::EditStart => {
                w.op.as_mut()?.phase = Phase::Editing;
            }
            Action::EditDone | Action::EditNotice => {
                // A notice is the upload's poll finding its barrier gone: it
                // cancels the transfer and releases.
                w.op.as_mut()?.phase = Phase::Done;
            }
            Action::EditReleaseApply => {
                let op = w.op.as_mut()?;
                op.phase = Phase::Releasing;
                let targets: Vec<usize> = (0..usize::from(op.count))
                    .map(|slot| usize::from(op.targets[slot]))
                    .collect();
                let leased = op.leased;
                for target in targets {
                    if leased[target] {
                        Self::drop_lease(w, target);
                    }
                }
                // The worker has released; the outcome is on its way.
                Self::send(w, Request::Release, Outcome::Done);
            }
            Action::EditAbort => {
                self.end_op(w);
                store.lease_marker = [false; N];
            }
            Action::ConnectionDrop(session) => {
                b.conn_drop -= 1;
                // The worker sees the connection close and cancels the
                // barrier; commands queued behind it start. The daemon has
                // not found out.
                Self::drop_lease(w, session);
            }
            Action::CancelBarrier(session) => {
                w.dropped[session] = false;
                Self::drop_lease(w, session);
            }
            Action::ClientDisconnect => {
                b.disconnect -= 1;
                let op = w.op.as_mut()?;
                op.guards_dropped = true;
                let holds_gate = op.holds_gate;
                op.holds_gate = false;
                let targets: Vec<usize> = (0..usize::from(op.count))
                    .map(|slot| usize::from(op.targets[slot]))
                    .collect();
                let leased = std::mem::take(&mut op.leased);
                for target in targets {
                    if w.adm[target] == Adm::Edit {
                        w.adm[target] = Adm::Free;
                    }
                    if leased[target] {
                        if w.lease[target] {
                            w.dropped[target] = true;
                        }
                        w.held[target] = false;
                    }
                }
                if holds_gate {
                    w.writer = false;
                }
            }
            Action::WakeCheck(index) => {
                b.wakes -= 1;
                w.wake[index] = Wake::Checked;
            }
            Action::WakeAdmit(index) => {
                w.adm[index] = Adm::Wake;
                w.wake[index] = Wake::Admitted;
            }
            Action::WakeCommit(index) => {
                // The store decides; the outcome goes back in a reply.
                let refused = store.upgrading
                    || (self.wake_cap_in_commit
                        && slot_available(
                            &self.durable(store),
                            SubagentKind::Worker,
                            Some(&id(index)),
                        )
                        .is_err());
                let outcome = if refused {
                    // The container is being upgraded, or the cap is full:
                    // the child stays parked.
                    Outcome::Refused
                } else {
                    let rec = store.rec[index]?;
                    store.rec[index] = Some(Rec {
                        state: SessionState::Running,
                        ..rec
                    });
                    w.alive[index] = true;
                    w.woken = true;
                    if self.live_workers(store) > self.cap {
                        w.wake_over_cap = true;
                    }
                    Outcome::Done
                };
                Self::send(w, Request::Wake(u8::try_from(index).ok()?), outcome);
                w.wake[index] = Wake::Sent;
            }
            Action::UpgradeBegin => {
                b.upgrades -= 1;
                store.upgrading = true;
            }
            Action::UpgradeEnd => {
                store.upgrading = false;
            }
            Action::Park(index) => {
                b.parks -= 1;
                let rec = store.rec[index]?;
                store.rec[index] = Some(Rec {
                    state: SessionState::Parked,
                    ..rec
                });
                w.alive[index] = false;
            }
            Action::Teardown(index) => {
                let rec = store.rec[index]?;
                store.rec[index] = Some(Rec {
                    has_target: false,
                    ..rec
                });
                w.alive[index] = false;
                w.turn[index] = false;
                w.task[index] = false;
            }
            Action::ResumeBegin(index) => {
                b.resume -= 1;
                // The gate admitted the resume; it holds the read side until
                // its commit's reply arrives. `ResumeSkipsGate` never took it,
                // and `ResumeReleasesGuardEarly` lets go at once.
                let guard = self.mutant != Mutant::ResumeSkipsGate
                    && self.mutant != Mutant::ResumeReleasesGuardEarly;
                if guard {
                    w.readers += 1;
                }
                w.resume[index] = Resuming::Begun { guard };
            }
            Action::ResumeCommit(index) => {
                let Resuming::Begun { guard } = w.resume[index] else {
                    return None;
                };
                let rec = store.rec[index]?;
                store.rec[index] = Some(Rec {
                    state: SessionState::Provisioning,
                    has_target: true,
                    ..rec
                });
                Self::send(w, Request::Resume(u8::try_from(index).ok()?), Outcome::Done);
                w.resume[index] = Resuming::Sent { guard };
            }
            Action::Prompt(session) => {
                b.prompts -= 1;
                if w.lease[session] {
                    w.queued[session] = true;
                } else {
                    w.turn[session] = true;
                }
            }
            Action::TurnEnds(session, spawns_task) => {
                w.turn[session] = false;
                w.task[session] = spawns_task;
            }
            Action::TaskEnds(session) => {
                w.task[session] = false;
            }
            Action::ReplaceBegin(index) => {
                b.replace -= 1;
                // The worker decides, atomically with the barrier.
                w.adm[index] = Adm::Replace;
                let outcome = if self.idle(w, index) {
                    w.lease[index] = true;
                    Outcome::Done
                } else {
                    Outcome::Refused
                };
                w.replacing = Some(Rep {
                    session: u8::try_from(index).ok()?,
                    phase: RepPhase::Granted,
                });
                Self::send(w, Request::ReplaceGrant, outcome);
                if outcome == Outcome::Done && w.goal[index] {
                    // The legacy-goal path: BeginCheckpoint first, then a
                    // confirmation under the same command ID.
                    let accepted = RelayCommand::BeginCheckpoint {
                        reason: Some("idle worker replacement".into()),
                        preserves_uncertain_steering: false,
                    };
                    let confirmed = reservation_barrier(
                        (self.mutant != Mutant::ConfirmWithFreshBarrier).then_some(&accepted),
                        RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL,
                    );
                    if confirmed != accepted {
                        w.shape_conflict = true;
                    }
                }
            }
            Action::ReplaceAbort => {
                // The daemon gives up and drops the connection; the barrier
                // it never learned of is cancelled when the worker sees that.
                let rep = w.replacing.take()?;
                let index = usize::from(rep.session);
                w.adm[index] = Adm::Free;
                if self.mutant != Mutant::LostReplyKeepsConnection && w.lease[index] {
                    w.dropped[index] = true;
                }
            }
            Action::ReplaceEnd => {
                // The worker releases the barrier; the outcome is on its way.
                let rep = w.replacing.as_mut()?;
                rep.phase = RepPhase::Released;
                let index = usize::from(rep.session);
                Self::drop_lease(w, index);
                Self::send(w, Request::ReplaceRelease, Outcome::Done);
            }
            Action::WorkerCrash(session) => {
                b.worker_crash -= 1;
                w.fired_worker_crash = true;
                w.alive[session] = false;
                // The turn dies with the process; the journal keeps the prompt
                // that was in flight.
                w.inflight[session] = w.turn[session];
                w.turn[session] = false;
                w.task[session] = false;
                // A barrier is in the worker's memory: the crash takes it.
                w.lease[session] = false;
                // A barrier that was waiting to be cancelled is gone too.
                w.dropped[session] = false;
            }
            Action::WorkerRecover(session) => {
                w.alive[session] = true;
                // The relay's own recovery decides what the journal leaves to
                // run; nothing holds a barrier after a crash, so it starts.
                let runs = restart_recovery(w.inflight[session], w.queued[session]);
                if runs && w.inflight[session] {
                    w.resumed_after_crash = true;
                }
                w.inflight[session] = false;
                w.queued[session] = false;
                w.turn[session] = runs;
            }
            Action::Deliver(request) => {
                let at = w.flights.iter().position(|f| f.request == request)?;
                let flight = w.flights.remove(at);
                self.complete(w, store, flight, true);
            }
            Action::Lose(request) => {
                let at = w.flights.iter().position(|f| f.request == request)?;
                let flight = w.flights.remove(at);
                b.lost -= 1;
                w.lost_replies |= lost_bit(flight.request, flight.outcome);
                self.complete(w, store, flight, false);
            }
            Action::DaemonCrash => {
                b.crash -= 1;
                w.fired_daemon_crash = true;
                w.readers = 0;
                w.writer = false;
                w.regs = [Reg::Free; 2];
                w.op = None;
                w.replacing = None;
                w.wake = [Wake::Off; N];
                w.resume = [Resuming::Off; N];
                // Replies to a caller that is gone are never heard.
                w.flights.clear();
                for session in 0..N {
                    w.adm[session] = Adm::Free;
                    w.held[session] = false;
                    // Every connection closes; the worker cancels each
                    // barrier when it sees that.
                    if w.lease[session] {
                        w.dropped[session] = true;
                    }
                }
            }
        }
        Some(n)
    }

    fn properties(&self) -> Vec<Property<Self>> {
        let all = vec![
            Property::always("registration_excluded_from_repair", |_, s: &State| {
                let Some(op) = &s.world.op else { return true };
                if op.kind != Edit::Repair
                    || !matches!(op.phase, Phase::Admitting | Phase::Leasing | Phase::Editing)
                {
                    return true;
                }
                (1..N).all(|index| {
                    !s.store.rec[index].is_some_and(|rec| rec.state.is_active())
                        || op.enumerated[index]
                        || index == usize::from(op.requester)
                })
            }),
            // The fence set is the workspace owner and every active sibling,
            // whichever session the repair was asked for.
            Property::always("repair_fence_set_is_owner_and_siblings", |_, s: &State| {
                let Some(op) = &s.world.op else { return true };
                if op.kind != Edit::Repair
                    || !matches!(op.phase, Phase::Admitting | Phase::Leasing | Phase::Editing)
                {
                    return true;
                }
                (0..N).all(|index| {
                    index == usize::from(op.requester)
                        || !s.store.rec[index].is_some_and(|rec| rec.state.is_active())
                        || op.targets[..usize::from(op.count)]
                            .contains(&u8::try_from(index).unwrap_or(u8::MAX))
                })
            }),
            Property::always("no_edit_while_registering", |_, s: &State| {
                s.world
                    .op
                    .as_ref()
                    .is_none_or(|op| op.kind != Edit::Repair || op.phase != Phase::Editing)
                    || s.world.readers == 0
            }),
            Property::always("repair_fences_checkout", edit_fenced),
            Property::always("upload_fences_its_target", |_, s: &State| {
                let w = &s.world;
                let Some(op) = &w.op else { return true };
                if op.kind != Edit::Upload || op.phase != Phase::Editing {
                    return true;
                }
                let target = usize::from(op.targets[0]);
                // Fenced by its barrier, or by having no worker; the admission
                // keeps a restarted worker from starting until the write ends.
                w.adm[target] == Adm::Edit
                    && (w.lease[target] || !w.alive[target])
                    && !w.turn[target]
            }),
            // A lease the daemon knows it holds keeps the session's admission.
            Property::always("lease_implies_admission", |_, s: &State| {
                (0..N).all(|index| {
                    !s.world.held[index] || matches!(s.world.adm[index], Adm::Edit | Adm::Replace)
                })
            }),
            // A barrier the daemon does not hold (its reply was lost) stays
            // only until the daemon drops the connection and the worker
            // cancels it: it is never forgotten.
            Property::always("orphaned_barrier_is_cancelled", |_, s: &State| {
                let w = &s.world;
                (0..N).all(|index| {
                    let index_u8 = u8::try_from(index).unwrap_or(u8::MAX);
                    !w.lease[index]
                        || w.held[index]
                        || w.dropped[index]
                        || w.op.as_ref().is_some_and(|op| op.failed == Some(index_u8))
                        || w.flights.iter().any(|flight| {
                            flight.request == Request::Grant(index_u8)
                                && flight.outcome == Outcome::Done
                        })
                        || w.replacing.is_some_and(|rep| {
                            usize::from(rep.session) == index
                                && matches!(rep.phase, RepPhase::Granted | RepPhase::Failed)
                        })
                })
            }),
            Property::always("lease_only_when_quiet", |_, s: &State| {
                (0..N).all(|index| {
                    !s.world.lease[index] || (!s.world.turn[index] && !s.world.task[index])
                })
            }),
            Property::always("no_durable_lease", |_, s: &State| {
                s.world.op.is_some() || !s.store.lease_marker.iter().any(|held| *held)
            }),
            Property::always("registration_within_cap", |_, s: &State| {
                !s.world.registration_over_cap
            }),
            Property::always("one_live_oracle", |_, s: &State| {
                (1..N)
                    .filter(|index| {
                        s.store.rec[*index].is_some_and(|rec| {
                            rec.kind == SubagentKind::Oracle && rec.state.can_receive_child_work()
                        })
                    })
                    .count()
                    <= 1
            }),
            Property::always("no_registration_during_upgrade", |_, s: &State| {
                !s.world.registered_during_upgrade
            }),
            Property::always("wake_within_cap", |_, s: &State| !s.world.wake_over_cap),
            Property::always("provisioning_has_first_prompt", |_, s: &State| {
                // Between the child's write and its prompt's write the
                // registration is still in flight; once it is not, the child
                // has its prompt or does not exist.
                s.world
                    .regs
                    .iter()
                    .any(|reg| matches!(reg, Reg::Sent { slot: Some(_), .. } | Reg::Replied { .. }))
                    || (1..N).all(|index| {
                        s.store.rec[index]
                            .is_none_or(|rec| rec.state != SessionState::Provisioning || rec.prompt)
                    })
            }),
            Property::always("confirm_keeps_barrier", |_, s: &State| {
                !s.world.shape_conflict
            }),
            Property::always("idle_verdicts_agree", |m: &Borrow, s: &State| {
                (0..N).all(|index| {
                    let facts = m.facts(&s.world, index);
                    let verdict = idle_for(
                        &facts,
                        &IdleContext::new(m.harness, WorkerReplacement::Other),
                        NOW_MS,
                    );
                    verdict.is_idle()
                        == safe_to_replace_for(&facts, m.harness, WorkerReplacement::Other)
                        && verdict.is_idle()
                            == replacement_blockers(&facts, m.harness, WorkerReplacement::Other)
                                .is_empty()
                })
            }),
            Property::always("borrow_settles", |m: &Borrow, s: &State| {
                !crate::model_check::is_terminal(m, s) || settled(s)
            }),
            Property::sometimes("upload_notices_a_lost_barrier", |_, s: &State| {
                let w = &s.world;
                w.op.as_ref().is_some_and(|op| {
                    op.kind == Edit::Upload
                        && op.phase == Phase::Done
                        && w.held[usize::from(op.targets[0])]
                        && !w.lease[usize::from(op.targets[0])]
                })
            }),
            Property::sometimes("reply_lost_grant", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Grant(0), Outcome::Done) != 0
            }),
            Property::sometimes("reply_lost_release", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Release, Outcome::Done) != 0
            }),
            Property::sometimes("reply_lost_replace_grant", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::ReplaceGrant, Outcome::Done) != 0
            }),
            Property::sometimes("reply_lost_replace_release", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::ReplaceRelease, Outcome::Done) != 0
            }),
            Property::sometimes("reply_lost_register", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Register(0), Outcome::Done) != 0
            }),
            Property::sometimes("reply_lost_wake", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Wake(0), Outcome::Done) != 0
            }),
            Property::sometimes("reply_lost_resume", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Resume(0), Outcome::Done) != 0
            }),
            Property::sometimes("refusal_lost_grant", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Grant(0), Outcome::Refused) != 0
            }),
            Property::sometimes("refusal_lost_replace_grant", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::ReplaceGrant, Outcome::Refused) != 0
            }),
            Property::sometimes("refusal_lost_register", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Register(0), Outcome::Refused) != 0
            }),
            Property::sometimes("refusal_lost_wake", |_, s: &State| {
                s.world.lost_replies & lost_bit(Request::Wake(0), Outcome::Refused) != 0
            }),
            Property::sometimes("daemon_crash_fired", |_, s: &State| {
                s.world.fired_daemon_crash
            }),
            Property::sometimes("worker_crash_fired", |_, s: &State| {
                s.world.fired_worker_crash
            }),
            Property::sometimes("interrupted_turn_resumes", |_, s: &State| {
                s.world.resumed_after_crash
            }),
            Property::sometimes("lost_reply_leaves_a_barrier", |_, s: &State| {
                let w = &s.world;
                (0..N).any(|index| {
                    w.lease[index]
                        && !w.held[index]
                        && w.op.as_ref().is_some_and(|op| op.failed.is_some())
                })
            }),
            Property::sometimes("oracle_registration_refused", |_, s: &State| {
                s.world.refused_oracle
            }),
            Property::sometimes("upgrade_registration_refused", |_, s: &State| {
                s.world.refused_upgrade
            }),
            Property::sometimes("goal_session_is_leasable", |_, s: &State| {
                (0..N).any(|index| s.world.lease[index] && s.world.goal[index])
            }),
            Property::sometimes("repair_edits", |_, s: &State| {
                s.world
                    .op
                    .as_ref()
                    .is_some_and(|op| op.kind == Edit::Repair && op.phase == Phase::Editing)
            }),
            Property::sometimes("repair_on_a_borrower_edits", |_, s: &State| {
                s.world.op.as_ref().is_some_and(|op| {
                    op.kind == Edit::Repair && op.phase == Phase::Editing && op.requester != 0
                })
            }),
            Property::sometimes("repair_leases_a_borrower", |_, s: &State| {
                s.world.op.as_ref().is_some_and(|op| {
                    op.kind == Edit::Repair
                        && op.phase == Phase::Editing
                        && (1..N).any(|index| s.world.lease[index])
                })
            }),
            Property::sometimes("repair_edits_with_a_parked_borrower", |_, s: &State| {
                s.world.op.as_ref().is_some_and(|op| {
                    op.kind == Edit::Repair
                        && op.phase == Phase::Editing
                        && (1..N).any(|index| {
                            s.store.rec[index].is_some_and(|rec| rec.state == SessionState::Parked)
                        })
                })
            }),
            Property::sometimes("registration_commits", |_, s: &State| {
                s.world
                    .regs
                    .iter()
                    .any(|reg| matches!(reg, Reg::Sent { slot: Some(_), .. } | Reg::Replied { .. }))
            }),
            Property::sometimes("prompt_queues_behind_barrier", |_, s: &State| {
                s.world.queued.iter().any(|queued| *queued)
            }),
            Property::sometimes("wake_commits", |_, s: &State| s.world.woken),
            Property::sometimes("upload_writes", |_, s: &State| {
                s.world
                    .op
                    .as_ref()
                    .is_some_and(|op| op.kind == Edit::Upload && op.phase == Phase::Editing)
            }),
        ];
        let wanted: Option<&[&str]> = match self.mutant {
            Mutant::None => None,
            Mutant::NoRegistrationGate => Some(&[
                "registration_excluded_from_repair",
                "no_edit_while_registering",
            ]),
            Mutant::ReviewerBypassesGate => Some(&["registration_excluded_from_repair"]),
            Mutant::ErroredBorrowerQuiescent
            | Mutant::RecordReadBeforeAdmission
            | Mutant::RepairIgnoresBorrowers
            | Mutant::VerdictInsteadOfLease
            | Mutant::GuardsDroppedOnDisconnect => Some(&["repair_fences_checkout"]),
            Mutant::FenceFromRequester => Some(&["repair_fence_set_is_owner_and_siblings"]),
            Mutant::LeaseMarkerSurvivesCrash => Some(&["no_durable_lease"]),
            Mutant::SplitRegistration => Some(&["provisioning_has_first_prompt"]),
            Mutant::CapCheckedBeforeWrite => Some(&["registration_within_cap"]),
            Mutant::IdleGoalIsWork => Some(&["goal_session_is_leasable"]),
            Mutant::NativeTaskIgnored => Some(&["lease_only_when_quiet"]),
            Mutant::ConfirmWithFreshBarrier => Some(&["confirm_keeps_barrier"]),
            Mutant::OracleRuleDropped => Some(&["one_live_oracle"]),
            Mutant::ResumeSkipsGate | Mutant::ResumeReleasesGuardEarly => {
                Some(&["registration_excluded_from_repair"])
            }
            Mutant::AbortSkipsRelease => Some(&["lease_implies_admission", "borrow_settles"]),
            Mutant::LostReplyKeepsConnection => {
                Some(&["orphaned_barrier_is_cancelled", "borrow_settles"])
            }
            Mutant::UploadSkipsLease => Some(&["upload_fences_its_target"]),
            Mutant::UpgradeFenceDropped => Some(&["no_registration_during_upgrade"]),
        };
        match wanted {
            None => all,
            Some(wanted) => all
                .into_iter()
                .filter(|property| wanted.contains(&property.name))
                .collect(),
        }
    }
}

/// While a repair edits, every active member of the workspace is held
/// still: its foreground admission is held by the repair, it is leased,
/// parked or has no live worker, and none runs a turn.
fn edit_fenced(_: &Borrow, s: &State) -> bool {
    let Some(op) = &s.world.op else { return true };
    if op.kind != Edit::Repair || op.phase != Phase::Editing {
        return true;
    }
    (0..N).all(|index| {
        let Some(rec) = s.store.rec[index] else {
            return true;
        };
        if !rec.state.is_active() {
            return true;
        }
        let w = &s.world;
        w.adm[index] == Adm::Edit
            && (w.lease[index] || rec.state == SessionState::Parked || !w.alive[index])
            && !w.turn[index]
    })
}

/// Nothing is held: the gate is free, no operation runs, every admission is
/// free and no lease survives.
fn settled(s: &State) -> bool {
    let w = &s.world;
    w.readers == 0
        && !w.writer
        && w.regs.iter().all(|reg| *reg == Reg::Free)
        && w.adm.iter().all(|adm| *adm == Adm::Free)
        && w.lease.iter().all(|held| !held)
        && w.held.iter().all(|held| !held)
        && w.dropped.iter().all(|dropped| !dropped)
        && w.op.is_none()
        && w.replacing.is_none()
        && w.flights.is_empty()
        && w.resume.iter().all(|resume| *resume == Resuming::Off)
        && w.wake.iter().all(|wake| *wake == Wake::Off)
        && !s.store.lease_marker.iter().any(|held| *held)
        && !s.store.upgrading
}

/// One bit per request kind and outcome, set when a reply of that kind is
/// lost on the way to its caller.
const fn lost_bit(request: Request, outcome: Outcome) -> u16 {
    let kind = match request {
        Request::Grant(_) => 0,
        Request::Release => 1,
        Request::ReplaceGrant => 2,
        Request::ReplaceRelease => 3,
        Request::Register(_) => 4,
        Request::Wake(_) => 5,
        Request::Resume(_) => 6,
    };
    1 << (kind
        + if matches!(outcome, Outcome::Refused) {
            7
        } else {
            0
        })
}

impl Borrow {
    /// The fault witnesses this scenario must reach, derived from what it
    /// can do: both crashes, a lost reply for each kind of request it can
    /// send, and a lost refusal for each kind that can be refused. Adding a
    /// request to a scenario's budget adds its witness.
    fn fault_witnesses(&self) -> Vec<&'static str> {
        let b = &self.budget;
        let any = |state: SessionState| {
            self.init
                .iter()
                .flatten()
                .flatten()
                .any(|rec| rec.state == state)
        };
        let mut witnesses = vec!["daemon_crash_fired", "worker_crash_fired"];
        if b.ops > 0 {
            witnesses.extend(["reply_lost_grant", "reply_lost_release"]);
            if b.prompts > 0 {
                witnesses.push("refusal_lost_grant");
            }
        }
        if b.replace > 0 {
            witnesses.extend(["reply_lost_replace_grant", "reply_lost_replace_release"]);
            if b.prompts > 0 {
                witnesses.push("refusal_lost_replace_grant");
            }
        }
        if b.regs > 0 {
            let free_slot = self
                .init
                .iter()
                .any(|slots| slots.iter().any(Option::is_none));
            let full = self
                .init
                .iter()
                .any(|slots| slots.iter().all(Option::is_some));
            if free_slot {
                witnesses.push("reply_lost_register");
            }
            // A full workspace, a second oracle, or an upgrade refuses.
            if full || b.regs >= 2 && self.kinds.contains(&SubagentKind::Oracle) || b.upgrades > 0 {
                witnesses.push("refusal_lost_register");
            }
        }
        // A wake needs a parked child and room under the cap.
        let wakeable = self.init.iter().any(|slots| {
            slots
                .iter()
                .flatten()
                .any(|rec| rec.state == SessionState::Parked)
                && slots
                    .iter()
                    .flatten()
                    .filter(|rec| rec.state.has_live_worker())
                    .count()
                    < self.cap
        });
        if b.wakes > 0 && wakeable {
            witnesses.push("reply_lost_wake");
            if b.upgrades > 0 {
                witnesses.push("refusal_lost_wake");
            }
        }
        if self.resume_reachable && b.resume > 0 && any(SessionState::Stopped) {
            witnesses.push("reply_lost_resume");
        }
        witnesses
    }
}

/// What the worker's journal leaves to run after a restart, decided by the
/// relay's own recovery: `dispatch_machine::recover` picks the in-flight
/// prompt, `step` interrupts it with reason `WorkerRestarted` (which queues a
/// restart continuation at the front of the queue), the observation is applied
/// to the snapshot, and `apply_session_restarted` settles the rest. Returns
/// whether a command is left queued, which the worker starts as soon as no
/// barrier holds it back.
fn restart_recovery(in_flight: bool, queued: bool) -> bool {
    use crate::relay::dispatch_machine::{
        DispatchEffect, DispatchEvent, InterruptDecision, recover, step,
    };
    use crate::relay::{
        HandledRelayCommand, QueuedRelayPrompt, RelayDispatchRecord, RelayDispatchState,
        RelaySnapshot,
    };
    use agent_client_protocol::v1::schema::ContentBlock;
    use std::borrow::Cow;

    let mut snapshot = RelaySnapshot::new("model".into());
    let mut add = |id: &str, state: RelayDispatchState, ordinal: u64| {
        snapshot.dispatches.insert(
            id.into(),
            RelayDispatchRecord {
                command: RelayCommand::Prompt {
                    prompt: vec![ContentBlock::from("work")],
                },
                state,
            },
        );
        snapshot.handled_commands.insert(
            id.into(),
            HandledRelayCommand {
                accepted_ordinal: ordinal,
                terminal_identity: None,
                terminal_ordinal: None,
                outcome: None,
                failure: None,
            },
        );
    };
    if in_flight {
        add("turn", RelayDispatchState::InFlight, 1);
    }
    if queued {
        add("queued", RelayDispatchState::Queued, 2);
        snapshot.queued_prompts.push(QueuedRelayPrompt {
            command_id: "queued".into(),
            created_at_ms: 0,
        });
    }
    snapshot.latest_ordinal = 2;
    let (mut machine, mut effects) = recover(Cow::Owned(snapshot.clone()));
    let Some(DispatchEffect::RecoveryCommands(ids)) = effects.pop() else {
        panic!("recovery lists the in-flight commands");
    };
    for id in ids {
        step(
            &mut machine,
            DispatchEvent::RecoverCommand {
                command_id: id.clone(),
            },
        );
        let Some(DispatchEffect::Interrupted(Ok(InterruptDecision::Record(observation)))) = step(
            &mut machine,
            DispatchEvent::Interrupt {
                command_id: id,
                reason: crate::event_outcome::OutcomeReason::WorkerRestarted,
                message: "worker restarted".into(),
            },
        )
        .pop() else {
            panic!("recovery interrupts the command");
        };
        let ordinal = snapshot.latest_ordinal + 1;
        snapshot
            .apply_stateful_observation(
                observation.stateful().expect("a stateful observation"),
                ordinal,
                0,
                "digest",
            )
            .expect("the interruption applies");
        snapshot.advance_frontier(ordinal, "digest".into());
    }
    snapshot.apply_session_restarted();
    !snapshot.queued_prompts.is_empty()
}

/// The actions of a counterexample, for the test output.
fn actions_of(path: stateright::Path<State, Action>) -> Vec<Action> {
    path.into_actions()
}

/// Single-threaded breadth-first search: deterministic, shortest paths.
fn run(model: Borrow) -> impl Checker<Borrow> {
    model.checker().threads(1).spawn_bfs().join()
}

/// Properties that production does not satisfy yet; each has a known-defect
/// test below and a variant that fixes it.
const KNOWN_DEFECTS: &[&str] = &["wake_within_cap"];

/// The reachability witnesses a scenario must reach, besides the three
/// faults every scenario must fire. A scenario that silently disables one of
/// them fails its own test.
fn required_witnesses(name: &str) -> &'static [&'static str] {
    match name {
        "gate" => &["registration_commits", "lost_reply_leaves_a_barrier"],
        "registration" => &[
            "registration_commits",
            "oracle_registration_refused",
            "upgrade_registration_refused",
        ],
        "errored" => &["registration_commits", "lost_reply_leaves_a_barrier"],
        "fence" => &[
            "interrupted_turn_resumes",
            "repair_edits",
            "repair_on_a_borrower_edits",
            "repair_leases_a_borrower",
            "repair_edits_with_a_parked_borrower",
            "prompt_queues_behind_barrier",
            "goal_session_is_leasable",
            "wake_commits",
            "lost_reply_leaves_a_barrier",
        ],
        "cap" => &["registration_commits", "wake_commits"],
        "upload" => &[
            "upload_writes",
            "upload_notices_a_lost_barrier",
            "lost_reply_leaves_a_barrier",
        ],
        _ => &[],
    }
}

/// Every property holds on one scenario, except the known defect (the wake
/// cap race), and the scenario reaches its witnesses and fires every fault.
fn check_scenario(name: &str, scenario: Scenario) {
    let started = std::time::Instant::now();
    let model = scenario(Mutant::None);
    crate::model_check::assert_acyclic(&model);
    let properties = model.properties();
    let faults = model.fault_witnesses();
    let checker = run(model);
    for property in properties {
        if matches!(property.expectation, stateright::Expectation::Always)
            && !KNOWN_DEFECTS.contains(&property.name)
        {
            checker.assert_no_discovery(property.name);
        }
    }
    for witness in faults.iter().chain(required_witnesses(name)) {
        assert!(
            checker.discovery(witness).is_some(),
            "scenario {name} never reaches {witness}"
        );
    }
    println!(
        "{name}: {} states, {} unique, {:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
}

/// The model relies on the relay's recovery leaving an interrupted turn as a
/// queued continuation. If that changes, the model must change with it.
#[test]
fn a_restart_leaves_an_interrupted_turn_queued() {
    assert!(restart_recovery(true, false));
    assert!(restart_recovery(false, true));
    assert!(!restart_recovery(false, false));
}

/// No scenario or test can turn a fault off: the model refuses to start.
#[test]
#[should_panic(expected = "may not disable a fault")]
fn a_model_with_a_fault_off_is_refused() {
    let mut model = Borrow::gate(Mutant::None);
    model.budget.lost = 0;
    let _ = model.init_states();
}

#[test]
fn borrow_machine_registration_scenario() {
    check_scenario("registration", Borrow::registration);
}

#[test]
fn borrow_machine_gate_scenario() {
    check_scenario("gate", Borrow::gate);
}

#[test]
fn borrow_machine_fence_scenario() {
    check_scenario("fence", Borrow::repair_scenario);
}

#[test]
fn borrow_machine_errored_scenario() {
    check_scenario("errored", Borrow::errored);
}

#[test]
fn borrow_machine_cap_scenario() {
    check_scenario("cap", Borrow::cap);
}

#[test]
fn borrow_machine_upload_scenario() {
    check_scenario("upload", Borrow::upload);
}

#[test]
fn borrow_machine_resume_scenario() {
    check_scenario("resume", Borrow::resume);
}

/// One mutant per catalogued defect that a pure decision can express. Each
/// runs on the smallest scenario that can show it.
#[test]
fn borrow_machine_mutants() {
    for (mutant, scenario, property) in [
        (
            Mutant::NoRegistrationGate,
            Borrow::gate as Scenario,
            "registration_excluded_from_repair",
        ),
        (
            Mutant::NoRegistrationGate,
            Borrow::gate,
            "no_edit_while_registering",
        ),
        (
            Mutant::ReviewerBypassesGate,
            Borrow::gate,
            "registration_excluded_from_repair",
        ),
        (
            Mutant::ErroredBorrowerQuiescent,
            Borrow::errored,
            "repair_fences_checkout",
        ),
        (
            Mutant::RecordReadBeforeAdmission,
            Borrow::repair_scenario,
            "repair_fences_checkout",
        ),
        (
            Mutant::RepairIgnoresBorrowers,
            Borrow::repair_scenario,
            "repair_fences_checkout",
        ),
        (
            Mutant::FenceFromRequester,
            Borrow::repair_scenario,
            "repair_fence_set_is_owner_and_siblings",
        ),
        (
            Mutant::AbortSkipsRelease,
            Borrow::repair_scenario,
            "lease_implies_admission",
        ),
        (
            Mutant::LostReplyKeepsConnection,
            Borrow::repair_scenario,
            "orphaned_barrier_is_cancelled",
        ),
        (
            Mutant::AbortSkipsRelease,
            Borrow::repair_scenario,
            "borrow_settles",
        ),
        (
            Mutant::UploadSkipsLease,
            Borrow::upload,
            "upload_fences_its_target",
        ),
        (
            Mutant::VerdictInsteadOfLease,
            Borrow::repair_scenario,
            "repair_fences_checkout",
        ),
        (
            Mutant::LeaseMarkerSurvivesCrash,
            Borrow::repair_scenario,
            "no_durable_lease",
        ),
        (
            Mutant::SplitRegistration,
            Borrow::gate,
            "provisioning_has_first_prompt",
        ),
        (
            Mutant::CapCheckedBeforeWrite,
            Borrow::cap,
            "registration_within_cap",
        ),
        (
            Mutant::NativeTaskIgnored,
            Borrow::repair_scenario,
            "lease_only_when_quiet",
        ),
        (
            Mutant::ConfirmWithFreshBarrier,
            Borrow::repair_scenario,
            "confirm_keeps_barrier",
        ),
        (
            Mutant::OracleRuleDropped,
            Borrow::registration,
            "one_live_oracle",
        ),
        (
            Mutant::ResumeReleasesGuardEarly,
            Borrow::resume,
            "registration_excluded_from_repair",
        ),
        (
            Mutant::ResumeSkipsGate,
            Borrow::resume,
            "registration_excluded_from_repair",
        ),
        (
            Mutant::UpgradeFenceDropped,
            Borrow::registration,
            "no_registration_during_upgrade",
        ),
    ] {
        let checker = run(scenario(mutant));
        println!(
            "{mutant:?} -> {property}: {:?}",
            actions_of(checker.assert_any_discovery(property))
        );
    }
}

/// 95d83357d: the request owns the guards; a disconnect drops them while the
/// edit still runs.
#[test]
fn guards_dropped_on_disconnect_mutant() {
    let mut model = Borrow::repair_scenario(Mutant::GuardsDroppedOnDisconnect);
    model.budget.disconnect = 1;
    let checker = run(model);
    println!(
        "GuardsDroppedOnDisconnect: {:?}",
        actions_of(checker.assert_any_discovery("repair_fences_checkout"))
    );
}

/// 8043956a3: an idle goal read as work stops the session being leased. The
/// property is a reachability witness, so the mutant makes it unreachable.
#[test]
fn idle_goal_is_work_mutant() {
    run(Borrow::repair_scenario(Mutant::IdleGoalIsWork))
        .assert_no_discovery("goal_session_is_leasable");
    let _ =
        run(Borrow::repair_scenario(Mutant::None)).assert_any_discovery("goal_session_is_leasable");
}

/// b8d19a95f at the verdict itself, for the harness whose provider state
/// matters: Antigravity with a running native task.
#[test]
fn native_task_mutant_for_antigravity() {
    let mut model = Borrow::repair_scenario(Mutant::NativeTaskIgnored);
    model.harness = HarnessKind::Antigravity;
    let checker = run(model);
    println!(
        "NativeTaskIgnored (Antigravity): {:?}",
        actions_of(checker.assert_any_discovery("lease_only_when_quiet"))
    );
}

/// Known defect: a wake checks the live-worker cap against a separately
/// loaded snapshot, and the commit that makes the child `Running` does not
/// check it again. Two concurrent wakes both pass. The variant that checks
/// inside the commit has no counterexample.
#[test]
fn known_defect_wake_cap_race() {
    let mut model = Borrow::cap(Mutant::None);
    model.budget.regs = 0;
    model.budget.parks = 0;
    println!(
        "wake cap race: {:?}",
        actions_of(run(model.clone()).assert_any_discovery("wake_within_cap"))
    );
    model.wake_cap_in_commit = true;
    run(model).assert_no_discovery("wake_within_cap");
}

/// Known defect: a repair never looks at its leases again after it holds
/// them. When a lease's connection fails while the worker lives, the worker
/// cancels the barrier and starts what was queued behind it, and the repair
/// goes on editing. See the report.
#[test]
fn known_defect_connection_drop_unfences_a_repair() {
    let mut model = Borrow::repair_scenario(Mutant::None);
    // Narrow the other actions, not the faults, so the counterexample reads
    // short: every fault stays on.
    model.budget.conn_drop = 1;
    model.budget.wakes = 0;
    model.budget.replace = 0;
    println!(
        "connection drop during repair: {:?}",
        actions_of(run(model).assert_any_discovery("repair_fences_checkout"))
    );
}

/// The upload polls its barrier every 250 ms, so it notices a lost barrier
/// and stops, but a prompt queued behind the barrier starts a turn before
/// the poll runs. The window is the poll interval.
#[test]
fn known_defect_connection_drop_opens_a_window_in_an_upload() {
    let mut model = Borrow::upload(Mutant::None);
    model.budget.conn_drop = 1;
    model.budget.wakes = 0;
    model.budget.regs = 0;
    println!(
        "connection drop during upload: {:?}",
        actions_of(run(model).assert_any_discovery("upload_fences_its_target"))
    );
}

/// Deeper budgets: a repair and an upload in one run, with a registration
/// and a park, in one scenario with a free slot.
#[test]
#[ignore = "deeper budgets; run with --ignored"]
fn borrow_machine_model_deep() {
    let mut model = Borrow::repair_scenario(Mutant::None);
    model.uploads = true;
    // One running borrower and a free slot; no wakes or replacements, so the
    // faults can repeat.
    model.init = vec![[Some(rec(SessionState::Running, SubagentKind::Worker)), None]];
    model.budget.regs = 1;
    model.budget.parks = 1;
    model.budget.wakes = 0;
    model.budget.replace = 0;
    model.budget.ops = 2;
    let properties = model.properties();
    let faults = model.fault_witnesses();
    let checker = run(model);
    for witness in faults
        .iter()
        .chain(&["registration_commits", "upload_writes", "repair_edits"])
    {
        assert!(
            checker.discovery(witness).is_some(),
            "the deeper run never reaches {witness}"
        );
    }
    for property in properties {
        if matches!(property.expectation, stateright::Expectation::Always)
            && !KNOWN_DEFECTS.contains(&property.name)
        {
            checker.assert_no_discovery(property.name);
        }
    }
    println!(
        "states: {} total, {} unique",
        checker.state_count(),
        checker.unique_state_count()
    );
}
