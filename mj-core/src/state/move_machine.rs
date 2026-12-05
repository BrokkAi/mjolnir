//! Pure decisions shared by Move recovery and worker hold repair.

use super::SessionState;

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
