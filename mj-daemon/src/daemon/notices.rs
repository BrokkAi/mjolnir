//! Delivery of durable failure notices to whichever worker is available.

use std::sync::Arc;
use std::time::Duration;

use anyhow::Result;
use mj_core::relay::RelayCommand;

use super::RuntimeState;
use super::serve::blocking;

/// How long one delivery opportunity waits for a worker replacement. A notice
/// that misses this window stays in the store; the next lifecycle completion
/// for its session starts another opportunity.
const DELIVERY_ATTEMPTS: usize = 8;
const INITIAL_BACKOFF: Duration = Duration::from_millis(200);
const MAX_BACKOFF: Duration = Duration::from_secs(2);

/// Start a best-effort delivery round for one session. Safe to call any number
/// of times: command IDs are stable, the relay deduplicates them, and deleting
/// an already-delivered row succeeds.
pub(crate) fn spawn_pending_notice_delivery(state: Arc<RuntimeState>, session_id: String) {
    mj_core::runtime::spawn(async move {
        deliver_pending_notices_with(state, session_id, DELIVERY_ATTEMPTS).await;
    });
}

/// Record every notice this session still owes the conversation. The session
/// manager is absent while the session is stopped, suspended, or between
/// workers; the attempt then leaves the rows untouched for a later round.
pub(super) async fn deliver_pending_notices_with(
    state: Arc<RuntimeState>,
    session_id: String,
    attempts: usize,
) {
    let mut backoff = INITIAL_BACKOFF;
    for attempt in 0..attempts.max(1) {
        let notices = match blocking({
            let session_id = session_id.clone();
            move || mj_controller::database::load_session_notices(&session_id)
        })
        .await
        {
            Ok(notices) => notices,
            Err(error) => {
                tracing::warn!(%session_id, %error, "could not load pending session notices");
                return;
            }
        };

        if notices.is_empty() {
            return;
        }
        // Wait for the session actor instead of giving up after a fixed
        // window: a running session can attach its worker on demand long
        // after the daemon's bootstrap flush. A suspended session has no
        // desired actor, so this returns an error and the row waits for the
        // Resume completion to start another round.

        let Ok(session) = state
            .session_manager
            .wait_for_session_ready(&session_id)
            .await
        else {
            if attempt + 1 < attempts {
                tokio::time::sleep(backoff).await;
                backoff = (backoff * 2).min(MAX_BACKOFF);
            }
            continue;
        };
        let mut remaining = 0;
        for notice in notices {
            let command_id = notice.command_id.clone();
            match session
                .submit(
                    command_id.clone(),
                    RelayCommand::RecordNotice { text: notice.text },
                )
                .await
            {
                Ok(_) => {
                    if let Err(error) = blocking(move || {
                        mj_controller::database::delete_session_notice(&command_id)
                    })
                    .await
                    {
                        tracing::warn!(%session_id, %error, "notice was recorded but its store row remains");
                    }
                }
                Err(error) => {
                    tracing::debug!(%session_id, %error, "session notice is waiting for its worker");
                    remaining += 1;
                }
            }
        }
        if remaining == 0 {
            return;
        }
        if attempt + 1 < DELIVERY_ATTEMPTS {
            tokio::time::sleep(backoff).await;
            backoff = (backoff * 2).min(MAX_BACKOFF);
        }
    }
    tracing::debug!(%session_id, "session notices remain for the next lifecycle operation");
}

/// Resume delivery for notices left by an earlier daemon. Workers reattach
/// asynchronously after startup; each session's bounded rounds cover that
/// window and leave the rest to the next lifecycle completion.
pub(crate) async fn restore_pending_session_notices(state: Arc<RuntimeState>) -> Result<()> {
    let notices = blocking(mj_controller::database::load_all_session_notices).await?;
    let mut sessions = std::collections::BTreeSet::new();
    for notice in notices {
        sessions.insert(notice.session_id);
    }
    for session_id in sessions {
        spawn_pending_notice_delivery(Arc::clone(&state), session_id);
    }
    Ok(())
}
