use super::*;
use mj_controller::recovery_gate::SessionAdmission;
use mj_core::state::child_park_machine::{
    self, OwnerFacts, ParkAdmission, ParkAdmissionInput, UnparkAdmission, UnparkAdmissionInput,
    WorkerOwnerFacts,
};

pub(super) use mj_controller::recovery_gate::LifecycleOrigin;

#[derive(Debug)]
pub(super) struct ParkDeferred;

impl std::fmt::Display for ParkDeferred {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("worker lifecycle is busy")
    }
}
impl std::error::Error for ParkDeferred {}

pub(super) struct LifecycleStart {
    pub(super) origin: LifecycleOrigin,
    pub(super) resume_workspace_id: Option<String>,
    pub(super) request_key: Option<String>,
    /// The control the caller keeps to cancel or commit the operation; a new
    /// one when the caller does not need it.
    pub(super) control: Option<LifecycleControl>,
    pub(super) phase: LifecyclePhase,
    pub(super) move_operation_id: Option<String>,
    /// Admit this operation only while no handoff drains, under this label.
    /// Work nobody asked for, which the next daemon starts again, uses it;
    /// anything a person asked for holds the handoff instead.
    pub(super) deferrable_admission: Option<&'static str>,
    /// The requester was already answered "accepted" and holds handoff
    /// admission for this operation, as an accepted destroy does (#1191). A
    /// draining daemon answers a queued request "not started" so its client
    /// retries; it must not say that to this one. It queues and preempts
    /// through the drain, and the stop or handoff waits for it under the
    /// bound of the admission it holds.
    pub(super) holds_through_drain: bool,
}

impl LifecycleStart {
    pub(super) fn automatic(mut self) -> Self {
        self.origin = LifecycleOrigin::Automatic;
        self
    }

    pub(super) fn holding_through_drain(mut self) -> Self {
        self.holds_through_drain = true;
        self
    }

    pub(super) fn request(
        key: String,
        workspace: Option<String>,
        control: Option<LifecycleControl>,
    ) -> Self {
        Self {
            origin: LifecycleOrigin::Person,
            resume_workspace_id: workspace,
            request_key: Some(key),
            control,
            phase: LifecyclePhase::Executing,
            move_operation_id: None,
            deferrable_admission: None,
            holds_through_drain: false,
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum AdmissionMode {
    /// Identical selections join running work; a completed attempt may retry.
    FreshRequest,
    /// Durable caller keys also identify a previously completed request.
    Replay,
    /// A coordinator's finished-child park declines instead of preempting.
    HousekeepingPark,
}

struct LifecycleAdmissionOptions {
    queued: bool,
    mode: AdmissionMode,
    acceptance: Option<LifecycleAcceptance>,
    permanent_close: bool,
}

/// A lifecycle's work with its closure and future types erased. The
/// admission functions below are large, and as generic functions they were
/// compiled again for each of the 109 closures passed to them; taking the work
/// boxed, they are compiled once. The entry points box it.
type LifecycleWork = Box<
    dyn FnOnce(
            Arc<RuntimeState>,
            String,
            LifecycleControl,
            SessionAdmission,
        ) -> std::pin::Pin<
            Box<dyn std::future::Future<Output = Result<DaemonLifecycleResult>> + Send>,
        > + Send,
>;

fn move_lifecycle_request(kind: LifecycleKind) -> mj_core::state::move_machine::LifecycleRequest {
    use mj_core::state::move_machine::LifecycleRequest;
    match kind {
        LifecycleKind::Move => LifecycleRequest::Move,
        LifecycleKind::Suspend => LifecycleRequest::Suspend,
        LifecycleKind::Restart => LifecycleRequest::Restart,
        LifecycleKind::ForceDestroy => LifecycleRequest::ForceDestroy,
        LifecycleKind::DestroyStopped | LifecycleKind::ArchiveStopped => {
            LifecycleRequest::DestroyStopped
        }
        LifecycleKind::StopSubagent => LifecycleRequest::StopSubagent,
        LifecycleKind::Park => LifecycleRequest::ChildHandback,
        _ => LifecycleRequest::Other,
    }
}

fn boxed_lifecycle_work<F, Fut>(work: F) -> LifecycleWork
where
    F: FnOnce(Arc<RuntimeState>, String, LifecycleControl, SessionAdmission) -> Fut
        + Send
        + 'static,
    Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
{
    Box::new(move |state, session_id, control, admission| {
        Box::pin(work(state, session_id, control, admission))
    })
}

impl RuntimeState {
    pub(super) async fn start_or_join_lifecycle<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        work: F,
    ) -> Result<LifecycleWatch>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.start_or_join_lifecycle_for_workspace(session_id, kind, None, work)
            .await
    }

    pub(super) async fn start_automatic_lifecycle<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        work: F,
    ) -> Result<LifecycleWatch>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        let mut start = LifecycleStart::request(String::new(), None, None);
        start.request_key = None;
        start.origin = LifecycleOrigin::Automatic;
        self.admit_lifecycle(session_id, kind, start, work).await
    }

    pub(super) async fn start_or_join_lifecycle_for_workspace<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        resume_workspace_id: Option<String>,
        work: F,
    ) -> Result<LifecycleWatch>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.start_or_join_lifecycle_with_key(session_id, kind, resume_workspace_id, None, work)
            .await
    }

    pub(super) async fn start_or_join_lifecycle_with_key<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        resume_workspace_id: Option<String>,
        request_key: Option<String>,
        work: F,
    ) -> Result<LifecycleWatch>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.start_or_join_lifecycle_controlled(
            session_id,
            kind,
            resume_workspace_id,
            request_key,
            None,
            work,
        )
        .await
    }

    pub(super) async fn start_or_join_lifecycle_controlled<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        resume_workspace_id: Option<String>,
        request_key: Option<String>,
        control: Option<LifecycleControl>,
        work: F,
    ) -> Result<LifecycleWatch>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.admit_lifecycle(
            session_id,
            kind,
            LifecycleStart {
                origin: if matches!(
                    kind,
                    LifecycleKind::Cleanup
                        | LifecycleKind::StartupCleanup
                        | LifecycleKind::Park
                        | LifecycleKind::Unpark
                        | LifecycleKind::StopSubagent
                ) {
                    LifecycleOrigin::Automatic
                } else {
                    LifecycleOrigin::Person
                },
                resume_workspace_id,
                request_key,
                control,
                phase: LifecyclePhase::Executing,
                move_operation_id: None,
                deferrable_admission: (kind == LifecycleKind::ArchiveStopped)
                    .then_some("archive stopped session"),
                holds_through_drain: false,
            },
            work,
        )
        .await
    }

    pub(super) async fn admit_lifecycle<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        start: LifecycleStart,
        work: F,
    ) -> Result<LifecycleWatch>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.admit_lifecycle_mode(
            session_id,
            kind,
            start,
            None,
            AdmissionMode::Replay,
            false,
            boxed_lifecycle_work(work),
        )
        .await
        .map(|started| started.result)
    }

    pub(super) async fn admit_prepared_lifecycle<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        start: LifecycleStart,
        acceptance: Option<LifecycleAcceptance>,
        work: F,
    ) -> Result<StartedLifecycle>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.admit_lifecycle_mode(
            session_id,
            kind,
            start,
            acceptance,
            AdmissionMode::FreshRequest,
            false,
            boxed_lifecycle_work(work),
        )
        .await
    }

    pub(super) async fn admit_permanent_close_lifecycle<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        start: LifecycleStart,
        acceptance: Option<LifecycleAcceptance>,
        replay: bool,
        work: F,
    ) -> Result<StartedLifecycle>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        self.admit_lifecycle_mode(
            session_id,
            kind,
            start,
            acceptance,
            if replay {
                AdmissionMode::Replay
            } else {
                AdmissionMode::FreshRequest
            },
            true,
            boxed_lifecycle_work(work),
        )
        .await
    }

    // A typed future breaks the supervision cycle: a completed lifecycle may
    // start its deferred cleanup through this same admission entry.
    #[allow(clippy::too_many_arguments)]
    fn admit_lifecycle_mode(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        start: LifecycleStart,
        acceptance: Option<LifecycleAcceptance>,
        mode: AdmissionMode,
        permanent_close: bool,
        work: LifecycleWork,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<StartedLifecycle>> + Send + '_>>
    {
        let refused_session_id = session_id.clone();
        let admission = Box::pin(async move {
            let mut revisions = self.revisions.subscribe();
            let ticket = Arc::new(());
            let _queued = LifecycleIntent {
                state: self.clone(),
                session_id: session_id.clone(),
                ticket: ticket.clone(),
            };
            let request = move_lifecycle_request(kind);
            let preempt = mj_core::state::move_machine::lifecycle_preempts(
                start.origin == LifecycleOrigin::Person,
                request,
            );
            {
                let mut owner = self.owner();
                owner.ensure_available()?;
                if start.origin == LifecycleOrigin::Automatic {
                    if mode == AdmissionMode::HousekeepingPark
                        && child_park_machine::park_admission(&ParkAdmissionInput {
                            owner: Some(OwnerFacts {
                                intent_queued: owner.lifecycle_intents.contains_key(&session_id),
                                lifecycle_running: owner
                                    .lifecycle
                                    .get(&session_id)
                                    .is_some_and(|active| active.is_running()),
                            }),
                            worker: WorkerOwnerFacts::default(),
                        }) != ParkAdmission::Admit
                    {
                        return Err(ParkDeferred.into());
                    }
                    ensure!(
                        !owner.lifecycle_intents.contains_key(&session_id),
                        "a person's lifecycle request is waiting for session {session_id}"
                    );
                }
                let queue = owner
                    .lifecycle_intents
                    .entry(session_id.clone())
                    .or_default();
                if preempt {
                    // Destroy is the escape hatch, ahead of ordinary FIFO intents.
                    queue.push_front(ticket.clone());
                } else {
                    queue.push_back(ticket.clone());
                }
            }
            let yields_to_drain = !start.holds_through_drain;
            let mut previous = String::new();
            let mut waited = false;
            let mut mode = mode;
            loop {
                if let Some(control) = &start.control {
                    ensure!(
                        !control.cancelled.load(Ordering::Acquire),
                        "operation cancelled while waiting for lifecycle admission"
                    );
                }
                let waiting = {
                    let mut owner = self.owner();
                    owner.ensure_available()?;
                    let first = owner
                        .lifecycle_intents
                        .get(&session_id)
                        .and_then(|queue| queue.front())
                        .is_some_and(|front| Arc::ptr_eq(front, &ticket));
                    let child_close = kind == LifecycleKind::Suspend
                        && owner.controller().state.subagents.contains_key(&session_id);
                    if let Some(active) = owner
                        .lifecycle
                        .get_mut(&session_id)
                        .filter(|active| active.is_running())
                    {
                        let identical = active.is_joinable()
                            && active
                                .check_request(
                                    &session_id,
                                    kind,
                                    start.request_key.as_deref(),
                                    start.resume_workspace_id.as_deref(),
                                    child_close,
                                    permanent_close,
                                )
                                .is_ok();
                        use mj_core::state::move_machine::{
                            AdmissionInput, ContendedAdmission, admit,
                        };
                        let decision = admit(AdmissionInput {
                            request,
                            identical,
                            person: start.origin == LifecycleOrigin::Person,
                            first,
                            active_automatic: active.origin == LifecycleOrigin::Automatic,
                            active_committed: active.control.is_committed(),
                        });
                        if decision == ContendedAdmission::Join {
                            return self.admit_lifecycle_locked(
                                &mut owner,
                                session_id,
                                kind,
                                start,
                                LifecycleAdmissionOptions {
                                    queued: waited && yields_to_drain,
                                    mode,
                                    acceptance,
                                    permanent_close,
                                },
                                work,
                            );
                        } else {
                            // A cancelled attempt cannot satisfy this request, even
                            // after its result is retained for durable replay.
                            if active.control.cancel_accepted() {
                                mode = AdmissionMode::FreshRequest;
                            }
                            ensure!(
                                decision != ContendedAdmission::Refuse,
                                "another lifecycle operation is already running for session {session_id}"
                            );
                            if decision == ContendedAdmission::Preempt {
                                (
                                    None,
                                    None,
                                    Some(super::resume::LifecyclePreemption::begin(
                                        active,
                                        &session_id,
                                    )),
                                )
                            } else {
                                if decision == ContendedAdmission::CancelAutomaticAndWait {
                                    active.request_cancel(
                                        &session_id,
                                        "person's lifecycle request superseded automatic work",
                                    );
                                }
                                (
                                    Some(active.result.clone()),
                                    Some((active.operation_id.clone(), active.kind)),
                                    None,
                                )
                            }
                        }
                    } else if first {
                        return self.admit_lifecycle_locked(
                            &mut owner,
                            session_id,
                            kind,
                            start,
                            LifecycleAdmissionOptions {
                                queued: waited && yields_to_drain,
                                mode,
                                acceptance,
                                permanent_close,
                            },
                            work,
                        );
                    } else {
                        (None, None, None)
                    }
                };
                let (result, holder, preemption) = waiting;
                if let Some(preemption) = preemption {
                    waited = true;
                    tokio::select! {
                        biased;
                        () = mj_controller::upgrade::gate().wait_until_draining(), if yields_to_drain => {
                            return Err(Refusal::precondition("daemon upgrade handoff is waiting; the queued lifecycle request was not started")
                                .with_code(mj_controller::upgrade::HANDOFF_REFUSAL_CODE).into());
                        }
                        result = preemption.wait(self, &session_id) => { result?; }
                    }
                    continue;
                }
                waited = true;
                if let Some((operation_id, kind)) = holder {
                    use mj_controller::upgrade::Describe;
                    let detail = LifecycleHold {
                        state: Arc::downgrade(self),
                        session_id: session_id.clone(),
                        operation_id,
                        kind,
                    }
                    .describe();
                    let notice = format!(
                        "Waiting for {}{}",
                        detail.subject,
                        detail
                            .stage
                            .map(|stage| format!(": {stage}"))
                            .unwrap_or_default()
                    );
                    if notice != previous {
                        self.push_notice(&session_id, notice.clone());
                        previous = notice;
                    }
                }
                let cancellation = async {
                    match &start.control {
                        Some(control) => {
                            mj_controller::recovery_gate::wait_until_cancelled(&control.cancelled)
                                .await
                        }
                        None => std::future::pending::<()>().await,
                    }
                };
                tokio::select! {
                    biased;
                    () = mj_controller::upgrade::gate().wait_until_draining(), if yields_to_drain => {
                        return Err(Refusal::precondition("daemon upgrade handoff is waiting; the queued lifecycle request was not started")
                            .with_code(mj_controller::upgrade::HANDOFF_REFUSAL_CODE).into());
                    }
                    _ = async { if let Some(result) = result { let _ = Self::wait_lifecycle_result(result).await; } else { std::future::pending::<()>().await; } } => {}
                    changed = revisions.changed() => { changed?; }
                    () = cancellation => {}
                }
            }
        });
        Box::pin(async move {
            let admitted = admission.await;
            // A suspend refused here never reaches the lifecycle task, whose
            // completion logs the refusals that happen after admission.
            if kind == LifecycleKind::Suspend
                && let Err(error) = &admitted
            {
                tracing::info!(session_id = %refused_session_id, ?kind, %error, "suspend refused");
            }
            admitted
        })
    }

    fn admit_lifecycle_locked(
        self: &Arc<Self>,
        lifecycle_owner: &mut super::owner::RuntimeStateOwner,
        session_id: String,
        kind: LifecycleKind,
        start: LifecycleStart,
        options: LifecycleAdmissionOptions,
        work: LifecycleWork,
    ) -> Result<StartedLifecycle> {
        let LifecycleAdmissionOptions {
            queued,
            mode,
            acceptance,
            permanent_close,
        } = options;
        let LifecycleStart {
            origin,
            resume_workspace_id,
            request_key,
            control,
            mut phase,
            move_operation_id,
            deferrable_admission,
            holds_through_drain,
        } = start;
        // Shutdown closes the session gate before snapshotting this registry
        // under the same owner lock. Cleanup must be registered before that
        // snapshot or stay pending for the replacement daemon.
        if kind == LifecycleKind::Cleanup && self.session_gate.is_closed() {
            return Err(Refusal::precondition(
                "daemon is shutting down; deferred cleanup remains pending",
            )
            .with_code(mj_controller::upgrade::HANDOFF_REFUSAL_CODE)
            .into());
        }
        let mut work = Some(work);
        let mut superseded_restart_intent = None;
        let (result, receipt, acceptance, destroy_admission) = {
            lifecycle_owner.ensure_available()?;
            // The wake is decided here, under the lock that orders it against a
            // close's registration. The caller's earlier snapshot is only an
            // early answer: a close can register between the two.
            if kind == LifecycleKind::Unpark
                && child_park_machine::unpark_admission(&UnparkAdmissionInput {
                    close_requested: lifecycle_owner
                        .in_progress_close_kind(&session_id)
                        .is_some(),
                }) != UnparkAdmission::Admit
            {
                return Err(Refusal::precondition(format!(
                    "sub-agent {session_id} is closing; its worker was not started"
                ))
                .into());
            }
            ensure!(
                mj_core::state::move_machine::lifecycle_allowed_with_pending_move_queue(
                    move_lifecycle_request(kind)
                ) || !mj_controller::controller::move_session::move_has_pending_queue(&session_id),
                "Move queue admission is incomplete; retry Move on the same destination before another lifecycle operation"
            );
            if kind == LifecycleKind::Move
                && lifecycle_owner
                    .committed()
                    .and_then(|state| state.moves.get(&session_id))
                    .is_some_and(|operation| {
                        move_operation_id.as_ref() == Some(&operation.operation_id)
                            && operation.queue_admission_started
                            && !operation.queue_admission_finished
                    })
            {
                phase = LifecyclePhase::MovingDestination;
            }

            let durable = durable_session_state(lifecycle_owner.controller(), &session_id);
            if kind == LifecycleKind::Resume
                && lifecycle_owner
                    .in_progress_close_kind(&session_id)
                    .is_some()
            {
                return Err(Refusal::precondition(
                    "session is closing; retry Resume after close completes",
                )
                .into());
            }
            // Every close of a child has the same effect. Startup recovery
            // has no caller key, while a replay has its durable MCP key; they
            // must join the same owner under this lock rather than compete.
            let child_close = kind == LifecycleKind::Suspend
                && lifecycle_owner
                    .controller()
                    .state
                    .subagents
                    .contains_key(&session_id);
            // Review children borrow an existing workspace. Other creates can
            // spend longer than the stall bound cloning or pulling an image.
            let watch_create_stall = kind == LifecycleKind::Create
                && lifecycle_owner
                    .controller()
                    .state
                    .subagents
                    .get(&session_id)
                    .is_some_and(|child| child.kind == mj_core::subagent::SubagentKind::Reviewer);
            let lifecycle = &mut lifecycle_owner.lifecycle;
            // Completion releases ownership under this same lock. Retained
            // results answer identical retries; they cannot block a fresh
            // request just because its original waiter disappeared.
            // An Unpark has no replay key. A later wake of a parked child
            // retries even when the previous caller dropped its result.
            let completed_other_request = lifecycle.get(&session_id).is_some_and(|active| {
                mj_core::state::move_machine::completed_receipt_is_superseded(
                    active.is_running(),
                    mode == AdmissionMode::FreshRequest,
                    active.kind == kind,
                    active.request_key == request_key
                        && (!permanent_close || active.permanent_close),
                    matches!(
                        kind,
                        LifecycleKind::Unpark | LifecycleKind::UpgradeContainer
                    ),
                )
            });
            if completed_other_request {
                ensure!(
                    !lifecycle
                        .get(&session_id)
                        .is_some_and(|active| active.kind == LifecycleKind::UpgradeContainer
                            && active.restart_intent.is_some()
                            && active.control.is_committed())
                        || matches!(
                            kind,
                            LifecycleKind::UpgradeContainer
                                | LifecycleKind::ForceDestroy
                                | LifecycleKind::DestroyStopped
                        ),
                    "an interrupted container upgrade retains its source and storage; retry that upgrade or explicitly destroy the session"
                );
                if mode != AdmissionMode::HousekeepingPark {
                    superseded_restart_intent = lifecycle.remove(&session_id).and_then(|active| {
                        (kind != LifecycleKind::UpgradeContainer)
                            .then_some(active.restart_intent)
                            .flatten()
                    });
                }
            }
            if let Some(active) = lifecycle
                .get(&session_id)
                .filter(|_| !completed_other_request)
            {
                active.check_request(
                    &session_id,
                    kind,
                    request_key.as_deref(),
                    resume_workspace_id.as_deref(),
                    child_close,
                    permanent_close,
                )?;
                let destroy_admission = (kind == LifecycleKind::ForceDestroy)
                    .then(|| {
                        active
                            .upgrade_work
                            .lock()
                            .unwrap_or_else(std::sync::PoisonError::into_inner)
                            .clone()
                    })
                    .flatten();
                (
                    active.result.clone(),
                    LifecycleReceipt {
                        session_id: session_id.clone(),
                        operation_id: active.operation_id.clone(),
                    },
                    active.acceptance.clone(),
                    destroy_admission,
                )
            } else {
                // A destroy is waited for by a stop or handoff, up to a bound;
                // other lifecycles hold the handoff until they finish.
                // The operation's own id is also what a failure reports as its
                // reference, so a person holding "the suspension did not finish"
                // can find the daemon-log entry that says why.
                let operation_reference = new_command_id("lifecycle")?;
                // The wait notice asks the lifecycle registry for the stage
                // when it renders; the gate keeps no copy.
                let describer: Arc<dyn mj_controller::upgrade::Describe> =
                    Arc::new(LifecycleHold {
                        state: Arc::downgrade(self),
                        session_id: session_id.clone(),
                        operation_id: operation_reference.clone(),
                        kind,
                    });
                // Create and deferred cleanup restart from durable state.
                // They take short admission only to settle their records.
                let resumable = matches!(kind, LifecycleKind::Create | LifecycleKind::Cleanup);
                let admit = || -> Result<mj_controller::upgrade::Work> {
                    Ok(if let Some(label) = deferrable_admission {
                        mj_controller::upgrade::activity_unless_draining_described(
                            label, describer,
                        )?
                    } else if kind == LifecycleKind::StartupCleanup {
                        mj_controller::upgrade::activity_unless_draining_described(
                            "failed startup cleanup",
                            describer,
                        )?
                    } else if kind == LifecycleKind::ForceDestroy {
                        if queued || (origin == LifecycleOrigin::Person && !holds_through_drain) {
                            mj_controller::upgrade::destroy_activity_unless_draining(&session_id)?
                        } else {
                            mj_controller::upgrade::destroy_activity(&session_id)?
                        }
                    } else if mode == AdmissionMode::HousekeepingPark {
                        mj_controller::upgrade::activity_unless_draining_described(
                            "subagent park admission",
                            describer,
                        )
                        .map_err(|_| ParkDeferred)?
                    } else if kind == LifecycleKind::Unpark {
                        mj_controller::upgrade::activity_unless_draining_described(
                            "subagent unpark admission",
                            describer,
                        )?
                    } else {
                        let label = if child_close {
                            "subagent close admission"
                        } else {
                            "session lifecycle"
                        };
                        if queued || (origin == LifecycleOrigin::Person && !holds_through_drain) {
                            mj_controller::upgrade::activity_unless_draining_described(
                                label, describer,
                            )?
                        } else {
                            mj_controller::upgrade::activity_described(label, describer)?
                        }
                    })
                };
                let _queued_create_admission = if kind == LifecycleKind::Create && queued {
                    Some(mj_controller::upgrade::activity_unless_draining(
                        "queued create admission",
                    )?)
                } else {
                    None
                };
                // The registry lock and the admission decision together
                // serialize Park against lifecycle operations and worker
                // replacement. A park never preempts a worker owner, it
                // defers. `park_admission` decides after each fact, and a
                // fact is read only once the earlier ones passed: the gate,
                // then the durable intent, then the memory slot, then handoff
                // admission.
                let mut park_admission = None;
                let admitted = if resumable {
                    None
                } else if mode == AdmissionMode::HousekeepingPark {
                    let defers = |worker: WorkerOwnerFacts| {
                        child_park_machine::park_admission(&ParkAdmissionInput {
                            owner: None,
                            worker,
                        }) != ParkAdmission::Admit
                    };
                    let mut facts = WorkerOwnerFacts::default();
                    let gate = self
                        .session_gate
                        .try_enter_foreground(&session_id, "park", origin);
                    facts.gate_admits = Some(gate.is_ok());
                    if defers(facts) {
                        return Err(ParkDeferred.into());
                    }
                    facts.restart_intent =
                        Some(mj_controller::database::load_worker_restart(&session_id)?.is_some());
                    if defers(facts) {
                        return Err(ParkDeferred.into());
                    }
                    let memory = self
                        .session_gate
                        .project_memory_sync_slot(&session_id)
                        .try_exclusive();
                    facts.memory_slot_free = Some(memory.is_some());
                    if defers(facts) {
                        return Err(ParkDeferred.into());
                    }
                    let work = admit();
                    facts.draining = Some(work.is_err());
                    match (defers(facts), gate, memory, work) {
                        (false, Ok(gate), Some(memory), Ok(work)) => {
                            park_admission = Some((gate, memory));
                            Some(work)
                        }
                        _ => return Err(ParkDeferred.into()),
                    }
                } else {
                    Some(admit()?)
                };
                if completed_other_request && mode == AdmissionMode::HousekeepingPark {
                    // A deferral must leave the old result and its durable
                    // Restart owner intact. All Park admission checks have
                    // passed, so this locked decision can supersede it now.
                    superseded_restart_intent = lifecycle
                        .remove(&session_id)
                        .and_then(|active| active.restart_intent);
                }
                let destroy_admission = (kind == LifecycleKind::ForceDestroy)
                    .then(|| admitted.clone())
                    .flatten();
                let upgrade_work = Arc::new(Mutex::new(admitted));
                let control = control.unwrap_or_default();
                // Decided under the owner lock, before anyone else can see the
                // control, so a cancel can never be accepted first.
                if lifecycle_starts_committed(kind, durable)
                    // Automatic teardown completes an already accepted stop;
                    // there is no rollback once it owns the environment.
                    || (origin == LifecycleOrigin::Automatic && kind.is_teardown())
                    || (kind == LifecycleKind::UpgradeContainer
                        && matches!(phase, LifecyclePhase::RetiringContainer))
                {
                    control.grant_commit();
                }
                let operation_control = control.clone();
                let cancelled = control.cancelled.clone();
                let (result_tx, result_rx) = tokio::sync::watch::channel(None);
                let immediate_acceptance = acceptance.is_none();
                let acceptance =
                    acceptance.unwrap_or_else(|| tokio::sync::watch::channel(Some(Ok(()))).1);
                let stall_progress_changed = (watch_create_stall || kind == LifecycleKind::Unpark)
                    .then(|| Arc::new(tokio::sync::Notify::new()));
                lifecycle.insert(
                    session_id.clone(),
                    ActiveLifecycle {
                        close_hold: (kind == LifecycleKind::Suspend
                            && permanent_close
                            && immediate_acceptance)
                            .then(|| {
                                self.session_gate.acquire_close_kind(
                                    &session_id,
                                    mj_core::state::move_machine::CloseKind::Close,
                                )
                            }),
                        permanent_close,
                        origin,
                        move_operation_id: move_operation_id.clone(),
                        restart_intent: None,
                        upgrade_work: upgrade_work.clone(),
                        phase,
                        operation_id: operation_reference.clone(),
                        control,
                        kind,
                        started_at_epoch_seconds: epoch_seconds(),
                        active_stages: BTreeMap::new(),
                        progress: LifecycleProgress {
                            stall_progress_changed: stall_progress_changed.clone(),
                            ..LifecycleProgress::new()
                        },
                        resume_workspace_id,
                        resume_destination: None,
                        notice: None,
                        request_key,
                        _move_guard: (kind == LifecycleKind::Move)
                            .then(|| MoveMutationGuard::reserve(&session_id))
                            .transpose()?,
                        result: result_rx.clone(),
                        acceptance: acceptance.clone(),
                    },
                );
                self.publish_revision();
                let state = Arc::clone(self);
                let operation_session_id = session_id.clone();
                let receipt = LifecycleReceipt {
                    session_id: session_id.clone(),
                    operation_id: operation_reference.clone(),
                };
                let operation = work.take().expect("new lifecycle operation has work");
                let completed_channel = result_rx.clone();
                mj_core::runtime::spawn(async move {
                    let _upgrade_work = LifecycleAdmission(upgrade_work);
                    let operation_state = state.clone();
                    let operation_id = operation_session_id.clone();
                    // The operation waits synchronously for target commands,
                    // archive copies and similar I/O. It runs on its own
                    // blocking-pool thread so those waits never hold one of
                    // the async workers that serve every other request. This
                    // task keeps the admission and publishes the result; the
                    // daemon's `blocking` helper is not used because it would
                    // add an admission hold of its own.
                    let cleanup_state = state.clone();
                    let executor = DaemonStageReportingExecutor::new(
                        operation_control.executor(),
                        operation_state.clone(),
                        operation_id.clone(),
                    );
                    let (park_admission, park_memory_guard) = match park_admission {
                        Some((admission, guard)) => (Some(admission), Some(guard)),
                        None => (None, None),
                    };
                    let foreground = async {
                        if let Some(admission) = park_admission {
                            return Ok(admission);
                        }
                        if kind == LifecycleKind::Unpark {
                            executor.begin_resumable_work()?;
                        }
                        operation_state
                            .session_gate
                            .enter_foreground(
                                &operation_id,
                                if kind == LifecycleKind::Move
                                    && origin == LifecycleOrigin::Automatic
                                {
                                    "automatic Move"
                                } else {
                                    kind.label()
                                },
                                origin,
                                &cancelled,
                                &executor,
                            )
                            .await
                    }
                    .await;
                    let mut foreground_hold = None;
                    let mut result = match foreground {
                        // A Move cancelled before it owned the session did no
                        // source work. It ends as it does when the cancel
                        // lands in the startup delivery wait below: cancelled,
                        // not failed.
                        Err(_)
                            if kind == LifecycleKind::Move && cancelled.load(Ordering::Acquire) =>
                        {
                            Ok(DaemonLifecycleResult::Done)
                        }
                        Err(error) => Err(LifecycleFailure::of(&error)),
                        Ok(admission) => {
                            if watch_create_stall
                                && let Some(active) =
                                    state.owner().lifecycle.get_mut(&operation_session_id)
                            {
                                active.progress.last_stage_change = tokio::time::Instant::now();
                            }
                            foreground_hold = Some(admission.clone());
                            let session_admission = SessionAdmission::Foreground(admission);
                            let mut executing = mj_core::runtime::spawn_off_async_workers(
                                async move {
                                    if let Some(intent_id) = superseded_restart_intent {
                                        if matches!(
                                            kind,
                                            LifecycleKind::ForceDestroy
                                                | LifecycleKind::DestroyStopped
                                        ) && let Some(plan) =
                                            mj_controller::database::load_session_restarts()?
                                                .into_iter()
                                                .find(|intent| {
                                                    intent.session_id == operation_id
                                                        && intent.operation_id == intent_id
                                                })
                                                .and_then(|intent| intent.container_upgrade)
                                            && let Err(error) = plan.retire_backup_for_destroy(
                                                &operation_id,
                                                &ProcessExecutor,
                                            )
                                        {
                                            if kind != LifecycleKind::ForceDestroy {
                                                return Err(error);
                                            }
                                            tracing::warn!(session_id = %operation_id, error = format!("{error:#}"), "Destroy could not remove retained container upgrade resources");
                                            cleanup_state.push_public_notice(&operation_id, format!("Cleanup of retained container upgrade resources failed during Destroy for session {operation_id}. Resources may remain; details are in the daemon logs."));
                                        }
                                        cleanup_state
                                            .release_restart_intent(&operation_id, &intent_id)
                                            .await?;
                                    }
                                    // Move was already published under the lifecycle owner.
                                    // Any earlier startup submit must settle before source
                                    // sealing; later startup submits see that same owner.
                                    let _startup_delivery = if kind == LifecycleKind::Move {
                                        let admission = operation_state
                                            .startup_delivery_gate(&operation_id)
                                            .lock_owned();
                                        tokio::pin!(admission);
                                        loop {
                                            if cancelled.load(Ordering::Acquire) {
                                                return Ok(DaemonLifecycleResult::Done);
                                            }
                                            tokio::select! {
                                                guard = &mut admission => break Some(guard),
                                                () = tokio::time::sleep(Duration::from_millis(100)) => {}
                                            }
                                        }
                                    } else {
                                        None
                                    };
                                    let worker_owner =
                                        mj_controller::worker_lifecycle::WorkerPermit::acquire(
                                            &operation_id,
                                            &session_admission,
                                        )?;
                                    worker_owner
                                        .scope(operation(
                                            operation_state,
                                            operation_id,
                                            operation_control,
                                            session_admission,
                                        ))
                                        .await
                                },
                            );
                            let (completed, stall) = if let Some(started) = stall_progress_changed {
                                // The same task supervises the command and its
                                // stall check. The caller may drop its waiter.
                                tokio::select! {
                                    biased;
                                    completed = &mut executing => (completed, None),
                                    stall = state.watch_lifecycle_stall(&operation_session_id, kind, &started) => {
                                        // Cancellation owns process teardown;
                                        // retain admission until the work unwinds.
                                        (executing.await, stall)
                                    }
                                }
                            } else {
                                (executing.await, None)
                            };
                            let result = match completed {
                                Ok(Ok(result)) => {
                                    result.map_err(|error| LifecycleFailure::of(&error))
                                }
                                Ok(Err(shutdown)) => Err(LifecycleFailure::internal(format!(
                                    "daemon lifecycle stopped: {shutdown:#}"
                                ))),
                                Err(error) => Err(LifecycleFailure::internal(format!(
                                    "daemon lifecycle task failed: {error}"
                                ))),
                            };
                            if let Some(stall) = stall {
                                let detail = match result {
                                    Ok(_) => stall,
                                    Err(failure) => format!("{stall}: {}", failure.detail),
                                };
                                Err(LifecycleFailure::internal(detail))
                            } else {
                                result
                            }
                        }
                    };
                    if matches!(
                        kind,
                        LifecycleKind::Restart | LifecycleKind::UpgradeContainer
                    ) {
                        // End cancellation and decide durable release under the
                        // same owner lock, before another lifecycle can enter.
                        let release_intent = {
                            let mut owner = state.owner();
                            let active = owner
                                .lifecycle
                                .get_mut(&operation_session_id)
                                .expect("Restart owns its lifecycle until completion");
                            let user_cancelled = active.cancelled_restart_releases_intent();
                            active.phase = LifecyclePhase::CompletingRestart;
                            user_cancelled
                                .then(|| active.restart_intent.clone())
                                .flatten()
                        };
                        if let Some(intent_id) = release_intent
                            && let Err(error) = state
                                .release_restart_intent(&operation_session_id, &intent_id)
                                .await
                        {
                            result = Err(LifecycleFailure::of(&error));
                        }
                    }
                    // Cancelling a pending upgrade changes no environment.
                    // Once its durable intent is released, cancellation is a
                    // successful outcome rather than a session failure.
                    if kind == LifecycleKind::UpgradeContainer
                        && state
                            .owner()
                            .lifecycle
                            .get(&operation_session_id)
                            .is_some_and(|active| {
                                active.control.cancel_accepted() && active.restart_intent.is_none()
                            })
                    {
                        result = Ok(DaemonLifecycleResult::Done);
                    }
                    let handed_off_lifecycle = matches!(
                        kind,
                        LifecycleKind::Suspend
                            | LifecycleKind::Restart
                            | LifecycleKind::UpgradeContainer
                            | LifecycleKind::Create
                            | LifecycleKind::Cleanup
                            | LifecycleKind::ArchiveStopped
                    ) && state
                        .owner()
                        .lifecycle
                        .get(&operation_session_id)
                        .is_some_and(|active| active.control.stopped_for_shutdown());
                    if handed_off_lifecycle && kind == LifecycleKind::Cleanup {
                        // The replacement owns the retained locator. This is
                        // neither a teardown failure nor a caller refusal.
                        result = Ok(DaemonLifecycleResult::Done);
                    }
                    if handed_off_lifecycle
                        && kind == LifecycleKind::ArchiveStopped
                        && result.is_err()
                    {
                        let yield_reason = anyhow::Error::new(
                            Refusal::precondition("archive yielded to daemon handoff")
                                .with_code(super::resume::ARCHIVE_HANDOFF_REFUSAL),
                        );
                        result = Err(LifecycleFailure::of(&yield_reason));
                    }
                    if let Err(error) = state.reload_controller().await {
                        let reload_error = format!(
                            "reload daemon state after lifecycle operation for {operation_session_id}: {error:#}"
                        );
                        if result.is_ok() {
                            result = Err(LifecycleFailure::internal(reload_error));
                        } else {
                            tracing::warn!(
                                session_id = %operation_session_id,
                                error = reload_error,
                                "lifecycle failed and its durable state could not be reloaded"
                            );
                        }
                    }
                    // A create or resume that failed owns its record. If it did
                    // not get as far as rolling that record back, the stored
                    // error is applied here, because nothing else will.
                    if let Err(failure) = &result
                        && !handed_off_lifecycle
                        && matches!(
                            kind,
                            LifecycleKind::Create
                                | LifecycleKind::Resume
                                | LifecycleKind::Restart
                                | LifecycleKind::UpgradeContainer
                        )
                    {
                        state
                            .fail_unfinished_provisioning(&operation_session_id, &failure.detail)
                            .await;
                    }
                    // A close is accepted asynchronously: its caller has been
                    // answered and the CLI has already printed `closing <id>`
                    // and exited. A failure puts the record back in the state
                    // it had, so without this the person is never told (#1081).
                    // When the request was refused synchronously BEFORE
                    // acceptance (e.g. suspend preflight refusing untracked
                    // files or an unconfirmed `--without-checkpoint`), the
                    // caller already received the refusal and the session was
                    // never touched, so do not stamp `last_error` onto the
                    // live session.
                    let lifecycle_was_accepted = state
                        .owner()
                        .lifecycle
                        .get(&operation_session_id)
                        .is_none_or(|active| {
                            matches!(active.acceptance.borrow().as_ref(), Some(Ok(())))
                        });
                    if let Err(failure) = &result
                        && !handed_off_lifecycle
                        && lifecycle_was_accepted
                        && matches!(
                            kind,
                            LifecycleKind::Suspend
                                | LifecycleKind::Restart
                                | LifecycleKind::UpgradeContainer
                        )
                    {
                        state
                            .record_lifecycle_failure(
                                &operation_session_id,
                                &operation_reference,
                                failure,
                                &kind.failure_prefix(),
                            )
                            .await;
                    }
                    if let Err(failure) = &result
                        && matches!(
                            kind,
                            LifecycleKind::ForceDestroy | LifecycleKind::DestroyStopped
                        )
                    {
                        state
                            .record_lifecycle_failure(
                                &operation_session_id,
                                &operation_reference,
                                failure,
                                &kind.failure_prefix(),
                            )
                            .await;
                    }
                    state.note_lifecycle_outcome(&operation_session_id);
                    if let Err(error) =
                        reach_test_hook("lifecycle_reservation_before_result_publication").await
                    {
                        result = Err(LifecycleFailure::internal(format!(
                            "test lifecycle publication hook failed: {error:#}"
                        )));
                    }
                    let deferred_cleanup =
                        matches!(result, Ok(DaemonLifecycleResult::DeferredCleanup));
                    if handed_off_lifecycle {
                        tracing::info!(session_id = %operation_session_id, ?kind, "lifecycle operation yielded to the replacement daemon");
                    } else if let Err(error) = &result {
                        let cancel_cause = state
                            .owner()
                            .lifecycle
                            .get(&operation_session_id)
                            .and_then(|active| active.control.cancel_cause());
                        if !lifecycle_was_accepted
                            && error.refusal.is_some()
                            && kind == LifecycleKind::Suspend
                        {
                            // Every suspend refusal, whether the daemon's own checks or the
                            // worker's idle reservation refused it, so its reason can be read
                            // from the log afterward.
                            tracing::info!(session_id = %operation_session_id, ?kind, reference = %operation_reference, %error, "suspend refused");
                        } else if !lifecycle_was_accepted && error.refusal.is_some() {
                            tracing::debug!(session_id = %operation_session_id, ?kind, reference = %operation_reference, %error, "lifecycle operation refused");
                        } else if kind == LifecycleKind::ArchiveStopped {
                            // The archive batch reports errors, including those
                            // raised before a lifecycle operation is started.
                            tracing::debug!(session_id = %operation_session_id, ?kind, reference = %operation_reference, ?cancel_cause, %error, "lifecycle operation failed");
                        } else {
                            tracing::warn!(session_id = %operation_session_id, ?kind, reference = %operation_reference, ?cancel_cause, %error, "lifecycle operation failed");
                        }
                    }
                    let failure_notice = if let Err(failure) = &result
                        && !handed_off_lifecycle
                        && lifecycle_was_accepted
                    {
                        Some(failure.public_message(&kind.failure_prefix(), &operation_reference))
                    } else if let Ok(DaemonLifecycleResult::Move(outcome)) = &result
                        && outcome.outcome == "failed"
                    {
                        // The Move carries the sentence it published. A queued
                        // turn starting on the retained worker may have cleared
                        // the session's last_error since.
                        outcome.public_error.clone()
                    } else {
                        None
                    };
                    // Serialize final Move refusal disposition against any late
                    // startup enqueue, including cancellation before source work.
                    let _startup_enqueue = if kind == LifecycleKind::Move {
                        Some(state.startup_enqueue.lock().await)
                    } else {
                        None
                    };
                    let restore_failed_move = kind == LifecycleKind::Move
                        && state
                            .owner()
                            .lifecycle
                            .get(&operation_session_id)
                            .is_some_and(|active| {
                                !active.control.stopped_for_shutdown()
                                    && (result.is_err() || active.control.cancel_accepted())
                            });
                    if restore_failed_move && let Some(move_origin) = move_operation_id.clone() {
                        let id = operation_session_id.clone();
                        let reason = match &result {
                            Err(error) => {
                                format!("Move failed before destination delivery: {}", error.detail)
                            }
                            Ok(_) => "Move was cancelled before destination delivery".to_owned(),
                        };
                        let persisted = reason.clone();
                        match blocking(move || {
                            mj_controller::database::reject_pending_move_startup_prompts(&id, &move_origin, &persisted)
                        })
                        .await
                        {
                            Ok(()) => state.push_notice(
                                &operation_session_id,
                                format!(
                                    "Move did not deliver queued input; unsent prompts remain saved for draft recovery: {reason}"
                                ),
                            ),
                            Err(error) => {
                                tracing::error!(session_id = %operation_session_id, %error, "Move prompt disposition remains saved")
                            }
                        }
                    }
                    // The notice's command identity is committed before the
                    // result becomes visible. Delivery after publication can
                    // therefore lose the worker without losing the sentence.
                    let pending_notice = if let Some(text) = failure_notice.clone() {
                        let id = operation_session_id.clone();
                        match blocking(move || {
                            mj_controller::database::enqueue_session_notice(&id, &text)
                        })
                        .await
                        {
                            Ok(notice) => Some(notice),
                            Err(error) => {
                                tracing::warn!(session_id = %operation_session_id, %error, "could not persist failed session action notice");
                                None
                            }
                        }
                    } else {
                        None
                    };
                    {
                        let mut owner = state.owner();
                        owner.complete_lifecycle(
                            &operation_session_id,
                            &operation_reference,
                            result.clone(),
                        );
                        // Waiters and state readers cross the same completion boundary.
                        drop(park_memory_guard);
                        drop(foreground_hold);
                        result_tx.send_replace(Some(result));
                    }
                    state.publish_revision();
                    drop(_startup_enqueue);
                    // Keep the notice under upgrade admission, but publish the
                    // result first: the relay actor can queue submissions
                    // behind a lease. A durable row survives a worker that is
                    // already gone; this task only shortens the wait for one
                    // that is still attached.
                    if pending_notice.is_none()
                        && let Some(text) = failure_notice
                    {
                        let recorded = async {
                            state
                                .session_manager
                                .session(&operation_session_id)
                                .await?
                                .submit(
                                    new_command_id("action-notice")?,
                                    RelayCommand::RecordNotice { text },
                                )
                                .await?;
                            anyhow::Ok(())
                        }
                        .await;
                        if let Err(error) = recorded {
                            tracing::warn!(session_id = %operation_session_id, %error, "could not record failed session action in conversation");
                        }
                    }
                    // Also flushes notices left by an earlier failure: this
                    // operation started a new worker or left the one that
                    // still owes the notice.
                    super::notices::spawn_pending_notice_delivery(
                        Arc::clone(&state),
                        operation_session_id.clone(),
                    );
                    // Hand off under daemon ownership even if the requesting
                    // client disconnects. The completed close remains visible
                    // until the cleanup replaces it in the lifecycle map.
                    if deferred_cleanup
                        && let Err(error) = state
                            .start_deferred_cleanup(operation_session_id.clone())
                            .await
                    {
                        if !super::actions::is_upgrade_handoff_refusal(&error) {
                            tracing::warn!(session_id = %operation_session_id, %error, "could not start retained cleanup");
                            state.push_notice(&operation_session_id, "Container cleanup could not start; retry cleanup from the stopped session.");
                        }
                        state
                            .owner()
                            .lifecycle
                            .retain(|_, active| !active.result.same_channel(&completed_channel));
                    }
                    state.publish_revision();
                });
                (result_rx, receipt, acceptance, destroy_admission)
            }
        };
        Ok(StartedLifecycle {
            receipt,
            result,
            acceptance,
            destroy_admission,
        })
    }

    pub(super) async fn wait_lifecycle_result(
        mut result: LifecycleWatch,
    ) -> Result<DaemonLifecycleResult> {
        loop {
            if let Some(result) = result.borrow_and_update().clone() {
                return result.map_err(LifecycleFailure::into_error);
            }
            result
                .changed()
                .await
                .context("daemon lifecycle operation stopped without a result")?;
        }
    }

    pub(super) async fn run_lifecycle<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        kind: LifecycleKind,
        work: F,
    ) -> Result<DaemonLifecycleResult>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        let result = self.start_or_join_lifecycle(session_id, kind, work).await?;
        let channel = result.clone();
        let outcome = Self::wait_lifecycle_result(result).await;
        self.remove_completed_lifecycle(&channel);
        outcome
    }

    pub(super) async fn run_housekeeping_park<F, Fut>(
        self: &Arc<Self>,
        session_id: String,
        work: F,
    ) -> Result<DaemonLifecycleResult>
    where
        F: FnOnce(Arc<Self>, String, LifecycleControl, SessionAdmission) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = Result<DaemonLifecycleResult>> + Send + 'static,
    {
        let mut start = LifecycleStart::request(String::new(), None, None);
        start.request_key = None;
        start.origin = LifecycleOrigin::Automatic;
        let result = self
            .admit_lifecycle_mode(
                session_id,
                LifecycleKind::Park,
                start,
                None,
                AdmissionMode::HousekeepingPark,
                false,
                boxed_lifecycle_work(work),
            )
            .await?
            .result;
        let channel = result.clone();
        let outcome = Self::wait_lifecycle_result(result).await;
        self.remove_completed_lifecycle(&channel);
        outcome
    }

    pub(super) fn remove_completed_lifecycle(&self, channel: &LifecycleWatch) {
        self.owner().lifecycle.retain(|_, active| {
            !active.result.same_channel(channel)
                || active.is_visible()
                || (active.restart_intent.is_some()
                    && matches!(active.phase, LifecyclePhase::Completed(Err(_))))
        });
    }
}

/// Names a lifecycle's hold on the upgrade gate. It reads the session, kind and
/// stage from the lifecycle registry each time, so it can never disagree with it.
struct LifecycleHold {
    state: std::sync::Weak<RuntimeState>,
    session_id: String,
    operation_id: String,
    kind: LifecycleKind,
}

impl mj_controller::upgrade::Describe for LifecycleHold {
    fn describe(&self) -> mj_controller::upgrade::HoldDetail {
        let stages = self
            .state
            .upgrade()
            .map(|state| state.lifecycle_stage_labels(&self.session_id, &self.operation_id))
            .unwrap_or_default();
        mj_controller::upgrade::HoldDetail {
            subject: format!(
                "{} {}",
                self.kind.label(),
                mj_core::state::short_id(&self.session_id)
            ),
            stage: (!stages.is_empty()).then(|| stages.join(" + ")),
        }
    }
}

struct LifecycleAdmission(Arc<Mutex<Option<mj_controller::upgrade::Work>>>);
impl Drop for LifecycleAdmission {
    fn drop(&mut self) {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .take();
    }
}

/// Arrival order lives with the lifecycle registry. Dropping a cancelled
/// request removes its intent and wakes its successor.
struct LifecycleIntent {
    state: Arc<RuntimeState>,
    session_id: String,
    ticket: Arc<()>,
}
impl Drop for LifecycleIntent {
    fn drop(&mut self) {
        let mut owner = self.state.owner();
        if let Some(queue) = owner.lifecycle_intents.get_mut(&self.session_id) {
            queue.retain(|ticket| !Arc::ptr_eq(ticket, &self.ticket));
            if queue.is_empty() {
                owner.lifecycle_intents.remove(&self.session_id);
            }
        }
        self.state.publish_revision();
    }
}
