//! Publication evidence for a verified clone checkpoint.

use mj_core::targets::SshTrafficClass;
use std::collections::{BTreeMap, BTreeSet};

use anyhow::{Context, Result, ensure};
use mj_core::archive::ArchiveManifest;
use mj_core::state::{
    CheckpointMetadata, ManagedCheckoutKind, ManagedWorktree, PublicationAssessment,
    PublicationState, SessionRecord,
};

use crate::targets::{CancellableProcessExecutor, CommandExecutor};

use super::worktree::{managed_git_command, managed_network_git_command};

/// The assessors below read the legacy capture fields, which an OriginDelta
/// archive leaves empty. Judging one by them could call unpushed edits or
/// stashes published and let archival delete their only copy.
fn require_legacy_capture(manifest: &ArchiveManifest) -> Result<()> {
    ensure!(
        manifest
            .repositories
            .iter()
            .all(|repository| repository.metadata.origin_delta.is_none()),
        "new-format publication assessment is not implemented yet"
    );
    Ok(())
}

pub fn refresh_stopped_clone_publication_for_worktree(
    session: &SessionRecord,
    checkout: &ManagedWorktree,
) -> Option<PublicationAssessment> {
    if checkout.kind != ManagedCheckoutKind::Clone
        || session.state != mj_core::state::SessionState::Stopped
    {
        return None;
    }
    let checkpoint = session.checkpoint.as_ref()?;
    if session.publication.as_ref().is_some_and(|evidence| {
        evidence.checkpoint_sha256 == checkpoint.sha256
            && (evidence.state == PublicationState::Published || evidence.dirty || evidence.stashed)
    }) {
        return None;
    }
    let mut result = PublicationAssessment {
        checkpoint_sha256: checkpoint.sha256.clone(),
        state: PublicationState::Unknown,
        dirty: false,
        stashed: false,
        saved_commits: Vec::new(),
        destinations: Vec::new(),
        checked_at: chrono::Utc::now().to_rfc3339(),
        reason: None,
    };
    if let Err(error) = refresh_stopped_clone_publication_inner(checkout, checkpoint, &mut result) {
        result.state = PublicationState::Unknown;
        result.reason = Some(format!("{error:#}"));
    }
    Some(result)
}

fn refresh_stopped_clone_publication_inner(
    checkout: &ManagedWorktree,
    checkpoint: &CheckpointMetadata,
    result: &mut PublicationAssessment,
) -> Result<()> {
    let verified = mj_checkpoint::archive::verify_archive_streaming(&checkpoint.archive_path)
        .context("verify retained recovery archive")?;
    ensure!(
        verified.archive_sha256 == checkpoint.sha256,
        "recovery archive digest changed"
    );
    let manifest = verified.manifest;
    require_legacy_capture(&manifest)?;
    let [repository] = manifest.repositories.as_slice() else {
        anyhow::bail!("clone checkpoint does not contain exactly one repository");
    };
    let meta = &repository.metadata;
    result.dirty = checkpoint_has_file_changes(&manifest, repository);
    result.stashed = !meta.stash_stack.is_empty();
    result.saved_commits = meta
        .work_refs()
        .map(|(_, oid)| oid)
        .chain(std::iter::once(&meta.head_commit))
        .cloned()
        .collect::<BTreeSet<_>>()
        .into_iter()
        .collect();
    result.destinations = if meta.push_urls.is_empty() {
        (!meta.origin.is_empty())
            .then_some(meta.origin.clone())
            .into_iter()
            .collect()
    } else {
        meta.push_urls.clone()
    };
    if result.dirty || result.stashed {
        result.state = PublicationState::Unpublished;
        result.reason = Some("checkpoint contains uncommitted files or a stash".into());
        return Ok(());
    }
    if meta.origin.is_empty() || meta.push_urls.iter().any(|url| url != &meta.origin) {
        result.reason = Some("push destination cannot be verified from the source remote".into());
        return Ok(());
    }
    let bounded = CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(15));
    let source = &checkout.source_repository;
    let configured = bounded.execute(&managed_git_command(
        SshTrafficClass::Control,
        &checkout.target,
        source,
        ["config", "--get", "remote.origin.url"],
        "verify source remote identity",
    ))?;
    ensure!(configured.status == 0, "source origin is unavailable");
    let current_url = mj_checkpoint::archive::redact_origin_credentials(
        String::from_utf8(configured.stdout)?.trim(),
    )?;
    ensure!(
        current_url == meta.origin,
        "source origin changed since checkpoint"
    );
    let remote = bounded.execute(&managed_network_git_command(
        SshTrafficClass::Control,
        &checkout.target,
        source,
        [
            "ls-remote",
            "origin",
            "refs/heads/*",
            "refs/tags/*",
            "refs/notes/*",
        ],
        "refresh published Git refs",
    ))?;
    ensure!(
        remote.status == 0,
        "refresh published Git refs failed: {}",
        String::from_utf8_lossy(&remote.stderr).trim()
    );
    let remote_refs = String::from_utf8(remote.stdout)?
        .lines()
        .filter_map(|line| line.split_once('\t'))
        .filter(|(_, name)| !name.ends_with("^{}"))
        .map(|(oid, name)| (name.to_owned(), oid.to_owned()))
        .collect::<BTreeMap<_, _>>();
    for (name, oid) in meta.work_refs() {
        if remote_refs.get(name) != Some(oid) {
            result.reason = Some(format!(
                "{name} is not an exact remote ref; ancestry is unverified"
            ));
            return Ok(());
        }
    }
    if !remote_refs
        .iter()
        .any(|(name, oid)| name.starts_with("refs/heads/") && oid == &meta.head_commit)
    {
        result.reason = Some("saved HEAD is not an exact remote branch tip".into());
        return Ok(());
    }
    result.state = PublicationState::Published;
    result.reason = Some("all saved refs match the push remote".into());
    Ok(())
}

fn checkpoint_has_file_changes(
    manifest: &ArchiveManifest,
    repository: &mj_core::archive::RepositoryManifest,
) -> bool {
    // An unfinished merge, rebase or other operation exists only in the
    // archive, even when both patches are empty.
    repository.metadata.git_operation.is_some()
        // A linked worktree's detached HEAD and dirty files exist only in the
        // archive as well, and so does an operation it was in the middle of.
        || repository.linked_worktrees.iter().any(|worktree| {
            worktree.metadata.branch.is_none()
                || worktree.metadata.git_operation.is_some()
                || manifest.payloads.iter().any(|payload| {
                    (payload.path == worktree.untracked_tar_path && payload.size > 1024)
                        || ((payload.path == worktree.staged_patch_path
                            || payload.path == worktree.unstaged_patch_path)
                            && payload.size > 0)
                })
        })
        || manifest.payloads.iter().any(|payload| {
            if payload.path == repository.untracked_tar_path {
                // An empty tar contains two zero blocks.
                payload.size > 1024
            } else {
                (payload.path == repository.staged_patch_path
                    || payload.path == repository.unstaged_patch_path)
                    && payload.size > 0
            }
        })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::controller::test_support::{
        checkpoint_archive_input, committed_repository, raw_session_on, test_git,
        write_checkpoint_archive_input,
    };
    use crate::controller::worktree::{PrimaryCheckoutRequirement, create_managed_worktree};
    use crate::targets::ProcessExecutor;
    use mj_checkpoint::archive::{
        GitCollectionSpec, GitHistoryMode, SystemGit, collect_git_snapshot,
    };
    use mj_core::state::{ManagedCheckoutKind, ManagedWorktreeTarget};
    use std::process::Command;

    // Hard-won: plan review of d8b2a19: legacy publication reader judged OriginDelta archives by empty legacy fields
    #[test]
    fn stopped_origin_delta_with_staged_changes_stays_unknown_at_a_published_head() {
        use mj_checkpoint::archive::collect_git_metadata_snapshot;
        use mj_checkpoint::snapshot::{
            CaptureConsent, CheckoutOwnership, OperationConsent, UntrackedConsent,
            capture_workspace_snapshot,
        };

        let source = committed_repository();
        let remote = tempfile::tempdir().unwrap();
        let archive_dir = tempfile::tempdir().unwrap();
        let origin = remote.path().to_str().unwrap();
        test_git(source.path(), &["clone", "--bare", ".", origin]);
        test_git(source.path(), &["remote", "add", "origin", origin]);
        let base = test_git(source.path(), &["rev-parse", "HEAD"]);
        let advertised = test_git(source.path(), &["ls-remote", "origin", "refs/heads/*"]);
        assert!(advertised.lines().any(|line| line.starts_with(&base)));
        let id = "0123456789abcdef0123456789abcdef";
        let checkout = ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: source.path().to_path_buf(),
            source_repository: source.path().to_path_buf(),
            worktree_root: source.path().join(".mj/clones").join(id),
            branch: "master".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(base),
        };
        let mut repository = collect_git_metadata_snapshot(
            &SystemGit,
            source.path(),
            &GitCollectionSpec {
                id: "project".into(),
                relative_destination: "project".into(),
                history: GitHistoryMode::NoBundle,
                origin_override: None,
            },
        )
        .unwrap();
        std::fs::write(source.path().join("nested/file.txt"), "staged draft\n").unwrap();
        test_git(source.path(), &["add", "nested/file.txt"]);
        let snapshot = capture_workspace_snapshot(
            &SystemGit,
            source.path(),
            &CheckoutOwnership::Managed,
            &archive_dir.path().join("origin-delta.pack"),
            &CaptureConsent {
                move_keep: None,
                untracked: UntrackedConsent::None,
                operations: OperationConsent::None,
            },
            None,
        )
        .unwrap();
        assert!(snapshot.working_state.is_some());
        repository.metadata.base_commit.clear();
        repository.metadata.saved_refs.clear();
        repository.metadata.origin_delta = Some(Box::new(snapshot.metadata));
        repository.origin_delta_pack = snapshot.pack;
        let input = checkpoint_archive_input(id, 0, vec![repository], Vec::new());
        let checkpoint = write_checkpoint_archive_input(archive_dir.path(), id, &input);
        let mut session = raw_session_on("localhost", checkout.worktree_root.to_str().unwrap());
        session.managed_worktree = Some(Box::new(checkout.clone()));
        session.checkpoint = Some(Box::new(checkpoint.clone()));
        let refreshed =
            refresh_stopped_clone_publication_for_worktree(&session, &checkout).unwrap();
        assert_eq!(refreshed.state, PublicationState::Unknown);
        assert_eq!(
            refreshed.reason.as_deref(),
            Some("new-format publication assessment is not implemented yet")
        );
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
    )]
    fn retained_clone_publication_rechecks_remote_and_uncommitted_files() {
        let source = committed_repository();
        let remote = tempfile::tempdir().unwrap();
        let archive_dir = tempfile::tempdir().unwrap();
        let init = Command::new("git")
            .arg("-C")
            .arg(remote.path())
            .args(["init", "--bare", "--initial-branch=master"])
            .output()
            .unwrap();
        assert!(init.status.success());
        test_git(
            source.path(),
            &["remote", "add", "origin", remote.path().to_str().unwrap()],
        );
        test_git(source.path(), &["push", "-u", "origin", "master"]);
        let id = "0123456789abcdef0123456789abcdef";
        let base = test_git(source.path(), &["rev-parse", "HEAD"]);
        let checkout = mj_core::state::ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: source.path().to_path_buf(),
            source_repository: source.path().to_path_buf(),
            worktree_root: source.path().join(".mj/clones").join(id),
            branch: "master".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(base.clone()),
        };
        create_managed_worktree(
            &ProcessExecutor,
            &checkout,
            None,
            PrimaryCheckoutRequirement::Any,
        )
        .unwrap();
        let mut session = raw_session_on("localhost", checkout.worktree_root.to_str().unwrap());
        session.managed_worktree = Some(Box::new(checkout.clone()));
        let assess = || {
            let snapshot = collect_git_snapshot(
                &SystemGit,
                &checkout.worktree_root,
                &GitCollectionSpec {
                    id: "project".into(),
                    relative_destination: "project".into(),
                    history: GitHistoryMode::CloneFrom(base.clone()),
                    origin_override: None,
                },
            )
            .unwrap();
            let input = checkpoint_archive_input(id, 0, vec![snapshot], Vec::new());
            let checkpoint = write_checkpoint_archive_input(archive_dir.path(), id, &input);
            let mut retained = session.clone();
            retained.state = mj_core::state::SessionState::Stopped;
            retained.checkpoint = Some(Box::new(checkpoint));
            refresh_stopped_clone_publication_for_worktree(&retained, &checkout).unwrap()
        };
        assert_eq!(assess().state, PublicationState::Published);
        std::fs::write(checkout.worktree_root.join("nested/file.txt"), "new work\n").unwrap();
        test_git(&checkout.worktree_root, &["commit", "-am", "new work"]);
        assert_eq!(assess().state, PublicationState::Unknown);
        test_git(&checkout.worktree_root, &["push"]);
        assert_eq!(assess().state, PublicationState::Published);
        let separate_push = tempfile::tempdir().unwrap();
        let init = std::process::Command::new("git")
            .arg("-C")
            .arg(separate_push.path())
            .args(["init", "--bare", "--initial-branch=master"])
            .output()
            .unwrap();
        assert!(init.status.success());
        test_git(
            &checkout.worktree_root,
            &[
                "config",
                "remote.origin.pushurl",
                separate_push.path().to_str().unwrap(),
            ],
        );
        assert_eq!(assess().state, PublicationState::Unknown);
        test_git(&checkout.worktree_root, &["push"]);
        assert_eq!(assess().state, PublicationState::Unknown);
        std::fs::write(checkout.worktree_root.join("new-untracked.txt"), "draft\n").unwrap();
        let dirty = assess();
        assert_eq!(dirty.state, PublicationState::Unpublished);
        assert!(dirty.dirty);
        test_git(
            &checkout.worktree_root,
            &["stash", "push", "--include-untracked", "-m", "draft"],
        );
        let stashed = assess();
        assert_eq!(stashed.state, PublicationState::Unpublished);
        assert!(stashed.stashed);
    }
}
