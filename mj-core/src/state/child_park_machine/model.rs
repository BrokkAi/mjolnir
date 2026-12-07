//! Bounded model of one sub-agent's worker ownership: park, wake, close and
//! startup-failure stop, under crashes, a draining handoff, worker
//! replacement and concurrent input. It runs the production decisions of
//! `child_park_machine`, `move_machine` and `worker_restart_machine`.
//!
//! The durable store (record, native id, restart intent, outbox mail, startup
//! group) is separate from the volatile daemon world (lifecycle registry,
//! recovery-gate holder, close request, draining flag), which a crash drops.
//! The worker process is physical: it survives a daemon crash.
//!
//! Every recurring environment action spends a fault budget. Resolving a
//! fault is free. `assert_acyclic` then shows every run ends, and the
//! `settled` property judges every end.
use super::*;
use crate::state::move_machine::{
    AdmissionInput, CommitKind, ContendedAdmission, LifecycleRequest, admit,
    lifecycle_starts_committed, preemption_cancels_owner,
};
use crate::state::worker_restart_machine as restart;
use crate::state::worker_restart_machine::Phase;
use stateright::{Checker, Model, Property};

// ---------------------------------------------------------------------------
// Mutants and known defects.
// ---------------------------------------------------------------------------

/// Each mutant removes one protecting rule, reintroducing a past defect.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Mutant {
    None,
    /// 6d36ecf2c: a housekeeping park preempts the worker owner.
    ParkPreemptsOwner,
    /// 594ffba6f: the deferring admission also guards the failed-start stop.
    DeferFailureStop,
    /// a69665ce7: a park is admitted while the handoff drains.
    ParkIgnoresDrain,
    /// 4ab96beb2: a declined park supersedes the retained owner's intent.
    DeferDropsRetainedOwner,
    /// d18c13c80, 427171943: unknown liveness reads as dead.
    UnknownAsDead,
    /// d18c13c80: a failed wake's rollback and its intent release are two writes.
    NonAtomicRollback,
    /// 5f246a135: `Running` and the boot intent are two writes.
    NonAtomicCommit,
    /// 5f246a135: an observation timeout stops a live worker.
    TimeoutStopsWorker,
    /// 6a662bf71: an accepted wake that exits is restarted without a backoff.
    NoBackoff,
    /// 85b7869b5: the owner writes `Parked` after releasing admission.
    ParkedWriteAfterRelease,
    /// The park's precheck ignores the parent's undelivered mail.
    ParkIgnoresMail,
    /// 88c36a368: failure is published when the park found the worker busy.
    FailureOnBusy,
    /// 88c36a368 follow-ups: `Error` is recorded before the stop is confirmed.
    ErrorBeforeStop,
    /// ba6c34276: a refused first prompt leaves its worker running.
    RejectionSkipsStop,
    /// 406d3add2 and 70bf11c36 residual: nothing restarts the worker of a
    /// child whose park stopped it but never recorded `Parked`.
    NoActorRecovery,
    /// The park control accepts a cancel its work then ignores.
    ParkCancellable,
    /// The wake's lifecycle admission does not look at the registered close:
    /// only the caller's earlier snapshot does.
    AdmissionIgnoresRegisteredClose,
    /// The coordinator never asks again after a refused park.
    ParkNeverRetries,
    /// The park stops a worker without the idle barrier's verdict.
    ParkWithoutBarrier,
    /// A busy rejection marks the startup step accepted although the worker
    /// refused the brief.
    BusyAcceptsTheBrief,
    /// 1319afce6: the coordinator re-parks a turn it already settled.
    ReparksSettledTurn,
    /// The wake commit does not guard on the record still being `Parked`.
    UnparkIgnoresClose,
    /// 64701b233: teardown does not retire the boot intent.
    TeardownKeepsIntent,
    /// Wake preparation and readiness hold handoff admission.
    HoldsAdmissionAcrossWaits,
    /// A foreground lifecycle that does not queue behind the park writes the
    /// close while the park still holds a stale clone.
    CloseBypassesRegistry,
}

// ---------------------------------------------------------------------------
// State.
// ---------------------------------------------------------------------------

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Rec {
    Running,
    Parked,
    Error,
    Closing,
    Stopped,
}

impl Rec {
    fn st(self) -> SessionState {
        match self {
            Self::Running => SessionState::Running,
            Self::Parked => SessionState::Parked,
            Self::Error => SessionState::Error,
            Self::Closing => SessionState::Closing,
            Self::Stopped => SessionState::Stopped,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Worker {
    Alive,
    Dead,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Brief {
    NotYet,
    Accepted,
    Done,
    Refused,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Group {
    Pending,
    Accepted,
    Failed,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Inp {
    None,
    Waiting,
    Delivered,
    Refused,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum PStep {
    Admitted,
    Prechecked,
    Barrier,
    Stopped,
    NativeWritten,
    ParkedWritten,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum UStep {
    Admitted,
    Decided,
    Prepared,
    Committed,
    Started,
    /// Rollback written, intent not yet released (only `NonAtomicRollback`).
    RolledBack,
    /// Intent written, record still `Parked` (only `NonAtomicCommit`).
    CommitHalf,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum CStep {
    Admitted,
    Committed,
    Stopped,
}

/// A request that crossed a process boundary: it took effect at the receiver
/// and its reply has not reached the caller yet.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Sent {
    No,
    /// The receiver acted; the reply is in flight.
    Yes,
    /// The receiver refused; the refusal is in flight.
    Refused,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Lc {
    None,
    /// A housekeeping park (`failure == false`) or a failed-start stop.
    Park {
        failure: bool,
        step: PStep,
        cancelled: bool,
        sent: Sent,
    },
    Unpark {
        step: UStep,
        cancelled: bool,
        sent: Sent,
    },
    Close {
        destroy: bool,
        step: CStep,
    },
}

/// The reason a park ended without parking: the coordinator retries once it
/// no longer holds.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Blocker {
    /// The parent's message for the child was undelivered.
    Mail,
    /// The worker was not idle at the barrier.
    Work,
    /// Admission deferred it: the gate, the intent, the memory slot or a drain.
    Admission,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Bg {
    None,
    /// The startup owner holds the worker until the brief is observed.
    Startup,
    /// A worker replacement; `committed` once its swap began.
    Replacement {
        committed: bool,
    },
}

// Fault budgets and switches, one bit each.
const CRASH: u16 = 1 << 0;
const WORKER_CRASH: u16 = 1 << 1;
const DRAIN: u16 = 1 << 2;
const SEND: u16 = 1 << 3;
const MAIL: u16 = 1 << 4;
const MEMORY: u16 = 1 << 5;
const REPLACE: u16 = 1 << 6;
const FOREGROUND: u16 = 1 << 7;
const CLOSE: u16 = 1 << 8;
const REJECT_STALE: u16 = 1 << 9;
const WAKE_FAIL: u16 = 1 << 10;
const PROBE_FAIL: u16 = 1 << 11;
const REPLY_LOST: u16 = 1 << 13;

// Ghost facts: set when an action does something a property forbids.
const PREEMPTED_OWNER: u32 = 1 << 0;
const CANCELLED_COMMITTED: u32 = 1 << 1;
const LOST_WORK: u32 = 1 << 2;
const LOST_MEMORY: u32 = 1 << 3;
const OVERWROTE_NEWER: u32 = 1 << 5;
const STOPPED_AFTER_CANCEL: u32 = 1 << 6;
const WOKE_CLOSING: u32 = 1 << 7;
const DEFER_TOUCHED_REGISTRY: u32 = 1 << 8;
const TASKS_WITH_MAIL: u32 = 1 << 9;
const ADMITTED_DRAINING: u32 = 1 << 10;
const DUPLICATE_WORKER: u32 = 1 << 11;
const ERROR_BEFORE_STOP: u32 = 1 << 12;
const WAKE_STOPPED_LIVE: u32 = 1 << 13;
const REJECTION_DROPPED: u32 = 1 << 14;
const WOKE: u32 = 1 << 15;
const BUSY_LEFT_RUNNING: u32 = 1 << 16;

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    // Durable.
    rec: Rec,
    native: bool,
    intent: Option<Phase>,
    mail: bool,
    group: Group,
    /// The intent predates the wake protocol (a legacy row).
    legacy_intent: bool,
    // Physical.
    worker: Worker,
    ready: bool,
    turn: bool,
    queued: bool,
    /// The worker holds an idle barrier for a lease. It ends with the lease,
    /// a stop, or either side crashing.
    barrier: bool,
    brief: Brief,
    /// A background task wrote project memory after the last sync.
    dirty: bool,
    // Volatile: dropped by a daemon crash or replacement.
    up: bool,
    lc: Lc,
    bg: Bg,
    close_req: bool,
    /// A person's close registered by the action handler but not yet queued
    /// for its lifecycle (`true` = destroy).
    close_registered: Option<bool>,
    /// A person's close queued behind the running lifecycle (`true` = destroy).
    close_wait: Option<bool>,
    draining: bool,
    inp: Inp,
    /// A startup rejection was decided and awaits its stop.
    rejecting: bool,
    /// How the failed-start stop ended, until the rejection settles.
    stop_outcome: Option<ParkOutcome>,
    /// A park released its admission before its record write (mutant only).
    late_write: bool,
    /// A caller's snapshot said the child needs a wake; the lifecycle admission
    /// has not decided yet, and a close can register in between.
    wake_pending: bool,
    /// The startup queue paused on an error (`fail_startup_queue`): the drain
    /// does not observe the step again until the daemon restarts.
    startup_paused: bool,
    /// The next liveness probe fails, once. Spent by the probe that reads it;
    /// a daemon restart drops it.
    probe_armed: bool,
    /// Failed wakes of a mail delivery; the sender gives up after two.
    retries: u8,
    /// The coordinator parked the child's last finished turn. It judges
    /// again only after a new turn ends or the daemon restarts.
    coord_settled: bool,
    /// Why the coordinator's last park of this child ended without parking it.
    /// It asks again once that reason no longer holds, as `RetryPark` does.
    park_block: Option<Blocker>,
    // Bookkeeping.
    used: u16,
    ghost: u32,
}

#[derive(Clone, Debug, PartialEq)]
enum Action {
    // Environment.
    DaemonCrash,
    DaemonRestart,
    WorkerCrash,
    WorkerReady,
    StartTurn,
    EndTurn,
    BriefAccept,
    BriefRefuse,
    MemoryWrite,
    MemorySync,
    DrainStart,
    HandoffComplete,
    SendInput,
    MailArrives,
    PersonClose { destroy: bool },
    ReplaceStart,
    ReplaceCommit,
    ReplaceFinish,
    ForegroundEnter,
    ProbeFails,
    // Daemon.
    StartupDone,
    LateParkWrite,
    ObserveAccepted,
    StartupReject { stale: bool },
    FailStart,
    FailSettle,
    ParkRequest,
    ParkPrecheck,
    ParkBarrier,
    ParkStop,
    ParkWriteNative,
    ParkWriteParked,
    ParkRelease,
    ParkFails,
    ParkReply,
    UnparkReply,
    UnparkFails,
    InputDeliver,
    MailDeliver,
    UnparkRequest,
    UnparkAdmit,
    UnparkDecide,
    UnparkPrepare,
    UnparkCommit,
    UnparkStart,
    UnparkObserve,
    WakeError { probe_unknown: bool, lost: bool },
    WakeWorkdirMissing,
    FinishRollback,
    FinishCommit,
    AbortUnpark,
    CloseQueue,
    CloseAdmit,
    CloseRecord,
    CloseResume,
    CloseCommit,
    CloseStop,
    CloseSettle,
    // Actor.
    ActorRecover,
    ActorObserve,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Scenario {
    /// A finished, informed, idle child the coordinator wants parked.
    Finished,
    /// A child still starting: its brief is not yet accepted.
    Starting,
    /// A parked child that input or mail wakes.
    Parked,
    /// A parked child with a legacy boot intent row.
    ParkedLegacyIntent,
}

struct Child {
    mutant: Mutant,
    scenario: Scenario,
    faults: u16,
    /// Property names to keep (a mutant or known-defect run).
    only: Option<&'static [&'static str]>,
    /// The witnesses (`sometimes` properties) this run must reach.
    witnesses: &'static [&'static str],
}

impl Child {
    fn new(scenario: Scenario, faults: u16) -> Self {
        Self {
            mutant: Mutant::None,
            scenario,
            faults,
            only: None,
            witnesses: &[],
        }
    }

    fn mutant(mut self, mutant: Mutant) -> Self {
        self.mutant = mutant;
        self
    }

    fn witnessing(mut self, witnesses: &'static [&'static str]) -> Self {
        self.witnesses = witnesses;
        self
    }

    fn only(mut self, only: &'static [&'static str]) -> Self {
        self.only = Some(only);
        self
    }

    fn fault(&self, s: &State, bit: u16) -> bool {
        if self.mutant == Mutant::NoBackoff && bit == WORKER_CRASH {
            return self.faults & bit != 0;
        }
        self.faults & bit != 0 && s.used & bit == 0
    }

    // -- helpers over production decisions --------------------------------

    fn life(&self, s: &State) -> ChildLife {
        // The registered close intent can precede the durable close.
        ChildLife::of(s.rec.st(), matches!(s.lc, Lc::Park { .. }), s.close_req)
    }

    fn leased(s: &State) -> bool {
        s.barrier
    }

    fn idle(s: &State) -> bool {
        s.worker == Worker::Alive && s.ready && !s.turn && !s.queued && !s.barrier
    }

    fn can_submit(s: &State) -> bool {
        s.worker == Worker::Alive && s.ready && !Self::leased(s)
    }

    /// Whether a lifecycle step holds daemon-handoff admission.
    fn holds_admission(&self, lc: Lc) -> bool {
        match lc {
            Lc::None => false,
            // Preparation and readiness are resumable: a handoff cancels them.
            Lc::Unpark {
                step: UStep::Prepared | UStep::Started,
                ..
            } => self.mutant == Mutant::HoldsAdmissionAcrossWaits,
            _ => true,
        }
    }

    fn admission(&self, s: &State) -> ParkAdmission {
        let gate_admits = s.bg == Bg::None || self.mutant == Mutant::ParkPreemptsOwner;
        let draining = s.draining && self.mutant != Mutant::ParkIgnoresDrain;
        park_admission(&ParkAdmissionInput {
            owner: Some(OwnerFacts {
                intent_queued: s.close_wait.is_some(),
                lifecycle_running: s.lc != Lc::None,
            }),
            worker: WorkerOwnerFacts {
                gate_admits: Some(gate_admits),
                restart_intent: Some(
                    s.intent.is_some() && self.mutant != Mutant::ParkPreemptsOwner,
                ),
                memory_slot_free: Some(true),
                draining: Some(draining),
            },
        })
    }

    fn liveness_of(&self, s: &State, probe_fails: bool) -> Liveness {
        let physical = if s.worker == Worker::Dead {
            Liveness::Dead
        } else {
            Liveness::Alive
        };
        let reading = if probe_fails {
            Liveness::Unknown
        } else {
            physical
        };
        if self.mutant == Mutant::UnknownAsDead && reading == Liveness::Unknown {
            Liveness::Dead
        } else {
            reading
        }
    }

    /// The registry admits a person's close against an active lifecycle.
    fn close_against_active(&self, destroy: bool, lc: Lc) -> (ContendedAdmission, bool) {
        let committed = self.starts_committed(lc);
        let decision = admit(AdmissionInput {
            request: if destroy {
                LifecycleRequest::StopSubagent
            } else {
                LifecycleRequest::Suspend
            },
            identical: false,
            person: true,
            first: true,
            active_automatic: true,
            active_committed: committed,
        });
        (decision, committed)
    }

    /// Whether the running lifecycle started committed: the production rule,
    /// `move_machine::lifecycle_starts_committed`, with the daemon's kind. The
    /// mutant leaves a Park out of it.
    fn starts_committed(&self, lc: Lc) -> bool {
        let kind = match lc {
            Lc::Park { .. } if self.mutant != Mutant::ParkCancellable => CommitKind::Park,
            Lc::Close { .. } => CommitKind::Suspend,
            _ => CommitKind::Other,
        };
        lifecycle_starts_committed(kind, false)
    }

    fn release_world(n: &mut State) {
        n.lc = Lc::None;
        // The connection drops with the daemon, and the worker releases its barrier.
        n.barrier = false;
        n.bg = Bg::None;
        n.close_req = false;
        n.close_registered = None;
        n.close_wait = None;
        n.draining = false;
        // The startup drain of the next daemon observes the refusal again.
        n.rejecting = false;
        n.stop_outcome = None;
        n.late_write = false;
        n.probe_armed = false;
        n.startup_paused = false;
        n.wake_pending = false;
        n.coord_settled = false;
        n.park_block = None;
    }

    /// The coordinator's retry: asked again once the last refusal's reason is gone.
    fn park_may_retry(&self, s: &State) -> bool {
        match s.park_block {
            None => true,
            _ if self.mutant == Mutant::ParkNeverRetries => false,
            Some(Blocker::Mail) => !s.mail,
            Some(Blocker::Work) => Self::idle(s),
            Some(Blocker::Admission) => self.admission(s) == ParkAdmission::Admit,
        }
    }

    /// A foreground lifecycle enters the recovery gate: it preempts background
    /// holders, including a worker replacement whose swap already committed
    /// (#1744 item 1).
    fn foreground_enters(n: &mut State, s: &State) {
        match s.bg {
            Bg::Replacement { committed: true } => n.ghost |= CANCELLED_COMMITTED,
            Bg::Replacement { committed: false } => n.intent = None,
            Bg::Startup | Bg::None => {}
        }
        n.bg = Bg::None;
    }

    fn stop_worker(n: &mut State, s: &State) {
        if s.turn || s.queued {
            n.ghost |= LOST_WORK;
        }
        n.worker = Worker::Dead;
        n.ready = false;
        n.turn = false;
    }
}

impl Model for Child {
    type State = State;
    type Action = Action;

    fn init_states(&self) -> Vec<State> {
        let mut s = State {
            rec: Rec::Running,
            native: false,
            intent: None,
            mail: false,
            group: Group::Accepted,
            legacy_intent: false,
            worker: Worker::Alive,
            ready: true,
            turn: false,
            queued: false,
            barrier: false,
            brief: Brief::Done,
            dirty: false,
            up: true,
            lc: Lc::None,
            bg: Bg::None,
            close_req: false,
            close_registered: None,
            close_wait: None,
            draining: false,
            inp: Inp::None,
            rejecting: false,
            stop_outcome: None,
            late_write: false,
            probe_armed: false,
            startup_paused: false,
            wake_pending: false,
            retries: 0,
            coord_settled: false,
            park_block: None,
            used: 0,
            ghost: 0,
        };
        match self.scenario {
            Scenario::Finished => {}
            Scenario::Starting => {
                s.group = Group::Pending;
                s.brief = Brief::NotYet;
                s.bg = Bg::Startup;
            }
            Scenario::Parked | Scenario::ParkedLegacyIntent => {
                s.rec = Rec::Parked;
                s.native = true;
                s.worker = Worker::Dead;
                s.ready = false;
                if self.scenario == Scenario::ParkedLegacyIntent {
                    s.intent = Some(Phase::AwaitingReadiness);
                    s.legacy_intent = true;
                    // The legacy boot may or may not still be alive.
                    let mut alive = s.clone();
                    alive.worker = Worker::Alive;
                    alive.ready = false;
                    return vec![s, alive];
                }
            }
        }
        vec![s]
    }

    fn actions(&self, s: &State, a: &mut Vec<Action>) {
        // Physical environment: the worker keeps running when the daemon is down.
        if self.fault(s, WORKER_CRASH) && s.worker == Worker::Alive {
            a.push(Action::WorkerCrash);
        }
        if s.worker == Worker::Alive && !s.ready {
            a.push(Action::WorkerReady);
        }
        if s.worker == Worker::Alive && s.ready && s.queued && !s.turn && !Self::leased(s) {
            a.push(Action::StartTurn);
        }
        if s.turn {
            a.push(Action::EndTurn);
        }
        if s.worker == Worker::Alive && s.ready && s.brief == Brief::NotYet && !Self::leased(s) {
            a.push(Action::BriefAccept);
            a.push(Action::BriefRefuse);
        }
        if self.fault(s, MEMORY) && s.worker == Worker::Alive && !s.dirty {
            a.push(Action::MemoryWrite);
        }
        if !s.up {
            a.push(Action::DaemonRestart);
            return;
        }
        if self.fault(s, CRASH) {
            a.push(Action::DaemonCrash);
        }
        if s.dirty && s.worker == Worker::Alive && s.lc == Lc::None {
            a.push(Action::MemorySync);
        }
        if self.fault(s, DRAIN) && !s.draining {
            a.push(Action::DrainStart);
        }
        if s.draining && !self.holds_admission(s.lc) {
            a.push(Action::HandoffComplete);
        }
        if self.fault(s, SEND) && s.inp == Inp::None {
            a.push(Action::SendInput);
        }
        if self.fault(s, MAIL) && !s.mail {
            a.push(Action::MailArrives);
        }
        if self.fault(s, CLOSE)
            && s.close_wait.is_none()
            && !s.close_req
            && matches!(s.rec, Rec::Running | Rec::Parked | Rec::Error)
            && !matches!(s.lc, Lc::Close { .. })
        {
            a.push(Action::PersonClose { destroy: false });
            a.push(Action::PersonClose { destroy: true });
        }
        if self.fault(s, REPLACE)
            && s.lc == Lc::None
            && s.bg == Bg::None
            && s.rec == Rec::Running
            && s.worker == Worker::Alive
            && s.intent.is_none()
            && Self::idle(s)
            && s.close_wait.is_none()
        {
            a.push(Action::ReplaceStart);
        }
        if s.bg == (Bg::Replacement { committed: false }) {
            a.push(Action::ReplaceCommit);
        }
        if s.bg == (Bg::Replacement { committed: true }) {
            a.push(Action::ReplaceFinish);
        }
        if self.fault(s, FOREGROUND) && s.lc == Lc::None && matches!(s.bg, Bg::Replacement { .. }) {
            a.push(Action::ForegroundEnter);
        }
        if self.fault(s, PROBE_FAIL)
            && matches!(
                s.lc,
                Lc::Unpark {
                    step: UStep::Admitted | UStep::Started,
                    ..
                }
            )
        {
            a.push(Action::ProbeFails);
        }

        // Startup.
        if s.group == Group::Pending
            && !s.rejecting
            && matches!(s.brief, Brief::Accepted | Brief::Done)
        {
            a.push(Action::ObserveAccepted);
        }
        if s.late_write {
            a.push(Action::LateParkWrite);
        }
        if s.bg == Bg::Startup && s.group != Group::Pending {
            a.push(Action::StartupDone);
        }
        // The startup drain observes the step. What it concludes (a refusal,
        // a stale rejection, a terminal record) is decided in `next_state`.
        if s.group == Group::Pending && !s.rejecting && !s.startup_paused && s.lc == Lc::None {
            a.push(Action::StartupReject { stale: false });
            if self.fault(s, REJECT_STALE) {
                a.push(Action::StartupReject { stale: true });
            }
        }
        if s.rejecting && s.lc == Lc::None && s.close_wait.is_none() && s.stop_outcome.is_none() {
            a.push(Action::FailStart);
        }
        if s.rejecting && s.stop_outcome.is_some() && s.lc == Lc::None {
            a.push(Action::FailSettle);
        }

        // Park. The coordinator asks when it has not been refused, or the
        // refusal's reason is gone; admission itself decides in `next_state`.
        if s.lc == Lc::None
            && s.rec == Rec::Running
            && s.brief == Brief::Done
            && s.group == Group::Accepted
            && s.worker == Worker::Alive
            && self.park_may_retry(s)
            && !s.close_req
            && (!s.coord_settled || self.mutant == Mutant::ReparksSettledTurn)
        {
            a.push(Action::ParkRequest);
        }
        if let Lc::Park { step, sent, .. } = s.lc {
            if sent != Sent::No {
                // The reply reaches the caller, or it is lost.
                a.push(Action::ParkReply);
                if self.fault(s, REPLY_LOST) {
                    a.push(Action::ParkFails);
                }
            } else {
                a.push(match step {
                    PStep::Admitted => Action::ParkPrecheck,
                    PStep::Prechecked => Action::ParkBarrier,
                    PStep::Barrier => Action::ParkStop,
                    PStep::Stopped => Action::ParkWriteNative,
                    PStep::NativeWritten => Action::ParkWriteParked,
                    PStep::ParkedWritten => Action::ParkRelease,
                });
                if self.mutant == Mutant::ParkedWriteAfterRelease && step == PStep::NativeWritten {
                    a.push(Action::ParkRelease);
                }
            }
        }

        // Input and mail.
        if s.inp == Inp::Waiting {
            a.push(Action::InputDeliver);
        }
        if s.mail {
            a.push(Action::MailDeliver);
        }
        if s.lc == Lc::None
            && !s.draining
            && s.close_wait.is_none()
            && !s.wake_pending
            && (s.inp == Inp::Waiting || s.mail)
        {
            a.push(Action::UnparkRequest);
        }
        if s.wake_pending && s.lc == Lc::None {
            a.push(Action::UnparkAdmit);
        }
        if let Lc::Unpark {
            step,
            cancelled,
            sent,
        } = s.lc
        {
            let lost = self.fault(s, REPLY_LOST);
            if sent != Sent::No {
                a.push(Action::UnparkReply);
                if lost {
                    match step {
                        // The commit's reply: a plain error, nothing to probe.
                        UStep::Prepared => a.push(Action::UnparkFails),
                        // The start's and the activation's replies: the caller
                        // takes its error path and probes the worker.
                        _ => a.push(Action::WakeError {
                            probe_unknown: false,
                            lost: true,
                        }),
                    }
                }
            }
            match step {
                UStep::Admitted if sent == Sent::No => a.push(Action::UnparkDecide),
                UStep::Decided if sent == Sent::No => a.push(Action::UnparkPrepare),
                UStep::Prepared if sent == Sent::No => {
                    // The cancel check and the commit are separate: a close
                    // can land between them, so the commit is still offered.
                    a.push(Action::UnparkCommit);
                    if cancelled {
                        a.push(Action::AbortUnpark);
                    }
                }
                UStep::CommitHalf => a.push(Action::FinishCommit),
                UStep::Committed if sent == Sent::No => {
                    if cancelled {
                        a.push(Action::WakeError {
                            probe_unknown: false,
                            lost: false,
                        });
                    } else {
                        a.push(Action::UnparkStart);
                    }
                }
                UStep::Started if sent == Sent::No => {
                    if s.worker == Worker::Alive && s.ready {
                        a.push(Action::UnparkObserve);
                    }
                    // A worker that died is noticed at once; other failures are faults.
                    if self.fault(s, WAKE_FAIL) || cancelled || s.worker == Worker::Dead {
                        a.push(Action::WakeError {
                            probe_unknown: false,
                            lost: false,
                        });
                        a.push(Action::WakeWorkdirMissing);
                    }
                    if self.mutant == Mutant::TimeoutStopsWorker && s.worker == Worker::Alive {
                        a.push(Action::WakeError {
                            probe_unknown: true,
                            lost: false,
                        });
                    }
                }
                UStep::RolledBack => a.push(Action::FinishRollback),
                _ => {}
            }
        }

        // Close.
        if s.lc == Lc::None && s.close_wait.is_some() {
            a.push(Action::CloseAdmit);
        }
        // A parked child's close records its intent in one transaction, before
        // it waits for any lifecycle.
        if s.close_req
            && (s.close_wait.is_some() || s.close_registered.is_some())
            && s.rec == Rec::Parked
        {
            a.push(Action::CloseRecord);
        }
        if s.close_registered.is_some() {
            a.push(Action::CloseQueue);
        }
        // A close the daemon accepted before it stopped resumes at startup.
        if s.lc == Lc::None && s.rec == Rec::Closing && s.close_wait.is_none() {
            a.push(Action::CloseResume);
        }
        if let Lc::Close { step, .. } = s.lc {
            a.push(match step {
                CStep::Admitted => Action::CloseCommit,
                CStep::Committed => Action::CloseStop,
                CStep::Stopped => Action::CloseSettle,
            });
        }

        // Actor: recovery and observation of a worker nobody owns.
        if s.lc == Lc::None
            && s.bg == Bg::None
            && s.rec == Rec::Running
            && s.worker == Worker::Dead
            && !s.close_req
            && self.mutant != Mutant::NoActorRecovery
        {
            a.push(Action::ActorRecover);
        }
        if s.lc == Lc::None
            && s.bg == Bg::None
            && s.intent.is_some()
            && s.worker == Worker::Alive
            && s.ready
            && s.rec == Rec::Running
        {
            a.push(Action::ActorObserve);
        }
    }

    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            // ---- environment ------------------------------------------------
            Action::DaemonCrash => {
                n.used |= CRASH;
                n.up = false;
                Self::release_world(&mut n);
                if matches!(s.inp, Inp::Waiting) {
                    n.inp = Inp::Refused;
                }
            }
            Action::DaemonRestart => n.up = true,
            Action::WorkerCrash => {
                n.used |= WORKER_CRASH;
                n.barrier = false;
                n.worker = Worker::Dead;
                n.ready = false;
                // An interrupted turn is a finished turn the coordinator judges.
                n.coord_settled = false;
                n.turn = false;
            }
            Action::WorkerReady => n.ready = true,
            Action::StartTurn => {
                n.turn = true;
                n.queued = false;
            }
            Action::EndTurn => {
                n.turn = false;
                n.coord_settled = false;
                if s.brief == Brief::Accepted {
                    n.brief = Brief::Done;
                }
            }
            Action::BriefAccept => {
                n.brief = Brief::Accepted;
                n.turn = true;
            }
            Action::BriefRefuse => n.brief = Brief::Refused,
            Action::MemoryWrite => {
                n.used |= MEMORY;
                n.dirty = true;
            }
            Action::MemorySync => n.dirty = false,
            Action::DrainStart => {
                n.used |= DRAIN;
                n.draining = true;
            }
            Action::HandoffComplete => Self::release_world(&mut n),
            Action::SendInput => {
                n.used |= SEND;
                n.inp = if matches!(s.rec, Rec::Running | Rec::Parked) && !s.close_req {
                    Inp::Waiting
                } else {
                    Inp::Refused
                };
            }
            Action::MailArrives => {
                n.used |= MAIL;
                n.mail = true;
            }
            Action::PersonClose { destroy } => {
                n.used |= CLOSE;
                // The action handler registers the close intent first; a parked
                // child's durable close follows in `CloseRecord`.
                n.close_req = true;
                match s.lc {
                    Lc::None => n.close_registered = Some(destroy),
                    Lc::Park { .. } | Lc::Unpark { .. } => {
                        let (decision, committed) = self.close_against_active(destroy, s.lc);
                        let cancels = match decision {
                            ContendedAdmission::Preempt => {
                                preemption_cancels_owner(false, false, committed)
                            }
                            ContendedAdmission::CancelAutomaticAndWait => true,
                            _ => false,
                        };
                        if self.mutant == Mutant::CloseBypassesRegistry {
                            // The close writes its intent at once, under the park.
                            n.rec = Rec::Closing;
                            n.close_wait = Some(destroy);
                        } else {
                            n.close_wait = Some(destroy);
                        }
                        if cancels {
                            match &mut n.lc {
                                Lc::Park { cancelled, .. } | Lc::Unpark { cancelled, .. } => {
                                    *cancelled = true;
                                }
                                _ => {}
                            }
                        }
                    }
                    Lc::Close { .. } => return None,
                }
            }
            Action::ReplaceStart => {
                n.used |= REPLACE;
                n.bg = Bg::Replacement { committed: false };
                n.intent = Some(Phase::Prepared);
            }
            Action::ReplaceCommit => {
                n.bg = Bg::Replacement { committed: true };
                n.intent = Some(Phase::AwaitingReadiness);
                // The swap restarts the worker.
                n.ready = false;
            }
            Action::ReplaceFinish => n.bg = Bg::None,
            Action::ForegroundEnter => {
                n.used |= FOREGROUND;
                Self::foreground_enters(&mut n, s);
            }
            Action::ProbeFails => {
                n.used |= PROBE_FAIL;
                n.probe_armed = true;
            }

            // ---- startup ----------------------------------------------------
            Action::ObserveAccepted => n.group = Group::Accepted,
            Action::StartupReject { stale } => {
                if stale {
                    // The projection lagged the worker when it decided.
                    if !matches!(s.brief, Brief::Accepted | Brief::Done) {
                        return None;
                    }
                    n.used |= REJECT_STALE;
                } else if !startup_worker_is_terminal(Some(s.rec.st()))
                    // The drain reads the worker's refusal again; the stop is
                    // retried once the worker is idle, unless a close is registered.
                    && !(s.brief == Brief::Refused
                        && s.rec == Rec::Running
                        && !s.close_req
                        && Self::idle(s))
                {
                    return None;
                }
                n.rejecting = true;
            }
            Action::StartupDone => n.bg = Bg::None,
            Action::LateParkWrite => {
                if s.rec != Rec::Running {
                    n.ghost |= OVERWROTE_NEWER;
                }
                n.rec = Rec::Parked;
                n.late_write = false;
            }
            Action::FailStart => {
                let record = Some((s.rec.st(), true));
                let decision = startup_rejection(&StartupRejectionInput { record });
                let decision = if self.mutant == Mutant::RejectionSkipsStop {
                    StartupRejection::AlreadyStopped
                } else {
                    decision
                };
                match decision {
                    StartupRejection::AlreadyStopped => {
                        n.stop_outcome = Some(ParkOutcome::Parked);
                    }
                    StartupRejection::StopWithCause => {
                        if self.mutant == Mutant::DeferFailureStop
                            && self.admission(s) != ParkAdmission::Admit
                        {
                            // The deferred admission refuses it; the drain gives up.
                            n.rejecting = false;
                            n.ghost |= REJECTION_DROPPED;
                            return Some(n);
                        }
                        Self::foreground_enters(&mut n, s);
                        n.lc = Lc::Park {
                            failure: true,
                            step: PStep::Admitted,
                            cancelled: false,
                            sent: Sent::No,
                        };
                    }
                }
            }
            Action::FailSettle => {
                let outcome = s.stop_outcome.expect("settling has an outcome");
                let settlement = match (self.mutant, startup_settlement(outcome)) {
                    (Mutant::FailureOnBusy, StartupSettlement::LeaveRunning) => {
                        StartupSettlement::PublishFailure
                    }
                    (_, settlement) => settlement,
                };
                n.rejecting = false;
                n.stop_outcome = None;
                match settlement {
                    StartupSettlement::PublishFailure => n.group = Group::Failed,
                    // The drain keeps observing the brief. An acceptance receipt
                    // settles the step (`ObserveAccepted`); a refusal or a
                    // terminal record enters the rejection again.
                    StartupSettlement::LeaveRunning => {
                        if s.brief == Brief::Refused {
                            n.ghost |= BUSY_LEFT_RUNNING;
                            if self.mutant == Mutant::BusyAcceptsTheBrief {
                                n.group = Group::Accepted;
                            }
                        }
                    }
                    StartupSettlement::ConfirmStopped => {
                        let stopped = startup_rejection(&StartupRejectionInput {
                            record: Some((s.rec.st(), true)),
                        }) == StartupRejection::AlreadyStopped;
                        if stopped {
                            n.group = Group::Failed;
                        } else {
                            // "child worker termination is still unconfirmed":
                            // the drain's error pauses its queue.
                            n.startup_paused = true;
                        }
                    }
                }
            }

            // ---- park ---------------------------------------------------------
            Action::ParkRequest => {
                // The recovery gate, the intent, the memory slot and the
                // handoff decide whether the park starts; a refusal leaves the
                // registry's retained result and its Restart owner alone.
                if self.admission(s) != ParkAdmission::Admit {
                    n.park_block = Some(Blocker::Admission);
                    if self.mutant == Mutant::DeferDropsRetainedOwner {
                        n.ghost |= DEFER_TOUCHED_REGISTRY;
                    }
                    return Some(n);
                }
                n.park_block = None;
                n.lc = Lc::Park {
                    failure: false,
                    step: PStep::Admitted,
                    cancelled: false,
                    sent: Sent::No,
                };
                if s.bg != Bg::None {
                    // Only reachable when the gate check is mutated away.
                    n.ghost |= PREEMPTED_OWNER;
                    if s.bg == (Bg::Replacement { committed: true }) {
                        n.ghost |= CANCELLED_COMMITTED;
                    }
                    n.bg = Bg::None;
                }
                if s.draining {
                    n.ghost |= ADMITTED_DRAINING;
                }
            }
            Action::ParkPrecheck => {
                let Lc::Park {
                    failure, cancelled, ..
                } = s.lc
                else {
                    return None;
                };
                let mail = s.mail && self.mutant != Mutant::ParkIgnoresMail;
                match park_precheck(s.close_req, failure, mail) {
                    Some(decision) => {
                        n.lc = Lc::None;
                        n.park_block = (!failure && mail).then_some(Blocker::Mail);
                        n.stop_outcome = failure.then(|| decision.outcome().unwrap());
                    }
                    None => {
                        if s.mail && !failure {
                            n.ghost |= TASKS_WITH_MAIL;
                        }
                        n.lc = Lc::Park {
                            failure,
                            step: PStep::Prechecked,
                            cancelled,
                            sent: Sent::No,
                        };
                    }
                }
            }
            // ReserveIdle: the worker takes the barrier (or refuses); the reply
            // follows in `ParkReply`, where the caller decides.
            Action::ParkBarrier => {
                let Lc::Park {
                    failure, cancelled, ..
                } = s.lc
                else {
                    return None;
                };
                let input = ParkInput {
                    failure,
                    record: Some(s.rec.st()),
                    barrier: BarrierOutcome::NotYet,
                };
                match park_decision(&input) {
                    ParkDecision::TakeBarrier => {
                        let granted = Self::idle(s);
                        n.barrier = granted;
                        n.lc = Lc::Park {
                            failure,
                            step: PStep::Prechecked,
                            cancelled,
                            sent: if granted { Sent::Yes } else { Sent::Refused },
                        };
                    }
                    ParkDecision::StopFailedWorker => {
                        n.worker = Worker::Dead;
                        n.ready = false;
                        n.lc = Lc::None;
                        n.stop_outcome = Some(ParkOutcome::Parked);
                    }
                    other => {
                        n.lc = Lc::None;
                        n.stop_outcome = failure.then(|| other.outcome().unwrap());
                    }
                }
            }
            // The worker's stop, a store commit or the reservation's reply
            // reaches the caller.
            Action::ParkReply => {
                let Lc::Park {
                    failure,
                    step,
                    cancelled,
                    sent,
                } = s.lc
                else {
                    return None;
                };
                let next = match step {
                    PStep::Prechecked => {
                        let reached =
                            sent == Sent::Yes || self.mutant == Mutant::ParkWithoutBarrier;
                        let input = ParkInput {
                            failure,
                            record: Some(s.rec.st()),
                            barrier: if reached {
                                BarrierOutcome::Reached {
                                    quota_declined: false,
                                }
                            } else {
                                BarrierOutcome::Refused
                            },
                        };
                        match park_decision(&input) {
                            ParkDecision::Stop => {
                                if failure && self.mutant == Mutant::ErrorBeforeStop {
                                    n.rec = Rec::Error;
                                    n.ghost |= ERROR_BEFORE_STOP;
                                }
                                PStep::Barrier
                            }
                            other => {
                                n.barrier = false;
                                n.lc = Lc::None;
                                n.park_block = (!failure
                                    && matches!(other, ParkDecision::Busy(BusyReason::WorkerBusy)))
                                .then_some(Blocker::Work);
                                n.stop_outcome = failure.then(|| other.outcome().unwrap());
                                return Some(n);
                            }
                        }
                    }
                    PStep::Barrier => PStep::Stopped,
                    PStep::Stopped => PStep::NativeWritten,
                    PStep::NativeWritten => PStep::ParkedWritten,
                    _ => return None,
                };
                n.lc = Lc::Park {
                    failure,
                    step: next,
                    cancelled,
                    sent: Sent::No,
                };
            }
            // The worker is stopped: it dies with its barrier.
            Action::ParkStop => {
                let Lc::Park {
                    failure,
                    step,
                    cancelled,
                    ..
                } = s.lc
                else {
                    return None;
                };
                if s.dirty {
                    n.ghost |= LOST_MEMORY;
                }
                if cancelled {
                    n.ghost |= STOPPED_AFTER_CANCEL;
                }
                Self::stop_worker(&mut n, s);
                n.barrier = false;
                n.lc = Lc::Park {
                    failure,
                    step,
                    cancelled,
                    sent: Sent::Yes,
                };
            }
            Action::ParkWriteNative => {
                let Lc::Park {
                    failure,
                    step,
                    cancelled,
                    ..
                } = s.lc
                else {
                    return None;
                };
                n.native = true;
                n.lc = Lc::Park {
                    failure,
                    step,
                    cancelled,
                    sent: Sent::Yes,
                };
            }
            Action::ParkWriteParked => {
                let Lc::Park {
                    failure,
                    step,
                    cancelled,
                    ..
                } = s.lc
                else {
                    return None;
                };
                // The write is from the clone taken when the park began, so it
                // overwrites whatever the record says now.
                if s.rec != Rec::Running && !(failure && s.rec == Rec::Error) {
                    n.ghost |= OVERWROTE_NEWER;
                }
                n.rec = if failure { Rec::Error } else { Rec::Parked };
                n.coord_settled = true;
                n.lc = Lc::Park {
                    failure,
                    step,
                    cancelled,
                    sent: Sent::Yes,
                };
            }
            // A lost reply: the request took effect, the caller gives up, and
            // dropping the lease releases the worker's barrier. The fault is
            // charged to its own budget, so the coordinator asks again at once.
            Action::ParkFails => {
                n.used |= REPLY_LOST;
                let Lc::Park { failure, .. } = s.lc else {
                    return None;
                };
                n.barrier = false;
                n.lc = Lc::None;
                n.stop_outcome = failure.then_some(ParkOutcome::Busy);
            }
            Action::ParkRelease => {
                let Lc::Park { failure, step, .. } = s.lc else {
                    return None;
                };
                n.barrier = false;
                n.lc = Lc::None;
                n.stop_outcome = failure.then_some(ParkOutcome::Parked);
                // The mutant released before the record write; that write
                // lands later under no owner.
                n.late_write = step == PStep::NativeWritten;
            }

            // ---- input and mail ---------------------------------------------
            Action::InputDeliver => {
                if matches!(s.rec, Rec::Closing | Rec::Stopped | Rec::Error) || s.close_req {
                    n.inp = Inp::Refused;
                } else if !self.life(s).wants_wake() && Self::can_submit(s) {
                    n.inp = Inp::Delivered;
                    n.queued = true;
                } else {
                    return None;
                }
            }
            Action::MailDeliver => {
                if matches!(s.rec, Rec::Closing | Rec::Stopped | Rec::Error) || s.close_req {
                    n.mail = false;
                } else if !self.life(s).wants_wake() && Self::can_submit(s) {
                    n.mail = false;
                    n.queued = true;
                } else {
                    return None;
                }
            }

            // ---- unpark -------------------------------------------------------
            // The caller's snapshot: the child needs a wake. The lifecycle
            // admission follows and decides.
            Action::UnparkRequest => {
                if !self.life(s).wants_wake() {
                    return None;
                }
                n.wake_pending = true;
            }
            Action::UnparkAdmit => {
                n.wake_pending = false;
                if s.draining {
                    // Handoff refuses the admission; the caller asks again.
                    return Some(n);
                }
                let close_visible =
                    s.close_req && self.mutant != Mutant::AdmissionIgnoresRegisteredClose;
                if unpark_admission(&UnparkAdmissionInput {
                    close_requested: close_visible,
                }) != UnparkAdmission::Admit
                {
                    // The child is closing; the delivery is refused, or the
                    // mailbox retries and then fails the event.
                    if s.inp == Inp::Waiting {
                        n.inp = Inp::Refused;
                    } else {
                        n.retries += 1;
                        if n.retries >= 2 {
                            n.mail = false;
                        }
                    }
                    return Some(n);
                }
                // A wake admitted while a close is registered would start a
                // worker the close is about to stop.
                if s.close_req {
                    n.ghost |= WOKE_CLOSING;
                }
                n.lc = Lc::Unpark {
                    step: UStep::Admitted,
                    cancelled: false,
                    sent: Sent::No,
                };
            }
            Action::UnparkDecide => {
                let Lc::Unpark { cancelled, .. } = s.lc else {
                    return None;
                };
                let intent = s.intent.is_some();
                let mut decision = unpark_decision(s.rec.st(), intent, None);
                if decision == UnparkDecision::ProbeLiveness {
                    // The probe reads the armed failure and spends it.
                    let liveness = self.liveness_of(s, s.probe_armed);
                    n.probe_armed = false;
                    decision = unpark_decision(s.rec.st(), intent, Some(liveness));
                }
                match decision {
                    UnparkDecision::AlreadyRunning => n.lc = Lc::None,
                    UnparkDecision::Refuse(_) | UnparkDecision::RefuseLiveBoot => {
                        n.lc = Lc::None;
                        if s.inp == Inp::Waiting {
                            n.inp = Inp::Refused;
                        } else {
                            // The mailbox retries a refused wake, then fails the event.
                            n.retries += 1;
                            if n.retries >= 2 {
                                n.mail = false;
                            }
                        }
                    }
                    UnparkDecision::RetireDeadIntent => {
                        n.intent = None;
                        n.lc = Lc::Unpark {
                            step: UStep::Decided,
                            cancelled,
                            sent: Sent::No,
                        };
                    }
                    UnparkDecision::Begin => {
                        n.lc = Lc::Unpark {
                            step: UStep::Decided,
                            cancelled,
                            sent: Sent::No,
                        };
                    }
                    UnparkDecision::ProbeLiveness => return None,
                }
            }
            Action::UnparkPrepare => {
                let Lc::Unpark { cancelled, .. } = s.lc else {
                    return None;
                };
                n.lc = Lc::Unpark {
                    step: UStep::Prepared,
                    cancelled,
                    sent: Sent::No,
                };
            }
            // begin_subagent_unpark: the store commits, the reply follows.
            Action::UnparkCommit => {
                let Lc::Unpark { cancelled, .. } = s.lc else {
                    return None;
                };
                let guard = s.rec == Rec::Parked || self.mutant == Mutant::UnparkIgnoresClose;
                if !guard || s.intent.is_some() {
                    // Another owner holds the intent, or the record moved on.
                    n.lc = Lc::None;
                    if s.inp == Inp::Waiting {
                        n.inp = Inp::Refused;
                    }
                } else {
                    if s.rec != Rec::Parked {
                        n.ghost |= WOKE_CLOSING;
                    }
                    n.ghost |= WOKE;
                    n.intent = Some(Phase::Prepared);
                    if self.mutant == Mutant::NonAtomicCommit {
                        n.lc = Lc::Unpark {
                            step: UStep::CommitHalf,
                            cancelled,
                            sent: Sent::No,
                        };
                    } else {
                        n.rec = Rec::Running;
                        n.lc = Lc::Unpark {
                            step: UStep::Prepared,
                            cancelled,
                            sent: Sent::Yes,
                        };
                    }
                }
            }
            // start_worker_durably: the worker is spawned, the reply follows.
            Action::UnparkStart => {
                let Lc::Unpark {
                    step, cancelled, ..
                } = s.lc
                else {
                    return None;
                };
                if s.worker == Worker::Alive {
                    n.ghost |= DUPLICATE_WORKER;
                }
                n.worker = Worker::Alive;
                n.ready = false;
                n.intent = Some(Phase::AwaitingReadiness);
                n.lc = Lc::Unpark {
                    step,
                    cancelled,
                    sent: Sent::Yes,
                };
            }
            // Readiness observed: activate_worker_restart commits, the reply follows.
            Action::UnparkObserve => {
                let Lc::Unpark {
                    step, cancelled, ..
                } = s.lc
                else {
                    return None;
                };
                let effect = restart::step(true, true, false, s.intent, "", None);
                debug_assert_eq!(effect, restart::Effect::ActivateIntent);
                n.intent = None;
                n.lc = Lc::Unpark {
                    step,
                    cancelled,
                    sent: Sent::Yes,
                };
            }
            Action::UnparkReply => {
                let Lc::Unpark {
                    step, cancelled, ..
                } = s.lc
                else {
                    return None;
                };
                match step {
                    UStep::Prepared => {
                        n.lc = Lc::Unpark {
                            step: UStep::Committed,
                            cancelled,
                            sent: Sent::No,
                        };
                    }
                    UStep::Committed => {
                        n.lc = Lc::Unpark {
                            step: UStep::Started,
                            cancelled,
                            sent: Sent::No,
                        };
                    }
                    UStep::Started => n.lc = Lc::None,
                    _ => return None,
                }
            }
            // The commit's reply was lost: a plain error. The record says
            // Running and an intent exists; the actor recovers the worker.
            Action::UnparkFails => {
                n.used |= REPLY_LOST;
                n.lc = Lc::None;
                if s.inp == Inp::Waiting {
                    n.inp = Inp::Refused;
                }
            }
            Action::WakeError {
                probe_unknown,
                lost,
            } => {
                if lost {
                    n.used |= REPLY_LOST;
                } else if self.fault(s, WAKE_FAIL) && !probe_unknown {
                    n.used |= WAKE_FAIL;
                }
                let probe = probe_unknown || s.probe_armed;
                n.probe_armed = false;
                if self.mutant == Mutant::TimeoutStopsWorker && probe_unknown {
                    // A timeout stops the worker it could not observe.
                    n.ghost |= WAKE_STOPPED_LIVE;
                    Self::stop_worker(&mut n, s);
                }
                let liveness = if self.mutant == Mutant::TimeoutStopsWorker && probe_unknown {
                    Liveness::Dead
                } else {
                    self.liveness_of(&n, probe)
                };
                match wake_failure(liveness, false) {
                    WakeFailure::RollbackToParked => {
                        n.rec = Rec::Parked;
                        if self.mutant == Mutant::NonAtomicRollback {
                            n.lc = Lc::Unpark {
                                step: UStep::RolledBack,
                                cancelled: false,
                                sent: Sent::No,
                            };
                        } else {
                            n.intent = None;
                            n.lc = Lc::None;
                        }
                    }
                    WakeFailure::LeaveForActor => n.lc = Lc::None,
                    WakeFailure::MarkError => return None,
                }
                if s.inp == Inp::Waiting {
                    n.inp = Inp::Refused;
                }
            }
            Action::WakeWorkdirMissing => {
                if self.fault(s, WAKE_FAIL) {
                    n.used |= WAKE_FAIL;
                }
                // The worker exited with the marker.
                n.worker = Worker::Dead;
                n.ready = false;
                match wake_failure(Liveness::Dead, true) {
                    WakeFailure::MarkError => {
                        n.rec = Rec::Error;
                        n.intent = None;
                        n.lc = Lc::None;
                    }
                    _ => return None,
                }
                if s.inp == Inp::Waiting {
                    n.inp = Inp::Refused;
                }
            }
            Action::FinishCommit => {
                let Lc::Unpark { cancelled, .. } = s.lc else {
                    return None;
                };
                n.rec = Rec::Running;
                n.lc = Lc::Unpark {
                    step: UStep::Committed,
                    cancelled,
                    sent: Sent::No,
                };
            }
            Action::FinishRollback => {
                n.intent = None;
                n.lc = Lc::None;
            }
            Action::AbortUnpark => {
                n.lc = Lc::None;
                if s.inp == Inp::Waiting {
                    n.inp = Inp::Refused;
                }
            }

            // ---- close --------------------------------------------------------
            Action::CloseRecord => n.rec = Rec::Closing,
            Action::CloseQueue => {
                n.close_wait = s.close_registered;
                n.close_registered = None;
            }
            Action::CloseAdmit => {
                let destroy = s.close_wait.expect("a queued close");
                Self::foreground_enters(&mut n, s);
                n.close_wait = None;
                n.close_req = true;
                n.lc = Lc::Close {
                    destroy,
                    step: CStep::Admitted,
                };
            }
            Action::CloseResume => {
                Self::foreground_enters(&mut n, s);
                n.close_req = true;
                n.lc = Lc::Close {
                    destroy: false,
                    step: CStep::Committed,
                };
            }
            Action::CloseCommit => {
                let Lc::Close { destroy, .. } = s.lc else {
                    return None;
                };
                n.rec = Rec::Closing;
                n.lc = Lc::Close {
                    destroy,
                    step: CStep::Committed,
                };
            }
            Action::CloseStop => {
                let Lc::Close { destroy, .. } = s.lc else {
                    return None;
                };
                n.worker = Worker::Dead;
                n.ready = false;
                n.turn = false;
                n.lc = Lc::Close {
                    destroy,
                    step: CStep::Stopped,
                };
            }
            Action::CloseSettle => {
                n.rec = Rec::Stopped;
                if self.mutant != Mutant::TeardownKeepsIntent {
                    n.intent = None;
                }
                n.lc = Lc::None;
            }

            // ---- actor --------------------------------------------------------
            Action::ActorRecover => {
                // A dead worker under a running record restarts. A boot intent
                // on a dead worker is retired first (proved dead).
                if restart::recovery("dead", s.intent.is_some(), false) != restart::Recovery::Dead {
                    return None;
                }
                n.intent = None;
                n.worker = Worker::Alive;
                n.ready = false;
            }
            Action::ActorObserve => {
                let phase = s.intent;
                match restart::step(true, true, false, phase, "", None) {
                    restart::Effect::ActivateIntent | restart::Effect::RetireIntent => {
                        n.intent = None;
                    }
                    _ => return None,
                }
            }
        }
        if n == *s { None } else { Some(n) }
    }

    fn properties(&self) -> Vec<Property<Self>> {
        let all = properties();
        match self.only {
            Some(names) => all
                .into_iter()
                .filter(|property| names.contains(&property.name))
                .collect(),
            None => all
                .into_iter()
                .filter(|property| {
                    if matches!(property.expectation, stateright::Expectation::Sometimes) {
                        self.witnesses.contains(&property.name)
                            || FAULT_WITNESSES.contains(&property.name)
                    } else {
                        !KNOWN_DEFECTS.contains(&property.name)
                    }
                })
                .collect(),
        }
    }
}

/// Every base scenario must show that each fault kind fires, so a scenario
/// cannot silently switch one off.
const FAULT_WITNESSES: &[&str] = &[
    "a_daemon_crash_fires",
    "a_worker_crash_fires",
    "a_lost_reply_fires",
];

/// Properties the code violates today. Each has a known-defect test and is
/// excluded from the base run.
const KNOWN_DEFECTS: &[&str] = &[
    "committed_replacement_never_cancelled",
    "project_memory_synced_before_stop",
    "woken_child_is_parked_again",
    "started_child_never_fails_start",
    "a_close_does_not_strand_a_startup_rejection",
];

/// Every rejection ends published, or with an accepted brief.
fn startup_resolved(s: &State) -> bool {
    match s.brief {
        Brief::Refused => s.group == Group::Failed,
        Brief::Accepted | Brief::Done => s.group != Group::Pending,
        Brief::NotYet => true,
    }
}

fn properties() -> Vec<Property<Child>> {
    vec![
        // S1 and its quiescent half.
        Property::always("parked_has_no_live_worker", |_, s: &State| {
            !(s.rec == Rec::Parked && s.worker == Worker::Alive) || s.legacy_intent
        }),
        Property::always("quiescent_record_matches_worker", |m, s: &State| {
            !crate::model_check::is_terminal(m, s)
                || match s.rec {
                    Rec::Running => s.worker == Worker::Alive || s.brief == Brief::Refused,
                    Rec::Parked | Rec::Stopped => s.worker == Worker::Dead || s.legacy_intent,
                    _ => true,
                }
        }),
        // S2.
        Property::always("accepted_work_never_lost", |_, s: &State| {
            s.ghost & LOST_WORK == 0
        }),
        Property::always("tasks_not_stopped_while_mail_pending", |_, s: &State| {
            s.ghost & TASKS_WITH_MAIL == 0
        }),
        // S3, #1744 item 3: what is published, through any settlement path
        // (a stop, a busy outcome, or the already-stopped record).
        Property::always("started_child_never_fails_start", |_, s: &State| {
            !(s.group == Group::Failed && matches!(s.brief, Brief::Accepted | Brief::Done))
        }),
        // S4.
        Property::always("parked_or_stopped_has_no_intent", |_, s: &State| {
            !(matches!(s.rec, Rec::Parked | Rec::Stopped) && s.intent.is_some()) || s.legacy_intent
        }),
        // S5.
        Property::always("one_owner_of_the_worker", |_, s: &State| {
            s.ghost & (PREEMPTED_OWNER | DUPLICATE_WORKER) == 0
                && !(s.lc != Lc::None && matches!(s.bg, Bg::Replacement { .. }))
        }),
        // #1744 item 1.
        Property::always("committed_replacement_never_cancelled", |_, s: &State| {
            s.ghost & CANCELLED_COMMITTED == 0
        }),
        // #1744 item 2.
        Property::always("project_memory_synced_before_stop", |_, s: &State| {
            s.ghost & LOST_MEMORY == 0
        }),
        // S6, and liveness of input.
        Property::always("input_resolved", |m, s: &State| {
            !crate::model_check::is_terminal(m, s) || s.inp != Inp::Waiting
        }),
        Property::always("mail_resolved", |m, s: &State| {
            !crate::model_check::is_terminal(m, s) || !s.mail
        }),
        // S7.
        Property::always("admission_not_held_across_waits", |m, s: &State| {
            !(matches!(
                s.lc,
                Lc::Unpark {
                    step: UStep::Prepared | UStep::Started,
                    ..
                }
            ) && m.holds_admission(s.lc))
        }),
        Property::always("park_defers_while_draining", |_, s: &State| {
            s.ghost & ADMITTED_DRAINING == 0
        }),
        Property::always("declined_park_leaves_the_registry", |_, s: &State| {
            s.ghost & DEFER_TOUCHED_REGISTRY == 0
        }),
        // S8.
        Property::always("closing_is_never_woken", |_, s: &State| {
            s.ghost & WOKE_CLOSING == 0
        }),
        Property::always("closed_child_has_no_worker", |_, s: &State| {
            !(s.rec == Rec::Stopped && s.worker == Worker::Alive)
        }),
        // S11.
        Property::always("parked_write_never_overwrites_newer", |_, s: &State| {
            s.ghost & OVERWROTE_NEWER == 0
        }),
        // Ignored Park cancel.
        Property::always("accepted_cancel_is_honoured", |_, s: &State| {
            s.ghost & STOPPED_AFTER_CANCEL == 0
        }),
        // Startup.
        Property::always("failure_recorded_after_stop", |_, s: &State| {
            s.ghost & ERROR_BEFORE_STOP == 0
        }),
        Property::always("failed_start_has_a_stopped_worker", |_, s: &State| {
            !(s.group == Group::Failed && s.worker == Worker::Alive)
        }),
        Property::always("startup_settled", |m, s: &State| {
            // Every rejection ends published, or with an accepted brief. A
            // registered close is the separate known defect below.
            !crate::model_check::is_terminal(m, s) || s.close_req || startup_resolved(s)
        }),
        // A close that registers while a failed-start stop runs makes the stop
        // find the child "not running"; its unconfirmed termination pauses the
        // startup queue, and the rejection stays unpublished after the close.
        Property::always(
            "a_close_does_not_strand_a_startup_rejection",
            |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || !s.close_req || startup_resolved(s)
            },
        ),
        // Liveness.
        Property::always("intent_settled", |m, s: &State| {
            !crate::model_check::is_terminal(m, s) || s.intent.is_none() || s.legacy_intent
        }),
        Property::always("finished_child_is_parked", |m, s: &State| {
            !crate::model_check::is_terminal(m, s)
                || !(s.rec == Rec::Running
                    && s.brief == Brief::Done
                    && s.group == Group::Accepted
                    && Child::idle(s)
                    && !s.mail
                    && s.inp != Inp::Waiting
                    && s.ghost & WOKE == 0)
                || s.close_req
        }),
        // A woken child whose input never arrives stays running: the coordinator
        // settled its turn before the park and judges again only after a new
        // turn ends or the daemon restarts.
        Property::always("woken_child_is_parked_again", |m, s: &State| {
            !crate::model_check::is_terminal(m, s)
                || !(s.rec == Rec::Running
                    && s.brief == Brief::Done
                    && s.group == Group::Accepted
                    && Child::idle(s)
                    && !s.mail
                    && s.inp != Inp::Waiting
                    && s.ghost & WOKE != 0)
                || s.close_req
        }),
        Property::always("wake_never_stops_a_live_worker", |_, s: &State| {
            s.ghost & WAKE_STOPPED_LIVE == 0
        }),
        Property::always("rejection_never_dropped", |_, s: &State| {
            s.ghost & REJECTION_DROPPED == 0
        }),
        // Witnesses: the model reaches the interesting endings.
        Property::sometimes("a_daemon_crash_fires", |_, s: &State| s.used & CRASH != 0),
        Property::sometimes("a_worker_crash_fires", |_, s: &State| {
            s.used & WORKER_CRASH != 0
        }),
        Property::sometimes("a_lost_reply_fires", |_, s: &State| {
            s.used & REPLY_LOST != 0
        }),
        Property::sometimes(
            "a_failed_probe_is_retried_and_retires_the_intent",
            |_, s: &State| s.legacy_intent && s.intent.is_none() && s.used & PROBE_FAIL != 0,
        ),
        Property::sometimes(
            "a_busy_rejection_is_published_once_the_worker_is_idle",
            |_, s: &State| s.group == Group::Failed && s.ghost & BUSY_LEFT_RUNNING != 0,
        ),
        Property::sometimes("a_child_gets_parked", |_, s: &State| {
            s.rec == Rec::Parked && s.native
        }),
        Property::sometimes("a_parked_child_is_woken", |_, s: &State| {
            s.rec == Rec::Running && s.worker == Worker::Alive && s.inp == Inp::Delivered
        }),
        Property::sometimes("a_wake_rolls_back", |_, s: &State| {
            s.rec == Rec::Parked && s.used & WAKE_FAIL != 0
        }),
    ]
}

fn report<M: Model>(name: &str, checker: &impl Checker<M>) {
    println!(
        "{name}: {} states, {} unique",
        checker.state_count(),
        checker.unique_state_count()
    );
}

/// The fault environment every base scenario carries: a daemon crash, a worker
/// crash and a lost reply on a request that crosses a process boundary.
const ENVIRONMENT: u16 = CRASH | WORKER_CRASH | REPLY_LOST;

/// Run a base model: acyclic, every property holds, every witness reached.
fn check_base(name: &str, model: Child) {
    assert_eq!(
        model.faults & ENVIRONMENT,
        ENVIRONMENT,
        "{name} must allow every fault of the environment"
    );
    let start = std::time::Instant::now();
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    checker.assert_properties();
    report(name, &checker);
    println!("{name}: {:?}", start.elapsed());
}

/// A mutant or known defect: the checker finds a counterexample and prints it.
fn finds(name: &str, model: Child, property: &'static str) {
    let checker = model.checker().spawn_bfs().join();
    let trace = checker.assert_any_discovery(property);
    println!(
        "{name} breaks {property}: {:?}\nfinal: {:?}",
        trace.clone().into_actions(),
        trace.last_state()
    );
}

/// A mutant that makes the protocol loop without settling.
fn loops(name: &str, model: Child) {
    let report = crate::model_check::find_cycle(&model)
        .unwrap_or_else(|| panic!("{name} should loop forever"));
    println!("{name}: {report}");
}

// -- base properties --------------------------------------------------------

#[test]
fn finished_child_survives_daemon_crash_and_handoff() {
    check_base(
        "finished/crash+drain",
        Child::new(Scenario::Finished, ENVIRONMENT | DRAIN | SEND | MAIL)
            .witnessing(&["a_child_gets_parked", "a_parked_child_is_woken"]),
    );
}

#[test]
fn finished_child_survives_worker_crash_and_replacement() {
    check_base(
        "finished/worker+replace",
        Child::new(
            Scenario::Finished,
            ENVIRONMENT | REPLACE | FOREGROUND | SEND | MAIL,
        )
        .witnessing(&["a_child_gets_parked", "a_parked_child_is_woken"]),
    );
}

#[test]
fn finished_child_survives_a_close_at_any_step() {
    check_base(
        "finished/close",
        Child::new(Scenario::Finished, ENVIRONMENT | CLOSE | SEND | MAIL)
            .witnessing(&["a_child_gets_parked"]),
    );
}

#[test]
fn parked_child_wakes_or_rolls_back_under_faults() {
    check_base(
        "parked/wake",
        Child::new(
            Scenario::Parked,
            ENVIRONMENT | SEND | MAIL | WAKE_FAIL | PROBE_FAIL,
        )
        .witnessing(&["a_parked_child_is_woken", "a_wake_rolls_back"]),
    );
}

#[test]
fn parked_child_close_races_a_wake() {
    check_base(
        "parked/close",
        Child::new(Scenario::Parked, ENVIRONMENT | SEND | MAIL | CLOSE)
            .witnessing(&["a_parked_child_is_woken"]),
    );
}

#[test]
fn legacy_boot_intent_is_retired_only_when_the_worker_is_dead() {
    check_base(
        "parked/legacy-intent",
        Child::new(
            Scenario::ParkedLegacyIntent,
            ENVIRONMENT | SEND | MAIL | PROBE_FAIL,
        )
        .witnessing(&["a_failed_probe_is_retried_and_retires_the_intent"]),
    );
}

#[test]
fn rejected_startup_stops_the_worker_and_fails_the_group() {
    check_base(
        "starting/rejection",
        Child::new(
            Scenario::Starting,
            ENVIRONMENT | REJECT_STALE | CLOSE | MAIL,
        )
        .witnessing(&["a_busy_rejection_is_published_once_the_worker_is_idle"]),
    );
}

/// Wider fault sets: slow, so they run on request.
#[test]
#[ignore = "deeper budgets: run with --ignored"]
fn deeper_finished_child() {
    check_base(
        "deeper/finished",
        Child::new(
            Scenario::Finished,
            ENVIRONMENT | DRAIN | MAIL | SEND | CLOSE,
        ),
    );
}

#[test]
#[ignore = "deeper budgets: run with --ignored"]
fn deeper_parked_child() {
    check_base(
        "deeper/parked",
        Child::new(
            Scenario::Parked,
            ENVIRONMENT | DRAIN | MAIL | SEND | CLOSE | WAKE_FAIL,
        ),
    );
    check_base(
        "deeper/legacy",
        Child::new(
            Scenario::ParkedLegacyIntent,
            ENVIRONMENT | MAIL | SEND | CLOSE | WAKE_FAIL | PROBE_FAIL,
        ),
    );
}

#[test]
#[ignore = "deeper budgets: run with --ignored"]
fn deeper_starting_child() {
    check_base(
        "deeper/starting",
        Child::new(
            Scenario::Starting,
            ENVIRONMENT | DRAIN | CLOSE | REJECT_STALE | MAIL,
        ),
    );
}

// -- mutants: one removed rule each, a past defect reintroduced --------------

macro_rules! mutants {
    ($($name:ident : $mutant:ident, $scenario:ident, $faults:expr => $property:literal;)*) => {
        /// The property each mutant test above breaks.
        const MUTANT_PROPERTIES: &[&str] = &[$($property),*];
        $(
        #[test]
        fn $name() {
            finds(
                stringify!($name),
                Child::new(Scenario::$scenario, $faults)
                    .mutant(Mutant::$mutant)
                    .only(&[$property]),
                $property,
            );
        }
    )*};
}

mutants! {
    // 6d36ecf2c
    housekeeping_park_preempts_worker_owner_mutant
        : ParkPreemptsOwner, Finished, REPLACE => "one_owner_of_the_worker";
    // 594ffba6f
    deferred_admission_guards_the_failed_start_stop_mutant
        : DeferFailureStop, Starting, 0 => "rejection_never_dropped";
    // a69665ce7
    park_admitted_while_handoff_drains_mutant
        : ParkIgnoresDrain, Finished, DRAIN => "park_defers_while_draining";
    // 4ab96beb2
    declined_park_supersedes_retained_owner_mutant
        : DeferDropsRetainedOwner, Finished, REPLACE => "declined_park_leaves_the_registry";
    // d18c13c80, 427171943
    unknown_liveness_reads_as_dead_in_a_failed_wake_mutant
        : UnknownAsDead, Parked, SEND | PROBE_FAIL | WAKE_FAIL => "parked_has_no_live_worker";
    unknown_liveness_retires_a_live_boot_intent_mutant
        : UnknownAsDead, ParkedLegacyIntent, SEND | PROBE_FAIL => "one_owner_of_the_worker";
    // d18c13c80
    failed_wake_rollback_not_atomic_with_the_intent_mutant
        : NonAtomicRollback, Parked, SEND | WAKE_FAIL | WORKER_CRASH => "parked_or_stopped_has_no_intent";
    // 5f246a135
    running_and_boot_intent_published_separately_mutant
        : NonAtomicCommit, Parked, SEND => "parked_or_stopped_has_no_intent";
    observation_timeout_stops_a_live_worker_mutant
        : TimeoutStopsWorker, Parked, SEND => "wake_never_stops_a_live_worker";
    // 85b7869b5
    owner_writes_parked_after_releasing_admission_mutant
        : ParkedWriteAfterRelease, Finished, CLOSE => "parked_write_never_overwrites_newer";
    close_writes_under_a_running_park_mutant
        : CloseBypassesRegistry, Finished, CLOSE => "parked_write_never_overwrites_newer";
    park_ignores_the_parents_undelivered_mail_mutant
        : ParkIgnoresMail, Finished, MAIL => "tasks_not_stopped_while_mail_pending";
    // 88c36a368 and follow-ups through f952ffd12
    failure_published_when_the_stop_found_the_worker_busy_mutant
        : FailureOnBusy, Starting, REJECT_STALE => "failed_start_has_a_stopped_worker";
    error_recorded_before_the_stop_is_confirmed_mutant
        : ErrorBeforeStop, Starting, 0 => "failure_recorded_after_stop";
    // ba6c34276
    refused_first_prompt_leaves_a_live_idle_child_mutant
        : RejectionSkipsStop, Starting, 0 => "failed_start_has_a_stopped_worker";
    // The wake commit's `WHERE state='parked'` guard.
    wake_commit_overwrites_a_closing_record_mutant
        : UnparkIgnoresClose, Parked, SEND | CLOSE => "closing_is_never_woken";
    // 406d3add2, 70bf11c36: a park that stopped the worker but never recorded
    // `Parked` leaves a stopped worker under a running record.
    stopped_worker_under_a_running_record_is_never_recovered_mutant
        : NoActorRecovery, Finished, REPLY_LOST => "quiescent_record_matches_worker";
    // A park is short and never cancellable; its control must not accept a cancel.
    park_control_accepts_a_cancel_it_ignores_mutant
        : ParkCancellable, Finished, CLOSE => "accepted_cancel_is_honoured";
    // A busy rejection of a refused brief must resolve: published once the
    // worker is idle, never marked accepted.
    busy_rejection_marks_a_refused_brief_accepted_mutant
        : BusyAcceptsTheBrief, Starting, MAIL => "startup_settled";
    // A park that stops a worker without the idle barrier's verdict loses work.
    park_stops_a_worker_the_barrier_refused_mutant
        : ParkWithoutBarrier, Finished, SEND | MAIL => "accepted_work_never_lost";
    // A worker that dies under a running record and is never recovered leaves
    // its boot intent, its input and its mail unresolved.
    dead_worker_is_never_recovered_leaves_the_intent_mutant
        : NoActorRecovery, Finished, REPLACE | WORKER_CRASH => "intent_settled";
    dead_worker_is_never_recovered_leaves_the_input_mutant
        : NoActorRecovery, Finished, SEND | WORKER_CRASH => "input_resolved";
    dead_worker_is_never_recovered_leaves_the_mail_mutant
        : NoActorRecovery, Finished, MAIL | WORKER_CRASH => "mail_resolved";
    // RetryPark: a refused park is asked again once its reason is gone.
    coordinator_never_retries_a_refused_park_mutant
        : ParkNeverRetries, Finished, MAIL => "finished_child_is_parked";
    // A close can register between the caller's snapshot and the wake's
    // lifecycle admission; the admission, under the owner lock, must refuse it.
    wake_admitted_after_a_close_registered_in_the_gap_mutant
        : AdmissionIgnoresRegisteredClose, Parked, MAIL | CLOSE => "closing_is_never_woken";
    // 64701b233
    teardown_leaves_the_boot_intent_mutant
        : TeardownKeepsIntent, Finished, REPLACE | CLOSE => "parked_or_stopped_has_no_intent";
    holding_admission_across_wake_waits_mutant
        : HoldsAdmissionAcrossWaits, Parked, SEND => "admission_not_held_across_waits";
}

// 6a662bf71 and 1319afce6 show up as loops: a recurring action without a
// budget or a state change.
#[test]
fn accepted_wake_restarted_without_backoff_mutant() {
    loops(
        "accepted_wake_restarted_without_backoff_mutant",
        Child::new(Scenario::Finished, WORKER_CRASH).mutant(Mutant::NoBackoff),
    );
}

#[test]
fn coordinator_reparks_a_turn_it_settled_mutant() {
    loops(
        "coordinator_reparks_a_turn_it_settled_mutant",
        Child::new(Scenario::Finished, SEND).mutant(Mutant::ReparksSettledTurn),
    );
}

// -- known defects: the code violates these today -----------------------------

// #1744 item 1: a foreground lifecycle cancels a committed worker replacement.
#[test]
fn known_defect_foreground_cancels_a_committed_worker_replacement() {
    finds(
        "1744-1",
        Child::new(Scenario::Finished, REPLACE | FOREGROUND)
            .only(&["committed_replacement_never_cancelled"]),
        "committed_replacement_never_cancelled",
    );
}

// #1744 item 2: a background task writes project memory after the last sync
// and before the park stops the worker.
#[test]
fn known_defect_project_memory_written_after_the_last_sync() {
    finds(
        "1744-2",
        Child::new(Scenario::Finished, MEMORY).only(&["project_memory_synced_before_stop"]),
        "project_memory_synced_before_stop",
    );
}

// #1807. Found by the model: a wake that fails after it was accepted can leave the
// child running and idle, and nothing parks it again.
#[test]
fn known_defect_a_woken_child_whose_input_never_arrives_is_never_parked_again() {
    finds(
        "woken-never-reparked",
        Child::new(Scenario::Parked, SEND | WAKE_FAIL).only(&["woken_child_is_parked_again"]),
        "woken_child_is_parked_again",
    );
}

/// Properties no mutant can break through a production decision, with the reason.
const NO_MUTANT: &[(&str, &str)] = &[(
    "closed_child_has_no_worker",
    "the close's worker stop is a physical effect with no production decision to remove",
)];

#[test]
fn every_property_has_a_mutant_a_known_defect_or_a_reason() {
    for property in properties() {
        if matches!(property.expectation, stateright::Expectation::Sometimes) {
            continue;
        }
        let name = property.name;
        assert!(
            MUTANT_PROPERTIES.contains(&name)
                || KNOWN_DEFECTS.contains(&name)
                || NO_MUTANT.iter().any(|(listed, _)| *listed == name),
            "property {name} has no mutant, known defect or listed reason"
        );
    }
}

// #1744 item 3: a startup rejection decided on a lagging projection publishes a
// child whose brief the worker accepted and finished as a failed start. The
// stop is not what fails the child: the stale rejection reaches a settlement
// path, and the published group says Failed. Fix in a separate change.
#[test]
fn known_defect_a_started_child_is_published_as_a_failed_start() {
    finds(
        "1744-3",
        Child::new(Scenario::Starting, REJECT_STALE).only(&["started_child_never_fails_start"]),
        "started_child_never_fails_start",
    );
}

// Found by the model, in master's behaviour: a close registers while a
// failed-start stop runs. The stop's precheck finds the close and answers "not
// running", the record does not yet prove the worker stopped, and the drain's
// error pauses its startup queue. The close then ends the child and the
// rejection is never published. Tracked as #1816; no production change here.
#[test]
fn known_defect_a_close_strands_a_startup_rejection() {
    finds(
        "close-strands-rejection",
        Child::new(Scenario::Starting, CLOSE)
            .only(&["a_close_does_not_strand_a_startup_rejection"]),
        "a_close_does_not_strand_a_startup_rejection",
    );
}
