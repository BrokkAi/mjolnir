//! Shared preparation of a published mirror for archive consumers.
use super::Controller;
use anyhow::{Context, Result};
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
        let plain = super::layout::is_plain_project_directory(session);
        let borrowed = matches!(manifest.git, mj_core::relay::GitCapture::Borrowed);
        let repositories = destinations
            .into_iter()
            .filter(|(id, _, _)| {
                plain
                    || (!borrowed
                        && if manifest.repositories_covered.is_empty() {
                            id == &primary
                        } else {
                            manifest.repositories_covered.contains(id)
                        })
            })
            .map(
                |(id, relative_destination, base_commit)| mj_core::archive::RepositoryMetadata {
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
                    review_refs_metadata_only: false,
                    review_baseline_ref: None,
                    saved_refs: Default::default(),
                    stash_stack: Vec::new(),
                    git_operation: None,
                    origin_delta: None,
                },
            )
            .collect();
        Ok((primary, repositories))
    }
    pub(in crate::controller) fn prepare_mirror_archive(
        &self,
        record: &SessionRecord,
        generation: &crate::database::SessionMirrorRecord,
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<PreparedMirrorArchive> {
        let manifest: mj_checkpoint::mirror::Manifest =
            serde_json::from_str(&generation.manifest_json)?;
        let layout = mj_core::config::DataLayout::current();
        let session_dir = layout.session_mirror_build_dir(&record.id, "");
        mj_checkpoint::mirror::validate_published_files(&session_dir, &manifest)?;
        let prepared = crate::controller::resume::mirror_canonical::prepare_mirror_canonical(
            &record.id,
            &session_dir,
            &manifest,
        )?;
        let (primary, repositories) = self.mirror_repository_templates(record, &manifest)?;
        let session = mj_core::archive::SessionManifest {
            id: record.id.clone(),
            title: record.title.clone(),
            harness_kind: record.harness_kind,
            profile_id: record.last_profile.clone(),
            native_session_id: record.native_session_id.clone().unwrap_or_default(),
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
        let frontier = prepared.canonical.event_frontier;
        let archive = mj_checkpoint::mirror::synthesize_mirror_archive(
            &session_dir,
            &manifest,
            prepared.canonical,
            session,
            target,
            bundle,
            repositories,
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
