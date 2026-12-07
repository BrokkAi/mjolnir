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
        // Construct the guard on the writer thread so cancellation before the
        // caller receives the reply drops `Self` and releases the admission.
        let guard_relay = Arc::clone(&relay);
        relay
            .write(move |owner| -> Result<Self> {
                anyhow::ensure!(
                    !owner.is_quiesced()
                        && !owner.checkpoint_only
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
                Ok(Self {
                    relay: guard_relay,
                    id,
                })
            })
            .await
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::relay::DurableRelay;

    #[tokio::test]
    async fn cancelled_acquire_releases_inserted_admission() {
        let temp = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), "reviewer-cancel", "1.0.0").unwrap(),
        ));
        let (entered_tx, entered_rx) = tokio::sync::oneshot::channel();
        let (release_tx, release_rx) = tokio::sync::oneshot::channel();
        let blocker_relay = Arc::clone(&relay);
        let blocker = mj_core::runtime::spawn_blocking(move || {
            blocker_relay.write_blocking(move |_| {
                let _ = entered_tx.send(());
                let _ = release_rx.blocking_recv();
            });
        });
        entered_rx.await.unwrap();

        // Poll once while RelayWriter is blocked so the write op is definitely
        // enqueued, then drop the future before RelayWriter sends its reply.
        assert!(
            tokio::time::timeout(
                std::time::Duration::ZERO,
                ReviewerAdmission::acquire(Arc::clone(&relay), "cancelled-review".into()),
            )
            .await
            .is_err()
        );

        let _ = release_tx.send(());
        blocker.await.unwrap();

        // First write ensures the cancelled acquire op has finished and dropped
        // its guard (enqueueing write_detached); the subsequent read runs after
        // that detached removal.
        relay.write(|_| ()).await;
        assert!(
            relay
                .read(|owner| owner.reviewer_admissions.is_empty())
                .await
        );
    }
}
