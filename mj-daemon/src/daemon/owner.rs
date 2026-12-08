use super::record_index::RecordIndexes;
use super::*;

#[derive(Clone)]
pub(super) struct PollableWorkerInputs {
    ids: Vec<String>,
    config: Config,
    records: mj_core::state::State,
    moves: mj_core::snapshot_map::SnapshotMap<String, mj_core::state::MoveOperation>,
}

#[derive(Clone, Default, PartialEq, Eq)]
pub(super) struct ClosingSnapshot {
    pub(super) effective: BTreeMap<String, mj_core::state::move_machine::CloseKind>,
    pub(super) gate: BTreeMap<String, mj_core::state::move_machine::CloseKind>,
}

struct WorkerInputsPublication {
    records: mj_core::state::State,
    moves: mj_core::snapshot_map::SnapshotMap<String, mj_core::state::MoveOperation>,
    inputs: Arc<PollableWorkerInputs>,
}

/// An in-place Move that has captured a relay store id for its dispatch hold
/// (and may have staged destination profile files on disk) without completing
/// `RestartHarnessInPlace` leaves disk potentially ahead of `session.last_profile`.
/// Fence credential sync until the Move either completes the restart or
/// confirms source files intact and clears the store fence.
fn move_fences_in_place_credentials(op: &mj_core::state::MoveOperation) -> bool {
    op.in_place && op.in_place_state.is_fenced() && !op.in_place_state.handoff_complete()
}

impl PollableWorkerInputs {
    // Credentials use the session's route and its ancestor chain. Unrelated
    // record changes must not invalidate a session already admitted to sync.
    fn session_is_current(&self, owner: &RuntimeStateOwner, session_id: &str) -> bool {
        mj_core::credentials::session_admission(&self.session_facts(owner, session_id))
            .is_admitted()
    }

    /// What the daemon knows of the session, read once from its committed
    /// state. `target_admission` decides from these facts alone.
    fn session_facts(
        &self,
        owner: &RuntimeStateOwner,
        session_id: &str,
    ) -> mj_core::credentials::TargetFacts {
        let mut facts = mj_core::credentials::TargetFacts::current();
        facts.listed = self
            .ids
            .binary_search_by(|id| id.as_str().cmp(session_id))
            .is_ok();
        facts.worker_owned = owner.worker_is_owned(session_id);
        facts.closing = owner.in_progress_close_kind(session_id).is_some();
        facts.move_changed = self.moves.get(session_id)
            != owner
                .committed()
                .and_then(|committed| committed.moves.get(session_id));
        facts.move_fenced = self
            .moves
            .get(session_id)
            .is_some_and(move_fences_in_place_credentials);
        facts.records_changed = !self.records_are_current(owner, session_id);
        facts
    }

    /// The session's environment owner, its record and its ancestors' records
    /// and configuration are the ones the targets were published from.
    fn records_are_current(&self, owner: &RuntimeStateOwner, session_id: &str) -> bool {
        let state = &owner.controller.state;
        let environment_owner = self.records.environment_owner_id(session_id);
        if environment_owner != state.environment_owner_id(session_id)
            || environment_owner
                .is_some_and(|id| self.records.sessions.get(id) != state.sessions.get(id))
        {
            return false;
        }
        let mut id = session_id;
        let mut visited = BTreeSet::new();
        while visited.insert(id) {
            let Some(record) = self.records.sessions.get(id) else {
                return false;
            };
            if owner.controller.state.sessions.get(id) != Some(record)
                || !self.session_config_is_current(record, &owner.controller.config)
            {
                return false;
            }
            let relation = self.records.subagents.get(id);
            if relation != owner.controller.state.subagents.get(id) {
                return false;
            }
            let Some(relation) = relation else {
                return true;
            };
            id = &relation.parent_session_id;
        }
        false
    }

    fn session_config_is_current(
        &self,
        record: &mj_core::state::SessionRecord,
        config: &Config,
    ) -> bool {
        self.config == *config
            || (self.config.profiles.get(&record.last_profile)
                == config.profiles.get(&record.last_profile)
                && self.config.github == config.github
                && self.records.configuration_issue(record, &self.config)
                    == self.records.configuration_issue(record, config)
                && match (
                    record.target_runtime_settings(&self.config),
                    record.target_runtime_settings(config),
                ) {
                    (Ok(before), Ok(after)) => before == after,
                    (Err(_), Err(_)) => true,
                    _ => false,
                })
    }

    #[cfg(all(test, unix))]
    pub(super) fn staged_credentials(
        &self,
    ) -> mj_controller::worker_client::StagedCredentialSessions {
        self.staged_credentials_with_cache(None, None, false)
    }

    pub(super) fn staged_credentials_with_cache(
        &self,
        wakes: Option<&Arc<mj_controller::worker_client::CredentialWakes>>,
        cancellation: Option<&tokio_util::sync::CancellationToken>,
        reprobe_non_owned: bool,
    ) -> mj_controller::worker_client::StagedCredentialSessions {
        let mut staged = match wakes {
            Some(wakes) => crate::pollers::staged_credential_sessions_with_cache(
                &self.controller(),
                wakes,
                cancellation,
                reprobe_non_owned,
            ),
            None => crate::pollers::staged_credential_sessions(&self.controller()),
        };
        // Ancestors describe command routing, while the owner authorizes IDs.
        staged.retain(|id, _| {
            self.ids.binary_search(id).is_ok()
                && !self
                    .moves
                    .get(id)
                    .is_some_and(move_fences_in_place_credentials)
        });
        staged
    }

    pub(super) fn prepare_credentials(
        &self,
        schemes: &BTreeMap<String, bool>,
        staged: &mj_controller::worker_client::StagedCredentialSessions,
    ) -> Vec<mj_core::credentials::CredentialSyncTarget> {
        crate::pollers::credential_sync_targets_from_sources(&self.controller(), schemes, staged)
    }
    pub(super) fn controller(&self) -> Controller {
        Controller {
            config: self.config.clone(),
            state: self.records.clone(),
        }
    }

    pub(super) fn prepare(&self) -> Vec<mj_controller::session_manager::RelaySessionTarget> {
        let controller = self.controller();
        self.ids
            .iter()
            .filter_map(|id| {
                crate::pollers::worker_poll_target(
                    &controller,
                    &controller.state.sessions[id],
                    Ok(self.moves.get(id).cloned()),
                )
            })
            .collect()
    }
}

/// Records, control ownership and eligibility change under one lock. External
/// work receives copied inputs and reports its result back to this owner.
pub(super) struct RuntimeStateOwner {
    controller: Controller,
    role_sync: Option<tokio::sync::mpsc::UnboundedSender<RoleSyncRequest>>,
    /// The snapshot last handed to the persistence task. `None` after a write
    /// failed, so the next install retries the transition it swallowed.
    last_role_snapshot: Option<mj_core::config::RoleAssignmentSnapshot>,
    pub(super) config_snapshot: mj_core::snapshot_map::SharedSnapshot<Config>,
    pub(super) lifecycle: BTreeMap<String, ActiveLifecycle>,
    pub(super) lifecycle_intents: BTreeMap<String, std::collections::VecDeque<Arc<()>>>,
    pub(super) session_gate: Arc<RecoveryGate>,
    pub(super) indexes: RecordIndexes,
    pub(super) sessions: mj_core::snapshot_map::SnapshotMap<String, RuntimeSessionView>,
    /// The transcript tail of every view in `sessions` that has a projection.
    /// Only [`Self::publish_view`] and the removals beside `sessions` change
    /// it, so the two never disagree about which sessions are published.
    pub(super) transcripts:
        mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::SessionTail>,
    /// Sessions the session manager is told to run a relay actor for. Only
    /// these hold a live view: a retired actor publishes no final view.
    relay_sessions: BTreeSet<String>,
    pub(super) background_policies: BTreeMap<String, snapshot::BackgroundPolicyState>,
    completed: VecDeque<(String, String)>,
    store: StoreState,
    credential_inputs: Option<(Arc<PollableWorkerInputs>, ClosingSnapshot)>,
    worker_inputs: std::cell::RefCell<Option<WorkerInputsPublication>>,
    /// Told when a reviewer child's session ends, so an open review does not
    /// wait forever for a report the child can no longer give.
    reviewer_ended: ReviewerEnded,
    /// Wakes the quota telemetry task when `[subagents.*]` or `[review]`
    /// changes, so refresh-time role protection follows an edited config
    /// within seconds instead of the 10-minute poll.
    pub(super) quota_reserve_refresh: Arc<tokio::sync::Notify>,
}

pub(super) struct RoleSyncRequest {
    pub(super) snapshot: mj_core::config::RoleAssignmentSnapshot,
    pub(super) observed_at_ms: i64,
    /// Answers `Ok(())` once the snapshot is persisted, or the write's failure.
    pub(super) ack: Option<tokio::sync::oneshot::Sender<Result<(), String>>>,
    /// Held from the queue until SQLite answers, so a daemon handoff waits for
    /// every accepted role-change write. Absent once the handoff has closed
    /// admission; the shutdown epilogue still drains the queue.
    pub(super) admission: Option<mj_core::upgrade::Work>,
}

/// Receives a reviewer child's session id and why its session ended.
pub(super) type ReviewerEnded = Arc<dyn Fn(&str, String) + Send + Sync>;

/// Why a reviewer child's session just ended, when this change is the one
/// that ended it: it left a live state for a terminal one, or its record was
/// removed (a destroy). Any other change, and any other session, is `None`.
fn reviewer_child_end(
    before: &mj_core::state::State,
    id: &str,
    after: Option<&SessionRecord>,
) -> Option<String> {
    let prior = before.sessions.get(id)?;
    if before.subagents.get(id)?.kind != mj_core::subagent::SubagentKind::Reviewer
        || mj_controller::session_manager::session_has_ended(prior.state)
    {
        return None;
    }
    match after {
        None => Some("the reviewer's session was destroyed".into()),
        Some(record) if mj_controller::session_manager::session_has_ended(record.state) => {
            Some(match &record.last_error {
                Some(cause) => format!(
                    "the reviewer's session ended ({}): {cause}",
                    record.state.as_str()
                ),
                None => format!("the reviewer's session ended ({})", record.state.as_str()),
            })
        }
        Some(_) => None,
    }
}

enum StoreState {
    Bootstrap,
    Current(Arc<mj_controller::database::CommittedState>),
    Unavailable(Arc<str>),
}

pub(super) fn projected_session_state(
    state: SessionState,
    close_kind: Option<mj_core::state::move_machine::CloseKind>,
) -> SessionState {
    use mj_core::state::move_machine::CloseKind;
    if matches!(close_kind, Some(CloseKind::Suspend | CloseKind::Close))
        && !matches!(
            state,
            SessionState::Stopped
                | SessionState::Destroying
                | SessionState::DestroyedWithDataLoss
                | SessionState::Lost
        )
    {
        SessionState::Closing
    } else {
        state
    }
}

impl RuntimeStateOwner {
    pub(super) fn in_progress_close_kind(
        &self,
        id: &str,
    ) -> Option<mj_core::state::move_machine::CloseKind> {
        mj_core::state::move_machine::in_progress_close_kind(
            self.controller
                .state
                .sessions
                .get(id)
                .map(|record| record.state),
            self.controller.state.close_kinds.get(id).copied(),
            self.session_gate.close_kind(id),
        )
    }

    pub(super) fn allows_live_submission_with_close(
        &self,
        id: &str,
        active_close: Option<mj_core::state::move_machine::CloseKind>,
    ) -> bool {
        use mj_core::state::move_machine::{RecipientDisposition, recipient_disposition};
        let Some(record) = self.controller.state.sessions.get(id) else {
            return false;
        };
        // resume_with_parent only distinguishes two non-live Stopped outcomes.
        active_close.is_none()
            && recipient_disposition(
                Some(record.state),
                self.controller.state.close_kinds.get(id).copied(),
                active_close,
                record.archived,
                self.controller.state.subagents.contains_key(id),
                false,
            ) == RecipientDisposition::Live
    }

    pub(super) fn allows_live_submission(&self, id: &str) -> bool {
        self.allows_live_submission_with_close(id, self.session_gate.close_kind(id))
    }

    pub(super) fn closing_sessions(&self) -> ClosingSnapshot {
        let gate = self.session_gate.close_snapshot();
        let effective = self
            .indexes
            .closing
            .keys()
            .chain(gate.keys())
            .filter_map(|id| {
                let kind = mj_core::state::move_machine::in_progress_close_kind(
                    self.controller
                        .state
                        .sessions
                        .get(id)
                        .map(|record| record.state),
                    self.controller.state.close_kinds.get(id).copied(),
                    gate.get(id).copied(),
                )?;
                Some((id.clone(), kind))
            })
            .collect();
        ClosingSnapshot { effective, gate }
    }

    pub(super) fn install_credentials(
        &mut self,
        inputs: &Arc<PollableWorkerInputs>,
        closing: &ClosingSnapshot,
        mut targets: Vec<mj_core::credentials::CredentialSyncTarget>,
        publication: &tokio::sync::watch::Sender<Vec<mj_core::credentials::CredentialSyncTarget>>,
        wake: Option<&mj_controller::worker_client::CredentialWakes>,
    ) -> bool {
        let complete = Arc::ptr_eq(&self.pollable_worker_inputs(), inputs)
            && self.closing_sessions() == *closing;
        if !complete && targets.is_empty() {
            return false;
        }
        targets.retain(|target| {
            !closing.effective.contains_key(&target.session_id)
                && (complete || inputs.session_is_current(self, &target.session_id))
        });
        let revalidated: Vec<_> = self
            .credential_inputs
            .as_ref()
            .filter(|(old, _)| !Arc::ptr_eq(old, inputs))
            .map(|(old, _)| {
                targets
                    .iter()
                    .filter(|target| !old.session_is_current(self, &target.session_id))
                    .map(|target| target.session_id.clone())
                    .collect()
            })
            .unwrap_or_default();
        self.credential_inputs = Some((inputs.clone(), closing.clone()));
        publication.send_if_modified(|current| {
            if *current == targets {
                false
            } else {
                *current = targets;
                true
            }
        });
        if let Some(wakes) = wake {
            for id in revalidated {
                wakes.wake(&id);
            }
        }
        complete
    }

    pub(super) fn projected_records(
        &self,
    ) -> mj_core::snapshot_map::SnapshotMap<String, SessionRecord> {
        let mut records = self.controller.state.sessions.clone();
        for (id, kind) in &self.closing_sessions().effective {
            if let Some(record) = records.get(id) {
                let projected = projected_session_state(record.state, Some(*kind));
                if projected != record.state {
                    records.get_mut(id).expect("record exists").state = projected;
                }
            }
        }
        records
    }
    pub(super) fn committed(&self) -> Option<&mj_controller::database::CommittedState> {
        match &self.store {
            StoreState::Current(committed) => Some(committed),
            StoreState::Bootstrap | StoreState::Unavailable(_) => None,
        }
    }
    pub(super) fn committed_snapshot(
        &self,
    ) -> Option<Arc<mj_controller::database::CommittedState>> {
        match &self.store {
            StoreState::Current(committed) => Some(committed.clone()),
            StoreState::Bootstrap | StoreState::Unavailable(_) => None,
        }
    }
    pub(super) fn controller(&self) -> &Controller {
        &self.controller
    }

    /// Record the sessions the manager now runs actors for and drop the view
    /// of every other one. Returns whether a published view went away.
    pub(super) fn install_relay_sessions(&mut self, sessions: BTreeSet<String>) -> bool {
        let mut changed = false;
        for id in self.relay_sessions.difference(&sessions) {
            if let Some(view) = self.sessions.get(id).filter(|view| !view.materialized_only) {
                let durable = view.materialized.clone();
                self.sessions.remove(id);
                if let Some(durable) = durable {
                    self.sessions
                        .insert(id.clone(), materialized_only(id, durable));
                }
                changed = true;
            }
            self.transcripts.remove(id);
            self.background_policies.remove(id);
        }
        self.relay_sessions = sessions;
        changed
    }

    /// Whether a view for `session_id` comes from an actor the manager is
    /// still meant to run. A late view from a retired actor does not.
    pub(super) fn runs_relay_actor(&self, session_id: &str) -> bool {
        self.relay_sessions.contains(session_id)
    }

    pub(super) fn seed_materialized(
        &mut self,
        seed: BTreeMap<String, mj_client::daemon::RuntimeMaterializedSession>,
    ) {
        for (id, materialized) in seed {
            if self.controller.state.sessions.contains_key(&id) {
                self.sessions
                    .insert(id.clone(), materialized_only(&id, materialized.into()));
            }
        }
    }

    /// Record the view a relay actor published, and bring the session's
    /// transcript tail to it. A view without a projection has no tail.
    pub(super) fn publish_view(&mut self, session_id: String, view: ManagedSessionView) {
        match view.snapshot.as_ref() {
            Some(snapshot) => match self.transcripts.get_mut(&session_id) {
                Some(tail) => tail.publish(
                    &snapshot.materialized,
                    &snapshot.window,
                    mj_controller::database::PROJECTION_TAIL_ITEMS,
                ),
                None => {
                    self.transcripts.insert(
                        session_id.clone(),
                        mj_client::runtime_feed::SessionTail::of(
                            &snapshot.materialized,
                            &snapshot.window,
                            mj_controller::database::PROJECTION_TAIL_ITEMS,
                        ),
                    );
                }
            },
            None => {
                self.transcripts.remove(&session_id);
            }
        }
        use mj_client::daemon::RuntimeMaterializedSession;
        let previous = self
            .sessions
            .get(&session_id)
            .and_then(|view| view.materialized.as_ref());
        let materialized = view
            .snapshot
            .as_ref()
            .map(|snapshot| {
                let session = &snapshot.materialized;
                let next = RuntimeMaterializedSession {
                    execution: session.execution,
                    last_activity_at_ms: session.last_activity_at_ms,
                    queued_prompts: crate::pollers::queued_prompt_projection(session),
                    pending_elicitations: session.pending_elicitations.clone(),
                };
                match previous {
                    Some(previous) if **previous == next => previous.clone(),
                    _ => next.into(),
                }
            })
            .or_else(|| previous.cloned());
        let mut runtime = RuntimeSessionView::from_managed(session_id.clone(), view);
        runtime.materialized = materialized;
        if let Some(record) = self.controller.state.sessions.get(&session_id) {
            let config = &self.controller.config;
            runtime.policy_config_keys = record
                .execution_enforcement(config)
                .zip(runtime.operational.as_ref())
                .map(|(enforcement, state)| enforcement.owned_config_keys(&state.config_options))
                .unwrap_or_default();
        }
        self.sessions.insert(session_id, runtime);
    }

    pub(super) fn install_config(
        &mut self,
        config: Config,
    ) -> Option<tokio::sync::oneshot::Receiver<Result<(), String>>> {
        let snapshot = mj_core::config::RoleAssignmentSnapshot::from_config(&config);
        let ack = if self.last_role_snapshot.as_ref() != Some(&snapshot) {
            self.last_role_snapshot = Some(snapshot.clone());
            let mut queued = None;
            if let Some(sender) = &self.role_sync {
                let (ack, receiver) = tokio::sync::oneshot::channel();
                let request = RoleSyncRequest {
                    snapshot,
                    observed_at_ms: mj_core::clock::epoch_millis() as i64,
                    ack: Some(ack),
                    admission: mj_controller::upgrade::activity("role assignment sync").ok(),
                };
                if sender.send(request).is_err() {
                    tracing::warn!("role assignment persistence task stopped");
                    self.last_role_snapshot = None;
                } else {
                    queued = Some(receiver);
                }
            }
            queued
        } else {
            None
        };
        if self.controller.config != config {
            self.config_snapshot = config.clone().into();
            self.controller.config = config;
            // Role protection is classified from global config at refresh
            // time; wake the telemetry task so the edit applies now.
            self.quota_reserve_refresh.notify_one();
        }
        ack
    }

    pub(super) fn role_sync_barrier(
        &self,
    ) -> Option<tokio::sync::oneshot::Receiver<Result<(), String>>> {
        self.role_sync.as_ref().and_then(|sender| {
            let (ack, receiver) = tokio::sync::oneshot::channel();
            let request = RoleSyncRequest {
                // After a failed write cleared the marker, the barrier retries
                // persistence with the current configuration's snapshot.
                snapshot: self.last_role_snapshot.clone().unwrap_or_else(|| {
                    mj_core::config::RoleAssignmentSnapshot::from_config(&self.controller.config)
                }),
                observed_at_ms: mj_core::clock::epoch_millis() as i64,
                ack: Some(ack),
                admission: mj_controller::upgrade::activity("role assignment sync").ok(),
            };
            if sender.send(request).is_err() {
                tracing::warn!("role assignment persistence task stopped");
                None
            } else {
                Some(receiver)
            }
        })
    }

    /// Forget the persisted marker after a failed write so the next install
    /// retries the transition, unless a newer snapshot already replaced it.
    pub(super) fn invalidate_role_snapshot(
        &mut self,
        snapshot: &mj_core::config::RoleAssignmentSnapshot,
    ) {
        if self.last_role_snapshot.as_ref() == Some(snapshot) {
            self.last_role_snapshot = None;
        }
    }

    pub(super) fn set_role_sync(
        &mut self,
        sender: tokio::sync::mpsc::UnboundedSender<RoleSyncRequest>,
    ) {
        self.role_sync = Some(sender);
    }

    pub(super) fn close_role_sync(&mut self) {
        self.role_sync.take();
    }

    pub(super) fn edit_sessions<R>(
        &mut self,
        edit: impl FnOnce(&mut mj_core::snapshot_map::SnapshotMap<String, SessionRecord>) -> R,
    ) -> R {
        let before = self.controller.state.clone();
        let result = edit(&mut self.controller.state.sessions);
        self.records_changed(&before);
        result
    }

    pub(super) fn new(controller: Controller, reviewer_ended: ReviewerEnded) -> Self {
        let indexes = RecordIndexes::bootstrap(&controller.state);
        Self {
            last_role_snapshot: Some(mj_core::config::RoleAssignmentSnapshot::from_config(
                &controller.config,
            )),
            role_sync: None,
            config_snapshot: controller.config.clone().into(),
            controller,
            lifecycle: BTreeMap::new(),
            lifecycle_intents: BTreeMap::new(),
            session_gate: Arc::new(RecoveryGate::default()),
            indexes,
            sessions: Default::default(),
            transcripts: Default::default(),
            relay_sessions: BTreeSet::new(),
            background_policies: BTreeMap::new(),
            completed: VecDeque::new(),
            store: StoreState::Bootstrap,
            credential_inputs: None,
            worker_inputs: Default::default(),
            reviewer_ended,
            quota_reserve_refresh: Arc::new(tokio::sync::Notify::new()),
        }
    }

    pub(super) fn install_controller(
        &mut self,
        controller: Controller,
    ) -> Option<tokio::sync::oneshot::Receiver<Result<(), String>>> {
        if !matches!(self.store, StoreState::Bootstrap) {
            return self.install_config(controller.config);
        }
        let before = self.controller.state.clone();
        let ack = self.install_config(controller.config.clone());
        self.controller = controller;
        self.records_changed(&before);
        ack
    }

    fn observe_committed(&mut self, committed: &Arc<mj_controller::database::CommittedState>) {
        if self
            .committed()
            .is_some_and(|current| current.sequence == committed.sequence)
        {
            return;
        }
        let before = self.controller.state.clone();
        self.controller.state = committed.state.clone();
        self.records_changed(&before);
        self.store = StoreState::Current(committed.clone());
    }

    fn records_changed(&mut self, before: &mj_core::state::State) {
        self.indexes.apply(before, &self.controller.state);
        for (id, record) in before.sessions.changes(&self.controller.state.sessions) {
            // The one place every committed session-record change passes, so
            // it is the one place a reviewer child's end is seen.
            if let Some(reason) = reviewer_child_end(before, id, record) {
                (self.reviewer_ended)(id, reason);
            }
            if record.is_none() {
                self.sessions.remove(id);
                self.transcripts.remove(id);
                self.background_policies.remove(id);
            }
        }
    }

    pub(super) fn ensure_available(&self) -> Result<()> {
        if let StoreState::Unavailable(error) = &self.store {
            bail!("{error}");
        }
        Ok(())
    }

    pub(super) fn complete_lifecycle(
        &mut self,
        session_id: &str,
        operation_id: &str,
        result: LifecycleResult,
    ) {
        const RETAINED_OUTCOMES: usize = 256;
        let Some(active) = self.lifecycle.get_mut(session_id) else {
            return;
        };
        if active.operation_id != operation_id || !active.is_running() {
            return;
        }
        active.phase = LifecyclePhase::Completed(result);
        active.close_hold.take();
        active._move_guard.take();
        if !active.is_visible() {
            self.completed
                .push_back((session_id.to_owned(), operation_id.to_owned()));
        }
        while self.completed.len() > RETAINED_OUTCOMES {
            let (id, operation) = self.completed.pop_front().expect("retained outcome");
            if self
                .lifecycle
                .get(&id)
                .is_some_and(|active| active.operation_id == operation && !active.is_visible())
            {
                self.lifecycle.remove(&id);
            }
        }
    }

    pub(super) fn worker_is_owned(&self, session_id: &str) -> bool {
        self.lifecycle.get(session_id).is_some_and(|active| {
            active.is_running()
                && (matches!(
                    active.phase,
                    LifecyclePhase::MovingDestination | LifecyclePhase::CancellingMoveDestination
                ) || lifecycle_owns_worker_target(
                    active.kind,
                    self.controller
                        .state
                        .sessions
                        .get(session_id)
                        .map(|record| record.state),
                ))
        })
    }

    pub(super) fn pollable_worker_ids(&self) -> Vec<String> {
        self.indexes
            .pollable
            .keys()
            .filter(|id| !self.worker_is_owned(id))
            .cloned()
            .collect()
    }

    pub(super) fn pollable_worker_inputs(&self) -> Arc<PollableWorkerInputs> {
        let ids = self.pollable_worker_ids();
        let empty_moves = Default::default();
        let source_moves = self
            .committed()
            .map(|committed| &committed.moves)
            .unwrap_or(&empty_moves);
        if let Some(publication) = self.worker_inputs.borrow().as_ref()
            && publication.inputs.ids == ids
            && publication.inputs.config == self.controller.config
            && publication.records.close_kinds == self.controller.state.close_kinds
            && publication
                .records
                .sessions
                .changes(&self.controller.state.sessions)
                .next()
                .is_none()
            && publication
                .records
                .subagents
                .changes(&self.controller.state.subagents)
                .next()
                .is_none()
            && publication
                .records
                .environment_owners
                .changes(&self.controller.state.environment_owners)
                .next()
                .is_none()
            && publication.moves.changes(source_moves).next().is_none()
        {
            return publication.inputs.clone();
        }
        let mut records = mj_core::state::State {
            close_kinds: self.controller.state.close_kinds.clone(),
            ..Default::default()
        };
        let mut moves = mj_core::snapshot_map::SnapshotMap::new();
        for id in &ids {
            if let Some(operation) = self
                .committed()
                .and_then(|committed| committed.moves.get(id))
            {
                moves.insert(id.clone(), operation.clone());
            }
            let mut current = id.as_str();
            while !records.sessions.contains_key(current) {
                let Some(record) = self.controller.state.sessions.get(current) else {
                    break;
                };
                records.sessions.insert(current.to_owned(), record.clone());
                let Some(relation) = self.controller.state.subagents.get(current) else {
                    break;
                };
                records
                    .subagents
                    .insert(current.to_owned(), relation.clone());
                current = &relation.parent_session_id;
            }
        }
        let state = &self.controller.state;
        for id in records.sessions.keys().cloned().collect::<Vec<_>>() {
            if let Some(owner_id) = state.environment_owner_id(&id) {
                records
                    .environment_owners
                    .copy_entry(&state.environment_owners, &id, true);
                records.sessions.copy_entry(&state.sessions, owner_id, true);
            }
        }
        let inputs = Arc::new(PollableWorkerInputs {
            ids,
            config: self.controller.config.clone(),
            records,
            moves,
        });
        *self.worker_inputs.borrow_mut() = Some(WorkerInputsPublication {
            records: self.controller.state.clone(),
            moves: source_moves.clone(),
            inputs: inputs.clone(),
        });
        inputs
    }
}

impl RuntimeState {
    pub(crate) fn credential_sync_skips(
        &self,
        profile_id: &str,
        fanout: bool,
        caused_by: Option<&str>,
        present: impl Fn(&str) -> bool,
    ) -> Vec<(String, &'static str)> {
        let owner = self.owner();
        let mut ids = BTreeSet::new();
        if fanout {
            ids.extend(owner.indexes.pollable.keys().filter_map(|id| {
                owner
                    .controller
                    .state
                    .sessions
                    .get(id)
                    .filter(|record| record.last_profile == profile_id)
                    .map(|_| id.as_str())
            }));
        }
        ids.extend(caused_by);
        ids.into_iter()
            .filter(|id| !present(id))
            .map(|id| {
                use mj_core::credentials::RecordFacts;
                let record = owner.controller.state.sessions.get(id);
                let mut facts = mj_core::credentials::TargetFacts::current();
                facts.record = match record {
                    None => RecordFacts::Absent,
                    Some(record) if record.last_profile != profile_id => RecordFacts::OtherProfile,
                    Some(record) if record.state == SessionState::Disconnected => {
                        RecordFacts::Disconnected
                    }
                    Some(record) if !crate::pollers::session_target_is_pollable(record) => {
                        RecordFacts::NotPollable
                    }
                    Some(_) => RecordFacts::Present,
                };
                facts.closing = owner.in_progress_close_kind(id).is_some();
                facts.worker_owned = owner.worker_is_owned(id);
                facts.profile_missing = !owner.controller.config.profiles.contains_key(profile_id);
                // The caller asks about sessions that are not in the published
                // list.
                facts.published = false;
                let reason = match mj_core::credentials::target_admission(&facts) {
                    mj_core::credentials::TargetAdmission::Defer(deferral) => deferral.reason(),
                    mj_core::credentials::TargetAdmission::Admit => {
                        unreachable!("an unpublished target is never admitted")
                    }
                };
                (id.to_owned(), reason)
            })
            .collect()
    }

    pub(crate) fn credential_session_ids(
        &self,
    ) -> mj_core::snapshot_map::SnapshotMap<String, mj_core::state::SessionRecord> {
        self.owner().controller.state.sessions.clone()
    }

    pub(crate) fn credential_session_ended(&self, session_id: &str) -> bool {
        self.owner()
            .controller
            .state
            .sessions
            .get(session_id)
            .is_none_or(|record| {
                !record.state.has_live_worker()
                    || matches!(
                        record.state,
                        SessionState::Destroying | SessionState::StartupCleanup
                    )
                    || record.target.is_none()
            })
    }

    pub(crate) fn credential_profile_source_is_current(
        &self,
        target: &mj_core::credentials::CredentialSyncTarget,
    ) -> bool {
        self.owner()
            .controller
            .config
            .profiles
            .get(&target.profile_id)
            .is_some_and(|profile| {
                profile.kind == target.harness && profile.home == target.profile_home
            })
    }

    pub(crate) fn credential_target_is_current(
        &self,
        target: &mj_core::credentials::CredentialSyncTarget,
    ) -> Result<bool> {
        let owner = self.owner();
        owner.ensure_available()?;
        let Some((prepared, closing)) = owner.credential_inputs.as_ref() else {
            return Ok(false);
        };
        let mut facts = prepared.session_facts(&owner, &target.session_id);
        facts.closing |= closing.effective.contains_key(&target.session_id);
        let session = owner.controller.state.sessions.get(&target.session_id);
        facts.ownership_current = session.is_some_and(|session| {
            self.session_manager.credential_wakes.profile_is_current(
                session,
                &owner.controller.config,
                target.skips_login_file_sync,
            )
        });
        facts.published = self.credential_targets.borrow().contains(target);
        Ok(mj_core::credentials::target_admission(&facts).is_admitted())
    }

    pub(crate) fn subagent_report_parent_ids(&self) -> Vec<String> {
        self.owner()
            .indexes
            .report_parents
            .keys()
            .cloned()
            .collect()
    }

    /// A record publication is visible before its writer reply. Refreshing at
    /// this boundary ensures every decision observes that publication together
    /// with control ownership, even before the background subscriber wakes up.
    pub(super) fn owner(&self) -> std::sync::MutexGuard<'_, RuntimeStateOwner> {
        let mut owner = self.owner.lock().unwrap_or_else(PoisonError::into_inner);
        if let Some(committed) = &self.committed {
            match &*committed.borrow() {
                Ok(committed) => owner.observe_committed(committed),
                Err(error) => owner.store = StoreState::Unavailable(error.clone()),
            }
        }
        owner
    }
}

impl mj_controller::worker_client::CredentialSyncRuntime for RuntimeState {
    fn pending_retired_logins(
        &self,
        session_id: &str,
    ) -> Result<Vec<mj_core::credentials::PendingRetiredLogin>> {
        mj_controller::database::pending_retired_logins(session_id)
    }
    fn clear_pending_retired_login(&self, session_id: &str, operation_id: &str) -> Result<()> {
        mj_controller::database::clear_pending_retired_login(session_id, operation_id)
    }
    fn retired_login_move_active(&self, session_id: &str, operation_id: &str) -> Result<bool> {
        mj_controller::database::retired_login_move_active(session_id, operation_id)
    }

    fn credential_profile(&self, profile_id: &str) -> Option<mj_core::config::HarnessProfile> {
        self.owner()
            .controller
            .config
            .profiles
            .get(profile_id)
            .cloned()
    }

    fn credential_targets(
        &self,
    ) -> Arc<tokio::sync::watch::Sender<Vec<mj_core::credentials::CredentialSyncTarget>>> {
        self.credential_targets.clone()
    }

    fn credential_session_ids(
        &self,
    ) -> mj_core::snapshot_map::SnapshotMap<String, mj_core::state::SessionRecord> {
        RuntimeState::credential_session_ids(self)
    }

    fn credential_session_ended(&self, session_id: &str) -> bool {
        RuntimeState::credential_session_ended(self, session_id)
    }

    fn credential_profile_source_is_current(
        &self,
        target: &mj_core::credentials::CredentialSyncTarget,
    ) -> bool {
        RuntimeState::credential_profile_source_is_current(self, target)
    }

    fn credential_target_is_current(
        &self,
        target: &mj_core::credentials::CredentialSyncTarget,
    ) -> Result<bool> {
        RuntimeState::credential_target_is_current(self, target)
    }

    fn credential_sync_skips(
        &self,
        profile_id: &str,
        fanout: bool,
        caused_by: Option<&str>,
        present: &dyn Fn(&str) -> bool,
    ) -> Vec<(String, &'static str)> {
        RuntimeState::credential_sync_skips(self, profile_id, fanout, caused_by, present)
    }
}

fn materialized_only(
    session_id: &str,
    materialized: mj_core::snapshot_map::SharedSnapshot<
        mj_client::daemon::RuntimeMaterializedSession,
    >,
) -> RuntimeSessionView {
    let mut view =
        RuntimeSessionView::from_managed(session_id.to_owned(), ManagedSessionView::default());
    view.materialized = Some(materialized);
    view.materialized_only = true;
    view
}

pub(super) fn load_materialized_seed()
-> Result<BTreeMap<String, mj_client::daemon::RuntimeMaterializedSession>> {
    use mj_client::daemon::RuntimeMaterializedSession;
    let mut seed: BTreeMap<_, _> = mj_controller::database::load_materialized_activity()?
        .into_iter()
        .map(|(id, (last_activity_at_ms, execution))| {
            (
                id,
                RuntimeMaterializedSession {
                    last_activity_at_ms,
                    execution,
                    ..Default::default()
                },
            )
        })
        .collect();
    for (id, queue) in mj_controller::database::load_materialized_queued_prompts_for_startup()? {
        seed.entry(id).or_default().queued_prompts = crate::pollers::queued_prompt_entries(&queue);
    }
    Ok(seed)
}

#[cfg(test)]
mod tests {
    use super::super::tests::runtime_test_session;
    use super::*;

    #[tokio::test]
    async fn close_projection_and_index_follow_live_and_terminal_transitions() {
        use mj_core::state::move_machine::CloseKind;
        let state = super::super::tests::test_runtime_state();
        state.owner().edit_sessions(|sessions| {
            for (id, value) in [
                ("running", SessionState::Running),
                ("closing", SessionState::Closing),
                ("destroying", SessionState::Destroying),
                ("stopped", SessionState::Stopped),
                ("lost", SessionState::Lost),
                ("data-loss", SessionState::DestroyedWithDataLoss),
            ] {
                sessions.insert(id.into(), runtime_test_session(id, "workspace", value));
            }
        });
        state
            .owner()
            .controller
            .state
            .close_kinds
            .insert("destroying".into(), CloseKind::Suspend);
        let holds: Vec<_> = ["running", "stopped", "lost", "data-loss", "missing"]
            .into_iter()
            .map(|id| state.session_gate.acquire_close_kind(id, CloseKind::Close))
            .collect();
        {
            let owner = state.owner();
            assert_eq!(
                owner
                    .indexes
                    .closing
                    .keys()
                    .map(String::as_str)
                    .collect::<Vec<_>>(),
                vec!["closing", "destroying"]
            );
            assert_eq!(
                owner.closing_sessions().effective,
                BTreeMap::from([
                    ("closing".into(), CloseKind::Suspend),
                    ("data-loss".into(), CloseKind::Close),
                    ("destroying".into(), CloseKind::Suspend),
                    ("lost".into(), CloseKind::Close),
                    ("missing".into(), CloseKind::Close),
                    ("running".into(), CloseKind::Close),
                    ("stopped".into(), CloseKind::Close),
                ])
            );
            let records = owner.projected_records();
            drop(owner);
            for (id, expected) in [
                ("running", SessionState::Closing),
                ("closing", SessionState::Closing),
                ("destroying", SessionState::Destroying),
                ("stopped", SessionState::Stopped),
                ("lost", SessionState::Lost),
                ("data-loss", SessionState::DestroyedWithDataLoss),
            ] {
                assert_eq!(records[id].state, expected);
                assert_eq!(state.session_state(id), Some(expected));
            }
            assert_eq!(state.session_state("missing"), None);
        }
        drop(holds);
        state.owner().edit_sessions(|sessions| {
            sessions.get_mut("closing").unwrap().state = SessionState::Running;
            sessions.get_mut("destroying").unwrap().state = SessionState::Stopped;
        });
        let owner = state.owner();
        assert!(owner.indexes.closing.is_empty());
        assert!(owner.closing_sessions().effective.is_empty());
    }

    #[tokio::test]
    async fn restart_fence_keeps_running_projection_but_blocks_submissions() {
        use mj_core::state::move_machine::CloseKind;
        let state = super::super::tests::test_runtime_state();
        state.owner().edit_sessions(|sessions| {
            sessions.insert(
                "running".into(),
                runtime_test_session("running", "workspace", SessionState::Running),
            );
        });
        for (kind, expected) in [
            (CloseKind::Restart, SessionState::Running),
            (CloseKind::Close, SessionState::Closing),
            (CloseKind::Suspend, SessionState::Closing),
        ] {
            let hold = state.session_gate.acquire_close_kind("running", kind);
            let owner = state.owner();
            assert_eq!(owner.in_progress_close_kind("running"), Some(kind));
            assert!(!owner.allows_live_submission("running"));
            assert_eq!(owner.projected_records()["running"].state, expected);
            drop(owner);
            assert!(state.close_is_requested("running"));
            assert_eq!(state.session_state("running"), Some(expected));
            drop(hold);
        }
    }

    fn state_with_reviewer_child(child: SessionState) -> mj_core::state::State {
        let mut state = mj_core::state::State::default();
        let record = runtime_test_session("child", "workspace", child);
        state.sessions.insert(record.id.clone(), record);
        state.subagents.insert(
            "child".into(),
            mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: mj_core::subagent::SubagentKind::Reviewer,
                reviewer_launch: None,
                child_session_id: "child".into(),
                parent_session_id: "parent".into(),
                task_name: "child".into(),
                profile_id: "codex".into(),
                model: None,
                effort: None,
                working_directory: std::path::PathBuf::new(),
                initial_prompt: String::new(),
                request_key: "child".into(),
                created_at: "now".into(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: false,
                orchestrator: false,
            }
            .into(),
        );
        state
    }

    /// Provisioning enters `StartupCleanup` before retrying a worker start
    /// that failed before publishing its socket, so the reviewer's session has
    /// not ended while it is there.
    // Hard-won: pre-push review of 2ac022d85/4aaf9274c: a reviewer whose worker start was being retried was reported ended
    #[test]
    fn a_reviewer_child_passing_through_startup_cleanup_has_not_ended() {
        let step = |from, to| {
            let before = state_with_reviewer_child(from);
            let after = state_with_reviewer_child(to);
            reviewer_child_end(&before, "child", after.sessions.get("child"))
        };
        assert_eq!(
            step(SessionState::Provisioning, SessionState::StartupCleanup),
            None
        );
        assert_eq!(
            step(SessionState::StartupCleanup, SessionState::Running),
            None
        );
        // Cleanup that gives up does end it.
        assert!(
            step(SessionState::StartupCleanup, SessionState::Error)
                .is_some_and(|reason| reason.contains("ended"))
        );
        assert!(step(SessionState::Running, SessionState::Stopped).is_some());
    }

    #[cfg(unix)]
    #[test]
    fn credential_staging_changes_are_observed_without_record_changes() {
        let root = tempfile::tempdir().unwrap();
        let profile = root.path().join("profile");
        let original = root.path().join("original");
        std::fs::create_dir(&original).unwrap();
        std::os::unix::fs::symlink(&original, &profile).unwrap();
        let mut state = mj_core::state::State::default();
        let mut active = runtime_test_session("active", "workspace", SessionState::Running);
        active.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: root.path().to_owned(),
        }));
        state.sessions.insert(active.id.clone(), active);
        let owner = RuntimeStateOwner::new(
            Controller {
                config: Config::default(),
                state,
            },
            Arc::new(|_, _| {}),
        );
        let inputs = owner.pollable_worker_inputs();
        assert!(inputs.staged_credentials().is_empty());
        std::fs::remove_file(&profile).unwrap();
        std::fs::create_dir(&profile).unwrap();
        assert_eq!(
            inputs.staged_credentials(),
            BTreeMap::from([(
                "active".into(),
                mj_controller::worker_client::StagedProfileOwnership::Owned
            )])
        );
        assert!(Arc::ptr_eq(&inputs, &owner.pollable_worker_inputs()));
        std::fs::remove_dir(&profile).unwrap();
        std::os::unix::fs::symlink(&original, &profile).unwrap();
        assert!(inputs.staged_credentials().is_empty());
    }

    #[test]
    fn credential_preparation_cannot_install_after_ownership_or_config_changes() {
        let mut state = mj_core::state::State::default();
        let mut active = runtime_test_session("active", "workspace", SessionState::Running);
        active.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: "/worker".into(),
        }));
        state.sessions.insert(active.id.clone(), active);
        let mut owner = RuntimeStateOwner::new(
            Controller {
                config: Config::default(),
                state,
            },
            Arc::new(|_, _| {}),
        );
        let inputs = owner.pollable_worker_inputs();
        assert!(
            Arc::ptr_eq(&inputs, &owner.pollable_worker_inputs()),
            "unchanged input records retain publication identity"
        );
        let closing = ClosingSnapshot::default();
        for connected in [false, true, false] {
            owner.publish_view(
                "active".into(),
                ManagedSessionView {
                    attention: Default::default(),
                    connected,
                    ..Default::default()
                },
            );
            assert!(
                Arc::ptr_eq(&inputs, &owner.pollable_worker_inputs()),
                "operational views cannot rebuild worker input records"
            );
        }
        let (publication, receiver) = tokio::sync::watch::channel(Vec::new());
        assert!(owner.install_credentials(&inputs, &closing, Vec::new(), &publication, None));
        assert!(
            !receiver.has_changed().unwrap(),
            "an unchanged target set publishes nothing"
        );
        let hold = owner
            .session_gate
            .acquire_close_kind("active", mj_core::state::move_machine::CloseKind::Close);
        assert!(!owner.install_credentials(&inputs, &closing, Vec::new(), &publication, None));
        drop(hold);
        assert!(Arc::ptr_eq(&inputs, &owner.pollable_worker_inputs()));
        owner.edit_sessions(|sessions| {
            sessions.get_mut("active").unwrap().state = SessionState::Parked;
        });
        assert!(!owner.install_credentials(&inputs, &closing, Vec::new(), &publication, None));
        let parked = owner.pollable_worker_inputs();
        owner.controller.config.profiles.insert(
            "new".into(),
            serde_json::from_value(serde_json::json!({"kind":"codex", "home":"/profile"})).unwrap(),
        );
        assert!(!owner.install_credentials(&parked, &closing, Vec::new(), &publication, None));
        assert!(
            !receiver.has_changed().unwrap(),
            "stale preparation never changes the published targets"
        );
    }

    // Hard-won: #1581: an unrelated session change discarded a whole delivery fan-out.
    #[test]
    fn credential_fanout_revalidates_only_the_session_whose_record_changed() {
        use mj_core::credentials::CredentialSyncTarget;

        let mut state = mj_core::state::State::default();
        let target = |id: &str| CredentialSyncTarget {
            session_id: id.into(),
            profile_id: "work".into(),
            harness: mj_core::config::HarnessKind::Codex,
            profile_home: "/profile".into(),
            skill_sources: mj_core::skills::SkillSources::for_home("/profile"),
            aws_credentials: None,
            skips_login_file_sync: false,
            github: Default::default(),
            sync_github_token: false,
            skills_scope: mj_core::skills::SkillsScope::Localhost,
            spec: mj_core::targets::CommandSpec::new("fixture", [id]),
        };
        for id in ["a", "b", "c"] {
            let mut record = runtime_test_session(id, "workspace", SessionState::Running);
            record.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
                worker_root: std::path::PathBuf::from("/worker").join(id),
            }));
            state.sessions.insert(id.into(), record);
        }
        let mut owner = RuntimeStateOwner::new(
            Controller {
                config: Config::default(),
                state,
            },
            Arc::new(|_, _| {}),
        );
        let prepared = owner.pollable_worker_inputs();
        let closing = ClosingSnapshot::default();
        let (published, receiver) = tokio::sync::watch::channel(Vec::new());
        owner.edit_sessions(|sessions| {
            sessions.get_mut("b").unwrap().state = SessionState::Checkpointing;
        });

        assert!(!owner.install_credentials(
            &prepared,
            &closing,
            vec![target("a"), target("b"), target("c")],
            &published,
            None,
        ));
        assert_eq!(&*receiver.borrow(), &[target("a"), target("c")]);
        let refreshed = owner.pollable_worker_inputs();
        assert!(owner.install_credentials(
            &refreshed,
            &closing,
            vec![target("a"), target("b"), target("c")],
            &published,
            None,
        ));
        assert_eq!(
            &*receiver.borrow(),
            &[target("a"), target("b"), target("c")]
        );
    }

    #[test]
    fn polling_visits_no_historical_records_at_any_history_size() {
        for historical in [100, 10_000, 100_000] {
            let mut state = mj_core::state::State::default();
            for index in 0..historical {
                let id = format!("history-{index:06}");
                state.sessions.insert(
                    id.clone(),
                    runtime_test_session(&id, "workspace", SessionState::Stopped),
                );
            }
            let mut active = runtime_test_session("active", "workspace", SessionState::Running);
            active.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
                worker_root: "/worker".into(),
            }));
            state.sessions.insert(active.id.clone(), active.clone());
            let mut owner = RuntimeStateOwner::new(
                Controller {
                    config: Config::default(),
                    state,
                },
                Arc::new(|_, _| {}),
            );
            crate::pollers::take_pollability_visits();
            let held = owner.pollable_worker_inputs();
            assert!(Arc::ptr_eq(&held, &owner.pollable_worker_inputs()));
            assert_eq!(held.ids, ["active"]);
            assert_eq!(held.records.sessions.len(), 1);
            assert_eq!(
                crate::pollers::take_pollability_visits(),
                0,
                "polling re-evaluated session history"
            );
            owner.edit_sessions(|sessions| {
                let record = sessions.get_mut("history-000000").unwrap();
                record.state = SessionState::Running;
                record.target = active.target.clone();
            });
            assert_eq!(
                crate::pollers::take_pollability_visits(),
                2,
                "only the changed record's before and after eligibility may be evaluated"
            );
            assert_eq!(
                owner.pollable_worker_inputs().ids,
                ["active", "history-000000"]
            );
            assert_eq!(
                held.records.sessions.len(),
                1,
                "a retained query snapshot changed"
            );
            assert_eq!(crate::pollers::take_pollability_visits(), 0);
        }
    }

    /// Only the transition into an ended state, or the record's removal, is
    /// reported, and only for reviewer children.
    // Hard-won: f61b30a62: a reviewer child's end never reached its open review
    #[test]
    fn a_reviewer_childs_end_is_reported_once_and_other_sessions_never() {
        use mj_core::subagent::SubagentKind;
        let mut state = mj_core::state::State::default();
        for id in ["reviewer", "worker", "plain"] {
            state.sessions.insert(
                id.into(),
                runtime_test_session(id, "workspace", SessionState::Running),
            );
        }
        for (id, kind) in [
            ("reviewer", SubagentKind::Reviewer),
            ("worker", SubagentKind::Worker),
        ] {
            let mut relation = super::super::tests::runtime_test_subagent(id, "parent");
            relation.kind = kind;
            state.subagents.insert(id.into(), relation.into());
        }
        let ended = Arc::new(Mutex::new(Vec::new()));
        let mut owner = RuntimeStateOwner::new(
            Controller {
                config: Config::default(),
                state,
            },
            {
                let ended = ended.clone();
                Arc::new(move |id: &str, reason| {
                    ended.lock().unwrap().push((id.to_owned(), reason))
                })
            },
        );
        let stop = |owner: &mut RuntimeStateOwner, state| {
            owner.edit_sessions(|sessions| {
                for id in ["reviewer", "worker", "plain"] {
                    sessions.get_mut(id).unwrap().state = state;
                }
            })
        };
        stop(&mut owner, SessionState::Closing);
        assert!(ended.lock().unwrap().is_empty(), "closing is not the end");
        stop(&mut owner, SessionState::Stopped);
        stop(&mut owner, SessionState::Error);
        assert_eq!(
            *ended.lock().unwrap(),
            [(
                "reviewer".to_owned(),
                "the reviewer's session ended (stopped)".to_owned()
            )],
            "one report, for the reviewer, at the transition"
        );
        owner.edit_sessions(|sessions| {
            sessions.remove("reviewer");
        });
        assert_eq!(
            ended.lock().unwrap().len(),
            1,
            "an ended session stays reported once"
        );
    }

    #[cfg(unix)]
    #[test]
    fn in_place_move_fences_credential_sync_until_restarted_or_cleared() {
        use mj_controller::controller::checkpoint::stand_in::LATCH_RELAY_SESSION;
        use mj_core::credentials::CredentialSyncTarget;

        let temp = tempfile::tempdir().unwrap();
        let worker_root = temp.path().join(LATCH_RELAY_SESSION);
        std::fs::create_dir_all(worker_root.join("profile")).unwrap();
        let mut state = mj_core::state::State::default();
        let mut record =
            runtime_test_session(LATCH_RELAY_SESSION, "workspace", SessionState::Running);
        record.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root,
        }));
        let mut config = Config::default();
        config.profiles.insert(
            "dest".into(),
            mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                "/dest-profile",
            ),
        );
        config.targets.insert(
            "local-bare".into(),
            mj_core::config::TargetTemplate::LocalBare,
        );
        record.target_template_id = "local-bare".into();
        state.sessions.insert(LATCH_RELAY_SESSION.into(), record);
        let mut owner = RuntimeStateOwner::new(
            Controller {
                config,
                state: state.clone(),
            },
            Arc::new(|_, _| {}),
        );
        let target = CredentialSyncTarget {
            session_id: LATCH_RELAY_SESSION.into(),
            profile_id: "work".into(),
            harness: mj_core::config::HarnessKind::Codex,
            profile_home: "/profile".into(),
            skill_sources: mj_core::skills::SkillSources::for_home("/profile"),
            aws_credentials: None,
            skips_login_file_sync: false,
            github: Default::default(),
            sync_github_token: false,
            skills_scope: mj_core::skills::SkillsScope::Localhost,
            spec: mj_core::targets::CommandSpec::new("fixture", [LATCH_RELAY_SESSION]),
        };
        let mut op = mj_controller::controller::move_session::test_fixtures::in_place_operation(
            &owner.controller,
            "dest",
        );

        let commit = |seq: u64, op: &mj_core::state::MoveOperation| {
            let mut moves = mj_core::snapshot_map::SnapshotMap::new();
            moves.insert(LATCH_RELAY_SESSION.into(), op.clone());
            Arc::new(mj_controller::database::CommittedState {
                retired_container_allocations: Default::default(),
                sequence: seq,
                state: state.clone(),
                moves,
                native_agents: Default::default(),
                startup_groups: Default::default(),
                subagent_reports: Default::default(),
                turns: Default::default(),
                wait_revisions: Default::default(),
            })
        };

        // Before store fence is captured: credential sync is admitted.
        owner.observe_committed(&commit(1, &op));
        let before = owner.pollable_worker_inputs();
        assert!(
            before
                .staged_credentials()
                .contains_key(LATCH_RELAY_SESSION)
        );
        assert!(before.session_is_current(&owner, LATCH_RELAY_SESSION));

        // Store fence captured while harness restart has not completed:
        // credential sync is excluded AND any in-flight preparation is rejected.
        op.in_place_state.fence_dispatch("store-1".into());
        owner.observe_committed(&commit(2, &op));
        let (published, receiver) = tokio::sync::watch::channel(Vec::new());
        assert!(!owner.install_credentials(
            &before,
            &ClosingSnapshot::default(),
            vec![target],
            &published,
            None,
        ));
        assert!(receiver.borrow().is_empty());
        let fenced = owner.pollable_worker_inputs();
        assert!(
            !fenced
                .staged_credentials()
                .contains_key(LATCH_RELAY_SESSION)
        );
        assert!(!fenced.session_is_current(&owner, LATCH_RELAY_SESSION));

        // Even after a Failed phase (e.g. crash/ambiguous failure while staged),
        // credential sync stays fenced until cleared or restarted.
        op.phase = mj_core::state::MovePhase::Failed;
        owner.observe_committed(&commit(3, &op));
        let failed = owner.pollable_worker_inputs();
        assert!(
            !failed
                .staged_credentials()
                .contains_key(LATCH_RELAY_SESSION)
        );
        assert!(!failed.session_is_current(&owner, LATCH_RELAY_SESSION));

        // Once harness restart completes (or store fence is cleared), sync resumes.
        op.in_place_state.mark_handoff_complete();
        owner.observe_committed(&commit(4, &op));
        let restarted = owner.pollable_worker_inputs();
        assert!(
            restarted
                .staged_credentials()
                .contains_key(LATCH_RELAY_SESSION)
        );
        assert!(restarted.session_is_current(&owner, LATCH_RELAY_SESSION));
    }
}
