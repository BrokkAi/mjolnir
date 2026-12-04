//! Local-report decisions and their parity with the transcript projection.

use super::test_support::{SESSION, prompt, retained_events, submit_relay};
use super::*;

fn record_chunk(relay: &mut DurableRelay, text: &str) {
    relay
        .record_session_update(
            agent_client_protocol::v1::schema::SessionUpdate::AgentMessageChunk(
                agent_client_protocol::v1::schema::ContentChunk::new(
                    agent_client_protocol::v1::schema::ContentBlock::from(text),
                ),
            ),
        )
        .unwrap();
}

fn record_chunk_with_id(relay: &mut DurableRelay, text: &str, message_id: &str) {
    relay
        .record_session_update(
            agent_client_protocol::v1::schema::SessionUpdate::AgentMessageChunk(
                agent_client_protocol::v1::schema::ContentChunk::new(
                    agent_client_protocol::v1::schema::ContentBlock::from(text),
                )
                .message_id(agent_client_protocol::v1::schema::MessageId::new(
                    message_id,
                )),
            ),
        )
        .unwrap();
}

fn record_thought(relay: &mut DurableRelay, text: &str) {
    relay
        .record_session_update(
            agent_client_protocol::v1::schema::SessionUpdate::AgentThoughtChunk(
                agent_client_protocol::v1::schema::ContentChunk::new(
                    agent_client_protocol::v1::schema::ContentBlock::from(text),
                ),
            ),
        )
        .unwrap();
}

fn record_tool_call(relay: &mut DurableRelay) {
    relay
        .record_session_update(agent_client_protocol::v1::schema::SessionUpdate::ToolCall(
            agent_client_protocol::v1::schema::ToolCall::new("tool-1", "run a command"),
        ))
        .unwrap();
}

fn start_prompt(relay: &mut DurableRelay, command_id: &str, text: &str) {
    submit_relay(relay, command_id, prompt(text));
    relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        relay
            .snapshot
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.as_str()),
        Some(command_id),
        "{command_id} must be the running prompt"
    );
}

fn complete_prompt(relay: &mut DurableRelay, command_id: &str) -> Option<ReportableLocalFinish> {
    relay
        .record_command_completed(
            command_id,
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                usage: None,
                diagnostic: None,
                work_facts: None,
            },
        )
        .unwrap();
    relay.take_reportable_local_finish()
}

fn projected(events: &[RelayEvent]) -> mj_core::state::MaterializedSession {
    let mut materialized = mj_core::state::MaterializedSession::empty(SESSION);
    for event in events {
        let projected = mj_transcript::projection::project_relay_event(&materialized, event)
            .unwrap_or_else(|error| panic!("project {}: {error:#}", event.ordinal));
        mj_transcript::projection::apply_committed_projection_event(
            &mut materialized,
            event,
            projected.mutation,
        )
        .unwrap();
    }
    materialized
}

/// The same selection `last_materialized_agent_message_within` makes in the
/// store: the highest-position agent item in the span with non-empty text.
fn projected_last_message(
    materialized: &mj_core::state::MaterializedSession,
    start: u64,
    end: u64,
) -> Option<String> {
    materialized
        .transcript
        .iter()
        .filter(|item| {
            item.position > start
                && item.position <= end
                && item.latest_content_event_ordinal.is_some()
        })
        .filter_map(|item| {
            let mj_core::state::TranscriptBody::Agent { chunks, .. } = &item.body else {
                return None;
            };
            let text = mj_core::transcript::materialized_chunks_text(chunks);
            (!text.trim().is_empty()).then_some((item.position, &item.stable_id, text))
        })
        .max_by(
            |(position, stable_id, _), (other_position, other_stable_id, _)| {
                position
                    .cmp(other_position)
                    .then_with(|| stable_id.cmp(other_stable_id))
            },
        )
        .map(|(_, _, text)| text)
}

/// Both owners of a finish agree on the span and the text a parent receives.
fn assert_parity(relay: &DurableRelay, finish: &ReportableLocalFinish) {
    let materialized = projected(&retained_events(relay));
    let turn = materialized
        .last_turn_outcome
        .as_ref()
        .expect("the projection recorded the finished turn");
    assert_eq!(turn.command_id, finish.command_id);
    assert_eq!(turn.turn_start_position, Some(finish.start_position));
    assert_eq!(turn.completed_ordinal, finish.completed_ordinal);
    assert_eq!(
        finish.last_assistant_message,
        projected_last_message(
            &materialized,
            finish.start_position,
            finish.completed_ordinal
        ),
        "the relay and the transcript projection disagree on the reported message"
    );
}

#[test]
fn a_normal_turn_reports_the_last_interleaved_assistant_segment() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "first segment");
    record_thought(&mut relay, "thinking");
    record_chunk(&mut relay, " after the thought");
    record_tool_call(&mut relay);
    record_chunk(&mut relay, "final answer");
    let finish = complete_prompt(&mut relay, "prompt-turn").expect("a clean turn reports locally");
    assert_eq!(finish.command_id, "prompt-turn");
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("final answer")
    );
    assert_eq!(finish.handback_message, None);
    assert_parity(&relay, &finish);
}

#[test]
fn a_steered_turn_reports_from_the_steer_event() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "before the steer");
    submit_relay(&mut relay, "queued-turn", prompt("also do this"));
    submit_relay(
        &mut relay,
        "steer-command",
        RelayCommand::Steer {
            active_prompt_id: "prompt-turn".into(),
            queued_prompt_id: "queued-turn".into(),
        },
    );
    relay.claim_pending_commands(true).unwrap();
    let before_steer = relay.snapshot.latest_ordinal;
    relay
        .record_command_completed(
            "steer-command",
            RelayCommandOutcome::Steered {
                queued_command_id: "queued-turn".into(),
            },
        )
        .unwrap();
    let steer_ordinal = before_steer + 1;
    record_chunk(&mut relay, "after the steer");
    let finish = complete_prompt(&mut relay, "prompt-turn").expect("the ended turn reports");
    assert_eq!(
        finish.start_position, steer_ordinal,
        "the steered turn starts at the steer event"
    );
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("after the steer")
    );
    assert_parity(&relay, &finish);
}

#[test]
fn an_autonomous_turn_reports_its_own_span() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    let start = relay
        .snapshot
        .autonomous_harness_turn()
        .expect("the harness turn is open")
        .first_ordinal;
    record_chunk(&mut relay, "autonomous answer");
    relay.settle_harness_turn(None, "end_turn").unwrap();
    let finish = relay
        .take_reportable_local_finish()
        .expect("a clean autonomous turn reports locally");
    assert_eq!(
        finish.command_id,
        mj_core::continuation::harness_turn_id(start)
    );
    assert_eq!(finish.start_position, start);
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("autonomous answer")
    );
    assert_parity(&relay, &finish);
}

#[test]
fn a_restart_continuation_matches_the_handback_of_the_command_it_carries() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_handback_tool(true);
    relay.set_acp_ready(true);
    let continuation = mj_core::continuation::restart_continuation_id("prompt-turn");
    start_prompt(&mut relay, &continuation, "continue");
    record_chunk(&mut relay, "resumed answer");
    // The child wrote its report against the outer prompt while the restart
    // continuation was running.
    submit_relay(
        &mut relay,
        "local-handback-report",
        RelayCommand::RecordLocalHandback {
            handback: mj_core::subagent::SubagentHandback {
                command_id: "prompt-turn".into(),
                message: "the report".into(),
                recorded_at_ms: 1,
            },
        },
    );
    let finish =
        complete_prompt(&mut relay, &continuation).expect("the carried turn finds its handback");
    assert_eq!(finish.command_id, continuation);
    assert_eq!(finish.handback_message.as_deref(), Some("the report"));
    assert_parity(&relay, &finish);
}

#[test]
fn a_turn_followed_by_promoted_work_is_not_reported_locally() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "first answer");
    submit_relay(&mut relay, "queued-next", prompt("next task"));
    let finish = complete_prompt(&mut relay, "prompt-turn");
    assert!(
        finish.is_none(),
        "Turn A must not be reported once Turn B was promoted inside the completion"
    );
    assert_eq!(
        relay
            .snapshot
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.as_str()),
        Some("queued-next")
    );
}

#[test]
fn a_handback_tool_turn_without_a_report_defers_to_the_daemon() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_handback_tool(true);
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "answer without a report");
    assert!(complete_prompt(&mut relay, "prompt-turn").is_none());
}

#[test]
fn an_empty_mailbox_wake_turn_defers_to_the_daemon() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    let wake = mj_core::continuation::GeneratedPrompt::MailboxWake.command_id("1234");
    start_prompt(&mut relay, &wake, "");
    assert!(complete_prompt(&mut relay, &wake).is_none());
}

#[test]
fn an_open_review_blocks_local_reporting() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    submit_relay(
        &mut relay,
        "review-open",
        RelayCommand::SetReviewOpen { open: true },
    );
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "answer");
    assert!(complete_prompt(&mut relay, "prompt-turn").is_none());
    submit_relay(
        &mut relay,
        "review-closed",
        RelayCommand::SetReviewOpen { open: false },
    );
}

#[test]
fn a_failed_turn_does_not_report_locally() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "partial answer");
    relay
        .record_command_completed(
            "prompt-turn",
            RelayCommandOutcome::Prompt {
                stop_reason: "cancelled".into(),
                usage: None,
                diagnostic: None,
                work_facts: None,
            },
        )
        .unwrap();
    assert!(relay.take_reportable_local_finish().is_none());
}

/// Codex announces a harness turn inside every ordinary prompt. That must not
/// replace the prompt's own span, or no Codex prompt could report locally.
#[test]
fn a_codex_harness_turn_start_inside_a_prompt_keeps_the_prompt_span() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    record_chunk(&mut relay, "codex answer");
    let finish = complete_prompt(&mut relay, "prompt-turn")
        .expect("a Codex prompt with a mid-turn harness start still reports");
    assert_eq!(finish.command_id, "prompt-turn");
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("codex answer")
    );
    assert_parity(&relay, &finish);
}

/// Text produced by a rejected prompt belongs to no reportable turn; a later
/// autonomous turn must not carry it into its report.
#[test]
fn an_interrupted_prompt_message_does_not_leak_into_the_next_turn() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk(&mut relay, "text from the failed prompt");
    relay
        .record_command_rejected(
            "prompt-turn",
            mj_core::event_outcome::OutcomeReason::AdmissionRejected,
            "rejected",
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 2 })
        .unwrap();
    record_chunk(&mut relay, "clean autonomous answer");
    relay.settle_harness_turn(None, "end_turn").unwrap();
    let finish = relay
        .take_reportable_local_finish()
        .expect("the autonomous turn reports");
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("clean autonomous answer"),
        "the rejected prompt's text must not leak"
    );
    assert_parity(&relay, &finish);
}

/// A rebuild from retained events must judge Codex's mid-turn
/// `HarnessTurnStarted` against the prompt that was running at that point in
/// the journal, not the final snapshot.
#[test]
fn a_restart_rebuild_keeps_a_codex_prompt_span() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    record_chunk(&mut relay, "before the rebuild");
    relay.rebuild_local_turn();
    assert_eq!(
        relay.local_turn.command_id.as_deref(),
        Some("prompt-turn"),
        "the replay must keep the prompt's span"
    );
    assert!(relay.local_turn.start_position.is_some());
    assert_eq!(relay.local_turn.steered_command_id, None);
    record_chunk(&mut relay, "after the rebuild");
    let finish = complete_prompt(&mut relay, "prompt-turn")
        .expect("the rebuilt tracker still knows the prompt's span");
    assert_eq!(finish.command_id, "prompt-turn");
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("before the rebuildafter the rebuild")
    );
    assert_parity(&relay, &finish);
}

/// The Antigravity settlement path runs outside the ordinary event recorder,
/// so it must leave exactly one takeable finish and no stale one behind.
#[test]
fn an_antigravity_settle_produces_one_takeable_finish() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_harness_turn_policy(HarnessTurnPolicy::Antigravity);
    relay.set_background_work_policy(BackgroundWorkPolicy::AntigravityTasks);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native-1".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    record_chunk(&mut relay, "antigravity answer");
    relay
        .antigravity_stop(Some("native-1"), Some(true), Some("END_TURN"), None)
        .unwrap();
    assert!(relay.has_pending_antigravity_turn_settle());
    assert!(
        relay
            .settle_pending_antigravity_harness_turn()
            .expect("the pending turn settles")
    );
    let finish = relay
        .take_reportable_local_finish()
        .expect("the antigravity settle produces a reportable finish");
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("antigravity answer")
    );
    assert!(
        relay.take_reportable_local_finish().is_none(),
        "the finish is taken once, not left stale"
    );
    assert_parity(&relay, &finish);
}

/// ACP assigns each assistant message its own `message_id`. The transcript
/// projection starts a new item for a new id, so a report must not join two
/// messages that the parent will see as separate items.
#[test]
fn a_new_message_id_starts_a_new_reported_segment() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk_with_id(&mut relay, "first answer", "msg-1");
    record_chunk_with_id(&mut relay, "second answer", "msg-2");
    let finish = complete_prompt(&mut relay, "prompt-turn").expect("a clean turn reports locally");
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("second answer"),
        "only the message with the latest id is the turn's last assistant message"
    );
    assert_parity(&relay, &finish);
}

/// A worker reopened after an autonomous turn's start left the retained hot
/// event window cannot prove the turn's span or message, so the daemon must
/// judge the settlement.
#[test]
fn an_autonomous_settle_whose_start_was_evicted_is_not_reported() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::HarnessTurnStarted { started_at_ms: 1 })
        .unwrap();
    let start = relay
        .snapshot
        .autonomous_harness_turn()
        .expect("the harness turn is open")
        .first_ordinal;
    for _ in 0..(mj_core::relay::RELAY_HOT_EVENT_CAPACITY + 1) {
        record_chunk(&mut relay, "answer ");
        relay.flush_pending_text_chunk().unwrap();
    }
    assert!(
        relay
            .hot_events
            .front()
            .is_some_and(|event| event.ordinal > start),
        "the turn's start must be outside the retained hot events"
    );
    relay.rebuild_local_turn();
    assert_eq!(
        relay.local_turn.start_position, None,
        "replay never observed the evicted start"
    );
    relay.settle_harness_turn(None, "end_turn").unwrap();
    assert!(
        relay.take_reportable_local_finish().is_none(),
        "the daemon owns a finish whose start this replay cannot prove"
    );
}

/// ACP can reuse an explicit message id after another message or a tool call
/// interrupted it. The projection then keeps that id's earlier item, so the
/// current segment is only a suffix of the canonical message; without a
/// handback the daemon must report the whole materialized message.
#[test]
fn a_resumed_message_id_defers_to_the_daemon_without_a_handback() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk_with_id(&mut relay, "first answer", "msg-1");
    record_chunk_with_id(&mut relay, "second answer", "msg-2");
    record_chunk_with_id(&mut relay, "resumed answer", "msg-1");
    assert!(
        complete_prompt(&mut relay, "prompt-turn").is_none(),
        "a resumed message id must defer to the canonical materialized message"
    );
}

/// The resumed-id deferral protects `last_message()` only; a handback names the
/// report explicitly and still reports locally.
#[test]
fn a_resumed_message_id_still_reports_a_recorded_handback() {
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION, "test").unwrap();
    relay.set_handback_tool(true);
    start_prompt(&mut relay, "prompt-turn", "do the work");
    record_chunk_with_id(&mut relay, "first answer", "msg-1");
    record_chunk_with_id(&mut relay, "second answer", "msg-2");
    record_chunk_with_id(&mut relay, "resumed answer", "msg-1");
    submit_relay(
        &mut relay,
        "local-handback-report",
        RelayCommand::RecordLocalHandback {
            handback: mj_core::subagent::SubagentHandback {
                command_id: "prompt-turn".into(),
                message: "the explicit report".into(),
                recorded_at_ms: 1,
            },
        },
    );
    let finish =
        complete_prompt(&mut relay, "prompt-turn").expect("a handback reports despite the resume");
    assert_eq!(finish.command_id, "prompt-turn");
    assert_eq!(
        finish.handback_message.as_deref(),
        Some("the explicit report")
    );
    assert_eq!(
        finish.last_assistant_message.as_deref(),
        Some("resumed answer"),
        "the handback wins even though the local segment is a suffix"
    );
}
