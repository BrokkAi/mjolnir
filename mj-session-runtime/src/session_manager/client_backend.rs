use super::*;

#[derive(Clone)]
pub struct ClientSessionHandle(pub ManagedSessionHandle);

impl mj_client::session::SessionHandleBackend for ClientSessionHandle {
    fn tool_call_detail(
        &self,
        stable_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<Option<mj_core::transcript::ToolCallDetailResult>>>
    {
        let session_id = self.0.session_id().to_owned();
        Box::pin(async move {
            mj_core::runtime::spawn_blocking(move || {
                crate::tool_detail::load_tool_call_detail_with_checkpoint_fallback(
                    &session_id,
                    &stable_id,
                )
            })
            .await
            .context("tool detail lookup task failed")?
        })
    }

    fn transcript_history(
        &self,
        before: Option<mj_core::storage::TranscriptCursor>,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_core::storage::TranscriptHistoryPage>> {
        let session_id = self.0.session_id().to_owned();
        Box::pin(async move {
            mj_core::runtime::spawn_blocking(move || {
                crate::database::load_transcript_history(&session_id, before.as_ref(), 128)?
                    .context("session history is unavailable")
            })
            .await
            .context("earlier conversation history task failed")?
        })
    }

    fn search_prompts(
        &self,
        bundle_id: String,
        scope: mj_core::storage::HistoryScope,
        query: String,
        after: Option<mj_core::storage::HistoryCursor>,
        limit: usize,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_core::storage::PromptHistoryPage>> {
        let session_id = self.0.session_id().to_owned();
        Box::pin(async move {
            mj_core::runtime::spawn_blocking(move || {
                crate::database::search_prompt_page(
                    &session_id,
                    &bundle_id,
                    scope,
                    &query,
                    after,
                    limit,
                )
            })
            .await
            .context("history search task")?
        })
    }

    fn session_prompts(
        &self,
    ) -> mj_client::session::BoxFuture<'_, Result<Vec<mj_core::storage::PromptHistoryEntry>>> {
        let session_id = self.0.session_id().to_owned();
        Box::pin(async move {
            mj_core::runtime::spawn_blocking(move || crate::database::session_prompts(&session_id))
                .await
                .context("session history task")?
        })
    }

    fn config_result(
        &self,
        command_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<Option<Option<String>>>> {
        let session_id = self.session_id().to_owned();
        Box::pin(async move {
            mj_core::runtime::spawn_blocking(move || {
                crate::database::load_config_result(&session_id, &command_id)
            })
            .await
            .context("read configuration completion task")?
        })
    }

    fn clone_box(&self) -> Box<dyn mj_client::session::SessionHandleBackend> {
        Box::new(self.clone())
    }

    fn session_id(&self) -> &str {
        self.0.session_id()
    }

    fn view(&self) -> ManagedSessionView {
        self.0.view()
    }

    fn is_stopped(&self) -> bool {
        self.0.is_stopped()
    }

    fn has_changed(&self) -> Result<bool> {
        self.0.has_changed()
    }

    fn changed(&mut self) -> mj_client::session::BoxFuture<'_, Result<ManagedSessionView>> {
        Box::pin(self.0.changed())
    }

    fn enqueue_submit(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_client::session::PendingRelaySubmit>> {
        Box::pin(async move {
            let pending = self.0.enqueue_submit(command_id, command).await?;
            Ok(mj_client::session::PendingRelaySubmit::new(Box::pin(
                pending.wait(),
            )))
        })
    }

    fn enqueue_sync(
        &self,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_client::session::PendingRelaySync>> {
        Box::pin(async move {
            let pending = self.0.enqueue_sync().await?;
            Ok(mj_client::session::PendingRelaySync::new(Box::pin(
                pending.wait(),
            )))
        })
    }

    fn respond_elicitation(
        &self,
        elicitation_id: String,
        response: ElicitationResponse,
    ) -> mj_client::session::BoxFuture<'_, Result<()>> {
        Box::pin(self.0.respond_elicitation(elicitation_id, response))
    }

    fn stop_background_task(
        &self,
        background_task_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<()>> {
        Box::pin(self.0.stop_background_task(background_task_id))
    }

    fn install_github_token(&self, token: String) -> mj_client::session::BoxFuture<'_, Result<()>> {
        Box::pin(self.0.install_github_token(token))
    }

    fn claim_subagent_requests(
        &self,
        request_ids: Vec<String>,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_client::session::SubagentRequestClaim>> {
        Box::pin(self.0.claim_subagent_requests(request_ids))
    }

    fn reviewer(
        &self,
        _role: Option<String>,
        action: ReviewerAction,
    ) -> mj_client::session::BoxFuture<'_, Result<ReviewerOutcome>> {
        Box::pin(self.0.reviewer(action))
    }
}

#[derive(Clone)]
pub struct ClientSessionControl(pub SessionManagerControl);

impl mj_client::session::SessionControlBackend for ClientSessionControl {
    fn parent_message_route(
        &self,
        session_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_client::session::ParentMessageRoute>> {
        Box::pin(async move {
            let (reply, response) = oneshot::channel();
            self.0
                .launches
                .send(StartingEvent::Route { session_id, reply })
                .context("session manager stopped")?;
            response.await.context("session manager stopped")
        })
    }

    fn snapshot(
        &self,
        session_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<MaterializedSession>> {
        Box::pin(async move {
            if let Some(handle) = self.0.find_session(session_id.clone()).await? {
                handle.sync_now().await?;
                return handle
                    .view()
                    .snapshot
                    .map(|snapshot| snapshot.materialized)
                    .context("session has no transcript yet");
            }
            mj_core::runtime::spawn_blocking(move || {
                crate::database::load_materialized_session(&session_id)
            })
            .await
            .context("load reviewer transcript")??
            .context("session transcript is unavailable")
        })
    }
    fn session(
        &self,
        session_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_client::session::SessionHandle>> {
        Box::pin(async move { Ok(self.0.session(session_id).await?.client()) })
    }

    fn find_session(
        &self,
        session_id: String,
    ) -> mj_client::session::BoxFuture<'_, Result<Option<mj_client::session::SessionHandle>>> {
        Box::pin(async move {
            Ok(self
                .0
                .find_session(session_id)
                .await?
                .map(|handle| handle.client()))
        })
    }
}

impl SessionManagerControl {
    /// Called off the runtime before committing a newly addressable child.
    pub fn register_starting_blocking(
        &self,
        session_id: &str,
    ) -> Result<StartingSessionRegistration> {
        let (reply, response) = oneshot::channel();
        self.launches
            .send(StartingEvent::Register {
                session_id: session_id.into(),
                launches: self.launches.clone(),
                reply,
            })
            .context("session manager stopped")?;
        response
            .blocking_recv()
            .context("session manager stopped")?
    }

    /// Restore ownership of an already committed child create before serving
    /// messages or resuming its launch after daemon replacement.
    pub async fn restore_starting(&self, session_id: String) -> Result<()> {
        let (reply, response) = oneshot::channel();
        self.launches
            .send(StartingEvent::Restore { session_id, reply })
            .context("session manager stopped")?;
        response.await.context("session manager stopped")?
    }

    /// Narrow this controller-owned manager to session lookup for a control surface.
    pub fn client(&self) -> mj_client::session::SessionControl {
        mj_client::session::SessionControl::new(ClientSessionControl(self.clone()))
    }

    pub async fn session(&self, session_id: impl Into<String>) -> Result<ManagedSessionHandle> {
        let session_id = session_id.into();
        self.find_session(session_id.clone())
            .await?
            .with_context(|| format!("session {session_id} is not managed"))
    }

    /// The session's handle, or `None` while it has no actor.
    pub async fn find_session(
        &self,
        session_id: impl Into<String>,
    ) -> Result<Option<ManagedSessionHandle>> {
        let (reply, response) = oneshot::channel();
        self.commands
            .send(ManagerCommand::Session {
                session_id: session_id.into(),
                reply,
            })
            .await
            .context("session manager stopped")?;
        response.await.context("session manager stopped")
    }

    /// Wait until the session manager has a live actor matching the session's
    /// current target, without polling or a guessed timeout.
    pub async fn wait_for_session_ready(
        &self,
        session_id: impl Into<String>,
    ) -> Result<ManagedSessionHandle> {
        let (reply, response) = oneshot::channel();
        self.commands
            .send(ManagerCommand::WaitForSession {
                session_id: session_id.into(),
                reply,
            })
            .await
            .context("session manager stopped")?;
        response.await.context("session manager stopped")?
    }

    pub async fn wait_for_session(
        &self,
        session_id: &str,
        timeout: Duration,
    ) -> Result<ManagedSessionHandle> {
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
