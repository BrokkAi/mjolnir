//! Read stopped worker roots without upgrading or repairing their contents.
use std::collections::BTreeMap;
use std::fs::{self, OpenOptions, TryLockError};
use std::ops::ControlFlow;
use std::path::Path;

use super::db::legacy_journal::{sealed_relay_journal_metadata, visit_relay_journal_file};
use super::{
    RELAY_ACTIVE_SEGMENT, RELAY_JOURNAL_DIR, RELAY_ROOT_DURABLE_ARTIFACTS, RELAY_STATE_FILE,
    RELAY_STATE_VERSION, RelaySnapshot, validate_relay_event, validate_relay_event_self,
};
use anyhow::{Context, Result, bail};
use mj_core::relay::legacy_apply::apply_relay_event;
use serde_json::{Value, json};

pub const INSPECT_ROOT_IN_USE_EXIT_CODE: i32 = 42;

#[derive(Debug)]
pub enum InspectError {
    InUse,
    Unsupported(u32),
    Other(anyhow::Error),
}
impl From<anyhow::Error> for InspectError {
    fn from(value: anyhow::Error) -> Self {
        Self::Other(value)
    }
}

pub fn inspect_root(
    root: &Path,
    mode: &str,
    ids: &[String],
) -> std::result::Result<Value, InspectError> {
    inspect_inner(root, mode, ids)
}

fn inspect_inner(
    root: &Path,
    mode: &str,
    ids: &[String],
) -> std::result::Result<Value, InspectError> {
    let lock_path = root.join("worker.lock");
    let lock = match OpenOptions::new().read(true).open(&lock_path) {
        Ok(file) => {
            match file.try_lock_shared() {
                Ok(()) => (),
                Err(TryLockError::WouldBlock) => return Err(InspectError::InUse),
                Err(TryLockError::Error(e)) => return Err(anyhow::Error::new(e).into()),
            }
            Some(file)
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => None,
        Err(e) => return Err(anyhow::Error::new(e).into()),
    };
    // Controller callers hold WorkerPermit, excluding starts for the whole
    // read. A live-host script colliding with a worker holding this lock fails.
    let mut present = false;
    for name in RELAY_ROOT_DURABLE_ARTIFACTS {
        present |= root
            .join(name)
            .try_exists()
            .context("inspect relay artifacts")?;
    }
    if !present {
        return Ok(match mode {
            "receipt-check" => {
                json!({"present": false, "handled_commands": ids.iter().map(|id| (id.clone(), false)).collect::<BTreeMap<_,_>>()})
            }
            "summary" => {
                json!({"present": false, "execution": null, "latest_ordinal": 0, "native_session_id": null, "locally_reported_finishes": [], "handled_commands": {}})
            }
            "export-events" => json!({"present": false, "events": [], "handled_commands": {}}),
            _ => return Err(anyhow::anyhow!("unknown inspect mode {mode}").into()),
        });
    }
    // Without an existing lock file a concurrent uncoordinated worker could
    // create one while we read. Do not create files in an inspected root.
    if lock.is_none() {
        return Err(anyhow::anyhow!("worker lock missing for existing relay").into());
    }
    let database = super::db::inspect_read_only(root, mode == "export-events")?;
    let (snapshot, events) = if let Some(image) = database {
        image
    } else {
        let state = fs::read(root.join(RELAY_STATE_FILE)).context("read relay snapshot")?;
        let header: Value =
            serde_json::from_slice(&state).context("parse relay snapshot header")?;
        let version = header
            .get("format_version")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        if version > u64::from(RELAY_STATE_VERSION) {
            return Err(InspectError::Unsupported(
                version.min(u64::from(u32::MAX)) as u32
            ));
        }
        let mut snapshot: RelaySnapshot =
            serde_json::from_slice(&state).context("parse relay snapshot")?;
        let tail_only = match mode {
            "receipt-check" | "summary" => true,
            "export-events" => false,
            _ => return Err(anyhow::anyhow!("unknown inspect mode {mode}").into()),
        };
        let mut events = Vec::new();
        let journal = root.join(RELAY_JOURNAL_DIR);
        match fs::read_dir(&journal) {
            Ok(entries) => {
                for entry in entries {
                    let path = entry.context("read journal entry")?.path();
                    let is_active = path.file_name().is_some_and(|n| n == RELAY_ACTIVE_SEGMENT);
                    let is_sealed = path.extension().is_some_and(|e| e == "gz");
                    if is_sealed
                        && tail_only
                        && sealed_relay_journal_metadata(&path)?.file_last_ordinal
                            < snapshot.latest_ordinal
                    {
                        continue;
                    }
                    if is_active || is_sealed {
                        visit_relay_journal_file(&path, |event, _| {
                            if !tail_only || event.ordinal >= snapshot.latest_ordinal {
                                events.push(event);
                            }
                            Ok(ControlFlow::Continue(()))
                        })?;
                    }
                }
            }
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => (),
            Err(e) => return Err(anyhow::Error::new(e).into()),
        }
        events.sort_by_key(|event| event.ordinal);
        let mut deduped: Vec<mj_core::relay::RelayEvent> = Vec::with_capacity(events.len());
        for event in events {
            if let Some(prev) = deduped.last()
                && prev.ordinal == event.ordinal
            {
                if prev.digest != event.digest {
                    return Err(anyhow::anyhow!(
                        "conflicting relay journal records at ordinal {}",
                        event.ordinal
                    )
                    .into());
                }
                continue;
            }
            deduped.push(event);
        }
        let events = deduped;
        for event in &events {
            validate_relay_event_self(event)?;
            if event.ordinal == snapshot.latest_ordinal && event.digest != snapshot.latest_digest {
                return Err(anyhow::anyhow!(
                    "relay journal conflicts with snapshot at ordinal {}",
                    event.ordinal
                )
                .into());
            }
            if event.ordinal > snapshot.latest_ordinal {
                validate_relay_event(snapshot.latest_ordinal, &snapshot.latest_digest, event)?;
                apply_relay_event(&mut snapshot, event)?;
                snapshot.latest_ordinal = event.ordinal;
                snapshot.latest_digest = event.digest.clone();
            }
        }
        (snapshot, events)
    };
    let receipts: BTreeMap<_, _> = snapshot
        .handled_commands
        .iter()
        .map(|(id, receipt)| {
            (
                id,
                json!({"accepted_ordinal": receipt.accepted_ordinal, "outcome": receipt.outcome}),
            )
        })
        .collect();
    let result = match mode {
        "receipt-check" => {
            json!({"present": true, "handled_commands": ids.iter().map(|id| (id.clone(), snapshot.handled_commands.contains_key(id))).collect::<BTreeMap<_,_>>()})
        }
        "summary" => {
            json!({"present": true, "execution": snapshot.execution, "latest_ordinal": snapshot.latest_ordinal, "native_session_id": snapshot.native_session_id, "locally_reported_finishes": snapshot.locally_reported_finishes, "handled_commands": receipts})
        }
        "export-events" => {
            json!({"present": true, "events": events, "handled_commands": receipts})
        }
        _ => bail_mode(mode)?,
    };
    drop(lock);
    Ok(result)
}

fn bail_mode(mode: &str) -> Result<Value> {
    bail!("unknown inspect mode {mode}")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::relay::{
        DurableRelay,
        test_support::{prompt, submit_relay},
    };

    fn file_metadata(root: &Path) -> BTreeMap<std::ffi::OsString, (u64, std::time::SystemTime)> {
        fs::read_dir(root)
            .unwrap()
            .map(|entry| {
                let entry = entry.unwrap();
                let metadata = entry.metadata().unwrap();
                (
                    entry.file_name(),
                    (metadata.len(), metadata.modified().unwrap()),
                )
            })
            .collect()
    }

    #[test]
    fn inspect_closed_database_does_not_change_files() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let (db, _) =
            super::super::db::RelayDb::open_or_migrate(root.path(), "inspect-test").unwrap();
        drop(db);
        let before = file_metadata(root.path());
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(root.path(), fs::Permissions::from_mode(0o500)).unwrap();
        }
        let result = inspect_root(root.path(), "summary", &[]).unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(root.path(), fs::Permissions::from_mode(0o700)).unwrap();
        }
        assert_eq!(result["present"], true);
        assert_eq!(file_metadata(root.path()), before);
    }

    #[test]
    fn inspect_recovers_wal_tail_without_changing_root() {
        let source = tempfile::tempdir().unwrap();
        let (mut db, mut state) =
            super::super::db::RelayDb::open_or_migrate(source.path(), "inspect-test").unwrap();
        state.native_session_id = Some("from-wal".into());
        db.commit_batch(&state, &[], None).unwrap();
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        for name in ["relay.db", "relay.db-wal", "relay-state.json"] {
            fs::copy(source.path().join(name), root.path().join(name)).unwrap();
        }
        assert!(
            fs::metadata(root.path().join("relay.db-wal"))
                .unwrap()
                .len()
                > 0
        );
        let before = file_metadata(root.path());
        let result = inspect_root(root.path(), "summary", &[]).unwrap();
        assert_eq!(result["native_session_id"], "from-wal");
        assert_eq!(file_metadata(root.path()), before);
        drop(db);
    }

    #[test]
    fn inspect_rejects_newer_sqlite_schema() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let (db, _) =
            super::super::db::RelayDb::open_or_migrate(root.path(), "inspect-test").unwrap();
        drop(db);
        let conn = rusqlite::Connection::open(root.path().join("relay.db")).unwrap();
        conn.execute_batch("PRAGMA user_version = 2;").unwrap();
        drop(conn);
        assert!(matches!(
            inspect_root(root.path(), "summary", &[]),
            Err(InspectError::Unsupported(2))
        ));
    }

    #[test]
    fn inspect_falls_back_to_newer_legacy_state() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let relay = DurableRelay::open(root.path(), "inspect-test", "test").unwrap();
        let legacy = serde_json::to_vec(&relay.snapshot).unwrap();
        super::super::test_support::export_legacy_root(relay);
        let (db, _) =
            super::super::db::RelayDb::open_or_migrate(root.path(), "inspect-test").unwrap();
        drop(db);
        let mut value: Value = serde_json::from_slice(&legacy).unwrap();
        value["native_session_id"] = json!("legacy-newer");
        fs::write(
            root.path().join(RELAY_STATE_FILE),
            serde_json::to_vec(&value).unwrap(),
        )
        .unwrap();
        let result = inspect_root(root.path(), "summary", &[]).unwrap();
        assert_eq!(result["native_session_id"], "legacy-newer");
    }

    #[test]
    fn inspect_replays_receipt_from_unpersisted_tail_without_writing() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let mut relay = DurableRelay::open(root.path(), "inspect-test", "test").unwrap();
        let path = root.path().join(RELAY_STATE_FILE);
        let old = serde_json::to_vec(&relay.snapshot).unwrap();
        submit_relay(&mut relay, "tail-command", prompt("hello"));
        super::super::test_support::export_legacy_root(relay);
        fs::write(&path, &old).unwrap();
        let ids = vec!["tail-command".to_owned()];
        let result = inspect_root(root.path(), "receipt-check", &ids).unwrap();
        assert_eq!(result["handled_commands"]["tail-command"], true);
        assert_eq!(fs::read(path).unwrap(), old);
    }

    #[test]
    fn inspect_treats_seed_only_root_as_uninitialized() {
        let root = tempfile::tempdir().unwrap();
        fs::write(
            root.path().join(super::super::RESTORED_RELAY_SEED_FILE),
            b"{}",
        )
        .unwrap();
        let ids = vec!["parked-move:op".to_owned()];
        let result = inspect_root(root.path(), "receipt-check", &ids).unwrap();
        assert_eq!(result["present"], false);
        assert_eq!(result["handled_commands"]["parked-move:op"], false);
    }

    #[test]
    fn receipt_check_skips_sealed_segments_already_covered_by_snapshot() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let mut relay = DurableRelay::open(root.path(), "inspect-test", "test").unwrap();
        submit_relay(&mut relay, "covered-command", prompt("hello"));
        relay.persist_snapshot().unwrap();
        let latest = relay.latest_ordinal();
        assert!(latest >= 2);
        super::super::test_support::export_legacy_root(relay);
        let covered = root.path().join(RELAY_JOURNAL_DIR).join(format!(
            "segment-{:020}-{:020}.jsonl.gz",
            1,
            latest - 1
        ));
        // Invalid gzip payload proves receipt-check never opens covered sealed segments.
        fs::write(&covered, b"not-gzip").unwrap();
        let ids = vec!["covered-command".to_owned()];
        let result = inspect_root(root.path(), "receipt-check", &ids).unwrap();
        assert_eq!(result["handled_commands"]["covered-command"], true);
    }

    #[test]
    fn inspect_export_events_rejects_tampered_sqlite_payload() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let mut relay = DurableRelay::open(root.path(), "inspect-test", "test").unwrap();
        let ordinal = relay
            .record_observation(mj_core::relay::RelayObservation::Warning {
                message: "original".into(),
            })
            .unwrap();
        drop(relay);

        let conn = rusqlite::Connection::open(root.path().join("relay.db")).unwrap();
        let payload: Vec<u8> = conn
            .query_row(
                "SELECT payload FROM outbox_events WHERE ordinal = ?1",
                [ordinal],
                |row| row.get(0),
            )
            .unwrap();
        let mut event: Value = serde_json::from_slice(&payload).unwrap();
        assert_eq!(event["observation"]["data"]["message"], json!("original"));
        event["observation"]["data"]["message"] = json!("tampered");
        let tampered = serde_json::to_vec(&event).unwrap();
        conn.execute(
            "UPDATE outbox_events SET payload = ?1 WHERE ordinal = ?2",
            rusqlite::params![tampered, ordinal],
        )
        .unwrap();
        drop(conn);

        let err = inspect_root(root.path(), "export-events", &[]).unwrap_err();
        assert!(
            matches!(err, InspectError::Other(ref e) if format!("{e:#}").contains("digest is invalid")),
            "expected digest validation error, got {err:?}"
        );
    }
}
