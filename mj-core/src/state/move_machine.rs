//! Pure decisions shared by Move recovery and worker hold repair.

use super::SessionState;

use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CloseKind {
    Suspend,
    Close,
    Restart,
}

impl CloseKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Suspend => "suspend",
            Self::Close => "close",
            Self::Restart => "restart",
        }
    }

    pub fn from_stored(value: &str) -> Option<Self> {
        match value {
            "suspend" => Some(Self::Suspend),
            "close" => Some(Self::Close),
            "restart" => Some(Self::Restart),
            _ => None,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum RecipientDisposition {
    Live,
    Resumable,
    ClosedForGood,
}

pub fn request_close_kind(existing: Option<CloseKind>, requested: CloseKind) -> CloseKind {
    if existing == Some(CloseKind::Close) {
        CloseKind::Close
    } else {
        requested
    }
}

pub fn active_close_kind(kinds: impl IntoIterator<Item = CloseKind>) -> Option<CloseKind> {
    kinds
        .into_iter()
        .fold(None, |active, kind| match (active, kind) {
            (Some(CloseKind::Close), _) | (_, CloseKind::Close) => Some(CloseKind::Close),
            (Some(CloseKind::Suspend), _) | (_, CloseKind::Suspend) => Some(CloseKind::Suspend),
            _ => Some(CloseKind::Restart),
        })
}

/// The active close intent, excluding settled durable close records.
pub fn in_progress_close_kind(
    state: Option<SessionState>,
    durable_close_kind: Option<CloseKind>,
    in_flight_close_kind: Option<CloseKind>,
) -> Option<CloseKind> {
    use SessionState::*;
    let durable = match state {
        None | Some(Stopped | DestroyedWithDataLoss | Lost) => None,
        Some(Closing) => Some(durable_close_kind.unwrap_or(CloseKind::Suspend)),
        Some(Destroying) => Some(durable_close_kind.unwrap_or(CloseKind::Close)),
        _ => None,
    };
    active_close_kind(durable.into_iter().chain(in_flight_close_kind))
}

pub fn recipient_disposition(
    state: Option<SessionState>,
    durable_close_kind: Option<CloseKind>,
    in_flight_close_kind: Option<CloseKind>,
    archived: bool,
    is_subagent: bool,
    resume_with_parent: bool,
) -> RecipientDisposition {
    use RecipientDisposition::{ClosedForGood, Live, Resumable};
    use SessionState::*;
    let Some(state) = state else {
        return ClosedForGood;
    };
    if in_flight_close_kind == Some(CloseKind::Close)
        || durable_close_kind == Some(CloseKind::Close)
        || matches!(state, DestroyedWithDataLoss | Lost)
        || (archived && matches!(state, Error | StartupCleanup))
    {
        return ClosedForGood;
    }
    match state {
        Stopped if durable_close_kind.is_none() && is_subagent && !resume_with_parent => {
            ClosedForGood
        }
        Stopped | Closing => Resumable,
        Destroying => {
            if durable_close_kind == Some(CloseKind::Suspend)
                || in_flight_close_kind == Some(CloseKind::Suspend)
            {
                Resumable
            } else {
                ClosedForGood
            }
        }
        _ if in_flight_close_kind.is_some() => Resumable,
        Error | StartupCleanup => Resumable,
        Provisioning | Running | Disconnected | Checkpointing | Parked => Live,
        DestroyedWithDataLoss | Lost => ClosedForGood,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SubmissionFenceReason {
    ClosingForGood,
    Suspending,
    Restarting,
    NotLive,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SubmissionFenceDecision {
    Allow,
    Refuse(SubmissionFenceReason),
}

pub fn submission_fence(
    disposition: RecipientDisposition,
    in_flight_close: Option<CloseKind>,
    _command: &crate::relay::RelayCommand,
) -> SubmissionFenceDecision {
    use SubmissionFenceReason::*;
    match in_flight_close {
        Some(CloseKind::Close) => SubmissionFenceDecision::Refuse(ClosingForGood),
        Some(CloseKind::Suspend) => SubmissionFenceDecision::Refuse(Suspending),
        Some(CloseKind::Restart) => SubmissionFenceDecision::Refuse(Restarting),
        None if disposition == RecipientDisposition::ClosedForGood => {
            SubmissionFenceDecision::Refuse(ClosingForGood)
        }
        None if disposition != RecipientDisposition::Live => {
            SubmissionFenceDecision::Refuse(NotLive)
        }
        None => SubmissionFenceDecision::Allow,
    }
}

/// The durable owner of an interrupted Move, shared by startup and intent GC.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum MoveRecoveryOwner {
    Move,
    Close,
}

pub fn move_recovery_owner(
    state: Option<SessionState>,
    exact_close_intent: bool,
) -> Option<MoveRecoveryOwner> {
    recover(RecoveryImage {
        operation: None,
        session: state.map(RecoverySession::State),
        exact_close_intent: Some(exact_close_intent),
    })
    .owner
    .flatten()
}

fn recovery_owner(
    state: Option<SessionState>,
    exact_close_intent: bool,
) -> Option<MoveRecoveryOwner> {
    if exact_close_intent {
        Some(MoveRecoveryOwner::Close)
    } else if matches!(
        state,
        Some(SessionState::Closing | SessionState::Destroying)
    ) {
        Some(MoveRecoveryOwner::Move)
    } else {
        None
    }
}

/// What to do with a durable hold after its Move is no longer executing.
#[derive(Debug, PartialEq, Eq)]
pub enum OrphanedInPlaceMoveHoldAction {
    OwnedByActiveMove,
    Release {
        operation_id: String,
        expected_harness_restarted: Option<bool>,
    },
    KeepUnsettled {
        operation_id: String,
    },
}

pub fn classify_orphaned_in_place_move_hold(
    hold: &crate::relay::InPlaceMoveHold,
    current_move: Option<&crate::state::MoveOperation>,
) -> OrphanedInPlaceMoveHoldAction {
    use crate::{relay::InPlaceReloadPhase, state::MovePhase};
    use OrphanedInPlaceMoveHoldAction::*;
    let owner = current_move.filter(|op| op.in_place && op.operation_id == hold.operation_id);
    // The Move controller settles every active or fenced in-place Move,
    // including a `DispatchReleased` one whose release has not been confirmed.
    if owner.is_some_and(|op| op.is_active() || op.awaits_worker_reload()) {
        return OwnedByActiveMove;
    }
    // A settled record names the destination; a missing fence alone does not
    // prove that a started reload's destination has been recorded.
    let settled = owner.is_some_and(|op| {
        op.phase == MovePhase::Completed
            || (!op.is_active()
                && !op.in_place_state.is_fenced()
                && matches!(
                    hold.reload_phase,
                    Some(InPlaceReloadPhase::FailedAfterCommit { .. })
                ))
    });
    if settled || (!hold.harness_restarted && hold.reload_phase.is_none()) {
        Release {
            operation_id: hold.operation_id.clone(),
            expected_harness_restarted: (!settled).then_some(false),
        }
    } else {
        KeepUnsettled {
            operation_id: hold.operation_id.clone(),
        }
    }
}

/// The first recovery decision uses the durable Move before consulting any
/// external resource. In-place recovery must precede queue recovery because
/// DispatchReleased also marks queue admission as started.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RecoveryEntry {
    InPlace,
    DestinationOwned,
    SourceOwned,
}

pub fn recovery_entry(operation: &crate::state::MoveOperation) -> RecoveryEntry {
    if operation.in_place {
        RecoveryEntry::InPlace
    } else if operation.queue_admission_started || operation.phase.destination_owns() {
        RecoveryEntry::DestinationOwned
    } else {
        RecoveryEntry::SourceOwned
    }
}

/// A retry without a queue option inherits the durable choice after queue
/// admission starts. Before that boundary it uses the usual discard default.
pub fn retry_queue(
    requested: Option<crate::state::ResumeQueueDisposition>,
    retry: Option<&crate::state::MoveOperation>,
) -> (crate::state::ResumeQueueDisposition, bool) {
    use crate::state::ResumeQueueDisposition;
    let locked = retry
        .filter(|op| op.queue_admission_started)
        .map(|op| op.queue);
    (
        requested
            .or(locked)
            .unwrap_or(ResumeQueueDisposition::Discard),
        locked.is_some(),
    )
}

/// After an interrupted restore a running destination is adopted only in the
/// phases where restore could have started it. Callers still verify that its
/// profile and target match the accepted selection before committing ownership.
pub fn recovery_has_ready_destination(phase: crate::state::MovePhase, state: SessionState) -> bool {
    matches!(
        phase,
        crate::state::MovePhase::Restoring | crate::state::MovePhase::DestinationStarting
    ) && state == SessionState::Running
}

/// Result of joining a lifecycle request to the existing owner.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum JoinDecision {
    Join,
    DifferentRequest,
    DifferentOperation,
    DifferentWorkspace,
}

pub fn admit_join(
    child_close: bool,
    same_request: bool,
    same_operation: bool,
    same_workspace: bool,
    permanent_close_compatible: bool,
) -> JoinDecision {
    if !child_close && !same_request {
        JoinDecision::DifferentRequest
    } else if !same_operation {
        JoinDecision::DifferentOperation
    } else if !permanent_close_compatible {
        JoinDecision::DifferentRequest
    } else if !same_workspace {
        JoinDecision::DifferentWorkspace
    } else {
        JoinDecision::Join
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CancelDecision {
    Refuse,
    Cancel,
    CancelDestination,
}

pub fn admit_cancellation(
    pending_upgrade_failed: bool,
    executing: bool,
    moving_destination: bool,
) -> CancelDecision {
    if !pending_upgrade_failed && !executing && !moving_destination {
        CancelDecision::Refuse
    } else if moving_destination {
        CancelDecision::CancelDestination
    } else {
        CancelDecision::Cancel
    }
}

/// A pinned final capture is recovered before any interrupted source stop.
pub fn recovery_needs_final_capture_probe(
    operation: &crate::state::MoveOperation,
    session: SessionState,
) -> bool {
    !operation.in_place
        && operation.phase == crate::state::MovePhase::Capturing
        && session == SessionState::Closing
}

/// Cross-target transitions after the corresponding effect succeeds. The
/// caller persists the returned operation together with any coupled record.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Event<'a> {
    Accepted {
        preparation: &'a crate::state::MovePreparation,
        acknowledge_interruption: bool,
    },
    CaptureStarted,
    CapturePublished,
    RestoreStarted,
    DestinationStarting,
    CancellationRequested,
    DestinationIdentified {
        session: &'a crate::state::SessionRecord,
    },
    DestinationReady,
    DestinationStorePinned {
        store_id: &'a str,
    },
    QueueAdmissionFinished,
    SourceRetired,
    QueueAdmitted,
    Completed,
    SettledCancellation,
    FenceEstablished {
        store_id: &'a str,
    },
    FenceAborted,
    UnfencedCancellationSettled,
    FencedOutcomeSettled {
        phase: crate::state::MovePhase,
    },
    ParkedMoveCompleted,
    DeadInPlaceRetired {
        reason: &'a str,
    },
    ExplicitResumeRetired,
    ReloadCommitted,
    ReloadFailedAfterCommit,
    HandoffInstalled,
    DispatchReleaseStarted,
    DispatchReleaseCompleted,
    Retry {
        queue: crate::state::ResumeQueueDisposition,
    },
    Failed {
        cancelled: bool,
    },
}

pub fn step(operation: &mut crate::state::MoveOperation, event: Event<'_>) {
    use crate::state::MovePhase;
    match event {
        Event::Accepted {
            preparation,
            acknowledge_interruption,
        } => {
            operation.accepted_preparation = Some(Box::new(preparation.clone()));
            operation.acknowledge_interruption = acknowledge_interruption;
        }
        Event::CaptureStarted => operation.phase = MovePhase::Capturing,
        Event::CapturePublished => operation.phase = MovePhase::Transferring,
        Event::RestoreStarted => operation.phase = MovePhase::Restoring,
        Event::DestinationStarting => operation.phase = MovePhase::DestinationStarting,
        Event::CancellationRequested => operation.cancellation_requested = true,
        Event::DestinationIdentified { session } => {
            operation.destination_target = session.target.clone().map(|target| *target);
            operation.destination_native_session_id = session.native_session_id.clone();
        }
        Event::DestinationStorePinned { store_id } => {
            operation.destination_store_id = Some(store_id.to_owned());
        }
        Event::QueueAdmissionFinished => operation.queue_admission_finished = true,
        Event::DestinationReady => {
            operation.phase = MovePhase::DestinationOwns;
            operation.queue_admission_started = true;
        }
        Event::SourceRetired => operation.phase = MovePhase::SourceRetired,
        Event::QueueAdmitted => operation.phase = MovePhase::QueueAdmitted,
        Event::Completed => {
            operation.phase = MovePhase::Completed;
            operation.error = None;
        }
        Event::SettledCancellation => {
            operation.cancellation_requested = true;
            operation.phase = MovePhase::Cancelled;
            operation.error = None;
        }
        Event::FenceEstablished { store_id } => {
            operation.in_place_state.fence_dispatch(store_id.to_owned());
        }
        Event::FenceAborted => operation.in_place_state.abort_fence(),
        Event::UnfencedCancellationSettled => {
            operation.in_place_state.abort_fence();
            operation.phase = MovePhase::Cancelled;
            operation.queue_admission_finished = true;
        }
        Event::FencedOutcomeSettled { phase } => {
            operation.in_place_state.release_fence();
            operation.phase = phase;
            operation.queue_admission_finished = phase == MovePhase::Cancelled;
        }
        Event::ParkedMoveCompleted => {
            operation.phase = MovePhase::Completed;
            operation.queue_admission_finished = true;
        }
        Event::DeadInPlaceRetired { reason } => {
            if operation.phase == MovePhase::DispatchReleased || operation.queue_admission_started {
                operation.phase = MovePhase::Completed;
                operation.error = None;
            } else {
                operation.phase = MovePhase::Cancelled;
                operation.error = Some(reason.to_owned());
            }
            operation.queue_admission_finished = true;
        }
        Event::ExplicitResumeRetired => {
            operation.phase = MovePhase::Cancelled;
            operation.queue_admission_finished = true;
            operation.error = Some("Recovered through an explicit Resume operation".into());
        }
        Event::ReloadCommitted => operation.in_place_state.mark_destination_committed(),
        Event::ReloadFailedAfterCommit => {
            operation.in_place_state.abort_fence();
            operation.phase = MovePhase::Failed;
        }
        Event::HandoffInstalled => operation.in_place_state.mark_handoff_complete(),
        Event::DispatchReleaseStarted => {
            operation.phase = MovePhase::DispatchReleased;
            operation.queue_admission_started = true;
        }
        Event::DispatchReleaseCompleted => {
            operation.phase = MovePhase::Completed;
            operation.in_place_state.release_fence();
            operation.queue_admission_finished = true;
        }
        Event::Retry { queue } => {
            operation.queue = queue;
            operation.cancellation_requested = false;
            operation.error = None;
        }
        Event::Failed { cancelled } => {
            if !(operation.in_place && operation.phase == MovePhase::DispatchReleased) {
                operation.phase = if cancelled {
                    MovePhase::Cancelled
                } else {
                    MovePhase::Failed
                };
            }
            operation.cancellation_requested = cancelled;
        }
    }
}

/// Whether a dead in-place Move still owns a retirement decision.
pub fn may_retire_dead_in_place(operation: &crate::state::MoveOperation) -> bool {
    operation.in_place && !operation.is_resolved()
}

/// Explicit Resume must not retire an admitted queue or a fenced worker reload.
pub fn may_retire_after_explicit_resume(operation: &crate::state::MoveOperation) -> bool {
    !operation.queue_admission_started
        && !operation.awaits_worker_reload()
        && !operation.is_resolved()
}

/// Whether the durable row may record a cancellation request. Older active
/// phases are accepted for upgrade recovery without treating them as forward
/// Move states.
pub fn cancellation_is_recordable(phase: &str, in_place: bool, fenced: bool) -> bool {
    use crate::state::{LegacyMovePhase, MovePhase};
    let value = serde_json::Value::String(phase.to_owned());
    if let Ok(phase) = serde_json::from_value::<MovePhase>(value.clone()) {
        phase.is_active() || (phase == MovePhase::Failed && in_place && fenced)
    } else {
        serde_json::from_value::<LegacyMovePhase>(value).is_ok_and(LegacyMovePhase::is_active)
    }
}

/// Admission must use the same relay store after its identity is durable.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DestinationStoreDecision {
    Missing,
    Changed,
    AlreadyPinned,
    Pin,
}

pub fn destination_store_decision(
    expected: Option<&str>,
    observed: Option<&str>,
) -> DestinationStoreDecision {
    match (expected, observed) {
        (_, None) => DestinationStoreDecision::Missing,
        (Some(expected), Some(observed)) if expected != observed => {
            DestinationStoreDecision::Changed
        }
        (Some(_), Some(_)) => DestinationStoreDecision::AlreadyPinned,
        (None, Some(_)) => DestinationStoreDecision::Pin,
    }
}

/// Decision for a queued lifecycle request while another owner is running.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ContendedAdmission {
    Join,
    Refuse,
    Preempt,
    CancelAutomaticAndWait,
    Wait,
}

/// The lifecycle requests that can contend with a Move on one session.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum LifecycleRequest {
    Move,
    Suspend,
    Restart,
    ForceDestroy,
    DestroyStopped,
    StopSubagent,
    ChildHandback,
    Other,
}

pub struct AdmissionInput {
    pub request: LifecycleRequest,
    pub identical: bool,
    pub person: bool,
    pub first: bool,
    pub active_automatic: bool,
    pub active_committed: bool,
}

/// A destroy waits for committed or teardown work instead of cancelling it.
pub fn preemption_cancels_owner(
    is_teardown: bool,
    retiring_container: bool,
    committed: bool,
) -> bool {
    !is_teardown && !retiring_container && !committed
}

pub fn lifecycle_preempts(person: bool, request: LifecycleRequest) -> bool {
    person
        && matches!(
            request,
            LifecycleRequest::ForceDestroy | LifecycleRequest::StopSubagent
        )
}

pub fn lifecycle_allowed_with_pending_move_queue(request: LifecycleRequest) -> bool {
    matches!(
        request,
        LifecycleRequest::Move | LifecycleRequest::ForceDestroy | LifecycleRequest::StopSubagent
    )
}

/// The lifecycle kinds that decide whether an operation starts committed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CommitKind {
    /// A sub-agent's worker is being stopped and its record written.
    Park,
    Cleanup,
    StartupCleanup,
    Suspend,
    Restart,
    UpgradeContainer,
    Other,
}

/// Whether an operation admitted on a record starts committed, so that nothing
/// can cancel it and `admit` waits for it instead of cancelling it.
///
/// A park is short and never cancellable: it ends with the worker stopped and
/// the record written, so a close that wants the child waits for it. A failed
/// startup's teardown must finish. A close or a Restart admitted on a record
/// that already says `Destroying` was past its point of no return before this
/// daemon started: its checkpoint is sealed, or a child's final conversation is
/// durable, and stopping cleanup now only strands the target.
pub fn lifecycle_starts_committed(kind: CommitKind, record_is_destroying: bool) -> bool {
    matches!(
        kind,
        CommitKind::Cleanup | CommitKind::StartupCleanup | CommitKind::Park
    ) || matches!(
        kind,
        CommitKind::Suspend | CommitKind::Restart | CommitKind::UpgradeContainer
    ) && record_is_destroying
}

pub fn admit(input: AdmissionInput) -> ContendedAdmission {
    if input.identical {
        ContendedAdmission::Join
    } else if !input.person {
        ContendedAdmission::Refuse
    } else if input.first && lifecycle_preempts(input.person, input.request) {
        ContendedAdmission::Preempt
    } else if input.active_automatic && !input.active_committed {
        ContendedAdmission::CancelAutomaticAndWait
    } else {
        ContendedAdmission::Wait
    }
}

/// The identity selected for a Move cancellation remains fixed through all
/// later store writes and lifecycle control requests.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CancelTarget<'a> {
    Stale,
    NotRunning,
    RunningWithoutId,
    Operation(&'a str),
}

pub fn select_cancel_target<'a>(
    expected: Option<&'a str>,
    running: Option<Option<&'a str>>,
    durable: Option<&'a str>,
) -> CancelTarget<'a> {
    if let Some(expected) = expected {
        if running.is_none() && durable != Some(expected) {
            CancelTarget::Stale
        } else {
            CancelTarget::Operation(expected)
        }
    } else if let Some(Some(id)) = running {
        CancelTarget::Operation(id)
    } else if let Some(id) = durable {
        CancelTarget::Operation(id)
    } else if running.is_some() {
        CancelTarget::RunningWithoutId
    } else {
        CancelTarget::NotRunning
    }
}

/// What a scoped cancellation may do after reloading the durable Move.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CancelRecovery {
    Stale,
    NotRunning,
    CompleteDispatchRelease,
    SettleWorkerReload,
}

pub fn cancel_recovery(
    target: Option<&str>,
    operation: &crate::state::MoveOperation,
) -> CancelRecovery {
    if target.is_some_and(|target| operation.operation_id != target) {
        CancelRecovery::Stale
    } else if operation.is_resolved() {
        CancelRecovery::NotRunning
    } else if operation.in_place && operation.phase == crate::state::MovePhase::DispatchReleased {
        CancelRecovery::CompleteDispatchRelease
    } else if operation.awaits_worker_reload() {
        CancelRecovery::SettleWorkerReload
    } else {
        CancelRecovery::NotRunning
    }
}

#[cfg(test)]
mod model;

/// A source may resume only after both prepared destination cleanup and the
/// restored session record confirm teardown of the destination.
pub fn destination_teardown_confirmed(
    prepared_cleaned: bool,
    current: Option<&crate::state::SessionRecord>,
    previous: &crate::state::SessionRecord,
) -> bool {
    prepared_cleaned
        && current.is_some_and(|record| {
            record.state != SessionState::Error
                && record.target.as_deref() == previous.target.as_deref()
        })
}

pub fn matches_move_retry_selection(
    operation: &crate::state::MoveOperation,
    requested: &crate::state::MoveSelection,
) -> bool {
    if operation.selection == *requested {
        return true;
    }
    failed_move_has_only_its_source(operation)
        && operation.selection
            == (crate::state::MoveSelection {
                subagents: operation.selection.subagents.clone(),
                ..requested.clone()
            })
}

pub fn retry_move_operation(
    operation: &crate::state::MoveOperation,
    source: &crate::state::SessionRecord,
    requested: &crate::state::MoveSelection,
) -> bool {
    !move_needs_fresh_capture(operation, source)
        && matches_move_retry_selection(operation, requested)
        && (operation.retry_retained() || source.lifecycle_generation_pinned)
}

pub fn failed_move_has_only_its_source(operation: &crate::state::MoveOperation) -> bool {
    !operation.in_place
        && operation.holds_source_environment()
        && matches!(
            operation.phase,
            crate::state::MovePhase::Failed | crate::state::MovePhase::Cancelled
        )
        && operation.destination_target.is_none()
        && operation
            .prepared_destination
            .as_ref()
            .is_none_or(|destination| !destination.owns_resource())
}

/// A reopened source can have newer files, prompts and journal entries.
/// Confirm a fresh Move from that source even if the old snapshot still exists.
pub fn move_needs_fresh_capture(
    operation: &crate::state::MoveOperation,
    source: &crate::state::SessionRecord,
) -> bool {
    operation.source_snapshot.is_some()
        && failed_move_has_only_its_source(operation)
        && source.state == SessionState::Running
        && source.last_profile == operation.source_profile_id
        && source
            .target
            .as_deref()
            .zip(operation.source_target.as_ref())
            .is_some_and(|(current, original)| current.same_resource(original))
}

/// A completed lifecycle receipt answers only the same replay; a new request
/// must not inherit the old operation's ownership.
pub fn completed_receipt_is_superseded(
    active_running: bool,
    fresh_request: bool,
    same_kind: bool,
    same_key: bool,
    always_fresh: bool,
) -> bool {
    !active_running && (fresh_request || !same_kind || !same_key || always_fresh)
}

/// Publish an error disposition with the Move result when its interrupted
/// source would otherwise remain Closing without a lifecycle owner.
pub fn outcome_fails_closing_source(
    operation: &crate::state::MoveOperation,
    session_state: SessionState,
    failed: bool,
    settled_cancellation: bool,
) -> bool {
    failed
        && !settled_cancellation
        && ((!operation.in_place && operation.holds_source_environment())
            || (operation.in_place && !operation.queue_admission_started))
        && session_state == SessionState::Closing
}

/// Recovery after any interrupted source-stop work has settled.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RecoveryContinuation {
    ResumeCapture,
    CancelBeforeInterruption,
    ResumeDestination,
    AdoptReadyDestination,
    ReadyDestinationMismatch,
    RollBackDestination,
    RecoverCapture,
    ExplicitRetry,
}

pub fn recovery_continuation(
    operation: &crate::state::MoveOperation,
    session_state: SessionState,
) -> RecoveryContinuation {
    use crate::state::MovePhase;
    let source_live = matches!(
        session_state,
        SessionState::Running | SessionState::Disconnected
    );
    match operation.phase {
        MovePhase::Capturing
            if operation.is_active() && source_live && !operation.cancellation_requested =>
        {
            RecoveryContinuation::ResumeCapture
        }
        MovePhase::Capturing
            if operation.in_place && source_live && operation.cancellation_requested =>
        {
            RecoveryContinuation::CancelBeforeInterruption
        }
        MovePhase::DestinationOwns | MovePhase::SourceRetired | MovePhase::QueueAdmitted => {
            RecoveryContinuation::ResumeDestination
        }
        phase if recovery_has_ready_destination(phase, session_state) => {
            RecoveryContinuation::AdoptReadyDestination
        }
        MovePhase::Transferring | MovePhase::Restoring | MovePhase::DestinationStarting => {
            RecoveryContinuation::RollBackDestination
        }
        MovePhase::Capturing => RecoveryContinuation::RecoverCapture,
        _ => RecoveryContinuation::ExplicitRetry,
    }
}

/// In-place recovery after probing the worker for a committed reload failure.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum InPlaceRecovery {
    ReleaseDispatch,
    ReconcileCancellation,
    ReconcileFailedReload,
    CheckStoreAndExecute,
}

pub fn in_place_recovery(operation: &crate::state::MoveOperation) -> InPlaceRecovery {
    use crate::state::MovePhase;
    if operation.phase == MovePhase::DispatchReleased {
        InPlaceRecovery::ReleaseDispatch
    } else if operation.cancellation_requested || operation.phase == MovePhase::Cancelled {
        InPlaceRecovery::ReconcileCancellation
    } else if operation.phase == MovePhase::Failed && operation.awaits_worker_reload() {
        InPlaceRecovery::ReconcileFailedReload
    } else {
        InPlaceRecovery::CheckStoreAndExecute
    }
}

/// Resolve the worker hold against the store that the Move fenced. A hold on
/// a recreated store is releasable only when it names this same operation.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum HoldReleaseStore {
    ForeignHold,
    Store(Option<String>),
}

pub fn hold_release_store(
    operation_id: &str,
    expected_store_id: &str,
    live_store_id: Option<&str>,
    hold: Option<&crate::relay::InPlaceMoveHold>,
) -> HoldReleaseStore {
    if hold.is_some_and(|hold| hold.operation_id != operation_id) {
        HoldReleaseStore::ForeignHold
    } else if live_store_id == Some(expected_store_id) {
        HoldReleaseStore::Store(Some(expected_store_id.to_owned()))
    } else {
        HoldReleaseStore::Store(hold.and(live_store_id).map(str::to_owned))
    }
}

/// Read Move and close intent together; an unmatched/stale close ID is inert.
pub fn exact_move_close_intent(decoded_id: &str, row_id: &str, close_id: Option<&str>) -> bool {
    decoded_id == row_id && close_id == Some(row_id)
}

/// A starting destination may accept work before its Running state is saved.
/// Its durable boot owner therefore also prevents a superseding close from
/// treating the retained source as the only live copy.
pub fn destination_blocks_superseding_close(
    current: &crate::state::SessionRecord,
    operation: &crate::state::MoveOperation,
    boot_target: Option<&crate::state::TargetLocator>,
) -> bool {
    current.state == SessionState::Running
        || (current.target.is_some()
            && current.target.as_deref() == operation.destination_target.as_ref())
        || boot_target.is_some_and(|target| current.target.as_deref() == Some(target))
}

/// A failed lookup after accepting a source stop still belongs to the accepted
/// operation. The owner must wait for a recorded stop before restoring it.
pub fn accepted_stop_failure_recovery(
    accepted: bool,
    stop_recorded: bool,
    already_quiescent: bool,
) -> Option<bool> {
    accepted.then_some(stop_recorded && !already_quiescent)
}

/// A live, non-checkpoint-only relay must reopen its closed child admission
/// when an in-place Move is reconciled.
pub fn reconciliation_reopens_child_admission(
    has_request_queue: bool,
    checkpoint_only: bool,
) -> bool {
    has_request_queue && !checkpoint_only
}

/// A cancelled unfenced Move must reopen a live source's child admission
/// before its ownership is settled.
pub fn unfenced_cancel_reopen_state(
    has_request_queue: bool,
    session: Option<&crate::state::SessionRecord>,
) -> Option<SessionState> {
    session
        .filter(|session| has_request_queue && session.target.is_some())
        .map(|session| session.state)
}

/// A child that handed back can reject a quota continuation as superseded;
/// the Move can settle without replaying that continuation.
pub fn child_handback_superseded_continuation(
    child: bool,
    rejection: Option<crate::relay::RelayErrorCode>,
) -> bool {
    child && rejection == Some(crate::relay::RelayErrorCode::InvalidRequest)
}

/// Quota continuation cannot start after its child turn handed back.
pub fn quota_recovery_is_current(operational: &crate::relay::RelayOperationalState) -> bool {
    let continuation = &operational.continuation;
    !continuation.quota_suppressed
        && continuation.user_command_id.is_some()
        && operational.assessment.as_ref().is_some_and(|assessment| {
            assessment.current()
                && assessment.action == Some(crate::assessment::Action::RecoverQuota)
                && !operational
                    .recorded_handbacks
                    .iter()
                    .any(|handback| handback.answers(&assessment.turn_id))
                && continuation.completed_command_id.as_ref() == Some(&assessment.turn_id)
                && !continuation
                    .quota_recovery
                    .as_ref()
                    .is_some_and(|recovery| {
                        recovery.submitted && recovery.completed_command_id == assessment.turn_id
                    })
        })
}

/// Hold repair either uses an existing lifecycle owner or acquires the worker
/// observation gate before inspecting and mutating the worker.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HoldRepairAdmission {
    SkipFailedWorker,
    ExistingOwner,
    AcquireObservation,
}

pub fn hold_repair_admission(worker_failed: bool, has_owner: bool) -> HoldRepairAdmission {
    if worker_failed {
        HoldRepairAdmission::SkipFailedWorker
    } else if has_owner {
        HoldRepairAdmission::ExistingOwner
    } else {
        HoldRepairAdmission::AcquireObservation
    }
}

/// Cancellation after the destination starts retains it without admitting
/// more queued commands.
pub fn destination_queue_may_continue(operation: &crate::state::MoveOperation) -> bool {
    !operation.cancellation_requested
}

/// Determine which live store may receive an idempotent dispatch release.
pub fn dispatch_release_store(
    expected_store_id: Option<&str>,
    live_store_id: Option<&str>,
    hold: Option<&crate::relay::InPlaceMoveHold>,
    operation_id: &str,
) -> Option<String> {
    match (expected_store_id, live_store_id) {
        (Some(expected), Some(live)) if expected == live => Some(live.to_owned()),
        _ if hold.is_some_and(|hold| hold.operation_id == operation_id) => {
            live_store_id.map(str::to_owned)
        }
        _ => None,
    }
}

/// Reconcile the controller fence with the worker's durable reload outcome.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ReloadReconciliation {
    FailedAfterCommit(String),
    Starting,
    Started,
    InspectLaunch,
    NotStarted,
}

pub fn reload_reconciliation(
    operation: &crate::state::MoveOperation,
    hold: Option<&crate::relay::InPlaceMoveHold>,
) -> ReloadReconciliation {
    use crate::relay::InPlaceReloadPhase;
    if let Some(InPlaceReloadPhase::FailedAfterCommit { message }) =
        hold.and_then(|hold| hold.reload_phase.as_ref())
    {
        ReloadReconciliation::FailedAfterCommit(message.clone())
    } else if hold
        .is_some_and(|hold| matches!(hold.reload_phase, Some(InPlaceReloadPhase::Committed)))
    {
        ReloadReconciliation::Starting
    } else if operation.in_place_state.destination_committed()
        || hold.is_some_and(|hold| {
            hold.harness_restarted || matches!(hold.reload_phase, Some(InPlaceReloadPhase::Started))
        })
    {
        ReloadReconciliation::Started
    } else if hold.is_none() {
        ReloadReconciliation::InspectLaunch
    } else {
        ReloadReconciliation::NotStarted
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RetryRefusal {
    EnvironmentChanged,
    QueueChanged,
}

/// A retry can change its queue only before admission starts, and cannot
/// change whether it retains the source environment.
pub fn validate_retry(
    operation: &crate::state::MoveOperation,
    in_place: bool,
    queue: crate::state::ResumeQueueDisposition,
) -> Option<RetryRefusal> {
    if operation.in_place != in_place {
        Some(RetryRefusal::EnvironmentChanged)
    } else if operation.queue_admission_started && operation.queue != queue {
        Some(RetryRefusal::QueueChanged)
    } else {
        None
    }
}

/// A durable recovery image can be partial: store GC reads close ownership
/// without decoding a Move, while the controller has the operation but has
/// already had close ownership decided by the daemon.
pub enum RecoverySession<'a> {
    State(SessionState),
    Record(&'a crate::state::SessionRecord),
}

impl RecoverySession<'_> {
    fn state(&self) -> SessionState {
        match self {
            Self::State(state) => *state,
            Self::Record(record) => record.state,
        }
    }
}

pub struct RecoveryImage<'a> {
    pub operation: Option<&'a crate::state::MoveOperation>,
    pub session: Option<RecoverySession<'a>>,
    pub exact_close_intent: Option<bool>,
}

pub struct RecoveryPlan {
    /// Outer None means the caller did not supply close intent.
    pub owner: Option<Option<MoveRecoveryOwner>>,
    pub entry: Option<RecoveryEntry>,
    pub continuation: Option<RecoveryContinuation>,
    pub in_place: Option<InPlaceRecovery>,
    pub needs_final_capture_probe: bool,
}

pub fn recover(image: RecoveryImage<'_>) -> RecoveryPlan {
    let operation = image.operation;
    let state = image.session.as_ref().map(RecoverySession::state);
    let continuation = operation.zip(state).map(|(op, state)| {
        let continuation = recovery_continuation(op, state);
        if continuation == RecoveryContinuation::AdoptReadyDestination
            && let Some(RecoverySession::Record(session)) = image.session.as_ref()
            && (Some(&session.last_profile) != op.selection.profile_id.as_ref()
                || Some(&session.target_template_id) != op.selection.target_template_id.as_ref())
        {
            RecoveryContinuation::ReadyDestinationMismatch
        } else {
            continuation
        }
    });
    RecoveryPlan {
        owner: image
            .exact_close_intent
            .map(|close| recovery_owner(state, close)),
        entry: operation.map(recovery_entry),
        continuation,
        in_place: operation.filter(|op| op.in_place).map(in_place_recovery),
        needs_final_capture_probe: operation
            .zip(state)
            .is_some_and(|(op, state)| recovery_needs_final_capture_probe(op, state)),
    }
}

/// The authorization sealed into the Move, independent of later source state.
#[derive(Clone, Copy)]
pub struct CaptureAuthorization<'a> {
    pub consent: &'a crate::suspend_consent::SuspendConsent,
    pub origins: &'a std::collections::BTreeMap<String, crate::relay::AcceptedOrigin>,
}

/// A fresh observation cannot replace the authorization accepted for this Move.
pub fn capture_authorization<'a>(
    operation: &'a crate::state::MoveOperation,
    _observed: Option<CaptureAuthorization<'a>>,
) -> CaptureAuthorization<'a> {
    CaptureAuthorization {
        consent: &operation.selection.consent,
        origins: &operation.accepted_origins,
    }
}

/// Inputs captured at acceptance of a fresh Move. External effects and the
/// atomic durable write remain the caller's responsibility.
pub struct Acceptance<'a> {
    pub source: &'a crate::state::SessionRecord,
    pub preparation: &'a crate::state::MovePreparation,
    pub operation_id: &'a str,
    pub fingerprint: String,
    pub queue: crate::state::ResumeQueueDisposition,
    pub timestamp: String,
    pub carried_keys: Vec<crate::state::GrantedMoveKey>,
}

pub fn accept(image: Acceptance<'_>) -> crate::state::MoveOperation {
    use crate::state::{InPlaceMoveState, MoveOperation, MovePhase};
    let source = image.source;
    let preparation = image.preparation;
    let selection = &preparation.selection;
    MoveOperation {
        accepted_origins: preparation
            .suspend_preflight
            .as_ref()
            .map(|preflight| preflight.accepted_origins.as_ref().clone())
            .unwrap_or_default(),
        quota_stop_reason: None,
        quota_completed_command_id: None,
        quota_continuation: None,
        prepared_destination: None,
        accepted_preparation: None,
        acknowledge_interruption: false,
        transfer_route: None,
        consent: selection.consent.clone(),
        skip_keep_paths: selection.skip_keep_paths.clone(),
        granted_keys: image.carried_keys,
        granted_ec2_rules: Vec::new(),
        in_place_continuation_command_id: None,
        in_place_state: InPlaceMoveState::Unfenced,
        deferred_environment_changes: Vec::new(),
        source_snapshot: None,
        source_checkpoint_only: false,
        in_place: preparation.in_place,
        operation_id: image.operation_id.to_owned(),
        selection: selection.clone(),
        source_profile_id: source.last_profile.clone(),
        source_target_template_id: source.target_template_id.clone(),
        source_target: source.target.clone().map(|v| *v),
        source_native_session_id: source.native_session_id.clone(),
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: None,
        destination_native_session_id: None,
        destination_store_id: None,
        configuration_fingerprint: image.fingerprint,
        checkpoint: None,
        recovery_session: None,
        queue: image.queue,
        phase: MovePhase::Capturing,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: image.timestamp.clone(),
        updated_at: image.timestamp,
        error: None,
    }
}
