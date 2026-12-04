//! Read stopped worker roots without upgrading or repairing their contents.
use std::collections::BTreeMap;
use std::fs::{self, OpenOptions, TryLockError};
use std::ops::ControlFlow;
use std::path::Path;

use super::{
    JournalReadMode, RELAY_JOURNAL_DIR, RELAY_ROOT_DURABLE_ARTIFACTS, RELAY_STATE_FILE,
    RELAY_STATE_VERSION, RelaySnapshot, apply_relay_event, validate_relay_event,
    validate_relay_event_self, visit_relay_journal_file,
};
use anyhow::{Context, Result, bail};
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
    let state = fs::read(root.join(RELAY_STATE_FILE)).context("read relay snapshot")?;
    let header: Value = serde_json::from_slice(&state).context("parse relay snapshot header")?;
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
                let is_active = path.file_name().is_some_and(|n| n == "active.jsonl");
                let is_sealed = path.extension().is_some_and(|e| e == "gz");
                if is_sealed
                    && tail_only
                    && super::journal::sealed_relay_journal_metadata(&path)?.file_last_ordinal
                        < snapshot.latest_ordinal
                {
                    continue;
                }
                if is_active || is_sealed {
                    visit_relay_journal_file(&path, JournalReadMode::Strict, |event, _| {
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

    #[test]
    fn inspect_replays_receipt_from_unpersisted_tail_without_writing() {
        let root = tempfile::tempdir().unwrap();
        fs::File::create(root.path().join("worker.lock")).unwrap();
        let mut relay = DurableRelay::open(root.path(), "inspect-test", "test").unwrap();
        let path = root.path().join(RELAY_STATE_FILE);
        let old = fs::read(&path).unwrap();
        submit_relay(&mut relay, "tail-command", prompt("hello"));
        drop(relay);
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
        drop(relay);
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
}
