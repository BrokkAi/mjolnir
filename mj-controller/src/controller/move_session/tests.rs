//! Milestone 5 Move executor tests:
//! - Same-target in-place Move (Slice 5A, Relay Protocol 81)
//! - Cross-target Move ownership commit point (`DestinationOwns`) & post-commit
//!   source retirement
//! - Legacy (pre-148) `MoveOperation` upgrade recovery (source rollback &
//!   destination finish-forward including `ResumingDestination` + `Running`
//!   crash window)
//! - `QueuePolicy::Suppress` & `.mj/keep/` `--skip` transfer verification

use std::path::PathBuf;

use mj_core::state::{
    LegacyMoveOperation, LegacyMovePhase, MoveOperation, MovePhase, MoveSelection,
    ResumeQueueDisposition, SessionRecord, SessionState, StoredMoveOperation, TargetLocator,
    TransferRoute,
};

use super::in_place::{deferred_environment_change_notice, ensure_worker_supports_in_place_move};
use super::recovery::{
    MoveOwnership, classify_legacy_move_ownership, classify_move_ownership,
    legacy_source_rollback_notice,
};
use super::transport::{KeepTransferOptions, preview_transfer_route, targets_share_host};

#[cfg(unix)]
#[test]
fn bare_destination_explicit_sizing_still_refuses() {
    let name = crate::controller::test_support::test_name(
        module_path!(),
        "bare_destination_explicit_sizing_still_refuses",
    );
    if !super::test_fixtures::isolated_test_child(&name, "MJ_BARE_EXPLICIT_SIZE_CHILD") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let dir = tempfile::tempdir().unwrap();
    let mut config = mj_core::config::Config::default();
    config.profiles.insert(
        "codex".into(),
        mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Codex,
            dir.path().to_owned(),
        ),
    );
    config
        .targets
        .insert("bare".into(), mj_core::config::TargetTemplate::LocalBare);
    let mut session = crate::controller::test_support::checkpoint_test_session("explicit-size");
    session.state = SessionState::Running;
    session.last_profile = "codex".into();
    session.target_template_id = "bare".into();
    session.project_directory = Some(dir.path().to_owned());
    crate::database::save_session(&session).unwrap();
    let mut controller = crate::controller::Controller {
        config,
        state: Default::default(),
    };
    controller
        .state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    let selection = MoveSelection {
        session_id: session.id,
        profile_id: None,
        target_template_id: Some("bare".into()),
        resource_allocation: Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 2,
            memory_bytes: 1024 * 1024 * 1024,
        }),
        clear_resource_allocation: false,
        additional_mounts: None,
        consent: Default::default(),
        skip_keep_paths: Vec::new(),
        subagents: None,
        oracle: None,
        oracle_choice: None,
    };
    let catalog =
        crate::profile_catalog::ProfileCatalog::with_probe(crate::profile_catalog::counting_probe(
            std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0)),
        ));
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let error = runtime
        .block_on(controller.prepare_move_session_controlled(
            &catalog,
            selection,
            &crate::targets::ProcessExecutor,
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains(mj_core::state::BARE_TARGET_FIXED_RESOURCES),
        "{error:#}"
    );
}

fn sample_target(name: &str) -> TargetLocator {
    TargetLocator::LocalBare {
        worker_root: PathBuf::from(format!("/tmp/mj-move-test-{name}")),
    }
}

fn sample_session_record(state: SessionState, target: TargetLocator) -> SessionRecord {
    let mut record: SessionRecord = serde_json::from_str(
        r#"{"id":"sess-move-test","title":"move test","bundle_id":"default","harness_kind":"codex","last_profile":"dest-profile","target_template_id":"local-dest","state":"stopped","created_at":"2026-11-21T00:00:00Z","updated_at":"2026-11-21T00:00:00Z"}"#,
    )
    .unwrap();
    record.state = state;
    record.target = Some(Box::new(target));
    record.native_session_id = Some("native-1".to_owned());
    record
}

// Hard-won: 5216fb54: a handed-back child was moved after its quota stop.
#[test]
fn quota_move_preflight_refuses_a_recorded_handback() {
    let root = tempfile::tempdir().unwrap();
    let relay = mj_worker::relay::DurableRelay::open(
        root.path(),
        super::test_fixtures::MOVE_QUEUE_SESSION_ID,
        "test",
    )
    .unwrap();
    let mut operational = relay.operational_state();
    operational.relay_protocol_version = Some(mj_core::relay::RELAY_PROTOCOL_VERSION);
    operational.continuation.user_command_id = Some("request".into());
    operational.continuation.completed_command_id = Some("request".into());
    let mut assessment = mj_core::assessment::TurnAssessment::pending(
        "request".into(),
        17,
        1,
        mj_core::activity::verdict::CompletionEvidence::bounded("QuotaLimit", None),
    );
    assessment.status = mj_core::assessment::Status::Deferred;
    assessment.action = Some(mj_core::assessment::Action::RecoverQuota);
    operational.assessment = Some(std::sync::Arc::new(assessment));
    assert!(super::quota_move_fingerprint("child", "base", &operational).is_ok());
    operational
        .recorded_handbacks
        .push(mj_core::subagent::SubagentHandback {
            command_id: "request".into(),
            message: "Finished".into(),
            recorded_at_ms: 2,
        });
    assert!(super::quota_move_fingerprint("child", "base", &operational).is_err());
}

// Hard-won: 5216fb54: a quota Move retry could not be associated with the child's completed turn.
#[test]
fn child_quota_move_continuation_carries_the_completed_turn_ordinal() {
    let session = sample_session_record(SessionState::Running, sample_target("src"));
    let mut operation = super::test_fixtures::source_recovery_operation(&session);
    operation.quota_continuation = Some(mj_core::state::QuotaMoveContinuation::Prompt);
    super::set_child_quota_move_command(
        &mut operation,
        true,
        mj_core::state::QuotaMoveContinuation::Prompt,
        Some(17),
        Some(mj_core::relay::RELAY_HELD_QUOTA_RETRY_PROTOCOL),
    )
    .unwrap();
    let (command, _) = super::quota_move_continuation_command(&operation).unwrap();
    assert_eq!(
        mj_core::continuation::GeneratedPrompt::QuotaRetry.retry_ordinal(&command),
        Some(17)
    );
    let turn = mj_core::state::MaterializedTurnOutcome {
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: "request".into(),
        accepted_ordinal: Some(4),
        turn_start_position: Some(4),
        completed_ordinal: 17,
        completed_at_ms: 1,
        outcome: mj_core::state::TurnOutcomeKind::Completed {
            stop_reason: "QuotaLimit".into(),
        },
        work_facts: None,
    };
    assert!(turn.is_resubmitted_by(&command, true));

    for version in [None, Some(mj_core::relay::RELAY_COLOCATED_P2P_PROTOCOL)] {
        let mut legacy = super::test_fixtures::source_recovery_operation(&session);
        legacy.quota_continuation = Some(mj_core::state::QuotaMoveContinuation::Prompt);
        super::set_child_quota_move_command(
            &mut legacy,
            true,
            mj_core::state::QuotaMoveContinuation::Prompt,
            Some(17),
            version,
        )
        .unwrap();
        assert!(legacy.in_place_continuation_command_id.is_none());
        let (command, _) = super::quota_move_continuation_command(&legacy).unwrap();
        assert_eq!(command, format!("quota-retry-{}", legacy.operation_id));
    }
}

// Hard-won: 5216fb54: a late handback left a completed child Move failed.
#[test]
fn superseded_child_quota_rejection_does_not_swallow_other_failures() {
    let rejected = |code| {
        anyhow::Error::new(crate::worker_client::RelayRejected(
            mj_core::relay::RelayProtocolError {
                code,
                message: "fixture refusal".into(),
                retryable: false,
                detail: None,
            },
        ))
        .context("submit continuation")
    };
    let invalid = rejected(mj_core::relay::RelayErrorCode::InvalidRequest);
    assert!(super::is_superseded_child_quota_continuation(
        true, &invalid
    ));
    assert!(!super::is_superseded_child_quota_continuation(
        false, &invalid
    ));
    assert!(!super::is_superseded_child_quota_continuation(
        true,
        &rejected(mj_core::relay::RelayErrorCode::InvalidState),
    ));
    assert!(!super::is_superseded_child_quota_continuation(
        true,
        &anyhow::anyhow!("transport disconnected"),
    ));
}

#[test]
fn legacy_resuming_destination_running_crash_window_finishes_forward() {
    let dest_target = sample_target("dest");
    let session = sample_session_record(SessionState::Running, dest_target.clone());
    let legacy = LegacyMoveOperation {
        selection: None,
        quota_stop_reason: None,
        quota_continuation: None,
        prepared_destination: None,
        acknowledge_interruption: false,
        handoff: None,
        source_checkpoint_only: false,
        in_place: false,
        operation_id: "legacy-crash-window".to_owned(),
        source_profile_id: "src-profile".to_owned(),
        source_target_template_id: "local-src".to_owned(),
        source_target: Some(sample_target("src")),
        source_native_session_id: None,
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: Some(dest_target),
        destination_native_session_id: Some("native-1".to_owned()),
        destination_store_id: Some("store-dest".to_owned()),
        configuration_fingerprint: String::new(),
        checkpoint: None,
        recovery_session: None,
        queue: ResumeQueueDisposition::Start,
        phase: LegacyMovePhase::ResumingDestination,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: "2026-11-21T00:00:00Z".to_owned(),
        updated_at: "2026-11-21T00:00:00Z".to_owned(),
        error: None,
    };

    assert_eq!(
        classify_legacy_move_ownership(&legacy, Some(&session)),
        MoveOwnership::Destination
    );

    // When session is NOT running on destination, source still owns and rolls back.
    let stopped = sample_session_record(SessionState::Stopped, sample_target("src"));
    assert_eq!(
        classify_legacy_move_ownership(&legacy, Some(&stopped)),
        MoveOwnership::Source
    );
    let notice = legacy_source_rollback_notice(&legacy.operation_id);
    assert!(notice.contains("mj move"), "{notice}");

    // Legacy JSON decodes via StoredMoveOperation::Legacy.
    let json = serde_json::to_string(&legacy).unwrap();
    assert!(matches!(
        StoredMoveOperation::decode_json(&json).unwrap(),
        StoredMoveOperation::Legacy(_)
    ));
}

// Hard-won: a35beec20: a sealed source could not retry with a replacement delegation policy.
#[test]
fn cross_target_move_route_preview_and_commit_point_ownership() {
    let local_a = mj_core::targets::TargetLocator::LocalBare {
        worker_root: "/tmp/a".to_owned(),
    };
    let local_b = mj_core::targets::TargetLocator::LocalPodman {
        container_id: "mj-b".to_owned(),
        workspace_storage: mj_core::targets::PodmanWorkspaceLocator::Volume {
            name: "mj-vol-b".to_owned(),
        },
        borrowed_from: None,
    };
    assert!(targets_share_host(&local_a, &local_b));
    assert_eq!(
        preview_transfer_route(&local_a, &local_b),
        mj_core::state::RoutePreview::SameHost
    );

    let state_a = TargetLocator::LocalBare {
        worker_root: PathBuf::from("/tmp/a"),
    };
    let state_b = TargetLocator::LocalPodman {
        container_id: "mj-b".to_owned(),
        workspace_storage: mj_core::state::PodmanWorkspaceLocator::Volume {
            name: "mj-vol-b".to_owned(),
        },
        borrowed_from: None,
    };

    let keep_opts = KeepTransferOptions {
        keep_dir: Some(PathBuf::from("/src/.mj/keep/s1")),
        keep_dest: Some(PathBuf::from("/dst/.mj/keep/s1")),
        skip: vec![PathBuf::from("cache/big.bin")],
    };
    assert_eq!(keep_opts.skip, vec![PathBuf::from("cache/big.bin")]);

    let mut op = MoveOperation {
        accepted_origins: Default::default(),
        quota_stop_reason: None,
        quota_completed_command_id: None,
        quota_continuation: None,
        prepared_destination: None,
        accepted_preparation: None,
        acknowledge_interruption: false,
        transfer_route: Some(TransferRoute::SameHost),
        consent: Default::default(),
        skip_keep_paths: vec![PathBuf::from("cache/big.bin")],
        granted_keys: Vec::new(),
        granted_ec2_rules: Vec::new(),
        in_place_continuation_command_id: None,
        in_place_state: mj_core::state::InPlaceMoveState::Unfenced,
        deferred_environment_changes: Vec::new(),
        source_snapshot: None,
        source_checkpoint_only: false,
        in_place: false,
        operation_id: "op-cross-1".to_owned(),
        selection: MoveSelection {
            consent: Default::default(),
            skip_keep_paths: vec![PathBuf::from("cache/big.bin")],
            clear_resource_allocation: false,
            session_id: "s1".to_owned(),
            profile_id: Some("p2".to_owned()),
            target_template_id: Some("podman".to_owned()),
            additional_mounts: None,
            resource_allocation: None,
            subagents: None,
            oracle: None,
            oracle_choice: None,
        },
        source_profile_id: "p1".to_owned(),
        source_target_template_id: "local".to_owned(),
        source_target: Some(state_a),
        source_native_session_id: None,
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: Some(state_b),
        destination_native_session_id: None,
        destination_store_id: Some("store-dest".to_owned()),
        configuration_fingerprint: String::new(),
        checkpoint: None,
        recovery_session: None,
        queue: ResumeQueueDisposition::Discard,
        phase: MovePhase::DestinationStarting,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: "2026-11-21T00:00:00Z".to_owned(),
        updated_at: "2026-11-21T00:00:00Z".to_owned(),
        error: None,
    };

    // Crash right before DestinationOwns: source owns and retains its environment.
    assert_eq!(classify_move_ownership(&op), MoveOwnership::Source);
    assert!(op.retains_source_environment());
    let mut failed = op.clone();
    failed.phase = MovePhase::Failed;
    failed.destination_target = None;
    failed.recovery_session = Some(sample_session_record(
        SessionState::Closing,
        failed.source_target.clone().unwrap(),
    ));
    let archives = tempfile::tempdir().unwrap();
    failed.source_snapshot = Some(Box::new(mj_core::state::MoveSourceSnapshot {
        archive_path: archives.path().join("lost.hel.zip"),
        sha256: "old-digest".into(),
        manifest: None,
        queued_prompts: Vec::new(),
        mailbox: None,
        uncertain_steering: None,
    }));
    let sealed = failed.recovery_session.as_ref().unwrap();
    let mut reopened = sealed.clone();
    reopened.state = SessionState::Running;
    reopened.last_profile = failed.source_profile_id.clone();
    assert!(
        super::retained_move_snapshot_is_missing(
            &failed,
            &mj_core::config::Config::default(),
            &crate::targets::ProcessExecutor,
        )
        .unwrap()
    );
    assert!(!super::move_needs_fresh_capture(&failed, sealed));
    assert!(super::move_needs_fresh_capture(&failed, &reopened));
    let mut retry = failed.selection.clone();
    retry.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: Some(Box::new(mj_core::config::SubagentChoice {
            model: "available-model".into(),
            effort: None,
        })),
        subtle: None,
    });
    assert!(super::matches_move_retry_selection(&failed, &retry));
    let mut different_target = retry.clone();
    different_target.target_template_id = Some("another-host".into());
    assert!(!super::matches_move_retry_selection(
        &failed,
        &different_target
    ));
    failed.destination_target = op.destination_target.clone();
    assert!(!super::matches_move_retry_selection(&failed, &retry));
    failed.destination_target = None;
    failed.queue_admission_started = true;
    assert!(!super::matches_move_retry_selection(&failed, &retry));
    assert!(!super::move_needs_fresh_capture(&failed, &reopened));
    // Crash right after DestinationOwns: destination owns, finish forward.
    op.phase = MovePhase::DestinationOwns;
    assert_eq!(classify_move_ownership(&op), MoveOwnership::Destination);
    assert!(!op.retains_source_environment());
    op.phase = MovePhase::SourceRetired;
    assert_eq!(classify_move_ownership(&op), MoveOwnership::Destination);
    assert!(!op.retains_source_environment());
}

#[test]
fn in_place_protocol_gate_and_deferred_notice_contract() {
    assert!(ensure_worker_supports_in_place_move("s1", 93, false).is_ok());
    let manual = ensure_worker_supports_in_place_move("s1", 90, false)
        .unwrap_err()
        .to_string();
    assert!(manual.contains("mj restart --session s1"), "{manual}");
    assert!(manual.contains("Restart agent"), "{manual}");
    let quota = ensure_worker_supports_in_place_move("s1", 90, true)
        .unwrap_err()
        .to_string();
    assert!(quota.contains("Waiting for quota reset"), "{quota}");
    assert_eq!(
        deferred_environment_change_notice("Container mounts"),
        "Container mounts takes effect when this session's environment is next recreated"
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn recover_legacy_move_operation_probes_dead_source_and_handles_stopped_checkpoint() {
    let name = crate::controller::test_support::test_name(
        module_path!(),
        "recover_legacy_move_operation_probes_dead_source_and_handles_stopped_checkpoint",
    );
    if !super::test_fixtures::isolated_test_child(&name, "MJ_LEGACY_MOVE_RECOVERY_CHILD") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let dir = tempfile::tempdir().unwrap();
    let dead_root = dir.path().join("sess-dead");
    std::fs::create_dir_all(&dead_root).unwrap();

    // Case 1: Source-owned legacy move where the source worker is dead/missing
    // and there is no checkpoint -> must settle as Error (never Running) and
    // delete the legacy session_moves row.
    let mut dead_session = crate::controller::test_support::checkpoint_test_session("sess-dead");
    dead_session.state = SessionState::Closing;
    dead_session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: dead_root.clone(),
    }));
    dead_session.checkpoint = None;
    crate::database::save_session(&dead_session).unwrap();

    let dead_legacy = LegacyMoveOperation {
        selection: None,
        quota_stop_reason: None,
        quota_continuation: None,
        prepared_destination: None,
        acknowledge_interruption: false,
        handoff: None,
        source_checkpoint_only: false,
        in_place: false,
        operation_id: "legacy-dead-source".into(),
        source_profile_id: dead_session.last_profile.clone(),
        source_target_template_id: dead_session.target_template_id.clone(),
        source_target: dead_session.target.clone().map(|v| *v),
        source_native_session_id: None,
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: None,
        destination_native_session_id: None,
        destination_store_id: None,
        configuration_fingerprint: String::new(),
        checkpoint: None,
        recovery_session: None,
        queue: ResumeQueueDisposition::Start,
        phase: LegacyMovePhase::ClosingSource,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: "2026-11-21T00:00:00Z".into(),
        updated_at: "2026-11-21T00:00:00Z".into(),
        error: None,
    };
    let mut controller = crate::controller::Controller {
        config: mj_core::config::Config::default(),
        state: mj_core::state::State {
            sessions: [("sess-dead".into(), dead_session.clone())]
                .into_iter()
                .collect(),
            ..Default::default()
        },
    };
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    runtime.block_on(async {
        controller
            .recover_legacy_move_operation(
                "sess-dead",
                &dead_legacy,
                &crate::targets::ProcessExecutor,
            )
            .await
            .unwrap();
    });
    assert_eq!(
        controller.state.sessions["sess-dead"].state,
        SessionState::Error
    );
    assert!(
        crate::database::load_legacy_move_operations()
            .unwrap()
            .is_empty()
    );

    // Case 2: Source-owned legacy move where target is already gone and a
    // checkpoint exists -> settles cleanly as Stopped.
    let mut stopped_session =
        crate::controller::test_support::checkpoint_test_session("sess-stopped");
    stopped_session.state = SessionState::Closing;
    stopped_session.target = None;
    stopped_session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
        archive_path: dir.path().join("kept.hel.zip"),
        sha256: "a".repeat(64),
        created_at: "2026-11-21T00:00:00Z".into(),
        event_frontier: 1,
    }));
    crate::database::save_session(&stopped_session).unwrap();
    controller
        .state
        .sessions
        .insert("sess-stopped".into(), stopped_session.clone());
    let stopped_legacy = LegacyMoveOperation {
        selection: None,
        quota_stop_reason: None,
        quota_continuation: None,
        prepared_destination: None,
        acknowledge_interruption: false,
        handoff: None,
        source_checkpoint_only: false,
        in_place: false,
        operation_id: "legacy-stopped-source".into(),
        source_profile_id: stopped_session.last_profile.clone(),
        source_target_template_id: stopped_session.target_template_id.clone(),
        source_target: None,
        source_native_session_id: None,
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: None,
        destination_native_session_id: None,
        destination_store_id: None,
        configuration_fingerprint: String::new(),
        checkpoint: None,
        recovery_session: None,
        queue: ResumeQueueDisposition::Start,
        phase: LegacyMovePhase::ClosingSource,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: "2026-11-21T00:00:00Z".into(),
        updated_at: "2026-11-21T00:00:00Z".into(),
        error: None,
    };
    runtime.block_on(async {
        controller
            .recover_legacy_move_operation(
                "sess-stopped",
                &stopped_legacy,
                &crate::targets::ProcessExecutor,
            )
            .await
            .unwrap();
    });
    assert_eq!(
        controller.state.sessions["sess-stopped"].state,
        SessionState::Stopped
    );
}

#[cfg(unix)]
#[test]
fn preparing_cross_harness_move_without_utility_profiles_succeeds() {
    let name = crate::controller::test_support::test_name(
        module_path!(),
        "preparing_cross_harness_move_without_utility_profiles_succeeds",
    );
    if !super::test_fixtures::isolated_test_child(&name, "MJ_MOVE_NO_UTILITY_CHILD") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let dir = tempfile::tempdir().unwrap();
    let checkout = dir.path().join("checkout");
    let source_home = dir.path().join("source-home");
    let destination_home = dir.path().join("destination-home");
    for path in [&checkout, &source_home, &destination_home] {
        std::fs::create_dir_all(path).unwrap();
    }

    let mut config = mj_core::config::Config::default();
    config.profiles.clear();
    config.profiles.insert(
        "source".into(),
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, source_home),
    );
    config.profiles.insert(
        "destination".into(),
        mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::OpenCode,
            destination_home,
        ),
    );
    config.targets.insert(
        "local-bare".into(),
        mj_core::config::TargetTemplate::LocalBare,
    );

    let mut session = crate::controller::test_support::checkpoint_test_session("sess-no-utility");
    session.harness_kind = mj_core::config::HarnessKind::Claude;
    session.state = SessionState::Running;
    session.last_profile = "source".into();
    session.target_template_id = "local-bare".into();
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: dir.path().join("worker").join(&session.id),
    }));
    session.project_directory = Some(checkout);
    crate::database::save_session(&session).unwrap();

    let mut controller = crate::controller::Controller {
        config,
        state: mj_core::state::State::default(),
    };
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    controller
        .state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());

    let catalog =
        crate::profile_catalog::ProfileCatalog::with_probe(crate::profile_catalog::counting_probe(
            std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0)),
        ));
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    runtime.block_on(async {
        let selection = MoveSelection {
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            clear_resource_allocation: false,
            session_id: session.id.clone(),
            profile_id: Some("destination".into()),
            target_template_id: None,
            additional_mounts: None,
            resource_allocation: None,
            subagents: None,
            oracle: None,
            oracle_choice: None,
        };
        let preparation = controller
            .prepare_move_session_controlled(&catalog, selection, &crate::targets::ProcessExecutor)
            .await
            .unwrap();
        assert!(preparation.cross_harness);
        assert!(preparation.in_place);
        let relation: mj_core::subagent::SubagentRecord = serde_json::from_value(serde_json::json!({
            "child_session_id": session.id, "parent_session_id": "parent",
            "task_name": "move child", "profile_id": "source", "working_directory": "",
            "initial_prompt": "work", "request_key": "move-child", "created_at": session.created_at
        })).unwrap();
        let parent = crate::controller::test_support::checkpoint_test_session("parent");
        crate::database::save_session(&parent).unwrap();
        crate::database::save_subagent_session(&session, &relation).unwrap();
        controller
            .state
            .subagents
            .insert(session.id.clone(), (&relation).into());
        for state in [SessionState::Running, SessionState::Parked] {
            controller
                .state
                .sessions
                .get_mut(&session.id)
                .unwrap()
                .state = state;
            let mut selection = preparation.selection.clone();
            assert!(
                controller
                    .prepare_move_session_controlled(
                        &catalog,
                        selection.clone(),
                        &crate::targets::ProcessExecutor
                    )
                    .await
                    .unwrap()
                    .in_place
            );
            selection.oracle = Some(!session.oracle);
            let error = controller
                .prepare_move_session_controlled(
                    &catalog,
                    selection,
                    &crate::targets::ProcessExecutor,
                )
                .await
                .unwrap_err();
            assert!(
                error
                    .to_string()
                    .contains("cannot change delegation or oracle"),
                "{error:#}"
            );
        }

        controller.config.targets.insert(
            "other-target".into(),
            serde_json::from_value(serde_json::json!({"kind":"local-podman"})).unwrap(),
        );
        for (change, obstacle) in [
            "target changed",
            "attached mounts changed",
            "resource allocation changed",
        ]
        .into_iter()
        .enumerate()
        {
            let mut selection = preparation.selection.clone();
            match change {
                0 => selection.target_template_id = Some("other-target".into()),
                1 => {
                    selection.additional_mounts = Some(vec![mj_core::targets::AdditionalMount {
                        source: dir.path().to_owned(),
                        destination: "/attached".into(),
                        access: mj_core::targets::MountAccess::Ro,
                    }])
                }
                _ => {
                    selection.resource_allocation =
                        Some(mj_core::state::SessionResourceAllocation::Container {
                            cpus: 2,
                            memory_bytes: 1024 * 1024 * 1024,
                        })
                }
            }
            let error = controller
                .prepare_move_session_controlled(
                    &catalog,
                    selection,
                    &crate::targets::ProcessExecutor,
                )
                .await
                .unwrap_err();
            assert!(error.to_string().contains(obstacle), "{error:#}");
        }

        controller.config.targets.insert(
            "local-bare-yolo".into(),
            mj_core::config::TargetTemplate::LocalBare,
        );
        let mut alias_selection = preparation.selection.clone();
        alias_selection.target_template_id = Some("local-bare-yolo".into());
        let error = controller
            .prepare_move_session_controlled(
                &catalog,
                alias_selection,
                &crate::targets::ProcessExecutor,
            )
            .await
            .unwrap_err();
        assert!(
            error.to_string().contains(
                "sub-agent sessions can only move in place on their current target: target changed"
            ),
            "{error:#}"
        );

        let mut reviewer = relation.clone();
        reviewer.reviewer_launch = Some(
            controller
                .reviewer_launch_config(&session.id, "source", 0, &[])
                .unwrap(),
        );
        rusqlite::Connection::open(crate::database::database_path())
            .unwrap()
            .execute(
                "UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1",
                rusqlite::params![session.id, serde_json::to_string(&reviewer).unwrap()],
            )
            .unwrap();
        let error = controller
            .prepare_move_session_controlled(
                &catalog,
                preparation.selection.clone(),
                &crate::targets::ProcessExecutor,
            )
            .await
            .unwrap_err();
        assert!(
            error
                .to_string()
                .contains("reviewer sessions cannot move to a different harness"),
            "{error:#}"
        );
        let mut same_harness = preparation.selection.clone();
        same_harness.profile_id = Some("source".into());
        assert!(
            controller
                .prepare_move_session_controlled(
                    &catalog,
                    same_harness,
                    &crate::targets::ProcessExecutor
                )
                .await
                .unwrap()
                .in_place
        );

        let mut orchestrator = relation;
        orchestrator.orchestrator = true;
        rusqlite::Connection::open(crate::database::database_path())
            .unwrap()
            .execute(
                "UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1",
                rusqlite::params![session.id, serde_json::to_string(&orchestrator).unwrap()],
            )
            .unwrap();
        controller
            .state
            .subagents
            .insert(session.id.clone(), (&orchestrator).into());
        controller
            .state
            .environment_owners
            .insert(session.id.clone(), session.id.clone());
        controller
            .state
            .sessions
            .get_mut(&session.id)
            .unwrap()
            .subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
            orchestrators: true,
            straightforward: Some(Box::new(mj_core::config::SubagentChoice {
                model: "destination-model".into(),
                effort: None,
            })),
            subtle: None,
        });
        assert!(
            controller
                .prepare_move_session_controlled(
                    &catalog,
                    preparation.selection.clone(),
                    &crate::targets::ProcessExecutor
                )
                .await
                .unwrap()
                .in_place
        );
    });
}

// Hard-won: #1631: retrying a partially started Move without --queue defaulted to Discard and was refused.
#[cfg(unix)]
#[test]
fn retrying_partially_started_move_without_queue_preserves_original_choice() {
    let name = crate::controller::test_support::test_name(
        module_path!(),
        "retrying_partially_started_move_without_queue_preserves_original_choice",
    );
    if std::env::var_os("MJ_RETRY_LOCKED_QUEUE_CHILD").is_none() {
        let directory = tempfile::tempdir().unwrap();
        crate::controller::test_support::IsolatedTest::new(name)
            .env("MJ_RETRY_LOCKED_QUEUE_CHILD", "1")
            .env(
                "MJ_WORKER_BINARY",
                super::test_fixtures::fake_worker_dispatcher(),
            )
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let dir = tempfile::tempdir().unwrap();
    let checkout = dir.path().join("checkout");
    let source_home = dir.path().join("source-home");
    let dest_home = dir.path().join("dest-home");
    std::fs::create_dir_all(&checkout).unwrap();
    std::fs::create_dir_all(&source_home).unwrap();
    std::fs::create_dir_all(&dest_home).unwrap();
    let mut config = mj_core::config::Config::default();
    config.profiles.insert(
        "source".into(),
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, source_home),
    );
    config.profiles.insert(
        "destination".into(),
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, dest_home),
    );
    config.targets.insert(
        "local-bare".into(),
        mj_core::config::TargetTemplate::LocalBare,
    );
    let mut session = crate::controller::test_support::checkpoint_test_session("sess-locked-queue");
    session.harness_kind = mj_core::config::HarnessKind::Claude;
    session.state = SessionState::Stopped;
    session.last_profile = "source".into();
    session.target_template_id = "local-bare".into();
    session.target = None;
    session.project_directory = Some(checkout);
    crate::database::save_session(&session).unwrap();
    let mut controller = crate::controller::Controller {
        config,
        state: mj_core::state::State::default(),
    };
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());

    controller
        .state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());

    let mut failed = super::test_fixtures::source_recovery_operation(&session);
    failed.phase = MovePhase::Failed;
    failed.queue = ResumeQueueDisposition::Start;
    failed.queue_admission_started = true;
    failed.queue_admission_finished = false;
    failed.source_snapshot = Some(Box::new(mj_core::state::MoveSourceSnapshot {
        archive_path: dir.path().join("missing-snapshot.hel.zip"),
        sha256: "a".repeat(64),
        manifest: None,
        queued_prompts: Vec::new(),
        mailbox: None,
        uncertain_steering: None,
    }));
    let catalog =
        crate::profile_catalog::ProfileCatalog::new(tokio_util::sync::CancellationToken::new());
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    runtime.block_on(async {
        let channels = crate::session_manager::spawn_session_manager().unwrap();
        let executor = crate::targets::ProcessExecutor;
        let admission = crate::controller::test_support::session_admission(&session.id);

        // 1) Empty captured queue: explicit conflicting choice is still refused;
        //    omitted queue inherits the locked Start choice.
        crate::database::save_move_operation(&failed).unwrap();
        let preparation = controller
            .prepare_move_session_controlled(&catalog, failed.selection.clone(), &executor)
            .await
            .unwrap();
        assert!(preparation.queued_commands.is_empty());
        assert_eq!(
            preparation.locked_queue,
            Some(ResumeQueueDisposition::Start)
        );

        let rejected_accepted = std::sync::atomic::AtomicBool::new(false);
        let mismatch = controller
            .move_session_managed_controlled_with_admission(
                &admission,
                &catalog,
                mj_core::state::MoveSessionRequest {
                    preparation: preparation.clone(),
                    queue: Some(ResumeQueueDisposition::Discard),
                    acknowledge_interruption: true,
                },
                None,
                &executor,
                &channels.control,
                || rejected_accepted.store(true, std::sync::atomic::Ordering::SeqCst),
            )
            .await
            .unwrap_err();
        assert!(
            format!("{mismatch:#}").contains("queued work may already have run"),
            "{mismatch:#}"
        );
        assert!(!rejected_accepted.load(std::sync::atomic::Ordering::SeqCst));

        let omitted_accepted = std::sync::atomic::AtomicBool::new(false);
        let _ = controller
            .move_session_managed_controlled_with_admission(
                &admission,
                &catalog,
                mj_core::state::MoveSessionRequest {
                    preparation,
                    queue: None,
                    acknowledge_interruption: true,
                },
                None,
                &executor,
                &channels.control,
                || {
                    omitted_accepted.store(true, std::sync::atomic::Ordering::SeqCst);
                    let stored = crate::database::load_move_operation(&session.id)
                        .unwrap()
                        .unwrap();
                    assert_eq!(stored.queue, ResumeQueueDisposition::Start);
                },
            )
            .await;
        assert!(
            omitted_accepted.load(std::sync::atomic::Ordering::SeqCst),
            "omitting queue on a locked retry should inherit the original Start choice"
        );

        // 2) Non-empty captured queue: omitting queue on a locked retry also
        //    inherits Start without demanding a redundant queue choice.
        failed
            .source_snapshot
            .as_deref_mut()
            .unwrap()
            .queued_prompts
            .push(mj_core::archive::CanonicalQueuedPrompt {
                command_id: "queued-1".into(),
                kind: mj_core::archive::CanonicalQueuedCommandKind::Prompt,
                content: vec![serde_json::json!({"type": "text", "text": "continue"})],
                queued_at_ms: 1,
            });
        crate::database::save_move_operation(&failed).unwrap();
        let preparation = controller
            .prepare_move_session_controlled(&catalog, failed.selection.clone(), &executor)
            .await
            .unwrap();
        assert_eq!(preparation.queued_commands.len(), 1);
        assert_eq!(
            preparation.locked_queue,
            Some(ResumeQueueDisposition::Start)
        );
        let queued_omitted_accepted = std::sync::atomic::AtomicBool::new(false);
        let _ = controller
            .move_session_managed_controlled_with_admission(
                &admission,
                &catalog,
                mj_core::state::MoveSessionRequest {
                    preparation,
                    queue: None,
                    acknowledge_interruption: true,
                },
                None,
                &executor,
                &channels.control,
                || {
                    queued_omitted_accepted.store(true, std::sync::atomic::Ordering::SeqCst);
                    let stored = crate::database::load_move_operation(&session.id)
                        .unwrap()
                        .unwrap();
                    assert_eq!(stored.queue, ResumeQueueDisposition::Start);
                },
            )
            .await;
        assert!(
            queued_omitted_accepted.load(std::sync::atomic::Ordering::SeqCst),
            "omitting queue on a locked retry with captured prompts should inherit Start"
        );

        channels.shutdown.shutdown().await.unwrap();
    });
}

// Hard-won: #1639: cross-target Move held daemon upgrade admission across resumable phases.
#[cfg(unix)]
#[test]
fn cross_target_move_yields_handoff_admission_during_source_stop_and_transfer() {
    let name = crate::controller::test_support::test_name(
        module_path!(),
        "cross_target_move_yields_handoff_admission_during_source_stop_and_transfer",
    );
    if !super::test_fixtures::isolated_test_child(&name, "MJ_MOVE_HANDOFF_YIELD_CHILD") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let dir = tempfile::tempdir().unwrap();
    let checkout = dir.path().join("checkout");
    let source_home = dir.path().join("source-home");
    let dest_home = dir.path().join("dest-home");
    for path in [&checkout, &source_home, &dest_home] {
        std::fs::create_dir_all(path).unwrap();
    }
    let mut config = mj_core::config::Config::default();
    config.profiles.insert(
        "source".into(),
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, source_home),
    );
    config.profiles.insert(
        "destination".into(),
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, dest_home),
    );
    config.targets.insert(
        "local-bare".into(),
        mj_core::config::TargetTemplate::LocalBare,
    );

    let mut session = crate::controller::test_support::checkpoint_test_session("sess-move-yield");
    session.harness_kind = mj_core::config::HarnessKind::Claude;
    session.state = SessionState::Running;
    session.last_profile = "source".into();
    session.target_template_id = "local-bare".into();
    session.project_directory = Some(checkout);
    crate::database::save_session(&session).unwrap();

    let mut controller = crate::controller::Controller {
        config,
        state: mj_core::state::State::default(),
    };
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());

    let mut operation = super::test_fixtures::source_recovery_operation(&session);
    operation.in_place = false;
    operation.phase = MovePhase::Capturing;
    crate::database::save_move_operation(&operation).unwrap();

    struct HandoffObservingExecutor {
        gate: std::sync::Arc<crate::upgrade::Gate>,
        work: std::sync::Mutex<Option<crate::upgrade::Work>>,
        shutdown: std::sync::atomic::AtomicBool,
        observed_labels: std::sync::Mutex<Vec<Vec<String>>>,
        close_on_stop_children: bool,
    }

    impl crate::targets::CommandExecutor for HandoffObservingExecutor {
        fn execute(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.observed_labels
                .lock()
                .unwrap()
                .push(self.gate.active_labels());
            anyhow::bail!("stopped in test at {}", command.purpose)
        }
        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            _input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            self.shutdown_interrupted()
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
        fn begin_resumable_work(&self) -> anyhow::Result<()> {
            self.work.lock().unwrap().take();
            Ok(())
        }
        fn end_resumable_work(&self, label: &'static str) -> anyhow::Result<()> {
            match self.gate.enter_after_draining(label) {
                Ok(work) => {
                    *self.work.lock().unwrap() = Some(work);
                    Ok(())
                }
                Err(error) => {
                    self.shutdown
                        .store(true, std::sync::atomic::Ordering::Release);
                    Err(error)
                }
            }
        }
        fn shutdown_interrupted(&self) -> bool {
            self.shutdown.load(std::sync::atomic::Ordering::Acquire)
        }
        fn stop_borrowed_workers_before_quiesce(
            &self,
        ) -> std::pin::Pin<Box<dyn std::future::Future<Output = anyhow::Result<()>> + Send + '_>>
        {
            Box::pin(async move {
                self.observed_labels
                    .lock()
                    .unwrap()
                    .push(self.gate.active_labels());
                if self.close_on_stop_children {
                    // Gate must be empty so try_close succeeds immediately.
                    assert!(
                        self.gate.try_close(),
                        "stop_borrowed_workers_before_quiesce still held handoff admission"
                    );
                }
                Ok(())
            })
        }
    }

    let gate = std::sync::Arc::new(crate::upgrade::Gate::default());
    let work = gate.enter("session lifecycle").unwrap();
    let executor = HandoffObservingExecutor {
        gate: gate.clone(),
        work: std::sync::Mutex::new(Some(work)),
        shutdown: std::sync::atomic::AtomicBool::new(false),
        observed_labels: std::sync::Mutex::new(Vec::new()),
        close_on_stop_children: true,
    };

    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    runtime.block_on(async {
        let channels = crate::session_manager::spawn_session_manager().unwrap();
        let admission = crate::controller::test_support::session_admission(&session.id);

        // Handoff closes the gate during stop_borrowed_workers_before_quiesce without waiting;
        // execute_move fails on end_resumable_work, and finish_move_result
        // preserves the durable Move as "interrupted" instead of Failed.
        let result = controller
            .execute_move(
                &admission,
                &mut operation,
                None,
                &executor,
                &channels.control,
                super::MoveSourceRelay::default(),
            )
            .await;
        assert!(result.is_err());
        assert!(executor.shutdown.load(std::sync::atomic::Ordering::Acquire));
        assert_eq!(
            executor.observed_labels.lock().unwrap().as_slice(),
            &[Vec::<String>::new()]
        );

        // finish_move_result preserves the durable Move as "interrupted" when
        // shutdown_interrupted() is set even if the process-global gate is open.
        let outcome = controller
            .finish_move_result(&mut operation, result, &executor)
            .unwrap();
        assert_eq!(outcome.outcome, "interrupted", "{outcome:?}");
        let stored = crate::database::load_move_operation(&session.id)
            .unwrap()
            .unwrap();
        assert!(
            stored.is_active(),
            "interrupted cross-target Move must remain active for recovery: {stored:?}"
        );

        // Next daemon's startup recovery resumes the interrupted Capturing Move
        // by re-entering execute_move (running stop_borrowed_workers_before_quiesce again)
        // instead of failing and demanding an explicit retry.
        let gate2 = std::sync::Arc::new(crate::upgrade::Gate::default());
        let work2 = gate2.enter("session lifecycle").unwrap();
        let recovery_executor = HandoffObservingExecutor {
            gate: gate2,
            work: std::sync::Mutex::new(Some(work2)),
            shutdown: std::sync::atomic::AtomicBool::new(false),
            observed_labels: std::sync::Mutex::new(Vec::new()),
            close_on_stop_children: true,
        };
        let recovered = controller
            .recover_move_managed_controlled(
                &admission,
                stored,
                &recovery_executor,
                &channels.control,
            )
            .await
            .unwrap();
        assert_eq!(recovered.outcome, "interrupted", "{recovered:?}");
        assert_eq!(
            recovery_executor.observed_labels.lock().unwrap().as_slice(),
            &[Vec::<String>::new()],
            "recovery must resume execute_move through stop_borrowed_workers_before_quiesce"
        );

        // An interrupted Transferring cross-target Move (with Stopped source
        // and retained snapshot) also resumes transfer on recovery instead of
        // rolling back to Failed, while a user-cancelled one still rolls back.
        let mut stopped = session.clone();
        stopped.state = SessionState::Stopped;
        stopped.target = None;
        crate::database::save_session(&stopped).unwrap();
        controller
            .state
            .sessions
            .insert(stopped.id.clone(), stopped.clone());
        let mut transferring = super::test_fixtures::source_recovery_operation(&stopped);
        transferring.in_place = false;
        transferring.phase = MovePhase::Transferring;
        transferring.recovery_session = Some(stopped.clone());
        transferring.source_snapshot = Some(Box::new(mj_core::state::MoveSourceSnapshot {
            archive_path: dir.path().join("missing-snapshot.hel.zip"),
            sha256: "a".repeat(64),
            manifest: None,
            queued_prompts: Vec::new(),
            mailbox: None,
        uncertain_steering: None,
        }));
        crate::database::save_move_operation(&transferring).unwrap();
        let gate3 = std::sync::Arc::new(crate::upgrade::Gate::default());
        let work3 = gate3.enter("session lifecycle").unwrap();
        let transfer_executor = HandoffObservingExecutor {
            gate: gate3,
            work: std::sync::Mutex::new(Some(work3)),
            shutdown: std::sync::atomic::AtomicBool::new(false),
            observed_labels: std::sync::Mutex::new(Vec::new()),
            close_on_stop_children: false,
        };
        let resumed_transfer = controller
            .recover_move_managed_controlled(
                &admission,
                transferring.clone(),
                &transfer_executor,
                &channels.control,
            )
            .await
            .unwrap();
        assert!(
            !resumed_transfer
                .error
                .as_deref()
                .unwrap_or_default()
                .contains("destination restoration was interrupted"),
            "non-cancelled Transferring recovery must continue into execute_move rather than rolling back: {resumed_transfer:?}"
        );

        transferring.cancellation_requested = true;
        crate::database::save_move_operation(&transferring).unwrap();
        let cancelled_transfer = controller
            .recover_move_managed_controlled(
                &admission,
                transferring,
                &transfer_executor,
                &channels.control,
            )
            .await
            .unwrap();
        assert_eq!(
            cancelled_transfer.outcome, "cancelled",
            "{cancelled_transfer:?}"
        );

        channels.shutdown.shutdown().await.unwrap();
    });
}

#[cfg(unix)]
#[tokio::test]
async fn recovering_a_ready_cross_target_move_retires_closed_source_transcripts() {
    const NAME: &str = "recovering_a_ready_cross_target_move_retires_closed_source_transcripts";
    let name = crate::controller::test_support::test_name(module_path!(), NAME);
    if !super::test_fixtures::isolated_test_child(&name, "MJ_MOVE_CLOSED_CHILD_RECOVERY") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let root = tempfile::tempdir().unwrap();
    let session_id = "recovering-move-parent";
    let mut parent = crate::controller::test_support::checkpoint_test_session(session_id);
    parent.state = SessionState::Running;
    parent.last_profile = "source".into();
    parent.target_template_id = "local-bare".into();
    // This source has a registered environment and no worker to retire.
    parent.target = None;
    parent.checkpoint = None;
    crate::database::save_session(&parent).unwrap();
    let register = |id: &str| {
        let mut record = parent.clone();
        record.id = id.into();
        record.state = SessionState::Stopped;
        let relation = serde_json::from_value(serde_json::json!({
            "child_session_id": id, "parent_session_id": session_id, "task_name": "test",
            "profile_id": "source", "working_directory": "", "initial_prompt": "test",
            "request_key": id, "created_at": parent.created_at
        }))
        .unwrap();
        crate::database::save_subagent_session(&record, &relation).unwrap();
    };
    register("source-borrower");
    let mut operation = super::test_fixtures::source_recovery_operation(&parent);
    operation.phase = MovePhase::DestinationStarting;
    crate::database::save_move_operation(&operation).unwrap();

    let mut destination = parent.clone();
    destination.last_profile = "destination".into();
    destination.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: root.path().join(session_id),
    }));
    // Reserve a distinct destination using the same environment transition
    // as resuming a reclaimed source with a new worker placement.
    let source = crate::database::session_environment(session_id)
        .unwrap()
        .unwrap();
    crate::database::begin_environment_retirement(&source.id).unwrap();
    crate::database::finish_environment_retirement(&source.id).unwrap();
    destination.state = SessionState::Provisioning;
    crate::database::save_session(&destination).unwrap();
    destination.state = SessionState::Running;
    crate::database::save_lifecycle_session(&destination).unwrap();
    register("destination-borrower");
    assert_ne!(
        crate::database::session_environment(session_id)
            .unwrap()
            .unwrap()
            .id,
        source.id
    );

    let mut controller = crate::controller::Controller::load().unwrap();
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    let admission = crate::controller::test_support::session_admission(session_id);
    // Recovery will fail at queue admission because there is no relay fixture
    // on the ready destination. The ownership cut precedes queue admission.
    controller
        .recover_move_managed_controlled(
            &admission,
            operation,
            &crate::targets::ProcessExecutor,
            &channels.control,
        )
        .await
        .unwrap();
    channels.shutdown.shutdown().await.unwrap();
    let operation = crate::database::load_move_operation(session_id)
        .unwrap()
        .unwrap();
    assert!(operation.queue_admission_started, "{operation:?}");
    assert!(
        crate::database::load_session_record("source-borrower")
            .unwrap()
            .is_none()
    );
    assert!(
        crate::database::load_session_record("destination-borrower")
            .unwrap()
            .is_some()
    );
}

#[test]
fn parent_move_reports_only_workers_in_its_environment() {
    use mj_core::state::{SessionState, State};
    use mj_core::subagent::{SubagentKind, SubagentRecord};

    let mut state = State::default();
    for (id, owner, parent) in [
        ("parent", "parent", None),
        ("borrower", "parent", Some("parent")),
        ("owned", "owned", Some("parent")),
        ("depth-two", "owned", Some("owned")),
    ] {
        let record = crate::controller::test_support::checkpoint_test_session(id);
        assert_eq!(record.state, SessionState::Running);
        state.sessions.insert(id.into(), record);
        state.environment_owners.insert(id.into(), owner.into());
        if let Some(parent) = parent {
            state.subagents.insert(
                id.into(),
                SubagentRecord {
                    task_type: None,
                    spawn_worktree: None,
                    child_session_id: id.into(),
                    parent_session_id: parent.into(),
                    task_name: id.into(),
                    profile_id: "codex".into(),
                    working_directory: Default::default(),
                    request_key: id.into(),
                    created_at: "2026-06-01T00:00:00Z".into(),
                    kind: SubagentKind::Worker,
                    reviewer_launch: None,
                    model: None,
                    effort: None,
                    initial_prompt: "inspect".into(),
                    noticed_turn: None,
                    reported_finish: None,
                    handback_tool: true,
                    orchestrator: owner == id,
                    resume_with_parent: false,
                }
                .into(),
            );
        }
    }
    let children = super::move_children(&state, "parent");
    assert_eq!(
        children
            .iter()
            .map(|child| child.child_session_id.as_str())
            .collect::<Vec<_>>(),
        ["borrower"]
    );
    let refusal = super::roleless_move_children_error(&state, "parent").unwrap();
    assert!(
        refusal.contains("borrower")
            && !refusal.contains("owned")
            && !refusal.contains("depth-two")
    );
}

#[cfg(unix)]
mod staged_in_place_tests {
    use super::*;
    use crate::controller::checkpoint::stand_in::*;
    use crate::controller::move_session::test_fixtures::*;
    use mj_core::config::HarnessKind;
    use mj_worker::stand_in_relay::seed_source_relay;
    use std::fs;

    use super::super::{
        MoveSourceRelay, move_has_pending_queue, move_owns_session, move_refuses_command,
        restore_move_queue_hold,
    };

    fn executor() -> RecordingProcessExecutor {
        RecordingProcessExecutor::new(WorkerCheckpoint {
            restore: mj_worker::checkpoint::restore_from_spec_file,
            export: |mut input| {
                Ok(serde_json::to_vec(
                    &mj_worker::checkpoint::export_from_spec_reader(&mut input)?,
                )?)
            },
        })
    }

    fn isolated(name: &str) -> bool {
        if std::env::var_os("MJ_TEST_STAGED_MOVE_CHILD").is_some() {
            return true;
        }
        let dir = tempfile::tempdir().unwrap();
        let child = crate::controller::test_support::IsolatedTest::new(
            crate::controller::test_support::test_name(module_path!(), name),
        )
        .env("MJ_TEST_STAGED_MOVE_CHILD", "1")
        .env("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS", "1")
        .env(
            LATCH_RELAY_MAX_PROTOCOL,
            mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
        )
        .env("MJ_WORKER_BINARY", fake_worker_dispatcher())
        .env(LATCH_RECORD_SUBAGENT_ADMISSION, "1")
        .isolated_store(dir.path());
        // A worker restart runs `worker prepare-harness` on the staged binary.
        // The bare dispatcher has no behavior file beside it, so these cases
        // install a complete fake worker and name it for the child.
        if matches!(
            name,
            "repair_applies_a_committed_destination_before_restaging"
                | "repair_applies_a_committed_destination_with_a_recreated_store"
                | "cross_harness_commit_survives_worker_replacement_and_a_daemon_restart"
        ) {
            let worker_dir = tempfile::tempdir().unwrap();
            mj_core::test_hooks::install_fake_worker(
                worker_dir.path(),
                "mj-worker",
                "#!/bin/sh\nexit 0\n",
            );
            child
                .env("MJ_WORKER_BINARY", worker_dir.path().join("mj-worker"))
                .run();
            drop(worker_dir);
        } else {
            child.run();
        }
        false
    }

    // Hard-won: #1709: Cancelled unfenced in-place Move stayed unresolved forever and blocked sub-agent close and parent handback
    #[test]
    fn cancelled_unfenced_move_recovery_resolves_without_a_worker() {
        if !isolated("cancelled_unfenced_move_recovery_resolves_without_a_worker") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Closing;
        crate::database::save_lifecycle_session(session).unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        crate::database::save_move_operation(&operation).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = crate::session_manager::spawn_session_manager().unwrap();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let mut executor = executor();
                executor.test_liveness = Some("dead");
                let original_launch = fs::read(fixture.worker_root.join("launch.json")).unwrap();
                let outcome = fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        operation,
                        &executor,
                        &channels.control,
                    )
                    .await
                    .unwrap();
                assert_eq!(outcome.outcome, "cancelled");
                let saved = crate::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                assert!(saved.is_resolved());
                let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                assert_eq!(session.state, SessionState::Error);
                assert!(session.target.is_some());
                assert!(saved.error.unwrap().contains("before holding dispatch"));
                assert!(
                    executor
                        .purposes()
                        .iter()
                        .all(|purpose| purpose.contains("liveness"))
                );
                assert_eq!(
                    fs::read(fixture.worker_root.join("launch.json")).unwrap(),
                    original_launch
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    // Hard-won: #1709: a crash after Move resolution could close an unconsented source.
    #[test]
    fn unfenced_cancel_reconciliation_atomically_fails_unconsented_closing() {
        if !isolated("unfenced_cancel_reconciliation_atomically_fails_unconsented_closing") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Closing;
        crate::database::save_lifecycle_session(session).unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        crate::database::save_move_operation(&operation).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = crate::session_manager::spawn_session_manager().unwrap();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let mut executor = executor();
                executor.test_liveness = Some("dead");
                let outcome = fixture
                    .controller
                    .reconcile_cancelled_in_place_move(
                        &admission,
                        &mut operation,
                        &executor,
                        &channels.control,
                        false,
                    )
                    .await
                    .unwrap();
                assert!(matches!(
                    outcome,
                    super::super::InPlaceMoveReconciliation::Resolved { .. }
                ));
                assert!(
                    crate::database::load_move_operation(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .is_resolved()
                );
                let saved = crate::database::load_session_record(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                assert_eq!(saved.state, SessionState::Error);
                assert!(saved.target.is_some());
                assert_eq!(
                    fixture.controller.state.sessions[LATCH_RELAY_SESSION].state,
                    SessionState::Error
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    // Hard-won: #1709: a pending reload could start a harness during checkpoint-only recovery.
    #[test]
    fn fenced_dead_worker_with_pending_reload_refuses_checkpoint_only_reopen() {
        if !isolated("fenced_dead_worker_with_pending_reload_refuses_checkpoint_only_reopen") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        operation.in_place_state.fence_dispatch("store".into());
        crate::database::save_move_operation(&operation).unwrap();
        let original_launch = fs::read(fixture.worker_root.join("launch.json")).unwrap();
        let pending = mj_core::worker_launch::PendingInPlaceReload {
            operation_id: "other-move".into(),
            expected_store_id: "store".into(),
            candidate_id: "candidate".into(),
            git_setup_name: None,
        };
        let pending_path = fixture
            .worker_root
            .join(mj_core::worker_launch::PENDING_RELOAD_FILE);
        tokio::runtime::Builder::new_current_thread().enable_all().build().unwrap().block_on(async {
            let channels = crate::session_manager::spawn_session_manager().unwrap();
            let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
            let mut executor = executor();
            executor.test_liveness = Some("dead");
            for content in [serde_json::to_vec(&pending).unwrap(), b"invalid json".to_vec()] {
                fs::write(&pending_path, content).unwrap();
                let outcome = fixture.controller.reconcile_cancelled_in_place_move(&admission, &mut operation, &executor, &channels.control, true).await.unwrap();
                assert!(matches!(outcome, super::super::InPlaceMoveReconciliation::NeedsRepair(super::super::super::lifecycle::LifecycleFailureReason::UnsealedMoveSource)));
                assert!(!crate::database::load_move_operation(LATCH_RELAY_SESSION).unwrap().unwrap().is_resolved());
                assert_eq!(fs::read(fixture.worker_root.join("launch.json")).unwrap(), original_launch);
            }
            assert!(executor.purposes().iter().all(|purpose| purpose.contains("liveness")));
            channels.shutdown.shutdown().await.unwrap();
        });
    }

    // Hard-won: #1724: a prior completed Move's receipt in launch.json blocked closing a dead worker during a later Move.
    #[test]
    fn fenced_dead_worker_preserves_prior_move_receipt_on_checkpoint_only_reopen() {
        if !isolated("fenced_dead_worker_preserves_prior_move_receipt_on_checkpoint_only_reopen") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        operation.in_place_state.fence_dispatch("store".into());
        crate::database::save_move_operation(&operation).unwrap();
        let path = fixture.worker_root.join("launch.json");
        let mut launch = mj_core::worker_launch::WorkerLaunchConfig::read(&path).unwrap();
        launch.accepted_reload_operation_id = Some("prior-move".into());
        launch
            .environment
            .insert("AWS_PROFILE".into(), "prior-aws".into());
        launch.write(&path).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = crate::session_manager::spawn_session_manager().unwrap();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let mut executor = executor();
                executor.test_liveness = Some("dead");
                executor.fail_purpose = Some("start detached Mjolnir worker");
                let _ = fixture
                    .controller
                    .reconcile_cancelled_in_place_move(
                        &admission,
                        &mut operation,
                        &executor,
                        &channels.control,
                        true,
                    )
                    .await
                    .unwrap();
                let reopened = mj_core::worker_launch::WorkerLaunchConfig::read(&path).unwrap();
                assert_eq!(
                    reopened.run_mode,
                    mj_core::worker_launch::WorkerRunMode::CheckpointOnly
                );
                assert_eq!(
                    reopened.accepted_reload_operation_id.as_deref(),
                    Some("prior-move")
                );
                assert_eq!(
                    reopened.environment.get("AWS_PROFILE").map(String::as_str),
                    Some("prior-aws")
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    // Hard-won: #1709: an interrupted unfenced Move left live subagent admission closed.
    #[test]
    fn cancelled_unfenced_move_reopens_live_subagent_admission() {
        if !isolated("cancelled_unfenced_move_reopens_live_subagent_admission") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        assert!(
            fixture
                .controller
                .source_has_request_queue(LATCH_RELAY_SESSION)
        );
        let relay_root = seed_source_relay(&fixture.worker_root);
        let queue = fixture.worker_root.join("subagents.json");
        fs::write(
            &queue,
            br#"{"requests":{},"results":{},"mutating_admission_open":false}"#,
        )
        .unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        crate::database::save_move_operation(&operation).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let outcome = fixture
                    .controller
                    .reconcile_cancelled_in_place_move(
                        &admission,
                        &mut operation,
                        &executor(),
                        &channels.control,
                        false,
                    )
                    .await
                    .unwrap();
                assert!(matches!(
                    outcome,
                    super::super::InPlaceMoveReconciliation::Resolved { .. }
                ));
                let queue: serde_json::Value =
                    serde_json::from_slice(&fs::read(queue).unwrap()).unwrap();
                assert_eq!(queue["mutating_admission_open"], true);
                assert!(
                    crate::database::load_move_operation(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .is_resolved()
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    // Hard-won: #1709: resolving without reconnecting an alive worker stranded its admission.
    #[test]
    fn cancelled_unfenced_move_alive_unreachable_keeps_move_unresolved() {
        if !isolated("cancelled_unfenced_move_alive_unreachable_keeps_move_unresolved") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap()
            .state = SessionState::Error;
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        crate::database::save_move_operation(&operation).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = crate::session_manager::spawn_session_manager().unwrap();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let mut executor = executor();
                executor.test_liveness = Some("alive");
                let result = fixture
                    .controller
                    .reconcile_cancelled_in_place_move(
                        &admission,
                        &mut operation,
                        &executor,
                        &channels.control,
                        true,
                    )
                    .await
                    .unwrap();
                assert!(matches!(
                    result,
                    super::super::InPlaceMoveReconciliation::NeedsRepair(_)
                ));
                assert!(
                    !crate::database::load_move_operation(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .is_resolved()
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    #[test]
    fn cancelled_unfenced_move_unreachable_target_keeps_placement_and_fails_closing() {
        if !isolated("cancelled_unfenced_move_unreachable_target_keeps_placement_and_fails_closing")
        {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Closing;
        session.target = Some(Box::new(mj_core::state::TargetLocator::SshHostBare {
            host: "unreachable.example".into(),
            data_root: "/missing".into(),
        }));
        let target = session.target.clone();
        crate::database::save_lifecycle_session(session).unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Cancelled;
        operation.cancellation_requested = true;
        crate::database::save_move_operation(&operation).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = crate::session_manager::spawn_session_manager().unwrap();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let mut executor = executor();
                executor.fail_purpose = Some("read suspend record");
                fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        operation,
                        &executor,
                        &channels.control,
                    )
                    .await
                    .unwrap();
                let saved = crate::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                assert!(!saved.is_resolved());
                let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                assert_eq!(session.state, SessionState::Error);
                assert_eq!(session.target, target);
                assert_eq!(
                    fixture.controller.state.sessions[LATCH_RELAY_SESSION].state,
                    SessionState::Error
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    fn live_files(root: &std::path::Path) -> Vec<Vec<u8>> {
        [
            "launch.json",
            "ownership.json",
            "profile/settings.json",
            "profile/source-only.txt",
        ]
        .map(|name| fs::read(root.join(name)).unwrap())
        .into()
    }

    fn assert_candidates_empty(root: &std::path::Path) {
        let path = root.join(mj_core::worker_launch::RELOAD_CANDIDATES_DIR);
        if path.exists() {
            assert_eq!(fs::read_dir(path).unwrap().count(), 0);
        }
    }

    #[test]
    fn in_place_move_precommit_refusal_keeps_live_files_and_clears_fence() {
        if isolated("in_place_move_precommit_refusal_keeps_live_files_and_clears_fence") {
            run_case("refused");
        }
    }

    #[test]
    fn in_place_move_staged_success_promotes_destination_and_removes_candidate() {
        if isolated("in_place_move_staged_success_promotes_destination_and_removes_candidate") {
            run_case("success");
        }
    }

    // Hard-won: in-place Move: repair returned with a settled failed reload's dispatch still held.
    #[test]
    fn repair_releases_settled_failed_hold_but_keeps_unsettled_started_hold() {
        if !isolated("repair_releases_settled_failed_hold_but_keeps_unsettled_started_hold") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        for (settled, legacy_restart) in
            [(true, false), (false, false), (true, true), (false, true)]
        {
            let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
            let relay_root = seed_source_relay(&fixture.worker_root);
            let mut operation =
                in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
            if settled {
                mj_worker::stand_in_relay::seed_failed_after_commit_hold(
                    &relay_root,
                    &operation.operation_id,
                );
                operation.phase = MovePhase::Failed;
                operation.in_place_state.abort_fence();
                crate::database::save_move_operation(&operation).unwrap();
            } else {
                mj_worker::stand_in_relay::seed_in_place_hold(
                    &relay_root,
                    &operation.operation_id,
                    true,
                );
                // A different, absent owner record cannot settle this hold.
                operation.operation_id = "unrelated-move".into();
                operation.phase = MovePhase::Failed;
                crate::database::save_move_operation(&operation).unwrap();
            }
            let session = fixture
                .controller
                .state
                .sessions
                .get_mut(LATCH_RELAY_SESSION)
                .unwrap();
            session.state = SessionState::Error;
            crate::database::save_session(session).unwrap();
            let proxy = fixture.worker_root.join("hel");
            fs::remove_file(&proxy).unwrap();
            mj_core::test_hooks::install_script_only_fake(
                proxy.parent().unwrap(),
                proxy.file_name().unwrap().to_str().unwrap(),
                &format!(
                    "#!/bin/sh\nif [ \"$2\" = liveness ]; then if [ \"$3\" != --help ]; then printf 'alive\\n'; fi; exit 0; fi\n{}\n",
                    latch_relay_proxy_command(&relay_root)
                ),
            );
            let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
            let owner =
                crate::worker_lifecycle::WorkerPermit::acquire(LATCH_RELAY_SESSION, &admission)
                    .unwrap();
            tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .unwrap()
                .block_on(owner.scope(async {
                    if legacy_restart {
                        assert!(
                            fixture
                                .controller
                                .reconnect_legacy_restart(LATCH_RELAY_SESSION, &executor())
                                .await
                                .unwrap()
                        );
                    } else {
                        fixture
                            .controller
                            .repair_existing_environment(
                                LATCH_RELAY_SESSION,
                                crate::controller::resume::RetainedWorker::Live,
                                false,
                                &executor(),
                            )
                            .await
                            .unwrap();
                    }
                }));
            let hold = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
                .unwrap()
                .operational_state()
                .in_place_move_hold;
            assert_eq!(hold.is_none(), settled, "{hold:?}");
        }
    }

    /// Resume of an `Error` session whose worker holds a reload that failed
    /// after commit settles the destination, releases the hold, reopens
    /// sub-agent admission, and publishes the repaired session as Running on
    /// the destination with no error.
    #[test]
    fn repair_settles_a_failed_after_commit_fenced_hold() {
        if !isolated("repair_settles_a_failed_after_commit_fenced_hold") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        mj_worker::stand_in_relay::seed_failed_after_commit_hold(
            &relay_root,
            &operation.operation_id,
        );
        operation.phase = MovePhase::Failed;
        let store_id =
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                .unwrap()
                .operational_state()
                .store_id
                .unwrap();
        operation.in_place_state.fence_dispatch(store_id);
        crate::database::save_move_operation(&operation).unwrap();
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Error;
        session.last_error = Some("replacement harness failed after commit".into());
        crate::database::save_session(session).unwrap();
        let proxy = fixture.worker_root.join("hel");
        fs::remove_file(&proxy).unwrap();
        mj_core::test_hooks::install_script_only_fake(
            proxy.parent().unwrap(),
            proxy.file_name().unwrap().to_str().unwrap(),
            &format!(
                "#!/bin/sh\nif [ \"$2\" = liveness ]; then if [ \"$3\" != --help ]; then printf 'alive\\n'; fi; exit 0; fi\n{}\n",
                latch_relay_proxy_command(&relay_root)
            ),
        );
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let owner = crate::worker_lifecycle::WorkerPermit::acquire(LATCH_RELAY_SESSION, &admission)
            .unwrap();
        let error = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(owner.scope(async {
                fixture
                    .controller
                    .repair_existing_environment(
                        LATCH_RELAY_SESSION,
                        crate::controller::resume::RetainedWorker::Live,
                        false,
                        &executor(),
                    )
                    .await
            }))
            .unwrap_err();
        // A failed replacement harness is a settled destination failure, not a
        // ready session: repair must report it and never publish Running.
        assert!(format!("{error:#}").contains("startup failed"), "{error:#}");
        let repaired = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(repaired.state, SessionState::Error);
        assert_eq!(repaired.last_profile, IN_PLACE_DESTINATION_PROFILE);
        assert!(
            repaired
                .last_error
                .as_deref()
                .is_some_and(|error| error.contains("startup failed")),
            "{:?}",
            repaired.last_error
        );
        assert!(
            !repaired
                .last_error
                .as_deref()
                .is_some_and(|error| error.contains("Retry Resume when the target is reachable")),
            "a settled reload failure must keep its own message: {:?}",
            repaired.last_error
        );
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.phase, MovePhase::Failed);
        assert!(!settled.in_place_state.is_fenced());
        let relay = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
            .unwrap()
            .operational_state();
        assert!(relay.in_place_move_hold.is_none());
        assert!(
            subagent_admission_open(&relay_root),
            "repair settles the hold and reopens sub-agent admission"
        );
    }

    /// Cancelling a fenced Move whose replacement harness already failed after
    /// commit must preserve `MovePhase::Failed` and the destination `Error`,
    /// never overwriting them as a settled cancellation.
    #[test]
    fn recover_cancelled_fenced_move_preserves_failed_after_commit() {
        if !isolated("recover_cancelled_fenced_move_preserves_failed_after_commit") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        mj_worker::stand_in_relay::seed_failed_after_commit_hold(
            &relay_root,
            &operation.operation_id,
        );
        let store_id =
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                .unwrap()
                .operational_state()
                .store_id
                .unwrap();
        operation.phase = MovePhase::DestinationStarting;
        operation.cancellation_requested = true;
        operation.in_place_state.fence_dispatch(store_id);
        crate::database::save_move_operation(&operation).unwrap();

        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let outcome = runtime.block_on(async {
            let channels = crate::session_manager::spawn_session_manager().unwrap();
            let target = crate::controller::checkpoint::stand_in::latch_relay_target(
                &relay_root,
                None,
                crate::controller::checkpoint::stand_in::ReleaseSupport::Supported,
                false,
            );
            channels.targets.send(vec![target]).unwrap();
            channels
                .control
                .wait_for_session(LATCH_RELAY_SESSION, std::time::Duration::from_secs(10))
                .await
                .unwrap();
            let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
            let outcome = fixture
                .controller
                .recover_move_managed_controlled(
                    &admission,
                    operation.clone(),
                    &executor(),
                    &channels.control,
                )
                .await
                .unwrap();
            channels.shutdown.shutdown().await.unwrap();
            outcome
        });

        assert_eq!(outcome.outcome, "failed", "{outcome:?}");
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.phase, MovePhase::Failed);
        assert!(!settled.in_place_state.is_fenced());
        let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(session.state, SessionState::Error);
        assert_eq!(session.last_profile, IN_PLACE_DESTINATION_PROFILE);
        assert!(
            session
                .last_error
                .as_deref()
                .is_some_and(|error| error.contains("startup failed")),
            "{:?}",
            session.last_error
        );
    }

    /// A dead worker whose disk launch already names the destination must be
    /// repaired as the destination, never restaged from the source profile.
    #[test]
    fn repair_applies_a_committed_destination_before_restaging() {
        if isolated("repair_applies_a_committed_destination_before_restaging") {
            committed_destination_repair_case(true);
        }
    }

    /// The same committed destination must survive a relay journal that was
    /// recreated (no hold to consult).
    #[test]
    fn repair_applies_a_committed_destination_with_a_recreated_store() {
        if isolated("repair_applies_a_committed_destination_with_a_recreated_store") {
            committed_destination_repair_case(false);
        }
    }

    /// A cross-harness destination commit must survive worker replacement and
    /// a daemon crash before the transcript handoff is installed: the durable
    /// Move row, not the replaced launch file, is the owner of that fact.
    #[test]
    fn cross_harness_commit_survives_worker_replacement_and_a_daemon_restart() {
        if !isolated("cross_harness_commit_survives_worker_replacement_and_a_daemon_restart") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Codex, HarnessKind::Claude);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Failed;
        operation
            .in_place_state
            .fence_dispatch("store-that-was-replaced".into());
        operation.cancellation_requested = false;
        // The destination harness committed on disk before the worker died.
        write_committed_launch(&fixture.worker_root, &operation.operation_id);
        crate::database::save_move_operation(&operation).unwrap();
        crate::database::record_pending_retired_login(
            LATCH_RELAY_SESSION,
            &mj_core::credentials::PendingRetiredLogin {
                operation_id: operation.operation_id.clone(),
                source_profile_id: IN_PLACE_SOURCE_PROFILE.into(),
                harness_kind: HarnessKind::Claude,
                store_id: "store-that-was-replaced".into(),
            },
        )
        .unwrap();
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Error;
        session.last_error = Some("worker died after the reload committed".into());
        crate::database::save_session(session).unwrap();
        // The relaunched worker finds a recreated relay with no hold.
        let relay_root = fixture
            .worker_root
            .parent()
            .unwrap()
            .join("recreated-relay");
        fs::create_dir_all(&relay_root).unwrap();
        install_seeded_relay_script(&fixture.worker_root, &relay_root);

        // First daemon: repair persists the commit, stages the destination,
        // replaces launch.json, then dies before connecting to the relay.
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let owner = crate::worker_lifecycle::WorkerPermit::acquire(LATCH_RELAY_SESSION, &admission)
            .unwrap();
        let mut failed_executor = executor();
        failed_executor.fail_purpose = Some("start detached Mjolnir worker");
        let error = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(owner.scope(async {
                fixture
                    .controller
                    .repair_existing_environment(
                        LATCH_RELAY_SESSION,
                        crate::controller::resume::RetainedWorker::Missing,
                        false,
                        &failed_executor,
                    )
                    .await
            }))
            .unwrap_err();
        assert!(
            format!("{error:#}").contains("start detached Mjolnir worker"),
            "{error:#}"
        );
        let interrupted = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert!(interrupted.in_place_state.destination_committed());
        assert!(!interrupted.in_place_state.handoff_complete());
        assert_eq!(interrupted.phase, MovePhase::Failed);
        assert_eq!(
            interrupted.in_place_state.expected_store_id(),
            Some("store-that-was-replaced")
        );
        // Worker replacement overwrote the committed launch receipt.
        let replaced = mj_core::worker_launch::WorkerLaunchConfig::read(
            &fixture.worker_root.join("launch.json"),
        )
        .unwrap();
        assert!(replaced.accepted_reload_operation_id.is_none());
        // Codex stages `auth.json`; its destination copy proves the restaged
        // worker uses the destination credentials, not the source login.
        let staged: serde_json::Value = serde_json::from_slice(
            &fs::read(fixture.worker_root.join("profile/auth.json")).unwrap(),
        )
        .unwrap();
        assert_eq!(staged["profile"], "destination");
        assert!(
            !crate::database::pending_retired_logins(LATCH_RELAY_SESSION)
                .unwrap()
                .is_empty()
        );

        // Second daemon: load from SQLite and reconcile the recreated store.
        let mut fresh = crate::controller::Controller::load().unwrap();
        let backend = fresh.worker_placement(LATCH_RELAY_SESSION).unwrap().0;
        let mut reconnect = crate::targets::reconnect_plan(&backend, LATCH_RELAY_SESSION)
            .unwrap()
            .commands
            .remove(0);
        // A replacement worker that cannot prove the retired login is absent
        // keeps the pending row for a later credential sync.
        reconnect.env.insert(
            mj_core::test_hooks::latch_relay::LATCH_RELAY_MAX_PROTOCOL.into(),
            "92".into(),
        );
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let mut relay = crate::session_manager::StandaloneSession::connect_command(
                    &reconnect,
                    LATCH_RELAY_SESSION,
                )
                .await
                .unwrap();
                fresh
                    .reconcile_in_place_move_for_repair(
                        LATCH_RELAY_SESSION,
                        &mut relay,
                        &executor(),
                    )
                    .await
                    .unwrap();
            });
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.phase, MovePhase::Cancelled);
        assert!(settled.in_place_state.destination_committed());
        assert!(settled.in_place_state.handoff_complete());
        assert!(!settled.in_place_state.is_fenced());
        assert!(settled.error.is_none(), "{:?}", settled.error);
        // The cross-harness handoff ran, so the retired login stays pending
        // rather than being cleared as an unstarted Move.
        assert!(
            !crate::database::pending_retired_logins(LATCH_RELAY_SESSION)
                .unwrap()
                .is_empty()
        );
        let requests =
            fs::read_to_string(relay_root.join("in-place-move-requests.log")).unwrap_or_default();
        assert!(
            requests.contains("install_prompt_context"),
            "the recreated store still needs the transcript handoff: {requests}"
        );
        let repaired = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(repaired.last_profile, IN_PLACE_DESTINATION_PROFILE);
        assert_eq!(repaired.harness_kind, HarnessKind::Codex);
    }

    /// A retained relay can hold a dispatch hold whose Move row is gone. Repair
    /// must still release it before publishing the session as running.
    #[test]
    fn repair_releases_an_orphaned_hold_without_a_move_row() {
        if !isolated("repair_releases_an_orphaned_hold_without_a_move_row") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        mj_worker::stand_in_relay::seed_in_place_hold(&relay_root, "orphaned-move", false);
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Error;
        crate::database::save_session(session).unwrap();
        install_latch_relay_proxy(&fixture.worker_root, &relay_root);
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let owner = crate::worker_lifecycle::WorkerPermit::acquire(LATCH_RELAY_SESSION, &admission)
            .unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(owner.scope(async {
                fixture
                    .controller
                    .repair_existing_environment(
                        LATCH_RELAY_SESSION,
                        crate::controller::resume::RetainedWorker::Live,
                        false,
                        &executor(),
                    )
                    .await
                    .unwrap();
            }));
        assert!(
            crate::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .is_none(),
            "no Move row was created by the cleanup"
        );
        let relay = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
            .unwrap()
            .operational_state();
        assert!(
            relay.in_place_move_hold.is_none(),
            "an orphaned hold is released even without a Move row"
        );
        assert!(
            subagent_admission_open(&relay_root),
            "the orphaned-hold cleanup reopens sub-agent admission"
        );
        let repaired = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(repaired.state, SessionState::Running);
    }

    /// Point the fixture's `hel` proxy at a specific relay root. Unlike the
    /// fixture script it does not serve the worker root, so a restarted worker
    /// reconnects to the relay the test seeded (or to a fresh one).
    fn install_seeded_relay_script(worker_root: &std::path::Path, relay_root: &std::path::Path) {
        use std::os::unix::fs::PermissionsExt;
        let script = format!(
            r#"case "${{2:-}}" in
build-id)
    if [ -f {root}/worker-build ]; then cat {root}/worker-build; else printf '%s\n' '{worker_build}'; fi
    ;;
proxy)
    unset LATCH_CHECKPOINT_ONLY
    {relay_root_var}={relay_root}
    export {relay_root_var}
    {binary} --exact {child} --nocapture | grep --line-buffered '^{{'
    ;;
*) exit 0 ;;
esac
exit 0
"#,
            root = shell_literal(worker_root),
            worker_build = mj_core::worker_build::worker_build_id(),
            relay_root_var = mj_core::test_hooks::latch_relay::LATCH_RELAY_ROOT,
            relay_root = shell_literal(relay_root),
            binary = shell_literal(&std::env::current_exe().unwrap()),
            child = mj_core::test_hooks::latch_relay::CHILD_TEST,
        );
        let path = worker_root.join("hel.script");
        fs::write(&path, script).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o755)).unwrap();
    }

    fn install_latch_relay_proxy(worker_root: &std::path::Path, relay_root: &std::path::Path) {
        let proxy = worker_root.join("hel");
        fs::remove_file(&proxy).unwrap();
        mj_core::test_hooks::install_script_only_fake(
            proxy.parent().unwrap(),
            proxy.file_name().unwrap().to_str().unwrap(),
            &format!(
                "#!/bin/sh\nif [ \"$2\" = liveness ]; then if [ \"$3\" != --help ]; then printf 'alive\\n'; fi; exit 0; fi\n{}\n",
                latch_relay_proxy_command(relay_root)
            ),
        );
    }

    fn committed_destination_repair_case(started_hold: bool) {
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        // The retained relay is either the seeded source with its Started hold
        // or a recreated, empty store.
        let relay_root = if started_hold {
            let relay_root = seed_source_relay(&fixture.worker_root);
            mj_worker::stand_in_relay::seed_in_place_hold(
                &relay_root,
                &operation.operation_id,
                true,
            );
            relay_root
        } else {
            let relay_root = fixture
                .worker_root
                .parent()
                .unwrap()
                .join("recreated-relay");
            fs::create_dir_all(&relay_root).unwrap();
            relay_root
        };
        operation.phase = MovePhase::Failed;
        let store_id =
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                .unwrap()
                .operational_state()
                .store_id;
        let store_id = if started_hold {
            store_id.unwrap()
        } else {
            "store-that-was-replaced".to_owned()
        };
        operation.in_place_state.fence_dispatch(store_id);
        // The destination harness committed on disk before the worker died.
        write_committed_launch(&fixture.worker_root, &operation.operation_id);
        crate::database::save_move_operation(&operation).unwrap();
        let session = fixture
            .controller
            .state
            .sessions
            .get_mut(LATCH_RELAY_SESSION)
            .unwrap();
        session.state = SessionState::Error;
        session.last_error = Some("worker died after the reload committed".into());
        crate::database::save_session(session).unwrap();
        install_seeded_relay_script(&fixture.worker_root, &relay_root);
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let owner = crate::worker_lifecycle::WorkerPermit::acquire(LATCH_RELAY_SESSION, &admission)
            .unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(owner.scope(async {
                fixture
                    .controller
                    .repair_existing_environment(
                        LATCH_RELAY_SESSION,
                        crate::controller::resume::RetainedWorker::Missing,
                        false,
                        &executor(),
                    )
                    .await
                    .unwrap();
            }));
        let repaired = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(
            repaired.state,
            SessionState::Running,
            "{:?}",
            repaired.last_error
        );
        assert_eq!(repaired.last_profile, IN_PLACE_DESTINATION_PROFILE);
        // The restarted worker was staged from the destination, not the source.
        let staged: serde_json::Value = serde_json::from_slice(
            &fs::read(fixture.worker_root.join("profile/settings.json")).unwrap(),
        )
        .unwrap();
        assert_eq!(staged["profile"], "destination");
        let launch: mj_core::worker_launch::WorkerLaunchConfig =
            serde_json::from_slice(&fs::read(fixture.worker_root.join("launch.json")).unwrap())
                .unwrap();
        // The restarted launch uses the staged profile that the destination
        // staging just filled; the settings check above proves its owner.
        assert_eq!(launch.harness_home, fixture.worker_root.join("profile"));
        assert_eq!(launch.session_id, LATCH_RELAY_SESSION);
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert!(!settled.in_place_state.is_fenced());
        assert!(settled.in_place_state.handoff_complete());
        assert!(settled.is_resolved());
        let relay = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
            .unwrap()
            .operational_state();
        assert!(relay.in_place_move_hold.is_none());
        assert!(subagent_admission_open(&relay_root));
    }

    // Hard-won: in-place Move staged a stale database native session ID over the live worker's ID.
    #[test]
    fn in_place_move_uses_live_native_session_id() {
        if isolated("in_place_move_uses_live_native_session_id") {
            run_case("live-native");
        }
    }

    #[test]
    fn subagent_move_live_same_harness_keeps_current_model() {
        if isolated("subagent_move_live_same_harness_keeps_current_model") {
            run_case("subagent-same");
        }
    }

    #[test]
    fn subagent_move_live_cross_harness_discards_spawn_model() {
        if isolated("subagent_move_live_cross_harness_discards_spawn_model") {
            run_case("subagent-cross");
        }
    }

    #[test]
    fn in_place_move_lost_reply_retry_skips_staging_and_restart() {
        if isolated("in_place_move_lost_reply_retry_skips_staging_and_restart") {
            run_case("lost-reply");
        }
    }

    #[test]
    fn in_place_move_failed_committed_reload_and_dead_recovery_settle_destination_error() {
        if isolated(
            "in_place_move_failed_committed_reload_and_dead_recovery_settle_destination_error",
        ) {
            run_case("failed");
        }
    }

    #[test]
    fn in_place_move_database_failure_after_commit_keeps_fence_until_recovery() {
        if !isolated("in_place_move_database_failure_after_commit_keeps_fence_until_recovery") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        fs::write(relay_root.join("fail-in-place-after-commit"), "test").unwrap();
        let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
        connection.execute_batch("CREATE TRIGGER reject_destination_session BEFORE UPDATE ON sessions WHEN NEW.last_profile = 'claude-destination' BEGIN SELECT RAISE(ABORT, 'injected destination write failure'); END;").unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let executor = executor();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let error = fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut operation,
                        None,
                        &executor,
                        &channels.control,
                        super::super::MoveSourceRelay::default(),
                    )
                    .await
                    .unwrap_err();
                channels.shutdown.shutdown().await.unwrap();
                assert!(
                    format!("{error:#}").contains("injected destination write failure"),
                    "{error:#}"
                );
                assert!(operation.in_place_state.is_fenced());
                assert_eq!(
                    crate::database::load_session_record(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .last_profile,
                    IN_PLACE_SOURCE_PROFILE
                );
                let receipt = mj_core::worker_launch::WorkerLaunchConfig::read(
                    &fixture.worker_root.join("launch.json"),
                )
                .unwrap();
                assert_eq!(
                    receipt.accepted_reload_operation_id.as_deref(),
                    Some(operation.operation_id.as_str())
                );
                let outcome = fixture
                    .controller
                    .finish_move_result(&mut operation, Err(error), &executor)
                    .unwrap();
                assert_eq!(outcome.outcome, "interrupted");
                assert!(
                    crate::database::load_move_operation(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .in_place_state
                        .expected_store_id()
                        .is_some()
                );
                connection
                    .execute_batch("DROP TRIGGER reject_destination_session;")
                    .unwrap();
                fixture.controller.state = crate::database::load_state().unwrap();
                let channels = start_source_relay_manager(&relay_root);
                let outcome = fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        operation,
                        &executor,
                        &channels.control,
                    )
                    .await
                    .unwrap();
                channels.shutdown.shutdown().await.unwrap();
                assert_eq!(outcome.outcome, "failed", "{outcome:?}");
                let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                assert_eq!(session.last_profile, IN_PLACE_DESTINATION_PROFILE);
                assert_eq!(session.state, SessionState::Error);
                assert!(
                    crate::database::load_move_operation(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .in_place_state
                        .expected_store_id()
                        .is_none()
                );
            });
    }

    // Hard-won: #1673: a reload failure was settled and its hold released after a daemon handoff had closed admission.
    #[test]
    fn in_place_move_reload_failure_after_admission_closed_settles_nothing() {
        if !isolated("in_place_move_reload_failure_after_admission_closed_settles_nothing") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        fs::write(relay_root.join("reject-in-place-restart"), "test").unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let executor = RecordingProcessExecutor {
                    refuse_resume: Some("in-place Move reload"),
                    ..executor()
                };
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let error = fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut operation,
                        None,
                        &executor,
                        &channels.control,
                        super::super::MoveSourceRelay::default(),
                    )
                    .await
                    .unwrap_err();
                channels.shutdown.shutdown().await.unwrap();
                assert!(format!("{error:#}").contains("handoff"), "{error:#}");
                // The successor daemon decides: the hold and fence stay, and
                // nothing was written to the session record.
                let hold = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
                    .unwrap()
                    .operational_state()
                    .in_place_move_hold
                    .unwrap();
                assert_eq!(hold.operation_id, operation.operation_id);
                assert!(operation.in_place_state.is_fenced());
                assert_eq!(
                    crate::database::load_session_record(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .last_profile,
                    IN_PLACE_SOURCE_PROFILE
                );
            });
    }

    // Hard-won: #1673: an unbounded in-place reload wait outlived daemon shutdown and cancellation.
    #[test]
    fn in_place_move_interrupt_during_reload_returns_promptly_and_recovery_settles() {
        if !isolated("in_place_move_interrupt_during_reload_returns_promptly_and_recovery_settles")
        {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        fs::write(relay_root.join("stall-in-place-restart-reply"), "test").unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let executor = executor();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let requests = relay_root.join("in-place-move-requests.log");
                let interrupt = async {
                    // The worker has the reload and the reply is stalled.
                    for _ in 0..200 {
                        if fs::read_to_string(&requests)
                            .is_ok_and(|log| log.contains("restart_harness_in_place"))
                        {
                            break;
                        }
                        tokio::time::sleep(std::time::Duration::from_millis(50)).await;
                    }
                    tokio::time::sleep(std::time::Duration::from_millis(200)).await;
                    executor
                        .shutdown
                        .store(true, std::sync::atomic::Ordering::Release);
                    std::time::Instant::now()
                };
                let (result, interrupted_at) = tokio::join!(
                    async {
                        let result = fixture
                            .controller
                            .execute_move(
                                &admission,
                                &mut operation,
                                None,
                                &executor,
                                &channels.control,
                                super::super::MoveSourceRelay::default(),
                            )
                            .await;
                        (result, std::time::Instant::now())
                    },
                    interrupt
                );
                let (result, returned_at) = result;
                channels.shutdown.shutdown().await.unwrap();
                assert!(
                    returned_at.saturating_duration_since(interrupted_at)
                        < std::time::Duration::from_secs(1),
                    "interruption took {:?}",
                    returned_at.saturating_duration_since(interrupted_at)
                );
                let error = format!("{:#}", result.unwrap_err());
                assert!(error.contains("interrupted"), "{error}");
                // The worker's hold and our fence stay for recovery.
                assert!(operation.in_place_state.is_fenced());
                assert_eq!(
                    crate::database::load_session_record(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .last_profile,
                    IN_PLACE_SOURCE_PROFILE
                );
                let hold = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
                    .unwrap()
                    .operational_state()
                    .in_place_move_hold
                    .unwrap();
                assert!(hold.harness_restarted, "{hold:?}");
                // The next daemon settles the Move from the hold.
                fixture.controller.state = crate::database::load_state().unwrap();
                let executor = self::executor();
                let channels = start_source_relay_manager(&relay_root);
                let outcome = fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        operation,
                        &executor,
                        &channels.control,
                    )
                    .await
                    .unwrap();
                channels.shutdown.shutdown().await.unwrap();
                assert_eq!(outcome.outcome, "completed", "{outcome:?}");
                assert_eq!(
                    crate::database::load_session_record(LATCH_RELAY_SESSION)
                        .unwrap()
                        .unwrap()
                        .last_profile,
                    IN_PLACE_DESTINATION_PROFILE
                );
            });
    }

    #[test]
    fn in_place_move_cancelled_after_started_settles_destination_and_installs_recent_handoff() {
        if !isolated(
            "in_place_move_cancelled_after_started_settles_destination_and_installs_recent_handoff",
        ) {
            return;
        }
        use mj_core::relay::{
            RelayCommand, RelayCommandOutcome, RelayRequest, RelayRequestEnvelope,
            RelayResponseBody, RelayResponsePayload,
        };
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Codex);
        let source = fixture.controller.state.sessions[LATCH_RELAY_SESSION].clone();
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        let envelope = |request| RelayRequestEnvelope {
            request_id: "cancel-seed".into(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request,
        };
        let mut seed =
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                .unwrap();
        let history =
            "Keep the source conversation context when cancellation retains destination ownership.";
        seed.handle(envelope(RelayRequest::Submit {
            command_id: "cmd-cancel-history".into(),
            command: RelayCommand::Prompt {
                prompt: vec![agent_client_protocol::v1::schema::ContentBlock::from(
                    history,
                )],
            },
        }));
        assert_eq!(seed.claim_pending_commands(true).unwrap().len(), 1);
        seed.handle(envelope(RelayRequest::Submit {
            command_id: "cmd-existing-user".into(),
            command: RelayCommand::Prompt {
                prompt: vec![agent_client_protocol::v1::schema::ContentBlock::from(
                    "existing queued user work",
                )],
            },
        }));
        let store = seed.operational_state().store_id.unwrap();
        let held = seed.handle(envelope(RelayRequest::HoldInPlaceMoveDispatch {
            operation_id: operation.operation_id.clone(),
            expected_store_id: store.clone(),
        }));
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::InPlaceMoveDispatchHeld {
                    captured_pending_command_ids,
                },
        } = held.body
        else {
            panic!("hold expected")
        };
        assert_eq!(captured_pending_command_ids, ["cmd-existing-user"]);
        seed.record_command_completed(
            "cmd-cancel-history",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
        drop(seed);
        operation.in_place_state.fence_dispatch(store.clone());
        operation
            .in_place_state
            .record_held_command_ids(captured_pending_command_ids);
        crate::database::save_move_operation(&operation).unwrap();
        tokio::runtime::Builder::new_current_thread().enable_all().build().unwrap().block_on(async {
            let executor = executor();
            let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
            let channels = start_source_relay_manager(&relay_root);
            let mut relay = super::super::MoveSourceRelay::lease(&admission, &channels.control, LATCH_RELAY_SESSION).await.unwrap();
            let owner = relay.owner().unwrap();
            fixture.controller.apply_in_place_destination(&operation).unwrap();
            let backend = mj_core::targets::TargetLocator::LocalBare { worker_root: fixture.worker_root.to_string_lossy().into_owned() };
            let candidate = mj_core::relay::new_command_id("cancel-candidate").unwrap();
            owner.scope_blocking(|| fixture.controller.prepare_worker_files_for(LATCH_RELAY_SESSION, &backend, fixture.worker_root.to_str().unwrap(), &executor, mj_worker_staging::worker_binary::WorkerFilePreparation::StageCandidate { operation_id: operation.operation_id.clone(), expected_store_id: store.clone(), candidate_id: candidate.clone(), worker_protocol: mj_core::relay::RELAY_PROTOCOL_VERSION }, mj_worker_staging::worker_binary::LaunchHistory::Stored)).unwrap();
            let launch = fixture.controller.current_worker_launch_config(LATCH_RELAY_SESSION, &backend).unwrap();
            let conn = relay.0.as_mut().unwrap().connection_mut();
            conn.client.restart_harness_in_place(&operation.operation_id, &store, Box::new(launch), Some(candidate)).await.unwrap();
            let hold = conn.client.status().await.unwrap().in_place_move_hold.unwrap();
            assert!(matches!(hold.reload_phase, Some(mj_core::relay::InPlaceReloadPhase::Started)));
            // The reply was lost before the controller published destination B.
            fixture.controller.state.sessions.insert(LATCH_RELAY_SESSION.into(), source);
            let stale = format!("{}: stale cancellation failure", mj_core::state::MOVE_FAILURE_PREFIX);
            {
                let session = fixture
                    .controller
                    .state
                    .sessions
                    .get_mut(LATCH_RELAY_SESSION)
                    .unwrap();
                session.last_error = Some(stale);
                crate::database::save_session(session).unwrap();
            }
            assert_eq!(crate::database::load_session_record(LATCH_RELAY_SESSION).unwrap().unwrap().last_profile, IN_PLACE_SOURCE_PROFILE);
            drop(relay);
            channels.shutdown.shutdown().await.unwrap();
            operation.cancellation_requested = true;
            operation.queue = ResumeQueueDisposition::Start;
            operation.quota_stop_reason = Some("quota exhausted".into());
            operation.quota_continuation = Some(mj_core::state::QuotaMoveContinuation::Prompt);
            operation.in_place_continuation_command_id = Some("cmd-must-not-continue".into());
            crate::database::save_move_operation(&operation).unwrap();
            let channels = start_source_relay_manager(&relay_root);
            let outcome = fixture.controller.recover_move_managed_controlled(&admission, operation, &executor, &channels.control).await.unwrap();
            channels.shutdown.shutdown().await.unwrap();
            assert_eq!(outcome.outcome, "cancelled", "{outcome:?}");
            assert!(outcome.error.as_deref().unwrap().contains("destination retained"));
            let record = crate::database::load_session_record(LATCH_RELAY_SESSION).unwrap().unwrap();
            assert_eq!(record.last_profile, IN_PLACE_DESTINATION_PROFILE);
            assert_eq!(record.harness_kind, HarnessKind::Claude);
            assert_eq!(record.last_error, None);
            assert_eq!(
                fixture.controller.state.sessions[LATCH_RELAY_SESSION].last_error,
                None,
                "the in-memory view must clear the stale Move failure too"
            );
            let operation = crate::database::load_move_operation(LATCH_RELAY_SESSION).unwrap().unwrap();
            assert!(operation.in_place_state.handoff_complete());
            assert!(!operation.in_place_state.is_fenced());
            assert!(operation.in_place_state.held_command_ids().is_empty());
            let snapshot = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root).unwrap();
            assert!(snapshot.in_place_move_hold.is_none());
            assert!(!snapshot.handled_commands.contains_key("cmd-must-not-continue"));
            assert_eq!(snapshot.dispatches["cmd-existing-user"].state, mj_core::relay::RelayDispatchState::InFlight);
            assert!(snapshot.pending_prompt_context.is_none());
            let context = snapshot.frozen_prompt_contexts.get("cmd-existing-user").expect("started command retains the handoff");
            assert!(context.contains(history), "{context}");
            let requests = fs::read_to_string(relay_root.join("in-place-move-requests.log")).unwrap();
            assert!(!requests.contains("submit_front"));
            assert!(!requests.contains("discard_held_move_commands"));
        });
    }

    fn run_case(mode: &str) {
        let _writer = crate::database::install_isolated_test_writer();
        let destination_kind = if mode == "subagent-cross" {
            HarnessKind::Codex
        } else {
            HarnessKind::Claude
        };
        let mut fixture = in_place_fixture(destination_kind, HarnessKind::Claude);
        if mode == "live-native" {
            let session = fixture
                .controller
                .state
                .sessions
                .get_mut(LATCH_RELAY_SESSION)
                .unwrap();
            session.native_session_id = Some("stale-native".into());
            crate::database::save_session(session).unwrap();
        }
        let source_session = fixture.controller.state.sessions[LATCH_RELAY_SESSION].clone();
        let relay_root = seed_source_relay(&fixture.worker_root);
        if mode.starts_with("subagent-") {
            let mut parent = source_session.clone();
            parent.id = "parent-move".into();
            parent.target = Some(Box::new(TargetLocator::LocalBare {
                worker_root: fixture.worker_root.parent().unwrap().join(&parent.id),
            }));
            crate::database::save_session(&parent).unwrap();
            let relation: mj_core::subagent::SubagentRecord =
                serde_json::from_value(serde_json::json!({
                    "child_session_id": source_session.id, "parent_session_id": parent.id,
                    "task_name": "move child", "profile_id": IN_PLACE_SOURCE_PROFILE,
                    "working_directory": "", "initial_prompt": "work", "request_key": "live-child",
                    "model": "stale-spawn-model", "created_at": source_session.created_at
                }))
                .unwrap();
            crate::database::save_subagent_session(&source_session, &relation).unwrap();
            fixture.controller.state = crate::database::load_state().unwrap();
            let group = mj_core::continuation::GeneratedPrompt::subagent_spawn_id(
                &relation.kind.startup_request_key(&relation.request_key),
            );
            let prompt = crate::database::startup_step_id(&group, "prompt");
            let mut seed =
                mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                    .unwrap();
            seed.handle(mj_core::relay::RelayRequestEnvelope {
                request_id: "seed-assignment".into(),
                protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                request: mj_core::relay::RelayRequest::Submit {
                    command_id: prompt.clone(),
                    command: mj_core::relay::RelayCommand::Prompt {
                        prompt: vec![agent_client_protocol::v1::schema::ContentBlock::from(
                            "original assignment",
                        )],
                    },
                },
            });
            assert_eq!(seed.claim_pending_commands(true).unwrap().len(), 1);
            seed.record_command_completed(
                &prompt,
                mj_core::relay::RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            )
            .unwrap();
        }
        let before = live_files(&fixture.worker_root);
        let marker = match mode {
            "refused" => Some("reject-in-place-restart"),
            "lost-reply" => Some("lose-in-place-restart-reply"),
            "failed" => Some("fail-in-place-after-commit"),
            _ => None,
        };
        if let Some(marker) = marker {
            fs::write(relay_root.join(marker), "test").unwrap();
        }
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let executor = executor();
                let admission =
                    crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
                let result = fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut operation,
                        None,
                        &executor,
                        &channels.control,
                        super::super::MoveSourceRelay::default(),
                    )
                    .await;
                channels.shutdown.shutdown().await.unwrap();
                match mode {
                    "refused" => {
                        assert!(result.is_err());
                        assert_eq!(live_files(&fixture.worker_root), before);
                        assert_candidates_empty(&fixture.worker_root);
                        assert!(!operation.in_place_state.is_fenced());
                        assert!(operation.in_place_state.held_command_ids().is_empty());
                        let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap();
                        assert_eq!(session.last_profile, IN_PLACE_SOURCE_PROFILE);
                        assert_eq!(session.state, SessionState::Running);
                        let relay =
                            mj_worker::stand_in_relay::read_relay_snapshot(&relay_root).unwrap();
                        assert!(relay.operational_state().in_place_move_hold.is_none());
                    }
                    "success" | "live-native" | "subagent-same" | "subagent-cross" => {
                        result.unwrap();
                        let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap();
                        assert_eq!(session.last_profile, IN_PLACE_DESTINATION_PROFILE);
                        assert_eq!(session.state, SessionState::Running);
                        assert_candidates_empty(&fixture.worker_root);
                        let launch = mj_core::worker_launch::WorkerLaunchConfig::read(
                            &fixture.worker_root.join("launch.json"),
                        )
                        .unwrap();
                        assert_eq!(
                            launch.accepted_reload_operation_id.as_deref(),
                            Some(operation.operation_id.as_str())
                        );
                        if mode == "live-native" {
                            assert_eq!(launch.native_session_id.as_deref(), Some("native-session"));
                            assert_eq!(
                                session.native_session_id.as_deref(),
                                Some("native-session")
                            );
                        }
                        if mode.starts_with("subagent-") {
                            assert_eq!(launch.initial_model, None);
                            assert_eq!(executor.move_stop_calls(), 0);
                        }
                        if destination_kind == HarnessKind::Claude {
                            assert!(
                                fs::read_to_string(
                                    fixture.worker_root.join("profile/settings.json")
                                )
                                .unwrap()
                                .contains("destination")
                            );
                        }
                    }
                    "lost-reply" => {
                        assert!(result.is_err());
                        assert!(operation.in_place_state.is_fenced());
                        assert_eq!(
                            crate::database::load_session_record(LATCH_RELAY_SESSION)
                                .unwrap()
                                .unwrap()
                                .last_profile,
                            IN_PLACE_SOURCE_PROFILE
                        );
                        fs::write(
                            fixture.worker_root.join("profile/settings.json"),
                            "worker-configured destination",
                        )
                        .unwrap();
                        fs::write(
                            fixture.destination_home.join("settings.json"),
                            "invalid canonical settings: staging must be skipped",
                        )
                        .unwrap();
                        // A restart that already committed under an older worker
                        // must settle forward without sending a new reload.
                        let channels = crate::session_manager::spawn_session_manager().unwrap();
                        let mut legacy =
                            latch_relay_target(&relay_root, None, ReleaseSupport::Supported, false);
                        legacy
                            .spec
                            .env
                            .insert(LATCH_RELAY_MAX_PROTOCOL.into(), "92".into());
                        channels.targets.send(vec![legacy]).unwrap();
                        let outcome = fixture
                            .controller
                            .recover_move_managed_controlled(
                                &admission,
                                operation.clone(),
                                &executor,
                                &channels.control,
                            )
                            .await
                            .unwrap();
                        channels.shutdown.shutdown().await.unwrap();
                        assert_eq!(outcome.outcome, "completed", "{outcome:?}");
                        assert_eq!(
                            fs::read_to_string(fixture.worker_root.join("profile/settings.json"))
                                .unwrap(),
                            "worker-configured destination"
                        );
                        assert_eq!(
                            crate::database::load_session_record(LATCH_RELAY_SESSION)
                                .unwrap()
                                .unwrap()
                                .last_profile,
                            IN_PLACE_DESTINATION_PROFILE
                        );
                        assert_eq!(
                            fs::read_to_string(relay_root.join("in-place-move-requests.log"))
                                .unwrap()
                                .matches("restart_harness_in_place")
                                .count(),
                            1
                        );
                        assert_candidates_empty(&fixture.worker_root);
                    }
                    "failed" => {
                        let error = result.unwrap_err();
                        let outcome = fixture
                            .controller
                            .finish_move_result(&mut operation, Err(error), &executor)
                            .unwrap();
                        let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap();
                        assert_eq!(session.last_profile, IN_PLACE_DESTINATION_PROFILE);
                        assert_eq!(session.state, SessionState::Error);
                        assert_eq!(
                            session.last_error.as_deref(),
                            Some("replacement harness failed after commit")
                        );
                        assert_eq!(
                            outcome.public_error, None,
                            "the raw post-commit reload diagnostic is not published"
                        );
                        assert!(!operation.in_place_state.is_fenced());
                        assert_eq!(operation.phase, MovePhase::Failed);
                        let committed = live_files(&fixture.worker_root);
                        // Recreate the daemon crash window: worker committed B and
                        // wrote its exit failure, while the database still names A.
                        crate::database::save_session(&source_session).unwrap();
                        fixture
                            .controller
                            .state
                            .sessions
                            .insert(LATCH_RELAY_SESSION.into(), source_session);
                        operation.phase = MovePhase::Capturing;
                        operation.error = None;
                        let store_id = mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
                            .unwrap()
                            .operational_state()
                            .store_id
                            .unwrap();
                        operation.in_place_state.fence_dispatch(store_id);
                        crate::database::save_move_operation(&operation).unwrap();
                        let channels = start_source_relay_manager(&relay_root);
                        let outcome = fixture
                            .controller
                            .recover_move_managed_controlled(
                                &admission,
                                operation.clone(),
                                &executor,
                                &channels.control,
                            )
                            .await
                            .unwrap();
                        channels.shutdown.shutdown().await.unwrap();
                        assert_eq!(outcome.outcome, "failed", "{outcome:?}");
                        let session = crate::database::load_session_record(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap();
                        assert_eq!(session.last_profile, IN_PLACE_DESTINATION_PROFILE);
                        assert_eq!(session.state, SessionState::Error);
                        assert_eq!(
                            session.last_error.as_deref(),
                            Some("replacement harness failed after commit")
                        );
                        assert!(
                            crate::database::load_move_operation(LATCH_RELAY_SESSION)
                                .unwrap()
                                .unwrap()
                                .in_place_state
                                .expected_store_id()
                                .is_none()
                        );
                        assert_eq!(live_files(&fixture.worker_root), committed);
                    }
                    _ => unreachable!(),
                }
            });
    }
    fn subagent_admission_open(relay_root: &std::path::Path) -> bool {
        let path = relay_root
            .parent()
            .unwrap()
            .join(LATCH_RELAY_SESSION)
            .join("subagents.json");
        let queue: serde_json::Value = serde_json::from_slice(&fs::read(path).unwrap()).unwrap();
        queue["mutating_admission_open"].as_bool().unwrap()
    }

    fn write_committed_launch(worker_root: &std::path::Path, operation_id: &str) {
        fs::write(
            worker_root.join("launch.json"),
            serde_json::json!({
                "session_id": LATCH_RELAY_SESSION,
                "harness": "claude",
                "bridge_command": "/usr/bin/false",
                "bridge_args": [],
                "environment": {},
                "cwd": "workspace",
                "execution_policy": true,
                "accepted_reload_operation_id": operation_id,
            })
            .to_string(),
        )
        .unwrap();
    }

    /// A lost reply to `HoldInPlaceMoveDispatch` leaves the worker's hold
    /// durable. The Move must keep its fence and closed sub-agent admission,
    /// and the same operation must complete on retry.
    #[test]
    fn lost_hold_reply_keeps_the_fence_and_the_same_operation_finishes() {
        if !isolated("lost_hold_reply_keeps_the_fence_and_the_same_operation_finishes") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        fs::write(relay_root.join("lose-in-place-hold-reply"), b"test").unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        let first_id = operation.operation_id.clone();
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async {
            let channels = start_source_relay_manager(&relay_root);
            let executor = executor();
            let error = fixture
                .controller
                .execute_move(
                    &admission,
                    &mut operation,
                    None,
                    &executor,
                    &channels.control,
                    MoveSourceRelay::default(),
                )
                .await
                .unwrap_err();
            // The worker committed the hold before its reply was lost.
            assert!(operation.in_place_state.is_fenced(), "{error:#}");
            assert_eq!(operation.operation_id, first_id);
            let outcome = fixture
                .controller
                .finish_move_result(&mut operation, Err(error), &executor)
                .unwrap();
            assert_eq!(outcome.outcome, "interrupted", "{outcome:?}");
            // The lost reply is ambiguous, so sub-agent admission stays closed.
            assert!(
                !subagent_admission_open(&relay_root),
                "a lost hold reply must not reopen sub-agent admission"
            );
            channels.shutdown.shutdown().await.unwrap();
        });
        let interrupted = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(interrupted.operation_id, first_id);
        assert!(interrupted.in_place_state.is_fenced());
        fixture.controller.state = crate::database::load_state().unwrap();

        runtime.block_on(async {
            let channels = start_source_relay_manager(&relay_root);
            let executor = executor();
            let mut retried = crate::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            fixture
                .controller
                .execute_move(
                    &admission,
                    &mut retried,
                    None,
                    &executor,
                    &channels.control,
                    MoveSourceRelay::default(),
                )
                .await
                .unwrap();
            let outcome = fixture
                .controller
                .finish_move_result(&mut retried, Ok(()), &executor)
                .unwrap();
            assert_eq!(outcome.outcome, "completed", "{outcome:?}");
            assert_eq!(outcome.operation_id, first_id);
            channels.shutdown.shutdown().await.unwrap();
        });
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.operation_id, first_id);
        assert!(!settled.in_place_state.is_fenced());
        assert!(subagent_admission_open(&relay_root));
    }

    /// An `Internal` error is raised after the hold was committed, exactly like
    /// a failed snapshot persist. It is ambiguous: keep the fence, finish the
    /// same operation on retry, and never reopen admission on the failure.
    #[test]
    fn internal_hold_error_after_commit_keeps_the_fence_until_retry() {
        if !isolated("internal_hold_error_after_commit_keeps_the_fence_until_retry") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        fs::write(relay_root.join("internal-in-place-hold"), b"test").unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        let first_id = operation.operation_id.clone();
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let executor = executor();
                let error = fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut operation,
                        None,
                        &executor,
                        &channels.control,
                        MoveSourceRelay::default(),
                    )
                    .await
                    .unwrap_err();
                assert!(
                    format!("{error:#}").contains("persist relay snapshot failed after commit"),
                    "{error:#}"
                );
                assert!(operation.in_place_state.is_fenced());
                let outcome = fixture
                    .controller
                    .finish_move_result(&mut operation, Err(error), &executor)
                    .unwrap();
                assert_eq!(outcome.outcome, "interrupted", "{outcome:?}");
                assert!(
                    !subagent_admission_open(&relay_root),
                    "a committed hold with a failed reply must not reopen sub-agent admission"
                );

                // The retry reuses the committed hold and finishes the Move.
                let mut retried = crate::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut retried,
                        None,
                        &executor,
                        &channels.control,
                        MoveSourceRelay::default(),
                    )
                    .await
                    .unwrap();
                let outcome = fixture
                    .controller
                    .finish_move_result(&mut retried, Ok(()), &executor)
                    .unwrap();
                assert_eq!(outcome.outcome, "completed", "{outcome:?}");
                assert_eq!(outcome.operation_id, first_id);
                channels.shutdown.shutdown().await.unwrap();
            });
        assert!(subagent_admission_open(&relay_root));
    }

    /// A typed pre-commit refusal proves the worker holds nothing: the Move
    /// clears its fence and reopens sub-agent admission.
    #[test]
    fn rejected_hold_before_commit_clears_the_fence_and_reopens_admission() {
        if !isolated("rejected_hold_before_commit_clears_the_fence_and_reopens_admission") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        fs::write(relay_root.join("reject-in-place-hold"), b"test").unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let executor = executor();
                let error = fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut operation,
                        None,
                        &executor,
                        &channels.control,
                        MoveSourceRelay::default(),
                    )
                    .await
                    .unwrap_err();
                assert!(
                    format!("{error:#}").contains("dispatch is already held"),
                    "{error:#}"
                );
                assert!(
                    !operation.in_place_state.is_fenced(),
                    "a pre-commit refusal must clear the credential fence"
                );
                assert!(
                    subagent_admission_open(&relay_root),
                    "a pre-commit refusal must reopen sub-agent admission"
                );
                channels.shutdown.shutdown().await.unwrap();
            });
    }

    /// A retried `DispatchReleased` Move finishes the idempotent release
    /// instead of entering the cross-target suspend path, and no stale
    /// process-local queue hold survives it.
    #[test]
    fn retrying_dispatch_released_releases_and_clears_the_queue_hold() {
        if !isolated("retrying_dispatch_released_releases_and_clears_the_queue_hold") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::DispatchReleased;
        operation.queue_admission_started = true;
        operation.in_place_state.mark_handoff_complete();
        let store_id =
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                .unwrap()
                .operational_state()
                .store_id
                .unwrap();
        operation.in_place_state.fence_dispatch(store_id);
        mj_worker::stand_in_relay::seed_in_place_hold(&relay_root, &operation.operation_id, true);
        crate::database::save_move_operation(&operation).unwrap();
        // What a daemon restarted at `DispatchReleased` reconstructs.
        restore_move_queue_hold(&operation);
        assert!(move_has_pending_queue(LATCH_RELAY_SESSION));
        assert!(move_owns_session(LATCH_RELAY_SESSION));
        let mut session = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        session.last_error = Some(format!(
            "{} Move failed: interrupted while releasing dispatch",
            mj_core::state::MOVE_FAILURE_PREFIX
        ));
        crate::database::save_lifecycle_session(&session).unwrap();
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let executor = executor();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                fixture
                    .controller
                    .execute_move(
                        &admission,
                        &mut operation,
                        None,
                        &executor,
                        &channels.control,
                        MoveSourceRelay::default(),
                    )
                    .await
                    .unwrap();
                let outcome = fixture
                    .controller
                    .finish_move_result(&mut operation, Ok(()), &executor)
                    .unwrap();
                assert_eq!(outcome.outcome, "completed", "{outcome:?}");
                channels.shutdown.shutdown().await.unwrap();
            });
        assert_eq!(operation.phase, MovePhase::Completed);
        assert!(!move_has_pending_queue(LATCH_RELAY_SESSION));
        assert!(!move_owns_session(LATCH_RELAY_SESSION));
        let record = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(record.last_error, None);
        assert!(!move_refuses_command(
            LATCH_RELAY_SESSION,
            &mj_core::relay::RelayCommand::Prompt {
                prompt: mj_core::continuation::prompt_blocks(),
            }
        ));
        assert_eq!(
            executor.move_stop_calls(),
            0,
            "a retried release must not suspend the source"
        );
        assert!(
            mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
                .unwrap()
                .operational_state()
                .in_place_move_hold
                .is_none()
        );
    }

    /// A `DispatchReleased` row whose recorded store no longer exists
    /// completes: the recreated relay cannot carry the old hold.
    #[test]
    fn dispatch_released_with_a_recreated_store_completes_without_a_release() {
        if !isolated("dispatch_released_with_a_recreated_store_completes_without_a_release") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::DispatchReleased;
        operation.queue_admission_started = true;
        operation.in_place_state.mark_handoff_complete();
        operation
            .in_place_state
            .fence_dispatch("store-that-was-replaced".into());
        crate::database::save_move_operation(&operation).unwrap();
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let outcome = fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        crate::database::load_move_operation(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap(),
                        &executor(),
                        &channels.control,
                    )
                    .await
                    .unwrap();
                assert_eq!(outcome.outcome, "completed", "{outcome:?}");
                channels.shutdown.shutdown().await.unwrap();
            });
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.phase, MovePhase::Completed);
        assert!(!settled.in_place_state.is_fenced());
        assert!(settled.queue_admission_finished);
        let requests =
            fs::read_to_string(relay_root.join("in-place-move-requests.log")).unwrap_or_default();
        assert!(
            !requests.contains("release_in_place_move_dispatch"),
            "a recreated store with no hold needs no release: {requests}"
        );
    }

    /// A cancelled fenced Move on a recreated store settles cleanly instead of
    /// refusing, and keeps the source because no launch committed.
    #[test]
    fn cancelled_fenced_move_settles_on_a_recreated_store() {
        if !isolated("cancelled_fenced_move_settles_on_a_recreated_store") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Failed;
        operation.cancellation_requested = true;
        operation
            .in_place_state
            .fence_dispatch("store-that-was-replaced".into());
        crate::database::save_move_operation(&operation).unwrap();
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let outcome = fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        crate::database::load_move_operation(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap(),
                        &executor(),
                        &channels.control,
                    )
                    .await
                    .unwrap();
                assert_eq!(outcome.outcome, "cancelled", "{outcome:?}");
                channels.shutdown.shutdown().await.unwrap();
            });
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.phase, MovePhase::Cancelled);
        assert!(!settled.in_place_state.is_fenced());
        assert!(settled.queue_admission_finished);
        let record = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(record.last_profile, IN_PLACE_SOURCE_PROFILE);
    }

    /// An active non-cancelled fenced Move whose store was recreated settles
    /// as failed through the same reconciliation, deciding `started` from the
    /// committed launch rather than re-executing the Move.
    #[test]
    fn active_fenced_move_on_a_recreated_store_settles_as_failed() {
        if !isolated("active_fenced_move_on_a_recreated_store_settles_as_failed") {
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let mut fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = seed_source_relay(&fixture.worker_root);
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Capturing;
        operation
            .in_place_state
            .fence_dispatch("store-that-was-replaced".into());
        write_committed_launch(&fixture.worker_root, &operation.operation_id);
        crate::database::save_move_operation(&operation).unwrap();
        let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
        let executor = executor();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let channels = start_source_relay_manager(&relay_root);
                let outcome = fixture
                    .controller
                    .recover_move_managed_controlled(
                        &admission,
                        crate::database::load_move_operation(LATCH_RELAY_SESSION)
                            .unwrap()
                            .unwrap(),
                        &executor,
                        &channels.control,
                    )
                    .await
                    .unwrap();
                assert_eq!(outcome.outcome, "failed", "{outcome:?}");
                channels.shutdown.shutdown().await.unwrap();
            });
        let settled = crate::database::load_move_operation(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(settled.phase, MovePhase::Failed);
        assert!(!settled.in_place_state.is_fenced());
        let record = crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap();
        assert_eq!(
            record.last_profile, IN_PLACE_DESTINATION_PROFILE,
            "the committed launch proves the destination was applied"
        );
        assert_eq!(
            executor.move_stop_calls(),
            0,
            "settling a changed store must not re-execute the Move"
        );
    }
}

mod direct_peer_route {
    use std::collections::BTreeMap;
    use std::io::Read;
    use std::sync::Mutex;

    use mj_core::ec2_records::Ec2InstanceRef;
    use mj_core::state::GrantedMoveKey;
    use mj_core::targets::{
        CommandExecutor, CommandOutput, CommandSpec, DeadlinePause, SshTarget, TargetLocator,
    };

    use super::super::transport::DirectPeerConfig;
    use super::super::transport::ec2_grant::{
        Ec2ApiError, Ec2GrantKey, Ec2GrantRoute, Ec2GrantTarget, Ec2IngressRule,
        Ec2InstanceNetwork, Ec2SecurityGroupClient,
    };
    use super::super::{drop_credentials_removed_by_transfer, try_build_direct_peer_config};
    use super::KeepTransferOptions;

    const HOST_KEY: &str = "ssh-ed25519 AAAAhost";

    /// Answers each host's one probe call with `home`, a host key and, for
    /// container hosts, the discovered host worker; records every call.
    struct ProbeExecutor {
        /// Substring of the SSH destination -> stdout of the probe.
        replies: BTreeMap<&'static str, String>,
        calls: Mutex<Vec<String>>,
    }

    impl ProbeExecutor {
        fn new(replies: &[(&'static str, Option<&str>)]) -> Self {
            Self {
                replies: replies
                    .iter()
                    .map(|(host, worker)| {
                        let mut out = format!("/home/ubuntu\n{HOST_KEY}\n");
                        out.push_str(worker.unwrap_or(""));
                        out.push('\n');
                        (*host, out)
                    })
                    .collect(),
                calls: Mutex::new(Vec::new()),
            }
        }

        fn calls(&self) -> Vec<String> {
            self.calls.lock().unwrap().clone()
        }
    }

    impl CommandExecutor for ProbeExecutor {
        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            let line = command.args.join(" ");
            self.calls.lock().unwrap().push(line.clone());
            let stdout = self
                .replies
                .iter()
                .find(|(host, _)| line.contains(**host))
                .map(|(_, out)| out.clone().into_bytes())
                .unwrap_or_default();
            Ok(CommandOutput {
                status: 0,
                stdout,
                stderr: Vec::new(),
            })
        }
        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            _input: &mut (dyn Read + Send),
        ) -> anyhow::Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_without_deadline(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> anyhow::Result<CommandOutput> {
            self.execute_with_stdin(command, input)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> DeadlinePause {
            DeadlinePause::none()
        }
    }

    /// In-memory EC2 API; any rule call is a test failure.
    #[derive(Default)]
    struct FakeEc2 {
        instances: BTreeMap<String, Ec2InstanceNetwork>,
    }

    impl Ec2SecurityGroupClient for FakeEc2 {
        fn authorize_ingress(
            &self,
            _: &Ec2GrantKey,
            _: &Ec2GrantRoute,
            _: &str,
        ) -> Result<(), Ec2ApiError> {
            unreachable!("building a peer config never changes security groups")
        }
        fn revoke_ingress(&self, _: &Ec2GrantKey, _: &Ec2GrantRoute) -> Result<(), Ec2ApiError> {
            unreachable!("building a peer config never changes security groups")
        }
        fn describe_ingress_rules(
            &self,
            _: &str,
            _: Option<&str>,
            _: Option<&str>,
        ) -> Result<Vec<Ec2IngressRule>, Ec2ApiError> {
            unreachable!("building a peer config never reads security groups")
        }
        fn describe_instance(
            &self,
            instance_id: &str,
            _: Option<&str>,
            _: Option<&str>,
        ) -> Result<Ec2InstanceNetwork, Ec2ApiError> {
            self.instances
                .get(instance_id)
                .cloned()
                .ok_or_else(|| Ec2ApiError::Other(format!("no instance {instance_id}")))
        }
    }

    fn network(vpc: &str, private: &str, public: &str, sg: &str) -> Ec2InstanceNetwork {
        Ec2InstanceNetwork {
            vpc_id: Some(vpc.into()),
            private_ip: Some(private.into()),
            public_ip: Some(public.into()),
            security_group_ids: vec![sg.into()],
        }
    }

    fn ssh(destination: &str) -> SshTarget {
        SshTarget {
            destination: destination.into(),
            ssh_args: vec![],
            os: Default::default(),
        }
    }

    fn podman(destination: &str) -> TargetLocator {
        TargetLocator::SshPodman {
            ssh: ssh(destination),
            container_id: "c1".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }
    }

    fn nitro(destination: &str) -> TargetLocator {
        TargetLocator::SshNitro {
            ssh: ssh(destination),
            container_id: "vm1".into(),
            borrowed_from: None,
        }
    }

    /// Records name `i-src` / `i-dst` by SSH destination host.
    fn ec2_records(
        locator: &TargetLocator,
        known: &[(&str, &str, &str, Option<&str>)],
    ) -> Option<Ec2InstanceRef> {
        let ssh = match locator {
            TargetLocator::SshPodman { ssh, .. }
            | TargetLocator::SshNitro { ssh, .. }
            | TargetLocator::SshBare { ssh, .. } => ssh,
            _ => return None,
        };
        known
            .iter()
            .find(|(host, ..)| ssh.destination.ends_with(host))
            .map(|(_, id, region, profile)| Ec2InstanceRef {
                instance_id: (*id).into(),
                region: (*region).into(),
                account: None,
                aws_profile: profile.map(ToOwned::to_owned),
            })
    }

    fn build(
        source: &TargetLocator,
        destination: &TargetLocator,
        executor: &ProbeExecutor,
        ec2: &FakeEc2,
        known: &[(&str, &str, &str, Option<&str>)],
    ) -> Option<DirectPeerConfig> {
        try_build_direct_peer_config(
            "op-1",
            source,
            "/work/src",
            destination,
            "/work/dst",
            KeepTransferOptions::default(),
            executor,
            ec2,
            &|locator| ec2_records(locator, known),
        )
    }

    fn grant(sg: &str, cidr: &str, region: Option<&str>, profile: Option<&str>) -> Ec2GrantTarget {
        Ec2GrantTarget::new(
            Ec2GrantKey::ssh(sg, cidr),
            Ec2GrantRoute::new(region.map(Into::into), profile.map(Into::into)),
        )
    }

    const SRC_BIN: &str = "/home/ubuntu/.local/share/hel/workers/worker-binaries/abc/hel";
    const DST_BIN: &str = "/home/ubuntu/.local/share/hel/microvm/hel";

    #[test]
    fn podman_and_nitro_hosts_in_one_vpc_talk_over_private_ips_with_per_grant_scope() {
        let executor =
            ProbeExecutor::new(&[("54.0.0.1", Some(SRC_BIN)), ("54.0.0.2", Some(DST_BIN))]);
        let ec2 = FakeEc2 {
            instances: BTreeMap::from([
                (
                    "i-src".into(),
                    network("vpc-1", "10.0.0.5", "54.0.0.1", "sg-src"),
                ),
                (
                    "i-dst".into(),
                    network("vpc-1", "10.0.0.6", "54.0.0.2", "sg-dst"),
                ),
            ]),
        };
        let peer = build(
            &podman("ubuntu@54.0.0.1"),
            &nitro("ubuntu@54.0.0.2"),
            &executor,
            &ec2,
            &[
                ("54.0.0.1", "i-src", "us-east-2", Some("team")),
                ("54.0.0.2", "i-dst", "us-east-2", Some("team")),
            ],
        )
        .expect("podman and nitro hosts support direct Move");

        assert_eq!(
            executor.calls().len(),
            2,
            "one SSH probe per host, no extras"
        );
        assert_eq!(peer.source_address, "10.0.0.5");
        assert_eq!(peer.destination_address, "10.0.0.6");
        assert_eq!(peer.destination_ssh_destination, "ubuntu@10.0.0.6");
        assert_eq!(peer.source_ssh_destination, "ubuntu@10.0.0.5");
        let scoped = |sg: &str, cidr: &str| grant(sg, cidr, Some("us-east-2"), Some("team"));
        assert_eq!(
            peer.destination_ec2_grant,
            Some(scoped("sg-dst", "10.0.0.5/32"))
        );
        assert_eq!(peer.source_ec2_grant, Some(scoped("sg-src", "10.0.0.6/32")));
        // Stream commands run in the container; authorized_keys on the host.
        assert_eq!(peer.source_worker_bin, "/work/src/hel");
        assert_eq!(peer.destination_worker_bin, "/work/dst/hel");
        assert_eq!(peer.source_host_worker_bin, SRC_BIN);
        assert_eq!(peer.destination_host_worker_bin, DST_BIN);
    }

    #[test]
    fn other_vpc_or_region_uses_public_ips_with_each_sides_region_and_profile() {
        let executor =
            ProbeExecutor::new(&[("54.0.0.1", Some(SRC_BIN)), ("54.0.0.2", Some(SRC_BIN))]);
        let ec2 = FakeEc2 {
            instances: BTreeMap::from([
                (
                    "i-src".into(),
                    network("vpc-1", "10.0.0.5", "54.0.0.1", "sg-src"),
                ),
                (
                    "i-dst".into(),
                    network("vpc-2", "10.1.0.5", "54.0.0.2", "sg-dst"),
                ),
            ]),
        };
        let peer = build(
            &podman("ubuntu@54.0.0.1"),
            &podman("ubuntu@54.0.0.2"),
            &executor,
            &ec2,
            &[
                ("54.0.0.1", "i-src", "us-east-2", Some("a")),
                ("54.0.0.2", "i-dst", "eu-west-1", None),
            ],
        )
        .unwrap();
        assert_eq!(peer.source_address, "54.0.0.1");
        assert_eq!(peer.destination_address, "54.0.0.2");
        assert_eq!(peer.destination_ssh_destination, "ubuntu@54.0.0.2");
        assert_eq!(
            peer.destination_ec2_grant,
            Some(grant("sg-dst", "54.0.0.1/32", Some("eu-west-1"), None))
        );
        assert_eq!(
            peer.source_ec2_grant,
            Some(grant("sg-src", "54.0.0.2/32", Some("us-east-2"), Some("a")))
        );
    }

    #[test]
    fn one_sided_ec2_grants_only_for_a_literal_ipv4_peer_never_a_hostname() {
        let ec2 = FakeEc2 {
            instances: BTreeMap::from([(
                "i-dst".into(),
                network("vpc-1", "10.0.0.6", "54.0.0.2", "sg-dst"),
            )]),
        };
        let known = [("54.0.0.2", "i-dst", "us-east-2", None)];
        let with_ip = build(
            &podman("ubuntu@203.0.113.7"),
            &podman("ubuntu@54.0.0.2"),
            &ProbeExecutor::new(&[("203.0.113.7", Some(SRC_BIN)), ("54.0.0.2", Some(SRC_BIN))]),
            &ec2,
            &known,
        )
        .unwrap();
        assert_eq!(
            with_ip.destination_ec2_grant,
            Some(grant("sg-dst", "203.0.113.7/32", Some("us-east-2"), None))
        );
        assert_eq!(with_ip.source_ec2_grant, None);

        let with_name = build(
            &podman("ubuntu@build.example.com"),
            &podman("ubuntu@54.0.0.2"),
            &ProbeExecutor::new(&[
                ("build.example.com", Some(SRC_BIN)),
                ("54.0.0.2", Some(SRC_BIN)),
            ]),
            &ec2,
            &known,
        )
        .unwrap();
        assert_eq!(
            with_name.destination_ec2_grant, None,
            "a hostname is not a CIDR"
        );
    }

    #[test]
    fn describe_failure_leaves_that_endpoint_without_a_grant_instead_of_failing_the_move() {
        let peer = build(
            &podman("ubuntu@203.0.113.7"),
            &podman("ubuntu@54.0.0.2"),
            &ProbeExecutor::new(&[("203.0.113.7", Some(SRC_BIN)), ("54.0.0.2", Some(SRC_BIN))]),
            &FakeEc2::default(),
            &[("54.0.0.2", "i-gone", "us-east-2", None)],
        )
        .expect("the Move still goes direct");
        assert_eq!(peer.destination_ec2_grant, None);
    }

    #[test]
    fn docker_apple_and_workerless_container_hosts_keep_the_daemon_stream() {
        let docker = TargetLocator::SshDocker {
            ssh: ssh("ubuntu@h1"),
            container_id: "c".into(),
            borrowed_from: None,
        };
        let apple = TargetLocator::SshAppleContainer {
            ssh: ssh("ubuntu@h2"),
            container_id: "c".into(),
            borrowed_from: None,
        };
        let executor = ProbeExecutor::new(&[
            ("h1", Some(SRC_BIN)),
            ("h2", Some(SRC_BIN)),
            ("h3", Some(SRC_BIN)),
            ("h4", None),
        ]);
        let ec2 = FakeEc2::default();
        assert!(build(&docker, &podman("ubuntu@h3"), &executor, &ec2, &[]).is_none());
        assert!(build(&podman("ubuntu@h3"), &apple, &executor, &ec2, &[]).is_none());
        assert!(
            executor.calls().is_empty(),
            "unsupported targets are not probed"
        );
        // No runnable host worker on the container host (e.g. another CPU
        // architecture than the container's): fall back, do not guess a path.
        assert!(
            build(
                &podman("ubuntu@h3"),
                &nitro("ubuntu@h4"),
                &executor,
                &ec2,
                &[]
            )
            .is_none()
        );
    }

    #[test]
    fn container_probe_discovers_the_host_worker_in_the_same_ssh_call() {
        let executor = ProbeExecutor::new(&[("h1", Some(SRC_BIN)), ("h2", Some(DST_BIN))]);
        build(
            &podman("ubuntu@h1"),
            &nitro("ubuntu@h2"),
            &executor,
            &FakeEc2::default(),
            &[],
        )
        .unwrap();
        let calls = executor.calls();
        assert_eq!(calls.len(), 2);
        let podman_probe = calls.iter().find(|call| call.contains("h1")).unwrap();
        let nitro_probe = calls.iter().find(|call| call.contains("h2")).unwrap();
        assert!(podman_probe.contains("worker-binaries"));
        assert!(!podman_probe.contains("microvm/hel"));
        assert!(nitro_probe.contains(".local/share/hel/microvm/hel"));
        assert!(nitro_probe.contains("worker-binaries"));
        for probe in [podman_probe, nitro_probe] {
            assert!(probe.contains("worker authorized-keys --help"), "{probe}");
        }
    }

    fn key(comment: &str) -> GrantedMoveKey {
        GrantedMoveKey {
            host: "h".into(),
            comment: comment.into(),
            private_key_path: None,
            known_hosts_path: None,
            authorized_keys_path: None,
            worker_bin: None,
            ssh_target: None,
        }
    }

    #[test]
    fn clean_transfer_drops_only_this_attempts_keys_and_dirty_keeps_all() {
        let peer = |dirty: bool| {
            let executor = ProbeExecutor::new(&[("h1", Some(SRC_BIN)), ("h2", Some(DST_BIN))]);
            let peer = build(
                &podman("ubuntu@h1"),
                &nitro("ubuntu@h2"),
                &executor,
                &FakeEc2::default(),
                &[],
            )
            .unwrap();
            if dirty {
                super::super::transport::mark_cleanup_dirty_for_test(&peer);
            }
            peer
        };
        let keys = || vec![key("carried"), key("this-1"), key("this-2")];

        let mut clean = keys();
        assert!(drop_credentials_removed_by_transfer(
            &mut clean,
            1,
            Some(&peer(false))
        ));
        assert_eq!(
            clean.iter().map(|k| k.comment.as_str()).collect::<Vec<_>>(),
            ["carried"]
        );

        let mut dirty = keys();
        assert!(!drop_credentials_removed_by_transfer(
            &mut dirty,
            1,
            Some(&peer(true))
        ));
        assert_eq!(dirty.len(), 3);

        let mut no_peer = vec![key("carried")];
        assert!(!drop_credentials_removed_by_transfer(&mut no_peer, 1, None));
        assert_eq!(no_peer.len(), 1);
    }
}

/// The retained-source stop before a Move retry keeps the 15-second cleanup
/// bound on every command and the executor's own cancellation: a person's
/// cancel ends it (it is not marked shutdown-only), and so does shutdown.
mod retained_source_stop {
    use std::io::Read;
    use std::sync::Mutex;
    use std::time::Duration;

    use mj_core::targets::{
        CommandExecutor, CommandOutput, CommandSpec, DeadlinePause, TargetLocator,
    };

    struct BoundedProbe {
        cancelled: bool,
        bounds: Mutex<Vec<(Duration, bool)>>,
    }

    impl CommandExecutor for BoundedProbe {
        fn execute(&self, _: &CommandSpec) -> anyhow::Result<CommandOutput> {
            anyhow::bail!("the stop must run through the bounded cleanup path")
        }

        fn execute_cleanup_with_timeout(
            &self,
            command: &CommandSpec,
            timeout: Duration,
        ) -> anyhow::Result<CommandOutput> {
            self.bounds
                .lock()
                .unwrap()
                .push((timeout, command.is_shutdown_only()));
            if self.cancelled && !command.is_shutdown_only() {
                anyhow::bail!("operation cancelled while {}", command.purpose);
            }
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            _: &mut (dyn Read + Send),
        ) -> anyhow::Result<CommandOutput> {
            self.execute(command)
        }

        fn execute_without_deadline(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> anyhow::Result<CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancelled
        }

        fn pause_deadline(&self) -> DeadlinePause {
            DeadlinePause::none()
        }
    }

    #[test]
    fn stop_keeps_the_cleanup_bound_and_the_executors_cancellation() {
        let backend = TargetLocator::LocalBare {
            worker_root: "/tmp/mj-retained-source-stop/retained-session".to_owned(),
        };
        let probe = BoundedProbe {
            cancelled: false,
            bounds: Mutex::default(),
        };
        super::super::stop_retained_source_worker(&backend, "retained-session", &probe).unwrap();
        let bounds = probe.bounds.lock().unwrap().clone();
        assert!(!bounds.is_empty());
        assert!(
            bounds
                .iter()
                .all(|bound| *bound == (Duration::from_secs(15), false)),
            "{bounds:?}"
        );

        let cancelled = BoundedProbe {
            cancelled: true,
            bounds: Mutex::default(),
        };
        let error =
            super::super::stop_retained_source_worker(&backend, "retained-session", &cancelled)
                .unwrap_err();
        assert!(
            format!("{error:#}").contains("operation cancelled"),
            "{error:#}"
        );
    }
}

#[test]
fn move_session_sealed_continuity_survives_config_changes_and_absent_native_identity() {
    let state_a = sample_target("source");
    let state_b = sample_target("destination");
    let mut op = MoveOperation {
        accepted_origins: Default::default(),
        quota_stop_reason: None,
        quota_completed_command_id: None,
        quota_continuation: None,
        prepared_destination: None,
        accepted_preparation: None,
        acknowledge_interruption: false,
        transfer_route: Some(TransferRoute::SameHost),
        consent: Default::default(),
        skip_keep_paths: vec![PathBuf::from("cache/big.bin")],
        granted_keys: Vec::new(),
        granted_ec2_rules: Vec::new(),
        in_place_continuation_command_id: None,
        in_place_state: mj_core::state::InPlaceMoveState::Unfenced,
        deferred_environment_changes: Vec::new(),
        source_snapshot: None,
        source_checkpoint_only: false,
        in_place: false,
        operation_id: "op-cross-1".to_owned(),
        selection: MoveSelection {
            consent: Default::default(),
            skip_keep_paths: vec![PathBuf::from("cache/big.bin")],
            clear_resource_allocation: false,
            session_id: "s1".to_owned(),
            profile_id: Some("p2".to_owned()),
            target_template_id: Some("podman".to_owned()),
            additional_mounts: None,
            resource_allocation: None,
            subagents: None,
            oracle: None,
            oracle_choice: None,
        },
        source_profile_id: "p1".to_owned(),
        source_target_template_id: "local".to_owned(),
        source_target: Some(state_a),
        source_native_session_id: None,
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: Some(state_b),
        destination_native_session_id: None,
        destination_store_id: Some("store-dest".to_owned()),
        configuration_fingerprint: String::new(),
        checkpoint: None,
        recovery_session: None,
        queue: ResumeQueueDisposition::Discard,
        phase: MovePhase::DestinationStarting,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: "2026-11-21T00:00:00Z".to_owned(),
        updated_at: "2026-11-21T00:00:00Z".to_owned(),
        error: None,
    };
    let dir = tempfile::tempdir().unwrap();
    let mut config = mj_core::config::Config::default();
    config.profiles.insert(
        "p1".into(),
        mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Codex,
            dir.path().join("p1"),
        ),
    );
    config.profiles.insert(
        "p2".into(),
        mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            dir.path().join("p2"),
        ),
    );
    let mut session = sample_session_record(SessionState::Running, sample_target("source"));
    session.id = "s1".into();
    session.last_profile = "p1".into();
    session.native_session_id = None;
    let mut controller = crate::controller::Controller {
        config,
        state: Default::default(),
    };
    controller.state.sessions.insert("s1".into(), session);
    op.accepted_preparation = Some(Box::new(serde_json::from_value(serde_json::json!({
        "selection":op.selection, "source_profile_id":"p1", "source_target_template_id":"local",
        "cross_harness":false, "active":false, "queued_commands":[], "fingerprint":"sealed", "operation_id":"sealed",
    })).unwrap()));
    assert!(controller.move_native_continuity(&op).unwrap());
    controller.apply_in_place_destination(&op).unwrap();
    assert!(controller.state.sessions["s1"].native_session_id.is_none());
    controller
        .state
        .sessions
        .get_mut("s1")
        .unwrap()
        .native_session_id = Some("thread".into());
    controller.apply_in_place_destination(&op).unwrap();
    assert_eq!(
        controller.state.sessions["s1"].native_session_id.as_deref(),
        Some("thread")
    );
    op.accepted_preparation.as_mut().unwrap().cross_harness = true;
    controller.apply_in_place_destination(&op).unwrap();
    assert!(controller.state.sessions["s1"].native_session_id.is_none());
    op.accepted_preparation = None;
    assert!(!controller.move_native_continuity(&op).unwrap());
}

#[cfg(unix)]
async fn recovered_parked_move_case(
    name: &str,
    case: crate::controller::subagent_park::tests::ParkedMoveCase,
) {
    const MARKER: &str = "MJ_TEST_REVIEW_PARKED_MOVE";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let worker = directory.path().join("worker-source");
        std::fs::write(&worker, mj_core::worker_build::worker_build_stamp()).unwrap();
        crate::controller::test_support::IsolatedTest::new(
            crate::controller::test_support::test_name(module_path!(), name),
        )
        .env(MARKER, "1")
        .env("MJ_WORKER_BINARY", worker)
        .env("MJ_INSTANCE", "review-parked-move")
        .isolated_store(directory.path())
        .run();
        return;
    }
    crate::controller::subagent_park::tests::parked_move_case(case).await;
}

#[cfg(unix)]
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn recovered_parked_move_starts_pending_dead_boot_before_completion() {
    recovered_parked_move_case(
        "recovered_parked_move_starts_pending_dead_boot_before_completion",
        crate::controller::subagent_park::tests::ParkedMoveCase::DeadBoot,
    )
    .await;
}

#[cfg(unix)]
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn recovered_parked_move_observes_pending_live_boot_without_restarting() {
    recovered_parked_move_case(
        "recovered_parked_move_observes_pending_live_boot_without_restarting",
        crate::controller::subagent_park::tests::ParkedMoveCase::LiveBoot,
    )
    .await;
}

#[cfg(unix)]
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn parked_move_submits_saved_quota_continuation_before_completion() {
    recovered_parked_move_case(
        "parked_move_submits_saved_quota_continuation_before_completion",
        crate::controller::subagent_park::tests::ParkedMoveCase::Quota,
    )
    .await;
}

#[cfg(unix)]
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn recovered_parked_move_submits_saved_quota_continuation_before_completion() {
    recovered_parked_move_case(
        "recovered_parked_move_submits_saved_quota_continuation_before_completion",
        crate::controller::subagent_park::tests::ParkedMoveCase::RecoveredQuota,
    )
    .await;
}

#[test]
fn move_outcome_missing_session_returns_error() {
    let name = crate::controller::test_support::test_name(
        module_path!(),
        "move_outcome_missing_session_returns_error",
    );
    if !super::test_fixtures::isolated_test_child(&name, "MJ_MOVE_MISSING_OUTCOME_CHILD") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let session = crate::controller::test_support::checkpoint_test_session("missing-outcome");
    let mut operation = super::test_fixtures::source_recovery_operation(&session);
    let mut controller = crate::controller::Controller {
        config: Default::default(),
        state: Default::default(),
    };
    let finalize = |controller: &mut crate::controller::Controller,
                    operation: &mut MoveOperation| {
        controller
            .finish_move_result(
                operation,
                Err(anyhow::anyhow!("recovery session is missing")),
                &crate::targets::ProcessExecutor,
            )
            .unwrap_err()
    };
    let error = finalize(&mut controller, &mut operation);
    assert!(
        format!("{error:#}").contains("Move session disappeared"),
        "{error:#}"
    );

    crate::database::save_session(&session).unwrap();
    let error = finalize(&mut controller, &mut operation);
    assert!(
        format!("{error:#}").contains("Move session missing from controller"),
        "{error:#}"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn recover_move_source_stop_fences_pending_worker_quiescence() {
    use crate::controller::checkpoint::stand_in::{LATCH_RELAY_SESSION, close_cut_controller_with};
    use crate::controller::test_support::{IsolatedTest, session_admission, test_name};
    use crate::targets::ProcessExecutor;
    use mj_core::worker_suspend as wire;
    const CHILD: &str = "MJ_TEST_MOVE_STOP_RECOVERY_CHILD";
    const NAME: &str = "recover_move_source_stop_fences_pending_worker_quiescence";
    if std::env::var_os(CHILD).is_none() {
        for mode in [
            "empty",
            "late_request",
            "late_reject",
            "reject",
            "stays_open",
            "pre_request",
            "non_origin_checkpoint_only",
            "retry_stale",
            "running_failed",
            "running_cancelled",
            "empty_failed",
            "empty_cancelled",
            "recorded_failed",
            "recorded_cancelled",
            "recorded_cancel_during_restart",
            "restart_failure",
            "late_disconnect",
            "dead_cancelled",
            "live_disconnected",
            "handoff_wait",
            "handoff_readmission",
        ] {
            if mode == "late_disconnect" && !cfg!(target_os = "linux") {
                continue;
            }
            let dir = tempfile::tempdir().unwrap();
            let worker = dir
                .path()
                .join("data")
                .join("workers")
                .join(LATCH_RELAY_SESSION);
            let mut test = IsolatedTest::new(test_name(module_path!(), NAME))
                .env(CHILD, mode)
                .env("MJ_TEST_MOVE_RECOVERY_MODE", mode)
                .env("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT", &worker)
                .env(
                    "MJ_TEST_LATCH_RELAY_MAX_PROTOCOL",
                    mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
                )
                .isolated_store(dir.path());
            if mode == "non_origin_checkpoint_only" {
                test = test.env(mj_core::test_hooks::latch_relay::LATCH_CHECKPOINT_ONLY, "1");
            }
            test.run();
        }
        return;
    }
    let mode = std::env::var(CHILD).unwrap();
    let _writer = crate::database::install_isolated_test_writer();
    if mode == "non_origin_checkpoint_only" {
        let relay_root = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap()).join("relay");
        std::fs::create_dir_all(&relay_root).unwrap();
        drop(
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "test").unwrap(),
        );
    }
    let (mut controller, channels, handle) =
        close_cut_controller_with(SessionState::Closing, false).await;
    let id = LATCH_RELAY_SESSION;
    let root = PathBuf::from(std::env::var_os("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT").unwrap());
    let checkout = root.join("origin").join(".mj/clones").join(id);
    std::fs::create_dir_all(&checkout).unwrap();
    let session = controller.state.sessions.get_mut(id).unwrap();
    session.project_directory = Some(checkout.clone());
    session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        source_repository: root.join("origin"),
        source_project_directory: root.join("origin"),
        worktree_root: checkout.clone(),
        branch: "main".into(),
        base_commit: None,
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        target: mj_core::state::ManagedWorktreeTarget::Local,
    }));
    crate::database::save_lifecycle_session(session).unwrap();
    let mut operation = super::test_fixtures::source_recovery_operation(session);
    operation.cancellation_requested = mode != "late_disconnect";
    let admission = session_admission(id);
    if matches!(mode.as_str(), "running_failed" | "running_cancelled") {
        let session = controller.state.sessions.get_mut(id).unwrap();
        session.state = SessionState::Running;
        crate::database::save_lifecycle_session(session).unwrap();
        operation.cancellation_requested = mode == "running_cancelled";
        operation.error = Some("source temporarily unreachable".into());
        crate::database::save_move_operation(&operation).unwrap();
        let outcome = controller
            .recover_move_managed_controlled(
                &admission,
                operation,
                &ProcessExecutor,
                &channels.control,
            )
            .await
            .unwrap();
        assert_eq!(
            outcome.outcome,
            if mode == "running_cancelled" {
                "cancelled"
            } else {
                "failed"
            }
        );
        assert_eq!(controller.state.sessions[id].state, SessionState::Running);
        let saved = crate::database::load_move_operation(id).unwrap().unwrap();
        assert_eq!(
            saved.phase,
            if mode == "running_cancelled" {
                MovePhase::Cancelled
            } else {
                MovePhase::Failed
            }
        );
        assert_eq!(
            saved.error.as_deref(),
            Some("source temporarily unreachable")
        );
        if mode == "running_cancelled" {
            assert!(saved.is_resolved());
        }
        return;
    }
    if mode == "non_origin_checkpoint_only" {
        crate::controller::test_support::test_git(&checkout, &["init", "-b", "main"]);
        assert!(
            !super::super::lifecycle::origin_delta::OriginDeltaSuspend::applies(
                &controller,
                id,
                &ProcessExecutor
            )
            .unwrap()
        );
        let mut probe = handle.lease_connection(&admission).await.unwrap();
        let observed = probe.connection_mut().sync().await.unwrap();
        assert!(
            observed.operational.checkpoint_only,
            "fixture is not checkpoint-only: {:?}",
            observed.operational
        );
        probe.release();
        controller
            .recover_move_source_stop(
                &admission,
                &mut operation,
                &ProcessExecutor,
                &channels.control,
            )
            .await
            .unwrap();
        assert_eq!(controller.state.sessions[id].state, SessionState::Running);
        assert!(operation.source_checkpoint_only);
        assert!(!operation.checkpoint_retained());
        return;
    }
    wire::write(&root, wire::ACCEPTED, &"suspend-operation".to_owned()).unwrap();
    if matches!(mode.as_str(), "reject" | "stays_open") {
        mj_core::test_hooks::install_script_only_fake(
            &root,
            "hel",
            "case \"$1 $2\" in\n'worker liveness') echo alive;;\n*) exit 1;;\nesac\n",
        );
        std::fs::write(
            root.join("launch.json"),
            serde_json::json!({
                "session_id": id, "harness": "codex", "bridge_command": "/usr/bin/false",
                "bridge_args": [], "environment": {}, "cwd": "workspace", "execution_policy": true
            })
            .to_string(),
        )
        .unwrap();
    }
    let mut lease = handle.lease_connection(&admission).await.unwrap();
    let barrier = "recovery-barrier-command".to_owned();
    lease
        .connection_mut()
        .submit(
            barrier.clone(),
            mj_core::relay::RelayCommand::BeginCheckpoint {
                reason: None,
                preserves_uncertain_steering: false,
            },
        )
        .await
        .unwrap();
    super::super::checkpoint::wait_for_checkpoint_barrier(
        lease.connection_mut(),
        id,
        &barrier,
        std::time::Duration::from_secs(10),
        super::super::checkpoint::BarrierBusyPolicy::InterruptWhileRunning,
        mj_core::config::HarnessKind::Codex,
    )
    .await
    .unwrap();
    lease.release();
    if matches!(mode.as_str(), "handoff_wait" | "handoff_readmission") {
        use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
        struct Probe {
            active: AtomicBool,
            shutdown: AtomicBool,
            began: AtomicUsize,
            ended: AtomicUsize,
            refuse: bool,
        }
        impl crate::targets::CommandExecutor for Probe {
            fn execute(
                &self,
                command: &crate::targets::CommandSpec,
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                ProcessExecutor.execute(command)
            }
            fn execute_without_deadline(
                &self,
                command: &crate::targets::CommandSpec,
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                ProcessExecutor.execute_without_deadline(command)
            }
            fn execute_with_stdin_without_deadline(
                &self,
                command: &crate::targets::CommandSpec,
                input: &mut (dyn std::io::Read + Send),
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                ProcessExecutor.execute_with_stdin_without_deadline(command, input)
            }
            fn cancellation_requested_without_deadline(&self) -> bool {
                self.shutdown_interrupted()
            }
            fn shutdown_interrupted(&self) -> bool {
                self.shutdown.load(Ordering::SeqCst)
            }
            fn begin_resumable_work(&self) -> anyhow::Result<()> {
                assert!(
                    !self.active.swap(true, Ordering::SeqCst),
                    "resumable work must not nest"
                );
                self.began.fetch_add(1, Ordering::SeqCst);
                Ok(())
            }
            fn end_resumable_work(&self, _: &'static str) -> anyhow::Result<()> {
                assert!(self.active.swap(false, Ordering::SeqCst));
                self.ended.fetch_add(1, Ordering::SeqCst);
                anyhow::ensure!(!self.refuse, "handoff closed admission");
                Ok(())
            }
            fn pause_deadline(&self) -> crate::targets::DeadlinePause {
                crate::targets::DeadlinePause::none()
            }
        }
        let probe = Probe {
            active: AtomicBool::new(false),
            shutdown: AtomicBool::new(false),
            began: AtomicUsize::new(0),
            ended: AtomicUsize::new(0),
            refuse: mode == "handoff_readmission",
        };
        let result = if mode == "handoff_wait" {
            channels.targets.send(Vec::new()).unwrap();
            tokio::time::timeout(std::time::Duration::from_secs(5), async {
                while channels.control.find_session(id).await.unwrap().is_some() {
                    tokio::time::sleep(std::time::Duration::from_millis(10)).await;
                }
            })
            .await
            .unwrap();
            let started = std::time::Instant::now();
            let (result, ()) = tokio::time::timeout(std::time::Duration::from_secs(1), async {
                tokio::join!(
                    controller.recover_move_source_stop(
                        &admission,
                        &mut operation,
                        &probe,
                        &channels.control
                    ),
                    async {
                        while !probe.active.load(Ordering::SeqCst) {
                            tokio::task::yield_now().await;
                        }
                        probe.shutdown.store(true, Ordering::SeqCst);
                    },
                )
            })
            .await
            .expect("handoff must interrupt the stalled relay probe");
            assert!(started.elapsed() < std::time::Duration::from_secs(1));
            result
        } else {
            controller
                .recover_move_source_stop(&admission, &mut operation, &probe, &channels.control)
                .await
        };
        let error = result.unwrap_err();
        assert!(format!("{error:#}").contains(if mode == "handoff_wait" {
            "handed off"
        } else {
            "handoff closed admission"
        }));
        assert_eq!(probe.began.load(Ordering::SeqCst), 1);
        assert_eq!(probe.ended.load(Ordering::SeqCst), 1);
        assert!(!probe.active.load(Ordering::SeqCst));
        assert_eq!(controller.state.sessions[id].state, SessionState::Closing);
        assert!(root.join(wire::ACCEPTED).exists());
        assert!(!root.join(wire::REQUEST).exists());
        return;
    }
    #[cfg(target_os = "linux")]
    let mut draining_child =
        if mode == "late_disconnect" {
            let mut command = std::process::Command::new("sh");
            command.args([
            "-c",
            "n=0; while [ ! -e \"$1\" ] && [ \"$n\" -lt 200 ]; do n=$((n+1)); sleep 0.05; done",
            "sh",
        ]).arg(root.join("test-drain-release"));
            let child = mj_core::subprocess::spawn_child(&mut command).unwrap();
            let stat = std::fs::read_to_string(format!("/proc/{}/stat", child.id())).unwrap();
            let start = stat
                .rsplit_once(')')
                .unwrap()
                .1
                .split_whitespace()
                .nth(19)
                .unwrap()
                .parse()
                .unwrap();
            wire::write(
                &root,
                "test-draining-worker.json",
                &wire::WorkerIdentity {
                    pid: child.id(),
                    start,
                },
            )
            .unwrap();
            let release_root = root.clone();
            mj_core::runtime::spawn(async move {
                let request = release_root.join(wire::REQUEST);
                tokio::time::timeout(std::time::Duration::from_secs(10), async {
                    while !request.exists() {
                        tokio::time::sleep(std::time::Duration::from_millis(10)).await;
                    }
                })
                .await
                .unwrap();
                tokio::time::sleep(std::time::Duration::from_millis(300)).await;
                std::fs::write(release_root.join("test-drain-release"), b"release").unwrap();
            });
            std::fs::write(root.join("test-arm-disconnect"), b"armed").unwrap();
            Some(child)
        } else {
            None
        };
    if matches!(
        mode.as_str(),
        "pre_request"
            | "retry_stale"
            | "recorded_failed"
            | "recorded_cancelled"
            | "recorded_cancel_during_restart"
            | "restart_failure"
    ) {
        wire::write(
            &root,
            wire::REQUEST,
            &wire::SuspendRequest {
                operation: "suspend-operation".into(),
                worker: wire::WorkerIdentity {
                    pid: 999_999_999,
                    start: 1,
                },
                checkout: checkout.clone(),
                child_sessions: vec![],
            },
        )
        .unwrap();
    }
    if matches!(mode.as_str(), "recorded_failed" | "recorded_cancelled") {
        wire::write(
            &root,
            wire::RECEIPT,
            &wire::SuspendReceipt {
                operation: "suspend-operation".into(),
                error: None,
            },
        )
        .unwrap();
    }
    if mode == "retry_stale" {
        struct StopBeforeCapture;
        impl crate::targets::CommandExecutor for StopBeforeCapture {
            fn execute(
                &self,
                command: &crate::targets::CommandSpec,
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                ProcessExecutor.execute(command)
            }
            fn execute_without_deadline(
                &self,
                command: &crate::targets::CommandSpec,
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                ProcessExecutor.execute_without_deadline(command)
            }
            fn execute_with_stdin_without_deadline(
                &self,
                command: &crate::targets::CommandSpec,
                input: &mut (dyn std::io::Read + Send),
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                ProcessExecutor.execute_with_stdin_without_deadline(command, input)
            }
            fn cancellation_requested_without_deadline(&self) -> bool {
                false
            }
            fn pause_deadline(&self) -> crate::targets::DeadlinePause {
                crate::targets::DeadlinePause::none()
            }
            fn stop_borrowed_workers_before_quiesce(
                &self,
            ) -> std::pin::Pin<Box<dyn std::future::Future<Output = anyhow::Result<()>> + Send + '_>>
            {
                Box::pin(async { anyhow::bail!("fresh capture required") })
            }
        }
        controller.config.targets.insert(
            "removed-local".into(),
            mj_core::config::TargetTemplate::LocalBare,
        );
        let marker = root.join("source-restarted");
        let data = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
        let proxy =
            crate::controller::checkpoint::stand_in::latch_relay_proxy_command(&data.join("relay"));
        mj_core::test_hooks::install_fake_worker(
            &root,
            "hel",
            &format!(
                "case \"$1 $2\" in\n'worker liveness') if [ -e '{0}' ]; then echo alive; else echo dead; fi;;\n'worker run') touch '{0}';;\n'worker proxy') {1};;\n*) exit 1;;\nesac\n",
                marker.display(),
                proxy
            ),
        );
        operation.cancellation_requested = false;
        assert!(
            controller.state.sessions[id].checkpoint.is_some(),
            "the source starts with a stale checkpoint"
        );
        assert!(
            crate::database::load_suspend_generation(id)
                .unwrap()
                .is_none()
        );
        let result = controller
            .execute_move(
                &admission,
                &mut operation,
                None,
                &StopBeforeCapture,
                &channels.control,
                super::MoveSourceRelay::default(),
            )
            .await;
        assert!(format!("{:#}", result.unwrap_err()).contains("fresh capture required"));
        assert!(marker.exists(), "retained source must be restarted");
        assert_eq!(controller.state.sessions[id].state, SessionState::Running);
        assert!(
            operation.checkpoint.is_none(),
            "old session checkpoint must not become this Move's capture"
        );
        assert!(!operation.checkpoint_retained());
        return;
    }
    if matches!(mode.as_str(), "dead_cancelled" | "live_disconnected") {
        let marker = root.join("source-restarted");
        let data = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
        let proxy =
            crate::controller::checkpoint::stand_in::latch_relay_proxy_command(&data.join("relay"));
        let live = mode == "live_disconnected";
        let script = format!(
            "case \"$1 $2\" in\n'worker liveness') if {live} || [ -e '{0}' ]; then echo alive; else echo dead; fi;;\n'worker run') touch '{0}';;\n'worker proxy') {proxy};;\n*) exit 1;;\nesac\n",
            marker.display(),
            live = if live { "true" } else { "false" },
        );
        if live {
            mj_core::test_hooks::install_script_only_fake(&root, "hel", &script);
        } else {
            mj_core::test_hooks::install_fake_worker(&root, "hel", &script);
        }
        if live {
            std::fs::write(root.join("launch.json"), serde_json::json!({
                "session_id": id, "harness": "codex", "bridge_command": "/usr/bin/false",
                "bridge_args": [], "environment": {}, "cwd": "workspace", "execution_policy": true
            }).to_string()).unwrap();
        }
        let probe = super::super::lifecycle::origin_delta::OriginDeltaSuspend::load(
            &controller,
            id,
            &ProcessExecutor,
        )
        .unwrap();
        assert_eq!(
            probe.live_worker_mode(&ProcessExecutor).unwrap(),
            if live {
                Some(mj_core::worker_launch::WorkerRunMode::Harness)
            } else {
                None
            }
        );
        channels.targets.send(Vec::new()).unwrap();
        tokio::time::timeout(std::time::Duration::from_secs(5), async {
            while channels.control.find_session(id).await.unwrap().is_some() {
                tokio::time::sleep(std::time::Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
        if live {
            let error = tokio::time::timeout(
                std::time::Duration::from_secs(15),
                controller.recover_move_source_stop(
                    &admission,
                    &mut operation,
                    &ProcessExecutor,
                    &channels.control,
                ),
            )
            .await
            .unwrap()
            .unwrap_err();
            assert!(!format!("{error:#}").is_empty());
            assert_eq!(controller.state.sessions[id].state, SessionState::Closing);
            assert!(!marker.exists(), "live worker must never be replaced");
            assert!(root.join(wire::ACCEPTED).exists());
        } else {
            controller.config.targets.insert(
                "removed-local".into(),
                mj_core::config::TargetTemplate::LocalBare,
            );
            operation.error = Some("source stop was interrupted".into());
            crate::database::save_move_operation(&operation).unwrap();
            let outcome = tokio::time::timeout(
                std::time::Duration::from_secs(15),
                controller.recover_move_managed_controlled(
                    &admission,
                    operation,
                    &ProcessExecutor,
                    &channels.control,
                ),
            )
            .await
            .unwrap()
            .unwrap();
            assert_eq!(outcome.outcome, "cancelled", "{outcome:?}");
            assert_eq!(controller.state.sessions[id].state, SessionState::Running);
            assert!(marker.exists(), "dead source must restart");
            assert!(!root.join(wire::ACCEPTED).exists());
            assert!(
                crate::database::load_move_operation(id)
                    .unwrap()
                    .unwrap()
                    .is_resolved()
            );
        }
        return;
    }
    if matches!(
        mode.as_str(),
        "empty_failed"
            | "empty_cancelled"
            | "recorded_failed"
            | "recorded_cancelled"
            | "recorded_cancel_during_restart"
            | "restart_failure"
    ) {
        operation.cancellation_requested = mode.ends_with("cancelled");
        crate::database::save_move_operation(&operation).unwrap();
        let outcome = controller
            .finish_move_result(
                &mut operation,
                Err(anyhow::anyhow!("stop readback unavailable")),
                &ProcessExecutor,
            )
            .unwrap();
        assert_eq!(outcome.outcome, "interrupted");
        assert_eq!(operation.phase, MovePhase::Capturing);
        assert_eq!(controller.state.sessions[id].state, SessionState::Closing);
        let catalog =
            crate::profile_catalog::ProfileCatalog::new(tokio_util::sync::CancellationToken::new());
        let refusal = controller
            .prepare_move_session_controlled(
                &catalog,
                operation.selection.clone(),
                &ProcessExecutor,
            )
            .await
            .unwrap_err();
        assert!(format!("{refusal:#}").contains("source stop is still being reconciled"));
        if mode.starts_with("recorded") || mode == "restart_failure" {
            controller.config.targets.insert(
                "removed-local".into(),
                mj_core::config::TargetTemplate::LocalBare,
            );
            let marker = root.join("source-restarted");
            let data = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
            let proxy = if mode == "restart_failure" {
                "exit 1".to_owned()
            } else {
                crate::controller::checkpoint::stand_in::latch_relay_proxy_command(
                    &data.join("relay"),
                )
            };
            let run = if mode == "restart_failure" {
                "exit 1".to_owned()
            } else {
                format!("touch '{}'; sleep 0.3", marker.display())
            };
            let liveness = if mode == "restart_failure" {
                "exit 1".to_owned()
            } else {
                format!(
                    "if [ -e '{}' ]; then echo alive; else echo dead; fi",
                    marker.display()
                )
            };
            mj_core::test_hooks::install_fake_worker(
                &root,
                "hel",
                &format!(
                    "case \"$1 $2\" in\n'worker liveness') {liveness};;\n'worker run') {run};;\n'worker proxy') {proxy};;\n*) exit 1;;\nesac\n"
                ),
            );
        }
        if mode == "restart_failure" {
            controller.config.profiles.clear();
        }
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = mj_core::targets::CancellableProcessExecutor::new(cancelled.clone());
        let canceller = (mode == "recorded_cancel_during_restart").then(|| {
            let marker = root.join("source-restarted");
            std::thread::spawn(move || {
                let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
                while !marker.exists() && std::time::Instant::now() < deadline {
                    std::thread::sleep(std::time::Duration::from_millis(1));
                }
                assert!(marker.exists(), "restart did not begin");
                cancelled.store(true, std::sync::atomic::Ordering::Release);
            })
        });
        let recovered = tokio::time::timeout(
            std::time::Duration::from_secs(15),
            controller.recover_move_managed_controlled(
                &admission,
                operation,
                &executor,
                &channels.control,
            ),
        )
        .await
        .unwrap_or_else(|error| panic!("{mode}: source-stop reconciliation must finish: {error}"))
        .unwrap();
        if let Some(canceller) = canceller {
            canceller.join().unwrap();
        }
        if mode == "restart_failure" {
            assert_eq!(
                recovered.outcome, "interrupted",
                "mode={mode} outcome={recovered:?} state={:?}",
                controller.state.sessions[id].state
            );
            assert_eq!(controller.state.sessions[id].state, SessionState::Closing);
            assert!(
                crate::database::load_move_operation(id)
                    .unwrap()
                    .unwrap()
                    .recovery_session
                    .is_none()
            );
        } else {
            assert_eq!(
                recovered.outcome,
                if mode.ends_with("cancelled") || mode == "recorded_cancel_during_restart" {
                    "cancelled"
                } else {
                    "failed"
                }
            );
            assert_eq!(controller.state.sessions[id].state, SessionState::Running);
            let saved = crate::database::load_move_operation(id).unwrap().unwrap();
            if mode.ends_with("cancelled") || mode == "recorded_cancel_during_restart" {
                assert!(saved.is_resolved());
                assert!(
                    !controller
                        .settle_superseded_move_for_close(
                            &admission,
                            id,
                            &ProcessExecutor,
                            &channels.control,
                            None,
                            super::super::lifecycle::SuspendSettlement::Suspend,
                        )
                        .await
                        .unwrap()
                );
            }
            let destination_home = root.join("destination-home");
            std::fs::create_dir_all(&destination_home).unwrap();
            controller.config.profiles.insert(
                "destination".into(),
                mj_core::config::HarnessProfile::new(
                    mj_core::config::HarnessKind::Codex,
                    destination_home,
                ),
            );
            controller.config.targets.insert(
                "local-bare".into(),
                mj_core::config::TargetTemplate::LocalBare,
            );
            controller
                .prepare_move_session_controlled(
                    &catalog,
                    saved.selection.clone(),
                    &ProcessExecutor,
                )
                .await
                .expect("the restored source must admit an ordinary Move");
        }
        return;
    }
    let result = tokio::time::timeout(
        std::time::Duration::from_secs(15),
        controller.recover_move_source_stop(
            &admission,
            &mut operation,
            &ProcessExecutor,
            &channels.control,
        ),
    )
    .await
    .unwrap();
    #[cfg(target_os = "linux")]
    if let Some(child) = draining_child.as_mut() {
        assert!(
            child.try_wait().unwrap().is_some(),
            "recovery did not wait for the draining worker"
        );
        assert!(
            !operation.source_checkpoint_only,
            "the draining worker must not be replaced by a checkpoint worker"
        );
        child.wait().unwrap();
    }
    if mode == "reject" || mode == "stays_open" {
        let error = result.unwrap_err();
        if mode == "stays_open" {
            assert!(format!("{error:#}").contains("could not confirm cut barrier closed"));
        }
        assert_eq!(
            controller.state.sessions[id].state,
            SessionState::Closing,
            "mode={mode}"
        );
    } else {
        result.unwrap();
        if mode == "empty" {
            assert_eq!(controller.state.sessions[id].state, SessionState::Running);
            assert!(!root.join(wire::ACCEPTED).exists());
        } else {
            assert_eq!(
                controller.state.sessions[id].state,
                SessionState::Closing,
                "mode={mode}"
            );
            assert!(root.join(wire::ACCEPTED).exists());
        }
    }
    if matches!(mode.as_str(), "empty" | "late_request") {
        let mut lease = handle.lease_connection(&admission).await.unwrap();
        let snapshot = lease.connection_mut().sync().await.unwrap();
        assert!(snapshot.operational.checkpoint_barrier.is_none());
        lease.release();
    }
    if mode == "late_disconnect" {
        std::fs::remove_file(root.join("test-arm-disconnect")).unwrap();
        controller.config.targets.insert(
            "removed-local".into(),
            mj_core::config::TargetTemplate::LocalBare,
        );
        let marker = root.join("source-restarted");
        let data = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
        let proxy =
            crate::controller::checkpoint::stand_in::latch_relay_proxy_command(&data.join("relay"));
        mj_core::test_hooks::install_fake_worker(
            &root,
            "hel",
            &format!(
                "case \"$1 $2\" in\n'worker run') touch '{}';;\n'worker proxy') {proxy};;\n*) exit 1;;\nesac\n",
                marker.display()
            ),
        );
        let previous = controller.state.sessions[id].clone();
        assert!(
            crate::worker_lifecycle::run_admitted(&admission, id, async {
                controller
                    .restart_retained_move_source(&admission, id, &previous, &ProcessExecutor)
                    .await
            })
            .await
            .unwrap()
        );
        assert!(
            marker.exists(),
            "the source is restarted only after the worker exits"
        );
        assert_eq!(controller.state.sessions[id].state, SessionState::Running);
    }
}

#[cfg(unix)]
#[tokio::test]
async fn recover_move_source_stop_remote_probe_yields_admission() {
    source_stop_remote_probe_case(
        "recover_move_source_stop_remote_probe_yields_admission",
        false,
    )
    .await;
}

#[cfg(unix)]
#[tokio::test]
async fn restart_retained_move_source_remote_probe_yields_admission() {
    source_stop_remote_probe_case(
        "restart_retained_move_source_remote_probe_yields_admission",
        true,
    )
    .await;
}

#[cfg(unix)]
async fn source_stop_remote_probe_case(name: &str, restart: bool) {
    use crate::controller::checkpoint::stand_in::{LATCH_RELAY_SESSION, close_cut_controller_with};
    use crate::controller::test_support::{IsolatedTest, session_admission, test_name};
    use crate::targets::{CommandExecutor, CommandOutput, CommandSpec};
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    const CHILD: &str = "MJ_TEST_MOVE_REMOTE_PROBE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        for mode in if restart {
            vec!["origin", "liveness"]
        } else {
            vec!["origin", "non_origin"]
        } {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), name))
                .env(CHILD, mode)
                .isolated_store(root.path())
                .run();
        }
        return;
    }
    struct Probe {
        active: AtomicBool,
        begun: AtomicUsize,
        ended: AtomicUsize,
        applies: AtomicUsize,
        loads: AtomicUsize,
        origin: bool,
        liveness_mode: bool,
        liveness: AtomicUsize,
        checkout: PathBuf,
    }
    fn frame(name: &str, value: &str, status: u8) -> String {
        format!(
            "__mj_probe_begin__ {name}.stderr\n\n__mj_probe_end__\n__mj_probe_begin__ {name}.stdout\n{value}\n__mj_probe_end__\n__mj_probe_status__ {name} {status}\n"
        )
    }
    impl CommandExecutor for Probe {
        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            let stdout = match command.purpose.as_str() {
                "read suspend acceptance and checkout origins" => {
                    assert!(
                        self.active.load(Ordering::SeqCst),
                        "remote applicability probe held admission"
                    );
                    self.applies.fetch_add(1, Ordering::SeqCst);
                    if self.origin {
                        frame("accepted", "\"test-stop\"", 0)
                    } else {
                        frame("accepted", "", 44) + &frame("origin0", "", 1)
                    }
                }
                "read suspend acceptance and request" => {
                    assert!(
                        self.active.load(Ordering::SeqCst),
                        "remote wire load held admission"
                    );
                    self.loads.fetch_add(1, Ordering::SeqCst);
                    let request = mj_core::worker_suspend::SuspendRequest {
                        operation: "test-stop".into(),
                        worker: mj_core::worker_suspend::WorkerIdentity {
                            pid: 999_999_999,
                            start: 1,
                        },
                        checkout: self.checkout.clone(),
                        child_sessions: vec![],
                    };
                    frame(mj_core::worker_suspend::ACCEPTED, "\"test-stop\"", 0)
                        + &frame(
                            mj_core::worker_suspend::REQUEST,
                            &serde_json::to_string(&request)?,
                            0,
                        )
                }
                "probe Mjolnir worker daemon liveness" if self.liveness_mode => {
                    assert!(
                        self.active.load(Ordering::SeqCst),
                        "liveness probe held admission"
                    );
                    self.liveness.fetch_add(1, Ordering::SeqCst);
                    "dead\n".into()
                }
                _ => anyhow::bail!("non-origin fallback reached: {}", command.purpose),
            };
            Ok(CommandOutput {
                status: 0,
                stdout: stdout.into_bytes(),
                stderr: vec![],
            })
        }
        fn execute_without_deadline(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn begin_resumable_work(&self) -> anyhow::Result<()> {
            assert!(
                !self.active.swap(true, Ordering::SeqCst),
                "probe spans must not nest"
            );
            self.begun.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }
        fn end_resumable_work(&self, _: &'static str) -> anyhow::Result<()> {
            assert!(self.active.swap(false, Ordering::SeqCst));
            let ended = self.ended.fetch_add(1, Ordering::SeqCst) + 1;
            anyhow::ensure!(
                !self.origin || (self.liveness_mode && ended == 1),
                "injected readmission refusal"
            );
            Ok(())
        }
        fn pause_deadline(&self) -> crate::targets::DeadlinePause {
            crate::targets::DeadlinePause::none()
        }
    }
    let mode = std::env::var(CHILD).unwrap();
    let liveness_mode = mode == "liveness";
    let origin = mode != "non_origin";
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, channels, _) =
        close_cut_controller_with(SessionState::Closing, false).await;
    let id = LATCH_RELAY_SESSION;
    let checkout = PathBuf::from("/remote/origin/.mj/clones").join(id);
    let template = mj_core::config::TargetTemplate::SshBare {
        ssh: mj_core::config::SshConnection {
            host: "test.example".into(),
            user: None,
            identity_file: None,
            extra_args: vec![],
            os: Default::default(),
        },
        permissions: mj_core::config::PermissionMode::Guardian,
        workspace_prefix: "/remote".into(),
    };
    let session = controller.state.sessions.get_mut(id).unwrap();
    session.target_template_id = "remote".into();
    session.target_runtime = Some((&template).into());
    session.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
        host: "test.example".into(),
        workspace: checkout.clone(),
        worker_id: Some(id.into()),
    }));
    session.project_directory = Some(checkout.clone());
    session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        source_repository: "/remote/origin".into(),
        source_project_directory: "/remote/origin".into(),
        worktree_root: checkout.clone(),
        branch: "main".into(),
        base_commit: None,
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        target: mj_core::state::ManagedWorktreeTarget::Ssh {
            destination: "test.example".into(),
            ssh_args: vec![],
        },
    }));
    crate::database::save_lifecycle_session(session).unwrap();
    let previous = session.clone();
    let mut operation = super::test_fixtures::source_recovery_operation(session);
    controller.config.targets.insert("remote".into(), template);
    let admission = session_admission(id);
    let probe = Probe {
        active: AtomicBool::new(false),
        begun: AtomicUsize::new(0),
        ended: AtomicUsize::new(0),
        applies: AtomicUsize::new(0),
        loads: AtomicUsize::new(0),
        origin,
        liveness_mode,
        liveness: AtomicUsize::new(0),
        checkout,
    };
    let result = if restart {
        controller
            .restart_retained_move_source(&admission, id, &previous, &probe)
            .await
            .map(|_| ())
    } else {
        controller
            .recover_move_source_stop(&admission, &mut operation, &probe, &channels.control)
            .await
    };
    if origin {
        assert!(format!("{:#}", result.unwrap_err()).contains("injected readmission refusal"));
    } else {
        result.expect("non-OriginDelta recovery must fall through after readmission");
    }
    assert_eq!(probe.applies.load(Ordering::SeqCst), 1);
    assert_eq!(probe.loads.load(Ordering::SeqCst), usize::from(origin));
    assert_eq!(
        probe.begun.load(Ordering::SeqCst),
        probe.ended.load(Ordering::SeqCst)
    );
    if liveness_mode {
        assert_eq!(probe.liveness.load(Ordering::SeqCst), 1);
        assert_eq!(probe.begun.load(Ordering::SeqCst), 2);
        assert_eq!(probe.ended.load(Ordering::SeqCst), 2);
    } else {
        assert!(probe.begun.load(Ordering::SeqCst) >= 1);
    }
    assert!(!probe.active.load(Ordering::SeqCst));
    if origin {
        assert_eq!(controller.state.sessions[id].state, SessionState::Closing);
    }
    channels.shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn legacy_cancelled_source_stop_settles_dead_and_live_workers() {
    use crate::controller::checkpoint::stand_in::{LATCH_RELAY_SESSION, close_cut_controller_with};
    use crate::controller::test_support::{IsolatedTest, session_admission, test_name};
    use crate::targets::ProcessExecutor;
    const CHILD: &str = "MJ_TEST_LEGACY_CANCELLED_SOURCE";
    if std::env::var_os(CHILD).is_none() {
        for mode in ["dead", "live"] {
            let dir = tempfile::tempdir().unwrap();
            let root = dir.path().join("data/workers").join(LATCH_RELAY_SESSION);
            let test = IsolatedTest::new(test_name(
                module_path!(),
                "legacy_cancelled_source_stop_settles_dead_and_live_workers",
            ))
            .env(CHILD, mode)
            .env("MJ_TEST_MOVE_RECOVERY_MODE", "legacy_disconnect")
            .env("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT", &root)
            .env(
                "MJ_TEST_LATCH_RELAY_MAX_PROTOCOL",
                mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
            )
            .isolated_store(dir.path());
            test.run();
        }
        return;
    }
    let dead = std::env::var(CHILD).unwrap() == "dead";
    let _writer = crate::database::install_isolated_test_writer();
    if !dead {
        let relay_root = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap()).join("relay");
        std::fs::create_dir_all(&relay_root).unwrap();
        std::fs::write(relay_root.join("test-native-not-ready"), b"not ready").unwrap();
    }
    let (mut controller, channels, handle) =
        close_cut_controller_with(SessionState::Closing, false).await;
    let id = LATCH_RELAY_SESSION;
    let root = PathBuf::from(std::env::var_os("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT").unwrap());
    std::fs::create_dir_all(&root).unwrap();
    let checkout = root.join("plain-checkout");
    std::fs::create_dir_all(&checkout).unwrap();
    let session = controller.state.sessions.get_mut(id).unwrap();
    session.project_directory = Some(checkout);
    session.managed_worktree = None;
    session.checkpoint = None;
    crate::database::save_lifecycle_session(session).unwrap();
    let mut operation = super::test_fixtures::source_recovery_operation(session);
    operation.cancellation_requested = true;
    operation.checkpoint = None;
    assert!(!operation.in_place && operation.retains_source_environment());
    crate::database::save_move_operation(&operation).unwrap();
    assert!(
        crate::database::load_suspend_generation(id)
            .unwrap()
            .is_none()
    );
    assert!(
        !super::super::lifecycle::origin_delta::OriginDeltaSuspend::applies(
            &controller,
            id,
            &ProcessExecutor
        )
        .unwrap()
    );
    if dead {
        mj_core::test_hooks::install_fake_worker(
            &root,
            "hel",
            "case \"$1 $2\" in 'worker liveness') echo dead;; *) exit 1;; esac",
        );
        std::fs::write(root.join("test-arm-disconnect"), b"armed").unwrap();
    }
    let admission = session_admission(id);
    if !dead {
        let mut lease = handle.lease_connection(&admission).await.unwrap();
        let snapshot = lease.connection_mut().sync().await.unwrap();
        assert!(!snapshot.operational.native_session_is_ready());
        lease.release();
    }
    let outcome = tokio::time::timeout(
        std::time::Duration::from_secs(20),
        controller.recover_move_managed_controlled(
            &admission,
            operation,
            &ProcessExecutor,
            &channels.control,
        ),
    )
    .await
    .unwrap()
    .unwrap();
    assert_eq!(outcome.outcome, "cancelled", "{outcome:?}");
    let saved = crate::database::load_move_operation(id).unwrap().unwrap();
    assert_eq!(saved.phase, MovePhase::Cancelled);
    let session = crate::database::load_state().unwrap().sessions[id].clone();
    assert_eq!(
        session.state,
        if dead {
            SessionState::Error
        } else {
            SessionState::Running
        }
    );
    if dead {
        assert!(saved.recovery_session.is_some());
    }
    assert!(
        !mj_core::state::source_cut_machine::move_awaits_source_stop_reconciliation(
            saved.in_place,
            saved.phase,
            saved.queue_admission_started,
            session.state,
            saved.recovery_session.is_some(),
            saved.checkpoint.is_some(),
            crate::database::load_suspend_generation(id)
                .unwrap()
                .is_some(),
        )
    );
    channels.shutdown.shutdown().await.unwrap();
}
