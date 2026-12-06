//! The worker holds its own journal writes while a checkpoint barrier holds
//! its cut (campaign finding I2-3).
use super::test_support::*;
use super::*;
#[cfg(unix)]
use crate::acp::RuntimeEvent;
use agent_client_protocol::v1::schema::ContentChunk;

fn notification(text: &str) -> SessionUpdate {
    serde_json::from_value(serde_json::json!({
        "sessionUpdate": "session_info_update",
        "title": text,
    }))
    .unwrap()
}

fn agent_output(text: &str) -> SessionUpdate {
    SessionUpdate::AgentMessageChunk(ContentChunk::new(ContentBlock::from(text)))
}

fn journal(relay: &DurableRelay) -> Vec<RelayEvent> {
    relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap()
}

fn notice_ordinal(relay: &DurableRelay, text: &str) -> Option<u64> {
    journal(relay)
        .into_iter()
        .find_map(|event| match event.observation {
            RelayObservation::Notice { message } if message == text => Some(event.ordinal),
            _ => None,
        })
}

fn title_recorded(relay: &DurableRelay, text: &str) -> bool {
    journal(relay).iter().any(|event| {
        serde_json::to_string(&event.observation)
            .unwrap()
            .contains(text)
    })
}

fn configured(temp: &tempfile::TempDir) -> DurableRelay {
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native-session".into(),
            native_continuity_lost: false,
            resumed: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    relay
}

#[test]
fn clean_shutdown_persists_held_output_unless_close_sealed_the_cut() {
    for sealed in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = configured(&temp);
        let cut = ready_checkpoint(&mut relay, "shutdown-barrier");
        relay
            .record_session_update(notification("held title"))
            .unwrap();
        relay
            .record_observation(RelayObservation::Warning {
                message: "held warning".into(),
            })
            .unwrap();
        relay
            .record_observation(RelayObservation::NativeAgent {
                event: mj_core::native_agent::NativeAgentEvent::Update {
                    session_id: "child".into(),
                    update: Box::new(notification("held child output")),
                },
            })
            .unwrap();
        assert_eq!(relay.operational_state().latest_ordinal, cut.ordinal);
        if sealed {
            submit_relay(
                &mut relay,
                "shutdown-close",
                RelayCommand::Close {
                    barrier_command_id: "shutdown-barrier".into(),
                    expected: cut,
                },
            );
        }
        relay.flush_for_clean_shutdown().unwrap();
        drop(relay);
        let reopened = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        let events = journal(&reopened);
        let text = serde_json::to_string(&events).unwrap();
        for expected in ["held title", "held warning", "held child output"] {
            assert_eq!(
                text.contains(expected),
                !sealed,
                "{expected}, sealed={sealed}: {text}"
            );
        }
    }
}

/// I2-3: the harness spoke after the close's cut and the worker refused the
/// Close. Output that changes no work now waits, so the Close matches its cut,
/// and a sealed relay drops what waited instead of writing it past the seal.
// Hard-won: 634af0a3: late harness output moved the journal past the daemon's close cut and made Close fail.
#[test]
fn a_close_seals_its_cut_although_the_harness_spoke_after_it() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = configured(&temp);
    let cut = ready_checkpoint(&mut relay, "close-barrier");

    relay
        .record_session_update(notification("a title chosen after the turn"))
        .unwrap();
    relay
        .record_observation(RelayObservation::Notice {
            message: "said after the cut".into(),
        })
        .unwrap();
    assert!(relay.worker_writes_held());
    assert_eq!(relay.operational_state().latest_ordinal, cut.ordinal);

    submit_relay(
        &mut relay,
        "close-command",
        RelayCommand::Close {
            barrier_command_id: "close-barrier".into(),
            expected: cut,
        },
    );
    submit_relay(
        &mut relay,
        "close-checkpoint-complete",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "close-barrier".into(),
        },
    );
    assert!(!relay.worker_writes_held());
    assert!(!title_recorded(&relay, "a title chosen after the turn"));
    assert_eq!(notice_ordinal(&relay, "said after the cut"), None);
}

/// A routine checkpoint releases its barrier after capture and the session
/// goes on. What waited is journaled then, in the order it arrived.
#[test]
fn a_released_barrier_journals_what_waited_in_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = configured(&temp);
    let cut = ready_checkpoint(&mut relay, "routine-barrier");
    for text in ["first", "second", "third"] {
        relay
            .record_observation(RelayObservation::Notice {
                message: text.into(),
            })
            .unwrap();
    }
    assert_eq!(relay.operational_state().latest_ordinal, cut.ordinal);

    let released = submit_relay(
        &mut relay,
        "routine-release",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "routine-barrier".into(),
        },
    );
    let first = notice_ordinal(&relay, "first").unwrap();
    let second = notice_ordinal(&relay, "second").unwrap();
    let third = notice_ordinal(&relay, "third").unwrap();
    assert!(released < first && first < second && second < third);
}

/// A barrier whose controller disconnects ends the hold the same way.
#[test]
fn a_cancelled_barrier_journals_what_waited() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = configured(&temp);
    ready_checkpoint(&mut relay, "abandoned-barrier");
    relay
        .record_observation(RelayObservation::Notice {
            message: "waited".into(),
        })
        .unwrap();
    assert_eq!(notice_ordinal(&relay, "waited"), None);
    relay
        .cancel_checkpoint_barrier_on_disconnect("abandoned-barrier")
        .unwrap();
    assert!(notice_ordinal(&relay, "waited").is_some());
}

/// A turn the harness starts on its own during a routine barrier means the
/// agent may be writing to the workspace while it is captured. The daemon
/// abandons that archive when it sees the turn start past its cursor, so the
/// turn must reach the journal at once, as it did before writes were held:
/// the hold ends, what waited goes first, and then the turn.
#[test]
fn a_harness_turn_during_a_routine_barrier_ends_the_hold() {
    for announced in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = configured(&temp);
        relay.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
        relay.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
        let cut = ready_checkpoint(&mut relay, "routine-barrier");
        relay
            .record_observation(RelayObservation::Notice {
                message: "before the turn".into(),
            })
            .unwrap();
        assert_eq!(relay.operational_state().latest_ordinal, cut.ordinal);

        if announced {
            relay
                .apply_claude_task_fixture("silent-turn".into(), true, true, false, false)
                .unwrap();
        } else {
            relay
                .record_session_update(agent_output("working on my own"))
                .unwrap();
        }

        assert!(!relay.worker_writes_held());
        let state = relay.operational_state();
        let turn_started = state
            .last_harness_turn_started_ordinal
            .expect("the harness turn is journaled");
        assert!(turn_started > cut.ordinal);
        assert!(notice_ordinal(&relay, "before the turn").unwrap() < turn_started);
        // Nothing waits for this barrier any more, so the turn's output is
        // journaled as it arrives.
        relay
            .record_observation(RelayObservation::Notice {
                message: "during the turn".into(),
            })
            .unwrap();
        assert!(notice_ordinal(&relay, "during the turn").unwrap() > turn_started);
    }
}

/// A question for a person cannot wait behind a barrier: nobody could see it
/// to answer it. It ends the hold and is journaled at once.
#[test]
fn a_question_during_a_barrier_is_journaled_at_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = configured(&temp);
    let cut = ready_checkpoint(&mut relay, "question-barrier");
    relay
        .record_observation(RelayObservation::Notice {
            message: "before the question".into(),
        })
        .unwrap();
    let asked = relay
        .record_observation(RelayObservation::ElicitationRequested {
            request: mj_core::elicitation::ElicitationRequest {
                id: "question-1".into(),
                message: "May I continue?".into(),
                title: None,
                description: None,
                fields: Vec::new(),
                tool_permission: None,
            },
        })
        .unwrap();
    assert!(asked > cut.ordinal);
    assert!(notice_ordinal(&relay, "before the question").unwrap() < asked);
    assert!(!relay.worker_writes_held());
}

/// Claude Code ends a cancelled cycle with a result and the adapter's
/// `usage_update` origin marker, in that order, right after a barrier became
/// ready. With no harness turn open the result journals nothing, so it must
/// not end the hold: the marker waits and the Close still matches its cut.
// Hard-won: 634af0a36: a runtime event that journaled nothing ended the cut hold, so a late usage_update moved the cut
// Runtime events reach the relay only through the Unix worker runtime.
#[cfg(unix)]
#[test]
fn a_runtime_event_that_journals_nothing_leaves_the_cut_held() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = configured(&temp);
    durable.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    let cut = ready_checkpoint(&mut durable, "cancelled-turn-barrier");
    let relay = Arc::new(RelayCell::new(durable));
    let mut in_flight = BTreeMap::new();

    let result = mj_core::acp::ClaudeTurnResult::from_sdk_message(&serde_json::json!({
        "type": "result", "subtype": "error_during_execution", "is_error": true,
        "num_turns": 1, "stop_reason": "cancelled",
        "usage": {"input_tokens": 10, "output_tokens": 5},
        "origin": {"kind": "human"},
    }))
    .unwrap()
    .unwrap();
    crate::worker_runtime::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::ClaudeTurnResult(result),
    )
    .unwrap();
    let usage_update = serde_json::json!({
        "sessionUpdate": "usage_update",
        "used": 10,
        "size": 200,
        "_meta": {"_claude/origin": {"kind": "human"}},
    });
    crate::worker_runtime::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::SessionUpdate {
            update: usage_update,
        },
    )
    .unwrap();

    relay.write_blocking(|durable| {
        assert!(durable.worker_writes_held());
        assert_eq!(durable.operational_state().latest_ordinal, cut.ordinal);

        submit_relay(
            durable,
            "close-command",
            RelayCommand::Close {
                barrier_command_id: "cancelled-turn-barrier".into(),
                expected: cut,
            },
        );
        submit_relay(
            durable,
            "close-checkpoint-complete",
            RelayCommand::CompleteCheckpoint {
                barrier_command_id: "cancelled-turn-barrier".into(),
            },
        );
        assert!(!durable.worker_writes_held());
        assert!(
            !journal(durable)
                .iter()
                .any(|event| matches!(event.observation, RelayObservation::SessionUpdate { .. }))
        );
    });
}

/// A background task the adapter announces after the barrier became ready
/// journals nothing, so the frontier still equals the cut. Close must still be
/// refused: sealing there would stop work the cut never saw.
// Hard-won: 15e0e5b35: background work that started after the cut and journaled nothing let Close stop it
// Runtime events reach the relay only through the Unix worker runtime.
#[cfg(unix)]
#[test]
fn background_work_started_after_the_cut_refuses_the_close() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = configured(&temp);
    durable.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
    let cut = ready_checkpoint(&mut durable, "spoiled-barrier");
    let relay = Arc::new(RelayCell::new(durable));
    let mut in_flight = BTreeMap::new();

    crate::worker_runtime::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::AirTaskChanged {
            session_id: "native-session".into(),
            update: crate::acp::AirTaskUpdate::Spawned {
                task_id: "build".into(),
                description: "cargo build".into(),
                can_stop: true,
            },
        },
    )
    .unwrap();

    relay.write_blocking(|durable| {
        assert_eq!(durable.operational_state().latest_ordinal, cut.ordinal);
        let response = durable.handle(relay_request(
            "request-close",
            RelayRequest::Submit {
                command_id: "close-command".into(),
                command: RelayCommand::Close {
                    barrier_command_id: "spoiled-barrier".into(),
                    expected: cut,
                },
            },
        ));
        let refusal = format!("{:?}", response.body);
        assert!(
            refusal.contains("background work started after the checkpoint cut"),
            "{refusal}"
        );
    });
}

/// The checkpoint's own memory sync enqueues a project-memory notice while
/// its barrier is admitted. That delivery must not join the cut it is
/// capturing: the worker refuses it, the daemon's durable outbox retries the
/// same command, and the agent receives exactly one notice after the barrier
/// ends (or after the close resumes).
// Hard-won: e8b68529d: a project-memory notice accepted after CheckpointReady moved the relay frontier and made Suspend fail.
#[test]
fn a_project_memory_notice_cannot_move_a_ready_checkpoint_cut() {
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
    use mj_core::relay::{RelayCommand, RelayErrorCode, RelayRequest, RelayResponseBody};

    let temp = tempfile::tempdir().unwrap();
    let mut relay = configured(&temp);
    let cut = ready_checkpoint(&mut relay, "project-memory-barrier");
    let event = MailboxEvent {
        key: "project-memory:session:before:after:nonce".into(),
        source: "project-memory".into(),
        wake: false,
        created_at_ms: 1,
        body: MailboxEventBody::PlainText {
            text: "Project memory changed. Reread MEMORY.md and the affected notes.".into(),
        },
    };
    let deliver = |event: MailboxEvent| RelayCommand::DeliverMailboxEvent { event };

    let refused = relay.handle(relay_request(
        "deliver-after-cut",
        RelayRequest::Submit {
            command_id: "mailbox-project-memory-notice".into(),
            command: deliver(event.clone()),
        },
    ));
    let RelayResponseBody::Error { error } = refused.body else {
        panic!("a mailbox delivery must not join a ready checkpoint cut");
    };
    assert_eq!(error.code, RelayErrorCode::InvalidState);
    assert!(
        error.retryable,
        "the outbox must retry this delivery: {error:?}"
    );
    let held = relay.operational_state();
    assert_eq!(held.latest_ordinal, cut.ordinal);
    assert_eq!(held.checkpoint_ready.as_ref(), Some(&cut));
    assert!(held.undelivered_mailbox_event_keys.is_empty());

    // Releasing the barrier is the daemon retrying after the cut: the same
    // command id is accepted once, and a lost-ack retry does not duplicate it.
    submit_relay(
        &mut relay,
        "release-project-memory-barrier",
        RelayCommand::ReleaseCheckpoint {
            barrier_command_id: "project-memory-barrier".into(),
        },
    );
    let accepted = submit_relay(
        &mut relay,
        "mailbox-project-memory-notice",
        deliver(event.clone()),
    );
    assert!(accepted > cut.ordinal);
    assert_eq!(
        submit_relay(&mut relay, "mailbox-project-memory-notice", deliver(event)),
        accepted
    );
    let state = relay.operational_state();
    assert_eq!(
        state.undelivered_mailbox_event_keys,
        ["project-memory:session:before:after:nonce"]
    );
}

#[test]
fn checkpoint_hold_replayed_text_precedes_event_that_ends_hold() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = configured(&temp);
    let cut = ready_checkpoint(&mut relay, "buffered-hold");
    relay
        .record_session_update(agent_output("held text"))
        .unwrap();
    assert_eq!(relay.latest_ordinal(), cut.ordinal);
    relay
        .append_relay_event(None, RelayObservation::SessionRestarted)
        .unwrap();
    let events = journal(&relay);
    let text = events
        .iter()
        .position(|event| matches!(&event.observation, RelayObservation::SessionUpdate { .. }))
        .unwrap();
    let restart = events
        .iter()
        .position(|event| matches!(&event.observation, RelayObservation::SessionRestarted))
        .unwrap();
    assert!(text < restart);
}

#[cfg(unix)]
#[test]
fn checkpoint_hold_refuses_in_memory_native_goal_reservation_without_journal_change() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = configured(&root);
    let cut = ready_checkpoint(&mut relay, "goal-barrier");
    relay.pending_native_resumes.push(PendingNativeResume {
        resume_id: 7,
        goal: None,
    });
    assert_eq!(relay.operational_state().latest_ordinal, cut.ordinal);
    assert_eq!(
        relay.close_cut_refusal("goal-barrier", &cut),
        Some("in-flight session work started after the checkpoint cut")
    );
    relay.pending_native_resumes.clear();
    assert!(relay.close_cut_refusal("goal-barrier", &cut).is_none());
    relay.set_quiesced_operation(Some("operation".into()));
    assert!(
        relay
            .native_goal_resume_sent(8, None)
            .unwrap_err()
            .to_string()
            .contains("relay session is quiescing")
    );
    assert!(relay.pending_native_resumes.is_empty());
}

#[cfg(unix)]
#[test]
fn checkpoint_hold_native_goal_resume_spoils_cut_before_acknowledgement() {
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(configured(&root)));
    let cut = relay.write_blocking(|state| ready_checkpoint(state, "goal-barrier"));
    let (applied, mut acknowledged) = mj_core::acp::NativeGoalResumeAck::new_pair();
    crate::worker_runtime::record_runtime_event(
        &relay,
        &mut BTreeMap::new(),
        RuntimeEvent::NativeGoalResumeSent {
            resume_id: 7,
            goal: None,
            applied,
        },
    )
    .unwrap();
    assert!(acknowledged.try_recv().is_ok());
    let original = cut.clone();
    relay.write_blocking(move |state| {
        assert_eq!(state.operational_state().latest_ordinal, original.ordinal);
        assert!(state.close_cut_refusal("goal-barrier", &original).is_some());
        state.native_goal_resume_rejected(7);
        assert!(
            state.close_cut_refusal("goal-barrier", &original).is_some(),
            "cut must remain spoiled after reservation clears"
        );
    });
}

#[cfg(unix)]
#[test]
fn checkpoint_hold_native_goal_resume_failure_does_not_ack_or_keep_reservation() {
    let root = tempfile::tempdir().unwrap();
    let mut state = configured(&root);
    ready_checkpoint(&mut state, "goal-barrier");
    state
        .record_observation(RelayObservation::Warning {
            message: "held".into(),
        })
        .unwrap();
    state.inject_commit_write_fault();
    let relay = Arc::new(RelayCell::new(state));
    let (applied, mut acknowledged) = mj_core::acp::NativeGoalResumeAck::new_pair();
    let result = crate::worker_runtime::record_runtime_event(
        &relay,
        &mut BTreeMap::new(),
        RuntimeEvent::NativeGoalResumeSent {
            resume_id: 7,
            goal: None,
            applied,
        },
    );
    assert!(result.is_err());
    assert!(acknowledged.try_recv().is_err());
    assert!(!relay.read_blocking(|state| state.has_pending_goal_resume()));
}
