use super::*;
use axum::extract::FromRequest;

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct LoginRequest {
    pub(super) code: String,
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct LoginQuery {
    pub(super) token: String,
}

pub(super) async fn create_session_from_query(
    State(state): State<ServerState>,
    Query(query): Query<LoginQuery>,
) -> Result<Response<Body>, ApiError> {
    if !constant_time_eq(state.login_token.as_bytes(), query.token.trim().as_bytes()) {
        return Err(ApiError::unauthorized());
    }
    let mut response = issue_session_cookie(&state, StatusCode::SEE_OTHER)?;
    response
        .headers_mut()
        .insert(LOCATION, HeaderValue::from_static("/"));
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(response)
}

pub(super) async fn create_session(
    State(state): State<ServerState>,
    Json(request): Json<LoginRequest>,
) -> Result<Response<Body>, ApiError> {
    if code_locked(&state) {
        return Err(ApiError::new(
            StatusCode::TOO_MANY_REQUESTS,
            "too many incorrect codes; wait and try again",
        ));
    }
    if !constant_time_eq(state.viewer_code.as_bytes(), request.code.trim().as_bytes()) {
        record_code_failure(&state);
        return Err(ApiError::unauthorized());
    }
    reset_code_failures(&state);
    issue_session_cookie(&state, StatusCode::NO_CONTENT)
}

pub(super) fn issue_session_cookie(
    state: &ServerState,
    status: StatusCode,
) -> Result<Response<Body>, ApiError> {
    let viewer = generate_viewer_id()
        .map_err(|_| ApiError::new(StatusCode::INTERNAL_SERVER_ERROR, "cookie creation failed"))?;
    let policy = if state.session_ttl.is_zero() {
        "session"
    } else {
        "phone"
    };
    let cookie = viewer_session_cookie(state, &format!("{policy}:{viewer}"), now_unix())?;
    let mut response = status.into_response();
    response.headers_mut().insert(SET_COOKIE, cookie);
    Ok(response)
}

/// Whether this browser holds a valid viewer cookie. The page asks before it
/// loads anything protected, so a signed-out load shows the login form
/// without a failed request in the console. It answers 200 either way and
/// neither issues nor renews a cookie.
pub(super) async fn session_status(
    State(state): State<ServerState>,
    headers: HeaderMap,
) -> Response<Body> {
    let signed_in = authenticated_viewer(&state, &headers).is_ok();
    let mut response = Json(serde_json::json!({ "signed_in": signed_in })).into_response();
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    response
}

pub(super) async fn clear_session(
    State(state): State<ServerState>,
    headers: HeaderMap,
) -> Response<Body> {
    if let Err(error) = revoke_viewer(&state, &headers).await {
        // Keep the cookie so retrying logout can persist the same revocation.
        return error.into_response();
    }
    let mut response = StatusCode::NO_CONTENT.into_response();
    response
        .headers_mut()
        .insert(SET_COOKIE, clear_cookie_header(state.secure_cookie));
    response
}

pub(super) async fn snapshot(State(state): State<ServerState>) -> Result<Response<Body>, ApiError> {
    let projection = mj_core::runtime::spawn_blocking(move || {
        let views = (state.browser.views)(None)?;
        viewer_wire::snapshot(
            &views.current,
            &views.cursor,
            mj_core::clock::epoch_millis(),
        )
    })
    .await
    .map_err(anyhow::Error::from)
    .and_then(|result| result)
    .map_err(|error| {
        tracing::error!(error = %format!("{error:#}"), "could not project browser snapshot");
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "could not create viewer snapshot",
        )
    })?;
    let mut response = Json(projection).into_response();
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(response)
}

pub(super) async fn session_row(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
) -> Result<Response<Body>, ApiError> {
    validate_public_id(&session_id)?;
    // The SSE stream may already have sent a newer view than the API
    // waiter's watch has observed. Serve detail from the same history as SSE.
    let read = state.browser.views;
    let snapshot = mj_core::runtime::spawn_blocking(move || read(None))
        .await
        .map_err(anyhow::Error::from)
        .and_then(|result| result)
        .map_err(|error| {
            tracing::error!(%error, "could not read browser view");
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "could not read viewer session",
            )
        })?
        .current;
    let Some(session) = snapshot.sessions.0.get(&session_id) else {
        return Err(ApiError::not_found("session not found"));
    };
    let row = viewer_wire::detail_row(session).map_err(|error| {
        tracing::error!(error = %format!("{error:#}"), session_id, "could not project browser detail row");
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "could not read viewer session",
        )
    })?;
    let mut response = Json(serde_json::json!({
        "revision": snapshot.revision,
        "row": row,
    }))
    .into_response();
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(response)
}

/// The identity a card captured: the session it opens, the pending request ids
/// (comma separated) and the question message id. The answer is for exactly
/// this identity or a conflict, so text is never shown under another's card.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct NotificationMessageQuery {
    message_id: Option<String>,
    through: Option<u64>,
    holder: Option<String>,
    request_id: Option<String>,
    raised_at_ms: Option<i64>,
}

/// Read only the item explicitly selected from the current published card.
pub(super) async fn notification_message(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    Query(expected): Query<NotificationMessageQuery>,
) -> Result<Response<Body>, ApiError> {
    use mj_core::attention::EntryMessage;
    validate_public_id(&session_id)?;
    enum Selector {
        Message(String),
        Completion(u64),
        Form {
            holder: String,
            request_id: String,
            raised_at_ms: i64,
        },
    }
    let selector = match (
        expected.message_id,
        expected.through,
        expected.holder,
        expected.request_id,
        expected.raised_at_ms,
    ) {
        (Some(id), None, None, None, None) => Selector::Message(id),
        (None, Some(through), None, None, None) => Selector::Completion(through),
        (None, None, Some(holder), Some(request_id), Some(raised_at_ms)) => Selector::Form {
            holder,
            request_id,
            raised_at_ms,
        },
        _ => {
            return Err(ApiError::bad_request(
                "select a notification entry with message_id or through, or a live form with holder, request_id and raised_at_ms",
            ));
        }
    };
    match selector {
        Selector::Form {
            holder,
            request_id,
            raised_at_ms,
        } => {
            let snapshot = state.snapshot_rx.borrow();
            let session = require_session_record(&snapshot, &session_id)?;
            let card = session
                .notification_card
                .as_ref()
                .ok_or_else(|| ApiError::not_found("notification card not found"))?;
            let form = card
                .form
                .as_ref()
                .filter(|form| {
                    card.item_destination(&session_id, card.entries.len()) == holder
                        && form.request_id == request_id
                        && form.raised_at_ms == raised_at_ms
                })
                .ok_or_else(|| ApiError::not_found("notification form not found"))?;
            Ok(
                Json(serde_json::json!({"session_id": holder, "text": form.message}))
                    .into_response(),
            )
        }
        selector => {
            let entry = {
                let snapshot = state.snapshot_rx.borrow();
                let session = require_session_record(&snapshot, &session_id)?;
                session
                    .notification_card
                    .as_ref()
                    .and_then(|card| {
                        card.entries
                            .iter()
                            .find(|entry| match (&selector, &entry.message) {
                                (Selector::Message(expected), EntryMessage::Found(id)) => {
                                    expected == id
                                }
                                (
                                    Selector::Completion(expected),
                                    EntryMessage::Locating | EntryMessage::None,
                                ) => *expected == entry.completed_ordinal,
                                _ => false,
                            })
                    })
                    .cloned()
                    .ok_or_else(|| ApiError::not_found("notification entry not found"))?
            };
            read_notification_message(session_id, move |id| match entry.message {
                EntryMessage::Found(target) => read_notification_item(id, &target),
                EntryMessage::None => read_notification_completion(id, entry.completed_ordinal),
                EntryMessage::Locating => Ok(None),
            })
            .await
        }
    }
}

fn read_notification_completion(session_id: &str, through: u64) -> anyhow::Result<Option<String>> {
    let item = mj_store::database::load_materialized_agent_item_through(session_id, through)?;
    Ok(item.and_then(|item| {
        mj_core::transcript::materialized_agent_message_text(
            std::iter::once(&item),
            &item.stable_id,
        )
    }))
}

fn read_notification_item(session_id: &str, target: &str) -> anyhow::Result<Option<String>> {
    let item = mj_store::database::load_materialized_transcript_item(session_id, target)?;
    Ok(item.and_then(|item| {
        mj_core::transcript::materialized_agent_message_text(std::iter::once(&item), target)
    }))
}

async fn read_notification_message(
    session_id: String,
    read: impl FnOnce(&str) -> anyhow::Result<Option<String>> + Send + 'static,
) -> Result<Response<Body>, ApiError> {
    let reader = session_id.clone();
    let text = mj_core::runtime::spawn_blocking(move || read(&reader))
    .await
    .map_err(|error| {
        tracing::error!(%error, session_id, "notification message read did not finish");
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "could not read the notification message",
        )
    })?
    .map_err(|error| {
        tracing::error!(error = %format!("{error:#}"), session_id, "could not read the notification message");
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "could not read the notification message",
        )
    })?;
    let mut response =
        Json(serde_json::json!({ "session_id": session_id, "text": text })).into_response();
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(response)
}

#[derive(Deserialize)]
pub(super) struct UploadAttachmentQuery {
    #[serde(default)]
    mode: Option<String>,
}

#[derive(Serialize)]
#[serde(untagged)]
pub(super) enum UploadedAttachment {
    Image(ViewerPromptImage),
    File { file: FileAttachmentRef },
}

/// Stage a raw attachment and return the reference the prompt needs.
pub(super) async fn upload_attachment(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    Query(query): Query<UploadAttachmentQuery>,
    mut request: Request,
) -> Result<Response<Body>, ApiError> {
    let image_mode = match query.mode.as_deref() {
        None | Some("image") => true,
        Some("file") => false,
        _ => return Err(ApiError::bad_request("unsupported attachment upload mode")),
    };
    validate_public_id(&session_id)?;
    // The terminal stages attachments even while a worker is starting, before
    // the viewer projection can advertise the harness's image capability.
    if !api::loopback_authenticated(&state, request.headers()) {
        let snapshot = state.snapshot_rx.borrow();
        let session = require_session_record(&snapshot, &session_id)?;
        if image_mode && !session.prompt_images_supported {
            return Err(ApiError::bad_request(
                "this session does not support image prompts",
            ));
        }
    }
    if !image_mode {
        DefaultBodyLimit::max(MAX_FILE_BYTES).apply(&mut request);
    }
    let file_headers = (!image_mode).then(|| request.headers().clone());
    let body = match Bytes::from_request(request, &state).await {
        Ok(body) => body,
        Err(error) if !image_mode && error.status() == StatusCode::PAYLOAD_TOO_LARGE => {
            return Err(ApiError::new(
                StatusCode::PAYLOAD_TOO_LARGE,
                "file is too large; files must be 5 MiB or smaller",
            ));
        }
        Err(error) => return Ok(error.into_response()),
    };
    let result = if let Some(headers) = file_headers {
        let file = upload_file_attachment(session_id, headers, body).await?;
        UploadedAttachment::File { file }
    } else {
        UploadedAttachment::Image(upload_image_attachment(session_id, body).await?)
    };
    Ok(Json(result).into_response())
}

async fn upload_file_attachment(
    session_id: String,
    headers: HeaderMap,
    body: Bytes,
) -> Result<FileAttachmentRef, ApiError> {
    let filename = headers
        .get("x-mjolnir-filename")
        .map(|value| percent_encoding::percent_decode(value.as_bytes()).decode_utf8())
        .transpose()
        .map_err(|_| ApiError::bad_request("the attachment filename must be valid UTF-8"))?
        .filter(|name| !name.trim().is_empty())
        .map_or_else(|| "attachment".to_owned(), |name| name.into_owned());
    let mime_type = headers
        .get(CONTENT_TYPE)
        .and_then(|value| value.to_str().ok())
        .and_then(|value| value.split(';').next())
        .map(str::trim)
        .filter(|value| value.len() <= 128)
        .and_then(|value| value.parse::<mime::Mime>().ok())
        .filter(|value| value.type_() != mime::STAR && value.subtype() != mime::STAR)
        .unwrap_or(mime::APPLICATION_OCTET_STREAM)
        .to_string();
    let store_error = |_| {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "could not store the file attachment",
        )
    };
    mj_core::runtime::spawn_blocking(move || {
        let reference = FileAttachmentRef::new(&body, &filename, mime_type)
            .map_err(|error| ApiError::bad_request(error.to_string()))?;
        let store = AttachmentStore::controller(&session_id).map_err(store_error)?;
        store.install_file(&reference, &body).map_err(store_error)?;
        Ok(reference)
    })
    .await
    .map_err(|_| {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "the server could not process the file upload",
        )
    })?
}

async fn upload_image_attachment(
    session_id: String,
    body: Bytes,
) -> Result<ViewerPromptImage, ApiError> {
    if body.is_empty() {
        return Err(ApiError::bad_request("image upload must not be empty"));
    }

    mj_core::runtime::spawn_blocking(move || {
        let optimized = optimize_image(&body).map_err(|_| {
            ApiError::bad_request("unsupported image format or image could not be decoded")
        })?;
        if optimized.bytes.is_empty() || optimized.bytes.len() > MAX_IMAGE_BYTES {
            return Err(ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "the image optimizer returned an invalid image size",
            ));
        }
        let reference = AttachmentRef::new(
            &optimized.bytes,
            optimized.mime_type.clone(),
            optimized.width,
            optimized.height,
        )
        .map_err(|_| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "could not create image attachment",
            )
        })?;
        let store = AttachmentStore::controller(&session_id).map_err(|_| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "could not open the image attachment store",
            )
        })?;
        store.install(&reference, &optimized.bytes).map_err(|_| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "could not store the image attachment",
            )
        })?;
        Ok(ViewerPromptImage {
            data_base64: String::new(),
            mime_type: reference.mime_type.clone(),
            width: reference.width,
            height: reference.height,
            attachment: Some(reference),
        })
    })
    .await
    .map_err(|_| {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "the server could not process the image upload",
        )
    })?
}

/// Hand one validated action to the controller and answer as soon as the
/// controller accepts it. Waiting for completion would hold the request open
/// for the whole of a provision, resume or close, which mobile networks end
/// long before the work does — reporting failure for an action that is in fact
/// still running.
pub(super) async fn action(
    State(state): State<ServerState>,
    Json(body): Json<serde_json::Value>,
) -> Result<impl IntoResponse, ApiError> {
    if body.get("action").and_then(serde_json::Value::as_str) == Some("set-container-settings")
        && (body.get("cpus").is_some() || body.get("memory").is_some())
    {
        return Err(ApiError::bad_request(
            "Container settings now take resource_allocation (whole CPUs and memory bytes); reload the page or update the script.",
        ));
    }
    let mut action: ControllerAction =
        serde_json::from_value(body).map_err(|error| ApiError::bad_request(error.to_string()))?;
    let mut auto_primary_selection = None;
    if let ControllerAction::New {
        remember_launch_choices,
        profile_id,
        ..
    } = &mut action
    {
        *remember_launch_choices = true;
        if profile_id.is_empty() {
            let backend = state
                .subagent
                .as_ref()
                .ok_or_else(ApiError::controller_unavailable)?;
            let subagents = backend.subagent_config().await.map_err(|error| {
                ApiError::new(StatusCode::SERVICE_UNAVAILABLE, format!("{error:#}"))
            })?;
            if !subagents.primary_configured() {
                return Err(ApiError::bad_request(
                    "primary auto-selection is not configured; set [subagents] primary in config.toml or choose an explicit profile",
                ));
            }
            let selection = crate::server::api::resolve_primary_session_selection(
                backend,
                None,
                subagents.primary_choices(),
            )
            .await
            .map_err(|failure| ApiError::new(failure.status, failure.message))?;
            *profile_id = selection.profile_id.clone();
            auto_primary_selection = Some(selection);
        }
    }
    validate_action_live(&state, &action).await?;
    if let ControllerAction::SetContainerSettings {
        session_id,
        resource_allocation,
        mounts,
    } = action
    {
        return match viewer_backend(&state)?
            .set_container_settings(session_id, resource_allocation, mounts)
            .await?
        {
            Ok(Some(preview)) => Ok(Json(preview).into_response()),
            Ok(None) => Ok(StatusCode::ACCEPTED.into_response()),
            Err(outcome) => Err(outcome
                .rejection()
                .unwrap_or_else(ApiError::controller_unavailable)),
        };
    }
    identify_raw_project(&mut action);
    let action = decode_prompt_attachments_off_task(action).await?;
    let (reply, outcome) = tokio::sync::oneshot::channel();
    state
        .action_tx
        .send(ControllerRequest { action, reply })
        .await
        .map_err(|_| ApiError::controller_unavailable())?;
    let outcome = outcome
        .await
        .map_err(|_| ApiError::controller_unavailable())?;
    if let Some(rejection) = outcome.rejection() {
        return Err(rejection);
    }
    if let Some(selection) = auto_primary_selection
        && let ActionOutcome::Accepted {
            session_id: Some(session_id),
            ..
        } = outcome
        && let Some(backend) = state.subagent.as_ref()
    {
        selection.reservation.commit(Some(session_id.clone()));
        if let Err(error) = backend
            .start_followup(
                session_id.clone(),
                crate::server::api::StartFollowup {
                    model: Some(selection.model.clone()),
                    effort: selection.effort.clone(),
                    ..Default::default()
                },
            )
            .await
        {
            tracing::warn!(session_id = %session_id, model = %selection.model, effort = ?selection.effort, %error, "failed to queue selected primary model/effort after creating session");
            backend.push_notice(
                &session_id,
                format!("Session created on profile {}, but applying primary model {} failed ({error:#}). Select the model manually in the session.", selection.profile_id, selection.model),
            );
        }
    }
    Ok(StatusCode::ACCEPTED.into_response())
}

/// Called after request validation. Bare projects need a durable context id,
/// not a saved bundle; the daemon resolves their paths on the selected host.
pub(super) fn identify_raw_project(action: &mut ControllerAction) {
    if let ControllerAction::New {
        bundle_id,
        project_directory: Some(directory),
        ..
    } = action
        && bundle_id.is_empty()
    {
        *bundle_id = mj_core::config::raw_project_context_id(&directory.to_string_lossy());
    }
}

pub(super) const MAX_BUNDLE_SOURCE_CHARS: usize = 1024;
const MAX_BUNDLE_SOURCES: usize = 32;

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct CreateBundleRequest {
    pub(super) source: Option<String>,
    pub(super) sources: Option<Vec<String>>,
    #[serde(default)]
    pub(super) include_project: bool,
}

/// Create a quick bundle through the controller's dedicated persistence path.
/// The control loop publishes the resulting config before resolving `reply`,
/// so a successful response can immediately use the returned bundle id in the
/// next new-session request.
pub(super) async fn create_bundle(
    State(state): State<ServerState>,
    headers: axum::http::HeaderMap,
    Json(request): Json<CreateBundleRequest>,
) -> Result<Json<CreateBundleResponse>, ApiError> {
    let direct = super::api::loopback_authenticated(&state, &headers);
    let (source, exact_sources) = match (request.source, request.sources) {
        (Some(source), None) => {
            validate_bundle_source(&source)?;
            (source, None)
        }
        (None, Some(sources)) => {
            if !direct {
                if sources.is_empty() || sources.len() > MAX_BUNDLE_SOURCES {
                    return Err(ApiError::bad_request(
                        "provide between 1 and 32 repository sources",
                    ));
                }
                for source in &sources {
                    validate_bundle_source(source)?;
                }
            }
            (String::new(), Some(sources))
        }
        _ => {
            return Err(ApiError::bad_request(
                "provide either source or sources, but not both",
            ));
        }
    };
    create_bundle_response(
        &state,
        source,
        exact_sources,
        false,
        request.include_project,
    )
    .await
    .map(Json)
}

fn validate_bundle_source(source: &str) -> Result<(), ApiError> {
    if source.trim().is_empty() {
        return Err(ApiError::bad_request("repository source cannot be empty"));
    }
    if source.chars().count() > MAX_BUNDLE_SOURCE_CHARS {
        return Err(ApiError::bad_request(
            "repository source must contain 1024 characters or fewer",
        ));
    }
    Ok(())
}

pub(super) async fn request_bundle(
    state: &ServerState,
    source: String,
    exact_sources: Option<Vec<String>>,
    discovered: bool,
) -> Result<String, ApiError> {
    create_bundle_response(state, source, exact_sources, discovered, false)
        .await
        .map(|created| created.bundle_id)
}

fn mutation_admission(
    state: &ServerState,
    label: &'static str,
) -> Result<mj_core::upgrade::Work, ApiError> {
    state
        .upgrade_gate
        .enter_unless_draining(label)
        .map_err(|_| {
            ApiError::new(
                StatusCode::SERVICE_UNAVAILABLE,
                "the Mjolnir daemon is being replaced by an upgrade; ask again",
            )
            .with_code(Some(super::api::DAEMON_HANDOFF_CODE))
        })
}

async fn create_bundle_response(
    state: &ServerState,
    source: String,
    exact_sources: Option<Vec<String>>,
    discovered: bool,
    include_project: bool,
) -> Result<CreateBundleResponse, ApiError> {
    let admission = mutation_admission(state, "bundle creation")?;
    viewer_backend(state)?.create_bundle(source, exact_sources, discovered, include_project, admission).await?
        .map_err(|failure| match failure {
            BundleFailure::InvalidSource => ApiError::bad_request(
                "use a Git URL, GitHub owner/repository, or an existing Git checkout on the controller host",
            ),
            BundleFailure::Refused(refusal) => ApiError::bad_request(refusal.message().to_owned()),
            BundleFailure::Controller => ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "the controller could not create the bundle",
            ),
        })
}

#[derive(Debug, Deserialize)]
pub(super) struct ConversationQuery {
    pub(super) after_seq: Option<u64>,
    pub(super) presentation_key: Option<String>,
}

pub(super) async fn conversation(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    Query(query): Query<ConversationQuery>,
) -> Result<Json<BrowserTranscript>, ApiError> {
    validate_public_id(&session_id)?;
    let transitioning = {
        let snapshot = state.snapshot_rx.borrow();
        require_session_record(&snapshot, &session_id)?.transitioning
    };
    if transitioning {
        return Err(ApiError::new(
            StatusCode::CONFLICT,
            "conversation unavailable while the session is transitioning",
        ));
    }
    let conversations = state.conversation_rx.borrow();
    let transcript = conversations
        .get(&session_id)
        .ok_or_else(|| ApiError::not_found("conversation unavailable"))?;
    // Presentation grouping can remove or reorder rows without moving the
    // relay cursor. A client carrying a key from the previous Rich topology
    // must replace its append-only DOM when that topology changed.
    let presentation_mismatch = query
        .presentation_key
        .as_deref()
        .is_some_and(|key| key != transcript.presentation_key);
    let reset = match query.after_seq {
        Some(after) => presentation_mismatch || after < transcript.window_start_seq,
        None => presentation_mismatch || transcript.reset,
    };
    let response = BrowserTranscript {
        latest_seq: transcript.latest_seq,
        presentation_key: transcript.presentation_key.clone(),
        window_start_seq: transcript.window_start_seq,
        reset,
        entries: transcript
            .entries
            .iter()
            .filter(|entry| {
                reset
                    || query
                        .after_seq
                        .is_none_or(|after| entry.updated_seq > after)
            })
            .cloned()
            .collect(),
    };
    Ok(Json(response))
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct ReadRequest {
    pub(super) through: u64,
}

pub(super) async fn mark_conversation_read(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    headers: HeaderMap,
    Json(request): Json<ReadRequest>,
) -> Result<StatusCode, ApiError> {
    validate_public_id(&session_id)?;
    let transitioning = {
        let snapshot = state.snapshot_rx.borrow();
        require_session_record(&snapshot, &session_id)?.transitioning
    };
    if transitioning {
        return Err(ApiError::new(
            StatusCode::CONFLICT,
            "conversation unavailable while the session is transitioning",
        ));
    }
    let client_id = viewer_client_id(&state, &headers).ok_or_else(ApiError::unauthorized)?;
    viewer_backend(&state)?
        .mark_conversation_read(client_id, session_id, request.through)
        .await?
        .map_err(|_| ApiError::new(StatusCode::CONFLICT, "read receipt failed"))?;
    Ok(StatusCode::NO_CONTENT)
}

type PreflightNewRequest = mj_client::daemon::NewSessionPreflightRequest;

/// Answer whether a new session would launch cleanly, and what to warn about.
///
/// The same validation the action itself runs happens here, so a phone learns
/// about an impossible combination while it can still change it rather than
/// after it has committed.
pub(super) async fn preflight_new(
    State(state): State<ServerState>,
    headers: axum::http::HeaderMap,
    Json(request): Json<PreflightNewRequest>,
) -> Result<Json<PreflightNew>, ApiError> {
    let project_validation = request.project_directory.is_some();
    let direct = super::api::loopback_authenticated(&state, &headers);
    if !direct {
        super::validate_new_preflight(&request, &state.snapshot_rx.borrow())
            .map_err(ApiError::bad_request)?;
    }
    let admission = if request.remote_repairs.is_empty() {
        None
    } else {
        Some(mutation_admission(
            &state,
            "new-session preflight remote repairs",
        )?)
    };
    viewer_backend(&state)?.preflight_new(request, direct, admission, state.shutdown.clone()).await?
        .map(Json)
        .map_err(|failure| match failure {
            PreflightFailure::Terminal(message) => ApiError::bad_request(message),
            PreflightFailure::InvalidMount => ApiError::bad_request(
                "attached directory validation failed; check that each host directory exists and is accessible on the selected target's host",
            ),
            PreflightFailure::Validation if project_validation => ApiError::bad_request(
                "project validation failed; check that the directory exists and is accessible, and that Git can inspect it if it is a Git project",
            ),
            PreflightFailure::InvalidRepository(_) => ApiError::bad_request(
                "could not resolve the network repository; check its remote URL, authentication, connectivity, and default branch. Repositories without network remotes require a raw local session",
            ),
            PreflightFailure::Validation => ApiError::bad_request(
                "isolated session repositories need a network Git remote; use a raw local target for a local-only checkout",
            ),
            PreflightFailure::Controller(_) => ApiError::new(
                StatusCode::SERVICE_UNAVAILABLE,
                "the controller could not check this project",
            ),
        })
}

/// The longest path prefix worth completing. A longer one is not a path a
/// person is typing, and it has no business reaching a shell.
const MAX_COMPLETION_PREFIX_BYTES: usize = 4096;

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct CompletePathRequest {
    /// The target whose machine owns the path, or absent for the controller's
    /// own filesystem.
    #[serde(default)]
    pub(super) target_id: Option<String>,
    #[serde(default)]
    machine: Option<Box<mj_core::config::Machine>>,
    pub(super) prefix: String,
    #[serde(default)]
    pub(super) kind: CompletionKind,
}

/// List what a half-typed path could be, on the machine that owns it.
///
/// The browser asks this while a person types, so the answer says only what
/// the candidates are: a controller failure is a single fixed sentence, and
/// the reason it failed stays in the log.
pub(super) async fn complete_path(
    State(state): State<ServerState>,
    headers: axum::http::HeaderMap,
    Json(request): Json<CompletePathRequest>,
) -> Result<Json<PathCompletion>, ApiError> {
    if request.prefix.len() > MAX_COMPLETION_PREFIX_BYTES {
        return Err(ApiError::bad_request("path prefix is too long"));
    }
    let direct = super::api::loopback_authenticated(&state, &headers);
    let host = match (request.target_id, request.machine) {
        (_, Some(_)) if !direct => {
            return Err(ApiError::new(
                StatusCode::FORBIDDEN,
                "terminal authentication is required",
            ));
        }
        (Some(_), Some(_)) => {
            return Err(ApiError::bad_request("provide a target or a machine"));
        }
        (None, Some(machine)) => CompletionHost::Machine(machine),
        (Some(target_id), None) => {
            if !direct {
                require_target(&state.snapshot_rx.borrow(), &target_id)?;
            }
            CompletionHost::Target(target_id)
        }
        (None, None) => CompletionHost::Local,
    };
    preflight_until_shutdown(
        &state,
        viewer_backend(&state)?.complete_path(host, request.prefix, request.kind),
    )
    .await?
    .map(Json)
    .map_err(|error| {
        tracing::debug!(error = %error, "path completion failed");
        ApiError::new(
            StatusCode::SERVICE_UNAVAILABLE,
            "the controller could not list that directory",
        )
    })
}

pub(super) async fn discover_projects(
    State(state): State<ServerState>,
    Json(request): Json<mj_import::project_picker::ProjectDiscoveryRequest>,
) -> Result<Json<mj_import::project_picker::ProjectDiscovery>, ApiError> {
    mj_import::project_picker::validate_request(&request)
        .map_err(|error| ApiError::bad_request(mj_import::project_picker::error_message(&error)))?;
    preflight_until_shutdown(&state, viewer_backend(&state)?.discover_projects(request))
        .await?
        .map(Json)
        .map_err(|message| ApiError::new(StatusCode::SERVICE_UNAVAILABLE, message))
}

async fn preflight_until_shutdown<T, E>(
    state: &ServerState,
    operation: impl std::future::Future<Output = Result<Result<T, E>, api::ApiFailure>>,
) -> Result<Result<T, E>, ApiError> {
    tokio::select! {
        biased;
        _ = state.shutdown.cancelled() => Err(ApiError::controller_unavailable()),
        result = operation => result.map_err(ApiError::from),
    }
}

#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct PreflightResumeRequest {
    pub(super) session_id: String,
    pub(super) target_id: String,
}

/// Answer what resuming this session on this target would do to its
/// repository content, before the person commits to it.
///
/// A resume that changes nothing answers `Ready` without touching the disk,
/// so the browser can ask about every destination it offers.
pub(super) async fn preflight_resume(
    State(state): State<ServerState>,
    Json(request): Json<PreflightResumeRequest>,
) -> Result<Json<PreflightResume>, ApiError> {
    super::routes::record_request_session(&request.session_id);
    if !state
        .snapshot_rx
        .borrow()
        .sessions
        .iter()
        .any(|session| session.id == request.session_id)
    {
        return Err(ApiError::not_found("unknown session"));
    }
    preflight_until_shutdown(
        &state,
        viewer_backend(&state)?.preflight_resume(request.session_id, request.target_id),
    )
    .await?
    .map(Json)
    .map_err(|failure| match failure {
        PreflightFailure::InvalidMount
        | PreflightFailure::Validation
        | PreflightFailure::InvalidRepository(_)
        | PreflightFailure::Terminal(_) => {
            ApiError::bad_request("this session cannot resume on that target")
        }
        PreflightFailure::Controller(_) => ApiError::new(
            StatusCode::SERVICE_UNAVAILABLE,
            "the controller could not check this checkout",
        ),
    })
}

/// Prepare a move without changing the source session. The returned
/// preparation is an expiring, fingerprinted capability: the confirmation
/// action must send it back verbatim, and the daemon rechecks it immediately
/// before interrupting work.
pub(super) async fn prepare_move(
    State(state): State<ServerState>,
    Query(query): Query<std::collections::HashMap<String, String>>,
    headers: axum::http::HeaderMap,
    Json(selection): Json<MoveSelection>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let direct = super::api::loopback_authenticated(&state, &headers);
    if !direct {
        validate_move_selection(&selection, &state.snapshot_rx.borrow())?;
    }
    let preparation = viewer_backend(&state)?
        .prepare_move(selection, direct)
        .await?
        .map_err(|refusal| match refusal {
            Some(refusal) => ApiError::new(StatusCode::CONFLICT, refusal.message().to_owned())
                .with_code(refusal.code()),
            None => ApiError::new(
                StatusCode::CONFLICT,
                "move preparation was rejected; refresh and try again",
            ),
        })?;
    let hint = preparation.recovery_hint();
    let mut response = serde_json::to_value(preparation)
        .map_err(|error| ApiError::from(super::api::ApiFailure::internal(error.to_string())))?;
    if query
        .get("include_recovery_hint")
        .is_some_and(|value| value == "true")
        && hint.is_some()
    {
        response["recovery_hint"] = serde_json::to_value(hint)
            .map_err(|error| ApiError::from(super::api::ApiFailure::internal(error.to_string())))?;
    }
    Ok(Json(response))
}

pub(super) fn viewer_backend(state: &ServerState) -> Result<&dyn SubagentBackend, ApiError> {
    state
        .subagent
        .as_deref()
        .ok_or_else(ApiError::controller_unavailable)
}

fn stored_viewer_state<T>(answer: Result<T, String>) -> Result<T, ApiError> {
    answer.map_err(|_| {
        ApiError::new(
            StatusCode::SERVICE_UNAVAILABLE,
            "the controller could not reach stored viewer state",
        )
    })
}

/// This viewer's draft and read frontier for one session.
pub(super) async fn client_state(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    headers: HeaderMap,
) -> Result<Json<ViewerClientState>, ApiError> {
    validate_public_id(&session_id)?;
    require_session_record(&state.snapshot_rx.borrow(), &session_id)?;
    let Some(client_id) = viewer_client_id(&state, &headers) else {
        return Ok(Json(ViewerClientState::default()));
    };
    stored_viewer_state(
        viewer_backend(&state)?
            .client_state(client_id, session_id)
            .await?,
    )
    .map(Json)
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct DraftRequest {
    pub(super) draft: String,
}

pub(super) async fn save_draft(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    headers: HeaderMap,
    Json(request): Json<DraftRequest>,
) -> Result<StatusCode, ApiError> {
    validate_public_id(&session_id)?;
    require_session_record(&state.snapshot_rx.borrow(), &session_id)?;
    if request.draft.len() > MAX_DRAFT_BYTES {
        return Err(ApiError::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            format!("draft must be {MAX_DRAFT_BYTES} bytes or fewer"),
        ));
    }
    let Some(client_id) = viewer_client_id(&state, &headers) else {
        // Nothing to key it to. The phone keeps its draft in the composer, and
        // silently accepting would promise a persistence that is not there.
        return Err(ApiError::new(
            StatusCode::CONFLICT,
            "this viewer has no stored identity; unlock again to keep drafts",
        ));
    };
    stored_viewer_state(
        viewer_backend(&state)?
            .save_draft(client_id, session_id, request.draft)
            .await?,
    )?;
    Ok(StatusCode::NO_CONTENT)
}

/// Mark every session in a workspace read, in one request.
///
/// Opening a workspace should not cost one request per session.
pub(super) async fn mark_workspace_read(
    State(state): State<ServerState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
) -> Result<StatusCode, ApiError> {
    validate_public_id(&workspace_id)?;
    let Some(client_id) = viewer_client_id(&state, &headers) else {
        return Ok(StatusCode::NO_CONTENT);
    };
    stored_viewer_state(
        viewer_backend(&state)?
            .mark_workspace_read(client_id, workspace_id)
            .await?,
    )?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Debug, Deserialize)]
pub(super) struct HistoryQuery {
    #[serde(default)]
    pub(super) q: String,
    #[serde(default)]
    pub(super) scope: Option<String>,
}

/// Search this session's or this project's earlier prompts.
pub(super) async fn prompt_history(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    Query(query): Query<HistoryQuery>,
) -> Result<Json<ViewerPromptHistory>, ApiError> {
    validate_public_id(&session_id)?;
    require_session_record(&state.snapshot_rx.borrow(), &session_id)?;
    if query.q.chars().count() > MAX_TITLE_CHARS {
        return Err(ApiError::bad_request("search text is too long"));
    }
    let scope = query.scope.unwrap_or_else(|| "project".to_owned());
    if !matches!(scope.as_str(), "session" | "project" | "all") {
        return Err(ApiError::bad_request(
            "scope must be session, project or all",
        ));
    }
    stored_viewer_state(
        viewer_backend(&state)?
            .prompt_history(session_id, query.q, scope)
            .await?,
    )
    .map(Json)
}

#[derive(Default, Deserialize)]
pub(super) struct EventsQuery {
    format: Option<String>,
    since: Option<String>,
}

pub(super) async fn events(
    State(state): State<ServerState>,
    Query(query): Query<EventsQuery>,
    headers: HeaderMap,
) -> impl IntoResponse {
    let mut snapshots = state.snapshot_rx.clone();
    let (tx, rx) = mpsc::channel::<Result<Event, Infallible>>(1);
    if query.format.as_deref() == Some("changes") {
        let requested_cursor = query
            .since
            .as_deref()
            .or_else(|| {
                headers
                    .get("last-event-id")
                    .and_then(|value| value.to_str().ok())
            })
            .and_then(viewer_feed::parse_cursor);
        let source = state.browser.clone();
        mj_core::runtime::spawn(async move {
            let publish = async {
                let mut revisions = source.revisions;
                // Transcripts publish on their own channel and can advance
                // without a runtime revision.
                let mut conversations = state.conversation_rx.clone();
                let mut conversations_open = true;
                let mut feed = viewer_feed::ViewerFeed::default();
                let mut reconnect = requested_cursor;
                loop {
                    // Observe the wake before reading, so a runtime change
                    // that races the capture remains pending.
                    revisions.borrow_and_update();
                    let conversation_versions: std::collections::BTreeMap<
                        String,
                        viewer_feed::ConversationVersion,
                    > = conversations
                        .borrow_and_update()
                        .iter()
                        .map(|(id, transcript)| {
                            (
                                id.clone(),
                                viewer_feed::ConversationVersion {
                                    latest_seq: transcript.latest_seq,
                                    presentation_key: transcript.presentation_key.clone(),
                                },
                            )
                        })
                        .collect();
                    let read = source.views.clone();
                    let encoded = mj_core::runtime::spawn_blocking(move || {
                        let result = read(reconnect.as_ref()).and_then(|views| {
                            feed.encode(views, reconnect.take(), conversation_versions)
                        });
                        (feed, result)
                    })
                    .await;
                    let frames = match encoded {
                        Ok((next, Ok(frames))) => {
                            feed = next;
                            frames
                        }
                        Ok((_, Err(error))) => {
                            tracing::error!(%error, "could not encode browser publication");
                            return;
                        }
                        Err(error) => {
                            tracing::error!(%error, "browser publication encoder failed");
                            return;
                        }
                    };
                    reconnect = None;
                    for frame in frames {
                        if tx
                            .send(Ok(Event::default()
                                .event("runtime")
                                .id(frame.id)
                                .data(frame.data)))
                            .await
                            .is_err()
                        {
                            return;
                        }
                    }
                    tokio::select! {
                        changed = revisions.changed() => {
                            if changed.is_err() {
                                return;
                            }
                        }
                        changed = conversations.changed(), if conversations_open => {
                            conversations_open = changed.is_ok();
                        }
                    }
                }
            };
            tokio::select! {
                biased;
                _ = state.shutdown.cancelled() => {}
                _ = tx.closed() => {}
                _ = publish => {}
            }
        });
        return Sse::new(ReceiverStream::new(rx)).keep_alive(KeepAlive::default());
    }
    mj_core::runtime::spawn(async move {
        let publish = async {
            let initial = snapshots.borrow().revision;
            if tx
                .send(Ok(Event::default()
                    .event("revision")
                    .data(initial.to_string())))
                .await
                .is_err()
            {
                return;
            }
            while snapshots.changed().await.is_ok() {
                let revision = snapshots.borrow_and_update().revision;
                if tx
                    .send(Ok(Event::default()
                        .event("revision")
                        .data(revision.to_string())))
                    .await
                    .is_err()
                {
                    break;
                }
            }
        };
        tokio::select! {
            biased;
            _ = state.shutdown.cancelled() => {}
            _ = tx.closed() => {}
            _ = publish => {}
        }
    });
    Sse::new(ReceiverStream::new(rx)).keep_alive(KeepAlive::default())
}

#[derive(Debug, Default, Deserialize)]
pub(super) struct ProjectCatalogQuery {
    #[serde(default)]
    retry: bool,
}

pub(super) async fn read_projects(
    State(state): State<ServerState>,
) -> Result<Json<mj_core::project_catalog::ProjectCatalogView>, ApiError> {
    catalog_response(state, false, false).await
}

pub(super) async fn refresh_projects(
    State(state): State<ServerState>,
    Query(query): Query<ProjectCatalogQuery>,
) -> Result<Json<mj_core::project_catalog::ProjectCatalogView>, ApiError> {
    catalog_response(state, true, query.retry).await
}

async fn catalog_response(
    state: ServerState,
    refresh: bool,
    retry: bool,
) -> Result<Json<mj_core::project_catalog::ProjectCatalogView>, ApiError> {
    viewer_backend(&state)?
        .project_catalog(refresh, retry)
        .await?
        .map(Json)
        .map_err(|error| {
            tracing::warn!(%error,"project catalog read failed");
            ApiError::controller_unavailable()
        })
}

/// The commit author in this host's global Git configuration. Sessions
/// inherit it, so the new-session form asks for one when a part is missing.
pub(super) async fn read_git_identity() -> Result<Json<mj_client::daemon::GitIdentity>, ApiError> {
    // Reading runs `git`, so it stays off the async runtime.
    mj_core::runtime::spawn_blocking(mj_session_runtime::host_git_config::controller_git_identity)
        .await
        .map_err(|error| git_identity_failure("read", anyhow::anyhow!("{error}")))?
        .map(Json)
        .map_err(|error| git_identity_failure("read", error))
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct GitIdentityRequest {
    name: String,
    email: String,
}

/// Save the commit author with `git config --global` on this host and answer
/// with the identity Git now reports, so the form can confirm what it wrote.
pub(super) async fn save_git_identity(
    State(state): State<ServerState>,
    Json(request): Json<GitIdentityRequest>,
) -> Response<Body> {
    // A short write the person can repeat, so a waiting handoff refuses it
    // and the browser sends it again to the next daemon.
    let Ok(admission) = state
        .upgrade_gate
        .enter_unless_draining("viewer Git identity")
    else {
        return upgrade_pending_response();
    };
    let saved = mj_core::runtime::spawn_blocking(move || {
        let _admission = admission;
        mj_session_runtime::host_git_config::set_controller_git_identity(
            &request.name,
            &request.email,
        )
    })
    .await;
    match saved {
        Ok(Ok(identity)) => Json(identity).into_response(),
        // Validation and Git's own refusal both read as a sentence the form
        // shows beside the fields.
        Ok(Err(error)) => {
            ApiError::new(StatusCode::UNPROCESSABLE_ENTITY, format!("{error:#}")).into_response()
        }
        Err(error) => git_identity_failure("save", anyhow::anyhow!("{error}")).into_response(),
    }
}

fn git_identity_failure(verb: &'static str, error: anyhow::Error) -> ApiError {
    tracing::warn!(
        error = format!("{error:#}"),
        "{verb} controller Git identity failed"
    );
    ApiError::new(
        StatusCode::INTERNAL_SERVER_ERROR,
        format!("could not {verb} the Git identity: {error:#}"),
    )
}

pub(super) async fn ask_resolve_suspend_blockers(
    state: &ServerState,
    session_id: String,
) -> Result<mj_core::suspend_consent::ResolveSuspendBlockersResponse, ApiError> {
    viewer_backend(state)?
        .resolve_suspend_blockers(session_id)
        .await?
        .map_err(|error| ApiError::new(StatusCode::CONFLICT, error))
}
pub(super) async fn ask_suspend_preflight(
    state: &ServerState,
    session_id: String,
    dry_run: bool,
    without_checkpoint: bool,
    history_only: bool,
) -> Result<mj_core::suspend_consent::SuspendPreflight, ApiError> {
    viewer_backend(state)?
        .suspend_preflight(session_id, dry_run, without_checkpoint, history_only)
        .await?
        .map_err(|error| ApiError::new(StatusCode::CONFLICT, error))
}

pub fn validate_new_preflight(
    request: &mj_client::daemon::NewSessionPreflightRequest,
    snapshot: &ViewerSnapshot,
) -> Result<(), String> {
    // Auto (Primary) and provider load-balancing submit an empty profile_id;
    // preflight only validates target, bundle, and mounts, while actual
    // profile resolution runs when session creation starts.
    let profile_id = if request.profile_id.is_empty() {
        snapshot
            .profiles
            .first()
            .map(|profile| profile.id.clone())
            .ok_or_else(|| "no enabled profile is configured".to_owned())?
    } else {
        request.profile_id.clone()
    };
    let action = ControllerAction::New {
        oracle: None,
        oracle_choice: None,
        remember_launch_choices: false,
        remember_container_size: false,
        subagents: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        notifications_ignored: false,
        create_managed_worktree: None,
        at: None,
        branch: None,
        base: None,
        no_later_history: false,
        workspace_id: request.workspace_id.clone(),
        profile_id,
        bundle_id: request.bundle_id.clone(),
        target_id: request.target_id.clone(),
        resource_allocation: None,
        title: None,
        project_directory: request.project_directory.clone(),
        additional_mounts: request.additional_mounts.clone(),
        dirty_ack: Vec::new(),
    };
    validate_action(&action, snapshot).map_err(|error| error.message.into_owned())
}
