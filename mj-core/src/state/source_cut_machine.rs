//! Decisions for cutting a recoverable source.

use super::{SessionState, session_move::MovePhase};

pub fn move_awaits_source_stop_reconciliation(
    in_place: bool,
    phase: MovePhase,
    queue_admission_started: bool,
    session_state: SessionState,
    has_recovery_session: bool,
    has_checkpoint: bool,
    has_suspend_generation: bool,
) -> bool {
    !in_place
        && phase == MovePhase::Capturing
        && !queue_admission_started
        && session_state == SessionState::Closing
        && !has_recovery_session
        && !has_checkpoint
        && !has_suspend_generation
}

#[cfg(test)]
#[test]
fn historical_move_does_not_own_an_unrelated_closing_session() {
    for phase in [MovePhase::Failed, MovePhase::Cancelled] {
        assert!(!move_awaits_source_stop_reconciliation(
            false,
            phase,
            false,
            SessionState::Closing,
            false,
            false,
            false,
        ));
    }
    assert!(move_awaits_source_stop_reconciliation(
        false,
        MovePhase::Capturing,
        false,
        SessionState::Closing,
        false,
        false,
        false,
    ));
    assert!(!move_awaits_source_stop_reconciliation(
        false,
        MovePhase::Capturing,
        false,
        SessionState::Closing,
        false,
        true,
        false,
    ));
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FailedSourceCutOutcome {
    HandoffInterrupted,
    AwaitStopReconciliation,
    PublishTerminal,
}

pub fn failed_source_cut_outcome(
    shutdown_interrupted: bool,
    awaiting: bool,
) -> FailedSourceCutOutcome {
    if shutdown_interrupted {
        FailedSourceCutOutcome::HandoffInterrupted
    } else if awaiting {
        FailedSourceCutOutcome::AwaitStopReconciliation
    } else {
        FailedSourceCutOutcome::PublishTerminal
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReconciledSourceStopAction {
    ContinueMove,
    PublishFailure,
}

pub fn after_reconciled_source_stop(
    active_capturing: bool,
    cancellation_requested: bool,
    prior_error_recorded: bool,
) -> ReconciledSourceStopAction {
    if active_capturing && !cancellation_requested && !prior_error_recorded {
        ReconciledSourceStopAction::ContinueMove
    } else {
        ReconciledSourceStopAction::PublishFailure
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SourceStopRecovery {
    RestoreRunning,
    SettleAcceptedStop,
}

/// Decide how to recover an unsealed source after its stop.
pub fn recover_unsealed_source_stop(
    barrier_closed: bool,
    stop_recorded: bool,
    checkpoint_only: bool,
    worker_dead: bool,
) -> Option<SourceStopRecovery> {
    if stop_recorded || checkpoint_only || worker_dead {
        Some(SourceStopRecovery::SettleAcceptedStop)
    } else if barrier_closed {
        Some(SourceStopRecovery::RestoreRunning)
    } else {
        None
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PostStopWorkerMode {
    Unchecked,
    ProbeFailed,
    Absent,
    CheckpointOnly,
    Harness,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PostStopErrorDecision {
    ReturnError,
    ProbeWorker,
    ProbeFailed,
    RestartRefusedOriginDelta,
    AlreadyStopped,
    ClearAndRollbackDeferred,
    ClearAndFailCheckpoint,
}

/// Classify a failed stop without losing an unresolved durable operation.
pub fn post_stop_error(
    shutdown_or_cancelled: bool,
    suspend_pending: bool,
    upgrade_failure: bool,
    deferred: bool,
    quota_unrequested: bool,
    mode: PostStopWorkerMode,
) -> PostStopErrorDecision {
    use PostStopErrorDecision as D;
    use PostStopWorkerMode as M;
    if shutdown_or_cancelled || suspend_pending {
        return D::ReturnError;
    }
    match mode {
        M::Unchecked => D::ProbeWorker,
        M::ProbeFailed => D::ProbeFailed,
        M::Absent | M::CheckpointOnly if upgrade_failure || deferred || quota_unrequested => {
            D::RestartRefusedOriginDelta
        }
        M::Absent | M::CheckpointOnly => D::AlreadyStopped,
        M::Harness if deferred => D::ClearAndRollbackDeferred,
        M::Harness => D::ClearAndFailCheckpoint,
    }
}

/// Select the strongest worker capability needed by this cut.
pub fn required_protocol(quota_move: bool, mirror_suspend: bool) -> Option<u32> {
    if quota_move {
        Some(crate::relay::RELAY_CUT_CHECKED_QUIESCE_PROTOCOL)
    } else if mirror_suspend {
        Some(crate::relay::RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL)
    } else {
        None
    }
}

/// A quota cut must still name the continuation that the worker owns.
pub fn quota_recovery(
    operational: &crate::relay::RelayOperationalState,
) -> Option<&crate::continuation::QuotaRecovery> {
    let continuation = &operational.continuation;
    let recovery = continuation.quota_recovery.as_ref()?;
    (!continuation.quota_suppressed
        && !recovery.submitted
        && continuation.user_command_id.as_deref() == Some(recovery.user_command_id.as_str())
        && continuation.completed_command_id.as_deref()
            == Some(recovery.completed_command_id.as_str()))
    .then_some(recovery)
}

/// A recovered cut can stop its source only with a quiescence receipt or a
/// source that was already parked when the operation began.
pub fn recovery_quiescence(parked: bool, receipt: bool) -> bool {
    parked || receipt
}

pub enum Recovery<T> {
    Rollback(T),
    Verify,
}

pub fn recovery<T>(rollback_reason: Option<T>) -> Recovery<T> {
    match rollback_reason {
        Some(reason) => Recovery::Rollback(reason),
        None => Recovery::Verify,
    }
}

pub enum Quiescence<T> {
    AlreadyComplete,
    Refuse(T),
    RequestStop,
}

pub fn quiescence<T>(completed: bool, cut_refusal: Option<T>) -> Quiescence<T> {
    if completed {
        Quiescence::AlreadyComplete
    } else if let Some(reason) = cut_refusal {
        Quiescence::Refuse(reason)
    } else {
        Quiescence::RequestStop
    }
}

pub enum Cleanup<E> {
    Teardown,
    Refuse(E),
}

/// Teardown consumes the result of verifying the recovery copy.
pub fn cleanup<E>(verification: Result<(), E>) -> Cleanup<E> {
    match verification {
        Ok(()) => Cleanup::Teardown,
        Err(error) => Cleanup::Refuse(error),
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Stage {
    Capture,
    Pin,
    Verify,
    Children,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Effect {
    Pin,
    Verify,
    StopChildren,
    Seal,
    Rollback,
}

/// Decide the next effect at an external or durable boundary.
pub fn after(stage: Stage, succeeded: bool) -> Effect {
    if !succeeded {
        return Effect::Rollback;
    }
    match stage {
        Stage::Capture => Effect::Pin,
        Stage::Pin => Effect::Verify,
        Stage::Verify => Effect::StopChildren,
        Stage::Children => Effect::Seal,
    }
}

#[cfg(test)]
mod model;
