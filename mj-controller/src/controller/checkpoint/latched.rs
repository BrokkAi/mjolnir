use super::*;

/// What a person is told when queued mailbox wakes are left out of a saved or
/// recovered queue: their messages are in the transcript, and the agent will
/// not receive them. `missed` is a past participle ("saved"), and `reason` a
/// whole clause.
pub(in crate::controller) fn lost_wakes_notice(count: usize, missed: &str, reason: &str) -> String {
    let (turns, their) = if count == 1 {
        ("turn", "Its")
    } else {
        ("turns", "Their")
    };
    format!(
        "{count} queued message {turns} could not be {missed}: {reason}. {their} messages stay in the transcript, but the agent will not receive them."
    )
}

/// A rejected close leaves the original worker untouched. Restart errors are
/// separate: they may have already stopped it and must retain recovery intent.
pub(in crate::controller) enum BarrierRecoveryOutcome {
    Restarted,
    CloseRejected(anyhow::Error),
}

impl Controller {
    #[allow(clippy::too_many_arguments)]
    pub(in crate::controller) async fn recover_checkpoint_barrier(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        relay: &mut ControllerRelayLease,
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
        before_escalating: Option<super::super::lifecycle::BeforeClose>,
        error: anyhow::Error,
    ) -> Result<BarrierRecoveryOutcome> {
        if !checkpoint_barrier_needs_worker_restart(&error) {
            return Err(error);
        }
        // Commit the explicit stop before replacing a live harness with a
        // checkpoint-only worker. An aborted close must never need rollback.
        if let Some(before_escalating) = before_escalating
            && let Err(error) = before_escalating.await
        {
            return Ok(BarrierRecoveryOutcome::CloseRejected(error));
        }
        tracing::warn!(
            session_id,
            "checkpoint requires a worker restart; restarting and retrying: {error:#}"
        );
        executor.notify_notice(
            "Stopping the unresponsive worker and saving the session without starting its harness",
        );
        let connection = self
            .restart_worker_for_checkpoint_only(
                session_id,
                executor,
                backend,
                worker_root,
                reconnect,
            )
            .await?;
        relay.replace_connection(connection);
        Ok(BarrierRecoveryOutcome::Restarted)
    }
}
