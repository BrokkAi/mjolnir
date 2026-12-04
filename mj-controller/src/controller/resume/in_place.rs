//! Replacing only the harness of a session that keeps its environment.
//!
//! A move whose destination target, attached resources, and resource
//! allocation are unchanged does not rebuild anything: the source is
//! checkpointed and sealed but its target is kept (the record stays `Closing`
//! with its target), and this module then takes the old harness out of that
//! target and puts the new one in. The container or worker root, the
//! workspace, untracked files, and any build caches survive.
//! A compatible profile switch also keeps its executable and native home;
//! only profile configuration and the relay continuation seed are replaced.

use anyhow::{Context, Result, ensure};
use mj_core::targets::SshTrafficClass;
use tokio_util::sync::CancellationToken;

use mj_core::state::{MaterializedSession, SessionState};
use mj_transcript::projection::materialized_session_from_canonical;

use super::{
    Controller, RestoreIntoTarget, WorkerRootReset, backend_locator,
    native_prior_while_cancellable, now, projection_rebuild_required,
    restore_projection_after_failed_resume, utility_handoff_while_cancellable,
    verify_resume_checkpoint,
};
use crate::controller::removable_profile_root;
use crate::targets::CommandExecutor;

/// What an in-place swap verified before it changes the record.
struct InPlaceRestorePlan {
    verified_archive: super::VerifiedResumeArchive,
    _transient_archive: Option<mj_checkpoint::mirror::TransientArchive>,
    mirror_mailbox: Option<(mj_core::archive::CanonicalMailbox, u64)>,
    settled_sealed_cut: bool,
    resume_notices: Vec<String>,
    profile: mj_core::config::HarnessProfile,
    native_continuity: bool,
    retain_native: bool,
    target_template: mj_core::config::TargetTemplate,
    previous_profile_root: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum InPlaceRestoreMode {
    Restart,
    LegacyRecovery { restore_repositories: bool },
}

pub enum InPlaceRestartError {
    /// The target was only read or probed; fallback can still destroy it.
    Preflight(anyhow::Error),
    /// A requested cancellation or daemon handoff stopped the operation.
    Cancelled(anyhow::Error),
    /// The session record or worker root changed; keep the target for retry.
    Restore(anyhow::Error),
}

impl std::fmt::Debug for InPlaceRestartError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Preflight(error) => formatter.debug_tuple("Preflight").field(error).finish(),
            Self::Cancelled(error) => formatter.debug_tuple("Cancelled").field(error).finish(),
            Self::Restore(error) => formatter.debug_tuple("Restore").field(error).finish(),
        }
    }
}

impl std::fmt::Display for InPlaceRestartError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Preflight(error) => {
                write!(formatter, "in-place restart preflight failed: {error:#}")
            }
            Self::Cancelled(error) => write!(formatter, "in-place restart cancelled: {error:#}"),
            Self::Restore(error) => write!(
                formatter,
                "in-place restart failed after restore began: {error:#}"
            ),
        }
    }
}

impl std::error::Error for InPlaceRestartError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Preflight(error) | Self::Cancelled(error) | Self::Restore(error) => {
                Some(error.as_ref())
            }
        }
    }
}

impl Controller {
    pub async fn restore_session_in_place_for_restart(
        &mut self,
        session_id: &str,
        profile_id: &str,
        target_template_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<std::result::Result<MaterializedSession, InPlaceRestartError>> {
        self.restore_session_in_place_with_mode(
            session_id,
            profile_id,
            target_template_id,
            executor,
            InPlaceRestoreMode::Restart,
        )
        .await
    }

    pub(crate) async fn restore_legacy_container(
        &mut self,
        session_id: &str,
        restore_repositories: bool,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        let record = self
            .state
            .sessions
            .get(session_id)
            .context("session missing")?
            .clone();
        match self
            .restore_session_in_place_with_mode(
                session_id,
                &record.last_profile,
                &record.target_template_id,
                executor,
                InPlaceRestoreMode::LegacyRecovery {
                    restore_repositories,
                },
            )
            .await?
        {
            Ok(_) => Ok(()),
            Err(error) => Err(error.into()),
        }
    }

    #[allow(
        clippy::await_holding_lock,
        reason = "the target gate deliberately spans the whole in-place restore"
    )]
    async fn restore_session_in_place_with_mode(
        &mut self,
        session_id: &str,
        profile_id: &str,
        target_template_id: &str,
        executor: &(impl CommandExecutor + Sync),
        mode: InPlaceRestoreMode,
    ) -> Result<std::result::Result<MaterializedSession, InPlaceRestartError>> {
        crate::worker_lifecycle::run(session_id, "restore session in place", executor, async {
            let owner = crate::worker_lifecycle::require(session_id)?;
            let (gate, _) = owner.admission().gate_and_session();
            let slot = gate.project_memory_sync_slot(session_id);
            let sync_exclusion = slot.checkpoint().await;
            if let Err(error) = crate::worker_lifecycle::require(session_id)
                .and_then(|owner| owner.verify_cached_target(&self.state))
            {
                return Ok(Err(InPlaceRestartError::Preflight(error)));
            }
            let previous = self
                .state
                .sessions
                .get(session_id)
                .with_context(|| format!("unknown session {session_id}"))?
                .clone();
            let previous_project_directory = self
                .state
                .checkout(session_id)?
                .project_directory()
                .map(|path| path.to_path_buf());
            let retained_state = matches!(
                previous.state,
                SessionState::Closing
                    | SessionState::Error
                    | SessionState::Stopped
                    | SessionState::Provisioning
            );
            if !retained_state || previous.target.is_none() {
                let error = anyhow::anyhow!(
                    "session {session_id} is not ready for an in-place harness replacement"
                );
                return Ok(Err(InPlaceRestartError::Preflight(error)));
            }
            // From here the environment belongs to this swap. Every failure,
            // before or after the record transition below, stops only the worker
            // and leaves the record `Error` with the environment retained, so no
            // failure can leave the session suspending without an owner.
            let plan = match self.plan_in_place_restore(
                &previous,
                profile_id,
                target_template_id,
                executor,
                mode,
                &sync_exclusion,
            ) {
                Ok(plan) => plan,
                Err(error) => {
                    return Ok(Err(InPlaceRestartError::Preflight(error)));
                }
            };
            let InPlaceRestorePlan {
                verified_archive,
                _transient_archive,
                mirror_mailbox,
                settled_sealed_cut,
                resume_notices,
                profile,
                native_continuity,
                retain_native,
                target_template,
                previous_profile_root,
            } = plan;

            let canonical_session = std::sync::Arc::clone(&verified_archive.canonical_session);
            let include_in_place_subagents = false;
            let (discard_queued_prompts, replay_queue) = match mode {
                // Restart follows ordinary same-harness resume semantics.
                InPlaceRestoreMode::Restart | InPlaceRestoreMode::LegacyRecovery { .. } => {
                    (false, true)
                }
            };
            let context_bytes = crate::handoff::profile_handoff_bytes(Some(&profile));
            let utility_config = (!native_continuity).then(|| self.config.clone());
            let native_prior = if utility_config.is_some() {
                native_prior_while_cancellable(session_id, &verified_archive, executor).await?
            } else {
                None
            };
            let stored_frontier = crate::database::materialized_event_frontier(session_id)
            .unwrap_or_else(|error| {
                tracing::warn!(
                    session_id,
                    error = format!("{error:#}"),
                    "could not read the stored projection frontier; rebuilding it from the archive"
                );
                None
            });
            let rebuild_projection = settled_sealed_cut
                || projection_rebuild_required(
                    stored_frontier
                        .as_ref()
                        .map(|(ordinal, digest)| (*ordinal, digest.as_str())),
                    canonical_session.event_frontier,
                    &canonical_session.event_frontier_digest,
                );
            let projection_build = rebuild_projection.then(|| {
                let canonical = std::sync::Arc::clone(&canonical_session);
                let session_id = session_id.to_owned();
                mj_core::runtime::spawn_blocking(move || {
                    materialized_session_from_canonical(session_id, &canonical)
                })
            });

            if executor.cancellation_requested() {
                return Ok(Err(InPlaceRestartError::Cancelled(anyhow::anyhow!(
                    "restart cancelled before the worker reset"
                ))));
            }

            // Pending re-offers are safe if the restore later fails: workers dedupe keys.
            if let Some((mailbox, ordinal)) = &mirror_mailbox {
                crate::database::reoffer_mirror_mailbox_events(session_id, mailbox, *ordinal)?;
            }

            // One record transition, and the crash boundary of the whole swap:
            // before it, recovery finishes the interrupted close; after it,
            // recovery stops the partial worker and records a retryable error. The
            // target stays on the record because the environment is being kept.
            {
                let record = self.state.sessions.get_mut(session_id).unwrap();
                record.harness_kind = profile.kind;
                record.last_profile = profile_id.to_string();
                // Another bare target on the same machine is the same environment;
                // the record only names it differently afterwards.
                record.target_template_id = target_template_id.to_string();
                let mut runtime = record
                    .target_runtime
                    .as_deref()
                    .cloned()
                    .unwrap_or_else(|| {
                        mj_core::state::TargetRuntimeSettings::from_template_with_guardian(
                            &target_template,
                            &self.config.guardian,
                        )
                    });
                runtime.tool_cache = record
                    .target_runtime
                    .as_ref()
                    .and_then(|runtime| runtime.tool_cache.clone());
                runtime.container_settings = record
                    .target_runtime
                    .as_ref()
                    .and_then(|runtime| runtime.container_settings.clone());
                record.target_runtime = Some(runtime.into());
                record.machine_id = self.config.template_machine_id(target_template_id);
                record.native_session_id = verified_archive
                    .native_session_to_load(native_continuity)
                    .map(str::to_owned);
                record.state = SessionState::Provisioning;
                record.updated_at = now();
                record.last_error = None;
            }
            crate::database::save_resumed_session(&self.state.sessions[session_id], None)?;

            let result = async {
                // A cross-harness swap has no provisioning to overlap with, so the
                // handoff is compacted here, before the target is touched. It
                // watches the executor for cancellation itself.
                let utility_handoff = match utility_config.as_ref() {
                    Some(config) => Some(
                        utility_handoff_while_cancellable(
                            session_id,
                            config,
                            &canonical_session,
                            native_prior.as_ref(),
                            context_bytes,
                            executor,
                            CancellationToken::new(),
                        )
                        .await
                        .context("prepare the cross-harness handoff")?,
                    ),
                    None => None,
                };
                // The reset that empties the target of the old harness runs inside
                // `restore_into_target`, immediately before the new worker binary
                // is installed. Retain worker ownership across the whole call so no
                // background recovery can act on the worker while it has neither
                // harness installed.
                self.restore_into_target(
                    session_id,
                    &sync_exclusion,
                    RestoreIntoTarget {
                        profile: &profile,
                        archive: &verified_archive,
                        restored_archive: &verified_archive.archive_path,
                        resumed_project_directory: previous_project_directory,
                        resumed_container_workspace: previous.container_workspace.clone(),
                        // The repositories are already in the workspace, untouched
                        // by the swap; only the harness state is restored.
                        restore_repositories: matches!(
                            mode,
                            InPlaceRestoreMode::LegacyRecovery {
                                restore_repositories: true
                            }
                        ),
                        native_continuity,
                        discard_queued_prompts,
                        replay_queue,
                        queue_policy_override: super::QueuePolicy::Import,
                        move_transfer: None,
                        utility_handoff,
                        projection_build,
                        resume_notices,
                        include_in_place_subagents,
                        // EC2-only, and in-place eligibility requires unchanged
                        // attached resources, so they are already on the instance.
                        install_attached_resources: false,
                        worker_root_reset: if matches!(
                            mode,
                            InPlaceRestoreMode::LegacyRecovery { .. }
                        ) {
                            WorkerRootReset::FreshTarget
                        } else {
                            WorkerRootReset::InPlace {
                                previous_profile_root,
                                retain_native,
                            }
                        },
                        retire_after_ready: None,
                    },
                    executor,
                )
                .await
            }
            .await;
            match result {
                Ok(materialized) => Ok(Ok(materialized)),
                Err(error) => {
                    if executor.shutdown_interrupted()
                        && crate::database::worker_restart_phase(session_id)?
                            == Some(crate::database::WorkerRestartPhase::AwaitingReadiness)
                    {
                        // The new daemon observes this boot; it must not stop
                        // accepted work or replay the older archive over it.
                        return Ok(Err(InPlaceRestartError::Cancelled(error)));
                    }
                    // Put back whatever this swap wrote to the durable projection,
                    // including the failed worker's own lines.
                    restore_projection_after_failed_resume(
                        session_id,
                        &canonical_session,
                        discard_queued_prompts,
                    );
                    let error =
                        self.retain_failed_in_place_restart(session_id, &previous, error)?;
                    Ok(Err(InPlaceRestartError::Restore(error)))
                }
            }
        })
        .await
    }

    /// Everything an in-place swap checks before it changes the record. It
    /// reads the target but changes nothing on it.
    fn plan_in_place_restore(
        &self,
        previous: &mj_core::state::SessionRecord,
        profile_id: &str,
        target_template_id: &str,
        executor: &(impl CommandExecutor + Sync),
        mode: InPlaceRestoreMode,
        sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<InPlaceRestorePlan> {
        let session_id = previous.id.as_str();
        let locator = previous
            .target
            .as_ref()
            .context("an in-place harness replacement has no target to replace it in")?;
        let restart_intent = if mode == InPlaceRestoreMode::Restart {
            crate::database::load_session_restart(session_id)?
        } else {
            None
        };
        let mut transient_archive = None;
        let mut mirror_mailbox = None;
        let mut settled_sealed_cut = false;
        let handoff = restart_intent
            .as_ref()
            .and_then(|intent| intent.handoff.as_ref());
        let pinned_generation = if handoff.is_none() {
            crate::database::load_suspend_generation(session_id)?.map(|intent| match intent {
                crate::database::SuspendGeneration::Published { generation, .. } => generation,
            })
        } else {
            None
        };
        let mut selection = if handoff.is_none() {
            Some(super::select_restore_source(
                previous,
                &self.config,
                if mode == InPlaceRestoreMode::Restart {
                    super::RestoreScope::NativeOnly
                } else {
                    super::RestoreScope::FullRestore
                },
                pinned_generation,
            )?)
        } else {
            None
        };
        let source = match handoff {
            Some(checkpoint) => super::RestoreSource::LegacyArchive(checkpoint.clone()),
            None => selection.as_mut().expect("selection exists").source.clone(),
        };
        if matches!(source, super::RestoreSource::None)
            && let Some(selection) = &selection
            && !selection.failures.is_empty()
        {
            anyhow::bail!(
                "no recovery copy verifies: {}",
                selection.failures.join("; ")
            );
        }
        let verified_archive = match source {
            super::RestoreSource::LegacyArchive(checkpoint) => {
                match selection
                    .as_mut()
                    .and_then(|selection| selection.archive.take())
                {
                    Some(verified) => verified,
                    None => verify_resume_checkpoint(session_id, &checkpoint)?,
                }
            }
            super::RestoreSource::Mirror(generation) => {
                if mode != InPlaceRestoreMode::Restart {
                    super::validate_mirror_restore_location(
                        previous,
                        &self.config,
                        target_template_id,
                        selection
                            .as_ref()
                            .and_then(|s| s.mirror.as_ref())
                            .context("selected mirror was not verified")?
                            .manifest(),
                        executor,
                    )?;
                }
                let prepared = self.prepare_mirror_archive(
                    previous,
                    selection
                        .as_ref()
                        .context("selected mirror was not verified")?,
                    false,
                    None,
                    sync_exclusion,
                )?;
                let metadata = mj_core::state::CheckpointMetadata {
                    archive_path: prepared.archive.path.clone(),
                    sha256: prepared.archive.sha256.clone(),
                    created_at: generation.published_at,
                    event_frontier: prepared.frontier,
                };
                let verified = verify_resume_checkpoint(session_id, &metadata)?;
                mirror_mailbox = Some((prepared.mailbox, prepared.worker_fields_ordinal));
                settled_sealed_cut = prepared.settled_sealed_cut;
                transient_archive = Some(prepared.archive);
                verified
            }
            super::RestoreSource::None => anyhow::bail!("session has no checkpoint"),
        };
        let profile = self.config.named_profile(profile_id)?.clone();
        let target_template = self
            .config
            .targets
            .get(target_template_id)
            .with_context(|| format!("unknown target template {target_template_id:?}"))?
            .clone();
        self.validate_muse_resume_destination(previous, profile.kind, target_template_id)?;
        ensure!(
            profile.kind != mj_core::config::HarnessKind::Muse
                || mj_core::state::applied_container_settings(previous)
                    .additional_mounts
                    .is_empty(),
            "{} ACP supports one workspace root; attached directories are unsupported",
            profile.kind.display_name()
        );
        let native_continuity = self.config.native_continuity(
            verified_archive.manifest.session.harness_kind,
            &verified_archive.manifest.session.profile_id,
            profile_id,
        )?;
        // A failed/older swap may already have removed native files. Explicit
        // recovery reconstructs them; a freshly sealed source still owns them.
        let retain_native = mode == InPlaceRestoreMode::Restart
            && pinned_generation.is_none()
            && native_continuity
            && previous.state == SessionState::Closing
            && super::super::local_profile_homes::session_has_a_staged_home_on_target(
                previous,
                &self.config,
                executor,
            );
        if !retain_native {
            let worker_target = crate::controller::backend::session_target(
                &self.config,
                &previous.bundle_id,
                target_template_id,
                executor,
            )?;
            crate::controller::worker_binary::preflight_worker_binary(&worker_target, executor)?;
        }
        // The directory the *source* profile owns inside the target. It is
        // read from the record's own profile, before the record names the
        // destination one.
        let backend = backend_locator(locator, previous, &self.config)?;
        let worker_root = crate::targets::worker_root(&backend, session_id)?;
        if !matches!(mode, InPlaceRestoreMode::LegacyRecovery { .. }) {
            super::super::execute_checked(
                executor,
                crate::targets::command_on_locator(
                    SshTrafficClass::Control,
                    &backend,
                    session_id,
                    vec!["test".into(), "-d".into(), worker_root],
                    "verify retained worker root",
                )?,
            )?;
        }
        if !matches!(
            mode,
            InPlaceRestoreMode::LegacyRecovery {
                restore_repositories: true
            }
        ) {
            match self.state.checkout(session_id)? {
                mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                    ensure!(
                        super::managed_worktree_checkout_exists(executor, worktree)?,
                        "retained checkout is missing; refusing to recreate it"
                    );
                }
                mj_core::state::Checkout::Attached { path } => {
                    self.validate_existing_project_directory(
                        previous,
                        target_template_id,
                        path,
                        executor,
                    )?;
                }
                checkout @ mj_core::state::Checkout::Borrowed { .. } => {
                    if let Some(path) = checkout.project_directory() {
                        self.validate_existing_project_directory(
                            previous,
                            target_template_id,
                            &path,
                            executor,
                        )?;
                    }
                }
                mj_core::state::Checkout::ManagedWorkspace => {}
            }
        }
        let source_profile = self
            .config
            .profiles
            .get(&previous.last_profile)
            .with_context(|| {
                format!(
                    "session profile {:?} is missing; it names the profile home to remove",
                    previous.last_profile
                )
            })?;
        let previous_profile_root = removable_profile_root(&backend, session_id, source_profile);
        let resume_notices = selection
            .as_ref()
            .filter(|_| {
                matches!(
                    mode,
                    InPlaceRestoreMode::LegacyRecovery {
                        restore_repositories: true
                    }
                )
            })
            .filter(|selection| !selection.missing_repositories.is_empty())
            .map(|selection| {
                vec![format!(
                    "The recovery copy did not restore these repositories: {}.",
                    selection.missing_repositories.join(", ")
                )]
            })
            .unwrap_or_default();
        Ok(InPlaceRestorePlan {
            verified_archive,
            _transient_archive: transient_archive,
            mirror_mailbox,
            settled_sealed_cut,
            resume_notices,
            profile,
            native_continuity,
            retain_native,
            target_template,
            previous_profile_root,
        })
    }

    /// The Move owns this environment; cleanup may stop its worker, never retire
    /// its checkout or destroy the container. Error keeps ordinary recovery out.
    pub(in crate::controller) fn retain_failed_in_place_move(
        &mut self,
        session_id: &str,
        previous: &mj_core::state::SessionRecord,
        error: anyhow::Error,
    ) -> Result<anyhow::Error> {
        self.retain_failed_in_place_move_with_persist(session_id, previous, error, |record| {
            crate::database::save_resumed_session(record, None)
        })
    }

    pub(in crate::controller) fn retain_failed_in_place_move_with_persist(
        &mut self,
        session_id: &str,
        previous: &mj_core::state::SessionRecord,
        error: anyhow::Error,
        persist: impl Fn(&mj_core::state::SessionRecord) -> Result<()>,
    ) -> Result<anyhow::Error> {
        self.retain_failed_in_place_restore(session_id, previous, error, "Move", persist)
    }

    pub(crate) fn retain_failed_in_place_restart(
        &mut self,
        session_id: &str,
        previous: &mj_core::state::SessionRecord,
        error: anyhow::Error,
    ) -> Result<anyhow::Error> {
        self.retain_failed_in_place_restore(session_id, previous, error, "Restart", |record| {
            crate::database::save_resumed_session(record, None)
        })
    }

    fn retain_failed_in_place_restore(
        &mut self,
        session_id: &str,
        previous: &mj_core::state::SessionRecord,
        error: anyhow::Error,
        owner: &'static str,
        persist: impl Fn(&mj_core::state::SessionRecord) -> Result<()>,
    ) -> Result<anyhow::Error> {
        crate::worker_lifecycle::run_blocking(
            session_id,
            "retain failed in-place restore",
            &crate::targets::ProcessExecutor,
            || {
                let current = self
                    .state
                    .sessions
                    .get(session_id)
                    .context("session missing")?;
                ensure!(
                    current.target.is_some() && current.target == previous.target,
                    "retained {owner} target changed; refusing cleanup"
                );
                let backend =
                    backend_locator(current.target.as_ref().unwrap(), current, &self.config)?;
                // The plan stages the current worker first, outside the stop's
                // timeout.
                let cleanup = crate::targets::stop_worker_plan(
                    &backend,
                    session_id,
                    "stop failed in-place worker while retaining its environment",
                )
                .and_then(|plan| {
                    plan.execute(
                        &crate::targets::CancellableProcessExecutor::with_timeout(
                            std::time::Duration::from_secs(15),
                        ),
                        &crate::controller::ControlWorker,
                    )
                });
                let mut retained = previous.clone();
                let latest = crate::database::load_session_record(session_id)?
                    .context("retained session disappeared")?;
                retained.resource_allocation = latest.resource_allocation;
                retained.additional_mounts = latest.additional_mounts;
                retained.state = SessionState::Error;
                retained.updated_at = now();
                retained.last_error =
                    Some(format!("{error:#}; environment retained for {owner} retry"));
                if let Err(cleanup_error) = &cleanup {
                    retained.last_error = Some(format!(
                        "{error:#}; stopping retained worker failed: {cleanup_error:#}"
                    ));
                }
                persist(&retained)?;
                self.state.sessions.insert(session_id.to_owned(), retained);
                cleanup.context("stop retained worker before retry")?;
                Ok(error)
            },
        )
    }
}
