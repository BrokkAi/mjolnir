//! The daemon's side of parking sub-agents (#1161): each park and unpark is a
//! lifecycle operation of the child, so the per-session lifecycle map
//! serializes it with the child's close, suspend, destroy and every other
//! park or unpark. The work itself is in `mj_controller::controller::subagent_park`.

use super::*;
use mj_core::state::child_park_machine::{
    self, ChildLife, StartupRejection, StartupRejectionInput, StartupSettlement,
};

/// How long a whole park may run: an idle reservation, one stop, one write.
const PARK_TIMEOUT: Duration = Duration::from_secs(120);

/// Preparation may download a harness; it holds no daemon handoff admission.
const UNPARK_TIMEOUT: Duration = Duration::from_secs(600);

pub(super) use mj_core::state::child_park_machine::startup_worker_is_terminal;

async fn startup_worker_stopped(session_id: &str) -> Result<bool> {
    let id = session_id.to_owned();
    let record =
        blocking(move || mj_controller::database::read_durable_session_record(&id)).await?;
    Ok(
        child_park_machine::startup_rejection(&StartupRejectionInput {
            record: record.map(|record| (record.state, record.target.is_some())),
        }) == StartupRejection::AlreadyStopped,
    )
}

impl RuntimeState {
    pub(crate) fn install_report_backend(
        &self,
        backend: &Arc<crate::server_runtime::api::ApiBackend>,
    ) {
        *self
            .report_backend
            .lock()
            .unwrap_or_else(PoisonError::into_inner) = Some(Arc::downgrade(backend));
    }

    pub(crate) fn quota_report_backend(
        &self,
    ) -> Option<Arc<crate::server_runtime::api::ApiBackend>> {
        self.report_backend
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .as_ref()
            .and_then(std::sync::Weak::upgrade)
    }

    pub(crate) async fn reconcile_parent_reports(&self, parent_id: &str) -> Result<()> {
        if let Some(backend) = self.quota_report_backend() {
            backend.reconcile_parent_reports(parent_id).await?;
        }
        Ok(())
    }

    /// What a session's live worker says about the processes its last
    /// finished turn left running. A session that may be running but has no
    /// connected worker view is `Unknown`, not empty.
    pub(crate) async fn work_liveness(&self, session_id: &str) -> mj_core::subagent::Liveness {
        if self
            .session_record(session_id)
            .is_none_or(|record| !crate::server_runtime::api::record_may_be_running(record.state))
        {
            return mj_core::subagent::Liveness::Known(None);
        }
        let handle = self
            .session_manager
            .client()
            .session(session_id.to_owned())
            .await
            .ok();
        crate::server_runtime::api::liveness_of(
            handle.as_ref().map(|handle| handle.view()).as_ref(),
        )
    }

    /// Ask an idle child's worker to stop the background tasks its harness
    /// tracks, the capability behind `mj stop-task`. Nothing is stopped while a
    /// turn runs or a prompt is queued. One failed stop never skips the rest,
    /// and a task that already ended is not a failure. The whole step is bound
    /// by [`PARK_TIMEOUT`], the park's own bound; a step that runs out leaves
    /// the idle reservation to refuse the park, which is retried.
    async fn stop_idle_background_tasks(&self, session_id: &str) {
        let Ok(handle) = self
            .session_manager
            .client()
            .session(session_id.to_owned())
            .await
        else {
            return;
        };
        let tasks = |handle: &mj_client::session::SessionHandle| {
            let view = handle.view();
            let snapshot = view.snapshot.as_ref().filter(|_| view.connected)?;
            let idle = matches!(
                snapshot.materialized.execution,
                mj_core::state::MaterializedExecutionState::Idle
            ) && snapshot.materialized.active_turn.is_none()
                && snapshot.materialized.queued_prompts.is_empty();
            idle.then(|| {
                snapshot
                    .operational
                    .background_commands
                    .iter()
                    .filter(|command| command.can_stop)
                    .map(|command| command.id.clone())
                    .collect::<Vec<_>>()
            })
        };
        let Some(wanted) = tasks(&handle) else {
            return;
        };
        let stopping = async {
            let mut stopped = 0;
            for task in &wanted {
                match handle.stop_background_task(task.clone()).await {
                    Ok(()) => stopped += 1,
                    // Ended on its own since the view was read: nothing to stop.
                    Err(_) if tasks(&handle).is_none_or(|now| !now.contains(task)) => {}
                    Err(error) => tracing::warn!(
                        session_id,
                        task,
                        error = format!("{error:#}"),
                        "could not stop a sub-agent's background task before its park"
                    ),
                }
            }
            stopped
        };
        match tokio::time::timeout(PARK_TIMEOUT, stopping).await {
            Ok(0) => {}
            Ok(stopped) => tracing::info!(
                session_id,
                stopped,
                "stopped a told sub-agent's background tasks before its park"
            ),
            Err(_) => tracing::warn!(
                session_id,
                "stopping a sub-agent's background tasks outlasted the park bound"
            ),
        }
    }

    /// Park a sub-agent whose turn ended and whose parent was told. A child
    /// that has work in flight or queued, or that is no longer running, is
    /// left as it is. Any failure leaves the child running; the caller logs it.
    pub async fn park_subagent(
        self: &Arc<Self>,
        child_session_id: String,
    ) -> Result<child_park_machine::ParkOutcome> {
        self.stop_idle_subagent(child_session_id, None, None).await
    }

    /// Publish startup failure only after the child's worker has stopped.
    /// A busy worker keeps ownership of its original input. A worker whose
    /// brief the projection cannot yet vouch for is asked again after the
    /// projection catches up (#1744 item 3).
    pub(super) async fn fail_subagent_start(
        self: &Arc<Self>,
        child_session_id: &str,
        group_id: &str,
        cause: &str,
    ) -> Result<bool> {
        let (parent_session_id, is_reviewer) = self
            .owner()
            .controller()
            .state
            .subagents
            .get(child_session_id)
            .map(|relation| {
                (
                    Some(relation.parent_session_id.clone()),
                    relation.kind == mj_core::subagent::SubagentKind::Reviewer,
                )
            })
            .unwrap_or((None, false));
        // Each pass decides from the top. Only a receipt the projection cannot
        // yet vouch for repeats it, once the projection has caught up.
        while !startup_worker_stopped(child_session_id).await? {
            let outcome = self
                .stop_idle_subagent(
                    child_session_id.to_owned(),
                    Some(cause.to_owned()),
                    Some(mj_controller::database::startup_step_id(group_id, "prompt")),
                )
                .await?;
            match child_park_machine::startup_settlement(outcome) {
                StartupSettlement::PublishFailure => break,
                StartupSettlement::LeaveRunning => {
                    tracing::info!(
                        session_id = child_session_id,
                        "child worker took work before startup rejection settled"
                    );
                    return Ok(false);
                }
                StartupSettlement::ConfirmStopped => {
                    ensure!(
                        startup_worker_stopped(child_session_id).await?,
                        "child worker termination is still unconfirmed"
                    );
                    break;
                }
                StartupSettlement::RetryAfterProjection(through) => {
                    self.wait_for_projection(child_session_id, through).await?;
                }
            }
        }

        let id = child_session_id.to_owned();
        let group = group_id.to_owned();
        let persisted = cause.to_owned();
        blocking(move || mj_controller::database::fail_startup_group(&id, &group, &persisted))
            .await?;
        if is_reviewer {
            self.report_reviewer_startup_rejection(child_session_id, cause);
        } else if let Some(parent_session_id) = parent_session_id
            && let Err(error) = self.reconcile_parent_reports(&parent_session_id).await
        {
            tracing::warn!(
                child_session_id,
                parent_session_id,
                error = format!("{error:#}"),
                "could not enqueue the parent's finished child reports after startup failure"
            );
        }
        Ok(true)
    }

    /// Wait, with the barrier released, until the projection has applied the
    /// worker's events through `through`, or the child stops being a running
    /// record. The idle lease holds the session actor's connection and the
    /// actor does not sync while it is leased, so the projection cannot advance
    /// under the barrier; the wait has to follow the release. There is no
    /// notifier on projection progress, so this polls with a growing delay. It
    /// ends on a state change, never on a retry count.
    async fn wait_for_projection(&self, child_session_id: &str, through: u64) -> Result<()> {
        let mut polls = 0_u32;
        loop {
            let id = child_session_id.to_owned();
            let (applied, record) = blocking(move || {
                Ok((
                    mj_controller::database::load_projection_applied_ordinal(&id)?,
                    mj_controller::database::read_durable_session_record(&id)?,
                ))
            })
            .await?;
            if applied.is_some_and(|applied| applied >= through)
                || record.is_none_or(|record| record.state != SessionState::Running)
                || self.close_is_requested(child_session_id)
            {
                return Ok(());
            }
            polls = polls.saturating_add(1);
            tokio::time::sleep(mj_controller::backoff::backoff_delay(
                Duration::from_millis(100),
                Duration::from_secs(2),
                polls,
            ))
            .await;
        }
    }

    /// The park lifecycle: stop an idle child's worker and record it
    /// `Parked`, or `Error` with `failure`.
    async fn stop_idle_subagent(
        self: &Arc<Self>,
        child_session_id: String,
        failure: Option<String>,
        brief_command: Option<String>,
    ) -> Result<child_park_machine::ParkOutcome> {
        let housekeeping = failure.is_none();
        let work = move |state: Arc<Self>, session_id: String, _cancelled, session_admission| async move {
            // A park is short and not cancellable: a close that asks for
            // the child waits for it instead, so it never finds a worker
            // stopped under a record that still says running.
            // The parent may have answered the child while its turn was
            // ending; the message is in the outbox before the worker has
            // it, so the park decision, serialized here, sees it. A
            // failed start has no task to lose.
            let undelivered_mail = failure.is_none() && {
                let child = session_id.clone();
                blocking(move || mj_controller::database::child_has_undelivered_mail(&child))
                    .await?
            };
            if let Some(decision) = child_park_machine::park_precheck(
                state.close_is_requested(&session_id),
                failure.is_some(),
                undelivered_mail,
            ) {
                return Ok(DaemonLifecycleResult::Park(
                    decision
                        .outcome()
                        .expect("a precheck decision is an outcome"),
                ));
            }
            // The park refuses while the harness tracks background
            // commands. The gate is open (the parent was told and its
            // grace turn is over, or nothing is alive) and no message of
            // the parent is waiting, so the child's own worker is asked
            // to stop them. Doing it here, in the serialized decision,
            // means a later message waits for this park instead of
            // finding its tasks gone.
            if failure.is_none() {
                state.stop_idle_background_tasks(&session_id).await;
            }
            let controller = blocking(Controller::load).await?;
            let executor = CancellableProcessExecutor::with_timeout(PARK_TIMEOUT);
            let outcome = match &failure {
                None => {
                    controller
                        .park_subagent_worker(
                            &session_admission,
                            &session_id,
                            &executor,
                            &state.session_manager,
                            None,
                        )
                        .await?
                }
                Some(cause) => {
                    controller
                        .fail_subagent_start_worker(
                            &session_admission,
                            &session_id,
                            cause,
                            brief_command.as_deref(),
                            &executor,
                            &state.session_manager,
                        )
                        .await?
                }
            };
            tracing::info!(%session_id, ?outcome, "sub-agent park finished");
            Ok(DaemonLifecycleResult::Park(outcome))
        };
        let result = if housekeeping {
            self.run_housekeeping_park(child_session_id.clone(), work)
                .await
        } else {
            self.run_lifecycle(child_session_id.clone(), LifecycleKind::Park, work)
                .await
        };
        let result = match result {
            Err(error) if housekeeping && error.is::<super::lifecycle::ParkDeferred>() => {
                tracing::debug!(
                    session_id = child_session_id,
                    "parking deferred while worker lifecycle is busy"
                );
                return Ok(child_park_machine::ParkOutcome::Busy);
            }
            result => result?,
        };
        self.publish_revision();
        match result {
            DaemonLifecycleResult::Park(outcome) => Ok(outcome),
            _ => unreachable!("a park returns its worker's reservation outcome"),
        }
    }

    /// Accept a durable wake and launch the worker. Its actor observes startup
    /// independently, including after daemon replacement.
    pub async fn unpark_subagent(self: &Arc<Self>, child_session_id: String) -> Result<()> {
        // A park still finishing would otherwise refuse this as a second
        // lifecycle operation; waiting for it keeps a `send_message` that raced
        // the park from failing.
        self.wait_for_subagent_park(&child_session_id).await;
        let parked = self
            .session_state(&child_session_id)
            .is_some_and(|state| ChildLife::of(state, false) == ChildLife::Parked);
        if parked {
            self.run_lifecycle(
                child_session_id.clone(),
                LifecycleKind::Unpark,
                // A close cancels preparation or readiness observation, then
                // settles the child through its ordinary lifecycle.
                |state, session_id, control, session_admission| async move {
                    let executor = DaemonStageReportingExecutor::new(
                        control.executor().with_deadline(UNPARK_TIMEOUT),
                        state.clone(),
                        session_id.clone(),
                    );
                    let mut controller = blocking(Controller::load).await?;
                    controller
                        .unpark_subagent_worker(&session_admission, &session_id, None, &executor)
                        .await?;
                    Ok(DaemonLifecycleResult::Done)
                },
            )
            .await?;
            self.publish_revision();
        }
        Ok(())
    }

    pub(crate) fn child_park_snapshot(&self, child: &str) -> (Option<SessionRecord>, bool) {
        let owner = self.owner();
        (
            owner.controller().state.sessions.get(child).cloned(),
            owner.subagent_park_running(child),
        )
    }

    /// Whether a park of this child has started and not finished.
    pub fn subagent_park_running(&self, child: &str) -> bool {
        self.owner().subagent_park_running(child)
    }

    /// Wait for a park of this child that is still running, if there is one.
    async fn wait_for_subagent_park(self: &Arc<Self>, child_session_id: &str) {
        let pending = self
            .owner()
            .lifecycle
            .get(child_session_id)
            .filter(|active| active.kind == LifecycleKind::Park)
            .map(|active| active.result.clone());
        if let Some(pending) = pending {
            if let Err(error) = Self::wait_lifecycle_result(pending.clone()).await {
                tracing::debug!(
                    session_id = %child_session_id,
                    error = format!("{error:#}"),
                    "the sub-agent park a restart waited for failed"
                );
            }
            self.remove_completed_lifecycle(&pending);
        }
    }
}

impl super::owner::RuntimeStateOwner {
    fn subagent_park_running(&self, child: &str) -> bool {
        self.lifecycle
            .get(child)
            .is_some_and(|active| active.kind == LifecycleKind::Park && active.is_running())
    }
}
