use super::*;

/// Verify staged blobs and normalize inline images off the request task.
pub(super) async fn decode_prompt_attachments_off_task(
    action: ControllerAction,
) -> Result<ControllerAction, ApiError> {
    if let ControllerAction::Prompt {
        command_id: Some(id),
        ..
    }
    | ControllerAction::RunShell {
        command_id: Some(id),
        ..
    } = &action
    {
        validate_public_id(id)?;
    }
    let ControllerAction::Prompt { images, files, .. } = &action else {
        return Ok(action);
    };
    if images.is_empty() && files.is_empty() {
        return Ok(action);
    }
    mj_core::runtime::spawn_blocking(move || {
        let mut action = action;
        let ControllerAction::Prompt {
            session_id,
            text,
            images,
            files,
            ..
        } = &mut action
        else {
            unreachable!("only prompt actions carry attachments")
        };
        validate_prompt_images(images)?;
        validate_prompt_files(files)?;
        let store = AttachmentStore::controller(session_id).map_err(|_| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "could not open the attachment store",
            )
        })?;
        for file in files.iter() {
            store
                .read_file(file)
                .map_err(|_| ApiError::bad_request("the file attachment is unavailable"))?;
        }
        let mut pending_blobs = Vec::new();
        for image in images.iter_mut() {
            if let Some(reference) = image.attachment.clone() {
                // Reading through this session's store both verifies the
                // digest and prevents a reference from another session being
                // smuggled into a prompt.
                store
                    .read(&reference)
                    .map_err(|_| ApiError::bad_request("the image attachment is unavailable"))?;
                image.data_base64.clear();
                image.mime_type = reference.mime_type;
                image.width = reference.width;
                image.height = reference.height;
            } else {
                let bytes = base64::engine::general_purpose::STANDARD
                    .decode(&image.data_base64)
                    .map_err(|_| ApiError::bad_request("image data must be valid base64"))?;
                let optimized = optimize_image(&bytes).map_err(|_| {
                    ApiError::bad_request("unsupported image format or image could not be decoded")
                })?;
                let reference = AttachmentRef::new(
                    &optimized.bytes,
                    optimized.mime_type.clone(),
                    optimized.width,
                    optimized.height,
                )
                .map_err(|_| {
                    ApiError::bad_request("the inline image could not become an attachment")
                })?;
                pending_blobs.push((reference.clone(), optimized.bytes));
                image.data_base64.clear();
                image.attachment = Some(reference);
                image.mime_type = optimized.mime_type;
                image.width = optimized.width;
                image.height = optimized.height;
            }
        }
        // Every image is now the reference the worker will receive, so the
        // whole prompt is measured as its command.
        ensure_prompt_command_fits(text, images, files)?;
        for (reference, bytes) in pending_blobs {
            store.install(&reference, &bytes).map_err(|_| {
                ApiError::new(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "could not store the image attachment",
                )
            })?;
        }
        Ok(action)
    })
    .await
    .map_err(|_| {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "the server could not check the prompt attachments",
        )
    })?
}

fn validate_prompt_files(files: &[FileAttachmentRef]) -> Result<(), ApiError> {
    if files.len() > MAX_FILES {
        return Err(ApiError::bad_request(
            "a prompt may contain at most 10 files",
        ));
    }
    for file in files {
        file.validate()
            .map_err(|error| ApiError::bad_request(error.to_string()))?;
    }
    Ok(())
}

pub(super) fn validate_prompt_images(images: &[ViewerPromptImage]) -> Result<(), ApiError> {
    if images.len() > MAX_PROMPT_IMAGES {
        return Err(ApiError::bad_request(
            "a prompt may contain at most 10 images",
        ));
    }
    for image in images {
        if !image.mime_type.starts_with("image/") {
            return Err(ApiError::bad_request(
                "image mime type must start with image/",
            ));
        }
        if image.width == 0 || image.height == 0 {
            return Err(ApiError::bad_request(
                "image dimensions must be greater than zero",
            ));
        }
        if let Some(reference) = &image.attachment {
            if !image.data_base64.is_empty() {
                return Err(ApiError::bad_request(
                    "an image cannot contain both inline data and an attachment",
                ));
            }
            if reference.mime_type != image.mime_type
                || reference.width != image.width
                || reference.height != image.height
            {
                return Err(ApiError::bad_request(
                    "image attachment metadata does not match the prompt",
                ));
            }
            continue;
        }
        let bytes = base64::engine::general_purpose::STANDARD
            .decode(&image.data_base64)
            .map_err(|_| ApiError::bad_request("image data must be valid base64"))?;
        if bytes.is_empty() {
            return Err(ApiError::bad_request("image data must not be empty"));
        }
    }
    Ok(())
}

/// The refusal for a resume or move onto a target the session cannot use. The
/// controller's own reason rides along in-process; the sentence still names the
/// target when a snapshot carries none.
fn resume_refusal(session: &ViewerSession, target_id: &str) -> ApiError {
    ApiError::bad_request(match session.resume_refusals.get(target_id) {
        Some(reason) => format!("this session cannot resume on target \"{target_id}\": {reason}"),
        None => format!("this session cannot resume on target \"{target_id}\""),
    })
}

pub(super) const MAX_MOVE_QUEUE_ITEMS: usize = 256;
pub(super) const MAX_MOVE_MOUNTS: usize = 32;

pub(super) fn validate_move_selection(
    selection: &MoveSelection,
    snapshot: &ViewerSnapshot,
) -> Result<(), ApiError> {
    validate_public_id(&selection.session_id)?;
    // A size alone is a change: it resizes the destination container on the
    // target the session already names.
    if selection.profile_id.is_none()
        && selection.target_template_id.is_none()
        && selection.resource_allocation.is_none()
        && selection.additional_mounts.is_none()
        && !selection.clear_resource_allocation
    {
        return Err(ApiError::bad_request(
            "move must select a profile, a target, or container settings",
        ));
    }
    if selection.clear_resource_allocation && selection.resource_allocation.is_some() {
        return Err(ApiError::bad_request(
            "clear resource sizing cannot be combined with an explicit allocation",
        ));
    }
    if let Some(profile_id) = selection.profile_id.as_deref() {
        validate_public_id(profile_id)?;
        require_named_profile(snapshot, profile_id)?;
    }
    if let Some(target_id) = selection.target_template_id.as_deref() {
        validate_public_id(target_id)?;
        require_launchable_target(snapshot, target_id)?;
        let session = require_session_record(snapshot, &selection.session_id)?;
        if session
            .incompatible_resume_targets
            .iter()
            .any(|id| id.as_ref() == target_id)
        {
            return Err(resume_refusal(session, target_id));
        }
    } else {
        require_session_record(snapshot, &selection.session_id)?;
    }
    if let Some(mounts) = &selection.additional_mounts {
        validate_move_mounts(mounts)?;
    }
    let session = require_session_record(snapshot, &selection.session_id)?;
    let retryable_move = session
        .move_recovery
        .as_ref()
        .is_some_and(|recovery| recovery.checkpoint_retained);
    if !session.capabilities.move_session && !retryable_move {
        return Err(ApiError::new(
            StatusCode::CONFLICT,
            "this session cannot be moved now",
        ));
    }
    Ok(())
}

pub(super) fn validate_move_mounts(mounts: &[AdditionalMount]) -> Result<(), ApiError> {
    if mounts.len() > MAX_MOVE_MOUNTS {
        return Err(ApiError::bad_request(
            "at most 32 attached directories are allowed",
        ));
    }
    for mount in mounts {
        // A source names this controller or an SSH container host; the
        // destination is always inside the container.
        for (path, absolute) in [
            (
                &mount.source,
                mj_core::target_path::is_absolute_on_host_or_target(&mount.source),
            ),
            (
                &mount.destination,
                mj_core::target_path::is_absolute(&mount.destination),
            ),
        ] {
            if !absolute
                || path
                    .components()
                    .any(|component| component == Component::ParentDir)
            {
                return Err(ApiError::bad_request(
                    "mount paths must be absolute and must not contain '..'",
                ));
            }
        }
    }
    Ok(())
}

pub(super) fn validate_resume_settings(
    additional_mounts: Option<&Vec<AdditionalMount>>,
    resource_allocation: Option<&SessionResourceAllocation>,
) -> Result<(), ApiError> {
    if let Some(mounts) = additional_mounts {
        validate_move_mounts(mounts)?;
    }
    if let Some(allocation) = resource_allocation {
        allocation
            .validate()
            .map_err(|_| ApiError::bad_request("resource allocation is invalid"))?;
    }
    Ok(())
}

pub(super) fn validate_move_request(
    request: &MoveSessionRequest,
    snapshot: &ViewerSnapshot,
) -> Result<(), ApiError> {
    let preparation = &request.preparation;
    validate_move_selection(&preparation.selection, snapshot)?;
    let session = require_session_record(snapshot, &preparation.selection.session_id)?;
    if preparation.operation_id.trim().is_empty() || preparation.fingerprint.trim().is_empty() {
        return Err(ApiError::bad_request(
            "move confirmation is missing its preparation identity",
        ));
    }
    if preparation.queued_commands.len() > MAX_MOVE_QUEUE_ITEMS {
        return Err(ApiError::bad_request(
            "move queue is too large; prepare again",
        ));
    }
    let active_now = preparation.active
        || (preparation.source_recovery.is_none()
            && (session.chat_phase == ViewerChatPhase::Running
                || !session.active_user_shells.is_empty()));
    if active_now && !request.acknowledge_interruption {
        return Err(ApiError::new(
            StatusCode::CONFLICT,
            "confirm that the active turn may be interrupted",
        ));
    }
    let queue_locked = session.move_recovery.as_ref().is_some_and(|recovery| {
        recovery.queue_admission_started && !recovery.queue_admission_finished
    }) || preparation.locked_queue.is_some();
    if !preparation.queued_commands.is_empty() && request.queue.is_none() && !queue_locked {
        return Err(ApiError::bad_request(
            "choose whether queued work is discarded or started after the move",
        ));
    }
    Ok(())
}

/// What every surface accepts as prompt text.
///
/// Session creation carries a first prompt before any session record exists,
/// so this is separate from [`validate_action`]'s prompt arm rather than being
/// restated there: both must refuse the same text.
pub(super) fn validate_prompt_text(text: &str, has_attachments: bool) -> Result<(), ApiError> {
    if text.starts_with('!') {
        return Err(ApiError::bad_request(
            "leading ! is reserved for shell commands",
        ));
    }
    // The worker refuses a relay command over its budget, so a prompt is
    // held to that budget here, measured as the command the worker receives
    // and with the worker's own limit (#1556). Images are measured once they
    // are attachment references, in `decode_prompt_attachments_off_task`.
    mj_core::relay::ensure_byte_budget(
        text_prompt_command_bytes(text),
        mj_core::relay::RELAY_COMMAND_BYTE_BUDGET,
        "prompt",
    )
    .map_err(|error| ApiError::bad_request(error.to_string()))?;
    if text.trim().is_empty() && !has_attachments {
        return Err(ApiError::bad_request(
            "prompt must contain text or an attachment",
        ));
    }
    Ok(())
}

/// Serialized bytes of the relay command a text prompt becomes, counted
/// without copying the text, since callers hold the snapshot while they
/// validate: the command around an empty text block, with the text as JSON
/// writes it in place of that empty string.
fn text_prompt_command_bytes(text: &str) -> usize {
    use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
    let empty = mj_core::relay::RelayCommand::Prompt {
        prompt: vec![ContentBlock::Text(TextContent::new(""))],
    };
    serialized_len(&empty) - serialized_len("") + serialized_len(text)
}

fn serialized_len(value: &(impl serde::Serialize + ?Sized)) -> usize {
    struct Count(usize);
    impl std::io::Write for Count {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.0 += bytes.len();
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let mut count = Count(0);
    serde_json::to_writer(&mut count, value).expect("prompt text serializes to JSON");
    count.0
}

/// The relay command a phone prompt becomes, once its images are attachment
/// references, held to the worker's budget.
fn ensure_prompt_command_fits(
    text: &str,
    images: &[ViewerPromptImage],
    files: &[FileAttachmentRef],
) -> Result<(), ApiError> {
    let command = mj_core::relay::RelayCommand::Prompt {
        prompt: phone_prompt_blocks(text.to_owned(), images.to_vec(), files.to_vec()),
    };
    mj_core::relay::ensure_serialized_budget(
        &command,
        mj_core::relay::RELAY_COMMAND_BYTE_BUDGET,
        "prompt",
    )
    .map_err(|error| ApiError::bad_request(error.to_string()))
}

pub(super) fn validate_action(
    action: &ControllerAction,
    snapshot: &ViewerSnapshot,
) -> Result<(), ApiError> {
    validate_action_against(action, snapshot, None)
}

/// The configuration options the running session reports right now, or `None`
/// when no live session actor can answer.
///
/// The controller snapshot is republished asynchronously, so it still lists the
/// previous model's choices for a few seconds after a model change. Validating
/// a dependent selector against it refuses an effort the new model does offer.
pub(super) async fn live_session_config_options(
    state: &ServerState,
    session_id: &str,
    harness: mj_core::config::HarnessKind,
) -> Option<(Vec<ViewerConfigOption>, Vec<String>)> {
    let backend = state.subagent.as_ref()?;
    let handle = backend.session_handle(session_id.to_owned()).await.ok()??;
    let snapshot = handle.view().snapshot?;
    let options = session_config_view(harness, &snapshot.operational);
    // An empty list is the absence of an answer, not an agent that offers
    // nothing, so it must not become the authority the request is refused by.
    let owned = state
        .snapshot_rx
        .borrow()
        .sessions
        .iter()
        .find(|session| session.id == session_id)
        .and_then(|session| session.execution_enforcement)
        .map(|enforcement| enforcement.owned_config_keys(&snapshot.operational.config_options))
        .unwrap_or_default();
    (!options.is_empty()).then_some((options, owned))
}

/// Refusal for a setting the target's permission policy owns.
const POLICY_OWNED_SETTING: &str =
    "The target's permission policy sets this setting. Use plan mode to enter or leave Plan.";

/// Validate an action against the live session where that matters.
///
/// Only `SetConfig` depends on choices the session can change mid-flight, so
/// only it pays for the extra lookup; everything else validates against the
/// snapshot exactly as before.
pub(super) async fn validate_action_live(
    state: &ServerState,
    action: &ControllerAction,
) -> Result<(), ApiError> {
    let live = match action {
        ControllerAction::SetConfig { session_id, .. } => {
            let harness = {
                let snapshot = state.snapshot_rx.borrow();
                snapshot
                    .sessions
                    .iter()
                    .find(|session| session.id == *session_id)
                    .and_then(|session| {
                        session
                            .harness_kind
                            .parse::<mj_core::config::HarnessKind>()
                            .ok()
                    })
            };
            match harness {
                Some(harness) => live_session_config_options(state, session_id, harness).await,
                None => None,
            }
        }
        _ => None,
    };
    if let (ControllerAction::SetConfig { key, .. }, Some((_, owned))) = (action, &live)
        && owned.contains(key)
    {
        return Err(ApiError::bad_request(POLICY_OWNED_SETTING));
    }
    validate_action_against(
        action,
        &state.snapshot_rx.borrow(),
        live.as_ref().map(|(options, _)| options.as_slice()),
    )?;
    if let ControllerAction::Resume { workspace_id, .. }
    | ControllerAction::ChangeWorkspace { workspace_id, .. } = action
    {
        require_listed_workspace(state, workspace_id).await?;
    }
    require_worker_source(state, action).await
}

/// The target a launch, resume or move would put a session on.
fn launch_target(action: &ControllerAction) -> Option<&str> {
    match action {
        ControllerAction::New { target_id, .. } | ControllerAction::Resume { target_id, .. } => {
            Some(target_id)
        }
        ControllerAction::Move { request } => {
            request.preparation.selection.target_template_id.as_deref()
        }
        _ => None,
    }
}

/// Refuse a New, Resume or Move whose target has no worker binary the daemon
/// can install, the way a missing runtime is refused: at admission, with the
/// reason, instead of admitting the session and failing it seconds later.
///
/// Which worker a bare SSH host needs depends on its operating system, which
/// only the host can say, so the check may contact it; it runs off the async
/// runtime. A server built without a check (tests, the viewer alone) admits.
async fn require_worker_source(
    state: &ServerState,
    action: &ControllerAction,
) -> Result<(), ApiError> {
    let (Some(check), Some(target_id)) = (state.worker_source_check.clone(), launch_target(action))
    else {
        return Ok(());
    };
    let target_id = target_id.to_owned();
    let bundle_id = match action {
        ControllerAction::New { bundle_id, .. } => Some(bundle_id.clone()),
        ControllerAction::Resume { session_id, .. } => state
            .snapshot_rx
            .borrow()
            .sessions
            .iter()
            .find(|session| session.id == *session_id)
            .map(|session| session.bundle_id.clone()),
        ControllerAction::Move { request } => state
            .snapshot_rx
            .borrow()
            .sessions
            .iter()
            .find(|session| session.id == request.preparation.selection.session_id)
            .map(|session| session.bundle_id.clone()),
        _ => None,
    };
    let checked = target_id.clone();
    let problem = mj_core::runtime::spawn_blocking(move || check(&checked, bundle_id.as_deref()))
        .await
        .map_err(|_| ApiError::controller_unavailable())?;
    match problem {
        Some(problem) => Err(ApiError::bad_request(format!(
            "target \"{target_id}\" cannot run sessions: {problem}. Build the worker for that platform, install it beside `mj`, or set MJ_WORKER_BINARY, MJ_WORKER_DIR, or MJ_WORKER_URL with MJ_WORKER_SHA256."
        ))),
        None => Ok(()),
    }
}

fn validate_action_against(
    action: &ControllerAction,
    snapshot: &ViewerSnapshot,
    live_config_options: Option<&[ViewerConfigOption]>,
) -> Result<(), ApiError> {
    match action {
        ControllerAction::New {
            remember_launch_choices: _,
            remember_container_size: _,
            workspace_id,
            profile_id,
            bundle_id,
            target_id,
            resource_allocation,
            additional_mounts,
            title,
            project_directory,
            dirty_ack,
            create_managed_worktree,
            at: _,
            branch: _,
            base: _,
            no_later_history: _,
            subagents: _,
            review,
            no_project_memory: _,
            no_github_events: _,
            no_github_credentials: _,
            notifications_ignored: _,
            oracle: _,
            oracle_choice: _,
        } => {
            if let Some(review) = review {
                let reviewers = match review {
                    mj_core::config::SessionReview::Inherit { reviewers }
                    | mj_core::config::SessionReview::Push { reviewers } => {
                        reviewers.as_deref().unwrap_or_default()
                    }
                    mj_core::config::SessionReview::Off
                    | mj_core::config::SessionReview::Legacy { .. } => &[],
                };
                let invalid_legacy = match review {
                    mj_core::config::SessionReview::Legacy { model, effort, .. } => {
                        model.as_ref().is_some_and(|value| {
                            value.trim().is_empty()
                                || value.len() > 256
                                || value.chars().any(char::is_control)
                        }) || effort.as_ref().is_some_and(|value| {
                            value.trim().is_empty()
                                || value.len() > 256
                                || value.chars().any(char::is_control)
                        })
                    }
                    _ => false,
                };
                if invalid_legacy
                    || reviewers.len() > mj_core::config::MAX_REVIEWERS
                    || reviewers.iter().any(|choice| {
                        choice.model.trim().is_empty()
                            || choice.model.len() > 256
                            || choice.model.chars().any(char::is_control)
                            || choice.effort.as_ref().is_some_and(|effort| {
                                effort.trim().is_empty()
                                    || effort.len() > 256
                                    || effort.chars().any(char::is_control)
                            })
                    })
                {
                    return Err(ApiError::bad_request(
                        "reviewers must name 1-3 plain-text models and optional efforts",
                    ));
                }
            }
            if !workspace_id.is_empty() {
                validate_public_id_field("workspace_id", workspace_id)?;
            }
            validate_public_id_field("profile_id", profile_id)?;
            validate_public_id_field("target_id", target_id)?;
            if let Some(title) = title {
                validate_title(title)?;
            }
            // An acknowledgement names repositories the preflight reported.
            // Unbounded or malformed entries would travel to the controller
            // and be compared against a real set, so they are refused here.
            if dirty_ack.len() > MAX_DIRTY_ACKNOWLEDGEMENTS
                || dirty_ack
                    .iter()
                    .any(|repository| repository.trim().is_empty() || repository.len() > 256)
            {
                return Err(ApiError::bad_request(
                    "dirty acknowledgement must name 0-32 repositories",
                ));
            }
            require_named_profile(snapshot, profile_id)?;
            let target = require_launchable_target(snapshot, target_id)?;
            validate_move_mounts(additional_mounts)?;
            mj_core::targets::validate_additional_mounts(additional_mounts)
                .map_err(|error| ApiError::bad_request(error.to_string()))?;
            if target.requires_project_directory && !additional_mounts.is_empty() {
                return Err(ApiError::bad_request(
                    "attached directories are unsupported for bare targets",
                ));
            }
            mj_targets::targets::validate_resource_allocation(
                target.resource_allocation_kind,
                resource_allocation.as_deref(),
            )
            .map_err(|error| ApiError::bad_request(error.to_string()))?;
            if let Some(allocation) = resource_allocation.as_deref() {
                allocation
                    .validate_minimum_useful_container()
                    .map_err(|error| ApiError::bad_request(error.to_string()))?;
            }
            if let (Some(allocation), Some(capacity), Some(reason)) = (
                resource_allocation.as_deref(),
                target.container_capacity,
                target.container_memory_hard_limit_reason.as_deref(),
            ) && capacity.refuses(allocation, true)
            {
                return Err(ApiError::bad_request(
                    capacity.refusal_message(allocation, reason),
                ));
            }
            if let (
                Some(mj_core::state::SessionResourceAllocation::Container { cpus, memory_bytes }),
                Some(limits),
            ) = (resource_allocation.as_deref(), target.container_host_limits)
                && (*cpus > limits.cpus || *memory_bytes > limits.memory_bytes)
            {
                return Err(ApiError::bad_request(
                    "container resource allocation exceeds this host's reported CPU or memory limit",
                ));
            }
            // Bare sessions open the selected directory; the browser has no
            // bundle selection to supply for that flow.
            if !target.requires_project_directory && bundle_id.is_empty() {
                return Err(ApiError::bad_request(if project_directory.is_some() {
                    "container targets require bundle_id, not project_directory"
                } else {
                    "bundle_id is required for container targets"
                }));
            }
            if !target.requires_project_directory || !bundle_id.is_empty() {
                validate_public_id_field("bundle_id", bundle_id)?;
                require_bundle(snapshot, bundle_id)?;
            }
            if *create_managed_worktree == Some(true) && !target.requires_project_directory {
                return Err(ApiError::bad_request(
                    "managed worktree creation requires a bare Git project",
                ));
            }
            if target.requires_project_directory != project_directory.is_some() {
                return Err(ApiError::bad_request(
                    "project_directory is required exactly for bare targets",
                ));
            }
            if let Some(directory) = project_directory
                && (mj_core::path_input::validate_absolute_input(directory).is_err()
                    || directory
                        .components()
                        .any(|component| component == Component::ParentDir))
            {
                return Err(ApiError::bad_request(
                    "project_directory must be an absolute safe path",
                ));
            }
        }
        ControllerAction::Resume {
            session_id,
            workspace_id,
            profile_id,
            target_id,
            additional_mounts,
            resource_allocation,
            ..
        } => {
            validate_public_id(session_id)?;
            validate_public_id(workspace_id)?;
            validate_public_id(profile_id)?;
            validate_public_id(target_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if session.failed_launch_retry
                && (profile_id != &session.profile_id
                    || target_id != &session.target_id
                    || workspace_id != &session.workspace_id)
            {
                return Err(ApiError::new(
                    StatusCode::CONFLICT,
                    "Retry launch uses the session's stored launch request. Retry without changing its settings.",
                ));
            }
            require_named_profile(snapshot, profile_id)?;
            require_launchable_target(snapshot, target_id)?;
            if !session.failed_launch_retry
                && session
                    .incompatible_resume_targets
                    .iter()
                    .any(|incompatible| incompatible.as_ref() == target_id)
            {
                return Err(resume_refusal(session, target_id));
            }
            validate_resume_settings(additional_mounts.as_ref(), resource_allocation.as_ref())?;
        }
        ControllerAction::Move { request } => validate_move_request(request, snapshot)?,
        ControllerAction::Open { session_id }
        | ControllerAction::Suspend { session_id, .. }
        | ControllerAction::Cancel { session_id }
        | ControllerAction::CancelContainerUpgrade { session_id }
        | ControllerAction::StartReview { session_id } => {
            validate_public_id(session_id)?;
            require_session_record(snapshot, session_id)?;
        }
        ControllerAction::Destroy { session_id } => {
            validate_public_id(session_id)?;
            if !snapshot.retired_session_ids.contains(session_id) {
                require_session_record(snapshot, session_id)?;
            }
        }
        ControllerAction::Rename { session_id, title } => {
            validate_public_id(session_id)?;
            validate_title(title)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.rename {
                return Err(ApiError::bad_request("this session cannot be renamed"));
            }
        }
        ControllerAction::DismissNotification { session_id, .. } => {
            validate_public_id(session_id)?;
            require_session_record(snapshot, session_id)?;
        }
        ControllerAction::SetSessionNotificationsIgnored { session_id, .. } => {
            validate_public_id(session_id)?;
            require_session_record(snapshot, session_id)?;
        }
        ControllerAction::TurnControl {
            session_id,
            command,
        } => {
            validate_public_id(session_id)?;
            require_session_record(snapshot, session_id)?;
            // These commands carry exact worker-owned targets. A dashboard's
            // older activity/capability snapshot cannot admit or refuse them.
            // The worker validates availability and identity atomically.
            if !is_turn_control_command(command) {
                return Err(ApiError::bad_request("unsupported turn-control command"));
            }
        }

        ControllerAction::InterruptTurn { session_id } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.interrupt_turn {
                return Err(ApiError::new(
                    StatusCode::CONFLICT,
                    "this session has no turn to cancel",
                ));
            }
        }
        ControllerAction::SetConfig {
            session_id,
            key,
            value,
        } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if session.policy_config_keys.contains(key) {
                return Err(ApiError::bad_request(POLICY_OWNED_SETTING));
            }
            if !session.capabilities.set_config {
                return Err(ApiError::bad_request(
                    "this session cannot change configuration now",
                ));
            }
            // The harness decides what it accepts. Forwarding a key it never
            // advertised, or a value outside the ones it offered, asks it to
            // refuse something the viewer should not have offered.
            //
            // The live session's own list wins when there is one: a model
            // change replaces the effort catalogue immediately, while the
            // snapshot still carries the previous model's choices.
            let option = live_config_options
                .unwrap_or(&session.config_options)
                .iter()
                .find(|option| option.key == *key)
                .ok_or_else(|| {
                    ApiError::bad_request(mj_core::acp::missing_config_selector_refusal(
                        session.harness_kind.parse().ok(),
                        key,
                    ))
                })?;
            if !option.choices.iter().any(|choice| choice.value == *value) {
                return Err(ApiError::bad_request(if key == "model" {
                    // Antigravity also hides its third-party pool's models.
                    let antigravity =
                        session.harness_kind == mj_core::config::HarnessKind::Antigravity.id();
                    format!(
                        "this agent does not offer that model; check profile {:?}'s {}",
                        session.profile_id,
                        if antigravity {
                            "models and third_party_models settings"
                        } else {
                            "models setting"
                        }
                    )
                } else {
                    "this agent does not offer that value for that setting".to_owned()
                }));
            }
        }
        ControllerAction::SetPlanMode { session_id, .. } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.set_plan_mode {
                return Err(ApiError::bad_request(
                    "this session cannot change plan mode now",
                ));
            }
        }
        ControllerAction::ChangeWorkspace {
            session_id,
            workspace_id,
        } => {
            validate_public_id(session_id)?;
            validate_public_id(workspace_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.change_workspace {
                return Err(ApiError::bad_request(
                    "this session cannot change workspace now",
                ));
            }
        }
        ControllerAction::SetContainerSettings { session_id, .. } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.container_settings {
                return Err(ApiError::bad_request(
                    "this session cannot change container settings now",
                ));
            }
        }
        ControllerAction::UpgradeContainer { request } => {
            validate_public_id(&request.selection.session_id)?;
            let session = require_session_record(snapshot, &request.selection.session_id)?;
            let settings_replacement =
                request.selection.settings.is_some() && session.container_upgrade_supported;
            if !(session.capabilities.restart || settings_replacement)
                || !request.acknowledge_writable_layer_loss
            {
                return Err(ApiError::bad_request(
                    "container upgrade is unavailable or writable-layer loss has not been acknowledged",
                ));
            }
        }
        ControllerAction::Restart { session_id, .. } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.restart {
                return Err(ApiError::bad_request(
                    "this session cannot be restarted now",
                ));
            }
        }
        ControllerAction::InterruptAll { session_id } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session.capabilities.interrupt_all {
                return Err(ApiError::new(
                    StatusCode::CONFLICT,
                    "no turn is running here or in its sub-agents",
                ));
            }
        }
        ControllerAction::PushSubscribe { subscription }
        | ControllerAction::PushRenew { subscription, .. } => {
            subscription
                .validate()
                .map_err(|_| ApiError::bad_request("invalid Web Push subscription"))?;
        }
        ControllerAction::PushUnsubscribe { .. }
        | ControllerAction::PushTest { .. }
        | ControllerAction::CheckAvailability
        | ControllerAction::RecordOperatorActivity
        | ControllerAction::SetOperatorAway { .. } => {}
        ControllerAction::RefreshQuota { profile_id } => {
            validate_public_id(profile_id)?;
            require_profile(snapshot, profile_id)?;
        }
        ControllerAction::RefreshCapacity { target_id } => {
            validate_public_id(target_id)?;
            require_target(snapshot, target_id)?;
        }
        ControllerAction::Prompt {
            session_id,
            text,
            images,
            files,
            ..
        } => {
            validate_public_id(session_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if images.len() > MAX_PROMPT_IMAGES {
                return Err(ApiError::bad_request(
                    "a prompt may contain at most 10 images",
                ));
            }
            validate_prompt_files(files)?;
            validate_prompt_text(text, !images.is_empty() || !files.is_empty())?;
            if !images.is_empty() && !session.prompt_images_supported {
                return Err(ApiError::bad_request(
                    "this session does not support image prompts",
                ));
            }
        }
        ControllerAction::RunShell {
            session_id,
            command,
            ..
        } => {
            validate_public_id(session_id)?;
            require_session_record(snapshot, session_id)?;
            if command.trim().is_empty() || command.chars().count() > MAX_SHELL_COMMAND_CHARS {
                return Err(ApiError::bad_request(
                    "shell command must contain 1-65536 characters",
                ));
            }
        }
        ControllerAction::CancelShell {
            session_id,
            shell_command_id,
        } => {
            validate_public_id(session_id)?;
            validate_public_id(shell_command_id)?;
            let session = require_session_record(snapshot, session_id)?;
            if !session
                .active_user_shells
                .iter()
                .any(|shell| shell.id == *shell_command_id)
            {
                return Err(ApiError::bad_request("unknown active shell command"));
            }
        }
        ControllerAction::RemoveQueuedPrompt {
            session_id,
            queue_id,
        } => {
            validate_public_id(session_id)?;
            // A restart continuation wraps a queued prompt's own ID in the
            // worker's envelope, which can exceed the public length; the
            // root it carries is what must be a valid public ID.
            let queue_root = if mj_core::continuation::valid_command_id(queue_id) {
                mj_core::continuation::carried_command(queue_id)
            } else {
                queue_id.as_str()
            };
            validate_public_id(queue_root)?;
            require_session_record(snapshot, session_id)?;
        }
        ControllerAction::RespondElicitation {
            session_id,
            elicitation_id,
            response,
        } => {
            validate_public_id(session_id)?;
            validate_public_id(elicitation_id)?;
            let session = require_session_record(snapshot, session_id)?;
            let request = session
                .pending_elicitations
                .iter()
                .find(|request| request.id == *elicitation_id)
                .ok_or_else(|| ApiError::not_found("unknown elicitation"))?;
            if serde_json::to_vec(response).map_or(usize::MAX, |encoded| encoded.len())
                > MAX_ELICITATION_BYTES
            {
                return Err(ApiError::bad_request("elicitation answer is too large"));
            }
            // The answer has to satisfy the question the agent actually asked.
            // A phone can post one for a request the session has already
            // replaced, and forwarding that would answer a live question with
            // content the agent never offered.
            if request.validate_response(response).is_err() {
                return Err(ApiError::bad_request(
                    "the answer does not match this elicitation request",
                ));
            }
        }
    }
    Ok(())
}

pub(super) fn validate_public_id_field(field: &str, id: &str) -> Result<(), ApiError> {
    // The validator's own sentence quotes the id; this one states the rule
    // without echoing caller input back to a browser.
    validate_id(field, id).map_err(|_| {
        ApiError::bad_request(format!(
            "invalid {field}; use 1-64 ASCII letters, digits, '.', '-' or '_'"
        ))
    })
}

pub(super) fn validate_public_id(id: &str) -> Result<(), ApiError> {
    validate_public_id_field("id", id)
}

pub(super) fn validate_title(title: &str) -> Result<(), ApiError> {
    if title.trim().is_empty() || title.chars().count() > MAX_TITLE_CHARS {
        Err(ApiError::bad_request("title must contain 1-120 characters"))
    } else {
        Ok(())
    }
}

pub(super) fn require_session_record<'a>(
    snapshot: &'a ViewerSnapshot,
    id: &str,
) -> Result<&'a ViewerSession, ApiError> {
    snapshot
        .sessions
        .get(id)
        .ok_or_else(|| ApiError::not_found("unknown session"))
}

/// Refuse a workspace the store does not list.
///
/// The store owns which workspaces exist, and it lists `default` only while
/// that workspace holds a session. The snapshot's copy of the list is
/// republished on a few daemon actions, so it can lag behind the store; a
/// session that has just landed in `default` made the lag a refusal (#1334).
/// Every check that a workspace exists therefore asks the store here.
pub(super) async fn require_listed_workspace(
    state: &ServerState,
    id: &str,
) -> Result<(), ApiError> {
    let backend = state
        .subagent
        .as_ref()
        .ok_or_else(ApiError::controller_unavailable)?;
    match backend.workspace(id.to_owned()).await {
        Ok(Some(_)) => Ok(()),
        Ok(None) => Err(ApiError::bad_request("unknown workspace")),
        Err(error) => {
            tracing::warn!(error = format!("{error:#}"), "workspace lookup failed");
            Err(ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "could not read the workspace list",
            ))
        }
    }
}

pub(super) fn require_profile<'a>(
    snapshot: &'a ViewerSnapshot,
    id: &str,
) -> Result<&'a ViewerProfile, ApiError> {
    snapshot
        .profiles
        .iter()
        .find(|profile| profile.id == id)
        .ok_or_else(|| ApiError::bad_request("unknown profile"))
}

/// A profile the request names explicitly: enabled, or configured but
/// disabled. Automatic choices use [`require_profile`] instead.
pub(super) fn require_named_profile(snapshot: &ViewerSnapshot, id: &str) -> Result<(), ApiError> {
    if snapshot.disabled_profile_ids.contains(id) {
        return Ok(());
    }
    require_profile(snapshot, id).map(|_| ())
}

pub(super) fn require_target<'a>(
    snapshot: &'a ViewerSnapshot,
    id: &str,
) -> Result<&'a ViewerTarget, ApiError> {
    snapshot
        .targets
        .iter()
        .find(|target| target.id == id)
        .ok_or_else(|| ApiError::bad_request("unknown target"))
}

/// A target a session may be launched on: it exists, and its runtime is on
/// this host. A target whose runtime is not installed is refused by name with
/// the reason, the same sentence the launch options and `mj doctor` give.
pub(super) fn require_launchable_target<'a>(
    snapshot: &'a ViewerSnapshot,
    id: &str,
) -> Result<&'a ViewerTarget, ApiError> {
    let target = require_target(snapshot, id)?;
    if target.runtime_missing {
        return Err(ApiError::bad_request(format!(
            "target \"{id}\" cannot run sessions: {}. Install it or choose another target.",
            mj_targets::targets::engine_not_installed(engine_name(&target.kind)),
        )));
    }
    Ok(target)
}

/// How a person names the engine behind a local container target kind.
pub(crate) fn engine_name(kind: &str) -> &'static str {
    match kind {
        "local-podman" => "Podman",
        "local-docker" => "Docker",
        "apple-container" => "Apple container",
        _ => "The container engine",
    }
}

pub(super) fn require_bundle(snapshot: &ViewerSnapshot, id: &str) -> Result<(), ApiError> {
    snapshot
        .bundles
        .iter()
        .any(|bundle| bundle.id == id)
        .then_some(())
        .ok_or_else(|| ApiError::bad_request("unknown bundle"))
}

/// The ACP content blocks one phone prompt becomes: its text, then each
/// attached image as the image block the prompt path already carries.
pub fn phone_prompt_blocks(
    text: String,
    images: Vec<ViewerPromptImage>,
    files: Vec<FileAttachmentRef>,
) -> Vec<agent_client_protocol::v1::schema::ContentBlock> {
    use agent_client_protocol::v1::schema::{ContentBlock, ImageContent, TextContent};

    let mut prompt = Vec::with_capacity(images.len() + files.len() + 1);
    if !text.is_empty() {
        prompt.push(ContentBlock::Text(TextContent::new(text)));
    }
    prompt.extend(images.into_iter().map(|image| match image.attachment {
        Some(reference) => reference.content_block(),
        None => ContentBlock::Image(ImageContent::new(image.data_base64, image.mime_type)),
    }));
    prompt.extend(files.iter().map(FileAttachmentRef::content_block));
    prompt
}
