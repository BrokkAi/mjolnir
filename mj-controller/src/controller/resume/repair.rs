//! Resume never restores an archive over a retained environment.
use super::*;
use crate::controller::move_session::InPlaceMoveReconciliation;
use crate::controller::worker_binary::{WorkerInstall, prepare_managed_harness_for_upgrade};
use crate::controller::worker_restart::{InstalledWorkerRestart, WorkerRestartMessages};
use mj_core::targets::SshTrafficClass;
use sha2::Digest;

#[cfg(test)]
mod mirror_tests {
    use super::*;
    use crate::controller::test_support::{
        IsolatedTest, checkpoint_test_session, local_bundle, test_name,
    };
    use mj_core::relay::{GitCapture, SyncType};

    // Hard-won: retained-container recovery submitted a receipt path as a relay command ID.
    #[test]
    fn mirror_restore_retained_container_notice_id_is_valid_and_stable() {
        let source = RestoreSourceId::Mirror {
            build_dir: format!("/session-mirrors/{}/generation", "a".repeat(200)),
            manifest_sha256: "b".repeat(64),
        };
        for prefix in ["resume-parent-recovery", "resume-checkout-recovery"] {
            let id = recovery_notice_id(prefix, &source);
            assert!(mj_core::continuation::valid_command_id(&id));
            assert_eq!(id, recovery_notice_id(prefix, &source));
            let mut changed = source.clone();
            if let RestoreSourceId::Mirror {
                manifest_sha256, ..
            } = &mut changed
            {
                *manifest_sha256 = "c".repeat(64);
            }
            assert_ne!(id, recovery_notice_id(prefix, &changed));
        }
    }

    #[test]
    fn mirror_restore_checkout_retry_preserves_parent_state() {
        const CHILD: &str = "MJ_MIRROR_CHECKOUT_RETRY_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let dir = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_restore_checkout_retry_preserves_parent_state",
            ))
            .env(CHILD, "1")
            .isolated_store(dir.path())
            .run();
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let temp = tempfile::tempdir().unwrap();
        let git = |dir: &std::path::Path, args: &[&str]| {
            let output = std::process::Command::new("git")
                .args(args)
                .current_dir(dir)
                .output()
                .unwrap();
            assert!(
                output.status.success(),
                "git {args:?}: {}",
                String::from_utf8_lossy(&output.stderr)
            );
            String::from_utf8(output.stdout).unwrap().trim().to_owned()
        };
        let origin = temp.path().join("origin.git");
        git(temp.path(), &["init", "--bare", origin.to_str().unwrap()]);
        git(
            temp.path(),
            &[
                "clone",
                "-c",
                "core.autocrlf=false",
                origin.to_str().unwrap(),
                "source",
            ],
        );
        let source = temp.path().join("source");
        git(&source, &["config", "user.email", "test@example.com"]);
        git(&source, &["config", "user.name", "Test"]);
        std::fs::write(source.join("tracked"), b"base\n").unwrap();
        git(&source, &["add", "tracked"]);
        git(&source, &["commit", "-m", "base"]);
        git(&source, &["push", "origin", "HEAD"]);
        std::fs::write(source.join("tracked"), b"commit\n").unwrap();
        git(&source, &["commit", "-am", "unpushed"]);
        let head = git(&source, &["rev-parse", "HEAD"]);
        std::fs::write(source.join("tracked"), b"edited\n").unwrap();
        let session = checkpoint_test_session("mirror-checkout-retry");
        crate::database::save_session(&session).unwrap();
        let mut projection = mj_core::state::MaterializedSession::empty(&session.id);
        projection.session_title = Some("retained projection".into());
        crate::database::save_materialized_session(&projection).unwrap();
        let mut config = mj_core::config::Config::default();
        config
            .bundles
            .insert(session.bundle_id.clone(), local_bundle(&origin));
        let mut state = mj_core::state::State::default();
        state
            .environment_owners
            .insert(session.id.clone(), session.id.clone());
        state.sessions.insert(session.id.clone(), session.clone());
        let mut controller = Controller { config, state };
        let root = mj_core::config::DataLayout::current().session_mirror_build_dir(&session.id, "");
        std::fs::create_dir_all(&root).unwrap();
        let mut snapshot = mj_checkpoint::snapshot::capture_live_workspace_snapshot(
            &SystemGit,
            &source,
            &root.join("pack"),
            None,
            None,
        )
        .unwrap();
        if let Some(pack) = &snapshot.pack {
            std::fs::copy(pack, root.join("pack")).unwrap();
        }
        snapshot.metadata.origin_url = Some("https://example.com/repo.git".into());
        std::fs::write(
            root.join("metadata"),
            serde_json::to_vec(&snapshot.metadata).unwrap(),
        )
        .unwrap();
        std::fs::write(root.join("checkout"), br#"{"checkout_subdirectory":null}"#).unwrap();
        let mut files = Vec::new();
        for (path, storage) in [
            ("git/metadata.json", "metadata"),
            ("git/checkout.json", "checkout"),
            ("git/pack", "pack"),
        ] {
            let bytes = std::fs::read(root.join(storage)).unwrap();
            files.push(mj_checkpoint::mirror::ManifestFile {
                path: path.into(),
                sync_type: SyncType::WholeFile,
                inode: None,
                storage: storage.into(),
                len: bytes.len() as u64,
                sha256: Some(mj_core::hex::lower_hex(sha2::Sha256::digest(&bytes))),
                chunk_hashes: vec![],
                tail_sha256: None,
                page_size: None,
                page_hashes: vec![],
                patches: vec![],
            });
        }
        files.push(mj_checkpoint::mirror::ManifestFile {
            path: "native/corrupt".into(),
            sync_type: SyncType::WholeFile,
            inode: None,
            storage: "missing-native".into(),
            len: 1,
            sha256: None,
            chunk_hashes: vec![],
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        });
        let manifest = mj_checkpoint::mirror::Manifest {
            files,
            repositories_covered: vec!["project".into()],
            primary_repository: None,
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
            &session.id,
            1,
            0,
            "build",
            &serde_json::to_string(&manifest).unwrap(),
            false,
        )
        .unwrap();
        let generation = crate::database::load_published_generation(&session.id)
            .unwrap()
            .unwrap();
        assert!(
            select_restore_source(
                &session,
                &controller.config,
                RestoreScope::FullRestore,
                None,
            )
            .unwrap()
            .into_source()
            .is_err()
        );
        assert!(matches!(
            select_restore_source(&session, &controller.config, RestoreScope::GitOnly, None,)
                .unwrap()
                .into_source()
                .unwrap(),
            RestoreSource::Mirror(_)
        ));
        let git_selection =
            select_restore_source(&session, &controller.config, RestoreScope::GitOnly, None)
                .unwrap();
        let receipt = RestoreSource::Mirror(SelectedMirror::from(&generation))
            .id()
            .unwrap()
            .receipt_key();
        let first = controller
            .mirror_repair_archive_selected(
                &session,
                &SelectedMirror::from(&generation),
                true,
                &git_selection,
            )
            .unwrap();
        let stale = first.path.clone();
        drop(first);
        assert!(!stale.exists());
        let stage = temp.path().join("stage");
        std::fs::create_dir(&stage).unwrap();
        git(
            &stage,
            &[
                "clone",
                "-c",
                "core.autocrlf=false",
                origin.to_str().unwrap(),
                "project",
            ],
        );
        let relay = temp.path().join("relay");
        std::fs::create_dir(&relay).unwrap();
        let mut durable =
            mj_worker::relay::DurableRelay::open(&relay, &session.id, "test").unwrap();
        durable
            .record_observation(mj_core::relay::RelayObservation::Warning {
                message: "retained journal".into(),
            })
            .unwrap();
        let journal_ordinal = durable.latest_ordinal();
        let journal_digest = durable.latest_digest().to_owned();
        drop(durable);
        let mut spec = mj_checkpoint::checkpoint::CheckoutRecoverySpec {
            version: 1,
            checkpoint_sha256: receipt.clone(),
            staging_root: stage.clone(),
            staged_checkout: stage.join("project"),
            destination_checkout: temp.path().join("restored/project"),
            additional_checkouts: vec![],
            restore: mj_checkpoint::checkpoint::CheckpointRestoreSpec {
                archive_path: stale.clone(),
                workspace_root: stage.clone(),
                report_root: None,
                relay_root: relay,
                harness_home: temp.path().join("home"),
                restore_repositories: true,
                restore_native: false,
                queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
                primary_repository_root: None,
            },
        };
        let spec_path = temp.path().join("recovery.json");
        std::fs::write(&spec_path, serde_json::to_vec(&spec).unwrap()).unwrap();
        assert!(mj_worker::checkpoint::restore_checkout_from_spec_file(&spec_path).is_err());
        // Completion reselects after the staged attempt; corrupt native data
        // must not change the source identity recorded in the receipt.
        let retry_selection =
            select_restore_source(&session, &controller.config, RestoreScope::GitOnly, None)
                .unwrap();
        assert_eq!(retry_selection.source.id().unwrap().receipt_key(), receipt);
        let retry = controller
            .mirror_repair_archive_selected(
                &session,
                &SelectedMirror::from(&generation),
                true,
                &retry_selection,
            )
            .unwrap();
        assert_ne!(stale, retry.path);
        assert_eq!(
            receipt,
            RestoreSource::Mirror(SelectedMirror::from(&generation))
                .id()
                .unwrap()
                .receipt_key()
        );
        spec.restore.archive_path = retry.path.clone();
        std::fs::write(&spec_path, serde_json::to_vec(&spec).unwrap()).unwrap();
        mj_worker::checkpoint::restore_checkout_from_spec_file(&spec_path).unwrap();
        assert_eq!(
            git(&spec.destination_checkout, &["rev-parse", "HEAD"]),
            head
        );
        assert_eq!(
            std::fs::read(spec.destination_checkout.join("tracked")).unwrap(),
            b"edited\n"
        );
        let durable =
            mj_worker::relay::DurableRelay::open(&spec.restore.relay_root, &session.id, "test")
                .unwrap();
        assert_eq!(durable.latest_ordinal(), journal_ordinal);
        assert_eq!(durable.latest_digest(), journal_digest);
        assert_eq!(
            crate::database::load_materialized_session(&session.id)
                .unwrap()
                .unwrap(),
            projection
        );
        assert_eq!(
            std::fs::read_to_string(stage.join(".mj-checkouts-restored")).unwrap(),
            receipt
        );

        // A manifest can report a repository whose Git files were never captured.
        // Resume must synthesize and restore the captured repository and name the other.
        let mut partial = manifest.clone();
        partial.files.retain(|file| file.path.starts_with("git/"));
        partial.repositories_covered.push("second".into());
        let mut orphan = partial
            .files
            .iter()
            .find(|file| file.path == "git/metadata.json")
            .unwrap()
            .clone();
        orphan.path = "git/second/metadata.json".into();
        partial.files.push(orphan);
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
        let bytes = serde_json::to_vec(&fields).unwrap();
        std::fs::write(root.join("fields"), &bytes).unwrap();
        partial.files.push(mj_checkpoint::mirror::ManifestFile {
            path: "fields.json".into(),
            sync_type: SyncType::WholeFile,
            inode: None,
            storage: "fields".into(),
            len: bytes.len() as u64,
            sha256: Some(mj_core::hex::lower_hex(sha2::Sha256::digest(&bytes))),
            chunk_hashes: vec![],
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        });
        let bundle = controller
            .config
            .bundles
            .get_mut(&session.bundle_id)
            .unwrap();
        let mut second = bundle.repositories[0].clone();
        second.id = "second".into();
        second.destination = "second".into();
        bundle.repositories.push(second);
        crate::database::publish_generation(
            &session.id,
            2,
            0,
            "partial",
            &serde_json::to_string(&partial).unwrap(),
            false,
        )
        .unwrap();
        let selection = select_restore_source(
            &session,
            &controller.config,
            RestoreScope::FullRestore,
            None,
        )
        .unwrap();
        assert_eq!(selection.missing_repositories, ["second"]);
        controller.config.targets.insert(
            "preflight-test".into(),
            mj_core::config::TargetTemplate::LocalPodman {
                container: mj_core::config::ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image: "example.invalid/test".into(),
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        );
        controller
            .preflight_repository_sources_with_source(
                &session.id,
                "preflight-test",
                false,
                None,
                &crate::controller::test_support::RefusingExecutor("mirror preflight"),
                Some(&selection),
            )
            .unwrap();
        // Checkout repair preflights the Git-only selection even when native data is corrupt.
        let mut corrupt_native = partial.clone();
        corrupt_native.files.push(
            manifest
                .files
                .iter()
                .find(|file| file.path == "native/corrupt")
                .unwrap()
                .clone(),
        );
        crate::database::publish_generation(
            &session.id,
            3,
            0,
            "corrupt-native",
            &serde_json::to_string(&corrupt_native).unwrap(),
            false,
        )
        .unwrap();
        assert!(
            select_restore_source(
                &session,
                &controller.config,
                RestoreScope::FullRestore,
                None,
            )
            .unwrap()
            .into_source()
            .is_err()
        );
        let checkout_selection =
            select_restore_source(&session, &controller.config, RestoreScope::GitOnly, None)
                .unwrap();
        controller
            .preflight_repository_sources_with_source(
                &session.id,
                "preflight-test",
                false,
                None,
                &crate::controller::test_support::RefusingExecutor("checkout preflight"),
                Some(&checkout_selection),
            )
            .unwrap();
        assert_eq!(
            mirror_missing_repositories_notice(&selection.missing_repositories).as_deref(),
            Some("The mirror did not restore these repositories: second.")
        );
        let slot = std::sync::Arc::new(mj_core::recovery_gate::ProjectMemorySyncSlot::default());
        let guard = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(slot.checkpoint());
        let prepared = controller
            .prepare_mirror_archive(&session, &selection, false, None, &guard)
            .unwrap();
        let workspace = temp.path().join("partial-workspace");
        std::fs::create_dir(&workspace).unwrap();
        git(
            &workspace,
            &[
                "clone",
                "-c",
                "core.autocrlf=false",
                origin.to_str().unwrap(),
                "project",
            ],
        );
        mj_checkpoint::checkpoint::restore_repositories(
            &prepared.archive.path,
            &workspace,
            &SystemGit,
        )
        .unwrap();
        assert_eq!(
            git(&workspace.join("project"), &["rev-parse", "HEAD"]),
            head
        );
        assert_eq!(
            std::fs::read(workspace.join("project/tracked")).unwrap(),
            b"edited\n"
        );
        assert!(!workspace.join("second").exists());
    }

    #[test]
    fn mirror_restore_native_repair_resynthesizes_after_failure() {
        const CHILD: &str = "MJ_MIRROR_REPAIR_SYNTHESIS_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let dir = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_restore_native_repair_resynthesizes_after_failure",
            ))
            .env(CHILD, "1")
            .isolated_store(dir.path())
            .run();
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let session = checkpoint_test_session("mirror-repair-synthesis");
        let mut config = mj_core::config::Config::default();
        config.bundles.insert(
            session.bundle_id.clone(),
            local_bundle(std::path::Path::new("/project")),
        );
        let mut state = mj_core::state::State::default();
        state
            .environment_owners
            .insert(session.id.clone(), session.id.clone());
        state.sessions.insert(session.id.clone(), session.clone());
        let controller = Controller { config, state };
        let root = mj_core::config::DataLayout::current().session_mirror_build_dir(&session.id, "");
        std::fs::create_dir_all(&root).unwrap();
        let data = b"complete\npartial";
        let file = mj_checkpoint::mirror::ManifestFile {
            path: "native/session.jsonl".into(),
            sync_type: SyncType::AppendLog,
            inode: None,
            storage: "log".into(),
            len: data.len() as u64,
            sha256: None,
            chunk_hashes: vec![mj_core::hex::lower_hex(sha2::Sha256::digest(data))],
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        };
        let manifest = mj_checkpoint::mirror::Manifest {
            files: vec![file],
            repositories_covered: vec![],
            primary_repository: None,
            worker_fields_ordinal: 0,
            trigger: "test".into(),
            git: GitCapture::Borrowed,
            git_ordinal: None,
            git_ordinals: Default::default(),
            retained_checkouts: Default::default(),
            git_capture_times: None,
            history_only: false,
            git_notices: vec![],
        };
        let generation = crate::database::SessionMirrorRecord {
            session_id: session.id.clone(),
            generation: 1,
            capture_ordinal: 0,
            published_at: "2026-01-01T00:00:00Z".into(),
            build_dir: "one".into(),
            manifest_json: serde_json::to_string(&manifest).unwrap(),
            is_sealed: false,
        };
        assert!(
            controller
                .mirror_repair_archive(&session, &generation, false)
                .is_err()
        );
        std::fs::write(root.join("log"), data).unwrap();
        let first = controller
            .mirror_repair_archive(&session, &generation, false)
            .unwrap();
        let first_path = first.path.clone();
        let archive = mj_checkpoint::archive::read_archive_verified(&first_path).unwrap();
        assert_eq!(archive.payloads["native/session.jsonl"], b"complete\n");
        drop(first);
        assert!(!first_path.exists());
        let second = controller
            .mirror_repair_archive(&session, &generation, false)
            .unwrap();
        assert_ne!(first_path, second.path);
        assert_eq!(
            mj_checkpoint::archive::read_archive_verified(&second.path)
                .unwrap()
                .payloads["native/session.jsonl"],
            b"complete\n"
        );
        let second_path = second.path.clone();
        drop(second);
        assert!(!second_path.exists());
    }
}

// Receipt keys contain paths and punctuation and are not relay command IDs.
// Hash the complete source identity so retries deduplicate the same notice.
fn recovery_notice_id(prefix: &str, source: &RestoreSourceId) -> String {
    format!(
        "{prefix}-{}",
        mj_core::hex::lower_hex(sha2::Sha256::digest(source.receipt_key().as_bytes()))
    )
}

/// Installation is a completed action under the lifecycle owner, not another
/// platform/build probe against a second snapshot of the same target.
pub(in crate::controller) enum RetainedWorker {
    Live,
    Missing,
    Installed(Option<String>),
    Reserved(crate::upgrade::Work, Option<String>),
}

const REPAIR: WorkerRestartMessages = WorkerRestartMessages {
    stop: "stop the failed session worker for repair",
    replace: "install the worker for repair",
    start: "start the repaired session worker",
    connect: "reconnect the retained session journal",
    project_memory: "project memory sync unavailable after repair",
    native_session: "wait for the retained native session",
};

/// The target kept this session's files but its harness no longer holds the
/// native conversation, and no recovery copy can replace it.
///
/// The message is the operator's next step; a caller that persists it must
/// keep the whole sentence, because retrying Resume cannot make it succeed.
#[derive(Debug)]
pub(in crate::controller) struct MissingNativeHistoryError(String);

impl MissingNativeHistoryError {
    pub(in crate::controller) fn new(message: impl Into<String>) -> Self {
        Self(message.into())
    }
}

impl std::fmt::Display for MissingNativeHistoryError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::error::Error for MissingNativeHistoryError {}

/// Whether `error` says the harness lost this session's native conversation.
/// When a structured [`mj_core::relay::WorkerHarnessStartupFailure`] is on the
/// chain, classify from its recorded message alone so lower diagnostic layers
/// (such as bridge stderr mentioning an earlier failure) cannot reclassify a
/// different startup error, including disk exhaustion.
pub(in crate::controller) fn is_missing_native_history_error(error: &anyhow::Error) -> bool {
    if error.downcast_ref::<MissingNativeHistoryError>().is_some() {
        return true;
    }
    if let Some(failure) = error.downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>() {
        return !mj_core::targets::storage::reports_no_space(&failure.message)
            && failure
                .message
                .contains("has no native history for session ");
    }
    error.chain().any(|cause| {
        cause
            .to_string()
            .contains("has no native history for session ")
    })
}

/// The harness startup refusal a worker recorded in `worker-exit.json`, when
/// repeating the start would only repeat the refusal, with its text on one
/// line. A harness that failed to open for lack of space is not one: it
/// restarts once space returns. That is judged by the recorded failure itself,
/// as `WorkerExitRecord::harness_failed_to_open` does, because the exit reason
/// around it can carry bridge stderr from an earlier, unrelated full disk.
fn harness_startup_refusal(
    error: &anyhow::Error,
) -> Option<(&mj_core::relay::WorkerHarnessStartupFailure, String)> {
    let failure = error.downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>()?;
    let message = failure
        .message
        .lines()
        .map(str::trim)
        .filter(|line| !line.is_empty())
        .collect::<Vec<_>>()
        .join(" ");
    (!message.is_empty() && !mj_core::targets::storage::reports_no_space(&failure.message))
        .then_some((failure, message))
}

/// The worker's own sentence for a refused harness start, without the relay
/// transport error (for example a broken pipe) that surfaced it.
pub(in crate::controller) fn harness_startup_refusal_line(error: &anyhow::Error) -> Option<String> {
    harness_startup_refusal(error).map(|(_, line)| line)
}

fn harness_display_name(controller: &Controller, record: &SessionRecord) -> String {
    controller
        .config
        .named_profile(&record.last_profile)
        .map(|profile| profile.kind.display_name().to_owned())
        .unwrap_or_else(|_| record.last_profile.clone())
}

fn surviving_checkout(
    controller: &Controller,
    session_id: &str,
    backend: &targets::TargetLocator,
) -> Option<String> {
    super::super::environment::resume_checkout_directory(controller, session_id, backend).ok()
}

fn without_checkpoint_message(
    controller: &Controller,
    record: &SessionRecord,
    backend: &targets::TargetLocator,
) -> String {
    let harness = harness_display_name(controller, record);
    let native = record
        .native_session_id
        .as_deref()
        .map(|native| format!(" (saved native session {native})"))
        .unwrap_or_default();
    let kept = match surviving_checkout(controller, &record.id, backend) {
        Some(checkout) => format!(
            "The session, its Mjolnir transcript, and its checkout at {checkout} were kept untouched"
        ),
        None => {
            "The session, its Mjolnir transcript, and its checkout were kept untouched".to_owned()
        }
    };
    format!(
        "The {harness} native history for session {session_id}{native} is missing and no recovery \
         archive holds it. {kept}; no blank conversation was started under this session. Read the \
         transcript with `mj transcript --session {session_id}` (or `mj-memory`), export work with \
         `mj diff --session {session_id}`, `mj export --session {session_id}`, or `mj fetch \
         --session {session_id}`, then start a fresh session with `mj new`; run `mj destroy \
         --session {session_id}` only after verifying the replacement.",
        session_id = record.id,
    )
}

fn mismatched_checkpoint_message(
    controller: &Controller,
    record: &SessionRecord,
    backend: &targets::TargetLocator,
    archived_native: &str,
) -> String {
    let harness = harness_display_name(controller, record);
    let expected = record.native_session_id.as_deref().unwrap_or("none");
    let kept = match surviving_checkout(controller, &record.id, backend) {
        Some(checkout) => format!(
            "Current files, its Mjolnir transcript, and children were kept untouched, including the \
             checkout at {checkout}"
        ),
        None => {
            "Current files, its Mjolnir transcript, and children were kept untouched".to_owned()
        }
    };
    format!(
        "The recovery archive holds {harness} native session {archived_native}, but session \
         {session_id} expects native session {expected}. {kept}. Supply a matching recovery \
         archive, or read the transcript with `mj transcript --session {session_id}`, export work \
         with `mj export --session {session_id}`, start a fresh session with `mj new`, and run `mj \
         destroy --session {session_id}` only after verifying the replacement.",
        session_id = record.id,
    )
}

/// Release a dispatch hold that no fenced Move owns, after a Move or a
/// settled failure left it behind. A hold whose record is missing or settled
/// is dropped; a started hold no Move names stays for its real owner.
async fn release_orphaned_in_place_hold(
    session_id: &str,
    relay: &mut crate::session_manager::StandaloneSession,
) -> Result<bool> {
    use crate::session_manager::move_ownership::{
        OrphanedInPlaceMoveHoldAction, classify_orphaned_in_place_move_hold,
    };
    let snapshot = relay.sync().await?;
    let (Some(hold), Some(store_id)) = (
        snapshot.operational.in_place_move_hold.as_ref(),
        snapshot.operational.store_id.as_deref(),
    ) else {
        return Ok(false);
    };
    if relay.protocol_version() < mj_core::relay::RELAY_IN_PLACE_MOVE_PROTOCOL {
        return Ok(false);
    }
    let current_move = crate::database::load_move_operation(session_id)?;
    match classify_orphaned_in_place_move_hold(hold, current_move.as_ref()) {
        OrphanedInPlaceMoveHoldAction::Release {
            operation_id,
            expected_harness_restarted,
        } => {
            relay
                .release_in_place_move_dispatch_checked(
                    &operation_id,
                    store_id,
                    expected_harness_restarted,
                )
                .await
                .context("release settled in-place Move dispatch hold during repair")?;
            Ok(true)
        }
        OrphanedInPlaceMoveHoldAction::KeepUnsettled { operation_id } => {
            tracing::warn!(session_id, operation_id, reload_phase = ?hold.reload_phase,
                harness_restarted = hold.harness_restarted,
                "keeping an in-place Move dispatch hold whose reload took effect; no active Move can settle it");
            Ok(false)
        }
        OrphanedInPlaceMoveHoldAction::OwnedByActiveMove => Ok(false),
    }
}

/// Reopen the worker's sub-agent queue after a Move left it closed. An older
/// worker started without the queue answers `InvalidRequest`; there is no gate
/// to reopen, so that answer is success.
async fn reopen_subagent_admission_for_repair(
    relay: &mut crate::session_manager::StandaloneSession,
) -> Result<()> {
    match relay.set_subagent_admission(true).await {
        Err(error)
            if error
                .downcast_ref::<crate::worker_client::RelayRejected>()
                .is_some_and(|rejected| {
                    rejected.0.code == mj_core::relay::RelayErrorCode::InvalidRequest
                }) =>
        {
            Ok(())
        }
        result => result,
    }
}

impl Controller {
    /// Whether this repaired relay exposes the sub-agent request queue and can
    /// reopen it.
    fn repair_can_reopen_subagent_admission(
        &self,
        session_id: &str,
        relay: &crate::session_manager::StandaloneSession,
    ) -> bool {
        self.source_has_request_queue(session_id)
            && !relay.snapshot().operational.checkpoint_only
            && (mj_core::relay::RelayRequest::SetSubagentAdmission { open: true })
                .supported_at(relay.protocol_version())
    }

    /// Reconcile one in-place Move against a retained worker before publishing
    /// it as ready. Resume is the person's explicit repair, so it settles what
    /// the Move left behind instead of leaving a fence no lifecycle owns.
    pub(in crate::controller) async fn reconcile_in_place_move_for_repair(
        &mut self,
        session_id: &str,
        relay: &mut crate::session_manager::StandaloneSession,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<mj_core::state::ManagedSessionSnapshot> {
        use mj_core::state::MovePhase;
        // A missing Move row still owns cleanup: an orphaned hold can outlive
        // its record, and Resume must not publish a session whose queue is
        // blocked by one.
        let mut operation = crate::database::load_move_operation(session_id)?;
        match operation.as_mut() {
            Some(operation)
                if operation.in_place && operation.phase == MovePhase::DispatchReleased =>
            {
                // The worker already applied the destination; the release is
                // idempotent and a mismatched store settles rather than refuses.
                self.finish_in_place_dispatch_released_on_relay(operation, relay)
                    .await?;
            }
            Some(operation) if operation.awaits_worker_reload() => {
                // The retained worker still names this Move's hold. Settle a
                // committed reload, a started one, or a recreated store.
                match Box::pin(self.reconcile_in_place_move_on_relay(
                    operation,
                    relay,
                    executor,
                    MovePhase::Cancelled,
                ))
                .await?
                {
                    InPlaceMoveReconciliation::Resolved { .. } => {}
                    // The destination is settled in Error; report it so repair
                    // never publishes a failed harness as ready.
                    InPlaceMoveReconciliation::FailedAfterCommit { message } => bail!("{message}"),
                    InPlaceMoveReconciliation::NeedsRepair(reason) => {
                        return Err(reason.into());
                    }
                }
            }
            Some(operation)
                if operation.in_place
                    && !operation.is_resolved()
                    && (operation.is_active() || operation.cancellation_requested) =>
            {
                // An unfenced active row was cancelled while its source still
                // ran. Its hold, if any, belongs to unrelated worker state, so
                // the row is settled without a release when the source never
                // switched.
                let can_cancel = !operation.in_place_state.destination_committed()
                    && matches!(
                        self.committed_in_place_launch(operation, executor),
                        Ok(None)
                    );
                if can_cancel {
                    crate::database::clear_pending_retired_login(
                        session_id,
                        &operation.operation_id,
                    )?;
                    operation.in_place_state.abort_fence();
                    operation.phase = MovePhase::Cancelled;
                    operation.queue_admission_finished = true;
                    operation.updated_at = now();
                    operation.error = Some(
                        "in-place Move was cancelled before switching to the destination profile"
                            .into(),
                    );
                    self.save_in_place_move_outcome(operation)?;
                } else if release_orphaned_in_place_hold(session_id, relay).await? {
                    tracing::info!(
                        session_id,
                        "released a settled in-place Move dispatch hold during repair"
                    );
                }
                if self.repair_can_reopen_subagent_admission(session_id, relay) {
                    reopen_subagent_admission_for_repair(relay).await?;
                }
            }
            _ => {
                if release_orphaned_in_place_hold(session_id, relay).await? {
                    tracing::info!(
                        session_id,
                        "released a settled in-place Move dispatch hold during repair"
                    );
                }
                if self.repair_can_reopen_subagent_admission(session_id, relay) {
                    reopen_subagent_admission_for_repair(relay).await?;
                }
            }
        }
        relay.sync().await
    }
}

impl Controller {
    pub(in crate::controller) async fn repair_existing_environment(
        &mut self,
        session_id: &str,
        worker_state: RetainedWorker,
        discard_queue: bool,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<MaterializedSession> {
        let (worker_state, mut swap_admission) = match worker_state {
            RetainedWorker::Reserved(admission, staged) => {
                (RetainedWorker::Installed(staged), Some(admission))
            }
            state => (state, None),
        };
        executor.notify_notice(
            "Resuming in the existing environment; current files and sub-agents are kept.",
        );
        let result = async {
            // A reload that committed before its harness failed names the
            // destination profile. Settle it, or apply the committed
            // destination, before staging a replacement worker from the
            // profile files, which would otherwise start the old source
            // account. Reading disk state must not fail silently here: an
            // unknown committed destination must never be overwritten with
            // source credentials.
            if let Some(mut operation) = crate::database::load_move_operation(session_id)?
                && operation.awaits_worker_reload()
            {
                if let Some(failure) = self.committed_in_place_failure(&operation, executor)? {
                    self.settle_in_place_reload_failure(&mut operation, failure)?;
                } else if !operation.in_place_state.destination_committed()
                    && let Some(launch) =
                        self.committed_in_place_launch(&operation, executor)?
                {
                    // The destination harness started before its worker died.
                    // Its launch is the durable record that the switch
                    // committed; apply it before touching the source files.
                    self.apply_in_place_destination(&operation)?;
                    self.state
                        .sessions
                        .get_mut(session_id)
                        .context("Move session missing")?
                        .staged_aws_profile =
                        launch.environment.get("AWS_PROFILE").cloned();
                    crate::database::save_resumed_session(
                        &self.state.sessions[session_id],
                        None,
                    )?;
                    if self.move_native_continuity(&operation)? {
                        // Same-harness repair resumes the destination directly.
                        // Record the commit durably so a crash or a recreated
                        // journal cannot regress to the source.
                        operation.in_place_state.mark_handoff_complete();
                    } else {
                        // A cross-harness prompt handoff is still owed on the
                        // restarted relay. Persist that the destination
                        // committed before worker files (including
                        // launch.json) are replaced, so a crash or recreated
                        // journal cannot lose the handoff.
                        operation.in_place_state.mark_destination_committed();
                    }
                    operation.updated_at = now();
                    crate::database::save_move_operation(&operation)?;
                }
            }
            // Preparation and journal replay can resume from this retained
            // placement after daemon handoff; they must not hold admission.
            executor.begin_resumable_work()?;
            let (backend, root) = self.worker_placement(session_id)?;
            let reconnect = targets::reconnect_plan(&backend, session_id)?
                .commands
                .into_iter()
                .next()
                .context("missing reconnect command")?;
            let attached = if matches!(&worker_state, RetainedWorker::Live) {
                // A lost handshake cannot prove death. Only the worker's terminal
                // preparation failure permits replacing an otherwise live worker:
                // that boot has no coordinator and can never dispatch ACP work.
                match self
                    .observe_started_worker(
                        session_id,
                        executor,
                        InstalledWorkerRestart {
                            backend: &backend,
                            worker_root: &root,
                            reconnect: &reconnect,
                            launch: None,
                            prepared: true,
                            discard_queued_prompts: if discard_queue { Some(new_command_id("resume-clear-queue")?) } else { None },
                            staged_aws_profile: None,
                            swap_admission: None,
                            messages: &REPAIR,
                        },
                    )
                    .await
                {
                    Ok(relay) => Some(relay),
                    Err(error)
                        if error
                            .downcast_ref::<super::super::readiness::HarnessPreparationFailure>()
                            .is_some() =>
                    {
                        executor.notify_notice(&format!(
                            "The existing worker's harness preparation failed: {}. Restarting that worker in the same environment.",
                            super::super::worker_binary::failure_line(&error)
                        ));
                        if let Some(intent) = crate::database::load_worker_restart(session_id)?
                            && self.state.sessions[session_id].target.as_deref()
                                == Some(&intent.target)
                        {
                            crate::database::finish_worker_restart(
                                session_id,
                                &intent.operation_id,
                            )?;
                        }
                        None
                    }
                    Err(error) => return Err(error),
                }
            } else {
                None
            };
            if attached.is_none() && self.state.sessions[session_id].native_session_id.is_some() {
                let profile = self.config.named_profile(&self.state.sessions[session_id].last_profile)?;
                let native = super::super::target_profile_home(&backend, session_id, profile);
                if !super::super::environment::directory_available(&backend, &native, executor)? {
                    executor.end_resumable_work("recover missing parent native history")?;
                    super::super::worker_binary::stop_worker_after_target_recovery(executor, &backend, session_id, &root)?;
                    return Box::pin(self.recover_missing_parent_data(session_id, discard_queue, executor)).await;
                }
            }
            let mut relay = if let Some(relay) = attached {
                relay
            } else {
                // A worker that is not running starts from the profile files
                // its environment kept, whose login is the one it held when it
                // stopped; a renewal since then revoked it. Stage the profile
                // again so the worker starts with the current login, as every
                // other start path does. An installed worker had its files
                // staged just before, and a reserved swap replaces a worker
                // that was receiving pushes.
                let staged = if let RetainedWorker::Installed(staged) = &worker_state {
                    staged.clone()
                } else {
                    self.prepare_worker_files_for(
                        session_id,
                        &backend,
                        &root,
                        executor,
                        super::super::worker_binary::WorkerFilePreparation::RefreshProfileOnly,
                        super::super::worker_binary::LaunchHistory::Stored,
                    )?.aws_profile
                };
                let mut state = self.state.clone();
                state.sessions.get_mut(session_id).unwrap().staged_aws_profile.clone_from(&staged);
                let launch = crate::worker_launch::current_worker_launch_config(
                    &self.config, &state, session_id, &backend,
                )?;
                if !matches!(&worker_state, RetainedWorker::Installed(_)) {
                    let worker = WorkerInstall::for_target(&backend, executor)?;
                    prepare_managed_harness_for_upgrade(executor, &backend, session_id, &worker, &launch)?;
                }
                self.restart_worker_with_installed_binary(
                    session_id,
                    executor,
                    InstalledWorkerRestart {
                        backend: &backend,
                        worker_root: &root,
                        reconnect: &reconnect,
                        launch: Some(&launch),
                        prepared: matches!(&worker_state, RetainedWorker::Installed(_)),
                        discard_queued_prompts: if discard_queue { Some(new_command_id("resume-clear-queue")?) } else { None },
                        staged_aws_profile: Some(staged.as_deref()),
                        swap_admission: swap_admission.take(),
                        messages: &REPAIR,
                    },
                )
                .await?
            };
            executor.end_resumable_work("resume repair publication")?;
            let snapshot = self
                .reconcile_in_place_move_for_repair(session_id, &mut relay, executor)
                .await?;
            self.mark_worker_connected(
                session_id,
                relay.snapshot().operational.native_session_id.clone(),
            )?;
            if let Some(intent) = crate::database::load_worker_restart(session_id)?
                && self.state.sessions[session_id].target.as_deref() == Some(&intent.target)
            {
                crate::database::finish_worker_restart(session_id, &intent.operation_id)?;
            }
            let notice = self.finish_parent_recovery_notice(session_id, &backend, &root, discard_queue, executor, &mut relay).await?;
            Ok(if notice { relay.sync().await?.materialized } else { snapshot.materialized })
        }
        .await;
        match result {
            Err(error) => Err(self.settle_repair_failure(session_id, error)?),
            ok => ok,
        }
    }

    /// Record why Resume repair failed on the session and return the error
    /// its caller should see.
    pub(in crate::controller) fn settle_repair_failure(
        &mut self,
        session_id: &str,
        error: anyhow::Error,
    ) -> Result<anyhow::Error> {
        // A harness that failed after its reload committed is a settled
        // destination failure, not an unreachable target: keep its exact
        // failure instead of the generic retry wrapper.
        let settled_reload_failure = crate::database::load_move_operation(session_id)
            .ok()
            .flatten()
            .is_some_and(|operation| {
                operation.in_place
                    && operation.phase == mj_core::state::MovePhase::Failed
                    && !operation.in_place_state.is_fenced()
            });
        let record = self
            .state
            .sessions
            .get_mut(session_id)
            .context("repair session disappeared")?;
        record.state = SessionState::Error;
        record.updated_at = now();
        let refusal = harness_startup_refusal(&error).map(|(failure, line)| (failure.kind, line));
        let (last_error, error) = if is_missing_native_history_error(&error) {
            // Resume cannot repair a conversation the harness no longer has.
            // Keep the whole operator instruction, not the generic retry
            // wrapper that promises a retry would work. A worker that refused
            // at startup says it in its own words; the broken pipe that
            // surfaced it is not part of that instruction.
            match refusal {
                Some((_, refusal)) => (
                    refusal.clone(),
                    anyhow::Error::new(MissingNativeHistoryError::new(refusal)),
                ),
                None => (super::super::worker_binary::failure_line(&error), error),
            }
        } else if settled_reload_failure {
            (format!("{error:#}"), error)
        } else if let Some((kind, refusal)) = refusal {
            // The worker refused to start this harness; retrying Resume would
            // be refused the same way, so do not promise otherwise.
            let message = format!(
                "Resume repair failed: {}. The environment was kept.",
                refusal.trim_end_matches('.')
            );
            (
                message.clone(),
                anyhow::Error::new(mj_core::relay::WorkerHarnessStartupFailure { message, kind }),
            )
        } else {
            (
                format!(
                    "Resume repair failed: {error:#}. The environment was kept. Retry Resume when the target is reachable."
                ),
                error,
            )
        };
        record.last_error = Some(last_error);
        crate::database::save_lifecycle_session(record)?;
        Ok(error)
    }
}

impl Controller {
    /// Record a missing-native-history refusal before its caller returns it,
    /// so `mj sessions`, the TUI, and Web show the operator instruction even
    /// when the error stops here.
    fn persist_missing_native_history(
        &mut self,
        session_id: &str,
        message: String,
    ) -> Result<anyhow::Error> {
        let record = self
            .state
            .sessions
            .get_mut(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        record.state = SessionState::Error;
        record.updated_at = now();
        record.last_error = Some(message.clone());
        crate::database::save_lifecycle_session(record)?;
        Ok(anyhow::Error::new(MissingNativeHistoryError::new(message)))
    }

    pub(in crate::controller) async fn recover_missing_parent_data(
        &mut self,
        session_id: &str,
        discard_queue: bool,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<MaterializedSession> {
        let record = self.state.sessions[session_id].clone();
        let (backend, _) = self.worker_placement(session_id)?;
        let selection =
            select_restore_source(&record, &self.config, RestoreScope::FullRestore, None)?;
        let source = selection.source.clone();
        if matches!(source, RestoreSource::None) && !selection.failures.is_empty() {
            bail!(
                "no recovery copy verifies: {}",
                selection.failures.join("; ")
            );
        }
        if matches!(source, RestoreSource::None) {
            let profile = self.config.named_profile(&record.last_profile)?;
            let home = super::super::target_profile_home(&backend, session_id, profile);
            if super::super::environment::directory_available(&backend, &home, executor)? {
                return self
                    .recover_parent_runtime_from_store(session_id, discard_queue, executor)
                    .await;
            }
            let message = without_checkpoint_message(self, &record, &backend);
            return Err(self.persist_missing_native_history(session_id, message)?);
        }
        let mut _transient = None;
        let archive = match &source {
            RestoreSource::LegacyArchive(checkpoint) => {
                verify_resume_checkpoint(session_id, checkpoint)?
            }
            RestoreSource::Mirror(generation) => {
                let generated =
                    self.mirror_repair_archive_selected(&record, generation, false, &selection)?;
                let checkpoint = mj_core::state::CheckpointMetadata {
                    archive_path: generated.path.clone(),
                    sha256: generated.sha256.clone(),
                    created_at: generation.published_at.clone(),
                    event_frontier: 0,
                };
                let verified = verify_resume_checkpoint(session_id, &checkpoint)?;
                _transient = Some(generated);
                verified
            }
            RestoreSource::None => unreachable!(),
        };
        if record
            .native_session_id
            .as_deref()
            .is_some_and(|id| id != archive.manifest.session.native_session_id)
        {
            let message = mismatched_checkpoint_message(
                self,
                &record,
                &backend,
                &archive.manifest.session.native_session_id,
            );
            return Err(self.persist_missing_native_history(session_id, message)?);
        }
        let (backend, root) = self.worker_placement(session_id)?;
        let output = super::super::worker_binary::probe_worker_liveness(
            executor, &backend, session_id, &root,
        )?;
        ensure!(
            output.status == 0 && String::from_utf8_lossy(&output.stdout).trim() == "dead",
            "Cannot recover parent files while its worker may be live; everything was kept. Retry Resume."
        );
        executor.begin_resumable_work()?;
        let profile = self.config.named_profile(&record.last_profile)?.clone();
        let checkout =
            super::super::environment::resume_checkout_directory(self, session_id, &backend)?;
        let workspace = self
            .state
            .checkout(session_id)?
            .project_directory()
            .map(|path| {
                path.parent()
                    .context("checkout has no parent")
                    .map(|p| p.to_path_buf())
            })
            .transpose()?
            .unwrap_or_else(|| PathBuf::from(&checkout));
        let target_path = |path: &Path| match &backend {
            targets::TargetLocator::SshBare { .. } | targets::TargetLocator::AwsEc2 { .. }
                if !path.is_absolute() =>
            {
                PathBuf::from("~").join(path)
            }
            _ => path.to_path_buf(),
        };
        // Publish the retry input before installing any parent state. The
        // environment probe recognizes it until a worker is ready again.
        execute_checked(
            executor,
            targets::command_on_locator(
                SshTrafficClass::Control,
                &backend,
                session_id,
                vec!["mkdir".into(), "-p".into(), root.clone()],
                "create missing parent worker root",
            )?,
        )?;
        let remote_archive = format!("{root}/resume-parent-recovery.hel.zip");
        let remote_spec = format!("{root}/resume-parent-recovery.json");
        let remote_source = format!("{root}/resume-parent-recovery-source.json");
        let remote_seed = format!("{root}/resume-parent-current-seed.json");
        let spec = CheckpointRestoreSpec {
            archive_path: restore_archive_path(
                &backend,
                &archive.archive_path,
                &target_path(Path::new(&remote_archive)),
            ),
            workspace_root: target_path(&workspace),
            report_root: None,
            relay_root: target_path(Path::new(&root)),
            harness_home: target_path(Path::new(&super::super::target_profile_home(
                &backend, session_id, &profile,
            ))),
            restore_repositories: false,
            restore_native: true,
            queue_policy: if discard_queue {
                mj_checkpoint::checkpoint::QueueRestorePolicy::Discard
            } else {
                mj_checkpoint::checkpoint::QueueRestorePolicy::Restore
            },
            primary_repository_root: Some(target_path(Path::new(&checkout))),
        };
        let staging = tempfile::tempdir()?;
        let local_source = staging.path().join("resume-parent-recovery-source.json");
        std::fs::write(
            &local_source,
            serde_json::to_vec(
                &source
                    .id()
                    .context("recovery source disappeared")?
                    .receipt_key(),
            )?,
        )?;
        super::super::checkpoint::upload_checkpoint_spec(
            executor,
            &backend,
            session_id,
            &local_source,
            &remote_source,
        )?;
        let local_spec = staging.path().join("resume-parent-recovery.json");
        std::fs::write(&local_spec, serde_json::to_vec(&spec)?)?;
        super::super::checkpoint::upload_checkpoint_spec(
            executor,
            &backend,
            session_id,
            &local_spec,
            &remote_spec,
        )?;
        if should_upload_restore_archive(&backend) {
            super::super::checkpoint::upload_checkpoint_spec(
                executor,
                &backend,
                session_id,
                &archive.archive_path,
                &remote_archive,
            )?;
        }
        // The controller's durable queue/frontier may be newer than the copy.
        // Recover native files from the archive without replaying work already
        // completed since that archive was captured.
        let (canonical, lost_wakes) = current_parent_projection(
            session_id,
            matches!(source, RestoreSource::LegacyArchive(_))
                .then_some(archive.canonical_session.as_ref()),
            spec.queue_policy,
        )?;
        let seed =
            mj_checkpoint::checkpoint::relay_seed_for_restore(&canonical, true, spec.queue_policy)?;
        let local_seed = staging.path().join("current-relay-seed.json");
        std::fs::write(&local_seed, serde_json::to_vec(&seed)?)?;
        super::super::checkpoint::upload_checkpoint_spec(
            executor,
            &backend,
            session_id,
            &local_seed,
            &remote_seed,
        )?;
        self.prepare_subagent_report_dir(session_id, &backend, executor)?;
        let staged = self.prepare_worker_files(
            session_id,
            &backend,
            &root,
            executor,
            super::super::worker_binary::LaunchHistory::Restored(
                if matches!(source, RestoreSource::Mirror(_)) {
                    &canonical
                } else {
                    &archive.canonical_session
                },
            ),
        )?;
        // Build the argv before SSH/container wrapping. Old workers reject
        // this explicit mode rather than treating it as a whole restore.
        let command = targets::command_on_locator(
            SshTrafficClass::Bulk,
            &backend,
            session_id,
            vec![
                format!("{root}/hel"),
                "worker".into(),
                "restore-checkpoint".into(),
                "--spec".into(),
                remote_spec,
                "--missing-parent".into(),
                "--relay-seed".into(),
                remote_seed,
            ],
            "recover missing parent checkpoint state",
        )?;
        let output = execute_checked(executor, command)?;
        let _outcome: mj_checkpoint::checkpoint::ParentRecoveryOutcome =
            serde_json::from_slice(&output.stdout)
                .context("read missing parent recovery result")?;
        report_lost_wakes(executor, session_id, &lost_wakes);
        if self.state.sessions[session_id].native_session_id.is_none()
            && let Some(native_session_id) = archive.native_session_to_load(true)
        {
            self.state
                .sessions
                .get_mut(session_id)
                .unwrap()
                .native_session_id = Some(native_session_id.to_owned());
            self.persist_session_state(session_id)?;
        }
        executor.end_resumable_work("resume recovered parent")?;
        self.repair_existing_environment(
            session_id,
            RetainedWorker::Installed(staged),
            discard_queue,
            executor,
        )
        .await
    }

    async fn finish_parent_recovery_notice(
        &self,
        session_id: &str,
        backend: &targets::TargetLocator,
        root: &str,
        discard_queue: bool,
        executor: &impl CommandExecutor,
        relay: &mut crate::session_manager::StandaloneSession,
    ) -> Result<bool> {
        let mut recorded = false;
        loop {
            let output = executor.execute(
                &super::super::worker_binary::worker_recovery_command(backend, root),
            )?;
            ensure!(
                output.status == 0,
                "could not finish recovery receipt; retry Resume"
            );
            let kind = String::from_utf8_lossy(&output.stdout).trim().to_owned();
            let (filename, prefix) = match kind.as_str() {
                "partial" => ("resume-parent-recovery.json", "resume-parent-recovery"),
                "checkout-partial" => ("resume-checkout-recovery.json", "resume-checkout-recovery"),
                _ => return Ok(recorded),
            };
            let checkpoint = self.state.sessions[session_id].checkpoint.as_ref();
            let parent_source = if kind == "partial" {
                Some(
                    select_restore_source(
                        &self.state.sessions[session_id],
                        &self.config,
                        RestoreScope::FullRestore,
                        None,
                    )?
                    .into_source()?,
                )
            } else {
                None
            };
            if matches!(parent_source, Some(RestoreSource::Mirror(_))) {
                let receipt = execute_checked(
                    executor,
                    targets::command_on_locator(
                        SshTrafficClass::Control,
                        backend,
                        session_id,
                        vec![
                            "cat".into(),
                            format!("{root}/resume-parent-recovery-source.json"),
                        ],
                        "read parent recovery source receipt",
                    )?,
                )?;
                let receipt: String = serde_json::from_slice(&receipt.stdout)?;
                ensure!(
                    parent_source
                        .as_ref()
                        .and_then(RestoreSource::id)
                        .map(|id| id.receipt_key())
                        .as_deref()
                        == Some(receipt.as_str()),
                    "the session's checkpoint changed; run Resume again"
                );
            }
            let checkout_selection = if kind == "checkout-partial" {
                Some(select_restore_source(
                    &self.state.sessions[session_id],
                    &self.config,
                    RestoreScope::GitOnly,
                    None,
                )?)
            } else {
                None
            };
            if let Some(selection) = &checkout_selection
                && matches!(selection.source, RestoreSource::None)
                && !selection.failures.is_empty()
            {
                bail!(
                    "no recovery copy verifies: {}",
                    selection.failures.join("; ")
                );
            }
            let checkout_source = checkout_selection
                .as_ref()
                .map(|selection| selection.source.clone());
            let seed = if kind == "partial" {
                let output = execute_checked(
                    executor,
                    targets::command_on_locator(
                        SshTrafficClass::Control,
                        backend,
                        session_id,
                        vec![
                            "cat".into(),
                            format!("{root}/resume-parent-current-seed.json"),
                        ],
                        "read completed parent recovery queue",
                    )?,
                )?;
                let seed: mj_core::relay::RestoredRelaySeed =
                    serde_json::from_slice(&output.stdout)?;
                for prompt in seed.queued_prompts.iter().filter(|_| !discard_queue) {
                    if !matches!(&prompt.kind, CanonicalQueuedCommandKind::Prompt) {
                        continue;
                    }
                    let blocks = prompt
                        .content
                        .iter()
                        .cloned()
                        .map(serde_json::from_value)
                        .collect::<serde_json::Result<Vec<ContentBlock>>>()?;
                    let images = mj_core::attachment::references(&blocks)?;
                    let files = mj_core::attachment::file_references(&blocks)?;
                    let (image_presence, _) =
                        relay.client.attachment_presence(&images, &[]).await?;
                    let mut missing = image_presence.iter().any(|present| !present);
                    let attachment_kind = if files.is_empty() {
                        "image"
                    } else {
                        "attachment"
                    };
                    for reference in files {
                        if let Err(error) = relay.ensure_file_attachment(&reference).await {
                            tracing::warn!(session_id, attachment = %reference.sha256, %error, "could not recover queued file attachment");
                            missing = true;
                        }
                    }
                    if missing {
                        let text = if attachment_kind == "image" {
                            format!(
                                "Queued prompt {} could not recover its image attachments. Re-send this prompt with its images; its content and references remain in the transcript.",
                                prompt.command_id
                            )
                        } else {
                            format!(
                                "Queued prompt {} could not recover all its attachments. Re-send this prompt with its attachments; its content and references remain in the transcript.",
                                prompt.command_id
                            )
                        };
                        executor.notify_notice(&text);
                        relay
                            .submit(
                                format!(
                                    "resume-missing-{attachment_kind}-{}",
                                    mj_core::hex::lower_hex(sha2::Sha256::digest(
                                        prompt.command_id.as_bytes()
                                    ))
                                ),
                                RelayCommand::RecordNotice { text },
                            )
                            .await?;
                    }
                }
                Some(seed)
            } else {
                None
            };
            let mut text = if kind == "partial" {
                if let Some(RestoreSource::Mirror(generation)) = parent_source.as_ref() {
                    format!(
                        "Native history was restored from the recovery copy taken at {} where it was missing; files are current, existing native files and live children were kept.",
                        generation.published_at
                    )
                } else if let Some(checkpoint) = checkpoint {
                    format!(
                        "Native history was restored from the recovery copy taken at {} where it was missing; files are current, existing native files and live children were kept.",
                        checkpoint.created_at
                    )
                } else {
                    "The missing parent runtime was rebuilt from durable state; native history, current files and live children were kept.".to_owned()
                }
            } else {
                let created_at = match checkout_source
                    .as_ref()
                    .context("recovery copy disappeared")?
                {
                    RestoreSource::LegacyArchive(checkpoint) => &checkpoint.created_at,
                    RestoreSource::Mirror(generation) => &generation.published_at,
                    RestoreSource::None => bail!("recovery copy disappeared"),
                };
                format!(
                    "Checkout recovery completed using the recovery copy taken at {}; any current files and parent history were kept.",
                    created_at
                )
            };
            if let Some(selection) = &checkout_selection
                && !selection.missing_repositories.is_empty()
            {
                text.push_str(&format!(
                    " The recovery copy did not restore these repositories: {}.",
                    selection.missing_repositories.join(", ")
                ));
            }
            let notice_id = if let Some(source) = checkout_source.as_ref() {
                recovery_notice_id(prefix, &source.id().context("recovery copy disappeared")?)
            } else if let Some(RestoreSource::Mirror(_)) = parent_source.as_ref() {
                recovery_notice_id(
                    prefix,
                    &parent_source
                        .as_ref()
                        .and_then(RestoreSource::id)
                        .context("recovery copy disappeared")?,
                )
            } else if let Some(checkpoint) = checkpoint {
                format!("{prefix}-{}", checkpoint.sha256)
            } else {
                format!(
                    "resume-parent-store-{}",
                    seed.as_ref()
                        .context("parent recovery queue disappeared")?
                        .event_frontier_digest
                )
            };
            executor.notify_notice(&text);
            relay
                .submit(notice_id, RelayCommand::RecordNotice { text })
                .await?;
            if kind == "checkout-partial" {
                let source_id = checkout_source
                    .as_ref()
                    .and_then(RestoreSource::id)
                    .context("recovery copy disappeared")?
                    .receipt_key();
                let output = execute_checked(
                    executor,
                    targets::command_on_locator(
                        SshTrafficClass::Control,
                        backend,
                        session_id,
                        vec!["cat".into(), format!("{root}/{filename}")],
                        "read completed checkout recovery",
                    )?,
                )?;
                let recovery: mj_checkpoint::checkpoint::CheckoutRecoverySpec =
                    serde_json::from_slice(&output.stdout)?;
                let stage = recovery
                    .staging_root
                    .strip_prefix("~")
                    .unwrap_or(&recovery.staging_root);
                let destination = recovery
                    .destination_checkout
                    .strip_prefix("~")
                    .unwrap_or(&recovery.destination_checkout);
                ensure!(
                    recovery.version == 1
                        && (recovery.checkpoint_sha256 == source_id
                            || (matches!(checkout_source, Some(RestoreSource::LegacyArchive(_)))
                                && checkpoint
                                    .is_some_and(|checkpoint| recovery.checkpoint_sha256
                                        == checkpoint.sha256)))
                        && stage.parent()
                            == self
                                .state
                                .checkout(session_id)?
                                .managed_worktree()
                                .map(|worktree| worktree.worktree_root.as_path())
                                .unwrap_or(destination)
                                .parent()
                        && !stage
                            .components()
                            .any(|part| part == std::path::Component::ParentDir)
                        && stage.file_name().is_some_and(|name| name
                            .to_string_lossy()
                            .starts_with(&format!(".mj-resume-{session_id}-"))),
                    "checkout recovery staging ownership changed; keeping it for inspection"
                );
                execute_checked(
                    executor,
                    targets::command_on_locator(
                        SshTrafficClass::Control,
                        backend,
                        session_id,
                        vec![
                            "rm".into(),
                            "-rf".into(),
                            "--".into(),
                            stage.to_string_lossy().into_owned(),
                        ],
                        "remove private checkout reconstruction staging",
                    )?,
                )?;
                if let mj_core::state::Checkout::ManagedWorktree { worktree, .. } =
                    self.state.checkout(session_id)?.effective()
                    && worktree.kind == mj_core::state::ManagedCheckoutKind::Worktree
                    && destination == worktree.worktree_root
                {
                    execute_checked(
                        executor,
                        super::super::worktree::managed_git_command(
                            SshTrafficClass::Control,
                            &worktree.target,
                            &worktree.source_repository,
                            ["worktree", "prune"],
                            "prune completed checkout reconstruction registration",
                        ),
                    )?;
                }
            }
            execute_checked(
                executor,
                targets::command_on_locator(
                    SshTrafficClass::Control,
                    backend,
                    session_id,
                    vec!["rm".into(), "--".into(), format!("{root}/{filename}")],
                    "finish recovery receipt",
                )?,
            )?;
            if kind == "partial" {
                execute_checked(
                    executor,
                    targets::command_on_locator(
                        SshTrafficClass::Control,
                        backend,
                        session_id,
                        vec![
                            "rm".into(),
                            "-f".into(),
                            "--".into(),
                            format!("{root}/resume-parent-recovery-source.json"),
                        ],
                        "finish parent recovery source receipt",
                    )?,
                )?;
            }
            // Each iteration removes its durable retry input. A crash before
            // removal replays the same notice command ID, never another line.
            recorded = true;
        }
    }
}

impl Controller {
    pub(in crate::controller) async fn recover_missing_checkout(
        &mut self,
        session_id: &str,
        discard_queue: bool,
        executor: &(impl CommandExecutor + Sync),
        selection: &RestoreSelection,
    ) -> Result<MaterializedSession> {
        use mj_checkpoint::checkpoint::{CheckoutRecoveryPublication, CheckoutRecoverySpec};
        let record = self.state.sessions[session_id].clone();
        if matches!(selection.source, RestoreSource::None) && !selection.failures.is_empty() {
            bail!(
                "no recovery copy verifies: {}",
                selection.failures.join("; ")
            );
        }
        let source = selection.source.clone();
        let source_id = source.id().context("The parent history was kept but its checkout is missing and no recovery copy holds the files.")?.receipt_key();
        let mut _transient = None;
        let generated_archive;
        let archive = match &source {
            RestoreSource::LegacyArchive(_) => selection
                .archive
                .as_ref()
                .context("selected archive was not verified")?,
            RestoreSource::Mirror(generation) => {
                let generated =
                    self.mirror_repair_archive_selected(&record, generation, true, selection)?;
                let checkpoint = mj_core::state::CheckpointMetadata {
                    archive_path: generated.path.clone(),
                    sha256: generated.sha256.clone(),
                    created_at: generation.published_at.clone(),
                    event_frontier: 0,
                };
                generated_archive = verify_resume_checkpoint(session_id, &checkpoint)?;
                _transient = Some(generated);
                &generated_archive
            }
            RestoreSource::None => bail!(
                "The parent history was kept but its checkout is missing and no recovery copy holds the files."
            ),
        };
        ensure!(
            !archive
                .manifest
                .repositories
                .iter()
                .any(|repository| repository.metadata.plain_directory),
            "The missing attached directory was not captured in the recovery copy. Restore that directory and retry Resume; parent history and children were kept."
        );
        let github_token = self
            .github_token_for_repository_preflight(session_id)
            .await?;
        if let ResumeRepositorySourcePreflight::RepositoryMoved(_) = self
            .preflight_repository_sources_with_source(
                session_id,
                &record.target_template_id,
                false,
                github_token.as_deref(),
                executor,
                Some(selection),
            )?
        {
            bail!(
                "A repository source moved while Resume was starting. Everything was kept; retry Resume to confirm its replacement."
            );
        }
        let (backend, root) = self.worker_placement(session_id)?;
        executor.begin_resumable_work()?;
        let checkout = self.state.checkout(session_id)?;
        let (mut destination, worktree) = match checkout.effective() {
            mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                let project = checkout
                    .project_directory()
                    .context("managed project directory is missing")?;
                let root_present = super::super::environment::directory_available(
                    &backend,
                    &worktree.worktree_root.to_string_lossy(),
                    executor,
                )?;
                (
                    if root_present {
                        project.to_path_buf()
                    } else {
                        worktree.worktree_root.clone()
                    },
                    Some((*worktree).clone()),
                )
            }
            mj_core::state::Checkout::ManagedWorkspace => (
                PathBuf::from(super::super::environment::resume_checkout_directory(
                    self, session_id, &backend,
                )?),
                None,
            ),
            _ => bail!(
                "The missing attached checkout was not captured for reconstruction. Restore it and retry Resume; parent history and children were kept."
            ),
        };
        let target_path = |path: &Path| match &backend {
            targets::TargetLocator::SshBare { .. } | targets::TargetLocator::AwsEc2 { .. }
                if !path.is_absolute() =>
            {
                PathBuf::from("~").join(path)
            }
            _ => path.to_path_buf(),
        };
        let live_path = |path: &Path| path.strip_prefix("~").unwrap_or(path).to_path_buf();
        let pending = executor.execute(&super::super::worker_binary::worker_recovery_command(
            &backend, &root,
        ))?;
        ensure!(
            pending.status == 0,
            "cannot inspect checkout recovery; everything was kept"
        );
        let remote_spec = format!("{root}/resume-checkout-recovery.json");
        let mut recovery: CheckoutRecoverySpec =
            if String::from_utf8_lossy(&pending.stdout).trim() == "checkout-partial" {
                let output = execute_checked(
                    executor,
                    targets::command_on_locator(
                        SshTrafficClass::Control,
                        &backend,
                        session_id,
                        vec!["cat".into(), remote_spec.clone()],
                        "read pending checkout recovery",
                    )?,
                )?;
                serde_json::from_slice(&output.stdout)
                    .context("read pending checkout recovery specification")?
            } else {
                let stage_parent = worktree
                    .as_ref()
                    .map(|w| w.worktree_root.as_path())
                    .unwrap_or(&destination)
                    .parent()
                    .context("checkout has no parent")?;
                let stage = stage_parent.join(format!(
                    ".mj-resume-{session_id}-{}",
                    crate::worker_lifecycle::require(session_id)?.operation_id()
                ));
                let (staged_checkout, workspace) = if let Some(original) = &worktree {
                    let staged_repository = stage.join(
                        original
                            .worktree_root
                            .file_name()
                            .context("checkout has no name")?,
                    );
                    let project = checkout
                        .project_directory()
                        .context("managed project directory is missing")?;
                    let staged_project =
                        staged_repository.join(project.strip_prefix(&original.worktree_root)?);
                    let workspace = staged_project
                        .parent()
                        .context("staged project has no parent")?
                        .to_path_buf();
                    (
                        if destination == original.worktree_root {
                            staged_repository
                        } else {
                            staged_project
                        },
                        workspace,
                    )
                } else {
                    let primary = record
                        .project_bundle(&self.config)
                        .and_then(|bundle| bundle.primary())
                        .context("current primary repository is missing")?;
                    (stage.join(&primary.destination), stage.clone())
                };
                let profile = self.config.named_profile(&record.last_profile)?;
                CheckoutRecoverySpec {
                    version: 1,
                    checkpoint_sha256: source_id.clone(),
                    staging_root: target_path(&stage),
                    staged_checkout: target_path(&staged_checkout),
                    destination_checkout: target_path(&destination),
                    additional_checkouts: if worktree.is_none() {
                        let current_workspace =
                            PathBuf::from(super::super::network_git::workspace_root(
                                &backend,
                                record.container_workspace.as_deref(),
                                &record.id,
                            ));
                        super::super::environment::resume_checkout_directories(
                            self, session_id, &backend,
                        )?
                        .into_iter()
                        .filter(|path| path != &destination)
                        .map(|path| {
                            Ok(CheckoutRecoveryPublication {
                                staged_checkout: target_path(
                                    &stage.join(path.strip_prefix(&current_workspace)?),
                                ),
                                destination_checkout: target_path(&path),
                            })
                        })
                        .collect::<Result<Vec<_>>>()?
                    } else {
                        Vec::new()
                    },
                    restore: CheckpointRestoreSpec {
                        archive_path: restore_archive_path(
                            &backend,
                            &archive.archive_path,
                            &target_path(Path::new(&format!(
                                "{root}/resume-checkout-recovery.hel.zip"
                            ))),
                        ),
                        workspace_root: target_path(&workspace),
                        report_root: None,
                        relay_root: target_path(Path::new(&root)),
                        harness_home: target_path(Path::new(&super::super::target_profile_home(
                            &backend, session_id, profile,
                        ))),
                        restore_repositories: true,
                        restore_native: false,
                        queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
                        primary_repository_root: None,
                    },
                }
            };
        let allowed_destination = recovery.destination_checkout == target_path(&destination)
            || worktree.as_ref().is_some_and(|original| {
                recovery.destination_checkout == target_path(&original.worktree_root)
                    || checkout.project_directory().is_some_and(|project| {
                        recovery.destination_checkout == target_path(&project)
                    })
            });
        let allowed_checkouts =
            super::super::environment::resume_checkout_directories(self, session_id, &backend)?;
        ensure!(
            recovery.additional_checkouts.iter().all(|publication| {
                allowed_checkouts
                    .iter()
                    .any(|path| target_path(path) == publication.destination_checkout)
                    && publication
                        .staged_checkout
                        .starts_with(&recovery.staging_root)
                    && [
                        &publication.staged_checkout,
                        &publication.destination_checkout,
                    ]
                    .iter()
                    .all(|path| {
                        !path
                            .components()
                            .any(|part| part == std::path::Component::ParentDir)
                    })
            }),
            "pending bundle recovery identity changed; all files were kept"
        );
        destination = live_path(&recovery.destination_checkout);
        let stage_parent = worktree
            .as_ref()
            .map(|w| w.worktree_root.as_path())
            .unwrap_or(&destination)
            .parent()
            .context("checkout has no parent")?;
        ensure!(
            recovery.version == 1
                && (recovery.checkpoint_sha256 == source_id
                    || record
                        .checkpoint
                        .as_ref()
                        .is_some_and(|checkpoint| recovery.checkpoint_sha256 == checkpoint.sha256
                            && matches!(source, RestoreSource::LegacyArchive(_))))
                && allowed_destination
                && recovery.staging_root.parent() == Some(target_path(stage_parent).as_path())
                && recovery.staging_root.file_name().is_some_and(|name| name
                    .to_string_lossy()
                    .starts_with(&format!(".mj-resume-{session_id}-")))
                && recovery.staged_checkout.starts_with(&recovery.staging_root)
                && recovery
                    .restore
                    .workspace_root
                    .starts_with(&recovery.staging_root)
                && [
                    &recovery.staging_root,
                    &recovery.staged_checkout,
                    &recovery.restore.workspace_root
                ]
                .iter()
                .all(|path| !path
                    .components()
                    .any(|part| part == std::path::Component::ParentDir)),
            "pending checkout recovery identity changed; all files were kept"
        );
        if matches!(source, RestoreSource::Mirror(_)) {
            // A prior attempt's transient archive is gone. The source ID
            // above binds this retry; pass this attempt's fresh archive path.
            recovery.restore.archive_path = restore_archive_path(
                &backend,
                &archive.archive_path,
                &target_path(Path::new(&format!(
                    "{root}/resume-checkout-recovery.hel.zip"
                ))),
            );
        }
        execute_checked(
            executor,
            targets::command_on_locator(
                SshTrafficClass::Control,
                &backend,
                session_id,
                vec!["mkdir".into(), "-p".into(), root.clone()],
                "create parent root for checkout recovery",
            )?,
        )?;
        let staging = tempfile::tempdir()?;
        let local_spec = staging.path().join("checkout-spec.json");
        std::fs::write(&local_spec, serde_json::to_vec(&recovery)?)?;
        super::super::checkpoint::upload_checkpoint_spec(
            executor,
            &backend,
            session_id,
            &local_spec,
            &remote_spec,
        )?;
        let mut missing = !super::super::environment::directory_available(
            &backend,
            &destination.to_string_lossy(),
            executor,
        )?;
        for publication in &recovery.additional_checkouts {
            missing |= !super::super::environment::directory_available(
                &backend,
                &live_path(&publication.destination_checkout).to_string_lossy(),
                executor,
            )?;
        }
        if missing {
            if let Some(mut staged) = worktree {
                let original_root = staged.worktree_root.clone();
                staged.worktree_root = live_path(&recovery.staging_root)
                    .join(original_root.file_name().context("checkout has no name")?);
                if destination != original_root {
                    staged.kind = mj_core::state::ManagedCheckoutKind::Clone;
                }
                if staged.kind == mj_core::state::ManagedCheckoutKind::Worktree {
                    let recovery_ref =
                        super::super::worktree::preserve_retained_managed_worktree_branch(
                            executor, &staged,
                        )?;
                    executor.notify_notice(&format!("The retained branch tip is kept at {recovery_ref} while the missing checkout is recovered."));
                }
                super::super::worktree::restore_managed_worktree(executor, &staged)?;
            } else {
                let bundle =
                    super::super::backend::backend_session_bundle(&record, &self.config, executor)?;
                let mut existing_repositories = std::collections::BTreeSet::new();
                for repository in &bundle.repositories {
                    let git = live_path(&recovery.restore.workspace_root)
                        .join(&repository.destination)
                        .join(".git");
                    if super::super::environment::directory_available(
                        &backend,
                        &git.to_string_lossy(),
                        executor,
                    )? {
                        existing_repositories.insert(repository.destination.clone());
                    }
                }
                targets::recover_checkout_plan(
                    &backend,
                    session_id,
                    &bundle,
                    &live_path(&recovery.restore.workspace_root).to_string_lossy(),
                    github_token.as_deref(),
                    &existing_repositories,
                )?
                .execute_concurrent(executor)?;
            }
        }
        self.prepare_subagent_report_dir(session_id, &backend, executor)?;
        let staged = self.prepare_worker_files(
            session_id,
            &backend,
            &root,
            executor,
            super::super::worker_binary::LaunchHistory::Stored,
        )?;
        if should_upload_restore_archive(&backend) {
            super::super::checkpoint::upload_checkpoint_spec(
                executor,
                &backend,
                session_id,
                &archive.archive_path,
                &format!("{root}/resume-checkout-recovery.hel.zip"),
            )?;
        }
        execute_checked(
            executor,
            targets::command_on_locator(
                SshTrafficClass::Bulk,
                &backend,
                session_id,
                vec![
                    format!("{root}/hel"),
                    "worker".into(),
                    "restore-checkpoint".into(),
                    "--spec".into(),
                    remote_spec,
                    "--missing-checkout".into(),
                ],
                "publish recovered checkout without replacement",
            )?,
        )?;
        executor.end_resumable_work("resume recovered checkout")?;
        let liveness = super::super::worker_binary::probe_worker_liveness(
            executor, &backend, session_id, &root,
        )?;
        ensure!(
            liveness.status == 0,
            "cannot establish parent worker state after checkout recovery; everything was kept, retry Resume"
        );
        match String::from_utf8_lossy(&liveness.stdout).trim() {
            "alive" | "starting" => {
                self.restart_worker_after_checkout_recovery(
                    session_id,
                    discard_queue,
                    staged,
                    executor,
                )
                .await
            }
            "dead" => {
                self.recover_missing_parent_data(session_id, discard_queue, executor)
                    .await
            }
            _ => bail!(
                "cannot establish parent worker state after checkout recovery; everything was kept, retry Resume"
            ),
        }
    }
}

/// The parent's queue and frontier, from the daemon's projection when it has
/// one, with the queued mailbox wakes it could not restore. The projection
/// keeps no payload for a queued wake, and the worker that held it is gone:
/// take it from the recovery copy when that holds it, and otherwise leave the
/// wake out. The caller reports those once its restore has succeeded.
pub(super) fn current_parent_projection(
    session_id: &str,
    archived: Option<&CanonicalSessionSnapshot>,
    queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy,
) -> Result<(CanonicalSessionSnapshot, Vec<String>)> {
    let Some(materialized) = crate::database::load_materialized_session(session_id)? else {
        let archived = archived.cloned().context("No durable parent relay state or recovery copy is available; files and children were kept. Supply a recovery copy and retry Resume.")?;
        return Ok((archived, Vec::new()));
    };
    let mut canonical =
        mj_transcript::projection::canonical_session_from_materialized_owned(materialized)?;
    if !queue_policy.keeps_queue() {
        return Ok((canonical, Vec::new()));
    }
    let mut lost = Vec::new();
    canonical.queued_prompts.retain_mut(|queued| {
        if !queued.content.is_empty()
            || !mj_core::continuation::carries_mailbox_wake(&queued.command_id)
        {
            return true;
        }
        // A wake requeued by a worker restart after the copy was taken is its
        // restart continuation, which carries the same prompt.
        let wake = mj_core::continuation::carried_command(&queued.command_id);
        let saved = archived.and_then(|archived| {
            archived.queued_prompts.iter().find(|saved| {
                !saved.content.is_empty()
                    && mj_core::continuation::carried_command(&saved.command_id) == wake
            })
        });
        if let Some(saved) = saved {
            queued.content = saved.content.clone();
            return true;
        }
        lost.push(queued.command_id.clone());
        false
    });
    // The recovery copy's hold describes the frontier it was cut at, which can
    // be older than the queue restored from the projection. Use the steering
    // the projection recorded for this exact frontier when it has one; fall
    // back to the copy only when no projection covered that frontier.
    let projected = crate::database::load_session_steering(session_id)?;
    let projected = projected.filter(|steering| {
        steering.through_ordinal == canonical.event_frontier
            && steering.through_digest == canonical.event_frontier_digest
    });
    canonical.uncertain_steering = match projected {
        Some(projected) => projected
            .steering
            .filter(mj_core::relay::SteeringOperation::holds_queue)
            .filter(|steering| {
                canonical
                    .queued_prompts
                    .iter()
                    .any(|queued| queued.command_id == steering.queued_prompt_id)
            })
            .map(|steering| mj_core::archive::CanonicalUncertainSteering {
                command_id: steering.command_id,
                active_prompt_id: steering.active_prompt_id,
                queued_prompt_id: steering.queued_prompt_id,
                message: steering.message,
            }),
        None => archived
            .and_then(|archive| archive.uncertain_steering.as_ref())
            .filter(|steering| {
                canonical
                    .queued_prompts
                    .iter()
                    .any(|queued| queued.command_id == steering.queued_prompt_id)
            })
            .cloned(),
    };
    Ok((canonical, lost))
}

/// Tell the person which queued mailbox wakes a recovered parent left out.
fn report_lost_wakes(executor: &impl CommandExecutor, session_id: &str, lost: &[String]) {
    if lost.is_empty() {
        return;
    }
    tracing::warn!(
        session_id,
        lost = ?lost,
        "queued mailbox wakes left with their worker; they are not in the recovered queue"
    );
    executor.notify_notice(&super::super::checkpoint::lost_wakes_notice(
        lost.len(),
        "recovered",
        "only the stopped worker held their prompts",
    ));
}

impl Controller {
    async fn recover_parent_runtime_from_store(
        &mut self,
        session_id: &str,
        discard_queue: bool,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<MaterializedSession> {
        let (backend, root) = self.worker_placement(session_id)?;
        let dead = super::super::worker_binary::probe_worker_liveness(
            executor, &backend, session_id, &root,
        )?;
        ensure!(
            dead.status == 0 && String::from_utf8_lossy(&dead.stdout).trim() == "dead",
            "Parent runtime cannot be reconstructed while its worker may be live; everything was kept. Retry Resume."
        );
        let queue_policy = if discard_queue {
            mj_checkpoint::checkpoint::QueueRestorePolicy::Discard
        } else {
            mj_checkpoint::checkpoint::QueueRestorePolicy::Restore
        };
        let (canonical, lost_wakes) = current_parent_projection(session_id, None, queue_policy)?;
        let seed =
            mj_checkpoint::checkpoint::relay_seed_for_restore(&canonical, true, queue_policy)?;
        executor.begin_resumable_work()?;
        self.prepare_subagent_report_dir(session_id, &backend, executor)?;
        let staged = self.prepare_worker_files(
            session_id,
            &backend,
            &root,
            executor,
            super::super::worker_binary::LaunchHistory::Stored,
        )?;
        let workspace =
            super::super::environment::resume_checkout_directory(self, session_id, &backend)?;
        let path = |text: &str| {
            if matches!(
                backend,
                targets::TargetLocator::SshBare { .. } | targets::TargetLocator::AwsEc2 { .. }
            ) && !Path::new(text).is_absolute()
            {
                PathBuf::from("~").join(text)
            } else {
                PathBuf::from(text)
            }
        };
        let profile = self
            .config
            .named_profile(&self.state.sessions[session_id].last_profile)?;
        let spec = CheckpointRestoreSpec {
            archive_path: path(&root).join("resume-parent-recovery.hel.zip"),
            workspace_root: path(&workspace),
            report_root: None,
            relay_root: path(&root),
            harness_home: path(&super::super::target_profile_home(
                &backend, session_id, profile,
            )),
            restore_repositories: false,
            restore_native: false,
            queue_policy,
            primary_repository_root: None,
        };
        let staging = tempfile::tempdir()?;
        let local_spec = staging.path().join("parent-store-spec.json");
        let local_seed = staging.path().join("parent-store-seed.json");
        std::fs::write(&local_spec, serde_json::to_vec(&spec)?)?;
        std::fs::write(&local_seed, serde_json::to_vec(&seed)?)?;
        let remote_spec = format!("{root}/resume-parent-recovery.json");
        let remote_seed = format!("{root}/resume-parent-current-seed.json");
        super::super::checkpoint::upload_checkpoint_spec(
            executor,
            &backend,
            session_id,
            &local_spec,
            &remote_spec,
        )?;
        super::super::checkpoint::upload_checkpoint_spec(
            executor,
            &backend,
            session_id,
            &local_seed,
            &remote_seed,
        )?;
        execute_checked(
            executor,
            targets::command_on_locator(
                SshTrafficClass::Bulk,
                &backend,
                session_id,
                vec![
                    format!("{root}/hel"),
                    "worker".into(),
                    "restore-checkpoint".into(),
                    "--spec".into(),
                    remote_spec,
                    "--missing-parent".into(),
                    "--relay-seed".into(),
                    remote_seed,
                ],
                "rebuild missing parent relay from durable state",
            )?,
        )?;
        report_lost_wakes(executor, session_id, &lost_wakes);
        executor.end_resumable_work("start reconstructed parent runtime")?;
        Box::pin(self.repair_existing_environment(
            session_id,
            RetainedWorker::Installed(staged),
            discard_queue,
            executor,
        ))
        .await
    }
}

#[cfg(test)]
// Hard-won: live restore rejected per-repository Git metadata during preflight.
#[test]
fn mirror_restore_preflight_reads_repository_parts() {
    use mj_core::relay::{GitCapture, SyncType};
    let dir = tempfile::tempdir().unwrap();
    let mut files = Vec::new();
    let metadata = br#"{"origin_url":"https://example.com/repo.git","object_format":"sha1","notices":[],"head":{"Detached":"abc"},"refs":{},"branch_tracking":{},"stash":[],"working_state":null,"working_state_skipped":false,"has_uncommitted_state":false,"worktrees":[],"initialized_submodules":[],"index_gitlinks":[],"remote_refs_stale":false,"prerequisites":[]}"#;
    for id in ["origin", "second"] {
        for (name, bytes) in [
            ("metadata.json", metadata.as_slice()),
            (
                "checkout.json",
                br#"{"checkout_subdirectory":null}"#.as_slice(),
            ),
        ] {
            let storage = format!("{id}-{name}");
            std::fs::write(dir.path().join(&storage), bytes).unwrap();
            files.push(mj_checkpoint::mirror::ManifestFile {
                path: format!("git/{id}/{name}"),
                sync_type: SyncType::WholeFile,
                inode: None,
                storage: storage.into(),
                len: bytes.len() as u64,
                sha256: None,
                chunk_hashes: vec![],
                tail_sha256: None,
                page_size: None,
                page_hashes: vec![],
                patches: vec![],
            });
        }
    }
    let manifest = mj_checkpoint::mirror::Manifest {
        files,
        repositories_covered: vec!["origin".into(), "second".into()],
        primary_repository: Some("origin".into()),
        worker_fields_ordinal: 1,
        trigger: "test".into(),
        git: GitCapture::Captured,
        git_ordinal: Some(1),
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    validate_mirror_git_preflight(
        dir.path(),
        &manifest,
        None,
        None,
        None,
        "test",
        &ProcessExecutor,
    )
    .unwrap();
    let mut incomplete = manifest.clone();
    incomplete
        .files
        .retain(|f| f.path != "git/second/checkout.json");
    assert!(
        validate_mirror_git_preflight(
            dir.path(),
            &incomplete,
            None,
            None,
            None,
            "test",
            &ProcessExecutor
        )
        .is_err()
    );
}
