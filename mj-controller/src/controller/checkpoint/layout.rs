use super::*;

/// Whether a bare session's project is a plain folder rather than a Git
/// checkout, as recorded when the project was accepted.
pub(in crate::controller) fn is_plain_project_directory(
    session: &mj_core::state::SessionRecord,
) -> bool {
    session
        .project
        .as_ref()
        .is_some_and(|project| project.primary_is_plain_directory())
}

pub(super) fn apply_cutoff_policy(
    repositories: &mut [CheckpointRepositorySpec],
    session: &SessionRecord,
    owner: &SessionRecord,
) -> Result<()> {
    let Some(cutoff) = super::super::backend::session_history_cutoff(session)? else {
        return Ok(());
    };
    let cutoff_id = owner
        .checkout
        .as_ref()
        .map(|checkout| checkout.repository_id.as_str());
    let mut exclude_commits = vec![cutoff.head];
    if let Some(base) = cutoff.base
        && !exclude_commits.contains(&base)
    {
        exclude_commits.push(base);
    }
    for repository in repositories {
        if repository.capture == CheckpointRepositoryCapture::RemoteWorkspace
            && cutoff_id == Some(repository.id.as_str())
        {
            repository.capture = CheckpointRepositoryCapture::OriginDeltaCutoff {
                exclude_commits: exclude_commits.clone(),
            };
            repository.origin_override = None;
        }
    }
    Ok(())
}

impl Controller {
    pub fn live_sync_inputs(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        repositories: Option<Vec<mj_core::relay::SyncRepository>>,
    ) -> Result<crate::session_manager::SyncInputs> {
        let report_directories = if self.state.owns_environment(session_id) == Some(true) {
            self.checkpoint_report_directories(session_id)?
        } else {
            Vec::new()
        };
        Ok(crate::session_manager::SyncInputs {
            repositories: match repositories {
                Some(repositories) => repositories,
                None => self.live_sync_repositories(session_id, executor)?,
            },
            report_directories,
        })
    }

    /// Resolve live sync inputs using the same target layout as suspend.
    pub fn live_sync_repositories(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<Vec<mj_core::relay::SyncRepository>> {
        let mut layout = self.session_export_layout(session_id, executor)?;
        let session = self
            .state
            .sessions
            .get(session_id)
            .context("session is missing")?;
        let owner = self.state.workspace_owner(session_id)?;
        apply_cutoff_policy(&mut layout.repositories, session, owner)?;
        let managed_origin = layout
            .managed_worktree
            .as_ref()
            .and_then(super::super::lifecycle::origin_delta::managed_origin_override);
        Ok(layout
            .repositories
            .into_iter()
            .filter(|repository| repository.capture != CheckpointRepositoryCapture::PlainDirectory)
            .map(|repository| {
                let primary = repository.id == layout.primary_repository;
                let managed = matches!(
                    &repository.capture,
                    CheckpointRepositoryCapture::ManagedClone { .. }
                        | CheckpointRepositoryCapture::OriginDelta
                        | CheckpointRepositoryCapture::OriginDeltaCutoff { .. }
                        | CheckpointRepositoryCapture::RemoteWorkspace
                );
                let cutoff = match repository.capture {
                    CheckpointRepositoryCapture::OriginDeltaCutoff { exclude_commits } => {
                        Some(exclude_commits)
                    }
                    _ => None,
                };
                mj_core::relay::SyncRepository {
                    id: repository.id,
                    checkout: mj_core::target_path::join(
                        Path::new(&layout.workspace_root),
                        &repository.relative_destination,
                    ),
                    primary,
                    managed,
                    origin_override: repository
                        .origin_override
                        .or_else(|| primary.then(|| managed_origin.clone()).flatten()),
                    accepted_origin: Default::default(),
                    cutoff,
                }
            })
            .collect())
    }

    /// Select reports attached to this exact environment, including reports
    /// left by borrowers stopped before the checkpoint.
    pub(in crate::controller) fn checkpoint_report_directories(
        &self,
        session_id: &str,
    ) -> Result<Vec<PathBuf>> {
        let environment = crate::database::session_environment(session_id)?
            .context("session has no environment binding")?;
        let mut reports = std::collections::BTreeMap::new();
        for (child_id, directory) in crate::database::environment_reports(&environment.id)? {
            let path = PathBuf::from(&directory);
            ensure!(
                path.file_name().and_then(|name| name.to_str()) == Some(child_id.as_str()),
                "persisted report directory does not name its child"
            );
            match reports.entry(child_id) {
                std::collections::btree_map::Entry::Vacant(entry) => {
                    entry.insert(path);
                }
                std::collections::btree_map::Entry::Occupied(mut entry) => {
                    if crate::database::load_subagent_report(entry.key())?
                        .report_dir
                        .as_deref()
                        == Some(directory.as_str())
                    {
                        entry.insert(path);
                    }
                }
            }
        }
        Ok(reports.into_values().collect())
    }

    /// Where a session's repositories live on its target, and what each one
    /// contributes to an export.
    ///
    /// A checkpoint and a diff, a file read or a branch push all need the same
    /// answers - which target, which directory, which repository is the
    /// primary - so they are derived once here rather than restated wherever a
    /// caller reaches the target.
    pub fn session_export_layout(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<SessionExportLayout> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?
            .clone();
        let checkout = self.state.checkout(session_id)?;
        let locator = session
            .target
            .as_ref()
            .context("session has no live target")?;
        let backend = backend_locator(locator, &session, &self.config)?;
        let (workspace_root, primary_repository, repositories) =
            if let Some(project_directory) = checkout.project_directory() {
                let parent = project_directory
                    .parent()
                    .context("bare project directory has no parent")?;
                let destination = project_directory
                    .file_name()
                    .context("bare project directory cannot be the filesystem root")?;
                (
                    parent.to_string_lossy().into_owned(),
                    HOST_CHECKOUT_REPOSITORY.to_owned(),
                    vec![CheckpointRepositorySpec {
                        id: HOST_CHECKOUT_REPOSITORY.into(),
                        relative_destination: PathBuf::from(destination),
                        // Managed worktrees are retired on Stop, so their
                        // dirty/untracked state must travel in the archive.
                        // Capturing from the branch's creation point means the
                        // bundle also carries the session's own commits. The
                        // branch and objects remain in the owning Git
                        // repository as well; no remote origin is required.
                        // Unmanaged raw checkouts remain in place.
                        capture: match &checkout {
                            mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                                let base_commit =
                                    crate::controller::worktree::managed_worktree_base_commit(
                                        worktree, executor,
                                    )?;
                                if worktree.kind == mj_core::state::ManagedCheckoutKind::Clone {
                                    CheckpointRepositoryCapture::ManagedClone { base_commit }
                                } else {
                                    CheckpointRepositoryCapture::DeltaFrom { base_commit }
                                }
                            }
                            // A plain project directory is the user's own
                            // folder rather than a repository, so there is no
                            // Git state to record and no working file of it to
                            // capture.
                            _ if is_plain_project_directory(&session) => {
                                CheckpointRepositoryCapture::PlainDirectory
                            }
                            _ => CheckpointRepositoryCapture::MetadataOnly,
                        },
                        origin_override: None,
                    }],
                )
            } else {
                let bundle = session
                    .project_bundle(&self.config)
                    .context("session bundle is missing")?;
                let workspace_root = crate::controller::network_git::workspace_root(
                    &backend,
                    session.container_workspace.as_deref(),
                    &session.id,
                );
                // A checkout without later history has no origin remote, so
                // the archive records the one the session was created from.
                // A sub-agent works in its parent's workspace, so the
                // workspace owner's record says how that workspace began.
                let owner = self.state.workspace_owner(session_id)?;
                let cutoff_origin = |repository: &mj_core::config::ProjectRepository| {
                    owner
                        .checkout
                        .as_ref()
                        .filter(|checkout| {
                            checkout.no_later_history && checkout.repository_id == repository.id
                        })
                        .and(owner.project.as_ref())
                        .and_then(|project| project.network_sources.get(&repository.id))
                        .map(|source| source.fetch_url.clone())
                };
                let repositories = bundle
                    .repositories
                    .iter()
                    .map(|repository| CheckpointRepositorySpec {
                        id: repository.id.clone(),
                        relative_destination: repository.destination.clone(),
                        capture: CheckpointRepositoryCapture::RemoteWorkspace,
                        origin_override: cutoff_origin(repository),
                    })
                    .collect();
                (workspace_root, bundle.primary_repo.clone(), repositories)
            };
        let (report_root, _) =
            crate::controller::subagents::subagent_report_root(&session, &backend, &checkout);
        Ok(SessionExportLayout {
            report_root,
            backend,
            workspace_root,
            primary_repository,
            repositories,
            managed_worktree: match checkout {
                mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                    Some(worktree.clone())
                }
                _ => None,
            },
        })
    }
}
