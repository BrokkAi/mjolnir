use mj_core::targets::SshTrafficClass;
use std::cell::RefCell;
use std::path::{Path, PathBuf};
use std::process::Command;

use anyhow::Result;

use crate::controller::Controller;
use crate::controller::resume::apply_failed_resume_rollback;
use crate::controller::test_support::{
    FIXTURE_FETCH_URL, FixtureRemoteExecutor, Git231Executor, IsolatedTest,
    checkout_with_network_remote, checkpoint_test_session, committed_repository, local_bundle,
    managed_raw_session, managed_worktree_session, raw_session_on, resume_compatibility_config,
    ssh_worktree_target, test_git, test_name,
};
use mj_checkpoint::archive::RepositoryMetadata;
use mj_core::config::{Config, ProjectBundle, ProjectRepository, TargetTemplate};
use mj_core::repository::{ProjectBundleSnapshot, RepositoryIdentity};
use mj_core::state::{ManagedWorktree, ManagedWorktreeTarget, SessionState, State};

use crate::targets::unwrapped_remote_line;
use crate::targets::{
    CancellableProcessExecutor, CommandExecutor, CommandOutput, CommandSpec, ProcessExecutor,
};

use super::*;

#[test]
fn copy_source_origin_refs_preserves_only_valid_origin_head() {
    let source = committed_repository();
    let base = test_git(source.path(), &["rev-parse", "HEAD"]);
    test_git(
        source.path(),
        &["update-ref", "refs/remotes/origin/trunk", &base],
    );
    for target in [
        Some("refs/remotes/origin/trunk"),
        None,
        Some("refs/remotes/origin/missing"),
        Some("refs/heads/main"),
    ] {
        let staging = tempfile::tempdir().unwrap();
        test_git(staging.path(), &["init", "-q"]);
        if let Some(target) = target {
            test_git(
                source.path(),
                &["symbolic-ref", "refs/remotes/origin/HEAD", target],
            );
        } else {
            test_git(
                source.path(),
                &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
            );
        }
        let checkout = ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: source.path().to_path_buf(),
            source_repository: source.path().to_path_buf(),
            worktree_root: staging.path().to_path_buf(),
            branch: "main".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(base.clone()),
        };
        copy_source_origin_refs(&ProcessExecutor, &checkout, staging.path()).unwrap();
        let output = ProcessExecutor
            .execute(&CommandSpec::new(
                "git",
                [
                    "-C",
                    staging.path().to_str().unwrap(),
                    "symbolic-ref",
                    "--quiet",
                    "refs/remotes/origin/HEAD",
                ],
            ))
            .unwrap();
        if target == Some("refs/remotes/origin/trunk") {
            assert_eq!(output.status, 0);
            assert_eq!(
                String::from_utf8(output.stdout).unwrap().trim(),
                "refs/remotes/origin/trunk"
            );
        } else {
            assert_eq!(output.status, 1, "target={target:?}");
        }
    }
    // APFS rejects non-UTF-8 file names with EILSEQ, so this fixture can only
    // be laid down on Unix filesystems that store names as bytes. Linux
    // covers the byte-preserving ref copy this exercises.
    #[cfg(all(unix, not(target_os = "macos")))]
    {
        use std::os::unix::ffi::OsStringExt;
        let refs_dir = source.path().join(".git/refs/remotes/origin");
        let invalid_name = std::ffi::OsString::from_vec(b"invalid-\xff".to_vec());
        std::fs::write(refs_dir.join(invalid_name), format!("{base}\n")).unwrap();
        std::fs::write(
            refs_dir.join("HEAD"),
            b"ref: refs/remotes/origin/invalid-\xff\n",
        )
        .unwrap();
        let staging = tempfile::tempdir().unwrap();
        test_git(staging.path(), &["init", "-q"]);
        let checkout = ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: source.path().to_path_buf(),
            source_repository: source.path().to_path_buf(),
            worktree_root: staging.path().to_path_buf(),
            branch: "main".into(),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(base),
        };
        copy_source_origin_refs(&ProcessExecutor, &checkout, staging.path()).unwrap();
        let output = ProcessExecutor
            .execute(&CommandSpec::new(
                "git",
                [
                    "-C",
                    staging.path().to_str().unwrap(),
                    "symbolic-ref",
                    "--quiet",
                    "refs/remotes/origin/HEAD",
                ],
            ))
            .unwrap();
        assert_eq!(output.status, 1);
    }
}

// Hard-won: 68ea3d747: cached refs must keep alternate-only objects and copy in one batch.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn managed_clone_copies_large_origin_ref_sets_in_one_command() {
    struct RecordingExecutor(RefCell<Vec<String>>);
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
            self.0.borrow_mut().push(command.purpose.clone());
            Git231Executor.execute(command)
        }

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.0.borrow_mut().push(command.purpose.clone());
            Git231Executor.execute_with_stdin(command, input)
        }
    }

    let object_source = committed_repository();
    let base = test_git(object_source.path(), &["rev-parse", "HEAD"]);
    let tree = test_git(object_source.path(), &["rev-parse", "HEAD^{tree}"]);
    let cached_only = test_git(
        object_source.path(),
        &[
            "commit-tree",
            &tree,
            "-p",
            &base,
            "-m",
            "cached branch only",
        ],
    );
    let source = tempfile::tempdir().unwrap();
    test_git(
        object_source.path(),
        &[
            "clone",
            "--shared",
            "--no-checkout",
            object_source.path().to_str().unwrap(),
            source.path().to_str().unwrap(),
        ],
    );
    assert!(source.path().join(".git/objects/info/alternates").exists());
    test_git(source.path(), &["remote", "remove", "origin"]);
    let refs: String = (0..1500)
        .map(|i| {
            let oid = if i == 0 { &cached_only } else { &base };
            format!("update refs/remotes/origin/branch-{i:04} {oid}\n")
        })
        .collect();
    assert!(refs.len() > 64 * 1024);
    let command = CommandSpec::new(
        "git",
        [
            "-C",
            source.path().to_str().unwrap(),
            "update-ref",
            "--stdin",
        ],
    );
    let output = ProcessExecutor
        .execute_with_stdin(&command, &mut refs.as_bytes())
        .unwrap();
    assert_eq!(output.status, 0);
    test_git(
        source.path(),
        &["remote", "add", "origin", FIXTURE_FETCH_URL],
    );
    test_git(
        source.path(),
        &[
            "symbolic-ref",
            "refs/remotes/origin/HEAD",
            "refs/remotes/origin/branch-0000",
        ],
    );
    let checkout = ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: source.path().to_path_buf(),
        source_repository: source.path().to_path_buf(),
        worktree_root: source.path().join(".mj/clones/batched-refs"),
        branch: "master".into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some(base),
    };
    let executor = RecordingExecutor(RefCell::new(Vec::new()));
    create_managed_clone(&executor, &checkout).unwrap();
    drop(object_source);
    assert!(
        !checkout
            .worktree_root
            .join(".git/objects/info/alternates")
            .exists()
    );
    test_git(
        &checkout.worktree_root,
        &["cat-file", "-e", &format!("{cached_only}^{{commit}}")],
    );
    let copied = test_git(
        &checkout.worktree_root,
        &[
            "for-each-ref",
            "--format=update %(refname) %(objectname)",
            "refs/remotes/origin",
        ],
    );
    assert_eq!(
        copied
            .lines()
            .filter(|line| !line.starts_with("update refs/remotes/origin/HEAD "))
            .collect::<Vec<_>>()
            .join("\n"),
        refs.trim_end()
    );
    assert_eq!(
        test_git(
            &checkout.worktree_root,
            &["symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"]
        ),
        "refs/remotes/origin/branch-0000"
    );
    assert!(!checkout.worktree_root.join(".git/FETCH_HEAD").exists());
    let commands = executor.0.borrow();
    let copies: Vec<_> = commands
        .iter()
        .filter(|purpose| purpose.starts_with("preserve cached origin branch"))
        .collect();
    assert_eq!(copies.len(), 1);
}

/// Two writable directories on different filesystems, or `None` on a host that
/// has only one. Each probe is a real `tempdir_in` so a read-only candidate
/// such as a read-only `$TMPDIR` is skipped rather than failing the test.
#[cfg(unix)]
fn cross_device_tempdirs() -> Option<(tempfile::TempDir, tempfile::TempDir)> {
    use std::os::unix::fs::MetadataExt;

    let mut candidates = vec![std::env::temp_dir()];
    candidates.extend(["/dev/shm", "/tmp", "/var/tmp"].map(PathBuf::from));
    if let Some(target) = std::env::var_os("CARGO_TARGET_DIR") {
        candidates.push(PathBuf::from(target));
    }
    if let Ok(executable) = std::env::current_exe() {
        candidates.extend(
            executable
                .ancestors()
                .skip(1)
                .take(3)
                .filter(|directory| directory.is_dir())
                .map(Path::to_path_buf),
        );
    }
    let mut found: Vec<(u64, tempfile::TempDir)> = Vec::new();
    for candidate in candidates {
        let Ok(directory) = tempfile::tempdir_in(&candidate) else {
            continue;
        };
        let Ok(metadata) = std::fs::metadata(directory.path()) else {
            continue;
        };
        let device = metadata.dev();
        if found.iter().any(|(existing, _)| *existing == device) {
            continue;
        }
        found.push((device, directory));
        if found.len() == 2 {
            let second = found.pop().expect("two filesystems were found").1;
            let first = found.pop().expect("two filesystems were found").1;
            return Some((first, second));
        }
    }
    None
}

/// A main repository on one filesystem with a linked worktree on another. The
/// worktree's `.git` is a file naming the main repository's common object
/// store, so cloning from the worktree reaches objects on the other device.
#[cfg(unix)]
struct CrossDeviceLinkedWorktree {
    main_root: tempfile::TempDir,
    _linked_root: tempfile::TempDir,
    linked: PathBuf,
    base: String,
    session_head: String,
    branch: String,
}

#[cfg(unix)]
fn cross_device_linked_worktree() -> Option<CrossDeviceLinkedWorktree> {
    use std::os::unix::fs::MetadataExt;

    let (main_root, linked_root) = cross_device_tempdirs()?;
    let main = main_root.path().join("main");
    let linked = linked_root.path().join("linked");
    std::fs::create_dir_all(&main).unwrap();
    test_git(&main, &["init", "--initial-branch=main"]);
    test_git(&main, &["config", "user.name", "Hel Tests"]);
    test_git(&main, &["config", "user.email", "hel@example.invalid"]);
    std::fs::write(main.join("base.txt"), "base\n").unwrap();
    test_git(&main, &["add", "base.txt"]);
    test_git(&main, &["commit", "-m", "base"]);
    let base = test_git(&main, &["rev-parse", "HEAD"]);

    let branch = "mj/cross-device";
    std::fs::create_dir_all(linked.parent().unwrap()).unwrap();
    test_git(
        &main,
        &[
            "worktree",
            "add",
            "-q",
            "-b",
            branch,
            &linked.to_string_lossy(),
            &base,
        ],
    );
    let main = std::fs::canonicalize(&main).unwrap();
    let linked = std::fs::canonicalize(&linked).unwrap();
    assert_ne!(
        std::fs::metadata(&main).unwrap().dev(),
        std::fs::metadata(&linked).unwrap().dev(),
        "fixture did not create a cross-device linked worktree"
    );
    assert!(
        linked.join(".git").is_file(),
        "fixture source must be a linked worktree, not a clone"
    );
    assert!(
        std::fs::canonicalize(test_git(
            &linked,
            &["rev-parse", "--path-format=absolute", "--git-common-dir"]
        ))
        .unwrap()
        .starts_with(&main),
        "fixture worktree's object store must live in the main repository"
    );

    std::fs::write(linked.join("session.txt"), "session\n").unwrap();
    test_git(&linked, &["add", "session.txt"]);
    test_git(&linked, &["commit", "-m", "session"]);
    let session_head = test_git(&linked, &["rev-parse", "HEAD"]);
    std::fs::write(linked.join("untracked.txt"), "untracked\n").unwrap();
    Some(CrossDeviceLinkedWorktree {
        main_root,
        _linked_root: linked_root,
        linked,
        base,
        session_head,
        branch: branch.into(),
    })
}

// Hard-won: 90fc17a2b: managed clone seed failed with EXDEV on cross-device linked worktrees
#[test]
#[cfg(unix)]
fn cross_device_linked_worktree_seeds_a_managed_clone() {
    let Some(fixture) = cross_device_linked_worktree() else {
        return;
    };
    let checkout = ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: fixture.linked.clone(),
        source_repository: fixture.linked.clone(),
        worktree_root: fixture.linked.join(".mj/clones/cross-device"),
        branch: fixture.branch.clone(),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some(fixture.session_head.clone()),
    };
    create_managed_clone(&ProcessExecutor, &checkout).unwrap();

    assert!(checkout.worktree_root.join(".git").is_dir());
    assert_eq!(
        std::fs::canonicalize(test_git(
            &checkout.worktree_root,
            &["rev-parse", "--show-toplevel"]
        ))
        .unwrap(),
        std::fs::canonicalize(&checkout.worktree_root).unwrap()
    );
    assert_eq!(
        test_git(&checkout.worktree_root, &["rev-parse", "HEAD"]),
        fixture.session_head
    );
    assert_eq!(
        test_git(&checkout.worktree_root, &["branch", "--show-current"]),
        fixture.branch
    );
}

// Hard-won: 90fc17a2b: managed clone seed failed with EXDEV on cross-device linked worktrees
#[test]
#[cfg(unix)]
fn cross_device_linked_worktree_restores_an_originless_legacy_clone() {
    let Some(fixture) = cross_device_linked_worktree() else {
        return;
    };
    let mut snapshot = mj_checkpoint::archive::collect_git_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &fixture.linked,
        &mj_checkpoint::archive::GitCollectionSpec {
            id: "repo".into(),
            relative_destination: "repo".into(),
            history: mj_checkpoint::archive::GitHistoryMode::DeltaFrom(fixture.base.clone()),
            origin_override: None,
        },
    )
    .unwrap();
    assert!(
        snapshot.metadata.origin.is_empty(),
        "fixture archive must exercise the originless clone branch"
    );
    snapshot.metadata.base_commit = fixture.base.clone();

    let archive_path = fixture.main_root.path().join("cross-device.hel.zip");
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
    mj_checkpoint::archive::write_archive_atomic(
        &archive_path,
        &mj_checkpoint::archive::ArchiveInput {
            session: mj_core::archive::SessionManifest {
                id: "cross-device-legacy".into(),
                title: "Cross-device legacy".into(),
                harness_kind: mj_core::config::HarnessKind::Claude,
                profile_id: "default".into(),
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
    let verified = mj_checkpoint::archive::read_archive_verified(&archive_path).unwrap();

    let legacy = ManagedWorktree {
        kind: ManagedCheckoutKind::Worktree,
        source_project_directory: fixture.linked.clone(),
        source_repository: fixture.linked.clone(),
        worktree_root: fixture.linked.clone(),
        branch: fixture.branch.clone(),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some(fixture.base.clone()),
    };
    let upgraded = upgrade_legacy_worktree_to_clone(&legacy, "cross-device-legacy");
    assert_eq!(
        upgraded.worktree_root,
        fixture.linked.join(".mj/clones/cross-device-legacy")
    );
    let notices = restore_legacy_worktree_as_managed_clone(
        &ProcessExecutor,
        &upgraded,
        &archive_path,
        &verified.manifest,
        None,
    )
    .unwrap();

    assert!(notices.is_empty(), "unexpected notices: {notices:?}");
    assert!(upgraded.worktree_root.join(".git").is_dir());
    assert_eq!(
        test_git(&upgraded.worktree_root, &["rev-parse", "HEAD"]),
        fixture.session_head
    );
    assert_eq!(
        test_git(&upgraded.worktree_root, &["branch", "--show-current"]),
        fixture.branch
    );
    assert_eq!(
        std::fs::read_to_string(upgraded.worktree_root.join("untracked.txt")).unwrap(),
        "untracked\n"
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn independent_clones_share_a_starting_branch_and_push_normally() {
    let source = committed_repository();
    let remote = tempfile::tempdir().unwrap();
    test_git(
        remote.path(),
        &["init", "--bare", "--initial-branch=master"],
    );
    test_git(
        source.path(),
        &["remote", "add", "origin", remote.path().to_str().unwrap()],
    );
    test_git(source.path(), &["push", "-u", "origin", "master"]);
    let base = test_git(source.path(), &["rev-parse", "HEAD"]);
    let clone = |id: &str| ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: source.path().to_path_buf(),
        source_repository: source.path().to_path_buf(),
        worktree_root: source.path().join(".mj/clones").join(id),
        branch: "master".into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some(base.clone()),
    };
    let first = clone("first");
    let second = clone("second");
    for owned in [&first, &second] {
        create_managed_worktree(
            &ProcessExecutor,
            owned,
            None,
            PrimaryCheckoutRequirement::Any,
        )
        .unwrap();
        assert_eq!(
            test_git(&owned.worktree_root, &["branch", "--show-current"]),
            "master"
        );
        assert_eq!(
            test_git(&owned.worktree_root, &["config", "user.email"]),
            "hel@example.invalid"
        );
    }
    for (owned, content) in [(&first, "first"), (&second, "second")] {
        std::fs::write(owned.worktree_root.join("nested/file.txt"), content).unwrap();
        test_git(&owned.worktree_root, &["commit", "-am", content]);
    }
    test_git(&first.worktree_root, &["push"]);
    let rejected = Command::new("git")
        .arg("-C")
        .arg(&second.worktree_root)
        .arg("push")
        .output()
        .unwrap();
    assert!(
        !rejected.status.success(),
        "a divergent second clone must see a push conflict"
    );
    assert_eq!(test_git(source.path(), &["rev-parse", "master"]), base);
    assert_ne!(
        test_git(&second.worktree_root, &["rev-parse", "HEAD"]),
        base
    );
    assert_eq!(
        test_git(remote.path(), &["rev-parse", "master"]),
        test_git(&first.worktree_root, &["rev-parse", "HEAD"])
    );
    for owned in [&first, &second] {
        super::super::environment::cleanup_unstarted_checkout(
            &ProcessExecutor,
            owned,
            BranchDisposition::Keep,
        )
        .unwrap();
    }
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn worktree_choice_survives_reload_and_controls_creation() {
    const CHILD: &str = "MJ_TEST_WORKTREE_CHOICE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "worktree_choice_survives_reload_and_controls_creation",
        ))
        .env(CHILD, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let repository = committed_repository();
    let root = repository.path().canonicalize().unwrap();
    let linked_parent = tempfile::tempdir().unwrap();
    let linked = linked_parent.path().join("linked");
    test_git(
        &root,
        &["worktree", "add", "-b", "side", linked.to_str().unwrap()],
    );
    test_git(&linked, &["branch", "--set-upstream-to=master"]);
    std::fs::write(linked.join("nested/file.txt"), "linked commit\n").unwrap();
    test_git(&linked, &["commit", "-am", "side commit"]);
    let linked = linked.canonicalize().unwrap();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    assert_eq!(
        controller
            .managed_worktree_options("localhost", &root, &ProcessExecutor)
            .unwrap(),
        ManagedWorktreeOptions {
            available: true,
            default_create: true
        }
    );
    assert_eq!(
        controller
            .managed_worktree_options("localhost", &linked, &ProcessExecutor)
            .unwrap(),
        ManagedWorktreeOptions {
            available: true,
            default_create: false
        }
    );

    // Both creation and first resume of an imported session enter this preparation.
    // A dirty source is usable directly, and cleanup must leave its files and branch alone.
    std::fs::write(root.join("dirty.txt"), "keep me\n").unwrap();
    let selected = root.join("nested");
    let mut record = raw_session_on("localhost", selected.to_str().unwrap());
    record.create_managed_worktree = Some(false);
    crate::database::save_session(&record).unwrap();
    for _ in 0..2 {
        controller.reload().unwrap();
        assert!(
            !controller
                .prepare_managed_raw_worktree(&record.id, &ProcessExecutor)
                .unwrap()
        );
        assert_eq!(
            controller.state.sessions[&record.id]
                .project_directory
                .as_ref(),
            Some(&selected)
        );
        assert!(
            controller.state.sessions[&record.id]
                .managed_worktree
                .is_none()
        );
        crate::controller::test_support::worker_test_scope(&record.id, || {
            controller.cleanup_new_session_worktree_after_failure(&record.id, &ProcessExecutor)
        })
        .unwrap();
    }
    assert!(root.join("dirty.txt").exists());
    assert!(!root.join(".mj/worktrees").exists());
    assert_eq!(test_git(&root, &["branch", "--show-current"]), "master");
    std::fs::remove_file(root.join("dirty.txt")).unwrap();

    // Explicit creation also works from a linked checkout and preserves its HEAD,
    // selected subdirectory rather than using the main checkout's HEAD.
    record.project_directory = Some(linked.join("nested"));
    record.create_managed_worktree = None;
    crate::database::save_session(&record).unwrap();
    controller.reload().unwrap();
    assert!(
        !controller
            .prepare_managed_raw_worktree(&record.id, &ProcessExecutor)
            .unwrap()
    );
    record.create_managed_worktree = Some(true);
    crate::database::save_session(&record).unwrap();
    controller.reload().unwrap();
    assert!(
        controller
            .prepare_managed_raw_worktree(&record.id, &ProcessExecutor)
            .unwrap()
    );
    controller.reload().unwrap();
    let managed = controller.state.sessions[&record.id]
        .managed_worktree
        .clone()
        .unwrap();
    assert_eq!(
        test_git(&managed.worktree_root, &["rev-parse", "HEAD"]),
        test_git(&linked, &["rev-parse", "HEAD"])
    );
    assert_ne!(
        test_git(&managed.worktree_root, &["rev-parse", "HEAD"]),
        test_git(&root, &["rev-parse", "HEAD"])
    );
    assert_eq!(
        test_git(&managed.worktree_root, &["branch", "--show-current"]),
        "side"
    );
    assert_eq!(managed.kind, ManagedCheckoutKind::Clone);
    // The record stores no path for a managed checkout; it derives from the
    // descriptor.
    assert_eq!(
        controller.state.sessions[&record.id].project_directory,
        None
    );
    assert_eq!(
        controller
            .state
            .checkout(&record.id)
            .unwrap()
            .project_directory()
            .as_deref(),
        Some(managed.worktree_root.join("nested").as_path())
    );
    crate::controller::test_support::worker_test_scope(&record.id, || {
        controller.cleanup_new_session_worktree_after_failure(&record.id, &ProcessExecutor)
    })
    .unwrap();
    assert!(linked.join("nested/file.txt").exists());
    assert!(!managed.worktree_root.exists());

    record.project_directory = Some(root.clone());
    record.create_managed_worktree = None;
    crate::database::save_session(&record).unwrap();
    controller.reload().unwrap();
    assert!(
        controller
            .prepare_managed_raw_worktree(&record.id, &ProcessExecutor)
            .unwrap()
    );
    crate::controller::test_support::worker_test_scope(&record.id, || {
        controller.cleanup_new_session_worktree_after_failure(&record.id, &ProcessExecutor)
    })
    .unwrap();
}

#[test]
fn explicit_worktree_creation_rejects_plain_directories() {
    let directory = tempfile::tempdir().unwrap();
    let mut record = raw_session_on("localhost", directory.path().to_str().unwrap());
    record.create_managed_worktree = Some(true);
    let id = record.id.clone();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.clone(), id.clone())].into(),
            sessions: [(id.clone(), record)].into_iter().collect(),
            ..State::default()
        },
    };
    assert_eq!(
        controller
            .managed_worktree_options("localhost", directory.path(), &ProcessExecutor)
            .unwrap(),
        ManagedWorktreeOptions::default()
    );
    let error = controller
        .prepare_managed_raw_worktree(&id, &ProcessExecutor)
        .unwrap_err();
    assert!(error.to_string().contains("requires a Git project"));
    assert!(!directory.path().join(".git").exists());
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_launch_base_starts_the_worktree_at_that_commit() {
    const CHILD: &str = "MJ_TEST_WORKTREE_LAUNCH_BASE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_launch_base_starts_the_worktree_at_that_commit",
        ))
        .env(CHILD, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let repository = committed_repository();
    let root = repository.path().canonicalize().unwrap();
    let first = test_git(&root, &["rev-parse", "HEAD"]);
    std::fs::write(root.join("nested/file.txt"), "second\n").unwrap();
    test_git(&root, &["commit", "-am", "second"]);

    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };

    let mut record = raw_session_on("localhost", root.join("nested").to_str().unwrap());
    record.launch_base = Some("HEAD~1".into());
    crate::database::save_session(&record).unwrap();
    controller.reload().unwrap();
    assert!(
        controller
            .prepare_managed_raw_worktree(&record.id, &ProcessExecutor)
            .unwrap()
    );
    controller.reload().unwrap();
    let managed = controller.state.sessions[&record.id]
        .managed_worktree
        .clone()
        .unwrap();
    // The revision is resolved once, at creation, and the checkout starts there.
    assert_eq!(managed.base_commit.as_deref(), Some(first.as_str()));
    assert_eq!(
        test_git(&managed.worktree_root, &["rev-parse", "HEAD"]),
        first
    );
    crate::controller::test_support::worker_test_scope(&record.id, || {
        controller.cleanup_new_session_worktree_after_failure(&record.id, &ProcessExecutor)
    })
    .unwrap();

    // A revision the repository does not hold fails provisioning rather than
    // launching at HEAD and ignoring what the caller asked for.
    let mut record = raw_session_on("localhost", root.join("nested").to_str().unwrap());
    record.managed_worktree = None;
    record.launch_base = Some("no-such-revision".into());
    crate::database::save_session(&record).unwrap();
    controller.reload().unwrap();
    let error = controller
        .prepare_managed_raw_worktree(&record.id, &ProcessExecutor)
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("resolve the launch base"),
        "unexpected error: {error:#}"
    );
}

// Hard-won: 90fc17a2b: a new clone started from the host's stale cached origin ref.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_new_clone_starts_at_the_remote_tip_the_host_had_not_fetched() {
    const CHILD: &str = "MJ_TEST_WORKTREE_FETCHES_ORIGIN_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_new_clone_starts_at_the_remote_tip_the_host_had_not_fetched",
        ))
        .env(CHILD, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let repository = committed_repository();
    let root = repository.path().canonicalize().unwrap();
    let remote = tempfile::tempdir().unwrap();
    test_git(
        remote.path(),
        &["init", "--bare", "--initial-branch=master"],
    );
    let remote_url = remote.path().to_str().unwrap();
    test_git(&root, &["remote", "add", "origin", remote_url]);
    test_git(&root, &["push", "--set-upstream", "origin", "master"]);
    test_git(&root, &["remote", "set-head", "origin", "master"]);
    test_git(&root, &["fetch", "origin"]);
    let fetch_head = std::fs::read(root.join(".git/FETCH_HEAD")).unwrap();
    let host_head = test_git(&root, &["rev-parse", "HEAD"]);
    // A teammate pushes after the host's last fetch.
    let teammate = tempfile::tempdir().unwrap();
    test_git(teammate.path(), &["clone", remote_url, "."]);
    test_git(teammate.path(), &["config", "user.name", "Teammate"]);
    test_git(
        teammate.path(),
        &["config", "user.email", "teammate@example.invalid"],
    );
    std::fs::write(teammate.path().join("nested/file.txt"), "pushed\n").unwrap();
    test_git(teammate.path(), &["commit", "-am", "pushed"]);
    test_git(teammate.path(), &["push"]);
    let pushed = test_git(teammate.path(), &["rev-parse", "HEAD"]);

    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let record = raw_session_on("localhost", root.join("nested").to_str().unwrap());
    crate::database::save_session(&record).unwrap();
    controller.reload().unwrap();
    assert!(
        controller
            .prepare_managed_raw_worktree(&record.id, &Git231Executor)
            .unwrap()
    );
    let managed = controller.state.sessions[&record.id]
        .managed_worktree
        .clone()
        .unwrap();
    assert_eq!(managed.base_commit.as_deref(), Some(pushed.as_str()));
    assert_eq!(
        std::fs::read(root.join(".git/FETCH_HEAD")).unwrap(),
        fetch_head
    );
    assert_eq!(
        test_git(&managed.worktree_root, &["rev-parse", "HEAD"]),
        pushed
    );
    // The base reached the source repository, where clone recovery looks for
    // it, and the host's own branch and files did not move.
    assert_eq!(
        test_git(&root, &["rev-parse", "refs/remotes/origin/master"]),
        pushed
    );
    assert_eq!(test_git(&root, &["rev-parse", "master"]), host_head);
    assert_eq!(test_git(&root, &["status", "--porcelain"]), "");
    crate::controller::test_support::worker_test_scope(&record.id, || {
        controller.cleanup_new_session_worktree_after_failure(&record.id, &ProcessExecutor)
    })
    .unwrap();

    // A workspace session moving into a checkout gets its clone the same way.
    std::fs::write(teammate.path().join("nested/file.txt"), "pushed again\n").unwrap();
    test_git(teammate.path(), &["commit", "-am", "pushed again"]);
    test_git(teammate.path(), &["push"]);
    let pushed_again = test_git(teammate.path(), &["rev-parse", "HEAD"]);
    controller
        .config
        .bundles
        .insert("project".into(), local_bundle(&root));
    let mut workspace = checkpoint_test_session("fedcba9876543210fedcba9876543210");
    workspace.state = SessionState::Stopped;
    workspace.bundle_id = "project".into();
    let conversion = controller
        .plan_workspace_to_raw(&workspace, "localhost", false, &Git231Executor)
        .unwrap();
    assert_eq!(
        conversion.worktree.base_commit.as_deref(),
        Some(pushed_again.as_str())
    );
}

#[test]
fn concurrent_session_starts_fetch_one_repository_one_at_a_time() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    #[derive(Default)]
    struct OverlapRecorder {
        fetching: AtomicUsize,
        most: AtomicUsize,
        fetches: AtomicUsize,
    }
    impl CommandExecutor for OverlapRecorder {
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
            if command.args.iter().any(|arg| arg == "fetch") {
                let now = self.fetching.fetch_add(1, Ordering::SeqCst) + 1;
                self.most.fetch_max(now, Ordering::SeqCst);
                std::thread::sleep(std::time::Duration::from_millis(50));
                self.fetching.fetch_sub(1, Ordering::SeqCst);
                self.fetches.fetch_add(1, Ordering::SeqCst);
            }
            Ok(CommandOutput {
                status: 0,
                stdout: b"https://example.test/repo.git\n".to_vec(),
                stderr: Vec::new(),
            })
        }
    }
    let executor = OverlapRecorder::default();
    let repository = Path::new("/home/dev/concurrent-fetch-project");
    std::thread::scope(|scope| {
        for _ in 0..4 {
            scope.spawn(|| {
                refresh_source_origin(&executor, &ManagedWorktreeTarget::Local, repository).unwrap()
            });
        }
    });
    assert_eq!(executor.fetches.load(Ordering::SeqCst), 4);
    assert_eq!(executor.most.load(Ordering::SeqCst), 1);
}

#[test]
fn a_github_ssh_origin_without_a_key_is_fetched_over_https() {
    struct Origin {
        url: &'static str,
        https_works: bool,
        fetches: std::sync::Mutex<Vec<Vec<String>>>,
    }
    impl CommandExecutor for Origin {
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
            if !command.args.iter().any(|arg| arg == "fetch") {
                return Ok(CommandOutput {
                    status: 0,
                    stdout: format!("{}\n", self.url).into_bytes(),
                    stderr: Vec::new(),
                });
            }
            self.fetches.lock().unwrap().push(command.args.clone());
            let https = command.args.iter().any(|arg| arg.contains("insteadOf"));
            Ok(if https && self.https_works {
                CommandOutput {
                    status: 0,
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                }
            } else {
                CommandOutput {
                    status: 128,
                    stdout: Vec::new(),
                    stderr: if https { "https refused" } else { "publickey" }.into(),
                }
            })
        }
    }
    let fetch = |url, https_works| {
        let executor = Origin {
            url,
            https_works,
            fetches: Default::default(),
        };
        let result = refresh_source_origin(
            &executor,
            &ManagedWorktreeTarget::Local,
            Path::new("/home/dev/ssh-origin-project"),
        );
        (result, executor.fetches.into_inner().unwrap())
    };

    for url in [
        "git@github.com:owner/repo.git",
        "ssh://git@github.com/owner/repo.git",
    ] {
        let (result, fetches) = fetch(url, true);
        result.unwrap();
        assert_eq!(fetches.len(), 2, "{url}");
        for prefix in ["git@github.com:", "ssh://git@github.com/"] {
            let rewrite = format!("url.https://github.com/.insteadOf={prefix}");
            assert!(fetches[1].contains(&rewrite), "{url}: {:?}", fetches[1]);
        }
        assert_eq!(fetches[1].last().map(String::as_str), Some("origin"));
    }

    // Both failures reach the person, so neither credential problem hides.
    let (result, _) = fetch("git@github.com:owner/repo.git", false);
    let error = format!("{:#}", result.unwrap_err());
    assert!(
        error.contains("publickey") && error.contains("https refused"),
        "{error}"
    );

    // Another server's SSH failure is not retried against GitHub.
    let (result, fetches) = fetch("git@gitlab.com:owner/repo.git", true);
    assert!(format!("{:#}", result.unwrap_err()).contains("publickey"));
    assert_eq!(fetches.len(), 1);
}

#[test]
fn a_launch_base_on_a_plain_directory_fails_instead_of_being_ignored() {
    let directory = tempfile::tempdir().unwrap();
    let mut record = raw_session_on("localhost", directory.path().to_str().unwrap());
    record.launch_base = Some("HEAD".into());
    let id = record.id.clone();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(id.clone(), id.clone())].into(),
            sessions: [(id.clone(), record)].into_iter().collect(),
            ..State::default()
        },
    };
    let error = controller
        .prepare_managed_raw_worktree(&id, &ProcessExecutor)
        .unwrap_err();
    assert!(error.to_string().contains("requires a Git project"));
}

#[test]
fn local_bare_validation_accepts_projects_and_plain_directories_but_rejects_missing_paths() {
    let project = committed_repository();
    let plain = tempfile::tempdir().unwrap();
    let unborn = tempfile::tempdir().unwrap();
    std::process::Command::new("git")
        .args(["init", "-q"])
        .arg(unborn.path())
        .status()
        .unwrap();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let controller = Controller {
        config,
        state: State::default(),
    };
    controller
        .validate_project_directory("localhost", project.path(), &ProcessExecutor)
        .unwrap();
    controller
        .validate_project_directory("localhost", plain.path(), &ProcessExecutor)
        .unwrap();
    controller
        .validate_project_directory("localhost", unborn.path(), &ProcessExecutor)
        .unwrap();
    assert!(
        controller
            .validate_project_directory(
                "localhost",
                &plain.path().join("missing"),
                &ProcessExecutor
            )
            .is_err()
    );
}

#[test]
fn a_plain_local_directory_starts_without_creating_a_git_worktree() {
    let plain = tempfile::tempdir().unwrap();
    let session = raw_session_on("localhost", plain.path().to_str().unwrap());
    let session_id = session.id.clone();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.clone(), session_id.clone())].into(),
            sessions: [(session_id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    assert!(
        !controller
            .prepare_managed_raw_worktree(&session_id, &ProcessExecutor)
            .unwrap()
    );
    let session = &controller.state.sessions[&session_id];
    assert_eq!(session.project_directory.as_deref(), Some(plain.path()));
    assert!(session.managed_worktree.is_none());
    assert!(!plain.path().join(".git").exists());
}

#[test]
fn a_plain_local_directory_cannot_convert_into_a_bundle_workspace() {
    let plain = tempfile::tempdir().unwrap();
    let resolved =
        mj_core::repository::resolve_local_directory(plain.path(), &ProcessExecutor).unwrap();
    let project = crate::project_catalog::directory_snapshot(&resolved);
    assert!(!project.plain_directories.is_empty());
    let mut session = raw_session_on("localhost", plain.path().to_str().unwrap());
    session.target_template_id = "local-bare".into();
    session.project = Some(project.into());
    let config = resume_compatibility_config();

    let detail = resume_compatibility(&session, &config, "podman").unwrap_err();
    assert!(
        detail.contains("without a committed Git checkout"),
        "{detail}"
    );
    assert!(
        detail.contains("resume it on a local bare target"),
        "{detail}"
    );

    let checkout = session.checkout();
    let error = plan_raw_to_workspace_for_session(&session, &checkout, &config, &ProcessExecutor)
        .unwrap_err();

    let detail = format!("{error:#}");
    assert!(
        detail.contains("without a committed Git checkout"),
        "{detail}"
    );
    assert!(detail.contains("cannot move into a target"), "{detail}");
}

#[test]
fn managed_worktree_origin_uses_source_repository_while_checkout_is_retired() {
    struct OriginExecutor;
    impl CommandExecutor for OriginExecutor {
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
            assert_eq!(
                command.args,
                [
                    "-C",
                    "/home/dev/project",
                    "config",
                    "--get",
                    "remote.origin.url",
                ]
            );
            Ok(CommandOutput {
                status: 0,
                stdout: b"git@github.com:example/project.git\n".to_vec(),
                stderr: Vec::new(),
            })
        }
    }

    let session = managed_raw_session(ManagedWorktreeTarget::Local);
    let session_id = session.id.clone();
    let controller = Controller {
        config: Config::default(),
        state: State {
            environment_owners: [(session_id.clone(), session_id.clone())].into(),
            sessions: [(session_id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };

    let source = controller
        .resolve_session_project_source(&session_id, &OriginExecutor)
        .unwrap();

    assert_eq!(source.key, "github:example/project");
}

#[test]
fn raw_no_origin_uses_the_canonical_main_repository_root() {
    struct NoOriginExecutor {
        side: String,
        common: String,
    }
    impl CommandExecutor for NoOriginExecutor {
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
            if command.args.iter().any(|argument| argument == "config") {
                return Ok(CommandOutput {
                    status: 1,
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                });
            }
            let stdout = if command
                .args
                .iter()
                .any(|argument| argument == "--show-toplevel")
            {
                format!("{}\n", self.side)
            } else if command
                .args
                .iter()
                .any(|argument| argument == "--git-common-dir")
            {
                format!("{}\n", self.common)
            } else {
                panic!("unexpected command {:?}", command.args);
            };
            Ok(CommandOutput {
                status: 0,
                stdout: stdout.into_bytes(),
                stderr: Vec::new(),
            })
        }
    }

    // A local root is made canonical, so the directories Git names exist.
    let directory = tempfile::tempdir().unwrap();
    let side = directory.path().join("worktrees").join("project-side");
    let main = directory.path().join("projects").join("project");
    std::fs::create_dir_all(&side).unwrap();
    std::fs::create_dir_all(main.join(".git")).unwrap();
    let main = main.canonicalize().unwrap();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let session = raw_session_on("localhost", &side.to_string_lossy());
    let session_id = session.id.clone();
    let controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.clone(), session_id.clone())].into(),
            sessions: [(session_id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    let executor = NoOriginExecutor {
        side: side.to_string_lossy().into_owned(),
        common: main.join(".git").to_string_lossy().into_owned(),
    };

    let source = controller
        .resolve_session_project_source(&session_id, &executor)
        .unwrap();

    assert_eq!(source.key, format!("path:{}", main.display()));
    assert_eq!(source.short, "project");
    assert_eq!(source.full, main.display().to_string());
}

#[test]
fn raw_non_git_directory_keeps_its_local_path_source() {
    struct NonGitExecutor {
        commands: RefCell<Vec<CommandSpec>>,
    }
    impl CommandExecutor for NonGitExecutor {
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
            self.commands.borrow_mut().push(command.clone());
            let status = if command.args.iter().any(|argument| argument == "config") {
                1
            } else {
                assert!(
                    command
                        .args
                        .iter()
                        .any(|argument| argument == "--show-toplevel")
                );
                128
            };
            Ok(CommandOutput {
                status,
                stdout: Vec::new(),
                stderr: b"fatal: not a git repository\n".to_vec(),
            })
        }
    }

    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let session = raw_session_on("localhost", "/scratch/project");
    let session_id = session.id.clone();
    let controller = Controller {
        config,
        state: State {
            environment_owners: [(session_id.clone(), session_id.clone())].into(),
            sessions: [(session_id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    let executor = NonGitExecutor {
        commands: RefCell::new(Vec::new()),
    };

    let source = controller
        .resolve_session_project_source(&session_id, &executor)
        .unwrap();

    assert_eq!(source.key, "path:/scratch/project");
    assert_eq!(source.full, "/scratch/project");
    assert_eq!(executor.commands.borrow().len(), 2);
}

#[test]
fn project_root_lookup_reports_git_failures_instead_of_treating_them_as_non_git() {
    struct FailedGit;
    impl CommandExecutor for FailedGit {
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
                status: 128,
                stdout: Vec::new(),
                stderr: b"fatal: detected dubious ownership in repository".to_vec(),
            })
        }
    }
    let error = resolve_git_root(
        &ManagedWorktreeTarget::Local,
        Path::new("/project"),
        &FailedGit,
    )
    .unwrap_err();
    assert!(error.to_string().contains("dubious ownership"));
}

/// Answers the two Git reads that locate a checkout, and nothing else.
struct CheckoutPositionExecutor {
    head_commit: String,
    branch: Option<String>,
}
impl CommandExecutor for CheckoutPositionExecutor {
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
        let stdout = if command.args.iter().any(|argument| argument == "rev-parse") {
            self.head_commit.clone()
        } else if command
            .args
            .iter()
            .any(|argument| argument == "symbolic-ref")
        {
            match &self.branch {
                Some(branch) if command.args.iter().any(|argument| argument == "--short") => branch
                    .strip_prefix("refs/heads/")
                    .unwrap_or(branch)
                    .to_owned(),
                Some(branch) => branch.clone(),
                None => {
                    return Ok(CommandOutput {
                        status: 1,
                        stdout: Vec::new(),
                        stderr: Vec::new(),
                    });
                }
            }
        } else {
            panic!("unexpected command {:?}", command.args);
        };
        Ok(CommandOutput {
            status: 0,
            stdout: format!("{stdout}\n").into_bytes(),
            stderr: Vec::new(),
        })
    }
}

fn recorded_repository(head_commit: &str, branch: Option<&str>) -> RepositoryMetadata {
    RepositoryMetadata {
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
        relative_destination: PathBuf::from("project"),
        checkout_subdirectory: None,
        origin: "mj-local:project".into(),
        base_commit: String::new(),
        head_commit: head_commit.into(),
        branch: branch.map(str::to_owned),
    }
}

// A raw checkout can advance while stopped; that stale position must be reported on resume.
#[test]
fn a_raw_checkout_that_moved_while_stopped_gets_a_conversation_line() {
    let config = resume_compatibility_config();
    let session = managed_raw_session(ManagedWorktreeTarget::Local);
    let directory = session.project_directory.clone().unwrap();
    let executor = CheckoutPositionExecutor {
        head_commit: "b".repeat(40),
        branch: Some("mj/0123456789abcdef0123456789abcdef".into()),
    };

    let live = raw_checkout_position(&session, &config, &directory, &executor).unwrap();
    let notice = raw_checkout_divergence_notice(
        &directory,
        Some(&recorded_repository(&"a".repeat(40), Some("main"))),
        &live,
    )
    .expect("a moved checkout is reported");

    assert!(
        notice.contains(&directory.display().to_string()),
        "{notice}"
    );
    assert!(notice.contains("aaaaaaaaaaaa (main)"), "{notice}");
    assert!(
        notice.contains("bbbbbbbbbbbb (mj/0123456789abcdef0123456789abcdef)"),
        "{notice}"
    );
    assert!(
        notice.contains("while this session was stopped"),
        "{notice}"
    );
}

#[test]
fn a_raw_checkout_that_stayed_put_gets_no_conversation_line() {
    let config = resume_compatibility_config();
    let session = managed_raw_session(ManagedWorktreeTarget::Local);
    let directory = session.project_directory.clone().unwrap();
    let executor = CheckoutPositionExecutor {
        head_commit: "a".repeat(40),
        branch: Some("main".into()),
    };

    let live = raw_checkout_position(&session, &config, &directory, &executor).unwrap();

    assert_eq!(
        raw_checkout_divergence_notice(
            &directory,
            Some(&recorded_repository(&"a".repeat(40), Some("main"))),
            &live,
        ),
        None
    );
}

#[test]
fn a_raw_checkout_compares_full_branch_refs_for_origin_delta_checkpoints() {
    let config = resume_compatibility_config();
    let session = managed_raw_session(ManagedWorktreeTarget::Local);
    let directory = session.project_directory.as_deref().unwrap();
    let checkout = session.checkout();
    let head_commit = "a".repeat(40);
    let executor = CheckoutPositionExecutor {
        head_commit: head_commit.clone(),
        branch: Some("refs/heads/main".into()),
    };
    let live = raw_checkout_position_with_checkout(
        &session, &checkout, &config, directory, true, &executor,
    )
    .unwrap();

    let recorded = recorded_repository(&head_commit, Some("refs/heads/main"));
    assert_eq!(
        raw_checkout_divergence_notice(directory, Some(&recorded), &live),
        None
    );

    let recorded = recorded_repository(&head_commit, Some("refs/heads/other"));
    assert!(raw_checkout_divergence_notice(directory, Some(&recorded), &live).is_some());
}

#[test]
fn a_checkpoint_without_recorded_git_identity_reports_nothing() {
    let live = CheckoutPosition {
        head_commit: "b".repeat(40),
        branch: None,
    };

    assert_eq!(
        raw_checkout_divergence_notice(Path::new("/home/dev/project"), None, &live),
        None
    );
    assert_eq!(
        raw_checkout_divergence_notice(
            Path::new("/home/dev/project"),
            Some(&recorded_repository("", None)),
            &live,
        ),
        None
    );
}

#[test]
fn a_detached_checkout_is_named_as_detached() {
    let config = resume_compatibility_config();
    let session = managed_raw_session(ManagedWorktreeTarget::Local);
    let directory = session.project_directory.clone().unwrap();
    let executor = CheckoutPositionExecutor {
        head_commit: "c".repeat(40),
        branch: None,
    };

    let live = raw_checkout_position(&session, &config, &directory, &executor).unwrap();
    let notice = raw_checkout_divergence_notice(
        &directory,
        Some(&recorded_repository(&"a".repeat(40), Some("main"))),
        &live,
    )
    .expect("a moved checkout is reported");

    assert!(notice.contains("cccccccccccc (detached)"), "{notice}");
}

#[test]
fn a_github_project_cannot_become_a_checkout() {
    let mut config = resume_compatibility_config();
    let mut session = checkpoint_test_session("0123456789abcdef0123456789abcdef");
    session.bundle_id = "project".into();
    let mut bundle = local_bundle(Path::new("/home/dev/project"));
    bundle.repositories[0].local = None;
    bundle.repositories[0].github = Some("example/project".into());
    config.bundles.insert("project".into(), bundle);

    let reason = resume_compatibility(&session, &config, "local-bare").unwrap_err();

    assert!(reason.contains("came from GitHub"), "{reason}");
    assert!(
        reason.contains("resume it on a container, SSH, or EC2 target"),
        "{reason}"
    );
}
#[test]
fn a_multi_repository_project_cannot_become_a_checkout() {
    let mut config = resume_compatibility_config();
    let mut session = checkpoint_test_session("0123456789abcdef0123456789abcdef");
    session.bundle_id = "project".into();
    let mut bundle = local_bundle(Path::new("/home/dev/project"));
    bundle.repositories.push(ProjectRepository {
        id: "tools".into(),
        github: None,
        local: Some(PathBuf::from("/home/dev/tools")),
        destination: PathBuf::from("tools"),
        git_ref: None,
        mbx_namespace: None,
    });
    config.bundles.insert("project".into(), bundle);

    let reason = resume_compatibility(&session, &config, "local-bare").unwrap_err();

    assert!(reason.contains("2 repositories"), "{reason}");
    assert!(reason.contains("one checkout"), "{reason}");
}
#[test]
fn bundle_sessions_refuse_a_local_bare_target_with_a_reason() {
    let config = resume_compatibility_config();
    let session = checkpoint_test_session("0123456789abcdef0123456789abcdef");

    let reason = resume_compatibility(&session, &config, "local-bare").unwrap_err();

    assert!(reason.contains("created from a project bundle"), "{reason}");
    assert!(
        reason.contains("resume it on a container, SSH, or EC2 target"),
        "{reason}"
    );
}
#[test]
fn managed_raw_sessions_refuse_a_bare_target_on_another_host() {
    let config = resume_compatibility_config();

    let reason = resume_compatibility(
        &managed_raw_session(ManagedWorktreeTarget::Local),
        &config,
        "ssh-bare",
    )
    .unwrap_err();
    assert!(reason.contains("this machine"), "{reason}");

    let reason = resume_compatibility(
        &managed_raw_session(ssh_worktree_target()),
        &config,
        "local-bare",
    )
    .unwrap_err();
    assert!(reason.contains("dev@builder"), "{reason}");
}
/// Give a checkout the network remote a conversion requires. Planning
/// never contacts it.
fn add_network_remote(checkout: &Path) {
    test_git(checkout, &["remote", "add", "origin", FIXTURE_FETCH_URL]);
}

fn fixture_network_source() -> mj_core::remote_git::NetworkGitSource {
    mj_core::remote_git::NetworkGitSource {
        fetch_url: FIXTURE_FETCH_URL.to_owned(),
        push_urls: vec![FIXTURE_FETCH_URL.to_owned()],
    }
}

#[test]
fn a_checkout_without_a_network_remote_cannot_be_planned_for_a_target() {
    let repository = committed_repository();
    let session = raw_session_on("local-bare", &repository.path().to_string_lossy());

    let error = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap_err();

    let detail = format!("{error:#}");
    assert!(detail.contains("has no network source"), "{detail}");
    assert!(detail.contains("git remote add origin"), "{detail}");
    assert!(detail.contains("bare target"), "{detail}");
}

#[test]
fn planning_a_conversion_records_the_checkouts_network_remote() {
    let (checkout, _remote_parent, _remote) = checkout_with_network_remote();
    let session = raw_session_on("local-bare", &checkout.path().to_string_lossy());

    let conversion = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap();

    assert_eq!(conversion.source.fetch_url, FIXTURE_FETCH_URL);
    assert_eq!(conversion.source.push_urls, [FIXTURE_FETCH_URL]);
    assert_eq!(conversion.checkout, checkout.path().canonicalize().unwrap());
    assert!(conversion.retire.is_none());
}

#[test]
#[cfg_attr(windows, ignore = "#1300: fails on a Windows controller")]
fn a_raw_checkout_snapshot_restores_into_a_fresh_clone_of_its_remote() {
    let (checkout, _remote_parent, remote) = checkout_with_network_remote();
    let pushed = test_git(checkout.path(), &["rev-parse", "HEAD"]);
    // A session commit on top of the pushed base has to travel in the
    // snapshot, and its prerequisite has to stay on the remote.
    std::fs::write(checkout.path().join("nested/file.txt"), "session commit\n").unwrap();
    test_git(checkout.path(), &["commit", "-am", "session commit"]);
    let head = test_git(checkout.path(), &["rev-parse", "HEAD"]);
    std::fs::write(checkout.path().join("staged.txt"), "staged\n").unwrap();
    test_git(checkout.path(), &["add", "staged.txt"]);
    std::fs::write(checkout.path().join("nested/file.txt"), "unstaged\n").unwrap();
    // Larger than a pipe buffer, so a truncated untracked capture cannot
    // pass on a toy fixture.
    let untracked = "u".repeat(100 * 1024);
    std::fs::write(checkout.path().join("untracked.txt"), &untracked).unwrap();
    let source =
        mj_core::remote_git::resolve_local_repository(checkout.path(), &ProcessExecutor).unwrap();

    let captured = capture_legacy_raw_checkout_snapshot(
        checkout.path(),
        "project",
        &source,
        Path::new("project"),
        &mj_checkpoint::archive::SystemGit,
    )
    .unwrap();

    assert_eq!(captured.repository.metadata.origin, FIXTURE_FETCH_URL);
    assert_eq!(captured.repository.metadata.head_commit, head);
    assert_eq!(
        captured.repository.metadata.branch.as_deref(),
        Some("refs/heads/master")
    );
    assert_eq!(captured.untracked_paths, [PathBuf::from("untracked.txt")]);
    assert!(
        checkout.path().join("untracked.txt").is_file(),
        "raw checkout must remain untouched"
    );

    // A fresh clone of the remote is what the container really gets.
    let fresh_parent = tempfile::tempdir().unwrap();
    let fresh = fresh_parent.path().join("workspace");
    let output = Command::new("git")
        .arg("clone")
        .arg(&remote)
        .arg(&fresh)
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let ws_snapshot = mj_checkpoint::snapshot::WorkspaceSnapshot {
        metadata: (*captured.repository.metadata.origin_delta.unwrap()).clone(),
        pack: captured.repository.origin_delta_pack.clone(),
    };
    mj_checkpoint::snapshot::restore_workspace_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &ws_snapshot,
        &fresh,
    )
    .unwrap();

    assert_eq!(test_git(&fresh, &["rev-parse", "HEAD"]), head);
    assert_eq!(test_git(&fresh, &["branch", "--show-current"]), "master");
    assert_eq!(
        test_git(&fresh, &["diff", "--cached", "--name-only"]),
        "staged.txt"
    );
    assert_eq!(
        test_git(&fresh, &["diff", "--name-only"]),
        "nested/file.txt"
    );
    assert_eq!(
        std::fs::read_to_string(fresh.join("nested/file.txt")).unwrap(),
        "unstaged\n"
    );
    assert!(
        !fresh.join("untracked.txt").exists(),
        "untracked files are omitted from the workspace and left in the raw checkout"
    );
    assert_eq!(
        std::fs::read_to_string(checkout.path().join("untracked.txt")).unwrap(),
        untracked
    );
    let _ = pushed;
}

#[test]
fn a_conversion_preview_counts_unpushed_commits_and_dirty_files() {
    let (checkout, _remote_parent, remote) = checkout_with_network_remote();
    std::fs::write(checkout.path().join("nested/file.txt"), "session commit\n").unwrap();
    test_git(checkout.path(), &["commit", "-am", "session commit"]);
    std::fs::write(checkout.path().join("staged.txt"), "staged\n").unwrap();
    test_git(checkout.path(), &["add", "staged.txt"]);
    std::fs::write(checkout.path().join("nested/file.txt"), "unstaged\n").unwrap();
    let untracked = "u".repeat(100 * 1024);
    std::fs::write(checkout.path().join("untracked.txt"), &untracked).unwrap();
    let session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
    let executor = FixtureRemoteExecutor { remote };
    let conversion = plan_raw_to_workspace(&session, &executor).unwrap();

    let preview = raw_conversion_preview(&session, &conversion, &executor).unwrap();

    assert_eq!(preview.fetch_url, FIXTURE_FETCH_URL);
    assert_eq!(preview.default_branch, "master");
    assert_eq!(preview.branch.as_deref(), Some("master"));
    assert_eq!(preview.unpushed_commits, 1);
    assert_eq!(preview.staged_files, 1);
    assert_eq!(preview.unstaged_files, 1);
    assert_eq!(preview.untracked_files, 1);
    assert_eq!(preview.untracked_bytes, untracked.len() as u64);
    assert!(
        preview.host_checkout_retained,
        "the user's own checkout stays on this machine"
    );
    assert_eq!(
        preview.destination,
        mj_core::targets::new_container_workspace(&session.id)
            .unwrap()
            .join(checkout.path().file_name().unwrap())
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_conversion_preview_reports_a_managed_worktree_as_not_retained() {
    let (checkout, _remote_parent, remote) = checkout_with_network_remote();
    let session_id = "0123456789abcdef0123456789abcdef";
    let session = managed_worktree_session(checkout.path(), session_id);
    let executor = FixtureRemoteExecutor { remote };
    let conversion = plan_raw_to_workspace(&session, &executor).unwrap();

    let preview = raw_conversion_preview(&session, &conversion, &executor).unwrap();

    assert!(
        !preview.host_checkout_retained,
        "a managed worktree is retired by the move"
    );
    assert_eq!(preview.branch, Some(format!("mj/{session_id}")));
    assert_eq!(preview.unpushed_commits, 0);
    assert_eq!(preview.staged_files, 0);
    assert_eq!(preview.unstaged_files, 0);
    assert_eq!(
        preview.destination,
        mj_core::targets::new_container_workspace(session_id)
            .unwrap()
            .join(session_id)
    );
}

#[test]
fn a_conversion_preview_refuses_a_dirty_submodule_but_not_an_unregistered_gitlink() {
    let (checkout, _remote_parent, remote) = checkout_with_network_remote();
    let submodule = committed_repository();
    test_git(
        checkout.path(),
        &[
            "-c",
            "protocol.file.allow=always",
            "submodule",
            "add",
            &submodule.path().to_string_lossy(),
            "sub",
        ],
    );
    // A nested repository committed without `git submodule add` leaves a
    // gitlink that `.gitmodules` does not register.
    let nested = committed_repository();
    let nested_head = test_git(nested.path(), &["rev-parse", "HEAD"]);
    test_git(
        checkout.path(),
        &[
            "update-index",
            "--add",
            "--cacheinfo",
            &format!("160000,{nested_head},vendor/nested"),
        ],
    );
    test_git(checkout.path(), &["commit", "-m", "add submodule"]);
    std::fs::write(checkout.path().join("sub/nested/file.txt"), "dirty\n").unwrap();
    let session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
    let conversion = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap();

    let error = raw_conversion_preview(&session, &conversion, &ProcessExecutor).unwrap_err();

    assert!(
        format!("{error:#}").contains("submodule sub has uncommitted changes"),
        "{error:#}"
    );
    test_git(
        &checkout.path().join("sub"),
        &["checkout", "--", "nested/file.txt"],
    );
    raw_conversion_preview(&session, &conversion, &FixtureRemoteExecutor { remote })
        .expect("an unregistered gitlink never blocks the move");
}
#[test]
fn a_raw_checkout_on_an_ssh_host_cannot_convert() {
    let config = resume_compatibility_config();

    let reason = resume_compatibility(
        &managed_raw_session(ssh_worktree_target()),
        &config,
        "podman",
    )
    .unwrap_err();
    assert!(reason.contains("works directly in"), "{reason}");
    assert!(reason.contains("dev@builder"), "{reason}");

    let reason = resume_compatibility(
        &raw_session_on("ssh-bare", "/srv/project"),
        &config,
        "podman",
    )
    .unwrap_err();
    assert!(reason.contains("on an SSH host"), "{reason}");
    let mut mirrored = raw_session_on("ssh-bare", "/srv/project");
    mirrored.published_mirror_at_ms = Some(1);
    assert_eq!(
        resume_compatibility(&mirrored, &config, "podman"),
        Ok(ResumePlan::NeedsDaemonDecision)
    );
}
#[test]
fn a_session_that_opens_a_subdirectory_of_its_worktree_cannot_convert() {
    let config = resume_compatibility_config();
    let mut session = managed_raw_session(ManagedWorktreeTarget::Local);
    let worktree = session.managed_worktree.as_mut().unwrap();
    worktree.source_project_directory = worktree.source_repository.join("crate");
    session.project_directory = Some(worktree.worktree_root.join("crate"));

    let reason = resume_compatibility(&session, &config, "podman").unwrap_err();

    assert!(reason.contains("subdirectory of its checkout"), "{reason}");
}
#[test]
fn unmanaged_raw_sessions_require_the_same_bare_target_kind() {
    let config = resume_compatibility_config();
    let local = raw_session_on("local-bare", "/home/dev/project");
    let remote = raw_session_on("ssh-bare", "/srv/project");

    assert_eq!(
        resume_compatibility(&local, &config, "local-bare"),
        Ok(ResumePlan::InPlace)
    );
    assert_eq!(
        resume_compatibility(&remote, &config, "ssh-bare"),
        Ok(ResumePlan::InPlace)
    );
    for (session, target) in [(&local, "ssh-bare"), (&remote, "local-bare")] {
        let reason = resume_compatibility(session, &config, target).unwrap_err();
        assert!(reason.contains("directly on its host"), "{reason}");
    }
}
/// A suspended SSH-bare session stays where its worktree lives. Editing the
/// machine's ssh options (a ControlPath, a key, a keepalive) must not strand
/// it; only a change to the host, the login user, or the port does.
#[test]
fn ssh_option_changes_do_not_block_a_resume_but_a_new_location_does() {
    let session = managed_raw_session(ssh_worktree_target());
    let with_args = |extra_args: Vec<&str>, host: &str| {
        let mut config = resume_compatibility_config();
        let TargetTemplate::SshBare { ssh, .. } = config.targets.get_mut("ssh-bare").unwrap()
        else {
            unreachable!()
        };
        ssh.extra_args = extra_args.into_iter().map(str::to_owned).collect();
        ssh.host = host.to_owned();
        config
    };

    let changed_options = with_args(
        vec![
            "-o",
            "ControlPath=/tmp/mine",
            "-o",
            "ServerAliveInterval=30",
        ],
        "builder",
    );
    assert_eq!(
        resume_compatibility(&session, &changed_options, "ssh-bare"),
        Ok(ResumePlan::InPlace)
    );
    for (extra_args, host) in [
        (vec![], "other-builder"),
        (vec!["-p", "2222"], "builder"),
        (vec!["-oPort=2222"], "builder"),
        (vec!["-l", "root"], "builder"),
    ] {
        let config = with_args(extra_args.clone(), host);
        assert!(
            resume_compatibility(&session, &config, "ssh-bare").is_err(),
            "{extra_args:?} on {host} is a different location"
        );
    }
}
#[test]
fn resume_compatibility_names_a_target_that_is_gone() {
    let config = resume_compatibility_config();
    let session = checkpoint_test_session("0123456789abcdef0123456789abcdef");

    let reason = resume_compatibility(&session, &config, "retired").unwrap_err();

    assert!(reason.contains("retired"), "{reason}");
}
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn managed_raw_worktree_inherits_upstream_and_cleans_up_owned_artifacts() {
    let repository = committed_repository();
    let remote_parent = tempfile::tempdir().unwrap();
    let remote = remote_parent.path().join("remote.git");
    let output = Command::new("git")
        .args(["init", "--bare"])
        .arg(&remote)
        .output()
        .unwrap();
    assert!(output.status.success());
    test_git(
        repository.path(),
        &["remote", "add", "origin", &remote.to_string_lossy()],
    );
    test_git(
        repository.path(),
        &["push", "--set-upstream", "origin", "master"],
    );

    let target = ManagedWorktreeTarget::Local;
    let inspection =
        inspect_raw_project(&ProcessExecutor, &target, &repository.path().join("nested")).unwrap();
    assert!(inspection.primary_checkout);
    assert_eq!(inspection.upstream.as_deref(), Some("origin/master"));
    // git rev-parse canonicalizes symlinks (macOS tempdirs live behind the
    // /var -> /private/var link), so compare against the canonical path.
    assert_eq!(
        inspection.source_project_directory,
        repository.path().canonicalize().unwrap().join("nested")
    );

    let session_id = "0123456789abcdef0123456789abcdef";
    let worktree = ManagedWorktree {
        kind: Default::default(),
        source_project_directory: inspection.source_project_directory,
        source_repository: inspection.source_repository,
        worktree_root: repository.path().join(".mj/worktrees").join(session_id),
        branch: format!("mj/{session_id}"),
        target,
        base_commit: None,
    };
    create_managed_worktree(
        &ProcessExecutor,
        &worktree,
        inspection.upstream.as_deref(),
        PrimaryCheckoutRequirement::Clean,
    )
    .unwrap();
    assert!(worktree.worktree_root.join("nested/file.txt").is_file());
    assert_eq!(
        test_git(
            &worktree.worktree_root,
            &[
                "rev-parse",
                "--abbrev-ref",
                "--symbolic-full-name",
                "@{upstream}"
            ]
        ),
        "origin/master"
    );
    assert_eq!(test_git(repository.path(), &["status", "--porcelain"]), "");
    std::fs::write(worktree.worktree_root.join("dirty.txt"), "session\n").unwrap();

    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &worktree,
        BranchDisposition::Delete,
    )
    .unwrap();
    assert!(!worktree.worktree_root.exists());
    assert!(!repository.path().join(".mj").exists());
    let output = Command::new("git")
        .arg("-C")
        .arg(repository.path())
        .args([
            "show-ref",
            "--verify",
            &format!("refs/heads/{}", worktree.branch),
        ])
        .output()
        .unwrap();
    assert!(!output.status.success());
}
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn retired_worktree_can_be_recreated_from_its_retained_branch() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let session = managed_worktree_session(repository.path(), session_id);
    let worktree = session.managed_worktree.unwrap();
    // The checkout is dirty by design: its dirty state moved into the target.
    std::fs::write(worktree.worktree_root.join("dirty.txt"), "session\n").unwrap();

    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &worktree,
        BranchDisposition::Keep,
    )
    .unwrap();

    assert!(!worktree.worktree_root.exists());
    assert!(!repository.path().join(".mj").exists());
    let branch = Command::new("git")
        .arg("-C")
        .arg(repository.path())
        .args([
            "show-ref",
            "--verify",
            &format!("refs/heads/{}", worktree.branch),
        ])
        .output()
        .unwrap();
    assert!(
        branch.status.success(),
        "the session branch must survive: later checkpoints are deltas against it"
    );

    assert!(restore_managed_worktree(&ProcessExecutor, &worktree).unwrap());
    assert!(worktree.worktree_root.join("nested/file.txt").is_file());
    assert!(!restore_managed_worktree(&ProcessExecutor, &worktree).unwrap());
}
#[test]
fn retiring_a_remote_worktree_prunes_registration_after_target_removed_checkout() {
    struct RemoteExecutor {
        path_checks: RefCell<usize>,
        commands: RefCell<Vec<CommandSpec>>,
    }

    impl CommandExecutor for RemoteExecutor {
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
            self.commands.borrow_mut().push(command.clone());
            let status = if command.purpose == "check managed worktree path" {
                let mut checks = self.path_checks.borrow_mut();
                let status = i32::from(*checks != 0);
                *checks += 1;
                status
            } else {
                0
            };
            Ok(CommandOutput {
                status,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let worktree = ManagedWorktree {
        kind: Default::default(),
        source_project_directory: PathBuf::from("/srv/project"),
        source_repository: PathBuf::from("/srv/project"),
        worktree_root: PathBuf::from("/srv/project/.mj/worktrees/session"),
        branch: "mj/session".into(),
        target: ManagedWorktreeTarget::Ssh {
            destination: "builder".into(),
            ssh_args: Vec::new(),
        },
        base_commit: None,
    };
    let executor = RemoteExecutor {
        path_checks: RefCell::new(0),
        commands: RefCell::new(Vec::new()),
    };

    super::super::environment::cleanup_unstarted_checkout(
        &executor,
        &worktree,
        BranchDisposition::Keep,
    )
    .unwrap();

    let commands = executor.commands.borrow();
    let purposes = commands
        .iter()
        .map(|command| command.purpose.clone())
        .collect::<Vec<_>>();
    assert_eq!(
        purposes,
        [
            "check managed worktree path",
            "check managed worktree path",
            "remove missing managed worktree registration",
            "remove empty managed worktree directories",
        ]
    );
    assert!(
        commands.iter().all(|command| !command
            .args
            .iter()
            .any(|arg| arg.contains("worktree prune"))),
        "scoped removal must never invoke repository-wide git worktree prune: {commands:#?}"
    );
}
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_managed_conversion_carries_the_session_worktree_not_the_primary_checkout() {
    let repository = committed_repository();
    add_network_remote(repository.path());
    let session_id = "0123456789abcdef0123456789abcdef";
    let session = managed_worktree_session(repository.path(), session_id);
    let worktree = session.managed_worktree.clone().unwrap();

    let conversion = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap();

    assert_eq!(conversion.checkout, worktree.worktree_root);
    assert_eq!(conversion.repository_id, "project");
    assert_eq!(conversion.retire, Some(worktree).map(|v| *v));
    // The archive names the session directory as the repository, and the
    // test bundle's accepted destination is the session directory.
    assert_eq!(conversion.destination, PathBuf::from(session_id));
}

#[test]
fn raw_to_workspace_keeps_the_accepted_bundle_and_adds_its_source() {
    let (checkout, _remote_parent, _remote) = checkout_with_network_remote();
    let bundle = ProjectBundle {
        primary_repo: "bifrost-source".into(),
        repositories: vec![ProjectRepository {
            id: "bifrost-source".into(),
            github: None,
            local: Some(checkout.path().canonicalize().unwrap()),
            destination: PathBuf::from("accepted/layout"),
            git_ref: None,
            mbx_namespace: None,
        }],
    };
    let project = crate::project_catalog::snapshot(&bundle, &ProcessExecutor, false).unwrap();
    let mut session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
    session.bundle_id = "bifrost".into();
    session.project = Some(project.clone().into());
    let checkout_state = session.checkout();

    // A snapshot-only imported session must not need its bundle in config.
    let conversion = plan_raw_to_workspace_for_session(
        &session,
        &checkout_state,
        &Config::default(),
        &ProcessExecutor,
    )
    .unwrap();
    let mut resumed = session.clone();
    apply_raw_to_workspace(&mut resumed, &conversion).unwrap();

    assert_eq!(conversion.repository_id, "bifrost-source");
    assert_eq!(conversion.destination, PathBuf::from("accepted/layout"));
    assert_eq!(resumed.bundle_id, "bifrost");
    let resumed_project = resumed.project.unwrap();
    assert_eq!(resumed_project.bundle, project.bundle);
    assert_eq!(resumed_project.identities, project.identities);
    assert_eq!(
        resumed_project.network_sources["bifrost-source"].fetch_url,
        FIXTURE_FETCH_URL
    );
    assert_eq!(
        resumed_project.network_sources["bifrost-source"].push_urls,
        [FIXTURE_FETCH_URL]
    );
    assert_eq!(resumed.project_directory, None);
    assert_eq!(resumed.managed_worktree, None);
}

#[test]
fn raw_to_workspace_uses_the_configured_github_source() {
    let (checkout, _remote_parent, _remote) = checkout_with_network_remote();
    let bundle = ProjectBundle {
        primary_repo: "bifrost-source".into(),
        repositories: vec![ProjectRepository {
            id: "bifrost-source".into(),
            github: Some("acme/bifrost".into()),
            local: None,
            destination: PathBuf::from("accepted/layout"),
            git_ref: None,
            mbx_namespace: None,
        }],
    };
    let project = crate::project_catalog::snapshot(&bundle, &ProcessExecutor, false).unwrap();
    let mut session = raw_session_on("local-bare", &checkout.path().to_string_lossy());
    session.bundle_id = "bifrost".into();
    session.project = Some(project.into());

    let conversion = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap();

    assert_eq!(
        conversion.source.fetch_url,
        "https://github.com/acme/bifrost.git"
    );
    assert_eq!(conversion.repository_id, "bifrost-source");
    assert_eq!(conversion.destination, PathBuf::from("accepted/layout"));
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn an_unmanaged_conversion_serves_the_main_repository_behind_a_linked_worktree() {
    let repository = committed_repository();
    add_network_remote(repository.path());
    let session_id = "0123456789abcdef0123456789abcdef";
    let linked = managed_worktree_session(repository.path(), session_id);
    let checkout = linked.managed_worktree.unwrap().worktree_root;
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    session.target_template_id = "local-bare".into();
    session.project_directory = Some(checkout.clone());

    let conversion = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap();

    assert_eq!(conversion.checkout, checkout.canonicalize().unwrap());
    assert_eq!(
        conversion.project.bundle.repositories[0]
            .local
            .as_deref()
            .unwrap(),
        repository.path().canonicalize().unwrap()
    );
    assert_eq!(conversion.retire, None);
}
/// The recorded project directory may reach the checkout through a
/// symlink, as the system temp directory does on macOS. Git reports
/// canonical paths, so the whole-checkout rule must not compare across
/// the two domains.
#[cfg(unix)]
#[test]
fn an_unmanaged_conversion_accepts_a_checkout_reached_through_a_symlink() {
    let repository = committed_repository();
    add_network_remote(repository.path());
    let session_id = "0123456789abcdef0123456789abcdef";
    let linked = managed_worktree_session(repository.path(), session_id);
    let checkout = linked.managed_worktree.unwrap().worktree_root;
    let alias = tempfile::tempdir().unwrap();
    let symlink = alias.path().join("checkout");
    std::os::unix::fs::symlink(&checkout, &symlink).unwrap();
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    session.target_template_id = "local-bare".into();
    session.project_directory = Some(symlink);

    let conversion = plan_raw_to_workspace(&session, &ProcessExecutor).unwrap();

    assert_eq!(conversion.checkout, checkout.canonicalize().unwrap());
    assert_eq!(
        conversion.project.bundle.repositories[0]
            .local
            .as_deref()
            .unwrap(),
        repository.path().canonicalize().unwrap()
    );
    assert_eq!(conversion.retire, None);
}
/// A launch directory reached through a symlink (macOS temp directories)
/// must still be recognized as the primary checkout, with the project root
/// identity independent of the spelling.
#[cfg(unix)]
#[test]
fn a_primary_checkout_is_recognized_through_a_symlinked_directory() {
    let repository = committed_repository();
    let alias = tempfile::tempdir().unwrap();
    let symlink = alias.path().join("checkout");
    std::os::unix::fs::symlink(repository.path(), &symlink).unwrap();
    let target = ManagedWorktreeTarget::Local;

    for selected in [symlink.clone(), symlink.join("nested")] {
        let inspection = inspect_raw_project(&ProcessExecutor, &target, &selected).unwrap();
        assert!(inspection.primary_checkout, "{selected:?}");
        let root = resolve_git_root(&target, &selected, &ProcessExecutor)
            .unwrap()
            .unwrap();
        assert_eq!(root, repository.path().canonicalize().unwrap());
    }
}
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_session_leaving_its_target_claims_a_worktree_of_its_own_repository() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    session.bundle_id = "project".into();
    let mut config = resume_compatibility_config();
    config
        .bundles
        .insert("project".into(), local_bundle(repository.path()));
    let controller = Controller {
        config,
        state: State {
            sessions: [(session_id.into(), session.clone())].into_iter().collect(),
            ..State::default()
        },
    };

    let conversion = controller
        .plan_workspace_to_raw(&session, "local-bare", false, &ProcessExecutor)
        .unwrap();

    assert_eq!(
        conversion.worktree,
        ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: repository.path().to_path_buf(),
            source_repository: repository.path().to_path_buf(),
            worktree_root: repository.path().join(".mj/clones").join(session_id),
            branch: "master".into(),
            target: ManagedWorktreeTarget::Local,
            // The new branch starts at the repository's HEAD, which is
            // what an export of this session diffs against.
            base_commit: Some(test_git(repository.path(), &["rev-parse", "HEAD"])),
        }
    );

    // The dirty primary checkout is beside the point: the worktree's
    // contents come from the checkpoint.
    std::fs::write(repository.path().join("dirty.txt"), "primary\n").unwrap();
    create_managed_worktree(
        &ProcessExecutor,
        &conversion.worktree,
        None,
        PrimaryCheckoutRequirement::Any,
    )
    .unwrap();
    assert!(conversion.worktree.worktree_root.is_dir());

    // A second attempt refuses rather than taking over a live worktree.
    let error = controller
        .plan_workspace_to_raw(&session, "local-bare", false, &ProcessExecutor)
        .unwrap_err();
    assert!(format!("{error:#}").contains("already exists"), "{error:#}");
}
#[test]
fn a_return_to_local_reuses_its_retained_branch_and_preserves_its_tip() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let branch = format!("mj/{session_id}");
    let original_tip = test_git(repository.path(), &["rev-parse", "HEAD"]);
    test_git(repository.path(), &["branch", &branch]);
    let mut config = resume_compatibility_config();
    config
        .bundles
        .insert("project".into(), local_bundle(repository.path()));
    let session = checkpoint_test_session(session_id);
    let controller = Controller {
        config,
        state: State {
            sessions: [(session_id.into(), session.clone())].into_iter().collect(),
            ..State::default()
        },
    };

    let conversion = controller
        .plan_workspace_to_raw(&session, "local-bare", false, &ProcessExecutor)
        .unwrap();

    assert!(conversion.reuse_existing_branch);
    assert!(!conversion.worktree.worktree_root.exists());
    let recovery_ref =
        preserve_retained_managed_worktree_branch(&ProcessExecutor, &conversion.worktree).unwrap();
    assert_eq!(
        recovery_ref,
        format!("refs/mj/recovery/{session_id}/{original_tip}")
    );
    assert_eq!(
        test_git(
            repository.path(),
            &["show-ref", "--hash", recovery_ref.as_str()],
        ),
        original_tip
    );
    assert_eq!(
        preserve_retained_managed_worktree_branch(&ProcessExecutor, &conversion.worktree).unwrap(),
        recovery_ref
    );

    test_git(repository.path(), &["checkout", &branch]);
    test_git(
        repository.path(),
        &["commit", "--allow-empty", "-m", "later retained tip"],
    );
    let later_tip = test_git(repository.path(), &["rev-parse", "HEAD"]);
    test_git(repository.path(), &["checkout", "master"]);
    let later_recovery_ref =
        preserve_retained_managed_worktree_branch(&ProcessExecutor, &conversion.worktree).unwrap();
    assert_eq!(
        later_recovery_ref,
        format!("refs/mj/recovery/{session_id}/{later_tip}")
    );
    assert_ne!(later_recovery_ref, recovery_ref);
    assert_eq!(
        test_git(
            repository.path(),
            &["show-ref", "--hash", recovery_ref.as_str()],
        ),
        original_tip
    );
}
// Hard-won: 3bedd2889: Git 2.25 has no `worktree list -z`, so the retained-branch check failed.
#[test]
fn a_return_to_local_rejects_a_retained_branch_checked_out_elsewhere() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let branch = format!("mj/{session_id}");
    test_git(repository.path(), &["branch", &branch]);
    let elsewhere = repository.path().join("other-worktree");
    test_git(
        repository.path(),
        &["worktree", "add", &elsewhere.to_string_lossy(), &branch],
    );
    let mut config = resume_compatibility_config();
    config
        .bundles
        .insert("project".into(), local_bundle(repository.path()));
    let session = checkpoint_test_session(session_id);
    let controller = Controller {
        config,
        state: State {
            sessions: [(session_id.into(), session.clone())].into_iter().collect(),
            ..State::default()
        },
    };

    let error = controller
        .plan_workspace_to_raw(&session, "local-bare", false, &Git231Executor)
        .unwrap_err();

    assert!(error.to_string().contains("still checked out"), "{error:#}");
    assert!(
        !repository
            .path()
            .join(".mj/worktrees")
            .join(session_id)
            .exists()
    );
    assert_eq!(
        test_git(repository.path(), &["rev-parse", &branch]),
        test_git(repository.path(), &["rev-parse", "HEAD"])
    );
}
#[test]
fn a_failed_departure_returns_the_session_to_its_bundle() {
    let session_id = "0123456789abcdef0123456789abcdef";
    let repository = PathBuf::from("/home/dev/project");
    let previous = {
        let mut record = checkpoint_test_session(session_id);
        record.state = SessionState::Stopped;
        record.bundle_id = "project".into();
        record
    };
    let mut converted = previous.clone();
    converted.state = SessionState::Provisioning;
    apply_workspace_to_raw(
        &mut converted,
        &WorkspaceToRawConversion {
            worktree: ManagedWorktree {
                kind: Default::default(),
                source_project_directory: repository.clone(),
                source_repository: repository.clone(),
                worktree_root: repository.join(".mj/worktrees").join(session_id),
                branch: format!("mj/{session_id}"),
                target: ManagedWorktreeTarget::Local,
                base_commit: None,
            },
            reuse_existing_branch: false,
        },
    );

    apply_failed_resume_rollback(&mut converted, &previous, "podman is unavailable", None);

    assert_eq!(converted.project_directory, None);
    assert_eq!(converted.managed_worktree, None);
    assert_eq!(converted.bundle_id, "project");
}
#[test]
fn a_failed_conversion_returns_the_session_to_its_checkout() {
    let previous = managed_raw_session(ManagedWorktreeTarget::Local);
    let mut converted = previous.clone();
    converted.state = SessionState::Provisioning;
    converted.target_template_id = "podman".into();
    apply_raw_to_workspace(
        &mut converted,
        &RawToWorkspaceConversion {
            checkout: previous.project_directory.clone().unwrap(),
            repository_id: "project".into(),
            destination: PathBuf::from("project"),
            project: ProjectBundleSnapshot {
                bundle: local_bundle(Path::new("/home/dev/project")),
                identities: [(
                    "project".into(),
                    RepositoryIdentity::Local(PathBuf::from("/home/dev/project")),
                )]
                .into_iter()
                .collect(),
                network_sources: Default::default(),
                plain_directories: Default::default(),
            },
            source: fixture_network_source(),
            retire: previous.managed_worktree.clone().map(|v| *v),
        },
    )
    .unwrap();

    let mut cleaned = converted.clone();
    apply_failed_resume_rollback(&mut cleaned, &previous, "podman is unavailable", None);
    assert_eq!(cleaned.project_directory, previous.project_directory);
    assert_eq!(cleaned.managed_worktree, previous.managed_worktree);
    assert_eq!(cleaned.bundle_id, previous.bundle_id);
    assert_eq!(cleaned.project, previous.project);

    // Even when the leftover target could not be removed, the record must
    // describe the checkout it still owns.
    let mut stranded = converted;
    apply_failed_resume_rollback(
        &mut stranded,
        &previous,
        "podman is unavailable",
        Some("podman rm failed".into()),
    );
    assert_eq!(stranded.state, SessionState::Error);
    assert_eq!(stranded.project_directory, previous.project_directory);
    assert_eq!(stranded.managed_worktree, previous.managed_worktree);
    assert_eq!(stranded.bundle_id, previous.bundle_id);
    assert_eq!(stranded.project, previous.project);
}
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn cancelled_new_session_cleanup_removes_managed_worktree_and_branch() {
    const TEST: &str = "cancelled_new_session_cleanup_removes_managed_worktree_and_branch";
    const CHILD: &str = "MJ_TEST_CANCELLED_CHECKOUT";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), TEST))
            .isolated_store(directory.path())
            .env(CHILD, "1")
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();

    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let worktree = ManagedWorktree {
        kind: Default::default(),
        source_project_directory: repository.path().to_path_buf(),
        source_repository: repository.path().to_path_buf(),
        worktree_root: repository.path().join(".mj/worktrees").join(session_id),
        branch: format!("mj/{session_id}"),
        target: ManagedWorktreeTarget::Local,
        base_commit: None,
    };
    create_managed_worktree(
        &ProcessExecutor,
        &worktree,
        None,
        PrimaryCheckoutRequirement::Clean,
    )
    .unwrap();

    let mut session = checkpoint_test_session(session_id);
    session.project_directory = Some(worktree.worktree_root.clone());
    session.managed_worktree = Some(Box::new(worktree.clone()));
    let controller = Controller {
        config: Config::default(),
        state: State {
            environment_owners: [(session_id.into(), session_id.into())].into(),
            sessions: [(session_id.into(), session)].into_iter().collect(),
            ..State::default()
        },
    };
    crate::database::save_session(&controller.state.sessions[session_id]).unwrap();
    let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(true));
    let executor = CancellableProcessExecutor::new(cancelled);
    assert!(executor.cancellation_requested());

    // The lifecycle owner supplies a fresh cleanup budget after cancellation.
    // An exhausted cleanup budget must not be reset inside checkout removal.
    let expired = CancellableProcessExecutor::with_timeout(std::time::Duration::ZERO);
    assert!(
        crate::controller::test_support::worker_test_scope(session_id, || controller
            .cleanup_new_session_worktree_after_failure(session_id, &expired))
        .is_err()
    );
    assert!(worktree.worktree_root.exists());
    let executor = super::super::failed_launch_cleanup_executor();

    crate::controller::test_support::worker_test_scope(session_id, || {
        controller.cleanup_new_session_worktree_after_failure(session_id, &executor)
    })
    .unwrap();

    assert!(!worktree.worktree_root.exists());
    assert!(!repository.path().join(".mj").exists());
    let branch = Command::new("git")
        .arg("-C")
        .arg(repository.path())
        .args([
            "show-ref",
            "--verify",
            &format!("refs/heads/{}", worktree.branch),
        ])
        .output()
        .unwrap();
    assert!(!branch.status.success());
}
#[test]
fn managed_raw_worktree_refuses_dirty_primary_and_skips_existing_worktree() {
    let repository = committed_repository();
    std::fs::write(repository.path().join("dirty.txt"), "dirty\n").unwrap();
    let target = ManagedWorktreeTarget::Local;
    let inspection = inspect_raw_project(&ProcessExecutor, &target, repository.path()).unwrap();
    let session_id = "fedcba9876543210fedcba9876543210";
    let managed = ManagedWorktree {
        kind: Default::default(),
        source_project_directory: inspection.source_project_directory,
        source_repository: inspection.source_repository,
        worktree_root: repository.path().join(".mj/worktrees").join(session_id),
        branch: format!("mj/{session_id}"),
        target: target.clone(),
        base_commit: None,
    };
    let error = create_managed_worktree(
        &ProcessExecutor,
        &managed,
        None,
        PrimaryCheckoutRequirement::Clean,
    )
    .unwrap_err();
    assert!(error.to_string().contains("uncommitted changes"));
    assert!(!managed.worktree_root.exists());

    std::fs::remove_file(repository.path().join("dirty.txt")).unwrap();
    let existing = repository.path().join("existing-worktree");
    test_git(
        repository.path(),
        &[
            "worktree",
            "add",
            "--detach",
            &existing.to_string_lossy(),
            "HEAD",
        ],
    );
    let linked = inspect_raw_project(&ProcessExecutor, &target, &existing).unwrap();
    assert!(!linked.primary_checkout);
}
/// Runs what ssh would hand the remote login shell, on this machine.
#[cfg(unix)]
struct LoopbackSsh {
    commands: RefCell<usize>,
}

#[cfg(unix)]
impl CommandExecutor for LoopbackSsh {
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
        *self.commands.borrow_mut() += 1;
        assert_eq!(command.program, "ssh");
        ProcessExecutor.execute(&CommandSpec::new(
            "sh",
            ["-c".to_owned(), command.args.last().unwrap().clone()],
        ))
    }
}

#[cfg(unix)]
#[test]
fn a_remote_raw_project_is_inspected_in_one_ssh_command() {
    let origin = committed_repository();
    let root = tempfile::tempdir().unwrap();
    let clone = root.path().join("user's clone");
    test_git(
        root.path(),
        &[
            "clone",
            "-q",
            &origin.path().to_string_lossy(),
            &clone.to_string_lossy(),
        ],
    );
    let target = ManagedWorktreeTarget::Ssh {
        destination: "builder".into(),
        ssh_args: vec!["-o".into(), "BatchMode=yes".into()],
    };
    let inspect = |directory: &Path| {
        let executor = LoopbackSsh {
            commands: RefCell::new(0),
        };
        let inspection = inspect_raw_project(&executor, &target, directory);
        assert_eq!(*executor.commands.borrow(), 1, "{}", directory.display());
        inspection
    };
    // A branch with an upstream, asked from a subdirectory.
    let branch = test_git(&clone, &["branch", "--show-current"]);
    let inspection = inspect(&clone.join("nested")).unwrap();
    assert_eq!(
        inspection.upstream.as_deref(),
        Some(format!("origin/{branch}").as_str())
    );
    assert_eq!(
        inspection.source_project_directory,
        inspection.source_repository.join("nested")
    );
    assert_eq!(
        inspection.source_repository.file_name().unwrap(),
        "user's clone"
    );
    assert!(inspection.primary_checkout);
    // A branch without an upstream.
    test_git(&clone, &["switch", "-q", "-c", "local-only"]);
    assert_eq!(inspect(&clone).unwrap().upstream, None);
    // A detached HEAD has no branch, and so no upstream to ask for.
    test_git(&clone, &["switch", "-q", "--detach"]);
    assert_eq!(inspect(&clone).unwrap().upstream, None);
    // A linked worktree shares its Git directory with the primary checkout.
    let linked = root.path().join("linked");
    test_git(
        &clone,
        &[
            "worktree",
            "add",
            "-q",
            "--detach",
            &linked.to_string_lossy(),
        ],
    );
    assert!(!inspect(&linked).unwrap().primary_checkout);
    // A directory outside any repository fails with Git's own words.
    let outside = root.path().join("outside");
    std::fs::create_dir(&outside).unwrap();
    let error = inspect(&outside).unwrap_err();
    assert!(
        error
            .to_string()
            .contains("resolve raw project repository root failed with status 128"),
        "{error:#}"
    );
}
#[test]
fn managed_worktree_preflight_preserves_colliding_branch_and_directory() {
    let repository = committed_repository();
    let target = ManagedWorktreeTarget::Local;
    let session_id = "abcdef0123456789abcdef0123456789";
    let branch = format!("mj/{session_id}");
    test_git(repository.path(), &["branch", &branch]);
    let worktree = ManagedWorktree {
        kind: Default::default(),
        source_project_directory: repository.path().to_path_buf(),
        source_repository: repository.path().to_path_buf(),
        worktree_root: repository.path().join(".mj/worktrees").join(session_id),
        branch: branch.clone(),
        target,
        base_commit: None,
    };

    let error = ensure_managed_worktree_available(&ProcessExecutor, &worktree).unwrap_err();
    assert!(error.to_string().contains("branch already exists"));
    assert!(
        !test_git(
            repository.path(),
            &["show-ref", "--verify", &format!("refs/heads/{branch}")]
        )
        .is_empty()
    );
    std::fs::create_dir_all(&worktree.worktree_root).unwrap();
    let error = ensure_managed_worktree_available(&ProcessExecutor, &worktree).unwrap_err();
    assert!(error.to_string().contains("path already exists"));
    assert!(worktree.worktree_root.is_dir());
}
#[test]
fn managed_worktree_ssh_commands_preserve_hostile_path_boundaries() {
    let target = ManagedWorktreeTarget::Ssh {
        destination: "builder".into(),
        ssh_args: vec!["-o".into(), "BatchMode=yes".into()],
    };
    let command = managed_git_command(
        SshTrafficClass::Control,
        &target,
        Path::new("/srv/project with ' quote"),
        ["worktree", "prune"],
        "prune test",
    );
    assert_eq!(command.program, "ssh");
    assert_eq!(&command.args[..2], ["-o", "BatchMode=yes"]);
    // Connection-sharing options may sit between the target's own args and
    // the destination; the destination and quoted remote command stay last.
    assert_eq!(command.args[command.args.len() - 2], "builder");
    assert_eq!(
        command.args.last().map(|arg| unwrapped_remote_line(arg)),
        Some("'git' '-C' '/srv/project with '\\'' quote' 'worktree' 'prune'")
    );
}

/// Whether the repository still has the session's branch.
fn branch_exists(repository: &Path, branch: &str) -> bool {
    Command::new("git")
        .arg("-C")
        .arg(repository)
        .args(["show-ref", "--verify", &format!("refs/heads/{branch}")])
        .output()
        .unwrap()
        .status
        .success()
}

/// Commit one file on the session's branch, inside its own checkout.
fn commit_on_session_branch(worktree: &ManagedWorktree) {
    std::fs::write(worktree.worktree_root.join("session.txt"), "session\n").unwrap();
    test_git(&worktree.worktree_root, &["add", "."]);
    test_git(&worktree.worktree_root, &["commit", "-m", "session work"]);
}

#[test]
#[cfg_attr(windows, ignore = "#1292: local managed worktrees require POSIX paths")]
fn archive_recognizes_only_the_session_worktree_and_branch() {
    let repository = committed_repository();
    let parent = tempfile::tempdir().unwrap();
    let path = parent.path().join("repository with trailing space ");
    std::fs::rename(repository.path(), &path).unwrap();
    let session = managed_worktree_session(&path, "0123456789abcdef0123456789abcdef");
    let worktree = session.managed_worktree.unwrap();
    assert!(archive_has_session_checkout(&ProcessExecutor, &worktree).unwrap());
    test_git(&worktree.worktree_root, &["checkout", "--detach"]);
    assert!(!archive_has_session_checkout(&ProcessExecutor, &worktree).unwrap());
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn archiving_deletes_a_branch_another_branch_contains() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let session = managed_worktree_session(repository.path(), session_id);
    let worktree = session.managed_worktree.unwrap();
    commit_on_session_branch(&worktree);
    test_git(
        repository.path(),
        &["merge", "--no-ff", "-m", "merge session", &worktree.branch],
    );

    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &worktree,
        BranchDisposition::DeleteIfMerged,
    )
    .unwrap();

    assert!(
        !branch_exists(repository.path(), &worktree.branch),
        "master contains every commit on the branch, so archiving may delete it"
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn archiving_keeps_a_branch_holding_unmerged_commits() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let session = managed_worktree_session(repository.path(), session_id);
    let worktree = session.managed_worktree.unwrap();
    commit_on_session_branch(&worktree);

    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &worktree,
        BranchDisposition::DeleteIfMerged,
    )
    .unwrap();

    assert!(
        branch_exists(repository.path(), &worktree.branch),
        "the branch holds work no other branch has, so archiving must keep it"
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn archiving_keeps_a_branch_only_another_session_branch_contains() {
    let repository = committed_repository();
    let session_id = "0123456789abcdef0123456789abcdef";
    let session = managed_worktree_session(repository.path(), session_id);
    let worktree = session.managed_worktree.unwrap();
    commit_on_session_branch(&worktree);
    // A sibling session branched from this one holds the same commits, but it
    // is just as disposable, so it proves nothing about the work surviving.
    test_git(
        repository.path(),
        &[
            "branch",
            "mj/fedcba9876543210fedcba9876543210",
            &worktree.branch,
        ],
    );

    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &worktree,
        BranchDisposition::DeleteIfMerged,
    )
    .unwrap();

    assert!(
        branch_exists(repository.path(), &worktree.branch),
        "only another session branch contains these commits, so archiving must keep it"
    );
}

#[test]
fn raw_checkout_inspection_uses_recorded_access_after_template_removal() {
    struct RecordedHost;
    impl CommandExecutor for RecordedHost {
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
            assert_eq!(command.program, "ssh");
            assert!(command.args.contains(&"builder@original.test".to_owned()));
            Ok(CommandOutput {
                status: 0,
                stdout: b"recorded-value\n".to_vec(),
                stderr: Vec::new(),
            })
        }
    }
    let template: TargetTemplate = serde_json::from_str(
        r#"{"kind":"ssh-bare","host":"original.test","user":"builder","permissions":"yolo","workspace_prefix":"workspaces"}"#
    ).unwrap();
    let mut session = checkpoint_test_session("raw-access");
    session.target_runtime = Some((&template).into());
    let position = raw_checkout_position(
        &session,
        &Config::default(),
        Path::new("/project"),
        &RecordedHost,
    )
    .unwrap();
    assert_eq!(position.head_commit, "recorded-value");
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn origin_seeded_clone_restores_and_retires_after_source_repository_deletion() {
    let temp = tempfile::tempdir().unwrap();
    let origin = temp.path().join("origin.git");
    std::fs::create_dir_all(&origin).unwrap();
    test_git(&origin, &["init", "--bare", "--initial-branch=main"]);

    let source = temp.path().join("source");
    let clone_out = Command::new("git")
        .args(["clone"])
        .arg(&origin)
        .arg(&source)
        .output()
        .unwrap();
    assert!(clone_out.status.success());
    test_git(&source, &["config", "user.name", "Test"]);
    test_git(&source, &["config", "user.email", "test@example.com"]);
    std::fs::write(source.join("README.md"), "base\n").unwrap();
    test_git(&source, &["add", "README.md"]);
    test_git(&source, &["commit", "-m", "initial"]);
    test_git(&source, &["push", "-u", "origin", "main"]);
    let base_commit = test_git(&source, &["rev-parse", "HEAD"]);

    let worktree_root = temp.path().join("clones").join("sess-origin-seed");
    let worktree = ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: source.clone(),
        source_repository: source.clone(),
        worktree_root: worktree_root.clone(),
        branch: "main".into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some(base_commit),
    };
    create_managed_worktree(
        &ProcessExecutor,
        &worktree,
        None,
        PrimaryCheckoutRequirement::Any,
    )
    .unwrap();

    // Create an unpushed branch, stash, staged edit, and unstaged edit in the managed clone.
    test_git(&worktree_root, &["config", "user.name", "Test"]);
    test_git(
        &worktree_root,
        &["config", "user.email", "test@example.com"],
    );
    test_git(&worktree_root, &["checkout", "-b", "feature/origin-seed"]);
    std::fs::write(worktree_root.join("feature.txt"), "committed\n").unwrap();
    test_git(&worktree_root, &["add", "feature.txt"]);
    test_git(&worktree_root, &["commit", "-m", "unpushed commit"]);
    std::fs::write(worktree_root.join("README.md"), "stashed\n").unwrap();
    test_git(&worktree_root, &["stash", "push", "-m", "saved stash"]);
    std::fs::write(worktree_root.join("feature.txt"), "staged\n").unwrap();
    test_git(&worktree_root, &["add", "feature.txt"]);
    std::fs::write(worktree_root.join("README.md"), "unstaged\n").unwrap();

    // Capture an OriginDelta archive from the managed clone.
    let origin_url = origin.to_string_lossy().into_owned();
    let snapshot = mj_checkpoint::snapshot::capture_session_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &[mj_checkpoint::snapshot::RepositoryInput {
            id: "project".into(),
            checkout: worktree_root.clone(),
            ownership: mj_checkpoint::snapshot::CheckoutOwnership::Managed,
            origin_override: Some(origin_url.clone()),
            pack_path: temp.path().join("origin-seed.pack"),
            exclusions: mj_checkpoint::snapshot::ExclusionSource::Origin,
            keep_dir: None,
        }],
        &mj_checkpoint::snapshot::SessionCaptureConsent::default(),
    )
    .unwrap()
    .repositories
    .remove("project")
    .unwrap();
    let archive_path = temp.path().join("origin-seed.hel.zip");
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
    mj_checkpoint::archive::write_archive_hashed(
        &archive_path,
        &mj_checkpoint::archive::ArchiveInput {
            session: mj_core::archive::SessionManifest {
                id: "sess-origin-seed".into(),
                title: "Origin Seed".into(),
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
                id: "project".into(),
                primary_repository: "project".into(),
            },
            canonical_session: canonical,
            native_artifacts: Vec::new(),
            repositories: vec![mj_checkpoint::archive::RepositorySnapshot {
                metadata: mj_checkpoint::archive::RepositoryMetadata {
                    id: "project".into(),
                    relative_destination: PathBuf::from("project"),
                    checkout_subdirectory: None,
                    origin: origin_url,
                    push_urls: Vec::new(),
                    remote_workspace: false,
                    plain_directory: false,
                    base_commit: String::new(),
                    head_commit: snapshot.head.commit().to_owned(),
                    branch: Some("refs/heads/feature/origin-seed".into()),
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
    let verified = mj_checkpoint::archive::verify_archive_streaming(&archive_path).unwrap();

    // First prove that when source_repository still exists but worktree.base_commit
    // is no longer reachable there, OriginDelta restore still succeeds without
    // requiring the legacy launch commit.
    std::fs::remove_dir_all(&worktree_root).unwrap();
    let mut worktree_missing_base = worktree.clone();
    worktree_missing_base.base_commit = Some("0000000000000000000000000000000000000001".into());
    restore_managed_clone_origin_delta(
        &ProcessExecutor,
        &worktree_missing_base,
        &archive_path,
        &verified.manifest,
    )
    .unwrap();
    assert_eq!(
        test_git(&worktree_root, &["symbolic-ref", "--short", "HEAD"]),
        "feature/origin-seed"
    );
    assert_eq!(
        std::fs::read_to_string(worktree_root.join("feature.txt")).unwrap(),
        "staged\n"
    );
    test_git(&worktree_root, &["fsck", "--full"]);

    // Retire the clone and completely delete the source repository!
    std::fs::remove_dir_all(&worktree_root).unwrap();
    std::fs::remove_dir_all(&source).unwrap();
    assert!(!source.exists());

    // Restore must seed directly from origin_url and recover all state.
    restore_managed_clone_origin_delta(
        &ProcessExecutor,
        &worktree,
        &archive_path,
        &verified.manifest,
    )
    .unwrap();
    assert_eq!(
        test_git(&worktree_root, &["symbolic-ref", "--short", "HEAD"]),
        "feature/origin-seed"
    );
    assert_eq!(
        std::fs::read_to_string(worktree_root.join("feature.txt")).unwrap(),
        "staged\n"
    );
    assert_eq!(
        std::fs::read_to_string(worktree_root.join("README.md")).unwrap(),
        "unstaged\n"
    );
    assert!(
        test_git(&worktree_root, &["stash", "list"]).contains("saved stash"),
        "stash should be restored"
    );
    test_git(&worktree_root, &["fsck", "--full"]);

    // Verify SSH managed clone origin-delta resume seeds the empty clone via
    // the remote executor and delegates snapshot unpacking to target-side
    // `restore_repositories` (rather than refusing non-local targets).
    struct LocalSshShimExecutor;
    impl CommandExecutor for LocalSshShimExecutor {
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
            assert_eq!(command.program, "ssh", "expected ssh command: {command:?}");
            let script = command
                .args
                .last()
                .expect("ssh command carries remote shell script");
            let output = std::process::Command::new("/bin/sh")
                .arg("-c")
                .arg(script)
                .output()
                .expect("run local sh for ssh shim");
            Ok(CommandOutput {
                status: output.status.code().unwrap_or(1),
                stdout: output.stdout,
                stderr: output.stderr,
            })
        }
        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            _input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }
    }
    let ssh_clone_root = temp.path().join("ssh-clone-root");
    let ssh_worktree = ManagedWorktree {
        worktree_root: ssh_clone_root.clone(),
        target: ManagedWorktreeTarget::Ssh {
            destination: "remote-box".into(),
            ssh_args: Vec::new(),
        },
        ..worktree.clone()
    };
    let ssh_outcome = restore_managed_clone_origin_delta(
        &LocalSshShimExecutor,
        &ssh_worktree,
        &archive_path,
        &verified.manifest,
    )
    .unwrap();
    assert!(matches!(
        ssh_outcome,
        ManagedCloneRestoreOutcome::SeededForRemoteRestore
    ));
    assert!(ssh_clone_root.join(".git").exists());
    let ssh_restore_spec = mj_checkpoint::checkpoint::CheckpointRestoreSpec {
        archive_path: archive_path.clone(),
        workspace_root: ssh_clone_root.parent().unwrap().to_path_buf(),
        report_root: None,
        relay_root: temp.path().join("ssh-relay-root"),
        harness_home: temp.path().join("ssh-harness-home"),
        restore_repositories: true,
        restore_native: false,
        queue_policy: mj_checkpoint::checkpoint::QueueRestorePolicy::Discard,
        primary_repository_root: Some(ssh_clone_root.clone()),
    };
    std::fs::create_dir_all(&ssh_restore_spec.relay_root).unwrap();
    std::fs::create_dir_all(&ssh_restore_spec.harness_home).unwrap();
    mj_checkpoint::checkpoint::restore_checkpoint(
        &ssh_restore_spec,
        &mj_checkpoint::archive::SystemGit,
    )
    .unwrap();
    assert_eq!(
        test_git(&ssh_clone_root, &["symbolic-ref", "--short", "HEAD"]),
        "feature/origin-seed"
    );
    assert_eq!(
        std::fs::read_to_string(ssh_clone_root.join("feature.txt")).unwrap(),
        "staged\n"
    );
    assert_eq!(
        std::fs::read_to_string(ssh_clone_root.join("README.md")).unwrap(),
        "unstaged\n"
    );
    assert!(
        test_git(&ssh_clone_root, &["stash", "list"]).contains("saved stash"),
        "stash should be restored on SSH managed clone"
    );
    test_git(&ssh_clone_root, &["fsck", "--full"]);

    // Legacy checkpoints still require base_commit in source_repository before
    // deleting a managed clone, so retiring with LegacySourceCommit must refuse
    // and leave the clone intact when source_repository is absent.
    let origin_delta_checkpoint = mj_core::state::CheckpointMetadata {
        created_at: "2026-11-21T00:00:00Z".into(),
        archive_path: archive_path.clone(),
        sha256: verified.archive_sha256.clone(),
        event_frontier: 0,
    };
    assert_eq!(
        clone_retirement_prerequisite_for_checkpoint(&origin_delta_checkpoint),
        CloneRetirementPrerequisite::None
    );
    let legacy_checkpoint = mj_core::state::CheckpointMetadata {
        archive_path: temp.path().join("legacy-or-unreadable.hel.zip"),
        ..origin_delta_checkpoint.clone()
    };
    assert_eq!(
        clone_retirement_prerequisite_for_checkpoint(&legacy_checkpoint),
        CloneRetirementPrerequisite::LegacySourceCommit
    );
    let legacy_error = super::super::environment::retire_checkout_for_test(
        &ProcessExecutor,
        &worktree,
        CloneRetirementPrerequisite::LegacySourceCommit,
    )
    .unwrap_err();
    assert!(
        format!("{legacy_error:#}").contains("verify clone recovery prerequisite"),
        "expected legacy source prerequisite failure, got: {legacy_error:#}"
    );
    assert!(
        worktree_root.exists(),
        "failed legacy prerequisite check must leave the clone intact"
    );

    // Retiring after an OriginDelta checkpoint skips the source_repository
    // check and removes the managed clone even with source_repository absent.
    super::super::environment::retire_checkout_for_test(
        &ProcessExecutor,
        &worktree,
        clone_retirement_prerequisite_for_checkpoint(&origin_delta_checkpoint),
    )
    .unwrap();
    assert!(!worktree_root.exists());
}

// Hard-won: 90fc17a2b: managed clone removal left files in owner-read-only directories.
#[cfg(unix)]
#[test]
fn clone_retirement_removes_read_only_directories_without_following_symlinks() {
    use std::os::unix::fs::{PermissionsExt, symlink};

    let temp = tempfile::tempdir().unwrap();
    let clone = temp.path().join("managed clone");
    let read_only = clone.join("nested").join("read only");
    let outside = temp.path().join("outside");
    std::fs::create_dir_all(&read_only).unwrap();
    std::fs::create_dir(&outside).unwrap();
    std::fs::write(read_only.join("file"), "remove me").unwrap();
    std::fs::write(outside.join("file"), "keep me").unwrap();
    symlink(&outside, read_only.join("link")).unwrap();
    std::fs::set_permissions(&outside, std::fs::Permissions::from_mode(0o500)).unwrap();
    std::fs::set_permissions(&read_only, std::fs::Permissions::from_mode(0o500)).unwrap();
    let worktree = ManagedWorktree {
        source_repository: temp.path().join("source"),
        source_project_directory: temp.path().join("source"),
        worktree_root: clone.clone(),
        branch: "main".into(),
        base_commit: None,
        target: ManagedWorktreeTarget::Local,
        kind: ManagedCheckoutKind::Clone,
    };

    let retired = super::super::environment::retire_checkout_for_test(
        &ProcessExecutor,
        &worktree,
        CloneRetirementPrerequisite::None,
    );
    let outside_mode = std::fs::metadata(&outside).unwrap().permissions().mode();
    std::fs::set_permissions(&outside, std::fs::Permissions::from_mode(0o700)).unwrap();
    retired.unwrap();
    assert!(!clone.exists());
    assert_eq!(outside_mode & 0o777, 0o500);
    assert_eq!(
        std::fs::read_to_string(outside.join("file")).unwrap(),
        "keep me"
    );
}

#[test]
fn scoped_linked_worktree_removal_preserves_siblings_and_locked_registrations() {
    let temp = tempfile::tempdir().unwrap();
    let source = temp.path().join("source");
    std::fs::create_dir_all(&source).unwrap();
    test_git(&source, &["init", "-b", "main"]);
    test_git(&source, &["config", "user.name", "Test"]);
    test_git(&source, &["config", "user.email", "test@example.com"]);
    std::fs::write(source.join("README.md"), "base\n").unwrap();
    test_git(&source, &["add", "README.md"]);
    test_git(&source, &["commit", "-m", "initial"]);

    let worktrees_admin = source.join(".git/worktrees");

    // Create a prunable (missing-checkout) sibling and a locked missing-checkout sibling.
    let prunable_sibling = temp.path().join("sibling-prunable");
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            "sibling-prunable",
            prunable_sibling.to_str().unwrap(),
        ],
    );
    let prunable_admin = worktrees_admin.join("sibling-prunable");
    assert!(prunable_admin.is_dir());
    std::fs::remove_dir_all(&prunable_sibling).unwrap();

    let locked_sibling = temp.path().join("sibling-locked");
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            "sibling-locked",
            locked_sibling.to_str().unwrap(),
        ],
    );
    test_git(
        &source,
        &["worktree", "lock", locked_sibling.to_str().unwrap()],
    );
    let locked_sibling_admin = worktrees_admin.join("sibling-locked");
    assert!(locked_sibling_admin.is_dir());
    std::fs::remove_dir_all(&locked_sibling).unwrap();

    let make_worktree = |name: &str, branch: &str| ManagedWorktree {
        kind: ManagedCheckoutKind::Worktree,
        source_project_directory: source.clone(),
        source_repository: source.clone(),
        worktree_root: source.join(".mj/worktrees").join(name),
        branch: branch.into(),
        target: ManagedWorktreeTarget::Local,
        base_commit: None,
    };

    // Case 1: present checkout is removed without pruning siblings.
    let present = make_worktree("sess-present", "mj/sess-present");
    std::fs::create_dir_all(present.worktree_root.parent().unwrap()).unwrap();
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            &present.branch,
            present.worktree_root.to_str().unwrap(),
        ],
    );
    assert!(worktrees_admin.join("sess-present").is_dir());
    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &present,
        BranchDisposition::Keep,
    )
    .unwrap();
    assert!(!present.worktree_root.exists());
    assert!(!worktrees_admin.join("sess-present").exists());
    assert!(
        prunable_admin.is_dir(),
        "prunable sibling admin dir must not be pruned"
    );
    assert!(
        locked_sibling_admin.is_dir(),
        "locked sibling admin dir must not be pruned"
    );

    // Case 2: already-missing unlocked checkout removes only its own admin dir.
    let missing = make_worktree("sess-missing", "mj/sess-missing");
    std::fs::create_dir_all(missing.worktree_root.parent().unwrap()).unwrap();
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            &missing.branch,
            missing.worktree_root.to_str().unwrap(),
        ],
    );
    assert!(worktrees_admin.join("sess-missing").is_dir());
    std::fs::remove_dir_all(&missing.worktree_root).unwrap();
    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &missing,
        BranchDisposition::Keep,
    )
    .unwrap();
    assert!(!worktrees_admin.join("sess-missing").exists());
    assert!(
        prunable_admin.is_dir(),
        "prunable sibling admin dir must survive missing-checkout cleanup"
    );
    assert!(
        locked_sibling_admin.is_dir(),
        "locked sibling admin dir must survive missing-checkout cleanup"
    );

    // Case 3: already-missing LOCKED checkout preserves its admin dir.
    let missing_locked = make_worktree("sess-locked", "mj/sess-locked");
    std::fs::create_dir_all(missing_locked.worktree_root.parent().unwrap()).unwrap();
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            &missing_locked.branch,
            missing_locked.worktree_root.to_str().unwrap(),
        ],
    );
    test_git(
        &source,
        &[
            "worktree",
            "lock",
            missing_locked.worktree_root.to_str().unwrap(),
        ],
    );
    std::fs::remove_dir_all(&missing_locked.worktree_root).unwrap();
    super::super::environment::cleanup_unstarted_checkout(
        &ProcessExecutor,
        &missing_locked,
        BranchDisposition::Keep,
    )
    .unwrap();
    assert!(
        worktrees_admin.join("sess-locked").is_dir(),
        "locked missing worktree admin dir must be preserved"
    );
    assert!(prunable_admin.is_dir());
    assert!(locked_sibling_admin.is_dir());
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn legacy_linked_worktree_origin_delta_capture_and_restore_as_clone() {
    use mj_checkpoint::archive::SystemGit;
    use mj_checkpoint::checkpoint::managed_clone_snapshot_input;
    use mj_checkpoint::snapshot::{SessionCaptureConsent, capture_session_snapshot};

    for with_origin in [true, false] {
        let temp = tempfile::tempdir().unwrap();
        let source = temp.path().join("source");
        std::fs::create_dir_all(&source).unwrap();
        test_git(&source, &["init", "-b", "main"]);
        test_git(&source, &["config", "user.name", "Test"]);
        test_git(&source, &["config", "user.email", "test@example.com"]);
        std::fs::write(source.join("README.md"), "base\n").unwrap();
        test_git(&source, &["add", "README.md"]);
        test_git(&source, &["commit", "-m", "initial"]);

        if with_origin {
            let origin = temp.path().join("origin.git");
            test_git(
                temp.path(),
                &[
                    "clone",
                    "--bare",
                    source.to_str().unwrap(),
                    origin.to_str().unwrap(),
                ],
            );
            test_git(
                &source,
                &["remote", "add", "origin", origin.to_str().unwrap()],
            );
            test_git(&source, &["fetch", "origin"]);
        }

        // Create an unrelated branch and a repo-global stash in the source repo.
        test_git(&source, &["branch", "unrelated-source-branch"]);
        std::fs::write(source.join("README.md"), "stashed in source\n").unwrap();
        test_git(&source, &["stash", "push", "-m", "source global stash"]);

        // Create a legacy linked worktree for the session.
        let session_id = "0123456789abcdef0123456789abcdef";
        let worktree_root = source.join(".mj/worktrees").join(session_id);
        std::fs::create_dir_all(worktree_root.parent().unwrap()).unwrap();
        test_git(
            &source,
            &[
                "worktree",
                "add",
                "-b",
                &format!("mj/{session_id}"),
                worktree_root.to_str().unwrap(),
            ],
        );
        std::fs::write(worktree_root.join("session.txt"), "committed\n").unwrap();
        test_git(&worktree_root, &["add", "session.txt"]);
        test_git(&worktree_root, &["commit", "-m", "session commit"]);
        std::fs::write(worktree_root.join("README.md"), "unstaged edit\n").unwrap();

        let legacy_worktree = ManagedWorktree {
            kind: ManagedCheckoutKind::Worktree,
            source_project_directory: source.clone(),
            source_repository: source.clone(),
            worktree_root: worktree_root.clone(),
            branch: format!("mj/{session_id}"),
            target: ManagedWorktreeTarget::Local,
            base_commit: None,
        };
        assert!(legacy_worktree.uses_origin_delta_suspend());

        let origin_override =
            super::super::lifecycle::origin_delta::managed_origin_override(&legacy_worktree);
        if with_origin {
            assert!(origin_override.is_none());
        } else {
            assert_eq!(
                origin_override.as_deref(),
                Some(source.to_string_lossy().as_ref())
            );
        }

        // Capture OriginDelta from the linked worktree.
        let pack_path = temp.path().join("workspace.pack");
        let input = managed_clone_snapshot_input(
            "workspace",
            &worktree_root,
            None,
            pack_path,
            origin_override,
        )
        .unwrap();
        let mut snapshot =
            capture_session_snapshot(&SystemGit, &[input], &SessionCaptureConsent::default())
                .unwrap()
                .repositories
                .remove("workspace")
                .unwrap();
        let origin_url = snapshot.origin_url.clone().unwrap();

        let archive_path = temp.path().join("worktree-origin-delta.hel.zip");
        let canonical = mj_core::archive::CanonicalSessionSnapshot {
            uncertain_steering: None,
            pending_prompt_context: None,
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            native_use_evidence: None,
            event_frontier: 0,
            event_frontier_digest: "0".repeat(64),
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
        mj_checkpoint::archive::write_archive_atomic(
            &archive_path,
            &mj_checkpoint::archive::ArchiveInput {
                session: mj_core::archive::SessionManifest {
                    id: session_id.into(),
                    title: "worktree origin-delta".into(),
                    harness_kind: mj_core::config::HarnessKind::Codex,
                    profile_id: "codex".into(),
                    native_session_id: String::new(),
                    created_at: "2026-11-21T00:00:00Z".into(),
                    checkpointed_at: "2026-11-21T00:00:00Z".into(),
                    hel_version: String::new(),
                    relay_version: String::new(),
                    adapter_version: String::new(),
                },
                target: mj_core::archive::TargetManifest {
                    template_id: "local-bare".into(),
                    target_kind: "local-bare".into(),
                    details: Default::default(),
                },
                bundle: mj_core::archive::BundleManifest {
                    id: "workspace".into(),
                    primary_repository: "workspace".into(),
                },
                canonical_session: canonical,
                native_artifacts: Vec::new(),
                repositories: vec![mj_checkpoint::archive::RepositorySnapshot {
                    metadata: mj_checkpoint::archive::RepositoryMetadata {
                        id: "workspace".into(),
                        relative_destination: PathBuf::from("workspace"),
                        checkout_subdirectory: None,
                        origin: origin_url,
                        push_urls: Vec::new(),
                        remote_workspace: false,
                        plain_directory: false,
                        base_commit: String::new(),
                        head_commit: snapshot.head.commit().to_owned(),
                        branch: Some(format!("mj/{session_id}")),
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
                }],
            },
        )
        .unwrap();
        assert!(
            mj_checkpoint::archive::checkpoint_archive_uses_origin_delta(&archive_path).unwrap()
        );

        // Retire the linked worktree via scoped removal.
        super::super::environment::cleanup_unstarted_checkout(
            &ProcessExecutor,
            &legacy_worktree,
            BranchDisposition::Keep,
        )
        .unwrap();
        assert!(!worktree_root.exists());

        // Even if the retained session branch is subsequently deleted and
        // pruned from the source repository, the OriginDelta pack must carry
        // the session's commits independently so restore still recovers them.
        test_git(&source, &["branch", "-D", &format!("mj/{session_id}")]);
        test_git(&source, &["reflog", "expire", "--expire=now", "--all"]);
        test_git(&source, &["gc", "--prune=now"]);

        // Restore into a fresh ManagedCheckoutKind::Clone (matching in-place resume upgrade).
        let upgraded_clone = ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            worktree_root: source.join(".mj/clones").join(session_id),
            base_commit: None,
            ..legacy_worktree
        };
        let manifest = mj_checkpoint::archive::read_checkpoint_manifest(&archive_path).unwrap();
        restore_managed_clone_origin_delta(
            &ProcessExecutor,
            &upgraded_clone,
            &archive_path,
            &manifest,
        )
        .unwrap();

        assert_eq!(
            test_git(&upgraded_clone.worktree_root, &["branch", "--show-current"]),
            format!("mj/{session_id}")
        );
        assert_eq!(
            std::fs::read_to_string(upgraded_clone.worktree_root.join("session.txt")).unwrap(),
            "committed\n"
        );
        assert_eq!(
            std::fs::read_to_string(upgraded_clone.worktree_root.join("README.md")).unwrap(),
            "unstaged edit\n"
        );
        assert!(
            test_git(&upgraded_clone.worktree_root, &["stash", "list"]).is_empty(),
            "repo-global stash from source must not be captured from a linked worktree"
        );
        let branches = test_git(
            &upgraded_clone.worktree_root,
            &["for-each-ref", "--format=%(refname:short)", "refs/heads"],
        );
        assert!(
            !branches.contains("unrelated-source-branch"),
            "unrelated source branches must not be captured from a linked worktree: {branches}"
        );
    }
}

#[test]
fn plan_workspace_to_raw_origin_delta_skips_source_origin_refresh_and_launch_branch() {
    let temp = tempfile::tempdir().unwrap();
    let source = temp.path().join("source");
    std::fs::create_dir_all(&source).unwrap();
    test_git(&source, &["init", "-b", "main"]);
    test_git(&source, &["config", "user.name", "Test"]);
    test_git(&source, &["config", "user.email", "test@example.com"]);
    std::fs::write(source.join("README.md"), "base\n").unwrap();
    test_git(&source, &["add", "README.md"]);
    test_git(&source, &["commit", "-m", "initial"]);
    // Point origin at an unreachable local path so refresh_source_origin would fail if called.
    test_git(
        &source,
        &[
            "remote",
            "add",
            "origin",
            temp.path().join("missing-origin.git").to_str().unwrap(),
        ],
    );

    let session_id = "0123456789abcdef0123456789abcdef";
    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    session.bundle_id = "project".into();
    session.launch_branch = Some("deleted-launch-branch".into());
    let mut config = resume_compatibility_config();
    config
        .bundles
        .insert("project".into(), local_bundle(&source));
    let controller = Controller {
        config,
        state: State {
            sessions: [(session_id.into(), session.clone())].into_iter().collect(),
            ..State::default()
        },
    };

    let planned = controller
        .plan_workspace_to_raw(&session, "local-bare", true, &ProcessExecutor)
        .unwrap();
    assert!(!planned.reuse_existing_branch);
    assert_eq!(planned.worktree.kind, ManagedCheckoutKind::Clone);
    assert_eq!(
        planned.worktree.worktree_root,
        source.join(".mj/clones").join(&session.id)
    );
    assert_eq!(planned.worktree.branch, format!("mj/{}", session.id));
    assert_eq!(planned.worktree.base_commit, None);
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn legacy_worktree_archive_resumes_onto_fresh_managed_clone_fetching_missing_base_and_detaching_on_branch_collision()
 {
    let temp = tempfile::tempdir().unwrap();
    let origin = temp.path().join("origin.git");
    let source = temp.path().join("source");
    let status = Command::new("git")
        .args(["init", "--bare", "-b", "main", &origin.to_string_lossy()])
        .status()
        .unwrap();
    assert!(status.success());

    let status = Command::new("git")
        .args([
            "clone",
            &origin.to_string_lossy(),
            &source.to_string_lossy(),
        ])
        .status()
        .unwrap();
    assert!(status.success());
    test_git(&source, &["config", "user.name", "Test"]);
    test_git(&source, &["config", "user.email", "test@example.com"]);
    std::fs::write(source.join("file.txt"), "base\n").unwrap();
    test_git(&source, &["add", "file.txt"]);
    test_git(&source, &["commit", "-m", "initial"]);
    let origin_main = test_git(&source, &["rev-parse", "HEAD"]);
    test_git(&source, &["push", "-u", "origin", "HEAD:main"]);

    // Create a local-only base commit in source_repository that is NOT on origin.
    std::fs::write(source.join("local-base.txt"), "local base\n").unwrap();
    test_git(&source, &["add", "local-base.txt"]);
    test_git(&source, &["commit", "-m", "local-only base"]);
    let local_base = test_git(&source, &["rev-parse", "HEAD"]);

    // Simulate a legacy linked worktree checked out on branch `main` at a commit
    // built on top of `local_base`, with staged, unstaged, and untracked work.
    let legacy_wt = source.join(".mj/worktrees/legacy-sess");
    std::fs::create_dir_all(legacy_wt.parent().unwrap()).unwrap();
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            "mj/legacy-sess",
            &legacy_wt.to_string_lossy(),
            &local_base,
        ],
    );
    std::fs::write(legacy_wt.join("session.txt"), "session commit\n").unwrap();
    test_git(&legacy_wt, &["add", "session.txt"]);
    test_git(&legacy_wt, &["commit", "-m", "session work"]);
    let session_head = test_git(&legacy_wt, &["rev-parse", "HEAD"]);
    std::fs::write(legacy_wt.join("staged.txt"), "staged\n").unwrap();
    test_git(&legacy_wt, &["add", "staged.txt"]);
    std::fs::write(legacy_wt.join("session.txt"), "unstaged edit\n").unwrap();
    std::fs::write(legacy_wt.join("untracked.txt"), "untracked\n").unwrap();

    // Capture a legacy DeltaFrom snapshot whose saved branch is `main`
    // (which already exists on origin at a different commit -> collision!).
    let mut snapshot = mj_checkpoint::archive::collect_git_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &legacy_wt,
        &mj_checkpoint::archive::GitCollectionSpec {
            id: "repo".into(),
            relative_destination: "repo".into(),
            history: mj_checkpoint::archive::GitHistoryMode::DeltaFrom(local_base.clone()),
            origin_override: None,
        },
    )
    .unwrap();
    snapshot.metadata.branch = Some("main".into());
    snapshot.metadata.base_commit = local_base.clone();
    snapshot
        .metadata
        .saved_refs
        .insert("refs/heads/main".into(), session_head.clone());

    let archive_path = temp.path().join("legacy-worktree.hel.zip");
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
    let mut archive_input = mj_checkpoint::archive::ArchiveInput {
        session: mj_core::archive::SessionManifest {
            id: "legacy-sess".into(),
            title: "Legacy".into(),
            harness_kind: mj_core::config::HarnessKind::Claude,
            profile_id: "default".into(),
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
    };
    mj_checkpoint::archive::write_archive_atomic(&archive_path, &archive_input).unwrap();
    let verified = mj_checkpoint::archive::read_archive_verified(&archive_path).unwrap();

    // Upgrade the legacy Worktree record to a fresh Clone under .mj/clones/<id>.
    let legacy_record = ManagedWorktree {
        source_repository: source.clone(),
        worktree_root: legacy_wt.clone(),
        branch: "mj/legacy-sess".into(),
        base_commit: Some(local_base.clone()),
        source_project_directory: source.clone(),
        kind: ManagedCheckoutKind::Worktree,
        target: ManagedWorktreeTarget::Local,
    };
    let upgraded_clone = upgrade_legacy_worktree_to_clone(&legacy_record, "legacy-sess");
    assert_eq!(upgraded_clone.kind, ManagedCheckoutKind::Clone);
    assert_eq!(
        upgraded_clone.worktree_root,
        source.join(".mj/clones/legacy-sess")
    );
    assert_eq!(
        upgraded_clone.checkout_directory(),
        Some(source.join(".mj/clones/legacy-sess"))
    );

    let notices = restore_legacy_worktree_as_managed_clone(
        &ProcessExecutor,
        &upgraded_clone,
        &archive_path,
        &verified.manifest,
        None,
    )
    .unwrap();

    // Fresh independent clone (not a linked worktree: .git is a directory).
    assert!(upgraded_clone.worktree_root.join(".git").is_dir());
    assert_eq!(
        test_git(&upgraded_clone.worktree_root, &["rev-parse", "HEAD"]),
        session_head
    );
    // Detached HEAD on branch collision with a clear resume notice, and the
    // clone's existing `main` branch must NOT be overwritten by saved_refs.
    assert_eq!(
        test_git(&upgraded_clone.worktree_root, &["branch", "--show-current"]),
        ""
    );
    assert_eq!(
        test_git(
            &upgraded_clone.worktree_root,
            &["rev-parse", "refs/heads/main"]
        ),
        origin_main
    );
    assert!(
        notices
            .iter()
            .any(|notice| notice.contains("detached HEAD") && notice.contains("main")),
        "expected detached-HEAD branch collision notice, got: {notices:?}"
    );
    // Staged, unstaged, and untracked files all survived.
    assert_eq!(
        test_git(
            &upgraded_clone.worktree_root,
            &["diff", "--cached", "--name-only"]
        ),
        "staged.txt"
    );
    assert_eq!(
        std::fs::read_to_string(upgraded_clone.worktree_root.join("session.txt")).unwrap(),
        "unstaged edit\n"
    );
    assert_eq!(
        std::fs::read_to_string(upgraded_clone.worktree_root.join("untracked.txt")).unwrap(),
        "untracked\n"
    );

    // Also test empty-origin legacy worktree archive (clones source_repository).
    archive_input.repositories[0].metadata.origin.clear();
    archive_input.repositories[0].metadata.branch = Some("mj/legacy-sess-2".into());
    let originless_archive = temp.path().join("legacy-originless.hel.zip");
    mj_checkpoint::archive::write_archive_atomic(&originless_archive, &archive_input).unwrap();
    let verified_originless =
        mj_checkpoint::archive::read_archive_verified(&originless_archive).unwrap();
    let upgraded_originless = upgrade_legacy_worktree_to_clone(&legacy_record, "legacy-sess-2");
    let notices_originless = restore_legacy_worktree_as_managed_clone(
        &ProcessExecutor,
        &upgraded_originless,
        &originless_archive,
        &verified_originless.manifest,
        None,
    )
    .unwrap();
    assert!(notices_originless.is_empty());
    assert!(upgraded_originless.worktree_root.join(".git").is_dir());
    assert_eq!(
        test_git(&upgraded_originless.worktree_root, &["rev-parse", "HEAD"]),
        session_head
    );
    assert_eq!(
        test_git(
            &upgraded_originless.worktree_root,
            &["branch", "--show-current"]
        ),
        "mj/legacy-sess-2"
    );

    // Cross-target refusal when origin is empty / non-network: exact ExecPlan message.
    let session = raw_session_on("local-bare", &legacy_wt.to_string_lossy());
    let err = super::super::resume::ensure_legacy_worktree_cross_target_base_on_origin(
        &session,
        &legacy_record,
        &originless_archive,
        &verified_originless.manifest,
        &ProcessExecutor,
        None,
    )
    .unwrap_err();
    let expected = format!(
        "this older session's starting commit exists only in {} on {}; resume it there, push, then move it",
        source.display(),
        session.target_template_id
    );
    assert!(
        format!("{err:#}").contains(&expected),
        "expected refusal '{expected}', got: {err:#}"
    );
}

#[test]
fn legacy_clone_restore_repairs_nested_linked_worktree_after_publish_and_preserves_untracked() {
    let temp = tempfile::tempdir().unwrap();
    let origin = temp.path().join("origin.git");
    let source = temp.path().join("source");
    let status = Command::new("git")
        .args(["init", "--bare", "-b", "main", &origin.to_string_lossy()])
        .status()
        .unwrap();
    assert!(status.success());

    let status = Command::new("git")
        .args([
            "clone",
            &origin.to_string_lossy(),
            &source.to_string_lossy(),
        ])
        .status()
        .unwrap();
    assert!(status.success());
    test_git(&source, &["config", "user.name", "Test"]);
    test_git(&source, &["config", "user.email", "test@example.com"]);
    std::fs::write(source.join("file.txt"), "base\n").unwrap();
    test_git(&source, &["add", "file.txt"]);
    test_git(&source, &["commit", "-m", "initial"]);
    test_git(&source, &["push", "-u", "origin", "HEAD:main"]);
    let base = test_git(&source, &["rev-parse", "HEAD"]);

    // Add a nested linked worktree inside `source` and an untracked file.
    let nested_src = source.join(".nested/lane");
    std::fs::create_dir_all(nested_src.parent().unwrap()).unwrap();
    test_git(
        &source,
        &[
            "worktree",
            "add",
            "-b",
            "nested-lane",
            &nested_src.to_string_lossy(),
            &base,
        ],
    );
    std::fs::write(nested_src.join("lane.txt"), "lane work\n").unwrap();
    std::fs::write(source.join("kept-untracked.txt"), "precious\n").unwrap();

    let snapshot = mj_checkpoint::archive::collect_git_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &source,
        &mj_checkpoint::archive::GitCollectionSpec {
            id: "repo".into(),
            relative_destination: "repo".into(),
            history: mj_checkpoint::archive::GitHistoryMode::CloneFrom(base.clone()),
            origin_override: None,
        },
    )
    .unwrap();
    assert_eq!(snapshot.linked_worktrees.len(), 1);

    let archive_path = temp.path().join("legacy-nested.hel.zip");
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
    let archive_input = mj_checkpoint::archive::ArchiveInput {
        session: mj_core::archive::SessionManifest {
            id: "nested-sess".into(),
            title: "Nested".into(),
            harness_kind: mj_core::config::HarnessKind::Claude,
            profile_id: "default".into(),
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
    };
    mj_checkpoint::archive::write_archive_atomic(&archive_path, &archive_input).unwrap();
    let verified = mj_checkpoint::archive::read_archive_verified(&archive_path).unwrap();

    let restored_root = temp.path().join("restored/.mj/clones/nested-sess");
    let clone_record = ManagedWorktree {
        source_repository: source.clone(),
        worktree_root: restored_root.clone(),
        branch: "main".into(),
        base_commit: Some(base),
        source_project_directory: source.clone(),
        kind: ManagedCheckoutKind::Clone,
        target: ManagedWorktreeTarget::Local,
    };
    restore_legacy_worktree_as_managed_clone(
        &ProcessExecutor,
        &clone_record,
        &archive_path,
        &verified.manifest,
        None,
    )
    .unwrap();

    // The nested linked worktree must be repaired to point at `restored_root`,
    // not the deleted `.provisioning` staging directory.
    let restored_nested = restored_root.join(".nested/lane");
    let toplevel = test_git(&restored_nested, &["rev-parse", "--show-toplevel"]);
    assert_eq!(
        std::fs::canonicalize(toplevel).unwrap(),
        std::fs::canonicalize(&restored_nested).unwrap()
    );
    let status_out = test_git(&restored_nested, &["status", "--short"]);
    assert!(
        status_out.contains("lane.txt"),
        "expected nested worktree status to work and list lane.txt, got: {status_out:?}"
    );
    // Archived untracked file is preserved.
    assert_eq!(
        std::fs::read_to_string(restored_root.join("kept-untracked.txt")).unwrap(),
        "precious\n"
    );
}

#[test]
fn legacy_raw_conversion_packs_against_selected_non_origin_remote() {
    let temp = tempfile::tempdir().unwrap();
    let origin = temp.path().join("origin.git");
    let upstream = temp.path().join("upstream.git");
    let checkout = temp.path().join("checkout");

    assert!(
        Command::new("git")
            .args(["init", "--bare", "-b", "main", &origin.to_string_lossy()])
            .status()
            .unwrap()
            .success()
    );
    assert!(
        Command::new("git")
            .args(["init", "--bare", "-b", "main", &upstream.to_string_lossy()])
            .status()
            .unwrap()
            .success()
    );
    assert!(
        Command::new("git")
            .args([
                "clone",
                "-c",
                "core.autocrlf=false",
                &origin.to_string_lossy(),
                &checkout.to_string_lossy()
            ])
            .status()
            .unwrap()
            .success()
    );
    test_git(&checkout, &["config", "user.name", "Test"]);
    test_git(&checkout, &["config", "user.email", "test@example.com"]);
    std::fs::write(checkout.join("base.txt"), "base\n").unwrap();
    test_git(&checkout, &["add", "base.txt"]);
    test_git(&checkout, &["commit", "-m", "base"]);
    test_git(&checkout, &["push", "-u", "origin", "HEAD:main"]);
    test_git(
        &checkout,
        &["remote", "add", "upstream", &upstream.to_string_lossy()],
    );
    test_git(&checkout, &["push", "upstream", "HEAD:main"]);

    // Advance HEAD and push ONLY to `origin`, NOT to `upstream`.
    std::fs::write(checkout.join("origin-only.txt"), "only on origin\n").unwrap();
    test_git(&checkout, &["add", "origin-only.txt"]);
    test_git(&checkout, &["commit", "-m", "origin-only commit"]);
    let head = test_git(&checkout, &["rev-parse", "HEAD"]);
    test_git(&checkout, &["push", "origin", "HEAD:main"]);

    let source = mj_core::remote_git::NetworkGitSource {
        fetch_url: upstream.to_string_lossy().into_owned(),
        push_urls: vec![upstream.to_string_lossy().into_owned()],
    };
    let captured = capture_legacy_raw_checkout_snapshot(
        &checkout,
        "workspace",
        &source,
        Path::new("workspace"),
        &mj_checkpoint::archive::SystemGit,
    )
    .unwrap();

    // Restore into a fresh clone of `upstream` (which does NOT have `origin-only commit`).
    let restored = temp.path().join("restored");
    assert!(
        Command::new("git")
            .args([
                "clone",
                "-c",
                "core.autocrlf=false",
                &upstream.to_string_lossy(),
                &restored.to_string_lossy()
            ])
            .status()
            .unwrap()
            .success()
    );
    let snapshot = mj_checkpoint::snapshot::WorkspaceSnapshot {
        metadata: *captured
            .repository
            .metadata
            .origin_delta
            .clone()
            .expect("origin_delta metadata"),
        pack: captured.repository.origin_delta_pack.clone(),
    };
    mj_checkpoint::snapshot::restore_workspace_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &snapshot,
        &restored,
    )
    .unwrap();

    assert_eq!(test_git(&restored, &["rev-parse", "HEAD"]), head);
    assert_eq!(
        std::fs::read_to_string(restored.join("origin-only.txt")).unwrap(),
        "only on origin\n"
    );
}

#[test]
fn history_only_archive_preserves_conversation_and_restores_fresh_clone_despite_blockers() {
    const TEST: &str =
        "history_only_archive_preserves_conversation_and_restores_fresh_clone_despite_blockers";
    const CHILD: &str = "MJ_TEST_HISTORY_ONLY_FRESH_CLONE";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), TEST))
            .isolated_store(directory.path())
            .env(CHILD, "1")
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();

    let temp = tempfile::tempdir().unwrap();
    let origin = temp.path().join("origin.git");
    std::fs::create_dir_all(&origin).unwrap();
    test_git(&origin, &["init", "--bare", "--initial-branch=main"]);

    let source = temp.path().join("source");
    let clone_out = Command::new("git")
        .args(["clone"])
        .arg(&origin)
        .arg(&source)
        .output()
        .unwrap();
    assert!(clone_out.status.success());
    test_git(&source, &["config", "user.name", "Test"]);
    test_git(&source, &["config", "user.email", "test@example.com"]);
    // Keep the fixture's committed and checked-out bytes identical on every host.
    std::fs::write(source.join(".gitattributes"), "README.md text eol=lf\n").unwrap();
    std::fs::write(source.join("README.md"), "base\n").unwrap();
    test_git(&source, &["add", ".gitattributes", "README.md"]);
    test_git(&source, &["commit", "-m", "initial"]);
    test_git(&source, &["push", "-u", "origin", "main"]);
    let base_commit = test_git(&source, &["rev-parse", "HEAD"]);

    let session_id = "0123456789abcdef0123456789abcdef";
    let worktree_root = source.join(".mj").join("clones").join(session_id);
    let worktree = ManagedWorktree {
        kind: ManagedCheckoutKind::Clone,
        source_project_directory: source.clone(),
        source_repository: source.clone(),
        worktree_root: worktree_root.clone(),
        branch: format!("mj/{session_id}"),
        target: ManagedWorktreeTarget::Local,
        base_commit: Some(base_commit),
    };
    create_managed_worktree(
        &ProcessExecutor,
        &worktree,
        None,
        PrimaryCheckoutRequirement::Any,
    )
    .unwrap();

    test_git(
        &worktree_root,
        &["update-index", "--skip-worktree", "README.md"],
    );
    std::fs::write(worktree_root.join("README.md"), "discard this edit\n").unwrap();
    let external = temp.path().join("external");
    test_git(
        &worktree_root,
        &["worktree", "add", "--detach", external.to_str().unwrap()],
    );
    let origin_url = origin.to_string_lossy().into_owned();
    let snapshot = mj_checkpoint::archive::collect_git_metadata_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &worktree_root,
        &mj_checkpoint::archive::GitCollectionSpec {
            id: "project".into(),
            relative_destination: PathBuf::from("project"),
            history: mj_checkpoint::archive::GitHistoryMode::NoBundle,
            origin_override: Some(origin_url),
        },
    )
    .unwrap();
    assert!(snapshot.metadata.review_refs_metadata_only);
    assert!(snapshot.committed_bundle.is_empty());
    assert!(snapshot.staged_patch.is_empty());
    assert!(snapshot.unstaged_patch.is_empty());
    assert!(snapshot.linked_worktrees.is_empty());
    let archive_path = temp.path().join("history.hel.zip");
    let canonical = mj_core::archive::CanonicalSessionSnapshot {
        uncertain_steering: None,
        pending_prompt_context: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 1,
        event_frontier_digest: "a".repeat(64),
        session: mj_core::archive::CanonicalSessionState {
            execution: mj_core::archive::CanonicalExecutionState::Idle,
            last_activity_at_ms: Some(1),
            session_title: None,
            configuration: Default::default(),
        },
        transcript: vec![mj_core::archive::CanonicalTranscriptItem {
            stable_id: "system:history".into(),
            position: 1,
            latest_content_event_ordinal: None,
            created_at_ms: 1,
            last_changed_at_ms: 1,
            body: mj_core::archive::CanonicalTranscriptBody::System {
                text: "Conversation survives".into(),
            },
        }],
        queued_prompts: Vec::new(),
        mailbox: Default::default(),
        native_use_evidence: None,
    };
    mj_checkpoint::archive::write_archive_hashed(
        &archive_path,
        &mj_checkpoint::archive::ArchiveInput {
            session: mj_core::archive::SessionManifest {
                id: session_id.into(),
                title: "Origin Seed".into(),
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
                id: "project".into(),
                primary_repository: "project".into(),
            },
            canonical_session: canonical.clone(),
            native_artifacts: Vec::new(),
            repositories: vec![snapshot.clone()],
        },
    )
    .unwrap();
    let verified = mj_checkpoint::archive::verify_archive_streaming(&archive_path).unwrap();

    assert!(
        verified.manifest.repositories[0]
            .metadata
            .review_refs_metadata_only
    );
    let archive = mj_checkpoint::archive::read_archive_verified(&archive_path).unwrap();
    assert_eq!(archive.canonical_session().unwrap(), canonical);
    std::fs::write(source.join("next.txt"), "new upstream head\n").unwrap();
    test_git(&source, &["add", "next.txt"]);
    test_git(&source, &["commit", "-m", "advance source"]);
    let fresh_head = test_git(&source, &["rev-parse", "HEAD"]);

    let mut session = checkpoint_test_session(session_id);
    session.state = SessionState::Stopped;
    // Windows is a controller, not a local POSIX target. Keep the host paths
    // above for real Git I/O, and use a target path in the persisted record.
    #[cfg(windows)]
    let persisted_worktree = {
        let mut persisted = worktree.clone();
        persisted.source_repository = PathBuf::from("/fixture/source");
        persisted.source_project_directory = persisted.source_repository.clone();
        persisted.worktree_root = persisted
            .source_repository
            .join(".mj/clones")
            .join(session_id);
        persisted
    };
    #[cfg(not(windows))]
    let persisted_worktree = worktree.clone();
    session.managed_worktree = Some(Box::new(persisted_worktree.clone()));
    crate::database::save_session(&session).unwrap();
    let mut controller = Controller {
        config: Config::default(),
        state: State {
            sessions: [(session.id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };

    // Retiring the owning clone deliberately leaves external checkouts alone.
    std::fs::remove_dir_all(&worktree_root).unwrap();
    let mut missing_base = worktree.clone();
    missing_base.base_commit = Some("0000000000000000000000000000000000000001".into());
    let restored_head = restore_managed_clone_fresh_head(&ProcessExecutor, &missing_base).unwrap();
    assert_eq!(restored_head.as_deref(), Some(fresh_head.as_str()));
    assert!(
        restore_managed_clone_fresh_head(&ProcessExecutor, &missing_base)
            .unwrap()
            .is_none()
    );
    controller
        .record_fresh_managed_clone_head(session_id, restored_head.unwrap())
        .unwrap();
    assert_eq!(
        controller.state.sessions[session_id]
            .managed_worktree
            .as_ref()
            .unwrap()
            .base_commit
            .as_deref(),
        Some(fresh_head.as_str())
    );
    let persisted = crate::database::load_session_record(session_id)
        .unwrap()
        .unwrap();
    let persisted_checkout = persisted.managed_worktree.as_ref().unwrap();
    assert_eq!(
        persisted_checkout.source_repository,
        persisted_worktree.source_repository
    );
    assert_eq!(
        persisted_checkout.worktree_root,
        persisted_worktree.worktree_root
    );
    assert_eq!(
        persisted_checkout.base_commit.as_deref(),
        Some(fresh_head.as_str())
    );
    mj_checkpoint::archive::restore_git_snapshot(
        &mj_checkpoint::archive::SystemGit,
        &worktree_root,
        &snapshot,
    )
    .unwrap();
    assert_eq!(test_git(&worktree_root, &["rev-parse", "HEAD"]), fresh_head);
    assert_eq!(
        std::fs::read_to_string(worktree_root.join("README.md")).unwrap(),
        "base\n"
    );
    assert!(external.exists());
}

/// A Windows host answering the Git questions a direct checkout asks, and
/// keeping the notices it is told.
struct WindowsGitHost {
    notices: RefCell<Vec<String>>,
    scripts: RefCell<Vec<String>>,
}

impl CommandExecutor for WindowsGitHost {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        false
    }

    fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.execute(command)
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &CommandSpec,
        _input: &mut (dyn std::io::Read + Send),
    ) -> Result<CommandOutput> {
        self.execute(command)
    }

    fn notify_notice(&self, notice: &str) {
        self.notices.borrow_mut().push(notice.to_owned());
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        // Nothing but a Windows command line may reach the host.
        command.refuse_unsupported_host(mj_core::targets::SshHostOs::Windows)?;
        let line = command.args.last().cloned().unwrap_or_default();
        let script = mj_core::targets::decode_powershell_command(&line).unwrap_or(line);
        self.scripts.borrow_mut().push(script.clone());
        let (status, stdout) = if script.contains("$env:USERPROFILE } else { $HOME }") {
            (0, "C:\\Users\\Jörg\n".trim_end())
        } else if script.contains(r#""branch" "--show-current""#) {
            (0, "main\n")
        } else if script.contains(r#""remote" "get-url""#) {
            (0, "https://github.com/acme/repo.git\n")
        } else if script.contains(r#""config" "--get" "branch.main.remote""#) {
            (0, "origin\n")
        } else if script.contains(r#""config" "--get""#) {
            (1, "")
        } else if script.contains(r#""remote""#) {
            (0, "origin\n")
        } else {
            (0, "")
        };
        Ok(CommandOutput {
            status,
            stdout: stdout.as_bytes().to_vec(),
            stderr: Vec::new(),
        })
    }
}

// A Windows session has one checkout, the selected one: the notice says what
// that costs, once, and nothing is cloned.
#[test]
fn a_windows_session_runs_in_the_selected_checkout_and_says_what_that_lacks_once() {
    let mut config = Config::default();
    config.targets.insert(
        "winbox".into(),
        TargetTemplate::SshBare {
            ssh: mj_core::config::SshConnection {
                host: "win.test".into(),
                user: None,
                identity_file: None,
                extra_args: Vec::new(),
                os: mj_core::config::SshHostOs::Windows,
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: ".local/share/hel/workspaces".into(),
        },
    );
    let session = raw_session_on("winbox", r"C:\Users\dev\repo");
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session.clone());
    state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());
    let mut controller = Controller { config, state };
    let host = WindowsGitHost {
        notices: RefCell::default(),
        scripts: RefCell::default(),
    };
    assert!(
        !controller
            .plan_managed_raw_worktree(&session.id, &host)
            .unwrap()
            .is_some()
    );
    // The notice is not an executor notice: registration returns it.
    assert!(host.notices.borrow().is_empty());
    let notice = direct_checkout_notice(&controller.config.targets["winbox"]).unwrap();
    for lacking in [
        "selected checkout",
        "pre-push review gate",
        "git sandbox",
        "MCP tools",
    ] {
        assert!(notice.contains(lacking), "{lacking}: {notice}");
    }
    assert!(direct_checkout_notice(&TargetTemplate::LocalBare).is_none());
    // The project is checked on the host, with Git run
    // through PowerShell because its environment is set.
    let scripts = host.scripts.borrow();
    assert!(scripts[0].contains(r"Test-Path -LiteralPath 'C:\Users\dev\repo'"));
    assert!(
        scripts
            .iter()
            .any(|script| script.contains("$env:GIT_TERMINAL_PROMPT = '0'"))
    );
    drop(scripts);

    // A starting branch or base needs a clone, so a session that carries one
    // is refused, not run in the wrong revision.
    for (branch, base) in [(Some("topic"), None), (None, Some("main"))] {
        let record = controller.state.sessions.get_mut(&session.id).unwrap();
        record.launch_branch = branch.map(str::to_owned);
        record.launch_base = base.map(str::to_owned);
        let error = controller
            .plan_managed_raw_worktree(&session.id, &host)
            .err()
            .expect("a starting revision is refused")
            .to_string();
        assert!(error.contains("`branch` and `base`"), "{error}");
    }
    let record = controller.state.sessions.get_mut(&session.id).unwrap();
    record.launch_branch = None;
    record.launch_base = None;

    // An explicit managed clone is refused, naming the issue.
    controller
        .state
        .sessions
        .get_mut(&session.id)
        .unwrap()
        .create_managed_worktree = Some(true);
    let error = controller
        .plan_managed_raw_worktree(&session.id, &host)
        .err()
        .expect("a managed clone is refused")
        .to_string();
    assert!(error.contains("#1791"), "{error}");
}

// The dashboard asks these two questions before it creates the session. On a
// Windows host both run only Windows commands, and the answer is the direct
// checkout that creation accepts.
#[test]
fn a_windows_project_preflight_offers_only_the_direct_checkout() {
    let mut config = Config::default();
    config.targets.insert(
        "winbox".into(),
        TargetTemplate::SshBare {
            ssh: mj_core::config::SshConnection {
                host: "win.test".into(),
                user: None,
                identity_file: None,
                extra_args: Vec::new(),
                os: mj_core::config::SshHostOs::Windows,
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: ".local/share/hel/workspaces".into(),
        },
    );
    let controller = Controller {
        config,
        state: State::default(),
    };
    let host = WindowsGitHost {
        notices: RefCell::default(),
        scripts: RefCell::default(),
    };
    let directory = Path::new(r"C:\Users\dev\repo");
    // `~` expands to the host's login home, and the result is the project path
    // the rest of the preflight takes.
    let expanded = controller
        .resolve_input_path("winbox", Path::new("~/dir/repo"), &host)
        .unwrap();
    assert_eq!(expanded, Path::new(r"C:\Users\Jörg\dir\repo"));
    let preflight = controller
        .preflight_new_session("", "winbox", Some(Path::new("~/dir/repo")), &host)
        .unwrap();
    assert_eq!(
        preflight.project_directory.as_deref(),
        Some(Path::new(r"C:\Users\Jörg\dir\repo"))
    );
    // Completion has no Windows listing: no candidates, and no command sent.
    let before = host.scripts.borrow().len();
    let completion = controller
        .complete_path(
            &mj_core::path_completion::CompletionHost::Target("winbox".into()),
            "~/dir/",
            mj_core::path_completion::CompletionKind::Directories,
            &host,
        )
        .unwrap();
    assert!(completion.candidates.is_empty());
    assert_eq!(host.scripts.borrow().len(), before);
    host.scripts.borrow_mut().clear();
    let options = controller
        .managed_worktree_options("winbox", directory, &host)
        .unwrap();
    assert!(!options.available && !options.default_create, "{options:?}");

    let preflight = controller
        .preflight_new_session("", "winbox", Some(directory), &host)
        .unwrap();
    assert_eq!(preflight.managed_worktree, options);
    assert_eq!(preflight.project_directory.as_deref(), Some(directory));
    // The project was checked on the host, and nothing else ran there.
    let scripts = host.scripts.borrow();
    assert!(
        scripts
            .iter()
            .any(|script| script.contains(r"Test-Path -LiteralPath 'C:\Users\dev\repo'")),
        "{scripts:?}"
    );
    assert!(host.notices.borrow().is_empty());
    drop(scripts);

    // What the dashboard submits for these options creates a session.
    let mut session = raw_session_on("winbox", r"C:\Users\dev\repo");
    session.create_managed_worktree = Some(options.available && options.default_create);
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session.clone());
    state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());
    let mut controller = Controller {
        config: controller.config,
        state,
    };
    assert!(
        controller
            .plan_managed_raw_worktree(&session.id, &host)
            .unwrap()
            .is_none()
    );
}
