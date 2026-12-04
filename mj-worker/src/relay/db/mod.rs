//! SQLite persistence-image building blocks for the relay writer.

mod diff;
mod migrate;
mod schema;
#[cfg(test)]
mod tests;

pub(in crate::relay) mod legacy_journal;

use anyhow::Result;
use mj_core::relay::RelaySnapshot;

/// Restore just the failed operation, preserving earlier operations in a batch.
#[cfg(test)]
pub(crate) fn apply_op_with_rollback<T>(
    working: &mut RelaySnapshot,
    op: impl FnOnce(&mut RelaySnapshot) -> Result<T>,
) -> Result<T> {
    let before = working.clone();
    match op(working) {
        Ok(value) => Ok(value),
        Err(error) => {
            *working = before;
            Err(error)
        }
    }
}

use mj_core::relay::RelayEvent;
use rusqlite::{Connection, TransactionBehavior, params};
use std::path::PathBuf;
use std::sync::Arc;

pub(crate) struct RelayDb {
    root: PathBuf,
    conn: Connection,
    committed: Arc<RelaySnapshot>,
    #[cfg(test)]
    fault: Option<RelayCommitFault>,
}

#[derive(Debug)]
pub(crate) enum RelayCommitError {
    WriteRolledBack(anyhow::Error),
    FsyncFatal(anyhow::Error),
}

impl std::fmt::Display for RelayCommitError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::WriteRolledBack(error) => write!(formatter, "relay write rolled back: {error:#}"),
            Self::FsyncFatal(error) => write!(formatter, "relay sync failed: {error:#}"),
        }
    }
}
impl std::error::Error for RelayCommitError {}

#[cfg(test)]
#[derive(Clone, Copy)]
pub(crate) enum RelayCommitFault {
    Write,
    Sync,
}

fn commit_error(error: anyhow::Error) -> RelayCommitError {
    let is_sync = error.chain().filter_map(|e| e.downcast_ref::<rusqlite::Error>()).any(|e| {
        matches!(e, rusqlite::Error::SqliteFailure(code, _) if matches!(code.extended_code, rusqlite::ffi::SQLITE_IOERR_FSYNC | rusqlite::ffi::SQLITE_IOERR_DIR_FSYNC))
    });
    if is_sync {
        RelayCommitError::FsyncFatal(error)
    } else {
        RelayCommitError::WriteRolledBack(error)
    }
}

impl RelayDb {
    #[cfg(test)]
    pub(crate) fn set_fault(&mut self, fault: RelayCommitFault) {
        self.fault = Some(fault);
    }

    pub(crate) fn committed_snapshot(&self) -> Arc<RelaySnapshot> {
        Arc::clone(&self.committed)
    }

    pub(crate) fn commit_batch(
        &mut self,
        working: &RelaySnapshot,
        events: &[RelayEvent],
        prune_acknowledged_through: Option<u64>,
    ) -> std::result::Result<u64, RelayCommitError> {
        self.commit_batch_inner(working, events, prune_acknowledged_through)?;
        self.committed = Arc::new(working.clone());
        Ok(working.latest_ordinal)
    }

    pub(crate) fn commit_frontier_event(
        &mut self,
        working: &RelaySnapshot,
        event: &RelayEvent,
        prune_acknowledged_through: Option<u64>,
    ) -> std::result::Result<u64, RelayCommitError> {
        match self.commit_batch_inner(
            working,
            std::slice::from_ref(event),
            prune_acknowledged_through,
        )? {
            diff::SnapshotDiff::FrontierOnly { deleted_commands } => {
                let committed = Arc::make_mut(&mut self.committed);
                committed.latest_ordinal = working.latest_ordinal;
                committed.latest_digest.clone_from(&working.latest_digest);
                committed.acknowledged_through = working.acknowledged_through;
                committed
                    .acknowledged_digest
                    .clone_from(&working.acknowledged_digest);
                for command_id in &deleted_commands {
                    committed.handled_commands.remove(command_id);
                    committed.dispatches.remove(command_id);
                }
                debug_assert_eq!(*committed, *working);
            }
            diff::SnapshotDiff::Full => {
                self.committed = Arc::new(working.clone());
            }
        }
        Ok(working.latest_ordinal)
    }

    fn commit_batch_inner(
        &mut self,
        working: &RelaySnapshot,
        events: &[RelayEvent],
        prune_acknowledged_through: Option<u64>,
    ) -> std::result::Result<diff::SnapshotDiff, RelayCommitError> {
        if !self.root.is_dir() {
            return Err(RelayCommitError::WriteRolledBack(anyhow::anyhow!(
                "worker root {} is missing",
                self.root.display()
            )));
        }
        #[cfg(test)]
        let fault = self.fault.take();
        let tx = self
            .conn
            .transaction_with_behavior(TransactionBehavior::Immediate)
            .map_err(|e| commit_error(e.into()))?;
        let snapshot_diff = diff::persist_snapshot_diff(&tx, Some(&self.committed), working)
            .map_err(commit_error)?;
        for event in events {
            let payload = serde_json::to_vec(event).map_err(|e| commit_error(e.into()))?;
            tx.execute("INSERT INTO outbox_events(ordinal,format,previous_digest,digest,recorded_at_ms,command_id,payload) VALUES(?1,?2,?3,?4,?5,?6,?7)",params![event.ordinal,event.format,event.previous_digest,event.digest,event.recorded_at_ms,event.command_id,payload]).map_err(|e|commit_error(e.into()))?;
        }
        if let Some(through) = prune_acknowledged_through {
            tx.execute("DELETE FROM outbox_events WHERE ordinal <= ?1", [through])
                .map_err(|e| commit_error(e.into()))?;
        }
        #[cfg(test)]
        match fault {
            Some(RelayCommitFault::Write) => {
                return Err(RelayCommitError::WriteRolledBack(anyhow::anyhow!(
                    "injected write failure"
                )));
            }
            Some(RelayCommitFault::Sync) => {
                return Err(RelayCommitError::FsyncFatal(anyhow::anyhow!(
                    "injected sync failure"
                )));
            }
            None => {}
        }
        if !self.root.is_dir() {
            return Err(RelayCommitError::WriteRolledBack(anyhow::anyhow!(
                "worker root {} is missing",
                self.root.display()
            )));
        }
        tx.commit().map_err(|e| commit_error(e.into()))?;
        #[cfg(test)]
        assert_eq!(
            diff::load_snapshot(&self.conn).expect("reload committed snapshot"),
            *working
        );
        Ok(snapshot_diff)
    }
}

pub(crate) struct RelayOutboxPage {
    pub(crate) events: Vec<RelayEvent>,
    pub(crate) through_ordinal: u64,
    pub(crate) through_digest: String,
}

pub(crate) struct RawRelayOutboxPage {
    pub(crate) payloads: Vec<(u64, String, Vec<u8>)>,
    pub(crate) through_ordinal: u64,
    pub(crate) through_digest: String,
}

#[derive(Debug)]
pub(crate) struct UnreadableRelayOutbox {
    pub(crate) recover_after: u64,
    pub(crate) detail: String,
}

impl std::fmt::Display for UnreadableRelayOutbox {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.detail)
    }
}
impl std::error::Error for UnreadableRelayOutbox {}

impl RawRelayOutboxPage {
    pub(crate) fn decode(self, after_ordinal: u64, after_digest: &str) -> Result<RelayOutboxPage> {
        let mut ordinal = after_ordinal;
        let mut digest = after_digest.to_owned();
        let mut events = Vec::with_capacity(self.payloads.len());
        for (row_ordinal, row_digest, payload) in self.payloads {
            let decoded = || -> Result<RelayEvent> {
                let event: RelayEvent = serde_json::from_slice(&payload)?;
                mj_core::relay::validate_relay_event_self(&event)?;
                anyhow::ensure!(
                    event.ordinal == row_ordinal && event.digest == row_digest,
                    "outbox row metadata mismatch"
                );
                mj_core::relay::validate_relay_event(ordinal, &digest, &event)?;
                Ok(event)
            };
            let event = decoded().map_err(|e| UnreadableRelayOutbox {
                recover_after: row_ordinal,
                detail: format!("unreadable outbox event: {e:#}"),
            })?;
            ordinal = event.ordinal;
            digest.clone_from(&event.digest);
            events.push(event);
        }
        Ok(RelayOutboxPage {
            events,
            through_ordinal: self.through_ordinal,
            through_digest: self.through_digest,
        })
    }
}

/// Inspect an idle worker without creating SQLite sidecars in its root.
pub(crate) fn inspect_read_only(
    root: &std::path::Path,
    include_events: bool,
) -> std::result::Result<Option<(RelaySnapshot, Vec<RelayEvent>)>, super::inspect::InspectError> {
    use super::inspect::InspectError;
    use anyhow::Context;
    use rusqlite::{OpenFlags, OptionalExtension};
    let path = root.join(super::RELAY_DB_FILE);
    if !path.try_exists().map_err(anyhow::Error::from)? {
        return Ok(None);
    }
    let source_digest = migrate::inspection_source_digest(root)?;
    let wal = root.join(format!("{}-wal", super::RELAY_DB_FILE));
    let has_wal = match std::fs::metadata(&wal) {
        Ok(metadata) => metadata.len() > 0,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => false,
        Err(error) => return Err(anyhow::Error::new(error).into()),
    };
    let temp = if has_wal {
        Some(tempfile::tempdir().context("create inspection directory")?)
    } else {
        None
    };
    let conn = if let Some(temp) = &temp {
        let copy = temp.path().join(super::RELAY_DB_FILE);
        std::fs::copy(&path, &copy).context("copy relay database for inspection")?;
        std::fs::copy(
            &wal,
            temp.path().join(format!("{}-wal", super::RELAY_DB_FILE)),
        )
        .context("copy relay WAL for inspection")?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&copy, std::fs::Permissions::from_mode(0o600))
                .context("make inspection copy writable")?;
        }
        let conn = Connection::open(&copy).map_err(anyhow::Error::from)?;
        conn.execute_batch(
            "PRAGMA locking_mode = EXCLUSIVE; PRAGMA query_only = ON; PRAGMA busy_timeout = 0;",
        )
        .map_err(anyhow::Error::from)?;
        conn
    } else {
        let absolute = path.canonicalize().context("resolve relay database path")?;
        let mut uri = reqwest::Url::from_file_path(&absolute)
            .map_err(|_| anyhow::anyhow!("invalid database path {}", absolute.display()))?;
        uri.set_query(Some("immutable=1"));
        let conn = Connection::open_with_flags(
            uri.as_str(),
            OpenFlags::SQLITE_OPEN_READ_ONLY
                | OpenFlags::SQLITE_OPEN_URI
                | OpenFlags::SQLITE_OPEN_NO_MUTEX,
        )
        .map_err(anyhow::Error::from)?;
        conn.execute_batch("PRAGMA query_only = ON; PRAGMA busy_timeout = 0;")
            .map_err(anyhow::Error::from)?;
        conn
    };
    let version: u32 = match conn.query_row("PRAGMA user_version", [], |r| r.get(0)) {
        Ok(version) => version,
        Err(error)
            if source_digest.is_some()
                && matches!(
                    error.sqlite_error_code(),
                    Some(rusqlite::ErrorCode::NotADatabase | rusqlite::ErrorCode::DatabaseCorrupt)
                ) =>
        {
            return Ok(None);
        }
        Err(error) => return Err(anyhow::Error::from(error).into()),
    };
    if version > 1 {
        return Err(InspectError::Unsupported(version));
    }
    let meta = match conn
        .query_row("SELECT schema_version FROM meta WHERE id=1", [], |r| {
            r.get::<_, u32>(0)
        })
        .optional()
    {
        Ok(meta) => meta,
        Err(error)
            if source_digest.is_some() && error.to_string().contains("no such table: meta") =>
        {
            return Ok(None);
        }
        Err(error) => return Err(anyhow::Error::from(error).into()),
    };
    let Some(version) = meta else {
        if source_digest.is_some() {
            return Ok(None);
        }
        return Err(anyhow::anyhow!("relay database is incomplete").into());
    };
    if version > 1 {
        return Err(InspectError::Unsupported(version));
    }
    let (state, digest): (String, Option<String>) = conn
        .query_row(
            "SELECT migration_state, import_source_digest FROM meta WHERE id=1",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .map_err(anyhow::Error::from)?;
    if state != "complete" || source_digest.is_some() && source_digest != digest {
        if source_digest.is_some() {
            return Ok(None);
        }
        return Err(anyhow::anyhow!("relay database migration is incomplete").into());
    }
    let snapshot = diff::load_snapshot(&conn)?;
    let events = if include_events {
        read_validated_outbox_events(&conn, &snapshot)?
    } else {
        Vec::new()
    };
    Ok(Some((snapshot, events)))
}

fn read_validated_outbox_events(
    conn: &Connection,
    snapshot: &RelaySnapshot,
) -> Result<Vec<RelayEvent>> {
    use anyhow::{Context, ensure};
    let mut stmt =
        conn.prepare("SELECT ordinal, digest, payload FROM outbox_events ORDER BY ordinal")?;
    let rows = stmt.query_map([], |r| {
        Ok((
            r.get::<_, u64>(0)?,
            r.get::<_, String>(1)?,
            r.get::<_, Vec<u8>>(2)?,
        ))
    })?;
    let mut events: Vec<RelayEvent> = Vec::new();
    for row in rows {
        let (ordinal, digest, payload) = row?;
        let event: RelayEvent = serde_json::from_slice(&payload)?;
        mj_core::relay::validate_relay_event_self(&event)
            .context("validate exported outbox event")?;
        ensure!(
            event.ordinal == ordinal && event.digest == digest,
            "outbox event metadata mismatch at ordinal {ordinal}"
        );
        if event.ordinal == snapshot.latest_ordinal && event.digest != snapshot.latest_digest {
            anyhow::bail!(
                "outbox event conflicts with snapshot at ordinal {}",
                event.ordinal
            );
        }
        if let Some(prev) = events.last() {
            mj_core::relay::validate_relay_event(prev.ordinal, &prev.digest, &event)
                .context("validate exported outbox event chain")?;
        }
        events.push(event);
    }
    Ok(events)
}

impl RelayDb {
    pub(crate) fn digest_at(&self, ordinal: u64) -> Result<Option<String>> {
        use rusqlite::OptionalExtension;
        Ok(self
            .conn
            .query_row(
                "SELECT digest FROM outbox_events WHERE ordinal = ?1",
                [ordinal],
                |row| row.get(0),
            )
            .optional()?)
    }

    pub(crate) fn recent_outbox_events(&self, limit: usize) -> Result<Vec<RelayEvent>> {
        let limit = i64::try_from(limit).unwrap_or(i64::MAX);
        let mut stmt = self.conn.prepare(
            "SELECT ordinal, digest, payload FROM outbox_events ORDER BY ordinal DESC LIMIT ?1",
        )?;
        let mut rows = stmt
            .query_map([limit], |row| {
                Ok((
                    row.get::<_, u64>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, Vec<u8>>(2)?,
                ))
            })?
            .collect::<std::result::Result<Vec<_>, _>>()?;
        rows.reverse();
        let mut events: Vec<RelayEvent> = Vec::with_capacity(rows.len());
        for (ordinal, digest, payload) in rows {
            let event: RelayEvent = serde_json::from_slice(&payload)?;
            mj_core::relay::validate_relay_event_self(&event)?;
            anyhow::ensure!(
                event.ordinal == ordinal && event.digest == digest,
                "outbox row metadata mismatch"
            );
            if ordinal == self.committed.latest_ordinal {
                anyhow::ensure!(
                    digest == self.committed.latest_digest,
                    "outbox frontier digest mismatch"
                );
            }
            if let Some(prev) = events.last() {
                mj_core::relay::validate_relay_event(prev.ordinal, &prev.digest, &event)?;
            }
            events.push(event);
        }
        if limit > 0 && self.committed.latest_ordinal > self.committed.retained_through() {
            let last = events.last().ok_or_else(|| {
                anyhow::anyhow!(
                    "outbox missing committed frontier {}",
                    self.committed.latest_ordinal
                )
            })?;
            anyhow::ensure!(
                last.ordinal == self.committed.latest_ordinal
                    && last.digest == self.committed.latest_digest,
                "outbox frontier mismatch: expected {}, got {}",
                self.committed.latest_ordinal,
                last.ordinal
            );
        }
        Ok(events)
    }

    pub(crate) fn validate_cursor(
        &self,
        ordinal: u64,
        digest: &str,
        min_retained: u64,
        min_digest: &str,
        latest_ordinal: u64,
        latest_digest: &str,
    ) -> Result<()> {
        use anyhow::{Context, ensure};
        ensure!(
            ordinal >= min_retained && ordinal <= latest_ordinal,
            "outbox cursor outside retained history"
        );
        let actual = if ordinal == min_retained {
            min_digest.to_owned()
        } else if ordinal == latest_ordinal {
            latest_digest.to_owned()
        } else {
            self.conn
                .query_row(
                    "SELECT digest FROM outbox_events WHERE ordinal=?1",
                    [ordinal],
                    |row| row.get::<_, String>(0),
                )
                .context("outbox cursor is not retained")?
        };
        ensure!(actual == digest, "outbox cursor digest mismatch");
        Ok(())
    }

    #[cfg(test)]
    pub(crate) fn read_outbox_page(
        &self,
        after_ordinal: u64,
        after_digest: &str,
        byte_budget: usize,
    ) -> Result<RelayOutboxPage> {
        let snap = &self.committed;
        self.read_outbox_page_for(
            after_ordinal,
            after_digest,
            snap.retained_through(),
            snap.retained_digest(),
            byte_budget,
        )
    }

    pub(crate) fn events_after(
        &self,
        after_ordinal: u64,
        after_digest: &str,
        min_retained: u64,
        min_digest: &str,
    ) -> Result<Vec<RelayEvent>> {
        Ok(self
            .read_outbox_page_for(
                after_ordinal,
                after_digest,
                min_retained,
                min_digest,
                usize::MAX,
            )?
            .events)
    }

    pub(crate) fn read_outbox_page_for(
        &self,
        after_ordinal: u64,
        after_digest: &str,
        min_retained: u64,
        min_digest: &str,
        byte_budget: usize,
    ) -> Result<RelayOutboxPage> {
        self.read_raw_outbox_page_for(
            after_ordinal,
            after_digest,
            min_retained,
            min_digest,
            byte_budget,
        )?
        .decode(after_ordinal, after_digest)
    }

    pub(crate) fn read_raw_outbox_page_for(
        &self,
        after_ordinal: u64,
        after_digest: &str,
        min_retained: u64,
        min_digest: &str,
        byte_budget: usize,
    ) -> Result<RawRelayOutboxPage> {
        let snap = &self.committed;
        self.validate_cursor(
            after_ordinal,
            after_digest,
            min_retained,
            min_digest,
            snap.latest_ordinal,
            &snap.latest_digest,
        )?;
        let mut stmt = self.conn.prepare("SELECT ordinal, digest, payload FROM outbox_events WHERE ordinal > ?1 AND ordinal <= ?2 ORDER BY ordinal")?;
        let mut rows = stmt.query(params![after_ordinal, snap.latest_ordinal])?;
        let mut payloads = Vec::new();
        let mut bytes = 0usize;
        let mut ordinal = after_ordinal;
        let mut digest = after_digest.to_owned();
        let mut page_full = false;
        while let Some(row) = rows.next()? {
            let next: u64 = row.get(0)?;
            let next_digest: String = row.get(1)?;
            let payload: Vec<u8> = row.get(2)?;
            if !payloads.is_empty() && bytes.saturating_add(payload.len() + 1) > byte_budget {
                page_full = true;
                break;
            }
            if ordinal.checked_add(1) != Some(next) {
                return Err(UnreadableRelayOutbox {
                    recover_after: ordinal + 1,
                    detail: format!("outbox history missing after {ordinal}"),
                }
                .into());
            }
            bytes = bytes.saturating_add(payload.len() + 1);
            ordinal = next;
            digest = next_digest.clone();
            payloads.push((next, next_digest, payload));
        }
        if ordinal != snap.latest_ordinal && !page_full {
            return Err(UnreadableRelayOutbox {
                recover_after: ordinal + 1,
                detail: format!("outbox history missing after {ordinal}"),
            }
            .into());
        }
        if ordinal == snap.latest_ordinal && digest != snap.latest_digest {
            return Err(UnreadableRelayOutbox {
                recover_after: ordinal,
                detail: "outbox frontier digest mismatch".into(),
            }
            .into());
        }
        Ok(RawRelayOutboxPage {
            payloads,
            through_ordinal: ordinal,
            through_digest: digest,
        })
    }
    pub(crate) fn recovery_cursor_after(&self, corrupt_ordinal: u64) -> Result<(u64, String)> {
        let mut stmt = self.conn.prepare("SELECT ordinal, digest, payload FROM outbox_events WHERE ordinal > ?1 AND ordinal <= ?2 ORDER BY ordinal")?;
        let mut rows = stmt.query(params![corrupt_ordinal, self.committed.latest_ordinal])?;
        while let Some(row) = rows.next()? {
            let ordinal: u64 = row.get(0)?;
            let digest: String = row.get(1)?;
            let payload: Vec<u8> = row.get(2)?;
            if let Ok(event) = serde_json::from_slice::<RelayEvent>(&payload)
                && event.ordinal == ordinal
                && event.digest == digest
                && mj_core::relay::validate_relay_event_self(&event).is_ok()
            {
                return Ok((ordinal, digest));
            }
        }
        Ok((
            self.committed.latest_ordinal,
            self.committed.latest_digest.clone(),
        ))
    }
}
