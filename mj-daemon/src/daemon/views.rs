use mj_core::targets::CommandActivity;

use super::*;

/// Whether an automatic lifecycle has stopped making progress.
pub(super) enum LifecycleStallProgress {
    NotRunning,
    /// The next possible stall, if the operation currently has a clock.
    Running(Option<tokio::time::Instant>),
    Stalled {
        idle: Duration,
        /// The stages it is in; empty between stages.
        stages: Vec<String>,
        /// The stalled stream, when a transfer owns the idle clock.
        stream: Option<String>,
        phase: StalledLifecycle,
    },
}

/// The lifecycle phase when the stall check asked it to cancel.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum StalledLifecycle {
    Cancelled,
    AlreadyCancelling,
    Committed,
}

impl RuntimeState {
    pub(crate) fn session_gate(&self) -> &Arc<mj_controller::recovery_gate::RecoveryGate> {
        &self.session_gate
    }

    pub(super) fn request_lifecycle_cancel(
        &self,
        session_id: &str,
        expected_kind: Option<LifecycleKind>,
        expected_move_operation_id: Option<&str>,
    ) -> Result<Option<(bool, Option<String>, LifecycleWatch)>> {
        let mut controller_owner = self.owner();
        let durable = durable_session_state(controller_owner.controller(), session_id);
        let Some(active) = controller_owner.lifecycle.get_mut(session_id) else {
            return Ok(None);
        };
        ensure!(
            expected_kind.is_none_or(|kind| kind == active.kind),
            if expected_kind == Some(LifecycleKind::Move) {
                format!(
                    "this session has no running Move; its {} was left running",
                    active.kind.label()
                )
            } else {
                "this session has no pending container upgrade; its other operation was left running"
                    .to_owned()
            }
        );
        if active.kind == LifecycleKind::Move
            && let Some(expected) = expected_move_operation_id
            && active.move_operation_id.as_deref() != Some(expected)
        {
            bail!(
                "Move {expected} is no longer the running Move for session {session_id}; its newer operation was left running"
            );
        }
        ensure!(
            active.person_may_cancel_kind(durable),
            "the {} of {session_id} cannot be cancelled on its own",
            if durable == Some(SessionState::StartupCleanup) {
                LifecycleKind::StartupCleanup.label()
            } else {
                active.kind.label()
            }
        );
        // The control decides: a close that committed first refuses this.
        if !active.request_cancel(session_id, "person cancel from dashboard") {
            ensure!(
                !(active.control.is_committed()
                    && matches!(active.kind, LifecycleKind::Suspend | LifecycleKind::Restart)),
                "stop of {session_id} has begun closing and cannot be cancelled; \
                 wait for it to finish"
            );
            bail!("lifecycle operation is no longer cancellable");
        }
        if matches!(
            active.kind,
            LifecycleKind::Restart | LifecycleKind::UpgradeContainer
        ) {
            active.phase = LifecyclePhase::CancellingRestart;
        }
        let accepted = (
            matches!(
                active.kind,
                LifecycleKind::Restart | LifecycleKind::UpgradeContainer
            ),
            active.restart_intent.clone(),
            active.result.clone(),
        );
        drop(controller_owner);
        self.publish_revision();
        Ok(Some(accepted))
    }

    pub(super) async fn persist_restart_cancellation(
        &self,
        session_id: &str,
        intent_id: Option<String>,
        pending: LifecycleWatch,
    ) -> Result<()> {
        if let Some(intent_id) = intent_id {
            blocking({
                let session_id = session_id.to_owned();
                let intent_id = intent_id.clone();
                move || {
                    mj_controller::database::request_session_restart_cancel(&session_id, &intent_id)
                }
            })
            .await?;
            let already_finished = pending.borrow().is_some();
            if already_finished {
                blocking({
                    let session_id = session_id.to_owned();
                    let intent_id = intent_id.clone();
                    move || {
                        mj_controller::database::recover_cancelled_session_restart(
                            &session_id,
                            &intent_id,
                        )
                    }
                })
                .await?;
                {
                    let mut owner = self.owner();
                    if owner.lifecycle.get(session_id).is_some_and(|active| {
                        active.result.same_channel(&pending) && active.control.cancel_accepted()
                    }) {
                        owner.lifecycle.remove(session_id);
                    }
                }
                self.reload_controller().await?;
                self.publish_revision();
            }
        } else {
            // Cancellation may precede durable admission. Wait for that owner
            // to reject admission or release its intent before acknowledging.
            if let Err(error) = Self::wait_lifecycle_result(pending.clone()).await {
                tracing::debug!(%session_id, %error, "Restart stopped before cancellation acknowledgment");
            }
            self.remove_completed_lifecycle(&pending);
        }
        Ok(())
    }

    pub async fn cancel_lifecycle_with_intent(&self, session_id: &str) -> Result<()> {
        self.cancel_selected_lifecycle(session_id, None, None).await
    }

    pub async fn cancel_container_upgrade(&self, session_id: &str) -> Result<()> {
        self.cancel_selected_lifecycle(session_id, Some(LifecycleKind::UpgradeContainer), None)
            .await
    }

    async fn cancel_selected_lifecycle(
        &self,
        session_id: &str,
        expected_kind: Option<LifecycleKind>,
        expected_move_operation_id: Option<&str>,
    ) -> Result<()> {
        let (restart, intent_id, pending) = self
            .request_lifecycle_cancel(session_id, expected_kind, expected_move_operation_id)?
            .with_context(|| {
                format!("no lifecycle operation is running for session {session_id}")
            })?;
        if restart {
            self.persist_restart_cancellation(session_id, intent_id, pending)
                .await?;
        }
        Ok(())
    }

    pub async fn cancel_lifecycle_if_active(&self, session_id: &str) -> Result<bool> {
        let Some((restart, intent_id, pending)) =
            self.request_lifecycle_cancel(session_id, None, None)?
        else {
            return Ok(false);
        };
        if restart {
            self.persist_restart_cancellation(session_id, intent_id, pending)
                .await?;
        }
        Ok(true)
    }

    /// Interrupt and join lifecycle owners before closing the session manager
    /// and database writer.
    pub(super) async fn cancel_and_wait_lifecycles(&self) -> Result<()> {
        let pending = {
            let mut lifecycle_owner = self.owner();
            lifecycle_owner
                .lifecycle
                .iter_mut()
                .filter(|(_, active)| active.is_running())
                .map(|(session_id, active)| {
                    active.interrupt_for_shutdown();
                    let stage = active
                        .stage_labels()
                        .pop()
                        .unwrap_or_else(|| active.kind.label().to_owned());
                    (
                        session_id.clone(),
                        active.operation_id.clone(),
                        active.kind,
                        stage,
                        active.result.clone(),
                    )
                })
                .collect::<Vec<_>>()
        };
        let join_started = tokio::time::Instant::now();
        let join_deadline = join_started + Duration::from_secs(1);
        // Launch cancellation is followed by independent, bounded teardown.
        // Join that owner before closing the store it must settle.
        let startup_cleanup_deadline = join_started
            + mj_controller::controller::FAILED_STARTUP_CLEANUP_TIMEOUT
            + Duration::from_secs(1);
        for (session_id, operation_id, kind, stage, mut result) in pending {
            let join_deadline = if matches!(
                kind,
                LifecycleKind::Create
                    | LifecycleKind::Resume
                    | LifecycleKind::Restart
                    | LifecycleKind::StartupCleanup
            ) {
                startup_cleanup_deadline
            } else if kind == LifecycleKind::UpgradeContainer {
                join_started + Duration::from_secs(2)
            } else {
                join_deadline
            };
            self.interrupt_operation(&session_id, &operation_id);
            let joined = tokio::time::timeout_at(join_deadline, async {
                while result.borrow_and_update().is_none() {
                    result.changed().await.with_context(|| {
                        format!("lifecycle owner stopped without a result for session {session_id}")
                    })?;
                }
                Ok::<_, anyhow::Error>(())
            })
            .await;
            if joined.is_err() {
                bail!(
                    "timed out cancelling lifecycle owner for session {session_id} while {stage}"
                );
            }
            joined.expect("checked timeout")?;
        }
        Ok(())
    }

    /// Every lifecycle operation running now.
    ///
    /// The dashboard receives these through a watch channel built by its own
    /// poller, which the phone server does not have; rather than plumb that
    /// channel through the session-manager handle, the phone loop reads the
    /// same state directly. The read is a mutex acquisition over a small map,
    /// and it happens once per published snapshot, so it never blocks the
    /// loop the way an await on the async snapshot path would.
    pub fn active_lifecycles(&self) -> Vec<RuntimeLifecycleView> {
        let controller_owner = self.owner();
        Self::active_lifecycles_with(&controller_owner)
    }

    /// Project records and ownership from the same transition boundary.
    pub(super) fn active_lifecycles_with(owner: &RuntimeStateOwner) -> Vec<RuntimeLifecycleView> {
        let controller = owner.controller();
        owner
            .lifecycle
            .iter()
            .filter(|(_, active)| active.is_visible())
            .map(|(session_id, active)| RuntimeLifecycleView {
                operation_id: active.operation_id.clone(),
                move_operation_id: active.move_operation_id.clone(),
                cancellable: active
                    .cancellable_by_person(durable_session_state(controller, session_id)),
                session_id: session_id.clone(),
                kind: active.kind.into(),
                started_at_epoch_seconds: active.started_at_epoch_seconds,
                active_stages: active
                    .active_stages
                    .iter()
                    .map(|(stage, (_, started_at))| (stage.clone(), *started_at))
                    .collect(),
                resume_destination: active.resume_destination.clone(),
                notice: active.notice.clone(),
            })
            .collect()
    }

    /// The lifecycle state of one in-memory record, or `None` when the daemon
    /// holds no record for it. Reading one field costs one lock rather than a
    /// clone of every record, which is what a poll wants.
    pub fn session_state(&self, session_id: &str) -> Option<mj_core::state::SessionState> {
        let owner = self.owner();
        if owner.close_requested.contains(session_id) {
            return Some(SessionState::Closing);
        }
        owner
            .controller()
            .state
            .sessions
            .get(session_id)
            .map(|record| record.state)
    }

    /// One in-memory session record, or `None` when the daemon holds none.
    pub fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
        self.owner()
            .controller()
            .state
            .sessions
            .get(session_id)
            .cloned()
    }

    pub async fn workspace_session_handle(
        &self,
        session_id: &str,
    ) -> Result<mj_controller::session_manager::ManagedSessionHandle> {
        let record = self.session_record(session_id).context("unknown session")?;
        ensure!(
            record.target.is_some()
                && record.state == SessionState::Running
                && !self.close_is_requested(session_id),
            "session must have a live running target for file injection"
        );
        self.session_manager.session(session_id.to_owned()).await
    }

    /// The lifecycle operation this specific session is running, if any, named
    /// along with its age. A checkpoint conflicts only with its own session's
    /// operations, never with another session's (#1010).
    pub(super) fn session_lifecycle_busy(&self, session_id: &str) -> Option<SessionLifecycleBusy> {
        let lifecycle_owner = self.owner();
        let lifecycle = &lifecycle_owner.lifecycle;
        let active = lifecycle.get(session_id)?;
        active
            .is_running()
            .then(|| describe_lifecycle_busy(session_id, active))
    }

    /// Any session's running lifecycle operation, named the same way. The
    /// config-rename guard reports this, so its refusal says which operation
    /// stands in the way rather than only that one does (#1010).
    pub(super) fn any_lifecycle_busy(&self) -> Option<SessionLifecycleBusy> {
        self.owner()
            .lifecycle
            .iter()
            .find(|(_, active)| active.is_running())
            .map(|(session_id, active)| describe_lifecycle_busy(session_id, active))
    }

    /// In-memory records and ownership sampled with the same lock order as
    /// completion. A web publish must not pair old records with a new absence
    /// of ownership, even while its background database reload is in flight.
    pub fn session_projection(
        &self,
    ) -> (
        mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
        Vec<RuntimeLifecycleView>,
    ) {
        let controller_owner = self.owner();
        let operations = Self::active_lifecycles_with(&controller_owner);
        (controller_owner.projected_records(), operations)
    }

    /// What the resume dialog lists: every inactive session that is not a
    /// sub-agent, with the import de-duplication data from every record, from
    /// the store's conversation log, and from the conversations observed since
    /// that log was read. Only shared map handles cross the owner lock; the
    /// copies are made after.
    pub(super) async fn resume_candidates(&self) -> Result<mj_client::daemon::ResumeCandidates> {
        // Read before the owner lock: the store answers from its own
        // connection, and nothing under the lock may wait on it.
        let logged = blocking(mj_controller::database::session_native_conversations).await?;
        let (records, subagents, moves, config, local_checkout_roots, observed) = {
            let owner = self.owner();
            let controller = owner.controller();
            let records = owner.projected_records();
            // Taken after the log was read, so it holds every conversation
            // observed since, whose log write may not have landed yet.
            let observed = owner.observed_native_conversations();
            let local_checkout_roots = records
                .iter()
                .filter_map(|(id, _)| match controller.state.checkout(id).ok()? {
                    mj_core::state::Checkout::ManagedWorktree { worktree, .. }
                        if worktree.target == mj_core::state::ManagedWorktreeTarget::Local =>
                    {
                        Some(worktree.worktree_root.clone())
                    }
                    _ => None,
                })
                .collect::<Vec<_>>();
            (
                records,
                controller.state.subagents.clone(),
                owner
                    .committed()
                    .map(|committed| committed.moves.clone())
                    .unwrap_or_default(),
                controller.config.clone(),
                local_checkout_roots,
                observed,
            )
        };
        let mut candidates = mj_client::daemon::ResumeCandidates {
            local_checkout_roots,
            ..mj_client::daemon::ResumeCandidates::default()
        };
        for (id, record) in &records {
            let mut adopted = BTreeSet::new();
            if let Some(native_session_id) = &record.native_session_id {
                adopted.insert((record.harness_kind, native_session_id.clone()));
            }
            // The record names the conversation as of the last lifecycle
            // handoff; the log holds every conversation the daemon observed the
            // session in, including one a `/clear` started without it. Each is
            // the session's, so the import list must not offer it.
            if let Some(conversations) = logged.get(id) {
                adopted.extend(conversations.iter().cloned());
            }
            // A conversation the daemon observed after the log was read is the
            // session's already; a write that failed has dropped out of
            // `observed`, so it stops being hidden until a retry succeeds.
            if let Some(native_session_id) = observed.get(id) {
                adopted.insert((record.harness_kind, native_session_id.clone()));
            }
            candidates.adopted_native_sessions.extend(adopted);
            if record.state.is_active()
                || subagents.contains_key(id)
                || mj_core::native_agent::is_view_id(id)
            {
                continue;
            }
            if let Some(operation) = moves.get(id) {
                candidates.moves.push(operation.clone());
            }
            candidates
                .candidates
                .push(mj_client::daemon::ResumeCandidate::of(record, &config));
        }
        Ok(candidates)
    }

    /// The session `mj go` opens in `workspace_id`: `last_session_id` while it
    /// is still eligible, otherwise the most recently updated eligible one.
    pub(super) fn go_startup_session(
        &self,
        workspace_id: &str,
        last_session_id: Option<&str>,
    ) -> Option<SessionRecord> {
        let (records, subagents) = {
            let owner = self.owner();
            (
                owner.projected_records(),
                owner.controller().state.subagents.clone(),
            )
        };
        let eligible = |session: &&SessionRecord| {
            session.workspace_id == workspace_id
                && !session.archived
                && !subagents.contains_key(&session.id)
                && !mj_core::native_agent::is_view_id(&session.id)
                && session.state != SessionState::DestroyedWithDataLoss
        };
        last_session_id
            .and_then(|id| records.get(id))
            .filter(eligible)
            .or_else(|| {
                records
                    .values()
                    .filter(eligible)
                    .max_by_key(|session| &session.updated_at)
            })
            .cloned()
    }

    pub(crate) fn worker_controller_projection(&self) -> Controller {
        self.owner().pollable_worker_inputs().controller()
    }

    pub(crate) fn controller_projection(&self) -> Controller {
        let owner = self.owner();
        let mut state = owner.controller().state.clone();
        state.sessions = owner.projected_records();
        Controller {
            config: owner.controller().config.clone(),
            state,
        }
    }

    pub(crate) fn active_controller_projection(&self) -> Controller {
        let owner = self.owner();
        Controller {
            config: owner.controller().config.clone(),
            state: mj_core::state::State {
                sessions: owner
                    .indexes
                    .active
                    .keys()
                    .filter_map(|id| {
                        owner
                            .controller()
                            .state
                            .sessions
                            .get(id)
                            .map(|record| (id.clone(), record.clone()))
                    })
                    .collect(),
                ..Default::default()
            },
        }
    }

    pub(super) fn set_lifecycle_resume_destination(
        &self,
        session_id: &str,
        profile_id: String,
        target_id: String,
    ) {
        if let Some(active) = self.owner().lifecycle.get_mut(session_id) {
            active.resume_destination = Some((profile_id, target_id));
            self.publish_revision();
        }
    }

    /// The stages the running lifecycle `operation_id` of `session_id` is in
    /// now. A waiting upgrade handoff reads this when it names its blockers.
    /// Empty once that operation has ended or has reported no stage.
    pub(super) fn lifecycle_stage_labels(
        &self,
        session_id: &str,
        operation_id: &str,
    ) -> Vec<String> {
        self.owner()
            .lifecycle
            .get(session_id)
            .filter(|active| active.operation_id == operation_id && active.is_running())
            .map(ActiveLifecycle::stage_labels)
            .unwrap_or_default()
    }

    pub(super) fn change_lifecycle_stage(
        &self,
        session_id: &str,
        operation_id: &str,
        stage: ProvisionStage,
        active: bool,
    ) {
        let changed = {
            let mut lifecycle_owner = self.owner();
            let lifecycle = &mut lifecycle_owner.lifecycle;
            let Some(operation) = lifecycle.get_mut(session_id) else {
                return;
            };
            if operation.operation_id != operation_id || !operation.is_running() {
                return;
            }
            operation.progress.last_stage_change = tokio::time::Instant::now();
            if let Some(changed) = &operation.progress.stall_progress_changed {
                changed.notify_one();
            }
            if active {
                let started_at = stage
                    .started_at_epoch_seconds()
                    .unwrap_or_else(epoch_seconds);
                let entry = operation
                    .active_stages
                    .entry(stage)
                    .or_insert_with(|| (0, started_at));
                entry.0 += 1;
                entry.0 == 1
            } else {
                let Some((count, _)) = operation.active_stages.get_mut(&stage) else {
                    return;
                };
                *count -= 1;
                if *count == 0 {
                    operation.active_stages.remove(&stage);
                    true
                } else {
                    false
                }
            }
        };
        if changed {
            self.publish_revision();
        }
    }

    pub(super) fn allocate_lifecycle_stream_id(
        &self,
        session_id: &str,
        operation_id: &str,
    ) -> Option<u64> {
        let mut owner = self.owner();
        let operation = owner.lifecycle.get_mut(session_id)?;
        if operation.operation_id != operation_id
            || !matches!(
                operation.kind,
                LifecycleKind::Create | LifecycleKind::Unpark
            )
            || !operation.is_running()
        {
            return None;
        }
        let progress = &mut operation.progress;
        let stream_id = progress.next_stream;
        progress.next_stream += 1;
        Some(stream_id)
    }

    pub(super) fn record_lifecycle_command_activity(
        &self,
        session_id: &str,
        operation_id: &str,
        stream_id: u64,
        purpose: &str,
        activity: CommandActivity,
    ) {
        let activity = match activity {
            CommandActivity::StageStarted(stage) => {
                return self.change_lifecycle_stage(session_id, operation_id, stage, true);
            }
            CommandActivity::StageFinished(stage) => {
                return self.change_lifecycle_stage(session_id, operation_id, stage, false);
            }
            activity => activity,
        };
        let mut owner = self.owner();
        let Some(operation) = owner.lifecycle.get_mut(session_id) else {
            return;
        };
        if operation.operation_id != operation_id || !operation.is_running() {
            return;
        }
        let progress = &mut operation.progress;
        let now = tokio::time::Instant::now();
        match activity {
            CommandActivity::StdinStarted => {
                progress.streams.insert(
                    stream_id,
                    ActiveStream {
                        purpose: purpose.to_owned(),
                        last_byte: now,
                    },
                );
                if let Some(started) = &progress.stall_progress_changed {
                    started.notify_one();
                }
            }
            CommandActivity::StdinBytes(bytes) => {
                if bytes != 0
                    && let Some(stream) = progress.streams.get_mut(&stream_id)
                {
                    stream.last_byte = now;
                }
            }
            CommandActivity::StdinFinished => {
                if progress.streams.remove(&stream_id).is_some() {
                    progress.last_stage_change = now;
                }
            }
            CommandActivity::StageStarted(_) | CommandActivity::StageFinished(_) => unreachable!(),
        }
    }

    /// A stage change or stream start wakes a paused clock. Byte progress
    /// can only postpone a stream's deadline, so it needs no notification.
    pub(super) async fn watch_lifecycle_stall(
        &self,
        session_id: &str,
        kind: LifecycleKind,
        progress_changed: &tokio::sync::Notify,
    ) -> Option<String> {
        loop {
            match self.cancel_stalled_lifecycle(session_id, kind, LIFECYCLE_STALL_BOUND) {
                LifecycleStallProgress::Running(Some(next_check)) => {
                    tokio::time::sleep_until(next_check).await;
                }
                LifecycleStallProgress::Running(None) => progress_changed.notified().await,
                LifecycleStallProgress::Stalled {
                    idle,
                    stages,
                    stream,
                    phase: StalledLifecycle::Cancelled,
                } => {
                    let detail = match stream {
                        Some(stream) if kind == LifecycleKind::Unpark => format!(
                            "{stream} made no progress for {} minutes",
                            LIFECYCLE_STALL_BOUND.as_secs() / 60,
                        ),
                        Some(stream) => format!("{stream} moved no bytes for {} s", idle.as_secs()),
                        None => {
                            let stage = if stages.is_empty() {
                                "between stages".to_owned()
                            } else {
                                stages.join(" + ")
                            };
                            format!(
                                "no stage started or finished for {} s (stalled in: {stage})",
                                idle.as_secs(),
                            )
                        }
                    };
                    return Some(format!(
                        "{} stalled for {session_id}: {detail}",
                        kind.label()
                    ));
                }
                _ => return None,
            }
        }
    }

    /// Decide and cancel a stall under the same owner lock that records
    /// provisioning stages and bytes written. An active stream owns the
    /// clock, even if another stage is waiting for a slot.
    pub(super) fn cancel_stalled_lifecycle(
        &self,
        session_id: &str,
        kind: LifecycleKind,
        bound: Duration,
    ) -> LifecycleStallProgress {
        let cancel_cause = match kind {
            LifecycleKind::Create => "create stalled",
            LifecycleKind::Unpark => "unpark stream stalled",
            _ => return LifecycleStallProgress::NotRunning,
        };
        let mut owner = self.owner();
        let Some(operation) = owner.lifecycle.get_mut(session_id) else {
            return LifecycleStallProgress::NotRunning;
        };
        if operation.kind != kind || !operation.is_running() {
            return LifecycleStallProgress::NotRunning;
        }
        let progress = &operation.progress;
        let (since, stream) = match progress
            .streams
            .values()
            .min_by_key(|stream| stream.last_byte)
        {
            Some(stream) => (stream.last_byte, Some(stream.purpose.as_str())),
            // Unpark already bounds its other work. Before stdin starts,
            // including while queued for SSH, there is no stream to cancel.
            None if kind == LifecycleKind::Unpark
                || operation
                    .active_stages
                    .keys()
                    .any(ProvisionStage::pauses_stall_clock) =>
            {
                return LifecycleStallProgress::Running(None);
            }
            None => (progress.last_stage_change, None),
        };
        let idle = since.elapsed();
        if idle < bound {
            return LifecycleStallProgress::Running(Some(since + bound));
        }
        let stream = stream.map(str::to_owned);
        let stages = operation.stage_labels();
        let phase = if operation.request_cancel(session_id, cancel_cause) {
            StalledLifecycle::Cancelled
        } else if matches!(operation.phase, LifecyclePhase::Cancelling) {
            StalledLifecycle::AlreadyCancelling
        } else {
            StalledLifecycle::Committed
        };
        LifecycleStallProgress::Stalled {
            idle,
            stages,
            stream,
            phase,
        }
    }

    /// Record something the daemon did on its own, for every attached surface
    /// to report once.
    pub(crate) fn push_notice(&self, session_id: &str, text: impl Into<String>) {
        self.push_surface_notice(session_id, text.into(), None);
    }

    /// Only safe, deliberately public text may cross the browser boundary.
    pub(crate) fn push_public_notice(&self, session_id: &str, text: impl Into<String>) {
        let text = text.into();
        self.push_surface_notice(session_id, text.clone(), Some(text));
    }

    pub(super) fn push_notice_with_public_text(&self, text: String, public_text: String) {
        self.push_surface_notice("", text, Some(public_text));
    }

    #[cfg(all(test, unix))]
    pub(crate) fn public_notices(&self) -> Vec<RuntimeNotice> {
        self.notices
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .filter_map(|entry| {
                Some(RuntimeNotice {
                    text: entry.public_text.clone()?,
                    ..entry.notice.clone()
                })
            })
            .collect()
    }

    fn push_surface_notice(&self, session_id: &str, text: String, public_text: Option<String>) {
        const RETAINED_NOTICES: usize = 32;

        let notice = RuntimeNotice {
            id: self.next_notice_id.fetch_add(1, Ordering::AcqRel),
            session_id: session_id.to_owned(),
            text,
        };
        {
            let mut notices = self.notices.lock().unwrap_or_else(PoisonError::into_inner);
            notices.push_back(SurfaceNotice {
                notice,
                public_text,
            });
            while notices.len() > RETAINED_NOTICES {
                notices.pop_front();
            }
        }
        self.publish_revision();
    }

    /// Connect the quota poller's wake-up channel. The poller is the daemon's
    /// only prober; a surface that wants a fresh reading asks the daemon, and
    /// this is how the ask reaches the poller.
    pub(crate) fn attach_quota_refresh(
        &self,
        refresh: tokio::sync::mpsc::UnboundedSender<super::QuotaRefreshIntent>,
    ) {
        self.quota
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .refresh = Some(refresh);
    }

    /// Ask the quota poller to probe now. The owner coalesces queued intents.
    pub(crate) fn request_quota_refresh(&self) -> Result<()> {
        let quota = self.quota.lock().unwrap_or_else(PoisonError::into_inner);
        let refresh = quota
            .refresh
            .as_ref()
            .context("the daemon's quota service is not running")?;
        refresh
            .send(super::QuotaRefreshIntent::Force)
            .context("the daemon's quota service is not running")?;
        Ok(())
    }

    /// Ask the quota poller to probe these profiles once, even disabled ones.
    /// A forced probe answers now, off the profile's schedule, even with a
    /// fresh report.
    pub(crate) fn probe_quota_profiles(
        &self,
        requests: Vec<mj_controller::quota::QuotaRefreshRequest>,
        forced: bool,
    ) -> Result<()> {
        let quota = self.quota.lock().unwrap_or_else(PoisonError::into_inner);
        let refresh = quota
            .refresh
            .as_ref()
            .context("the daemon's quota service is not running")?;
        refresh
            .send(super::QuotaRefreshIntent::ProbeProfiles { requests, forced })
            .context("the daemon's quota service is not running")?;
        Ok(())
    }

    /// Replace what the daemon says about quota, and wake every attached
    /// surface when it changed.
    #[cfg(test)]
    pub(crate) fn publish_quotas(&self, snapshot: mj_client::quota::QuotaSnapshot) {
        self.publish_quotas_with_stamps(snapshot, BTreeMap::new());
    }

    /// Replace what the daemon says about quota alongside the active
    /// `(cache_identity, refreshed_at_epoch_seconds)` stamp of each surfaced
    /// report, and attach only projections computed from those exact readings.
    pub(crate) fn publish_quotas_with_stamps(
        &self,
        mut snapshot: mj_client::quota::QuotaSnapshot,
        report_stamps: BTreeMap<String, (String, u64)>,
    ) {
        {
            let mut quota = self.quota.lock().unwrap_or_else(PoisonError::into_inner);
            quota.report_stamps = report_stamps;
            snapshot.quota_projections = self
                .quota_telemetry
                .projections_matching(&quota.report_stamps);
            snapshot.reserve_solver_error = self.quota_telemetry.reserve_solver_error();
            snapshot.preferred_profiles = self.quota_telemetry.preferred_profiles();
            if *quota.snapshot == snapshot {
                return;
            }
            quota.snapshot = snapshot.into();
        }
        self.publish_revision();
    }

    pub(crate) fn publish_quota_projections(&self) {
        let mut quota = self.quota.lock().unwrap_or_else(PoisonError::into_inner);
        let projections = self
            .quota_telemetry
            .projections_matching(&quota.report_stamps);
        let reserve_solver_error = self.quota_telemetry.reserve_solver_error();
        let preferred_profiles = self.quota_telemetry.preferred_profiles();
        if quota.snapshot.quota_projections == projections
            && quota.snapshot.reserve_solver_error == reserve_solver_error
            && quota.snapshot.preferred_profiles == preferred_profiles
        {
            return;
        }
        let mut snapshot = (*quota.snapshot).clone();
        snapshot.quota_projections = projections;
        snapshot.reserve_solver_error = reserve_solver_error;
        snapshot.preferred_profiles = preferred_profiles;
        quota.snapshot = snapshot.into();
        drop(quota);
        self.publish_revision();
    }

    pub(crate) fn published_quota_projections(
        &self,
    ) -> Vec<mj_core::usage::ProfileQuotaProjection> {
        self.quota
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .snapshot
            .quota_projections
            .clone()
    }

    pub(super) fn reserve_move_destination(&self, session_id: &str, operation_id: &str) {
        let mut owner = self.owner();
        if let Some(active) = owner.lifecycle.get_mut(session_id)
            && active.operation_id == operation_id
            && active.kind == LifecycleKind::Move
        {
            active.phase = match active.phase {
                LifecyclePhase::Executing => LifecyclePhase::MovingDestination,
                LifecyclePhase::Cancelling => LifecyclePhase::CancellingMoveDestination,
                _ => return,
            };
            self.publish_revision();
        }
    }

    pub(super) fn set_lifecycle_notice(&self, session_id: &str, operation_id: &str, notice: &str) {
        if let Some(active) = self.owner().lifecycle.get_mut(session_id)
            && active.operation_id == operation_id
            && active.is_running()
        {
            active.notice = Some(notice.to_owned());
            self.publish_revision();
        }
    }

    fn interrupt_operation(&self, session_id: &str, operation_id: &str) {
        if let Some(active) = self.owner().lifecycle.get_mut(session_id)
            && active.operation_id == operation_id
            && active.interrupt_for_shutdown()
        {
            self.publish_revision();
        }
    }
}
