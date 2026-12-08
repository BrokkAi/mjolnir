use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Barrier, Mutex};

use anyhow::Result;

use crate::controller::test_support::{
    FIXTURE_FETCH_URL, IsolatedTest, RefusingExecutor, checkout_with_network_remote,
    checkpoint_test_session, committed_repository, local_bundle, managed_worktree_session,
    network_remote_for, raw_session_on, resume_compatibility_config, test_name,
    write_checkpoint_archive_with_native_state, write_checkpoint_gate_archive,
};
#[cfg(unix)]
use crate::controller::test_support::{FixtureRemoteExecutor, managed_clone_session, test_git};
use crate::controller::{Controller, SessionResumeOptions};
use mj_checkpoint::archive::{GitCommandRunner, verify_archive_streaming};
use mj_core::config::{
    Config, ContainerTemplate as ConfigContainer, HarnessProfile, ProjectBundle, ProjectRepository,
    TargetTemplate,
};
use mj_core::state::{SessionRecord, SessionState, State, TargetLocator};
use mj_transcript::projection::materialized_session_from_canonical;

use crate::targets::{CommandExecutor, CommandOutput, CommandSpec, ProcessExecutor};

use super::*;

#[cfg(unix)]
#[test]
fn originless_clone_mirror_verifies_and_restores_on_its_source_host() {
    use mj_core::relay::{GitCapture, SyncType};
    let source = committed_repository();
    let session =
        crate::controller::test_support::managed_clone_session(source.path(), "local-mirror");
    let worktree = session.managed_worktree.as_deref().unwrap();
    let checkout = &worktree.worktree_root;
    test_git(checkout, &["config", "user.name", "Tests"]);
    test_git(checkout, &["config", "user.email", "tests@example.invalid"]);
    std::fs::write(checkout.join("nested/file.txt"), "committed\n").unwrap();
    test_git(checkout, &["add", "nested/file.txt"]);
    test_git(checkout, &["commit", "-m", "work"]);
    let head = test_git(checkout, &["rev-parse", "HEAD"]);
    std::fs::write(checkout.join("nested/file.txt"), "dirty\n").unwrap();
    let mirror = tempfile::tempdir().unwrap();
    let snapshot = mj_checkpoint::snapshot::capture_live_workspace_snapshot(
        &SystemGit,
        checkout,
        &mirror.path().join("pack"),
        Some(source.path().to_string_lossy().into_owned()),
        None,
    )
    .unwrap();
    let metadata = serde_json::to_vec(&snapshot.metadata).unwrap();
    let parts = [
        ("metadata.json", metadata),
        (
            "checkout.json",
            b"{\"checkout_subdirectory\":null}".to_vec(),
        ),
    ];
    let files = parts
        .into_iter()
        .map(|(name, bytes)| {
            std::fs::write(mirror.path().join(name), &bytes).unwrap();
            mj_checkpoint::mirror::ManifestFile {
                path: format!("git/{name}"),
                storage: name.into(),
                sync_type: SyncType::WholeFile,
                inode: None,
                len: bytes.len() as u64,
                sha256: None,
                chunk_hashes: vec![],
                tail_sha256: None,
                page_size: None,
                page_hashes: vec![],
                patches: vec![],
            }
        })
        .collect();
    let manifest = mj_checkpoint::mirror::Manifest {
        files,
        repositories_covered: vec!["project".into()],
        primary_repository: Some("project".into()),
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: GitCapture::Captured,
        git_ordinal: Some(0),
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    validate_mirror_git_preflight(
        mirror.path(),
        &manifest,
        Some(worktree),
        Some(&worktree.target),
        None,
        "test",
        &ProcessExecutor,
    )
    .unwrap();
    let mut missing_source = worktree.clone();
    missing_source.source_repository = source.path().join("removed-source");
    validate_mirror_git_preflight(
        mirror.path(),
        &manifest,
        Some(&missing_source),
        Some(&worktree.target),
        None,
        "test",
        &ProcessExecutor,
    )
    .unwrap();
    assert!(
        validate_mirror_git_preflight(
            mirror.path(),
            &manifest,
            Some(worktree),
            None,
            None,
            "test",
            &ProcessExecutor
        )
        .is_err()
    );
    assert!(
        validate_snapshot_origin(
            SnapshotOrigin::Configured(source.path().to_str().unwrap()),
            &["0000000000000000000000000000000000000001".into()],
            Some(worktree),
            Some(&worktree.target),
            &ProcessExecutor,
        )
        .is_err()
    );
    let retained = mj_checkpoint::mirror::Manifest {
        files: vec![],
        repositories_covered: vec![],
        primary_repository: Some("project".into()),
        git: GitCapture::Retained {
            checkout: checkout.clone(),
        },
        git_ordinal: None,
        retained_checkouts: [("project".into(), checkout.clone())].into_iter().collect(),
        ..manifest.clone()
    };
    validate_mirror_git_preflight(
        mirror.path(),
        &retained,
        Some(worktree),
        Some(&worktree.target),
        Some((&worktree.target, checkout)),
        "local-mirror",
        &ProcessExecutor,
    )
    .unwrap();
    let error = validate_mirror_git_preflight(
        mirror.path(),
        &retained,
        Some(worktree),
        None,
        Some((&worktree.target, checkout)),
        "local-mirror",
        &ProcessExecutor,
    )
    .unwrap_err();
    assert!(format!("{error:#}").contains("this repository has no remote; resume on local-mirror"));
    let restored = source.path().join("restored");
    test_git(
        source.path(),
        &[
            "clone",
            "--no-checkout",
            source.path().to_str().unwrap(),
            restored.to_str().unwrap(),
        ],
    );
    mj_checkpoint::snapshot::restore_workspace_snapshot(&SystemGit, &snapshot, &restored).unwrap();
    assert_eq!(test_git(&restored, &["rev-parse", "HEAD"]), head);
    assert_eq!(
        std::fs::read(restored.join("nested/file.txt")).unwrap(),
        b"dirty\n"
    );
    std::fs::remove_dir_all(checkout).unwrap();
    assert!(
        validate_mirror_git_preflight(
            mirror.path(),
            &retained,
            Some(worktree),
            Some(&worktree.target),
            Some((&worktree.target, checkout)),
            "local-mirror",
            &ProcessExecutor,
        )
        .is_err()
    );
}

#[cfg(unix)]
#[test]
fn local_file_origin_probes_the_path_git_clones() {
    let source = committed_repository();
    let session = managed_clone_session(source.path(), "file-origin-probe");
    let worktree = session.managed_worktree.as_deref().unwrap();
    let head = test_git(source.path(), &["rev-parse", "HEAD"]);
    let outer = tempfile::tempdir().unwrap();
    let nested = outer.path().join("nested");
    let elsewhere = nested.join("elsewhere");
    std::fs::create_dir_all(&elsewhere).unwrap();
    // URL parsing drops `session/..` and would name this decoy repository.
    // Git follows the symlink to `nested/elsewhere`, so `session/..` is
    // `nested` and the clone comes from `nested/origin.git`.
    let decoy = outer.path().join("origin.git");
    let output = Command::new("git")
        .args(["init", "--bare"])
        .arg(&decoy)
        .output()
        .unwrap();
    assert!(output.status.success());
    test_git(
        source.path(),
        &["push", decoy.to_str().unwrap(), "HEAD:refs/heads/master"],
    );
    std::os::unix::fs::symlink(&elsewhere, outer.path().join("session")).unwrap();
    let url = format!("file://{}/session/../origin.git", outer.path().display());
    let error = validate_snapshot_origin(
        SnapshotOrigin::Configured(&url),
        std::slice::from_ref(&head),
        Some(worktree),
        Some(&worktree.target),
        &ProcessExecutor,
    )
    .unwrap_err();
    assert!(format!("{error:#}").contains("unavailable"), "{error:#}");

    let real = nested.join("origin.git");
    let output = Command::new("git")
        .args(["init", "--bare"])
        .arg(&real)
        .output()
        .unwrap();
    assert!(output.status.success());
    test_git(
        source.path(),
        &["push", real.to_str().unwrap(), "HEAD:refs/heads/master"],
    );
    validate_snapshot_origin(
        SnapshotOrigin::Configured(&url),
        &[head],
        Some(worktree),
        Some(&worktree.target),
        &ProcessExecutor,
    )
    .unwrap();
}

#[cfg(unix)]
#[test]
fn local_origin_replaced_by_a_plain_directory_refuses() {
    let source = committed_repository();
    let session = managed_clone_session(source.path(), "plain-origin");
    let worktree = session.managed_worktree.as_deref().unwrap();
    let head = test_git(source.path(), &["rev-parse", "HEAD"]);
    let plain = source.path().join("plain");
    std::fs::create_dir(&plain).unwrap();
    let error = validate_snapshot_origin(
        SnapshotOrigin::Configured(plain.to_str().unwrap()),
        &[head],
        Some(worktree),
        Some(&worktree.target),
        &ProcessExecutor,
    )
    .unwrap_err();
    assert!(format!("{error:#}").contains("unavailable"), "{error:#}");
}

#[cfg(unix)]
#[test]
fn local_origin_prerequisites_use_one_batch_probe() {
    #[derive(Default)]
    struct RecordingProcessExecutor {
        commands: Mutex<Vec<CommandSpec>>,
    }

    impl CommandExecutor for RecordingProcessExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.commands.lock().unwrap().push(command.clone());
            ProcessExecutor.execute(command)
        }
    }

    let source = committed_repository();
    let session = managed_clone_session(source.path(), "batched-prerequisites");
    let worktree = session.managed_worktree.as_deref().unwrap();
    let head = test_git(source.path(), &["rev-parse", "HEAD"]);
    let tree = test_git(source.path(), &["rev-parse", "HEAD^{tree}"]);
    let executor = RecordingProcessExecutor::default();
    validate_snapshot_origin(
        SnapshotOrigin::Configured(source.path().to_str().unwrap()),
        &[head, tree],
        Some(worktree),
        Some(&worktree.target),
        &executor,
    )
    .unwrap();
    let commands = executor.commands.lock().unwrap();
    let probes = commands
        .iter()
        .filter(|command| command.args.iter().any(|arg| arg == "cat-file"))
        .collect::<Vec<_>>();
    assert_eq!(probes.len(), 1, "{commands:?}");
    assert_eq!(
        probes[0]
            .args
            .iter()
            .filter(|arg| *arg == "--batch-check=%(objectname) %(objecttype)")
            .count(),
        1
    );
}

#[cfg(unix)]
#[test]
fn local_origin_missing_a_prerequisite_refuses_with_its_name() {
    let source = committed_repository();
    let session = managed_clone_session(source.path(), "missing-prerequisite");
    let worktree = session.managed_worktree.as_deref().unwrap();
    let head = test_git(source.path(), &["rev-parse", "HEAD"]);
    let missing = "0000000000000000000000000000000000000001".to_owned();
    let error = validate_snapshot_origin(
        SnapshotOrigin::Configured(source.path().to_str().unwrap()),
        &[head, missing.clone()],
        Some(worktree),
        Some(&worktree.target),
        &ProcessExecutor,
    )
    .unwrap_err();
    let text = format!("{error:#}");
    assert!(text.contains("missing required Git objects"), "{text}");
    assert!(text.contains(&missing), "{text}");
}

fn isolated_restore_source_test(name: &str) -> bool {
    const CHILD: &str = "MJ_RESTORE_SOURCE_ISOLATED_TEST";
    if std::env::var_os(CHILD).is_some() {
        return true;
    }
    let dir = tempfile::tempdir().unwrap();
    let test = IsolatedTest::new(test_name(module_path!(), name))
        .env(CHILD, "1")
        .isolated_store(dir.path());
    // These tests drive the Unix stand-in worker.
    #[cfg(unix)]
    let test = if matches!(
        name,
        "removed_raw_host_previews_the_selected_mirror_without_a_source_probe"
            | "lost_raw_legacy_archive_restores_history_on_fresh_origin"
            | "a_local_checkout_resuming_into_a_container_preflights_its_conversion"
    ) {
        test.env(
            "MJ_WORKER_BINARY",
            mj_core::test_hooks::fake_worker_dispatcher(),
        )
    } else {
        test
    };
    test.run();
    false
}

#[tokio::test]
async fn mirror_handoff_failure_keeps_receipts_until_projection_restore_commits() {
    if !isolated_restore_source_test(
        "mirror_handoff_failure_keeps_receipts_until_projection_restore_commits",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let id = "mirror-handoff-recipient";
    let mut session = checkpoint_test_session(id);
    session.state = SessionState::Running;
    crate::database::save_session(&session).unwrap();
    crate::database::save_materialized_session(&MaterializedSession::empty(id)).unwrap();
    let generation = crate::database::read_projection_generation(id).unwrap();
    let event = mj_core::mailbox::MailboxEvent {
        key: "subagent-message-mirror-handoff".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "hello".into(),
        },
    };
    crate::database::enqueue_peer_mailbox_event(
        &event.key,
        id,
        &serde_json::to_string(&event).unwrap(),
        true,
        true,
        "peer",
    )
    .unwrap();
    let command = mj_core::mailbox::mailbox_command_id(&event.key);
    crate::database::mark_mailbox_event_accepted_for_attempt(&event.key, &command, 26, "peer")
        .unwrap();
    let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    connection.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,26,1)", rusqlite::params![id,event.key]).unwrap();
    let receipt_present = || {
        connection.query_row("SELECT EXISTS(SELECT 1 FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2)", rusqlite::params![id,event.key], |row| row.get::<_,bool>(0)).unwrap()
    };
    let canonical = claude_prior_snapshot();
    let cancellation = CancellationToken::new();
    cancellation.cancel();
    assert!(
        utility_handoff_while_cancellable(
            id,
            &Config::default(),
            &canonical,
            None,
            0,
            &RefusingExecutor("handoff cancelled"),
            cancellation
        )
        .await
        .is_err()
    );
    assert!(receipt_present());
    assert_eq!(
        crate::database::read_projection_generation(id).unwrap(),
        generation
    );
    assert_eq!(
        crate::database::mailbox_delivery_state(id, &event.key).unwrap(),
        crate::database::MailboxDeliveryState::Accepted(26)
    );

    let projection = MaterializedSession::empty(id);
    let build = mj_core::runtime::spawn(async move { Ok(projection) });
    let mailbox = (mj_core::archive::CanonicalMailbox::default(), 20);
    restore_archive_projection(id, &canonical, Some(build), false, false, Some(&mailbox))
        .await
        .unwrap();
    assert_eq!(
        crate::database::read_projection_generation(id).unwrap(),
        generation + 1
    );
    assert!(!receipt_present());
    assert_eq!(
        crate::database::mailbox_delivery_state(id, &event.key).unwrap(),
        crate::database::MailboxDeliveryState::Pending
    );
}

const CLAUDE_PRIOR_TRANSCRIPT: &str = r#"{"type":"user","message":{"content":"work"}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-a"}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-a"}]}}
{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:00:00Z"}
{"type":"user","isCompactSummary":true,"timestamp":"2026-01-01T00:00:01Z","message":{"content":"native prior state"}}
"#;

const ANTIGRAVITY_PRIOR_TRANSCRIPT: &str = r#"{"type":"USER_INPUT","status":"DONE","content":"work"}
{"type":"PLANNER_RESPONSE","status":"DONE","content":"answer","thinking":"hidden"}
{"type":"CHECKPOINT","status":"DONE","content":"native antigravity state"}
"#;

#[test]
fn multi_repo_live_mirror_restore_selects_newest_complete_source() {
    const CHILD: &str = "MJ_MIRROR_SELECT_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let dir = tempfile::tempdir().unwrap();
        let name = test_name(
            module_path!(),
            "multi_repo_live_mirror_restore_selects_newest_complete_source",
        );
        IsolatedTest::new(name)
            .env(CHILD, "1")
            .isolated_store(dir.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut session = checkpoint_test_session("mirror-select");
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session.clone());
    crate::database::save_state(&state).unwrap();
    let mut config = Config::default();
    let mut bundle = local_bundle(Path::new("/project"));
    bundle.repositories.push(ProjectRepository {
        id: "second".into(),
        destination: "second".into(),
        ..bundle.repositories[0].clone()
    });
    config.bundles.insert(session.bundle_id.clone(), bundle);
    let mut manifest = mj_checkpoint::mirror::Manifest {
        files: crate::controller::test_support::mirror_git_parts(
            &session.id,
            &["project", "second"],
        ),
        repositories_covered: vec!["project".into(), "second".into()],
        primary_repository: None,
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: mj_core::relay::GitCapture::Borrowed,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: Vec::new(),
    };
    crate::database::publish_generation(
        &session.id,
        1,
        0,
        "one",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    let generation = crate::database::load_published_generation(&session.id)
        .unwrap()
        .unwrap();
    assert_eq!(
        mirror_restore_notice(&SelectedMirror::from(&generation)),
        Some(format!(
            "Restored from the live checkpoint taken at {}; work after that time isn't included.",
            generation.published_at
        ))
    );
    let mut sealed = generation.clone();
    sealed.is_sealed = true;
    assert!(mirror_restore_notice(&SelectedMirror::from(&sealed)).is_none());
    let missing = mirror_missing_repositories(&session, &config, &generation).unwrap();
    assert!(missing.is_empty());
    assert!(mirror_missing_repositories_notice(&missing).is_none());
    let mut raw_session = session.clone();
    raw_session.project_directory = Some("/project".into());
    let mut raw_config = config.clone();
    let raw_bundle = raw_config.bundles.get_mut(&session.bundle_id).unwrap();
    raw_bundle.primary_repo = "renamed-primary".into();
    raw_bundle.repositories[0].id = "renamed-primary".into();
    assert!(
        mirror_missing_repositories(&raw_session, &raw_config, &generation)
            .unwrap()
            .is_empty()
    );

    session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
        archive_path: "archive".into(),
        sha256: "a".repeat(64),
        created_at: "2000-01-01T00:00:00Z".into(),
        event_frontier: 0,
    }));
    assert!(matches!(
        select_restore_source(&session, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .source,
        RestoreSource::Mirror(_)
    ));
    let mut recovery_controller = Controller {
        config: config.clone(),
        state: State::default(),
    };
    recovery_controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    let mirror_plan = move_recovery_source(&recovery_controller, &session.id).unwrap();
    assert!(mirror_plan.notice.live_checkpoint);
    session.checkpoint.as_mut().unwrap().created_at = "9999-01-01T00:00:00Z".into();
    assert!(matches!(
        select_restore_source(&session, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .source,
        RestoreSource::Mirror(_)
    ));
    recovery_controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    let legacy_plan = move_recovery_source(&recovery_controller, &session.id).unwrap();
    assert!(legacy_plan.notice.live_checkpoint);
    session.checkpoint.as_mut().unwrap().created_at = "2000-01-01T00:00:00Z".into();
    manifest.repositories_covered = vec!["project".into()];
    crate::database::publish_generation(
        &session.id,
        2,
        0,
        "two",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    assert!(matches!(
        select_restore_source(&session, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .source,
        RestoreSource::Mirror(_)
    ));
    manifest.repositories_covered.clear();
    manifest.git_capture_times = Some(Default::default());
    crate::database::publish_generation(
        &session.id,
        3,
        0,
        "three",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    assert!(matches!(
        select_restore_source(&session, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .source,
        RestoreSource::Mirror(_)
    ));
    manifest.repositories_covered = vec!["project".into()];
    crate::database::publish_generation(
        &session.id,
        4,
        0,
        "four",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    session.checkpoint = None;
    let RestoreSource::Mirror(generation) =
        select_restore_source(&session, &config, RestoreScope::FullRestore, None)
            .unwrap()
            .source
    else {
        panic!("mirror-only session must remain recoverable")
    };
    let owner = checkpoint_test_session("checkout-owner");
    let borrowed = mj_core::state::Checkout::Borrowed {
        owner: &owner,
        checkout: Box::new(mj_core::state::Checkout::ManagedWorkspace),
    };
    assert_eq!(
        ensure_mirror_checkout_owned(&RestoreSource::Mirror(generation.clone()), &borrowed)
            .unwrap_err()
            .to_string(),
        "this sub-agent shares its parent's checkout and can't be restored on its own"
    );
    let mut controller = Controller {
        config: config.clone(),
        state: State::default(),
    };
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    controller
        .state
        .environment_owners
        .insert(session.id.clone(), "missing-owner".into());
    assert_eq!(
        controller
            .ensure_mirror_session_owned(&RestoreSource::Mirror(generation.clone()), &session.id)
            .unwrap_err()
            .to_string(),
        "this sub-agent shares its parent's checkout and can't be restored on its own"
    );
    let missing = mirror_missing_repositories(
        &session,
        &config,
        &crate::database::load_published_generation(&session.id)
            .unwrap()
            .unwrap(),
    )
    .unwrap();
    assert_eq!(missing, vec!["second"]);
    assert_eq!(
        mirror_missing_repositories_notice(&missing).as_deref(),
        Some("The mirror did not restore these repositories: second.")
    );

    let mut legacy = checkpoint_test_session("legacy-only-select");
    legacy.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
        archive_path: "legacy-archive".into(),
        sha256: "b".repeat(64),
        created_at: "2000-01-01T00:00:00Z".into(),
        event_frontier: 0,
    }));
    assert!(
        select_restore_source(&legacy, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .into_source()
            .is_err()
    );
}

#[test]
fn restore_source_verification_falls_back_and_reports_every_failure() {
    if !isolated_restore_source_test(
        "restore_source_verification_falls_back_and_reports_every_failure",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let dir = tempfile::tempdir().unwrap();
    let mut session = checkpoint_test_session("dddddddddddddddddddddddddddddddd");
    let mut config = Config::default();
    config.bundles.insert(
        session.bundle_id.clone(),
        local_bundle(Path::new("/project")),
    );
    use sha2::Digest;
    let fixture = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("tests/fixtures/legacy-untracked-checkpoint.hel.zip");
    let archive_path = dir.path().join("legacy.hel.zip");
    std::fs::copy(&fixture, &archive_path).unwrap();
    let archive = mj_core::state::CheckpointMetadata {
        sha256: mj_core::hex::lower_hex(sha2::Sha256::digest(
            std::fs::read(&archive_path).unwrap(),
        )),
        archive_path,
        created_at: "2000-01-01T00:00:00Z".into(),
        event_frontier: 0,
    };
    session.checkpoint = Some(Box::new(archive.clone()));
    crate::database::save_session(&session).unwrap();
    let mut manifest = mj_checkpoint::mirror::Manifest {
        files: vec![mj_checkpoint::mirror::ManifestFile {
            path: "native/missing".into(),
            sync_type: mj_core::relay::SyncType::WholeFile,
            inode: None,
            storage: "missing".into(),
            len: 1,
            sha256: None,
            chunk_hashes: vec![],
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        }],
        repositories_covered: vec!["project".into()],
        primary_repository: None,
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: mj_core::relay::GitCapture::Borrowed,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: Vec::new(),
    };
    // A checksum-valid mirror without seed fields must never outrank the archive
    // or qualify as a complete recovery copy for checkout retirement.
    let mut missing_fields = manifest.clone();
    missing_fields.files =
        crate::controller::test_support::mirror_git_parts(&session.id, &["project"]);
    missing_fields
        .files
        .retain(|file| file.path != "fields.json");
    crate::database::publish_generation(
        &session.id,
        1,
        0,
        "no-fields",
        &serde_json::to_string(&missing_fields).unwrap(),
        false,
    )
    .unwrap();
    let generation = crate::database::load_published_generation(&session.id)
        .unwrap()
        .unwrap();
    assert!(verify_published_mirror(&session.id, &generation).is_err());
    assert!(matches!(
        select_restore_source(&session, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .source,
        RestoreSource::LegacyArchive(_)
    ));
    let mut wrong_ordinal = missing_fields.clone();
    wrong_ordinal.files =
        crate::controller::test_support::mirror_git_parts(&session.id, &["project"]);
    wrong_ordinal.worker_fields_ordinal = 1;
    crate::database::publish_generation(
        &session.id,
        2,
        0,
        "wrong-ordinal",
        &serde_json::to_string(&wrong_ordinal).unwrap(),
        false,
    )
    .unwrap();
    let generation = crate::database::load_published_generation(&session.id)
        .unwrap()
        .unwrap();
    assert!(verify_published_mirror(&session.id, &generation).is_err());
    assert!(matches!(
        select_restore_source(&session, &config, RestoreScope::FullRestore, None,)
            .unwrap()
            .source,
        RestoreSource::LegacyArchive(_)
    ));
    for (ordinal, json) in [
        (3, serde_json::to_string(&manifest).unwrap()),
        (4, "{".to_owned()),
    ] {
        crate::database::publish_generation(&session.id, ordinal, 0, "bad", &json, false).unwrap();
        let selected =
            select_restore_source(&session, &config, RestoreScope::FullRestore, None).unwrap();
        assert!(matches!(selected.source, RestoreSource::LegacyArchive(_)));
        assert!(selected.missing_repositories.is_empty());
        let verified = selected.archive.unwrap();
        assert_eq!(
            verified.archive_path,
            archive.archive_path.canonicalize().unwrap()
        );
        let workspace = tempfile::tempdir().unwrap();
        let checkout = workspace.path().join("project");
        std::fs::create_dir(&checkout).unwrap();
        let git = |args: &[&str]| {
            let output = Command::new("git")
                .current_dir(&checkout)
                .env("GIT_AUTHOR_DATE", "1700000000 +0000")
                .env("GIT_COMMITTER_DATE", "1700000000 +0000")
                .args(args)
                .output()
                .unwrap();
            assert!(
                output.status.success(),
                "git {args:?}: {}",
                String::from_utf8_lossy(&output.stderr)
            );
        };
        git(&["init", "-b", "main"]);
        git(&["config", "core.autocrlf", "false"]);
        git(&["config", "user.name", "Fixture"]);
        git(&["config", "user.email", "fixture@example.test"]);
        std::fs::write(checkout.join("tracked.txt"), "base line\n").unwrap();
        git(&["add", "tracked.txt"]);
        git(&["commit", "-m", "initial base"]);
        mj_checkpoint::checkpoint::restore_repositories(
            &verified.archive_path,
            workspace.path(),
            &mj_checkpoint::archive::SystemGit,
        )
        .unwrap();
        assert_eq!(
            std::fs::read_to_string(checkout.join("feature.txt")).unwrap(),
            "committed legacy feature\n"
        );
        assert_eq!(selected.failures.len(), 1);
        assert!(selected.failures[0].contains("mirror"));
    }
    // Older records can have no configured bundle; the archive names its primary checkout.
    let legacy = select_restore_source(
        &session,
        &Config::default(),
        RestoreScope::FullRestore,
        None,
    )
    .unwrap();
    assert!(matches!(legacy.source, RestoreSource::LegacyArchive(_)));
    assert!(legacy.missing_repositories.is_empty());

    let mut plain_repo =
        crate::controller::test_support::network_checkpoint_repository(&session.id);
    plain_repo.metadata.plain_directory = true;
    plain_repo.metadata.remote_workspace = false;
    plain_repo.metadata.origin.clear();
    plain_repo.metadata.push_urls.clear();
    plain_repo.metadata.base_commit.clear();
    plain_repo.metadata.head_commit.clear();
    plain_repo.metadata.branch = None;
    let input = crate::controller::test_support::checkpoint_archive_input(
        &session.id,
        7,
        vec![plain_repo],
        Vec::new(),
    );
    let plain_dir = tempfile::tempdir().unwrap();
    let plain_archive = crate::controller::test_support::write_checkpoint_archive_input(
        plain_dir.path(),
        &session.id,
        &input,
    );
    let mut plain_session = session.clone();
    plain_session.checkpoint = Some(Box::new(plain_archive));
    let plain = select_restore_source(
        &plain_session,
        &Config::default(),
        RestoreScope::FullRestore,
        None,
    )
    .unwrap();
    assert!(matches!(plain.source, RestoreSource::LegacyArchive(_)));
    assert!(plain.missing_repositories.is_empty());

    // A newer, verifying mirror with no Git parts is partial; prefer the complete archive.
    manifest.files.clear();
    crate::database::publish_generation(
        &session.id,
        3,
        0,
        "partial",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    let preferred =
        select_restore_source(&session, &config, RestoreScope::FullRestore, None).unwrap();
    assert!(matches!(preferred.source, RestoreSource::LegacyArchive(_)));
    assert!(preferred.missing_repositories.is_empty());
    // Put an undecodable candidate back so the combined error names both sources.
    crate::database::publish_generation(&session.id, 4, 0, "bad-again", "{", false).unwrap();

    std::fs::write(&archive.archive_path, b"corrupt").unwrap();
    let error = select_restore_source(&session, &config, RestoreScope::FullRestore, None)
        .unwrap()
        .into_source()
        .unwrap_err();
    let detail = format!("{error:#}");
    assert!(
        detail.contains("archive") && detail.contains("mirror"),
        "{detail}"
    );

    session.checkpoint = None;
    let primary = config.bundles[&session.bundle_id].repositories[0].clone();
    config
        .bundles
        .get_mut(&session.bundle_id)
        .unwrap()
        .repositories
        .push(ProjectRepository {
            id: "second".into(),
            destination: "second".into(),
            ..primary
        });
    manifest.files = crate::controller::test_support::mirror_git_parts(&session.id, &["project"]);
    manifest.repositories_covered = vec!["project".into(), "second".into()];
    manifest.git = mj_core::relay::GitCapture::Captured;
    crate::database::publish_generation(
        &session.id,
        5,
        0,
        "partial",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    let selected =
        select_restore_source(&session, &config, RestoreScope::FullRestore, None).unwrap();
    assert!(matches!(selected.source, RestoreSource::Mirror(_)));
    assert_eq!(selected.missing_repositories, ["second"]);
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session.clone());
    state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());
    let controller = Controller {
        config: config.clone(),
        state,
    };
    let (_, templates) = controller
        .mirror_repository_templates(
            &session,
            selected.mirror.as_ref().unwrap().manifest(),
            &selected.missing_repositories,
        )
        .unwrap();
    assert_eq!(
        templates.iter().map(|r| r.id.as_str()).collect::<Vec<_>>(),
        ["project"]
    );
    assert_eq!(
        mirror_missing_repositories_notice(&selected.missing_repositories).as_deref(),
        Some("The mirror did not restore these repositories: second.")
    );
    let bundle = config.bundles[&session.bundle_id].clone();
    session.project = Some(Arc::new(mj_core::repository::ProjectBundleSnapshot {
        bundle,
        identities: Default::default(),
        network_sources: ["project", "second"]
            .into_iter()
            .map(|id| {
                (
                    id.to_owned(),
                    mj_core::remote_git::NetworkGitSource {
                        fetch_url: format!("https://example.com/{id}.git"),
                        push_urls: vec![],
                    },
                )
            })
            .collect(),
        plain_directories: Default::default(),
    }));
    manifest.history_only = true;
    let (_, templates) = controller
        .mirror_repository_templates(&session, &manifest, &[])
        .unwrap();
    assert_eq!(templates.len(), 2);
    for template in templates {
        assert!(template.review_refs_metadata_only);
        assert_eq!(
            template.origin,
            format!("https://example.com/{}.git", template.id)
        );
    }
    session.project = None;
    config.bundles.clear();
    let unknown =
        select_restore_source(&session, &config, RestoreScope::FullRestore, None).unwrap();
    assert!(matches!(unknown.source, RestoreSource::Mirror(_)));
    assert!(unknown.missing_repositories.is_empty());
}

fn antigravity_prior_snapshot() -> Arc<CanonicalSessionSnapshot> {
    use mj_checkpoint::archive::CanonicalTranscriptBody;
    use serde_json::json;

    let mut snapshot = Arc::unwrap_or_clone(claude_prior_snapshot());
    snapshot.transcript[1].body = CanonicalTranscriptBody::Agent {
        chunks: vec![json!({"content":{"type":"text","text":"answer"}})],
        streaming: false,
    };
    snapshot.transcript[1].latest_content_event_ordinal = Some(2);
    Arc::new(snapshot)
}

fn claude_prior_snapshot() -> Arc<CanonicalSessionSnapshot> {
    use mj_checkpoint::archive::{
        CanonicalExecutionState, CanonicalSessionState, CanonicalTranscriptBody,
        CanonicalTranscriptItem,
    };
    use serde_json::json;

    let transcript = [
        CanonicalTranscriptBody::User {
            content: vec![json!({"type":"text","text":"work"})],
        },
        CanonicalTranscriptBody::Tool {
            call: json!({"toolCallId":"tool-a","title":"Run","kind":"execute","status":"completed"}),
            terminal_outputs: Vec::new(),
            terminal_refs: Vec::new(),
            presentation: None,
        },
    ]
    .into_iter()
    .enumerate()
    .map(|(index, body)| CanonicalTranscriptItem {
        stable_id: format!("entry-{index}"),
        position: index as u64 + 1,
        latest_content_event_ordinal: None,
        created_at_ms: 1_767_225_000_000,
        last_changed_at_ms: 1_767_225_000_000,
        body,
    })
    .collect();
    Arc::new(CanonicalSessionSnapshot {
        uncertain_steering: None,
        pending_prompt_context: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        native_use_evidence: None,
        event_frontier: 10,
        event_frontier_digest: "a".repeat(64),
        session: CanonicalSessionState {
            execution: CanonicalExecutionState::Idle,
            last_activity_at_ms: None,
            session_title: None,
            configuration: Default::default(),
        },
        transcript,
        queued_prompts: Vec::new(),
        mailbox: None,
    })
}

#[tokio::test]
async fn claude_prior_reads_local_bare_profile_home() {
    let worker_root = tempfile::tempdir().unwrap();
    let project = worker_root.path().join("profile/projects/-work");
    std::fs::create_dir_all(&project).unwrap();
    std::fs::write(project.join("native-1.jsonl"), CLAUDE_PRIOR_TRANSCRIPT).unwrap();
    let target = targets::TargetLocator::LocalBare {
        worker_root: worker_root.path().to_str().unwrap().to_owned(),
    };

    let prior = native_prior_from_target_while_cancellable(
        "session-1",
        &target,
        HarnessKind::Claude,
        Some("native-1"),
        &claude_prior_snapshot(),
        &ProcessExecutor,
    )
    .await
    .unwrap()
    .expect("local transcript should align with the canonical prefix");
    assert_eq!(prior.summary, "native prior state");
    assert_eq!(prior.through_position, 1);
}

#[tokio::test]
async fn antigravity_prior_reads_local_bare_profile_home() {
    let worker_root = tempfile::tempdir().unwrap();
    let logs = worker_root
        .path()
        .join("profile/antigravity-cli/brain/native-1/.system_generated/logs");
    std::fs::create_dir_all(&logs).unwrap();
    std::fs::write(
        logs.join("transcript_full.jsonl"),
        ANTIGRAVITY_PRIOR_TRANSCRIPT,
    )
    .unwrap();
    let target = targets::TargetLocator::LocalBare {
        worker_root: worker_root.path().to_str().unwrap().to_owned(),
    };

    let prior = native_prior_from_target_while_cancellable(
        "session-1",
        &target,
        HarnessKind::Antigravity,
        Some("native-1"),
        &antigravity_prior_snapshot(),
        &ProcessExecutor,
    )
    .await
    .unwrap()
    .expect("local transcript should align with the canonical prefix");
    assert_eq!(prior.summary, "native antigravity state");
    assert_eq!(prior.through_position, 1);
}

#[tokio::test]
async fn native_prior_streams_remote_output_and_distinguishes_failure_from_cancellation() {
    const CHILD: &str = "MJ_NATIVE_PRIOR_REMOTE_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(crate::controller::test_support::test_name(
            module_path!(),
            "native_prior_streams_remote_output_and_distinguishes_failure_from_cancellation",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }

    #[derive(Clone, Copy)]
    enum ReadOutcome {
        Transcript,
        Missing,
        FailedStatus,
        TransportError,
        Cancelled,
    }

    struct RemoteTranscript {
        transcript: &'static str,
        script_marker: &'static str,
        outcome: ReadOutcome,
        started: std::cell::Cell<bool>,
    }

    impl CommandExecutor for RemoteTranscript {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, _command: &CommandSpec) -> Result<CommandOutput> {
            panic!("native transcript output must be streamed to the spool");
        }

        fn execute_to_file(
            &self,
            command: &CommandSpec,
            mut output: &std::fs::File,
        ) -> Result<CommandOutput> {
            use std::io::Write as _;

            assert!(!self.started.replace(true));
            assert_eq!(command.program, "ssh");
            assert_eq!(
                command.ssh_session.as_ref().unwrap().class,
                SshTrafficClass::Bulk
            );
            let remote = command.args.last().unwrap();
            assert!(remote.contains(".local/share/hel/profiles/session-1"));
            assert!(remote.contains("native-1"));
            assert!(remote.contains(self.script_marker));
            let (status, stderr) = match self.outcome {
                ReadOutcome::Transcript => {
                    output.write_all(self.transcript.as_bytes())?;
                    (0, Vec::new())
                }
                ReadOutcome::Missing => (0, Vec::new()),
                ReadOutcome::FailedStatus => {
                    // A failed command can leave a partial or even parseable spool.
                    output.write_all(self.transcript.as_bytes())?;
                    (1, b"read failed".to_vec())
                }
                ReadOutcome::TransportError => bail!("connection refused"),
                ReadOutcome::Cancelled => bail!("transfer interrupted"),
            };
            Ok(CommandOutput {
                status,
                stdout: Vec::new(),
                stderr,
            })
        }

        fn cancellation_requested(&self) -> bool {
            self.started.get() && matches!(self.outcome, ReadOutcome::Cancelled)
        }
    }

    let target = targets::TargetLocator::SshBare {
        ssh: targets::SshTarget {
            destination: "user@example.invalid".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: ".local/share/hel/workspaces/session-1".into(),
        worker_id: None,
    };
    for (harness_kind, transcript, script_marker, canonical, summary) in [
        (
            HarnessKind::Claude,
            CLAUDE_PRIOR_TRANSCRIPT,
            "/projects",
            claude_prior_snapshot(),
            "native prior state",
        ),
        (
            HarnessKind::Antigravity,
            ANTIGRAVITY_PRIOR_TRANSCRIPT,
            "transcript_full.jsonl",
            antigravity_prior_snapshot(),
            "native antigravity state",
        ),
    ] {
        for outcome in [
            ReadOutcome::Transcript,
            ReadOutcome::Missing,
            ReadOutcome::FailedStatus,
            ReadOutcome::TransportError,
            ReadOutcome::Cancelled,
        ] {
            let executor = RemoteTranscript {
                transcript,
                script_marker,
                outcome,
                started: std::cell::Cell::new(false),
            };
            let result = native_prior_from_target_while_cancellable(
                "session-1",
                &target,
                harness_kind,
                Some("native-1"),
                &canonical,
                &executor,
            )
            .await;
            assert!(executor.started.get());
            match outcome {
                ReadOutcome::Transcript => {
                    let prior = result.unwrap().expect("streamed transcript should align");
                    assert_eq!(prior.summary, summary);
                    assert_eq!(prior.through_position, 1);
                }
                ReadOutcome::Cancelled => {
                    let error = result.unwrap_err().to_string();
                    assert!(error.contains("operation cancelled while reading native compaction"));
                }
                _ => assert!(result.unwrap().is_none()),
            }
        }
    }
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn in_place_subagent_prompt_roster_uses_latest_child_state() {
    const CHILD: &str = "MJ_IN_PLACE_ROSTER_FRESHNESS_TEST_CHILD";
    let test_name = crate::controller::test_support::test_name(
        module_path!(),
        "in_place_subagent_prompt_roster_uses_latest_child_state",
    );
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name)
            .env(CHILD, "1")
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let parent_id = "0123456789abcdef0123456789abcdef";
    let mut parent = checkpoint_test_session(parent_id);
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    crate::database::save_session(&parent).unwrap();
    let child_directory = tempfile::tempdir().unwrap();
    let mut child = parent.clone();
    child.id = "fresh-child".into();
    child.state = SessionState::Running;
    child.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: child_directory.path().join(&child.id),
    }));
    let relation = mj_core::subagent::SubagentRecord {
        task_type: None,
        spawn_worktree: None,
        resume_with_parent: false,
        kind: mj_core::subagent::SubagentKind::Worker,
        reviewer_launch: None,
        child_session_id: child.id.clone(),
        parent_session_id: parent_id.into(),
        task_name: "inspect current child state".into(),
        profile_id: "claude".into(),
        model: None,
        effort: None,
        working_directory: PathBuf::new(),
        initial_prompt: "inspect current child state".into(),
        request_key: "fresh-child-request".into(),
        created_at: "2026-10-05T00:00:00Z".into(),
        noticed_turn: None,
        reported_finish: None,
        handback_tool: false,
        orchestrator: false,
    };
    crate::database::save_subagent_session(&child, &relation).unwrap();

    let (context, notice) = super::load_in_place_subagent_prompt_data(parent_id).unwrap();
    assert!(context.unwrap().contains("fresh-child; running"));
    assert!(notice.unwrap().contains("kept 1 sub-agent attached"));

    child.state = SessionState::Parked;
    crate::database::save_session(&child).unwrap();
    let (context, notice) = super::load_in_place_subagent_prompt_data(parent_id).unwrap();
    assert!(context.unwrap().contains("fresh-child; parked"));
    assert!(notice.unwrap().contains("kept 1 sub-agent attached"));
}

#[tokio::test]
async fn repairing_an_accepted_source_preserves_repository_ids_and_layout_across_reload() {
    const CHILD: &str = "MJ_ACCEPTED_SOURCE_REPAIR_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new("controller::resume::tests::repairing_an_accepted_source_preserves_repository_ids_and_layout_across_reload")
            .env(CHILD, "1").isolated_store(directory.path()).run();
        return;
    }
    struct SourceExists;
    impl CommandExecutor for SourceExists {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, _: &CommandSpec) -> Result<CommandOutput> {
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(id);
    session.state = SessionState::Stopped;
    session.checkpoint = Some(Box::new(
        crate::controller::test_support::write_network_checkpoint_archive(directory.path(), id, 0),
    ));
    let bundle = ProjectBundle {
        primary_repo: "project".into(),
        repositories: vec![ProjectRepository {
            id: "project".into(),
            github: Some("acme/original".into()),
            local: None,
            destination: "custom-layout".into(),
            git_ref: None,
            mbx_namespace: None,
        }],
    };
    let project = crate::project_catalog::snapshot(&bundle, &SourceExists, true).unwrap();
    session.project = Some(project.clone().into());
    crate::database::store_catalog_project("project", &project, true).unwrap();
    crate::database::save_session(&session).unwrap();
    let config = Config {
        bundles: BTreeMap::from([("project".into(), bundle)]),
        ..Config::default()
    };
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.into(), id.into())].into(),
            sessions: [(id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    assert!(matches!(
        controller
            .replace_resume_repository_origin(id, "project", "acme/moved", &SourceExists,)
            .await
            .unwrap(),
        ResumeRepositorySourcePreflight::Ready(_)
    ));
    let accepted = crate::database::load_session_record(id)
        .unwrap()
        .unwrap()
        .project
        .unwrap();
    assert_eq!(accepted.bundle.primary_repo, "project");
    assert_eq!(
        accepted.bundle.repositories[0].destination,
        PathBuf::from("custom-layout")
    );
    assert_eq!(
        accepted.network_sources["project"].fetch_url,
        "https://github.com/acme/moved.git"
    );
    assert_eq!(accepted.identities, project.identities);
}

/// A person choosing a container for a local session has to see what the
/// move does before it happens, and a person resuming the same session in
/// place must not be asked anything.
// Hard-won: c77d71fc3 review: a retained failed target skipped conversion confirmation.
// Resumes into a local Podman target, which only Linux hosts support.
#[cfg(target_os = "linux")]
#[tokio::test]
async fn a_local_checkout_resuming_into_a_container_preflights_its_conversion() {
    if !isolated_restore_source_test(
        "a_local_checkout_resuming_into_a_container_preflights_its_conversion",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    for failed in [true, false] {
        let (checkout, _remote_parent, remote) = checkout_with_network_remote();
        std::fs::write(checkout.path().join("untracked.txt"), "u".repeat(2048)).unwrap();
        let mut session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
        if failed {
            session.state = SessionState::Error;
            session.target = Some(Box::new(TargetLocator::LocalBare {
                worker_root: checkout.path().join("missing-worker"),
            }));
        }
        let mut config = resume_compatibility_config();
        config
            .bundles
            .insert(session.bundle_id.clone(), local_bundle(checkout.path()));
        let archive_directory = tempfile::tempdir().unwrap();
        session.checkpoint = Some(Box::new(write_checkpoint_gate_archive(
            archive_directory.path(),
            &session.id,
            3,
        )));
        let session_id = session.id.clone();
        let mut controller = Controller {
            config,
            state: State {
                environment_owners: [(session_id.clone(), session_id.clone())].into(),
                sessions: [(session_id.clone(), session)].into_iter().collect(),
                ..State::default()
            },
        };
        let executor = FixtureRemoteExecutor { remote };

        let converting = controller
            .preflight_resume_repository_sources(&session_id, "podman", &executor)
            .await
            .unwrap();
        let ResumeRepositorySourcePreflight::ConvertingRawCheckout { receipt, preview } =
            converting
        else {
            panic!("a container destination converts the checkout, got {converting:?}");
        };
        assert_eq!(receipt.session_id, session_id);
        assert_eq!(preview.fetch_url, FIXTURE_FETCH_URL);
        assert_eq!(preview.untracked_files, 1);
        assert!(preview.host_checkout_retained);

        assert!(
            matches!(
                controller
                    .preflight_resume_repository_sources(&session_id, "local-bare", &executor)
                    .await
                    .unwrap(),
                ResumeRepositorySourcePreflight::Ready(_)
            ),
            "resuming in place asks nothing"
        );
        if !failed {
            controller
                .state
                .sessions
                .get_mut(&session_id)
                .unwrap()
                .checkpoint = None;
            crate::database::save_state(&controller.state).unwrap();
            let mut files =
                crate::controller::test_support::mirror_git_parts(&session_id, &["project"]);
            files.retain(|file| !file.path.starts_with("git/"));
            let mut manifest = mj_checkpoint::mirror::Manifest {
                files,
                repositories_covered: vec![],
                primary_repository: None,
                worker_fields_ordinal: 0,
                trigger: "test".into(),
                git: mj_core::relay::GitCapture::Captured,
                git_ordinal: None,
                git_ordinals: Default::default(),
                retained_checkouts: Default::default(),
                git_capture_times: None,
                history_only: false,
                git_notices: vec![],
            };
            crate::database::publish_generation(
                &session_id,
                1,
                0,
                "one",
                &serde_json::to_string(&manifest).unwrap(),
                false,
            )
            .unwrap();
            let result = controller
                .preflight_resume_repository_sources(&session_id, "podman", &executor)
                .await
                .unwrap();
            let ResumeRepositorySourcePreflight::ConvertingRawCheckout { preview, .. } = result
            else {
                panic!("expected live conversion preview")
            };
            assert_eq!(preview.untracked_files, 1);
            assert!(preview.capture_description.is_none());

            // A different checkout with the same path on this daemon is not
            // a recovery source when the recorded remote host is gone.
            let record = controller.state.sessions.get_mut(&session_id).unwrap();
            record.state = SessionState::Error;
            record.target_template_id = "lost-host".into();
            record.machine_id = Some(mj_core::config::MachineId::new("lost-host").unwrap());
            record.target = Some(Box::new(TargetLocator::SshBare {
                host: "gone.example.test".into(),
                workspace: format!("/lost/{session_id}").into(),
                worker_id: None,
            }));
            record.published_mirror_at_ms = Some(1);
            crate::database::save_state(&controller.state).unwrap();
            crate::database::save_materialized_session(
                &mj_core::state::MaterializedSession::empty(&session_id),
            )
            .unwrap();
            let profile_dir = tempfile::tempdir().unwrap();
            controller.config.profiles.insert(
                "codex".into(),
                HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_dir.path()),
            );
            let loss = match super::super::environment::classify_target_loss(
                &controller,
                &session_id,
                &RefusingExecutor("unexpected source probe"),
            )
            .unwrap()
            {
                super::super::environment::TargetLossClassification::Lost(loss) => *loss,
                other => panic!("expected lost host: {other:?}"),
            };
            let error = crate::controller::test_support::worker_test_scope_async(
                &session_id,
                controller.resume_session_with_confirmed_loss(
                    &session_id,
                    "codex",
                    "podman",
                    SessionResumeOptions {
                        additional_mounts: None,
                        resource_allocation: None,
                        discard_queue: false,
                    },
                    None,
                    Some(loss),
                    &RefusingExecutor("unexpected source probe"),
                    || {},
                ),
            )
            .await
            .unwrap_err();
            assert!(
                format!("{error:#}").contains("no captured Git"),
                "{error:#}"
            );

            // A marker alone does not invent an origin or probe the lost path.
            manifest.history_only = true;
            crate::database::publish_generation(
                &session_id,
                2,
                0,
                "two",
                &serde_json::to_string(&manifest).unwrap(),
                false,
            )
            .unwrap();
            let error = controller
                .preflight_resume_repository_sources_with_token(
                    &session_id,
                    "podman",
                    None,
                    &RefusingExecutor("unexpected source probe"),
                )
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("no recorded network origin"),
                "{error:#}"
            );

            // The explicit marker changes a no-Git generation into a
            // deliberate history-only recovery, using only recorded origin.
            use sha2::Digest;
            std::fs::write(checkout.path().join("nested/file.txt"), "lost edit\n").unwrap();
            let fresh = tempfile::tempdir().unwrap();
            let fresh_checkout = fresh.path().join("origin");
            let clone = Command::new("git")
                .arg("clone")
                .arg(&executor.remote)
                .arg(&fresh_checkout)
                .output()
                .unwrap();
            assert!(
                clone.status.success(),
                "{}",
                String::from_utf8_lossy(&clone.stderr)
            );
            assert_eq!(
                std::fs::read_to_string(fresh_checkout.join("nested/file.txt")).unwrap(),
                "base\n"
            );
            let mut project = crate::project_catalog::snapshot(
                controller
                    .config
                    .bundles
                    .get(&controller.state.sessions[&session_id].bundle_id)
                    .unwrap(),
                &executor,
                false,
            )
            .unwrap();
            project.network_sources.insert(
                project.bundle.primary_repo.clone(),
                mj_core::remote_git::NetworkGitSource {
                    fetch_url: FIXTURE_FETCH_URL.into(),
                    push_urls: vec![],
                },
            );
            controller
                .state
                .sessions
                .get_mut(&session_id)
                .unwrap()
                .project = Some(Arc::new(project));
            crate::database::save_state(&controller.state).unwrap();
            let root =
                mj_core::config::DataLayout::current().session_mirror_build_dir(&session_id, "");
            let bytes = b"{\"type\":\"session_meta\"}\n";
            std::fs::write(root.join("history-native"), bytes).unwrap();
            manifest.files.push(mj_checkpoint::mirror::ManifestFile {
                path: "native/sessions/2026/08/09/rollout-native-session.jsonl".into(),
                storage: "history-native".into(),
                sync_type: mj_core::relay::SyncType::WholeFile,
                inode: None,
                len: bytes.len() as u64,
                sha256: Some(mj_core::hex::lower_hex(sha2::Sha256::digest(bytes))),
                chunk_hashes: vec![],
                tail_sha256: None,
                page_size: None,
                page_hashes: vec![],
                patches: vec![],
            });
            manifest.history_only = true;
            crate::database::publish_generation(
                &session_id,
                3,
                0,
                "three",
                &serde_json::to_string(&manifest).unwrap(),
                false,
            )
            .unwrap();
            let preview = controller
                .preflight_resume_repository_sources_with_token(
                    &session_id,
                    "podman",
                    None,
                    &RefusingExecutor("unexpected source probe"),
                )
                .unwrap();
            let ResumeRepositorySourcePreflight::ConvertingRawCheckout { preview, .. } = preview
            else {
                panic!("expected history-only preview")
            };
            assert!(
                preview
                    .capture_description
                    .as_deref()
                    .unwrap()
                    .contains("local changes cannot be recovered")
            );
            let selected = select_restore_source(
                &controller.state.sessions[&session_id],
                &controller.config,
                RestoreScope::FullRestore,
                None,
            )
            .unwrap();
            assert!(selected.missing_repositories.is_empty());
            let git_only = select_restore_source(
                &controller.state.sessions[&session_id],
                &controller.config,
                RestoreScope::GitOnly,
                None,
            )
            .unwrap();
            assert!(
                format!("{:#}", git_only.into_source().unwrap_err())
                    .contains("history-only mirror has no captured Git")
            );
            let generation = crate::database::load_published_generation(&session_id)
                .unwrap()
                .unwrap();
            assert!(
                !mirror_missing_repositories(
                    &controller.state.sessions[&session_id],
                    &controller.config,
                    &generation
                )
                .unwrap()
                .is_empty()
            );
            let conversion_source = mj_core::remote_git::NetworkGitSource {
                fetch_url: "https://example.com/current.git".into(),
                push_urls: vec!["https://example.com/push.git".into()],
            };
            let prepared =
                crate::controller::test_support::worker_test_scope_async(&session_id, async {
                    let owner = crate::worker_lifecycle::require(&session_id).unwrap();
                    let (gate, _) = owner.admission().gate_and_session();
                    let slot = gate.project_memory_sync_slot(&session_id);
                    let guard = slot.checkpoint().await;
                    controller
                        .prepare_mirror_archive(
                            &controller.state.sessions[&session_id],
                            &selected,
                            true,
                            Some(&conversion_source),
                            &guard,
                        )
                        .unwrap()
                })
                .await;
            let repository = &prepared.archive.manifest.repositories[0].metadata;
            assert!(repository.review_refs_metadata_only);
            assert_eq!(repository.origin, conversion_source.fetch_url);
            assert_eq!(repository.push_urls, conversion_source.push_urls);
            mj_checkpoint::checkpoint::restore_single_repository_into_checkout(
                &prepared.archive.path,
                &fresh_checkout,
                &SystemGit,
            )
            .unwrap();
            let home = tempfile::tempdir().unwrap();
            mj_checkpoint::checkpoint::restore_checkpoint(
                &mj_checkpoint::checkpoint::CheckpointRestoreSpec {
                    archive_path: prepared.archive.path.clone(),
                    workspace_root: home.path().into(),
                    report_root: None,
                    relay_root: home.path().join("relay"),
                    harness_home: home.path().join("native-home"),
                    restore_repositories: false,
                    restore_native: true,
                    queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
                    primary_repository_root: None,
                },
                &SystemGit,
            )
            .unwrap();
            assert_eq!(
                std::fs::read(
                    home.path()
                        .join("native-home/sessions/2026/08/09/rollout-native-session.jsonl")
                )
                .unwrap(),
                bytes
            );
            // Local Podman provisioning is supported only on Linux; the conversion
            // preflight and archive assertions above still run on other Unix hosts.
            #[cfg(target_os = "linux")]
            {
                struct StopAtProvisioning;
                impl CommandExecutor for StopAtProvisioning {
                    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
                        assert_eq!(command.program, "podman");
                        anyhow::bail!("reached destination provisioning")
                    }
                    fn execute_without_deadline(
                        &self,
                        command: &CommandSpec,
                    ) -> Result<CommandOutput> {
                        self.execute(command)
                    }
                    fn execute_with_stdin_without_deadline(
                        &self,
                        command: &CommandSpec,
                        _: &mut (dyn std::io::Read + Send),
                    ) -> Result<CommandOutput> {
                        self.execute(command)
                    }
                    fn cancellation_requested_without_deadline(&self) -> bool {
                        false
                    }
                    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                        mj_core::targets::DeadlinePause::none()
                    }
                }
                let accepted = std::sync::atomic::AtomicBool::new(false);
                let loss = match super::super::environment::classify_target_loss(
                    &controller,
                    &session_id,
                    &RefusingExecutor("unexpected source probe"),
                )
                .unwrap()
                {
                    super::super::environment::TargetLossClassification::Lost(loss) => *loss,
                    other => panic!("expected lost host: {other:?}"),
                };
                let outcome = crate::controller::test_support::worker_test_scope_async(
                    &session_id,
                    controller.resume_session_with_confirmed_loss(
                        &session_id,
                        "codex",
                        "podman",
                        SessionResumeOptions {
                            additional_mounts: None,
                            resource_allocation: None,
                            discard_queue: false,
                        },
                        None,
                        Some(loss),
                        &StopAtProvisioning,
                        || accepted.store(true, std::sync::atomic::Ordering::SeqCst),
                    ),
                )
                .await;
                assert!(accepted.load(std::sync::atomic::Ordering::SeqCst));
                let error = outcome.unwrap_err();
                assert!(
                    format!("{error:#}").contains("reached destination provisioning"),
                    "{error:#}"
                );
            }
        }
    }
}

const RESUME_ROLLBACK_TEST_CHILD: &str = "MJ_RESUME_ROLLBACK_TEST_CHILD";
const RETIRED_WORKTREE_RESUME_TEST_CHILD: &str = "MJ_RETIRED_WORKTREE_RESUME_TEST_CHILD";
const WORKER_PREFLIGHT_TEST_CHILD: &str = "MJ_WORKER_PREFLIGHT_TEST_CHILD";

/// Compaction costs minutes and paid model requests; resolving the worker
/// binary is local and costs microseconds. A cross-harness resume that
/// cannot produce a worker must say so before it compacts anything.
// Hard-won: 721bea6b94f2: a missing worker binary was discovered only after minutes of paid transcript compaction.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_resume_preflights_the_worker_binary_before_compacting() {
    // MJ_WORKER_BINARY, MJ_DATA_DIR, and MJ_CONFIG_DIR are process-global,
    // so run the half that sets them in an exact child test.
    if std::env::var_os(WORKER_PREFLIGHT_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::a_resume_preflights_the_worker_binary_before_compacting",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(WORKER_PREFLIGHT_TEST_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path().join("data"))
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            // Names a worker binary that is not there, which is how a
            // machine without an installed worker fails the same lookup.
            .env("MJ_WORKER_BINARY", directory.path().join("absent-worker"))
            .run();
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let archive_directory = data_directory.join("archives");
    std::fs::create_dir_all(&archive_directory).unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = write_checkpoint_gate_archive(&archive_directory, session_id, 7);
    let repository = committed_repository();
    let mut session = managed_worktree_session(repository.path(), session_id);
    session.checkpoint = Some(Box::new(checkpoint));

    let profile_home = data_directory.join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();
    let mut config = resume_compatibility_config();
    // The archive was written by Codex, so resuming onto Claude is a
    // cross-harness resume and would compact the transcript.
    config.profiles.insert(
        "claude".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Claude,
                profile_home,
            )
        },
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();

    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            session_id,
            controller.resume_session_controlled(
                session_id,
                "claude",
                "local-bare",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &ProcessExecutor,
            ),
        ))
        .unwrap_err();

    let detail = format!("{error:#}");
    assert!(
        detail.contains("preflight the worker binary before provisioning"),
        "{detail}"
    );
    assert!(detail.contains("absent-worker"), "{detail}");
    assert!(
        !detail.contains("compact the cross-harness handoff transcript"),
        "compaction must not run for a resume that cannot install a worker: {detail}"
    );
    assert_eq!(
        controller.state.sessions[session_id].state,
        SessionState::Stopped
    );
}

#[tokio::test]
async fn network_resume_ignores_host_history_but_an_explicit_raw_move_checks_it() {
    if !isolated_restore_source_test(
        "network_resume_ignores_host_history_but_an_explicit_raw_move_checks_it",
    ) {
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    session.checkpoint = Some(Box::new(
        super::super::test_support::write_network_checkpoint_archive(
            directory.path(),
            session_id,
            0,
        ),
    ));
    let mut config = resume_compatibility_config();
    config.bundles.insert(
        "project".into(),
        super::super::test_support::local_bundle(repository.path()),
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    assert!(matches!(
        controller
            .preflight_resume_repository_sources(session_id, "podman", &ProcessExecutor)
            .await
            .unwrap(),
        ResumeRepositorySourcePreflight::Ready(_)
    ));
    let result = controller
        .preflight_resume_repository_sources(session_id, "local-bare", &ProcessExecutor)
        .await
        .unwrap();
    let ResumeRepositorySourcePreflight::RepositoryMoved(mismatch) = result else {
        panic!("moving into a host checkout must detect its missing archive base");
    };
    assert_eq!(mismatch.missing_commit, "a".repeat(40));
    assert!(!repository.path().join(".mj/worktrees").exists());
    // Hard-won: 055d8a772 review: a stale locator hid source confirmation.
    struct MissingTarget;
    impl CommandExecutor for MissingTarget {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if command.purpose == "check for Mjolnir session container" {
                return Ok(CommandOutput {
                    status: 1,
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                });
            }
            ProcessExecutor.execute(command)
        }
    }
    let row = controller.state.sessions.get_mut(session_id).unwrap();
    row.state = SessionState::Error;
    row.target = Some(Box::new(TargetLocator::LocalPodman {
        container_id: targets::resource_name(session_id).unwrap(),
        workspace_storage: Default::default(),
        borrowed_from: None,
    }));
    assert!(matches!(
        controller
            .preflight_resume_repository_sources_with_token(
                session_id,
                "local-bare",
                None,
                &MissingTarget
            )
            .unwrap(),
        ResumeRepositorySourcePreflight::RepositoryMoved(_)
    ));
}

#[tokio::test]
async fn raw_in_place_preflight_does_not_require_its_synthetic_bundle() {
    if !isolated_restore_source_test("raw_in_place_preflight_does_not_require_its_synthetic_bundle")
    {
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(session_id);
    session.checkpoint = Some(Box::new(write_checkpoint_gate_archive(
        directory.path(),
        session_id,
        3,
    )));
    session.bundle_id = "remote-project-a66373eef659f856".into();
    session.target_template_id = "localhost".into();
    session.project_directory = Some("/mnt/optane/bifrost-fird".into());
    let controller = Controller {
        config: Config {
            targets: BTreeMap::from([("localhost".into(), TargetTemplate::LocalBare)]),
            // The raw checkout is still usable even though its synthetic
            // grouping bundle has disappeared from the config.
            bundles: BTreeMap::new(),
            ..Config::default()
        },
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };

    let preflight = controller
        .preflight_resume_repository_sources(
            session_id,
            "localhost",
            &RefusingExecutor("raw in-place preflight"),
        )
        .await
        .unwrap();
    let ResumeRepositorySourcePreflight::Ready(receipt) = preflight else {
        panic!("raw in-place resume unexpectedly needs a repository replacement");
    };
    assert!(controller.repository_source_receipt_is_current(session_id, &receipt, None));
}

#[test]
fn repository_preflight_distinguishes_the_original_source_from_a_reused_name() {
    fn git(repository: &Path, arguments: &[&str]) {
        let output = SystemGit
            .run(
                repository,
                &mj_checkpoint::archive::GitCommand {
                    arguments: arguments.iter().map(std::ffi::OsString::from).collect(),
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_eq!(
            output.status,
            0,
            "git {arguments:?}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    let directory = tempfile::tempdir().unwrap();
    let origin = directory.path().join("original");
    std::fs::create_dir(&origin).unwrap();
    git(&origin, &["init", "-q", "-b", "main"]);
    git(&origin, &["config", "user.name", "Hel Test"]);
    git(&origin, &["config", "user.email", "hel@example.test"]);
    git(&origin, &["commit", "--allow-empty", "-qm", "base"]);
    let source = directory.path().join("source");
    git(
        directory.path(),
        &["clone", "-q", origin.to_str().unwrap(), "source"],
    );
    git(&source, &["config", "user.name", "Hel Test"]);
    git(&source, &["config", "user.email", "hel@example.test"]);
    git(&source, &["commit", "--allow-empty", "-qm", "session"]);
    let snapshot = mj_checkpoint::archive::collect_git_snapshot(
        &SystemGit,
        &source,
        &mj_checkpoint::archive::GitCollectionSpec {
            id: "project".into(),
            relative_destination: "project".into(),
            history: mj_checkpoint::archive::GitHistoryMode::SessionDelta,
            origin_override: None,
        },
    )
    .unwrap();
    let configured = ProjectRepository {
        id: "project".into(),
        github: None,
        local: Some(origin.clone()),
        destination: "project".into(),
        git_ref: None,
        mbx_namespace: None,
    };
    assert_eq!(
        checkpoint_source_missing_commit(
            &configured,
            None,
            &CheckpointRepositoryBundle {
                metadata: snapshot.metadata.clone(),
                committed_bundle: snapshot.committed_bundle.clone(),
            },
            &ProcessExecutor,
            None,
        )
        .unwrap(),
        None
    );

    let replacement = directory.path().join("replacement");
    std::fs::create_dir(&replacement).unwrap();
    git(&replacement, &["init", "-q", "-b", "main"]);
    git(&replacement, &["config", "user.name", "Hel Test"]);
    git(&replacement, &["config", "user.email", "hel@example.test"]);
    git(
        &replacement,
        &["commit", "--allow-empty", "-qm", "different history"],
    );
    let configured = ProjectRepository {
        local: Some(replacement),
        ..configured
    };
    assert!(
        checkpoint_source_missing_commit(
            &configured,
            None,
            &CheckpointRepositoryBundle {
                metadata: snapshot.metadata,
                committed_bundle: snapshot.committed_bundle,
            },
            &ProcessExecutor,
            None,
        )
        .unwrap()
        .is_some()
    );
}

#[test]
fn repository_preflight_checks_independent_sources_concurrently_and_receipts_are_scoped() {
    if !isolated_restore_source_test(
        "repository_preflight_checks_independent_sources_concurrently_and_receipts_are_scoped",
    ) {
        return;
    }
    struct ConcurrentSourceExecutor {
        source_checks: Barrier,
    }

    impl CommandExecutor for ConcurrentSourceExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if command.purpose == "check checkpoint base commit" {
                self.source_checks.wait();
            }
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = write_checkpoint_gate_archive(directory.path(), session_id, 3);
    let repositories = ["one", "two"]
        .map(|id| ProjectRepository {
            id: id.into(),
            github: None,
            local: Some(PathBuf::from(format!("/origin/{id}"))),
            destination: id.into(),
            git_ref: None,
            mbx_namespace: None,
        })
        .to_vec();
    let mut session = checkpoint_test_session(session_id);
    session.checkpoint = Some(Box::new(checkpoint.clone()));
    let mut controller = Controller {
        config: Config {
            bundles: BTreeMap::from([(
                session.bundle_id.clone(),
                ProjectBundle {
                    primary_repo: "one".into(),
                    repositories: repositories.clone(),
                },
            )]),
            ..Config::default()
        },
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    let verified = ResumeRepositoryBundles {
        checkpoint_sha256: RestoreSourceId::LegacyArchive {
            sha256: checkpoint.sha256,
            created_at: checkpoint.created_at,
        }
        .receipt_key(),
        repositories: repositories
            .iter()
            .map(|repository| CheckpointRepositoryBundle {
                metadata: mj_checkpoint::archive::RepositoryMetadata {
                    origin_delta: None,
                    review_baseline_ref: None,
                    review_refs_metadata_only: false,
                    saved_refs: Default::default(),
                    stash_stack: Vec::new(),
                    git_operation: None,
                    push_urls: Vec::new(),
                    remote_workspace: false,
                    plain_directory: false,
                    id: repository.id.clone(),
                    relative_destination: repository.destination.clone(),
                    checkout_subdirectory: None,
                    origin: repository.source_label(),
                    base_commit: String::new(),
                    head_commit: if repository.id == "one" {
                        "a".repeat(40)
                    } else {
                        "b".repeat(40)
                    },
                    branch: Some("main".into()),
                },
                committed_bundle: Vec::new(),
            })
            .collect(),
    };
    let executor = ConcurrentSourceExecutor {
        source_checks: Barrier::new(2),
    };
    let pool = rayon::ThreadPoolBuilder::new()
        .num_threads(2)
        .build()
        .unwrap();
    let preflight = pool
        .install(|| {
            controller.preflight_verified_repository_sources(
                session_id, verified, None, false, None, &executor,
            )
        })
        .unwrap();
    let ResumeRepositorySourcePreflight::Ready(receipt) = preflight else {
        panic!("expected repository source receipt");
    };
    assert!(controller.repository_source_receipt_is_current(session_id, &receipt, None));

    controller
        .config
        .bundles
        .values_mut()
        .next()
        .unwrap()
        .repositories[0]
        .local = Some(PathBuf::from("/different-origin"));
    assert!(!controller.repository_source_receipt_is_current(session_id, &receipt, None));
}

#[test]
fn repository_preflight_checks_declared_boundary_without_importing_delta_bundle() {
    struct RecordingExecutor {
        commands: Mutex<Vec<CommandSpec>>,
    }

    impl CommandExecutor for RecordingExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.commands.lock().unwrap().push(command.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let prerequisite = "a".repeat(40);
    let head = "b".repeat(40);
    let archived = CheckpointRepositoryBundle {
        metadata: mj_checkpoint::archive::RepositoryMetadata {
            origin_delta: None,
            review_baseline_ref: None,
            review_refs_metadata_only: false,
            saved_refs: Default::default(),
            stash_stack: Vec::new(),
            git_operation: None,
            push_urls: Vec::new(),
            remote_workspace: false,
            plain_directory: false,
            id: "project".into(),
            relative_destination: "project".into(),
            checkout_subdirectory: None,
            origin: "https://github.com/archived/should-not-be-contacted.git".into(),
            base_commit: prerequisite.clone(),
            head_commit: head.clone(),
            branch: Some("main".into()),
        },
        committed_bundle: format!(
            "# v2 git bundle\n-{prerequisite} base\n{head} HEAD\n\nPACKnot-read"
        )
        .into_bytes(),
    };
    let configured = ProjectRepository {
        id: "project".into(),
        github: Some("configured/project".into()),
        local: None,
        destination: "project".into(),
        git_ref: None,
        mbx_namespace: None,
    };
    let executor = RecordingExecutor {
        commands: Mutex::new(Vec::new()),
    };

    assert_eq!(
        checkpoint_source_missing_commit(
            &configured,
            None,
            &archived,
            &executor,
            Some("secret-token")
        )
        .unwrap(),
        None
    );

    let commands = executor.commands.into_inner().unwrap();
    assert_eq!(commands.len(), 2, "commands: {commands:?}");
    assert_eq!(
        commands
            .iter()
            .map(|command| command.purpose.as_str())
            .collect::<Vec<_>>(),
        [
            "initialize repository source preflight",
            "check checkpoint base commit"
        ]
    );
    let source_check = &commands[1];
    // Ask real Git which helper answers under the check's own configuration.
    // A host that rewrites github.com to a mirror makes Git ask about the
    // mirror; the token must reach only GitHub, and the host's helper must
    // still answer for the mirror.
    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join(".gitconfig");
    std::fs::write(
        &config,
        "[credential]\n\thelper = \"!f() { echo username=host; echo password=host-helper; }; f\"\n",
    )
    .unwrap();
    let config_arguments = source_check
        .args
        .iter()
        .take_while(|argument| *argument != "-C")
        .cloned();
    let fill = |host: &str| {
        let mut command = CommandSpec::new(
            "git",
            config_arguments
                .clone()
                .chain(["credential".to_owned(), "fill".to_owned()]),
        )
        .with_sensitive_stdin(format!("protocol=https\nhost={host}\n\n").into_bytes());
        command.clear_env = true;
        command.env.extend(source_check.env.clone());
        command.env.extend([
            ("PATH".into(), std::env::var("PATH").unwrap()),
            (
                "HOME".into(),
                directory.path().to_string_lossy().into_owned(),
            ),
            (
                "GIT_CONFIG_GLOBAL".into(),
                config.to_string_lossy().into_owned(),
            ),
            ("GIT_CONFIG_NOSYSTEM".into(), "1".into()),
        ]);
        let output = ProcessExecutor.execute(&command).unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8(output.stdout).unwrap()
    };
    // Hard-won: #1460: the base-commit check handed the GitHub token to any host Git asked about.
    let github = fill("github.com");
    assert!(github.contains("password=secret-token\n"), "{github}");
    let mirror = fill("mirror.example");
    assert!(mirror.contains("password=host-helper\n"), "{mirror}");
    assert!(!mirror.contains("secret-token"), "{mirror}");
    assert_eq!(
        source_check
            .env
            .get("GIT_NO_LAZY_FETCH")
            .map(String::as_str),
        Some("1")
    );
    assert_eq!(
        source_check
            .env
            .get("GIT_TERMINAL_PROMPT")
            .map(String::as_str),
        Some("0")
    );
    assert_eq!(
        source_check.args.last().map(String::as_str),
        Some(prerequisite.as_str())
    );
    assert!(
        !source_check
            .args
            .iter()
            .any(|argument| argument.contains("archived"))
    );
}

#[test]
fn self_contained_bundle_validation_cannot_lazy_fetch_or_prompt() {
    let command = checkpoint_bundle_import_command(
        Path::new("/tmp/repository.git"),
        Path::new("/tmp/checkpoint.bundle"),
    );
    assert_eq!(
        command.env.get("GIT_NO_LAZY_FETCH").map(String::as_str),
        Some("1")
    );
    assert_eq!(
        command.env.get("GIT_TERMINAL_PROMPT").map(String::as_str),
        Some("0")
    );
}

#[test]
fn lost_bundle_sessions_reach_resume_compatibility_before_the_record_changes() {
    // Resume reads the session's saved record, so the test needs its own store.
    const CHILD: &str = "MJ_TEST_LOST_BUNDLE_RESUME_CHILD";
    let directory = tempfile::tempdir().unwrap();
    if std::env::var_os(CHILD).is_none() {
        IsolatedTest::new(crate::controller::test_support::test_name(
            module_path!(),
            "lost_bundle_sessions_reach_resume_compatibility_before_the_record_changes",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = write_checkpoint_gate_archive(directory.path(), session_id, 3);
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Lost;
    session.checkpoint = Some(Box::new(checkpoint));
    let previous = session.clone();
    let profile_home = directory.path().join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();
    let mut config = Config::default();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                profile_home,
            )
        },
    );
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };

    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            session_id,
            controller.resume_session_controlled(
                session_id,
                "codex",
                "localhost",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &RefusingExecutor("resume before rejecting the target"),
            ),
        ))
        .unwrap_err();

    let detail = format!("{error:#}");
    assert!(detail.contains("created from a project bundle"), "{detail}");
    assert!(
        detail.contains("resume it on a container, SSH, or EC2 target"),
        "{detail}"
    );
    assert_eq!(controller.state.sessions[session_id], previous);
    controller.config.targets.insert("retired-ec2".into(), serde_json::from_value(serde_json::json!({
        "kind": "aws-ec2", "region": "us-east-1", "launch_template": "lt-old", "ssh_user": "ubuntu"
    })).unwrap());
    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            session_id,
            controller.resume_session_controlled(
                session_id,
                "codex",
                "retired-ec2",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &RefusingExecutor("retired EC2 resume must not execute a command"),
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains(mj_core::config::LEGACY_EC2_TARGET_NOTICE),
        "{error:#}"
    );
    assert_eq!(controller.state.sessions[session_id], previous);
}
/// Records what it ran and blocks every command on a barrier sized to
/// both lanes, so a run only finishes if the second lane started before
/// the first one's command returned.
struct BarrierExecutor {
    seen: Mutex<Vec<String>>,
    barrier: Barrier,
}

impl CommandExecutor for BarrierExecutor {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        self.cancellation_requested()
    }

    fn execute_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute(command)
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute_with_stdin(command, input)
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.seen.lock().unwrap().push(command.purpose.clone());
        self.barrier.wait();
        Ok(CommandOutput {
            status: 0,
            stdout: Vec::new(),
            stderr: Vec::new(),
        })
    }
}

fn lane_command(purpose: &str) -> CommandSpec {
    CommandSpec::new("hel", ["worker"]).purpose(purpose)
}

#[test]
fn independent_target_lanes_run_at_the_same_time() {
    let executor = BarrierExecutor {
        seen: Mutex::new(Vec::new()),
        barrier: Barrier::new(2),
    };

    execute_concurrent_lanes(
        || execute_checked(&executor, lane_command("install the worker")).map(|_| ()),
        || execute_checked(&executor, lane_command("upload the checkpoint")).map(|_| ()),
    )
    .unwrap();

    let mut seen = executor.seen.into_inner().unwrap();
    seen.sort();
    assert_eq!(seen, ["install the worker", "upload the checkpoint"]);
}
// Hard-won: #1495: the second lane's thread had no runtime context, so a runtime-backed wait there panicked.
#[test]
fn both_lanes_can_wait_on_the_runtime() {
    let runtime = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .enable_all()
        .build()
        .unwrap();
    // Lifecycle work runs synchronously on a blocking-pool thread.
    let (first, second) = runtime
        .block_on(async {
            mj_core::runtime::spawn_blocking(|| {
                execute_concurrent_lanes(
                    || mj_core::runtime::block_on(async { 1 }),
                    || mj_core::runtime::block_on(async { 2 }),
                )
            })
            .await
        })
        .unwrap()
        .unwrap();
    assert_eq!((first, second), (1, 2));
}

#[test]
fn a_lane_failure_is_reported_in_lane_order_and_never_abandons_the_other_lane() {
    let reached = Mutex::new(Vec::new());

    // The first lane fails slowly and the second immediately, so a
    // completion-order report could only pick the second.
    let error = execute_concurrent_lanes(
        || -> Result<()> {
            std::thread::sleep(Duration::from_millis(50));
            bail!("worker install failed")
        },
        || -> Result<()> {
            reached.lock().unwrap().push("second");
            bail!("checkpoint upload failed")
        },
    )
    .unwrap_err();

    assert_eq!(error.to_string(), "worker install failed");
    assert_eq!(
        *reached.lock().unwrap(),
        ["second"],
        "a failing first lane must not cut the second one short"
    );

    let error = execute_concurrent_lanes(
        || Ok(()),
        || -> Result<()> { bail!("checkpoint upload failed") },
    )
    .unwrap_err();
    assert_eq!(error.to_string(), "checkpoint upload failed");
}

#[test]
fn cross_harness_lanes_prove_overlap_with_handshake_channels() {
    let (provision_started_tx, provision_started_rx) = std::sync::mpsc::sync_channel::<()>(1);
    let (handoff_started_tx, handoff_started_rx) = std::sync::mpsc::sync_channel::<()>(1);
    let (provision_seen_handoff_tx, provision_seen_handoff_rx) =
        std::sync::mpsc::sync_channel::<()>(1);
    let (handoff_seen_provision_tx, handoff_seen_provision_rx) =
        std::sync::mpsc::sync_channel::<()>(1);

    execute_joined_cross_harness_work(
        "provision",
        move |_cancellation| -> Result<()> {
            provision_started_tx
                .send(())
                .map_err(|error| anyhow::anyhow!("signal provisioning start: {error}"))?;
            handoff_started_rx
                .recv_timeout(Duration::from_secs(2))
                .map_err(|error| anyhow::anyhow!("wait for handoff start: {error}"))?;
            provision_seen_handoff_tx
                .send(())
                .map_err(|error| anyhow::anyhow!("signal provisioning overlap: {error}"))?;
            Ok(())
        },
        "handoff",
        move |_cancellation| -> Result<()> {
            handoff_started_tx
                .send(())
                .map_err(|error| anyhow::anyhow!("signal handoff start: {error}"))?;
            provision_started_rx
                .recv_timeout(Duration::from_secs(2))
                .map_err(|error| anyhow::anyhow!("wait for provisioning start: {error}"))?;
            handoff_seen_provision_tx
                .send(())
                .map_err(|error| anyhow::anyhow!("signal handoff overlap: {error}"))?;
            Ok(())
        },
    )
    .unwrap();

    assert!(provision_seen_handoff_rx.recv().is_ok());
    assert!(handoff_seen_provision_rx.recv().is_ok());
}

// Hard-won: 3af552f27: cross-harness provisioning ran without a Tokio reactor.
#[test]
fn cross_harness_provisioning_lane_drives_tokio_io_and_timers() {
    execute_joined_cross_harness_work(
        "provision",
        |_cancellation| {
            block_on_cross_harness_lane("cross-harness provisioning", async {
                let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
                let address = listener.local_addr()?;
                let (accepted, connected) = tokio::time::timeout(Duration::from_secs(2), async {
                    tokio::join!(listener.accept(), tokio::net::TcpStream::connect(address))
                })
                .await?;
                accepted?;
                connected?;
                tokio::time::sleep(Duration::from_millis(1)).await;
                Ok(())
            })
        },
        "handoff",
        |_cancellation| Ok(()),
    )
    .unwrap();
}

// Hard-won: 7e50fc9fa: a cross-harness lane waited for its parent Move's worker permit.
#[test]
fn cross_harness_lanes_borrow_the_parent_worker_owner() {
    let session_id = "cross-harness-lane-owner-test";
    let owner = crate::controller::test_support::worker_test_permit(session_id, "test parent move")
        .unwrap()
        .unwrap();
    let (provision_owner, handoff_owner) = owner
        .scope_blocking(|| {
            execute_joined_cross_harness_work(
                "provision",
                |_cancellation| {
                    block_on_cross_harness_lane("provision", async {
                        let nested = crate::worker_lifecycle::require(session_id)?;
                        Ok(nested.operation_id().to_owned())
                    })
                },
                "handoff",
                |_cancellation| {
                    block_on_cross_harness_lane("handoff", async {
                        let nested = crate::worker_lifecycle::require(session_id)?;
                        Ok(nested.operation_id().to_owned())
                    })
                },
            )
        })
        .unwrap();
    assert_eq!(provision_owner, owner.operation_id());
    assert_eq!(handoff_owner, owner.operation_id());
    assert!(
        crate::controller::test_support::worker_test_permit(session_id, "test unrelated operation")
            .unwrap()
            .is_none()
    );
    drop(owner);
    assert!(
        crate::controller::test_support::worker_test_permit(session_id, "test next operation")
            .unwrap()
            .is_some()
    );
}

#[test]
fn cross_harness_lane_failure_cancels_and_joins_the_peer() {
    let (handoff_started_tx, handoff_started_rx) = std::sync::mpsc::sync_channel::<()>(1);
    let (handoff_joined_tx, handoff_joined_rx) = std::sync::mpsc::sync_channel::<()>(1);

    let error = execute_joined_cross_harness_work(
        "provision",
        move |_cancellation| -> Result<()> {
            handoff_started_rx
                .recv_timeout(Duration::from_secs(2))
                .map_err(|error| anyhow::anyhow!("wait for handoff start: {error}"))?;
            bail!("provisioning failed after handoff started");
        },
        "handoff",
        move |cancellation| -> Result<()> {
            handoff_started_tx
                .send(())
                .map_err(|error| anyhow::anyhow!("signal handoff start: {error}"))?;
            let runtime = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .map_err(|error| anyhow::anyhow!("create cancellation test runtime: {error}"))?;
            runtime
                .block_on(async {
                    tokio::time::timeout(Duration::from_secs(2), cancellation.cancelled()).await
                })
                .map_err(|error| anyhow::anyhow!("peer was not cancelled: {error}"))?;
            handoff_joined_tx
                .send(())
                .map_err(|error| anyhow::anyhow!("signal handoff join: {error}"))?;
            Ok(())
        },
    )
    .unwrap_err();

    assert_eq!(
        error.to_string(),
        "provisioning failed after handoff started"
    );
    assert!(handoff_joined_rx.recv().is_ok());
}

#[test]
fn local_bare_restore_reuses_verified_absolute_archive_without_upload() {
    let archive = Path::new("/var/lib/hel/archives/session.hel.zip");
    let remote = Path::new("/var/lib/hel/workers/session/restore.hel.zip");
    let local = targets::TargetLocator::LocalBare {
        worker_root: "/var/lib/hel/workers/session".into(),
    };
    let container = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "container".into(),
        workspace_storage: Default::default(),
    };

    assert_eq!(restore_archive_path(&local, archive, remote), archive);
    assert!(!should_upload_restore_archive(&local));
    assert_eq!(restore_archive_path(&container, archive, remote), remote);
    assert!(should_upload_restore_archive(&container));
}

#[test]
fn a_projection_standing_at_the_archived_frontier_is_reused() {
    let digest = "a".repeat(64);
    let other = "b".repeat(64);

    assert!(!projection_rebuild_required(
        Some((82_000, &digest)),
        82_000,
        &digest
    ));

    for stored in [
        // Same ordinal, different event chain.
        Some((82_000, other.as_str())),
        // Behind the archive, and ahead of it.
        Some((81_999, digest.as_str())),
        Some((82_001, digest.as_str())),
        // No projection stored, or none that could be read.
        None,
    ] {
        assert!(
            projection_rebuild_required(stored, 82_000, &digest),
            "{stored:?} must not be mistaken for the archived projection"
        );
    }
}

#[test]
fn cross_harness_provision_cancellation_stops_the_next_command() {
    struct RecordingExecutor {
        commands: Mutex<Vec<String>>,
    }

    impl CommandExecutor for RecordingExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.commands.lock().unwrap().push(command.purpose.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let inner = RecordingExecutor {
        commands: Mutex::new(Vec::new()),
    };
    let cancellation = CancellationToken::new();
    let provision = CrossHarnessProvisionExecutor {
        inner: &inner,
        cancellation: cancellation.clone(),
    };
    let command = CommandSpec::new("hel", ["worker"]).purpose("provision target");
    provision.execute(&command).unwrap();
    cancellation.cancel();

    let error = provision.execute(&command).unwrap_err();
    assert!(error.to_string().contains("cancelled while provisioning"));
    assert_eq!(
        inner.commands.lock().unwrap().as_slice(),
        ["provision target"]
    );
}

#[test]
fn failed_resume_rolls_back_only_after_target_cleanup() {
    let previous = SessionRecord {
        published_mirror_at_ms: None,
        lifecycle_generation_pinned: false,
        oracle_choice: None,
        oracle: true,
        notifications_ignored: false,
        project: None,
        target_runtime: Some((&TargetTemplate::LocalBare).into()),
        machine_id: None,
        launch_base: None,
        launch_branch: None,
        checkout: None,
        publication: None,
        build_cache: None,
        container_workspace: None,
        subagents: None,
        create_managed_worktree: None,
        workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        archived: false,
        id: "0123456789abcdef0123456789abcdef".into(),
        title: "imported session".into(),
        harness_kind: mj_core::config::HarnessKind::Codex,
        last_profile: "codex-old".into(),
        staged_aws_profile: None,
        bundle_id: "project".into(),
        project_directory: None,
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "podman-old".into(),
        resource_allocation: None,
        additional_mounts: Vec::new(),
        state: SessionState::Stopped,
        target: None,
        native_session_id: Some("native-session".into()),
        acp_session_title: None,
        session_title_override: None,
        created_at: "2026-08-12T00:00:00Z".into(),
        updated_at: "2026-08-12T00:00:00Z".into(),
        viewed_through_event_ordinal: 0,
        draft_input: String::new(),
        last_error: None,
        dismissed_failure: None,
        failure_generation: 0,
        last_checkpoint_error: None,
        checkpoint: None,
    };
    let partial_target = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "partial-container".into(),
        workspace_storage: Default::default(),
    };
    let mut cleaned = previous.clone();
    cleaned.state = SessionState::Error;
    cleaned.last_profile = "codex-new".into();
    cleaned.target = Some(Box::new(partial_target.clone()));
    let destination: TargetTemplate =
        serde_json::from_str(r#"{"kind":"local-podman","image":"test"}"#).unwrap();
    let destination_runtime = mj_core::state::TargetRuntimeSettings::from(&destination);
    cleaned.target_runtime = Some(destination_runtime.clone().into());

    let failure =
        apply_failed_resume_rollback(&mut cleaned, &previous, "worker upload failed", None);

    assert_eq!(cleaned.state, SessionState::Stopped);
    assert_eq!(cleaned.last_profile, "codex-old");
    assert_eq!(cleaned.target, None);
    assert_eq!(cleaned.target_runtime, previous.target_runtime);
    assert_eq!(failure.to_string(), "worker upload failed");
    assert_eq!(
        cleaned.last_error.as_deref(),
        Some("resume failed: worker upload failed")
    );

    let mut cleanup_failed = previous.clone();
    cleanup_failed.state = SessionState::Error;
    cleanup_failed.last_profile = "codex-new".into();
    cleanup_failed.target = Some(Box::new(partial_target.clone()));
    cleanup_failed.target_runtime = Some(destination_runtime.clone().into());
    let partial_checkout = crate::controller::test_support::managed_raw_session(
        mj_core::state::ManagedWorktreeTarget::Local,
    );
    cleanup_failed.project_directory = partial_checkout.project_directory.clone();
    cleanup_failed.managed_worktree = partial_checkout.managed_worktree.clone();

    let failure = apply_failed_resume_rollback(
        &mut cleanup_failed,
        &previous,
        "worker upload failed",
        Some("podman rm failed".into()),
    );

    assert_eq!(cleanup_failed.state, SessionState::Error);
    assert_eq!(cleanup_failed.last_profile, "codex-new");
    assert_eq!(cleanup_failed.target, Some(Box::new(partial_target)));
    assert_eq!(
        cleanup_failed.target_runtime,
        Some(destination_runtime.into())
    );
    assert_eq!(
        cleanup_failed.project_directory,
        partial_checkout.project_directory
    );
    assert_eq!(
        cleanup_failed.managed_worktree,
        partial_checkout.managed_worktree
    );
    assert!(failure.to_string().contains("cleanup"));
}
#[test]
#[cfg_attr(
    target_os = "macos",
    ignore = "local Podman is unavailable on macOS; Linux provides the target proof"
)]
fn failed_resume_provisioning_preserves_checkpoint_and_projection_lineage() {
    // MJ_DATA_DIR is process-global, so run the database-backed half in an
    // exact child test instead of racing unrelated tests in this process.
    if std::env::var_os(RESUME_ROLLBACK_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::failed_resume_provisioning_preserves_checkpoint_and_projection_lineage",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(RESUME_ROLLBACK_TEST_CHILD, "1")
            // A remote target needs a portable worker; any existing file
            // satisfies the preflight so the test reaches provisioning.
            .env(
                "MJ_WORKER_BINARY",
                mj_core::worker_build::test_worker_executable(),
            )
            .env("MJ_DATA_DIR", directory.path())
            .env("GH_TOKEN", "test-token")
            .run();
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    /// Provisioning runs after the resumed record is persisted, so the
    /// durable mounts read here are the ones resume just committed.
    #[derive(Default)]
    struct FailingPreflightExecutor {
        mounts_during_provisioning: Mutex<Option<Vec<AdditionalMount>>>,
        admission_notified: std::sync::atomic::AtomicBool,
    }

    impl CommandExecutor for FailingPreflightExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            // Provisioning probes the mount source's filesystem before it
            // builds the run arguments; a local disk keeps the overlay.
            if command.purpose == "probe mount source filesystem" {
                return Ok(CommandOutput {
                    status: 0,
                    stdout: b"ext4\n".to_vec(),
                    stderr: Vec::new(),
                });
            }
            assert_eq!(command.program, "podman");
            assert!(
                self.admission_notified
                    .load(std::sync::atomic::Ordering::SeqCst),
                "provisioning preceded durable acceptance"
            );
            let mut observed = self.mounts_during_provisioning.lock().unwrap();
            if observed.is_none() {
                let durable = crate::database::load_state().unwrap();
                assert_eq!(
                    durable.sessions["0123456789abcdef0123456789abcdef"]
                        .target_runtime
                        .as_ref()
                        .unwrap()
                        .kind,
                    "local-podman",
                    "resume persists destination settings before provisioning"
                );
                *observed = Some(
                    durable.sessions["0123456789abcdef0123456789abcdef"]
                        .additional_mounts
                        .clone(),
                );
            }
            Ok(CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: b"podman is temporarily unavailable".to_vec(),
            })
        }
    }

    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let archive_directory = data_directory.join("archives");
    std::fs::create_dir_all(&archive_directory).unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = super::super::test_support::write_network_checkpoint_archive(
        &archive_directory,
        session_id,
        7,
    );
    let archive = verify_archive_streaming(&checkpoint.archive_path).unwrap();
    let expected_projection =
        materialized_session_from_canonical(session_id, &archive.canonical_session).unwrap();

    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    session.checkpoint = Some(Box::new(checkpoint.clone()));
    session.additional_mounts = vec![AdditionalMount {
        source: PathBuf::from("/host/old"),
        destination: PathBuf::from("/mnt/old"),
        access: crate::targets::MountAccess::Cow,
    }];
    let previous = session.clone();
    let resumed_mounts = vec![AdditionalMount {
        source: PathBuf::from("/host/new"),
        destination: PathBuf::from("/mnt/new"),
        access: crate::targets::MountAccess::Cow,
    }];
    let profile_home = data_directory.join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();
    let mut config = Config::default();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                profile_home,
            )
        },
    );
    config.bundles.insert(
        "project".into(),
        ProjectBundle {
            primary_repo: "project".into(),
            repositories: vec![ProjectRepository {
                id: "project".into(),
                github: None,
                local: Some(data_directory.join("host-clone-that-no-longer-exists")),
                destination: "project".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    config.targets.insert(
        "podman".into(),
        TargetTemplate::LocalPodman {
            container: ConfigContainer {
                gpus: None,
                shm_size: None,
                memory_hard_limit: None,
                build_cache: None,
                image: "example.invalid/hel-test:latest".into(),
                pull_policy: Default::default(),
                platform: None,
                cpus: None,
                memory: None,
                environment: Default::default(),
                workspace_storage: Default::default(),
            },
        },
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    crate::database::save_materialized_session(&expected_projection).unwrap();

    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let executor = FailingPreflightExecutor::default();
    let error = runtime
        .block_on(crate::controller::test_support::worker_test_scope_async(
            session_id,
            controller.resume_session_controlled_with_repository_preflight_and_admission(
                session_id,
                "codex",
                "podman",
                SessionResumeOptions {
                    additional_mounts: Some(resumed_mounts.clone()),
                    resource_allocation: None,
                    discard_queue: false,
                },
                None,
                &executor,
                || {
                    let durable = crate::database::load_state().unwrap();
                    let accepted = &durable.sessions[session_id];
                    assert_eq!(accepted.state, SessionState::Provisioning);
                    assert_eq!(accepted.last_profile, "codex");
                    assert_eq!(accepted.target_template_id, "podman");
                    assert_eq!(accepted.additional_mounts, resumed_mounts);
                    assert!(
                        executor
                            .mounts_during_provisioning
                            .lock()
                            .unwrap()
                            .is_none()
                    );
                    assert!(
                        !executor
                            .admission_notified
                            .swap(true, std::sync::atomic::Ordering::SeqCst)
                    );
                },
            ),
        ))
        .unwrap_err();
    assert!(
        executor
            .admission_notified
            .load(std::sync::atomic::Ordering::SeqCst)
    );
    let detail = format!("{error:#}");
    assert!(
        detail.contains("podman is temporarily unavailable"),
        "{detail}"
    );
    assert!(!detail.contains("returned to stopped"), "{detail}");
    assert!(!detail.contains("unknown session"), "{detail}");
    assert_eq!(
        executor.mounts_during_provisioning.into_inner().unwrap(),
        Some(resumed_mounts.clone())
    );

    let retained = controller.state.sessions.get(session_id).unwrap();
    assert_eq!(retained.state, SessionState::Stopped);
    assert_eq!(retained.checkpoint, previous.checkpoint);
    assert_eq!(retained.managed_worktree, previous.managed_worktree);
    assert!(checkpoint.archive_path.is_file());

    let durable = crate::database::load_state().unwrap();
    let durable_session = durable.sessions.get(session_id).unwrap();
    assert_eq!(durable_session.state, SessionState::Stopped);
    assert_eq!(durable_session.checkpoint, previous.checkpoint);
    assert_eq!(durable_session.additional_mounts, resumed_mounts);
    assert_eq!(
        crate::database::load_materialized_session(session_id).unwrap(),
        Some(expected_projection)
    );
}
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn failed_resume_retires_a_checkout_it_recreated() {
    if std::env::var_os(RETIRED_WORKTREE_RESUME_TEST_CHILD).is_none() {
        let test_name = format!(
            "{}::failed_resume_retires_a_checkout_it_recreated",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        for mirror_case in ["missing", "invalid"] {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name.clone())
                .env(RETIRED_WORKTREE_RESUME_TEST_CHILD, mirror_case)
                // A remote target needs a portable worker; any existing file
                // satisfies the preflight so the test reaches provisioning.
                .env(
                    "MJ_WORKER_BINARY",
                    mj_core::worker_build::test_worker_executable(),
                )
                .env("MJ_DATA_DIR", directory.path().join("data"))
                .env("MJ_CONFIG_DIR", directory.path().join("config"))
                .run();
        }
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    struct FailAfterWorktreeRestore;

    impl CommandExecutor for FailAfterWorktreeRestore {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if matches!(command.program.as_str(), "git" | "mkdir") {
                return ProcessExecutor.execute(command);
            }
            Ok(CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: b"stop after recreating the checkout".to_vec(),
            })
        }
    }

    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let archive_directory = data_directory.join("archives");
    std::fs::create_dir_all(&archive_directory).unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = write_checkpoint_gate_archive(&archive_directory, session_id, 7);
    let repository = committed_repository();
    let mut session = managed_worktree_session(repository.path(), session_id);
    session.checkpoint = Some(Box::new(checkpoint));
    let worktree = session.managed_worktree.clone().unwrap();
    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &worktree,
        crate::controller::BranchDisposition::Keep,
    )
    .unwrap();
    assert!(!worktree.worktree_root.exists());

    let profile_home = data_directory.join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();
    let mut config = resume_compatibility_config();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                profile_home,
            )
        },
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    let mirror_json = if std::env::var(RETIRED_WORKTREE_RESUME_TEST_CHILD).unwrap() == "invalid" {
        "{".to_owned()
    } else {
        serde_json::json!({
            "files": [{"path":"missing", "sync_type":"whole_file", "inode":null,
                "storage":"missing", "len":1, "sha256":null, "chunk_hashes":[],
                "tail_sha256":null, "page_size":null, "page_hashes":[], "patches":[]}],
            "repositories_covered": ["project"], "primary_repository": "project",
            "worker_fields_ordinal": 0, "trigger": "test", "git": {"type":"borrowed"},
            "git_ordinal": null, "git_notices": []
        })
        .to_string()
    };
    crate::database::publish_generation(session_id, 1, 0, "bad", &mirror_json, false).unwrap();

    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            session_id,
            controller.resume_session_controlled(
                session_id,
                "codex",
                "local-bare",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &FailAfterWorktreeRestore,
            ),
        ))
        .unwrap_err();

    assert!(
        format!("{error:#}").contains("stop after recreating the checkout"),
        "{error:#}"
    );
    assert!(!worktree.worktree_root.exists());
    assert_eq!(
        controller.state.sessions[session_id].state,
        SessionState::Stopped
    );
    let branch = Command::new("git")
        .arg("-C")
        .arg(repository.path())
        .args([
            "show-ref",
            "--verify",
            &format!("refs/heads/{}", worktree.branch),
        ])
        .status()
        .unwrap();
    assert!(branch.success(), "resume rollback must retain the branch");
}
#[test]
fn a_conversion_archive_carries_the_checkouts_remote_and_the_conversation() {
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let previous = write_checkpoint_archive_with_native_state(directory.path(), session_id, 7);
    let (checkout, _remote_parent, _remote) = checkout_with_network_remote();
    let source =
        mj_core::remote_git::resolve_local_repository(checkout.path(), &ProcessExecutor).unwrap();
    let repository_id = "bifrost-source";
    let destination = PathBuf::from("accepted/layout");
    let captured = capture_legacy_raw_checkout_snapshot(
        checkout.path(),
        repository_id,
        &source,
        &destination,
        &SystemGit,
    )
    .unwrap();

    let output = directory.path().join("converted.hel.zip");
    let converted =
        conversion_checkpoint(&previous.archive_path, captured.repository, &output).unwrap();

    // The archive provisioning will read: a real network clone of the
    // checkout's own remote, landing where the archive says.
    let verified = mj_checkpoint::archive::read_archive_verified(&output).unwrap();
    assert_eq!(converted.archive_path, output);
    assert_eq!(converted.sha256, verified.archive_sha256);
    assert_eq!(converted.event_frontier, previous.event_frontier);
    assert!(
        verified.manifest.repositories[0]
            .metadata
            .origin_delta
            .is_some()
    );
    let bundle = crate::controller::network_git::bundle_from_manifest(&verified.manifest).unwrap();
    assert_eq!(verified.manifest.bundle.primary_repository, repository_id);
    assert_eq!(bundle.primary, destination.to_string_lossy());
    assert_eq!(bundle.repositories.len(), 1);
    assert_eq!(verified.manifest.repositories[0].metadata.id, repository_id);
    assert_eq!(
        bundle.repositories[0].url.as_deref(),
        Some(FIXTURE_FETCH_URL)
    );
    assert_eq!(
        bundle.repositories[0].destination,
        destination.to_string_lossy()
    );

    // Everything the conversation is made of comes across untouched.
    let original = mj_checkpoint::archive::read_archive_verified(&previous.archive_path).unwrap();
    assert_eq!(
        verified.canonical_session().unwrap(),
        original.canonical_session().unwrap()
    );
    assert_eq!(verified.manifest.session, original.manifest.session);
    assert_eq!(native_state(&original), native_state(&verified));
    assert!(
        !native_state(&verified).is_empty(),
        "the fixture has native state"
    );
}

/// Every native payload of an archive as (path, mode, bytes).
fn native_state(archive: &mj_checkpoint::archive::VerifiedArchive) -> Vec<(PathBuf, u32, Vec<u8>)> {
    archive
        .manifest
        .payloads
        .iter()
        .filter_map(|descriptor| match &descriptor.role {
            mj_checkpoint::archive::PayloadRole::NativeArtifact { relative_path } => Some((
                relative_path.clone(),
                descriptor.mode,
                archive.payload(descriptor).unwrap().to_vec(),
            )),
            _ => None,
        })
        .collect()
}
const RAW_CONVERSION_TEST_CHILD: &str = "MJ_RAW_CONVERSION_TEST_CHILD";
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
#[cfg_attr(
    target_os = "macos",
    ignore = "local Podman is unavailable on macOS; Linux provides the target proof"
)]
fn a_failed_raw_conversion_preserves_bundle_context_and_checkpoint() {
    // MJ_DATA_DIR and MJ_CONFIG_DIR are process-global, so run the half
    // that writes them in an exact child test.
    if std::env::var_os(RAW_CONVERSION_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::a_failed_raw_conversion_preserves_bundle_context_and_checkpoint",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(RAW_CONVERSION_TEST_CHILD, "1")
            // A remote target needs a portable worker; any existing file
            // satisfies the preflight so the test reaches provisioning.
            .env(
                "MJ_WORKER_BINARY",
                mj_core::worker_build::test_worker_executable(),
            )
            .env("MJ_DATA_DIR", directory.path().join("data"))
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            .env("GH_TOKEN", "test-token")
            .run();
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    /// Real Git, no container runtime. Provisioning fails at preflight,
    /// after the conversion has already reshaped the record.
    struct GitWithoutPodmanExecutor;

    impl CommandExecutor for GitWithoutPodmanExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if command.program == "git" {
                return ProcessExecutor.execute(command);
            }
            Ok(CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: b"podman is temporarily unavailable".to_vec(),
            })
        }
    }

    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let archive_directory = data_directory.join("archives");
    std::fs::create_dir_all(&archive_directory).unwrap();
    std::fs::create_dir_all(mj_core::config::ConfigLayout::current().root()).unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = write_checkpoint_gate_archive(&archive_directory, session_id, 7);

    let repository = committed_repository();
    // An isolated workspace is a clone of a network remote, so the
    // checkout that converts has to have one, with its base pushed.
    let (_remote_parent, _remote) = network_remote_for(repository.path());
    let mut session = managed_worktree_session(repository.path(), session_id);
    let bundle = ProjectBundle {
        primary_repo: "bifrost-source".into(),
        repositories: vec![ProjectRepository {
            id: "bifrost-source".into(),
            github: None,
            local: Some(repository.path().canonicalize().unwrap()),
            destination: PathBuf::from("accepted/layout"),
            git_ref: None,
            mbx_namespace: None,
        }],
    };
    session.bundle_id = "bifrost".into();
    session.project = Some(
        crate::project_catalog::snapshot(&bundle, &ProcessExecutor, false)
            .unwrap()
            .into(),
    );
    session.checkpoint = Some(Box::new(checkpoint.clone()));
    let worktree = session.managed_worktree.take().unwrap();
    let previous = session.clone();

    let profile_home = data_directory.join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();
    let mut config = resume_compatibility_config();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                profile_home,
            )
        },
    );
    config.save().unwrap();
    let original_config = config.clone();
    let original_persisted_config =
        mj_core::config::Config::load_from(&mj_core::config::config_path()).unwrap();
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    let history_binding = || {
        let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
        let context = connection
            .query_row(
                "SELECT bundle_id FROM session_contexts WHERE session_id = ?1",
                [session_id],
                |row| row.get::<_, String>(0),
            )
            .unwrap();
        let aliases = connection
            .prepare(
                "SELECT bundle_id FROM project_session_aliases WHERE session_id = ?1 ORDER BY bundle_id",
            )
            .unwrap()
            .query_map([session_id], |row| row.get::<_, String>(0))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        (context, aliases)
    };
    let binding_before = history_binding();
    assert_eq!(binding_before.0, "bifrost");
    assert!(binding_before.1.is_empty());

    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            session_id,
            controller.resume_session_controlled(
                session_id,
                "codex",
                "podman",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &GitWithoutPodmanExecutor,
            ),
        ))
        .unwrap_err();
    // The conversion archive was written, then the destination could not be
    // provisioned and rollback restored the accepted session state.
    assert!(
        format!("{error:#}").contains("podman is temporarily unavailable"),
        "{error:#}"
    );
    assert!(!format!("{error:#}").contains("returned to stopped"));

    // A checkout transition does not edit shared bundle configuration.
    assert_eq!(controller.config, original_config);
    assert_eq!(
        mj_core::config::Config::load_from(&mj_core::config::config_path()).unwrap(),
        original_persisted_config
    );

    let retained = controller.state.sessions.get(session_id).unwrap();
    assert_eq!(retained.state, SessionState::Stopped);
    assert_eq!(retained.checkpoint, Some(Box::new(checkpoint.clone())));
    assert_eq!(retained.project_directory, previous.project_directory);
    assert_eq!(retained.managed_worktree, previous.managed_worktree);
    assert_eq!(retained.bundle_id, previous.bundle_id);
    assert_eq!(retained.project, previous.project);
    assert_eq!(history_binding(), binding_before);
    assert!(worktree.worktree_root.is_dir(), "the checkout stays put");
    assert!(
        checkpoint.archive_path.is_file(),
        "the previous archive is what the rolled-back record names"
    );
    let durable = crate::database::load_state().unwrap();
    assert_eq!(
        durable.sessions[session_id].checkpoint,
        Some(Box::new(checkpoint))
    );
    // Legacy raw-to-workspace conversion no longer writes a persistent
    // conversion archive into sessions_dir().
    let sessions = mj_core::config::DataLayout::current().sessions_dir();
    let leftover: Vec<_> = std::fs::read_dir(&sessions)
        .map(|entries| {
            entries
                .map(|entry| entry.unwrap().file_name())
                .filter(|name| name.to_string_lossy().ends_with(".hel.zip"))
                .collect()
        })
        .unwrap_or_default();
    assert!(
        leftover.is_empty(),
        "{leftover:?} in {}",
        sessions.display()
    );
}

#[cfg(unix)]
const FRESH_NATIVE_RESUME_CHILD: &str = "MJ_TEST_FRESH_NATIVE_RESUME_CHILD";
#[cfg(unix)]
const FRESH_NATIVE_RESTORE_SPEC: &str = "MJ_TEST_FRESH_NATIVE_RESTORE_SPEC";

/// How the stand-in worker of [`fresh_native_resume`] opens its session.
#[cfg(unix)]
#[derive(Clone, Copy, PartialEq, Eq)]
enum FreshNativeOpening {
    /// The archive holds no native files, as for a session that never
    /// received a prompt. The restore names no native session to load, so
    /// the worker opens a new one and has nothing to explain.
    NothingToLoad,
    /// The archive holds the native session's files, but the harness has no
    /// record of the session. The worker opens a new one and names the
    /// archived one it replaced because this session never used it.
    ReplacesUnused,
    /// The archive holds the native session's files, and the worker opens a
    /// new session with no reason given for the change.
    Unexplained,
    /// A second harness switch must carry the prior hidden handoff too.
    CrossHarness,
}

/// Whether the suspend before a [`fresh_native_resume`] stopped a sub-agent.
#[cfg(unix)]
#[derive(Clone, Copy, PartialEq, Eq)]
enum StoppedSubagents {
    None,
    One,
}

/// Run [`fresh_native_resume`] for Claude and for Codex, each alone in a child
/// of this test binary: the durable store it writes is process-global.
#[cfg(unix)]
fn fresh_native_resume_for_each_harness(
    test: &str,
    opening: FreshNativeOpening,
    stopped_subagents: StoppedSubagents,
) {
    if let Some(harness) = std::env::var_os(FRESH_NATIVE_RESUME_CHILD) {
        if harness == "restore" {
            let path = std::env::var_os(FRESH_NATIVE_RESTORE_SPEC).unwrap();
            let spec = serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap();
            mj_checkpoint::checkpoint::restore_checkpoint(&spec, &SystemGit).unwrap();
            return;
        }
        let harness = match harness.to_str() {
            Some("claude") => mj_core::config::HarnessKind::Claude,
            Some("codex") => mj_core::config::HarnessKind::Codex,
            other => panic!("unexpected harness {other:?}"),
        };
        fresh_native_resume(harness, opening, stopped_subagents);
        return;
    }
    for harness in ["claude", "codex"] {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(crate::controller::test_support::test_name(
            module_path!(),
            test,
        ))
        .env(FRESH_NATIVE_RESUME_CHILD, harness)
        .env(
            "MJ_TEST_MOVE_DROP_NOTICE",
            if test == "move_to_bare_records_dropped_settings_in_transcript" {
                "1"
            } else {
                "0"
            },
        )
        .env(
            "MJ_TEST_LIVE_SYNC_RESTORE",
            if test.starts_with("live_sync_") {
                "1"
            } else {
                "0"
            },
        )
        .env(
            "MJ_TEST_RESTORE_GENERATION",
            if test == "restore_fences_old_generation_with_and_without_rebuild" {
                if harness == "codex" {
                    "rebuild"
                } else {
                    "matching"
                }
            } else {
                ""
            },
        )
        .env(
            "MJ_WORKER_BINARY",
            mj_core::test_hooks::fake_worker_dispatcher(),
        )
        .isolated_store(directory.path())
        .run();
    }
}

/// The tail of a resume onto a local bare target, where `mj resume` hands
/// over once the target exists, with a stand-in worker in the worker root.
///
/// The stand-in serves a real durable relay over the worker's proxy command
/// and journals what a restored worker does when it opens a new native
/// session: only a `session_opened` when its launch names none, and otherwise,
/// because the harness cannot reload the archived one, a restart, the warning,
/// and a `session_opened` with a new identity.
#[cfg(unix)]
fn fresh_native_resume(
    harness: mj_core::config::HarnessKind,
    opening: FreshNativeOpening,
    stopped_subagents: StoppedSubagents,
) {
    use crate::controller::checkpoint::tests::{
        LATCH_RELAY_ANSWER, LATCH_RELAY_ANSWER_PROMPTS, LATCH_RELAY_FRESH_NATIVE,
        LATCH_RELAY_REPLACED_UNUSED, LATCH_RELAY_ROOT, LATCH_RELAY_SESSION,
    };
    use crate::controller::test_support::write_checkpoint_gate_archive_for_harness;
    use crate::session_manager::StandaloneSession;
    use agent_client_protocol::v1::schema::{ContentBlock, TextContent};

    let _writer = crate::database::install_isolated_test_writer();
    let session_id = LATCH_RELAY_SESSION;
    let profile_id = match harness {
        mj_core::config::HarnessKind::Claude => "claude",
        _ => "codex",
    };
    let directory = tempfile::tempdir().unwrap();
    // A local bare worker root has to end in the session id.
    let worker_root = directory.path().join(session_id);
    // A checkout at its repository's root is recorded with a trailing
    // separator, as `<repo>/.mj/clones/<id>/`.
    let checkout = directory.path().join("checkout").join("");
    let archives = directory.path().join("archives");
    let restore_spec = directory.path().join("restore-spec.json");
    let home = directory.path().join("profile");
    for path in [&worker_root, &checkout, &archives, &home] {
        std::fs::create_dir_all(path).unwrap();
    }
    std::fs::write(home.join("settings.json"), b"{}").unwrap();
    std::fs::write(home.join("auth.json"), b"{}").unwrap();

    // Never prompted: the archived transcript is empty, and the archive names
    // the native session the harness was given at launch.
    let saved_context = if opening == FreshNativeOpening::CrossHarness {
        "x".repeat(mj_core::relay::MAX_FRAME_BYTES - 4_096)
    } else {
        String::new()
    };
    let new_handoff = "new generated handoff ".repeat(300);
    let checkpoint = if opening == FreshNativeOpening::CrossHarness {
        let mut input = crate::controller::test_support::checkpoint_archive_input(
            session_id,
            2,
            Vec::new(),
            Vec::new(),
        );
        input.session.harness_kind = harness;
        input.session.profile_id = profile_id.to_owned();
        input.canonical_session.pending_prompt_context = Some(saved_context.clone());
        crate::controller::test_support::write_checkpoint_archive_input(
            &archives, session_id, &input,
        )
    } else {
        write_checkpoint_gate_archive_for_harness(
            &archives,
            session_id,
            2,
            harness,
            profile_id,
            opening != FreshNativeOpening::NothingToLoad,
        )
    };
    let verified = verify_resume_checkpoint(session_id, &checkpoint).unwrap();
    assert_eq!(
        verified.manifest.session.native_session_id,
        "native-session"
    );
    let archived_projection =
        materialized_session_from_canonical(session_id, &verified.canonical_session).unwrap();

    let quote = |path: &Path| format!("'{}'", path.to_string_lossy().replace('\'', "'\\''"));
    let replaced = match opening {
        FreshNativeOpening::ReplacesUnused => format!(
            "{LATCH_RELAY_REPLACED_UNUSED}=native-session\n    export {LATCH_RELAY_REPLACED_UNUSED}\n    "
        ),
        FreshNativeOpening::NothingToLoad
        | FreshNativeOpening::Unexplained
        | FreshNativeOpening::CrossHarness => String::new(),
    };
    let restore_command = if opening == FreshNativeOpening::CrossHarness {
        let test = format!(
            "{}::a_cross_harness_resume_preserves_saved_context_and_stopped_subagent_notes",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        format!(
            "{FRESH_NATIVE_RESUME_CHILD}=restore {FRESH_NATIVE_RESTORE_SPEC}={} {} --exact {} --nocapture || exit $?",
            quote(&restore_spec),
            quote(&std::env::current_exe().unwrap()),
            quote(Path::new(&test))
        )
    } else {
        format!(
            "cat >{} <<'SEED'\n{{\"event_frontier\":2,\"event_frontier_digest\":\"{}\",\"queued_prompts\":[],\"native_session_unused\":true}}\nSEED",
            quote(&mj_core::relay::restored_relay_seed_path(&worker_root)),
            verified.canonical_session.event_frontier_digest
        )
    };
    let script = format!(
        r#"case "${{2:-}}" in
proxy)
    {replaced}{LATCH_RELAY_ROOT}={root}
    {LATCH_RELAY_FRESH_NATIVE}=fresh-native
    {LATCH_RELAY_ANSWER_PROMPTS}=1
    export {LATCH_RELAY_ROOT} {LATCH_RELAY_FRESH_NATIVE} {LATCH_RELAY_ANSWER_PROMPTS}
    {binary} --exact {child} --nocapture | grep --line-buffered '^{{'
    ;;
restore-checkpoint)
    # The spec arrives on standard input (`--spec -`), never as an uploaded file.
    [ "$4" = - ] || exit 64
    cat >{restore_spec}
    {restore_command}
    ;;
esac
exit 0
"#,
        root = quote(&worker_root),
        binary = quote(&std::env::current_exe().unwrap()),
        child = mj_core::test_hooks::latch_relay::CHILD_TEST,
        restore_spec = quote(&restore_spec),
    );
    // Only the behaviour goes in: the resume installs `MJ_WORKER_BINARY`, the
    // checked-in dispatcher, as `hel`, and that reads `hel.script` beside it.
    // A `hel` link planted here would make that install write through it into
    // the checked-in dispatcher.
    std::fs::write(worker_root.join("hel.script"), &script).unwrap();

    let (config, ()) = Config::update(|config| {
        config.profiles.insert(
            profile_id.into(),
            HarnessProfile {
                legacy_subagents: None,
                ..mj_core::config::HarnessProfile::new(harness, home.clone())
            },
        );
        config
            .targets
            .insert("local-bare".into(), TargetTemplate::LocalBare);
        Ok(())
    })
    .unwrap();
    // The record as `resume_session_controlled` leaves it once the target
    // is provisioned: still provisioning, expecting the archived identity
    // when the archive holds that session's conversation.
    let mut session = checkpoint_test_session(session_id);
    session.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    session.harness_kind = harness;
    session.last_profile = profile_id.into();
    session.target_template_id = "local-bare".into();
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: worker_root.clone(),
    }));
    session.project_directory = Some(checkout.clone());
    session.state = SessionState::Provisioning;
    session.native_session_id = verified.native_session_to_load(true).map(str::to_owned);
    session.checkpoint = Some(Box::new(checkpoint.clone()));
    crate::database::save_session(&session).unwrap();
    crate::database::save_materialized_session(&archived_projection).unwrap();
    let stopped = mj_core::subagent::StoppedSubagent {
        child_session_id: "11111111111111111111111111111111".into(),
        title: "Fix the parser".into(),
        task: Some("Fix the off-by-one in the parser.".into()),
        handed_back: false,
    };
    if stopped_subagents == StoppedSubagents::One {
        crate::database::record_stopped_subagents(session_id, std::slice::from_ref(&stopped))
            .unwrap();
    }
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.into(), session_id.into())]
                .into_iter()
                .collect(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    // Automatic eligibility may change while a session is suspended.
    controller
        .config
        .profiles
        .get_mut(profile_id)
        .unwrap()
        .enabled = false;
    let profile = controller.config.profiles[profile_id].clone();

    let move_notice = if std::env::var_os("MJ_TEST_MOVE_DROP_NOTICE")
        .is_some_and(|value| value == "1")
    {
        let mut source = checkpoint_test_session(session_id);
        source.resource_allocation = Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 2,
            memory_bytes: 1024 * 1024 * 1024,
        });
        let mut operation =
            crate::controller::move_session::test_fixtures::source_recovery_operation(&source);
        operation.recovery_session = Some(source);
        move_destination_notice(&TargetTemplate::LocalBare, &operation)
            .into_iter()
            .collect()
    } else {
        Vec::new()
    };
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let mut pre_restore_generation =
        crate::database::read_projection_generation(session_id).unwrap();
    // The pre-provisioning decision chose no build at the archive frontier.
    // Model an old relay committing one more page before restore takes ownership.
    if std::env::var_os("MJ_TEST_RESTORE_GENERATION").is_some_and(|v| v == "matching") {
        let ordinal = archived_projection.applied_event_ordinal + 1;
        let previous = archived_projection.applied_event_digest.clone();
        crate::database::apply_projection_page(session_id, pre_restore_generation, move |page| {
            page.apply(
                ordinal,
                &previous,
                &"f".repeat(64),
                &mj_core::storage::MaterializedSessionMutation::default(),
            )
        })
        .unwrap();
    }
    if std::env::var_os("MJ_TEST_RESTORE_GENERATION").is_some_and(|v| v == "matching") {
        runtime
            .block_on(restore_archive_projection(
                session_id,
                &verified.canonical_session,
                None,
                false,
                false,
                None,
            ))
            .unwrap();
        let rebuilt = crate::database::load_materialized_session(session_id)
            .unwrap()
            .unwrap();
        assert_eq!(
            rebuilt.applied_event_ordinal,
            verified.canonical_session.event_frontier
        );
        assert_eq!(
            rebuilt.applied_event_digest,
            verified.canonical_session.event_frontier_digest
        );
        assert_eq!(
            crate::database::read_projection_generation(session_id).unwrap(),
            pre_restore_generation + 1
        );
        pre_restore_generation += 1;
        let ordinal = rebuilt.applied_event_ordinal + 1;
        let previous = rebuilt.applied_event_digest;
        crate::database::apply_projection_page(session_id, pre_restore_generation, move |page| {
            page.apply(
                ordinal,
                &previous,
                &"f".repeat(64),
                &mj_core::storage::MaterializedSessionMutation::default(),
            )
        })
        .unwrap();
    }
    let restored = runtime.block_on(crate::controller::test_support::worker_test_scope_async(
        session_id,
        async {
            let owner = crate::worker_lifecycle::require(session_id).unwrap();
            let (gate, _) = owner.admission().gate_and_session();
            let slot = gate.project_memory_sync_slot(session_id);
            let writer = if std::env::var_os("MJ_TEST_LIVE_SYNC_RESTORE")
                .is_some_and(|value| value == "1")
            {
                let (guard, cancel) = slot.start_turn().unwrap();
                Some(mj_core::runtime::spawn({
                    let slot = slot.clone();
                    async move {
                        cancel.cancelled().await;
                        assert!(
                            slot.start_turn().is_none(),
                            "restore must exclude a new sync"
                        );
                        drop(guard);
                    }
                }))
            } else {
                None
            };
            let sync_exclusion = slot.checkpoint().await;
            if let Some(writer) = writer {
                writer.await.unwrap();
            }
            let restore = controller.restore_into_target(
                session_id,
                &sync_exclusion,
                RestoreIntoTarget {
                    profile: &profile,
                    archive: &verified,
                    restored_archive: &verified.archive_path,
                    resumed_project_directory: Some(checkout.clone()),
                    resumed_container_workspace: None,
                    restore_repositories: false,
                    native_continuity: opening != FreshNativeOpening::CrossHarness,
                    discard_queued_prompts: opening == FreshNativeOpening::CrossHarness,
                    replay_queue: opening != FreshNativeOpening::CrossHarness,
                    queue_policy_override: QueuePolicy::Import,
                    move_transfer: None,
                    utility_handoff: (opening == FreshNativeOpening::CrossHarness)
                        .then(|| new_handoff.clone()),
                    mirror_mailbox: None,
                    projection_build: (std::env::var_os("MJ_TEST_RESTORE_GENERATION")
                        .is_some_and(|v| v == "rebuild"))
                    .then(|| {
                        let projection = archived_projection.clone();
                        mj_core::runtime::spawn(async move { Ok(projection) })
                    }),
                    resume_notices: move_notice,
                    include_in_place_subagents: false,
                    install_attached_resources: true,
                    worker_root_reset: WorkerRootReset::FreshTarget,
                    retire_after_ready: None,
                },
                &ProcessExecutor,
            );
            restore.await
        },
    ));
    assert!(
        restore_spec.exists(),
        "resume did not reach restore: {:?}",
        restored.as_ref().err().map(|error| format!("{error:#}"))
    );
    // The restore keys the harness's native session by the directory the
    // worker launches the harness in, spelled the same way: Grok Build keys
    // its session storage by that text, trailing separator included.
    let restored_spec: mj_checkpoint::checkpoint::CheckpointRestoreSpec =
        serde_json::from_slice(&std::fs::read(&restore_spec).unwrap()).unwrap();
    assert!(!worker_root.join("restore-spec.json").exists());
    let launch: mj_core::worker_launch::WorkerLaunchConfig =
        serde_json::from_slice(&std::fs::read(worker_root.join("launch.json")).unwrap()).unwrap();
    assert_eq!(launch.cwd.as_os_str(), checkout.as_os_str());
    // Only an archive with the native session's files makes the restored
    // worker try to load it; Codex cannot load a thread it never wrote.
    assert_eq!(
        launch.native_session_id.as_deref(),
        (!matches!(
            opening,
            FreshNativeOpening::NothingToLoad | FreshNativeOpening::CrossHarness
        ))
        .then_some("native-session")
    );
    assert_eq!(
        restored_spec
            .primary_repository_root
            .as_ref()
            .map(|root| root.as_os_str()),
        Some(launch.cwd.as_os_str())
    );
    let mentions = |projection: &MaterializedSession, text: &str| {
        projection
            .transcript
            .iter()
            .filter(|item| serde_json::to_string(item).unwrap().contains(text))
            .count()
    };

    match opening {
        FreshNativeOpening::NothingToLoad
        | FreshNativeOpening::ReplacesUnused
        | FreshNativeOpening::CrossHarness => {
            restored.unwrap_or_else(|error| panic!("{harness:?} resume failed: {error:#}"));
            // The new identity is the session's now, in memory and on disk, so
            // the next suspend archives it and the next resume expects it.
            let record = &controller.state.sessions[session_id];
            assert_eq!(record.state, SessionState::Running);
            assert_eq!(record.native_session_id.as_deref(), Some("fresh-native"));
            let durable = crate::database::load_state().unwrap();
            assert_eq!(
                durable.sessions[session_id].native_session_id.as_deref(),
                Some("fresh-native")
            );
            assert_eq!(
                durable.sessions[session_id].subagents,
                Some(mj_core::subagent::SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None
                }),
                "Resume retains legacy policy across differing creation defaults"
            );
            if stopped_subagents == StoppedSubagents::One {
                // The relay holds the note for the first prompt, so the
                // record has let the child go.
                let relay_state = serde_json::to_string(
                    &mj_worker::stand_in_relay::read_relay_snapshot(&worker_root).unwrap(),
                )
                .unwrap();
                assert!(
                    relay_state.contains("<mj-stopped-subagents>")
                        && relay_state.contains("Fix the parser"),
                    "{relay_state}"
                );
                assert!(
                    crate::database::load_stopped_subagents(session_id)
                        .unwrap()
                        .is_empty()
                );
            }
            if opening == FreshNativeOpening::CrossHarness {
                let snapshot =
                    mj_worker::stand_in_relay::read_relay_snapshot(&worker_root).unwrap();
                let context = snapshot.pending_prompt_context.unwrap().text;
                assert!(context.contains(&saved_context));
                assert_eq!(context.matches(&saved_context).count(), 1);
                assert!(context.contains(&new_handoff));
                assert!(context.contains("<mj-stopped-subagents>"));
            }

            // The resumed session takes a prompt and answers it.
            let answered = runtime.block_on(async {
                let spec = controller.reconnect_command(session_id).unwrap();
                let mut relay = StandaloneSession::connect_command(&spec, session_id)
                    .await
                    .unwrap();
                relay
                    .submit(
                        "prompt-after-resume".into(),
                        RelayCommand::Prompt {
                            prompt: vec![ContentBlock::Text(TextContent::new("hello again"))],
                        },
                    )
                    .await
                    .unwrap();
                let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(20);
                loop {
                    let snapshot = relay.sync().await.unwrap();
                    if mentions(&snapshot.materialized, LATCH_RELAY_ANSWER) > 0 {
                        return snapshot.materialized;
                    }
                    assert!(
                        tokio::time::Instant::now() < deadline,
                        "the resumed session never answered: {:#?}",
                        snapshot.materialized.transcript
                    );
                    tokio::time::sleep(std::time::Duration::from_millis(50)).await;
                }
            });
            if std::env::var_os("MJ_TEST_RESTORE_GENERATION").is_some_and(|value| !value.is_empty())
            {
                let generation = crate::database::read_projection_generation(session_id).unwrap();
                assert_eq!(generation, pre_restore_generation + 1);
                let before = crate::database::load_materialized_session(session_id)
                    .unwrap()
                    .unwrap();
                let ordinal = before.applied_event_ordinal + 1;
                let previous = before.applied_event_digest.clone();
                let digest = "f".repeat(64);
                let previous_copy = previous.clone();
                let digest_copy = digest.clone();
                let error = crate::database::apply_projection_page(
                    session_id,
                    pre_restore_generation,
                    move |page| {
                        page.apply(
                            ordinal,
                            &previous_copy,
                            &digest_copy,
                            &mj_core::storage::MaterializedSessionMutation::default(),
                        )
                    },
                )
                .unwrap_err();
                assert!(error.is::<crate::database::ProjectionSupersededError>());
                assert_eq!(
                    crate::database::load_materialized_session(session_id)
                        .unwrap()
                        .unwrap(),
                    before
                );
                let applied =
                    crate::database::apply_projection_page(session_id, generation, move |page| {
                        page.apply(
                            ordinal,
                            &previous,
                            &digest,
                            &mj_core::storage::MaterializedSessionMutation::default(),
                        )
                    })
                    .unwrap();
                assert_eq!(applied, mj_core::storage::ProjectionApplyOutcome::Applied);
            }
            // A replaced session gets one line saying the conversation started
            // fresh. With nothing to load, nothing was replaced or restarted.
            let replaced = usize::from(opening == FreshNativeOpening::ReplacesUnused);
            let durable = crate::database::load_materialized_session(session_id)
                .unwrap()
                .unwrap();
            for projection in [&answered, &durable] {
                assert_eq!(
                    mentions(projection, "continuing in a new empty session"),
                    replaced,
                    "{:#?}",
                    projection.transcript
                );
                assert_eq!(mentions(projection, "[session restarted]"), replaced);
                if std::env::var_os("MJ_TEST_MOVE_DROP_NOTICE").is_some_and(|value| value == "1") {
                    assert_eq!(
                        mentions(projection, "container size"),
                        1,
                        "{:#?}",
                        projection.transcript
                    );
                    assert_eq!(
                        mentions(projection, "were dropped"),
                        1,
                        "{:#?}",
                        projection.transcript
                    );
                }
                // The person sees one line about the stopped sub-agent.
                assert_eq!(
                    mentions(projection, "Suspend stopped 1 working sub-agent"),
                    usize::from(stopped_subagents == StoppedSubagents::One),
                    "{:#?}",
                    projection.transcript
                );
            }
        }
        FreshNativeOpening::Unexplained => {
            let error = restored.expect_err("a substituted native session must be refused");
            assert!(
                format!("{error:#}").contains("expected native-session"),
                "{error:#}"
            );
            // Nothing was delivered, so the next resume still tells the model.
            if stopped_subagents == StoppedSubagents::One {
                assert_eq!(
                    crate::database::load_stopped_subagents(session_id).unwrap(),
                    std::slice::from_ref(&stopped)
                );
            }
            assert_eq!(
                controller.state.sessions[session_id]
                    .native_session_id
                    .as_deref(),
                Some("native-session")
            );
            // The failed attempt's lines reached the durable projection while
            // the controller waited for the worker. The rollback puts the
            // archived projection back, so a failed attempt leaves no lines.
            let synced = crate::database::load_materialized_session(session_id)
                .unwrap()
                .unwrap();
            assert!(
                mentions(&synced, "continuing in a new empty session") > 0,
                "{:#?}",
                synced.transcript
            );
            restore_projection_after_failed_resume(session_id, &verified.canonical_session, false);
            assert_eq!(
                crate::database::load_materialized_session(session_id).unwrap(),
                Some(archived_projection)
            );
        }
    }
}

#[cfg(unix)]
#[test]
fn restore_fences_old_generation_with_and_without_rebuild() {
    fresh_native_resume_for_each_harness(
        "restore_fences_old_generation_with_and_without_rebuild",
        FreshNativeOpening::NothingToLoad,
        StoppedSubagents::None,
    );
}

// Hard-won: live Move to bare omitted its dropped-settings transcript notice.
#[cfg(unix)]
#[test]
fn move_to_bare_records_dropped_settings_in_transcript() {
    fresh_native_resume_for_each_harness(
        "move_to_bare_records_dropped_settings_in_transcript",
        FreshNativeOpening::NothingToLoad,
        StoppedSubagents::None,
    );
}

#[cfg(unix)]
#[test]
fn live_sync_nonroute_restore_cancels_and_excludes_writer() {
    fresh_native_resume_for_each_harness(
        "live_sync_nonroute_restore_cancels_and_excludes_writer",
        FreshNativeOpening::NothingToLoad,
        StoppedSubagents::None,
    );
}

// Hard-won: a second harness switch after suspend lost the pending handoff.
#[cfg(unix)]
#[test]
fn a_cross_harness_resume_preserves_saved_context_and_stopped_subagent_notes() {
    fresh_native_resume_for_each_harness(
        "a_cross_harness_resume_preserves_saved_context_and_stopped_subagent_notes",
        FreshNativeOpening::CrossHarness,
        StoppedSubagents::One,
    );
}

/// R7-5: a session suspended before its native session was ever prompted.
/// Claude Code and Codex write nothing for a native session until its first
/// prompt, so its archive holds no native files and the restore names no
/// native session to load. The worker opens a fresh one, the resume accepts
/// it, records the new identity, and the session answers prompts.
// Hard-won: 2f8ec62e13d6: retries of never-prompted sessions rejected the fresh native ID every time.
// Hard-won: #1618: the restore asked Codex to load an archived thread that had no native files.
#[cfg(unix)]
#[test]
fn a_never_prompted_session_resumes_into_the_fresh_native_session_its_worker_opened() {
    fresh_native_resume_for_each_harness(
        "a_never_prompted_session_resumes_into_the_fresh_native_session_its_worker_opened",
        FreshNativeOpening::NothingToLoad,
        StoppedSubagents::None,
    );
}

/// The identity check still protects history: a worker that opens a different
/// native session without saying it replaced an unused one is refused, and the
/// failed attempt leaves nothing behind in the transcript.
// Hard-won: 2f8ec62e13d6: failed resume attempts left restart rows in the durable transcript.
#[cfg(unix)]
#[test]
fn a_resume_that_opens_another_native_session_without_cause_is_refused() {
    fresh_native_resume_for_each_harness(
        "a_resume_that_opens_another_native_session_without_cause_is_refused",
        FreshNativeOpening::Unexplained,
        StoppedSubagents::None,
    );
}

/// A parent whose suspend stopped a sub-agent tells its model on the first
/// prompt after the resume, through the relay's hidden context, and tells the
/// person in one conversation line. The record forgets the child once the
/// relay has the note.
// Hard-won: d0e60898c487: after suspend stopped its children, the resumed model still believed they were running.
#[cfg(unix)]
#[test]
fn a_resume_tells_the_agent_and_the_person_which_sub_agents_the_suspend_stopped() {
    fresh_native_resume_for_each_harness(
        "a_resume_tells_the_agent_and_the_person_which_sub_agents_the_suspend_stopped",
        FreshNativeOpening::ReplacesUnused,
        StoppedSubagents::One,
    );
}

/// A resume that fails keeps the list, so the next resume tells the model.
#[cfg(unix)]
#[test]
fn a_failed_resume_keeps_the_stopped_sub_agents_for_the_next_one() {
    fresh_native_resume_for_each_harness(
        "a_failed_resume_keeps_the_stopped_sub_agents_for_the_next_one",
        FreshNativeOpening::Unexplained,
        StoppedSubagents::One,
    );
}

/// A worker may stand a new native session in for the archived one only when
/// it names that exact session as the unused one it replaced.
#[test]
fn only_the_archived_unused_session_may_be_replaced_on_resume() {
    assert!(restored_native_session_accepted(
        "archived", "archived", None
    ));
    assert!(restored_native_session_accepted(
        "archived",
        "fresh",
        Some("archived")
    ));
    assert!(!restored_native_session_accepted("archived", "fresh", None));
    assert!(!restored_native_session_accepted(
        "archived",
        "fresh",
        Some("another")
    ));
}

// Hard-won: c77d71fc3 review: an intact stopped Apple container was never started by Resume.
#[test]
fn resume_starts_retained_apple_containers_before_probing_their_worker() {
    use crate::controller::environment::{
        ResumeEnvironment, TargetAvailability, classify_resume_environment,
        resume_checkout_available, target_availability,
    };

    const CHILD: &str = "MJ_RESUME_APPLE_START_TEST";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new("controller::resume::tests::resume_starts_retained_apple_containers_before_probing_their_worker")
            .env(CHILD, "1").isolated_store(directory.path()).run();
        return;
    }
    struct AppleEngine {
        container: String,
        remote: bool,
        running: Mutex<bool>,
        fail_start: bool,
        commands: Mutex<Vec<String>>,
    }
    impl CommandExecutor for AppleEngine {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            assert_eq!(command.program == "ssh", self.remote);
            self.commands.lock().unwrap().push(command.purpose.clone());
            let mut running = self.running.lock().unwrap();
            let (status, stdout) = match command.purpose.as_str() {
                "check retained Apple container" => (0, format!("{}\n", self.container)),
                "list running Apple containers" => (
                    0,
                    if *running {
                        format!("{}\n", self.container)
                    } else {
                        String::new()
                    },
                ),
                "start retained Apple container" => {
                    if self.fail_start {
                        (1, String::new())
                    } else {
                        *running = true;
                        (0, String::new())
                    }
                }
                "probe retained environment directory" => (0, "present\n".into()),
                "probe Mjolnir worker root" if *running => (0, "recoverable\n".into()),
                "probe Mjolnir worker root" => (1, String::new()),
                "probe Mjolnir worker daemon liveness" => {
                    assert!(*running, "worker probe ran inside a stopped container");
                    (0, "dead\n".into())
                }
                other => anyhow::bail!("unexpected operation {other}"),
            };
            Ok(CommandOutput {
                status,
                stdout: stdout.into_bytes(),
                stderr: Vec::new(),
            })
        }
    }
    let id = "0123456789abcdef0123456789abcdef";
    for remote in [false, true] {
        for (running, fail_start) in [(false, false), (true, false), (false, true)] {
            let mut config = resume_compatibility_config();
            config.profiles.insert(
                "codex".into(),
                HarnessProfile::new(
                    mj_core::config::HarnessKind::Codex,
                    PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap()).join("codex"),
                ),
            );
            let TargetTemplate::LocalPodman { container } = config.targets["podman"].clone() else {
                unreachable!()
            };
            let template = if remote {
                TargetTemplate::SshAppleContainer {
                    container,
                    ssh: mj_core::config::SshConnection {
                        host: "apple.invalid".into(),
                        user: None,
                        identity_file: None,
                        extra_args: Vec::new(),
                        os: Default::default(),
                    },
                }
            } else {
                TargetTemplate::AppleContainer { container }
            };
            config.targets.insert("apple".into(), template);
            let container_id = targets::resource_name(id).unwrap();
            let mut session = checkpoint_test_session(id);
            session.state = SessionState::Error;
            session.target_template_id = "apple".into();
            session.target = Some(Box::new(if remote {
                TargetLocator::SshAppleContainer {
                    host: "apple.invalid".into(),
                    container_id: container_id.clone(),
                    borrowed_from: None,
                }
            } else {
                TargetLocator::AppleContainer {
                    container_id: container_id.clone(),
                    borrowed_from: None,
                }
            }));
            let controller = Controller {
                config,
                state: State {
                    environment_owners: [(id.into(), id.into())].into(),
                    sessions: [(id.into(), session)].into_iter().collect(),
                    ..State::default()
                },
            };
            let engine = AppleEngine {
                container: container_id,
                remote,
                running: Mutex::new(running),
                fail_start,
                commands: Mutex::default(),
            };
            let checkout = resume_checkout_available(&controller, id, &engine);
            if running {
                assert!(checkout.unwrap());
            } else {
                assert_eq!(
                    checkout.unwrap_err().to_string(),
                    "cannot inspect pending checkout recovery"
                );
            }
            let commands = std::mem::take(&mut *engine.commands.lock().unwrap());
            assert_eq!(commands[0], "check retained Apple container");
            assert!(
                !commands
                    .iter()
                    .any(|name| name == "start retained Apple container")
            );
            assert_eq!(*engine.running.lock().unwrap(), running);

            let restart = target_availability(&controller, id, &engine);
            if fail_start {
                assert!(restart.is_err());
            } else {
                assert_eq!(restart.unwrap(), TargetAvailability::Reachable);
            }
            let commands = std::mem::take(&mut *engine.commands.lock().unwrap());
            assert_eq!(commands[0], "check retained Apple container");
            assert_eq!(
                commands
                    .iter()
                    .any(|name| name == "start retained Apple container"),
                !running
            );
            assert_eq!(*engine.running.lock().unwrap(), !fail_start);

            // Exercise Resume independently from the Restart probe.
            *engine.running.lock().unwrap() = running;
            let condition = classify_resume_environment(&controller, id, &engine);
            if fail_start {
                assert!(matches!(condition, ResumeEnvironment::Unknown(_)));
                assert!(
                    !engine
                        .commands
                        .lock()
                        .unwrap()
                        .iter()
                        .any(|name| name.contains("worker daemon liveness"))
                );
            } else {
                assert!(matches!(condition, ResumeEnvironment::WorkerMissing));
            }
            assert_eq!(
                engine
                    .commands
                    .lock()
                    .unwrap()
                    .iter()
                    .any(|name| name == "start retained Apple container"),
                !running
            );
        }
    }
}

// Hard-won: 4c7ea3e31 review: a reachable bare host hid a deleted worker root from archive recovery.
#[cfg(unix)]
#[test]
fn resume_distinguishes_absent_bare_roots_from_empty_or_unknown_roots() {
    use crate::controller::environment::{ResumeEnvironment, classify_resume_environment};
    use crate::controller::worker_binary::{WorkerRecovery, worker_recovery};
    const CHILD: &str = "MJ_RESUME_BARE_ROOT_TEST";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new("controller::resume::tests::resume_distinguishes_absent_bare_roots_from_empty_or_unknown_roots")
            .env(CHILD, "1").isolated_store(directory.path()).run();
        return;
    }
    // Execute the actual listing/liveness scripts. The SSH host shell is run
    // locally so both its quoting and its home-relative root are exercised.
    struct HostShell {
        home: PathBuf,
    }
    impl CommandExecutor for HostShell {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            assert!(matches!(
                command.purpose.as_str(),
                "probe retained target before Restart"
                    | "probe Mjolnir worker root"
                    | "probe Mjolnir worker daemon liveness"
                    | "probe retained environment directory"
            ));
            let mut local = if command.program == "ssh" {
                CommandSpec::new(
                    "sh",
                    vec!["-c".into(), command.args.last().unwrap().clone()],
                )
            } else {
                command.clone()
            };
            local.cwd = Some(self.home.clone());
            ProcessExecutor.execute(&local)
        }
    }
    let id = "0123456789abcdef0123456789abcdef";
    for remote in [false, true] {
        let home = tempfile::tempdir().unwrap();
        let relative = if remote {
            PathBuf::from(format!(".local/share/hel/workers/{id}"))
        } else {
            PathBuf::from("worker's retained roots").join(id)
        };
        let root = home.path().join(&relative);
        std::fs::create_dir_all(&root).unwrap();
        let mut session = checkpoint_test_session(id);
        session.state = SessionState::Error;
        session.native_session_id = None;
        let checkout = home.path().join("current-checkout");
        std::fs::create_dir_all(&checkout).unwrap();
        session.project_directory = Some(checkout.clone());
        session.target_template_id = if remote { "ssh-bare" } else { "local-bare" }.into();
        session.target = Some(Box::new(if remote {
            TargetLocator::SshBare {
                host: "builder".into(),
                workspace: home.path().join("workspace").join(id),
                worker_id: None,
            }
        } else {
            TargetLocator::LocalBare {
                worker_root: root.clone(),
            }
        }));
        let mut config = resume_compatibility_config();
        config.profiles.insert(
            "codex".into(),
            HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                home.path().join("profile-config"),
            ),
        );
        let mut controller = Controller {
            config,
            state: State {
                environment_owners: [(id.into(), id.into())].into(),
                sessions: [(id.into(), session)].into_iter().collect(),
                ..State::default()
            },
        };
        let executor = HostShell {
            home: home.path().into(),
        };
        match classify_resume_environment(&controller, id, &executor) {
            ResumeEnvironment::WorkerMissing => {}
            ResumeEnvironment::Unknown(error) => panic!("remote={remote}: {error:#}"),
            _ => panic!("remote={remote}: empty root was not classified for repair"),
        }
        let (backend, worker_root) = controller.worker_placement(id).unwrap();
        assert_eq!(
            worker_recovery(&executor, &backend, id, &worker_root),
            WorkerRecovery::NothingToRecover
        );
        controller
            .state
            .sessions
            .get_mut(id)
            .unwrap()
            .native_session_id = Some("retained-native".into());
        // Hard-won: 98a60381e: an old bootstrap seed cannot establish current relay state.
        let stale_seed = root.join(mj_core::relay::RESTORED_RELAY_SEED_FILE);
        std::fs::write(&stale_seed, b"old bootstrap input").unwrap();
        assert_eq!(
            worker_recovery(&executor, &backend, id, &worker_root),
            WorkerRecovery::NothingToRecover
        );
        std::fs::remove_file(stale_seed).unwrap();
        std::fs::remove_dir(&root).unwrap();
        assert!(matches!(
            classify_resume_environment(&controller, id, &executor),
            ResumeEnvironment::ParentDataMissing
        ));
        // Missing ancestors prove runtime absence, never checkout loss.
        std::fs::remove_dir_all(root.parent().unwrap()).unwrap();
        assert!(matches!(
            classify_resume_environment(&controller, id, &executor),
            ResumeEnvironment::ParentDataMissing
        ));
        std::fs::remove_dir_all(&checkout).unwrap();
        assert!(matches!(
            classify_resume_environment(&controller, id, &executor),
            ResumeEnvironment::Absent
        ));
        std::fs::create_dir_all(root.parent().unwrap()).unwrap();
        // The other caller keeps its existing no-relay recovery semantics.
        assert_eq!(
            worker_recovery(&executor, &backend, id, &worker_root),
            WorkerRecovery::NothingToRecover
        );
        // A present non-directory is evidence of an unusable lookup, not loss.
        std::fs::write(&root, "keep this unexpected file").unwrap();
        assert!(matches!(
            classify_resume_environment(&controller, id, &executor),
            ResumeEnvironment::Unknown(_)
        ));
        assert_eq!(
            std::fs::read_to_string(&root).unwrap(),
            "keep this unexpected file"
        );
    }
}

#[test]
fn cross_target_resume_refuses_originless_and_origin_backed_raw_origin_delta_archives() {
    const CHILD: &str = "MJ_TEST_RAW_ORIGIN_DELTA_CROSS_TARGET_RESUME_CHILD";
    let temp = tempfile::tempdir().unwrap();
    if std::env::var_os(CHILD).is_none() {
        IsolatedTest::new(crate::controller::test_support::test_name(
            module_path!(),
            "cross_target_resume_refuses_originless_and_origin_backed_raw_origin_delta_archives",
        ))
        .env(CHILD, "1")
        .isolated_store(temp.path())
        .run();
        return;
    }

    let repo = temp.path().join("repo");
    std::fs::create_dir_all(&repo).unwrap();
    let run_git = |args: &[&str]| {
        let output = std::process::Command::new("git")
            .arg("-C")
            .arg(&repo)
            .args(args)
            .env("GIT_AUTHOR_NAME", "Test")
            .env("GIT_AUTHOR_EMAIL", "test@example.com")
            .env("GIT_COMMITTER_NAME", "Test")
            .env("GIT_COMMITTER_EMAIL", "test@example.com")
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "git {args:?}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
    };
    run_git(&["init", "--initial-branch=main"]);
    std::fs::write(repo.join("README.md"), "hello\n").unwrap();
    run_git(&["add", "README.md"]);
    run_git(&["commit", "-m", "initial"]);

    let profile_home = temp.path().join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();

    let local_origin = format!("file://{}", repo.display());
    for (case_name, origin_url, expect_preflight_pass, expected_message) in [
        ("originless", None, false, "no Git origin remote"),
        ("local-origin", Some(local_origin), false, "network Git URL"),
        (
            "origin-backed",
            Some("https://example.com/repo.git".to_owned()),
            true,
            "resume before rejecting cross-target origin-delta",
        ),
    ] {
        let session_id = format!("raw-resume-{case_name}");
        let snapshot = mj_checkpoint::snapshot::capture_session_snapshot(
            &mj_checkpoint::archive::SystemGit,
            &[mj_checkpoint::checkpoint::raw_snapshot_input(
                "project",
                &repo,
                None,
                origin_url.clone(),
                temp.path().join(format!("{case_name}.pack")),
            )],
            &mj_checkpoint::snapshot::SessionCaptureConsent::default(),
        )
        .unwrap()
        .repositories
        .remove("project")
        .unwrap();

        let archive_path = temp.path().join(format!("{session_id}.hel.zip"));
        let mut session = checkpoint_test_session(&session_id);
        session.target_template_id = "local-bare".into();
        session.project_directory = Some(temp.path().join("absent-retired-clone"));
        session.state = SessionState::Stopped;
        let bundle = mj_core::config::ProjectBundle {
            primary_repo: "repo".into(),
            repositories: vec![mj_core::config::ProjectRepository {
                id: "repo".into(),
                github: None,
                local: Some(repo.clone()),
                destination: std::path::PathBuf::from("repo"),
                git_ref: None,
                mbx_namespace: None,
            }],
        };
        session.project = Some(std::sync::Arc::new(
            mj_core::repository::ProjectBundleSnapshot {
                bundle: bundle.clone(),
                identities: [(
                    "repo".into(),
                    mj_core::repository::RepositoryIdentity::Local(repo.clone()),
                )]
                .into_iter()
                .collect(),
                network_sources: Default::default(),
                plain_directories: Default::default(),
            },
        ));
        let canonical = mj_core::archive::CanonicalSessionSnapshot {
            uncertain_steering: None,
            pending_prompt_context: None,
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            native_use_evidence: None,
            event_frontier: 0,
            event_frontier_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
            session: mj_core::archive::CanonicalSessionState {
                execution: mj_core::archive::CanonicalExecutionState::Idle,
                last_activity_at_ms: None,
                session_title: None,
                configuration: Default::default(),
            },
            transcript: Vec::new(),
            queued_prompts: Vec::new(),
            mailbox: Default::default(),
        };
        let sha256 = mj_checkpoint::archive::write_archive_hashed(
            &archive_path,
            &mj_checkpoint::archive::ArchiveInput {
                session: mj_core::archive::SessionManifest {
                    id: session_id.clone(),
                    title: session.title.clone(),
                    harness_kind: session.harness_kind,
                    profile_id: session.last_profile.clone(),
                    native_session_id: "native-1".into(),
                    created_at: "2026-11-21T00:00:00Z".into(),
                    checkpointed_at: "2026-11-21T00:00:00Z".into(),
                    hel_version: env!("CARGO_PKG_VERSION").into(),
                    relay_version: String::new(),
                    adapter_version: String::new(),
                },
                target: mj_core::archive::TargetManifest {
                    template_id: "local-bare".into(),
                    target_kind: "local-bare".into(),
                    details: Default::default(),
                },
                bundle: mj_core::archive::BundleManifest {
                    id: "project".into(),
                    primary_repository: "project".into(),
                },
                canonical_session: canonical,
                native_artifacts: Vec::new(),
                repositories: vec![mj_checkpoint::archive::RepositorySnapshot {
                    metadata: mj_checkpoint::archive::RepositoryMetadata {
                        id: "project".into(),
                        relative_destination: std::path::PathBuf::from("project"),
                        checkout_subdirectory: None,
                        origin: snapshot.origin_url.clone().unwrap_or_default(),
                        push_urls: Vec::new(),
                        remote_workspace: false,
                        plain_directory: false,
                        base_commit: String::new(),
                        head_commit: snapshot.head.commit().to_owned(),
                        branch: Some("refs/heads/main".into()),
                        review_refs_metadata_only: false,
                        review_baseline_ref: None,
                        saved_refs: Default::default(),
                        stash_stack: Vec::new(),
                        git_operation: None,
                        origin_delta: Some(Box::new(snapshot.metadata)),
                    },
                    origin_delta_pack: snapshot.pack,
                    committed_bundle: Vec::new(),
                    staged_patch: Vec::new(),
                    unstaged_patch: Vec::new(),
                    untracked_tar: Vec::new(),
                    operation_payloads: None,
                    linked_worktrees: Vec::new(),
                }],
            },
        )
        .unwrap();
        session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
            archive_path,
            sha256,
            event_frontier: 0,
            created_at: "2026-11-21T00:00:00Z".into(),
        }));

        let mut config = resume_compatibility_config();
        config.targets.insert(
            "podman".into(),
            serde_json::from_value(serde_json::json!({
                "kind": "local-podman",
                "image": "session-base:latest"
            }))
            .unwrap(),
        );
        config.profiles.insert(
            "codex".into(),
            HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_home.clone()),
        );
        let mut controller = Controller {
            config,
            state: State {
                environment_owners: [(session_id.clone(), session_id.clone())].into(),
                sessions: [(session_id.clone(), session)].into_iter().collect(),
                ..State::default()
            },
        };
        let error = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(crate::controller::test_support::worker_test_scope_async(
                &session_id,
                controller.resume_session_controlled(
                    &session_id,
                    "codex",
                    "podman",
                    SessionResumeOptions {
                        additional_mounts: None,
                        resource_allocation: None,
                        discard_queue: false,
                    },
                    &RefusingExecutor("resume before rejecting cross-target origin-delta"),
                ),
            ))
            .expect_err("cross-target resume must be refused");
        let detail = format!("{error:#}");
        if expect_preflight_pass {
            assert!(
                !detail.contains("original target") && !detail.contains("no Git origin remote"),
                "{case_name}: origin-backed OriginDelta should pass cross-target preflight: {detail}"
            );
            let verified = mj_checkpoint::archive::verify_archive_streaming(
                &controller.state.sessions[&session_id]
                    .checkpoint
                    .as_ref()
                    .unwrap()
                    .archive_path,
            )
            .unwrap();
            let derived = super::super::network_git::bundle_from_manifest_for_session(
                &verified.manifest,
                Some(&controller.state.sessions[&session_id]),
                Some(&controller.config),
            )
            .unwrap();
            assert_eq!(derived.primary, "repo");
            assert_eq!(
                derived.repositories[0].url.as_deref(),
                Some("https://example.com/repo.git")
            );
            assert_eq!(derived.repositories[0].destination, "repo");
        } else {
            assert!(
                detail.contains(expected_message),
                "{case_name}: unexpected error: {detail}"
            );
        }
    }
}

#[test]
fn workspace_to_raw_origin_delta_creates_managed_clone_instead_of_reusing_linked_worktree() {
    let temp = tempfile::tempdir().unwrap();
    let origin = temp.path().join("origin.git");
    std::fs::create_dir_all(&origin).unwrap();
    let run_git = |dir: &std::path::Path, args: &[&str]| {
        let output = std::process::Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .env("GIT_AUTHOR_NAME", "Test")
            .env("GIT_AUTHOR_EMAIL", "test@example.com")
            .env("GIT_COMMITTER_NAME", "Test")
            .env("GIT_COMMITTER_EMAIL", "test@example.com")
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "git {args:?}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
    };
    run_git(&origin, &["init", "--bare", "--initial-branch=main"]);
    let source = temp.path().join("source");
    let clone = std::process::Command::new("git")
        .args(["clone"])
        .arg(&origin)
        .arg(&source)
        .output()
        .unwrap();
    assert!(clone.status.success());
    std::fs::write(source.join("README.md"), "hello\n").unwrap();
    run_git(&source, &["add", "README.md"]);
    run_git(&source, &["commit", "-m", "initial"]);
    run_git(&source, &["push", "-u", "origin", "main"]);

    let session_id = "w2r-origin-delta";
    // Create a legacy retained linked-worktree branch that non-OriginDelta would reuse.
    run_git(&source, &["branch", &format!("mj/{session_id}")]);

    let mut session = checkpoint_test_session(session_id);
    session.project = Some(std::sync::Arc::new(
        mj_core::repository::ProjectBundleSnapshot {
            bundle: mj_core::config::ProjectBundle {
                primary_repo: "repo".into(),
                repositories: vec![mj_core::config::ProjectRepository {
                    id: "repo".into(),
                    github: None,
                    local: Some(source.clone()),
                    destination: std::path::PathBuf::from("repo"),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
            identities: [(
                "repo".into(),
                mj_core::repository::RepositoryIdentity::Local(source.clone()),
            )]
            .into_iter()
            .collect(),
            network_sources: Default::default(),
            plain_directories: Default::default(),
        },
    ));

    let config = resume_compatibility_config();
    let controller = Controller {
        config,
        state: State::default(),
    };
    let conversion = controller
        .plan_workspace_to_raw(
            &session,
            "local-bare",
            true,
            &crate::targets::ProcessExecutor,
        )
        .unwrap();
    assert!(
        !conversion.reuse_existing_branch,
        "OriginDelta WorkspaceToRaw must never reuse a legacy linked-worktree branch"
    );
    assert_eq!(
        conversion.worktree.kind,
        mj_core::state::ManagedCheckoutKind::Clone
    );
}

#[test]
fn history_cutoff_origin_delta_archive_passes_resume_preflight_without_origin() {
    const CHILD: &str = "MJ_TEST_CUTOFF_ORIGIN_DELTA_PREFLIGHT";
    let temp = tempfile::tempdir().unwrap();
    if std::env::var_os(CHILD).is_none() {
        crate::controller::test_support::IsolatedTest::new(concat!(
            module_path!(),
            "::history_cutoff_origin_delta_archive_passes_resume_preflight_without_origin"
        ))
        .env(CHILD, "1")
        .isolated_store(temp.path())
        .run();
        return;
    }

    let checkout_dir = temp.path().join("cutoff-repo");
    std::fs::create_dir_all(&checkout_dir).unwrap();
    let run_git = |args: &[&str]| -> String {
        let output = std::process::Command::new("git")
            .arg("-C")
            .arg(&checkout_dir)
            .args(args)
            .env("GIT_AUTHOR_NAME", "Test")
            .env("GIT_AUTHOR_EMAIL", "test@example.com")
            .env("GIT_COMMITTER_NAME", "Test")
            .env("GIT_COMMITTER_EMAIL", "test@example.com")
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "git {args:?}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8_lossy(&output.stdout).trim().to_owned()
    };
    run_git(&["init", "--initial-branch=main"]);
    std::fs::write(checkout_dir.join("README.md"), "cutoff\n").unwrap();
    run_git(&["add", "README.md"]);
    run_git(&["commit", "-m", "cutoff"]);
    let cutoff_sha = run_git(&["rev-parse", "HEAD"]);

    let input = mj_checkpoint::checkpoint::cutoff_snapshot_input(
        "repo",
        &checkout_dir,
        Some("cutoff-resume-preflight"),
        vec![cutoff_sha.clone()],
        temp.path().join("cutoff.pack"),
    )
    .unwrap();
    let snapshot = mj_checkpoint::snapshot::capture_session_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &[input],
        &mj_checkpoint::snapshot::SessionCaptureConsent::default(),
    )
    .unwrap()
    .repositories
    .remove("repo")
    .unwrap();
    assert!(snapshot.metadata.history_cutoff);
    assert!(snapshot.metadata.origin_url.is_none());

    let profile_home = temp.path().join("profile");
    std::fs::create_dir_all(&profile_home).unwrap();
    let session_id = "cutoff-resume-preflight".to_owned();
    let mut session = checkpoint_test_session(&session_id);
    session.target_template_id = "podman".into();
    session.state = SessionState::Stopped;
    session.checkout = Some(Box::new(mj_core::remote_git::ExactCheckout {
        repository_id: "repo".into(),
        commit: cutoff_sha.clone(),
        branch: None,
        no_later_history: true,
    }));
    let archive_path = temp.path().join("cutoff.hel.zip");
    let canonical = mj_core::archive::CanonicalSessionSnapshot {
        uncertain_steering: None,
        pending_prompt_context: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 0,
        event_frontier_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        session: mj_core::archive::CanonicalSessionState {
            execution: mj_core::archive::CanonicalExecutionState::Idle,
            last_activity_at_ms: None,
            session_title: None,
            configuration: Default::default(),
        },
        transcript: Vec::new(),
        queued_prompts: Vec::new(),
        mailbox: Default::default(),
        native_use_evidence: None,
    };
    let sha256 = mj_checkpoint::archive::write_archive_hashed(
        &archive_path,
        &mj_checkpoint::archive::ArchiveInput {
            session: mj_core::archive::SessionManifest {
                id: session_id.clone(),
                title: session.title.clone(),
                harness_kind: session.harness_kind,
                profile_id: session.last_profile.clone(),
                native_session_id: "native-cutoff".into(),
                created_at: "2026-11-21T00:00:00Z".into(),
                checkpointed_at: "2026-11-21T00:00:00Z".into(),
                hel_version: env!("CARGO_PKG_VERSION").into(),
                relay_version: String::new(),
                adapter_version: String::new(),
            },
            target: mj_core::archive::TargetManifest {
                template_id: "podman".into(),
                target_kind: "local-podman".into(),
                details: Default::default(),
            },
            bundle: mj_core::archive::BundleManifest {
                id: "default".into(),
                primary_repository: "repo".into(),
            },
            canonical_session: canonical,
            native_artifacts: Vec::new(),
            repositories: vec![mj_checkpoint::archive::RepositorySnapshot {
                metadata: mj_checkpoint::archive::RepositoryMetadata {
                    id: "repo".into(),
                    relative_destination: std::path::PathBuf::from("repo"),
                    checkout_subdirectory: None,
                    origin: String::new(),
                    push_urls: Vec::new(),
                    remote_workspace: false,
                    plain_directory: false,
                    base_commit: String::new(),
                    head_commit: cutoff_sha,
                    branch: Some("refs/heads/main".into()),
                    review_refs_metadata_only: false,
                    review_baseline_ref: None,
                    saved_refs: Default::default(),
                    stash_stack: Vec::new(),
                    git_operation: None,
                    origin_delta: Some(Box::new(snapshot.metadata.clone())),
                },
                origin_delta_pack: snapshot.pack,
                committed_bundle: Vec::new(),
                staged_patch: Vec::new(),
                unstaged_patch: Vec::new(),
                untracked_tar: Vec::new(),
                operation_payloads: None,
                linked_worktrees: Vec::new(),
            }],
        },
    )
    .unwrap();
    session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
        archive_path: archive_path.clone(),
        sha256,
        event_frontier: 0,
        created_at: "2026-11-21T00:00:00Z".into(),
    }));

    assert!(
        select_restore_source(
            &session,
            &Config::default(),
            RestoreScope::FullRestore,
            None,
        )
        .unwrap()
        .missing_repositories
        .is_empty()
    );

    assert!(
        super::super::network_git::checkpoint_has_history_cutoff_origin_delta(&session).unwrap()
    );
    let verified = mj_checkpoint::archive::verify_archive_streaming(&archive_path).unwrap();
    assert!(
        super::super::network_git::manifest_has_history_cutoff_origin_delta(&verified.manifest)
    );
    assert!(
        super::super::network_git::bundle_from_manifest(&verified.manifest).is_err(),
        "empty-origin cutoff manifest must not pass bundle_from_manifest"
    );

    let mut non_cutoff_manifest = verified.manifest.clone();
    non_cutoff_manifest.repositories[0]
        .metadata
        .origin_delta
        .as_mut()
        .unwrap()
        .history_cutoff = false;
    assert!(
        !super::super::network_git::manifest_has_history_cutoff_origin_delta(&non_cutoff_manifest)
    );

    let mut config = resume_compatibility_config();
    config.targets.insert(
        "podman".into(),
        serde_json::from_value(serde_json::json!({
            "kind": "local-podman",
            "image": "session-base:latest"
        }))
        .unwrap(),
    );
    config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_home),
    );
    for (permission, expected) in [
        (
            mj_core::config::PermissionMode::Yolo,
            mj_core::config::ExecutionPolicy::Unconstrained,
        ),
        (
            mj_core::config::PermissionMode::Guardian,
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
        ),
    ] {
        let mut config = config.clone();
        config.guardian.container_permissions = permission;
        let mut controller = Controller {
            config,
            state: State {
                environment_owners: [(session_id.clone(), session_id.clone())].into(),
                sessions: [(session_id.clone(), session.clone())]
                    .into_iter()
                    .collect(),
                ..State::default()
            },
        };
        let accepted = std::sync::atomic::AtomicBool::new(false);
        let error = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(crate::controller::test_support::worker_test_scope_async(
                &session_id,
                controller.resume_session_controlled_with_repository_preflight_and_admission(
                    &session_id,
                    "codex",
                    "podman",
                    SessionResumeOptions {
                        additional_mounts: None,
                        resource_allocation: None,
                        discard_queue: false,
                    },
                    None,
                    &RefusingExecutor("reached provisioning past resume preflight"),
                    || {
                        accepted.store(true, std::sync::atomic::Ordering::SeqCst);
                        let accepted = crate::database::load_session_record(&session_id)
                            .unwrap()
                            .unwrap();
                        assert_eq!(accepted.target_runtime.unwrap().execution_policy, expected);
                    },
                ),
            ))
            .expect_err("RefusingExecutor stops after preflight");
        assert!(
            accepted.load(std::sync::atomic::Ordering::SeqCst),
            "resume never reached admission: {error:#}"
        );
        let detail = format!("{error:#}");
        assert!(
            !detail.contains("has no origin")
                && !detail.contains("repository provenance")
                && !detail.contains("original target"),
            "cutoff origin-delta resume should pass preflight past bundle_from_manifest: {detail}"
        );
    }
}

#[test]
fn cross_target_resume_refuses_legacy_managed_clone_still_on_disk() {
    const CHILD: &str = "MJ_TEST_LEGACY_CLONE_ON_DISK_REFUSAL_CHILD";
    let test_name = crate::controller::test_support::test_name(
        module_path!(),
        "cross_target_resume_refuses_legacy_managed_clone_still_on_disk",
    );
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name)
            .env(CHILD, "1")
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let temp = tempfile::tempdir().unwrap();
    let (checkout, _remote_parent, _remote) = checkout_with_network_remote();
    let base = String::from_utf8(
        Command::new("git")
            .arg("-C")
            .arg(checkout.path())
            .args(["rev-parse", "HEAD"])
            .output()
            .unwrap()
            .stdout,
    )
    .unwrap()
    .trim()
    .to_owned();
    std::fs::write(checkout.path().join("untracked-local.txt"), "precious\n").unwrap();

    let snapshot = mj_checkpoint::archive::collect_git_snapshot(
        &SystemGit,
        checkout.path(),
        &mj_checkpoint::archive::GitCollectionSpec {
            id: "repo".into(),
            relative_destination: "repo".into(),
            history: mj_checkpoint::archive::GitHistoryMode::CloneFrom(base.clone()),
            origin_override: None,
        },
    )
    .unwrap();

    let session_id = "legacy-clone-on-disk".to_owned();
    let archive_path = temp.path().join("legacy-clone.hel.zip");
    let canonical = mj_core::archive::CanonicalSessionSnapshot {
        uncertain_steering: None,
        pending_prompt_context: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 0,
        event_frontier_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        session: mj_core::archive::CanonicalSessionState {
            execution: mj_core::archive::CanonicalExecutionState::Idle,
            last_activity_at_ms: None,
            session_title: None,
            configuration: Default::default(),
        },
        transcript: Vec::new(),
        queued_prompts: Vec::new(),
        mailbox: Default::default(),
        native_use_evidence: None,
    };
    let written = mj_checkpoint::archive::write_archive_hashed(
        &archive_path,
        &mj_checkpoint::archive::ArchiveInput {
            session: mj_core::archive::SessionManifest {
                id: session_id.clone(),
                title: "Legacy Clone".into(),
                harness_kind: mj_core::config::HarnessKind::Codex,
                profile_id: "codex".into(),
                native_session_id: "native-1".into(),
                created_at: "2026-11-21T00:00:00Z".into(),
                checkpointed_at: "2026-11-21T00:00:00Z".into(),
                hel_version: env!("CARGO_PKG_VERSION").into(),
                relay_version: String::new(),
                adapter_version: String::new(),
            },
            target: mj_core::archive::TargetManifest {
                template_id: "local-bare".into(),
                target_kind: "local-bare".into(),
                details: Default::default(),
            },
            bundle: mj_core::archive::BundleManifest {
                id: "repo".into(),
                primary_repository: "repo".into(),
            },
            canonical_session: canonical,
            repositories: vec![snapshot],
            native_artifacts: Vec::new(),
        },
    )
    .unwrap();

    let mut session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
    session.id = session_id.clone();
    session.state = SessionState::Stopped;
    session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        source_repository: checkout.path().to_path_buf(),
        worktree_root: checkout.path().to_path_buf(),
        branch: "master".into(),
        base_commit: Some(base),
        source_project_directory: checkout.path().to_path_buf(),
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        target: mj_core::state::ManagedWorktreeTarget::Local,
    }));
    session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
        created_at: "2026-11-21T00:00:00Z".into(),
        archive_path,
        sha256: written,
        event_frontier: 0,
    }));

    let mut config = Config::default();
    config
        .targets
        .insert("local-bare".into(), TargetTemplate::LocalBare);
    config.targets.insert(
        "podman".into(),
        serde_json::from_value(serde_json::json!({
            "kind": "local-podman",
            "image": "session-base:latest"
        }))
        .unwrap(),
    );
    let profile_home = temp.path().join("codex-home");
    std::fs::create_dir_all(&profile_home).unwrap();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_home),
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.clone(), session_id.clone())].into(),
            sessions: [(session_id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };

    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            &session_id,
            controller.resume_session_controlled(
                &session_id,
                "codex",
                "podman",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &ProcessExecutor,
            ),
        ))
        .expect_err("legacy managed clone still on disk must be refused before acceptance");
    let detail = format!("{error:#}");
    assert!(
        detail.contains("This older session still has a local managed checkout on disk; resume it on its original target first, then suspend or move it."),
        "unexpected refusal: {detail}"
    );
    assert!(
        checkout.path().join("untracked-local.txt").is_file(),
        "refused resume must leave the local managed checkout and its untracked files intact"
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn resolve_move_keep_dir_matches_worker_startup_for_subdirs_nested_repos_and_plain_dirs() {
    let temp = tempfile::tempdir().unwrap();
    let repo = temp.path().join("repo");
    let sub = repo.join("packages/app");
    let nested = repo.join("vendor/nested");
    let plain = temp.path().join("plain-dir");
    std::fs::create_dir_all(&sub).unwrap();
    std::fs::create_dir_all(&nested).unwrap();
    std::fs::create_dir_all(&plain).unwrap();

    for dir in [&repo, &nested] {
        let out = std::process::Command::new("git")
            .args(["init", "-b", "main"])
            .current_dir(dir)
            .output()
            .unwrap();
        assert!(out.status.success(), "git init failed in {}", dir.display());
    }

    let session_id = "move-keep-dir-resolve";
    let backend = targets::TargetLocator::LocalBare {
        worker_root: temp
            .path()
            .join("workers")
            .join(session_id)
            .to_string_lossy()
            .into_owned(),
    };

    for (label, cwd) in [
        ("repo subdirectory", &sub),
        ("nested repository", &nested),
        ("plain directory", &plain),
    ] {
        let mut env = std::collections::BTreeMap::new();
        let startup_keep =
            mj_core::session_keep::install_session_keep_dir(cwd, session_id, &mut env).unwrap();
        let move_keep = resolve_move_keep_dir(&ProcessExecutor, &backend, session_id, cwd).unwrap();
        assert_eq!(
            std::fs::canonicalize(&move_keep).unwrap(),
            startup_keep,
            "Move keep dir must match worker startup MJ_KEEP_DIR for {label}"
        );
    }
}

const MISSING_NATIVE_HISTORY_CHILD: &str = "MJ_MISSING_NATIVE_HISTORY_CHILD";

/// A session whose native conversation the harness lost while its checkout and
/// Mjolnir transcript survived: the state issue #1710 is about.
fn missing_native_history_session(directory: &Path, session_id: &str) -> (SessionRecord, PathBuf) {
    let checkout = directory.join("retained checkout");
    std::fs::create_dir_all(&checkout).unwrap();
    let root = Path::new("/worker roots").join(session_id);
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Error;
    session.native_session_id = Some("missing-native-thread".into());
    session.checkpoint = None;
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: root.clone(),
    }));
    session.target_template_id = "local-bare".into();
    session.project_directory = Some(checkout.clone());
    session.last_profile = "codex".into();
    (session, checkout)
}

fn missing_native_history_controller(directory: &Path, session: SessionRecord) -> Controller {
    let mut config = resume_compatibility_config();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(
            mj_core::config::HarnessKind::Codex,
            directory.join("profile-config"),
        ),
    );
    let session_id = session.id.clone();
    Controller {
        config,
        state: State {
            environment_owners: [(session_id.clone(), session_id.clone())]
                .into_iter()
                .collect(),
            sessions: [(session_id, session)].into_iter().collect(),
            ..State::default()
        },
    }
}

/// The harness home is absent, so `recover_missing_parent_data` cannot rebuild
/// the runtime from durable state; the target still has the checkout.
struct MissingNativeHistoryExecutor;

impl CommandExecutor for MissingNativeHistoryExecutor {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        self.cancellation_requested()
    }

    fn execute_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute(command)
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute_with_stdin(command, input)
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        match command.purpose.as_str() {
            "probe retained environment directory" => Ok(CommandOutput {
                status: 0,
                stdout: b"absent".to_vec(),
                stderr: Vec::new(),
            }),
            "stop Mjolnir worker daemon" => Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            }),
            purpose => panic!("unexpected command in missing native history test: {purpose}"),
        }
    }
}

#[tokio::test]
async fn missing_native_history_without_a_checkpoint_names_the_kept_checkout_and_fresh_session_path()
 {
    if std::env::var_os(MISSING_NATIVE_HISTORY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "missing_native_history_without_a_checkpoint_names_the_kept_checkout_and_fresh_session_path",
        ))
        .env(MISSING_NATIVE_HISTORY_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (session, checkout) = missing_native_history_session(directory.path(), session_id);
    crate::database::save_session(&session).unwrap();
    let mut controller = missing_native_history_controller(directory.path(), session);

    let error = controller
        .recover_missing_parent_data(session_id, false, &MissingNativeHistoryExecutor)
        .await
        .unwrap_err();
    assert!(is_missing_native_history_error(&error));
    let message = format!("{error:#}");
    assert!(message.contains("Codex"), "{message}");
    assert!(message.contains("missing-native-thread"), "{message}");
    assert!(
        message.contains("no recovery archive holds it"),
        "{message}"
    );
    assert!(
        message.contains(&checkout.to_string_lossy().into_owned()),
        "{message}"
    );
    assert!(message.contains("kept untouched"), "{message}");
    assert!(
        message.contains("no blank conversation was started"),
        "{message}"
    );
    for command in [
        "mj transcript --session",
        "mj diff --session",
        "mj export --session",
        "mj fetch --session",
        "mj new",
        "mj destroy --session",
    ] {
        assert!(message.contains(command), "missing {command}: {message}");
    }
    assert!(!message.contains("retry Resume"), "{message}");

    let record = &controller.state.sessions[session_id];
    assert_eq!(record.state, SessionState::Error);
    assert_eq!(record.last_error.as_deref(), Some(message.as_str()));
    let stored = crate::database::load_session_record(session_id)
        .unwrap()
        .unwrap();
    assert_eq!(stored.state, SessionState::Error);
    assert_eq!(
        stored.last_error.as_deref(),
        Some(message.as_str()),
        "the actionable diagnostic must be the one mj sessions shows"
    );
}

#[tokio::test]
async fn a_recovery_archive_for_another_native_session_is_refused_with_both_ids_and_the_fresh_path()
{
    if std::env::var_os(MISSING_NATIVE_HISTORY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_recovery_archive_for_another_native_session_is_refused_with_both_ids_and_the_fresh_path",
        ))
        .env(MISSING_NATIVE_HISTORY_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (mut session, checkout) = missing_native_history_session(directory.path(), session_id);
    session.checkpoint = Some(Box::new(write_checkpoint_gate_archive(
        directory.path(),
        session_id,
        3,
    )));
    session.native_session_id = Some("different-native-thread".into());
    crate::database::save_session(&session).unwrap();
    let mut controller = missing_native_history_controller(directory.path(), session);

    let error = controller
        .recover_missing_parent_data(
            session_id,
            false,
            &RefusingExecutor("a mismatched archive must not touch the target"),
        )
        .await
        .unwrap_err();
    assert!(is_missing_native_history_error(&error));
    let message = format!("{error:#}");
    assert!(message.contains("Codex"), "{message}");
    assert!(message.contains("native-session"), "{message}");
    assert!(message.contains("different-native-thread"), "{message}");
    assert!(
        message.contains(&checkout.to_string_lossy().into_owned()),
        "{message}"
    );
    assert!(
        message.contains("children were kept untouched"),
        "{message}"
    );
    assert!(
        message.contains("Supply a matching recovery archive"),
        "{message}"
    );
    assert!(message.contains("mj new"), "{message}");
    assert!(message.contains("mj destroy --session"), "{message}");
    assert!(!message.contains("retry Resume"), "{message}");

    let record = &controller.state.sessions[session_id];
    assert_eq!(record.state, SessionState::Error);
    assert_eq!(record.last_error.as_deref(), Some(message.as_str()));
    assert_eq!(
        crate::database::load_session_record(session_id)
            .unwrap()
            .unwrap()
            .last_error
            .as_deref(),
        Some(message.as_str())
    );
}

#[tokio::test]
async fn repair_existing_environment_keeps_the_missing_native_history_instruction() {
    if std::env::var_os(MISSING_NATIVE_HISTORY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "repair_existing_environment_keeps_the_missing_native_history_instruction",
        ))
        .env(MISSING_NATIVE_HISTORY_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (session, _) = missing_native_history_session(directory.path(), session_id);
    crate::database::save_session(&session).unwrap();
    let mut controller = missing_native_history_controller(directory.path(), session);

    let error = crate::controller::test_support::worker_test_scope_async(session_id, async {
        controller
            .repair_existing_environment(
                session_id,
                RetainedWorker::Missing,
                false,
                &MissingNativeHistoryExecutor,
            )
            .await
    })
    .await
    .unwrap_err();
    assert!(is_missing_native_history_error(&error));
    let message = format!("{error:#}");
    assert!(!message.contains("Resume repair failed"), "{message}");
    assert!(!message.contains("retry Resume"), "{message}");
    assert!(message.contains("mj new"), "{message}");
    let stored = crate::database::load_session_record(session_id)
        .unwrap()
        .unwrap();
    assert_eq!(stored.state, SessionState::Error);
    assert_eq!(stored.last_error.as_deref(), Some(message.as_str()));
}

#[test]
fn a_started_resume_failure_for_missing_native_history_is_not_wrapped_as_retryable() {
    if std::env::var_os(MISSING_NATIVE_HISTORY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_started_resume_failure_for_missing_native_history_is_not_wrapped_as_retryable",
        ))
        .env(MISSING_NATIVE_HISTORY_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (session, _) = missing_native_history_session(directory.path(), session_id);
    crate::database::save_session(&session).unwrap();
    let mut controller = missing_native_history_controller(directory.path(), session);
    let message = "Codex has no native history for session 0123456789abcdef0123456789abcdef; the existing conversation or goal cannot be resumed. The session, checkout, and Mjolnir transcript were kept; read the transcript, export any work, and start a fresh session instead of retrying Resume.";

    let error = controller
        .keep_started_resume_after_failure(
            session_id,
            anyhow::Error::new(MissingNativeHistoryError::new(message)),
        )
        .unwrap();
    assert!(is_missing_native_history_error(&error));
    assert_eq!(format!("{error:#}"), message);
    let record = &controller.state.sessions[session_id];
    assert_eq!(record.state, SessionState::Error);
    assert_eq!(record.last_error.as_deref(), Some(message));
    assert!(
        !record
            .last_error
            .as_deref()
            .unwrap()
            .contains("retry Resume")
    );
    let stored = crate::database::load_session_record(session_id)
        .unwrap()
        .unwrap();
    assert_eq!(stored.last_error.as_deref(), Some(message));
}

#[test]
fn direct_move_persisted_hold_reaches_deferred_restore_seed() {
    const CHILD: &str = "MJ_TEST_HOLD_RECOVERY_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "direct_move_persisted_hold_reaches_deferred_restore_seed",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let steering = mj_core::archive::CanonicalUncertainSteering {
        command_id: "steer".into(),
        active_prompt_id: "active".into(),
        queued_prompt_id: "mailbox-wake-held".into(),
        message: Some("delivery uncertain".into()),
    };
    let snapshot = mj_core::state::MoveSourceSnapshot {
        archive_path: "source.zip".into(),
        sha256: "digest".into(),
        manifest: None,
        queued_prompts: vec![mj_core::archive::CanonicalQueuedPrompt {
            command_id: "mailbox-wake-held".into(),
            kind: Default::default(),
            content: vec![serde_json::json!({"type":"text", "text":"held"})],
            queued_at_ms: 1,
        }],
        mailbox: None,
        uncertain_steering: Some(steering.clone()),
    };
    let stored = serde_json::to_string(&snapshot).unwrap();
    let recovered = serde_json::from_str(&stored).unwrap();
    let mut canonical = Arc::unwrap_or_clone(claude_prior_snapshot());
    apply_move_source_snapshot(&mut canonical, &recovered);
    let seed = mj_checkpoint::checkpoint::relay_seed_for_restore(
        &canonical,
        true,
        mj_checkpoint::checkpoint::QueueRestorePolicy::Defer,
    )
    .unwrap();
    assert_eq!(seed.uncertain_steering, Some(steering));
    assert_eq!(seed.queued_prompts, snapshot.queued_prompts);
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (session, _) = missing_native_history_session(directory.path(), session_id);
    crate::database::save_session(&session).unwrap();
    let projection = materialized_session_from_canonical(session_id, &canonical).unwrap();
    crate::database::save_materialized_session(&projection).unwrap();
    let (recovered, lost) = repair::current_parent_projection(
        session_id,
        Some(&canonical),
        mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
    )
    .unwrap();
    assert!(lost.is_empty());
    assert_eq!(recovered.queued_prompts, canonical.queued_prompts);
    assert_eq!(recovered.uncertain_steering, canonical.uncertain_steering);
    let (discarded, _) = repair::current_parent_projection(
        session_id,
        Some(&canonical),
        mj_checkpoint::checkpoint::QueueRestorePolicy::Discard,
    )
    .unwrap();
    assert!(discarded.uncertain_steering.is_none());
    let mut without_held = canonical.clone();
    without_held.queued_prompts.clear();
    let projection = materialized_session_from_canonical(session_id, &without_held).unwrap();
    crate::database::save_materialized_session(&projection).unwrap();
    let (removed, _) = repair::current_parent_projection(
        session_id,
        Some(&canonical),
        mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
    )
    .unwrap();
    assert!(removed.uncertain_steering.is_none());
}

#[test]
fn missing_parent_repair_prefers_the_projection_steering_hold() {
    const CHILD: &str = "MJ_TEST_PROJECTED_STEERING_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "missing_parent_repair_prefers_the_projection_steering_hold",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (session, _) = missing_native_history_session(directory.path(), session_id);
    crate::database::save_session(&session).unwrap();

    let mut archived = Arc::unwrap_or_clone(claude_prior_snapshot());
    archived.queued_prompts = vec![mj_core::archive::CanonicalQueuedPrompt {
        command_id: "held-prompt".into(),
        kind: Default::default(),
        content: vec![serde_json::json!({"type":"text","text":"held"})],
        queued_at_ms: 1,
    }];
    archived.uncertain_steering = Some(mj_core::archive::CanonicalUncertainSteering {
        command_id: "steer-archive".into(),
        active_prompt_id: "first".into(),
        queued_prompt_id: "held-prompt".into(),
        message: Some("archived hold".into()),
    });
    let projection = materialized_session_from_canonical(session_id, &archived).unwrap();
    crate::database::save_materialized_session(&projection).unwrap();

    let ordinal = projection.applied_event_ordinal + 1;
    let previous_digest = projection.applied_event_digest.clone();
    let first_digest = "1".repeat(64);
    let digest = first_digest.clone();
    let projected = mj_core::relay::SteeringOperation {
        command_id: "steer-projected".into(),
        active_prompt_id: "first".into(),
        queued_prompt_id: "held-prompt".into(),
        status: mj_core::relay::SteeringStatus::Pending,
        message: None,
    };
    crate::database::apply_projection_page(
        session_id,
        crate::database::read_projection_generation(session_id).unwrap(),
        move |page| {
            page.apply(
                ordinal,
                &previous_digest,
                &digest,
                &mj_core::storage::MaterializedSessionMutation::default(),
            )?;
            page.apply_steering(Some(&mj_core::relay::SteeringEvent::Queued(projected)));
            page.apply_steering(Some(&mj_core::relay::SteeringEvent::DeliveryUnconfirmed {
                command_id: "steer-projected".into(),
                message: "worker reported uncertain".into(),
            }));
            Ok(())
        },
    )
    .unwrap();

    let (recovered, lost) = repair::current_parent_projection(
        session_id,
        Some(&archived),
        mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
    )
    .unwrap();
    assert!(lost.is_empty());
    let hold = recovered
        .uncertain_steering
        .expect("the projection hold replaces the older copy");
    assert_eq!(hold.command_id, "steer-projected");
    assert_eq!(hold.message.as_deref(), Some("worker reported uncertain"));

    // A projected resolution suppresses the archive's stale hold.
    let ordinal = ordinal + 1;
    let previous_digest = first_digest;
    let digest = "2".repeat(64);
    crate::database::apply_projection_page(
        session_id,
        crate::database::read_projection_generation(session_id).unwrap(),
        move |page| {
            page.apply(
                ordinal,
                &previous_digest,
                &digest,
                &mj_core::storage::MaterializedSessionMutation::default(),
            )?;
            page.apply_steering(Some(&mj_core::relay::SteeringEvent::ResolveCompleted));
            Ok(())
        },
    )
    .unwrap();
    let (resolved, _) = repair::current_parent_projection(
        session_id,
        Some(&archived),
        mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
    )
    .unwrap();
    assert!(resolved.uncertain_steering.is_none());
}

#[test]
fn resume_running_remote_missing_container_enters_retained_checkout_repair() {
    if !isolated_restore_source_test(
        "resume_running_remote_missing_container_enters_retained_checkout_repair",
    ) {
        return;
    }
    struct MissingContainer;
    impl CommandExecutor for MissingContainer {
        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            let (status, stdout) = match command.purpose.as_str() {
                "check for Mjolnir session container" => (1, Vec::new()),
                "probe retained environment directory" => (0, b"present\n".to_vec()),
                other => anyhow::bail!("unexpected command before repair: {other}"),
            };
            Ok(CommandOutput {
                status,
                stdout,
                stderr: Vec::new(),
            })
        }
        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
    }
    let _writer = crate::database::install_isolated_test_writer();
    let id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(id);
    session.target = Some(Box::new(TargetLocator::SshPodman {
        host: "builder.test".into(),
        container_id: mj_core::targets::resource_name(id).unwrap(),
        workspace_storage: mj_core::state::PodmanWorkspaceLocator::HostPath {
            path: "/retained".into(),
            helper: vec![],
            resource: "retained".into(),
        },
        borrowed_from: None,
    }));
    session.project_directory = Some("/retained/project".into());
    let mut config = resume_compatibility_config();
    config.targets.insert(
        "podman".into(),
        TargetTemplate::SshPodman {
            ssh: mj_core::config::SshConnection {
                host: "builder.test".into(),
                user: None,
                identity_file: None,
                extra_args: vec![],
                os: Default::default(),
            },
            container: serde_json::from_value(serde_json::json!({})).unwrap(),
        },
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.into(), id.into())].into(),
            sessions: [(id.into(), session)].into(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    let accepted = std::sync::atomic::AtomicBool::new(false);
    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            id,
            controller.resume_session_controlled_with_repository_preflight_and_admission(
                id,
                "codex",
                "podman",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                None,
                &MissingContainer,
                || {
                    accepted.store(true, std::sync::atomic::Ordering::SeqCst);
                },
            ),
        ))
        .unwrap_err();
    assert!(
        accepted.load(std::sync::atomic::Ordering::SeqCst),
        "did not enter repair: {error:#}"
    );
    assert!(
        format!("{error:#}").contains("no recovery copy holds the missing parent history"),
        "{error:#}"
    );
}

#[test]
fn resume_missing_checkout_rejects_a_new_mirror_after_preflight() {
    if !isolated_restore_source_test("resume_missing_checkout_rejects_a_new_mirror_after_preflight")
    {
        return;
    }
    struct MissingCheckout;
    impl CommandExecutor for MissingCheckout {
        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            let stdout = match command.purpose.as_str() {
                "probe retained target before Restart" => "",
                "probe Mjolnir worker daemon liveness" => "alive",
                "probe retained environment directory" => "absent",
                "probe Mjolnir worker root" => "checkout-partial",
                other => anyhow::bail!("unexpected repair command: {other}"),
            };
            Ok(CommandOutput {
                status: 0,
                stdout: stdout.as_bytes().to_vec(),
                stderr: vec![],
            })
        }
    }
    let _writer = crate::database::install_isolated_test_writer();
    let id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(id);
    session.state = SessionState::Error;
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: PathBuf::from(format!("/workers/{id}")),
    }));
    session.project_directory = Some("/missing-checkout".into());
    let mut config = resume_compatibility_config();
    config.bundles.insert(
        session.bundle_id.clone(),
        local_bundle(Path::new("/missing-checkout")),
    );
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.into(), id.into())].into(),
            sessions: [(id.into(), session.clone())].into(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    let manifest = mj_checkpoint::mirror::Manifest {
        files: crate::controller::test_support::mirror_git_parts(id, &["project"]),
        repositories_covered: vec!["project".into()],
        primary_repository: None,
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: mj_core::relay::GitCapture::Borrowed,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    let json = serde_json::to_string(&manifest).unwrap();
    crate::database::publish_generation(id, 1, 0, "one", &json, false).unwrap();
    let first =
        select_restore_source(&session, &controller.config, RestoreScope::GitOnly, None).unwrap();
    let receipt = ResumeRepositorySourceReceipt {
        session_id: id.into(),
        bundle_id: session.bundle_id.clone(),
        checkpoint_sha256: first.source.id().unwrap().receipt_key(),
        repositories: vec![],
    };
    crate::database::publish_generation(id, 2, 0, "two", &json, false).unwrap();
    let second =
        select_restore_source(&session, &controller.config, RestoreScope::GitOnly, None).unwrap();
    assert_ne!(
        second.source.id().unwrap().receipt_key(),
        receipt.checkpoint_sha256
    );
    let accepted = std::sync::atomic::AtomicBool::new(false);
    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            id,
            controller.resume_session_controlled_with_repository_preflight_and_admission(
                id,
                &session.last_profile,
                &session.target_template_id,
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                Some(receipt),
                &MissingCheckout,
                || {
                    accepted.store(true, std::sync::atomic::Ordering::SeqCst);
                },
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("the session's checkpoint changed; run Resume again"),
        "{error:#}"
    );
    assert!(!accepted.load(std::sync::atomic::Ordering::SeqCst));
}

#[test]
fn direct_move_uses_source_snapshot_when_older_recovery_copy_fails() {
    if !isolated_restore_source_test(
        "direct_move_uses_source_snapshot_when_older_recovery_copy_fails",
    ) {
        return;
    }
    struct SourceCheckout;
    impl CommandExecutor for SourceCheckout {
        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            assert_eq!(
                command.purpose,
                "resolve checkout top level for session keep directory"
            );
            Ok(CommandOutput {
                status: 0,
                stdout: b"\n/source\n".to_vec(),
                stderr: vec![],
            })
        }
    }
    let _writer = crate::database::install_isolated_test_writer();
    let id = "0123456789abcdef0123456789abcdef";
    let dir = tempfile::tempdir().unwrap();
    let archive =
        crate::controller::test_support::write_network_checkpoint_archive(dir.path(), id, 7);
    let legacy_checkpoint = archive.clone();
    let verified = verify_archive_streaming(&archive.archive_path).unwrap();
    let mut session = checkpoint_test_session(id);
    session.state = SessionState::Stopped;
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: PathBuf::from(format!("/workers/{id}")),
    }));
    session.project_directory = Some("/source".into());
    let mut stale = archive.clone();
    stale.archive_path = dir.path().join("gone.zip");
    session.checkpoint = Some(Box::new(stale));
    let mut operation =
        crate::controller::move_session::test_fixtures::source_recovery_operation(&session);
    operation.source_snapshot = Some(Box::new(mj_core::state::MoveSourceSnapshot {
        archive_path: archive.archive_path,
        sha256: archive.sha256,
        manifest: Some(verified.manifest),
        queued_prompts: vec![],
        mailbox: None,
        uncertain_steering: None,
    }));
    let mut controller = Controller {
        config: Config::default(),
        state: State {
            environment_owners: [(id.into(), id.into())].into(),
            sessions: [(id.into(), session)].into(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    crate::database::save_materialized_session(&mj_core::state::MaterializedSession::empty(id))
        .unwrap();
    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            id,
            controller.resume_session_with_origin(
                id,
                "missing-profile",
                "missing-target",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                None,
                Some(&mut operation),
                None,
                &SourceCheckout,
                || {},
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("missing-profile"),
        "snapshot branch should reach destination profile lookup: {error:#}"
    );
    operation.source_snapshot = None;
    operation.checkpoint = Some(legacy_checkpoint);
    let error = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(crate::controller::test_support::worker_test_scope_async(
            id,
            controller.resume_session_with_origin(
                id,
                "missing-profile",
                "missing-target",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                None,
                Some(&mut operation),
                None,
                &RefusingExecutor("legacy local archive"),
                || {},
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("missing-profile"),
        "legacy archive should not contact its source: {error:#}"
    );
}

#[cfg(unix)]
#[test]
fn removed_raw_host_previews_the_selected_mirror_without_a_source_probe() {
    use sha2::Digest;
    if !isolated_restore_source_test(
        "removed_raw_host_previews_the_selected_mirror_without_a_source_probe",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (checkout, _remote_parent, remote) = checkout_with_network_remote();
    let executor = FixtureRemoteExecutor {
        remote: remote.clone(),
    };
    crate::controller::test_support::test_git(checkout.path(), &["checkout", "-b", "captured"]);
    std::fs::write(
        checkout.path().join("nested/file.txt"),
        "committed change\n",
    )
    .unwrap();
    crate::controller::test_support::test_git(checkout.path(), &["add", "nested/file.txt"]);
    crate::controller::test_support::test_git(checkout.path(), &["commit", "-m", "captured"]);
    let expected =
        crate::controller::test_support::test_git(checkout.path(), &["rev-parse", "HEAD"]);
    std::fs::write(checkout.path().join("nested/file.txt"), "tracked edit\n").unwrap();
    let mut session = raw_session_on("lost-host", &checkout.path().to_string_lossy());
    session.state = SessionState::Error;
    session.published_mirror_at_ms = Some(1);
    session.machine_id = Some(mj_core::config::MachineId::new("lost-host").unwrap());
    session.target = Some(Box::new(TargetLocator::SshBare {
        host: "gone.example.test".into(),
        workspace: format!("/lost/{}", session.id).into(),
        worker_id: None,
    }));
    let mut bundle = local_bundle(checkout.path());
    bundle.primary_repo = "accepted".into();
    bundle.repositories[0].id = "accepted".into();
    bundle.repositories[0].destination = "destination".into();
    session.project = Some(Arc::new(
        crate::project_catalog::snapshot(&bundle, &executor, false).unwrap(),
    ));
    let snapshot = mj_checkpoint::snapshot::capture_live_workspace_snapshot(
        &SystemGit,
        checkout.path(),
        &checkout.path().join("snapshot.pack"),
        None,
        None,
    )
    .unwrap();
    let id = session.id.clone();
    let root = mj_core::config::DataLayout::current().session_mirror_build_dir(&id, "");
    let host = super::super::checkpoint::HOST_CHECKOUT_REPOSITORY;
    let mut files = crate::controller::test_support::mirror_git_parts(&id, &[host]);
    let file = files
        .iter_mut()
        .find(|file| file.path.ends_with("metadata.json"))
        .unwrap();
    let bytes = serde_json::to_vec(&snapshot.metadata).unwrap();
    std::fs::write(root.join(&file.storage), &bytes).unwrap();
    file.len = bytes.len() as u64;
    file.sha256 = Some(mj_core::hex::lower_hex(sha2::Sha256::digest(&bytes)));
    if let Some(pack) = snapshot.pack.as_ref() {
        let data = std::fs::read(pack).unwrap();
        std::fs::write(root.join("captured-pack"), &data).unwrap();
        files.push(mj_checkpoint::mirror::ManifestFile {
            path: format!("git/{host}/pack"),
            storage: "captured-pack".into(),
            sync_type: mj_core::relay::SyncType::WholeFile,
            inode: None,
            len: data.len() as u64,
            sha256: Some(mj_core::hex::lower_hex(sha2::Sha256::digest(&data))),
            chunk_hashes: vec![],
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        });
    }
    let manifest = mj_checkpoint::mirror::Manifest {
        files,
        repositories_covered: vec![host.into()],
        primary_repository: Some(host.into()),
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: mj_core::relay::GitCapture::Captured,
        git_ordinal: Some(0),
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    let mut config = resume_compatibility_config();
    config.bundles.insert(session.bundle_id.clone(), bundle);
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.clone(), id.clone())].into(),
            sessions: [(id.clone(), session)].into(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    let input =
        crate::controller::test_support::checkpoint_archive_input(&id, 0, Vec::new(), Vec::new());
    let projection = materialized_session_from_canonical(&id, &input.canonical_session).unwrap();
    crate::database::save_materialized_session(&projection).unwrap();
    crate::database::publish_generation(
        &id,
        1,
        0,
        "one",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    struct Probe(i32);
    impl CommandExecutor for Probe {
        fn execute(&self, _: &CommandSpec) -> Result<CommandOutput> {
            Ok(CommandOutput {
                status: self.0,
                stdout: vec![],
                stderr: vec![],
            })
        }
        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
    }
    let config_dir = tempfile::tempdir().unwrap();
    let config_path = config_dir.path().join("config.toml");
    std::fs::write(&config_path, "version = 1\n[machines.lost-host]\nkind = \"ssh\"\nhost = \"gone.example.test\"\n[targets.lost-host]\nkind = \"bare\"\nmachine = \"lost-host\"\n").unwrap();
    let host_config = Config::load_from(&config_path).unwrap();
    controller.config.machines = host_config.machines;
    controller.config.targets.extend(host_config.targets);
    for status in [0, 255] {
        let error = controller
            .preflight_resume_repository_sources_with_token(&id, "podman", None, &Probe(status))
            .unwrap_err();
        assert!(format!("{error:#}").contains("on an SSH host"), "{error:#}");
    }
    controller
        .config
        .targets
        .insert("lost-host".into(), TargetTemplate::LocalBare);
    let refusal = controller
        .preflight_resume_repository_sources_with_token(&id, "podman", None, &Probe(0))
        .unwrap_err();
    assert!(
        format!("{refusal:#}").contains("gone.example.test"),
        "{refusal:#}"
    );
    let source = controller.state.sessions[&id].clone();
    let refusal = controller
        .validate_move_destination_paths(&source, "podman", &Probe(0))
        .unwrap_err();
    assert!(
        format!("{refusal:#}").contains("gone.example.test"),
        "{refusal:#}"
    );
    controller.state.sessions.get_mut(&id).unwrap().state = SessionState::Stopped;
    let profile_dir = tempfile::tempdir().unwrap();
    controller.config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_dir.path()),
    );
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let refusal = runtime
        .block_on(crate::controller::test_support::worker_test_scope_async(
            &id,
            controller.resume_session_with_confirmed_loss(
                &id,
                "codex",
                "podman",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                None,
                None,
                &Probe(0),
                || {},
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{refusal:#}").contains("gone.example.test"),
        "{refusal:#}"
    );
    controller.state.sessions.get_mut(&id).unwrap().state = SessionState::Error;
    controller.config.machines.clear();
    controller.config.targets.remove("lost-host");
    std::fs::remove_dir_all(checkout.path()).unwrap();
    let result = controller
        .preflight_resume_repository_sources_with_token(&id, "podman", None, &executor)
        .unwrap();
    let ResumeRepositorySourcePreflight::ConvertingRawCheckout { preview, .. } = result else {
        panic!("missing conversion preview")
    };
    assert!(!preview.host_checkout_retained);
    let without_network = controller
        .preflight_resume_repository_sources_with_token(
            &id,
            "podman",
            Some("session-token"),
            &RefusingExecutor("unexpected network probe"),
        )
        .unwrap();
    let ResumeRepositorySourcePreflight::ConvertingRawCheckout {
        preview: offline_preview,
        ..
    } = without_network
    else {
        panic!("expected captured preview without network access")
    };
    assert_eq!(offline_preview.default_branch, "unknown");
    let selection = select_restore_source(
        &controller.state.sessions[&id],
        &controller.config,
        RestoreScope::FullRestore,
        None,
    )
    .unwrap();
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let prepared = runtime.block_on(crate::controller::test_support::worker_test_scope_async(
        &id,
        async {
            let owner = crate::worker_lifecycle::require(&id).unwrap();
            let (gate, _) = owner.admission().gate_and_session();
            let slot = gate.project_memory_sync_slot(&id);
            let guard = slot.checkpoint().await;
            controller
                .prepare_mirror_archive(
                    &controller.state.sessions[&id],
                    &selection,
                    true,
                    None,
                    &guard,
                )
                .unwrap()
        },
    ));
    let conversion = plan_raw_to_workspace_from_origin_delta(
        &controller.state.sessions[&id],
        &prepared.archive.manifest,
        &controller.config,
        &executor,
    )
    .unwrap();
    assert_eq!(conversion.repository_id, "accepted");
    let spec = super::super::network_git::bundle_from_manifest_for_session(
        &prepared.archive.manifest,
        Some(&controller.state.sessions[&id]),
        Some(&controller.config),
    )
    .unwrap();
    assert_eq!(spec.primary, "destination");
    let destination = tempfile::tempdir().unwrap();
    let target = destination.path().join("destination");
    let clone = Command::new("git")
        .arg("clone")
        .arg(&remote)
        .arg(&target)
        .output()
        .unwrap();
    assert!(
        clone.status.success(),
        "{}",
        String::from_utf8_lossy(&clone.stderr)
    );
    mj_checkpoint::checkpoint::restore_checkpoint(
        &mj_checkpoint::checkpoint::CheckpointRestoreSpec {
            archive_path: prepared.archive.path.clone(),
            workspace_root: destination.path().into(),
            report_root: None,
            relay_root: destination.path().join("relay"),
            harness_home: destination.path().join("home"),
            restore_repositories: true,
            restore_native: true,
            queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
            primary_repository_root: Some(target.clone()),
        },
        &SystemGit,
    )
    .unwrap();
    let actual = crate::controller::test_support::test_git(&target, &["rev-parse", "HEAD"]);
    assert_eq!(actual, expected);
    assert_eq!(
        std::fs::read_to_string(target.join("nested/file.txt")).unwrap(),
        "tracked edit\n"
    );
    // Suspend cleared the worker locator, but the reclaimed environment keeps
    // the attached checkout's host identity for normal Resume admission.
    let environment = crate::database::session_environment(&id).unwrap().unwrap();
    crate::database::begin_environment_retirement(&environment.id).unwrap();
    crate::database::finish_environment_retirement(&environment.id).unwrap();
    let mut stopped = controller.state.sessions[&id].clone();
    stopped.state = SessionState::Stopped;
    stopped.target = None;
    // Older session records may lack a machine ID even though the retained
    // environment has the original machine and SSH placement.
    stopped.machine_id = None;
    crate::database::save_session(&stopped).unwrap();
    controller.state.sessions.insert(id.clone(), stopped);
    let loss = match super::super::environment::classify_target_loss(&controller, &id, &executor)
        .unwrap()
    {
        super::super::environment::TargetLossClassification::Lost(loss) => *loss,
        other => panic!("expected confirmed loss, got {other:?}"),
    };
    let profile_dir = tempfile::tempdir().unwrap();
    controller.config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_dir.path()),
    );
    let accepted = std::sync::atomic::AtomicBool::new(false);
    struct StopAfterAdmission<'a> {
        accepted: &'a std::sync::atomic::AtomicBool,
        git: FixtureRemoteExecutor,
    }
    impl CommandExecutor for StopAfterAdmission<'_> {
        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if self.accepted.load(std::sync::atomic::Ordering::SeqCst) {
                anyhow::bail!("stop after resume admission")
            }
            self.git.execute(command)
        }
        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
    }
    let resume_executor = StopAfterAdmission {
        accepted: &accepted,
        git: FixtureRemoteExecutor {
            remote: remote.clone(),
        },
    };
    let result = runtime.block_on(crate::controller::test_support::worker_test_scope_async(
        &id,
        controller.resume_session_with_confirmed_loss(
            &id,
            "codex",
            "podman",
            SessionResumeOptions {
                additional_mounts: None,
                resource_allocation: None,
                discard_queue: false,
            },
            None,
            Some(loss),
            &resume_executor,
            || accepted.store(true, std::sync::atomic::Ordering::SeqCst),
        ),
    ));
    assert!(
        accepted.load(std::sync::atomic::Ordering::SeqCst),
        "Resume did not admit conversion: {:?}",
        result.err().map(|error| format!("{error:#}"))
    );
    assert_eq!(preview.fetch_url, FIXTURE_FETCH_URL);
    assert!(
        preview
            .capture_description
            .as_deref()
            .unwrap()
            .contains("untracked files")
    );
}

#[cfg(unix)]
#[test]
fn lost_raw_legacy_archive_restores_history_on_fresh_origin() {
    if !isolated_restore_source_test("lost_raw_legacy_archive_restores_history_on_fresh_origin") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (checkout, _remote_parent, remote) = checkout_with_network_remote();
    let executor = FixtureRemoteExecutor {
        remote: remote.clone(),
    };
    let origin_head =
        crate::controller::test_support::test_git(checkout.path(), &["rev-parse", "HEAD"]);
    std::fs::write(checkout.path().join("nested/file.txt"), "lost commit\n").unwrap();
    crate::controller::test_support::test_git(checkout.path(), &["add", "nested/file.txt"]);
    crate::controller::test_support::test_git(checkout.path(), &["commit", "-m", "lost"]);
    std::fs::write(checkout.path().join("nested/file.txt"), "lost edit\n").unwrap();
    let mut session = raw_session_on("lost-host", &checkout.path().to_string_lossy());
    session.state = SessionState::Error;
    session.machine_id = Some(mj_core::config::MachineId::new("lost-host").unwrap());
    session.target = Some(Box::new(TargetLocator::SshBare {
        host: "gone.example.test".into(),
        workspace: format!("/lost/{}", session.id).into(),
        worker_id: None,
    }));
    let mut bundle = local_bundle(checkout.path());
    bundle.primary_repo = "accepted".into();
    bundle.repositories[0].id = "accepted".into();
    bundle.repositories[0].destination = "destination".into();
    // This predates accepted project snapshots; its configured source path
    // disappears with the host before preflight.
    assert!(session.project.is_none());
    let snapshot = mj_checkpoint::archive::collect_git_metadata_snapshot(
        &SystemGit,
        checkout.path(),
        &mj_checkpoint::archive::GitCollectionSpec {
            id: super::super::checkpoint::HOST_CHECKOUT_REPOSITORY.into(),
            relative_destination: "source".into(),
            history: mj_checkpoint::archive::GitHistoryMode::NoBundle,
            origin_override: None,
        },
    )
    .unwrap();
    assert!(snapshot.metadata.review_refs_metadata_only);
    let temp = tempfile::tempdir().unwrap();
    let native_path = PathBuf::from("sessions/2026/08/09/rollout-native-session.jsonl");
    let input = crate::controller::test_support::checkpoint_archive_input(
        &session.id,
        0,
        vec![snapshot],
        vec![mj_checkpoint::archive::NativeArtifact {
            relative_path: native_path.clone(),
            data: b"history\n".to_vec().into(),
            mode: 0o600,
        }],
    );
    session.checkpoint = Some(Box::new(
        crate::controller::test_support::write_checkpoint_archive_input(
            temp.path(),
            &session.id,
            &input,
        ),
    ));
    let id = session.id.clone();
    let mut config = resume_compatibility_config();
    config.bundles.insert(session.bundle_id.clone(), bundle);
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.clone(), id.clone())].into(),
            sessions: [(id.clone(), session)].into(),
            ..State::default()
        },
    };
    crate::database::save_state(&controller.state).unwrap();
    std::fs::remove_dir_all(checkout.path()).unwrap();
    let result = controller
        .preflight_resume_repository_sources_with_token(&id, "podman", None, &executor)
        .unwrap();
    let ResumeRepositorySourcePreflight::ConvertingRawCheckout { preview, .. } = result else {
        panic!("missing history-only preview")
    };
    assert!(
        preview
            .capture_description
            .as_deref()
            .unwrap()
            .contains("local changes cannot be recovered")
    );
    let verified = verify_resume_checkpoint(
        &id,
        controller.state.sessions[&id].checkpoint.as_ref().unwrap(),
    )
    .unwrap();
    let conversion = plan_raw_to_workspace_from_origin_delta(
        &controller.state.sessions[&id],
        &verified.manifest,
        &controller.config,
        &executor,
    )
    .unwrap();
    let mut without_bundle = controller.config.clone();
    without_bundle.bundles.clear();
    let fallback = plan_raw_to_workspace_from_origin_delta(
        &controller.state.sessions[&id],
        &verified.manifest,
        &without_bundle,
        &executor,
    )
    .unwrap();
    assert_eq!(fallback.source.fetch_url, FIXTURE_FETCH_URL);
    let mut github_conversion = conversion.clone();
    github_conversion.source.fetch_url = "https://github.com/archived/project.git".into();
    github_conversion.project.bundle.repositories[0].github = Some("other/project".into());
    github_conversion.project.bundle.repositories[0].local = None;
    let credential_state =
        raw_recovery_credential_state(&controller.state.sessions[&id], &github_conversion).unwrap();
    let credential_project = credential_state.sessions[&id].project.as_ref().unwrap();
    let repositories = crate::github_app::github_repositories(
        &credential_project.bundle,
        Some(&credential_project.network_sources),
        &RefusingExecutor("unexpected source probe"),
    )
    .unwrap();
    assert_eq!(repositories, [("archived".into(), "project".into())]);
    let mut converted = controller.state.sessions[&id].clone();
    super::super::worktree::apply_raw_to_workspace(&mut converted, &conversion).unwrap();
    assert!(converted.project_directory.is_none());
    let workspace = temp.path().join("workspace");
    std::fs::create_dir(&workspace).unwrap();
    let target = workspace.join("destination");
    let clone = Command::new("git")
        .arg("clone")
        .arg(&remote)
        .arg(&target)
        .output()
        .unwrap();
    assert!(
        clone.status.success(),
        "{}",
        String::from_utf8_lossy(&clone.stderr)
    );
    let home = temp.path().join("home");
    mj_checkpoint::checkpoint::restore_checkpoint(
        &mj_checkpoint::checkpoint::CheckpointRestoreSpec {
            archive_path: verified.archive_path,
            workspace_root: workspace,
            report_root: None,
            relay_root: temp.path().join("relay"),
            harness_home: home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
            primary_repository_root: Some(target.clone()),
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(
        crate::controller::test_support::test_git(&target, &["rev-parse", "HEAD"]),
        origin_head
    );
    assert_eq!(
        std::fs::read_to_string(target.join("nested/file.txt")).unwrap(),
        "base\n"
    );
    assert_eq!(std::fs::read(home.join(native_path)).unwrap(), b"history\n");
    let loss = match super::super::environment::classify_target_loss(&controller, &id, &executor)
        .unwrap()
    {
        super::super::environment::TargetLossClassification::Lost(loss) => *loss,
        other => panic!("expected confirmed loss, got {other:?}"),
    };
    let profile_dir = tempfile::tempdir().unwrap();
    controller.config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(mj_core::config::HarnessKind::Codex, profile_dir.path()),
    );
    let accepted = std::sync::atomic::AtomicBool::new(false);
    struct StopAfterAdmission<'a> {
        accepted: &'a std::sync::atomic::AtomicBool,
        git: FixtureRemoteExecutor,
    }
    impl CommandExecutor for StopAfterAdmission<'_> {
        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if self.accepted.load(std::sync::atomic::Ordering::SeqCst) {
                anyhow::bail!("stop after resume admission")
            }
            self.git.execute(command)
        }
        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
    }
    let resume_executor = StopAfterAdmission {
        accepted: &accepted,
        git: FixtureRemoteExecutor {
            remote: remote.clone(),
        },
    };
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let result = runtime.block_on(crate::controller::test_support::worker_test_scope_async(
        &id,
        controller.resume_session_with_confirmed_loss(
            &id,
            "codex",
            "podman",
            SessionResumeOptions {
                additional_mounts: None,
                resource_allocation: None,
                discard_queue: false,
            },
            None,
            Some(loss),
            &resume_executor,
            || accepted.store(true, std::sync::atomic::Ordering::SeqCst),
        ),
    ));
    assert!(
        accepted.load(std::sync::atomic::Ordering::SeqCst),
        "history-only Resume did not admit conversion: {:?}",
        result.err().map(|error| format!("{error:#}"))
    );
}

#[test]
fn failed_resume_matching_frontier_fences_delayed_pages() {
    const CHILD: &str = "MJ_TEST_FAILED_RESUME_MATCHING_FENCE";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "failed_resume_matching_frontier_fences_delayed_pages",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let (session, _) = missing_native_history_session(directory.path(), session_id);
    crate::database::save_session(&session).unwrap();
    let mut canonical = Arc::unwrap_or_clone(claude_prior_snapshot());
    canonical.queued_prompts = vec![mj_core::archive::CanonicalQueuedPrompt {
        command_id: "held".into(),
        kind: Default::default(),
        content: vec![serde_json::json!({"type":"text","text":"held"})],
        queued_at_ms: 1,
    }];
    let projection = materialized_session_from_canonical(session_id, &canonical).unwrap();
    for discard in [false, true] {
        crate::database::save_materialized_session(&projection).unwrap();
        if discard {
            crate::database::replace_materialized_queued_prompts(session_id, &[]).unwrap();
        }
        let generation = crate::database::read_projection_generation(session_id).unwrap();
        restore_projection_after_failed_resume(session_id, &canonical, discard);
        assert_eq!(
            crate::database::read_projection_generation(session_id).unwrap(),
            generation + 1
        );
        let before = crate::database::load_materialized_session(session_id)
            .unwrap()
            .unwrap();
        assert_eq!(before.queued_prompts, projection.queued_prompts);
        let ordinal = canonical.event_frontier + 1;
        let digest = canonical.event_frontier_digest.clone();
        let error = crate::database::apply_projection_page(session_id, generation, move |page| {
            page.apply(
                ordinal,
                &digest,
                &"f".repeat(64),
                &mj_core::storage::MaterializedSessionMutation::default(),
            )
        })
        .unwrap_err();
        assert!(error.is::<crate::database::ProjectionSupersededError>());
        assert_eq!(
            crate::database::load_materialized_session(session_id)
                .unwrap()
                .unwrap(),
            before
        );
    }
}
