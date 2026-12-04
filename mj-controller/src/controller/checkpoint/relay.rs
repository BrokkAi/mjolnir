use super::*;

impl Controller {
    /// `source_relay` is the connection a Move holds on its source. When it
    /// holds none yet, this leases one and keeps it for the caller.
    pub(in crate::controller) async fn prepare_move_source_checkpoint(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        operation: &mut mj_core::state::MoveOperation,
        source_relay: &mut crate::controller::move_session::MoveSourceRelay,
    ) -> Result<()> {
        let retained = source_relay.owner();
        crate::worker_lifecycle::run_with_owner(
            admission,
            session_id,
            "prepare move source checkpoint",
            executor,
            retained,
            async {
                let snapshot = if source_relay.is_held() {
                    source_relay.sync(session_id).await?
                } else {
                    *source_relay = crate::controller::move_session::MoveSourceRelay::lease(
                        admission, manager, session_id,
                    )
                    .await?;
                    source_relay.snapshot()
                };
                if snapshot
                    .as_ref()
                    .is_some_and(|snapshot| snapshot.operational.checkpoint_only)
                {
                    operation.source_checkpoint_only = true;
                    crate::database::save_move_operation(operation)?;
                    return Ok(());
                }
                if snapshot.as_ref().is_some_and(|snapshot| {
                    matches!(
                        snapshot.operational.execution,
                        RelayExecutionState::Closing | RelayExecutionState::Closed
                    )
                }) {
                    return Ok(());
                }
                if !operation.source_checkpoint_only
                    && snapshot
                        .as_ref()
                        .is_some_and(|snapshot| snapshot.operational.native_session_is_ready())
                {
                    return Ok(());
                }
                ensure!(
                    !executor.cancellation_requested() && !operation.cancellation_requested,
                    "Move cancelled before source recovery"
                );
                operation.source_checkpoint_only = true;
                crate::database::save_move_operation(operation)?;
                executor.notify_notice("Recovering source data without starting its old harness");
                let (backend, worker_root) = self.worker_placement(session_id)?;
                let reconnect = targets::reconnect_plan(&backend, session_id)?
                    .commands
                    .into_iter()
                    .next()
                    .context("reconnect plan is empty")?;
                let launch = self.current_worker_launch_config(session_id, &backend)?;
                let connection = self
                    .restart_worker_with_installed_binary(
                        session_id,
                        executor,
                        InstalledWorkerRestart {
                            backend: &backend,
                            worker_root: &worker_root,
                            reconnect: &reconnect,
                            launch: Some(&launch),
                            prepared: false,
                            discard_queued_prompts: None,
                            staged_aws_profile: None,
                            swap_admission: None,
                            messages: &RESTART_FOR_CHECKPOINT,
                        },
                    )
                    .await?;
                if source_relay.is_held() {
                    source_relay.replace_connection(connection);
                } else {
                    adopt_restarted_checkpoint_relay(
                        admission,
                        session_id,
                        Some(manager),
                        connection,
                    )
                    .await?
                    .release();
                }
                Ok(())
            },
        )
        .await
    }

    /// Start the worker again without its harness, so a checkpoint can be
    /// taken from the relay journal and the files on the target when the
    /// harness does not come back (R4-3). The same mode a Move uses to
    /// recover a source whose harness cannot start.
    pub(in crate::controller) async fn restart_worker_for_checkpoint_only(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
    ) -> Result<StandaloneSession> {
        self.restart_worker_for_checkpoint_only_with_launch(
            session_id,
            executor,
            backend,
            worker_root,
            reconnect,
            None,
        )
        .await
    }

    pub(in crate::controller) async fn restart_worker_for_checkpoint_only_with_launch(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
        base_launch: Option<mj_core::worker_launch::WorkerLaunchConfig>,
    ) -> Result<StandaloneSession> {
        let mut launch = match base_launch {
            Some(launch) => launch,
            None => self.current_worker_launch_config(session_id, backend)?,
        };
        launch.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
        self.restart_worker_with_installed_binary(
            session_id,
            executor,
            InstalledWorkerRestart {
                backend,
                worker_root,
                reconnect,
                launch: Some(&launch),
                prepared: false,
                discard_queued_prompts: None,
                staged_aws_profile: None,
                swap_admission: None,
                messages: &RESTART_FOR_CHECKPOINT,
            },
        )
        .await
    }
}
