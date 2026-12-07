//! Export a stopped session's Git work from its checkpoint.
//!
//! A stopped session has no checkout to read. The checkpoint holds its work as
//! a delta against `origin` (or, for older archives, as a bundle and patches),
//! so the work is rebuilt in a scratch checkout on the daemon's host with the
//! same seeding and restore code a resume uses, and read from there with the
//! same Git commands a live export runs. The scratch checkout is a directory
//! that disappears with its [`ScratchCheckout`]. Every kind of export of a
//! stopped session starts from that one scratch checkout.

use std::path::PathBuf;
use std::sync::Arc;

use anyhow::{Context, anyhow};
use mj_checkpoint::archive::{
    ArchiveManifest, ArchivePurgeCancel, CheckpointPayloadReader, RepositoryManifest,
    RepositoryMetadata, SessionExportError, managed_base_is_available, session_bundle_bytes,
    session_diff_patch_bytes,
};
use mj_core::archive::PayloadRole;
use mj_core::state::{
    ManagedCheckoutKind, ManagedWorktree, ManagedWorktreeTarget, SessionRecord, SessionState,
};

use crate::controller::resume::{VerifiedResumeArchive, verify_resume_checkpoint_unless};
use crate::controller::worktree::{
    ExecutorGit, ManagedCloneRestoreOutcome, restore_legacy_worktree_as_managed_clone,
    restore_managed_clone_origin_delta,
};
use crate::targets::CommandExecutor;

/// Why a checkpoint could not be exported.
#[derive(Debug)]
pub enum CheckpointExportError {
    /// The checkpoint cannot produce this export, and the caller can act on
    /// the reason.
    Refused(String),
    /// Reading or restoring the checkpoint failed.
    Failed(anyhow::Error),
}

impl From<anyhow::Error> for CheckpointExportError {
    fn from(error: anyhow::Error) -> Self {
        Self::Failed(error)
    }
}

impl From<SessionExportError> for CheckpointExportError {
    fn from(error: SessionExportError) -> Self {
        match error {
            SessionExportError::Refused(reason) => Self::Refused(reason),
            SessionExportError::Failed(error) => Self::Failed(error),
        }
    }
}

/// Whether an export must come from the stored checkpoint because the session
/// has no checkout to read. A stopped session can keep a locator while its
/// cleanup is deferred; its checkpoint is still the only copy of its work.
pub fn export_reads_checkpoint(record: &SessionRecord) -> bool {
    record.target.is_none() || record.state == SessionState::Stopped
}

/// A session's primary repository rebuilt from its checkpoint in a temporary
/// non-bare checkout. The directory is removed when this is dropped.
pub struct ScratchCheckout {
    _directory: tempfile::TempDir,
    /// The top level of the restored checkout. Whole-checkout exports run
    /// here: the subdirectory the session worked in is not restored when it
    /// held nothing Git tracks.
    pub top_level: PathBuf,
    pub metadata: RepositoryMetadata,
    /// The launch base the session record names, when it names one.
    pub recorded_base: Option<String>,
}

/// Verify the session's stored checkpoint and restore its primary repository
/// into a scratch checkout.
///
/// Seeding is the resume's: the session's own source repository when it is on
/// this host and uses the same object format, otherwise a clone of the origin
/// the checkpoint names. A checkpoint that cannot be rebuilt here is refused,
/// and the refusal says how to get the work another way.
///
/// Every phase stops when the executor reports cancellation: archive
/// verification, pack spooling and each Git command run through it. The
/// executor is cloned into the archive reader's cancellation probe.
pub fn materialize_scratch_checkout(
    record: &SessionRecord,
    executor: &(impl CommandExecutor + Clone + Send + Sync + 'static),
) -> Result<ScratchCheckout, CheckpointExportError> {
    let checkpoint = verify_checkpoint(record, executor)?;
    materialize_verified(record, executor, &checkpoint)
}

/// A stored checkpoint whose archive has been read and checked, with its
/// primary repository.
struct VerifiedCheckpoint {
    verified: VerifiedResumeArchive,
    primary: RepositoryManifest,
    /// Stops archive reads when the export is cancelled.
    cancel: ArchivePurgeCancel,
}

fn verify_checkpoint(
    record: &SessionRecord,
    executor: &(impl CommandExecutor + Clone + Send + Sync + 'static),
) -> Result<VerifiedCheckpoint, CheckpointExportError> {
    let session_id = &record.id;
    let checkpoint = record.checkpoint.as_deref().ok_or_else(|| {
        CheckpointExportError::Refused(format!(
            "session {session_id} has no checkpoint to export from"
        ))
    })?;
    if !checkpoint.archive_path.is_file() {
        return Err(CheckpointExportError::Refused(format!(
            "the checkpoint archive for session {session_id} is missing at {}",
            checkpoint.archive_path.display()
        )));
    }
    let cancel: ArchivePurgeCancel = {
        let probe = executor.clone();
        Arc::new(move || probe.cancellation_requested())
    };
    let verified = verify_resume_checkpoint_unless(session_id, checkpoint, Some(&cancel))?;
    let primary = primary_repository(&verified.manifest)?.clone();
    if primary.metadata.plain_directory {
        return Err(CheckpointExportError::Refused(
            "this session's project is a directory without a committed Git checkout, so its checkpoint holds no Git work to export".into(),
        ));
    }
    Ok(VerifiedCheckpoint {
        verified,
        primary,
        cancel,
    })
}

fn materialize_verified(
    record: &SessionRecord,
    executor: &(impl CommandExecutor + Clone + Send + Sync + 'static),
    checkpoint: &VerifiedCheckpoint,
) -> Result<ScratchCheckout, CheckpointExportError> {
    let VerifiedCheckpoint {
        verified,
        primary,
        cancel,
    } = checkpoint;
    let origin_delta = primary.metadata.origin_delta.as_deref();
    match origin_delta {
        Some(delta) if delta.history_cutoff => {
            return Err(CheckpointExportError::Refused(
                "this session's checkpoint covers a history-cutoff checkout, which cannot be rebuilt outside its workspace without fetching later history; resume the session and export from there".into(),
            ));
        }
        Some(delta) if delta.origin_url.is_none() => {
            return Err(CheckpointExportError::Refused(
                "this session's checkpoint has no Git origin to rebuild its work from: the raw checkout stayed in place on its original target, so resume the session there and export from it".into(),
            ));
        }
        Some(_) => {}
        None if verified.manifest.repositories.len() != 1 => {
            return Err(CheckpointExportError::Refused(
                "this older checkpoint holds several repositories and cannot be rebuilt for export; resume the session and export from there".into(),
            ));
        }
        None => {}
    }
    // Restore reads one repository, so give it a manifest that names only the
    // primary. The payload list stays whole; the restore looks payloads up by
    // path and role.
    let mut manifest = verified.manifest.clone();
    manifest.repositories = vec![primary.clone()];

    let directory = tempfile::Builder::new()
        .prefix("mj-export-")
        .tempdir()
        .context("create the scratch checkout directory")?;
    let top_level = directory.path().join("checkout");
    let scratch_worktree = scratch_worktree(record, &directory, &top_level, &primary.metadata);
    let restored = if origin_delta.is_some() {
        restore_managed_clone_origin_delta(
            executor,
            &scratch_worktree,
            &verified.archive_path,
            &manifest,
        )
        .and_then(|outcome| match outcome {
            ManagedCloneRestoreOutcome::RestoredLocally(notices) => Ok(notices),
            ManagedCloneRestoreOutcome::SeededForRemoteRestore => Err(anyhow!(
                "the scratch checkout was seeded for a remote restore"
            )),
        })
    } else {
        restore_legacy_worktree_as_managed_clone(
            executor,
            &scratch_worktree,
            &verified.archive_path,
            &manifest,
            Some(cancel),
        )
    };
    restored.map_err(|error| {
        CheckpointExportError::Failed(error.context(
            "rebuild the session's checkout from its checkpoint on this host; if its origin or source repository is not reachable from here, resume the session and export from there",
        ))
    })?;
    Ok(ScratchCheckout {
        _directory: directory,
        top_level,
        metadata: primary.metadata.clone(),
        recorded_base: record
            .managed_worktree
            .as_ref()
            .and_then(|worktree| worktree.base_commit.clone()),
    })
}

/// A patch of the session's tracked work and what it is relative to.
#[derive(Debug, Clone, Default)]
pub struct CheckpointPatch {
    pub bytes: Vec<u8>,
    /// Set when the patch is not relative to the session's launch base.
    pub notice: Option<String>,
}

/// The patch a live export would produce, rebuilt from the stored checkpoint.
///
/// The base is the one the live export compares against: the base the session
/// record names, else the base the checkpoint recorded. A checkpoint that
/// recorded neither is compared with its saved `HEAD`, and the notice says so
/// because commits the session made are then not in the patch.
pub fn checkpoint_patch(
    record: &SessionRecord,
    executor: &(impl CommandExecutor + Clone + Send + Sync + 'static),
) -> Result<CheckpointPatch, CheckpointExportError> {
    let scratch = materialize_scratch_checkout(record, executor)?;
    patch_from_scratch(&scratch, executor).map_err(CheckpointExportError::Failed)
}

/// The launch bases a scratch checkout offers, best first: the one the session
/// record names, then the one the checkpoint recorded.
fn base_candidates(scratch: &ScratchCheckout) -> impl Iterator<Item = &str> {
    [
        scratch.recorded_base.as_deref(),
        Some(scratch.metadata.base_commit.as_str()).filter(|base| !base.is_empty()),
    ]
    .into_iter()
    .flatten()
}

fn patch_from_scratch(
    scratch: &ScratchCheckout,
    executor: &(impl CommandExecutor + Sync),
) -> anyhow::Result<CheckpointPatch> {
    let git = ExecutorGit::local(executor);
    let mut unavailable = None;
    for base in base_candidates(scratch) {
        if managed_base_is_available(&git, &scratch.top_level, base)? {
            let bytes = session_diff_patch_bytes(&git, &scratch.top_level, Some(base), None)
                .map_err(|error| anyhow!("{error}"))?;
            return Ok(CheckpointPatch {
                bytes,
                notice: None,
            });
        }
        unavailable.get_or_insert(base);
    }
    let bytes = session_diff_patch_bytes(&git, &scratch.top_level, Some("HEAD"), None)
        .map_err(|error| anyhow!("{error}"))?;
    let reason = match unavailable {
        Some(base) => format!("the session's launch base {base} is not in the restored repository"),
        None => "this checkpoint records no launch base".to_owned(),
    };
    let head = Some(scratch.metadata.head_commit.as_str())
        .filter(|head| !head.is_empty())
        .unwrap_or("HEAD");
    Ok(CheckpointPatch {
        bytes,
        notice: Some(format!(
            "{reason}, so the patch holds the uncommitted tracked changes relative to saved HEAD {head}; unpushed commits are in `mj export --kind bundle`, and commits already pushed are on origin"
        )),
    })
}

/// A session's committed history as a native Git bundle.
#[derive(Debug, Clone)]
pub struct CheckpointBundle {
    /// The id of the repository the bundle holds.
    pub repository: String,
    pub bytes: Vec<u8>,
}

const NO_COMMITS_REFUSAL: &str =
    "no commits beyond the session base; use `mj export --kind patch` for uncommitted edits";

/// The bundle a live export would produce, from the stored checkpoint.
///
/// An older checkpoint carries its committed bundle, which is read as it is:
/// that needs neither `origin` nor a checkout, and works for a checkpoint of
/// several repositories. A newer one holds only a delta against `origin`, so
/// its work is rebuilt in a scratch checkout. The base is chosen as the
/// patch's is; a checkpoint with no usable launch base bundles what `origin`
/// does not have. Only the branches and tags the session saved are bundled,
/// not what the seed repository has gained since. A session with no commits
/// beyond that base is refused, pointing at the patch export for its edits.
pub fn checkpoint_bundle(
    record: &SessionRecord,
    executor: &(impl CommandExecutor + Clone + Send + Sync + 'static),
) -> Result<CheckpointBundle, CheckpointExportError> {
    let checkpoint = verify_checkpoint(record, executor)?;
    if checkpoint.primary.metadata.origin_delta.is_none() {
        return stored_bundle(&checkpoint, executor);
    }
    let scratch = materialize_verified(record, executor, &checkpoint)?;
    let selected_refs: Vec<String> = scratch
        .metadata
        .origin_delta
        .as_deref()
        .map(|delta| {
            delta
                .refs
                .keys()
                .filter(|name| name.starts_with("refs/heads/") || name.starts_with("refs/tags/"))
                .cloned()
                .collect()
        })
        .unwrap_or_default();
    let git = ExecutorGit::local(executor);
    let mut base = None;
    for candidate in base_candidates(&scratch) {
        if managed_base_is_available(&git, &scratch.top_level, candidate)? {
            base = Some(candidate);
            break;
        }
    }
    let bytes = session_bundle_bytes(
        &git,
        &scratch.top_level,
        base,
        None,
        base.is_none(),
        Some(&selected_refs),
    )?;
    Ok(CheckpointBundle {
        repository: scratch.metadata.id,
        bytes,
    })
}

/// The committed bundle an older checkpoint stored for its primary repository.
fn stored_bundle(
    checkpoint: &VerifiedCheckpoint,
    executor: &(impl CommandExecutor + Sync),
) -> Result<CheckpointBundle, CheckpointExportError> {
    let primary = &checkpoint.primary;
    let refusal = || CheckpointExportError::Refused(NO_COMMITS_REFUSAL.into());
    if primary.committed_bundle_path.is_empty() {
        return Err(refusal());
    }
    let descriptor = checkpoint
        .verified
        .manifest
        .payloads
        .iter()
        .find(|payload| {
            payload.path == primary.committed_bundle_path
                && payload.role
                    == (PayloadRole::GitBundle {
                        repository_id: primary.metadata.id.clone(),
                    })
        })
        .context("the checkpoint's committed bundle payload is missing")?;
    let mut bytes = Vec::new();
    CheckpointPayloadReader::open(&checkpoint.verified.archive_path)?
        .copy_payload_unless(descriptor, &mut bytes, &|| {
            executor.cancellation_requested()
        })
        .context("read the checkpoint's committed bundle")?;
    if bytes.is_empty() {
        return Err(refusal());
    }
    Ok(CheckpointBundle {
        repository: primary.metadata.id.clone(),
        bytes,
    })
}

fn primary_repository(
    manifest: &ArchiveManifest,
) -> Result<&RepositoryManifest, CheckpointExportError> {
    manifest
        .repositories
        .iter()
        .find(|repository| repository.metadata.id == manifest.bundle.primary_repository)
        .ok_or_else(|| {
            CheckpointExportError::Failed(anyhow!(
                "the checkpoint has no repository {:?}",
                manifest.bundle.primary_repository
            ))
        })
}

/// The checkout record the resume code restores into, placed in the scratch
/// directory on this host. The session's own source repository seeds it only
/// when that repository is on this host; a path on another machine names
/// nothing here, so it is replaced by one that does not exist and the origin
/// seeds the checkout.
fn scratch_worktree(
    record: &SessionRecord,
    directory: &tempfile::TempDir,
    top_level: &std::path::Path,
    metadata: &RepositoryMetadata,
) -> ManagedWorktree {
    let recorded = record
        .managed_worktree
        .as_ref()
        .filter(|worktree| matches!(worktree.target, ManagedWorktreeTarget::Local));
    ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: recorded
            .map(|worktree| worktree.source_project_directory.clone())
            .unwrap_or_default(),
        source_repository: recorded.map_or_else(
            || directory.path().join("no-local-source"),
            |worktree| worktree.source_repository.clone(),
        ),
        worktree_root: top_level.to_path_buf(),
        branch: metadata.branch.clone().unwrap_or_default(),
        target: ManagedWorktreeTarget::Local,
        base_commit: record
            .managed_worktree
            .as_ref()
            .and_then(|worktree| worktree.base_commit.clone()),
    }
}

#[cfg(test)]
mod tests {
    use std::path::Path;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::time::Duration;

    use mj_checkpoint::archive::{
        GitCollectionSpec, GitHistoryMode, RepositorySnapshot, SystemGit,
    };
    use mj_checkpoint::snapshot::{
        CaptureConsent, CheckoutOwnership, ExclusionSource, RepositoryInput, SessionCaptureConsent,
    };
    use mj_core::targets::{CancellableProcessExecutor, CommandOutput};

    use super::*;
    use crate::controller::test_support::{
        checkpoint_archive_input, checkpoint_test_session, test_git, write_checkpoint_archive_input,
    };
    use crate::targets::ProcessExecutor;

    const SESSION: &str = "0123456789abcdef0123456789abcdef";

    struct Fixture {
        temp: tempfile::TempDir,
        origin_url: String,
        /// A clone of the origin at the launch base, standing in for the
        /// user's own checkout a managed clone is made from.
        source: PathBuf,
        /// The session's checkout, with its work in it.
        work: PathBuf,
        base: String,
    }

    fn write_file(path: &Path, bytes: &[u8]) {
        std::fs::write(path, bytes).unwrap();
    }

    /// An origin with one commit, and a session checkout holding what an
    /// agent leaves behind: one commit (when asked), and edits that are
    /// staged, unstaged, binary and not UTF-8.
    fn fixture(commit: bool) -> Fixture {
        let temp = tempfile::tempdir().unwrap();
        let origin = temp.path().join("origin.git");
        std::fs::create_dir_all(&origin).unwrap();
        test_git(&origin, &["init", "--bare", "--initial-branch=main"]);
        let origin_url = origin.to_string_lossy().into_owned();
        let source = temp.path().join("source");
        test_git(
            temp.path(),
            &[
                "clone",
                "-c",
                "core.autocrlf=false",
                &origin_url,
                source.to_str().unwrap(),
            ],
        );
        test_git(&source, &["config", "user.name", "Test"]);
        test_git(&source, &["config", "user.email", "test@example.com"]);
        write_file(&source.join("latin.txt"), b"caf\xe9\nkeep\n");
        write_file(&source.join("both.txt"), b"one\ntwo\nthree\n");
        write_file(&source.join("blob.bin"), &[0, 1, 2, 3, 255]);
        test_git(&source, &["add", "."]);
        test_git(&source, &["commit", "-m", "base"]);
        test_git(&source, &["push", "-u", "origin", "main"]);
        let base = test_git(&source, &["rev-parse", "HEAD"]);

        let work = temp.path().join("work");
        test_git(
            temp.path(),
            &[
                "clone",
                "-c",
                "core.autocrlf=false",
                &origin_url,
                work.to_str().unwrap(),
            ],
        );
        test_git(&work, &["config", "user.name", "Test"]);
        test_git(&work, &["config", "user.email", "test@example.com"]);
        test_git(&work, &["checkout", "-b", "feature/export"]);
        if commit {
            write_file(&work.join("committed.txt"), b"committed\n");
            test_git(&work, &["add", "committed.txt"]);
            test_git(&work, &["commit", "-m", "session commit"]);
        }
        write_file(&work.join("latin.txt"), b"caf\xe9 \xff au lait\nkeep\n");
        write_file(&work.join("blob.bin"), &[0, 9, 8, 7, 254, 253]);
        write_file(&work.join("both.txt"), b"ONE\ntwo\nthree\n");
        test_git(&work, &["add", "both.txt"]);
        write_file(&work.join("both.txt"), b"ONE\ntwo\nTHREE\n");
        Fixture {
            temp,
            origin_url,
            source,
            work,
            base,
        }
    }

    /// Write the checkpoint of `repository` and a stopped session that names it.
    fn stopped_session(fixture: &Fixture, repository: RepositorySnapshot) -> SessionRecord {
        stopped_session_of(fixture, vec![repository])
    }

    fn stopped_session_of(
        fixture: &Fixture,
        repositories: Vec<RepositorySnapshot>,
    ) -> SessionRecord {
        let directory = fixture.temp.path().join("checkpoints");
        std::fs::create_dir_all(&directory).unwrap();
        let input = checkpoint_archive_input(SESSION, 0, repositories, Vec::new());
        let mut record = checkpoint_test_session(SESSION);
        record.state = SessionState::Stopped;
        record.checkpoint = Some(Box::new(write_checkpoint_archive_input(
            &directory, SESSION, &input,
        )));
        record
    }

    fn origin_delta_repository(fixture: &Fixture, base_commit: &str) -> RepositorySnapshot {
        let mut snapshot = mj_checkpoint::snapshot::capture_session_snapshot(
            &SystemGit,
            &[RepositoryInput {
                id: "project".into(),
                checkout: fixture.work.clone(),
                ownership: CheckoutOwnership::Managed,
                origin_override: Some(fixture.origin_url.clone()),
                pack_path: fixture.temp.path().join("origin.pack"),
                exclusions: ExclusionSource::Origin,
                keep_dir: None,
            }],
            &SessionCaptureConsent {
                repositories: [("project".to_owned(), CaptureConsent::default())]
                    .into_iter()
                    .collect(),
            },
        )
        .unwrap()
        .repositories
        .remove("project")
        .unwrap();
        RepositorySnapshot {
            metadata: RepositoryMetadata {
                id: "project".into(),
                relative_destination: PathBuf::from("project"),
                checkout_subdirectory: None,
                origin: fixture.origin_url.clone(),
                push_urls: Vec::new(),
                remote_workspace: false,
                plain_directory: false,
                base_commit: base_commit.to_owned(),
                head_commit: snapshot.head.commit().to_owned(),
                branch: Some("feature/export".into()),
                review_refs_metadata_only: false,
                review_baseline_ref: None,
                saved_refs: Default::default(),
                stash_stack: Vec::new(),
                git_operation: None,
                origin_delta: Some(Box::new(snapshot.metadata)),
            },
            origin_delta_pack: snapshot.pack.take(),
            committed_bundle: Vec::new(),
            staged_patch: Vec::new(),
            unstaged_patch: Vec::new(),
            untracked_tar: Vec::new(),
            operation_payloads: None,
            linked_worktrees: Vec::new(),
        }
    }

    /// What a live export of the session's checkout would answer.
    fn live_patch(fixture: &Fixture, base: &str) -> Vec<u8> {
        session_diff_patch_bytes(&SystemGit, &fixture.work, Some(base), None).unwrap()
    }

    /// Apply `patch` to a fresh checkout of the base and compare the files the
    /// session changed with the session's own.
    fn assert_patch_reproduces_the_work(fixture: &Fixture, patch: &[u8], files: &[&str]) {
        let fresh = fixture.temp.path().join("fresh");
        test_git(
            fixture.temp.path(),
            &["clone", &fixture.origin_url, fresh.to_str().unwrap()],
        );
        test_git(&fresh, &["checkout", "-q", &fixture.base]);
        let patch_file = fixture.temp.path().join("export.patch");
        std::fs::write(&patch_file, patch).unwrap();
        test_git(&fresh, &["apply", "--binary", patch_file.to_str().unwrap()]);
        for file in files {
            assert_eq!(
                std::fs::read(fresh.join(file)).unwrap(),
                std::fs::read(fixture.work.join(file)).unwrap(),
                "{file}"
            );
        }
        std::fs::remove_dir_all(&fresh).unwrap();
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_stopped_session_with_edits_and_no_commits_exports_a_patch_that_applies_to_its_base() {
        let fixture = fixture(false);
        let mut record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));
        // The record names the launch base, as every managed checkout's does.
        let mut worktree = ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: fixture.source.clone(),
            source_repository: fixture.source.clone(),
            worktree_root: fixture.work.clone(),
            branch: "feature/export".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(fixture.base.clone()),
        };
        record.managed_worktree = Some(Box::new(worktree.clone()));

        let patch = checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(patch.notice, None);
        assert_eq!(patch.bytes, live_patch(&fixture, &fixture.base));
        assert!(String::from_utf8(patch.bytes.clone()).is_err());
        assert!(String::from_utf8_lossy(&patch.bytes).contains("GIT binary patch"));
        assert_patch_reproduces_the_work(
            &fixture,
            &patch.bytes,
            &["latin.txt", "both.txt", "blob.bin"],
        );

        // A source repository on another machine is not seeded from here; the
        // origin seeds the checkout and the export is the same.
        worktree.target = ManagedWorktreeTarget::Ssh {
            destination: "remote.example.test".into(),
            ssh_args: Vec::new(),
        };
        record.managed_worktree = Some(Box::new(worktree));
        let from_origin = checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(from_origin.bytes, patch.bytes);
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_stopped_session_exports_its_commits_and_edits_from_the_base_the_checkpoint_recorded() {
        let fixture = fixture(true);
        let record = stopped_session(
            &fixture,
            origin_delta_repository(&fixture, &fixture.base.clone()),
        );

        let patch = checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(patch.notice, None);
        assert_eq!(patch.bytes, live_patch(&fixture, &fixture.base));
        assert!(String::from_utf8_lossy(&patch.bytes).contains("committed.txt"));
        assert_patch_reproduces_the_work(
            &fixture,
            &patch.bytes,
            &["committed.txt", "latin.txt", "both.txt", "blob.bin"],
        );
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_checkpoint_with_no_recorded_base_exports_edits_from_its_saved_head_and_says_so() {
        let fixture = fixture(true);
        // An archive written before the base was recorded, for a session whose
        // record names none either.
        let record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));

        let patch = checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(patch.bytes, live_patch(&fixture, "HEAD"));
        let patch_text = String::from_utf8_lossy(&patch.bytes);
        assert!(patch_text.contains("latin.txt"));
        assert!(!patch_text.contains("committed.txt"));
        let notice = patch.notice.expect("a patch from the saved HEAD says so");
        assert!(notice.contains("records no launch base"), "{notice}");
        let head = test_git(&fixture.work, &["rev-parse", "HEAD"]);
        assert!(notice.contains(&format!("saved HEAD {head}")), "{notice}");
        assert!(
            notice.contains("unpushed commits are in `mj export --kind bundle`"),
            "{notice}"
        );
        assert!(notice.contains("already pushed are on origin"), "{notice}");
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_stopped_session_with_a_legacy_checkpoint_exports_its_patch() {
        let fixture = fixture(true);
        let mut repository = mj_checkpoint::archive::collect_git_snapshot(
            &SystemGit,
            &fixture.work,
            &GitCollectionSpec {
                id: "project".into(),
                relative_destination: "project".into(),
                history: GitHistoryMode::DeltaFrom(fixture.base.clone()),
                origin_override: None,
            },
        )
        .unwrap();
        repository.metadata.base_commit = fixture.base.clone();
        let record = stopped_session(&fixture, repository);

        let patch = checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(patch.notice, None);
        assert_eq!(patch.bytes, live_patch(&fixture, &fixture.base));
        assert_patch_reproduces_the_work(
            &fixture,
            &patch.bytes,
            &["committed.txt", "latin.txt", "both.txt", "blob.bin"],
        );
    }

    /// Records every command and cancels the operation once a Git clone has
    /// run, as a client leaving or a daemon handoff would mid-export.
    #[derive(Clone)]
    struct CancelAfterClone {
        inner: CancellableProcessExecutor,
        cancel_after_clone: bool,
        commands: Arc<std::sync::Mutex<Vec<String>>>,
    }

    impl CancelAfterClone {
        fn new(cancelled: bool, cancel_after_clone: bool) -> Self {
            Self {
                inner: CancellableProcessExecutor::new(Arc::new(AtomicBool::new(cancelled))),
                cancel_after_clone,
                commands: Arc::default(),
            }
        }

        fn ran(&self, word: &str) -> bool {
            self.commands
                .lock()
                .unwrap()
                .iter()
                .any(|command| command.split(' ').any(|part| part == word))
        }
    }

    impl CommandExecutor for CancelAfterClone {
        fn execute(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<CommandOutput> {
            self.commands.lock().unwrap().push(format!(
                "{} {}",
                command.program,
                command.args.join(" ")
            ));
            let output = CommandExecutor::execute(&self.inner, command);
            if self.cancel_after_clone && command.args.iter().any(|argument| argument == "clone") {
                self.inner
                    .cancellation_flag()
                    .store(true, Ordering::Release);
            }
            output
        }

        fn cancellation_requested(&self) -> bool {
            self.inner.cancellation_requested()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.inner.cancellation_requested_without_deadline()
        }

        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            self.inner.pause_deadline()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<CommandOutput> {
            self.inner.execute_without_deadline(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<CommandOutput> {
            self.inner
                .execute_with_stdin_without_deadline(command, input)
        }
    }

    // Hard-won: review of d2a0f9806: only the clone ran through the cancellable
    // executor, so archive verification, restore and diff ran on after a disconnect.
    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_cancelled_export_stops_before_it_restores_or_reads_the_work() {
        let fixture = fixture(true);
        let record = stopped_session(
            &fixture,
            origin_delta_repository(&fixture, &fixture.base.clone()),
        );

        // Cancelled before it starts: the archive is not even verified, so no
        // command runs.
        let executor = CancelAfterClone::new(true, false);
        let error = checkpoint_patch(&record, &executor).unwrap_err();
        let CheckpointExportError::Failed(error) = error else {
            panic!("a cancelled export is a failure, not a refusal");
        };
        assert!(
            mj_checkpoint::archive::archive_verification_cancelled(&error),
            "{error:#}"
        );
        assert!(executor.commands.lock().unwrap().is_empty());

        // Cancelled once the checkout is cloned: restore and diff never run.
        let executor = CancelAfterClone::new(false, true);
        let started = std::time::Instant::now();
        assert!(matches!(
            checkpoint_patch(&record, &executor),
            Err(CheckpointExportError::Failed(_))
        ));
        assert!(executor.ran("clone"));
        assert!(
            !executor.ran("diff"),
            "{:?}",
            executor.commands.lock().unwrap()
        );
        assert!(started.elapsed() < Duration::from_secs(30));

        let executor = CancelAfterClone::new(false, true);
        assert!(matches!(
            checkpoint_bundle(&record, &executor),
            Err(CheckpointExportError::Failed(_))
        ));
        assert!(!executor.ran("bundle"));
    }

    // Hard-won: review of d2a0f9806: the scratch restore appended `/.mj/clones/`
    // to the user's own `.git/info/exclude`.
    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn an_export_leaves_the_source_repositorys_exclude_file_alone() {
        let fixture = fixture(false);
        let mut record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));
        record.managed_worktree = Some(Box::new(ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: fixture.source.clone(),
            source_repository: fixture.source.clone(),
            worktree_root: fixture.work.clone(),
            branch: "feature/export".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(fixture.base.clone()),
        }));
        let exclude = fixture.source.join(".git/info/exclude");
        let before = std::fs::read(&exclude).unwrap();
        // A write would fail outright, not just change the file.
        let mut permissions = std::fs::metadata(&exclude).unwrap().permissions();
        permissions.set_readonly(true);
        std::fs::set_permissions(&exclude, permissions).unwrap();

        checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(std::fs::read(&exclude).unwrap(), before);
    }

    // Hard-won: review of d2a0f9806: export ran Git in the recorded checkout
    // subdirectory, which a restore does not create when it holds nothing tracked.
    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn an_export_works_when_the_sessions_subdirectory_was_not_restored() {
        let fixture = fixture(true);
        let mut repository = origin_delta_repository(&fixture, &fixture.base.clone());
        repository.metadata.checkout_subdirectory = Some(PathBuf::from("ignored-or-empty"));
        let record = stopped_session(&fixture, repository);

        let scratch = materialize_scratch_checkout(&record, &ProcessExecutor).unwrap();
        assert!(!scratch.top_level.join("ignored-or-empty").exists());
        drop(scratch);

        let patch = checkpoint_patch(&record, &ProcessExecutor).unwrap();
        assert_eq!(patch.bytes, live_patch(&fixture, &fixture.base));
        assert!(
            !checkpoint_bundle(&record, &ProcessExecutor)
                .unwrap()
                .bytes
                .is_empty()
        );
    }

    /// Fetch `bundle` into a clone of the base, and return the commits it
    /// brought beyond the base, newest first, plus the session's saved heads.
    fn import_bundle(fixture: &Fixture, bundle: &[u8]) -> (Vec<String>, String) {
        assert!(bundle.starts_with(b"# v"), "a native Git bundle");
        let file = fixture.temp.path().join("export.bundle");
        std::fs::write(&file, bundle).unwrap();
        let fresh = fixture.temp.path().join("fresh-bundle");
        let _ = std::fs::remove_dir_all(&fresh);
        test_git(
            fixture.temp.path(),
            &[
                "clone",
                fixture.source.to_str().unwrap(),
                fresh.to_str().unwrap(),
            ],
        );
        test_git(&fresh, &["bundle", "verify", file.to_str().unwrap()]);
        test_git(
            &fresh,
            &[
                "fetch",
                "-q",
                file.to_str().unwrap(),
                "HEAD:refs/heads/imported",
            ],
        );
        let commits = test_git(
            &fresh,
            &["rev-list", "imported", &format!("^{}", fixture.base)],
        )
        .lines()
        .map(str::to_owned)
        .collect();
        let heads = test_git(&fresh, &["bundle", "list-heads", file.to_str().unwrap()]);
        (commits, heads)
    }

    #[test]
    fn mirror_only_checkpoint_exports_a_fetchable_git_bundle() {
        use crate::controller::test_support::{IsolatedTest, test_name};
        use mj_core::relay::{GitCapture, SyncType};
        use sha2::{Digest, Sha256};
        const CHILD: &str = "MJ_MIRROR_BUNDLE_TEST_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let dir = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_only_checkpoint_exports_a_fetchable_git_bundle",
            ))
            .env(CHILD, "1")
            .isolated_store(dir.path())
            .run();
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let fixture = fixture(true);
        let mut record = checkpoint_test_session(SESSION);
        record.state = SessionState::Stopped;
        record.project_directory = Some(fixture.source.clone());
        let mut state = mj_core::state::State::default();
        state.sessions.insert(record.id.clone(), record.clone());
        state
            .environment_owners
            .insert(record.id.clone(), record.id.clone());
        crate::database::save_state(&state).unwrap();
        let mut config = mj_core::config::Config::default();
        let mut bundle = crate::controller::test_support::local_bundle(&fixture.source);
        let mut second = bundle.repositories[0].clone();
        second.id = "second".into();
        second.destination = "second".into();
        bundle.repositories.push(second);
        config.bundles.insert(record.bundle_id.clone(), bundle);
        let controller = crate::controller::Controller { state, config };
        let dir = mj_core::config::DataLayout::current().session_mirror_build_dir(SESSION, "build");
        std::fs::create_dir_all(&dir).unwrap();
        let snapshot = mj_checkpoint::snapshot::capture_live_workspace_snapshot(
            &SystemGit,
            &fixture.work,
            &dir.join("pack"),
            None,
            None,
        )
        .unwrap();
        if let Some(pack) = &snapshot.pack {
            std::fs::copy(pack, dir.join("pack")).unwrap();
        }
        std::fs::write(
            dir.join("metadata"),
            serde_json::to_vec(&snapshot.metadata).unwrap(),
        )
        .unwrap();
        std::fs::write(dir.join("checkout"), br#"{"checkout_subdirectory":null}"#).unwrap();
        let mut files = Vec::new();
        for (name, storage) in [
            ("git/project/metadata.json", "metadata"),
            ("git/project/checkout.json", "checkout"),
            ("git/project/pack", "pack"),
        ] {
            if !dir.join(storage).exists() {
                continue;
            }
            let bytes = std::fs::read(dir.join(storage)).unwrap();
            files.push(mj_checkpoint::mirror::ManifestFile {
                path: name.into(),
                sync_type: SyncType::WholeFile,
                inode: None,
                storage: format!("build/{storage}").into(),
                len: bytes.len() as u64,
                sha256: Some(mj_core::hex::lower_hex(Sha256::digest(&bytes))),
                chunk_hashes: vec![],
                tail_sha256: None,
                page_size: None,
                page_hashes: vec![],
                patches: vec![],
            });
        }
        // The secondary repository was only half captured. Its orphan part must
        // not reach archive synthesis, while the primary remains restorable.
        let mut orphan = files[0].clone();
        orphan.path = "git/second/metadata.json".into();
        files.push(orphan);
        let fields = mj_core::relay::SyncWorkerFields {
            ordinal: 0,
            assessment_state: None,
            notification_stack: None,
            mailbox: mj_core::relay::CheckpointMailboxRead {
                mailbox: Default::default(),
                wake_prompts: Default::default(),
            },
            native_use_evidence: None,
            pending_prompt_context: None,
        };
        let fields = serde_json::to_vec(&fields).unwrap();
        std::fs::write(dir.join("fields"), &fields).unwrap();
        files.push(mj_checkpoint::mirror::ManifestFile {
            path: "fields.json".into(),
            sync_type: SyncType::WholeFile,
            inode: None,
            storage: "build/fields".into(),
            len: fields.len() as u64,
            sha256: Some(mj_core::hex::lower_hex(Sha256::digest(&fields))),
            chunk_hashes: vec![],
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        });
        crate::database::save_materialized_session(&mj_core::state::MaterializedSession::empty(
            SESSION,
        ))
        .unwrap();
        let manifest = mj_checkpoint::mirror::Manifest {
            files,
            repositories_covered: vec!["project".into()],
            primary_repository: Some("project".into()),
            worker_fields_ordinal: 0,
            trigger: "test".into(),
            git: GitCapture::Captured,
            git_ordinal: None,
            git_ordinals: Default::default(),
            retained_checkouts: Default::default(),
            git_capture_times: None,
            history_only: false,
            git_notices: vec![],
        };
        crate::database::publish_generation(
            SESSION,
            1,
            0,
            "build",
            &serde_json::to_string(&manifest).unwrap(),
            false,
        )
        .unwrap();
        let selected = crate::controller::resume::select_restore_source(
            &record,
            &controller.config,
            crate::controller::resume::RestoreScope::FullRestore,
            None,
        )
        .unwrap();
        assert!(matches!(
            selected.source,
            crate::controller::resume::RestoreSource::Mirror(_)
        ));
        assert_eq!(selected.missing_repositories, ["second"]);
        let gate = mj_core::recovery_gate::RecoveryGate::default();
        let slot = gate.project_memory_sync_slot(SESSION);
        let runtime = tokio::runtime::Runtime::new().unwrap();
        let guard = runtime.block_on(slot.checkpoint());
        let prepared = controller
            .prepare_mirror_archive(&record, &selected, false, None, &guard)
            .unwrap();
        let workspace = fixture.temp.path().join("partial-restore");
        std::fs::create_dir(&workspace).unwrap();
        let checkout = workspace.join("source");
        test_git(
            &workspace,
            &[
                "clone",
                "-c",
                "core.autocrlf=false",
                &fixture.origin_url,
                checkout.to_str().unwrap(),
            ],
        );
        mj_checkpoint::checkpoint::restore_repositories(
            &prepared.archive.path,
            &workspace,
            &SystemGit,
        )
        .unwrap();
        assert_eq!(
            test_git(&checkout, &["rev-parse", "HEAD"]),
            test_git(&fixture.work, &["rev-parse", "HEAD"])
        );
        assert_eq!(
            std::fs::read(checkout.join("latin.txt")).unwrap(),
            std::fs::read(fixture.work.join("latin.txt")).unwrap()
        );
        // Export only consumes Git and must tolerate corrupt worker fields.
        std::fs::write(dir.join("fields"), b"corrupt").unwrap();
        let (record, _archive) = controller.checkpoint_for_export(&record, &guard).unwrap();
        drop(guard);
        let bundle = checkpoint_bundle(&record, &ProcessExecutor).unwrap();
        let (commits, _) = import_bundle(&fixture, &bundle.bytes);
        assert!(commits.contains(&test_git(&fixture.work, &["rev-parse", "HEAD"])));
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_stopped_session_exports_a_bundle_of_its_commits_without_its_stash_or_edits() {
        let fixture = fixture(true);
        // One commit is already on origin, a second is not, a stash holds one
        // edit, and the rest stay as uncommitted edits.
        test_git(&fixture.work, &["push", "-q", "origin", "HEAD:main"]);
        write_file(&fixture.work.join("second.txt"), b"second\n");
        test_git(&fixture.work, &["add", "second.txt"]);
        test_git(&fixture.work, &["commit", "-q", "-m", "unpushed"]);
        test_git(&fixture.work, &["stash", "push", "-q", "--", "latin.txt"]);
        let stash = test_git(&fixture.work, &["rev-parse", "refs/stash"]);
        let head = test_git(&fixture.work, &["rev-parse", "HEAD"]);
        let mut worktree_record = stopped_session(
            &fixture,
            origin_delta_repository(&fixture, &fixture.base.clone()),
        );
        worktree_record.managed_worktree = None;

        let bundle = checkpoint_bundle(&worktree_record, &ProcessExecutor).unwrap();
        assert_eq!(bundle.repository, "project");
        let (commits, heads) = import_bundle(&fixture, &bundle.bytes);
        assert_eq!(commits.len(), 2, "pushed and unpushed commits: {commits:?}");
        assert_eq!(commits[0], head);
        assert!(!heads.contains("refs/stash"), "{heads}");
        assert!(!bundle.bytes.is_empty());
        let fresh = fixture.temp.path().join("fresh-bundle");
        let missing = std::process::Command::new("git")
            .current_dir(&fresh)
            .args(["cat-file", "-e", &stash])
            .status()
            .unwrap();
        assert!(!missing.success(), "the stash commit is not in the bundle");
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_stopped_session_with_only_edits_is_refused_a_bundle_and_pointed_at_the_patch() {
        // #1674: the commit-free session whose bundle export used to fail.
        let fixture = fixture(false);
        let mut record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));
        record.managed_worktree = Some(Box::new(ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: fixture.source.clone(),
            source_repository: fixture.source.clone(),
            worktree_root: fixture.work.clone(),
            branch: "feature/export".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(fixture.base.clone()),
        }));
        let Err(CheckpointExportError::Refused(reason)) =
            checkpoint_bundle(&record, &ProcessExecutor)
        else {
            panic!("a session without commits has no bundle");
        };
        assert!(
            reason.contains("no commits beyond the session base"),
            "{reason}"
        );
        assert!(reason.contains("mj export --kind patch"), "{reason}");

        // The same checkpoint with no recorded base is compared with origin.
        record.managed_worktree = None;
        let Err(CheckpointExportError::Refused(reason)) =
            checkpoint_bundle(&record, &ProcessExecutor)
        else {
            panic!("a session without commits has no bundle");
        };
        assert!(reason.contains("no commits beyond origin"), "{reason}");
        assert!(reason.contains("mj export --kind patch"), "{reason}");
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn an_older_checkpoint_with_no_base_bundles_the_commits_origin_lacks() {
        let fixture = fixture(true);
        let record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));
        let head = test_git(&fixture.work, &["rev-parse", "HEAD"]);

        let bundle = checkpoint_bundle(&record, &ProcessExecutor).unwrap();
        let (commits, _) = import_bundle(&fixture, &bundle.bytes);
        assert_eq!(commits, [head]);
    }

    /// For a test that already has a `fixture` binding in scope.
    fn fixture_without_commit() -> Fixture {
        fixture(false)
    }

    fn legacy_repository(fixture: &Fixture, id: &str) -> RepositorySnapshot {
        let mut repository = mj_checkpoint::archive::collect_git_snapshot(
            &SystemGit,
            &fixture.work,
            &GitCollectionSpec {
                id: id.into(),
                relative_destination: id.into(),
                history: GitHistoryMode::DeltaFrom(fixture.base.clone()),
                origin_override: None,
            },
        )
        .unwrap();
        repository.metadata.base_commit = fixture.base.clone();
        repository
    }

    // Hard-won: review of b5c722d: a legacy checkpoint's bundle was rebuilt
    // through a scratch checkout, which needs origin and refuses several repositories.
    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_legacy_checkpoint_exports_its_stored_bundle_without_origin_or_a_checkout() {
        let fixture = fixture(true);
        let record = stopped_session_of(
            &fixture,
            vec![
                legacy_repository(&fixture, "project"),
                legacy_repository(&fixture, "other"),
            ],
        );
        let head = test_git(&fixture.work, &["rev-parse", "HEAD"]);
        // The origin is gone, and the checkpoint holds two repositories.
        std::fs::remove_dir_all(fixture.temp.path().join("origin.git")).unwrap();

        let bundle = checkpoint_bundle(&record, &ProcessExecutor).unwrap();
        assert_eq!(bundle.repository, "project");
        let (commits, _) = import_bundle(&fixture, &bundle.bytes);
        assert_eq!(commits, [head]);
        // The patch still needs a checkout it cannot rebuild from two repositories.
        assert!(matches!(
            checkpoint_patch(&record, &ProcessExecutor),
            Err(CheckpointExportError::Refused(_))
        ));

        // A legacy checkpoint with no commits is refused, not served empty.
        let fixture = fixture_without_commit();
        let record = stopped_session(&fixture, legacy_repository(&fixture, "project"));
        let Err(CheckpointExportError::Refused(reason)) =
            checkpoint_bundle(&record, &ProcessExecutor)
        else {
            panic!("a checkpoint without commits has no bundle");
        };
        assert!(reason.contains("mj export --kind patch"), "{reason}");
    }

    /// Commit and tag on the seed repository and on origin after the session
    /// was checkpointed, as other work on the default branch does.
    fn seed_gains_a_commit_and_tag(fixture: &Fixture) {
        write_file(&fixture.source.join("later.txt"), b"later\n");
        test_git(&fixture.source, &["add", "later.txt"]);
        test_git(&fixture.source, &["commit", "-q", "-m", "later"]);
        test_git(&fixture.source, &["tag", "post-suspend"]);
        test_git(
            &fixture.source,
            &["push", "-q", "origin", "main", "post-suspend"],
        );
    }

    fn managed_record(fixture: &Fixture, record: &mut SessionRecord) {
        record.managed_worktree = Some(Box::new(ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: fixture.source.clone(),
            source_repository: fixture.source.clone(),
            worktree_root: fixture.work.clone(),
            branch: "feature/export".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(fixture.base.clone()),
        }));
    }

    // Bundling every branch and tag of the seeded scratch checkout would export
    // what origin gained after the session stopped.
    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_bundle_holds_only_the_refs_the_session_saved_not_what_its_seed_gained() {
        let fixture = fixture(true);
        let mut record = stopped_session(
            &fixture,
            origin_delta_repository(&fixture, &fixture.base.clone()),
        );
        let head = test_git(&fixture.work, &["rev-parse", "HEAD"]);
        seed_gains_a_commit_and_tag(&fixture);

        // Seeded from the session's source repository, then from origin alone.
        for with_source in [true, false] {
            if with_source {
                managed_record(&fixture, &mut record);
            } else {
                record.managed_worktree = None;
            }
            let bundle = checkpoint_bundle(&record, &ProcessExecutor).unwrap();
            let (commits, heads) = import_bundle(&fixture, &bundle.bytes);
            assert_eq!(
                commits,
                std::slice::from_ref(&head),
                "seeded from source: {with_source}"
            );
            assert!(!heads.contains("post-suspend"), "{heads}");
            assert!(heads.contains("refs/heads/feature/export"), "{heads}");
            assert!(!heads.contains("refs/heads/main"), "{heads}");
        }
    }

    // A tag the seed gained after suspend must not make a session with no
    // commits of its own look like it has a bundle to export.
    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn a_session_with_no_commits_is_refused_a_bundle_even_when_its_seed_gained_a_tag() {
        let fixture = fixture(false);
        let mut record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));
        managed_record(&fixture, &mut record);
        seed_gains_a_commit_and_tag(&fixture);

        let Err(CheckpointExportError::Refused(reason)) =
            checkpoint_bundle(&record, &ProcessExecutor)
        else {
            panic!("a session without commits has no bundle");
        };
        assert!(reason.contains("mj export --kind patch"), "{reason}");
    }

    #[test]
    fn a_checkpoint_that_cannot_be_rebuilt_is_refused_with_a_way_forward() {
        let fixture = fixture(false);
        let mut record = stopped_session(&fixture, origin_delta_repository(&fixture, ""));
        let refusal = |record: &SessionRecord| match checkpoint_patch(record, &ProcessExecutor) {
            Err(CheckpointExportError::Refused(reason)) => reason,
            other => panic!("expected a refusal, got {other:?}"),
        };

        // A raw checkout with no origin stayed in place on its target.
        let mut originless = origin_delta_repository(&fixture, "");
        originless.metadata.origin.clear();
        originless.origin_delta_pack = None;
        originless
            .metadata
            .origin_delta
            .as_mut()
            .unwrap()
            .origin_url = None;
        let originless_record = stopped_session(&fixture, originless);
        let reason = refusal(&originless_record);
        assert!(reason.contains("stayed in place"), "{reason}");
        assert!(!reason.contains("bundle"), "{reason}");

        // A suspend without a checkpoint leaves nothing to read.
        record.checkpoint = None;
        let reason = refusal(&record);
        assert!(reason.contains("no checkpoint"), "{reason}");
    }
}
