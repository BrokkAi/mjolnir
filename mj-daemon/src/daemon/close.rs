use super::*;

#[derive(Clone, Copy, serde::Serialize, PartialEq, Eq)]
pub(super) enum SuspendInvocation {
    Standalone,
    Workspace,
    Parent,
    PermanentClose,
    Recovery,
}

async fn release_idle_workspace_leases(
    leases: Vec<mj_controller::controller::IdleWorkspaceLease>,
) -> Result<()> {
    futures::future::join_all(leases.into_iter().map(|lease| lease.release()))
        .await
        .into_iter()
        .collect::<Result<Vec<_>>>()
        .map(drop)
}

/// Lease a running worker, or accept a session whose foreground admission
/// alone keeps it still. `parent` keeps the original refusal text for the
/// session being repaired. How a session is fenced is
/// [`mj_core::state::borrow_machine::fence_kind`].
async fn acquire_suspend_blocker_lease(
    runtime: &RuntimeState,
    session_id: &str,
    record: Option<&SessionRecord>,
    admission: mj_controller::recovery_gate::ForegroundAdmission,
    parent: bool,
) -> Result<Option<mj_controller::controller::IdleWorkspaceLease>> {
    use mj_core::state::borrow_machine::{FenceKind, FenceRefusal, FenceRole, fence_kind};
    let role = if parent {
        FenceRole::Parent
    } else {
        FenceRole::Borrower
    };
    let fence = fence_kind(
        record.map(|record| (record.state, record.target.is_some())),
        role,
    );
    match (fence, record) {
        (Ok(FenceKind::Lease), Some(record)) => {
            let handle = runtime
                .session_manager
                .wait_for_session(session_id, Duration::from_secs(5))
                .await
                .map_err(|error| {
                    if parent {
                        mj_core::refusal::Refusal::precondition(format!("{error:#}"))
                    } else {
                        mj_core::refusal::Refusal::precondition(format!(
                            "Cannot fix suspend blockers while sub-agent {} ({session_id}) is running: {error:#}",
                            record.title
                        ))
                    }
                })?;
            let session_admission =
                mj_controller::recovery_gate::SessionAdmission::Foreground(admission);
            let lease = mj_controller::controller::IdleWorkspaceLease::acquire(
                &session_admission,
                &handle,
                record.harness_kind,
            )
            .await
            .map_err(|error| {
                if parent {
                    mj_core::refusal::Refusal::precondition(format!("{error:#}"))
                } else {
                    mj_core::refusal::Refusal::precondition(format!(
                        "Cannot fix suspend blockers while sub-agent {} ({session_id}) is running: {error:#}",
                        record.title
                    ))
                }
            })?;
            Ok(Some(lease))
        }
        (Ok(_), _) => {
            drop(admission);
            Ok(None)
        }
        (Err(FenceRefusal::NotFenceable(state)), Some(record)) => {
            drop(admission);
            Err(if parent {
                mj_core::refusal::Refusal::precondition(format!(
                    "Session must be running (idle) or parked to fix suspend blockers (current state: {state:?})."
                ))
            } else {
                mj_core::refusal::Refusal::precondition(format!(
                    "Cannot fix suspend blockers while sub-agent {} ({session_id}) is {state:?}.",
                    record.title
                ))
            }
            .into())
        }
        (Err(_), _) => {
            drop(admission);
            Err(mj_core::refusal::Refusal::precondition("unknown session").into())
        }
    }
}

impl RuntimeState {
    pub fn in_progress_close_kind(
        &self,
        session_id: &str,
    ) -> Option<mj_core::state::move_machine::CloseKind> {
        self.owner().in_progress_close_kind(session_id)
    }

    pub fn close_is_requested(&self, session_id: &str) -> bool {
        self.in_progress_close_kind(session_id).is_some()
    }

    /// Make the intent durable before an HTTP caller receives acceptance.
    /// Waiting and store writes happen in the action task, never the UI loop.
    pub async fn prepare_suspension(self: &Arc<Self>, session_id: &str) -> Result<()> {
        self.wait_before_close(session_id).await?;
        if self
            .owner()
            .lifecycle
            .get(session_id)
            .is_some_and(|operation| {
                operation.kind == LifecycleKind::Suspend && operation.is_running()
            })
        {
            return Ok(());
        }
        let _foreground = self
            .session_gate
            .enter_foreground(
                session_id,
                "suspend preparation",
                mj_controller::recovery_gate::LifecycleOrigin::Person,
                &AtomicBool::new(false),
                &ProcessExecutor,
            )
            .await?;
        self.persist_suspension_intent(
            session_id,
            None,
            Default::default(),
            false,
            None,
            mj_core::state::move_machine::CloseKind::Suspend,
            None,
        )
        .await
        .map(drop)
    }

    pub async fn resolve_suspend_blockers(
        self: &Arc<Self>,
        session_id: String,
    ) -> Result<mj_core::suspend_consent::ResolveSuspendBlockersResponse> {
        let runtime = Arc::clone(self);
        // Own daemon admission, session gate, and worker idle barrier inside a
        // spawned task so client disconnect cannot drop guards while Git
        // mutations are still running.
        mj_core::runtime::spawn(async move {
            let _work = mj_controller::upgrade::activity_unless_draining(
                "resolve suspend blockers",
            )?;
            let admission = runtime
                .session_gate
                .try_enter_foreground(
                    &session_id,
                    "resolve suspend blockers",
                    mj_controller::recovery_gate::LifecycleOrigin::Person,
                )
                .map_err(|error| {
                    mj_core::refusal::Refusal::precondition(format!(
                        "Session is busy: {}",
                        error.holders.join(", ")
                    ))
                })?;
            // Serialize against concurrent borrower sub-agent/reviewer
            // registration on this workspace owner so no new borrower can
            // start while we scan borrowers and mutate the checkout.
            let borrower_gate = runtime
                .borrower_registration_gate(&session_id)
                .ok_or_else(|| mj_core::refusal::Refusal::precondition("unknown session"))?;
            let _borrower_write_guard = borrower_gate.try_write().map_err(|_| {
                mj_core::refusal::Refusal::precondition(
                    "Cannot fix suspend blockers while a sub-agent is starting on this workspace.",
                )
            })?;
            // Sync durable registrations committed just before we took the
            // write guard (including reviewer children registered directly in
            // the controller store) before enumerating active borrowers.
            runtime.reload_controller().await?;
            // Foreground admissions stay alive across remediation so a borrower
            // cannot unpark or start a turn underneath the checkout edit.
            let mut admissions = vec![admission];
            let mut leases = Vec::new();
            let parent_record = runtime.session_record(&session_id);
            // One owner key decides both the gate above and the fence set:
            // the workspace owner. Repairing a session that borrows its
            // parent's checkout fences the owner and every sibling as well.
            let (workspace_owner_id, borrower_ids) = {
                let owner = runtime.owner();
                let state = &owner.controller().state;
                let workspace_owner_id = state
                    .workspace_owner(&session_id)
                    .map(|record| record.id.clone())
                    .map_err(|_| mj_core::refusal::Refusal::precondition("unknown session"))?;
                let durable = mj_core::state::borrow_machine::WorkspaceDurable::of_owner(
                    state,
                    &workspace_owner_id,
                    &workspace_owner_id,
                    usize::MAX,
                );
                drop(owner);
                let mut ids = mj_core::state::borrow_machine::borrowers_to_fence(&durable);
                if workspace_owner_id != session_id {
                    ids.insert(0, workspace_owner_id.clone());
                }
                ids.retain(|id| id != &session_id);
                (workspace_owner_id, ids)
            };
            let mut batch = vec![(session_id.clone(), parent_record, admissions[0].clone(), true)];
            for borrower_id in borrower_ids {
                let borrower_admission = match runtime.session_gate.try_enter_foreground(
                    &borrower_id,
                    "resolve suspend blockers",
                    mj_controller::recovery_gate::LifecycleOrigin::Person,
                ) {
                    Ok(admission) => admission,
                    Err(error) => {
                        let record = runtime.session_record(&borrower_id);
                        let label = record
                            .as_ref()
                            .map(|record| record.title.as_str())
                            .unwrap_or(borrower_id.as_str());
                        return Err(mj_core::refusal::Refusal::precondition(format!(
                            "Cannot fix suspend blockers while sub-agent {label} ({borrower_id}) is busy: {}",
                            error.holders.join(", ")
                        ))
                        .into());
                    }
                };
                // Read borrower state only after holding its foreground admission
                // so concurrent lifecycle transitions cannot race with the check.
                let record = runtime.session_record(&borrower_id);
                admissions.push(borrower_admission.clone());
                // The workspace owner keeps the refusal text of the session
                // being repaired; the others are sub-agents.
                let is_owner = borrower_id == workspace_owner_id;
                batch.push((borrower_id, record, borrower_admission, is_owner));
            }
            // Acquire the parent and all active borrower idle barriers
            // concurrently so slow control connections do not multiply wait time.
            let results = futures::future::join_all(batch.into_iter().map(
                |(target_id, record, target_admission, is_parent)| {
                    let runtime = Arc::clone(&runtime);
                    async move {
                        acquire_suspend_blocker_lease(
                            &runtime,
                            &target_id,
                            record.as_ref(),
                            target_admission,
                            is_parent,
                        )
                        .await
                    }
                },
            ))
            .await;
            let mut first_error = None;
            for result in results {
                match result {
                    Ok(Some(lease)) => leases.push(lease),
                    Ok(None) => {}
                    Err(error) if first_error.is_none() => first_error = Some(error),
                    Err(_) => {}
                }
            }
            if let Some(error) = first_error {
                release_idle_workspace_leases(leases).await.context(
                    "could not release worker idle barriers after refusing suspend-blocker remediation",
                )?;
                return Err(error);
            }
            let probe_session_id = session_id.clone();
            // Bound the remediation probe to 60s (matching ForceDestroy's
            // daemon-handoff admission bound in AGENTS.md) so a stalled target
            // cannot hold daemon replacement or the worker barrier open.
            let response = super::terminal_operations::process_probe(
                Some(Duration::from_secs(60)),
                move |executor| {
                    Controller::load()?.resolve_suspend_blockers(&probe_session_id, executor)
                },
            )
            .await;
            release_idle_workspace_leases(leases).await.context(
                "blocker remediation finished, but the worker idle barrier could not be released",
            )?;
            drop(admissions);
            let mut response = response?;
            let current = runtime.runtime_publication()?;
            response.preflight.interrupting = current
                .verdicts
                .get(&response.preflight.session_id)
                .is_some_and(|verdict| verdict.active_work);
            response.preflight.children_not_handed_back =
                super::verdicts::unfinished_suspend_children(
                    &current,
                    &response.preflight.session_id,
                );
            Ok(response)
        })
        .await
        .context("resolve suspend blockers task panicked")?
    }
    pub async fn suspend_preflight(
        self: &Arc<Self>,
        session_id: String,
        dry_run: bool,
        without_checkpoint: bool,
        history_only: bool,
    ) -> Result<mj_core::suspend_consent::SuspendPreflight> {
        let runtime = Arc::clone(self);
        super::terminal_operations::process_probe(None, move |executor| {
            let mut preflight = Controller::load()?.suspend_preflight(
                &session_id,
                dry_run,
                without_checkpoint,
                history_only,
                executor,
            )?;
            // Git inventory can take time. Read current work from the same
            // verdicts the dashboard uses when the preflight is ready.
            let current = runtime.runtime_publication()?;
            preflight.interrupting = current
                .verdicts
                .get(&session_id)
                .is_some_and(|verdict| verdict.active_work);
            preflight.children_not_handed_back =
                super::verdicts::unfinished_suspend_children(&current, &session_id);
            Ok(preflight)
        })
        .await
    }

    #[allow(clippy::too_many_arguments)] // The commit control arbitrates the parked borrower transition.
    pub(super) async fn persist_suspension_intent(
        self: &Arc<Self>,
        session_id: &str,
        consent: Option<&mj_core::suspend_consent::SuspendConsent>,
        accepted_origins: std::collections::BTreeMap<
            String,
            mj_core::relay::protocol::AcceptedOrigin,
        >,
        require_idle_queues: bool,
        resume_with_parent: Option<bool>,
        close_kind: mj_core::state::move_machine::CloseKind,
        commit: Option<&LifecycleControl>,
    ) -> Result<SessionRecord> {
        let consent = consent.cloned();
        let commit = commit.cloned();
        let previous = blocking({
            let session_id = session_id.to_owned();
            move || {
                ensure!(
                    !mj_controller::controller::move_session::move_has_pending_queue(&session_id),
                    "Move queue admission is incomplete; retry Move on the same destination before suspending"
                );
                let controller = Controller::load()?;
                let record = controller.state.sessions.get(&session_id)
                    .with_context(|| format!("unknown session {session_id}"))?;
                let ready_move = mj_controller::controller::move_session::move_destination_before_close(record)?;
                mj_controller::database::save_suspension_intent_with_origins_with_commit(
                    record, ready_move.as_ref(), consent.as_ref(), accepted_origins,
                    require_idle_queues, resume_with_parent, close_kind,
                    move || if let Some(control) = &commit { Self::commit_close(control) } else { Ok(()) },
                )
            }
        })
        .await?;
        self.reload_controller().await?;
        self.publish_revision();
        Ok(previous)
    }

    pub async fn suspend_session(self: &Arc<Self>, session_id: String) -> Result<()> {
        self.suspend_session_with_consent(
            session_id,
            mj_core::suspend_consent::SuspendConsent::default(),
        )
        .await
    }

    pub async fn suspend_session_with_consent(
        self: &Arc<Self>,
        session_id: String,
        consent: mj_core::suspend_consent::SuspendConsent,
    ) -> Result<()> {
        let started = self.start_suspend_session(session_id, consent).await?;
        Self::wait_lifecycle_result(started.result).await?;
        Ok(())
    }

    pub(super) async fn start_suspend_session(
        self: &Arc<Self>,
        session_id: String,
        consent: mj_core::suspend_consent::SuspendConsent,
    ) -> Result<StartedLifecycle> {
        self.start_suspend_session_controlled(session_id, consent, LifecycleControl::default())
            .await
    }

    pub(crate) async fn start_suspend_session_controlled(
        self: &Arc<Self>,
        session_id: String,
        consent: mj_core::suspend_consent::SuspendConsent,
        control: LifecycleControl,
    ) -> Result<StartedLifecycle> {
        consent.validate()?;
        self.start_suspend_session_origin(
            session_id,
            consent,
            control,
            SuspendInvocation::Standalone,
        )
        .await
    }

    pub(super) async fn recover_suspension(self: &Arc<Self>, session_id: String) -> Result<()> {
        let id = session_id.clone();
        let consent = blocking(move || mj_controller::database::load_closing_consent(&id))
            .await?
            .unwrap_or_default();
        let started = self
            .start_suspend_session_origin(
                session_id,
                consent,
                LifecycleControl::default(),
                SuspendInvocation::Recovery,
            )
            .await?;
        Self::wait_lifecycle_result(started.result).await?;
        Ok(())
    }

    pub(super) async fn suspend_workspace_member(
        self: &Arc<Self>,
        session_id: String,
    ) -> Result<()> {
        let started = self
            .start_suspend_session_origin(
                session_id,
                Default::default(),
                LifecycleControl::default(),
                SuspendInvocation::Workspace,
            )
            .await?;
        Self::wait_lifecycle_result(started.result).await?;
        Ok(())
    }

    pub(super) fn start_suspend_session_origin(
        self: &Arc<Self>,
        session_id: String,
        consent: mj_core::suspend_consent::SuspendConsent,
        control: LifecycleControl,
        invocation: SuspendInvocation,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<StartedLifecycle>> + Send + '_>>
    {
        Box::pin(async move {
            let origin = if invocation == SuspendInvocation::Recovery {
                super::lifecycle::LifecycleOrigin::Automatic
            } else {
                super::lifecycle::LifecycleOrigin::Person
            };
            ensure!(
                !control.cancelled.load(Ordering::Acquire),
                "phone action cancelled"
            );
            let key = if matches!(
                invocation,
                SuspendInvocation::Parent | SuspendInvocation::PermanentClose
            ) {
                serde_json::to_string(&(&consent, invocation))?
            } else {
                serde_json::to_string(&consent)?
            };
            let (accepted, acceptance) = tokio::sync::watch::channel(None);
            let start = super::lifecycle::LifecycleStart {
                origin,
                ..super::lifecycle::LifecycleStart::request(key, None, Some(control.clone()))
            };
            let recovery_permanent = if invocation == SuspendInvocation::Recovery {
                let id = session_id.clone();
                let snapshot =
                    blocking(move || mj_controller::database::actor_submission_check(&id, None))
                        .await?;
                snapshot.close_kind == Some(mj_core::state::move_machine::CloseKind::Close)
                    || (snapshot.close_kind.is_none()
                        && snapshot.is_subagent
                        && !snapshot.resume_with_parent)
            } else {
                false
            };
            let work = move |state: Arc<Self>,
                             session_id: String,
                             _,
                             session_admission: mj_controller::recovery_gate::SessionAdmission| async move {
                    let result = async {
                        let mut accepted_origins = if invocation == SuspendInvocation::Recovery {
                            let id = session_id.clone();
                            blocking(move || mj_controller::database::load_closing_accepted_origins(&id)).await?
                        } else {
                            std::collections::BTreeMap::new()
                        };
                        let mut controller = blocking(Controller::load).await?;
                        controller.state.sessions.get(&session_id).context("unknown session")?;
                        // Before any admission or worker probe, whose answers would
                        // read as transient: a Windows target cannot suspend at all.
                        controller.ensure_supported_on_windows_target(&session_id, None, "suspend")?;
                        let owns_environment = controller.state.owns_environment(&session_id).context("session has no environment binding")?;
                        let is_subagent = controller.state.subagents.contains_key(&session_id);
                        if invocation == SuspendInvocation::Parent
                            && !controller.state.can_suspend_owned_child(&session_id)
                        {
                            accepted.send_replace(Some(Ok(())));
                            return Ok(DaemonLifecycleResult::Done);
                        }
                        if controller.state.sessions.get(&session_id).is_some_and(|session| session.state == SessionState::Error) {
                            let id = session_id.clone();
                            let operation = blocking(move || mj_controller::database::load_move_operation(&id)).await?;
                            if operation.as_ref().is_some_and(mj_controller::controller::move_session::is_unsealed_cancelled_move) {
                                let executor = DaemonStageReportingExecutor::new(control.executor(), state.clone(), session_id.clone());
                                executor.begin_resumable_work()?;
                                let preflight = Box::pin(controller.settle_superseded_move_for_close(
                                    &session_admission, &session_id, &executor, &state.session_manager,
                                    None, if invocation == SuspendInvocation::PermanentClose || (is_subagent && invocation == SuspendInvocation::Standalone) { mj_controller::controller::lifecycle::SuspendSettlement::PermanentClose } else { mj_controller::controller::lifecycle::SuspendSettlement::Suspend },
                                )).await;
                                executor.end_resumable_work("preflight cancelled Move before close")?;
                                preflight?;
                            }
                        }
                        let record = controller
                            .state
                            .sessions
                            .get(&session_id)
                            .context("unknown session")?;
                        // Closing durably records admission; recovery finishes teardown without
                        // re-running fresh idle admission.
                        let fresh_admission = !consent.interrupt
                            && invocation != SuspendInvocation::Recovery
                            && !matches!(record.state, SessionState::Closing | SessionState::Stopped);
                        let mut held_reservation = None;
                        if fresh_admission {
                            if state.has_pending_startup_work(&session_id).await? {
                                return Err(mj_core::refusal::Refusal::precondition("cannot suspend: session has queued startup prompts; retry later or pass --interrupt").into());
                            }
                            let id = session_id.clone();
                            if blocking(move || mj_controller::database::session_has_undelivered_mailbox_events(&id)).await? {
                                return Err(mj_core::refusal::Refusal::precondition("cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt").into());
                            }
                            let needs_worker = record.target.is_some() && matches!(record.state, SessionState::Running | SessionState::Disconnected | SessionState::Checkpointing | SessionState::Error);
                            if needs_worker {
                                match mj_controller::controller::checkpoint::reserve_suspend_idle(&session_admission, &state.session_manager, &session_id, matches!(record.state, SessionState::Disconnected | SessionState::Error)).await {
                                    Ok(reservation) => held_reservation = Some(reservation),
                                    Err(error) => {
                                        let confirmed_dead = if mj_controller::session_manager::worker_connect_needs_restart(&error) || error.downcast_ref::<mj_controller::controller::checkpoint::SuspendActorUnavailable>().is_some() {
                                            let executor = DaemonStageReportingExecutor::new(control.executor(), state.clone(), session_id.clone());
                                            executor.begin_resumable_work()?;
                                            let result = mj_core::runtime::off_async_worker(|| controller.suspend_worker_confirmed_dead(&session_id, &executor));
                                            executor.end_resumable_work("check suspend worker liveness")?;
                                            match result {
                                                Ok(dead) => dead,
                                                Err(_) if !executor.cancellation_requested() => false,
                                                Err(probe_error) => return Err(probe_error),
                                            }
                                        } else { false };
                                        if !confirmed_dead { return Err(error); }
                                    }
                                }
                            }
                            if held_reservation.is_some() {
                                #[cfg(all(test, unix))]
                                super::tests::suspend_reservation_test_hook().await;
                                if state.has_pending_startup_work(&session_id).await? {
                                    return Err(mj_core::refusal::Refusal::precondition("cannot suspend: session has queued startup prompts; retry later or pass --interrupt").into());
                                }
                                let id = session_id.clone();
                                if blocking(move || mj_controller::database::session_has_undelivered_mailbox_events(&id)).await? {
                                    return Err(mj_core::refusal::Refusal::precondition("cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt").into());
                                }
                            }
                        }
                        let record = controller.state.sessions.get(&session_id).context("unknown session")?;
                        if origin == super::lifecycle::LifecycleOrigin::Person
                            && !consent.without_checkpoint
                            && !consent.history_only
                        {
                            if owns_environment
                                && record.target.is_some()
                                && matches!(
                                    record.state,
                                    SessionState::Running
                                        | SessionState::Disconnected
                                        | SessionState::Checkpointing
                                        | SessionState::Parked
                                )
                            {
                                let executor = DaemonStageReportingExecutor::new(
                                    control.executor(),
                                    state.clone(),
                                    session_id.clone(),
                                );
                                // Both the inventory and the acceptance record
                                // read and write the target, so both run with
                                // admission yielded: a handoff must not wait on a
                                // stalled target. The record is written whole or
                                // not at all, so a person's cancel must not cut it
                                // short (shutdown-only view); shutdown still does,
                                // and the next daemon recovers a leftover record.
                                executor.begin_resumable_work()?;
                                let accepted = controller
                                    .preflight_origin_delta_suspension(
                                        &session_id,
                                        &consent,
                                        &executor,
                                    );
                                executor.end_resumable_work("accept managed clone suspend")?;
                                accepted_origins = accepted?;
                            }
                        } else if consent.without_checkpoint && !consent.confirm_no_checkpoint {
                            let sid = session_id.clone();
                            let executor = DaemonStageReportingExecutor::new(
                                control.executor(),
                                state.clone(),
                                session_id.clone(),
                            );
                            let sync_exclusion = state.session_manager.hold_live_sync(&sid).await?;
                            blocking(move || {
                                let controller = Controller::load()?;
                                controller.ensure_without_checkpoint_allowed(&sid, false, &executor, &sync_exclusion)
                            })
                            .await?;
                        }
                        #[cfg(all(test, unix))]
                        super::tests::suspend_before_enqueue_test_hook().await;
                        let _startup_enqueue = state.startup_enqueue.lock().await;
                        if fresh_admission
                            && state.has_pending_startup_work(&session_id).await? {
                            return Err(mj_core::refusal::Refusal::precondition("cannot suspend: session has queued startup prompts; retry later or pass --interrupt").into());
                        }
                        if fresh_admission {
                            let id = session_id.clone();
                            if blocking(move || mj_controller::database::session_has_undelivered_mailbox_events(&id)).await? {
                                return Err(mj_core::refusal::Refusal::precondition("cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt").into());
                            }
                        }
                        let resume_with_parent = if invocation == SuspendInvocation::Parent {
                            Some(true)
                        } else if invocation == SuspendInvocation::PermanentClose || (is_subagent && invocation == SuspendInvocation::Standalone) {
                            Some(false)
                        } else {
                            None
                        };
                        if fresh_admission && let Some(reservation) = &mut held_reservation {
                            reservation.confirm_idle().await?;
                        }
                        let close_kind = if invocation == SuspendInvocation::Recovery {
                            let id = session_id.clone();
                            let snapshot = blocking(move || mj_controller::database::actor_submission_check(&id, None)).await?;
                            snapshot.close_kind.unwrap_or(if snapshot.is_subagent && !snapshot.resume_with_parent {
                                mj_core::state::move_machine::CloseKind::Close
                            } else {
                                mj_core::state::move_machine::CloseKind::Suspend
                            })
                        } else if resume_with_parent == Some(false) {
                            mj_core::state::move_machine::CloseKind::Close
                        } else {
                            mj_core::state::move_machine::CloseKind::Suspend
                        };
                        let accepted_record = state
                            .persist_suspension_intent(&session_id, Some(&consent), accepted_origins, fresh_admission, resume_with_parent, close_kind, Some(&control))
                            .await?;
                        let permanent_close_hold = (close_kind == mj_core::state::move_machine::CloseKind::Close)
                            .then(|| state.session_gate.acquire_close_kind(&session_id, close_kind));
                        if permanent_close_hold.is_some() {
                            state.publish_revision();
                        }
                        drop(_startup_enqueue);
                        #[cfg(all(test, unix))]
                        super::tests::suspend_after_closing_test_hook().await;
                        if origin == super::lifecycle::LifecycleOrigin::Person
                            && !consent.without_checkpoint && !consent.history_only
                            && owns_environment && accepted_record.target.is_some()
                            && matches!(accepted_record.state, SessionState::Running | SessionState::Disconnected | SessionState::Checkpointing | SessionState::Parked)
                        {
                            let executor = DaemonStageReportingExecutor::new(control.executor(), state.clone(), session_id.clone());
                            // The accepted origins must survive a crash after the
                            // target records ACCEPTED, so the durable row comes first.
                            let recorded = match executor.begin_resumable_work() {
                                Err(error) => Err(error),
                                Ok(()) => {
                                    let recorded = mj_core::runtime::off_async_worker(|| controller.record_origin_delta_suspend_acceptance(&session_id, &executor.shutdown_only()));
                                    executor.end_resumable_work("record managed clone suspend acceptance").and(recorded)
                                }
                            };
                            if let Err(error) = recorded {
                                if !executor.shutdown_interrupted() {
                                    let cleared = match executor.begin_resumable_work() {
                                        Err(error) => Err(error),
                                        Ok(()) => {
                                            let cleared = mj_core::runtime::off_async_worker(|| controller.clear_origin_delta_suspend_acceptance(&session_id, &executor.shutdown_only()));
                                            executor.end_resumable_work("clear failed suspend acceptance").and(cleared)
                                        }
                                    };
                                    if let Err(cleanup) = cleared {
                                        return Err(error.context(format!("failed to clear target Suspend acceptance; session remains Closing: {cleanup:#}")));
                                    }
                                    if executor.shutdown_interrupted() {
                                        return Err(error);
                                    }
                                    let previous = accepted_record.clone();
                                    let rollback = blocking(move || mj_controller::database::rollback_suspension_acceptance(&previous, invocation == SuspendInvocation::Parent)).await;
                                    if let Err(rollback) = rollback {
                                        return Err(error.context(format!("failed to restore session after Suspend acceptance failed: {rollback:#}")));
                                    }
                                    state.reload_controller().await?;
                                    drop(permanent_close_hold);
                                    state.publish_revision();
                                }
                                return Err(error);
                            }
                        }
                        accepted.send_replace(Some(Ok(())));
                        #[cfg(all(test, unix))]
                        super::tests::suspend_after_acceptance_test_hook().await;
                        let outcome = Box::pin(state.suspend_admitted(
                            &session_admission,
                            session_id.clone(),
                            control.clone(),
                            consent,
                            Some(accepted_record),
                            matches!(invocation, SuspendInvocation::Standalone | SuspendInvocation::PermanentClose | SuspendInvocation::Recovery),
                            held_reservation,
                            close_kind,
                        ))
                        .await;
                        if invocation == SuspendInvocation::Parent {
                            let id = session_id.clone();
                            let stopped = blocking(move || {
                                Ok(mj_controller::database::read_durable_session_record(&id)?
                                    .is_some_and(|record| record.state == SessionState::Stopped))
                            })
                            .await
                            .unwrap_or(false);
                            if !stopped {
                                let id = session_id.clone();
                                let _ = blocking(move || {
                                    mj_controller::database::set_subagent_resume_with_parent(
                                        &id, false,
                                    )
                                })
                                .await;
                            }
                        }
                        outcome
                    }
                    .await;
                    if result.is_err() {
                        state
                            .tell_live_parent_about_stopped_subagents(&session_id)
                            .await;
                    }
                    result
                };
            let permanent_close = recovery_permanent
                || invocation == SuspendInvocation::PermanentClose
                || (invocation == SuspendInvocation::Standalone
                    && self
                        .owner()
                        .controller()
                        .state
                        .subagents
                        .contains_key(&session_id));
            if permanent_close {
                self.admit_permanent_close_lifecycle(
                    session_id,
                    LifecycleKind::Suspend,
                    start,
                    Some(acceptance),
                    false,
                    work,
                )
                .await
            } else {
                self.admit_prepared_lifecycle(
                    session_id,
                    LifecycleKind::Suspend,
                    start,
                    Some(acceptance),
                    work,
                )
                .await
            }
        })
    }

    /// Stop every active Mjolnir sub-agent of a parent whose suspend or
    /// discard is about to close it, so only the parent is checkpointed.
    ///
    /// A close calls this after the parent's checkpoint is verified and
    /// recorded, and before the parent's relay is sealed: the children do not
    /// have to stop for the checkpoint, and a close that fails at its
    /// checkpoint (a full disk, an archive directory it cannot write, a dirty
    /// submodule) then leaves them running, with nothing to tell anyone.
    ///
    /// A child's durable output is the report it hands back, so a child is
    /// stopped and removed the way a destroy removes one, with no checkpoint
    /// of its own; sub-agents are excluded from SessionWiki. The children are
    /// listed on the parent's record before any
    /// of them is stopped, so the parent's model can be told about them when
    /// the parent resumes, or at once when the close fails after this and
    /// leaves the parent live.
    ///
    /// Every child must be stopped before the parent can retire shared files.
    /// A failed stop leaves its logical and physical ownership available for retry.
    pub(super) async fn stop_borrowed_workers(
        self: &Arc<Self>,
        parent_session_id: &str,
    ) -> Result<()> {
        // The probes only observe. The daemon's in-memory view says whom to
        // probe; whether a child is still waiting on processes it started is
        // the worker's to say.
        let children = self
            .owner()
            .controller()
            .state
            .active_borrowers(parent_session_id);
        let mut liveness = std::collections::BTreeMap::new();
        for child_id in &children {
            liveness.insert(child_id.clone(), self.work_liveness(child_id).await);
        }
        let (stopped, children) = blocking({
            let parent_session_id = parent_session_id.to_owned();
            move || {
                // One durable view, loaded after the probes, decides both whom
                // this stops and whom the parent's notice names; liveness is
                // looked up in the probe map and is Unknown for a child that
                // was not probed. A child registered during the probes is
                // stopped and named; one that stopped itself is neither.
                let controller = Controller::load()?;
                let peers =
                    mj_controller::database::bound_environment_member_ids(&parent_session_id)?;
                let liveness_of = |child_id: &str| {
                    liveness
                        .get(child_id)
                        .cloned()
                        .unwrap_or(mj_core::subagent::Liveness::Unknown)
                };
                let mut stopped = controller
                    .state
                    .active_borrowers(&parent_session_id)
                    .iter()
                    // A supported borrower under a retired parent has no
                    // typed relation. The durable walk below finds its parent
                    // and StopSubagent recurses to the borrower.
                    .filter(|id| peers.contains(id) && controller.state.subagents.contains_key(*id))
                    .map(|child_id| {
                        mj_controller::controller::stopped_subagent(
                            &controller.state,
                            child_id,
                            &liveness_of(child_id),
                        )
                    })
                    .collect::<Result<Vec<_>>>()?;
                let mut parents: BTreeMap<_, _> = stopped
                    .iter()
                    .map(|child| {
                        let id = &child.child_session_id;
                        (
                            id.clone(),
                            controller.state.subagents[id].parent_session_id.clone(),
                        )
                    })
                    .collect();
                let mut oracles: BTreeSet<String> = stopped
                    .iter()
                    .filter(|child| {
                        controller
                            .state
                            .subagents
                            .get(&child.child_session_id)
                            .is_some_and(|relation| {
                                relation.kind == mj_core::subagent::SubagentKind::Oracle
                            })
                    })
                    .map(|child| child.child_session_id.clone())
                    .collect();
                // Retired workers still have durable bindings and relations,
                // even though they have no typed record for the parent notice.
                // A child registered since the snapshot has a live record and
                // is named in the notice like the others.
                let mut frontier = vec![parent_session_id.clone()];
                let mut seen = BTreeSet::from([parent_session_id.clone()]);
                while let Some(current) = frontier.pop() {
                    for relation in mj_controller::database::list_subagents_among(&current, &peers)?
                    {
                        let child_id = relation.child_session_id.clone();
                        if !seen.insert(child_id.clone()) {
                            continue;
                        }
                        if !controller.state.sessions.contains_key(&child_id) {
                            parents.insert(child_id.clone(), current.clone());
                            if let Some(record) =
                                mj_controller::database::read_durable_session_record(&child_id)?
                                && record.state.is_active()
                            {
                                if relation.kind == mj_core::subagent::SubagentKind::Oracle {
                                    oracles.insert(child_id.clone());
                                }
                                stopped.push(mj_controller::controller::stopped_subagent_titled(
                                    &child_id,
                                    record.message_name(),
                                    &liveness_of(&child_id),
                                )?);
                            }
                        }
                        frontier.push(child_id);
                    }
                }
                // The primary hears that its oracle was stopped, but never its
                // session ID or prompt: the oracle is listed by a fixed entry.
                let mut announced: Vec<_> = stopped
                    .iter()
                    .filter(|child| !oracles.contains(&child.child_session_id))
                    .cloned()
                    .collect();
                if !oracles.is_empty() {
                    announced.push(mj_core::subagent::StoppedSubagent::oracle());
                }
                if !announced.is_empty() {
                    mj_controller::database::record_stopped_subagents(
                        &parent_session_id,
                        &announced,
                    )?;
                }
                let children: Vec<_> = parents
                    .iter()
                    .filter(|(_, parent)| !parents.contains_key(*parent))
                    .map(|(id, _)| id.clone())
                    .collect();
                Ok((stopped, children))
            }
        })
        .await
        .context("list the sub-agents this suspend stops")?;
        if children.is_empty() {
            return Ok(());
        }
        let not_handed_back = stopped.iter().filter(|child| !child.handed_back).count();
        tracing::info!(
            session_id = %parent_session_id,
            child_roots = children.len(),
            not_handed_back,
            "stopping sub-agents before suspending their parent"
        );
        self.stop_subagents(children, LifecycleKind::StopSubagent, None)
            .await
            .context("stop sub-agents before suspending their parent")?;
        Ok(())
    }

    /// Suspend independently owned children after the parent has a verified checkpoint.
    async fn suspend_owned_children(self: &Arc<Self>, session_id: &str) -> Result<()> {
        let id = session_id.to_owned();
        let children =
            blocking(move || Ok(Controller::load()?.state.suspendable_owned_child_ids(&id)))
                .await?;
        let failures = super::close_workspace::pmap_sessions(
            children,
            |child_id| {
                let state = self.clone();
                async move {
                    let consent = mj_core::suspend_consent::SuspendConsent {
                        interrupt: true,
                        discard_untracked: mj_core::suspend_consent::UntrackedConsent::Any,
                        ..Default::default()
                    };
                    let started = state
                        .start_suspend_session_origin(
                            child_id,
                            consent,
                            LifecycleControl::default(),
                            SuspendInvocation::Parent,
                        )
                        .await?;
                    Self::wait_lifecycle_result(started.result).await?;
                    Ok(())
                }
            },
            || {},
            std::future::pending(),
        )
        .await;
        if !failures.is_empty() {
            self.push_public_notice(
                session_id,
                format!(
                    "Some child sessions could not suspend. {}",
                    failures.join("; ")
                ),
            );
        }
        Ok(())
    }

    /// [`Self::stop_borrowed_workers`] as the step a close runs once the
    /// parent's checkpoint is verified. With `commit`, the close first commits
    /// through its lifecycle control (see [`Self::commit_close`]).
    pub(super) fn stop_subagents_before_close(
        self: &Arc<Self>,
        parent_session_id: &str,
        commit: Option<LifecycleControl>,
        cascade_owned: bool,
    ) -> BeforeClose {
        let state = Arc::clone(self);
        let parent_session_id = parent_session_id.to_owned();
        Box::pin(async move {
            if let Some(control) = commit {
                Self::commit_close(&control)?;
                if cascade_owned {
                    let executor = DaemonStageReportingExecutor::new(
                        control.executor(),
                        state.clone(),
                        parent_session_id.clone(),
                    );
                    executor.begin_resumable_work()?;
                    let result = state.suspend_owned_children(&parent_session_id).await;
                    executor.end_resumable_work("continue parent suspend after children")?;
                    result?;
                }
            }
            state.stop_borrowed_workers(&parent_session_id).await
        })
    }

    /// A close's point of no return: the step before it stops sub-agents,
    /// seals the relay or tears down the target, none of which a cancel can
    /// undo. The commit and a cancel race through the operation's control and
    /// exactly one wins. When the cancel won, the close stops here and unwinds
    /// the way a close that cannot proceed past its checkpoint does: the
    /// session keeps running, with the checkpoint it just verified.
    ///
    /// A close admitted on a record already past this point started
    /// committed; a commit never reverts, so that one goes on.
    pub(super) fn commit_close(control: &LifecycleControl) -> Result<()> {
        ensure!(
            control.grant_commit() || control.is_committed(),
            "operation cancelled before the session began to stop"
        );
        Ok(())
    }

    /// Tell a parent that is still live which of its sub-agents a suspend or
    /// a discard stopped before it failed.
    ///
    /// The list otherwise waits for the parent's next resume, and a parent
    /// that never stopped may not resume for a long time; meanwhile its model
    /// would wait on children that are gone, and the person would not know
    /// why. So the relay takes the note for the parent's next prompt now, and
    /// the conversation gets the line a resume records. A parent that is not
    /// live keeps the list for its resume, and so does one whose relay
    /// refuses the note.
    pub(super) async fn tell_live_parent_about_stopped_subagents(
        self: &Arc<Self>,
        parent_session_id: &str,
    ) {
        let loaded = blocking({
            let parent_session_id = parent_session_id.to_owned();
            move || {
                let live = Controller::load()?
                    .state
                    .sessions
                    .get(&parent_session_id)
                    .is_some_and(|session| {
                        matches!(
                            session.state,
                            SessionState::Running | SessionState::Disconnected
                        )
                    });
                if !live {
                    return Ok(Vec::new());
                }
                mj_controller::database::load_stopped_subagents(&parent_session_id)
            }
        })
        .await;
        let stopped = match loaded {
            Ok(stopped) => stopped,
            Err(error) => {
                tracing::warn!(
                    session_id = %parent_session_id,
                    error = format!("{error:#}"),
                    "could not read the sub-agents a failed suspend stopped"
                );
                return;
            }
        };
        let Some(context) = mj_core::subagent::stopped_subagents_prompt_context(&stopped) else {
            return;
        };
        let delivered = async {
            let handle = self
                .session_manager
                .session(parent_session_id.to_owned())
                .await?;
            handle.install_prompt_context(context).await?;
            if let Some(text) = mj_core::subagent::stopped_subagents_notice(&stopped) {
                handle
                    .submit(
                        new_command_id("stopped-subagents")?,
                        RelayCommand::RecordNotice { text },
                    )
                    .await?;
            }
            anyhow::Ok(())
        }
        .await;
        if let Err(error) = delivered {
            tracing::warn!(
                session_id = %parent_session_id,
                error = format!("{error:#}"),
                "could not tell a live parent which sub-agents a failed suspend stopped; its next resume will"
            );
            return;
        }
        let delivered = stopped
            .into_iter()
            .map(|child| child.child_session_id)
            .collect::<Vec<_>>();
        // The relay owns the note now. Failing to forget the list only means
        // a later resume tells the model again.
        if let Err(error) = blocking({
            let parent_session_id = parent_session_id.to_owned();
            move || mj_controller::database::clear_stopped_subagents(&parent_session_id, &delivered)
        })
        .await
        {
            tracing::warn!(
                session_id = %parent_session_id,
                error = format!("{error:#}"),
                "could not clear the stopped sub-agents after telling the live parent"
            );
        }
    }

    /// Forget a sub-agent whose stop failed: its record, its relation to the
    /// parent, its conversation and its attachments. Its worker lives on the
    /// parent's target, which the parent's suspend releases next.
    pub(super) async fn wait_before_close(self: &Arc<Self>, session_id: &str) -> Result<()> {
        // Cancellation is a request: the old owner must actually finish before
        // close acquires the target, including an irreversible create commit.
        let pending = {
            let mut owner = self.owner();
            let operations = &mut owner.lifecycle;
            operations
                .get_mut(session_id)
                .filter(|operation| {
                    !matches!(
                        operation.kind,
                        LifecycleKind::Suspend | LifecycleKind::Cleanup
                    )
                })
                .map(|operation| {
                    let restart_intent = operation.restart_intent.clone();
                    if operation.origin == super::lifecycle::LifecycleOrigin::Automatic
                        && !operation.control.is_committed()
                    {
                        operation.request_cancel(session_id, "close superseded automatic work");
                    }
                    (restart_intent, operation.result.clone())
                })
        };
        if let Some((restart_intent, pending)) = pending {
            if let Err(error) = Self::wait_lifecycle_result(pending.clone()).await {
                tracing::debug!(%session_id, %error, "previous lifecycle ended before close");
            }
            if let Some(operation_id) = restart_intent {
                // The old task has stopped. Release its exact intent,
                // including one retained by an already failed Restart.
                self.release_restart_intent(session_id, &operation_id)
                    .await?;
            }
            self.remove_completed_lifecycle(&pending);
        }

        Ok(())
    }

    pub(crate) async fn close_orchestrator(
        self: &Arc<Self>,
        session_id: String,
    ) -> Result<serde_json::Value> {
        let before = blocking({
            let session_id = session_id.clone();
            move || {
                mj_controller::database::read_durable_session_record(&session_id)?
                    .context("unknown orchestrator")
            }
        })
        .await?;
        let consent = mj_core::suspend_consent::SuspendConsent {
            interrupt: true,
            discard_untracked: mj_core::suspend_consent::UntrackedConsent::Any,
            ..Default::default()
        };
        let started = self
            .start_suspend_session_origin(
                session_id.clone(),
                consent,
                LifecycleControl::default(),
                SuspendInvocation::PermanentClose,
            )
            .await?;
        let result = Self::wait_lifecycle_result(started.result).await?;
        let deferred = matches!(result, DaemonLifecycleResult::DeferredCleanup);
        let after = blocking({
            let session_id = session_id.clone();
            move || {
                mj_controller::database::read_durable_session_record(&session_id)?
                    .context("closed orchestrator disappeared")
            }
        })
        .await?;
        let dropped_untracked = if let Some(checkpoint) = after.checkpoint
            && before.checkpoint.as_ref() != Some(&checkpoint)
        {
            blocking(move || {
                let manifest =
                    mj_checkpoint::archive::read_checkpoint_manifest(&checkpoint.archive_path)?;
                let prefix = mj_checkpoint::snapshot::DROPPED_UNTRACKED_NOTICE_PREFIX;
                let dropped = manifest
                    .repositories
                    .into_iter()
                    .filter_map(|repo| {
                        let metadata = repo.metadata;
                        let notice = metadata
                            .origin_delta?
                            .notices
                            .into_iter()
                            .find(|notice| notice.starts_with(prefix))?;
                        Some(format!("{}: {notice}", metadata.id))
                    })
                    .collect::<Vec<_>>();
                Ok(dropped)
            })
            .await?
        } else {
            Vec::new()
        };
        let mut response = serde_json::json!({
            "child_session_id": session_id,
            "closed": !deferred && after.state == SessionState::Stopped,
            "status": if deferred { "cleanup_pending" } else if before.state == SessionState::Stopped { "already_stopped" } else { "closed" },
        });
        if !dropped_untracked.is_empty() {
            response["dropped_untracked"] = serde_json::json!(dropped_untracked);
        }
        Ok(response)
    }

    /// A parent's close request, admitted once per (parent, request) so a
    /// replay after a daemon restart joins the close already in flight
    /// instead of starting another.
    pub async fn close_subagent_request(
        self: &Arc<Self>,
        session_id: String,
        parent_session_id: String,
        request_id: String,
    ) -> Result<()> {
        let key = serde_json::to_string(&(parent_session_id, request_id))?;
        let control = LifecycleControl::default();
        let started = self
            .admit_permanent_close_lifecycle(
                session_id,
                LifecycleKind::Suspend,
                super::lifecycle::LifecycleStart::request(key, None, Some(control.clone()))
                    .automatic(),
                None,
                true,
                move |state, session_id, _cancelled, session_admission| async move {
                    ensure!(
                        !control.cancelled.load(Ordering::Acquire),
                        "operation cancelled before the session began to stop"
                    );
                    #[cfg(all(test, unix))]
                    super::tests::child_close_before_commit_test_hook().await;
                    let id = session_id.clone();
                    let commit_control = control.clone();
                    let previous = blocking(move || {
                        mj_controller::database::record_permanent_child_close_intent_with_commit(
                            &id,
                            move || Self::commit_close(&commit_control),
                        )
                    })
                    .await?;
                    #[cfg(all(test, unix))]
                    super::tests::child_close_after_commit_test_hook().await;
                    state.reload_controller().await?;
                    state.publish_revision();
                    state
                        .suspend_admitted(
                            &session_admission,
                            session_id,
                            control,
                            mj_core::suspend_consent::SuspendConsent::default(),
                            (previous.state == SessionState::Parked).then_some(previous),
                            false,
                            None,
                            mj_core::state::move_machine::CloseKind::Close,
                        )
                        .await
                },
            )
            .await?;
        let completed = started.result.clone();
        let outcome = Self::wait_lifecycle_result(started.result).await;
        self.remove_completed_lifecycle(&completed);
        outcome?;
        Ok(())
    }

    /// `control` is the operation's own: its executor reads the cancel flag
    /// it holds, and the close commits through it.
    #[allow(clippy::too_many_arguments)] // The reservation follows the existing lifecycle capabilities.
    async fn suspend_admitted(
        self: &Arc<Self>,
        session_admission: &mj_controller::recovery_gate::SessionAdmission,
        session_id: String,
        control: LifecycleControl,
        consent: mj_core::suspend_consent::SuspendConsent,
        accepted_record: Option<SessionRecord>,
        cascade_owned: bool,
        held_reservation: Option<mj_controller::controller::checkpoint::SuspendRelayReservation>,
        close_kind: mj_core::state::move_machine::CloseKind,
    ) -> Result<DaemonLifecycleResult> {
        let mut controller = mj_core::runtime::spawn_blocking(Controller::load)
            .await
            .context("load controller for daemon close task")??;
        let executor =
            DaemonStageReportingExecutor::new(control.executor(), self.clone(), session_id.clone());
        let result = self
            .suspend_with_loaded_controller_reserved(
                session_admission,
                &session_id,
                &mut controller,
                &executor,
                &consent,
                Some(&control),
                cascade_owned,
                held_reservation,
                close_kind,
            )
            .await;
        if let Err(error) = &result
            && let Some(accepted) = accepted_record
        {
            let pending = error
                .downcast_ref::<mj_controller::controller::lifecycle::LifecycleFailureReason>()
                == Some(
                    &mj_controller::controller::lifecycle::LifecycleFailureReason::SuspendPending,
                );
            let id = session_id.clone();
            let restored = blocking(move || {
                if pending {
                    return Ok(());
                }
                let Some(mut durable) = mj_controller::database::read_durable_session_record(&id)?
                else {
                    return Ok(());
                };
                if durable.state == SessionState::Closing
                    && durable.target == accepted.target
                    && durable.checkpoint == accepted.checkpoint
                {
                    durable.state = accepted.state;
                    durable.updated_at = chrono::Utc::now().to_rfc3339();
                    mj_controller::database::save_session(&durable)?;
                }
                Ok(())
            })
            .await;
            if let Err(error) = restored {
                tracing::warn!(%session_id, %error, "could not roll back accepted suspension state");
            }
        }
        result
    }

    /// `commit` is the control a daemon close commits through at its point of
    /// no return. A Restart's fallback passes none: it holds its own teardown
    /// phase for the whole stop instead.
    #[allow(clippy::too_many_arguments)] // Session ownership is an explicit capability.
    pub(super) async fn suspend_with_loaded_controller(
        self: &Arc<Self>,
        session_admission: &mj_controller::recovery_gate::SessionAdmission,
        session_id: &str,
        controller: &mut Controller,
        executor: &(impl CommandExecutor + Sync),
        consent: &mj_core::suspend_consent::SuspendConsent,
        commit: Option<&LifecycleControl>,
        cascade_owned: bool,
    ) -> Result<DaemonLifecycleResult> {
        self.suspend_with_loaded_controller_reserved(
            session_admission,
            session_id,
            controller,
            executor,
            consent,
            commit,
            cascade_owned,
            None,
            mj_core::state::move_machine::CloseKind::Suspend,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)] // The reservation follows the existing lifecycle capabilities.
    pub(super) async fn suspend_with_loaded_controller_reserved(
        self: &Arc<Self>,
        session_admission: &mj_controller::recovery_gate::SessionAdmission,
        session_id: &str,
        controller: &mut Controller,
        executor: &(impl CommandExecutor + Sync),
        consent: &mj_core::suspend_consent::SuspendConsent,
        commit: Option<&LifecycleControl>,
        cascade_owned: bool,
        held_reservation: Option<mj_controller::controller::checkpoint::SuspendRelayReservation>,
        close_kind: mj_core::state::move_machine::CloseKind,
    ) -> Result<DaemonLifecycleResult> {
        use mj_controller::controller::lifecycle::SuspendSettlement;
        let settlement = match (commit, close_kind) {
            (None, _) => SuspendSettlement::TemporaryStop,
            (Some(_), mj_core::state::move_machine::CloseKind::Close) => {
                SuspendSettlement::PermanentClose
            }
            (Some(_), _) => SuspendSettlement::Suspend,
        };
        if Box::pin(controller.settle_superseded_move_for_close(
            session_admission,
            session_id,
            executor,
            &self.session_manager,
            Some(self.stop_subagents_before_close(session_id, commit.cloned(), cascade_owned)),
            settlement,
        ))
        .await?
        {
            return Ok(DaemonLifecycleResult::Done);
        }
        let session = controller
            .state
            .sessions
            .get(session_id)
            .context("unknown session")?;
        let owns_environment = controller
            .state
            .owns_environment(session_id)
            .context("session has no environment binding")?;
        let route = close_route(session, owns_environment);
        if matches!(route, CloseRoute::Done | CloseRoute::DeferredCleanup) {
            self.stop_subagents_before_close(session_id, commit.cloned(), cascade_owned)
                .await?;
            if settlement.is_suspend_like() {
                let id = session_id.to_owned();
                blocking(move || mj_controller::database::settle_stopped_suspend(&id)).await?;
            }
            return Ok(if route == CloseRoute::DeferredCleanup {
                DaemonLifecycleResult::DeferredCleanup
            } else {
                DaemonLifecycleResult::Done
            });
        }
        let deferred = match route {
            CloseRoute::Borrower => {
                Box::pin(controller.suspend_subagent_controlled_reserved(
                    session_admission,
                    session_id,
                    executor,
                    Some(&self.session_manager),
                    Some(self.stop_subagents_before_close(
                        session_id,
                        commit.cloned(),
                        cascade_owned,
                    )),
                    held_reservation,
                    close_kind,
                ))
                .await?
            }
            // `prepare_suspension` marks a live session `Closing`,
            // so this is also the route of every live workspace-owning suspend.
            CloseRoute::RecoverInterrupted => {
                Box::pin(controller.recover_interrupted_close_managed_reserved(
                    session_admission,
                    session_id,
                    executor,
                    &self.session_manager,
                    consent,
                    Some(self.stop_subagents_before_close(
                        session_id,
                        commit.cloned(),
                        cascade_owned,
                    )),
                    settlement,
                    held_reservation,
                ))
                .await?
            }
            // Nothing to archive and no relay to latch, so this
            // close only tears down and settles. The route was
            // decided after `wait_before_close` let any live
            // create or resume finish, so a session that is still
            // genuinely provisioning is not caught here.
            CloseRoute::SettleWithoutCheckpoint => {
                let _held_reservation = held_reservation;
                // No checkpoint can fail after the sub-agents stop.
                self.stop_subagents_before_close(session_id, commit.cloned(), cascade_owned)
                    .await?;
                let sync_exclusion = self.session_manager.hold_live_sync(session_id).await?;
                let outcome = controller.stop_without_checkpoint(
                    session_id,
                    true,
                    executor,
                    settlement,
                    &sync_exclusion,
                )?;
                for warning in outcome.warnings {
                    tracing::warn!(session_id, %warning, "suspend without checkpoint warning");
                    self.push_public_notice(session_id, warning);
                }
                outcome.deferred
            }
            _ => {
                Box::pin(controller.suspend_session_managed_controlled_reserved(
                    session_admission,
                    session_id,
                    executor,
                    &self.session_manager,
                    consent,
                    Some(self.stop_subagents_before_close(
                        session_id,
                        commit.cloned(),
                        cascade_owned,
                    )),
                    settlement,
                    held_reservation,
                ))
                .await?
            }
        };
        Ok(if deferred {
            DaemonLifecycleResult::DeferredCleanup
        } else {
            DaemonLifecycleResult::Done
        })
    }

    pub(super) async fn start_deferred_cleanup(
        self: &Arc<Self>,
        session_id: String,
    ) -> Result<LifecycleWatch> {
        let result = self
            .start_automatic_lifecycle(
                session_id.clone(),
                LifecycleKind::Cleanup,
                |state, session_id, control, _session_admission| async move {
                    let mut controller = Controller::load()?;
                    let sync_exclusion = state.session_manager.hold_live_sync(&session_id).await?;
                    let executor = DaemonStageReportingExecutor::new(
                        control.executor(),
                        state,
                        session_id.clone(),
                    );
                    controller.cleanup_stopped_target_resumable(
                        &session_id,
                        &executor,
                        &sync_exclusion,
                    )?;
                    Ok(DaemonLifecycleResult::Done)
                },
            )
            .await?;
        let caller_result = result.clone();
        let channel = result.clone();
        let state = Arc::clone(self);
        mj_core::runtime::spawn(async move {
            if let Err(error) = Self::wait_lifecycle_result(result).await {
                tracing::warn!(%session_id, error = format!("{error:#}"), "deferred Podman cleanup failed");
                state.push_notice(
                    &session_id,
                    "Container storage cleanup failed; the stopped session retains its target for retry.",
                );
            }
            state.remove_completed_lifecycle(&channel);
        });
        Ok(caller_result)
    }

    /// Recovery is teardown only: never reconnect or reprovision a failed worker.
    pub(super) async fn resume_startup_cleanups(self: &Arc<Self>, immediately: bool) {
        self.resume_move_destination_cleanups(immediately).await;
        let ids = {
            let owner = self.owner();
            owner
                .controller()
                .state
                .sessions
                .values()
                .filter(|session| {
                    session.state == SessionState::StartupCleanup
                        && !owner
                            .lifecycle
                            .get(&session.id)
                            .is_some_and(|operation| operation.is_running())
                        && (immediately
                            || chrono::DateTime::parse_from_rfc3339(&session.updated_at)
                                .map(|at| {
                                    (chrono::Utc::now() - at.with_timezone(&chrono::Utc))
                                        .num_seconds()
                                        >= 30
                                })
                                .unwrap_or(true))
                })
                .map(|session| session.id.clone())
                .collect::<Vec<_>>()
        };
        for session_id in ids {
            let result = self
                .start_automatic_lifecycle(
                    session_id.clone(),
                    LifecycleKind::StartupCleanup,
                    |_state, session_id, _cancelled, _session_admission| async move {
                        blocking(move || {
                            let mut controller = Controller::load()?;
                            // The decision follows lifecycle admission, so a competing
                            // close or destroy cannot settle this snapshot under us.
                            if controller
                                .state
                                .sessions
                                .get(&session_id)
                                .is_none_or(|record| record.state != SessionState::StartupCleanup)
                            {
                                return Ok(DaemonLifecycleResult::Done);
                            }
                            let executor =
                                mj_controller::controller::failed_launch_cleanup_executor();
                            controller.cleanup_failed_startup_controlled(&session_id, &executor)?;
                            Ok(DaemonLifecycleResult::Done)
                        })
                        .await
                    },
                )
                .await;
            match result {
                Ok(result) => {
                    let state = self.clone();
                    let completed = result.clone();
                    mj_core::runtime::spawn(async move {
                        if let Err(error) = Self::wait_lifecycle_result(result).await {
                            tracing::warn!(%session_id, error=format!("{error:#}"), "failed startup cleanup remains pending; retry in 30s");
                        }
                        state.remove_completed_lifecycle(&completed);
                    });
                }
                Err(error) => {
                    tracing::debug!(%session_id, error=format!("{error:#}"), "startup cleanup admission deferred")
                }
            }
        }
    }

    pub(super) async fn resume_retained_cleanups(self: &Arc<Self>) {
        let session_ids = match blocking(|| {
            let controller = Controller::load()?;
            Ok(controller
                .state
                .sessions
                .iter()
                .filter(|(_, session)| {
                    session.state == SessionState::Stopped && session.target.is_some()
                })
                .filter(|(id, _)| !controller.deferred_cleanup_failure_unchanged(id))
                .map(|(id, _)| id.clone())
                .collect::<Vec<_>>())
        })
        .await
        {
            Ok(ids) => ids,
            Err(error) => {
                tracing::warn!(%error, "could not select retained cleanups at startup");
                return;
            }
        };
        for session_id in session_ids {
            if mj_controller::controller::move_session::move_owns_session(&session_id) {
                continue;
            }
            if self
                .owner()
                .lifecycle
                .get(&session_id)
                .is_some_and(|active| {
                    matches!(
                        active.kind,
                        LifecycleKind::Restart | LifecycleKind::UpgradeContainer
                    ) && active.is_running()
                })
            {
                continue;
            }
            if let Err(error) = self.start_deferred_cleanup(session_id.clone()).await
                && !super::actions::is_upgrade_handoff_refusal(&error)
            {
                tracing::warn!(%session_id, error = format!("{error:#}"), "could not resume deferred Podman cleanup");
                self.push_notice(
                    &session_id,
                    format!("Could not resume container storage cleanup: {error:#}"),
                );
            }
        }
    }
}
