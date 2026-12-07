use super::*;

#[derive(Debug, Clone)]
pub struct SessionManagerUpdate {
    /// Daemon-only cache input captured before model-policy projection. Never sent on the wire.
    pub raw_observation: Option<mj_core::snapshot_map::SharedSnapshot<RelayOperationalState>>,
    pub session_id: String,
    pub view: ManagedSessionView,
}

impl SessionManagerUpdate {
    /// A view update from a client surface.
    pub fn from_view(session_id: String, view: ManagedSessionView) -> Self {
        Self {
            session_id,
            view,
            raw_observation: None,
        }
    }
}

pub type SessionCpuTable =
    mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::SessionCpuView>;

pub struct SessionManagerChannels {
    pub session_cpu: watch::Receiver<SessionCpuTable>,
    pub targets: watch::Sender<Vec<RelaySessionTarget>>,
    pub control: SessionManagerControl,
    pub updates: SessionManagerUpdates,
    pub shutdown: SessionManagerShutdown,
}

/// Client-side half of a remotely owned session manager.
///
/// The daemon remains the only process with relay connections. A control
/// surface publishes the daemon's latest views here and forwards requests from
/// [`RemoteSessionRequests`] over its authenticated transport.
pub struct RemoteSessionManagerChannels {
    pub targets: watch::Sender<Vec<RelaySessionTarget>>,
    pub control: SessionManagerControl,
    pub updates: SessionManagerUpdates,
    pub shutdown: SessionManagerShutdown,
    pub publisher: RemoteSessionPublisher,
    pub requests: RemoteSessionRequests,
}

#[derive(Clone)]
pub struct RemoteSessionPublisher {
    pub updates: mpsc::UnboundedSender<RemoteManagerUpdate>,
}

impl RemoteSessionPublisher {
    pub async fn publish(&self, session_id: String, view: ManagedSessionView) -> Result<()> {
        self.updates
            .send(RemoteManagerUpdate::Publish { session_id, view })
            .context("remote session manager stopped")
    }

    pub fn try_publish(&self, session_id: String, view: ManagedSessionView) -> Result<()> {
        self.updates
            .send(RemoteManagerUpdate::Publish { session_id, view })
            .context("remote session manager update queue is unavailable")
    }
}

pub struct RemoteSessionRequests {
    pub requests: mpsc::Receiver<RemoteSessionRequest>,
}

impl RemoteSessionRequests {
    pub async fn recv(&mut self) -> Option<RemoteSessionRequest> {
        self.requests.recv().await
    }
}

#[allow(clippy::large_enum_variant)] // Submit owns its relay command; the other requests are small.
pub enum RemoteSessionRequest {
    Submit {
        session_id: String,
        command_id: String,
        command: RelayCommand,
        reply: oneshot::Sender<std::result::Result<u64, mj_client::session::SubmitFailure>>,
    },
    Sync {
        session_id: String,
        reply: oneshot::Sender<Result<()>>,
    },
    RespondElicitation {
        session_id: String,
        elicitation_id: String,
        response: ElicitationResponse,
        reply: oneshot::Sender<std::result::Result<(), String>>,
    },
    StopBackgroundTask {
        session_id: String,
        background_task_id: String,
        reply: oneshot::Sender<std::result::Result<(), String>>,
    },
    Reviewer {
        session_id: String,
        /// Which reviewing role the action drives; `None` is the default one.
        role: Option<String>,
        action: ReviewerAction,
        reply: oneshot::Sender<anyhow::Result<ReviewerOutcome>>,
    },
}

impl RemoteSessionRequest {
    /// The session this request acts on. Requests for one session have to be
    /// carried out in the order they were made.
    pub fn session_id(&self) -> &str {
        match self {
            Self::Submit { session_id, .. }
            | Self::Sync { session_id, .. }
            | Self::RespondElicitation { session_id, .. }
            | Self::StopBackgroundTask { session_id, .. }
            | Self::Reviewer { session_id, .. } => session_id,
        }
    }
}

/// Admission bounds include running work, queued work, and dispatcher messages.
const REQUESTS_PER_STREAM: usize = 32;
const REQUESTS_TOTAL: usize = 256;
type ForwardRequest = std::pin::Pin<Box<dyn std::future::Future<Output = ()> + Send>>;
type RequestBudgets = Arc<Mutex<std::collections::HashMap<SessionRequestStream, usize>>>;

/// One supervisor drains accepted requests even when its bridge disconnects.
/// Each primary/reviewer stream runs in order, independently of other streams.
/// Dropping the bridge closes admission but leaves its supervisor draining:
/// disconnecting a caller cannot cancel a mutation that may already be accepted.
/// Owners that can await shutdown use `drain` to observe that completion.
pub struct SessionRequestOrder {
    sender: mpsc::Sender<OrderedRequest>,
    budgets: RequestBudgets,
    supervisor: mj_core::runtime::JoinHandle<()>,
}

#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub enum SessionRequestStream {
    Primary(String),
    Reviewer(String, Option<String>),
}

struct RequestPermit {
    budgets: RequestBudgets,
    stream: SessionRequestStream,
}

impl Drop for RequestPermit {
    fn drop(&mut self) {
        let mut budgets = self.budgets.lock().expect("request budgets poisoned");
        let count = budgets.get_mut(&self.stream).expect("admitted request");
        *count -= 1;
        if *count == 0 {
            budgets.remove(&self.stream);
        }
    }
}

struct OrderedRequest {
    permit: RequestPermit,
    forward: ForwardRequest,
}

impl RemoteSessionRequest {
    pub fn reject(self, message: &str) {
        match self {
            Self::Submit { reply, .. } => {
                let _ = reply.send(Err(message.to_owned().into()));
            }
            Self::Sync { reply, .. } => {
                let _ = reply.send(Err(anyhow::anyhow!(message.to_owned())));
            }
            Self::RespondElicitation { reply, .. } | Self::StopBackgroundTask { reply, .. } => {
                let _ = reply.send(Err(message.to_owned()));
            }
            Self::Reviewer { reply, .. } => {
                let _ = reply.send(Err(anyhow::anyhow!("{message}")));
            }
        }
    }
}

impl Default for SessionRequestOrder {
    fn default() -> Self {
        Self::new()
    }
}

impl SessionRequestOrder {
    #[must_use]
    pub fn new() -> Self {
        let (sender, receiver) = mpsc::channel(REQUESTS_TOTAL);
        Self {
            sender,
            budgets: Default::default(),
            supervisor: mj_core::runtime::spawn(supervise_requests(receiver)),
        }
    }

    /// Overload is an explicit non-admission, never ambiguous delivery.
    pub fn dispatch<F, Fut>(&mut self, request: RemoteSessionRequest, forward: F)
    where
        F: FnOnce(RemoteSessionRequest) -> Fut + Send + 'static,
        Fut: std::future::Future<Output = ()> + Send + 'static,
    {
        let stream = match &request {
            RemoteSessionRequest::Reviewer {
                session_id, role, ..
            } => SessionRequestStream::Reviewer(session_id.clone(), role.clone()),
            _ => SessionRequestStream::Primary(request.session_id().to_owned()),
        };
        let mut budgets = self.budgets.lock().expect("request budgets poisoned");
        if budgets.get(&stream).copied().unwrap_or(0) >= REQUESTS_PER_STREAM
            || budgets.values().sum::<usize>() >= REQUESTS_TOTAL
        {
            drop(budgets);
            request.reject("session request queue is full; request was not accepted");
            return;
        }
        // Reserve the bounded channel before constructing the forwarded future,
        // so even a failed supervisor can refuse with a definite non-delivery.
        let Ok(slot) = self.sender.try_reserve() else {
            drop(budgets);
            request.reject("session request dispatcher is unavailable; request was not accepted");
            return;
        };
        *budgets.entry(stream.clone()).or_default() += 1;
        drop(budgets);
        slot.send(OrderedRequest {
            permit: RequestPermit {
                budgets: self.budgets.clone(),
                stream,
            },
            forward: Box::pin(async move { forward(request).await }),
        });
    }

    /// Close admission and wait for all admitted work, including queued work.
    pub async fn drain(self) -> Result<()> {
        drop(self.sender);
        self.supervisor
            .await
            .context("session request supervisor failed")
    }
}

async fn supervise_requests(mut requests: mpsc::Receiver<OrderedRequest>) {
    let mut tasks = tokio::task::JoinSet::new();
    let mut running = std::collections::HashMap::new();
    let mut pending =
        std::collections::HashMap::<SessionRequestStream, VecDeque<OrderedRequest>>::new();
    let mut closed = false;
    loop {
        tokio::select! {
            // Reap ready tasks before accepting another message; completed task
            // records cannot accumulate behind a continuously busy producer.
            biased;
            completed = tasks.join_next_with_id(), if !tasks.is_empty() => {
                let task_id = match completed.expect("nonempty request tasks") {
                    Ok((id, ())) => id,
                    Err(error) => {
                        tracing::error!(stream = ?running.get(&error.id()), %error, "session request task failed");
                        error.id()
                    }
                };
                let stream = running.remove(&task_id).expect("registered request task");
                if let Some(queue) = pending.get_mut(&stream) {
                    if let Some(request) = queue.pop_front() {
                        let handle = tasks.spawn(async move {
                            let _permit = request.permit;
                            request.forward.await;
                        });
                        running.insert(handle.id(), stream.clone());
                    }
                    if queue.is_empty() { pending.remove(&stream); }
                }
            }
            request = requests.recv(), if !closed => {
                match request {
                    Some(request) => {
                        let stream = request.permit.stream.clone();
                        if running.values().any(|active| active == &stream) {
                            pending.entry(stream).or_default().push_back(request);
                        } else {
                            let handle = tasks.spawn(async move {
                                let _permit = request.permit;
                                request.forward.await;
                            });
                            running.insert(handle.id(), stream);
                        }
                    }
                    None => closed = true,
                }
            }
        }
        if closed && tasks.is_empty() {
            break;
        }
    }
}

/// Exclusive owner of the manager task and every relay actor below it.
///
/// Long-running control surfaces explicitly await [`Self::shutdown`] before
/// their Tokio runtime goes away. Drop remains an aborting fallback for tests
/// and early-return paths that cannot await.
pub struct SessionManagerShutdown {
    pub signal: Option<oneshot::Sender<()>>,
    pub task: Option<mj_core::runtime::JoinHandle<()>>,
}

impl SessionManagerShutdown {
    pub async fn shutdown(mut self) -> Result<()> {
        if let Some(signal) = self.signal.take() {
            let _ = signal.send(());
        }
        if let Some(task) = self.task.take() {
            task.await.context("session manager shutdown task failed")?;
        }
        Ok(())
    }
}

impl Drop for SessionManagerShutdown {
    fn drop(&mut self) {
        if let Some(signal) = self.signal.take() {
            let _ = signal.send(());
        }
        if let Some(task) = self.task.take() {
            task.abort();
        }
    }
}

#[derive(Default)]
pub struct SyncInputs {
    pub repositories: Vec<mj_core::relay::SyncRepository>,
    pub report_directories: Vec<PathBuf>,
}

impl From<Vec<mj_core::relay::SyncRepository>> for SyncInputs {
    fn from(repositories: Vec<mj_core::relay::SyncRepository>) -> Self {
        Self {
            repositories,
            report_directories: Vec::new(),
        }
    }
}

pub type SyncRepositoryProvider = Arc<
    dyn Fn(&str, Option<Vec<mj_core::relay::SyncRepository>>) -> Result<SyncInputs> + Send + Sync,
>;

#[derive(Clone)]
pub struct CoalescedUpdateSender {
    pub session_gate: Arc<crate::recovery_gate::RecoveryGate>,
    pub credential_wakes: Arc<crate::worker_client::CredentialWakes>,
    pub harness_failure: Arc<std::sync::OnceLock<HarnessFailureHandler>>,
    pub guardian_stage1: Arc<std::sync::OnceLock<Arc<dyn GuardianStage1>>>,
    pub guardian_stats: Arc<std::sync::OnceLock<GuardianStatsRecorder>>,
    pub sync_repositories: Arc<std::sync::OnceLock<SyncRepositoryProvider>>,
    // Continuation checks can hold a view; keep its newest raw cache input until publication.
    pub pending_observations:
        Arc<Mutex<BTreeMap<String, mj_core::snapshot_map::SharedSnapshot<RelayOperationalState>>>>,
    pub last_raw_options:
        Arc<Mutex<Option<Arc<Vec<agent_client_protocol::v1::schema::SessionConfigOption>>>>>,
    pub model_policies: watch::Sender<BTreeMap<String, SessionModelPolicy>>,
    pub cpu: watch::Sender<SessionCpuTable>,
    producers: Arc<Mutex<BTreeMap<String, Arc<()>>>>,
    producer: Option<Arc<UpdateProducer>>,
    pub delegation: Option<DelegationSender>,
    pub observer: Option<Arc<DelegationPublisher>>,
    pub mailbox: Arc<Mutex<UpdateMailbox>>,
    pub wake: mpsc::Sender<()>,
}

struct UpdateProducer {
    cpu: watch::Sender<SessionCpuTable>,
    registry: Arc<Mutex<BTreeMap<String, Arc<()>>>>,
    session_id: String,
    identity: Arc<()>,
}

impl Drop for UpdateProducer {
    fn drop(&mut self) {
        let mut registry = self
            .registry
            .lock()
            .expect("session producer registry poisoned");
        if registry
            .get(&self.session_id)
            .is_some_and(|current| Arc::ptr_eq(current, &self.identity))
        {
            registry.remove(&self.session_id);
            self.cpu
                .send_if_modified(|table| table.remove(&self.session_id).is_some());
        }
    }
}

/// Bounded latest-state feed for the dashboard. At most one snapshot per
/// session is retained, and sessions are served in first-pending order.
pub struct SessionManagerUpdates {
    pub mailbox: Arc<Mutex<UpdateMailbox>>,
    pub wake: mpsc::Receiver<()>,
    // Keep the update owned until the consumer asks for another one. Its
    // completion edge can schedule a review or continuation in the meantime.
    delivered_work: Option<crate::upgrade::Work>,
}

pub struct PendingUpdate {
    update: SessionManagerUpdate,
    work: Option<crate::upgrade::Work>,
}

#[derive(Default)]
pub struct UpdateMailbox {
    pub pending: BTreeMap<String, PendingUpdate>,
    ready: VecDeque<String>,
}

impl UpdateMailbox {
    fn enqueue(&mut self, mut pending: PendingUpdate) {
        let session_id = pending.update.session_id.clone();
        if pending.update.raw_observation.is_none()
            && let Some(previous) = self.pending.get_mut(&session_id)
        {
            pending.update.raw_observation = previous.update.raw_observation.take();
        }
        // Replacing a pending view keeps its place; a delivered session's
        // next view joins the tail so it cannot overtake waiting sessions.
        if self.pending.insert(session_id.clone(), pending).is_none() {
            self.ready.push_back(session_id);
        }
    }

    fn remove(&mut self, session_id: &str) {
        if self.pending.remove(session_id).is_some() {
            self.ready.retain(|queued| queued != session_id);
        }
    }

    fn pop(&mut self) -> Option<PendingUpdate> {
        let session_id = self.ready.pop_front()?;
        Some(
            self.pending
                .remove(&session_id)
                .expect("queued session update"),
        )
    }
}

impl CoalescedUpdateSender {
    pub fn for_actor(&self, session_id: &str) -> Self {
        assert!(
            self.producer.is_none(),
            "only the manager registers producers"
        );
        let identity = Arc::new(());
        let mut registry = self
            .producers
            .lock()
            .expect("session producer registry poisoned");
        registry.insert(session_id.to_owned(), identity.clone());
        self.cpu
            .send_if_modified(|table| table.remove(session_id).is_some());
        // Replacing a producer also invalidates its undelivered observation.
        self.mailbox
            .lock()
            .expect("session update coalescer poisoned")
            .remove(session_id);
        let mut sender = self.clone();
        sender.last_raw_options = Default::default();
        sender.producer = Some(Arc::new(UpdateProducer {
            cpu: self.cpu.clone(),
            registry: self.producers.clone(),
            session_id: session_id.to_owned(),
            identity,
        }));
        sender
    }

    pub fn publish_cpu(
        &self,
        session_id: &str,
        value: Option<mj_client::runtime_feed::SessionCpuView>,
    ) {
        let registry = self
            .producers
            .lock()
            .expect("session producer registry poisoned");
        if let Some(producer) = &self.producer
            && !registry
                .get(session_id)
                .is_some_and(|current| Arc::ptr_eq(current, &producer.identity))
        {
            return;
        }
        self.cpu.send_if_modified(|table| {
            if table.get(session_id) == value.as_ref() {
                return false;
            }
            match value {
                Some(value) => {
                    table.insert(session_id.to_owned(), value);
                }
                None => {
                    table.remove(session_id);
                }
            }
            true
        });
    }

    pub fn send(&self, mut update: SessionManagerUpdate) {
        if update.raw_observation.is_none() {
            update.raw_observation = self
                .pending_observations
                .lock()
                .expect("pending observations poisoned")
                .remove(&update.session_id);
        }
        let registry = self
            .producers
            .lock()
            .expect("session producer registry poisoned");
        if let Some(producer) = &self.producer {
            assert_eq!(producer.session_id, update.session_id);
            if !registry
                .get(&update.session_id)
                .is_some_and(|current| Arc::ptr_eq(current, &producer.identity))
            {
                return;
            }
        }
        if let Some(observer) = &self.observer {
            observer.publish(&update.view);
        }
        if self.wake.is_closed() {
            return;
        }
        self.mailbox
            .lock()
            .expect("session update coalescer poisoned")
            .enqueue(PendingUpdate {
                update,
                work: crate::upgrade::activity("session update").ok(),
            });
        let _ = self.wake.try_send(());
    }
}

impl SessionManagerUpdates {
    pub fn pop_pending(&mut self) -> Option<SessionManagerUpdate> {
        self.delivered_work = None;
        let pending = self
            .mailbox
            .lock()
            .expect("session update coalescer poisoned")
            .pop()?;
        self.delivered_work = pending.work;
        Some(pending.update)
    }

    pub async fn recv(&mut self) -> Option<SessionManagerUpdate> {
        loop {
            if let Some(update) = self.pop_pending() {
                return Some(update);
            }
            self.wake.recv().await?;
        }
    }

    pub fn try_recv(
        &mut self,
    ) -> std::result::Result<SessionManagerUpdate, mpsc::error::TryRecvError> {
        if let Some(update) = self.pop_pending() {
            return Ok(update);
        }
        self.wake.try_recv()?;
        self.pop_pending().ok_or(mpsc::error::TryRecvError::Empty)
    }
}

pub fn coalesced_update_channel() -> (CoalescedUpdateSender, SessionManagerUpdates) {
    let mailbox = Arc::new(Mutex::new(UpdateMailbox::default()));
    let (wake_tx, wake_rx) = mpsc::channel(1);
    (
        CoalescedUpdateSender {
            session_gate: Arc::default(),
            credential_wakes: Arc::default(),
            harness_failure: Default::default(),
            guardian_stage1: Default::default(),
            guardian_stats: Default::default(),
            sync_repositories: Default::default(),
            pending_observations: Default::default(),
            last_raw_options: Default::default(),
            model_policies: watch::channel(BTreeMap::new()).0,
            cpu: watch::channel(SessionCpuTable::new()).0,
            producers: Default::default(),
            producer: None,
            delegation: None,
            observer: None,
            mailbox: mailbox.clone(),
            wake: wake_tx,
        },
        SessionManagerUpdates {
            mailbox,
            wake: wake_rx,
            delivered_work: None,
        },
    )
}
