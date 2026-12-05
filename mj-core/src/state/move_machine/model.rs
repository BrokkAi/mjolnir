//! Bounded model of a cancellation racing replacement of the Move row.
//! This checks one V1 slice; it is not the full Move model.
use super::*;
use stateright::{Checker, Model, Property};

fn operation(id: &str) -> crate::state::MoveOperation {
    let json = format!(
        r#"{{"operation_id":"{id}","selection":{{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null}},"source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"source_additional_mounts":[],"source_resource_allocation":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"configuration_fingerprint":"f","checkpoint":null,"recovery_session":null,"queue":"start","phase":"dispatch_released","queue_admission_started":true,"queue_admission_finished":false,"cancellation_requested":false,"created_at":"now","updated_at":"now","error":null,"in_place":true}}"#
    );
    serde_json::from_str(&json).unwrap()
}
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct RetryState {
    original_start: bool,
    options_omitted: bool,
    retried: bool,
    changed_queue: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum RetryAction {
    OmitOptions,
    Retry,
}
struct RetryModel {
    mutant: bool,
}
impl Model for RetryModel {
    type State = RetryState;
    type Action = RetryAction;
    fn init_states(&self) -> Vec<Self::State> {
        [false, true]
            .into_iter()
            .map(|original_start| RetryState {
                original_start,
                options_omitted: false,
                retried: false,
                changed_queue: false,
            })
            .collect()
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.options_omitted && !s.retried {
            actions.push(RetryAction::OmitOptions);
        }
        if !s.retried {
            actions.push(RetryAction::Retry);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        use crate::state::ResumeQueueDisposition::{Discard, Start};
        let mut n = s.clone();
        match action {
            RetryAction::OmitOptions => n.options_omitted = true,
            RetryAction::Retry => {
                let mut op = operation("original");
                op.queue = if s.original_start { Start } else { Discard };
                op.queue_admission_started = true;
                let requested = (!s.options_omitted).then_some(op.queue);
                let (queue, _) = retry_queue(requested, if self.mutant { None } else { Some(&op) });
                n.changed_queue = queue != op.queue;
                n.retried = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![Property::always(
            "locked_queue_is_unchanged",
            |_, s: &RetryState| !s.changed_queue,
        )];
        properties.push(Property::always(
            "terminal_is_settled",
            |model, s: &RetryState| !crate::model_check::is_terminal(model, s) || s.retried,
        ));
        properties
    }
}
#[test]
fn retry_inherits_locked_queue_model() {
    let model = RetryModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn retry_default_queue_mutant() {
    let checker = RetryModel { mutant: true }.checker().spawn_bfs().join();
    println!(
        "{:?}",
        checker.assert_any_discovery("locked_queue_is_unchanged")
    );
}

fn retained_source() -> crate::state::SessionRecord {
    serde_json::from_str(r#"{"id":"s","title":"session","harness_kind":"codex","last_profile":"p","bundle_id":"b","target_template_id":"t","state":"stopped","created_at":"now","updated_at":"now"}"#).unwrap()
}
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct PolicyState {
    changed: bool,
    retried: bool,
    refused: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum PolicyAction {
    ChangePolicy,
    Retry,
}
struct PolicyModel {
    mutant: bool,
}
impl Model for PolicyModel {
    type State = PolicyState;
    type Action = PolicyAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![PolicyState {
            changed: false,
            retried: false,
            refused: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.changed && !s.retried {
            actions.push(PolicyAction::ChangePolicy);
        }
        if !s.retried {
            actions.push(PolicyAction::Retry);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            PolicyAction::ChangePolicy => n.changed = true,
            PolicyAction::Retry => {
                let mut op = operation("original");
                op.in_place = false;
                op.phase = crate::state::MovePhase::Failed;
                op.queue_admission_started = false;
                op.recovery_session = Some(retained_source());
                let mut requested = op.selection.clone();
                if s.changed {
                    requested.subagents = Some(crate::subagent::SubagentPolicy::None);
                }
                let compatible = matches_move_retry_selection(&op, &requested);
                n.refused = !compatible || (self.mutant && op.selection != requested);
                n.retried = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![Property::always(
            "sealed_source_allows_policy_change",
            |_, s: &PolicyState| !s.refused,
        )];
        properties.push(Property::always(
            "terminal_is_settled",
            |model, s: &PolicyState| !crate::model_check::is_terminal(model, s) || s.retried,
        ));
        properties
    }
}
#[test]
fn sealed_source_policy_retry_model() {
    let model = PolicyModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn sealed_source_policy_mutant() {
    let checker = PolicyModel { mutant: true }.checker().spawn_bfs().join();
    println!(
        "{:?}",
        checker.assert_any_discovery("sealed_source_allows_policy_change")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct RecoveryState {
    phase: u8,
    ready: bool,
    closing: bool,
    exact_close: bool,
    wrong_identity: u8, // none, profile, target
    adopted_wrong_destination: bool,
    wrong_owner: bool,
    crashed: bool,
    recovered: bool,
    missing: bool,
    lost_ready_destination: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum RecoveryAction {
    Crash,
    Recover,
}
struct RecoveryModel {
    mutant: bool,
    ignore_identity: bool,
    drop_destination_starting: bool,
}
impl Model for RecoveryModel {
    type State = RecoveryState;
    type Action = RecoveryAction;
    fn init_states(&self) -> Vec<Self::State> {
        (0..11)
            .filter(|phase| *phase != 7)
            .flat_map(|phase| {
                [false, true].into_iter().flat_map(move |ready| {
                    [false, true].into_iter().flat_map(move |closing| {
                        [false, true].into_iter().flat_map(move |exact_close| {
                            [0, 1, 2].into_iter().filter_map(move |wrong_identity| {
                                (!(ready && closing) && (ready || wrong_identity == 0)).then_some(
                                    RecoveryState {
                                        phase,
                                        ready,
                                        closing,
                                        exact_close,
                                        wrong_identity,
                                        adopted_wrong_destination: false,
                                        wrong_owner: false,
                                        crashed: false,
                                        recovered: false,
                                        missing: false,
                                        lost_ready_destination: false,
                                    },
                                )
                            })
                        })
                    })
                })
            })
            .collect()
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.crashed {
            actions.push(RecoveryAction::Crash);
        }
        if s.crashed && !s.recovered {
            actions.push(RecoveryAction::Recover);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        use crate::state::MovePhase::*;
        let mut n = s.clone();
        match action {
            RecoveryAction::Crash => n.crashed = true,
            RecoveryAction::Recover => {
                let mut op = operation("original");
                op.in_place = false;
                op.phase = [
                    Capturing,
                    Transferring,
                    Restoring,
                    DestinationStarting,
                    DestinationOwns,
                    SourceRetired,
                    QueueAdmitted,
                    DispatchReleased,
                    Completed,
                    Failed,
                    Cancelled,
                ][s.phase as usize];
                op.queue_admission_started =
                    matches!(op.phase, DestinationOwns | SourceRetired | QueueAdmitted);
                let state = if s.ready {
                    SessionState::Running
                } else if s.closing {
                    SessionState::Closing
                } else {
                    SessionState::Stopped
                };
                let mut session = retained_source();
                session.state = state;
                if s.wrong_identity == 1 {
                    session.last_profile = "different-profile".into();
                } else if s.wrong_identity == 2 {
                    session.target_template_id = "different-target".into();
                }
                let plan = recover(RecoveryImage {
                    operation: Some(&op),
                    session: Some(RecoverySession::Record(&session)),
                    exact_close_intent: Some(s.exact_close),
                });
                let expected_owner = if s.exact_close {
                    Some(MoveRecoveryOwner::Close)
                } else if s.closing {
                    Some(MoveRecoveryOwner::Move)
                } else {
                    None
                };
                n.wrong_owner = plan.owner != Some(expected_owner);
                let continuation = if self.mutant && op.phase == Transferring {
                    RecoveryContinuation::ExplicitRetry
                } else if self.drop_destination_starting
                    && op.phase == DestinationStarting
                    && plan.continuation == Some(RecoveryContinuation::AdoptReadyDestination)
                {
                    RecoveryContinuation::RollBackDestination
                } else if self.ignore_identity
                    && plan.continuation == Some(RecoveryContinuation::ReadyDestinationMismatch)
                {
                    RecoveryContinuation::AdoptReadyDestination
                } else {
                    plan.continuation.expect("operation and session supplied")
                };
                n.adopted_wrong_destination = s.wrong_identity != 0
                    && continuation == RecoveryContinuation::AdoptReadyDestination;
                n.missing = matches!(op.phase, Capturing | Transferring)
                    && continuation == RecoveryContinuation::ExplicitRetry;
                n.lost_ready_destination = s.ready
                    && s.wrong_identity == 0
                    && matches!(op.phase, Restoring | DestinationStarting)
                    && continuation != RecoveryContinuation::AdoptReadyDestination;
                n.recovered = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![
            Property::always(
                "recovery_owner_matches_durable_image",
                |_, s: &RecoveryState| !s.wrong_owner,
            ),
            Property::always("every_phase_has_continuation", |_, s: &RecoveryState| {
                !s.missing
            }),
            Property::always("ready_destination_adopted", |_, s: &RecoveryState| {
                !s.lost_ready_destination
            }),
            Property::always("wrong_destination_not_adopted", |_, s: &RecoveryState| {
                !s.adopted_wrong_destination
            }),
        ];
        properties.push(Property::always(
            "terminal_is_settled",
            |model, s: &RecoveryState| !crate::model_check::is_terminal(model, s) || s.recovered,
        ));
        properties
    }
}
#[test]
fn cross_target_recovery_phases_model() {
    let model = RecoveryModel {
        mutant: false,
        ignore_identity: false,
        drop_destination_starting: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn missing_recovery_continuation_mutant() {
    let checker = RecoveryModel {
        mutant: true,
        ignore_identity: false,
        drop_destination_starting: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("every_phase_has_continuation")
    );
}

#[test]
fn wrong_ready_destination_adopted_mutant() {
    let checker = RecoveryModel {
        mutant: false,
        ignore_identity: true,
        drop_destination_starting: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("wrong_destination_not_adopted")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct HoldState {
    crashed: bool,
    recreated: bool,
    recovered: bool,
    foreign_released: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum HoldAction {
    Crash,
    Recreate,
    Recover,
}
struct HoldModel {
    mutant: bool,
}
impl Model for HoldModel {
    type State = HoldState;
    type Action = HoldAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![HoldState {
            crashed: false,
            recreated: false,
            recovered: false,
            foreign_released: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.crashed {
            actions.push(HoldAction::Crash);
        }
        if s.crashed && !s.recreated && !s.recovered {
            actions.push(HoldAction::Recreate);
        }
        if s.crashed && !s.recovered {
            actions.push(HoldAction::Recover);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            HoldAction::Crash => n.crashed = true,
            HoldAction::Recreate => n.recreated = true,
            HoldAction::Recover => {
                let owner = if s.recreated { "successor" } else { "original" };
                let hold = crate::relay::InPlaceMoveHold {
                    operation_id: owner.into(),
                    captured_pending_command_ids: vec![],
                    harness_restarted: false,
                    reload_phase: None,
                };
                let live_store = if s.recreated { "new" } else { "old" };
                let decision = hold_release_store(
                    if self.mutant { owner } else { "original" },
                    "old",
                    Some(live_store),
                    Some(&hold),
                );
                n.foreign_released =
                    s.recreated && matches!(decision, HoldReleaseStore::Store(Some(_)));
                n.recovered = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![Property::always(
            "foreign_hold_not_released",
            |_, s: &HoldState| !s.foreign_released,
        )];
        properties.push(Property::always(
            "terminal_is_settled",
            |model, s: &HoldState| !crate::model_check::is_terminal(model, s) || s.recovered,
        ));
        properties
    }
}
#[test]
fn recreated_store_hold_ownership_model() {
    let model = HoldModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn recreated_store_foreign_hold_mutant() {
    let checker = HoldModel { mutant: true }.checker().spawn_bfs().join();
    println!(
        "{:?}",
        checker.assert_any_discovery("foreign_hold_not_released")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct ConsentState {
    cancelled: bool,
    close_id: u8,
    row_replaced: bool,
    crashed: bool,
    decided: bool,
    wrong_owner: bool,
    missed_close: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum ConsentAction {
    Cancel,
    RequestClose,
    StaleClose,
    ReplaceRow,
    Crash,
    Recover,
}
struct ConsentModel {
    mutant: bool,
}
impl Model for ConsentModel {
    type State = ConsentState;
    type Action = ConsentAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![ConsentState {
            cancelled: false,
            close_id: 0,
            row_replaced: false,
            crashed: false,
            decided: false,
            wrong_owner: false,
            missed_close: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.cancelled && !s.decided {
            actions.push(ConsentAction::Cancel);
        }
        if s.close_id == 0 && !s.decided {
            actions.push(ConsentAction::RequestClose);
            actions.push(ConsentAction::StaleClose);
        }
        if !s.row_replaced && !s.decided {
            actions.push(ConsentAction::ReplaceRow);
        }
        if !s.crashed {
            actions.push(ConsentAction::Crash);
        }
        if s.crashed && !s.decided {
            actions.push(ConsentAction::Recover);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            ConsentAction::Cancel => n.cancelled = true,
            ConsentAction::RequestClose => n.close_id = 1,
            ConsentAction::StaleClose => n.close_id = 2,
            ConsentAction::ReplaceRow => n.row_replaced = true,
            ConsentAction::Crash => n.crashed = true,
            ConsentAction::Recover => {
                let close_id = match s.close_id {
                    1 => Some("original"),
                    2 => Some("prior"),
                    _ => None,
                };
                let row_id = if s.row_replaced {
                    "successor"
                } else {
                    "original"
                };
                let exact = exact_move_close_intent("original", row_id, close_id);
                let expected_exact = !s.row_replaced && close_id == Some("original");
                let owner = move_recovery_owner(
                    Some(SessionState::Closing),
                    exact || (self.mutant && s.cancelled),
                );
                n.wrong_owner = owner == Some(MoveRecoveryOwner::Close) && !expected_exact;
                n.missed_close = owner != Some(MoveRecoveryOwner::Close) && expected_exact;
                n.decided = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![Property::always(
            "cancel_is_not_close_authority",
            |_, s: &ConsentState| !s.wrong_owner,
        )];
        properties.push(Property::always(
            "matching_close_keeps_authority",
            |_, s: &ConsentState| !s.missed_close,
        ));
        properties.push(Property::always(
            "terminal_is_settled",
            |model, s: &ConsentState| !crate::model_check::is_terminal(model, s) || s.decided,
        ));
        properties
    }
}
#[test]
fn cancellation_does_not_grant_close_authority_model() {
    let model = ConsentModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn cancellation_used_as_close_authority_mutant() {
    let checker = ConsentModel { mutant: true }.checker().spawn_bfs().join();
    println!(
        "{:?}",
        checker.assert_any_discovery("cancel_is_not_close_authority")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct SupersedeState {
    booting: bool,
    ready: bool,
    close_requested: bool,
    closed_source_while_destination_live: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum SupersedeAction {
    StartDestination,
    Ready,
    Close,
}
struct SupersedeModel {
    mutant: bool,
}
impl Model for SupersedeModel {
    type State = SupersedeState;
    type Action = SupersedeAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![SupersedeState {
            booting: false,
            ready: false,
            close_requested: false,
            closed_source_while_destination_live: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.booting && !s.close_requested {
            actions.push(SupersedeAction::StartDestination);
        }
        if s.booting && !s.ready && !s.close_requested {
            actions.push(SupersedeAction::Ready);
        }
        if !s.close_requested {
            actions.push(SupersedeAction::Close);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            SupersedeAction::StartDestination => n.booting = true,
            SupersedeAction::Ready => n.ready = true,
            SupersedeAction::Close => {
                let mut current = retained_source();
                let destination = crate::state::TargetLocator::LocalBare {
                    worker_root: "/destination".into(),
                };
                if s.booting {
                    current.target = Some(Box::new(destination.clone()));
                }
                if s.ready {
                    current.state = SessionState::Running;
                }
                let op = operation("original");
                let boot = (s.booting && !self.mutant).then_some(&destination);
                let blocked = destination_blocks_superseding_close(&current, &op, boot);
                n.closed_source_while_destination_live = s.booting && !blocked;
                n.close_requested = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "booting_destination_not_superseded",
                |_, s: &SupersedeState| !s.closed_source_while_destination_live,
            ),
            Property::always("terminal_is_settled", |model, s: &SupersedeState| {
                !crate::model_check::is_terminal(model, s) || s.close_requested
            }),
        ]
    }
}
#[test]
fn suspend_does_not_supersede_booting_destination_model() {
    let model = SupersedeModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn suspend_supersedes_booting_destination_mutant() {
    let checker = SupersedeModel { mutant: true }.checker().spawn_bfs().join();
    println!(
        "{:?}",
        checker.assert_any_discovery("booting_destination_not_superseded")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct FailedHoldState {
    restart: bool,
    repaired: bool,
    hold_present: bool,
    restart_bypassed_owner: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum FailedHoldAction {
    Restart,
    Repair,
}
struct FailedHoldModel {
    mutant: bool,
}
impl Model for FailedHoldModel {
    type State = FailedHoldState;
    type Action = FailedHoldAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![FailedHoldState {
            restart: false,
            repaired: false,
            hold_present: true,
            restart_bypassed_owner: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.restart {
            actions.push(FailedHoldAction::Restart);
        }
        if !s.repaired {
            actions.push(FailedHoldAction::Repair);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            FailedHoldAction::Restart => {
                if !s.repaired {
                    n.restart_bypassed_owner = admit(AdmissionInput {
                        request: LifecycleRequest::Restart,
                        identical: false,
                        person: true,
                        first: true,
                        active_automatic: false,
                        active_committed: true,
                    }) != ContendedAdmission::Wait;
                }
                n.restart = true;
            }
            FailedHoldAction::Repair => {
                let mut op = operation("original");
                op.phase = crate::state::MovePhase::Failed;
                op.in_place_state = crate::state::InPlaceMoveState::Unfenced;
                let hold = crate::relay::InPlaceMoveHold {
                    operation_id: "original".into(),
                    captured_pending_command_ids: vec![],
                    harness_restarted: true,
                    reload_phase: Some(crate::relay::InPlaceReloadPhase::FailedAfterCommit {
                        message: "failed".into(),
                    }),
                };
                let decision = if self.mutant {
                    OrphanedInPlaceMoveHoldAction::KeepUnsettled {
                        operation_id: "original".into(),
                    }
                } else {
                    classify_orphaned_in_place_move_hold(&hold, Some(&op))
                };
                n.hold_present = !matches!(decision, OrphanedInPlaceMoveHoldAction::Release { .. });
                n.repaired = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "restart_waits_for_failed_move_owner",
                |_, s: &FailedHoldState| !s.restart_bypassed_owner,
            ),
            Property::always("failed_reload_hold_settles", |_, s: &FailedHoldState| {
                !s.repaired || !s.hold_present
            }),
            Property::always("terminal_is_settled", |model, s: &FailedHoldState| {
                !crate::model_check::is_terminal(model, s)
                    || (s.restart && s.repaired && !s.hold_present)
            }),
        ]
    }
}
#[test]
fn failed_reload_hold_repair_and_restart_model() {
    let model = FailedHoldModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn failed_reload_hold_outlives_settlement_mutant() {
    let checker = FailedHoldModel { mutant: true }
        .checker()
        .spawn_bfs()
        .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("failed_reload_hold_settles")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct LookupState {
    failed: bool,
    settled: bool,
    dropped_owner: bool,
    stop_waited: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum LookupAction {
    LookupFails,
    Recover,
}
struct LookupModel {
    mutant: bool,
}
impl Model for LookupModel {
    type State = LookupState;
    type Action = LookupAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![LookupState {
            failed: false,
            settled: false,
            dropped_owner: false,
            stop_waited: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.failed {
            actions.push(LookupAction::LookupFails);
        }
        if s.failed && !s.settled {
            actions.push(LookupAction::Recover);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            LookupAction::LookupFails => n.failed = true,
            LookupAction::Recover => {
                let recovery = accepted_stop_failure_recovery(!self.mutant, true, false);
                n.dropped_owner = recovery.is_none();
                n.stop_waited = recovery == Some(true);
                n.settled = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("accepted_stop_retains_owner", |_, s: &LookupState| {
                !s.settled || (!s.dropped_owner && s.stop_waited)
            }),
            Property::always("terminal_is_settled", |model, s: &LookupState| {
                !crate::model_check::is_terminal(model, s) || s.settled
            }),
        ]
    }
}
#[test]
fn accepted_stop_survives_lookup_failure_model() {
    let model = LookupModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn accepted_stop_owner_dropped_on_lookup_failure_mutant() {
    let checker = LookupModel { mutant: true }.checker().spawn_bfs().join();
    println!(
        "{:?}",
        checker.assert_any_discovery("accepted_stop_retains_owner")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct ChildAdmissionState {
    cancelled: bool,
    settled: bool,
    admission_open: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum ChildAdmissionAction {
    Cancel,
    Settle,
}
struct ChildAdmissionModel {
    mutant: bool,
}
impl Model for ChildAdmissionModel {
    type State = ChildAdmissionState;
    type Action = ChildAdmissionAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![ChildAdmissionState {
            cancelled: false,
            settled: false,
            admission_open: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.cancelled {
            actions.push(ChildAdmissionAction::Cancel);
        }
        if s.cancelled && !s.settled {
            actions.push(ChildAdmissionAction::Settle);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            ChildAdmissionAction::Cancel => n.cancelled = true,
            ChildAdmissionAction::Settle => {
                let mut session = retained_source();
                session.state = SessionState::Running;
                session.target = Some(Box::new(crate::state::TargetLocator::LocalBare {
                    worker_root: "/source".into(),
                }));
                let reopen = unfenced_cancel_reopen_state(!self.mutant, Some(&session));
                if reopen.is_some() {
                    n.admission_open = true;
                }
                n.settled = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "settled_cancel_reopens_child_admission",
                |_, s: &ChildAdmissionState| !s.settled || s.admission_open,
            ),
            Property::always("terminal_is_settled", |model, s: &ChildAdmissionState| {
                !crate::model_check::is_terminal(model, s) || s.settled
            }),
        ]
    }
}
#[test]
fn unfenced_cancel_reopens_child_admission_model() {
    let model = ChildAdmissionModel { mutant: false };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn unfenced_cancel_leaves_child_admission_closed_mutant() {
    let checker = ChildAdmissionModel { mutant: true }
        .checker()
        .spawn_bfs()
        .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("settled_cancel_reopens_child_admission")
    );
}

// Child handback can win before preflight or after preflight but before the
// continuation reaches the worker. Both decisions are production-called.
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct HandbackState {
    handed_back: bool,
    checked: bool,
    admitted: bool,
    submitted: bool,
    settled: bool,
    stale_preflight: bool,
    lost_handback: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum HandbackAction {
    Handback,
    Check,
    Submit,
}
#[derive(Clone, Copy)]
enum HandbackMutant {
    None,
    IgnorePreflight,
    RejectSettlement,
}
struct HandbackModel {
    mutant: HandbackMutant,
}
impl Model for HandbackModel {
    type State = HandbackState;
    type Action = HandbackAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![HandbackState {
            handed_back: false,
            checked: false,
            admitted: false,
            submitted: false,
            settled: false,
            stale_preflight: false,
            lost_handback: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.handed_back && !s.settled {
            actions.push(HandbackAction::Handback);
        }
        if !s.checked {
            actions.push(HandbackAction::Check);
        }
        if s.admitted && !s.submitted {
            actions.push(HandbackAction::Submit);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            HandbackAction::Handback => n.handed_back = true,
            HandbackAction::Check => {
                let mut operational =
                    crate::relay::RelaySnapshot::new("s".into()).operational_state();
                operational.continuation.user_command_id = Some("request".into());
                operational.continuation.completed_command_id = Some("request".into());
                let mut assessment = crate::assessment::TurnAssessment::pending(
                    "request".into(),
                    17,
                    1,
                    crate::activity::verdict::CompletionEvidence::bounded("QuotaLimit", None),
                );
                assessment.status = crate::assessment::Status::Deferred;
                assessment.action = Some(crate::assessment::Action::RecoverQuota);
                operational.assessment = Some(std::sync::Arc::new(assessment));
                if s.handed_back && !matches!(self.mutant, HandbackMutant::IgnorePreflight) {
                    operational
                        .recorded_handbacks
                        .push(crate::subagent::SubagentHandback {
                            command_id: "request".into(),
                            message: "done".into(),
                            recorded_at_ms: 2,
                        });
                }
                n.admitted = quota_recovery_is_current(&operational);
                n.stale_preflight = s.handed_back && n.admitted;
                n.checked = true;
                n.settled = !n.admitted;
            }
            HandbackAction::Submit => {
                n.submitted = true;
                if s.handed_back {
                    let child = !matches!(self.mutant, HandbackMutant::RejectSettlement);
                    let settled = child_handback_superseded_continuation(
                        child,
                        Some(crate::relay::RelayErrorCode::InvalidRequest),
                    );
                    n.lost_handback = !settled;
                    n.settled = settled;
                } else {
                    n.settled = true;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "handback_invalidates_quota_preflight",
                |_, s: &HandbackState| !s.stale_preflight,
            ),
            Property::always(
                "handback_can_supersede_child_continuation",
                |_, s: &HandbackState| !s.lost_handback,
            ),
            Property::always("terminal_is_settled", |model, s: &HandbackState| {
                !crate::model_check::is_terminal(model, s) || s.settled
            }),
        ]
    }
}
#[test]
fn child_handback_and_move_continuation_model() {
    let model = HandbackModel {
        mutant: HandbackMutant::None,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn child_handback_ignored_in_quota_preflight_mutant() {
    let checker = HandbackModel {
        mutant: HandbackMutant::IgnorePreflight,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("handback_invalidates_quota_preflight")
    );
}
#[test]
fn child_handback_rejection_fails_move_mutant() {
    let checker = HandbackModel {
        mutant: HandbackMutant::RejectSettlement,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("handback_can_supersede_child_continuation")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct GateState {
    move_started: bool,
    move_active: bool,
    repair_observed: bool,
    repair_has_gate: bool,
    repaired: bool,
    released_during_move: bool,
    gate_refused: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum GateAction {
    StartMove,
    FinishMove,
    ObserveRepair,
    ReleaseHold,
}
struct GateModel;
impl Model for GateModel {
    type State = GateState;
    type Action = GateAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![GateState {
            move_started: false,
            move_active: false,
            repair_observed: false,
            repair_has_gate: false,
            repaired: false,
            released_during_move: false,
            gate_refused: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.move_started && !s.repair_has_gate {
            actions.push(GateAction::StartMove);
        }
        if s.move_active {
            actions.push(GateAction::FinishMove);
        }
        if !s.repair_observed && !s.repaired && !s.move_active {
            actions.push(GateAction::ObserveRepair);
        }
        if s.repair_observed && !s.repaired {
            actions.push(GateAction::ReleaseHold);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            GateAction::StartMove => {
                n.move_started = true;
                n.move_active = true;
            }
            GateAction::FinishMove => n.move_active = false,
            GateAction::ObserveRepair => {
                let decision = hold_repair_admission(false, false);
                n.repair_has_gate = decision == HoldRepairAdmission::AcquireObservation;
                n.gate_refused = !n.repair_has_gate;
                let mut op = operation("original");
                op.phase = crate::state::MovePhase::Failed;
                op.in_place_state = crate::state::InPlaceMoveState::Unfenced;
                let hold = crate::relay::InPlaceMoveHold {
                    operation_id: "original".into(),
                    captured_pending_command_ids: vec![],
                    harness_restarted: false,
                    reload_phase: None,
                };
                let classification = classify_orphaned_in_place_move_hold(&hold, Some(&op));
                n.repair_observed = matches!(
                    classification,
                    OrphanedInPlaceMoveHoldAction::Release { .. }
                );
                if !n.repair_observed {
                    n.repaired = true;
                    n.repair_has_gate = false;
                }
            }
            GateAction::ReleaseHold => {
                n.released_during_move = s.move_active;
                n.repaired = true;
                n.repair_has_gate = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("eligible_repair_acquires_gate", |_, s: &GateState| {
                !s.gate_refused
            }),
            Property::always(
                "hold_repair_respects_lifecycle_owner",
                |_, s: &GateState| !s.released_during_move,
            ),
            Property::always("terminal_is_settled", |model, s: &GateState| {
                !crate::model_check::is_terminal(model, s)
                    || (s.repaired && s.move_started && !s.move_active)
            }),
        ]
    }
}
#[test]
fn hold_repair_is_serialized_with_move_model() {
    let model = GateModel;
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

// Composition of cross-target phase changes, startup routing, and a competing
// lifecycle. It permits one crash, one target partition, one worker death,
// and one competing lifecycle request. The cut is an abstract effect.
// Worker hold/reload faults also have a separate in-place composition.
/// The session row is durable and changes only on explicit store writes.
#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
enum StoredSession {
    SourceRunning,
    Stopped,
    DestinationRunning,
    MismatchedRunning,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct CompositeState {
    stage: u8, // capture, transfer, restore, ready, owns, retired, admitted, done, cancelled, retry
    source_running: bool,
    session: StoredSession,
    rollback_pending: bool,
    death_seen: bool,
    quota_child: bool,
    handback_recorded: bool,
    handback_lost: bool,
    source_reachable: bool,
    source_partition_seen: bool,
    destination_reachable: bool,
    destination_partition_seen: bool,
    destination_running: bool,
    destination_owned: bool,
    destination_owner_recorded: bool,
    wrong_ready_identity: bool,
    recovered_starting_before_ready: bool,
    preempted_committed: bool,
    missed_uncommitted_preemption: bool,
    queue_started: bool,
    queue_finished: bool,
    queue_store_mask: u8,
    queue_ack_lost: bool,
    destination_store_recreated: bool,
    destination_store: u8,
    target_retry_seen: bool,
    queue_retry_seen: bool,
    changed_destination: bool,
    changed_queue: bool,
    cancel_requested: bool,
    restarted_without_teardown: bool,
    lifecycle_waiting: Option<LifecycleRequest>,
    lifecycle_running: bool,
    lifecycle_done: bool,
    lifecycle_seen: bool,
    draining: bool,
    drain_seen: bool,
    recovering: bool,
    crashed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum CompositeAction {
    SourceDies,
    DestinationDies,
    SourceUnreachable,
    SourceReachable,
    DestinationUnreachable,
    DestinationReachable,
    CutSource,
    RecordSourceStopped,
    Capture,
    CaptureFails,
    Transfer,
    StartDestination,
    Ready,
    RecordDestinationReady,
    Commit,
    Retire,
    Queue,
    QueueAckLost,
    RecreateDestinationStore,
    RetryDifferentTarget,
    RetryDifferentQueue,
    Complete,
    Cancel,
    CleanupOk,
    CleanupUncertain,
    CleanupUncertainDestination,
    CleanupUncertainError,
    CleanupDestinationRecord,
    CleanupErrorRecord,
    Suspend,
    Restart,
    Destroy,
    ChildHandback,
    RetainCancelledDestination,
    Drain,
    StartLifecycle,
    FinishLifecycle,
    Crash,
    WrongReadyIdentity,
    Recover,
}
struct CompositeModel {
    omit_queue_lock: bool,
    unlock_destination: bool,
    ignore_queue_refusal: bool,
    allow_pending_lifecycle: bool,
    teardown_mutant: u8,
    cancel_committed_preemption: bool,
    adopt_unrecorded_destination: bool,
    split_ownership_commit: bool,
}
impl CompositeModel {
    fn stage(phase: crate::state::MovePhase) -> u8 {
        use crate::state::MovePhase;
        match phase {
            MovePhase::Capturing => 0,
            MovePhase::Transferring => 1,
            MovePhase::Restoring => 2,
            MovePhase::DestinationStarting => 3,
            MovePhase::DestinationOwns => 4,
            MovePhase::SourceRetired => 5,
            MovePhase::QueueAdmitted => 6,
            MovePhase::Completed => 7,
            MovePhase::Cancelled => 8,
            MovePhase::Failed => 9,
            _ => 10,
        }
    }

    fn operation(s: &CompositeState) -> crate::state::MoveOperation {
        use crate::state::{MovePhase, ResumeQueueDisposition};
        let mut op = operation("original");
        op.in_place = false;
        op.phase = match s.stage {
            0 => MovePhase::Capturing,
            1 => MovePhase::Transferring,
            2 => MovePhase::Restoring,
            3 => MovePhase::DestinationStarting,
            4 => MovePhase::DestinationOwns,
            5 => MovePhase::SourceRetired,
            6 => MovePhase::QueueAdmitted,
            7 => MovePhase::Completed,
            8 => MovePhase::Cancelled,
            _ => MovePhase::Failed,
        };
        op.queue = ResumeQueueDisposition::Start;
        op.quota_stop_reason = s.quota_child.then(|| "quota".into());
        op.queue_admission_started = s.queue_started;
        op.cancellation_requested = s.cancel_requested;
        op
    }
}
impl Model for CompositeModel {
    type State = CompositeState;
    type Action = CompositeAction;
    fn init_states(&self) -> Vec<Self::State> {
        [false, true]
            .into_iter()
            .map(|quota_child| CompositeState {
                stage: 0,
                source_running: true,
                session: StoredSession::SourceRunning,
                rollback_pending: false,
                death_seen: false,
                quota_child,
                handback_recorded: false,
                handback_lost: false,
                source_reachable: true,
                source_partition_seen: false,
                destination_reachable: true,
                destination_partition_seen: false,
                destination_running: false,
                destination_owned: false,
                destination_owner_recorded: false,
                wrong_ready_identity: false,
                recovered_starting_before_ready: false,
                preempted_committed: false,
                missed_uncommitted_preemption: false,
                queue_started: false,
                queue_finished: false,
                queue_store_mask: 0,
                queue_ack_lost: false,
                destination_store_recreated: false,
                destination_store: 1,
                target_retry_seen: false,
                queue_retry_seen: false,
                changed_destination: false,
                changed_queue: false,
                cancel_requested: false,
                restarted_without_teardown: false,
                lifecycle_waiting: None,
                lifecycle_running: false,
                lifecycle_done: false,
                lifecycle_seen: false,
                draining: false,
                drain_seen: false,
                recovering: false,
                crashed: false,
            })
            .collect()
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.source_reachable {
            actions.push(CompositeAction::SourceReachable);
        }
        if !s.destination_reachable {
            actions.push(CompositeAction::DestinationReachable);
        }
        if s.recovering {
            if s.stage == 3
                && s.session == StoredSession::DestinationRunning
                && !s.wrong_ready_identity
            {
                actions.push(CompositeAction::WrongReadyIdentity);
            }
            if s.source_reachable && s.destination_reachable {
                actions.push(CompositeAction::Recover);
            }
            return;
        }
        if !s.death_seen && s.source_running {
            actions.push(CompositeAction::SourceDies);
        }
        if !s.death_seen && s.destination_running && s.stage < 7 {
            actions.push(CompositeAction::DestinationDies);
        }
        if !s.source_partition_seen && !s.destination_partition_seen && s.stage < 3 {
            actions.push(CompositeAction::SourceUnreachable);
        }
        if !s.destination_partition_seen && !s.source_partition_seen && (1..7).contains(&s.stage) {
            actions.push(CompositeAction::DestinationUnreachable);
        }
        if !s.crashed && s.stage < 7 {
            actions.push(CompositeAction::Crash);
        }
        if !s.drain_seen && s.stage < 7 {
            actions.push(CompositeAction::Drain);
        }
        if !s.lifecycle_seen && s.stage < 7 {
            actions.push(CompositeAction::Suspend);
            actions.push(CompositeAction::Restart);
            actions.push(CompositeAction::Destroy);
            actions.push(CompositeAction::ChildHandback);
        }
        if !s.cancel_requested && s.stage < 7 {
            actions.push(CompositeAction::Cancel);
        }
        if s.queue_started && !s.target_retry_seen && (s.stage <= 6 || s.stage == 9) {
            actions.push(CompositeAction::RetryDifferentTarget);
        }
        if s.queue_started && !s.queue_retry_seen && (s.stage <= 6 || s.stage == 9) {
            actions.push(CompositeAction::RetryDifferentQueue);
        }
        if s.lifecycle_waiting.is_some() && !s.lifecycle_done && s.stage >= 7 {
            if s.lifecycle_running {
                actions.push(CompositeAction::FinishLifecycle);
            } else {
                actions.push(CompositeAction::StartLifecycle);
            }
        }
        if (s.cancel_requested || s.rollback_pending) && s.stage < 4 {
            if s.source_reachable && s.destination_reachable {
                actions.push(CompositeAction::CleanupOk);
                actions.push(CompositeAction::CleanupDestinationRecord);
                actions.push(CompositeAction::CleanupErrorRecord);
                actions.push(CompositeAction::CleanupUncertain);
                actions.push(CompositeAction::CleanupUncertainDestination);
                actions.push(CompositeAction::CleanupUncertainError);
            }
            return;
        }
        if s.cancel_requested && (4..7).contains(&s.stage) {
            actions.push(CompositeAction::RetainCancelledDestination);
            if s.stage == 6 {
                actions.push(CompositeAction::Complete);
            }
            return;
        }
        match s.stage {
            0 if s.source_reachable && s.source_running => {
                actions.push(CompositeAction::CutSource);
                actions.push(CompositeAction::CaptureFails);
            }
            0 if s.source_reachable && s.session == StoredSession::SourceRunning => {
                actions.push(CompositeAction::RecordSourceStopped);
            }
            0 if s.source_reachable => {
                actions.push(CompositeAction::Capture);
                actions.push(CompositeAction::CaptureFails);
            }
            1 if s.source_reachable && s.destination_reachable => {
                actions.push(CompositeAction::Transfer)
            }
            2 if s.destination_reachable => actions.push(CompositeAction::StartDestination),
            3 if s.destination_reachable && !s.destination_running => {
                actions.push(CompositeAction::Ready)
            }
            3 if s.destination_reachable && s.session == StoredSession::Stopped => {
                actions.push(CompositeAction::RecordDestinationReady)
            }
            3 if s.destination_reachable => actions.push(CompositeAction::Commit),
            4 if s.source_reachable => actions.push(CompositeAction::Retire),
            5 if s.destination_reachable => {
                actions.push(CompositeAction::Queue);
                if !s.queue_ack_lost {
                    actions.push(CompositeAction::QueueAckLost);
                } else if !s.destination_store_recreated {
                    actions.push(CompositeAction::RecreateDestinationStore);
                }
            }
            6 => actions.push(CompositeAction::Complete),
            _ => {}
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        let mut op = Self::operation(s);
        match action {
            CompositeAction::SourceDies => {
                n.source_running = false;
                n.death_seen = true;
                step(&mut op, Event::Failed { cancelled: false });
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::DestinationDies => {
                n.destination_running = false;
                n.death_seen = true;
                step(&mut op, Event::Failed { cancelled: false });
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::SourceUnreachable => {
                n.source_reachable = false;
                n.source_partition_seen = true;
            }
            CompositeAction::SourceReachable => n.source_reachable = true,
            CompositeAction::DestinationUnreachable => {
                n.destination_reachable = false;
                n.destination_partition_seen = true;
            }
            CompositeAction::DestinationReachable => n.destination_reachable = true,
            CompositeAction::CutSource => n.source_running = false,
            CompositeAction::RecordSourceStopped => n.session = StoredSession::Stopped,
            CompositeAction::Capture => {
                step(&mut op, Event::CapturePublished);
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::CaptureFails => {
                step(&mut op, Event::Failed { cancelled: false });
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::Transfer => {
                step(&mut op, Event::RestoreStarted);
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::StartDestination => {
                step(&mut op, Event::DestinationStarting);
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::Ready => n.destination_running = true,
            CompositeAction::RecordDestinationReady => {
                n.session = StoredSession::DestinationRunning
            }
            CompositeAction::Commit => {
                step(&mut op, Event::DestinationReady);
                n.queue_started = op.queue_admission_started && !self.omit_queue_lock;
                n.destination_owned = op.phase.destination_owns();
                n.destination_owner_recorded = !self.split_ownership_commit;
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::Retire => {
                step(&mut op, Event::SourceRetired);
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::Queue => {
                let observed = if s.destination_store_recreated {
                    "second"
                } else {
                    "first"
                };
                if destination_store_decision(Some("first"), Some(observed))
                    == DestinationStoreDecision::Changed
                {
                    n.stage = 9; // explicit retry after relay-store replacement
                    return Some(n);
                }
                if op.quota_stop_reason.is_some() && s.handback_recorded {
                    n.handback_lost = !child_handback_superseded_continuation(
                        true,
                        Some(crate::relay::RelayErrorCode::InvalidRequest),
                    );
                }
                let (queue, _) = retry_queue(None, Some(&op));
                n.changed_queue |= queue != op.queue;
                n.queue_finished = true;
                n.queue_store_mask |= 1 << (s.destination_store - 1);
                step(&mut op, Event::QueueAdmitted);
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::QueueAckLost => {
                if op.quota_stop_reason.is_some() && s.handback_recorded {
                    n.handback_lost = !child_handback_superseded_continuation(
                        true,
                        Some(crate::relay::RelayErrorCode::InvalidRequest),
                    );
                }
                n.queue_store_mask |= 1 << (s.destination_store - 1);
                n.queue_ack_lost = true;
            }
            CompositeAction::RecreateDestinationStore => n.destination_store_recreated = true,
            CompositeAction::RetryDifferentTarget => {
                let mut requested = op.selection.clone();
                requested.target_template_id = Some("other".into());
                let accepted = if self.unlock_destination {
                    matches_move_retry_selection(&op, &op.selection)
                } else {
                    matches_move_retry_selection(&op, &requested)
                };
                n.target_retry_seen = true;
                if accepted {
                    n.destination_store = 2;
                    n.changed_destination = true;
                }
            }
            CompositeAction::RetryDifferentQueue => {
                let requested = crate::state::ResumeQueueDisposition::Discard;
                let refusal = validate_retry(&op, false, requested);
                n.queue_retry_seen = true;
                if refusal.is_none() || self.ignore_queue_refusal {
                    let previous = op.queue;
                    step(&mut op, Event::Retry { queue: requested });
                    n.changed_queue |= op.queue != previous;
                }
            }
            CompositeAction::Complete => {
                step(&mut op, Event::Completed);
                n.stage = Self::stage(op.phase);
            }
            CompositeAction::Cancel => {
                let phase = serde_json::to_value(op.phase).unwrap();
                if cancellation_is_recordable(phase.as_str().unwrap(), false, false) {
                    step(&mut op, Event::CancellationRequested);
                    n.cancel_requested = op.cancellation_requested;
                }
            }
            CompositeAction::CleanupOk
            | CompositeAction::CleanupUncertain
            | CompositeAction::CleanupUncertainDestination
            | CompositeAction::CleanupUncertainError
            | CompositeAction::CleanupDestinationRecord
            | CompositeAction::CleanupErrorRecord => {
                let cleanup_succeeded = matches!(
                    action,
                    CompositeAction::CleanupOk
                        | CompositeAction::CleanupDestinationRecord
                        | CompositeAction::CleanupErrorRecord
                );
                let source_record = retained_source();
                let mut current_record = retained_source();
                if matches!(
                    action,
                    CompositeAction::CleanupDestinationRecord
                        | CompositeAction::CleanupUncertainDestination
                ) {
                    current_record.target =
                        Some(Box::new(crate::state::TargetLocator::LocalBare {
                            worker_root: "/destination".into(),
                        }));
                } else if matches!(
                    action,
                    CompositeAction::CleanupErrorRecord | CompositeAction::CleanupUncertainError
                ) {
                    current_record.state = SessionState::Error;
                }
                if action == CompositeAction::CleanupOk
                    || action == CompositeAction::CleanupErrorRecord
                {
                    n.destination_running = false;
                }
                let observed = destination_teardown_confirmed(
                    cleanup_succeeded,
                    Some(&current_record),
                    &source_record,
                );
                let mut mutant_record = current_record.clone();
                if self.teardown_mutant == 2 {
                    mutant_record.target = source_record.target.clone();
                }
                if self.teardown_mutant == 3 {
                    mutant_record.state = SessionState::Stopped;
                }
                let decision = if self.teardown_mutant == 0 {
                    observed
                } else {
                    destination_teardown_confirmed(
                        cleanup_succeeded || self.teardown_mutant == 1,
                        Some(&mutant_record),
                        &source_record,
                    )
                };
                if decision {
                    n.source_running = true;
                }
                let actually_torn_down = cleanup_succeeded
                    && current_record.state != SessionState::Error
                    && current_record.target == source_record.target
                    && !n.destination_running;
                n.restarted_without_teardown =
                    !s.source_running && n.source_running && !actually_torn_down;
                n.rollback_pending = false;
                if observed {
                    step(
                        &mut op,
                        Event::Failed {
                            cancelled: s.cancel_requested,
                        },
                    );
                    n.stage = Self::stage(op.phase);
                } else {
                    n.stage = 9;
                }
            }
            CompositeAction::Suspend
            | CompositeAction::Restart
            | CompositeAction::Destroy
            | CompositeAction::ChildHandback => {
                n.lifecycle_seen = true;
                if action == CompositeAction::ChildHandback {
                    n.handback_recorded = true;
                }
                if !s.draining {
                    let request = match action {
                        CompositeAction::Suspend => LifecycleRequest::Suspend,
                        CompositeAction::Restart => LifecycleRequest::Restart,
                        CompositeAction::Destroy => LifecycleRequest::ForceDestroy,
                        CompositeAction::ChildHandback => LifecycleRequest::ChildHandback,
                        _ => unreachable!(),
                    };
                    let admission = admit(AdmissionInput {
                        request,
                        identical: false,
                        person: request != LifecycleRequest::ChildHandback,
                        first: true,
                        active_automatic: false,
                        active_committed: s.destination_owned,
                    });
                    n.lifecycle_waiting = matches!(
                        admission,
                        ContendedAdmission::Wait
                            | ContendedAdmission::Preempt
                            | ContendedAdmission::CancelAutomaticAndWait
                    )
                    .then_some(request);
                    n.lifecycle_done = admission == ContendedAdmission::Refuse;
                    if admission == ContendedAdmission::Preempt {
                        let cancel = preemption_cancels_owner(
                            false,
                            false,
                            s.destination_owned && !self.cancel_committed_preemption,
                        );
                        n.missed_uncommitted_preemption = !s.destination_owned && !cancel;
                        if cancel {
                            n.cancel_requested = true;
                            n.preempted_committed = s.destination_owned;
                        }
                    }
                }
            }
            CompositeAction::RetainCancelledDestination => {
                assert!(!destination_queue_may_continue(&op));
                step(&mut op, Event::Failed { cancelled: true });
                n.stage = 9;
            }
            CompositeAction::Drain => {
                n.draining = true;
                n.drain_seen = true;
            }
            CompositeAction::StartLifecycle => {
                let request = s.lifecycle_waiting.expect("waiting lifecycle request");
                if s.queue_started
                    && !s.queue_finished
                    && !lifecycle_allowed_with_pending_move_queue(request)
                    && !self.allow_pending_lifecycle
                {
                    n.lifecycle_done = true;
                } else {
                    n.lifecycle_running = true;
                }
            }
            CompositeAction::FinishLifecycle => {
                n.lifecycle_running = false;
                n.lifecycle_done = true;
            }
            CompositeAction::Crash => {
                n.crashed = true;
                n.recovering = true;
            }
            CompositeAction::WrongReadyIdentity => {
                n.wrong_ready_identity = true;
                n.session = StoredSession::MismatchedRunning;
            }
            CompositeAction::Recover => {
                let mut session = retained_source();
                session.state = match s.session {
                    StoredSession::SourceRunning
                    | StoredSession::DestinationRunning
                    | StoredSession::MismatchedRunning => SessionState::Running,
                    StoredSession::Stopped => SessionState::Stopped,
                };
                if s.wrong_ready_identity {
                    session.last_profile = "different-profile".into();
                }
                let plan = recover(RecoveryImage {
                    operation: Some(&op),
                    session: Some(RecoverySession::Record(&session)),
                    exact_close_intent: None,
                });
                if s.destination_owned {
                    assert_eq!(plan.entry, Some(RecoveryEntry::DestinationOwned));
                }
                if s.stage == 3
                    && matches!(
                        s.session,
                        StoredSession::DestinationRunning | StoredSession::MismatchedRunning
                    )
                {
                    if s.wrong_ready_identity {
                        assert_eq!(
                            plan.continuation,
                            Some(RecoveryContinuation::ReadyDestinationMismatch)
                        );
                        n.stage = 9;
                    } else {
                        assert_eq!(
                            plan.continuation,
                            Some(RecoveryContinuation::AdoptReadyDestination)
                        );
                        step(&mut op, Event::DestinationReady);
                        n.queue_started = op.queue_admission_started;
                        n.destination_owned = op.phase.destination_owns();
                        n.destination_owner_recorded = !self.split_ownership_commit;
                        n.stage = if destination_queue_may_continue(&op) {
                            Self::stage(op.phase)
                        } else {
                            9
                        };
                    }
                } else if matches!(s.stage, 2 | 3) {
                    assert_eq!(
                        plan.continuation,
                        Some(RecoveryContinuation::RollBackDestination)
                    );
                    n.recovered_starting_before_ready = s.stage == 3 && !s.destination_running;
                    if self.adopt_unrecorded_destination && s.destination_running {
                        step(&mut op, Event::DestinationReady);
                        n.destination_owned = true;
                        n.destination_owner_recorded = true;
                        n.queue_started = op.queue_admission_started;
                        n.stage = Self::stage(op.phase);
                    } else {
                        n.rollback_pending = true;
                    }
                }
                n.recovering = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "operation_and_session_have_one_owner",
                |_, s: &CompositeState| !s.destination_owned || s.destination_owner_recorded,
            ),
            Property::sometimes(
                "unrecorded_live_destination_waits_for_teardown",
                |_, s: &CompositeState| {
                    s.rollback_pending
                        && s.destination_running
                        && s.session == StoredSession::Stopped
                },
            ),
            Property::always(
                "ownership_has_durable_destination",
                |_, s: &CompositeState| {
                    !s.destination_owned || s.session == StoredSession::DestinationRunning
                },
            ),
            Property::sometimes(
                "recovered_starting_before_ready",
                |_, s: &CompositeState| s.recovered_starting_before_ready,
            ),
            Property::always(
                "destroy_never_cancels_committed_move",
                |_, s: &CompositeState| !s.preempted_committed,
            ),
            Property::always(
                "destroy_cancels_uncommitted_move",
                |_, s: &CompositeState| !s.missed_uncommitted_preemption,
            ),
            Property::always("child_handback_is_preserved", |_, s: &CompositeState| {
                !s.handback_lost
            }),
            Property::always("lifecycle_owner_is_exclusive", |_, s: &CompositeState| {
                !s.lifecycle_running || s.stage >= 7
            }),
            Property::always(
                "pending_queue_blocks_disallowed_lifecycle",
                |_, s: &CompositeState| {
                    !s.lifecycle_running
                        || !s.queue_started
                        || s.queue_finished
                        || s.lifecycle_waiting
                            .is_some_and(lifecycle_allowed_with_pending_move_queue)
                },
            ),
            Property::always("one_harness", |_, s: &CompositeState| {
                !(s.source_running && s.destination_running)
            }),
            Property::always("post_commit_source_stopped", |_, s: &CompositeState| {
                !s.destination_owned || !s.source_running
            }),
            Property::always("safe_rollback", |_, s: &CompositeState| {
                !s.restarted_without_teardown
            }),
            Property::always("locked_destination_unchanged", |_, s: &CompositeState| {
                !s.changed_destination
            }),
            Property::always("queue_stays_on_one_store", |_, s: &CompositeState| {
                s.queue_store_mask.count_ones() <= 1
            }),
            Property::always("completed_queue_has_one_store", |_, s: &CompositeState| {
                s.stage != 7 || s.queue_store_mask.count_ones() == 1
            }),
            Property::always("locked_queue_unchanged", |_, s: &CompositeState| {
                !s.changed_queue
            }),
            Property::always("terminal_is_settled", |model, s: &CompositeState| {
                !crate::model_check::is_terminal(model, s)
                    || (matches!(s.stage, 7..=9)
                        && (s.lifecycle_waiting.is_none() || s.lifecycle_done))
            }),
        ]
    }
}
#[test]
fn cross_target_recovery_and_lifecycle_composition() {
    let model = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

#[test]
fn composed_missing_queue_lock_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: true,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("locked_queue_unchanged")
    );
}

#[test]
fn composed_destination_changed_after_queue_start_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: true,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("locked_destination_unchanged")
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("queue_stays_on_one_store")
    );
}

// In-place reload with a worker-owned hold, a controller fence, a changed
// relay store after worker recreation, and lost hold/release replies.
#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
enum InPlaceIdentity {
    Source,
    Destination,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct InPlaceState {
    stage: u8, // unfenced, held, committed, handoff, releasing, completed, retry
    queue_started: bool,
    hold: bool,
    worker_alive: bool,
    worker_death_seen: bool,
    reachable: bool,
    partition_seen: bool,
    worker_reloaded: bool,
    worker_failed: bool,
    durable_identity: InPlaceIdentity,
    worker_identity: InPlaceIdentity,
    failed_reload_accepted: bool,
    new_store: bool,
    fence_new: bool,
    hold_ack_lost: bool,
    release_ack_lost: bool,
    recovering: bool,
    crashed: bool,
    cancelled: bool,
    child_admission_closed: bool,
    closing: bool,
    crashed_in_closing_gap: bool,
    changed_store_reconciled: bool,
    restart_waiting: bool,
    restart_seen: bool,
    restart_done: bool,
    settled_with_own_hold: bool,
    lost_committed_outcome: bool,
    release_reversed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum InPlaceAction {
    WorkerDies,
    RestartSameStore,
    RestartRecreatedStore,
    Unreachable,
    Reachable,
    Acquire,
    AcquireAckLost,
    ReconcileHoldAck,
    RecordHold,
    ReloadWorker,
    ReloadWorkerFailed,
    RecordReload,
    ReleaseFailedHold,
    ReleaseFailedHoldAckLost,
    Handoff,
    BeginRelease,
    Release,
    ReleaseAckLost,
    Crash,
    RecreateStore,
    Recover,
    EnterClosing,
    CancelUnfenced,
    SettleUnfenced,
    FinishClosingDisposition,
    Cancel,
    Restart,
    FinishRestart,
}
struct InPlaceModel {
    promote_failed_reload: bool,
    skip_reconciliation_reopen: bool,
    lose_recreated_destination: bool,
    omit_closing_disposition: bool,
    split_closing_transaction: bool,
    cancel_overrides_release: bool,
    operation_id: &'static str,
}
impl InPlaceModel {
    fn operation(&self, s: &InPlaceState) -> crate::state::MoveOperation {
        use crate::state::{InPlaceMoveState, MovePhase};
        let mut op = operation(self.operation_id);
        op.in_place = true;
        op.in_place_state = InPlaceMoveState::Unfenced;
        if (1..=4).contains(&s.stage) {
            op.in_place_state
                .fence_dispatch(if s.fence_new { "new" } else { "old" }.into());
        }
        if (2..=4).contains(&s.stage) {
            step(&mut op, Event::ReloadCommitted);
        }
        if (3..=4).contains(&s.stage) {
            step(&mut op, Event::HandoffInstalled);
        }
        op.phase = if s.stage == 4 {
            MovePhase::DispatchReleased
        } else if s.stage == 5 {
            MovePhase::Completed
        } else if s.stage == 8 {
            MovePhase::Failed
        } else {
            MovePhase::Capturing
        };
        op.queue_admission_started = s.queue_started;
        op.cancellation_requested = s.cancelled;
        op
    }
    fn hold(&self, s: &InPlaceState) -> Option<crate::relay::InPlaceMoveHold> {
        s.hold.then(|| crate::relay::InPlaceMoveHold {
            operation_id: self.operation_id.into(),
            captured_pending_command_ids: vec!["queued".into()],
            harness_restarted: s.worker_reloaded,
            reload_phase: if s.worker_failed {
                Some(crate::relay::InPlaceReloadPhase::FailedAfterCommit {
                    message: "failed".into(),
                })
            } else {
                s.worker_reloaded
                    .then_some(crate::relay::InPlaceReloadPhase::Started)
            },
        })
    }
}
impl Model for InPlaceModel {
    type State = InPlaceState;
    type Action = InPlaceAction;
    fn init_states(&self) -> Vec<Self::State> {
        vec![InPlaceState {
            stage: 0,
            queue_started: false,
            hold: false,
            worker_alive: true,
            worker_death_seen: false,
            reachable: true,
            partition_seen: false,
            worker_reloaded: false,
            worker_failed: false,
            durable_identity: InPlaceIdentity::Source,
            worker_identity: InPlaceIdentity::Source,
            failed_reload_accepted: false,
            new_store: false,
            fence_new: false,
            hold_ack_lost: false,
            release_ack_lost: false,
            recovering: false,
            crashed: false,
            cancelled: false,
            child_admission_closed: false,
            closing: false,
            crashed_in_closing_gap: false,
            changed_store_reconciled: false,
            restart_waiting: false,
            restart_seen: false,
            restart_done: false,
            settled_with_own_hold: false,
            lost_committed_outcome: false,
            release_reversed: false,
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if s.stage == 0 && !s.hold && s.closing && !s.cancelled {
            actions.push(InPlaceAction::CancelUnfenced);
            return;
        }
        if s.stage == 0 && !s.hold && s.closing && s.cancelled {
            actions.push(InPlaceAction::SettleUnfenced);
            return;
        }
        if s.stage == 6 && s.closing && self.split_closing_transaction && !s.crashed {
            actions.push(InPlaceAction::Crash);
            actions.push(InPlaceAction::FinishClosingDisposition);
        }
        if !s.worker_alive {
            actions.push(InPlaceAction::RestartSameStore);
            if !s.new_store {
                actions.push(InPlaceAction::RestartRecreatedStore);
            }
            return;
        }
        if !s.reachable {
            actions.push(InPlaceAction::Reachable);
        }
        if s.recovering {
            if s.reachable {
                actions.push(InPlaceAction::Recover);
            }
            if !s.new_store {
                actions.push(InPlaceAction::RecreateStore);
            }
            return;
        }
        if !s.worker_death_seen && s.stage < 5 {
            actions.push(InPlaceAction::WorkerDies);
        }
        if !s.partition_seen && s.stage < 5 {
            actions.push(InPlaceAction::Unreachable);
        }
        if !s.crashed && (s.stage < 5 || s.stage == 8) {
            actions.push(InPlaceAction::Crash);
        }
        if !s.restart_seen && s.stage < 5 {
            actions.push(InPlaceAction::Restart);
        }
        if s.stage == 4 && !s.cancelled {
            actions.push(InPlaceAction::Cancel);
        }
        if s.restart_waiting && !s.restart_done && matches!(s.stage, 5 | 6) {
            actions.push(InPlaceAction::FinishRestart);
        }
        if !s.reachable {
            return;
        }
        match s.stage {
            0 if !s.hold => {
                if !s.closing && !s.cancelled {
                    actions.push(InPlaceAction::EnterClosing);
                }
                actions.push(InPlaceAction::Acquire);
                actions.push(InPlaceAction::AcquireAckLost);
            }
            0 if s.hold_ack_lost => actions.push(InPlaceAction::ReconcileHoldAck),
            0 => actions.push(InPlaceAction::RecordHold),
            1 if !s.worker_reloaded && !s.worker_failed => {
                actions.push(InPlaceAction::ReloadWorker);
                actions.push(InPlaceAction::ReloadWorkerFailed);
            }
            1 => actions.push(InPlaceAction::RecordReload),
            2 => actions.push(InPlaceAction::Handoff),
            3 => actions.push(InPlaceAction::BeginRelease),
            4 => {
                actions.push(InPlaceAction::Release);
                if !s.release_ack_lost && s.hold {
                    actions.push(InPlaceAction::ReleaseAckLost);
                }
            }
            8 => {
                actions.push(InPlaceAction::ReleaseFailedHold);
                if !s.release_ack_lost && s.hold {
                    actions.push(InPlaceAction::ReleaseFailedHoldAckLost);
                }
            }
            _ => {}
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        let mut op = self.operation(s);
        match action {
            InPlaceAction::WorkerDies => {
                n.worker_alive = false;
                n.worker_death_seen = true;
                n.recovering = true;
            }
            InPlaceAction::RestartSameStore => n.worker_alive = true,
            InPlaceAction::RestartRecreatedStore => {
                n.worker_alive = true;
                n.new_store = true;
                n.hold = false;
                n.hold_ack_lost = false;
                n.worker_reloaded = false;
                n.worker_failed = false;
                n.worker_identity = InPlaceIdentity::Source;
            }
            InPlaceAction::Unreachable => {
                n.reachable = false;
                n.partition_seen = true;
            }
            InPlaceAction::Reachable => n.reachable = true,
            InPlaceAction::Acquire | InPlaceAction::AcquireAckLost => {
                n.hold = true;
                n.child_admission_closed = true;
                n.hold_ack_lost = action == InPlaceAction::AcquireAckLost;
            }
            InPlaceAction::ReconcileHoldAck => {
                assert_eq!(
                    classify_orphaned_in_place_move_hold(&self.hold(s).unwrap(), Some(&op)),
                    OrphanedInPlaceMoveHoldAction::OwnedByActiveMove
                );
                n.hold_ack_lost = false;
            }
            InPlaceAction::RecordHold => {
                step(
                    &mut op,
                    Event::FenceEstablished {
                        store_id: if s.new_store { "new" } else { "old" },
                    },
                );
                n.fence_new = s.new_store;
                n.stage = u8::from(op.in_place_state.is_fenced());
            }
            InPlaceAction::ReloadWorker => {
                n.worker_reloaded = true;
                n.worker_identity = InPlaceIdentity::Destination;
            }
            InPlaceAction::ReloadWorkerFailed => {
                n.worker_failed = true;
                n.worker_identity = InPlaceIdentity::Destination;
            }
            InPlaceAction::RecordReload => {
                let hold = self.hold(s);
                let observed = reload_reconciliation(&op, hold.as_ref());
                let observed = if self.promote_failed_reload
                    && matches!(observed, ReloadReconciliation::FailedAfterCommit(_))
                {
                    ReloadReconciliation::Started
                } else {
                    observed
                };
                match observed {
                    ReloadReconciliation::Started => {
                        n.failed_reload_accepted = s.worker_failed;
                        step(&mut op, Event::ReloadCommitted);
                        n.durable_identity = InPlaceIdentity::Destination;
                        n.stage = if op.in_place_state.destination_committed() {
                            2
                        } else {
                            7
                        };
                    }
                    ReloadReconciliation::FailedAfterCommit(_) => {
                        n.durable_identity = InPlaceIdentity::Destination;
                        step(&mut op, Event::ReloadFailedAfterCommit);
                        n.stage = if op.phase == crate::state::MovePhase::Failed
                            && !op.in_place_state.is_fenced()
                        {
                            8
                        } else {
                            7
                        };
                    }
                    _ => {
                        if reconciliation_reopens_child_admission(true, false)
                            && !self.skip_reconciliation_reopen
                        {
                            n.child_admission_closed = false;
                        }
                        n.stage = 6;
                    }
                }
            }
            InPlaceAction::ReleaseFailedHold | InPlaceAction::ReleaseFailedHoldAckLost => {
                if let Some(hold) = self.hold(s) {
                    assert!(matches!(
                        classify_orphaned_in_place_move_hold(&hold, Some(&op)),
                        OrphanedInPlaceMoveHoldAction::Release { .. }
                    ));
                    n.hold = false;
                }
                if action == InPlaceAction::ReleaseFailedHoldAckLost {
                    n.release_ack_lost = true;
                } else {
                    if reconciliation_reopens_child_admission(true, false)
                        && !self.skip_reconciliation_reopen
                    {
                        n.child_admission_closed = false;
                    }
                    n.stage = 6;
                }
            }
            InPlaceAction::Handoff => {
                step(&mut op, Event::HandoffInstalled);
                n.stage = if op.in_place_state.handoff_complete() {
                    3
                } else {
                    7
                };
            }
            InPlaceAction::BeginRelease => {
                step(&mut op, Event::DispatchReleaseStarted);
                n.queue_started = op.queue_admission_started;
                n.stage = if op.phase == crate::state::MovePhase::DispatchReleased {
                    4
                } else {
                    7
                };
            }
            InPlaceAction::Release | InPlaceAction::ReleaseAckLost => {
                let hold = self.hold(s);
                let store = if s.new_store { "new" } else { "old" };
                let release = dispatch_release_store(
                    op.in_place_state.expected_store_id(),
                    Some(store),
                    hold.as_ref(),
                    &op.operation_id,
                );
                if release.is_some() {
                    n.hold = false;
                }
                if action == InPlaceAction::ReleaseAckLost {
                    n.release_ack_lost = true;
                } else {
                    step(&mut op, Event::DispatchReleaseCompleted);
                    n.stage = if op.phase == crate::state::MovePhase::Completed
                        && op.queue_admission_finished
                        && op.in_place_state == crate::state::InPlaceMoveState::SettledOnDestination
                    {
                        5
                    } else {
                        7
                    };
                    n.child_admission_closed = false;
                    n.settled_with_own_hold = n.hold;
                }
            }
            InPlaceAction::Crash => {
                n.crashed_in_closing_gap = s.stage == 6 && s.closing;
                n.crashed = true;
                n.recovering = true;
            }
            InPlaceAction::RecreateStore => {
                n.new_store = true;
                n.hold = false;
                n.hold_ack_lost = false;
                n.worker_reloaded = false;
                n.worker_failed = false;
                n.worker_identity = InPlaceIdentity::Source;
            }
            InPlaceAction::Recover => {
                if s.new_store && !s.fence_new && (1..4).contains(&s.stage) {
                    let store = hold_release_store(
                        &op.operation_id,
                        op.in_place_state.expected_store_id().unwrap(),
                        Some("new"),
                        self.hold(s).as_ref(),
                    );
                    assert!(matches!(store, HoldReleaseStore::Store(_)));
                    let observed = reload_reconciliation(&op, self.hold(s).as_ref());
                    if s.durable_identity == InPlaceIdentity::Destination {
                        assert!(matches!(
                            observed,
                            ReloadReconciliation::Started | ReloadReconciliation::InspectLaunch
                        ));
                        if self.lose_recreated_destination {
                            n.durable_identity = InPlaceIdentity::Source;
                        }
                    }
                    if reconciliation_reopens_child_admission(true, false)
                        && !self.skip_reconciliation_reopen
                    {
                        n.child_admission_closed = false;
                    }
                    n.changed_store_reconciled = true;
                    n.stage = 6;
                } else if s.stage == 4 {
                    let recovery = recover(RecoveryImage {
                        operation: Some(&op),
                        session: Some(RecoverySession::State(SessionState::Running)),
                        exact_close_intent: None,
                    })
                    .in_place;
                    let recovery = if self.cancel_overrides_release && s.cancelled {
                        Some(InPlaceRecovery::ReconcileCancellation)
                    } else {
                        recovery
                    };
                    n.release_reversed = recovery != Some(InPlaceRecovery::ReleaseDispatch);
                } else if s.stage == 0 && s.hold {
                    assert_eq!(
                        classify_orphaned_in_place_move_hold(&self.hold(s).unwrap(), Some(&op)),
                        OrphanedInPlaceMoveHoldAction::OwnedByActiveMove
                    );
                }
                n.recovering = false;
            }
            InPlaceAction::EnterClosing => n.closing = true,
            InPlaceAction::CancelUnfenced => {
                step(&mut op, Event::CancellationRequested);
                n.cancelled = op.cancellation_requested;
            }
            InPlaceAction::SettleUnfenced => {
                let mut session = retained_source();
                session.state = SessionState::Closing;
                session.target = Some(Box::new(crate::state::TargetLocator::LocalBare {
                    worker_root: "/source".into(),
                }));
                if unfenced_cancel_reopen_state(true, Some(&session)).is_some()
                    && !self.skip_reconciliation_reopen
                {
                    n.child_admission_closed = false;
                }
                let mut outcome = op.clone();
                if self.omit_closing_disposition {
                    outcome.in_place = false;
                }
                let clear_closing =
                    outcome_fails_closing_source(&outcome, SessionState::Closing, true, false);
                step(&mut op, Event::UnfencedCancellationSettled);
                n.stage = if op.phase == crate::state::MovePhase::Cancelled {
                    6
                } else {
                    7
                };
                if clear_closing && !self.split_closing_transaction {
                    n.closing = false;
                }
            }
            InPlaceAction::FinishClosingDisposition => n.closing = false,
            InPlaceAction::Cancel => {
                let phase = serde_json::to_value(op.phase).unwrap();
                if cancellation_is_recordable(
                    phase.as_str().unwrap(),
                    true,
                    op.in_place_state.is_fenced(),
                ) {
                    step(&mut op, Event::CancellationRequested);
                    n.cancelled = op.cancellation_requested;
                }
            }
            InPlaceAction::Restart => {
                n.restart_seen = true;
                n.restart_waiting = admit(AdmissionInput {
                    request: LifecycleRequest::Restart,
                    identical: false,
                    person: true,
                    first: true,
                    active_automatic: false,
                    active_committed: true,
                }) == ContendedAdmission::Wait;
            }
            InPlaceAction::FinishRestart => n.restart_done = true,
        }
        n.lost_committed_outcome |= s.durable_identity == InPlaceIdentity::Destination
            && n.durable_identity != InPlaceIdentity::Destination;
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("settled_cancel_not_closing", |_, s: &InPlaceState| {
                !(s.stage == 6 && s.cancelled && s.closing)
            }),
            Property::always(
                "crash_never_observes_settled_cancel_closing",
                |_, s: &InPlaceState| !(s.crashed && s.stage == 6 && s.cancelled && s.closing),
            ),
            Property::always("dispatch_commit_finishes_forward", |_, s: &InPlaceState| {
                !s.release_reversed
            }),
            Property::always(
                "own_hold_not_left_after_completion",
                |_, s: &InPlaceState| !s.settled_with_own_hold,
            ),
            Property::always(
                "failed_reload_not_promoted_to_started",
                |_, s: &InPlaceState| !s.failed_reload_accepted,
            ),
            Property::always(
                "worker_reload_reports_destination_identity",
                |_, s: &InPlaceState| {
                    !(s.worker_reloaded || s.worker_failed)
                        || s.worker_identity == InPlaceIdentity::Destination
                },
            ),
            Property::always("committed_reload_not_reverted", |_, s: &InPlaceState| {
                !s.lost_committed_outcome
            }),
            Property::always("child_admission_not_left_closed", |_, s: &InPlaceState| {
                !matches!(s.stage, 5 | 6) || !s.child_admission_closed
            }),
            Property::always(
                "changed_store_reconciliation_reopens_admission",
                |_, s: &InPlaceState| !s.changed_store_reconciled || !s.child_admission_closed,
            ),
            Property::always(
                "recreated_store_child_admission_reopened",
                |_, s: &InPlaceState| !(s.new_store && s.stage == 6 && s.child_admission_closed),
            ),
            Property::always("terminal_is_settled", |model, s: &InPlaceState| {
                !crate::model_check::is_terminal(model, s)
                    || (matches!(s.stage, 5 | 6) && (!s.restart_waiting || s.restart_done))
            }),
        ]
    }
}
#[test]
fn in_place_hold_reload_and_restart_composition() {
    let model = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: false,
        lose_recreated_destination: false,
        omit_closing_disposition: false,
        split_closing_transaction: false,
        cancel_overrides_release: false,
        operation_id: "original",
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

#[test]
fn recreated_store_settlement_leaves_child_admission_closed_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: true,
        lose_recreated_destination: false,
        omit_closing_disposition: false,
        split_closing_transaction: false,
        cancel_overrides_release: false,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("child_admission_not_left_closed")
    );
}

#[test]
fn recreated_store_reconciliation_skips_reopen_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: true,
        lose_recreated_destination: false,
        omit_closing_disposition: false,
        split_closing_transaction: false,
        cancel_overrides_release: false,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("changed_store_reconciliation_reopens_admission")
    );
}

#[test]
fn recreated_store_loses_destination_identity_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: false,
        lose_recreated_destination: true,
        omit_closing_disposition: false,
        split_closing_transaction: false,
        cancel_overrides_release: false,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("committed_reload_not_reverted")
    );
}

#[test]
fn failed_reload_promoted_to_started_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: true,
        skip_reconciliation_reopen: false,
        lose_recreated_destination: false,
        omit_closing_disposition: false,
        split_closing_transaction: false,
        cancel_overrides_release: false,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("failed_reload_not_promoted_to_started")
    );
}

// Two accepted Moves on one session, sharing one crash budget. The successor
// is an in-place reload on the first Move's destination. It spends at most
// one partition or worker death; an old cancel may arrive after release.
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct SequenceState {
    cross: CompositeState,
    inplace: InPlaceState,
    accepted_json: String,
    unauthorized_capture: bool,
    successor_requested: bool,
    resource_fault_spent: bool,
    successor_started: bool,
    stale_cancel_seen: bool,
    stale_cancel_affected_successor: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum SequenceAction {
    Cross(CompositeAction),
    RequestSuccessor,
    StartSuccessor,
    InPlace(InPlaceAction),
    StaleCancel,
}
struct SequenceModel {
    ignore_cancel_identity: bool,
}
impl Model for SequenceModel {
    type State = SequenceState;
    type Action = SequenceAction;
    fn init_states(&self) -> Vec<Self::State> {
        CompositeModel {
            omit_queue_lock: false,
            unlock_destination: false,
            ignore_queue_refusal: false,
            allow_pending_lifecycle: false,
            teardown_mutant: 0,
            cancel_committed_preemption: false,
            adopt_unrecorded_destination: false,
            split_ownership_commit: false,
        }
        .init_states()
        .into_iter()
        .map(|cross| {
            let mut accepted = accepted_fixture(false, "original");
            if cross.quota_child {
                accepted.quota_stop_reason = Some("quota".into());
                accepted.quota_continuation = Some(crate::state::QuotaMoveContinuation::Prompt);
            }
            SequenceState {
                accepted_json: serde_json::to_string(&accepted).unwrap(),
                unauthorized_capture: false,
                cross,
                inplace: InPlaceModel {
                    promote_failed_reload: false,
                    skip_reconciliation_reopen: false,
                    lose_recreated_destination: false,
                    omit_closing_disposition: false,
                    split_closing_transaction: false,
                    cancel_overrides_release: false,
                    operation_id: "successor",
                }
                .init_states()
                .remove(0),
                successor_requested: false,
                resource_fault_spent: false,
                successor_started: false,
                stale_cancel_seen: false,
                stale_cancel_affected_successor: false,
            }
        })
        .collect()
    }

    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.successor_started {
            if !s.successor_requested && !s.cross.draining {
                actions.push(SequenceAction::RequestSuccessor);
            }
            if matches!(s.cross.stage, 7 | 8)
                && s.successor_requested
                && (s.cross.lifecycle_waiting.is_none() || s.cross.lifecycle_done)
            {
                actions.push(SequenceAction::StartSuccessor);
            }
            let mut candidates = Vec::new();
            CompositeModel {
                omit_queue_lock: false,
                unlock_destination: false,
                ignore_queue_refusal: false,
                allow_pending_lifecycle: false,
                teardown_mutant: 0,
                cancel_committed_preemption: false,
                adopt_unrecorded_destination: false,
                split_ownership_commit: false,
            }
            .actions(&s.cross, &mut candidates);
            for candidate in candidates {
                if candidate == CompositeAction::ChildHandback && !s.cross.quota_child {
                    continue;
                }
                // Explore lifecycle contention and resource/crash faults in
                // separate bounded runs; the standalone cross-target model
                // composes them without this sequence bound.
                if matches!(
                    candidate,
                    CompositeAction::Suspend
                        | CompositeAction::Restart
                        | CompositeAction::Destroy
                        | CompositeAction::ChildHandback
                ) && (s.resource_fault_spent || s.cross.crashed)
                {
                    continue;
                }
                if s.cross.lifecycle_seen
                    && matches!(
                        candidate,
                        CompositeAction::SourceDies
                            | CompositeAction::DestinationDies
                            | CompositeAction::SourceUnreachable
                            | CompositeAction::DestinationUnreachable
                            | CompositeAction::Crash
                    )
                {
                    continue;
                }
                if s.resource_fault_spent
                    && matches!(
                        candidate,
                        CompositeAction::SourceUnreachable
                            | CompositeAction::DestinationUnreachable
                            | CompositeAction::SourceDies
                            | CompositeAction::DestinationDies
                    )
                {
                    continue;
                }
                if matches!(
                    candidate,
                    CompositeAction::SourceDies
                        | CompositeAction::DestinationDies
                        | CompositeAction::SourceUnreachable
                        | CompositeAction::SourceReachable
                        | CompositeAction::DestinationUnreachable
                        | CompositeAction::DestinationReachable
                        | CompositeAction::CutSource
                        | CompositeAction::RecordSourceStopped
                        | CompositeAction::Capture
                        | CompositeAction::CaptureFails
                        | CompositeAction::Transfer
                        | CompositeAction::StartDestination
                        | CompositeAction::Ready
                        | CompositeAction::RecordDestinationReady
                        | CompositeAction::Commit
                        | CompositeAction::Retire
                        | CompositeAction::Queue
                        | CompositeAction::QueueAckLost
                        | CompositeAction::RecreateDestinationStore
                        | CompositeAction::ChildHandback
                        | CompositeAction::Suspend
                        | CompositeAction::Restart
                        | CompositeAction::Destroy
                        | CompositeAction::Cancel
                        | CompositeAction::CleanupOk
                        | CompositeAction::CleanupUncertain
                        | CompositeAction::CleanupUncertainDestination
                        | CompositeAction::CleanupUncertainError
                        | CompositeAction::CleanupDestinationRecord
                        | CompositeAction::CleanupErrorRecord
                        | CompositeAction::RetainCancelledDestination
                        | CompositeAction::Drain
                        | CompositeAction::StartLifecycle
                        | CompositeAction::FinishLifecycle
                        | CompositeAction::Complete
                        | CompositeAction::Crash
                        | CompositeAction::WrongReadyIdentity
                        | CompositeAction::Recover
                ) {
                    actions.push(SequenceAction::Cross(candidate));
                }
            }
        } else {
            let mut candidates = Vec::new();
            InPlaceModel {
                promote_failed_reload: false,
                skip_reconciliation_reopen: false,
                lose_recreated_destination: false,
                omit_closing_disposition: false,
                split_closing_transaction: false,
                cancel_overrides_release: false,
                operation_id: "successor",
            }
            .actions(&s.inplace, &mut candidates);
            for candidate in candidates {
                if s.cross.crashed && candidate == InPlaceAction::Crash {
                    continue;
                }
                if s.cross.lifecycle_seen
                    && matches!(
                        candidate,
                        InPlaceAction::Unreachable
                            | InPlaceAction::WorkerDies
                            | InPlaceAction::Crash
                    )
                {
                    continue;
                }
                if s.resource_fault_spent
                    && matches!(
                        candidate,
                        InPlaceAction::Unreachable | InPlaceAction::WorkerDies
                    )
                {
                    continue;
                }
                if matches!(
                    candidate,
                    InPlaceAction::WorkerDies
                        | InPlaceAction::RestartSameStore
                        | InPlaceAction::RestartRecreatedStore
                        | InPlaceAction::Restart
                        | InPlaceAction::FinishRestart
                        | InPlaceAction::Unreachable
                        | InPlaceAction::Reachable
                        | InPlaceAction::Acquire
                        | InPlaceAction::AcquireAckLost
                        | InPlaceAction::ReconcileHoldAck
                        | InPlaceAction::RecordHold
                        | InPlaceAction::ReloadWorker
                        | InPlaceAction::ReloadWorkerFailed
                        | InPlaceAction::RecordReload
                        | InPlaceAction::Handoff
                        | InPlaceAction::BeginRelease
                        | InPlaceAction::Release
                        | InPlaceAction::ReleaseAckLost
                        | InPlaceAction::ReleaseFailedHold
                        | InPlaceAction::ReleaseFailedHoldAckLost
                        | InPlaceAction::Crash
                        | InPlaceAction::RecreateStore
                        | InPlaceAction::Recover
                        | InPlaceAction::EnterClosing
                        | InPlaceAction::CancelUnfenced
                        | InPlaceAction::SettleUnfenced
                        | InPlaceAction::FinishClosingDisposition
                        | InPlaceAction::Cancel
                ) {
                    actions.push(SequenceAction::InPlace(candidate));
                }
            }
            if !s.stale_cancel_seen && s.inplace.stage == 4 {
                actions.push(SequenceAction::StaleCancel);
            }
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            SequenceAction::Cross(action) => {
                if action == CompositeAction::Capture {
                    let accepted: crate::state::MoveOperation =
                        serde_json::from_str(&s.accepted_json).unwrap();
                    let authorization = capture_authorization(&accepted, None);
                    n.unauthorized_capture = accepted.operation_id != "original"
                        || authorization.consent.discard_untracked
                            != crate::suspend_consent::UntrackedConsent::Any
                        || authorization.origins.get("repo")
                            != Some(&crate::relay::AcceptedOrigin::Url("origin-a".into()));
                }
                n.resource_fault_spent |= matches!(
                    action,
                    CompositeAction::SourceUnreachable
                        | CompositeAction::DestinationUnreachable
                        | CompositeAction::SourceDies
                        | CompositeAction::DestinationDies
                );
                n.cross = CompositeModel {
                    omit_queue_lock: false,
                    unlock_destination: false,
                    ignore_queue_refusal: false,
                    allow_pending_lifecycle: false,
                    teardown_mutant: 0,
                    cancel_committed_preemption: false,
                    adopt_unrecorded_destination: false,
                    split_ownership_commit: false,
                }
                .next_state(&s.cross, action)?
            }
            SequenceAction::RequestSuccessor => {
                if s.cross.stage < 7 {
                    assert_eq!(
                        admit(AdmissionInput {
                            request: LifecycleRequest::Move,
                            identical: false,
                            person: true,
                            first: true,
                            active_automatic: false,
                            active_committed: true
                        }),
                        ContendedAdmission::Wait
                    );
                }
                n.successor_requested = true;
            }
            SequenceAction::StartSuccessor => n.successor_started = true,
            SequenceAction::InPlace(action) => {
                n.resource_fault_spent |= matches!(
                    action,
                    InPlaceAction::Unreachable | InPlaceAction::WorkerDies
                );
                n.inplace = InPlaceModel {
                    promote_failed_reload: false,
                    skip_reconciliation_reopen: false,
                    lose_recreated_destination: false,
                    omit_closing_disposition: false,
                    split_closing_transaction: false,
                    cancel_overrides_release: false,
                    operation_id: "successor",
                }
                .next_state(&s.inplace, action)?
            }
            SequenceAction::StaleCancel => {
                let selected =
                    select_cancel_target(None, Some(Some("original")), Some("successor"));
                assert_eq!(selected, CancelTarget::Operation("original"));
                let op = InPlaceModel {
                    promote_failed_reload: false,
                    skip_reconciliation_reopen: false,
                    lose_recreated_destination: false,
                    omit_closing_disposition: false,
                    split_closing_transaction: false,
                    cancel_overrides_release: false,
                    operation_id: "successor",
                }
                .operation(&s.inplace);
                let target = if self.ignore_cancel_identity {
                    None
                } else {
                    Some("original")
                };
                n.stale_cancel_affected_successor = matches!(
                    cancel_recovery(target, &op),
                    CancelRecovery::CompleteDispatchRelease | CancelRecovery::SettleWorkerReload
                );
                n.stale_cancel_seen = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "operation_and_session_have_one_owner",
                |_, s: &SequenceState| {
                    !s.cross.destination_owned || s.cross.destination_owner_recorded
                },
            ),
            Property::always(
                "ownership_has_durable_destination",
                |_, s: &SequenceState| {
                    !s.cross.destination_owned
                        || s.cross.session == StoredSession::DestinationRunning
                },
            ),
            Property::always(
                "capture_has_exact_accepted_consent",
                |_, s: &SequenceState| !s.unauthorized_capture,
            ),
            Property::always(
                "pending_queue_blocks_disallowed_lifecycle",
                |_, s: &SequenceState| {
                    !s.cross.lifecycle_running
                        || !s.cross.queue_started
                        || s.cross.queue_finished
                        || s.cross
                            .lifecycle_waiting
                            .is_some_and(lifecycle_allowed_with_pending_move_queue)
                },
            ),
            Property::always(
                "destroy_never_cancels_committed_move",
                |_, s: &SequenceState| !s.cross.preempted_committed,
            ),
            Property::always(
                "destroy_cancels_uncommitted_move",
                |_, s: &SequenceState| !s.cross.missed_uncommitted_preemption,
            ),
            Property::always("one_lifecycle_owner", |_, s: &SequenceState| {
                !s.cross.lifecycle_running || (!s.successor_started && s.cross.stage >= 7)
            }),
            Property::always(
                "successor_waits_for_previous_owner",
                |_, s: &SequenceState| !s.successor_started || matches!(s.cross.stage, 7 | 8),
            ),
            Property::always(
                "stale_cancel_does_not_affect_successor",
                |_, s: &SequenceState| !s.stale_cancel_affected_successor,
            ),
            Property::always("cross_target_one_side", |_, s: &SequenceState| {
                !(s.cross.source_running && s.cross.destination_running)
            }),
            Property::always("post_commit_source_stopped", |_, s: &SequenceState| {
                !s.cross.destination_owned || !s.cross.source_running
            }),
            Property::always("rollback_waits_for_teardown", |_, s: &SequenceState| {
                !s.cross.restarted_without_teardown
            }),
            Property::always(
                "locked_destination_and_queue_unchanged",
                |_, s: &SequenceState| !s.cross.changed_destination && !s.cross.changed_queue,
            ),
            Property::always("failed_reload_outcome_preserved", |_, s: &SequenceState| {
                !s.inplace.failed_reload_accepted && !s.inplace.lost_committed_outcome
            }),
            Property::always("completed_child_admission_open", |_, s: &SequenceState| {
                !matches!(s.inplace.stage, 5 | 6) || !s.inplace.child_admission_closed
            }),
            Property::always("child_handback_preserved", |_, s: &SequenceState| {
                !s.cross.handback_lost
            }),
            Property::always("cross_target_queue_one_store", |_, s: &SequenceState| {
                s.cross.queue_store_mask.count_ones() <= 1
                    && (s.cross.stage != 7 || s.cross.queue_store_mask.count_ones() == 1)
            }),
            Property::always("successor_hold_released", |_, s: &SequenceState| {
                !s.inplace.settled_with_own_hold
            }),
            Property::always("terminal_is_settled", |model, s: &SequenceState| {
                !crate::model_check::is_terminal(model, s)
                    || (s.successor_started
                        && matches!(s.inplace.stage, 5 | 6)
                        && (!s.inplace.restart_waiting || s.inplace.restart_done))
                    || (!s.successor_started
                        && (s.cross.lifecycle_waiting.is_none() || s.cross.lifecycle_done)
                        && (s.cross.stage == 9
                            || (matches!(s.cross.stage, 7 | 8)
                                && s.cross.draining
                                && !s.successor_requested)))
            }),
        ]
    }
}
#[test]
fn cross_target_move_then_in_place_successor_model() {
    let model = SequenceModel {
        ignore_cancel_identity: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn mismatched_cancel_identity_mutant() {
    let checker = SequenceModel {
        ignore_cancel_identity: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("stale_cancel_does_not_affect_successor")
    );
}

#[test]
fn composed_explicit_queue_change_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: true,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("locked_queue_unchanged")
    );
}

fn accepted_fixture(no_origin: bool, operation_id: &str) -> crate::state::MoveOperation {
    let mut preparation: crate::state::MovePreparation = serde_json::from_str(r#"{"selection":{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null},"source_profile_id":"p","source_target_template_id":"t","cross_harness":false,"active":false,"queued_commands":[],"fingerprint":"f","operation_id":"original"}"#).unwrap();
    preparation.operation_id = operation_id.into();
    preparation.selection.consent.discard_untracked = crate::suspend_consent::UntrackedConsent::Any;
    let mut preflight: crate::suspend_consent::SuspendPreflight =
        serde_json::from_str(r#"{"session_id":"s"}"#).unwrap();
    let origin = if no_origin {
        crate::relay::AcceptedOrigin::NoOrigin
    } else {
        crate::relay::AcceptedOrigin::Url("origin-a".into())
    };
    preflight.accepted_origins.insert("repo".into(), origin);
    preparation.suspend_preflight = Some(Box::new(preflight));
    let source = retained_source();
    let mut op = accept(Acceptance {
        source: &source,
        preparation: &preparation,
        operation_id,
        fingerprint: "f".into(),
        queue: crate::state::ResumeQueueDisposition::Start,
        timestamp: "now".into(),
        carried_keys: vec![],
    });
    step(
        &mut op,
        Event::Accepted {
            preparation: &preparation,
            acknowledge_interruption: true,
        },
    );
    op
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct AcceptanceState {
    accepted_json: Option<String>,
    no_origin: bool,
    observed_json: Option<String>,
    memory_json: Option<String>,
    crash_spent: bool,
    captured: bool,
    wrong_authorization: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum AcceptanceAction {
    Accept,
    ChangeSource,
    Crash,
    Reload,
    Capture,
}
struct AcceptanceModel {
    mutant: bool,
    drop_no_origin: bool,
}
impl Model for AcceptanceModel {
    type State = AcceptanceState;
    type Action = AcceptanceAction;
    fn init_states(&self) -> Vec<Self::State> {
        [false, true]
            .into_iter()
            .map(|no_origin| AcceptanceState {
                accepted_json: None,
                no_origin,
                observed_json: None,
                memory_json: None,
                crash_spent: false,
                captured: false,
                wrong_authorization: false,
            })
            .collect()
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if s.accepted_json.is_none() {
            actions.push(AcceptanceAction::Accept);
        }
        if s.accepted_json.is_some() && s.observed_json == s.accepted_json && !s.captured {
            actions.push(AcceptanceAction::ChangeSource);
        }
        if s.memory_json.is_some() && !s.crash_spent && !s.captured {
            actions.push(AcceptanceAction::Crash);
        }
        if s.accepted_json.is_some() && s.memory_json.is_none() {
            actions.push(AcceptanceAction::Reload);
        }
        if s.memory_json.is_some() && !s.captured {
            actions.push(AcceptanceAction::Capture);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            AcceptanceAction::Accept => {
                let mut op = accepted_fixture(s.no_origin, "original");
                if self.drop_no_origin && s.no_origin {
                    op.accepted_origins.remove("repo");
                }
                let json = serde_json::to_string(&op).unwrap();
                n.accepted_json = Some(json.clone());
                n.observed_json = Some(json.clone());
                n.memory_json = Some(json);
            }
            AcceptanceAction::ChangeSource => {
                let mut observed: crate::state::MoveOperation =
                    serde_json::from_str(s.observed_json.as_ref().unwrap()).unwrap();
                observed.selection.consent.discard_untracked =
                    crate::suspend_consent::UntrackedConsent::None;
                observed.accepted_origins.insert(
                    "repo".into(),
                    crate::relay::AcceptedOrigin::Url("origin-b".into()),
                );
                n.observed_json = Some(serde_json::to_string(&observed).unwrap());
            }
            AcceptanceAction::Crash => {
                n.crash_spent = true;
                n.memory_json = None;
            }
            AcceptanceAction::Reload => n.memory_json = s.accepted_json.clone(),
            AcceptanceAction::Capture => {
                let memory: crate::state::MoveOperation =
                    serde_json::from_str(s.memory_json.as_ref().unwrap()).unwrap();
                let observed: crate::state::MoveOperation =
                    serde_json::from_str(s.observed_json.as_ref().unwrap()).unwrap();
                let observed = capture_authorization(&observed, None);
                let actual = if self.mutant {
                    observed
                } else {
                    capture_authorization(&memory, Some(observed))
                };
                let expected_consent = crate::suspend_consent::SuspendConsent {
                    discard_untracked: crate::suspend_consent::UntrackedConsent::Any,
                    ..Default::default()
                };
                let expected_origin = if s.no_origin {
                    crate::relay::AcceptedOrigin::NoOrigin
                } else {
                    crate::relay::AcceptedOrigin::Url("origin-a".into())
                };
                n.wrong_authorization = actual.consent != &expected_consent
                    || actual.origins.len() != 1
                    || actual.origins.get("repo") != Some(&expected_origin);
                n.captured = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "capture_uses_accepted_operation_consent_and_origin",
                |_, s: &AcceptanceState| !s.wrong_authorization,
            ),
            Property::always(
                "capture_after_crash_uses_accepted_authorization",
                |_, s: &AcceptanceState| !s.crash_spent || !s.wrong_authorization,
            ),
            Property::always("terminal_is_settled", |model, s: &AcceptanceState| {
                !crate::model_check::is_terminal(model, s) || s.captured
            }),
        ]
    }
}
#[test]
fn accepted_move_consent_and_origin_survive_source_change_and_crash() {
    let model = AcceptanceModel {
        mutant: false,
        drop_no_origin: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn accepted_origin_changed_mutant() {
    let checker = AcceptanceModel {
        mutant: true,
        drop_no_origin: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("capture_uses_accepted_operation_consent_and_origin")
    );
}

#[test]
fn accepted_no_origin_lost_mutant() {
    let checker = AcceptanceModel {
        mutant: false,
        drop_no_origin: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("capture_uses_accepted_operation_consent_and_origin")
    );
}

#[test]
fn observed_authorization_after_crash_mutant() {
    let checker = AcceptanceModel {
        mutant: true,
        drop_no_origin: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("capture_after_crash_uses_accepted_authorization")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct QueueStoreState {
    pinned: bool,
    admitted: u8,
    ack_lost: bool,
    recreated: bool,
    settled: bool,
    refused: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum QueueStoreAction {
    Pin,
    Submit,
    SubmitAckLost,
    Recreate,
    Retry,
}
struct QueueStoreModel {
    allow_changed_store: bool,
}
impl Model for QueueStoreModel {
    type State = QueueStoreState;
    type Action = QueueStoreAction;

    fn init_states(&self) -> Vec<Self::State> {
        vec![QueueStoreState {
            pinned: false,
            admitted: 0,
            ack_lost: false,
            recreated: false,
            settled: false,
            refused: false,
        }]
    }

    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if s.settled {
            return;
        }
        if !s.pinned {
            actions.push(QueueStoreAction::Pin);
        } else if s.admitted == 0 {
            actions.push(QueueStoreAction::Submit);
            actions.push(QueueStoreAction::SubmitAckLost);
        } else if s.ack_lost {
            if !s.recreated {
                actions.push(QueueStoreAction::Recreate);
            }
            actions.push(QueueStoreAction::Retry);
        }
    }

    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        let mut op = operation("original");
        op.destination_store_id = s.pinned.then(|| "first".to_owned());
        match action {
            QueueStoreAction::Pin => {
                assert_eq!(
                    destination_store_decision(None, Some("first")),
                    DestinationStoreDecision::Pin
                );
                step(&mut op, Event::DestinationStorePinned { store_id: "first" });
                n.pinned = op.destination_store_id.as_deref() == Some("first");
            }
            QueueStoreAction::Submit | QueueStoreAction::SubmitAckLost => {
                n.admitted |= 1;
                n.ack_lost = action == QueueStoreAction::SubmitAckLost;
                n.settled = !n.ack_lost;
            }
            QueueStoreAction::Recreate => n.recreated = true,
            QueueStoreAction::Retry => {
                let observed = if s.recreated { "second" } else { "first" };
                let mut decision =
                    destination_store_decision(op.destination_store_id.as_deref(), Some(observed));
                if self.allow_changed_store && decision == DestinationStoreDecision::Changed {
                    decision = DestinationStoreDecision::AlreadyPinned;
                }
                if decision == DestinationStoreDecision::AlreadyPinned {
                    n.admitted |= if s.recreated { 2 } else { 1 };
                    step(&mut op, Event::QueueAdmissionFinished);
                    n.settled = op.queue_admission_finished;
                } else {
                    n.refused = true;
                    n.settled = true; // explicit retry after operator repair
                }
            }
        }
        Some(n)
    }

    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "queue_admitted_to_at_most_one_store",
                |_, s: &QueueStoreState| s.admitted.count_ones() <= 1,
            ),
            Property::always(
                "same_store_retry_is_not_refused",
                |_, s: &QueueStoreState| !s.refused || s.recreated,
            ),
            Property::always(
                "successful_queue_has_one_store",
                |_, s: &QueueStoreState| !s.settled || s.refused || s.admitted.count_ones() == 1,
            ),
            Property::always("terminal_is_settled", |model, s: &QueueStoreState| {
                !crate::model_check::is_terminal(model, s) || s.settled
            }),
        ]
    }
}

#[test]
fn lost_queue_ack_and_recreated_store_model() {
    let model = QueueStoreModel {
        allow_changed_store: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

#[test]
fn changed_store_after_lost_queue_ack_mutant() {
    let checker = QueueStoreModel {
        allow_changed_store: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("queue_admitted_to_at_most_one_store")
    );
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct RetirementState {
    scenario: u8,
    done: bool,
    duplicate_admission_possible: bool,
    resume_cancelled_owned_move: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum RetirementAction {
    DeadWorker,
    ExplicitResume,
}
struct RetirementModel {
    remove_admission_boundary: bool,
    remove_resume_guards: bool,
}
impl Model for RetirementModel {
    type State = RetirementState;
    type Action = RetirementAction;

    fn init_states(&self) -> Vec<Self::State> {
        (0..5)
            .map(|scenario| RetirementState {
                scenario,
                done: false,
                duplicate_admission_possible: false,
                resume_cancelled_owned_move: false,
            })
            .collect()
    }

    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.done {
            actions.push(RetirementAction::DeadWorker);
            actions.push(RetirementAction::ExplicitResume);
        }
    }

    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        use crate::state::MovePhase;
        let mut n = s.clone();
        let mut op = operation("original");
        op.phase = if s.scenario == 1 {
            MovePhase::DispatchReleased
        } else if s.scenario == 4 {
            MovePhase::Completed
        } else {
            MovePhase::Capturing
        };
        op.queue_admission_started = s.scenario == 2;
        op.queue_admission_finished = false;
        if s.scenario == 3 {
            op.in_place_state.fence_dispatch("store".into());
        }
        let protected = matches!(s.scenario, 2 | 3);
        match action {
            RetirementAction::DeadWorker => {
                if may_retire_dead_in_place(&op) {
                    step(&mut op, Event::FenceAborted);
                    if self.remove_admission_boundary {
                        op.phase = MovePhase::Capturing;
                        op.queue_admission_started = false;
                    }
                    step(
                        &mut op,
                        Event::DeadInPlaceRetired {
                            reason: "worker lost",
                        },
                    );
                    n.duplicate_admission_possible =
                        matches!(s.scenario, 1 | 2) && op.phase == MovePhase::Cancelled;
                }
            }
            RetirementAction::ExplicitResume => {
                if self.remove_resume_guards || may_retire_after_explicit_resume(&op) {
                    step(&mut op, Event::ExplicitResumeRetired);
                    n.resume_cancelled_owned_move = protected && op.phase == MovePhase::Cancelled;
                }
            }
        }
        n.done = true;
        Some(n)
    }

    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "dead_worker_preserves_queue_boundary",
                |_, s: &RetirementState| !s.duplicate_admission_possible,
            ),
            Property::always("resume_preserves_owned_move", |_, s: &RetirementState| {
                !s.resume_cancelled_owned_move
            }),
            Property::always(
                "resume_preserves_admitted_queue",
                |_, s: &RetirementState| s.scenario != 2 || !s.resume_cancelled_owned_move,
            ),
            Property::always(
                "resume_preserves_fenced_reload",
                |_, s: &RetirementState| s.scenario != 3 || !s.resume_cancelled_owned_move,
            ),
            Property::always("terminal_is_settled", |model, s: &RetirementState| {
                !crate::model_check::is_terminal(model, s) || s.done
            }),
        ]
    }
}

#[test]
fn move_retirement_preserves_queue_and_worker_ownership() {
    let model = RetirementModel {
        remove_admission_boundary: false,
        remove_resume_guards: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

#[test]
fn dead_worker_retirement_drops_queue_boundary_mutant() {
    let checker = RetirementModel {
        remove_admission_boundary: true,
        remove_resume_guards: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("dead_worker_preserves_queue_boundary")
    );
}

#[test]
fn explicit_resume_ignores_move_ownership_mutant() {
    let checker = RetirementModel {
        remove_admission_boundary: false,
        remove_resume_guards: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("resume_preserves_owned_move")
    );
}

#[test]
fn explicit_resume_ignores_queue_admission_mutant() {
    let checker = RetirementModel {
        remove_admission_boundary: false,
        remove_resume_guards: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("resume_preserves_admitted_queue")
    );
}

#[test]
fn explicit_resume_ignores_fenced_reload_mutant() {
    let checker = RetirementModel {
        remove_admission_boundary: false,
        remove_resume_guards: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("resume_preserves_fenced_reload")
    );
}

#[test]
fn pending_queue_admits_disallowed_lifecycle_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: true,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("pending_queue_blocks_disallowed_lifecycle")
    );
}

#[test]
fn composed_unconfirmed_teardown_restart_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 1,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!("{:?}", checker.assert_any_discovery("safe_rollback"));
}

#[test]
fn destination_starting_ready_destination_rollback_mutant() {
    let checker = RecoveryModel {
        mutant: false,
        ignore_identity: false,
        drop_destination_starting: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("ready_destination_adopted")
    );
}

#[test]
fn composed_mismatched_target_teardown_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 2,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!("{:?}", checker.assert_any_discovery("safe_rollback"));
}
#[test]
fn composed_error_state_teardown_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 3,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!("{:?}", checker.assert_any_discovery("safe_rollback"));
}

#[test]
fn destroy_preempts_committed_move_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: true,
        adopt_unrecorded_destination: false,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("destroy_never_cancels_committed_move")
    );
}

#[test]
fn live_unrecorded_destination_adopted_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: true,
        split_ownership_commit: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("ownership_has_durable_destination")
    );
}

#[test]
fn split_destination_ownership_transaction_mutant() {
    let checker = CompositeModel {
        omit_queue_lock: false,
        unlock_destination: false,
        ignore_queue_refusal: false,
        allow_pending_lifecycle: false,
        teardown_mutant: 0,
        cancel_committed_preemption: false,
        adopt_unrecorded_destination: false,
        split_ownership_commit: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("operation_and_session_have_one_owner")
    );
}

#[test]
fn cancelled_unfenced_move_left_closing_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: false,
        lose_recreated_destination: false,
        omit_closing_disposition: true,
        split_closing_transaction: false,
        cancel_overrides_release: false,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("settled_cancel_not_closing")
    );
}

#[test]
fn split_cancel_closing_crash_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: false,
        lose_recreated_destination: false,
        omit_closing_disposition: false,
        split_closing_transaction: true,
        cancel_overrides_release: false,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("crash_never_observes_settled_cancel_closing")
    );
}

#[test]
fn committed_dispatch_cancellation_mutant() {
    let checker = InPlaceModel {
        promote_failed_reload: false,
        skip_reconciliation_reopen: false,
        lose_recreated_destination: false,
        omit_closing_disposition: false,
        split_closing_transaction: false,
        cancel_overrides_release: true,
        operation_id: "original",
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "{:?}",
        checker.assert_any_discovery("dispatch_commit_finishes_forward")
    );
}
