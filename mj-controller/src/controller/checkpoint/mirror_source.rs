//! Shared preparation of a published mirror for archive consumers.
use super::Controller;
use anyhow::{Context, Result, ensure};
use mj_core::archive::CanonicalSessionSnapshot;
use mj_core::state::SessionRecord;
use std::path::PathBuf;

pub(in crate::controller) struct PreparedMirrorArchive {
    pub archive: mj_checkpoint::mirror::TransientArchive,
    pub mailbox: mj_core::archive::CanonicalMailbox,
    pub worker_fields_ordinal: u64,
    pub frontier: u64,
}

impl Controller {
    pub(in crate::controller) fn mirror_repository_templates(
        &self,
        session: &SessionRecord,
        manifest: &mj_checkpoint::mirror::Manifest,
        missing: &[String],
    ) -> Result<(String, Vec<mj_core::archive::RepositoryMetadata>)> {
        let checkout = self.state.checkout(&session.id)?;
        let (primary, destinations) = if let Some(path) = checkout.project_directory() {
            let destination = path.file_name().context("checkout has no directory name")?;
            let base = checkout
                .managed_worktree()
                .and_then(|worktree| worktree.base_commit.clone())
                .unwrap_or_default();
            let id = super::HOST_CHECKOUT_REPOSITORY.to_owned();
            (id.clone(), vec![(id, PathBuf::from(destination), base)])
        } else {
            let bundle = session
                .project_bundle(&self.config)
                .context("session bundle is missing")?;
            let destinations = bundle
                .repositories
                .iter()
                .map(|repo| (repo.id.clone(), repo.destination.clone(), String::new()))
                .collect();
            (bundle.primary_repo.clone(), destinations)
        };
        let primary_missing = session
            .project_bundle(&self.config)
            .is_some_and(|bundle| missing.contains(&bundle.primary_repo));
        let plain = super::layout::is_plain_project_directory(session);
        let borrowed = matches!(manifest.git, mj_core::relay::GitCapture::Borrowed);
        let mut repositories: Vec<_> = destinations
            .into_iter()
            .filter(|(id, _, _)| {
                !missing.contains(id)
                    && !(id == super::HOST_CHECKOUT_REPOSITORY
                        && primary_missing
                        && checkout.project_directory().is_some())
                    && (manifest.history_only
                        || plain
                        || (!borrowed
                            && if manifest.retained_checkouts.contains_key(id) {
                                true
                            } else if manifest.repositories_covered.is_empty() {
                                id == &primary
                            } else {
                                manifest.repositories_covered.contains(id)
                            }))
            })
            .map(
                |(id, relative_destination, base_commit)| mj_core::archive::RepositoryMetadata {
                    review_refs_metadata_only: manifest.retained_checkouts.contains_key(&id),
                    id,
                    relative_destination,
                    checkout_subdirectory: None,
                    origin: String::new(),
                    push_urls: Vec::new(),
                    remote_workspace: false,
                    plain_directory: plain,
                    base_commit,
                    head_commit: String::new(),
                    branch: None,
                    review_baseline_ref: None,
                    saved_refs: Default::default(),
                    stash_stack: Vec::new(),
                    git_operation: None,
                    origin_delta: None,
                },
            )
            .collect();
        if manifest.history_only {
            for template in &mut repositories {
                let id = if template.id == super::HOST_CHECKOUT_REPOSITORY {
                    session
                        .project_bundle(&self.config)
                        .context("session bundle is missing")?
                        .primary_repo
                        .clone()
                } else {
                    template.id.clone()
                };
                let source =
                    super::super::worktree::history_only_mirror_source(session, &self.config, &id)?;
                if let Some(source) = source {
                    template.origin = source.fetch_url;
                    template.push_urls = source.push_urls;
                }
                template.review_refs_metadata_only = true;
            }
        }
        Ok((primary, repositories))
    }
    pub(in crate::controller) fn prepare_mirror_archive(
        &self,
        record: &SessionRecord,
        selection: &crate::controller::resume::RestoreSelection,
        converting_raw: bool,
        conversion_source: Option<&mj_core::remote_git::NetworkGitSource>,
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<PreparedMirrorArchive> {
        let crate::controller::resume::RestoreSource::Mirror(generation) = &selection.source else {
            anyhow::bail!("selected recovery copy is not a mirror");
        };
        let verified = selection
            .mirror
            .as_ref()
            .context("selected mirror was not verified")?;
        let manifest = verified.manifest();
        let layout = mj_core::config::DataLayout::current();
        let prepared =
            crate::controller::resume::mirror_canonical::prepare_mirror_canonical_with_fields(
                &record.id,
                selection
                    .mirror_fields
                    .clone()
                    .context("selected mirror fields were not verified")?,
            )?;
        let (primary, mut repositories) =
            self.mirror_repository_templates(record, manifest, &selection.missing_repositories)?;
        if let Some(source) = conversion_source
            && let Some(template) = repositories
                .iter_mut()
                .find(|template| template.id == primary)
        {
            template.origin = source.fetch_url.clone();
            template.push_urls = source.push_urls.clone();
        }
        let session = mj_core::archive::SessionManifest {
            id: record.id.clone(),
            title: record.title.clone(),
            harness_kind: record.harness_kind,
            profile_id: record.last_profile.clone(),
            // Legacy workers omit evidence, so their record has no barrier guarantee.
            native_session_id: selection
                .mirror_fields
                .as_ref()
                .and_then(|fields| fields.native_use_evidence.as_ref())
                .map(|evidence| evidence.native_session_id.clone())
                .or_else(|| record.native_session_id.clone())
                .unwrap_or_default(),
            created_at: record.created_at.clone(),
            checkpointed_at: generation.published_at.clone(),
            hel_version: env!("CARGO_PKG_VERSION").into(),
            relay_version: env!("CARGO_PKG_VERSION").into(),
            adapter_version: "acp-v1".into(),
        };
        let target = mj_core::archive::TargetManifest {
            template_id: record.target_template_id.clone(),
            target_kind: "mirror".into(),
            details: Default::default(),
        };
        let mapped_primary = if converting_raw
            && primary == super::HOST_CHECKOUT_REPOSITORY
            && !super::layout::is_plain_project_directory(record)
        {
            record
                .project_bundle(&self.config)
                .map(|bundle| bundle.primary_repo.clone())
        } else {
            None
        };
        if let Some(id) = mapped_primary.as_deref()
            && let Some(repository) = record.project_bundle(&self.config).and_then(|bundle| {
                bundle
                    .repositories
                    .iter()
                    .find(|repository| repository.id == id)
            })
            && let Some(template) = repositories
                .iter_mut()
                .find(|template| template.id == super::HOST_CHECKOUT_REPOSITORY)
        {
            template.relative_destination = repository.destination.clone();
        }
        let bundle = mj_core::archive::BundleManifest {
            id: record.bundle_id.clone(),
            primary_repository: mapped_primary.clone().unwrap_or(primary),
        };
        let frontier = prepared.canonical.event_frontier;
        let archive = mj_checkpoint::mirror::synthesize_verified_mirror_archive(
            verified,
            prepared.canonical,
            session,
            target,
            bundle,
            repositories,
            mapped_primary
                .as_deref()
                .map(|id| (super::HOST_CHECKOUT_REPOSITORY, id)),
            &layout.mirror_archive_temp_dir(),
        )?;
        Ok(PreparedMirrorArchive {
            archive,
            mailbox: prepared.seed_mailbox,
            worker_fields_ordinal: manifest.worker_fields_ordinal,
            frontier,
        })
    }
}

impl Controller {
    #[cfg(test)]
    pub(in crate::controller) fn mirror_repair_archive(
        &self,
        record: &SessionRecord,
        generation: &crate::database::SessionMirrorRecord,
        repository_only: bool,
    ) -> Result<mj_checkpoint::mirror::TransientArchive> {
        let manifest = serde_json::from_str(&generation.manifest_json)?;
        let directory =
            mj_core::config::DataLayout::current().session_mirror_build_dir(&record.id, "");
        let verified = mj_checkpoint::mirror::VerifiedPublishedMirror::verify(directory, manifest)?;
        let selected = crate::controller::resume::SelectedMirror::from(generation);
        let selection = crate::controller::resume::RestoreSelection {
            source: crate::controller::resume::RestoreSource::Mirror(selected.clone()),
            missing_repositories: Vec::new(),
            failures: Vec::new(),
            archive: None,
            mirror: Some(verified),
            mirror_fields: None,
        };
        self.mirror_repair_archive_selected(record, &selected, repository_only, &selection)
    }

    pub(in crate::controller) fn mirror_repair_archive_selected(
        &self,
        record: &SessionRecord,
        generation: &crate::controller::resume::SelectedMirror,
        repository_only: bool,
        selection: &crate::controller::resume::RestoreSelection,
    ) -> Result<mj_checkpoint::mirror::TransientArchive> {
        let layout = mj_core::config::DataLayout::current();
        let mut verified = selection
            .mirror
            .as_ref()
            .context("selected mirror was not verified")?
            .clone();
        let mut manifest = verified.manifest().clone();
        if repository_only {
            ensure!(
                !matches!(manifest.git, mj_core::relay::GitCapture::Borrowed),
                "mirror has no repository payload for checkout repair"
            );
            manifest.files.retain(|file| file.path.starts_with("git/"));
        } else {
            manifest.files.retain(|file| {
                file.path
                    .starts_with(mj_core::relay::LIVE_SYNC_NATIVE_PREFIX)
            });
        }
        let missing = selection.missing_repositories.as_slice();
        let (primary, repositories) =
            self.mirror_repository_templates(record, &manifest, missing)?;
        let canonical = CanonicalSessionSnapshot {
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            event_frontier: 0,
            event_frontier_digest: mj_core::archive::EVENT_FRONTIER_GENESIS_DIGEST.into(),
            session: mj_core::archive::CanonicalSessionState {
                execution: mj_core::archive::CanonicalExecutionState::Idle,
                last_activity_at_ms: None,
                session_title: None,
                configuration: Default::default(),
            },
            transcript: Vec::new(),
            queued_prompts: Vec::new(),
            mailbox: None,
            native_use_evidence: None,
            pending_prompt_context: None,
            uncertain_steering: None,
        };
        let session = mj_core::archive::SessionManifest {
            id: record.id.clone(),
            title: record.title.clone(),
            harness_kind: record.harness_kind,
            profile_id: record.last_profile.clone(),
            // Legacy workers omit evidence, so their record has no barrier guarantee.
            native_session_id: selection
                .mirror_fields
                .as_ref()
                .and_then(|fields| fields.native_use_evidence.as_ref())
                .map(|evidence| evidence.native_session_id.clone())
                .or_else(|| record.native_session_id.clone())
                .unwrap_or_default(),
            created_at: record.created_at.clone(),
            checkpointed_at: generation.published_at.clone(),
            hel_version: env!("CARGO_PKG_VERSION").into(),
            relay_version: env!("CARGO_PKG_VERSION").into(),
            adapter_version: "acp-v1".into(),
        };
        let target = mj_core::archive::TargetManifest {
            template_id: record.target_template_id.clone(),
            target_kind: "mirror".into(),
            details: Default::default(),
        };
        let bundle = mj_core::archive::BundleManifest {
            id: record.bundle_id.clone(),
            primary_repository: primary,
        };
        // The inert canonical is never imported or seeded by partial repair;
        // the worker consumes only the selected repository or native payload.
        verified.retain_files(|file| {
            if repository_only {
                file.path.starts_with("git/")
            } else {
                file.path
                    .starts_with(mj_core::relay::LIVE_SYNC_NATIVE_PREFIX)
            }
        });
        mj_checkpoint::mirror::synthesize_verified_mirror_archive(
            &verified,
            canonical,
            session,
            target,
            bundle,
            if repository_only {
                repositories
            } else {
                Vec::new()
            },
            None,
            &layout.mirror_archive_temp_dir(),
        )
    }

    /// Select the stored source while publication is excluded and stage a mirror
    /// as the existing archive format. The returned archive owns its temp files.
    pub fn checkpoint_for_export(
        &self,
        record: &SessionRecord,
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<(
        SessionRecord,
        Option<mj_checkpoint::mirror::TransientArchive>,
    )> {
        self.ensure_supported_on_windows_target(&record.id, None, "checkpoint")?;
        let mut record = record.clone();
        let selection = crate::controller::resume::select_restore_source(
            &record,
            &self.config,
            crate::controller::resume::RestoreScope::GitOnly,
            None,
        )?;
        if matches!(
            selection.source,
            crate::controller::resume::RestoreSource::None
        ) && !selection.failures.is_empty()
        {
            anyhow::bail!(
                "no recovery copy verifies: {}",
                selection.failures.join("; ")
            );
        }
        match &selection.source {
            crate::controller::resume::RestoreSource::Mirror(generation) => {
                let archive =
                    self.mirror_repair_archive_selected(&record, generation, true, &selection)?;
                record.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
                    archive_path: archive.path.clone(),
                    sha256: archive.sha256.clone(),
                    created_at: generation.published_at.clone(),
                    event_frontier: 0,
                }));
                Ok((record, Some(archive)))
            }
            crate::controller::resume::RestoreSource::LegacyArchive(checkpoint) => {
                record.checkpoint = Some(Box::new(checkpoint.clone()));
                Ok((record, None))
            }
            crate::controller::resume::RestoreSource::None => {
                record.checkpoint = None;
                Ok((record, None))
            }
        }
    }
}
