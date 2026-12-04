use super::*;

#[test]
fn live_relay_rolls_back_write_failure_and_fences_sync_failure() {
    use mj_core::relay::RelayObservation;
    let root = tempfile::tempdir().unwrap();
    let mut relay = super::super::DurableRelay::open(root.path(), "fault-test", "test").unwrap();
    let before = relay.latest_ordinal();
    relay.inject_commit_write_fault();
    assert!(
        relay
            .record_observation(RelayObservation::Warning {
                message: "write".into()
            })
            .is_err()
    );
    assert_eq!(relay.latest_ordinal(), before);
    relay
        .record_observation(RelayObservation::Warning {
            message: "retry".into(),
        })
        .unwrap();
    let before_sync = relay.latest_ordinal();
    relay.inject_commit_sync_fault();
    assert!(
        relay
            .record_observation(RelayObservation::Warning {
                message: "sync".into()
            })
            .is_err()
    );
    assert_eq!(relay.latest_ordinal(), before_sync);
    assert!(
        relay
            .record_observation(RelayObservation::Warning {
                message: "fenced".into()
            })
            .is_err()
    );
    assert_eq!(relay.latest_ordinal(), before_sync);
}

#[test]
fn acknowledgement_stays_in_memory_until_a_durable_commit() {
    use mj_core::relay::RelayObservation;
    let root = tempfile::tempdir().unwrap();
    let mut relay = super::super::DurableRelay::open(root.path(), "ack-test", "test").unwrap();
    let ordinal = relay
        .record_observation(RelayObservation::Warning {
            message: "event".into(),
        })
        .unwrap();
    let before = relay.db.committed_snapshot();
    super::super::test_support::acknowledge_relay(&mut relay, "ack", ordinal);
    assert_eq!(relay.snapshot.acknowledged_through, ordinal);
    assert!(std::sync::Arc::ptr_eq(
        &before,
        &relay.db.committed_snapshot()
    ));
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.db.committed_snapshot().acknowledged_through, ordinal);
}

#[test]
fn rolled_back_write_preserves_accepted_non_syncing_acknowledgement() {
    use mj_core::relay::{
        RELAY_EVENT_GENESIS_DIGEST, RELAY_PROTOCOL_VERSION, RelayErrorCode, RelayObservation,
        RelayRequest, RelayRequestEnvelope, RelayResponseBody,
    };
    let root = tempfile::tempdir().unwrap();
    let mut relay =
        super::super::DurableRelay::open(root.path(), "ack-rollback-test", "test").unwrap();
    let ordinal = relay
        .record_observation(RelayObservation::Warning {
            message: "first".into(),
        })
        .unwrap();
    let digest = relay.latest_digest().to_owned();
    super::super::test_support::acknowledge_relay(&mut relay, "ack", ordinal);
    assert_eq!(relay.snapshot.acknowledged_through, ordinal);
    assert_eq!(relay.db.committed_snapshot().acknowledged_through, 0);

    // Recoverable write failure rolls back the failed write without discarding the accepted ACK.
    relay.inject_commit_write_fault();
    assert!(
        relay
            .record_observation(RelayObservation::Warning {
                message: "failed".into(),
            })
            .is_err()
    );
    assert_eq!(relay.snapshot.acknowledged_through, ordinal);
    assert_eq!(relay.snapshot.acknowledged_digest, digest);

    // Attaching below the accepted frontier must remain Desynchronized.
    let response = relay.handle(RelayRequestEnvelope {
        request_id: "attach-below".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal: 0,
            after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            known_state_digest: None,
        },
    });
    assert!(matches!(
        response.body,
        RelayResponseBody::Error { error } if error.code == RelayErrorCode::Desynchronized
    ));

    // Once storage recovers, clean shutdown flushes the accepted acknowledgement durably.
    relay.flush_for_clean_shutdown().unwrap();
    assert_eq!(relay.db.committed_snapshot().acknowledged_through, ordinal);
    drop(relay);

    let reopened =
        super::super::DurableRelay::open(root.path(), "ack-rollback-test", "test").unwrap();
    assert_eq!(reopened.snapshot.acknowledged_through, ordinal);
    assert_eq!(reopened.snapshot.acknowledged_digest, digest);
}

#[cfg(unix)]
#[test]
fn database_and_wal_are_owner_only() {
    use std::os::unix::fs::PermissionsExt;
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "permissions").unwrap();
    state.native_session_id = Some("pending-in-wal".into());
    db.commit_batch(&state, &[], None).unwrap();
    for name in ["relay.db", "relay.db-wal"] {
        let mode = std::fs::metadata(root.path().join(name))
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o600, "{name}");
    }
}
use anyhow::anyhow;

#[test]
fn failed_operation_restores_its_own_snapshot_only() {
    let mut snapshot = RelaySnapshot::new("test".into());
    apply_op_with_rollback(&mut snapshot, |state| {
        state.session_id = "first".into();
        Ok(())
    })
    .unwrap();
    let result: Result<()> = apply_op_with_rollback(&mut snapshot, |state| {
        state.session_id = "second".into();
        Err(anyhow!("failed"))
    });
    assert!(result.is_err());
    assert_eq!(snapshot.session_id, "first");
    apply_op_with_rollback(&mut snapshot, |state| {
        state.session_id = "second".into();
        Ok(())
    })
    .unwrap();
    assert_eq!(snapshot.session_id, "second");
}

#[test]
fn exclusive_wal_blocks_other_connections_without_shm() {
    let root = tempfile::tempdir().unwrap();
    let conn = schema::open_connection(root.path()).unwrap();
    schema::create_schema(&conn).unwrap();
    let competing = rusqlite::Connection::open(root.path().join("relay.db")).unwrap();
    let err = competing
        .execute("CREATE TABLE other (x INTEGER)", [])
        .unwrap_err();
    assert_eq!(
        err.sqlite_error_code(),
        Some(rusqlite::ErrorCode::DatabaseBusy)
    );
    assert!(!root.path().join("relay.db-shm").exists());
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            std::fs::metadata(root.path().join("relay.db"))
                .unwrap()
                .permissions()
                .mode()
                & 0o777,
            0o600
        );
    }
}

#[test]
fn snapshot_diff_preserves_option_state() {
    let root = tempfile::tempdir().unwrap();
    let mut conn = schema::open_connection(root.path()).unwrap();
    schema::create_schema(&conn).unwrap();
    conn.execute(
        "INSERT INTO meta VALUES(1,1,'complete',NULL,NULL,'test',0,'',0,'',0,'')",
        [],
    )
    .unwrap();
    let mut state = RelaySnapshot::new("test".into());
    state.command_ledger_seal = Some("legacy-seal".into());
    state
        .retained_command_receipts
        .insert("legacy-receipt".into());
    state
        .cancelled_command_admissions
        .insert("legacy-cancel".into());
    state.store_id = Some(String::new());
    state.native_agent_replay = Some(Default::default());
    state.pending_elicitations.insert("unknown".into(), None);
    let tx = conn.transaction().unwrap();
    diff::persist_snapshot_diff(&tx, None, &state).unwrap();
    tx.commit().unwrap();
    assert_eq!(diff::load_snapshot(&conn).unwrap(), state);
    let previous = state.clone();
    state.native_agent_replay = None;
    state.store_id = None;
    state.pending_elicitations.clear();
    let tx = conn.transaction().unwrap();
    diff::persist_snapshot_diff(&tx, Some(&previous), &state).unwrap();
    tx.commit().unwrap();
    assert_eq!(diff::load_snapshot(&conn).unwrap(), state);
}

#[test]
fn batch_failure_preserves_committed_snapshot() {
    let root = tempfile::tempdir().unwrap();
    let mut conn = schema::open_connection(root.path()).unwrap();
    schema::create_schema(&conn).unwrap();
    conn.execute(
        "INSERT INTO meta VALUES(1,1,'complete',NULL,NULL,'test',0,'',0,'',0,'')",
        [],
    )
    .unwrap();
    let initial = RelaySnapshot::new("test".into());
    let tx = conn.transaction().unwrap();
    diff::persist_snapshot_diff(&tx, None, &initial).unwrap();
    tx.commit().unwrap();
    let mut db = RelayDb {
        root: root.path().to_owned(),
        conn,
        committed: Arc::new(initial.clone()),
        fault: None,
    };
    let mut next = initial.clone();
    next.session_id = "changed".into();
    db.set_fault(RelayCommitFault::Write);
    assert!(matches!(
        db.commit_batch(&next, &[], None),
        Err(RelayCommitError::WriteRolledBack(_))
    ));
    assert_eq!(*db.committed_snapshot(), initial);
    assert_eq!(diff::load_snapshot(&db.conn).unwrap(), initial);
    db.set_fault(RelayCommitFault::Sync);
    assert!(matches!(
        db.commit_batch(&next, &[], None),
        Err(RelayCommitError::FsyncFatal(_))
    ));
    assert_eq!(*db.committed_snapshot(), initial);
    assert_eq!(db.commit_batch(&next, &[], None).unwrap(), 0);
    assert_eq!(*db.committed_snapshot(), next);
    let page = db.read_outbox_page(0, &next.latest_digest, 0).unwrap();
    assert!(page.events.is_empty());
    assert_eq!(page.through_ordinal, 0);
    assert_eq!(page.through_digest, next.latest_digest);
    std::fs::remove_dir_all(root.path()).unwrap();
    let err = db.commit_batch(&next, &[], None).unwrap_err();
    assert!(matches!(err, RelayCommitError::WriteRolledBack(_)));
    assert!(err.to_string().contains("worker root"));
    assert_eq!(*db.committed_snapshot(), next);
}

#[test]
fn migration_keeps_matching_legacy_and_reimports_different_legacy() {
    let root = tempfile::tempdir().unwrap();
    let state_path = root.path().join("relay-state.json");
    let legacy = RelaySnapshot::new("test".into());
    let legacy_bytes = serde_json::to_vec(&legacy).unwrap();
    std::fs::write(&state_path, &legacy_bytes).unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    state.store_id = Some("newer".into());
    db.commit_batch(&state, &[], None).unwrap();
    drop(db);
    std::fs::write(&state_path, &legacy_bytes).unwrap();
    let (db, kept) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(kept, state);
    drop(db);
    let mut downgraded = legacy.clone();
    downgraded.store_id = Some("downgraded".into());
    std::fs::write(&state_path, serde_json::to_vec(&downgraded).unwrap()).unwrap();
    let (db, imported) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(imported, downgraded);
    drop(db);
    std::fs::remove_file(root.path().join("relay.db")).unwrap();
    assert!(RelayDb::open_or_migrate(root.path(), "test").is_err());
}

fn write_seed(root: &std::path::Path, value: &str) -> Vec<u8> {
    let seed = mj_core::relay::RestoredRelaySeed {
        uncertain_steering: None,
        pending_prompt_context: Some(value.into()),
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 0,
        event_frontier_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        queued_prompts: Vec::new(),
        accepted_config: Default::default(),
        native_session_unused: false,
        mailbox: None,
        native_use_evidence: None,
    };
    let bytes = serde_json::to_vec(&seed).unwrap();
    std::fs::write(root.join("relay-seed.json"), &bytes).unwrap();
    bytes
}

#[test]
fn seed_authority_and_interrupted_initialization() {
    let root = tempfile::tempdir().unwrap();
    let bytes = write_seed(root.path(), "first");
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    state.store_id = Some("newer".into());
    db.commit_batch(&state, &[], None).unwrap();
    drop(db);
    std::fs::write(root.path().join("relay-seed.json"), bytes).unwrap();
    let (db, kept) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(kept, state);
    drop(db);
    write_seed(root.path(), "second");
    let (db, restored) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(restored.pending_prompt_context.unwrap().text, "second");
    drop(db);
    std::fs::remove_file(root.path().join("relay.db")).unwrap();
    write_seed(root.path(), "third");
    let (db, restored) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(restored.pending_prompt_context.unwrap().text, "third");
    drop(db);
    std::fs::remove_file(root.path().join("relay-state.json")).unwrap();
    let conn = schema::open_connection(root.path()).unwrap();
    conn.execute("UPDATE meta SET migration_state='in_progress'", [])
        .unwrap();
    drop(conn);
    let (db, fresh) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert!(fresh.store_id.is_some());
    let mut expected = RelaySnapshot::new("test".into());
    expected.store_id = fresh.store_id.clone();
    assert_eq!(fresh, expected);
    drop(db);
}

#[test]
fn downgrade_fence_refuses_the_legacy_worker() {
    let root = tempfile::tempdir().unwrap();
    let (db, _) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    drop(db);
    let stub = std::fs::read(root.path().join("relay-state.json")).unwrap();
    let snapshot: RelaySnapshot = serde_json::from_slice(&stub).unwrap();
    assert_eq!(snapshot.format_version, 1036);
    std::fs::remove_file(root.path().join("relay.db")).unwrap();
    std::fs::File::create(root.path().join("worker.lock")).unwrap();
    assert!(matches!(
        super::super::inspect::inspect_root(root.path(), "summary", &[]),
        Err(super::super::inspect::InspectError::Unsupported(1036))
    ));
}

#[test]
fn authority_recovers_partial_imports_and_refuses_missing_database() {
    for has_source in [false, true] {
        let root = tempfile::tempdir().unwrap();
        let (db, _) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
        drop(db);
        let conn = schema::open_connection(root.path()).unwrap();
        conn.execute("UPDATE meta SET migration_state='in_progress'", [])
            .unwrap();
        drop(conn);
        if has_source {
            let mut legacy = RelaySnapshot::new("test".into());
            legacy.store_id = Some("legacy".into());
            std::fs::write(
                root.path().join("relay-state.json"),
                serde_json::to_vec(&legacy).unwrap(),
            )
            .unwrap();
            let (db, loaded) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
            assert_eq!(loaded, legacy);
            drop(db);
        } else {
            assert!(RelayDb::open_or_migrate(root.path(), "test").is_err());
        }
    }
    for has_stub in [false, true] {
        let root = tempfile::tempdir().unwrap();
        let (db, _) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
        drop(db);
        if !has_stub {
            std::fs::remove_file(root.path().join("relay-state.json")).unwrap();
        }
        let conn = schema::open_connection(root.path()).unwrap();
        conn.execute("UPDATE meta SET migration_state='in_progress'", [])
            .unwrap();
        drop(conn);
        write_seed(root.path(), "restored");
        let (db, loaded) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
        assert_eq!(loaded.pending_prompt_context.unwrap().text, "restored");
        drop(db);
    }
}

#[test]
fn authority_restores_fence_and_rejects_unknown_versions() {
    let root = tempfile::tempdir().unwrap();
    let (db, state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    drop(db);
    std::fs::remove_file(root.path().join("relay-state.json")).unwrap();
    let (db, reopened) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(state, reopened);
    drop(db);
    let journal = root.path().join("relay-journal");
    std::fs::create_dir(&journal).unwrap();
    std::fs::write(journal.join("leftover"), "old").unwrap();
    let (db, _) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    drop(db);
    assert!(!journal.exists());
    let mut future = state;
    future.format_version = 1037;
    std::fs::write(
        root.path().join("relay-state.json"),
        serde_json::to_vec(&future).unwrap(),
    )
    .unwrap();
    assert!(RelayDb::open_or_migrate(root.path(), "test").is_err());
}

#[test]
fn mailbox_insert_remove_and_reorder_round_trip() {
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    let event = |key: &str| MailboxEvent {
        key: key.into(),
        source: "test".into(),
        wake: false,
        created_at_ms: 0,
        body: MailboxEventBody::OperatorAway {
            request: key.into(),
        },
    };
    state.pending_mailbox_events = vec![event("b"), event("c")];
    db.commit_batch(&state, &[], None).unwrap();
    state.pending_mailbox_events.insert(0, event("a"));
    db.commit_batch(&state, &[], None).unwrap();
    state.pending_mailbox_events.remove(1);
    db.commit_batch(&state, &[], None).unwrap();
    state.pending_mailbox_events.reverse();
    db.commit_batch(&state, &[], None).unwrap();
    drop(db);
    let (db, reloaded) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(state, reloaded);
    drop(db);
}

#[test]
fn committed_outbox_pages_and_pruning_survive_reopen() {
    use mj_core::relay::{
        RelayEvent, RelayObservation, apply_relay_event, relay_event_digest, relay_state_digest,
    };
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    let genesis = state.latest_digest.clone();
    let mut first_digest = String::new();
    for ordinal in 1..=2 {
        let mut event = RelayEvent {
            format: 1,
            ordinal,
            previous_digest: state.latest_digest.clone(),
            digest: String::new(),
            recorded_at_ms: 0,
            command_id: None,
            observation: RelayObservation::SessionOpened {
                native_session_id: format!("native-{ordinal}"),
                resumed: false,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            },
        };
        event.digest = relay_event_digest(&event).unwrap();
        if ordinal == 1 {
            first_digest = event.digest.clone();
        }
        apply_relay_event(&mut state, &event).unwrap();
        db.commit_batch(&state, &[event], None).unwrap();
    }
    let page = db.read_outbox_page(0, &genesis, 1).unwrap();
    assert_eq!(page.events.len(), 1);
    assert_eq!(page.through_ordinal, 1);
    let next = db.read_outbox_page(1, &first_digest, 1).unwrap();
    assert_eq!(next.events.len(), 1);
    assert_eq!(next.through_ordinal, 2);
    assert_eq!(db.recent_outbox_events(1).unwrap(), next.events);
    assert_eq!(
        db.events_after(1, &first_digest, 1, &first_digest).unwrap(),
        next.events
    );
    assert!(
        db.read_outbox_page_for(0, &genesis, 1, &first_digest, 1)
            .is_err()
    );
    assert!(
        db.read_outbox_page_for(1, "incorrect", 1, &first_digest, 1)
            .is_err()
    );
    assert_eq!(
        db.read_outbox_page_for(1, &first_digest, 1, &first_digest, 1)
            .unwrap()
            .events,
        next.events
    );
    state.acknowledged_through = 1;
    state.acknowledged_digest = first_digest.clone();
    db.commit_batch(&state, &[], Some(1)).unwrap();
    let expected_digest = relay_state_digest(&state.operational_state()).unwrap();
    drop(db);
    let (db, reloaded) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(state, reloaded);
    assert_eq!(
        expected_digest,
        relay_state_digest(&reloaded.operational_state()).unwrap()
    );
    let next = db.read_outbox_page(1, &first_digest, 1).unwrap();
    assert_eq!(next.events.len(), 1);
}

#[test]
fn legacy_import_replays_crash_tail_and_ignores_torn_record() {
    use mj_core::relay::RelayObservation;
    use std::io::Write;
    let root = tempfile::tempdir().unwrap();
    let mut relay = super::super::DurableRelay::open(root.path(), "test-session", "test").unwrap();
    let path = root.path().join("relay-state.json");
    let before = serde_json::to_vec(&relay.snapshot).unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let mut expected = relay.snapshot.clone();
    expected.idle_since_ms = None;
    expected.activity_was_idle = None;
    super::super::test_support::export_legacy_root(relay);
    std::fs::write(&path, before).unwrap();
    let mut journal = std::fs::OpenOptions::new()
        .append(true)
        .open(root.path().join("relay-journal/active.jsonl"))
        .unwrap();
    journal.write_all(b"{\"torn\":").unwrap();
    drop(journal);
    let (db, recovered) = RelayDb::open_or_migrate(root.path(), "test-session").unwrap();
    assert_eq!(recovered, expected);
    let page = db
        .read_outbox_page(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST, 1024 * 1024)
        .unwrap();
    assert_eq!(page.events.len(), 1);
}

#[test]
fn independent_keyed_rows_survive_diff_and_reload() {
    use mj_core::native_agent::{
        NativeAgent, NativeAgentAvailability, NativeAgentCapabilities, NativeAgentState,
    };
    use mj_core::relay::{
        HandledRelayCommand, RelayCommand, RelayDispatchRecord, RelayDispatchState,
    };
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    let receipt = HandledRelayCommand {
        terminal_identity: None,
        accepted_ordinal: 0,
        terminal_ordinal: None,
        outcome: None,
        failure: None,
    };
    let dispatch = RelayDispatchRecord {
        command: RelayCommand::ClearQueuedPrompts,
        state: RelayDispatchState::Queued,
    };
    state
        .handled_commands
        .insert("handled".into(), receipt.clone());
    state.handled_commands.insert("both".into(), receipt);
    state.dispatches.insert("dispatch".into(), dispatch.clone());
    state.dispatches.insert("both".into(), dispatch);
    state.pending_elicitations.insert("none".into(), None);
    state.pending_elicitations.insert(
        "some".into(),
        Some(mj_core::elicitation::ElicitationRequest {
            id: "some".into(),
            message: "request".into(),
            title: None,
            description: None,
            fields: vec![],
            tool_permission: None,
        }),
    );
    let agent = NativeAgent {
        availability: NativeAgentAvailability::Unknown,
        availability_reason: None,
        stable_id: None,
        owner_session_id: "owner".into(),
        session_id: "agent".into(),
        parent_session_id: None,
        name: "name".into(),
        task: "task".into(),
        capabilities: NativeAgentCapabilities::default(),
        state: NativeAgentState::Running,
    };
    state.native_agents.insert("live".into(), agent.clone());
    state.native_agent_replay = Some([("replay".into(), agent)].into_iter().collect());
    db.commit_batch(&state, &[], None).unwrap();
    drop(db);
    let (db, reloaded) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(state, reloaded);
    drop(db);
}

#[test]
fn sqlite_sync_errors_are_fatal_and_full_is_rolled_back() {
    for code in [
        rusqlite::ffi::SQLITE_IOERR_FSYNC,
        rusqlite::ffi::SQLITE_IOERR_DIR_FSYNC,
    ] {
        let error = rusqlite::Error::SqliteFailure(rusqlite::ffi::Error::new(code), None);
        assert!(matches!(
            commit_error(error.into()),
            RelayCommitError::FsyncFatal(_)
        ));
    }
    let error =
        rusqlite::Error::SqliteFailure(rusqlite::ffi::Error::new(rusqlite::ffi::SQLITE_FULL), None);
    assert!(matches!(
        commit_error(error.into()),
        RelayCommitError::WriteRolledBack(_)
    ));
}

#[test]
fn snapshot_only_control_mutations_survive_each_commit() {
    use mj_core::relay::{
        AcceptedLaunch, HandledRelayCommand, InPlaceMoveHold, InPlaceReloadPhase,
        PendingPromptContext, QueuedRelayPrompt, RelayCommand, RelayDispatchRecord,
        RelayDispatchState,
    };
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    macro_rules! commit {
        () => {
            db.commit_batch(&state, &[], None).unwrap();
        };
    }
    state.initial_command_ids.insert("initial".into());
    commit!();
    state.queued_prompts.push(QueuedRelayPrompt {
        command_id: "queued".into(),
        created_at_ms: 1,
    });
    commit!();
    state.idle_since_ms = Some(11);
    state.activity_was_idle = Some(true);
    state.activity_turn_started_at_ms = Some(12);
    commit!();
    state.native_session_used = true;
    state.native_session_id = Some("native".into());
    commit!();
    state.handled_commands.insert(
        "move".into(),
        HandledRelayCommand {
            terminal_identity: None,
            accepted_ordinal: 0,
            terminal_ordinal: None,
            outcome: None,
            failure: None,
        },
    );
    commit!();
    state.config.insert("model".into(), "one".into());
    state.pending_prompt_context = Some(PendingPromptContext {
        text: "context".into(),
        attached_command_id: None,
    });
    commit!();
    state.accepted_launch = Some(AcceptedLaunch {
        harness: mj_core::config::HarnessKind::Codex,
        initial_model: Some("one".into()),
    });
    commit!();
    state.in_place_move_hold = Some(InPlaceMoveHold {
        operation_id: "move".into(),
        captured_pending_command_ids: vec!["queued".into()],
        harness_restarted: false,
        reload_phase: None,
    });
    commit!();
    state.in_place_move_hold.as_mut().unwrap().reload_phase = Some(InPlaceReloadPhase::Committed);
    commit!();
    state.in_place_move_hold.as_mut().unwrap().harness_restarted = true;
    commit!();
    state.in_place_move_hold.as_mut().unwrap().reload_phase = Some(InPlaceReloadPhase::Started);
    commit!();
    state.in_place_move_hold = None;
    commit!();
    state.dispatches.insert(
        "queued".into(),
        RelayDispatchRecord {
            command: RelayCommand::ClearQueuedPrompts,
            state: RelayDispatchState::Pending,
        },
    );
    commit!();
    state.dispatches.get_mut("queued").unwrap().state = RelayDispatchState::InFlight;
    commit!();
    state.dispatches.get_mut("queued").unwrap().state = RelayDispatchState::Pending;
    commit!();
    state.dispatches.remove("queued");
    state.handled_commands.remove("move");
    commit!();
    state
        .command_retention
        .insert("move".into(), ["reason".into()].into_iter().collect());
    state.legacy_command_retention = true;
    commit!();
    state.pending_prompt_context = None;
    commit!();
    state.acknowledged_through = 0;
    state.acknowledged_digest = state.latest_digest.clone();
    commit!();
    drop(db);
    let (db, reloaded) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(state, reloaded);
    drop(db);
}

#[test]
fn per_operation_rollback_preserves_prior_operation_in_batch() {
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut working) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    apply_op_with_rollback(&mut working, |s| {
        s.config.insert("key".into(), "value".into());
        Ok(())
    })
    .unwrap();
    let result: Result<()> = apply_op_with_rollback(&mut working, |s| {
        s.config.remove("key");
        Err(anyhow!("reject"))
    });
    assert!(result.is_err());
    db.commit_batch(&working, &[], None).unwrap();
    assert_eq!(
        diff::load_snapshot(&db.conn)
            .unwrap()
            .config
            .get("key")
            .map(String::as_str),
        Some("value")
    );
    apply_op_with_rollback(&mut working, |s| {
        s.config.insert("another".into(), "value".into());
        Ok(())
    })
    .unwrap();
    apply_op_with_rollback(&mut working, |s| {
        s.config.remove("key");
        s.config.remove("another");
        Ok(())
    })
    .unwrap();
    db.commit_batch(&working, &[], None).unwrap();
    assert!(
        !diff::load_snapshot(&db.conn)
            .unwrap()
            .config
            .contains_key("another")
    );
    assert!(
        !diff::load_snapshot(&db.conn)
            .unwrap()
            .config
            .contains_key("key")
    );
}

#[test]
fn newer_database_schema_is_not_deleted() {
    let root = tempfile::tempdir().unwrap();
    let (db, _) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    drop(db);
    let conn = schema::open_connection(root.path()).unwrap();
    conn.execute("UPDATE meta SET schema_version=2", [])
        .unwrap();
    drop(conn);
    assert!(RelayDb::open_or_migrate(root.path(), "test").is_err());
    let conn = schema::open_connection(root.path()).unwrap();
    assert_eq!(
        conn.query_row("SELECT schema_version FROM meta", [], |row| row
            .get::<_, u32>(0))
            .unwrap(),
        2
    );
}

#[test]
fn rich_snapshot_round_trip_and_single_part_update() {
    use mj_core::activity::verdict::{CompletionEvidence, TurnEvidence, TurnPhase};
    use mj_core::assessment::{ContextHistory, InferredQuestion, OpenRequest, TurnAssessment};
    use mj_core::attention::{
        EntryMessage, NotificationKind, NotificationStack, NotificationStackEntry,
    };
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
    use mj_core::native_agent::{
        NativeAgent, NativeAgentAvailability, NativeAgentCapabilities, NativeAgentState,
    };
    use mj_core::relay::{
        AcceptedLaunch, CapacityRetry, HandledRelayCommand, HarnessTurnWork, InPlaceMoveHold,
        InPlaceReloadPhase, NativeSessionUse, PendingPromptContext, RelayCommand,
        RelayDispatchRecord, RelayDispatchState, RetryAssessment, SteeringOperation,
        SteeringStatus,
    };
    use mj_core::subagent::{LocalFinishReceipt, SubagentFinishIdentity, SubagentHandback};
    use mj_core::work_facts::{WorkFacts, WorkLiveness};
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut s) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    s.review_open = true;
    s.managed_subagent = true;
    s.completed_reply_message = Some("reply".into());
    s.work_liveness = Some(WorkLiveness {
        completed_ordinal: 7,
        alive: 1,
        checked_at_ms: 99,
    });
    s.harness_turn_work = Some(HarnessTurnWork {
        completed_ordinal: 7,
        facts: WorkFacts::unavailable("fixture"),
    });
    s.handback_checks.assignment_id = Some("assignment".into());
    s.handback_checks.checked.insert("checked".into());
    s.recorded_handbacks.push(SubagentHandback {
        command_id: "cmd".into(),
        message: "report".into(),
        recorded_at_ms: 4,
    });
    s.locally_reported_finishes.push(LocalFinishReceipt {
        completed_ordinal: 7,
        command_id: "cmd".into(),
        event_key: "finish".into(),
        identity: SubagentFinishIdentity::Turn {
            start_position: 2,
            completed_ordinal: 7,
            state: "done".into(),
        },
        parent_accepted_ordinal: Some(8),
    });
    s.latest_prompt_accepted_ordinal = Some(2);
    s.assessment_questions.insert("question".into());
    let request = mj_core::elicitation::ElicitationRequest {
        id: "some".into(),
        message: "request".into(),
        title: Some("title".into()),
        description: None,
        fields: vec![],
        tool_permission: None,
    };
    s.pending_elicitations.insert("unknown".into(), None);
    s.pending_elicitations.insert("some".into(), Some(request));
    let evidence = TurnEvidence {
        authorization: None,
        final_tool_calls: vec![],
        background: vec![],
        harness: mj_core::config::HarnessKind::Codex,
        phase: TurnPhase::Replied,
        silent_for_s: 3,
        tools_in_flight: vec![],
        transcript_summary: "summary".into(),
        background_commands: 1,
        queued_commands: 2,
        user_prompt_tail: "input".into(),
        assistant_text_tail: "output".into(),
        completion: Some(CompletionEvidence::bounded("done", None)),
    };
    s.assessment = Some(Arc::new(TurnAssessment::pending(
        "turn".into(),
        7,
        9,
        CompletionEvidence::bounded("done", None),
    )));
    s.retry_assessment = Some(RetryAssessment {
        command_id: "turn".into(),
        ordinal: 7,
        evidence,
    });
    s.request = Some(OpenRequest {
        question: InferredQuestion {
            turn_id: "turn".into(),
            completed_ordinal: 7,
        },
        question_message: Some("message".into()),
    });
    s.notification_stack = Arc::new(NotificationStack {
        revision: 7,
        entries: vec![NotificationStackEntry {
            completed_ordinal: 7,
            completed_at_ms: 9,
            kind: NotificationKind::NeedsInput,
            message: EntryMessage::Found("question".into()),
        }],
    });
    s.assessment_context = Some(Arc::new(ContextHistory {
        open_assistant_id: Some("assistant".into()),
        ..Default::default()
    }));
    s.steering = Some(SteeringOperation {
        command_id: "steer".into(),
        active_prompt_id: "active".into(),
        queued_prompt_id: "queued".into(),
        status: SteeringStatus::Unconfirmed,
        message: Some("message".into()),
    });
    s.goal.known = true;
    s.goal.answered_resume = Some("answer".into());
    s.capacity_retry = Some(CapacityRetry::new(2, 7, 9));
    s.store_id = Some(String::new());
    s.initial_command_ids.insert("initial".into());
    s.legacy_command_retention = true;
    s.command_retention
        .insert("cmd".into(), ["owner".into()].into_iter().collect());
    s.native_session_id = Some("native".into());
    s.native_session_used = true;
    s.record_native_use(NativeSessionUse::Used);
    s.accepted_launch = Some(AcceptedLaunch {
        harness: mj_core::config::HarnessKind::Codex,
        initial_model: Some("model".into()),
    });
    s.pending_prompt_context = Some(PendingPromptContext {
        text: "context".into(),
        attached_command_id: Some("cmd".into()),
    });
    s.in_place_move_hold = Some(InPlaceMoveHold {
        operation_id: "move".into(),
        captured_pending_command_ids: vec!["cmd".into()],
        harness_restarted: true,
        reload_phase: Some(InPlaceReloadPhase::Started),
    });
    let receipt = HandledRelayCommand {
        terminal_identity: None,
        accepted_ordinal: 1,
        terminal_ordinal: None,
        outcome: None,
        failure: None,
    };
    let dispatch = RelayDispatchRecord {
        command: RelayCommand::ClearQueuedPrompts,
        state: RelayDispatchState::Pending,
    };
    s.handled_commands.insert("handled".into(), receipt.clone());
    s.handled_commands.insert("both".into(), receipt);
    s.dispatches.insert("dispatch".into(), dispatch.clone());
    s.dispatches.insert("both".into(), dispatch);
    let agent = NativeAgent {
        availability: NativeAgentAvailability::Unknown,
        availability_reason: Some("reason".into()),
        stable_id: Some("stable".into()),
        owner_session_id: "owner".into(),
        session_id: "agent".into(),
        parent_session_id: Some("parent".into()),
        name: "name".into(),
        task: "task".into(),
        capabilities: NativeAgentCapabilities::default(),
        state: NativeAgentState::Running,
    };
    s.native_agents.insert("live".into(), agent.clone());
    s.native_agent_replay = Some([("replay".into(), agent)].into_iter().collect());
    let event = |key: &str| MailboxEvent {
        key: key.into(),
        source: "source".into(),
        wake: true,
        created_at_ms: 3,
        body: MailboxEventBody::OperatorAway {
            request: key.into(),
        },
    };
    s.pending_mailbox_events = vec![event("b"), event("a")];
    s.delivered_mailbox_event_keys.insert("delivered".into(), 5);
    s.notifications_read_through = 2;
    s.person_input_through = 3;
    s.trusted_user_inputs
        .push(mj_core::guardian::TrustedUserInput {
            id: "input".into(),
            kind: mj_core::guardian::TrustedUserInputKind::UserAnswer,
            title: Some("title".into()),
            prompt: "prompt".into(),
            action: "accept".into(),
            answers: vec![],
            legacy_reply: Some("reply".into()),
        });
    s.delegated_parent_instructions
        .push(mj_core::guardian::DelegatedParentInstruction {
            id: "instruction".into(),
            kind: mj_core::guardian::DelegatedParentInstructionKind::ParentMessage,
            text: "text".into(),
        });
    s.delegated_parent_instructions_omitted = true;
    s.prior_guardian_reviews
        .push(mj_core::guardian::PriorGuardianReview {
            review_id: Some("review".into()),
            tool: "tool".into(),
            action_summary: "action".into(),
            outcome: mj_core::guardian::Outcome::Allow,
            risk_level: None,
            user_authorization: None,
            rationale: Some("reason".into()),
        });
    s.turn_completion = Some(mj_core::activity::verdict::TurnCompletion {
        command_id: "cmd".into(),
        completed_ordinal: 7,
        decision: mj_core::activity::verdict::Decision::KeepCurrent,
    });
    s.continuation.attempts = 2;
    s.cancel_steer_receivers
        .insert("cancel".into(), "receiver".into());
    s.cancelling_prompt_id = Some("prompt".into());
    s.activity_turn_started_at_ms = Some(8);
    s.idle_since_ms = Some(9);
    s.activity_was_idle = Some(false);
    s.execution = mj_core::relay::RelayExecutionState::Running;
    s.latest_ordinal = 10;
    s.latest_digest = "a".repeat(64);
    s.acknowledged_through = 8;
    s.acknowledged_digest = "b".repeat(64);
    s.recovery_floor_ordinal = 7;
    s.recovery_floor_digest = "c".repeat(64);
    s.native_continuity_lost = true;
    s.replaced_unused_native_session_id = Some("old".into());
    s.native_session_opened_ordinal = Some(3);
    s.restored_native_session_unused = true;
    s.format_version = 35;
    s.config_options = Arc::new(vec![
        agent_client_protocol::v1::schema::SessionConfigOption::select(
            "thinking",
            "Thinking",
            "on",
            vec![agent_client_protocol::v1::schema::SessionConfigSelectOption::new("on", "On")],
        ),
    ]);
    s.agent_capabilities = Some(Box::default());
    s.agent_info =
        Some(serde_json::from_value(serde_json::json!({"name":"agent","version":"1"})).unwrap());
    s.runtime = Some(mj_core::harness_runtime::RuntimeReceipt {
        identity: mj_core::harness_runtime::RuntimeIdentity {
            id: Some("runtime".into()),
            harness: mj_core::config::HarnessKind::Codex,
            platform: "linux".into(),
            provenance: mj_core::harness_runtime::RuntimeProvenance::ManagedInstallation,
            components: vec![],
            unavailable_reason: None,
        },
        event_ordinal: 3,
        observed_at_ms: 4,
    });
    s.modes = Some(
        serde_json::from_value(serde_json::json!({"currentModeId":"mode","availableModes":[]}))
            .unwrap(),
    );
    s.available_commands = Arc::new(vec![
        serde_json::from_value(serde_json::json!({"name":"help","description":"help"})).unwrap(),
    ]);
    s.config.insert("model".into(), "one".into());
    s.active_prompt = Some(mj_core::relay::ActiveRelayPrompt {
        command_id: "prompt".into(),
        created_at_ms: 1,
        started_at_ms: 2,
    });
    s.queued_prompts.push(mj_core::relay::QueuedRelayPrompt {
        command_id: "queued".into(),
        created_at_ms: 1,
    });
    s.pending_user_shell_contexts
        .push(mj_core::relay::PendingUserShellContext {
            shell_command_id: "shell".into(),
            accepted_ordinal: 2,
            text: "output".into(),
            attached_command_id: Some("cmd".into()),
        });
    s.mailbox_hook_lease = Some(mj_core::relay::MailboxHookLease {
        lease_id: "lease".into(),
        events: vec![event("lease")],
        hook_event: "hook".into(),
        expires_at_ms: 30,
        steering: None,
    });
    s.mailbox_prompt_contexts
        .insert("cmd".into(), "mail".into());
    s.quota_interrupted_input
        .push(agent_client_protocol::v1::schema::ContentBlock::Text(
            agent_client_protocol::v1::schema::TextContent::new("input"),
        ));
    s.quota_prompt_contexts
        .insert("cmd".into(), s.quota_interrupted_input.clone());
    s.steered_prompt_contexts
        .insert("cmd".into(), s.quota_interrupted_input.clone());
    s.frozen_prompt_contexts
        .insert("cmd".into(), "frozen".into());
    s.active_user_shells.insert(
        "shell".into(),
        mj_core::relay::ActiveUserShell {
            command_id: "shell".into(),
            command: "true".into(),
            created_at_ms: 1,
            started_at_ms: Some(2),
        },
    );
    s.command_ledger_seal = Some("seal".into());
    s.checkpoint_barrier = Some("barrier".into());
    s.checkpoint_ready_through = Some(7);
    s.checkpoint_ready_digest = Some("d".repeat(64));
    s.harness_turn = Some(mj_core::relay::StoredHarnessTurn {
        autonomous: true,
        started_at_ms: 5,
        first_ordinal: 4,
    });
    s.last_harness_turn_started_ordinal = Some(4);
    s.cancelling_harness_turn = Some(mj_core::relay::HarnessTurnCancel {
        first_ordinal: 4,
        applied: true,
    });
    s.retained_command_receipts.insert("receipt".into());
    s.cancelled_command_admissions.insert("cancelled".into());
    let fixture_image = serde_json::to_value(&s).unwrap();
    let fixture_fields = fixture_image.as_object().unwrap();
    for field in [
        "review_open",
        "recorded_handbacks",
        "locally_reported_finishes",
        "completed_reply_message",
        "managed_subagent",
        "work_liveness",
        "harness_turn_work",
        "handback_checks",
        "latest_prompt_accepted_ordinal",
        "assessment_questions",
        "pending_elicitations",
        "assessment",
        "request",
        "notification_stack",
        "notifications_read_through",
        "person_input_through",
        "assessment_context",
        "trusted_user_inputs",
        "delegated_parent_instructions",
        "delegated_parent_instructions_omitted",
        "prior_guardian_reviews",
        "turn_completion",
        "continuation",
        "steering",
        "cancel_steer_receivers",
        "cancelling_prompt_id",
        "native_agents",
        "native_agent_replay",
        "goal",
        "capacity_retry",
        "retry_assessment",
        "activity_turn_started_at_ms",
        "store_id",
        "format_version",
        "idle_since_ms",
        "activity_was_idle",
        "session_id",
        "execution",
        "latest_ordinal",
        "latest_digest",
        "acknowledged_through",
        "acknowledged_digest",
        "recovery_floor_ordinal",
        "recovery_floor_digest",
        "native_session_id",
        "native_continuity_lost",
        "replaced_unused_native_session_id",
        "native_session_used",
        "native_use_evidence",
        "command_retention",
        "initial_command_ids",
        "legacy_command_retention",
        "native_session_opened_ordinal",
        "restored_native_session_unused",
        "agent_capabilities",
        "agent_info",
        "runtime",
        "config_options",
        "modes",
        "available_commands",
        "config",
        "accepted_launch",
        "active_prompt",
        "queued_prompts",
        "pending_prompt_context",
        "pending_user_shell_contexts",
        "pending_mailbox_events",
        "mailbox_hook_lease",
        "delivered_mailbox_event_keys",
        "mailbox_prompt_contexts",
        "quota_interrupted_input",
        "quota_prompt_contexts",
        "steered_prompt_contexts",
        "frozen_prompt_contexts",
        "active_user_shells",
        "command_ledger_seal",
        "checkpoint_barrier",
        "checkpoint_ready_through",
        "checkpoint_ready_digest",
        "harness_turn",
        "last_harness_turn_started_ordinal",
        "cancelling_harness_turn",
        "retained_command_receipts",
        "cancelled_command_admissions",
        "handled_commands",
        "dispatches",
        "in_place_move_hold",
    ] {
        assert!(
            fixture_fields.contains_key(field),
            "fixture does not populate {field}"
        );
    }
    db.commit_batch(&s, &[], None).unwrap();
    let loaded = diff::load_snapshot(&db.conn).unwrap();
    assert_eq!(s, loaded);
    assert_eq!(
        mj_core::relay::relay_state_digest(&s.operational_state()).unwrap(),
        mj_core::relay::relay_state_digest(&loaded.operational_state()).unwrap()
    );
    let changes = db.conn.total_changes();
    s.pending_prompt_context.as_mut().unwrap().text = "changed".into();
    db.commit_batch(&s, &[], None).unwrap();
    assert_eq!(
        db.conn.total_changes() - changes,
        1,
        "one state part must be the only SQL row changed"
    );
    assert_eq!(diff::load_snapshot(&db.conn).unwrap(), s);
}

#[test]
fn changing_one_keyed_column_does_not_serialize_the_other() {
    #[derive(PartialEq)]
    struct Unchanged;
    impl serde::Serialize for Unchanged {
        fn serialize<S: serde::Serializer>(&self, _: S) -> std::result::Result<S::Ok, S::Error> {
            panic!("unchanged value was serialized")
        }
    }
    let root = tempfile::tempdir().unwrap();
    let mut conn = schema::open_connection(root.path()).unwrap();
    schema::create_schema(&conn).unwrap();
    conn.execute("INSERT INTO commands VALUES('key','unchanged','1')", [])
        .unwrap();
    let unchanged = [("key".to_owned(), Unchanged)].into_iter().collect();
    let old_b = [("key".to_owned(), 1)].into_iter().collect();
    let new_b = [("key".to_owned(), 2)].into_iter().collect();
    let tx = conn.transaction().unwrap();
    diff::sync_pairs(
        &tx,
        ("commands", "command_id", "handled_json", "dispatch_json"),
        Some(&unchanged),
        &unchanged,
        Some(&old_b),
        &new_b,
    )
    .unwrap();
    tx.commit().unwrap();
    let row: (String, String) = conn
        .query_row(
            "SELECT handled_json,dispatch_json FROM commands WHERE command_id='key'",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(row, ("unchanged".into(), "2".into()));
}

#[test]
fn corrupt_partial_db_reimports_from_legacy_but_fence_refuses_corrupt_db() {
    let root = tempfile::tempdir().unwrap();
    let legacy = RelaySnapshot::new("test".into());
    std::fs::write(
        root.path().join("relay-state.json"),
        serde_json::to_vec(&legacy).unwrap(),
    )
    .unwrap();
    std::fs::write(root.path().join("relay.db"), b"not a sqlite file").unwrap();
    let (db, imported) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert!(imported.store_id.is_some());
    let mut expected = legacy;
    expected.store_id = imported.store_id.clone();
    assert_eq!(imported, expected);
    drop(db);
    // Now the downgrade fence is written and no recovery source exists: a
    // corrupt relay.db must fail loudly rather than wiping state.
    std::fs::write(root.path().join("relay.db"), b"not a sqlite file").unwrap();
    assert!(RelayDb::open_or_migrate(root.path(), "test").is_err());
}

#[test]
fn outbox_page_reads_from_acknowledged_frontier_when_recovery_floor_is_ahead() {
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    let mut e1 = mj_core::relay::RelayEvent {
        format: mj_core::relay::RELAY_EVENT_FORMAT_V2,
        ordinal: 1,
        previous_digest: String::new(),
        digest: String::new(),
        recorded_at_ms: 10,
        command_id: None,
        observation: mj_core::relay::RelayObservation::Notice {
            message: "one".into(),
        },
    };
    e1.digest = mj_core::relay::relay_event_digest(&e1).unwrap();
    let mut e2 = mj_core::relay::RelayEvent {
        format: mj_core::relay::RELAY_EVENT_FORMAT_V2,
        ordinal: 2,
        previous_digest: String::new(),
        digest: String::new(),
        recorded_at_ms: 20,
        command_id: None,
        observation: mj_core::relay::RelayObservation::Notice {
            message: "two".into(),
        },
    };
    e2.digest = mj_core::relay::relay_event_digest(&e2).unwrap();
    state.latest_ordinal = 2;
    state.latest_digest = e2.digest.clone();
    state.acknowledged_through = 0;
    state.acknowledged_digest = mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into();
    // Simulate checkpoint advancing recovery floor ahead of controller ACK.
    state.recovery_floor_ordinal = 1;
    state.recovery_floor_digest = e1.digest.clone();
    db.commit_batch(&state, &[e1.clone(), e2.clone()], None)
        .unwrap();
    let page = db
        .read_outbox_page(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST, 1024 * 1024)
        .unwrap();
    assert_eq!(page.events.len(), 2);
    assert_eq!(page.through_ordinal, 2);
    assert_eq!(page.through_digest, e2.digest);
}

#[test]
fn failed_replacement_import_preserves_existing_committed_database() {
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    state.store_id = Some("committed-store".into());
    db.commit_batch(&state, &[], None).unwrap();
    drop(db);
    // Write a mismatched-session legacy snapshot alongside the committed DB.
    let bad_legacy = RelaySnapshot::new("other-session".into());
    std::fs::write(
        root.path().join(mj_core::relay::RELAY_STATE_FILE),
        serde_json::to_vec(&bad_legacy).unwrap(),
    )
    .unwrap();
    assert!(RelayDb::open_or_migrate(root.path(), "test").is_err());
    assert!(!root.path().join("relay.db.new").exists());
    // Remove the invalid legacy file and verify the committed DB is untouched.
    std::fs::remove_file(root.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap();
    let (db, reopened) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(reopened.store_id.as_deref(), Some("committed-store"));
    drop(db);
}

#[test]
fn busy_database_is_not_unlinked_when_legacy_source_exists() {
    let root = tempfile::tempdir().unwrap();
    let legacy = RelaySnapshot::new("test".into());
    let legacy_bytes = serde_json::to_vec(&legacy).unwrap();
    std::fs::write(
        root.path().join(mj_core::relay::RELAY_STATE_FILE),
        &legacy_bytes,
    )
    .unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    state.store_id = Some("active-owner".into());
    db.commit_batch(&state, &[], None).unwrap();
    // Reintroduce a legacy file while `db` still holds the exclusive WAL lock.
    std::fs::write(
        root.path().join(mj_core::relay::RELAY_STATE_FILE),
        &legacy_bytes,
    )
    .unwrap();
    let err = match RelayDb::open_or_migrate(root.path(), "test") {
        Ok(_) => panic!("second opener must fail with busy lock"),
        Err(error) => error,
    };
    assert!(
        err.chain()
            .filter_map(|e| e.downcast_ref::<rusqlite::Error>())
            .any(|e| matches!(
                e.sqlite_error_code(),
                Some(rusqlite::ErrorCode::DatabaseBusy | rusqlite::ErrorCode::DatabaseLocked)
            )),
        "expected SQLITE_BUSY/LOCKED, got: {err:#}"
    );
    drop(db);
    // The original database was neither unlinked nor overwritten.
    let (db, reopened) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(reopened.store_id.as_deref(), Some("active-owner"));
    drop(db);
}

#[test]
fn legacy_import_applies_shipped_snapshot_upgrades_before_fencing() {
    let root = tempfile::tempdir().unwrap();
    let mut legacy = RelaySnapshot::new("test".into());
    legacy.format_version = 24;
    legacy.continuation.quota_suppressed = true;
    legacy.continuation.withdrawn_ordinal = None;
    legacy.legacy_command_retention = false;
    std::fs::write(
        root.path().join(mj_core::relay::RELAY_STATE_FILE),
        serde_json::to_vec(&legacy).unwrap(),
    )
    .unwrap();
    let (db, imported) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(imported.format_version, mj_core::relay::RELAY_STATE_VERSION);
    assert_eq!(imported.continuation.withdrawn_ordinal, Some(0));
    assert!(imported.legacy_command_retention);
    drop(db);
}

#[test]
fn legacy_import_skips_obsolete_damaged_sealed_segment() {
    use mj_core::relay::{
        RELAY_ACTIVE_SEGMENT, RELAY_EVENT_FORMAT_V1, RELAY_JOURNAL_DIR, RELAY_STATE_FILE,
        RelayEvent, RelayObservation, apply_relay_event, relay_event_digest,
    };
    let root = tempfile::tempdir().unwrap();
    let mut snap = RelaySnapshot::new("test".into());
    let mut events = Vec::new();
    for i in 1..=3u64 {
        let obs = RelayObservation::Warning {
            message: format!("w{i}"),
        };
        let mut ev = RelayEvent {
            ordinal: i,
            format: RELAY_EVENT_FORMAT_V1,
            previous_digest: snap.latest_digest.clone(),
            digest: String::new(),
            recorded_at_ms: i as i64,
            command_id: None,
            observation: obs,
        };
        ev.digest = relay_event_digest(&ev).unwrap();
        apply_relay_event(&mut snap, &ev).unwrap();
        events.push(ev);
    }
    snap.acknowledged_through = 2;
    snap.acknowledged_digest = events[1].digest.clone();
    snap.recovery_floor_ordinal = 2;
    snap.recovery_floor_digest = events[1].digest.clone();
    let journal = root.path().join(RELAY_JOURNAL_DIR);
    std::fs::create_dir_all(&journal).unwrap();
    // Corrupt obsolete sealed segment completely below the retained frontier.
    std::fs::write(
        journal.join("segment-1-2.jsonl.gz"),
        b"not a valid gzip stream",
    )
    .unwrap();
    std::fs::write(
        journal.join(RELAY_ACTIVE_SEGMENT),
        format!("{}\n", serde_json::to_string(&events[2]).unwrap()),
    )
    .unwrap();
    std::fs::write(
        root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&snap).unwrap(),
    )
    .unwrap();
    let (db, imported) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(imported.latest_ordinal, 3);
    let page = db
        .read_outbox_page(2, &events[1].digest, 64 * 1024)
        .unwrap();
    assert_eq!(page.events.len(), 1);
    assert_eq!(page.events[0].ordinal, 3);
}

#[test]
fn open_or_migrate_assigns_durable_store_id_and_preserves_existing() {
    use mj_core::relay::RELAY_STATE_FILE;
    // 1. Fresh root gets a durable 32-hex-char store_id that survives reopen.
    let fresh = tempfile::tempdir().unwrap();
    let (db, opened) = RelayDb::open_or_migrate(fresh.path(), "fresh").unwrap();
    let assigned = opened
        .store_id
        .clone()
        .expect("fresh root must assign store_id");
    assert_eq!(assigned.len(), 32);
    drop(db);
    let (_db2, reopened) = RelayDb::open_or_migrate(fresh.path(), "fresh").unwrap();
    assert_eq!(reopened.store_id.as_deref(), Some(assigned.as_str()));

    // 2. Restored seed without store_id gets one assigned durably.
    let seed_dir = tempfile::tempdir().unwrap();
    write_seed(seed_dir.path(), "seeded");
    let (db_seed, seeded) = RelayDb::open_or_migrate(seed_dir.path(), "seeded").unwrap();
    assert_eq!(seeded.store_id.as_deref().map(str::len), Some(32));
    drop(db_seed);

    // 3. Legacy snapshot with an existing store_id preserves it verbatim.
    let preserved = tempfile::tempdir().unwrap();
    let mut legacy = RelaySnapshot::new("legacy".into());
    legacy.store_id = Some("0123456789abcdef0123456789abcdef".into());
    std::fs::write(
        preserved.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&legacy).unwrap(),
    )
    .unwrap();
    let (_db3, imported) = RelayDb::open_or_migrate(preserved.path(), "legacy").unwrap();
    assert_eq!(
        imported.store_id.as_deref(),
        Some("0123456789abcdef0123456789abcdef")
    );
}

#[test]
fn legacy_import_rejects_snapshot_digest_mismatch_at_retained_frontier() {
    use mj_core::relay::RELAY_STATE_FILE;
    let root = tempfile::tempdir().unwrap();
    let mut snap = RelaySnapshot::new("test".into());
    snap.latest_ordinal = 5;
    snap.latest_digest = "a".repeat(64);
    snap.acknowledged_through = 5;
    snap.acknowledged_digest = "b".repeat(64);
    snap.recovery_floor_ordinal = 5;
    snap.recovery_floor_digest = "b".repeat(64);
    std::fs::write(
        root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&snap).unwrap(),
    )
    .unwrap();
    let err = RelayDb::open_or_migrate(root.path(), "test")
        .err()
        .expect("conflicting snapshot and retained digests must fail");
    assert!(
        format!("{err:#}").contains("conflicts with retained frontier"),
        "unexpected error: {err:#}"
    );
    // Legacy state must stay untouched on rejection.
    assert!(!root.path().join(mj_core::relay::RELAY_DB_FILE).exists());
}

#[test]
fn legacy_import_recovers_retained_pending_question_despite_damaged_older_history() {
    use mj_core::elicitation::ElicitationRequest;
    use mj_core::relay::{
        RELAY_ACTIVE_SEGMENT, RELAY_EVENT_FORMAT_V1, RELAY_JOURNAL_DIR, RELAY_STATE_FILE,
        RelayEvent, RelayObservation, apply_relay_event, relay_event_digest,
    };
    let root = tempfile::tempdir().unwrap();
    let mut snap = RelaySnapshot::new("test".into());
    let mut events = Vec::new();
    let request = ElicitationRequest {
        id: "q-retained".into(),
        message: "Proceed?".into(),
        title: None,
        description: None,
        fields: Vec::new(),
        tool_permission: None,
    };
    for (i, obs) in [
        RelayObservation::Warning {
            message: "old".into(),
        },
        RelayObservation::Warning {
            message: "ack-point".into(),
        },
        RelayObservation::ElicitationRequested {
            request: request.clone(),
        },
    ]
    .into_iter()
    .enumerate()
    {
        let ordinal = (i + 1) as u64;
        let mut ev = RelayEvent {
            ordinal,
            format: RELAY_EVENT_FORMAT_V1,
            previous_digest: snap.latest_digest.clone(),
            digest: String::new(),
            recorded_at_ms: ordinal as i64,
            command_id: None,
            observation: obs,
        };
        ev.digest = relay_event_digest(&ev).unwrap();
        apply_relay_event(&mut snap, &ev).unwrap();
        events.push(ev);
    }
    // Simulate a pre-pending-elicitations legacy snapshot where `assessment_questions`
    // records both an older missing ID and a retained ID, while `pending_elicitations`
    // is empty and the older segment between recovery_floor (0) and ack (2) is damaged.
    snap.recovery_floor_ordinal = 0;
    snap.recovery_floor_digest = RelaySnapshot::new("test".into()).latest_digest;
    snap.acknowledged_through = 2;
    snap.acknowledged_digest = events[1].digest.clone();
    snap.assessment_questions.insert("q-old".into());
    snap.assessment_questions.insert("q-retained".into());
    snap.pending_elicitations.clear();
    let journal = root.path().join(RELAY_JOURNAL_DIR);
    std::fs::create_dir_all(&journal).unwrap();
    std::fs::write(journal.join("segment-1-2.jsonl.gz"), b"damaged gzip bytes").unwrap();
    std::fs::write(
        journal.join(RELAY_ACTIVE_SEGMENT),
        format!("{}\n", serde_json::to_string(&events[2]).unwrap()),
    )
    .unwrap();
    std::fs::write(
        root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&snap).unwrap(),
    )
    .unwrap();
    let (_db, imported) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    assert_eq!(
        imported.pending_elicitations.get("q-retained"),
        Some(&Some(request)),
        "retained pending question body must be recovered even when older segment is damaged"
    );
    assert_eq!(
        imported.pending_elicitations.get("q-old"),
        Some(&None),
        "genuinely unrecoverable older ID stays marked unavailable"
    );
}

#[test]
fn newer_database_schema_with_changed_meta_columns_is_not_overwritten() {
    use mj_core::relay::{RELAY_DB_FILE, RELAY_STATE_FILE};
    // Case 1: newer `meta` table dropped `migration_state` / `import_source_digest`
    // while keeping `schema_version = 2`, alongside a legacy `relay-state.json`.
    let root1 = tempfile::tempdir().unwrap();
    let conn = schema::open_connection(root1.path()).unwrap();
    conn.execute_batch(
        "CREATE TABLE meta (id INTEGER PRIMARY KEY, schema_version INTEGER NOT NULL);
         INSERT INTO meta VALUES (1, 2);",
    )
    .unwrap();
    drop(conn);
    std::fs::write(
        root1.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&RelaySnapshot::new("test".into())).unwrap(),
    )
    .unwrap();
    let err = RelayDb::open_or_migrate(root1.path(), "test")
        .err()
        .expect("newer schema_version must be refused even when schema-1 columns are absent");
    assert!(
        format!("{err:#}").contains("unsupported relay database schema 2"),
        "unexpected error: {err:#}"
    );
    // Database must remain intact (still schema_version 2, not overwritten).
    let check = rusqlite::Connection::open(root1.path().join(RELAY_DB_FILE)).unwrap();
    let ver: u32 = check
        .query_row("SELECT schema_version FROM meta WHERE id=1", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(ver, 2);

    // Case 2: newer schema sets PRAGMA user_version = 3 and renames `meta`.
    let root2 = tempfile::tempdir().unwrap();
    let conn2 = schema::open_connection(root2.path()).unwrap();
    conn2
        .execute_batch("PRAGMA user_version = 3; CREATE TABLE meta_v3 (id INTEGER PRIMARY KEY);")
        .unwrap();
    drop(conn2);
    std::fs::write(
        root2.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&RelaySnapshot::new("test".into())).unwrap(),
    )
    .unwrap();
    let err2 = RelayDb::open_or_migrate(root2.path(), "test")
        .err()
        .expect("newer PRAGMA user_version must be refused even without meta table");
    assert!(
        format!("{err2:#}").contains("unsupported relay database schema 3"),
        "unexpected error: {err2:#}"
    );
}

#[test]
fn legacy_import_replays_journal_when_snapshot_is_absent() {
    use mj_core::relay::{
        RELAY_ACTIVE_SEGMENT, RELAY_EVENT_FORMAT_V1, RELAY_JOURNAL_DIR, RelayEvent,
        RelayObservation, apply_relay_event, relay_event_digest,
    };
    // 1. Journal-only root (no relay-state.json, no relay-seed.json).
    let root = tempfile::tempdir().unwrap();
    let mut expected = RelaySnapshot::new("journal-only".into());
    let mut ev1 = RelayEvent {
        ordinal: 1,
        format: RELAY_EVENT_FORMAT_V1,
        previous_digest: expected.latest_digest.clone(),
        digest: String::new(),
        recorded_at_ms: 10,
        command_id: None,
        observation: RelayObservation::Warning {
            message: "survived without snapshot".into(),
        },
    };
    ev1.digest = relay_event_digest(&ev1).unwrap();
    apply_relay_event(&mut expected, &ev1).unwrap();
    let journal = root.path().join(RELAY_JOURNAL_DIR);
    std::fs::create_dir_all(&journal).unwrap();
    std::fs::write(
        journal.join(RELAY_ACTIVE_SEGMENT),
        format!("{}\n", serde_json::to_string(&ev1).unwrap()),
    )
    .unwrap();
    let (db, imported) = RelayDb::open_or_migrate(root.path(), "journal-only").unwrap();
    assert_eq!(imported.latest_ordinal, 1);
    assert_eq!(imported.latest_digest, ev1.digest);
    let page = db
        .read_outbox_page(
            0,
            &RelaySnapshot::new("journal-only".into()).latest_digest,
            64 * 1024,
        )
        .unwrap();
    assert_eq!(page.events.len(), 1);
    assert_eq!(page.events[0].ordinal, 1);
    drop(db);

    // 2. Restored seed + journal (no relay-state.json).
    let seeded = tempfile::tempdir().unwrap();
    write_seed(seeded.path(), "from-seed");
    let seed_base =
        crate::relay::snapshot_from_restored_seed(seeded.path(), "seed-j".into()).unwrap();
    let mut ev2 = RelayEvent {
        ordinal: seed_base.latest_ordinal + 1,
        format: RELAY_EVENT_FORMAT_V1,
        previous_digest: seed_base.latest_digest.clone(),
        digest: String::new(),
        recorded_at_ms: 20,
        command_id: None,
        observation: RelayObservation::Warning {
            message: "replayed after seed".into(),
        },
    };
    ev2.digest = relay_event_digest(&ev2).unwrap();
    let seeded_journal = seeded.path().join(RELAY_JOURNAL_DIR);
    std::fs::create_dir_all(&seeded_journal).unwrap();
    std::fs::write(
        seeded_journal.join(RELAY_ACTIVE_SEGMENT),
        format!("{}\n", serde_json::to_string(&ev2).unwrap()),
    )
    .unwrap();
    let (db2, imported2) = RelayDb::open_or_migrate(seeded.path(), "seed-j").unwrap();
    assert_eq!(imported2.latest_ordinal, ev2.ordinal);
    assert_eq!(imported2.latest_digest, ev2.digest);
    assert_eq!(imported2.pending_prompt_context.unwrap().text, "from-seed");
    let page2 = db2
        .read_outbox_page(
            seed_base.latest_ordinal,
            &seed_base.latest_digest,
            64 * 1024,
        )
        .unwrap();
    assert_eq!(page2.events.len(), 1);
    assert_eq!(page2.events[0].ordinal, ev2.ordinal);
}

#[cfg(unix)]
#[test]
fn unreadable_existing_database_is_not_overwritten_on_open_error() {
    use mj_core::relay::{RELAY_DB_FILE, RELAY_STATE_FILE};
    use std::os::unix::fs::PermissionsExt;
    let root = tempfile::tempdir().unwrap();
    let (mut db, mut state) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
    state.store_id = Some("preserve-me".into());
    db.commit_batch(&state, &[], None).unwrap();
    drop(db);
    // Replace fence with a legacy snapshot and make relay.db unwritable
    // while leaving the directory writable. Opening fails before schema
    // detection and must refuse rather than overwriting the existing database.
    let mut legacy = RelaySnapshot::new("test".into());
    legacy.store_id = Some("stale-legacy".into());
    std::fs::write(
        root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&legacy).unwrap(),
    )
    .unwrap();
    let db_path = root.path().join(RELAY_DB_FILE);
    std::fs::set_permissions(&db_path, std::fs::Permissions::from_mode(0o400)).unwrap();
    let enforced = std::fs::OpenOptions::new()
        .write(true)
        .open(&db_path)
        .is_err();
    if enforced {
        let result = RelayDb::open_or_migrate(root.path(), "test");
        std::fs::set_permissions(&db_path, std::fs::Permissions::from_mode(0o600)).unwrap();
        assert!(
            result.is_err(),
            "non-corruption open failure must refuse rather than overwrite relay.db"
        );
        // Verify original committed database survived untouched.
        std::fs::remove_file(root.path().join(RELAY_STATE_FILE)).unwrap();
        let (_db2, reopened) = RelayDb::open_or_migrate(root.path(), "test").unwrap();
        assert_eq!(reopened.store_id.as_deref(), Some("preserve-me"));
    } else {
        std::fs::set_permissions(&db_path, std::fs::Permissions::from_mode(0o600)).unwrap();
    }
}

#[test]
fn dual_engine_differential_session_lifecycle_matches_exact_digests_and_state() {
    use crate::relay::{
        DurableRelay, RELAY_ACTIVE_SEGMENT, RELAY_EVENT_GENESIS_DIGEST, RELAY_JOURNAL_DIR,
        RELAY_STATE_FILE, RelayCommand, RelayCommandOutcome, RelayObservation, RelayRequest,
        RelayResponseBody, RelayResponsePayload,
        test_support::{acknowledge_relay, prompt, relay_request, submit_relay},
    };
    use agent_client_protocol::v1::schema::{ContentBlock, ContentChunk, SessionUpdate};
    use mj_core::relay::{RelaySnapshot, apply_relay_event, relay_state_digest};

    // 1. Drive a multi-turn lifecycle through live DurableRelay (SQLite RelayDb).
    let live_root = tempfile::tempdir().unwrap();
    let mut live = DurableRelay::open(live_root.path(), "diff-session", "1.0.0").unwrap();
    live.set_acp_ready(true);
    let store_id = live.snapshot.store_id.clone().expect("store_id assigned");

    submit_relay(
        &mut live,
        "config-01",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "claude-opus-4-6".into(),
        },
    );
    let claimed = live.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    live.record_command_completed("config-01", RelayCommandOutcome::Configured)
        .unwrap();

    submit_relay(&mut live, "prompt-01", prompt("Explain the relay design"));
    let claimed = live.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    for piece in ["First ", "coalesced ", "chunk."] {
        live.record_session_update(SessionUpdate::AgentMessageChunk(ContentChunk::new(
            ContentBlock::from(piece),
        )))
        .unwrap();
    }
    let question = mj_core::elicitation::ElicitationRequest::from_acp_params(
        "elicit-1",
        serde_json::json!({
            "mode": "form",
            "sessionId": "diff-session",
            "message": "Proceed?",
            "requestedSchema": {"type": "object", "properties": {}}
        }),
    )
    .unwrap();
    live.record_observation(RelayObservation::ElicitationRequested { request: question })
        .unwrap();
    live.record_observation(RelayObservation::ElicitationResolved {
        elicitation_id: "elicit-1".into(),
        action: "accept".into(),
        reply: Some("yes".into()),
        answers: None,
        permission_decision: None,
    })
    .unwrap();
    live.record_command_completed(
        "prompt-01",
        RelayCommandOutcome::Prompt {
            stop_reason: "end_turn".into(),
            usage: None,
            diagnostic: None,
            work_facts: None,
        },
    )
    .unwrap();

    // Mailbox enqueue -> hook lease drain -> ack.
    let mail = mj_core::mailbox::MailboxEvent {
        key: "mail-1".into(),
        created_at_ms: 100,
        source: "peer".into(),
        wake: false,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "check tests".into(),
        },
    };
    submit_relay(
        &mut live,
        "deliver-mail-01",
        RelayCommand::DeliverMailboxEvent { event: mail },
    );
    let drained = live.handle(relay_request(
        "drain-1",
        RelayRequest::DrainMailbox {
            hook_event: "PostToolBatch".into(),
            conversation_id: None,
            initial_num_steps: None,
        },
    ));
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::MailboxDrained {
                lease_id: Some(lease_id),
                count: 1,
                ..
            },
    } = drained.body
    else {
        panic!("expected leased mailbox drain, got {:?}", drained.body);
    };
    let _ = live.handle(relay_request(
        "ack-mail-1",
        RelayRequest::AckMailbox { lease_id },
    ));

    // Checkpoint cut and completion.
    submit_relay(
        &mut live,
        "checkpoint-01",
        RelayCommand::BeginCheckpoint {
            reason: Some("differential".into()),
            preserves_uncertain_steering: false,
        },
    );
    let claimed = live.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    live.record_checkpoint_ready("checkpoint-01").unwrap();
    submit_relay(
        &mut live,
        "checkpoint-done-01",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "checkpoint-01".into(),
        },
    );

    let live_events = live.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    assert!(!live_events.is_empty());
    let live_state_before_ack = live.operational_state();
    let live_digest_before_ack = relay_state_digest(&live_state_before_ack).unwrap();

    // 2. Replay the exact event stream from genesis through the legacy JSONL
    //    path (`apply_relay_event` + `relay-state.json` + `active.jsonl`) and
    //    import via `RelayDb::open_or_migrate`.
    let legacy_root = tempfile::tempdir().unwrap();
    let mut genesis_snap = RelaySnapshot::new("diff-session".into());
    genesis_snap.store_id = Some(store_id);
    std::fs::write(
        legacy_root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&genesis_snap).unwrap(),
    )
    .unwrap();
    let journal_dir = legacy_root.path().join(RELAY_JOURNAL_DIR);
    std::fs::create_dir_all(&journal_dir).unwrap();
    let mut jsonl = Vec::new();
    let mut pure_applied = genesis_snap.clone();
    for event in &live_events {
        serde_json::to_writer(&mut jsonl, event).unwrap();
        jsonl.push(b'\n');
        apply_relay_event(&mut pure_applied, event).unwrap();
        pure_applied.latest_ordinal = event.ordinal;
        pure_applied.latest_digest = event.digest.clone();
    }
    std::fs::write(journal_dir.join(RELAY_ACTIVE_SEGMENT), jsonl).unwrap();

    let (imported_db, imported_snap) =
        RelayDb::open_or_migrate(legacy_root.path(), "diff-session").unwrap();
    assert_eq!(imported_snap.latest_ordinal, live.snapshot.latest_ordinal);
    assert_eq!(imported_snap.latest_digest, live.snapshot.latest_digest);
    let imported_events = imported_db
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST, 0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap();
    assert_eq!(imported_events.len(), live_events.len());
    for (live_ev, imp_ev) in live_events.iter().zip(imported_events.iter()) {
        assert_eq!(live_ev.ordinal, imp_ev.ordinal);
        assert_eq!(live_ev.format, imp_ev.format);
        assert_eq!(live_ev.previous_digest, imp_ev.previous_digest);
        assert_eq!(live_ev.digest, imp_ev.digest);
    }

    // Reopen both roots as DurableRelay and compare full operational state digests.
    drop(imported_db);
    let mid_ordinal = live_events[live_events.len() / 2].ordinal;
    acknowledge_relay(&mut live, "ack-live", mid_ordinal);
    live.flush_for_clean_shutdown().unwrap();
    let expected_live_snap = live.snapshot.clone();
    drop(live);

    let mut reopened_imported =
        DurableRelay::open(legacy_root.path(), "diff-session", "1.0.0").unwrap();
    reopened_imported.set_acp_ready(true);
    // Pure genesis replay has no pre-reopen live idle_since_ms timestamp; every
    // event-derived field and digest must match bit-for-bit.
    let mut normalized_live = live_state_before_ack;
    let mut normalized_imp = reopened_imported.operational_state();
    normalized_live.idle_since_ms = None;
    normalized_imp.idle_since_ms = None;
    normalized_live.inferred_idle_since_ms = None;
    normalized_imp.inferred_idle_since_ms = None;
    normalized_live.activity = None;
    normalized_imp.activity = None;
    assert_eq!(
        normalized_imp, normalized_live,
        "live SQLite engine and legacy JSONL replay/import must yield identical operational state"
    );
    assert_eq!(
        relay_state_digest(&normalized_imp).unwrap(),
        relay_state_digest(&normalized_live).unwrap(),
        "live SQLite engine and legacy JSONL replay/import must yield identical state digests"
    );
    acknowledge_relay(&mut reopened_imported, "ack-imp", mid_ordinal);
    reopened_imported.flush_for_clean_shutdown().unwrap();
    drop(reopened_imported);

    let reopened_live = DurableRelay::open(live_root.path(), "diff-session", "1.0.0").unwrap();
    assert_eq!(
        reopened_live.snapshot.latest_ordinal,
        expected_live_snap.latest_ordinal
    );
    assert_eq!(
        reopened_live.snapshot.latest_digest,
        expected_live_snap.latest_digest
    );
    assert_eq!(reopened_live.snapshot.acknowledged_through, mid_ordinal);
    assert_eq!(reopened_live.snapshot.store_id, expected_live_snap.store_id);
    let reopened_imported =
        DurableRelay::open(legacy_root.path(), "diff-session", "1.0.0").unwrap();
    let mut live_reopened_state = reopened_live.operational_state();
    let mut imp_reopened_state = reopened_imported.operational_state();
    live_reopened_state.idle_since_ms = None;
    imp_reopened_state.idle_since_ms = None;
    live_reopened_state.inferred_idle_since_ms = None;
    imp_reopened_state.inferred_idle_since_ms = None;
    live_reopened_state.activity = None;
    imp_reopened_state.activity = None;
    assert_eq!(
        relay_state_digest(&live_reopened_state).unwrap(),
        relay_state_digest(&imp_reopened_state).unwrap(),
    );
    assert_eq!(
        pure_applied.latest_ordinal,
        reopened_live.snapshot.latest_ordinal
    );
    assert_eq!(
        pure_applied.latest_digest,
        reopened_live.snapshot.latest_digest
    );
    let _ = live_digest_before_ack;
}

#[test]
fn unreadable_outbox_attach_reports_a_recovery_cursor() {
    use mj_core::relay::{
        RELAY_EVENT_GENESIS_DIGEST, RELAY_PROTOCOL_VERSION, RelayErrorCode, RelayErrorDetail,
        RelayObservation, RelayRequest, RelayRequestEnvelope, RelayResponseBody,
    };
    for corruption in [
        "json",
        "payload",
        "metadata",
        "gap",
        "link",
        "latest",
        "missing_frontier",
    ] {
        let root = tempfile::tempdir().unwrap();
        let mut relay =
            super::super::DurableRelay::open(root.path(), "corrupt-test", "test").unwrap();
        for i in 1..=4 {
            relay
                .record_observation(RelayObservation::Warning {
                    message: format!("event {i}"),
                })
                .unwrap();
        }
        let events = relay.db.recent_outbox_events(4).unwrap();
        match corruption {
            "json" => {
                relay
                    .db
                    .conn
                    .execute(
                        "UPDATE outbox_events SET payload = x'ff' WHERE ordinal = 2",
                        [],
                    )
                    .unwrap();
            }
            "payload" => {
                let mut event = events[1].clone();
                event.observation = RelayObservation::Warning {
                    message: "tampered".into(),
                };
                relay
                    .db
                    .conn
                    .execute(
                        "UPDATE outbox_events SET payload = ?1 WHERE ordinal = 2",
                        [serde_json::to_vec(&event).unwrap()],
                    )
                    .unwrap();
            }
            "link" => {
                let mut event = events[1].clone();
                event.format = mj_core::relay::RELAY_EVENT_FORMAT_V1;
                event.previous_digest = RELAY_EVENT_GENESIS_DIGEST.into();
                event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
                relay
                    .db
                    .conn
                    .execute(
                        "UPDATE outbox_events SET digest = ?1, payload = ?2 WHERE ordinal = 2",
                        rusqlite::params![event.digest, serde_json::to_vec(&event).unwrap()],
                    )
                    .unwrap();
            }
            "metadata" => {
                relay
                    .db
                    .conn
                    .execute(
                        "UPDATE outbox_events SET digest = 'invalid' WHERE ordinal = 2",
                        [],
                    )
                    .unwrap();
            }
            "gap" => {
                relay
                    .db
                    .conn
                    .execute("DELETE FROM outbox_events WHERE ordinal = 2", [])
                    .unwrap();
            }
            "missing_frontier" => {
                relay
                    .db
                    .conn
                    .execute("DELETE FROM outbox_events WHERE ordinal = 4", [])
                    .unwrap();
            }
            _ => {
                relay
                    .db
                    .conn
                    .execute(
                        "UPDATE outbox_events SET payload = x'ff' WHERE ordinal = 4",
                        [],
                    )
                    .unwrap();
            }
        }
        let request = RelayRequestEnvelope {
            request_id: "attach".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: RelayRequest::Attach {
                after_ordinal: 0,
                after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
                known_state_digest: None,
            },
        };
        let expected = if matches!(corruption, "latest" | "missing_frontier") {
            &events[3]
        } else {
            &events[2]
        };
        let response = relay.handle(request.clone());
        match response.body {
            RelayResponseBody::Error { error } => {
                assert_eq!(error.code, RelayErrorCode::Desynchronized, "{corruption}");
                assert!(!error.retryable);
                match error.detail.unwrap() {
                    RelayErrorDetail::Desynchronized {
                        earliest_available,
                        earliest_digest,
                        ..
                    } => {
                        assert_eq!(earliest_available, expected.ordinal);
                        assert_eq!(earliest_digest, expected.digest);
                    }
                    _ => panic!("wrong detail"),
                }
            }
            _ => panic!("expected corruption: {corruption}"),
        }
        let error = match relay.take_raw_attach(&request, None) {
            Ok(Some(raw)) => raw.finish_payload().unwrap_err(),
            Err(error) => error,
            _ => panic!("expected raw attach"),
        };
        let corrupt = error.downcast_ref::<UnreadableRelayOutbox>().unwrap();
        let error = relay
            .desynchronized_after_unreadable_outbox(
                0,
                RELAY_EVENT_GENESIS_DIGEST,
                corrupt.recover_after,
                corrupt.detail.clone(),
            )
            .unwrap();
        assert!(
            matches!(error.detail, Some(RelayErrorDetail::Desynchronized { earliest_available, ref earliest_digest, .. }) if earliest_available == expected.ordinal && earliest_digest == &expected.digest)
        );
        if !matches!(corruption, "latest" | "missing_frontier") {
            let response = relay.handle(RelayRequestEnvelope {
                request_id: "retry".into(),
                protocol_version: RELAY_PROTOCOL_VERSION,
                request: RelayRequest::Attach {
                    after_ordinal: expected.ordinal,
                    after_digest: expected.digest.clone(),
                    known_state_digest: None,
                },
            });
            assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
        }
        assert!(relay.db.recent_outbox_events(4).is_err(), "{corruption}");
        drop(relay);
        // Startup validates outbox rows without letting a damaged warm-cache
        // row strand an intact committed snapshot: reopen succeeds with an
        // empty hot-event cache and Attach still reports the recovery cursor.
        let mut reopened =
            super::super::DurableRelay::open(root.path(), "corrupt-test", "test").unwrap();
        assert!(
            reopened.hot_events.is_empty(),
            "corrupt outbox rows must never warm turn context: {corruption}"
        );
        let reopened_attach = reopened.handle(request);
        assert!(
            matches!(
                reopened_attach.body,
                RelayResponseBody::Error { error }
                    if error.code == RelayErrorCode::Desynchronized
                        && matches!(
                            error.detail,
                            Some(RelayErrorDetail::Desynchronized {
                                earliest_available,
                                ref earliest_digest,
                                ..
                            }) if earliest_available == expected.ordinal
                                && earliest_digest == &expected.digest
                        )
            ),
            "reopened attach must still offer recovery cursor: {corruption}"
        );
    }
}

#[test]
fn legacy_import_opens_past_damaged_historical_sealed_segment_and_attach_recovers() {
    use mj_core::relay::{
        RELAY_ACTIVE_SEGMENT, RELAY_EVENT_FORMAT_V1, RELAY_EVENT_GENESIS_DIGEST, RELAY_JOURNAL_DIR,
        RELAY_PROTOCOL_VERSION, RELAY_STATE_FILE, RelayErrorCode, RelayErrorDetail, RelayEvent,
        RelayObservation, RelayRequest, RelayRequestEnvelope, RelayResponseBody,
        RelayResponsePayload, apply_relay_event, relay_event_digest,
    };
    let root = tempfile::tempdir().unwrap();
    let mut snap = RelaySnapshot::new("damaged-sealed".into());
    let mut events = Vec::new();
    for i in 1..=6u64 {
        let mut ev = RelayEvent {
            ordinal: i,
            format: RELAY_EVENT_FORMAT_V1,
            previous_digest: snap.latest_digest.clone(),
            digest: String::new(),
            recorded_at_ms: i as i64,
            command_id: None,
            observation: RelayObservation::Warning {
                message: format!("event-{i}"),
            },
        };
        ev.digest = relay_event_digest(&ev).unwrap();
        apply_relay_event(&mut snap, &ev).unwrap();
        events.push(ev);
    }
    // Snapshot covers ordinals 1..=5; ordinal 6 is an unpersisted crash tail.
    let mut persisted_snap = RelaySnapshot::new("damaged-sealed".into());
    for ev in &events[..5] {
        apply_relay_event(&mut persisted_snap, ev).unwrap();
    }
    let journal = root.path().join(RELAY_JOURNAL_DIR);
    std::fs::create_dir_all(&journal).unwrap();
    // Corrupt sealed segment 1..=2 entirely before the snapshot frontier.
    std::fs::write(
        journal.join("segment-00000000000000000001-00000000000000000002.jsonl.gz"),
        b"not a gzip stream",
    )
    .unwrap();
    // Intact sealed segment 3..=4 before the snapshot frontier.
    {
        use std::io::Write as _;
        let mut enc = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::default());
        for ev in &events[2..4] {
            writeln!(enc, "{}", serde_json::to_string(ev).unwrap()).unwrap();
        }
        std::fs::write(
            journal.join("segment-00000000000000000003-00000000000000000004.jsonl.gz"),
            enc.finish().unwrap(),
        )
        .unwrap();
    }
    // Active segment holds ordinal 5 (boundary) + ordinal 6 (unpersisted crash tail).
    std::fs::write(
        journal.join(RELAY_ACTIVE_SEGMENT),
        format!(
            "{}\n{}\n",
            serde_json::to_string(&events[4]).unwrap(),
            serde_json::to_string(&events[5]).unwrap(),
        ),
    )
    .unwrap();
    std::fs::write(
        root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&persisted_snap).unwrap(),
    )
    .unwrap();

    // Opening must migrate cleanly, replay crash tail 6, and serve operational state.
    let mut relay =
        super::super::DurableRelay::open(root.path(), "damaged-sealed", "1.0.0").unwrap();
    assert_eq!(relay.latest_ordinal(), 6);
    assert_eq!(relay.latest_digest(), events[5].digest);

    // Attach from genesis reports Desynchronized pointing to the first readable
    // event after the corrupt sealed segment (ordinal 3).
    let response = relay.handle(RelayRequestEnvelope {
        request_id: "attach-corrupt".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal: 0,
            after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            known_state_digest: None,
        },
    });
    let RelayResponseBody::Error { error } = response.body else {
        panic!("expected Desynchronized, got {response:?}");
    };
    assert_eq!(error.code, RelayErrorCode::Desynchronized);
    let Some(RelayErrorDetail::Desynchronized {
        earliest_available,
        earliest_digest,
        latest,
        ..
    }) = error.detail
    else {
        panic!("expected Desynchronized detail: {error:?}");
    };
    assert_eq!(earliest_available, 3);
    assert_eq!(earliest_digest, events[2].digest);
    assert_eq!(latest, 6);

    // Re-attaching at the recovery cursor delivers events 4, 5, and 6 cleanly.
    let recovered = relay.handle(RelayRequestEnvelope {
        request_id: "attach-recover".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal: earliest_available,
            after_digest: earliest_digest,
            known_state_digest: None,
        },
    });
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::Attached {
            events: replayed, ..
        },
    } = recovered.body
    else {
        panic!("expected recovered Attach payload, got {recovered:?}");
    };
    let ordinals: Vec<u64> = replayed.iter().map(|e| e.ordinal).collect();
    assert_eq!(ordinals, vec![4, 5, 6]);
}
