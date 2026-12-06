use super::*;
use crate::pollers::QUOTA_REFRESH_INTERVAL;
use std::collections::BTreeMap;

use agent_client_protocol::v1::schema::{
    SessionConfigOption, SessionConfigOptionCategory, SessionConfigSelectOption,
    SessionConfigSelectOptions,
};
use mj_core::config::{
    CONFIG_VERSION, Config, HarnessKind, HarnessProfile, ProjectBundle, ProjectRepository,
    TargetTemplate,
};
use mj_core::remote_git::Shorthand;
use mj_core::state::SessionState;

fn phone_move_action(session_id: &str) -> ControllerAction {
    let move_request = serde_json::from_value(serde_json::json!({
        "preparation": {
            "selection": {"session_id": session_id},
            "source_profile_id": "codex", "source_target_template_id": "podman",
            "cross_harness": false, "active": false, "queued_commands": [],
            "fingerprint": "prepared", "operation_id": "move-operation"
        },
        "queue": null, "acknowledge_interruption": true
    }))
    .unwrap();
    ControllerAction::Move {
        request: Box::new(move_request),
    }
}

#[test]
fn web_suspend_restart_resume_and_move_use_the_lifecycle_cancellation_control() {
    for action in [
        ControllerAction::Suspend {
            interrupt: false,
            session_id: "suspend-web-session".into(),
            discard_untracked: mj_core::suspend_consent::UntrackedConsent::Any,
            abort_operations: mj_core::suspend_consent::OperationConsent::None,
            without_checkpoint: false,
            confirm_no_checkpoint: false,
            history_only: false,
        },
        ControllerAction::Restart {
            session_id: "restart-web-session".into(),
            acknowledge_container_recreation: false,
        },
        phone_move_action("move-web-session"),
        ControllerAction::Resume {
            session_id: "resume-web-session".into(),
            workspace_id: "workspace".into(),
            profile_id: "profile".into(),
            target_id: "target".into(),
            queue: ResumeQueueDisposition::Start,
            additional_mounts: None,
            resource_allocation: None,
        },
    ] {
        let control = PhoneActionControl::for_action(&action);
        let lifecycle_control = control
            .lifecycle
            .as_ref()
            .expect("web lifecycle actions share their lifecycle cancellation control");
        assert!(Arc::ptr_eq(
            &control.cancelled,
            &lifecycle_control.cancelled
        ));
        assert!(control.request_cancel("test cancellation"));
        assert!(control.cancelled.load(Ordering::Acquire));
        assert!(lifecycle_control.cancelled.load(Ordering::Acquire));
    }
}

// Hard-won: 92684ad3b: unread-frontier changes must reach the viewer even when attention stays unchanged.
// Hard-won: 4c2c5b4f8: conversation jumps exposed a newer held question.
#[test]
fn ordinary_web_publications_project_only_changed_rows_at_every_history_size() {
    for count in [100, 10_000, 100_000] {
        let mut controller = controller_with_profiles(&[]);
        for index in 0..count {
            let id = format!("history-{index:06}");
            let mut record = phone_session(&id, 0);
            record.state = SessionState::Stopped;
            insert_session_fixture(&mut controller, record, None);
        }
        let sources = PhoneProjectSources::default();
        let native = mj_core::native_agent::NativeAgent {
            owner_session_id: "history-000000".into(),
            session_id: "native".into(),
            parent_session_id: None,
            name: "Inspect".into(),
            task: String::new(),
            capabilities: Default::default(),
            state: mj_core::native_agent::NativeAgentState::Running,
            availability: Default::default(),
            availability_reason: None,
            stable_id: None,
        };
        let native_rows = BTreeMap::from([("history-000000".to_owned(), vec![native.clone()])]);
        let mut live =
            mj_core::relay::RelaySnapshot::new("history-000000".into()).operational_state();
        live.relay_protocol_version = Some(mj_core::relay::RELAY_PROTOCOL_VERSION);
        live.open_request = Some(mj_core::assessment::OpenRequest {
            question: mj_core::assessment::InferredQuestion {
                turn_id: "held-b".into(),
                completed_ordinal: 20,
            },
            question_message: Some("agent:held-b".into()),
        });

        let mut views = PhoneSessionViews {
            native_agents: &native_rows,
            conversations: &Default::default(),
            sessions: &Default::default(),
            project_sources: &sources.resolved(&controller),
            operations: &Default::default(),
            move_recoveries: &Default::default(),
            capacity: &[],
            launch_failures: &[],
            reviews: &Default::default(),
        };
        let mut publisher = publication::ViewerPublication::default();
        let mut runtime = mj_client::runtime_feed::RuntimeProjection::default();
        runtime.native_agents.insert(
            native.view_id(),
            mj_core::native_agent::NativeAgentSummary {
                generation_ordinal: 1,
                agent: native.clone(),
                projection_ordinal: 0,
                projection_digest: String::new(),
                pending_input: false,
                pending_input_message: None,
                pending_input_request_id: None,
                pending_input_raised_at_ms: None,
            },
        );
        runtime.metadata.session_attention.insert(
            native.view_id(),
            mj_core::attention::SessionAttention::Working,
        );
        let attention = mj_core::attention::SessionAttention::Important;
        runtime
            .metadata
            .session_attention
            .insert("history-000000".into(), attention);
        runtime
            .metadata
            .unread_frontiers
            .insert("history-000000".into(), 80);
        let mut runtime_view = mj_client::daemon::RuntimeSessionView::from_managed(
            "history-000000".into(),
            mj_client::session::ManagedSessionView {
                attention,
                ..Default::default()
            },
        );
        runtime_view.operational = Some(live.into());
        runtime
            .sessions
            .insert("history-000000".into(), runtime_view.clone());
        views.sessions = &runtime.sessions;
        publisher.observe_runtime(&runtime, &mut Default::default(), &mut Default::default());
        let held = publisher.snapshot(&controller, &[], &Default::default(), &views, 1);
        let viewer = &held.sessions.0["history-000000"];
        let api = crate::server::api::ApiSession::from(viewer);
        assert_eq!(
            serde_json::to_value(&runtime_view).unwrap()["attention"],
            serde_json::to_value(&api).unwrap()["attention"]
        );
        assert_eq!(viewer.attention, runtime_view.attention);
        assert_eq!(viewer.unread_frontier, Some(80));
        assert_eq!(
            viewer.native_subagent_attention["native"],
            mj_core::attention::SessionAttention::Working
        );
        runtime.metadata.session_attention.insert(
            native.view_id(),
            mj_core::attention::SessionAttention::Unreachable,
        );
        publisher.observe_runtime(&runtime, &mut Default::default(), &mut Default::default());
        let refreshed = publisher.snapshot(&controller, &[], &Default::default(), &views, 2);
        assert_eq!(
            refreshed.sessions.0["history-000000"].native_subagent_attention["native"],
            mj_core::attention::SessionAttention::Unreachable
        );
        crate::server::take_viewer_row_visits();
        publisher.snapshot(&controller, &[], &Default::default(), &views, 2);
        assert_eq!(crate::server::take_viewer_row_visits(), 0);
        runtime
            .metadata
            .unread_frontiers
            .insert("history-000000".into(), 99);
        publisher.observe_runtime(&runtime, &mut Default::default(), &mut Default::default());
        let frontier_only = publisher.snapshot(&controller, &[], &Default::default(), &views, 3);
        assert_eq!(
            frontier_only.sessions.0["history-000000"].unread_frontier,
            Some(99)
        );
        assert_eq!(held.sessions.0["history-000000"].unread_frontier, Some(80));
        assert_eq!(crate::server::take_viewer_row_visits(), 1);
        controller
            .state
            .sessions
            .get_mut("history-000000")
            .unwrap()
            .session_title_override = Some("Changed".into());
        let changed = publisher.snapshot(&controller, &[], &Default::default(), &views, 4);
        assert_eq!(crate::server::take_viewer_row_visits(), 1);
        assert_eq!(changed.sessions.0["history-000000"].title, "Changed");
        assert_ne!(held.sessions.0["history-000000"].title, "Changed");
        // The public jump target must stay on shown A, despite the worker's B.
        controller
            .state
            .sessions
            .get_mut("history-000000")
            .unwrap()
            .state = SessionState::Running;
        runtime.metadata.session_attention.insert(
            "history-000000".into(),
            mj_core::attention::SessionAttention::NeedsInput,
        );
        let card = mj_client::runtime_feed::NotificationCard {
            since_ms: 1,
            badge: mj_core::attention::NotificationKind::NeedsInput,
            entries: vec![mj_core::attention::NotificationStackEntry {
                completed_at_ms: 1,
                completed_ordinal: 10,
                kind: mj_core::attention::NotificationKind::NeedsInput,
                message: mj_core::attention::EntryMessage::Found("agent:shown-a".into()),
            }],
            dismissal: Some(mj_core::attention::NotificationDismissal::Stack { revision: 20 }),
            holder: None,
            form: None,
        };
        runtime.metadata.notification_cards = Some(mj_core::snapshot_map::SnapshotMap::from([(
            "history-000000".into(),
            card,
        )]));
        publisher.observe_runtime(&runtime, &mut Default::default(), &mut Default::default());
        let shown = publisher.snapshot(&controller, &[], &Default::default(), &views, 5);
        assert_eq!(
            shown.sessions.0["history-000000"]
                .question_message
                .as_deref(),
            Some("agent:shown-a")
        );
        assert_eq!(
            runtime_view
                .operational
                .as_ref()
                .unwrap()
                .question_message(),
            Some("agent:held-b")
        );
        assert_eq!(crate::server::take_viewer_row_visits(), 1);
        runtime
            .metadata
            .notification_cards
            .as_mut()
            .unwrap()
            .get_mut("history-000000")
            .unwrap()
            .entries[0]
            .message = mj_core::attention::EntryMessage::Locating;
        publisher.observe_runtime(&runtime, &mut Default::default(), &mut Default::default());
        let locating = publisher.snapshot(&controller, &[], &Default::default(), &views, 6);
        assert_eq!(locating.sessions.0["history-000000"].question_message, None);
        assert_eq!(crate::server::take_viewer_row_visits(), 1);
        controller.state.sessions.remove("history-000000");
        let removed = publisher.snapshot(&controller, &[], &Default::default(), &views, 7);
        assert_eq!(crate::server::take_viewer_row_visits(), 0);
        assert_eq!(removed.sessions.len(), count - 1);
        if count == 100 {
            assert!(serde_json::to_value(&removed).unwrap()["sessions"].is_array());
        }
    }
}

#[tokio::test]
async fn golden_viewer_listener_resolution() {
    use std::fmt::Write as _;

    let resolved = resolve_server_args(
        ServerArgs {
            bind: "0.0.0.0:4443".into(),
            tailscale_detect: true,
            tls_cert: Some(PathBuf::from("configured-cert.pem")),
            tls_key: Some(PathBuf::from("configured-key.pem")),
        },
        tokio_util::sync::CancellationToken::new(),
    )
    .await
    .unwrap();

    assert_eq!(resolved.bind, "0.0.0.0:4443".parse().unwrap());
    assert_eq!(resolved.viewer_url, "https://0.0.0.0:4443");
    assert_eq!(
        resolved.tls_files,
        Some((
            PathBuf::from("configured-cert.pem"),
            PathBuf::from("configured-key.pem")
        ))
    );
    assert!(resolved.tailscale.is_none());
    assert!(resolved.fallback_reason.is_none());

    let mut out = String::new();
    writeln!(
        out,
        "=== explicit TLS takes precedence (1 viewer endpoint) ==="
    )
    .unwrap();
    writeln!(out, "viewer URL: {}", resolved.viewer_url).unwrap();
    writeln!(out, "listener bind: {}", resolved.bind).unwrap();
    writeln!(
        out,
        "TLS files: {}, {}",
        resolved.tls_files.as_ref().unwrap().0.display(),
        resolved.tls_files.as_ref().unwrap().1.display()
    )
    .unwrap();
    writeln!(out, "Tailscale detection: not used").unwrap();
    writeln!(out, "fallback: none").unwrap();

    let tailscale_bind = tailscale_bind("127.0.0.1:4765".parse().unwrap());
    assert_eq!(tailscale_bind, "0.0.0.0:4765".parse().unwrap());
    writeln!(out, "=== Tailscale listener bind (1 endpoint) ===").unwrap();
    writeln!(out, "listener bind: {tailscale_bind}").unwrap();
    writeln!(out, "configured port: 4765").unwrap();

    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "viewer-listener-resolution",
        &out,
    );
}

#[tokio::test]
async fn disabling_detection_keeps_the_viewer_on_loopback() {
    let resolved = resolve_server_args(
        ServerArgs {
            bind: "127.0.0.1:4765".into(),
            tailscale_detect: false,
            tls_cert: None,
            tls_key: None,
        },
        tokio_util::sync::CancellationToken::new(),
    )
    .await
    .unwrap();

    assert_eq!(resolved.bind, "127.0.0.1:4765".parse().unwrap());
    assert_eq!(resolved.viewer_url, "http://127.0.0.1:4765");
    assert!(
        resolved
            .fallback_reason
            .unwrap()
            .contains("detection is disabled")
    );
}

fn bare_preflight_config() -> Config {
    let mut config = Config::default();
    config
        .targets
        .insert("raw".into(), TargetTemplate::LocalBare);
    config
}

fn move_recovery_fixture() -> mj_core::state::MoveOperation {
    mj_core::state::MoveOperation {
        accepted_origins: Default::default(),
        quota_stop_reason: None,
        quota_completed_command_id: None,
        quota_continuation: None,
        prepared_destination: None,
        accepted_preparation: None,
        acknowledge_interruption: false,
        transfer_route: None,
        consent: Default::default(),
        skip_keep_paths: Vec::new(),
        granted_keys: Vec::new(),
        granted_ec2_rules: Vec::new(),
        in_place_continuation_command_id: None,
        in_place_state: mj_core::state::InPlaceMoveState::Unfenced,
        deferred_environment_changes: Vec::new(),
        source_snapshot: None,
        in_place: false,
        source_checkpoint_only: false,
        operation_id: "move-1".into(),
        selection: mj_core::state::MoveSelection {
            oracle: None,
            oracle_choice: None,
            subagents: None,
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            clear_resource_allocation: true,
            session_id: "session-1".into(),
            profile_id: Some("destination-profile".into()),
            target_template_id: Some("destination-target".into()),
            additional_mounts: Some(vec![mj_controller::targets::AdditionalMount {
                source: "/destination/source".into(),
                destination: "/destination/target".into(),
                access: mj_controller::targets::MountAccess::Ro,
            }]),
            resource_allocation: None,
        },
        source_profile_id: "source-profile".into(),
        source_target_template_id: "source-target".into(),
        source_target: None,
        source_native_session_id: Some("private-native-id".into()),
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: vec![mj_controller::targets::AdditionalMount {
            source: "/source/source".into(),
            destination: "/source/target".into(),
            access: mj_controller::targets::MountAccess::Cow,
        }],
        source_resource_allocation: Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 2,
            memory_bytes: 4096,
        }),
        destination_target: None,
        destination_native_session_id: None,
        destination_store_id: None,
        configuration_fingerprint: "private-fingerprint".into(),
        checkpoint: None,
        recovery_session: None,
        queue: mj_core::state::ResumeQueueDisposition::Start,
        phase: mj_core::state::MovePhase::Cancelled,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: true,
        created_at: "now".into(),
        updated_at: "now".into(),
        error: Some("private path and token".into()),
    }
}

#[test]
fn move_recovery_projection_exposes_safe_retry_settings_only() {
    let operation = move_recovery_fixture();
    let recovery = ViewerMoveRecovery::from_operation(&operation).unwrap();
    assert_eq!(recovery.phase, "cancelled");
    assert_eq!(recovery.source_profile_id, "source-profile");
    assert!(recovery.clear_resource_allocation);
    assert_eq!(recovery.source_additional_mounts.len(), 1);
    assert!(recovery.source_resource_allocation.is_some());
    assert_eq!(recovery.destination_additional_mounts.len(), 1);
    assert!(recovery.destination_resource_allocation.is_none());
    let json = serde_json::to_string(&recovery).unwrap();
    assert!(!json.contains("private-native-id"));
    assert!(!json.contains("private-fingerprint"));
    assert!(!json.contains("private path and token"));
}

// Hard-won: 0c8dcd72: The web wizard must reject a raw project directory that fails the same validation the TUI already performs.
#[test]
fn new_preflight_rejects_a_bare_project_without_a_git_head() {
    let error = run_new_preflight(
        bare_preflight_config(),
        "hel".into(),
        "raw".into(),
        Some(PathBuf::from("/definitely/not/a/project")),
    )
    .expect_err("a missing project directory must fail preflight");

    assert!(
        error
            .to_string()
            .contains("project directory does not exist or is not a directory")
    );
}

#[test]
fn golden_phone_new_session_preflight() {
    use std::fmt::Write as _;

    // A fresh primary checkout: the source tree may itself be a linked
    // worktree, which changes the managed-worktree default.
    let repository = mj_controller::controller::test_support::committed_repository();
    let accepted = run_new_preflight(
        bare_preflight_config(),
        "hel".into(),
        "raw".into(),
        Some(repository.path().to_path_buf()),
    )
    .expect("a committed repository has a valid Git HEAD");

    assert!(accepted.dirty_repositories.is_empty());
    assert!(accepted.project_directory.is_some());
    let mut out = String::new();
    writeln!(
        out,
        "=== raw local project accepted (1 preflight review) ==="
    )
    .unwrap();
    let mut stable_review = accepted;
    stable_review.project_directory = Some(PathBuf::from("<project>"));
    writeln!(
        out,
        "{}",
        serde_json::to_string_pretty(&stable_review).unwrap()
    )
    .unwrap();

    // Review is on, but the folder has no Git commits: the review step must
    // say the session will be created with review off.
    let folder = tempfile::tempdir().unwrap();
    let mut config = bare_preflight_config();
    config.profiles.insert(
        "codex".into(),
        mj_core::config::HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                PathBuf::from("/home/dev/.codex"),
            )
        },
    );
    config.review.reviewers = vec![mj_core::config::SubagentChoice {
        model: "gpt-6-astra".into(),
        effort: None,
    }];
    let mut plain = run_new_preflight(
        config.clone(),
        "hel".into(),
        "raw".into(),
        Some(folder.path().to_path_buf()),
    )
    .expect("a folder without Git commits is a valid local project");
    plain.project_directory = Some(PathBuf::from("<folder>"));
    writeln!(
        out,
        "=== folder without Git commits accepted with review off (1 preflight review) ==="
    )
    .unwrap();
    writeln!(out, "{}", serde_json::to_string_pretty(&plain).unwrap()).unwrap();

    let error = preflight_new_request(
        config,
        mj_client::daemon::NewSessionPreflightRequest {
            workspace_id: String::new(),
            profile_id: "codex".into(),
            bundle_id: String::new(),
            target_id: "raw".into(),
            project_directory: Some(folder.path().to_path_buf()),
            remote_repairs: Vec::new(),
            additional_mounts: vec![mj_controller::targets::AdditionalMount {
                source: folder.path().to_path_buf(),
                destination: "/attached".into(),
                access: mj_controller::targets::MountAccess::Ro,
            }],
        },
        CancellableProcessExecutor::new(Arc::new(AtomicBool::new(false))),
    )
    .expect_err("shared preflight refuses mounts on bare targets");
    writeln!(out, "=== shared HTTP/control launch validation ===").unwrap();
    writeln!(out, "result: rejected").unwrap();
    writeln!(out, "reason: {error}").unwrap();

    let mut config = Config::default();
    config.targets.insert(
        "podman".into(),
        TargetTemplate::LocalPodman {
            container: mj_core::config::ContainerTemplate {
                gpus: None,
                shm_size: None,
                memory_hard_limit: None,
                build_cache: None,
                image: "test-image".into(),
                pull_policy: Default::default(),
                platform: None,
                cpus: None,
                memory: None,
                environment: Default::default(),
                workspace_storage: Default::default(),
            },
        },
    );
    config.bundles.insert(
        "hel".into(),
        ProjectBundle {
            primary_repo: "hel".into(),
            repositories: vec![ProjectRepository {
                id: "hel".into(),
                github: None,
                local: Some(PathBuf::from("/definitely/not/a/repository")),
                destination: "hel".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    let error = run_new_preflight(config, "hel".into(), "podman".into(), None)
        .expect_err("an isolated bundle cannot use a local source");
    let detail = error.to_string();
    assert!(detail.contains("repository"));
    writeln!(
        out,
        "=== isolated project rejected (1 preflight review) ==="
    )
    .unwrap();
    writeln!(out, "result: rejected").unwrap();
    writeln!(
        out,
        "reason: {}",
        detail.replace("/definitely/not/a/repository", "<local repository>")
    )
    .unwrap();

    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "phone-new-session-preflight",
        &out,
    );
}

#[test]
fn image_prompts_are_offered_only_after_the_agent_advertises_them() {
    use mj_core::relay::RelaySnapshot;

    let mut snapshot = RelaySnapshot::new("image-capability-poc".into());
    assert!(!snapshot.operational_state().accepts_prompt_images());
    // ACP wire shapes, including omitted optional capabilities. Replacing the
    // advertisement must also revoke an earlier positive result.
    for (wire, supported) in [
        (serde_json::json!({}), false),
        (
            serde_json::json!({"promptCapabilities": {"image": false}}),
            false,
        ),
        (
            serde_json::json!({"promptCapabilities": {"image": true}}),
            true,
        ),
        (serde_json::json!({"promptCapabilities": {}}), false),
    ] {
        snapshot.agent_capabilities = Some(Box::new(serde_json::from_value(wire).unwrap()));
        assert_eq!(
            snapshot.operational_state().accepts_prompt_images(),
            supported
        );
    }
}

/// Issue #1025: while the daemon has no live view of a worker, every session
/// reported `chat_phase: idle` — not a stale value, but the default value of
/// an enum — even when its own durable record said a turn was running. An
/// evaluation driver reading `chat_phase == idle` treated those turns as
/// finished.
// Hard-won: #1025: A restarted daemon must not turn a still-running worker turn into reported idle.
#[test]
fn a_session_whose_turn_outlives_the_daemon_is_not_reported_idle() {
    let mut controller = controller_with_profiles(&["claude"]);
    let mut record = phone_session("session-1", 0);
    record.harness_kind = HarnessKind::Claude;
    record.last_profile = "claude".into();
    record.state = SessionState::Running;
    insert_session_fixture(&mut controller, record, None);

    let project = |execution| {
        let materialized_activity = std::collections::BTreeMap::from([(
            "session-1".to_owned(),
            mj_client::daemon::RuntimeMaterializedSession {
                last_activity_at_ms: Some(7_777),
                execution,
                ..Default::default()
            },
        )]);
        viewer_snapshot(
            &controller,
            &[],
            &std::collections::BTreeMap::new(),
            &PhoneSessionViews {
                native_agents: &Default::default(),
                conversations: &mj_core::snapshot_map::SnapshotMap::new(),

                // No live operational state: this is exactly the window after
                // a daemon restart, before it has reattached to the worker.
                sessions: &fixture_runtime_sessions(&Default::default(), &materialized_activity),

                project_sources: &Default::default(),
                operations: &std::collections::BTreeMap::new(),
                move_recoveries: &std::collections::BTreeMap::new(),
                capacity: &[],
                launch_failures: &[],
                reviews: &std::collections::BTreeMap::new(),
            },
            1,
        )
    };

    let running = project(mj_core::state::MaterializedExecutionState::Running {
        started_at_ms: 1_000,
    });
    let session = &running.sessions[0];
    assert_eq!(
        session.chat_phase,
        crate::server::ViewerChatPhase::Running,
        "a turn the durable record knows about is still running"
    );
    assert!(!session.is_idle);
    assert_eq!(
        session
            .activity_state
            .as_ref()
            .map(mj_core::activity::ActivityState::last_known),
        Some(&mj_core::activity::ActivityState::Turn {
            started_at_ms: Some(1_000),
            last_activity_at_ms: None,
        }),
        "the summary says what was last known, and that it is no longer live"
    );

    // A session the daemon cannot see and whose record shows no turn is still
    // not *confirmed* idle, so automation cannot read completion into it.
    let quiet = project(mj_core::state::MaterializedExecutionState::Idle);
    let session = &quiet.sessions[0];
    assert_eq!(session.chat_phase, crate::server::ViewerChatPhase::Idle);
    assert!(
        !session.is_idle,
        "missing operational state is not confirmed idle"
    );
}

#[test]
fn only_a_stopped_sub_agent_can_read_its_history() {
    let mut controller = controller_with_profiles(&["codex"]);
    for (id, state) in [
        ("parent", SessionState::Stopped),
        ("live-child", SessionState::Running),
        ("stopped-child", SessionState::Stopped),
        ("stopped-other", SessionState::Stopped),
    ] {
        let mut record = phone_session(id, 0);
        record.state = state;
        insert_session_fixture(&mut controller, record, Some("parent"));
    }
    for id in ["live-child", "stopped-child"] {
        controller.state.subagents.insert(
            id.into(),
            mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: mj_core::subagent::SubagentKind::Reviewer,
                reviewer_launch: None,
                child_session_id: id.into(),
                parent_session_id: "parent".into(),
                task_name: id.into(),
                profile_id: "codex".into(),
                model: None,
                effort: None,
                working_directory: PathBuf::new(),
                initial_prompt: String::new(),
                request_key: id.into(),
                created_at: "now".into(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: false,
                orchestrator: false,
            }
            .into(),
        );
    }
    let snapshot = viewer_snapshot(
        &controller,
        &[],
        &std::collections::BTreeMap::new(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &mj_core::snapshot_map::SnapshotMap::new(),
            sessions: &Default::default(),
            project_sources: &Default::default(),
            operations: &std::collections::BTreeMap::new(),
            move_recoveries: &std::collections::BTreeMap::new(),
            capacity: &[],
            launch_failures: &[],
            reviews: &std::collections::BTreeMap::new(),
        },
        1,
    );
    let read_history = |id: &str| {
        snapshot
            .sessions
            .iter()
            .find(|session| session.id == id)
            .unwrap()
            .capabilities
            .read_history
    };
    assert!(read_history("stopped-child"), "a stopped sub-agent");
    assert!(!read_history("live-child"), "a sub-agent with a worker");
    assert!(
        !read_history("stopped-other"),
        "a stopped top-level session"
    );
    assert!(!read_history("parent"), "a stopped parent");
}

#[test]
fn phone_snapshot_projects_capability_gated_and_agent_commands_with_provenance() {
    use agent_client_protocol::v1::schema::{
        AvailableCommand, AvailableCommandInput, SessionMode, SessionModeState,
        UnstructuredCommandInput,
    };
    use mj_core::relay::{RelayExecutionState, RelayOperationalState};

    use crate::server::ViewerCommandSource;

    let mut controller = controller_with_profiles(&["claude"]);
    let mut record = phone_session("session-1", 0);
    record.harness_kind = HarnessKind::Claude;
    record.last_profile = "claude".into();
    record.state = SessionState::Running;
    insert_session_fixture(&mut controller, record, None);
    let operational = RelayOperationalState {
        review_open: false,
        recorded_handbacks: vec![],
        locally_reported_finishes: vec![],
        in_place_move_hold: None,
        assessment: None,
        open_request: None,
        notification_stack: Default::default(),
        notifications_read_through: 0,
        continuation: Default::default(),
        person_input_through: 0,
        work_liveness: None,
        undelivered_mailbox_event_keys: Vec::new(),
        assessment_context: None,
        turn_completion: None,
        relay_protocol_version: Some(mj_core::relay::RELAY_PROTOCOL_VERSION),
        native_agents: Vec::new(),
        steering: None,
        cancelling_prompt_id: None,
        clear_context: false,
        clear_context_started_at_ms: None,
        native_agent_count: 0,
        expected_continuation: None,
        inferred_idle_since_ms: None,
        task_settled_at_ms: None,
        background_needed: None,
        goal: Default::default(),
        capacity_retry: None,
        retry_assessment_pending: false,
        authentication_retry_waiting: None,
        jev_rate_limit: None,
        held_login_fingerprint: None,
        authentication_retry_intent: None,
        activity_turn_started_at_ms: None,
        session_id: "session-1".into(),
        store_id: None,
        idle_since_ms: None,
        execution: RelayExecutionState::Idle,
        latest_ordinal: 0,
        latest_digest: String::new(),
        acknowledged_through: 0,
        acknowledged_digest: String::new(),
        recovery_floor_ordinal: 0,
        recovery_floor_digest: String::new(),
        native_session_id: None,
        native_continuity_lost: false,
        replaced_unused_native_session_id: None,
        checkpoint_only: false,
        acp_ready: None,
        harness_preparation: None,
        agent_capabilities: None,
        agent_info: None,
        runtime: None,
        steering_supported: None,
        mailbox_delivery: None,
        turn_controls: None,
        config_options: Vec::new().into(),
        modes: Some(SessionModeState::new(
            "default",
            vec![
                SessionMode::new("default", "Default"),
                SessionMode::new("plan", "Plan"),
            ],
        )),
        available_commands: vec![
            AvailableCommand::new("inspect", " Inspect the workspace ").input(
                AvailableCommandInput::Unstructured(UnstructuredCommandInput::new(" query ")),
            ),
            AvailableCommand::new("Review", "agent collision"),
            AvailableCommand::new("INSPECT", "duplicate agent command"),
        ]
        .into(),
        config: std::collections::BTreeMap::new(),
        active_prompt: None,
        queued_prompts: Vec::new(),
        active_user_shells: Vec::new(),
        active_agent_terminals: Vec::new(),
        checkpoint_barrier: None,
        checkpoint_ready: None,
        last_acp_activity_at_ms: None,
        current_step_started_at_ms: None,
        foreground_tool_started_at_ms: None,
        tools_in_flight: Vec::new(),
        activity: None,
        harness_turn: None,
        last_harness_turn_started_ordinal: None,
        background_commands: Vec::new(),
        background_work_known: None,
    };
    let mut operational =
        std::collections::BTreeMap::from([("session-1".into(), operational.into())]);
    let materialized_activity = std::collections::BTreeMap::from([(
        "session-1".to_owned(),
        mj_client::daemon::RuntimeMaterializedSession {
            last_activity_at_ms: Some(7_777_i64),
            execution: mj_core::state::MaterializedExecutionState::Idle,
            ..Default::default()
        },
    )]);
    let project = |operational: &std::collections::BTreeMap<
        String,
        mj_core::snapshot_map::SharedSnapshot<RelayOperationalState>,
    >| {
        viewer_snapshot(
            &controller,
            &[],
            &std::collections::BTreeMap::new(),
            &PhoneSessionViews {
                native_agents: &Default::default(),
                conversations: &mj_core::snapshot_map::SnapshotMap::new(),
                sessions: &fixture_runtime_sessions(operational, &materialized_activity),

                project_sources: &Default::default(),
                operations: &std::collections::BTreeMap::new(),
                move_recoveries: &std::collections::BTreeMap::new(),
                capacity: &[],
                launch_failures: &[],
                reviews: &std::collections::BTreeMap::new(),
            },
            1,
        )
    };
    let snapshot = project(&operational);
    let session = &snapshot.sessions[0];

    assert_eq!(session.display_location, "podman");
    assert_eq!(session.last_activity_at_ms, Some(7_777));
    assert_eq!(
        session.activity_details,
        Some(crate::server::ViewerActivityDetails {
            kind: ViewerActivityKind::Idle,
            turn_started_at_ms: None,
            step_started_at_ms: None,
            background_started_at_ms: None,
            idle_since_ms: None,
            last_activity_at_ms: None,
            label: None,
        })
    );

    assert!(session.capabilities.prompt);
    assert!(session.capabilities.set_plan_mode);
    assert!(
        !session.capabilities.interrupt_turn,
        "nothing is running to interrupt"
    );
    // A turn Claude Code started on its own after a background task can be
    // stopped from the phone as well.
    operational.get_mut("session-1").unwrap().harness_turn = Some(mj_core::relay::HarnessTurn {
        started_at_ms: 1_000,
    });
    operational.get_mut("session-1").unwrap().turn_controls = Some(mj_core::relay::TurnControls {
        status: mj_core::relay::TurnControlStatus::Ready,
        primary: None,
        interrupt: Some(mj_core::relay::RelayCommand::CancelTurn),
        message: None,
    });
    assert!(
        project(&operational).sessions[0]
            .capabilities
            .interrupt_turn
    );
    operational.get_mut("session-1").unwrap().harness_turn = None;
    operational.get_mut("session-1").unwrap().turn_controls = None;
    assert_eq!(
        session
            .available_commands
            .iter()
            .map(|command| (command.name.as_str(), command.source))
            .collect::<Vec<_>>(),
        vec![
            ("help", ViewerCommandSource::Mj),
            ("detach", ViewerCommandSource::Mj),
            ("plan", ViewerCommandSource::Mj),
            ("implement", ViewerCommandSource::Mj),
            ("review", ViewerCommandSource::Mj),
            ("inspect", ViewerCommandSource::Agent),
        ]
    );
    let inspect = session.available_commands.last().unwrap();
    assert_eq!(inspect.description, "Inspect the workspace");
    assert_eq!(inspect.argument.as_deref(), Some("query"));

    // `/fast` follows the dashboard's rule: the harness must advertise
    // `fast-mode` with both on and off. A model selector alone (DSH, Claude,
    // Kimi) does not earn it; Codex's fast-mode option does.
    let model_option = || {
        SessionConfigOption::select(
            "model",
            "Model",
            "a",
            SessionConfigSelectOptions::Ungrouped(vec![SessionConfigSelectOption::new("a", "A")]),
        )
        .category(SessionConfigOptionCategory::Model)
    };
    let fast_option = |values: &[&str]| {
        SessionConfigOption::select(
            "fast-mode",
            "Fast mode",
            "off",
            SessionConfigSelectOptions::Ungrouped(
                values
                    .iter()
                    .map(|value| {
                        SessionConfigSelectOption::new(value.to_string(), value.to_string())
                    })
                    .collect(),
            ),
        )
    };
    for (options, offers_fast) in [
        (vec![model_option()], false),
        (vec![model_option(), fast_option(&["on"])], false),
        (vec![model_option(), fast_option(&["on", "off"])], true),
        (Vec::new(), false),
    ] {
        let offers_config = !options.is_empty();
        operational.get_mut("session-1").unwrap().config_options = options.into();
        let names = project(&operational).sessions[0]
            .available_commands
            .iter()
            .map(|command| command.name.clone())
            .collect::<Vec<_>>();
        assert_eq!(names.contains(&"fast".to_owned()), offers_fast, "{names:?}");
        assert_eq!(
            names.contains(&"config".to_owned()),
            offers_config,
            "{names:?}"
        );
    }

    assert!(session.is_idle);
    assert_eq!(session.activity, "[idle]");
    let state = operational.get_mut("session-1").unwrap();
    state
        .background_commands
        .push(mj_core::relay::BackgroundCommand {
            id: "background-1".into(),
            started_at_ms: 1_000,
            command: "background check".into(),
            can_stop: true,
        });
    let background = project(&operational);
    assert_eq!(
        background.sessions[0].background_tasks,
        vec![ViewerBackgroundTask {
            id: "background-1".into(),
            command: "background check".into(),
            started_at_ms: 1_000,
            can_stop: true,
        }]
    );
    assert!(!background.sessions[0].is_idle);
    assert!(background.sessions[0].activity.starts_with("BG "));
    let state = operational.get_mut("session-1").unwrap();
    state.background_commands.clear();
    // A phase flag alone can be stale; a current SDK step proves work.
    state.execution = RelayExecutionState::Running;
    let stale_running = project(&operational);
    assert!(stale_running.sessions[0].is_idle);
    operational
        .get_mut("session-1")
        .unwrap()
        .current_step_started_at_ms = Some(1_000);
    let running = project(&operational);
    assert!(!running.sessions[0].is_idle);
    assert_ne!(running.sessions[0].activity, "[idle]");
    operational.get_mut("session-1").unwrap().execution = RelayExecutionState::Idle;
    let idle_again = project(&operational);
    assert!(idle_again.sessions[0].is_idle);
    assert_eq!(idle_again.sessions[0].activity, "[idle]");
    let unknown = project(&std::collections::BTreeMap::new());
    assert!(!unknown.sessions[0].is_idle);
    assert!(unknown.sessions[0].activity.is_empty());
    assert!(unknown.sessions[0].activity_details.is_none());
}

// Hard-won: #1209: losing contact with an idle worker left the cached session looking ready.
#[test]
fn disconnected_worker_never_projects_cached_idle_as_ready() {
    let id = "session-1";
    let mut controller = controller_with_profiles(&["codex"]);
    let mut record = phone_session(id, 0);
    record.state = SessionState::Running;
    insert_session_fixture(&mut controller, record, None);
    let mut operational = mj_core::relay::RelaySnapshot::new(id.into()).operational_state();
    operational.config_options = vec![
        SessionConfigOption::select(
            "model",
            "Model",
            "sol",
            SessionConfigSelectOptions::Ungrouped(vec![SessionConfigSelectOption::new(
                "sol", "Sol",
            )]),
        )
        .category(SessionConfigOptionCategory::Model),
    ]
    .into();
    let mut sessions = fixture_runtime_sessions(
        &BTreeMap::from([(id.into(), operational.into())]),
        &BTreeMap::from([(
            id.into(),
            mj_client::daemon::RuntimeMaterializedSession {
                execution: mj_core::state::MaterializedExecutionState::Idle,
                last_activity_at_ms: Some(7_777),
                ..Default::default()
            },
        )]),
    );
    let project = |sessions: &mj_core::snapshot_map::SnapshotMap<_, _>| {
        viewer_snapshot(
            &controller,
            &[],
            &Default::default(),
            &PhoneSessionViews {
                sessions,
                native_agents: &Default::default(),
                conversations: &Default::default(),
                project_sources: &Default::default(),
                operations: &Default::default(),
                move_recoveries: &Default::default(),
                capacity: &[],
                launch_failures: &[],
                reviews: &Default::default(),
            },
            1,
        )
    };
    assert!(project(&sessions).sessions[0].is_idle);

    let view = sessions.get_mut(id).unwrap();
    view.connected = false;
    view.error = Some(mj_client::session::ViewError::Unreachable("offline".into()));
    let snapshot = project(&sessions);
    let session = &snapshot.sessions[0];
    assert!(!session.verdict.idle);
    assert!(!session.is_idle);
    assert_eq!(session.chat_phase, crate::server::ViewerChatPhase::Idle);
    assert_eq!(
        session.activity_state,
        Some(mj_core::activity::while_disconnected(
            mj_core::state::MaterializedExecutionState::Idle,
            Some(7_777),
        )),
    );
    assert!(session.activity_details.is_none());
    assert_eq!(session.config_options[0].current.as_deref(), Some("sol"));
    assert_eq!(
        session.relay_state,
        Some(crate::server::api::RelayState::Unreachable)
    );
}

// Hard-won: b72adcc6f: the viewer must distinguish pending checks from failed assessments on idle sessions.
#[test]
fn golden_phone_session_snapshot() {
    use std::fmt::Write as _;

    fn section(out: &mut String, label: &str, size: &str, value: &serde_json::Value) {
        writeln!(out, "=== {label} ({size}) ===").unwrap();
        writeln!(out, "{}", serde_json::to_string_pretty(value).unwrap()).unwrap();
    }

    fn session_card(session: &crate::server::ViewerSession) -> serde_json::Value {
        let mut value = serde_json::to_value(session).unwrap();
        // The viewer formats relative activity clocks against SystemTime; the
        // family assertions cover the other session-card fields.
        value["activity"] = "<relative activity clock>".into();
        value
    }

    fn wire_row(session: &crate::server::ViewerSession) -> serde_json::Value {
        let projected = crate::server::viewer_wire::row(session).unwrap();
        let mut row = projected.row;
        if row.get("activity").is_some() {
            row["activity"] = "<relative activity clock>".into();
        }
        serde_json::json!({"row": row, "interned": projected.interned})
    }

    let mut out = String::new();

    let make_options = |model, effort| {
        vec![
            SessionConfigOption::select(
                "model_selector",
                "Model",
                model,
                SessionConfigSelectOptions::Ungrouped(vec![
                    SessionConfigSelectOption::new("sonnet", "Claude Sonnet"),
                    SessionConfigSelectOption::new("opus", "Claude Opus"),
                ]),
            )
            .category(SessionConfigOptionCategory::Model),
            SessionConfigOption::select(
                "reasoning_effort",
                "Effort",
                effort,
                SessionConfigSelectOptions::Ungrouped(vec![
                    SessionConfigSelectOption::new("high", "High"),
                    SessionConfigSelectOption::new("max", "Maximum"),
                ]),
            ),
        ]
    };
    for (label, model, effort) in [
        ("initial advertised options", "sonnet", "high"),
        ("updated advertised options", "opus", "max"),
    ] {
        let options = make_options(model, effort);
        let facts = mj_core::acp::AcpSessionFacts::from_operational(
            HarnessKind::Claude,
            &BTreeMap::new(),
            &options,
            None,
        );
        let projected = crate::server::viewer_config_options(&options, &facts);
        section(
            &mut out,
            label,
            "1 session card configuration",
            &serde_json::to_value(projected).unwrap(),
        );
    }

    let mut controller = controller_with_profiles(&["codex"]);
    controller.config.targets.insert(
        "podman".into(),
        serde_json::from_value(serde_json::json!({"kind": "local-podman", "image": "image"}))
            .unwrap(),
    );
    for id in ["session-1", "child-1"] {
        let mut record = phone_session(id, 0);
        record.state = SessionState::Running;
        insert_session_fixture(&mut controller, record, Some("session-1"));
    }
    controller.state.subagents.insert(
        "child-1".into(),
        mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: "child-1".into(),
            parent_session_id: "session-1".into(),
            task_name: "piece".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            initial_prompt: String::new(),
            request_key: "request".into(),
            created_at: "now".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        }
        .into(),
    );
    let workspace = |id: &str| mj_core::workspace::WorkspaceRecord {
        id: id.into(),
        name: id.into(),
        created_at: "now".into(),
        last_opened_at: "now".into(),
        session_count: 1,
    };
    let one_workspace = vec![workspace("workspace-1")];
    let two_workspaces = vec![workspace("workspace-1"), workspace("workspace-2")];
    let operational_state = |session_id: &str| {
        serde_json::from_value::<mj_core::relay::RelayOperationalState>(serde_json::json!({
            "session_id": session_id,
            "execution": "idle",
            "latest_ordinal": 0,
            "latest_digest": "",
            "acknowledged_through": 0,
            "acknowledged_digest": "",
            "recovery_floor_ordinal": 0,
            "recovery_floor_digest": "",
            "native_session_id": null,
            "agent_capabilities": null,
            "agent_info": null,
            "config_options": [],
            "available_commands": [],
            "config": {},
            "active_prompt": null,
            "queued_prompts": [],
            "checkpoint_barrier": null,
            "checkpoint_ready": null,
        }))
        .unwrap()
    };
    let operational = BTreeMap::from([
        (
            "session-1".to_owned(),
            operational_state("session-1").into(),
        ),
        ("child-1".to_owned(), operational_state("child-1").into()),
    ]);
    let native_agent = |state| mj_core::native_agent::NativeAgent {
        availability: Default::default(),
        availability_reason: None,
        stable_id: Some("agent-1".into()),
        owner_session_id: "session-1".into(),
        session_id: "provider-session-1".into(),
        parent_session_id: None,
        name: "Research helper".into(),
        task: "private task text".into(),
        capabilities: Default::default(),
        state,
    };
    let live_native_agents = BTreeMap::from([(
        "session-1".to_owned(),
        vec![native_agent(
            mj_core::native_agent::NativeAgentState::Running,
        )],
    )]);
    let stopped_native_agents = BTreeMap::from([(
        "session-1".to_owned(),
        vec![native_agent(
            mj_core::native_agent::NativeAgentState::Completed,
        )],
    )]);
    let no_native_agents = BTreeMap::new();
    let project =
        |controller: &Controller,
         workspaces: &[mj_core::workspace::WorkspaceRecord],
         operational: &BTreeMap<
            String,
            mj_core::snapshot_map::SharedSnapshot<mj_core::relay::RelayOperationalState>,
        >,
         native_agents: &BTreeMap<String, Vec<mj_core::native_agent::NativeAgent>>| {
            viewer_snapshot(
                controller,
                workspaces,
                &BTreeMap::new(),
                &PhoneSessionViews {
                    native_agents,
                    conversations: &Default::default(),
                    sessions: &fixture_runtime_sessions(operational, &Default::default()),

                    project_sources: &Default::default(),
                    operations: &Default::default(),
                    move_recoveries: &Default::default(),
                    capacity: &[],
                    launch_failures: &[],
                    reviews: &Default::default(),
                },
                1,
            )
        };
    let eligible = project(
        &controller,
        &two_workspaces,
        &operational,
        &live_native_agents,
    );
    section(
        &mut out,
        "live container session with a second workspace",
        "1 session card",
        &session_card(&eligible.sessions.0["session-1"]),
    );
    section(
        &mut out,
        "wire detail row for a live session",
        "1 session row and intern table",
        &wire_row(&eligible.sessions.0["session-1"]),
    );
    let one = project(&controller, &one_workspace, &operational, &no_native_agents);
    section(
        &mut out,
        "only workspace",
        "1 session card",
        &session_card(&one.sessions.0["session-1"]),
    );
    for (label, status) in [
        (
            "idle with a pending assessment",
            mj_core::assessment::Status::Pending,
        ),
        (
            "idle with a failed assessment",
            mj_core::assessment::Status::Failed,
        ),
    ] {
        let mut assessing = operational.clone();
        let state = assessing.get_mut("session-1").unwrap();
        let mut assessment = mj_core::assessment::TurnAssessment::pending(
            "completed-turn".into(),
            10,
            1_000,
            mj_core::activity::verdict::CompletionEvidence::bounded("EndTurn", None),
        );
        assessment.status = status;
        state.assessment = Some(std::sync::Arc::new(assessment));
        state.retry_assessment_pending = true;
        state.idle_since_ms = Some(1_000);
        let snapshot = project(&controller, &one_workspace, &assessing, &no_native_agents);
        let session = &snapshot.sessions.0["session-1"];
        section(
            &mut out,
            label,
            "1 session row and intern table",
            &serde_json::json!({
                "control_retry_assessment_pending": true,
                "activity": session.activity,
                "session": wire_row(session),
            }),
        );
    }
    let mut busy = operational.clone();
    busy.get_mut("child-1").unwrap().harness_turn = Some(mj_core::relay::HarnessTurn {
        started_at_ms: 1_000,
    });
    let child_busy = project(&controller, &two_workspaces, &busy, &no_native_agents);
    section(
        &mut out,
        "turn running in child session",
        "2 session cards",
        &serde_json::json!({
            "parent": session_card(&child_busy.sessions.0["session-1"]),
            "child": session_card(&child_busy.sessions.0["child-1"])
        }),
    );
    controller
        .config
        .targets
        .insert("podman".into(), TargetTemplate::LocalBare);
    let bare = project(
        &controller,
        &two_workspaces,
        &operational,
        &no_native_agents,
    );
    section(
        &mut out,
        "bare target",
        "1 session card",
        &session_card(&bare.sessions.0["session-1"]),
    );
    controller
        .state
        .sessions
        .get_mut("session-1")
        .unwrap()
        .state = SessionState::Stopped;
    let stopped = project(
        &controller,
        &two_workspaces,
        &operational,
        &stopped_native_agents,
    );
    section(
        &mut out,
        "stopped session without recovery copy",
        "1 session card",
        &session_card(&stopped.sessions.0["session-1"]),
    );
    section(
        &mut out,
        "wire summary row for a settled suspended session",
        "1 session row and intern table",
        &wire_row(&stopped.sessions.0["session-1"]),
    );

    let mut controller = controller_with_profiles(&["codex"]);
    let mut record = phone_session("session-1", 0);
    record.state = SessionState::Running;
    insert_session_fixture(&mut controller, record, None);
    let entry = |id: u64, role: &'static str, recorded_at_ms: Option<i64>| {
        crate::server::BrowserTranscriptEntry {
            tool_detail_trimmed: false,
            stable_id: None,
            command_id: None,
            id,
            updated_seq: id,
            role,
            label: "label".into(),
            recorded_at_ms,
            tool_ended_at_ms: None,
            lines: vec!["line".into()],
            disclosures: Vec::new(),
            generated: false,
            glyph: "●",
            tone: "agent",
            tool_status: None,
            diffstats: Vec::new(),
        }
    };
    let conversations = |entries: Vec<crate::server::BrowserTranscriptEntry>| {
        mj_core::snapshot_map::SnapshotMap::from([(
            "session-1".to_owned(),
            crate::daemon::browser::ConversationPreview::of(
                ConversationProjectionKey {
                    ordinal: 3,
                    digest: String::new(),
                },
                &BrowserTranscript {
                    latest_seq: 3,
                    presentation_key: "key".into(),
                    window_start_seq: 1,
                    reset: false,
                    entries: entries.into_iter().map(Arc::new).collect(),
                },
            ),
        )])
    };
    let project_conversation = |conversations: &mj_core::snapshot_map::SnapshotMap<
        String,
        crate::daemon::browser::ConversationPreview,
    >| {
        viewer_snapshot(
            &controller,
            &[],
            &BTreeMap::new(),
            &PhoneSessionViews {
                native_agents: &Default::default(),
                conversations,
                sessions: &Default::default(),
                project_sources: &Default::default(),
                operations: &Default::default(),
                move_recoveries: &Default::default(),
                capacity: &[],
                launch_failures: &[],
                reviews: &Default::default(),
            },
            1,
        )
    };
    let with_top_level = project_conversation(&conversations(vec![
        entry(1, "user", Some(1_000)),
        entry(2, "tool", Some(9_999)),
        entry(3, "agent", Some(2_000)),
    ]));
    let session = &with_top_level.sessions.0["session-1"];
    section(
        &mut out,
        "last top-level message time",
        "1 session card",
        &session_card(session),
    );
    let without_times = project_conversation(&conversations(vec![
        entry(1, "user", None),
        entry(2, "agent", None),
    ]));
    let session = &without_times.sessions.0["session-1"];
    section(
        &mut out,
        "messages without recorded times",
        "1 session card",
        &session_card(session),
    );
    let no_conversation = project_conversation(&mj_core::snapshot_map::SnapshotMap::new());
    let session = &no_conversation.sessions.0["session-1"];
    section(
        &mut out,
        "conversation not available",
        "1 session card",
        &session_card(session),
    );

    let session_id = "0123456789abcdef0123456789abcdef";
    let mut active_actions = std::collections::BTreeSet::new();
    let mut action_sessions = BTreeMap::new();
    track_started_phone_session(&mut active_actions, &mut action_sessions, 7, session_id).unwrap();
    let mut controller = controller_with_profiles(&[]);
    insert_session_fixture(&mut controller, phone_session(session_id, 0), None);
    let started = viewer_snapshot(
        &controller,
        &[],
        &BTreeMap::new(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &Default::default(),
            sessions: &Default::default(),
            project_sources: &Default::default(),
            operations: &Default::default(),
            move_recoveries: &Default::default(),
            capacity: &[],
            launch_failures: &[],
            reviews: &Default::default(),
        },
        1,
    );
    let row = &started.sessions.0[session_id];
    section(
        &mut out,
        "phone launch before provisioning completes",
        "1 session card and action",
        &serde_json::json!({
            "session": session_card(row),
            "action": {
                "active": active_actions.contains(session_id),
                "session_id": action_sessions.get(&7)
            }
        }),
    );

    let mut quota_controller =
        controller_with_profiles(&["agy", "claude", "claude-unknown", "codex"]);
    quota_controller
        .config
        .profiles
        .get_mut("agy")
        .unwrap()
        .kind = HarnessKind::Antigravity;
    quota_controller
        .config
        .profiles
        .get_mut("claude")
        .unwrap()
        .kind = HarnessKind::Claude;
    quota_controller
        .config
        .profiles
        .get_mut("claude-unknown")
        .unwrap()
        .kind = HarnessKind::Claude;
    let quota_window =
        |label: &str,
         remaining_percent: Option<u8>,
         model_scope: Option<&str>,
         duration_seconds: i64| mj_controller::quota::QuotaWindow {
            label: label.into(),
            remaining_percent,
            duration_seconds: Some(duration_seconds),
            model_scope: model_scope.map(str::to_owned),
            used: None,
            limit: None,
            resets: None,
            resets_at_epoch_seconds: Some(2_000_000_000),
        };
    let quota_report = |profile_id: &str, harness: HarnessKind, windows| ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness,
        windows,
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: 0,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    };
    let quota_reports = BTreeMap::from([
        (
            "agy".into(),
            quota_report(
                "agy",
                HarnessKind::Antigravity,
                vec![
                    quota_window(
                        "Week",
                        Some(73),
                        Some(mj_client::quota::AntigravityQuotaPool::Gemini.model_scope()),
                        7 * 24 * 60 * 60,
                    ),
                    quota_window(
                        "5H",
                        Some(48),
                        Some(mj_client::quota::AntigravityQuotaPool::Gemini.model_scope()),
                        5 * 60 * 60,
                    ),
                    quota_window(
                        "Week",
                        Some(0),
                        Some(mj_client::quota::AntigravityQuotaPool::Claude.model_scope()),
                        7 * 24 * 60 * 60,
                    ),
                    quota_window(
                        "5H",
                        Some(81),
                        Some(mj_client::quota::AntigravityQuotaPool::Claude.model_scope()),
                        5 * 60 * 60,
                    ),
                ],
            ),
        ),
        (
            "claude".into(),
            quota_report(
                "claude",
                HarnessKind::Claude,
                vec![
                    quota_window("Week", Some(21), None, 7 * 24 * 60 * 60),
                    quota_window("Week (Fable)", Some(17), Some("fable"), 7 * 24 * 60 * 60),
                    quota_window("5H", Some(63), None, 5 * 60 * 60),
                ],
            ),
        ),
        (
            "claude-unknown".into(),
            quota_report(
                "claude-unknown",
                HarnessKind::Claude,
                vec![
                    quota_window("Week", None, None, 7 * 24 * 60 * 60),
                    quota_window("Week (Fable)", Some(17), Some("fable"), 7 * 24 * 60 * 60),
                    quota_window("5H", Some(63), None, 5 * 60 * 60),
                ],
            ),
        ),
        (
            "codex".into(),
            quota_report(
                "codex",
                HarnessKind::Codex,
                vec![
                    quota_window("Week", Some(70), None, 7 * 24 * 60 * 60),
                    quota_window("5H", Some(80), None, 5 * 60 * 60),
                ],
            ),
        ),
    ]);
    let quota_snapshot = viewer_snapshot(
        &quota_controller,
        &[],
        &quota_reports,
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &Default::default(),
            sessions: &Default::default(),
            project_sources: &Default::default(),
            operations: &Default::default(),
            move_recoveries: &Default::default(),
            capacity: &[],
            launch_failures: &[],
            reviews: &Default::default(),
        },
        1,
    );
    section(
        &mut out,
        "viewer quota windows",
        "Antigravity, Claude, unknown Claude, and Codex profiles",
        &serde_json::json!({
            "profiles": quota_snapshot.profiles.iter().map(|profile| serde_json::json!({
                "id": profile.id,
                "quota_pools": profile.quota_pools,
                "quota": profile.quota,
            })).collect::<Vec<_>>(),
        }),
    );

    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "phone-session-snapshot", &out);
}

fn controller_with_profiles(ids: &[&str]) -> Controller {
    Controller {
        config: Config {
            images: Default::default(),
            mcp: Default::default(),
            keys: Default::default(),
            jev: Default::default(),
            quota: Default::default(),
            subagents: Default::default(),
            version: CONFIG_VERSION,
            sessions_side: Default::default(),
            sidebar_size: Default::default(),
            advanced: Default::default(),
            notify: Default::default(),
            spinner: Default::default(),
            theme: Default::default(),
            phone: Default::default(),
            daemon: Default::default(),
            github: Default::default(),
            guardian: Default::default(),
            review: Default::default(),
            sessionwiki: Default::default(),
            legacy_startup: (),
            default_targets: Default::default(),
            disabled_targets: Default::default(),
            machines: Default::default(),
            profiles: ids
                .iter()
                .map(|id| {
                    (
                        (*id).to_owned(),
                        HarnessProfile {
                            ..mj_core::config::HarnessProfile::new(
                                HarnessKind::Codex,
                                PathBuf::from("/home/agent").join(id),
                            )
                        },
                    )
                })
                .collect(),
            bundles: std::collections::BTreeMap::new(),
            targets: std::collections::BTreeMap::new(),
        },
        state: State::default(),
    }
}

// Hard-won: 97bf5586: A silent target must carry its unavailable status into the web picker snapshot.
#[test]
fn snapshot_publishes_launch_availability_from_the_runtime_capture() {
    use mj_client::availability::{
        AvailabilityNote, AvailabilityVerdict, BrowserAvailabilityReasons, RuntimeAvailability,
    };
    let mut controller = controller_with_profiles(&["codex"]);
    for id in ["answering", "silent", "unread"] {
        controller
            .config
            .targets
            .insert(id.into(), TargetTemplate::LocalBare);
    }
    let reading = |id: &str, has_error: bool| crate::server::ViewerTargetCapacity {
        id: id.into(),
        label: id.into(),
        target_ids: vec![id.into()],
        cpu_percent: None,
        memory_used_bytes: None,
        memory_total_bytes: None,
        logical_cores: None,
        container_capacity: None,
        disk_total_bytes: None,
        virtual_machines: None,
        sampled_at_epoch_seconds: Some(1),
        refreshing: false,
        stale: false,
        has_error,
        storage: Vec::new(),
    };
    let capacity = [reading("answering", true), reading("silent", false)];
    let sources = PhoneProjectSources::default();
    let mut publication = super::publication::ViewerPublication::default();
    let missing = AvailabilityVerdict::Missing {
        reason: "SSH to silent failed.".into(),
    };
    let private = "private-credential-excerpt";
    let mut runtime = mj_client::runtime_feed::RuntimeProjection::default();
    runtime.metadata.availability = RuntimeAvailability {
        profiles: [(
            "codex".into(),
            AvailabilityVerdict::Missing {
                reason: private.into(),
            },
        )]
        .into(),
        target_notes: vec![AvailabilityNote {
            full: private.into(),
            text: private.into(),
            routine: false,
        }],
        browser: BrowserAvailabilityReasons {
            profiles: [("codex".into(), "Verify the profile.".into())].into(),
            targets: [("silent".into(), "SSH to silent failed.".into())].into(),
            target_notes: vec![AvailabilityNote {
                full: "SSH to silent failed.".into(),
                text: "SSH to silent failed.".into(),
                routine: false,
            }],
        },
        targets: [
            ("answering".into(), AvailabilityVerdict::Available),
            (
                "silent".into(),
                AvailabilityVerdict::Missing {
                    reason: private.into(),
                },
            ),
            ("unread".into(), AvailabilityVerdict::Unknown),
        ]
        .into(),
        ..Default::default()
    }
    .into();
    publication.observe_runtime(&runtime, &mut Default::default(), &mut Default::default());
    let snapshot = publication.snapshot(
        &controller,
        &[],
        &Default::default(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &Default::default(),
            sessions: &Default::default(),
            project_sources: &sources.resolved(&controller),
            operations: &Default::default(),
            move_recoveries: &Default::default(),
            capacity: &capacity,
            launch_failures: &[],
            reviews: &Default::default(),
        },
        1,
    );
    assert!(!serde_json::to_string(&snapshot).unwrap().contains(private));
    assert_eq!(
        snapshot.profiles[0].availability.missing_reason(),
        Some("Verify the profile.")
    );
    assert_eq!(
        snapshot.target_availability_notes[0].text,
        "SSH to silent failed."
    );
    let target = |id: &str| snapshot.targets.iter().find(|t| t.id == id).unwrap();
    assert_eq!(
        target("answering").availability,
        AvailabilityVerdict::Available
    );
    assert_eq!(target("silent").availability, missing);
    assert_eq!(target("unread").availability, AvailabilityVerdict::Unknown);
    let json = serde_json::to_value(target("silent")).unwrap();
    assert_eq!(
        json["availability"],
        serde_json::json!({"status": "missing", "reason": "SSH to silent failed."})
    );
}

fn snapshot_with_project_sources(
    controller: &Controller,
    sources: &PhoneProjectSources,
) -> ViewerSnapshot {
    viewer_snapshot(
        controller,
        &[],
        &Default::default(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &Default::default(),
            sessions: &Default::default(),
            project_sources: &sources.resolved(controller),
            operations: &Default::default(),
            move_recoveries: &Default::default(),
            capacity: &[],
            launch_failures: &[],
            reviews: &Default::default(),
        },
        1,
    )
}

#[tokio::test]
async fn phone_projects_resolve_origins_and_discard_results_after_location_changes() {
    let root = tempfile::tempdir().unwrap();
    let mut controller = controller_with_profiles(&["codex"]);
    controller
        .config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    for (id, origin) in [
        ("first-checkout", "git@github.com:BrokkAi/hel.git"),
        ("second-checkout", "https://github.com/BrokkAi/hel.git"),
    ] {
        let directory = root.path().join(id);
        std::fs::create_dir(&directory).unwrap();
        for args in [vec!["init"], vec!["remote", "add", "origin", origin]] {
            let command = mj_controller::targets::CommandSpec::new(
                "git",
                ["-C".to_owned(), directory.to_string_lossy().into_owned()]
                    .into_iter()
                    .chain(args.into_iter().map(str::to_owned)),
            );
            assert_eq!(ProcessExecutor.execute(&command).unwrap().status, 0);
        }
        let mut record = phone_session(id, 0);
        record.project_directory = Some(directory);
        record.target_template_id = "local".into();
        controller
            .state
            .environment_owners
            .insert(id.into(), id.into());
        controller.state.sessions.insert(id.into(), record);
    }
    let mut sources = PhoneProjectSources::default();
    sources.synchronize(&controller);
    assert_eq!(sources.jobs.len(), 2);
    tokio::time::timeout(Duration::from_secs(10), async {
        while let Some(result) = sources.jobs.join_next().await {
            sources.complete(result.unwrap());
        }
    })
    .await
    .unwrap();
    let snapshot = snapshot_with_project_sources(&controller, &sources);
    assert_eq!(
        snapshot.sessions[0].project_key,
        snapshot.sessions[1].project_key
    );
    assert!(
        snapshot
            .sessions
            .iter()
            .all(|session| session.project_label == "hel")
    );
    assert!(
        !serde_json::to_string(&snapshot)
            .unwrap()
            .contains(&root.path().to_string_lossy().to_string())
    );
    sources.synchronize(&controller);
    assert!(
        sources.jobs.is_empty(),
        "unchanged inputs reuse the resolved origin"
    );

    let previous = &sources.entries["first-checkout"];
    let late = ProjectSourceResolved {
        cancelled: previous.cancelled.clone(),
        session_id: "first-checkout".into(),
        key: previous.key.clone(),
        result: Ok(ProjectSourceIdentity::git_remote("old/wrong", Shorthand::Allowed).unwrap()),
    };
    controller
        .state
        .sessions
        .get_mut("first-checkout")
        .unwrap()
        .project_directory = None;
    let snapshot = snapshot_with_project_sources(&controller, &sources);
    assert_ne!(
        snapshot.sessions[0].project_key,
        snapshot.sessions[1].project_key
    );
    sources.synchronize(&controller);
    assert!(late.cancelled.load(Ordering::Acquire));
    sources.complete(late);
    assert!(!sources.entries.contains_key("first-checkout"));
    assert_eq!(snapshot.sessions[0].project_label, "project");
}

/// Launch finding R11-2: a Mjolnir sub-agent's project directory is its
/// parent's clone, which the parent's suspend removes, so resolving the
/// child's own directory failed and logged a WARN every 30 seconds. A child's
/// source is its parent's, as every other listing already reads it, and the
/// parent resolves from its durable source repository.
// Hard-won: 1c4b4ab1: Resolve a suspended child through its parent instead of probing its removed clone.
#[tokio::test]
async fn phone_projects_resolve_a_sub_agent_from_its_suspended_parent() {
    let root = tempfile::tempdir().unwrap();
    let project = root.path().join("project");
    std::fs::create_dir(&project).unwrap();
    for args in [
        vec!["init"],
        vec!["remote", "add", "origin", "git@github.com:BrokkAi/hel.git"],
    ] {
        let command = mj_controller::targets::CommandSpec::new(
            "git",
            ["-C".to_owned(), project.to_string_lossy().into_owned()]
                .into_iter()
                .chain(args.into_iter().map(str::to_owned)),
        );
        assert_eq!(ProcessExecutor.execute(&command).unwrap().status, 0);
    }
    // The parent is suspended, so its clone is gone.
    let clone = project.join(".mj/clones/parent");
    let mut controller = controller_with_profiles(&["codex"]);
    controller
        .config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let mut parent = phone_session("parent", 0);
    parent.state = SessionState::Stopped;
    parent.target_template_id = "local".into();
    parent.project_directory = Some(clone.clone());
    parent.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        source_project_directory: project.clone(),
        source_repository: project.clone(),
        worktree_root: clone.clone(),
        branch: "mj/parent".into(),
        target: mj_core::state::ManagedWorktreeTarget::Local,
        base_commit: None,
    }));
    let mut child = phone_session("child", 0);
    child.state = SessionState::Stopped;
    child.target_template_id = "local".into();
    child.project_directory = Some(clone);
    controller.state.subagents.insert(
        child.id.clone(),
        mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "Answer project codename".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: Default::default(),
            initial_prompt: "What is the project codename?".into(),
            request_key: "request".into(),
            created_at: child.created_at.clone(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: true,
            orchestrator: false,
        }
        .into(),
    );
    controller
        .state
        .environment_owners
        .insert(parent.id.clone(), parent.id.clone());
    controller
        .state
        .environment_owners
        .insert(child.id.clone(), parent.id.clone());
    controller.state.sessions.insert(parent.id.clone(), parent);
    controller.state.sessions.insert(child.id.clone(), child);

    let mut sources = PhoneProjectSources::default();
    sources.synchronize(&controller);
    assert_eq!(sources.jobs.len(), 1, "the child shares its parent's probe");
    tokio::time::timeout(Duration::from_secs(10), async {
        while let Some(result) = sources.jobs.join_next().await {
            sources.complete(result.unwrap());
        }
    })
    .await
    .unwrap();
    assert!(
        sources
            .entries
            .values()
            .all(|entry| entry.source.is_some() && entry.retry_at.is_none()),
        "nothing failed, so nothing is retried"
    );
    let snapshot = snapshot_with_project_sources(&controller, &sources);
    let child = snapshot
        .sessions
        .iter()
        .find(|session| session.id == "child")
        .unwrap();
    let parent = snapshot
        .sessions
        .iter()
        .find(|session| session.id == "parent")
        .unwrap();
    assert_eq!(child.project_label, "hel");
    assert_eq!(child.project_key, parent.project_key);
    sources.synchronize(&controller);
    assert!(sources.jobs.is_empty(), "the resolved source is reused");
}

/// R11-2: a source that cannot be resolved is retried every 30 seconds, and
/// each retry logged the same WARN again. The failure is reported once; a
/// retry that fails the same way is logged at debug level.
///
/// Other tests reach these log lines on their own threads, and tracing decides
/// once per process whether a line is wanted, so this runs alone in a child
/// process with its own subscriber.
// Hard-won: 1c4b4ab1: Repeated project-source failures must not emit the same warning every retry.
#[test]
fn phone_projects_warn_once_for_a_repeated_failure() {
    const CHILD: &str = "MJ_PHONE_PROJECT_LOG_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        mj_controller::controller::test_support::IsolatedTest::new(
            mj_controller::controller::test_support::test_name(
                module_path!(),
                "phone_projects_warn_once_for_a_repeated_failure",
            ),
        )
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(phone_projects_log_a_repeated_failure_once());
}

async fn phone_projects_log_a_repeated_failure_once() {
    let log = mj_controller::test_log::CapturedLog::default();
    let _log = tracing::subscriber::set_default(log.clone());
    let root = tempfile::tempdir().unwrap();
    let mut controller = controller_with_profiles(&["codex"]);
    controller
        .config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let mut record = phone_session("gone", 0);
    record.project_directory = Some(root.path().join("removed"));
    record.target_template_id = "local".into();
    controller
        .state
        .environment_owners
        .insert(record.id.clone(), record.id.clone());
    controller.state.sessions.insert(record.id.clone(), record);

    let mut sources = PhoneProjectSources::default();
    for _ in 0..3 {
        sources.synchronize(&controller);
        assert_eq!(sources.jobs.len(), 1);
        let resolved = tokio::time::timeout(Duration::from_secs(10), sources.jobs.join_next())
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        assert!(resolved.result.is_err());
        sources.complete(resolved);
        // Retry at once rather than after 30 seconds.
        sources.retry_now("gone");
    }
    let warnings = log
        .at_or_above(tracing::Level::WARN)
        .into_iter()
        .filter(|event| event.contains("could not resolve web project source"))
        .count();
    assert_eq!(warnings, 1, "{:?}", log.events());
    assert_eq!(
        log.events()
            .iter()
            .filter(|(level, event)| *level == tracing::Level::DEBUG
                && event.contains("could not resolve web project source"))
            .count(),
        2,
        "{:?}",
        log.events()
    );
}

#[test]
fn phone_file_only_prompt_carries_a_resource_link_and_history_label() {
    let file = mj_core::attachment::FileAttachmentRef::new(
        b"notes",
        "review notes.txt",
        "text/plain".into(),
    )
    .unwrap();
    let body = serde_json::json!({
        "action": "prompt",
        "session_id": "session-1",
        "text": "",
        "files": [file],
    });
    let ControllerAction::Prompt {
        text,
        images,
        files,
        ..
    } = serde_json::from_value(body).unwrap()
    else {
        panic!("expected a prompt");
    };
    let (prompt, history) = super::actions::prepare_phone_prompt(text, images, files).unwrap();
    assert_eq!(
        mj_core::attachment::file_references(&prompt).unwrap(),
        vec![file]
    );
    assert_eq!(history, "[file: review notes.txt]");
}

fn prompt_action() -> ControllerAction {
    ControllerAction::Prompt {
        command_id: None,
        session_id: "session-1".into(),
        text: "ship it".into(),
        files: Vec::new(),
        images: Vec::new(),
    }
}

fn new_action() -> ControllerAction {
    ControllerAction::New {
        oracle: None,
        oracle_choice: None,
        remember_launch_choices: true,
        remember_container_size: true,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        notifications_ignored: false,
        at: None,
        branch: None,
        base: None,
        no_later_history: false,
        subagents: None,
        create_managed_worktree: None,
        workspace_id: String::new(),
        profile_id: "codex".into(),
        bundle_id: "project".into(),
        target_id: "podman".into(),
        resource_allocation: None,
        title: Some("Phone launch".into()),
        project_directory: None,
        additional_mounts: Vec::new(),
        dirty_ack: Vec::new(),
    }
}

fn insert_session_fixture(controller: &mut Controller, record: SessionRecord, owner: Option<&str>) {
    let id = record.id.clone();
    controller
        .state
        .environment_owners
        .insert(id.clone(), owner.unwrap_or(&id).to_owned());
    controller.state.sessions.insert(id, record);
}

fn phone_session(id: &str, viewed_through_event_ordinal: u64) -> SessionRecord {
    SessionRecord {
        published_mirror_at_ms: None,
        lifecycle_generation_pinned: false,
        oracle_choice: None,
        oracle: true,
        notifications_ignored: false,
        project: None,
        target_runtime: None,
        machine_id: None,
        launch_base: None,
        launch_branch: None,
        checkout: None,
        publication: None,
        build_cache: None,
        container_workspace: None,
        subagents: None,
        create_managed_worktree: None,
        workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        archived: false,
        id: id.into(),
        title: "Phone launch".into(),
        harness_kind: mj_core::config::HarnessKind::Codex,
        last_profile: "codex".into(),
        staged_aws_profile: None,
        bundle_id: "project".into(),
        project_directory: None,
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "podman".into(),
        resource_allocation: None,
        additional_mounts: Vec::new(),
        state: SessionState::Provisioning,
        target: None,
        native_session_id: None,
        acp_session_title: None,
        session_title_override: Some("Phone launch".into()),
        created_at: "2026-08-14T00:00:00Z".into(),
        updated_at: "2026-08-14T00:00:00Z".into(),
        viewed_through_event_ordinal,
        draft_input: String::new(),
        last_error: None,
        dismissed_failure: None,
        failure_generation: 0,
        last_checkpoint_error: None,
        checkpoint: None,
    }
}

#[test]
fn read_receipt_only_persists_and_refreshes_when_the_cursor_advances() {
    let session_id = "0123456789abcdef0123456789abcdef";
    let mut state = State::default();
    state
        .sessions
        .insert(session_id.into(), phone_session(session_id, 5));

    // The viewer re-posts its cursor after every refresh; a repeat must
    // not reach the database and must not move the revision.
    assert_eq!(
        plan_read_receipt(&state, session_id, 5),
        ReadReceiptPlan::AlreadyRead
    );
    assert_eq!(
        plan_read_receipt(&state, session_id, 4),
        ReadReceiptPlan::AlreadyRead
    );
    assert_eq!(
        plan_read_receipt(&state, "missing", 9),
        ReadReceiptPlan::UnknownSession
    );
    assert_eq!(
        plan_read_receipt(&state, session_id, 9),
        ReadReceiptPlan::Persist
    );

    assert!(apply_read_receipt(&mut state, session_id, 9));
    assert_eq!(state.sessions[session_id].viewed_through_event_ordinal, 9);
    assert!(!apply_read_receipt(&mut state, session_id, 9));
    assert!(!apply_read_receipt(&mut state, session_id, 7));
    assert!(!apply_read_receipt(&mut state, "missing", 9));
    assert_eq!(
        plan_read_receipt(&state, session_id, 9),
        ReadReceiptPlan::AlreadyRead
    );
}

#[tokio::test]
async fn a_new_action_answers_once_its_provisional_session_is_published() {
    let mut replies = PendingActionReplies::default();
    let (reply, mut answer) = tokio::sync::oneshot::channel();

    replies.accept(7, &new_action(), reply);
    assert!(
        matches!(
            answer.try_recv(),
            Err(tokio::sync::oneshot::error::TryRecvError::Empty)
        ),
        "a new session has no id to report before it is published"
    );

    replies.resolve(7, ActionOutcome::accepted());
    assert_eq!(answer.await.unwrap(), ActionOutcome::accepted());
}

#[tokio::test]
async fn a_new_action_that_never_publishes_still_answers_its_phone() {
    let mut replies = PendingActionReplies::default();
    let (reply, answer) = tokio::sync::oneshot::channel();
    replies.accept(7, &new_action(), reply);

    // Registration failed before the session reached the loop, which is
    // the completion path rather than the publication path.
    let failed = ActionOutcome::Failed {
        reference: "1234-7".to_owned(),
    };
    replies.resolve(7, failed.clone());

    assert_eq!(answer.await.unwrap(), failed);
    // A second resolution is a no-op, so a completion after a publication
    // cannot overwrite the answer already sent.
    replies.resolve(7, ActionOutcome::accepted());
}

#[test]
fn force_close_is_admitted_like_close() {
    let mut active = std::collections::BTreeSet::from(["session-1".to_owned()]);
    let force_close = ControllerAction::Destroy {
        session_id: "session-1".into(),
    };
    // A session already busy with a stuck close is exactly when a force
    // close has to get through.
    assert_eq!(
        admit_phone_action(
            &force_close,
            &mut active,
            &BTreeMap::new(),
            &BTreeMap::new()
        ),
        Ok(Some("session-1".into()))
    );
    assert_eq!(
        controller_action_session_id(&force_close),
        Some("session-1".to_owned())
    );
}

// Hard-won: 6c53a7462: the shared action cap let unrelated provisioning block session controls.
#[test]
fn actions_on_other_sessions_do_not_block_admission_but_same_session_actions_do() {
    let mut active = std::collections::BTreeSet::new();
    let sessions = BTreeMap::new();
    let cancellations = BTreeMap::new();
    for index in 1..=8 {
        let session_id = format!("session-{index}");
        let action = ControllerAction::Prompt {
            session_id: session_id.clone(),
            text: "continue".into(),
            files: Vec::new(),
            images: Vec::new(),
            command_id: None,
        };
        assert_eq!(
            admit_phone_action(&action, &mut active, &sessions, &cancellations),
            Ok(Some(session_id))
        );
    }
    assert_eq!(
        admit_phone_action(&prompt_action(), &mut active, &sessions, &cancellations),
        Err(ActionOutcome::SessionBusy)
    );
    let close = ControllerAction::Suspend {
        interrupt: false,
        session_id: "session-1".into(),
        discard_untracked: mj_core::suspend_consent::UntrackedConsent::None,
        abort_operations: mj_core::suspend_consent::OperationConsent::None,
        without_checkpoint: false,
        confirm_no_checkpoint: false,
        history_only: false,
    };
    assert_eq!(
        admit_phone_action(&close, &mut active, &sessions, &cancellations),
        Ok(Some("session-1".into()))
    );
    assert_eq!(
        admit_phone_action(&prompt_action(), &mut active, &sessions, &cancellations),
        Err(ActionOutcome::SessionBusy)
    );
}

// Hard-won: f1947384e: overlapping Interrupt All requests could cancel a queued successor.
#[test]
fn interrupt_all_can_overlap_a_move_but_not_another_interrupt_all() {
    let session_id = "session-1".to_owned();
    let move_action = phone_move_action(&session_id);
    let interrupt = ControllerAction::InterruptAll {
        session_id: session_id.clone(),
    };
    let mut active = std::collections::BTreeSet::from([session_id.clone()]);
    let mut sessions = BTreeMap::from([(1, session_id.clone())]);
    let mut cancellations = BTreeMap::from([(1, PhoneActionControl::for_action(&move_action))]);
    assert_eq!(
        admit_phone_action(&interrupt, &mut active, &sessions, &cancellations),
        Ok(Some(session_id.clone()))
    );

    sessions.insert(2, session_id);
    cancellations.insert(2, PhoneActionControl::for_action(&interrupt));
    assert_eq!(
        admit_phone_action(&interrupt, &mut active, &sessions, &cancellations),
        Err(ActionOutcome::SessionBusy)
    );
    sessions.remove(&1);
    cancellations.remove(&1);
    assert_eq!(
        admit_phone_action(&interrupt, &mut active, &sessions, &cancellations),
        Err(ActionOutcome::SessionBusy)
    );
}

#[test]
fn quota_projection_preserves_reset_metadata_and_marks_only_overdue_readings_stale() {
    let controller = controller_with_profiles(&["codex"]);
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs();
    let quota_refreshed = |age: Duration| {
        let quotas = std::collections::BTreeMap::from([(
            "codex".to_owned(),
            ProfileQuota {
                account_identity_hash: None,

                paid_credits: None,
                monthly_price_usd: None,
                banked_resets: Some(1),
                profile_id: "codex".into(),
                harness: HarnessKind::Codex,
                windows: ["Week", "5H"]
                    .into_iter()
                    .map(|label| mj_controller::quota::QuotaWindow {
                        label: label.into(),
                        remaining_percent: Some(70),
                        duration_seconds: None,
                        model_scope: None,
                        used: None,
                        limit: None,
                        resets: Some("legacy time".into()),
                        resets_at_epoch_seconds: Some(now as i64 + 3600),
                    })
                    .collect(),
                extra: None,
                error: None,
                refreshed_at_epoch_seconds: now - age.as_secs(),
                rate_limited_until_epoch_seconds: Some(now + 600),
                next_check_at_epoch_seconds: Some(now + 600),
            },
        )]);
        let projected = viewer_snapshot(
            &controller,
            &[],
            &quotas,
            &PhoneSessionViews {
                native_agents: &Default::default(),
                conversations: &mj_core::snapshot_map::SnapshotMap::new(),
                sessions: &Default::default(),
                project_sources: &Default::default(),
                operations: &std::collections::BTreeMap::new(),
                move_recoveries: &std::collections::BTreeMap::new(),
                capacity: &[],
                launch_failures: &[],
                reviews: &std::collections::BTreeMap::new(),
            },
            1,
        )
        .profiles[0]
            .quota
            .as_ref()
            .expect("the profile carries its quota")
            .clone();
        assert_eq!(projected.rate_limited_until_epoch_seconds, Some(now + 600));
        assert_eq!(projected.windows[0].banked_resets, Some(1));
        assert_eq!(projected.windows[1].banked_resets, None);
        assert_eq!(
            projected.windows[0].reset_countdown_style,
            mj_client::quota::ResetCountdownStyle::Long
        );
        assert_eq!(
            projected.windows[1].reset_countdown_style,
            mj_client::quota::ResetCountdownStyle::FiveHour
        );
        assert_eq!(
            projected.windows[0].resets_at_epoch_seconds,
            Some(now as i64 + 3600)
        );
        let serialized = serde_json::to_value(&projected).unwrap();
        assert_eq!(
            serialized["windows"][1]["reset_countdown_style"],
            "five_hour"
        );
        assert!(serialized["windows"][1].get("banked_resets").is_none());
        projected.stale
    };

    // A reading taken one refresh interval ago is exactly what a healthy
    // refresher produces, so it must not be labelled stale.
    assert!(!quota_refreshed(QUOTA_REFRESH_INTERVAL));
    assert!(!quota_refreshed(QUOTA_STALE_AFTER));
    assert!(quota_refreshed(QUOTA_STALE_AFTER + Duration::from_secs(1)));
}

#[test]
fn failed_launch_notice_survives_session_rollback_and_history_is_bounded() {
    let controller = controller_with_profiles(&["codex"]);
    let mut browser = crate::daemon::browser::BrowserInputs::default();
    for index in 0..20 {
        browser.record_action(
            None,
            None,
            Some(crate::server::ViewerLaunchFailure {
                id: action_reference(index),
                workspace_id: format!("workspace-{index}"),
                session_id: Some(format!("session-{index}")),
                error: Some(format!("worker bootstrap failed for {index}")),
            }),
        );
    }
    let failures = &browser.launch_failures;
    let snapshot = viewer_snapshot(
        &controller,
        &[],
        &std::collections::BTreeMap::new(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &mj_core::snapshot_map::SnapshotMap::new(),
            sessions: &Default::default(),
            project_sources: &Default::default(),
            operations: &std::collections::BTreeMap::new(),
            move_recoveries: &std::collections::BTreeMap::new(),
            capacity: &[],
            launch_failures: failures,
            reviews: &std::collections::BTreeMap::new(),
        },
        1,
    );
    assert!(snapshot.sessions.is_empty());
    assert_eq!(failures.len(), 16);
    assert_eq!(failures[0].workspace_id, "workspace-4");
    assert_eq!(failures[15].workspace_id, "workspace-19");
    assert_ne!(failures[0].id, failures[1].id);
    assert_eq!(
        failures[15].session_id.as_deref(),
        Some("session-19"),
        "a wait on that session has to be able to recognize its own launch failure"
    );
    let json = serde_json::to_value(snapshot).unwrap();
    assert_eq!(json["launch_failures"][15]["workspace_id"], "workspace-19");
    assert_eq!(
        json["launch_failures"][15]["error"], "worker bootstrap failed for 19",
        "the recorded failure carries its reason so a client can show it"
    );
    assert_eq!(json["launch_failures"][15].as_object().unwrap().len(), 4);
}

// Hard-won: #1057: Callers need a correction for refusals without receiving private controller details.
#[test]
fn a_refused_action_reports_its_reason_and_any_other_failure_reports_a_reference() {
    let refused = PhoneActionFailure::of(
        &anyhow::Error::new(Refusal::precondition(
            "this instance has no workspace yet; create one before starting a session",
        ))
        .context("start a phone session"),
    );
    assert_eq!(
        refused.outcome("77-4"),
        ActionOutcome::Refused(Refusal::precondition(
            "this instance has no workspace yet; create one before starting a session"
        ))
    );

    let internal = PhoneActionFailure::of(
        &anyhow::anyhow!("ssh host build-07 refused the connection")
            .context("provision the target"),
    );
    assert_eq!(
        internal.outcome("77-4"),
        ActionOutcome::Failed {
            reference: "77-4".to_owned()
        },
        "an unmarked failure must not put its own text on the wire"
    );
    assert!(
        internal.detail.contains("build-07"),
        "the daemon log still gets the whole chain: {}",
        internal.detail
    );
}

// Hard-won: ce490a90: A prior action failure must not make all later waits report the session as errored.
#[test]
fn a_later_successful_action_clears_a_session_s_recorded_failure() {
    let mut browser = crate::daemon::browser::BrowserInputs::default();
    browser.record_action(Some("session-1"), Some("relay hiccup"), None);
    assert_eq!(
        browser.action_errors.get("session-1").map(String::as_str),
        Some("relay hiccup")
    );

    browser.record_action(Some("session-2"), None, None);
    browser.record_action(Some("session-1"), None, None);
    assert!(
        browser.action_errors.is_empty(),
        "the overlay has no other expiry, so a stale error would badge the session forever"
    );

    // A completion with no session cannot clear or record anything.
    browser.record_action(None, Some("orphaned"), None);
    assert!(browser.action_errors.is_empty());
}

#[test]
fn phone_cancel_targets_the_matching_background_action() {
    let first = PhoneActionControl {
        cancelled: Arc::new(AtomicBool::new(false)),
        lifecycle: None,
        kind: None,
    };
    let second = PhoneActionControl {
        cancelled: Arc::new(AtomicBool::new(false)),
        lifecycle: None,
        kind: None,
    };
    let action_sessions =
        std::collections::BTreeMap::from([(1, "session-1".into()), (2, "session-2".into())]);
    let cancellations = std::collections::BTreeMap::from([(1, first.clone()), (2, second.clone())]);

    assert!(request_phone_action_cancellation(
        "session-2",
        &action_sessions,
        &cancellations,
    ));
    assert!(!first.cancelled.load(Ordering::Acquire));
    assert!(second.cancelled.load(Ordering::Acquire));
    assert!(!request_phone_action_cancellation(
        "missing",
        &action_sessions,
        &cancellations,
    ));
}

#[test]
fn phone_new_cancel_and_running_commit_have_one_atomic_winner() {
    for _ in 0..100 {
        let create = LifecycleControl::default();
        let control = PhoneActionControl {
            cancelled: create.cancelled.clone(),
            lifecycle: Some(create),
            kind: None,
        };
        let cancelling = control.clone();
        let committing = control.clone();
        let (cancelled, committed) = std::thread::scope(|scope| {
            let cancel =
                scope.spawn(move || cancelling.request_cancel("concurrent test cancellation"));
            let commit = scope.spawn(move || committing.grant_new_commit());
            (cancel.join().unwrap(), commit.join().unwrap())
        });

        assert_ne!(cancelled, committed);
        assert_eq!(control.cancelled.load(Ordering::Acquire), cancelled);
        assert!(!control.request_cancel("test cancellation"));
        assert!(!control.grant_new_commit());
    }
}

fn materialized_at(ordinal: u64) -> MaterializedSession {
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = ordinal;
    materialized.applied_event_digest = format!("digest-{ordinal}");
    materialized
}

// Hard-won: 44ee87bd8: the first browser capture never projected tails already present.
#[tokio::test]
async fn first_browser_capture_projects_existing_transcript_tails() {
    let previous = mj_core::snapshot_map::SnapshotMap::<String, MaterializedSession>::new();
    let mut capture = mj_core::snapshot_map::SnapshotMap::new();
    capture.insert("session-1".into(), materialized_at(1));
    let first_capture_changes = previous
        .changes(&capture)
        .filter_map(|(id, tail)| tail.map(|tail| (id.clone(), tail.clone())))
        .collect::<Vec<_>>();
    assert_eq!(first_capture_changes.len(), 1);

    let (results, mut completed) = tokio::sync::mpsc::channel(1);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let mut dispatcher = ConversationProjectionDispatcher::new(results, shutdown);
    for (_, tail) in first_capture_changes {
        dispatcher.enqueue(tail);
    }
    let projected = tokio::time::timeout(Duration::from_secs(1), completed.recv())
        .await
        .expect("initial tail was not projected without a later capture")
        .expect("projection result channel closed");
    assert_eq!(projected.key.ordinal, 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 1)]
async fn browser_projection_enqueue_does_not_wait_for_a_blocking_permit() {
    let (results, mut completed) = tokio::sync::mpsc::channel(1);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let mut dispatcher = ConversationProjectionDispatcher::with_permits(results, shutdown, 0);

    dispatcher.enqueue(materialized_at(1));
    let (progress, progress_done) = tokio::sync::oneshot::channel();
    mj_core::runtime::spawn(async move {
        progress.send(()).expect("control task is still alive");
    });

    tokio::time::timeout(Duration::from_millis(100), progress_done)
        .await
        .expect("control progress was starved by transcript projection")
        .expect("progress task did not report");
    assert!(completed.try_recv().is_err());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 1)]
async fn browser_projection_keeps_only_the_newest_pending_snapshot() {
    let (results, mut completed) = tokio::sync::mpsc::channel(4);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let mut dispatcher = ConversationProjectionDispatcher::with_permits(results, shutdown, 0);

    dispatcher.enqueue(materialized_at(1));
    dispatcher.enqueue(materialized_at(3));
    dispatcher.enqueue(materialized_at(2));
    assert_eq!(dispatcher.pending["session-1"].key.ordinal, 3);

    dispatcher.permits.add_permits(1);
    let first = tokio::time::timeout(Duration::from_secs(1), completed.recv())
        .await
        .expect("first projection did not complete")
        .expect("projection result channel closed");
    assert_eq!(first.key.ordinal, 1);
    assert!(dispatcher.finish(first, true).is_some());

    let second = tokio::time::timeout(Duration::from_secs(1), completed.recv())
        .await
        .expect("coalesced projection did not complete")
        .expect("projection result channel closed");
    assert_eq!(second.key.ordinal, 3);
    assert!(dispatcher.finish(second, true).is_some());
    assert!(dispatcher.pending.is_empty());
    assert!(dispatcher.in_flight.is_empty());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 1)]
async fn forgotten_projection_cannot_repopulate_after_a_same_cursor_resume() {
    let (results, mut completed) = tokio::sync::mpsc::channel(4);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let mut dispatcher = ConversationProjectionDispatcher::with_permits(results, shutdown, 0);
    let snapshot = materialized_at(7);

    dispatcher.enqueue(snapshot.clone());
    dispatcher.forget("session-1");
    dispatcher.enqueue(snapshot);
    dispatcher.permits.add_permits(1);

    let old = tokio::time::timeout(Duration::from_secs(1), completed.recv())
        .await
        .expect("old projection did not complete")
        .expect("projection result channel closed");
    assert!(dispatcher.finish(old, true).is_none());

    let current = tokio::time::timeout(Duration::from_secs(1), completed.recv())
        .await
        .expect("resumed projection did not complete")
        .expect("projection result channel closed");
    assert!(dispatcher.finish(current, true).is_some());
    assert!(dispatcher.in_flight.is_empty());
}

#[test]
fn correlated_prompt_reply_waits_for_relay_submission_without_delaying_legacy_admission() {
    let mut replies = PendingActionReplies::default();
    let mut action = prompt_action();
    let ControllerAction::Prompt { command_id, .. } = &mut action else {
        unreachable!()
    };
    *command_id = Some("web-prompt-example".into());
    let (tx, mut rx) = tokio::sync::oneshot::channel();
    replies.accept(7, &action, tx);
    assert!(matches!(
        rx.try_recv(),
        Err(tokio::sync::oneshot::error::TryRecvError::Empty)
    ));
    let message = "The session queue is full. Wait for queued prompts to run or remove queued input, then try again.";
    let rejected = anyhow::Error::msg(message)
        .context(mj_controller::session_manager::SubmitRefusalCode(
            mj_core::relay::RelayErrorCode::InvalidState,
        ))
        .context(mj_client::session::Refused);
    let refused = prompt_submission_error(rejected);
    let failure = PhoneActionFailure::of(&refused);
    replies.resolve(7, failure.outcome("queue-full-test"));
    assert_eq!(
        rx.try_recv().unwrap(),
        ActionOutcome::Refused(Refusal::precondition(message))
    );

    let (tx, mut rx) = tokio::sync::oneshot::channel();
    replies.accept(8, &prompt_action(), tx);
    assert_eq!(rx.try_recv().unwrap(), ActionOutcome::accepted());
}

/// A stopped history retains its old workspace id after deletion. Only the
/// daemon's published workspace list determines browser tabs.
#[test]
fn historical_sessions_do_not_restore_missing_workspace_tabs() {
    let mut controller = controller_with_profiles(&["codex"]);
    let mut listed = phone_session("in-listed", 0);
    listed.workspace_id = "workspace-1".into();
    insert_session_fixture(&mut controller, listed, None);
    let unlisted = phone_session("in-default", 0);
    insert_session_fixture(&mut controller, unlisted, None);
    let workspaces = [mj_core::workspace::WorkspaceRecord {
        id: "workspace-1".into(),
        name: "Mjolnir".into(),
        created_at: String::new(),
        last_opened_at: String::new(),
        session_count: 1,
    }];
    let snapshot = viewer_snapshot(
        &controller,
        &workspaces,
        &std::collections::BTreeMap::new(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &mj_core::snapshot_map::SnapshotMap::new(),
            sessions: &Default::default(),
            project_sources: &Default::default(),
            operations: &std::collections::BTreeMap::new(),
            move_recoveries: &std::collections::BTreeMap::new(),
            capacity: &[],
            launch_failures: &[],
            reviews: &std::collections::BTreeMap::new(),
        },
        1,
    );
    let listed: Vec<(&str, &str)> = snapshot
        .workspaces
        .iter()
        .map(|workspace| (workspace.id.as_str(), workspace.name.as_str()))
        .collect();
    assert_eq!(
        listed,
        [("workspace-1", "Mjolnir")],
        "only published workspaces become tabs"
    );
    assert_eq!(snapshot.sessions.len(), 2, "history remains discoverable");
}

#[tokio::test]
async fn a_missing_historical_checkout_is_not_probed_on_every_retry_tick() {
    let root = tempfile::tempdir().unwrap();
    let mut controller = controller_with_profiles(&["codex"]);
    controller
        .config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let mut session = phone_session("history", 0);
    session.state = SessionState::Stopped;
    session.target_template_id = "local".into();
    session.project_directory = Some(root.path().join("gone"));
    insert_session_fixture(&mut controller, session, None);
    let mut sources = PhoneProjectSources::default();
    sources.synchronize(&controller);
    let result = sources.jobs.join_next().await.unwrap().unwrap();
    assert!(result.result.is_err());
    sources.complete(result);
    assert!(sources.entries["history"].retry_at.is_none());
    for _ in 0..10 {
        sources.synchronize(&controller);
    }
    assert!(sources.jobs.is_empty());
    controller.state.sessions.get_mut("history").unwrap().state = SessionState::Running;
    sources.synchronize(&controller);
    assert_eq!(
        sources.jobs.len(),
        1,
        "resuming makes source discovery relevant again"
    );
    let result = sources.jobs.join_next().await.unwrap().unwrap();
    sources.complete(result);
}

/// RVC-3: a reviewing harness's form was on screen in the terminal while
/// `mj elicitations --session <parent>` answered `[]`. The session's question
/// list now includes it, under an id that routes the answer back to the role
/// that asked; the API accepts an answer only for an id on this list.
// Hard-won: 8ab93dd3: A reviewer form must appear in session elicitations and reach the waiting reviewer.
#[test]
fn a_reviewers_question_is_one_of_the_sessions_questions() {
    use crate::review_host::RuntimeReviewView;
    use mj_core::review::driver::TurnReviewPhase;

    let mut controller = controller_with_profiles(&["codex"]);
    let mut record = phone_session("parent", 0);
    record.state = SessionState::Running;
    insert_session_fixture(&mut controller, record, None);
    let question = mj_core::elicitation::ElicitationRequest {
        id: "fable-decline-1".into(),
        message: "claude-fable-5-1 declined this request (cyber). Retry with claude-opus-4-8?"
            .into(),
        title: None,
        description: None,
        fields: Vec::new(),
        tool_permission: None,
    };
    let reviews = BTreeMap::from([(
        "parent".to_owned(),
        vec![RuntimeReviewView {
            review_id: String::new(),
            roots: Vec::new(),
            child_session_id: None,
            session_id: "parent".into(),
            questions: vec![mj_client::review::ReviewerQuestion {
                role: "reviewer".into(),
                request: question.clone(),
            }],
            phase: TurnReviewPhase::Running { roles: Vec::new() },
            roles: Vec::new(),
            status: "the reviewer is reading the change…".into(),
            verdict: None,
        }],
    )]);
    let sources = PhoneProjectSources::default();
    let snapshot = viewer_snapshot(
        &controller,
        &[],
        &Default::default(),
        &PhoneSessionViews {
            native_agents: &Default::default(),
            conversations: &Default::default(),
            sessions: &Default::default(),
            project_sources: &sources.resolved(&controller),
            operations: &Default::default(),
            move_recoveries: &Default::default(),
            capacity: &[],
            launch_failures: &[],
            reviews: &reviews,
        },
        1,
    );
    let listed = &snapshot.sessions.0["parent"].pending_elicitations;
    assert_eq!(listed.len(), 1, "{listed:?}");
    assert_eq!(listed[0].message, question.message);
    assert_eq!(
        mj_client::review::parse_reviewer_question_id(&listed[0].id),
        Some(("reviewer", "fable-decline-1")),
        "the listed id says which reviewing role to answer"
    );
}

fn fixture_runtime_sessions(
    operational: &BTreeMap<
        String,
        mj_core::snapshot_map::SharedSnapshot<mj_core::relay::RelayOperationalState>,
    >,
    materialized: &BTreeMap<String, mj_client::daemon::RuntimeMaterializedSession>,
) -> mj_core::snapshot_map::SnapshotMap<String, mj_client::daemon::RuntimeSessionView> {
    let mut views = mj_core::snapshot_map::SnapshotMap::new();
    for id in operational.keys().chain(materialized.keys()) {
        let mut view =
            mj_client::daemon::RuntimeSessionView::from_managed(id.clone(), Default::default());
        view.operational = operational.get(id).cloned();
        view.connected = view.operational.is_some();
        view.materialized = materialized.get(id).cloned().map(Into::into);
        views.insert(id.clone(), view);
    }
    views
}

fn publish_fixture(
    publisher: &mut publication::ViewerPublication,
    controller: &Controller,
    runtime: &mj_client::runtime_feed::RuntimeProjection,
) -> ViewerSnapshot {
    let mut capture = runtime.clone();
    capture.metadata.config = controller.config.clone().into();
    crate::daemon::verdicts::project(&mut capture, &Default::default(), None, None);
    let runtime = &capture;
    let mut native_agents = BTreeMap::new();
    let mut move_recoveries = BTreeMap::new();
    publisher.observe_runtime(runtime, &mut native_agents, &mut move_recoveries);
    publisher.snapshot(
        controller,
        &runtime.metadata.workspaces,
        &Default::default(),
        &PhoneSessionViews {
            native_agents: &native_agents,
            conversations: &Default::default(),
            sessions: &runtime.sessions,
            project_sources: &Default::default(),
            operations: &Default::default(),
            move_recoveries: &move_recoveries,
            capacity: &[],
            launch_failures: &[],
            reviews: &Default::default(),
        },
        runtime.revision,
    )
}

#[test]
fn child_worker_turn_and_attention_publish_together_and_update_the_parent() {
    use mj_core::attention::SessionAttention;
    let mut controller = controller_with_profiles(&["codex"]);
    for id in ["parent", "child"] {
        let mut record = phone_session(id, 0);
        record.state = SessionState::Running;
        insert_session_fixture(&mut controller, record, Some("parent"));
    }
    controller.state.subagents.insert(
        "child".into(),
        mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: "child".into(),
            parent_session_id: "parent".into(),
            task_name: "piece".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            initial_prompt: String::new(),
            request_key: "request".into(),
            created_at: "now".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        }
        .into(),
    );
    let mut runtime = mj_client::runtime_feed::RuntimeProjection {
        records: controller.state.sessions.clone(),
        subagents: controller.state.subagents.clone(),
        ..Default::default()
    };
    let mut live = mj_core::relay::RelaySnapshot::new("child".into()).operational_state();
    let mut publisher = publication::ViewerPublication::default();
    for (revision, working) in [(1, false), (2, true), (3, false)] {
        live.harness_turn = working.then_some(mj_core::relay::HarnessTurn { started_at_ms: 10 });
        live.latest_ordinal = revision;
        let mut view =
            mj_client::daemon::RuntimeSessionView::from_managed("child".into(), Default::default());
        view.operational = Some(live.clone().into());
        view.attention = if working {
            SessionAttention::Working
        } else {
            SessionAttention::Important
        };
        runtime
            .metadata
            .session_attention
            .insert("child".into(), view.attention);
        runtime.sessions.insert("child".into(), view.clone());
        runtime.revision = revision;
        let snapshot = publish_fixture(&mut publisher, &controller, &runtime);
        let child = &snapshot.sessions.0["child"];
        assert_eq!(child.latest_event_ordinal, revision);
        assert_eq!(child.attention, view.attention);
        assert_eq!(
            snapshot.sessions.0["parent"].capabilities.interrupt_all,
            working
        );
    }
}

#[test]
fn metadata_only_workspace_and_storage_changes_refresh_existing_rows() {
    use mj_core::targets::storage::{LOCAL_STORAGE_HOST, TargetStorageView};
    let mut controller = controller_with_profiles(&["codex"]);
    for id in ["one", "two"] {
        let mut record = phone_session(id, 0);
        record.state = SessionState::Running;
        record.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: PathBuf::from("/worker").join(id),
        }));
        insert_session_fixture(&mut controller, record, None);
    }
    let mut runtime = mj_client::runtime_feed::RuntimeProjection {
        records: controller.state.sessions.clone(),
        ..Default::default()
    };
    let workspace = |id: &str| WorkspaceRecord {
        id: id.into(),
        name: id.into(),
        created_at: "now".into(),
        last_opened_at: "now".into(),
        session_count: 0,
    };
    let mut publisher = publication::ViewerPublication::default();
    runtime.metadata.workspaces.push(workspace("first"));
    let before = publish_fixture(&mut publisher, &controller, &runtime);
    assert!(
        before
            .sessions
            .0
            .values()
            .all(|row| !row.capabilities.change_workspace && row.storage_problem.is_none())
    );

    runtime.revision += 1;
    runtime.metadata.workspaces.push(workspace("second"));
    let added = publish_fixture(&mut publisher, &controller, &runtime);
    assert!(
        added
            .sessions
            .0
            .values()
            .all(|row| row.capabilities.change_workspace && row.storage_problem.is_none())
    );

    runtime.revision += 1;
    runtime.metadata.storage = vec![TargetStorageView {
        host: LOCAL_STORAGE_HOST.into(),
        home: None,
        filesystems: Vec::new(),
        sampled_at_epoch_seconds: None,
        unattributed_no_space: Some("fixture exhausted storage".into()),
    }]
    .into();
    let full = publish_fixture(&mut publisher, &controller, &runtime);
    assert!(full.sessions.0.values().all(|row| {
        row.capabilities.change_workspace
            && row
                .storage_problem
                .as_deref()
                .is_some_and(|issue| issue.contains("fixture exhausted storage"))
    }));

    crate::server::take_viewer_row_visits();
    let mut refreshed_storage = runtime.metadata.storage[0].clone();
    refreshed_storage.sampled_at_epoch_seconds = Some(30);
    runtime.metadata.storage = vec![refreshed_storage].into();
    runtime.revision += 1;
    let refreshed = publish_fixture(&mut publisher, &controller, &runtime);
    assert_eq!(crate::server::take_viewer_row_visits(), 0);
    assert_eq!(full.sessions, refreshed.sessions);

    runtime.metadata.storage = vec![
        runtime.metadata.storage[0].clone(),
        TargetStorageView {
            host: "other-host".into(),
            home: None,
            filesystems: Vec::new(),
            sampled_at_epoch_seconds: Some(30),
            unattributed_no_space: Some("other host is full".into()),
        },
    ]
    .into();
    runtime.revision += 1;
    let unrelated = publish_fixture(&mut publisher, &controller, &runtime);
    assert_eq!(crate::server::take_viewer_row_visits(), 0);
    assert_eq!(full.sessions, unrelated.sessions);

    runtime.revision += 1;
    runtime.metadata.storage = Default::default();
    let freed = publish_fixture(&mut publisher, &controller, &runtime);
    assert!(
        freed
            .sessions
            .0
            .values()
            .all(|row| row.storage_problem.is_none())
    );
    assert!(
        full.sessions
            .0
            .values()
            .all(|row| row.storage_problem.is_some())
    );
}

#[test]
fn session_verdicts_reconcile_lifecycle_move_and_workspace_offers() {
    use mj_client::runtime_feed::{RuntimeProjection, SessionOffer};
    let mut controller = controller_with_profiles(&["codex"]);
    let mut checkpoint = phone_session("checkpoint", 0);
    checkpoint.state = SessionState::Checkpointing;
    let mut failed = phone_session("failed", 0);
    failed.state = SessionState::Destroying;
    failed.last_error = Some("destroy failed".into());
    let mut moving = phone_session("moving", 0);
    moving.state = SessionState::Running;
    let mut failed_launch = phone_session("retry-launch", 0);
    failed_launch.state = SessionState::StartupCleanup;
    failed_launch.last_error = Some("launch cleanup failed".into());
    for record in [checkpoint, failed, moving, failed_launch] {
        insert_session_fixture(&mut controller, record, None);
    }
    let mut held = move_recovery_fixture();
    held.selection.session_id = "moving".into();
    held.phase = mj_core::state::MovePhase::Failed;
    held.queue_admission_started = true;
    let mut runtime = RuntimeProjection {
        records: controller.state.sessions.clone(),
        moves: [("moving".to_owned(), held)].into_iter().collect(),
        ..Default::default()
    };
    let mut live = mj_core::relay::RelaySnapshot::new("moving".into()).operational_state();
    live.harness_turn = Some(mj_core::relay::HarnessTurn { started_at_ms: 10 });
    let mut view =
        mj_client::daemon::RuntimeSessionView::from_managed("moving".into(), Default::default());
    view.operational = Some(live.into());
    runtime.sessions.insert("moving".into(), view);
    runtime.metadata.workspaces = ["default", "other"]
        .into_iter()
        .map(|id| mj_core::workspace::WorkspaceRecord {
            id: id.into(),
            name: id.into(),
            created_at: String::new(),
            last_opened_at: String::new(),
            session_count: 0,
        })
        .collect();
    runtime
        .metadata
        .failed_launch_retries
        .insert("retry-launch".into());
    let snapshot = publish_fixture(&mut Default::default(), &controller, &runtime);
    assert!(snapshot.sessions.0["retry-launch"].verdict.resume.offered());
    let failed = &snapshot.sessions.0["failed"];
    assert!(failed.verdict.live_dashboard);
    assert!(failed.verdict.transition.is_none());
    assert!(failed.verdict.transition_failure.is_some());
    assert!(failed.verdict.stop.offered());
    assert!(failed.capabilities.suspend);
    assert!(!failed.transitioning);
    let moving = &snapshot.sessions.0["moving"];
    assert_eq!(moving.verdict.move_session, SessionOffer::MoveQueueHeld);
    assert!(moving.verdict.active_work);
    assert!(!moving.capabilities.interrupt_turn);
    assert!(!moving.capabilities.interrupt_all);
    assert!(!moving.capabilities.move_session);
    assert!(!moving.capabilities.change_workspace);
    let checkpoint = &snapshot.sessions.0["checkpoint"];
    assert!(checkpoint.verdict.transition.is_none());
    assert!(checkpoint.verdict.change_workspace.offered());
    assert!(checkpoint.capabilities.change_workspace);
    assert_eq!(checkpoint.verdict.stop, SessionOffer::OperationInProgress);
    assert!(!checkpoint.capabilities.suspend);
    assert!(!checkpoint.capabilities.restart);
    assert!(!checkpoint.capabilities.move_session);
}

use crate::daemon::tests::{
    isolated_test_store, runtime_test_session, seed_legacy_detached_draft, start_test_http_api,
    test_runtime_state_loading_the_store,
};

#[tokio::test]
async fn workspace_draft_http_lists_previews_recovers_and_discards() {
    const NAME: &str = "workspace_draft_http_lists_previews_recovers_and_discards";
    let Some(_writer) = isolated_test_store(module_path!(), NAME) else {
        return;
    };
    let workspace = mj_controller::database::create_workspace("Draft HTTP").unwrap();
    let mut session = runtime_test_session("draft-session", &workspace.id, SessionState::Stopped);
    session.draft_input = "inherited seed".into();
    mj_controller::database::save_session(&session).unwrap();
    let text = format!(
        r#"mjolnir-chat-draft-v1:{{"text":"some\n   readable {}"}}"#,
        "界".repeat(210)
    );
    mj_controller::database::save_terminal_draft(
        &session.id,
        "other terminal",
        std::process::id(),
        7,
        mj_core::storage::DetachedSessionDraft {
            text: text.clone(),
            ..Default::default()
        },
    )
    .unwrap();
    let state = test_runtime_state_loading_the_store();
    let (client, shutdown, server) = start_test_http_api(state).await;
    let groups = client.list_workspace_drafts().await.unwrap();
    let draft = &groups[0].drafts[0];
    assert_eq!(draft.session_title.as_deref(), Some(session.listed_title()));
    assert!(draft.preview.starts_with("some readable 界"));
    assert_eq!(draft.preview.chars().count(), 201);
    assert!(draft.preview.ends_with('…'));

    let recovered = client.recover_draft(draft.id.clone()).await.unwrap();
    assert_eq!(
        recovered,
        mj_client::http::RecoveredDraft {
            session_id: session.id.clone(),
            text: text.clone(),
            revision: Some(7)
        }
    );
    assert_eq!(
        client.recover_draft(draft.id.clone()).await.unwrap(),
        recovered
    );
    assert_eq!(
        mj_controller::database::load_state().unwrap().sessions[&session.id].draft_input,
        "inherited seed",
    );

    client
        .persist_terminal_draft(
            "receiving terminal".into(),
            session.id.clone(),
            std::process::id(),
            1,
            mj_core::storage::DetachedSessionDraft {
                text: text.clone(),
                retired_drafts: vec![mj_core::storage::RetiredDetachedDraft {
                    draft_id: draft.id.clone(),
                    revision: Some(6),
                }],
                ..Default::default()
            },
        )
        .await
        .unwrap();
    assert_eq!(
        client.recover_draft(draft.id.clone()).await.unwrap(),
        recovered
    );
    client
        .persist_terminal_draft(
            "receiving terminal".into(),
            session.id.clone(),
            std::process::id(),
            2,
            mj_core::storage::DetachedSessionDraft {
                text,
                retired_drafts: vec![mj_core::storage::RetiredDetachedDraft {
                    draft_id: draft.id.clone(),
                    revision: recovered.revision,
                }],
                ..Default::default()
            },
        )
        .await
        .unwrap();
    let error = client.recover_draft(draft.id.clone()).await.unwrap_err();
    assert_eq!(
        error
            .downcast_ref::<mj_client::http::HttpApiError>()
            .unwrap()
            .status()
            .as_u16(),
        404
    );
    assert_eq!(
        client
            .persist_read_receipt(
                "receiving terminal".into(),
                workspace.id.clone(),
                session.id.clone(),
                0
            )
            .await
            .unwrap(),
        0
    );
    let transferred = client.list_workspace_drafts().await.unwrap();
    assert_eq!(transferred[0].drafts.len(), 1);
    assert_eq!(transferred[0].drafts[0].source, "receiving terminal");
    assert_eq!(transferred[0].drafts[0].preview, draft.preview);
    assert_eq!(
        client
            .discard_drafts(
                workspace.id.clone(),
                Some(transferred[0].drafts[0].id.clone())
            )
            .await
            .unwrap(),
        1
    );

    for text in ["single discard", "bulk 1", "bulk 2"] {
        seed_legacy_detached_draft(&workspace.id, None, "legacy", None, text).unwrap();
    }
    let drafts = mj_controller::database::list_detached_drafts(&workspace.id).unwrap();
    let id = drafts
        .iter()
        .find(|draft| draft.text == "single discard")
        .unwrap()
        .id
        .clone();
    for (draft_id, expected) in [(Some(id), 1), (None, 2)] {
        assert_eq!(
            client
                .discard_drafts(workspace.id.clone(), draft_id)
                .await
                .unwrap(),
            expected
        );
    }
    assert!(
        mj_controller::database::list_detached_drafts(&workspace.id)
            .unwrap()
            .is_empty()
    );
    shutdown.cancel();
    server.await.unwrap().unwrap();
}

#[tokio::test]
async fn project_and_workspace_http_clients_use_the_daemons_state() {
    const CHILD: &str = "MJ_TEST_PROJECT_WORKSPACE_HTTP_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        let global_git = root.path().join("gitconfig");
        std::fs::write(&global_git, "").unwrap();
        mj_controller::controller::test_support::IsolatedTest::new(
            mj_controller::controller::test_support::test_name(
                module_path!(),
                "project_and_workspace_http_clients_use_the_daemons_state",
            ),
        )
        .env(CHILD, "1")
        .env("GIT_CONFIG_GLOBAL", global_git)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let root = tempfile::tempdir().unwrap();
    let project = root.path().join("project");
    std::fs::create_dir(&project).unwrap();
    let config_dir = mj_core::config::ConfigLayout::current()
        .root()
        .to_path_buf();
    std::fs::create_dir_all(&config_dir).unwrap();
    let mut config = bare_preflight_config();
    config.profiles.insert(
        "agent".into(),
        HarnessProfile::new(HarnessKind::Codex, root.path().join("profile")),
    );
    config.save().unwrap();
    let state = test_runtime_state_loading_the_store();
    let (http, stop, server) = start_test_http_api(state).await;
    let workspace = http.create_workspace("Before".into()).await.unwrap();
    http.rename_workspace(workspace.id.clone(), "After".into())
        .await
        .unwrap();
    http.touch_workspace(workspace.id.clone()).await.unwrap();
    let workspaces = http.list_workspaces().await.unwrap();
    assert_eq!(workspaces[0].name, "After");
    assert!(workspaces[0].last_opened_at >= workspace.last_opened_at);

    let completions = http
        .complete_path(
            mj_core::path_completion::CompletionHost::Target("raw".into()),
            root.path().join("pro").display().to_string(),
            mj_core::path_completion::CompletionKind::Directories,
        )
        .await
        .unwrap();
    assert!(
        completions
            .candidates
            .iter()
            .any(|candidate| candidate.ends_with("project/"))
    );
    let preflight = http
        .preflight_new_session(&mj_client::daemon::NewSessionPreflightRequest {
            profile_id: "agent".into(),
            workspace_id: workspace.id.clone(),
            bundle_id: String::new(),
            target_id: "raw".into(),
            project_directory: Some(project.clone()),
            additional_mounts: Vec::new(),
            remote_repairs: Vec::new(),
        })
        .await
        .unwrap();
    assert_eq!(preflight.project_directory, Some(project.clone()));
    let discovered = http
        .discover_projects(
            &mj_core::project_picker::ProjectDiscoveryRequest::Directory {
                path: root.path().display().to_string(),
                filter: "project".into(),
            },
        )
        .await
        .unwrap();
    assert!(
        discovered
            .entries
            .iter()
            .any(|entry| entry.name == "project")
    );
    assert!(
        http.project_catalog(false, false)
            .await
            .unwrap()
            .projects
            .is_empty()
    );
    http.project_catalog(true, true).await.unwrap();
    let identity = http
        .set_git_identity("HTTP Test".into(), "http@example.com".into())
        .await
        .unwrap();
    assert_eq!(identity.name.as_deref(), Some("HTTP Test"));
    assert_eq!(http.git_identity().await.unwrap().email, identity.email);
    for args in [
        &["init", "-q"][..],
        &["commit", "-q", "--allow-empty", "-m", "initial"][..],
    ] {
        let output = mj_core::subprocess::run_with_input(
            std::process::Command::new("git")
                .current_dir(&project)
                .args(args),
            b"",
        )
        .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }
    let created = http
        .create_project(vec![project.display().to_string()])
        .await
        .unwrap();
    assert_eq!(created.project.bundle.repositories.len(), 1);
    http.remove_project(created.bundle_id).await.unwrap();
    let selection = serde_json::from_value(serde_json::json!({"session_id":"missing"})).unwrap();
    let refusal = http.prepare_move_session(selection).await.unwrap_err();
    assert_eq!(
        refusal
            .downcast_ref::<mj_client::http::HttpApiError>()
            .unwrap()
            .status()
            .as_u16(),
        409
    );
    assert_eq!(
        http.cancel_workspace_close(workspace.id.clone())
            .await
            .unwrap_err()
            .downcast_ref::<mj_client::http::HttpApiError>()
            .unwrap()
            .status()
            .as_u16(),
        409,
    );
    http.close_workspace(workspace.id).await.unwrap();
    assert!(http.list_workspaces().await.unwrap().is_empty());
    stop.cancel();
    server.await.unwrap().unwrap();
}

#[test]
#[cfg(unix)]
fn phone_resume_preview_uses_the_selected_mirror_after_checkout_disappears() {
    use mj_controller::controller::test_support::{
        IsolatedTest, checkout_with_network_remote, local_bundle, mirror_git_parts, raw_session_on,
        resume_compatibility_config, test_git, test_name,
    };
    use sha2::{Digest, Sha256};
    const CHILD: &str = "MJ_TEST_PHONE_RAW_MIRROR_PREVIEW";
    if std::env::var_os(CHILD).is_none() {
        let dir = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "phone_resume_preview_uses_the_selected_mirror_after_checkout_disappears",
        ))
        .env(CHILD, "1")
        .isolated_store(dir.path())
        .run();
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let (checkout, remote_parent, _) = checkout_with_network_remote();
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    drop(listener);
    struct GitDaemon(std::process::Child);
    impl Drop for GitDaemon {
        fn drop(&mut self) {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }
    let _daemon = GitDaemon(
        std::process::Command::new("git")
            .args([
                "daemon",
                "--reuseaddr",
                "--export-all",
                "--listen=127.0.0.1",
                &format!("--port={port}"),
                &format!("--base-path={}", remote_parent.path().display()),
            ])
            .spawn()
            .unwrap(),
    );
    for _ in 0..100 {
        if std::net::TcpStream::connect(("127.0.0.1", port)).is_ok() {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(10));
    }
    test_git(
        checkout.path(),
        &[
            "remote",
            "set-url",
            "origin",
            &format!("git://127.0.0.1:{port}/remote.git"),
        ],
    );
    test_git(checkout.path(), &["checkout", "-b", "captured-branch"]);
    let snapshot = mj_checkpoint::snapshot::capture_live_workspace_snapshot(
        &mj_checkpoint::archive::SystemGit,
        checkout.path(),
        &checkout.path().join("pack"),
        None,
        None,
    )
    .unwrap();
    let mut session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
    let bundle = local_bundle(checkout.path());
    session.project = Some(Arc::new(
        mj_controller::project_catalog::snapshot(
            &bundle,
            &mj_controller::targets::ProcessExecutor,
            false,
        )
        .unwrap(),
    ));
    let id = session.id.clone();
    let mut config = resume_compatibility_config();
    config.bundles.insert(session.bundle_id.clone(), bundle);
    let mut state = mj_core::state::State::default();
    state.environment_owners.insert(id.clone(), id.clone());
    state.sessions.insert(id.clone(), session);
    mj_controller::database::save_state(&state).unwrap();
    let root = mj_core::config::DataLayout::current().session_mirror_build_dir(&id, "");
    let mut files = mirror_git_parts(&id, &["project"]);
    let metadata = files
        .iter_mut()
        .find(|f| f.path.ends_with("metadata.json"))
        .unwrap();
    let bytes = serde_json::to_vec(&snapshot.metadata).unwrap();
    std::fs::write(root.join(&metadata.storage), &bytes).unwrap();
    metadata.len = bytes.len() as u64;
    metadata.sha256 = Some(mj_core::hex::lower_hex(Sha256::digest(&bytes)));
    let manifest = mj_checkpoint::mirror::Manifest {
        files,
        repositories_covered: vec!["project".into()],
        primary_repository: Some("project".into()),
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: mj_core::relay::GitCapture::Captured,
        git_ordinal: Some(0),
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    mj_controller::database::publish_generation(
        &id,
        1,
        0,
        "one",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    std::fs::remove_dir_all(checkout.path()).unwrap();
    let result = super::run_resume_preflight(
        config,
        state,
        &id,
        "podman",
        Arc::new(AtomicBool::new(false)),
    );
    let crate::server::PreflightResume::ConvertingRawCheckout { preview } = result else {
        panic!("expected mirror conversion preview: {result:?}")
    };
    assert_eq!(
        preview.branch.as_deref(),
        Some("refs/heads/captured-branch")
    );
    assert!(preview.capture_description.is_some());
}
