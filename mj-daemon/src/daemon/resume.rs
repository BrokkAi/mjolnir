use super::*;

pub(super) const ARCHIVE_HANDOFF_REFUSAL: &str = "archive_handoff_yield";

impl RuntimeState {
    /// One selection for both archive execution and its reclaimable preview.
    pub(super) fn archive_selection(
        controller: &Controller,
        now: chrono::DateTime<chrono::Utc>,
        days: u32,
    ) -> Result<mj_controller::sessionwiki::ArchiveSelection> {
        let mut selection = mj_controller::sessionwiki::select_sessions_to_archive_from_state(
            &controller.state,
            now,
            days,
        )?;
        selection
            .ready
            .retain(|id| !controller.deferred_cleanup_failure_unchanged(id));
        Ok(selection)
    }
    /// Reserve the host resources a resume would create before its potentially
    /// long preflight begins. The lease lives until the daemon has published
    /// the resumed session as `Provisioning` or the lifecycle ends.
    ///
    /// A session with no size of its own, such as an imported one, is
    /// reserved the size a Move would give it, the size the controller's
    /// resume then provisions with.
    async fn reserve_resume_container_capacity(
        self: &Arc<Self>,
        request: &ResumeSessionRequest,
    ) -> Result<Option<capacity::ContainerCapacityLease>> {
        let session_id = request.session_id.clone();
        let target_template_id = request.target_template_id.clone();
        let requested_allocation = request.resource_allocation.clone();
        let allocation = blocking(move || {
            let controller = Controller::load()?;
            let session = controller
                .state
                .sessions
                .get(&session_id)
                .with_context(|| format!("unknown session {session_id:?}"))?;
            Ok(requested_allocation
                .or_else(|| session.resource_allocation.clone())
                .or_else(|| {
                    controller
                        .config
                        .targets
                        .get(&target_template_id)
                        .and_then(|target| {
                            mj_controller::controller::move_session::default_container_allocation(
                                &controller.state,
                                target,
                            )
                        })
                }))
        })
        .await?;
        self.admit_container_launch(
            &request.target_template_id,
            allocation,
            Some(&request.session_id),
            BTreeSet::new(),
            None,
        )
        .await
        .map(capacity::ContainerAdmission::into_lease)
    }

    pub(super) async fn loss_affected_worker_is_attached(&self, session_id: &str) -> Result<bool> {
        let id = session_id.to_owned();
        let workers =
            blocking(move || mj_controller::controller::environment::loss_affected_workers(&id))
                .await?;
        for worker in workers {
            if self
                .session_manager
                .find_session(worker)
                .await?
                .is_some_and(|handle| handle.view().connected)
            {
                return Ok(true);
            }
        }
        Ok(false)
    }

    /// Inspect the actor's attachment before probing a target for explicit recovery.
    pub(super) async fn inspect_disconnected_target(
        self: &Arc<Self>,
        session: &SessionRecord,
        control: Option<&LifecycleControl>,
    ) -> Result<Option<mj_controller::controller::environment::ConfirmedTargetLoss>> {
        if self
            .session_manager
            .find_session(session.id.clone())
            .await?
            .is_some_and(|handle| handle.view().connected)
        {
            return Ok(None);
        }
        if self.loss_affected_worker_is_attached(&session.id).await? {
            return Ok(None);
        }
        let id = session.id.clone();
        let executor = control.map_or_else(
            || CancellableProcessExecutor::new(Arc::new(AtomicBool::new(false))),
            LifecycleControl::executor,
        );
        let loss = blocking(move || {
            let controller = Controller::load()?;
            mj_controller::controller::environment::classify_target_loss(
                &controller,
                &id,
                &executor,
            )
        })
        .await?;
        use mj_controller::controller::environment::TargetLossClassification;
        match loss {
            TargetLossClassification::Lost(evidence) => Ok(Some(*evidence)),
            TargetLossClassification::Missing => Ok(None),
            TargetLossClassification::Reachable => {
                ensure!(
                    matches!(
                        session.state,
                        SessionState::Error | SessionState::Disconnected | SessionState::Stopped
                    ),
                    "The host is reachable but its worker is disconnected. Restore the worker connection, then run the command again"
                );
                Ok(None)
            }
        }
    }

    async fn admit_disconnected_target_loss(
        self: &Arc<Self>,
        session: &SessionRecord,
        control: &LifecycleControl,
    ) -> Result<Option<mj_controller::controller::environment::ConfirmedTargetLoss>> {
        let Some(loss) = self
            .inspect_disconnected_target(session, Some(control))
            .await?
        else {
            return Ok(None);
        };
        let session = session.clone();
        let evidence = loss.clone();
        let changed = blocking(move || {
            mj_controller::controller::environment::commit_confirmed_target_loss(
                &session, &evidence,
            )
        })
        .await?;
        self.reload_controller().await?;
        ensure!(
            matches!(changed, SessionState::Error | SessionState::Stopped),
            "The target is gone and this session has no recovery copy"
        );
        Ok(Some(loss))
    }

    /// Resume a session, and return nothing.
    ///
    /// This used to answer with the whole `MaterializedSession`. That reply
    /// travels as one JSON frame against `MAX_FRAME_BYTES`, so a session whose
    /// projection outgrew 8 MiB could not be resumed at all — it built a
    /// several-hundred-megabyte buffer and then refused to send it. The
    /// projection is already durable; a viewer reads it from the store.
    pub async fn resume_session(self: &Arc<Self>, request: ResumeSessionRequest) -> Result<()> {
        let started = self
            .start_resume_session(request, LifecycleControl::default())
            .await?;
        Self::wait_lifecycle_result(started.result).await?;
        Ok(())
    }

    /// The registration gate's read side for a session that borrows its
    /// owner's checkout, or nothing for a session that owns its environment.
    fn borrower_resume_guard(
        &self,
        session_id: &str,
    ) -> Result<Option<tokio::sync::OwnedRwLockReadGuard<()>>> {
        let borrower = self.owner().controller().state.owns_environment(session_id) == Some(false);
        if !borrower {
            return Ok(None);
        }
        let Some(gate) = self.borrower_registration_gate(session_id) else {
            return Ok(None);
        };
        gate.try_read_owned().map(Some).map_err(|_| {
            mj_core::refusal::Refusal::precondition(
                mj_core::state::borrow_machine::repair_refusal(
                    mj_core::subagent::SubagentKind::Worker,
                )
                .to_string(),
            )
            .into()
        })
    }

    pub(crate) fn start_resume_session(
        self: &Arc<Self>,
        request: ResumeSessionRequest,
        control: LifecycleControl,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<StartedLifecycle>> + Send + '_>>
    {
        self.start_resume_session_inner(request, control, false)
    }

    fn start_resume_session_inner(
        self: &Arc<Self>,
        request: ResumeSessionRequest,
        control: LifecycleControl,
        from_parent: bool,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<StartedLifecycle>> + Send + '_>>
    {
        Box::pin(async move {
            let _admission = tokio::select! {
                biased;
                () = mj_controller::recovery_gate::wait_until_cancelled(&control.cancelled) => {
                    bail!("Resume cancelled before workspace admission");
                }
                guard = self.workspace_resume_gate(&request.workspace_id).read_owned() => guard,
            };
            // Resuming a borrower attaches it to its owner's checkout, as a
            // registration does, so it takes the registration gate's read side
            // for as long as the resume runs. It is refused only while a
            // suspend-blocker repair holds the gate.
            let _borrower_guard = self.borrower_resume_guard(&request.session_id)?;
            let retry = blocking({
                let id = request.session_id.clone();
                move || mj_controller::database::read_failed_launch_record(&id)
            })
            .await?;
            if let Some(record) = retry {
                if request.workspace_id != record.workspace_id
                    || request.profile_id != record.last_profile
                    || request.target_template_id != record.target_template_id
                    || request
                        .additional_mounts
                        .as_ref()
                        .is_some_and(|mounts| *mounts != record.additional_mounts)
                    || request
                        .resource_allocation
                        .as_ref()
                        .is_some_and(|allocation| {
                            Some(allocation) != record.resource_allocation.as_ref()
                        })
                    || request.repository_preflight.is_some()
                    || request.discard_queue
                {
                    return Err(Refusal::precondition(
                    "Retry launch uses the session's stored launch request. Retry without changing its settings.",
                ).into());
                }
                return self
                    .start_failed_launch_retry(record, serde_json::to_string(&request)?, control)
                    .await;
            }
            // Refuse before any probe of the host: a Windows target has no
            // checkpoint to resume from, and a probe would only mislead.
            blocking({
                let (id, target) = (
                    request.session_id.clone(),
                    request.target_template_id.clone(),
                );
                move || {
                    mj_controller::controller::Controller::load()?
                        .ensure_supported_on_windows_target(&id, Some(&target), "resume")
                }
            })
            .await?;
            let session_id = request.session_id.clone();
            let profile_id = request.profile_id.clone();
            let target_template_id = request.target_template_id.clone();
            let admission_target_template_id = target_template_id.clone();
            let workspace_id = request.workspace_id.clone();
            let rebind_workspace_id = workspace_id.clone();
            let operation_session_id = session_id.clone();
            let key = if from_parent {
                serde_json::to_string(&(&request, from_parent))?
            } else {
                serde_json::to_string(&request)?
            };
            let (accepted, acceptance) = tokio::sync::watch::channel(None);
            let result = self
                .admit_prepared_lifecycle(
                    session_id,
                    LifecycleKind::Resume,
                    super::lifecycle::LifecycleStart::request(
                        key,
                        Some(workspace_id),
                        Some(control),
                    ),
                    Some(acceptance),
                    move |state, session_id, control, _session_admission| async move {
                        let _admission = _admission;
                        let _borrower_guard = _borrower_guard;
                        let session = blocking({
                            let session_id = session_id.clone();
                            move || {
                                mj_controller::database::read_durable_session_record(&session_id)
                            }
                        })
                        .await?;
                        if from_parent {
                            let id = session_id.clone();
                            let scheduled = blocking(move || {
                                Ok(mj_controller::database::load_subagent(&id)?
                                    .is_some_and(|child| child.resume_with_parent))
                            })
                            .await?;
                            if !scheduled
                                || session
                                    .as_ref()
                                    .is_none_or(|record| record.state != SessionState::Stopped)
                            {
                                accepted.send_replace(Some(Ok(())));
                                return Ok(DaemonLifecycleResult::Done);
                            }
                        }
                        let attached = if session.as_ref().is_some_and(|session| session.state == SessionState::Running) {
                            state.session_manager.find_session(session_id.clone()).await?
                                .is_some_and(|handle| handle.view().connected)
                        } else { false };
                        // A stopped raw checkout has no live locator. Only a
                        // mirror-backed conversion needs its retained host classified;
                        // an ordinary in-place Resume must keep its existing path.
                        let stopped_conversion = if session.as_ref().is_some_and(|session| session.state == SessionState::Stopped && session.target.is_none()) {
                            let id = session_id.clone();
                            let target = admission_target_template_id.clone();
                            blocking(move || {
                                let controller = Controller::load()?;
                                let Some(record) = controller.state.sessions.get(&id) else { return Ok(false) };
                                let checkout = controller.state.checkout(&id)?;
                                Ok(matches!(mj_controller::controller::resume_compatibility_with_checkout(
                                    record, &checkout, &controller.config, &target,
                                ), Ok(mj_controller::controller::ResumePlan::NeedsDaemonDecision)))
                            }).await?
                        } else { false };
                        let loss = if let Some(session) = session.as_ref().filter(|session| {
                            !attached && (matches!(session.state, SessionState::Running | SessionState::Disconnected | SessionState::Error)
                                && mj_controller::controller::environment::recorded_placement_is_remote(session.target.as_deref())
                                || stopped_conversion)
                        }) {
                            state.admit_disconnected_target_loss(session, &control).await?
                        } else {
                            None
                        };
                        if session.as_ref().is_some_and(|session| session.state == SessionState::Running
                            && (attached || !mj_controller::controller::environment::recorded_placement_is_remote(session.target.as_deref()))) {
                            accepted.send_replace(Some(Ok(())));
                            state.resume_owned_children(&session_id, &control).await?;
                            return Ok(DaemonLifecycleResult::Done);
                        }
                        // Suspend may have produced this stopped placement while
                        // Resume waited. The admitted owner finishes its cleanup;
                        // a second lifecycle cannot acquire this session now.
                        if session.as_ref().is_some_and(|session| {
                            session.state == SessionState::Stopped && session.target.is_some()
                        }) {
                            let sync_exclusion =
                                state.session_manager.hold_live_sync(&session_id).await?;
                            blocking({
                                let state = state.clone();
                                let session_id = session_id.clone();
                                let control = control.clone();
                                move || {
                                    let mut controller = Controller::load()?;
                                    let executor = DaemonStageReportingExecutor::new(
                                        control.executor(),
                                        state,
                                        session_id.clone(),
                                    );
                                    controller.cleanup_stopped_target(
                                        &session_id,
                                        &executor,
                                        &sync_exclusion,
                                    )
                                }
                            })
                            .await?;
                            state.reload_controller().await?;
                        }
                        let _capacity_reservation =
                            state.reserve_resume_container_capacity(&request).await?;
                        blocking({
                            let session_id = session_id.clone();
                            move || {
                                mj_controller::database::reassign_resumable_session_workspace(
                                    &session_id,
                                    &rebind_workspace_id,
                                )
                            }
                        })
                        .await?;
                        let mut controller = mj_core::runtime::spawn_blocking(Controller::load)
                            .await
                            .context("load controller for daemon resume task")??;
                        let executor = DaemonStageReportingExecutor::new(
                            control.executor(),
                            state.clone(),
                            session_id.clone(),
                        );
                        let materialized = controller
                            .resume_session_with_confirmed_loss(
                                &session_id,
                                &request.profile_id,
                                &request.target_template_id,
                                SessionResumeOptions {
                                    additional_mounts: request.additional_mounts,
                                    resource_allocation: request.resource_allocation,
                                    discard_queue: request.discard_queue,
                                },
                                request.repository_preflight,
                                loss,
                                &executor,
                                move || {
                                    accepted.send_replace(Some(Ok(())));
                                },
                            )
                            .await?;
                        // The projection stays where it was written. A viewer reads
                        // it from the store; shipping it back through the daemon
                        // reply put a whole transcript in one IPC frame.
                        let _ = materialized;
                        let resumed = session_id.clone();
                        blocking(move || {
                            let session_id = resumed;
                            if mj_controller::database::load_subagent(&session_id)?
                                .is_some_and(|relation| relation.resume_with_parent)
                            {
                                mj_controller::database::set_subagent_resume_with_parent(
                                    &session_id,
                                    false,
                                )?;
                            }
                            if let Some(mut operation) =
                                mj_controller::database::load_move_operation(&session_id)?
                                && mj_core::state::move_machine::may_retire_after_explicit_resume(&operation)
                            {
                                mj_core::state::move_machine::step(&mut operation, mj_core::state::move_machine::Event::ExplicitResumeRetired);
                                operation.updated_at = chrono::Utc::now().to_rfc3339();
                                mj_controller::database::save_move_operation(&operation)?;
                            }
                            Ok(())
                        })
                        .await?;
                        if !from_parent {
                            state.resume_owned_children(&session_id, &control).await?;
                        }
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await?;
            self.set_lifecycle_resume_destination(
                &operation_session_id,
                profile_id,
                target_template_id,
            );
            Ok(result)
        })
    }

    pub(super) async fn resume_owned_children(
        self: &Arc<Self>,
        parent_id: &str,
        control: &LifecycleControl,
    ) -> Result<()> {
        let children = blocking({
            let parent_id = parent_id.to_owned();
            move || {
                let controller = Controller::load()?;
                let state = &controller.state;
                let mut requests = std::collections::BTreeMap::new();
                for relation in mj_controller::database::list_subagents(&parent_id)? {
                    let id = relation.child_session_id;
                    if relation.resume_with_parent
                        && state.owns_environment(&id) == Some(true)
                        && state.sessions[&id].state == SessionState::Stopped
                    {
                        let record = &state.sessions[&id];
                        requests.insert(
                            id.clone(),
                            ResumeSessionRequest {
                                session_id: id,
                                workspace_id: record.workspace_id.clone(),
                                profile_id: record.last_profile.clone(),
                                target_template_id: record.target_template_id.clone(),
                                additional_mounts: None,
                                resource_allocation: None,
                                discard_queue: false,
                                repository_preflight: None,
                            },
                        );
                    }
                }
                Ok(requests)
            }
        })
        .await?;
        if children.is_empty() {
            return Ok(());
        }
        let executor = DaemonStageReportingExecutor::new(
            control.executor(),
            self.clone(),
            parent_id.to_owned(),
        );
        executor.begin_resumable_work()?;
        let failures = super::close_workspace::pmap_sessions(
            children.keys().cloned().collect(),
            |id| {
                let state = self.clone();
                let request = children[&id].clone();
                async move {
                    let started = state
                        .start_resume_session_inner(request, LifecycleControl::default(), true)
                        .await?;
                    Self::wait_lifecycle_result(started.result).await?;
                    Ok(())
                }
            },
            || {},
            std::future::pending(),
        )
        .await;
        executor.end_resumable_work("finish parent resume after children")?;
        if !failures.is_empty() {
            self.push_public_notice(
                parent_id,
                format!(
                    "Some child sessions could not resume. {}",
                    failures.join("; ")
                ),
            );
        }
        Ok(())
    }

    pub(super) async fn start_destroy_stopped_session(
        self: &Arc<Self>,
        session_id: String,
        branch: BranchDisposition,
    ) -> Result<StartedLifecycle> {
        self.start_destroy_session(
            session_id,
            branch,
            LifecycleKind::ForceDestroy,
            true,
            DestroyRequest::AwaitingReceipt,
        )
        .await
    }

    /// Discard the record of a session that ended as `Lost`: its managed
    /// target is gone, it has no checkpoint to resume from, and the only
    /// action it still offers is Destroy. Keeping it would leave a tombstone
    /// the person has to find and delete by hand.
    ///
    /// The branch stays, and so does a checkout that holds uncommitted
    /// changes: nothing here was confirmed by a person, so nothing here may
    /// discard work. A teardown that fails leaves the row where it is, with
    /// its cause, and says so.
    pub(crate) async fn discard_lost_session(self: &Arc<Self>, session_id: String) {
        let short = mj_core::state::short_id(&session_id).to_owned();
        let removed = blocking({
            let session_id = session_id.clone();
            move || {
                let controller = Controller::load()?;
                Ok(controller
                    .state
                    .sessions
                    .get(&session_id)
                    .is_some_and(|session| {
                        mj_controller::controller::environment::placement_no_longer_configured(
                            session.target.as_deref(),
                            &session.target_template_id,
                            session.machine_id.as_ref(),
                            &controller.config,
                        )
                    }))
            }
        })
        .await;
        match removed {
            Ok(false) => {}
            Ok(true) => return,
            Err(error) => {
                tracing::warn!(%session_id, %error, "could not check removed host before lost-session cleanup");
                return;
            }
        }
        match self.loss_affected_worker_is_attached(&session_id).await {
            Ok(true) => return,
            Err(error) => {
                tracing::warn!(%session_id, %error, "could not inspect worker attachment before lost-session cleanup");
                return;
            }
            Ok(false) => {}
        }
        let owned_clone = blocking({
            let session_id = session_id.clone();
            move || {
                let controller = Controller::load()?;
                if let Some(session) = controller.state.sessions.get(&session_id)
                    && mj_controller::controller::environment::placement_no_longer_configured(
                        session.target.as_deref(),
                        &session.target_template_id,
                        session.machine_id.as_ref(),
                        &controller.config,
                    )
                {
                    anyhow::bail!("host removed from configuration; keeping lost session");
                }
                let checkout = match controller.state.checkout(&session_id)? {
                    mj_core::state::Checkout::ManagedWorktree { worktree, .. }
                        if worktree.kind == mj_core::state::ManagedCheckoutKind::Clone =>
                    {
                        worktree
                    }
                    _ => return Ok(None),
                };
                if !controller.state.sessions.contains_key(&session_id) {
                    return Ok(None);
                }
                if mj_controller::controller::path_exists_on_managed_target(
                    &mj_controller::targets::ProcessExecutor,
                    &checkout.target,
                    &checkout.worktree_root,
                )? {
                    Ok(Some(checkout.worktree_root.clone()))
                } else {
                    Ok(None)
                }
            }
        })
        .await;
        match owned_clone {
            Ok(Some(path)) => {
                self.push_notice(&session_id, format!(
                    "Session {short} lost its target, but its owned clone remains at {}; keeping the record for inspection",
                    path.display(),
                ));
                return;
            }
            Err(error) => {
                tracing::warn!(%session_id, error = %format!("{error:#}"), "could not inspect owned clone before lost-session cleanup");
                return;
            }
            Ok(None) => {}
        }
        match self
            .tear_down_stopped_session(
                session_id.clone(),
                LifecycleKind::DestroyStopped,
                BranchDisposition::Keep,
                CheckoutDisposition::KeepWhenDirty,
                None,
            )
            .await
        {
            Ok(retained) => {
                let mut text = format!(
                    "Session {short} was lost because its managed target no longer exists; its record was removed."
                );
                if let Some(path) = retained {
                    text.push_str(&format!(
                        " Its checkout has uncommitted changes, so it was kept at {}.",
                        path.display()
                    ));
                }
                self.push_notice(&session_id, text);
            }
            Err(error) => {
                tracing::warn!(
                    %session_id,
                    error = format!("{error:#}"),
                    "could not discard the record of a lost session"
                );
                self.push_notice(
                    &session_id,
                    format!(
                        "Session {short} was lost, but its record could not be removed: {error:#}"
                    ),
                );
            }
        }
    }

    /// Archive every stopped session older than `older_than_days` whose
    /// conversation SessionWiki holds. Answers with how many were archived.
    ///
    /// The whole job belongs in a background task: it runs a full index sync,
    /// which walks every tool's store, and then one lifecycle per session.
    pub(crate) async fn archive_aged_sessions(
        self: &Arc<Self>,
        older_than_days: u32,
    ) -> Result<usize> {
        self.wiki()
            .sync_now(true)
            .await
            .context("sync SessionWiki before archiving stopped sessions")?;
        // A draining daemon leaves archive preparation for the next tick.
        let Ok(preparation) =
            mj_controller::upgrade::activity_unless_draining("SessionWiki archive preparation")
        else {
            tracing::debug!(
                "a daemon upgrade is waiting; the SessionWiki archive pass waits for the next daemon"
            );
            return Ok(0);
        };
        // Recheck a small bounded batch of older clone checkpoints. A remote
        // that was offline during suspension may now prove its saved refs.
        let refreshable = blocking(move || {
            let controller = Controller::load()?;
            let cutoff = chrono::Utc::now() - chrono::Duration::days(i64::from(older_than_days));
            let mut sessions = controller
                .state
                .sessions
                .values()
                .filter(|session| session.state == SessionState::Stopped)
                .filter(|session| {
                    chrono::DateTime::parse_from_rfc3339(&session.updated_at)
                        .is_ok_and(|time| time.with_timezone(&chrono::Utc) <= cutoff)
                })
                .filter(|session| {
                    session.publication.as_ref().is_none_or(|evidence| {
                        evidence.state != mj_core::state::PublicationState::Published
                            && !evidence.dirty
                            && !evidence.stashed
                    })
                })
                .filter_map(|session| {
                    let mj_core::state::Checkout::ManagedWorktree { worktree, .. } =
                        controller.state.checkout(&session.id).ok()?
                    else {
                        return None;
                    };
                    (worktree.kind == mj_core::state::ManagedCheckoutKind::Clone)
                        .then(|| (session.clone(), worktree.clone()))
                })
                .collect::<Vec<_>>();
            sessions.sort_by(|(a, _), (b, _)| {
                a.publication
                    .as_ref()
                    .map(|e| &e.checked_at)
                    .cmp(&b.publication.as_ref().map(|e| &e.checked_at))
            });
            sessions.truncate(4);
            Ok(sessions)
        })
        .await?;
        let mut checks = tokio::task::JoinSet::new();
        for (session, checkout) in refreshable {
            checks.spawn_blocking(move || {
                let assessment =
                    mj_controller::controller::publication::refresh_stopped_clone_publication_for_worktree(
                        &session, &checkout,
                    );
                (session.id, assessment)
            });
        }
        let mut refreshed = false;
        while let Some(done) = checks.join_next().await {
            let (id, assessment) = done.context("publication refresh task failed")?;
            if let Some(assessment) = assessment {
                refreshed |= blocking(move || {
                    mj_controller::database::set_publication_assessment_if_current(&id, &assessment)
                })
                .await?;
            }
        }
        if refreshed {
            self.reload_controller().await?;
            self.publish_revision();
        }
        let selection = blocking(move || {
            let controller = Controller::load()?;
            Self::archive_selection(&controller, chrono::Utc::now(), older_than_days)
        })
        .await
        .context("select the stopped sessions old enough to archive")?;
        // Each archive takes its own admission after entering the lifecycle
        // queue. The batch must not hold admission while queued behind cleanup.
        drop(preparation);
        for session_id in &selection.unindexed {
            tracing::warn!(
                %session_id,
                "The history index holds no conversation for this stopped session; keeping it"
            );
        }
        if selection.ready.is_empty() {
            return Ok(0);
        }
        let mut archived = 0;
        for session_id in selection.ready {
            let child = selection.borrowed_children.contains(&session_id);
            match self.archive_stopped_session(session_id.clone()).await {
                Ok(()) => {
                    if blocking({
                        let session_id = session_id.clone();
                        move || {
                            Ok(
                                mj_controller::database::read_durable_session_record(&session_id)?
                                    .is_some(),
                            )
                        }
                    })
                    .await?
                    {
                        continue;
                    }
                    archived += 1;
                    tracing::info!(
                        %session_id,
                        older_than_days,
                        child,
                        "archived a stopped session; top-level conversations are retained in session history"
                    );
                }
                Err(error)
                    if mj_core::refusal::Refusal::of(&error)
                        .is_some_and(|refusal| refusal.code() == Some(ARCHIVE_HANDOFF_REFUSAL)) =>
                {
                    tracing::debug!(%session_id, "archive yielded to daemon handoff");
                    break;
                }
                Err(error) => {
                    if mj_core::refusal::Refusal::of(&error).is_some() {
                        tracing::debug!(%session_id, error = %format!("{error:#}"), "archive refused");
                        continue;
                    }
                    tracing::warn!(%session_id, error = %format!("{error:#}"), "could not archive a stopped session");
                }
            }
        }
        if archived > 0 {
            // Flip the rows the job just emptied to archived.
            self.wiki().request_sync(false);
        }
        Ok(archived)
    }

    /// Destroy a stopped session the way the archive job wants: the record,
    /// the checkpoint, and the attachments go, and the session's git branch
    /// goes only when another branch already contains all of its commits.
    /// A top-level conversation stays searchable and restorable through
    /// SessionWiki; child conversations are excluded.
    pub(super) async fn archive_stopped_session(
        self: &Arc<Self>,
        session_id: String,
    ) -> Result<()> {
        self.tear_down_stopped_session(
            session_id,
            LifecycleKind::ArchiveStopped,
            BranchDisposition::DeleteIfMerged,
            CheckoutDisposition::Remove,
            None,
        )
        .await
        .map(|_| ())
    }

    /// Answers with the managed checkout the teardown kept, if it kept one.
    async fn tear_down_stopped_session(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        branch: BranchDisposition,
        checkout: CheckoutDisposition,
        loss: Option<mj_controller::controller::environment::ConfirmedTargetLoss>,
    ) -> Result<Option<PathBuf>> {
        // Preserve the root conversation before tearing down its children.
        // Children are intentionally excluded from SessionWiki.
        self.index_before_destroy(&session_id).await;
        if kind != LifecycleKind::ArchiveStopped {
            let children = blocking({
                let session_id = session_id.clone();
                move || {
                    Ok(mj_controller::database::list_subagents(&session_id)?
                        .into_iter()
                        .map(|child| child.child_session_id)
                        .collect())
                }
            })
            .await?;
            self.stop_subagents(children, LifecycleKind::StopSubagent, None)
                .await?;
        }
        let exists = blocking({
            let session_id = session_id.clone();
            move || Ok(Controller::load()?.state.sessions.contains_key(&session_id))
        })
        .await?;
        if !exists {
            return Ok(None);
        }
        // The retained path is produced inside the lifecycle task, which can
        // only answer with a `DaemonLifecycleResult`, so it comes back here.
        let retained = Arc::new(Mutex::new(None));
        self.run_lifecycle(session_id, kind, {
            let retained = retained.clone();
            move |state, session_id, control, _session_admission| async move {
                let _live_sync = state.session_manager.hold_live_sync(&session_id).await?;
                let mut controller = Controller::load()?;
                if kind == LifecycleKind::DestroyStopped {
                    let session = controller
                        .state
                        .sessions
                        .get(&session_id)
                        .context("session disappeared before lost cleanup")?;
                    ensure!(
                        !mj_controller::controller::environment::placement_no_longer_configured(
                            session.target.as_deref(),
                            &session.target_template_id,
                            session.machine_id.as_ref(),
                            &controller.config,
                        ),
                        "host removed from configuration; keeping lost session"
                    );
                }
                if let Some(loss) = loss.as_ref() {
                    ensure!(
                        !state.loss_affected_worker_is_attached(&session_id).await?,
                        "a worker on the removed placement reconnected"
                    );
                    let session = controller
                        .state
                        .sessions
                        .get(&session_id)
                        .context("session disappeared before lost cleanup")?;
                    ensure!(
                        session.state == SessionState::Lost
                            && loss.still_matches(session, &controller.config),
                        "session placement changed before lost cleanup"
                    );
                }
                if kind == LifecycleKind::ArchiveStopped
                    && !mj_controller::database::list_subagents(&session_id)?.is_empty()
                {
                    tracing::debug!(%session_id, "archive deferred until children are archived");
                    return Ok(DaemonLifecycleResult::Done);
                }
                if kind == LifecycleKind::ArchiveStopped {
                    ensure!(
                        !mj_controller::sessionwiki::archive_protects_owned_sessions(
                            &controller.state,
                            &session_id
                        )?,
                        "stopped session has an owning child to preserve"
                    );
                }
                let executor = DaemonStageReportingExecutor::new(
                    control.executor(),
                    state.clone(),
                    session_id.clone(),
                );
                // If archive won the queue before automatic cleanup, finish
                // the stopped target's checkpoint-preserving retirement
                // without holding daemon handoff admission.
                if controller
                    .state
                    .sessions
                    .get(&session_id)
                    .is_some_and(|session| {
                        session.state == SessionState::Stopped && session.target.is_some()
                    })
                {
                    mj_controller::targets::CommandExecutor::begin_resumable_work(&executor)?;
                    controller.cleanup_stopped_target_resumable(
                        &session_id,
                        &executor,
                        &_live_sync,
                    )?;
                }
                if kind == LifecycleKind::ArchiveStopped {
                    controller.guard_stopped_archive_recovery(&session_id, &executor)?;
                }
                let kept = controller.destroy_session_controlled_with_checkout_and_loss(
                    &session_id,
                    &executor,
                    branch,
                    checkout,
                    loss.as_ref(),
                )?;
                *retained.lock().unwrap_or_else(PoisonError::into_inner) = kept;
                Ok(DaemonLifecycleResult::Done)
            }
        })
        .await?;
        let kept = retained
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .clone();
        Ok(kept)
    }

    /// Preserve a top-level session before destroy so its conversation remains
    /// searchable afterwards. Child sessions are excluded from the index.
    ///
    /// Waits at most [`mj_controller::sessionwiki::DESTROY_SYNC_WAIT`] for a sync
    /// pass, then indexes the sessions on their own. A destroy is never
    /// refused for this: when the index cannot take the sessions, the log
    /// says why and the destroy goes ahead.
    pub(super) async fn index_before_destroy(self: &Arc<Self>, session_id: &str) {
        use mj_controller::sessionwiki::IndexedBeforeDestroy;
        let outcome = self
            .wiki()
            .index_before_destroy(session_id, mj_controller::sessionwiki::DESTROY_SYNC_WAIT)
            .await;
        match outcome {
            IndexedBeforeDestroy::Unavailable(reason) => tracing::info!(
                %session_id,
                reason,
                "destroying a session without indexing it in SessionWiki"
            ),
            IndexedBeforeDestroy::Failed(reason) => tracing::warn!(
                %session_id,
                %reason,
                "could not add a session to the history index before destroying it"
            ),
            outcome => tracing::debug!(
                %session_id,
                ?outcome,
                "indexed a session in SessionWiki before destroying it"
            ),
        }
    }

    /// Cancel any in-flight lifecycle for `session_id` and wait for it to
    /// finish.
    ///
    /// Force destruction is the escape hatch for a wedged operation, so it
    /// takes over rather than queueing behind one — but only after the running
    /// task has stopped, because a cancelled create or close re-persists its
    /// record as it unwinds and would otherwise resurrect the row this
    /// operation deletes. A lifecycle that ignores cancellation for longer
    /// than [`FORCE_DESTROY_PREEMPT_TIMEOUT`] is reported instead of destroyed
    /// under. A teardown, and an operation that has committed, is waited for
    /// rather than cancelled; one that has committed is never cancelled.
    #[cfg(test)]
    pub(super) async fn preempt_active_lifecycle(self: &Arc<Self>, session_id: &str) -> Result<()> {
        let preemption = {
            let mut owner = self.owner();
            owner
                .lifecycle
                .get_mut(session_id)
                .filter(|active| active.is_running())
                .map(|active| LifecyclePreemption::begin(active, session_id))
        };
        if let Some(preemption) = preemption {
            preemption.wait(self, session_id).await?;
        }
        Ok(())
    }

    /// Permanently destroy a session from any state, cancelling whatever
    /// lifecycle operation holds it first. Data loss is the caller's confirmed
    /// decision; see [`Controller::force_destroy_session`]. The session's git
    /// branch survives unless `branch` says to delete it.
    pub async fn force_destroy_session(
        self: &Arc<Self>,
        session_id: String,
        branch: BranchDisposition,
    ) -> Result<()> {
        let started = self
            .start_destroy_session(
                session_id,
                branch,
                LifecycleKind::ForceDestroy,
                true,
                DestroyRequest::Accepted,
            )
            .await?;
        Self::wait_lifecycle_result(started.result).await?;
        Ok(())
    }

    pub(super) async fn recover_destruction(self: &Arc<Self>, session_id: String) -> Result<()> {
        let started = self
            .start_destroy_session(
                session_id,
                BranchDisposition::Keep,
                LifecycleKind::ForceDestroy,
                true,
                DestroyRequest::Recovery,
            )
            .await?;
        Self::wait_lifecycle_result(started.result).await?;
        Ok(())
    }

    pub(super) async fn start_destroy_session(
        self: &Arc<Self>,
        session_id: String,
        branch: BranchDisposition,
        kind: LifecycleKind,
        index: bool,
        request: DestroyRequest,
    ) -> Result<StartedLifecycle> {
        let requested_session_id = session_id.clone();
        self.start_destroy_indexed_tree(
            session_id,
            branch,
            kind,
            requested_session_id,
            (index, request),
            None,
        )
        .await
    }

    /// Destroys one finished reviewer child the way a parent's suspend stops
    /// its sub-agents. The review host's closer owns the decision that the
    /// review is over and retries this with backoff; a child already gone is
    /// the caller's business, not an error here.
    pub(crate) async fn destroy_reviewer_child(self: &Arc<Self>, child: String) -> Result<()> {
        self.stop_subagents(vec![child], LifecycleKind::StopSubagent, None)
            .await
    }

    /// Destroy a parent's sub-agents, each with its own subtree, all at once.
    /// Each child has its own lifecycle entry, worker and record, so nothing
    /// orders them; one after another, a tree of a few hundred descendants
    /// took minutes. Every child settles before this returns, so the caller
    /// never tears down the parent under a child still stopping, and every
    /// failure is reported. `requested_session_id` names the session the user
    /// acted on, for notices; without it each child is its own request.
    pub(super) async fn stop_subagents(
        self: &Arc<Self>,
        children: Vec<String>,
        kind: LifecycleKind,
        requested_session_id: Option<&str>,
    ) -> Result<()> {
        self.stop_subagents_with_loss(children, kind, requested_session_id, None)
            .await
    }

    async fn stop_subagents_with_loss(
        self: &Arc<Self>,
        children: Vec<String>,
        kind: LifecycleKind,
        requested_session_id: Option<&str>,
        loss: Option<mj_controller::controller::environment::ConfirmedTargetLoss>,
    ) -> Result<()> {
        use futures::stream::StreamExt as _;

        // Bound fan-out to the host's logical parallelism: a tree with 1,700+
        // subagents otherwise spawns that many concurrent lifecycle threads,
        // `Controller::load()` copies and worker-stop subprocesses at once (#1640).
        let concurrency = std::thread::available_parallelism()
            .map(usize::from)
            .unwrap_or(4);
        let results = futures::stream::iter(children)
            .map(|child_id| {
                let requested =
                    requested_session_id.map_or_else(|| child_id.clone(), str::to_owned);
                let loss = loss.clone();
                async move {
                    // A sub-agent borrows its parent's worker and never owns a
                    // managed worktree, so it has no branch of its own to keep.
                    self.destroy_indexed_tree(
                        child_id.clone(),
                        BranchDisposition::Keep,
                        kind,
                        requested,
                        loss,
                    )
                    .await
                    .with_context(|| format!("stop sub-agent {child_id}"))
                }
            })
            .buffer_unordered(concurrency)
            .collect::<Vec<_>>()
            .await;
        let failures: Vec<String> = results
            .into_iter()
            .filter_map(|result| result.err().map(|error| format!("{error:#}")))
            .collect();
        ensure!(failures.is_empty(), "{}", failures.join("; "));
        Ok(())
    }

    /// [`Self::force_destroy_session`] for `session_id` and, first, its
    /// sub-agents. `kind` is `ForceDestroy`, or `StopSubagent` for a sub-agent
    /// its parent's suspend stops; its own sub-agents go the same way.
    fn destroy_indexed_tree(
        self: &Arc<Self>,
        session_id: String,
        branch: BranchDisposition,
        kind: LifecycleKind,
        requested_session_id: String,
        loss: Option<mj_controller::controller::environment::ConfirmedTargetLoss>,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<()>> + Send + '_>> {
        Box::pin(async move {
            let started = self
                .start_destroy_indexed_tree(
                    session_id,
                    branch,
                    kind,
                    requested_session_id,
                    // This child continues its parent's accepted teardown.
                    (false, DestroyRequest::Accepted),
                    loss,
                )
                .await?;
            Self::wait_lifecycle_result(started.result).await?;
            Ok(())
        })
    }

    async fn start_destroy_indexed_tree(
        self: &Arc<Self>,
        session_id: String,
        branch: BranchDisposition,
        kind: LifecycleKind,
        requested_session_id: String,
        operation: (bool, DestroyRequest),
        inherited_loss: Option<mj_controller::controller::environment::ConfirmedTargetLoss>,
    ) -> Result<StartedLifecycle> {
        let (index, request) = operation;
        let key = serde_json::to_string(&(
            kind.label(),
            matches!(branch, BranchDisposition::Delete),
            matches!(request, DestroyRequest::Recovery),
        ))?;
        if let Some(started) = self.join_lifecycle(&session_id, kind, &key)? {
            return Ok(started);
        }
        let accepted_work = if matches!(request, DestroyRequest::AwaitingReceipt) {
            None
        } else {
            Some(mj_controller::upgrade::destroy_activity(
                &requested_session_id,
            )?)
        };
        let (accepted, acceptance) = tokio::sync::watch::channel(None);
        let started = self
            .admit_prepared_lifecycle(
                session_id,
                kind,
                request.lifecycle_start(key),
                Some(acceptance),
                move |state, session_id, control, _session_admission| async move {
                    let _accepted_work = accepted_work;
                    let loss = if inherited_loss.is_some() {
                        inherited_loss
                    } else if kind == LifecycleKind::ForceDestroy && requested_session_id == session_id {
                        let candidate = blocking({
                            let session_id = session_id.clone();
                            move || {
                                let controller = Controller::load()?;
                                Ok(controller.state.sessions.get(&session_id).and_then(|session| {
                                    mj_controller::controller::environment::removed_placement_loss(session, &controller.config)
                                }))
                            }
                        }).await?;
                        if candidate.is_some() && state.loss_affected_worker_is_attached(&session_id).await? {
                            None
                        } else {
                            candidate
                        }
                    } else { None };
                    let retired = blocking({
                        let session_id = session_id.clone();
                        move || {
                            Ok(
                                mj_controller::database::load_retired_harness_session(&session_id)?
                                    .is_some(),
                            )
                        }
                    })
                    .await?;
                    if retired && matches!(request, DestroyRequest::Recovery) {
                        accepted.send_replace(Some(Ok(())));
                        return Ok(DaemonLifecycleResult::Done);
                    }
                    if retired && kind != LifecycleKind::StopSubagent {
                        accepted.send_replace(Some(Ok(())));
                    } else {
                        let children = blocking({
                            let session_id = session_id.clone();
                            move || {
                                if retired {
                                    let peers =
                                        mj_controller::database::bound_environment_member_ids(
                                            &session_id,
                                        )?;
                                    return Ok(mj_controller::database::list_subagents_among(
                                        &session_id,
                                        &peers,
                                    )?
                                    .into_iter()
                                    .map(|child| child.child_session_id)
                                    .collect());
                                }
                                let mut children =
                                    mj_controller::database::begin_session_destroy(&session_id)?;
                                if kind == LifecycleKind::StopSubagent {
                                    let peers =
                                        mj_controller::database::bound_environment_member_ids(
                                            &session_id,
                                        )?;
                                    children.retain(|id| peers.contains(id));
                                }
                                Ok(children)
                            }
                        })
                        .await?;
                        accepted.send_replace(Some(Ok(())));
                        if index && !retired {
                            state.index_before_destroy(&session_id).await;
                        }
                        state
                            .stop_subagents_with_loss(children, kind, Some(&requested_session_id), loss.clone())
                            .await?;
                        if !retired {
                            let exists = blocking({
                                let session_id = session_id.clone();
                                move || {
                                    Ok(mj_controller::database::read_durable_session_record(
                                        &session_id,
                                    )?
                                    .is_some())
                                }
                            })
                            .await?;
                            if !exists {
                                return Ok(DaemonLifecycleResult::Done);
                            }
                        }
                    }

                    blocking({
                        let session_id = session_id.clone();
                        move || {
                            let mut controller = Controller::load()?;
                            let executor = DaemonStageReportingExecutor::new(
                                control.executor(),
                                state.clone(),
                                session_id.clone(),
                            );
                            let outcome = if kind == LifecycleKind::StopSubagent {
                                controller.stop_subagent(&session_id, &executor)?
                            } else {
                                controller.force_destroy_session_with_loss(&session_id, &executor, branch, loss.as_ref())?
                            };
                            for warning in outcome.warnings {
                                if requested_session_id != session_id {
                                    state
                                        .push_public_notice(&requested_session_id, warning.clone());
                                }
                                state.push_public_notice(&session_id, warning);
                            }
                            mj_controller::controller::move_session::release_move_queue_hold(
                                &session_id,
                            );
                            Ok(DaemonLifecycleResult::Done)
                        }
                    })
                    .await
                },
            )
            .await?;
        Ok(started)
    }
}

/// How a destroy reached the daemon, which decides what a draining daemon may
/// still do with it.
#[derive(Clone, Copy)]
pub(super) enum DestroyRequest {
    /// Its requester was answered "accepted" before it ran, or it tears down
    /// part of a tree under such a request. Nothing about it is durable, so a
    /// stop or handoff waits for it instead of refusing it (#1191).
    Accepted,
    /// A client still waits for the receipt, and retries a refusal.
    AwaitingReceipt,
    /// Startup recovery of a destroy an earlier daemon began. The next daemon
    /// starts it again.
    Recovery,
}

impl DestroyRequest {
    fn lifecycle_start(self, key: String) -> super::lifecycle::LifecycleStart {
        let start = super::lifecycle::LifecycleStart::request(key, None, None);
        match self {
            Self::Accepted => start.holding_through_drain(),
            Self::AwaitingReceipt => start,
            Self::Recovery => start.automatic(),
        }
    }
}

/// Selected under lifecycle ownership, while the destroy's priority intent
/// prevents queued operations from taking over during this bounded wait.
pub(super) struct LifecyclePreemption {
    result: LifecycleWatch,
    tearing_down: bool,
    restart_intent: Option<String>,
    label: &'static str,
    operation_id: String,
}

impl LifecyclePreemption {
    pub(super) fn begin(active: &mut ActiveLifecycle, session_id: &str) -> Self {
        let restart_intent = active.restart_intent.clone();
        // A committed close is a teardown too: its checkpoint is sealed or
        // about to be, and cancelling it only strands the target (#1218).
        let tearing_down = !mj_core::state::move_machine::preemption_cancels_owner(
            active.kind.is_teardown(),
            matches!(active.phase, LifecyclePhase::RetiringContainer),
            active.control.is_committed(),
        );
        // A teardown already under way is the fact this destroy wants, so
        // it is waited for, not cancelled half way: cancelling it is what
        // left a sub-agent's destroy "cancelled before its parent" when
        // the parent's destroy and the person's own destroy of the child
        // overlapped. Only one that outlives the wait is cancelled below.
        if !tearing_down {
            active.request_cancel(session_id, "destroy preempted the operation");
        }
        Self {
            result: active.result.clone(),
            tearing_down,
            restart_intent,
            label: active.kind.label(),
            operation_id: active.operation_id.clone(),
        }
    }

    pub(super) async fn wait(self, state: &Arc<RuntimeState>, session_id: &str) -> Result<()> {
        let Self {
            mut result,
            tearing_down,
            restart_intent,
            label,
            operation_id,
        } = self;
        let mut finished = wait_for_lifecycle_result(&mut result).await;
        if finished.is_err() && tearing_down {
            // The control refuses this for a committed operation, which is
            // then reported as still running rather than waited for again.
            let cancelled = state
                .owner()
                .lifecycle
                .get_mut(session_id)
                .filter(|active| active.operation_id == operation_id)
                .is_some_and(|active| {
                    active.request_cancel(session_id, "destroy timed out waiting for teardown")
                });
            if !cancelled && result.borrow().is_none() {
                bail!(
                    "session {session_id} is still finishing its {label}, which can no longer be cancelled; try again when it ends"
                );
            }
            finished = wait_for_lifecycle_result(&mut result).await;
        }
        match finished {
            // The wait only returns once the watch holds a result or its
            // sender died; distinguish those two, and the timeout separately.
            Ok(Ok(())) => {
                if let Some(operation_id) = restart_intent {
                    state
                        .release_restart_intent(session_id, &operation_id)
                        .await?;
                }
                Ok(())
            }
            Ok(Err(())) => bail!(
                "daemon lifecycle operation stopped without a result for session {session_id}"
            ),
            Err(_) => bail!(
                "session {session_id} still has an operation that did not stop after cancellation; try again"
            ),
        }
    }
}

/// Wait up to [`FORCE_DESTROY_PREEMPT_TIMEOUT`] for a lifecycle to publish its
/// result. `Ok(Err(()))` means the task ended without one.
async fn wait_for_lifecycle_result(
    result: &mut LifecycleWatch,
) -> std::result::Result<std::result::Result<(), ()>, tokio::time::error::Elapsed> {
    tokio::time::timeout(FORCE_DESTROY_PREEMPT_TIMEOUT, async {
        loop {
            if result.borrow().is_some() {
                return Ok(());
            }
            if result.changed().await.is_err() {
                return Err(());
            }
        }
    })
    .await
}
