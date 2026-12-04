//! SQLite persistence-image building blocks for the relay writer.

mod diff;
mod migrate;
mod schema;
#[cfg(test)]
mod tests;

use anyhow::Result;
use mj_core::relay::RelaySnapshot;

/// Restore just the failed operation, preserving earlier operations in a batch.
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
enum RelayCommitFault {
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
    pub(crate) fn committed_snapshot(&self) -> Arc<RelaySnapshot> {
        Arc::clone(&self.committed)
    }

    pub(crate) fn commit_batch(
        &mut self,
        working: &RelaySnapshot,
        events: &[RelayEvent],
        prune_acknowledged_through: Option<u64>,
    ) -> std::result::Result<u64, RelayCommitError> {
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
        diff::persist_snapshot_diff(&tx, Some(&self.committed), working).map_err(commit_error)?;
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
        self.committed = Arc::new(working.clone());
        Ok(working.latest_ordinal)
    }
}

pub(crate) struct RelayOutboxPage {
    pub(crate) events: Vec<RelayEvent>,
    pub(crate) through_ordinal: u64,
    pub(crate) through_digest: String,
}

impl RelayDb {
    pub(crate) fn read_outbox_page(
        &self,
        after_ordinal: u64,
        after_digest: &str,
        byte_budget: usize,
    ) -> Result<RelayOutboxPage> {
        use anyhow::{Context, ensure};
        let snap = &self.committed;
        ensure!(
            after_ordinal >= snap.recovery_floor_ordinal && after_ordinal <= snap.latest_ordinal,
            "outbox cursor outside retained history"
        );
        let actual = if after_ordinal == snap.recovery_floor_ordinal {
            snap.recovery_floor_digest.clone()
        } else if after_ordinal == snap.acknowledged_through {
            snap.acknowledged_digest.clone()
        } else if after_ordinal == snap.latest_ordinal {
            snap.latest_digest.clone()
        } else {
            self.conn
                .query_row(
                    "SELECT digest FROM outbox_events WHERE ordinal=?1",
                    [after_ordinal],
                    |r| r.get::<_, String>(0),
                )
                .context("outbox cursor is not retained")?
        };
        ensure!(actual == after_digest, "outbox cursor digest mismatch");
        let mut stmt=self.conn.prepare("SELECT payload FROM outbox_events WHERE ordinal > ?1 AND ordinal <= ?2 ORDER BY ordinal")?;
        let mut rows = stmt.query(params![after_ordinal, snap.latest_ordinal])?;
        let mut events = Vec::new();
        let mut bytes = 0usize;
        let mut ordinal = after_ordinal;
        let mut digest = after_digest.to_owned();
        let mut page_full = false;
        while let Some(row) = rows.next()? {
            let payload: Vec<u8> = row.get(0)?;
            let event: RelayEvent = serde_json::from_slice(&payload)?;
            if !events.is_empty() && bytes.saturating_add(payload.len() + 1) > byte_budget {
                page_full = true;
                break;
            }
            mj_core::relay::validate_relay_event(ordinal, &digest, &event)
                .context("validate outbox event")?;
            bytes = bytes.saturating_add(payload.len() + 1);
            ordinal = event.ordinal;
            digest.clone_from(&event.digest);
            events.push(event);
        }
        ensure!(
            ordinal == snap.latest_ordinal || page_full,
            "outbox history missing after {ordinal}"
        );
        ensure!(
            ordinal != snap.latest_ordinal || digest == snap.latest_digest,
            "outbox frontier digest mismatch"
        );
        Ok(RelayOutboxPage {
            events,
            through_ordinal: ordinal,
            through_digest: digest,
        })
    }
}
