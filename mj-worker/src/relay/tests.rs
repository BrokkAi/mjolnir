use std::sync::{Arc, Mutex};

use mj_core::config::HarnessKind;

use super::background::{CLAUDE_STOP_ACKNOWLEDGEMENT_PREFIX, agent_chunk_text};
use super::*;

fn initial_fifo_commands() -> Vec<mj_core::worker_launch::InitialWorkerCommand> {
    [
        ("initial-model", set_config("model", "chosen-model"), false),
        ("initial-effort", set_config("effort", "medium"), false),
        ("initial-fast-mode", set_config("fast-mode", "on"), true),
        (
            "initial-brief",
            prompt("Original task and constraints."),
            false,
        ),
    ]
    .into_iter()
    .map(
        |(id, command, optional)| mj_core::worker_launch::InitialWorkerCommand {
            command_id: id.into(),
            command,
            optional,
        },
    )
    .collect()
}

// Hard-won: 6f0f854: a legacy receipt evicted before /clear allowed startup replay at upgrade.
#[test]
fn startup_upgrade_uses_lifetime_prompt_watermark_after_pruning_and_clear() {
    legacy_startup_with_pruned_receipt(true, false, false);
}

// Hard-won: 6f0f854: pre-watermark native use must still prove startup was seeded.
#[test]
fn startup_upgrade_preserves_pre_watermark_native_use_without_a_receipt() {
    legacy_startup_with_pruned_receipt(false, true, false);
}

// Hard-won: 9a72411: a pruned removal receipt was displayed as delivery of a legacy brief.
#[test]
fn startup_upgrade_does_not_display_a_removed_brief_after_its_receipt_is_pruned() {
    legacy_startup_with_pruned_receipt(false, false, true);
}

fn legacy_startup_with_pruned_receipt(clear: bool, omit_watermark: bool, removed: bool) {
    let temp = tempfile::tempdir().unwrap();
    let commands = vec![mj_core::worker_launch::InitialWorkerCommand {
        command_id: "original-brief".into(),
        command: prompt("original task"),
        optional: false,
    }];
    let mut relay = DurableRelay::open_for_harness(
        temp.path(),
        SESSION,
        "old",
        HarnessKind::Codex,
        if removed { &[] } else { &commands },
    )
    .unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Codex);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "old-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    if removed {
        submit_relay(&mut relay, "blocking-prompt", prompt("already running"));
        relay.claim_pending_commands(true).unwrap();
        relay.initial_commands = commands.clone();
        relay.seed_initial_commands().unwrap();
        submit_relay(
            &mut relay,
            "remove-original",
            RelayCommand::RemoveQueuedPrompt {
                queued_command_id: "original-brief".into(),
            },
        );
        assert_eq!(
            relay.snapshot.handled_commands["original-brief"]
                .failure
                .as_deref(),
            Some("queued command was removed")
        );
        finish_prompt(&mut relay, "blocking-prompt");
    } else {
        relay.claim_pending_commands(true).unwrap();
        finish_prompt(&mut relay, "original-brief");
    }
    submit_relay(&mut relay, "later-prompt", prompt("later"));
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "later-prompt");
    // Emulate legacy retention, before startup owners were registered.
    relay.snapshot.initial_command_ids.clear();
    for index in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
        submit_relay(
            &mut relay,
            &format!("later-command-{index}"),
            RelayCommand::RecordNotice {
                text: "later".into(),
            },
        );
    }
    let acknowledged = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "prune-old-startup", acknowledged);
    relay.flush_for_clean_shutdown().unwrap();
    assert!(
        !relay
            .snapshot
            .handled_commands
            .contains_key("original-brief")
    );
    if clear {
        submit_relay(&mut relay, "clear-context", RelayCommand::ClearContext);
        relay.claim_pending_commands(true).unwrap();
        relay
            .record_command_completed(
                "clear-context",
                RelayCommandOutcome::ContextCleared {
                    native_session_id: "cleared-thread".into(),
                    memory: None,
                },
            )
            .unwrap();
        assert!(!relay.snapshot.native_session_used);
    } else {
        assert!(relay.snapshot.native_session_used);
    }
    let frontier = relay.latest_ordinal();
    relay.persist_snapshot().unwrap();
    crate::relay::test_support::export_legacy_root(relay);
    let path = temp.path().join(RELAY_STATE_FILE);
    let mut saved: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    saved["format_version"] = serde_json::json!(27);
    // Legacy collection pruned only after a checkpoint covered this ACK.
    saved["recovery_floor_ordinal"] = saved["acknowledged_through"].clone();
    saved["recovery_floor_digest"] = saved["acknowledged_digest"].clone();
    saved.as_object_mut().unwrap().remove("initial_command_ids");
    saved.as_object_mut().unwrap().remove("native_use_evidence");
    if omit_watermark {
        saved
            .as_object_mut()
            .unwrap()
            .remove("latest_prompt_accepted_ordinal");
    }
    fs::write(&path, serde_json::to_vec(&saved).unwrap()).unwrap();
    for _ in 0..2 {
        let mut relay = DurableRelay::open_for_harness(
            temp.path(),
            SESSION,
            "new",
            HarnessKind::Codex,
            &commands,
        )
        .unwrap();
        assert_eq!(relay.latest_ordinal(), frontier);
        assert!(
            relay
                .snapshot
                .initial_command_ids
                .contains("original-brief")
        );
        assert!(
            !relay
                .snapshot
                .handled_commands
                .contains_key("original-brief")
        );
        let cut = relay.live_session_baseline().unwrap();
        // Missing legacy receipts prove neither completion nor removal. The
        // startup pin prevents replay without inventing a delivered user row.
        assert!(cut.delivered_initial_prompts.is_empty());
        assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    }
}

// Hard-won: 6f0f854: a partially accepted selector prefix must not consume the unsubmitted brief.
#[test]
fn startup_upgrade_completes_one_of_two_accepted_commands_exactly_once() {
    let temp = tempfile::tempdir().unwrap();
    let commands = vec![
        mj_core::worker_launch::InitialWorkerCommand {
            command_id: "initial-model".into(),
            command: set_config("model", "chosen"),
            optional: false,
        },
        mj_core::worker_launch::InitialWorkerCommand {
            command_id: "initial-brief".into(),
            command: prompt("owed task"),
            optional: false,
        },
    ];
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    let accepted = submit_relay(&mut relay, "initial-model", commands[0].command.clone());
    assert!(relay.snapshot.latest_prompt_accepted_ordinal.is_none());
    relay.persist_snapshot().unwrap();
    crate::relay::test_support::export_legacy_root(relay);
    let path = temp.path().join(RELAY_STATE_FILE);
    let mut saved: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    saved["format_version"] = serde_json::json!(27);
    saved.as_object_mut().unwrap().remove("initial_command_ids");
    fs::write(&path, serde_json::to_vec(&saved).unwrap()).unwrap();
    let relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "new", HarnessKind::Codex, &commands)
            .unwrap();
    assert_eq!(
        relay.snapshot.handled_commands["initial-model"].accepted_ordinal,
        accepted
    );
    assert!(
        relay
            .snapshot
            .handled_commands
            .contains_key("initial-brief")
    );
    let frontier = relay.latest_ordinal();
    drop(relay);
    let relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "new", HarnessKind::Codex, &commands)
            .unwrap();
    assert_eq!(relay.latest_ordinal(), frontier);
    assert_eq!(
        relay
            .snapshot
            .queued_prompts
            .iter()
            .filter(|queued| queued.command_id == "initial-brief")
            .count(),
        1
    );
}

// Hard-won: 92ab7be: clearing context and pruning receipts replayed the original child assignment.
#[test]
fn initial_brief_is_not_reseeded_after_clear_and_ack_pruning() {
    let temp = tempfile::tempdir().unwrap();
    let commands = vec![mj_core::worker_launch::InitialWorkerCommand {
        command_id: "original-brief".into(),
        command: prompt("original assignment"),
        optional: false,
    }];
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Codex);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "original-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "original-brief");
    // The latest-turn owner must not accidentally protect the startup receipt.
    submit_relay(&mut relay, "followup-prompt", prompt("later user request"));
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "followup-prompt");
    submit_relay(&mut relay, "clear-context", RelayCommand::ClearContext);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "clear-context",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "empty-after-clear".into(),
                memory: None,
            },
        )
        .unwrap();
    assert!(!relay.snapshot.native_session_used);
    for index in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
        submit_relay(
            &mut relay,
            &format!("later-command-{index}"),
            RelayCommand::RecordNotice {
                text: "later".into(),
            },
        );
    }
    let latest = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "ack-after-clear", latest);
    relay.flush_for_clean_shutdown().unwrap();
    assert!(
        !relay
            .snapshot
            .handled_commands
            .contains_key("later-command-0")
    );
    drop(relay);
    let mut checkpoint_only =
        DurableRelay::open_for_checkpoint(temp.path(), SESSION, "test").unwrap();
    acknowledge_relay(&mut checkpoint_only, "checkpoint-only-ack", latest);
    assert!(
        checkpoint_only
            .snapshot
            .handled_commands
            .contains_key("original-brief")
    );
    drop(checkpoint_only);
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .unwrap();
    assert_eq!(relay.latest_ordinal(), latest);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
}

// Hard-won: #1394: a mailbox wake ran between startup selectors without the child's original brief.
#[test]
fn initial_fifo_completes_a_crashed_prefix_and_keeps_mail_after_the_brief() {
    let temp = tempfile::tempdir().unwrap();
    let commands = initial_fifo_commands();
    // Crash halfway through initialization, before any endpoint is published.
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let model_ordinal = submit_relay(
        &mut relay,
        &commands[0].command_id,
        commands[0].command.clone(),
    );
    drop(relay);
    let relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .unwrap();
    assert_eq!(
        relay.snapshot.handled_commands["initial-model"].accepted_ordinal,
        model_ordinal
    );
    let brief_ordinal = relay.snapshot.handled_commands["initial-brief"].accepted_ordinal;
    drop(relay);
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .unwrap();
    assert_eq!(
        relay.snapshot.handled_commands["initial-brief"].accepted_ordinal,
        brief_ordinal
    );
    submit_relay(
        &mut relay,
        "early-addendum",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("early-addendum", true),
        },
    );
    for expected in ["initial-model", "initial-effort", "initial-fast-mode"] {
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1, "{claimed:?}");
        assert_eq!(claimed[0].command_id, expected);
        assert!(relay.snapshot.active_prompt.is_none());
        if expected == "initial-fast-mode" {
            relay
                .record_command_rejected(
                    expected,
                    mj_core::event_outcome::OutcomeReason::CommandFailed,
                    "fast mode is not offered",
                )
                .unwrap();
        } else {
            relay
                .record_command_completed(expected, RelayCommandOutcome::Configured)
                .unwrap();
        }
    }
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1, "{claimed:?}");
    assert_eq!(claimed[0].command_id, "initial-brief");
    assert_eq!(claimed[0].command, commands.last().unwrap().command);
    assert!(
        claimed[0]
            .hidden_prompt_context
            .as_deref()
            .unwrap()
            .contains("early-addendum")
    );
    assert!(relay.snapshot.pending_mailbox_events.is_empty());
    // Once the brief ran, a normal turn interruption must not make it an
    // initialization failure or cause it to be seeded again on recovery.
    relay
        .record_command_interrupted(
            "initial-brief",
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "worker stopped during its first turn",
        )
        .unwrap();
    drop(relay);
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let recovery = relay.claim_pending_commands(true).unwrap();
    assert_eq!(recovery.len(), 1);
    assert_eq!(
        recovery[0].command_id,
        super::commands::restart_continuation_id("initial-brief")
    );
    let blocks = recovery[0]
        .command
        .prompt_blocks_for_command(&recovery[0].command_id)
        .unwrap();
    assert_eq!(blocks.len(), 1);
    assert!(
        matches!(&blocks[0], ContentBlock::Text(note) if note.text.starts_with("[HARNESS NOTE: interrupted turn recovery]"))
    );
    assert_eq!(
        relay.snapshot.handled_commands["initial-brief"].accepted_ordinal,
        brief_ordinal
    );
}

#[test]
fn initial_fifo_does_not_release_the_brief_after_required_configuration_fails() {
    let temp = tempfile::tempdir().unwrap();
    let commands = initial_fifo_commands();
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed[0].command_id, "initial-model");
    let error = relay
        .record_command_rejected(
            "initial-model",
            mj_core::event_outcome::OutcomeReason::CommandFailed,
            "provider refused the selected model",
        )
        .unwrap_err();
    assert!(
        error
            .to_string()
            .contains("provider refused the selected model")
    );
    assert_eq!(
        relay.snapshot.dispatches["initial-brief"].state,
        RelayDispatchState::Queued
    );
    drop(relay);
    let error =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &commands)
            .err()
            .expect("failed startup must not run the brief after restart");
    assert!(
        error
            .to_string()
            .contains("provider refused the selected model")
    );
    // Checkpoint recovery still owns and can preserve this failed worker's data.
    DurableRelay::open_for_checkpoint_with_initial_commands(
        temp.path(),
        SESSION,
        "test",
        &commands,
    )
    .unwrap();
}

#[test]
fn idle_upgrade_reservation_defers_without_delaying_steering() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    submit_relay(&mut relay, "running-command", prompt("work"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "next-command", prompt("change direction"));
    let before = relay.operational_state().latest_ordinal;
    let response = relay.handle(relay_request(
        "reserve",
        RelayRequest::ReserveIdle {
            command_id: "upgrade-command".into(),
        },
    ));
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::IdleReservation { ordinal: None }
        }
    ));
    assert_eq!(relay.operational_state().latest_ordinal, before);
    assert!(relay.operational_state().checkpoint_barrier.is_none());
    submit_relay(
        &mut relay,
        "steer-command",
        RelayCommand::Steer {
            active_prompt_id: "running-command".into(),
            queued_prompt_id: "next-command".into(),
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "steer-command");
    assert_eq!(
        claimed[0]
            .steering_prompt
            .as_ref()
            .unwrap()
            .queued_command_id,
        "next-command"
    );
}

#[test]
fn idle_upgrade_reservation_is_idempotent_and_disconnect_releases_queued_work() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let reserve = RelayRequest::ReserveIdle {
        command_id: "upgrade-command".into(),
    };
    let response = relay.handle(relay_request("reserve", reserve.clone()));
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::IdleReservation {
            ordinal: Some(first),
        },
    } = response.body
    else {
        panic!("idle worker refused reservation: {:?}", response.body);
    };
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    relay.record_checkpoint_ready("upgrade-command").unwrap();
    let response = relay.handle(relay_request("retry", reserve));
    assert!(matches!(response.body, RelayResponseBody::Ok {
        payload: RelayResponsePayload::IdleReservation { ordinal: Some(ordinal) }
    } if ordinal == first));
    submit_relay(&mut relay, "after-command", prompt("next turn"));
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .cancel_checkpoint_barrier_on_disconnect("upgrade-command")
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "after-command");
}

#[test]
fn classifier_input_handoff_preserves_running_children_and_stop_controls() {
    use mj_core::native_agent::{NativeAgentCapabilities, NativeAgentEvent, NativeAgentState};
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
    submit_relay(
        &mut relay,
        "approval",
        prompt("Prepare deployment while analyzing the heap independently."),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_observation(RelayObservation::NativeAgent {
            event: NativeAgentEvent::Spawned {
                session_id: "heap".into(),
                parent_session_id: None,
                name: "heap".into(),
                task: "Independent heap analysis".into(),
                capabilities: NativeAgentCapabilities {
                    cancel: true,
                    close: false,
                },
            },
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::NativeAgent {
            event: NativeAgentEvent::State {
                session_id: "heap".into(),
                state: NativeAgentState::Running,
            },
        })
        .unwrap();
    relay
        .set_air_tasks(vec![air_task("build", "Independent build")])
        .unwrap();
    relay
        .air_task_changed(
            "root".into(),
            crate::acp::AirTaskUpdate::Changed {
                task_id: "build".into(),
                description: None,
                can_stop: Some(true),
            },
        )
        .unwrap();
    let before = relay.operational_state();
    assert_eq!(before.native_agent_count, 1);
    relay
        .record_command_completed(
            "approval",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: mj_core::acp::AWAITING_INPUT_STOP_REASON.into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let after = relay.operational_state();
    assert!(after.activity_state().is_idle(), "{after:?}");
    assert_eq!(after.native_agents, before.native_agents);
    assert_eq!(after.native_agent_count, 1);
    assert_eq!(after.background_commands, before.background_commands);
    assert!(
        relay
            .background_task_stop_target("native-agent:heap")
            .is_ok()
    );
    assert!(
        relay
            .background_task_stop_target("air:4:root:build")
            .is_ok()
    );
    assert!(!after.is_quiet());
    assert!(relay.pending_replied_verdict().is_none());
    // Repeated child output must not undo the accepted parent handoff.
    relay.record_observation(RelayObservation::NativeAgent { event: NativeAgentEvent::Update {
        session_id: "heap".into(), update: Box::new(serde_json::from_value(serde_json::json!({
            "sessionUpdate":"agent_message_chunk", "content":{"type":"text", "text":"Still analyzing."}
        })).unwrap()),
    }}).unwrap();
    assert!(relay.operational_state().activity_state().is_idle());
}

#[test]
fn inferred_finished_handoff_marks_the_tracked_turn_idle() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    submit_relay(
        &mut relay,
        "finished-prompt",
        prompt("Finish the implementation."),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "finished-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: mj_core::acp::INFERRED_FINISHED_STOP_REASON.into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    assert!(relay.operational_state().activity_state().is_idle());
}

#[test]
fn running_turn_context_tracks_durable_authorization_updates() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let turn_context = relay.turn_context();
    submit_relay(
        &mut relay,
        "authorization-prompt",
        prompt("Finish the report and include the test results."),
    );
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let authorization = turn_context.authorization_context().unwrap();
    assert_eq!(authorization.messages.len(), 1);
    assert_eq!(authorization.messages[0].role, "user");
    assert_eq!(
        authorization.messages[0].text,
        "Finish the report and include the test results."
    );

    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk",
                "content":{"type":"text", "text":"The report is complete."}
            }))
            .unwrap(),
        )
        .unwrap();
    relay.flush_pending_text_chunk().unwrap();
    let authorization = turn_context.authorization_context().unwrap();
    assert_eq!(authorization.messages.last().unwrap().role, "assistant");
    assert_eq!(
        authorization.messages.last().unwrap().text,
        "The report is complete."
    );
}

#[test]
fn native_replay_does_not_publish_provisional_work_or_lose_retained_agents() {
    use mj_core::native_agent::{NativeAgentEvent, NativeAgentState};
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let spawn = |id: &str| NativeAgentEvent::Spawned {
        session_id: id.into(),
        parent_session_id: None,
        name: id.into(),
        task: "task".into(),
        capabilities: Default::default(),
    };
    for event in [
        spawn("retained"),
        NativeAgentEvent::State {
            session_id: "retained".into(),
            state: NativeAgentState::Completed,
        },
        NativeAgentEvent::ReplayBegin,
        spawn("replayed"),
    ] {
        relay
            .record_observation(RelayObservation::NativeAgent { event })
            .unwrap();
    }
    assert_eq!(relay.operational_state().native_agent_count, 0);
    assert_eq!(relay.operational_state().native_agents.len(), 1);
    relay
        .record_observation(RelayObservation::NativeAgent {
            event: NativeAgentEvent::ReplayCommit,
        })
        .unwrap();
    assert_eq!(relay.operational_state().native_agents.len(), 2);
    assert_eq!(relay.operational_state().native_agent_count, 0);
    relay
        .record_observation(RelayObservation::NativeAgent {
            event: NativeAgentEvent::Disconnected,
        })
        .unwrap();
    assert_eq!(relay.operational_state().native_agent_count, 0);
}

/// Replays the journal through the daemon-style steering projection and
/// requires it to match the worker-owned snapshot at every event.
fn assert_steering_projection_matches(relay: &DurableRelay) {
    let events = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let mut replayed = RelaySnapshot::new(SESSION.into());
    let mut projected = None;
    for event in &events {
        if let Some(stateful) = event.observation.stateful() {
            replayed
                .apply_stateful_observation(
                    stateful,
                    event.ordinal,
                    event.recorded_at_ms,
                    &event.digest,
                )
                .unwrap();
        }
        replayed.advance_frontier(event.ordinal, event.digest.clone());
        if let Some(transition) = SteeringEvent::of(event) {
            transition.apply(&mut projected);
        }
        let queued: Vec<String> = replayed
            .queued_prompts
            .iter()
            .map(|queued| queued.command_id.clone())
            .collect();
        SteeringEvent::finalize(&mut projected, &queued);
        assert_eq!(
            projected, replayed.steering,
            "steering projection diverged at ordinal {}",
            event.ordinal
        );
    }
}

#[test]
fn uncertain_steering_survives_restart_and_requires_explicit_retry() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "prompt-first",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("first")],
        },
    );
    relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut relay,
        "prompt-queued",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("next")],
        },
    );
    let steer = RelayCommand::Steer {
        active_prompt_id: "prompt-first".into(),
        queued_prompt_id: "prompt-queued".into(),
    };
    submit_relay(&mut relay, "steer-first", steer.clone());
    assert!(
        relay
            .submit_command("steer-repeat", steer)
            .unwrap()
            .is_err()
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert!(relay.snapshot.checkpoint_barrier.is_none());
    assert_eq!(
        claimed[0]
            .steering_prompt
            .as_ref()
            .unwrap()
            .queued_command_id,
        "prompt-queued"
    );
    submit_relay(
        &mut relay,
        "checkpoint-earlier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    relay
        .record_command_interrupted(
            "steer-first",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "connection lost",
        )
        .unwrap();
    relay
        .record_command_interrupted(
            "prompt-first",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "harness restarted",
        )
        .unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let legacy: RelayCommand = serde_json::from_value(
        serde_json::json!({"type":"begin_checkpoint", "data": {"reason": null}}),
    )
    .unwrap();
    assert_eq!(
        legacy.minimum_protocol(),
        mj_core::relay::RELAY_MIN_PROTOCOL_VERSION
    );
    assert!(
        relay
            .submit_command("checkpoint-legacy", legacy)
            .unwrap()
            .is_err()
    );
    assert!(
        relay
            .submit_command(
                "checkpoint-held",
                RelayCommand::BeginCheckpoint {
                    reason: None,
                    preserves_uncertain_steering: false
                }
            )
            .unwrap()
            .is_err()
    );
    submit_relay(
        &mut relay,
        "prompt-behind",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("behind")],
        },
    );
    assert_eq!(relay.operational_state().facts().queued_commands, 0);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        mj_core::relay::SteeringStatus::Unconfirmed
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let capable = RelayCommand::BeginCheckpoint {
        reason: None,
        preserves_uncertain_steering: true,
    };
    assert_eq!(
        capable.minimum_protocol(),
        mj_core::relay::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL
    );
    submit_relay(&mut relay, "checkpoint-capable", capable);
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "checkpoint-capable"
    );
    relay.record_checkpoint_ready("checkpoint-capable").unwrap();
    submit_release(&mut relay, "release-capable", "checkpoint-capable");
    submit_relay(
        &mut relay,
        "resolve-steering",
        RelayCommand::ResolveSteering {
            steering_id: "steer-first".into(),
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "prompt-queued");
    assert_steering_projection_matches(&relay);
}

#[test]
fn steering_projection_matches_the_snapshot_when_a_steer_is_applied_or_returned() {
    for (outcome, expected) in [
        ("applied", SteeringStatus::Applied),
        ("returned", SteeringStatus::Resolved),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(&mut relay, "prompt-first", prompt("first"));
        relay.claim_pending_commands(true).unwrap();
        submit_relay(&mut relay, "prompt-queued", prompt("queued"));
        submit_relay(
            &mut relay,
            "steer-first",
            RelayCommand::Steer {
                active_prompt_id: "prompt-first".into(),
                queued_prompt_id: "prompt-queued".into(),
            },
        );
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        let completed = if outcome == "applied" {
            RelayCommandOutcome::Steered {
                queued_command_id: "prompt-queued".into(),
            }
        } else {
            RelayCommandOutcome::SteeringReturned {
                queued_command_id: "prompt-queued".into(),
            }
        };
        relay
            .record_command_completed("steer-first", completed)
            .unwrap();
        assert_eq!(
            relay
                .snapshot
                .steering
                .as_ref()
                .map(|steering| steering.status),
            Some(expected),
            "{outcome}"
        );
        assert_steering_projection_matches(&relay);
    }
}

#[test]
fn archive_seed_keeps_uncertain_steering_until_explicit_retry() {
    let temp = tempfile::tempdir().unwrap();
    let seed = serde_json::json!({
        "event_frontier": 0,
        "event_frontier_digest": RELAY_EVENT_GENESIS_DIGEST,
        "queued_prompts": [{"command_id":"prompt-queued", "queued_at_ms": 1, "content":[{"type":"text", "text":"next"}]}],
        "uncertain_steering": {"command_id":"steer-first", "active_prompt_id":"prompt-first", "queued_prompt_id":"prompt-queued", "message":"connection lost"}
    });
    fs::write(
        mj_core::relay::restored_relay_seed_path(temp.path()),
        serde_json::to_vec(&seed).unwrap(),
    )
    .unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        mj_core::relay::SteeringStatus::Unconfirmed
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    submit_relay(
        &mut relay,
        "resolve-steering",
        RelayCommand::ResolveSteering {
            steering_id: "steer-first".into(),
        },
    );
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "prompt-queued"
    );
    let second = tempfile::tempdir().unwrap();
    fs::write(
        mj_core::relay::restored_relay_seed_path(second.path()),
        serde_json::to_vec(&seed).unwrap(),
    )
    .unwrap();
    let mut relay = DurableRelay::open(second.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "remove-queued",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: "prompt-queued".into(),
        },
    );
    assert!(relay.operational_state().queued_prompts.is_empty());
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        mj_core::relay::SteeringStatus::Resolved
    );
}

/// A relay whose bridge advertises steering, with `prompt-first` running.
fn relay_steering_automatically(root: &std::path::Path) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION, "test").unwrap();
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    submit_relay(
        &mut relay,
        "prompt-first",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("first")],
        },
    );
    relay.claim_pending_commands(true).unwrap();
    relay
}

fn running_claude_turn(root: &std::path::Path, hook_available: bool) -> DurableRelay {
    let mut relay =
        DurableRelay::open_for_harness(root, SESSION, "test", HarnessKind::Claude, &[]).unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Claude);
    relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    relay.set_steering_delivery_mode(HarnessKind::Claude, hook_available);
    submit_relay(
        &mut relay,
        "prompt-first",
        prompt("Work on the first request."),
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "prompt-first");
    relay
}

fn queue_prompt(relay: &mut DurableRelay, command_id: &str, text: &str) {
    submit_relay(
        relay,
        command_id,
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from(text)],
        },
    );
}

fn claimed_steer_of(claimed: &[ClaimedRelayCommand], queued: &str) -> String {
    let [steer] = claimed else {
        panic!("expected one automatic steer, got {claimed:?}");
    };
    assert!(steer.command_id.starts_with("auto-steer-"));
    assert!(matches!(
        &steer.command,
        RelayCommand::Steer { active_prompt_id, queued_prompt_id }
            if active_prompt_id == "prompt-first" && queued_prompt_id == queued
    ));
    assert_eq!(
        steer.steering_prompt.as_ref().unwrap().queued_command_id,
        queued
    );
    steer.command_id.clone()
}

#[test]
fn queued_prompts_are_steered_into_the_running_turn_one_at_a_time() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    queue_prompt(&mut relay, "prompt-second", "also this");
    let steer = claimed_steer_of(
        &relay.claim_pending_commands(true).unwrap(),
        "prompt-second",
    );
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        mj_core::relay::SteeringStatus::Pending
    );

    queue_prompt(&mut relay, "prompt-third", "and this");
    assert!(
        relay.claim_pending_commands(true).unwrap().is_empty(),
        "a second steer waits for the first to settle"
    );

    relay
        .record_command_completed(
            &steer,
            RelayCommandOutcome::Steered {
                queued_command_id: "prompt-second".into(),
            },
        )
        .unwrap();
    claimed_steer_of(&relay.claim_pending_commands(true).unwrap(), "prompt-third");
}

#[test]
fn automatic_steering_stops_for_a_turn_that_returned_a_steer() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    queue_prompt(&mut relay, "prompt-second", "also this");
    let steer = claimed_steer_of(
        &relay.claim_pending_commands(true).unwrap(),
        "prompt-second",
    );
    relay
        .record_command_completed(
            &steer,
            RelayCommandOutcome::SteeringReturned {
                queued_command_id: "prompt-second".into(),
            },
        )
        .unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    // The returned prompt runs as the next turn.
    relay
        .record_command_completed(
            "prompt-first",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "prompt-second");
}

#[test]
fn antigravity_automatic_steering_waits_for_elicitation_resolution() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    relay.set_turn_verdict_harness(HarnessKind::Antigravity);
    relay.steering_delivery_mode = SteeringDeliveryMode::AcpWithMailbox;
    let question = mj_core::elicitation::ElicitationRequest::from_acp_params("question", serde_json::json!({
        "mode":"form", "sessionId":SESSION, "message":"Which option?", "requestedSchema":{"type":"object","properties":{}}
    })).unwrap();
    relay
        .record_observation(RelayObservation::ElicitationRequested { request: question })
        .unwrap();
    queue_prompt(&mut relay, "prompt-second", "also this");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .record_observation(RelayObservation::ElicitationResolved {
            elicitation_id: "question".into(),
            action: "accept".into(),
            reply: None,
            answers: None,
            permission_decision: None,
        })
        .unwrap();
    claimed_steer_of(
        &relay.claim_pending_commands(true).unwrap(),
        "prompt-second",
    );
}

#[test]
fn acp_mailbox_owns_active_prompt_but_hook_drains_autonomous_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Dsh, &[])
            .unwrap();
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    queue_prompt(&mut relay, "prompt-first", "work");
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let event = mailbox_fixture_event("mailbox", true);
    submit_relay(
        &mut relay,
        "mailbox-command",
        RelayCommand::DeliverMailboxEvent { event },
    );
    assert_eq!(drain_mailbox_for_test(&mut relay, "active-hook").1, 0);
    finish_prompt(&mut relay, "prompt-first");
    assert_eq!(drain_mailbox_for_test(&mut relay, "autonomous-hook").1, 1);
}

#[test]
fn antigravity_autonomous_mailbox_lease_blocks_waking_steer_until_ack() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Antigravity, &[])
            .unwrap();
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    queue_prompt(&mut relay, "prompt-first", "work");
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    submit_relay(
        &mut relay,
        "first-mail",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("first", false),
        },
    );
    let (_, count, lease) = request_mailbox_drain_for_test(&mut relay, "active");
    assert_eq!(count, 1);
    let lease = lease.unwrap();
    submit_relay(
        &mut relay,
        "second-mail",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("second", true),
        },
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert_eq!(drain_mailbox_for_test(&mut relay, "waking-hook").1, 0);
    relay.ack_mailbox(&lease).unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert!(matches!(claimed.as_slice(), [command] if command.steering_prompt.is_some()));
}

// Hard-won: #1473: DSH held ready oracle answers until the lead's hours-long turn ended.
#[test]
fn dsh_mailbox_uses_durable_steering_and_keeps_returned_input_queued() {
    exercise_mailbox_steering(HarnessKind::Dsh);
}

#[test]
fn antigravity_mailbox_uses_durable_steering_and_keeps_returned_input_queued() {
    exercise_mailbox_steering(HarnessKind::Antigravity);
}

fn exercise_mailbox_steering(harness: HarnessKind) {
    for returned in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay =
            DurableRelay::open_for_harness(temp.path(), SESSION, "test", harness, &[]).unwrap();
        relay.set_steering_supported(Some(true));
        relay.set_automatic_steering(true);
        queue_prompt(&mut relay, "prompt-first", "work continues");
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        let first = mailbox_fixture_event("oracle-answer", true);
        submit_relay(
            &mut relay,
            "mailbox-first",
            RelayCommand::DeliverMailboxEvent {
                event: first.clone(),
            },
        );
        let claimed = relay.claim_pending_commands(true).unwrap();
        let wake = claimed[0]
            .steering_prompt
            .as_ref()
            .unwrap()
            .queued_command_id
            .clone();
        let steer = claimed_steer_of(&claimed, &wake);
        assert_eq!(
            claimed[0].steering_prompt.as_ref().unwrap().prompt,
            RelayCommand::MailboxWake {
                events: vec![first.clone()]
            }
            .prompt_blocks()
            .unwrap()
            .as_ref()
        );
        assert_eq!(
            relay.snapshot.active_prompt.as_ref().unwrap().command_id,
            "prompt-first"
        );
        assert_eq!(drain_mailbox_for_test(&mut relay, "competing-hook").1, 0);

        submit_relay(
            &mut relay,
            "mailbox-first-retry",
            RelayCommand::DeliverMailboxEvent { event: first },
        );
        let second = mailbox_fixture_event("child-handback", true);
        submit_relay(
            &mut relay,
            "mailbox-second",
            RelayCommand::DeliverMailboxEvent {
                event: second.clone(),
            },
        );
        assert!(relay.claim_pending_commands(true).unwrap().is_empty());
        relay
            .record_command_completed(
                &steer,
                if returned {
                    RelayCommandOutcome::SteeringReturned {
                        queued_command_id: wake.clone(),
                    }
                } else {
                    RelayCommandOutcome::Steered {
                        queued_command_id: wake.clone(),
                    }
                },
            )
            .unwrap();
        if returned {
            assert!(relay.claim_pending_commands(true).unwrap().is_empty());
            relay
                .record_command_completed(
                    "prompt-first",
                    RelayCommandOutcome::Prompt {
                        work_facts: None,
                        stop_reason: "EndTurn".into(),
                        usage: None,
                        diagnostic: None,
                    },
                )
                .unwrap();
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1);
            assert_eq!(claimed[0].command_id, wake);
            assert_eq!(
                claimed[0].hidden_prompt_context.as_deref(),
                Some(mj_core::mailbox::render_mailbox_events(&[second]).as_str())
            );
        } else {
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1);
            let prompt = claimed[0].steering_prompt.as_ref().unwrap();
            assert_eq!(
                prompt.prompt,
                RelayCommand::MailboxWake {
                    events: vec![second]
                }
                .prompt_blocks()
                .unwrap()
                .as_ref()
            );
            assert_ne!(prompt.queued_command_id, wake);
            assert_eq!(
                relay.snapshot.active_prompt.as_ref().unwrap().command_id,
                "prompt-first"
            );
        }
        assert!(relay.snapshot.pending_mailbox_events.is_empty());
    }
}

#[test]
fn claude_automatic_steer_is_delivered_and_completed_by_post_tool_batch() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = running_claude_turn(temp.path(), true);
    relay.set_automatic_steering(true);
    queue_prompt(&mut relay, "prompt-second", "Please change direction.");

    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        SteeringStatus::Pending
    );
    let (text, count, lease_id) = drain_post_tool_batch(&mut relay);
    assert_eq!(count, 1);
    assert_eq!(
        text.as_deref(),
        Some(
            "<user_message_sent_while_working>\nPlease change direction.\n</user_message_sent_while_working>"
        )
    );
    let lease_id = lease_id.expect("a boundary steer creates a hook lease");
    assert!(
        relay
            .snapshot
            .queued_prompts
            .iter()
            .any(|queued| { queued.command_id == "prompt-second" })
    );
    acknowledge_mailbox_for_test(&mut relay, "boundary-ack", &lease_id);

    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        SteeringStatus::Applied
    );
    assert!(relay.snapshot.queued_prompts.is_empty());
    assert!(!relay.snapshot.dispatches.contains_key("prompt-second"));
    assert!(
        relay.snapshot.handled_commands["prompt-second"]
            .terminal_ordinal
            .is_some()
    );
    let delivered = retained_events(&relay)
        .into_iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::MailboxEventsDelivered {
                    steering: Some(_),
                    ..
                }
            )
        })
        .count();
    assert_eq!(delivered, 1);

    drop(relay);
    let mut replayed =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Claude, &[])
            .unwrap();
    assert_eq!(
        replayed.operational_state().steering.unwrap().status,
        SteeringStatus::Applied
    );
    // Restart recovery waits for the replacement bridge; acknowledged steering
    // remains compacted and must not become another queued request.
    assert_eq!(replayed.snapshot.queued_prompts.len(), 1);
    assert!(mj_core::continuation::is_restart_continuation(
        &replayed.snapshot.queued_prompts[0].command_id
    ));
    replayed
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    replayed.claim_pending_commands(true).unwrap();
    assert!(replayed.snapshot.queued_prompts.is_empty());
    assert_eq!(drain_post_tool_batch(&mut replayed).1, 0);
}

#[test]
fn claude_explicit_steer_is_delivered_at_the_post_tool_batch_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = running_claude_turn(temp.path(), true);
    queue_prompt(
        &mut relay,
        "prompt-second",
        "Please take this into account.",
    );
    submit_relay(
        &mut relay,
        "explicit-steer",
        RelayCommand::Steer {
            active_prompt_id: "prompt-first".into(),
            queued_prompt_id: "prompt-second".into(),
        },
    );

    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let (text, count, lease_id) = drain_post_tool_batch(&mut relay);
    assert_eq!(count, 1);
    assert_eq!(
        text.as_deref(),
        Some(
            "<user_message_sent_while_working>\nPlease take this into account.\n</user_message_sent_while_working>"
        )
    );
    acknowledge_mailbox_for_test(
        &mut relay,
        "explicit-steer-ack",
        &lease_id.expect("explicit steer needs a PostToolBatch lease"),
    );
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        SteeringStatus::Applied
    );
    assert!(relay.snapshot.queued_prompts.is_empty());
}

#[test]
fn admitted_claude_steer_returns_if_its_boundary_hook_becomes_unavailable() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = running_claude_turn(temp.path(), true);
    queue_prompt(&mut relay, "prompt-second", "Continue with this request.");
    submit_relay(
        &mut relay,
        "explicit-steer",
        RelayCommand::Steer {
            active_prompt_id: "prompt-first".into(),
            queued_prompt_id: "prompt-second".into(),
        },
    );
    // Availability can change after an operation has already been admitted.
    relay.set_steering_delivery_mode(HarnessKind::Claude, false);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .record_command_completed(
            "prompt-first",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        SteeringStatus::Resolved
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    let [next] = claimed.as_slice() else {
        panic!("the returned prompt must run as the next normal command");
    };
    assert_eq!(next.command_id, "prompt-second");
    assert!(matches!(&next.command, RelayCommand::Prompt { .. }));
    assert!(next.steering_prompt.is_none());
}

// Hard-won: d3fde1066: a tool boundary during the interrupt fed the steer to the dying turn.
#[test]
fn interrupting_a_pending_claude_steer_runs_its_prompt_next() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = running_claude_turn(temp.path(), true);
    relay.set_automatic_steering(true);
    queue_prompt(&mut relay, "prompt-second", "Please change direction.");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    let controls = relay.operational_state().turn_controls.unwrap();
    assert_eq!(controls.status, mj_core::relay::TurnControlStatus::Pending);
    let interrupt = controls
        .interrupt
        .expect("a pending steer stays interruptible");
    submit_relay(&mut relay, "interrupt", interrupt);
    let claimed = relay.claim_pending_commands(true).unwrap();
    let [cancel] = claimed.as_slice() else {
        panic!("the interrupt must reach the running turn, got {claimed:?}");
    };
    assert_eq!(cancel.command_id, "interrupt");

    assert_eq!(drain_post_tool_batch(&mut relay).1, 0);
    relay
        .record_command_completed("interrupt", RelayCommandOutcome::Cancelled)
        .unwrap();
    relay
        .record_command_completed(
            "prompt-first",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "Cancelled".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();

    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        SteeringStatus::Resolved
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    let [next] = claimed.as_slice() else {
        panic!("the returned prompt must run next, got {claimed:?}");
    };
    assert_eq!(next.command_id, "prompt-second");
}

#[test]
fn claude_attachment_steer_is_left_for_the_next_normal_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = running_claude_turn(temp.path(), true);
    submit_relay(
        &mut relay,
        "prompt-with-attachment",
        RelayCommand::Prompt {
            prompt: vec![
                ContentBlock::from("Review this image."),
                ContentBlock::Image(agent_client_protocol::v1::schema::ImageContent::new(
                    "aW1hZ2U=",
                    "image/png",
                )),
            ],
        },
    );
    assert_eq!(
        relay
            .operational_state()
            .turn_controls
            .unwrap()
            .primary
            .unwrap()
            .kind,
        TurnControlKind::ApplyQueued
    );
    assert!(
        relay
            .submit_command(
                "attachment-steer",
                RelayCommand::Steer {
                    active_prompt_id: "prompt-first".into(),
                    queued_prompt_id: "prompt-with-attachment".into(),
                }
            )
            .unwrap()
            .is_err()
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let (text, count, lease_id) = drain_post_tool_batch(&mut relay);
    assert_eq!((text, count, lease_id), (None, 0, None));

    relay
        .record_command_completed(
            "prompt-first",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    let [next] = claimed.as_slice() else {
        panic!("the attachment prompt must run after the turn ends");
    };
    assert_eq!(next.command_id, "prompt-with-attachment");
    assert!(matches!(&next.command, RelayCommand::Prompt { .. }));
    assert!(next.steering_prompt.is_none());
}

#[test]
fn codex_steer_still_claims_an_acp_steering_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &[])
            .unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Codex);
    relay.set_steering_delivery_mode(HarnessKind::Codex, false);
    submit_relay(&mut relay, "prompt-first", prompt("work"));
    relay.claim_pending_commands(true).unwrap();
    queue_prompt(&mut relay, "prompt-second", "Change direction.");
    submit_relay(
        &mut relay,
        "codex-steer",
        RelayCommand::Steer {
            active_prompt_id: "prompt-first".into(),
            queued_prompt_id: "prompt-second".into(),
        },
    );

    let claims = relay.claim_pending_commands(true).unwrap();
    let [claimed] = claims.as_slice() else {
        panic!("Codex must keep claiming its ACP steer command");
    };
    assert_eq!(claimed.command_id, "codex-steer");
    assert_eq!(
        claimed
            .steering_prompt
            .as_ref()
            .map(|prompt| prompt.queued_command_id.as_str()),
        Some("prompt-second")
    );
}

#[test]
fn boundary_steer_lease_timeout_then_ack_replay_does_not_deliver_twice() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = running_claude_turn(temp.path(), true);
    queue_prompt(&mut relay, "prompt-second", "One boundary delivery.");
    submit_relay(
        &mut relay,
        "timeout-steer",
        RelayCommand::Steer {
            active_prompt_id: "prompt-first".into(),
            queued_prompt_id: "prompt-second".into(),
        },
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let (_, _, first_lease) = drain_post_tool_batch(&mut relay);
    let first_lease = first_lease.expect("first boundary hook leases the steer");
    relay.active_hook_lease.as_mut().unwrap().expires_at_ms = 0;
    assert!(relay.expire_mailbox_hook_lease_and_promote(1).unwrap());
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        SteeringStatus::Pending
    );

    let (_, _, retry_lease) = drain_post_tool_batch(&mut relay);
    let retry_lease = retry_lease.expect("an expired lease can be retried");
    acknowledge_mailbox_for_test(&mut relay, "timeout-steer-ack", &retry_lease);
    assert!(matches!(
        relay.ack_mailbox(&first_lease).unwrap(),
        RelayResponsePayload::MailboxAcknowledged {
            acknowledged: false
        }
    ));
    assert!(relay.snapshot.queued_prompts.is_empty());
    let delivered = retained_events(&relay)
        .into_iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::MailboxEventsDelivered {
                    steering: Some(_),
                    ..
                }
            )
        })
        .count();
    assert_eq!(delivered, 1);

    drop(relay);
    let mut replayed =
        DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Claude, &[])
            .unwrap();
    assert_eq!(
        replayed.operational_state().steering.unwrap().status,
        SteeringStatus::Applied
    );
    assert_eq!(drain_post_tool_batch(&mut replayed).1, 0);
}

#[test]
fn slash_commands_and_waiting_checkpoints_are_not_steered() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    queue_prompt(&mut relay, "prompt-review", "/review the parser");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    submit_relay(
        &mut relay,
        "checkpoint-1",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    queue_prompt(&mut relay, "prompt-second", "/home/me/notes.txt is wrong");
    assert!(
        !relay
            .claim_pending_commands(true)
            .unwrap()
            .iter()
            .any(|claimed| matches!(claimed.command, RelayCommand::Steer { .. })),
        "a checkpoint is waiting for this turn to end"
    );
}

#[test]
fn a_path_is_a_message_and_a_command_name_is_not() {
    let prompt = |text: &str| vec![ContentBlock::from(text)];
    assert!(mj_core::acp::prompt_is_slash_command(&prompt("/review")));
    assert!(mj_core::acp::prompt_is_slash_command(&prompt(
        "  /plugin:run now"
    )));
    assert!(!mj_core::acp::prompt_is_slash_command(&prompt(
        "/home/me/file"
    )));
    assert!(!mj_core::acp::prompt_is_slash_command(&prompt("/ nothing")));
    assert!(!mj_core::acp::prompt_is_slash_command(&prompt(
        "fix /review"
    )));
}

#[test]
fn a_returned_steer_keeps_the_prompt_queued_for_the_next_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "prompt-first",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("first")],
        },
    );
    relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut relay,
        "prompt-queued",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("next")],
        },
    );
    submit_relay(
        &mut relay,
        "steer-first",
        RelayCommand::Steer {
            active_prompt_id: "prompt-first".into(),
            queued_prompt_id: "prompt-queued".into(),
        },
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "steer-first",
            RelayCommandOutcome::SteeringReturned {
                queued_command_id: "prompt-queued".into(),
            },
        )
        .unwrap();

    // Nothing was delivered and nothing waits on the user.
    let state = relay.operational_state();
    let steering = state.steering.unwrap();
    assert_eq!(steering.status, mj_core::relay::SteeringStatus::Resolved);
    assert_eq!(steering.message, None);
    assert_eq!(state.queued_prompts.len(), 1);
    assert_eq!(state.queued_prompts[0].command_id, "prompt-queued");

    relay
        .record_command_completed(
            "prompt-first",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "prompt-queued");
}

#[test]
fn steering_rejects_changed_queue_and_consumes_late_confirmed_input_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "prompt-first",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("first")],
        },
    );
    relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut relay,
        "prompt-queued",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("next")],
        },
    );
    assert!(
        relay
            .submit_command(
                "steer-stale",
                RelayCommand::Steer {
                    active_prompt_id: "prompt-first".into(),
                    queued_prompt_id: "changed-queue".into()
                }
            )
            .unwrap()
            .is_err()
    );
    submit_relay(
        &mut relay,
        "steer-first",
        RelayCommand::Steer {
            active_prompt_id: "prompt-first".into(),
            queued_prompt_id: "prompt-queued".into(),
        },
    );
    relay.claim_pending_commands(true).unwrap();
    assert!(
        relay
            .submit_command(
                "remove-pending",
                RelayCommand::RemoveQueuedPrompt {
                    queued_command_id: "prompt-queued".into()
                }
            )
            .unwrap()
            .is_err()
    );
    relay
        .record_observation(RelayObservation::SteeringUnconfirmed {
            command_id: "steer-first".into(),
            message: "slow acknowledgment".into(),
        })
        .unwrap();
    relay
        .record_command_completed(
            "steer-first",
            RelayCommandOutcome::Steered {
                queued_command_id: "prompt-queued".into(),
            },
        )
        .unwrap();
    assert!(relay.operational_state().queued_prompts.is_empty());
    assert_eq!(
        relay.operational_state().steering.unwrap().status,
        mj_core::relay::SteeringStatus::Applied
    );
    relay
        .record_command_interrupted(
            "prompt-first",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "stopped",
        )
        .unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(
        relay
            .submit_command(
                "cancel-stale",
                RelayCommand::CancelTurnFor {
                    active_prompt_id: "prompt-first".into()
                }
            )
            .unwrap()
            .is_err()
    );
}
use test_support::*;

// Hard-won: 0cfac73c: resuming an unused Codex thread without a rollout caused an endless worker restart loop.
#[test]
fn a_locally_created_empty_native_session_has_no_history() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "unused".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(!relay.native_session_may_have_history());
    // A prompt waiting in the durable queue never reached the agent.
    submit_relay(
        &mut relay,
        "queued-prompt",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("queued work")],
        },
    );
    assert!(!relay.native_session_may_have_history());
}

// Hard-won: #1701: a used prior native session made a fresh non-resumed open look like it had history.
#[test]
fn fresh_non_resumed_open_clears_native_use_after_a_used_session() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "old-antigravity".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.mark_native_session_used().unwrap();
    assert_eq!(
        relay.native_session_history(),
        NativeSessionHistory::MayHaveHistory
    );

    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "new-claude-id".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(!relay.snapshot.native_session_used);
    assert_eq!(
        relay.snapshot.native_use_evidence.as_ref().unwrap().usage,
        NativeSessionUse::Unused
    );
    assert_eq!(
        relay.native_session_history(),
        NativeSessionHistory::CreatedHereUnused
    );

    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "resumed-claude".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(relay.snapshot.native_session_used);
    assert_eq!(
        relay.snapshot.native_use_evidence.as_ref().unwrap().usage,
        NativeSessionUse::Used
    );
    assert_eq!(
        relay.native_session_history(),
        NativeSessionHistory::MayHaveHistory
    );

    // No version-1 evidence for this id: the sticky flag still protects it.
    relay.snapshot.native_use_evidence = None;
    relay.snapshot.native_session_used = true;
    relay.snapshot.native_session_id = Some("same-id".into());
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "same-id".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(relay.snapshot.native_session_used);
    assert_eq!(
        relay.snapshot.native_use_evidence.as_ref().unwrap().usage,
        NativeSessionUse::Unknown
    );
    assert_eq!(
        relay.native_session_history(),
        NativeSessionHistory::MayHaveHistory
    );
}

#[test]
fn a_dispatched_prompt_gives_the_native_session_history() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "used".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    submit_relay(
        &mut relay,
        "dispatched-prompt",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("do work")],
        },
    );
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    assert!(relay.native_session_may_have_history());
}

#[test]
fn a_released_recovery_floor_does_not_override_known_unused_native_evidence() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "unused".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(!relay.native_session_may_have_history());
    let cursor = ready_checkpoint(&mut relay, "checkpoint");
    submit_floor(&mut relay, "archive-installed", cursor);
    assert!(!relay.native_session_may_have_history());
}

// Hard-won: c82d9df3: an empty Claude session opened above an archive floor was mistaken for used history.
#[test]
fn a_native_session_opened_after_a_restore_floor_has_no_history() {
    // A moved session starts from an archive seed, which sets the recovery
    // floor to the archive's frontier, and then opens a brand-new native
    // session above it. Nothing in the archive can belong to that session.
    let temp = tempfile::tempdir().unwrap();
    fs::write(
        mj_core::relay::restored_relay_seed_path(temp.path()),
        serde_json::to_vec(&serde_json::json!({
            "event_frontier": 227_580,
            "event_frontier_digest":
                "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        }))
        .unwrap(),
    )
    .unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.snapshot.recovery_floor_ordinal, 227_580);
    // Before any session is opened the answer is unknown, so conservative.
    assert!(relay.native_session_may_have_history());
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "fresh".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(!relay.native_session_may_have_history());

    // The opening ordinal must survive a worker restart and journal replay.
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(!relay.native_session_may_have_history());

    submit_relay(
        &mut relay,
        "dispatched-prompt",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("do work")],
        },
    );
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    assert!(relay.native_session_may_have_history());
}

#[test]
fn a_resumed_native_session_has_history_after_reopening() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "imported".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(relay.native_session_may_have_history());
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(relay.native_session_may_have_history());
}

#[test]
fn a_used_native_session_stays_used_across_persist_and_replay() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "used".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.mark_native_session_used().unwrap();
    // Transcript events after the mark are replayed on reopen, and replay
    // must not undo it.
    relay
        .record_observation(RelayObservation::Warning {
            message: "after the mark".into(),
        })
        .unwrap();
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(relay.native_session_may_have_history());
    assert!(relay.snapshot.native_session_used);
}

// Hard-won: 0f070506: Zcode could not resume its native session and crash-looped after restart or restore.
#[test]
fn lost_native_continuity_survives_reopen_and_clears_on_a_normal_open() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(!relay.operational_state().native_continuity_lost);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "fresh".into(),
            resumed: false,
            native_continuity_lost: true,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(relay.operational_state().native_continuity_lost);
    drop(relay);

    // A controller that reconnects later still sees it.
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(relay.operational_state().native_continuity_lost);

    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "later".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(!relay.operational_state().native_continuity_lost);
}

#[test]
fn journals_without_lost_native_continuity_default_to_intact() {
    let observation = serde_json::json!({
        "type": "session_opened",
        "data": {"native_session_id": "native", "resumed": false},
    });
    let observation: RelayObservation = serde_json::from_value(observation).unwrap();
    assert_eq!(
        observation,
        RelayObservation::SessionOpened {
            native_session_id: "native".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        }
    );

    let mut snapshot = RelaySnapshot::new(SESSION.to_owned());
    snapshot.native_continuity_lost = true;
    let mut stored = serde_json::to_value(&snapshot).unwrap();
    stored
        .as_object_mut()
        .unwrap()
        .remove("native_continuity_lost")
        .expect("the flag is serialized");
    let legacy: RelaySnapshot = serde_json::from_value(stored).unwrap();
    assert!(!legacy.native_continuity_lost);
    assert!(!legacy.operational_state().native_continuity_lost);
}

#[test]
fn hidden_prompt_context_is_removed_from_harness_visible_text() {
    let text = concat!(
        "<mj-project-memory>private memory</mj-project-memory>\n\n",
        "<user_shell_command>private output</user_shell_command>\n",
        "ship the visible change"
    );

    assert_eq!(strip_hidden_prompt_context(text), "ship the visible change");
    assert_eq!(
        strip_hidden_prompt_context("<mj-project-memory>truncated"),
        ""
    );
    assert_eq!(
        strip_hidden_prompt_context("<user-request>keep me</user-request>"),
        "<user-request>keep me</user-request>"
    );

    let mailbox = mj_core::mailbox::render_mailbox_events(&[mj_core::mailbox::MailboxEvent {
        key: "api:plain".into(),
        source: "api".into(),
        wake: false,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "A plain event.".into(),
        },
    }]);
    assert!(mailbox.starts_with("<untrusted-mailbox-events>"));
    assert_eq!(strip_hidden_prompt_context(&mailbox), "");
    let with_prompt = format!("{mailbox}\n\nship the visible change");
    assert_eq!(
        strip_hidden_prompt_context(&with_prompt),
        "ship the visible change"
    );
}

/// Codex receives hidden context as an embedded resource, and codex-acp gives
/// the model that block as `{uri}\n<context ref="{uri}">\n{text}\n</context>`.
/// Codex keeps that text in its history of the prompt, where the Codex import
/// reads it (content items joined by line breaks) and where codex-acp takes a
/// fallback title from it after a load (joined by spaces, runs of white space
/// collapsed).
// Hard-won: b5ae15db: a live Codex title was generated from private project-memory context.
#[test]
fn codex_wrapping_of_hidden_context_is_removed_from_harness_visible_text() {
    use mj_core::relay::HIDDEN_PROMPT_CONTEXT_URI as URI;

    let wrapped = |context: &str| format!("{URI}\n<context ref=\"{URI}\">\n{context}\n</context>");
    let memory = "<mj-project-memory>\nprivate memory\n</mj-project-memory>";
    let shell = "<user_shell_command>private output</user_shell_command>";
    let handoff = "Archived session restored from SessionWiki. The work so far.";

    for context in [
        memory.to_owned(),
        format!("{memory}\n\n{shell}"),
        handoff.to_owned(),
    ] {
        let history = format!("{}\nfirst prompt", wrapped(&context));
        assert_eq!(strip_hidden_prompt_context(&history), "first prompt");
        let title = history.split_whitespace().collect::<Vec<_>>().join(" ");
        assert_eq!(strip_hidden_prompt_context(&title), "first prompt");
        assert_eq!(
            mj_core::state::normalize_session_title(&title).as_deref(),
            Some("first prompt")
        );
    }
    // A cut-off wrapping is hidden, wherever it was cut.
    let whole = wrapped(memory);
    for cut in [URI.len(), URI.len() + 12, whole.len() - 3] {
        assert_eq!(strip_hidden_prompt_context(&whole[..cut]), "", "{cut}");
    }
    // The user's own words about the URI or a context tag stay visible.
    for text in [
        format!("{URI} is where Mjolnir keeps it"),
        format!("explain <context ref=\"{URI}\"> to me"),
    ] {
        assert_eq!(strip_hidden_prompt_context(&text), text);
    }
}

fn stopped_subagents_note() -> String {
    mj_core::subagent::stopped_subagents_prompt_context(&[
        mj_core::subagent::StoppedSubagent {
            child_session_id: "11111111111111111111111111111111".into(),
            title: "Fix the parser".into(),
            task: Some("Fix the off-by-one in the parser.".into()),
            handed_back: false,
        },
        mj_core::subagent::StoppedSubagent {
            child_session_id: "22222222222222222222222222222222".into(),
            title: "Review the docs".into(),
            task: None,
            handed_back: true,
        },
    ])
    .expect("two stopped sub-agents make a note")
}

/// The note about the sub-agents a suspend stopped goes to the first prompt
/// after the resume, and to no later one, even across a worker restart.
// Hard-won: d0e60898: a resumed parent still waited on sub-agents that suspend had stopped.
#[test]
fn a_stopped_sub_agents_note_reaches_only_the_first_prompt_after_a_resume() {
    let temp = tempfile::tempdir().unwrap();
    let note = stopped_subagents_note();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.install_prompt_context(note.clone()).unwrap();

    submit_relay(&mut relay, "first-prompt", prompt("carry on"));
    let first = relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        first[0].hidden_prompt_context.as_deref(),
        Some(note.as_str())
    );
    assert_eq!(first[0].command, prompt("carry on"));
    relay
        .record_command_completed(
            "first-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();

    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "second-prompt", prompt("and again"));
    let second = relay.claim_pending_commands(true).unwrap();
    assert_eq!(second[0].hidden_prompt_context, None);
}

/// A harness copies the hidden context into text a person sees: the start of
/// the prompt in its own history, and the title it takes from that history.
/// The note is removed there like project memory, whether it came as a text
/// block or in codex-acp's wrapping of the `mj://prompt-context` resource.
#[test]
fn a_stopped_sub_agents_note_is_removed_from_harness_visible_text() {
    use mj_core::relay::HIDDEN_PROMPT_CONTEXT_URI as URI;

    let note = stopped_subagents_note();
    assert!(note.contains("Mjolnir stopped 2 sub-agents when this session was suspended:"));
    let memory = "<mj-project-memory>\nprivate memory\n</mj-project-memory>";
    for context in [note.clone(), format!("{memory}\n\n{note}")] {
        let text_block = format!("{context}\nfirst prompt");
        assert_eq!(strip_hidden_prompt_context(&text_block), "first prompt");
        let codex_history =
            format!("{URI}\n<context ref=\"{URI}\">\n{context}\n</context>\nfirst prompt");
        assert_eq!(strip_hidden_prompt_context(&codex_history), "first prompt");
        let title = codex_history
            .split_whitespace()
            .collect::<Vec<_>>()
            .join(" ");
        assert_eq!(strip_hidden_prompt_context(&title), "first prompt");
    }
    // A note cut off part way is hidden, not shown.
    assert_eq!(strip_hidden_prompt_context(&note[..note.len() / 2]), "");
}

#[test]
fn acp_activity_clock_is_shared_with_operational_status_but_not_persisted() {
    let temp = tempfile::tempdir().unwrap();
    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.operational_state().last_acp_activity_at_ms, None);
    relay.acp_activity_clock().mark();
    assert!(relay.operational_state().last_acp_activity_at_ms.is_some());

    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(reopened.operational_state().last_acp_activity_at_ms, None);
}

/// The worker assembles activity facts directly, because the idle clock runs
/// on every journal append and building a whole operational state there would
/// clone the session configuration once per streamed chunk. That makes two
/// places that translate a session into facts, so this pins them together: if
/// one ever stops reporting a fact the other reports, this fails.
// Hard-won: 92f96a7f: the watchdog used a private tool map and disagreed with published worker activity.
#[test]
fn worker_facts_match_the_published_state() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(
        relay.activity_facts(),
        relay.operational_state().facts(),
        "a fresh relay"
    );

    relay.acp_activity_clock().mark();
    // The handle the ACP driver's watchdog holds is taken before the session
    // runs, exactly as the worker runtime takes it, and must see what the
    // relay records afterwards. If these ever stop being the same tracker,
    // the watchdog goes blind and a turn blocked in a long tool call is
    // failed again (#1020).
    let watchdog_view = relay.tools_in_flight();
    assert!(watchdog_view.is_empty());
    relay
        .record_observation(RelayObservation::HarnessTurnStarted {
            started_at_ms: 1_234,
        })
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    let published = relay.operational_state();
    assert_eq!(relay.activity_facts(), published.facts(), "a working relay");
    assert_eq!(
        published.activity.as_ref(),
        Some(&mj_core::activity::classify(&published.facts())),
        "the published answer is the one a consumer would compute"
    );
    assert_eq!(published.tools_in_flight.len(), 1);
    assert_eq!(
        watchdog_view.snapshot(),
        published.tools_in_flight,
        "the watchdog's handle and the published list are one tracker"
    );
    assert!(!published.activity_state().is_idle());
}

#[test]
fn restored_native_identity_waits_for_current_acp_configuration() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native-session".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    assert!(!relay.operational_state().native_session_is_ready());
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert!(relay.operational_state().native_session_is_ready());
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(
        relay.operational_state().native_session_id.as_deref(),
        Some("native-session")
    );
    assert_eq!(relay.operational_state().acp_ready, Some(false));
    assert!(!relay.operational_state().native_session_is_ready());
    for transition in [
        RelayObservation::SessionRestarted,
        RelayObservation::Closing,
        RelayObservation::Closed,
    ] {
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        assert_eq!(relay.operational_state().acp_ready, Some(true));
        relay.record_observation(transition).unwrap();
        assert_eq!(relay.operational_state().acp_ready, Some(false));
    }
}

#[test]
fn legacy_snapshot_keeps_its_live_turn_when_activity_clocks_are_upgraded() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnStarted {
            started_at_ms: 12_000,
        })
        .unwrap();
    let mut legacy = serde_json::to_value(&relay.snapshot).unwrap();
    legacy["format_version"] = serde_json::json!(4);
    legacy
        .as_object_mut()
        .unwrap()
        .remove("activity_turn_started_at_ms");
    crate::relay::test_support::export_legacy_root(relay);
    fs::write(
        temp.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&legacy).unwrap(),
    )
    .unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(relay.snapshot.format_version, RELAY_STATE_VERSION);
    assert_eq!(
        relay.operational_state().activity_turn_started_at_ms,
        Some(12_000)
    );
    assert_eq!(
        relay
            .operational_state()
            .harness_turn
            .unwrap()
            .started_at_ms,
        12_000
    );
    relay.persist_snapshot().unwrap();
    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        reopened.operational_state().activity_turn_started_at_ms,
        Some(12_000)
    );
}

#[test]
fn revision_15_snapshot_reads_its_existing_journal_when_upgraded_to_16() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let mut revision_15 = serde_json::to_value(&relay.snapshot).unwrap();
    revision_15["format_version"] = serde_json::json!(15);
    let state = revision_15.as_object_mut().unwrap();
    state.remove("pending_mailbox_events");
    state.remove("mailbox_event_keys");
    state.remove("delivered_mailbox_event_keys");
    state.remove("mailbox_prompt_contexts");

    relay
        .record_observation(RelayObservation::Warning {
            message: "journal event from the older snapshot".into(),
        })
        .unwrap();
    let journal_ordinal = relay.latest_ordinal();
    let journal_digest = relay.latest_digest().to_owned();
    crate::relay::test_support::export_legacy_root(relay);

    fs::write(
        temp.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&revision_15).unwrap(),
    )
    .unwrap();
    let upgraded = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(upgraded.snapshot.format_version, RELAY_STATE_VERSION);
    assert_eq!(upgraded.latest_ordinal(), journal_ordinal);
    assert_eq!(upgraded.latest_digest(), journal_digest);
    assert!(upgraded.snapshot.pending_mailbox_events.is_empty());
    assert!(upgraded.snapshot.delivered_mailbox_event_keys.is_empty());
}

#[test]
fn idle_clock_starts_at_settlement_survives_reopen_and_ignores_metadata() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    assert_eq!(relay.operational_state().idle_since_ms, None);
    relay.record_session_update(tool_call_update()).unwrap();
    assert_eq!(relay.operational_state().idle_since_ms, None);
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    let idle_since = relay.operational_state().idle_since_ms;
    assert!(idle_since.is_some());
    relay
        .record_observation(RelayObservation::Warning {
            message: "metadata does not change activity".into(),
        })
        .unwrap();
    assert_eq!(relay.operational_state().idle_since_ms, idle_since);
    drop(relay);
    let mut relay = claude_relay(temp.path());
    assert_eq!(relay.operational_state().idle_since_ms, idle_since);
    relay.record_session_update(tool_call_update()).unwrap();
    assert_eq!(relay.operational_state().idle_since_ms, None);
}

#[test]
fn relay_store_identity_survives_restart_but_distinguishes_a_fresh_destination() {
    let directory = tempfile::tempdir().unwrap();
    let first = directory.path().join("first");
    let relay = DurableRelay::open(&first, "session-one", "test").unwrap();
    let identity = relay.operational_state().store_id.unwrap();
    drop(relay);
    let reopened = DurableRelay::open(&first, "session-one", "test").unwrap();
    assert_eq!(
        reopened.operational_state().store_id.as_deref(),
        Some(identity.as_str())
    );
    let fresh = DurableRelay::open(directory.path().join("fresh"), "session-one", "test").unwrap();
    assert_ne!(
        fresh.operational_state().store_id.as_deref(),
        Some(identity.as_str())
    );
}

#[test]
fn idle_clock_waits_for_background_work_and_persists_its_completion() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    let turn_start = relay.operational_state().activity_turn_started_at_ms;
    assert!(turn_start.is_some());
    relay
        .agent_terminal_started(ActiveAgentTerminal {
            terminal_id: "background".into(),
            command: "build".into(),
            started_at_ms: 1_000,
        })
        .unwrap();
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    assert_eq!(relay.operational_state().idle_since_ms, None);
    assert_eq!(
        relay.operational_state().activity_turn_started_at_ms,
        turn_start
    );
    // A newly attached client receives the original clock from the worker.
    let reattached: RelayOperationalState =
        serde_json::from_slice(&serde_json::to_vec(&relay.operational_state()).unwrap()).unwrap();
    assert_eq!(reattached.activity_turn_started_at_ms, turn_start);
    let stored = relay.db.committed_snapshot();
    assert_eq!(stored.activity_turn_started_at_ms, turn_start);
    let next_turn = turn_start.unwrap() + 1_000;
    relay
        .record_observation(RelayObservation::HarnessTurnStarted {
            started_at_ms: next_turn,
        })
        .unwrap();
    assert_eq!(
        relay.operational_state().activity_turn_started_at_ms,
        Some(next_turn)
    );
    relay
        .record_observation(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            origin: None,
            prompt_in_flight: false,
        })
        .unwrap();
    assert_eq!(
        relay.operational_state().activity_turn_started_at_ms,
        Some(next_turn)
    );
    relay.agent_terminal_closed("background").unwrap();
    assert_eq!(relay.operational_state().activity_turn_started_at_ms, None);
    let idle_since = relay.operational_state().idle_since_ms;
    assert!(idle_since.is_some());
    drop(relay);
    assert_eq!(
        claude_relay(temp.path()).operational_state().idle_since_ms,
        idle_since
    );
}

#[test]
fn legacy_idle_snapshot_does_not_invent_an_idle_start() {
    let temp = tempfile::tempdir().unwrap();
    let relay = claude_relay(temp.path());
    let mut value = serde_json::to_value(&relay.snapshot).unwrap();
    value.as_object_mut().unwrap().remove("idle_since_ms");
    value.as_object_mut().unwrap().remove("activity_was_idle");
    drop(relay);
    fs::write(
        temp.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&value).unwrap(),
    )
    .unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .record_observation(RelayObservation::Warning {
            message: "old worker".into(),
        })
        .unwrap();
    assert_eq!(relay.operational_state().idle_since_ms, None);
    let mut operational = serde_json::to_value(relay.operational_state()).unwrap();
    operational.as_object_mut().unwrap().remove("idle_since_ms");
    assert_eq!(
        serde_json::from_value::<RelayOperationalState>(operational)
            .unwrap()
            .idle_since_ms,
        None
    );
}

// Hard-won: 6c4e6adcf: checkpoint restore lost a pending parked Move handoff before its first prompt.
#[test]
fn restored_prompt_context_waits_for_a_prompt_and_survives_an_interruption() {
    let temp = tempfile::tempdir().unwrap();
    let text = "<hel-background>memory</hel-background>";
    let seed = mj_core::relay::RestoredRelaySeed {
        uncertain_steering: None,
        pending_prompt_context: Some(text.into()),
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 0,
        event_frontier_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
        queued_prompts: Vec::new(),
        accepted_config: Default::default(),
        native_session_unused: false,
        mailbox: None,
        native_use_evidence: None,
    };
    fs::write(
        mj_core::relay::restored_relay_seed_path(temp.path()),
        serde_json::to_vec(&seed).unwrap(),
    )
    .unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();

    submit_relay(
        &mut relay,
        "configure-first",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "default".into(),
        },
    );
    let config = relay.claim_pending_commands(true).unwrap();
    assert_eq!(config.len(), 1);
    assert_eq!(config[0].hidden_prompt_context, None);
    relay
        .record_command_completed("configure-first", RelayCommandOutcome::Configured)
        .unwrap();

    submit_relay(&mut relay, "first-prompt", prompt("do it"));
    let first = relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        first[0].hidden_prompt_context.as_deref(),
        Some("<hel-background>memory</hel-background>")
    );
    assert_eq!(first[0].command, prompt("do it"));
    submit_relay(
        &mut relay,
        "during-prompt-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .record_command_interrupted(
            "first-prompt",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "restart",
        )
        .unwrap();
    let barrier = relay.claim_pending_commands(true).unwrap();
    assert_eq!(barrier[0].command_id, "during-prompt-barrier");
    relay
        .record_checkpoint_ready("during-prompt-barrier")
        .unwrap();
    let cut = relay.operational_state().checkpoint_ready.unwrap();
    assert_eq!(
        relay
            .checkpoint_native_use("during-prompt-barrier", &cut)
            .unwrap()
            .1,
        Some(text)
    );

    // Reopening recovers the ownerless barrier and uses the live snapshot,
    // even with the old seed still on disk.
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();

    submit_relay(&mut relay, "second-prompt", prompt("continue"));
    let second = relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        second[0].hidden_prompt_context.as_deref(),
        Some("<hel-background>memory</hel-background>")
    );
    relay
        .record_command_completed(
            "second-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();

    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();

    submit_relay(&mut relay, "third-prompt", prompt("again"));
    let third = relay.claim_pending_commands(true).unwrap();
    assert_eq!(third[0].hidden_prompt_context, None);
}

/// A controller that names the digest of the state it holds is not sent that
/// state again. A stale digest or a changed state brings the whole state back;
/// the worker rebuilds the state for every attach, so the unchanged case also
/// shows that equal states give equal digests.
#[test]
fn an_attach_skips_a_state_the_controller_already_holds() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let attach = |relay: &mut DurableRelay, id: &str, known: Option<&str>| {
        let latest = relay.latest_ordinal();
        relay
            .handle(relay_request(
                id,
                RelayRequest::Attach {
                    after_ordinal: latest,
                    after_digest: relay.digest_at(latest).unwrap().unwrap(),
                    known_state_digest: known.map(str::to_owned),
                },
            ))
            .body
    };
    let full = |body: RelayResponseBody| match body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::Attached {
                    state,
                    state_digest,
                    ..
                },
        } => (state, state_digest),
        other => panic!("expected the whole state, got {other:?}"),
    };
    let (state, digest) = full(attach(&mut relay, "first", None));
    let digest = digest.expect("protocol 57 names the state's digest");
    assert_eq!(digest, mj_core::relay::relay_state_digest(&state).unwrap());
    assert!(matches!(
        attach(&mut relay, "unchanged", Some(&digest)),
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::AttachedWithKnownState { .. }
        }
    ));
    let (_, again) = full(attach(&mut relay, "stale", Some("stale")));
    assert_eq!(again.as_deref(), Some(digest.as_str()));

    relay
        .record_observation(RelayObservation::Warning {
            message: "the state moves on".into(),
        })
        .unwrap();
    let (_, changed) = full(attach(&mut relay, "changed", Some(&digest)));
    assert_ne!(changed.as_deref(), Some(digest.as_str()));
}

#[test]
fn relay_runs_queued_prompts_in_order_without_a_controller() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "command-one", prompt("one"));
    submit_relay(&mut relay, "command-two", prompt("two"));
    submit_relay(&mut relay, "command-three", prompt("three"));

    let first = relay.claim_pending_commands(true).unwrap();
    assert_eq!(first.len(), 1);
    assert_eq!(first[0].command_id, "command-one");
    relay
        .record_command_completed(
            "command-one",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    let second = relay.claim_pending_commands(true).unwrap();
    assert_eq!(second.len(), 1);
    assert_eq!(second[0].command_id, "command-two");

    // Recovery resumes the interrupted turn before the durable offline queue.
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let continuation = relay.claim_pending_commands(true).unwrap();
    assert_eq!(continuation.len(), 1);
    assert_eq!(
        continuation[0].command_id,
        super::commands::restart_continuation_id("command-two")
    );
    relay
        .record_command_completed(
            &continuation[0].command_id,
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                usage: None,
                work_facts: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let third = relay.claim_pending_commands(true).unwrap();
    assert_eq!(third.len(), 1);
    assert_eq!(third[0].command_id, "command-three");
    assert!(retained_events(&relay).iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandInterrupted { command_id, .. }
            if command_id == "command-two"
    )));
}

#[test]
fn duplicate_image_command_is_idempotent_after_attachment_loss() {
    let temp = tempfile::tempdir().unwrap();
    let store = mj_core::attachment::AttachmentStore::worker(temp.path());
    let bytes = b"\x89PNG\r\n\x1a\nverified-image".to_vec();
    let reference =
        mj_core::attachment::AttachmentRef::new(&bytes, "image/png".into(), 100, 100).unwrap();
    store.install(&reference, &bytes).unwrap();
    let command = RelayCommand::Prompt {
        prompt: vec![reference.content_block()],
    };
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let ordinal = submit_relay(&mut relay, "image-command", command.clone());
    fs::remove_file(store.root().join(&reference.sha256)).unwrap();
    let latest_before_retry = relay.latest_ordinal();

    let response = relay.handle(relay_request(
        "image-command-retry",
        RelayRequest::Submit {
            command_id: "image-command".into(),
            command,
        },
    ));
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Accepted {
                command_id,
                ordinal: accepted_ordinal,
            }
        } if command_id == "image-command" && accepted_ordinal == ordinal
    ));
    assert_eq!(relay.latest_ordinal(), latest_before_retry);
}

fn successful_shell(command: &str, stdout: &str) -> UserShellResult {
    UserShellResult {
        command: command.to_owned(),
        stdout: stdout.to_owned(),
        stderr: String::new(),
        stdout_truncated: false,
        stderr_truncated: false,
        exit_code: Some(0),
        signal: None,
        duration_ms: 12,
        status: UserShellStatus::Exited,
        error: None,
    }
}

#[test]
fn shell_runs_during_an_active_turn_and_barriers_the_later_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "prompt-command-1", prompt("first"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "prompt-command-1"
    );
    submit_relay(
        &mut relay,
        "shell-command-01",
        RelayCommand::RunUserShell {
            command: "printf ready".into(),
        },
    );
    submit_relay(&mut relay, "prompt-command-2", prompt("after shell"));

    let shell = relay.claim_pending_user_shell_commands_up_to(4).unwrap();
    assert_eq!(shell[0].command_id, "shell-command-01");
    relay
        .record_command_completed(
            "prompt-command-1",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .record_command_completed(
            "shell-command-01",
            RelayCommandOutcome::UserShell {
                result: successful_shell("printf ready", "ready"),
            },
        )
        .unwrap();
    let prompt = relay.claim_pending_commands(true).unwrap();
    assert_eq!(prompt[0].command_id, "prompt-command-2");
    assert!(
        prompt[0]
            .hidden_prompt_context
            .as_deref()
            .is_some_and(
                |context| context.contains("<user_shell_command>") && context.contains("ready")
            )
    );
}

#[test]
fn a_prompt_accepted_before_a_shell_keeps_priority_and_does_not_consume_it() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "prompt-command-1", prompt("first"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "prompt-command-2", prompt("already queued"));
    submit_relay(
        &mut relay,
        "shell-command-01",
        RelayCommand::RunUserShell {
            command: "printf later".into(),
        },
    );
    relay.claim_pending_user_shell_commands_up_to(4).unwrap();
    relay
        .record_command_completed(
            "prompt-command-1",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();

    let prompt = relay.claim_pending_commands(true).unwrap();
    assert_eq!(prompt[0].command_id, "prompt-command-2");
    assert!(prompt[0].hidden_prompt_context.is_none());
}

#[test]
fn a_shell_cancelled_before_launch_still_reaches_the_next_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "shell-command-01",
        RelayCommand::RunUserShell {
            command: "sleep 60".into(),
        },
    );
    submit_relay(
        &mut relay,
        "cancel-shell-01",
        RelayCommand::CancelUserShell {
            shell_command_id: "shell-command-01".into(),
        },
    );

    let claimed = relay.claim_pending_user_shell_commands_up_to(4).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "cancel-shell-01");
    relay
        .record_command_interrupted(
            "shell-command-01",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "shell command was cancelled before it started",
        )
        .unwrap();
    relay
        .record_command_completed("cancel-shell-01", RelayCommandOutcome::UserShellCancelled)
        .unwrap();

    submit_relay(&mut relay, "prompt-command-1", prompt("what happened?"));
    let prompt = relay.claim_pending_commands(true).unwrap();
    assert!(
        prompt[0]
            .hidden_prompt_context
            .as_deref()
            .is_some_and(|context| {
                context.contains("status: interrupted")
                    && context.contains("cancelled before it started")
            })
    );
}

#[test]
fn claims_wait_for_the_current_acp_session_configuration() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "wait-for-config", prompt("later"));

    assert!(relay.claim_pending_commands(false).unwrap().is_empty());
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "wait-for-config");
}

#[test]
fn checkpoint_barrier_pauses_offline_prompt_promotion_until_release() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "barrier-command",
        RelayCommand::BeginCheckpoint {
            reason: Some("test".into()),
            preserves_uncertain_steering: false,
        },
    );
    submit_relay(&mut relay, "after-barrier", prompt("later"));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "barrier-command");
    relay.record_checkpoint_ready("barrier-command").unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(relay.operational_state().active_prompt.is_none());

    submit_relay(
        &mut relay,
        "release-command",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "barrier-command".into(),
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "after-barrier");
}

#[test]
fn controller_disconnect_cannot_leave_checkpoint_barrier_paused() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "barrier-disconnect",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    submit_relay(&mut relay, "queued-offline", prompt("continue"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay.record_checkpoint_ready("barrier-disconnect").unwrap();

    let cancelled = relay
        .cancel_checkpoint_barrier_on_disconnect("barrier-disconnect")
        .unwrap();
    assert!(crate::relay::test_support::retained_events(&relay).iter().any(|event| matches!(&event.observation,
        RelayObservation::CommandInterrupted { reason: Some(mj_core::event_outcome::OutcomeReason::ControllerDisconnected), command_id, .. } if command_id == "barrier-disconnect")));
    assert!(cancelled.is_some());
    assert!(relay.operational_state().checkpoint_barrier.is_none());
    let next = relay.claim_pending_commands(true).unwrap();
    assert_eq!(next.len(), 1);
    assert_eq!(next[0].command_id, "queued-offline");
}

/// The controller releases dispatch once the archive exists on the target,
/// long before that archive is installed. Journal history must stay put
/// until an installed archive covers it.
#[test]
fn releasing_a_checkpoint_resumes_dispatch_without_moving_the_recovery_floor() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let ready = ready_checkpoint(&mut relay, "released-barrier");
    submit_relay(&mut relay, "queued-during-release", prompt("later"));
    attach_relay(&mut relay, "attach-release", 0);
    acknowledge_relay(&mut relay, "ack-release", ready.ordinal);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let floor_before = relay.snapshot.recovery_floor_ordinal;
    let retained_before = relay.snapshot.retained_through();

    submit_relay(
        &mut relay,
        "release-command",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "released-barrier".into(),
        },
    );

    assert!(relay.operational_state().checkpoint_barrier.is_none());
    assert!(relay.operational_state().checkpoint_ready.is_none());
    assert_eq!(relay.snapshot.recovery_floor_ordinal, floor_before);
    assert_eq!(relay.snapshot.retained_through(), retained_before);
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "queued-during-release");
    // The released barrier is terminal, so the controller connection that
    // opened it can drop without cancelling anything.
    assert!(
        relay
            .cancel_checkpoint_barrier_on_disconnect("released-barrier")
            .unwrap()
            .is_none()
    );
}

#[test]
fn releasing_a_checkpoint_requires_that_exact_ready_barrier() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let missing = submit_release(&mut relay, "release-without-barrier", "no-such-barrier");
    assert!(matches!(
        missing.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));

    submit_relay(
        &mut relay,
        "unready-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let unready = submit_release(&mut relay, "release-unready", "unready-barrier");
    assert!(matches!(
        unready.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));

    relay.record_checkpoint_ready("unready-barrier").unwrap();
    let wrong = submit_release(&mut relay, "release-wrong", "another-barrier");
    assert!(matches!(
        wrong.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));
    assert_eq!(
        relay.operational_state().checkpoint_barrier.as_deref(),
        Some("unready-barrier")
    );
}

/// Legacy archive coverage remains validated, independently of journal retention.
#[test]
fn legacy_recovery_floor_advances_only_forward_without_controlling_retention() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let ready = ready_checkpoint(&mut relay, "installed-barrier");
    submit_relay(
        &mut relay,
        "release-installed",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "installed-barrier".into(),
        },
    );
    let mismatched = submit_floor(
        &mut relay,
        "floor-wrong-digest",
        RelayCursor {
            ordinal: ready.ordinal,
            digest: "b".repeat(64),
        },
    );
    assert!(matches!(
        mismatched.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));
    let beyond_frontier = RelayCursor {
        ordinal: relay.latest_ordinal() + 1,
        digest: relay.snapshot.latest_digest.clone(),
    };
    let ahead = submit_floor(&mut relay, "floor-ahead", beyond_frontier);
    assert!(matches!(
        ahead.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));
    assert_eq!(relay.snapshot.recovery_floor_ordinal, 0);

    submit_relay(
        &mut relay,
        "floor-installed",
        RelayCommand::AdvanceRecoveryFloor {
            through: ready.clone(),
        },
    );
    assert_eq!(relay.snapshot.recovery_floor_ordinal, ready.ordinal);
    assert_eq!(relay.snapshot.recovery_floor_digest, ready.digest);
    assert_eq!(relay.snapshot.retained_through(), 0);

    let backwards = submit_floor(
        &mut relay,
        "floor-backwards",
        RelayCursor {
            ordinal: 0,
            digest: RELAY_EVENT_GENESIS_DIGEST.to_owned(),
        },
    );
    assert!(matches!(
        backwards.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));
    assert_eq!(relay.snapshot.recovery_floor_ordinal, ready.ordinal);
    let acknowledged = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "ack-floor", acknowledged);
    assert_eq!(relay.snapshot.retained_through(), acknowledged);
}

/// The legacy one-step completion is unchanged: it both resumes dispatch
/// and advances the recovery floor.
#[test]
fn completing_a_checkpoint_still_resumes_dispatch_and_advances_the_floor() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let ready = ready_checkpoint(&mut relay, "completed-barrier");
    submit_relay(&mut relay, "queued-during-completion", prompt("later"));
    attach_relay(&mut relay, "attach-completion", 0);
    acknowledge_relay(&mut relay, "ack-completion", ready.ordinal);

    submit_relay(
        &mut relay,
        "complete-command",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "completed-barrier".into(),
        },
    );

    assert!(relay.operational_state().checkpoint_barrier.is_none());
    assert_eq!(relay.snapshot.recovery_floor_ordinal, ready.ordinal);
    assert_eq!(relay.snapshot.retained_through(), ready.ordinal);
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "queued-during-completion");
}

#[test]
fn checkpoint_barriers_are_serialized_and_only_exact_completion_releases_them() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "first-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    submit_relay(
        &mut relay,
        "second-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );

    let first = relay.claim_pending_commands(true).unwrap();
    assert_eq!(first.len(), 1);
    assert_eq!(first[0].command_id, "first-barrier");
    relay.record_checkpoint_ready("first-barrier").unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    let wrong = relay.handle(relay_request(
        "wrong-completion",
        RelayRequest::Submit {
            command_id: "wrong-complete-command".into(),
            command: RelayCommand::CompleteCheckpoint {
                barrier_command_id: "second-barrier".into(),
            },
        },
    ));
    assert!(matches!(
        wrong.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));

    submit_relay(
        &mut relay,
        "complete-first",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "first-barrier".into(),
        },
    );
    let second = relay.claim_pending_commands(true).unwrap();
    assert_eq!(second.len(), 1);
    assert_eq!(second[0].command_id, "second-barrier");
}

#[test]
fn checkpoint_waits_for_earlier_queued_control_and_freezes_later_control() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "config-before",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "before".into(),
        },
    );
    submit_relay(
        &mut relay,
        "control-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );

    let control = relay.claim_pending_commands(true).unwrap();
    assert_eq!(control.len(), 1);
    assert_eq!(control[0].command_id, "config-before");
    relay
        .record_command_completed("config-before", RelayCommandOutcome::Configured)
        .unwrap();
    assert_eq!(relay.operational_state().config["model"], "before");

    let barrier = relay.claim_pending_commands(true).unwrap();
    assert_eq!(barrier.len(), 1);
    assert_eq!(barrier[0].command_id, "control-barrier");
    relay.record_checkpoint_ready("control-barrier").unwrap();
    submit_relay(
        &mut relay,
        "config-after",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "after".into(),
        },
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    submit_relay(
        &mut relay,
        "complete-control-barrier",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "control-barrier".into(),
        },
    );
    let later = relay.claim_pending_commands(true).unwrap();
    assert_eq!(later.len(), 1);
    assert_eq!(later[0].command_id, "config-after");
}

#[test]
fn a_repeated_notice_append_still_leaves_one_conversation_line() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let text = "The working tree moved while this session was stopped.";
    submit_relay(
        &mut relay,
        "resume-notice-1",
        RelayCommand::RecordNotice { text: text.into() },
    );
    // Stand in for a retry that re-appended the notice after a transient
    // persistence failure reported a durable append as unfinished.
    relay
        .append_relay_event(
            Some("resume-notice-1"),
            RelayObservation::Notice {
                message: text.into(),
            },
        )
        .unwrap();

    let mut session = mj_core::state::MaterializedSession::empty(SESSION);
    for event in relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap() {
        let projected = mj_transcript::projection::project_relay_event(&session, &event).unwrap();
        mj_transcript::projection::apply_committed_projection_event(
            &mut session,
            &event,
            projected.mutation,
        )
        .unwrap();
    }

    assert_eq!(session.transcript.len(), 1);
}

#[test]
fn codex_replies_preserve_the_user_turn_and_only_autonomous_work_adds_a_notice() {
    use mj_core::state::{MaterializedExecutionState, MaterializedSession};
    use mj_core::transcript::HARNESS_TURN_ITEM_PREFIX;

    for goal in [
        serde_json::Value::Null,
        serde_json::json!({"objective":"finish","status":"active","createdAt":1}),
    ] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        relay.set_harness_turn_policy(HarnessTurnPolicy::CodexAdapter);
        let metadata = |status, turn_id| {
            serde_json::from_value::<SessionUpdate>(serde_json::json!({
                "sessionUpdate":"session_info_update",
                "_meta": {
                    "goal":goal,
                    "execution":{"version":1,"status":status,"turnId":turn_id}
                }
            }))
            .unwrap()
        };
        let project = |relay: &DurableRelay| {
            let mut session = MaterializedSession::empty(SESSION);
            for event in relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap() {
                let projected =
                    mj_transcript::projection::project_relay_event(&session, &event).unwrap();
                mj_transcript::projection::apply_committed_projection_event(
                    &mut session,
                    &event,
                    projected.mutation,
                )
                .unwrap();
            }
            session
        };
        let marker_count = |session: &MaterializedSession| {
            session
                .transcript
                .iter()
                .filter(|item| item.stable_id.starts_with(HARNESS_TURN_ITEM_PREFIX))
                .count()
        };
        let command_id = "00000000000000000000000000000001";
        submit_relay(
            &mut relay,
            command_id,
            prompt("Are those problems captured in a ticket?"),
        );
        relay.claim_pending_commands(true).unwrap();
        let before = project(&relay);
        assert!(before.active_turn.is_some());
        for _ in 0..2 {
            relay
                .record_session_update(metadata("running", "reply"))
                .unwrap();
        }
        let replying = project(&relay);
        assert_eq!(marker_count(&replying), 0);
        assert_eq!(replying.active_turn, before.active_turn);
        assert_eq!(replying.execution, before.execution);
        assert_eq!(replying.transcript, before.transcript);

        // Native execution can outlast the ACP prompt result. Suppressing
        // the notice must not settle that work or permit replacement.
        relay
            .record_command_completed(
                command_id,
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            )
            .unwrap();
        let running = project(&relay);
        assert!(running.active_turn.is_none());
        assert!(matches!(
            running.execution,
            MaterializedExecutionState::Running { .. }
        ));
        assert_eq!(marker_count(&running), 0);
        let operational = relay.operational_state();
        assert!(!operational.safe_to_replace(mj_core::config::HarnessKind::Codex));
        assert!(!operational.safe_for_checkpoint(mj_core::config::HarnessKind::Codex));
        relay
            .record_session_update(metadata("idle", "reply"))
            .unwrap();
        assert_eq!(project(&relay).execution, MaterializedExecutionState::Idle);

        for _ in 0..2 {
            relay
                .record_session_update(metadata("running", "autonomous"))
                .unwrap();
        }
        assert_eq!(marker_count(&project(&relay)), 1);
        relay
            .record_session_update(metadata("idle", "autonomous"))
            .unwrap();
        let settled = project(&relay);
        assert_eq!(marker_count(&settled), 1);
        assert_eq!(settled.execution, MaterializedExecutionState::Idle);
        assert_eq!(settled.transcript, project(&relay).transcript);
    }
}

// Hard-won: #1450 review: autonomous outcomes must preserve turn identity and queued work.
#[test]
fn codex_goal_turns_block_replacement_after_the_prompt_finishes() {
    use mj_core::config::HarnessKind;
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::CodexAdapter);
    let metadata = |meta| {
        serde_json::from_value::<SessionUpdate>(
            serde_json::json!({"sessionUpdate":"session_info_update","_meta":meta}),
        )
        .unwrap()
    };
    assert!(
        !relay
            .operational_state()
            .safe_to_replace(HarnessKind::Codex)
    );
    submit_relay(
        &mut relay,
        "00000000000000000000000000000001",
        prompt("/goal finish"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay.record_session_update(metadata(serde_json::json!({"goal":{"objective":"finish","status":"active","createdAt":1},"execution":{"version":1,"status":"running","turnId":"autonomous"}}))).unwrap();
    relay
        .record_command_completed(
            "00000000000000000000000000000001",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    let state = relay.operational_state();
    assert!(state.active_prompt.is_none());
    assert!(relay.originating_command_id().is_none());
    let completion = state.turn_completion.clone();
    assert!(state.harness_turn.is_some());
    assert_eq!(state.execution, RelayExecutionState::Running);
    assert!(!state.safe_to_replace(HarnessKind::Codex));
    assert!(!state.safe_for_checkpoint(HarnessKind::Codex));
    submit_relay(&mut relay, "stop-tail", RelayCommand::CancelTurn);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed("stop-tail", RelayCommandOutcome::Cancelled)
        .unwrap();
    assert!(relay.snapshot.cancelling_harness_turn.is_none());
    relay
        .record_session_update(metadata(
            serde_json::json!({"execution":{"version":1,"status":"idle","turnId":"autonomous"}}),
        ))
        .unwrap();
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Idle
    );
    assert_eq!(relay.operational_state().turn_completion, completion);
    assert!(matches!(
        observations(&relay).last(),
        Some(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            ..
        })
    ));
    assert!(
        !relay
            .operational_state()
            .safe_to_replace(HarnessKind::Codex),
        "between goal turns is not safe to kill"
    );
    relay
        .record_session_update(metadata(
            serde_json::json!({"execution":{"version":1,"status":"running","turnId":"next"}}),
        ))
        .unwrap();
    let start = relay
        .snapshot
        .autonomous_harness_turn()
        .unwrap()
        .first_ordinal;
    submit_relay(&mut relay, "stop-goal", RelayCommand::CancelTurn);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed("stop-goal", RelayCommandOutcome::Cancelled)
        .unwrap();
    relay
        .record_session_update(metadata(
            serde_json::json!({"execution":{"version":1,"status":"idle","turnId":"next"}}),
        ))
        .unwrap();
    assert!(
        matches!(observations(&relay).last(), Some(RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }) if turn.start_ordinal == start && turn.stop_reason == "cancelled")
    );
    drop(relay);
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    assert!(relay.operational_state().goal.active());
    assert!(!relay.operational_state().goal.synchronized());
    relay
        .record_session_update(metadata(
            serde_json::json!({"goal":null,"execution":{"version":1,"status":"idle"}}),
        ))
        .unwrap();
    assert!(
        relay
            .operational_state()
            .safe_to_replace(HarnessKind::Codex)
    );
}

/// Build a relay that models the turns Claude Code starts on its own.
fn claude_relay(root: &std::path::Path) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION, "1.0.0").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
    relay.snapshot.native_session_id = Some("root".into());
    relay
}

#[test]
fn autonomous_spawn_and_output_share_one_durable_turn_in_either_order() {
    for output_first in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        if output_first {
            relay.record_session_update(tool_call_update()).unwrap();
        }
        // Native children may reuse task IDs without owning the root turn.
        relay
            .air_task_changed(
                "child".into(),
                crate::acp::AirTaskUpdate::TurnSpawned {
                    task_id: "turn-a".into(),
                    replayed: false,
                },
            )
            .unwrap();
        relay
            .apply_claude_task_fixture("turn-a".into(), true, true, false, false)
            .unwrap();
        let turn = relay.snapshot.harness_turn.unwrap();
        relay
            .air_task_changed(
                "child".into(),
                crate::acp::AirTaskUpdate::Finished {
                    task_id: "turn-a".into(),
                    settled: true,
                    failed: false,
                },
            )
            .unwrap();
        assert_eq!(
            relay.snapshot.harness_turn.unwrap().first_ordinal,
            turn.first_ordinal
        );
        assert!(relay.task_settled_at_ms.is_none());
        assert_eq!(relay.turn_task_ordinal("turn-a"), Some(turn.first_ordinal));
        assert!(matches!(
            mj_core::activity::classify(&relay.activity_facts()),
            mj_core::activity::ActivityState::Turn { .. }
        ));
        if !output_first {
            assert!(matches!(
                observations(&relay).as_slice(),
                [RelayObservation::HarnessTurnStarted { .. }]
            ));
            relay.record_session_update(tool_call_update()).unwrap();
        }
        relay
            .apply_claude_task_fixture("turn-a".into(), true, true, false, false)
            .unwrap();
        assert_eq!(
            relay.snapshot.harness_turn.unwrap().first_ordinal,
            turn.first_ordinal
        );
        assert_eq!(
            observations(&relay)
                .iter()
                .filter(|event| matches!(event, RelayObservation::HarnessTurnStarted { .. }))
                .count(),
            1
        );
        relay
            .apply_claude_task_fixture("turn-a".into(), false, false, true, false)
            .unwrap();
        // A duplicate old task end cannot settle a later autonomous cycle.
        relay
            .apply_claude_task_fixture("turn-b".into(), true, true, false, false)
            .unwrap();
        let next = relay.snapshot.harness_turn.unwrap().first_ordinal;
        relay
            .apply_claude_task_fixture("turn-a".into(), true, true, false, false)
            .unwrap();
        relay
            .apply_claude_task_fixture("turn-a".into(), false, false, true, false)
            .unwrap();
        assert_eq!(relay.snapshot.harness_turn.unwrap().first_ordinal, next);
        assert!(relay.task_settled_at_ms.is_none());
        relay
            .apply_claude_task_fixture("turn-b".into(), false, false, true, false)
            .unwrap();
        assert!(relay.snapshot.harness_turn.is_none());
    }
}

#[test]
fn an_autonomous_task_end_after_output_releases_its_queued_prompt_once() {
    for (settled, failed) in [(true, false), (true, true), (false, false)] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
        relay
            .apply_claude_task_fixture("silent-turn".into(), true, true, false, false)
            .unwrap();
        relay.record_session_update(tool_call_update()).unwrap();
        submit_relay(&mut relay, "next-prompt", prompt("answer next"));
        assert!(relay.claim_pending_commands(true).unwrap().is_empty());
        // Every terminal state ends its own turn and preserves its outcome.
        relay
            .air_task_changed(
                relay.snapshot.native_session_id.clone().unwrap(),
                crate::acp::AirTaskUpdate::Finished {
                    task_id: "silent-turn".into(),
                    settled,
                    failed,
                },
            )
            .unwrap();
        // Repeated terminal edges still name an autonomous task, never a new
        // background-task completion or a second completion boundary.
        relay
            .apply_claude_task_fixture("silent-turn".into(), false, false, true, false)
            .unwrap();
        relay
            .claude_turn_result(&cycle_result("task-notification"))
            .unwrap();
        assert!(relay.snapshot.harness_turn.is_none());
        assert!(relay.task_settled_at_ms.is_none());
        assert_eq!(
            relay.claim_pending_commands(true).unwrap()[0].command_id,
            "next-prompt"
        );
        assert!(relay.claim_pending_commands(true).unwrap().is_empty());
        assert!(matches!(
            observations(&relay)[0],
            RelayObservation::HarnessTurnStarted { .. }
        ));
        assert_eq!(
            observations(&relay)
                .iter()
                .filter(|event| matches!(event, RelayObservation::HarnessTurnSettled { .. }))
                .count(),
            1
        );
    }
}

// Hard-won: agentclientprotocol/claude-agent-acp#1390: a num_turns 0 placeholder result closed an announced autonomous turn early.
#[test]
fn autonomous_results_keep_the_turn_and_queued_prompt_until_task_end() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .apply_claude_task_fixture("turn".into(), true, true, false, false)
        .unwrap();
    let ordinal = relay.snapshot.harness_turn.unwrap().first_ordinal;
    submit_relay(&mut relay, "queued-prompt", prompt("next"));
    let mut placeholder = cycle_result("task-notification");
    placeholder.num_turns = 0;
    relay.claude_turn_result(&placeholder).unwrap();
    assert_eq!(relay.snapshot.harness_turn.unwrap().first_ordinal, ordinal);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay.record_session_update(tool_call_update()).unwrap();
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    assert_eq!(relay.snapshot.harness_turn.unwrap().first_ordinal, ordinal);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .apply_claude_task_fixture("turn".into(), false, false, true, false)
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "queued-prompt"
    );
    let events = observations(&relay);
    assert_eq!(
        events
            .iter()
            .filter(|event| matches!(event, RelayObservation::HarnessTurnStarted { .. }))
            .count(),
        1
    );
    assert_eq!(
        events
            .iter()
            .filter(|event| matches!(event, RelayObservation::HarnessTurnSettled { .. }))
            .count(),
        1
    );
}

#[test]
fn autonomous_placeholder_without_output_settles_on_task_end() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .apply_claude_task_fixture("turn".into(), true, true, false, false)
        .unwrap();
    let mut placeholder = cycle_result("task-notification");
    placeholder.num_turns = 0;
    relay.claude_turn_result(&placeholder).unwrap();
    assert!(relay.snapshot.harness_turn.is_some());
    relay
        .apply_claude_task_fixture("turn".into(), false, false, true, false)
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(
        observations(&relay)
            .iter()
            .filter(|event| matches!(event, RelayObservation::HarnessTurnSettled { .. }))
            .count(),
        1
    );
}

// Hard-won: agentclientprotocol/claude-agent-acp#1453: trailing cycle events closed the next autonomous turn early.
#[test]
fn trailing_results_and_old_task_ends_cannot_settle_the_next_announced_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .apply_claude_task_fixture("turn-a".into(), true, true, false, false)
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    relay
        .apply_claude_task_fixture("turn-a".into(), false, false, true, false)
        .unwrap();
    relay
        .apply_claude_task_fixture("turn-b".into(), true, true, false, false)
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    let ordinal = relay.snapshot.harness_turn.unwrap().first_ordinal;
    assert_eq!(relay.turn_task_ordinal("turn-b"), Some(ordinal));
    submit_relay(&mut relay, "queued-prompt", prompt("next"));
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    relay
        .apply_claude_task_fixture("turn-a".into(), false, false, true, false)
        .unwrap();
    assert_eq!(relay.snapshot.harness_turn.unwrap().first_ordinal, ordinal);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .apply_claude_task_fixture("turn-b".into(), false, false, true, false)
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(
        observations(&relay)
            .iter()
            .filter(|event| matches!(event, RelayObservation::HarnessTurnSettled { .. }))
            .count(),
        2
    );
}

#[test]
fn replayed_autonomous_spawn_and_untyped_end_leave_no_imminent_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.set_acp_ready(true);
    relay
        .apply_claude_task_fixture("replayed".into(), true, true, false, true)
        .unwrap();
    assert_eq!(relay.turn_task_ordinal("replayed"), None);
    relay
        .apply_claude_task_fixture("replayed".into(), false, false, true, false)
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(relay.task_settled_at_ms.is_none());
    assert!(relay.operational_state().is_quiet());
    assert!(!observations(&relay).iter().any(|event| matches!(
        event,
        RelayObservation::HarnessTurnStarted { .. } | RelayObservation::HarnessTurnSettled { .. }
    )));
}

#[test]
fn zero_turn_results_only_settle_turns_without_an_announced_task() {
    for bound in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        if bound {
            relay
                .apply_claude_task_fixture("turn".into(), true, true, false, false)
                .unwrap();
        } else {
            relay.record_session_update(tool_call_update()).unwrap();
        }
        let mut result = cycle_result("task-notification");
        result.num_turns = 0;
        result.is_error = bound;
        relay.claude_turn_result(&result).unwrap();
        if bound {
            assert!(relay.snapshot.harness_turn.is_some());
            relay
                .apply_claude_task_fixture("turn".into(), false, false, false, false)
                .unwrap();
        }
        assert!(relay.snapshot.harness_turn.is_none());
    }
}

#[test]
fn an_autonomous_task_end_leaves_a_prompt_that_took_ownership_running() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .apply_claude_task_fixture("turn-a".into(), true, true, false, false)
        .unwrap();
    // Legacy overlap: a queued mj prompt has already reached the bridge.
    submit_relay(&mut relay, "owner-prompt", prompt("continue"));
    relay
        .record_observation(RelayObservation::CommandStarted {
            command_id: "owner-prompt".into(),
            started_at_ms: 42,
        })
        .unwrap();
    relay
        .apply_claude_task_fixture("turn-b".into(), true, true, false, false)
        .unwrap();
    assert_eq!(relay.turn_task_ordinal("turn-b"), None);
    relay
        .apply_claude_task_fixture("turn-b".into(), false, false, true, false)
        .unwrap();
    relay
        .apply_claude_task_fixture("turn-a".into(), false, false, true, false)
        .unwrap();
    assert_eq!(
        relay.snapshot.active_prompt.as_ref().unwrap().command_id,
        "owner-prompt"
    );
    assert!(relay.snapshot.harness_turn.is_some());
    assert_eq!(relay.snapshot.execution, RelayExecutionState::Running);
    assert!(
        !observations(&relay)
            .iter()
            .any(|event| matches!(event, RelayObservation::HarnessTurnSettled { .. }))
    );
}

#[test]
fn restarting_a_silent_autonomous_turn_clears_its_process_local_binding() {
    let temp = tempfile::tempdir().unwrap();
    let ordinal = {
        let mut relay = claude_relay(temp.path());
        relay
            .apply_claude_task_fixture("old-turn".into(), true, true, false, false)
            .unwrap();
        relay.snapshot.harness_turn.unwrap().first_ordinal
    };
    let mut relay = claude_relay(temp.path());
    assert_eq!(relay.snapshot.harness_turn.unwrap().first_ordinal, ordinal);
    assert!(relay.air_tasks.is_empty());
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(relay.snapshot.execution, RelayExecutionState::Idle);
}

fn tool_call_update() -> SessionUpdate {
    SessionUpdate::ToolCall(agent_client_protocol::v1::schema::ToolCall::new(
        "call-1", "Bash",
    ))
}

/// The `usage_update` the Claude adapter sends when an SDK cycle ends and
/// the cycle produced assistant usage.
fn origin_marker(origin: &str) -> SessionUpdate {
    let mut usage = agent_client_protocol::v1::schema::UsageUpdate::new(10, 200);
    usage.meta = Some(
        serde_json::from_value(serde_json::json!({
            "_claude/origin": {"kind": origin},
        }))
        .unwrap(),
    );
    SessionUpdate::UsageUpdate(usage)
}

/// The SDK `result` that ends a Claude Code model cycle.
fn cycle_result(origin: &str) -> mj_core::acp::ClaudeTurnResult {
    mj_core::acp::ClaudeTurnResult::from_sdk_message(&serde_json::json!({
        "type": "result", "subtype": "success", "is_error": false, "num_turns": 1,
        "stop_reason": "end_turn", "result": "done",
        "usage": {"input_tokens": 10, "output_tokens": 5},
        "origin": {"kind": origin},
    }))
    .unwrap()
    .unwrap()
}

fn observations(relay: &DurableRelay) -> Vec<RelayObservation> {
    relay
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap()
        .into_iter()
        .map(|event| event.observation)
        .collect()
}

/// F18: a turn the harness started on its own that the provider refuses for
/// quota ends like any other cycle: the marker is gone, no tool is left in
/// flight and a prompt could start. (Session e33442fe's recovery was lost to a
/// checkpoint, not to a leftover fact; this pins that the facts are clean.)
// Hard-won: #1450 review: autonomous outcomes must preserve turn identity and queued work.
#[test]
fn a_harness_turn_refused_for_quota_ends_with_nothing_left_set() {
    for announced in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        if announced {
            relay
                .apply_claude_task_fixture("quota-turn".into(), true, true, false, false)
                .unwrap();
        }
        relay
            .record_session_update(agent_text_chunk(
                "You've hit your session limit \u{b7} resets 1:10pm",
            ))
            .unwrap();
        assert!(
            relay
                .operational_state()
                .facts()
                .harness_turn_started_at_ms
                .is_some()
        );
        let refusal = mj_core::acp::ClaudeTurnResult::from_sdk_message(&serde_json::json!({
            "type": "result", "subtype": "success", "is_error": true, "num_turns": 0,
            "stop_reason": "stop_sequence", "result": "You've hit your session limit",
            "usage": {"input_tokens": 0, "output_tokens": 0},
            "origin": {"kind": "task-notification"},
        }))
        .unwrap()
        .unwrap();
        relay.claude_turn_result(&refusal).unwrap();
        if announced {
            assert!(relay.snapshot.harness_turn.is_some());
            relay
                .air_task_changed(
                    "root".into(),
                    crate::acp::AirTaskUpdate::Finished {
                        task_id: "quota-turn".into(),
                        settled: true,
                        failed: true,
                    },
                )
                .unwrap();
        }
        // Hard-won: #1450 review: quota refusals were recorded as successful turns.
        assert!(
            matches!(observations(&relay).last(), Some(RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }) if turn.stop_reason == "error")
        );
        let facts = relay.operational_state().facts();
        assert_eq!(facts.harness_turn_started_at_ms, None);
        assert!(facts.tools_in_flight.is_empty());
        assert_eq!(facts.execution, RelayExecutionState::Idle);
        // The bare test relay has no ACP connection, the one fact that may differ.
        let ready = mj_core::activity::ActivityFacts {
            acp_ready: Some(true),
            ..facts
        };
        assert!(mj_core::activity::can_submit(&ready), "{ready:?}");
    }
}

// Hard-won: 6b6e684c: Claude cycles without an origin marker left sessions running until a later marker.
#[test]
fn agent_output_at_idle_opens_a_harness_turn_and_its_cycle_result_settles_it() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);

    relay.record_session_update(tool_call_update()).unwrap();

    let running = relay.operational_state();
    assert_eq!(running.execution, RelayExecutionState::Running);
    assert!(running.active_prompt.is_none(), "no prompt is in flight");
    let turn = running.harness_turn.expect("a harness turn is open");
    assert!(turn.started_at_ms > 0);
    assert_eq!(running.last_harness_turn_started_ordinal, Some(1));
    assert!(matches!(
        observations(&relay).as_slice(),
        [
            RelayObservation::HarnessTurnStarted { .. },
            RelayObservation::SessionUpdate { .. }
        ]
    ));

    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();

    let settled = relay.operational_state();
    assert_eq!(settled.execution, RelayExecutionState::Idle);
    assert!(settled.harness_turn.is_none());
    assert_eq!(
        settled.foreground_tool_started_at_ms, None,
        "the confirmed turn boundary clears any tool status the adapter left open"
    );
    assert_eq!(
        settled.last_harness_turn_started_ordinal,
        Some(1),
        "the started ordinal only moves forward, so a checkpoint can compare against it"
    );
    assert!(matches!(
        observations(&relay).last(),
        Some(RelayObservation::HarnessTurnSettled { origin, .. })
            if origin.as_deref() == Some("task-notification")
    ));
    relay.prepare_pending_assessment().unwrap();
    let (_, evidence, _) = relay
        .pending_replied_verdict()
        .expect("settled harness turn is classified");
    assert_eq!(
        evidence.phase,
        mj_core::activity::verdict::TurnPhase::Replied
    );
    assert!(relay.pending_replied_verdict().is_none());
}

/// The adapter's origin marker is left out when a cycle produced no
/// assistant usage, so it cannot be what ends a Claude turn. The result can:
/// Claude Code sends one for every cycle.
// Hard-won: 6b6e684c: Claude cycles without an origin marker left sessions running until a later marker.
#[test]
fn a_claude_harness_turn_settles_on_its_result_and_not_on_the_origin_marker() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());

    relay
        .record_session_update(agent_text_chunk("The build finished."))
        .unwrap();
    relay
        .record_session_update(origin_marker("task-notification"))
        .unwrap();
    let state = relay.operational_state();
    assert!(
        state.harness_turn.is_some(),
        "the marker alone settles nothing"
    );
    assert_eq!(state.execution, RelayExecutionState::Running);

    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    let state = relay.operational_state();
    assert!(state.harness_turn.is_none());
    assert_eq!(state.execution, RelayExecutionState::Idle);

    // A cycle that streams text but sends no marker still ends.
    relay
        .record_session_update(agent_text_chunk("One more thing."))
        .unwrap();
    assert!(relay.operational_state().harness_turn.is_some());
    relay.claude_turn_result(&cycle_result("human")).unwrap();
    assert!(relay.operational_state().harness_turn.is_none());
    assert!(matches!(
        observations(&relay).last(),
        Some(RelayObservation::HarnessTurnSettled { origin, prompt_in_flight: false, .. })
            if origin.as_deref() == Some("human")
    ));

    // A result with no turn open records nothing.
    let before = relay.operational_state().latest_ordinal;
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    assert_eq!(relay.operational_state().latest_ordinal, before);
}

/// Stop while Claude Code works on its own after a background task sends
/// `session/cancel`; an unanswered Stop ends even an announced turn after
/// the grace period. With nothing running, or during a Codex goal turn,
/// Stop is still refused.
// Hard-won: 4c379acf: Stop was unavailable while Claude ran a cycle started by a completed background task.
// Hard-won: #1530: an announced Claude turn whose task never ended ignored Stop and blocked the queue for hours.
#[test]
fn unanswered_stop_ends_an_announced_claude_turn_and_releases_its_task() {
    let refused = |relay: &mut DurableRelay, command_id: &str| {
        let response = relay.handle(relay_request(
            &format!("request-{command_id}"),
            RelayRequest::Submit {
                command_id: command_id.to_owned(),
                command: RelayCommand::Cancel,
            },
        ));
        match response.body {
            RelayResponseBody::Error { error } => error.message,
            body => panic!("Stop must be refused: {body:?}"),
        }
    };
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    assert_eq!(
        refused(&mut relay, "cancel-idle"),
        "there is no active prompt to cancel"
    );

    relay
        .apply_claude_task_fixture("silent-turn".into(), true, true, false, false)
        .unwrap();
    assert!(relay.operational_state().harness_turn.is_some());
    submit_relay(&mut relay, "queued-prompt", prompt("next"));
    submit_relay(&mut relay, "cancel-harness-turn", RelayCommand::Cancel);
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "cancel-harness-turn");
    relay
        .record_command_completed("cancel-harness-turn", RelayCommandOutcome::Cancelled)
        .unwrap();
    assert!(
        relay.operational_state().harness_turn.is_some(),
        "the applied stop waits for its grace period"
    );
    let ordinal = relay.snapshot.harness_turn.unwrap().first_ordinal;
    assert_eq!(relay.unanswered_harness_turn_stop(), Some(ordinal));
    assert!(relay.end_unanswered_harness_turn_stop(ordinal).unwrap());
    assert_eq!(relay.turn_task_ordinal("silent-turn"), None);
    assert!(
        relay.snapshot.assessment.is_some(),
        "queued work must not erase the autonomous turn assessment"
    );
    let state = relay.operational_state();
    assert!(state.harness_turn.is_none());
    assert_eq!(state.execution, RelayExecutionState::Idle);
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    relay
        .apply_claude_task_fixture("silent-turn".into(), false, false, false, false)
        .unwrap();
    assert!(relay.snapshot.active_prompt.is_some());
    relay
        .record_command_completed(
            "queued-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "end_turn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    // A raw result can precede trailing output. The detached task must not
    // settle the new turn, but another Stop must still be able to end it.
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    relay
        .record_session_update(agent_text_chunk("late output"))
        .unwrap();
    let late_ordinal = relay.snapshot.harness_turn.unwrap().first_ordinal;
    assert_ne!(late_ordinal, ordinal);
    relay
        .apply_claude_task_fixture("silent-turn".into(), false, false, false, false)
        .unwrap();
    assert_eq!(
        relay.snapshot.harness_turn.unwrap().first_ordinal,
        late_ordinal
    );
    submit_relay(&mut relay, "stop-late-output", RelayCommand::Cancel);
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .record_command_completed("stop-late-output", RelayCommandOutcome::Cancelled)
        .unwrap();
    assert_eq!(relay.unanswered_harness_turn_stop(), Some(late_ordinal));
    assert!(
        relay
            .end_unanswered_harness_turn_stop(late_ordinal)
            .unwrap()
    );

    // Announced ownership is process-local; replay retains the applied stop.
    let replay_temp = tempfile::tempdir().unwrap();
    let mut replay = claude_relay(replay_temp.path());
    replay
        .apply_claude_task_fixture("lost-task".into(), true, true, false, false)
        .unwrap();
    submit_relay(&mut replay, "stop-before-restart", RelayCommand::Cancel);
    replay.claim_pending_commands(true).unwrap();
    replay
        .record_command_completed("stop-before-restart", RelayCommandOutcome::Cancelled)
        .unwrap();
    let stopped = replay.unanswered_harness_turn_stop().unwrap();
    crate::relay::test_support::export_legacy_root(replay);
    // A pre-revision-24 snapshot has only the legacy continuation field.
    let state_path = replay_temp.path().join(mj_core::relay::RELAY_STATE_FILE);
    let mut legacy: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&state_path).unwrap()).unwrap();
    legacy["harness_turn"]
        .as_object_mut()
        .unwrap()
        .remove("autonomous");
    legacy["format_version"] = serde_json::json!(22);
    legacy["continuation"]["autonomous_turn_started"] = serde_json::json!(stopped);
    std::fs::write(&state_path, serde_json::to_vec(&legacy).unwrap()).unwrap();
    let mut replay = claude_relay(replay_temp.path());
    assert_eq!(replay.unanswered_harness_turn_stop(), Some(stopped));
    assert!(replay.end_unanswered_harness_turn_stop(stopped).unwrap());
    drop(replay);
    let replay = claude_relay(replay_temp.path());
    assert!(replay.snapshot.harness_turn.is_none());

    let codex = tempfile::tempdir().unwrap();
    let mut codex = DurableRelay::open(codex.path(), SESSION, "1.0.0").unwrap();
    codex.set_harness_turn_policy(HarnessTurnPolicy::CodexAdapter);
    codex
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    assert!(codex.operational_state().harness_turn.is_some());
    assert_eq!(
        refused(&mut codex, "cancel-codex"),
        "the agent is working on its own after a background task; there is no prompt to cancel"
    );
}

/// What the Claude adapter (claude-agent-acp 0.81.0, `dist/session-mode.js`,
/// `publishFallbackWarning`) sends as agent text while it answers a switch to
/// a model without Auto mode. Recorded in launch re-verification R4 (session
/// 7214842e…, transcript item 30) after `/model haiku` on a session with no
/// prompt yet.
const CLAUDE_AUTO_MODE_FALLBACK_TEXT: &str = "**Auto mode unavailable:** the selected model does not support Auto mode; using Accept edits instead.";

/// R4-2: the adapter's answer to a model change is not a model cycle, so no
/// result ever follows it. A turn opened for that text stayed Running for
/// minutes and nothing could stop it.
// Hard-won: c0f3babc: a model-change notice opened a phantom turn that no cycle result could settle.
#[test]
fn text_that_answers_a_model_change_opens_no_harness_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    submit_relay(&mut relay, "model-haiku", set_config("model", "haiku"));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "model-haiku");

    relay
        .apply_claude_task_fixture("config-turn".into(), true, true, false, false)
        .unwrap();
    relay
        .apply_claude_task_fixture("config-turn".into(), false, false, true, false)
        .unwrap();
    relay
        .record_session_update(agent_text_chunk(CLAUDE_AUTO_MODE_FALLBACK_TEXT))
        .unwrap();
    let state = relay.operational_state();
    assert!(
        state.harness_turn.is_none(),
        "the answer to a configuration request is not a turn"
    );
    assert_eq!(state.execution, RelayExecutionState::Idle);
    // As a notice row of its own since R8-5.
    assert!(
        observations(&relay).iter().any(|observation| matches!(
            observation,
            RelayObservation::Notice { message }
                if *message == CLAUDE_AUTO_MODE_FALLBACK_TEXT.replace("**", "")
        )),
        "the notice still reaches the conversation"
    );

    relay
        .record_observation(RelayObservation::ConfigurationUpdated {
            key: "model".into(),
            value: "haiku".into(),
        })
        .unwrap();
    relay
        .record_command_completed("model-haiku", RelayCommandOutcome::Configured)
        .unwrap();
    let state = relay.operational_state();
    assert!(state.harness_turn.is_none());
    assert_eq!(state.execution, RelayExecutionState::Idle);

    // Text with no request in flight is still Claude Code working on its own.
    relay
        .record_session_update(agent_text_chunk("The build finished."))
        .unwrap();
    assert!(relay.operational_state().harness_turn.is_some());
}

/// R4-2: a stop of a turn Claude Code never ran is answered by nothing, so
/// the relay ends that turn itself once the stop has had time to be answered.
/// A real cycle's result still ends the turn first.
// Hard-won: c0f3babc: a no-op stop left a phantom Claude turn working because no result would arrive.
#[test]
fn a_stop_the_harness_never_answers_ends_the_self_started_turn() {
    for command in [RelayCommand::Cancel, RelayCommand::CancelTurn] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        relay
            .record_session_update(agent_text_chunk(CLAUDE_AUTO_MODE_FALLBACK_TEXT))
            .unwrap();
        let turn = relay
            .operational_state()
            .harness_turn
            .expect("text at idle opens a turn");
        assert!(relay.unanswered_harness_turn_stop().is_none());

        submit_relay(&mut relay, "stop-phantom", command.clone());
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        relay
            .record_command_completed("stop-phantom", RelayCommandOutcome::Cancelled)
            .unwrap();
        let first_ordinal = relay
            .unanswered_harness_turn_stop()
            .expect("the applied stop waits for the harness to answer it");
        assert_eq!(
            relay.operational_state().harness_turn,
            Some(turn),
            "the turn stays open while the harness may still answer"
        );

        assert!(
            relay
                .end_unanswered_harness_turn_stop(first_ordinal)
                .unwrap(),
            "{command:?}"
        );
        let state = relay.operational_state();
        assert!(state.harness_turn.is_none());
        assert_eq!(state.execution, RelayExecutionState::Idle);
        assert!(matches!(
            observations(&relay).last(),
            Some(RelayObservation::HarnessTurnSettled {
                prompt_in_flight: false,
                ..
            })
        ));
        assert!(relay.unanswered_harness_turn_stop().is_none());
    }

    // The interrupted cycle's result arrives in time: nothing is left to end.
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .record_session_update(agent_text_chunk("Summarizing"))
        .unwrap();
    submit_relay(&mut relay, "stop-real", RelayCommand::CancelTurn);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed("stop-real", RelayCommandOutcome::Cancelled)
        .unwrap();
    let first_ordinal = relay.unanswered_harness_turn_stop().unwrap();
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    assert!(
        matches!(observations(&relay).last(), Some(RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }) if turn.stop_reason == "cancelled" && turn.start_ordinal == first_ordinal)
    );
    assert!(relay.unanswered_harness_turn_stop().is_none());
    let before = relay.operational_state().latest_ordinal;
    assert!(
        !relay
            .end_unanswered_harness_turn_stop(first_ordinal)
            .unwrap()
    );
    assert_eq!(relay.operational_state().latest_ordinal, before);

    // Hard-won: #1450 review: a result that beat the cancel's acknowledgement settled the stopped turn as finished
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .record_session_update(agent_text_chunk("Summarizing"))
        .unwrap();
    submit_relay(&mut relay, "stop-fast", RelayCommand::CancelTurn);
    relay.claim_pending_commands(true).unwrap();
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    assert!(
        matches!(observations(&relay).last(), Some(RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }) if turn.stop_reason == "cancelled")
    );
    relay
        .record_command_completed("stop-fast", RelayCommandOutcome::Cancelled)
        .unwrap();
    assert!(relay.snapshot.cancelling_harness_turn.is_none());
    assert!(relay.unanswered_harness_turn_stop().is_none());

    // A stop the runtime could not send leaves the turn to end as it does.
    relay
        .record_session_update(agent_text_chunk("Again"))
        .unwrap();
    submit_relay(&mut relay, "stop-refused", RelayCommand::CancelTurn);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_rejected(
            "stop-refused",
            mj_core::event_outcome::OutcomeReason::CommandFailed,
            "cancel ACP prompt: closed",
        )
        .unwrap();
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    assert!(
        matches!(observations(&relay).last(), Some(RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }) if turn.stop_reason == "end_turn")
    );

    // Hard-won: 3b2f0d538: a second stop downgraded an applied stop and its rejection cleared it
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .record_session_update(agent_text_chunk("Summarizing"))
        .unwrap();
    submit_relay(&mut relay, "stop-first", RelayCommand::CancelTurn);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed("stop-first", RelayCommandOutcome::Cancelled)
        .unwrap();
    submit_relay(&mut relay, "stop-second", RelayCommand::Cancel);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_rejected(
            "stop-second",
            mj_core::event_outcome::OutcomeReason::CommandFailed,
            "cancel ACP prompt: closed",
        )
        .unwrap();
    let first_ordinal = relay
        .unanswered_harness_turn_stop()
        .expect("the acknowledged first stop outlives the refused second one");
    // The target is journal state, so a restarted worker still has it.
    drop(relay);
    let mut relay = claude_relay(temp.path());
    assert_eq!(relay.unanswered_harness_turn_stop(), Some(first_ordinal));
    assert!(
        relay
            .end_unanswered_harness_turn_stop(first_ordinal)
            .unwrap()
    );
    assert!(
        matches!(observations(&relay).last(), Some(RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }) if turn.stop_reason == "cancelled")
    );
}

// Hard-won: 1389c545: Claude work without a prompt looked idle and allowed a recovery checkpoint mid-cycle.
#[test]
fn a_harness_turn_holds_the_checkpoint_barrier_until_it_settles() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    submit_relay(&mut relay, "typed-mid-turn", prompt("wait for the cycle"));

    submit_relay(
        &mut relay,
        "barrier-command",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    assert!(
        relay.claim_pending_commands(true).unwrap().is_empty(),
        "a turn the harness started on its own must keep the barrier queued"
    );
    assert_eq!(relay.operational_state().queued_prompts.len(), 1);
    assert!(
        !observations(&relay).iter().any(|observation| matches!(
            observation,
            RelayObservation::CommandStarted { command_id, .. }
                if command_id == "barrier-command" || command_id == "typed-mid-turn"
        )),
        "the same open-turn state holds both checkpoint admission and prompt promotion"
    );

    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();

    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "barrier-command");
    assert_eq!(relay.operational_state().queued_prompts.len(), 1);
}

// Hard-won: #1225: Claude queued a live prompt behind its autonomous turn while the relay marked it active.
#[test]
fn a_prompt_queued_during_a_harness_turn_waits_then_dispatches_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .apply_claude_task_fixture("autonomous-turn".into(), true, true, false, false)
        .unwrap();

    submit_relay(&mut relay, "typed-mid-turn", prompt("answer this too"));
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let waiting = relay.operational_state();
    assert_eq!(waiting.queued_prompts.len(), 1);
    assert_eq!(waiting.queued_prompts[0].command_id, "typed-mid-turn");
    assert!(waiting.active_prompt.is_none());
    assert!(matches!(
        mj_core::activity::classify(&relay.activity_facts()),
        mj_core::activity::ActivityState::Turn { .. }
    ));
    assert!(
        !observations(&relay).iter().any(|observation| matches!(
            observation,
            RelayObservation::CommandStarted { command_id, .. } if command_id == "typed-mid-turn"
        )),
        "the queued prompt has no start event yet"
    );

    relay
        .apply_claude_task_fixture("autonomous-turn".into(), false, false, true, false)
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "typed-mid-turn");
    let started = observations(&relay)
        .iter()
        .filter(|observation| matches!(
            observation,
            RelayObservation::CommandStarted { command_id, .. } if command_id == "typed-mid-turn"
        ))
        .count();
    assert_eq!(started, 1, "the queued prompt starts exactly once");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    // Barrier priority over queued prompts is an invariant: a pending
    // barrier still freezes a prompt typed after it.
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    submit_relay(
        &mut relay,
        "barrier-command",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    submit_relay(&mut relay, "typed-after-barrier", prompt("wait for me"));

    assert!(
        relay.claim_pending_commands(true).unwrap().is_empty(),
        "a pending barrier still outranks a prompt typed during a harness turn"
    );
}

#[test]
fn a_prompt_result_settles_a_lingering_harness_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    submit_relay(&mut relay, "next-prompt", prompt("carry on"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // A previous relay version could dispatch this prompt behind an
    // autonomous Claude cycle; preserve the terminal cleanup for that state.
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();

    relay
        .record_command_completed(
            "next-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();

    let state = relay.operational_state();
    assert!(
        state.harness_turn.is_none(),
        "a prompt result means the SDK reached a turn boundary"
    );
    assert_eq!(state.execution, RelayExecutionState::Idle);
    assert_eq!(
        state.foreground_tool_started_at_ms, None,
        "the prompt result outranks a stale pending tool status"
    );
}

#[test]
fn a_restart_clears_a_harness_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .apply_claude_task_fixture("autonomous-turn".into(), true, true, false, false)
        .unwrap();

    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();

    let state = relay.operational_state();
    assert!(state.harness_turn.is_none());
    assert_eq!(state.execution, RelayExecutionState::Idle);
}

/// A Codex `exec_command` card. The adapter reports the result under
/// `rawOutput`, with `exit_code` null while the process is still running.
fn exec_card(
    tool_call_id: &'static str,
    command: &[&str],
    exit_code: Option<i64>,
) -> SessionUpdate {
    let mut call = agent_client_protocol::v1::schema::ToolCall::new(tool_call_id, "shell");
    call.kind = agent_client_protocol::v1::schema::ToolKind::Execute;
    call.status = agent_client_protocol::v1::schema::ToolCallStatus::Completed;
    call.raw_input = Some(serde_json::json!({ "command": command }));
    call.raw_output = Some(serde_json::json!({
        "output": "",
        "exit_code": exit_code,
    }));
    SessionUpdate::ToolCall(call)
}

fn kimi_background_agent_card() -> SessionUpdate {
    use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};

    let mut call = ToolCall::new(
        "1:tool_agent",
        "Launching background coder agent: Fix memory use",
    );
    call.status = ToolCallStatus::Completed;
    call.raw_input = Some(serde_json::json!({
        "description": "Fix memory use",
        "prompt": "Fix the issue",
        "run_in_background": true
    }));
    call.raw_output = Some(serde_json::Value::String(
        "task_id: agent-deadbeef\nstatus: running\nagent_id: agent-1".into(),
    ));
    SessionUpdate::ToolCall(call)
}

fn kimi_background_agent_card_with_run_in_background_only() -> SessionUpdate {
    use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};

    let mut call = ToolCall::new("run-only", "agent");
    call.status = ToolCallStatus::Completed;
    call.raw_input = Some(serde_json::json!({
        "description": "Run-only agent",
        "run_in_background": true
    }));
    SessionUpdate::ToolCall(call)
}

#[test]
fn kimi_task_queries_reconcile_by_native_identity_in_either_event_order() {
    use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};

    for native_first in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), "kimi-queries", "test").unwrap();
        relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let query = |call_id: &'static str, title: &'static str| {
            let mut call = ToolCall::new(call_id, title);
            call.status = ToolCallStatus::Completed;
            call.raw_input = Some(serde_json::json!({"task_id": "bash-tlqj0v63"}));
            call.raw_output = Some(serde_json::json!({
                "output": "retrieval_status: not_ready\ntask_id: bash-tlqj0v63\nstatus: running\nparent_tool_call_id: tool-launcher\n"
            }));
            SessionUpdate::ToolCall(call)
        };
        let native = crate::acp::KimiBackgroundTask {
            is_agent: false,
            task_id: "bash-tlqj0v63".into(),
            description: "validation".into(),
            started_at_ms: 1_000,
            parent_tool_call_id: Some("tool-launcher".into()),
        };
        let tools = BTreeSet::from(["tool-launcher".into()]);
        let tasks = BTreeSet::from(["bash-tlqj0v63".into()]);
        if native_first {
            relay
                .kimi_background_tasks_changed(vec![native.clone()], tools.clone(), tasks.clone())
                .unwrap();
        }
        for (id, title) in [("0:query-one", "TaskOutput"), ("0:query-two", "WaitFor")] {
            relay.record_session_update(query(id, title)).unwrap();
            assert_eq!(relay.operational_state().background_commands.len(), 1);
        }
        relay
            .kimi_background_tasks_changed(vec![native], tools.clone(), tasks.clone())
            .unwrap();
        assert_eq!(relay.operational_state().background_commands.len(), 1);
        relay
            .kimi_background_tasks_changed(Vec::new(), tools, tasks)
            .unwrap();
        assert!(relay.operational_state().background_commands.is_empty());
        relay
            .record_session_update(query("0:late-query", "TaskOutput"))
            .unwrap();
        assert!(relay.operational_state().background_commands.is_empty());
        assert!(relay.operational_state().is_quiet());
    }
}

fn kimi_background_agent_card_with_running_task_id_only() -> SessionUpdate {
    use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};

    let mut call = ToolCall::new("task-only", "agent");
    call.status = ToolCallStatus::Completed;
    call.raw_input = Some(serde_json::json!({
        "description": "Task-only agent"
    }));
    call.raw_output = Some(serde_json::Value::String(
        "task_id: agent-task-only\nstatus: running".into(),
    ));
    SessionUpdate::ToolCall(call)
}

/// Kimi's `Bash` launcher card with `run_in_background`, optionally
/// embedding the hosted terminal the detached shell runs in.
fn kimi_background_shell_card(
    tool_call_id: &'static str,
    terminal_id: Option<&str>,
) -> SessionUpdate {
    use agent_client_protocol::v1::schema::{Terminal, ToolCall, ToolCallContent, ToolCallStatus};

    let mut call = ToolCall::new(tool_call_id, "Bash");
    call.status = ToolCallStatus::Completed;
    call.raw_input = Some(serde_json::json!({
        "command": "cargo build --release",
        "description": "Build release runner",
        "run_in_background": true
    }));
    if let Some(terminal_id) = terminal_id {
        call.content = vec![ToolCallContent::Terminal(Terminal::new(
            terminal_id.to_owned(),
        ))];
    }
    SessionUpdate::ToolCall(call)
}

fn kimi_process_task(parent_tool_call_id: &str) -> crate::acp::KimiBackgroundTask {
    crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-r5ae".into(),
        description: "Build release runner".into(),
        started_at_ms: 2_000,
        parent_tool_call_id: Some(parent_tool_call_id.into()),
    }
}

/// Put a prompt of ours in flight so the turn-scoped terminal rule applies.
fn kimi_relay_with_prompt_in_flight(root: &Path) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION, "1.0.0").unwrap();
    relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(&mut relay, "parent-command", prompt("build it"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
}

/// A relay whose Kimi harness-turn policy and native task level are ready.
fn kimi_native_relay(root: &Path) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION, "1.0.0").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
    relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    relay.set_turn_verdict_harness(HarnessKind::Kimi);
    relay.set_acp_ready(true);
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    relay
        .kimi_background_tasks_changed(Vec::new(), BTreeSet::new(), BTreeSet::new())
        .unwrap();
    relay
}

fn kimi_native_turn(
    id: Option<u64>,
    started_at_ms: i64,
    ended: bool,
    notification: bool,
    baseline: bool,
) -> crate::acp::KimiNativeTurn {
    crate::acp::KimiNativeTurn {
        id: id.map(crate::acp::KimiNativeTurnId::Number),
        started_at_ms,
        ended,
        failed: false,
        diagnostic: None,
        baseline,
        notification,
        notification_task_id: None,
    }
}

fn kimi_notification_turn(id: u64, started_at_ms: i64, ended: bool) -> crate::acp::KimiNativeTurn {
    kimi_native_turn(Some(id), started_at_ms, ended, true, false)
}

fn kimi_prompt_turn(id: u64, started_at_ms: i64, ended: bool) -> crate::acp::KimiNativeTurn {
    kimi_native_turn(Some(id), started_at_ms, ended, false, false)
}

fn kimi_harness_turn_events(relay: &DurableRelay) -> Vec<(u64, RelayObservation)> {
    relay
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap()
        .into_iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
                    | RelayObservation::HarnessTurnSettled { .. }
            )
        })
        .map(|event| (event.ordinal, event.observation))
        .collect()
}

#[test]
fn kimi_native_driverless_turn_blocks_replacement_and_settles_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let start = relay.snapshot.latest_ordinal + 1;
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    let turn = relay
        .snapshot
        .autonomous_harness_turn()
        .expect("the notification turn is a harness turn");
    assert_eq!(turn.first_ordinal, start);
    assert!(relay.turn_in_progress());
    let facts = relay.activity_facts();
    assert_eq!(facts.harness_turn_started_at_ms, Some(turn.started_at_ms));
    assert!(matches!(
        mj_core::activity::classify(&facts),
        mj_core::activity::ActivityState::Turn { .. }
    ));
    assert!(!relay.operational_state().safe_to_replace(HarnessKind::Kimi));
    let response = relay.handle(relay_request(
        "reserve",
        RelayRequest::ReserveIdle {
            command_id: "upgrade".into(),
        },
    ));
    assert!(
        matches!(
            response.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::IdleReservation { ordinal: None }
            }
        ),
        "an open Kimi harness turn must refuse an idle reservation: {:?}",
        response.body
    );

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(relay.snapshot.execution, RelayExecutionState::Idle);
    let completion = relay
        .snapshot
        .turn_completion
        .clone()
        .expect("the settled turn records its outcome");
    assert_eq!(
        completion.command_id,
        mj_core::continuation::harness_turn_id(start)
    );
    let settled: Vec<_> = kimi_harness_turn_events(&relay)
        .into_iter()
        .filter(|(_, observation)| {
            matches!(
                observation,
                RelayObservation::HarnessTurnSettled {
                    origin: Some(origin),
                    autonomous: Some(turn),
                    ..
                } if origin == "kimi"
                    && turn.stop_reason == "end_turn"
                    && turn.start_ordinal == start
            )
        })
        .collect();
    assert_eq!(settled.len(), 1);
    assert!(relay.activity_facts().harness_turn_started_at_ms.is_none());

    // The follower retains the ended turn until a newer opener replaces it.
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert_eq!(
        kimi_harness_turn_events(&relay)
            .into_iter()
            .filter(|(_, observation)| matches!(
                observation,
                RelayObservation::HarnessTurnSettled { .. }
            ))
            .count(),
        1,
        "a retained ended turn must not settle twice"
    );
}

#[test]
fn kimi_native_failed_turn_uses_the_existing_stop_reasons() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    let mut failed = kimi_notification_turn(1, 1_000, true);
    failed.failed = true;
    failed.diagnostic = mj_core::diagnostic::TurnDiagnostic::from_provider(
        &serde_json::json!({"message":"provider refused the request","code":"internal"}),
    );
    relay.kimi_native_turns_changed(&[failed]).unwrap();
    let reasons: Vec<String> = kimi_harness_turn_events(&relay)
        .into_iter()
        .filter_map(|(_, observation)| match observation {
            RelayObservation::HarnessTurnSettled {
                autonomous: Some(turn),
                ..
            } => Some(turn.stop_reason),
            _ => None,
        })
        .collect();
    assert_eq!(reasons, ["error"]);

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, 2_000, false)])
        .unwrap();
    let mut quota = kimi_notification_turn(2, 2_000, true);
    quota.failed = true;
    quota.diagnostic = mj_core::diagnostic::TurnDiagnostic::from_provider(
        &serde_json::json!({"message":"Five-hour usage limit exceeded","code":"provider.auth_error","details":{"statusCode":403}}),
    );
    relay.kimi_native_turns_changed(&[quota]).unwrap();
    let reasons: Vec<String> = kimi_harness_turn_events(&relay)
        .into_iter()
        .filter_map(|(_, observation)| match observation {
            RelayObservation::HarnessTurnSettled {
                autonomous: Some(turn),
                ..
            } => Some(turn.stop_reason),
            _ => None,
        })
        .collect();
    assert_eq!(reasons, ["error", mj_core::diagnostic::QUOTA_STOP_REASON]);
}

#[test]
fn kimi_native_held_successor_starts_after_the_prompt_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    // The prompt turn ends and Kimi's own successor opens in one append batch.
    relay
        .kimi_native_turns_changed(&[
            kimi_prompt_turn(1, 1_000, true),
            kimi_notification_turn(2, 2_000, false),
        ])
        .unwrap();
    assert!(
        relay.snapshot.harness_turn.is_none(),
        "the successor must wait for the prompt boundary"
    );
    assert!(relay.has_held_harness_turn());
    submit_relay(&mut relay, "queued-followup", prompt("next"));
    let completed = relay.snapshot.latest_ordinal;
    finish_prompt(&mut relay, "wake-prompt");
    let start = relay
        .snapshot
        .autonomous_harness_turn()
        .expect("the held successor opens at the boundary")
        .first_ordinal;
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 1);
    assert_eq!(events[0].0, start);
    assert!(events[0].0 > completed);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(!relay.has_held_harness_turn());
    assert_eq!(queued_command_ids(&relay), ["queued-followup"]);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, 2_000, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "queued-followup");
}

#[test]
fn kimi_native_first_scan_baseline_open_successor_is_held_at_the_prompt_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // The monitor's first scan can already find Kimi's notification turn open,
    // so the turn is baseline. It is still an opener and must be held for the
    // prompt boundary; offering it to the harness-turn admission would refuse
    // it because the prompt owns the turn, losing the successor.
    relay
        .kimi_native_turns_changed(&[kimi_native_turn(Some(1), 1_000, false, true, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(relay.has_held_harness_turn());
    assert!(kimi_harness_turn_events(&relay).is_empty());

    finish_prompt(&mut relay, "wake-prompt");
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 1);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(!relay.has_held_harness_turn());
}

#[test]
fn kimi_native_baseline_ended_turn_during_a_prompt_stays_consumed() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // An already-ended turn in the first scan is history, never a boundary.
    relay
        .kimi_native_turns_changed(&[kimi_native_turn(Some(1), 1_000, true, false, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(!relay.has_held_harness_turn());
    finish_prompt(&mut relay, "wake-prompt");
    assert!(kimi_harness_turn_events(&relay).is_empty());
    relay
        .kimi_native_turns_changed(&[kimi_native_turn(Some(1), 1_000, true, false, true)])
        .unwrap();
    assert!(
        kimi_harness_turn_events(&relay).is_empty(),
        "a retained baseline ended turn stays history"
    );
}

#[test]
fn kimi_native_split_started_then_notification_prompt_is_held_while_the_prompt_runs() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // A split announcement: a plain `turn.started` first, the notification
    // `turn.prompt` for the same identity later.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(!relay.has_held_harness_turn());
    let mut notification = kimi_prompt_turn(1, 1_000, false);
    notification.notification = true;
    relay
        .kimi_native_turns_changed(&[notification.clone()])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(relay.has_held_harness_turn());

    finish_prompt(&mut relay, "wake-prompt");
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 1);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));

    relay
        .kimi_native_turns_changed(&[{
            let mut ended = notification;
            ended.ended = true;
            ended
        }])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(
        kimi_harness_turn_events(&relay)
            .into_iter()
            .filter(|(_, observation)| matches!(
                observation,
                RelayObservation::HarnessTurnSettled { .. }
            ))
            .count(),
        1
    );
}

#[test]
fn kimi_native_split_origin_after_the_boundary_reopens_the_consumed_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // The prompt's turn ends and the boundary consumes it before the split
    // notification origin arrives.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    finish_prompt(&mut relay, "wake-prompt");
    assert!(kimi_harness_turn_events(&relay).is_empty());

    let mut notification = kimi_prompt_turn(1, 1_000, false);
    notification.notification = true;
    relay
        .kimi_native_turns_changed(&[notification.clone()])
        .unwrap();
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 1);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));

    let mut ended = notification;
    ended.ended = true;
    relay.kimi_native_turns_changed(&[ended]).unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(
        kimi_harness_turn_events(&relay)
            .into_iter()
            .filter(|(_, observation)| matches!(
                observation,
                RelayObservation::HarnessTurnSettled { .. }
            ))
            .count(),
        1
    );
}

#[test]
fn kimi_prompt_native_turn_reports_only_prompt_ownership() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    assert_eq!(
        relay.kimi_prompt_native_turn().map(|turn| turn.id),
        Some(Some(crate::acp::KimiNativeTurnId::Number(1)))
    );
    // A successor is held, but the prompt still owns its own turn.
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, 2_000, false)])
        .unwrap();
    assert!(relay.kimi_prompt_native_turn().is_some());
    finish_prompt(&mut relay, "wake-prompt");
    assert!(
        relay.kimi_prompt_native_turn().is_none(),
        "the boundary consumed the prompt-owned turn"
    );
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, 2_000, true)])
        .unwrap();
    assert!(
        relay.kimi_prompt_native_turn().is_none(),
        "a harness turn is not prompt-owned"
    );
}

#[test]
fn kimi_native_normal_split_keeps_prompt_ownership() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    // The later record for the same identity stays a normal user turn.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(!relay.has_held_harness_turn());
    finish_prompt(&mut relay, "wake-prompt");
    assert!(kimi_harness_turn_events(&relay).is_empty());
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(
        kimi_harness_turn_events(&relay).is_empty(),
        "a normal split keeps the prompt's ownership after the boundary"
    );
}

#[test]
fn kimi_native_held_successor_ending_before_the_boundary_settles_at_the_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    assert!(relay.has_held_harness_turn());
    // It ends before the ACP prompt response, still while the prompt owns the
    // boundary. The held state must carry the end.
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert!(relay.has_held_harness_turn());
    finish_prompt(&mut relay, "wake-prompt");
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 2);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == events[0].0
    ));
    assert!(relay.snapshot.harness_turn.is_none());
}

#[test]
fn kimi_native_boundary_batch_keeps_notification_and_deferred_successors_in_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // One scan before the ACP completion carries the finished notification
    // turn and the deferred wake input's normal opener. Neither is attributed
    // to the prompt; both are applied in journal order after the boundary.
    relay
        .kimi_native_turns_changed(&[
            kimi_notification_turn(1, 1_000, true),
            kimi_prompt_turn(2, 2_000, false),
        ])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(relay.kimi_held_native_turns.len(), 2);
    finish_prompt(&mut relay, "wake-prompt");
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 3);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == events[0].0
    ));
    assert!(matches!(
        events[2].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    let open = relay
        .snapshot
        .harness_turn
        .expect("the deferred turn is open");
    assert_eq!(open.first_ordinal, events[2].0);
    assert!(relay.kimi_held_native_turns.is_empty());
}

#[test]
fn kimi_native_multiple_task_terminations_keep_the_gap_until_each_turn_appears() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let task = |id: &str| crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: id.into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task("bash-a"), task("bash-b")],
            BTreeSet::new(),
            BTreeSet::from(["bash-a".into(), "bash-b".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-a".into(), "bash-b".into()]),
        )
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 2);
    assert!(relay.activity_facts().task_settled_at_ms.is_some());

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    assert!(relay.activity_facts().task_settled_at_ms.is_none());

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    assert!(
        relay.activity_facts().task_settled_at_ms.is_some(),
        "the unmatched termination keeps the gap covered"
    );

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, 2_000, false)])
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 0);
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, 2_000, true)])
        .unwrap();
    assert!(
        relay.activity_facts().task_settled_at_ms.is_none(),
        "no unmatched termination remains"
    );
}

#[test]
fn kimi_native_termination_during_a_turn_survives_an_unrelated_successor() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-held".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-held".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-held".into()]),
        )
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    assert!(
        relay.activity_facts().task_settled_at_ms.is_none(),
        "the autonomous turn itself covers the termination"
    );
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert!(relay.activity_facts().task_settled_at_ms.is_some());

    // A normal deferred opener is unrelated to the termination: it must not
    // consume the pending successor.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(2, 2_000, false)])
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    assert!(relay.activity_facts().task_settled_at_ms.is_none());
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(2, 2_000, true)])
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    assert!(
        relay.activity_facts().task_settled_at_ms.is_some(),
        "the gap is still owed after the unrelated turn"
    );

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(3, 3_000, false)])
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 0);
    assert!(relay.activity_facts().task_settled_at_ms.is_none());
}

#[test]
fn kimi_native_notification_identity_consumes_only_its_own_termination() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let task = |id: &str| crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: id.into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task("bash-a"), task("bash-b")],
            BTreeSet::new(),
            BTreeSet::from(["bash-a".into(), "bash-b".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-a".into(), "bash-b".into()]),
        )
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 2);

    // A notification for an unrelated task consumes nothing.
    let mut unrelated = kimi_notification_turn(1, 1_000, false);
    unrelated.notification_task_id = Some("bash-unseen".into());
    relay.kimi_native_turns_changed(&[unrelated]).unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 2);

    let mut second = kimi_notification_turn(2, 2_000, false);
    second.notification_task_id = Some("bash-b".into());
    relay.kimi_native_turns_changed(&[second]).unwrap();
    assert_eq!(
        relay
            .kimi_task_settlements_pending
            .iter()
            .filter_map(|settlement| settlement.task_id.as_deref())
            .collect::<Vec<_>>(),
        ["bash-a"],
        "only the named task's termination is consumed"
    );
}

// The daemon's own observation can predate the worker's task-settle fact, so a
// processes-exited wake may arrive while the notification turn is still
// imminent. The worker rechecks its own view and refuses it as retryable, so the
// daemon retries the same id instead of reporting the old turn; once the window
// is over the same id is accepted.
#[test]
fn a_processes_exited_wake_waits_out_an_imminent_notification_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit_relay(&mut relay, "held-task", prompt("work"));
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "held-task");
    let completion = relay
        .operational_state()
        .turn_completion
        .expect("the prompt completion is current");
    assert_eq!(completion.command_id, "held-task");
    relay.note_task_settled();
    assert!(
        mj_core::activity::turn_imminent(&relay.activity_facts(), mj_core::clock::epoch_millis()),
        "the settle must make a turn imminent for this test"
    );
    let follow_up = || RelayCommand::HoldFollowUp {
        completed_command_id: "held-task".into(),
        completed_ordinal: completion.completed_ordinal,
        kind: mj_core::subagent::HoldFollowUpKind::ProcessesExited,
        running: Vec::new(),
    };
    let refused = relay
        .submit_command("hold-wake-probe", follow_up())
        .unwrap()
        .unwrap_err();
    assert_eq!(refused.code, RelayErrorCode::InvalidState);
    assert!(
        refused.retryable,
        "an imminent turn is not a stale completion"
    );

    // The same command id is still free: the refusal accepted nothing.
    relay.task_settled_at_ms =
        Some(mj_core::clock::epoch_millis() - mj_core::activity::IMMINENT_TURN_WINDOW_MS - 1);
    submit_relay(&mut relay, "hold-wake-probe", follow_up());

    // A later harness ordinal is permanent: it can never become current again,
    // so it takes the non-retryable stale path even after that turn settles.
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit_relay(&mut relay, "held-task", prompt("work"));
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "held-task");
    let completion = relay
        .operational_state()
        .turn_completion
        .expect("the prompt completion is current");
    relay.open_harness_turn_if_allowed().unwrap();
    let refused = relay
        .submit_command("hold-wake-after-open", follow_up_for(&completion))
        .unwrap()
        .unwrap_err();
    assert_eq!(refused.code, RelayErrorCode::InvalidState);
    assert!(
        !refused.retryable,
        "a later harness turn makes the old completion permanently stale"
    );
    relay.settle_harness_turn(None, "end_turn").unwrap();
    let refused = relay
        .submit_command("hold-wake-after-settle", follow_up_for(&completion))
        .unwrap()
        .unwrap_err();
    assert_eq!(refused.code, RelayErrorCode::InvalidState);
    assert!(
        !refused.retryable,
        "a later harness ordinal can never become current again"
    );
}

fn follow_up_for(completion: &mj_core::activity::verdict::TurnCompletion) -> RelayCommand {
    RelayCommand::HoldFollowUp {
        completed_command_id: completion.command_id.clone(),
        completed_ordinal: completion.completed_ordinal,
        kind: mj_core::subagent::HoldFollowUpKind::ProcessesExited,
        running: Vec::new(),
    }
}

#[test]
fn kimi_native_termination_answered_by_the_same_scan_does_not_arm_a_window() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-same-scan".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-same-scan".into()]),
        )
        .unwrap();
    // The monitor feeds the notification opener before the task level; the
    // task termination in the same scan is already answered.
    let mut turn = kimi_notification_turn(1, 1_000, false);
    turn.notification_task_id = Some("bash-same-scan".into());
    relay.kimi_native_turns_changed(&[turn]).unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-same-scan".into()]),
        )
        .unwrap();
    assert!(
        relay.kimi_task_settlements_pending.is_empty(),
        "the opener in this scan already answered the termination"
    );
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert!(
        relay.activity_facts().task_settled_at_ms.is_none(),
        "no stale window is armed after the answered turn settles"
    );
}

#[test]
fn kimi_native_opener_during_a_config_request_is_reconciled_before_queue_release() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "config-cmd", set_config("model", "kimi-k3"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    assert!(
        relay.snapshot.harness_turn.is_none(),
        "a configuration request owns the boundary"
    );
    assert!(!relay.kimi_held_native_turns.is_empty());
    submit_relay(&mut relay, "queued-after-config", prompt("next"));

    relay
        .record_command_completed("config-cmd", RelayCommandOutcome::Configured)
        .unwrap();
    let turn = relay
        .snapshot
        .autonomous_harness_turn()
        .expect("the deferred opener is reconciled at config completion");
    let events = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let config_completed = events
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandCompleted { command_id, .. } if command_id == "config-cmd"
            )
        })
        .expect("the config completion is journaled")
        .ordinal;
    assert!(turn.first_ordinal > config_completed);
    assert_eq!(queued_command_ids(&relay), ["queued-after-config"]);
    assert!(
        relay.claim_pending_commands(true).unwrap().is_empty(),
        "the reconciled harness turn holds queued work"
    );
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "queued-after-config"
    );
}

#[test]
fn kimi_native_multiple_turns_during_a_config_request_apply_in_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "config-cmd", set_config("model", "kimi-k3"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // One scan during the configuration request carries a finished turn and
    // the next opener. The ordered queue keeps both; a single slot would lose
    // the first one.
    relay
        .kimi_native_turns_changed(&[
            kimi_notification_turn(1, 1_000, true),
            kimi_prompt_turn(2, 2_000, false),
        ])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(relay.kimi_held_native_turns.len(), 2);
    relay
        .record_command_completed("config-cmd", RelayCommandOutcome::Configured)
        .unwrap();
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 3);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == events[0].0
    ));
    assert!(matches!(
        events[2].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    let open = relay
        .snapshot
        .autonomous_harness_turn()
        .expect("the second turn is open");
    assert_eq!(open.first_ordinal, events[2].0);
}

#[test]
fn kimi_native_multiple_turns_during_a_failed_config_request_apply_in_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "config-cmd", set_config("model", "kimi-k3"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .kimi_native_turns_changed(&[
            kimi_notification_turn(1, 1_000, true),
            kimi_prompt_turn(2, 2_000, false),
        ])
        .unwrap();
    assert_eq!(relay.kimi_held_native_turns.len(), 2);
    relay
        .record_command_rejected(
            "config-cmd",
            mj_core::event_outcome::OutcomeReason::AdmissionRejected,
            "configuration refused",
        )
        .unwrap();
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 3);
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == events[0].0
    ));
    assert!(matches!(
        events[2].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
}

#[test]
fn kimi_native_opener_ending_during_a_config_request_settles_at_reconciliation() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "config-cmd", set_config("model", "kimi-k3"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, true)])
        .unwrap();
    assert!(kimi_harness_turn_events(&relay).is_empty());
    relay
        .record_command_completed("config-cmd", RelayCommandOutcome::Configured)
        .unwrap();
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 2);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == events[0].0 && turn.stop_reason == "end_turn"
    ));
    assert!(relay.snapshot.harness_turn.is_none());
}

#[test]
fn kimi_native_config_failure_reconciles_the_deferred_opener() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "config-cmd", set_config("model", "kimi-k3"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    relay
        .record_command_rejected(
            "config-cmd",
            mj_core::event_outcome::OutcomeReason::AdmissionRejected,
            "configuration refused",
        )
        .unwrap();
    assert!(
        relay.snapshot.autonomous_harness_turn().is_some(),
        "a failed configuration still reconciles the retained opener"
    );
}

#[test]
fn kimi_native_fresh_termination_started_and_ended_between_scans_is_counted() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    // The follower saw task.started + task.terminated in one append, so the
    // active level never contained it.
    relay
        .kimi_native_tasks_terminated(["bash-between-scans".to_owned()])
        .unwrap();
    relay
        .kimi_background_tasks_changed(Vec::new(), BTreeSet::new(), BTreeSet::new())
        .unwrap();
    assert_eq!(
        relay
            .kimi_task_settlements_pending
            .iter()
            .filter_map(|settlement| settlement.task_id.as_deref())
            .collect::<Vec<_>>(),
        ["bash-between-scans"]
    );
    assert!(relay.activity_facts().task_settled_at_ms.is_some());

    let mut notification = kimi_notification_turn(1, 1_000, false);
    notification.notification_task_id = Some("bash-between-scans".into());
    relay.kimi_native_turns_changed(&[notification]).unwrap();
    assert!(relay.kimi_task_settlements_pending.is_empty());
}

#[test]
fn kimi_native_fixed_window_does_not_reset_on_a_later_settle() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-fixed-window".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-fixed-window".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-fixed-window".into()]),
        )
        .unwrap();
    let deadline = relay
        .kimi_task_window_deadline_at_ms
        .expect("the gap publishes a fixed deadline");
    let facts = relay.activity_facts();
    assert_eq!(
        facts.task_settled_at_ms,
        Some(deadline - mj_core::activity::IMMINENT_TURN_WINDOW_MS),
        "the public settle time is derived from the deadline"
    );
    // A later turn ending inside the window re-publishes the same deadline;
    // it must not move the clock to now and extend the guard.
    relay.refresh_kimi_task_window();
    assert_eq!(relay.kimi_task_window_deadline_at_ms, Some(deadline));
    assert_eq!(
        relay.activity_facts().task_settled_at_ms,
        Some(deadline - mj_core::activity::IMMINENT_TURN_WINDOW_MS)
    );
    assert!(mj_core::activity::turn_imminent(&facts, deadline));
    assert!(
        !mj_core::activity::turn_imminent(&facts, deadline + 1),
        "expiry is exactly the fixed deadline"
    );
    assert!(mj_core::activity::quiet_at(&facts, deadline + 1).is_yes());
}

#[test]
fn kimi_native_staggered_windows_hold_until_the_latest_deadline_and_consume_by_identity() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let now = mj_core::clock::epoch_millis();
    let early = now + 1_000;
    let late = now + 59_000;
    relay.kimi_task_settlements_pending = vec![
        KimiTaskSettlement {
            task_id: Some("bash-early".into()),
            deadline_ms: Some(early),
        },
        KimiTaskSettlement {
            task_id: Some("bash-late".into()),
            deadline_ms: Some(late),
        },
    ];
    relay.refresh_kimi_task_window();
    assert_eq!(
        relay.kimi_task_window_deadline_at_ms,
        Some(late),
        "the guard must last while any unmatched task is inside its window"
    );
    let facts = relay.activity_facts();
    assert_eq!(
        facts.task_settled_at_ms,
        Some(late - mj_core::activity::IMMINENT_TURN_WINDOW_MS)
    );

    // An unrelated turn ending inside the window re-publishes the latest
    // fixed deadline; it must not reset the clock to now.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, now, false)])
        .unwrap();
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, now, true)])
        .unwrap();
    assert_eq!(relay.kimi_task_window_deadline_at_ms, Some(late));
    let facts = relay.activity_facts();
    assert_eq!(
        facts.task_settled_at_ms,
        Some(late - mj_core::activity::IMMINENT_TURN_WINDOW_MS)
    );
    assert!(mj_core::activity::turn_imminent(&facts, late));
    assert!(!mj_core::activity::turn_imminent(&facts, late + 1));

    // The notification naming the late task consumes only that settlement;
    // the earlier task's still-live window owns the public deadline.
    let mut late_turn = kimi_notification_turn(2, now + 1, false);
    late_turn.notification_task_id = Some("bash-late".into());
    relay.kimi_native_turns_changed(&[late_turn]).unwrap();
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(2, now + 1, true)])
        .unwrap();
    assert_eq!(
        relay
            .kimi_task_settlements_pending
            .iter()
            .filter_map(|settlement| settlement.task_id.as_deref())
            .collect::<Vec<_>>(),
        ["bash-early"]
    );
    assert_eq!(relay.kimi_task_window_deadline_at_ms, Some(early));
    let facts = relay.activity_facts();
    assert_eq!(
        facts.task_settled_at_ms,
        Some(early - mj_core::activity::IMMINENT_TURN_WINDOW_MS)
    );
    assert!(mj_core::activity::turn_imminent(&facts, early));
    assert!(!mj_core::activity::turn_imminent(&facts, early + 1));

    let mut early_turn = kimi_notification_turn(3, now + 2, false);
    early_turn.notification_task_id = Some("bash-early".into());
    relay.kimi_native_turns_changed(&[early_turn]).unwrap();
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(3, now + 2, true)])
        .unwrap();
    assert!(relay.kimi_task_settlements_pending.is_empty());
    assert!(relay.kimi_task_window_deadline_at_ms.is_none());
    assert!(relay.activity_facts().task_settled_at_ms.is_none());
}

#[test]
fn kimi_native_unmatched_termination_expires_instead_of_rearming() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-never-notified".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-never-notified".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-never-notified".into()]),
        )
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    assert!(relay.kimi_task_settlements_pending[0].deadline_ms.is_some());
    assert!(relay.activity_facts().task_settled_at_ms.is_some());

    // No notification turn ever arrives. Age its only window past the bound:
    // a later unrelated turn must not re-arm the guard.
    relay.kimi_task_settlements_pending[0].deadline_ms =
        Some(mj_core::clock::epoch_millis() - mj_core::activity::IMMINENT_TURN_WINDOW_MS - 1);
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(relay.kimi_task_settlements_pending.is_empty());
    assert!(
        relay.activity_facts().task_settled_at_ms.is_none(),
        "an expired unmatched termination must not re-arm on a later completion"
    );
}

#[test]
fn kimi_native_held_baseline_turn_ending_before_the_boundary_stays_live() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "wake-prompt", prompt("wake"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // A complete scan materializes the notification turn as baseline while
    // the prompt owns the boundary; it is still live work.
    relay
        .kimi_native_turns_changed(&[kimi_native_turn(Some(1), 1_000, false, true, true)])
        .unwrap();
    assert!(relay.has_held_harness_turn());
    assert!(!relay.kimi_held_native_turns[0].baseline);
    // Its end arrives incrementally but still carries the baseline flag of
    // the scan that first materialized the turn.
    relay
        .kimi_native_turns_changed(&[kimi_native_turn(Some(1), 1_000, true, true, true)])
        .unwrap();
    assert!(
        !relay.kimi_held_native_turns[0].baseline,
        "the held update must preserve live provenance"
    );
    finish_prompt(&mut relay, "wake-prompt");
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 2);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == events[0].0
    ));
}

#[test]
fn kimi_native_late_origin_on_a_harness_turn_consumes_its_termination_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    // A normal deferred opener owns the harness turn before its notification
    // origin is known.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    let task = |id: &str| crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: id.into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task("bash-a"), task("bash-b")],
            BTreeSet::new(),
            BTreeSet::from(["bash-a".into(), "bash-b".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-a".into(), "bash-b".into()]),
        )
        .unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 2);

    let mut upgraded = kimi_prompt_turn(1, 1_000, false);
    upgraded.notification = true;
    upgraded.notification_task_id = Some("bash-b".into());
    relay
        .kimi_native_turns_changed(&[upgraded.clone()])
        .unwrap();
    assert_eq!(
        relay
            .kimi_task_settlements_pending
            .iter()
            .filter_map(|settlement| settlement.task_id.as_deref())
            .collect::<Vec<_>>(),
        ["bash-a"],
        "the late origin consumes only its matching termination"
    );
    // Repeated upgrade and an unnamed repeat must not consume again.
    relay.kimi_native_turns_changed(&[upgraded]).unwrap();
    let mut unnamed = kimi_prompt_turn(1, 1_000, false);
    unnamed.notification = true;
    relay.kimi_native_turns_changed(&[unnamed]).unwrap();
    assert_eq!(relay.kimi_task_settlements_pending.len(), 1);
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(
        relay.activity_facts().task_settled_at_ms.is_some(),
        "the unmatched termination still owns the gap after the turn settles"
    );
}

#[test]
fn kimi_native_late_unnamed_origin_consumes_the_oldest_termination_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, false)])
        .unwrap();
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-unnamed".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-unnamed".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-unnamed".into()]),
        )
        .unwrap();
    let mut upgraded = kimi_prompt_turn(1, 1_000, false);
    upgraded.notification = true;
    relay
        .kimi_native_turns_changed(&[upgraded.clone()])
        .unwrap();
    assert!(relay.kimi_task_settlements_pending.is_empty());
    relay.kimi_native_turns_changed(&[upgraded]).unwrap();
    assert!(
        relay.kimi_task_settlements_pending.is_empty(),
        "a repeated unnamed notification must not consume again"
    );
}

#[test]
fn kimi_native_deferred_wake_turn_settles_and_reopens_in_one_batch() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    let first = relay.snapshot.harness_turn.unwrap().first_ordinal;
    submit_relay(&mut relay, "queued-followup", prompt("next"));
    // Kimi ends its notification turn and starts the deferred mailbox-wake
    // input's own turn in one append. The start must be journaled in the same
    // lock hold so queued work never sees an idle gap.
    relay
        .kimi_native_turns_changed(&[
            kimi_notification_turn(1, 1_000, true),
            kimi_prompt_turn(2, 2_000, false),
        ])
        .unwrap();
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 3);
    assert!(matches!(
        events[0].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    assert!(matches!(
        &events[1].1,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == first
    ));
    assert!(matches!(
        events[2].1,
        RelayObservation::HarnessTurnStarted { .. }
    ));
    let second = relay.snapshot.harness_turn.unwrap().first_ordinal;
    assert_eq!(second, events[2].0);
    assert_eq!(queued_command_ids(&relay), ["queued-followup"]);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(2, 2_000, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed[0].command_id, "queued-followup");
}

#[test]
fn kimi_native_successor_that_ends_in_the_same_batch_publishes_its_finish() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 1_000, false)])
        .unwrap();
    let first = relay.snapshot.harness_turn.unwrap().first_ordinal;
    relay
        .kimi_native_turns_changed(&[
            kimi_notification_turn(1, 1_000, true),
            kimi_prompt_turn(2, 2_000, true),
        ])
        .unwrap();
    let events = kimi_harness_turn_events(&relay);
    assert_eq!(events.len(), 4);
    let second_start = events[2].0;
    let completion = relay
        .snapshot
        .turn_completion
        .clone()
        .expect("the deferred turn's own outcome is recorded");
    assert_eq!(
        completion.command_id,
        mj_core::continuation::harness_turn_id(second_start)
    );
    assert!(relay.snapshot.harness_turn.is_none());
    assert_eq!(relay.snapshot.execution, RelayExecutionState::Idle);
    assert!(events.iter().any(|(_, observation)| matches!(
        observation,
        RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
            if turn.start_ordinal == first
    )));
}

#[test]
fn kimi_native_baseline_turn_is_history_but_baseline_open_still_opens() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let historical = kimi_native_turn(Some(1), 1_000, true, true, true);
    relay
        .kimi_native_turns_changed(std::slice::from_ref(&historical))
        .unwrap();
    assert!(kimi_harness_turn_events(&relay).is_empty());
    relay.kimi_native_turns_changed(&[historical]).unwrap();
    assert!(
        kimi_harness_turn_events(&relay).is_empty(),
        "a retained baseline turned must stay history"
    );

    relay
        .kimi_native_turns_changed(&[kimi_native_turn(Some(2), 2_000, false, true, true)])
        .unwrap();
    assert!(
        relay.snapshot.harness_turn.is_some(),
        "an open baseline turn re-opens after a restart"
    );
}

#[test]
fn kimi_native_prompt_turn_ending_before_its_response_is_not_a_harness_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "work-prompt", prompt("task"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    // Kimi journals turn.ended a few milliseconds before the ACP response; the
    // prompt still owns the boundary.
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    finish_prompt(&mut relay, "work-prompt");
    assert!(kimi_harness_turn_events(&relay).is_empty());
    relay
        .kimi_native_turns_changed(&[kimi_prompt_turn(1, 1_000, true)])
        .unwrap();
    assert!(
        kimi_harness_turn_events(&relay).is_empty(),
        "the prompt's own ended turn must not open later"
    );
}

#[test]
fn kimi_task_termination_marks_the_notification_gap_until_it_expires_or_the_turn_opens() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-gap".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-gap".into()]),
        )
        .unwrap();
    assert!(relay.activity_facts().task_settled_at_ms.is_none());
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::from(["tool-gap".into()]),
            BTreeSet::from(["bash-gap".into()]),
        )
        .unwrap();
    let facts = relay.activity_facts();
    let settled = facts
        .task_settled_at_ms
        .expect("a termination records when it settled");
    // The notification turn may arrive later than one poll: the gap stays
    // covered, and it expires deterministically when no turn ever opens.
    assert!(mj_core::activity::turn_imminent(&facts, settled + 600));
    assert!(matches!(
        mj_core::activity::quiet_at(&facts, settled + 600),
        mj_core::activity::Quiet::No(
            "background task settled; its notification turn is about to start"
        )
    ));
    assert!(!mj_core::activity::turn_imminent(
        &facts,
        settled + mj_core::activity::IMMINENT_TURN_WINDOW_MS + 1
    ));
    assert!(
        mj_core::activity::quiet_at(
            &facts,
            settled + mj_core::activity::IMMINENT_TURN_WINDOW_MS + 1
        )
        .is_yes()
    );

    relay
        .kimi_native_turns_changed(&[kimi_notification_turn(1, 2_000, false)])
        .unwrap();
    assert!(
        relay.activity_facts().task_settled_at_ms.is_none(),
        "the promised turn opening ends the gap"
    );
    assert!(relay.snapshot.harness_turn.is_some());
}

#[test]
fn kimi_task_termination_during_a_prompt_waits_for_the_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_native_relay(temp.path());
    submit_relay(&mut relay, "work-prompt", prompt("task"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let task = crate::acp::KimiBackgroundTask {
        is_agent: false,
        task_id: "bash-boundary".into(),
        description: "background build".into(),
        started_at_ms: 500,
        parent_tool_call_id: None,
    };
    relay
        .kimi_background_tasks_changed(
            vec![task],
            BTreeSet::new(),
            BTreeSet::from(["bash-boundary".into()]),
        )
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::new(),
            BTreeSet::from(["bash-boundary".into()]),
        )
        .unwrap();
    assert!(
        relay.activity_facts().task_settled_at_ms.is_none(),
        "a prompt owns the boundary, so the gap cannot publish yet"
    );
    finish_prompt(&mut relay, "work-prompt");
    assert!(
        relay.activity_facts().task_settled_at_ms.is_some(),
        "the prompt boundary applies the deferred settle"
    );
}

// Hard-won: 492a4bd: Kimi detached Bash work disappeared from the background task list.
#[test]
fn kimi_detached_shell_is_listed_once_as_its_hosted_terminal_during_the_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_relay_with_prompt_in_flight(temp.path());
    relay
        .record_session_update(kimi_background_shell_card("3:tool_bash", Some("term-60")))
        .unwrap();
    relay
        .agent_terminal_started(ActiveAgentTerminal {
            terminal_id: "term-60".into(),
            command: "cargo build --release".into(),
            started_at_ms: 2_000,
        })
        .unwrap();
    relay
        .kimi_background_tasks_changed(
            vec![kimi_process_task("tool_bash")],
            BTreeSet::from(["tool_bash".into()]),
            BTreeSet::new(),
        )
        .unwrap();

    let commands = relay.operational_state().background_commands;
    assert_eq!(
        commands
            .iter()
            .map(|command| command.id.as_str())
            .collect::<Vec<_>>(),
        ["terminal:term-60"],
        "the detached shell is one job, stoppable through its terminal"
    );

    relay.agent_terminal_closed("term-60").unwrap();
    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::from(["tool_bash".into()]),
            BTreeSet::new(),
        )
        .unwrap();
    assert!(
        relay.operational_state().background_commands.is_empty(),
        "the shell exited, so nothing is left running"
    );
}

// Hard-won: 492a4bd: Kimi detached Bash work disappeared when no terminal was bound.
#[test]
fn kimi_detached_shell_without_a_bound_terminal_is_listed_as_a_native_task() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = kimi_relay_with_prompt_in_flight(temp.path());
    relay
        .kimi_background_tasks_changed(
            vec![kimi_process_task("tool_bash")],
            BTreeSet::from(["tool_bash".into()]),
            BTreeSet::new(),
        )
        .unwrap();

    let commands = relay.operational_state().background_commands;
    assert_eq!(
        commands
            .iter()
            .map(|command| command.id.as_str())
            .collect::<Vec<_>>(),
        ["kimi:bash-r5ae"],
        "without ACP evidence the native record is all there is"
    );
}

#[test]
fn kimi_agent_acp_evidence_tracks_each_background_alternative_independently() {
    for update in [
        kimi_background_agent_card_with_run_in_background_only(),
        kimi_background_agent_card_with_running_task_id_only(),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        relay.record_session_update(update).unwrap();

        let state = relay.operational_state();
        assert_eq!(state.background_commands.len(), 1);
        assert_eq!(state.background_work_known, Some(false));
        assert!(!state.is_quiet());
    }
}

#[test]
fn unmatched_kimi_provisional_work_survives_empty_native_scan_until_evidence_or_teardown() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    relay
        .record_session_update(kimi_background_agent_card())
        .unwrap();

    relay
        .kimi_background_tasks_changed(Vec::new(), BTreeSet::new(), BTreeSet::new())
        .unwrap();
    assert_eq!(relay.operational_state().background_commands.len(), 1);

    relay
        .kimi_background_tasks_changed(
            vec![crate::acp::KimiBackgroundTask {
                is_agent: false,
                task_id: "agent-deadbeef".into(),
                description: "Fix memory use".into(),
                started_at_ms: 1_000,
                parent_tool_call_id: Some("tool_agent".into()),
            }],
            BTreeSet::from(["tool_agent".into()]),
            BTreeSet::new(),
        )
        .unwrap();
    let state = relay.operational_state();
    assert_eq!(state.background_commands.len(), 1);
    assert_eq!(state.background_commands[0].id, "kimi:agent-deadbeef");

    for observation in [
        RelayObservation::SessionRestarted,
        RelayObservation::Closing,
        RelayObservation::Closed,
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        relay
            .record_session_update(kimi_background_agent_card())
            .unwrap();
        relay
            .kimi_background_tasks_changed(Vec::new(), BTreeSet::new(), BTreeSet::new())
            .unwrap();
        relay.record_observation(observation).unwrap();
        let state = relay.operational_state();
        assert!(state.background_commands.is_empty());
        assert_eq!(state.background_work_known, Some(false));
    }
}

#[test]
fn kimi_background_agent_survives_its_parent_prompt_until_native_termination() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(&mut relay, "parent-command", prompt("delegate this"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);

    relay
        .record_session_update(kimi_background_agent_card())
        .unwrap();
    relay
        .record_command_completed(
            "parent-command",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();

    let provisional = relay.operational_state();
    assert_eq!(provisional.background_commands.len(), 1);
    assert_eq!(provisional.background_work_known, Some(false));
    assert!(!provisional.is_quiet());

    relay
        .kimi_background_tasks_changed(
            vec![crate::acp::KimiBackgroundTask {
                is_agent: false,
                task_id: "agent-deadbeef".into(),
                description: "Fix memory use".into(),
                started_at_ms: 1_000,
                parent_tool_call_id: Some("tool_agent".into()),
            }],
            BTreeSet::from(["tool_agent".into()]),
            BTreeSet::new(),
        )
        .unwrap();
    let running = relay.operational_state();
    assert_eq!(running.background_commands.len(), 1);
    assert_eq!(running.background_work_known, Some(true));
    assert!(!running.is_quiet());

    relay
        .kimi_background_tasks_changed(
            Vec::new(),
            BTreeSet::from(["tool_agent".into()]),
            BTreeSet::new(),
        )
        .unwrap();
    let terminated = relay.operational_state();
    assert!(terminated.background_commands.is_empty());
    assert_eq!(terminated.background_work_known, Some(true));
    assert!(terminated.is_quiet());
}

#[test]
fn kimi_tracker_failure_retains_work_and_blocks_replacement() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    relay
        .kimi_background_tasks_changed(
            vec![crate::acp::KimiBackgroundTask {
                is_agent: false,
                task_id: "agent-deadbeef".into(),
                description: "Fix memory use".into(),
                started_at_ms: 1_000,
                parent_tool_call_id: None,
            }],
            BTreeSet::new(),
            BTreeSet::new(),
        )
        .unwrap();

    relay.kimi_background_tasks_unavailable().unwrap();

    let state = relay.operational_state();
    assert_eq!(state.background_commands.len(), 1);
    assert_eq!(state.background_work_known, Some(false));
    assert!(!state.is_quiet());
}

// Hard-won: db2e99a5: sessions with a command left running were shown as idle on every surface.
#[test]
fn a_terminal_the_agent_left_running_is_background_work_once_the_turn_ends() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    relay
        .agent_terminal_started(ActiveAgentTerminal {
            terminal_id: "terminal-1".into(),
            command: "cargo test".into(),
            started_at_ms: 4_000,
        })
        .unwrap();

    assert!(
        relay.operational_state().background_commands.is_empty(),
        "a terminal is the turn's own work while that turn is still open"
    );

    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();

    assert_eq!(
        relay.operational_state().background_commands,
        vec![BackgroundCommand {
            id: "terminal:terminal-1".into(),
            started_at_ms: 4_000,
            command: "cargo test".into(),
            can_stop: true,
        }],
        "the command outlived the turn that started it"
    );

    relay.agent_terminal_closed("terminal-1").unwrap();
    assert!(
        relay.operational_state().background_commands.is_empty(),
        "the process exited, so there is nothing left running"
    );
}

fn air_task(task_id: &str, description: &str) -> crate::relay::AirTaskFixture {
    crate::relay::AirTaskFixture {
        task_id: task_id.into(),
        description: description.into(),
    }
}

#[test]
fn air_tasks_survive_prompt_boundaries_until_the_terminal_updates() {
    for outcome in ["completed", "rejected", "interrupted"] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        submit_relay(
            &mut relay,
            "review-prompt",
            prompt("start background reviews"),
        );
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        relay.record_session_update(tool_call_update()).unwrap();
        relay
            .set_air_tasks(vec![
                air_task("design", "Design review"),
                air_task("refuter", "Refute findings"),
            ])
            .unwrap();
        match outcome {
            "completed" => relay.record_command_completed(
                "review-prompt",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            ),
            "rejected" => relay.record_command_rejected(
                "review-prompt",
                mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                "adapter failed",
            ),
            _ => relay.record_command_interrupted(
                "review-prompt",
                mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                "cancelled",
            ),
        }
        .unwrap();

        let state = relay.operational_state();
        assert_eq!(state.execution, RelayExecutionState::Idle, "{outcome}");
        assert!(state.harness_turn.is_none());
        assert!(state.foreground_tool_started_at_ms.is_none());
        assert_eq!(state.background_commands.len(), 2);
        assert!(
            !state.is_quiet(),
            "background agents must prevent worker replacement"
        );

        // Terminal edges clear finished tasks while repeated announcements keep
        // the clock of a task that remains live.
        let background::AirTaskState::Background(command) =
            &mut relay.air_tasks.get_mut("4:root:design").unwrap().state
        else {
            panic!("expected background task")
        };
        command.started_at_ms = 123;
        relay
            .set_air_tasks(vec![air_task("design", "Design cleanup")])
            .unwrap();
        assert_eq!(
            relay.operational_state().background_commands,
            vec![BackgroundCommand {
                id: "air:4:root:design".into(),
                started_at_ms: 123,
                command: "Design cleanup".into(),
                can_stop: false,
            }]
        );
        relay.set_air_tasks(Vec::new()).unwrap();
        assert!(relay.operational_state().is_quiet());
    }
}

#[test]
fn terminal_registration_rolls_back_inventory_on_commit_failure() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    let terminal = ActiveAgentTerminal {
        terminal_id: "terminal".into(),
        command: "original".into(),
        started_at_ms: 1,
    };
    relay.inject_commit_write_fault();
    assert!(relay.agent_terminal_started(terminal).is_err());
    assert!(relay.operational_state().active_agent_terminals.is_empty());
}

#[test]
fn background_task_stop_targets_are_live_capability_checked_and_namespaced() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .agent_terminal_started(ActiveAgentTerminal {
            terminal_id: "shared-id".into(),
            command: "cargo test".into(),
            started_at_ms: 10,
        })
        .unwrap();
    relay
        .set_air_tasks(vec![air_task("shared-id", "Review tests")])
        .unwrap();

    assert_eq!(
        relay
            .background_task_stop_target("terminal:shared-id")
            .unwrap(),
        BackgroundTaskStopTarget::HostedTerminal {
            terminal_id: "shared-id".into(),
        }
    );
    assert!(
        relay
            .background_task_stop_target("air:4:root:shared-id")
            .is_err(),
        "Claude must not be stoppable until AIR grants the affordance"
    );

    relay
        .air_task_changed(
            "root".into(),
            crate::acp::AirTaskUpdate::Changed {
                task_id: "shared-id".into(),
                description: None,
                can_stop: Some(true),
            },
        )
        .unwrap();
    assert_eq!(
        relay
            .background_task_stop_target("air:4:root:shared-id")
            .unwrap(),
        BackgroundTaskStopTarget::AirAsyncTask {
            session_id: "root".into(),
            task_id: "shared-id".into(),
        }
    );
    assert!(
        relay
            .operational_state()
            .background_commands
            .iter()
            .any(|command| command.id == "air:4:root:shared-id" && command.can_stop)
    );

    relay
        .air_task_changed(
            "root".into(),
            crate::acp::AirTaskUpdate::Changed {
                task_id: "shared-id".into(),
                description: None,
                can_stop: Some(false),
            },
        )
        .unwrap();
    assert!(
        relay
            .background_task_stop_target("air:4:root:shared-id")
            .is_err()
    );
    relay.agent_terminal_closed("shared-id").unwrap();
    assert!(
        relay
            .background_task_stop_target("terminal:shared-id")
            .is_err(),
        "a stale UI id must never resolve after its task exits"
    );
}

/// A plain agent chunk carrying only `text`, as the Claude adapter sends
/// when it acknowledges a task stop.
fn claude_stop_acknowledgement(name: &str) -> String {
    format!("{CLAUDE_STOP_ACKNOWLEDGEMENT_PREFIX}{name}.")
}

fn agent_text_chunk(text: &str) -> SessionUpdate {
    use agent_client_protocol::v1::schema::{ContentChunk, TextContent};
    SessionUpdate::AgentMessageChunk(ContentChunk::new(ContentBlock::Text(TextContent::new(
        text,
    ))))
}

/// A Claude relay with one stoppable task `sleeper` named "Sleep 600".
fn claude_relay_with_stoppable_task(root: &std::path::Path) -> DurableRelay {
    let mut relay = claude_relay(root);
    relay
        .set_air_tasks(vec![air_task("sleeper", "Sleep 600")])
        .unwrap();
    relay
        .air_task_changed(
            "root".into(),
            crate::acp::AirTaskUpdate::Changed {
                task_id: "sleeper".into(),
                description: None,
                can_stop: Some(true),
            },
        )
        .unwrap();
    relay
}

fn assert_chunk_opened_a_harness_turn(relay: &mut DurableRelay) {
    relay.flush_pending_text_chunk().unwrap();
    let state = relay.operational_state();
    assert_eq!(state.execution, RelayExecutionState::Running);
    assert!(state.harness_turn.is_some(), "the chunk must open a turn");
    assert!(matches!(
        observations(relay).as_slice(),
        [
            RelayObservation::HarnessTurnStarted { .. },
            RelayObservation::SessionUpdate { .. }
        ]
    ));
}

// Hard-won: 460153f3: stopping a Claude task left an idle session marked Working with nothing running.
#[test]
fn a_requested_stop_acknowledgement_does_not_open_a_harness_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay_with_stoppable_task(temp.path());
    assert_eq!(
        relay
            .background_task_stop_target("air:4:root:sleeper")
            .unwrap(),
        BackgroundTaskStopTarget::AirAsyncTask {
            session_id: "root".into(),
            task_id: "sleeper".into(),
        }
    );

    relay
        .record_session_update(agent_text_chunk(&claude_stop_acknowledgement("Sleep 600")))
        .unwrap();

    relay.flush_pending_text_chunk().unwrap();
    let state = relay.operational_state();
    assert_eq!(state.execution, RelayExecutionState::Idle);
    assert!(
        state.harness_turn.is_none(),
        "no model turn follows a user-requested stop, so nothing would settle one"
    );
    assert!(
        matches!(
            observations(&relay).as_slice(),
            [RelayObservation::SessionUpdate { update }]
                if agent_chunk_text(update) == Some(&claude_stop_acknowledgement("Sleep 600"))
        ),
        "the acknowledgement still enters the transcript"
    );

    // Genuine work after the acknowledgement opens a turn as before.
    relay.record_session_update(tool_call_update()).unwrap();
    let state = relay.operational_state();
    assert_eq!(state.execution, RelayExecutionState::Running);
    assert!(state.harness_turn.is_some());
}

// Hard-won: review round 3: the adapter wraps the acknowledgement in a blockquote paragraph,
// so a stop requested on an idle session opened a harness turn that never settled.
#[test]
fn an_idle_stop_acknowledgement_in_the_adapters_blockquote_shape_opens_no_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay_with_stoppable_task(temp.path());
    relay
        .background_task_stop_target("air:4:root:sleeper")
        .unwrap();
    // As recorded from claude-agent-acp: noticeTranscriptText through transcriptBlock.
    let recorded =
        "\n\n> **Task stopped by user:** python3 -c \"import time; time.sleep(100020)\".\n\n";
    relay
        .record_session_update(agent_text_chunk(recorded))
        .unwrap();
    let state = relay.operational_state();
    assert_eq!(state.execution, RelayExecutionState::Idle);
    assert!(
        state.harness_turn.is_none(),
        "no model cycle follows a requested stop, so no result would settle a turn"
    );
    // Without a pending stop the same text is ordinary agent output.
    let mut other = claude_relay(temp.path().join("other").as_path());
    other
        .record_session_update(agent_text_chunk(recorded))
        .unwrap();
    assert!(other.operational_state().harness_turn.is_some());
}

// Hard-won: 460153f3: Claude renamed tasks between the stop request and its stop acknowledgement.
#[test]
fn a_stop_acknowledgement_matches_whatever_name_the_adapter_now_uses() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay_with_stoppable_task(temp.path());
    relay
        .background_task_stop_target("air:4:root:sleeper")
        .unwrap();

    // A child with the same provider id must consume only its own pending stop.
    relay
        .air_task_changed(
            "child".into(),
            crate::acp::AirTaskUpdate::Spawned {
                task_id: "sleeper".into(),
                description: "child sleeper".into(),
                can_stop: true,
            },
        )
        .unwrap();
    relay
        .background_task_stop_target("air:5:child:sleeper")
        .unwrap();
    relay
        .record_observation(RelayObservation::NativeAgent {
            event: mj_core::native_agent::NativeAgentEvent::Update {
                session_id: "child".into(),
                update: Box::new(agent_text_chunk(&claude_stop_acknowledgement(
                    "child sleeper",
                ))),
            },
        })
        .unwrap();
    assert!(!relay.claude_pending_stops.contains_key("child"));
    assert!(relay.claude_pending_stops.contains_key("root"));

    // The spawn said "Sleep 600"; later progress renamed it to the
    // command text, which is what the adapter quotes.
    relay
        .record_session_update(agent_text_chunk(&claude_stop_acknowledgement("sleep 900")))
        .unwrap();

    let state = relay.operational_state();
    assert_eq!(state.execution, RelayExecutionState::Idle);
    assert!(state.harness_turn.is_none());
    assert!(relay.claude_pending_stops.is_empty());
}

#[test]
fn an_unrequested_stop_text_still_opens_a_harness_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay_with_stoppable_task(temp.path());

    relay
        .record_session_update(agent_text_chunk(&claude_stop_acknowledgement("Sleep 600")))
        .unwrap();

    assert_chunk_opened_a_harness_turn(&mut relay);
}

#[test]
fn a_failed_stop_clears_its_acknowledgement() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay_with_stoppable_task(temp.path());
    relay
        .background_task_stop_target("air:4:root:sleeper")
        .unwrap();
    relay.claude_stop_not_sent("root", "sleeper");

    relay
        .record_session_update(agent_text_chunk(&claude_stop_acknowledgement("Sleep 600")))
        .unwrap();

    assert_chunk_opened_a_harness_turn(&mut relay);
}

#[test]
fn stop_acknowledgements_clear_on_restart() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay_with_stoppable_task(temp.path());
    relay
        .background_task_stop_target("air:4:root:sleeper")
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    assert!(relay.claude_pending_stops.is_empty());

    relay
        .record_session_update(agent_text_chunk(&claude_stop_acknowledgement("Sleep 600")))
        .unwrap();

    relay.flush_pending_text_chunk().unwrap();
    let state = relay.operational_state();
    assert!(state.harness_turn.is_some(), "the chunk must open a turn");
    assert!(matches!(
        observations(&relay).as_slice(),
        [
            RelayObservation::SessionRestarted,
            RelayObservation::HarnessTurnStarted { .. },
            RelayObservation::SessionUpdate { .. }
        ]
    ));
}

#[test]
fn air_tasks_are_process_local_and_clear_on_teardown() {
    for observation in [
        RelayObservation::SessionRestarted,
        RelayObservation::Closing,
        RelayObservation::Closed,
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = claude_relay(temp.path());
        relay
            .set_air_tasks(vec![air_task("design", "Design review")])
            .unwrap();
        relay.record_observation(observation).unwrap();
        assert!(relay.operational_state().background_commands.is_empty());
    }
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay
        .set_air_tasks(vec![air_task("design", "Design review")])
        .unwrap();
    relay.retire_harness_process_state().unwrap();
    assert!(relay.operational_state().background_commands.is_empty());
    relay
        .set_air_tasks(vec![air_task("design", "Design review")])
        .unwrap();
    drop(relay);
    let relay = claude_relay(temp.path());
    assert!(relay.operational_state().background_commands.is_empty());
}

#[test]
fn air_tasks_are_authoritative_and_replay_does_not_anticipate_a_turn() {
    use mj_core::{acp::AirTaskUpdate, native_agent::NativeAgentEvent};
    for policy in [
        HarnessTurnPolicy::CodexAdapter,
        HarnessTurnPolicy::ClaudeAdapter,
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
        relay
            .record_session_update(exec_card("call-1", &["sleep", "600"], None))
            .unwrap();
        assert!(relay.operational_state().background_commands.is_empty());
        relay.set_harness_turn_policy(policy);
        relay
            .record_observation(RelayObservation::NativeAgent {
                event: NativeAgentEvent::ReplayBegin,
            })
            .unwrap();
        relay
            .set_air_tasks(vec![
                air_task("historical", "old"),
                air_task("live", "server"),
            ])
            .unwrap();
        relay
            .air_task_changed(
                "root".into(),
                AirTaskUpdate::Finished {
                    task_id: "historical".into(),
                    settled: true,
                    failed: false,
                },
            )
            .unwrap();
        relay
            .record_observation(RelayObservation::NativeAgent {
                event: NativeAgentEvent::ReplayCommit,
            })
            .unwrap();
        assert!(relay.activity_facts().task_settled_at_ms.is_none());
        assert_eq!(relay.operational_state().background_commands.len(), 1);
        relay
            .air_task_changed(
                "root".into(),
                AirTaskUpdate::Finished {
                    task_id: "live".into(),
                    settled: true,
                    failed: false,
                },
            )
            .unwrap();
        assert_eq!(
            relay.activity_facts().task_settled_at_ms.is_some(),
            policy == HarnessTurnPolicy::ClaudeAdapter
        );
        relay
            .air_task_changed(
                "root".into(),
                AirTaskUpdate::Changed {
                    task_id: "live".into(),
                    description: Some("late progress".into()),
                    can_stop: Some(true),
                },
            )
            .unwrap();
        assert!(
            relay.operational_state().background_commands.is_empty(),
            "late progress cannot resurrect a terminal task"
        );
    }
}

#[test]
fn completed_codex_mcp_execute_calls_do_not_leave_background_work() {
    use agent_client_protocol::v1::schema::{
        ToolCall, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields, ToolKind,
    };

    for partial in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        submit_relay(&mut relay, "memory-prompt", prompt("remember the result"));
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);

        let mut call = ToolCall::new("history", "mcp.mj-memory.search_sessions");
        call.kind = ToolKind::Execute;
        call.raw_input = Some(serde_json::json!({
            "server": "mj-memory", "tool": "search_sessions",
            "arguments": {"query": "remember the result"}
        }));
        let output = serde_json::json!({
            "result": {"content": [{"type": "text", "text": "saved"}]},
            "error": null
        });
        if partial {
            call.status = ToolCallStatus::InProgress;
            relay
                .record_session_update(SessionUpdate::ToolCall(call))
                .unwrap();
            relay
                .record_session_update(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
                    "history",
                    ToolCallUpdateFields::new()
                        .status(ToolCallStatus::Completed)
                        .raw_output(output),
                )))
                .unwrap();
        } else {
            call.status = ToolCallStatus::Completed;
            call.raw_output = Some(output);
            relay
                .record_session_update(SessionUpdate::ToolCall(call))
                .unwrap();
        }
        assert!(relay.operational_state().background_commands.is_empty());
        relay
            .record_command_completed(
                "memory-prompt",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            )
            .unwrap();
        assert!(relay.operational_state().is_quiet());
    }
}

#[test]
fn prompt_boundaries_clear_stale_tools_but_preserve_detached_commands() {
    for outcome in ["completed", "rejected", "interrupted"] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
        submit_relay(&mut relay, "boundary-prompt", prompt("run work"));
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        relay.record_session_update(tool_call_update()).unwrap();
        relay
            .set_air_tasks(vec![air_task("detached", "sleep 600")])
            .unwrap();
        assert!(
            relay
                .operational_state()
                .foreground_tool_started_at_ms
                .is_some()
        );

        match outcome {
            "completed" => relay.record_command_completed(
                "boundary-prompt",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            ),
            "rejected" => relay.record_command_rejected(
                "boundary-prompt",
                mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                "adapter failed",
            ),
            _ => relay.record_command_interrupted(
                "boundary-prompt",
                mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                "cancelled",
            ),
        }
        .unwrap();

        let state = relay.operational_state();
        assert_eq!(state.foreground_tool_started_at_ms, None, "{outcome}");
        assert_eq!(state.background_commands.len(), 1, "{outcome}");
        relay.set_air_tasks(Vec::new()).unwrap();
        assert!(
            relay.operational_state().background_commands.is_empty(),
            "{outcome}"
        );
    }
}

#[test]
fn an_unsettled_tool_call_is_foreground_work_even_without_a_turn_marker() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    relay.record_session_update(tool_call_update()).unwrap();
    let state = relay.operational_state();
    assert!(
        state.foreground_tool_started_at_ms.is_some(),
        "a pending tool is positive foreground-work evidence"
    );
    assert!(
        !state.is_quiet(),
        "a pending foreground tool blocks replacement"
    );

    relay
        .record_session_update(exec_card("call-1", &["true"], Some(0)))
        .unwrap();
    let state = relay.operational_state();
    assert_eq!(
        state.foreground_tool_started_at_ms, None,
        "a settled tool no longer overrides background work"
    );
    assert!(
        state.is_quiet(),
        "a settled foreground tool permits replacement"
    );
}

#[test]
fn settled_harness_tool_cannot_reopen_while_an_overlapping_prompt_runs() {
    use agent_client_protocol::v1::schema::{
        ToolCall, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields,
    };

    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    submit_relay(&mut relay, "overlap-prompt", prompt("continue"));
    relay
        .record_observation(RelayObservation::CommandStarted {
            command_id: "overlap-prompt".into(),
            started_at_ms: 42,
        })
        .unwrap();
    relay
        .record_session_update(SessionUpdate::ToolCall(
            ToolCall::new("prompt-tool", "Build").status(ToolCallStatus::InProgress),
        ))
        .unwrap();

    relay
        .settle_harness_turn(Some("claude".into()), "end_turn")
        .unwrap();
    relay
        .record_session_update(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
            "call-1",
            ToolCallUpdateFields::new().status(ToolCallStatus::InProgress),
        )))
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    let state = relay.operational_state();
    assert_eq!(
        state
            .tools_in_flight
            .iter()
            .map(|tool| tool.tool_call_id.as_str())
            .collect::<Vec<_>>(),
        ["prompt-tool"]
    );
    assert_eq!(state.active_prompt.unwrap().command_id, "overlap-prompt");
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .record_command_completed(
            "overlap-prompt",
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                diagnostic: None,
                usage: None,
                work_facts: None,
            },
        )
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    let state = relay.operational_state();
    assert!(state.tools_in_flight.is_empty());
    assert!(
        state.harness_turn.is_none(),
        "retired cards cannot start a new cycle"
    );
}

#[test]
fn antigravity_adopts_tool_announced_before_its_autonomous_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::Antigravity);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "agy".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    assert!(relay.snapshot.autonomous_harness_turn().is_none());
    assert_eq!(relay.operational_state().tools_in_flight.len(), 1);

    relay.antigravity_pre_invocation(Some("agy"), None).unwrap();
    assert!(relay.snapshot.autonomous_harness_turn().is_some());
    relay
        .settle_harness_turn(Some("antigravity".into()), "end_turn")
        .unwrap();
    relay.record_session_update(tool_call_update()).unwrap();
    assert!(relay.operational_state().tools_in_flight.is_empty());
}

#[test]
fn rolling_back_a_tool_journal_append_leaves_the_live_tracker_untouched() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.inject_commit_write_fault();
    assert!(relay.record_session_update(tool_call_update()).is_err());
    assert!(relay.tools_in_flight().is_empty());
    relay.record_session_update(tool_call_update()).unwrap();
    assert_eq!(relay.tools_in_flight().snapshot().len(), 1);

    relay.inject_commit_write_fault();
    assert!(
        relay
            .record_observation(RelayObservation::SessionRestarted)
            .is_err()
    );
    assert_eq!(relay.tools_in_flight().snapshot().len(), 1);
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    assert!(relay.tools_in_flight().is_empty());
}

#[cfg(unix)]
#[test]
fn hosted_tool_remains_visible_to_the_watchdog_until_terminal_exit() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    relay
        .admit_agent_terminal(ActiveAgentTerminal {
            terminal_id: "running-terminal".into(),
            command: "cargo test".into(),
            started_at_ms: 1_234,
        })
        .unwrap();

    let watchdog = relay.tools_in_flight();
    assert_eq!(watchdog.snapshot().len(), 2);
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    let state = relay.operational_state();
    assert_eq!(state.background_commands.len(), 1);
    assert_eq!(
        watchdog.snapshot()[0].tool_call_id,
        "hel-terminal:running-terminal"
    );
    assert_eq!(watchdog.snapshot().len(), 1);
    relay.agent_terminal_closed("running-terminal").unwrap();
    assert!(watchdog.is_empty());
}

#[test]
fn completed_subagent_tool_update_keeps_a_parent_prompt_busy() {
    use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(&mut relay, "parent-prompt", prompt("keep working"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "parent-prompt"
    );

    let mut subagent = ToolCall::new("m4_csharp", "Start subagent m4_csharp");
    subagent.status = ToolCallStatus::Completed;
    relay
        .record_session_update(SessionUpdate::ToolCall(subagent))
        .unwrap();

    let state = relay.operational_state();
    assert_eq!(
        state
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.as_str()),
        Some("parent-prompt")
    );
    assert!(state.harness_turn.is_none());
    assert!(!state.is_quiet(), "the parent prompt is still in flight");

    relay
        .record_command_completed(
            "parent-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    let state = relay.operational_state();
    assert!(state.active_prompt.is_none());
    assert!(state.harness_turn.is_none());
    assert!(
        state.is_quiet(),
        "prompt completion releases the busy guard"
    );
}

#[test]
fn a_restart_forgets_the_commands_the_previous_harness_left_running() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
    relay
        .set_air_tasks(vec![air_task("call-1", "sleep 600")])
        .unwrap();
    assert_eq!(relay.operational_state().background_commands.len(), 1);

    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();

    assert!(
        relay.operational_state().background_commands.is_empty(),
        "the harness that owned those processes is gone"
    );
}

#[test]
fn an_in_flight_prompt_blocks_checkpoint_barrier_admission() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "stuck-prompt", prompt("keep running"));
    let prompt = relay.claim_pending_commands(true).unwrap();
    assert_eq!(prompt.len(), 1);
    assert_eq!(prompt[0].command_id, "stuck-prompt");

    submit_relay(
        &mut relay,
        "barrier-command",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    assert!(
        relay.claim_pending_commands(true).unwrap().is_empty(),
        "a live ACP turn must keep the checkpoint barrier queued"
    );

    relay
        .record_command_interrupted(
            "stuck-prompt",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "worker restarted",
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "barrier-command");
}

#[test]
fn cancel_dispatches_while_the_prompt_it_targets_is_in_flight() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "cancelled-prompt", prompt("keep running"));
    let claimed_prompt = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed_prompt.len(), 1);
    assert_eq!(claimed_prompt[0].command_id, "cancelled-prompt");

    submit_relay(&mut relay, "queued-correction", prompt("change direction"));
    submit_relay(&mut relay, "cancel-command", RelayCommand::Cancel);
    let cancel = relay.claim_pending_commands(true).unwrap();
    assert_eq!(cancel.len(), 1);
    assert_eq!(cancel[0].command_id, "cancel-command");
    assert!(matches!(cancel[0].command, RelayCommand::Cancel));
    let steering = cancel[0]
        .steering_prompt
        .as_ref()
        .expect("cancel carries the queued prompt head");
    assert_eq!(steering.queued_command_id, "queued-correction");
    assert_eq!(
        steering.prompt,
        vec![ContentBlock::Text(
            agent_client_protocol::v1::schema::TextContent::new("change direction")
        )]
    );

    relay
        .record_command_completed(
            "cancel-command",
            RelayCommandOutcome::Steered {
                queued_command_id: "queued-correction".into(),
            },
        )
        .unwrap();
    let state = relay.operational_state();
    assert_eq!(state.execution, RelayExecutionState::Running);
    assert_eq!(state.active_prompt.unwrap().command_id, "cancelled-prompt");
    assert!(state.queued_prompts.is_empty());

    let mut session = mj_core::state::MaterializedSession::empty(SESSION);
    for event in relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap() {
        let projected = mj_transcript::projection::project_relay_event(&session, &event).unwrap();
        mj_transcript::projection::apply_committed_projection_event(
            &mut session,
            &event,
            projected.mutation,
        )
        .unwrap();
    }
    assert!(matches!(
        session.execution,
        mj_core::state::MaterializedExecutionState::Running { .. }
    ));
    assert!(session.queued_prompts.is_empty());
    assert_eq!(
        session
            .transcript
            .iter()
            .filter(|item| matches!(item.body, mj_core::state::TranscriptBody::User { .. }))
            .count(),
        2
    );
}

#[test]
fn cancel_turn_bypasses_a_pending_checkpoint_without_steering_the_queue() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("keep running"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "active-prompt"
    );
    submit_relay(&mut relay, "queued-prompt", prompt("leave queued"));
    submit_relay(
        &mut relay,
        "steer-first",
        RelayCommand::Steer {
            active_prompt_id: "active-prompt".into(),
            queued_prompt_id: "queued-prompt".into(),
        },
    );
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "steer-first"
    );
    assert_eq!(
        relay
            .operational_state()
            .routine_checkpoint_wait(HarnessKind::Antigravity),
        Some(mj_core::activity::CheckpointWait::SteeringSettling),
    );
    submit_relay(
        &mut relay,
        "pending-checkpoint",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    submit_relay(&mut relay, "cancel-turn", RelayCommand::CancelTurn);

    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "cancel-turn");
    assert!(matches!(claimed[0].command, RelayCommand::CancelTurn));
    assert!(claimed[0].steering_prompt.is_none());
    assert_eq!(queued_command_ids(&relay), vec!["queued-prompt"]);

    relay
        .record_command_completed("cancel-turn", RelayCommandOutcome::Cancelled)
        .unwrap();
    let state = relay.operational_state();
    assert_eq!(state.active_prompt.unwrap().command_id, "active-prompt");
    assert!(state.harness_turn.is_none());
    assert_eq!(queued_command_ids(&relay), vec!["queued-prompt"]);
    assert!(state.checkpoint_barrier.is_none());
    relay
        .record_command_completed(
            "steer-first",
            RelayCommandOutcome::SteeringReturned {
                queued_command_id: "queued-prompt".into(),
            },
        )
        .unwrap();
    relay
        .record_command_completed(
            "active-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "cancelled".into(),
                usage: None,
            },
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "pending-checkpoint");
    relay.record_checkpoint_ready("pending-checkpoint").unwrap();
    assert_eq!(queued_command_ids(&relay), vec!["queued-prompt"]);
}

#[test]
fn cancel_turn_bypasses_a_pending_checkpoint_for_an_autonomous_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    assert!(relay.operational_state().harness_turn.is_some());
    submit_relay(
        &mut relay,
        "pending-checkpoint",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    submit_relay(&mut relay, "queued-prompt", prompt("leave queued"));
    submit_relay(&mut relay, "cancel-turn", RelayCommand::CancelTurn);

    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "cancel-turn");
    assert!(claimed[0].steering_prompt.is_none());
    assert_eq!(queued_command_ids(&relay), vec!["queued-prompt"]);

    relay
        .record_command_completed("cancel-turn", RelayCommandOutcome::Cancelled)
        .unwrap();
    let state = relay.operational_state();
    assert!(state.harness_turn.is_some());
    assert_eq!(queued_command_ids(&relay), vec!["queued-prompt"]);

    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "pending-checkpoint");
    assert_eq!(queued_command_ids(&relay), vec!["queued-prompt"]);
}

#[test]
fn cancel_turn_never_bypasses_an_admitted_checkpoint() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "admitted-checkpoint",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "admitted-checkpoint"
    );
    relay
        .record_checkpoint_ready("admitted-checkpoint")
        .unwrap();
    let before = relay.operational_state();
    let error = relay
        .submit_command("cancel-turn", RelayCommand::CancelTurn)
        .unwrap()
        .expect_err("late cancellation must leave the checkpoint cursor intact");
    assert_eq!(error.code, RelayErrorCode::InvalidState);
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert_eq!(relay.operational_state(), before);
    assert!(!relay.snapshot.dispatches.contains_key("cancel-turn"));
}

#[test]
fn config_accepted_during_a_prompt_waits_while_cancel_bypasses_it() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("keep running"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "active-prompt"
    );

    submit_relay(
        &mut relay,
        "config-after-prompt",
        set_config("model", "later"),
    );
    submit_relay(&mut relay, "cancel-after-config", RelayCommand::Cancel);

    let cancel = relay.claim_pending_commands(true).unwrap();
    assert_eq!(cancel.len(), 1);
    assert_eq!(cancel[0].command_id, "cancel-after-config");
    assert!(matches!(cancel[0].command, RelayCommand::Cancel));
    assert!(cancel[0].steering_prompt.is_none());
    relay
        .record_command_completed("cancel-after-config", RelayCommandOutcome::Cancelled)
        .unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .record_command_completed(
            "active-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "cancelled".into(),
                usage: None,
            },
        )
        .unwrap();
    let config = relay.claim_pending_commands(true).unwrap();
    assert_eq!(config.len(), 1);
    assert_eq!(config[0].command_id, "config-after-prompt");
}

#[test]
fn config_accepted_before_a_prompt_keeps_acceptance_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "config-first", set_config("model", "first"));
    submit_relay(&mut relay, "prompt-second", prompt("then run"));

    // Queue entries run one at a time, so the prompt waits for the
    // configuration change accepted before it.
    let config = relay.claim_pending_commands(true).unwrap();
    assert_eq!(config.len(), 1);
    assert_eq!(config[0].command_id, "config-first");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .record_command_completed("config-first", RelayCommandOutcome::Configured)
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "prompt-second");
}

#[test]
fn config_queued_behind_a_prompt_applies_in_queue_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "prompt-one", prompt("one"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "prompt-one"
    );

    submit_relay(&mut relay, "prompt-two", prompt("two"));
    submit_relay(&mut relay, "config-third", set_config("model", "sonnet"));
    submit_relay(&mut relay, "prompt-four", prompt("four"));
    assert_eq!(
        queued_command_ids(&relay),
        ["prompt-two", "config-third", "prompt-four"]
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    finish_prompt(&mut relay, "prompt-one");
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "prompt-two"
    );
    finish_prompt(&mut relay, "prompt-two");

    let config = relay.claim_pending_commands(true).unwrap();
    assert_eq!(config.len(), 1);
    assert_eq!(config[0].command_id, "config-third");
    assert!(matches!(config[0].command, RelayCommand::SetConfig { .. }));
    // A configuration change applies between turns, so the relay stays
    // idle and the prompt behind it waits for the change to finish.
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Idle
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    relay
        .record_command_completed("config-third", RelayCommandOutcome::Configured)
        .unwrap();
    assert_eq!(
        relay
            .operational_state()
            .config
            .get("model")
            .map(String::as_str),
        Some("sonnet")
    );
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "prompt-four"
    );
}

#[test]
fn removing_a_queued_config_stops_it_from_dispatching() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("running"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "active-prompt"
    );
    submit_relay(&mut relay, "config-queued", set_config("effort", "high"));
    submit_relay(
        &mut relay,
        "remove-config",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: "config-queued".into(),
        },
    );

    assert!(queued_command_ids(&relay).is_empty());
    assert!(!relay.snapshot.dispatches.contains_key("config-queued"));
    assert!(
        relay.snapshot.handled_commands["config-queued"]
            .terminal_ordinal
            .is_some()
    );

    finish_prompt(&mut relay, "active-prompt");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(relay.operational_state().config.is_empty());
}

#[test]
fn clearing_the_queue_drops_queued_configuration_changes() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("running"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "active-prompt"
    );
    submit_relay(&mut relay, "queued-prompt", prompt("later"));
    submit_relay(&mut relay, "queued-config", set_config("model", "later"));

    submit_relay(&mut relay, "clear-queue", RelayCommand::ClearQueuedPrompts);
    assert!(queued_command_ids(&relay).is_empty());

    finish_prompt(&mut relay, "active-prompt");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
}

#[test]
fn close_requires_exact_checkpoint_cut_and_survives_controller_disconnect() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let stale_cut = ready_checkpoint(&mut relay, "stale-close-barrier");
    // Output that changes no work waits behind the cut; drift comes from
    // something that ended that hold, such as the agent starting work.
    relay.end_checkpoint_hold().unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "post-cut drift".into(),
        })
        .unwrap();
    let rejected = relay.handle(relay_request(
        "reject-stale-close",
        RelayRequest::Submit {
            command_id: "stale-close-command".into(),
            command: RelayCommand::Close {
                barrier_command_id: "stale-close-barrier".into(),
                expected: stale_cut,
            },
        },
    ));
    assert!(matches!(
        rejected.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));
    relay
        .cancel_checkpoint_barrier_on_disconnect("stale-close-barrier")
        .unwrap();

    let exact_cut = ready_checkpoint(&mut relay, "exact-close-barrier");
    let accepted = submit_relay(
        &mut relay,
        "exact-close-command",
        RelayCommand::Close {
            barrier_command_id: "exact-close-barrier".into(),
            expected: exact_cut.clone(),
        },
    );
    assert!(accepted > exact_cut.ordinal);
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Closing
    );
    let later = relay.handle(relay_request(
        "post-close-command",
        RelayRequest::Submit {
            command_id: "post-close-prompt".into(),
            command: prompt("must not run"),
        },
    ));
    assert!(matches!(
        later.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                ..
            }
        }
    ));

    assert!(
        relay
            .cancel_checkpoint_barrier_on_disconnect("exact-close-barrier")
            .unwrap()
            .is_some()
    );
    let close = relay.claim_pending_commands(true).unwrap();
    assert_eq!(close.len(), 1);
    assert_eq!(close[0].command_id, "exact-close-command");
    assert!(matches!(close[0].command, RelayCommand::Close { .. }));
}

#[test]
fn exact_close_allows_checkpoint_completion_before_close_dispatch() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let expected = ready_checkpoint(&mut relay, "normal-close-barrier");
    submit_relay(
        &mut relay,
        "normal-close-command",
        RelayCommand::Close {
            barrier_command_id: "normal-close-barrier".into(),
            expected,
        },
    );
    submit_relay(
        &mut relay,
        "normal-close-complete",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "normal-close-barrier".into(),
        },
    );

    let close = relay.claim_pending_commands(true).unwrap();
    assert_eq!(close.len(), 1);
    assert_eq!(close[0].command_id, "normal-close-command");
    assert!(matches!(close[0].command, RelayCommand::Close { .. }));
}

#[test]
fn credential_requests_cannot_enter_durable_relay_state() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();

    for (request_id, request) in [
        ("cpu-usage", RelayRequest::CpuUsage),
        ("credential-state", RelayRequest::CredentialState),
        ("read-credentials", RelayRequest::ReadCredentials),
        (
            "install-credentials",
            RelayRequest::InstallCredentials {
                data: "e30=".into(),
            },
        ),
    ] {
        let response = relay.handle(relay_request(request_id, request));
        assert!(matches!(
            response.body,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::InvalidState,
                    retryable: false,
                    ..
                }
            }
        ));
    }

    assert_eq!(relay.latest_ordinal(), 0);
    assert!(
        relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .is_empty()
    );
    let persisted = fs::read_to_string(temp.path().join(RELAY_STATE_FILE)).unwrap();
    assert!(!persisted.contains("e30="));
    assert!(relay.snapshot.handled_commands.is_empty());
}
#[test]
fn goal_controls_bypass_work_and_checkpoints_without_consuming_prompts() {
    use mj_core::goal::GoalControlAction;
    for autonomous in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = if autonomous {
            claude_relay(temp.path())
        } else {
            DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap()
        };
        if autonomous {
            relay.record_session_update(tool_call_update()).unwrap();
        } else {
            submit_relay(&mut relay, "active-work", prompt("keep running"));
            relay.claim_pending_commands(true).unwrap();
        }
        submit_relay(
            &mut relay,
            "checkpoint",
            RelayCommand::BeginCheckpoint {
                reason: None,
                preserves_uncertain_steering: false,
            },
        );
        submit_relay(&mut relay, "queued-work", prompt("leave queued"));
        for action in GoalControlAction::ALL {
            submit_relay(
                &mut relay,
                &format!("goal-{}", action.as_str()),
                RelayCommand::GoalControl { action },
            );
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1);
            assert_eq!(claimed[0].command_id, format!("goal-{}", action.as_str()));
            assert!(claimed[0].steering_prompt.is_none());
            // Leave resume outstanding while sending subsequent clear.
            if action != GoalControlAction::Resume {
                relay
                    .record_command_completed(
                        &format!("goal-{}", action.as_str()),
                        RelayCommandOutcome::GoalControlled,
                    )
                    .unwrap();
            }
        }
        assert_eq!(queued_command_ids(&relay), vec!["queued-work"]);
        assert!(relay.operational_state().checkpoint_barrier.is_none());
        assert_eq!(relay.operational_state().harness_turn.is_some(), autonomous);
        assert_eq!(
            relay.operational_state().active_prompt.is_some(),
            !autonomous
        );
        let events = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
        let mut projection = mj_core::state::MaterializedSession::empty(SESSION);
        for event in &events {
            let projected =
                mj_transcript::projection::project_relay_event(&projection, event).unwrap();
            mj_transcript::projection::apply_committed_projection_event(
                &mut projection,
                event,
                projected.mutation,
            )
            .unwrap();
        }
        drop(relay);
        let relay = DurableRelay::open_for_checkpoint(temp.path(), SESSION, "1.0.0").unwrap();
        let expected = if autonomous {
            vec!["queued-work".to_owned()]
        } else {
            vec![
                super::commands::restart_continuation_id("active-work"),
                "queued-work".to_owned(),
            ]
        };
        assert_eq!(queued_command_ids(&relay), expected);
        let replay = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
        assert!(replay.starts_with(&events));
        assert!(!relay.snapshot.dispatches.contains_key("goal-resume"));
        assert!(
            relay.snapshot.handled_commands["goal-resume"]
                .failure
                .is_some()
        );
    }
}

#[test]
fn continuation_expectation_is_process_local_and_clears_when_a_harness_turn_opens() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let generation = relay.turn_context().generation();
    relay
        .expect_continuation(1_234, "waiting for work".into(), generation)
        .unwrap();
    assert!(matches!(
        relay.operational_state().activity_state(),
        mj_core::activity::ActivityState::Expecting { since_ms: 1_234 }
    ));
    assert_eq!(relay.activity_facts(), relay.operational_state().facts());
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.activity_facts().expected_continuation, None);
    relay
        .record_observation(RelayObservation::HarnessTurnStarted {
            started_at_ms: 2_000,
        })
        .unwrap();
    assert_eq!(relay.activity_facts().expected_continuation, None);
    relay
        .record_observation(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            origin: None,
            prompt_in_flight: false,
        })
        .unwrap();
    assert_eq!(relay.activity_facts().expected_continuation, None);
}

// Hard-won: d045ad87e: an older question was reused as an unanswered new turn's reply.
#[test]
fn new_prompt_invalidates_a_completed_turn_verdict_and_resets_its_evidence() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    submit_relay(&mut relay, "prior-prompt", prompt("Explain the options"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk",
                "content":{"type":"text", "text":"Should I stop at option 1?"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay
        .record_command_completed(
            "prior-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let old_generation = relay.turn_context().generation();
    relay
        .expect_continuation(1_234, String::new(), old_generation)
        .unwrap();
    submit_relay(
        &mut relay,
        "new-prompt",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("new instructions")],
        },
    );
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    assert_eq!(relay.activity_facts().expected_continuation, None);
    let evidence = relay.turn_context().evidence(
        mj_core::config::HarnessKind::Claude,
        mj_core::activity::verdict::TurnPhase::Running,
        &relay.activity_facts(),
        2_000,
    );
    assert_eq!(evidence.user_prompt_tail, "new instructions");
    relay
        .record_command_completed(
            "new-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    relay.prepare_pending_assessment().unwrap();
    let (_, assessment, _) = relay.pending_replied_verdict().unwrap();
    assert!(assessment.assistant_text_tail.is_empty());
    assert!(
        assessment
            .authorization
            .as_ref()
            .unwrap()
            .messages
            .iter()
            .any(|message| message.text == "Should I stop at option 1?")
    );
    assert_eq!(
        assessment
            .authorization
            .as_ref()
            .unwrap()
            .messages
            .last()
            .unwrap()
            .role,
        "user"
    );
    // A restart must retain the empty current reply rather than reconstructing
    // it from the older question in authorization history.
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(
        relay.operational_state().assessment.unwrap().evidence,
        Some(assessment)
    );
    relay
        .expect_continuation(3_000, String::new(), old_generation)
        .unwrap();
    assert_eq!(relay.activity_facts().expected_continuation, None);
}

#[test]
fn finished_turn_queues_only_one_replied_classification() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    submit_relay(
        &mut relay,
        "prompt-1",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("instructions")],
        },
    );
    relay.claim_pending_commands(true).unwrap();
    assert!(relay.pending_replied_verdict().is_none());
    relay
        .record_command_completed(
            "prompt-1",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    relay.prepare_pending_assessment().unwrap();
    let (_, evidence, _) = relay.pending_replied_verdict().unwrap();
    assert_eq!(
        evidence.phase,
        mj_core::activity::verdict::TurnPhase::Replied
    );
    assert_eq!(evidence.user_prompt_tail, "instructions");
    assert!(relay.pending_replied_verdict().is_none());
}

#[test]
fn configuration_notice_is_recorded_only_after_confirmed_completion() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(
        &mut relay,
        "change-model",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "new-model".into(),
        },
    );
    relay.claim_pending_commands(true).unwrap();
    assert!(
        !relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .any(|event| matches!(event.observation, RelayObservation::Notice { .. }))
    );
    relay
        .record_command_completed("change-model", RelayCommandOutcome::Configured)
        .unwrap();
    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let events = reopened
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap();
    assert_eq!(events.iter().filter(|event|
        matches!(&event.observation, RelayObservation::Notice { message } if message == "model set to new-model")
    ).count(), 1);
}

#[test]
fn compact_preserves_large_pending_context_for_the_next_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let context = "shell output\n".repeat(8192);
    relay.install_prompt_context(context.clone()).unwrap();
    submit_relay(
        &mut relay,
        "compact-command",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("/compact")],
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert!(claimed[0].hidden_prompt_context.is_none());
    relay
        .record_command_completed(
            "compact-command",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    submit_relay(
        &mut relay,
        "followup-command",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("continue")],
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some(context.as_str())
    );
}

fn clearable_relay(root: &Path) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Codex);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "original".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.mark_native_session_used().unwrap();
    relay
}

// The admission gate and the published capability must agree per harness:
// Codex, Claude, Kimi, and Antigravity support /clear; every other harness refuses.
#[test]
fn clear_admission_matches_the_published_capability_per_harness() {
    for (harness, supported) in [
        (HarnessKind::Codex, true),
        (HarnessKind::Claude, true),
        (HarnessKind::Kimi, true),
        (HarnessKind::Grok, false),
        (HarnessKind::Muse, false),
        (HarnessKind::OpenCode, false),
        (HarnessKind::Dsh, false),
        (HarnessKind::Antigravity, true),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_turn_verdict_harness(harness);
        relay
            .record_observation(RelayObservation::SessionOpened {
                native_session_id: "original".into(),
                resumed: false,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .unwrap();
        relay.mark_native_session_used().unwrap();
        assert_eq!(
            relay.operational_state().clear_context,
            supported,
            "{harness:?}"
        );
        let admitted = relay
            .submit_command("clear-request", RelayCommand::ClearContext)
            .unwrap()
            .is_ok();
        assert_eq!(admitted, supported, "{harness:?}");
    }
}

// The conversation that held an open request is discarded by /clear, so the
// request must not reappear as a question in the fresh conversation.
#[test]
fn clear_fences_an_open_request_across_reopen() {
    use mj_core::assessment::{Action, Status};
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    relay.set_acp_ready(true);
    submit_relay(&mut relay, "ask-turn", prompt("Choose the format"));
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "ask-turn");
    let mut assessment = (**relay.snapshot.assessment.as_ref().unwrap()).clone();
    assessment.status = Status::Assessed;
    assessment.action = Some(Action::AwaitInput);
    relay
        .record_observation(RelayObservation::TurnAssessmentUpdated {
            assessment: Box::new(assessment),
        })
        .unwrap();
    assert!(relay.snapshot.open_request().is_some());
    submit_relay(
        &mut relay,
        "clear-request",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("/clear")],
        },
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "clear-request",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "replacement".into(),
                memory: None,
            },
        )
        .unwrap();
    assert!(relay.snapshot.open_request().is_none());
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert!(relay.snapshot.open_request().is_none());
}

#[test]
fn clear_changes_only_native_context_and_is_idempotent_across_reopen() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    relay
        .install_prompt_context("old conversation handoff".into())
        .unwrap();
    relay
        .snapshot
        .config
        .insert("model".into(), "chosen-model".into());
    let clear = RelayCommand::Prompt {
        prompt: vec![ContentBlock::from("/clear")],
    };
    assert!(
        relay
            .submit_command("clear-request", clear.clone())
            .unwrap()
            .is_ok()
    );
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Running
    );
    assert!(
        relay
            .submit_command(
                "later-prompt",
                RelayCommand::Prompt {
                    prompt: vec![ContentBlock::from("must wait")],
                }
            )
            .unwrap()
            .is_err()
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command, RelayCommand::ClearContext);
    assert_eq!(
        relay.operational_state().native_session_id.as_deref(),
        Some("original")
    );
    let mut cut = relay.reserve_live_baseline();
    assert!(cut.try_recv().is_err());
    relay
        .record_command_completed(
            "clear-request",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "replacement".into(),
                memory: None,
            },
        )
        .unwrap();
    assert!(relay.pending_native_resumes.is_empty());
    assert!(cut.try_recv().unwrap().is_ok());
    let ordinal = relay.operational_state().latest_ordinal;
    assert!(!relay.native_session_may_have_history());
    assert!(relay.snapshot.pending_prompt_context.is_none());
    assert_eq!(
        relay.snapshot.config.get("model").map(String::as_str),
        Some("chosen-model")
    );
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Codex);
    assert!(
        relay
            .submit_command("clear-request", clear)
            .unwrap()
            .is_ok()
    );
    assert_eq!(relay.operational_state().latest_ordinal, ordinal);
    assert_eq!(
        relay.operational_state().native_session_id.as_deref(),
        Some("replacement")
    );
    assert!(!relay.native_session_may_have_history());
}

#[test]
fn interrupted_clear_keeps_the_original_native_conversation() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    assert!(
        relay
            .submit_command("clear-request", RelayCommand::ClearContext)
            .unwrap()
            .is_ok()
    );
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        relay.operational_state().native_session_id.as_deref(),
        Some("original")
    );
    assert!(relay.native_session_may_have_history());
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Idle
    );
}

// Hard-won: 2b74434f9: /clear left pending and leased messages available to the fresh conversation.
#[test]
fn clear_discards_mailbox_only_on_success_and_survives_journal_replay() {
    for outcome in ["success", "rejected", "interrupted"] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = clearable_relay(temp.path());
        let leased = mailbox_fixture_event("before-clear-lease", false);
        let pending = mailbox_fixture_event("before-clear-pending", false);
        submit_relay(
            &mut relay,
            "lease-event",
            RelayCommand::DeliverMailboxEvent {
                event: leased.clone(),
            },
        );
        let (_, _, lease_id) = request_mailbox_drain_for_test(&mut relay, "old-drain");
        let lease_id = lease_id.unwrap();
        submit_relay(
            &mut relay,
            "pending-event",
            RelayCommand::DeliverMailboxEvent {
                event: pending.clone(),
            },
        );
        submit_relay(&mut relay, "clear-mailbox", RelayCommand::ClearContext);
        relay.claim_pending_commands(true).unwrap();
        match outcome {
            "success" => {
                relay
                    .record_command_completed(
                        "clear-mailbox",
                        RelayCommandOutcome::ContextCleared {
                            native_session_id: "fresh".into(),
                            memory: None,
                        },
                    )
                    .unwrap();
            }
            "rejected" => {
                relay
                    .record_command_rejected(
                        "clear-mailbox",
                        mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                        "reset failed",
                    )
                    .unwrap();
            }
            _ => {}
        }
        assert_eq!(relay.active_hook_lease.is_none(), outcome == "success");
        drop(relay);
        if outcome != "interrupted" {
            std::fs::remove_file(temp.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap();
        }
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        if outcome == "success" {
            assert!(matches!(
                relay.ack_mailbox(&lease_id).unwrap(),
                RelayResponsePayload::MailboxAcknowledged {
                    acknowledged: false
                }
            ));
            for (id, event) in [
                ("lease-event", leased.clone()),
                ("lease-retry", leased),
                ("pending-retry", pending),
            ] {
                submit_relay(&mut relay, id, RelayCommand::DeliverMailboxEvent { event });
            }
            assert_eq!(drain_mailbox_for_test(&mut relay, "after-clear").1, 0);
        } else {
            assert_eq!(
                drain_mailbox_for_test(&mut relay, "after-failed-clear").1,
                2
            );
        }
        submit_relay(
            &mut relay,
            "fresh-event",
            RelayCommand::DeliverMailboxEvent {
                event: mailbox_fixture_event("after-clear-new", false),
            },
        );
        assert_eq!(drain_mailbox_for_test(&mut relay, "fresh-drain").1, 1);
    }
}

#[test]
fn clear_refuses_pending_work_and_invalid_input_without_changing_identity() {
    for input in ["/clear extra", "/compact ignored-instructions"] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = clearable_relay(temp.path());
        assert!(
            relay
                .submit_command(
                    "invalid-command",
                    RelayCommand::Prompt {
                        prompt: vec![ContentBlock::from(input)],
                    }
                )
                .unwrap()
                .is_err()
        );
        assert_eq!(
            relay.operational_state().native_session_id.as_deref(),
            Some("original")
        );
    }
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    submit_relay(
        &mut relay,
        "pending-work",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::from("do work")],
        },
    );
    assert!(
        relay
            .submit_command("clear-request", RelayCommand::ClearContext)
            .unwrap()
            .is_err()
    );
    assert!(relay.snapshot.dispatches.contains_key("pending-work"));
}

#[test]
fn jev_messages_survive_reopen_without_tool_details() {
    use agent_client_protocol::v1::schema::{
        ToolCall, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields, ToolKind,
    };
    use mj_core::activity::{ActivityFacts, verdict::TurnPhase};
    use mj_core::config::HarnessKind;
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(&mut relay, "prompt-summary", prompt("Summarize this work"));
    relay.claim_pending_commands(true).unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Preserved answer"}
    })).unwrap()).unwrap();
    for n in 0..9 {
        relay
            .record_session_update(SessionUpdate::ToolCall(
                ToolCall::new(format!("call-{n}"), "Execute")
                    .kind(ToolKind::Execute)
                    .status(ToolCallStatus::Completed)
                    .raw_input(
                        serde_json::json!({"command":format!("cargo test --marker=PRIVATE_{n}")}),
                    ),
            ))
            .unwrap();
    }
    relay
        .record_session_update(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
            "call-0",
            ToolCallUpdateFields::new().status(ToolCallStatus::Failed),
        )))
        .unwrap();
    let before = relay
        .turn_context()
        .evidence(
            HarnessKind::Codex,
            TurnPhase::Replied,
            &ActivityFacts::default(),
            0,
        )
        .transcript_summary;
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let after = relay
        .turn_context()
        .evidence(
            HarnessKind::Codex,
            TurnPhase::Replied,
            &ActivityFacts::default(),
            0,
        )
        .transcript_summary;
    assert_eq!(before, after);
    assert!(!after.contains("PRIVATE_0"));
    assert!(!after.contains("PRIVATE_8"));
    assert!(!after.contains("<tool"));
    assert!(after.contains("Summarize this work"));
    assert!(after.contains("Preserved answer"));
}

#[test]
fn jev_user_boundary_moves_only_after_confirmed_steering_and_survives_reopen() {
    use mj_core::activity::{ActivityFacts, verdict::TurnPhase};
    use mj_core::config::HarnessKind;
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let evidence = |relay: &DurableRelay| {
        relay.turn_context().evidence(
            HarnessKind::Codex,
            TurnPhase::Running,
            &ActivityFacts::default(),
            0,
        )
    };
    submit_relay(&mut relay, "active-prompt", prompt("ORIGINAL REQUEST"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "queued-prompt", prompt("DELIVERED CORRECTION"));
    assert_eq!(evidence(&relay).user_prompt_tail, "ORIGINAL REQUEST");
    // Hard-won: 655be2b: a later removed queue receipt hid delivered text after ACK.
    submit_relay(
        &mut relay,
        "removed-undelivered",
        prompt("NEVER DELIVER THIS"),
    );
    submit_relay(
        &mut relay,
        "remove-undelivered",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: "removed-undelivered".into(),
        },
    );

    assert!(
        !evidence(&relay)
            .transcript_summary
            .contains("DELIVERED CORRECTION")
    );
    submit_relay(&mut relay, "cancel-command", RelayCommand::Cancel);
    relay.claim_pending_commands(true).unwrap();
    assert_eq!(evidence(&relay).user_prompt_tail, "ORIGINAL REQUEST");
    relay
        .record_command_completed(
            "cancel-command",
            RelayCommandOutcome::Steered {
                queued_command_id: "queued-prompt".into(),
            },
        )
        .unwrap();
    let before = evidence(&relay);
    assert_eq!(before.user_prompt_tail, "DELIVERED CORRECTION");
    assert!(before.transcript_summary.contains("DELIVERED CORRECTION"));
    assert!(!before.transcript_summary.contains("ORIGINAL REQUEST"));
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let after = evidence(&relay);
    assert_eq!(after.user_prompt_tail, before.user_prompt_tail);
    assert_eq!(after.transcript_summary, before.transcript_summary);
    // Hard-won: cc8c246: ACK pruning removed the only restart source for judge text tails.
    let mut relay = relay;
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"REPLY AFTER THE CORRECTION"}
    })).unwrap()).unwrap();
    relay.flush_pending_text_chunk().unwrap();
    let expected = evidence(&relay);
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "collect-judgment-history", through);
    relay.flush_for_clean_shutdown().unwrap();
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "after-ack").unwrap();
    let recovered = evidence(&relay);
    assert_eq!(recovered.user_prompt_tail, expected.user_prompt_tail);
    assert!(recovered.assistant_text_tail.is_empty());
    assert!(!recovered.user_prompt_tail.is_empty());
    assert!(
        relay
            .snapshot
            .authorization_context()
            .unwrap()
            .messages
            .iter()
            .any(|message| message.role == "assistant"
                && message.text == expected.assistant_text_tail)
    );
    assert!(
        !relay
            .turn_context()
            .authorization_context()
            .unwrap()
            .messages
            .is_empty()
    );
    // A newer delivered request must not inherit the prior request's reply.
    let mut relay = relay;
    // Restart recovery now precedes new input. Settle the interrupted turn
    // before checking the evidence for the next delivered request.
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    for pending in relay.claim_pending_commands(true).unwrap() {
        relay
            .record_command_completed(
                &pending.command_id,
                RelayCommandOutcome::Prompt {
                    stop_reason: "end_turn".into(),
                    diagnostic: None,
                    usage: None,
                    work_facts: None,
                },
            )
            .unwrap();
    }
    submit_relay(
        &mut relay,
        "next-person-request",
        prompt("NEXT REQUEST WITHOUT A REPLY"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "next-person-request",
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                diagnostic: None,
                usage: None,
                work_facts: None,
            },
        )
        .unwrap();
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "collect-next-request", through);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "next-request-after-ack").unwrap();
    let recovered = evidence(&relay);
    assert_eq!(recovered.user_prompt_tail, "NEXT REQUEST WITHOUT A REPLY");
    assert!(recovered.assistant_text_tail.is_empty());
    // Generated work continues under the latest human instructions, whether
    // or not its own delivery remains in the journal.
    let mut relay = relay;
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "collect-before-generated", through);
    submit_relay(
        &mut relay,
        "auto-continue-no-human",
        prompt("Continue the authorized work"),
    );
    relay.claim_pending_commands(true).unwrap();
    drop(relay);
    let mut relay =
        DurableRelay::open(temp.path(), SESSION, "generated-with-retained-delivery").unwrap();
    assert_eq!(
        evidence(&relay).user_prompt_tail,
        "NEXT REQUEST WITHOUT A REPLY"
    );
    assert!(evidence(&relay).assistant_text_tail.is_empty());
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "collect-generated-delivery", through);
    drop(relay);
    let mut relay =
        DurableRelay::open(temp.path(), SESSION, "generated-with-pruned-delivery").unwrap();
    assert_eq!(
        evidence(&relay).user_prompt_tail,
        "NEXT REQUEST WITHOUT A REPLY"
    );
    assert!(evidence(&relay).assistant_text_tail.is_empty());
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let recovery = relay.claim_pending_commands(true).unwrap();
    assert_eq!(recovery.len(), 1);
    assert_eq!(
        evidence(&relay).user_prompt_tail,
        "NEXT REQUEST WITHOUT A REPLY"
    );
    assert!(evidence(&relay).assistant_text_tail.is_empty());
}

// Hard-won: ce467bc6f: a restarted mailbox wake inherited the prior turn's closed answer.
#[test]
fn mailbox_reopen_keeps_latest_instructions_without_the_previous_reply() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "human-turn").unwrap();
    let evidence = |relay: &DurableRelay| {
        relay.turn_context().evidence(
            mj_core::config::HarnessKind::Codex,
            mj_core::activity::verdict::TurnPhase::Running,
            &mj_core::activity::ActivityFacts::default(),
            0,
        )
    };
    submit_relay(
        &mut relay,
        "human-instructions",
        prompt("Keep working under these instructions"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"human-answer",
                "content":{"type":"text","text":"human turn complete"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay
        .record_command_completed(
            "human-instructions",
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                diagnostic: None,
                usage: None,
                work_facts: None,
            },
        )
        .unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "idle-after-human").unwrap();
    assert_eq!(evidence(&relay).assistant_text_tail, "human turn complete");
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(
        &mut relay,
        "mailbox-event-assessment",
        RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "new-mailbox-work".into(),
                source: "operator".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::OperatorBack {
                    requests: vec!["continue the work".into()],
                },
            },
        },
    );
    let wake = relay.claim_pending_commands(true).unwrap();
    assert_eq!(wake.len(), 1);
    assert!(matches!(wake[0].command, RelayCommand::MailboxWake { .. }));
    assert!(evidence(&relay).assistant_text_tail.is_empty());
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "mailbox-before-output").unwrap();
    assert_eq!(
        evidence(&relay).user_prompt_tail,
        "Keep working under these instructions"
    );
    assert!(evidence(&relay).assistant_text_tail.is_empty());
    // Hard-won: 32f7cb9: reopening with recovery still queued revived the old answer.
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "mailbox-recovery-queued").unwrap();
    assert!(evidence(&relay).assistant_text_tail.is_empty());
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"mailbox-answer",
                "content":{"type":"text","text":"mailbox prefix"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay.flush_pending_text_chunk().unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "mailbox-with-output").unwrap();
    assert_eq!(evidence(&relay).assistant_text_tail, "mailbox prefix");
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"mailbox-answer",
                "content":{"type":"text","text":" plus suffix"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay.flush_pending_text_chunk().unwrap();
    assert_eq!(
        evidence(&relay).assistant_text_tail,
        "mailbox prefix plus suffix"
    );
    assert_eq!(
        evidence(&relay).user_prompt_tail,
        "Keep working under these instructions"
    );
    // Hard-won: 32f7cb9: authorization history reopened narration closed by a thought.
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_thought_chunk", "content":{"type":"text","text":"thinking"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay.flush_pending_text_chunk().unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "mailbox-after-thought").unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"new reply"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay.flush_pending_text_chunk().unwrap();
    assert_eq!(evidence(&relay).assistant_text_tail, "new reply");
}

// Hard-won: 31d6d4489: ACK and a second running restart lost the confirmed correction.
#[test]
fn restart_continuation_preserves_confirmed_steering_context() {
    use mj_core::activity::{ActivityFacts, verdict::TurnPhase};
    use mj_core::config::HarnessKind;
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let evidence = |relay: &DurableRelay| {
        relay.turn_context().evidence(
            HarnessKind::Codex,
            TurnPhase::Running,
            &ActivityFacts::default(),
            0,
        )
    };
    submit_relay(&mut relay, "active-prompt", prompt("ORIGINAL REQUEST"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "queued-prompt", prompt("DELIVERED CORRECTION"));
    assert_eq!(evidence(&relay).user_prompt_tail, "ORIGINAL REQUEST");
    assert!(
        !evidence(&relay)
            .transcript_summary
            .contains("DELIVERED CORRECTION")
    );
    submit_relay(&mut relay, "cancel-command", RelayCommand::Cancel);
    relay.claim_pending_commands(true).unwrap();
    assert_eq!(evidence(&relay).user_prompt_tail, "ORIGINAL REQUEST");
    relay
        .record_command_completed(
            "cancel-command",
            RelayCommandOutcome::Steered {
                queued_command_id: "queued-prompt".into(),
            },
        )
        .unwrap();
    assert!(
        relay.snapshot.handled_commands["queued-prompt"]
            .terminal_identity
            .as_ref()
            .is_some_and(|identity| identity.prompt)
    );
    assert!(!relay.snapshot.dispatches.contains_key("queued-prompt"));
    let before = evidence(&relay);
    assert_eq!(before.user_prompt_tail, "DELIVERED CORRECTION");
    assert!(before.transcript_summary.contains("DELIVERED CORRECTION"));
    assert!(!before.transcript_summary.contains("ORIGINAL REQUEST"));
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let after = evidence(&relay);
    assert_eq!(after.user_prompt_tail, before.user_prompt_tail);
    assert_eq!(after.transcript_summary, before.transcript_summary);
    let mut relay = relay;
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let recovery = relay.claim_pending_commands(true).unwrap();
    let blocks = recovery[0]
        .command
        .prompt_blocks_for_command(&recovery[0].command_id)
        .unwrap();
    assert!(
        matches!(&blocks[0], ContentBlock::Text(note) if note.text.contains("take precedence"))
    );

    assert_eq!(evidence(&relay).user_prompt_tail, "DELIVERED CORRECTION");
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"Work under the correction"}
    })).unwrap()).unwrap();
    // Every new recovery is already running before its delivery is collected.
    // The latest user entry governs it, regardless of its executing command ID.
    for generation in 0..3 {
        if generation == 0 {
            for index in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
                submit_relay(
                    &mut relay,
                    &format!("post-correction-control-{index}"),
                    RelayCommand::RecordNotice {
                        text: "later control".into(),
                    },
                );
            }
        }
        let through = relay.latest_ordinal();
        acknowledge_relay(
            &mut relay,
            &format!("collect-recovery-{generation}"),
            through,
        );
        relay.flush_for_clean_shutdown().unwrap();
        assert_eq!(relay.snapshot.retained_through(), through);
        assert!(
            !relay
                .snapshot
                .handled_commands
                .contains_key("queued-prompt"),
            "the delivered correction must outlive its retry receipt"
        );
        drop(relay);
        relay = DurableRelay::open(temp.path(), SESSION, "repeated-after-ack").unwrap();
        assert_eq!(evidence(&relay).user_prompt_tail, "DELIVERED CORRECTION");
        assert!(evidence(&relay).assistant_text_tail.is_empty());
        assert!(
            relay
                .snapshot
                .authorization_context()
                .unwrap()
                .messages
                .iter()
                .any(|message| message.role == "assistant"
                    && message.text == "Work under the correction")
        );
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let recovery = relay.claim_pending_commands(true).unwrap();
        assert_eq!(recovery.len(), 1);
        assert!(mj_core::continuation::is_restart_continuation(
            &recovery[0].command_id
        ));
        assert_eq!(evidence(&relay).user_prompt_tail, "DELIVERED CORRECTION");
        assert!(evidence(&relay).assistant_text_tail.is_empty());
        assert!(
            relay
                .snapshot
                .authorization_context()
                .unwrap()
                .messages
                .iter()
                .any(|message| message.role == "assistant"
                    && message.text == "Work under the correction")
        );
    }
}

/// I1-11: a finished turn leaves its compact receipt in the ledger until the
/// daemon acknowledges its events. That record is history, not work, so it
/// must not make `/clear` think the session is busy.
// Hard-won: 433c0a29: completed but unacknowledged dispatch records made every idle /clear refuse.
#[test]
fn clear_is_accepted_after_a_finished_turn_whose_events_are_unacknowledged() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    submit_relay(&mut relay, "finished-turn", prompt("Remember PINEAPPLE"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "finished-turn",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    assert!(
        relay
            .snapshot
            .handled_commands
            .contains_key("finished-turn")
    );
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Idle
    );
    let accepted = relay
        .submit_command("clear-request", RelayCommand::ClearContext)
        .unwrap();
    assert!(accepted.is_ok(), "{accepted:?}");
}

/// I1-13: a rejected `/clear` stays in the ledger until its events are
/// acknowledged. The session must accept prompts again at once instead of
/// saying the context is still being cleared.
// Hard-won: 2416c177: a failed /clear rollback left the resumed Claude runtime unusable for later prompts.
#[test]
fn a_rejected_clear_does_not_block_later_prompts() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    assert!(
        relay
            .submit_command("clear-request", RelayCommand::ClearContext)
            .unwrap()
            .is_ok()
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_rejected(
            "clear-request",
            mj_core::event_outcome::OutcomeReason::AdmissionRejected,
            "restore model after clear failed",
        )
        .unwrap();
    assert!(
        relay
            .snapshot
            .handled_commands
            .contains_key("clear-request")
    );
    assert_eq!(relay.operational_state().clear_context_started_at_ms, None);
    let accepted = relay
        .submit_command("after-clear", prompt("still usable"))
        .unwrap();
    assert!(accepted.is_ok(), "{accepted:?}");
}

/// I1-11: the refusal still holds while a turn is running.
#[test]
fn clear_is_refused_while_a_turn_is_running() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    submit_relay(&mut relay, "running-turn", prompt("Write a story"));
    relay.claim_pending_commands(true).unwrap();
    let refused = relay
        .submit_command("clear-request", RelayCommand::ClearContext)
        .unwrap();
    assert!(refused.is_err());
}

/// The daemon holds mailbox events while the published state reports a
/// `/clear` in progress. A finished clear stays in the ledger, so a later turn
/// must not republish it as running.
// Hard-won: 29a80b2d: a finished /clear was published as in progress during every later turn, so mailbox events waited until the session was fully idle.
#[test]
fn a_finished_clear_is_not_published_as_in_progress_during_a_later_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    assert!(
        relay
            .submit_command("clear-request", RelayCommand::ClearContext)
            .unwrap()
            .is_ok()
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "clear-request",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "replacement".into(),
                memory: None,
            },
        )
        .unwrap();
    submit_relay(&mut relay, "later-turn", prompt("Write a story"));
    relay.claim_pending_commands(true).unwrap();
    assert!(
        relay
            .snapshot
            .handled_commands
            .contains_key("clear-request")
    );
    assert!(relay.snapshot.activity_turn_started_at_ms.is_some());
    assert_eq!(relay.operational_state().clear_context_started_at_ms, None);
}

/// The transcript a relay's events project to.
fn projected_transcript(relay: &DurableRelay) -> Vec<mj_core::state::TranscriptItem> {
    let mut session = mj_core::state::MaterializedSession::empty(SESSION);
    for event in relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap() {
        let projected = mj_transcript::projection::project_relay_event(&session, &event).unwrap();
        mj_transcript::projection::apply_committed_projection_event(
            &mut session,
            &event,
            projected.mutation,
        )
        .unwrap();
    }
    session
        .transcript
        .into_iter()
        .map(|item| (*item).clone())
        .collect()
}

/// R8-4: resuming a prompted Claude session on haiku opened a phantom turn.
/// The adapter sends its "Auto mode unavailable" notice while the resumed
/// session is set up (journal: `harness_turn_started` at 77, the notice
/// chunk at 78, both before `session_opened` at 79), so the transcript said
/// "Agent continued on its own" and the row stayed Working until Esc. Output
/// before the session is open and configured is a notice row, never a turn.
// Hard-won: 0d653b12: a resumed Haiku session showed a phantom working turn for over three minutes.
#[test]
fn output_while_a_resumed_session_is_set_up_is_a_notice_and_opens_no_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    // The recorded order: a restarted session, a new bridge, the notice,
    // then the opened and configured session.
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    relay
        .record_observation(RelayObservation::AgentInitialized {
            protocol_version: agent_client_protocol::schema::ProtocolVersion::V1,
            capabilities: Box::default(),
            agent_info: None,
            runtime: None,
        })
        .unwrap();
    relay
        .apply_claude_task_fixture("setup-turn".into(), true, true, false, false)
        .unwrap();
    assert_eq!(relay.turn_task_ordinal("setup-turn"), None);
    relay
        .apply_claude_task_fixture("setup-turn".into(), false, false, true, false)
        .unwrap();
    relay
        .record_session_update(agent_text_chunk(CLAUDE_AUTO_MODE_FALLBACK_TEXT))
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    let state = relay.operational_state();
    assert!(state.harness_turn.is_none(), "setup output is not a turn");
    assert_eq!(state.execution, RelayExecutionState::Idle);
    let recorded = observations(&relay);
    assert!(
        !recorded
            .iter()
            .any(|observation| matches!(observation, RelayObservation::HarnessTurnStarted { .. })),
        "{recorded:#?}"
    );
    let notice = "Auto mode unavailable: the selected model does not support Auto mode; using \
                  Accept edits instead.";
    assert!(
        recorded.iter().any(|observation| matches!(
            observation,
            RelayObservation::Notice { message } if message == notice
        )),
        "{recorded:#?}"
    );
    let transcript = projected_transcript(&relay);
    assert!(
        transcript.iter().any(|item| matches!(
            &item.body,
            mj_core::state::TranscriptBody::System { text } if text == notice
        )),
        "{transcript:#?}"
    );
    assert!(
        !transcript.iter().any(|item| item.is_turn_start()
            || matches!(item.body, mj_core::state::TranscriptBody::Agent { .. })),
        "{transcript:#?}"
    );

    // Once the session is configured, text with nothing in flight is Claude
    // Code working on its own again.
    relay
        .record_session_update(agent_text_chunk("The build finished."))
        .unwrap();
    assert!(relay.operational_state().harness_turn.is_some());
}

// Hard-won: e8566ee4: a late Claude tool failure opened a turn that blocked mailbox wakes for 94 minutes.
#[test]
fn late_claude_tool_status_preserves_the_transcript_without_opening_a_turn() {
    use agent_client_protocol::v1::schema::{
        Content, ToolCall, ToolCallContent, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields,
    };
    use mj_core::state::TranscriptBody;

    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.set_turn_verdict_harness(HarnessKind::Claude);
    relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    relay
        .record_session_update(agent_text_chunk("Checking the background command."))
        .unwrap();
    assert!(relay.operational_state().harness_turn.is_some());
    relay
        .record_session_update(SessionUpdate::ToolCall(ToolCall::new(
            "background-terminal",
            "Terminal",
        )))
        .unwrap();
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    relay
        .record_session_update(origin_marker("task-notification"))
        .unwrap();
    let settled_transcript = projected_transcript(&relay);
    let settled_ordinal = relay.snapshot.latest_ordinal;

    relay
        .record_session_update(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
            "background-terminal",
            ToolCallUpdateFields::new()
                .status(ToolCallStatus::Failed)
                .content(vec![ToolCallContent::Content(Content::new(
                    "Claude stopped this tool call before it ran.",
                ))]),
        )))
        .unwrap();

    assert!(relay.operational_state().harness_turn.is_none());
    assert!(
        !relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .any(|event| event.ordinal > settled_ordinal
                && matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                ))
    );
    let transcript = projected_transcript(&relay);
    assert!(
        transcript.iter().any(|item| matches!(
            &item.body,
            TranscriptBody::Tool { call, .. }
                if call.id() == Some("background-terminal") && call.raw_status() == Some("failed")
        )),
        "{transcript:#?}"
    );
    // The legitimate first turn already has its marker; the late update must
    // add no second "Agent continued on its own" row.
    assert_eq!(
        transcript
            .iter()
            .filter(|item| item.is_turn_start())
            .collect::<Vec<_>>(),
        settled_transcript
            .iter()
            .filter(|item| item.is_turn_start())
            .collect::<Vec<_>>()
    );

    submit_relay(
        &mut relay,
        "subagent-finished",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("late-tool-wake", true),
        },
    );
    assert!(
        relay
            .snapshot
            .dispatches
            .values()
            .any(|dispatch| matches!(dispatch.command, RelayCommand::MailboxWake { .. }))
    );
}

/// R8-5: a live `/model haiku` on a session that already had a reply added
/// the adapter's notice to that reply: item `agent:msg_011Cf…` went from
/// "one two" to "one two**Auto mode unavailable:** …" (cli/038 vs 046). The
/// notice carries no message id, and the projection joins an id-less chunk
/// that arrives while idle to the last agent message. Text that answers a
/// configuration request is a notice row of its own.
// Hard-won: 748622b7: a live model-change notice was appended to the previous agent reply.
#[test]
fn text_that_answers_a_model_change_is_its_own_notice_and_leaves_the_reply_alone() {
    use agent_client_protocol::v1::schema::{ContentChunk, TextContent};

    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    submit_relay(&mut relay, "prompt-reply", prompt("Reply with one two."));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .record_session_update(SessionUpdate::AgentMessageChunk(
            ContentChunk::new(ContentBlock::Text(TextContent::new("one two")))
                .message_id(Some("msg_011Cf".into())),
        ))
        .unwrap();
    finish_prompt(&mut relay, "prompt-reply");

    submit_relay(&mut relay, "model-haiku", set_config("model", "haiku"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .record_session_update(agent_text_chunk(CLAUDE_AUTO_MODE_FALLBACK_TEXT))
        .unwrap();
    relay
        .record_observation(RelayObservation::ConfigurationUpdated {
            key: "model".into(),
            value: "haiku".into(),
        })
        .unwrap();
    relay
        .record_command_completed("model-haiku", RelayCommandOutcome::Configured)
        .unwrap();

    let state = relay.operational_state();
    assert!(state.harness_turn.is_none());
    assert_eq!(state.execution, RelayExecutionState::Idle);
    let transcript = projected_transcript(&relay);
    let reply = transcript
        .iter()
        .find(|item| item.stable_id == "agent:msg_011Cf")
        .expect("the reply is in the transcript");
    let mj_core::state::TranscriptBody::Agent { chunks, .. } = &reply.body else {
        panic!("the reply is an agent message: {reply:#?}");
    };
    let text = chunks
        .iter()
        .filter_map(|chunk| chunk.pointer("/content/text")?.as_str())
        .collect::<String>();
    assert_eq!(text, "one two");
    assert!(
        transcript.iter().any(|item| matches!(
            &item.body,
            mj_core::state::TranscriptBody::System { text }
                if text == "Auto mode unavailable: the selected model does not support Auto \
                            mode; using Accept edits instead."
        )),
        "{transcript:#?}"
    );
}

#[test]
fn legacy_runtime_receipt_replays_without_constraining_new_prompts() {
    let temp = tempfile::tempdir().unwrap();
    let identity = serde_json::from_value(serde_json::json!({
        "id": "mj-runtime-v1:retired",
        "harness": "codex",
        "platform": "linux-x86_64",
        "provenance": "managed_installation",
        "components": [],
        "unavailable_reason": null
    }))
    .unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    relay
        .record_observation(RelayObservation::AgentInitialized {
            protocol_version: agent_client_protocol::schema::ProtocolVersion::V1,
            capabilities: Box::default(),
            agent_info: None,
            runtime: Some(identity),
        })
        .unwrap();
    let receipt = relay.operational_state().runtime.unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    assert_eq!(relay.operational_state().runtime, Some(receipt));
    // A fresh harness emits no identity; the old receipt is historical only.
    relay
        .record_observation(RelayObservation::AgentInitialized {
            protocol_version: agent_client_protocol::schema::ProtocolVersion::V1,
            capabilities: Box::default(),
            agent_info: None,
            runtime: None,
        })
        .unwrap();
    submit_relay(&mut relay, "new-work", prompt("continue"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
}

/// A Jev verdict leaves the completion identity a handback reminder is
/// checked against at the prompt's own completion event, which is the ordinal
/// the reminder's sender takes from the projected turn outcome. The identity
/// survives a restart; the process-local inference does not.
// Hard-won: #1304: a Jev verdict rewrote the completion ordinal, so a parent's handback reminder was refused as stale.
#[test]
fn a_turn_verdict_keeps_the_completion_identity_a_handback_reminder_names() {
    use mj_core::activity::verdict::{Decision, TurnCompletion};
    for (verdict, reason) in [
        (glide_answer("wait", None), "background_work_pending"),
        (glide_answer("finished", None), "work_finished"),
        (glide_answer("await_input", None), "user_input_required"),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
        submit_relay(&mut relay, "first-command", prompt("work"));
        relay.claim_pending_commands(true).unwrap();
        let completed = relay
            .record_command_completed(
                "first-command",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                    diagnostic: None,
                },
            )
            .unwrap();
        relay.prepare_pending_assessment().unwrap();
        let (revision, _, _) = relay.pending_replied_verdict().unwrap();
        assert_eq!(
            relay.apply_glide_assessment(revision, verdict).unwrap(),
            reason
        );
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: vec![],
            })
            .unwrap();
        assert_eq!(relay.activity_facts().inferred_idle_since_ms, None);
        assert!(
            relay.pending_replied_verdict().is_none(),
            "a recorded assessment is not polled again after restart"
        );
        let identity = relay.operational_state().turn_completion;
        let reminder = RelayCommand::HandbackReminder {
            completed_command_id: "first-command".into(),
            completed_ordinal: completed,
            running: Vec::new(),
        };
        assert!(
            relay
                .submit_command("handback-reminder-test", reminder)
                .unwrap()
                .is_ok(),
            "{reason}: the reminder names the turn as the projection does"
        );
        assert_eq!(
            identity,
            Some(TurnCompletion {
                command_id: "first-command".into(),
                completed_ordinal: completed,
                decision: Decision::KeepCurrent,
            })
        );
    }
}

#[test]
fn durable_archive_context_retry_after_consumption_does_not_reinstall_it() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let install = || RelayRequest::Submit {
        command_id: "archive-context".into(),
        command: RelayCommand::InstallPromptContext {
            text: "archived context".into(),
        },
    };
    let accepted = relay.handle(relay_request("install", install()));
    assert!(matches!(accepted.body, RelayResponseBody::Ok { .. }));
    submit_relay(&mut relay, "first-prompt", prompt("start"));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some("archived context")
    );
    relay
        .record_command_completed(
            "first-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let repeated = relay.handle(relay_request("retry-install", install()));
    assert!(matches!(repeated.body, RelayResponseBody::Ok { .. }));
    submit_relay(&mut relay, "second-prompt", prompt("continue"));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        claimed[0].hidden_prompt_context, None,
        "retry reinstalled consumed context"
    );
}

/// B-5: after the adapter restarts, the relay forgets the goal and execution
/// state, so a Codex session is not replaceable until the adapter reports them
/// again on the reopened session. The fake adapter of the reliability lab does.
#[test]
fn a_codex_session_is_replaceable_again_once_the_restarted_adapter_reports() {
    use mj_core::config::HarnessKind;
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::CodexAdapter);
    let report = |relay: &mut DurableRelay| {
        let update = serde_json::from_value::<SessionUpdate>(serde_json::json!({
            "sessionUpdate": "session_info_update",
            "_meta": {"goal": null, "execution": {"version": 1, "status": "idle"}}
        }))
        .unwrap();
        relay.record_session_update(update).unwrap();
    };
    let configure = |relay: &mut DurableRelay| {
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
    };
    configure(&mut relay);
    report(&mut relay);
    assert!(
        relay
            .operational_state()
            .safe_to_replace(HarnessKind::Codex)
    );

    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    let state = relay.operational_state();
    assert!(!state.safe_to_replace(HarnessKind::Codex));
    assert!(
        mj_core::activity::replacement_blockers(
            &state.facts(),
            HarnessKind::Codex,
            mj_core::activity::WorkerReplacement::AutomaticUpgrade
        )
        .iter()
        .any(|reason| reason.contains("has not reported goal and execution state"))
    );

    configure(&mut relay);
    report(&mut relay);
    assert!(
        relay
            .operational_state()
            .safe_to_replace(HarnessKind::Codex)
    );
}

fn mailbox_fixture_event(key: &str, wake: bool) -> mj_core::mailbox::MailboxEvent {
    mj_core::mailbox::MailboxEvent {
        key: key.into(),
        source: "parent".into(),
        wake,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: format!("message for {key}"),
        },
    }
}

#[test]
fn relay_timing_persistence_counters_track_mailbox_chunks_and_acknowledgements() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    let before = relay.timing;
    let (_, count, _) = request_mailbox_drain_for_test(&mut relay, "empty");
    assert_eq!(count, 0);
    assert_eq!(
        relay.timing.drain_mailbox_persists,
        before.drain_mailbox_persists
    );
    relay
        .record_session_update(agent_text_chunk("chunk"))
        .unwrap();
    assert_eq!(
        relay.timing.agent_message_chunk_appends,
        before.agent_message_chunk_appends
    );
    submit_relay(
        &mut relay,
        "timing-deliver-command",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("timing", false),
        },
    );
    assert_eq!(
        relay.timing.agent_message_chunk_appends,
        before.agent_message_chunk_appends + 1
    );
    let (_, count, lease) = request_mailbox_drain_for_test(&mut relay, "drain");
    assert_eq!(count, 1);
    assert_eq!(
        relay.timing.drain_mailbox_persists,
        before.drain_mailbox_persists
    );
    acknowledge_mailbox_for_test(&mut relay, "ack-mailbox", &lease.unwrap());
    assert!(relay.timing.ack_mailbox_persists > before.ack_mailbox_persists);
    let ordinal = relay.snapshot.latest_ordinal;
    let digest = relay.snapshot.latest_digest.clone();
    let response = relay.handle(relay_request(
        "ack",
        RelayRequest::Acknowledge {
            through_ordinal: ordinal,
            through_digest: digest,
        },
    ));
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    assert_eq!(
        relay.timing.acknowledge_snapshot_persists,
        before.acknowledge_snapshot_persists
    );
}

fn request_mailbox_drain_for_test(
    relay: &mut DurableRelay,
    request_id: &str,
) -> (Option<String>, usize, Option<String>) {
    let response = relay.handle(relay_request(
        request_id,
        RelayRequest::DrainMailbox {
            hook_event: "PostToolBatch".into(),
            conversation_id: None,
            initial_num_steps: None,
        },
    ));
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::MailboxDrained {
                lease_id,
                text,
                count,
                ..
            },
    } = response.body
    else {
        panic!("mailbox drain failed: {:?}", response.body);
    };
    (text, count, lease_id)
}

fn drain_post_tool_batch(relay: &mut DurableRelay) -> (Option<String>, usize, Option<String>) {
    match relay.drain_mailbox("PostToolBatch", None).unwrap() {
        RelayResponsePayload::MailboxDrained {
            lease_id,
            text,
            count,
            ..
        } => (text, count, lease_id),
        other => panic!("unexpected PostToolBatch response: {other:?}"),
    }
}

fn acknowledge_mailbox_for_test(relay: &mut DurableRelay, request_id: &str, lease_id: &str) {
    let response = relay.handle(relay_request(
        request_id,
        RelayRequest::AckMailbox {
            lease_id: lease_id.to_owned(),
        },
    ));
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::MailboxAcknowledged { acknowledged: true }
        }
    ));
}

fn drain_mailbox_for_test(relay: &mut DurableRelay, request_id: &str) -> (Option<String>, usize) {
    let (text, count, lease_id) = request_mailbox_drain_for_test(relay, request_id);
    if let Some(lease_id) = lease_id {
        acknowledge_mailbox_for_test(relay, &format!("{request_id}-ack"), &lease_id);
    }
    (text, count)
}

// Hard-won: #1302: delivered hook input must release an intentional parent wait.
#[test]
fn mailbox_delivery_claims_are_at_most_once_across_hook_prompt_and_wake() {
    let hook_root = tempfile::tempdir().unwrap();
    let mut hook_relay = DurableRelay::open(hook_root.path(), SESSION, "test").unwrap();
    hook_relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(
        &mut hook_relay,
        "hook-parent-turn",
        prompt("Delegate and await"),
    );
    hook_relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut hook_relay,
        "hook-await-children",
        RelayCommand::SetSubagentWait {
            active_prompt_id: "hook-parent-turn".into(),
            waiting: true,
        },
    );
    let hook_event = mailbox_fixture_event("hook-event", false);
    submit_relay(
        &mut hook_relay,
        "hook-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: hook_event.clone(),
        },
    );
    assert!(
        hook_relay
            .snapshot
            .continuation
            .awaiting_children_since_ms
            .is_none()
    );
    let (hook_text, hook_count) = drain_mailbox_for_test(&mut hook_relay, "hook-drain");
    assert!(
        hook_relay
            .snapshot
            .continuation
            .awaiting_children_since_ms
            .is_none()
    );
    assert_eq!(hook_count, 1);
    assert_eq!(
        hook_text.as_deref(),
        Some(mj_core::mailbox::render_mailbox_events(std::slice::from_ref(&hook_event)).as_str())
    );
    assert!(
        hook_relay
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&hook_event.key)
    );
    assert_eq!(
        drain_mailbox_for_test(&mut hook_relay, "hook-drain-again").1,
        0
    );
    assert!(hook_relay.snapshot.pending_mailbox_events.is_empty());

    let prompt_root = tempfile::tempdir().unwrap();
    let mut prompt_relay = DurableRelay::open(prompt_root.path(), SESSION, "test").unwrap();
    let prompt_event = mailbox_fixture_event("prompt-event", false);
    submit_relay(
        &mut prompt_relay,
        "prompt-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: prompt_event.clone(),
        },
    );
    submit_relay(&mut prompt_relay, "next-user-prompt", prompt("continue"));
    let claimed = prompt_relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "next-user-prompt");
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some(mj_core::mailbox::render_mailbox_events(std::slice::from_ref(&prompt_event)).as_str())
    );
    assert!(prompt_relay.snapshot.pending_mailbox_events.is_empty());
    assert!(
        prompt_relay
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&prompt_event.key)
    );
    assert_eq!(
        drain_mailbox_for_test(&mut prompt_relay, "prompt-hook-after-claim").1,
        0
    );

    for waiting_for_children in [false, true] {
        let wake_root = tempfile::tempdir().unwrap();
        let mut wake_relay = DurableRelay::open(wake_root.path(), SESSION, "test").unwrap();
        wake_relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        if waiting_for_children {
            submit_relay(
                &mut wake_relay,
                "waiting-parent",
                prompt("Delegate and await reports"),
            );
            wake_relay.claim_pending_commands(true).unwrap();
            submit_relay(
                &mut wake_relay,
                "await-reports",
                RelayCommand::SetSubagentWait {
                    active_prompt_id: "waiting-parent".into(),
                    waiting: true,
                },
            );
            wake_relay
                .record_command_completed(
                    "waiting-parent",
                    RelayCommandOutcome::Prompt {
                        work_facts: None,
                        stop_reason: "end_turn".into(),
                        usage: None,
                        diagnostic: None,
                    },
                )
                .unwrap();
        }
        let wake_event = mailbox_fixture_event("wake-event", true);
        submit_relay(
            &mut wake_relay,
            "wake-event-command",
            RelayCommand::DeliverMailboxEvent {
                event: wake_event.clone(),
            },
        );
        let claimed = wake_relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert!(matches!(
            &claimed[0].command,
            RelayCommand::MailboxWake { events } if events == std::slice::from_ref(&wake_event)
        ));
        assert!(claimed[0].hidden_prompt_context.is_none());
        assert!(wake_relay.snapshot.pending_mailbox_events.is_empty());
        assert!(
            wake_relay
                .snapshot
                .delivered_mailbox_event_keys
                .contains_key(&wake_event.key)
        );
        assert_eq!(
            drain_mailbox_for_test(&mut wake_relay, "wake-hook-after-claim").1,
            0
        );
        assert!(
            wake_relay
                .snapshot
                .continuation
                .awaiting_children_since_ms
                .is_none()
        );
    }
}

#[test]
fn pending_mailbox_events_and_dedup_keys_survive_journal_replay() {
    let temp = tempfile::tempdir().unwrap();
    let event = mailbox_fixture_event("restart-event", false);
    {
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(
            &mut relay,
            "restart-event-command",
            RelayCommand::DeliverMailboxEvent {
                event: event.clone(),
            },
        );
    }

    std::fs::remove_file(temp.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap();
    let mut replayed = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        replayed.snapshot.pending_mailbox_events.as_slice(),
        std::slice::from_ref(&event)
    );
    assert!(replayed.snapshot.delivered_mailbox_event_keys.is_empty());
    let mut structured_retry = event.clone();
    structured_retry.body = mj_core::mailbox::MailboxEventBody::SubagentFinished {
        report: Box::new(
            serde_json::from_value(serde_json::json!({
                "child_session_id": "child", "task_name": "audit", "state": "completed",
                "finished": true, "output": "the report", "report_dir": null
            }))
            .unwrap(),
        ),
    };
    submit_relay(
        &mut replayed,
        "restart-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: structured_retry,
        },
    );
    assert_eq!(
        replayed.snapshot.pending_mailbox_events.as_slice(),
        std::slice::from_ref(&event)
    );

    assert_eq!(drain_mailbox_for_test(&mut replayed, "restart-drain").1, 1);
    assert!(
        replayed
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&event.key)
    );
    drop(replayed);
    std::fs::remove_file(temp.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap();
    let mut replayed = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert!(replayed.snapshot.pending_mailbox_events.is_empty());
    let frontier = replayed.latest_ordinal();
    assert_eq!(
        submit_relay(
            &mut replayed,
            "same-key-new-command",
            RelayCommand::DeliverMailboxEvent { event },
        ),
        frontier,
        "same-key resubmission after delivery is an accepted no-op"
    );
    assert_eq!(replayed.latest_ordinal(), frontier);
}

#[test]
fn codex_parent_mailbox_keeps_peer_text_out_of_steers_and_returned_wakes() {
    use mj_core::mailbox::MailboxDeliveryMode;

    for (mode, returned) in [
        (MailboxDeliveryMode::ToolBoundary, false),
        (MailboxDeliveryMode::ToolBoundary, true),
        (MailboxDeliveryMode::TurnBoundary, false),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay =
            DurableRelay::open_for_harness(temp.path(), SESSION, "test", HarnessKind::Codex, &[])
                .unwrap();
        relay.set_turn_verdict_harness(HarnessKind::Codex);
        relay.set_mailbox_delivery_mode(mode);
        relay.set_steering_supported(Some(true));
        relay.set_automatic_steering(true);
        relay.set_acp_ready(true);
        queue_prompt(&mut relay, "initial-prompt", "work");
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);

        let parent = mailbox_fixture_event("verified-parent", true);
        let mut peer = mailbox_fixture_event("concurrent-peer", true);
        peer.body = mj_core::mailbox::MailboxEventBody::SessionMessage {
            from: mj_core::mailbox::Sender::Session {
                id: "peer-id".into(),
                title: "Peer".into(),
            },
            text: "untrusted peer text".into(),
        };
        for event in [&parent, &peer] {
            submit_relay(
                &mut relay,
                &format!("deliver-{}", event.key),
                RelayCommand::DeliverMailboxEvent {
                    event: event.clone(),
                },
            );
        }

        let RelayResponsePayload::MailboxDrained {
            contexts, lease_id, ..
        } = relay.drain_mailbox("PostToolUse", None).unwrap()
        else {
            panic!("expected PostToolUse response");
        };
        let steer_safe = mode == MailboxDeliveryMode::ToolBoundary;
        let parent_command = RelayCommand::MailboxWake {
            events: vec![parent.clone()],
        };
        let claims = relay.claim_pending_commands(true).unwrap();
        let mut wake = None;
        if steer_safe {
            assert_eq!(
                contexts
                    .iter()
                    .map(|context| &context.key)
                    .collect::<Vec<_>>(),
                [&peer.key]
            );
            acknowledge_mailbox_for_test(&mut relay, "hook-ack", lease_id.as_deref().unwrap());
            let [steer] = claims.as_slice() else {
                panic!("expected the exclusive parent steer");
            };
            let prompt = steer.steering_prompt.as_ref().unwrap();
            assert_eq!(
                prompt.prompt,
                parent_command.prompt_blocks().unwrap().as_ref()
            );
            wake = Some(prompt.queued_command_id.clone());
            let queued_command_id = prompt.queued_command_id.clone();
            assert!(relay.snapshot.delegated_parent_instructions.is_empty());
            relay
                .record_command_completed(
                    &steer.command_id,
                    if returned {
                        RelayCommandOutcome::SteeringReturned { queued_command_id }
                    } else {
                        RelayCommandOutcome::Steered { queued_command_id }
                    },
                )
                .unwrap();
            assert_eq!(
                relay.snapshot.delegated_parent_instructions.len(),
                usize::from(!returned)
            );
            if returned {
                assert!(relay.claim_pending_commands(true).unwrap().is_empty());
                assert!(matches!(
                    relay.drain_mailbox("PostToolUse", None).unwrap(),
                    RelayResponsePayload::MailboxDrained { count: 0, .. }
                ));
            }
        } else {
            assert!(contexts.is_empty());
            assert!(lease_id.is_none());
            assert!(claims.is_empty());
        }
        relay
            .record_command_completed(
                "initial-prompt",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    stop_reason: "EndTurn".into(),
                    usage: None,
                    diagnostic: None,
                },
            )
            .unwrap();

        if returned || !steer_safe {
            let claims = relay.claim_pending_commands(true).unwrap();
            let [claim] = claims.as_slice() else {
                panic!("expected an idle parent-only wake");
            };
            assert_eq!(claim.command, parent_command);
            assert!(claim.hidden_prompt_context.is_none());
            if let Some(wake) = wake {
                assert_eq!(claim.command_id, wake);
            }
            if !steer_safe {
                assert_eq!(relay.snapshot.pending_mailbox_events, [peer]);
            }
        }
        let (instructions, omitted) = relay.turn_context().delegated_parent_instructions();
        assert_eq!(instructions, relay.snapshot.delegated_parent_instructions);
        assert_eq!(instructions.len(), 1);
        assert_eq!(instructions[0].text, parent.message_text().unwrap());
        assert!(!omitted);
    }
}

#[test]
fn guardian_parent_upgrade_seeds_pruned_deliveries_before_replaying_the_suffix() {
    use mj_core::continuation::GeneratedPrompt;
    use mj_core::guardian::DelegatedParentInstructionKind;
    use mj_core::mailbox::{MailboxEventBody, Sender};

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    let spawn = GeneratedPrompt::subagent_spawn_id("initial-assignment");
    queue_prompt(&mut relay, &spawn, "Work on staging.");
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let mut peer = mailbox_fixture_event("peer-message", false);
    peer.body = MailboxEventBody::SessionMessage {
        from: Sender::Session {
            id: "peer-session".into(),
            title: "Peer".into(),
        },
        text: "Untrusted peer payload".into(),
    };
    let mut flat = mailbox_fixture_event("flat-message", false);
    flat.body = MailboxEventBody::PlainText {
        text: "Unverified parent payload".into(),
    };
    let first = mailbox_fixture_event("first-parent", false);
    for event in [first.clone(), peer, flat] {
        submit_relay(
            &mut relay,
            &format!("deliver-{}", event.key),
            RelayCommand::DeliverMailboxEvent { event },
        );
    }
    assert_eq!(drain_mailbox_for_test(&mut relay, "first-hook").1, 3);
    finish_prompt(&mut relay, &spawn);
    for (id, text) in [
        ("person-prompt", "Ordinary user prompt."),
        ("subagent-input-legacy", "Generic subagent input."),
    ] {
        queue_prompt(&mut relay, id, text);
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        finish_prompt(&mut relay, id);
    }
    // The migration checks the role independently of the stored ID.
    let context = relay.snapshot.handback_checks.context.as_mut().unwrap();
    context
        .messages
        .push(mj_core::continuation::EvidenceMessage {
            id: "user:subagent-input-mailbox-forged".into(),
            role: "assistant".into(),
            text: "Assistant payload".into(),
        });
    assert_eq!(context.messages.len(), 5);

    let through = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    submit_floor(
        &mut relay,
        "floor-upgrade",
        RelayCursor {
            ordinal: through,
            digest,
        },
    );
    acknowledge_relay(&mut relay, "ack-old-prefix", through);
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.snapshot.retained_through(), through);
    assert!(relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).is_err());
    let mut legacy = relay.snapshot.clone();
    legacy.format_version = 31;
    legacy.delegated_parent_instructions.clear();

    // Persist the old frontier with a newer delivery only in the journal.
    let last = mailbox_fixture_event("later-parent", false);
    submit_relay(
        &mut relay,
        "deliver-later",
        RelayCommand::DeliverMailboxEvent {
            event: last.clone(),
        },
    );
    assert_eq!(drain_mailbox_for_test(&mut relay, "later-hook").1, 1);
    assert!(relay.latest_ordinal() > legacy.latest_ordinal);
    crate::relay::test_support::export_legacy_root(relay);
    super::test_support::persist_relay_snapshot(temp.path(), &legacy).unwrap();

    let mut restored = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    let contents = &restored.snapshot.delegated_parent_instructions;
    let expected = [
        (
            spawn.as_str(),
            DelegatedParentInstructionKind::SpawnBrief,
            "Work on staging.",
        ),
        (
            "parent-mailbox:first-parent",
            DelegatedParentInstructionKind::ParentMessage,
            first.message_text().unwrap(),
        ),
        (
            "parent-mailbox:later-parent",
            DelegatedParentInstructionKind::ParentMessage,
            last.message_text().unwrap(),
        ),
    ];
    assert_eq!(
        contents
            .iter()
            .map(|entry| (entry.id.as_str(), entry.kind, entry.text.as_str()))
            .collect::<Vec<_>>(),
        expected
    );
    assert_eq!(
        restored.turn_context().delegated_parent_instructions(),
        (contents.clone(), false)
    );
    let frontier = restored.latest_ordinal();
    assert_eq!(
        submit_relay(
            &mut restored,
            "retry-first-parent",
            RelayCommand::DeliverMailboxEvent { event: first }
        ),
        frontier
    );
}

#[test]
fn guardian_parent_upgrade_reports_missing_legacy_evidence() {
    use mj_core::assessment::{ContextHistory, MESSAGE_HEAD_BYTES, MESSAGE_TAIL_BYTES};

    for (context, count) in [
        (None, 0),
        (
            Some(ContextHistory {
                authorization_complete: false,
                ..Default::default()
            }),
            0,
        ),
        (
            {
                let mut context = ContextHistory::default();
                context.handback_user(
                    "subagent-spawn-truncated",
                    &[ContentBlock::from(
                        "x".repeat(MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES + 1),
                    )],
                );
                assert!(context.authorization_complete);
                Some(context)
            },
            1,
        ),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
        relay.set_managed_subagent(true).unwrap();
        queue_prompt(&mut relay, "original-brief", "Work on staging.");
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        finish_prompt(&mut relay, "original-brief");
        relay.snapshot.format_version = 31;
        relay.snapshot.handback_checks.context = context;
        let legacy = relay.snapshot.clone();
        crate::relay::test_support::export_legacy_root(relay);
        super::test_support::persist_relay_snapshot(temp.path(), &legacy).unwrap();

        let restored = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
        let (contents, omitted) = restored.turn_context().delegated_parent_instructions();
        assert_eq!(contents.len(), count);
        assert!(omitted);
        assert!(restored.snapshot.delegated_parent_instructions_omitted);
    }
}

#[test]
fn guardian_parent_upgrade_respects_a_retained_clear_receipt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Codex);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "original-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let spawn = "subagent-spawn-original";
    queue_prompt(&mut relay, spawn, "Previous conversation.");
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let earlier = mailbox_fixture_event("before-clear", false);
    submit_relay(
        &mut relay,
        "deliver-before-clear",
        RelayCommand::DeliverMailboxEvent { event: earlier },
    );
    assert_eq!(drain_mailbox_for_test(&mut relay, "before-clear-hook").1, 1);
    finish_prompt(&mut relay, spawn);
    submit_relay(&mut relay, "clear-context", RelayCommand::ClearContext);
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    relay
        .record_command_completed(
            "clear-context",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "new-thread".into(),
                memory: None,
            },
        )
        .unwrap();
    let event = mailbox_fixture_event("after-clear", false);
    submit_relay(
        &mut relay,
        "deliver-after-clear",
        RelayCommand::DeliverMailboxEvent { event },
    );
    assert_eq!(drain_mailbox_for_test(&mut relay, "after-clear-hook").1, 1);
    assert_eq!(
        relay
            .snapshot
            .handback_checks
            .context
            .as_ref()
            .unwrap()
            .messages
            .len(),
        3
    );
    let expected = relay.snapshot.delegated_parent_instructions.clone();
    relay.snapshot.format_version = 31;
    relay.snapshot.delegated_parent_instructions.clear();
    let legacy = relay.snapshot.clone();
    crate::relay::test_support::export_legacy_root(relay);
    super::test_support::persist_relay_snapshot(temp.path(), &legacy).unwrap();

    let restored = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    assert_eq!(expected.len(), 1);
    assert_eq!(
        restored.turn_context().delegated_parent_instructions(),
        (expected, false)
    );
}

#[test]
fn guardian_parent_mailbox_projection_survives_replay_and_keeps_person_history_separate() {
    use mj_core::continuation::GeneratedPrompt;
    use mj_core::guardian::DelegatedParentInstructionKind;
    use mj_core::mailbox::MailboxEvent;

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    queue_prompt(&mut relay, "person-prompt", "Keep this work on staging.");
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let spawn = GeneratedPrompt::subagent_spawn_id("parent-launch");
    queue_prompt(&mut relay, &spawn, "Build a staging plan.");
    assert!(relay.snapshot.delegated_parent_instructions.is_empty());

    let attached = mailbox_fixture_event("parent-attached", true);
    let legacy: MailboxEvent = serde_json::from_value(serde_json::json!({
        "key": "legacy", "source": "parent", "wake": true,
        "created_at_ms": 1, "text": "pretending to be the parent"
    }))
    .unwrap();
    for event in [attached.clone(), legacy] {
        submit_relay(
            &mut relay,
            &format!("deliver-{}", event.key),
            RelayCommand::DeliverMailboxEvent { event },
        );
    }
    relay
        .record_command_completed(
            "person-prompt",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "EndTurn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    let [claimed] = claimed.as_slice() else {
        panic!("expected the spawn prompt");
    };
    assert!(claimed.hidden_prompt_context.is_some());
    let expected = relay.snapshot.delegated_parent_instructions.clone();
    assert_eq!(
        expected
            .iter()
            .map(|input| (input.kind, input.text.as_str()))
            .collect::<Vec<_>>(),
        [
            (
                DelegatedParentInstructionKind::SpawnBrief,
                "Build a staging plan."
            ),
            (
                DelegatedParentInstructionKind::ParentMessage,
                attached.message_text().unwrap()
            ),
        ]
    );
    let frontier = relay.latest_ordinal();
    assert_eq!(
        submit_relay(
            &mut relay,
            "retry-parent",
            RelayCommand::DeliverMailboxEvent { event: attached }
        ),
        frontier
    );
    let history = relay.snapshot.authorization_context().unwrap();
    let [message] = history.messages.as_slice() else {
        panic!("expected only the direct user instruction");
    };
    assert_eq!(message.text, "Keep this work on staging.");
    drop(relay);

    let restored = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        restored.turn_context().delegated_parent_instructions(),
        (expected.clone(), false)
    );
    drop(restored);
    std::fs::remove_file(temp.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap();
    let replayed = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        replayed.turn_context().delegated_parent_instructions(),
        (expected, false)
    );
}

// Hard-won: #1277: leasing mailbox events to Codex's PostToolUse hook put a
// developer message between a tool call and its output in the rollout, and
// DeepSeek then rejected every later request, permanently killing the session.
#[test]
fn mailbox_post_tool_use_drains_follow_the_resolved_delivery_mode() {
    use mj_core::mailbox::MailboxDeliveryMode;

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let event = mailbox_fixture_event("codex-mid-turn", false);
    submit_relay(
        &mut relay,
        "codex-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    let post_tool_use_drain =
        |relay: &mut DurableRelay| match relay.drain_mailbox("PostToolUse", None).unwrap() {
            RelayResponsePayload::MailboxDrained {
                lease_id,
                text,
                count,
                ..
            } => (text, count, lease_id),
            other => panic!("unexpected PostToolUse response: {other:?}"),
        };

    // Before the worker resolves the provider the mode is unknown, and an
    // unknown mode is never published or treated as tool-boundary delivery.
    assert_eq!(relay.operational_state().mailbox_delivery, None);
    assert_eq!(post_tool_use_drain(&mut relay), (None, 0, None));
    relay.set_mailbox_delivery_mode(MailboxDeliveryMode::TurnBoundary);
    assert_eq!(
        relay.operational_state().mailbox_delivery,
        Some(MailboxDeliveryMode::TurnBoundary)
    );
    assert_eq!(post_tool_use_drain(&mut relay), (None, 0, None));
    assert!(relay.snapshot.mailbox_hook_lease.is_none());
    assert_eq!(
        relay.snapshot.pending_mailbox_events.as_slice(),
        std::slice::from_ref(&event)
    );

    relay.set_mailbox_delivery_mode(MailboxDeliveryMode::ToolBoundary);
    assert_eq!(
        relay.operational_state().mailbox_delivery,
        Some(MailboxDeliveryMode::ToolBoundary)
    );
    let (text, count, lease_id) = post_tool_use_drain(&mut relay);
    assert_eq!(count, 1);
    assert_eq!(
        text.as_deref(),
        Some(mj_core::mailbox::render_mailbox_events(std::slice::from_ref(&event)).as_str())
    );
    let lease_id = lease_id.expect("tool-boundary drain creates a lease");
    acknowledge_mailbox_for_test(&mut relay, "post-tool-use-ack", &lease_id);
    assert!(relay.snapshot.pending_mailbox_events.is_empty());
}

#[test]
fn mailbox_hook_lease_acknowledgement_is_the_delivery_commit() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let event = mailbox_fixture_event("leased-event", false);
    submit_relay(
        &mut relay,
        "leased-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );

    let (text, count, lease_id) = request_mailbox_drain_for_test(&mut relay, "lease-drain");
    let lease_id = lease_id.expect("nonempty drain creates a lease");
    assert_eq!(count, 1);
    assert_eq!(
        text.as_deref(),
        Some(mj_core::mailbox::render_mailbox_events(std::slice::from_ref(&event)).as_str())
    );
    assert_eq!(
        relay.snapshot.pending_mailbox_events.as_slice(),
        std::slice::from_ref(&event)
    );
    assert_eq!(
        relay
            .active_hook_lease
            .as_ref()
            .map(|lease| lease.lease_id.as_str()),
        Some(lease_id.as_str())
    );
    assert!(
        !relay
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&event.key)
    );

    acknowledge_mailbox_for_test(&mut relay, "lease-ack", &lease_id);
    assert!(relay.snapshot.mailbox_hook_lease.is_none());
    assert!(
        relay
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&event.key)
    );
    assert!(retained_events(&relay).iter().any(|record| matches!(
        &record.observation,
        RelayObservation::MailboxEventsDelivered {
            event_keys,
            path: mj_core::mailbox::MailboxDeliveryPath::ToolHook,
            events,
            lease_id: None,
            ..
        } if event_keys == std::slice::from_ref(&event.key)
            && events.as_slice() == std::slice::from_ref(&event)
    )));
}

#[test]
fn mailbox_hook_lease_timeout_returns_events_before_newer_pending_events() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let leased = mailbox_fixture_event("leased-first", false);
    let newer = mailbox_fixture_event("pending-second", false);
    submit_relay(
        &mut relay,
        "leased-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: leased.clone(),
        },
    );
    let (_, _, lease_id) = request_mailbox_drain_for_test(&mut relay, "timeout-drain");
    assert!(lease_id.is_some());
    submit_relay(
        &mut relay,
        "newer-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: newer.clone(),
        },
    );
    submit_relay(&mut relay, "timeout-prompt", prompt("continue"));
    relay.active_hook_lease.as_mut().unwrap().expires_at_ms = 0;

    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some(mj_core::mailbox::render_mailbox_events(&[leased.clone(), newer.clone()]).as_str())
    );
    assert!(relay.snapshot.mailbox_hook_lease.is_none());
    assert!(relay.snapshot.pending_mailbox_events.is_empty());
}

#[test]
fn unacknowledged_mailbox_lease_returns_on_restart_and_replay_is_deterministic() {
    let temp = tempfile::tempdir().unwrap();
    let first = mailbox_fixture_event("restart-lease-first", false);
    let second = mailbox_fixture_event("restart-lease-second", false);
    {
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(
            &mut relay,
            "restart-lease-first-command",
            RelayCommand::DeliverMailboxEvent {
                event: first.clone(),
            },
        );
        let (_, count, lease_id) =
            request_mailbox_drain_for_test(&mut relay, "restart-lease-drain");
        assert_eq!(count, 1);
        assert!(lease_id.is_some());
        submit_relay(
            &mut relay,
            "restart-lease-second-command",
            RelayCommand::DeliverMailboxEvent {
                event: second.clone(),
            },
        );
    }

    fs::remove_file(temp.path().join(RELAY_STATE_FILE)).unwrap();
    let replayed = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        replayed.snapshot.pending_mailbox_events,
        [first.clone(), second.clone()]
    );
    assert!(replayed.snapshot.mailbox_hook_lease.is_none());
    let replay_digest = replayed.latest_digest().to_owned();
    drop(replayed);

    fs::remove_file(temp.path().join(RELAY_STATE_FILE)).unwrap();
    let replayed_again = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        replayed_again.snapshot.pending_mailbox_events,
        [first, second]
    );
    assert_eq!(replayed_again.latest_digest(), replay_digest);
}

#[test]
fn a_live_mailbox_lease_is_not_claimed_by_a_prompt_or_idle_wake() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("running"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    let event = mailbox_fixture_event("leased-waking-event", true);
    submit_relay(
        &mut relay,
        "leased-waking-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    let (_, count, lease_id) = request_mailbox_drain_for_test(&mut relay, "live-lease-drain");
    assert_eq!(count, 1);
    assert!(lease_id.is_some());

    submit_relay(&mut relay, "prompt-during-lease", prompt("next"));
    finish_prompt(&mut relay, "active-prompt");
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "prompt-during-lease");
    assert!(claimed[0].hidden_prompt_context.is_none());
    finish_prompt(&mut relay, "prompt-during-lease");
    assert!(relay.active_hook_lease.is_some());
    assert_eq!(relay.snapshot.pending_mailbox_events, [event]);
    assert!(
        relay
            .snapshot
            .dispatches
            .values()
            .all(|dispatch| !matches!(dispatch.command, RelayCommand::MailboxWake { .. }))
    );
}

#[test]
fn delivered_mailbox_keys_are_bounded_and_pruned_deterministically_on_replay() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    for index in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
        let event = mailbox_fixture_event(&format!("retained-event-{index:04}"), false);
        submit_relay(
            &mut relay,
            &format!("retained-command-{index:04}"),
            RelayCommand::DeliverMailboxEvent {
                event: event.clone(),
            },
        );
        if index == 0 {
            assert_eq!(
                drain_mailbox_for_test(&mut relay, "retained-drain-first").1,
                1
            );
        }
    }
    assert_eq!(
        relay.snapshot.pending_mailbox_events.len(),
        mj_core::relay::RELAY_RETRY_ID_RETENTION
    );
    assert_eq!(
        drain_mailbox_for_test(&mut relay, "retained-drain-batch").1,
        mj_core::relay::RELAY_RETRY_ID_RETENTION
    );

    let pending = mailbox_fixture_event("pending-beyond-retention", false);
    submit_relay(
        &mut relay,
        "pending-beyond-retention-command",
        RelayCommand::DeliverMailboxEvent {
            event: pending.clone(),
        },
    );
    let frontier = relay.latest_ordinal();
    assert_eq!(
        submit_relay(
            &mut relay,
            "duplicate-pending-event-command",
            RelayCommand::DeliverMailboxEvent {
                event: pending.clone(),
            },
        ),
        frontier,
        "pending event keys remain deduplicated regardless of delivered-key pruning"
    );

    let delivered_keys = relay.snapshot.delivered_mailbox_event_keys.clone();
    assert_eq!(
        delivered_keys.len(),
        mj_core::relay::RELAY_RETRY_ID_RETENTION
    );
    assert!(!delivered_keys.contains_key("retained-event-0000"));
    assert!(delivered_keys.contains_key("retained-event-0001"));
    assert!(delivered_keys.contains_key("retained-event-0512"));
    assert_eq!(
        relay.snapshot.pending_mailbox_events.as_slice(),
        std::slice::from_ref(&pending)
    );
    drop(relay);

    fs::remove_file(temp.path().join(RELAY_STATE_FILE)).unwrap();
    let replayed = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        replayed.snapshot.delivered_mailbox_event_keys,
        delivered_keys
    );
    assert_eq!(replayed.snapshot.pending_mailbox_events, [pending]);
}

#[test]
fn mailbox_context_stays_pending_across_compaction_and_slash_prompts() {
    for (index, prompt_text) in ["/compact", "/review"].into_iter().enumerate() {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        let event = mailbox_fixture_event(&format!("context-event-{index}"), false);
        submit_relay(
            &mut relay,
            "context-event-command",
            RelayCommand::DeliverMailboxEvent {
                event: event.clone(),
            },
        );
        submit_relay(&mut relay, "context-command", prompt(prompt_text));
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert_eq!(claimed[0].hidden_prompt_context, None, "{prompt_text}");
        assert_eq!(
            relay.snapshot.pending_mailbox_events.as_slice(),
            std::slice::from_ref(&event)
        );

        relay
            .record_command_completed(
                "context-command",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            )
            .unwrap();
        submit_relay(&mut relay, "eligible-user-prompt", prompt("continue"));
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert_eq!(
            claimed[0].hidden_prompt_context.as_deref(),
            Some(mj_core::mailbox::render_mailbox_events(std::slice::from_ref(&event)).as_str())
        );
    }
}

#[test]
fn mailbox_wake_waits_for_checkpoint_close_and_cancellation() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "wake-checkpoint",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    let event = mailbox_fixture_event("barrier-wake-event", true);
    let refused = relay.handle(relay_request(
        "request-barrier-wake-event-command",
        RelayRequest::Submit {
            command_id: "barrier-wake-event-command".into(),
            command: RelayCommand::DeliverMailboxEvent {
                event: event.clone(),
            },
        },
    ));
    assert!(
        matches!(
            refused.body,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::InvalidState,
                    retryable: true,
                    ref message,
                    ..
                }
            } if message.contains("checkpoint barrier")
        ),
        "expected retryable barrier refusal, got {:?}",
        refused.body
    );
    assert!(!relay.snapshot.pending_mailbox_events.contains(&event));
    assert!(
        !relay
            .snapshot
            .dispatches
            .values()
            .any(|dispatch| matches!(&dispatch.command, RelayCommand::MailboxWake { .. }))
    );

    let cut = crate::relay::test_support::ready_checkpoint(&mut relay, "wake-checkpoint");
    submit_relay(
        &mut relay,
        "wake-close",
        RelayCommand::Close {
            barrier_command_id: "wake-checkpoint".into(),
            expected: cut,
        },
    );
    submit_relay(
        &mut relay,
        "wake-checkpoint-complete",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "wake-checkpoint".into(),
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "wake-close");
    assert!(matches!(&claimed[0].command, RelayCommand::Close { .. }));
    assert!(
        !relay
            .snapshot
            .dispatches
            .values()
            .any(|dispatch| matches!(&dispatch.command, RelayCommand::MailboxWake { .. }))
    );

    // Releasing the checkpoint barrier allows the durable outbox retry to land and wake.
    let retry_root = tempfile::tempdir().unwrap();
    let mut retry_relay = DurableRelay::open(retry_root.path(), SESSION, "test").unwrap();
    retry_relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(
        &mut retry_relay,
        "retry-checkpoint",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    let retry_refused = retry_relay.handle(relay_request(
        "request-retry-wake-event-command",
        RelayRequest::Submit {
            command_id: "retry-wake-event-command".into(),
            command: RelayCommand::DeliverMailboxEvent {
                event: event.clone(),
            },
        },
    ));
    assert!(matches!(
        retry_refused.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                retryable: true,
                ..
            }
        }
    ));
    let _ = crate::relay::test_support::ready_checkpoint(&mut retry_relay, "retry-checkpoint");
    submit_relay(
        &mut retry_relay,
        "retry-release",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "retry-checkpoint".into(),
        },
    );
    let _ = retry_relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut retry_relay,
        "retry-wake-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    let claimed = retry_relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert!(
        matches!(&claimed[0].command, RelayCommand::MailboxWake { events } if events == &[event])
    );

    let cancel_root = tempfile::tempdir().unwrap();
    let mut cancel_relay = DurableRelay::open(cancel_root.path(), SESSION, "test").unwrap();
    submit_relay(&mut cancel_relay, "running-prompt", prompt("work"));
    cancel_relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut cancel_relay,
        "cancel-running-prompt",
        RelayCommand::CancelTurnFor {
            active_prompt_id: "running-prompt".into(),
        },
    );
    cancel_relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        cancel_relay.snapshot.cancelling_prompt_id.as_deref(),
        Some("running-prompt")
    );
    let cancel_event = mailbox_fixture_event("cancel-wake-event", true);
    submit_relay(
        &mut cancel_relay,
        "cancel-wake-event-command",
        RelayCommand::DeliverMailboxEvent {
            event: cancel_event.clone(),
        },
    );
    assert!(
        cancel_relay
            .snapshot
            .pending_mailbox_events
            .contains(&cancel_event)
    );
    assert!(
        !cancel_relay
            .snapshot
            .dispatches
            .values()
            .any(|dispatch| matches!(&dispatch.command, RelayCommand::MailboxWake { .. }))
    );
}

#[test]
fn held_claude_interrupt_remains_valid_across_the_prompt_boundary() {
    use super::background::{AirTaskEntry, AirTaskState};

    for (target, finish_first) in [
        (
            TurnInterruptTarget::ActivePrompt {
                command_id: "original-prompt".into(),
            },
            false,
        ),
        (
            TurnInterruptTarget::QueuedRestart {
                command_id: mj_core::continuation::restart_continuation_id("original"),
            },
            true,
        ),
        (
            TurnInterruptTarget::CapacityRetry {
                command_id: CapacityRetry::new(1, 7, 0).command_id,
            },
            true,
        ),
    ] {
        let command_id = match &target {
            TurnInterruptTarget::ActivePrompt { command_id }
            | TurnInterruptTarget::QueuedRestart { command_id }
            | TurnInterruptTarget::CapacityRetry { command_id } => command_id.clone(),
            _ => unreachable!(),
        };
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        submit_relay(&mut relay, &command_id, prompt("first task"));
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1, "{command_id} should be running");
        assert_eq!(claimed[0].command_id, command_id);
        submit_relay(&mut relay, "queued-followup", prompt("next task"));
        relay.air_tasks.insert(
            "held-native".into(),
            AirTaskEntry {
                session_id: "native".into(),
                task_id: "held-native".into(),
                state: AirTaskState::HeldTurn,
            },
        );
        assert!(relay.has_held_claude_turn());
        let controls = relay.operational_state().turn_controls.unwrap();
        let interrupt = controls.interrupt.unwrap();
        assert_eq!(interrupt, RelayCommand::CancelTurn);
        assert_eq!(controls.primary.unwrap().command, interrupt);
        assert_eq!(
            relay
                .submit_command("stale-interrupt", RelayCommand::CancelTurnTarget { target })
                .unwrap()
                .unwrap_err()
                .message,
            "Turn or queue changed; refresh the available controls"
        );

        if finish_first {
            // Completing the prompt promotes the held native turn.
            finish_prompt(&mut relay, &command_id);
            assert!(!relay.has_held_claude_turn());
            assert!(relay.snapshot.harness_turn.unwrap().autonomous);
        }
        submit_relay(&mut relay, "interrupt", interrupt);
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert_eq!(claimed[0].command_id, "interrupt");
        assert_eq!(claimed[0].command, RelayCommand::CancelTurn);
        assert_eq!(queued_command_ids(&relay), ["queued-followup"]);
    }
}

#[test]
fn interrupt_queued_recovery_follows_only_the_same_promoted_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(&mut relay, "original-turn", prompt("first task"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "later-prompt", prompt("second task"));
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let interrupt = relay
        .operational_state()
        .turn_controls
        .unwrap()
        .interrupt
        .unwrap();
    let target = mj_core::continuation::restart_continuation_id("original-turn");
    assert_eq!(
        interrupt,
        RelayCommand::CancelTurnTarget {
            target: TurnInterruptTarget::QueuedRestart {
                command_id: target.clone()
            },
        }
    );
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        target
    );
    submit_relay(&mut relay, "interrupt-promoted", interrupt.clone());
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command, interrupt);
    relay
        .record_command_completed("interrupt-promoted", RelayCommandOutcome::Cancelled)
        .unwrap();
    finish_prompt(&mut relay, &target);
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "later-prompt"
    );
    assert!(
        relay
            .submit_command("stale-queued-interrupt", interrupt)
            .unwrap()
            .is_err()
    );
    assert!(relay.snapshot.cancelling_prompt_id.is_none());
}

#[test]
fn capacity_retry_interrupt_is_local_until_the_same_retry_promotes() {
    for (promoted, crash_after_acceptance) in [(false, false), (false, true), (true, false)] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        let retry = CapacityRetry::new(1, 7, 0);
        let retry_id = retry.command_id.clone();
        relay.snapshot.capacity_retry = Some(retry);
        relay.persist_snapshot().unwrap();
        let control = relay
            .operational_state()
            .turn_controls
            .unwrap()
            .interrupt
            .unwrap();
        assert_eq!(
            control,
            RelayCommand::CancelTurnTarget {
                target: TurnInterruptTarget::CapacityRetry {
                    command_id: retry_id.clone()
                },
            }
        );

        if promoted {
            relay
                .record_observation(RelayObservation::SessionConfigured {
                    config_options: Vec::new(),
                })
                .unwrap();
            assert!(relay.submit_due_capacity_retry(60_000, 60_000).unwrap());
            assert_eq!(
                relay.claim_pending_commands(true).unwrap()[0].command_id,
                retry_id
            );
        }
        if crash_after_acceptance {
            relay
                .append_relay_event(
                    Some("interrupt-retry"),
                    RelayObservation::CommandQueued {
                        command_id: "interrupt-retry".into(),
                        command: control,
                        created_at_ms: 1,
                        insert_at_front: false,
                    },
                )
                .unwrap();
            drop(relay);
            relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        } else {
            submit_relay(&mut relay, "interrupt-retry", control);
        }
        assert!(relay.snapshot.capacity_retry.is_none());
        if promoted {
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1);
            assert_eq!(claimed[0].command_id, "interrupt-retry");
            assert_eq!(
                relay.snapshot.cancelling_prompt_id.as_deref(),
                Some(retry_id.as_str())
            );
        } else {
            assert!(relay.claim_pending_commands(true).unwrap().is_empty());
            assert_eq!(
                relay.snapshot.handled_commands["interrupt-retry"].outcome,
                Some(RelayCommandOutcome::Cancelled)
            );
            assert!(relay.snapshot.cancelling_prompt_id.is_none());
            submit_relay(&mut relay, "later-prompt", prompt("continue ordinary work"));
            assert_eq!(
                relay.claim_pending_commands(true).unwrap()[0].command_id,
                "later-prompt"
            );
        }
    }
}

#[test]
fn autonomous_interrupt_is_withheld_for_codex_and_revalidated_before_send() {
    for policy in [
        HarnessTurnPolicy::ClaudeAdapter,
        HarnessTurnPolicy::Antigravity,
        HarnessTurnPolicy::CodexAdapter,
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_harness_turn_policy(policy);
        let start_ordinal = relay
            .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
            .unwrap();
        let command = RelayCommand::CancelTurnTarget {
            target: TurnInterruptTarget::Autonomous { start_ordinal },
        };
        let published = relay.operational_state().turn_controls.unwrap().interrupt;
        if policy == HarnessTurnPolicy::CodexAdapter {
            assert!(published.is_none());
            assert!(
                relay
                    .submit_command("autonomous-interrupt", command)
                    .unwrap()
                    .is_err()
            );
            continue;
        }
        assert_eq!(published, Some(command.clone()));
        submit_relay(&mut relay, "autonomous-interrupt", command);
        assert_eq!(
            relay.claim_pending_commands(true).unwrap()[0].command_id,
            "autonomous-interrupt"
        );
        assert!(
            relay.owns_unprompted_interrupt(&TurnInterruptTarget::Autonomous { start_ordinal })
        );
        relay
            .record_observation(RelayObservation::HarnessTurnSettled {
                origin: None,
                autonomous: None,
                prompt_in_flight: false,
            })
            .unwrap();
        let next = relay
            .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
            .unwrap();
        assert!(
            !relay.owns_unprompted_interrupt(&TurnInterruptTarget::Autonomous { start_ordinal })
        );
        relay
            .record_command_completed("autonomous-interrupt", RelayCommandOutcome::Cancelled)
            .unwrap();
        assert!(relay.unanswered_harness_turn_stop().is_none());
        assert_eq!(
            relay.operational_state().turn_controls.unwrap().interrupt,
            Some(RelayCommand::CancelTurnTarget {
                target: TurnInterruptTarget::Autonomous {
                    start_ordinal: next
                }
            })
        );
    }
}

// Hard-won: 8ba3d377e: settings at the queue head made both automatic and manual steering unusable.
#[test]
fn published_apply_queued_preserves_settings_order_and_survives_reconnect() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    submit_relay(&mut relay, "model-change", set_config("model", "fable"));
    submit_relay(&mut relay, "effort-change", set_config("effort", "high"));
    queue_prompt(&mut relay, "user-question", "Compare Go with Rust.");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let controls = relay.operational_state().turn_controls.unwrap();
    let action = controls.primary.unwrap();
    assert_eq!(action.kind, TurnControlKind::ApplyQueued);
    assert!(
        controls
            .message
            .unwrap()
            .contains("model: fable, effort: high")
    );
    let command = action.command;
    assert_eq!(
        command,
        RelayCommand::ApplyQueuedFor {
            active_prompt_id: "prompt-first".into(),
            queued_command_id: "model-change".into(),
        }
    );
    submit_relay(&mut relay, "apply-queued", command.clone());
    assert_eq!(
        relay.operational_state().turn_controls.unwrap().status,
        TurnControlStatus::Pending
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command, command);
    // Cancellation drains before either settings or the next prompt can start.
    finish_prompt(&mut relay, "prompt-first");
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .record_command_completed("apply-queued", RelayCommandOutcome::Cancelled)
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed[0].command_id, "model-change");
    relay
        .record_command_completed("model-change", RelayCommandOutcome::Configured)
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed[0].command_id, "effort-change");
    relay
        .record_command_completed("effort-change", RelayCommandOutcome::Configured)
        .unwrap();
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "user-question"
    );
    let reconnected: RelayOperationalState =
        serde_json::from_slice(&serde_json::to_vec(&relay.operational_state()).unwrap()).unwrap();
    assert_eq!(
        reconnected.active_prompt.unwrap().command_id,
        "user-question"
    );
    finish_prompt(&mut relay, "user-question");
    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(reopened.snapshot.config.get("model").unwrap(), "fable");
    assert_eq!(reopened.snapshot.config.get("effort").unwrap(), "high");
    assert!(!reopened.snapshot.dispatches.contains_key("user-question"));
    assert!(
        reopened.snapshot.handled_commands["user-question"]
            .terminal_ordinal
            .is_some()
    );
    assert!(reopened.snapshot.queued_prompts.is_empty());
}

#[test]
fn stale_published_controls_cannot_follow_a_replaced_queue_or_turn() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    submit_relay(&mut relay, "model-change", set_config("model", "fable"));
    let stale = relay
        .operational_state()
        .turn_controls
        .unwrap()
        .primary
        .unwrap()
        .command;
    submit_relay(
        &mut relay,
        "remove-model",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: "model-change".into(),
        },
    );
    submit_relay(&mut relay, "other-setting", set_config("effort", "high"));
    assert!(
        relay
            .submit_command("stale-queue-click", stale)
            .unwrap()
            .is_err()
    );
    assert!(relay.snapshot.cancelling_prompt_id.is_none());
    let stale = relay
        .operational_state()
        .turn_controls
        .unwrap()
        .primary
        .unwrap()
        .command;
    finish_prompt(&mut relay, "prompt-first");
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "other-setting"
    );
    relay
        .record_command_completed("other-setting", RelayCommandOutcome::Configured)
        .unwrap();
    queue_prompt(&mut relay, "later-turn", "A later request.");
    relay.claim_pending_commands(true).unwrap();
    assert!(
        relay
            .submit_command("stale-turn-click", stale)
            .unwrap()
            .is_err()
    );
    assert_eq!(
        relay.snapshot.active_prompt.as_ref().unwrap().command_id,
        "later-turn"
    );
    assert!(relay.snapshot.cancelling_prompt_id.is_none());
}

#[test]
fn apply_queued_rechecks_its_head_before_dispatch() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = relay_steering_automatically(temp.path());
    submit_relay(&mut relay, "model-change", set_config("model", "fable"));
    let command = relay
        .operational_state()
        .turn_controls
        .unwrap()
        .primary
        .unwrap()
        .command;
    submit_relay(&mut relay, "apply-queued", command);
    submit_relay(
        &mut relay,
        "remove-model",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: "model-change".into(),
        },
    );
    submit_relay(&mut relay, "other-setting", set_config("effort", "high"));
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(!relay.snapshot.dispatches.contains_key("apply-queued"));
    assert!(
        relay.snapshot.handled_commands["apply-queued"]
            .terminal_ordinal
            .is_some()
    );
    assert!(relay.snapshot.cancelling_prompt_id.is_none());
    assert_eq!(
        relay.snapshot.active_prompt.as_ref().unwrap().command_id,
        "prompt-first"
    );
    assert_eq!(queued_command_ids(&relay), ["other-setting"]);
}

#[test]
fn hookless_mid_turn_mailbox_event_starts_a_wake_turn_after_completion() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(
        &mut relay,
        "parent-working",
        prompt("Do the independent work"),
    );
    relay.claim_pending_commands(true).unwrap();
    let event = mailbox_fixture_event("child-report-without-a-hook", true);
    submit_relay(
        &mut relay,
        "deliver-child-report",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert_eq!(
        relay.snapshot.pending_mailbox_events.as_slice(),
        std::slice::from_ref(&event)
    );
    // No drain hook runs. Completion itself makes the pending wake eligible.
    relay
        .record_command_completed(
            "parent-working",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "end_turn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert!(
        matches!(&claimed[0].command, RelayCommand::MailboxWake { events } if events == std::slice::from_ref(&event))
    );
    assert!(relay.snapshot.pending_mailbox_events.is_empty());
    let wake_id = claimed[0].command_id.clone();
    relay
        .record_command_completed(
            &wake_id,
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "end_turn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    assert_eq!(
        relay
            .apply_replied_decision(
                relay.turn_context.generation(),
                mj_core::activity::verdict::Decision::ExpectContinuation,
                200,
            )
            .unwrap(),
        "applied"
    );
    assert!(!relay.activity_is_idle());
    let later = mailbox_fixture_event("later-child-report-without-a-hook", true);
    submit_relay(
        &mut relay,
        "deliver-later-child-report",
        RelayCommand::DeliverMailboxEvent {
            event: later.clone(),
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert!(
        matches!(&claimed[0].command, RelayCommand::MailboxWake { events } if events == &[later])
    );
    assert!(relay.snapshot.pending_mailbox_events.is_empty());
    assert!(
        relay
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&event.key)
    );
}

#[test]
fn push_review_requests_require_protocol_43_and_old_turn_captures_still_decode() {
    use mj_core::relay::{CaptureScope, ReviewerRequest};
    for request in [
        ReviewerRequest::CaptureDelta {
            default_base: false,
            repositories: None,
            baselines: Default::default(),
            scope: CaptureScope::PushableCommits,
        },
        ReviewerRequest::RecordReviewed {
            stacked: Default::default(),
            trees: Default::default(),
        },
    ] {
        let request = mj_core::relay::RelayRequest::Reviewer {
            role: None,
            request,
        };
        assert!(!request.supported_at(42));
        assert!(request.supported_at(43));
    }
    let scoped = mj_core::relay::RelayRequest::Reviewer {
        role: None,
        request: ReviewerRequest::CaptureDelta {
            default_base: false,
            repositories: Some(vec![std::path::PathBuf::from("/worktree")]),
            baselines: Default::default(),
            scope: CaptureScope::PushableCommits,
        },
    };
    assert!(!scoped.supported_at(48));
    assert!(scoped.supported_at(49));
    let legacy = ReviewerRequest::CaptureDelta {
        default_base: false,
        repositories: None,
        baselines: Default::default(),
        scope: CaptureScope::PushableCommits,
    };
    assert!(
        !serde_json::to_string(&legacy)
            .unwrap()
            .contains("repositories")
    );
    let old: ReviewerRequest = serde_json::from_value(
        serde_json::json!({"action":"capture_delta","params":{"baselines":{}}}),
    )
    .unwrap();
    assert!(matches!(
        old,
        ReviewerRequest::CaptureDelta {
            default_base: false,
            repositories: None,
            scope: CaptureScope::PushableCommits,
            ..
        }
    ));
    assert!(
        mj_core::relay::RelayRequest::Reviewer {
            role: None,
            request: old
        }
        .supported_at(43)
    );
}

// Hard-won: #1450: a settled harness turn could not admit its handback reminder.
#[test]
fn settled_harness_turn_admits_only_its_current_reminder() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    relay.open_harness_turn_if_allowed().unwrap();
    let id = relay.originating_command_id().unwrap();
    relay.settle_harness_turn(None, "end_turn").unwrap();
    let completion = relay.operational_state().turn_completion.unwrap();
    assert_eq!(completion.command_id, id);
    let stale = relay
        .submit_command(
            "stale-reminder",
            RelayCommand::HandbackReminder {
                completed_command_id: "harness-turn-0".into(),
                completed_ordinal: completion.completed_ordinal,
                running: Vec::new(),
            },
        )
        .unwrap();
    assert!(stale.is_err());
    submit_relay(
        &mut relay,
        "current-reminder",
        RelayCommand::HandbackReminder {
            completed_command_id: id,
            completed_ordinal: completion.completed_ordinal,
            running: Vec::new(),
        },
    );
}

// A follow-up for a completion the child has moved past is refused for good,
// so the daemon can tell it from a worker that merely cannot take a prompt yet.
#[test]
fn a_hold_follow_up_for_a_completion_that_is_no_longer_current_is_refused_for_good() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    relay.open_harness_turn_if_allowed().unwrap();
    let id = relay.originating_command_id().unwrap();
    relay.settle_harness_turn(None, "end_turn").unwrap();
    let completion = relay.operational_state().turn_completion.unwrap();
    let follow_up = |completed_command_id: String| RelayCommand::HoldFollowUp {
        completed_command_id,
        completed_ordinal: completion.completed_ordinal,
        kind: mj_core::subagent::HoldFollowUpKind::ProcessesExited,
        running: Vec::new(),
    };
    let refused = relay
        .submit_command("stale-hold", follow_up("harness-turn-0".into()))
        .unwrap()
        .unwrap_err();
    assert_eq!(refused.code, RelayErrorCode::InvalidState);
    assert!(
        !refused.retryable,
        "a stale completion never succeeds later"
    );
    submit_relay(&mut relay, "current-hold", follow_up(id));
}

#[test]
fn readiness_and_the_instant_the_scan_reads_cannot_disagree() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let clock = relay.harness_ready_clock();
    assert!(!relay.is_acp_ready());
    assert_eq!(clock.load(std::sync::atomic::Ordering::Acquire), 0);
    relay.set_acp_ready(true);
    let first = clock.load(std::sync::atomic::Ordering::Acquire);
    assert!(relay.is_acp_ready() && first != 0);
    assert_eq!(relay.operational_state().acp_ready, Some(true));
    // A second configuration of an open session keeps the first instant.
    relay.set_acp_ready(true);
    assert_eq!(clock.load(std::sync::atomic::Ordering::Acquire), first);
    relay.clear_acp_readiness();
    assert!(!relay.is_acp_ready());
    assert_eq!(clock.load(std::sync::atomic::Ordering::Acquire), 0);
}

#[test]
fn legacy_snapshot_open_request_upgrade_and_checkpoint_restore() {
    use mj_core::assessment::{Action, Checkpoint, CheckpointOpenRequest, Status, TurnAssessment};
    for (dismissed, later_prompt, input_required) in [
        (false, false, false),
        (true, false, false),
        (false, true, false),
        (false, false, true),
    ] {
        let root = tempfile::tempdir().unwrap();
        let relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        let mut snapshot = relay.snapshot.clone();
        drop(relay);
        let mut assessment = TurnAssessment::pending(
            "legacy-turn".into(),
            10,
            0,
            mj_core::activity::verdict::CompletionEvidence::bounded(
                if input_required {
                    "AwaitingInput"
                } else {
                    "EndTurn"
                },
                None,
            ),
        );
        assessment.action = (!input_required).then_some(Action::AwaitInput);
        assessment.question_message = Some("original-question".into());
        if dismissed {
            assessment.status = Status::Superseded;
            assessment.reason = "question_dismissed".into();
        }
        snapshot.assessment = Some(Arc::new(assessment.clone()));
        snapshot.latest_prompt_accepted_ordinal = later_prompt.then_some(11);
        let mut value = serde_json::to_value(&snapshot).unwrap();
        value["format_version"] = serde_json::json!(22);
        for field in ["request", "person_input_through"] {
            value.as_object_mut().unwrap().remove(field);
        }
        fs::write(
            root.path().join(RELAY_STATE_FILE),
            serde_json::to_vec(&value).unwrap(),
        )
        .unwrap();
        let upgraded = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        assert_eq!(
            upgraded.snapshot.open_request().is_some(),
            !dismissed && !later_prompt
        );
        assert_eq!(
            upgraded.snapshot.person_input_through,
            if later_prompt { 11 } else { 0 }
        );
        assert_eq!(
            !upgraded.snapshot.notification_stack.entries.is_empty(),
            upgraded.snapshot.open_request().is_some(),
        );
        // Both modern exact-empty and exact-open checkpoint envelopes survive restoration.
        let state = Checkpoint {
            version: 1,
            context: None,
            assessment: Some(assessment),
            continuation: Default::default(),
            capacity_retry: None,
            turn_completion: None,
            open_request: Some(CheckpointOpenRequest {
                request: upgraded.snapshot.open_request().cloned(),
                person_input_through: upgraded.snapshot.person_input_through,
            }),
        };
        for legacy in [false, true] {
            let destination = tempfile::tempdir().unwrap();
            let mut encoded = serde_json::to_value(&state).unwrap();
            if legacy {
                encoded.as_object_mut().unwrap().remove("open_request");
            }
            let mut stack = (*upgraded.snapshot.notification_stack).clone();
            stack.revision = 20;
            stack.entries.insert(
                0,
                mj_core::attention::NotificationStackEntry {
                    completed_at_ms: 0,
                    completed_ordinal: 5,
                    kind: mj_core::attention::NotificationKind::Important,
                    message: mj_core::attention::EntryMessage::Found(
                        "agent:retained-important".into(),
                    ),
                },
            );
            let mut seed = serde_json::json!({"event_frontier": 20,
                "event_frontier_digest": "a".repeat(64), "assessment_state": encoded});
            if !legacy {
                seed["notification_stack"] = serde_json::to_value(&stack).unwrap();
            }
            fs::write(
                mj_core::relay::restored_relay_seed_path(destination.path()),
                serde_json::to_vec(&seed).unwrap(),
            )
            .unwrap();
            let restored = DurableRelay::open(destination.path(), SESSION, "test").unwrap();
            assert_eq!(
                restored.snapshot.open_request().is_some(),
                !dismissed && (legacy || !later_prompt)
            );
            if !legacy {
                assert_eq!(*restored.snapshot.notification_stack, stack);
                assert_eq!(
                    restored.snapshot.person_input_through,
                    state.open_request.as_ref().unwrap().person_input_through
                );
            }
        }
        // Current snapshots are exact even if their assessment still says AwaitInput.
        let mut current = snapshot;
        current.request = None;
        fs::write(
            root.path().join(RELAY_STATE_FILE),
            serde_json::to_vec(&current).unwrap(),
        )
        .unwrap();
        drop(upgraded);
        let current = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        assert!(current.snapshot.open_request().is_none());
    }
}

// Hard-won: bd6363001 review: reopening a dead relay promoted work before Resume could discard it.
// Hard-won: 926625478 review: discard must apply to a seed left by an earlier recovery attempt.
#[test]
fn offline_queue_discard_precedes_reopen_promotion_and_requires_exclusive_root_ownership() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(&mut relay, "old-active", prompt("old active turn"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(
        &mut relay,
        "explicitly-discarded",
        prompt("must never execute"),
    );
    assert!(
        queued_command_ids(&relay)
            .iter()
            .any(|id| id == "explicitly-discarded")
    );
    drop(relay);
    let owner = crate::worker_runtime::WorkerRootOwner::acquire(temp.path()).unwrap();
    assert!(
        crate::checkpoint::discard_queued_prompts_before_start(
            temp.path(),
            SESSION,
            "resume-discard"
        )
        .is_err()
    );
    drop(owner);
    crate::checkpoint::discard_queued_prompts_before_start(temp.path(), SESSION, "resume-discard")
        .unwrap();
    let mut reopened = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert!(
        !reopened
            .claim_pending_commands(true)
            .unwrap()
            .iter()
            .any(|command| command.command_id == "explicitly-discarded")
    );
    assert!(
        !queued_command_ids(&reopened)
            .iter()
            .any(|id| id == "explicitly-discarded")
    );
    let ordinal = reopened.snapshot.handled_commands["resume-discard"].accepted_ordinal;
    drop(reopened);
    crate::checkpoint::discard_queued_prompts_before_start(temp.path(), SESSION, "resume-discard")
        .unwrap();
    let repeated = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        repeated.snapshot.handled_commands["resume-discard"].accepted_ordinal,
        ordinal
    );
    drop(repeated);
    let seed_root = tempfile::tempdir().unwrap();
    let seed = mj_core::relay::RestoredRelaySeed {
        uncertain_steering: None,
        pending_prompt_context: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 7,
        event_frontier_digest: "a".repeat(64),
        queued_prompts: vec![mj_core::archive::CanonicalQueuedPrompt {
            command_id: "seed-queued".into(),
            kind: mj_core::archive::CanonicalQueuedCommandKind::Prompt,
            content: vec![
                serde_json::json!({"type":"text", "text":"must not execute from an old seed"}),
            ],
            queued_at_ms: 1,
        }],
        accepted_config: [("model".into(), "kept-model".into())]
            .into_iter()
            .collect(),
        native_session_unused: true,
        native_use_evidence: None,
        mailbox: None,
    };
    fs::write(
        mj_core::relay::restored_relay_seed_path(seed_root.path()),
        serde_json::to_vec(&seed).unwrap(),
    )
    .unwrap();
    crate::checkpoint::discard_queued_prompts_before_start(
        seed_root.path(),
        SESSION,
        "discard-retried-seed",
    )
    .unwrap();
    let mut recovered =
        DurableRelay::open_for_harness(seed_root.path(), SESSION, "test", HarnessKind::Codex, &[])
            .unwrap();
    assert!(
        !recovered
            .claim_pending_commands(true)
            .unwrap()
            .iter()
            .any(|command| command.command_id == "seed-queued")
    );
    assert!(queued_command_ids(&recovered).is_empty());
    assert_eq!(recovered.snapshot.recovery_floor_ordinal, 7);
    assert_eq!(
        recovered.snapshot.config.get("model").map(String::as_str),
        Some("kept-model")
    );
}

// A turn Claude starts on its own ends a managed child's turn like a prompt
// does: its facts set `work_liveness` with the settlement's ordinal, the
// watcher can recount its processes, and the next prompt clears them.
#[test]
fn an_autonomous_harness_turn_settling_records_work_facts_and_liveness() {
    use mj_core::work_facts::{Observed, ProcessFacts, ProcessIdentity, WorkFacts};
    let temp = tempfile::tempdir().unwrap();
    let mut relay = claude_relay(temp.path());
    relay.record_session_update(tool_call_update()).unwrap();
    let result = mj_core::acp::RuntimeEvent::ClaudeTurnResult(cycle_result("task-notification"));
    assert!(relay.event_settles_autonomous_turn(&result));
    let identity = ProcessIdentity {
        pid: 4242,
        start: "boot-1".into(),
    };
    let facts = WorkFacts {
        observed_at_ms: 77,
        processes: Observed::Known(ProcessFacts {
            running: 1,
            shown: Vec::new(),
            omitted: 1,
            identities: vec![identity.clone()],
            unattributed: 0,
        }),
        worktree: Observed::unavailable("not read"),
    };
    relay.offer_settle_facts(Some(facts.clone()));
    relay
        .claude_turn_result(&cycle_result("task-notification"))
        .unwrap();
    let settled = observations(&relay)
        .into_iter()
        .find_map(|observation| match observation {
            RelayObservation::HarnessTurnSettled {
                autonomous: Some(turn),
                ..
            } => Some(turn),
            _ => None,
        })
        .expect("an autonomous settlement");
    assert_eq!(settled.work_facts.as_deref(), Some(&facts));
    let completion = relay.operational_state().turn_completion.unwrap();
    let liveness = relay.operational_state().work_liveness.unwrap();
    assert_eq!(liveness.completed_ordinal, completion.completed_ordinal);
    assert_eq!((liveness.alive, liveness.checked_at_ms), (1, 77));
    let (watched, identities) = relay.watched_work().unwrap();
    assert_eq!(watched, liveness);
    assert_eq!(identities, vec![identity]);
}

// Pinning is a durable operation boundary, independent of the journal and bounded retry tail.
// Hard-won: f30ad64: completed pin release also dropped an unrelated legacy Move hold.
#[test]
fn interrupted_move_receipts_survive_ack_pruning_and_worker_restart() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    let command = set_config("model", "retained-model");
    let accepted = submit_relay(&mut relay, "move-queued-config", command.clone());
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed("move-queued-config", RelayCommandOutcome::Configured)
        .unwrap();
    for i in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
        submit_relay(
            &mut relay,
            &format!("later-command-{i}"),
            RelayCommand::RecordNotice {
                text: format!("completed {i}"),
            },
        );
    }
    // Model an old worker's acknowledged snapshot: its floor still retains
    // the journal, and its Move has not registered pins with this new protocol.
    relay.snapshot.acknowledged_through = relay.latest_ordinal();
    relay.snapshot.acknowledged_digest = relay.latest_digest().to_owned();
    super::test_support::persist_relay_snapshot(temp.path(), &relay.snapshot).unwrap();
    drop(relay);
    let path = temp.path().join(RELAY_STATE_FILE);
    let mut old: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    old["format_version"] = serde_json::json!(27);
    fs::write(&path, serde_json::to_vec(&old).unwrap()).unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    assert!(relay.snapshot.legacy_command_retention);
    // Failed archive reconciliation cannot prevent releasing an unrelated
    // finished operation, but that release must keep the upgrade hold.
    for (request_id, ids) in [
        ("pin-finished-move", ["later-command-0".into()].into()),
        ("release-finished-move", std::collections::BTreeSet::new()),
    ] {
        assert!(matches!(
            relay
                .handle(relay_request(
                    request_id,
                    RelayRequest::UpdateCommandRetention {
                        operation_id: Some("finished-move-operation".into()),
                        command_ids: ids,
                        reconcile_legacy: false,
                    }
                ))
                .body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::CommandRetentionUpdated
            }
        ));
        assert!(relay.snapshot.legacy_command_retention);
    }
    relay.garbage_collect_relay_history().unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "still-unreconciled").unwrap();
    assert!(relay.snapshot.legacy_command_retention);
    assert_eq!(
        submit_relay(&mut relay, "move-queued-config", command.clone()),
        accepted
    );
    let update = |ids: std::collections::BTreeSet<String>, reconcile_legacy| {
        RelayRequest::UpdateCommandRetention {
            operation_id: Some("move-operation-1".into()),
            command_ids: ids,
            reconcile_legacy,
        }
    };
    assert!(matches!(
        relay
            .handle(relay_request(
                "reconcile",
                update(["move-queued-config".into()].into(), true)
            ))
            .body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::CommandRetentionUpdated
        }
    ));
    let ordinal = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    assert!(matches!(
        relay
            .handle(relay_request(
                "acknowledge",
                RelayRequest::Acknowledge {
                    through_ordinal: ordinal,
                    through_digest: digest
                }
            ))
            .body,
        RelayResponseBody::Ok { .. }
    ));
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.snapshot.retained_through(), ordinal);
    assert_eq!(relay.snapshot.recovery_floor_ordinal, 0);
    assert_eq!(
        relay.snapshot.handled_commands["move-queued-config"].outcome,
        Some(RelayCommandOutcome::Configured)
    );
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "new-again").unwrap();
    // A retry after journal pruning returns the original acceptance, not a new dispatch.
    assert_eq!(
        submit_relay(&mut relay, "move-queued-config", command),
        accepted
    );
    assert!(
        !relay.snapshot.dispatches.contains_key("move-queued-config")
            || relay.snapshot.dispatches["move-queued-config"].state
                == RelayDispatchState::Completed
    );
    // A stale connector cannot undo operation pins after upgrade reconciliation.
    relay.handle(relay_request(
        "stale-reconcile",
        RelayRequest::UpdateCommandRetention {
            operation_id: None,
            command_ids: Default::default(),
            reconcile_legacy: true,
        },
    ));
    assert!(
        relay
            .snapshot
            .command_retention
            .contains_key("move-operation-1")
    );
    // The daemon sends this only after queue_admission_finished is durable.
    relay.handle(relay_request(
        "release-operation",
        update(Default::default(), false),
    ));
    relay.garbage_collect_relay_history().unwrap();
    assert!(
        !relay
            .snapshot
            .handled_commands
            .contains_key("move-queued-config")
    );
}

#[test]
fn unused_native_evidence_survives_ack_pruning_and_worker_restart() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "empty-native".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let ordinal = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    relay.handle(relay_request(
        "ack-empty",
        RelayRequest::Acknowledge {
            through_ordinal: ordinal,
            through_digest: digest.clone(),
        },
    ));
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.snapshot.acknowledged_through, ordinal);
    assert!(relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).is_err());
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    assert!(!relay.native_session_may_have_history());
    assert_eq!(
        relay.native_session_history(),
        NativeSessionHistory::CreatedHereUnused
    );

    let evidence = relay.snapshot.native_use_evidence.as_ref().unwrap();
    assert_eq!(evidence.native_session_id, "empty-native");
    assert_eq!(evidence.opened_ordinal, Some(ordinal));
    assert_eq!(evidence.usage, NativeSessionUse::Unused);
    assert_eq!(evidence.version, 1);
}

#[test]
fn uncertain_native_use_survives_terminal_receipt_pruning() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "uncertain-native".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    submit_relay(
        &mut relay,
        "uncertain-prompt",
        prompt("possibly transmitted"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_rejected(
            "uncertain-prompt",
            mj_core::event_outcome::OutcomeReason::CommandFailed,
            "lost ACP reply",
        )
        .unwrap();
    for i in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
        submit_relay(
            &mut relay,
            &format!("after-uncertain-{i}"),
            RelayCommand::RecordNotice {
                text: format!("later {i}"),
            },
        );
    }
    let through_ordinal = relay.latest_ordinal();
    let through_digest = relay.latest_digest().to_owned();
    relay.handle(relay_request(
        "ack-uncertain",
        RelayRequest::Acknowledge {
            through_ordinal,
            through_digest,
        },
    ));
    assert!(!relay.snapshot.dispatches.contains_key("uncertain-prompt"));
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    assert!(relay.native_session_may_have_history());
    assert_eq!(
        relay.snapshot.native_use_evidence.as_ref().unwrap().usage,
        NativeSessionUse::Unknown
    );
    relay.mark_native_session_used().unwrap();
    assert_eq!(
        relay.snapshot.native_use_evidence.as_ref().unwrap().usage,
        NativeSessionUse::Used
    );
}

#[test]
fn adoption_cut_precedes_queued_work_and_does_not_hold_announced_native_work() {
    use super::background::{AirTaskEntry, AirTaskState};
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(&mut relay, "draining-prompt", prompt("first"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "queued-followup", prompt("next"));
    // A native turn has already been announced. It must run to completion,
    // whereas the relay's own queued prompt must wait behind the cut.
    relay.air_tasks.insert(
        "held-native".into(),
        AirTaskEntry {
            session_id: "native".into(),
            task_id: "held-native".into(),
            state: AirTaskState::HeldTurn,
        },
    );
    let mut cut = relay.reserve_live_baseline();
    assert!(cut.try_recv().is_err());
    finish_prompt(&mut relay, "draining-prompt");
    assert!(cut.try_recv().is_err());
    assert!(relay.operational_state().harness_turn.is_some());
    relay.air_tasks.clear();
    relay
        .record_observation(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            origin: Some("agent".into()),
            prompt_in_flight: false,
        })
        .unwrap();
    let cut = cut.try_recv().unwrap().unwrap();
    assert_eq!(
        cut.state.execution,
        mj_core::relay::RelayExecutionState::Idle
    );
    assert_eq!(cut.queue[0].command_id, "queued-followup");
    let frontier = cut.state.latest_ordinal;
    relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        relay.operational_state().active_prompt.unwrap().command_id,
        "queued-followup"
    );
    assert!(relay.latest_ordinal() > frontier);
}

#[test]
fn adoption_cut_holds_queued_shells_but_allows_cancellation_and_releases_on_drop() {
    for disconnect in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(
            &mut relay,
            "running-shell",
            RelayCommand::RunUserShell {
                command: "tail -f log".into(),
            },
        );
        relay.claim_pending_user_shell_commands_up_to(1).unwrap();
        submit_relay(
            &mut relay,
            "queued-shell",
            RelayCommand::RunUserShell {
                command: "printf next".into(),
            },
        );
        let mut cut = relay.reserve_live_baseline();
        assert!(
            relay
                .live_baseline_wait_message()
                .unwrap()
                .contains("tail -f log")
        );
        assert!(
            relay
                .claim_pending_user_shell_commands_up_to(1)
                .unwrap()
                .is_empty()
        );
        if disconnect {
            drop(cut);
            relay.resume_after_adoption_wait().unwrap();
            assert!(!relay.live_baseline_pending());
            assert_eq!(
                relay.claim_pending_user_shell_commands_up_to(1).unwrap()[0].command_id,
                "queued-shell"
            );
        } else {
            submit_relay(
                &mut relay,
                "cancel-running",
                RelayCommand::CancelUserShell {
                    shell_command_id: "running-shell".into(),
                },
            );
            assert_eq!(
                relay.claim_pending_user_shell_commands_up_to(1).unwrap()[0].command_id,
                "cancel-running"
            );
            relay
                .record_command_completed(
                    "running-shell",
                    RelayCommandOutcome::UserShell {
                        result: successful_shell("tail -f log", ""),
                    },
                )
                .unwrap();
            let cut = cut.try_recv().unwrap().unwrap();
            assert_eq!(cut.state.active_user_shells.len(), 1);
            assert_eq!(cut.state.active_user_shells[0].command_id, "queued-shell");
            assert!(cut.state.active_user_shells[0].started_at_ms.is_none());
            assert_eq!(
                relay.claim_pending_user_shell_commands_up_to(1).unwrap()[0].command_id,
                "queued-shell"
            );
        }
    }
}

#[test]
fn adoption_cut_waits_for_clear_and_ignores_dead_form_responders() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(temp.path());
    submit_relay(&mut relay, "clear-before-cut", RelayCommand::ClearContext);
    let mut cut = relay.reserve_live_baseline();
    assert!(cut.try_recv().is_err());
    assert!(
        relay
            .live_baseline_wait_message()
            .unwrap()
            .contains("/clear")
    );
    relay
        .record_command_interrupted(
            "clear-before-cut",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "runtime restarted",
        )
        .unwrap();
    assert!(cut.try_recv().unwrap().is_ok());
    let question = mj_core::elicitation::ElicitationRequest::from_acp_params("dead-question", serde_json::json!({
        "mode":"form", "sessionId":SESSION, "message":"Approve?", "requestedSchema":{"type":"object","properties":{}}
    })).unwrap();
    relay
        .record_observation(RelayObservation::ElicitationRequested { request: question })
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    assert!(relay.live_session_baseline().unwrap().questions.is_empty());
}

#[test]
fn adoption_cut_waits_for_an_unowned_foreground_tool() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"tool_call", "toolCallId":"unowned-build", "title":"cargo test", "status":"in_progress", "kind":"execute"
    })).unwrap()).unwrap();
    assert!(relay.snapshot.active_prompt.is_none());
    assert!(relay.snapshot.harness_turn.is_none());
    let mut cut = relay.reserve_live_baseline();
    assert!(cut.try_recv().is_err());
    assert!(
        relay
            .live_baseline_wait_message()
            .unwrap()
            .contains("cargo test")
    );
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"tool_call_update", "toolCallId":"unowned-build", "status":"completed"
    })).unwrap()).unwrap();
    assert!(cut.try_recv().unwrap().is_ok());
}

#[test]
fn adoption_wait_keeps_automatic_steering_queued_until_after_the_cut() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    submit_relay(&mut relay, "running-prompt", prompt("first"));
    relay.claim_pending_commands(true).unwrap();
    let mut cut = relay.reserve_live_baseline();
    submit_relay(&mut relay, "followup-prompt", prompt("next"));
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(relay.operational_state().steering.is_none());
    finish_prompt(&mut relay, "running-prompt");
    let cut = cut.try_recv().unwrap().unwrap();
    assert_eq!(cut.queue[0].command_id, "followup-prompt");
    relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        relay.operational_state().active_prompt.unwrap().command_id,
        "followup-prompt"
    );
    assert!(relay.latest_ordinal() > cut.state.latest_ordinal);
}

#[test]
fn adoption_cut_waits_for_promoted_configuration() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "config-before-cut",
        set_config("model", "chosen"),
    );
    relay.claim_pending_commands(true).unwrap();
    let mut cut = relay.reserve_live_baseline();
    assert!(cut.try_recv().is_err());
    assert!(
        relay
            .live_baseline_wait_message()
            .unwrap()
            .contains("configuration")
    );
    relay
        .record_command_completed("config-before-cut", RelayCommandOutcome::Configured)
        .unwrap();
    assert_eq!(
        cut.try_recv().unwrap().unwrap().state.config["model"],
        "chosen"
    );
}

#[test]
fn adoption_cut_waits_for_a_mode_dispatch_to_finish() {
    for (id, command, outcome) in [
        (
            "mode-before-cut",
            RelayCommand::SetSessionMode {
                mode_id: "agent".into(),
            },
            RelayCommandOutcome::SessionModeSet,
        ),
        (
            "policy-before-cut",
            RelayCommand::RestoreExecutionMode,
            RelayCommandOutcome::Configured,
        ),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(&mut relay, id, command);
        relay.claim_pending_commands(true).unwrap();
        let mut cut = relay.reserve_live_baseline();
        assert!(cut.try_recv().is_err());
        assert!(
            relay
                .live_baseline_wait_message()
                .unwrap()
                .contains("configuration")
        );
        relay.record_command_completed(id, outcome).unwrap();
        assert!(cut.try_recv().unwrap().is_ok());
    }
}

#[test]
fn adoption_cut_waits_for_live_terminals_and_keeps_the_followup_queued() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .agent_terminal_started(ActiveAgentTerminal {
            terminal_id: "live-terminal".into(),
            command: "tail -f work.log".into(),
            started_at_ms: 1,
        })
        .unwrap();
    let mut cut = relay.reserve_live_baseline();
    submit_relay(&mut relay, "after-terminal", prompt("continue"));
    assert!(cut.try_recv().is_err());
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(
        relay
            .live_baseline_wait_message()
            .unwrap()
            .contains("tail -f work.log")
    );
    relay.agent_terminal_closed("live-terminal").unwrap();
    let cut = cut.try_recv().unwrap().unwrap();
    assert!(cut.state.active_agent_terminals.is_empty());
    assert_eq!(cut.queue[0].command_id, "after-terminal");
    relay.claim_pending_commands(true).unwrap();
    assert!(relay.latest_ordinal() > cut.state.latest_ordinal);
}

#[test]
fn adoption_cut_waits_for_a_goal_resume_before_its_turn_opens() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "resume-without-turn",
        RelayCommand::GoalControl {
            action: mj_core::goal::GoalControlAction::Resume,
        },
    );
    relay.claim_pending_commands(true).unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(relay.snapshot.active_prompt.is_none());
    let mut cut = relay.reserve_live_baseline();
    assert!(cut.try_recv().is_err());
    assert!(
        relay
            .adoption_blockers()
            .iter()
            .any(|blocker| blocker.contains("goal resume"))
    );
    relay
        .record_command_completed("resume-without-turn", RelayCommandOutcome::GoalControlled)
        .unwrap();
    assert!(cut.try_recv().unwrap().is_ok());
}

// Automatic reopen and answered native resumes have no command dispatch to block a cut.
// Hard-won: d5c0c25: an unrelated shell cancellation released the native resume reservation.
#[test]
fn adoption_cut_waits_for_unledgered_native_resume_until_its_turn_ends() {
    let temp = tempfile::tempdir().unwrap();
    let relay = std::sync::Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION, "test").unwrap(),
    ));
    relay.write_blocking(|relay| {
        submit_relay(
            relay,
            "unrelated-shell",
            RelayCommand::RunUserShell {
                command: "tail -f previous.log".into(),
            },
        );
        relay.claim_pending_user_shell_commands_up_to(1).unwrap();
    });
    relay
        .write_blocking(move |relay| {
            relay.native_goal_resume_sent(1, Some(
        serde_json::from_value(
            serde_json::json!({"objective":"resume this goal", "createdAt":1, "status":"paused"}),
        )
        .unwrap(),
    ))
        })
        .unwrap();
    let mut cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    assert!(cut.try_recv().is_err());
    assert!(relay.read_blocking(|relay| {
        relay
            .adoption_blockers()
            .iter()
            .any(|blocker| blocker.contains("goal resume"))
    }));
    relay.write_blocking(|relay| {
        submit_relay(
            relay,
            "unrelated-shell-cancel",
            RelayCommand::CancelUserShell {
                shell_command_id: "unrelated-shell".into(),
            },
        );
        relay.claim_pending_user_shell_commands_up_to(1).unwrap();
        relay
            .record_command_completed(
                "unrelated-shell-cancel",
                RelayCommandOutcome::UserShellCancelled,
            )
            .unwrap();
        relay
            .record_command_completed(
                "unrelated-shell",
                RelayCommandOutcome::UserShell {
                    result: successful_shell("tail -f previous.log", ""),
                },
            )
            .unwrap();
        assert!(!relay.pending_native_resumes.is_empty());
    });
    assert!(
        cut.try_recv().is_err(),
        "native acknowledgement does not settle the resumed turn"
    );
    relay.write_blocking(|relay| {
        relay
            .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
            .unwrap();
        relay
            .record_observation(RelayObservation::HarnessTurnSettled {
                autonomous: None,
                origin: None,
                prompt_in_flight: false,
            })
            .unwrap();

        assert!(!relay.pending_native_resumes.is_empty());
    });
    assert!(cut.try_recv().is_err());
    // Hard-won: 0c505b8: repeated paused metadata was mistaken for resume settlement.
    for tokens_used in [0, 10] {
        relay.write_blocking(move |relay| relay.record_session_update(serde_json::from_value(serde_json::json!({
            "sessionUpdate":"session_info_update", "_meta":{"goal":{"objective":"resume this goal", "createdAt":1, "status":"paused", "tokensUsed":tokens_used}}
        })).unwrap())).unwrap();
        assert!(!relay.read_blocking(|relay| relay.pending_native_resumes.is_empty()));
        assert!(cut.try_recv().is_err());
    }
    relay.write_blocking(move |relay| relay.record_session_update(serde_json::from_value(serde_json::json!({"sessionUpdate":"session_info_update", "_meta":{"goal":{"objective":"resume this goal", "createdAt":1, "status":"active"}, "execution":{"version":1,"status":"running","turnId":"resumed-goal"}}})).unwrap()))
        .unwrap();
    assert!(cut.try_recv().is_err());
    assert!(relay.read_blocking(|relay| relay.pending_native_resumes.is_empty()));
    relay
        .write_blocking(move |relay| {
            relay.record_observation(RelayObservation::HarnessTurnSettled {
                prompt_in_flight: false,
                origin: None,
                autonomous: None,
            })
        })
        .unwrap();
    assert!(cut.try_recv().unwrap().is_ok());
    // A local request error/timeout is not proof of rejection. A later goal
    // clear is authoritative and supersedes the already-sent resume.
    relay
        .write_blocking(move |relay| relay.native_goal_resume_sent(2, None))
        .unwrap();
    let mut rejected_cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    assert!(rejected_cut.try_recv().is_err());
    // Hard-won: 1f0ee89: arrival after a marker did not tie idle to that resume.
    relay.write_blocking(move |relay| relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"session_info_update", "_meta":{"execution":{"version":1,"status":"idle","turnId":"resumed-goal"}}
    })).unwrap())).unwrap();
    assert_eq!(
        relay.read_blocking(|relay| relay
            .snapshot
            .goal
            .execution
            .as_ref()
            .unwrap()
            .status
            .clone()),
        "idle"
    );
    assert!(rejected_cut.try_recv().is_err());
    assert!(!relay.read_blocking(|relay| relay.pending_native_resumes.is_empty()));

    relay
        .write_blocking(move |relay| {
            relay.record_session_update(
            serde_json::from_value(
                serde_json::json!({"sessionUpdate":"session_info_update", "_meta":{"goal":null}}),
            )
            .unwrap(),
        )
        })
        .unwrap();
    assert!(rejected_cut.try_recv().unwrap().is_ok());
    // Hard-won: 282a657: an explicit clear could not retire a resume with no known goal.
    relay
        .write_blocking(move |relay| relay.native_goal_resume_sent(20, None))
        .unwrap();
    assert!(relay.read_blocking(|relay| relay.pending_native_resumes[0].goal.is_none()));
    let mut unknown_cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    relay
        .write_blocking(move |relay| {
            relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"session_info_update", "_meta":{"execution":{"version":1,"status":"idle"}}
    })).unwrap())
        })
        .unwrap();
    assert!(unknown_cut.try_recv().is_err());
    relay
        .write_blocking(move |relay| {
            relay.record_session_update(
                serde_json::from_value(serde_json::json!({
                    "sessionUpdate":"session_info_update", "_meta":{"goal":null}
                }))
                .unwrap(),
            )
        })
        .unwrap();
    assert!(unknown_cut.try_recv().unwrap().is_ok());
    // Hard-won: 655be2b: a definitive refusal must not retire another request.
    relay
        .write_blocking(move |relay| relay.native_goal_resume_sent(3, None))
        .unwrap();
    relay
        .write_blocking(move |relay| relay.native_goal_resume_sent(4, None))
        .unwrap();
    let mut refused_cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    relay.write_blocking(move |relay| relay.native_goal_resume_rejected(3));
    assert!(refused_cut.try_recv().is_err());
    relay.write_blocking(move |relay| relay.native_goal_resume_rejected(4));
    assert!(refused_cut.try_recv().unwrap().is_ok());
    relay
        .write_blocking(move |relay| {
            relay.native_goal_resume_sent(
                6,
                Some(
                    serde_json::from_value(serde_json::json!({
                        "objective":"new goal", "createdAt":2, "status":"paused"
                    }))
                    .unwrap(),
                ),
            )
        })
        .unwrap();
    relay.write_blocking(move |relay| relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"session_info_update", "_meta":{"goal":{"objective":"new goal", "createdAt":2, "status":"paused"}}
    })).unwrap())).unwrap();
    let mut deactivated_cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    assert!(deactivated_cut.try_recv().is_err());
    relay.write_blocking(move |relay| relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"session_info_update", "_meta":{"goal":{"objective":"new goal", "createdAt":2, "status":"complete"}}
    })).unwrap())).unwrap();
    assert!(deactivated_cut.try_recv().unwrap().is_ok());
    relay
        .write_blocking(move |relay| relay.native_goal_resume_sent(5, None))
        .unwrap();
    let mut exited_cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    assert!(exited_cut.try_recv().is_err());
    relay
        .write_blocking(move |relay| relay.record_observation(RelayObservation::SessionRestarted))
        .unwrap();
    assert!(exited_cut.try_recv().unwrap().is_ok());
}

// Hard-won: 64493cb: a durable ACK with an uncleared full active file prevented the first restart append.
#[test]
fn startup_collects_an_acknowledged_full_active_segment_before_appending() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "old").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "before acknowledgement".into(),
        })
        .unwrap();
    let frontier = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    // Crash between the durable ACK and physical active-file replacement.
    relay.snapshot.acknowledged_through = frontier;
    relay.snapshot.acknowledged_digest = digest.clone();
    relay.persist_snapshot().unwrap();
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    assert_eq!(relay.latest_ordinal(), frontier + 1);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "newer").unwrap();
    let events = relay.events_after(frontier, &digest).unwrap();
    assert_eq!(events.len(), 1);
    assert!(matches!(
        events[0].observation,
        RelayObservation::SessionRestarted
    ));
}

// Hard-won: b4985a8: SessionOpened discarded a new bridge's still-live startup form.
#[test]
fn forms_opened_during_bridge_startup_survive_session_open_and_ack_pruning() {
    for resumed in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        let question = |id: &str| {
            mj_core::elicitation::ElicitationRequest::from_acp_params(id,
            serde_json::json!({"mode":"form", "sessionId":SESSION, "message":"Approve?", "requestedSchema":{"type":"object","properties":{}}})).unwrap()
        };
        relay
            .record_observation(RelayObservation::ElicitationRequested {
                request: question("old-runtime"),
            })
            .unwrap();
        relay
            .record_observation(RelayObservation::SessionRestarted)
            .unwrap();
        let live = question("new-opening-runtime");
        relay
            .record_observation(RelayObservation::ElicitationRequested {
                request: live.clone(),
            })
            .unwrap();
        relay
            .record_observation(RelayObservation::SessionOpened {
                native_session_id: "new-native".into(),
                resumed,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .unwrap();
        let mut projection = mj_core::state::MaterializedSession::empty(SESSION);
        for event in relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap() {
            let mutation = mj_transcript::projection::project_relay_event(&projection, &event)
                .unwrap()
                .mutation;
            mj_transcript::projection::apply_committed_projection_event(
                &mut projection,
                &event,
                mutation,
            )
            .unwrap();
        }
        assert_eq!(projection.pending_elicitations, vec![live.clone()]);
        assert_eq!(
            relay.snapshot.pending_elicitations.get(&live.id),
            Some(&Some(live.clone()))
        );
        let frontier = relay.latest_ordinal();
        acknowledge_relay(&mut relay, "collect-startup", frontier);
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "reopened").unwrap();
        assert_eq!(
            relay.snapshot.pending_elicitations.get(&live.id),
            Some(&Some(live))
        );
        // Reopening does not resurrect the old bridge's responder.
        assert!(relay.live_session_baseline().unwrap().questions.is_empty());
        relay
            .record_observation(RelayObservation::SessionRestarted)
            .unwrap();
        assert!(relay.live_session_baseline().unwrap().questions.is_empty());
    }
}

// Hard-won: 2a0aae9: failed /clear rollback retained a goal resume owned by the exited bridge.
#[cfg(unix)]
#[test]
fn clear_bridge_retirement_releases_resumes_before_success_or_rollback() {
    use crate::acp::RuntimeEvent;
    for replacement_succeeds in [false, true] {
        for replacement_has_resume in [false, true] {
            let temp = tempfile::tempdir().unwrap();
            let relay = Arc::new(RelayCell::new(clearable_relay(temp.path())));
            relay.write_blocking(|state| {
                submit_relay(state, "clear-request", RelayCommand::ClearContext);
                assert_eq!(state.claim_pending_commands(true).unwrap().len(), 1);
                state.native_goal_resume_sent(1, None).unwrap();
            });
            let mut cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
            assert!(cut.try_recv().is_err());
            let mut in_flight =
                BTreeMap::from([("clear-request".into(), RelayCommand::ClearContext)]);
            crate::worker_runtime::record_runtime_event(
                &relay,
                &mut in_flight,
                RuntimeEvent::ContextClearing {
                    request_id: "clear-request".into(),
                },
            )
            .unwrap();
            assert!(relay.read_blocking(|relay| relay.pending_native_resumes.is_empty()));
            // Retiring the old bridge must not retire a later bridge's work
            // when either outcome of the clear is subsequently applied.
            if replacement_has_resume {
                relay
                    .write_blocking(move |relay| relay.native_goal_resume_sent(2, None))
                    .unwrap();
            }
            assert!(cut.try_recv().is_err());
            crate::worker_runtime::record_runtime_event(
                &relay,
                &mut in_flight,
                if replacement_succeeds {
                    RuntimeEvent::ContextCleared {
                        request_id: "clear-request".into(),
                        native_session_id: "replacement".into(),
                        memory: None,
                    }
                } else {
                    RuntimeEvent::CommandRejected {
                        request_id: "clear-request".into(),
                        reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                        message: "Could not clear context; restoring the previous conversation"
                            .into(),
                    }
                },
            )
            .unwrap();
            if replacement_has_resume {
                assert!(cut.try_recv().is_err());
                relay.write_blocking(move |relay| relay.native_goal_resume_rejected(2));
            }
            assert!(cut.try_recv().unwrap().is_ok());
            assert_eq!(
                relay
                    .read_blocking(|relay| relay.operational_state())
                    .native_session_id
                    .as_deref(),
                Some(if replacement_succeeds {
                    "replacement"
                } else {
                    "original"
                })
            );
        }
    }
}

// Hard-won: ad4c24b: delayed old restart erased a new bridge's synchronous terminal reservation.
#[cfg(unix)]
#[test]
fn old_bridge_retirement_preserves_replacement_terminal_admission() {
    use crate::acp::RuntimeEvent;
    for lifecycle in [
        RuntimeEvent::HarnessRestarting {
            reload: None,
            message: "old bridge exited".into(),
        },
        RuntimeEvent::ContextClearing {
            request_id: "clear-request".into(),
        },
        RuntimeEvent::Stopped,
    ] {
        let temp = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), SESSION, "test").unwrap(),
        ));
        let old = crate::terminal::TerminalRegistry::new().unwrap();
        let replacement = crate::terminal::TerminalRegistry::new().unwrap();
        let old_id = old.allocate_id();
        let replacement_id = replacement.allocate_id();
        let terminal = |id: &str| mj_core::relay::ActiveAgentTerminal {
            terminal_id: id.into(),
            command: "sleep 30".into(),
            started_at_ms: 1,
        };
        let mut in_flight = BTreeMap::new();
        let old_terminal = terminal(&old_id);
        relay
            .write_blocking(move |relay| relay.agent_terminal_started(old_terminal))
            .unwrap();
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut in_flight,
            RuntimeEvent::TerminalStarted {
                terminal_id: old_id.clone(),
                command: "sleep 30".into(),
                started_at_ms: 1,
            },
        )
        .unwrap();
        // Replacement registration overtakes queued retirement/lifecycle events,
        // just as terminal/create reserves before spawn and FIFO application.
        let replacement_terminal = terminal(&replacement_id);
        relay
            .write_blocking(move |relay| relay.agent_terminal_started(replacement_terminal))
            .unwrap();
        let mut cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
        let retirement = RuntimeEvent::BridgeRetired {
            terminal_connection_id: old.connection_id().into(),
        };
        // Historical RuntimeEvent readers cannot be sent this worker-local event.
        assert!(serde_json::to_value(&retirement).is_err());
        crate::worker_runtime::record_runtime_event(&relay, &mut in_flight, retirement).unwrap();
        crate::worker_runtime::record_runtime_event(&relay, &mut in_flight, lifecycle).unwrap();
        assert!(cut.try_recv().is_err());
        assert_eq!(
            relay
                .read_blocking(|relay| relay.operational_state())
                .active_agent_terminals,
            vec![terminal(&replacement_id)]
        );
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut in_flight,
            RuntimeEvent::TerminalStarted {
                terminal_id: replacement_id.clone(),
                command: "sleep 30".into(),
                started_at_ms: 1,
            },
        )
        .unwrap();
        assert!(cut.try_recv().is_err());
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut in_flight,
            RuntimeEvent::BridgeRetired {
                terminal_connection_id: replacement.connection_id().into(),
            },
        )
        .unwrap();
        assert!(cut.try_recv().unwrap().is_ok());
    }
}

// Hard-won: bd33e3913: pruning a queued prompt lost its later delivery boundary on replay.
#[test]
fn replayed_delivery_without_queue_event_resets_the_previous_reply() {
    for (steered, finished, replied) in [
        (false, false, false),
        (true, false, false),
        (false, true, false),
        (false, true, true),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "first-turn").unwrap();
        submit_relay(&mut relay, "first-prompt", prompt("first request"));
        relay.claim_pending_commands(true).unwrap();
        submit_relay(&mut relay, "second-prompt", prompt("second request"));
        let through = relay.latest_ordinal();
        acknowledge_relay(&mut relay, "collect-queue", through);
        relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"first answer"}
    })).unwrap()).unwrap();
        if steered {
            submit_relay(&mut relay, "confirm-correction", RelayCommand::Cancel);
            relay.claim_pending_commands(true).unwrap();
            relay
                .record_command_completed(
                    "confirm-correction",
                    RelayCommandOutcome::Steered {
                        queued_command_id: "second-prompt".into(),
                    },
                )
                .unwrap();
            assert!(!relay.snapshot.dispatches.contains_key("second-prompt"));
        } else {
            finish_prompt(&mut relay, "first-prompt");
            relay.claim_pending_commands(true).unwrap();
            assert_eq!(
                relay.snapshot.active_prompt.as_ref().unwrap().command_id,
                "second-prompt"
            );
        }
        // Hard-won: c624e4aba: a completed prompt lost its boundary with its dispatch.
        if finished {
            if replied {
                relay.record_session_update(serde_json::from_value(serde_json::json!({
                    "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"second answer"}
                })).unwrap()).unwrap();
            }
            finish_prompt(&mut relay, "second-prompt");
            assert!(!relay.snapshot.dispatches.contains_key("second-prompt"));
        }
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "second-turn").unwrap();
        let context = relay.turn_context();
        let evidence = || {
            context.evidence(
                mj_core::config::HarnessKind::Codex,
                mj_core::activity::verdict::TurnPhase::Running,
                &Default::default(),
                0,
            )
        };
        assert_eq!(evidence().user_prompt_tail, "second request");
        assert_eq!(
            evidence().assistant_text_tail,
            if replied { "second answer" } else { "" }
        );
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        relay.claim_pending_commands(true).unwrap();
        assert_eq!(
            evidence().assistant_text_tail,
            if replied { "second answer" } else { "" }
        );
    }
}

// Hard-won: bd33e3913: a recovery question inherited the interrupted reply's explicit ID.
#[test]
fn restart_continuation_starts_a_new_authorization_message_for_an_unlabelled_question() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "interrupted").unwrap();
    submit_relay(&mut relay, "original", prompt("do the work"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"interrupted-reply",
                "content":{"type":"text","text":"working"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay.flush_for_clean_shutdown().unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "recovery").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let recovery = relay.claim_pending_commands(true).unwrap();
    assert!(mj_core::continuation::is_restart_continuation(
        &recovery[0].command_id
    ));
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"Which option?"}
    })).unwrap()).unwrap();
    relay.flush_pending_text_chunk().unwrap();
    // Hard-won: 798a9157c: the auxiliary tail still inherited the old explicit message ID.
    let evidence = relay.turn_context().evidence(
        mj_core::config::HarnessKind::Codex,
        mj_core::activity::verdict::TurnPhase::Running,
        &Default::default(),
        0,
    );
    assert_eq!(evidence.assistant_text_tail, "Which option?");
    let history = relay.snapshot.authorization_context().unwrap();
    let question = history.messages.last().unwrap();
    assert_eq!(question.text, "Which option?");
    assert_ne!(question.id, "interrupted-reply");
    assert_eq!(
        history
            .messages
            .iter()
            .find(|message| message.id == "interrupted-reply")
            .unwrap()
            .text,
        "working"
    );
    // Hard-won: c624e4aba: a completed continuation has no queue event or dispatch to replay.
    finish_prompt(&mut relay, &recovery[0].command_id);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "completed-recovery").unwrap();
    let evidence = relay.turn_context().evidence(
        mj_core::config::HarnessKind::Codex,
        mj_core::activity::verdict::TurnPhase::Replied,
        &Default::default(),
        0,
    );
    assert_eq!(evidence.assistant_text_tail, "Which option?");
}

// Hard-won: 7211dfd7b: an autonomous unlabelled reply inherited a completed prompt's explicit ID.
#[test]
fn autonomous_reply_after_completed_prompt_has_its_own_judgment_tail() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "human-reply").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    submit_relay(&mut relay, "human-prompt", prompt("do the work"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"human-reply",
                "content":{"type":"text","text":"finished human work"}
            }))
            .unwrap(),
        )
        .unwrap();
    finish_prompt(&mut relay, "human-prompt");
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"autonomous reply"}
    })).unwrap()).unwrap();
    relay.flush_pending_text_chunk().unwrap();
    assert!(relay.snapshot.harness_turn.is_some());
    let check = |relay: &DurableRelay| {
        assert_eq!(
            relay
                .turn_context()
                .evidence(
                    mj_core::config::HarnessKind::Claude,
                    mj_core::activity::verdict::TurnPhase::Running,
                    &Default::default(),
                    0,
                )
                .assistant_text_tail,
            "autonomous reply"
        );
    };
    check(&relay);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "autonomous-reopen").unwrap();
    check(&relay);
}

// Hard-won: c82699f02: Codex native markers split the reply of a still-running ACP prompt.
#[test]
fn prompted_reply_survives_native_start_and_settle_markers() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "prompted-native").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::CodexAdapter);
    submit_relay(&mut relay, "prompt-native-turn", prompt("answer this"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"prompt-reply",
                "content":{"type":"text","text":"before start; "}
            }))
            .unwrap(),
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 100 })
        .unwrap();
    assert!(!relay.snapshot.harness_turn.unwrap().autonomous);
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"after start; "}
    })).unwrap()).unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            origin: None,
            prompt_in_flight: true,
        })
        .unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"after settle"}
    })).unwrap()).unwrap();
    relay.flush_pending_text_chunk().unwrap();
    let check = |relay: &DurableRelay| {
        assert_eq!(
            relay
                .turn_context()
                .evidence(
                    mj_core::config::HarnessKind::Codex,
                    mj_core::activity::verdict::TurnPhase::Running,
                    &Default::default(),
                    0,
                )
                .assistant_text_tail,
            "before start; after start; after settle"
        )
    };
    check(&relay);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "prompted-native-reopen").unwrap();
    check(&relay);
}

// Hard-won: e06c07a69: restarted autonomous turns lost their start proofs and merged on replay.
#[test]
fn bridge_restarts_keep_interrupted_autonomous_replies_separate_on_reopen() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "autonomous-restarts").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"first-autonomous-reply",
                "content":{"type":"text","text":"first reply"}
            }))
            .unwrap(),
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"second reply"}
    })).unwrap()).unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    assert!(relay.snapshot.harness_turn.is_none());
    assert!(
        !observations(&relay)
            .iter()
            .any(|observation| matches!(observation, RelayObservation::HarnessTurnSettled { .. }))
    );
    let check = |relay: &DurableRelay| {
        assert_eq!(
            relay
                .turn_context()
                .evidence(
                    mj_core::config::HarnessKind::Claude,
                    mj_core::activity::verdict::TurnPhase::Replied,
                    &Default::default(),
                    0,
                )
                .assistant_text_tail,
            "second reply"
        )
    };
    check(&relay);
    let history = relay.snapshot.authorization_context().unwrap();
    assert_eq!(history.messages.last().unwrap().text, "second reply");
    assert_eq!(
        history
            .messages
            .iter()
            .find(|message| message.id == "first-autonomous-reply")
            .unwrap()
            .text,
        "first reply"
    );
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "autonomous-restarts-reopen").unwrap();
    check(&relay);
}

#[test]
fn native_goal_keeps_prompt_tools_live_until_its_own_settlement() {
    use agent_client_protocol::v1::schema::{
        ToolCall, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields,
    };

    for policy in [HarnessTurnPolicy::CodexAdapter, HarnessTurnPolicy::Disabled] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_harness_turn_policy(policy);
        submit_relay(&mut relay, "native-goal-prompt", prompt("keep working"));
        relay.claim_pending_commands(true).unwrap();
        let execution = |status| {
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"session_info_update",
                "_meta":{"execution":{"version":1,"status":status,"turnId":"native-goal"}}
            }))
            .unwrap()
        };
        relay.record_session_update(execution("running")).unwrap();
        let marker = relay.snapshot.harness_turn;
        if policy == HarnessTurnPolicy::CodexAdapter {
            assert!(!marker.unwrap().autonomous);
        } else {
            assert!(marker.is_none());
        }
        relay.record_session_update(tool_call_update()).unwrap();
        let watchdog = relay.tools_in_flight();

        finish_prompt(&mut relay, "native-goal-prompt");
        let continuing = relay.operational_state();
        assert!(continuing.active_prompt.is_none());
        assert!(continuing.goal.running());
        assert_eq!(continuing.execution, RelayExecutionState::Running);
        assert_eq!(continuing.tools_in_flight.len(), 1);

        let running_tool = SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
            "call-1",
            ToolCallUpdateFields::new().status(ToolCallStatus::InProgress),
        ));
        relay.record_session_update(running_tool.clone()).unwrap();
        assert_eq!(watchdog.snapshot()[0].status, ToolCallStatus::InProgress);
        let new_tool = SessionUpdate::ToolCall(ToolCall::new("native-tool", "Continue"));
        relay.record_session_update(new_tool.clone()).unwrap();
        assert_eq!(watchdog.snapshot().len(), 2);

        relay.record_session_update(execution("idle")).unwrap();
        assert!(relay.snapshot.harness_turn.is_none());
        assert!(watchdog.is_empty());
        if marker.is_some() {
            assert!(matches!(
                observations(&relay).last(),
                Some(RelayObservation::HarnessTurnSettled { .. })
            ));
        }
        for late in [running_tool, tool_call_update(), new_tool] {
            relay.record_session_update(late).unwrap();
        }
        assert!(relay.operational_state().tools_in_flight.is_empty());
    }
}

// Hard-won: a72c7b7fd: ACP completion split a reply whose native goal was still running.
#[test]
fn native_goal_reply_spans_acp_completion_and_reopen() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "native-acp-completion").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::CodexAdapter);
    submit_relay(&mut relay, "native-goal-prompt", prompt("keep working"));
    relay.claim_pending_commands(true).unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"session_info_update", "_meta":{"execution":{"version":1,"status":"running","turnId":"native-goal"}}
    })).unwrap()).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"native-goal-reply",
                "content":{"type":"text","text":"before completion; "}
            }))
            .unwrap(),
        )
        .unwrap();
    finish_prompt(&mut relay, "native-goal-prompt");
    assert!(relay.snapshot.goal.running());
    assert_eq!(relay.snapshot.execution, RelayExecutionState::Running);
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"after completion"}
    })).unwrap()).unwrap();
    relay.flush_pending_text_chunk().unwrap();
    let check = |relay: &DurableRelay| {
        assert_eq!(
            relay
                .turn_context()
                .evidence(
                    mj_core::config::HarnessKind::Codex,
                    mj_core::activity::verdict::TurnPhase::Running,
                    &Default::default(),
                    0,
                )
                .assistant_text_tail,
            "before completion; after completion"
        );
        let history = relay.snapshot.authorization_context().unwrap();
        let reply = history.messages.last().unwrap();
        assert_eq!(reply.id, "native-goal-reply");
        assert_eq!(reply.text, "before completion; after completion");
    };
    check(&relay);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "native-acp-completion-reopen").unwrap();
    check(&relay);
}

// Hard-won: ddbed432e: an unlabelled response appended to the elicitation's answered question.
#[test]
fn answered_elicitation_starts_a_new_auxiliary_reply_before_unlabelled_chunks() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "elicitation-answer").unwrap();
    submit_relay(
        &mut relay,
        "elicitation-prompt",
        prompt("continue the task"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate":"agent_message_chunk", "messageId":"question-message",
                "content":{"type":"text","text":"Which option?"}
            }))
            .unwrap(),
        )
        .unwrap();
    let question = mj_core::elicitation::ElicitationRequest::from_acp_params("option-question", serde_json::json!({
        "mode":"form", "sessionId":SESSION, "message":"Which option?", "requestedSchema":{"type":"object","properties":{}}
    })).unwrap();
    relay
        .record_observation(RelayObservation::ElicitationRequested { request: question })
        .unwrap();
    relay
        .record_observation(RelayObservation::ElicitationResolved {
            elicitation_id: "option-question".into(),
            action: "accept".into(),
            reply: Some("implement".into()),
            answers: None,
            permission_decision: None,
        })
        .unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"Implementing the selected option."}
    })).unwrap()).unwrap();
    relay.flush_pending_text_chunk().unwrap();
    let check = |relay: &DurableRelay| {
        assert_eq!(
            relay
                .turn_context()
                .evidence(
                    mj_core::config::HarnessKind::Codex,
                    mj_core::activity::verdict::TurnPhase::Running,
                    &Default::default(),
                    0,
                )
                .assistant_text_tail,
            "Implementing the selected option."
        )
    };
    check(&relay);
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "elicitation-answer-reopen").unwrap();
    check(&relay);
}

#[test]
fn checkpoint_native_use_returns_worker_evidence_at_cut_and_refuses_off_cut() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "native-use-cut").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native-cut-1".into(),
            native_continuity_lost: false,
            resumed: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let context = "escaped \"hidden\" notes\n".repeat(4096);
    assert!(context.len() > 64 * 1024);
    relay.install_prompt_context(context.clone()).unwrap();
    let barrier_id = "barrier-native-use".to_owned();
    let cut = ready_checkpoint(&mut relay, &barrier_id);
    let envelope = |request_id: &str, request: RelayRequest| RelayRequestEnvelope {
        request_id: request_id.into(),
        protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
        request,
    };
    let response = relay.handle(envelope(
        "read-native-use",
        RelayRequest::ReadCheckpointNativeUse {
            barrier_command_id: barrier_id.clone(),
            cut: cut.clone(),
            pending_context_offset: None,
        },
    ));
    match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::CheckpointNativeUse {
                    native_use_evidence,
                    pending_prompt_context,
                    next_context_offset,
                },
        } => {
            let evidence = native_use_evidence.expect("worker owns native-use evidence");
            assert_eq!(evidence.version, 1);
            assert_eq!(evidence.native_session_id, "native-cut-1");
            assert_eq!(evidence.usage, NativeSessionUse::Unused);
            assert_eq!(pending_prompt_context.as_deref(), Some(context.as_str()));
            assert_eq!(next_context_offset, None);
        }
        other => panic!("unexpected response: {other:?}"),
    }

    // Wrong barrier ID is refused.
    let refused = relay.handle(envelope(
        "read-native-use-refused",
        RelayRequest::ReadCheckpointNativeUse {
            barrier_command_id: "other-barrier".into(),
            cut: cut.clone(),
            pending_context_offset: None,
        },
    ));
    assert!(matches!(refused.body, RelayResponseBody::Error { .. }));

    let refused = relay.handle(envelope(
        "invalid-offset",
        RelayRequest::ReadCheckpointNativeUse {
            barrier_command_id: barrier_id.clone(),
            cut: cut.clone(),
            pending_context_offset: Some(context.len() as u64 + 1),
        },
    ));
    assert!(
        matches!(refused.body, RelayResponseBody::Error { error } if error.code == RelayErrorCode::InvalidRequest)
    );

    // Native-use evidence also changes without a journal event.
    relay.mark_native_session_used().unwrap();
    let refused = relay.handle(envelope(
        "evidence-changed",
        RelayRequest::ReadCheckpointNativeUse {
            barrier_command_id: barrier_id,
            cut,
            pending_context_offset: None,
        },
    ));
    assert!(matches!(refused.body, RelayResponseBody::Error { .. }));

    // A checkpoint-only worker first recovers an interrupted in-flight
    // prompt, detaching its context before it can make a fresh cut.
    let recovered_root = tempfile::tempdir().unwrap();
    let mut source = DurableRelay::open(recovered_root.path(), SESSION, "source").unwrap();
    source
        .install_prompt_context("interrupted handoff".into())
        .unwrap();
    submit_relay(&mut source, "interrupted-prompt", prompt("start"));
    assert_eq!(
        source.claim_pending_commands(true).unwrap()[0]
            .hidden_prompt_context
            .as_deref(),
        Some("interrupted handoff")
    );
    drop(source);
    let mut recovered =
        DurableRelay::open_for_checkpoint(recovered_root.path(), SESSION, "checkpoint-only")
            .unwrap();
    assert!(recovered.snapshot.pending_prompt_context.is_none());
    assert!(
        recovered
            .snapshot
            .frozen_prompt_contexts
            .values()
            .any(|text| text == "interrupted handoff")
    );
    submit_relay(
        &mut recovered,
        "recovered-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    recovered.dispatch_checkpoint_only().unwrap();
    let recovered_cut = recovered.operational_state().checkpoint_ready.unwrap();
    let response = recovered.handle(envelope(
        "read-recovered-context",
        RelayRequest::ReadCheckpointNativeUse {
            barrier_command_id: "recovered-barrier".into(),
            cut: recovered_cut,
            pending_context_offset: None,
        },
    ));
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::CheckpointNativeUse {
                pending_prompt_context: None,
                ..
            }
        }
    ));
    let response = recovered.handle(envelope(
        "read-recovered-frozen-context",
        RelayRequest::ReadCheckpointQuotaInput {
            barrier_command_id: "recovered-barrier".into(),
            cut: recovered.operational_state().checkpoint_ready.unwrap(),
            offset: 0,
        },
    ));
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::CheckpointQuotaInput {
                page,
                next_offset: None,
            },
    } = response.body
    else {
        panic!("missing frozen context page")
    };
    let input: mj_core::archive::CanonicalQuotaInput = serde_json::from_str(&page).unwrap();
    assert!(
        input
            .frozen_prompt_contexts
            .values()
            .any(|text| text == "interrupted handoff")
    );
}

#[test]
fn restored_schema_15_seed_preserves_load_before_replace_and_used_or_unknown_evidence() {
    // 1. Unused evidence restored into a fresh relay (native_session_id == None)
    //    must return LoadBeforeReplace, and opening a replacement fresh ID must
    //    record replaced_unused_native_session_id and reset evidence to the fresh ID.
    let temp = tempfile::tempdir().unwrap();
    let unused_seed = mj_core::relay::RestoredRelaySeed {
        uncertain_steering: None,
        pending_prompt_context: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 4,
        event_frontier_digest: "a".repeat(64),
        queued_prompts: Vec::new(),
        accepted_config: Default::default(),
        native_session_unused: true,
        mailbox: None,
        native_use_evidence: Some(mj_core::relay::NativeSessionUseEvidence {
            version: 1,
            native_session_id: "archived-unused".into(),
            opened_ordinal: Some(2),
            usage: NativeSessionUse::Unused,
        }),
    };
    std::fs::write(
        mj_core::relay::restored_relay_seed_path(temp.path()),
        serde_json::to_vec(&unused_seed).unwrap(),
    )
    .unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "restore-unused-evidence").unwrap();
    assert_eq!(relay.operational_state().native_session_id, None);
    assert_eq!(
        relay.native_session_history(),
        NativeSessionHistory::LoadBeforeReplace
    );
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "fresh-replacement".into(),
            native_continuity_lost: false,
            resumed: false,
            replaced_unused_native_session_id: Some("archived-unused".into()),
        })
        .unwrap();
    assert_eq!(
        relay
            .operational_state()
            .replaced_unused_native_session_id
            .as_deref(),
        Some("archived-unused")
    );
    let fresh_evidence = relay.snapshot.native_use_evidence.as_ref().unwrap();
    assert_eq!(fresh_evidence.native_session_id, "fresh-replacement");
    assert_eq!(fresh_evidence.usage, NativeSessionUse::Unused);

    // 2. Unknown or Used evidence restored into a fresh relay must return
    //    MayHaveHistory and preserve Unknown / Used when the archived ID opens.
    for usage in [NativeSessionUse::Unknown, NativeSessionUse::Used] {
        let dir = tempfile::tempdir().unwrap();
        let seed = mj_core::relay::RestoredRelaySeed {
            uncertain_steering: None,
            pending_prompt_context: None,
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            event_frontier: 4,
            event_frontier_digest: "a".repeat(64),
            queued_prompts: Vec::new(),
            accepted_config: Default::default(),
            native_session_unused: false,
            mailbox: None,
            native_use_evidence: Some(mj_core::relay::NativeSessionUseEvidence {
                version: 1,
                native_session_id: "archived-id".into(),
                opened_ordinal: Some(2),
                usage,
            }),
        };
        std::fs::write(
            mj_core::relay::restored_relay_seed_path(dir.path()),
            serde_json::to_vec(&seed).unwrap(),
        )
        .unwrap();
        let mut relay = DurableRelay::open(dir.path(), SESSION, "restore-used-evidence").unwrap();
        assert_eq!(
            relay.native_session_history(),
            NativeSessionHistory::MayHaveHistory
        );
        relay
            .record_observation(RelayObservation::SessionOpened {
                native_session_id: "archived-id".into(),
                native_continuity_lost: false,
                resumed: false,
                replaced_unused_native_session_id: None,
            })
            .unwrap();
        let opened_evidence = relay.snapshot.native_use_evidence.as_ref().unwrap();
        assert_eq!(opened_evidence.native_session_id, "archived-id");
        assert_eq!(opened_evidence.usage, usage);
        assert_eq!(
            relay.native_session_history(),
            NativeSessionHistory::MayHaveHistory
        );
    }
}

#[test]
fn antigravity_returned_steer_allows_waking_mailbox_at_tool_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Antigravity);
    relay.set_steering_delivery_mode(HarnessKind::Antigravity, true);
    relay.set_mailbox_delivery_mode(mj_core::mailbox::MailboxDeliveryMode::ToolBoundary);
    relay.set_acp_ready(true);
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    submit_relay(&mut relay, "agy-first-prompt", prompt("initial"));
    relay.claim_pending_commands(true).unwrap();
    submit_relay(&mut relay, "agy-second-prompt", prompt("steer"));
    let steer = relay.claim_pending_commands(true).unwrap()[0]
        .command_id
        .clone();
    relay
        .record_command_completed(
            &steer,
            RelayCommandOutcome::SteeringReturned {
                queued_command_id: "agy-second-prompt".into(),
            },
        )
        .unwrap();
    submit_relay(
        &mut relay,
        "agy-remove-prompt",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: "agy-second-prompt".into(),
        },
    );
    assert!(relay.snapshot.queued_prompts.is_empty());
    let event = mj_core::mailbox::MailboxEvent {
        key: "wake".into(),
        source: "api".into(),
        wake: true,
        created_at_ms: 2,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "wake message".into(),
        },
    };
    submit_relay(
        &mut relay,
        "agy-mail-event",
        RelayCommand::DeliverMailboxEvent { event },
    );
    assert!(matches!(
        relay.drain_mailbox("PostToolBatch", None).unwrap(),
        RelayResponsePayload::MailboxDrained { count: 1, .. }
    ));
}

#[test]
fn antigravity_acp_steering_and_conversation_id_filtering() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Antigravity);
    relay.set_steering_delivery_mode(HarnessKind::Antigravity, true);
    relay.set_mailbox_delivery_mode(mj_core::mailbox::MailboxDeliveryMode::ToolBoundary);
    relay.set_acp_ready(true);
    relay.set_steering_supported(Some(true));
    let automatic = relay.effective_steering_supported() == Some(true);
    relay.set_automatic_steering(automatic);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "agy-conv-1".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();

    assert_eq!(relay.operational_state().steering_supported, Some(true));
    assert!(automatic);

    submit_relay(&mut relay, "agy-initial-prompt", prompt("initial task"));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);

    submit_relay(
        &mut relay,
        "agy-steer-prompt",
        prompt("change direction now"),
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    let steer = claimed[0].command_id.clone();
    assert_eq!(
        claimed[0]
            .steering_prompt
            .as_ref()
            .unwrap()
            .queued_command_id,
        "agy-steer-prompt"
    );
    for conversation in ["agy-subagent-99", "agy-conv-1"] {
        assert!(matches!(
            relay
                .drain_mailbox("PostToolBatch", Some(conversation))
                .unwrap(),
            RelayResponsePayload::MailboxDrained {
                lease_id: None,
                count: 0,
                ..
            }
        ));
    }
    relay
        .record_command_completed(
            &steer,
            RelayCommandOutcome::Steered {
                queued_command_id: "agy-steer-prompt".into(),
            },
        )
        .unwrap();

    // Finish turn 1 and /clear to a new native_session_id.
    finish_prompt(&mut relay, "agy-initial-prompt");
    relay.mark_native_session_used().unwrap();
    submit_relay(&mut relay, "agy-clear-context", RelayCommand::ClearContext);
    let claimed_clear = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed_clear.len(), 1);
    relay
        .record_command_completed(
            "agy-clear-context",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "agy-conv-2".into(),
                memory: None,
            },
        )
        .unwrap();

    // Queue a mailbox event in the new conversation: old conversation_id is ignored, new one drains.
    let event = mj_core::mailbox::MailboxEvent {
        key: "api:after-clear".into(),
        source: "api".into(),
        wake: false,
        created_at_ms: 2,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "post-clear mailbox note".into(),
        },
    };
    submit_relay(
        &mut relay,
        "mailbox-after-clear",
        RelayCommand::DeliverMailboxEvent { event },
    );
    let stale_drain = relay
        .drain_mailbox("PostToolBatch", Some("agy-conv-1"))
        .unwrap();
    assert!(matches!(
        stale_drain,
        RelayResponsePayload::MailboxDrained {
            lease_id: None,
            count: 0,
            ..
        }
    ));
    let fresh_drain = relay
        .drain_mailbox("PostToolBatch", Some("agy-conv-2"))
        .unwrap();
    assert!(matches!(
        fresh_drain,
        RelayResponsePayload::MailboxDrained {
            lease_id: Some(_),
            text: Some(ref t),
            count: 1,
            ..
        } if t.contains("post-clear mailbox note")
    ));
}

#[test]
fn submit_peer_mailbox_admission_ordering_and_deduplication() {
    use mj_core::mailbox::{MailboxDeliveryMode, mailbox_command_id};
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_mailbox_delivery_mode(MailboxDeliveryMode::TurnBoundary);
    let first = mailbox_fixture_event("peer-first", false);
    let first_id = mailbox_command_id(&first.key);
    let missing = relay
        .submit_peer_mailbox(&first_id, first.clone(), &["earlier".into()])
        .unwrap()
        .unwrap_err();
    assert!(missing.retryable);
    submit_relay(
        &mut relay,
        "predecessor",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("earlier", false),
        },
    );
    let accepted = relay
        .submit_peer_mailbox(&first_id, first.clone(), &["earlier".into()])
        .unwrap()
        .unwrap();
    let RelayResponsePayload::PeerMailboxAccepted {
        ordinal,
        mailbox_delivery,
        ..
    } = accepted
    else {
        panic!("peer response")
    };
    assert_eq!(mailbox_delivery, Some(MailboxDeliveryMode::TurnBoundary));
    assert!(
        matches!(relay.submit_peer_mailbox(&first_id, first, &[]).unwrap().unwrap(), RelayResponsePayload::PeerMailboxAccepted { ordinal: retry, .. } if retry == ordinal)
    );
    assert_eq!(drain_mailbox_for_test(&mut relay, "drain-predecessor").1, 2);
    assert!(
        relay
            .submit_peer_mailbox(
                &mailbox_command_id("peer-next"),
                mailbox_fixture_event("peer-next", false),
                &["earlier".into()]
            )
            .unwrap()
            .is_ok()
    );
    for execution in [RelayExecutionState::Closing, RelayExecutionState::Closed] {
        relay.snapshot.execution = execution;
        assert!(
            !relay
                .submit_peer_mailbox("peer-closed", mailbox_fixture_event("closed", false), &[])
                .unwrap()
                .unwrap_err()
                .retryable
        );
    }
    relay.snapshot.execution = RelayExecutionState::Idle;
    relay.checkpoint_only = true;
    assert!(
        !relay
            .submit_peer_mailbox(
                "peer-checkpoint-only",
                mailbox_fixture_event("checkpoint-only", false),
                &[]
            )
            .unwrap()
            .unwrap_err()
            .retryable
    );
    relay.checkpoint_only = false;
    relay.snapshot.checkpoint_barrier = Some("barrier".into());
    assert!(
        relay
            .submit_peer_mailbox("peer-held", mailbox_fixture_event("held", false), &[])
            .unwrap()
            .unwrap_err()
            .retryable
    );
    relay.snapshot.checkpoint_barrier = None;
    relay.snapshot.in_place_move_hold = Some(InPlaceMoveHold {
        operation_id: "move".into(),
        captured_pending_command_ids: vec![],
        reload_phase: None,
        harness_restarted: false,
    });
    assert!(
        relay
            .submit_peer_mailbox("peer-moving", mailbox_fixture_event("moving", false), &[])
            .unwrap()
            .unwrap_err()
            .retryable
    );
    relay.snapshot.in_place_move_hold = None;
    relay.snapshot.execution = RelayExecutionState::Running;
    assert!(
        relay
            .submit_peer_mailbox("peer-running", mailbox_fixture_event("running", false), &[])
            .unwrap()
            .is_ok()
    );
}

#[test]
fn submit_peer_mailbox_snapshot_migration_and_local_records_replay() {
    use mj_core::subagent::{LocalFinishReceipt, SubagentFinishIdentity, SubagentHandback};
    let root = tempfile::tempdir().unwrap();
    let relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    let mut old = relay.snapshot.clone();
    old.format_version = mj_core::relay::RELAY_STATE_VERSION - 1;
    drop(relay);
    super::test_support::persist_relay_snapshot(root.path(), &old).unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "new").unwrap();
    assert!(
        !relay.snapshot.review_open
            && relay.snapshot.recorded_handbacks.is_empty()
            && relay.snapshot.locally_reported_finishes.is_empty()
    );
    submit_relay(
        &mut relay,
        "review-open",
        RelayCommand::SetReviewOpen { open: true },
    );
    for n in 0..33 {
        submit_relay(
            &mut relay,
            &format!("handback-{n}"),
            RelayCommand::RecordLocalHandback {
                handback: SubagentHandback {
                    command_id: format!("turn-{n}"),
                    message: format!("report-{n}"),
                    recorded_at_ms: n,
                },
            },
        );
        submit_relay(
            &mut relay,
            &format!("finish-{n}"),
            RelayCommand::RecordLocalFinish {
                receipt: LocalFinishReceipt {
                    parent_accepted_ordinal: None,
                    completed_ordinal: n as u64,
                    command_id: format!("turn-{n}"),
                    event_key: format!("key-{n}"),
                    identity: SubagentFinishIdentity::Turn {
                        start_position: n as u64,
                        completed_ordinal: n as u64,
                        state: "completed".into(),
                    },
                },
            },
        );
    }
    let mut last = relay.snapshot.recorded_handbacks.last().unwrap().clone();
    last.command_id = mj_core::continuation::restart_continuation_id(&last.command_id);
    submit_relay(
        &mut relay,
        "duplicate-handback",
        RelayCommand::RecordLocalHandback { handback: last },
    );
    let last = relay
        .snapshot
        .locally_reported_finishes
        .last()
        .unwrap()
        .clone();
    submit_relay(
        &mut relay,
        "duplicate-finish",
        RelayCommand::RecordLocalFinish { receipt: last },
    );
    assert_eq!(relay.snapshot.recorded_handbacks.len(), 32);
    assert_eq!(relay.snapshot.recorded_handbacks[0].command_id, "turn-1");
    assert_eq!(relay.snapshot.locally_reported_finishes.len(), 32);
    assert_eq!(
        relay.snapshot.locally_reported_finishes[0].completed_ordinal,
        1
    );
    let expected = relay.snapshot.operational_state();
    drop(relay);
    let reloaded = DurableRelay::open(root.path(), SESSION, "reload").unwrap();
    assert_eq!(reloaded.snapshot.operational_state(), expected);
    drop(reloaded);
    std::fs::remove_file(root.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap();
    let replayed = DurableRelay::open(root.path(), SESSION, "replay").unwrap();
    let actual = replayed.snapshot.operational_state();
    assert_eq!(actual.review_open, expected.review_open);
    assert_eq!(actual.recorded_handbacks, expected.recorded_handbacks);
    assert_eq!(
        actual.locally_reported_finishes,
        expected.locally_reported_finishes
    );
    let mut future = replayed.snapshot.clone();
    future.format_version = RELAY_STATE_VERSION + 1;
    drop(replayed);
    super::test_support::persist_relay_snapshot(root.path(), &future).unwrap();
    let error = DurableRelay::open(root.path(), SESSION, "older")
        .err()
        .unwrap();
    assert!(error.to_string().contains("newer than supported"));
}

/// A sender that lost the target's acknowledgement resubmits the same
/// command ID. The retry must be accepted even after the target entered a
/// checkpoint barrier, an in-place-move hold, or closing: an earlier accepted
/// delivery is already durable, and refusing it would let the sender withdraw
/// and double-deliver on the next daemon pass.
#[test]
fn submit_peer_mailbox_lost_ack_retry_is_accepted_across_barriers() {
    use mj_core::mailbox::mailbox_command_id;
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    let event = mailbox_fixture_event("lost-ack", true);
    let command_id = mailbox_command_id(&event.key);
    let RelayResponsePayload::PeerMailboxAccepted { ordinal, .. } = relay
        .submit_peer_mailbox(&command_id, event.clone(), &[])
        .unwrap()
        .unwrap()
    else {
        panic!("first submission must be accepted")
    };
    let retry = |relay: &mut DurableRelay| match relay
        .submit_peer_mailbox(&command_id, event.clone(), &[])
        .unwrap()
        .unwrap()
    {
        RelayResponsePayload::PeerMailboxAccepted {
            ordinal: retried, ..
        } => assert_eq!(retried, ordinal),
        response => panic!("a lost-ACK retry must be accepted, got {response:?}"),
    };
    relay.snapshot.checkpoint_barrier = Some("barrier".into());
    retry(&mut relay);
    relay.snapshot.checkpoint_barrier = None;
    relay.snapshot.in_place_move_hold = Some(InPlaceMoveHold {
        operation_id: "move".into(),
        captured_pending_command_ids: vec![],
        reload_phase: None,
        harness_restarted: false,
    });
    retry(&mut relay);
    relay.snapshot.in_place_move_hold = None;
    relay.snapshot.execution = RelayExecutionState::Closing;
    relay.checkpoint_only = true;
    retry(&mut relay);
}

#[test]
fn submit_peer_mailbox_concurrent_retries_wake_idle_worker_once() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let relay = Arc::new(Mutex::new(relay));
    let event = mailbox_fixture_event("concurrent-peer", true);
    let id = mj_core::mailbox::mailbox_command_id(&event.key);
    let barrier = Arc::new(std::sync::Barrier::new(3));
    let threads: Vec<_> = (0..2)
        .map(|_| {
            let relay = relay.clone();
            let event = event.clone();
            let id = id.clone();
            let barrier = barrier.clone();
            std::thread::spawn(move || {
                barrier.wait();
                relay
                    .lock()
                    .unwrap()
                    .submit_peer_mailbox(&id, event, &[])
                    .unwrap()
                    .unwrap()
            })
        })
        .collect();
    barrier.wait();
    let ordinals: Vec<_> = threads
        .into_iter()
        .map(|thread| match thread.join().unwrap() {
            RelayResponsePayload::PeerMailboxAccepted { ordinal, .. } => ordinal,
            response => panic!("unexpected response {response:?}"),
        })
        .collect();
    assert_eq!(ordinals[0], ordinals[1]);
    let mut relay = relay.lock().unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert!(
        matches!(&claimed[0].command, RelayCommand::MailboxWake { events } if events == &[event])
    );
}

#[test]
fn submit_peer_mailbox_rejects_pending_context_clear() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = clearable_relay(root.path());
    submit_relay(&mut relay, "clear-peer-test", RelayCommand::ClearContext);
    let error = relay
        .submit_peer_mailbox(
            "after-clear",
            mailbox_fixture_event("after-clear", false),
            &[],
        )
        .unwrap()
        .unwrap_err();
    assert_eq!(error.code, RelayErrorCode::InvalidState);
    assert!(!error.retryable);
}

#[test]
fn claude_and_codex_drain_mailbox_performs_zero_disk_writes() {
    for hook in ["PostToolBatch", "PostToolUse"] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        relay.set_mailbox_delivery_mode(mj_core::mailbox::MailboxDeliveryMode::ToolBoundary);
        for populated in [false, true] {
            if populated {
                submit_relay(
                    &mut relay,
                    "zero-io-deliver",
                    RelayCommand::DeliverMailboxEvent {
                        event: mailbox_fixture_event("zero-io", false),
                    },
                );
            }
            let path = temp
                .path()
                .join(RELAY_JOURNAL_DIR)
                .join(RELAY_ACTIVE_SEGMENT);
            let bytes = fs::metadata(&path).map_or(0, |m| m.len());
            let before = relay.timing;
            let response = relay.handle(relay_request(
                "zero-io-drain",
                RelayRequest::DrainMailbox {
                    hook_event: hook.into(),
                    conversation_id: None,
                    initial_num_steps: None,
                },
            ));
            assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
            assert_eq!(
                relay.timing.drain_mailbox_persists,
                before.drain_mailbox_persists
            );
            assert_eq!(relay.timing.journal_appends, before.journal_appends);
            assert_eq!(fs::metadata(&path).map_or(0, |m| m.len()), bytes);
        }
    }
}

#[test]
fn mailbox_lease_rejects_conflicting_journal_consumers() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let event = mailbox_fixture_event("conflicting-lease", false);
    submit_relay(
        &mut relay,
        "conflicting-event",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    let (_, _, lease_id) = request_mailbox_drain_for_test(&mut relay, "conflicting-drain");
    let ordinal = relay.snapshot.latest_ordinal;
    let result = relay.append_relay_event(
        None,
        RelayObservation::MailboxEventsDelivered {
            event_keys: vec![event.key.clone()],
            path: mj_core::mailbox::MailboxDeliveryPath::ToolHook,
            prompt_command_id: None,
            hook_event: Some("PostToolBatch".into()),
            events: vec![event],
            lease_id: None,
            steering: None,
        },
    );
    assert!(result.is_err());
    assert_eq!(relay.snapshot.latest_ordinal, ordinal);
    let leased = relay.active_hook_lease.as_ref().unwrap().events.clone();
    let result = relay.append_relay_event(
        None,
        RelayObservation::CommandQueued {
            command_id: "conflicting-wake".into(),
            command: RelayCommand::MailboxWake { events: leased },
            created_at_ms: 1,
            insert_at_front: false,
        },
    );
    assert!(result.is_err());
    assert_eq!(relay.snapshot.latest_ordinal, ordinal);
    acknowledge_mailbox_for_test(&mut relay, "conflicting-ack", &lease_id.unwrap());
}

#[test]
fn mailbox_legacy_v35_lease_delivery_replays() {
    let temp = tempfile::tempdir().unwrap();
    let event = mailbox_fixture_event("legacy-lease", false);
    {
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(
            &mut relay,
            "legacy-lease-event",
            RelayCommand::DeliverMailboxEvent {
                event: event.clone(),
            },
        );
        relay
            .append_relay_event(
                None,
                RelayObservation::MailboxHookLeaseCreated {
                    lease: mj_core::relay::MailboxHookLease {
                        lease_id: "legacy-lease-id".into(),
                        events: vec![event.clone()],
                        hook_event: "PostToolBatch".into(),
                        expires_at_ms: i64::MAX,
                        steering: None,
                    },
                },
            )
            .unwrap();
        relay
            .append_relay_event(
                None,
                RelayObservation::MailboxEventsDelivered {
                    event_keys: vec![event.key.clone()],
                    path: mj_core::mailbox::MailboxDeliveryPath::ToolHook,
                    prompt_command_id: None,
                    hook_event: Some("PostToolBatch".into()),
                    events: vec![event.clone()],
                    lease_id: Some("legacy-lease-id".into()),
                    steering: None,
                },
            )
            .unwrap();
    }
    fs::remove_file(temp.path().join(RELAY_STATE_FILE)).unwrap();
    let replayed = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert!(replayed.snapshot.pending_mailbox_events.is_empty());
    assert!(
        replayed
            .snapshot
            .delivered_mailbox_event_keys
            .contains_key(&event.key)
    );
}

#[test]
fn mailbox_live_lease_timeout_promotes_idle_wake() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(&mut relay, "lease-active", prompt("running"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    submit_relay(
        &mut relay,
        "lease-wake-event",
        RelayCommand::DeliverMailboxEvent {
            event: mailbox_fixture_event("lease-wake", true),
        },
    );
    let (_, count, _) = request_mailbox_drain_for_test(&mut relay, "lease-wake-drain");
    assert_eq!(count, 1);
    finish_prompt(&mut relay, "lease-active");
    assert!(
        relay
            .expire_mailbox_hook_lease_and_promote(i64::MAX)
            .unwrap()
    );
    assert!(
        relay
            .snapshot
            .dispatches
            .values()
            .any(|dispatch| matches!(dispatch.command, RelayCommand::MailboxWake { .. }))
    );
}

#[test]
fn checkpoint_hold_mailbox_read_keeps_live_lease_once_in_fifo_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let first = mailbox_fixture_event("checkpoint-leased", false);
    let second = mailbox_fixture_event("checkpoint-pending", false);
    submit_relay(
        &mut relay,
        "checkpoint-first",
        RelayCommand::DeliverMailboxEvent {
            event: first.clone(),
        },
    );
    assert!(
        request_mailbox_drain_for_test(&mut relay, "checkpoint-drain")
            .2
            .is_some()
    );
    submit_relay(
        &mut relay,
        "checkpoint-second",
        RelayCommand::DeliverMailboxEvent {
            event: second.clone(),
        },
    );
    let cut = ready_checkpoint(&mut relay, "mailbox-cut");
    let response = relay.handle(relay_request(
        "mailbox-read",
        RelayRequest::ReadCheckpointMailbox {
            barrier_command_id: "mailbox-cut".into(),
            cut,
        },
    ));
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::CheckpointMailbox { mailbox },
    } = response.body
    else {
        panic!("checkpoint mailbox read failed: {:?}", response.body);
    };
    assert_eq!(mailbox.pending_events, [first, second]);
}

#[test]
fn mailbox_drain_stays_empty_while_checkpoint_cut_is_ready_or_closing() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let event = mailbox_fixture_event("checkpoint-cut-drain", false);
    submit_relay(
        &mut relay,
        "checkpoint-cut-mail",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    let cut = ready_checkpoint(&mut relay, "drain-cut");

    let (_, count, lease_id) = request_mailbox_drain_for_test(&mut relay, "drain-during-cut");
    assert_eq!(count, 0);
    assert!(lease_id.is_none());
    assert!(relay.active_hook_lease.is_none());

    let mailbox_read = relay.handle(relay_request(
        "mailbox-read-after-drain",
        RelayRequest::ReadCheckpointMailbox {
            barrier_command_id: "drain-cut".into(),
            cut: cut.clone(),
        },
    ));
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::CheckpointMailbox { mailbox },
    } = mailbox_read.body
    else {
        panic!("checkpoint mailbox read failed: {:?}", mailbox_read.body);
    };
    assert_eq!(mailbox.pending_events, std::slice::from_ref(&event));

    submit_relay(
        &mut relay,
        "close-at-cut",
        RelayCommand::Close {
            barrier_command_id: "drain-cut".into(),
            expected: cut,
        },
    );
    let (_, closing_count, closing_lease) =
        request_mailbox_drain_for_test(&mut relay, "drain-during-close");
    assert_eq!(closing_count, 0);
    assert!(closing_lease.is_none());
    assert!(relay.active_hook_lease.is_none());

    // Releasing a barrier restores normal hook draining without losing events.
    let temp_release = tempfile::tempdir().unwrap();
    let mut release_relay = DurableRelay::open(temp_release.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut release_relay,
        "release-cut-mail",
        RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
    );
    let _ = ready_checkpoint(&mut release_relay, "release-cut");
    assert_eq!(
        request_mailbox_drain_for_test(&mut release_relay, "drain-before-release").1,
        0
    );
    submit_relay(
        &mut release_relay,
        "release-cut-cmd",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "release-cut".into(),
        },
    );
    let (_, after_count, after_lease) =
        request_mailbox_drain_for_test(&mut release_relay, "drain-after-release");
    assert_eq!(after_count, 1);
    assert!(after_lease.is_some());

    // Once a ready cut has been invalidated (for example by an Antigravity
    // PreInvocation opening an autonomous turn, or by spoiling the cut), a
    // remaining checkpoint_ready_through must not suppress mailbox delivery.
    let temp_agy = tempfile::tempdir().unwrap();
    let mut agy_relay = DurableRelay::open(temp_agy.path(), SESSION, "test").unwrap();
    agy_relay.set_harness_turn_policy(HarnessTurnPolicy::Antigravity);
    agy_relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "agy-cut-conv".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    submit_relay(
        &mut agy_relay,
        "agy-cut-mail",
        RelayCommand::DeliverMailboxEvent { event },
    );
    let _ = ready_checkpoint(&mut agy_relay, "agy-cut-barrier");
    assert!(agy_relay.snapshot.checkpoint_ready_through.is_some());
    let agy_drain = agy_relay
        .drain_mailbox("PostToolBatch", Some("agy-cut-conv"))
        .unwrap();
    assert!(
        matches!(
            agy_drain,
            RelayResponsePayload::MailboxDrained {
                lease_id: Some(_),
                count: 1,
                ..
            }
        ),
        "Antigravity PreInvocation that opens a turn must drain pending mail once the cut moves: {agy_drain:?}"
    );
    assert!(agy_relay.snapshot.checkpoint_ready_through.is_some());
}

#[test]
fn ack_mailbox_releases_active_lease_only_after_journal_commit() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let first = mailbox_fixture_event("ack-commit-first", false);
    submit_relay(
        &mut relay,
        "ack-commit-mail-1",
        RelayCommand::DeliverMailboxEvent {
            event: first.clone(),
        },
    );
    let (_, count, lease_id) = request_mailbox_drain_for_test(&mut relay, "ack-commit-drain-1");
    assert_eq!(count, 1);
    let lease_id = lease_id.expect("lease created");

    // Pre-commit journal write failure preserves the lease so retry works.
    relay.inject_commit_write_fault();
    let pre_commit_fail = relay.handle(relay_request(
        "ack-pre-commit-fail",
        RelayRequest::AckMailbox {
            lease_id: lease_id.clone(),
        },
    ));
    assert!(matches!(
        pre_commit_fail.body,
        RelayResponseBody::Error { .. }
    ));
    assert!(relay.active_hook_lease.is_some());
    assert_eq!(
        relay.snapshot.pending_mailbox_events,
        std::slice::from_ref(&first)
    );

    // A retry commits delivery and releases the lease.
    let committed = relay.handle(relay_request(
        "ack-retry",
        RelayRequest::AckMailbox { lease_id },
    ));
    assert!(matches!(committed.body, RelayResponseBody::Ok { .. }));
    assert!(relay.snapshot.pending_mailbox_events.is_empty());
    assert!(relay.active_hook_lease.is_none());

    let second = mailbox_fixture_event("ack-commit-second", false);
    submit_relay(
        &mut relay,
        "ack-commit-mail-2",
        RelayCommand::DeliverMailboxEvent { event: second },
    );
    let (_, next_count, next_lease) =
        request_mailbox_drain_for_test(&mut relay, "ack-commit-drain-2");
    assert_eq!(next_count, 1);
    assert!(next_lease.is_some());
}

fn ready_suspend_relay(path: &std::path::Path) -> DurableRelay {
    let mut relay = DurableRelay::open(path, SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(HarnessKind::Claude);
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_eq!(relay.operational_state().acp_ready, Some(true));
    relay
}

// Hard-won: #1765: a monitor exit must not leave a gap before its wake is durable.
#[test]
fn reserve_suspend_monitor_exit_has_no_unprotected_gap() {
    use mj_core::relay::SuspendBusyReason;
    let temp = tempfile::tempdir().unwrap();
    let mut relay = ready_suspend_relay(temp.path());
    relay
        .register_monitor("monitor".into(), "watching".into())
        .unwrap();
    assert!(matches!(
        relay.suspend_busy_reason(None),
        Some(SuspendBusyReason::LiveMonitor { count: 1, .. })
    ));
    let upgrade = relay.handle(relay_request(
        "idle",
        RelayRequest::ReserveIdle {
            command_id: "upgrade".into(),
        },
    ));
    assert!(matches!(
        upgrade.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::IdleReservation { ordinal: None }
        }
    ));
    relay.snapshot.checkpoint_barrier = Some("barrier".into());
    assert!(
        !relay
            .register_monitor("other".into(), "other".into())
            .unwrap()
    );
    assert_eq!(
        relay
            .finish_monitor_with_wake("monitor", "done".into())
            .unwrap(),
        MonitorFinishOutcome::Retry
    );
    assert!(relay.active_monitors.contains_key("monitor"));
    relay.snapshot.checkpoint_barrier = None;
    // Hold mailbox dispatch so the durable wake remains pending for inspection.
    relay.active_hook_lease = Some(MailboxHookLease {
        lease_id: "existing-lease".into(),
        events: vec![],
        hook_event: "test".into(),
        expires_at_ms: i64::MAX,
        steering: None,
    });
    assert_eq!(
        relay
            .finish_monitor_with_wake("monitor", "done".into())
            .unwrap(),
        MonitorFinishOutcome::Delivered
    );
    assert!(!relay.cancel_monitor("monitor"));
    relay.active_hook_lease = None;
    assert!(
        matches!(
            relay.suspend_busy_reason(None),
            Some(SuspendBusyReason::UndeliveredMailbox { count: 1, .. })
        ),
        "state: {:#?}",
        relay.operational_state()
    );
}

#[test]
fn reserve_suspend_cancelled_monitor_suppresses_retried_wake() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = ready_suspend_relay(temp.path());
    assert!(
        relay
            .register_monitor("monitor".into(), "watching".into())
            .unwrap()
    );
    relay.snapshot.checkpoint_barrier = Some("barrier".into());
    assert_eq!(
        relay
            .finish_monitor_with_wake("monitor", "done".into())
            .unwrap(),
        MonitorFinishOutcome::Retry
    );
    // Cancelling under the relay lock keeps the monitor registered until exit
    // while preventing retried stdout or completion wakes once the barrier clears.
    assert!(relay.cancel_monitor("monitor"));
    assert!(relay.active_monitors.contains_key("monitor"));
    relay.snapshot.checkpoint_barrier = None;
    assert_eq!(
        relay
            .deliver_monitor_output_wake("monitor", "monitor-out", "line".into())
            .unwrap(),
        MonitorFinishOutcome::Cancelled
    );
    assert_eq!(
        relay
            .finish_monitor_with_wake("monitor", "done".into())
            .unwrap(),
        MonitorFinishOutcome::Cancelled
    );
    assert!(!relay.active_monitors.contains_key("monitor"));
    assert_eq!(relay.suspend_busy_reason(None), None);
}

// Hard-won: #1765: checkpoint-only workers must accept idle suspension while refusing queued work.
#[test]
fn reserve_suspend_checkpoint_only_accepts_idle_and_refuses_queued_work() {
    for kimi in [false, true] {
        for queued in [false, true] {
            let temp = tempfile::tempdir().unwrap();
            let mut relay = ready_suspend_relay(temp.path());
            if kimi {
                relay.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
                relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
                relay.set_turn_verdict_harness(HarnessKind::Kimi);
                assert_eq!(relay.operational_state().background_work_known, Some(false));
            }
            relay.checkpoint_only = true;
            relay.set_acp_ready(false);
            if queued {
                relay.snapshot.queued_prompts.push(QueuedRelayPrompt {
                    command_id: "queued".into(),
                    created_at_ms: 1,
                });
            }
            let response = relay.handle(relay_request(
                "reserve",
                RelayRequest::ReserveSuspendIdle {
                    command_id: "suspend-command".into(),
                },
            ));
            assert!(
                matches!(
                    response.body,
                    RelayResponseBody::Ok {
                        payload: RelayResponsePayload::SuspendReservation {
                            ordinal: Some(_),
                            refused: None
                        }
                    }
                ) && !queued
                    || matches!(
                        response.body,
                        RelayResponseBody::Ok {
                            payload: RelayResponsePayload::SuspendReservation {
                                ordinal: None,
                                refused: Some(
                                    mj_core::relay::SuspendBusyReason::QueuedPrompts { .. }
                                )
                            }
                        }
                    ) && queued,
                "kimi={kimi} queued={queued}: {response:?}"
            );
        }
    }
}

// Hard-won: #1765: an idle suspend reservation must be idempotent and hold the barrier.
#[test]
fn reserve_suspend_idle_is_idempotent() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = ready_suspend_relay(temp.path());
    assert!(relay.operational_state().clear_context);
    let request = RelayRequest::ReserveSuspendIdle {
        command_id: "suspend-command".into(),
    };
    let response = relay.handle(relay_request("first", request.clone()));
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::SuspendReservation {
                ordinal: Some(first),
                refused: None,
            },
    } = response.body
    else {
        panic!("{response:?}")
    };
    assert!(
        !relay
            .register_monitor("late-monitor".into(), "late".into())
            .unwrap()
    );
    assert!(
        relay
            .deliver_agent_wake("test", "late-wake", "late".into())
            .is_err()
    );
    let response = relay.handle(relay_request("second", request.clone()));
    assert!(
        matches!(response.body, RelayResponseBody::Ok { payload: RelayResponsePayload::SuspendReservation { ordinal: Some(ordinal), refused: None } } if ordinal == first)
    );
    relay.claim_pending_commands(true).unwrap();
    relay.record_checkpoint_ready("suspend-command").unwrap();
    let response = relay.handle(relay_request("third", request));
    assert!(
        matches!(response.body, RelayResponseBody::Ok { payload: RelayResponsePayload::SuspendReservation { ordinal: Some(ordinal), refused: None } } if ordinal == first)
    );
    assert_eq!(
        relay.snapshot.checkpoint_barrier.as_deref(),
        Some("suspend-command")
    );
    relay
        .cancel_checkpoint_barrier_on_disconnect("suspend-command")
        .unwrap();
    assert!(relay.snapshot.checkpoint_barrier.is_none());
}

#[test]
fn reserve_suspend_recheck_rejects_spoiled_or_cancelled_cut() {
    use mj_core::relay::SuspendBusyReason as R;
    for case in 0..3 {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = ready_suspend_relay(temp.path());
        let request = RelayRequest::ReserveSuspendIdle {
            command_id: "reservation".into(),
        };
        relay.handle(relay_request("first", request.clone()));
        relay.claim_pending_commands(true).unwrap();
        relay.record_checkpoint_ready("reservation").unwrap();
        match case {
            0 => relay.end_checkpoint_hold().unwrap(),
            1 => relay.spoil_checkpoint_cut().unwrap(),
            _ => {
                relay
                    .cancel_checkpoint_barrier_on_disconnect("reservation")
                    .unwrap();
            }
        }
        let response = relay.handle(relay_request("again", request));
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::SuspendReservation {
                    ordinal: None,
                    refused: Some(reason),
                },
        } = response.body
        else {
            panic!("{response:?}")
        };
        assert!(
            match case {
                0 =>
                    matches!(reason, R::RunningOrStartingTurn { detail: Some(ref d) } if d == "relay state changed while suspend was checking the session"),
                1 => matches!(reason, R::BackgroundTask { .. }),
                _ =>
                    matches!(reason, R::ActiveCheckpointBarrier { detail: Some(ref d) } if d == "this suspend reservation was already cancelled or released; a new mj suspend starts a fresh request"),
            },
            "{reason:?}"
        );
    }
}

#[test]
fn reserve_suspend_recheck_refuses_buffered_turn_before_barrier_ready() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = ready_suspend_relay(temp.path());
    let request = RelayRequest::ReserveSuspendIdle {
        command_id: "suspend-command".into(),
    };
    let first = relay.handle(relay_request("first", request.clone()));
    assert!(matches!(
        first.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::SuspendReservation {
                ordinal: Some(_),
                ..
            }
        }
    ));
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    let second = relay.handle(relay_request("second", request));
    assert!(matches!(
        second.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::SuspendReservation {
                ordinal: None,
                refused: Some(mj_core::relay::SuspendBusyReason::RunningOrStartingTurn {
                    detail: Some(_)
                })
            }
        }
    ));
}

// Hard-won: #1846: idle sessions refused suspend while the last turn's assessment stayed Pending or Failed.
#[test]
fn reserve_suspend_accepts_an_idle_session_with_an_unclassified_assessment() {
    use mj_core::assessment::Status;
    for failed in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = ready_suspend_relay(temp.path());
        submit_relay(&mut relay, "user-turn", prompt("Do the work."));
        relay.claim_pending_commands(true).unwrap();
        finish_prompt(&mut relay, "user-turn");
        relay.prepare_pending_assessment().unwrap();
        if failed {
            let (revision, _, _) = relay.pending_replied_verdict().unwrap();
            relay
                .fail_turn_assessment(revision, "classifier_error")
                .unwrap();
        }
        let expected = if failed {
            Status::Failed
        } else {
            Status::Pending
        };
        assert_eq!(relay.snapshot.assessment.as_ref().unwrap().status, expected);
        assert!(relay.operational_state().retry_assessment_pending);

        let response = relay.handle(relay_request(
            "reserve",
            RelayRequest::ReserveSuspendIdle {
                command_id: "suspend-command".into(),
            },
        ));
        assert!(
            matches!(
                response.body,
                RelayResponseBody::Ok {
                    payload: RelayResponsePayload::SuspendReservation {
                        ordinal: Some(_),
                        refused: None
                    }
                }
            ),
            "failed={failed}: {response:?}"
        );
        // The assessment stays in the durable snapshot for the resumed worker.
        assert_eq!(relay.snapshot.assessment.as_ref().unwrap().status, expected);
        drop(relay);
        let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        assert_eq!(relay.snapshot.assessment.as_ref().unwrap().status, expected);
    }
}

// Hard-won: #1765: suspend must refuse work instead of interrupting it.
#[test]
fn reserve_suspend_refuses_each_busy_state_without_mutation() {
    use mj_core::relay::SuspendBusyReason as R;
    for case in 0..11 {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = ready_suspend_relay(temp.path());
        match case {
            0 => relay.snapshot.execution = RelayExecutionState::Running,
            1 => {
                relay
                    .agent_terminal_started(ActiveAgentTerminal {
                        terminal_id: "terminal".into(),
                        command: "sleep".into(),
                        started_at_ms: 1,
                    })
                    .unwrap();
            }
            2 => relay.set_background_work_policy(BackgroundWorkPolicy::KimiTasks),
            3 => {
                relay.snapshot.queued_prompts.push(QueuedRelayPrompt {
                    command_id: "prompt-command".into(),
                    created_at_ms: 1,
                });
            }
            4 => {
                submit_relay(
                    &mut relay,
                    "mailbox-event-command",
                    RelayCommand::DeliverMailboxEvent {
                        event: mailbox_fixture_event("pending-key", false),
                    },
                );
            }
            5 => {
                relay.reviewer_admissions.insert(1, "review".into());
            }
            6 => relay.set_acp_ready(false),
            7 => relay.snapshot.review_open = true,
            8 => {
                relay.active_hook_lease = Some(MailboxHookLease {
                    lease_id: "lease".into(),
                    events: vec![mailbox_fixture_event("leased-key", true)],
                    hook_event: "test".into(),
                    expires_at_ms: i64::MAX,
                    steering: None,
                })
            }
            9 => relay.task_settled_at_ms = Some(epoch_millis()),
            10 => relay.set_turn_verdict_harness(HarnessKind::Codex),
            _ => unreachable!(),
        }
        let before = relay.operational_state().latest_ordinal;
        let response = relay.handle(relay_request(
            "reserve",
            RelayRequest::ReserveSuspendIdle {
                command_id: "suspend-command".into(),
            },
        ));
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::SuspendReservation {
                    ordinal: None,
                    refused: Some(reason),
                },
        } = response.body
        else {
            panic!("{response:?}")
        };
        assert!(
            match case {
                0 =>
                    matches!(reason, R::RunningOrStartingTurn { detail: Some(ref d) } if d == "execution is not idle"),
                1 => matches!(reason, R::BackgroundTask { .. }),
                2 => matches!(reason, R::UnknownBackgroundWork { detail: Some(_) }),
                3 => matches!(reason, R::QueuedPrompts { .. }),
                4 => matches!(reason, R::UndeliveredMailbox { .. }),
                5 | 7 => matches!(reason, R::ReviewInProgress { .. }),
                6 | 9 => matches!(reason, R::RunningOrStartingTurn { detail: Some(_) }),
                8 => matches!(reason, R::UndeliveredMailbox { count: 1, .. }),
                10 => matches!(reason, R::UnknownBackgroundWork { detail: Some(_) }),
                _ => unreachable!(),
            },
            "case {case}: {reason:?}, state: {:#?}",
            relay.operational_state()
        );
        assert_eq!(relay.operational_state().latest_ordinal, before);
    }
}
