use super::*;

/// Cancel the shared subprocess executor when its request owner goes away.
pub(crate) struct ProcessCancellationGuard(pub(crate) Arc<AtomicBool>);

impl Drop for ProcessCancellationGuard {
    fn drop(&mut self) {
        self.0.store(true, Ordering::Release);
    }
}

/// The blocking work keeps its slot until a cancelled subprocess exits.
pub(super) async fn cancellable_blocking<T: Send + 'static>(
    slot: tokio::sync::OwnedSemaphorePermit,
    work: impl FnOnce(Arc<AtomicBool>) -> T + Send + 'static,
) -> Result<T, tokio::task::JoinError> {
    let cancelled = Arc::new(AtomicBool::new(false));
    let _cancel = ProcessCancellationGuard(cancelled.clone());
    mj_core::runtime::spawn_blocking(move || {
        let _slot = slot;
        work(cancelled)
    })
    .await
}

/// Perform the preflight for a new session.
///
/// This runs on the blocking task owned by the phone server. Bare targets
/// need the same directory-and-Git-HEAD validation as the dashboard. Isolated
/// targets resolve every bundle repository to a network source and report the
/// exact fetch branch and publication destinations. Local working-tree
/// contents are never copied for this path.
#[cfg(test)]
pub(super) fn run_new_preflight(
    config: Config,
    bundle_id: String,
    target_id: String,
    project_directory: Option<PathBuf>,
) -> Result<crate::server::PreflightNew> {
    run_new_preflight_with_executor(
        config,
        bundle_id,
        target_id,
        project_directory,
        &CancellableProcessExecutor::new(Arc::new(AtomicBool::new(false))),
    )
}

/// What resuming this session on this target does to its repository content.
///
/// Anything but a local-checkout conversion is `Ready` and reads nothing:
/// the compatibility gate is a pure function, so a browser may ask about
/// every destination it offers. A conversion that cannot be planned reports
/// the plan's own message, which is what tells a person to add a remote or
/// commit a submodule.
pub(super) fn run_resume_preflight(
    config: Config,
    state: mj_core::state::State,
    session_id: &str,
    target_id: &str,
    cancelled: Arc<AtomicBool>,
) -> crate::server::PreflightResume {
    let Some(session) = state.sessions.get(session_id) else {
        return crate::server::PreflightResume::Unavailable {
            detail: "this session is no longer available".to_owned(),
        };
    };
    let checkout = match state.checkout(session_id) {
        Ok(checkout) => checkout,
        Err(error) => {
            return crate::server::PreflightResume::Unavailable {
                detail: format!("{error:#}"),
            };
        }
    };
    match mj_controller::controller::resume_compatibility_with_checkout(
        session, &checkout, &config, target_id,
    ) {
        Err(reason) => crate::server::PreflightResume::Unavailable { detail: reason },
        Ok(mj_controller::controller::ResumePlan::NeedsDaemonDecision) => {
            let executor =
                CancellableProcessExecutor::new(cancelled).with_deadline(Duration::from_secs(30));
            let controller = mj_controller::controller::Controller { config, state };
            match controller.preflight_resume_repository_sources_with_token(
                session_id, target_id, None, &executor,
            ) {
                Ok(mj_core::state::ResumeRepositorySourcePreflight::ConvertingRawCheckout {
                    mut preview,
                    ..
                }) => {
                    preview.fetch_url = display_network_url(&preview.fetch_url);
                    preview.push_urls = display_network_urls(&preview.push_urls);
                    crate::server::PreflightResume::ConvertingRawCheckout { preview }
                }
                Ok(_) => crate::server::PreflightResume::Ready,
                Err(error) => crate::server::PreflightResume::Unavailable {
                    detail: format!("{error:#}"),
                },
            }
        }
        Ok(plan) if plan != mj_controller::controller::ResumePlan::RawToWorkspace => {
            crate::server::PreflightResume::Ready
        }
        Ok(_) => {
            let executor =
                CancellableProcessExecutor::new(cancelled).with_deadline(Duration::from_secs(30));
            match mj_controller::controller::raw_conversion_preview_for(
                session, &checkout, &config, &executor,
            ) {
                Err(error) => crate::server::PreflightResume::Unavailable {
                    detail: format!("{error:#}"),
                },
                Ok(mut preview) => {
                    // Credentials never reach a browser, here as everywhere
                    // else a repository URL is published.
                    preview.fetch_url = display_network_url(&preview.fetch_url);
                    preview.push_urls = display_network_urls(&preview.push_urls);
                    crate::server::PreflightResume::ConvertingRawCheckout {
                        preview: Box::new(preview),
                    }
                }
            }
        }
    }
}

pub(crate) fn run_new_preflight_with_executor(
    config: Config,
    bundle_id: String,
    target_id: String,
    project_directory: Option<PathBuf>,
    executor: &impl CommandExecutor,
) -> Result<crate::server::PreflightNew> {
    let result = config_only_controller(config).preflight_new_session(
        &bundle_id,
        &target_id,
        project_directory.as_deref(),
        executor,
    )?;
    Ok(crate::server::PreflightNew {
        project_directory: result.project_directory,
        managed_worktree: result.managed_worktree,
        remote_repairs: result.remote_repairs,
        dirty_repositories: Vec::new(),
        remote_repositories: result
            .remote_repositories
            .into_iter()
            .map(|repository| crate::server::PreflightRepository {
                id: repository.id,
                fetch_url: repository.fetch_url,
                default_branch: repository.default_branch,
                push_urls: repository.push_urls,
            })
            .collect(),
        local_changes_excluded: result.local_changes_excluded,
        review_notice: result
            .review_turns_off
            .then(|| mj_core::review::settings::PLAIN_DIRECTORY_REVIEW_OFF.to_owned()),
    })
}

/// Full launch interpretation for HTTP and authenticated control requests.
pub(crate) fn preflight_new_request(
    config: Config,
    request: mj_client::daemon::NewSessionPreflightRequest,
    executor: CancellableProcessExecutor,
) -> Result<crate::server::PreflightNew> {
    let snapshot = crate::server::ViewerSnapshot::from_config_state(
        &config,
        &mj_core::state::State::default(),
        0,
    );
    crate::server::validate_new_preflight(&request, &snapshot).map_err(anyhow::Error::msg)?;
    validate_new_mounts(
        &config,
        &request.target_id,
        &request.additional_mounts,
        &executor,
    )
    .map_err(|error| error.context(InvalidNewMount))?;
    if !request.remote_repairs.is_empty() {
        let target = config
            .targets
            .get(&request.target_id)
            .context("unknown target")?;
        anyhow::ensure!(
            !is_bare_project_target(target) && request.project_directory.is_none(),
            "remote repair requires an isolated target"
        );
        let bundle = config
            .bundles
            .get(&request.bundle_id)
            .context("unknown bundle")?;
        mj_core::local_git::apply_repository_remote_repairs(
            bundle,
            &request.remote_repairs,
            &executor,
        )?;
    }
    run_new_preflight_with_executor(
        config,
        request.bundle_id,
        request.target_id,
        request.project_directory,
        &executor,
    )
}

pub(super) fn validate_new_mounts(
    config: &Config,
    target_id: &str,
    mounts: &[mj_controller::targets::AdditionalMount],
    executor: &impl CommandExecutor,
) -> Result<()> {
    let controller = config_only_controller(config.clone());
    for mount in mounts {
        controller.validate_mount_source(target_id, &mount.source, executor)?;
    }
    Ok(())
}

#[derive(Debug)]
pub(super) struct InvalidNewMount;
impl std::fmt::Display for InvalidNewMount {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("attached directory validation failed")
    }
}
impl std::error::Error for InvalidNewMount {}
