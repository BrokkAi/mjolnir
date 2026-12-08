use super::*;

pub struct FinalSyncReceipt {
    pub sync_exclusion: mj_core::recovery_gate::ProjectMemorySyncGuard,
    pub generation: i64,
    pub worker_fields_ordinal: u64,
    pub published_at_ms: i64,
}

impl std::fmt::Debug for FinalSyncReceipt {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter
            .debug_struct("FinalSyncReceipt")
            .field("generation", &self.generation)
            .field("worker_fields_ordinal", &self.worker_fields_ordinal)
            .field("published_at_ms", &self.published_at_ms)
            .finish_non_exhaustive()
    }
}

#[derive(Clone)]
pub struct SessionManagerControl {
    pub session_gate: Arc<crate::recovery_gate::RecoveryGate>,
    pub credential_wakes: Arc<crate::worker_client::CredentialWakes>,
    pub harness_failure: Arc<std::sync::OnceLock<HarnessFailureHandler>>,
    pub guardian_stage1: Arc<std::sync::OnceLock<Arc<dyn GuardianStage1>>>,
    pub guardian_stats: Arc<std::sync::OnceLock<GuardianStatsRecorder>>,
    pub sync_repositories: Arc<std::sync::OnceLock<SyncRepositoryProvider>>,
    pub model_policies: watch::Sender<BTreeMap<String, SessionModelPolicy>>,
    pub session_cpu: watch::Receiver<SessionCpuTable>,
    pub commands: mpsc::Sender<ManagerCommand>,
    pub launches: mpsc::UnboundedSender<StartingEvent>,
}

/// Owns a pre-commit launch registration. Publication hands it to the durable
/// state feed; every earlier exit releases it through the manager's channel.
pub struct StartingSessionRegistration {
    pub session_id: Option<String>,
    pub launches: mpsc::UnboundedSender<StartingEvent>,
}

impl StartingSessionRegistration {
    pub fn publish(mut self) -> Result<()> {
        let (reply, response) = oneshot::channel();
        self.launches
            .send(StartingEvent::Published {
                session_id: self
                    .session_id
                    .as_ref()
                    .expect("registration is held")
                    .clone(),
                reply,
            })
            .context("session manager stopped")?;
        response
            .blocking_recv()
            .context("session manager stopped")??;
        self.session_id = None;
        Ok(())
    }
}

impl Drop for StartingSessionRegistration {
    fn drop(&mut self) {
        if let Some(session_id) = self.session_id.take()
            && self
                .launches
                .send(StartingEvent::Aborted {
                    session_id: session_id.clone(),
                })
                .is_err()
        {
            tracing::debug!(
                session_id,
                "session manager already stopped before launch registration release"
            );
        }
    }
}

#[derive(Clone, Debug)]
pub struct ManagedSessionHandle {
    pub session_id: String,
    pub commands: mpsc::Sender<ActorCommand>,
    pub releases: mpsc::UnboundedSender<ReturnedConnection>,
    pub view: watch::Receiver<ManagedSessionView>,
}

impl SessionManagerControl {
    /// `None` resolves repositories through the provider; `Some` uses exactly
    /// the supplied list, including an empty list for native-only capture.
    pub async fn final_live_sync(
        &self,
        session_id: &str,
        trigger: &'static str,
        repositories: Option<Vec<mj_core::relay::SyncRepository>>,
        history_only: bool,
    ) -> Result<FinalSyncReceipt> {
        let actor = self.find_session(session_id).await?.with_context(|| format!("cannot perform final live sync for {session_id}: the session's worker must be running and registered as its desired target"))?;
        let (reply, response) = oneshot::channel();
        actor
            .commands
            .send(ActorCommand::FinalLiveSync {
                trigger,
                repositories,
                history_only,
                reply,
            })
            .await
            .context("session actor stopped before final live sync")?;
        response
            .await
            .context("session actor stopped during final live sync")?
    }

    /// Exclude mirror work even when the session currently has no actor.
    pub async fn hold_live_sync(
        &self,
        session_id: &str,
    ) -> Result<mj_core::recovery_gate::ProjectMemorySyncGuard> {
        Ok(self
            .session_gate
            .project_memory_sync_slot(session_id)
            .checkpoint()
            .await)
    }

    pub fn install_sync_repository_provider(&self, provider: SyncRepositoryProvider) {
        assert!(
            self.sync_repositories.set(provider).is_ok(),
            "sync repository provider installed once"
        );
    }

    pub fn install_guardian_stats_recorder(&self, recorder: GuardianStatsRecorder) {
        assert!(
            self.guardian_stats.set(recorder).is_ok(),
            "Guardian stats recorder installed once"
        );
    }

    pub fn install_guardian_stage1(&self, classifier: Arc<dyn GuardianStage1>) {
        assert!(
            self.guardian_stage1.set(classifier).is_ok(),
            "Guardian Stage 1 classifier installed once"
        );
    }

    pub fn install_harness_failure_handler(&self, handler: HarnessFailureHandler) {
        assert!(
            self.harness_failure.set(handler).is_ok(),
            "readiness failure handler installed once"
        );
    }
}

/// Exclusive ownership of a session actor's existing relay connection.
///
/// Lifecycle operations use this instead of opening a competing projection
/// client. Dropping an unreleased lease drops the proxy connection, which in
/// turn cancels any ordinary relay checkpoint barrier.
///
/// Prompt submissions that arrive while the lease is active are not rejected.
/// The actor queues them and forwards them in arrival order once the lease is
/// released or dropped.
pub struct ManagedSessionLease {
    pub session_id: String,
    pub lease_id: Option<u64>,
    pub connection: Option<StandaloneSession>,
    pub releases: mpsc::UnboundedSender<ReturnedConnection>,
}

impl ManagedSessionLease {
    pub fn connection_mut(&mut self) -> &mut StandaloneSession {
        self.connection
            .as_mut()
            .expect("managed session lease has already been released")
    }

    /// Swap the leased proxy after the worker process behind it was replaced.
    /// The actor stays leased, so queued prompts cannot race the new latch.
    pub fn replace_connection(&mut self, connection: StandaloneSession) {
        drop(self.connection.take());
        self.connection = Some(connection);
    }

    pub fn release(mut self) {
        let lease_id = self
            .lease_id
            .take()
            .expect("managed session lease has already been released");
        let connection = self.connection.take();
        if let Err(error) = self.releases.send(ReturnedConnection {
            lease_id,
            connection: connection.map(Box::new),
        }) {
            tracing::warn!(
                session_id = %self.session_id,
                operation = "lease_release",
                %error,
                "session actor stopped before receiving released relay connection"
            );
        }
    }
}

impl Drop for ManagedSessionLease {
    fn drop(&mut self) {
        let Some(lease_id) = self.lease_id.take() else {
            return;
        };
        // Drop the proxy before telling the actor to reconnect so the relay
        // observes EOF and releases any abandoned checkpoint barrier first.
        drop(self.connection.take());
        if let Err(error) = self.releases.send(ReturnedConnection {
            lease_id,
            connection: None,
        }) {
            tracing::warn!(
                session_id = %self.session_id,
                operation = "lease_drop",
                %error,
                "session actor stopped before receiving dropped relay lease"
            );
        }
    }
}

impl ManagedSessionHandle {
    /// Narrow this controller-owned handle to the operations a control surface uses.
    pub fn client(&self) -> mj_client::session::SessionHandle {
        mj_client::session::SessionHandle::new(ClientSessionHandle(self.clone()))
    }

    pub fn session_id(&self) -> &str {
        &self.session_id
    }

    pub fn view(&self) -> ManagedSessionView {
        self.view.borrow().clone()
    }

    /// Whether the per-session actor behind this handle has retired. The
    /// manager itself may still be alive with a replacement actor, so callers
    /// holding long-lived handles use this to reacquire the current one.
    pub fn is_stopped(&self) -> bool {
        self.commands.is_closed()
    }

    pub fn has_changed(&self) -> Result<bool> {
        self.view.has_changed().context("session manager stopped")
    }

    pub async fn changed(&mut self) -> Result<ManagedSessionView> {
        self.view
            .changed()
            .await
            .context("session manager stopped")?;
        Ok(self.view())
    }

    pub async fn submit(&self, command_id: String, command: RelayCommand) -> Result<u64> {
        self.enqueue_submit(command_id, command).await?.wait().await
    }

    pub async fn enqueue_submit(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> Result<PendingRelaySubmit> {
        self.enqueue_submit_inner(command_id, command).await
    }

    /// Mailbox submissions share ordinary actor admission and command-ID
    /// retries, but expose terminal outbox disposition to their delivery owner.
    pub async fn deliver_mailbox_event(
        &self,
        event: mj_core::mailbox::MailboxEvent,
    ) -> Result<crate::mailbox_outbox::MailboxEventDelivery> {
        use crate::database::MailboxDeliveryState;
        use crate::mailbox_outbox::MailboxEventDelivery;

        let event_key = event.key.clone();
        let pending = self
            .enqueue_submit(
                crate::mailbox_outbox::mailbox_command_id(&event_key),
                RelayCommand::DeliverMailboxEvent { event },
            )
            .await?;
        match pending.response.await.context("session manager stopped")? {
            Ok(ordinal) => Ok(MailboxEventDelivery::Accepted(ordinal)),
            Err(failure) => {
                let session_id = self.session_id.clone();
                let status = mj_core::runtime::spawn_blocking(move || {
                    crate::database::mailbox_delivery_state(&session_id, &event_key)
                })
                .await
                .context("mailbox disposition reader failed")??;
                match status {
                    MailboxDeliveryState::Discarded => Ok(MailboxEventDelivery::Discarded),
                    MailboxDeliveryState::Failed(reason) => {
                        Ok(MailboxEventDelivery::Failed(reason))
                    }
                    // Only the actor returns acceptance after relay catch-up;
                    // an error may leave a pre-/clear receipt in SQLite.
                    MailboxDeliveryState::Accepted(_) | MailboxDeliveryState::Pending
                        if !failure.unconfirmed && !failure.refused =>
                    {
                        Ok(MailboxEventDelivery::Pending(failure.failure.message))
                    }
                    MailboxDeliveryState::Accepted(_) | MailboxDeliveryState::Pending => {
                        Err(anyhow::anyhow!(failure.failure.message))
                    }
                }
            }
        }
    }

    pub async fn enqueue_submit_inner(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> Result<PendingRelaySubmit> {
        let (reply, response) = oneshot::channel();
        self.commands
            .send(ActorCommand::Submit {
                queued_at: Instant::now(),
                command_id,
                command,
                reply,
            })
            .await
            .context("session manager stopped")?;
        Ok(PendingRelaySubmit { response })
    }

    pub async fn sync_now(&self) -> Result<()> {
        self.enqueue_sync().await?.wait().await
    }

    pub async fn respond_elicitation(
        &self,
        elicitation_id: String,
        response: ElicitationResponse,
    ) -> Result<()> {
        let (reply, result) = oneshot::channel();
        self.commands
            .send(ActorCommand::RespondElicitation {
                elicitation_id,
                response,
                reply,
            })
            .await
            .context("session manager stopped")?;
        result
            .await
            .context("session manager stopped")?
            .map_err(anyhow::Error::msg)
    }

    pub async fn stop_background_task(&self, background_task_id: String) -> Result<()> {
        let (reply, result) = oneshot::channel();
        self.commands
            .send(ActorCommand::StopBackgroundTask {
                background_task_id,
                reply,
            })
            .await
            .context("session manager stopped")?;
        result
            .await
            .context("session manager stopped")?
            .map_err(anyhow::Error::msg)
    }

    /// Install background text the harness reads with the next real prompt.
    /// It creates no transcript turn, so the user never sees it.
    pub async fn install_prompt_context(&self, text: String) -> Result<()> {
        let (reply, result) = oneshot::channel();
        self.commands
            .send(ActorCommand::InstallPromptContext { text, reply })
            .await
            .context("session manager stopped")?;
        result
            .await
            .context("session manager stopped")?
            .map_err(anyhow::Error::msg)
    }

    /// Drive the session's turn-review reviewer.
    ///
    /// The reviewer shares this session's relay connection, so its actions
    /// queue behind the session's own and are refused while a lifecycle
    /// operation holds the connection.
    pub async fn reviewer(&self, action: ReviewerAction) -> Result<ReviewerOutcome> {
        let (reply, result) = oneshot::channel();
        self.commands
            .send(ActorCommand::Reviewer {
                queued_at: std::time::Instant::now(),
                role: None,
                action,
                reply,
            })
            .await
            .context("session manager stopped")?;
        result.await.context("session manager stopped")?
    }

    pub async fn enqueue_sync(&self) -> Result<PendingRelaySync> {
        let (reply, response) = oneshot::channel();
        self.commands
            .send(ActorCommand::Sync { reply })
            .await
            .context("session manager stopped")?;
        Ok(PendingRelaySync { response })
    }

    /// Run `job` on this session actor's own relay connection. The job is
    /// refused, never dropped, when the actor cannot run it.
    pub async fn run_on_connection(&self, job: Box<dyn RelayConnectionJob>) {
        if let Err(error) = self.commands.send(ActorCommand::RelayJob { job }).await
            && let ActorCommand::RelayJob { job } = error.0
        {
            job.refuse(RelayJobDeferred(crate::session_manager::RELAY_JOB_ACTOR_STOPPED).into());
        }
    }

    /// Durably claim queued sub-agent requests on this session's own relay
    /// connection before any of them is executed.
    ///
    /// A worker older than the claim protocol answers `Unsupported`, and the
    /// caller executes as before. A transport failure is an error: the caller
    /// must keep the request retryable rather than treat it as withdrawn.
    pub async fn claim_subagent_requests(
        &self,
        request_ids: Vec<String>,
    ) -> Result<mj_client::session::SubagentRequestClaim> {
        let (reply, response) = oneshot::channel();
        self.run_on_connection(Box::new(ClaimSubagentRequestsJob { request_ids, reply }))
            .await;
        response.await.context("session manager stopped")?
    }

    /// Replace the worker's token on its actor-owned relay connection. This
    /// keeps export from opening a second connection while a turn is active.
    pub async fn install_github_token(&self, token: String) -> Result<()> {
        let (reply, response) = oneshot::channel();
        self.run_on_connection(Box::new(InstallGithubTokenJob { token, reply }))
            .await;
        response
            .await
            .context("GitHub token refresh did not receive a relay result")?
            .map_err(anyhow::Error::msg)
    }

    pub async fn lease_connection(
        &self,
        admission: &impl crate::recovery_gate::HoldsSession,
    ) -> Result<ManagedSessionLease> {
        self.lease_connection_for(LeaseMode::Normal, admission)
            .await
    }

    /// Reserve a worker's control channel only once it is safe to replace.
    pub async fn lease_idle_connection(
        &self,
        harness: mj_core::config::HarnessKind,
        replacement: mj_core::activity::WorkerReplacement,
        admission: &impl crate::recovery_gate::HoldsSession,
    ) -> Result<Option<ManagedSessionLease>> {
        match self
            .lease_connection_for(LeaseMode::IdleReplacement(harness, replacement), admission)
            .await
        {
            Ok(lease) => Ok(Some(lease)),
            Err(error) if error.is::<SessionNotIdle>() => Ok(None),
            Err(error) => Err(error),
        }
    }

    pub async fn lease_connection_for_idle_suspend(
        &self,
        admission: &impl crate::recovery_gate::HoldsSession,
        command_id: String,
    ) -> Result<ManagedSessionLease> {
        self.lease_connection_for(LeaseMode::IdleSuspend { command_id }, admission)
            .await
    }

    async fn lease_connection_for(
        &self,
        mode: LeaseMode,
        admission: &impl crate::recovery_gate::HoldsSession,
    ) -> Result<ManagedSessionLease> {
        let (reply, response) = oneshot::channel();
        self.commands
            .send(ActorCommand::Lease {
                admission: admission.admission().lease(&self.session_id).await?,
                returns: self.releases.clone(),
                mode,
                reply,
            })
            .await
            .context("session manager stopped")?;
        response.await.context("session manager stopped")?
    }
}

struct ClaimSubagentRequestsJob {
    request_ids: Vec<String>,
    reply: oneshot::Sender<Result<mj_client::session::SubagentRequestClaim>>,
}

impl RelayConnectionJob for ClaimSubagentRequestsJob {
    fn run<'a>(self: Box<Self>, client: &'a mut RelayClient) -> futures::future::BoxFuture<'a, ()> {
        Box::pin(async move {
            use mj_client::session::SubagentRequestClaim;
            let result = if client.protocol_version() < mj_core::relay::RELAY_COLOCATED_P2P_PROTOCOL
            {
                Ok(SubagentRequestClaim::Unsupported)
            } else {
                client
                    .claim_subagent_requests(self.request_ids)
                    .await
                    .map(
                        |(
                            claimed,
                            peer_accepted_request_ids,
                            peer_may_have_delivered_request_ids,
                            peer_event_keys,
                        )| SubagentRequestClaim::Claimed {
                            claimed,
                            peer_accepted_request_ids,
                            peer_may_have_delivered_request_ids,
                            peer_event_keys,
                        },
                    )
                    .map_err(|error| anyhow::Error::msg(format!("{error:#}")))
            };
            let _ = self.reply.send(result);
        })
    }

    fn refuse(self: Box<Self>, error: anyhow::Error) {
        // Keep the error's type: the caller tells a deferral from a failure.
        let _ = self.reply.send(Err(error));
    }
}

struct InstallGithubTokenJob {
    token: String,
    reply: oneshot::Sender<std::result::Result<(), String>>,
}

impl RelayConnectionJob for InstallGithubTokenJob {
    fn run<'a>(self: Box<Self>, client: &'a mut RelayClient) -> futures::future::BoxFuture<'a, ()> {
        Box::pin(async move {
            let expected = mj_core::credentials::GithubTokenSnapshot::of(&self.token);
            let result = client
                .install_github_token(&self.token)
                .await
                .and_then(|installed| {
                    anyhow::ensure!(
                        installed == expected,
                        "worker GitHub token fingerprint did not match after install"
                    );
                    Ok(())
                })
                .map_err(|error| format!("{error:#}"));
            if self.reply.send(result).is_err() {
                tracing::debug!("GitHub token refresh result receiver was dropped");
            }
        })
    }

    fn refuse(self: Box<Self>, error: anyhow::Error) {
        let _ = self.reply.send(Err(format!("{error:#}")));
    }
}

#[derive(Debug)]
pub struct SessionNotIdle;

impl std::fmt::Display for SessionNotIdle {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("session still has work in flight; upgrade deferred")
    }
}

impl std::error::Error for SessionNotIdle {}

pub struct PendingRelaySubmit {
    pub response: oneshot::Receiver<std::result::Result<u64, SubmitFailure>>,
}

impl PendingRelaySubmit {
    pub async fn wait(self) -> Result<u64> {
        self.response
            .await
            .map_err(|error| {
                anyhow::Error::new(error).context(mj_client::session::DeliveryUnconfirmed)
            })?
            .map_err(|failure| {
                let SubmitFailure {
                    failure,
                    code,
                    submission_fenced,
                } = failure;
                let mut error = anyhow::Error::msg(failure.message);
                if submission_fenced {
                    error = error.context(super::actor::SubmissionFenced);
                }
                if let Some(code) = code {
                    error = error.context(SubmitRefusalCode(code));
                }
                if failure.unconfirmed {
                    error.context(mj_client::session::DeliveryUnconfirmed)
                } else if failure.refused {
                    error.context(mj_client::session::Refused)
                } else {
                    error
                }
            })
    }
}

pub struct PendingRelaySync {
    pub response: oneshot::Receiver<Result<()>>,
}

impl PendingRelaySync {
    pub async fn wait(self) -> Result<()> {
        self.response.await.context("session manager stopped")?
    }
}

/// In-process refusal detail; the client failure's wire representation is unchanged.
#[derive(Debug)]
pub struct SubmitRefusalCode(pub mj_core::relay::RelayErrorCode);
impl std::fmt::Display for SubmitRefusalCode {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "relay refusal ({:?})", self.0)
    }
}
impl std::error::Error for SubmitRefusalCode {}
