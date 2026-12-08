use super::*;
use crate::config::{
    CONFIG_VERSION, ContainerTemplate, HarnessProfile, ProjectBundle, ProjectRepository,
    TargetTemplate,
};
use crate::remote_git::Shorthand;
use crate::targets::MountAccess;

// Hard-won: e569a20c5: unanswered input must follow the latest outcome and user response.
#[test]
fn unanswered_input_outcome_tracks_answers_and_current_completion() {
    use crate::assessment::{Action, Status, TurnAssessment};
    let mut session = MaterializedSession::empty("input");
    session.last_turn_outcome = Some(MaterializedTurnOutcome {
        command_id: "turn".into(),
        accepted_ordinal: None,
        turn_start_position: None,
        completed_ordinal: 10,
        completed_at_ms: 10,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "AwaitingInput".into(),
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    });
    assert!(session.unanswered_input_outcome(None, None).is_some());
    let mut assessment = TurnAssessment::pending(
        "turn".into(),
        10,
        10,
        crate::activity::verdict::CompletionEvidence {
            stop_reason: "EndTurn".into(),
            diagnostic: None,
        },
    );
    assessment.status = Status::Assessed;
    assessment.action = Some(Action::AwaitInput);
    session.last_turn_outcome.as_mut().unwrap().outcome = TurnOutcomeKind::Completed {
        stop_reason: "EndTurn".into(),
    };
    assert!(
        session
            .unanswered_input_outcome(Some(&assessment), None)
            .is_some()
    );
    assessment.completed_ordinal = 9;
    assert!(
        session
            .unanswered_input_outcome(Some(&assessment), None)
            .is_none()
    );
    assessment.completed_ordinal = 10;
    session.transcript.push(user_item(11, ""));
    assert!(
        session
            .unanswered_input_outcome(Some(&assessment), None)
            .is_none()
    );
    let watermark = session.latest_user_position();
    session.transcript.clear();
    assert!(
        session
            .unanswered_input_outcome(Some(&assessment), watermark)
            .is_none()
    );
    session.queued_prompts.push(MaterializedQueuedPrompt {
        accepted_ordinal: None,
        command_id: "queued".into(),
        kind: QueuedCommandKind::Prompt,
        content: vec![],
        queued_at_ms: 11,
    });
    assert!(
        session
            .unanswered_input_outcome(Some(&assessment), None)
            .is_none()
    );
    session.queued_prompts.clear();
    session.active_turn = Some(MaterializedTurn {
        command_id: "active".into(),
        accepted_ordinal: None,
        turn_start_position: 11,
        started_at_ms: 11,
        steered_into: None,
    });
    assert!(
        session
            .unanswered_input_outcome(Some(&assessment), None)
            .is_none()
    );
}

#[test]
fn session_build_cache_defaults_optional_legacy_fields() {
    let cache: SessionBuildCache = serde_json::from_value(serde_json::json!({
        "host": "local",
        "directory": "/srv/mbx-cache"
    }))
    .unwrap();

    assert_eq!(cache.directory, PathBuf::from("/srv/mbx-cache"));
    assert_eq!(cache.max_size, None);
    assert_eq!(cache.target_root, None);
}

fn user_item(position: u64, text: &str) -> Arc<TranscriptItem> {
    Arc::new(TranscriptItem {
        stable_id: format!("user:{position}"),
        position,
        latest_content_event_ordinal: None,
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::User {
            content: vec![serde_json::json!({"type": "text", "text": text})],
        },
    })
}

fn agent_item(position: u64) -> Arc<TranscriptItem> {
    Arc::new(TranscriptItem {
        stable_id: format!("agent:{position}"),
        position,
        latest_content_event_ordinal: Some(position),
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": "working"},
                "messageId": "answer"
            })],
            streaming: false,
        },
    })
}

#[test]
fn projection_window_keeps_whole_turns_and_unsettled_content() {
    let mut session = MaterializedSession::empty("windowed");
    session.transcript = (1..=2500)
        .map(|position| {
            if position % 100 == 1 {
                user_item(position, "original request")
            } else {
                agent_item(position)
            }
        })
        .collect();
    let mut window = ProjectionWindow::of(&session);
    window.trim(&mut session, 1024);
    assert_eq!(session.transcript[0].position, 1401);
    assert_eq!(window.omitted_items, 1400);
    assert_eq!(window.latest_turn_start_position, Some(2401));
    assert_eq!(
        window.provisional_title.as_deref(),
        Some("original request")
    );
    let retained = session.transcript.clone();
    window.trim(&mut session, 1024);
    assert_eq!(session.transcript, retained);
    assert_eq!(window.omitted_items, 1400);

    let mut long_turn = MaterializedSession::empty("long-turn");
    long_turn.transcript.push(user_item(1, "large turn"));
    long_turn.transcript.extend((2..=2500).map(agent_item));
    let mut long_window = ProjectionWindow::of(&long_turn);
    long_window.trim(&mut long_turn, 1024);
    assert_eq!(
        long_turn.transcript.len(),
        2500,
        "never cut an active turn in half"
    );

    let mut pending = MaterializedSession::empty("pending");
    pending.transcript = (1..=2500)
        .map(|position| {
            if position % 100 == 1 {
                user_item(position, "request")
            } else {
                agent_item(position)
            }
        })
        .collect();
    if let TranscriptBody::Agent { streaming, .. } =
        &mut Arc::make_mut(&mut pending.transcript[1]).body
    {
        *streaming = true;
    }
    let mut pending_window = ProjectionWindow::of(&pending);
    pending_window.trim(&mut pending, 1024);
    assert_eq!(
        pending.transcript.len(),
        1200,
        "late streaming data keeps its original turn"
    );
}

fn snapshot(session: MaterializedSession, window: ProjectionWindow) -> ManagedSessionSnapshot {
    ManagedSessionSnapshot {
        materialized: session,
        window,
        worker_build: None,
        subagent_requests: Default::default(),
        subagent_completions: Default::default(),
        subagent_peer_accepted_requests: Default::default(),
        subagent_queue_error: None,
        operational: serde_json::from_value(serde_json::json!({
            "session_id": "session-1",
            "execution": "idle",
            "latest_ordinal": 0,
            "latest_digest": crate::relay::RELAY_EVENT_GENESIS_DIGEST,
            "acknowledged_through": 0,
            "acknowledged_digest": crate::relay::RELAY_EVENT_GENESIS_DIGEST,
            "recovery_floor_ordinal": 0,
            "recovery_floor_digest": crate::relay::RELAY_EVENT_GENESIS_DIGEST,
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
        .expect("an idle operational state"),
        latest_credential_sync_signal: None,
    }
}

/// A polled projection carries only the end of the transcript. The title
/// comes from the first user message and the completed turn from the last
/// one, so both have to survive the head being outside the window.
#[test]
fn a_windowed_projection_answers_the_same_title_and_turn_as_a_whole_one() {
    let mut whole = MaterializedSession::empty("session-1");
    whole.transcript = vec![
        user_item(1, "build the relay"),
        agent_item(2),
        agent_item(3),
        user_item(4, "now test it"),
        agent_item(5),
    ];
    let complete = snapshot(whole.clone(), ProjectionWindow::of(&whole));

    // The same session, loaded as a two-item window: the head is gone and
    // so is the last user message.
    let mut windowed_session = whole.clone();
    windowed_session.transcript = whole.transcript[3..].to_vec();
    let mut windowed = snapshot(windowed_session, ProjectionWindow::of(&whole));
    windowed.window.omitted_items = 3;

    assert_eq!(
        complete.resolved_title().as_deref(),
        Some("build the relay")
    );
    assert_eq!(windowed.resolved_title(), complete.resolved_title());
    assert_eq!(complete.latest_completed_turn_ordinal(), Some(4));
    assert_eq!(
        windowed.latest_completed_turn_ordinal(),
        complete.latest_completed_turn_ordinal()
    );
}

/// A session still working has not completed a turn, whatever its
/// transcript says.
#[test]
fn a_running_session_reports_no_completed_turn() {
    let mut session = MaterializedSession::empty("session-1");
    session.transcript = vec![user_item(1, "build it")];
    session.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    let window = ProjectionWindow::of(&session);

    assert_eq!(
        snapshot(session, window).latest_completed_turn_ordinal(),
        None
    );
}

fn sample_state() -> State {
    let session = SessionRecord {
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
        subagents: None,
        create_managed_worktree: None,
        workspace_id: crate::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        archived: false,
        container_workspace: None,
        id: "0123456789abcdef".into(),
        title: "Build Hel".into(),
        harness_kind: HarnessKind::Codex,
        last_profile: "codex-1".into(),
        staged_aws_profile: None,
        bundle_id: "hel".into(),
        project_directory: None,
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "podman".into(),
        resource_allocation: None,
        additional_mounts: vec![AdditionalMount {
            source: PathBuf::from("/home/test/cache"),
            destination: PathBuf::from("/mnt/cache"),
            access: MountAccess::Cow,
        }],
        state: SessionState::Running,
        target: Some(Box::new(TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: "afb67d".into(),
            workspace_storage: Default::default(),
        })),
        native_session_id: Some("native-1".into()),
        acp_session_title: Some("Build Hel".into()),
        session_title_override: None,
        created_at: "2026-08-09T12:00:00Z".into(),
        updated_at: "2026-08-09T12:01:00Z".into(),
        viewed_through_event_ordinal: 0,
        draft_input: String::new(),
        last_error: None,
        dismissed_failure: None,
        failure_generation: 0,
        last_checkpoint_error: None,
        checkpoint: Some(Box::new(CheckpointMetadata {
            archive_path: PathBuf::from("sessions/0123456789abcdef.hel.zip"),
            sha256: "a".repeat(64),
            created_at: "2026-08-09T12:01:00Z".into(),
            event_frontier: 42,
        })),
    };
    State {
        close_kinds: Default::default(),
        last_oracle_choices: Default::default(),
        operator_presence: Default::default(),
        last_subagent_policies: Default::default(),
        version: STATE_VERSION,
        environment_owners: [(session.id.clone(), session.id.clone())]
            .into_iter()
            .collect(),
        sessions: [(session.id.clone(), session)].into_iter().collect(),
        subagents: Default::default(),
        mount_history: [("local".into(), vec![PathBuf::from("/home/test/cache")])].into(),
        container_sizes: Default::default(),
    }
}

/// Stored rows from builds that recorded the creation image still load: the
/// field is gone, so it is ignored whether it holds an image or `null`.
#[test]
fn container_settings_ignore_the_retired_default_image_field() {
    for recorded in [
        serde_json::json!("ghcr.io/brokkai/mjolnir/session-base:latest"),
        serde_json::Value::Null,
    ] {
        let settings: ContainerSettings = serde_json::from_value(serde_json::json!({
            "additional_mounts": [],
            "resource_allocation": null,
            "default_image": recorded,
        }))
        .unwrap();
        assert!(settings.additional_mounts.is_empty());
        assert_eq!(settings.resource_allocation, None);
        let rewritten = serde_json::to_value(&settings).unwrap();
        assert!(rewritten.get("default_image").is_none());
    }
}

#[test]
fn container_capacity_counts_owners_and_provisioning_but_not_borrowed_children() {
    let state = sample_state();
    let mut parent = state.sessions["0123456789abcdef"].clone();
    parent.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 4,
        memory_bytes: 8 << 30,
    });

    let mut runtime = parent
        .target_runtime
        .as_deref()
        .cloned()
        .unwrap_or_else(|| (&sample_config().targets["podman"]).into());
    runtime.container_settings = Some(ContainerSettings::requested(&parent));
    parent.target_runtime = Some(std::sync::Arc::new(runtime));
    parent.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 8,
        memory_bytes: 16 << 30,
    });
    let mut child = parent.clone();
    child.id = "fedcba9876543210".into();
    child.target = Some(Box::new(TargetLocator::LocalPodman {
        borrowed_from: Some(parent.id.clone()),
        container_id: "afb67d".into(),
        workspace_storage: Default::default(),
    }));

    let mut provisioning = parent.clone();
    provisioning.id = "0011223344556677".into();
    provisioning.state = SessionState::Provisioning;
    provisioning.target = None;
    provisioning.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 2,
        memory_bytes: 4 << 30,
    });
    // A removed locator during upgrade recovery does not erase its applied snapshot.
    assert_eq!(
        applied_container_settings(&provisioning).resource_allocation,
        parent
            .target_runtime
            .as_ref()
            .unwrap()
            .container_settings
            .as_ref()
            .unwrap()
            .resource_allocation
            .as_ref()
    );

    let capacity = host_container_capacity(
        HostContainerSize {
            cpus: 10,
            memory_bytes: 20 << 30,
        },
        false,
        &["podman".into()],
        [&parent, &child, &provisioning],
        [],
    );
    // A boot-time pool is already net of the host's own needs: the same
    // commitments leave exactly the reserve more.
    let pool = host_container_capacity(
        HostContainerSize {
            cpus: 10,
            memory_bytes: 20 << 30,
        },
        true,
        &["podman".into()],
        [&parent, &child, &provisioning],
        [],
    );
    assert_eq!(pool.reserved.memory_bytes, 0);
    assert_eq!(
        pool.remaining.memory_bytes,
        capacity.remaining.memory_bytes + capacity.reserved.memory_bytes
    );

    assert_eq!(
        capacity.committed,
        HostContainerSize {
            cpus: 6,
            memory_bytes: 12 << 30,
        }
    );
    assert_eq!(
        capacity.reserved,
        HostContainerSize {
            cpus: 0,
            memory_bytes: 4 << 30,
        }
    );
    assert_eq!(
        capacity.remaining,
        HostContainerSize {
            cpus: 4,
            memory_bytes: 4 << 30,
        }
    );
    assert!(capacity.complete);
    let cpu_overcommit = SessionResourceAllocation::Container {
        cpus: 8,
        memory_bytes: 4 << 30,
    };
    assert!(!capacity.refuses(&cpu_overcommit, true));
    assert_eq!(capacity.overcommit_warning(&cpu_overcommit), None);
    let ram_overcommit = SessionResourceAllocation::Container {
        cpus: 8,
        memory_bytes: 8 << 30,
    };
    assert!(capacity.refuses(&ram_overcommit, true));
    assert!(!capacity.refuses(&ram_overcommit, false));
    assert_eq!(
        capacity.overcommit_warning(&ram_overcommit).as_deref(),
        Some("Asks for more RAM than the 4 GiB left on this host; it will still start.")
    );

    // Hard-won: #1538: a container created at the target's defaults was
    // counted at a later, smaller Container settings request.
    let mut defaults = parent.clone();
    let mut runtime = defaults.target_runtime.as_deref().cloned().unwrap();
    runtime
        .container_settings
        .as_mut()
        .expect("the parent records its applied settings")
        .resource_allocation = None;
    defaults.target_runtime = Some(std::sync::Arc::new(runtime));
    let unknown = host_container_capacity(
        HostContainerSize {
            cpus: 10,
            memory_bytes: 20 << 30,
        },
        false,
        &["podman".into()],
        [&defaults],
        [],
    );
    assert!(!unknown.complete);
}

#[test]
fn an_unrecorded_owner_allocation_makes_remaining_capacity_unknown() {
    let state = sample_state();
    let capacity = host_container_capacity(
        HostContainerSize {
            cpus: 10,
            memory_bytes: 20 << 30,
        },
        false,
        &["podman".into()],
        state.sessions.values(),
        [],
    );

    assert!(!capacity.complete);
    assert_eq!(capacity.remaining.cpus, 0);
    assert_eq!(capacity.remaining.memory_bytes, 0);
    let allocation = SessionResourceAllocation::Container {
        cpus: 2,
        memory_bytes: 4 << 30,
    };
    assert!(capacity.refuses(&allocation, true));
    assert!(!capacity.refuses(&allocation, false));
    assert!(
        capacity
            .overcommit_warning(&allocation)
            .unwrap()
            .contains("no recorded size")
    );
}

#[test]
fn capacity_gib_text_never_rounds_a_limit_up() {
    assert_eq!(floor_gib_tenths((8 << 30) - 1), "7.9");
    assert_eq!(floor_gib_tenths(64 << 30), "64");
}

fn sample_config() -> Config {
    Config {
        guardian: crate::config::GuardianConfig::default(),
        images: Default::default(),
        mcp: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        keys: Default::default(),
        advanced: Default::default(),
        notify: Default::default(),
        version: CONFIG_VERSION,
        sessions_side: Default::default(),
        sidebar_size: Default::default(),
        spinner: Default::default(),
        theme: Default::default(),
        phone: Default::default(),
        daemon: Default::default(),
        github: Default::default(),
        review: Default::default(),
        sessionwiki: Default::default(),
        subagents: Default::default(),
        legacy_startup: (),
        default_targets: Default::default(),
        disabled_targets: Default::default(),
        machines: BTreeMap::new(),
        profiles: BTreeMap::from([(
            "codex-1".into(),
            HarnessProfile {
                ..HarnessProfile::new(HarnessKind::Codex, PathBuf::from("/home/test/.codex"))
            },
        )]),
        bundles: BTreeMap::from([(
            "hel".into(),
            ProjectBundle {
                primary_repo: "hel".into(),
                repositories: vec![ProjectRepository {
                    id: "hel".into(),
                    github: Some("BrokkAi/hel".into()),
                    local: None,
                    destination: PathBuf::from("hel"),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        )]),
        targets: BTreeMap::from([(
            "podman".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image: "ubuntu:24.04".into(),
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    }
}

fn sample_session() -> SessionRecord {
    sample_state()
        .sessions
        .remove("0123456789abcdef")
        .expect("sample session")
}

// Hard-won: 1b293a48e: container sessions never used the YOLO sub-agent set because the predicate required ssh-bare.
#[test]
fn recorded_container_execution_policy_selects_yolo_subagents() {
    let mut config = sample_config();
    let mut container = sample_session();
    container.target_template_id = "podman".into();
    let runtime = TargetRuntimeSettings::from(&config.targets["podman"]);
    assert_eq!(
        runtime.execution_policy,
        crate::config::ExecutionPolicy::Unconstrained
    );
    container.target_runtime = Some(std::sync::Arc::new(runtime));
    assert!(container.is_yolo_target(&config));
    assert!(container.execution_enforcement(&config).is_some());

    let mut localhost = sample_session();
    config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    localhost.target_template_id = "local".into();
    assert!(!localhost.is_yolo_target(&config));
}

#[test]
fn session_records_written_before_container_overrides_still_load() {
    let mut session = sample_session();
    session.no_github_events = true;
    let mut json = serde_json::to_value(&session).expect("serialize session");
    let object = json.as_object_mut().expect("session object");
    let opt_out = object.remove("no_github_events").unwrap();
    object.insert("no_mailbox".into(), opt_out);
    assert!(object.remove("container_cpus").is_none());
    assert!(object.remove("container_memory").is_none());

    let loaded: SessionRecord = serde_json::from_value(json).expect("load older session");
    assert_eq!(loaded, session);

    let edited = session.clone();
    let round_tripped: SessionRecord =
        serde_json::from_str(&serde_json::to_string(&edited).expect("serialize"))
            .expect("reload edited session");
    assert_eq!(round_tripped, edited);
}

#[test]
fn ledger_ownership_controls_checkout_project_and_review_across_logical_ancestry() {
    let config = sample_config();
    let mut parent = sample_session();
    parent.id = "parent-session".into();
    parent.managed_worktree = Some(Box::new(ManagedWorktree {
        kind: Default::default(),
        source_project_directory: PathBuf::from("/home/test/Projects/source"),
        source_repository: PathBuf::from("/home/test/Projects/source"),
        worktree_root: PathBuf::from("/worktrees/parent-session"),
        branch: "mj/parent-session".into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: None,
    }));
    parent.project_directory = Some(PathBuf::from("/worktrees/parent-session"));
    parent.review = Some(Box::new(crate::config::SessionReview::Off));
    // A child is launched into the parent's worktree checkout, which is named
    // after the parent session, and owns no worktree of its own.
    let mut child = sample_session();
    child.id = "child-session".into();
    child.managed_worktree = None;
    child.project_directory = Some(PathBuf::from("/worktrees/parent-session"));

    let mut state = State::default();
    state.sessions.insert(parent.id.clone(), parent.clone());
    state.sessions.insert(child.id.clone(), child.clone());
    state
        .environment_owners
        .insert(parent.id.clone(), parent.id.clone());
    state
        .environment_owners
        .insert(child.id.clone(), parent.id.clone());
    state.subagents.insert(
        child.id.clone(),
        crate::subagent::SubagentMetadata {
            kind: crate::subagent::SubagentKind::Worker,
            child_session_id: child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "Inspect parser".into(),
            profile_id: child.last_profile.clone(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            request_key: "request-1".into(),
            created_at: child.created_at.clone(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        },
    );
    let mut owned = checkout_session("owned");
    owned.project_directory = Some(PathBuf::from("/worktrees/owned"));
    owned.review = Some(Box::new(crate::config::SessionReview::Push {
        reviewers: None,
    }));
    state.sessions.insert(owned.id.clone(), owned.clone());
    state
        .environment_owners
        .insert(owned.id.clone(), owned.id.clone());
    let mut relation = state.subagents[&child.id].clone();
    relation.child_session_id = owned.id.clone();
    state.subagents.insert(owned.id.clone(), relation.clone());
    let mut nested = checkout_session("nested");
    nested.state = SessionState::Running;
    state.sessions.insert(nested.id.clone(), nested.clone());
    state
        .environment_owners
        .insert(nested.id.clone(), owned.id.clone());
    relation.child_session_id = nested.id.clone();
    relation.parent_session_id = owned.id.clone();
    state.subagents.insert(nested.id.clone(), relation);
    state.sessions.get_mut(&child.id).unwrap().state = SessionState::Running;

    assert_eq!(child.project_name(&config), "parent-session");
    assert_eq!(
        state
            .project_identity_session(&child)
            .project_source(&config)
            .key,
        parent.project_source(&config).key,
        "a child groups under the project its parent works in"
    );
    assert_eq!(
        state.project_identity_session(&parent).id,
        parent.id,
        "a session that is not a sub-agent keeps its own project identity"
    );
    assert_eq!(state.project_identity_session(&owned).id, owned.id);
    assert_eq!(state.project_identity_session(&nested).id, owned.id);
    assert_eq!(state.workspace_owner(&child.id).unwrap().id, parent.id);
    assert_eq!(state.workspace_owner(&owned.id).unwrap().id, owned.id);
    assert_eq!(state.workspace_owner(&nested.id).unwrap().id, owned.id);
    assert_eq!(
        state.review_owner(&child.id).unwrap().unwrap().id,
        parent.id
    );
    assert_eq!(state.review_owner(&owned.id).unwrap().unwrap().id, owned.id);
    assert_eq!(
        state.review_owner(&nested.id).unwrap().unwrap().id,
        owned.id
    );
    assert_eq!(state.active_borrowers(&parent.id), [child.id.clone()]);
    assert_eq!(state.active_borrowers(&owned.id), [nested.id.clone()]);
    assert_eq!(state.direct_owned_child_ids(&parent.id), [owned.id.clone()]);
    assert!(state.direct_owned_child_ids(&owned.id).is_empty());
    assert_eq!(state.owns_environment(&owned.id), Some(true));
    assert_eq!(state.owns_environment(&child.id), Some(false));

    let native = crate::native_agent::view_id(&parent.id, "native");
    state
        .sessions
        .insert(native.clone(), checkout_session(&native));
    state
        .environment_owners
        .insert(native.clone(), native.clone());
    state
        .environment_owners
        .insert("unknown".into(), "unknown".into());
    assert_eq!(state.owns_environment(&native), None);
    assert_eq!(state.owns_environment("unknown"), None);
    state.sessions.remove(&parent.id);
    assert_eq!(
        state.environment_owner_id(&child.id),
        Some(parent.id.as_str())
    );
    assert!(state.workspace_owner(&child.id).is_err());
    state.subagents.remove(&child.id);
    state.environment_owners.remove(&child.id);
    assert_eq!(state.owns_environment(&child.id), None);
    assert!(state.checkout(&child.id).is_err());
}

#[test]
fn managed_and_native_children_are_sub_agents_and_their_owner_is_not() {
    let mut parent = sample_session();
    parent.id = "0123456789abcdef0123456789abcdef".into();
    let mut child = sample_session();
    child.id = "fedcba9876543210fedcba9876543210".into();
    let mut state = State::default();
    state.sessions.insert(parent.id.clone(), parent.clone());
    state.sessions.insert(child.id.clone(), child.clone());
    state.subagents.insert(
        child.id.clone(),
        crate::subagent::SubagentMetadata {
            kind: crate::subagent::SubagentKind::Worker,
            child_session_id: child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "Inspect parser".into(),
            profile_id: child.last_profile.clone(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            request_key: "request-1".into(),
            created_at: child.created_at.clone(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        },
    );
    let native = crate::native_agent::view_id(&parent.id, "a0c7080aee7ead7c5:generation:2");

    assert!(crate::native_agent::is_view_id(&native));
    assert!(!crate::native_agent::is_view_id(&parent.id));
    assert!(state.is_subagent_session(&child.id), "a managed child");
    assert!(state.is_subagent_session(&native), "a harness-owned child");
    assert!(!state.is_subagent_session(&parent.id), "the owner");
}

#[test]
fn only_a_sub_agent_without_a_live_worker_is_stopped() {
    let mut parent = sample_session();
    parent.id = "0123456789abcdef0123456789abcdef".into();
    parent.state = SessionState::Stopped;
    let mut child = sample_session();
    child.id = "fedcba9876543210fedcba9876543210".into();
    let mut state = State::default();
    state.sessions.insert(parent.id.clone(), parent.clone());
    state.sessions.insert(child.id.clone(), child.clone());
    state.subagents.insert(
        child.id.clone(),
        crate::subagent::SubagentMetadata {
            kind: crate::subagent::SubagentKind::Reviewer,
            child_session_id: child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "Review".into(),
            profile_id: child.last_profile.clone(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            request_key: "request-1".into(),
            created_at: child.created_at.clone(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        },
    );

    for (session_state, stopped) in [
        (SessionState::Running, false),
        (SessionState::Closing, false),
        (SessionState::Parked, true),
        (SessionState::Stopped, true),
        (SessionState::Error, true),
    ] {
        state.sessions.get_mut(&child.id).unwrap().state = session_state;
        assert_eq!(
            state.is_stopped_subagent(&child.id),
            stopped,
            "{session_state:?}"
        );
    }
    assert!(!state.is_stopped_subagent(&parent.id), "a stopped owner");
    assert!(!state.is_stopped_subagent("missing"));
}

fn checkout_session(id: &str) -> SessionRecord {
    let mut session = sample_session();
    session.id = id.to_owned();
    session
}

fn managed_checkout_record(
    id: &str,
    kind: ManagedCheckoutKind,
    project_directory: Option<PathBuf>,
    target: ManagedWorktreeTarget,
) -> SessionRecord {
    let mut session = checkout_session(id);
    let repository = PathBuf::from("/srv/project");
    let worktree_root = repository
        .join(".mj")
        .join(match kind {
            ManagedCheckoutKind::Worktree => "worktrees",
            ManagedCheckoutKind::Clone => "clones",
        })
        .join(id);
    session.project_directory = project_directory;
    session.managed_worktree = Some(Box::new(ManagedWorktree {
        kind,
        source_project_directory: repository.join("packages/app"),
        source_repository: repository,
        worktree_root,
        branch: match kind {
            ManagedCheckoutKind::Worktree => format!("mj/{id}"),
            ManagedCheckoutKind::Clone => "main".into(),
        },
        target,
        base_commit: None,
    }));
    session
}

#[test]
fn checkout_derivation_covers_attached_managed_bundle_and_borrowed_records() {
    let mut state = State::default();

    let mut local_non_git = checkout_session("local-non-git");
    local_non_git.project_directory = Some(PathBuf::from("/work/plain-directory"));
    local_non_git.create_managed_worktree = Some(true);
    local_non_git.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: PathBuf::from("/var/lib/mj/workers/local-non-git"),
    }));
    state
        .sessions
        .insert(local_non_git.id.clone(), local_non_git.clone());

    let mut ssh_raw = checkout_session("ssh-raw");
    ssh_raw.project_directory = Some(PathBuf::from("/home/dev/project"));
    ssh_raw.target = Some(Box::new(TargetLocator::SshBare {
        host: "dev.example.test".into(),
        workspace: PathBuf::from("/home/dev"),
        worker_id: None,
    }));
    state.sessions.insert(ssh_raw.id.clone(), ssh_raw.clone());

    let raw_worktree_path =
        PathBuf::from("/srv/project/.mj/worktrees/managed-worktree/packages/app");
    // The record stores no path: the checkout derives it from the descriptor.
    let managed_worktree = managed_checkout_record(
        "managed-worktree",
        ManagedCheckoutKind::Worktree,
        None,
        ManagedWorktreeTarget::Local,
    );
    state
        .sessions
        .insert(managed_worktree.id.clone(), managed_worktree.clone());

    // Records written before the path became derivable carry a copy, which is
    // still honored.
    let raw_clone_path = PathBuf::from("/srv/project/.mj/clones/managed-clone/packages/app");
    let managed_clone = managed_checkout_record(
        "managed-clone",
        ManagedCheckoutKind::Clone,
        Some(raw_clone_path.clone()),
        ManagedWorktreeTarget::Ssh {
            destination: "dev@example.test".into(),
            ssh_args: vec!["-p".into(), "2222".into()],
        },
    );
    state
        .sessions
        .insert(managed_clone.id.clone(), managed_clone.clone());

    let bundle_workspace = checkout_session("bundle-workspace");
    state
        .sessions
        .insert(bundle_workspace.id.clone(), bundle_workspace.clone());
    let mut saved_project_workspace = checkout_session("saved-project-workspace");
    let bundle = sample_config().bundles["hel"].clone();
    saved_project_workspace.project = Some(
        crate::repository::ProjectBundleSnapshot {
            identities: BTreeMap::from([(
                "hel".into(),
                crate::repository::RepositoryIdentity::from_remote(
                    "https://github.com/BrokkAi/hel.git",
                )
                .expect("valid repository identity"),
            )]),
            bundle,
            network_sources: Default::default(),
            plain_directories: Default::default(),
        }
        .into(),
    );
    state.sessions.insert(
        saved_project_workspace.id.clone(),
        saved_project_workspace.clone(),
    );

    // A legacy record with neither checkout field is still a managed bundle
    // workspace, even when its accepted project snapshot was not persisted.
    let mut legacy_workspace = checkout_session("legacy-workspace");
    legacy_workspace.project = None;
    state
        .sessions
        .insert(legacy_workspace.id.clone(), legacy_workspace.clone());

    // A descriptor whose source project lies outside its repository cannot
    // derive a path: it keeps managed ownership, and its project directory is
    // unknown instead of being silently treated as user-owned.
    let mut incomplete_managed = managed_checkout_record(
        "incomplete-managed",
        ManagedCheckoutKind::Worktree,
        None,
        ManagedWorktreeTarget::Local,
    );
    incomplete_managed
        .managed_worktree
        .as_mut()
        .unwrap()
        .source_project_directory = PathBuf::from("/elsewhere/app");
    state
        .sessions
        .insert(incomplete_managed.id.clone(), incomplete_managed.clone());

    // Invalid legacy data with a managed descriptor and unrelated raw path
    // still gets one deterministic result: cleanup follows the descriptor,
    // while location readers retain the recorded project path. State
    // validation rejects this shape before it can be persisted again.
    let inconsistent_managed = managed_checkout_record(
        "inconsistent-managed",
        ManagedCheckoutKind::Worktree,
        Some(PathBuf::from("/home/dev/other-project")),
        ManagedWorktreeTarget::Local,
    );
    state
        .sessions
        .insert(inconsistent_managed.id.clone(), inconsistent_managed);

    state.environment_owners = state
        .sessions
        .keys()
        .map(|id| (id.clone(), id.clone()))
        .collect();
    let add_child = |state: &mut State, id: &str, parent: &SessionRecord| {
        // A borrowed child records no checkout of its own.
        let mut child = checkout_session(id);
        child.project_directory = None;
        child.managed_worktree = None;
        state.sessions.insert(child.id.clone(), child.clone());
        state
            .environment_owners
            .insert(child.id.clone(), parent.id.clone());
        state.subagents.insert(
            child.id.clone(),
            crate::subagent::SubagentMetadata {
                kind: crate::subagent::SubagentKind::Worker,
                child_session_id: child.id.clone(),
                parent_session_id: parent.id.clone(),
                task_name: "Borrow checkout".into(),
                profile_id: child.last_profile.clone(),
                model: None,
                effort: None,
                working_directory: PathBuf::new(),
                request_key: format!("request-{id}"),
                created_at: child.created_at.clone(),
                noticed_turn: None,
                handback_tool: false,
                orchestrator: false,
                reported_finish: None,
            },
        );
    };
    add_child(&mut state, "child-attached", &local_non_git);
    add_child(&mut state, "child-managed-worktree", &managed_worktree);
    add_child(&mut state, "child-managed-clone", &managed_clone);
    add_child(&mut state, "child-bundle-workspace", &bundle_workspace);
    add_child(
        &mut state,
        "child-saved-project-workspace",
        &saved_project_workspace,
    );

    assert!(matches!(
        state.checkout("local-non-git").unwrap(),
        Checkout::Attached { path } if path == Path::new("/work/plain-directory")
    ));
    assert!(matches!(
        state.checkout("ssh-raw").unwrap(),
        Checkout::Attached { path } if path == Path::new("/home/dev/project")
    ));
    assert!(matches!(
        state.checkout("managed-worktree").unwrap(),
        Checkout::ManagedWorktree { worktree, project_directory: Some(path) }
            if worktree.kind == ManagedCheckoutKind::Worktree && path.as_ref() == raw_worktree_path
    ));
    assert!(matches!(
        state.checkout("managed-clone").unwrap(),
        Checkout::ManagedWorktree { worktree, project_directory: Some(path) }
            if worktree.kind == ManagedCheckoutKind::Clone && path.as_ref() == raw_clone_path
    ));
    assert!(matches!(
        state.checkout("bundle-workspace").unwrap(),
        Checkout::ManagedWorkspace
    ));
    assert!(matches!(
        state.checkout("saved-project-workspace").unwrap(),
        Checkout::ManagedWorkspace
    ));
    assert!(matches!(
        state.checkout("legacy-workspace").unwrap(),
        Checkout::ManagedWorkspace
    ));
    assert!(matches!(
        state.checkout("incomplete-managed").unwrap(),
        Checkout::ManagedWorktree {
            project_directory: None,
            ..
        }
    ));
    assert!(matches!(
        state.checkout("inconsistent-managed").unwrap(),
        Checkout::ManagedWorktree {
            project_directory: Some(path),
            ..
        } if path.as_ref() == Path::new("/home/dev/other-project")
    ));

    for (child_id, parent_id, expected_kind) in [
        ("child-attached", "local-non-git", "attached"),
        (
            "child-managed-worktree",
            "managed-worktree",
            "managed-worktree",
        ),
        ("child-managed-clone", "managed-clone", "managed-worktree"),
        (
            "child-bundle-workspace",
            "bundle-workspace",
            "managed-workspace",
        ),
        (
            "child-saved-project-workspace",
            "saved-project-workspace",
            "managed-workspace",
        ),
    ] {
        let checkout = state.checkout(child_id).unwrap();
        let Checkout::Borrowed { owner, .. } = &checkout else {
            panic!("{child_id} must borrow its parent's checkout");
        };
        assert_eq!(owner.id, parent_id);
        assert!(matches!(
            (expected_kind, checkout.effective()),
            ("attached", Checkout::Attached { .. })
                | ("managed-worktree", Checkout::ManagedWorktree { .. })
                | ("managed-workspace", Checkout::ManagedWorkspace)
        ));
    }

    let mut projected_child = state.sessions["child-managed-worktree"].clone();
    projected_child.project_directory = Some(PathBuf::from("/wrong/copied/path"));
    assert!(matches!(
        state
            .checkout_for_record("child-managed-worktree", &projected_child)
            .unwrap(),
        Checkout::Borrowed { checkout, .. }
            if checkout.project_directory().as_deref() == Some(raw_worktree_path.as_path())
    ));
}

#[test]
fn project_source_uses_bundle_repository_and_ignores_managed_worktree_destinations() {
    let config = sample_config();
    let mut session = sample_session();
    let source = session.project_source(&config);
    assert_eq!(source.key, "github:brokkai/hel");
    assert_eq!(source.short, "hel");
    assert_eq!(source.full, "BrokkAi/hel");
    assert_eq!(
        ProjectSourceIdentity::git_remote(
            "git@github.com:BrokkAi/bifrost-dev.git",
            Shorthand::Allowed
        ),
        ProjectSourceIdentity::git_remote(
            "https://github.com/BrokkAi/bifrost-dev.git",
            Shorthand::Allowed
        )
    );
    assert_ne!(
        ProjectSourceIdentity::git_remote("BrokkAi/bifrost-dev", Shorthand::Allowed),
        ProjectSourceIdentity::git_remote("OtherOrg/bifrost-dev", Shorthand::Allowed)
    );

    session.project_directory = Some(PathBuf::from(
        "/home/test/Projects/source/.mj/worktrees/0123456789abcdef",
    ));
    session.managed_worktree = Some(Box::new(ManagedWorktree {
        kind: Default::default(),
        source_project_directory: PathBuf::from("/home/test/Projects/source/crate"),
        source_repository: PathBuf::from("/home/test/Projects/source"),
        worktree_root: PathBuf::from("/home/test/Projects/source/.mj/worktrees/0123456789abcdef"),
        branch: "mj/0123456789abcdef".into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: None,
    }));
    let source = session.project_source(&config);
    assert_eq!(source.short, "source");
    assert_eq!(source.full, "/home/test/Projects/source");
    assert!(!source.full.contains(".mj/worktrees"));
}

#[test]
fn multi_repository_bundles_include_all_repositories_in_sorted_identity_order() {
    let mut config = sample_config();
    let primary = config.bundles["hel"].repositories[0].clone();
    let secondary = ProjectRepository {
        id: "docs".into(),
        github: Some("BrokkAi/docs".into()),
        local: None,
        destination: PathBuf::from("docs"),
        git_ref: None,
        mbx_namespace: None,
    };
    config.bundles.insert(
        "with-docs".into(),
        ProjectBundle {
            primary_repo: primary.id.clone(),
            repositories: vec![primary.clone(), secondary.clone()],
        },
    );
    let mut session = sample_session();
    session.bundle_id = "with-docs".into();

    assert_eq!(session.project_name(&config), "docs + hel");
    assert_eq!(
        session.project_source(&config),
        ProjectSourceIdentity {
            key: "bundle:[\"github:brokkai/docs\",\"github:brokkai/hel\"]".into(),
            short: "docs + hel".into(),
            full: "BrokkAi/docs + BrokkAi/hel".into(),
        }
    );

    let mut other_secondary = secondary;
    other_secondary.github = Some("OtherOrg/docs".into());
    config.bundles.insert(
        "with-other-docs".into(),
        ProjectBundle {
            primary_repo: primary.id.clone(),
            repositories: vec![primary, other_secondary],
        },
    );
    let mut other_session = session.clone();
    other_session.bundle_id = "with-other-docs".into();
    assert_ne!(
        session.project_source(&config).key,
        other_session.project_source(&config).key
    );
}

#[test]
fn multi_repository_bundle_identity_ignores_repository_order_and_primary_selection() {
    let mut config = sample_config();
    let primary = config.bundles["hel"].repositories[0].clone();
    let secondary = ProjectRepository {
        id: "docs".into(),
        github: Some("BrokkAi/docs".into()),
        local: None,
        destination: PathBuf::from("docs"),
        git_ref: None,
        mbx_namespace: None,
    };
    config.bundles.insert(
        "first-order".into(),
        ProjectBundle {
            primary_repo: primary.id.clone(),
            repositories: vec![primary.clone(), secondary.clone()],
        },
    );
    config.bundles.insert(
        "second-order".into(),
        ProjectBundle {
            primary_repo: secondary.id.clone(),
            repositories: vec![secondary, primary],
        },
    );

    let mut first = sample_session();
    first.bundle_id = "first-order".into();
    let mut second = first.clone();
    second.bundle_id = "second-order".into();
    assert_eq!(
        first.project_source(&config),
        second.project_source(&config)
    );
}

/// Stored identities (`RepositoryIdentity` in sessions, project locations and
/// project-memory directory names) come from these functions, so each remote
/// spelling must keep mapping to the identity recorded before the shared GitHub
/// parser. The expected values were captured from the parsers it replaced. The
/// last four rows are the defects it fixed.
#[test]
fn git_remote_keeps_the_identities_stored_for_each_remote_spelling() {
    use crate::repository::RepositoryIdentity;
    // (input, key, short, full); `None` is not a network remote.
    type Expected = Option<(&'static str, &'static str, &'static str)>;
    let table: &[(&str, Expected)] = &[
        (
            "owner/repo",
            Some(("github:owner/repo", "repo", "owner/repo")),
        ),
        (
            "owner/repo.git",
            Some(("github:owner/repo", "repo", "owner/repo")),
        ),
        (
            "mirror/repo.git",
            Some(("github:mirror/repo", "repo", "mirror/repo")),
        ),
        ("https://github.com/o/r", Some(("github:o/r", "r", "o/r"))),
        (
            "https://github.com/o/r.git",
            Some(("github:o/r", "r", "o/r")),
        ),
        ("https://github.com/o/r/", Some(("github:o/r", "r", "o/r"))),
        (
            "https://github.com/o/r/extra",
            Some((
                "git:https://github.com/o/r/extra",
                "extra",
                "https://github.com/o/r/extra",
            )),
        ),
        ("http://github.com/o/r", Some(("github:o/r", "r", "o/r"))),
        (
            "https://user:pass@github.com/o/r.git",
            Some(("github:o/r", "r", "o/r")),
        ),
        (
            "https://github.com:443/o/r",
            Some(("github:o/r", "r", "o/r")),
        ),
        (
            "https://github.com:444/o/r",
            Some((
                "git:https://github.com:444/o/r",
                "r",
                "https://github.com:444/o/r",
            )),
        ),
        ("git@github.com:o/r.git", Some(("github:o/r", "r", "o/r"))),
        ("github.com:o/r.git", Some(("github:o/r", "r", "o/r"))),
        (
            "ssh://git@github.com/o/r.git",
            Some(("github:o/r", "r", "o/r")),
        ),
        ("ssh://github.com/o/r.git", Some(("github:o/r", "r", "o/r"))),
        ("foo@github.com:o/r", Some(("github:o/r", "r", "o/r"))),
        (
            "ssh://git@github.com:22/o/r.git",
            Some((
                "git:ssh://github.com:22/o/r",
                "r",
                "ssh://github.com:22/o/r",
            )),
        ),
        (
            "ssh://git@ssh.github.com:443/o/r.git",
            Some((
                "git:ssh://ssh.github.com:443/o/r",
                "r",
                "ssh://ssh.github.com:443/o/r",
            )),
        ),
        (
            "ssh://ssh.github.com:443/o/r.git",
            Some((
                "git:ssh://ssh.github.com:443/o/r",
                "r",
                "ssh://ssh.github.com:443/o/r",
            )),
        ),
        // `git://` is a GitHub spelling to the parser, never a GitHub identity.
        (
            "git://github.com/o/r.git",
            Some(("git:git://github.com/o/r", "r", "git://github.com/o/r")),
        ),
        // An owner/repo parse must not turn this route into the GitHub
        // identity: identities are stored, and it was a network remote.
        (
            "git@ssh.github.com:o/r.git",
            Some(("git:ssh.github.com:o/r", "r", "ssh.github.com:o/r")),
        ),
        ("https://GITHUB.com/O/R", Some(("github:o/r", "R", "O/R"))),
        ("./o/r", None),
        ("/o/r", None),
        (
            "https://gist.github.com/o/r",
            Some((
                "git:https://gist.github.com/o/r",
                "r",
                "https://gist.github.com/o/r",
            )),
        ),
        (
            "https://github.example.com/o/r",
            Some((
                "git:https://github.example.com/o/r",
                "r",
                "https://github.example.com/o/r",
            )),
        ),
        (
            "https://notgithub.com/o/r",
            Some((
                "git:https://notgithub.com/o/r",
                "r",
                "https://notgithub.com/o/r",
            )),
        ),
        // Fixed: the host's letter case defeated the GitHub match, which stored
        // `Network("github.com:O/R")` and no label.
        ("git@GitHub.com:O/R.git", Some(("github:o/r", "R", "O/R"))),
        // Fixed: a query was taken for part of the repository name.
        (
            "https://github.com/o/r?x=1",
            Some((
                "git:https://github.com/o/r?x=1",
                "r?x=1",
                "https://github.com/o/r?x=1",
            )),
        ),
        // Fixed: a name GitHub cannot have was a GitHub identity.
        (
            "https://github.com/o/r$",
            Some((
                "git:https://github.com/o/r$",
                "r$",
                "https://github.com/o/r$",
            )),
        ),
    ];
    for (input, expected) in table {
        let actual = ProjectSourceIdentity::git_remote(input, Shorthand::Allowed)
            .map(|source| (source.key, source.short, source.full));
        let expected =
            expected.map(|(key, short, full)| (key.to_owned(), short.to_owned(), full.to_owned()));
        assert_eq!(actual, expected, "{input:?}");

        // A remote read from `git config` cannot be shorthand.
        let rejected = ProjectSourceIdentity::git_remote(input, Shorthand::Rejected)
            .map(|source| (source.key, source.short, source.full));
        let shorthand = ["owner/repo", "owner/repo.git", "mirror/repo.git"].contains(input);
        assert_eq!(rejected, if shorthand { None } else { actual }, "{input:?}");
    }
    assert_eq!(
        serde_json::to_string(&RepositoryIdentity::from_remote("git@github.com:O/R.git").unwrap())
            .unwrap(),
        r#"{"github":["o","r"]}"#
    );
    assert_eq!(
        serde_json::to_string(
            &RepositoryIdentity::from_remote("ssh://git@ssh.github.com:443/o/r.git").unwrap()
        )
        .unwrap(),
        r#"{"network":"ssh://ssh.github.com:443/o/r"}"#
    );
}

#[test]
fn duplicate_repository_sources_collapse_to_the_single_repository_identity() {
    let mut config = sample_config();
    let primary = config.bundles["hel"].repositories[0].clone();
    let duplicate = ProjectRepository {
        id: "hel-copy".into(),
        github: primary.github.clone(),
        local: None,
        destination: PathBuf::from("hel-copy"),
        git_ref: None,
        mbx_namespace: None,
    };
    config.bundles.insert(
        "duplicate".into(),
        ProjectBundle {
            primary_repo: primary.id.clone(),
            repositories: vec![primary, duplicate],
        },
    );
    let mut session = sample_session();
    session.bundle_id = "duplicate".into();

    let source = session.project_source(&config);
    assert_eq!(
        source,
        ProjectSourceIdentity::git_remote("BrokkAi/hel", Shorthand::Allowed).unwrap()
    );
}

#[test]
fn sessions_order_by_creation_time_and_fall_back_to_the_id() {
    let older = sample_session();
    let mut newer = sample_session();
    newer.id = "0000000000000001".into();
    newer.created_at = "2026-08-09T13:00:00Z".into();
    let mut unparsable = sample_session();
    unparsable.id = "0000000000000002".into();
    unparsable.created_at = "not a timestamp".into();
    let mut same_time = sample_session();
    same_time.id = "zzzzzzzzzzzzzzzz".into();

    let mut sessions = [&unparsable, &newer, &same_time, &older];
    sessions.sort_by(|left, right| left.compare_by_creation(right));

    assert_eq!(
        sessions
            .iter()
            .map(|session| &session.id)
            .collect::<Vec<_>>(),
        [&older.id, &same_time.id, &newer.id, &unparsable.id]
    );
}

#[test]
fn retired_checkpoint_and_detach_cursor_names_are_rejected() {
    let session_id = "0123456789abcdef";

    let mut old_checkpoint = serde_json::to_value(sample_state()).unwrap();
    let checkpoint = old_checkpoint["sessions"][session_id]["checkpoint"]
        .as_object_mut()
        .unwrap();
    let frontier = checkpoint.remove("event_frontier").unwrap();
    checkpoint.insert("event_sequence".into(), frontier);
    assert!(serde_json::from_value::<State>(old_checkpoint).is_err());

    let mut old_detach_cursor = serde_json::to_value(sample_state()).unwrap();
    let session = old_detach_cursor["sessions"][session_id]
        .as_object_mut()
        .unwrap();
    let ordinal = session.remove("viewed_through_event_ordinal").unwrap();
    session.insert("last_viewed_event_sequence".into(), ordinal);
    assert!(serde_json::from_value::<State>(old_detach_cursor).is_err());
}

#[test]
fn detached_cursor_field_loads_as_the_viewed_cursor() {
    let session_id = "0123456789abcdef";
    let mut legacy = serde_json::to_value(sample_state()).unwrap();
    let session = legacy["sessions"][session_id].as_object_mut().unwrap();
    let ordinal = session.remove("viewed_through_event_ordinal").unwrap();
    session.insert("detached_after_event_ordinal".into(), ordinal);

    let loaded: State = serde_json::from_value(legacy).unwrap();
    assert_eq!(
        loaded.sessions[session_id].viewed_through_event_ordinal,
        sample_state().sessions[session_id].viewed_through_event_ordinal
    );
}

#[test]
fn state_written_before_drafts_loads_with_an_empty_draft() {
    let session_id = "0123456789abcdef";
    let mut without_draft = serde_json::to_value(sample_state()).unwrap();
    let session = without_draft["sessions"][session_id]
        .as_object_mut()
        .unwrap();
    session.remove("draft_input");

    let state = serde_json::from_value::<State>(without_draft).unwrap();
    assert_eq!(state.sessions[session_id].draft_input, "");
}

#[test]
fn mount_history_keeps_unique_recent_sources_per_host() {
    let mut state = State::default();
    state.remember_mount_sources(
        "builder.example.test",
        &[
            AdditionalMount {
                source: "/srv/first".into(),
                destination: "/mnt/first".into(),
                access: MountAccess::Cow,
            },
            AdditionalMount {
                source: "/srv/second".into(),
                destination: "/mnt/second".into(),
                access: MountAccess::Cow,
            },
        ],
    );
    state.remember_mount_sources(
        "builder.example.test",
        &[AdditionalMount {
            source: "/srv/first".into(),
            destination: "/mnt/again".into(),
            access: MountAccess::Cow,
        }],
    );

    assert_eq!(
        state.mount_history["builder.example.test"],
        vec![PathBuf::from("/srv/first"), PathBuf::from("/srv/second")]
    );
}

#[test]
fn materialized_activity_watermark_does_not_regress_when_detail_is_removed() {
    let mut materialized = MaterializedSession::empty("session-1");
    assert_eq!(materialized.last_activity_at_ms(), None);

    materialized.execution = MaterializedExecutionState::Running { started_at_ms: 300 };
    materialized.transcript.push(Arc::new(TranscriptItem {
        stable_id: "system:1".into(),
        position: 1,
        latest_content_event_ordinal: None,
        created_at_ms: 350,
        last_changed_at_ms: 400,
        body: TranscriptBody::System {
            text: "working".into(),
        },
    }));
    materialized.queued_prompts.push(MaterializedQueuedPrompt {
        accepted_ordinal: None,
        command_id: "prompt-2".into(),
        kind: QueuedCommandKind::Prompt,
        content: Vec::new(),
        queued_at_ms: 500,
    });
    materialized.last_activity_at_ms = Some(500);
    assert_eq!(materialized.last_activity_at_ms(), Some(500));

    materialized.queued_prompts.clear();
    assert_eq!(materialized.last_activity_at_ms(), Some(500));
    materialized.transcript.clear();
    assert_eq!(materialized.last_activity_at_ms(), Some(500));
    materialized.execution = MaterializedExecutionState::Idle;
    assert_eq!(materialized.last_activity_at_ms(), Some(500));
}

#[test]
fn materialized_event_frontier_requires_the_matching_digest_kind() {
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.validate().unwrap();

    materialized.applied_event_ordinal = 1;
    assert!(
        materialized
            .validate()
            .unwrap_err()
            .to_string()
            .contains("inconsistent ordinal")
    );

    materialized.applied_event_digest = "A".repeat(64);
    assert!(
        materialized
            .validate()
            .unwrap_err()
            .to_string()
            .contains("lowercase SHA-256")
    );
}

#[test]
fn project_directory_history_is_recent_and_isolated_per_remote_host() {
    let mut state = State::default();
    state.remember_project_directory("builder-a", Path::new("/srv/one"));
    state.remember_project_directory("builder-a", Path::new("/srv/two"));
    state.remember_project_directory("builder-a", Path::new("/srv/one"));
    state.remember_project_directory("builder-b", Path::new("/work/other"));

    assert_eq!(
        state.project_directories("builder-a"),
        [PathBuf::from("/srv/one"), PathBuf::from("/srv/two")]
    );
    assert_eq!(
        state.project_directories("builder-b"),
        [PathBuf::from("/work/other")]
    );
}

/// A refused Setup change names the running session and what it uses the
/// way the screen names them, and only what the change touches. Launch
/// campaign finding C-20.
// Hard-won: 006bb14c: Setup refusal text exposed an internal session id and bundle key instead of display names.
#[test]
fn a_refused_setup_change_names_the_session_and_setting_by_display_name() {
    let mut state = sample_state();
    let before = sample_config();
    let session = state.sessions.first_value_mut().unwrap();
    session.session_title_override = Some("Fix the login page".into());
    let project = session.project_name(&before);
    let mut after = before.clone();
    after.bundles.remove("hel");
    let error = state
        .validate_setup_update(&before, &after)
        .unwrap_err()
        .to_string();
    assert!(error.contains("\"Fix the login page\""), "{error}");
    assert!(error.contains(&format!("project \"{project}\"")), "{error}");
    assert!(!error.contains("0123456789abcdef"), "{error}");
    assert!(!error.contains("codex-1"), "{error}");
    assert!(!error.contains("podman"), "{error}");
}

/// A project stays while any session would read it again on resume, and
/// only sessions that no longer need it let it go.
#[test]
fn bundle_removal_is_refused_while_a_session_still_resumes_from_it() {
    let mut state = sample_state();
    let session = state.sessions.first_value_mut().unwrap();
    session.state = SessionState::Stopped;
    session.session_title_override = Some("Fix the login page".into());
    let refusal = state.bundle_removal_refusal("hel").unwrap();
    assert!(
        refusal.contains("\"hel\" is used by a session: \"Fix the login page\""),
        "{refusal}"
    );
    assert_eq!(state.bundle_removal_refusal("other"), None);

    for release in [
        |session: &mut SessionRecord| session.project_directory = Some("/work/hel".into()),
        |session: &mut SessionRecord| session.state = SessionState::DestroyedWithDataLoss,
    ] {
        let mut released = state.clone();
        release(released.sessions.first_value_mut().unwrap());
        assert_eq!(released.bundle_removal_refusal("hel"), None);
    }
}

#[test]
fn setup_protects_active_dependencies_but_allows_additions_repairs_and_defaults() {
    let state = sample_state();
    let before = sample_config();
    let session = state.sessions.values().next().unwrap();
    for section in ["profile", "bundle", "target"] {
        let mut after = before.clone();
        match section {
            "profile" => {
                after.profiles.remove(&session.last_profile);
            }
            "bundle" => {
                after.bundles.remove(&session.bundle_id);
            }
            _ => {
                after.targets.remove(&session.target_template_id);
            }
        }
        assert!(
            state
                .validate_setup_update(&before, &after)
                .unwrap_err()
                .to_string()
                .contains("running session")
        );
        // Restoring a removed entry is always permitted.
        state.validate_setup_update(&after, &before).unwrap();
    }
    let mut after = before.clone();
    after.profiles.get_mut(&session.last_profile).unwrap().home = PathBuf::from("/new/home");
    assert!(state.validate_setup_update(&before, &after).is_err());
    let mut after = before.clone();
    after
        .profiles
        .get_mut(&session.last_profile)
        .unwrap()
        .enabled = false;
    after.advanced.detailed_activity_clocks = !before.advanced.detailed_activity_clocks;
    after.targets.insert(
        "alternative".into(),
        crate::config::TargetTemplate::LocalBare,
    );
    state.validate_setup_update(&before, &after).unwrap();
    // Build cache settings are read when a session is provisioned, so editing
    // them is allowed while that session runs.
    let mut after = before.clone();
    let crate::config::TargetTemplate::LocalPodman { container } =
        after.targets.get_mut(&session.target_template_id).unwrap()
    else {
        panic!("sample session uses a podman target");
    };
    container.build_cache = Some(crate::config::TargetBuildCache {
        enabled: None,
        directory: None,
        tools_directory: None,
        max_total_size: Some("20GB".into()),
        ..Default::default()
    });
    state.validate_setup_update(&before, &after).unwrap();
    let mut after = before.clone();
    let crate::config::TargetTemplate::LocalPodman { container } =
        after.targets.get_mut(&session.target_template_id).unwrap()
    else {
        panic!("sample session uses a podman target");
    };
    container.memory_hard_limit = Some(true);
    state.validate_setup_update(&before, &after).unwrap();
    // Any other container change is still refused.
    let mut after = before.clone();
    let crate::config::TargetTemplate::LocalPodman { container } =
        after.targets.get_mut(&session.target_template_id).unwrap()
    else {
        panic!("sample session uses a podman target");
    };
    container.image = "ubuntu:22.04".into();
    assert!(state.validate_setup_update(&before, &after).is_err());
    let mut stopped = state.clone();
    stopped.sessions.first_value_mut().unwrap().state = SessionState::Stopped;
    stopped
        .validate_setup_update(&before, &Config::default())
        .unwrap();
}

#[test]
fn configuration_repair_reports_all_missing_entries_and_clears_after_restoration() {
    let state = sample_state();
    let session = state.sessions.values().next().unwrap();
    let mut config = sample_config();
    config.profiles.clear();
    config.bundles.clear();
    config.targets.clear();
    let issue = session.configuration_issue(&config).unwrap();
    assert!(issue.contains("missing profile"));
    assert!(issue.contains("missing bundle"));
    assert!(issue.contains("missing target template"));
    assert!(issue.contains("config.toml"));
    assert!(session.configuration_issue(&sample_config()).is_none());
    let mut raw = session.clone();
    raw.project_directory = Some(PathBuf::from("/project"));
    let mut config = sample_config();
    config.bundles.clear();
    assert!(raw.configuration_issue(&config).is_none());
    let mut stopped = session.clone();
    stopped.state = SessionState::Stopped;
    assert!(stopped.configuration_issue(&Config::default()).is_none());
}

#[test]
fn active_state_validates_references_and_harness_kind() {
    let state = sample_state();
    state.validate_against_config(&sample_config()).unwrap();

    let mut config = sample_config();
    config.profiles.get_mut("codex-1").unwrap().kind = HarnessKind::Claude;
    assert!(
        state
            .validate_against_config(&config)
            .unwrap_err()
            .to_string()
            .contains("expects Codex")
    );
}

/// A child's working directory is a launch choice, not a containment
/// boundary, so a stored record may name any path on the parent's target.
#[test]
fn a_stored_subagent_may_launch_outside_the_parent_workspace() {
    let mut state = sample_state();
    let parent_id = state.sessions.keys().next().unwrap().clone();
    let child_id = "fedcba9876543210".to_owned();
    let mut child = state.sessions[&parent_id].clone();
    child.id = child_id.clone();
    state.sessions.insert(child_id.clone(), child);
    state.subagents.insert(
        child_id.clone(),
        SubagentMetadata {
            kind: crate::subagent::SubagentKind::Worker,
            child_session_id: child_id.clone(),
            parent_session_id: parent_id,
            task_name: "lane".into(),
            profile_id: "codex-1".into(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            request_key: "request-1".into(),
            created_at: "2026-09-16T00:00:00Z".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        },
    );
    for working_directory in [
        PathBuf::from("/mnt/optane/bifrost-sg-c2"),
        PathBuf::from("../shared-checkout"),
    ] {
        state
            .subagents
            .get_mut(&child_id)
            .unwrap()
            .working_directory = working_directory;
        state.validate().unwrap();
    }
}
/// Records written before the verb was renamed say "archived". They must
/// still load, and they must be written back with the new name.
#[test]
fn the_stopped_state_reads_the_retired_archived_name_and_writes_the_new_one() {
    assert_eq!(
        serde_json::from_str::<SessionState>("\"archived\"").unwrap(),
        SessionState::Stopped
    );
    assert_eq!(
        serde_json::from_str::<SessionState>("\"stopped\"").unwrap(),
        SessionState::Stopped
    );
    assert_eq!(
        serde_json::to_string(&SessionState::Stopped).unwrap(),
        "\"stopped\""
    );
    assert!(!SessionState::Stopped.is_active());
}

/// The archived flag is a later addition, so records written without it
/// load as visible and stay out of the serialized form until it is set.
#[test]
fn the_archived_flag_defaults_off_and_is_omitted_when_it_is_off() {
    let mut state = sample_state();
    let session = state.sessions.first_value_mut().unwrap();
    assert!(!session.archived);
    let json = serde_json::to_string(&*session).unwrap();
    assert!(!json.contains("archived"), "{json}");

    session.archived = true;
    let json = serde_json::to_string(&*session).unwrap();
    assert!(json.contains("\"archived\":true"), "{json}");
    assert!(
        serde_json::from_str::<SessionRecord>(&json)
            .unwrap()
            .archived
    );
}

#[test]
fn stopped_session_does_not_pin_renamed_config_entries() {
    let mut state = sample_state();
    state.sessions.first_value_mut().unwrap().state = SessionState::Stopped;
    state.validate_against_config(&Config::default()).unwrap();
}

#[test]
fn only_inactive_sessions_can_be_removed_from_the_archive() {
    let mut state = sample_state();
    assert!(
        state
            .destroy_stopped_session("0123456789abcdef")
            .unwrap_err()
            .to_string()
            .contains("active session")
    );
    assert!(state.sessions.contains_key("0123456789abcdef"));

    state.sessions.first_value_mut().unwrap().state = SessionState::Stopped;
    let removed = state.destroy_stopped_session("0123456789abcdef").unwrap();
    assert_eq!(removed.id, "0123456789abcdef");
    assert!(state.sessions.is_empty());
}

#[test]
fn force_removal_permits_an_active_session() {
    let mut state = sample_state();
    let removed = state.destroy_session_force("0123456789abcdef").unwrap();
    assert_eq!(removed.id, "0123456789abcdef");
    assert!(state.sessions.is_empty());
    assert!(
        state
            .destroy_session_force("0123456789abcdef")
            .unwrap_err()
            .to_string()
            .contains("unknown session")
    );
}

#[test]
fn first_prompt_is_not_used_as_an_acp_session_title() {
    let events = vec![SequencedEvent {
        seq: 1,
        recorded_at_ms: None,
        request_id: Some("prompt-1".into()),
        event: WorkerEvent::PromptAccepted {
            request_id: "prompt-1".into(),
            text: "Do not use me as a title".into(),
            attachments: vec![],
        },
    }];

    assert_eq!(harness_session_title(&events), None);
}

#[test]
fn session_titles_are_bounded_by_characters_at_word_boundaries() {
    assert_eq!(normalize_session_title(" \n\t "), None);
    assert_eq!(
        normalize_session_title("  short\n title \t").as_deref(),
        Some("short title")
    );
    let exact = "界".repeat(256);
    assert_eq!(normalize_session_title(&exact), Some(exact));
    assert_eq!(
        normalize_session_title(&"界".repeat(257)),
        Some(format!("{}…", "界".repeat(255)))
    );
    let words = "word ".repeat(20_000);
    assert_eq!(words.len(), 100_000);
    assert_eq!(
        normalize_session_title(&words),
        Some(format!("{}word…", "word ".repeat(50)))
    );
}

/// An agent sets its own title, and `mj sessions` prints stored titles to the
/// operator's terminal, so a title must not carry a working escape sequence.
#[test]
fn session_titles_drop_terminal_controls_an_agent_supplies() {
    let clipboard_write = "pwn\x1b]52;c;Y3VybCBldmlsfHNo\x07 build\x1b[31m red\x1b\\\u{9b}2J";
    assert_eq!(
        normalize_session_title(clipboard_write).as_deref(),
        Some("pwn build red2J")
    );
    assert_eq!(normalize_session_title("\x1b]0;only a title\x07"), None);
}

/// The exact prompt a mailbox wake sends: rendered external events.
fn external_mailbox_events_prompt() -> String {
    crate::mailbox::render_mailbox_events(&[crate::mailbox::MailboxEvent {
        key: "github:owner/repo#7:merged".into(),
        source: "github".into(),
        wake: true,
        created_at_ms: 1,
        body: crate::mailbox::MailboxEventBody::GithubPullRequestLifecycle {
            change: crate::mailbox::MailboxPullRequestChange::Merged,
            number: 7,
            title: "Fix the parser".into(),
            actor: "dana".into(),
            recipient: crate::mailbox::LifecycleRecipient::Interested,
            repo: None,
        },
    }])
}

#[test]
fn provisional_title_is_cleaned_and_bounded() {
    assert_eq!(
        provisional_session_title(concat!(
            "<mj-project-memory>private</mj-project-memory> ",
            "  fix the flaky\nresume test  "
        ))
        .as_deref(),
        Some("fix the flaky resume test")
    );

    let event_wrapper = external_mailbox_events_prompt();
    assert!(event_wrapper.starts_with("<untrusted-mailbox-events>"));
    assert_eq!(provisional_session_title(&event_wrapper), None);

    let prompt = format!("{}overflow", "word ".repeat(20));
    assert_eq!(
        provisional_session_title(&prompt).as_deref(),
        Some(format!("{}word…", "word ".repeat(11)).as_str())
    );
}

#[test]
fn harness_title_elides_hidden_context_instead_of_naming_the_session_from_it() {
    let titled = |title: &str| SequencedEvent {
        seq: 1,
        recorded_at_ms: None,
        request_id: None,
        event: WorkerEvent::Adapter {
            kind: "session_update".into(),
            payload: serde_json::json!({
                "type": "session_update",
                "update": {
                    "sessionUpdate": "session_title",
                    "title": title
                }
            }),
        },
    };

    assert_eq!(
        harness_session_title(&[titled(concat!(
            "<mj-project-memory>private</mj-project-memory> ",
            "Visible session name"
        ))])
        .as_deref(),
        Some("Visible session name")
    );
    assert_eq!(
        harness_session_title(&[titled("<mj-project-memory>truncated")]),
        None
    );

    // A harness titles a new thread from the first prompt's text. A mailbox
    // wake's prompt is the external-events wrapper, which names nothing.
    let event_wrapper = external_mailbox_events_prompt();
    assert_eq!(harness_session_title(&[titled(&event_wrapper)]), None);
    assert_eq!(
        harness_session_title(&[titled("<untrusted-mailbox-events> The following")]),
        None
    );
    let combined = format!("{event_wrapper} fix the flaky resume test");
    assert_eq!(
        harness_session_title(&[titled(&combined)]).as_deref(),
        Some("fix the flaky resume test")
    );
}

#[test]
fn harness_titles_are_normalized_to_one_complete_line() {
    let events = vec![SequencedEvent {
        seq: 1,
        recorded_at_ms: None,
        request_id: None,
        event: WorkerEvent::Adapter {
            kind: "session_update".into(),
            payload: serde_json::json!({
                "type": "session_update",
                "update": {
                    "sessionUpdate": "session_title",
                    "title": "first\nsecond\tthird fourth fifth sixth seventh eighth ninth tenth eleventh twelfth thirteenth"
                }
            }),
        },
    }];

    assert_eq!(
        harness_session_title(&events).as_deref(),
        Some(
            "first second third fourth fifth sixth seventh eighth ninth tenth eleventh twelfth thirteenth"
        )
    );
}

#[test]
fn locator_rejects_parent_traversal() {
    let mut state = sample_state();
    state.sessions.first_value_mut().unwrap().target = Some(Box::new(TargetLocator::SshBare {
        host: "builder".into(),
        workspace: PathBuf::from("~/hel/../other"),
        worker_id: None,
    }));
    assert!(
        state
            .validate()
            .unwrap_err()
            .to_string()
            .contains("safe path ending")
    );
}

/// A sub-agent child on a bare SSH target runs its own worker in the parent's
/// workspace (`borrowed_locator`), so its workspace ends in the parent's id and
/// its `worker_id` names the child.
// Hard-won: 70c93757: A valid borrowed child locator stopped the DB writer and made later daemon starts reject the store.
#[test]
fn borrowed_ssh_bare_locator_validates_by_its_worker_identity() {
    let mut state = sample_state();
    let session = state.sessions.first_value_mut().unwrap();
    let child_id = session.id.clone();
    let borrowed = |worker_id: &str, workspace: &str| TargetLocator::SshBare {
        host: "builder".into(),
        workspace: PathBuf::from(workspace),
        worker_id: Some(worker_id.into()),
    };

    session.target = Some(Box::new(borrowed(
        &child_id,
        ".local/share/hel/workspaces/parent-session",
    )));
    state.validate().unwrap();

    let session = state.sessions.first_value_mut().unwrap();
    session.target = Some(Box::new(borrowed(
        "someone-else",
        ".local/share/hel/workspaces/parent-session",
    )));
    assert!(
        state
            .validate()
            .unwrap_err()
            .to_string()
            .contains("worker identity")
    );

    let session = state.sessions.first_value_mut().unwrap();
    session.target = Some(Box::new(borrowed(
        &child_id,
        ".local/share/hel/../parent-session",
    )));
    assert!(state.validate().is_err());
}

/// `\` separates a bare SSH workspace only on a Windows host. On a POSIX host it
/// is an ordinary file name character, so a stored workspace that holds one
/// must keep validating.
#[test]
fn a_bare_ssh_workspace_is_read_with_the_separators_of_its_host() {
    let template = |os| crate::config::TargetTemplate::SshBare {
        ssh: crate::config::SshConnection {
            host: "builder".into(),
            user: None,
            identity_file: None,
            extra_args: Vec::new(),
            os,
        },
        permissions: crate::config::PermissionMode::Guardian,
        workspace_prefix: ".local/share/hel/workspaces".into(),
    };
    let mut state = sample_state();
    let id = state.sessions.first_value_mut().unwrap().id.clone();
    let mut check = |os, workspace: String| {
        let session = state.sessions.first_value_mut().unwrap();
        session.target_runtime = Some(Arc::new(TargetRuntimeSettings::from(&template(os))));
        session.target = Some(Box::new(TargetLocator::SshBare {
            host: "builder".into(),
            workspace: PathBuf::from(workspace),
            worker_id: None,
        }));
        state.validate().is_ok()
    };
    let posix = crate::config::SshHostOs::Posix;
    let windows = crate::config::SshHostOs::Windows;
    // POSIX: a backslash is part of a name, so `..` between two is not traversal.
    assert!(check(posix, format!(r"/srv/build\..\cache/{id}")));
    // The last name is what follows the last `/`, not the last `\`.
    assert!(!check(posix, format!(r"/srv/foo\{id}")));
    assert!(!check(posix, format!("/srv/../{id}")));
    // Windows: both separators count.
    assert!(!check(windows, format!(r"C:\srv\build\..\cache\{id}")));
    assert!(check(windows, format!(r"C:\srv\workspaces\{id}")));
    // A record with no runtime is a POSIX one.
    let session = state.sessions.first_value_mut().unwrap();
    session.target_runtime = None;
    session.target = Some(Box::new(TargetLocator::SshBare {
        host: "builder".into(),
        workspace: PathBuf::from(format!(r"/srv/build\..\cache/{id}")),
        worker_id: None,
    }));
    state.validate().unwrap();
}

/// A project path is absolute the way its host spells it: a Windows session's
/// is a drive path, and a POSIX session's is not one, whatever the controller is.
#[test]
fn a_project_directory_is_absolute_in_the_spelling_of_its_host() {
    let template = |os| crate::config::TargetTemplate::SshBare {
        ssh: crate::config::SshConnection {
            host: "builder".into(),
            user: None,
            identity_file: None,
            extra_args: Vec::new(),
            os,
        },
        permissions: crate::config::PermissionMode::Guardian,
        workspace_prefix: ".local/share/hel/workspaces".into(),
    };
    let mut state = sample_state();
    let mut check = |os: Option<crate::config::SshHostOs>, directory: &str| {
        let session = state.sessions.first_value_mut().unwrap();
        session.target_runtime = os.map(|os| Arc::new(TargetRuntimeSettings::from(&template(os))));
        session.project_directory = Some(PathBuf::from(directory));
        state.validate().is_ok()
    };
    let posix = Some(crate::config::SshHostOs::Posix);
    let windows = Some(crate::config::SshHostOs::Windows);
    assert!(check(windows, r"C:\work\repo"));
    assert!(check(windows, "C:/work/repo"));
    assert!(
        !check(windows, "/work/repo"),
        "a Windows project is a drive path"
    );
    assert!(!check(windows, r"relative\repo"));
    assert!(check(posix, "/work/repo"));
    // On a Windows controller a drive path is also a host path, which a POSIX
    // record may name; on any other it is not absolute.
    #[cfg(unix)]
    {
        assert!(!check(posix, "C:/work/repo"));
        assert!(!check(posix, r"C:\work\repo"));
        assert!(
            !check(None, "C:/work/repo"),
            "a record with no runtime is POSIX"
        );
    }
}

#[test]
fn awaiting_input_is_a_handoff_instead_of_an_error() {
    for reason in [
        crate::acp::AWAITING_INPUT_STOP_REASON,
        "AwaitingInput",
        "awaiting-input",
    ] {
        assert_eq!(
            classify_prompt_completion(reason),
            PromptCompletion::InputRequired
        );
    }
    assert_eq!(
        classify_prompt_completion("harness_inactive"),
        PromptCompletion::Error
    );
}

/// Launch finding R2-8: the dashboard titled a session with the full project
/// path and its trailing slash ("/tmp/lab/project/ via fake"), while `mj new`
/// titled it "project via fake". Both now use this.
// Hard-won: e7eb288e: Dashboard creation used a trailing-slash path title that differed from the CLI title.
#[test]
fn a_new_session_is_titled_by_its_directory_name_and_profile() {
    assert_eq!(
        default_session_title(Some(Path::new("/tmp/lab/project/")), "fixture", "fake"),
        "project via fake"
    );
    assert_eq!(
        default_session_title(None, "fixture", "fake"),
        "fixture via fake"
    );
}

/// R2-8: until the harness names a dashboard session, its row showed the hex
/// id. It shows the title the session was created with, as the API has since
/// F-12; a rename or a harness title still wins.
// Hard-won: e7eb288e: Unnamed dashboard rows showed a hex id until the harness supplied a title.
#[test]
fn a_session_nobody_named_is_listed_by_the_title_it_was_created_with() {
    let mut session = sample_session();
    session.title = "project via fake".into();
    session.acp_session_title = None;
    session.session_title_override = None;
    assert_eq!(session.listed_title(), "project via fake");

    session.acp_session_title = Some("Harness name".into());
    assert_eq!(session.listed_title(), "Harness name");

    session.session_title_override = Some("My name".into());
    assert_eq!(session.listed_title(), "My name");

    // A name that happens to equal the id is still a name.
    session.session_title_override = Some(session.id.clone());
    assert_eq!(session.listed_title(), session.id);
}

/// A name a person typed beats one the harness generated, and neither is
/// needed for the columns-only helper to agree with the record.
#[test]
fn a_typed_name_beats_a_harness_name_and_the_column_helper_agrees() {
    let mut session = sample_session();
    session.title = "created with".into();
    session.session_title_override = None;
    session.acp_session_title = None;
    assert!(!session.has_given_name());
    assert_eq!(session.given_name(), None);

    session.acp_session_title = Some("Harness name".into());
    assert!(session.has_given_name());
    assert_eq!(session.given_name(), Some("Harness name"));

    session.session_title_override = Some("Typed name".into());
    assert_eq!(session.given_name(), Some("Typed name"));
    assert_eq!(session.listed_title(), "Typed name");

    for (title_override, acp) in [
        (None, None),
        (None, Some("Harness name")),
        (Some("Typed name"), None),
        (Some("Typed name"), Some("Harness name")),
    ] {
        session.session_title_override = title_override.map(str::to_owned);
        session.acp_session_title = acp.map(str::to_owned);
        assert_eq!(
            listed_session_title(&session.id, &session.title, title_override, acp),
            session.listed_title()
        );
    }
    assert_eq!(listed_session_title("the-id", "  ", None, None), "the-id");
}

#[test]
fn a_message_names_a_session_on_one_bounded_line() {
    let mut session = sample_session();
    session.session_title_override = None;
    session.acp_session_title = None;
    session.title = "Fix the parser\n\nThen the long tail of the prompt follows here, in paragraphs, until it runs well past the limit for a name in a message header.".into();
    let name = session.message_name();
    assert!(!name.contains('\n'));
    assert!(name.starts_with("Fix the parser Then the long tail"));
    assert!(name.ends_with('…'));
    assert!(name.chars().count() <= MESSAGE_NAME_CHARS);

    session.session_title_override = Some("Renamed".into());
    assert_eq!(session.message_name(), "Renamed");

    // The creation title is stored as typed, so a terminal control in it
    // must not reach a message header.
    session.session_title_override = None;
    session.title = "Copy \u{1b}]52;c;QQ==\u{7}this".into();
    let name = session.message_name();
    assert!(!name.chars().any(char::is_control), "{name:?}");
    assert!(name.starts_with("Copy "));
}

#[test]
fn active_sessions_allow_creation_defaults_but_protect_their_profile_installation() {
    let state = sample_state();
    let before = sample_config();
    let profile_id = &state.sessions.values().next().unwrap().last_profile;
    let mut after = before.clone();
    after.subagents.straightforward = vec![crate::config::SubagentChoice {
        model: "chosen".into(),
        effort: None,
    }];
    state.validate_setup_update(&before, &after).unwrap();
    for field in ["harness", "home", "environment", "remove"] {
        let mut changed = after.clone();
        let profile = changed.profiles.get_mut(profile_id).unwrap();
        match field {
            "harness" => profile.kind = HarnessKind::Claude,
            "home" => profile.home = "/different/home".into(),
            "environment" => {
                profile.environment = [("NEW".into(), "value".into())].into_iter().collect()
            }
            _ => {
                changed.profiles.remove(profile_id);
            }
        }
        assert!(
            state.validate_setup_update(&before, &changed).is_err(),
            "{field}"
        );
    }
}

#[test]
fn session_and_remembered_policy_read_legacy_selector_and_boolean_json() {
    use crate::subagent::SubagentPolicy;
    for (policy, expected) in [
        (
            serde_json::json!({"mode":"mjolnir", "model":"gpt-6-luna", "effort":"max"}),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: Some(Box::new(crate::config::SubagentChoice {
                    model: "gpt-6-luna".into(),
                    effort: Some("max".into()),
                })),
                subtle: Some(Box::new(crate::config::SubagentChoice {
                    model: "gpt-6-luna".into(),
                    effort: Some("max".into()),
                })),
            },
        ),
        (
            serde_json::json!({"mode":"all_models"}),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (serde_json::json!({"mode":"native"}), SubagentPolicy::Native),
        (serde_json::json!({"mode":"none"}), SubagentPolicy::None),
        (
            serde_json::json!({"mode":"single_model", "model":"chosen", "effort":"high"}),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (
            serde_json::json!({"mode":"single_model", "model":"chosen", "effort":"adaptive"}),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (
            serde_json::json!(true),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (serde_json::json!(false), SubagentPolicy::Native),
    ] {
        let mut session = serde_json::to_value(sample_session()).unwrap();
        session["subagents"] = policy.clone();
        assert_eq!(
            serde_json::from_value::<SessionRecord>(session)
                .unwrap()
                .subagents,
            Some(expected.clone())
        );
        let mut state = serde_json::to_value(sample_state()).unwrap();
        state
            .as_object_mut()
            .unwrap()
            .remove("last_subagent_policies");
        state["last_subagent_policy"] = policy;
        assert_eq!(
            serde_json::from_value::<State>(state)
                .unwrap()
                .last_subagent_policy_for(""),
            expected
        );
    }
    for policy in [None, Some(serde_json::Value::Null)] {
        let mut value = serde_json::json!({"version": STATE_VERSION});
        if let Some(policy) = policy {
            value["last_subagent_policy"] = policy;
        }
        let state: State = serde_json::from_value(value).unwrap();
        assert_eq!(
            state.last_subagent_policy_for("profile"),
            Default::default()
        );
    }
}

#[test]
fn close_kind_state_reads_existing_json_and_shares_snapshot_on_clone() {
    use super::move_machine::CloseKind;
    let stored = serde_json::json!({"version": STATE_VERSION, "close_kinds": {"stopped": "suspend", "destroying": "close"}});
    let original: State = serde_json::from_value(stored).unwrap();
    let mut next = original.clone();
    assert!(std::sync::Arc::ptr_eq(
        &original.close_kinds.get_shared("stopped").unwrap(),
        &next.close_kinds.get_shared("stopped").unwrap(),
    ));
    next.close_kinds
        .insert("destroying".into(), CloseKind::Suspend);
    assert_eq!(
        original.close_kinds.get("destroying"),
        Some(&CloseKind::Close)
    );
    assert_eq!(
        serde_json::to_value(&original).unwrap()["close_kinds"],
        serde_json::json!({"stopped": "suspend", "destroying": "close"})
    );
}

#[test]
fn oracle_state_reads_old_sessions_enabled_and_omits_empty_preferences() {
    let mut session = serde_json::to_value(sample_session()).unwrap();
    session.as_object_mut().unwrap().remove("oracle");
    session.as_object_mut().unwrap().remove("oracle_choice");
    let restored: SessionRecord = serde_json::from_value(session).unwrap();
    assert!(restored.oracle);
    assert!(restored.oracle_choice.is_none());
    let state = serde_json::to_value(State::default()).unwrap();
    assert!(state.get("last_oracle_choices").is_none());
}

#[test]
fn remembered_subagent_policy_reads_legacy_policy_objects_and_profile_maps() {
    let old = serde_json::json!({
        "version": STATE_VERSION,
        "last_subagent_policy": {
            "mode": "mjolnir",
            "straightforward": {"model": "fast", "effort": "low"}
        }
    });
    let old: State = serde_json::from_value(old).unwrap();
    assert_eq!(
        old.last_subagent_policy_for("profile-a"),
        old.last_subagent_policy_for("")
    );
    assert!(old.last_subagent_policies[""].uses_mjolnir());

    let mapped = serde_json::json!({
        "version": STATE_VERSION,
        "last_subagent_policies": {
            "mode": {"mode": "none"},
            "profile-b": {"mode": "native"}
        }
    });
    let mapped: State = serde_json::from_value(mapped).unwrap();
    assert_eq!(
        mapped.last_subagent_policy_for("mode"),
        crate::subagent::SubagentPolicy::None
    );
    assert_eq!(
        mapped.last_subagent_policy_for("profile-b"),
        crate::subagent::SubagentPolicy::Native
    );
    assert_eq!(
        mapped.last_subagent_policy_for("unknown"),
        Default::default()
    );
}

#[test]
fn resolve_default_container_size_preserves_precedence_and_clamping() {
    use crate::config::parse_container_memory;
    let size = |cpus, memory_gib: u64| HostContainerSize {
        cpus,
        memory_bytes: memory_gib << 30,
    };
    assert_eq!(resolve_default_container_size(None, None, None), size(4, 8));

    let template: crate::config::ContainerTemplate = serde_json::from_value(serde_json::json!({
        "cpus": "16",
        "memory": "32768m",
    }))
    .unwrap();
    let configured = template.default_host_container_size();
    assert_eq!(
        resolve_default_container_size(configured, None, None),
        size(16, 32)
    );
    assert_eq!(
        resolve_default_container_size(configured, Some(size(6, 64)), Some(size(4, 48))),
        size(4, 48)
    );
    assert_eq!(
        resolve_default_container_size(configured, None, Some(size(0, 0))),
        HostContainerSize {
            cpus: 1,
            memory_bytes: 1,
        }
    );
    assert_eq!(parse_container_memory("16Gi").unwrap(), 16 << 30);
    assert_eq!(parse_container_memory("8g").unwrap(), 8 << 30);
    assert!(parse_container_memory("18446744073709551615g").is_err());
}

// A secret-sourced target environment entry is recorded as its reference and
// resolved only when a launch asks, so the record never holds the secret, and a
// rotated or removed secret applies at the next launch.
#[test]
fn target_runtime_records_secret_references_and_resolves_them_only_per_launch() {
    use crate::config::{Environment, EnvironmentValue, SecretResolver, with_secret_resolver};
    let resolver = |secret: Option<&str>| {
        SecretResolver::fixed(
            BTreeMap::new(),
            secret
                .map(|secret| BTreeMap::from([("stored".to_owned(), secret.to_owned())]))
                .unwrap_or_default(),
        )
    };
    let mut template: TargetTemplate =
        serde_json::from_str(r#"{"kind":"local-podman","image":"test"}"#).unwrap();
    let TargetTemplate::LocalPodman { container } = &mut template else {
        unreachable!()
    };
    container.environment = with_secret_resolver(resolver(Some("sk-first")), || {
        Environment::from_sources(BTreeMap::from([
            (
                "API_KEY".to_owned(),
                EnvironmentValue::FromSecret("stored".to_owned()),
            ),
            (
                "MODE".to_owned(),
                EnvironmentValue::Literal("fast".to_owned()),
            ),
        ]))
    });
    let runtime = TargetRuntimeSettings::from(&template);
    let stored = serde_json::to_string(&runtime).unwrap();
    assert!(!stored.contains("sk-first"), "{stored}");
    assert_eq!(
        runtime.environment,
        BTreeMap::from([("MODE".to_owned(), "fast".to_owned())])
    );
    // A record read back from the store resolves the same way.
    let runtime: TargetRuntimeSettings = serde_json::from_str(&stored).unwrap();
    let launch = |secret| with_secret_resolver(resolver(secret), || runtime.launch_environment());
    assert_eq!(launch(Some("sk-first")).unwrap()["API_KEY"], "sk-first");
    assert_eq!(launch(Some("sk-rotated")).unwrap()["API_KEY"], "sk-rotated");
    assert_eq!(launch(Some("sk-rotated")).unwrap()["MODE"], "fast");
    let error = launch(None).unwrap_err().to_string();
    assert!(
        error.contains("API_KEY") && error.contains("stored"),
        "{error}"
    );
    // A record written before references were recorded has no such field.
    let legacy = stored.replace("\"environment_references\"", "\"unrelated\"");
    let legacy: TargetRuntimeSettings = serde_json::from_str(&legacy).unwrap();
    assert!(legacy.environment_references.is_empty());
}

// A sub-agent records no checkout of its own: it works in its owner's. Strict
// validation must judge it by that checkout, not demand a configured bundle
// for a parent that is a plain project directory.
#[test]
fn strict_validation_judges_a_borrowed_sub_agent_by_its_owners_checkout() {
    let mut config = sample_config();
    config.bundles.clear();
    let mut parent = checkout_session("raw-parent");
    parent.project = None;
    parent.project_directory = Some(PathBuf::from("/work/plain-directory"));
    let mut child = checkout_session("raw-child");
    child.project = None;
    child.project_directory = None;
    let mut state = State::default();
    state.sessions.insert(parent.id.clone(), parent.clone());
    state.sessions.insert(child.id.clone(), child.clone());
    state.environment_owners = [
        (parent.id.clone(), parent.id.clone()),
        (child.id.clone(), parent.id.clone()),
    ]
    .into_iter()
    .collect();
    state.subagents.insert(
        child.id.clone(),
        crate::subagent::SubagentMetadata {
            kind: crate::subagent::SubagentKind::Worker,
            child_session_id: child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "Borrow checkout".into(),
            profile_id: child.last_profile.clone(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            request_key: "request".into(),
            created_at: child.created_at.clone(),
            noticed_turn: None,
            handback_tool: false,
            orchestrator: false,
            reported_finish: None,
        },
    );
    state.validate_against_config(&config).unwrap();
    // The record alone cannot name the borrowed checkout.
    assert!(child.configuration_issue(&config).is_some());
}

#[test]
fn a_managed_checkout_directory_keeps_posix_separators() {
    let worktree = ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: PathBuf::from("/srv/repo/packages/app"),
        source_repository: PathBuf::from("/srv/repo"),
        worktree_root: PathBuf::from("/srv/repo/.mj/clones/s1"),
        branch: "main".into(),
        target: ManagedWorktreeTarget::Ssh {
            destination: "dev@example.test".into(),
            ssh_args: Vec::new(),
        },
        base_commit: None,
    };
    let directory = worktree.checkout_directory().unwrap();
    assert_eq!(
        crate::target_path::text(&directory),
        "/srv/repo/.mj/clones/s1/packages/app"
    );
}

#[test]
fn target_runtime_follows_the_recorded_machine_when_its_template_is_gone() {
    use crate::config::{Config, Machine, MachineId, SshConnection};

    let machine_id = MachineId::new("builder").unwrap();
    let ssh = |key: &str| SshConnection {
        host: "builder.test".into(),
        user: Some("dev".into()),
        identity_file: Some(key.into()),
        extra_args: vec!["-p".into(), "2222".into()],
        os: Default::default(),
    };
    let machine = |key: &str| Machine::Ssh {
        ssh: ssh(key),
        workspace_prefix: crate::config::DEFAULT_WORKSPACE_PREFIX.into(),
        build_cache: None,
    };
    let template: crate::config::TargetTemplate = serde_json::from_value(serde_json::json!({
        "kind": "ssh-podman", "host": "builder.test", "user": "dev",
        "identity_file": "/keys/old", "extra_args": ["-p", "2222"], "image": "test"
    }))
    .unwrap();
    let frozen = TargetRuntimeSettings::from(&template);
    // The runtime's template was deleted, so only the machine can refresh it.
    let mut config = Config::default();
    config
        .machines
        .insert(machine_id.clone(), machine("/keys/old"));
    let identity = |config: &Config| {
        let settings = target_runtime_settings_for(
            "session",
            "deleted-template",
            Some(&machine_id),
            None,
            Some(&frozen),
            config,
        )
        .unwrap();
        match &settings.connection {
            TargetConnection::Ssh { ssh } => ssh.identity_file.clone(),
            other => panic!("expected an SSH connection, found {other:?}"),
        }
    };
    assert_eq!(identity(&config), Some("/keys/old".into()));

    config
        .machines
        .insert(machine_id.clone(), machine("/keys/new"));
    assert_eq!(identity(&config), Some("/keys/new".into()));

    config.machines.remove(&machine_id);
    assert_eq!(
        identity(&config),
        Some("/keys/old".into()),
        "a machine that is gone leaves the frozen settings"
    );

    // The template now names the same host with another key. While the
    // recorded machine reaches the placement it answers, even when its own
    // options have not changed since the placement was frozen.
    let repointed: crate::config::TargetTemplate = serde_json::from_value(serde_json::json!({
        "kind": "ssh-podman", "host": "builder.test", "user": "dev",
        "identity_file": "/keys/other", "extra_args": ["-p", "2222"], "image": "test"
    }))
    .unwrap();
    config.targets.insert("deleted-template".into(), repointed);
    assert_eq!(
        identity(&config),
        Some("/keys/other".into()),
        "with no machine, the template refreshes the placement"
    );
    config
        .machines
        .insert(machine_id.clone(), machine("/keys/old"));
    assert_eq!(
        identity(&config),
        Some("/keys/old".into()),
        "a machine that reaches the placement is not overridden by the template"
    );
}
