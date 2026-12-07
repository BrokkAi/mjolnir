use super::*;

pub(super) async fn profile_login_errors(
    State(state): State<ServerState>,
) -> Result<Json<std::collections::BTreeMap<String, String>>, ApiFailure> {
    Ok(Json(backend(&state)?.profile_login_errors()?))
}

pub(super) async fn profile_config(
    State(state): State<ServerState>,
    Path(profile_id): Path<String>,
    Query(query): Query<ProfileConfigQuery>,
) -> Result<Json<mj_core::worker_launch::ProfileConfig>, ApiFailure> {
    // The served profile list holds enabled profiles only; a disabled one is
    // still discoverable when the caller asks for it, through the same
    // catalogue, which refuses an id the configuration does not have.
    if !query.with_disabled {
        crate::server::require_profile(&state.snapshot_rx.borrow(), &profile_id)?;
    }
    let backend = backend(&state)?;
    let choices = if query.unrestricted {
        backend.unrestricted_profile_config(profile_id).await
    } else {
        backend.profile_config(profile_id, query.model, false).await
    }
    .map_err(|error| discovery_failure("profile discovery failed", error))?;
    Ok(Json(choices))
}

pub(super) async fn subagent_options(
    State(state): State<ServerState>,
    Path(profile_id): Path<String>,
    Query(query): Query<ProfileConfigQuery>,
) -> Result<Json<mj_core::subagent::SubagentOptions>, ApiFailure> {
    crate::server::require_named_profile(&state.snapshot_rx.borrow(), &profile_id)?;
    let config = mj_core::runtime::spawn_blocking(mj_core::config::Config::load)
        .await
        .map_err(|error| ApiFailure::unavailable(error.to_string()))?
        .map_err(|error| ApiFailure::unavailable(error.to_string()))?;
    let backend = backend(&state)?;
    let options = mj_profile_catalog::profile_config::subagent_options_with(
        &config,
        &profile_id,
        query.model,
        |id, model| backend.profile_config(id, model, false),
    )
    .await
    .map_err(|error| discovery_failure("subagent discovery failed", error))?;
    Ok(Json(options))
}

/// The answer to a failed profile discovery. A refusal is a reason the
/// person can act on, such as a profile file that is not valid YAML, so it
/// keeps its own status and code; any other failure is the harness being
/// unavailable, named by `context`.
pub(super) fn discovery_failure(context: &str, error: anyhow::Error) -> ApiFailure {
    if mj_core::refusal::Refusal::of(&error).is_some() {
        return ApiFailure::from(error);
    }
    let detail = format!("{error:#}");
    if detail.starts_with(&format!("{context}: ")) {
        ApiFailure::unavailable(detail)
    } else {
        ApiFailure::unavailable(format!("{context}: {detail}"))
    }
}

pub fn validate_selectors(
    choices: &mj_core::worker_launch::ProfileConfig,
    model: Option<&str>,
    effort: Option<&str>,
) -> Result<(), ApiFailure> {
    for (key, value, offered) in [
        ("model", model, &choices.models),
        ("effort", effort, &choices.efforts),
    ] {
        if let Some(value) = value
            && !offered.iter().any(|choice| choice.value == value)
        {
            return Err(ApiFailure::bad_request(format!(
                "this profile does not offer {value:?} as {key}; choices: {}",
                offered
                    .iter()
                    .map(|choice| choice.value.as_str())
                    .collect::<Vec<_>>()
                    .join(", ")
            )));
        }
    }
    Ok(())
}

pub(super) async fn set_config(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    Json(request): Json<SetConfigRequest>,
) -> Result<Json<ApiSession>, ApiFailure> {
    crate::server::validate_action_live(
        &state,
        &ControllerAction::SetConfig {
            session_id: session_id.clone(),
            key: request.key.clone(),
            value: request.value.clone(),
        },
    )
    .await?;
    let backend = backend(&state)?;
    backend
        .set_config(session_id.clone(), request.key, request.value)
        .await
        .map_err(|error| ApiFailure::conflict(format!("configuration failed: {error:#}")))?;
    let mut session = ApiSession::from(require_session_record(
        &state.snapshot_rx.borrow(),
        &session_id,
    )?);
    // The snapshot has not caught up with the change that just succeeded, so
    // the answer reports what the session itself holds.
    if let Some((mut options, owned)) = crate::server::live_session_config_options(
        &state,
        &session_id,
        session.harness_kind.parse()?,
    )
    .await
    {
        options.retain(|option| !owned.contains(&option.key));
        session.config_options = options;
    }
    Ok(Json(session))
}
