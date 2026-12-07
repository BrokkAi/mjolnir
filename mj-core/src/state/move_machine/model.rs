//! Bounded Move models: durable images and independently changing workers,
//! lifecycle requests, and daemon recovery. The source capture itself is abstract.
use super::*;
use stateright::{Checker, Model, Property};

fn operation(id: &str) -> crate::state::MoveOperation {
    let json = format!(
        r#"{{"operation_id":"{id}","selection":{{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null}},"source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"source_additional_mounts":[],"source_resource_allocation":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"configuration_fingerprint":"f","checkpoint":null,"recovery_session":null,"queue":"start","phase":"dispatch_released","queue_admission_started":true,"queue_admission_finished":false,"cancellation_requested":false,"created_at":"now","updated_at":"now","error":null,"in_place":true}}"#
    );
    serde_json::from_str(&json).unwrap()
}
fn retained_source() -> crate::state::SessionRecord {
    serde_json::from_str(r#"{"id":"s","title":"session","harness_kind":"codex","last_profile":"p","bundle_id":"b","target_template_id":"t","state":"stopped","created_at":"now","updated_at":"now"}"#).unwrap()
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
    Closing,
    Error,
}

#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
enum DurableOrigin {
    Missing,
    NoOrigin,
    UrlA,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct CrossStore {
    stage: u8, // capture, transfer, restore, ready, owns, retired, admitted, done, cancelled, retry
    exact_close: bool,
    wrong_ready_target: bool,
    accepted_origin: DurableOrigin,
    accepted_origin_count: usize,
    accepted_consent: bool,
    session: StoredSession,
    destination_placement_recorded: bool,
    quota_child: bool,
    destination_owned: bool,
    destination_owner_recorded: bool,
    wrong_ready_identity: bool,
    queue_started: bool,
    queue_finished: bool,
    store_pinned: bool,
    destination_store: u8,
    cancel_requested: bool,
}

#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
enum TeardownState {
    None,
    Uncertain,
    Confirmed,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct CrossWorld {
    source_running: bool,
    source_origin_changed: bool,
    authorization_loaded: bool,
    rollback_pending: bool,
    cleanup_succeeded: Option<bool>,
    rollback_recorded: bool,
    lookup_pending: bool,
    death_pending: bool,
    handback_recorded: bool,
    source_reachable: bool,
    destination_reachable: bool,
    destination_alive: bool,
    destination_running: bool,
    destination_teardown: TeardownState,
    source_restarted: bool,
    queue_store_mask: u8,
    queue_ack_lost: bool,
    destination_store_recreated: bool,
    lifecycle_waiting: Option<LifecycleRequest>,
    lifecycle_running: bool,
    lifecycle_done: bool,
    draining: bool,
    recovering: bool,
    crashed: bool,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct CrossEvidence {
    seeded_recovery: bool,
    recovery_checked: bool,
    recovery_wrong_owner: bool,
    recovery_missing: bool,
    recovery_adopted_wrong: bool,
    recovery_lost_ready: bool,
    close_recovery_settled: bool,
    close_owned_move_acted: bool,
    expected_no_origin: bool,
    unauthorized_capture: bool,
    unauthorized_after_crash: bool,
    policy_retry_seen: bool,
    policy_retry_refused: bool,
    lookup_seen: bool,
    lookup_lost_owner: bool,
    superseded_booting_destination: bool,
    death_seen: bool,
    stale_quota_preflight: bool,
    handback_lost: bool,
    source_partition_seen: bool,
    destination_partition_seen: bool,
    recovered_starting_before_ready: bool,
    preempted_committed: bool,
    missed_uncommitted_preemption: bool,
    target_retry_seen: bool,
    queue_retry_seen: bool,
    changed_destination: bool,
    changed_queue: bool,
    restarted_without_teardown: bool,
    lifecycle_seen: bool,
    drain_seen: bool,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct CrossTargetState {
    store: CrossStore,
    world: CrossWorld,
    evidence: CrossEvidence,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum CrossTargetAction {
    HandbackBeforeAcceptance,
    QuotaPreflight,
    BeginClosing,
    FinishClosingDisposition,
    SourceDies,
    DestinationDies,
    RecordWorkerDeath,
    SourceUnreachable,
    SourceReachable,
    DestinationUnreachable,
    DestinationReachable,
    RetrySealedSourcePolicy,
    SourceLookupFails,
    ResolveSourceLookup,
    ChangeSourceOrigin,
    CutSource,
    RecordSourceStopped,
    Capture,
    CaptureFails,
    Transfer,
    RecordDestinationPlacement,
    StartDestination,
    BootDestinationWorker,
    Ready,
    RecordDestinationReady,
    Commit,
    Retire,
    PinDestinationStore,
    Queue,
    QueueAckLost,
    RecreateDestinationStore,
    RetryDifferentTarget,
    RetryDifferentQueue,
    Complete,
    Cancel,
    CleanupOk,
    CleanupSuccessLive,
    CleanupUncertain,
    RecordRollbackSource,
    RecordRollbackDestination,
    RecordRollbackError,
    ObserveRollbackRecord,
    ConfirmRollback,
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
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum CrossMutant {
    None,
    OmitQueueLock,
    UnlockDestination,
    IgnoreQueueRefusal,
    AllowPendingLifecycle,
    TeardownCleanup,
    TeardownTarget,
    TeardownHealth,
    CancelCommittedPreemption,
    AdoptUnrecordedDestination,
    SplitOwnershipCommit,
    SupersedeBootingDestination,
    DropAcceptedStopOwner,
    CaptureObserved,
    DropNoOrigin,
    RetryDefaultQueue,
    AllowChangedStore,
    SealedPolicy,
    IgnoreHandbackPreflight,
    RejectHandbackSettlement,
    MoveActsOnCloseOwned,
    MissingRecovery,
    AdoptWrongDestination,
    DropStartingRecovery,
    SplitCancellationDisposition,
}
struct CrossTargetModel {
    mutant: CrossMutant,
}
impl CrossTargetModel {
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

    fn operation(s: &CrossTargetState) -> crate::state::MoveOperation {
        use crate::state::{MovePhase, ResumeQueueDisposition};
        let mut op = operation("original");
        op.in_place = false;
        op.phase = match s.store.stage {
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
        op.queue = if s.store.quota_child {
            ResumeQueueDisposition::Discard
        } else {
            ResumeQueueDisposition::Start
        };
        op.quota_stop_reason = s.store.quota_child.then(|| "quota".into());
        op.queue_admission_started = s.store.queue_started;
        op.cancellation_requested = s.store.cancel_requested;
        if s.store.session == StoredSession::Closing {
            op.recovery_session = Some(retained_source());
        }
        op
    }
}
impl Model for CrossTargetModel {
    type State = CrossTargetState;
    type Action = CrossTargetAction;
    fn init_states(&self) -> Vec<Self::State> {
        let mut states: Vec<_> = [false, true]
            .into_iter()
            .map(|quota_child| {
                let expected_no_origin = quota_child;
                let mut accepted = accepted_fixture(expected_no_origin, "original");
                if self.mutant == CrossMutant::DropNoOrigin && expected_no_origin {
                    accepted.accepted_origins.remove("repo");
                }
                let durable = serde_json::to_string(&accepted).unwrap();
                let accepted: crate::state::MoveOperation = serde_json::from_str(&durable).unwrap();
                let accepted_origin = match accepted.accepted_origins.get("repo") {
                    Some(crate::relay::AcceptedOrigin::NoOrigin) => DurableOrigin::NoOrigin,
                    Some(crate::relay::AcceptedOrigin::Url(origin)) if origin == "origin-a" => {
                        DurableOrigin::UrlA
                    }
                    _ => DurableOrigin::Missing,
                };
                let accepted_consent = accepted.selection.consent
                    == crate::suspend_consent::SuspendConsent {
                        discard_untracked: crate::suspend_consent::UntrackedConsent::Any,
                        ..Default::default()
                    };
                CrossTargetState {
                    store: CrossStore {
                        stage: if quota_child { 11 } else { 0 },
                        exact_close: false,
                        wrong_ready_target: false,
                        accepted_origin,
                        accepted_origin_count: accepted.accepted_origins.len(),
                        accepted_consent,
                        session: StoredSession::SourceRunning,
                        destination_placement_recorded: false,
                        quota_child,
                        destination_owned: false,
                        destination_owner_recorded: false,
                        wrong_ready_identity: false,
                        queue_started: false,
                        queue_finished: false,
                        store_pinned: false,
                        destination_store: 1,
                        cancel_requested: false,
                    },
                    world: CrossWorld {
                        source_running: true,
                        source_origin_changed: false,
                        authorization_loaded: true,
                        rollback_pending: false,
                        cleanup_succeeded: None,
                        rollback_recorded: false,
                        lookup_pending: false,
                        death_pending: false,
                        handback_recorded: false,
                        source_reachable: true,
                        destination_reachable: true,
                        destination_alive: false,
                        destination_running: false,
                        destination_teardown: TeardownState::None,
                        source_restarted: false,
                        queue_store_mask: 0,
                        queue_ack_lost: false,
                        destination_store_recreated: false,
                        lifecycle_waiting: None,
                        lifecycle_running: false,
                        lifecycle_done: false,
                        draining: false,
                        recovering: false,
                        crashed: false,
                    },
                    evidence: CrossEvidence {
                        seeded_recovery: false,
                        recovery_checked: false,
                        recovery_wrong_owner: false,
                        recovery_missing: false,
                        recovery_adopted_wrong: false,
                        recovery_lost_ready: false,
                        close_recovery_settled: false,
                        close_owned_move_acted: false,
                        expected_no_origin,
                        unauthorized_capture: false,
                        unauthorized_after_crash: false,
                        policy_retry_seen: false,
                        policy_retry_refused: false,
                        lookup_seen: false,
                        lookup_lost_owner: false,
                        superseded_booting_destination: false,
                        death_seen: false,
                        stale_quota_preflight: false,
                        handback_lost: false,
                        source_partition_seen: false,
                        destination_partition_seen: false,
                        recovered_starting_before_ready: false,
                        preempted_committed: false,
                        missed_uncommitted_preemption: false,
                        target_retry_seen: false,
                        queue_retry_seen: false,
                        changed_destination: false,
                        changed_queue: false,
                        restarted_without_teardown: false,
                        lifecycle_seen: false,
                        drain_seen: false,
                    },
                }
            })
            .collect();
        let base = states[0].clone();
        for stage in 0..=9 {
            for (ready, closing, mismatch) in [
                (false, false, 0),
                (false, true, 0),
                (true, false, 0),
                (true, false, 1),
                (true, false, 2),
            ] {
                if (stage == 8 && closing) || (stage < 2 && mismatch != 0) {
                    continue;
                }
                if (4..=6).contains(&stage) && (!ready || mismatch != 0) {
                    continue;
                }
                for exact_close in [false, true] {
                    let mut image = base.clone();
                    image.store.stage = stage;
                    image.evidence.seeded_recovery = true;
                    image.world.crashed = true;
                    image.world.recovering = true;
                    image.world.authorization_loaded = false;
                    image.store.exact_close = exact_close;
                    image.store.wrong_ready_identity = mismatch != 0;
                    image.store.wrong_ready_target = mismatch == 2;
                    image.store.session = if closing {
                        StoredSession::Closing
                    } else if mismatch != 0 {
                        StoredSession::MismatchedRunning
                    } else if ready && stage < 2 {
                        StoredSession::SourceRunning
                    } else if ready {
                        StoredSession::DestinationRunning
                    } else {
                        StoredSession::Stopped
                    };
                    image.world.source_running = stage < 2 && ready;
                    image.world.destination_alive = stage >= 2 && ready;
                    image.world.destination_running = stage >= 2 && ready;
                    image.store.destination_owned = (4..=6).contains(&stage);
                    image.store.destination_owner_recorded = image.store.destination_owned;
                    image.store.queue_started = image.store.destination_owned || stage == 7;
                    image.store.queue_finished = matches!(stage, 6 | 7);
                    image.world.queue_store_mask = u8::from(matches!(stage, 6 | 7));
                    states.push(image);
                }
            }
        }
        states
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if s.evidence.seeded_recovery {
            if s.evidence.close_recovery_settled {
                return;
            }
            if !s.evidence.recovery_checked {
                actions.push(CrossTargetAction::Recover);
            } else {
                // Seeded crash images continue under a stable, reachable environment.
                let mut live = s.clone();
                live.evidence.seeded_recovery = false;
                let mut candidates = Vec::new();
                self.actions(&live, &mut candidates);
                if let Some(action) = candidates.into_iter().find(|action| {
                    (*action == CrossTargetAction::Cancel
                        && s.store.stage == 0
                        && s.store.session == StoredSession::Closing)
                        || matches!(
                            action,
                            CrossTargetAction::RetainCancelledDestination
                                | CrossTargetAction::CleanupOk
                                | CrossTargetAction::RecordRollbackSource
                                | CrossTargetAction::ConfirmRollback
                                | CrossTargetAction::CutSource
                                | CrossTargetAction::RecordSourceStopped
                                | CrossTargetAction::Capture
                                | CrossTargetAction::Transfer
                                | CrossTargetAction::RecordDestinationPlacement
                                | CrossTargetAction::StartDestination
                                | CrossTargetAction::BootDestinationWorker
                                | CrossTargetAction::Ready
                                | CrossTargetAction::RecordDestinationReady
                                | CrossTargetAction::Commit
                                | CrossTargetAction::Retire
                                | CrossTargetAction::PinDestinationStore
                                | CrossTargetAction::Queue
                                | CrossTargetAction::Complete
                                | CrossTargetAction::StartLifecycle
                                | CrossTargetAction::FinishLifecycle
                                | CrossTargetAction::FinishClosingDisposition
                        )
                }) {
                    actions.push(action);
                }
            }
            return;
        }
        if s.store.stage == 11 {
            if !s.world.handback_recorded {
                actions.push(CrossTargetAction::HandbackBeforeAcceptance);
            }
            actions.push(CrossTargetAction::QuotaPreflight);
            return;
        }
        // Once the capture mutant's effect is visible, further operations do
        // not change its authorization counterexample.
        if matches!(
            self.mutant,
            CrossMutant::CaptureObserved | CrossMutant::DropNoOrigin
        ) && !s.world.source_running
        {
            return;
        }
        if !s.world.source_reachable {
            actions.push(CrossTargetAction::SourceReachable);
        }
        if !s.world.destination_reachable {
            actions.push(CrossTargetAction::DestinationReachable);
        }
        if s.world.recovering {
            if s.store.stage == 3
                && s.store.session == StoredSession::DestinationRunning
                && !s.store.wrong_ready_identity
            {
                actions.push(CrossTargetAction::WrongReadyIdentity);
            }
            if s.world.source_reachable && s.world.destination_reachable {
                actions.push(CrossTargetAction::Recover);
            }
            return;
        }
        if s.store.stage == 9
            && s.store.session == StoredSession::Stopped
            && !s.store.queue_started
            && !s.evidence.policy_retry_seen
        {
            actions.push(CrossTargetAction::RetrySealedSourcePolicy);
        }
        if s.store.stage == 8 && s.store.session == StoredSession::Closing {
            if !s.world.crashed {
                actions.push(CrossTargetAction::Crash);
            }
            actions.push(CrossTargetAction::FinishClosingDisposition);
            return;
        }
        if s.store.stage == 0
            && s.store.session == StoredSession::Closing
            && !s.store.cancel_requested
        {
            if !s.world.crashed {
                actions.push(CrossTargetAction::Crash);
            }
            actions.push(CrossTargetAction::Cancel);
            return;
        }
        if s.world.death_pending {
            if !s.world.crashed {
                actions.push(CrossTargetAction::Crash);
            }
            actions.push(CrossTargetAction::RecordWorkerDeath);
            return;
        }
        if s.world.lookup_pending {
            if !s.world.crashed {
                actions.push(CrossTargetAction::Crash);
            }
            actions.push(CrossTargetAction::ResolveSourceLookup);
            return;
        }
        if (s.store.cancel_requested || s.world.rollback_pending) && s.store.stage < 4 {
            if !s.world.crashed {
                actions.push(CrossTargetAction::Crash);
            }
            if !s.evidence.lifecycle_seen {
                actions.push(CrossTargetAction::Suspend);
                actions.push(CrossTargetAction::Restart);
                actions.push(CrossTargetAction::Destroy);
                if s.store.quota_child {
                    actions.push(CrossTargetAction::ChildHandback);
                }
            }
            if !s.evidence.drain_seen && s.world.cleanup_succeeded.is_none() {
                actions.push(CrossTargetAction::Drain);
            }
            if s.world.source_reachable && s.world.destination_reachable {
                match s.world.cleanup_succeeded {
                    None => {
                        actions.push(CrossTargetAction::CleanupOk);
                        actions.push(CrossTargetAction::CleanupUncertain);
                        if s.world.destination_alive {
                            actions.push(CrossTargetAction::CleanupSuccessLive);
                        }
                    }
                    Some(_)
                        if s.store.session == StoredSession::Closing
                            || s.world.rollback_recorded =>
                    {
                        actions.push(CrossTargetAction::ConfirmRollback);
                    }
                    Some(cleanup_succeeded) => {
                        if !cleanup_succeeded || !s.world.destination_alive {
                            actions.push(CrossTargetAction::RecordRollbackSource);
                        }
                        actions.push(CrossTargetAction::RecordRollbackDestination);
                        actions.push(CrossTargetAction::RecordRollbackError);
                        if matches!(
                            s.store.session,
                            StoredSession::SourceRunning
                                | StoredSession::DestinationRunning
                                | StoredSession::MismatchedRunning
                        ) && (!cleanup_succeeded
                            || !s.world.destination_alive
                            || s.store.destination_placement_recorded)
                        {
                            actions.push(CrossTargetAction::ObserveRollbackRecord);
                        }
                    }
                }
            }
            return;
        }
        if s.store.stage == 0
            && s.world.source_running
            && s.store.session == StoredSession::SourceRunning
            && !s.world.crashed
            && !s.evidence.lifecycle_seen
            && !s.world.source_origin_changed
            && !s.evidence.lookup_seen
            && !s.evidence.source_partition_seen
            && !s.evidence.drain_seen
        {
            actions.push(CrossTargetAction::BeginClosing);
        }
        if s.store.stage == 0 && s.world.source_running && !s.world.source_origin_changed {
            actions.push(CrossTargetAction::ChangeSourceOrigin);
        }
        if s.store.stage == 0
            && s.world.source_running
            && !s.evidence.lookup_seen
            && !s.world.source_origin_changed
            && !s.evidence.lifecycle_seen
            && !s.evidence.source_partition_seen
            && !s.evidence.drain_seen
        {
            actions.push(CrossTargetAction::SourceLookupFails);
        }
        if !s.evidence.death_seen && s.world.source_running {
            actions.push(CrossTargetAction::SourceDies);
        }
        if !s.evidence.death_seen && s.world.destination_alive && s.store.stage < 7 {
            actions.push(CrossTargetAction::DestinationDies);
        }
        if !s.evidence.source_partition_seen
            && !s.evidence.destination_partition_seen
            && s.store.stage < 3
        {
            actions.push(CrossTargetAction::SourceUnreachable);
        }
        if !s.evidence.destination_partition_seen
            && !s.evidence.source_partition_seen
            && (1..7).contains(&s.store.stage)
        {
            actions.push(CrossTargetAction::DestinationUnreachable);
        }
        if !s.world.crashed && s.store.stage < 7 {
            actions.push(CrossTargetAction::Crash);
        }
        if !s.evidence.drain_seen && s.store.stage < 7 {
            actions.push(CrossTargetAction::Drain);
        }
        if !s.evidence.lifecycle_seen && s.store.stage < 7 {
            actions.push(CrossTargetAction::Suspend);
            actions.push(CrossTargetAction::Restart);
            actions.push(CrossTargetAction::Destroy);
            if s.store.quota_child {
                actions.push(CrossTargetAction::ChildHandback);
            }
        }
        if !s.store.cancel_requested && s.store.stage < 7 {
            actions.push(CrossTargetAction::Cancel);
        }
        if s.store.queue_started
            && !s.evidence.target_retry_seen
            && !s.evidence.queue_retry_seen
            && !s.evidence.target_retry_seen
            && (s.store.stage <= 6 || s.store.stage == 9)
        {
            actions.push(CrossTargetAction::RetryDifferentTarget);
        }
        if s.store.queue_started
            && !s.evidence.queue_retry_seen
            && (s.store.stage <= 6 || s.store.stage == 9)
        {
            actions.push(CrossTargetAction::RetryDifferentQueue);
        }
        if s.world.lifecycle_waiting.is_some() && !s.world.lifecycle_done && s.store.stage >= 7 {
            if s.world.lifecycle_running {
                actions.push(CrossTargetAction::FinishLifecycle);
            } else {
                actions.push(CrossTargetAction::StartLifecycle);
            }
        }
        if s.store.cancel_requested && (4..7).contains(&s.store.stage) {
            actions.push(CrossTargetAction::RetainCancelledDestination);
            if s.store.stage == 6 {
                actions.push(CrossTargetAction::Complete);
            }
            return;
        }
        match s.store.stage {
            0 if s.world.source_reachable && s.world.source_running => {
                actions.push(CrossTargetAction::CutSource);
                actions.push(CrossTargetAction::CaptureFails);
            }
            0 if s.world.source_reachable && s.store.session == StoredSession::SourceRunning => {
                actions.push(CrossTargetAction::RecordSourceStopped);
            }
            0 if s.world.source_reachable => {
                actions.push(CrossTargetAction::Capture);
                actions.push(CrossTargetAction::CaptureFails);
            }
            1 if s.world.source_reachable && s.world.destination_reachable => {
                actions.push(CrossTargetAction::Transfer)
            }
            2 if s.world.destination_reachable && !s.store.destination_placement_recorded => {
                actions.push(CrossTargetAction::RecordDestinationPlacement)
            }
            2 if s.world.destination_reachable => actions.push(CrossTargetAction::StartDestination),
            3 if s.world.destination_reachable && !s.world.destination_alive => {
                actions.push(CrossTargetAction::BootDestinationWorker)
            }
            3 if s.world.destination_reachable && !s.world.destination_running => {
                actions.push(CrossTargetAction::Ready)
            }
            3 if s.world.destination_reachable && s.store.session == StoredSession::Stopped => {
                actions.push(CrossTargetAction::RecordDestinationReady)
            }
            3 if s.world.destination_reachable => actions.push(CrossTargetAction::Commit),
            4 if s.world.source_reachable => actions.push(CrossTargetAction::Retire),
            5 if s.world.destination_reachable && !s.store.store_pinned => {
                actions.push(CrossTargetAction::PinDestinationStore);
            }
            5 if s.world.destination_reachable => {
                actions.push(CrossTargetAction::Queue);
                if !s.world.queue_ack_lost {
                    actions.push(CrossTargetAction::QueueAckLost);
                } else if !s.world.destination_store_recreated {
                    actions.push(CrossTargetAction::RecreateDestinationStore);
                }
            }
            6 => actions.push(CrossTargetAction::Complete),
            _ => {}
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        let mut op = Self::operation(s);
        match action {
            CrossTargetAction::HandbackBeforeAcceptance => n.world.handback_recorded = true,
            CrossTargetAction::QuotaPreflight => {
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
                if s.world.handback_recorded && self.mutant != CrossMutant::IgnoreHandbackPreflight
                {
                    operational
                        .recorded_handbacks
                        .push(crate::subagent::SubagentHandback {
                            command_id: "request".into(),
                            message: "done".into(),
                            recorded_at_ms: 2,
                        });
                }
                let admitted = quota_recovery_is_current(&operational);
                n.evidence.stale_quota_preflight = s.world.handback_recorded && admitted;
                n.store.stage = if admitted { 0 } else { 8 };
            }
            CrossTargetAction::BeginClosing => n.store.session = StoredSession::Closing,
            CrossTargetAction::FinishClosingDisposition => n.store.session = StoredSession::Error,
            CrossTargetAction::SourceDies => {
                n.world.source_running = false;
                n.evidence.death_seen = true;
                n.world.death_pending = true;
            }
            CrossTargetAction::DestinationDies => {
                n.world.destination_alive = false;
                n.world.destination_running = false;
                n.evidence.death_seen = true;
                n.world.death_pending = true;
            }
            CrossTargetAction::RecordWorkerDeath => {
                step(&mut op, Event::Failed { cancelled: false });
                n.store.stage = Self::stage(op.phase);
                n.world.death_pending = false;
            }
            CrossTargetAction::SourceUnreachable => {
                n.world.source_reachable = false;
                n.evidence.source_partition_seen = true;
            }
            CrossTargetAction::SourceReachable => n.world.source_reachable = true,
            CrossTargetAction::DestinationUnreachable => {
                n.world.destination_reachable = false;
                n.evidence.destination_partition_seen = true;
            }
            CrossTargetAction::DestinationReachable => n.world.destination_reachable = true,
            CrossTargetAction::RetrySealedSourcePolicy => {
                op.recovery_session = Some(retained_source());
                let mut requested = op.selection.clone();
                requested.subagents = Some(crate::subagent::SubagentPolicy::None);
                n.evidence.policy_retry_refused = !matches_move_retry_selection(&op, &requested)
                    || (self.mutant == CrossMutant::SealedPolicy && op.selection != requested);
                n.evidence.policy_retry_seen = true;
            }
            CrossTargetAction::SourceLookupFails => {
                n.world.lookup_pending = true;
                n.evidence.lookup_seen = true;
            }
            CrossTargetAction::ResolveSourceLookup => {
                let recovery = accepted_stop_failure_recovery(
                    self.mutant != CrossMutant::DropAcceptedStopOwner,
                    true,
                    false,
                );
                n.evidence.lookup_lost_owner = recovery != Some(true);
                n.world.lookup_pending = false;
                n.store.stage = 9;
            }
            CrossTargetAction::ChangeSourceOrigin => n.world.source_origin_changed = true,
            CrossTargetAction::CutSource => {
                let mut accepted = accepted_fixture(s.evidence.expected_no_origin, "original");
                accepted.accepted_origins.clear();
                let origin = match s.store.accepted_origin {
                    DurableOrigin::Missing => None,
                    DurableOrigin::NoOrigin => Some(crate::relay::AcceptedOrigin::NoOrigin),
                    DurableOrigin::UrlA => {
                        Some(crate::relay::AcceptedOrigin::Url("origin-a".into()))
                    }
                };
                if let Some(origin) = origin {
                    accepted.accepted_origins.insert("repo".into(), origin);
                }
                if !s.store.accepted_consent {
                    accepted.selection.consent.discard_untracked =
                        crate::suspend_consent::UntrackedConsent::None;
                }
                let mut observed = accepted.clone();
                if s.world.source_origin_changed {
                    observed.selection.consent.discard_untracked =
                        crate::suspend_consent::UntrackedConsent::None;
                    observed.accepted_origins.insert(
                        "repo".into(),
                        crate::relay::AcceptedOrigin::Url("origin-b".into()),
                    );
                }
                let observed = capture_authorization(&observed, None);
                let actual = if self.mutant == CrossMutant::CaptureObserved {
                    observed
                } else {
                    capture_authorization(&accepted, Some(observed))
                };
                let consent = crate::suspend_consent::SuspendConsent {
                    discard_untracked: crate::suspend_consent::UntrackedConsent::Any,
                    ..Default::default()
                };
                let expected_origin = if s.evidence.expected_no_origin {
                    crate::relay::AcceptedOrigin::NoOrigin
                } else {
                    crate::relay::AcceptedOrigin::Url("origin-a".into())
                };
                n.evidence.unauthorized_capture = !s.world.authorization_loaded
                    || s.store.accepted_origin_count != 1
                    || actual.consent != &consent
                    || actual.origins.len() != 1
                    || actual.origins.get("repo") != Some(&expected_origin);
                n.evidence.unauthorized_after_crash =
                    s.world.crashed && n.evidence.unauthorized_capture;
                // The live observation has been consumed at the source cut.
                n.world.source_origin_changed = false;
                n.world.source_running = false;
            }
            CrossTargetAction::RecordSourceStopped => n.store.session = StoredSession::Stopped,
            CrossTargetAction::Capture => {
                step(&mut op, Event::CapturePublished);
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::CaptureFails => {
                step(&mut op, Event::Failed { cancelled: false });
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::Transfer => {
                step(&mut op, Event::RestoreStarted);
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::RecordDestinationPlacement => {
                n.store.destination_placement_recorded = true
            }
            CrossTargetAction::StartDestination => {
                step(&mut op, Event::DestinationStarting);
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::BootDestinationWorker => n.world.destination_alive = true,
            CrossTargetAction::Ready => n.world.destination_running = true,
            CrossTargetAction::RecordDestinationReady => {
                n.store.session = StoredSession::DestinationRunning
            }
            CrossTargetAction::Commit => {
                step(&mut op, Event::DestinationReady);
                n.store.queue_started =
                    op.queue_admission_started && self.mutant != CrossMutant::OmitQueueLock;
                n.store.destination_owned = op.phase.destination_owns();
                n.store.destination_owner_recorded =
                    self.mutant != CrossMutant::SplitOwnershipCommit;
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::Retire => {
                step(&mut op, Event::SourceRetired);
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::PinDestinationStore => {
                assert_eq!(
                    destination_store_decision(None, Some("first")),
                    DestinationStoreDecision::Pin
                );
                step(&mut op, Event::DestinationStorePinned { store_id: "first" });
                n.store.store_pinned = op.destination_store_id.as_deref() == Some("first");
            }
            CrossTargetAction::Queue => {
                let observed = if s.world.destination_store_recreated {
                    "second"
                } else {
                    "first"
                };
                if destination_store_decision(Some("first"), Some(observed))
                    == DestinationStoreDecision::Changed
                    && self.mutant != CrossMutant::AllowChangedStore
                {
                    n.store.stage = 9; // explicit retry after relay-store replacement
                    return Some(n);
                }
                if op.quota_stop_reason.is_some() && s.world.handback_recorded {
                    n.evidence.handback_lost = !child_handback_superseded_continuation(
                        self.mutant != CrossMutant::RejectHandbackSettlement,
                        Some(crate::relay::RelayErrorCode::InvalidRequest),
                    );
                }
                let (queue, _) = retry_queue(
                    None,
                    if self.mutant == CrossMutant::RetryDefaultQueue {
                        None
                    } else {
                        Some(&op)
                    },
                );
                n.evidence.changed_queue |= queue != op.queue;
                n.store.queue_finished = true;
                n.world.queue_store_mask |= if s.world.destination_store_recreated {
                    2
                } else {
                    1 << (s.store.destination_store - 1)
                };
                step(&mut op, Event::QueueAdmitted);
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::QueueAckLost => {
                if op.quota_stop_reason.is_some() && s.world.handback_recorded {
                    n.evidence.handback_lost = !child_handback_superseded_continuation(
                        self.mutant != CrossMutant::RejectHandbackSettlement,
                        Some(crate::relay::RelayErrorCode::InvalidRequest),
                    );
                }
                n.world.queue_store_mask |= 1 << (s.store.destination_store - 1);
                n.world.queue_ack_lost = true;
            }
            CrossTargetAction::RecreateDestinationStore => {
                n.world.destination_store_recreated = true
            }
            CrossTargetAction::RetryDifferentTarget => {
                let mut requested = op.selection.clone();
                requested.target_template_id = Some("other".into());
                let accepted = if self.mutant == CrossMutant::UnlockDestination {
                    matches_move_retry_selection(&op, &op.selection)
                } else {
                    matches_move_retry_selection(&op, &requested)
                };
                n.evidence.target_retry_seen = true;
                if accepted {
                    n.store.destination_store = 2;
                    n.evidence.changed_destination = true;
                }
            }
            CrossTargetAction::RetryDifferentQueue => {
                let requested = if op.queue == crate::state::ResumeQueueDisposition::Start {
                    crate::state::ResumeQueueDisposition::Discard
                } else {
                    crate::state::ResumeQueueDisposition::Start
                };
                let refusal = validate_retry(&op, false, requested);
                n.evidence.queue_retry_seen = true;
                if refusal.is_none() || self.mutant == CrossMutant::IgnoreQueueRefusal {
                    let previous = op.queue;
                    step(&mut op, Event::Retry { queue: requested });
                    n.evidence.changed_queue |= op.queue != previous;
                }
            }
            CrossTargetAction::Complete => {
                step(&mut op, Event::Completed);
                n.store.stage = Self::stage(op.phase);
            }
            CrossTargetAction::Cancel => {
                let phase = serde_json::to_value(op.phase).unwrap();
                if cancellation_is_recordable(phase.as_str().unwrap(), false, false) {
                    step(&mut op, Event::CancellationRequested);
                    n.store.cancel_requested = op.cancellation_requested;
                }
            }
            CrossTargetAction::CleanupOk
            | CrossTargetAction::CleanupSuccessLive
            | CrossTargetAction::CleanupUncertain => {
                n.world.cleanup_succeeded = Some(action != CrossTargetAction::CleanupUncertain);
                if action == CrossTargetAction::CleanupOk {
                    n.world.destination_alive = false;
                    n.world.destination_running = false;
                }
            }
            CrossTargetAction::RecordRollbackSource => {
                n.store.destination_placement_recorded = false;
                n.store.session = StoredSession::Stopped;
                n.world.rollback_recorded = true;
            }
            CrossTargetAction::RecordRollbackDestination => {
                n.store.destination_placement_recorded = true;
                n.store.session = StoredSession::Stopped;
                n.world.rollback_recorded = true;
            }
            CrossTargetAction::RecordRollbackError => {
                n.store.destination_placement_recorded = false;
                n.store.session = StoredSession::Error;
                n.world.rollback_recorded = true;
            }
            CrossTargetAction::ObserveRollbackRecord => n.world.rollback_recorded = true,
            CrossTargetAction::ConfirmRollback => {
                let cleanup_succeeded = s.world.cleanup_succeeded.expect("cleanup was observed");
                let source_record = retained_source();
                let mut current_record = retained_source();
                current_record.state = match s.store.session {
                    StoredSession::SourceRunning
                    | StoredSession::DestinationRunning
                    | StoredSession::MismatchedRunning => SessionState::Running,
                    StoredSession::Stopped => SessionState::Stopped,
                    StoredSession::Closing => SessionState::Closing,
                    StoredSession::Error => SessionState::Error,
                };
                if s.store.destination_placement_recorded {
                    current_record.target =
                        Some(Box::new(crate::state::TargetLocator::LocalBare {
                            worker_root: "/destination".into(),
                        }));
                }
                let observed = destination_teardown_confirmed(
                    cleanup_succeeded,
                    Some(&current_record),
                    &source_record,
                );
                let mut mutant_record = current_record.clone();
                if self.mutant == CrossMutant::TeardownTarget {
                    mutant_record.target = source_record.target.clone();
                }
                if self.mutant == CrossMutant::TeardownHealth {
                    mutant_record.state = SessionState::Stopped;
                }
                let decision = destination_teardown_confirmed(
                    cleanup_succeeded || self.mutant == CrossMutant::TeardownCleanup,
                    Some(&mutant_record),
                    &source_record,
                );
                if decision {
                    n.world.source_running = true;
                }
                let actually_torn_down = cleanup_succeeded
                    && current_record.state != SessionState::Error
                    && current_record.target == source_record.target
                    && !s.world.destination_alive;
                n.world.destination_teardown = if actually_torn_down {
                    TeardownState::Confirmed
                } else {
                    TeardownState::Uncertain
                };
                n.world.source_restarted |= !s.world.source_running && n.world.source_running;
                n.evidence.restarted_without_teardown = n.world.source_restarted
                    && (n.world.destination_teardown != TeardownState::Confirmed
                        || n.world.destination_alive);
                n.world.rollback_pending = false;
                let fail_closing =
                    outcome_fails_closing_source(&op, current_record.state, true, false);
                if fail_closing && self.mutant != CrossMutant::SplitCancellationDisposition {
                    n.store.session = StoredSession::Error;
                }
                if observed {
                    step(
                        &mut op,
                        Event::Failed {
                            cancelled: s.store.cancel_requested,
                        },
                    );
                    n.store.stage = Self::stage(op.phase);
                } else {
                    n.store.stage = 9;
                }
            }
            CrossTargetAction::Suspend
            | CrossTargetAction::Restart
            | CrossTargetAction::Destroy
            | CrossTargetAction::ChildHandback => {
                n.evidence.lifecycle_seen = true;
                if action == CrossTargetAction::ChildHandback {
                    n.world.handback_recorded = true;
                }
                if !s.world.draining {
                    if action == CrossTargetAction::Suspend
                        && s.store.stage == 3
                        && s.store.destination_placement_recorded
                    {
                        let mut session = retained_source();
                        let destination = crate::state::TargetLocator::LocalBare {
                            worker_root: "/destination".into(),
                        };
                        if s.store.destination_placement_recorded {
                            session.target = Some(Box::new(destination.clone()));
                        }
                        if s.store.session == StoredSession::DestinationRunning {
                            session.state = SessionState::Running;
                        }
                        let boot = (self.mutant != CrossMutant::SupersedeBootingDestination)
                            .then_some(&destination);
                        n.evidence.superseded_booting_destination =
                            !destination_blocks_superseding_close(&session, &op, boot);
                    }
                    let request = match action {
                        CrossTargetAction::Suspend => LifecycleRequest::Suspend,
                        CrossTargetAction::Restart => LifecycleRequest::Restart,
                        CrossTargetAction::Destroy => LifecycleRequest::ForceDestroy,
                        CrossTargetAction::ChildHandback => LifecycleRequest::ChildHandback,
                        _ => unreachable!(),
                    };
                    let admission = admit(AdmissionInput {
                        request,
                        identical: false,
                        person: request != LifecycleRequest::ChildHandback,
                        first: true,
                        active_automatic: false,
                        active_committed: s.store.destination_owned,
                    });
                    n.world.lifecycle_waiting = matches!(
                        admission,
                        ContendedAdmission::Wait
                            | ContendedAdmission::Preempt
                            | ContendedAdmission::CancelAutomaticAndWait
                    )
                    .then_some(request);
                    n.world.lifecycle_done = admission == ContendedAdmission::Refuse;
                    if admission == ContendedAdmission::Preempt {
                        let cancel = preemption_cancels_owner(
                            false,
                            false,
                            s.store.destination_owned
                                && self.mutant != CrossMutant::CancelCommittedPreemption,
                        );
                        n.evidence.missed_uncommitted_preemption =
                            !s.store.destination_owned && !cancel;
                        if cancel {
                            n.store.cancel_requested = true;
                            n.evidence.preempted_committed = s.store.destination_owned;
                        }
                    }
                }
            }
            CrossTargetAction::RetainCancelledDestination => {
                assert!(!destination_queue_may_continue(&op));
                step(&mut op, Event::Failed { cancelled: true });
                n.store.stage = 9;
            }
            CrossTargetAction::Drain => {
                n.world.draining = true;
                n.evidence.drain_seen = true;
            }
            CrossTargetAction::StartLifecycle => {
                let request = s
                    .world
                    .lifecycle_waiting
                    .expect("waiting lifecycle request");
                if s.store.queue_started
                    && !s.store.queue_finished
                    && !lifecycle_allowed_with_pending_move_queue(request)
                    && self.mutant != CrossMutant::AllowPendingLifecycle
                {
                    n.world.lifecycle_done = true;
                } else {
                    n.world.lifecycle_running = true;
                }
            }
            CrossTargetAction::FinishLifecycle => {
                n.world.lifecycle_running = false;
                n.world.lifecycle_done = true;
            }
            CrossTargetAction::Crash => {
                n.world.cleanup_succeeded = None;
                n.world.rollback_recorded = false;
                n.world.crashed = true;
                n.world.authorization_loaded = false;
                n.world.recovering = true;
            }
            CrossTargetAction::WrongReadyIdentity => {
                n.store.wrong_ready_identity = true;
                n.store.session = StoredSession::MismatchedRunning;
            }
            CrossTargetAction::Recover => {
                let mut session = retained_source();
                session.state = match s.store.session {
                    StoredSession::SourceRunning
                    | StoredSession::DestinationRunning
                    | StoredSession::MismatchedRunning => SessionState::Running,
                    StoredSession::Stopped => SessionState::Stopped,
                    StoredSession::Closing => SessionState::Closing,
                    StoredSession::Error => SessionState::Error,
                };
                if s.store.wrong_ready_target {
                    session.target_template_id = "different-target".into();
                } else if s.store.wrong_ready_identity {
                    session.last_profile = "different-profile".into();
                }
                let plan = recover(RecoveryImage {
                    operation: Some(&op),
                    session: Some(RecoverySession::Record(&session)),
                    exact_close_intent: s.evidence.seeded_recovery.then_some(s.store.exact_close),
                });
                if s.evidence.seeded_recovery {
                    let expected_owner = if s.store.exact_close {
                        Some(MoveRecoveryOwner::Close)
                    } else if s.store.session == StoredSession::Closing {
                        Some(MoveRecoveryOwner::Move)
                    } else {
                        None
                    };
                    n.evidence.recovery_wrong_owner = plan.owner != Some(expected_owner);
                    n.evidence.recovery_checked = true;
                    n.world.recovering = false;
                    let close_owned = plan.owner == Some(Some(MoveRecoveryOwner::Close));
                    if close_owned && self.mutant != CrossMutant::MoveActsOnCloseOwned {
                        n.evidence.close_recovery_settled = true;
                        return Some(n);
                    }
                    n.evidence.close_owned_move_acted = close_owned;
                    n.world.authorization_loaded = true;
                    let mut continuation = plan.continuation;
                    if self.mutant == CrossMutant::MissingRecovery && s.store.stage == 1 {
                        continuation = Some(RecoveryContinuation::ExplicitRetry);
                    } else if self.mutant == CrossMutant::AdoptWrongDestination
                        && continuation == Some(RecoveryContinuation::ReadyDestinationMismatch)
                    {
                        continuation = Some(RecoveryContinuation::AdoptReadyDestination);
                    } else if self.mutant == CrossMutant::DropStartingRecovery
                        && s.store.stage == 3
                        && continuation == Some(RecoveryContinuation::AdoptReadyDestination)
                    {
                        continuation = Some(RecoveryContinuation::RollBackDestination);
                    }
                    n.evidence.recovery_missing = continuation.is_none()
                        || ((s.store.stage == 0 || s.store.stage == 1)
                            && continuation == Some(RecoveryContinuation::ExplicitRetry));
                    n.evidence.recovery_adopted_wrong = s.store.wrong_ready_identity
                        && continuation == Some(RecoveryContinuation::AdoptReadyDestination);
                    n.evidence.recovery_lost_ready = !s.store.wrong_ready_identity
                        && s.store.session == StoredSession::DestinationRunning
                        && matches!(s.store.stage, 2 | 3)
                        && continuation != Some(RecoveryContinuation::AdoptReadyDestination);
                    match continuation {
                        Some(RecoveryContinuation::AdoptReadyDestination) => {
                            step(&mut op, Event::DestinationReady);
                            n.store.stage = Self::stage(op.phase);
                            n.store.queue_started = op.queue_admission_started;
                            n.store.destination_owned = op.phase.destination_owns();
                            n.store.destination_owner_recorded = true;
                        }
                        Some(RecoveryContinuation::RollBackDestination) => {
                            n.world.rollback_pending = true
                        }
                        Some(
                            RecoveryContinuation::RecoverCapture
                            | RecoveryContinuation::ReadyDestinationMismatch,
                        ) => {
                            step(&mut op, Event::Failed { cancelled: false });
                            n.store.stage = Self::stage(op.phase);
                            if outcome_fails_closing_source(
                                &Self::operation(s),
                                session.state,
                                true,
                                false,
                            ) {
                                n.store.session = StoredSession::Error;
                            }
                        }
                        Some(RecoveryContinuation::ExplicitRetry) if s.store.stage < 7 => {
                            n.store.stage = 9
                        }
                        _ => {}
                    }
                    return Some(n);
                }
                if s.store.destination_owned {
                    assert_eq!(plan.entry, Some(RecoveryEntry::DestinationOwned));
                }
                if s.store.stage == 3
                    && matches!(
                        s.store.session,
                        StoredSession::DestinationRunning | StoredSession::MismatchedRunning
                    )
                {
                    if s.store.wrong_ready_identity {
                        assert_eq!(
                            plan.continuation,
                            Some(RecoveryContinuation::ReadyDestinationMismatch)
                        );
                        n.store.stage = 9;
                    } else {
                        assert_eq!(
                            plan.continuation,
                            Some(RecoveryContinuation::AdoptReadyDestination)
                        );
                        step(&mut op, Event::DestinationReady);
                        n.store.queue_started = op.queue_admission_started;
                        n.store.destination_owned = op.phase.destination_owns();
                        n.store.destination_owner_recorded =
                            self.mutant != CrossMutant::SplitOwnershipCommit;
                        n.store.stage = if destination_queue_may_continue(&op) {
                            Self::stage(op.phase)
                        } else {
                            9
                        };
                    }
                } else if matches!(s.store.stage, 2 | 3) {
                    assert_eq!(
                        plan.continuation,
                        Some(RecoveryContinuation::RollBackDestination)
                    );
                    n.evidence.recovered_starting_before_ready =
                        s.store.stage == 3 && !s.world.destination_running;
                    if self.mutant == CrossMutant::AdoptUnrecordedDestination
                        && s.world.destination_alive
                    {
                        step(&mut op, Event::DestinationReady);
                        n.store.destination_owned = true;
                        n.store.destination_owner_recorded = true;
                        n.store.queue_started = op.queue_admission_started;
                        n.store.stage = Self::stage(op.phase);
                    } else {
                        n.world.rollback_pending = true;
                    }
                }
                n.world.authorization_loaded = true;
                n.world.recovering = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "close_owned_skips_move_continuation",
                |_, s: &CrossTargetState| !s.evidence.close_owned_move_acted,
            ),
            Property::sometimes("close_owned_recovery_settles", |_, s: &CrossTargetState| {
                s.evidence.close_recovery_settled
            }),
            Property::always(
                "recovery_owner_matches_durable_image",
                |_, s: &CrossTargetState| !s.evidence.recovery_wrong_owner,
            ),
            Property::always("every_phase_has_continuation", |_, s: &CrossTargetState| {
                !s.evidence.recovery_missing
            }),
            Property::always(
                "wrong_destination_not_adopted",
                |_, s: &CrossTargetState| !s.evidence.recovery_adopted_wrong,
            ),
            Property::always("ready_destination_adopted", |_, s: &CrossTargetState| {
                !s.evidence.recovery_lost_ready
            }),
            Property::always(
                "capture_uses_accepted_operation_consent_and_origin",
                |_, s: &CrossTargetState| !s.evidence.unauthorized_capture,
            ),
            Property::always(
                "capture_after_crash_uses_accepted_authorization",
                |_, s: &CrossTargetState| !s.evidence.unauthorized_after_crash,
            ),
            Property::always(
                "operation_and_session_have_one_owner",
                |_, s: &CrossTargetState| {
                    !s.store.destination_owned || s.store.destination_owner_recorded
                },
            ),
            Property::sometimes(
                "unrecorded_live_destination_waits_for_teardown",
                |_, s: &CrossTargetState| {
                    s.world.rollback_pending
                        && s.world.destination_alive
                        && s.store.session == StoredSession::Stopped
                },
            ),
            Property::always(
                "ownership_has_durable_destination",
                |_, s: &CrossTargetState| {
                    !s.store.destination_owned
                        || s.store.session == StoredSession::DestinationRunning
                },
            ),
            Property::sometimes(
                "recovered_starting_before_ready",
                |_, s: &CrossTargetState| s.evidence.recovered_starting_before_ready,
            ),
            Property::always(
                "destroy_never_cancels_committed_move",
                |_, s: &CrossTargetState| !s.evidence.preempted_committed,
            ),
            Property::always(
                "destroy_cancels_uncommitted_move",
                |_, s: &CrossTargetState| !s.evidence.missed_uncommitted_preemption,
            ),
            Property::always("accepted_stop_retains_owner", |_, s: &CrossTargetState| {
                !s.evidence.lookup_lost_owner
            }),
            Property::always(
                "booting_destination_not_superseded",
                |_, s: &CrossTargetState| !s.evidence.superseded_booting_destination,
            ),
            Property::always(
                "handback_invalidates_quota_preflight",
                |_, s: &CrossTargetState| !s.evidence.stale_quota_preflight,
            ),
            Property::always("child_handback_is_preserved", |_, s: &CrossTargetState| {
                !s.evidence.handback_lost
            }),
            Property::always("lifecycle_owner_is_exclusive", |_, s: &CrossTargetState| {
                !s.world.lifecycle_running || s.store.stage >= 7
            }),
            Property::always(
                "pending_queue_blocks_disallowed_lifecycle",
                |_, s: &CrossTargetState| {
                    !s.world.lifecycle_running
                        || !s.store.queue_started
                        || s.store.queue_finished
                        || s.world
                            .lifecycle_waiting
                            .is_some_and(lifecycle_allowed_with_pending_move_queue)
                },
            ),
            Property::always(
                "source_never_restarts_while_destination_alive",
                |_, s: &CrossTargetState| !(s.world.source_running && s.world.destination_alive),
            ),
            Property::always("one_harness", |_, s: &CrossTargetState| {
                !(s.world.source_running && s.world.destination_running)
            }),
            Property::always("post_commit_source_stopped", |_, s: &CrossTargetState| {
                !s.store.destination_owned || !s.world.source_running
            }),
            Property::always(
                "settled_cross_cancel_not_closing",
                |_, s: &CrossTargetState| {
                    !(s.store.stage == 8 && s.store.session == StoredSession::Closing)
                },
            ),
            Property::always(
                "crash_never_observes_cross_settled_cancel_closing",
                |_, s: &CrossTargetState| {
                    !(s.world.crashed
                        && s.store.stage == 8
                        && s.store.session == StoredSession::Closing)
                },
            ),
            Property::always("safe_rollback", |_, s: &CrossTargetState| {
                !s.evidence.restarted_without_teardown
                    && (!s.world.source_restarted
                        || (s.world.destination_teardown == TeardownState::Confirmed
                            && !s.world.destination_alive))
            }),
            Property::always(
                "sealed_source_allows_policy_change",
                |_, s: &CrossTargetState| !s.evidence.policy_retry_refused,
            ),
            Property::always("locked_destination_unchanged", |_, s: &CrossTargetState| {
                !s.evidence.changed_destination
            }),
            Property::always("queue_stays_on_one_store", |_, s: &CrossTargetState| {
                s.world.queue_store_mask.count_ones() <= 1
            }),
            Property::always(
                "completed_queue_has_one_store",
                |_, s: &CrossTargetState| {
                    s.store.stage != 7 || s.world.queue_store_mask.count_ones() == 1
                },
            ),
            Property::always("locked_queue_unchanged", |_, s: &CrossTargetState| {
                !s.evidence.changed_queue
            }),
            Property::always("terminal_is_settled", |model, s: &CrossTargetState| {
                !crate::model_check::is_terminal(model, s)
                    || s.evidence.close_recovery_settled
                    || (matches!(s.store.stage, 7..=9)
                        && (s.world.lifecycle_waiting.is_none() || s.world.lifecycle_done))
            }),
        ]
    }
}
#[test]
fn cross_target_recovery_and_lifecycle_composition() {
    let model = CrossTargetModel {
        mutant: CrossMutant::None,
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

// In-place reload with a worker-owned hold, a controller fence, a changed
// relay store after worker recreation, and lost hold/release replies.
#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
enum InPlaceIdentity {
    Source,
    Destination,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct InPlaceStore {
    stage: u8, // unfenced, held, committed, handoff, releasing, completed, retry
    queue_started: bool,
    durable_identity: InPlaceIdentity,
    fence_new: bool,
    cancelled: bool,
    closing: bool,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct InPlaceWorld {
    hold: bool,
    foreign_hold: bool,
    worker_alive: bool,
    worker_death_seen: bool,
    reachable: bool,
    partition_seen: bool,
    worker_reloaded: bool,
    worker_failed: bool,
    worker_identity: InPlaceIdentity,
    new_store: bool,
    hold_ack_lost: bool,
    release_ack_lost: bool,
    recovering: bool,
    crashed: bool,
    crashed_after_reload: bool,
    cleanup_failure_seen: bool,
    child_admission_closed: bool,
    restart_waiting: bool,
    restart_seen: bool,
    restart_done: bool,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct InPlaceEvidence {
    foreign_hold_released: bool,
    failed_reload_accepted: bool,
    changed_store_reconciled: bool,
    unfenced_cancel_settled: bool,
    settled_with_own_hold: bool,
    lost_committed_outcome: bool,
    release_reversed: bool,
    retirement_lost_queue_boundary: bool,
    resume_attempted: bool,
    resume_cancelled_queue: bool,
    resume_cancelled_reload: bool,
}

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct InPlaceState {
    store: InPlaceStore,
    world: InPlaceWorld,
    evidence: InPlaceEvidence,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum InPlaceAction {
    WorkerDies,
    RetireDeadWorker,
    ExplicitResume,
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
    ForeignHoldAppears,
    CleanupFailureObserved,
    Recover,
    EnterClosing,
    CancelUnfenced,
    SettleUnfenced,
    FinishClosingDisposition,
    Cancel,
    Restart,
    FinishRestart,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum InPlaceMutant {
    None,
    PromoteFailedReload,
    SkipReopen,
    LoseRecreatedDestination,
    OmitClosingDisposition,
    SplitClosingTransaction,
    CancelOverridesRelease,
    LeaveFailedHold,
    DropRetirementBoundary,
    ResumeIgnoresOwnership,
    ReleaseForeignHold,
}
struct InPlaceModel {
    mutant: InPlaceMutant,
    operation_id: &'static str,
}
impl InPlaceModel {
    fn operation(&self, s: &InPlaceState) -> crate::state::MoveOperation {
        use crate::state::{InPlaceMoveState, MovePhase};
        let mut op = operation(self.operation_id);
        op.in_place = true;
        op.in_place_state = InPlaceMoveState::Unfenced;
        if (1..=4).contains(&s.store.stage) {
            op.in_place_state
                .fence_dispatch(if s.store.fence_new { "new" } else { "old" }.into());
        }
        if (2..=4).contains(&s.store.stage) {
            step(&mut op, Event::ReloadCommitted);
        }
        if (3..=4).contains(&s.store.stage) {
            step(&mut op, Event::HandoffInstalled);
        }
        op.phase = if s.store.stage == 4 {
            MovePhase::DispatchReleased
        } else if s.store.stage == 5 {
            MovePhase::Completed
        } else if s.store.stage == 8 {
            MovePhase::Failed
        } else {
            MovePhase::Capturing
        };
        op.queue_admission_started = s.store.queue_started;
        op.cancellation_requested = s.store.cancelled;
        op
    }
    fn hold(&self, s: &InPlaceState) -> Option<crate::relay::InPlaceMoveHold> {
        s.world.hold.then(|| crate::relay::InPlaceMoveHold {
            operation_id: if s.world.foreign_hold {
                "unrelated"
            } else {
                self.operation_id
            }
            .into(),
            captured_pending_command_ids: vec!["queued".into()],
            harness_restarted: s.world.worker_reloaded,
            reload_phase: if s.world.worker_failed {
                Some(crate::relay::InPlaceReloadPhase::FailedAfterCommit {
                    message: "failed".into(),
                })
            } else {
                s.world
                    .worker_reloaded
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
            store: InPlaceStore {
                stage: 0,
                queue_started: false,
                durable_identity: InPlaceIdentity::Source,
                fence_new: false,
                cancelled: false,
                closing: false,
            },
            world: InPlaceWorld {
                hold: false,
                foreign_hold: false,
                worker_alive: true,
                worker_death_seen: false,
                reachable: true,
                partition_seen: false,
                worker_reloaded: false,
                worker_failed: false,
                worker_identity: InPlaceIdentity::Source,
                new_store: false,
                hold_ack_lost: false,
                release_ack_lost: false,
                recovering: false,
                crashed: false,
                crashed_after_reload: false,
                cleanup_failure_seen: false,
                child_admission_closed: false,
                restart_waiting: false,
                restart_seen: false,
                restart_done: false,
            },
            evidence: InPlaceEvidence {
                foreign_hold_released: false,
                failed_reload_accepted: false,
                changed_store_reconciled: false,
                unfenced_cancel_settled: false,
                settled_with_own_hold: false,
                lost_committed_outcome: false,
                release_reversed: false,
                retirement_lost_queue_boundary: false,
                resume_attempted: false,
                resume_cancelled_queue: false,
                resume_cancelled_reload: false,
            },
        }]
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if s.store.stage == 0 && !s.world.hold && s.store.closing && !s.store.cancelled {
            actions.push(InPlaceAction::CancelUnfenced);
            return;
        }
        if s.store.stage == 0 && !s.world.hold && s.store.closing && s.store.cancelled {
            actions.push(InPlaceAction::SettleUnfenced);
            return;
        }
        if s.store.stage == 6
            && s.store.closing
            && self.mutant == InPlaceMutant::SplitClosingTransaction
            && !s.world.crashed
        {
            actions.push(InPlaceAction::Crash);
            actions.push(InPlaceAction::FinishClosingDisposition);
        }
        if !s.world.worker_alive && !matches!(s.store.stage, 5 | 6) {
            actions.push(InPlaceAction::RetireDeadWorker);
            actions.push(InPlaceAction::RestartSameStore);
            if !s.world.new_store {
                actions.push(InPlaceAction::RestartRecreatedStore);
            }
            return;
        }
        if !s.world.reachable {
            actions.push(InPlaceAction::Reachable);
        }
        if s.world.recovering {
            if s.world.new_store
                && s.world.crashed_after_reload
                && !s.world.cleanup_failure_seen
                && !s.world.hold
                && (1..4).contains(&s.store.stage)
            {
                actions.push(InPlaceAction::CleanupFailureObserved);
            }
            if s.world.new_store
                && !s.store.fence_new
                && (1..4).contains(&s.store.stage)
                && !s.world.hold
            {
                actions.push(InPlaceAction::ForeignHoldAppears);
            }
            if s.world.reachable {
                actions.push(InPlaceAction::Recover);
            }
            if !s.world.new_store {
                actions.push(InPlaceAction::RecreateStore);
            }
            return;
        }
        if !s.world.worker_death_seen && s.store.stage < 5 {
            actions.push(InPlaceAction::WorkerDies);
        }
        if !s.world.partition_seen && s.store.stage < 5 {
            actions.push(InPlaceAction::Unreachable);
        }
        if !s.world.crashed && (s.store.stage < 5 || s.store.stage == 8) {
            actions.push(InPlaceAction::Crash);
        }
        if matches!(s.store.stage, 1 | 4)
            && !s.evidence.resume_attempted
            && !s.world.crashed
            && !s.world.worker_death_seen
            && !s.world.restart_seen
            && !s.world.partition_seen
            && !s.store.cancelled
        {
            actions.push(InPlaceAction::ExplicitResume);
        }
        if !s.world.restart_seen && s.store.stage < 5 {
            actions.push(InPlaceAction::Restart);
        }
        if s.store.stage == 4 && !s.store.cancelled {
            actions.push(InPlaceAction::Cancel);
        }
        if s.world.restart_waiting && !s.world.restart_done && matches!(s.store.stage, 5 | 6) {
            actions.push(InPlaceAction::FinishRestart);
        }
        if !s.world.reachable {
            return;
        }
        match s.store.stage {
            0 if !s.world.hold => {
                if !s.store.closing && !s.store.cancelled {
                    actions.push(InPlaceAction::EnterClosing);
                }
                actions.push(InPlaceAction::Acquire);
                actions.push(InPlaceAction::AcquireAckLost);
            }
            0 if s.world.hold_ack_lost => actions.push(InPlaceAction::ReconcileHoldAck),
            0 => actions.push(InPlaceAction::RecordHold),
            1 if !s.world.worker_reloaded && !s.world.worker_failed => {
                actions.push(InPlaceAction::ReloadWorker);
                actions.push(InPlaceAction::ReloadWorkerFailed);
            }
            1 => actions.push(InPlaceAction::RecordReload),
            2 => actions.push(InPlaceAction::Handoff),
            3 => actions.push(InPlaceAction::BeginRelease),
            4 => {
                actions.push(InPlaceAction::Release);
                if !s.world.release_ack_lost && s.world.hold {
                    actions.push(InPlaceAction::ReleaseAckLost);
                }
            }
            8 => {
                actions.push(InPlaceAction::ReleaseFailedHold);
                if !s.world.release_ack_lost && s.world.hold {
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
                n.world.worker_alive = false;
                n.world.worker_death_seen = true;
                n.world.recovering = true;
            }
            InPlaceAction::RetireDeadWorker => {
                if may_retire_dead_in_place(&op) {
                    let protected = op.phase == crate::state::MovePhase::DispatchReleased
                        || op.queue_admission_started;
                    step(&mut op, Event::FenceAborted);
                    if self.mutant == InPlaceMutant::DropRetirementBoundary {
                        op.phase = crate::state::MovePhase::Capturing;
                        op.queue_admission_started = false;
                    }
                    step(
                        &mut op,
                        Event::DeadInPlaceRetired {
                            reason: "worker lost",
                        },
                    );
                    n.evidence.retirement_lost_queue_boundary =
                        protected && op.phase == crate::state::MovePhase::Cancelled;
                    n.store.stage = if op.phase == crate::state::MovePhase::Completed {
                        5
                    } else {
                        6
                    };
                    n.world.hold = false;
                    n.world.child_admission_closed = false;
                    n.world.recovering = false;
                    n.world.reachable = true;
                }
            }
            InPlaceAction::ExplicitResume => {
                let queue_protected = op.queue_admission_started;
                let reload_protected = op.awaits_worker_reload();
                if may_retire_after_explicit_resume(&op)
                    || self.mutant == InPlaceMutant::ResumeIgnoresOwnership
                {
                    step(&mut op, Event::ExplicitResumeRetired);
                    n.evidence.resume_cancelled_queue =
                        queue_protected && op.phase == crate::state::MovePhase::Cancelled;
                    n.evidence.resume_cancelled_reload =
                        reload_protected && op.phase == crate::state::MovePhase::Cancelled;
                    n.store.stage = 6;
                }
                n.evidence.resume_attempted = true;
            }
            InPlaceAction::RestartSameStore => n.world.worker_alive = true,
            InPlaceAction::RestartRecreatedStore => {
                n.world.worker_alive = true;
                n.world.new_store = true;
                n.world.hold = false;
                n.world.foreign_hold = false;
                n.world.hold_ack_lost = false;
                n.world.worker_reloaded = false;
                n.world.worker_failed = false;
                n.world.worker_identity = InPlaceIdentity::Source;
            }
            InPlaceAction::Unreachable => {
                n.world.reachable = false;
                n.world.partition_seen = true;
            }
            InPlaceAction::Reachable => n.world.reachable = true,
            InPlaceAction::Acquire | InPlaceAction::AcquireAckLost => {
                n.world.hold = true;
                n.world.child_admission_closed = true;
                n.world.hold_ack_lost = action == InPlaceAction::AcquireAckLost;
            }
            InPlaceAction::ReconcileHoldAck => {
                assert_eq!(
                    classify_orphaned_in_place_move_hold(&self.hold(s).unwrap(), Some(&op)),
                    OrphanedInPlaceMoveHoldAction::OwnedByActiveMove
                );
                n.world.hold_ack_lost = false;
            }
            InPlaceAction::RecordHold => {
                step(
                    &mut op,
                    Event::FenceEstablished {
                        store_id: if s.world.new_store { "new" } else { "old" },
                    },
                );
                n.store.fence_new = s.world.new_store;
                n.store.stage = u8::from(op.in_place_state.is_fenced());
            }
            InPlaceAction::ReloadWorker => {
                n.world.worker_reloaded = true;
                n.world.worker_identity = InPlaceIdentity::Destination;
            }
            InPlaceAction::ReloadWorkerFailed => {
                n.world.worker_failed = true;
                n.world.worker_identity = InPlaceIdentity::Destination;
            }
            InPlaceAction::RecordReload => {
                let hold = self.hold(s);
                let observed = reload_reconciliation(&op, hold.as_ref());
                let observed = if self.mutant == InPlaceMutant::PromoteFailedReload
                    && matches!(observed, ReloadReconciliation::FailedAfterCommit(_))
                {
                    ReloadReconciliation::Started
                } else {
                    observed
                };
                match observed {
                    ReloadReconciliation::Started => {
                        n.evidence.failed_reload_accepted = s.world.worker_failed;
                        step(&mut op, Event::ReloadCommitted);
                        n.store.durable_identity = InPlaceIdentity::Destination;
                        n.store.stage = if op.in_place_state.destination_committed() {
                            2
                        } else {
                            7
                        };
                    }
                    ReloadReconciliation::FailedAfterCommit(_) => {
                        n.store.durable_identity = InPlaceIdentity::Destination;
                        step(&mut op, Event::ReloadFailedAfterCommit);
                        n.store.stage = if op.phase == crate::state::MovePhase::Failed
                            && !op.in_place_state.is_fenced()
                        {
                            8
                        } else {
                            7
                        };
                    }
                    _ => {
                        if reconciliation_reopens_child_admission(true, false)
                            && self.mutant != InPlaceMutant::SkipReopen
                        {
                            n.world.child_admission_closed = false;
                        }
                        n.store.stage = 6;
                    }
                }
            }
            InPlaceAction::ReleaseFailedHold | InPlaceAction::ReleaseFailedHoldAckLost => {
                if let Some(hold) = self.hold(s) {
                    assert!(matches!(
                        classify_orphaned_in_place_move_hold(&hold, Some(&op)),
                        OrphanedInPlaceMoveHoldAction::Release { .. }
                    ));
                    if self.mutant != InPlaceMutant::LeaveFailedHold {
                        n.world.hold = false;
                    }
                }
                if action == InPlaceAction::ReleaseFailedHoldAckLost {
                    n.world.release_ack_lost = true;
                } else {
                    if reconciliation_reopens_child_admission(true, false)
                        && self.mutant != InPlaceMutant::SkipReopen
                    {
                        n.world.child_admission_closed = false;
                    }
                    n.store.stage = 6;
                }
            }
            InPlaceAction::Handoff => {
                step(&mut op, Event::HandoffInstalled);
                n.store.stage = if op.in_place_state.handoff_complete() {
                    3
                } else {
                    7
                };
            }
            InPlaceAction::BeginRelease => {
                step(&mut op, Event::DispatchReleaseStarted);
                n.store.queue_started = op.queue_admission_started;
                n.store.stage = if op.phase == crate::state::MovePhase::DispatchReleased {
                    4
                } else {
                    7
                };
            }
            InPlaceAction::Release | InPlaceAction::ReleaseAckLost => {
                let hold = self.hold(s);
                let store = if s.world.new_store { "new" } else { "old" };
                let release = dispatch_release_store(
                    op.in_place_state.expected_store_id(),
                    Some(store),
                    hold.as_ref(),
                    &op.operation_id,
                );
                if release.is_some() {
                    n.world.hold = false;
                }
                if action == InPlaceAction::ReleaseAckLost {
                    n.world.release_ack_lost = true;
                } else {
                    step(&mut op, Event::DispatchReleaseCompleted);
                    n.store.stage = if op.phase == crate::state::MovePhase::Completed
                        && op.queue_admission_finished
                        && op.in_place_state == crate::state::InPlaceMoveState::SettledOnDestination
                    {
                        5
                    } else {
                        7
                    };
                    n.world.child_admission_closed = false;
                    n.evidence.settled_with_own_hold = n.world.hold;
                }
            }
            InPlaceAction::Crash => {
                n.world.crashed_after_reload =
                    s.store.durable_identity == InPlaceIdentity::Destination;
                n.world.crashed = true;
                n.world.recovering = true;
            }
            InPlaceAction::RecreateStore => {
                n.world.new_store = true;
                n.world.hold = false;
                n.world.foreign_hold = false;
                n.world.hold_ack_lost = false;
                n.world.worker_reloaded = false;
                n.world.worker_failed = false;
                n.world.worker_identity = InPlaceIdentity::Source;
            }
            InPlaceAction::ForeignHoldAppears => {
                n.world.hold = true;
                n.world.foreign_hold = true;
                n.world.child_admission_closed = true;
            }
            InPlaceAction::CleanupFailureObserved => {
                n.world.cleanup_failure_seen = true;
            }
            InPlaceAction::Recover => {
                if s.world.new_store && !s.store.fence_new && (1..4).contains(&s.store.stage) {
                    let store = hold_release_store(
                        if self.mutant == InPlaceMutant::ReleaseForeignHold && s.world.foreign_hold
                        {
                            "unrelated"
                        } else {
                            &op.operation_id
                        },
                        op.in_place_state.expected_store_id().unwrap(),
                        Some("new"),
                        self.hold(s).as_ref(),
                    );
                    if store == HoldReleaseStore::ForeignHold {
                        n.store.stage = 7; // explicit retry: the successor owns the live hold
                        n.world.recovering = false;
                        return Some(n);
                    }
                    if s.world.foreign_hold && matches!(store, HoldReleaseStore::Store(Some(_))) {
                        n.evidence.foreign_hold_released = true;
                        n.world.hold = false;
                    }
                    let observed = reload_reconciliation(&op, self.hold(s).as_ref());
                    if s.store.durable_identity == InPlaceIdentity::Destination {
                        assert!(matches!(
                            observed,
                            ReloadReconciliation::Started | ReloadReconciliation::InspectLaunch
                        ));
                        if self.mutant == InPlaceMutant::LoseRecreatedDestination
                            && s.world.cleanup_failure_seen
                            && s.world.crashed_after_reload
                        {
                            n.store.durable_identity = InPlaceIdentity::Source;
                        }
                    }
                    if reconciliation_reopens_child_admission(true, false)
                        && self.mutant != InPlaceMutant::SkipReopen
                    {
                        n.world.child_admission_closed = false;
                    }
                    n.evidence.changed_store_reconciled = true;
                    n.store.stage = 6;
                } else if s.store.stage == 4 {
                    let recovery = recover(RecoveryImage {
                        operation: Some(&op),
                        session: Some(RecoverySession::State(SessionState::Running)),
                        exact_close_intent: None,
                    })
                    .in_place;
                    let recovery = if self.mutant == InPlaceMutant::CancelOverridesRelease
                        && s.store.cancelled
                    {
                        Some(InPlaceRecovery::ReconcileCancellation)
                    } else {
                        recovery
                    };
                    n.evidence.release_reversed =
                        recovery != Some(InPlaceRecovery::ReleaseDispatch);
                } else if s.store.stage == 0 && s.world.hold {
                    assert_eq!(
                        classify_orphaned_in_place_move_hold(&self.hold(s).unwrap(), Some(&op)),
                        OrphanedInPlaceMoveHoldAction::OwnedByActiveMove
                    );
                }
                n.world.recovering = false;
            }
            InPlaceAction::EnterClosing => n.store.closing = true,
            InPlaceAction::CancelUnfenced => {
                step(&mut op, Event::CancellationRequested);
                n.store.cancelled = op.cancellation_requested;
            }
            InPlaceAction::SettleUnfenced => {
                let mut session = retained_source();
                session.state = SessionState::Closing;
                session.target = Some(Box::new(crate::state::TargetLocator::LocalBare {
                    worker_root: "/source".into(),
                }));
                if unfenced_cancel_reopen_state(true, Some(&session)).is_some()
                    && self.mutant != InPlaceMutant::SkipReopen
                {
                    n.world.child_admission_closed = false;
                }
                let mut outcome = op.clone();
                if self.mutant == InPlaceMutant::OmitClosingDisposition {
                    outcome.in_place = false;
                }
                let clear_closing =
                    outcome_fails_closing_source(&outcome, SessionState::Closing, true, false);
                step(&mut op, Event::UnfencedCancellationSettled);
                n.evidence.unfenced_cancel_settled = true;
                n.store.stage = if op.phase == crate::state::MovePhase::Cancelled {
                    6
                } else {
                    7
                };
                if clear_closing && self.mutant != InPlaceMutant::SplitClosingTransaction {
                    n.store.closing = false;
                }
            }
            InPlaceAction::FinishClosingDisposition => n.store.closing = false,
            InPlaceAction::Cancel => {
                let phase = serde_json::to_value(op.phase).unwrap();
                if cancellation_is_recordable(
                    phase.as_str().unwrap(),
                    true,
                    op.in_place_state.is_fenced(),
                ) {
                    step(&mut op, Event::CancellationRequested);
                    n.store.cancelled = op.cancellation_requested;
                }
            }
            InPlaceAction::Restart => {
                n.world.restart_seen = true;
                n.world.restart_waiting = admit(AdmissionInput {
                    request: LifecycleRequest::Restart,
                    identical: false,
                    person: true,
                    first: true,
                    active_automatic: false,
                    active_committed: true,
                }) == ContendedAdmission::Wait;
            }
            InPlaceAction::FinishRestart => n.world.restart_done = true,
        }
        n.evidence.lost_committed_outcome |= s.store.durable_identity
            == InPlaceIdentity::Destination
            && n.store.durable_identity != InPlaceIdentity::Destination;
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("foreign_hold_not_released", |_, s: &InPlaceState| {
                !s.evidence.foreign_hold_released
            }),
            Property::always(
                "dead_worker_preserves_queue_boundary",
                |_, s: &InPlaceState| !s.evidence.retirement_lost_queue_boundary,
            ),
            Property::always("resume_preserves_admitted_queue", |_, s: &InPlaceState| {
                !s.evidence.resume_cancelled_queue
            }),
            Property::always("resume_preserves_fenced_reload", |_, s: &InPlaceState| {
                !s.evidence.resume_cancelled_reload
            }),
            Property::always("resume_preserves_owned_move", |_, s: &InPlaceState| {
                !s.evidence.resume_cancelled_queue && !s.evidence.resume_cancelled_reload
            }),
            Property::always("settled_cancel_not_closing", |_, s: &InPlaceState| {
                !(s.store.stage == 6 && s.store.cancelled && s.store.closing)
            }),
            Property::always(
                "crash_never_observes_settled_cancel_closing",
                |_, s: &InPlaceState| {
                    !(s.world.crashed && s.store.stage == 6 && s.store.cancelled && s.store.closing)
                },
            ),
            Property::always("dispatch_commit_finishes_forward", |_, s: &InPlaceState| {
                !s.evidence.release_reversed
            }),
            Property::always(
                "unfenced_cancel_reopens_child_admission",
                |_, s: &InPlaceState| {
                    !s.evidence.unfenced_cancel_settled || !s.world.child_admission_closed
                },
            ),
            Property::always("failed_reload_hold_settles", |_, s: &InPlaceState| {
                s.store.stage != 6 || !s.world.hold
            }),
            Property::always(
                "own_hold_not_left_after_completion",
                |_, s: &InPlaceState| !s.evidence.settled_with_own_hold,
            ),
            Property::always(
                "failed_reload_not_promoted_to_started",
                |_, s: &InPlaceState| !s.evidence.failed_reload_accepted,
            ),
            Property::always(
                "worker_reload_reports_destination_identity",
                |_, s: &InPlaceState| {
                    !(s.world.worker_reloaded || s.world.worker_failed)
                        || s.world.worker_identity == InPlaceIdentity::Destination
                },
            ),
            Property::sometimes(
                "committed_reload_survives_crash_recreation_and_cleanup_failure",
                |_, s: &InPlaceState| {
                    s.store.durable_identity == InPlaceIdentity::Destination
                        && s.world.crashed_after_reload
                        && s.world.new_store
                        && s.world.cleanup_failure_seen
                        && s.evidence.changed_store_reconciled
                },
            ),
            Property::always("committed_reload_not_reverted", |_, s: &InPlaceState| {
                !s.evidence.lost_committed_outcome
            }),
            Property::always("child_admission_not_left_closed", |_, s: &InPlaceState| {
                !matches!(s.store.stage, 5 | 6) || !s.world.child_admission_closed
            }),
            Property::always(
                "changed_store_reconciliation_reopens_admission",
                |_, s: &InPlaceState| {
                    !s.evidence.changed_store_reconciled || !s.world.child_admission_closed
                },
            ),
            Property::always(
                "recreated_store_child_admission_reopened",
                |_, s: &InPlaceState| {
                    !(s.world.new_store && s.store.stage == 6 && s.world.child_admission_closed)
                },
            ),
            Property::always("terminal_is_settled", |model, s: &InPlaceState| {
                !crate::model_check::is_terminal(model, s)
                    || s.store.stage == 7
                    || (matches!(s.store.stage, 5 | 6)
                        && (!s.world.restart_waiting || s.world.restart_done))
            }),
        ]
    }
}
#[test]
fn in_place_hold_reload_and_restart_composition() {
    let model = InPlaceModel {
        mutant: InPlaceMutant::None,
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

// A successor waits for the prior durable outcome and owns its own hold and
// cancellation identity. Its worker behavior is the same in-place model.
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct SuccessorState {
    previous_completed: bool,
    retained_receipt: bool,
    replay_seen: bool,
    replay_superseded: bool,
    fresh_request_answered_by_prior_receipt: bool,
    cancelled: bool,
    close_id: u8,
    wrong_close_owner: bool,
    missed_close_owner: bool,
    repair_gate: bool,
    observe_blocked_by_move: bool,
    start_blocked_by_repair: bool,
    repair_done: bool,
    repair_released_during_successor: bool,
    repair_gate_refused: bool,
    successor_requested: bool,
    successor_started: bool,
    inplace: InPlaceState,
    stale_cancel_seen: bool,
    stale_cancel_affected_successor: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum SuccessorAction {
    CancelPrevious,
    RequestClose,
    StaleClose,
    ObserveRepair,
    ReleaseOrphanHold,
    Request,
    CompletePrevious,
    Replay,
    Start,
    InPlace(InPlaceAction),
    StaleCancel,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum SuccessorMutant {
    None,
    IgnoreCancelIdentity,
    CancelAsClose,
    IgnoreRepairGate,
    ObserveIgnoresMoveGate,
    ReuseCompletedReceipt,
}
struct SuccessorModel {
    mutant: SuccessorMutant,
}

impl SuccessorModel {
    fn successor_active(s: &SuccessorState) -> bool {
        s.successor_started && !matches!(s.inplace.store.stage, 5..=7)
    }

    fn gate(
        s: &SuccessorState,
    ) -> (
        std::sync::Arc<crate::recovery_gate::RecoveryGate>,
        Option<crate::recovery_gate::RecoveryAttempt>,
        Option<crate::recovery_gate::ForegroundAdmission>,
    ) {
        use crate::recovery_gate::{BackgroundWork, LifecycleOrigin, RecoveryGate};
        let gate = std::sync::Arc::new(RecoveryGate::default());
        let observation = s.repair_gate.then(|| {
            gate.try_start("session", BackgroundWork::WorkerObservation)
                .expect("install observation holder")
        });
        let foreground = Self::successor_active(s).then(|| {
            gate.try_enter_foreground("session", "move", LifecycleOrigin::Person)
                .expect("install Move holder")
        });
        (gate, observation, foreground)
    }
}

impl Model for SuccessorModel {
    type State = SuccessorState;
    type Action = SuccessorAction;

    fn init_states(&self) -> Vec<Self::State> {
        vec![SuccessorState {
            previous_completed: false,
            retained_receipt: false,
            replay_seen: false,
            replay_superseded: false,
            fresh_request_answered_by_prior_receipt: false,
            cancelled: false,
            close_id: 0,
            wrong_close_owner: false,
            missed_close_owner: false,
            repair_gate: false,
            observe_blocked_by_move: false,
            start_blocked_by_repair: false,
            repair_done: false,
            repair_released_during_successor: false,
            repair_gate_refused: false,
            successor_requested: false,
            successor_started: false,
            inplace: InPlaceModel {
                mutant: InPlaceMutant::None,
                operation_id: "successor",
            }
            .init_states()
            .remove(0),
            stale_cancel_seen: false,
            stale_cancel_affected_successor: false,
        }]
    }

    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !s.previous_completed && !s.cancelled {
            actions.push(SuccessorAction::CancelPrevious);
        }
        if !s.previous_completed && s.close_id == 0 {
            actions.push(SuccessorAction::RequestClose);
            actions.push(SuccessorAction::StaleClose);
        }
        let successor_active = Self::successor_active(s);
        if s.repair_gate && successor_active {
            actions.push(SuccessorAction::ReleaseOrphanHold);
            return;
        }
        if s.previous_completed
            && !s.repair_done
            && !s.repair_gate
            && !(successor_active && s.observe_blocked_by_move)
        {
            actions.push(SuccessorAction::ObserveRepair);
        }
        if s.repair_gate {
            actions.push(SuccessorAction::ReleaseOrphanHold);
        }
        if !s.successor_requested {
            actions.push(SuccessorAction::Request);
        }
        if !s.previous_completed {
            actions.push(SuccessorAction::CompletePrevious);
        }
        if s.retained_receipt && !s.replay_seen {
            actions.push(SuccessorAction::Replay);
        }
        if s.successor_requested
            && s.previous_completed
            && !s.fresh_request_answered_by_prior_receipt
            && !s.successor_started
            && !(s.repair_gate && s.start_blocked_by_repair)
        {
            actions.push(SuccessorAction::Start);
        }
        if s.successor_started {
            let mut candidates = Vec::new();
            InPlaceModel {
                mutant: InPlaceMutant::None,
                operation_id: "successor",
            }
            .actions(&s.inplace, &mut candidates);
            actions.extend(candidates.into_iter().map(SuccessorAction::InPlace));
            if !s.stale_cancel_seen && matches!(s.inplace.store.stage, 1 | 4) {
                actions.push(SuccessorAction::StaleCancel);
            }
        }
    }

    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            SuccessorAction::CancelPrevious => {
                let mut op = operation("original");
                step(&mut op, Event::CancellationRequested);
                n.cancelled = op.cancellation_requested;
            }
            SuccessorAction::RequestClose => n.close_id = 1,
            SuccessorAction::StaleClose => n.close_id = 2,
            SuccessorAction::ObserveRepair => {
                let decision = hold_repair_admission(false, false);
                n.repair_gate_refused = decision != HoldRepairAdmission::AcquireObservation;
                let (gate, _observation, _foreground) = Self::gate(s);
                let admitted = gate
                    .try_start(
                        "session",
                        crate::recovery_gate::BackgroundWork::WorkerObservation,
                    )
                    .is_ok();
                if !admitted && self.mutant != SuccessorMutant::ObserveIgnoresMoveGate {
                    n.observe_blocked_by_move = true;
                    return Some(n);
                }
                n.repair_gate = true;
                let mut orphan = operation("orphan");
                orphan.phase = crate::state::MovePhase::Failed;
                orphan.in_place_state = crate::state::InPlaceMoveState::Unfenced;
                let hold = crate::relay::InPlaceMoveHold {
                    operation_id: "orphan".into(),
                    captured_pending_command_ids: vec![],
                    harness_restarted: false,
                    reload_phase: None,
                };
                assert!(matches!(
                    classify_orphaned_in_place_move_hold(&hold, Some(&orphan)),
                    OrphanedInPlaceMoveHoldAction::Release { .. }
                ));
            }
            SuccessorAction::ReleaseOrphanHold => {
                n.repair_released_during_successor =
                    s.successor_started && !matches!(s.inplace.store.stage, 5..=7);
                n.repair_gate = false;
                n.repair_done = true;
            }
            SuccessorAction::Request => {
                if !s.previous_completed {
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
            SuccessorAction::CompletePrevious => {
                let mut op = operation("original");
                op.in_place = false;
                op.phase = crate::state::MovePhase::QueueAdmitted;
                step(&mut op, Event::Completed);
                n.previous_completed = op.phase == crate::state::MovePhase::Completed;
                n.retained_receipt = n.previous_completed;
            }
            SuccessorAction::Replay => {
                n.replay_superseded =
                    completed_receipt_is_superseded(false, false, true, true, false);
                n.replay_seen = true;
            }
            SuccessorAction::Start => {
                let (gate, _observation, _foreground) = Self::gate(s);
                let admitted = gate
                    .try_enter_foreground(
                        "session",
                        "move",
                        crate::recovery_gate::LifecycleOrigin::Person,
                    )
                    .is_ok();
                if !admitted && self.mutant != SuccessorMutant::IgnoreRepairGate {
                    n.start_blocked_by_repair = true;
                    return Some(n);
                }
                let superseded = completed_receipt_is_superseded(false, true, true, true, false)
                    && self.mutant != SuccessorMutant::ReuseCompletedReceipt;
                if s.retained_receipt && !superseded {
                    n.fresh_request_answered_by_prior_receipt = true;
                    return Some(n);
                }
                n.retained_receipt = false;
                let close_id = match s.close_id {
                    1 => Some("original"),
                    2 => Some("prior"),
                    _ => None,
                };
                for row_id in ["original", "successor"] {
                    let exact = exact_move_close_intent("original", row_id, close_id);
                    let expected_exact = row_id == "original" && close_id == Some("original");
                    let owner = move_recovery_owner(
                        Some(SessionState::Closing),
                        exact || (self.mutant == SuccessorMutant::CancelAsClose && s.cancelled),
                    );
                    n.wrong_close_owner |=
                        owner == Some(MoveRecoveryOwner::Close) && !expected_exact;
                    n.missed_close_owner |=
                        owner != Some(MoveRecoveryOwner::Close) && expected_exact;
                }
                n.close_id = 0;
                n.cancelled = false;
                n.successor_started = true;
            }
            SuccessorAction::InPlace(action) => {
                n.inplace = InPlaceModel {
                    mutant: InPlaceMutant::None,
                    operation_id: "successor",
                }
                .next_state(&s.inplace, action)?;
            }
            SuccessorAction::StaleCancel => {
                let selected =
                    select_cancel_target(None, Some(Some("original")), Some("successor"));
                assert_eq!(selected, CancelTarget::Operation("original"));
                let op = InPlaceModel {
                    mutant: InPlaceMutant::None,
                    operation_id: "successor",
                }
                .operation(&s.inplace);
                let target = if self.mutant == SuccessorMutant::IgnoreCancelIdentity {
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
            Property::always("move_and_repair_never_overlap", |_, s: &SuccessorState| {
                !(s.repair_gate && Self::successor_active(s))
            }),
            Property::sometimes(
                "observation_refused_during_move",
                |_, s: &SuccessorState| s.observe_blocked_by_move,
            ),
            Property::sometimes(
                "move_refused_during_observation",
                |_, s: &SuccessorState| s.start_blocked_by_repair,
            ),
            Property::always(
                "fresh_request_never_reuses_completed_receipt",
                |_, s: &SuccessorState| !s.fresh_request_answered_by_prior_receipt,
            ),
            Property::always(
                "same_key_replay_keeps_completed_receipt",
                |_, s: &SuccessorState| !s.replay_superseded,
            ),
            Property::sometimes("same_key_replay_is_exercised", |_, s: &SuccessorState| {
                s.replay_seen
            }),
            Property::always("eligible_repair_acquires_gate", |_, s: &SuccessorState| {
                !s.repair_gate_refused
            }),
            Property::always(
                "hold_repair_respects_lifecycle_owner",
                |_, s: &SuccessorState| !s.repair_released_during_successor,
            ),
            Property::always("cancel_is_not_close_authority", |_, s: &SuccessorState| {
                !s.wrong_close_owner
            }),
            Property::always("matching_close_keeps_authority", |_, s: &SuccessorState| {
                !s.missed_close_owner
            }),
            Property::always(
                "successor_waits_for_previous_owner",
                |_, s: &SuccessorState| !s.successor_started || s.previous_completed,
            ),
            Property::always(
                "stale_cancel_does_not_affect_successor",
                |_, s: &SuccessorState| !s.stale_cancel_affected_successor,
            ),
            Property::always("successor_hold_released", |_, s: &SuccessorState| {
                !s.inplace.evidence.settled_with_own_hold
            }),
            Property::sometimes(
                "successor_receives_stale_cancel",
                |_, s: &SuccessorState| s.successor_started && s.stale_cancel_seen,
            ),
            Property::always("terminal_is_settled", |model, s: &SuccessorState| {
                !crate::model_check::is_terminal(model, s)
                    || (s.repair_done
                        && s.successor_started
                        && (s.inplace.store.stage == 7
                            || (matches!(s.inplace.store.stage, 5 | 6)
                                && (!s.inplace.world.restart_waiting
                                    || s.inplace.world.restart_done))))
            }),
        ]
    }
}

#[test]
fn cross_target_move_then_in_place_successor_model() {
    let model = SuccessorModel {
        mutant: SuccessorMutant::None,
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

// Each mutant changes one production decision and must produce its named trace.
macro_rules! cross_mutants {
    ($($name:ident : $variant:ident => [$($property:literal),+]);* $(;)?) => {$ (
        #[test] fn $name() {
            let mutant = CrossMutant::$variant;
            let depth = match mutant {
                CrossMutant::MissingRecovery | CrossMutant::AdoptWrongDestination | CrossMutant::DropStartingRecovery => 4,
                CrossMutant::IgnoreHandbackPreflight | CrossMutant::DropAcceptedStopOwner => 4,
                CrossMutant::CaptureObserved | CrossMutant::DropNoOrigin | CrossMutant::SplitCancellationDisposition => 8,
                CrossMutant::TeardownCleanup | CrossMutant::TeardownTarget | CrossMutant::TeardownHealth | CrossMutant::SealedPolicy | CrossMutant::SupersedeBootingDestination => 10,
                CrossMutant::AdoptUnrecordedDestination | CrossMutant::SplitOwnershipCommit => 12,
                CrossMutant::OmitQueueLock | CrossMutant::UnlockDestination | CrossMutant::AllowPendingLifecycle | CrossMutant::RetryDefaultQueue | CrossMutant::AllowChangedStore | CrossMutant::RejectHandbackSettlement => 18,
                _ => 16,
            };
            let checker = CrossTargetModel { mutant }.checker().target_max_depth(depth).spawn_bfs().join();
            $(let trace = checker.assert_any_discovery($property);
              let final_state = format!("{:?}", trace.last_state());
              println!("{}: {:?}; final: {}", $property, trace.into_actions(), final_state);)+
        }
    )*};
}
macro_rules! inplace_mutants {
    ($($name:ident : $variant:ident => [$($property:literal),+]);* $(;)?) => {$ (
        #[test] fn $name() {
            let checker = InPlaceModel { mutant: InPlaceMutant::$variant, operation_id: "original" }.checker().target_max_depth(14).spawn_bfs().join();
            $(let trace = checker.assert_any_discovery($property);
              let final_state = format!("{:?}", trace.last_state());
              println!("{}: {:?}; final: {}", $property, trace.into_actions(), final_state);)+
        }
    )*};
}
macro_rules! successor_mutants {
    ($($name:ident : $variant:ident => [$($property:literal),+]);* $(;)?) => {$ (
        #[test] fn $name() {
            let checker = SuccessorModel { mutant: SuccessorMutant::$variant }.checker().target_max_depth(14).spawn_bfs().join();
            $(let trace = checker.assert_any_discovery($property);
              let final_state = format!("{:?}", trace.last_state());
              println!("{}: {:?}; final: {}", $property, trace.into_actions(), final_state);)+
        }
    )*};
}

cross_mutants! {
    close_owned_move_continuation_mutant : MoveActsOnCloseOwned => ["close_owned_skips_move_continuation"];
    split_cross_cancel_closing_mutant : SplitCancellationDisposition => ["settled_cross_cancel_not_closing", "crash_never_observes_cross_settled_cancel_closing"];
    composed_missing_queue_lock_mutant : OmitQueueLock => ["locked_queue_unchanged"];
    composed_destination_changed_after_queue_start_mutant : UnlockDestination => ["locked_destination_unchanged", "queue_stays_on_one_store"];
    composed_explicit_queue_change_mutant : IgnoreQueueRefusal => ["locked_queue_unchanged"];
    pending_queue_admits_disallowed_lifecycle_mutant : AllowPendingLifecycle => ["pending_queue_blocks_disallowed_lifecycle"];
    composed_unconfirmed_teardown_restart_mutant : TeardownCleanup => ["safe_rollback"];
    composed_mismatched_target_teardown_mutant : TeardownTarget => ["safe_rollback"];
    composed_error_state_teardown_mutant : TeardownHealth => ["safe_rollback"];
    destroy_preempts_committed_move_mutant : CancelCommittedPreemption => ["destroy_never_cancels_committed_move"];
    live_unrecorded_destination_adopted_mutant : AdoptUnrecordedDestination => ["ownership_has_durable_destination"];
    split_destination_ownership_transaction_mutant : SplitOwnershipCommit => ["operation_and_session_have_one_owner"];
    suspend_supersedes_booting_destination_mutant : SupersedeBootingDestination => ["booting_destination_not_superseded"];
    accepted_stop_owner_dropped_on_lookup_failure_mutant : DropAcceptedStopOwner => ["accepted_stop_retains_owner"];
    accepted_origin_changed_mutant : CaptureObserved => ["capture_uses_accepted_operation_consent_and_origin"];
    accepted_no_origin_lost_mutant : DropNoOrigin => ["capture_uses_accepted_operation_consent_and_origin"];
    observed_authorization_after_crash_mutant : CaptureObserved => ["capture_after_crash_uses_accepted_authorization"];
    retry_default_queue_mutant : RetryDefaultQueue => ["locked_queue_unchanged"];
    changed_store_after_lost_queue_ack_mutant : AllowChangedStore => ["queue_stays_on_one_store"];
    sealed_source_policy_mutant : SealedPolicy => ["sealed_source_allows_policy_change"];
    child_handback_ignored_in_quota_preflight_mutant : IgnoreHandbackPreflight => ["handback_invalidates_quota_preflight"];
    child_handback_rejection_fails_move_mutant : RejectHandbackSettlement => ["child_handback_is_preserved"];
    missing_recovery_continuation_mutant : MissingRecovery => ["every_phase_has_continuation"];
    wrong_ready_destination_adopted_mutant : AdoptWrongDestination => ["wrong_destination_not_adopted"];
    destination_starting_ready_destination_rollback_mutant : DropStartingRecovery => ["ready_destination_adopted"];
}

inplace_mutants! {
    recreated_store_settlement_leaves_child_admission_closed_mutant : SkipReopen => ["child_admission_not_left_closed"];
    recreated_store_reconciliation_skips_reopen_mutant : SkipReopen => ["changed_store_reconciliation_reopens_admission"];
    recreated_store_loses_destination_identity_mutant : LoseRecreatedDestination => ["committed_reload_not_reverted"];
    failed_reload_promoted_to_started_mutant : PromoteFailedReload => ["failed_reload_not_promoted_to_started"];
    cancelled_unfenced_move_left_closing_mutant : OmitClosingDisposition => ["settled_cancel_not_closing"];
    split_cancel_closing_crash_mutant : SplitClosingTransaction => ["crash_never_observes_settled_cancel_closing"];
    committed_dispatch_cancellation_mutant : CancelOverridesRelease => ["dispatch_commit_finishes_forward"];
    unfenced_cancel_leaves_child_admission_closed_mutant : SkipReopen => ["unfenced_cancel_reopens_child_admission"];
    failed_reload_hold_outlives_settlement_mutant : LeaveFailedHold => ["failed_reload_hold_settles"];
    dead_worker_retirement_drops_queue_boundary_mutant : DropRetirementBoundary => ["dead_worker_preserves_queue_boundary"];
    explicit_resume_ignores_move_ownership_mutant : ResumeIgnoresOwnership => ["resume_preserves_owned_move", "resume_preserves_admitted_queue", "resume_preserves_fenced_reload"];
    recreated_store_foreign_hold_mutant : ReleaseForeignHold => ["foreign_hold_not_released"];
}

successor_mutants! {
    worker_observation_during_move_mutant : ObserveIgnoresMoveGate => ["move_and_repair_never_overlap"];
    prior_completed_receipt_reused_mutant : ReuseCompletedReceipt => ["fresh_request_never_reuses_completed_receipt"];
    mismatched_cancel_identity_mutant : IgnoreCancelIdentity => ["stale_cancel_does_not_affect_successor"];
    cancellation_used_as_close_authority_mutant : CancelAsClose => ["cancel_is_not_close_authority"];
    hold_repair_without_lifecycle_gate_mutant : IgnoreRepairGate => ["hold_repair_respects_lifecycle_owner"];
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum FenceMutant {
    None,
    ClearByKind,
    IgnoreUncertain,
    DestroyingOverwritesSuspend,
    ReviveClosedRecipient,
}
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct FenceState {
    recipient_case: u8,
    first_kind: CloseKind,
    first: Option<CloseKind>,
    second: Option<CloseKind>,
    events: u8,
    uncertain: bool,
    sent: bool,
    violation: bool,
    suspend_misclassified_closed: bool,
}
#[derive(Clone, Debug, PartialEq)]
enum FenceAction {
    First,
    Second,
    ReleaseFirst,
    Attempt,
    ReleaseSecond,
}
struct FenceModel {
    mutant: FenceMutant,
}
impl Model for FenceModel {
    type State = FenceState;
    type Action = FenceAction;
    fn init_states(&self) -> Vec<Self::State> {
        (0..13)
            .flat_map(|recipient_case| {
                [CloseKind::Close, CloseKind::Suspend, CloseKind::Restart]
                    .into_iter()
                    .flat_map(move |first_kind| {
                        [false, true].into_iter().map(move |uncertain| FenceState {
                            recipient_case,
                            first_kind,
                            first: None,
                            second: None,
                            events: 0,
                            uncertain,
                            sent: false,
                            violation: false,
                            suspend_misclassified_closed: false,
                        })
                    })
            })
            .collect()
    }
    fn actions(&self, s: &Self::State, out: &mut Vec<Self::Action>) {
        if s.events & 1 == 0 {
            out.push(FenceAction::First);
        }
        if s.events & 2 == 0 {
            out.push(FenceAction::Second);
        }
        if s.events & 1 != 0 && s.events & 4 == 0 {
            out.push(FenceAction::ReleaseFirst);
        }
        if s.events & 8 == 0 {
            out.push(FenceAction::Attempt);
        }
        if s.events & 2 != 0 && s.events & 16 == 0 {
            out.push(FenceAction::ReleaseSecond);
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        match action {
            FenceAction::First => {
                n.events |= 1;
                n.first = Some(n.first_kind);
            }
            FenceAction::Second => {
                n.events |= 2;
                n.second = Some(CloseKind::Close);
            }
            FenceAction::ReleaseFirst => {
                n.events |= 4;
                n.first = None;
                if self.mutant == FenceMutant::ClearByKind && s.first == s.second {
                    n.second = None;
                }
            }
            FenceAction::Attempt => {
                n.events |= 8;
                let close = active_close_kind([n.first, n.second].into_iter().flatten());
                let (state, mut durable, archived, child, resume) = match n.recipient_case {
                    0 => (Some(SessionState::Running), None, false, false, false),
                    1 => (
                        Some(SessionState::Stopped),
                        Some(CloseKind::Suspend),
                        false,
                        false,
                        false,
                    ),
                    2 => (
                        Some(SessionState::Stopped),
                        Some(CloseKind::Close),
                        false,
                        true,
                        false,
                    ),
                    3 => (Some(SessionState::Stopped), None, false, true, false),
                    4 => (Some(SessionState::Error), None, true, false, false),
                    5 => (
                        Some(SessionState::Destroying),
                        Some(CloseKind::Suspend),
                        false,
                        true,
                        true,
                    ),
                    6 => (
                        Some(SessionState::Destroying),
                        Some(CloseKind::Close),
                        false,
                        true,
                        false,
                    ),
                    7 => (None, None, false, false, false),
                    8 => (
                        Some(SessionState::Running),
                        Some(CloseKind::Suspend),
                        false,
                        false,
                        false,
                    ),
                    9 => (
                        Some(SessionState::Parked),
                        Some(CloseKind::Suspend),
                        false,
                        false,
                        false,
                    ),
                    10 => (
                        Some(SessionState::Error),
                        Some(CloseKind::Close),
                        false,
                        false,
                        false,
                    ),
                    _ => (
                        Some(SessionState::Error),
                        Some(CloseKind::Suspend),
                        n.recipient_case == 12,
                        false,
                        false,
                    ),
                };
                if self.mutant == FenceMutant::DestroyingOverwritesSuspend
                    && state == Some(SessionState::Destroying)
                {
                    durable = Some(CloseKind::Close);
                }
                let mut disposition =
                    recipient_disposition(state, durable, close, archived, child, resume);
                if matches!(n.recipient_case, 5 | 8 | 9 | 11 | 12)
                    && close != Some(CloseKind::Close)
                    && disposition != RecipientDisposition::Resumable
                {
                    n.suspend_misclassified_closed = true;
                }
                if self.mutant == FenceMutant::ReviveClosedRecipient && n.recipient_case != 0 {
                    disposition = RecipientDisposition::Live;
                }
                let decision = submission_fence(
                    disposition,
                    close,
                    &crate::relay::RelayCommand::ClearContext,
                );
                if decision == SubmissionFenceDecision::Allow
                    && (!n.uncertain || self.mutant == FenceMutant::IgnoreUncertain)
                {
                    n.sent = true;
                    n.violation = n.uncertain
                        || n.recipient_case != 0
                        || (s.events & 2 != 0 && s.events & 16 == 0)
                        || s.first.is_some()
                        || s.second.is_some();
                }
            }
            FenceAction::ReleaseSecond => {
                n.events |= 16;
                n.second = None;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("submission_fenced", |_, s: &FenceState| !s.violation),
            Property::always("destroying_suspend_stays_resumable", |_, s: &FenceState| {
                !s.suspend_misclassified_closed
            }),
        ]
    }
}
#[test]
fn close_holds_and_submission_fence_model() {
    let model = FenceModel {
        mutant: FenceMutant::None,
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
fn same_kind_close_clear_mutant() {
    FenceModel {
        mutant: FenceMutant::ClearByKind,
    }
    .checker()
    .spawn_bfs()
    .join()
    .assert_any_discovery("submission_fenced");
}
#[test]
fn uncertain_mailbox_resend_mutant() {
    FenceModel {
        mutant: FenceMutant::IgnoreUncertain,
    }
    .checker()
    .spawn_bfs()
    .join()
    .assert_any_discovery("submission_fenced");
}
#[test]
fn destroying_suspend_overwritten_mutant() {
    FenceModel {
        mutant: FenceMutant::DestroyingOverwritesSuspend,
    }
    .checker()
    .spawn_bfs()
    .join()
    .assert_any_discovery("destroying_suspend_stays_resumable");
}

#[test]
fn closed_recipient_revived_mutant() {
    FenceModel {
        mutant: FenceMutant::ReviveClosedRecipient,
    }
    .checker()
    .spawn_bfs()
    .join()
    .assert_any_discovery("submission_fenced");
}
