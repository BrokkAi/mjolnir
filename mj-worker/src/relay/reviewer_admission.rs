//! Reviewer work participates in the primary relay's atomic replacement gate.

use std::sync::Arc;

use anyhow::{Context, Result};

use super::{RelayCell, RelayExecutionState};

/// The primary relay owns admission. Holding this lease, rather than sampling
/// a role's status later, excludes worker replacement throughout preparation,
/// execution, and cleanup. No lease survives its worker process.
pub(crate) struct ReviewerAdmission {
    relay: Arc<RelayCell>,
    id: u64,
}

impl ReviewerAdmission {
    pub(crate) async fn acquire(relay: Arc<RelayCell>, label: String) -> Result<Self> {
        let id = relay.write(move |owner| -> Result<u64> {
            anyhow::ensure!(
                !owner.checkpoint_only
                    && owner.snapshot.execution != RelayExecutionState::Closed
                    && owner.snapshot.checkpoint_barrier.is_none()
                    && !owner.pending_checkpoint_barrier(),
                "worker is reserved for checkpoint or replacement; reviewer work was not admitted"
            );
            let id = owner
                .next_reviewer_admission
                .checked_add(1)
                .context("reviewer admission IDs exhausted")?;
            owner.next_reviewer_admission = id;
            owner.reviewer_admissions.insert(id, label);
            Ok(id)
        }).await?;
        Ok(Self { relay, id })
    }
}

impl Drop for ReviewerAdmission {
    fn drop(&mut self) {
        let id = self.id;
        self.relay.write_detached(move |owner| {
            owner.reviewer_admissions.remove(&id);
        });
    }
}
