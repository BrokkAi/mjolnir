//! Decisions for who owns a sub-agent's worker between the end of its turn and
//! its park, its wake, or its stop as a failed start. Callers perform the
//! effects. Each function reads the facts it is given and nothing else: no I/O,
//! no clock. See `.agents/plans/model-checked-subagent-lifecycle.md`.

use crate::state::SessionState;

// ---------------------------------------------------------------------------
// Where a child is in its park / wake cycle.
// ---------------------------------------------------------------------------

/// What a caller that holds input for a child must do about its worker.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum ChildLife {
    /// A running record with no park or wake in flight.
    Running,
    /// A park is in flight. The record still says `Running`, or already says
    /// `Parked` while the park finishes.
    Parking,
    /// The record says `Parked` and nothing is in flight.
    Parked,
    /// The child is being closed or destroyed.
    Closing,
    /// Any other record state.
    Other,
}

impl ChildLife {
    /// `park_running` comes from the lifecycle registry, the only owner of "a
    /// Park is running for this session".
    pub fn of(state: SessionState, park_running: bool) -> Self {
        match state {
            SessionState::Parked if park_running => Self::Parking,
            SessionState::Parked => Self::Parked,
            SessionState::Running if park_running => Self::Parking,
            SessionState::Running => Self::Running,
            SessionState::Closing | SessionState::Destroying => Self::Closing,
            _ => Self::Other,
        }
    }

    /// Input for this child needs a wake, or the end of the park in flight,
    /// before it can reach a worker. This is the one answer to "is this child
    /// parked or parking".
    pub fn wants_wake(self) -> bool {
        matches!(self, Self::Parked | Self::Parking)
    }
}

// ---------------------------------------------------------------------------
// Park admission.
// ---------------------------------------------------------------------------

/// The facts that decide whether a housekeeping park may start. A park never
/// preempts a worker owner: it defers and the coordinator asks again.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ParkAdmissionInput {
    /// The lifecycle registry's view, read under the runtime owner lock
    /// before the request queues. `None` once the request is first in line.
    pub owner: Option<OwnerFacts>,
    /// Read when the request is first in line.
    pub worker: WorkerOwnerFacts,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct OwnerFacts {
    /// Some lifecycle request is queued for the session.
    pub intent_queued: bool,
    /// A lifecycle operation is running for the session.
    pub lifecycle_running: bool,
}

/// Each fact is `None` until the caller has read it. Reading a fact takes a
/// resource or does I/O, so the caller asks in the order below and stops at the
/// first `Defer`: a later fact is read only after the earlier ones passed.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct WorkerOwnerFacts {
    /// 1. The recovery gate admitted a foreground entry: no foreground
    ///    holder, background holder (including a worker replacement) or relay lease.
    pub gate_admits: Option<bool>,
    /// 2. A durable worker restart intent exists for the session.
    pub restart_intent: Option<bool>,
    /// 3. The project-memory sync slot is free.
    pub memory_slot_free: Option<bool>,
    /// 4. Handoff admission was refused because the daemon is draining.
    pub draining: Option<bool>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum DeferReason {
    LifecycleQueued,
    LifecycleRunning,
    GateRefused,
    WorkerRestartIntent,
    MemorySyncBusy,
    Draining,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ParkAdmission {
    /// Every fact given passes. With all facts given, the park is admitted.
    Admit,
    Defer(DeferReason),
}

pub fn park_admission(input: &ParkAdmissionInput) -> ParkAdmission {
    use DeferReason::*;
    if let Some(owner) = input.owner {
        if owner.intent_queued {
            return ParkAdmission::Defer(LifecycleQueued);
        }
        if owner.lifecycle_running {
            return ParkAdmission::Defer(LifecycleRunning);
        }
    }
    let worker = input.worker;
    if worker.gate_admits == Some(false) {
        ParkAdmission::Defer(GateRefused)
    } else if worker.restart_intent == Some(true) {
        ParkAdmission::Defer(WorkerRestartIntent)
    } else if worker.memory_slot_free == Some(false) {
        ParkAdmission::Defer(MemorySyncBusy)
    } else if worker.draining == Some(true) {
        ParkAdmission::Defer(Draining)
    } else {
        ParkAdmission::Admit
    }
}

// ---------------------------------------------------------------------------
// The park itself.
// ---------------------------------------------------------------------------

/// How one park attempt ended. Only [`ParkOutcome::Parked`] changed anything.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum ParkOutcome {
    /// The worker was stopped and the record says `Parked` (or `Error` for a
    /// failed start).
    Parked,
    /// The child had work in flight or queued, such as a prompt its parent
    /// sent after the turn ended, so it was left running.
    Busy,
    /// The child is not a running sub-agent any more (it is closing, already
    /// parked, or gone), so there was nothing to park.
    NotRunning,
    /// A failed-start stop could not tell whether the brief was accepted: the
    /// daemon's projection has not applied the worker's events through this
    /// ordinal. Nothing was stopped and nothing is implied about the brief;
    /// the caller decides again once the projection has caught up.
    ReceiptBehind(u64),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum BusyReason {
    /// Admission deferred the park.
    Declined,
    /// The worker reported work at the idle barrier, or the barrier was refused.
    WorkerBusy,
    /// The parent's message for the child is in the outbox and undelivered.
    UndeliveredMail,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ParkDecision {
    /// The record says running: take the worker's idle barrier.
    TakeBarrier,
    /// The barrier holds: stop the worker, then record the child.
    Stop,
    /// A failed start whose record already says `Error`: make sure the worker
    /// is stopped; the record is already written.
    StopFailedWorker,
    Busy(BusyReason),
    NotRunning,
    /// The startup brief was accepted and finished: leave the child running
    /// and let the startup drain's acceptance path observe it.
    BriefAccepted(u64),
    /// The receipt cannot be read yet: the projection is behind this ordinal.
    ReceiptBehind(u64),
}

impl ParkDecision {
    pub fn outcome(self) -> Option<ParkOutcome> {
        match self {
            Self::Stop | Self::StopFailedWorker => Some(ParkOutcome::Parked),
            // The child keeps its work; callers see the same outcome as a busy worker.
            Self::Busy(_) | Self::BriefAccepted(_) => Some(ParkOutcome::Busy),
            Self::ReceiptBehind(through) => Some(ParkOutcome::ReceiptBehind(through)),
            Self::NotRunning => Some(ParkOutcome::NotRunning),
            Self::TakeBarrier => None,
        }
    }
}

/// What the daemon knows before it loads a controller. `None` means go on.
pub fn park_precheck(
    close_requested: bool,
    failure: bool,
    undelivered_mail: bool,
) -> Option<ParkDecision> {
    if close_requested {
        Some(ParkDecision::NotRunning)
    } else if !failure && undelivered_mail {
        // A failed start has no task to lose.
        Some(ParkDecision::Busy(BusyReason::UndeliveredMail))
    } else {
        None
    }
}

/// What the caller found about a failed start's brief once the barrier held.
/// Under the barrier the brief is neither active nor queued, so any record of
/// it means the worker accepted it, whatever its outcome.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BriefReceipt {
    /// Not a failed-start stop, or no record of the brief.
    Absent,
    /// The worker accepted the brief at this ordinal.
    Accepted(u64),
    /// The live snapshot does not show the brief, and the projection has not
    /// applied events through this ordinal (the snapshot's), so it cannot say
    /// either.
    ProjectionBehind(u64),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BarrierOutcome {
    /// Not taken yet.
    NotYet,
    /// The lease or its verified snapshot was refused.
    Refused,
    /// The worker holds its idle barrier. `quota_declined` is true when the
    /// caller required a deferred quota assessment and the worker has none.
    Reached {
        quota_declined: bool,
        brief: BriefReceipt,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ParkInput {
    /// A failed-start stop rather than a housekeeping park.
    pub failure: bool,
    /// The record as the controller loaded it; `None` if the session is gone.
    pub record: Option<SessionState>,
    pub barrier: BarrierOutcome,
}

pub fn park_decision(input: &ParkInput) -> ParkDecision {
    match input.record {
        None => ParkDecision::NotRunning,
        Some(SessionState::Error) if input.failure => ParkDecision::StopFailedWorker,
        Some(SessionState::Running) => match input.barrier {
            BarrierOutcome::NotYet => ParkDecision::TakeBarrier,
            BarrierOutcome::Refused => ParkDecision::Busy(BusyReason::WorkerBusy),
            BarrierOutcome::Reached {
                quota_declined: true,
                ..
            } => ParkDecision::Busy(BusyReason::WorkerBusy),
            // A rejection decided on a lagging projection must not stop a child
            // that did its work (#1744 item 3).
            BarrierOutcome::Reached {
                brief: BriefReceipt::Accepted(ordinal),
                ..
            } if input.failure => ParkDecision::BriefAccepted(ordinal),
            BarrierOutcome::Reached {
                brief: BriefReceipt::ProjectionBehind(through),
                ..
            } if input.failure => ParkDecision::ReceiptBehind(through),
            BarrierOutcome::Reached { .. } => ParkDecision::Stop,
        },
        Some(_) => ParkDecision::NotRunning,
    }
}

// ---------------------------------------------------------------------------
// Startup rejection.
// ---------------------------------------------------------------------------

/// A record that no longer needs a worker stop for a rejected start. A
/// readiness failure can record `Error` while the worker still holds its
/// target, so `Error` with a target does not count.
pub fn startup_worker_stopped(record: Option<(SessionState, bool)>) -> bool {
    record.is_none_or(|(state, has_target)| {
        startup_worker_is_terminal(Some(state)) && (state != SessionState::Error || !has_target)
    })
}

pub fn startup_worker_is_terminal(state: Option<SessionState>) -> bool {
    matches!(
        state,
        None | Some(
            SessionState::Error
                | SessionState::Lost
                | SessionState::Stopped
                | SessionState::DestroyedWithDataLoss
        )
    )
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StartupRejectionInput {
    /// The durable record and whether it still names a target; `None` if gone.
    pub record: Option<(SessionState, bool)>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StartupRejection {
    /// The worker is already stopped: publish the failure.
    AlreadyStopped,
    /// Stop the worker with the failure as its cause.
    StopWithCause,
}

pub fn startup_rejection(input: &StartupRejectionInput) -> StartupRejection {
    if startup_worker_stopped(input.record) {
        StartupRejection::AlreadyStopped
    } else {
        StartupRejection::StopWithCause
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StartupSettlement {
    /// The worker stopped: fail the group and tell the parent.
    PublishFailure,
    /// The worker kept its work: the drain goes on to observe the brief.
    LeaveRunning,
    /// Nothing was running; publish only when the record proves the worker
    /// stopped.
    ConfirmStopped,
    /// The receipt cannot be read until the projection has applied events
    /// through this ordinal. Nothing was stopped: wait for that (or for the
    /// record to leave `Running`), then decide again from the top.
    RetryAfterProjection(u64),
}

pub fn startup_settlement(outcome: ParkOutcome) -> StartupSettlement {
    match outcome {
        ParkOutcome::Parked => StartupSettlement::PublishFailure,
        ParkOutcome::Busy => StartupSettlement::LeaveRunning,
        ParkOutcome::NotRunning => StartupSettlement::ConfirmStopped,
        ParkOutcome::ReceiptBehind(through) => StartupSettlement::RetryAfterProjection(through),
    }
}

// ---------------------------------------------------------------------------
// Wake.
// ---------------------------------------------------------------------------

/// What a probe of the child's worker said. `Unknown` never counts as dead:
/// a probe that failed proves nothing (a duplicate worker was once admitted
/// because `ps` failing read as dead).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Liveness {
    Alive,
    Dead,
    Unknown,
}

impl Liveness {
    /// Read the liveness script's exit status and output.
    pub fn from_probe(status: i32, stdout: &str) -> Self {
        if status != 0 {
            return Self::Unknown;
        }
        match stdout.trim() {
            "dead" => Self::Dead,
            "alive" | "starting" => Self::Alive,
            _ => Self::Unknown,
        }
    }

    pub fn is_dead(self) -> bool {
        self == Self::Dead
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum UnparkDecision {
    /// Already running: nothing to do.
    AlreadyRunning,
    /// An intent row exists: probe the worker before deciding.
    ProbeLiveness,
    /// The intent's worker is proved dead: retire the intent, then begin.
    RetireDeadIntent,
    /// The intent's worker may be alive.
    RefuseLiveBoot,
    Begin,
    /// The record is in a state that cannot be woken.
    Refuse(SessionState),
}

/// `intent` says a worker restart intent row exists; the phase does not matter
/// because only a proved-dead worker lets the wake retire it. `liveness` is
/// `None` until the caller has probed; a probe is needed only with an intent.
pub fn unpark_decision(
    state: SessionState,
    intent: bool,
    liveness: Option<Liveness>,
) -> UnparkDecision {
    match (state, intent, liveness) {
        (SessionState::Running, ..) => UnparkDecision::AlreadyRunning,
        (SessionState::Parked, false, _) => UnparkDecision::Begin,
        (SessionState::Parked, true, None) => UnparkDecision::ProbeLiveness,
        (SessionState::Parked, true, Some(Liveness::Dead)) => UnparkDecision::RetireDeadIntent,
        (SessionState::Parked, true, Some(_)) => UnparkDecision::RefuseLiveBoot,
        (other, ..) => UnparkDecision::Refuse(other),
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WakeFailure {
    /// The worker is proved dead: the child returns to `Parked`, the failure
    /// is recorded and the intent released in one transaction.
    RollbackToParked,
    /// The working directory is gone for good: the child is `Error`.
    MarkError,
    /// The worker may be alive: leave `Running` and the intent for the actor.
    LeaveForActor,
}

pub fn wake_failure(liveness: Liveness, working_directory_missing: bool) -> WakeFailure {
    if working_directory_missing {
        WakeFailure::MarkError
    } else if liveness.is_dead() {
        WakeFailure::RollbackToParked
    } else {
        WakeFailure::LeaveForActor
    }
}

#[cfg(test)]
mod model;
