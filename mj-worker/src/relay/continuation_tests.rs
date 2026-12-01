use super::{test_support::*, *};

fn completed(relay: &mut DurableRelay, id: &str) {
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert!(claimed.iter().any(|c| c.command_id == id));
    relay
        .record_command_completed(
            id,
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "end_turn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
}
fn authorize(relay: &mut DurableRelay, action: mj_core::assessment::Action) {
    if let Some(mut a) = relay
        .snapshot
        .assessment
        .as_deref()
        .cloned()
        .filter(|a| a.current())
    {
        a.action = Some(action);
        a.status = mj_core::assessment::Status::Deferred;
        relay
            .append_relay_event(
                None,
                RelayObservation::TurnAssessmentUpdated {
                    assessment: Box::new(a),
                },
            )
            .unwrap();
    }
}
fn open(root: &std::path::Path) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    relay
}
#[test]
fn generated_prompts_do_not_grant_authorization() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "capacity-retry-123", prompt("Continue"));
    completed(&mut relay, "capacity-retry-123");
    assert!(relay.snapshot.continuation.user_command_id.is_none());
    submit_relay(&mut relay, "original-prompt", prompt("Implement and test"));
    completed(&mut relay, "original-prompt");
    submit_relay(&mut relay, "review-forward-123", prompt("Fix this finding"));
    completed(&mut relay, "review-forward-123");
    // Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
    for id in [
        mj_core::subagent::handback_reminder_command_id(7),
        mj_core::continuation::GeneratedPrompt::SessionMessageTurn.command_id("peer-1"),
    ] {
        submit_relay(&mut relay, &id, prompt("Please also update the docs"));
        completed(&mut relay, &id);
    }
    assert_eq!(
        relay.snapshot.continuation.user_command_id.as_deref(),
        Some("original-prompt")
    );
}

fn quota_schedule(relay: &mut DurableRelay, reset_at_ms: Option<i64>) -> RelayCommand {
    authorize(relay, mj_core::assessment::Action::RecoverQuota);
    let s = relay.operational_state();
    RelayCommand::SetQuotaRecovery {
        expected: RelayCursor {
            ordinal: s.latest_ordinal,
            digest: s.latest_digest,
        },
        recovery: Some(Box::new(mj_core::continuation::QuotaRecovery {
            user_command_id: s.continuation.user_command_id.unwrap(),
            completed_command_id: s.continuation.completed_command_id.unwrap(),
            profile_id: "isolated-quota-test".into(),
            reset_at_ms,
            retry_at_ms: reset_at_ms.map(|t| t + 60_000),
            notice: "Quota reset scheduled".into(),
            submitted: false,
        })),
    }
}
// Hard-won: #1562: a lost quota schedule acknowledgement was retried with different stale evidence.
#[test]
fn quota_schedule_replays_its_original_acceptance_before_stale_evidence_checks() {
    let directory = tempfile::tempdir().unwrap();
    let mut relay = open(directory.path());
    submit_relay(
        &mut relay,
        "original-prompt",
        RelayCommand::Prompt {
            prompt: mj_core::continuation::prompt_blocks(),
        },
    );
    completed(&mut relay, "original-prompt");
    let command = quota_schedule(&mut relay, None);
    let first = relay
        .submit_command("quota-schedule-3", command.clone())
        .unwrap()
        .unwrap();
    let accepted = relay.snapshot.handled_commands["quota-schedule-3"].accepted_ordinal;
    drop(relay);
    let mut relay = DurableRelay::open(directory.path(), SESSION, "test").unwrap();
    let echoed = relay
        .submit_command("quota-schedule-3", command)
        .unwrap()
        .unwrap();
    assert_eq!(echoed, first);
    assert_eq!(
        relay.snapshot.handled_commands["quota-schedule-3"].accepted_ordinal,
        accepted
    );
}

fn quota_resume(relay: &DurableRelay) -> RelayCommand {
    let s = relay.operational_state();
    RelayCommand::ResumeAfterQuota {
        expected: RelayCursor {
            ordinal: s.latest_ordinal,
            digest: s.latest_digest,
        },
        completed_command_id: s.continuation.completed_command_id.unwrap(),
    }
}

#[test]
fn recorded_handback_refuses_child_quota_retries_but_allows_settlement() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    relay.snapshot.managed_subagent = true;
    relay.recovers_child_quota = true;
    submit_relay(&mut relay, "user-request", prompt("Implement"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "user-request",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "QuotaLimit".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    let due = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
    submit_relay(&mut relay, "quota-schedule", due);
    submit_relay(
        &mut relay,
        "record-handback",
        RelayCommand::RecordLocalHandback {
            handback: mj_core::subagent::SubagentHandback {
                command_id: "user-request".into(),
                message: "Finished".into(),
                recorded_at_ms: epoch_millis(),
            },
        },
    );
    let recovery = relay.snapshot.continuation.quota_recovery.as_ref().unwrap();
    assert_eq!((recovery.reset_at_ms, recovery.retry_at_ms), (None, None));
    let ordinal = relay
        .snapshot
        .assessment
        .as_ref()
        .unwrap()
        .completed_ordinal;
    let retry_id = mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal);
    assert!(
        relay
            .submit_command(&retry_id, prompt("Continue"))
            .unwrap()
            .is_err()
    );
    assert!(
        relay
            .submit_command("resume-quota", quota_resume(&relay))
            .unwrap()
            .is_err()
    );
    let timed = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
    assert!(
        relay
            .submit_command("new-timed-quota", timed)
            .unwrap()
            .is_err()
    );
    let settlement = quota_schedule(&mut relay, None);
    assert!(
        relay
            .submit_command("settle-quota", settlement)
            .unwrap()
            .is_ok()
    );
}

// Hard-won: 5216fb54: quota Move retries lost their completed turn identity.
#[test]
fn child_quota_move_front_admission_handles_held_input_and_handback() {
    for (handed_back, superseded) in [(false, false), (true, false), (false, true)] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = open(root.path());
        relay.snapshot.managed_subagent = true;
        relay.recovers_child_quota = true;
        submit_relay(&mut relay, "user-request", prompt("Implement"));
        relay.claim_pending_commands(true).unwrap();
        relay
            .record_command_completed(
                "user-request",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    stop_reason: "QuotaLimit".into(),
                    usage: None,
                    diagnostic: None,
                },
            )
            .unwrap();
        authorize(&mut relay, mj_core::assessment::Action::RecoverQuota);
        let ordinal = relay
            .snapshot
            .assessment
            .as_ref()
            .unwrap()
            .completed_ordinal;
        let store = relay.snapshot.store_id.clone().unwrap();
        assert!(
            relay
                .hold_in_place_move_dispatch("move", &store)
                .unwrap()
                .is_ok()
        );
        let assessment = relay.snapshot.assessment.clone();
        let continuation = relay.snapshot.continuation.clone();
        submit_relay(&mut relay, "parent-followup", prompt("Follow up"));
        if !superseded {
            // Exercise a held queue whose unrelated entry did not supersede
            // the quota decision. Real user input can supersede it instead.
            relay.snapshot.assessment = assessment;
            relay.snapshot.continuation = continuation;
        }
        if handed_back {
            submit_relay(
                &mut relay,
                "record-handback",
                RelayCommand::RecordLocalHandback {
                    handback: mj_core::subagent::SubagentHandback {
                        command_id: "user-request".into(),
                        message: "Finished".into(),
                        recorded_at_ms: epoch_millis(),
                    },
                },
            );
            let legacy_retry =
                mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id("move");
            assert!(
                relay
                    .submit_front_command("move", &store, &legacy_retry, prompt("Continue"))
                    .unwrap()
                    .is_err()
            );
            let assessment = relay.snapshot.assessment.take();
            assert!(
                relay
                    .submit_front_command("move", &store, &legacy_retry, prompt("Continue"))
                    .unwrap()
                    .is_err()
            );
            relay.snapshot.assessment = assessment;
        }
        let stale = mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal + 1);
        assert!(
            relay
                .submit_front_command("move", &store, &stale, prompt("Continue"))
                .unwrap()
                .is_err()
        );
        let retry = mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal);
        assert_eq!(
            relay
                .submit_front_command("move", &store, &retry, prompt("Continue"))
                .unwrap()
                .is_ok(),
            !handed_back && !superseded
        );
        if !handed_back && !superseded {
            assert_eq!(relay.snapshot.queued_prompts[0].command_id, retry);
            assert_eq!(
                relay.snapshot.queued_prompts[1].command_id,
                "parent-followup"
            );
        }
    }
}

// Hard-won: 5216fb54: a handback arriving after quota retry admission ran the child twice.
#[test]
fn handback_withdraws_an_admitted_held_quota_retry_and_replays() {
    for legacy_id in [false, true] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = open(root.path());
        relay.snapshot.managed_subagent = true;
        relay.recovers_child_quota = true;
        submit_relay(&mut relay, "user-request", prompt("Implement"));
        relay.claim_pending_commands(true).unwrap();
        relay
            .record_command_completed(
                "user-request",
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    stop_reason: "QuotaLimit".into(),
                    usage: None,
                    diagnostic: None,
                },
            )
            .unwrap();
        let due = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
        submit_relay(&mut relay, "quota-schedule", due);
        let ordinal = relay
            .snapshot
            .assessment
            .as_ref()
            .unwrap()
            .completed_ordinal;
        let retry = if legacy_id {
            mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id("move")
        } else {
            mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal)
        };
        let store = relay.snapshot.store_id.clone().unwrap();
        assert!(
            relay
                .hold_in_place_move_dispatch("move", &store)
                .unwrap()
                .is_ok()
        );
        assert!(
            relay
                .submit_front_command("move", &store, &retry, prompt("Continue"))
                .unwrap()
                .is_ok()
        );
        submit_relay(&mut relay, "parent-followup", prompt("Follow up"));
        relay.persist_snapshot().unwrap();
        let snapshot_path = root.path().join("relay-state.json");
        let before_handback = std::fs::read(&snapshot_path).unwrap();
        submit_relay(
            &mut relay,
            "record-handback",
            RelayCommand::RecordLocalHandback {
                handback: mj_core::subagent::SubagentHandback {
                    command_id: "user-request".into(),
                    message: "Finished".into(),
                    recorded_at_ms: epoch_millis(),
                },
            },
        );
        let after = relay.snapshot.clone();
        assert_eq!(
            after.handled_commands["record-handback"].outcome,
            Some(RelayCommandOutcome::QueueChanged {
                removed_command_ids: vec![retry.clone()],
            })
        );
        assert_eq!(after.queued_prompts.len(), 1);
        assert_eq!(after.queued_prompts[0].command_id, "parent-followup");
        assert!(!after.dispatches.contains_key(&retry));
        assert!(after.handled_commands[&retry].terminal_ordinal.is_some());
        assert_eq!(
            after.handled_commands[&retry].failure.as_deref(),
            Some("queued command was removed")
        );
        drop(relay);
        std::fs::write(&snapshot_path, before_handback).unwrap();
        let mut replayed = DurableRelay::open(root.path(), SESSION, "test").unwrap();
        let mut expected = after;
        // A fresh worker recalculates its idle clock when it reopens.
        expected.idle_since_ms = replayed.snapshot.idle_since_ms;
        assert_eq!(replayed.snapshot, expected);
        assert!(
            replayed
                .release_in_place_move_dispatch("move", &store, None)
                .unwrap()
                .is_ok()
        );
        let claimed = replayed.claim_pending_commands(true).unwrap();
        assert!(claimed.iter().all(|command| command.command_id != retry));
        assert!(
            claimed
                .iter()
                .any(|command| command.command_id == "parent-followup")
        );
    }
}

// Hard-won: 5216fb54: a legacy handback replay removed its subsequently started retry.
#[test]
fn legacy_handback_notice_keeps_the_queued_retry_during_replay() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    relay.snapshot.managed_subagent = true;
    relay.recovers_child_quota = true;
    submit_relay(&mut relay, "user-request", prompt("Implement"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "user-request",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "QuotaLimit".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    authorize(&mut relay, mj_core::assessment::Action::RecoverQuota);
    let ordinal = relay
        .snapshot
        .assessment
        .as_ref()
        .unwrap()
        .completed_ordinal;
    let retry = mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal);
    let store = relay.snapshot.store_id.clone().unwrap();
    assert!(
        relay
            .hold_in_place_move_dispatch("move", &store)
            .unwrap()
            .is_ok()
    );
    assert!(
        relay
            .submit_front_command("move", &store, &retry, prompt("Continue"))
            .unwrap()
            .is_ok()
    );
    relay.persist_snapshot().unwrap();
    let snapshot_path = root.path().join("relay-state.json");
    let before = std::fs::read(&snapshot_path).unwrap();
    let command = RelayCommand::RecordLocalHandback {
        handback: mj_core::subagent::SubagentHandback {
            command_id: "user-request".into(),
            message: "Finished".into(),
            recorded_at_ms: epoch_millis(),
        },
    };
    relay
        .append_relay_event(
            Some("legacy-handback"),
            RelayObservation::CommandQueued {
                command_id: "legacy-handback".into(),
                command: command.clone(),
                created_at_ms: epoch_millis(),
                insert_at_front: false,
            },
        )
        .unwrap();
    relay
        .append_relay_event(
            Some("legacy-handback"),
            RelayObservation::CommandStarted {
                command_id: "legacy-handback".into(),
                started_at_ms: epoch_millis(),
            },
        )
        .unwrap();
    relay
        .append_relay_event(
            Some("legacy-handback"),
            RelayObservation::CommandCompleted {
                command_id: "legacy-handback".into(),
                command: Some(command.kind()),
                barrier_command_id: None,
                outcome: RelayCommandOutcome::NoticeRecorded,
            },
        )
        .unwrap();
    relay
        .append_relay_event(
            Some(&retry),
            RelayObservation::CommandStarted {
                command_id: retry.clone(),
                started_at_ms: epoch_millis(),
            },
        )
        .unwrap();
    drop(relay);
    std::fs::write(snapshot_path, before).unwrap();
    let replayed = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    assert_eq!(
        replayed.snapshot.active_prompt.as_ref().unwrap().command_id,
        retry
    );
    assert_eq!(
        replayed.snapshot.dispatches[&retry].state,
        RelayDispatchState::Pending
    );
    assert_eq!(replayed.snapshot.recorded_handbacks.len(), 1);
}

// Hard-won: 3c8973b87: a mailbox wake hit Kimi's quota with no recoverable request after restore.
#[test]
fn mailbox_quota_recovery_survives_missing_user_request_and_prior_cancellation() {
    // Hard-won: 9c2b74a01: a peer message delivered as a prompt lost the wake's quota identity.
    for (no_user_request, as_prompt) in [(true, false), (false, false), (true, true), (false, true)]
    {
        let root = tempfile::tempdir().unwrap();
        let mut relay = open(root.path());
        if !no_user_request {
            submit_relay(&mut relay, "user-request", prompt("Implement and test"));
            completed(&mut relay, "user-request");
        }
        submit_relay(&mut relay, "cancel-old-work", RelayCommand::CancelTurn);
        relay.claim_pending_commands(true).unwrap();
        relay
            .record_command_completed("cancel-old-work", RelayCommandOutcome::Cancelled)
            .unwrap();
        assert!(relay.snapshot.continuation.quota_suppressed);
        let wake_id = if as_prompt {
            // Workers without mailbox delivery get the message as a prompt.
            let id =
                mj_core::continuation::GeneratedPrompt::SessionMessageTurn.command_id("peer-1");
            submit_relay(&mut relay, &id, prompt("Your PR was merged."));
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1);
            assert_eq!(claimed[0].command_id, id);
            id
        } else {
            let event = mj_core::mailbox::MailboxEvent {
                key: "merged-pr".into(),
                source: "github".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::PlainText {
                    text: "Your PR was merged.".into(),
                },
            };
            submit_relay(
                &mut relay,
                "deliver-merge",
                RelayCommand::DeliverMailboxEvent { event },
            );
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1);
            assert!(matches!(
                claimed[0].command,
                RelayCommand::MailboxWake { .. }
            ));
            claimed[0].command_id.clone()
        };
        relay
            .record_command_completed(
                &wake_id,
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    stop_reason: mj_core::diagnostic::QUOTA_STOP_REASON.into(),
                    usage: None,
                    diagnostic: Some(mj_core::diagnostic::TurnDiagnostic {
                        message: "429 You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends.".into(),
                        code: Some("provider.api_error".into()),
                        http_status: Some(429),
                        reset_at: None,
                        retry_after_seconds: None,
                        login_fingerprint: None,
                    }),
                },
            )
            .unwrap();
        drop(relay);
        let mut relay = open(root.path());
        assert_eq!(
            relay.snapshot.continuation.completed_command_id.as_deref(),
            Some(wake_id.as_str())
        );
        assert_eq!(
            relay.snapshot.continuation.user_command_id.as_deref(),
            Some(if no_user_request {
                wake_id.as_str()
            } else {
                "user-request"
            })
        );
        let cmd = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
        submit_relay(&mut relay, "quota-schedule", cmd);
        drop(relay);
        let mut relay = open(root.path());
        let cmd = quota_resume(&relay);
        submit_relay(&mut relay, "quota-retry", cmd);
        completed(&mut relay, "quota-retry");
    }
}

#[test]
fn quota_retry_survives_restart_and_a_duplicate_is_refused() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement and test"));
    completed(&mut relay, "user-request");
    let cmd = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
    submit_relay(&mut relay, "quota-schedule", cmd);
    drop(relay);
    let mut relay = open(root.path());
    assert!(relay.snapshot.continuation.quota_recovery.is_some());
    let cmd = quota_resume(&relay);
    submit_relay(&mut relay, "quota-retry-1", cmd.clone());
    submit_relay(&mut relay, "quota-retry-1", cmd);
    assert_eq!(
        relay.snapshot.continuation.user_command_id.as_deref(),
        Some("user-request")
    );
    completed(&mut relay, "quota-retry-1");
    assert_eq!(
        relay.snapshot.continuation.completed_command_id.as_deref(),
        Some("quota-retry-1")
    );
    assert!(
        relay
            .submit_command("duplicate-quota", quota_resume(&relay))
            .unwrap()
            .is_err()
    );
    let cmd = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
    submit_relay(&mut relay, "quota-schedule-next", cmd);
    let cmd = quota_resume(&relay);
    submit_relay(&mut relay, "quota-retry-2", cmd);
}

#[test]
fn quota_retry_requires_a_due_deadline_and_is_cancelled_by_user_work() {
    for action in ["early", "unknown", "cancel", "prompt"] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = open(root.path());
        submit_relay(&mut relay, "user-request", prompt("Implement"));
        completed(&mut relay, "user-request");
        let reset = match action {
            "early" => Some(epoch_millis()),
            "unknown" => None,
            _ => Some(epoch_millis() - 60_001),
        };
        let cmd = quota_schedule(&mut relay, reset);
        submit_relay(&mut relay, "quota-schedule", cmd);
        let retry = quota_resume(&relay);
        match action {
            "cancel" => submit_relay(&mut relay, "cancel-quota", RelayCommand::Cancel),
            "prompt" => submit_relay(&mut relay, "new-user", prompt("Stop; explain first")),
            _ => 0,
        };
        assert!(
            relay.submit_command("quota-retry", retry).unwrap().is_err(),
            "{action}"
        );
        if matches!(action, "cancel" | "prompt") {
            assert!(relay.snapshot.continuation.quota_recovery.is_none());
        }
    }
}

/// F18, session e33442fe: a quota refusal ended three turns the harness had
/// started on its own, each scheduled a recovery, and a routine checkpoint
/// then cleared the recovery and set `quota_suppressed`, so nothing resumed at
/// the deadline. A checkpoint barrier is housekeeping, not the user taking
/// over: the recovery survives it and is submittable once the barrier lifts.
#[test]
fn a_routine_checkpoint_keeps_the_quota_recovery_of_a_self_started_turn() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement"));
    completed(&mut relay, "user-request");
    let start = self_started_turn(&mut relay);
    // The refused turn is over: nothing about it may hold `can_submit` false.
    let facts = relay.activity_facts();
    assert!(facts.harness_turn_started_at_ms.is_none());
    assert!(facts.tools_in_flight.is_empty());
    assert!(mj_core::activity::can_submit(&facts));
    let cmd = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
    submit_relay(&mut relay, "quota-schedule", cmd);
    assert_eq!(
        relay
            .snapshot
            .continuation
            .quota_recovery
            .as_ref()
            .map(|r| r.completed_command_id.clone()),
        Some(mj_core::continuation::harness_turn_id(start))
    );

    ready_checkpoint(&mut relay, "routine-checkpoint");
    let held = relay.snapshot.continuation.clone();
    assert!(held.quota_recovery.is_some(), "the checkpoint kept it");
    assert!(!held.quota_suppressed);
    // While the barrier stands the resume waits, as it must.
    assert!(!mj_core::activity::can_submit(&relay.activity_facts()));
    submit_relay(
        &mut relay,
        "release-routine-checkpoint",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "routine-checkpoint".into(),
        },
    );
    assert!(mj_core::activity::can_submit(&relay.activity_facts()));
    let resume = quota_resume(&relay);
    assert!(relay.submit_command("quota-retry", resume).unwrap().is_ok());
}

/// Opens and ends a turn the harness starts on its own; returns its start ordinal.
fn self_started_turn(relay: &mut DurableRelay) -> u64 {
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    let start = relay.snapshot.latest_ordinal;
    relay
        .record_observation(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            origin: None,
            prompt_in_flight: false,
        })
        .unwrap();
    start
}

#[test]
fn a_self_started_turn_becomes_the_completed_turn() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement and test"));
    completed(&mut relay, "user-request");

    let start = self_started_turn(&mut relay);
    let c = &relay.snapshot.continuation;
    let id = mj_core::continuation::harness_turn_id(start);
    assert_eq!(c.completed_command_id.as_deref(), Some(id.as_str()));
    let turn = c.harness_turn.as_ref().unwrap();
    assert_eq!(
        (turn.start_position, turn.id.as_str()),
        (start, id.as_str())
    );
    assert_eq!(c.user_command_id.as_deref(), Some("user-request"));
}

#[test]
fn a_start_inside_our_prompt_is_not_a_turn_of_its_own() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement"));
    relay.claim_pending_commands(true).unwrap();
    // Codex reports native execution for ordinary replies too, and it can
    // outlast the prompt's own result.
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    relay
        .record_command_completed(
            "user-request",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "end_turn".into(),
                usage: None,
                diagnostic: None,
            },
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnSettled {
            autonomous: None,
            origin: None,
            prompt_in_flight: false,
        })
        .unwrap();
    let c = &relay.snapshot.continuation;
    assert_eq!(c.completed_command_id.as_deref(), Some("user-request"));
    assert!(c.harness_turn.is_none());
}

#[test]
fn a_second_self_started_turn_clears_a_waiting_recovery_and_its_end_can_schedule_again() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement"));
    completed(&mut relay, "user-request");
    self_started_turn(&mut relay);
    let cmd = quota_schedule(&mut relay, Some(epoch_millis() + 3_600_000));
    submit_relay(&mut relay, "quota-schedule-1", cmd);
    assert!(relay.snapshot.continuation.quota_recovery.is_some());

    let second = self_started_turn(&mut relay);
    let c = &relay.snapshot.continuation;
    assert!(c.quota_recovery.is_none());
    assert!(
        !c.quota_suppressed,
        "the new turn's own check may schedule again"
    );
    assert_eq!(
        c.completed_command_id,
        Some(mj_core::continuation::harness_turn_id(second))
    );
    let cmd = quota_schedule(&mut relay, Some(epoch_millis() + 3_600_000));
    submit_relay(&mut relay, "quota-schedule-2", cmd);
    assert_eq!(
        relay
            .snapshot
            .continuation
            .quota_recovery
            .as_ref()
            .unwrap()
            .completed_command_id,
        mj_core::continuation::harness_turn_id(second)
    );
}

#[test]
fn waiting_quota_interrupt_completes_locally_even_after_restart() {
    for crash_after_acceptance in [false, true] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = open(root.path());
        submit_relay(&mut relay, "user-request", prompt("Implement"));
        completed(&mut relay, "user-request");
        let schedule = quota_schedule(&mut relay, Some(epoch_millis() + 3_600_000));
        submit_relay(&mut relay, "quota-schedule", schedule);
        let command = relay
            .operational_state()
            .turn_controls
            .unwrap()
            .interrupt
            .unwrap();
        assert_eq!(
            command,
            RelayCommand::CancelTurnTarget {
                target: TurnInterruptTarget::QuotaRecovery {
                    completed_command_id: "user-request".into()
                },
            }
        );
        if crash_after_acceptance {
            relay
                .append_relay_event(
                    Some("interrupt-quota"),
                    RelayObservation::CommandQueued {
                        command_id: "interrupt-quota".into(),
                        command,
                        created_at_ms: 1,
                        insert_at_front: false,
                    },
                )
                .unwrap();
            drop(relay);
            relay = open(root.path());
        } else {
            submit_relay(&mut relay, "interrupt-quota", command);
        }
        assert!(relay.snapshot.continuation.quota_recovery.is_none());
        assert!(relay.snapshot.continuation.quota_suppressed);
        assert!(relay.snapshot.continuation.withdrawn_ordinal.is_some());
        assert_eq!(
            relay.snapshot.handled_commands["interrupt-quota"].outcome,
            Some(RelayCommandOutcome::Cancelled)
        );
        assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    }
}

fn limited_goal(relay: &mut DurableRelay, reason: &str) {
    relay.snapshot.goal.capability = Some(mj_core::goal::GoalCapability {
        version: 1,
        control_method: "_session/goal".into(),
        actions: vec!["resume".into(), "pause".into()],
    });
    relay.snapshot.goal.snapshot = Some(mj_core::goal::GoalSnapshot {
        objective: "Finish the campaign".into(),
        status: "limited".into(),
        created_at: Some(100_000),
        control_method: Some("_session/goal".into()),
        details: [("limitReason".to_owned(), serde_json::json!(reason))].into(),
    });
}

#[test]
fn a_due_recovery_resumes_a_usage_limited_goal_and_a_spent_budget_blocks_everything() {
    for reason in ["usage", "budget"] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = open(root.path());
        submit_relay(&mut relay, "user-request", prompt("Implement"));
        completed(&mut relay, "user-request");
        self_started_turn(&mut relay);
        let cmd = quota_schedule(&mut relay, Some(epoch_millis() - 60_001));
        submit_relay(&mut relay, "quota-schedule", cmd);
        limited_goal(&mut relay, reason);
        let resume = RelayCommand::GoalControl {
            action: mj_core::goal::GoalControlAction::Resume,
        };
        let id = format!("{}7", mj_core::continuation::QUOTA_GOAL_RESUME_PREFIX);
        let result = relay.submit_command(&id, resume).unwrap();
        if reason == "budget" {
            assert!(result.is_err());
            assert!(
                relay
                    .submit_command("quota-retry-7", quota_resume(&relay))
                    .unwrap()
                    .is_err()
            );
            continue;
        }
        assert!(result.is_ok());
        let c = &relay.snapshot.continuation;
        assert!(c.quota_recovery.as_ref().unwrap().submitted);
        assert!(!c.quota_suppressed && !c.suppressed);
        assert!(c.completed_command_id.is_none());
    }
}

#[test]
fn a_users_own_goal_resume_still_takes_over_from_automation() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement"));
    completed(&mut relay, "user-request");
    limited_goal(&mut relay, "budget");
    submit_relay(
        &mut relay,
        "goal-resume-by-user",
        RelayCommand::GoalControl {
            action: mj_core::goal::GoalControlAction::Resume,
        },
    );
    let c = &relay.snapshot.continuation;
    assert!(c.suppressed && c.quota_suppressed);
    // A user's native resume may remain in flight for its entire turn.
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed[0].command_id, "goal-resume-by-user");
    let command = relay
        .operational_state()
        .turn_controls
        .unwrap()
        .interrupt
        .unwrap();
    let target = TurnInterruptTarget::GoalResume {
        command_id: "goal-resume-by-user".into(),
    };
    assert_eq!(
        command,
        RelayCommand::CancelTurnTarget {
            target: target.clone()
        }
    );
    submit_relay(&mut relay, "cancel-explicit-resume", command.clone());
    let cancel = relay.claim_pending_commands(true).unwrap();
    assert_eq!(cancel[0].command_id, "cancel-explicit-resume");
    assert_eq!(cancel[0].command, command);
    assert!(relay.owns_unprompted_interrupt(&target));
    relay
        .record_command_completed("goal-resume-by-user", RelayCommandOutcome::GoalControlled)
        .unwrap();
    assert!(!relay.owns_unprompted_interrupt(&target));
}

fn handback_request(relay: &DurableRelay) -> RelayCommand {
    let turn = relay.snapshot.turn_completion.as_ref().unwrap();
    RelayCommand::HandbackReminder {
        completed_command_id: turn.command_id.clone(),
        completed_ordinal: turn.completed_ordinal,
        running: Vec::new(),
    }
}

#[test]
fn handback_reminder_admission_is_durable_and_deduplicated() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "original-prompt", prompt("Write the report"));
    completed(&mut relay, "original-prompt");
    let request = handback_request(&relay);
    let accepted = relay
        .submit_command("handback-reminder-test", request.clone())
        .unwrap()
        .unwrap();
    assert_eq!(
        relay.snapshot.dispatches[&relay.snapshot.active_prompt.as_ref().unwrap().command_id]
            .command
            .prompt_blocks()
            .unwrap()
            .as_ref(),
        vec![agent_client_protocol::v1::schema::ContentBlock::from(
            mj_core::subagent::HANDBACK_REMINDER_TEXT.to_owned()
        )]
    );
    assert!(
        relay
            .snapshot
            .assessment_context
            .as_ref()
            .unwrap()
            .messages
            .iter()
            .all(|message| message.text != mj_core::subagent::HANDBACK_REMINDER_TEXT)
    );
    assert_eq!(
        relay.snapshot.continuation.user_command_id.as_deref(),
        Some("original-prompt")
    );
    assert_eq!(
        relay
            .submit_command("handback-reminder-test", request.clone())
            .unwrap()
            .unwrap(),
        accepted
    );
    drop(relay);
    let mut relay = open(root.path());
    assert_eq!(
        relay
            .submit_command("handback-reminder-test", request)
            .unwrap()
            .unwrap(),
        accepted
    );
}

#[test]
fn handback_reminder_rejects_newer_input_even_after_queue_removal_and_restart() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "original-prompt", prompt("Write the report"));
    completed(&mut relay, "original-prompt");
    let request = handback_request(&relay);
    // Hold input behind a checkpoint so it can be removed before execution.
    ready_checkpoint(&mut relay, "checkpoint-hold");
    submit_relay(&mut relay, "newer-user-prompt", prompt("New instructions"));
    submit_relay(
        &mut relay,
        "remove-newer-prompt",
        RelayCommand::ClearQueuedPrompts,
    );
    submit_relay(
        &mut relay,
        "release-checkpoint",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "checkpoint-hold".into(),
        },
    );
    drop(relay);
    let mut relay = open(root.path());
    assert!(mj_core::activity::can_submit(&relay.activity_facts()));
    assert!(
        relay
            .submit_command("handback-reminder-stale", request)
            .unwrap()
            .is_err()
    );
}

#[test]
fn handback_reminder_rejects_a_different_completed_turn() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "original-prompt", prompt("Write the report"));
    completed(&mut relay, "original-prompt");
    let request = handback_request(&relay);
    submit_relay(&mut relay, "newer-user-prompt", prompt("New instructions"));
    completed(&mut relay, "newer-user-prompt");
    assert!(
        relay
            .submit_command("handback-reminder-stale", request)
            .unwrap()
            .is_err()
    );
}

#[test]
fn handback_reminder_rejects_a_newer_native_turn_after_it_settles() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "original-prompt", prompt("Write the report"));
    completed(&mut relay, "original-prompt");
    let request = handback_request(&relay);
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
    assert!(
        relay
            .submit_command("handback-reminder-stale", request)
            .unwrap()
            .is_err()
    );
}

#[test]
fn legacy_subagent_wait_journal_command_is_a_noop_after_replay() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "parent-turn", prompt("Delegate the work"));
    let command: RelayCommand = serde_json::from_value(
        serde_json::json!({"type":"set_subagent_wait","data":{"active_prompt_id":"parent-turn", "waiting":true}}),
    )
    .unwrap();
    submit_relay(&mut relay, "legacy-wait", command);
    assert!(
        relay
            .snapshot
            .continuation
            .awaiting_children_since_ms
            .is_none()
    );
    completed(&mut relay, "parent-turn");
    let mut legacy = serde_json::to_value(&relay.snapshot).unwrap();
    legacy["continuation"]["awaiting_children_since_ms"] = 123.into();
    let decoded: mj_core::relay::RelaySnapshot = serde_json::from_value(legacy).unwrap();
    assert_eq!(decoded.continuation.awaiting_children_since_ms, Some(123));
    drop(relay);
    let relay = open(root.path());
    assert!(
        relay
            .snapshot
            .continuation
            .awaiting_children_since_ms
            .is_none()
    );
}

#[test]
fn a_legacy_automatic_continuation_is_refused_live_but_its_journal_entry_still_replays() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = open(root.path());
    submit_relay(&mut relay, "user-request", prompt("Implement and test"));
    completed(&mut relay, "user-request");
    let s = relay.operational_state();
    let command = RelayCommand::ContinueAuthorizedWork {
        expected: RelayCursor {
            ordinal: s.latest_ordinal,
            digest: s.latest_digest,
        },
        user_command_id: "user-request".into(),
        completed_command_id: "user-request".into(),
        attempt: 2,
    };
    assert!(
        relay
            .submit_command("auto-continue-live", command.clone())
            .unwrap()
            .is_err()
    );
    // An older worker journalled the command before accepting it.
    relay
        .append_relay_event(
            Some("auto-continue-old"),
            RelayObservation::CommandQueued {
                command_id: "auto-continue-old".into(),
                command,
                created_at_ms: 1,
                insert_at_front: false,
            },
        )
        .unwrap();
    let c = &relay.snapshot.continuation;
    assert_eq!((c.attempts, c.completed_command_id.as_deref()), (2, None));
    drop(relay);
    let relay = open(root.path());
    let c = &relay.snapshot.continuation;
    assert_eq!((c.attempts, c.completed_command_id.as_deref()), (2, None));
    assert_eq!(c.user_command_id.as_deref(), Some("user-request"));
}
