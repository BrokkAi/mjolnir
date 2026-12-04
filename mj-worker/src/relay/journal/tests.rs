use agent_client_protocol::v1::schema::{ContentBlock, ContentChunk, SessionUpdate};
use mj_core::relay::RESTORED_RELAY_SEED_FILE;
use serde_json::Value;

use super::*;
use crate::relay::test_support::*;
use crate::relay::{
    ClaimedRelayCommand, RELAY_EVENT_FORMAT_V1, RELAY_EVENT_GENESIS_DIGEST, RelayCommandKind,
    RelayCommandOutcome, RelayCursor, RelayErrorCode, RelayErrorDetail, RelayExecutionState,
    RelayProtocolError, RelayRequest, RelayResponseBody, RelayResponsePayload, TurnInterruptTarget,
};

#[test]
fn guardian_reviews_survive_journal_replay_without_duplicating_pending_verdicts() {
    use mj_core::guardian::{Outcome, PriorGuardianReview};

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "original".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let review = |id: &str| PriorGuardianReview {
        review_id: Some(id.into()),
        tool: "Bash".into(),
        action_summary: id.into(),
        outcome: Outcome::Deny,
        risk_level: None,
        user_authorization: None,
        rationale: None,
    };
    let first = review("one");
    let second = review("two");
    let expected = vec![first.clone(), second.clone()];
    let context = relay.turn_context();
    for review in &expected {
        context.record_prior_guardian_review(review.clone());
    }
    // Echo the first settled verdict while the second is still in flight.
    for review in [first, second.clone(), second] {
        relay
            .record_observation(RelayObservation::GuardianReviewed { review })
            .unwrap();
        assert_eq!(context.prior_guardian_reviews(), expected);
    }
    assert_eq!(relay.snapshot.prior_guardian_reviews(), expected);

    drop(relay);
    std::fs::remove_file(temp.path().join(RELAY_STATE_FILE)).unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(relay.turn_context().prior_guardian_reviews(), expected);
    assert_eq!(relay.snapshot.prior_guardian_reviews(), expected);

    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Codex);
    submit_relay(&mut relay, "clear-context", RelayCommand::ClearContext);
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "clear-context",
            RelayCommandOutcome::ContextCleared {
                native_session_id: "new-native-session".into(),
                memory: None,
            },
        )
        .unwrap();
    assert!(relay.turn_context().prior_guardian_reviews().is_empty());
    assert!(relay.snapshot.prior_guardian_reviews().is_empty());
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert!(relay.turn_context().prior_guardian_reviews().is_empty());
}

// Hard-won: b62fe3b: later notices evicted the turn facts still read by the process watcher.
#[test]
fn current_turn_work_receipt_survives_acknowledged_control_flood_and_restart() {
    use mj_core::work_facts::{Observed, ProcessFacts, ProcessIdentity, WorkFacts};
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    submit_relay(&mut relay, "watched-turn", prompt("start background work"));
    relay.claim_pending_commands(true).unwrap();
    let process = ProcessIdentity {
        pid: 4242,
        start: "same-process".into(),
    };
    relay
        .record_command_completed(
            "watched-turn",
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                diagnostic: None,
                usage: None,
                work_facts: Some(Box::new(WorkFacts {
                    observed_at_ms: 77,
                    processes: Observed::Known(ProcessFacts {
                        running: 1,
                        shown: Vec::new(),
                        omitted: 1,
                        identities: vec![process.clone()],
                        unattributed: 0,
                    }),
                    worktree: Observed::unavailable("not inspected"),
                })),
            },
        )
        .unwrap();
    for index in 0..=mj_core::relay::RELAY_RETRY_ID_RETENTION {
        submit_relay(
            &mut relay,
            &format!("work-notice-{index}"),
            RelayCommand::RecordNotice {
                text: "later notice".into(),
            },
        );
    }
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "ack-work-notices", through);
    relay.flush_for_clean_shutdown().unwrap();
    assert!(
        !relay
            .snapshot
            .handled_commands
            .contains_key("work-notice-0")
    );
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    assert_eq!(relay.watched_work().unwrap().1, vec![process]);
}

// Hard-won: 806b123: a crash during ACK cleanup left sealed history below the durable cut.
#[test]
fn acknowledged_worker_reopens_after_interrupted_sealed_segment_cleanup() {
    for replacement_installed in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
        for _ in 0..40 {
            relay
                .record_observation(RelayObservation::Warning {
                    message: "x".repeat(64 * 1024),
                })
                .unwrap();
        }
        let old_segment = relay.journal_spans.first().unwrap().path.clone();
        assert_eq!(old_segment.extension().unwrap(), "gz");
        let leftover = fs::read(&old_segment).unwrap();
        let old_active = fs::read(
            temp.path()
                .join(RELAY_JOURNAL_DIR)
                .join(RELAY_ACTIVE_SEGMENT),
        )
        .unwrap();
        let frontier = relay.latest_ordinal();
        let digest = relay.latest_digest().to_owned();
        let response = acknowledge_relay(&mut relay, "collect-before-crash", frontier);
        assert!(matches!(
            response.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Acknowledged { .. }
            }
        ));
        relay.flush_for_clean_shutdown().unwrap();
        assert_eq!(
            fs::metadata(
                temp.path()
                    .join(RELAY_JOURNAL_DIR)
                    .join(RELAY_ACTIVE_SEGMENT)
            )
            .unwrap()
            .len(),
            0
        );
        drop(relay);
        // The snapshot and empty active replacement are durable, but deletion of
        // this already covered sealed file did not finish before the worker died.
        fs::write(&old_segment, leftover).unwrap();
        if !replacement_installed {
            fs::write(
                temp.path()
                    .join(RELAY_JOURNAL_DIR)
                    .join(RELAY_ACTIVE_SEGMENT),
                old_active,
            )
            .unwrap();
        }
        let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
        assert_eq!(relay.latest_ordinal(), frontier);
        assert_eq!(relay.latest_digest(), digest);
        let retried = acknowledge_relay(&mut relay, "retry-identical-ack", frontier);
        relay.garbage_collect_relay_history().unwrap();
        assert!(matches!(
            retried.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Acknowledged { .. }
            }
        ));
        assert!(
            !old_segment.exists(),
            "the same ACK must remove physical leftovers after reopen"
        );
        assert_eq!(
            fs::metadata(
                temp.path()
                    .join(RELAY_JOURNAL_DIR)
                    .join(RELAY_ACTIVE_SEGMENT)
            )
            .unwrap()
            .len(),
            0
        );
        relay
            .record_observation(RelayObservation::Warning {
                message: "after restart".into(),
            })
            .unwrap();
        assert_eq!(
            relay.events_after(frontier, &digest).unwrap()[0].ordinal,
            frontier + 1
        );
    }
}

// Hard-won: 581ae9e: catch-up ACK decompressed damaged segments already covered by its cursor.
#[test]
fn acknowledgement_discards_unreadable_covered_segments_without_reading_them() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    for _ in 0..80 {
        relay
            .record_observation(RelayObservation::Warning {
                message: "x".repeat(64 * 1024),
            })
            .unwrap();
    }
    let covered = relay.journal_spans.first().unwrap();
    assert_eq!(covered.path.extension().unwrap(), "gz");
    let through = relay.latest_ordinal() - 1;
    let digest = relay.digest_at(through).unwrap().unwrap();
    fs::write(&covered.path, b"damaged compressed history").unwrap();
    let response = relay.handle(relay_request(
        "ack-damaged-prefix",
        RelayRequest::Acknowledge {
            through_ordinal: through,
            through_digest: digest.clone(),
        },
    ));
    assert!(
        matches!(
            response.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Acknowledged { .. }
            }
        ),
        "{response:?}"
    );
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "new").unwrap();
    let events = relay.events_after(through, &digest).unwrap();
    assert_eq!(events.first().unwrap().ordinal, through + 1);
    assert_eq!(events.last().unwrap().ordinal, 80);
}

/// Streamed chunk cost, measured both ways in one process so a loaded
/// machine cannot flatter either policy. Run with
/// `cargo test --lib worker::journal::tests::streamed_chunk_append_cost
/// -- --ignored --nocapture`.
#[test]
#[ignore = "timing measurement, not a behavior assertion"]
fn streamed_chunk_append_cost() {
    const BACKLOG: usize = 40;
    const CHUNKS: usize = 200;
    const ROUNDS: u32 = 3;

    fn stream_chunks(stage_every_append: bool) -> (std::time::Duration, usize) {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        // Give the snapshot the weight a real session carries: a queue of
        // prompts the checkpoint has not pruned yet.
        for index in 0..BACKLOG {
            submit_relay(
                &mut relay,
                &format!("backlog-command-{index:04}"),
                prompt(&"q".repeat(4096)),
            );
        }
        let snapshot_bytes = fs::read(temp.path().join(RELAY_STATE_FILE)).unwrap().len();
        relay.stage_snapshot_every_append = stage_every_append;

        let chunk = "token ".repeat(40);
        let started = std::time::Instant::now();
        for _ in 0..CHUNKS {
            relay
                .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                    ContentBlock::from(chunk.clone()),
                )))
                .unwrap();
        }
        (started.elapsed(), snapshot_bytes)
    }

    let mut amortized = std::time::Duration::ZERO;
    let mut every_append = std::time::Duration::ZERO;
    let mut snapshot_bytes = 0;
    for _ in 0..ROUNDS {
        let (elapsed, bytes) = stream_chunks(false);
        amortized += elapsed;
        snapshot_bytes = bytes;
        every_append += stream_chunks(true).0;
    }

    // What one redundant snapshot write costs: the collection that follows
    // an advancing acknowledgement used to pay exactly this.
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    for index in 0..BACKLOG {
        submit_relay(
            &mut relay,
            &format!("backlog-command-{index:04}"),
            prompt(&"q".repeat(4096)),
        );
    }
    let started = std::time::Instant::now();
    for _ in 0..CHUNKS {
        relay.persist_snapshot().unwrap();
    }
    let persists = started.elapsed();

    let appends = CHUNKS as u32 * ROUNDS;
    println!(
        "snapshot {snapshot_bytes} bytes, {appends} chunk appends per policy\n  \
             snapshot per append: {every_append:?} ({:?}/append)\n  \
             amortized:           {amortized:?} ({:?}/append)\n  \
             one snapshot write:  {:?}",
        every_append / appends,
        amortized / appends,
        persists / u32::try_from(CHUNKS).unwrap(),
    );
}

fn persisted_relay_snapshot(root: &Path) -> RelaySnapshot {
    serde_json::from_slice(&fs::read(root.join(RELAY_STATE_FILE)).unwrap()).unwrap()
}

#[test]
fn revision_16_snapshot_and_journal_replay_legacy_mailbox_text() {
    use serde::Serialize;
    use sha2::{Digest, Sha256};

    let snapshot_root = tempfile::tempdir().unwrap();
    let mut snapshot =
        serde_json::to_value(mj_core::relay::RelaySnapshot::new(SESSION.to_owned())).unwrap();
    snapshot["format_version"] = serde_json::json!(16);
    snapshot["pending_mailbox_events"] = serde_json::json!([{
        "key":"legacy:snapshot",
        "source":"github",
        "wake":false,
        "text":"event from revision-16 snapshot",
        "created_at_ms":10
    }]);
    fs::write(
        snapshot_root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&snapshot).unwrap(),
    )
    .unwrap();
    let snapshot_relay = DurableRelay::open(snapshot_root.path(), SESSION, "test").unwrap();
    assert_eq!(
        snapshot_relay.snapshot.format_version,
        mj_core::relay::RELAY_STATE_VERSION
    );
    assert_eq!(
        snapshot_relay.snapshot.pending_mailbox_events[0].body,
        mj_core::mailbox::MailboxEventBody::PlainText {
            text: "event from revision-16 snapshot".into()
        }
    );

    #[derive(Serialize, Clone)]
    struct LegacyEvent {
        key: String,
        source: String,
        wake: bool,
        text: String,
        created_at_ms: u64,
    }

    #[derive(Serialize, Clone)]
    #[serde(tag = "type", content = "data", rename_all = "snake_case")]
    enum LegacyCommand {
        DeliverMailboxEvent { event: LegacyEvent },
    }

    #[derive(Serialize, Clone)]
    #[serde(tag = "type", content = "data", rename_all = "snake_case")]
    enum LegacyObservation {
        CommandQueued {
            command_id: String,
            command: LegacyCommand,
            created_at_ms: i64,
        },
    }

    #[derive(Serialize)]
    struct DigestPayload<'a> {
        ordinal: u64,
        recorded_at_ms: i64,
        #[serde(skip_serializing_if = "Option::is_none")]
        command_id: Option<&'a str>,
        observation: &'a LegacyObservation,
    }

    let journal_root = tempfile::tempdir().unwrap();
    let journal = journal_root.path().join(RELAY_JOURNAL_DIR);
    fs::create_dir_all(&journal).unwrap();
    let mut revision_16 =
        serde_json::to_value(mj_core::relay::RelaySnapshot::new(SESSION.to_owned())).unwrap();
    revision_16["format_version"] = serde_json::json!(16);
    fs::write(
        journal_root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&revision_16).unwrap(),
    )
    .unwrap();

    let observation = LegacyObservation::CommandQueued {
        command_id: "legacy-journal-command".into(),
        command: LegacyCommand::DeliverMailboxEvent {
            event: LegacyEvent {
                key: "legacy:journal".into(),
                source: "github".into(),
                wake: false,
                text: "event from revision-16 journal".into(),
                created_at_ms: 20,
            },
        },
        created_at_ms: 20,
    };
    let payload = DigestPayload {
        ordinal: 1,
        recorded_at_ms: 20,
        command_id: Some("legacy-journal-command"),
        observation: &observation,
    };
    let mut digest = Sha256::new();
    digest.update(mj_core::relay::RELAY_EVENT_DIGEST_DOMAIN_V2);
    digest.update(serde_json::to_vec(&payload).unwrap());
    let record = serde_json::json!({
        "format": 2,
        "ordinal": 1,
        "digest": mj_core::hex::lower_hex(digest.finalize()),
        "recorded_at_ms": 20,
        "command_id": "legacy-journal-command",
        "observation": observation,
    });
    fs::write(
        journal.join(RELAY_ACTIVE_SEGMENT),
        format!("{}\n", serde_json::to_string(&record).unwrap()),
    )
    .unwrap();

    let journal_relay = DurableRelay::open(journal_root.path(), SESSION, "test").unwrap();
    assert!(journal_relay.latest_ordinal() >= 1);
    assert_eq!(
        journal_relay.snapshot.format_version,
        mj_core::relay::RELAY_STATE_VERSION
    );
    assert!(
        journal_relay
            .snapshot
            .pending_mailbox_events
            .iter()
            .any(|event| event.key == "legacy:journal"
                && event.body
                    == mj_core::mailbox::MailboxEventBody::PlainText {
                        text: "event from revision-16 journal".into()
                    })
    );
}

/// A relay that dies mid-turn keeps every chunk it acknowledged, and the
/// relay that reopens republishes the frontier it replayed.
// Hard-won: ce467bc6f: restoring tails closed an open reply and lost its prefix on the next chunk.
#[test]
fn a_relay_that_dies_mid_stream_recovers_its_unpersisted_chunks() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    // The prompt stays promoted but unclaimed, so recovery has no in-flight
    // ACP command to interrupt and the frontier is exactly what was
    // journaled.
    submit_relay(&mut relay, "interrupted-prompt", prompt("stream"));
    for index in 0..8 {
        relay
            .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                ContentBlock::from(format!("chunk {index}")),
            )))
            .unwrap();
    }
    relay.flush_pending_text_chunk().unwrap();
    let frontier = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    // No teardown: the process is gone before anything else is written.
    drop(relay);

    let mut reopened = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(reopened.latest_ordinal(), frontier);
    assert_eq!(reopened.latest_digest(), digest);
    assert_eq!(
        reopened
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .len(),
        usize::try_from(frontier).unwrap()
    );
    assert_eq!(
        persisted_relay_snapshot(temp.path()).latest_ordinal,
        frontier,
        "recovery must republish the frontier it replayed"
    );
    reopened
        .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from("chunk 8"),
        )))
        .unwrap();
    reopened.flush_pending_text_chunk().unwrap();
    let evidence = reopened.turn_context().evidence(
        mj_core::config::HarnessKind::Codex,
        mj_core::activity::verdict::TurnPhase::Running,
        &mj_core::activity::ActivityFacts::default(),
        0,
    );
    assert_eq!(
        evidence.assistant_text_tail,
        (0..9)
            .map(|index| format!("chunk {index}"))
            .collect::<String>()
    );
}

/// A catch-up acknowledgement wrote `relay-state.json` twice: once for the
/// ACK, then again for a collection that had nothing to collect.
#[test]
fn an_acknowledgement_with_nothing_to_collect_does_not_rewrite_the_snapshot() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    // Pin retained history at a verified checkpoint and let the collection
    // that follows it finish.
    let ready = ready_checkpoint(&mut relay, "catch-up-barrier");
    acknowledge_relay(&mut relay, "ack-catch-up-barrier", ready.ordinal);
    submit_relay(
        &mut relay,
        "complete-catch-up",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "catch-up-barrier".into(),
        },
    );
    relay
        .record_observation(RelayObservation::Warning {
            message: "streamed past the floor".into(),
        })
        .unwrap();
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "ack-catch-up", through);

    // From here any snapshot write fails, so a redundant one is visible.
    let state_path = temp.path().join(RELAY_STATE_FILE);
    fs::remove_file(&state_path).unwrap();
    fs::create_dir(&state_path).unwrap();
    let repeated = acknowledge_relay(&mut relay, "ack-catch-up-again", through);
    assert!(
        matches!(
            repeated.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Acknowledged {
                    through_ordinal,
                    ..
                }
            } if through_ordinal == through
        ),
        "history collection rewrote an unchanged snapshot: {:?}",
        repeated.body
    );
}

#[test]
fn restart_finishes_a_durably_accepted_queue_removal() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("active"));
    submit_relay(&mut relay, "queued-prompt", prompt("remove me"));
    relay
        .append_relay_event(
            Some("remove-after-crash"),
            RelayObservation::CommandQueued {
                command_id: "remove-after-crash".into(),
                command: RelayCommand::RemoveQueuedPrompt {
                    queued_command_id: "queued-prompt".into(),
                },
                created_at_ms: epoch_millis(),
                insert_at_front: false,
            },
        )
        .unwrap();
    drop(relay);

    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(relay.operational_state().queued_prompts.is_empty());
    assert!(retained_events(&relay).iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandCompleted {
            command_id,
            outcome: RelayCommandOutcome::QueueChanged { removed_command_ids },
         ..} if command_id == "remove-after-crash"
            && removed_command_ids == &["queued-prompt".to_owned()]
    )));
}

#[test]
fn restart_finishes_a_durably_accepted_queue_clear() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "active-prompt", prompt("active"));
    submit_relay(&mut relay, "queued-one", prompt("one"));
    submit_relay(&mut relay, "queued-two", prompt("two"));
    relay
        .append_relay_event(
            Some("clear-after-crash"),
            RelayObservation::CommandQueued {
                command_id: "clear-after-crash".into(),
                command: RelayCommand::ClearQueuedPrompts,
                created_at_ms: epoch_millis(),
                insert_at_front: false,
            },
        )
        .unwrap();
    drop(relay);

    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(relay.operational_state().queued_prompts.is_empty());
    assert!(retained_events(&relay).iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandCompleted {
            command_id,
            outcome: RelayCommandOutcome::QueueChanged { removed_command_ids },
         ..} if command_id == "clear-after-crash"
            && removed_command_ids
                == &["queued-one".to_owned(), "queued-two".to_owned()]
    )));
}

#[test]
fn restart_finishes_checkpoint_completion_before_releasing_ownerless_barriers() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let ready = ready_checkpoint(&mut relay, "barrier-command");
    relay
        .append_relay_event(
            Some("complete-after-crash"),
            RelayObservation::CommandQueued {
                command_id: "complete-after-crash".into(),
                command: RelayCommand::CompleteCheckpoint {
                    barrier_command_id: "barrier-command".into(),
                },
                created_at_ms: epoch_millis(),
                insert_at_front: false,
            },
        )
        .unwrap();
    drop(relay);

    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.snapshot.recovery_floor_ordinal, ready.ordinal);
    assert!(relay.snapshot.checkpoint_barrier.is_none());
    assert!(!retained_events(&relay).iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandInterrupted { command_id, .. }
            if command_id == "barrier-command"
    )));
}

#[test]
fn restart_interrupts_ownerless_checkpoint_but_preserves_accepted_close() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let expected = ready_checkpoint(&mut relay, "close-barrier");
    submit_relay(
        &mut relay,
        "accepted-close",
        RelayCommand::Close {
            barrier_command_id: "close-barrier".into(),
            expected,
        },
    );
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert!(retained_events(&relay).iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandInterrupted {
            command_id,
            command: RelayCommandKind::BeginCheckpoint,
            reason: Some(mj_core::event_outcome::OutcomeReason::OwnerLostOnRestart),
            ..
        } if command_id == "close-barrier"
    )));
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Closing
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert!(matches!(
        claimed.as_slice(),
        [ClaimedRelayCommand {
            command_id,
            command: RelayCommand::Close { .. },
            ..
        }] if command_id == "accepted-close"
    ));
}

#[test]
fn relay_command_submission_is_idempotent_across_restart() {
    let temp = tempfile::tempdir().unwrap();
    let first_ordinal;
    {
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        first_ordinal = submit_relay(&mut relay, "stable-command", prompt("once"));
    }
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let repeated = submit_relay(&mut relay, "stable-command", prompt("once"));
    assert_eq!(repeated, first_ordinal);
    assert_eq!(
        retained_events(&relay)
            .iter()
            .filter(|event| matches!(
                &event.observation,
                RelayObservation::CommandQueued { command_id, .. }
                    if command_id == "stable-command"
            ))
            .count(),
        1
    );

    let response = relay.handle(relay_request(
        "request-conflict",
        RelayRequest::Submit {
            command_id: "stable-command".into(),
            command: prompt("different"),
        },
    ));
    assert!(matches!(
        response.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidRequest,
                ..
            }
        }
    ));
}

#[test]
fn command_idempotency_survives_ack_until_checkpoint_covers_terminal_event() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let accepted = submit_relay(&mut relay, "checkpointed-command", prompt("once"));
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "checkpointed-command"
    );
    relay
        .record_command_completed(
            "checkpointed-command",
            RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    let terminal = relay.latest_ordinal();
    attach_relay(&mut relay, "attach-idempotency", 0);
    acknowledge_relay(&mut relay, "ack-idempotency", terminal);
    assert_eq!(
        submit_relay(&mut relay, "checkpointed-command", prompt("once")),
        accepted,
        "ACK must not prune the stable command ID"
    );

    cover_with_checkpoint(&mut relay, "idempotency-barrier");
    assert_eq!(
        submit_relay(&mut relay, "checkpointed-command", prompt("once")),
        accepted,
        "a checkpoint alone must not forget a recent command ID"
    );
}

/// Submit, dispatch and finish one prompt, returning its acceptance ordinal.
fn complete_prompt(relay: &mut DurableRelay, command_id: &str) -> u64 {
    let accepted = submit_relay(relay, command_id, prompt(command_id));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed[0].command_id, command_id);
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
    accepted
}

/// Acknowledge everything and complete a checkpoint that covers it, which is
/// what lets journal collection prune below the new frontier.
fn cover_with_checkpoint(relay: &mut DurableRelay, barrier: &str) {
    let latest = relay.latest_ordinal();
    attach_relay(relay, &format!("attach-{barrier}"), 0);
    acknowledge_relay(relay, &format!("ack-{barrier}"), latest);
    let ready = ready_checkpoint(relay, barrier);
    acknowledge_relay(relay, &format!("ack-ready-{barrier}"), ready.ordinal);
    submit_relay(
        relay,
        &format!("complete-{barrier}"),
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: barrier.into(),
        },
    );
}

// Hard-won: 50a0277d2: retained terminal bodies exceeded the worker snapshot budget.
#[test]
fn only_the_newest_terminal_command_ids_survive_collection() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let oldest = complete_prompt(&mut relay, "oldest-command");
    let second = complete_prompt(&mut relay, "second-command");
    for n in 0..crate::relay::journal::RETAINED_TERMINAL_COMMANDS - 1 {
        let command_id = format!("filler-command-{n}");
        submit_relay(&mut relay, &command_id, prompt(&"x".repeat(25 * 1024)));
        relay.claim_pending_commands(true).unwrap();
        relay
            .record_command_completed(
                &command_id,
                RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            )
            .unwrap();
    }
    cover_with_checkpoint(&mut relay, "ring-barrier");
    assert!(
        !relay
            .snapshot
            .handled_commands
            .contains_key("oldest-command"),
        "the oldest terminal ID beyond the retained count is pruned"
    );
    assert_eq!(
        submit_relay(&mut relay, "second-command", prompt("second-command")),
        second,
        "the newest retained IDs still answer a retry with the original acceptance"
    );
    let state_path = temp.path().join(RELAY_STATE_FILE);
    assert!(
        fs::metadata(&state_path).unwrap().len() < 1024 * 1024,
        "512 retained receipts must stay far below the snapshot budget"
    );
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let retained_id = format!("filler-command-{}", RETAINED_TERMINAL_COMMANDS - 2);
    let accepted = relay.snapshot.handled_commands[&retained_id].accepted_ordinal;
    let before = relay.latest_ordinal();
    assert_eq!(
        submit_relay(&mut relay, &retained_id, prompt(&"x".repeat(25 * 1024))),
        accepted
    );
    assert_eq!(
        relay.latest_ordinal(),
        before,
        "a retained retry must append no work"
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert!(
        relay
            .submit_command(&retained_id, prompt("different body"))
            .unwrap()
            .is_err()
    );
    assert!(
        submit_relay(&mut relay, "oldest-command", prompt("oldest-command")) > oldest,
        "a pruned ID is a new command again"
    );
}

#[test]
fn restart_redispatches_a_promoted_configuration_change() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "config-command", set_config("model", "sonnet"));
    // The change was started but never handed to ACP.
    assert!(queued_command_ids(&relay).is_empty());
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "config-command");
    assert!(matches!(claimed[0].command, RelayCommand::SetConfig { .. }));
}

#[test]
fn restart_adopts_a_config_accepted_outside_the_durable_queue() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    // The prompt is started but never handed to ACP, so restarting keeps
    // it active instead of interrupting it.
    submit_relay(&mut relay, "active-prompt", prompt("running"));
    submit_relay(&mut relay, "config-queued", set_config("model", "sonnet"));
    drop(relay);

    // Rewrite the durable snapshot the way an older relay wrote it: the
    // configuration change is accepted, but not in the command queue.
    let state_path = temp.path().join(RELAY_STATE_FILE);
    let mut state: Value = serde_json::from_slice(&fs::read(&state_path).unwrap()).unwrap();
    state["queued_prompts"]
        .as_array_mut()
        .unwrap()
        .retain(|queued| queued["command_id"] != "config-queued");
    fs::write(&state_path, serde_json::to_vec(&state).unwrap()).unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(queued_command_ids(&relay), ["config-queued"]);
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "active-prompt"
    );
    finish_prompt(&mut relay, "active-prompt");
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "config-queued"
    );
}

#[test]
fn acknowledgement_garbage_collects_without_a_checkpoint() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "remember me".into(),
        })
        .unwrap();
    let attach = attach_relay(&mut relay, "attach-1", 0);
    assert!(matches!(
        attach.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Attached {
                ref events,
                through_ordinal: 1,
                ..
            }
        } if events.len() == 1
    ));
    let acknowledged = acknowledge_relay(&mut relay, "ack-1", 1);
    assert!(matches!(
        acknowledged.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Acknowledged {
                through_ordinal: 1,
                ..
            }
        }
    ));
    assert_eq!(
        retained_events(&relay).len(),
        0,
        "ACK is the durable journal retention boundary"
    );

    let ready = ready_checkpoint(&mut relay, "gc-barrier");
    acknowledge_relay(&mut relay, "ack-checkpoint", ready.ordinal);
    submit_relay(
        &mut relay,
        "complete-checkpoint",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "gc-barrier".into(),
        },
    );
    assert!(
        retained_events(&relay)
            .iter()
            .all(|event| event.ordinal > ready.ordinal)
    );

    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let stale = attach_relay(&mut relay, "attach-stale", 0);
    assert!(matches!(
        stale.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::Desynchronized,
                detail: Some(RelayErrorDetail::Desynchronized {
                    earliest_available,
                    ..
                }),
                ..
            }
        } if earliest_available == ready.ordinal
    ));
}

#[test]
fn relay_recovers_an_event_fsynced_before_its_snapshot() {
    let temp = tempfile::tempdir().unwrap();
    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    drop(relay);
    let event = RelayEvent {
        format: RELAY_EVENT_FORMAT_V1,
        ordinal: 1,
        previous_digest: RELAY_EVENT_GENESIS_DIGEST.to_owned(),
        digest: String::new(),
        recorded_at_ms: epoch_millis(),
        command_id: None,
        observation: RelayObservation::Warning {
            message: "after journal fsync".into(),
        },
    };
    let event = RelayEvent {
        digest: relay_event_digest(&event).unwrap(),
        ..event
    };
    let path = temp
        .path()
        .join(RELAY_JOURNAL_DIR)
        .join(RELAY_ACTIVE_SEGMENT);
    let mut file = OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .unwrap();
    serde_json::to_writer(&mut file, &event).unwrap();
    file.write_all(b"\n").unwrap();
    file.sync_all().unwrap();

    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), 1);
    assert_eq!(
        relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap(),
        vec![event]
    );
}

// Hard-won: #1608: retrying after a short write joined the next event to the torn record.
#[test]
fn failed_journal_append_restores_the_boundary_before_retry() {
    for fault in [
        JournalAppendFault::PartialWrite {
            fail_rollback: false,
        },
        JournalAppendFault::DirectorySync,
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        let active = temp
            .path()
            .join(RELAY_JOURNAL_DIR)
            .join(RELAY_ACTIVE_SEGMENT);
        let observation = RelayObservation::Warning {
            message: "retryable observation".into(),
        };
        let (before, operation, failures) = match fault {
            JournalAppendFault::PartialWrite { .. } => {
                relay.record_observation(observation.clone()).unwrap();
                (fs::read(&active).unwrap(), "write record", 1)
            }
            // Check that an empty file left by the first rollback still needs
            // a directory sync on the second attempt.
            JournalAppendFault::DirectorySync => (Vec::new(), "sync journal directory", 2),
        };
        let frontier = relay.latest_ordinal();
        let digest = relay.latest_digest().to_owned();

        for _ in 0..failures {
            relay.journal_append_fault = Some(fault);
            let error = relay.record_observation(observation.clone()).unwrap_err();
            assert_eq!(
                error.downcast_ref::<std::io::Error>().unwrap().kind(),
                std::io::ErrorKind::StorageFull
            );
            assert!(format!("{error:#}").contains(&format!(
                "append relay event {} to {}: {operation}",
                frontier + 1,
                active.display()
            )));
            assert_eq!(fs::read(&active).unwrap(), before);
            assert_eq!(relay.latest_ordinal(), frontier);
            assert_eq!(relay.latest_digest(), digest);
        }

        assert_eq!(relay.record_observation(observation).unwrap(), frontier + 1);
        assert_eq!(
            relay
                .record_observation(RelayObservation::Warning {
                    message: "after retry".into(),
                })
                .unwrap(),
            frontier + 2
        );
        let len_after_append = active.metadata().unwrap().len();
        drop(relay);

        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        let attach = attach_relay(&mut relay, "attach-after-append-failure", 0);
        let RelayResponseBody::Ok {
            payload: RelayResponsePayload::Attached { events, .. },
        } = attach.body
        else {
            panic!("expected attach to succeed, got {:?}", attach.body);
        };
        assert_eq!(
            events.iter().map(|event| event.ordinal).collect::<Vec<_>>(),
            (1..=frontier + 2).collect::<Vec<_>>()
        );
        assert_eq!(active.metadata().unwrap().len(), len_after_append);
    }
}

// Hard-won: #1608: an unknown journal boundary after failed rollback must fence the writer.
#[test]
fn failed_journal_append_rollback_fences_later_appends() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let observation = RelayObservation::Warning {
        message: "journal observation".into(),
    };
    relay.record_observation(observation.clone()).unwrap();
    let active = temp
        .path()
        .join(RELAY_JOURNAL_DIR)
        .join(RELAY_ACTIVE_SEGMENT);
    let before = fs::read(&active).unwrap();
    let frontier = relay.latest_ordinal();
    relay.journal_append_fault = Some(JournalAppendFault::PartialWrite {
        fail_rollback: true,
    });
    let error = relay.record_observation(observation.clone()).unwrap_err();
    assert_eq!(
        error.downcast_ref::<std::io::Error>().unwrap().kind(),
        std::io::ErrorKind::StorageFull
    );
    let failure = format!("{error:#}");
    assert!(failure.contains("rollback failed"));
    assert!(failure.contains("truncate active segment: permission denied"));
    let torn = fs::read(&active).unwrap();
    assert!(torn.starts_with(&before) && torn.len() > before.len());
    assert!(!torn.ends_with(b"\n"));

    let error = relay.record_observation(observation).unwrap_err();
    assert!(error.to_string().contains("appends disabled"));
    assert!(error.to_string().contains(&failure));
    assert_eq!(fs::read(&active).unwrap(), torn);
    assert_eq!(relay.latest_ordinal(), frontier);
}

#[test]
fn relay_truncates_a_torn_active_tail_before_appending_again() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "durable prefix".into(),
        })
        .unwrap();
    let active = temp
        .path()
        .join(RELAY_JOURNAL_DIR)
        .join(RELAY_ACTIVE_SEGMENT);
    let durable_len = active.metadata().unwrap().len();
    drop(relay);

    let mut file = OpenOptions::new().append(true).open(&active).unwrap();
    file.write_all(br#"{"ordinal":2,"previous_digest":"#)
        .unwrap();
    file.sync_all().unwrap();
    drop(file);
    assert!(active.metadata().unwrap().len() > durable_len);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), 1);
    assert_eq!(active.metadata().unwrap().len(), durable_len);
    relay
        .record_observation(RelayObservation::Warning {
            message: "after repair".into(),
        })
        .unwrap();
    drop(relay);

    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), 2);
    assert_eq!(retained_events(&relay).len(), 2);
}

// Hard-won: 97bd9199: a torn writer append previously aborted read-only attach replay.
#[test]
fn a_read_only_replay_tolerates_a_torn_active_tail_and_serves_the_newest_record() {
    // An attach serving the hot segment can read it while the worker is
    // mid-append, catching a final record with no trailing newline. That
    // partial write must not fail the replay: every complete record —
    // including the most recent — has to be delivered, and the live file
    // must be left untouched for the writer to finish.
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join(RELAY_ACTIVE_SEGMENT);
    let mut file = File::create(&path).unwrap();
    let mut previous_digest = RELAY_EVENT_GENESIS_DIGEST.to_owned();
    for ordinal in 1..=3 {
        let event = RelayEvent {
            format: RELAY_EVENT_FORMAT_V1,
            ordinal,
            previous_digest: previous_digest.clone(),
            digest: String::new(),
            recorded_at_ms: epoch_millis(),
            command_id: None,
            observation: RelayObservation::Warning {
                message: format!("event {ordinal}"),
            },
        };
        let event = RelayEvent {
            digest: relay_event_digest(&event).unwrap(),
            ..event
        };
        previous_digest = event.digest.clone();
        serde_json::to_writer(&mut file, &event).unwrap();
        file.write_all(b"\n").unwrap();
    }
    // A torn, in-flight fourth record: content began but the closing bytes
    // and newline are not on disk yet.
    file.write_all(br#"{"ordinal":4,"previous_digest":"#)
        .unwrap();
    file.sync_all().unwrap();
    let len_before = path.metadata().unwrap().len();

    let mut seen = Vec::new();
    visit_relay_journal_file(&path, JournalReadMode::Strict, |event, _| {
        seen.push(event.ordinal);
        Ok(ControlFlow::Continue(()))
    })
    .expect("a read-only replay must tolerate a torn tail");

    assert_eq!(
        seen,
        vec![1, 2, 3],
        "every complete record, including the most recent, must be served"
    );
    assert_eq!(
        path.metadata().unwrap().len(),
        len_before,
        "a read-only replay must not truncate the live segment"
    );
}

#[test]
fn recover_mode_skips_a_corrupt_record_and_recovers_its_neighbours() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join(RELAY_ACTIVE_SEGMENT);
    fn write_event(file: &mut File, ordinal: u64, previous_digest: &mut String) {
        let event = RelayEvent {
            format: RELAY_EVENT_FORMAT_V1,
            ordinal,
            previous_digest: previous_digest.clone(),
            digest: String::new(),
            recorded_at_ms: ordinal as i64,
            command_id: None,
            observation: RelayObservation::Warning {
                message: format!("event {ordinal}"),
            },
        };
        let event = RelayEvent {
            digest: relay_event_digest(&event).unwrap(),
            ..event
        };
        *previous_digest = event.digest.clone();
        serde_json::to_writer(&mut *file, &event).unwrap();
        file.write_all(b"\n").unwrap();
    }

    let mut file = File::create(&path).unwrap();
    let mut previous_digest = RELAY_EVENT_GENESIS_DIGEST.to_owned();
    write_event(&mut file, 1, &mut previous_digest);
    let corrupt_offset = file.metadata().unwrap().len();
    // A corrupt interior record: terminated (has its newline) but not valid
    // JSON, so its bytes are unrecoverable.
    file.write_all(br#"{"ordinal":2,"observation": BROKEN"#)
        .unwrap();
    file.write_all(b"\n").unwrap();
    write_event(&mut file, 3, &mut previous_digest);
    file.sync_all().unwrap();

    // Strict aborts on the corrupt record.
    let strict = visit_relay_journal_file(&path, JournalReadMode::Strict, |_, _| {
        Ok(ControlFlow::Continue(()))
    });
    let error = strict.expect_err("strict reads must not pass a corrupt record");
    assert!(error.to_string().contains(&format!(
        "parse relay journal {} at byte offset {corrupt_offset}",
        path.display()
    )));

    // Recover skips it and delivers both intact neighbours, reporting one gap.
    let mut seen = Vec::new();
    let gaps = visit_relay_journal_file(&path, JournalReadMode::Recover, |event, _| {
        seen.push(event.ordinal);
        Ok(ControlFlow::Continue(()))
    })
    .expect("recovery must not fail on a corrupt record");
    assert_eq!(
        seen,
        vec![1, 3],
        "records either side of the corruption must be recovered"
    );
    assert_eq!(gaps.len(), 1, "the one corrupt record is reported as a gap");
}

#[test]
fn recovery_isolates_a_corrupt_record_at_every_position() {
    // "Recover everything that isn't actively corrupted": whichever single
    // record is corrupt, all the others come back and exactly one gap is
    // reported.
    const COUNT: u64 = 6;
    for corrupt_index in 1..=COUNT {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join(RELAY_ACTIVE_SEGMENT);
        let mut file = File::create(&path).unwrap();
        let mut previous_digest = RELAY_EVENT_GENESIS_DIGEST.to_owned();
        for ordinal in 1..=COUNT {
            if ordinal == corrupt_index {
                file.write_all(br#"{"ordinal":0,"observation": BROKEN"#)
                    .unwrap();
                file.write_all(b"\n").unwrap();
                continue;
            }
            let event = RelayEvent {
                format: RELAY_EVENT_FORMAT_V2,
                ordinal,
                previous_digest: String::new(),
                digest: String::new(),
                recorded_at_ms: ordinal as i64,
                command_id: None,
                observation: RelayObservation::Warning {
                    message: format!("event {ordinal}"),
                },
            };
            let event = RelayEvent {
                digest: relay_event_digest(&event).unwrap(),
                ..event
            };
            // v2 records self-hash; keep a running frontier only to mimic
            // the writer, though v2 does not fold it in.
            previous_digest = event.digest.clone();
            serde_json::to_writer(&mut file, &event).unwrap();
            file.write_all(b"\n").unwrap();
        }
        file.sync_all().unwrap();
        let _ = &previous_digest;

        let mut seen = Vec::new();
        let gaps = visit_relay_journal_file(&path, JournalReadMode::Recover, |event, _| {
            validate_relay_event_self(&event).unwrap();
            seen.push(event.ordinal);
            Ok(ControlFlow::Continue(()))
        })
        .expect("recovery must not fail on a corrupt record");
        let expected: Vec<u64> = (1..=COUNT).filter(|o| *o != corrupt_index).collect();
        assert_eq!(
            seen, expected,
            "every intact record must survive corruption at index {corrupt_index}"
        );
        assert_eq!(
            gaps.len(),
            1,
            "one gap for corruption at index {corrupt_index}"
        );
    }
}

#[test]
fn failed_gc_persistence_keeps_command_idempotency_in_memory() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let accepted = complete_prompt(&mut relay, "keep-idempotent");
    // Enough newer terminal commands that this one is due for pruning.
    for n in 0..crate::relay::journal::RETAINED_TERMINAL_COMMANDS {
        complete_prompt(&mut relay, &format!("newer-command-{n}"));
    }
    let terminal = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    relay.snapshot.acknowledged_through = terminal;
    relay.snapshot.acknowledged_digest.clone_from(&digest);
    relay.snapshot.recovery_floor_ordinal = terminal;
    relay.snapshot.recovery_floor_digest = digest;
    persist_relay_snapshot(&relay.root, &relay.snapshot).unwrap();
    relay.durable_acknowledged_through = terminal;

    let state_path = temp.path().join(RELAY_STATE_FILE);
    fs::remove_file(&state_path).unwrap();
    fs::create_dir(&state_path).unwrap();
    let error = relay.garbage_collect_relay_history().unwrap_err();
    assert!(format!("{error:#}").contains("relay-state.json"));
    assert!(
        relay
            .snapshot
            .handled_commands
            .contains_key("keep-idempotent")
    );
    assert_eq!(
        submit_relay(&mut relay, "keep-idempotent", prompt("keep-idempotent")),
        accepted
    );
}

#[test]
fn retry_resumes_a_relay_local_command_after_snapshot_persistence_failure() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let state_path = temp.path().join(RELAY_STATE_FILE);
    fs::remove_file(&state_path).unwrap();
    fs::create_dir(&state_path).unwrap();
    let command = RelayCommand::ClearQueuedPrompts;

    let failed = relay.handle(relay_request(
        "first-local-attempt",
        RelayRequest::Submit {
            command_id: "retry-local".into(),
            command: command.clone(),
        },
    ));
    assert!(matches!(
        failed.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::Internal,
                ..
            }
        }
    ));
    assert_eq!(
        relay.snapshot.dispatches["retry-local"].state,
        RelayDispatchState::Queued
    );
    assert!(retained_events(&relay).iter().any(|event| {
        event.command_id.as_deref() == Some("retry-local")
            && matches!(event.observation, RelayObservation::CommandQueued { .. })
    }));

    fs::remove_dir(&state_path).unwrap();
    let retried = relay.handle(relay_request(
        "retry-local-attempt",
        RelayRequest::Submit {
            command_id: "retry-local".into(),
            command,
        },
    ));
    assert!(matches!(
        retried.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Accepted { .. }
        }
    ));
    assert!(!relay.snapshot.dispatches.contains_key("retry-local"));
    assert!(
        relay.snapshot.handled_commands["retry-local"]
            .terminal_ordinal
            .is_some()
    );
}

#[test]
fn failed_ack_persistence_does_not_advance_durable_cursor() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "retain until durable".into(),
        })
        .unwrap();
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "deferred-ack", through);
    let state_path = temp.path().join(RELAY_STATE_FILE);
    fs::remove_file(&state_path).unwrap();
    fs::create_dir(&state_path).unwrap();
    assert!(relay.flush_for_clean_shutdown().is_err());
    assert_eq!(relay.durable_acknowledged_through, 0);
    assert_eq!(relay.hot_events.len(), 1);
    fs::remove_dir(&state_path).unwrap();
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.durable_acknowledged_through, through);
    assert_eq!(relay.retained_event_body_count(), 0);
}

#[test]
fn failed_claim_persistence_leaves_the_command_claimable() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    submit_relay(&mut relay, "claim-retry", prompt("run once"));
    assert_eq!(
        relay.snapshot.dispatches["claim-retry"].state,
        RelayDispatchState::Pending
    );
    let state_path = temp.path().join(RELAY_STATE_FILE);
    fs::remove_file(&state_path).unwrap();
    fs::create_dir(&state_path).unwrap();

    assert!(relay.claim_pending_commands(true).is_err());
    assert_eq!(
        relay.snapshot.dispatches["claim-retry"].state,
        RelayDispatchState::Pending
    );

    fs::remove_dir(&state_path).unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "claim-retry");
    assert_eq!(
        relay.snapshot.dispatches["claim-retry"].state,
        RelayDispatchState::InFlight
    );
}

/// A relay that truncated an event must still be able to reopen the
/// journal it wrote — the readback path bounds lines by the same budget.
// Hard-won: be7c009d: an oversized ACP observation previously made append fatal to the live worker.
#[test]
fn a_truncated_event_can_be_read_back_after_reopening() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from("y".repeat(3 * 1024 * 1024)),
        )))
        .unwrap();
    drop(relay);

    let reopened = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(reopened.latest_ordinal(), 1);
}

// The journal holds the full session transcript, so every file and directory
// it creates must be owner-only (#1409).
#[cfg(unix)]
#[test]
fn relay_journal_files_and_directories_are_owner_only() {
    use std::os::unix::fs::PermissionsExt;

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "transcript content".into(),
        })
        .unwrap();

    let journal = temp.path().join(RELAY_JOURNAL_DIR);
    let mode = |path: &Path| fs::metadata(path).unwrap().permissions().mode() & 0o777;
    assert_eq!(mode(&journal), 0o700);
    assert_eq!(mode(&journal.join(RELAY_ACTIVE_SEGMENT)), 0o600);
    assert_eq!(mode(&temp.path().join(RELAY_STATE_FILE)), 0o600);

    let mut metadata = relay
        .journal_spans
        .iter()
        .find(|span| span.path.ends_with(RELAY_ACTIVE_SEGMENT))
        .unwrap()
        .clone();
    seal_active_relay_segment(&journal, &mut metadata).unwrap();
    assert_eq!(mode(&metadata.path), 0o600);
    assert_eq!(mode(&journal.join(RELAY_ACTIVE_SEGMENT)), 0o600);
}

#[test]
fn sealed_relay_segments_replay_and_are_removed_after_acknowledgement() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "sealed".into(),
        })
        .unwrap();
    let mut metadata = relay
        .journal_spans
        .iter()
        .find(|span| span.path.ends_with(RELAY_ACTIVE_SEGMENT))
        .unwrap()
        .clone();
    seal_active_relay_segment(&temp.path().join(RELAY_JOURNAL_DIR), &mut metadata).unwrap();
    assert!(
        fs::read_dir(temp.path().join(RELAY_JOURNAL_DIR))
            .unwrap()
            .filter_map(|entry| entry.ok())
            .any(|entry| entry
                .path()
                .extension()
                .is_some_and(|extension| extension == "gz"))
    );
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(
        relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .len(),
        1
    );
    let _ = attach_relay(&mut relay, "attach-sealed", 0);
    let _ = acknowledge_relay(&mut relay, "ack-sealed", 1);
    relay.flush_for_clean_shutdown().unwrap();
    assert!(
        !fs::read_dir(temp.path().join(RELAY_JOURNAL_DIR))
            .unwrap()
            .filter_map(|entry| entry.ok())
            .any(|entry| entry
                .path()
                .extension()
                .is_some_and(|extension| extension == "gz"))
    );
}

#[test]
fn reopening_preserves_a_stale_active_copy_before_appending() {
    let temp = tempfile::tempdir().unwrap();
    let journal = temp.path().join(RELAY_JOURNAL_DIR);
    let active = journal.join(RELAY_ACTIVE_SEGMENT);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    for message in ["first", "second"] {
        relay
            .record_observation(RelayObservation::Warning {
                message: message.into(),
            })
            .unwrap();
    }
    relay.persist_snapshot().unwrap();
    drop(relay);

    let active_bytes = fs::read(&active).unwrap();
    let first_line_end = active_bytes.iter().position(|byte| *byte == b'\n').unwrap() + 1;
    let stale_bytes = active_bytes[..first_line_end].to_vec();
    let mut metadata = inspect_relay_journal_file(&active, false).unwrap().unwrap();
    seal_active_relay_segment(&journal, &mut metadata).unwrap();
    fs::write(&active, &stale_bytes).unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), 2);
    assert!(fs::read(&active).unwrap().is_empty());
    let archived = fs::read_dir(&journal)
        .unwrap()
        .filter_map(|entry| entry.ok().map(|entry| entry.path()))
        .find(|path| {
            path.file_name()
                .and_then(|name| name.to_str())
                .is_some_and(|name| name.starts_with("stale-active-"))
        })
        .expect("stale active journal was not preserved");
    assert_eq!(fs::read(archived).unwrap(), stale_bytes);

    relay
        .record_observation(RelayObservation::Warning {
            message: "third".into(),
        })
        .unwrap();
    assert_eq!(relay.latest_ordinal(), 3);
}

#[test]
fn replay_lazily_resolves_an_old_sealed_segment_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let journal = temp.path().join(RELAY_JOURNAL_DIR);
    let active = journal.join(RELAY_ACTIVE_SEGMENT);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let mut first_digest = None;
    for index in 0..=RELAY_HOT_EVENT_CAPACITY {
        relay
            .record_observation(RelayObservation::Warning {
                message: format!("event {index}"),
            })
            .unwrap();
        if index == 0 {
            first_digest = Some(relay.latest_digest().to_owned());
        }
        let span = relay
            .journal_spans
            .iter_mut()
            .find(|span| span.path == active)
            .unwrap();
        seal_active_relay_segment(&journal, span).unwrap();
    }
    relay.persist_snapshot().unwrap();
    drop(relay);

    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let events = relay
        .events_after(1, &first_digest.unwrap())
        .expect("old segment boundary should resolve from the next sealed segment");
    assert_eq!(events.first().unwrap().ordinal, 2);
}

#[test]
fn large_relay_history_stays_disk_backed_and_replays_across_segments() {
    const EVENT_COUNT: usize = 80;
    const MESSAGE_BYTES: usize = 64 * 1024;

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    for index in 0..EVENT_COUNT {
        relay
            .record_observation(RelayObservation::Warning {
                message: format!("{index:04}:{}", "x".repeat(MESSAGE_BYTES)),
            })
            .unwrap();
    }
    assert_eq!(relay.retained_event_body_count(), RELAY_HOT_EVENT_CAPACITY);
    assert!(
        fs::read_dir(temp.path().join(RELAY_JOURNAL_DIR))
            .unwrap()
            .filter_map(|entry| entry.ok())
            .filter(|entry| entry.path().extension().is_some_and(|ext| ext == "gz"))
            .count()
            >= 2,
        "test history did not cross multiple sealed journal files"
    );
    let expected_latest = relay.latest_ordinal();
    let expected_digest = relay.latest_digest().to_owned();
    drop(relay);

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), expected_latest);
    assert_eq!(relay.latest_digest(), expected_digest);
    assert_eq!(relay.retained_event_body_count(), RELAY_HOT_EVENT_CAPACITY);

    let mut cursor = RelayCursor {
        ordinal: 0,
        digest: RELAY_EVENT_GENESIS_DIGEST.into(),
    };
    let mut replayed = 0_usize;
    let mut pages = 0_usize;
    while cursor.ordinal < expected_latest {
        let response = relay.handle(relay_request(
            &format!("paged-replay-{pages}"),
            RelayRequest::Attach {
                after_ordinal: cursor.ordinal,
                after_digest: cursor.digest.clone(),
                known_state_digest: None,
            },
        ));
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::Attached {
                    events,
                    through_ordinal,
                    through_digest,
                    ..
                },
        } = response.body
        else {
            panic!("disk-backed replay failed: {:?}", response.body);
        };
        assert!(!events.is_empty());
        for event in &events {
            validate_relay_event(cursor.ordinal, &cursor.digest, event).unwrap();
            cursor.ordinal = event.ordinal;
            cursor.digest = event.digest.clone();
        }
        assert_eq!(cursor.ordinal, through_ordinal);
        assert_eq!(cursor.digest, through_digest);
        replayed += events.len();
        pages += 1;
    }
    assert_eq!(replayed, EVENT_COUNT);
    assert!(pages >= 2, "history unexpectedly fit in one replay page");
    assert_eq!(cursor.digest, expected_digest);
}

#[test]
fn reopening_does_not_decompress_historical_sealed_segments() {
    const EVENT_COUNT: usize = 80;
    const MESSAGE_BYTES: usize = 64 * 1024;

    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    for index in 0..EVENT_COUNT {
        relay
            .record_observation(RelayObservation::Warning {
                message: format!("{index:04}:{}", "x".repeat(MESSAGE_BYTES)),
            })
            .unwrap();
    }
    drop(relay);

    let mut sealed = fs::read_dir(temp.path().join(RELAY_JOURNAL_DIR))
        .unwrap()
        .filter_map(|entry| entry.ok().map(|entry| entry.path()))
        .filter(|path| path.extension().is_some_and(|extension| extension == "gz"))
        .collect::<Vec<_>>();
    sealed.sort();
    assert!(
        sealed.len() >= 3,
        "test history did not seal enough segments"
    );
    fs::write(&sealed[0], b"not a gzip stream").unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0")
        .expect("current snapshot should open without reading old transcript segments");
    let response = relay.handle(relay_request(
        "attach-corrupt-history",
        RelayRequest::Attach {
            after_ordinal: 0,
            after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            known_state_digest: None,
        },
    ));
    let RelayResponseBody::Error { error } = response.body else {
        panic!("corrupt history was served: {response:?}");
    };
    // Corrupt history is never served as valid data. Because readable
    // history exists past the corrupt segment, the relay answers with a
    // recovery cursor so the controller resynchronizes forward instead of
    // retrying the unreadable bytes forever.
    assert_eq!(error.code, RelayErrorCode::Desynchronized);
    let Some(RelayErrorDetail::Desynchronized {
        earliest_available,
        latest,
        ..
    }) = error.detail
    else {
        panic!("expected a desync recovery cursor: {error:?}");
    };
    assert!(
        earliest_available > 0,
        "recovery cursor must skip the corrupt segment, got {earliest_available}"
    );
    assert!(
        earliest_available < latest,
        "newer readable history must remain available: {earliest_available} < {latest}"
    );
}

// Hard-won: ce467bc6f: absent restored assessment history erased evidence replayed from the journal.
#[test]
fn restored_relay_continues_after_canonical_event_frontier() {
    let temp = tempfile::tempdir().unwrap();
    fs::write(
            restored_relay_seed_path(temp.path()),
            serde_json::to_vec(&serde_json::json!({
                "event_frontier": 41,
                "event_frontier_digest": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                "queued_prompts": [{
                    "command_id": "restored-command",
                    "content": [{"type": "text", "text": "continue offline"}],
                    "queued_at_ms": 1234
                }]
            }))
            .unwrap(),
        )
        .unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), 42);
    assert_eq!(relay.acknowledged_through(), 41);
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "restored-command"
    );
    let ordinal = relay
        .record_observation(RelayObservation::Warning {
            message: "restored".into(),
        })
        .unwrap();
    assert_eq!(ordinal, 43);

    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    assert_eq!(
        relay
            .events_after(
                41,
                "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
            )
            .unwrap()[0]
            .ordinal,
        42
    );
    // Hard-won: 7211dfd7b: an unavailable saved prompt became an initialized empty tail.
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "recovery-still-queued").unwrap();
    let recovery = relay
        .snapshot
        .queued_prompts
        .first()
        .unwrap()
        .command_id
        .clone();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    relay.claim_pending_commands(true).unwrap();
    assert_eq!(
        relay
            .turn_context()
            .evidence(
                mj_core::config::HarnessKind::Codex,
                mj_core::activity::verdict::TurnPhase::Running,
                &Default::default(),
                0,
            )
            .user_prompt_tail,
        "continue offline"
    );

    relay
        .record_command_completed(
            &recovery,
            RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                diagnostic: None,
                usage: None,
                work_facts: None,
            },
        )
        .unwrap();
    submit_relay(
        &mut relay,
        "post-restore-prompt",
        prompt("new work after restoration"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from("actual restored-session reply"),
        )))
        .unwrap();
    assert!(relay.snapshot.assessment_context.is_none());
    relay.flush_pending_text_chunk().unwrap();
    drop(relay);
    let relay = DurableRelay::open(temp.path(), SESSION, "reopened-without-assessment").unwrap();
    let evidence = relay.turn_context().evidence(
        mj_core::config::HarnessKind::Codex,
        mj_core::activity::verdict::TurnPhase::Running,
        &mj_core::activity::ActivityFacts::default(),
        0,
    );
    assert_eq!(evidence.user_prompt_tail, "new work after restoration");
    assert_eq!(
        evidence.assistant_text_tail,
        "actual restored-session reply"
    );
}

#[test]
fn restored_relay_rebuilds_a_queued_configuration_change() {
    let temp = tempfile::tempdir().unwrap();
    fs::write(
            restored_relay_seed_path(temp.path()),
            serde_json::to_vec(&serde_json::json!({
                "event_frontier": 41,
                "event_frontier_digest": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                "queued_prompts": [
                    {
                        "command_id": "restored-config",
                        "kind": {"set_config": {"key": "model", "value": "sonnet"}},
                        "content": [{"type": "text", "text": "/model sonnet"}],
                        "queued_at_ms": 1234
                    },
                    {
                        "command_id": "restored-prompt",
                        "content": [{"type": "text", "text": "continue offline"}],
                        "queued_at_ms": 1235
                    }
                ]
            }))
            .unwrap(),
        )
        .unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "restored-config");
    assert_eq!(
        claimed[0].command,
        set_config("model", "sonnet"),
        "a restored configuration change must not become a prompt"
    );

    relay
        .record_command_completed("restored-config", RelayCommandOutcome::Configured)
        .unwrap();
    assert_eq!(
        relay.claim_pending_commands(true).unwrap()[0].command_id,
        "restored-prompt"
    );
}

/// Session teardown deletes the worker root while its daemon may still be
/// alive. A durable write that recreated the root would leave a snapshot
/// with no journal behind it, and no later resume could reopen that.
// Hard-won: 2e7f5ec9: a detached worker recreated a closed session root and broke the next resume.
#[test]
fn relay_writes_fail_instead_of_recreating_a_deleted_worker_root() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker-root");
    let mut relay = DurableRelay::open(&root, SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "before teardown".into(),
        })
        .unwrap();
    let through = relay.latest_ordinal();
    let digest = relay.latest_digest().to_owned();
    fs::remove_dir_all(&root).unwrap();

    let acknowledged = relay.handle(relay_request(
        "acknowledge-after-teardown",
        RelayRequest::Acknowledge {
            through_ordinal: through,
            through_digest: digest,
        },
    ));
    assert!(matches!(acknowledged.body, RelayResponseBody::Ok { .. }));
    assert!(relay.flush_for_clean_shutdown().is_err());
    assert!(!root.exists(), "the snapshot write resurrected the root");

    assert!(
        relay
            .record_observation(RelayObservation::Warning {
                message: "after teardown".into(),
            })
            .is_err()
    );
    assert!(!root.exists(), "the journal append resurrected the root");
}

#[test]
fn restored_relay_rejects_an_invalid_canonical_frontier() {
    for seed in [
        // Unparseable frontier.
        br#"{"event_frontier":"forty-one"}"#.to_vec(),
        // Well-formed JSON whose digest is not a relay event digest.
        br#"{"event_frontier":41,"event_frontier_digest":"nope"}"#.to_vec(),
        // A non-genesis frontier claiming the genesis digest.
        format!(
            r#"{{"event_frontier":41,"event_frontier_digest":"{RELAY_EVENT_GENESIS_DIGEST}"}}"#
        )
        .into_bytes(),
    ] {
        let temp = tempfile::tempdir().unwrap();
        fs::write(restored_relay_seed_path(temp.path()), &seed).unwrap();
        let error = DurableRelay::open(temp.path(), SESSION, "1.0.0")
            .err()
            .expect("invalid frontier should fail");
        assert!(
            error.to_string().contains(RESTORED_RELAY_SEED_FILE),
            "{error:#}"
        );
        assert!(!temp.path().join(RELAY_STATE_FILE).exists());
    }
}

// Hard-won: 50a0277d2: terminal bodies made a worker's own snapshot impossible to reopen.
#[test]
fn oversized_legacy_terminal_ledger_opens_and_persists_compactly() {
    let temp = tempfile::tempdir().unwrap();
    let mut snapshot = serde_json::to_value(RelaySnapshot::new(SESSION.into())).unwrap();
    let command = prompt(&"x".repeat(25 * 1024));
    for index in 0..330 {
        let id = format!("legacy-{index}");
        snapshot["handled_commands"][&id] = serde_json::json!({
            "command": command,
            "accepted_ordinal": index * 2 + 1,
            "terminal_ordinal": index * 2 + 2
        });
        snapshot["dispatches"][&id] = serde_json::json!({
            "command": command,
            "state": "completed"
        });
    }
    snapshot["format_version"] = serde_json::json!(19);
    for field in [
        "latest_ordinal",
        "acknowledged_through",
        "recovery_floor_ordinal",
    ] {
        snapshot[field] = serde_json::json!(660);
    }
    for field in [
        "latest_digest",
        "acknowledged_digest",
        "recovery_floor_digest",
    ] {
        snapshot[field] = serde_json::json!("a".repeat(64));
    }
    let legacy = serde_json::to_vec_pretty(&snapshot).unwrap();
    assert!(legacy.len() > 16 * 1024 * 1024);
    let path = temp.path().join(RELAY_STATE_FILE);
    fs::write(&path, &legacy).unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let compact = fs::read(&path).unwrap();
    assert!(compact.len() < 256 * 1024);
    assert!(relay.snapshot.dispatches.is_empty());
    assert!(
        relay
            .snapshot
            .handled_commands
            .values()
            .all(|handled| handled.terminal_identity.is_some())
    );
    assert_eq!(submit_relay(&mut relay, "legacy-329", command), 659);
    assert_eq!(relay.latest_ordinal(), 660);
    drop(relay);
    DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
}

#[test]
fn revision_29_migrates_live_payloads_and_legacy_receipts_through_replay() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join(RELAY_STATE_FILE);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    // An otherwise unchanged open still commits the migration.
    let mut idle: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    idle["format_version"] = serde_json::json!(29);
    drop(relay);
    fs::write(&path, serde_json::to_vec(&idle).unwrap()).unwrap();
    relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(
        persisted_relay_snapshot(temp.path()).format_version,
        mj_core::relay::RELAY_STATE_VERSION
    );

    let mut old = prompt("uncompacted terminal body");
    if let RelayCommand::Prompt { prompt } = &mut old
        && let ContentBlock::Text(text) = &mut prompt[0]
    {
        text.meta = Some(serde_json::from_str(r#"{"z":{"b":2,"a":1},"a":0}"#).unwrap());
    }
    let old_ordinal = submit_relay(&mut relay, "legacy-terminal", old.clone());
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "legacy-terminal");
    let compacted = prompt("compacted terminal body");
    let compacted_ordinal = submit_relay(&mut relay, "compact-terminal", compacted.clone());
    relay.claim_pending_commands(true).unwrap();
    finish_prompt(&mut relay, "compact-terminal");

    let active = prompt("active payload lives in dispatch");
    let active_ordinal = submit_relay(&mut relay, "active-prompt", active.clone());
    let queued = prompt("queued payload lives in dispatch");
    let queued_ordinal = submit_relay(&mut relay, "queued-prompt", queued.clone());
    let config = RelayCommand::SetConfig {
        key: "model".into(),
        value: "sonnet".into(),
    };
    let config_ordinal = submit_relay(&mut relay, "queued-config", config.clone());
    let mut legacy = serde_json::to_value(&relay.snapshot).unwrap();
    assert_eq!(legacy["active_prompt"]["command_id"], "active-prompt");
    legacy["format_version"] = serde_json::json!(29);
    // Write the replaced fields literally, using the legacy flattened queue layout.
    legacy["active_prompt"]["prompt"] =
        serde_json::to_value(active.prompt_blocks().unwrap()).unwrap();
    legacy["queued_prompts"][0]["prompt"] =
        serde_json::to_value(queued.prompt_blocks().unwrap()).unwrap();
    legacy["queued_prompts"][1]["key"] = serde_json::json!("model");
    legacy["queued_prompts"][1]["value"] = serde_json::json!("sonnet");
    for (id, command) in [
        ("active-prompt", &active),
        ("queued-prompt", &queued),
        ("queued-config", &config),
        ("legacy-terminal", &old),
    ] {
        legacy["handled_commands"][id]["command"] = serde_json::to_value(command).unwrap();
    }
    legacy["handled_commands"]["legacy-terminal"]
        .as_object_mut()
        .unwrap()
        .remove("terminal_identity");
    // A legacy terminal receipt can have a body even with no dispatch.
    assert!(legacy["dispatches"].get("legacy-terminal").is_none());
    let tail_ordinal = relay
        .record_observation(RelayObservation::Warning {
            message: "journal record after the legacy snapshot".into(),
        })
        .unwrap();
    drop(relay);
    fs::write(&path, serde_json::to_vec(&legacy).unwrap()).unwrap();

    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(relay.latest_ordinal(), tail_ordinal);
    assert_eq!(
        queued_command_ids(&relay),
        ["queued-prompt", "queued-config"]
    );
    let stored: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    let snapshot = persisted_relay_snapshot(temp.path());
    assert_eq!(snapshot.format_version, mj_core::relay::RELAY_STATE_VERSION);
    assert_eq!(snapshot.latest_ordinal, tail_ordinal);
    assert_eq!(snapshot.active_prompt.unwrap().command_id, "active-prompt");
    assert!(stored["active_prompt"].get("prompt").is_none());
    assert!(stored["queued_prompts"][0].get("prompt").is_none());
    assert!(stored["queued_prompts"][1].get("key").is_none());
    assert!(stored["queued_prompts"][1].get("value").is_none());
    assert!(
        stored["handled_commands"]
            .as_object()
            .unwrap()
            .values()
            .all(|entry| entry.get("command").is_none())
    );
    assert_eq!(snapshot.dispatches.len(), 3);
    assert_eq!(snapshot.dispatches["active-prompt"].command, active);
    assert_eq!(snapshot.dispatches["queued-prompt"].command, queued);

    if let RelayCommand::Prompt { prompt } = &mut old
        && let ContentBlock::Text(text) = &mut prompt[0]
    {
        text.meta = Some(serde_json::from_str(r#"{"a":0,"z":{"a":1,"b":2}}"#).unwrap());
    }
    for (id, command, ordinal) in [
        ("legacy-terminal", old, old_ordinal),
        ("compact-terminal", compacted, compacted_ordinal),
        ("active-prompt", active, active_ordinal),
        ("queued-prompt", queued, queued_ordinal),
        ("queued-config", config, config_ordinal),
    ] {
        assert_eq!(submit_relay(&mut relay, id, command), ordinal);
    }
    assert_eq!(relay.latest_ordinal(), tail_ordinal);
}

// Hard-won: 1c150431b: a never-delivered request vanished from the recovery prompt.
// Hard-won: 00050db89: caller-owned recovery IDs could prevent every subsequent restart.
// Hard-won: ebb2e9611: a caller-held generation wedged restart recovery.
#[test]
fn restart_continuation_recovery_is_idempotent_and_preserves_never_delivered_blocks() {
    use crate::relay::commands::restart_continuation_id;
    use mj_core::event_outcome::OutcomeReason;

    let original_id = "a".repeat(128);
    for cut in 0..=2 {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        let original_blocks = vec![
            ContentBlock::from("finish the task"),
            ContentBlock::Image(agent_client_protocol::v1::schema::ImageContent::new(
                "aW1hZ2U=",
                "image/png",
            )),
            ContentBlock::from("Keep the original image and these Unicode instructions: 日本語."),
        ];
        submit_relay(
            &mut relay,
            &original_id,
            RelayCommand::Prompt {
                prompt: original_blocks.clone(),
            },
        );
        relay.claim_pending_commands(true).unwrap();
        submit_relay(&mut relay, "later-user-input", prompt("next task"));
        let occupied = restart_continuation_id(&original_id);
        let occupied_next = restart_continuation_id(&occupied);
        for id in [&occupied, &occupied_next] {
            submit_relay(
                &mut relay,
                id,
                RelayCommand::NotificationsRead { through: 0 },
            );
        }
        let recovery_id = restart_continuation_id(&occupied_next);
        if cut == 1 {
            relay
                .record_command_interrupted(
                    &original_id,
                    OutcomeReason::WorkerRestarted,
                    "worker restarted",
                )
                .unwrap();
        }
        if cut == 2 {
            // The one durable event exists, but cleanup/promotion did not run.
            relay
                .append_relay_event(
                    Some(&original_id),
                    RelayObservation::CommandInterrupted {
                        continuation_id: Some(recovery_id.clone()),
                        command_id: original_id.clone(),
                        command: RelayCommandKind::Prompt,
                        reason: Some(OutcomeReason::WorkerRestarted),
                        message: "worker restarted".into(),
                    },
                )
                .unwrap();
        }
        drop(relay);
        for _ in 0..2 {
            relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
            let before = relay.latest_ordinal();
            relay
                .record_command_interrupted(
                    &original_id,
                    OutcomeReason::WorkerRestarted,
                    "repeated recovery",
                )
                .unwrap();
            assert_eq!(relay.latest_ordinal(), before);
            drop(relay);
        }
        relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        assert_eq!(
            retained_events(&relay).iter().filter(|event| matches!(
                &event.observation, RelayObservation::CommandInterrupted { continuation_id: Some(id), .. } if id == &recovery_id
            )).count(), 1, "recovery mode {cut}"
        );
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert_eq!(claimed[0].command_id, recovery_id);
        let recovery_blocks = claimed[0]
            .command
            .prompt_blocks_for_command(&claimed[0].command_id)
            .unwrap()
            .into_owned();
        assert_eq!(
            claimed[0].command.prompt_blocks().unwrap().as_ref(),
            original_blocks.as_slice()
        );
        assert_eq!(
            recovery_blocks.len(),
            1,
            "recovery must not replay the request"
        );
        let ContentBlock::Text(note) = &recovery_blocks[0] else {
            panic!("missing recovery note");
        };
        assert!(mj_core::continuation::is_control_origin_prompt(&note.text));
        assert!(!mj_core::continuation::is_user_authored_message(
            Some(&recovery_id),
            &note.text
        ));
        assert!(note.text.contains("check whether it already took effect"));
        assert!(note.text.contains("external side effects"));

        // A second restart interrupts recovery itself: it gets its own wake,
        // still ahead of the user's queued work, without a retry budget.
        drop(relay);
        relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let second = relay.claim_pending_commands(true).unwrap();
        assert_eq!(second.len(), 1);
        assert_eq!(second[0].command_id, restart_continuation_id(&recovery_id));
        assert_eq!(
            second[0]
                .command
                .prompt_blocks_for_command(&second[0].command_id)
                .unwrap()
                .as_ref(),
            recovery_blocks.as_slice(),
            "a second restart must send only the recovery note"
        );
        relay
            .record_command_completed(
                &second[0].command_id,
                RelayCommandOutcome::Prompt {
                    stop_reason: "end_turn".into(),
                    usage: None,
                    work_facts: None,
                    diagnostic: None,
                },
            )
            .unwrap();
        assert_eq!(
            relay.claim_pending_commands(true).unwrap()[0].command_id,
            "later-user-input"
        );
    }
}

#[test]
fn restart_continuation_honors_cancellation_even_when_the_worker_dies_before_ack() {
    use mj_core::event_outcome::OutcomeReason;

    for cancel in [
        None,
        Some(RelayCommand::CancelTurn),
        Some(RelayCommand::CancelTurnFor {
            active_prompt_id: "interrupted-turn".into(),
        }),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        submit_relay(&mut relay, "interrupted-turn", prompt("finish the task"));
        relay.claim_pending_commands(true).unwrap();
        if let Some(cancel) = cancel {
            submit_relay(&mut relay, "cancel-command", cancel);
            relay.claim_pending_commands(true).unwrap();
        } else {
            relay
                .record_command_interrupted(
                    "interrupted-turn",
                    OutcomeReason::RequestedCancellation,
                    "user pressed Esc",
                )
                .unwrap();
        }
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        assert!(relay.claim_pending_commands(true).unwrap().is_empty());
        assert!(
            !relay
                .snapshot
                .handled_commands
                .keys()
                .any(|id| mj_core::continuation::is_restart_continuation(id))
        );
    }
}

// Hard-won: 00050db89: permission Cancel did not suppress recovery of the stopped prompt.
#[test]
fn permission_cancellation_prevents_restart_continuation_before_prompt_settles() {
    for (id, action, stopped, stale) in [
        ("tool-permission-1", "cancel", true, false),
        ("tool-permission-1", "cancel", false, true),
        ("tool-permission-1", "decline", false, false),
        ("tool-permission-1", "closed", false, false),
        ("ordinary-question", "cancel", false, false),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(&mut relay, "original", prompt("finish the task"));
        relay.claim_pending_commands(true).unwrap();
        relay
            .record_observation(RelayObservation::ElicitationRequested {
                request: mj_core::elicitation::ElicitationRequest {
                    id: id.into(),
                    message: "Allow command?".into(),
                    title: None,
                    description: None,
                    fields: vec![],
                    tool_permission: id.starts_with("tool-permission-").then_some(
                        mj_core::elicitation::ToolPermissionForm {
                            skip: true,
                            tool_call_id: None,
                        },
                    ),
                },
            })
            .unwrap();
        let target = if stale {
            relay
                .record_command_completed(
                    "original",
                    RelayCommandOutcome::Prompt {
                        stop_reason: "end_turn".into(),
                        work_facts: None,
                        usage: None,
                        diagnostic: None,
                    },
                )
                .unwrap();
            submit_relay(&mut relay, "newer-prompt", prompt("new task"));
            relay.claim_pending_commands(true).unwrap();
            "newer-prompt"
        } else {
            "original"
        };
        relay
            .record_observation(RelayObservation::ElicitationResolved {
                elicitation_id: id.into(),
                action: action.into(),
                reply: None,
                answers: None,
                permission_decision: None,
            })
            .unwrap();
        assert_eq!(
            relay.snapshot.cancelling_prompt_id.as_deref(),
            stopped.then_some(target)
        );
        // The prompt has not acknowledged cancellation. Crash now.
        drop(relay);
        let relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        assert_eq!(
            relay
                .snapshot
                .handled_commands
                .contains_key(&mj_core::continuation::restart_continuation_id(target)),
            !stopped
        );
    }
}

// Hard-won: 1d399ac64: interrupt during reload left queued recovery running afterwards.
#[test]
fn interrupt_queued_recovery_finishes_locally_across_partial_completion() {
    for (cut, legacy) in [(0, false), (1, false), (2, false), (0, true)] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(&mut relay, "original-turn", prompt("first task"));
        relay.claim_pending_commands(true).unwrap();
        submit_relay(&mut relay, "later-prompt", prompt("second task"));
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        let target = mj_core::continuation::restart_continuation_id("original-turn");
        assert!(!relay.is_acp_ready());
        let command = relay
            .operational_state()
            .turn_controls
            .unwrap()
            .interrupt
            .unwrap();
        assert_eq!(
            command,
            RelayCommand::CancelTurnTarget {
                target: TurnInterruptTarget::QueuedRestart {
                    command_id: target.clone()
                },
            }
        );
        let command = if legacy {
            RelayCommand::CancelTurn
        } else {
            command
        };
        if cut == 0 {
            submit_relay(&mut relay, "interrupt-reload", command);
        } else {
            relay
                .append_relay_event(
                    Some("interrupt-reload"),
                    RelayObservation::CommandQueued {
                        command_id: "interrupt-reload".into(),
                        command,
                        created_at_ms: 1,
                        insert_at_front: false,
                    },
                )
                .unwrap();
            assert_eq!(
                relay.snapshot.cancelling_prompt_id.as_deref(),
                Some(target.as_str())
            );
            if cut == 2 {
                relay
                    .record_command_interrupted(
                        &target,
                        mj_core::event_outcome::OutcomeReason::RequestedCancellation,
                        "User cancelled queued restart recovery",
                    )
                    .unwrap();
            }
        }
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        assert_eq!(
            relay.snapshot.handled_commands["interrupt-reload"].outcome,
            Some(RelayCommandOutcome::Cancelled)
        );
        assert!(
            relay.snapshot.handled_commands[&target]
                .terminal_ordinal
                .is_some()
        );
        assert!(relay.snapshot.cancelling_prompt_id.is_none());
        let events = retained_events(&relay);
        assert!(!events.iter().any(|e| matches!(&e.observation, RelayObservation::CommandStarted { command_id, .. } if command_id == &target || command_id == "interrupt-reload")));
        let mut projection = mj_core::state::MaterializedSession::empty(SESSION);
        for event in events {
            let update =
                mj_transcript::projection::project_relay_event(&projection, &event).unwrap();
            mj_transcript::projection::apply_committed_projection_event(
                &mut projection,
                &event,
                update.mutation,
            )
            .unwrap();
        }
        assert_eq!(
            projection.last_turn_outcome.unwrap().result().kind,
            mj_core::event_outcome::TurnResultKind::Cancelled
        );
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: vec![],
            })
            .unwrap();
        let next = relay.claim_pending_commands(true).unwrap();
        assert_eq!(next.len(), 1);
        assert_eq!(next[0].command_id, "later-prompt");
    }
}

// Hard-won: d2f26b4c6: goal recovery suppressed ordinary interrupted requests.
#[test]
fn restart_continuation_preserves_ordinary_user_work_alongside_a_native_goal() {
    for native_id in [None, Some("native-goal-session")] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        if let Some(id) = native_id {
            relay
                .record_observation(RelayObservation::SessionOpened {
                    native_session_id: id.into(),
                    resumed: true,
                    native_continuity_lost: false,
                    replaced_unused_native_session_id: None,
                })
                .unwrap();
        }
        relay.record_session_update(serde_json::from_value(serde_json::json!({
            "sessionUpdate": "session_info_update", "_meta": {
                "mjGoalCapability": {"version": 1, "controlMethod": "_session/goal", "actions": ["resume", "pause"]},
                "goal": {"objective": "finish campaign", "status": "active", "createdAt": 123, "controlMethod":"_session/goal"},
                "execution": {"version": 1, "status": "running"}
            }
        })).unwrap()).unwrap();
        submit_relay(
            &mut relay,
            "interrupted-turn",
            prompt("Write the requested documentation"),
        );
        relay.claim_pending_commands(true).unwrap();
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let recovered = relay.claim_pending_commands(true).unwrap();
        assert_eq!(recovered.len(), 1);
        assert_eq!(
            recovered[0].command,
            prompt("Write the requested documentation")
        );
    }
}

// Hard-won: 1c150431b: recovery discarded requests never persisted by the harness.
#[test]
fn restart_continuation_moves_a_maximum_request_with_more_than_16_mib_queued() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    let overhead = serde_json::to_vec(&prompt("")).unwrap().len();
    let original = prompt(&"x".repeat(mj_core::relay::RELAY_COMMAND_BYTE_BUDGET - overhead));
    assert_eq!(
        serde_json::to_vec(&original).unwrap().len(),
        mj_core::relay::RELAY_COMMAND_BYTE_BUDGET
    );
    submit_relay(&mut relay, "maximum-request", original.clone());
    relay.claim_pending_commands(true).unwrap();
    let queued = 17;
    for index in 0..queued {
        submit_relay(
            &mut relay,
            &format!("queued-large-request-{index}"),
            original.clone(),
        );
    }
    assert!(
        fs::metadata(temp.path().join(RELAY_STATE_FILE))
            .unwrap()
            .len()
            > 16 * 1024 * 1024
    );
    // Claim is durable, but ACP never received this request.
    for _ in 0..3 {
        drop(relay);
        relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let recovered = relay.claim_pending_commands(true).unwrap();
        assert_eq!(recovered.len(), 1);
        mj_core::relay::ensure_serialized_budget(
            &recovered[0].command,
            mj_core::relay::RELAY_COMMAND_BYTE_BUDGET,
            "stored recovery command",
        )
        .unwrap();
        let blocks = recovered[0]
            .command
            .prompt_blocks_for_command(&recovered[0].command_id)
            .unwrap();
        assert_eq!(relay.snapshot.queued_prompts.len(), queued);
        assert_eq!(
            recovered[0].command.prompt_blocks().unwrap().as_ref(),
            original.prompt_blocks().unwrap().as_ref()
        );
        assert_eq!(blocks.len(), 1);
    }
}

// Hard-won: 1c150431b: a mailbox wake's task was missing from its restart continuation.
#[test]
fn restart_continuation_preserves_mailbox_wake_content_without_redelivering_its_events() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(
        &mut relay,
        "deliver-task",
        RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "restart-task".into(),
                source: "github".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::PlainText {
                    text: format!(
                        "{}Finish <the task> & preserve its instructions.",
                        "<".repeat(768 * 1024)
                    ),
                },
            },
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert!(matches!(
        claimed[0].command,
        RelayCommand::MailboxWake { .. }
    ));
    let original_blocks = claimed[0].command.prompt_blocks().unwrap().into_owned();
    assert!(
        serde_json::to_vec(&original_blocks).unwrap().len()
            > mj_core::relay::RELAY_EVENT_BYTE_BUDGET
    );
    let original_command = claimed[0].command.clone();
    let deliveries = relay.snapshot.delivered_mailbox_event_keys.clone();
    for attempt in 0..2 {
        drop(relay);
        relay = DurableRelay::open(temp.path(), SESSION, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let recovered = relay.claim_pending_commands(true).unwrap();
        assert_eq!(recovered.len(), 1);
        assert_eq!(
            recovered[0].command.prompt_blocks().unwrap().as_ref(),
            original_blocks.as_slice()
        );
        assert_eq!(
            recovered[0]
                .command
                .prompt_blocks_for_command(&recovered[0].command_id)
                .unwrap()
                .len(),
            1
        );
        assert_eq!(recovered[0].command, original_command);
        if attempt == 1 {
            relay
                .record_command_completed(
                    &recovered[0].command_id,
                    RelayCommandOutcome::Prompt {
                        stop_reason: "end_turn".into(),
                        usage: None,
                        work_facts: None,
                        diagnostic: None,
                    },
                )
                .unwrap();
            assert!(relay.claim_pending_commands(true).unwrap().is_empty());
        }
        assert_eq!(relay.snapshot.delivered_mailbox_event_keys, deliveries);
        assert!(relay.snapshot.pending_mailbox_events.is_empty());
    }
}

// Hard-won: d2f26b4c6: a second mailbox claim wedged an inherited recovery ID.
#[test]
fn restart_continuation_keeps_an_existing_mailbox_claim_and_leaves_new_mail_pending() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let event = |key: &str| mj_core::mailbox::MailboxEvent {
        key: key.into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage { text: key.into() },
    };
    // Queue the prompt first so the mailbox rides its claim, rather than
    // starting a separate wake before the prompt is accepted.
    submit_relay(&mut relay, "user-request", prompt("continue the task"));
    submit_relay(
        &mut relay,
        "deliver-first",
        RelayCommand::DeliverMailboxEvent {
            event: event("first"),
        },
    );
    let claimed = relay.claim_pending_commands(true).unwrap();
    let original_context = claimed[0].hidden_prompt_context.clone();
    submit_relay(
        &mut relay,
        "deliver-second",
        RelayCommand::DeliverMailboxEvent {
            event: event("second"),
        },
    );
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let recovery = relay.claim_pending_commands(true).unwrap();
    assert_eq!(recovery.len(), 1);
    assert_eq!(recovery[0].hidden_prompt_context, original_context);
    assert_eq!(relay.snapshot.pending_mailbox_events, vec![event("second")]);
    finish_prompt(&mut relay, &recovery[0].command_id);
    let wake = relay.claim_pending_commands(true).unwrap();
    assert!(
        matches!(&wake[0].command, RelayCommand::MailboxWake { events } if events == &vec![event("second")])
    );
}

// Hard-won: 3b487762f: removing a queued recovery orphaned its inherited mailbox context.
#[test]
fn removing_a_queued_restart_continuation_releases_its_mailbox_context() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit_relay(&mut relay, "user-request", prompt("continue the task"));
    submit_relay(
        &mut relay,
        "deliver-first",
        RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "first".into(),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "first".into(),
                },
            },
        },
    );
    relay.claim_pending_commands(true).unwrap();
    drop(relay);
    // Reopen without readiness, so the recovery stays queued.
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    let recovery = relay.snapshot.queued_prompts[0].command_id.clone();
    assert!(mj_core::continuation::is_restart_continuation(&recovery));
    assert!(
        relay
            .snapshot
            .mailbox_prompt_contexts
            .contains_key(&recovery)
    );
    submit_relay(
        &mut relay,
        "remove-recovery",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: recovery.clone(),
        },
    );
    assert!(relay.snapshot.queued_prompts.is_empty());
    assert!(relay.snapshot.mailbox_prompt_contexts.is_empty());
}

// Hard-won: 1d399ac64: a transfer rejected by the operational-state budget wedged recovery.
#[test]
fn restart_continuation_reports_operational_queue_exhaustion() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .append_relay_event(
            Some("original-turn"),
            RelayObservation::CommandQueued {
                command_id: "original-turn".into(),
                command: prompt("finish task"),
                created_at_ms: epoch_millis(),
                insert_at_front: false,
            },
        )
        .unwrap();
    // A compact start timestamp keeps the new queue envelope larger than
    // the active entry even with the shorter generation/root recovery ID.
    relay
        .record_observation(RelayObservation::CommandStarted {
            command_id: "original-turn".into(),
            started_at_ms: 0,
        })
        .unwrap();
    relay.claim_pending_commands(true).unwrap();
    relay.clear_acp_readiness();
    for index in 0.. {
        let key = format!("fill-state-{index}");
        let mut trial = relay.snapshot.clone();
        trial.config.insert(key.clone(), String::new());
        let remaining = RELAY_STATE_BYTE_BUDGET
            - serde_json::to_vec(&trial.operational_state())
                .unwrap()
                .len()
            - 1;
        let length = remaining.min(256 * 1024);
        relay
            .record_observation(RelayObservation::ConfigurationUpdated {
                key,
                value: "z".repeat(length),
            })
            .unwrap();
        if length == remaining {
            break;
        }
    }
    relay
        .record_command_interrupted(
            "original-turn",
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "worker restarted",
        )
        .unwrap();
    assert!(
        !relay
            .snapshot
            .handled_commands
            .keys()
            .any(|id| mj_core::continuation::is_restart_continuation(id))
    );
    assert!(retained_events(&relay).iter().any(|e| matches!(&e.observation, RelayObservation::Warning { message } if message.contains("queue is full"))));
    drop(relay);
    DurableRelay::open(temp.path(), SESSION, "test").unwrap();
}

// Hard-won: d2f26b4c6: adding a note changed slash-command routing after restart.
#[test]
fn restart_continuation_preserves_slash_command_routing() {
    for text in ["/compact", "/review changes"] {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
        submit_relay(&mut relay, "slash-command", prompt(text));
        relay.claim_pending_commands(true).unwrap();
        drop(relay);
        let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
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
        assert_eq!(
            blocks.as_ref(),
            prompt(text).prompt_blocks().unwrap().as_ref()
        );
        assert!(mj_core::acp::prompt_is_slash_command(&blocks));
    }
}

#[test]
fn acknowledge_defers_persistence_and_coalescing_ignores_attach() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "first".into(),
        })
        .unwrap();
    let through = relay.latest_ordinal();
    relay.persist_snapshot().unwrap();
    let before = relay.timing.snapshot_persists;
    acknowledge_relay(&mut relay, "ack", through);
    assert_eq!(relay.timing.snapshot_persists, before);
    assert_eq!(relay.durable_acknowledged_through, 0);
    relay.garbage_collect_relay_history().unwrap();
    assert_eq!(relay.durable_acknowledged_through, 0);
    assert_eq!(relay.retained_event_body_count(), 1);
    for _ in 0..100 {
        relay
            .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                ContentBlock::from("a"),
            )))
            .unwrap();
    }
    let before = relay.latest_ordinal();
    assert!(relay.pending_text_chunk_deadline().is_some());
    relay.handle(relay_request("status", RelayRequest::Status));
    relay.handle(relay_request(
        "attach",
        RelayRequest::Attach {
            after_ordinal: through,
            after_digest: relay.latest_digest().to_owned(),
            known_state_digest: None,
        },
    ));
    assert_eq!(relay.latest_ordinal(), before);
    assert!(relay.pending_text_chunk.is_some());
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.durable_acknowledged_through, through);
    assert_eq!(relay.latest_ordinal(), before + 1);
    let last = relay.hot_events.back().unwrap();
    let RelayObservation::SessionUpdate { update } = &last.observation else {
        panic!("expected chunk")
    };
    let SessionUpdate::AgentMessageChunk(chunk) = update.as_ref() else {
        panic!("expected message")
    };
    let ContentBlock::Text(text) = &chunk.content else {
        panic!("expected text")
    };
    assert_eq!(text.text, "a".repeat(100));
    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    assert_eq!(reopened.snapshot.acknowledged_through, through);
    assert_eq!(reopened.latest_ordinal(), before + 1);
}

#[test]
fn coalescing_flushes_on_size_and_nonmergeable_boundary() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from("a".repeat(16 * 1024)),
        )))
        .unwrap();
    assert!(relay.pending_text_chunk.is_none());
    let first = relay.latest_ordinal();
    relay
        .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from("message"),
        )))
        .unwrap();
    relay
        .record_session_update(SessionUpdate::AgentThoughtChunk(ContentChunk::new(
            ContentBlock::from("thought"),
        )))
        .unwrap();
    assert_eq!(relay.latest_ordinal(), first + 1);
    // An expired pending chunk flushes immediately even when another mergeable
    // chunk arrives continuously without a quiet pause.
    relay.pending_text_chunk.as_mut().unwrap().first_buffered_at -=
        std::time::Duration::from_millis(60);
    relay
        .record_session_update(SessionUpdate::AgentThoughtChunk(ContentChunk::new(
            ContentBlock::from(" continued"),
        )))
        .unwrap();
    assert!(relay.pending_text_chunk.is_none());
    assert_eq!(relay.latest_ordinal(), first + 2);
}

#[test]
fn seed_assessment_context_flushes_buffered_text_before_cursor_check() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    submit_relay(&mut relay, "seed-prompt-1", prompt("hello"));
    relay.claim_pending_commands(true).unwrap();
    let stale_cursor = RelayCursor {
        ordinal: relay.latest_ordinal(),
        digest: relay.latest_digest().to_owned(),
    };
    relay
        .record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from("buffered reply"),
        )))
        .unwrap();
    assert!(relay.pending_text_chunk.is_some());
    let mut seed_context = mj_core::assessment::ContextHistory::default();
    seed_context.user("seed-prompt-1", &[ContentBlock::from("hello")]);
    seed_context.assistant(None, stale_cursor.ordinal, "older reply");
    let rejected = relay.handle(relay_request(
        "seed-stale-cursor",
        RelayRequest::Submit {
            command_id: "seed-assessment-stale".into(),
            command: RelayCommand::SeedAssessmentContext {
                expected: stale_cursor,
                context: Box::new(seed_context),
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
    assert!(relay.pending_text_chunk.is_none());
    assert!(
        relay
            .snapshot
            .authorization_context()
            .unwrap()
            .messages
            .iter()
            .any(|m| m.role == "assistant" && m.text.contains("buffered reply"))
    );
}

#[test]
fn ack_cleanup_error_does_not_fail_committed_dispatch_claim() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let through = relay.latest_ordinal();
    acknowledge_relay(&mut relay, "ack-before-claim", through);
    // Replace a covered sealed segment with a non-empty directory so segment
    // unlink fails during deferred GC while snapshot persistence still succeeds.
    let bad_segment = temp
        .path()
        .join(RELAY_JOURNAL_DIR)
        .join("segment-00000000000000000001-00000000000000000001.jsonl.gz");
    fs::create_dir(&bad_segment).unwrap();
    fs::write(bad_segment.join("keep"), b"x").unwrap();
    relay.journal_spans.insert(
        0,
        RelayJournalSpan {
            path: bad_segment.clone(),
            file_first_ordinal: 1,
            file_first_previous_digest: Some(RELAY_EVENT_GENESIS_DIGEST.to_owned()),
            file_last_ordinal: 1,
            file_last_digest: Some(relay.latest_digest().to_owned()),
            after_ordinal: 0,
        },
    );
    submit_relay(&mut relay, "claim-during-gc-error", prompt("run me"));
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "claim-during-gc-error");
    assert!(relay.acknowledgement_gc_pending);
    fs::remove_dir_all(&bad_segment).unwrap();
    fs::write(&bad_segment, b"").unwrap();
    relay.flush_for_clean_shutdown().unwrap();
    assert!(!relay.acknowledgement_gc_pending);
}

#[test]
fn routine_prepare_pending_assessment_does_not_flush_buffered_text() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION, "test").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    let before = relay.latest_ordinal();
    relay
        .record_observation(RelayObservation::SessionUpdate {
            update: Box::new(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                ContentBlock::from("hello"),
            ))),
        })
        .unwrap();
    assert_eq!(relay.latest_ordinal(), before);
    assert!(relay.pending_text_chunk.is_some());
    relay.prepare_pending_assessment().unwrap();
    assert_eq!(
        relay.latest_ordinal(),
        before,
        "routine assessment polling during streaming must not flush buffered chunks"
    );
    assert!(relay.pending_text_chunk.is_some());
}
