//! The session operations used by interactive control surfaces.

use std::fmt;
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result, ensure};
use mj_core::elicitation::ElicitationResponse;
use mj_core::state::ManagedSessionSnapshot;

use mj_core::relay::{RelayCommand, RelayEvent, RelayOperationalState, RepoDelta};

pub type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(tag = "kind", content = "detail", rename_all = "snake_case")]
pub enum ViewError {
    Unreachable(String),
    TargetMissing(String),
    ProjectionIntegrity(String),
}

impl ViewError {
    pub fn detail(&self) -> &str {
        match self {
            Self::Unreachable(detail)
            | Self::TargetMissing(detail)
            | Self::ProjectionIntegrity(detail) => detail,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Default)]
pub struct ManagedSessionView {
    pub attention: mj_core::attention::SessionAttention,
    pub snapshot: Option<ManagedSessionSnapshot>,
    pub connected: bool,
    /// Identifies the fresh relay connection this view describes, or `0` when
    /// there is none. A returned or re-synced lease keeps the value its
    /// connection was created with, so a reader can tell a real reconnect
    /// from a routine update.
    pub connection_generation: u64,
    pub error: Option<ViewError>,
}

#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct RelayAttachment {
    pub state: mj_core::snapshot_map::SharedSnapshot<RelayOperationalState>,
    pub events: Vec<RelayEvent>,
    pub through_ordinal: u64,
    pub through_digest: String,
}

#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ReviewerAction {
    CaptureDelta {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        repositories: Option<Vec<std::path::PathBuf>>,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        default_base: bool,
    },
    RecordReviewed {
        trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
        #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
        stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    },
    /// Record trees as overridden: pushable, but not the next review base.
    RecordOverridden {
        trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
        #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
        stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    },
    /// Make a reviewed or overridden commit the next push review base.
    SetReviewBase {
        path: Option<std::path::PathBuf>,
        commit: String,
    },
    /// Name the repository roots `paths` select, changing nothing.
    ResolveRepositories { paths: Vec<std::path::PathBuf> },
}

impl ReviewerAction {
    pub const fn operation_name(&self) -> &'static str {
        match self {
            Self::CaptureDelta { .. } => "reviewer_capture_delta",
            Self::RecordReviewed { .. } => "reviewer_record_reviewed",
            Self::RecordOverridden { .. } => "reviewer_record_overridden",
            Self::SetReviewBase { .. } => "reviewer_set_review_base",
            Self::ResolveRepositories { .. } => "reviewer_resolve_repositories",
        }
    }
}

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ReviewerOutcome {
    Delta {
        repositories: Vec<RepoDelta>,
    },
    BaselineAdvanced,
    ReviewBaseSet {
        root: std::path::PathBuf,
        commit: String,
        tree: String,
        changed: bool,
    },
    Repositories {
        roots: Vec<std::path::PathBuf>,
    },
}

/// Preserve whether a submit failed before delivery or lost its acknowledgement.
#[derive(Debug)]
pub struct SubmitFailure {
    pub message: String,
    pub unconfirmed: bool,
    /// The worker itself read the command and rejected it. Other definite
    /// failures (a full queue, a worker that could not be reached) were
    /// never looked at and may succeed on a later attempt.
    pub refused: bool,
}
impl From<String> for SubmitFailure {
    fn from(message: String) -> Self {
        Self {
            message,
            unconfirmed: false,
            refused: false,
        }
    }
}
impl From<&str> for SubmitFailure {
    fn from(message: &str) -> Self {
        message.to_owned().into()
    }
}

/// The worker read the command and rejected it; resending it unchanged will
/// be rejected again.
#[derive(Debug)]
pub struct Refused;
impl std::fmt::Display for Refused {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("the worker refused the command")
    }
}
impl std::error::Error for Refused {}

/// Submission lost its acknowledgement; callers must reconcile before retrying.
#[derive(Debug)]
pub struct DeliveryUnconfirmed;
impl std::fmt::Display for DeliveryUnconfirmed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("delivery unconfirmed")
    }
}
impl std::error::Error for DeliveryUnconfirmed {}

pub struct PendingRelaySubmit {
    completion: BoxFuture<'static, Result<u64>>,
}

impl PendingRelaySubmit {
    pub fn new(completion: BoxFuture<'static, Result<u64>>) -> Self {
        Self { completion }
    }

    pub async fn wait(self) -> Result<u64> {
        self.completion.await
    }
}

pub struct PendingRelaySync {
    completion: BoxFuture<'static, Result<()>>,
}

impl PendingRelaySync {
    pub fn new(completion: BoxFuture<'static, Result<()>>) -> Self {
        Self { completion }
    }

    pub async fn wait(self) -> Result<()> {
        self.completion.await
    }
}

pub trait SessionHandleBackend: Send + Sync {
    fn tool_call_detail(
        &self,
        stable_id: String,
    ) -> BoxFuture<'_, Result<Option<mj_core::transcript::ToolCallDetailResult>>>;
    fn transcript_history(
        &self,
        _before: Option<mj_core::storage::TranscriptCursor>,
    ) -> BoxFuture<'_, Result<mj_core::storage::TranscriptHistoryPage>> {
        Box::pin(async { anyhow::bail!("earlier conversation history is unavailable") })
    }
    /// One page of prompts matching `query`, resuming from `after`.
    fn search_prompts(
        &self,
        bundle_id: String,
        scope: mj_core::storage::HistoryScope,
        query: String,
        after: Option<mj_core::storage::HistoryCursor>,
        limit: usize,
    ) -> BoxFuture<'_, Result<mj_core::storage::PromptHistoryPage>>;
    /// This session's stored prompts, newest first, each text once.
    fn session_prompts(&self) -> BoxFuture<'_, Result<Vec<mj_core::storage::PromptHistoryEntry>>>;
    fn config_result(&self, command_id: String) -> BoxFuture<'_, Result<Option<Option<String>>>>;

    fn clone_box(&self) -> Box<dyn SessionHandleBackend>;
    fn session_id(&self) -> &str;
    fn view(&self) -> ManagedSessionView;
    fn is_stopped(&self) -> bool;
    fn has_changed(&self) -> Result<bool>;
    fn changed(&mut self) -> BoxFuture<'_, Result<ManagedSessionView>>;
    fn enqueue_submit(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> BoxFuture<'_, Result<PendingRelaySubmit>>;
    fn enqueue_sync(&self) -> BoxFuture<'_, Result<PendingRelaySync>>;
    fn respond_elicitation(
        &self,
        elicitation_id: String,
        response: ElicitationResponse,
    ) -> BoxFuture<'_, Result<()>>;
    fn stop_background_task(&self, background_task_id: String) -> BoxFuture<'_, Result<()>>;
    /// Replace the worker's ephemeral GitHub token before a controller-owned
    /// operation that needs the newest installation credential.
    fn install_github_token(&self, _token: String) -> BoxFuture<'_, Result<()>> {
        Box::pin(async { anyhow::bail!("GitHub token refresh is unavailable") })
    }
    /// Claim queued sub-agent requests before executing them. The default
    /// treats the worker as too old to claim, which executes as before.
    fn claim_subagent_requests(
        &self,
        _request_ids: Vec<String>,
    ) -> BoxFuture<'_, Result<SubagentRequestClaim>> {
        Box::pin(async { Ok(SubagentRequestClaim::Unsupported) })
    }
    fn reviewer(
        &self,
        role: Option<String>,
        action: ReviewerAction,
    ) -> BoxFuture<'_, Result<ReviewerOutcome>>;
}

/// What a worker answered when the daemon claimed queued sub-agent requests.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SubagentRequestClaim {
    /// The worker's protocol predates claims; execute as before.
    Unsupported,
    /// IDs the worker durably recorded as claimed. Any request the daemon
    /// dispatched but is not listed was withdrawn and must not be executed.
    Claimed {
        claimed: Vec<String>,
        /// Claimed IDs already committed to a colocated peer mailbox route.
        /// The daemon must keep their mailbox route even before the target's
        /// protocol is published.
        peer_accepted_request_ids: Vec<String>,
        peer_may_have_delivered_request_ids: Option<Vec<String>>,
        peer_event_keys: std::collections::BTreeMap<String, String>,
    },
}

pub struct SessionHandle {
    backend: Box<dyn SessionHandleBackend>,
}

impl SessionHandle {
    pub async fn tool_call_detail(
        &self,
        stable_id: String,
    ) -> Result<Option<mj_core::transcript::ToolCallDetailResult>> {
        self.backend.tool_call_detail(stable_id).await
    }

    pub async fn transcript_history(
        &self,
        before: Option<mj_core::storage::TranscriptCursor>,
    ) -> Result<mj_core::storage::TranscriptHistoryPage> {
        self.backend.transcript_history(before).await
    }

    pub async fn search_prompts(
        &self,
        bundle_id: String,
        scope: mj_core::storage::HistoryScope,
        query: String,
        after: Option<mj_core::storage::HistoryCursor>,
        limit: usize,
    ) -> Result<mj_core::storage::PromptHistoryPage> {
        self.backend
            .search_prompts(bundle_id, scope, query, after, limit)
            .await
    }

    pub async fn session_prompts(&self) -> Result<Vec<mj_core::storage::PromptHistoryEntry>> {
        self.backend.session_prompts().await
    }

    pub fn new(backend: impl SessionHandleBackend + 'static) -> Self {
        Self {
            backend: Box::new(backend),
        }
    }

    pub fn session_id(&self) -> &str {
        self.backend.session_id()
    }

    pub fn view(&self) -> ManagedSessionView {
        self.backend.view()
    }

    pub fn is_stopped(&self) -> bool {
        self.backend.is_stopped()
    }

    pub fn has_changed(&self) -> Result<bool> {
        self.backend.has_changed()
    }

    pub async fn changed(&mut self) -> Result<ManagedSessionView> {
        self.backend.changed().await
    }

    pub async fn submit(&self, command_id: String, command: RelayCommand) -> Result<u64> {
        self.enqueue_submit(command_id, command).await?.wait().await
    }

    /// Apply a setting and wait for its durable success or rejection.
    pub async fn set_config(&self, key: String, value: String) -> Result<()> {
        self.set_config_with_id(new_command_id("set-config")?, key, value)
            .await
            .map(|_| ())
    }

    /// Apply a setting under a caller-chosen command id and return the
    /// ordinal at which the relay accepted it. A caller that retries with the
    /// same id after a lost reply gets the original ordinal back.
    pub async fn set_config_with_id(
        &self,
        command_id: String,
        key: String,
        value: String,
    ) -> Result<u64> {
        self.apply_configuration_command(command_id, RelayCommand::SetConfig { key, value })
            .await
    }

    async fn apply_configuration_command(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> Result<u64> {
        let ordinal = self.submit(command_id.clone(), command).await?;
        self.await_configuration_result(command_id, ordinal)
            .await?
            .map_err(|error| anyhow::anyhow!("{error}"))
    }

    /// The worker's answer to configuration command `command_id`, which it
    /// accepted at `ordinal`: `Ok(Ok(ordinal))` once applied, `Ok(Err(reason))`
    /// when the worker rejected the value. An error means the answer could not
    /// be learned (no result in time, or the connection failed), so the worker
    /// may still apply it.
    pub async fn await_configuration_result(
        &self,
        command_id: String,
        ordinal: u64,
    ) -> Result<std::result::Result<u64, String>> {
        tokio::time::timeout(Duration::from_secs(60), async {
            loop {
                if let Some(error) = self.backend.config_result(command_id.clone()).await? {
                    if let Some(error) = error {
                        return Ok(Err(error));
                    }
                    self.sync_now().await?;
                    return Ok(Ok(ordinal));
                }
                ensure!(
                    !self.is_stopped(),
                    "session stopped while applying configuration"
                );
                if let Some(error) = self.view().error {
                    anyhow::bail!("configuration connection failed: {}", error.detail());
                }
                tokio::time::sleep(Duration::from_millis(50)).await;
            }
        })
        .await
        .context("configuration command did not complete within 60 seconds")?
    }

    /// A follow-up prompt must wait for the mode change, not just admission.
    pub async fn apply_plan_control(
        &self,
        command_id: String,
        control: mj_core::acp::PlanControl,
    ) -> Result<()> {
        match control {
            mj_core::acp::PlanControl::RestoreExecutionMode => self
                .apply_configuration_command(command_id, RelayCommand::RestoreExecutionMode)
                .await
                .map(|_| ()),
            mj_core::acp::PlanControl::SetConfig { key, value } => self
                .set_config_with_id(command_id, key, value)
                .await
                .map(|_| ()),
            mj_core::acp::PlanControl::SetSessionMode { mode_id } => {
                self.submit(
                    command_id,
                    RelayCommand::SetSessionMode {
                        mode_id: mode_id.clone(),
                    },
                )
                .await?;
                tokio::time::timeout(Duration::from_secs(60), async {
                    loop {
                        self.sync_now().await?;
                        if self
                            .view()
                            .snapshot
                            .as_ref()
                            .and_then(|snapshot| snapshot.operational.modes.as_ref())
                            .is_some_and(|modes| modes.current_mode_id.to_string() == mode_id)
                        {
                            return Ok(());
                        }
                        ensure!(!self.is_stopped(), "session stopped while changing mode");
                        tokio::time::sleep(Duration::from_millis(50)).await;
                    }
                })
                .await
                .context("session mode change did not complete within 60 seconds")?
            }
        }
    }

    pub async fn enqueue_submit(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> Result<PendingRelaySubmit> {
        self.backend.enqueue_submit(command_id, command).await
    }

    /// The worker's projected result for configuration command `command_id`:
    /// `None` until one is projected, then `Some(None)` when applied or
    /// `Some(Some(error))` when rejected.
    pub async fn config_result(&self, command_id: String) -> Result<Option<Option<String>>> {
        self.backend.config_result(command_id).await
    }

    pub async fn sync_now(&self) -> Result<()> {
        self.enqueue_sync().await?.wait().await
    }

    pub async fn enqueue_sync(&self) -> Result<PendingRelaySync> {
        self.backend.enqueue_sync().await
    }

    pub async fn respond_elicitation(
        &self,
        elicitation_id: String,
        response: ElicitationResponse,
    ) -> Result<()> {
        self.backend
            .respond_elicitation(elicitation_id, response)
            .await
    }

    pub async fn stop_background_task(&self, background_task_id: String) -> Result<()> {
        self.backend.stop_background_task(background_task_id).await
    }

    pub async fn install_github_token(&self, token: String) -> Result<()> {
        self.backend.install_github_token(token).await
    }

    pub async fn claim_subagent_requests(
        &self,
        request_ids: Vec<String>,
    ) -> Result<SubagentRequestClaim> {
        self.backend.claim_subagent_requests(request_ids).await
    }

    pub async fn reviewer(&self, action: ReviewerAction) -> Result<ReviewerOutcome> {
        self.backend.reviewer(None, action).await
    }
}

impl Clone for SessionHandle {
    fn clone(&self) -> Self {
        Self {
            backend: self.backend.clone_box(),
        }
    }
}

impl fmt::Debug for SessionHandle {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("SessionHandle")
            .field("session_id", &self.session_id())
            .finish_non_exhaustive()
    }
}

/// The session manager owns launch registration before a relay actor attaches.
#[derive(Clone, Copy, Debug)]
pub enum ParentMessageRoute {
    Starting,
    Published(Option<u32>),
    Unmanaged,
}

pub trait SessionControlBackend: Send + Sync {
    fn parent_message_route(
        &self,
        session_id: String,
    ) -> BoxFuture<'_, Result<ParentMessageRoute>> {
        Box::pin(async move {
            Ok(match self.session(session_id).await {
                Ok(handle) => ParentMessageRoute::Published(
                    handle
                        .view()
                        .snapshot
                        .as_ref()
                        .and_then(|snapshot| snapshot.operational.relay_protocol_version),
                ),
                Err(_) => ParentMessageRoute::Unmanaged,
            })
        })
    }

    fn snapshot(
        &self,
        session_id: String,
    ) -> BoxFuture<'_, Result<mj_core::state::MaterializedSession>> {
        Box::pin(async move {
            let handle = self.session(session_id).await?;
            handle.sync_now().await?;
            handle
                .view()
                .snapshot
                .map(|snapshot| snapshot.materialized)
                .context("session has no transcript yet")
        })
    }
    fn session(&self, session_id: String) -> BoxFuture<'_, Result<SessionHandle>>;

    /// The session's actor, or `None` while none is attached.
    ///
    /// A caller with work that a retained session can still take without an
    /// actor uses this instead of [`Self::session`], which treats absence as
    /// an error. The default suits a backend whose `session` only fails when
    /// no actor exists; a real manager overrides it to distinguish the two.
    fn find_session(&self, session_id: String) -> BoxFuture<'_, Result<Option<SessionHandle>>> {
        Box::pin(async move { self.session(session_id).await.map(Some) })
    }
}

#[derive(Clone)]
pub struct SessionControl {
    backend: Arc<dyn SessionControlBackend>,
}

impl SessionControl {
    pub async fn parent_message_route(&self, session_id: String) -> Result<ParentMessageRoute> {
        self.backend.parent_message_route(session_id).await
    }

    pub async fn snapshot(
        &self,
        session_id: String,
    ) -> Result<mj_core::state::MaterializedSession> {
        self.backend.snapshot(session_id).await
    }
    pub fn new(backend: impl SessionControlBackend + 'static) -> Self {
        Self {
            backend: Arc::new(backend),
        }
    }

    pub async fn session(&self, session_id: impl Into<String>) -> Result<SessionHandle> {
        self.backend.session(session_id.into()).await
    }

    /// The session's actor, or `None` while none is attached.
    pub async fn find_session(
        &self,
        session_id: impl Into<String>,
    ) -> Result<Option<SessionHandle>> {
        self.backend.find_session(session_id.into()).await
    }

    pub async fn wait_for_session(
        &self,
        session_id: &str,
        timeout: Duration,
    ) -> Result<SessionHandle> {
        tokio::time::timeout(timeout, async {
            loop {
                match self.session(session_id.to_owned()).await {
                    Ok(handle) => return Ok(handle),
                    Err(error) => {
                        tracing::trace!(session_id, "waiting for session actor: {error:#}");
                        tokio::time::sleep(Duration::from_millis(25)).await;
                    }
                }
            }
        })
        .await
        .with_context(|| {
            format!(
                "session {session_id} did not become available within {} seconds",
                timeout.as_secs()
            )
        })?
    }
}

impl fmt::Debug for SessionControl {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("SessionControl(..)")
    }
}

pub use mj_core::relay::new_command_id;

/// A stopped session and a manager that resolves its live replacement.
///
/// Chat's cross-crate tests use this hand-written client fake to verify actor
/// replacement without depending on the controller implementation crate.
#[doc(hidden)]
pub struct ReplacementSessionTestFixture {
    pub stopped: SessionHandle,
    pub control: SessionControl,
    pub submitted: tokio::sync::mpsc::UnboundedReceiver<RelayCommand>,
    pub replacement_view: Arc<tokio::sync::watch::Sender<ManagedSessionView>>,
}

#[derive(Clone)]
struct ReplacementTestSession {
    #[cfg(test)]
    history: Option<tokio::sync::mpsc::UnboundedSender<HistoryTestRequest>>,
    session_id: String,
    stopped: bool,
    accepted_ordinal: u64,
    submitted: Option<tokio::sync::mpsc::UnboundedSender<RelayCommand>>,
    view: tokio::sync::watch::Receiver<ManagedSessionView>,
    _view_guard: Option<Arc<tokio::sync::watch::Sender<ManagedSessionView>>>,
}

impl SessionHandleBackend for ReplacementTestSession {
    fn tool_call_detail(
        &self,
        _stable_id: String,
    ) -> BoxFuture<'_, anyhow::Result<Option<mj_core::transcript::ToolCallDetailResult>>> {
        Box::pin(async { Ok(None) })
    }

    fn search_prompts(
        &self,
        _bundle_id: String,
        _scope: mj_core::storage::HistoryScope,
        _query: String,
        _after: Option<mj_core::storage::HistoryCursor>,
        _limit: usize,
    ) -> BoxFuture<'_, Result<mj_core::storage::PromptHistoryPage>> {
        #[cfg(test)]
        if let Some(history) = &self.history {
            let (response, result) = tokio::sync::oneshot::channel();
            let sent = history.send(HistoryTestRequest {
                bundle_id: _bundle_id,
                scope: _scope,
                query: _query,
                response,
            });
            return Box::pin(async move {
                sent.map_err(|_| anyhow::anyhow!("history backend closed"))?;
                result
                    .await
                    .map_err(|_| anyhow::anyhow!("history response dropped"))?
            });
        }
        Box::pin(async { Ok(Default::default()) })
    }

    fn session_prompts(&self) -> BoxFuture<'_, Result<Vec<mj_core::storage::PromptHistoryEntry>>> {
        Box::pin(async { Ok(Vec::new()) })
    }

    fn config_result(&self, _command_id: String) -> BoxFuture<'_, Result<Option<Option<String>>>> {
        Box::pin(async { Ok(None) })
    }
    fn clone_box(&self) -> Box<dyn SessionHandleBackend> {
        Box::new(self.clone())
    }

    fn session_id(&self) -> &str {
        &self.session_id
    }

    fn view(&self) -> ManagedSessionView {
        self.view.borrow().clone()
    }

    fn is_stopped(&self) -> bool {
        self.stopped
    }

    fn has_changed(&self) -> Result<bool> {
        self.view.has_changed().context("session manager stopped")
    }

    fn changed(&mut self) -> BoxFuture<'_, Result<ManagedSessionView>> {
        Box::pin(async move {
            self.view
                .changed()
                .await
                .context("session manager stopped")?;
            Ok(self.view())
        })
    }

    fn enqueue_submit(
        &self,
        _command_id: String,
        command: RelayCommand,
    ) -> BoxFuture<'_, Result<PendingRelaySubmit>> {
        let submitted = self.submitted.clone();
        let stopped = self.stopped;
        let accepted_ordinal = self.accepted_ordinal;
        Box::pin(async move {
            ensure!(!stopped, "session manager stopped");
            let submitted = submitted.context("unsupported test operation")?;
            submitted
                .send(command)
                .context("test submit observer stopped")?;
            Ok(PendingRelaySubmit::new(Box::pin(async move {
                Ok(accepted_ordinal)
            })))
        })
    }

    fn enqueue_sync(&self) -> BoxFuture<'_, Result<PendingRelaySync>> {
        let stopped = self.stopped;
        Box::pin(async move {
            ensure!(!stopped, "session manager stopped");
            Ok(PendingRelaySync::new(Box::pin(async { Ok(()) })))
        })
    }

    fn respond_elicitation(
        &self,
        _elicitation_id: String,
        _response: ElicitationResponse,
    ) -> BoxFuture<'_, Result<()>> {
        Box::pin(async { anyhow::bail!("unsupported test operation") })
    }

    fn stop_background_task(&self, _background_task_id: String) -> BoxFuture<'_, Result<()>> {
        Box::pin(async { anyhow::bail!("unsupported test operation") })
    }

    fn reviewer(
        &self,
        _role: Option<String>,
        _action: ReviewerAction,
    ) -> BoxFuture<'_, Result<ReviewerOutcome>> {
        Box::pin(async { anyhow::bail!("unsupported test operation") })
    }
}

struct ReplacementTestControl {
    session_id: String,
    replacement: SessionHandle,
}

impl SessionControlBackend for ReplacementTestControl {
    fn session(&self, session_id: String) -> BoxFuture<'_, Result<SessionHandle>> {
        Box::pin(async move {
            ensure!(
                session_id == self.session_id,
                "session {session_id} is not managed"
            );
            Ok(self.replacement.clone())
        })
    }
}

#[doc(hidden)]
pub fn replacement_session_test_fixture(
    session_id: &str,
    accepted_ordinal: u64,
) -> ReplacementSessionTestFixture {
    let (stopped_view_tx, stopped_view) =
        tokio::sync::watch::channel(ManagedSessionView::default());
    drop(stopped_view_tx);
    let stopped = SessionHandle::new(ReplacementTestSession {
        #[cfg(test)]
        history: None,
        session_id: session_id.to_owned(),
        stopped: true,
        accepted_ordinal,
        submitted: None,
        view: stopped_view,
        _view_guard: None,
    });

    let (view_tx, view) = tokio::sync::watch::channel(ManagedSessionView::default());
    let view_tx = Arc::new(view_tx);
    let (submitted_tx, submitted) = tokio::sync::mpsc::unbounded_channel();
    let replacement = SessionHandle::new(ReplacementTestSession {
        #[cfg(test)]
        history: None,
        session_id: session_id.to_owned(),
        stopped: false,
        accepted_ordinal,
        submitted: Some(submitted_tx),
        view,
        _view_guard: Some(view_tx.clone()),
    });
    let control = SessionControl::new(ReplacementTestControl {
        session_id: session_id.to_owned(),
        replacement,
    });
    ReplacementSessionTestFixture {
        stopped,
        control,
        submitted,
        replacement_view: view_tx,
    }
}

#[cfg(test)]
struct HistoryTestRequest {
    bundle_id: String,
    scope: mj_core::storage::HistoryScope,
    query: String,
    response: tokio::sync::oneshot::Sender<Result<mj_core::storage::PromptHistoryPage>>,
}

#[cfg(test)]
mod storage_tests {
    use super::*;
    use mj_core::storage::{HistoryScope, PromptHistoryEntry, PromptHistoryPage};

    #[tokio::test]
    async fn history_search_yields_until_backend_responds_and_propagates_failures() {
        let (history, mut requests) = tokio::sync::mpsc::unbounded_channel();
        let (view_guard, view) = tokio::sync::watch::channel(ManagedSessionView::default());
        let session = SessionHandle::new(ReplacementTestSession {
            history: Some(history),
            session_id: "session".into(),
            stopped: false,
            accepted_ordinal: 0,
            submitted: None,
            view,
            _view_guard: Some(Arc::new(view_guard)),
        });
        let search = session.search_prompts(
            "bundle".into(),
            HistoryScope::Project,
            "needle".into(),
            None,
            8,
        );
        tokio::pin!(search);
        let request = tokio::select! {
            biased;
            result = &mut search => panic!("search completed before storage replied: {result:?}"),
            request = requests.recv() => request.unwrap(),
        };
        assert_eq!(request.bundle_id, "bundle");
        assert_eq!(request.scope, HistoryScope::Project);
        assert_eq!(request.query, "needle");
        request
            .response
            .send(Err(anyhow::anyhow!("storage unavailable")))
            .unwrap();
        assert!(
            search
                .await
                .unwrap_err()
                .to_string()
                .contains("storage unavailable")
        );

        let search = session.search_prompts(
            "bundle".into(),
            HistoryScope::Project,
            "retry".into(),
            None,
            8,
        );
        tokio::pin!(search);
        let request = tokio::select! {
            biased;
            result = &mut search => panic!("retry completed before storage replied: {result:?}"),
            request = requests.recv() => request.unwrap(),
        };
        request
            .response
            .send(Ok(PromptHistoryPage {
                entries: vec![PromptHistoryEntry {
                    id: 1,
                    session_id: "session".into(),
                    text: "retry works".into(),
                }],
                next: None,
            }))
            .unwrap();
        assert_eq!(search.await.unwrap().entries[0].text, "retry works");
    }
}
