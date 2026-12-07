use super::test_fixtures::set_session_draft_input_at;
use super::test_fixtures::{event_digest, materialized_session};
use super::*;
use mj_core::config::HarnessKind;
use mj_core::state::{
    HostContainerSize, ManagedCheckoutKind, ManagedWorktreeTarget, MaterializedTurn,
    MaterializedTurnOutcome, PublicationAssessment, PublicationState, QueuedCommandKind,
    TranscriptBody, TurnOutcomeKind,
};

use mj_core::relay::RELAY_EVENT_GENESIS_DIGEST;
use rusqlite::OptionalExtension;

#[test]
fn invalid_project_locations_are_refused_before_database_admission() {
    use mj_core::project_catalog::ProjectLocation;
    let valid = ProjectLocation {
        host: "remote".into(),
        directory: "/projects/app".into(),
        checkout_root: "/projects/app".into(),
        repository_root: "/projects/app".into(),
        identity: mj_core::repository::RepositoryIdentity::Github("acme".into(), "app".into()),
        seen_at: "now".into(),
    };
    for field in 0..4 {
        let mut location = valid.clone();
        match field {
            0 => location.directory = "relative".into(),
            1 => location.checkout_root = "--path-format=absolute".into(),
            2 => location.repository_root = "relative".into(),
            _ => location.host.clear(),
        }
        let error = store_project_location(&location).unwrap_err().to_string();
        assert!(error.contains("must contain absolute"), "{error}");
    }
}

#[test]
fn a_bounded_prompt_search_reports_that_it_stopped_early() {
    // Without the flag a caller cannot tell ten matches from the first ten of
    // many, and will present a partial answer as a whole one.
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    live_sessions(&database, &[("session-1", "bundle-1")]);
    for index in 0..50 {
        record_prompt_to(
            &database,
            "session-1",
            "bundle-1",
            index,
            Some("2026-01-01T00:00:00Z"),
            &format!("ship it {index}"),
        )
        .unwrap();
    }

    let found = search_prompt_page_from(
        &database,
        "session-1",
        "bundle-1",
        HistoryScope::Session,
        "ship",
        None,
        10,
    )
    .unwrap();
    assert_eq!(found.entries.len(), 10);
    assert!(
        found.next.is_some(),
        "a search that stopped early reported a complete answer"
    );

    let all = search_prompt_page_from(
        &database,
        "session-1",
        "bundle-1",
        HistoryScope::Session,
        "ship",
        None,
        100,
    )
    .unwrap();
    assert_eq!(all.entries.len(), 50);
    assert!(
        all.next.is_none(),
        "a complete answer reported itself partial"
    );

    // Ten distinct prompts, each sent twice: the older copies add no match.
    for round in 0..2 {
        for index in 0..10 {
            record_prompt_to(
                &database,
                "session-1",
                "bundle-1",
                100 + round * 10 + index,
                Some("2026-01-01T00:00:00Z"),
                &format!("repeat {index}"),
            )
            .unwrap();
        }
    }
    // Hard-won: a58ad7eb8: a full page followed only by repeats claimed more matches existed
    let repeats = search_prompt_page_from(
        &database,
        "session-1",
        "bundle-1",
        HistoryScope::Session,
        "repeat",
        None,
        10,
    )
    .unwrap();
    assert_eq!(repeats.entries.len(), 10);
    assert!(repeats.next.is_none(), "repeated text is not another match");

    // However often each is repeated, the ten texts fill one page exactly.
    for round in 2..5 {
        for index in 0..10 {
            record_prompt_to(
                &database,
                "session-1",
                "bundle-1",
                100 + round * 10 + index,
                Some("2026-01-01T00:00:00Z"),
                &format!("repeat {index}"),
            )
            .unwrap();
        }
    }
    let repeated = search_prompt_page_from(
        &database,
        "session-1",
        "bundle-1",
        HistoryScope::Session,
        "repeat",
        None,
        10,
    )
    .unwrap();
    assert_eq!(repeated.entries.len(), 10);
    assert!(repeated.next.is_none());
}

/// The eviction the daemon performs depends on the typed cause reaching the
/// refresher through `Controller::load`, which is three `anyhow` hops away.
/// Nothing plumbs it; this pins that nothing has to.
#[test]
fn store_schema_mismatch_survives_the_controller_load_error_chain() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    drop(schema::open_writer(&database).unwrap());
    migrate_store_underneath(&database);

    let error = load_state_from(&database).unwrap_err();

    let mismatch = error
        .chain()
        .find_map(|cause| cause.downcast_ref::<StoreSchemaMismatch>())
        .expect("the mismatch survives every hop to the caller");
    assert_eq!(mismatch.found, SCHEMA_VERSION + 1);
    assert_eq!(mismatch.supported, SCHEMA_VERSION);
}

/// The writer verifies the schema once, when it opens. Issue #24 is what
/// happens next: another process migrated the store, and this lane kept
/// writing rows the store's new ladder does not expect. Every queued write is
/// now refused with the reason.
// Hard-won: b19f7b1c: a queued projection write after another process advances the store
#[test]
fn writer_refuses_a_projection_write_after_the_store_moves() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let owner = start_database_writer_at(&database, false).unwrap();
    let writer = owner.writer.clone();
    migrate_store_underneath(&database);

    let mutation = MaterializedSessionMutation {
        last_activity_at_ms: Some(105),
        ..MaterializedSessionMutation::default()
    };
    let digest = event_digest(1);
    let failure = writer
        .execute("apply_projection_event", move |connection| {
            apply_projection_page_with_test(connection, "session-1", |page| {
                page.apply(1, RELAY_EVENT_GENESIS_DIGEST, &digest, &mutation)
            })
        })
        .unwrap_err();

    assert_mismatch(&failure);
    // Read back on a raw connection: the store is ahead of this build now, so
    // every reader this crate offers correctly refuses to open it.
    let applied = Connection::open(&database)
        .unwrap()
        .query_row(
            "SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id = 'session-1'",
            [],
            |row| row.get::<_, i64>(0),
        )
        .optional()
        .unwrap();
    assert_eq!(
        applied,
        Some(0),
        "the refused write left the projection where it was"
    );
    owner.shutdown().unwrap();
}

// Hard-won: b19f7b1c: a queued receipt write after another process advances the store
#[test]
fn writer_refuses_a_read_receipt_after_the_store_moves() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let owner = start_database_writer_at(&database, false).unwrap();
    let writer = owner.writer.clone();
    migrate_store_underneath(&database);

    let failure = writer
        .execute("persist_read_receipt", move |connection| {
            persist_read_receipt_with(connection, "client-1", DEFAULT_WORKSPACE_ID, "session-1", 0)
        })
        .unwrap_err();

    assert_mismatch(&failure);
    let receipts = Connection::open(&database)
        .unwrap()
        .query_row("SELECT count(*) FROM client_read_frontiers", [], |row| {
            row.get::<_, i64>(0)
        })
        .unwrap();
    assert_eq!(receipts, 0, "the refused receipt wrote no row");
    owner.shutdown().unwrap();
}

/// Moves the store's recorded schema forward the way another build's ladder
/// would, under a writer that has already opened it.
fn migrate_store_underneath(path: &Path) {
    schema::advance_test_schema(path, SCHEMA_VERSION + 1, SCHEMA_VERSION + 1);
}

fn assert_mismatch(failure: &anyhow::Error) {
    let mismatch = failure
        .chain()
        .find_map(|cause| cause.downcast_ref::<StoreSchemaMismatch>())
        .unwrap_or_else(|| panic!("the refusal names the divergence, got {failure:#}"));
    assert_eq!(mismatch.found, SCHEMA_VERSION + 1);
    assert_eq!(mismatch.supported, SCHEMA_VERSION);
    assert_eq!(
        mismatch.reason,
        StoreSchemaMismatchReason::Incompatible {
            minimum_compatible: SCHEMA_VERSION + 1,
        }
    );
}

#[test]
fn compatible_migration_preserves_new_data_through_existing_session_writes() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("mj.sqlite3");
    let mut record = session("session-1", "project-1");
    save_session_to(&database, &record).unwrap();
    let owner = start_database_writer_at(&database, false).unwrap();
    let raw = Connection::open(&database).unwrap();
    raw.execute_batch(
        "ALTER TABLE sessions ADD COLUMN future_note TEXT;
         UPDATE sessions SET future_note = 'new feature data';
         CREATE TABLE future_feature(value TEXT NOT NULL);
         INSERT INTO future_feature VALUES ('keep');",
    )
    .unwrap();
    schema::advance_test_schema(&database, SCHEMA_VERSION + 1, SCHEMA_VERSION);

    // The real generic upsert, as a writer that knows nothing of the log runs
    // it: an older daemon, or this build against a newer store.
    let upsert = |label: &'static str, record: &SessionRecord| {
        let record = record.clone();
        owner
            .writer
            .execute(label, move |connection| {
                let tx = connection.transaction()?;
                insert_session(
                    &tx,
                    &record,
                    &crate::database::state_io::configured_sessions_root(),
                )?;
                tx.commit()?;
                Ok(())
            })
            .unwrap();
    };
    let logged = || {
        session_native_conversations_with(&raw)
            .unwrap()
            .remove(&record.id)
            .unwrap_or_default()
    };
    let logged_pairs = || logged().keys().cloned().collect::<BTreeSet<_>>();
    let released_seq = |harness: HarnessKind, native_session_id: &str| {
        logged()[&(harness, native_session_id.to_owned())]
    };

    // Setting the session's first identity logged nothing, and rewriting that
    // same identity adds nothing.
    record.title = "updated by older build".into();
    upsert("save session", &record);
    assert!(logged().is_empty(), "an unchanged rewrite logs nothing");

    // As the backfill leaves every row that already named a conversation, the
    // log holds the identity the row still carries. Replacing it must succeed
    // even though the value it replaces is logged: an upsert's ABORT policy
    // overrides OR IGNORE inside a trigger.
    raw.execute(
        "INSERT INTO session_native_conversations(session_id, harness_kind, native_session_id, released_seq)
         VALUES (?1, ?2, ?3, 0)",
        [&record.id, HarnessKind::Codex.id(), "native-1"],
    )
    .unwrap();
    record.native_session_id = Some("native-2".into());
    upsert("replace native session", &record);
    assert_eq!(
        logged_pairs(),
        BTreeSet::from([(HarnessKind::Codex, "native-1".to_owned())]),
        "replacing an already-logged identity succeeds and logs it once"
    );
    assert!(
        released_seq(HarnessKind::Codex, "native-1") > 0,
        "a backfilled entry that is released moves above the sequence it was backfilled at"
    );

    // An upsert that replaces the harness as well logs the old pair under the
    // harness it ran under.
    record.harness_kind = HarnessKind::Claude;
    record.native_session_id = Some("native-3".into());
    upsert("replace harness and native session", &record);
    assert_eq!(
        logged_pairs(),
        BTreeSet::from([
            (HarnessKind::Codex, "native-1".to_owned()),
            (HarnessKind::Codex, "native-2".to_owned()),
        ]),
        "the replaced pair is logged under the harness it ran under"
    );
    owner.shutdown().unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].title,
        record.title
    );
    // The ordinary path-taking writer reopens the future store too.
    record.title = "updated after reopening".into();
    save_session_to(&database, &record).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].title,
        record.title
    );
    assert_eq!(
        raw.query_row(
            "SELECT future_note FROM sessions WHERE session_id = 'session-1'",
            [],
            |row| row.get::<_, String>(0)
        )
        .unwrap(),
        "new feature data"
    );
    assert_eq!(
        raw.query_row("SELECT value FROM future_feature", [], |row| row
            .get::<_, String>(0))
            .unwrap(),
        "keep"
    );
    assert_eq!(
        logged_pairs(),
        BTreeSet::from([
            (HarnessKind::Codex, "native-1".to_owned()),
            (HarnessKind::Codex, "native-2".to_owned()),
        ]),
        "an upsert that leaves the identity alone logs nothing new"
    );

    // The real resume writer sets the harness in one statement and the
    // identity in another, so a cross-harness in-place Move has to be logged
    // from the first of them: a trigger that watched only the identity would
    // see the destination harness already in place and log the source
    // conversation under it, leaving the source conversation with no owner.
    record.harness_kind = HarnessKind::Codex;
    record.native_session_id = None;
    save_resumed_session_to(&database, &record, None).unwrap();
    assert_eq!(
        logged_pairs(),
        BTreeSet::from([
            (HarnessKind::Codex, "native-1".to_owned()),
            (HarnessKind::Codex, "native-2".to_owned()),
            (HarnessKind::Claude, "native-3".to_owned()),
            (HarnessKind::Codex, "native-3".to_owned()),
        ]),
        "the source pair is logged under the source harness; the pair the second \
         statement adds names an identity no other harness owns"
    );

    // A conversation released a second time moves to the newest sequence, so
    // the session that most recently held it stays its owner. The row holds no
    // identity after the resume above, so adopting one logs nothing; releasing
    // it again bumps the entry that is already there.
    let before = released_seq(HarnessKind::Codex, "native-2");
    record.native_session_id = Some("native-2".into());
    save_session_to(&database, &record).unwrap();
    record.native_session_id = Some("native-4".into());
    save_session_to(&database, &record).unwrap();
    assert!(
        released_seq(HarnessKind::Codex, "native-2") > before,
        "releasing a conversation again raises its sequence"
    );
    assert_eq!(
        raw.query_row("PRAGMA user_version", [], |row| row.get::<_, i64>(0))
            .unwrap(),
        SCHEMA_VERSION + 1
    );
    assert_eq!(
        raw.query_row("SELECT max(version) FROM schema_migrations", [], |row| row
            .get::<_, i64>(
            0
        ))
        .unwrap(),
        SCHEMA_VERSION + 1
    );
}

#[test]
fn writer_refuses_rollback_after_observing_a_compatible_migration() {
    for reopen in [false, true] {
        let directory = tempfile::tempdir().unwrap();
        let database = directory.path().join("mj.sqlite3");
        let mut owner = start_database_writer_at(&database, false).unwrap();
        schema::advance_test_schema(&database, SCHEMA_VERSION + 1, SCHEMA_VERSION);
        if reopen {
            owner.shutdown().unwrap();
            owner = start_database_writer_at(&database, false).unwrap();
        }
        owner
            .writer
            .execute("observe compatible revision", |connection| {
                connection.execute(
                    "INSERT INTO mount_history(host, source, ordinal) VALUES ('test', ?1, 0)",
                    [super::values::path_to_blob(Path::new("/first"))],
                )?;
                Ok(())
            })
            .unwrap();
        let raw = Connection::open(&database).unwrap();
        raw.execute(
            "DELETE FROM schema_migrations WHERE version > ?1",
            [SCHEMA_VERSION],
        )
        .unwrap();
        raw.pragma_update(None, "user_version", SCHEMA_VERSION)
            .unwrap();
        let error = owner
            .writer
            .execute("write after rollback", |connection| {
                connection.execute("DELETE FROM mount_history", [])?;
                Ok(())
            })
            .unwrap_err();
        assert_eq!(
            error.downcast_ref::<StoreSchemaMismatch>().unwrap().reason,
            StoreSchemaMismatchReason::Rollback {
                previous: SCHEMA_VERSION + 1
            }
        );
        assert_eq!(
            raw.query_row("SELECT count(*) FROM mount_history", [], |row| row
                .get::<_, i64>(0))
                .unwrap(),
            1
        );
        owner.shutdown().unwrap();
    }
}

#[test]
fn writer_refuses_missing_compatibility_metadata_instead_of_running_the_job() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("mj.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let owner = start_database_writer_at(&database, false).unwrap();
    let raw = Connection::open(&database).unwrap();
    raw.execute_batch("DROP TABLE schema_compatibility")
        .unwrap();
    let error = owner
        .writer
        .execute("delete sessions", |connection| {
            connection.execute("DELETE FROM sessions", [])?;
            Ok(())
        })
        .unwrap_err();
    assert_eq!(
        error.downcast_ref::<StoreSchemaMismatch>().unwrap().reason,
        StoreSchemaMismatchReason::InvalidCompatibilityMetadata
    );
    assert_eq!(
        raw.query_row("SELECT count(*) FROM sessions", [], |row| row
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
    owner.shutdown().unwrap();
}

#[test]
fn database_writer_orders_jobs_and_survives_an_operation_error() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let owner = start_database_writer_at(&database, false).unwrap();
    let writer = owner.writer.clone();

    writer
        .execute("create_test_log", |connection| {
            connection.execute_batch(
                "CREATE TABLE writer_test_log (
                    sequence INTEGER PRIMARY KEY,
                    value TEXT NOT NULL
                 ) STRICT;",
            )?;
            Ok(())
        })
        .unwrap();
    for (sequence, value) in [(1_i64, "first"), (2, "second"), (3, "third")] {
        writer
            .execute("append_test_log", move |connection| {
                connection.execute(
                    "INSERT INTO writer_test_log(sequence, value) VALUES (?1, ?2)",
                    params![sequence, value],
                )?;
                Ok(())
            })
            .unwrap();
    }
    let failure = writer
        .execute::<(), _>("expected_failure", |connection| {
            connection.execute("INSERT INTO missing_table VALUES (1)", [])?;
            Ok(())
        })
        .unwrap_err();
    assert!(failure.to_string().contains("missing_table"));
    let values = writer
        .execute("read_test_log", |connection| {
            let mut statement =
                connection.prepare("SELECT value FROM writer_test_log ORDER BY sequence")?;
            let rows = statement.query_map([], |row| row.get::<_, String>(0))?;
            Ok(rows.collect::<rusqlite::Result<Vec<_>>>()?)
        })
        .unwrap();
    assert_eq!(values, ["first", "second", "third"]);
    owner.shutdown().unwrap();
}

#[test]
fn database_writer_applies_bounded_backpressure_and_drains_accepted_jobs() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let owner = start_database_writer_at(&database, false).unwrap();
    let writer = owner.writer.clone();
    let (started_tx, started_rx) = sync_channel(1);
    let (release_tx, release_rx) = sync_channel(1);
    writer
        .sender
        .send(DatabaseWriterMessage::Run {
            label: "block_test_writer",
            job: Box::new(move |_| {
                started_tx.send(()).unwrap();
                release_rx.recv().unwrap();
            }),
        })
        .unwrap();
    started_rx.recv().unwrap();

    let completed = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    for _ in 0..DATABASE_WRITE_QUEUE_CAPACITY {
        let completed = completed.clone();
        writer
            .sender
            .try_send(DatabaseWriterMessage::Run {
                label: "queued_test_write",
                job: Box::new(move |_| {
                    completed.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                }),
            })
            .unwrap();
    }
    assert!(matches!(
        writer.sender.try_send(DatabaseWriterMessage::Run {
            label: "queue_overflow_probe",
            job: Box::new(|_| {}),
        }),
        Err(std::sync::mpsc::TrySendError::Full(_))
    ));

    release_tx.send(()).unwrap();
    owner.shutdown().unwrap();
    assert_eq!(
        completed.load(std::sync::atomic::Ordering::Relaxed),
        DATABASE_WRITE_QUEUE_CAPACITY
    );
}

#[test]
fn database_writer_reports_a_fatal_job_panic_without_hanging_shutdown() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let owner = start_database_writer_at(&database, false).unwrap();
    let writer = owner.writer.clone();

    let operation = writer
        .execute::<(), _>("panic_probe", |_| panic!("intentional writer panic"))
        .unwrap_err();
    assert!(operation.to_string().contains("writer stopped"));
    let shutdown = owner.shutdown().unwrap_err();
    assert!(shutdown.to_string().contains("intentional writer panic"));
}

/// Prompt history keeps only sessions that exist, so a test that records
/// prompts saves its sessions first.
fn live_sessions(database: &Path, sessions: &[(&str, &str)]) {
    for (id, bundle) in sessions {
        save_session_to(database, &session(id, bundle)).unwrap();
    }
}

/// A platform-absolute archive path outside every test data directory.
fn fixture_archive(name: &str) -> PathBuf {
    std::env::temp_dir()
        .join("fixture")
        .join("sessions")
        .join(format!("{name}.hel.zip"))
}

pub(super) fn session(id: &str, bundle: &str) -> SessionRecord {
    super::test_session(id, bundle)
}

#[test]
fn normalized_state_round_trip_preserves_children_and_order() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut state = State::default();
    let mut record = session("session-1", "project-1");
    record.project_directory = Some(PathBuf::from("/srv/project-1/.mj/worktrees/session-1"));
    record.managed_worktree = Some(Box::new(ManagedWorktree {
        kind: Default::default(),
        source_project_directory: PathBuf::from("/srv/project-1"),
        source_repository: PathBuf::from("/srv/project-1"),
        worktree_root: PathBuf::from("/srv/project-1/.mj/worktrees/session-1"),
        branch: "mj/session-1".into(),
        target: ManagedWorktreeTarget::Ssh {
            destination: "builder".into(),
            ssh_args: vec!["-o".into(), "BatchMode=yes".into()],
        },
        base_commit: None,
    }));
    record.resource_allocation = None;
    record.launch_base = Some("origin/main".into());
    record.checkout = Some(Box::new(mj_core::remote_git::ExactCheckout {
        repository_id: "project".into(),
        commit: "a".repeat(40),
        branch: Some("town/run-123".into()),
        no_later_history: false,
    }));
    record.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: PathBuf::from("/var/lib/hel/workers/session-1"),
    }));
    state
        .environment_owners
        .insert(record.id.clone(), record.id.clone());
    state.sessions.insert(record.id.clone(), record);
    state.mount_history.insert(
        "local".into(),
        vec![PathBuf::from("/recent"), PathBuf::from("/older")],
    );
    state.container_sizes.insert(
        "local".into(),
        HostContainerSize {
            cpus: 12,
            memory_bytes: 48 * 1024 * 1024 * 1024,
        },
    );

    save_state_to(&database, &state).unwrap();

    assert_eq!(load_state_from(&database).unwrap(), state);
    let connection = open(&database).unwrap();
    assert_eq!(
        connection
            .query_row("PRAGMA user_version", [], |row| row.get::<_, i64>(0))
            .unwrap(),
        SCHEMA_VERSION
    );
    assert_eq!(
        connection
            .query_row("PRAGMA foreign_key_check", [], |_| Ok(()))
            .optional()
            .unwrap(),
        None
    );
}

#[test]
fn removing_runtime_identity_upgrades_existing_sessions_and_preserves_receipt_history() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("runtime-removal.sqlite3");
    let mut record = session("old-session", "project-1");
    save_session_to(&path, &record).unwrap();
    let receipt = serde_json::json!({
        "type": "runtime_resolved",
        "data": { "receipt": {
            "id": "mj-runtime-v1:saved",
            "harness": "codex",
            "platform": "linux-x86_64",
            "provenance": "managed_installation",
            "components": [{"name": "acp_bridge", "version": "old", "sha256": null}],
            "unavailable_reason": null,
            "event_ordinal": 7,
            "observed_at_ms": 123
        }}
    });
    let connection = rusqlite::Connection::open(&path).unwrap();
    schema::restore_github_v84_schema(&connection);
    schema::restore_pre101_subagent_preference(&connection);
    schema::restore_review_state_schema(&connection, 65);
    schema::restore_github_v166_schema(&connection);
    schema::restore_pre153_transcript_layout(&connection);
    schema::restore_pre185_materialized_sessions(&connection);
    connection
        .execute_batch(
            "ALTER TABLE sessions ADD COLUMN expected_runtime_identity TEXT;
        UPDATE sessions SET expected_runtime_identity = 'mj-runtime-v1:saved';
        ALTER TABLE sessions DROP COLUMN project_json;
        DROP TRIGGER project_discovery_insert;
        DROP TRIGGER project_discovery_update;
        DROP TABLE project_discovery_failures;
        DROP TABLE project_discovery_changes;
        DROP TABLE project_discovery_progress;
        DROP TABLE project_session_aliases;
        DROP TABLE project_aliases;
        DROP TABLE project_catalog;
        DROP TABLE project_locations;
        DROP TABLE project_seed_homes;
        DROP TABLE project_seed_failures;
        DELETE FROM schema_migrations WHERE version >= 66;
        UPDATE schema_compatibility SET minimum_compatible_version = 65;
        DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 65;",
        )
        .unwrap();
    connection
        .execute(
            "INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES (?1, 123, ?2)",
            params![record.id, receipt.to_string()],
        )
        .unwrap();
    drop(connection);
    forget_verified_schema(&path);

    // The upgrade records `local` on a local placement.
    record.machine_id = Some(mj_core::config::MachineId::local());
    assert_eq!(
        load_state_from(&path).unwrap().sessions["old-session"],
        record
    );
    let connection = open(&path).unwrap();
    assert!(
        !legacy_schema::table_has_column(&connection, "sessions", "expected_runtime_identity")
            .unwrap()
    );
    assert_eq!(
        connection
            .query_row(
                "SELECT minimum_compatible_version FROM schema_compatibility",
                [],
                |row| row.get::<_, i64>(0)
            )
            .unwrap(),
        schema::MINIMUM_COMPATIBLE_VERSION
    );
    let events = events::load_api_events_from(&path, &ApiEventFilter::default(), Some(0), 100)
        .unwrap()
        .events;
    assert_eq!(events.len(), 1);
    assert_eq!(serde_json::to_value(&events[0].event).unwrap(), receipt);
    // Saving/resuming the old session no longer requires the removed column.
    save_session_to(&path, &record).unwrap();
    assert_eq!(
        load_state_from(&path).unwrap().sessions["old-session"],
        record
    );
}

#[test]
fn exact_checkout_migration_preserves_history_and_lifecycle_updates_preserve_selection() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("exact-checkout.sqlite3");
    let mut record = session("old-session", "project-1");
    save_session_to(&path, &record).unwrap();
    let connection = rusqlite::Connection::open(&path).unwrap();
    schema::restore_github_v84_schema(&connection);
    schema::restore_pre101_subagent_preference(&connection);
    schema::restore_review_state_schema(&connection, 53);
    schema::restore_github_v166_schema(&connection);
    schema::restore_pre153_transcript_layout(&connection);
    schema::restore_pre185_materialized_sessions(&connection);
    connection
        .execute_batch(
        "ALTER TABLE sessions DROP COLUMN checkout_json;
        ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic;
        DELETE FROM schema_migrations WHERE version >= 54;
        UPDATE schema_compatibility SET minimum_compatible_version = 53;
        DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting;
        DROP TABLE IF EXISTS session_turn_selections;
        DROP TABLE IF EXISTS github_seen_items;
        DROP TABLE IF EXISTS github_watch_cursors;
        DROP TABLE IF EXISTS github_watch_classifications;
        DROP TABLE IF EXISTS github_watch_items;
        DROP TABLE IF EXISTS mailbox_outbox;
        PRAGMA writable_schema=ON;
        UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions';
        PRAGMA writable_schema=RESET;
        PRAGMA user_version = 53;",
        )
        .unwrap();
    drop(connection);
    forget_verified_schema(&path);
    let connection = open(&path).unwrap();
    assert_eq!(
        connection
            .query_row("PRAGMA user_version", [], |row| row.get::<_, i64>(0))
            .unwrap(),
        SCHEMA_VERSION
    );
    for table in [
        "github_watch_cursors",
        "github_watch_subscriptions",
        "github_watch_items",
        "mailbox_outbox",
    ] {
        assert!(
            connection
                .query_row(
                    "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?1)",
                    [table],
                    |row| row.get::<_, bool>(0)
                )
                .unwrap(),
            "migration 75 creates {table}"
        );
    }
    let watch_columns = connection
        .prepare("PRAGMA table_info(github_watch_items)")
        .unwrap()
        .query_map([], |row| row.get::<_, String>(1))
        .unwrap()
        .collect::<rusqlite::Result<Vec<_>>>()
        .unwrap();
    assert!(watch_columns.contains(&"timeline_at".to_owned()));
    assert!(watch_columns.contains(&"processed_at".to_owned()));
    assert_eq!(
        connection
            .query_row(
                "SELECT minimum_compatible_version FROM schema_compatibility",
                [],
                |row| row.get::<_, i64>(0)
            )
            .unwrap(),
        schema::MINIMUM_COMPATIBLE_VERSION
    );
    // The upgrade records `local` on a local placement.
    record.machine_id = Some(mj_core::config::MachineId::local());
    assert_eq!(
        load_state_from(&path).unwrap().sessions["old-session"],
        record
    );
    record.checkout = Some(Box::new(mj_core::remote_git::ExactCheckout {
        repository_id: "project".into(),
        commit: "a".repeat(40),
        branch: Some("town/run-123".into()),
        no_later_history: false,
    }));
    save_session_to(&path, &record).unwrap();
    let mut connection = open(&path).unwrap();
    let tx = connection.transaction().unwrap();
    let mut stale = record.clone();
    stale.checkout = None;
    stale.state = SessionState::Error;
    update_lifecycle_fields(&tx, &stale).unwrap();
    tx.commit().unwrap();
    let loaded = load_state_from(&path).unwrap();
    assert_eq!(loaded.sessions["old-session"].checkout, record.checkout);
    assert_eq!(loaded.sessions["old-session"].state, SessionState::Error);
}

#[test]
fn clone_publication_evidence_round_trips_and_migration_preserves_old_rows() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("publication.sqlite3");
    let mut old = session("old-session", "project-1");
    old.launch_branch = Some("main".into());
    save_session_to(&database, &old).unwrap();

    let connection = rusqlite::Connection::open(&database).unwrap();
    schema::restore_github_v84_schema(&connection);
    schema::restore_pre101_subagent_preference(&connection);
    schema::restore_review_state_schema(&connection, 46);
    schema::restore_github_v166_schema(&connection);
    schema::restore_pre153_transcript_layout(&connection);
    schema::restore_pre185_materialized_sessions(&connection);
    connection
        .execute_batch(
            "ALTER TABLE sessions DROP COLUMN publication_json;
         ALTER TABLE sessions DROP COLUMN launch_branch;
         DELETE FROM schema_migrations WHERE version >= 47;
         UPDATE schema_compatibility SET minimum_compatible_version = 46;
         DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 46;",
        )
        .unwrap();
    drop(connection);
    schema::forget_verified_schema(&database);
    drop(schema::open_writer(&database).unwrap());
    assert_eq!(
        load_state_from(&database).unwrap().sessions["old-session"].title,
        old.title
    );

    let mut clone = session("clone-session", "project-1");
    let root = PathBuf::from("/srv/project/.mj/clones/clone-session");
    clone.project_directory = Some(root.clone());
    clone.target = None;
    clone.managed_worktree = Some(Box::new(ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: PathBuf::from("/srv/project"),
        source_repository: PathBuf::from("/srv/project"),
        worktree_root: root,
        branch: "main".into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some("1".repeat(40)),
    }));
    clone.publication = Some(Box::new(PublicationAssessment {
        checkpoint_sha256: "a".repeat(64),
        state: PublicationState::Published,
        dirty: false,
        stashed: false,
        saved_commits: vec!["1".repeat(40)],
        destinations: vec!["https://example.test/repository.git".into()],
        checked_at: "2026-08-12T01:00:00Z".into(),
        reason: None,
    }));
    save_session_to(&database, &clone).unwrap();
    let loaded = load_state_from(&database).unwrap();
    assert_eq!(
        loaded.sessions["clone-session"].publication,
        clone.publication
    );
    assert_eq!(
        loaded.sessions["clone-session"].publication_state(),
        Some(PublicationState::Published)
    );
}

#[test]
fn local_docker_locator_round_trips_through_the_normalized_target_table() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.target_template_id = "docker".into();
    record.target = Some(Box::new(TargetLocator::LocalDocker {
        borrowed_from: None,
        container_id: "hel-session-1".into(),
    }));

    save_session_to(&database, &record).unwrap();

    let loaded = load_state_from(&database).unwrap();
    assert_eq!(loaded.sessions["session-1"], record);
    let connection = open(&database).unwrap();
    assert_eq!(
        connection
            .query_row(
                "SELECT kind FROM session_targets WHERE session_id = 'session-1'",
                [],
                |row| row.get::<_, String>(0),
            )
            .unwrap(),
        "local-docker"
    );

    // A sandbox keeps its host and resource in the same normalized columns,
    // and its borrowing child keeps its owner.
    for (id, borrowed_from) in [
        ("sandbox", None),
        ("sandbox-child", Some("sandbox".to_owned())),
    ] {
        let mut record = session(id, "project-1");
        record.target_template_id = "nitro".into();
        record.target = Some(Box::new(TargetLocator::SshNitro {
            borrowed_from,
            host: "ec2.example.test".into(),
            container_id: "mj-sandbox".into(),
        }));
        save_session_to(&database, &record).unwrap();
        assert_eq!(load_state_from(&database).unwrap().sessions[id], record);
    }
    assert_eq!(
        connection
            .query_row(
                "SELECT kind FROM session_targets WHERE session_id = 'sandbox'",
                [],
                |row| row.get::<_, String>(0),
            )
            .unwrap(),
        "ssh-nitro"
    );
}

#[test]
fn a_borrowed_container_target_round_trips_and_a_null_column_means_owned() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.target_template_id = "podman".into();
    record.target = Some(Box::new(TargetLocator::LocalPodman {
        borrowed_from: Some("parent-session".into()),
        container_id: "hel-parent-session".into(),
        workspace_storage: Default::default(),
    }));

    save_session_to(&database, &record).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"],
        record
    );

    // A row an older build wrote, or rewrote without the column, is an
    // ordinary session-owned target.
    let connection = open(&database).unwrap();
    connection
        .execute(
            "UPDATE session_targets SET borrowed_from = NULL WHERE session_id = 'session-1'",
            [],
        )
        .unwrap();
    drop(connection);
    let Some(TargetLocator::LocalPodman { borrowed_from, .. }) =
        load_state_from(&database).unwrap().sessions["session-1"]
            .target
            .clone()
            .map(|v| *v)
    else {
        panic!("Podman locator changed kind")
    };
    assert_eq!(borrowed_from, None);
}

#[test]
fn podman_workspace_locator_round_trips_and_legacy_null_defaults_to_container_layer() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.target = Some(Box::new(TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "hel-session-1".into(),
        workspace_storage: mj_core::state::PodmanWorkspaceLocator::Volume {
            name: "hel-session-1-workspace".into(),
        },
    }));

    save_session_to(&database, &record).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"],
        record
    );

    let connection = open(&database).unwrap();
    connection
        .execute(
            "UPDATE session_targets SET workspace_storage = NULL WHERE session_id = 'session-1'",
            [],
        )
        .unwrap();
    drop(connection);
    let loaded = load_state_from(&database).unwrap();
    let Some(TargetLocator::LocalPodman {
        workspace_storage, ..
    }) = loaded.sessions["session-1"].target.as_deref()
    else {
        panic!("Podman locator changed kind")
    };
    assert_eq!(
        workspace_storage,
        &mj_core::state::PodmanWorkspaceLocator::ContainerLayer
    );
}

#[test]
fn session_and_host_container_size_commit_together_and_latest_wins() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let record = session("session-1", "project-1");
    save_session_with_container_size_to(
        &database,
        &record,
        Some((
            "builder",
            HostContainerSize {
                cpus: 8,
                memory_bytes: 32,
            },
        )),
    )
    .unwrap();
    save_session_with_container_size_to(
        &database,
        &record,
        Some((
            "builder",
            HostContainerSize {
                cpus: 16,
                memory_bytes: 64,
            },
        )),
    )
    .unwrap();

    let loaded = load_state_from(&database).unwrap();
    assert_eq!(
        loaded.container_sizes["builder"],
        HostContainerSize {
            cpus: 16,
            memory_bytes: 64,
        }
    );
    let connection = open(&database).unwrap();
    assert_eq!(
        connection
            .query_row("SELECT count(*) FROM host_container_sizes", [], |row| row
                .get::<_, i64>(
                0
            ))
            .unwrap(),
        1
    );
}

#[test]
fn loading_state_does_not_restore_a_hidden_context_session_name() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut state = State::default();
    let mut record = session("session-1", "project-1");
    record.acp_session_title = Some("<mj-project-memory>private and truncated".into());
    state.sessions.insert(record.id.clone(), record);
    save_state_to(&database, &state).unwrap();

    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].acp_session_title,
        None
    );
}

#[test]
fn container_settings_write_overrides_mounts_and_remembered_sources() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let record = session("session-1", "project-1");
    save_session_to(&database, &record).unwrap();

    set_session_container_settings_to(
        &database,
        "session-1",
        Some(&SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 12 << 30,
        }),
        &[AdditionalMount {
            source: PathBuf::from("/host/models"),
            destination: PathBuf::from("/mnt/models"),
            access: crate::targets::MountAccess::Ro,
        }],
        "2026-08-13T00:00:00Z",
    )
    .unwrap();
    replace_mount_history_in(&database, "local", &[PathBuf::from("/host/models")]).unwrap();

    let loaded = load_state_from(&database).unwrap();
    let session = &loaded.sessions["session-1"];
    assert_eq!(
        session.resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 12 << 30
        })
    );
    assert_eq!(
        session.additional_mounts,
        vec![AdditionalMount {
            source: PathBuf::from("/host/models"),
            destination: PathBuf::from("/mnt/models"),
            access: crate::targets::MountAccess::Ro,
        }]
    );
    assert_eq!(session.updated_at, "2026-08-13T00:00:00Z");
    assert_eq!(
        loaded.mount_history["local"],
        vec![PathBuf::from("/host/models")]
    );
}

#[test]
fn mount_read_only_round_trips_through_both_writers() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.additional_mounts = vec![
        AdditionalMount {
            source: PathBuf::from("/host/cache"),
            destination: PathBuf::from("/mnt/cache"),
            access: crate::targets::MountAccess::Cow,
        },
        AdditionalMount {
            source: PathBuf::from("/net/share"),
            destination: PathBuf::from("/mnt/share"),
            access: crate::targets::MountAccess::Ro,
        },
        AdditionalMount {
            source: PathBuf::from("/host/build-cache"),
            destination: PathBuf::from("/mnt/build-cache"),
            access: crate::targets::MountAccess::Rw,
        },
    ];

    save_session_to(&database, &record).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].additional_mounts,
        record.additional_mounts
    );
}

#[test]
fn read_write_mounts_survive_an_older_writer_rewriting_session_mounts() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.additional_mounts = vec![
        AdditionalMount {
            source: PathBuf::from("/host/build-cache"),
            destination: PathBuf::from("/mnt/build-cache"),
            access: crate::targets::MountAccess::Rw,
        },
        AdditionalMount {
            source: PathBuf::from("/host/scratch"),
            destination: PathBuf::from("/mnt/scratch"),
            access: crate::targets::MountAccess::Rw,
        },
    ];
    save_session_to(&database, &record).unwrap();

    // An older build rewrites `session_mounts` from its own view, where a
    // read-write mount is merely not read-only, and knows nothing of the
    // access table. Here it keeps the first mount and makes the second one
    // read-only.
    let connection = open(&database).unwrap();
    connection
        .execute(
            "DELETE FROM session_mounts WHERE session_id = 'session-1'",
            [],
        )
        .unwrap();
    for (ordinal, mount, read_only) in [
        (0, &record.additional_mounts[0], 0),
        (1, &record.additional_mounts[1], 1),
    ] {
        connection
            .execute(
                "INSERT INTO session_mounts(session_id, ordinal, source, destination, read_only)
                 VALUES ('session-1', ?1, ?2, ?3, ?4)",
                rusqlite::params![
                    ordinal,
                    super::values::path_to_blob(&mount.source),
                    super::values::path_to_blob(&mount.destination),
                    read_only
                ],
            )
            .unwrap();
    }
    drop(connection);

    let loaded = &load_state_from(&database).unwrap().sessions["session-1"].additional_mounts;
    assert_eq!(loaded[0].access, crate::targets::MountAccess::Rw);
    assert_eq!(loaded[1].access, crate::targets::MountAccess::Ro);
}

// Hard-won: b91beebe: a stale lifecycle write erased newer mounts and container settings
#[test]
fn lifecycle_save_preserves_container_settings_and_mounts() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut stale = session("session-1", "project-1");
    stale.additional_mounts.clear();
    save_session_to(&database, &stale).unwrap();

    // A read-only mount proves the flag survives a stale lifecycle save too.
    let attached = AdditionalMount {
        source: PathBuf::from("/host/models"),
        destination: PathBuf::from("/mnt/models"),
        access: crate::targets::MountAccess::Ro,
    };
    set_session_container_settings_to(
        &database,
        "session-1",
        Some(&SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 12 << 30,
        }),
        std::slice::from_ref(&attached),
        "2026-08-15T00:00:00Z",
    )
    .unwrap();

    // The lifecycle writer still holds the record as it was before the
    // container settings were edited.
    stale.state = SessionState::Destroying;
    stale.updated_at = "2026-08-15T00:01:00Z".into();
    save_lifecycle_session_to(&database, &stale).unwrap();

    let loaded = load_state_from(&database).unwrap();
    let session = &loaded.sessions["session-1"];
    assert_eq!(session.state, SessionState::Destroying);
    assert_eq!(session.additional_mounts, vec![attached]);
    assert_eq!(
        session.resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 12 << 30
        })
    );
}

#[test]
fn a_session_keeps_its_review_choice_through_lifecycle_writes() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.review = Some(Box::new(mj_core::config::SessionReview::Push {
        reviewers: Some(vec![mj_core::config::SubagentChoice {
            model: "gpt-6-astra".into(),
            effort: Some("high".into()),
        }]),
    }));
    save_session_to(&database, &record).unwrap();
    record.state = SessionState::Running;
    save_lifecycle_session_to(&database, &record).unwrap();

    let loaded = load_state_from(&database).unwrap();
    assert_eq!(
        loaded.sessions["session-1"].review,
        Some(Box::new(mj_core::config::SessionReview::Push {
            reviewers: Some(vec![mj_core::config::SubagentChoice {
                model: "gpt-6-astra".into(),
                effort: Some("high".into())
            }]),
        })),
        "writes omit the legacy tier while preserving the review choice"
    );
}

/// Per-turn review was removed. A session stored with the `turn` mode (or the
/// older `on`) by an earlier build loads as before-push review with the same
/// reviewers, and the next write stores `push`.
#[test]
fn a_session_stored_with_turn_review_loads_as_push_and_is_rewritten_as_push() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let reviewers = r#"[{"model":"gpt-6-astra","effort":"high"}]"#;
    let stored = [
        format!(r#"{{"mode":"turn","reviewers":{reviewers}}}"#),
        format!(r#"{{"mode":"on","reviewers":{reviewers}}}"#),
    ];
    let expected = mj_core::config::SessionReview::Push {
        reviewers: Some(vec![mj_core::config::SubagentChoice {
            model: "gpt-6-astra".into(),
            effort: Some("high".into()),
        }]),
    };
    for json in stored {
        let mut record = session("session-1", "project-1");
        record.review = Some(Box::new(expected.clone()));
        save_session_to(&database, &record).unwrap();
        Connection::open(&database)
            .unwrap()
            .execute(
                "UPDATE sessions SET review_json = ?1 WHERE session_id = 'session-1'",
                [&json],
            )
            .unwrap();
        let loaded = load_state_from(&database).unwrap();
        assert_eq!(
            loaded.sessions["session-1"].review.as_deref(),
            Some(&expected)
        );
        save_session_to(&database, &loaded.sessions["session-1"]).unwrap();
        let rewritten: String = Connection::open(&database)
            .unwrap()
            .query_row(
                "SELECT review_json FROM sessions WHERE session_id = 'session-1'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert!(rewritten.contains(r#""mode":"push""#), "{rewritten}");
    }
}

// Hard-won: 06cfc1cfe: reviewer-only flags replaced before-push review with end-of-turn.
#[test]
fn inherited_session_review_survives_lifecycle_writes_and_keeps_trigger_inheritance() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.review = Some(Box::new(mj_core::config::SessionReview::Inherit {
        reviewers: Some(vec![
            mj_core::config::SubagentChoice {
                model: "gpt-6-astra".into(),
                effort: Some("high".into())
            };
            3
        ]),
    }));
    save_session_to(&database, &record).unwrap();
    record.state = SessionState::Running;
    save_lifecycle_session_to(&database, &record).unwrap();

    let loaded = load_state_from(&database).unwrap();
    let review = loaded.sessions["session-1"].review.as_deref().unwrap();
    assert_eq!(
        review,
        &mj_core::config::SessionReview::Inherit {
            reviewers: Some(vec![
                mj_core::config::SubagentChoice {
                    model: "gpt-6-astra".into(),
                    effort: Some("high".into())
                };
                3
            ]),
        }
    );
    // The session reviewer choice enables review with either global list.
    for (global_reviewers, trigger) in [
        (Vec::new(), mj_core::config::ReviewTrigger::Push),
        (
            vec![mj_core::config::SubagentChoice {
                model: "gpt-6-sol".into(),
                effort: None,
            }],
            mj_core::config::ReviewTrigger::Push,
        ),
    ] {
        let global = mj_core::config::ReviewConfig {
            reviewers: global_reviewers,
            ..mj_core::config::ReviewConfig::default()
        };
        let effective = global.for_session(Some(review));
        assert_eq!(effective.trigger(), trigger);
        assert_eq!(effective.reviewers.len(), 3);
    }
}

#[test]
fn a_session_keeps_its_project_memory_and_mailbox_opt_outs_through_lifecycle_writes() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.no_project_memory = true;
    record.no_github_events = true;
    save_session_to(&database, &record).unwrap();
    record.state = SessionState::Running;
    save_lifecycle_session_to(&database, &record).unwrap();

    let loaded = load_state_from(&database).unwrap();
    assert!(loaded.sessions["session-1"].no_project_memory);
    assert!(loaded.sessions["session-1"].no_github_events);
    let ordinary = session("session-2", "project-1");
    save_session_to(&database, &ordinary).unwrap();
    let loaded = load_state_from(&database).unwrap();
    assert!(!loaded.sessions["session-2"].no_project_memory);
    assert!(!loaded.sessions["session-2"].no_github_events);
}

// Hard-won: d92ab7ce: the lifecycle UPDATE omitted build_cache_json and live sessions reloaded without their mounted cache
#[test]
fn provisioning_persists_the_build_cache_it_resolved() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    save_session_to(&database, &record).unwrap();

    // Provisioning resolves the cache once the container's mounts are fixed
    // and then saves through the lifecycle path, which is the only write a
    // newly provisioned session gets.
    record.state = SessionState::Running;
    record.build_cache = Some(mj_core::state::SessionBuildCache {
        host: "ssh:morannon".into(),
        directory: PathBuf::from("/mnt/nvme/mbx"),
        max_size: Some("1000GB".into()),
        target_root: None,
    });
    save_lifecycle_session_to(&database, &record).unwrap();

    let loaded = load_state_from(&database).unwrap();
    assert_eq!(
        loaded.sessions["session-1"].build_cache, record.build_cache,
        "a resumed session must find the cache its container is already mounting"
    );
}

// Hard-won: #1444: repeated missing-target reports rewrote a recoverable error and announced it again.
#[test]
fn missing_target_keeps_a_checkpointed_session_recoverable_and_loses_one_without_checkpoint() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut live = session("session-1", "project-1");
    live.state = SessionState::Running;
    save_session_to(&database, &live).unwrap();

    assert_eq!(
        mark_session_target_missing_to(
            &database,
            "session-1",
            "managed container is missing",
            "2026-08-25T16:00:00Z",
        )
        .unwrap(),
        Some(SessionState::Error)
    );
    let loaded = load_state_from(&database).unwrap();
    let recoverable = &loaded.sessions["session-1"];
    assert_eq!(recoverable.state, SessionState::Error);
    assert_eq!(
        recoverable.last_error.as_deref(),
        Some("managed container is missing")
    );

    assert_eq!(
        mark_session_target_missing_to(
            &database,
            "session-1",
            "late duplicate",
            "2026-08-25T16:01:00Z",
        )
        .unwrap(),
        None
    );

    let mut unrecoverable = session("session-2", "project-1");
    unrecoverable.state = SessionState::Running;
    unrecoverable.checkpoint = None;
    save_session_to(&database, &unrecoverable).unwrap();
    assert_eq!(
        mark_session_target_missing_to(
            &database,
            "session-2",
            "managed container is missing",
            "2026-08-25T16:02:00Z",
        )
        .unwrap(),
        Some(SessionState::Lost)
    );

    let loaded = load_state_from(&database).unwrap();
    assert_eq!(
        loaded.sessions["session-1"].last_error.as_deref(),
        Some("managed container is missing")
    );
    assert_eq!(
        loaded.sessions["session-1"].updated_at,
        "2026-08-25T16:00:00Z"
    );
    assert_eq!(loaded.sessions["session-2"].state, SessionState::Lost);

    assert_eq!(
        mark_session_target_missing_to(
            &database,
            "session-2",
            "late duplicate",
            "2026-08-25T16:03:00Z",
        )
        .unwrap(),
        None
    );
}

#[test]
fn a_late_missing_workspace_report_cannot_invalidate_a_newer_session() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut live = session("session-1", "project-1");
    live.state = SessionState::Running;
    live.updated_at = "2026-09-08T00:00:00Z".into();
    save_session_to(&database, &live).unwrap();
    let observed = live.updated_at.clone();
    live.updated_at = "2026-09-08T00:01:00Z".into();
    save_session_to(&database, &live).unwrap();

    assert_eq!(
        mark_session_target_missing_if_current_to(
            &database,
            &live.id,
            "old working directory is missing",
            "2026-09-08T00:02:00Z",
            Some(&observed),
        )
        .unwrap(),
        None
    );
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&live.id].state,
        SessionState::Running
    );
    // A resume may enter Provisioning within the same timestamp second as
    // the old Running observation. State must guard that transition too.
    live.state = SessionState::Provisioning;
    save_session_to(&database, &live).unwrap();
    assert_eq!(
        mark_session_target_missing_if_current_to(
            &database,
            &live.id,
            "old working directory is missing",
            "2026-09-08T00:02:00Z",
            Some(&live.updated_at),
        )
        .unwrap(),
        None
    );
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&live.id].state,
        SessionState::Provisioning
    );
    live.state = SessionState::Running;
    save_session_to(&database, &live).unwrap();
    assert_eq!(
        mark_session_target_missing_if_current_to(
            &database,
            &live.id,
            "current working directory is missing",
            "2026-09-08T00:02:00Z",
            Some(&live.updated_at),
        )
        .unwrap(),
        Some(SessionState::Error)
    );
    let loaded = load_state_from(&database).unwrap();
    assert_eq!(loaded.sessions[&live.id].checkpoint, live.checkpoint);
    assert_eq!(
        loaded.sessions[&live.id].last_error.as_deref(),
        Some("current working directory is missing")
    );
    assert_eq!(
        mark_session_target_missing_if_current_with_error_to(
            &database,
            &live.id,
            "confirmed missing",
            "2026-09-08T00:03:00Z",
            Some(&live.updated_at),
            true,
        )
        .unwrap(),
        None,
        "a stale retry cannot overwrite the Error revision"
    );
    assert_eq!(
        mark_session_target_missing_if_current_with_error_to(
            &database,
            &live.id,
            "confirmed missing",
            "2026-09-08T00:03:00Z",
            Some("2026-09-08T00:02:00Z"),
            true,
        )
        .unwrap(),
        Some(SessionState::Error)
    );
}

// Hard-won: b91beebe: a stale checkpoint write erased newer mounts and container settings
#[test]
fn checkpointed_save_preserves_container_settings_and_mounts() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut stale = session("session-1", "project-1");
    stale.additional_mounts.clear();
    save_session_to(&database, &stale).unwrap();

    let attached = AdditionalMount {
        source: PathBuf::from("/host/models"),
        destination: PathBuf::from("/mnt/models"),
        access: crate::targets::MountAccess::Ro,
    };
    set_session_container_settings_to(
        &database,
        "session-1",
        Some(&SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 12 << 30,
        }),
        std::slice::from_ref(&attached),
        "2026-08-15T00:00:00Z",
    )
    .unwrap();

    let verified = CheckpointMetadata {
        archive_path: fixture_archive("verified"),
        sha256: "c".repeat(64),
        created_at: "2026-08-15T00:02:00Z".into(),
        event_frontier: 21,
    };
    stale.state = SessionState::Running;
    stale.updated_at = "2026-08-15T00:02:00Z".into();
    stale.native_session_id = Some("native-checkpointed".into());
    stale.checkpoint = Some(Box::new(verified.clone()));
    save_checkpointed_session_to(&database, &stale).unwrap();

    let loaded = load_state_from(&database).unwrap();
    let session = &loaded.sessions["session-1"];
    assert_eq!(session.checkpoint.as_deref(), Some(&verified));
    assert_eq!(
        session.native_session_id.as_deref(),
        Some("native-checkpointed")
    );
    assert_eq!(session.additional_mounts, vec![attached]);
    assert_eq!(
        session.resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 12 << 30
        })
    );
}

#[test]
fn lifecycle_save_fails_for_unknown_session() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let missing = session("session-1", "project-1");

    for error in [
        save_lifecycle_session_to(&database, &missing).unwrap_err(),
        save_checkpointed_session_to(&database, &missing).unwrap_err(),
    ] {
        assert!(
            format!("{error:#}").contains("unknown session session-1"),
            "{error:#}"
        );
    }

    assert!(load_state_from(&database).unwrap().sessions.is_empty());
}

#[test]
fn destroying_session_round_trip_is_durable() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.state = SessionState::Destroying;

    save_session_to(&database, &record).unwrap();

    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"],
        record
    );
}

#[test]
fn interrupted_checkpoint_recovery_is_field_scoped_and_one_shot() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut checkpointing = session("session-1", "project-1");
    checkpointing.state = SessionState::Checkpointing;
    checkpointing.last_error = Some("preserve this diagnostic".into());
    let mut closing = session("session-2", "project-2");
    closing.state = SessionState::Closing;
    save_session_to(&database, &checkpointing).unwrap();
    save_session_to(&database, &closing).unwrap();

    assert_eq!(
        recover_interrupted_checkpointing_sessions_to(&database, "2026-08-14T12:00:00Z").unwrap(),
        1
    );

    let recovered = load_state_from(&database).unwrap();
    let session = &recovered.sessions["session-1"];
    assert_eq!(session.state, SessionState::Running);
    assert_eq!(session.updated_at, "2026-08-14T12:00:00Z");
    assert_eq!(
        session.last_error.as_deref(),
        Some("preserve this diagnostic")
    );
    assert_eq!(session.target, checkpointing.target);
    assert_eq!(session.checkpoint, checkpointing.checkpoint);
    assert!(
        session
            .last_checkpoint_error
            .as_deref()
            .is_some_and(|error| error.contains("controller restart"))
    );
    assert_eq!(recovered.sessions["session-2"], closing);
    assert_eq!(
        recover_interrupted_checkpointing_sessions_to(&database, "2026-08-14T12:01:00Z").unwrap(),
        0
    );
}

#[test]
fn display_updates_cannot_restore_a_stale_checkpoint() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut stale = session("session-1", "project-1");
    stale.state = SessionState::Error;
    stale.last_error = Some("worker bootstrap failed: upload failed".into());
    save_session_to(&database, &stale).unwrap();
    let recovered = CheckpointMetadata {
        archive_path: fixture_archive("recovered"),
        sha256: "b".repeat(64),
        created_at: "2026-08-14T12:00:00Z".into(),
        event_frontier: 42,
    };
    let mut saved = stale.clone();
    saved.native_session_id = Some("native-recovered".into());
    saved.checkpoint = Some(Box::new(recovered.clone()));
    save_checkpointed_session_to(&database, &saved).unwrap();

    set_session_title_override_to(
        &database,
        "session-1",
        "Renamed safely",
        "2026-08-14T12:01:00Z",
    )
    .unwrap();
    set_session_acp_title_to(&database, "session-1", Some("Harness title")).unwrap();

    let loaded = load_state_from(&database).unwrap();
    let session = &loaded.sessions["session-1"];
    assert_eq!(session.checkpoint.as_deref(), Some(&recovered));
    assert_eq!(
        session.native_session_id.as_deref(),
        Some("native-recovered")
    );
    assert_eq!(
        session.session_title_override.as_deref(),
        Some("Renamed safely")
    );
    assert_eq!(session.acp_session_title.as_deref(), Some("Harness title"));
    assert_eq!(session.state, SessionState::Error);
    assert_eq!(
        session.last_error.as_deref(),
        Some("worker bootstrap failed: upload failed")
    );

    set_session_acp_title_to(&database, "session-1", None).unwrap();
    assert!(
        load_state_from(&database).unwrap().sessions["session-1"]
            .acp_session_title
            .is_none()
    );
}

#[test]
fn a_relay_title_commits_and_rolls_back_with_its_projection_page() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("relay-title-page.sqlite3");
    let record = session("session-1", "project");
    save_session_to(&path, &record).unwrap();
    save_materialized_session_to(
        &path,
        &mj_core::state::MaterializedSession::empty("session-1"),
    )
    .unwrap();

    let rejected: anyhow::Result<()> = apply_projection_page_test(&path, "session-1", |page| {
        page.set_resolved_title(Some("Rejected title"))?;
        anyhow::bail!("fail after changing the title");
    });
    assert!(rejected.is_err());
    assert_eq!(
        load_state_from(&path).unwrap().sessions["session-1"].acp_session_title,
        record.acp_session_title
    );

    apply_projection_page_test(&path, "session-1", |page| {
        page.apply(
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &Default::default(),
        )?;
        page.set_resolved_title(Some("Committed title"))
    })
    .unwrap();
    let stored = load_state_from(&path).unwrap();
    assert_eq!(
        stored.sessions["session-1"].acp_session_title.as_deref(),
        Some("Committed title")
    );
    assert_eq!(
        load_materialized_session_from(&path, "session-1")
            .unwrap()
            .unwrap()
            .applied_event_ordinal,
        1
    );
}

#[test]
fn a_delayed_relay_title_cannot_replace_the_title_of_a_newer_projection() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("relay-title.sqlite3");
    save_session_to(&path, &session("session-1", "project")).unwrap();
    let previous_digest = "a".repeat(64);
    let current_digest = "b".repeat(64);
    let mut materialized = mj_core::state::MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = 2;
    materialized.applied_event_digest = current_digest.clone();
    save_materialized_session_to(&path, &materialized).unwrap();

    let connection = open(&path).unwrap();
    set_session_acp_title_at_projection_test(
        &connection,
        "session-1",
        2,
        &current_digest,
        Some("New title"),
    )
    .unwrap();
    set_session_acp_title_at_projection_test(
        &connection,
        "session-1",
        1,
        &previous_digest,
        Some("Old title"),
    )
    .unwrap();
    set_session_acp_title_at_projection_test(&connection, "session-1", 2, &previous_digest, None)
        .unwrap();
    let stored = load_state_from(&path).unwrap();
    assert_eq!(
        stored.sessions["session-1"].acp_session_title.as_deref(),
        Some("New title")
    );
}

#[test]
fn harness_title_write_caps_large_titles_in_storage() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("title-write.sqlite3");
    save_session_to(&path, &session("session-1", "project")).unwrap();
    set_session_acp_title_to(&path, "session-1", Some(&"word ".repeat(20_000))).unwrap();
    let stored: String = Connection::open(&path)
        .unwrap()
        .query_row(
            "SELECT acp_session_title FROM sessions WHERE session_id='session-1'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(stored, format!("{}word…", "word ".repeat(50)));
    assert_eq!(
        load_state_from(&path).unwrap().sessions["session-1"]
            .acp_session_title
            .as_deref(),
        Some(stored.as_str())
    );
}

#[test]
fn lifecycle_write_preserves_independently_owned_session_fields() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut stale = session("session-1", "project-1");
    stale.native_session_id = Some("native-old".into());
    stale.acp_session_title = Some("Old harness title".into());
    stale.session_title_override = Some("Old user title".into());
    stale.checkpoint = Some(Box::new(CheckpointMetadata {
        archive_path: fixture_archive("old"),
        sha256: "a".repeat(64),
        created_at: "2026-08-14T11:00:00Z".into(),
        event_frontier: 10,
    }));
    save_session_to(&database, &stale).unwrap();
    let recovered = CheckpointMetadata {
        archive_path: fixture_archive("recovered"),
        sha256: "b".repeat(64),
        created_at: "2026-08-14T12:00:00Z".into(),
        event_frontier: 42,
    };
    let mut saved = stale.clone();
    saved.native_session_id = Some("native-recovered".into());
    saved.checkpoint = Some(Box::new(recovered.clone()));
    save_checkpointed_session_to(&database, &saved).unwrap();
    set_session_title_override_to(
        &database,
        "session-1",
        "Current user title",
        "2026-08-14T12:01:00Z",
    )
    .unwrap();
    set_session_acp_title_to(&database, "session-1", Some("Current harness title")).unwrap();

    stale.state = SessionState::Destroying;
    save_lifecycle_session_to(&database, &stale).unwrap();

    let loaded = load_state_from(&database).unwrap();
    let session = &loaded.sessions["session-1"];
    assert_eq!(session.state, SessionState::Destroying);
    assert_eq!(
        session.native_session_id.as_deref(),
        Some("native-recovered")
    );
    assert_eq!(session.checkpoint.as_deref(), Some(&recovered));
    assert_eq!(
        session.session_title_override.as_deref(),
        Some("Current user title")
    );
    assert_eq!(
        session.acp_session_title.as_deref(),
        Some("Current harness title")
    );
}

/// Archiving is a display choice with its own writer: it must not disturb
/// the lifecycle state, checkpoint, or titles other writers own.
#[test]
fn the_archived_flag_round_trips_without_touching_other_session_fields() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut session = session("session-1", "project-1");
    save_session_to(&database, &session).unwrap();
    assert!(!load_state_from(&database).unwrap().sessions["session-1"].archived);

    set_session_archived_to(&database, "session-1", true).unwrap();
    let reloaded = load_state_from(&database).unwrap().sessions["session-1"].clone();
    assert!(reloaded.archived);
    session.archived = true;
    assert_eq!(reloaded.state, session.state);
    assert_eq!(reloaded.checkpoint, session.checkpoint);
    assert_eq!(reloaded.acp_session_title, session.acp_session_title);

    set_session_archived_to(&database, "session-1", false).unwrap();
    assert!(!load_state_from(&database).unwrap().sessions["session-1"].archived);
    assert!(set_session_archived_to(&database, "missing", true).is_err());
}

/// Ignoring notifications is a display choice with its own writer: it must not
/// disturb the lifecycle state, checkpoint, or titles other writers own.
#[test]
fn the_notifications_ignored_flag_round_trips_without_touching_other_session_fields() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut session = session("session-1", "project-1");
    save_session_to(&database, &session).unwrap();
    assert!(!load_state_from(&database).unwrap().sessions["session-1"].notifications_ignored);

    set_session_notifications_ignored_to(&database, "session-1", true).unwrap();
    let reloaded = load_state_from(&database).unwrap().sessions["session-1"].clone();
    assert!(reloaded.notifications_ignored);
    session.notifications_ignored = true;
    assert_eq!(reloaded.state, session.state);
    assert_eq!(reloaded.checkpoint, session.checkpoint);
    assert_eq!(reloaded.acp_session_title, session.acp_session_title);

    set_session_notifications_ignored_to(&database, "session-1", false).unwrap();
    assert!(!load_state_from(&database).unwrap().sessions["session-1"].notifications_ignored);
    assert!(set_session_notifications_ignored_to(&database, "missing", true).is_err());
}

/// Hel never writes a harness home, so the hidden set for native sessions
/// is Hel's own state and is keyed per harness.
#[test]
fn the_native_hidden_set_is_keyed_by_harness_and_is_idempotent() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    assert!(hidden_native_sessions_from(&database).unwrap().is_empty());

    set_native_session_hidden_to(&database, HarnessKind::Codex, "native-1", true).unwrap();
    set_native_session_hidden_to(&database, HarnessKind::Codex, "native-1", true).unwrap();
    set_native_session_hidden_to(&database, HarnessKind::Claude, "native-1", true).unwrap();
    assert_eq!(
        hidden_native_sessions_from(&database).unwrap(),
        BTreeSet::from([
            (HarnessKind::Claude, "native-1".to_owned()),
            (HarnessKind::Codex, "native-1".to_owned()),
        ])
    );

    set_native_session_hidden_to(&database, HarnessKind::Codex, "native-1", false).unwrap();
    assert_eq!(
        hidden_native_sessions_from(&database).unwrap(),
        BTreeSet::from([(HarnessKind::Claude, "native-1".to_owned())])
    );
    // Revealing something that was never hidden is not an error.
    set_native_session_hidden_to(&database, HarnessKind::Grok, "native-9", false).unwrap();
    assert!(set_native_session_hidden_to(&database, HarnessKind::Grok, "  ", true).is_err());
}

#[test]
fn a_fresh_database_accepts_a_session_for_every_harness_kind() {
    let directory = tempfile::tempdir().unwrap();
    let connection = open(&directory.path().join("hel.sqlite3")).unwrap();

    for (index, kind) in HarnessKind::ALL.into_iter().enumerate() {
        let session_id = format!("session-{index}");
        connection
            .execute(
                "INSERT INTO session_contexts(session_id, bundle_id, created_at)
                 VALUES (?1, 'project-1', 'now')",
                params![session_id],
            )
            .unwrap();
        connection
            .execute(
                "INSERT INTO sessions(
                         session_id, title, harness_kind, last_profile, target_template_id,
                         state, updated_at
                     ) VALUES (?1, ?2, ?3, 'profile-1', 'podman', 'running', 'now')",
                params![session_id, format!("{kind:?} session"), kind.id()],
            )
            .unwrap_or_else(|error| {
                panic!(
                    "the sessions harness_kind CHECK must admit {:?} ({:?}): {error}",
                    kind,
                    kind.id()
                )
            });
    }

    assert_eq!(
        connection
            .query_row("SELECT count(*) FROM sessions", [], |row| row
                .get::<_, usize>(0))
            .unwrap(),
        HarnessKind::ALL.len()
    );
}

/// The ZCode and DeepSeek (`deepseek`) harnesses are gone but their rows
/// remain readable, so a store that still holds one must list every other
/// session instead of failing outright.
#[test]
fn a_session_for_a_removed_harness_is_skipped_without_hiding_the_others() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("mj.sqlite3");
    save_session_to(&database, &session("supported", "project")).unwrap();
    save_session_to(&database, &session("legacy-zcode", "project")).unwrap();
    save_session_to(&database, &session("legacy-deepseek", "project")).unwrap();
    let connection = open(&database).unwrap();
    for (session_id, harness) in [("legacy-zcode", "zcode"), ("legacy-deepseek", "deepseek")] {
        connection
            .execute(
                "UPDATE sessions SET harness_kind=?2 WHERE session_id=?1",
                [session_id, harness],
            )
            .expect("the CHECK constraint still tolerates the stored value");
        connection
            .execute(
                "INSERT INTO hidden_native_sessions VALUES (?1,?2,'now')",
                [harness, &format!("native-{harness}")],
            )
            .unwrap();
    }
    drop(connection);

    let state = load_state_from(&database).expect("the listing must not fail");
    assert!(state.sessions.contains_key("supported"));
    for legacy in ["legacy-zcode", "legacy-deepseek"] {
        assert!(
            !state.sessions.contains_key(legacy),
            "a session whose harness was removed cannot be resumed, so it is not listed"
        );
    }
    assert!(
        hidden_native_sessions_from(&database)
            .expect("hidden sessions must not fail")
            .is_empty()
    );
}

// Hard-won: c2617cceee: removed harness records blocked workspace removal but could never be suspended.
#[test]
fn workspace_removal_ignores_removed_harnesses_and_preserves_their_history() {
    for discard_drafts in [false, true] {
        let directory = tempfile::tempdir().unwrap();
        let database = directory.path().join("mj.sqlite3");
        let workspace = create_workspace_at(&database, "BB26").unwrap();
        for (id, harness) in [
            ("supported", "codex"),
            ("legacy-zcode", "zcode"),
            ("legacy-deepseek", "deepseek"),
        ] {
            let mut record = session(id, "project");
            record.workspace_id = workspace.id.clone();
            record.state = SessionState::Running;
            save_session_to(&database, &record).unwrap();
            open(&database)
                .unwrap()
                .execute(
                    "UPDATE sessions SET harness_kind=?2 WHERE session_id=?1",
                    [id, harness],
                )
                .unwrap();
        }
        let materialized = materialized_session("legacy-zcode");
        save_materialized_session_to(&database, &materialized).unwrap();
        assert_eq!(load_state_from(&database).unwrap().sessions.len(), 1);
        assert_eq!(list_workspaces_from(&database).unwrap()[0].session_count, 1);
        let remove = |workspace_id: &str| {
            if discard_drafts {
                close_workspace_at(&database, workspace_id)
            } else {
                delete_workspace_at(&database, workspace_id)
            }
        };
        assert!(remove(&workspace.id).is_err());
        let mut supported = load_state_from(&database).unwrap().sessions["supported"].clone();
        supported.state = SessionState::Stopped;
        save_session_to(&database, &supported).unwrap();
        assert_eq!(list_workspaces_from(&database).unwrap()[0].session_count, 0);
        remove(&workspace.id).unwrap();
        assert!(list_workspaces_from(&database).unwrap().is_empty());
        let connection = open_reader(&database).unwrap();
        assert_eq!(
            connection
                .query_row(
                    "SELECT count(*) FROM sessions WHERE session_id IN ('legacy-zcode', 'legacy-deepseek') AND state='running'",
                    [],
                    |row| row.get::<_, usize>(0),
                )
                .unwrap(),
            2,
            "removing the workspace must retain the original legacy records"
        );
        assert_eq!(
            load_materialized_session_from(&database, "legacy-zcode")
                .unwrap()
                .unwrap(),
            materialized
        );
    }
}

#[test]
fn queue_entry_kinds_round_trip_and_default_to_prompt() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    materialized.queued_prompts.push(MaterializedQueuedPrompt {
        accepted_ordinal: None,
        command_id: "config-1".into(),
        kind: QueuedCommandKind::SetConfig {
            key: "model".into(),
            value: "sonnet".into(),
        },
        content: vec![serde_json::json!({"type": "text", "text": "/model sonnet"})],
        queued_at_ms: 1_600,
    });
    save_materialized_session_to(&database, &materialized).unwrap();

    let loaded = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(loaded.queued_prompts, materialized.queued_prompts);
    assert_eq!(
        load_materialized_queued_prompts_from(&database).unwrap()["session-1"],
        materialized.queued_prompts
    );

    // Rows written before queue entries carried a kind load as prompts.
    let connection = open(&database).unwrap();
    connection
        .execute(
            "INSERT INTO materialized_queued_prompts(
                     session_id, ordinal, command_id, content_json, queued_at_ms
                 ) VALUES ('session-1', 9, 'legacy-1', ?1, 1700)",
            params![serde_json::json!([{"type": "text", "text": "older"}]).to_string()],
        )
        .unwrap();
    drop(connection);

    let loaded = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(loaded.queued_prompts.last().unwrap().command_id, "legacy-1");
    assert_eq!(
        loaded.queued_prompts.last().unwrap().kind,
        QueuedCommandKind::Prompt
    );
}

#[test]
fn materialized_session_round_trip_preserves_typed_projection() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    for key in ["delivery-one", "delivery-two"] {
        materialized.transcript.push(Arc::new(TranscriptItem {
            stable_id: mj_core::transcript::message_item_id(key),
            position: 7,
            latest_content_event_ordinal: None,
            created_at_ms: 1_500,
            last_changed_at_ms: 1_500,
            body: TranscriptBody::Message {
                event: Box::new(mj_core::mailbox::MailboxEvent {
                    key: key.into(),
                    source: "session_message".into(),
                    wake: true,
                    created_at_ms: 1_450,
                    body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                        from: mj_core::mailbox::Sender::Session {
                            id: "sender-session".into(),
                            title: "Reviewer".into(),
                        },
                        text: format!("{key}\nFull delivered text 支持 Unicode"),
                    },
                }),
            },
        }));
    }

    let large = "terminal output supports Unicode λ\n".repeat(4096);
    for item in &mut materialized.transcript {
        if let TranscriptBody::Tool {
            call,
            terminal_outputs,
            presentation,
            ..
        } = &mut Arc::make_mut(item).body
        {
            call.edit(|value| value["rawInput"] = serde_json::json!({"command": large}));
            terminal_outputs.push(mj_core::transcript::TerminalOutputRecord {
                terminal_id: "large-terminal".into(),
                output: large.clone().into(),
                truncated: false,
                exit_code: Some(0),
                signal: None,
            });
            *presentation = Some(Box::new(mj_core::transcript::ToolCallPresentation {
                summary: "large command".into(),
                source: large.clone().into(),
                source_kind: mj_core::transcript::ToolSummarySourceKind::RawInput,
                tool_kind: agent_client_protocol::v1::schema::ToolKind::Execute,
                summary_version: 0,
                ..Default::default()
            }));
        }
    }

    save_materialized_session_to(&database, &materialized).unwrap();

    let loaded = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    // Both durable rows and buffered wire envelopes must keep ACP JSON bytes.
    for (before, after) in materialized.transcript.iter().zip(&loaded.transcript) {
        if let TranscriptBody::Tool { call, .. } = &before.body {
            let expected = serde_json::to_string(&call.value()).unwrap();
            let TranscriptBody::Tool {
                call: loaded_call, ..
            } = &after.body
            else {
                panic!("tool body changed during store round trip");
            };
            assert_eq!(serde_json::to_string(loaded_call).unwrap(), expected);
            assert_eq!(
                serde_json::to_string(&before.body).unwrap(),
                serde_json::to_string(&after.body).unwrap()
            );
            let wire = mj_client::runtime_feed::TranscriptChange::Items(
                mj_client::runtime_feed::TranscriptItems {
                    header: None,
                    window: None,
                    upserts: vec![Arc::clone(after)],
                    removes: vec![],
                },
            );
            let bytes = serde_json::to_string(&wire).unwrap();
            let decoded: mj_client::runtime_feed::TranscriptChange =
                serde_json::from_str(&bytes).unwrap();
            assert_eq!(serde_json::to_string(&decoded).unwrap(), bytes);
            assert!(bytes.contains(&format!("\"call\":{expected}")));
        }
    }
    assert_eq!(loaded, materialized);
    assert_eq!(loaded.last_activity_at_ms(), Some(1_500));
}

#[test]
fn materialized_summary_loads_messages_without_deserializing_full_history() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    materialized.transcript.extend([
        Arc::new(TranscriptItem {
            stable_id: "user:5".into(),
            position: 5,
            latest_content_event_ordinal: None,
            created_at_ms: 1_600,
            last_changed_at_ms: 1_600,
            body: TranscriptBody::User {
                content: vec![serde_json::json!({"type": "text", "text": "ship it"})],
            },
        }),
        Arc::new(TranscriptItem {
            stable_id: format!("{}5", mj_core::transcript::SESSION_RESTART_ITEM_PREFIX),
            position: 5,
            latest_content_event_ordinal: None,
            created_at_ms: 1_650,
            last_changed_at_ms: 1_650,
            body: TranscriptBody::System {
                text: mj_core::transcript::SESSION_RESTART_TEXT.into(),
            },
        }),
        Arc::new(TranscriptItem {
            stable_id: "agent:6".into(),
            position: 6,
            latest_content_event_ordinal: Some(7),
            created_at_ms: 1_700,
            last_changed_at_ms: 1_700,
            body: TranscriptBody::Agent {
                chunks: vec![serde_json::json!({
                    "content": {"type": "text", "text": "Finished"}
                })],
                streaming: false,
            },
        }),
        Arc::new(TranscriptItem {
            stable_id: "user:7".into(),
            position: 7,
            latest_content_event_ordinal: None,
            created_at_ms: 1_800,
            last_changed_at_ms: 1_800,
            body: TranscriptBody::User {
                content: vec![serde_json::json!({
                    "type": "text",
                    "text": "one more thing"
                })],
            },
        }),
    ]);
    save_materialized_session_to(&database, &materialized).unwrap();

    // A large or damaged tool result must not be read just to build the
    // dashboard's two message snippets.
    open(&database)
        .unwrap()
        .execute(
            "UPDATE materialized_transcript_items
                 SET body_json = 'not-json' WHERE stable_id = 'tool:call-1'",
            [],
        )
        .unwrap();

    let summary = load_materialized_session_summary_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(summary.last_user_message.as_deref(), Some("one more thing"));
    assert_eq!(summary.last_agent_message.as_deref(), Some("Finished"));
    assert!(!summary.last_agent_message_follows_last_user);
    assert_eq!(summary.agent_message_latest_content_ordinals, vec![2, 7]);
    assert!(summary.interruption_event_ordinals.is_empty());
    assert_eq!(summary.execution, materialized.execution);
    assert!(load_materialized_session_from(&database, "session-1").is_err());

    // `/clear` starts a new conversation: the dashboard preview must not
    // carry the earlier conversation's messages past the boundary.
    open(&database)
        .unwrap()
        .execute(
            "INSERT INTO materialized_transcript_items(session_id, stable_id, position,
                 created_at_ms, last_changed_at_ms, body_json)
             VALUES ('session-1', ?1, 8, 1900, 1900, ?2)",
            params![
                format!("{}clear-1", mj_core::archive::CONTEXT_BOUNDARY_PREFIX),
                serde_json::to_string(&TranscriptBody::System {
                    text: "Context cleared".into()
                })
                .unwrap()
            ],
        )
        .unwrap();
    let summary = load_materialized_session_summary_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(summary.last_user_message, None);
    assert_eq!(summary.last_agent_message, None);
    assert!(!summary.last_agent_message_follows_last_user);
}

#[test]
fn a_damaged_prompt_queue_does_not_hide_other_sessions_queues_at_startup() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("queued-prompts.sqlite3");
    for id in ["damaged", "healthy"] {
        save_session_to(&path, &session(id, "project")).unwrap();
        let mut materialized = mj_core::state::MaterializedSession::empty(id);
        for command_id in ["first", "second", "third"] {
            materialized
                .queued_prompts
                .push(mj_core::state::MaterializedQueuedPrompt {
                    command_id: command_id.into(),
                    kind: Default::default(),
                    content: vec![serde_json::json!({"type": "text", "text": command_id})],
                    queued_at_ms: 1_000,
                    accepted_ordinal: None,
                });
        }
        save_materialized_session_to(&path, &materialized).unwrap();
    }
    open(&path)
        .unwrap()
        .execute(
            "UPDATE materialized_queued_prompts SET content_json = 'null'
         WHERE session_id = 'damaged' AND command_id = 'second'",
            [],
        )
        .unwrap();

    let mut damaged = Vec::new();
    let queues = read_all_materialized_queued_prompts(&path, |id, _| {
        damaged.push(id.to_owned());
        Ok(())
    })
    .unwrap();
    assert_eq!(damaged, ["damaged"]);
    assert!(!queues.contains_key("damaged"));
    assert_eq!(
        queues["healthy"]
            .iter()
            .map(|prompt| prompt.command_id.as_str())
            .collect::<Vec<_>>(),
        ["first", "second", "third"]
    );
    assert!(load_materialized_queued_prompts_from(&path).is_err());
}

#[test]
fn bulk_materialized_activity_matches_session_summaries() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    for session_id in ["running", "idle", "without-projection"] {
        save_session_to(&database, &session(session_id, "project-1")).unwrap();
    }
    open(&database)
        .unwrap()
        .execute(
            "DELETE FROM materialized_sessions WHERE session_id = 'without-projection'",
            [],
        )
        .unwrap();

    let mut running = materialized_session("running");
    running.last_activity_at_ms = Some(2_000);
    running.execution = MaterializedExecutionState::Running {
        started_at_ms: 1_900,
    };
    save_materialized_session_to(&database, &running).unwrap();

    let mut idle = materialized_session("idle");
    idle.last_activity_at_ms = Some(3_000);
    idle.execution = MaterializedExecutionState::Idle;
    save_materialized_session_to(&database, &idle).unwrap();

    let activity = load_materialized_activity_from(&database).unwrap();
    for session_id in ["running", "idle"] {
        let summary = load_materialized_session_summary_from(&database, session_id)
            .unwrap()
            .unwrap();
        assert_eq!(
            activity.get(session_id),
            Some(&(summary.last_activity_at_ms, summary.execution))
        );
    }
    assert!(!activity.contains_key("without-projection"));
}

#[test]
fn queued_prompt_loader_does_not_deserialize_transcript_history() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let materialized = materialized_session("session-1");
    let expected = materialized.queued_prompts.clone();
    save_materialized_session_to(&database, &materialized).unwrap();
    let connection = open(&database).unwrap();
    connection
        .execute(
            "UPDATE materialized_transcript_items SET body_json = 'not-json'",
            [],
        )
        .unwrap();
    drop(connection);

    let queues = load_materialized_queued_prompts_from(&database).unwrap();

    assert_eq!(queues.get("session-1"), Some(&expected));
    assert!(load_materialized_session_from(&database, "session-1").is_err());
}

fn tool_item(position: u64, path: &str, old_text: &str, new_text: &str) -> Arc<TranscriptItem> {
    let mut diff = agent_client_protocol::v1::schema::Diff::new(path, new_text);
    diff.old_text = Some(old_text.to_owned());
    mj_core::diff::compact_diff(&mut diff);
    Arc::new(TranscriptItem {
        stable_id: format!("tool:call-{position}"),
        position,
        latest_content_event_ordinal: None,
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::Tool {
            call: (serde_json::json!({
                "toolCallId": format!("call-{position}"),
                "title": "Edit files",
                "kind": "edit",
                "status": "completed",
                "locations": [{"path": path}],
                "content": [
                    serde_json::to_value(
                        agent_client_protocol::v1::schema::ToolCallContent::Diff(diff),
                    )
                    .unwrap(),
                    serde_json::json!({
                        "type": "content",
                        "content": {"type": "text", "text": "x".repeat(64 * 1024)}
                    }),
                ],
                "rawInput": {"file_text": "y".repeat(64 * 1024)},
                "rawOutput": {"formatted_output": "z".repeat(64 * 1024)},
            }))
            .into(),
            terminal_outputs: Vec::new(),
            terminal_refs: Vec::new(),
            presentation: None,
        },
    })
}

/// The same release, on a record written before diffs were stored as patches:
/// it holds two full copies of the file and no counts, so the counts have to be
/// computed before the copies go.
#[test]
fn releasing_a_diff_written_before_patches_keeps_its_stat() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let old_text = (0..400)
        .map(|line| format!("line {line}\n"))
        .collect::<String>();
    let new_text = old_text.replace("line 200\n", "line 200 edited\n");
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = 30;
    materialized.applied_event_digest = event_digest(30);
    materialized.transcript = vec![Arc::new(TranscriptItem {
        stable_id: "tool:call-10".into(),
        position: 10,
        latest_content_event_ordinal: None,
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::Tool {
            call: (serde_json::json!({
                "toolCallId": "call-10",
                "title": "Edit files",
                "kind": "edit",
                "status": "completed",
                "locations": [{"path": "src/legacy.rs"}],
                "content": [{
                    "type": "diff",
                    "path": "src/legacy.rs",
                    "oldText": old_text,
                    "newText": new_text,
                }],
            }))
            .into(),
            terminal_outputs: Vec::new(),
            terminal_refs: Vec::new(),
            presentation: None,
        },
    })];
    save_materialized_session_to(&database, &materialized).unwrap();
    let before = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    let stat_before =
        mj_transcript::transcript::materialized_tool_diffstats(&before.transcript[0]).unwrap();
    assert_eq!(stat_before, vec!["src/legacy.rs  +1 −1"]);

    let retention = compact_materialized_transcript_in(&database, "session-1", 15).unwrap();

    assert_eq!(retention.items, 1);
    assert!(retention.bytes > 4 * 1024);
    let after = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(
        mj_transcript::transcript::materialized_tool_diffstats(&after.transcript[0]).unwrap(),
        stat_before,
        "the counts had to be computed from the copies before they were dropped"
    );
}

/// The projection only ever grew. A checkpoint archive holds the whole
/// transcript up to its frontier, so what sits below that frontier is a second
/// copy — but only the part nobody reads back may go, and the diffstat the
/// transcript still shows must survive it.
#[test]
fn a_checkpoint_releases_the_tool_output_it_covers_and_keeps_the_diffstat() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let old_text = (0..400)
        .map(|line| format!("line {line}\n"))
        .collect::<String>();
    let new_text = old_text.replace("line 200\n", "line 200 edited\n");
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = 30;
    materialized.applied_event_digest = event_digest(30);
    materialized.transcript = vec![
        Arc::new(TranscriptItem {
            stable_id: "user:1".into(),
            position: 1,
            latest_content_event_ordinal: None,
            created_at_ms: 1_000,
            last_changed_at_ms: 1_000,
            body: TranscriptBody::User {
                content: vec![serde_json::json!({"type": "text", "text": "edit it"})],
            },
        }),
        tool_item(10, "src/covered.rs", &old_text, &new_text),
        tool_item(20, "src/live.rs", &old_text, &new_text),
    ];
    save_materialized_session_to(&database, &materialized).unwrap();
    let before = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    let stats_before = before
        .transcript
        .iter()
        .filter_map(|item| mj_transcript::transcript::materialized_tool_diffstats(item))
        .collect::<Vec<_>>();

    // A checkpoint at frontier 15 covers the first tool call, not the second.
    let retention = compact_materialized_transcript_in(&database, "session-1", 15).unwrap();

    assert_eq!(
        retention.items, 1,
        "only the covered tool call was rewritten"
    );
    assert!(retention.bytes > 128 * 1024);
    assert!(!retention.remaining);

    let after = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(
        after
            .transcript
            .iter()
            .filter_map(|item| mj_transcript::transcript::materialized_tool_diffstats(item))
            .collect::<Vec<_>>(),
        stats_before,
        "the diffstat the transcript shows must survive the release"
    );
    assert_eq!(
        after.transcript[0], before.transcript[0],
        "a user message is never released"
    );
    assert_eq!(
        after.transcript[2], before.transcript[2],
        "a tool call the checkpoint does not cover is never released"
    );
    let TranscriptBody::Tool { call, .. } = &after.transcript[1].body else {
        panic!("expected a tool call");
    };
    let call = call.value();
    assert!(call.get("rawInput").is_none());
    assert!(call.get("rawOutput").is_none());
    assert_eq!(
        call["title"], "Edit files",
        "the call still says what it did"
    );
    assert_eq!(call["status"], "completed");
    assert_eq!(call["locations"][0]["path"], "src/covered.rs");
    assert_eq!(
        call["content"].as_array().unwrap().len(),
        1,
        "only the diff stays"
    );

    // Running it again finds nothing left to release.
    assert_eq!(
        compact_materialized_transcript_in(&database, "session-1", 15).unwrap(),
        TranscriptRetention::default()
    );
}

#[test]
fn compaction_drains_all_batches_past_non_shrinking_tool_rows() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let old_text = (0..400)
        .map(|line| format!("line {line}\n"))
        .collect::<String>();
    let new_text = old_text.replace("line 200\n", "line 200 edited\n");
    let non_shrinking = Arc::new(TranscriptItem {
        stable_id: "tool:5".into(),
        position: 5,
        latest_content_event_ordinal: None,
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::Tool {
            call: serde_json::json!({
                "toolCallId": "call-5",
                "title": "x".repeat(5 * 1024),
                "status": "completed",
                "content": [],
            })
            .into(),
            terminal_outputs: Default::default(),
            terminal_refs: Default::default(),
            presentation: None,
        },
    });
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = 30;
    materialized.applied_event_digest = event_digest(30);
    materialized.transcript = vec![
        non_shrinking,
        tool_item(10, "src/first.rs", &old_text, &new_text),
        tool_item(15, "src/second.rs", &old_text, &new_text),
    ];
    save_materialized_session_to(&database, &materialized).unwrap();

    // Batch size 1 forces multiple batches and starts on a >4 KiB tool row that
    // cannot shrink; the cursor must still advance and compact both later rows.
    let retention = compact_materialized_transcript_all_in(&database, "session-1", 20, 1).unwrap();
    assert_eq!(retention.items, 2);
    assert!(!retention.remaining);
    assert!(retention.bytes > 128 * 1024);
}

/// The steady-state poll loads this on every change, so it must cost the
/// window rather than the history — including the two facts that live outside
/// the window, which are read rather than scanned for.
#[test]
fn the_bounded_projection_carries_a_window_and_the_facts_outside_it() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    materialized.session_title = None;
    // A turn the harness started on its own is a turn boundary too, and it
    // sits outside the window here, so the read and the scan have to agree on
    // it rather than on the user message alone.
    materialized.transcript.insert(
        2,
        Arc::new(TranscriptItem {
            stable_id: format!("{}2", mj_core::transcript::HARNESS_TURN_ITEM_PREFIX),
            position: 2,
            latest_content_event_ordinal: None,
            created_at_ms: 1_150,
            last_changed_at_ms: 1_150,
            body: TranscriptBody::System {
                text: mj_core::transcript::HARNESS_TURN_TEXT.into(),
            },
        }),
    );
    save_materialized_session_to(&database, &materialized).unwrap();
    let whole = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();

    let (bounded, window) = load_materialized_projection_tail_from(&database, "session-1", 2)
        .unwrap()
        .unwrap();

    assert_eq!(
        bounded.transcript.len(),
        2,
        "the window is the size that was asked for"
    );
    assert_eq!(window.omitted_items, whole.transcript.len() - 2);
    // Everything but the transcript is loaded whole: these are all bounded by
    // the session, not by its history.
    assert_eq!(bounded.applied_event_ordinal, whole.applied_event_ordinal);
    assert_eq!(bounded.applied_event_digest, whole.applied_event_digest);
    assert_eq!(bounded.configuration, whole.configuration);
    assert_eq!(bounded.queued_prompts, whole.queued_prompts);
    assert_eq!(bounded.pending_elicitations, whole.pending_elicitations);
    assert_eq!(bounded.execution, whole.execution);

    // The head is outside the window, and the two facts that live there are
    // still the ones a complete projection would have found by scanning.
    let complete = mj_core::state::ProjectionWindow::of(&whole);
    assert_eq!(complete.omitted_items, 0);
    assert_eq!(window.provisional_title, complete.provisional_title);
    assert_eq!(
        window.latest_turn_start_position,
        complete.latest_turn_start_position
    );
    assert_eq!(
        window.latest_turn_start_position,
        Some(2),
        "the newest turn start is the harness turn, not the user message"
    );
    assert!(window.provisional_title.is_some());
    assert!(
        !bounded.transcript.iter().any(|item| item.is_turn_start()),
        "the test only proves anything if the window excludes both turn starts"
    );
}

/// Seeding a conversation shows the end of it, so the reader must cost the
/// rows it returns rather than the rows that exist. Corrupting the head proves
/// the head is never touched.
#[test]
fn the_transcript_tail_reader_returns_the_end_without_reading_the_head() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let materialized = materialized_session("session-1");
    save_materialized_session_to(&database, &materialized).unwrap();
    let connection = open(&database).unwrap();
    connection
        .execute(
            "UPDATE materialized_transcript_items SET body_json = 'not-json' WHERE position <= 2",
            [],
        )
        .unwrap();
    drop(connection);

    let tail = read_materialized_transcript(&open_reader(&database).unwrap(), "session-1", Some(2))
        .unwrap();

    assert_eq!(
        tail.iter()
            .map(|item| (item.stable_id.as_str(), item.position))
            .collect::<Vec<_>>(),
        vec![("tool:call-1", 3), ("plan:1", 4)]
    );
    // Asking for more than exists returns what exists, and the corrupt head is
    // what makes that an error rather than a short read.
    assert!(
        read_materialized_transcript(&open_reader(&database).unwrap(), "session-1", Some(256))
            .is_err()
    );
    assert!(
        read_materialized_transcript(&open_reader(&database).unwrap(), "unknown", Some(256))
            .unwrap()
            .is_empty()
    );
}

/// Resume compares frontiers to decide whether to rebuild a projection,
/// and clears the queue without touching the transcript when it does not.
#[test]
fn a_queue_replacement_keeps_the_projection_frontier_and_transcript() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let materialized = materialized_session("session-1");
    assert!(!materialized.queued_prompts.is_empty());
    save_materialized_session_to(&database, &materialized).unwrap();

    assert_eq!(
        materialized_event_frontier_from(&database, "session-1").unwrap(),
        Some((materialized.applied_event_ordinal, event_digest(7)))
    );
    assert_eq!(
        materialized_event_frontier_from(&database, "unknown").unwrap(),
        None
    );

    replace_materialized_queued_prompts_in(&database, "session-1", &[]).unwrap();

    let cleared = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert!(cleared.queued_prompts.is_empty());
    assert_eq!(cleared.transcript, materialized.transcript);
    assert_eq!(
        cleared.applied_event_ordinal,
        materialized.applied_event_ordinal
    );
    assert_eq!(
        cleared.applied_event_digest,
        materialized.applied_event_digest
    );

    replace_materialized_queued_prompts_in(&database, "session-1", &materialized.queued_prompts)
        .unwrap();
    assert_eq!(
        load_materialized_session_from(&database, "session-1").unwrap(),
        Some(materialized)
    );
}

#[test]
fn operational_session_updates_do_not_delete_its_projection() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut operational = session("session-1", "project-1");
    save_session_to(&database, &operational).unwrap();
    let materialized = materialized_session("session-1");
    save_materialized_session_to(&database, &materialized).unwrap();

    operational.session_title_override = Some("renamed".into());
    save_session_to(&database, &operational).unwrap();

    assert_eq!(
        load_materialized_session_from(&database, "session-1").unwrap(),
        Some(materialized)
    );
}

#[test]
fn projection_event_application_is_atomic_ordered_and_idempotent() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let first_item = TranscriptItem {
        stable_id: "agent:1".into(),
        position: 1,
        latest_content_event_ordinal: Some(1),
        created_at_ms: 100,
        last_changed_at_ms: 100,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": "hel"}
            })],
            streaming: true,
        },
    };
    let first = MaterializedSessionMutation {
        mailbox_deliveries: Vec::new(),
        clear_turn_outcome: false,
        clear_mailbox: false,
        native_agent: None,
        api_events: Vec::new(),
        config_results: vec![],
        provider_cost: None,
        active_turn: None,
        last_turn_outcome: None,
        last_command_result: None,
        last_activity_at_ms: Some(105),
        execution: Some(MaterializedExecutionState::Running { started_at_ms: 90 }),
        session_title: Some(Some("Testing".into())),
        configuration: Some(mj_core::state::SessionConfiguration {
            values: BTreeMap::from([("model".into(), serde_json::json!("sol"))]),
            ..Default::default()
        }),
        transcript: vec![TranscriptMutation::Upsert(first_item.clone())],
        queued_prompts: Some(vec![MaterializedQueuedPrompt {
            accepted_ordinal: None,
            command_id: "prompt-2".into(),
            kind: QueuedCommandKind::Prompt,
            content: vec![serde_json::json!({"type": "text", "text": "next"})],
            queued_at_ms: 105,
        }]),
        pending_elicitations: None,
    };
    let first_digest = event_digest(1);
    let second_digest = event_digest(2);
    let third_digest = event_digest(3);
    assert_eq!(
        apply_projection_event_test(
            &database,
            "session-1",
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &first_digest,
            &first,
        )
        .unwrap(),
        ProjectionApplyOutcome::Applied
    );

    let destructive_duplicate = MaterializedSessionMutation {
        transcript: vec![TranscriptMutation::Remove {
            stable_id: first_item.stable_id.clone(),
        }],
        ..MaterializedSessionMutation::default()
    };
    assert_eq!(
        apply_projection_event_test(
            &database,
            "session-1",
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &first_digest,
            &destructive_duplicate,
        )
        .unwrap(),
        ProjectionApplyOutcome::AlreadyApplied
    );
    assert!(
        apply_projection_event_test(
            &database,
            "session-1",
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(99),
            &MaterializedSessionMutation::default(),
        )
        .unwrap_err()
        .to_string()
        .contains("digest mismatch")
    );
    assert!(
        apply_projection_event_test(
            &database,
            "session-1",
            3,
            &first_digest,
            &third_digest,
            &MaterializedSessionMutation::default()
        )
        .unwrap_err()
        .to_string()
        .contains("expected ordinal 2")
    );
    assert!(
        apply_projection_event_test(
            &database,
            "session-1",
            2,
            &event_digest(99),
            &second_digest,
            &MaterializedSessionMutation::default(),
        )
        .unwrap_err()
        .to_string()
        .contains("chain diverged")
    );

    let updated_item = TranscriptItem {
        latest_content_event_ordinal: Some(2),
        last_changed_at_ms: 120,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": "hello"}
            })],
            streaming: false,
        },
        ..first_item.clone()
    };
    apply_projection_event_test(
        &database,
        "session-1",
        2,
        &first_digest,
        &second_digest,
        &MaterializedSessionMutation {
            last_activity_at_ms: Some(120),
            transcript: vec![TranscriptMutation::Upsert(updated_item.clone())],
            ..MaterializedSessionMutation::default()
        },
    )
    .unwrap();

    let regressed_content_ordinal = TranscriptItem {
        latest_content_event_ordinal: Some(1),
        last_changed_at_ms: 130,
        ..updated_item.clone()
    };
    assert!(
        apply_projection_event_test(
            &database,
            "session-1",
            3,
            &second_digest,
            &third_digest,
            &MaterializedSessionMutation {
                last_activity_at_ms: Some(130),
                transcript: vec![TranscriptMutation::Upsert(regressed_content_ordinal)],
                ..MaterializedSessionMutation::default()
            }
        )
        .unwrap_err()
        .to_string()
        .contains("latest content ordinal backwards")
    );

    let invalid_identity = TranscriptItem {
        position: 2,
        ..updated_item
    };
    assert!(
        apply_projection_event_test(
            &database,
            "session-1",
            3,
            &second_digest,
            &third_digest,
            &MaterializedSessionMutation {
                last_activity_at_ms: Some(130),
                transcript: vec![TranscriptMutation::Upsert(invalid_identity)],
                ..MaterializedSessionMutation::default()
            }
        )
        .unwrap_err()
        .to_string()
        .contains("immutable identity")
    );
    let loaded = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(loaded.applied_event_ordinal, 2);
    assert_eq!(loaded.applied_event_digest, second_digest);
    assert_eq!(loaded.last_activity_at_ms(), Some(120));
    assert_eq!(loaded.transcript.len(), 1);
    assert_eq!(loaded.transcript[0].latest_content_event_ordinal, Some(2));
    assert_eq!(
        loaded.transcript[0].body,
        TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": "hello"}
            })],
            streaming: false,
        }
    );
}

#[test]
fn detach_receipt_is_monotonic_and_cannot_pass_projection() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut operational = session("session-1", "project-1");
    operational.viewed_through_event_ordinal = 0;
    save_session_to(&database, &operational).unwrap();
    let mut previous_digest = RELAY_EVENT_GENESIS_DIGEST.to_owned();
    for ordinal in 1..=2 {
        let digest = event_digest(ordinal);
        apply_projection_event_test(
            &database,
            "session-1",
            ordinal,
            &previous_digest,
            &digest,
            &MaterializedSessionMutation::default(),
        )
        .unwrap();
        previous_digest = digest;
    }

    assert_eq!(
        advance_viewed_through_event_ordinal_to(&database, "session-1", 2).unwrap(),
        2
    );
    assert_eq!(
        advance_viewed_through_event_ordinal_to(&database, "session-1", 1).unwrap(),
        2
    );
    assert!(
        advance_viewed_through_event_ordinal_to(&database, "session-1", 3)
            .unwrap_err()
            .to_string()
            .contains("projection is at 2")
    );
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].viewed_through_event_ordinal,
        2
    );

    let mut connection = open(&database).unwrap();
    assert_eq!(
        persist_read_receipt_with(
            &mut connection,
            "client-a",
            DEFAULT_WORKSPACE_ID,
            "session-1",
            2,
        )
        .unwrap(),
        2
    );
    assert_eq!(
        persist_read_receipt_with(
            &mut connection,
            "notification-dismissal",
            DEFAULT_WORKSPACE_ID,
            "session-1",
            1
        )
        .unwrap(),
        1
    );
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].viewed_through_event_ordinal,
        2
    );
    assert!(
        persist_read_receipt_with(
            &mut connection,
            "client-a",
            DEFAULT_WORKSPACE_ID,
            "session-1",
            3,
        )
        .unwrap_err()
        .to_string()
        .contains("projection is at 2")
    );
    assert_eq!(
        client_read_frontier_at(&database, "client-a", DEFAULT_WORKSPACE_ID, "session-1").unwrap(),
        2
    );
}

#[test]
fn read_receipts_survive_reopen_with_a_new_terminal_identity() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut record = session("session-1", "project-1");
    record.viewed_through_event_ordinal = 0;
    save_session_to(&database, &record).unwrap();
    let materialized = materialized_session("session-1");
    save_materialized_session_to(&database, &materialized).unwrap();
    let through = materialized.applied_event_ordinal;
    {
        let mut connection = open(&database).unwrap();
        persist_read_receipt_with(
            &mut connection,
            "tui-old",
            DEFAULT_WORKSPACE_ID,
            "session-1",
            through,
        )
        .unwrap();
    }
    // A lifecycle writer holding an older copy cannot erase the receipt.
    save_session_to(&database, &record).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].viewed_through_event_ordinal,
        through
    );
    assert_eq!(
        client_read_frontier_at(&database, "tui-new", DEFAULT_WORKSPACE_ID, "session-1").unwrap(),
        through
    );
    let restored = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(restored.unread_agent_messages_after(through), 0);
}

#[test]
fn interruption_summary_matches_full_projection_and_legacy_outcomes() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    materialized.last_turn_outcome = Some(MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: "prompt".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(1),
        completed_ordinal: 3,
        completed_at_ms: 1_500,
        outcome: TurnOutcomeKind::Interrupted {
            reason: None,
            message: "worker restarted".into(),
        },
    });
    for with_marker in [false, true] {
        if with_marker {
            materialized.transcript.push(Arc::new(TranscriptItem {
                stable_id: format!("{}3", mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX),
                position: 3,
                latest_content_event_ordinal: None,
                created_at_ms: 1_500,
                last_changed_at_ms: 1_500,
                body: TranscriptBody::System {
                    text: "Work interrupted".into(),
                },
            }));
        }
        save_materialized_session_to(&database, &materialized).unwrap();
        let summary = load_materialized_session_summary_from(&database, "session-1")
            .unwrap()
            .unwrap();
        let restored = load_materialized_session_from(&database, "session-1")
            .unwrap()
            .unwrap();
        assert_eq!(summary.interruption_event_ordinals, vec![3]);
        assert_eq!(
            summary.interruption_event_ordinals,
            restored.interruption_event_ordinals()
        );
        assert_eq!(restored.unread_interruptions_after(3), 0);
    }
}

#[test]
fn session_draft_input_round_trips_and_an_empty_draft_clears_it() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].draft_input,
        ""
    );

    set_session_draft_input_at(&database, "session-1", "half typed thought").unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].draft_input,
        "half typed thought"
    );

    // An ordinary session save must not roll the draft back.
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].draft_input,
        "half typed thought"
    );

    set_session_draft_input_at(&database, "session-1", "").unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["session-1"].draft_input,
        ""
    );

    assert!(
        set_session_draft_input_at(&database, "missing", "text")
            .unwrap_err()
            .to_string()
            .contains("unknown session missing")
    );
}

#[test]
fn projection_activity_watermark_is_atomic_and_monotonic() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let first_digest = event_digest(1);
    apply_projection_event_test(
        &database,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &first_digest,
        &MaterializedSessionMutation {
            last_activity_at_ms: Some(500),
            queued_prompts: Some(vec![MaterializedQueuedPrompt {
                accepted_ordinal: None,
                command_id: "queued-1".into(),
                kind: QueuedCommandKind::Prompt,
                content: vec![serde_json::json!({"type": "text", "text": "later"})],
                queued_at_ms: 500,
            }]),
            ..MaterializedSessionMutation::default()
        },
    )
    .unwrap();
    apply_projection_event_test(
        &database,
        "session-1",
        2,
        &first_digest,
        &event_digest(2),
        &MaterializedSessionMutation {
            last_activity_at_ms: Some(400),
            queued_prompts: Some(Vec::new()),
            ..MaterializedSessionMutation::default()
        },
    )
    .unwrap();

    let loaded = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert!(loaded.queued_prompts.is_empty());
    assert_eq!(loaded.last_activity_at_ms(), Some(500));
    assert_eq!(loaded.applied_event_ordinal, 2);
}

/// One agent message per relay event, shaped so the projection can store it.
fn agent_message_mutation(ordinal: u64) -> MaterializedSessionMutation {
    MaterializedSessionMutation {
        last_activity_at_ms: Some(1_000 + ordinal as i64),
        transcript: vec![TranscriptMutation::Upsert(TranscriptItem {
            stable_id: format!("item-{ordinal}"),
            position: ordinal,
            latest_content_event_ordinal: Some(ordinal),
            created_at_ms: 1_000 + ordinal as i64,
            last_changed_at_ms: 1_000 + ordinal as i64,
            body: TranscriptBody::Agent {
                chunks: vec![serde_json::json!({
                    "content": {"type": "text", "text": format!("event {ordinal}")}
                })],
                streaming: false,
            },
        })],
        ..MaterializedSessionMutation::default()
    }
}

#[test]
fn generation_advance_checks_frontier_before_mutating() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("store.sqlite");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let mut cut = MaterializedSession::empty("session-1");
    cut.applied_event_ordinal = 2;
    cut.applied_event_digest = event_digest(2);
    cut.queued_prompts.push(MaterializedQueuedPrompt {
        accepted_ordinal: None,
        command_id: "queued".into(),
        kind: QueuedCommandKind::SetConfig {
            key: "model".into(),
            value: "test".into(),
        },
        content: vec![],
        queued_at_ms: 1,
    });
    save_materialized_session_to(&path, &cut).unwrap();
    let mut conn = open(&path).unwrap();
    let initial = materialized::generation_with(&conn, "session-1").unwrap();
    let tx = conn
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .unwrap();
    assert!(
        materialized::advance_projection_generation_if_frontier_with(
            &tx,
            "session-1",
            2,
            &event_digest(2),
            Some(&[]),
        )
        .unwrap()
    );
    tx.commit().unwrap();
    assert_eq!(
        materialized::generation_with(&conn, "session-1").unwrap(),
        initial + 1
    );
    assert!(
        load_materialized_session_from(&path, "session-1")
            .unwrap()
            .unwrap()
            .queued_prompts
            .is_empty()
    );
    save_materialized_session_to(&path, &cut).unwrap();
    let initial = materialized::generation_with(&conn, "session-1").unwrap() - 1;
    conn.execute("UPDATE materialized_sessions SET applied_event_ordinal=3, applied_event_digest=?1 WHERE session_id='session-1'", [event_digest(3)]).unwrap();
    let before = load_materialized_session_from(&path, "session-1").unwrap();
    let tx = conn
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .unwrap();
    assert!(
        !materialized::advance_projection_generation_if_frontier_with(
            &tx,
            "session-1",
            2,
            &event_digest(2),
            Some(&[]),
        )
        .unwrap()
    );
    tx.commit().unwrap();
    assert_eq!(
        materialized::generation_with(&conn, "session-1").unwrap(),
        initial + 1
    );
    assert_eq!(
        load_materialized_session_from(&path, "session-1").unwrap(),
        before
    );
}

#[test]
fn superseded_projection_page_cannot_mutate_a_restored_cut() {
    use mj_core::storage::MaterializedMailboxDeliveryEvent as Delivery;
    for mode in 0..3 {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        save_session_to(&path, &session("session-1", "project-1")).unwrap();
        let mut cut = MaterializedSession::empty("session-1");
        cut.applied_event_ordinal = 2;
        cut.applied_event_digest = event_digest(2);
        save_materialized_session_to(&path, &cut).unwrap();
        let mut conn = open(&path).unwrap();
        conn.execute(
            "UPDATE materialized_sessions SET projection_generation=0 WHERE session_id='session-1'",
            [],
        )
        .unwrap();
        match mode {
            0 => save_materialized_session_to(&path, &cut).unwrap(),
            1 => materialized::save_move_materialized_session_with(&mut conn, &cut).unwrap(),
            _ => {
                let tx = conn
                    .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
                    .unwrap();
                assert!(
                    materialized::advance_projection_generation_if_frontier_with(
                        &tx,
                        "session-1",
                        2,
                        &event_digest(2),
                        None,
                    )
                    .unwrap()
                );
                tx.commit().unwrap();
            }
        }
        assert_eq!(
            materialized::generation_with(&conn, "session-1").unwrap(),
            1
        );
        let mut mutation = agent_message_mutation(3);
        mutation.mailbox_deliveries.push(Delivery::Accepted {
            event_key: "stale".into(),
            sender_session_id: None,
            from_parent: false,
            ordinal: 3,
        });
        let snapshot = || {
            let c = open(&path).unwrap();
            let counts: Vec<i64> = [
                "materialized_transcript_items",
                "session_steering",
                "mailbox_delivery_state",
                "materialized_queued_prompts",
            ]
            .iter()
            .map(|table| {
                c.query_row(&format!("SELECT count(*) FROM {table}"), [], |row| {
                    row.get(0)
                })
                .unwrap()
            })
            .collect();
            (
                load_materialized_session_from(&path, "session-1")
                    .unwrap()
                    .unwrap(),
                counts,
                c.query_row("SELECT projection_generation, input_required_event_frontier, operator_away_event_frontier FROM materialized_sessions WHERE session_id='session-1'", [], |row| Ok((row.get::<_, u64>(0)?, row.get::<_, u64>(1)?, row.get::<_, u64>(2)?))).unwrap(),
            )
        };
        let before = snapshot();
        let error = materialized::apply_projection_page_to(&path, "session-1", 0, |page| {
            page.apply(3, &event_digest(2), &event_digest(3), &mutation)
        })
        .unwrap_err();
        assert!(error.is::<ProjectionSupersededError>());
        assert_eq!(snapshot(), before);
        let error = materialized::repair_materialized_session_if_current_to(
            &path,
            &cut,
            0,
            2,
            &event_digest(2),
        )
        .unwrap_err();
        assert!(error.is::<ProjectionSupersededError>());
        let baseline = mj_core::relay::LiveSessionBaseline {
            delivered_initial_prompts: Vec::new(),
            state: mj_core::relay::RelaySnapshot::new("session-1".into()).operational_state(),
            queue: Vec::new(),
            questions: Vec::new(),
            unavailable_questions: 0,
            native_agent_replay: None,
            native_use_evidence: None,
        };
        let error =
            materialized::install_live_session_baseline_to(&path, &cut, &baseline, 0).unwrap_err();
        assert!(error.is::<ProjectionSupersededError>());
        assert_eq!(snapshot(), before);
        assert_eq!(
            materialized::apply_projection_page_to(&path, "session-1", 1, |page| page.apply(
                3,
                &event_digest(2),
                &event_digest(3),
                &mutation
            ))
            .unwrap(),
            ProjectionApplyOutcome::Applied
        );
    }
}

#[test]
fn projection_page_records_steering_at_its_frontier_and_a_full_replace_clears_it() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    // A page that observed no steering lifecycle does not claim to know it.
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &agent_message_mutation(1),
        )?;
        page.apply_steering(None);
        Ok(())
    })
    .unwrap();
    assert!(
        load_session_steering_from(&database, "session-1")
            .unwrap()
            .is_none(),
        "an unobserved steering state stays unknown"
    );

    // An interrupted steer this projection never saw queued says nothing about
    // which prompt is held, so it must not claim a state either.
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            2,
            &event_digest(1),
            &event_digest(2),
            &agent_message_mutation(2),
        )?;
        page.apply_steering(Some(&mj_core::relay::SteeringEvent::Interrupted {
            command_id: "steer-from-an-older-build".into(),
            message: "connection lost".into(),
        }));
        Ok(())
    })
    .unwrap();
    assert!(
        load_session_steering_from(&database, "session-1")
            .unwrap()
            .is_none(),
        "an unknown operation stays unknown"
    );

    let held = MaterializedQueuedPrompt {
        accepted_ordinal: None,
        command_id: "held-prompt".into(),
        kind: Default::default(),
        content: vec![serde_json::json!({"type": "text", "text": "held"})],
        queued_at_ms: 1_000,
    };
    let steering = mj_core::relay::SteeringOperation {
        command_id: "steer-held".into(),
        active_prompt_id: "first".into(),
        queued_prompt_id: held.command_id.clone(),
        status: mj_core::relay::SteeringStatus::Pending,
        message: None,
    };
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            3,
            &event_digest(2),
            &event_digest(3),
            &MaterializedSessionMutation {
                queued_prompts: Some(vec![held]),
                ..agent_message_mutation(3)
            },
        )?;
        page.apply_steering(Some(&mj_core::relay::SteeringEvent::Queued(steering)));
        page.apply_steering(Some(&mj_core::relay::SteeringEvent::DeliveryUnconfirmed {
            command_id: "steer-held".into(),
            message: "connection lost".into(),
        }));
        Ok(())
    })
    .unwrap();

    let projected = load_session_steering_from(&database, "session-1")
        .unwrap()
        .expect("an observed steering lifecycle is recorded");
    assert_eq!(projected.through_ordinal, 3);
    assert_eq!(projected.through_digest, event_digest(3));
    let steering = projected.steering.expect("the hold is recorded");
    assert_eq!(steering.status, mj_core::relay::SteeringStatus::Unconfirmed);
    assert_eq!(steering.message.as_deref(), Some("connection lost"));

    // A later page with no steering event keeps the known state at the new
    // frontier.
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            4,
            &event_digest(3),
            &event_digest(4),
            &agent_message_mutation(4),
        )?;
        page.apply_steering(None);
        Ok(())
    })
    .unwrap();
    let advanced = load_session_steering_from(&database, "session-1")
        .unwrap()
        .expect("the known state advances with the frontier");
    assert_eq!(advanced.through_ordinal, 4);
    assert_eq!(
        advanced
            .steering
            .expect("the hold survives an ordinary event")
            .status,
        mj_core::relay::SteeringStatus::Unconfirmed
    );

    // A page whose events were applied without their steering transition must
    // leave the sidecar at its previous frontier rather than claim the new one.
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            5,
            &event_digest(4),
            &event_digest(5),
            &agent_message_mutation(5),
        )
    })
    .unwrap();
    assert_eq!(
        load_session_steering_from(&database, "session-1")
            .unwrap()
            .expect("the sidecar stays at the last observed frontier")
            .through_ordinal,
        4
    );

    // A value this build cannot read is advisory only; the caller falls back.
    {
        let connection = open(&database).unwrap();
        connection
            .execute(
                "UPDATE session_steering SET steering_json = 'not json' WHERE session_id = 'session-1'",
                [],
            )
            .unwrap();
    }
    assert!(
        load_session_steering_from(&database, "session-1")
            .unwrap()
            .is_none(),
        "unreadable steering falls back to unknown"
    );

    // A full projection replacement invalidates the recorded state.
    let materialized = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    save_materialized_session_to(&database, &materialized).unwrap();
    assert!(
        load_session_steering_from(&database, "session-1")
            .unwrap()
            .is_none()
    );
}

#[test]
fn session_notices_wait_for_delivery_and_are_removed_with_their_session() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    save_session_to(&database, &session("session-2", "project-1")).unwrap();
    let mut connection = open(&database).unwrap();
    let tx = connection.transaction().unwrap();
    let first =
        notices::enqueue_session_notice_with(&tx, "session-1", "Restart failed: nope").unwrap();
    let second =
        notices::enqueue_session_notice_with(&tx, "session-1", "Suspend failed: nope").unwrap();
    notices::enqueue_session_notice_with(&tx, "session-2", "Move failed: nope").unwrap();
    tx.commit().unwrap();

    assert_ne!(first.command_id, second.command_id);
    let pending = notices::load_session_notices_from(&connection, "session-1").unwrap();
    assert_eq!(pending.len(), 2);
    assert_eq!(pending[0].text, "Restart failed: nope");
    assert_eq!(
        notices::load_all_session_notices_from(&connection)
            .unwrap()
            .len(),
        3
    );

    let tx = connection.transaction().unwrap();
    notices::delete_session_notice_with(&tx, &first.command_id).unwrap();
    notices::delete_session_notice_with(&tx, "action-notice-missing").unwrap();
    tx.commit().unwrap();
    assert_eq!(
        notices::load_session_notices_from(&connection, "session-1")
            .unwrap()
            .len(),
        1
    );

    connection
        .execute("DELETE FROM sessions WHERE session_id = 'session-1'", [])
        .unwrap();
    assert!(
        notices::load_session_notices_from(&connection, "session-1")
            .unwrap()
            .is_empty()
    );
    assert_eq!(
        notices::load_all_session_notices_from(&connection)
            .unwrap()
            .len(),
        1
    );
}

#[test]
fn projection_page_advances_the_frontier_only_when_the_whole_page_commits() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    // The second event breaks the chain only after the first has written
    // its rows, so the page has to unwind work it already did.
    let interrupted = apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &agent_message_mutation(1),
        )?;
        page.apply(
            3,
            &event_digest(1),
            &event_digest(3),
            &agent_message_mutation(3),
        )
    })
    .unwrap_err();
    assert!(
        interrupted.to_string().contains("expected ordinal 2"),
        "unexpected page failure: {interrupted:#}"
    );

    // The relay retains everything past the last acknowledgement, so an
    // interrupted page must leave the durable frontier where it was.
    let rolled_back = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(rolled_back.applied_event_ordinal, 0);
    assert_eq!(rolled_back.applied_event_digest, RELAY_EVENT_GENESIS_DIGEST);
    assert!(rolled_back.transcript.is_empty());
    assert_eq!(rolled_back.last_activity_at_ms(), None);

    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &agent_message_mutation(1),
        )?;
        page.apply(
            2,
            &event_digest(1),
            &event_digest(2),
            &agent_message_mutation(2),
        )
    })
    .unwrap();

    let committed = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(committed.applied_event_ordinal, 2);
    assert_eq!(committed.applied_event_digest, event_digest(2));
    assert_eq!(
        committed
            .transcript
            .iter()
            .map(|item| item.stable_id.clone())
            .collect::<Vec<_>>(),
        vec!["item-1".to_owned(), "item-2".to_owned()]
    );
    assert_eq!(committed.last_activity_at_ms(), Some(1_002));
}

#[test]
fn projection_page_coalesces_repeated_item_updates_to_the_final_value() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    let first = agent_message_mutation(1);
    let mut second = agent_message_mutation(2);
    let TranscriptMutation::Upsert(second_item) = &mut second.transcript[0] else {
        unreachable!();
    };
    second_item.stable_id = "item-1".into();
    second_item.position = 1;
    second_item.created_at_ms = 1_001;
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(1, RELAY_EVENT_GENESIS_DIGEST, &event_digest(1), &first)?;
        page.apply(2, &event_digest(1), &event_digest(2), &second)
    })
    .unwrap();

    let committed = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(committed.applied_event_ordinal, 2);
    assert_eq!(committed.transcript.len(), 1);
    assert_eq!(committed.transcript[0].stable_id, "item-1");
    assert_eq!(
        committed.transcript[0].latest_content_event_ordinal,
        Some(2)
    );
    let TranscriptBody::Agent { chunks, .. } = &committed.transcript[0].body else {
        panic!("coalesced item stayed an agent message");
    };
    assert_eq!(chunks[0]["content"]["text"], "event 2");
    assert_eq!(committed.last_activity_at_ms(), Some(1_002));
}

#[test]
fn projection_page_preserves_remove_then_reinsert_identity_boundary() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    apply_projection_event_test(
        &database,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &agent_message_mutation(1),
    )
    .unwrap();

    let removed = MaterializedSessionMutation {
        transcript: vec![TranscriptMutation::Remove {
            stable_id: "item-1".into(),
        }],
        ..MaterializedSessionMutation::default()
    };
    let mut reinserted = agent_message_mutation(3);
    let TranscriptMutation::Upsert(reinserted_item) = &mut reinserted.transcript[0] else {
        unreachable!();
    };
    reinserted_item.stable_id = "item-1".into();
    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(2, &event_digest(1), &event_digest(2), &removed)?;
        page.apply(3, &event_digest(2), &event_digest(3), &reinserted)
    })
    .unwrap();

    let committed = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(committed.applied_event_ordinal, 3);
    assert_eq!(committed.transcript.len(), 1);
    assert_eq!(committed.transcript[0].stable_id, "item-1");
    assert_eq!(committed.transcript[0].position, 3);
    assert_eq!(committed.transcript[0].created_at_ms, 1_003);
}

/// The process caches which databases it has migrated. A database that is
/// gone and recreated under the same path must still be migrated.
#[test]
fn reopening_a_recreated_database_migrates_it_again() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    for suffix in ["", "-wal", "-shm"] {
        let sidecar = directory.path().join(format!("hel.sqlite3{suffix}"));
        if sidecar.exists() {
            fs::remove_file(&sidecar).unwrap();
        }
    }

    save_session_to(&database, &session("session-2", "project-1")).unwrap();
    let state = load_state_from(&database).unwrap();
    assert!(state.sessions.contains_key("session-2"));
    assert!(!state.sessions.contains_key("session-1"));
}

/// Catch-up throughput: one durable commit per page instead of one per
/// event. Ignored by default because it measures wall-clock time.
#[test]
#[ignore = "timing benchmark; run with --ignored --nocapture"]
fn projection_page_apply_outruns_per_event_apply() {
    const EVENTS: u64 = 2_000;
    let directory = tempfile::tempdir().unwrap();

    let per_event_database = directory.path().join("per-event/hel.sqlite3");
    save_session_to(&per_event_database, &session("session-1", "project-1")).unwrap();
    let started = std::time::Instant::now();
    for ordinal in 1..=EVENTS {
        apply_projection_event_test(
            &per_event_database,
            "session-1",
            ordinal,
            &event_digest(ordinal - 1),
            &event_digest(ordinal),
            &agent_message_mutation(ordinal),
        )
        .unwrap();
    }
    let per_event = started.elapsed();

    let per_page_database = directory.path().join("per-page/hel.sqlite3");
    save_session_to(&per_page_database, &session("session-1", "project-1")).unwrap();
    let started = std::time::Instant::now();
    apply_projection_page_test(&per_page_database, "session-1", |page| {
        for ordinal in 1..=EVENTS {
            page.apply(
                ordinal,
                &event_digest(ordinal - 1),
                &event_digest(ordinal),
                &agent_message_mutation(ordinal),
            )?;
        }
        Ok(())
    })
    .unwrap();
    let per_page = started.elapsed();

    println!("{EVENTS} events per-event: {per_event:?}, one page: {per_page:?}");
    assert_eq!(
        load_materialized_session_from(&per_page_database, "session-1")
            .unwrap()
            .unwrap()
            .applied_event_ordinal,
        EVENTS
    );
    assert!(
        per_page < per_event,
        "one page took {per_page:?} against {per_event:?} per event"
    );
}

#[test]
fn deleting_an_operational_session_removes_its_prompts_and_keeps_its_context() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut state = State::default();
    let record = session("session-1", "project-1");
    state.sessions.insert(record.id.clone(), record);
    save_state_to(&database, &state).unwrap();
    let connection = open(&database).unwrap();
    connection
        .execute(
            "INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                 VALUES ('session-1', 8, '2026-08-12T02:00:00Z', 'remember this')",
            [],
        )
        .unwrap();

    super::sessions::delete_session_from(&database, "session-1").unwrap();
    state.sessions.clear();
    save_state_to(&database, &state).unwrap();

    let count = |sql: &str| -> i64 { connection.query_row(sql, [], |row| row.get(0)).unwrap() };
    assert_eq!(
        count("SELECT count(*) FROM prompt_history WHERE session_id = 'session-1'"),
        0,
        "a destroyed session's prompts leave the history"
    );
    assert_eq!(
        count("SELECT count(*) FROM session_contexts WHERE session_id = 'session-1'"),
        1
    );
}

#[test]
fn context_rejects_reassigning_a_session_to_another_project() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let mut state = State::default();
    state
        .sessions
        .insert("session-1".into(), session("session-1", "project-1"));
    save_state_to(&database, &state).unwrap();
    state.sessions.get_mut("session-1").unwrap().bundle_id = "project-2".into();

    assert!(
        save_state_to(&database, &state)
            .unwrap_err()
            .to_string()
            .contains("already associated")
    );
}

#[test]
fn history_search_scopes_by_project_session_and_all_projects() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    live_sessions(
        &database,
        &[
            ("session-1", "project-1"),
            ("session-2", "project-1"),
            ("session-3", "project-2"),
        ],
    );
    for (session, bundle, sequence, text) in [
        ("session-1", "project-1", 1, "fix parser"),
        ("session-2", "project-1", 1, "fix renderer"),
        ("session-3", "project-2", 1, "fix database"),
        ("session-1", "project-1", 2, "fix parser"),
    ] {
        record_prompt_to(
            &database,
            session,
            bundle,
            sequence,
            Some("2026-08-12T00:00:00Z"),
            text,
        )
        .unwrap();
    }

    let project = search_prompts_from(
        &database,
        "session-1",
        "project-1",
        HistoryScope::Project,
        "FIX",
    )
    .unwrap();
    assert_eq!(
        project
            .iter()
            .map(|entry| entry.text.as_str())
            .collect::<Vec<_>>(),
        ["fix parser", "fix renderer"]
    );
    let session = search_prompts_from(
        &database,
        "session-1",
        "project-1",
        HistoryScope::Session,
        "parser",
    )
    .unwrap();
    assert_eq!(session.len(), 1, "duplicate prompt text is suppressed");
    let all = search_prompts_from(
        &database,
        "session-1",
        "project-1",
        HistoryScope::All,
        "database",
    )
    .unwrap();
    assert_eq!(all[0].session_id, "session-3");
}

#[test]
fn wider_history_scopes_list_smaller_scopes_first_and_dedupe_at_the_smallest() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    live_sessions(
        &database,
        &[
            ("session-1", "project-1"),
            ("session-2", "project-1"),
            ("session-3", "project-2"),
        ],
    );
    // Oldest to newest. Date order alone would put "alpha elsewhere" and
    // "alpha project" ahead of this session's older prompt.
    for (ordinal, (session, bundle, text)) in [
        ("session-1", "project-1", "alpha session old"),
        ("session-2", "project-1", "alpha project"),
        ("session-3", "project-2", "alpha elsewhere"),
        ("session-2", "project-1", "alpha session old"),
        ("session-1", "project-1", "alpha session new"),
    ]
    .into_iter()
    .enumerate()
    {
        record_prompt_to(
            &database,
            session,
            bundle,
            ordinal as u64,
            Some("2026-08-12T00:00:00Z"),
            text,
        )
        .unwrap();
    }
    let search = |scope, query: &str| {
        search_prompts_from(&database, "session-1", "project-1", scope, query)
            .unwrap()
            .into_iter()
            .map(|entry| entry.text)
            .collect::<Vec<_>>()
    };
    let texts = |scope| search(scope, "alpha");
    let texts_for = |query: &str| search(HistoryScope::All, query);

    assert_eq!(
        texts(HistoryScope::All),
        [
            "alpha session new",
            "alpha session old",
            "alpha project",
            "alpha elsewhere"
        ]
    );
    assert_eq!(
        texts(HistoryScope::Project),
        ["alpha session new", "alpha session old", "alpha project"]
    );
    assert_eq!(
        texts(HistoryScope::Session),
        ["alpha session new", "alpha session old"]
    );

    // Paging two at a time from each `next` cursor yields the same sequence,
    // with no gaps and no repeats, including across tier boundaries, even
    // when an unseen prompt is sent again while the search is open.
    let expected = texts(HistoryScope::All);
    let mut paged = Vec::new();
    let mut after = None;
    let mut resent = false;
    loop {
        let page = search_prompt_page_from(
            &database,
            "session-1",
            "project-1",
            HistoryScope::All,
            "alpha",
            after,
            2,
        )
        .unwrap();
        assert!(page.entries.len() <= 2);
        paged.extend(page.entries.into_iter().map(|entry| entry.text));
        if !resent {
            // Hard-won: 8e9b542d5: a text resent between pages moved past the cursor and was never listed
            record_prompt_to(
                &database,
                "session-1",
                "project-1",
                50,
                Some("2026-08-12T00:00:00Z"),
                "alpha elsewhere",
            )
            .unwrap();
            resent = true;
        }
        match page.next {
            Some(next) => after = Some(next),
            None => break,
        }
    }
    assert_eq!(paged, expected);

    assert!(
        texts_for("al").is_empty(),
        "too short for the trigram index"
    );
    assert!(texts_for("say \"alpha\"").is_empty());
}

#[test]
fn abandoned_prompts_are_searchable_in_session_and_project_history() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    live_sessions(
        &database,
        &[("session-1", "project-1"), ("session-2", "project-1")],
    );
    record_prompt_text_to(
        &database,
        "session-1",
        "project-1",
        None,
        "unfinished draft",
    )
    .unwrap();
    record_prompt_to(
        &database,
        "session-2",
        "project-1",
        1,
        Some("2026-08-12T00:00:00Z"),
        "another session prompt",
    )
    .unwrap();

    let connection = open_reader(&database).unwrap();
    let ordinal: Option<i64> = connection
        .query_row(
            "SELECT event_ordinal FROM prompt_history WHERE session_id = 'session-1'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(ordinal, None);
    drop(connection);

    let session = search_prompts_from(
        &database,
        "session-1",
        "project-1",
        HistoryScope::Session,
        "unfinished",
    )
    .unwrap();
    assert_eq!(session.len(), 1);
    assert_eq!(session[0].text, "unfinished draft");

    let project = search_prompts_from(
        &database,
        "session-1",
        "project-1",
        HistoryScope::Project,
        "prompt",
    )
    .unwrap();
    assert_eq!(
        project
            .iter()
            .map(|entry| entry.text.as_str())
            .collect::<Vec<_>>(),
        ["another session prompt"]
    );
    let project_abandoned = search_prompts_from(
        &database,
        "session-1",
        "project-1",
        HistoryScope::Project,
        "unfinished",
    )
    .unwrap();
    assert_eq!(project_abandoned[0].session_id, "session-1");
}

#[test]
fn abandoned_prompt_deduplication_uses_the_latest_row_and_keeps_delivered_dedupe() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    live_sessions(
        &database,
        &[
            ("session-1", "project-1"),
            ("session-2", "project-1"),
            ("session-3", "project-1"),
        ],
    );
    // Hard-won: 9d9cc05e2: a retried command recorded its prompt again and moved it to the front
    for (command_id, text) in [("cmd-1", "first"), ("cmd-2", "second"), ("cmd-1", "first")] {
        record_user_prompt_to(&database, "session-3", command_id, text).unwrap();
    }
    assert_eq!(
        session_prompts_from(&database, "session-3")
            .unwrap()
            .into_iter()
            .map(|entry| entry.text)
            .collect::<Vec<_>>(),
        ["second", "first"],
        "the retry is the same prompt, not a newer one"
    );
    record_prompt_to(
        &database,
        "session-1",
        "project-1",
        7,
        Some("2026-08-12T00:00:00Z"),
        "submitted prompt",
    )
    .unwrap();
    record_prompt_text_to(
        &database,
        "session-1",
        "project-1",
        None,
        "submitted prompt",
    )
    .unwrap();
    record_prompt_text_to(
        &database,
        "session-1",
        "project-1",
        None,
        "unfinished draft",
    )
    .unwrap();
    record_prompt_text_to(
        &database,
        "session-1",
        "project-1",
        None,
        "unfinished draft",
    )
    .unwrap();
    // The delivered prompt's ordinal remains its idempotency key after the
    // nullable-ordinal migration.
    record_prompt_to(
        &database,
        "session-1",
        "project-1",
        7,
        Some("2026-08-12T00:00:00Z"),
        "submitted prompt",
    )
    .unwrap();

    let connection = open_reader(&database).unwrap();
    let rows: Vec<(Option<i64>, String)> = connection
        .prepare(
            "SELECT event_ordinal, text FROM prompt_history
             WHERE session_id = 'session-1' ORDER BY history_id",
        )
        .unwrap()
        .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
        .unwrap()
        .collect::<rusqlite::Result<_>>()
        .unwrap();
    assert_eq!(
        rows,
        vec![
            (Some(7), "submitted prompt".into()),
            (None, "unfinished draft".into()),
        ]
    );

    record_prompt_text_to(&database, "session-2", "project-1", None, " \n\t ").unwrap();
    assert!(
        session_prompts_from(&database, "session-2")
            .unwrap()
            .is_empty()
    );
}

#[test]
fn rebinding_a_session_moves_its_prompt_history_to_the_new_bundle() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    live_sessions(&database, &[("session-1", "project-1")]);
    record_prompt_to(
        &database,
        "session-1",
        "project-1",
        1,
        Some("2026-08-12T00:00:00Z"),
        "fix parser",
    )
    .unwrap();

    rebind_session_bundle_to(&database, "session-1", "project-2").unwrap();

    assert!(
        search_prompts_from(
            &database,
            "other-session",
            "project-1",
            HistoryScope::Project,
            "fix"
        )
        .unwrap()
        .is_empty()
    );
    assert_eq!(
        search_prompts_from(
            &database,
            "session-1",
            "project-2",
            HistoryScope::Project,
            "fix"
        )
        .unwrap()
        .len(),
        1
    );
    assert_eq!(
        search_prompts_from(
            &database,
            "session-1",
            "project-1",
            HistoryScope::Project,
            "fix"
        )
        .unwrap()
        .len(),
        1,
        "the old worker ID follows its own rebound context"
    );
    // Recording under the new bundle now succeeds where it would have been
    // refused as a bundle mismatch.
    record_prompt_to(
        &database,
        "session-1",
        "project-2",
        2,
        Some("2026-08-12T00:01:00Z"),
        "fix renderer",
    )
    .unwrap();
}

#[test]
fn independent_session_writes_preserve_both_updates() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    save_session_to(&database, &session("session-2", "project-2")).unwrap();

    let first_database = database.clone();
    let first = std::thread::spawn(move || {
        let mut record = session("session-1", "project-1");
        record.session_title_override = Some("first changed".into());
        save_session_to(&first_database, &record).unwrap();
    });
    let second_database = database.clone();
    let second = std::thread::spawn(move || {
        let mut record = session("session-2", "project-2");
        record.session_title_override = Some("second changed".into());
        save_session_to(&second_database, &record).unwrap();
    });
    first.join().unwrap();
    second.join().unwrap();

    let state = load_state_from(&database).unwrap();
    assert_eq!(
        state.sessions["session-1"]
            .session_title_override
            .as_deref(),
        Some("first changed")
    );
    assert_eq!(
        state.sessions["session-2"]
            .session_title_override
            .as_deref(),
        Some("second changed")
    );
}

fn workspace_pane_size_row_count(path: &Path, workspace_id: &str) -> i64 {
    Connection::open(path)
        .unwrap()
        .query_row(
            "SELECT count(*) FROM workspace_pane_sizes WHERE workspace_id = ?1",
            [workspace_id],
            |row| row.get(0),
        )
        .unwrap()
}

#[test]
fn workspace_pane_sizes_round_trip_after_reopening_the_database() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Roundtrip").unwrap();
    let sizes = PaneSizes {
        sessions: PaneSize::Maximized,
        targets: PaneSize::Minimized,
        quota: PaneSize::Standard,
    };

    save_workspace_pane_sizes_to(&database, &workspace.id, sizes).unwrap();
    drop(open(&database).unwrap());
    forget_verified_schema(&database);

    assert_eq!(
        load_workspace_pane_sizes_from(&database, &workspace.id).unwrap(),
        sizes
    );
}

#[test]
fn workspace_pane_sizes_are_isolated_between_workspaces() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let first = create_workspace_at(&database, "First").unwrap();
    let second = create_workspace_at(&database, "Second").unwrap();
    let first_sizes = PaneSizes {
        sessions: PaneSize::Minimized,
        targets: PaneSize::Maximized,
        quota: PaneSize::Standard,
    };
    let second_sizes = PaneSizes {
        sessions: PaneSize::Standard,
        targets: PaneSize::Minimized,
        quota: PaneSize::Maximized,
    };

    save_workspace_pane_sizes_to(&database, &first.id, first_sizes).unwrap();
    save_workspace_pane_sizes_to(&database, &second.id, second_sizes).unwrap();

    assert_eq!(
        load_workspace_pane_sizes_from(&database, &first.id).unwrap(),
        first_sizes
    );
    assert_eq!(
        load_workspace_pane_sizes_from(&database, &second.id).unwrap(),
        second_sizes
    );
}

#[test]
fn workspace_pane_sizes_survive_rename_and_cascade_through_both_deletions() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let renamed = create_workspace_at(&database, "Before").unwrap();
    let sizes = PaneSizes {
        sessions: PaneSize::Standard,
        targets: PaneSize::Maximized,
        quota: PaneSize::Minimized,
    };
    save_workspace_pane_sizes_to(&database, &renamed.id, sizes).unwrap();

    rename_workspace_at(&database, &renamed.id, "After").unwrap();
    assert_eq!(
        load_workspace_pane_sizes_from(&database, &renamed.id).unwrap(),
        sizes,
        "renaming changes the display name, not the stable settings owner"
    );
    delete_workspace_at(&database, &renamed.id).unwrap();
    assert_eq!(workspace_pane_size_row_count(&database, &renamed.id), 0);

    let force_deleted = create_workspace_at(&database, "Force").unwrap();
    save_workspace_pane_sizes_to(
        &database,
        &force_deleted.id,
        PaneSizes {
            sessions: PaneSize::Minimized,
            targets: PaneSize::Standard,
            quota: PaneSize::Standard,
        },
    )
    .unwrap();
    close_workspace_at(&database, &force_deleted.id).unwrap();
    assert_eq!(
        workspace_pane_size_row_count(&database, &force_deleted.id),
        0
    );
}

#[test]
fn invalid_pane_size_save_preserves_the_previous_row_and_unknown_workspaces_fail() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Validated").unwrap();
    let previous = PaneSizes {
        sessions: PaneSize::Maximized,
        targets: PaneSize::Minimized,
        quota: PaneSize::Standard,
    };
    save_workspace_pane_sizes_to(&database, &workspace.id, previous).unwrap();

    let invalid = PaneSizes {
        sessions: PaneSize::Maximized,
        targets: PaneSize::Maximized,
        quota: PaneSize::Standard,
    };
    assert!(save_workspace_pane_sizes_to(&database, &workspace.id, invalid).is_err());
    assert_eq!(
        load_workspace_pane_sizes_from(&database, &workspace.id).unwrap(),
        previous
    );
    assert!(load_workspace_pane_sizes_from(&database, "missing-workspace").is_err());
    assert!(save_workspace_pane_sizes_to(&database, "missing-workspace", previous).is_err());
}

#[test]
fn malformed_persisted_pane_size_is_reported_on_read() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Malformed").unwrap();
    save_workspace_pane_sizes_to(
        &database,
        &workspace.id,
        PaneSizes {
            sessions: PaneSize::Standard,
            targets: PaneSize::Minimized,
            quota: PaneSize::Standard,
        },
    )
    .unwrap();

    let connection = Connection::open(&database).unwrap();
    connection
        .execute_batch("PRAGMA ignore_check_constraints = ON;")
        .unwrap();
    connection
        .execute(
            "UPDATE workspace_pane_sizes SET sessions = 'corrupt' WHERE workspace_id = ?1",
            [&workspace.id],
        )
        .unwrap();
    connection
        .execute_batch("PRAGMA ignore_check_constraints = OFF;")
        .unwrap();

    let error = load_workspace_pane_sizes_from(&database, &workspace.id).unwrap_err();
    assert!(error.to_string().contains("unknown pane size"), "{error:#}");
}

fn workspace_layout_row_count(path: &Path, workspace_id: &str) -> i64 {
    Connection::open(path)
        .unwrap()
        .query_row(
            "SELECT count(*) FROM workspace_layouts WHERE workspace_id = ?1",
            [workspace_id],
            |row| row.get(0),
        )
        .unwrap()
}

fn split_layout(first_session: &str, second_session: &str) -> ConversationLayout {
    use mj_core::workspace::{LayoutNode, SplitAxis};
    ConversationLayout {
        browse: None,
        pins: Default::default(),
        root: LayoutNode::Split {
            axis: SplitAxis::Horizontal,
            ratio: 0.6,
            first: Box::new(LayoutNode::Pane { id: 1 }),
            second: Box::new(LayoutNode::Pane { id: 2 }),
        },
        focus: 2,
        sessions: BTreeMap::from([
            (1, first_session.to_owned()),
            (2, second_session.to_owned()),
        ]),
    }
}

#[test]
fn workspace_layout_round_trips_after_reopening_the_database() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Roundtrip").unwrap();
    let mut layout = split_layout("session-1", "session-2");
    layout.browse = Some(2);
    layout.pins.insert("session-1".into(), 5);

    save_workspace_layout_to(&database, &workspace.id, &layout).unwrap();
    drop(open(&database).unwrap());
    forget_verified_schema(&database);

    assert_eq!(
        load_workspace_layout_from(&database, &workspace.id).unwrap(),
        layout
    );
}

#[test]
fn workspace_layouts_are_isolated_between_workspaces() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let first = create_workspace_at(&database, "First").unwrap();
    let second = create_workspace_at(&database, "Second").unwrap();
    let first_layout = split_layout("session-1", "session-2");
    let second_layout = ConversationLayout {
        browse: None,
        pins: Default::default(),
        focus: 1,
        sessions: BTreeMap::from([(1, "session-3".to_owned())]),
        ..ConversationLayout::default()
    };

    save_workspace_layout_to(&database, &first.id, &first_layout).unwrap();
    save_workspace_layout_to(&database, &second.id, &second_layout).unwrap();

    assert_eq!(
        load_workspace_layout_from(&database, &first.id).unwrap(),
        first_layout
    );
    assert_eq!(
        load_workspace_layout_from(&database, &second.id).unwrap(),
        second_layout
    );
}

#[test]
fn workspace_layouts_cascade_through_workspace_removal() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let deleted = create_workspace_at(&database, "Deleted").unwrap();
    save_workspace_layout_to(&database, &deleted.id, &split_layout("a", "b")).unwrap();
    delete_workspace_at(&database, &deleted.id).unwrap();
    assert_eq!(workspace_layout_row_count(&database, &deleted.id), 0);

    let force_deleted = create_workspace_at(&database, "Force").unwrap();
    save_workspace_layout_to(&database, &force_deleted.id, &split_layout("c", "d")).unwrap();
    close_workspace_at(&database, &force_deleted.id).unwrap();
    assert_eq!(workspace_layout_row_count(&database, &force_deleted.id), 0);
}

#[test]
fn invalid_layout_save_preserves_the_previous_row_and_unknown_workspaces_fail() {
    use mj_core::workspace::LayoutNode;
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Validated").unwrap();
    let previous = split_layout("session-1", "session-2");
    save_workspace_layout_to(&database, &workspace.id, &previous).unwrap();

    let mut invalid = previous.clone();
    invalid.root = LayoutNode::Pane { id: 1 };
    assert!(
        save_workspace_layout_to(&database, &workspace.id, &invalid).is_err(),
        "a session recorded for a pane outside the tree must be refused"
    );
    assert_eq!(
        load_workspace_layout_from(&database, &workspace.id).unwrap(),
        previous
    );
    assert!(load_workspace_layout_from(&database, "missing-workspace").is_err());
    assert!(save_workspace_layout_to(&database, "missing-workspace", &previous).is_err());
}

#[test]
fn malformed_persisted_layout_is_reported_on_read() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Malformed").unwrap();
    save_workspace_layout_to(&database, &workspace.id, &split_layout("a", "b")).unwrap();

    Connection::open(&database)
        .unwrap()
        .execute(
            "UPDATE workspace_layouts SET layout = '{\"root\":{\"kind\":\"pane\",\"id\":1},\
             \"focus\":9,\"sessions\":{}}' WHERE workspace_id = ?1",
            [&workspace.id],
        )
        .unwrap();

    let error = load_workspace_layout_from(&database, &workspace.id).unwrap_err();
    assert!(error.to_string().contains("focused pane 9"), "{error:#}");
}

#[test]
fn workspace_crud_preserves_history_and_blocks_active_sessions_and_drafts() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "  Bifrost  ").unwrap();
    assert_eq!(workspace.name, "Bifrost");
    assert!(create_workspace_at(&database, "bIFROST").is_err());

    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    assign_new_session_workspace_at(&database, "session-1", &workspace.id).unwrap();
    let materialized = materialized_session("session-1");
    save_materialized_session_to(&database, &materialized).unwrap();
    record_prompt_to(
        &database,
        "session-1",
        "project-1",
        1,
        Some("2026-09-03T00:00:00Z"),
        "remember this prompt",
    )
    .unwrap();
    assert!(assign_new_session_workspace_at(&database, "session-1", DEFAULT_WORKSPACE_ID).is_err());
    assert_eq!(list_workspaces_from(&database).unwrap()[0].session_count, 0);

    delete_workspace_at(&database, &workspace.id).unwrap();
    let preserved = load_state_from(&database).unwrap();
    assert_eq!(preserved.sessions["session-1"].workspace_id, workspace.id);
    assert_eq!(
        preserved.sessions["session-1"].checkpoint,
        session("session-1", "project-1").checkpoint
    );
    assert_eq!(
        load_materialized_session_from(&database, "session-1")
            .unwrap()
            .unwrap(),
        materialized
    );
    assert_eq!(
        search_prompts_from(
            &database,
            "session-1",
            "project-1",
            HistoryScope::Session,
            "remember this prompt",
        )
        .unwrap()
        .len(),
        1
    );

    let active_workspace = create_workspace_at(&database, "Active").unwrap();
    let mut active = session("session-active", "project-1");
    active.workspace_id = active_workspace.id.clone();
    active.state = SessionState::Running;
    save_session_to(&database, &active).unwrap();
    let error = delete_workspace_at(&database, &active_workspace.id).unwrap_err();
    assert!(
        error.to_string().contains("1 active sessions, 0 drafts"),
        "{error:#}"
    );

    let draft_workspace = create_workspace_at(&database, "Drafts").unwrap();
    seed_legacy_detached_draft(
        &database,
        &draft_workspace.id,
        None,
        "terminal",
        Some(42),
        "unfinished",
    )
    .unwrap();
    let error = delete_workspace_at(&database, &draft_workspace.id).unwrap_err();
    assert!(
        error.to_string().contains("0 active sessions, 1 drafts"),
        "{error:#}"
    );

    let empty = create_workspace_at(&database, "Empty").unwrap();
    rename_workspace_at(&database, &empty.id, "Renamed").unwrap();
    delete_workspace_at(&database, &empty.id).unwrap();
    assert!(
        list_workspaces_from(&database)
            .unwrap()
            .iter()
            .all(|candidate| candidate.id != empty.id)
    );
}

#[test]
fn close_workspace_drops_drafts_and_preserves_stopped_histories() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Force").unwrap();

    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    assign_new_session_workspace_at(&database, "session-1", &workspace.id).unwrap();
    let materialized = materialized_session("session-1");
    save_materialized_session_to(&database, &materialized).unwrap();
    record_prompt_to(
        &database,
        "session-1",
        "project-1",
        1,
        Some("2026-09-03T00:00:00Z"),
        "remember this prompt",
    )
    .unwrap();
    seed_legacy_detached_draft(
        &database,
        &workspace.id,
        None,
        "terminal",
        Some(42),
        "unfinished",
    )
    .unwrap();

    close_workspace_at(&database, &workspace.id).unwrap();

    assert!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .is_empty()
    );
    let preserved = load_state_from(&database).unwrap();
    assert_eq!(preserved.sessions["session-1"].workspace_id, workspace.id);
    assert_eq!(
        preserved.sessions["session-1"].checkpoint,
        session("session-1", "project-1").checkpoint
    );
    assert_eq!(
        load_materialized_session_from(&database, "session-1")
            .unwrap()
            .unwrap(),
        materialized
    );
    assert_eq!(
        search_prompts_from(
            &database,
            "session-1",
            "project-1",
            HistoryScope::Session,
            "remember this prompt",
        )
        .unwrap()
        .len(),
        1
    );
    assert!(
        list_workspaces_from(&database)
            .unwrap()
            .iter()
            .all(|candidate| candidate.id != workspace.id)
    );
}

#[test]
fn close_workspace_refuses_remaining_active_sessions() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Active").unwrap();
    let mut active = session("session-active", "project-1");
    active.workspace_id = workspace.id.clone();
    active.state = SessionState::Running;
    save_session_to(&database, &active).unwrap();
    seed_legacy_detached_draft(
        &database,
        &workspace.id,
        None,
        "terminal",
        Some(42),
        "unfinished",
    )
    .unwrap();

    let error = close_workspace_at(&database, &workspace.id).unwrap_err();
    assert!(
        error.to_string().contains("1 active sessions remain"),
        "{error:#}"
    );
    assert_eq!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .len(),
        1,
        "a refused deletion must not drop the workspace's drafts"
    );
}

#[test]
fn only_resumable_sessions_can_move_to_a_new_workspace() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let source = create_workspace_at(&database, "Source").unwrap();
    let destination = create_workspace_at(&database, "Destination").unwrap();
    let mut stopped = session("session-stopped", "project-1");
    stopped.workspace_id = source.id.clone();
    save_session_to(&database, &stopped).unwrap();
    save_terminal_draft_in(
        &mut open(&database).unwrap(),
        &stopped.id,
        "terminal-a",
        1234,
        1,
        &DetachedSessionDraft {
            text: "kept across resume placement".into(),
            inherited_input: None,
            retired_drafts: Vec::new(),
        },
    )
    .unwrap();
    let draft_id = list_detached_drafts_at(&database, &source.id).unwrap()[0]
        .id
        .clone();

    reassign_resumable_session_workspace_at(&database, &stopped.id, &destination.id).unwrap();
    assert_eq!(
        workspace_for_session_at(&database, &stopped.id).unwrap(),
        Some(destination.id.clone())
    );
    let moved_drafts = list_detached_drafts_at(&database, &destination.id).unwrap();
    assert_eq!(moved_drafts.len(), 1);
    assert_eq!(moved_drafts[0].id, draft_id);
    assert!(
        list_detached_drafts_at(&database, &source.id)
            .unwrap()
            .is_empty()
    );
    reassign_resumable_session_workspace_at(&database, &stopped.id, &destination.id).unwrap();

    let mut running = session("session-running", "project-1");
    running.workspace_id = source.id;
    running.state = SessionState::Running;
    save_session_to(&database, &running).unwrap();
    assert!(
        reassign_resumable_session_workspace_at(&database, &running.id, &destination.id).is_err()
    );
    assert!(
        reassign_resumable_session_workspace_at(&database, &stopped.id, "missing-workspace")
            .is_err()
    );
}

#[test]
fn assigning_new_session_workspace_moves_managed_terminal_draft() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let destination = create_workspace_at(&database, "Assigned").unwrap();
    let record = session("session-assigned", "project-1");
    save_session_to(&database, &record).unwrap();
    save_terminal_draft_in(
        &mut open(&database).unwrap(),
        &record.id,
        "terminal-a",
        1234,
        1,
        &DetachedSessionDraft {
            text: "keep across initial placement".into(),
            inherited_input: None,
            retired_drafts: Vec::new(),
        },
    )
    .unwrap();
    let draft_id = list_detached_drafts_at(&database, DEFAULT_WORKSPACE_ID).unwrap()[0]
        .id
        .clone();

    assign_new_session_workspace_at(&database, &record.id, &destination.id).unwrap();

    let drafts = list_detached_drafts_at(&database, &destination.id).unwrap();
    assert_eq!(drafts.len(), 1);
    assert_eq!(drafts[0].id, draft_id);
    assert!(
        list_detached_drafts_at(&database, DEFAULT_WORKSPACE_ID)
            .unwrap()
            .is_empty()
    );
}

#[test]
fn a_running_session_and_its_sub_agent_change_workspace_together() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let source = create_workspace_at(&database, "Source").unwrap();
    let destination = create_workspace_at(&database, "Destination").unwrap();
    let mut parent = session("session-parent", "project-1");
    parent.workspace_id = source.id.clone();
    parent.state = SessionState::Running;
    let mut child = session("session-child", "project-1");
    child.workspace_id = source.id.clone();
    child.state = SessionState::Running;
    save_session_to(&database, &parent).unwrap();
    save_session_to(&database, &child).unwrap();

    let ids = vec![parent.id.clone(), child.id.clone()];
    set_sessions_workspace_at(&database, &ids, &destination.id).unwrap();
    for id in &ids {
        assert_eq!(
            workspace_for_session_at(&database, id).unwrap(),
            Some(destination.id.clone())
        );
    }

    // A missing destination or session changes nothing.
    assert!(set_sessions_workspace_at(&database, &ids, "missing-workspace").is_err());
    let with_missing = vec![parent.id.clone(), "no-such-session".to_owned()];
    assert!(set_sessions_workspace_at(&database, &with_missing, &source.id).is_err());
    assert_eq!(
        workspace_for_session_at(&database, &parent.id).unwrap(),
        Some(destination.id)
    );
}

#[test]
fn setup_workspace_creation_returns_the_concurrent_name_winner() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    list_workspaces_from(&database).unwrap();
    let barrier = std::sync::Arc::new(std::sync::Barrier::new(2));
    let create = |name: &'static str| {
        let database = database.clone();
        let barrier = barrier.clone();
        std::thread::spawn(move || {
            barrier.wait();
            create_or_get_workspace_at(&database, name).unwrap()
        })
    };
    let first = create("  Bifrost  ");
    let second = create("bIFROST");
    let winner = first.join().unwrap();
    let follower = second.join().unwrap();

    assert_eq!(follower, winner);
    assert_eq!(list_workspaces_from(&database).unwrap(), vec![winner]);
}

#[test]
fn read_frontiers_are_independent_per_client_with_the_session_cursor_as_baseline() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Readers").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id = workspace.id.clone();
    save_session_to(&database, &record).unwrap();

    assert_eq!(
        client_read_frontier_at(&database, "client-a", &workspace.id, "session-1").unwrap(),
        7
    );
    assert_eq!(
        advance_client_read_frontier_at(&database, "client-a", &workspace.id, "session-1", 12,)
            .unwrap(),
        12
    );
    assert_eq!(
        client_read_frontier_at(&database, "client-b", &workspace.id, "session-1").unwrap(),
        7
    );
}

#[test]
fn detaching_retires_inherited_input_even_after_the_composer_is_cleared() {
    for current in ["", "an edited unfinished thought"] {
        let directory = tempfile::tempdir().unwrap();
        let database = directory.path().join("hel.sqlite3");
        let workspace = create_workspace_at(&database, "Drafts").unwrap();
        let mut record = session("session-1", "project-1");
        record.workspace_id = workspace.id.clone();
        record.draft_input = "/model g".into();
        save_session_to(&database, &record).unwrap();
        set_session_draft_input_at(&database, &record.id, &record.draft_input).unwrap();

        save_terminal_draft_in(
            &mut open(&database).unwrap(),
            &record.id,
            "tui-client-a",
            1234,
            1,
            &DetachedSessionDraft {
                text: current.into(),
                inherited_input: Some(record.draft_input.clone()),
                retired_drafts: Vec::new(),
            },
        )
        .unwrap();

        let reloaded = load_state_from(&database).unwrap();
        assert!(reloaded.sessions[&record.id].draft_input.is_empty());
        let drafts = list_detached_drafts_at(&database, &workspace.id).unwrap();
        if current.is_empty() {
            assert!(drafts.is_empty());
        } else {
            assert_eq!(drafts.len(), 1);
            assert_eq!(drafts[0].text, current);
            assert_eq!(drafts[0].source, "tui-client-a");
            assert_eq!(drafts[0].owner_pid, Some(1234));
            // Explicit recovery is still supported after retiring the seed.
            let recovered = read_detached_draft_at(&database, &drafts[0].id)
                .unwrap()
                .unwrap();
            assert_eq!(recovered.session_id, record.id);
            assert_eq!(recovered.text, current);
            assert!(
                load_state_from(&database).unwrap().sessions[&record.id]
                    .draft_input
                    .is_empty()
            );
        }
    }
}

#[test]
fn detaching_preserves_a_newer_recovery_and_rolls_back_when_saving_fails() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Drafts").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id = workspace.id.clone();
    record.draft_input = "newly recovered input".into();
    save_session_to(&database, &record).unwrap();
    set_session_draft_input_at(&database, &record.id, &record.draft_input).unwrap();
    let mut connection = open(&database).unwrap();

    save_terminal_draft_in(
        &mut connection,
        &record.id,
        "tui-client-a",
        1234,
        1,
        &DetachedSessionDraft {
            text: String::new(),
            inherited_input: Some("older inherited input".into()),
            retired_drafts: Vec::new(),
        },
    )
    .unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].draft_input,
        record.draft_input
    );

    let result = save_terminal_draft_in(
        &mut connection,
        &record.id,
        "failing-client",
        0,
        1,
        &DetachedSessionDraft {
            text: "must survive the failed save".into(),
            inherited_input: Some(record.draft_input.clone()),
            retired_drafts: Vec::new(),
        },
    );
    assert!(result.is_err());
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].draft_input,
        record.draft_input
    );
    assert!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .is_empty()
    );
}

// Hard-won: #1486: a moved composer must retire its inherited seed without a client workspace snapshot.
#[test]
fn a_moved_session_retires_its_inherited_seed_on_first_terminal_save() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let owner = create_workspace_at(&database, "Owner").unwrap();
    let previous = create_workspace_at(&database, "Previous").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id = owner.id.clone();
    save_session_to(&database, &record).unwrap();
    set_session_draft_input_at(&database, &record.id, "inherited input").unwrap();
    set_sessions_workspace_at(&database, std::slice::from_ref(&record.id), &previous.id).unwrap();

    for (revision, text) in [(1, ""), (2, "unsent after moving")] {
        save_terminal_draft_in(
            &mut open(&database).unwrap(),
            &record.id,
            "old-client",
            1234,
            revision,
            &DetachedSessionDraft {
                text: text.into(),
                inherited_input: Some("inherited input".into()),
                retired_drafts: Vec::new(),
            },
        )
        .unwrap();
        assert_eq!(
            load_state_from(&database).unwrap().sessions[&record.id].draft_input,
            ""
        );
    }
    let drafts = list_detached_drafts_at(&database, &previous.id).unwrap();
    assert_eq!(drafts.len(), 1);
    assert_eq!(drafts[0].text, "unsent after moving");
    assert!(
        list_detached_drafts_at(&database, &owner.id)
            .unwrap()
            .is_empty()
    );
}

// Hard-won: #1486: workspace snapshots could block inherited-seed retirement after a move.
#[test]
fn moving_session_keeps_terminal_draft_canonical_across_workspace_close_and_late_saves() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let source = create_workspace_at(&database, "Source").unwrap();
    let destination = create_workspace_at(&database, "Destination").unwrap();
    let mut record = session("session-moved", "project-1");
    record.workspace_id = source.id.clone();
    save_session_to(&database, &record).unwrap();

    let save = |revision, text: &str| {
        save_terminal_draft_in(
            &mut open(&database).unwrap(),
            &record.id,
            "terminal-a",
            1234,
            revision,
            &DetachedSessionDraft {
                text: text.into(),
                inherited_input: None,
                retired_drafts: Vec::new(),
            },
        )
    };
    save(1, "unchanged composer").unwrap();
    let draft_id = list_detached_drafts_at(&database, &source.id).unwrap()[0]
        .id
        .clone();

    set_sessions_workspace_at(&database, std::slice::from_ref(&record.id), &destination.id)
        .unwrap();
    let moved = list_detached_drafts_at(&database, &destination.id).unwrap();
    assert_eq!(moved.len(), 1);
    assert_eq!(moved[0].id, draft_id);
    assert_eq!(moved[0].text, "unchanged composer");
    close_workspace_at(&database, &source.id).unwrap();

    // A delayed old-workspace edit follows the session's canonical placement.
    save(2, "newer edit").unwrap();
    // A stale lower revision cannot restore the removed source placement.
    save(1, "old text").unwrap();
    save(3, "latest edit").unwrap();

    assert!(
        list_detached_drafts_at(&database, &source.id)
            .unwrap()
            .is_empty()
    );
    let latest = list_detached_drafts_at(&database, &destination.id).unwrap();
    assert_eq!(latest.len(), 1);
    assert_eq!(latest[0].id, draft_id);
    assert_eq!(latest[0].text, "latest edit");
    let connection = open(&database).unwrap();
    let (revision, workspace_id): (i64, String) = connection
        .query_row(
            "SELECT revision, workspace_id FROM detached_drafts WHERE draft_id = ?1",
            [&draft_id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .unwrap();
    assert_eq!(revision, 3);
    assert_eq!(workspace_id, destination.id);
}

#[test]
fn terminal_draft_revisions_keep_one_row_and_ignore_late_cleared_writes() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Drafts").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id = workspace.id.clone();
    record.draft_input = "adopt me".into();
    save_session_to(&database, &record).unwrap();

    let save = |revision, text: &str| {
        save_terminal_draft_in(
            &mut open(&database).unwrap(),
            &record.id,
            "terminal-a",
            1234,
            revision,
            &DetachedSessionDraft {
                text: text.into(),
                inherited_input: (revision == 1).then(|| "adopt me".into()),
                retired_drafts: Vec::new(),
            },
        )
    };
    save(1, "first draft").unwrap();
    let row_id = list_detached_drafts_at(&database, &workspace.id).unwrap()[0]
        .id
        .clone();
    save(2, "newer draft").unwrap();
    save(3, "").unwrap();
    save(2, "late nonempty draft").unwrap();

    assert!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .is_empty()
    );
    let connection = open(&database).unwrap();
    let (id, revision, text): (String, i64, String) = connection
        .query_row(
            "SELECT draft_id, revision, text FROM detached_drafts
              WHERE source='terminal-a' AND workspace_id=?1 AND session_id=?2",
            params![workspace.id, record.id],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .unwrap();
    assert_eq!(id, row_id);
    assert_eq!(revision, 3);
    assert!(text.is_empty());
    assert!(
        load_state_from(&database).unwrap().sessions[&record.id]
            .draft_input
            .is_empty()
    );

    save(4, "terminal-a restored").unwrap();
    save_terminal_draft_in(
        &mut open(&database).unwrap(),
        &record.id,
        "terminal-b",
        5678,
        1,
        &DetachedSessionDraft {
            text: "independent client".into(),
            inherited_input: None,
            retired_drafts: Vec::new(),
        },
    )
    .unwrap();
    let visible = list_detached_drafts_at(&database, &workspace.id).unwrap();
    assert_eq!(visible.len(), 2);
}

#[test]
fn terminal_draft_recovery_makes_an_identical_self_transfer_visible() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Drafts").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id = workspace.id.clone();
    record.draft_input = "seed".into();
    save_session_to(&database, &record).unwrap();
    let save = |revision, text: &str, retired_drafts: Vec<RetiredDetachedDraft>| {
        save_terminal_draft_in(
            &mut open(&database).unwrap(),
            &record.id,
            "terminal-a",
            1234,
            revision,
            &DetachedSessionDraft {
                text: text.into(),
                inherited_input: Some("seed".into()),
                retired_drafts,
            },
        )
    };
    save(1, "seed", Vec::new()).unwrap();
    let draft_id = list_detached_drafts_at(&database, &workspace.id).unwrap()[0]
        .id
        .clone();
    let recovered = read_detached_draft_at(&database, &draft_id)
        .unwrap()
        .unwrap();
    assert_eq!(recovered.session_id, record.id);
    assert_eq!(recovered.text, "seed");

    assert_eq!(
        read_detached_draft_at(&database, &draft_id)
            .unwrap()
            .unwrap(),
        recovered
    );
    discard_detached_drafts_at(&database, &workspace.id, Some(&draft_id)).unwrap();

    // A retry or identical newer save must leave the recovered source hidden.
    save(1, "seed", Vec::new()).unwrap();
    save(2, "seed", Vec::new()).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].draft_input,
        ""
    );
    assert!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .is_empty()
    );
    // An explicit transfer back into this same terminal makes the row visible.
    save(
        3,
        "seed",
        vec![RetiredDetachedDraft {
            draft_id: draft_id.clone(),
            revision: recovered.revision,
        }],
    )
    .unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].draft_input,
        ""
    );
    let visible = list_detached_drafts_at(&database, &workspace.id).unwrap();
    assert_eq!(visible.len(), 1);
    assert_eq!(visible[0].id, draft_id);
    assert_eq!(visible[0].text, "seed");
}

#[test]
fn detached_drafts_keep_source_pid_and_workspace_without_overwriting_each_other() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let workspace = create_workspace_at(&database, "Drafts").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id = workspace.id.clone();
    save_session_to(&database, &record).unwrap();

    seed_legacy_detached_draft(
        &database,
        &workspace.id,
        Some("session-1"),
        "tui-client-a",
        Some(1234),
        "first unfinished thought",
    )
    .unwrap();
    seed_legacy_detached_draft(
        &database,
        &workspace.id,
        Some("session-1"),
        "tui-client-b",
        Some(5678),
        "second unfinished thought",
    )
    .unwrap();

    let drafts = list_detached_drafts_at(&database, &workspace.id).unwrap();
    assert_eq!(drafts.len(), 2);
    assert!(drafts.iter().any(|draft| {
        draft.source == "tui-client-a"
            && draft.owner_pid == Some(1234)
            && draft.text == "first unfinished thought"
    }));
    assert!(drafts.iter().any(|draft| {
        draft.source == "tui-client-b"
            && draft.owner_pid == Some(5678)
            && draft.text == "second unfinished thought"
    }));
}

#[test]
fn old_review_rows_load_without_findings_and_recovery_keeps_new_findings() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    open(&database).unwrap().execute(
        "INSERT INTO turn_review_state(session_id, baselines, reviewed_through_ordinal) VALUES (?1, ?2, 0)",
        rusqlite::params!["session-1", "{}"],
    ).unwrap();
    let mut state = turn_review_state_in(&database, "session-1").unwrap();
    assert!(state.push_findings.is_empty());
    assert!(state.open_reviews.is_empty());
    state.push_findings = vec![mj_core::storage::PushFindingsRecord {
        base_commits: [(std::path::PathBuf::from("/workspace/app"), "base-1".into())].into(),
        stacked: Default::default(),
        review_id: "review-1".into(),
        trees: [(
            std::path::PathBuf::from("/workspace/app"),
            ("tree-1".into(), "head-1".into()),
        )]
        .into(),
        synthesis: "fix the regression".into(),
    }];
    state.open_reviews = vec![mj_core::storage::OpenReview {
        active: Some("interrupted".into()),
        active_group: None,
    }];
    save_turn_review_state_in(&database, "session-1", &state).unwrap();
    assert_eq!(
        clear_interrupted_turn_reviews_in(&database).unwrap(),
        vec!["session-1"]
    );
    let restored = turn_review_state_in(&database, "session-1").unwrap();
    assert_eq!(restored.push_findings, state.push_findings);
    assert!(restored.open_reviews.is_empty());
}

#[test]
fn review_partials_commit_with_outcomes_and_are_not_repeated_after_reload() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("review.sqlite3");
    let owner = "async-review-owner";
    save_session_to(&database, &session(owner, "project-1")).unwrap();
    let (mut driver, _) = mj_review::driver::TurnReviewDriver::start(
        mj_core::review::driver::TurnReviewSeed {
            task: "inspect the parser".into(),
            user_messages: Vec::new(),
            declined: Vec::new(),
            brief: None,
        },
        "async-review".into(),
        std::num::NonZeroUsize::new(3).unwrap(),
    );
    driver.delta_captured(
        ["/workspace/app", "/workspace/other"]
            .into_iter()
            .map(|root| mj_core::relay::RepoDelta {
                stacked: None,
                root: root.into(),
                base_commit: Some("basecommit".into()),
                head_commit: Some("headcommit".into()),
                baseline_tree: Some("before".into()),
                current_tree: "after".into(),
                patch: "+one".into(),
                ..Default::default()
            })
            .collect(),
    );
    let mut state = TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("async-review".into()),
            active_group: Some(ActiveReviewGroup {
                brief_writer: None,
                driver: driver.snapshot(),
                reviewers: vec![Default::default(); 3],
                registrations: (1..=3)
                    .map(|index| ReviewerRegistration {
                        role: format!("reviewer-{index}"),
                        request_key: format!("review-key-{index}"),
                        child_session_id: Some(format!("review-child-{index}")),
                    })
                    .collect(),
            }),
        }],
        ..Default::default()
    };
    save_turn_review_state_in(&database, owner, &state).unwrap();
    let command = driver.snapshot().roles[0].command_id.clone();
    driver.role_turn_completed(&command, "review-child-1", "No findings.");
    state.open_reviews[0].active_group.as_mut().unwrap().driver = driver.snapshot();
    save_turn_review_state_in(&database, owner, &state).unwrap();
    let before_findings = state.clone();
    let connection = open(&database).unwrap();
    let outbox = || {
        connection
            .prepare("SELECT event_json FROM mailbox_outbox ORDER BY event_key")
            .unwrap()
            .query_map([], |row| row.get::<_, String>(0))
            .unwrap()
            .map(|row| {
                serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&row.unwrap()).unwrap()
            })
            .collect::<Vec<_>>()
    };
    assert!(outbox().is_empty(), "clean outcomes do not send partials");
    connection
        .execute_batch(
            "CREATE TRIGGER fail_second_review_partial BEFORE INSERT ON mailbox_outbox
             WHEN (SELECT COUNT(*) FROM mailbox_outbox) > 0
             BEGIN SELECT RAISE(ABORT, 'outbox unavailable'); END;",
        )
        .unwrap();
    let command = driver.snapshot().roles[1].command_id.clone();
    driver.role_turn_completed(&command, "review-child-2", "The parser drops queued input.");
    state.open_reviews[0].active_group.as_mut().unwrap().driver = driver.snapshot();
    let error = save_turn_review_state_in(&database, owner, &state).unwrap_err();
    assert!(error.to_string().contains("outbox unavailable"));
    assert_eq!(
        turn_review_state_in(&database, owner).unwrap(),
        before_findings
    );
    assert!(
        outbox().is_empty(),
        "the first repository's message rolls back too"
    );
    connection
        .execute_batch("DROP TRIGGER fail_second_review_partial")
        .unwrap();
    save_turn_review_state_in(&database, owner, &state).unwrap();
    let messages = outbox();
    assert_eq!(messages.len(), 2, "one partial per reviewed repository");
    for message in &messages {
        let text = mj_core::mailbox::render_mailbox_event(message);
        assert!(text.starts_with("Review 2/3 — partial result"));
        assert!(text.contains("The parser drops queued input."));
        assert!(text.contains("basecommit..headcommit"));
    }
    let mut restored = turn_review_state_in(&database, owner).unwrap();
    save_turn_review_state_in(&database, owner, &restored).unwrap();
    assert_eq!(
        outbox(),
        messages,
        "reloading and saving sends no duplicates"
    );
    let mut driver = mj_review::driver::TurnReviewDriver::restore(
        restored.open_reviews[0]
            .active_group
            .as_ref()
            .unwrap()
            .driver
            .clone(),
    )
    .unwrap();
    let command = driver.snapshot().roles[2].command_id.clone();
    driver.role_turn_completed(&command, "review-child-3", "No findings.");
    restored.open_reviews[0]
        .active_group
        .as_mut()
        .unwrap()
        .driver = driver.snapshot();
    save_turn_review_state_in(&database, owner, &restored).unwrap();
    assert_eq!(
        outbox(),
        messages,
        "the final result uses the existing final delivery"
    );
}

#[test]
fn turn_review_state_old_writer_preserves_review_chains() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-chain", "project-1")).unwrap();
    let mut state = TurnReviewState::default();
    state.record_findings_round(&["/workspace".into()], "review-1");
    save_turn_review_state_in(&database, "session-chain", &state).unwrap();
    let connection = open(&database).unwrap();
    connection.execute(
        "INSERT INTO turn_review_state(session_id, baselines, reviewed_through_ordinal, open_reviews, pending_forward, child_session_id, push_findings, pending_followup, forward_attempts, declined_findings)
         VALUES (?1, '{}', 0, '[]', NULL, NULL, NULL, 0, 0, NULL)
         ON CONFLICT(session_id) DO UPDATE SET baselines=excluded.baselines, reviewed_through_ordinal=excluded.reviewed_through_ordinal, open_reviews=excluded.open_reviews, pending_forward=excluded.pending_forward, child_session_id=excluded.child_session_id, push_findings=excluded.push_findings, pending_followup=0, forward_attempts=excluded.forward_attempts, declined_findings=excluded.declined_findings",
        ["session-chain"],
    ).unwrap();
    assert_eq!(
        turn_review_state_in(&database, "session-chain")
            .unwrap()
            .review_chains,
        state.review_chains
    );
}

// Revision 145 moves a session's open review and findings record into lists.
// A store an older build left with a restored review group, a findings record
// and an interrupted marker must keep all three, with the marker still
// cleared through its own path, and refuse that older build afterwards.
#[test]
fn review_state_migration_moves_the_open_review_and_findings_into_lists() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-group", "project-1")).unwrap();
    save_session_to(&database, &session("session-interrupted", "project-1")).unwrap();
    let seed = mj_core::review::driver::TurnReviewSeed {
        task: "inspect the parser".into(),
        user_messages: Vec::new(),
        declined: Vec::new(),
        brief: None,
    };
    let (driver, _) = mj_review::driver::TurnReviewDriver::start(
        seed,
        "group-1".into(),
        std::num::NonZeroUsize::new(1).unwrap(),
    );
    let mut state = TurnReviewState {
        push_findings: vec![mj_core::storage::PushFindingsRecord {
            base_commits: Default::default(),
            stacked: Default::default(),
            review_id: "earlier".into(),
            trees: [(PathBuf::from("/workspace"), ("tree".into(), "head".into()))].into(),
            synthesis: "a finding".into(),
        }],
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("group-1".into()),
            active_group: Some(mj_core::storage::ActiveReviewGroup {
                brief_writer: None,
                driver: driver.snapshot(),
                reviewers: vec![Default::default()],
                registrations: vec![mj_core::storage::ReviewerRegistration {
                    role: "reviewer-1".into(),
                    request_key: "key-1".into(),
                    child_session_id: Some("child-1".into()),
                }],
            }),
        }],
        ..Default::default()
    };
    state.decline_findings(
        [mj_core::subagent::ReviewOverride {
            finding: "F".into(),
            reason: "R".into(),
        }],
        vec![PathBuf::from("/workspace")],
    );
    save_turn_review_state_in(&database, "session-group", &state).unwrap();
    let interrupted = TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("review-preparing".into()),
            ..Default::default()
        }],
        ..Default::default()
    };
    save_turn_review_state_in(&database, "session-interrupted", &interrupted).unwrap();

    let connection = rusqlite::Connection::open(&database).unwrap();
    schema::restore_pre145_review_columns(&connection);
    schema::restore_github_v166_schema(&connection);
    schema::restore_pre153_transcript_layout(&connection);
    schema::restore_pre185_materialized_sessions(&connection);
    connection
        .execute_batch(
            "DELETE FROM schema_migrations WHERE version >= 145;
             UPDATE schema_compatibility SET minimum_compatible_version = 144 WHERE singleton = 1;
             PRAGMA user_version = 144;",
        )
        .unwrap();
    let (active, group, findings): (Option<String>, Option<String>, Option<String>) = connection
        .query_row(
            "SELECT active, active_group, push_findings FROM turn_review_state WHERE session_id='session-group'",
            [],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .unwrap();
    assert_eq!(active.as_deref(), Some("group-1"));
    assert!(
        group.unwrap().starts_with('{'),
        "an older build stored one group object"
    );
    assert!(
        findings.unwrap().starts_with('{'),
        "an older build stored one findings object"
    );
    drop(connection);
    schema::forget_verified_schema(&database);

    assert_eq!(
        turn_review_state_in(&database, "session-group").unwrap(),
        state
    );
    assert_eq!(
        active_review_groups_in(&database).unwrap(),
        vec![("session-group".into(), state.clone())]
    );
    assert_eq!(
        clear_interrupted_turn_reviews_in(&database).unwrap(),
        vec!["session-interrupted".to_owned()]
    );
    assert_eq!(
        turn_review_state_in(&database, "session-interrupted").unwrap(),
        TurnReviewState::default()
    );
    assert_eq!(
        turn_review_state_in(&database, "session-group").unwrap(),
        state
    );
    let schema = schema::read_schema_state(&open(&database).unwrap()).unwrap();
    assert_eq!(
        schema.minimum_compatible,
        Some(schema::MINIMUM_COMPATIBLE_VERSION)
    );
    assert!(schema.ensure_supported_by(144).is_err());
}

#[test]
fn active_review_group_survives_interrupted_sweep_with_registered_children() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-group", "project-1")).unwrap();
    let seed = mj_core::review::driver::TurnReviewSeed {
        task: "inspect the parser".into(),
        user_messages: Vec::new(),
        declined: Vec::new(),
        brief: None,
    };
    let (driver, _) = mj_review::driver::TurnReviewDriver::start(
        seed,
        "group-1".into(),
        std::num::NonZeroUsize::new(2).unwrap(),
    );
    let group = mj_core::storage::ActiveReviewGroup {
        brief_writer: None,
        driver: driver.snapshot(),
        reviewers: vec![Default::default(); 2],
        registrations: vec![
            mj_core::storage::ReviewerRegistration {
                role: "reviewer-1".into(),
                request_key: "key-1".into(),
                child_session_id: Some("child-1".into()),
            },
            mj_core::storage::ReviewerRegistration {
                role: "reviewer-2".into(),
                request_key: "key-2".into(),
                child_session_id: None,
            },
        ],
    };
    let state = TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("group-1".into()),
            active_group: Some(group),
        }],
        ..Default::default()
    };
    save_turn_review_state_in(
        &database,
        "session-group",
        &TurnReviewState {
            ..Default::default()
        },
    )
    .unwrap();
    save_turn_review_state_in(&database, "session-group", &state).unwrap();
    assert_eq!(
        active_review_groups_in(&database).unwrap(),
        vec![("session-group".into(), state.clone())]
    );
    assert!(
        clear_interrupted_turn_reviews_in(&database)
            .unwrap()
            .is_empty()
    );
    assert_eq!(
        turn_review_state_in(&database, "session-group").unwrap(),
        state
    );
}

// Hard-won: ee65b804b: a follow-up for a never-reviewed session had no row to mark and was never durable.

/// A finished review keeps each reviewer's model, effort, profile, handback and
/// verdict after its child session is destroyed and its report pruned.
#[test]
fn a_finished_review_keeps_each_reviewers_output_after_its_session_is_destroyed() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("review-reports.sqlite3");
    let owner = "review-owner";
    save_session_to(&database, &session(owner, "project-1")).unwrap();
    let children = ["review-child-1", "review-child-2"];
    for child in children {
        save_session_to(&database, &session(child, "project-1")).unwrap();
    }
    let seed = mj_core::review::driver::TurnReviewSeed {
        task: "inspect the parser".into(),
        user_messages: Vec::new(),
        declined: Vec::new(),
        brief: None,
    };
    let (mut driver, _) = mj_review::driver::TurnReviewDriver::start(
        seed,
        "finished-review".into(),
        std::num::NonZeroUsize::new(2).unwrap(),
    );
    driver.delta_captured(vec![mj_core::relay::RepoDelta {
        stacked: None,
        root: "/workspace/app".into(),
        base_commit: Some("basecommit".into()),
        head_commit: Some("headcommit".into()),
        baseline_tree: Some("before".into()),
        current_tree: "after".into(),
        patch: "+one".into(),
        ..Default::default()
    }]);
    let commands = driver
        .snapshot()
        .roles
        .iter()
        .map(|slot| slot.command_id.clone())
        .collect::<Vec<_>>();
    for (index, (child, message)) in children
        .iter()
        .zip(["The parser drops queued input.", "No findings."])
        .enumerate()
    {
        record_subagent_handback_to(
            &database,
            child,
            &mj_core::subagent::SubagentHandback {
                command_id: format!("prompt-{index}"),
                message: message.into(),
                recorded_at_ms: 100 + index as i64,
            },
        )
        .unwrap();
    }
    driver.role_turn_completed(&commands[0], children[0], "The parser drops queued input.");
    driver.role_turn_completed(&commands[1], children[1], "No findings.");
    let reviewers = vec![
        mj_core::review::settings::ResolvedReviewSettings {
            profile: "codex".into(),
            main: mj_core::review::settings::ReviewModelSettings {
                model: Some("gpt-6-terra".into()),
                effort: Some("high".into()),
                fast_mode: false,
            },
            autoconfigured: false,
            reservation: Default::default(),
        },
        mj_core::review::settings::ResolvedReviewSettings {
            profile: "claude".into(),
            main: mj_core::review::settings::ReviewModelSettings {
                model: Some("claude-sonnet".into()),
                effort: Some("medium".into()),
                fast_mode: false,
            },
            autoconfigured: true,
            reservation: Default::default(),
        },
    ];
    let state = TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("finished-review".into()),
            active_group: Some(ActiveReviewGroup {
                driver: driver.snapshot(),
                reviewers,
                registrations: children
                    .iter()
                    .enumerate()
                    .map(|(index, child)| ReviewerRegistration {
                        role: format!("reviewer-{}", index + 1),
                        request_key: format!("review-key-{index}"),
                        child_session_id: Some((*child).to_owned()),
                    })
                    .collect(),
                brief_writer: None,
            }),
        }],
        ..Default::default()
    };
    save_reviewer_outcome_in(
        &database,
        owner,
        &state,
        vec![
            super::AcceptedReport {
                review_id: "finished-review".into(),
                role: "reviewer-1".into(),
                text: "The parser drops queued input.".into(),
            },
            super::AcceptedReport {
                review_id: "finished-review".into(),
                role: "reviewer-2".into(),
                text: "No findings.".into(),
            },
        ],
    )
    .unwrap();
    let turn = MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: Some(mj_core::usage::TokenUsage {
            provider_details: None,
            scope: mj_core::usage::UsageScope::Turn,
            total_tokens: 120,
            input_tokens: 100,
            output_tokens: 20,
            thought_tokens: None,
            cached_read_tokens: None,
            cached_write_tokens: None,
        }),
        command_id: "prompt-0".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(1),
        completed_ordinal: 1,
        completed_at_ms: 200,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "EndTurn".into(),
        },
    };
    open(&database)
        .unwrap()
        .execute(
            "INSERT INTO session_turn_usage(
                 session_id, command_id, completed_ordinal, turn_start_position, body
             ) VALUES (?1, ?2, ?3, ?4, ?5)",
            rusqlite::params![
                children[0],
                turn.command_id,
                turn.completed_ordinal,
                turn.turn_start_position,
                super::serialize_turn_outcome(&turn).unwrap()
            ],
        )
        .unwrap();
    let closed = TurnReviewState {
        open_reviews: Vec::new(),
        ..state.clone()
    };
    // A reviewer's child can record another command's handback afterwards. The
    // text the review settled from is the authority and must not be replaced.
    record_subagent_handback_to(
        &database,
        children[0],
        &mj_core::subagent::SubagentHandback {
            command_id: "a-later-command".into(),
            message: "Findings from a later task.".into(),
            recorded_at_ms: 300,
        },
    )
    .unwrap();
    save_turn_review_state_in(&database, owner, &state).unwrap();
    save_reviewer_outcome_in(&database, owner, &state, Vec::new()).unwrap();
    close_turn_review_state_in(
        &database,
        owner,
        "finished-review",
        &closed,
        FinishedReviewResolution::Completed,
    )
    .unwrap();
    // The reviewer sessions and their reports are gone, as they are after the
    // review host's destroy path.
    for child in children {
        delete_session_from(&database, child).unwrap();
    }
    let connection = open(&database).unwrap();
    connection
        .execute("DELETE FROM subagent_sessions", [])
        .unwrap();
    connection
        .execute("DELETE FROM subagent_handbacks", [])
        .unwrap();

    let finished = finished_review_in(&database, owner, None)
        .unwrap()
        .expect("the finished review survives its reviewer sessions");
    assert_eq!(finished.review_id, "finished-review");
    assert_eq!(finished.resolution, FinishedReviewResolution::Completed);
    assert_eq!(finished.roles.len(), 2);
    let first = &finished.roles[0];
    assert_eq!(first.role, "reviewer-1");
    assert_eq!(first.label, "Reviewer 1");
    assert_eq!(first.child_session_id.as_deref(), Some(children[0]));
    assert_eq!(first.profile, "codex");
    assert_eq!(first.model.as_deref(), Some("gpt-6-terra"));
    assert_eq!(first.effort.as_deref(), Some("high"));
    assert_eq!(
        first.handback.as_deref(),
        Some("The parser drops queued input."),
        "a later handback for another command never replaces the accepted one"
    );
    assert!(matches!(
        first.verdict.as_ref(),
        Some(mj_core::review::verdict::ReviewVerdict::Findings { .. })
    ));
    assert_eq!(
        first
            .turn
            .as_ref()
            .and_then(|turn| turn.usage.as_ref())
            .map(|usage| usage.total_tokens),
        Some(120)
    );
    let second = &finished.roles[1];
    assert_eq!(second.profile, "claude");
    assert_eq!(second.model.as_deref(), Some("claude-sonnet"));
    assert_eq!(second.handback.as_deref(), Some("No findings."));
    assert_eq!(
        second.verdict,
        Some(mj_core::review::verdict::ReviewVerdict::Clean)
    );
    assert!(second.turn.is_none());
    assert!(
        finished_review_in(&database, owner, Some("finished-review"))
            .unwrap()
            .is_some()
    );
    assert!(
        finished_review_in(&database, owner, Some("missing"))
            .unwrap()
            .is_none()
    );
    // Destroying the requesting session removes its reports with it, so a
    // destroyed session cannot leave unreachable handbacks behind.
    delete_session_from(&database, owner).unwrap();
    let remaining: i64 = open(&database)
        .unwrap()
        .query_row("SELECT COUNT(*) FROM review_reports", [], |row| row.get(0))
        .unwrap();
    assert_eq!(remaining, 0);
}

/// A reviewer that ended without handing back fails its role. Its child may
/// still hold a handback from an earlier command, which the review host
/// rejected as this role's outcome; the finished report must not present that
/// text as this review's findings.
#[test]
fn a_failed_reviewer_keeps_no_handback_from_another_command() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("failed-reviewer.sqlite3");
    let owner = "failed-review-owner";
    let child = "failed-review-child";
    for id in [owner, child] {
        save_session_to(&database, &session(id, "project-1")).unwrap();
    }
    record_subagent_handback_to(
        &database,
        child,
        &mj_core::subagent::SubagentHandback {
            command_id: "another-command".into(),
            message: "Findings from an earlier task.".into(),
            recorded_at_ms: 100,
        },
    )
    .unwrap();
    let (mut driver, _) = mj_review::driver::TurnReviewDriver::start(
        mj_core::review::driver::TurnReviewSeed {
            task: "inspect the parser".into(),
            user_messages: Vec::new(),
            declined: Vec::new(),
            brief: None,
        },
        "failed-review".into(),
        std::num::NonZeroUsize::MIN,
    );
    driver.delta_captured(vec![mj_core::relay::RepoDelta {
        stacked: None,
        root: "/workspace/app".into(),
        base_commit: Some("basecommit".into()),
        head_commit: Some("headcommit".into()),
        baseline_tree: Some("before".into()),
        current_tree: "after".into(),
        patch: "+one".into(),
        ..Default::default()
    }]);
    driver.role_failed(
        "reviewer-1",
        Some(child),
        "the reviewer's session ended before it handed back",
    );
    let state = TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("failed-review".into()),
            active_group: Some(ActiveReviewGroup {
                driver: driver.snapshot(),
                reviewers: vec![Default::default()],
                registrations: vec![ReviewerRegistration {
                    role: "reviewer-1".into(),
                    request_key: "review-key".into(),
                    child_session_id: Some(child.into()),
                }],
                brief_writer: None,
            }),
        }],
        ..Default::default()
    };
    close_turn_review_state_in(
        &database,
        owner,
        "failed-review",
        &state,
        FinishedReviewResolution::Failed,
    )
    .unwrap();
    let finished = finished_review_in(&database, owner, None)
        .unwrap()
        .expect("the failed review is recorded");
    assert_eq!(finished.resolution, FinishedReviewResolution::Failed);
    assert_eq!(finished.roles.len(), 1);
    assert!(matches!(
        finished.roles[0].verdict,
        Some(mj_core::review::verdict::ReviewVerdict::Failed { .. })
    ));
    assert!(
        finished.roles[0].handback.is_none(),
        "a rejected handback is not this review's output"
    );
}

/// A review cancelled after its reviewer reached a verdict must be reported as
/// cancelled. The host clears the active group and passes its own decision,
/// while the stored group still carries the verdict it never delivered.
#[test]
fn a_cancelled_review_keeps_the_host_decision_over_its_stored_verdict() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("cancelled-review.sqlite3");
    let owner = "cancelled-review-owner";
    let child = "cancelled-review-child";
    for id in [owner, child] {
        save_session_to(&database, &session(id, "project-1")).unwrap();
    }
    let (mut driver, _) = mj_review::driver::TurnReviewDriver::start(
        mj_core::review::driver::TurnReviewSeed {
            task: "inspect the parser".into(),
            user_messages: Vec::new(),
            declined: Vec::new(),
            brief: None,
        },
        "cancelled-review".into(),
        std::num::NonZeroUsize::MIN,
    );
    driver.delta_captured(vec![mj_core::relay::RepoDelta {
        stacked: None,
        root: "/workspace/app".into(),
        base_commit: Some("basecommit".into()),
        head_commit: Some("headcommit".into()),
        baseline_tree: Some("before".into()),
        current_tree: "after".into(),
        patch: "+one".into(),
        ..Default::default()
    }]);
    let command = driver.snapshot().roles[0].command_id.clone();
    driver.role_turn_completed(&command, child, "No findings.");
    let state = TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("cancelled-review".into()),
            active_group: Some(ActiveReviewGroup {
                driver: driver.snapshot(),
                reviewers: vec![Default::default()],
                registrations: vec![ReviewerRegistration {
                    role: "reviewer-1".into(),
                    request_key: "review-key".into(),
                    child_session_id: Some(child.into()),
                }],
                brief_writer: None,
            }),
        }],
        ..Default::default()
    };
    save_turn_review_state_in(&database, owner, &state).unwrap();
    // The verdict is in the stored driver; the host decides to cancel it.
    let cleared = TurnReviewState {
        open_reviews: Vec::new(),
        ..state.clone()
    };
    close_turn_review_state_in(
        &database,
        owner,
        "cancelled-review",
        &cleared,
        FinishedReviewResolution::Cancelled,
    )
    .unwrap();
    let finished = finished_review_in(&database, owner, None)
        .unwrap()
        .expect("the cancelled review is recorded");
    assert_eq!(finished.resolution, FinishedReviewResolution::Cancelled);
    assert_eq!(finished.roles.len(), 1);
    assert_eq!(
        finished.roles[0].verdict,
        Some(mj_core::review::verdict::ReviewVerdict::Clean),
        "the reviewer's own outcome is still recorded"
    );
}

// Hard-won: ee65b804b: a follow-up for a never-reviewed session had no row to mark and was never durable.

/// A projection page must carry the whole turn record, not just the transcript
/// rows: the wait endpoint reads the outcome back from these columns long after
/// the session's actor is gone.
#[test]
fn a_projection_page_persists_the_turn_outcome_and_the_queue_acceptance_ordinal() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    let started = MaterializedSessionMutation {
        execution: Some(MaterializedExecutionState::Running { started_at_ms: 90 }),
        active_turn: Some(Some(MaterializedTurn {
            command_id: "prompt-1".into(),
            accepted_ordinal: Some(1),
            turn_start_position: 2,
            started_at_ms: 90,
            steered_into: None,
        })),
        queued_prompts: Some(vec![MaterializedQueuedPrompt {
            command_id: "prompt-2".into(),
            kind: QueuedCommandKind::Prompt,
            content: vec![serde_json::json!({"type": "text", "text": "next"})],
            queued_at_ms: 105,
            accepted_ordinal: Some(3),
        }]),
        ..MaterializedSessionMutation::default()
    };
    apply_projection_event_test(
        &database,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &started,
    )
    .unwrap();

    let reloaded = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(
        reloaded
            .active_turn
            .as_ref()
            .map(|turn| turn.accepted_ordinal),
        Some(Some(1))
    );
    assert_eq!(reloaded.queued_prompts[0].accepted_ordinal, Some(3));
    assert_eq!(
        load_materialized_turn_outcome_from(&database, "session-1")
            .unwrap()
            .unwrap()
            .1
            .map(|turn| turn.turn_start_position),
        Some(2)
    );

    let completed = MaterializedSessionMutation {
        execution: Some(MaterializedExecutionState::Idle),
        active_turn: Some(None),
        last_turn_outcome: Some(MaterializedTurnOutcome {
            work_facts: None,
            answered_through: None,
            diagnostic: None,
            usage: None,
            command_id: "prompt-1".into(),
            accepted_ordinal: Some(1),
            turn_start_position: Some(2),
            completed_ordinal: 2,
            completed_at_ms: 400,
            outcome: TurnOutcomeKind::Completed {
                stop_reason: "EndTurn".into(),
            },
        }),
        ..MaterializedSessionMutation::default()
    };
    apply_projection_event_test(
        &database,
        "session-1",
        2,
        &event_digest(1),
        &event_digest(2),
        &completed,
    )
    .unwrap();

    let (execution, active, outcome) = load_materialized_turn_outcome_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(execution, MaterializedExecutionState::Idle);
    assert!(active.is_none(), "a completed turn is no longer running");
    let outcome = outcome.expect("the finished turn's outcome");
    assert_eq!(outcome.accepted_ordinal, Some(1));
    assert_eq!(
        outcome.outcome,
        TurnOutcomeKind::Completed {
            stop_reason: "EndTurn".into()
        }
    );
}

/// The wait endpoint reports a turn number and a final message for the span
/// one turn covers. A message the harness records after the turn ended — a
/// resume notice is one — belongs to no turn and must not displace the answer.
// Hard-won: 529a5144: a later harness notice replaced a completed turn answer and duration
#[test]
fn a_turn_summary_counts_turn_starts_and_reads_that_turn_s_final_message() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    let user = |position: u64, text: &str| TranscriptItem {
        stable_id: format!("user:{position}"),
        position,
        latest_content_event_ordinal: None,
        created_at_ms: position as i64 * 100,
        last_changed_at_ms: position as i64 * 100,
        body: TranscriptBody::User {
            content: vec![serde_json::json!({"type": "text", "text": text})],
        },
    };
    let agent = |position: u64, text: &str| TranscriptItem {
        stable_id: format!("agent:{position}"),
        position,
        latest_content_event_ordinal: Some(position),
        created_at_ms: position as i64 * 100,
        last_changed_at_ms: position as i64 * 100 + 50,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": text}
            })],
            streaming: false,
        },
    };
    let items = [
        user(1, "first"),
        agent(2, "first answer"),
        user(3, "second"),
        agent(4, "second answer"),
        // Recorded after the second turn completed, the way a harness reports
        // the model a resumed session opened on.
        agent(5, "Warning: this session was recorded with another model"),
    ];
    for (index, item) in items.into_iter().enumerate() {
        let ordinal = index as u64 + 1;
        let previous = if ordinal == 1 {
            RELAY_EVENT_GENESIS_DIGEST.to_owned()
        } else {
            event_digest(ordinal - 1)
        };
        apply_projection_event_test(
            &database,
            "session-1",
            ordinal,
            &previous,
            &event_digest(ordinal),
            &MaterializedSessionMutation {
                transcript: vec![TranscriptMutation::Upsert(item)],
                ..MaterializedSessionMutation::default()
            },
        )
        .unwrap();
    }

    let first = load_materialized_turn_summary_from(&database, "session-1", 1, 2).unwrap();
    assert_eq!(first.turn_number, 1);
    assert_eq!(first.turn_started_at_ms, 100);
    assert_eq!(first.last_changed_at_ms, 250);
    assert_eq!(
        first.final_message.as_deref(),
        Some("first answer"),
        "a turn's summary stops where the turn ended"
    );

    let second = load_materialized_turn_summary_from(&database, "session-1", 3, 4).unwrap();
    assert_eq!(second.turn_number, 2);
    assert_eq!(second.turn_started_at_ms, 300);
    assert_eq!(second.last_changed_at_ms, 450);
    assert_eq!(
        second.final_message.as_deref(),
        Some("second answer"),
        "a message recorded after the turn ended is not the turn's answer"
    );
}

/// A turn's summary counts the tool calls inside the turn's own span, so a
/// wait can say how much work the turn did without loading its transcript.
#[test]
fn a_turn_summary_counts_the_tool_calls_the_turn_made() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    let item = |position: u64, body: TranscriptBody| TranscriptItem {
        stable_id: format!("item:{position}"),
        position,
        latest_content_event_ordinal: None,
        created_at_ms: position as i64 * 100,
        last_changed_at_ms: position as i64 * 100,
        body,
    };
    let user = |position: u64| {
        let mut user = item(
            position,
            TranscriptBody::User {
                content: vec![serde_json::json!({"type": "text", "text": "go"})],
            },
        );
        user.stable_id = format!("user:{position}");
        user
    };
    let tool = |position: u64| {
        item(
            position,
            TranscriptBody::Tool {
                call:
                    (serde_json::json!({"toolCallId": format!("call-{position}"), "title": "Read"}))
                        .into(),
                terminal_outputs: Vec::new(),
                terminal_refs: Vec::new(),
                presentation: None,
            },
        )
    };
    let agent = |position: u64| {
        let mut agent = item(
            position,
            TranscriptBody::Agent {
                chunks: vec![serde_json::json!({"content": {"type": "text", "text": "done"}})],
                streaming: false,
            },
        );
        agent.latest_content_event_ordinal = Some(position);
        agent
    };
    let items = [
        user(1),
        tool(2),
        tool(3),
        agent(4),
        user(5),
        tool(6),
        agent(7),
        user(8),
        agent(9),
    ];
    for (index, item) in items.into_iter().enumerate() {
        let ordinal = index as u64 + 1;
        let previous = if ordinal == 1 {
            RELAY_EVENT_GENESIS_DIGEST.to_owned()
        } else {
            event_digest(ordinal - 1)
        };
        apply_projection_event_test(
            &database,
            "session-1",
            ordinal,
            &previous,
            &event_digest(ordinal),
            &MaterializedSessionMutation {
                transcript: vec![TranscriptMutation::Upsert(item)],
                ..MaterializedSessionMutation::default()
            },
        )
        .unwrap();
    }
    let calls = |start, end| {
        load_materialized_turn_summary_from(&database, "session-1", start, end)
            .unwrap()
            .tool_calls
    };
    assert_eq!(calls(1, 4), 2);
    assert_eq!(
        calls(5, 7),
        1,
        "the first turn's calls are not counted again"
    );
    assert_eq!(calls(8, 9), 0);
}

/// A finished child session reports the answer of the turn it ran, so a
/// harness notice recorded after that turn — a resume warning, for instance —
/// must not take its place. The session-wide newest agent message does take
/// its place, which is why the report is read from the turn's own span.
// Hard-won: 529a5144: a later resume notice replaced a finished child report
#[test]
fn a_finished_turn_reports_its_own_answer_and_not_a_later_harness_notice() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    let agent = |position: u64, text: &str| TranscriptItem {
        stable_id: format!("agent:{position}"),
        position,
        latest_content_event_ordinal: Some(position),
        created_at_ms: position as i64 * 100,
        last_changed_at_ms: position as i64 * 100,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": text}
            })],
            streaming: false,
        },
    };
    let mutations = [
        MaterializedSessionMutation {
            transcript: vec![TranscriptMutation::Upsert(TranscriptItem {
                stable_id: "user:1".into(),
                position: 1,
                latest_content_event_ordinal: None,
                created_at_ms: 100,
                last_changed_at_ms: 100,
                body: TranscriptBody::User {
                    content: vec![serde_json::json!({"type": "text", "text": "do the work"})],
                },
            })],
            execution: Some(MaterializedExecutionState::Running { started_at_ms: 100 }),
            active_turn: Some(Some(MaterializedTurn {
                command_id: "prompt-1".into(),
                accepted_ordinal: Some(1),
                turn_start_position: 1,
                started_at_ms: 100,
                steered_into: None,
            })),
            ..MaterializedSessionMutation::default()
        },
        MaterializedSessionMutation {
            transcript: vec![TranscriptMutation::Upsert(agent(2, "the handoff report"))],
            ..MaterializedSessionMutation::default()
        },
        MaterializedSessionMutation {
            execution: Some(MaterializedExecutionState::Idle),
            active_turn: Some(None),
            last_turn_outcome: Some(MaterializedTurnOutcome {
                work_facts: None,
                answered_through: None,
                diagnostic: None,
                usage: None,
                command_id: "prompt-1".into(),
                accepted_ordinal: Some(1),
                turn_start_position: Some(1),
                completed_ordinal: 3,
                completed_at_ms: 300,
                outcome: TurnOutcomeKind::Completed {
                    stop_reason: "EndTurn".into(),
                },
            }),
            ..MaterializedSessionMutation::default()
        },
        MaterializedSessionMutation {
            transcript: vec![TranscriptMutation::Upsert(agent(
                4,
                "Warning: this session was recorded with another model",
            ))],
            ..MaterializedSessionMutation::default()
        },
    ];
    for (index, mutation) in mutations.into_iter().enumerate() {
        let ordinal = index as u64 + 1;
        let previous = if ordinal == 1 {
            RELAY_EVENT_GENESIS_DIGEST.to_owned()
        } else {
            event_digest(ordinal - 1)
        };
        apply_projection_event_test(
            &database,
            "session-1",
            ordinal,
            &previous,
            &event_digest(ordinal),
            &mutation,
        )
        .unwrap();
    }

    assert_eq!(
        load_materialized_finished_turn_message_from(&database, "session-1")
            .unwrap()
            .as_deref(),
        Some("the handoff report")
    );
    assert_eq!(
        load_materialized_session_summary_from(&database, "session-1")
            .unwrap()
            .unwrap()
            .last_agent_message
            .as_deref(),
        Some("Warning: this session was recorded with another model"),
        "the session-wide newest message is the notice, which is what made this worth bounding"
    );
}

#[test]
fn transcript_paging_by_sequence_returns_a_rewritten_agent_message_once() {
    // An agent message is rewritten while it streams. Paging by position would
    // hand a caller the message as first created and never the finished text;
    // paging by sequence sends it again exactly when it changed.
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();

    let mut user = agent_message_mutation(2);
    let TranscriptMutation::Upsert(item) = &mut user.transcript[0] else {
        unreachable!();
    };
    item.stable_id = "user-1".into();
    item.latest_content_event_ordinal = None;
    item.body = TranscriptBody::User {
        content: vec![serde_json::json!({"type": "text", "text": "go"})],
    };

    let mut rewritten = agent_message_mutation(3);
    let TranscriptMutation::Upsert(item) = &mut rewritten.transcript[0] else {
        unreachable!();
    };
    item.stable_id = "item-1".into();
    item.position = 1;

    apply_projection_page_test(&database, "session-1", |page| {
        page.apply(
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &agent_message_mutation(1),
        )?;
        page.apply(2, &event_digest(1), &event_digest(2), &user)?;
        page.apply(3, &event_digest(2), &event_digest(3), &rewritten)
    })
    .unwrap();

    let page =
        load_materialized_transcript_filtered_from(&database, "session-1", 0, 10, vec![], false)
            .unwrap()
            .unwrap();
    assert_eq!(
        page.items
            .iter()
            .map(|item| (item.stable_id.as_str(), item.seq()))
            .collect::<Vec<_>>(),
        [("user-1", 2), ("item-1", 3)],
        "the rewritten agent message sorts after the user message it now follows"
    );
    assert_eq!(page.latest_seq, 3);

    let resumed =
        load_materialized_transcript_filtered_from(&database, "session-1", 2, 10, vec![], false)
            .unwrap()
            .unwrap();
    assert_eq!(resumed.items.len(), 1);
    assert_eq!(resumed.items[0].stable_id, "item-1");
    let TranscriptBody::Agent { chunks, .. } = &resumed.items[0].body else {
        panic!("the rewritten item stayed an agent message");
    };
    assert_eq!(
        chunks[0]["content"]["text"], "event 3",
        "a caller resuming from the sequence it saw gets the finished text, once"
    );

    assert!(
        load_materialized_transcript_filtered_from(&database, "unknown", 0, 10, vec![], false)
            .unwrap()
            .is_none(),
        "a session with no projection row has no transcript to page"
    );
}

#[test]
fn filtered_transcript_pages_include_ties_and_advance_across_gaps() {
    use mj_core::transcript::TranscriptRole;
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("hel.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    apply_projection_page_test(&path, "session-1", |page| {
        for ordinal in 1..=6 {
            let mut mutation = agent_message_mutation(ordinal);
            if ordinal % 2 == 1 {
                let TranscriptMutation::Upsert(item) = &mut mutation.transcript[0] else {
                    unreachable!()
                };
                item.latest_content_event_ordinal = None;
                item.body = TranscriptBody::System { text: "gap".into() };
            }
            if ordinal == 2 {
                let TranscriptMutation::Upsert(item) = &mutation.transcript[0] else {
                    unreachable!()
                };
                let mut tied = item.clone();
                tied.stable_id = "tied-agent".into();
                mutation.transcript.push(TranscriptMutation::Upsert(tied));
            }
            let prior = if ordinal == 1 {
                RELAY_EVENT_GENESIS_DIGEST.into()
            } else {
                event_digest(ordinal - 1)
            };
            page.apply(ordinal, &prior, &event_digest(ordinal), &mutation)?;
        }
        Ok(())
    })
    .unwrap();
    let mixed_first = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        0,
        1,
        vec![TranscriptRole::Agent, TranscriptRole::System],
        false,
    )
    .unwrap()
    .unwrap();
    assert_eq!(mixed_first.items.len(), 1);
    assert_eq!(mixed_first.items[0].seq(), 1);
    assert_eq!(
        mj_core::transcript::transcript_item_role(&mixed_first.items[0].body),
        "system"
    );
    assert_eq!(mixed_first.next_after_seq, 1);
    let mixed_next = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        mixed_first.next_after_seq,
        1,
        vec![TranscriptRole::Agent, TranscriptRole::System],
        false,
    )
    .unwrap()
    .unwrap();
    assert_eq!(
        mixed_next.items.len(),
        2,
        "a page must not split a sequence tie"
    );
    assert_eq!(mixed_next.next_after_seq, 2);

    let first = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        0,
        1,
        vec![TranscriptRole::Agent],
        false,
    )
    .unwrap()
    .unwrap();
    assert_eq!(first.items.len(), 2, "a page must not split a sequence tie");
    assert_eq!(first.next_after_seq, 2);
    let second = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        first.next_after_seq,
        1,
        vec![TranscriptRole::Agent],
        false,
    )
    .unwrap()
    .unwrap();
    assert_eq!(second.items[0].seq(), 4);
    let last = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        4,
        1,
        vec![TranscriptRole::Agent],
        false,
    )
    .unwrap()
    .unwrap();
    assert_eq!(last.next_after_seq, 6);
    let empty = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        0,
        1,
        vec![TranscriptRole::Tool],
        false,
    )
    .unwrap()
    .unwrap();
    assert!(empty.items.is_empty());
    assert_eq!(empty.next_after_seq, 6);

    let mut later_tool = agent_message_mutation(7);
    let TranscriptMutation::Upsert(item) = &mut later_tool.transcript[0] else {
        unreachable!();
    };
    item.stable_id = "tool:call-7".into();
    item.latest_content_event_ordinal = None;
    item.body = TranscriptBody::Tool {
        call: serde_json::json!({"toolCallId": "call-7", "status": "completed"}).into(),
        terminal_outputs: Vec::new(),
        terminal_refs: Vec::new(),
        presentation: None,
    };
    apply_projection_page_test(&path, "session-1", |page| {
        page.apply(7, &event_digest(6), &event_digest(7), &later_tool)
    })
    .unwrap();
    let resumed = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        empty.next_after_seq,
        1,
        vec![TranscriptRole::Tool],
        false,
    )
    .unwrap()
    .unwrap();
    assert_eq!(resumed.items.len(), 1);
    assert_eq!(resumed.items[0].seq(), 7);
    assert_eq!(resumed.next_after_seq, 7);
}

#[test]
fn finished_transcript_cursor_stops_before_open_agent_and_releases_it_once_closed() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("hel.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();

    let mut hidden_user = agent_message_mutation(1);
    let TranscriptMutation::Upsert(item) = &mut hidden_user.transcript[0] else {
        unreachable!();
    };
    item.stable_id = "user-1".into();
    item.latest_content_event_ordinal = None;
    item.body = TranscriptBody::User {
        content: vec![serde_json::json!({"type": "text", "text": "go"})],
    };

    let mut open_agent = agent_message_mutation(2);
    let TranscriptMutation::Upsert(item) = &mut open_agent.transcript[0] else {
        unreachable!();
    };
    item.stable_id = "agent-1".into();
    let TranscriptBody::Agent { streaming, .. } = &mut item.body else {
        unreachable!();
    };
    *streaming = true;

    apply_projection_page_test(&path, "session-1", |page| {
        page.apply(
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &hidden_user,
        )?;
        page.apply(2, &event_digest(1), &event_digest(2), &open_agent)
    })
    .unwrap();

    let blocked =
        load_materialized_transcript_filtered_from(&path, "session-1", 0, 10, vec![], true)
            .unwrap()
            .unwrap();
    assert!(blocked.items.is_empty());
    assert_eq!(blocked.latest_seq, 2);
    assert_eq!(
        blocked.next_after_seq, 1,
        "the cursor crosses the hidden user row but stops before the open agent"
    );

    let mut closed_agent = agent_message_mutation(3);
    let TranscriptMutation::Upsert(item) = &mut closed_agent.transcript[0] else {
        unreachable!();
    };
    item.stable_id = "agent-1".into();
    item.position = 2;
    item.created_at_ms = 1_002;
    apply_projection_page_test(&path, "session-1", |page| {
        page.apply(3, &event_digest(2), &event_digest(3), &closed_agent)
    })
    .unwrap();

    let released = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        blocked.next_after_seq,
        10,
        vec![],
        true,
    )
    .unwrap()
    .unwrap();
    assert_eq!(released.items.len(), 1);
    assert_eq!(released.items[0].stable_id, "agent-1");
    assert_eq!(released.items[0].seq(), 3);
    assert_eq!(released.next_after_seq, 3);

    let resumed = load_materialized_transcript_filtered_from(
        &path,
        "session-1",
        released.next_after_seq,
        10,
        vec![],
        true,
    )
    .unwrap()
    .unwrap();
    assert!(resumed.items.is_empty());
    assert_eq!(resumed.next_after_seq, 3);
}

#[test]
fn finished_transcript_cursor_advances_across_non_agent_rows() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("hel.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();

    apply_projection_page_test(&path, "session-1", |page| {
        for ordinal in 1..=3 {
            let mut mutation = agent_message_mutation(ordinal);
            let TranscriptMutation::Upsert(item) = &mut mutation.transcript[0] else {
                unreachable!();
            };
            item.stable_id = format!("user-{ordinal}");
            item.latest_content_event_ordinal = None;
            item.body = TranscriptBody::User {
                content: vec![serde_json::json!({
                    "type": "text",
                    "text": format!("message {ordinal}")
                })],
            };
            let prior = if ordinal == 1 {
                RELAY_EVENT_GENESIS_DIGEST.into()
            } else {
                event_digest(ordinal - 1)
            };
            page.apply(ordinal, &prior, &event_digest(ordinal), &mutation)?;
        }
        Ok(())
    })
    .unwrap();

    let page = load_materialized_transcript_filtered_from(&path, "session-1", 0, 1, vec![], true)
        .unwrap()
        .unwrap();
    assert!(page.items.is_empty());
    assert_eq!(page.latest_seq, 3);
    assert_eq!(
        page.next_after_seq, 3,
        "non-agent rows do not consume the finished-message page limit or stall the cursor"
    );
}

/// A parent, a child, and the relation between them, written the way the
/// controller writes them.
pub(super) fn register_test_subagent(
    path: &Path,
    session: &SessionRecord,
    relation: &mj_core::subagent::SubagentRecord,
) -> Result<()> {
    let mut connection = open(path)?;
    let tx = connection.transaction()?;
    super::state_io::insert_session_with_parent(
        &tx,
        session,
        Some(&relation.parent_session_id),
        &crate::database::state_io::configured_sessions_root(),
    )?;
    super::usage::record_child_accounting(&tx, relation, None)?;
    tx.execute(
        "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?1,?2,?3,?4)",
        params![relation.child_session_id, relation.parent_session_id, relation.kind.request_key(&relation.request_key), serde_json::to_string(relation)?],
    )?;
    tx.commit()?;
    Ok(())
}

pub(super) fn subagent_pair(path: &Path) -> (SessionRecord, SessionRecord) {
    let parent = session("11111111111111111111111111111111", "bundle-1");
    let mut child = session("22222222222222222222222222222222", "bundle-1");
    child.title = "child session".into();
    let mut state = State::default();
    state.sessions.insert(parent.id.clone(), parent.clone());
    let relation = test_subagent(&parent.id, &child.id);
    save_state_to(path, &state).unwrap();
    register_test_subagent(path, &child, &relation).unwrap();
    state.sessions.insert(child.id.clone(), child.clone());
    state.subagents.insert(child.id.clone(), relation.into());
    save_state_to(path, &state).unwrap();
    (parent, child)
}

pub(super) fn test_subagent(parent_id: &str, child_id: &str) -> SubagentRecord {
    SubagentRecord {
        task_type: None,
        spawn_worktree: None,
        resume_with_parent: false,
        kind: mj_core::subagent::SubagentKind::Worker,
        reviewer_launch: None,
        child_session_id: child_id.into(),
        parent_session_id: parent_id.into(),
        task_name: "probe".into(),
        profile_id: "codex".into(),
        model: None,
        effort: None,
        working_directory: PathBuf::new(),
        initial_prompt: "say ready".into(),
        request_key: child_id.into(),
        created_at: "2026-09-18T00:00:00Z".into(),
        noticed_turn: None,
        reported_finish: None,
        handback_tool: false,
        orchestrator: false,
    }
}

#[test]
fn metadata_state_saves_preserve_complete_subagent_launch_intent() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("metadata-launch.sqlite3");
    let (_, child) = subagent_pair(&path);
    let connection = open(&path).unwrap();
    let json: String = connection
        .query_row(
            "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
            [&child.id],
            |row| row.get(0),
        )
        .unwrap();
    let mut launch: mj_core::subagent::SubagentRecord = serde_json::from_str(&json).unwrap();
    launch.kind = mj_core::subagent::SubagentKind::Reviewer;
    launch.task_type = Some("subtle".into());
    launch.spawn_worktree = Some(mj_core::worktree_observation::SpawnWorktree::unavailable(
        "fixture capture",
    ));
    launch.initial_prompt = "private durable launch 🙂\n".repeat(10_000);
    launch.reviewer_launch = Some(mj_core::worker_launch::ReviewerLaunchConfig {
        role: mj_core::worker_launch::ReviewChildRole::Reviewer,
        profile_id: "reviewer".into(),
        harness: mj_core::config::HarnessKind::Codex,
        bridge_command: "review-bridge".into(),
        bridge_args: vec!["--private-launch".into()],
        environment: BTreeMap::new(),
        excluded_environment: vec![],
        execution_policy: mj_core::config::ExecutionPolicy::ConfiguredApprovals,
        model: Some("review-model".into()),
        effort: None,
        fast_mode: None,
        generation: 0,
        mcp_servers: vec![],
    });
    connection
        .execute(
            "UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1",
            params![child.id, serde_json::to_string(&launch).unwrap()],
        )
        .unwrap();
    drop(connection);

    let mut state = load_state_from(&path).unwrap();
    let published = serde_json::to_value(&state).unwrap();
    let metadata = &published["subagents"][&child.id];
    assert!(metadata.get("initial_prompt").is_none());
    assert!(metadata.get("reviewer_launch").is_none());
    state.subagents.get_mut(&child.id).unwrap().noticed_turn = Some(42);
    save_state_to(&path, &state).unwrap();

    let connection = open_reader(&path).unwrap();
    let json: String = connection
        .query_row(
            "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
            [&child.id],
            |row| row.get(0),
        )
        .unwrap();
    let reloaded: mj_core::subagent::SubagentRecord = serde_json::from_str(&json).unwrap();
    launch.noticed_turn = Some(42);
    assert_eq!(
        reloaded, launch,
        "metadata edits must retain every durable launch field"
    );
}

thread_local! {
    static AFTER_STATE_SESSIONS_READ: std::cell::RefCell<Option<Box<dyn FnOnce()>>> = Default::default();
}

pub(super) fn after_state_sessions_read() {
    let hook = AFTER_STATE_SESSIONS_READ.with(|hook| hook.borrow_mut().take());
    if let Some(hook) = hook {
        hook();
    }
}

#[test]
fn state_reads_keep_sessions_and_subagents_in_one_snapshot_during_concurrent_changes() {
    for creating_child in [true, false] {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("state.sqlite3");
        let (_parent, child) = subagent_pair(&path);
        let launch_json: String = open(&path)
            .unwrap()
            .query_row(
                "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
                [&child.id],
                |row| row.get(0),
            )
            .unwrap();
        let launch: mj_core::subagent::SubagentRecord = serde_json::from_str(&launch_json).unwrap();
        let mut with_child = load_state_from(&path).unwrap();
        with_child
            .mount_history
            .insert("host".into(), vec![directory.path().join("with-child")]);
        let mut without_child = with_child.clone();
        without_child.sessions.remove(&child.id);
        without_child.subagents.remove(&child.id);
        without_child.environment_owners.remove(&child.id);
        without_child
            .mount_history
            .insert("host".into(), vec![directory.path().join("without-child")]);
        let (before, after) = if creating_child {
            (without_child, with_child)
        } else {
            (with_child, without_child)
        };
        if creating_child {
            super::sessions::delete_session_from(&path, &child.id).unwrap();
        }
        save_state_to(&path, &before).unwrap();
        let writer_path = path.clone();
        let committed = after.clone();
        AFTER_STATE_SESSIONS_READ.with(|hook| {
            *hook.borrow_mut() = Some(Box::new(move || {
                // Commit a real creation/deletion between the reader's queries.
                // WAL permits this while a read transaction remains open.
                if creating_child {
                    register_test_subagent(&writer_path, &child, &launch).unwrap();
                }
                if !creating_child {
                    super::sessions::delete_session_from(&writer_path, &child.id).unwrap();
                }
                save_state_to(&writer_path, &committed).unwrap();
                let writer = open(&writer_path).unwrap();
                let violations: i64 = writer
                    .query_row("SELECT COUNT(*) FROM pragma_foreign_key_check", [], |row| {
                        row.get(0)
                    })
                    .unwrap();
                assert_eq!(violations, 0);
            }));
        });
        let observed = load_state_from(&path).unwrap();
        assert!(AFTER_STATE_SESSIONS_READ.with(|hook| hook.borrow().is_none()));
        assert_eq!(
            observed, before,
            "mixed state while creating_child={creating_child}"
        );
        assert_eq!(load_state_from(&path).unwrap(), after);
    }
}

/// Deleting a child takes its sub-agent relation with it, so this is not how
/// a relation is left behind. Kept as the control for the test below.
#[test]
fn deleting_a_child_session_deletes_its_subagent_relation() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("hel.sqlite3");
    let (_parent, child) = subagent_pair(&path);

    delete_session_from(&path, &child.id).unwrap();

    let state = load_state_from(&path).unwrap();
    assert!(!state.sessions.contains_key(&child.id));
    assert!(
        state.subagents.is_empty(),
        "the foreign key cascade removes the relation with the child"
    );
}

/// A sub-agent relation with no child session refuses the whole state load,
/// and every later operation fails with it. That is how a spawn came to be
/// answered "sub-agent ... has no child session" long after the child in
/// question was gone (#1065).
///
/// The row is seeded with the foreign key off, because the schema's cascade is
/// what normally prevents it; the point of the test is what the load does when
/// the row exists anyway, whatever left it there.
// Hard-won: cac34041: one orphan relation made every state load fail
#[test]
fn a_subagent_relation_with_no_session_does_not_refuse_the_whole_state() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("hel.sqlite3");
    let (parent, child) = subagent_pair(&path);

    let connection = open(&path).unwrap();
    connection
        .execute_batch("PRAGMA foreign_keys = OFF;")
        .unwrap();
    connection
        .execute("DELETE FROM sessions WHERE session_id = ?1", [&child.id])
        .unwrap();
    drop(connection);
    assert_eq!(
        count_rows(&path, "subagent_sessions"),
        1,
        "the residue this test is about"
    );

    let state = load_state_from(&path).expect("residue must not refuse the load");

    assert!(state.sessions.contains_key(&parent.id));
    assert!(
        state.subagents.is_empty(),
        "a relation with no child session describes nothing and is dropped"
    );
    state
        .validate()
        .expect("the loaded state must pass its own check");

    // The next save clears the row durably, so the residue does not come back.
    save_state_to(&path, &state).unwrap();
    assert_eq!(count_rows(&path, "subagent_sessions"), 0);
}

fn count_rows(path: &Path, table: &str) -> i64 {
    let connection = open(path).unwrap();
    connection
        .query_row(&format!("SELECT count(*) FROM {table}"), [], |row| {
            row.get(0)
        })
        .unwrap()
}

#[test]
fn workspace_close_discards_all_drafts_but_retains_resumable_history() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("close.sqlite3");
    let workspace = create_workspace_at(&database, "Close").unwrap();
    let mut record = session("session-close", "project-1");
    record.workspace_id = workspace.id.clone();
    record.draft_input = "unsent legacy input".into();
    save_session_to(&database, &record).unwrap();
    seed_legacy_detached_draft(
        &database,
        &workspace.id,
        Some(&record.id),
        "terminal",
        Some(42),
        "detached input",
    )
    .unwrap();
    close_workspace_at(&database, &workspace.id).unwrap();
    let stored = load_state_from(&database).unwrap();
    assert_eq!(stored.sessions[&record.id].checkpoint, record.checkpoint);
    assert_eq!(stored.sessions[&record.id].state, record.state);
    assert!(stored.sessions[&record.id].draft_input.is_empty());
    assert!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .is_empty()
    );
    assert!(
        !list_workspaces_from(&database)
            .unwrap()
            .iter()
            .any(|w| w.id == workspace.id)
    );
    let destination = create_workspace_at(&database, "Resume here").unwrap();
    reassign_resumable_session_workspace_at(&database, &record.id, &destination.id).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].workspace_id,
        destination.id
    );
}

#[test]
fn workspace_close_refuses_new_active_sessions_without_discarding_drafts() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("close.sqlite3");
    let workspace = create_workspace_at(&database, "Concurrent create").unwrap();
    let mut record = session("session-new", "project-1");
    record.workspace_id = workspace.id.clone();
    record.state = SessionState::Provisioning;
    record.draft_input = "keep me".into();
    save_session_to(&database, &record).unwrap();
    seed_legacy_detached_draft(
        &database,
        &workspace.id,
        None,
        "terminal",
        Some(42),
        "keep this too",
    )
    .unwrap();
    assert!(close_workspace_at(&database, &workspace.id).is_err());
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id].draft_input,
        "keep me"
    );
    assert_eq!(
        list_detached_drafts_at(&database, &workspace.id)
            .unwrap()
            .len(),
        1
    );
    record.state = SessionState::Stopped;
    save_session_to(&database, &record).unwrap();
    close_workspace_at(&database, &workspace.id).unwrap();
    let mut late = record.clone();
    late.id = "session-too-late".into();
    late.state = SessionState::Provisioning;
    assert!(
        save_session_to(&database, &late).is_err(),
        "creation cannot resurrect a removed workspace"
    );
}

thread_local! {
    static AFTER_MATERIALIZED_FRONTIER_READ: std::cell::RefCell<Option<Box<dyn FnOnce()>>> = Default::default();
}

pub(super) fn after_materialized_frontier_read() {
    let hook = AFTER_MATERIALIZED_FRONTIER_READ.with(|hook| hook.borrow_mut().take());
    if let Some(hook) = hook {
        hook();
    }
}

// Hard-won: 767a0c57: a streamed commit between frontier and transcript reads made a valid projection fail session loading.
#[test]
fn projection_reads_keep_one_snapshot_when_a_writer_commits_after_the_frontier_read() {
    for mode in ["whole", "tail", "summary"] {
        let directory = tempfile::tempdir().unwrap();
        let database = directory.path().join("hel.sqlite3");
        save_session_to(&database, &session("session-1", "project-1")).unwrap();
        let mut before = materialized_session("session-1");
        before.transcript.truncate(2);
        save_materialized_session_to(&database, &before).unwrap();
        let before_summary =
            load_materialized_session_summary_from(&database, "session-1").unwrap();
        let mut after = before.clone();
        after.applied_event_ordinal = 8;
        after.applied_event_digest = event_digest(8);
        let message = Arc::make_mut(&mut after.transcript[1]);
        message.latest_content_event_ordinal = Some(8);
        if let TranscriptBody::Agent { chunks, .. } = &mut message.body {
            chunks
                .push(serde_json::json!({"content":{"type":"text","text":"New streamed content"}}));
        }
        after.transcript.push(Arc::new(TranscriptItem {
            stable_id: "system:8".into(),
            position: 8,
            latest_content_event_ordinal: None,
            created_at_ms: 2_000,
            last_changed_at_ms: 2_000,
            body: TranscriptBody::System {
                text: "New publication".into(),
            },
        }));
        let writer_path = database.clone();
        AFTER_MATERIALIZED_FRONTIER_READ.with(|hook| {
            *hook.borrow_mut() = Some(Box::new(move || {
                // A separate WAL connection commits between the reader's queries.
                // This must succeed without waiting for the reader to finish.
                save_materialized_session_to(&writer_path, &after).unwrap();
            }));
        });
        match mode {
            "whole" => assert_eq!(
                load_materialized_session_from(&database, "session-1").unwrap(),
                Some(before)
            ),
            "tail" => {
                let (actual, window) =
                    load_materialized_projection_tail_from(&database, "session-1", 1)
                        .unwrap()
                        .unwrap();
                assert_eq!(window.omitted_items, 1);
                before.transcript.remove(0);
                assert_eq!(actual, before);
            }
            _ => assert_eq!(
                load_materialized_session_summary_from(&database, "session-1").unwrap(),
                before_summary
            ),
        }
        assert!(AFTER_MATERIALIZED_FRONTIER_READ.with(|hook| hook.borrow().is_none()));
        assert_eq!(
            load_materialized_session_from(&database, "session-1")
                .unwrap()
                .unwrap()
                .applied_event_ordinal,
            8
        );
    }
}

#[test]
fn continuation_reads_earlier_authorization_outside_the_ui_window_at_one_frontier() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("continuation.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    materialized.transcript = vec![
        Arc::new(TranscriptItem {
            stable_id: "user:request".into(),
            position: 1,
            latest_content_event_ordinal: None,
            created_at_ms: 1,
            last_changed_at_ms: 1,
            body: TranscriptBody::User {
                content: vec![
                    serde_json::json!({"type":"text","text":"Implement the parser and run tests"}),
                ],
            },
        }),
        Arc::new(TranscriptItem {
            stable_id: "system:notice".into(),
            position: 2,
            latest_content_event_ordinal: None,
            created_at_ms: 2,
            last_changed_at_ms: 2,
            body: TranscriptBody::System {
                text: "not authorization".into(),
            },
        }),
        Arc::new(TranscriptItem {
            stable_id: "agent:reply".into(),
            position: 3,
            latest_content_event_ordinal: Some(3),
            created_at_ms: 3,
            last_changed_at_ms: 3,
            body: TranscriptBody::Agent {
                chunks: vec![
                    serde_json::json!({"content":{"type":"text","text":"Implemented. Shall I test?"}}),
                ],
                streaming: false,
            },
        }),
    ];
    save_materialized_session_to(&database, &materialized).unwrap();
    let (window, metadata) = load_materialized_projection_tail_from(&database, "session-1", 1)
        .unwrap()
        .unwrap();
    assert!(metadata.omitted_items > 0);
    assert!(mj_transcript::authorization::evidence(&window).is_err());
    let collected = load_continuation_evidence_from(
        &database,
        "session-1",
        materialized.applied_event_ordinal,
        &materialized.applied_event_digest,
    )
    .unwrap();
    assert_eq!(
        collected,
        mj_transcript::authorization::evidence(&materialized).unwrap()
    );
    assert_eq!(
        collected.messages[0].text,
        "Implement the parser and run tests"
    );
    assert!(
        load_continuation_evidence_from(
            &database,
            "session-1",
            materialized.applied_event_ordinal + 1,
            &materialized.applied_event_digest
        )
        .is_err()
    );
    assert!(
        load_continuation_evidence_from(
            &database,
            "session-1",
            materialized.applied_event_ordinal,
            "wrong-digest"
        )
        .is_err()
    );
}

#[test]
fn quota_recovery_migration_advances_the_breaking_floor_and_preserves_cache() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("isolated-quota-migration.sqlite3");
    drop(open(&path).unwrap());
    forget_verified_schema(&path);
    let raw = Connection::open(&path).unwrap();
    schema::restore_github_v84_schema(&raw);
    schema::restore_pre101_subagent_preference(&raw);
    schema::restore_review_state_schema(&raw, 43);
    schema::restore_github_v166_schema(&raw);
    schema::restore_pre153_transcript_layout(&raw);
    schema::restore_pre185_materialized_sessions(&raw);
    raw.execute_batch(
        "DROP TABLE quota_reset_cache;
        DELETE FROM schema_migrations WHERE version >= 44;
        UPDATE schema_compatibility SET minimum_compatible_version = 43;
        DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 43;",
    )
    .unwrap();
    drop(raw);
    let connection = open(&path).unwrap();
    let state = schema::read_schema_state(&connection).unwrap();
    assert_eq!(state.revision, SCHEMA_VERSION);
    let floor: i64 = connection
        .query_row(
            "SELECT minimum_compatible_version FROM schema_compatibility",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(floor >= 44, "older JSON readers must be refused");
    connection
        .execute("INSERT INTO quota_reset_cache VALUES ('account', '{}')", [])
        .unwrap();
    drop(connection);
    forget_verified_schema(&path);
    let connection = open(&path).unwrap();
    let body: String = connection
        .query_row(
            "SELECT body FROM quota_reset_cache WHERE identity='account'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(body, "{}");
}

/// A deferred transaction that has already read cannot wait for the WAL write
/// lock: SQLite only calls the busy handler when the connection holds no
/// transaction, so the upgrade returns `SQLITE_BUSY` at once. Writer-capable
/// connections therefore begin IMMEDIATE (issue 1117).
// Hard-won: 3c668c3d: an activity write returned SQLITE_BUSY and stopped the API
#[test]
fn writer_connections_wait_for_a_concurrent_writer_instead_of_failing() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut recorder = open(&database).unwrap();
    let mut holder = open(&database).unwrap();
    let (holding_tx, holding) = sync_channel(1);
    let hold = thread::spawn(move || {
        let transaction = holder
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        holding_tx.send(()).unwrap();
        // Well under the writer's five-second busy timeout.
        thread::sleep(Duration::from_millis(300));
        transaction.commit().unwrap();
    });
    holding.recv().unwrap();

    let activity = ApiActivityState {
        state: "running".into(),
        details: None,
        is_idle: false,
        waiting_for_input: false,
        capacity_retry: false,
    };
    record_api_activities_with(
        &mut recorder,
        vec![("session-1".into(), activity.clone())],
        1_000,
    )
    .unwrap();
    hold.join().unwrap();

    let body: String = recorder
        .query_row(
            "SELECT body FROM api_session_activity WHERE session_id = ?1",
            ["session-1"],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(
        serde_json::from_str::<ApiActivityState>(&body).unwrap(),
        activity
    );
}

/// The `cfg(test)` `open_reader` alias must stay DEFERRED: fixture reads may
/// not take the write lock, or a reader would block the writer under test.
#[test]
fn test_reader_connections_keep_deferred_transactions() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let reader = open_reader(&database).unwrap();
    let snapshot = reader.unchecked_transaction().unwrap();
    let sessions: i64 = snapshot
        .query_row("SELECT count(*) FROM sessions", [], |row| row.get(0))
        .unwrap();
    assert_eq!(sessions, 1);

    let mut writer = open(&database).unwrap();
    let write = writer.transaction().unwrap();
    write
        .execute("DELETE FROM api_session_activity", [])
        .unwrap();
    write.commit().unwrap();
    drop(snapshot);
}

fn long_conversation() -> MaterializedSession {
    let mut projection = MaterializedSession::empty("history-window");
    projection.applied_event_ordinal = 2500;
    projection.applied_event_digest = event_digest(2500);
    projection.transcript = (1..=2500).map(|position| Arc::new(TranscriptItem {
        stable_id: format!("{}:{position:04}", if position % 100 == 1 { "user" } else { "agent" }), position,
        latest_content_event_ordinal: (position % 100 != 1).then_some(position), created_at_ms: position as i64,
        last_changed_at_ms: position as i64,
        body: if position % 100 == 1 {
            TranscriptBody::User { content: vec![serde_json::json!({"type":"text", "text":format!("request {position}")})] }
        } else {
            TranscriptBody::Agent { chunks: vec![serde_json::json!({"content":{"type":"text", "text":"answer ".repeat(50)}})], streaming: false }
        },
    })).collect();
    projection
}

// Hard-won: 312cdbd23: stale pending content made the live window load nearly all history.
// Hard-won: f7df24176: store queries split turns at elicitation replies and missed native prompts.
// Hard-won: 8c2f98de2: unread output outside the transcript window lost its mark.
#[test]
fn actor_history_window_keeps_open_streams_and_rehydrates_old_tools() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("history.sqlite3");
    let mut full = long_conversation();
    // An elicitation reply inside the old turn is not a turn start, and the
    // newest turn begins with a native prompt; store and trim must agree.
    full.transcript[50] = Arc::new(TranscriptItem {
        stable_id: format!("{}0051", mj_core::transcript::ELICITATION_REPLY_ITEM_PREFIX),
        body: TranscriptBody::User {
            content: vec![serde_json::json!({"type":"text", "text":"approve"})],
        },
        latest_content_event_ordinal: None,
        ..(*full.transcript[50]).clone()
    });
    Arc::make_mut(&mut full.transcript[2400]).stable_id = "native-user:2401".into();
    save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
    for pending in ["none", "tool", "stream"] {
        let mut full = full.clone();
        if let TranscriptBody::Agent { streaming, .. } =
            &mut Arc::make_mut(&mut full.transcript[1]).body
        {
            *streaming = pending == "stream";
        }
        if pending == "tool" {
            let mut tool = materialized_session(&full.session_id).transcript[2].clone();
            if let TranscriptBody::Tool { call, .. } = &mut Arc::make_mut(&mut tool).body {
                call.edit(|value| value["status"] = "in_progress".into());
            }
            full.transcript[2] = tool;
        }
        save_materialized_session_to(&path, &full).unwrap();
        let (loaded, window) = load_materialized_actor_projection_from(&path, &full.session_id)
            .unwrap()
            .unwrap();
        let mut trimmed = full.clone();
        let mut expected = ProjectionWindow::of(&full);
        expected.trim(&mut trimmed, PROJECTION_TAIL_ITEMS);
        assert_eq!(loaded, trimmed);
        assert_eq!(window, expected);
        assert_eq!(
            loaded.transcript.len(),
            if pending == "none" { 600 } else { 700 }
        );
        if pending != "none" {
            assert_eq!(&loaded.transcript[..100], &full.transcript[..100]);
            assert_eq!(loaded.transcript[100], full.transcript[1900]);
        }
        assert_eq!(window.provisional_title.as_deref(), Some("request 1"));
        assert_eq!(window.latest_turn_start_position, Some(2401));
        assert_eq!(
            load_materialized_session_from(&path, &full.session_id)
                .unwrap()
                .unwrap(),
            full,
            "the durable source for checkpoints must stay complete"
        );
    }
    // Completed tool rows can push every unread item outside the actor window.
    for interrupted in [false, true] {
        let mut history = long_conversation();
        let mut tool_body = materialized_session(&history.session_id).transcript[2]
            .body
            .clone();
        if let TranscriptBody::Tool { call, .. } = &mut tool_body {
            call.edit(|value| value["status"] = "completed".into());
        } else {
            panic!("tool fixture");
        }
        for item in &mut history.transcript {
            let item = Arc::make_mut(item);
            if !item.is_turn_start() && item.position != 2 {
                item.body = tool_body.clone();
                item.stable_id = format!("tool:{}", item.position);
                item.latest_content_event_ordinal = None;
            }
            if interrupted && item.position == 3 {
                item.body = TranscriptBody::System {
                    text: "Work interrupted".into(),
                };
                item.stable_id = format!("{}3", mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX);
            }
        }
        let expected = if interrupted { 3 } else { 2 };
        save_materialized_session_to(&path, &history).unwrap();
        let mut live = history.clone();
        let mut live_window = ProjectionWindow::of(&history);
        live_window.trim(&mut live, PROJECTION_TAIL_ITEMS);
        assert!(
            !live
                .transcript
                .iter()
                .any(|item| item.is_nonempty_agent_message() || item.is_work_interruption())
        );
        assert_eq!(live_window.latest_unread_event_ordinal, Some(expected));
        // This valid JSON is not a TranscriptBody. Loading all history would fail.
        open(&path).unwrap().execute("UPDATE materialized_transcript_items SET body_json = ?2 WHERE session_id = ?1 AND stable_id = 'tool:50'", params![&history.session_id, r#"{"kind":"unknown-old-row"}"#]).unwrap();
        for _restart in 0..2 {
            let (reloaded, window) =
                load_materialized_actor_projection_from(&path, &history.session_id)
                    .unwrap()
                    .unwrap();
            assert_eq!(window.latest_unread_event_ordinal, Some(expected));
            assert_eq!(window, live_window);
            assert_eq!(reloaded.transcript, live.transcript);
            let tail = mj_client::runtime_feed::SessionTail::of(&reloaded, &window, 0);
            assert_eq!(tail.window.latest_unread_event_ordinal, Some(expected));
        }
        assert!(load_materialized_session_from(&path, &history.session_id).is_err());
    }
}

#[test]
fn history_pages_have_no_gaps_across_position_ties_and_concurrent_appends() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("history.sqlite3");
    let mut full = long_conversation();
    // Streaming content revisions do not change a message's history position.
    for item in &mut full.transcript {
        let item = Arc::make_mut(item);
        item.position = item.position.div_ceil(2);
        if matches!(item.body, TranscriptBody::Agent { .. }) {
            item.latest_content_event_ordinal = Some(2500);
        }
    }
    for key in ["history-one", "history-two"] {
        full.transcript.push(Arc::new(TranscriptItem {
            stable_id: mj_core::transcript::message_item_id(key),
            position: 624,
            latest_content_event_ordinal: None,
            created_at_ms: 1000,
            last_changed_at_ms: 1000,
            body: TranscriptBody::Message {
                event: Box::new(mj_core::mailbox::MailboxEvent {
                    key: key.into(),
                    source: "session_message".into(),
                    wake: false,
                    created_at_ms: 900,
                    body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                        text: format!("{key}\nComplete historical text"),
                    },
                }),
            },
        }));
    }
    full.transcript
        .sort_by(|a, b| (a.position, &a.stable_id).cmp(&(b.position, &b.stable_id)));
    save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
    save_materialized_session_to(&path, &full).unwrap();
    let mut before = None;
    let mut pages = Vec::new();
    loop {
        let page = load_transcript_history_from(&path, &full.session_id, before.as_ref(), 127)
            .unwrap()
            .unwrap();
        assert!(page.items.len() <= 127);
        assert!(
            page.items
                .windows(2)
                .all(|pair| (pair[0].position, &pair[0].stable_id)
                    < (pair[1].position, &pair[1].stable_id))
        );
        pages.push(page.items);
        before = page.before;
        if pages.len() == 1 {
            let mut appended = full.clone();
            let mut item = (*full.transcript.last().unwrap().clone()).clone();
            item.stable_id = "new-message".into();
            item.position = 2501;
            item.latest_content_event_ordinal = Some(2501);
            appended.transcript.push(Arc::new(item));
            appended.applied_event_ordinal = 2501;
            appended.applied_event_digest = event_digest(2501);
            save_materialized_session_to(&path, &appended).unwrap();
        }
        if before.is_none() {
            break;
        }
    }
    let read: Vec<_> = pages.into_iter().rev().flatten().collect();
    assert_eq!(read, full.transcript);
    assert_eq!(
        load_transcript_history_from(&path, &full.session_id, None, usize::MAX)
            .unwrap()
            .unwrap()
            .items
            .len(),
        256
    );
    assert!(
        load_transcript_history_from(&path, "missing", None, 10)
            .unwrap()
            .is_none()
    );
}

#[test]
fn history_window_deduplicates_deliveries_after_their_row_leaves_the_live_tail() {
    use mj_core::relay::{RELAY_EVENT_FORMAT_V1, RelayCommand, RelayEvent, RelayObservation};
    let message = mj_core::mailbox::MailboxEvent {
        key: "old-delivery".into(),
        source: "session_message".into(),
        wake: true,
        created_at_ms: 200,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "The original message.\nStill complete.".into(),
        },
    };
    let review = mj_core::mailbox::MailboxEvent {
        key: "github:repo#7:review:1".into(),
        source: "github".into(),
        wake: true,
        created_at_ms: 200,
        body: mj_core::mailbox::MailboxEventBody::GithubReview {
            item_kind: mj_core::github_item::GithubItemKind::PullRequest,
            number: 7,
            title: "Delivery rows".into(),
            recipient: mj_core::mailbox::LifecycleRecipient::Creator,
            author: "coderabbitai[bot]".into(),
            body: String::new(),
            review_state: Some("commented".into()),
            repo: None,
        },
    };
    // A message has a row of its own; external events share one row per
    // delivery. Both must be found again when a replay names them.
    for (message, stable_id, body) in [
        (
            message.clone(),
            mj_core::transcript::message_item_id(&message.key),
            TranscriptBody::Message {
                event: Box::new(message.clone()),
            },
        ),
        (
            review,
            "system:mailbox:delivered:github:repo#7:review:1".to_owned(),
            TranscriptBody::System {
                text: "Mailbox events:\n  - Review on your PR #7".into(),
            },
        ),
    ] {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("message-history.sqlite3");
        let mut full = long_conversation();
        let original = Arc::new(TranscriptItem {
            stable_id,
            position: 3,
            latest_content_event_ordinal: None,
            created_at_ms: 300,
            last_changed_at_ms: 300,
            body,
        });
        full.transcript[2] = original.clone();
        save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
        save_materialized_session_to(&path, &full).unwrap();
        let (mut live, mut window) =
            load_materialized_actor_projection_from(&path, &full.session_id)
                .unwrap()
                .unwrap();
        for observation in [
            RelayObservation::MailboxEventsDelivered {
                event_keys: vec![message.key.clone()],
                path: mj_core::mailbox::MailboxDeliveryPath::ToolHook,
                prompt_command_id: None,
                hook_event: Some("PostToolUse".into()),
                events: vec![message.clone()],
                lease_id: Some("replayed-lease".into()),
                steering: None,
            },
            RelayObservation::CommandQueued {
                command_id: "mailbox-wake-replayed".into(),
                command: RelayCommand::MailboxWake {
                    events: vec![message.clone()],
                },
                created_at_ms: 5000,
                insert_at_front: false,
            },
        ] {
            assert!(
                !live
                    .transcript
                    .iter()
                    .any(|item| item.stable_id == original.stable_id)
            );
            let mut event = RelayEvent {
                format: RELAY_EVENT_FORMAT_V1,
                ordinal: live.applied_event_ordinal + 1,
                previous_digest: live.applied_event_digest.clone(),
                digest: String::new(),
                recorded_at_ms: 5000,
                command_id: None,
                observation,
            };
            event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
            let restored =
                load_projection_references_from(&path, &live, std::slice::from_ref(&event))
                    .unwrap();
            assert_eq!(restored, vec![original.clone()]);
            window.omitted_items -= restored.len();
            live.transcript.splice(0..0, restored);
            let mutation = mj_transcript::projection::project_relay_event(&live, &event)
                .unwrap()
                .mutation;
            assert!(mutation.transcript.is_empty());
            apply_projection_page_test(&path, &full.session_id, |page| {
                page.apply(
                    event.ordinal,
                    &event.previous_digest,
                    &event.digest,
                    &mutation,
                )
            })
            .unwrap();
            mj_transcript::projection::apply_committed_projection_event(
                &mut live, &event, mutation,
            )
            .unwrap();
            window.trim(&mut live, PROJECTION_TAIL_ITEMS);
            let saved = load_materialized_session_from(&path, &full.session_id)
                .unwrap()
                .unwrap();
            assert_eq!(saved.transcript.len(), full.transcript.len());
            assert_eq!(saved.transcript[2], original);
        }
    }
}

// Hard-won: 312cdbd23: late completion must preserve evicted tools and uniquely claim parked output.
#[test]
fn history_window_rehydrates_late_tool_updates_before_durable_projection() {
    use agent_client_protocol::v1::schema::{
        SessionUpdate, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields,
    };
    use mj_core::relay::{RELAY_EVENT_FORMAT_V1, RelayEvent, RelayObservation};
    {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("history.sqlite3");
        let mut full = long_conversation();
        let mut old_tool = materialized_session(&full.session_id).transcript[2].clone();
        let output = "old output ".repeat(10_000);
        let raw_output = serde_json::json!({"partial": output});
        if let TranscriptBody::Tool { call, .. } = &mut Arc::make_mut(&mut old_tool).body {
            call.edit(|value| {
                value["status"] = "completed".into();
                value["rawOutput"] = raw_output.clone();
            });
        }
        full.transcript[2] = old_tool.clone();
        save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
        save_materialized_session_to(&path, &full).unwrap();
        let (mut live, mut window) =
            load_materialized_actor_projection_from(&path, &full.session_id)
                .unwrap()
                .unwrap();
        assert!(
            !live
                .transcript
                .iter()
                .any(|item| item.stable_id == old_tool.stable_id)
        );
        let fields = ToolCallUpdateFields::new()
            .status(ToolCallStatus::Completed)
            .title("Late result");
        let mut event = RelayEvent {
            format: RELAY_EVENT_FORMAT_V1,
            ordinal: 2501,
            previous_digest: full.applied_event_digest.clone(),
            digest: String::new(),
            recorded_at_ms: 5000,
            command_id: None,
            observation: RelayObservation::SessionUpdate {
                update: Box::new(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
                    "call-1", fields,
                ))),
            },
        };
        event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
        let restored =
            load_projection_references_from(&path, &live, std::slice::from_ref(&event)).unwrap();
        assert_eq!(restored.len(), 1);
        assert!(restored.contains(&old_tool));
        window.omitted_items -= restored.len();
        live.transcript.splice(0..0, restored);
        assert!(
            load_projection_references_from(&path, &live, std::slice::from_ref(&event))
                .unwrap()
                .is_empty()
        );
        let mutation = mj_transcript::projection::project_relay_event(&live, &event)
            .unwrap()
            .mutation;
        apply_projection_page_test(&path, &full.session_id, |page| {
            page.apply(
                event.ordinal,
                &event.previous_digest,
                &event.digest,
                &mutation,
            )
        })
        .unwrap();
        mj_transcript::projection::apply_committed_projection_event(&mut live, &event, mutation)
            .unwrap();
        window.trim(&mut live, PROJECTION_TAIL_ITEMS);
        let saved = load_materialized_session_from(&path, &full.session_id)
            .unwrap()
            .unwrap();
        assert_eq!(saved.transcript.len(), 2500);
        let tool = saved
            .transcript
            .iter()
            .find(|item| item.stable_id == old_tool.stable_id)
            .unwrap();
        assert_eq!(tool.position, old_tool.position);
        assert_eq!(tool.created_at_ms, old_tool.created_at_ms);
        let TranscriptBody::Tool {
            call,
            terminal_outputs,
            terminal_refs,
            ..
        } = &tool.body
        else {
            panic!("tool remains a tool")
        };
        let call = call.value();
        assert_eq!(call["title"], "Late result");
        assert_eq!(call["rawOutput"], raw_output);
        assert!(terminal_refs.is_empty());
        assert!(terminal_outputs.is_empty());
        assert!(
            !live
                .transcript
                .iter()
                .any(|item| item.stable_id == old_tool.stable_id)
        );
        assert_eq!(
            live.transcript.len() + window.omitted_items,
            saved.transcript.len()
        );
    }
}

// Hard-won: 83536df64: evicting an unfinished tool's turn separated it from its parked terminal output
#[test]
fn history_window_keeps_pending_turn_for_late_completion() {
    use agent_client_protocol::v1::schema::{
        SessionUpdate, ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields,
    };
    use mj_core::relay::{RELAY_EVENT_FORMAT_V1, RelayEvent, RelayObservation};
    for raw_earlier in [false, true] {
        for standalone in [false, true] {
            let directory = tempfile::tempdir().unwrap();
            let path = directory.path().join("history.sqlite3");
            let mut full = long_conversation();
            let mut tool = materialized_session(&full.session_id).transcript[2].clone();
            let output = "late output ".repeat(10_000);
            let raw = serde_json::json!({"exit_code":0,"output":output.as_bytes()});
            if let TranscriptBody::Tool {
                call,
                terminal_refs,
                ..
            } = &mut Arc::make_mut(&mut tool).body
            {
                call.edit(|value| {
                    value["status"] = "pending".into();
                    value["rawOutput"] = if raw_earlier {
                        raw.clone()
                    } else {
                        serde_json::Value::Null
                    };
                });
                assert!(terminal_refs.is_empty());
            }
            full.transcript[2] = tool.clone();
            let record = mj_core::state::TerminalOutputRecord {
                terminal_id: "late-terminal".into(),
                output: output.clone().into(),
                truncated: false,
                exit_code: Some(0),
                signal: None,
            };
            let fallback =
                mj_core::acp::fallback_terminal_tool_call("late-terminal", "cargo test".into())
                    .status(ToolCallStatus::Completed);
            let (parked_id, body) = if standalone {
                (
                    "terminal:late-terminal".to_owned(),
                    TranscriptBody::terminal_output(record),
                )
            } else {
                (
                    format!("tool:{}", fallback.tool_call_id),
                    TranscriptBody::Tool {
                        call: serde_json::to_value(fallback).unwrap().into(),
                        terminal_outputs: vec![record],
                        terminal_refs: vec!["late-terminal".into()],
                        presentation: None,
                    },
                )
            };
            full.transcript[3] = Arc::new(TranscriptItem {
                stable_id: parked_id.clone(),
                position: 4,
                latest_content_event_ordinal: None,
                created_at_ms: 1200,
                last_changed_at_ms: 1400,
                body,
            });
            save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
            save_materialized_session_to(&path, &full).unwrap();
            let (mut live, mut window) =
                load_materialized_actor_projection_from(&path, &full.session_id)
                    .unwrap()
                    .unwrap();
            assert!(live.transcript.contains(&tool));
            assert!(
                live.transcript
                    .iter()
                    .any(|item| item.stable_id == parked_id)
            );
            let mut fields = ToolCallUpdateFields::new().status(ToolCallStatus::Completed);
            if !raw_earlier {
                fields = fields.raw_output(raw);
            }
            let mut event = RelayEvent {
                format: RELAY_EVENT_FORMAT_V1,
                ordinal: 2501,
                previous_digest: full.applied_event_digest.clone(),
                digest: String::new(),
                recorded_at_ms: 5000,
                command_id: None,
                observation: RelayObservation::SessionUpdate {
                    update: Box::new(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
                        "call-1", fields,
                    ))),
                },
            };
            event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
            assert!(
                load_projection_references_from(&path, &live, std::slice::from_ref(&event))
                    .unwrap()
                    .is_empty()
            );
            let mutation = mj_transcript::projection::project_relay_event(&live, &event)
                .unwrap()
                .mutation;
            apply_projection_page_test(&path, &full.session_id, |page| {
                page.apply(
                    event.ordinal,
                    &event.previous_digest,
                    &event.digest,
                    &mutation,
                )
            })
            .unwrap();
            mj_transcript::projection::apply_committed_projection_event(
                &mut live, &event, mutation,
            )
            .unwrap();
            let saved = load_materialized_session_from(&path, &full.session_id)
                .unwrap()
                .unwrap();
            for projection in [&live, &saved] {
                let owner = projection
                    .transcript
                    .iter()
                    .find(|item| item.stable_id == tool.stable_id)
                    .unwrap();
                let TranscriptBody::Tool {
                    terminal_outputs,
                    terminal_refs,
                    ..
                } = &owner.body
                else {
                    panic!("owner remains tool")
                };
                assert_eq!(terminal_refs, &["late-terminal"]);
                assert_eq!(terminal_outputs[0].output.text(), output);
                assert!(
                    !projection
                        .transcript
                        .iter()
                        .any(|item| item.stable_id == parked_id)
                );
            }
            window.trim(&mut live, PROJECTION_TAIL_ITEMS);
            let (loaded, loaded_window) =
                load_materialized_actor_projection_from(&path, &full.session_id)
                    .unwrap()
                    .unwrap();
            assert_eq!(live, loaded);
            assert_eq!(window, loaded_window);
            assert_eq!(
                live.transcript.len() + window.omitted_items,
                saved.transcript.len()
            );
        }
    }
}

#[test]
fn target_access_survives_lifecycle_updates_and_changes_with_the_target() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("target-runtime.sqlite3");
    let mut record = session("runtime-session", "project");
    let template: mj_core::config::TargetTemplate = serde_json::from_str(
        r#"{"kind":"ssh-podman","host":"original.test","user":"builder","identity_file":"/keys/id","extra_args":["-p","2222"],"image":"test"}"#
    ).unwrap();
    record.target_runtime = Some((&template).into());
    std::sync::Arc::make_mut(record.target_runtime.as_mut().unwrap()).tool_cache =
        Some(mj_core::state::ToolCachePlacement {
            host: "ssh:builder@original.test".into(),
            directory: "/fast/shared native caches".into(),
            nx_home: "/home/hel/.nx".into(),
        });
    record.target = Some(Box::new(TargetLocator::SshPodman {
        host: "original.test".into(),
        container_id: "original-container".into(),
        workspace_storage: Default::default(),
        borrowed_from: None,
    }));
    record.project = Some(std::sync::Arc::new(
        mj_core::repository::ProjectBundleSnapshot {
            bundle: mj_core::config::ProjectBundle {
                primary_repo: "source".into(),
                repositories: vec![mj_core::config::ProjectRepository {
                    id: "source".into(),
                    github: Some("acme/source".into()),
                    local: None,
                    destination: "source".into(),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
            identities: BTreeMap::from([(
                "source".into(),
                mj_core::repository::RepositoryIdentity::Github("acme".into(), "source".into()),
            )]),
            network_sources: Default::default(),
            plain_directories: Default::default(),
        },
    ));
    let project_json = serde_json::to_string(record.project.as_deref().unwrap()).unwrap();
    let runtime_json = serde_json::to_string(record.target_runtime.as_deref().unwrap()).unwrap();
    save_session_to(&database, &record).unwrap();
    let stored: (String, String) = open_reader(&database)
        .unwrap()
        .query_row(
            "SELECT project_json, target_runtime_json FROM sessions WHERE session_id=?1",
            [&record.id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .unwrap();
    assert_eq!(stored, (project_json.clone(), runtime_json.clone()));
    let loaded = load_state_from(&database).unwrap();
    let loaded_record = &loaded.sessions[&record.id];
    assert_eq!(
        serde_json::to_string(&loaded_record.project).unwrap(),
        project_json
    );
    assert_eq!(
        serde_json::to_string(&loaded_record.target_runtime).unwrap(),
        runtime_json
    );
    let mut interns = state_io::SessionInterns::from_state(&loaded).unwrap();
    let refreshed = state_io::load_session_interned_with(
        &open_reader(&database).unwrap(),
        &record.id,
        &mut interns,
        &crate::database::state_io::configured_sessions_root(),
    )
    .unwrap()
    .unwrap();
    assert!(std::sync::Arc::ptr_eq(
        loaded_record.project.as_ref().unwrap(),
        refreshed.project.as_ref().unwrap(),
    ));
    assert!(std::sync::Arc::ptr_eq(
        loaded_record.target_runtime.as_ref().unwrap(),
        refreshed.target_runtime.as_ref().unwrap(),
    ));

    record.state = SessionState::Error;
    save_lifecycle_session_to(&database, &record).unwrap();
    // The database's failure trigger advances the generation on the state change.
    record.failure_generation += 1;
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id],
        record
    );
    record.target_runtime = Some((&mj_core::config::TargetTemplate::LocalBare).into());
    record.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: PathBuf::from("/new").join(&record.id),
    }));
    save_lifecycle_session_to(&database, &record).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions[&record.id],
        record
    );
}

/// A child's report is recorded once per turn and replaced by the next turn's,
/// and it goes away with the child's relation.
#[test]
fn a_subagent_report_is_kept_once_per_turn_and_leaves_with_its_child() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("state.sqlite3");
    let (_parent, child) = subagent_pair(&path);
    let handback = |command_id: &str, message: &str| mj_core::subagent::SubagentHandback {
        command_id: command_id.into(),
        message: message.into(),
        recorded_at_ms: 1,
    };
    assert_eq!(
        load_subagent_report_from(&path, &child.id).unwrap(),
        mj_core::subagent::SubagentReport::default()
    );
    assert!(record_subagent_handback_to(&path, &child.id, &handback("turn-1", "first")).unwrap());
    assert!(
        !record_subagent_handback_to(&path, &child.id, &handback("turn-1", "again")).unwrap(),
        "a second report for the same turn is refused"
    );
    // Hard-won: 540e61a0d: a restart continuation could overwrite its turn's report.
    let recovered = mj_core::continuation::restart_continuation_id("turn-1");
    assert!(
        !record_subagent_handback_to(&path, &child.id, &handback(&recovered, "again")).unwrap(),
        "a restart continuation is the same turn"
    );
    assert!(record_subagent_handback_to(&path, &child.id, &handback("turn-2", "next")).unwrap());
    assert_eq!(
        load_subagent_report_from(&path, &child.id)
            .unwrap()
            .handback,
        Some(handback("turn-2", "next"))
    );

    let mut state = load_state_from(&path).unwrap();
    state.subagents.remove(&child.id);
    state.sessions.remove(&child.id);
    super::sessions::delete_session_from(&path, &child.id).unwrap();
    save_state_to(&path, &state).unwrap();
    assert_eq!(
        load_subagent_report_from(&path, &child.id).unwrap(),
        mj_core::subagent::SubagentReport::default(),
        "the report leaves with its child"
    );
}

/// A parent's suspend lists the children it stopped on the parent, in the
/// order it stopped them. A suspend that runs again after a restart updates a
/// child already listed instead of listing it twice, a full state save from
/// any controller copy leaves the list alone, and the list goes with the
/// parent's record.
#[test]
fn a_parents_stopped_sub_agents_are_listed_once_and_leave_with_the_parent() {
    use mj_core::subagent::StoppedSubagent;

    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("state.sqlite3");
    let (parent, child) = subagent_pair(&path);
    let stopped = |id: &str, handed_back: bool| StoppedSubagent {
        child_session_id: id.into(),
        title: format!("title {id}"),
        task: Some("say ready".into()),
        handed_back,
    };
    assert!(
        load_stopped_subagents_from(&path, &parent.id)
            .unwrap()
            .is_empty()
    );
    record_stopped_subagents_to(
        &path,
        &parent.id,
        &[stopped(&child.id, false), stopped("other-child", true)],
    )
    .unwrap();
    record_stopped_subagents_to(&path, &parent.id, &[stopped(&child.id, true)]).unwrap();
    assert_eq!(
        load_stopped_subagents_from(&path, &parent.id).unwrap(),
        [stopped(&child.id, true), stopped("other-child", true)]
    );

    // The child's own record is gone; a full save of that state keeps the list.
    let mut state = load_state_from(&path).unwrap();
    state.subagents.remove(&child.id);
    state.sessions.remove(&child.id);
    super::sessions::delete_session_from(&path, &child.id).unwrap();
    save_state_to(&path, &state).unwrap();
    assert_eq!(
        load_stopped_subagents_from(&path, &parent.id)
            .unwrap()
            .len(),
        2
    );

    delete_session_from(&path, &parent.id).unwrap();
    assert!(
        load_stopped_subagents_from(&path, &parent.id)
            .unwrap()
            .is_empty()
    );
}

/// Once the parent's relay has taken the note, only the children it named
/// are forgotten: one listed after the note was built waits for the next.
#[test]
fn delivering_the_note_clears_only_the_sub_agents_it_named() {
    use mj_core::subagent::StoppedSubagent;

    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("state.sqlite3");
    let (parent, _child) = subagent_pair(&path);
    let stopped = |id: &str| StoppedSubagent {
        child_session_id: id.into(),
        title: id.into(),
        task: None,
        handed_back: false,
    };
    record_stopped_subagents_to(&path, &parent.id, &[stopped("a"), stopped("b")]).unwrap();
    clear_stopped_subagents_from(&path, &parent.id, &["a".to_owned()]).unwrap();
    assert_eq!(
        load_stopped_subagents_from(&path, &parent.id).unwrap(),
        [stopped("b")]
    );
    clear_stopped_subagents_from(&path, &parent.id, &["b".to_owned(), "c".to_owned()]).unwrap();
    assert!(
        load_stopped_subagents_from(&path, &parent.id)
            .unwrap()
            .is_empty()
    );
}

/// The ordinal of the parent's newest prompt is recorded only for a sub-agent
/// child, and a late write for an older prompt never moves it back.
// Hard-won: a91cfd04: a parent reported a just-started child complete before its turn was stored
#[test]
fn a_subagent_prompt_ordinal_is_kept_for_children_and_only_moves_forward() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("state.sqlite3");
    let (parent, child) = subagent_pair(&path);
    record_subagent_prompt_to(&path, &child.id, 20).unwrap();
    record_subagent_prompt_to(&path, &child.id, 45).unwrap();
    record_subagent_prompt_to(&path, &child.id, 30).unwrap();
    assert_eq!(
        load_subagent_report_from(&path, &child.id)
            .unwrap()
            .awaited_ordinal,
        Some(45)
    );
    record_subagent_prompt_to(&path, &parent.id, 7).unwrap();
    assert_eq!(
        load_subagent_report_from(&path, &parent.id).unwrap(),
        mj_core::subagent::SubagentReport::default(),
        "a session that is not a child records nothing"
    );
}

/// Migration 53 rebuilds `sessions` so its state constraint admits a parked
/// sub-agent. The rebuild keeps every row, column and trigger of the table,
/// and raises the compatibility floor: an older build reads a session state it
/// does not know as a broken store, so it must refuse this one.
#[test]
fn the_parked_state_migration_keeps_every_session_and_refuses_older_builds() {
    // Other tests install subscribers that make tracing cache "no interest"
    // in the migration event, so the log is checked alone, in a child with a
    // global subscriber (the same shape as the worker-source pinning test).
    const CHILD: &str = "MJ_PARKED_MIGRATION_LOG_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            "the_parked_state_migration_keeps_every_session_and_refuses_older_builds",
        ))
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("parked-migration.sqlite3");
    let mut old = session("old-session", "project-1");
    old.launch_branch = Some("main".into());
    save_session_to(&database, &old).unwrap();

    // Put the store back at revision 52, whose constraint has no `parked`.
    let raw = Connection::open(&database).unwrap();
    schema::restore_github_v84_schema(&raw);
    schema::restore_pre101_subagent_preference(&raw);
    schema::restore_review_state_schema(&raw, 52);
    schema::restore_github_v166_schema(&raw);
    schema::restore_pre153_transcript_layout(&raw);
    schema::restore_pre185_materialized_sessions(&raw);
    raw.execute_batch(
        "PRAGMA writable_schema = ON;
         UPDATE sqlite_schema
            SET sql = replace(replace(sql, '''startup-cleanup'',', ''), '''stopped'',''parked'',''lost'',', '''stopped'',''lost'',')
          WHERE type = 'table' AND name = 'sessions';
         PRAGMA writable_schema = OFF;
         DELETE FROM schema_migrations WHERE version >= 53;
         UPDATE schema_compatibility SET minimum_compatible_version = 49;
         DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 52;",
    )
    .unwrap();
    drop(raw);
    let raw = Connection::open(&database).unwrap();
    assert!(
        raw.execute("UPDATE sessions SET state = 'parked'", [])
            .is_err(),
        "the rolled-back store refuses the new state"
    );
    drop(raw);
    schema::forget_verified_schema(&database);

    let log = crate::test_log::CapturedLog::default();
    tracing::subscriber::set_global_default(log.clone()).expect("the only global subscriber");
    let connection = open(&database).unwrap();
    let logged: Vec<String> = log
        .at_or_above(tracing::Level::INFO)
        .into_iter()
        .filter(|event| event.contains("database migrations applied"))
        .collect();
    assert_eq!(logged.len(), 1, "{logged:#?}");
    assert!(
        logged[0].contains("database migrations applied")
            && logged[0].contains("from_revision=52")
            && logged[0].contains(&format!("to_revision={SCHEMA_VERSION}")),
        "{logged:#?}"
    );
    let state = schema::read_schema_state(&connection).unwrap();
    assert_eq!(state.revision, SCHEMA_VERSION);
    let floor: i64 = connection
        .query_row(
            "SELECT minimum_compatible_version FROM schema_compatibility",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert!(floor >= 53, "builds predating parked sessions are refused");
    let triggers: i64 = connection
        .query_row(
            "SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND name IN ('api_session_error_updated','api_session_error_inserted')",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(
        triggers, 0,
        "generic error triggers are retired by migration 57"
    );
    assert!(
        !connection
            .prepare("PRAGMA foreign_key_check")
            .unwrap()
            .exists([])
            .unwrap()
    );
    drop(connection);

    let loaded = load_state_from(&database).unwrap();
    assert_eq!(
        loaded.sessions["old-session"].launch_branch.as_deref(),
        Some("main")
    );
    let mut parked = loaded.sessions["old-session"].clone();
    parked.state = SessionState::Parked;
    save_lifecycle_session_to(&database, &parked).unwrap();
    assert_eq!(
        load_state_from(&database).unwrap().sessions["old-session"].state,
        SessionState::Parked
    );
}

#[test]
fn oracle_choice_and_profile_preference_survive_reopen_and_rename() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("oracle-choice.sqlite3");
    let mut record = session("advisor-parent", "project");
    record.oracle = false;
    record.oracle_choice = Some(Box::new(mj_core::config::SubagentChoice {
        model: "advisor".into(),
        effort: Some("high".into()),
    }));
    save_new_session_to(&path, &record, None, true, false).unwrap();
    let state = load_state_from(&path).unwrap();
    assert_eq!(
        state.last_oracle_choices.get(&record.last_profile),
        Some(&false)
    );
    assert!(!state.sessions[&record.id].oracle);
    assert_eq!(
        state.sessions[&record.id].oracle_choice,
        record.oracle_choice
    );
    rename_profile_references_at(&path, &record.last_profile, "renamed").unwrap();
    let renamed = load_state_from(&path).unwrap();
    assert_eq!(renamed.last_oracle_choices.get("renamed"), Some(&false));
    assert!(
        !renamed
            .last_oracle_choices
            .contains_key(&record.last_profile)
    );
}

#[test]
fn schema_orchestrator_policy_survives_reopen_and_profile_rename() {
    use mj_core::subagent::SubagentPolicy;
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("orchestrators.sqlite3");
    let mut record = session("parent", "project");
    record.subagents = Some(SubagentPolicy::Mjolnir {
        orchestrators: true,
        straightforward: None,
        subtle: None,
    });
    save_new_session_to(&path, &record, None, true, false).unwrap();
    let state = load_state_from(&path).unwrap();
    assert!(
        state.sessions[&record.id]
            .subagents
            .as_ref()
            .unwrap()
            .orchestrators_enabled()
    );
    assert!(state.last_subagent_policies[&record.last_profile].orchestrators_enabled());

    rename_profile_references_at(&path, &record.last_profile, "renamed").unwrap();
    let renamed = load_state_from(&path).unwrap();
    assert!(renamed.last_subagent_policies["renamed"].orchestrators_enabled());
    assert!(
        !renamed
            .last_subagent_policies
            .contains_key(&record.last_profile)
    );

    let mut record = renamed.sessions[&record.id].clone();
    record.subagents = Some(SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    save_new_session_to(&path, &record, None, true, false).unwrap();
    let disabled = load_state_from(&path).unwrap();
    assert!(
        !disabled.sessions[&record.id]
            .subagents
            .as_ref()
            .unwrap()
            .orchestrators_enabled()
    );
    assert!(!disabled.last_subagent_policies["renamed"].orchestrators_enabled());
}

#[test]
fn accepted_session_policy_survives_reopen_and_only_creation_changes_the_default() {
    use mj_core::subagent::SubagentPolicy;
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    open(&path)
        .unwrap()
        .execute(
            "INSERT INTO subagent_preference(profile_id, policy) VALUES('', ?1)",
            [serde_json::to_string(&SubagentPolicy::Native).unwrap()],
        )
        .unwrap();
    let mut parent = session("fixed-parent", "project");
    let fixed = SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: Some(Box::new(mj_core::config::SubagentChoice {
            model: "gpt-6-luna".into(),
            effort: Some("max".into()),
        })),
        subtle: None,
    };
    parent.subagents = Some(fixed.clone());
    save_new_session_to(&path, &parent, None, true, true).unwrap();
    let state = load_state_from(&path).unwrap();
    assert_eq!(state.last_subagent_policies.get("codex"), Some(&fixed));
    assert_eq!(
        state.last_subagent_policies.get(""),
        Some(&SubagentPolicy::Native)
    );
    assert_eq!(
        state.last_subagent_policy_for("unseen-profile"),
        SubagentPolicy::Native
    );
    assert_eq!(state.sessions[&parent.id].subagents, Some(fixed.clone()));
    let mut other_profile = session("other-profile", "project");
    other_profile.last_profile = "codex-alt".into();
    other_profile.subagents = Some(SubagentPolicy::Native);
    save_new_session_to(&path, &other_profile, None, true, true).unwrap();
    let state = load_state_from(&path).unwrap();
    assert_eq!(state.last_subagent_policies.get("codex"), Some(&fixed));
    assert_eq!(
        state.last_subagent_policies.get("codex-alt"),
        Some(&SubagentPolicy::Native)
    );
    let mut child = session("child", "project");
    child.subagents = Some(SubagentPolicy::None);
    save_session_to(&path, &child).unwrap();
    parent.title = "resumed parent".into();
    save_session_to(&path, &parent).unwrap();
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("codex"),
        Some(&fixed)
    );
    // An explicit unattended create keeps the accepted session policy but
    // cannot replace the interactive choice or host-size preselection.
    let mut unattended = session("unattended", "project");
    unattended.subagents = Some(SubagentPolicy::Native);
    save_new_session_to(
        &path,
        &unattended,
        Some((
            "builder".into(),
            HostContainerSize {
                cpus: 16,
                memory_bytes: 64,
            },
        )),
        false,
        false,
    )
    .unwrap();
    let state = load_state_from(&path).unwrap();
    assert_eq!(state.last_subagent_policies.get("codex"), Some(&fixed));
    assert_eq!(
        state.sessions["unattended"].subagents,
        Some(SubagentPolicy::Native)
    );
    assert!(!state.container_sizes.contains_key("builder"));
    // Interactive defaults and the container-size default are independent.
    // Checking the broader launch-choice flag does not opt into saving size.
    let mut interactive_without_size = session("interactive-without-size", "project");
    interactive_without_size.harness_kind = HarnessKind::Dsh;
    interactive_without_size.last_profile = "dsh".into();
    interactive_without_size.subagents = Some(SubagentPolicy::Native);
    save_new_session_to(
        &path,
        &interactive_without_size,
        Some((
            "builder".into(),
            HostContainerSize {
                cpus: 16,
                memory_bytes: 64,
            },
        )),
        true,
        false,
    )
    .unwrap();
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("dsh"),
        Some(&SubagentPolicy::Native)
    );
    assert!(
        !load_state_from(&path)
            .unwrap()
            .container_sizes
            .contains_key("builder")
    );
    let mut interactive_with_size = session("interactive-with-size", "project");
    interactive_with_size.harness_kind = HarnessKind::Dsh;
    interactive_with_size.last_profile = "dsh".into();
    interactive_with_size.subagents = Some(SubagentPolicy::Native);
    save_new_session_to(
        &path,
        &interactive_with_size,
        Some((
            "builder".into(),
            HostContainerSize {
                cpus: 16,
                memory_bytes: 64,
            },
        )),
        true,
        true,
    )
    .unwrap();
    assert_eq!(
        load_state_from(&path).unwrap().container_sizes["builder"],
        HostContainerSize {
            cpus: 16,
            memory_bytes: 64,
        }
    );
    // Each profile remembers its own accepted policy, including DSH choices.
    let mut dsh = session("dsh-none", "project");
    dsh.harness_kind = HarnessKind::Dsh;
    dsh.last_profile = "dsh".into();
    dsh.subagents = Some(SubagentPolicy::None);
    save_new_session_to(&path, &dsh, None, true, true).unwrap();
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("dsh"),
        Some(&SubagentPolicy::None)
    );
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("codex"),
        Some(&fixed)
    );
    let plain = SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    };
    let mut dsh = session("dsh-mjolnir", "project");
    dsh.harness_kind = HarnessKind::Dsh;
    dsh.last_profile = "dsh".into();
    dsh.subagents = Some(plain.clone());
    save_new_session_to(&path, &dsh, None, true, true).unwrap();
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("dsh"),
        Some(&plain)
    );
    let mut next = session("next", "project");
    next.subagents = Some(SubagentPolicy::None);
    save_new_session_to(&path, &next, None, true, true).unwrap();
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("codex"),
        Some(&SubagentPolicy::None)
    );
    assert_eq!(
        load_state_from(&path).unwrap().sessions[&parent.id].subagents,
        Some(fixed)
    );
    let connection = open(&path).unwrap();
    for (json, expected) in [
        (
            r#"{"mode":"all_models"}"#,
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (
            r#"{"mode":"single_model","model":"old","effort":"high"}"#,
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (
            r#"{"mode":"single_model","model":"old","effort":"adaptive"}"#,
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        (
            "true",
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ),
        ("false", SubagentPolicy::Native),
    ] {
        connection
            .execute(
                "UPDATE sessions SET subagents=?1 WHERE session_id=?2",
                params![json, parent.id],
            )
            .unwrap();
        connection
            .execute(
                "UPDATE subagent_preference SET policy=?1 WHERE profile_id='codex'",
                [json],
            )
            .unwrap();
        let state = load_state_from(&path).unwrap();
        assert_eq!(state.sessions[&parent.id].subagents, Some(expected.clone()));
        assert_eq!(state.last_subagent_policies.get("codex"), Some(&expected));
    }
}

#[test]
fn profile_rename_moves_remembered_choice_atomically_and_idempotently() {
    use mj_core::subagent::SubagentPolicy;

    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("rename-profile.sqlite3");
    let mut old = session("old-profile-session", "project");
    old.last_profile = "old-profile".into();
    old.subagents = Some(SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    save_new_session_to(&path, &old, None, true, true).unwrap();
    let mut destination = session("new-profile-session", "project");
    destination.last_profile = "new-profile".into();
    destination.subagents = Some(SubagentPolicy::None);
    save_new_session_to(&path, &destination, None, true, true).unwrap();

    assert_eq!(
        rename_profile_references_at(&path, "old-profile", "new-profile").unwrap(),
        1
    );
    let state = load_state_from(&path).unwrap();
    assert_eq!(state.sessions[&old.id].last_profile, "new-profile");
    assert_eq!(
        state.last_subagent_policies.get("new-profile"),
        old.subagents.as_ref()
    );
    assert!(!state.last_subagent_policies.contains_key("old-profile"));
    assert_eq!(
        rename_profile_references_at(&path, "old-profile", "new-profile").unwrap(),
        0
    );
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("new-profile"),
        old.subagents.as_ref()
    );
    assert_eq!(
        rename_profile_references_at(&path, "new-profile", "new-profile").unwrap(),
        0
    );
    assert_eq!(
        load_state_from(&path)
            .unwrap()
            .last_subagent_policies
            .get("new-profile"),
        old.subagents.as_ref()
    );
}

#[test]
fn committed_profile_preferences_track_insert_overwrite_rename_rollback_and_delete() {
    const CHILD: &str = "MJ_COMMITTED_PROFILE_PREFERENCE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            "committed_profile_preferences_track_insert_overwrite_rename_rollback_and_delete",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }

    use mj_core::subagent::SubagentPolicy;
    let _writer = install_isolated_test_writer();
    let committed = || committed_state().unwrap().unwrap();
    submit_database_write("seed_legacy_profile_preference", |connection| {
        connection.execute(
            "INSERT INTO subagent_preference(profile_id, policy) VALUES('', ?1)",
            [serde_json::to_string(&SubagentPolicy::Native)?],
        )?;
        Ok(())
    })
    .unwrap();
    assert_eq!(
        committed().state.last_subagent_policies.get(""),
        Some(&SubagentPolicy::Native)
    );

    let mut first = session("profile-choice-one", "project");
    first.subagents = Some(SubagentPolicy::None);
    save_new_session(&first, None, Some("codex"), false).unwrap();
    assert_eq!(
        committed().state.last_subagent_policies.get("codex"),
        Some(&SubagentPolicy::None)
    );
    let mut second = session("profile-choice-two", "project");
    second.subagents = Some(SubagentPolicy::Native);
    save_new_session(&second, None, Some("codex"), false).unwrap();
    assert_eq!(
        committed().state.last_subagent_policies.get("codex"),
        Some(&SubagentPolicy::Native)
    );
    assert_eq!(
        committed().state.last_subagent_policies.get(""),
        Some(&SubagentPolicy::Native)
    );

    // Another launch can resolve an inherited policy before the first explicit
    // launch commits. Its session keeps that policy and the saved value wins.
    let mut inherited = session("profile-choice-inherited", "project");
    inherited.subagents = Some(SubagentPolicy::None);
    inherited.oracle = !second.oracle;
    let saved = save_new_session_with_preferences(
        &inherited,
        None,
        NewSessionPreferences {
            remember_launch_choices: true,
            remember_container_size: false,
            subagent_policy: SubagentPreferenceWrite::IfAbsent,
            replace_oracle: false,
            preference_key: Some("codex".into()),
        },
    )
    .unwrap();
    assert!(!saved.subagent_policy);
    assert!(!saved.oracle);
    let snapshot = committed();
    let state = &snapshot.state;
    assert_eq!(state.sessions[&inherited.id].subagents, inherited.subagents);
    assert_eq!(state.sessions[&inherited.id].oracle, inherited.oracle);
    assert_eq!(
        state.last_subagent_policies.get("codex"),
        Some(&SubagentPolicy::Native)
    );
    assert_eq!(state.last_oracle_choices.get("codex"), Some(&second.oracle));

    rename_profile_references("codex", "codex-renamed").unwrap();
    assert_eq!(
        committed()
            .state
            .last_subagent_policies
            .get("codex-renamed"),
        Some(&SubagentPolicy::Native)
    );
    assert!(
        !committed()
            .state
            .last_subagent_policies
            .contains_key("codex")
    );
    assert_eq!(
        committed().state.last_subagent_policies.get(""),
        Some(&SubagentPolicy::Native)
    );

    submit_database_write("rollback_profile_preference", |connection| {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE subagent_preference SET policy='true' WHERE profile_id='codex-renamed';
             ROLLBACK;",
        )?;
        Ok(())
    })
    .unwrap();
    assert_eq!(
        committed()
            .state
            .last_subagent_policies
            .get("codex-renamed"),
        Some(&SubagentPolicy::Native)
    );

    submit_database_write("delete_profile_preference", |connection| {
        connection.execute(
            "DELETE FROM subagent_preference WHERE profile_id='codex-renamed'",
            [],
        )?;
        Ok(())
    })
    .unwrap();
    assert!(
        !committed()
            .state
            .last_subagent_policies
            .contains_key("codex-renamed")
    );
    assert_eq!(
        committed().state.last_subagent_policy_for("codex-renamed"),
        SubagentPolicy::Native
    );
}

/// A converted session's bundle may already be an alias of another project in
/// the catalog. The context then holds the canonical project, and rebinding
/// reports it so the resumed record can follow (resume publication rejects a
/// record whose bundle differs from its context).
// Hard-won: cb051da9: canonical bundle aliases made imported session resume publication fail
#[test]
fn rebinding_to_an_aliased_bundle_reports_the_canonical_project() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    record_prompt_to(
        &database,
        "session-1",
        "project-1",
        1,
        Some("2026-08-12T00:00:00Z"),
        "fix parser",
    )
    .unwrap();
    assert_eq!(
        rebind_session_bundle_to(&database, "session-1", "project-2").unwrap(),
        "project-2",
        "a bundle the catalog does not alias is its own project"
    );
    open(&database)
        .unwrap()
        .execute_batch(
            "INSERT INTO project_catalog(bundle_id, project_key, snapshot_json, hidden)
             VALUES ('project-2', 'key-project-2', '{}', 0);
             INSERT INTO project_aliases(bundle_id, canonical_id, snapshot_json, config_pending)
             VALUES ('import-project-3', 'project-2', '{}', 0);",
        )
        .unwrap();
    assert_eq!(
        rebind_session_bundle_to(&database, "session-1", "import-project-3").unwrap(),
        "project-2"
    );
    let context: String = open(&database)
        .unwrap()
        .query_row(
            "SELECT bundle_id FROM session_contexts WHERE session_id = 'session-1'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(context, "project-2");
}

#[test]
fn obsolete_turn_review_rows_are_retired_before_recovery() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    for id in ["turn", "forward", "push"] {
        save_session_to(&database, &session(id, "project-1")).unwrap();
    }
    let connection = open(&database).unwrap();
    schema::restore_pre145_review_columns(&connection);
    for (id, group, forward) in [
        (
            "turn",
            r#"{"scope":"turn_delta","driver":{"obsolete":"shape"}}"#,
            None,
        ),
        (
            "forward",
            r#"{"scope":"pushable_commits"}"#,
            Some("obsolete handoff"),
        ),
        ("push", r#"{"scope":"pushable_commits"}"#, None),
    ] {
        connection.execute(
            "INSERT INTO turn_review_state(session_id, baselines, reviewed_through_ordinal, active_group, pending_forward, pending_followup) VALUES (?1, '{}', 0, ?2, ?3, 1)",
            params![id, group, forward],
        ).unwrap();
    }
    schema::drop_environment_schema(&connection);
    schema::restore_github_v166_schema(&connection);
    schema::restore_pre153_transcript_layout(&connection);
    schema::restore_pre185_materialized_sessions(&connection);
    connection
        .execute_batch(
            "ALTER TABLE sessions DROP COLUMN no_github_credentials;
             DELETE FROM schema_migrations WHERE version >= 115;
             UPDATE schema_compatibility SET minimum_compatible_version = 114;
             PRAGMA user_version = 114;",
        )
        .unwrap();
    drop(connection);
    schema::forget_verified_schema(&database);
    let connection = open(&database).unwrap();
    let groups: Vec<(String, bool, bool, bool)> = connection.prepare(
        "SELECT session_id,
                EXISTS(SELECT 1 FROM json_each(open_reviews) WHERE json_extract(value, '$.group') IS NOT NULL),
                pending_forward IS NOT NULL, pending_followup
         FROM turn_review_state ORDER BY session_id"
    ).unwrap().query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?))).unwrap().collect::<rusqlite::Result<_>>().unwrap();
    assert_eq!(
        groups,
        vec![
            ("forward".into(), false, false, false),
            ("push".into(), true, false, false),
            ("turn".into(), false, false, false)
        ]
    );
    assert_eq!(
        turn_review_state_in(&database, "turn")
            .unwrap()
            .open_reviews,
        Vec::new()
    );
}

// Hard-won: e13ed5c7c: page joins duplicated parked output across page boundaries
#[test]
fn history_pages_join_parked_terminal_output_without_changing_page_boundaries() {
    use mj_core::state::TerminalOutputRecord;
    for output_first in [false, true] {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("history.sqlite3");
        let mut full = materialized_session("joined-history");
        let mut owner = full.transcript[2].clone();
        let record = TerminalOutputRecord {
            terminal_id: "parked".into(),
            output: "authoritative terminal output".into(),
            truncated: false,
            exit_code: Some(0),
            signal: None,
        };
        if let TranscriptBody::Tool {
            terminal_outputs,
            terminal_refs,
            ..
        } = &mut Arc::make_mut(&mut owner).body
        {
            terminal_refs.push(record.terminal_id.clone());
            terminal_outputs.push(TerminalOutputRecord {
                output: "older streamed output".into(),
                ..record.clone()
            });
            terminal_outputs.push(TerminalOutputRecord {
                terminal_id: "embedded-only".into(),
                output: "embedded terminal output".into(),
                ..record.clone()
            });
        }
        let parked = Arc::new(TranscriptItem {
            stable_id: "terminal:parked".into(),
            position: if output_first { 1 } else { 4 },
            latest_content_event_ordinal: None,
            created_at_ms: 1,
            last_changed_at_ms: 1,
            body: TranscriptBody::terminal_output(record),
        });
        full.transcript = if output_first {
            vec![parked, owner.clone()]
        } else {
            vec![owner.clone(), parked]
        };
        save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
        save_materialized_session_to(&path, &full).unwrap();
        let filtered = load_materialized_transcript_filtered_from(
            &path,
            &full.session_id,
            0,
            1,
            vec![mj_core::transcript::TranscriptRole::Tool],
            false,
        )
        .unwrap()
        .unwrap();
        assert_eq!(filtered.items.len(), 1);
        assert_eq!(filtered.items[0].stable_id, owner.stable_id);
        let text = mj_transcript::transcript::transcript_item_text(&filtered.items[0]);
        assert!(text.contains("authoritative terminal output"));
        assert!(text.contains("embedded terminal output"));
        assert!(!text.contains("older streamed output"));
        let before = if output_first {
            None
        } else {
            Some(mj_core::storage::TranscriptCursor::of(&full.transcript[1]))
        };
        let page = load_transcript_history_from(&path, &full.session_id, before.as_ref(), 1)
            .unwrap()
            .unwrap();
        assert_eq!(page.items[0].stable_id, owner.stable_id);
        assert!(
            !mj_client::transcript::history_entries(&page)[0]
                .text
                .contains("authoritative terminal output")
        );
        // Convert single-item pages independently, as dispatch_earlier_history does.
        let newest = load_transcript_history_from(&path, &full.session_id, None, 1)
            .unwrap()
            .unwrap();
        let older =
            load_transcript_history_from(&path, &full.session_id, newest.before.as_ref(), 1)
                .unwrap()
                .unwrap();
        let rendered = [newest, older]
            .iter()
            .flat_map(mj_client::transcript::history_entries)
            .map(|e| e.text)
            .collect::<Vec<_>>()
            .join("\n");
        assert_eq!(rendered.matches("authoritative terminal output").count(), 1);
        let unfiltered = load_materialized_transcript_filtered_from(
            &path,
            &full.session_id,
            0,
            10,
            vec![],
            false,
        )
        .unwrap()
        .unwrap();
        let rendered = unfiltered
            .items
            .iter()
            .map(|i| mj_transcript::transcript::transcript_item_text(i))
            .collect::<Vec<_>>()
            .join("\n");
        assert_eq!(rendered.matches("authoritative terminal output").count(), 1);
        let stored = load_materialized_session_from(&path, &full.session_id)
            .unwrap()
            .unwrap();
        assert_eq!(
            stored.transcript, full.transcript,
            "presentation joins never write to storage"
        );
    }
}

// Hard-won: e13ed5c7c: history hydration duplicated output for evicted owners
#[test]
fn terminal_output_for_evicted_owner_parks_and_joins_history_pages() {
    use mj_core::relay::{RELAY_EVENT_FORMAT_V1, RelayEvent, RelayObservation};
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("history.sqlite3");
    let mut full = long_conversation();
    let mut owner = materialized_session(&full.session_id).transcript[2].clone();
    if let TranscriptBody::Tool { terminal_refs, .. } = &mut Arc::make_mut(&mut owner).body {
        terminal_refs.push("evicted-terminal".into());
    }
    full.transcript[2] = owner.clone();
    save_session_to(&path, &session(&full.session_id, "project-1")).unwrap();
    save_materialized_session_to(&path, &full).unwrap();
    let (mut live, _) = load_materialized_actor_projection_from(&path, &full.session_id)
        .unwrap()
        .unwrap();
    assert!(
        !live
            .transcript
            .iter()
            .any(|item| item.stable_id == owner.stable_id)
    );
    let output = "output from an evicted terminal owner";
    let mut event = RelayEvent {
        format: RELAY_EVENT_FORMAT_V1,
        ordinal: 2501,
        previous_digest: full.applied_event_digest.clone(),
        digest: String::new(),
        recorded_at_ms: 5000,
        command_id: None,
        observation: RelayObservation::TerminalOutput {
            terminal_id: "evicted-terminal".into(),
            output: output.into(),
            truncated: false,
            exit_code: Some(0),
            signal: None,
        },
    };
    event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
    let references =
        load_projection_references_from(&path, &live, std::slice::from_ref(&event)).unwrap();
    assert!(
        references.is_empty(),
        "terminal output must not scan history for its owner"
    );
    let mutation = mj_transcript::projection::project_relay_event(&live, &event)
        .unwrap()
        .mutation;
    apply_projection_page_test(&path, &full.session_id, |page| {
        page.apply(
            event.ordinal,
            &event.previous_digest,
            &event.digest,
            &mutation,
        )
    })
    .unwrap();
    mj_transcript::projection::apply_committed_projection_event(&mut live, &event, mutation)
        .unwrap();
    let stored = load_materialized_session_from(&path, &full.session_id)
        .unwrap()
        .unwrap();
    assert_eq!(
        &**stored
            .transcript
            .iter()
            .find(|item| item.stable_id == owner.stable_id)
            .unwrap(),
        &*owner
    );
    assert!(
        stored
            .transcript
            .iter()
            .any(|item| item.stable_id == "terminal:evicted-terminal")
    );
    for roles in [vec![], vec![mj_core::transcript::TranscriptRole::Tool]] {
        let page = load_materialized_transcript_filtered_from(
            &path,
            &full.session_id,
            2,
            1,
            roles.clone(),
            false,
        )
        .unwrap()
        .unwrap();
        assert_eq!(page.items.len(), 1);
        assert_eq!(page.items[0].stable_id, owner.stable_id);
        let outputs =
            mj_core::transcript::TerminalOutputs::of(page.items.iter().map(AsRef::as_ref));
        let text =
            mj_transcript::transcript::transcript_item_text_with_outputs(&page.items[0], &outputs);
        assert_eq!(text.matches(output).count(), usize::from(!roles.is_empty()));
    }
    let before = mj_core::storage::TranscriptCursor::of(&full.transcript[3]);
    let page = load_transcript_history_from(&path, &full.session_id, Some(&before), 1)
        .unwrap()
        .unwrap();
    assert_eq!(
        mj_client::transcript::history_entries(&page)[0]
            .text
            .matches(output)
            .count(),
        0
    );
    let all = mj_core::storage::TranscriptHistoryPage {
        items: stored.transcript.clone(),
        before: None,
        frontier: stored.applied_event_ordinal,
    };
    assert_eq!(
        mj_client::transcript::history_entries(&all)
            .iter()
            .map(|entry| entry.text.matches(output).count())
            .sum::<usize>(),
        1
    );
    let summary =
        mj_transcript::summary::TranscriptSummary::from_materialized_keeping(&stored, usize::MAX)
            .render(usize::MAX);
    assert_eq!(summary.matches(output).count(), 1);
    let entries = mj_client::transcript::materialized_chat_entries(&stored);
    assert_eq!(
        entries
            .iter()
            .map(|entry| entry.text.matches(output).count())
            .sum::<usize>(),
        1
    );
}

// A ReadThrough card names the agent message complete at its ordinal; a newer
// reply must never answer for it.
#[test]
fn agent_message_through_an_ordinal_ignores_newer_replies() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut materialized = materialized_session("session-1");
    materialized.transcript.push(Arc::new(TranscriptItem {
        stable_id: "agent:6".into(),
        position: 6,
        latest_content_event_ordinal: Some(7),
        created_at_ms: 1_700,
        last_changed_at_ms: 1_700,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({"content": {"type": "text", "text": "Newer reply"}})],
            streaming: false,
        },
    }));
    save_materialized_session_to(&database, &materialized).unwrap();
    let connection = open(&database).unwrap();
    let through = |ordinal| {
        materialized::last_materialized_agent_message_in(&connection, "session-1", 0, None, ordinal)
            .unwrap()
            .map(|(_, text)| text)
    };
    assert_eq!(through(Some(2)).as_deref(), Some("Working on it"));
    assert_eq!(through(Some(6)).as_deref(), Some("Working on it"));
    assert_eq!(through(Some(7)).as_deref(), Some("Newer reply"));
    assert_eq!(through(None).as_deref(), Some("Newer reply"));
    assert_eq!(through(Some(1)), None);
}

// Hard-won: c4688b4: an interrupted or slower adoption must not replace a committed cut.
#[test]
fn live_baseline_install_rolls_back_and_retries_without_overwriting_a_winner() {
    use mj_core::native_agent::{NativeAgent, NativeAgentCapabilities, NativeAgentState};
    use mj_core::relay::{LiveSessionBaseline, RelaySnapshot};
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let mut state = RelaySnapshot::new("session-1".into()).operational_state();
    state.latest_ordinal = 7;
    state.latest_digest = event_digest(7);
    state.steering = Some(mj_core::relay::SteeringOperation {
        command_id: "hook-steer".into(),
        active_prompt_id: "active".into(),
        queued_prompt_id: "held".into(),
        status: mj_core::relay::SteeringStatus::Unconfirmed,
        message: Some("hook lease lost".into()),
    });
    let child = NativeAgent {
        owner_session_id: "session-1".into(),
        session_id: "child".into(),
        parent_session_id: None,
        name: "child".into(),
        task: "work".into(),
        capabilities: NativeAgentCapabilities::default(),
        state: NativeAgentState::Running,
        availability: Default::default(),
        availability_reason: None,
        stable_id: None,
    };
    state.native_agents.push(child.clone());
    let mut wrong_owner = child.clone();
    wrong_owner.owner_session_id = "wrong-owner".into();
    let question = mj_core::elicitation::ElicitationRequest::from_acp_params("recovered-question", serde_json::json!({
        "mode":"form", "sessionId":"session-1", "message":"Approve?", "requestedSchema":{"type":"object","properties":{}}
    })).unwrap();
    let mut baseline = LiveSessionBaseline {
        delivered_initial_prompts: Vec::new(),
        state,
        queue: Vec::new(),
        questions: vec![question.clone()],
        unavailable_questions: 0,
        native_agent_replay: Some(vec![wrong_owner]),
        native_use_evidence: None,
    };
    let projection =
        mj_transcript::projection::materialized_session_from_live_baseline(&baseline).unwrap();
    assert_eq!(projection.execution, MaterializedExecutionState::Idle);
    // Fail after published identities were written but before the cut commits.
    assert!(
        materialized::install_live_session_baseline_test(&database, &projection, &baseline)
            .is_err()
    );
    let saved = load_materialized_session_from(&database, "session-1").unwrap();
    assert!(saved.is_none_or(|saved| saved.applied_event_ordinal == 0));
    let connection = open(&database).unwrap();
    assert_eq!(
        connection
            .query_row(
                "SELECT count(*) FROM native_agents WHERE owner='session-1'",
                [],
                |row| row.get::<_, u64>(0)
            )
            .unwrap(),
        0
    );
    let filter = ApiEventFilter {
        session_id: Some("session-1".into()),
        ..Default::default()
    };
    assert!(
        !events::load_api_events_from(&database, &filter, Some(0), 100)
            .unwrap()
            .events
            .iter()
            .any(|event| matches!(event.event, ApiEventData::InputRequired { .. }))
    );
    baseline.native_agent_replay = Some(vec![child]);
    assert!(
        materialized::install_live_session_baseline_test(&database, &projection, &baseline)
            .unwrap()
    );
    assert!(
        !materialized::install_live_session_baseline_test(&database, &projection, &baseline)
            .unwrap()
    );
    let required = events::load_api_events_from(&database, &filter, Some(0), 100).unwrap();
    assert_eq!(required.events.iter().filter(|event| matches!(&event.event, ApiEventData::InputRequired { request: Some(request), .. } if request.id == question.id)).count(), 1);
    assert_eq!(connection.query_row("SELECT count(*) FROM operator_away_requests WHERE session_id='session-1' AND elicitation_id='recovered-question'", [], |row| row.get::<_, u64>(0)).unwrap(), 1);
    assert_eq!(
        load_materialized_session_from(&database, "session-1")
            .unwrap()
            .unwrap(),
        projection
    );
    // The baseline is the worker's full state at this cut, so its steering is
    // projected with it.
    let steering = materialized::load_session_steering_from(&database, "session-1")
        .unwrap()
        .expect("the baseline records its steering");
    assert_eq!(steering.through_ordinal, 7);
    assert_eq!(
        steering.steering.expect("the hold is recorded").command_id,
        "hook-steer"
    );
}

// Dropping an unaccepted enqueue must not leave a blocked sender behind.
#[tokio::test]
async fn cancelled_writer_enqueue_cannot_commit_after_queue_space_returns() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let owner = start_database_writer_at(&database, false).unwrap();
    let writer = owner.writer.clone();
    let (entered, waiting) = sync_channel(1);
    let (release, blocked) = sync_channel(1);
    writer
        .sender
        .send(writer::DatabaseWriterMessage::Run {
            label: "block writer",
            job: Box::new(move |_| {
                entered.send(()).unwrap();
                blocked.recv().unwrap();
            }),
        })
        .unwrap();
    waiting.recv().unwrap();
    for _ in 0..writer::DATABASE_WRITE_QUEUE_CAPACITY {
        writer
            .sender
            .try_send(writer::DatabaseWriterMessage::Run {
                label: "fill writer",
                job: Box::new(|_| {}),
            })
            .map_err(|_| "queue unexpectedly full")
            .unwrap();
    }
    let ran = Arc::new(AtomicBool::new(false));
    let operation_ran = ran.clone();
    {
        let guard = Arc::new(());
        let enqueue = writer.enqueue("cancelled adoption", guard.clone(), move |_| {
            operation_ran.store(true, Ordering::SeqCst);
            Ok(())
        });
        tokio::pin!(enqueue);
        assert!(
            std::future::poll_fn(|cx| std::task::Poll::Ready(
                std::future::Future::poll(enqueue.as_mut(), cx).is_pending()
            ))
            .await
        );
        // Cancel without spawning a blocked sender which might later accept it.
        // The pinned future is dropped at this scope's end, before queue release.
        drop(guard);
    }
    release.send(()).unwrap();
    let finish = writer.enqueue("barrier", (), |_| Ok(())).await.unwrap();
    finish.finish().await.unwrap().0.unwrap();
    assert!(!ran.load(Ordering::SeqCst));
    owner.shutdown().unwrap();
}

// Hard-won: 282a657: a slower repair replaced transcript already committed and acknowledged by another attachment.
#[test]
fn projection_repair_yields_to_a_concurrent_committed_frontier() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let observed = materialized_session("session-1");
    save_materialized_session_to(&database, &observed).unwrap();
    let replacement = observed.clone();
    // Both repairs observed the same broken cursor. The first repairs and
    // catches up before the second reaches the serialized replacement write.
    assert!(
        materialized::repair_materialized_session_if_current_test(
            &database,
            &replacement,
            observed.applied_event_ordinal,
            &observed.applied_event_digest
        )
        .unwrap()
    );
    let mut winner = observed.clone();
    winner.applied_event_ordinal += 1;
    winner.applied_event_digest = event_digest(winner.applied_event_ordinal);
    winner.session_title = Some("concurrent recovered transcript".into());
    save_materialized_session_to(&database, &winner).unwrap();
    assert!(
        !materialized::repair_materialized_session_if_current_test(
            &database,
            &replacement,
            observed.applied_event_ordinal,
            &observed.applied_event_digest
        )
        .unwrap()
    );
    let saved = load_materialized_session_from(&database, "session-1")
        .unwrap()
        .unwrap();
    assert_eq!(
        serde_json::to_value(saved).unwrap(),
        serde_json::to_value(&winner).unwrap()
    );
    // A changed digest at the same ordinal is also a different owner state.
    assert!(
        !materialized::repair_materialized_session_if_current_test(
            &database,
            &replacement,
            winner.applied_event_ordinal,
            &observed.applied_event_digest
        )
        .unwrap()
    );
}

// Hard-won: c1da39f: a pending ACK could prune the good prefix after repair rewound its durable projection.
#[test]
fn projection_repair_never_rewinds_a_frontier_an_attachment_can_acknowledge() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    save_session_to(&database, &session("session-1", "project-1")).unwrap();
    let durable = materialized_session("session-1");
    assert!(durable.applied_event_ordinal > 0);
    save_materialized_session_to(&database, &durable).unwrap();
    // Both a genesis probe and a checkpoint probe may succeed on their first
    // replay page while the later journal tail is corrupt. Neither permits
    // deleting a prefix another connection has committed and can now ACK.
    for ordinal in [0, durable.applied_event_ordinal - 1] {
        let mut candidate = MaterializedSession::empty("session-1");
        candidate.applied_event_ordinal = ordinal;
        if ordinal > 0 {
            candidate.applied_event_digest = event_digest(ordinal);
        }
        let error = materialized::repair_materialized_session_if_current_test(
            &database,
            &candidate,
            durable.applied_event_ordinal,
            &durable.applied_event_digest,
        )
        .unwrap_err();
        assert!(format!("{error:#}").contains(&format!(
            "durable frontier {}:",
            durable.applied_event_ordinal
        )));
        let saved = load_materialized_session_from(&database, "session-1")
            .unwrap()
            .unwrap();
        assert_eq!(
            serde_json::to_value(saved).unwrap(),
            serde_json::to_value(&durable).unwrap()
        );
    }
}

// Two reviews of one session can have a role of the same name. A report
// belongs to the review it names, and closing one review finishes only it.
#[test]
fn closing_one_of_two_open_reviews_finishes_only_that_review() {
    let directory = tempfile::tempdir().unwrap();
    let database = directory.path().join("hel.sqlite3");
    let owner = "two-reviews-owner";
    save_session_to(&database, &session(owner, "project-1")).unwrap();
    let open_review = |review_id: &str, root: &str| {
        let (mut driver, _) = mj_review::driver::TurnReviewDriver::start(
            mj_core::review::driver::TurnReviewSeed {
                task: "inspect".into(),
                user_messages: Vec::new(),
                declined: Vec::new(),
                brief: None,
            },
            review_id.into(),
            std::num::NonZeroUsize::new(1).unwrap(),
        );
        driver.delta_captured(vec![mj_core::relay::RepoDelta {
            stacked: None,
            root: root.into(),
            base_commit: Some("base".into()),
            head_commit: Some("head".into()),
            current_tree: format!("tree-{review_id}"),
            patch: "+one".into(),
            ..Default::default()
        }]);
        mj_core::storage::OpenReview {
            active: Some(review_id.into()),
            active_group: Some(ActiveReviewGroup {
                driver: driver.snapshot(),
                reviewers: vec![Default::default()],
                registrations: vec![ReviewerRegistration {
                    role: "reviewer-1".into(),
                    request_key: format!("key-{review_id}"),
                    child_session_id: None,
                }],
                brief_writer: None,
            }),
        }
    };
    let (first, second) = (
        open_review("review-a", "/workspace/a"),
        open_review("review-c", "/workspace/c"),
    );
    assert_eq!(first.roots(), vec![PathBuf::from("/workspace/a")]);
    let both = TurnReviewState {
        open_reviews: vec![first, second.clone()],
        ..Default::default()
    };
    // The report names review-a; review-c has a role of the same name.
    save_reviewer_outcome_in(
        &database,
        owner,
        &both,
        vec![super::AcceptedReport {
            review_id: "review-a".into(),
            role: "reviewer-1".into(),
            text: "A's report".into(),
        }],
    )
    .unwrap();
    assert_eq!(turn_review_state_in(&database, owner).unwrap(), both);

    close_turn_review_state_in(
        &database,
        owner,
        "review-a",
        &TurnReviewState {
            open_reviews: vec![second],
            ..Default::default()
        },
        FinishedReviewResolution::Completed,
    )
    .unwrap();
    let finished = finished_review_in(&database, owner, None)
        .unwrap()
        .expect("review-a finished");
    assert_eq!(finished.review_id, "review-a");
    assert_eq!(finished.resolution, FinishedReviewResolution::Completed);
    assert_eq!(finished.roles[0].handback.as_deref(), Some("A's report"));
    assert!(
        finished_review_in(&database, owner, Some("review-c"))
            .unwrap()
            .is_none(),
        "the other review is still open"
    );
    let connection = open(&database).unwrap();
    let other_handback: Option<String> = connection
        .query_row(
            "SELECT handback FROM review_reports WHERE review_id = 'review-c'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(other_handback, None, "A's report did not reach review-c");
}

#[test]
fn interrupted_spill_leaves_inline_body_and_retry_commits_durable_detail() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    let session_id = "session-1";
    save_session_to(&path, &session(session_id, "project-1")).unwrap();
    let mut projection = MaterializedSession::empty(session_id);
    projection.applied_event_ordinal = 10;
    projection.applied_event_digest = event_digest(10);
    let item = tool_item(4, "source.rs", "old\n", "new\n");
    projection.transcript = vec![Arc::clone(&item)];
    save_materialized_session_to(&path, &projection).unwrap();
    let connection = open(&path).unwrap();
    connection.execute_batch(
        "CREATE TRIGGER stop_spill BEFORE UPDATE OF detail_offset ON materialized_transcript_items
         WHEN NEW.detail_offset IS NOT NULL
         BEGIN SELECT RAISE(ABORT, 'interrupted after append'); END;"
    ).unwrap();

    let failure = spill_and_trim_settled_tools_through_from(&path, session_id, 10).unwrap_err();
    assert!(format!("{failure:#}").contains("interrupted after append"));
    let detail_path = directory.path().join("tool-details/session-1.mjtd");
    let orphan_len = std::fs::metadata(&detail_path).unwrap().len();
    assert!(orphan_len > 0);
    assert_eq!(
        read_stored_tool_detail_from(&path, session_id, &item).unwrap(),
        None
    );
    assert_eq!(
        load_materialized_session_from(&path, session_id)
            .unwrap()
            .unwrap()
            .transcript
            .as_slice(),
        std::slice::from_ref(&item)
    );

    connection.execute_batch("DROP TRIGGER stop_spill").unwrap();
    assert_eq!(
        spill_and_trim_settled_tools_through_from(&path, session_id, 10)
            .unwrap()
            .len(),
        1
    );
    assert_eq!(
        read_stored_tool_detail_from(&path, session_id, &item).unwrap(),
        Some(item.body.clone())
    );
    let offset: u64 = connection.query_row(
        "SELECT detail_offset FROM materialized_transcript_items WHERE session_id = ?1 AND stable_id = ?2",
        params![session_id, item.stable_id], |row| row.get(0),
    ).unwrap();
    assert_eq!(offset, orphan_len);

    let compact = load_materialized_session_from(&path, session_id)
        .unwrap()
        .unwrap();
    save_materialized_session_to(&path, &compact).unwrap();
    assert_eq!(
        read_stored_tool_detail_from(&path, session_id, &item).unwrap(),
        Some(item.body.clone())
    );
    connection
        .execute_batch(
            "CREATE TRIGGER stop_delete BEFORE DELETE ON sessions
         BEGIN SELECT RAISE(ABORT, 'interrupted delete'); END;",
        )
        .unwrap();
    assert!(delete_session_from(&path, session_id).is_err());
    assert!(detail_path.is_file());
    connection
        .execute_batch("DROP TRIGGER stop_delete")
        .unwrap();
    delete_session_from(&path, session_id).unwrap();
    assert!(!detail_path.exists());
}

#[test]
fn unsettled_fallback_terminal_defers_spilling_settled_tools() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    let session_id = "session-fallback-defer";
    save_session_to(&path, &session(session_id, "project-1")).unwrap();
    let mut projection = MaterializedSession::empty(session_id);
    projection.applied_event_ordinal = 10;
    projection.applied_event_digest = event_digest(10);

    let fallback = Arc::new(TranscriptItem {
        stable_id: "tool:hel-terminal:term-1".into(),
        position: 2,
        latest_content_event_ordinal: None,
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::Tool {
            call: serde_json::to_value(mj_core::acp::fallback_terminal_tool_call(
                "term-1",
                "cargo test".into(),
            ))
            .unwrap()
            .into(),
            terminal_outputs: Vec::new(),
            terminal_refs: vec!["term-1".into()],
            presentation: None,
        },
    });
    let provider_tool = tool_item(4, "source.rs", "old\n", "new\n");
    projection.transcript = vec![Arc::clone(&fallback), Arc::clone(&provider_tool)];
    save_materialized_session_to(&path, &projection).unwrap();

    // While the fallback terminal tool is unsettled, settled tools stay inline so
    // raw-result matching can claim the fallback when the terminal closes.
    assert!(
        spill_and_trim_settled_tools_through_from(&path, session_id, 10)
            .unwrap()
            .is_empty()
    );
    let loaded = load_materialized_session_from(&path, session_id)
        .unwrap()
        .unwrap();
    assert!(!loaded.transcript[1].body.detail_trimmed());

    // Once the fallback terminal is consumed and removed, the settled tool spills cleanly.
    projection.transcript = vec![Arc::clone(&provider_tool)];
    save_materialized_session_to(&path, &projection).unwrap();
    let spilled = spill_and_trim_settled_tools_through_from(&path, session_id, 10).unwrap();
    assert_eq!(spilled.len(), 1);
    assert_eq!(spilled[0].0, provider_tool.stable_id);
    assert!(spilled[0].1.detail_trimmed());
}

#[test]
fn load_tool_call_detail_joins_spilled_referenced_standalone_terminal() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    let session_id = "session-referenced-terminal-detail";
    save_session_to(&path, &session(session_id, "project-1")).unwrap();

    let mut projection = MaterializedSession::empty(session_id);
    projection.applied_event_ordinal = 10;
    projection.applied_event_digest = event_digest(10);

    let full_terminal_output = format!("authoritative stdout\n{}", "line\n".repeat(4_000));
    let tool = Arc::new(TranscriptItem {
        stable_id: "tool:cmd-1".into(),
        position: 2,
        latest_content_event_ordinal: None,
        created_at_ms: 1_000,
        last_changed_at_ms: 1_000,
        body: TranscriptBody::Tool {
            call: serde_json::json!({
                "toolCallId": "cmd-1",
                "title": "Run command",
                "kind": "execute",
                "status": "completed",
                "rawInput": { "command": "cargo test", "padding": "x".repeat(8_000) }
            })
            .into(),
            terminal_outputs: vec![mj_core::transcript::TerminalOutputRecord {
                terminal_id: "term-1".into(),
                output: "stale embedded output\n".into(),
                truncated: false,
                exit_code: None,
                signal: None,
            }],
            terminal_refs: vec!["term-1".into()],
            presentation: None,
        },
    });
    let standalone = Arc::new(TranscriptItem {
        stable_id: "terminal:term-1".into(),
        position: 3,
        latest_content_event_ordinal: None,
        created_at_ms: 1_001,
        last_changed_at_ms: 1_001,
        body: TranscriptBody::terminal_output(mj_core::transcript::TerminalOutputRecord {
            terminal_id: "term-1".into(),
            output: full_terminal_output.clone().into(),
            truncated: false,
            exit_code: Some(0),
            signal: None,
        }),
    });
    projection.transcript = vec![tool, standalone];
    save_materialized_session_to(&path, &projection).unwrap();

    let spilled = spill_and_trim_settled_tools_through_from(&path, session_id, 10).unwrap();
    assert_eq!(spilled.len(), 2);

    let detail = load_tool_call_detail_from(&path, session_id, "tool:cmd-1")
        .unwrap()
        .unwrap();
    let mj_core::transcript::ToolCallDetailResult::Full {
        body: TranscriptBody::Tool {
            terminal_outputs, ..
        },
    } = detail
    else {
        panic!("expected hydrated tool detail with joined terminal output, got {detail:?}");
    };
    assert_eq!(terminal_outputs.len(), 1);
    assert_eq!(terminal_outputs[0].terminal_id, "term-1");
    assert_eq!(terminal_outputs[0].output.text(), full_terminal_output);
    assert_eq!(terminal_outputs[0].exit_code, Some(0));
}

fn seed_legacy_detached_draft(
    path: &Path,
    workspace_id: &str,
    session_id: Option<&str>,
    source: &str,
    owner_pid: Option<u32>,
    text: &str,
) -> Result<Option<String>> {
    if text.is_empty() {
        return Ok(None);
    }
    let connection = open(path)?;
    let id = new_workspace_id()?;
    let saved_at = Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true);
    connection.execute(
        "INSERT INTO detached_drafts(
             draft_id, workspace_id, session_id, source, owner_pid, saved_at, text
         ) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        params![
            id,
            workspace_id,
            session_id,
            source,
            owner_pid,
            saved_at,
            text
        ],
    )?;
    Ok(Some(id))
}

#[test]
fn detached_draft_discard_retires_revisioned_rows_and_deletes_legacy_rows() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    let workspace = create_workspace_at(&path, "Drafts").unwrap();
    let other = create_workspace_at(&path, "Other").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id.clone_from(&workspace.id);
    save_session_to(&path, &record).unwrap();
    let mut conn = open(&path).unwrap();
    let save = |conn: &mut Connection, revision, text: &str| {
        save_terminal_draft_in(
            conn,
            &record.id,
            "terminal",
            42,
            revision,
            &DetachedSessionDraft {
                text: text.into(),
                inherited_input: None,
                retired_drafts: Vec::new(),
            },
        )
        .unwrap();
    };
    save(&mut conn, 4, "revisioned");
    let id = list_detached_drafts_at(&path, &workspace.id).unwrap()[0]
        .id
        .clone();
    assert!(discard_detached_drafts_at(&path, &other.id, Some(&id)).is_err());
    assert_eq!(
        discard_detached_drafts_at(&path, &workspace.id, Some(&id)).unwrap(),
        1
    );
    assert!(discard_detached_drafts_at(&path, &workspace.id, Some(&id)).is_err());
    save(&mut conn, 3, "stale");
    let watermark = conn
        .query_row(
            "SELECT revision, recovered_at IS NOT NULL FROM detached_drafts WHERE draft_id = ?1",
            [&id],
            |row| Ok((row.get::<_, i64>(0)?, row.get::<_, bool>(1)?)),
        )
        .unwrap();
    assert_eq!(watermark, (4, true));
    assert!(
        list_detached_drafts_at(&path, &workspace.id)
            .unwrap()
            .is_empty()
    );

    save(&mut conn, 5, "new edit");
    let legacy = seed_legacy_detached_draft(&path, &workspace.id, None, "legacy", None, "copy")
        .unwrap()
        .unwrap();
    seed_legacy_detached_draft(&path, &other.id, None, "legacy", None, "keep").unwrap();
    assert_eq!(
        discard_detached_drafts_at(&path, &workspace.id, None).unwrap(),
        2
    );
    assert!(
        list_detached_drafts_at(&path, &workspace.id)
            .unwrap()
            .is_empty()
    );
    assert_eq!(list_detached_drafts_at(&path, &other.id).unwrap().len(), 1);
    assert!(
        !conn
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM detached_drafts WHERE draft_id = ?1)",
                [&legacy],
                |row| row.get::<_, bool>(0)
            )
            .unwrap()
    );
}

#[test]
fn terminal_draft_transfer_retires_sources_only_with_a_committed_new_revision() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    let workspace = create_workspace_at(&path, "Draft transfer").unwrap();
    let mut record = session("session-1", "project-1");
    record.workspace_id.clone_from(&workspace.id);
    save_session_to(&path, &record).unwrap();
    let mut connection = open(&path).unwrap();
    let save = |connection: &mut Connection, source, revision, text: &str, retired_drafts| {
        save_terminal_draft_in(
            connection,
            &record.id,
            source,
            42,
            revision,
            &DetachedSessionDraft {
                text: text.into(),
                retired_drafts,
                inherited_input: None,
            },
        )
    };
    save(&mut connection, "original", 2, "revisioned", vec![]).unwrap();
    save(&mut connection, "destination", 3, "old composer", vec![]).unwrap();
    let revisioned = list_detached_drafts_at(&path, &workspace.id)
        .unwrap()
        .into_iter()
        .find(|draft| draft.source == "original")
        .unwrap()
        .id;
    let legacy = seed_legacy_detached_draft(
        &path,
        &workspace.id,
        Some(&record.id),
        "legacy",
        None,
        "legacy copy",
    )
    .unwrap()
    .unwrap();
    let sources = [&revisioned, &legacy]
        .into_iter()
        .map(|id| RetiredDetachedDraft {
            draft_id: id.clone(),
            revision: read_detached_draft_at(&path, id).unwrap().unwrap().revision,
        })
        .collect::<Vec<_>>();

    save(&mut connection, "destination", 3, "merged", sources.clone()).unwrap();
    for source in &sources {
        assert!(
            read_detached_draft_at(&path, &source.draft_id)
                .unwrap()
                .is_some()
        );
    }

    connection
        .execute_batch(
            "CREATE TEMP TRIGGER refuse_legacy_retirement BEFORE DELETE ON detached_drafts
         WHEN OLD.revision IS NULL BEGIN SELECT RAISE(ABORT, 'retirement failed'); END;",
        )
        .unwrap();
    assert!(save(&mut connection, "destination", 4, "merged", sources.clone()).is_err());
    for source in &sources {
        assert!(
            read_detached_draft_at(&path, &source.draft_id)
                .unwrap()
                .is_some()
        );
    }
    assert!(
        list_detached_drafts_at(&path, &workspace.id)
            .unwrap()
            .iter()
            .any(|draft| draft.source == "destination" && draft.text == "old composer")
    );

    connection
        .execute_batch("DROP TRIGGER refuse_legacy_retirement")
        .unwrap();
    let mut other_terminal = open(&path).unwrap();
    save(
        &mut other_terminal,
        "original",
        3,
        "newer source edit",
        vec![],
    )
    .unwrap();
    save(&mut connection, "destination", 4, "merged", sources).unwrap();

    let updated_source = read_detached_draft_at(&path, &revisioned).unwrap().unwrap();
    assert_eq!(updated_source.revision, Some(3));
    assert_eq!(updated_source.text, "newer source edit");
    let visible = list_detached_drafts_at(&path, &workspace.id).unwrap();
    assert_eq!(visible.len(), 2);
    assert!(
        visible
            .iter()
            .any(|draft| draft.source == "destination" && draft.text == "merged")
    );
    assert!(read_detached_draft_at(&path, &legacy).unwrap().is_none());

    save(
        &mut connection,
        "destination",
        5,
        "merged with newer edit",
        vec![RetiredDetachedDraft {
            draft_id: revisioned.clone(),
            revision: updated_source.revision,
        }],
    )
    .unwrap();
    let visible = list_detached_drafts_at(&path, &workspace.id).unwrap();
    assert_eq!(visible.len(), 1);
    assert_eq!(visible[0].text, "merged with newer edit");
    assert_eq!(connection.query_row("SELECT revision FROM detached_drafts WHERE draft_id = ?1 AND recovered_at IS NOT NULL", [&revisioned], |row| row.get::<_, i64>(0)).unwrap(), 3);
    assert!(
        !connection
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM detached_drafts WHERE draft_id = ?1)",
                [&legacy],
                |row| row.get::<_, bool>(0)
            )
            .unwrap()
    );
}

#[test]
fn writer_startup_sweeps_tool_details_for_deleted_sessions_only() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("controller.sqlite");
    live_sessions(&path, &[("kept", "project"), ("deleted", "project")]);
    let body = serde_json::to_string(&TranscriptBody::System {
        text: "details".into(),
    })
    .unwrap();
    let (offset, len) =
        tool_details::append_tool_detail(directory.path(), "kept", "item", &body).unwrap();
    tool_details::append_tool_detail(directory.path(), "deleted", "item", &body).unwrap();
    // Model a crash immediately after SQL commit, before the file is unlinked.
    open(&path)
        .unwrap()
        .execute("DELETE FROM sessions WHERE session_id='deleted'", [])
        .unwrap();
    let owner = start_database_writer_at(&path, false).unwrap();
    assert!(!directory.path().join("tool-details/deleted.mjtd").exists());
    assert_eq!(
        serde_json::to_string(
            &tool_details::read_tool_detail(directory.path(), "kept", "item", offset, len).unwrap()
        )
        .unwrap(),
        body,
    );
    owner.shutdown().unwrap();
}

#[test]
fn suspend_settlement_rolls_back_transcript_deletes_and_temporary_close_preserves_them() {
    const CHILD: &str = "MJ_TEST_SUSPEND_BORROWED_TRANSCRIPT_ROLLBACK";
    const NAME: &str =
        "suspend_settlement_rolls_back_transcript_deletes_and_temporary_close_preserves_them";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            NAME,
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = install_isolated_test_writer();
    let mut parent = session("parent", "project");
    parent.state = SessionState::Running;
    save_session(&parent).unwrap();
    let mut child = session("child", "project");
    child.state = SessionState::Stopped;
    save_subagent_session(&child, &test_subagent("parent", "child")).unwrap();
    let data_dir = mj_core::config::DataLayout::current().root().to_path_buf();
    let detail = data_dir.join("tool-details/child.mjtd");
    tool_details::append_tool_detail(&data_dir, "child", "detail", "{}").unwrap();

    parent.state = SessionState::Stopped;
    save_temporary_close(&parent).unwrap();
    assert!(load_session_record("child").unwrap().is_some() && detail.exists());
    parent.state = SessionState::Destroying;
    save_lifecycle_session(&parent).unwrap();

    let connection = open(&database_path()).unwrap();
    connection.execute_batch("CREATE TRIGGER reject_child_delete BEFORE DELETE ON sessions
        WHEN OLD.session_id='child' BEGIN SELECT RAISE(ABORT, 'injected child delete failure'); END;").unwrap();
    parent.state = SessionState::Stopped;
    let error = save_closed_session(&parent).unwrap_err();
    assert!(format!("{error:#}").contains("injected child delete failure"));
    assert_eq!(
        load_session_record("parent").unwrap().unwrap().state,
        SessionState::Destroying
    );
    assert!(load_session_record("child").unwrap().is_some() && detail.exists());

    connection
        .execute_batch("DROP TRIGGER reject_child_delete")
        .unwrap();
    save_closed_session(&parent).unwrap();
    assert_eq!(
        load_session_record("parent").unwrap().unwrap().state,
        SessionState::Stopped
    );
    assert!(load_session_record("child").unwrap().is_none() && !detail.exists());
}

#[test]
fn materialized_foreground_tool_settles_after_actor_reload() {
    use agent_client_protocol::v1::schema::{SessionUpdate, ToolCall, ToolCallStatus};
    use mj_core::relay::{RelayEvent, RelayObservation};

    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("mj.sqlite3");
    let session_id = "tool-settlement";
    save_session_to(&path, &session(session_id, "project-1")).unwrap();
    let empty = MaterializedSession::empty(session_id);
    save_materialized_session_to(&path, &empty).unwrap();

    let apply = |observation| {
        let (current, _) = load_materialized_actor_projection_from(&path, session_id)
            .unwrap()
            .unwrap();
        let mut event = RelayEvent {
            format: mj_core::relay::RELAY_EVENT_FORMAT_V2,
            ordinal: current.applied_event_ordinal + 1,
            previous_digest: String::new(),
            digest: String::new(),
            recorded_at_ms: 100 + current.applied_event_ordinal as i64,
            command_id: None,
            observation,
        };
        event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
        let mutation = mj_transcript::projection::project_relay_event(&current, &event)
            .unwrap()
            .mutation;
        apply_projection_page_test(&path, session_id, |page| {
            page.apply(
                event.ordinal,
                &event.previous_digest,
                &event.digest,
                &mutation,
            )
        })
        .unwrap();
    };
    apply(RelayObservation::HarnessTurnStarted { started_at_ms: 99 });
    apply(RelayObservation::SessionUpdate {
        update: Box::new(SessionUpdate::ToolCall(
            ToolCall::new("active", "Build").status(ToolCallStatus::InProgress),
        )),
    });
    apply(RelayObservation::SessionUpdate {
        update: Box::new(SessionUpdate::ToolCall(
            mj_core::acp::fallback_terminal_tool_call("detached", "Build".into()),
        )),
    });
    let stored = |stable_id: &str| {
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection
            .query_row(
                "SELECT settled, json_extract(body_json, '$.call.status')
                 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2",
                rusqlite::params![session_id, stable_id],
                |row| Ok((row.get::<_, bool>(0)?, row.get::<_, String>(1)?)),
            )
            .unwrap()
    };
    assert_eq!(stored("tool:active"), (false, "in_progress".into()));
    apply(RelayObservation::SessionRestarted);
    assert_eq!(stored("tool:active"), (true, "failed".into()));
    assert_eq!(
        stored("tool:hel-terminal:detached"),
        (false, "in_progress".into())
    );
}

// Hard-won: #1705: an unanswered mailbox wake replaced the child's earlier report.
#[test]
fn unanswered_wake_reads_prior_turn_and_all_message_keys_from_the_store() {
    use mj_core::storage::ProjectedMailboxStatus;
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let conn = open(&path).unwrap();
    let make_turn = |id: &str, ordinal: u64, reason: &str| MaterializedTurnOutcome {
        command_id: id.into(),
        accepted_ordinal: Some(ordinal - 1),
        turn_start_position: Some(ordinal - 1),
        completed_ordinal: ordinal,
        completed_at_ms: ordinal as i64,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: reason.into(),
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    for turn in [
        make_turn("original", 3, "EndTurn"),
        make_turn(
            "mailbox-wake-12345678",
            6,
            mj_core::acp::PROMPT_UNANSWERED_STOP_REASON,
        ),
    ] {
        conn.execute(
            "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            params![
                "session-1",
                turn.command_id,
                turn.completed_ordinal,
                turn.turn_start_position,
                serialize_turn_outcome(&turn).unwrap()
            ],
        )
        .unwrap();
    }
    let agent = TranscriptBody::Agent {
        chunks: vec![serde_json::json!({"content":{"type":"text","text":"earlier report"}})],
        streaming: false,
    };
    conn.execute("INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,item_kind,body_json) VALUES ('session-1','answer',3,3,3,3,'agent',?1)",[serde_json::to_string(&agent).unwrap()]).unwrap();
    for key in ["parent-1", "parent-2"] {
        conn.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms) VALUES ('session-1',?1,1,'wake','mailbox-wake-12345678',1)",[key]).unwrap();
    }
    let report = load_child_report_view(&conn, "session-1").unwrap().unwrap();
    assert_eq!(report.command_id, "original");
    assert_eq!(report.final_message.as_deref(), Some("earlier report"));
    let deliveries = load_projected_mailbox_deliveries(&conn, "session-1").unwrap();
    assert_eq!(
        deliveries
            .iter()
            .filter(|d| d.status == ProjectedMailboxStatus::Unanswered)
            .map(|d| d.event_key.as_str())
            .collect::<Vec<_>>(),
        ["parent-1", "parent-2"]
    );
}

#[test]
fn mailbox_delivery_state_replay_replacement_and_large_outbox() {
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
        ProjectedMailboxStatus as Status,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let keys: Vec<String> = (0..600).map(|i| format!("key-{i}")).collect();
    let mut facts: Vec<Delivery> = keys
        .iter()
        .map(|key| Delivery::Accepted {
            event_key: key.clone(),
            sender_session_id: Some("sender".into()),
            from_parent: false,
            ordinal: 1,
        })
        .collect();
    facts.push(Delivery::ClaimedByCommand {
        event_keys: keys.clone(),
        carrier_command_id: "old-wake".into(),
        path: Path::Wake,
        ordinal: 1,
    });
    let mutation = MaterializedSessionMutation {
        mailbox_deliveries: facts,
        ..Default::default()
    };
    let aborted = apply_projection_page_test(&path, "session-1", |page| {
        page.apply(1, RELAY_EVENT_GENESIS_DIGEST, &event_digest(1), &mutation)?;
        page.apply(
            3,
            &event_digest(1),
            &event_digest(3),
            &MaterializedSessionMutation::default(),
        )
    });
    assert!(aborted.is_err());
    let conn = open(&path).unwrap();
    assert_eq!(
        conn.query_row("SELECT count(*) FROM mailbox_delivery_state", [], |row| row
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    drop(conn);
    let apply = || {
        apply_projection_event_test(
            &path,
            "session-1",
            1,
            RELAY_EVENT_GENESIS_DIGEST,
            &event_digest(1),
            &mutation,
        )
    };
    assert_eq!(apply().unwrap(), ProjectionApplyOutcome::Applied);
    assert_eq!(apply().unwrap(), ProjectionApplyOutcome::AlreadyApplied);
    let conn = open(&path).unwrap();
    for i in 0..70 {
        let event = mj_core::mailbox::MailboxEvent {
            key: format!("outbox-{i}"),
            source: "parent".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                text: "message".into(),
            },
        };
        conn.execute("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at,accepted_at) VALUES (?1,'session-1',?2,1,'now',?3)", params![event.key,serde_json::to_string(&event).unwrap(), if i % 2 == 0 {Some("now")} else {None}]).unwrap();
    }
    for key in ["outbox-0", "outbox-1", "outbox-3"] {
        conn.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,updated_at_ms) VALUES ('session-1',?1,1,1)", [key]).unwrap();
    }
    conn.execute(
        "UPDATE mailbox_outbox SET failure='fixture failure' WHERE event_key='outbox-3'",
        [],
    )
    .unwrap();
    let deliveries = load_projected_mailbox_deliveries(&conn, "session-1").unwrap();
    for (key, status) in [
        ("outbox-0", Status::Unknown),
        ("outbox-1", Status::Queued),
        ("outbox-3", Status::Failed),
    ] {
        assert_eq!(
            deliveries
                .iter()
                .find(|d| d.event_key == key)
                .unwrap()
                .status,
            status
        );
    }
    assert_eq!(deliveries.len(), 670);
    assert_eq!(
        deliveries
            .iter()
            .filter(|d| d.status == Status::Sent)
            .count(),
        600
    );
    assert_eq!(
        deliveries
            .iter()
            .filter(|d| d.status == Status::Unknown)
            .count(),
        35
    );
    assert_eq!(
        deliveries
            .iter()
            .filter(|d| d.status == Status::Queued)
            .count(),
        34
    );
    // A create retry resets the projection frontier but retains its lineage.
    conn.execute("UPDATE materialized_sessions SET applied_event_ordinal=0, applied_event_digest=?2 WHERE session_id=?1", params!["session-1", RELAY_EVENT_GENESIS_DIGEST]).unwrap();
    drop(conn);
    let redelivery = MaterializedSessionMutation {
        mailbox_deliveries: vec![Delivery::ClaimedByCommand {
            event_keys: vec![keys[0].clone()],
            carrier_command_id: "new-wake".into(),
            path: Path::Wake,
            ordinal: 1,
        }],
        ..Default::default()
    };
    apply_projection_event_test(
        &path,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &redelivery,
    )
    .unwrap();
    let conn = open(&path).unwrap();
    let deliveries = load_projected_mailbox_deliveries(&conn, "session-1").unwrap();
    let replaced = deliveries.iter().find(|d| d.event_key == keys[0]).unwrap();
    assert_eq!(replaced.carrier_command_id.as_deref(), Some("new-wake"));
    assert_eq!(replaced.sender_session_id.as_deref(), Some("sender"));
    assert_eq!(deliveries.len(), 670);
}

#[test]
fn mailbox_delivery_state_turn_handbacks_and_report_order() {
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
        ProjectedMailboxStatus as Status,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    let (_, child) = subagent_pair(&path);
    let wake = "mailbox-wake-12345678";
    let turn = |id: &str, ordinal: u64, outcome| MaterializedTurnOutcome {
        command_id: id.into(),
        accepted_ordinal: Some(ordinal - 1),
        turn_start_position: Some(ordinal - 1),
        completed_ordinal: ordinal,
        completed_at_ms: ordinal as i64,
        outcome,
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let conn = open(&path).unwrap();
    let completed = |reason: &str| TurnOutcomeKind::Completed {
        stop_reason: reason.into(),
    };
    for t in [
        turn("initial-prompt", 2, completed("EndTurn")),
        turn(
            wake,
            4,
            completed(mj_core::acp::PROMPT_UNANSWERED_STOP_REASON),
        ),
        turn("newer-prompt", 6, completed("EndTurn")),
    ] {
        conn.execute(
            "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            params![
                child.id,
                t.command_id,
                t.completed_ordinal,
                t.turn_start_position,
                serialize_turn_outcome(&t).unwrap()
            ],
        )
        .unwrap();
    }
    drop(conn);
    let delivery = MaterializedSessionMutation {
        mailbox_deliveries: vec![Delivery::ClaimedByCommand {
            event_keys: vec!["wake-key".into()],
            carrier_command_id: wake.into(),
            path: Path::Wake,
            ordinal: 1,
        }],
        ..Default::default()
    };
    apply_projection_event_test(
        &path,
        &child.id,
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &delivery,
    )
    .unwrap();
    let report =
        |command_id: &str, message: &str, recorded_at_ms| mj_core::subagent::SubagentHandback {
            command_id: command_id.into(),
            message: message.into(),
            recorded_at_ms,
        };
    assert!(
        record_subagent_handback_to(&path, &child.id, &report("newer-prompt", "new", 1)).unwrap()
    );
    assert!(record_subagent_handback_to(&path, &child.id, &report(wake, "old", 99)).unwrap());
    assert!(
        !record_subagent_handback_to(&path, &child.id, &report(wake, "duplicate", 100)).unwrap()
    );
    assert_eq!(
        load_subagent_report_from(&path, &child.id)
            .unwrap()
            .handback
            .unwrap()
            .message,
        "new"
    );
    let conn = open(&path).unwrap();
    assert_eq!(
        load_projected_mailbox_deliveries(&conn, &child.id).unwrap()[0].status,
        Status::Acknowledged
    );
    assert_eq!(
        load_child_report_view(&conn, &child.id)
            .unwrap()
            .unwrap()
            .final_message
            .as_deref(),
        Some("new")
    );
}

#[test]
fn child_report_view_skips_unanswered_and_interrupted_wakes_but_keeps_ordinary_failures() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let conn = open(&path).unwrap();
    let turn = |id: &str, ordinal: u64, outcome| MaterializedTurnOutcome {
        command_id: id.into(),
        accepted_ordinal: Some(ordinal - 1),
        turn_start_position: Some(ordinal - 1),
        completed_ordinal: ordinal,
        completed_at_ms: ordinal as i64,
        outcome,
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let complete = |stop_reason: &str| TurnOutcomeKind::Completed {
        stop_reason: stop_reason.into(),
    };
    let put = |turn: MaterializedTurnOutcome| {
        conn.execute(
            "INSERT OR REPLACE INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            params![
                "session-1",
                turn.command_id,
                turn.completed_ordinal,
                turn.turn_start_position,
                serialize_turn_outcome(&turn).unwrap()
            ],
        )
        .unwrap();
    };
    put(turn("ordinary-prompt", 2, complete("EndTurn")));
    put(turn(
        "mailbox-wake-12345678",
        4,
        complete(mj_core::acp::PROMPT_UNANSWERED_STOP_REASON),
    ));
    put(turn(
        "mailbox-wake-87654321",
        6,
        TurnOutcomeKind::Interrupted {
            message: "worker restarted".into(),
            reason: None,
        },
    ));
    assert_eq!(
        load_child_report_view(&conn, "session-1")
            .unwrap()
            .unwrap()
            .command_id,
        "ordinary-prompt"
    );
    conn.execute("INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms) VALUES ('session-1','mailbox-wake-12345678','legacy answer',1)",[]).unwrap();
    let legacy = load_child_report_view(&conn, "session-1").unwrap().unwrap();
    assert_eq!(legacy.command_id, "mailbox-wake-12345678");
    assert_eq!(legacy.final_message.as_deref(), Some("legacy answer"));
    put(turn(
        "ordinary-failure",
        8,
        TurnOutcomeKind::Rejected {
            message: "error".into(),
            reason: None,
        },
    ));
    let failure = load_child_report_view(&conn, "session-1").unwrap().unwrap();
    assert_eq!(failure.command_id, "ordinary-failure");
    assert_eq!(failure.final_message, None);
    put(turn("thought-only", 10, complete("EndTurn")));
    let thought = TranscriptBody::Thought {
        chunks: vec![serde_json::json!({"content":{"type":"text","text":"thinking"}})],
        streaming: false,
    };
    conn.execute("INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,item_kind,body_json) VALUES ('session-1','thought',10,10,10,'thought',?1)", [serde_json::to_string(&thought).unwrap()]).unwrap();
    let thought_only = load_child_report_view(&conn, "session-1").unwrap().unwrap();
    assert_eq!(thought_only.command_id, "thought-only");
    assert_eq!(thought_only.final_message, None);
}

#[test]
fn session_handback_turn_order_includes_unprojected_current_turn() {
    let dir = tempfile::tempdir().unwrap();
    for (case, older_first, complete_newer) in [
        ("ahead", true, false),
        ("late-unprojected", false, false),
        ("late-completed", false, true),
    ] {
        let path = dir.path().join(format!("{case}.sqlite3"));
        let (_, child) = subagent_pair(&path);
        let conn = open(&path).unwrap();
        let insert = |id: &str, ordinal: u64| {
            let turn = MaterializedTurnOutcome {
                command_id: id.into(),
                accepted_ordinal: Some(ordinal - 1),
                turn_start_position: Some(ordinal - 1),
                completed_ordinal: ordinal,
                completed_at_ms: ordinal as i64,
                outcome: TurnOutcomeKind::Completed {
                    stop_reason: "EndTurn".into(),
                },
                answered_through: None,
                diagnostic: None,
                usage: None,
                work_facts: None,
            };
            conn.execute(
                "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
                params![
                    child.id,
                    id,
                    ordinal,
                    ordinal - 1,
                    serialize_turn_outcome(&turn).unwrap()
                ],
            )
            .unwrap();
        };
        insert("older-turn", 2);
        if complete_newer {
            insert("newer-turn", 4);
        }
        drop(conn);
        let handback = |command_id: &str, message: &str| mj_core::subagent::SubagentHandback {
            command_id: command_id.into(),
            message: message.into(),
            recorded_at_ms: 1,
        };
        if older_first {
            assert!(
                record_subagent_handback_to(&path, &child.id, &handback("older-turn", "old"))
                    .unwrap()
            );
        }
        assert!(
            record_subagent_handback_to(&path, &child.id, &handback("newer-turn", "new")).unwrap()
        );
        if !older_first {
            assert!(
                record_subagent_handback_to(&path, &child.id, &handback("older-turn", "old"))
                    .unwrap()
            );
        }
        assert_eq!(
            load_subagent_report_from(&path, &child.id)
                .unwrap()
                .handback
                .unwrap()
                .message,
            "new",
            "{case}"
        );
    }
}

#[test]
fn mailbox_delivery_state_derives_turn_outcomes_and_explicit_acknowledgements() {
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
        ProjectedMailboxStatus as Status,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let conn = open(&path).unwrap();
    for (id, ordinal, outcome) in [
        (
            "empty",
            2,
            TurnOutcomeKind::Completed {
                stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
            },
        ),
        (
            "success",
            4,
            TurnOutcomeKind::Completed {
                stop_reason: "EndTurn".into(),
            },
        ),
        (
            "failure",
            6,
            TurnOutcomeKind::Rejected {
                message: "provider failed".into(),
                reason: None,
            },
        ),
        (
            "interrupted",
            8,
            TurnOutcomeKind::Interrupted {
                message: "worker lost".into(),
                reason: None,
            },
        ),
    ] {
        let turn = MaterializedTurnOutcome {
            command_id: id.into(),
            accepted_ordinal: Some(ordinal - 1),
            turn_start_position: Some(ordinal - 1),
            completed_ordinal: ordinal,
            completed_at_ms: ordinal as i64,
            outcome,
            answered_through: None,
            diagnostic: None,
            usage: None,
            work_facts: None,
        };
        conn.execute(
            "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            params![
                "session-1",
                id,
                ordinal,
                ordinal - 1,
                serialize_turn_outcome(&turn).unwrap()
            ],
        )
        .unwrap();
    }
    drop(conn);
    let mut facts = vec![
        Delivery::Accepted {
            event_key: "accepted".into(),
            sender_session_id: None,
            from_parent: true,
            ordinal: 1,
        },
        Delivery::ExplicitlyAcknowledged {
            event_keys: vec!["hook".into()],
            path: Path::ToolHook,
            ordinal: 1,
        },
        Delivery::ExplicitlyAcknowledged {
            event_keys: vec!["toolhook".into()],
            path: Path::ToolHook,
            ordinal: 1,
        },
        Delivery::ExplicitlyAcknowledged {
            event_keys: vec!["steering".into()],
            path: Path::Steering,
            ordinal: 1,
        },
    ];
    facts.extend(
        ["empty", "success", "failure", "interrupted", "inflight"]
            .into_iter()
            .map(|id| Delivery::ClaimedByCommand {
                event_keys: vec![id.into()],
                carrier_command_id: id.into(),
                path: Path::Prompt,
                ordinal: 1,
            }),
    );
    facts.push(Delivery::ClaimedByCommand {
        event_keys: vec!["hook".into()],
        carrier_command_id: "inflight".into(),
        path: Path::Wake,
        ordinal: 1,
    });
    apply_projection_event_test(
        &path,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &MaterializedSessionMutation {
            mailbox_deliveries: facts,
            ..Default::default()
        },
    )
    .unwrap();
    let conn = open(&path).unwrap();
    let by_key: BTreeMap<_, _> = load_projected_mailbox_deliveries(&conn, "session-1")
        .unwrap()
        .into_iter()
        .map(|d| (d.event_key.clone(), d))
        .collect();
    for (key, status) in [
        ("accepted", Status::Accepted),
        ("empty", Status::Unanswered),
        ("success", Status::Acknowledged),
        ("failure", Status::Failed),
        ("interrupted", Status::Unknown),
        ("inflight", Status::Sent),
        ("hook", Status::Acknowledged),
        ("toolhook", Status::Acknowledged),
        ("steering", Status::Acknowledged),
    ] {
        assert_eq!(by_key[key].status, status, "{key}");
    }
    assert_eq!(by_key["hook"].delivery_path, Some(Path::Wake));
    assert_eq!(by_key["toolhook"].delivery_path, Some(Path::ToolHook));
    assert_eq!(by_key["steering"].delivery_path, Some(Path::Steering));
    assert_eq!(by_key["failure"].reason.as_deref(), Some("provider failed"));
}

#[test]
fn mailbox_delivery_state_survives_checkpoint_projection_replacement() {
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
        ProjectedMailboxStatus as Status,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let wake = "mailbox-wake-12345678";
    let mutation = MaterializedSessionMutation {
        mailbox_deliveries: vec![
            Delivery::Accepted {
                event_key: "key".into(),
                sender_session_id: None,
                from_parent: true,
                ordinal: 1,
            },
            Delivery::ClaimedByCommand {
                event_keys: vec!["key".into()],
                carrier_command_id: wake.into(),
                path: Path::Wake,
                ordinal: 1,
            },
        ],
        queued_prompts: Some(vec![MaterializedQueuedPrompt {
            command_id: wake.into(),
            kind: QueuedCommandKind::Prompt,
            content: Vec::new(),
            queued_at_ms: 1,
            accepted_ordinal: Some(1),
        }]),
        ..Default::default()
    };
    apply_projection_event_test(
        &path,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &mutation,
    )
    .unwrap();
    let snapshot = load_materialized_session_from(&path, "session-1")
        .unwrap()
        .unwrap();
    let canonical =
        mj_transcript::projection::canonical_session_from_materialized(&snapshot).unwrap();
    let archive_bytes = serde_json::to_vec(&canonical).unwrap();
    let restored_archive = serde_json::from_slice(&archive_bytes).unwrap();
    let restored = mj_transcript::projection::materialized_session_from_canonical(
        "session-1",
        &restored_archive,
    )
    .unwrap();
    assert_eq!(restored.queued_prompts[0].command_id, wake);
    save_materialized_session_to(&path, &restored).unwrap();
    let conn = open(&path).unwrap();
    let delivery = load_projected_mailbox_deliveries(&conn, "session-1")
        .unwrap()
        .pop()
        .unwrap();
    assert_eq!(delivery.carrier_command_id.as_deref(), Some(wake));
    assert_eq!(delivery.status, Status::Sent);
}

#[test]
fn session_handback_preserves_pre_168_answer_when_latest_is_replaced() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    let (_, child) = subagent_pair(&path);
    let conn = open(&path).unwrap();
    conn.execute("INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms) VALUES (?1,'mailbox-wake-12345678','legacy',1)",[&child.id]).unwrap();
    drop(conn);
    let next = mj_core::subagent::SubagentHandback {
        command_id: "next-turn".into(),
        message: "new".into(),
        recorded_at_ms: 2,
    };
    assert!(record_subagent_handback_to(&path, &child.id, &next).unwrap());
    let conn = open(&path).unwrap();
    let preserved: String = conn.query_row("SELECT message FROM subagent_turn_handbacks WHERE session_id=?1 AND root_command_id='mailbox-wake-12345678'",[&child.id],|row| row.get(0)).unwrap();
    assert_eq!(preserved, "legacy");
    drop(conn);
    let duplicate = mj_core::subagent::SubagentHandback {
        command_id: "mailbox-wake-12345678".into(),
        message: "duplicate".into(),
        recorded_at_ms: 3,
    };
    assert!(!record_subagent_handback_to(&path, &child.id, &duplicate).unwrap());
}

#[test]
fn child_report_view_uses_seeded_latest_turn_without_usage_history() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let mut projection = load_materialized_session_from(&path, "session-1")
        .unwrap()
        .unwrap();
    projection.last_turn_outcome = Some(MaterializedTurnOutcome {
        command_id: "ordinary-turn".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(1),
        completed_ordinal: 2,
        completed_at_ms: 2,
        outcome: TurnOutcomeKind::Rejected {
            message: "failed".into(),
            reason: None,
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    });
    projection.applied_event_ordinal = 2;
    projection.applied_event_digest = event_digest(2);
    save_materialized_session_to(&path, &projection).unwrap();
    let view = child_report_view_from(&path, "session-1").unwrap().unwrap();
    assert_eq!(view.command_id, "ordinary-turn");
    assert!(matches!(view.outcome, TurnOutcomeKind::Rejected { .. }));
}

#[test]
fn mailbox_delivery_state_interrupted_wake_with_empty_restart_is_unknown() {
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
        ProjectedMailboxStatus as Status,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let root = "mailbox-wake-12345678";
    let continuation = mj_core::continuation::restart_continuation_id(root);
    let turn = |id: &str, ordinal: u64, outcome| MaterializedTurnOutcome {
        command_id: id.into(),
        accepted_ordinal: Some(ordinal - 1),
        turn_start_position: Some(ordinal - 1),
        completed_ordinal: ordinal,
        completed_at_ms: ordinal as i64,
        outcome,
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let conn = open(&path).unwrap();
    let unanswered_root = "mailbox-wake-87654321";
    let unanswered_continuation = mj_core::continuation::restart_continuation_id(unanswered_root);
    let unanswered_earlier_2 =
        mj_core::continuation::restart_continuation_id(&unanswered_continuation);
    let unanswered_earlier_3 =
        mj_core::continuation::restart_continuation_id(&unanswered_earlier_2);
    for entry in [
        turn(
            "ordinary-prompt",
            2,
            TurnOutcomeKind::Completed {
                stop_reason: "EndTurn".into(),
            },
        ),
        turn(
            root,
            4,
            TurnOutcomeKind::Interrupted {
                message: "worker restarted".into(),
                reason: Some(mj_core::event_outcome::OutcomeReason::WorkerRestarted),
            },
        ),
        turn(
            &continuation,
            6,
            TurnOutcomeKind::Completed {
                stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
            },
        ),
        // The same root with two older attempts is still an unanswered turn:
        // neither earlier attempt was interrupted or cancelled.
        turn(
            &unanswered_earlier_2,
            7,
            TurnOutcomeKind::Completed {
                stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
            },
        ),
        turn(
            &unanswered_earlier_3,
            8,
            TurnOutcomeKind::Completed {
                stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
            },
        ),
        turn(
            &unanswered_continuation,
            10,
            TurnOutcomeKind::Completed {
                stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
            },
        ),
    ] {
        conn.execute(
            "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            params![
                "session-1",
                entry.command_id,
                entry.completed_ordinal,
                entry.turn_start_position,
                serialize_turn_outcome(&entry).unwrap()
            ],
        )
        .unwrap();
    }
    drop(conn);
    let mutation = MaterializedSessionMutation {
        mailbox_deliveries: vec![Delivery::ClaimedByCommand {
            event_keys: vec!["key".into()],
            carrier_command_id: root.into(),
            path: Path::Wake,
            ordinal: 1,
        }],
        ..Default::default()
    };
    apply_projection_event_test(
        &path,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &mutation,
    )
    .unwrap();
    let mutation = MaterializedSessionMutation {
        mailbox_deliveries: vec![Delivery::ClaimedByCommand {
            event_keys: vec!["key-2".into()],
            carrier_command_id: unanswered_root.into(),
            path: Path::Wake,
            ordinal: 2,
        }],
        ..Default::default()
    };
    apply_projection_event_test(
        &path,
        "session-1",
        2,
        &event_digest(1),
        &event_digest(2),
        &mutation,
    )
    .unwrap();
    let conn = open(&path).unwrap();
    let deliveries = load_projected_mailbox_deliveries(&conn, "session-1").unwrap();
    let status = |key: &str| {
        deliveries
            .iter()
            .find(|delivery| delivery.event_key == key)
            .unwrap()
            .status
    };
    assert_eq!(status("key"), Status::Unknown);
    assert_eq!(status("key-2"), Status::Unanswered);
    assert_eq!(
        load_child_report_view(&conn, "session-1")
            .unwrap()
            .unwrap()
            .command_id,
        "ordinary-prompt"
    );
}

#[test]
fn mailbox_delivery_state_projects_worker_origin_wake_without_outbox() {
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody, Sender};
    use mj_core::relay::{RelayCommand, RelayEvent, RelayObservation, relay_event_digest};
    use mj_core::storage::{ProjectedMailboxPath, ProjectedMailboxStatus};
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let projection = MaterializedSession::empty("session-1");
    let wake = "mailbox-wake-12345678";
    let message = MailboxEvent {
        key: "worker-origin".into(),
        source: "session_message".into(),
        wake: true,
        created_at_ms: 1,
        body: MailboxEventBody::SessionMessage {
            from: Sender::Session {
                id: "peer-id".into(),
                title: "peer".into(),
            },
            text: "not stored in the sidecar".into(),
        },
    };
    let mut event = RelayEvent {
        format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
        ordinal: 1,
        previous_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
        digest: String::new(),
        recorded_at_ms: 1,
        command_id: None,
        observation: RelayObservation::CommandQueued {
            command_id: wake.into(),
            command: RelayCommand::MailboxWake {
                events: vec![message],
            },
            created_at_ms: 1,
            insert_at_front: false,
        },
    };
    event.digest = relay_event_digest(&event).unwrap();
    let mutation = mj_transcript::projection::project_relay_event(&projection, &event)
        .unwrap()
        .mutation;
    apply_projection_event_test(
        &path,
        "session-1",
        1,
        &event.previous_digest,
        &event.digest,
        &mutation,
    )
    .unwrap();
    let conn = open(&path).unwrap();
    assert_eq!(
        conn.query_row(
            "SELECT count(*) FROM mailbox_outbox WHERE target_session_id='session-1'",
            [],
            |row| row.get::<_, i64>(0)
        )
        .unwrap(),
        0
    );
    let delivery = load_projected_mailbox_deliveries(&conn, "session-1")
        .unwrap()
        .pop()
        .unwrap();
    assert_eq!(delivery.event_key, "worker-origin");
    assert_eq!(delivery.sender_session_id.as_deref(), Some("peer-id"));
    assert!(!delivery.from_parent);
    assert_eq!(delivery.delivery_path, Some(ProjectedMailboxPath::Wake));
    assert_eq!(delivery.status, ProjectedMailboxStatus::Sent);
}

#[test]
fn mailbox_delivery_state_clear_discards_only_pending_and_allows_new_claims() {
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
        ProjectedMailboxStatus as Status,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let accepted = |key: &str, ordinal| Delivery::Accepted {
        event_key: key.into(),
        sender_session_id: None,
        from_parent: true,
        ordinal,
    };
    let apply = |ordinal, mutation: MaterializedSessionMutation| {
        let previous = if ordinal == 1 {
            RELAY_EVENT_GENESIS_DIGEST.to_owned()
        } else {
            event_digest(ordinal - 1)
        };
        apply_projection_event_test(
            &path,
            "session-1",
            ordinal,
            &previous,
            &event_digest(ordinal),
            &mutation,
        )
        .unwrap();
    };
    apply(
        1,
        MaterializedSessionMutation {
            mailbox_deliveries: vec![
                accepted("pending", 1),
                accepted("claimed", 1),
                accepted("acknowledged", 1),
                accepted("redelivered-claim", 1),
                accepted("redelivered-ack", 1),
                accepted("redelivered-unclaimed", 1),
                Delivery::ClaimedByCommand {
                    event_keys: vec!["claimed".into()],
                    carrier_command_id: "prompt".into(),
                    path: Path::Prompt,
                    ordinal: 1,
                },
                Delivery::ExplicitlyAcknowledged {
                    event_keys: vec!["acknowledged".into()],
                    path: Path::ToolHook,
                    ordinal: 1,
                },
            ],
            ..Default::default()
        },
    );
    apply(
        2,
        MaterializedSessionMutation {
            clear_mailbox: true,
            ..Default::default()
        },
    );
    apply(
        3,
        MaterializedSessionMutation {
            mailbox_deliveries: vec![
                accepted("new", 3),
                accepted("redelivered-claim", 3),
                accepted("redelivered-unclaimed", 3),
                Delivery::ClaimedByCommand {
                    event_keys: vec!["redelivered-claim".into()],
                    carrier_command_id: "new-prompt".into(),
                    path: Path::Prompt,
                    ordinal: 3,
                },
                Delivery::ExplicitlyAcknowledged {
                    event_keys: vec!["redelivered-ack".into()],
                    path: Path::ToolHook,
                    ordinal: 3,
                },
            ],
            ..Default::default()
        },
    );
    let conn = open(&path).unwrap();
    // Replaying an old reset must not discard acceptances after that reset.
    mailbox::clear_mailbox_with(&conn, "session-1", 2).unwrap();
    let rows: BTreeMap<_, _> = load_projected_mailbox_deliveries(&conn, "session-1")
        .unwrap()
        .into_iter()
        .map(|row| (row.event_key.clone(), row))
        .collect();
    assert_eq!(rows["pending"].status, Status::Failed);
    assert_eq!(
        rows["pending"].reason.as_deref(),
        Some(mailbox::MAILBOX_CLEARED_REASON)
    );
    assert_eq!(rows["claimed"].status, Status::Sent);
    assert_eq!(rows["acknowledged"].status, Status::Acknowledged);
    assert_eq!(rows["new"].status, Status::Accepted);
    assert_eq!(rows["redelivered-unclaimed"].status, Status::Failed);
    assert_eq!(rows["redelivered-claim"].status, Status::Sent);
    assert_eq!(rows["redelivered-ack"].status, Status::Acknowledged);
    for key in [
        "claimed",
        "acknowledged",
        "new",
        "redelivered-claim",
        "redelivered-ack",
    ] {
        let reason: Option<String> = conn.query_row("SELECT discarded_reason FROM mailbox_delivery_state WHERE session_id='session-1' AND event_key=?1", [key], |row| row.get(0)).unwrap();
        assert_eq!(reason, None, "{key}");
    }
}

#[test]
fn mailbox_delivery_state_recovers_pre_upgrade_outbox_attribution() {
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody, Sender};
    use mj_core::storage::{
        MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
    };
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    save_session_to(&path, &session("session-1", "project-1")).unwrap();
    let conn = open(&path).unwrap();
    for (key, parent) in [
        ("parent-prompt", true),
        ("parent-hook", true),
        ("peer-prompt", false),
        ("peer-hook", false),
    ] {
        let event = MailboxEvent {
            key: key.into(),
            source: "fixture".into(),
            wake: true,
            created_at_ms: 1,
            body: if parent {
                MailboxEventBody::ParentMessage {
                    text: "parent".into(),
                }
            } else {
                MailboxEventBody::SessionMessage {
                    from: Sender::Session {
                        id: "peer".into(),
                        title: "Peer".into(),
                    },
                    text: "peer".into(),
                }
            },
        };
        conn.execute("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at,accepted_at,accepted_ordinal) VALUES (?1,'session-1',?2,1,'now','now',7)", params![key, serde_json::to_string(&event).unwrap()]).unwrap();
    }
    drop(conn);
    apply_projection_event_test(
        &path,
        "session-1",
        1,
        RELAY_EVENT_GENESIS_DIGEST,
        &event_digest(1),
        &MaterializedSessionMutation {
            mailbox_deliveries: vec![
                Delivery::ClaimedByCommand {
                    event_keys: vec!["parent-prompt".into(), "peer-prompt".into()],
                    carrier_command_id: "prompt".into(),
                    path: Path::Prompt,
                    ordinal: 1,
                },
                Delivery::ExplicitlyAcknowledged {
                    event_keys: vec!["parent-hook".into(), "peer-hook".into()],
                    path: Path::ToolHook,
                    ordinal: 1,
                },
            ],
            ..Default::default()
        },
    )
    .unwrap();
    let conn = open(&path).unwrap();
    let rows: BTreeMap<_, _> = load_projected_mailbox_deliveries(&conn, "session-1")
        .unwrap()
        .into_iter()
        .map(|row| (row.event_key.clone(), row))
        .collect();
    for suffix in ["prompt", "hook"] {
        let parent = &rows[&format!("parent-{suffix}")];
        assert!(parent.from_parent);
        assert_eq!(parent.accepted_ordinal, Some(7));
        let peer = &rows[&format!("peer-{suffix}")];
        assert!(!peer.from_parent);
        assert_eq!(peer.sender_session_id.as_deref(), Some("peer"));
        assert_eq!(peer.accepted_ordinal, Some(7));
    }
}

/// A correction belongs to the finish it names. A later clean local finish
/// replaces the mail record with its own exact key, and a daemon-recorded
/// finish with no mail record never falls back to an older correction.
#[test]
fn report_mail_follows_the_current_finish_not_an_older_correction() {
    const CHILD_ENV: &str = "MJ_REPORT_MAIL_CURRENT_FINISH_TEST";
    const NAME: &str = "report_mail_follows_the_current_finish_not_an_older_correction";
    if std::env::var_os(CHILD_ENV).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            NAME,
        ))
        .env(CHILD_ENV, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let _writer = install_isolated_test_writer();
    let mut parent = session("parent", "project");
    parent.state = mj_core::state::SessionState::Running;
    save_session(&parent).unwrap();
    let mut child = session("child", "project");
    child.state = mj_core::state::SessionState::Running;
    save_subagent_session(&child, &test_subagent("parent", "child")).unwrap();
    let identity = |ordinal: u64| mj_core::subagent::SubagentFinishIdentity::Turn {
        start_position: ordinal.saturating_sub(1),
        completed_ordinal: ordinal,
        state: "completed".into(),
    };
    let report = |unanswered: &[&str]| {
        serde_json::from_value::<mj_core::mailbox::SubagentFinishedReport>(serde_json::json!({
            "child_session_id": child.id,
            "task_name": "probe",
            "state": "completed",
            "finished": true,
            "output": "done",
            "report_dir": null,
            "unanswered_event_keys": unanswered,
        }))
        .unwrap()
    };
    // Turn 1 delivered locally but left a parent message unanswered: the
    // db-owned report is a correction under its own key.
    let mut reconcile = LocalFinishReconcile::default();
    reconcile.peer_delivery_possible.insert(child.id.clone());
    enqueue_subagent_reports_with_locally_reported(
        parent.id.clone(),
        vec![(identity(9), report(&["parent-mail-1"]))],
        Vec::new(),
        reconcile,
    )
    .unwrap();
    let turn_one_key =
        mj_core::subagent::subagent_unanswered_correction_key(&parent.id, &child.id, &identity(9));
    assert_eq!(
        load_report_mail(&parent.id, &child.id).unwrap(),
        Some(ReportMail {
            key: turn_one_key.clone(),
            accepted_ordinal: None,
        })
    );

    // Turn 2 is a clean local finish the parent already accepted at ordinal
    // 99; the daemon records an already-accepted row and the exact mail.
    let turn_two_key = mj_core::subagent::subagent_report_key(&parent.id, &child.id, &identity(11));
    let mut reconcile = LocalFinishReconcile::default();
    reconcile.confirmed.insert(child.id.clone(), 99);
    let mut clean = report(&[]);
    clean.message_deliveries = vec![serde_json::json!({
        "event_key": "parent-mail-1",
        "status": "unanswered",
    })];
    enqueue_subagent_reports_with_locally_reported(
        parent.id.clone(),
        vec![(identity(11), clean)],
        Vec::new(),
        reconcile,
    )
    .unwrap();
    assert_eq!(
        load_report_mail(&parent.id, &child.id).unwrap(),
        Some(ReportMail {
            key: turn_two_key.clone(),
            accepted_ordinal: Some(99),
        }),
        "the current finish's mail wins over Turn 1's correction"
    );
    assert!(
        pending_mailbox_events(10)
            .unwrap()
            .iter()
            .all(|row| row.event_key != turn_two_key),
        "an already-accepted local finish adds nothing pending"
    );
    let connection = open_reader(&database_path()).unwrap();
    let (accepted_at, accepted_ordinal, event_json): (Option<String>, Option<i64>, String) =
        connection
            .query_row(
                "SELECT accepted_at, accepted_ordinal, event_json FROM mailbox_outbox WHERE event_key=?1",
                [&turn_two_key],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .unwrap();
    assert!(
        accepted_at.is_some(),
        "the local finish is recorded as already accepted"
    );
    assert_eq!(accepted_ordinal, Some(99));
    let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body else {
        panic!("wrong report");
    };
    assert!(
        report.message_deliveries.is_empty(),
        "the local finish carried no delivery details"
    );

    // A daemon-recorded finish that never wrote an outbox row must not
    // resolve to the old correction.
    let child_id = child.id.clone();
    let next_identity = identity(13);
    submit_database_write("advance reported finish without mail", move |connection| {
        let stored: String = connection.query_row(
            "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
            [&child_id],
            |row| row.get(0),
        )?;
        let mut relation: mj_core::subagent::SubagentRecord = serde_json::from_str(&stored)?;
        relation.reported_finish = Some(next_identity);
        connection.execute(
            "UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1",
            rusqlite::params![child_id, serde_json::to_string(&relation)?],
        )?;
        Ok(())
    })
    .unwrap();
    assert_eq!(load_report_mail(&parent.id, &child.id).unwrap(), None);
}

/// A stale reconciliation of Turn 1 must not enqueue a second plain report or
/// move `reported_finish` back after Turn 2 advanced it, even though Turn 1's
/// unanswered keys were already advised by its correction row and are
/// therefore filtered out here as previously told.
#[test]
fn a_stale_reconciliation_never_reinserts_a_finish_already_advised_by_its_correction() {
    const CHILD_ENV: &str = "MJ_REPORT_MAIL_STALE_RECONCILE_TEST";
    const NAME: &str =
        "a_stale_reconciliation_never_reinserts_a_finish_already_advised_by_its_correction";
    if std::env::var_os(CHILD_ENV).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            NAME,
        ))
        .env(CHILD_ENV, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let _writer = install_isolated_test_writer();
    let mut parent = session("parent", "project");
    parent.state = mj_core::state::SessionState::Running;
    save_session(&parent).unwrap();
    let mut child = session("child", "project");
    child.state = mj_core::state::SessionState::Running;
    save_subagent_session(&child, &test_subagent("parent", "child")).unwrap();
    let identity = |ordinal: u64| mj_core::subagent::SubagentFinishIdentity::Turn {
        start_position: ordinal.saturating_sub(1),
        completed_ordinal: ordinal,
        state: "completed".into(),
    };
    let report = |unanswered: &[&str]| {
        serde_json::from_value::<mj_core::mailbox::SubagentFinishedReport>(serde_json::json!({
            "child_session_id": child.id,
            "task_name": "probe",
            "state": "completed",
            "finished": true,
            "output": "done",
            "report_dir": null,
            "unanswered_event_keys": unanswered,
        }))
        .unwrap()
    };
    // Turn 1 delivered locally but left a parent message unanswered, so its
    // correction row names that message under the correction key.
    let turn_one = identity(9);
    let turn_one_correction =
        mj_core::subagent::subagent_unanswered_correction_key(&parent.id, &child.id, &turn_one);
    let mut reconcile = LocalFinishReconcile::default();
    reconcile.peer_delivery_possible.insert(child.id.clone());
    enqueue_subagent_reports_with_locally_reported(
        parent.id.clone(),
        vec![(turn_one.clone(), report(&["parent-mail-1"]))],
        Vec::new(),
        reconcile,
    )
    .unwrap();
    assert!(
        pending_mailbox_events(10)
            .unwrap()
            .iter()
            .any(|row| row.event_key == turn_one_correction)
    );

    // Turn 2 advanced the stored marker with an accepted local finish.
    let turn_two = identity(11);
    let turn_two_key = mj_core::subagent::subagent_report_key(&parent.id, &child.id, &turn_two);
    let mut reconcile = LocalFinishReconcile::default();
    reconcile.confirmed.insert(child.id.clone(), 99);
    enqueue_subagent_reports_with_locally_reported(
        parent.id.clone(),
        vec![(turn_two.clone(), report(&[]))],
        Vec::new(),
        reconcile,
    )
    .unwrap();
    assert_eq!(stored_reported_finish(&child.id), Some(turn_two.clone()));

    // The late Turn 1 reconciliation filters out the key its correction
    // already advised, which would otherwise make it look like a plain,
    // unenqueued report.
    let mut reconcile = LocalFinishReconcile::default();
    reconcile.peer_delivery_possible.insert(child.id.clone());
    enqueue_subagent_reports_with_locally_reported(
        parent.id.clone(),
        vec![(turn_one.clone(), report(&["parent-mail-1"]))],
        Vec::new(),
        reconcile,
    )
    .unwrap();

    let turn_one_plain = mj_core::subagent::subagent_report_key(&parent.id, &child.id, &turn_one);
    assert!(
        !mailbox_event_exists(&turn_one_plain).unwrap(),
        "a stale reconciliation must not insert a plain Turn 1 report"
    );
    assert!(
        mailbox_event_exists(&turn_one_correction).unwrap(),
        "Turn 1's correction row remains the only report for that finish"
    );
    assert_eq!(
        stored_reported_finish(&child.id),
        Some(turn_two),
        "the stale reconciliation must not move the marker back"
    );
    assert_eq!(
        load_report_mail(&parent.id, &child.id).unwrap(),
        Some(ReportMail {
            key: turn_two_key,
            accepted_ordinal: Some(99),
        }),
        "the current finish's mail stays the accepted Turn 2 row"
    );
}

fn stored_reported_finish(child: &str) -> Option<mj_core::subagent::SubagentFinishIdentity> {
    let connection = open_reader(&database_path()).unwrap();
    let stored: String = connection
        .query_row(
            "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
            [child],
            |row| row.get(0),
        )
        .unwrap();
    serde_json::from_str::<mj_core::subagent::SubagentRecord>(&stored)
        .unwrap()
        .reported_finish
}

/// Steady-state handback sweeps read first: a batch whose turns are already
/// stored opens no write transaction, and a mixed batch inserts only the
/// missing turns once, in one transaction.
#[test]
fn sync_subagent_handbacks_writes_only_missing_turns_and_reads_first() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("sync-handbacks.sqlite3");
    let (_, child) = subagent_pair(&path);
    let handback = |command_id: &str, message: &str, recorded_at_ms: i64| {
        mj_core::subagent::SubagentHandback {
            command_id: command_id.into(),
            message: message.into(),
            recorded_at_ms,
        }
    };
    let first = handback("turn-a", "a", 1);
    let second = handback("turn-b", "b", 2);
    // A restart continuation carries `turn-a`; it is not a new turn.
    let duplicate = handback("auto-continue-restart-1-turn-a", "duplicate", 3);
    let batch = vec![first.clone(), second.clone(), duplicate];
    assert_eq!(
        sync_subagent_handbacks_to(&path, &child.id, &batch).unwrap(),
        2,
        "one row per carried turn"
    );
    let rows: Vec<(String, String)> = {
        let connection = open_reader(&path).unwrap();
        let mut statement = connection
            .prepare("SELECT root_command_id, message FROM subagent_turn_handbacks WHERE session_id=?1 ORDER BY root_command_id")
            .unwrap();
        statement
            .query_map([&child.id], |row| Ok((row.get(0)?, row.get(1)?)))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap()
    };
    assert_eq!(
        rows,
        [
            ("turn-a".to_owned(), "a".to_owned()),
            ("turn-b".to_owned(), "b".to_owned()),
        ]
    );

    let data_version = |path: &std::path::Path| -> i64 {
        open_reader(path)
            .unwrap()
            .query_row("PRAGMA data_version", [], |row| row.get(0))
            .unwrap()
    };
    let before = data_version(&path);
    assert_eq!(
        sync_subagent_handbacks_to(&path, &child.id, &batch).unwrap(),
        0,
        "an identical repeat records nothing"
    );
    assert_eq!(
        data_version(&path),
        before,
        "the steady-state repeat opens no write transaction"
    );

    // Only the new turn is written; an already-known turn in the same batch
    // is skipped.
    let third = handback("turn-c", "c", 4);
    assert_eq!(
        sync_subagent_handbacks_to(&path, &child.id, &[first, third]).unwrap(),
        1
    );
    assert_eq!(
        sync_subagent_handbacks_to(&path, &child.id, &[second]).unwrap(),
        0
    );
}

#[test]
fn superseded_protocol_and_tool_spill_leave_replacement_state_intact() {
    const CHILD: &str = "MJ_TEST_SUPERSEDED_PROTOCOL_SPILL";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            "superseded_protocol_and_tool_spill_leave_replacement_state_intact",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = install_isolated_test_writer();
    save_session(&session("session-1", "project-1")).unwrap();
    let mut cut = MaterializedSession::empty("session-1");
    cut.applied_event_ordinal = 2;
    cut.applied_event_digest = event_digest(2);
    cut.transcript.push(tool_item(1, "file", "old", "new"));
    save_materialized_session(&cut).unwrap();
    let stale = read_projection_generation("session-1").unwrap();
    save_materialized_session(&cut).unwrap();
    record_operator_away_worker_protocol("session-1".into(), stale + 1, 42).unwrap();
    let error = record_operator_away_worker_protocol("session-1".into(), stale, 7).unwrap_err();
    assert!(error.is::<ProjectionSupersededError>());
    let conn = open_reader(&database_path()).unwrap();
    let protocol: u32 = conn
        .query_row(
            "SELECT protocol FROM operator_away_workers WHERE session_id='session-1'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(protocol, 42);
    let before = load_materialized_session("session-1").unwrap();
    let error = spill_and_trim_settled_tools_versioned("session-1", stale, 2).unwrap_err();
    assert!(error.is::<ProjectionSupersededError>());
    assert_eq!(load_materialized_session("session-1").unwrap(), before);
}

#[test]
fn record_permanent_child_close_intent_preserves_live_states_and_parks() {
    const ENV: &str = "MJ_TEST_PERMANENT_CHILD_CLOSE";
    if std::env::var_os(ENV).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            "record_permanent_child_close_intent_preserves_live_states_and_parks",
        ))
        .env(ENV, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let _writer = install_isolated_test_writer();
    save_session(&session("parent", "project")).unwrap();
    for (id, initial, expected) in [
        (
            "disconnected",
            SessionState::Disconnected,
            SessionState::Disconnected,
        ),
        (
            "checkpointing",
            SessionState::Checkpointing,
            SessionState::Checkpointing,
        ),
        ("borrower", SessionState::Parked, SessionState::Destroying),
        ("owner", SessionState::Parked, SessionState::Closing),
        ("error", SessionState::Error, SessionState::Error),
        ("closing", SessionState::Closing, SessionState::Closing),
        ("stopped", SessionState::Stopped, SessionState::Stopped),
    ] {
        let mut child = session(id, "project");
        child.state = initial;
        child.target = Some(Box::new(TargetLocator::LocalBare {
            worker_root: PathBuf::from(format!("/worker/{id}")),
        }));
        save_session(&child).unwrap();
        let connection = open(&database_path()).unwrap();
        let mut relation = test_subagent("parent", id);
        relation.resume_with_parent = true;
        connection.execute("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?1,'parent',?1,?2)", params![id, serde_json::to_string(&relation).unwrap()]).unwrap();
        if id == "borrower" {
            connection.execute("UPDATE environment_bindings SET environment_id=(SELECT environment_id FROM environment_bindings WHERE session_id='parent') WHERE session_id=?1", [id]).unwrap();
        }
        record_permanent_child_close_intent(id).unwrap();
        let expected_kind = if matches!(
            initial,
            SessionState::Disconnected
                | SessionState::Checkpointing
                | SessionState::Error
                | SessionState::Closing
                | SessionState::Parked
        ) {
            None
        } else {
            Some(mj_core::state::move_machine::CloseKind::Close)
        };
        for _ in 0..2 {
            let snapshot = actor_submission_check(id, None).unwrap();
            assert_eq!(snapshot.state, Some(expected), "{id}");
            assert_eq!(snapshot.close_kind, expected_kind, "{id}");
            assert!(!snapshot.resume_with_parent, "{id}");
            if expected_kind.is_none() {
                save_lifecycle_session(&load_session_record(id).unwrap().unwrap()).unwrap();
            }
        }
    }
    let mut rolled_back = load_session_record("closing").unwrap().unwrap();
    rolled_back.state = SessionState::Error;
    save_lifecycle_session(&rolled_back).unwrap();
    assert_eq!(
        actor_submission_check("closing", None).unwrap().close_kind,
        None
    );
}
