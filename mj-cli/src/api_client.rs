//! A typed client for the daemon's documented `/api/v1` routes.
//!
//! The CLI subcommands are thin: they resolve the viewer URL and the bearer
//! token, serialize the request structs `mj_daemon::server::api`
//! exports, and print what comes back. Keeping the wire shapes in one crate
//! means the CLI and the server cannot disagree about them.

pub(crate) mod events;
mod fetch;
mod pinned_tls;

use std::net::SocketAddr;
use std::time::Duration;

use anyhow::{Context, Result, anyhow, bail};
use mj_daemon::server::api::{
    API_VERSION, API_VERSION_HEADER, ApiSession, CreateWorkspaceRequest, CreateWorkspaceResponse,
    ExportRequest, GithubTokenResponse, MailboxEventRequest, MailboxEventResponse, PromptRequest,
    PromptResponse, PurgeUntrackedRequest, PurgeUntrackedResponse, PushedBranch,
    ResumeSessionRequest, ResumeSessionResponse, SessionListResponse, SessionMessageRequest,
    SessionMessageResponse, StartSessionRequest, StartSessionResponse, SuspendSessionResponse,
    TranscriptResponse, WaitRequest, WaitResponse, WorkspaceListResponse,
};
use serde::Serialize;
use serde::de::DeserializeOwned;

use crate::daemon;

/// How long an ordinary request may take. Every route but `wait` and the
/// exports answers from memory or from SQLite, so this only has to outlast a
/// busy daemon.
const REQUEST_TIMEOUT: Duration = Duration::from_secs(120);
/// How long an export may take. The daemon runs git on the target, which for a
/// large checkout over SSH is slow; its own ceiling is five minutes.
const EXPORT_TIMEOUT: Duration = Duration::from_secs(600);
/// How long starting a review may take. The daemon answers once the review
/// has opened: it waits for a recovery copy or worker upgrade holding the
/// session, then chooses and starts a reviewer, which an Auto choice may try
/// on several profiles.
const REVIEW_START_TIMEOUT: Duration = Duration::from_secs(600);
/// How much longer than the wait itself the HTTP request may take, so a wait
/// that reaches its deadline answers `timeout` rather than failing the client.
const WAIT_SLACK: Duration = Duration::from_secs(30);

/// How a request the daemon refused with 429 (all of its concurrent action
/// slots are taken) is retried. A 429 is answered before the daemon admits
/// the action, so sending it again cannot repeat any work.
#[derive(Debug, Clone, Copy)]
struct BusyRetry {
    first_delay: Duration,
    max_delay: Duration,
    /// How long to keep retrying before reporting the refusal.
    limit: Duration,
}

impl BusyRetry {
    /// Session creation holds a slot until provisioning ends, which over SSH
    /// takes minutes, so the client waits about as long as one provision.
    const DEFAULT: Self = Self {
        first_delay: Duration::from_secs(2),
        max_delay: Duration::from_secs(15),
        limit: Duration::from_secs(600),
    };
}

/// A client for one daemon's API.
pub(crate) struct ApiClient {
    base_url: String,
    daemon_instance: Option<String>,
    daemon_on_client_filesystem: bool,
    token: String,
    busy_retry: BusyRetry,
    /// Where the one "waiting for the daemon" line goes; stderr outside tests.
    wait_notice: fn(&str),
    http: reqwest::Client,
    _ssh_lease: Option<std::sync::Arc<mj_client::daemon::ssh::SshLease>>,
}

impl ApiClient {
    /// Resolve the daemon's viewer URL and the bearer token, starting the
    /// daemon if it is not running.
    ///
    /// Every step here is a read. When an automatic upgrade replaces the
    /// daemon between them, the steps are asked of the new daemon: a client
    /// that started during a handoff then works instead of failing on the
    /// old daemon's closed connection.
    pub(crate) async fn connect() -> Result<Self> {
        let deadline = std::time::Instant::now() + HANDOFF_FOLLOW_LIMIT;
        let mut replaced = 0;
        loop {
            let started = std::time::Instant::now();
            let mut client = daemon::connect_or_start().await?;
            let identity = client.identity().await?;
            let instance_id = &identity.instance_id;
            let daemon_ready = started.elapsed();
            let error = match Self::connect_to(&mut client, &identity).await {
                Ok(connected) => {
                    // A slow command after a handoff has to say whether it
                    // waited for the daemon or for its web API.
                    let total = started.elapsed();
                    if total >= Duration::from_millis(250) {
                        tracing::info!(
                            %instance_id,
                            daemon_ms = daemon_ready.as_millis(),
                            api_ms = (total - daemon_ready).as_millis(),
                            "connected to the daemon's API"
                        );
                    }
                    return Ok(connected);
                }
                Err(error) => error,
            };
            // A daemon handing off refuses until it exits; one that went away
            // under this client was replaced, or failed, in which case the
            // retries are few.
            let follow = if is_daemon_handoff(&error) {
                std::time::Instant::now() < deadline
            } else {
                replaced += 1;
                replaced <= 3 && daemon::daemon_was_replaced(instance_id).await
            };
            if !follow {
                return Err(error);
            }
            tracing::info!(%error, %instance_id, "the daemon was replaced while this client connected; connecting to its replacement");
            tokio::time::sleep(Duration::from_millis(250)).await;
        }
    }

    /// Connect to the daemon only if one is already running. Read-only
    /// diagnostics use this so they never start or replace a daemon.
    pub(crate) async fn connect_running() -> Result<Self> {
        let mut client = mj_client::daemon::connect_existing().await?;
        let identity = client.identity().await?;
        Self::connect_to(&mut client, &identity).await
    }

    pub(crate) async fn connect_to(
        client: &mut daemon::DaemonClient,
        identity: &mj_client::daemon::DaemonIdentity,
    ) -> Result<Self> {
        let (base_url, token) = client.direct_api_endpoint(identity)?.context(
            "the daemon did not publish its loopback HTTP API endpoint; restart the daemon",
        )?;
        let http = http_client(None, None)?;
        probe_api(&http, &base_url).await?;
        let mut api = Self::with_http(base_url, token, http);
        api.daemon_on_client_filesystem = client.shares_client_filesystem(identity);
        api.daemon_instance = Some(identity.instance_id.clone());
        api._ssh_lease = client.ssh_lease();
        Ok(api)
    }

    #[cfg(test)]
    pub(crate) fn new(base_url: String, token: String) -> Result<Self> {
        Ok(Self::with_http(base_url, token, http_client(None, None)?))
    }

    fn with_http(base_url: String, token: String, http: reqwest::Client) -> Self {
        Self {
            base_url: base_url.trim_end_matches('/').to_owned(),
            daemon_instance: None,
            daemon_on_client_filesystem: false,
            token,
            busy_retry: BusyRetry::DEFAULT,
            wait_notice: |line| crate::daemon::emit_terminal_notice(line.to_owned()),
            http,
            _ssh_lease: None,
        }
    }

    pub(crate) fn daemon_instance(&self) -> Option<&str> {
        self.daemon_instance.as_deref()
    }

    pub(crate) fn daemon_on_client_filesystem(&self) -> bool {
        self.daemon_on_client_filesystem
    }

    pub(crate) async fn launch_options(&self) -> Result<mj_daemon::server::api::LaunchOptions> {
        self.get_json("/options").await
    }

    pub(crate) async fn image_start(
        &self,
        request: &mj_client::session_image::ImageRequest,
        status: bool,
    ) -> Result<mj_client::session_image::ImageStarted> {
        self.post_json(
            if status {
                "/images/status"
            } else {
                "/images/build"
            },
            request,
            REQUEST_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn image_follow(
        &self,
        id: &str,
        offset: usize,
    ) -> Result<Option<mj_client::session_image::ImageFollow>> {
        let response = self
            .send_optional(
                self.http
                    .get(self.url(&format!("/images/operations/{id}")))
                    .query(&[("offset", offset)]),
            )
            .await?;
        match response {
            Some(response) => Ok(Some(decode(response).await?)),
            None => Ok(None),
        }
    }

    pub(crate) async fn image_cancel(&self, id: &str) -> Result<()> {
        self.send(
            self.http
                .delete(self.url(&format!("/images/operations/{id}"))),
        )
        .await?;
        Ok(())
    }

    pub(crate) fn base_url(&self) -> &str {
        &self.base_url
    }

    fn url(&self, path: &str) -> String {
        format!("{}/api/v1{path}", self.base_url)
    }

    async fn send(&self, request: reqwest::RequestBuilder) -> Result<reqwest::Response> {
        self.dispatch(request).await?.map_err(ApiError::into_error)
    }

    /// Send a request whose subject may simply not exist: a 404 is `None`
    /// rather than an error, and every other refusal is reported as
    /// [`ApiClient::send`] reports it.
    async fn send_optional(
        &self,
        request: reqwest::RequestBuilder,
    ) -> Result<Option<reqwest::Response>> {
        match self.dispatch(request).await? {
            Ok(response) => Ok(Some(response)),
            Err(failure) if failure.status == reqwest::StatusCode::NOT_FOUND => Ok(None),
            Err(failure) => Err(failure.into_error()),
        }
    }

    /// One request, separating "the API refused it" from "the API could not be
    /// reached or does not speak this contract". Only the refusal is something
    /// a caller may interpret.
    ///
    /// A 429 means the daemon is already running as many actions as it allows
    /// and did not admit this one. The request is sent again with growing
    /// delays for up to [`BusyRetry::limit`], and the first wait is reported
    /// once on stderr so the person sees what the command is waiting for.
    async fn dispatch(
        &self,
        request: reqwest::RequestBuilder,
    ) -> Result<std::result::Result<reqwest::Response, ApiError>> {
        let started = std::time::Instant::now();
        let mut delay = self.busy_retry.first_delay;
        let mut request = request;
        let mut announced = false;
        loop {
            let retry = request.try_clone();
            match self.dispatch_once(request).await? {
                Err(failure) if failure.status == reqwest::StatusCode::TOO_MANY_REQUESTS => {
                    let Some(retry) = retry else {
                        return Ok(Err(failure));
                    };
                    if started.elapsed() + delay > self.busy_retry.limit {
                        return Ok(Err(failure));
                    }
                    if !announced {
                        announced = true;
                        (self.wait_notice)(&waiting_notice(failure.busy));
                        tracing::info!(
                            busy = ?failure.busy,
                            "the daemon's action slots are full; retrying"
                        );
                    }
                    tokio::time::sleep(delay).await;
                    delay = (delay * 2).min(self.busy_retry.max_delay);
                    request = retry;
                }
                outcome => return Ok(outcome),
            }
        }
    }

    async fn dispatch_once(
        &self,
        request: reqwest::RequestBuilder,
    ) -> Result<std::result::Result<reqwest::Response, ApiError>> {
        let response = request
            .bearer_auth(&self.token)
            .send()
            .await
            .context("reach the Mjolnir API")?;
        let status = response.status();
        // Checked before the version: the admission layer refuses a request
        // during a handoff before the API's own layers would mark it.
        if is_handoff_refusal(&response) {
            return Ok(Err(ApiError {
                status,
                message: "the Mjolnir daemon is being replaced by an upgrade".to_owned(),
                busy: None,
                code: Some(mj_daemon::server::api::DAEMON_HANDOFF_CODE.to_owned()),
            }));
        }
        check_version(&response)?;
        if status.is_success() {
            return Ok(Ok(response));
        }
        let body = response.bytes().await.unwrap_or_default();
        let message = serde_json::from_slice::<serde_json::Value>(&body)
            .ok()
            .and_then(|body| {
                body.get("error")
                    .and_then(|error| error.as_str())
                    .map(str::to_owned)
            })
            .unwrap_or_else(|| String::from_utf8_lossy(&body).trim().to_owned());
        let busy = serde_json::from_slice::<serde_json::Value>(&body)
            .ok()
            .and_then(|body| {
                let count = |key: &str| body.get(key)?.as_u64()?.try_into().ok();
                Some((count("running_actions")?, count("action_limit")?))
            });
        let code = serde_json::from_slice::<serde_json::Value>(&body)
            .ok()
            .and_then(|body| body.get("code")?.as_str().map(str::to_owned));
        Ok(Err(ApiError {
            status,
            message,
            busy,
            code,
        }))
    }

    async fn get_json<T: DeserializeOwned>(&self, path: &str) -> Result<T> {
        let response = self
            .send(self.http.get(self.url(path)).timeout(REQUEST_TIMEOUT))
            .await?;
        decode(response).await
    }

    pub(crate) async fn github_token(
        &self,
        owner: Option<&str>,
        repositories: &[String],
    ) -> Result<String> {
        let mut query = Vec::with_capacity(repositories.len() + usize::from(owner.is_some()));
        if let Some(owner) = owner {
            query.push(("owner", owner));
        }
        query.extend(
            repositories
                .iter()
                .map(|repository| ("repo", repository.as_str())),
        );
        let request = self
            .http
            .get(self.url("/github-token"))
            .query(&query)
            .timeout(REQUEST_TIMEOUT);
        let response = self.send(request).await?;
        Ok(decode::<GithubTokenResponse>(response).await?.token)
    }

    async fn post_json<B: Serialize, T: DeserializeOwned>(
        &self,
        path: &str,
        body: &B,
        timeout: Duration,
    ) -> Result<T> {
        let response = self
            .send(self.http.post(self.url(path)).timeout(timeout).json(body))
            .await?;
        decode(response).await
    }

    /// Ask the attached dashboards to change what they show (`mj ui`).
    pub(crate) async fn request_ui(
        &self,
        body: &mj_client::ui_request::UiRequestBody,
    ) -> Result<mj_client::ui_request::UiRequestReceipt> {
        self.post_json("/ui/requests", body, REQUEST_TIMEOUT).await
    }

    pub(crate) async fn workspaces(&self) -> Result<WorkspaceListResponse> {
        self.get_json("/workspaces").await
    }

    /// Create the named workspace, or get the one that already carries the
    /// name. The route is idempotent, so a script may call it every run.
    pub(crate) async fn create_workspace(&self, name: String) -> Result<CreateWorkspaceResponse> {
        self.post_json(
            "/workspaces",
            &CreateWorkspaceRequest { name },
            REQUEST_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn sessions_in_workspace(
        &self,
        workspace_id: Option<String>,
        all: bool,
    ) -> Result<SessionListResponse> {
        let response = self
            .send(
                self.http
                    .get(self.url("/sessions"))
                    .query(&mj_daemon::server::api::SessionListQuery { workspace_id, all })
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?;
        decode(response).await
    }

    pub(crate) async fn message(
        &self,
        session_id: &str,
        request: &SessionMessageRequest,
    ) -> Result<SessionMessageResponse> {
        self.post_json(
            &format!("/sessions/{session_id}/message"),
            request,
            REQUEST_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn models(
        &self,
        profile: &str,
        model: Option<String>,
        unrestricted: bool,
        with_disabled: bool,
    ) -> Result<mj_core::worker_launch::ProfileConfig> {
        let mut request = self
            .http
            .get(self.url(&format!("/profiles/{profile}/config")))
            .timeout(Duration::from_secs(330));
        if let Some(model) = model {
            request = request.query(&[("model", model)]);
        }
        if unrestricted {
            request = request.query(&[("unrestricted", "true")]);
        }
        if with_disabled {
            request = request.query(&[("with_disabled", "true")]);
        }
        decode(self.send(request).await?).await
    }

    pub(crate) async fn profile_login_errors(
        &self,
    ) -> Result<std::collections::BTreeMap<String, String>> {
        decode(
            self.send(
                self.http
                    .get(self.url("/profiles/login-errors"))
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?,
        )
        .await
    }

    pub(crate) async fn set_config(
        &self,
        session: &str,
        request: &mj_daemon::server::api::SetConfigRequest,
    ) -> Result<ApiSession> {
        decode(
            self.send(
                self.http
                    .patch(self.url(&format!("/sessions/{session}/config")))
                    .json(request)
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?,
        )
        .await
    }

    /// One session, or `None` when the daemon knows no session with that id.
    /// An id that names nothing here may still name a session history row.
    pub(crate) async fn session_if_known(&self, session_id: &str) -> Result<Option<ApiSession>> {
        let request = self
            .http
            .get(self.url(&format!("/sessions/{session_id}")))
            .timeout(REQUEST_TIMEOUT);
        match self.send_optional(request).await? {
            Some(response) => decode(response).await.map(Some),
            None => Ok(None),
        }
    }

    /// What the session history index knows about one row, or `None` when the
    /// index holds no session with that id.
    pub(crate) async fn wiki_session(
        &self,
        wiki_id: &str,
    ) -> Result<Option<mj_client::daemon::WikiSessionInfo>> {
        let request = self
            .http
            .get(self.url(&format!("/wiki/sessions/{wiki_id}")))
            .timeout(REQUEST_TIMEOUT);
        match self.send_optional(request).await? {
            Some(response) => decode(response).await.map(Some),
            None => Ok(None),
        }
    }

    /// Start a new session carrying a hand-off compacted from an indexed one.
    pub(crate) async fn wiki_restore(
        &self,
        wiki_id: &str,
        request: &mj_daemon::server::api::WikiRestoreBody,
    ) -> Result<StartSessionResponse> {
        self.post_json(
            &format!("/wiki/sessions/{wiki_id}/restore"),
            request,
            Duration::from_secs(660),
        )
        .await
    }

    pub(crate) async fn start(
        &self,
        request: &StartSessionRequest,
    ) -> Result<StartSessionResponse> {
        self.post_json("/sessions", request, Duration::from_secs(660))
            .await
    }

    pub(crate) async fn prompt(&self, session_id: &str, text: String) -> Result<PromptResponse> {
        self.prompt_with_id(session_id, text, None).await
    }

    pub(crate) async fn prompt_with_id(
        &self,
        session_id: &str,
        text: String,
        command_id: Option<String>,
    ) -> Result<PromptResponse> {
        self.post_json(
            &format!("/sessions/{session_id}/prompt"),
            &PromptRequest { text, command_id },
            REQUEST_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn clear_queue(
        &self,
        session_id: &str,
        command_id: Option<String>,
    ) -> Result<PromptResponse> {
        self.post_json(
            &format!("/sessions/{session_id}/queued-prompts/clear"),
            &mj_daemon::server::api::ClearQueueRequest { command_id },
            REQUEST_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn enqueue_event(
        &self,
        session_id: &str,
        request: &MailboxEventRequest,
    ) -> Result<MailboxEventResponse> {
        self.post_json(
            &format!("/sessions/{session_id}/events"),
            request,
            REQUEST_TIMEOUT,
        )
        .await
    }

    /// Block until a turn ends. The HTTP timeout outlasts the wait itself, so
    /// a deadline is reported by the server as a `timeout` outcome rather than
    /// by the client as a dropped request.
    pub(crate) async fn wait(
        &self,
        session_id: &str,
        request: &WaitRequest,
    ) -> Result<WaitResponse> {
        let timeout = Duration::from_secs(request.timeout_secs.unwrap_or(600)) + WAIT_SLACK;
        self.post_json(&format!("/sessions/{session_id}/wait"), request, timeout)
            .await
    }

    pub(crate) async fn transcript(
        &self,
        session_id: &str,
        after_seq: Option<u64>,
        limit: Option<usize>,
        roles: &[mj_core::transcript::TranscriptRole],
        finished_only: bool,
    ) -> Result<TranscriptResponse> {
        let mut query = Vec::new();
        for role in roles {
            query.push(format!("role={}", role.as_str()));
        }
        if finished_only {
            query.push("finished_only=true".into());
        }
        if let Some(after_seq) = after_seq {
            query.push(format!("after_seq={after_seq}"));
        }
        if let Some(limit) = limit {
            query.push(format!("limit={limit}"));
        }
        let path = match query.is_empty() {
            true => format!("/sessions/{session_id}/transcript"),
            false => format!("/sessions/{session_id}/transcript?{}", query.join("&")),
        };
        self.get_json(&path).await
    }

    pub(crate) async fn events(
        &self,
        filter: &mj_controller::database::ApiEventFilter,
        after_seq: Option<u64>,
    ) -> Result<reqwest::Response> {
        let mut request = self
            .http
            .get(self.url("/events"))
            .header(reqwest::header::ACCEPT, "text/event-stream")
            .query(filter);
        if let Some(after_seq) = after_seq {
            request = request.query(&[("after_seq", after_seq)]);
        }
        let response = self.send(request).await?;
        let content_type = response
            .headers()
            .get(reqwest::header::CONTENT_TYPE)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("");
        if !content_type.starts_with("text/event-stream") {
            bail!("API events endpoint did not return an event stream");
        }
        Ok(response)
    }

    pub(crate) async fn usage(
        &self,
        session_id: &str,
        after_seq: Option<u64>,
        limit: Option<usize>,
    ) -> Result<mj_controller::database::UsagePage> {
        self.get_json(&format!(
            "/sessions/{session_id}/usage?after_seq={}&limit={}",
            after_seq.unwrap_or(0),
            limit.unwrap_or(200)
        ))
        .await
    }

    pub(crate) async fn usage_tree(&self, parent: &str) -> Result<mj_core::storage::UsageTree> {
        self.get_json(&format!("/sessions/{parent}/usage/tree"))
            .await
    }

    pub(crate) async fn usage_report(
        &self,
        query: &mj_core::usage::SessionUsageQuery,
    ) -> Result<mj_core::usage::SessionUsageReport> {
        let request = self
            .http
            .get(self.url("/usage/report"))
            .query(query)
            .timeout(REQUEST_TIMEOUT);
        decode(self.send(request).await?).await
    }

    pub(crate) async fn diff(
        &self,
        session_id: &str,
        base: Option<&str>,
        paths: &[String],
        json: bool,
    ) -> Result<String> {
        let mut request = self
            .http
            .get(self.url(&format!("/sessions/{session_id}/diff")));
        if let Some(base) = base {
            request = request.query(&[("base", base)]);
        }
        if json {
            request = request.query(&[("json", "true")]);
        }
        let paths: Vec<_> = paths.iter().map(|path| ("path", path.as_str())).collect();
        let response = self
            .send(request.query(&paths).timeout(EXPORT_TIMEOUT))
            .await?;
        response.text().await.context("read the session diff")
    }

    pub(crate) async fn put_file(
        &self,
        session_id: &str,
        path: &str,
        body: reqwest::Body,
        content_length: Option<u64>,
        overwrite: bool,
    ) -> Result<mj_daemon::server::api::WriteFileResponse> {
        let mut request = self
            .http
            .put(self.url(&format!("/sessions/{session_id}/files")))
            .query(&[
                ("path", path),
                ("overwrite", if overwrite { "true" } else { "false" }),
            ])
            .header(reqwest::header::CONTENT_TYPE, "application/octet-stream");
        if let Some(len) = content_length {
            request = request.header(reqwest::header::CONTENT_LENGTH, len);
        }
        self.send(request.body(body))
            .await?
            .json()
            .await
            .context("read file injection result")
    }

    pub(crate) async fn elicitations(
        &self,
        session_id: &str,
    ) -> Result<Vec<mj_core::elicitation::ElicitationRequest>> {
        self.get_json(&format!("/sessions/{session_id}/elicitations"))
            .await
    }

    pub(crate) async fn respond_elicitation(
        &self,
        session_id: &str,
        elicitation_id: &str,
        response: &mj_core::elicitation::ElicitationResponse,
    ) -> Result<()> {
        self.send(
            self.http
                .post(self.url(&format!(
                    "/sessions/{session_id}/elicitations/{elicitation_id}"
                )))
                .json(response)
                .timeout(REQUEST_TIMEOUT),
        )
        .await?;
        Ok(())
    }

    /// Export the session's work. A branch push answers JSON; a patch and a
    /// bundle answer bytes, so the caller gets both and uses the one its kind
    /// produced.
    pub(crate) async fn export(
        &self,
        session_id: &str,
        request: &ExportRequest,
    ) -> Result<ExportResult> {
        let response = self
            .send(
                self.http
                    .post(self.url(&format!("/sessions/{session_id}/export")))
                    .timeout(EXPORT_TIMEOUT)
                    .json(request),
            )
            .await?;
        let content_type = response
            .headers()
            .get(reqwest::header::CONTENT_TYPE)
            .and_then(|value| value.to_str().ok())
            .unwrap_or_default()
            .to_owned();
        let notice = response
            .headers()
            .get(mj_daemon::server::api::EXPORT_NOTICE_HEADER)
            .and_then(|value| value.to_str().ok())
            .map(str::to_owned);
        let bytes = response.bytes().await.context("read the export")?.to_vec();
        if content_type.starts_with("application/json") {
            let pushed =
                serde_json::from_slice::<PushedBranch>(&bytes).context("read the pushed branch")?;
            return Ok(ExportResult::Branch(pushed));
        }
        Ok(ExportResult::Bytes { bytes, notice })
    }

    pub(crate) fn suspend_preflight_query(dry_run: bool, without_checkpoint: bool) -> &'static str {
        match (dry_run, without_checkpoint) {
            (true, true) => "?dry_run=true&without_checkpoint=true",
            (true, false) => "?dry_run=true",
            (false, true) => "?without_checkpoint=true",
            (false, false) => "",
        }
    }

    pub(crate) async fn resolve_suspend_blockers(
        &self,
        session_id: &str,
    ) -> Result<mj_core::suspend_consent::ResolveSuspendBlockersResponse> {
        let response = self
            .send(
                self.http
                    .post(self.url(&format!("/sessions/{session_id}/suspend-resolve-blockers"))),
            )
            .await?;
        serde_json::from_slice(&response.bytes().await?)
            .context("decode blocker remediation result")
    }
    pub(crate) async fn suspend_preflight(
        &self,
        session_id: &str,
        dry_run: bool,
        without_checkpoint: bool,
        history_only: bool,
    ) -> Result<mj_core::suspend_consent::SuspendPreflight> {
        let mut query = Self::suspend_preflight_query(dry_run, without_checkpoint).to_owned();
        if history_only {
            query.push_str(if query.is_empty() {
                "?history_only=true"
            } else {
                "&history_only=true"
            });
        }
        let response = self
            .send(
                self.http
                    .get(self.url(&format!("/sessions/{session_id}/suspend-preflight{query}")))
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?;
        let body = response
            .bytes()
            .await
            .context("read the suspend preflight answer")?;
        serde_json::from_slice(&body).context("decode the suspend preflight answer")
    }

    /// Ask the daemon to suspend a session. The answer says how many
    /// sub-agents the suspend stops, and warns when some of them have not
    /// handed back.
    pub(crate) async fn suspend(
        &self,
        session_id: &str,
        consent: &mj_core::suspend_consent::SuspendConsent,
    ) -> Result<SuspendSessionResponse> {
        let mut payload = serde_json::json!({
            "discard_untracked": consent.discard_untracked,
            "abort_operations": consent.abort_operations,
            "without_checkpoint": consent.without_checkpoint,
            "history_only": consent.history_only,
        });
        if consent.confirm_no_checkpoint {
            payload["confirm_no_checkpoint"] = serde_json::json!(true);
        }
        let response = self
            .send(
                self.http
                    .post(self.url(&format!("/sessions/{session_id}/suspend")))
                    .json(&payload)
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?;
        let body = response.bytes().await.context("read the suspend answer")?;
        if body.is_empty() {
            return Ok(SuspendSessionResponse {
                session_id: session_id.to_owned(),
                ..SuspendSessionResponse::default()
            });
        }
        serde_json::from_slice(&body).context("read the suspend answer")
    }

    pub(crate) async fn purge_untracked(
        &self,
        request: &PurgeUntrackedRequest,
    ) -> Result<PurgeUntrackedResponse> {
        // No total or read timeout. Ctrl-C drops this process, which closes
        // the connection, and the daemon stops the batch on that disconnect.
        let response = self
            .send(
                self.http
                    .post(self.url("/checkpoints/purge-untracked"))
                    .json(request),
            )
            .await?;
        decode(response).await
    }

    pub(crate) async fn destroy(&self, session_id: &str) -> Result<()> {
        self.send(
            self.http
                .post(self.url(&format!("/sessions/{session_id}/destroy")))
                .json(&serde_json::json!({}))
                .timeout(REQUEST_TIMEOUT),
        )
        .await
        .map(|_| ())
    }

    pub(crate) async fn notices(
        &self,
        session_id: &str,
    ) -> Result<Vec<mj_client::daemon::RuntimeNotice>> {
        decode(
            self.send(
                self.http
                    .get(self.url(&format!("/sessions/{session_id}/notices")))
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?,
        )
        .await
    }

    /// Ask the daemon to resume a stopped session. It answers as soon as the
    /// resume is admitted, so this does not wait for the session to come up.
    pub(crate) async fn resume(
        &self,
        session_id: &str,
        request: &ResumeSessionRequest,
    ) -> Result<ResumeSessionResponse> {
        self.post_json(
            &format!("/sessions/{session_id}/resume"),
            request,
            REQUEST_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn interrupt_turn(&self, session_id: &str) -> Result<()> {
        self.send(
            self.http
                .post(self.url(&format!("/sessions/{session_id}/interrupt-turn")))
                .timeout(REQUEST_TIMEOUT),
        )
        .await
        .map(|_| ())
    }

    pub(crate) async fn restart_session(&self, session_id: &str) -> Result<serde_json::Value> {
        let response = self
            .send(
                self.http
                    .post(self.url(&format!("/sessions/{session_id}/restart")))
                    .timeout(REQUEST_TIMEOUT),
            )
            .await?;
        let text = response.text().await?;
        if text.trim().is_empty() {
            Ok(serde_json::json!({ "session_id": session_id, "restarted": true }))
        } else {
            Ok(serde_json::from_str(&text).unwrap_or_else(
                |_| serde_json::json!({ "session_id": session_id, "restarted": true }),
            ))
        }
    }

    /// Start a one-off review of the turn the session just finished. The
    /// daemon answers once the review has opened, which includes choosing and
    /// starting a reviewer, so this may take minutes.
    pub(crate) async fn start_review(
        &self,
        session_id: &str,
    ) -> Result<mj_daemon::server::api::StartReviewResponse> {
        let response = self
            .send(
                self.http
                    .post(self.url(&format!("/sessions/{session_id}/review")))
                    .timeout(REVIEW_START_TIMEOUT),
            )
            .await?;
        decode(response).await
    }

    /// The review the session has open, if any.
    pub(crate) async fn review_status(
        &self,
        session_id: &str,
    ) -> Result<mj_daemon::server::api::ReviewStatusResponse> {
        self.get_json(&format!("/sessions/{session_id}/review"))
            .await
    }

    /// A finished review's per-reviewer output, or the latest when `review_id`
    /// is `None`.
    pub(crate) async fn finished_review(
        &self,
        session_id: &str,
        review_id: Option<&str>,
    ) -> Result<mj_daemon::server::api::FinishedReviewResponse> {
        let mut request = self
            .http
            .get(self.url(&format!("/sessions/{session_id}/reviews")));
        if let Some(review_id) = review_id {
            request = request.query(&[("review", review_id)]);
        }
        let response = self.send(request).await?;
        decode(response).await
    }

    pub(crate) async fn stop_background_task(&self, session_id: &str, task_id: &str) -> Result<()> {
        self.send(
            self.http
                .post(self.url(&format!("/sessions/{session_id}/background-tasks/stop")))
                .json(&mj_daemon::server::api::StopBackgroundTaskRequest {
                    background_task_id: task_id.to_owned(),
                })
                .timeout(REQUEST_TIMEOUT),
        )
        .await
        .map(|_| ())
    }
}

/// The HTTP client for the daemon API. With a pin it trusts only the
/// certificate the daemon published; without one (plain HTTP, or a publicly
/// trusted Tailscale certificate) it verifies as any HTTPS client does.
fn http_client(
    certificate_sha256: Option<&str>,
    resolver: Option<(String, SocketAddr)>,
) -> Result<reqwest::Client> {
    build_http_client(certificate_sha256, resolver, None)
}

fn build_http_client(
    certificate_sha256: Option<&str>,
    resolver: Option<(String, SocketAddr)>,
    proxy: Option<reqwest::Proxy>,
) -> Result<reqwest::Client> {
    let mut builder =
        reqwest::Client::builder().user_agent(concat!("mj/", env!("CARGO_PKG_VERSION")));
    if let Some(proxy) = proxy {
        builder = builder.proxy(proxy);
    }
    builder = builder
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none());
    if let Some((host, address)) = resolver {
        builder = builder.resolve(&host, address);
    }
    if let Some(pin) = certificate_sha256 {
        builder = builder.tls_backend_preconfigured(pinned_tls::pinned_client_config(pin)?);
    }
    builder.build().context("build the API HTTP client")
}

/// Preserve a DNS authority for HTTP Host and TLS SNI while sending the
/// connection to the daemon-published local listener.
#[cfg(test)]
fn route_viewer_to_local_socket(
    viewer_url: &str,
    local_address: SocketAddr,
) -> Result<(String, Option<(String, SocketAddr)>)> {
    let mut url = url::Url::parse(viewer_url).context("parse web viewer URL")?;
    let port = url
        .port_or_known_default()
        .context("web viewer URL has no known port")?;
    if port != local_address.port() {
        bail!(
            "web viewer URL port {port} does not match its local listener port {}",
            local_address.port()
        );
    }
    let host = url.host().context("web viewer URL has no host")?;
    let resolver = match host {
        url::Host::Ipv4(ip) if ip.is_unspecified() => {
            if !local_address.is_ipv4() {
                bail!("web viewer wildcard host and local listener use different address families");
            }
            url.set_ip_host(local_address.ip())
                .map_err(|_| anyhow!("could not route web viewer wildcard host"))?;
            None
        }
        url::Host::Ipv6(ip) if ip.is_unspecified() => {
            if !local_address.is_ipv6() {
                bail!("web viewer wildcard host and local listener use different address families");
            }
            url.set_ip_host(local_address.ip())
                .map_err(|_| anyhow!("could not route web viewer wildcard host"))?;
            None
        }
        url::Host::Ipv4(ip) => {
            if local_address.ip() != std::net::IpAddr::V4(ip) {
                bail!("web viewer URL address does not match its local listener address");
            }
            None
        }
        url::Host::Ipv6(ip) => {
            if local_address.ip() != std::net::IpAddr::V6(ip) {
                bail!("web viewer URL address does not match its local listener address");
            }
            None
        }
        url::Host::Domain(host) => Some((host.to_owned(), local_address)),
    };
    Ok((url.into(), resolver))
}

/// An unauthenticated versioned 401 proves the route exists before a token is read.
async fn probe_api(http: &reqwest::Client, base_url: &str) -> Result<()> {
    let response = http
        .get(format!(
            "{}/api/v1/sessions",
            base_url.trim_end_matches('/')
        ))
        .timeout(Duration::from_secs(10))
        .send()
        .await
        .context("reach the daemon API; check `mj daemon status`")?;
    if is_handoff_refusal(&response) {
        return Err(anyhow::Error::new(DaemonHandoff));
    }
    if response.status() == reqwest::StatusCode::NOT_FOUND
        && !response.headers().contains_key(API_VERSION_HEADER)
    {
        bail!("this daemon predates the Mjolnir API; run `mj daemon restart`");
    }
    check_version(&response)?;
    if response.status().is_success() || response.status() == reqwest::StatusCode::UNAUTHORIZED {
        return Ok(());
    }
    bail!(
        "the daemon API is unavailable ({}); check `mj daemon status`",
        response.status()
    )
}

/// A request the API refused, kept apart from a transport failure so a caller
/// can tell "there is no such thing" from "the call did not work".
struct ApiError {
    status: reqwest::StatusCode,
    message: String,
    /// `(running, limit)` when the daemon says how full its action pool is.
    busy: Option<(usize, usize)>,
    /// The daemon's name for the reason, when it gave one. The message stays
    /// free of instructions for one surface; this client adds its own.
    code: Option<String>,
}

/// The daemon answered that an automatic upgrade is replacing it. The request
/// was refused before it was accepted, or was a read the handoff ended, so a
/// caller that can follow the daemon asks the next one.
#[derive(Debug)]
pub(crate) struct DaemonHandoff;

impl std::fmt::Display for DaemonHandoff {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str("the Mjolnir daemon is being replaced by an upgrade")
    }
}

impl std::error::Error for DaemonHandoff {}

/// Whether `error` is a [`DaemonHandoff`].
pub(crate) fn is_daemon_handoff(error: &anyhow::Error) -> bool {
    error.chain().any(|cause| cause.is::<DaemonHandoff>())
}

/// Whether the daemon refused `response` because an upgrade is replacing it.
fn is_handoff_refusal(response: &reqwest::Response) -> bool {
    response.status() == reqwest::StatusCode::SERVICE_UNAVAILABLE
        && response
            .headers()
            .get(mj_daemon::server::UPGRADE_HEADER)
            .is_some_and(|value| value == "pending")
}

/// How long a client follows one daemon replacement before it reports it. A
/// daemon that closed admission exits in seconds; this only bounds a fault.
const HANDOFF_FOLLOW_LIMIT: Duration = Duration::from_secs(300);

impl ApiClient {
    /// Connect to the daemon that replaces one being upgraded. Until the old
    /// daemon has exited, connecting can still reach it; [`ApiClient::connect`]
    /// asks again until the new one answers.
    pub(crate) async fn connect_after_handoff() -> Result<Self> {
        tokio::time::sleep(Duration::from_millis(250)).await;
        Self::connect().await
    }
}

impl ApiError {
    fn into_error(self) -> anyhow::Error {
        if self.code.as_deref() == Some(mj_daemon::server::api::DAEMON_HANDOFF_CODE) {
            return anyhow::Error::new(DaemonHandoff);
        }
        let remedy = match self.code.as_deref() {
            Some(mj_core::subagent::CHOICE_UNAVAILABLE_CODE) => {
                " Configure [subagents.straightforward] and optionally [subagents.subtle] in config.toml or TUI Settings → Sub-agents."
            }
            _ => "",
        };
        match self.message.is_empty() {
            true => anyhow!("the Mjolnir API answered {}", self.status),
            false => anyhow!(
                "the Mjolnir API answered {}: {}{remedy}",
                self.status,
                self.message
            ),
        }
    }
}

/// The one line printed when a command starts waiting for the daemon to admit
/// it. A daemon that does not report its counts gets the same line without them.
fn waiting_notice(busy: Option<(usize, usize)>) -> String {
    match busy {
        Some((running, limit)) => format!(
            "Waiting for the daemon: {running} of {limit} actions are in use (sessions still starting). Retrying until one frees up."
        ),
        None => "Waiting for the daemon: all of its actions are in use (sessions still starting). Retrying until one frees up.".to_owned(),
    }
}

/// What an export answered with.
pub(crate) enum ExportResult {
    Branch(PushedBranch),
    /// A patch or bundle, with the line the daemon added about what the patch
    /// is relative to, if any.
    Bytes {
        bytes: Vec<u8>,
        notice: Option<String>,
    },
}

/// Refuse a response that does not name this contract, or names another major
/// version of it. A client that parsed such a body would be guessing.
fn check_version(response: &reqwest::Response) -> Result<()> {
    let version = response
        .headers()
        .get(API_VERSION_HEADER)
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .ok_or_else(|| {
            anyhow!(
                "the server at this URL did not answer with {API_VERSION_HEADER}; it is not a Mjolnir API"
            )
        })?;
    let major = version.split('.').next().unwrap_or_default();
    if major != API_VERSION {
        bail!(
            "this daemon speaks Mjolnir API version {version}; this `mj` speaks {API_VERSION}. Upgrade whichever is older."
        );
    }
    Ok(())
}

async fn decode<T: DeserializeOwned>(response: reqwest::Response) -> Result<T> {
    let bytes = response.bytes().await.context("read the API response")?;
    serde_json::from_slice(&bytes).with_context(|| {
        format!(
            "read the API response body: {}",
            String::from_utf8_lossy(&bytes)
                .chars()
                .take(200)
                .collect::<String>()
        )
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{Arc, Mutex};

    use axum::extract::{Path as AxumPath, Query, State};
    use axum::http::{HeaderMap, StatusCode};
    use axum::response::IntoResponse;
    use axum::routing::get;
    use axum::{Json, Router};

    type Seen = Arc<Mutex<Vec<String>>>;

    // The client serializer and the server's Axum extractor share this query.
    #[tokio::test]
    async fn usage_report_query_round_trips_through_http_form_encoding() {
        let _ = rustls::crypto::ring::default_provider().install_default();
        for hours in [
            None,
            Some(std::collections::BTreeSet::new()),
            Some([0, 7_200_001].into_iter().collect()),
        ] {
            let query = mj_core::usage::SessionUsageQuery {
                hour_start_ms: Some(3_600_000),
                hour_starts_ms: hours,
                ..Default::default()
            };
            let request = reqwest::Client::new()
                .get("http://localhost/api/v1/usage/report")
                .query(&query)
                .build()
                .unwrap();
            let uri: axum::http::Uri = request.url().as_str().parse().unwrap();
            let Query(decoded) =
                Query::<mj_core::usage::SessionUsageQuery>::try_from_uri(&uri).unwrap();
            assert_eq!(decoded, query);
        }
    }

    fn sample_session(id: &str) -> serde_json::Value {
        serde_json::json!({
            "id": id,
            "workspace_id": "workspace-1",
            "title": "a session",
            "harness_kind": "claude",
            "profile_id": "profile-1",
            "target_id": "target-1",
            "bundle_id": "bundle-1",
            "state": "Running",
            "lifecycle": "live",
            "chat_phase": "idle",
            "is_idle": true,
            "has_error": false,
            "created_at": "2026-09-11T00:00:00Z",
            "updated_at": "2026-09-11T00:00:01Z",
        })
    }

    /// A canned server standing in for the daemon: it records what the client
    /// sent and stamps whichever contract version the test is about.
    async fn serve(version_header: Option<&'static str>) -> (String, Seen) {
        let seen: Seen = Arc::new(Mutex::new(Vec::new()));
        let app = Router::new()
            .route(
                "/api/v1/sessions",
                get(|State(seen): State<Seen>, headers: HeaderMap| async move {
                    record_authorization(&seen, &headers);
                    Json(serde_json::json!({ "sessions": [sample_session("session-1")] }))
                }),
            )
            .route(
                "/api/v1/sessions/{session_id}",
                get(
                    |State(seen): State<Seen>,
                     AxumPath(session_id): AxumPath<String>,
                     headers: HeaderMap| async move {
                        record_authorization(&seen, &headers);
                        Json(sample_session(&session_id))
                    },
                ),
            )
            .route(
                "/api/v1/sessions/{session_id}/files",
                get(
                    |State(seen): State<Seen>,
                     Query(query): Query<std::collections::BTreeMap<String, String>>,
                     headers: HeaderMap| async move {
                        record_authorization(&seen, &headers);
                        seen.lock().unwrap().push(format!("path={}", query["path"]));
                        (
                            [
                                ("content-type", "application/octet-stream"),
                                (
                                    mj_daemon::server::api::FETCHED_PATH_HEADER,
                                    "%2Fworkspace%2Fdocs%2FREADME.md",
                                ),
                            ],
                            b"file bytes".to_vec(),
                        )
                    },
                ),
            )
            .route(
                "/api/v1/sessions/{session_id}/diff",
                get(|State(seen): State<Seen>, Query(query): Query<Vec<(String, String)>>, headers: HeaderMap| async move {
                    record_authorization(&seen, &headers);
                    if query.iter().any(|(key, value)| key == "json" && value == "true") {
                        seen.lock().unwrap().extend(query.iter().map(|(key, value)| format!("{key}={value}")));
                        return (StatusCode::OK, Json(serde_json::json!({
                            "diff": "+task work\n", "base": "a".repeat(40), "head": "c".repeat(40),
                            "head_descends_from_base": false
                        })));
                    }
                    (
                        StatusCode::CONFLICT,
                        Json(serde_json::json!({ "error": "no session base recorded" })),
                    )
                }),
            )
            .layer(axum::middleware::from_fn(
                move |request: axum::extract::Request, next: axum::middleware::Next| async move {
                    let mut response = next.run(request).await;
                    if let Some(version) = version_header {
                        response
                            .headers_mut()
                            .insert(API_VERSION_HEADER, version.parse().unwrap());
                    }
                    response
                },
            ))
            .with_state(seen.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        mj_core::runtime::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        (format!("http://{address}"), seen)
    }

    fn record_authorization(seen: &Seen, headers: &HeaderMap) {
        if let Some(authorization) = headers.get(axum::http::header::AUTHORIZATION) {
            seen.lock()
                .unwrap()
                .push(authorization.to_str().unwrap_or_default().to_owned());
        }
    }

    #[tokio::test]
    async fn diff_metadata_requests_encode_the_revision_and_preserve_resolved_commits() {
        let (url, seen) = serve(Some("1")).await;
        let client = ApiClient::new(url, "secret-token".into()).unwrap();
        let body = client
            .diff(
                "session-1",
                Some("HEAD@{1}"),
                &["-leading".into(), "src/file & notes".into()],
                true,
            )
            .await
            .unwrap();
        let diff: mj_checkpoint::archive::SessionDiff = serde_json::from_str(&body).unwrap();
        assert_eq!(diff.diff, "+task work\n");
        assert_eq!(diff.base, "a".repeat(40));
        assert_eq!(diff.head, "c".repeat(40));
        assert_eq!(diff.head_descends_from_base, Some(false));
        assert_eq!(
            *seen.lock().unwrap(),
            vec![
                "Bearer secret-token",
                "base=HEAD@{1}",
                "json=true",
                "path=-leading",
                "path=src/file & notes"
            ]
        );

        // A worker from before the field answers without it, and the absence
        // reads as "unknown" rather than failing the whole decode.
        let older: mj_checkpoint::archive::SessionDiff =
            serde_json::from_str(r#"{"diff":"+task work\n","base":"aaaa","head":"cccc"}"#).unwrap();
        assert_eq!(older.head_descends_from_base, None);
    }

    #[tokio::test]
    async fn every_call_carries_the_bearer_token_and_reads_the_typed_response() {
        let (url, seen) = serve(Some("1")).await;
        let client = ApiClient::new(url, "secret-token".to_owned()).unwrap();

        let sessions = client.sessions_in_workspace(None, true).await.unwrap();
        assert_eq!(sessions.sessions[0].id, "session-1");
        let session = client
            .session_if_known("session-2")
            .await
            .unwrap()
            .expect("the route answers with the session");
        assert_eq!(session.id, "session-2");
        let fetched = client
            .fetch("session-1", "docs/README.md", false)
            .await
            .unwrap();
        assert_eq!(fetched.kind, mj_checkpoint::archive::FetchedKind::File);
        assert_eq!(fetched.path, "/workspace/docs/README.md");
        let mut bytes = Vec::new();
        std::io::Read::read_to_end(&mut fetched.reader(), &mut bytes).unwrap();
        assert_eq!(bytes, b"file bytes");

        let seen = seen.lock().unwrap().clone();
        assert_eq!(
            seen.iter()
                .filter(|entry| *entry == "Bearer secret-token")
                .count(),
            3,
            "every call authenticates: {seen:?}"
        );
        assert!(
            seen.contains(&"path=docs/README.md".to_owned()),
            "the file path reaches the server as a query: {seen:?}"
        );

        // A refusal reaches the caller as the reason the API gave it.
        let error = client
            .diff("session-1", None, &[], false)
            .await
            .unwrap_err();
        assert!(
            format!("{error:#}").contains("no session base recorded"),
            "unexpected error: {error:#}"
        );
    }

    /// A 429 is sent before the daemon admits anything, so the client sends
    /// the request again until it is admitted, and gives up with the
    /// daemon's own reason once its time runs out.
    // Hard-won: b6e05b62: a 429 refusal for an unaccepted lifecycle request made sequential session creation fail.
    #[tokio::test]
    async fn a_busy_daemon_is_retried_until_it_admits_the_request() {
        let refusals = Arc::new(Mutex::new(2_usize));
        let app = Router::new()
            .route(
                "/api/v1/sessions/{session_id}/prompt",
                axum::routing::post(|State(refusals): State<Arc<Mutex<usize>>>| async move {
                    let mut left = refusals.lock().unwrap();
                    if *left > 0 {
                        *left -= 1;
                        return (
                            StatusCode::TOO_MANY_REQUESTS,
                            Json(serde_json::json!({
                                "error": "at its concurrent action limit",
                                "running_actions": 4,
                                "action_limit": 4,
                            })),
                        );
                    }
                    (
                        StatusCode::ACCEPTED,
                        Json(serde_json::json!({ "turn_id": 7 })),
                    )
                }),
            )
            .layer(axum::middleware::from_fn(
                |request: axum::extract::Request, next: axum::middleware::Next| async move {
                    let mut response = next.run(request).await;
                    response
                        .headers_mut()
                        .insert(API_VERSION_HEADER, "1".parse().unwrap());
                    response
                },
            ))
            .with_state(refusals.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        mj_core::runtime::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        let mut client = ApiClient::new(url, "secret-token".into()).unwrap();
        static NOTICES: Mutex<Vec<String>> = Mutex::new(Vec::new());
        client.wait_notice = |line| NOTICES.lock().unwrap().push(line.to_owned());
        client.busy_retry = BusyRetry {
            first_delay: Duration::from_millis(10),
            max_delay: Duration::from_millis(20),
            limit: Duration::from_secs(5),
        };

        let response = client.prompt("session-1", "hello".into()).await.unwrap();
        assert_eq!(response.turn_id, 7);
        assert_eq!(*refusals.lock().unwrap(), 0);
        // Two refusals were retried, and the person saw one line about them.
        assert_eq!(
            *NOTICES.lock().unwrap(),
            [
                "Waiting for the daemon: 4 of 4 actions are in use (sessions still starting). Retrying until one frees up."
            ]
        );
        assert_eq!(
            waiting_notice(None),
            "Waiting for the daemon: all of its actions are in use (sessions still starting). Retrying until one frees up."
        );

        *refusals.lock().unwrap() = usize::MAX;
        client.busy_retry.limit = Duration::from_millis(50);
        let error = client
            .prompt("session-1", "hello".into())
            .await
            .unwrap_err();
        assert!(
            format!("{error:#}").contains("concurrent action limit"),
            "unexpected error: {error:#}"
        );
    }

    #[tokio::test]
    async fn busy_retry_notices_follow_terminal_ownership() {
        let _lock = crate::daemon::NOTICE_TEST_LOCK.lock().await;
        crate::daemon::capture_notice_stderr();
        let refusals = Arc::new(Mutex::new(1_usize));
        let app = Router::new()
            .route(
                "/api/v1/sessions/{session_id}/prompt",
                axum::routing::post(|State(refusals): State<Arc<Mutex<usize>>>| async move {
                    let mut left = refusals.lock().unwrap();
                    if *left > 0 {
                        *left -= 1;
                        (
                            StatusCode::TOO_MANY_REQUESTS,
                            Json(serde_json::json!({
                                "error": "at its concurrent action limit",
                                "running_actions": 4, "action_limit": 4,
                            })),
                        )
                    } else {
                        (
                            StatusCode::ACCEPTED,
                            Json(serde_json::json!({"turn_id": 7})),
                        )
                    }
                }),
            )
            .layer(axum::middleware::from_fn(
                |request: axum::extract::Request, next: axum::middleware::Next| async move {
                    let mut response = next.run(request).await;
                    response
                        .headers_mut()
                        .insert(API_VERSION_HEADER, "1".parse().unwrap());
                    response
                },
            ))
            .with_state(refusals.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        mj_core::runtime::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        let mut client = ApiClient::new(url, "secret-token".into()).unwrap();
        client.busy_retry = BusyRetry {
            first_delay: Duration::from_millis(10),
            max_delay: Duration::from_millis(20),
            limit: Duration::from_secs(5),
        };
        let owner = crate::daemon::TerminalNoticeOwnership::claim();
        let notices = mj_chat::chat::Notices::default();
        crate::daemon::route_notices_to_dashboard(notices.clone());
        client.prompt("session-1", "hello".into()).await.unwrap();
        assert!(
            notices
                .current()
                .unwrap()
                .contains("Waiting for the daemon")
        );
        drop(owner);
        *refusals.lock().unwrap() = 1;
        client.prompt("session-1", "hello".into()).await.unwrap();
        let stderr = crate::daemon::take_notice_stderr();
        assert_eq!(stderr.len(), 1);
        assert!(stderr[0].contains("Waiting for the daemon"));
    }

    /// A suspend answers with how many sub-agents it stops and a warning for
    /// the ones still at work. An older daemon answers with no body, which
    /// reads as no warning; it still gets the acknowledgement it requires.
    #[tokio::test]
    async fn a_suspend_reads_the_sub_agent_warning_and_an_empty_answer_as_none() {
        let answers = Arc::new(Mutex::new(vec![
            String::new(),
            serde_json::json!({
                "session_id": "session-1",
                "stopped_subagents": 2,
                "subagents_not_handed_back": 1,
                "warning": "1 sub-agent has not handed back; suspending stops it",
            })
            .to_string(),
        ]));
        let bodies: Seen = Arc::new(Mutex::new(Vec::new()));
        let app = Router::new()
            .route(
                "/api/v1/sessions/{session_id}/suspend",
                axum::routing::post(
                    |State((answers, bodies)): State<(Arc<Mutex<Vec<String>>>, Seen)>,
                     body: String| async move {
                        bodies.lock().unwrap().push(body);
                        (StatusCode::ACCEPTED, answers.lock().unwrap().pop().unwrap())
                    },
                ),
            )
            .layer(axum::middleware::from_fn(
                |request: axum::extract::Request, next: axum::middleware::Next| async move {
                    let mut response = next.run(request).await;
                    response
                        .headers_mut()
                        .insert(API_VERSION_HEADER, "1".parse().unwrap());
                    response
                },
            ))
            .with_state((answers, bodies.clone()));
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        mj_core::runtime::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        let client = ApiClient::new(url, "secret-token".into()).unwrap();

        let warned = client
            .suspend(
                "session-1",
                &mj_core::suspend_consent::SuspendConsent::default(),
            )
            .await
            .unwrap();
        assert_eq!(warned.stopped_subagents, 2);
        assert_eq!(warned.subagents_not_handed_back, 1);
        assert_eq!(
            warned.warning.as_deref(),
            Some("1 sub-agent has not handed back; suspending stops it")
        );
        let older = client
            .suspend(
                "session-1",
                &mj_core::suspend_consent::SuspendConsent {
                    discard_untracked: mj_core::suspend_consent::UntrackedConsent::Any,
                    ..Default::default()
                },
            )
            .await
            .unwrap();
        assert_eq!(older.session_id, "session-1");
        assert_eq!(older.warning, None);
        let bodies = bodies.lock().unwrap();
        let first: serde_json::Value = serde_json::from_str(&bodies[0]).unwrap();
        assert_eq!(first["discard_untracked"], "None");
        assert_eq!(first["abort_operations"], "None");
        assert_eq!(first["without_checkpoint"], false);
        let second: serde_json::Value = serde_json::from_str(&bodies[1]).unwrap();
        assert_eq!(second["discard_untracked"], "Any");
        assert_eq!(second["abort_operations"], "None");
        assert_eq!(second["without_checkpoint"], false);
    }

    #[tokio::test]
    async fn api_probe_succeeds_without_reading_a_token() {
        let (url, seen) = serve(Some("1")).await;
        probe_api(&http_client(None, None).unwrap(), &url)
            .await
            .unwrap();
        assert!(
            seen.lock().unwrap().is_empty(),
            "the support probe must not need authentication"
        );
        let (url, _) = serve(Some("2")).await;
        assert!(
            probe_api(&http_client(None, None).unwrap(), &url)
                .await
                .unwrap_err()
                .to_string()
                .contains("version 2")
        );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        let task = mj_core::runtime::spawn(async move {
            axum::serve(listener, Router::new()).await.unwrap();
        });
        assert!(
            probe_api(&http_client(None, None).unwrap(), &url)
                .await
                .unwrap_err()
                .to_string()
                .contains("mj daemon restart")
        );
        task.abort();
    }

    #[tokio::test]
    async fn a_response_without_this_contract_version_is_refused() {
        let (url, _seen) = serve(None).await;
        let error = ApiClient::new(url, "secret-token".to_owned())
            .unwrap()
            .sessions_in_workspace(None, true)
            .await
            .unwrap_err();
        assert!(
            format!("{error:#}").contains(API_VERSION_HEADER),
            "unexpected error: {error:#}"
        );

        let (url, _seen) = serve(Some("2")).await;
        let error = ApiClient::new(url, "secret-token".to_owned())
            .unwrap()
            .sessions_in_workspace(None, true)
            .await
            .unwrap_err();
        assert!(
            format!("{error:#}").contains("version 2"),
            "unexpected error: {error:#}"
        );
    }

    /// Serve the API's unauthenticated probe over HTTPS with a generated
    /// self-signed certificate; returns the URL and the certificate's pin.
    async fn serve_https(
        authority: &str,
        certificate_authority: bool,
    ) -> (String, String, SocketAddr, Seen) {
        mj_daemon::server::install_rustls_crypto_provider();
        let mut params = rcgen::CertificateParams::new(vec!["127.0.0.1".to_owned()]).unwrap();
        if certificate_authority {
            // What `openssl req -x509` makes by default, as the lab does.
            params.is_ca = rcgen::IsCa::Ca(rcgen::BasicConstraints::Unconstrained);
        }
        let key = rcgen::KeyPair::generate().unwrap();
        let certificate = params.self_signed(&key).unwrap();
        let pin = mj_daemon::server::api::served_certificate_sha256(certificate.pem().as_bytes())
            .unwrap();
        let tls = axum_server::tls_rustls::RustlsConfig::from_pem(
            certificate.pem().into_bytes(),
            key.serialize_pem().into_bytes(),
        )
        .await
        .unwrap();
        let seen: Seen = Arc::new(Mutex::new(Vec::new()));
        let app = Router::new()
            .route(
                "/api/v1/sessions",
                get(|State(seen): State<Seen>, headers: HeaderMap| async move {
                    let host = headers
                        .get(axum::http::header::HOST)
                        .and_then(|value| value.to_str().ok())
                        .unwrap_or_default();
                    let authorization = headers
                        .get(axum::http::header::AUTHORIZATION)
                        .and_then(|value| value.to_str().ok())
                        .unwrap_or_default();
                    seen.lock()
                        .unwrap()
                        .push(format!("host={host};authorization={authorization}"));
                    if authorization.is_empty() {
                        return (
                            StatusCode::UNAUTHORIZED,
                            [(API_VERSION_HEADER, API_VERSION)],
                        )
                            .into_response();
                    }
                    Json(serde_json::json!({ "sessions": [sample_session("session-1")] }))
                        .into_response()
                }),
            )
            .layer(axum::middleware::from_fn(
                |request: axum::extract::Request, next: axum::middleware::Next| async move {
                    let mut response = next.run(request).await;
                    response
                        .headers_mut()
                        .insert(API_VERSION_HEADER, API_VERSION.parse().unwrap());
                    response
                },
            ))
            .with_state(seen.clone());
        let listener = if authority.starts_with('[') {
            std::net::TcpListener::bind("[::1]:0").unwrap()
        } else {
            std::net::TcpListener::bind("127.0.0.1:0").unwrap()
        };
        let address = listener.local_addr().unwrap();
        let url = format!("https://{authority}:{}", address.port());
        mj_core::runtime::spawn(async move {
            axum_server::from_tcp_rustls(listener, tls)
                .serve(app.into_make_service())
                .await
                .unwrap();
        });
        (url, pin, address, seen)
    }

    // Hard-won: 374b1915: the CLI rejected the viewer certificate that its daemon publishes and pins.
    #[tokio::test]
    async fn the_cli_reaches_a_viewer_serving_a_self_signed_ca_certificate_by_its_pin() {
        let (url, pin, _, _) = serve_https("127.0.0.1", true).await;
        let error = probe_api(&http_client(None, None).unwrap(), &url)
            .await
            .unwrap_err();
        // The platform verifier words the rejection per OS (webpki reports
        // `CaUsedAsEndEntity`, macOS reports an untrusted certificate).
        assert!(
            format!("{error:#}").contains("invalid peer certificate"),
            "unexpected error: {error:#}"
        );
        probe_api(&http_client(Some(&pin), None).unwrap(), &url)
            .await
            .unwrap();
    }

    #[tokio::test]
    async fn the_cli_reaches_a_viewer_serving_a_self_signed_leaf_certificate_by_its_pin() {
        let (url, pin, _, _) = serve_https("127.0.0.1", false).await;
        probe_api(&http_client(Some(&pin), None).unwrap(), &url)
            .await
            .unwrap();
    }

    #[tokio::test]
    async fn the_cli_refuses_a_certificate_other_than_the_pinned_one() {
        let (url, _pin, _, _) = serve_https("127.0.0.1", true).await;
        let other = "0".repeat(64);
        assert!(
            probe_api(&http_client(Some(&other), None).unwrap(), &url)
                .await
                .is_err()
        );
    }

    // Hard-won: #1440: CLI API requests used public DNS for an advertised Tailscale hostname instead of the local daemon listener.
    #[tokio::test]
    async fn pinned_api_requests_route_an_unresolvable_authority_to_the_local_socket() {
        let authority = "viewer-does-not-resolve.invalid";
        let (url, pin, address, seen) = serve_https(authority, false).await;
        let (routed_url, resolver) = route_viewer_to_local_socket(&url, address).unwrap();
        let routed_authority = url::Url::parse(&routed_url).unwrap();
        assert_eq!(routed_authority.host_str(), Some(authority));
        assert_eq!(routed_authority.port(), Some(address.port()));
        let proxy_listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let proxy_url = format!("http://{}", proxy_listener.local_addr().unwrap());
        let proxy_was_used = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let observed_proxy = proxy_was_used.clone();
        let proxy_task = mj_core::runtime::spawn(async move {
            if tokio::time::timeout(Duration::from_millis(300), proxy_listener.accept())
                .await
                .is_ok()
            {
                observed_proxy.store(true, std::sync::atomic::Ordering::SeqCst);
            }
        });
        let proxy = reqwest::Proxy::all(&proxy_url).unwrap();
        let http = build_http_client(Some(&pin), resolver.clone(), Some(proxy)).unwrap();
        probe_api(&http, &routed_url).await.unwrap();
        let client = ApiClient::with_http(routed_url.clone(), "secret-token".into(), http);
        let response = client.sessions_in_workspace(None, true).await.unwrap();
        assert_eq!(response.sessions[0].id, "session-1");
        proxy_task.await.unwrap();
        assert!(!proxy_was_used.load(std::sync::atomic::Ordering::SeqCst));
        assert_eq!(
            *seen.lock().unwrap(),
            [
                format!("host={authority}:{};authorization=", address.port()),
                format!(
                    "host={authority}:{};authorization=Bearer secret-token",
                    address.port()
                ),
            ]
        );

        let wrong_pin = "0".repeat(64);
        let wrong_http = http_client(Some(&wrong_pin), resolver).unwrap();
        assert!(probe_api(&wrong_http, &routed_url).await.is_err());
    }

    #[tokio::test]
    async fn pinned_api_request_reaches_an_ipv6_listener_advertised_as_wildcard() {
        if std::net::TcpListener::bind("[::1]:0").is_err() {
            return;
        }
        let (url, pin, address, _) = serve_https("[::]", false).await;
        let (routed_url, resolver) = route_viewer_to_local_socket(&url, address).unwrap();
        assert!(routed_url.starts_with("https://[::1]:"));
        assert_eq!(resolver, None);
        probe_api(&http_client(Some(&pin), resolver).unwrap(), &routed_url)
            .await
            .unwrap();
        let (specific_url, resolver) =
            route_viewer_to_local_socket(&format!("https://[::1]:{}", address.port()), address)
                .unwrap();
        assert_eq!(resolver, None);
        probe_api(&http_client(Some(&pin), resolver).unwrap(), &specific_url)
            .await
            .unwrap();
        assert!(
            route_viewer_to_local_socket(&format!("https://[::2]:{}", address.port()), address)
                .is_err()
        );
    }

    #[tokio::test]
    async fn api_probe_does_not_follow_redirects() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        let visited = Arc::new(AtomicUsize::new(0));
        let app = Router::new()
            .route(
                "/api/v1/sessions",
                get(|| async {
                    (
                        StatusCode::FOUND,
                        [(axum::http::header::LOCATION, "/visited")],
                    )
                }),
            )
            .route(
                "/visited",
                get(|State(visited): State<Arc<AtomicUsize>>| async move {
                    visited.fetch_add(1, Ordering::SeqCst);
                    StatusCode::OK
                }),
            )
            .with_state(visited.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        mj_core::runtime::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });

        assert!(
            probe_api(&http_client(None, None).unwrap(), &url)
                .await
                .is_err()
        );
        assert_eq!(visited.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn recovery_controls_preserve_command_ids_in_http_requests() {
        use axum::{Json, Router, routing::post};
        use serde_json::{Value, json};
        use std::sync::{Arc, Mutex};
        let requests = Arc::new(Mutex::new(Vec::<Value>::new()));
        let seen = requests.clone();
        let handler = move |Json(body): Json<Value>| {
            let seen = seen.clone();
            async move {
                seen.lock().unwrap().push(body);
                (
                    [(API_VERSION_HEADER, API_VERSION)],
                    Json(json!({"turn_id": 17})),
                )
            }
        };
        let app = Router::new()
            .route("/api/v1/sessions/s1/prompt", post(handler.clone()))
            .route("/api/v1/sessions/s1/queued-prompts/clear", post(handler));
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let client = ApiClient::new(
            format!("http://{}", listener.local_addr().unwrap()),
            "test".into(),
        )
        .unwrap();
        let server = mj_core::runtime::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        let clear = client
            .prompt_with_id("s1", "/clear".into(), Some("attempt-1-clear".into()))
            .await
            .unwrap();
        let queue = client
            .clear_queue("s1", Some("attempt-1-queue".into()))
            .await
            .unwrap();
        assert_eq!(clear.turn_id, 17);
        assert_eq!(queue.turn_id, 17);
        assert_eq!(
            *requests.lock().unwrap(),
            vec![
                json!({"text":"/clear", "command_id":"attempt-1-clear"}),
                json!({"command_id":"attempt-1-queue"})
            ]
        );
        server.abort();
    }
}
