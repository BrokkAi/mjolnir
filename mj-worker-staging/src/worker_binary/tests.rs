use super::launch::*;
use super::test_fixtures::*;
use super::*;

use crate::targets::unwrapped_remote_line;

#[test]
fn native_worker_beside_controller_takes_precedence_over_stale_isolated_worker() {
    let root = tempfile::tempdir().unwrap();
    let target = root.path().join("target");
    let sibling = target.join("debug/mj-worker");
    let stale = target.join("worker/debug/mj-worker");
    for file in [&sibling, &stale] {
        std::fs::create_dir_all(file.parent().unwrap()).unwrap();
        std::fs::write(file, b"worker").unwrap();
    }
    let controller = target.join("debug/mj");
    assert_eq!(
        select_native_worker(&controller, |path| path.is_file()),
        Some((sibling, "native worker beside mj"))
    );
}

#[test]
fn local_workers_in_the_daemon_image_use_managed_harnesses_and_seed_environment() {
    const CHILD: &str = "MJ_TEST_DAEMON_IMAGE_RUNTIME";
    if std::env::var_os(CHILD).is_none() {
        IsolatedTest::new(test_name(
            module_path!(),
            "local_workers_in_the_daemon_image_use_managed_harnesses_and_seed_environment",
        ))
        .env(CHILD, "1")
        .env(mj_core::placement::DAEMON_CONTAINER_ENV, "test-daemon")
        .run();
        return;
    }

    let backend = targets::TargetLocator::LocalBare {
        worker_root: "/unused".into(),
    };
    assert_eq!(
        harness_runtime_policy(&backend),
        HarnessRuntimePolicy::Managed,
    );
    assert!(worker_runs_in_image(&backend));
}

/// The worker writes each harness's GitHub CLI approval into a file inside the
/// session's staged profile, so the profile staging allowlist must carry that
/// file from the profile home. A harness that names a new file in
/// `HarnessKind::gh_approval` without adding it there starts its sessions
/// without the approval.
#[test]
fn every_staged_gh_approval_file_is_copied_by_profile_staging() {
    for harness in mj_core::config::HarnessKind::ALL {
        let path = match harness.gh_approval() {
            mj_core::config::GhApproval::StagedFile(path) => path,
            mj_core::config::GhApproval::SessionConfigDocument(_)
            | mj_core::config::GhApproval::SessionOptions
            | mj_core::config::GhApproval::AdapterEnvironment(_)
            | mj_core::config::GhApproval::LaunchFile(_)
            | mj_core::config::GhApproval::AcpRequest => continue,
        };
        let entries = harness::profile_configuration_paths(harness);
        assert!(
            entries.iter().any(|entry| {
                path == *entry
                    || path
                        .strip_prefix(entry)
                        .is_some_and(|rest| rest.starts_with('/'))
            }),
            "{} gh approval {} is not staged: {entries:?}",
            harness.display_name(),
            path
        );
    }
}

#[test]
fn oracle_launch_requires_a_top_level_session_and_an_effective_choice() {
    let mut session = crate::database::test_fixtures::checkpoint_test_session("primary");
    let mut choices = mj_core::config::SubagentConfig::default();
    let choice = mj_core::config::SubagentChoice {
        model: "strong".into(),
        effort: Some("high".into()),
    };
    session.oracle = true;
    assert!(!oracle_launch_enabled(&session, true, &choices));
    choices.oracle = vec![choice.clone()];
    assert!(oracle_launch_enabled(&session, true, &choices));
    assert!(!oracle_launch_enabled(&session, false, &choices));
    session.oracle = false;
    assert!(!oracle_launch_enabled(&session, true, &choices));
    session.oracle = true;
    session.oracle_choice = Some(Box::new(choice));
    choices.oracle.clear();
    assert!(oracle_launch_enabled(&session, true, &choices));
}

#[test]
#[cfg_attr(windows, ignore = "#1300: fails on a Windows controller")]
fn skips_stale_and_unstamped_candidates_and_reports_them_when_none_match() {
    let directory = tempfile::tempdir().unwrap();
    let controller = directory.path().join("target/debug/mj");
    let stale = controller
        .parent()
        .unwrap()
        .join("mj-worker-x86_64-unknown-linux-musl");
    let legacy = directory
        .path()
        .join("target/worker/x86_64-unknown-linux-musl/debug/mj-worker");
    let matching = directory
        .path()
        .join("target/x86_64-unknown-linux-musl/debug/mj-worker");
    for path in [&controller, &stale, &legacy, &matching] {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, b"unstamped").unwrap();
    }
    let stale_stamp = format!("\0MJ-WORKER-BUILD:2.0.0+{}\0", "a".repeat(40));
    std::fs::write(&stale, stale_stamp).unwrap();
    std::fs::write(&matching, stamped_worker(b"current")).unwrap();
    let resolve = || {
        worker_binary_prerequisite_for_current(
            "x86_64",
            WorkerBinaryRequirement::PortableLinux,
            &controller,
            &|path| path.is_file(),
        )
    };
    assert!(
        matches!(resolve().unwrap(), WorkerBinaryAvailability::Local { path, .. } if path == matching)
    );
    std::fs::remove_file(matching).unwrap();
    let error = format!("{:#}", resolve().unwrap_err());
    for expected in [
        stale.to_str().unwrap(),
        legacy.to_str().unwrap(),
        "2.0.0+",
        worker_build_id(),
        "missing worker build stamp",
        "cargo build --target x86_64-unknown-linux-musl",
    ] {
        assert!(error.contains(expected), "{error}");
    }
}

// Hard-won: 0cc3263: an explicit stale worker override previously fell through and replaced the named worker
#[test]
fn a_stale_worker_binary_override_fails_instead_of_falling_back() {
    const CHILD: &str = "MJ_STALE_WORKER_OVERRIDE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let worker = directory.path().join("override");
        std::fs::write(&worker, b"legacy override").unwrap();
        let workers = directory.path().join("workers");
        std::fs::create_dir(&workers).unwrap();
        std::fs::write(
            workers.join("mj-worker-x86_64-unknown-linux-musl"),
            stamped_worker(b"current"),
        )
        .unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_stale_worker_binary_override_fails_instead_of_falling_back",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-1138-override")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", worker)
        .env("MJ_WORKER_DIR", workers)
        .run();
        return;
    }
    let cache = DataLayout::current().pinned_workers_dir();
    let source = cache.join("source");
    std::fs::create_dir_all(&cache).unwrap();
    std::fs::write(&source, stamped_worker(b"matching cached worker")).unwrap();
    WorkerBinarySourceSnapshot::capture(&cache, |_, _| {
        Ok(WorkerBinaryAvailability::Local {
            path: source.clone(),
            source: "test".into(),
        })
    });
    // A matching worker in MJ_WORKER_DIR must not replace the named override.
    let error = format!(
        "{:#}",
        worker_binary_prerequisite_for_arch("x86_64").unwrap_err()
    );
    assert!(error.contains("MJ_WORKER_BINARY does not match"), "{error}");
    assert!(error.contains("override"), "{error}");
    assert!(error.contains("missing worker build stamp"), "{error}");
}

// Hard-won: 816ca1d77: the controller ran an old root binary that lacks the worker control subcommands
#[cfg(unix)]
#[test]
fn probing_stopping_and_closing_a_root_with_an_old_worker_run_the_roots_control_worker() {
    use std::os::unix::fs::{MetadataExt, PermissionsExt};
    const CHILD: &str = "MJ_OLD_ROOT_WORKER_CHILD";
    const SESSION: &str = "17171717171717171717171717171717";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        // The current worker: answers the control subcommands, then carries
        // this build's stamp after its `exit`.
        let current = directory.path().join("current-worker");
        let mut body = format!(
            "#!/bin/sh\ncase \"$2\" in build-id) echo {} ;; liveness) echo dead ;; esac\nexit 0\n",
            mj_core::worker_build::worker_build_id()
        )
        .into_bytes();
        body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
        std::fs::write(&current, body).unwrap();
        std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "probing_stopping_and_closing_a_root_with_an_old_worker_run_the_roots_control_worker",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-816ca1d77-old-root")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", current)
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    let root_text = root.to_string_lossy().into_owned();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    // A build from before `worker stop|liveness|holder`: clap's own rejection.
    let old = "#!/bin/sh\necho \"error: unrecognized subcommand '$2'\" >&2\nexit 2\n";
    let hel = root.join("hel");
    std::fs::write(&hel, old).unwrap();
    std::fs::set_permissions(&hel, std::fs::Permissions::from_mode(0o755)).unwrap();
    let inode = std::fs::metadata(&hel).unwrap().ino();
    let unchanged = || {
        assert_eq!(std::fs::read_to_string(&hel).unwrap(), old);
        assert_eq!(std::fs::metadata(&hel).unwrap().ino(), inode);
    };

    let liveness = probe_worker_liveness(&ProcessExecutor, &locator, SESSION, &root_text).unwrap();
    assert_eq!(liveness.status, 0);
    assert_eq!(String::from_utf8_lossy(&liveness.stdout).trim(), "dead");
    // The control worker is a hard link to this build's store entry, in the
    // root itself, so the entry's link count went up and the root owns it.
    let control = std::path::PathBuf::from(targets::control_worker_path(&root_text));
    assert_eq!(control.parent(), Some(root.as_path()));
    let digest = mj_core::worker_launch::worker_executable_digest(Path::new(
        &std::env::var_os("MJ_WORKER_BINARY").unwrap(),
    ))
    .unwrap();
    let entry = directory
        .path()
        .join("workers/worker-binaries")
        .join(digest)
        .join("hel");
    let entry_meta = std::fs::metadata(&entry).unwrap();
    assert_eq!(std::fs::metadata(&control).unwrap().ino(), entry_meta.ino());
    assert_eq!(entry_meta.nlink(), 2, "the store entry and the root's link");
    unchanged();

    let owner = crate::database::test_fixtures::worker_test_permit(SESSION, "test stop")
        .unwrap()
        .unwrap();
    stop_worker(&owner, &ProcessExecutor, &locator, &root_text).unwrap();
    unchanged();

    // The close plan stops the worker (embedding the same control binary) and
    // then removes the root, and the control worker with it.
    targets::close_plan(&locator, SESSION)
        .unwrap()
        .execute(&ProcessExecutor, &ControlWorker)
        .unwrap();
    assert!(!root.exists());
}

// A plan that embeds the control worker installs it when it runs, so a
// cleanup with no earlier probe or stop (a failed provisioning) still works.
#[cfg(unix)]
#[test]
fn a_close_plan_stages_the_control_worker_itself_on_a_fresh_bare_target() {
    use std::os::unix::fs::MetadataExt;
    use std::os::unix::fs::PermissionsExt;
    const CHILD: &str = "MJ_FRESH_BARE_CLOSE_CHILD";
    const SESSION: &str = "18181818181818181818181818181818";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let current = directory.path().join("current-worker");
        let mut body = format!(
            "#!/bin/sh\ncase \"$2\" in build-id) echo {} ;; esac\nexit 0\n",
            mj_core::worker_build::worker_build_id()
        )
        .into_bytes();
        body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
        std::fs::write(&current, body).unwrap();
        std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_close_plan_stages_the_control_worker_itself_on_a_fresh_bare_target",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-816ca1d77-fresh-close")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", current)
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("worker's space").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    let hel = root.join("hel");
    std::fs::write(&hel, "#!/bin/sh\nexit 2\n").unwrap();
    let hel_inode = std::fs::metadata(&hel).unwrap().ino();
    let root_text = root.to_string_lossy().into_owned();
    let control = std::path::PathBuf::from(targets::control_worker_path(&root_text));
    assert!(!control.exists(), "nothing is staged yet");
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    let plan = targets::close_plan(&locator, SESSION).unwrap();
    assert!(plan.stages_control_worker());
    // A caller's deadline bounds the command itself: with the deadline already
    // past, nothing runs, nothing is staged and nothing is removed.
    let expired = targets::CancellableProcessExecutor::with_timeout(std::time::Duration::ZERO);
    let error = plan.execute(&expired, &ControlWorker).unwrap_err();
    assert!(format!("{error:#}").contains("timed out"), "{error:#}");
    assert!(!control.exists(), "the check ignored the caller's deadline");
    assert!(root.exists(), "the timed-out close removed nothing");
    // Stage once so the store entry exists, then install a `hel` that carries
    // the interface: the root's control worker has nothing left to do, and its
    // link must not pin the store entry.
    let stop = stop_worker_command(&locator, &root_text).unstaged_command();
    run_control_command(&ProcessExecutor, &locator, SESSION, &stop).unwrap();
    assert!(control.exists());
    // A control file staged under an earlier release's hashed name goes too.
    let legacy = root.join("hel-control-0123456789abcdef");
    std::fs::hard_link(&control, &legacy).unwrap();
    let digest = mj_core::worker_launch::worker_executable_digest(Path::new(
        &std::env::var_os("MJ_WORKER_BINARY").unwrap(),
    ))
    .unwrap();
    let entry = store::store_root(&locator, SESSION)
        .unwrap()
        .join(digest)
        .join("hel");
    assert_eq!(std::fs::metadata(&entry).unwrap().nlink(), 3);
    let worker = WorkerInstall::for_target(&locator, &ProcessExecutor).unwrap();
    store::install_worker_binary(&ProcessExecutor, &locator, SESSION, &worker, "hel").unwrap();
    assert!(!control.exists() && !legacy.exists());
    assert_eq!(
        std::fs::metadata(&entry).unwrap().nlink(),
        2,
        "the store entry and the root's hel"
    );
    assert_ne!(std::fs::metadata(&hel).unwrap().ino(), hel_inode);
    // With the interface in `hel`, closing needs no staging at all.
    plan.execute(&ProcessExecutor, &ControlWorker).unwrap();
    assert!(!root.exists());
}

/// A fresh bare target can arrive before its worker root exists. Staging the
/// control worker there must create the root, because the daemon's staging
/// fallback is what makes an absent `hel` recoverable.
#[cfg(unix)]
#[test]
fn installing_a_worker_binary_creates_a_missing_worker_root() {
    use std::os::unix::fs::PermissionsExt;
    const CHILD: &str = "MJ_MISSING_WORKER_ROOT_INSTALL_CHILD";
    const SESSION: &str = "1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let current = directory.path().join("current-worker");
        let mut body = format!(
            "#!/bin/sh\ncase \"$2\" in build-id) echo {} ;; esac\nexit 0\n",
            mj_core::worker_build::worker_build_id()
        )
        .into_bytes();
        body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
        std::fs::write(&current, body).unwrap();
        std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "installing_a_worker_binary_creates_a_missing_worker_root",
        ))
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", current)
        .isolated_store(directory.path())
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("absent parents").join(SESSION);
    assert!(
        !root.exists(),
        "the fixture must not create the worker root"
    );
    let root_text = root.to_string_lossy().into_owned();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    let worker = WorkerInstall::for_target(&locator, &ProcessExecutor).unwrap();
    store::install_worker_binary(
        &ProcessExecutor,
        &locator,
        SESSION,
        &worker,
        targets::CONTROL_WORKER_NAME,
    )
    .unwrap();
    let control = std::path::PathBuf::from(targets::control_worker_path(&root_text));
    assert!(
        control.is_file(),
        "the control worker was not staged into a created worker root"
    );
    store::install_worker_binary(&ProcessExecutor, &locator, SESSION, &worker, "hel").unwrap();
    assert!(root.join("hel").is_file());
    assert!(
        !control.exists(),
        "installing hel removes the now-redundant staged control worker"
    );
}

// Hard-won: #1573: a sub-agent suspend queued behind another upload of this
// build held daemon admission for the whole wait, so a handoff waited 440 s on
// it. The wait now releases admission and a handoff's cancellation ends it
// without taking admission back.
#[cfg(unix)]
#[test]
fn a_control_worker_install_waits_without_holding_admission_and_a_cancel_ends_it() {
    use std::os::unix::fs::PermissionsExt;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    const CHILD: &str = "MJ_CONTROL_INSTALL_ADMISSION_CHILD";
    const SESSION: &str = "19191919191919191919191919191919";
    struct Admission {
        inner: targets::CancellableProcessExecutor,
        cancelled: Arc<AtomicBool>,
        held: AtomicBool,
        reacquired: AtomicUsize,
    }
    impl CommandExecutor for Admission {
        fn execute(&self, command: &CommandSpec) -> Result<mj_core::targets::CommandOutput> {
            self.inner.execute(command)
        }
        fn cancellation_requested(&self) -> bool {
            self.cancelled.load(Ordering::SeqCst)
        }
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            self.inner.pause_deadline()
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancelled.load(Ordering::SeqCst)
        }
        fn execute_without_deadline(
            &self,
            command: &CommandSpec,
        ) -> Result<mj_core::targets::CommandOutput> {
            self.inner.execute_without_deadline(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> Result<mj_core::targets::CommandOutput> {
            self.inner
                .execute_with_stdin_without_deadline(command, input)
        }
        fn yield_admission_if_resumable(&self) -> bool {
            self.held.swap(false, Ordering::SeqCst)
        }
        fn end_resumable_work(&self, _label: &'static str) -> Result<()> {
            self.reacquired.fetch_add(1, Ordering::SeqCst);
            self.held.store(true, Ordering::SeqCst);
            Ok(())
        }
    }
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let current = directory.path().join("current-worker");
        let mut body = format!(
            "#!/bin/sh\ncase \"$2\" in build-id) echo {} ;; esac\nexit 0\n",
            mj_core::worker_build::worker_build_id()
        )
        .into_bytes();
        body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
        std::fs::write(&current, body).unwrap();
        std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_control_worker_install_waits_without_holding_admission_and_a_cancel_ends_it",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-1573-control-admission")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", current.clone())
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    std::fs::write(root.join("hel"), "#!/bin/sh\nexit 2\n").unwrap();
    let root_text = root.to_string_lossy().into_owned();
    let control = std::path::PathBuf::from(targets::control_worker_path(&root_text));
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    let digest = mj_core::worker_launch::worker_executable_digest(Path::new(
        &std::env::var_os("MJ_WORKER_BINARY").unwrap(),
    ))
    .unwrap();
    let directory_key = format!(
        "{}/{digest}",
        mj_core::target_path::text(&store::store_root(&locator, SESSION).unwrap())
    );
    // Another upload of this build owns the publication.
    let gate = store::store_gate(&locator, &directory_key);
    let other_upload = gate
        .try_lock("other-session", "publish a worker build")
        .unwrap();
    let cancelled = Arc::new(AtomicBool::new(false));
    let executor = Arc::new(Admission {
        inner: targets::CancellableProcessExecutor::new(cancelled.clone()),
        cancelled: cancelled.clone(),
        held: AtomicBool::new(true),
        reacquired: AtomicUsize::new(0),
    });
    let waiter = {
        let executor = executor.clone();
        let locator = locator.clone();
        let root_text = root_text.clone();
        std::thread::spawn(move || {
            run_control_command(
                &*executor,
                &locator,
                SESSION,
                &stop_worker_command(&locator, &root_text).unstaged_command(),
            )
        })
    };
    let deadline = Instant::now() + Duration::from_secs(30);
    while executor.held.load(Ordering::SeqCst) {
        assert!(
            Instant::now() < deadline,
            "the wait never released admission"
        );
        assert!(
            !waiter.is_finished(),
            "the install finished behind a held gate"
        );
        std::thread::sleep(Duration::from_millis(10));
    }
    // A handoff cancels the wait; admission stays released.
    cancelled.store(true, Ordering::SeqCst);
    let error = waiter.join().unwrap().unwrap_err();
    assert!(format!("{error:#}").contains("cancelled"), "{error:#}");
    assert_eq!(executor.reacquired.load(Ordering::SeqCst), 0);
    assert!(!executor.held.load(Ordering::SeqCst));
    assert!(!control.exists());
    // Once the other upload is gone, the same install completes and takes
    // admission back before returning.
    drop(other_upload);
    cancelled.store(false, Ordering::SeqCst);
    executor.held.store(true, Ordering::SeqCst);
    let output = run_control_command(
        &*executor,
        &locator,
        SESSION,
        &stop_worker_command(&locator, &root_text).unstaged_command(),
    )
    .unwrap();
    assert_eq!(output.status, 0);
    assert!(control.exists());
    assert_eq!(executor.reacquired.load(Ordering::SeqCst), 1);
    assert!(executor.held.load(Ordering::SeqCst));
}

/// Counts the commands a control run executes.
#[cfg(unix)]
struct CountingExecutor(std::cell::Cell<usize>);

#[cfg(unix)]
impl CommandExecutor for CountingExecutor {
    fn execute(&self, command: &CommandSpec) -> Result<mj_core::targets::CommandOutput> {
        self.0.set(self.0.get() + 1);
        ProcessExecutor.execute(command)
    }
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        ProcessExecutor.pause_deadline()
    }
    fn cancellation_requested_without_deadline(&self) -> bool {
        false
    }
    fn execute_without_deadline(
        &self,
        command: &CommandSpec,
    ) -> Result<mj_core::targets::CommandOutput> {
        ProcessExecutor.execute_without_deadline(command)
    }
    fn execute_with_stdin_without_deadline(
        &self,
        command: &CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> Result<mj_core::targets::CommandOutput> {
        ProcessExecutor.execute_with_stdin_without_deadline(command, input)
    }
}

/// Run `body` in a child process whose worker store is isolated and whose
/// current worker is a stamped shell script of `worker_script`. The parent
/// returns `true` after the child passes.
#[cfg(unix)]
fn in_isolated_store_with_worker(test: &str, worker_script: &str) -> bool {
    use std::os::unix::fs::PermissionsExt;
    const CHILD: &str = "MJ_CONTROL_STAGING_CHILD";
    if std::env::var_os(CHILD).is_some() {
        return false;
    }
    let directory = tempfile::tempdir().unwrap();
    let current = directory.path().join("current-worker");
    let mut body = format!("#!/bin/sh\n{worker_script}\n").into_bytes();
    body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
    std::fs::write(&current, body).unwrap();
    std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
    IsolatedTest::new(test_name(module_path!(), test))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "control-staging")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", current)
        .run();
    true
}

// A root whose own `hel` serves the subcommand runs it there: one command,
// and nothing is published to the store or staged in the root.
#[cfg(unix)]
#[test]
fn a_root_whose_hel_serves_the_command_stops_without_staging() {
    const SESSION: &str = "21212121212121212121212121212121";
    if in_isolated_store_with_worker(
        "a_root_whose_hel_serves_the_command_stops_without_staging",
        "exit 0",
    ) {
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    let hel = root.join("hel");
    std::fs::write(&hel, "#!/bin/sh\nexit 0\n").unwrap();
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&hel, std::fs::Permissions::from_mode(0o755)).unwrap();
    }
    let root_text = root.to_string_lossy().into_owned();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    let executor = CountingExecutor(std::cell::Cell::new(0));
    let owner = crate::database::test_fixtures::worker_test_permit(SESSION, "test stop")
        .unwrap()
        .unwrap();
    stop_worker(&owner, &executor, &locator, &root_text).unwrap();
    probe_worker_liveness(&executor, &locator, SESSION, &root_text).unwrap();
    assert_eq!(executor.0.get(), 2, "each control command ran exactly once");
    assert_eq!(
        std::fs::read_dir(&root).unwrap().count(),
        1,
        "the root gained a file"
    );
    assert!(
        !directory.path().join("workers/worker-binaries").exists(),
        "a build was published to the store"
    );
}

// A root nothing in serves gets the control worker staged on the 78, and the
// command rerun exactly once. When the staged build still does not serve, the
// second 78 is an error rather than a loop.
#[cfg(unix)]
#[test]
fn status_78_stages_the_control_worker_and_reruns_once() {
    const SESSION: &str = "22222222222222222222222222222222";
    for serves in [true, false] {
        let test = "status_78_stages_the_control_worker_and_reruns_once";
        // The staged build answers `--help` with 0, or rejects it as clap does.
        let worker = if serves { "exit 0" } else { "exit 2" };
        const SERVES: &str = "MJ_CONTROL_STAGING_SERVES";
        if std::env::var_os("MJ_CONTROL_STAGING_CHILD").is_none() {
            // Parent: run the whole body once per worker behaviour.
            let directory = tempfile::tempdir().unwrap();
            let current = directory.path().join("current-worker");
            let mut body = format!("#!/bin/sh\n{worker}\n").into_bytes();
            body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
            std::fs::write(&current, body).unwrap();
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
            IsolatedTest::new(test_name(module_path!(), test))
                .isolated_store(directory.path())
                .env("MJ_INSTANCE", "control-staging-78")
                .env("MJ_CONTROL_STAGING_CHILD", "1")
                .env(SERVES, if serves { "1" } else { "0" })
                .env("MJ_WORKER_BINARY", current)
                .run();
            continue;
        }
        if std::env::var(SERVES).as_deref() != Ok(if serves { "1" } else { "0" }) {
            continue;
        }
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path().join("workers").join(SESSION);
        std::fs::create_dir_all(&root).unwrap();
        std::fs::write(root.join("hel"), "#!/bin/sh\nexit 2\n").unwrap();
        let root_text = root.to_string_lossy().into_owned();
        let control = std::path::PathBuf::from(targets::control_worker_path(&root_text));
        let locator = targets::TargetLocator::LocalBare {
            worker_root: root_text.clone(),
        };
        let executor = CountingExecutor(std::cell::Cell::new(0));
        let command = stop_worker_command(&locator, &root_text).unstaged_command();
        let result = run_control_command(&executor, &locator, SESSION, &command);
        assert_eq!(executor.0.get(), 2, "one run, the staging, one rerun");
        assert!(control.exists());
        if serves {
            assert_eq!(result.unwrap().status, 0);
        } else {
            let error = format!("{:#}", result.unwrap_err());
            assert!(error.contains("does not serve"), "{error}");
        }
    }
}

// A diagnosis reports and installs nothing: a root with no control worker for
// this build gets a finding that says so, and no file appears.
#[cfg(unix)]
#[test]
fn a_diagnosis_reports_a_missing_control_worker_and_installs_nothing() {
    const SESSION: &str = "20202020202020202020202020202020";
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    std::fs::write(root.join("hel"), "#!/bin/sh\nexit 2\n").unwrap();
    let root_text = root.to_string_lossy().into_owned();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    let before = std::fs::read_dir(directory.path().join("workers"))
        .unwrap()
        .count();
    let error = diagnose_worker_read_only(&ProcessExecutor, &locator, &root_text).unwrap_err();
    assert!(
        format!("{error:#}").contains(&format!("no worker in {root_text} serves 'worker holder'")),
        "{error:#}"
    );
    assert!(!std::path::Path::new(&targets::control_worker_path(&root_text)).exists());
    assert_eq!(
        std::fs::read_dir(directory.path().join("workers"))
            .unwrap()
            .count(),
        before,
        "the diagnosis created something beside the root"
    );
    assert_eq!(std::fs::read_dir(&root).unwrap().count(), 1);
}

// The readiness probe is a decision, so like every command that embeds the
// control worker it installs it first: a startup wait on a root with none
// must not fail with exit 78.
#[cfg(unix)]
#[test]
fn probing_a_worker_installs_the_control_worker_itself() {
    use std::os::unix::fs::PermissionsExt;
    const CHILD: &str = "MJ_PROBE_STAGES_CHILD";
    const SESSION: &str = "19191919191919191919191919191919";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let current = directory.path().join("current-worker");
        let mut body = format!(
            "#!/bin/sh\ncase \"$2\" in build-id) echo {} ;; esac\nexit 0\n",
            mj_core::worker_build::worker_build_id()
        )
        .into_bytes();
        body.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
        std::fs::write(&current, body).unwrap();
        std::fs::set_permissions(&current, std::fs::Permissions::from_mode(0o755)).unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "probing_a_worker_installs_the_control_worker_itself",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-816ca1d77-probe-stages")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", current)
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    std::fs::write(root.join("hel"), "#!/bin/sh\nexit 2\n").unwrap();
    let root_text = root.to_string_lossy().into_owned();
    let control = std::path::PathBuf::from(targets::control_worker_path(&root_text));
    assert!(!control.exists(), "nothing is staged yet");
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.clone(),
    };
    let probe = probe_worker(&ProcessExecutor, &locator, SESSION, &root_text).unwrap();
    assert!(control.exists());
    assert!(probe.pids.is_empty(), "{probe:?}");
}

#[test]
fn stale_pins_are_re_resolved() {
    const CHILD: &str = "MJ_STALE_WORKER_PIN_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let workers = directory.path().join("workers");
        std::fs::create_dir(&workers).unwrap();
        std::fs::write(
            workers.join("mj-worker-x86_64-unknown-linux-musl"),
            stamped_worker(b"current"),
        )
        .unwrap();
        IsolatedTest::new(test_name(module_path!(), "stale_pins_are_re_resolved"))
            .isolated_store(directory.path())
            .env("MJ_INSTANCE", "issue-1138-pins")
            .env(CHILD, "1")
            .env("MJ_WORKER_DIR", workers)
            .env_remove("MJ_WORKER_BINARY")
            .run();
        return;
    }
    let selected = worker_binary_prerequisite_for_arch("x86_64").unwrap();
    assert!(
        matches!(selected, WorkerBinaryAvailability::Local { ref source, .. } if source == "MJ_WORKER_DIR")
    );
    pin_worker_binary_sources().unwrap();
    let WorkerBinaryAvailability::Local { path: pinned, .. } =
        worker_binary_prerequisite_for_arch("x86_64").unwrap()
    else {
        panic!("local source")
    };
    // Model a cache removed between daemon handoffs, then restored with stale bytes.
    std::fs::write(&pinned, b"stale restored cache").unwrap();
    let error = worker_binary_prerequisite_for_arch("x86_64").unwrap_err();
    assert!(format!("{error:#}").contains("missing worker build stamp"));
    std::fs::remove_file(&pinned).unwrap();
    let WorkerBinaryAvailability::Local { path, .. } =
        worker_binary_prerequisite_for_arch("x86_64").unwrap()
    else {
        panic!("local source")
    };
    verify_worker_build(&path).unwrap();
    assert!(path.starts_with(DataLayout::current().pinned_workers_dir()));
}

/// A client replacing the daemon pins the new build's workers during the
/// handoff. The daemon it then starts must find them already indexed, and
/// must still take the pinned snapshot itself.
// Hard-won: daa70d7: worker source warming delayed daemon reconnect under large-session load
#[test]
fn warming_pins_the_sources_for_the_next_daemon_without_taking_its_snapshot() {
    const CHILD: &str = "MJ_WARM_WORKER_PIN_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let workers = directory.path().join("workers");
        std::fs::create_dir(&workers).unwrap();
        std::fs::write(
            workers.join("mj-worker-x86_64-unknown-linux-musl"),
            stamped_worker(b"current"),
        )
        .unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "warming_pins_the_sources_for_the_next_daemon_without_taking_its_snapshot",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "handoff-warm-pins")
        .env(CHILD, "1")
        .env("MJ_WORKER_DIR", &workers)
        .env_remove("MJ_WORKER_BINARY")
        .run();
        return;
    }
    let source = std::path::PathBuf::from(std::env::var_os("MJ_WORKER_DIR").unwrap())
        .join("mj-worker-x86_64-unknown-linux-musl");
    let cache_root = DataLayout::current().pinned_workers_dir();
    assert!(indexed_pinned_worker(&cache_root, &source).is_none());
    // An earlier build's pin, its index entry, and an interrupted copy.
    let stale = cache_root.join("0".repeat(64));
    std::fs::create_dir_all(&stale).unwrap();
    std::fs::write(stale.join("hel"), stamped_worker(b"earlier build")).unwrap();
    std::fs::create_dir_all(cache_root.join("index")).unwrap();
    let stale_index = cache_root.join("index").join("1".repeat(64));
    std::fs::write(&stale_index, "0".repeat(64)).unwrap();
    let staging = cache_root.join(".tmpInterrupted");
    std::fs::write(&staging, b"partial").unwrap();

    warm_worker_binary_sources().unwrap();
    let warmed = indexed_pinned_worker(&cache_root, &source)
        .expect("warming indexed the source for the next daemon");
    assert!(
        PINNED_WORKER_BINARY_SOURCES.get().is_none(),
        "warming must leave the pinned snapshot to the daemon"
    );
    assert!(stale.exists(), "only the daemon start collects the cache");

    pin_worker_binary_sources().unwrap();
    let WorkerBinaryAvailability::Local { path, .. } =
        worker_binary_prerequisite_for_arch("x86_64").unwrap()
    else {
        panic!("local source")
    };
    assert_eq!(path, warmed);
    assert!(
        !stale.exists(),
        "the daemon start removes pins it does not use"
    );
    assert!(!stale_index.exists());
    assert!(!staging.exists());
    assert_eq!(
        indexed_pinned_worker(&cache_root, &source).as_deref(),
        Some(warmed.as_path())
    );
}

/// Collection must not run while another process is choosing or publishing a
/// pin, and must not remove a pin that is linked elsewhere (link counts are
/// read only on Unix).
#[cfg(unix)]
#[test]
fn pinned_worker_collection_waits_for_users_and_keeps_shared_pins() {
    let directory = tempfile::tempdir().unwrap();
    let cache_root = directory.path().join("pinned");
    let pin = |digest: &str| {
        let directory = cache_root.join(digest);
        std::fs::create_dir_all(&directory).unwrap();
        std::fs::write(directory.join("hel"), digest).unwrap();
        directory.join("hel")
    };
    let kept = "a".repeat(64);
    let unused = "b".repeat(64);
    let linked = "c".repeat(64);
    pin(&kept);
    pin(&unused);
    std::fs::hard_link(pin(&linked), directory.path().join("session-hel")).unwrap();
    let keep = HashSet::from([kept.clone()]);

    let user = PinnedCacheUse::shared(&cache_root).unwrap();
    assert_eq!(collect_pinned_workers(&cache_root, &keep).unwrap(), None);
    assert!(cache_root.join(&unused).exists());
    drop(user);

    let collected = collect_pinned_workers(&cache_root, &keep).unwrap().unwrap();
    assert_eq!((collected.removed, collected.freed_bytes), (1, 64));
    assert!(cache_root.join(&kept).join("hel").is_file());
    assert!(!cache_root.join(&unused).exists());
    assert!(cache_root.join(&linked).join("hel").is_file());
}

/// Test-and-fix M-4: the daemon log named neither the worker it chose for a
/// target nor where it came from.
// Hard-won: deb1c66: shipped startup logs omitted the selected worker source and build diagnostics
#[test]
fn pinning_logs_each_selected_worker_with_its_source_and_build() {
    // Other tests install subscribers that make tracing cache "no interest"
    // in this event, so it is checked alone, in a child with a global one.
    const CHILD: &str = "MJ_PINNING_LOG_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "pinning_logs_each_selected_worker_with_its_source_and_build",
        ))
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    let worker = directory.path().join("worker");
    std::fs::write(&worker, stamped_worker(b"logged bytes")).unwrap();
    let cache = directory.path().join("cache");
    let log = crate::test_log::CapturedLog::default();
    tracing::subscriber::set_global_default(log.clone()).expect("the only global subscriber");
    WorkerBinarySourceSnapshot::capture(&cache, |arch, requirement| {
        if arch == "x86_64" && requirement == WorkerBinaryRequirement::PortableLinux {
            Ok(WorkerBinaryAvailability::Local {
                path: worker.clone(),
                source: "beside the mj binary".into(),
            })
        } else {
            bail!("no worker")
        }
    });
    let selected: Vec<String> = log
        .at_or_above(tracing::Level::INFO)
        .into_iter()
        .filter(|event| event.contains("worker source selected"))
        .collect();
    assert_eq!(selected.len(), 1, "{selected:#?}");
    let line = &selected[0];
    for expected in [
        "beside the mj binary",
        "x86_64-unknown-linux-musl",
        &worker.display().to_string(),
        worker_build_id(),
    ] {
        assert!(line.contains(expected), "missing {expected:?} in {line}");
    }
}

#[test]
fn pinning_rejects_stale_sources_before_publication() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("worker");
    std::fs::write(&source, b"legacy worker").unwrap();
    let cache = directory.path().join("cache");
    let snapshot = WorkerBinarySourceSnapshot::capture(&cache, |_, _| {
        Ok(WorkerBinaryAvailability::Local {
            path: source.clone(),
            source: "stale fixture".into(),
        })
    });
    assert!(
        snapshot
            .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
            .is_err()
    );
    assert_eq!(std::fs::read_dir(cache).unwrap().count(), 0);
}

#[test]
fn downloads_reject_stale_builds_even_with_the_expected_checksum() {
    const CHILD: &str = "MJ_STALE_DOWNLOAD_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "downloads_reject_stale_builds_even_with_the_expected_checksum",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-1138-download")
        .env(CHILD, "1")
        .run();
        return;
    }
    let bytes = vec![b'x'; 150_000];
    let digest = lower_hex(Sha256::digest(&bytes));
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}/worker", listener.local_addr().unwrap());
    let server = std::thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        use std::io::BufRead;
        let mut request = std::io::BufReader::new(&mut stream);
        loop {
            let mut line = String::new();
            assert!(request.read_line(&mut line).unwrap() > 0);
            if line == "\r\n" {
                break;
            }
        }
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            bytes.len()
        )
        .unwrap();
        stream.write_all(&bytes).unwrap();
    });
    let error = download_worker(&url, &digest, "x86_64-unknown-linux-musl").unwrap_err();
    server.join().unwrap();
    assert!(format!("{error:#}").contains("missing worker build stamp"));
    let cached = DataLayout::current()
        .pinned_workers_dir()
        .join(&digest)
        .join("hel");
    assert!(!cached.exists());
    std::fs::create_dir_all(cached.parent().unwrap()).unwrap();
    std::fs::write(&cached, vec![b'x'; 150_000]).unwrap();
    let error = download_worker(&url, &digest, "x86_64-unknown-linux-musl").unwrap_err();
    assert!(format!("{error:#}").contains("missing worker build stamp"));
}

#[test]
fn a_matching_digest_never_authorizes_a_stale_worker() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("worker");
    std::fs::write(&source, b"same stale worker on host and target").unwrap();
    let digest = mj_core::worker_launch::worker_executable_digest(&source).unwrap();
    let executor = DigestExecutor {
        installed_line: format!("{digest}  /root/hel\n"),
        commands: RefCell::new(Vec::new()),
    };
    let error = replace_target_worker_binary_if_stale(
        &executor,
        &ssh_bare_locator("session-remote"),
        "session-remote",
        &CommandSpec::new("true", Vec::<String>::new()),
        &source,
    )
    .unwrap_err();
    assert!(format!("{error:#}").contains("missing worker build stamp"));
    assert!(executor.commands.borrow().is_empty());
}

#[cfg(unix)]
#[test]
fn upgrade_preparation_leaves_the_installed_worker_unchanged_until_promotion() {
    let directory = tempfile::tempdir().unwrap();
    let session_id = "12121212121212121212121212121212";
    let worker_root = directory.path().join(session_id);
    std::fs::create_dir(&worker_root).unwrap();
    let installed = worker_root.join("hel");
    let source = directory.path().join("new-worker");
    std::fs::write(&installed, b"running-worker").unwrap();
    std::fs::write(&source, stamped_worker(b"replacement-worker")).unwrap();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: worker_root.to_string_lossy().into_owned(),
    };
    let executor = targets::ProcessExecutor;
    assert!(
        stage_worker_binary_for_upgrade(
            &executor,
            &locator,
            session_id,
            &WorkerInstall::Host(directory.path().join("missing"))
        )
        .is_err()
    );
    assert_eq!(std::fs::read(&installed).unwrap(), b"running-worker");
    let staging = stage_worker_binary_for_upgrade(
        &executor,
        &locator,
        session_id,
        &WorkerInstall::Host(source.clone()),
    )
    .unwrap();
    assert_eq!(std::fs::read(&installed).unwrap(), b"running-worker");
    let abandoned = stage_worker_binary_for_upgrade(
        &executor,
        &locator,
        session_id,
        &WorkerInstall::Host(source.clone()),
    )
    .unwrap();
    assert_ne!(&*staging, &*abandoned);
    let abandoned_path = worker_root.join(&*abandoned);
    assert!(abandoned_path.exists());
    drop(abandoned);
    assert!(!abandoned_path.exists());
    assert!(worker_root.join(&*staging).exists());
    assert_eq!(std::fs::read(&installed).unwrap(), b"running-worker");
    let owner = crate::database::test_fixtures::worker_test_permit(session_id, "test upgrade")
        .unwrap()
        .unwrap();
    install_staged_worker_binary(&owner, &staging, &executor, &locator, session_id).unwrap();
    assert_eq!(
        std::fs::read(&installed).unwrap(),
        stamped_worker(b"replacement-worker")
    );
}

/// The incident on precision-3260: every failed upload left a truncated
/// `hel.prepared-*.next` behind, 39 of them in one worker root. A failed
/// upload now removes its own partial file, and the next staging removes any
/// left by an earlier daemon, while a staging still in use is kept.
#[cfg(unix)]
// Hard-won: f54a670: a full disk left partial worker uploads and truncated files
#[test]
fn failed_worker_staging_leaves_no_partial_upload_and_sweeps_stale_ones() {
    /// Runs commands for real, except that the upload writes 32 KiB of its
    /// file and then fails the way scp does on a full disk.
    struct FullDiskUpload {
        fail: std::cell::Cell<bool>,
    }
    impl CommandExecutor for FullDiskUpload {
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
            if self.fail.get() && command.purpose == "stage replacement Mjolnir worker" {
                std::fs::write(&command.args[1], vec![0; 32 * 1024]).unwrap();
                return Ok(CommandOutput {
                    status: 1,
                    stdout: Vec::new(),
                    stderr: b"cp: error writing: No space left on device".to_vec(),
                });
            }
            targets::ProcessExecutor.execute(command)
        }
    }

    let directory = tempfile::tempdir().unwrap();
    let session_id = "34343434343434343434343434343434";
    let worker_root = directory.path().join(session_id);
    std::fs::create_dir(&worker_root).unwrap();
    let source = directory.path().join("new-worker");
    std::fs::write(&source, stamped_worker(b"replacement-worker")).unwrap();
    let stale = worker_root.join("hel.prepared-upgrade-stage-0123.next");
    std::fs::write(&stale, vec![0; 32 * 1024]).unwrap();
    std::fs::write(worker_root.join("hel"), b"running-worker").unwrap();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: worker_root.to_string_lossy().into_owned(),
    };
    let executor = FullDiskUpload {
        fail: std::cell::Cell::new(false),
    };
    let held = stage_worker_binary_for_upgrade(
        &executor,
        &locator,
        session_id,
        &WorkerInstall::Host(source.clone()),
    )
    .unwrap();
    assert!(!stale.exists(), "a stale partial upload survived staging");
    executor.fail.set(true);
    std::fs::write(&source, stamped_worker(b"different-replacement-worker")).unwrap();
    let error = stage_worker_binary_for_upgrade(
        &executor,
        &locator,
        session_id,
        &WorkerInstall::Host(source.clone()),
    )
    .err()
    .expect("the upload fails");
    assert!(format!("{error:#}").contains("No space left on device"));
    let mut remaining = std::fs::read_dir(&worker_root)
        .unwrap()
        .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
        .collect::<Vec<_>>();
    remaining.sort();
    assert_eq!(remaining, vec!["hel".to_owned(), held.to_string()]);
}
use crate::test_isolation::{IsolatedTest, test_name};
use mj_core::hex::lower_hex;
use mj_core::targets::ProcessExecutor;

use anyhow::Result;

use crate::targets::{self, CommandExecutor, CommandOutput, CommandSpec, SshTarget};
use mj_core::config::ExecutionPolicy;

use sha2::{Digest, Sha256};
use std::cell::RefCell;
use std::collections::BTreeMap;

use std::path::{Path, PathBuf};

/// A `reqwest::blocking::Client` owns a private Tokio runtime that it drops
/// with the client. The session-move lifecycle and the sub-agent spawn path
/// drive catalog staging inside a Tokio context (`Handle::block_on` and a
/// runtime worker respectively), where dropping that runtime panics with
/// "Cannot drop a runtime in a context where blocking is not allowed" and
/// strands the session. The HTTP helper must run off that context and
/// return an ordinary error instead of panicking.
#[test]
fn fetch_catalog_over_https_does_not_panic_inside_a_runtime_context() {
    let runtime = tokio::runtime::Runtime::new().unwrap();
    // Port 1 refuses the connection at once, so no network is needed; the
    // point is that the client's runtime is created and dropped without a
    // panic while a Tokio context is entered on this thread.
    let result = runtime
        .block_on(async { fetch_catalog_over_https("http://127.0.0.1:1/models", "unused-key") });
    assert!(
        result.is_err(),
        "expected a connection error, got {result:?}"
    );
}

/// The stored choice selects delegation for supported parent harnesses, but
/// a child never receives its parent's Mjolnir delegation tools.
#[test]
fn the_session_choice_decides_whether_mjolnir_replaces_native_delegation() {
    let claude = |choice: Option<bool>| {
        let mut session = crate::database::test_fixtures::checkpoint_test_session("s-1");
        session.harness_kind = HarnessKind::Claude;
        session.subagents = choice.map(|enabled| {
            if enabled {
                mj_core::subagent::SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                }
            } else {
                mj_core::subagent::SubagentPolicy::Native
            }
        });
        session
    };

    assert!(!subagent_tools_enabled(&claude(Some(false)), false));
    assert!(subagent_tools_enabled(&claude(Some(true)), false));
    assert!(!subagent_tools_enabled(&claude(None), false));
    assert!(!subagent_tools_enabled(&claude(Some(true)), true));

    let mut grok = claude(Some(true));
    grok.harness_kind = HarnessKind::Grok;
    assert!(!subagent_tools_enabled(&grok, false));

    let mut codex = claude(None);
    codex.harness_kind = HarnessKind::Codex;
    assert!(!subagent_tools_enabled(&codex, false));
    codex.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    assert!(subagent_tools_enabled(&codex, false));
}

#[cfg(unix)]
#[test]
fn node_preflight_accepts_a_managed_runtime_when_node_is_missing() {
    let directory = tempfile::tempdir().unwrap();
    let system = if cfg!(target_os = "macos") {
        "Darwin"
    } else {
        "Linux"
    };
    let machine = match std::env::consts::ARCH {
        "x86_64" => "x86_64",
        "aarch64" => {
            if cfg!(target_os = "macos") {
                "arm64"
            } else {
                "aarch64"
            }
        }
        architecture => panic!("test has no uname mapping for {architecture}"),
    };
    mj_core::test_hooks::install_fake_command(
        directory.path(),
        "uname",
        &format!("#!/bin/sh\ncase \"$1\" in -s) echo {system} ;; -m) echo {machine} ;; esac\n"),
    );
    let profile = HarnessProfile {
        environment: std::collections::BTreeMap::from([(
            "PATH".into(),
            directory.path().to_string_lossy().into_owned(),
        )])
        .into(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, directory.path().to_path_buf())
    };
    preflight_harness(
        &mj_core::config::TargetTemplate::LocalBare,
        &profile,
        &ProcessExecutor,
    )
    .unwrap();
}

#[cfg(unix)]
#[test]
fn node_preflight_explains_when_the_target_has_no_managed_runtime() {
    let directory = tempfile::tempdir().unwrap();
    let profile = HarnessProfile {
        environment: std::collections::BTreeMap::from([(
            "PATH".into(),
            directory.path().to_string_lossy().into_owned(),
        )])
        .into(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, directory.path().to_path_buf())
    };
    let error = format!(
        "{:#}",
        preflight_harness(
            &mj_core::config::TargetTemplate::LocalBare,
            &profile,
            &ProcessExecutor,
        )
        .unwrap_err()
    );
    assert!(
        error.starts_with(
            "Codex launch preflight failed on local host; provide Node.js 22.0.0+ with npm and npx \
             on the target PATH"
        ),
        "{error}"
    );
    assert!(error.contains("managed Node.js has no artifact"), "{error}");
}

#[cfg(unix)]
#[test]
fn dsh_preflight_requires_compatible_node_even_with_a_current_binary() {
    let directory = tempfile::tempdir().unwrap();
    let current = format!(
        "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'dsh-acp {}'; fi\n",
        mj_core::harness_runtime::DSH_ACP_VERSION
    );
    mj_core::test_hooks::install_fake_command(directory.path(), "dsh-acp", &current);
    let profile = HarnessProfile {
        environment: std::collections::BTreeMap::from([(
            "PATH".into(),
            directory.path().to_string_lossy().into_owned(),
        )])
        .into(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Dsh, directory.path().to_path_buf())
    };

    let error = format!(
        "{:#}",
        preflight_harness(
            &mj_core::config::TargetTemplate::LocalBare,
            &profile,
            &ProcessExecutor,
        )
        .unwrap_err()
    );
    assert!(
        error.contains("provide Node.js 24.9.0+ with npm and npx")
            && error.contains("managed Node.js has no artifact"),
        "{error}"
    );

    mj_core::test_hooks::install_fake_command(
        directory.path(),
        "node",
        "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.21.0; fi\nexit 0\n",
    );
    for command in ["npm", "npx"] {
        mj_core::test_hooks::install_fake_command(
            directory.path(),
            command,
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.19.0; fi\nexit 0\n",
        );
    }
    preflight_harness(
        &mj_core::config::TargetTemplate::LocalBare,
        &profile,
        &ProcessExecutor,
    )
    .unwrap();
}

#[test]
fn a_stored_setup_token_reaches_only_claude_workers_that_do_not_set_their_own() {
    use mj_core::config::HarnessKind;
    use mj_core::credentials::{CLAUDE_OAUTH_TOKEN_ENV, write_claude_oauth_token};

    let directory = tempfile::tempdir().unwrap();
    let token_path = directory.path().join("profiles/claude/claude-oauth-token");
    let missing = directory.path().join("profiles/absent/claude-oauth-token");
    write_claude_oauth_token(&token_path, b"sk-ant-oat01-stored").unwrap();

    let mut claude = BTreeMap::new();
    assert!(apply_claude_setup_token(
        &mut claude,
        HarnessKind::Claude,
        &token_path
    ));
    assert_eq!(
        claude.get(CLAUDE_OAUTH_TOKEN_ENV).map(String::as_str),
        Some("sk-ant-oat01-stored")
    );

    // Every other harness ignores the variable, so it must not appear.
    for kind in HarnessKind::ALL
        .into_iter()
        .filter(|kind| *kind != HarnessKind::Claude)
    {
        let mut environment = BTreeMap::new();
        assert!(!apply_claude_setup_token(
            &mut environment,
            kind,
            &token_path
        ));
        assert!(environment.is_empty(), "{kind:?} must not read the token");
    }

    // A profile that sets the variable itself stays authoritative.
    let mut overridden = BTreeMap::from([(
        CLAUDE_OAUTH_TOKEN_ENV.to_owned(),
        "profile-token".to_owned(),
    )]);
    assert!(apply_claude_setup_token(
        &mut overridden,
        HarnessKind::Claude,
        &token_path
    ));
    assert_eq!(
        overridden.get(CLAUDE_OAUTH_TOKEN_ENV).map(String::as_str),
        Some("profile-token")
    );

    // A profile with no stored token launches exactly as before.
    let mut without = BTreeMap::new();
    assert!(!apply_claude_setup_token(
        &mut without,
        HarnessKind::Claude,
        &missing
    ));
    assert!(without.is_empty());

    // A blank profile value is not a login and must not hide the stored token.
    let mut blank = BTreeMap::from([(CLAUDE_OAUTH_TOKEN_ENV.to_owned(), "  ".to_owned())]);
    assert!(apply_claude_setup_token(
        &mut blank,
        HarnessKind::Claude,
        &token_path
    ));
    assert_eq!(
        blank.get(CLAUDE_OAUTH_TOKEN_ENV).map(String::as_str),
        Some("sk-ant-oat01-stored")
    );
}

#[test]
fn macs_claude_keychain_login_is_the_only_staged_login_and_has_no_refresh_token() {
    use mj_accounts::claude_login::fake::FakeKeychain;
    use mj_core::config::HarnessHost;

    const KEYCHAIN_LOGIN: &[u8] =
        br#"{"claudeAiOauth":{"accessToken":"keychain","refreshToken":"keychain-refresh","expiresAt":100}}"#;
    const STAGED_LOGIN: &[u8] = br#"{"claudeAiOauth":{"accessToken":"keychain","expiresAt":100}}"#;
    // What `stage_profile` copies from a profile home that an earlier release
    // filled from a session.
    const LEFTOVER_LOGIN: &[u8] =
        br#"{"claudeAiOauth":{"accessToken":"previous","refreshToken":"previous","expiresAt":200}}"#;

    let directory = tempfile::tempdir().unwrap();
    let staged = directory.path().join("profile");
    std::fs::create_dir(&staged).unwrap();
    let staged_login = staged.join(".credentials.json");
    let profile =
        mj_core::config::HarnessProfile::new(HarnessKind::Claude, directory.path().join("claude"));
    let keychain = FakeKeychain::holding(KEYCHAIN_LOGIN);

    // The Keychain holds the login on a Mac only: nothing else asks it.
    stage_claude_keychain_login(
        &profile,
        HarnessHost::Other,
        &staged,
        &BTreeMap::new(),
        &keychain,
    )
    .unwrap();
    assert!(keychain.calls().is_empty());

    let token = BTreeMap::from([("CLAUDE_CODE_OAUTH_TOKEN".into(), "token".into())]);
    stage_claude_keychain_login(&profile, HarnessHost::MacOs, &staged, &token, &keychain).unwrap();
    assert!(keychain.calls().is_empty());
    assert!(!staged_login.exists());

    stage_claude_keychain_login(
        &profile,
        HarnessHost::MacOs,
        &staged,
        &BTreeMap::new(),
        &keychain,
    )
    .unwrap();
    assert_eq!(std::fs::read(&staged_login).unwrap(), STAGED_LOGIN);

    // Freshness cannot distinguish a refreshed grant from another account.
    // The current Keychain login stays authoritative even when an earlier
    // staged copy has a later expiry.
    std::fs::write(&staged_login, LEFTOVER_LOGIN).unwrap();
    stage_claude_keychain_login(
        &profile,
        HarnessHost::MacOs,
        &staged,
        &BTreeMap::new(),
        &keychain,
    )
    .unwrap();
    assert_eq!(std::fs::read(&staged_login).unwrap(), STAGED_LOGIN);

    // With no Keychain item, or a locked one, a leftover profile-home file is
    // not a login and is never staged as one.
    for keychain in [
        FakeKeychain::default(),
        FakeKeychain::holding(KEYCHAIN_LOGIN).locked(),
    ] {
        std::fs::write(&staged_login, LEFTOVER_LOGIN).unwrap();
        stage_claude_keychain_login(
            &profile,
            HarnessHost::MacOs,
            &staged,
            &BTreeMap::new(),
            &keychain,
        )
        .unwrap();
        assert!(!staged_login.exists());
    }
}

#[test]
fn pinned_snapshot_survives_source_replacement_and_missing_candidate_install() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("worker");
    std::fs::write(&source, stamped_worker(b"before")).unwrap();
    let cache = directory.path().join("cache");
    let resolve_source = |_: &str, _: WorkerBinaryRequirement| {
        Ok(WorkerBinaryAvailability::Local {
            path: source.clone(),
            source: "test source".into(),
        })
    };
    let pinned = WorkerBinarySourceSnapshot::capture(&cache, resolve_source);

    std::fs::write(&source, b"in-place mutation").unwrap();
    let WorkerBinaryAvailability::Local { path, .. } = pinned
        .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
        .unwrap()
    else {
        panic!("source should be local");
    };
    assert_eq!(std::fs::read(path).unwrap(), stamped_worker(b"before"));

    let replacement = directory.path().join("replacement");
    std::fs::write(&replacement, stamped_worker(b"after")).unwrap();
    std::fs::rename(replacement, &source).unwrap();
    let WorkerBinaryAvailability::Local { path, .. } = pinned
        .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
        .unwrap()
    else {
        panic!("source should be local");
    };
    assert_eq!(std::fs::read(path).unwrap(), stamped_worker(b"before"));
    let fresh_replaced = WorkerBinarySourceSnapshot::capture(&cache, resolve_source);
    let WorkerBinaryAvailability::Local { path, .. } = fresh_replaced
        .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
        .unwrap()
    else {
        panic!("source should be local");
    };
    assert_eq!(std::fs::read(path).unwrap(), stamped_worker(b"after"));

    let missing = directory.path().join("missing-worker");
    let missing_snapshot = WorkerBinarySourceSnapshot::capture(&cache, {
        let missing = missing.clone();
        move |_: &str, _: WorkerBinaryRequirement| {
            if missing.is_file() {
                Ok(WorkerBinaryAvailability::Local {
                    path: missing.clone(),
                    source: "new source".into(),
                })
            } else {
                Err(anyhow::anyhow!("candidate is unavailable"))
            }
        }
    });
    std::fs::write(&missing, stamped_worker(b"now installed")).unwrap();
    assert!(
        missing_snapshot
            .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
            .is_err()
    );
    let fresh_snapshot = WorkerBinarySourceSnapshot::capture(&cache, {
        let missing = missing.clone();
        move |_: &str, _: WorkerBinaryRequirement| {
            Ok(WorkerBinaryAvailability::Local {
                path: missing.clone(),
                source: "new source".into(),
            })
        }
    });
    assert!(
        fresh_snapshot
            .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
            .is_ok()
    );

    let remote_url = std::sync::Mutex::new("https://old.example/{target}".to_owned());
    let remote_snapshot =
        WorkerBinarySourceSnapshot::capture(&directory.path().join("remote-cache"), |arch, _| {
            Ok(WorkerBinaryAvailability::Remote {
                url: remote_url.lock().unwrap().replace("{target}", arch),
                sha256: "a".repeat(64),
                triple: format!("{arch}-unknown-linux-musl"),
            })
        });
    *remote_url.lock().unwrap() = "https://new.example/{target}".into();
    let WorkerBinaryAvailability::Remote { url, .. } = remote_snapshot
        .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
        .unwrap()
    else {
        panic!("source should be remote");
    };
    assert_eq!(url, "https://old.example/x86_64");

    let blocked_cache = directory.path().join("blocked-cache");
    std::fs::write(&blocked_cache, b"not a directory").unwrap();
    let failed_snapshot = WorkerBinarySourceSnapshot::capture(&blocked_cache, resolve_source);
    assert!(
        failed_snapshot
            .resolve("x86_64", WorkerBinaryRequirement::PortableLinux)
            .is_err()
    );
}

#[cfg(target_os = "linux")]
#[test]
fn replaced_dev_controller_still_finds_its_musl_sibling() {
    let controller = PathBuf::from("target/debug/mj (deleted)");
    let musl = PathBuf::from("target/x86_64-unknown-linux-musl/debug/mj");
    let selected = select_sibling_worker(&controller, "x86_64-unknown-linux-musl", |path| {
        path == musl
    });

    assert_eq!(selected, Some((musl, "development musl sibling")));
}

#[cfg(target_os = "linux")]
#[test]
fn replaced_dev_controller_never_selects_the_new_glibc_controller_as_its_worker() {
    let controller = PathBuf::from("target/debug/mj (deleted)");
    let replacement = PathBuf::from("target/debug/mj");
    let selected = select_sibling_worker(&controller, "x86_64-unknown-linux-musl", |path| {
        path == replacement
    });

    assert_eq!(selected, None);
}

/// An architecture no host builds for, so the lookup cannot take one of
/// the "native mj binary" shortcuts and reaches the end on any machine.
const FOREIGN_ARCH: &str = "riscv64";

/// A rebuilt or renamed checkout leaves a running daemon pointing at a
/// path that holds nothing. Searching beside that path finds nothing and
/// blames the user for a worker that may well be installed correctly.
#[test]
fn a_replaced_controller_is_reported_instead_of_a_missing_worker() {
    let stale = PathBuf::from("/src/.backup-vHXvCs/target/debug/mj (deleted)");
    let probed = RefCell::new(Vec::new());

    let error = worker_binary_prerequisite_for_current(
        FOREIGN_ARCH,
        WorkerBinaryRequirement::PortableLinux,
        &stale,
        &|path| {
            probed.borrow_mut().push(path.to_path_buf());
            false
        },
    )
    .unwrap_err();

    let detail = format!("{error:#}");
    assert!(
        detail.contains("was replaced or removed on disk"),
        "{detail}"
    );
    assert!(detail.contains("restart the Mjolnir daemon"), "{detail}");
    // The path is named without the kernel's deletion marker.
    assert!(
        detail.contains("/src/.backup-vHXvCs/target/debug/mj)"),
        "{detail}"
    );
    assert!(!detail.contains("(deleted)"), "{detail}");
    assert_eq!(
        probed.into_inner(),
        vec![stale],
        "nothing beside a path that no longer exists is worth probing"
    );
}

/// The guard is about a controller path that no longer exists and nothing
/// else: a controller still on disk keeps its whole sibling lookup, and
/// keeps the plain "no Linux worker" answer when that lookup comes up
/// empty. A present controller is never its own portable worker, so with
/// nothing installed beside it the lookup ends in that plain answer.
#[test]
fn a_present_controller_still_looks_beside_itself() {
    let controller = PathBuf::from("/opt/brokk/mj");
    let probed = RefCell::new(Vec::new());

    let error = worker_binary_prerequisite_for_current(
        FOREIGN_ARCH,
        WorkerBinaryRequirement::PortableLinux,
        &controller,
        &|path| {
            probed.borrow_mut().push(path.to_path_buf());
            path == controller
        },
    )
    .unwrap_err();

    let probed = probed.into_inner();
    assert!(
        probed
            .iter()
            .any(|path| path.ends_with("mj-worker-riscv64-unknown-linux-musl")),
        "the packaged worker name must still be probed: {probed:?}"
    );
    let detail = format!("{error:#}");
    assert!(
        detail.contains("no worker for riscv64-unknown-linux-musl"),
        "{detail}"
    );
    assert!(!detail.contains("restart the Mjolnir daemon"), "{detail}");

    // With nothing beside it either, a present controller still gets the
    // generic message; only a replaced one is told to restart.
    let root = PathBuf::from("/");
    let error = worker_binary_prerequisite_for_current(
        FOREIGN_ARCH,
        WorkerBinaryRequirement::PortableLinux,
        &root,
        &|path| path == root,
    )
    .unwrap_err();
    let detail = format!("{error:#}");
    assert!(
        detail.contains("no worker for riscv64-unknown-linux-musl"),
        "{detail}"
    );
    assert!(!detail.contains("restart the Mjolnir daemon"), "{detail}");
}

/// The worker writes its records without a trailing newline. The probe read
/// them out of a text dump by searching for the next section marker, which
/// that missing newline hid, so every startup step read as none and the
/// readiness wait never extended for a worker that was making progress. The
/// probe now runs the real script and reads one JSON document.
///
/// The root contains spaces because macOS puts worker roots under
/// `~/Library/Application Support/...`; an unquoted root split the script
/// into separate words.
// Hard-won: 2fd45e3: worker records without a trailing newline were mistaken for empty output
#[test]
#[cfg_attr(windows, ignore = "#1297: runs sh, du or touch on the controller")]
fn probing_a_dead_worker_reads_its_records_as_the_worker_wrote_them() {
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    let temp = tempfile::tempdir().unwrap();
    let root = temp
        .path()
        .join("Application Support")
        .join("0123456789abcdef0123456789abcdef");
    std::fs::create_dir_all(&root).unwrap();
    std::fs::write(
        root.join(mj_core::relay::WORKER_STARTUP_FILE),
        br#"{
  "step": "harness-resolve",
  "pid": 999999999,
  "steps": [
    { "step": "start", "at": "2026-09-30T03:20:42.270Z" },
    { "step": "harness-resolve", "at": "2026-09-30T03:20:44.173Z" }
  ]
}"#,
    )
    .unwrap();
    std::fs::write(
        root.join(mj_core::relay::WORKER_EXIT_FILE),
        b"{\n  \"reason\": \"panic\",\n  \"refusal\": null\n}",
    )
    .unwrap();
    let root = root.to_str().unwrap();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root.into(),
    };

    let probe = probe_worker(&ProcessExecutor, &locator, SESSION, root).unwrap();

    assert_eq!(probe.step(), Some("harness-resolve"));
    assert_eq!(
        probe.exit.as_ref().map(|exit| exit.reason.as_str()),
        Some("panic")
    );
    // No worker runs for this temporary root.
    assert!(!probe.alive(), "{probe:?}");
    assert_eq!(probe.to_string(), "the worker exited: panic");
}

/// Output that is not the probe's document is an error, not a worker with
/// nothing to report.
#[test]
fn a_probe_that_prints_something_else_is_an_error() {
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    struct GarbageExecutor;
    impl CommandExecutor for GarbageExecutor {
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

        fn execute(&self, _command: &CommandSpec) -> Result<CommandOutput> {
            Ok(CommandOutput {
                status: 0,
                stdout: b"{\"startup\":{\"step\":\"start\"}--- worker.log".to_vec(),
                stderr: Vec::new(),
            })
        }
    }
    let root = format!("/nonexistent/{SESSION}");
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root.clone(),
    };

    let error = probe_worker(&GarbageExecutor, &locator, SESSION, &root).unwrap_err();

    assert!(
        format!("{error:#}").contains("read the worker probe"),
        "{error:#}"
    );
}

/// A worker that died leaves an exit record behind. Starting a new worker
/// must clear it first, or the startup connect loop reads the previous
/// death as this worker's and gives up on a healthy daemon.
// Hard-won: a6ad3cc: concurrent checkpoint, upgrade, and recovery paths shared worker launch logs
#[test]
fn starting_a_worker_uses_private_logs_without_touching_incumbent_files() {
    const CHILD: &str = "MJ_TEST_PRIVATE_WORKER_LAUNCH_LOGS";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "starting_a_worker_uses_private_logs_without_touching_incumbent_files",
        ))
        .isolated_store(directory.path())
        .env(CHILD, "1")
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let token_dir = tempfile::tempdir().unwrap();
    let token_path = token_dir.path().join("agent-pat");
    std::fs::write(&token_path, "github_pat_at_start").unwrap();
    let github = mj_core::config::GithubConfig {
        session_token_path: Some(token_path),
        ..Default::default()
    };
    struct RecordingExecutor {
        commands: RefCell<Vec<CommandSpec>>,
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
            self.commands.borrow_mut().push(command.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    for locator in [
        targets::TargetLocator::LocalBare {
            worker_root: "/worker/root/13131313131313131313131313131313".into(),
        },
        targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: targets::resource_name("13131313131313131313131313131313").unwrap(),
            workspace_storage: Default::default(),
        },
    ] {
        let mut session = crate::database::test_fixtures::checkpoint_test_session(
            "13131313131313131313131313131313",
        );
        session.target = Some(match &locator {
            targets::TargetLocator::LocalBare { worker_root } => {
                Box::new(mj_core::state::TargetLocator::LocalBare {
                    worker_root: worker_root.into(),
                })
            }
            targets::TargetLocator::LocalPodman { container_id, .. } => {
                Box::new(mj_core::state::TargetLocator::LocalPodman {
                    container_id: container_id.clone(),
                    borrowed_from: None,
                    workspace_storage: Default::default(),
                })
            }
            _ => unreachable!(),
        });
        crate::database::save_session(&session).unwrap();
        let executor = RecordingExecutor {
            commands: RefCell::new(Vec::new()),
        };
        start_worker(
            &crate::database::test_fixtures::worker_test_permit(
                "13131313131313131313131313131313",
                "test start",
            )
            .unwrap()
            .unwrap(),
            &executor,
            &locator,
            &targets::worker_root(&locator, "13131313131313131313131313131313").unwrap(),
            &github,
        )
        .unwrap();

        let commands = executor.commands.borrow();
        assert_eq!(
            commands[0].purpose,
            "install configured session GitHub token"
        );
        assert!(
            commands[1]
                .args
                .iter()
                .any(|arg| arg.contains("worker-launch.XXXXXXXX"))
        );
        assert!(!format!("{commands:?}").contains("github_pat_at_start"));
        let script = commands
            .iter()
            .flat_map(|command| command.args.iter())
            .find(|argument| argument.contains("worker-launch.XXXXXXXX"))
            .expect("a launch has a private diagnostic log");
        assert!(
            !script.contains("rm -f"),
            "launchers cannot clear incumbent files: {script}"
        );
        assert!(!script.contains("worker-exit.json"));
        assert!(!script.contains("control.sock"));
        assert!(!script.contains("/worker.log"));
        drop(commands);
        session.no_github_credentials = true;
        crate::database::save_session(&session).unwrap();
        executor.commands.borrow_mut().clear();
        start_worker(
            &crate::database::test_fixtures::worker_test_permit(
                &session.id,
                "credential-free start",
            )
            .unwrap()
            .unwrap(),
            &executor,
            &locator,
            &targets::worker_root(&locator, &session.id).unwrap(),
            &github,
        )
        .unwrap();
        assert!(
            executor
                .commands
                .borrow()
                .iter()
                .all(|command| command.purpose != "install configured session GitHub token")
        );
    }
}
#[test]
fn stopping_a_worker_runs_the_daemon_stop_script() {
    struct RecordingExecutor {
        commands: RefCell<Vec<CommandSpec>>,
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
            self.commands.borrow_mut().push(command.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let locator = targets::TargetLocator::SshBare {
        worker_id: None,
        ssh: SshTarget {
            destination: "user@example.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: "/workspace/14141414141414141414141414141414".into(),
    };
    let executor = RecordingExecutor {
        commands: RefCell::new(Vec::new()),
    };
    stop_worker(
        &crate::database::test_fixtures::worker_test_permit(
            "14141414141414141414141414141414",
            "test stop",
        )
        .unwrap()
        .unwrap(),
        &executor,
        &locator,
        &targets::worker_root(&locator, "14141414141414141414141414141414").unwrap(),
    )
    .unwrap();

    let commands = executor.commands.borrow();
    // One command: the script itself picks the binary on the target.
    assert_eq!(commands.len(), 1);
    assert_eq!(commands[0].purpose, "stop Mjolnir worker daemon");
    assert!(
        commands[0]
            .args
            .last()
            .is_some_and(|remote| unwrapped_remote_line(remote).starts_with("'sh' '-c' ")),
        "raw SSH worker management must not source login profiles: {commands:?}"
    );
    let script = commands[0]
        .args
        .iter()
        .find(|argument| argument.contains("worker stop --root"))
        .unwrap_or_else(|| panic!("stop script missing from {commands:?}"));
    assert!(
        script.contains("worker stop --root"),
        "stop must go through the installed worker binary: {script}"
    );
}

#[test]
fn checkpoint_worker_stop_restores_a_stopped_podman_target_first() {
    struct RecordingExecutor {
        commands: RefCell<Vec<CommandSpec>>,
        outputs: RefCell<Vec<CommandOutput>>,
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
            self.commands.borrow_mut().push(command.clone());
            Ok(self.outputs.borrow_mut().remove(0))
        }
    }

    let session = "17171717171717171717171717171717";
    let container_id = targets::resource_name(session).unwrap();
    let inspection = |status: &str| CommandOutput {
        status: 0,
        stdout: serde_json::to_vec(&serde_json::json!([{
            "Config": { "Labels": {
                (targets::MANAGED_LABEL): "true",
                (targets::SESSION_LABEL): session,
            }},
            "State": { "Status": status },
        }]))
        .unwrap(),
        stderr: Vec::new(),
    };
    let executor = RecordingExecutor {
        commands: RefCell::new(Vec::new()),
        outputs: RefCell::new(vec![
            CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            },
            inspection("exited"),
            CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            },
            inspection("running"),
            CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            },
            CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            },
        ]),
    };
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id,
        workspace_storage: Default::default(),
    };

    crate::database::test_fixtures::worker_test_permit(session, "test stop")
        .unwrap()
        .unwrap()
        .scope_blocking(|| {
            stop_worker_after_target_recovery(
                &executor,
                &locator,
                session,
                &targets::worker_root(&locator, session).unwrap(),
            )
        })
        .unwrap();

    let commands = executor.commands.borrow();
    let purposes = commands
        .iter()
        .map(|command| command.purpose.as_str())
        .collect::<Vec<_>>();
    assert_eq!(
        purposes,
        [
            "check for Mjolnir session container",
            "inspect Mjolnir session container",
            "start stopped Mjolnir session container",
            "inspect Mjolnir session container",
            "stop Mjolnir worker daemon",
        ]
    );
}

fn rendered(commands: &[CommandSpec]) -> Vec<String> {
    commands
        .iter()
        .map(|command| format!("{} {}", command.program, command.args.join(" ")))
        .collect()
}

/// An SSH host that remembers published store paths and returns their
/// digest on later probes, including a container's transport-cache lookup.
#[derive(Default)]
struct SshHostExecutor {
    commands: RefCell<Vec<CommandSpec>>,
    host_files: RefCell<HashSet<String>>,
    worker_uploads: RefCell<Vec<Vec<u8>>>,
}
impl CommandExecutor for SshHostExecutor {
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
        let mut status = 0;
        let mut stdout = Vec::new();
        let remote = command.args.last().cloned().unwrap_or_default();
        if command.purpose == "check negotiated profile receiver support" {
            // This models the legacy remote tar boundary; real negotiation is
            // exercised against the bundled receiver in install::profile_transfer.
            status = 127;
        } else if command.purpose == "publish shared Mjolnir worker" {
            // Publication now shares one shell batch with verification and
            // discard. Its directory is an argument inside the quoted script.
            let unquoted = remote.replace(['\'', '\\', '"'], "");
            let directory = unquoted
                .split_whitespace()
                .find(|word| {
                    word.rsplit_once("worker-binaries/")
                        .is_some_and(|(_, digest)| {
                            digest.len() == 64
                                && digest.bytes().all(|byte| byte.is_ascii_hexdigit())
                        })
                })
                .expect("published worker store directory");
            self.host_files
                .borrow_mut()
                .insert(format!("{directory}/hel"));
        } else if command.purpose == "link shared Mjolnir worker into session" {
            // Arguments end with: source temporary destination digest mode.
            let words = remote.split_whitespace().collect::<Vec<_>>();
            let source = words[words.len() - 5].trim_matches('\'');
            if !self.host_files.borrow().contains(source) {
                status = 75;
            }
        } else if command.purpose == "verify shared Mjolnir worker" {
            let path = remote.split_whitespace().last().unwrap().trim_matches('\'');
            if self.host_files.borrow().contains(path) {
                let digest = path.rsplit('/').nth(1).unwrap();
                stdout = format!("{digest}  {path}\n").into_bytes();
            } else {
                status = 1;
            }
        }
        Ok(CommandOutput {
            status,
            stdout,
            stderr: Vec::new(),
        })
    }
    fn execute_with_stdin(
        &self,
        command: &CommandSpec,
        input: &mut (dyn Read + Send),
    ) -> Result<CommandOutput> {
        match command.purpose.as_str() {
            "stage replacement Mjolnir worker" => {
                let mut bytes = Vec::new();
                input.read_to_end(&mut bytes)?;
                self.worker_uploads.borrow_mut().push(bytes);
            }
            "upload SSH worker file" | "upload remote container worker file" => {
                let mut bytes = Vec::new();
                input.read_to_end(&mut bytes)?;
                assert_eq!(bytes, b"{}");
            }
            "query host profile content" => {
                std::io::copy(input, &mut std::io::sink())?;
            }
            "send profile content" => {
                let mut archive = tar::Archive::new(flate2::read::GzDecoder::new(input));
                for entry in archive.entries()? {
                    std::io::copy(&mut entry?, &mut std::io::sink())?;
                }
            }
            purpose => panic!("unexpected SSH input for {purpose}"),
        }
        self.execute(command)
    }
}
fn install_on_ssh_host(
    executor: &SshHostExecutor,
    fixture: &PodmanInstallFixture,
    locator: &targets::TargetLocator,
    session: &str,
) -> Vec<String> {
    let root = targets::worker_root(locator, session).unwrap();
    install_worker_files(
        executor,
        locator,
        session,
        &root,
        &format!("{root}/profile"),
        &WorkerInstall::Host(fixture.worker_binary.clone()),
        &fixture.launch_config,
        &fixture.ownership,
        &fixture.profile_stage,
        None,
        &[],
    )
    .unwrap();
    rendered(&executor.commands.take())
}
/// The home-relative worker root SSH-bare and EC2 sessions use (see
/// `targets::worker_root`), used for every install here so the roots are easy
/// to name in assertions.
fn session_worker_root(session: &str) -> String {
    format!(".local/share/hel/workers/{session}")
}
/// An SSH-bare session on the same host as [`podman_install_fixture`]'s
/// container.
fn bare_locator_on_the_container_host(session: &str) -> targets::TargetLocator {
    targets::TargetLocator::SshBare {
        worker_id: None,
        ssh: SshTarget {
            destination: "user@example.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: format!(".local/share/hel/workspaces/{session}"),
    }
}
#[test]
fn host_bare_staging_checks_the_profile_link_and_uses_ssh() {
    let fixture = podman_install_fixture();
    let executor = SshHostExecutor::default();
    let session = "0123456789abcdef0123456789abcdef";
    let locator = targets::TargetLocator::SshHostBare {
        ssh: SshTarget {
            destination: "user@example.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        data_root: "/old".into(),
    };
    install::clear_profile_configuration(
        &executor,
        &locator,
        session,
        &format!("/old/workers/{session}/profile"),
        HarnessKind::Codex,
    )
    .unwrap();
    assert!(
        rendered(&executor.commands.take())
            .iter()
            .any(|line| line.contains("shared profile home"))
    );
    let lines = install_on_ssh_host(&executor, &fixture, &locator, session);
    let check = lines
        .iter()
        .position(|line| line.contains("rm -f --"))
        .unwrap();
    let upload = lines
        .iter()
        .position(|line| line.contains("mj-upload"))
        .unwrap();
    assert!(check < upload);
    assert!(
        lines
            .iter()
            .any(|line| line.starts_with("ssh ")
                && line.contains(&format!("/old/workers/{session}")))
    );
}

#[cfg(unix)]
#[test]
fn host_bare_restage_unlinks_personal_home_before_install() {
    struct LocalSsh;
    impl CommandExecutor for LocalSsh {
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
        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            assert_eq!(command.program, "ssh");
            let local = CommandSpec::new("sh", ["-c", command.args.last().unwrap().as_str()]);
            targets::ProcessExecutor.execute(&local)
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let personal = temp.path().join("personal");
    std::fs::create_dir(&personal).unwrap();
    std::fs::write(personal.join("auth.json"), b"personal").unwrap();
    let id = "0123456789abcdef0123456789abcdef";
    let root = temp.path().join("data");
    let home = root.join("workers").join(id).join("profile");
    std::fs::create_dir_all(home.parent().unwrap()).unwrap();
    std::os::unix::fs::symlink(&personal, &home).unwrap();
    let locator = targets::TargetLocator::SshHostBare {
        ssh: SshTarget {
            destination: "test".into(),
            ssh_args: vec![],
            os: Default::default(),
        },
        data_root: root,
    };
    let home_text = home.to_str().unwrap();
    assert!(
        install::clear_profile_configuration(
            &LocalSsh,
            &locator,
            id,
            home_text,
            HarnessKind::Codex
        )
        .is_err()
    );
    assert_eq!(
        std::fs::read(personal.join("auth.json")).unwrap(),
        b"personal"
    );
    install::unlink_host_bare_profile_home(&LocalSsh, &locator, id, home_text).unwrap();
    assert!(!home.exists());
    assert_eq!(
        std::fs::read(personal.join("auth.json")).unwrap(),
        b"personal"
    );
}

/// R3-4 (J-16): every SSH-bare session uploaded its own 139 MB worker, so ten
/// parallel creates on one host each held a daemon action slot for minutes.
/// The binary now crosses the network once per build and host; each session
/// gets a link in its own worker root.
// Hard-won: 62a232f: every SSH-bare session uploaded its full 139 MB worker and stalled creates
#[test]
fn ssh_bare_installs_upload_the_worker_once_per_host_and_link_it_per_session() {
    let fixture = podman_install_fixture();
    let executor = SshHostExecutor::default();
    let first = "0123456789abcdef0123456789abcdef";
    let second = "fedcba9876543210fedcba9876543210";
    let lines = install_on_ssh_host(
        &executor,
        &fixture,
        &bare_locator_on_the_container_host(first),
        first,
    );
    assert_eq!(
        executor.worker_uploads.take(),
        [std::fs::read(&fixture.worker_binary).unwrap()]
    );
    assert!(lines.iter().any(|line| line.contains("worker-binaries/")));
    let lines = install_on_ssh_host(
        &executor,
        &fixture,
        &bare_locator_on_the_container_host(second),
        second,
    );
    assert!(executor.worker_uploads.take().is_empty(), "{lines:#?}");
    assert!(
        lines
            .iter()
            .any(|line| line.contains("ln --") && line.contains("mv -f --"))
    );
    for name in ["launch.json", "ownership.json", "peer.json"] {
        let destination = format!("{}/{name}", session_worker_root(second));
        assert!(lines.iter().any(|line| line.starts_with("ssh ")
            && line.contains("mj-upload")
            && line.contains(&destination)));
    }
}
// The launch and ownership files reach an SSH container host on the install
// script's stdin, not in commands of their own or in argv, and the script's
// first step unpacks them where the later steps copy from.
#[cfg(unix)]
#[test]
fn ssh_container_install_carries_worker_files_on_the_install_script_stdin() {
    use std::os::unix::fs::PermissionsExt;
    let fixture = podman_install_fixture();
    std::fs::write(&fixture.launch_config, br#"{"launch":"launch-marker-5d1"}"#).unwrap();
    std::fs::write(&fixture.ownership, br#"{"owner":"ownership-marker-9c2"}"#).unwrap();
    let executor = SshHostExecutor::default();
    let session = "fedcba9876543210fedcba9876543210";
    let root = targets::worker_root(&fixture.locator, session).unwrap();
    install_worker_files(
        &executor,
        &fixture.locator,
        session,
        &root,
        &format!("{root}/profile"),
        &WorkerInstall::Host(fixture.worker_binary.clone()),
        &fixture.launch_config,
        &fixture.ownership,
        &fixture.profile_stage,
        None,
        &[],
    )
    .unwrap();
    let commands = executor.commands.take();
    let purposes: Vec<_> = commands.iter().map(|c| c.purpose.as_str()).collect();
    for removed in [
        "create remote upload staging",
        "upload remote container worker file",
    ] {
        assert!(!purposes.contains(&removed), "{purposes:?}");
    }
    let install: Vec<_> = commands
        .iter()
        .filter(|command| command.purpose == "install remote container worker")
        .collect();
    assert_eq!(install.len(), 1, "{purposes:?}");
    let install = install[0];
    for command in &commands {
        let argv = format!("{} {}", command.program, command.args.join(" "));
        assert!(
            !argv.contains("marker-"),
            "worker file bytes in argv: {argv}"
        );
    }
    let archive = install.sensitive_stdin().expect("worker files on stdin");
    let files: Vec<_> = tar::Archive::new(archive)
        .entries()
        .unwrap()
        .map(|entry| {
            let mut entry = entry.unwrap();
            let mode = entry.header().mode().unwrap();
            let mut bytes = Vec::new();
            entry.read_to_end(&mut bytes).unwrap();
            (
                entry.path().unwrap().to_string_lossy().into_owned(),
                mode,
                bytes,
            )
        })
        .collect();
    assert_eq!(
        files,
        [
            (
                "launch.json".to_owned(),
                0o600,
                std::fs::read(&fixture.launch_config).unwrap()
            ),
            (
                "ownership.json".to_owned(),
                0o600,
                std::fs::read(&fixture.ownership).unwrap()
            ),
            (
                "peer.json".to_owned(),
                0o600,
                std::fs::read(fixture.ownership.with_file_name("peer.json")).unwrap()
            ),
        ]
    );

    // Run the script as the host's login shell would, against an engine that
    // records the files it is asked to copy into the container.
    let home = tempfile::tempdir().unwrap();
    let shim = home.path().join("shim");
    std::fs::create_dir(&shim).unwrap();
    std::fs::write(
        shim.join("podman"),
        "#!/bin/sh\nif [ \"$1\" = cp ]; then case \"$2\" in */launch.json|*/ownership.json|*/peer.json)\n\
         cp -- \"$2\" \"$HOME/seen-${2##*/}\"; ls -l \"$2\" | cut -c1-10 > \"$HOME/mode-${2##*/}\";; esac; fi\n",
    )
    .unwrap();
    std::fs::set_permissions(shim.join("podman"), std::fs::Permissions::from_mode(0o755)).unwrap();
    let mut run = CommandSpec::new("sh", ["-c".into(), install.args.last().unwrap().clone()]);
    run.cwd = Some(home.path().to_owned());
    run.env
        .insert("HOME".into(), home.path().display().to_string());
    run.env.insert(
        "PATH".into(),
        format!("{}:{}", shim.display(), std::env::var("PATH").unwrap()),
    );
    let run = run.with_sensitive_stdin(archive.to_vec());
    let output = mj_core::targets::ProcessExecutor.execute(&run).unwrap();
    assert_eq!(
        output.status,
        0,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    for (name, original) in [
        ("launch.json", &fixture.launch_config),
        ("ownership.json", &fixture.ownership),
        ("peer.json", &fixture.ownership.with_file_name("peer.json")),
    ] {
        assert_eq!(
            std::fs::read(home.path().join(format!("seen-{name}"))).unwrap(),
            std::fs::read(original).unwrap()
        );
        assert_eq!(
            std::fs::read_to_string(home.path().join(format!("mode-{name}")))
                .unwrap()
                .trim(),
            "-rw-------"
        );
    }
    // The staging is gone once the install succeeded.
    assert!(
        !home
            .path()
            .join(targets::REMOTE_UPLOAD_STAGING)
            .join(session)
            .exists()
    );
}

// Hard-won: 62a232f: SSH-bare and SSH-container installs duplicated the host worker cache
#[test]
fn ssh_bare_and_ssh_container_installs_share_one_worker_cache() {
    let fixture = podman_install_fixture();
    let executor = SshHostExecutor::default();
    let bare = "0123456789abcdef0123456789abcdef";
    install_on_ssh_host(
        &executor,
        &fixture,
        &bare_locator_on_the_container_host(bare),
        bare,
    );

    assert_eq!(
        executor.worker_uploads.take(),
        [std::fs::read(&fixture.worker_binary).unwrap()]
    );
    let container = "fedcba9876543210fedcba9876543210";
    let lines = install_on_ssh_host(&executor, &fixture, &fixture.locator, container);
    assert!(
        executor.worker_uploads.take().is_empty(),
        "a container session on the same host reuses the cached worker, got {lines:#?}"
    );

    let nitro = targets::TargetLocator::SshNitro {
        borrowed_from: None,
        ssh: SshTarget {
            destination: "user@example.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        container_id: targets::resource_name(container).unwrap(),
    };
    let mbx = fixture.worker_binary.with_file_name("mbx");
    let bytes = [b"#!/bin/sh\n".as_slice(), &vec![b'#'; 128 * 1024]].concat();
    std::fs::write(&mbx, &bytes).unwrap();
    let installed = install_session_executable(&executor, &nitro, container, &mbx, "mbx").unwrap();
    assert_eq!(executor.worker_uploads.take(), [bytes]);

    let guest_root = targets::worker_root(&nitro, container).unwrap();
    assert_eq!(installed, Path::new(&guest_root).join("mbx"));
    let commands = rendered(&executor.commands.take());
    assert!(
        commands.iter().any(|line| {
            line.contains("microvm") && line.contains("'cp'") && line.contains(".transport-")
        }),
        "{commands:#?}"
    );
    assert!(
        commands
            .iter()
            .any(|line| { line.contains(&format!("{guest_root}/mbx")) && line.contains("ln --") }),
        "{commands:#?}"
    );
}

#[test]
#[ignore = "requires Docker and the locally installed daemon image"]
fn docker_uploads_and_replacements_are_usable_by_the_non_root_worker() {
    let fixture = podman_install_fixture();
    let session = mj_core::state::new_session_id().unwrap();
    let container_id = targets::resource_name(&session).unwrap();
    let locator = targets::TargetLocator::LocalDocker {
        borrowed_from: None,
        container_id: container_id.clone(),
    };
    execute_checked(
        &ProcessExecutor,
        CommandSpec::new(
            "docker",
            [
                "run",
                "--pull=never",
                "-d",
                "--name",
                &container_id,
                "ghcr.io/brokkai/mjolnir/daemon:latest",
                "sleep",
                "infinity",
            ],
        ),
    )
    .unwrap();
    let result = (|| -> Result<()> {
        let root = targets::worker_root(&locator, &session)?;
        let profile = format!("{root}/profile");
        std::fs::write(fixture.profile_stage.join("credential"), "private")?;
        install_worker_files(
            &ProcessExecutor,
            &locator,
            &session,
            &root,
            &profile,
            &WorkerInstall::Host(fixture.worker_binary.clone()),
            &fixture.launch_config,
            &fixture.ownership,
            &fixture.profile_stage,
            None,
            &[],
        )?;
        let owner = crate::database::test_fixtures::worker_test_permit(
            &session,
            "test binary replacement",
        )?
        .context("test worker is owned")?;
        owner.scope_blocking(|| {
            replace_installed_worker_binary(
                &ProcessExecutor,
                &locator,
                &session,
                &WorkerInstall::Host(fixture.worker_binary.clone()),
            )
        })?;
        execute_checked(
            &ProcessExecutor,
            CommandSpec::new(
                "docker",
                [
                    "exec",
                    &container_id,
                    "sh",
                    "-c",
                    "test \"$(id -u)\" != 0 && test -x \"$1/hel\" && test -r \"$1/launch.json\" && test -r \"$1/ownership.json\" && test -r \"$1/profile/credential\" && test -w \"$1/profile/credential\"",
                    "sh",
                    &root,
                ],
            ),
        )?;
        Ok(())
    })();
    let cleanup = execute_checked(
        &ProcessExecutor,
        CommandSpec::new("docker", ["rm", "-f", &container_id]),
    );
    result.unwrap();
    cleanup.unwrap();
}

#[test]
fn replacing_an_installed_podman_worker_writes_through_a_next_path() {
    struct RecordingExecutor {
        commands: RefCell<Vec<CommandSpec>>,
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
            self.commands.borrow_mut().push(command.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let session = "16161616161616161616161616161616";
    let container_id = targets::resource_name(session).unwrap();
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: container_id.clone(),
        workspace_storage: Default::default(),
    };
    let executor = RecordingExecutor {
        commands: RefCell::new(Vec::new()),
    };
    let fixture = podman_install_fixture();
    super::upgrade::worker_binary_upload_plan(
        &locator,
        session,
        &WorkerInstall::Host(fixture.worker_binary.clone()),
        &format!("/var/lib/hel/workers/{session}/hel.private"),
        None,
    )
    .unwrap()
    .execute(&executor)
    .unwrap();

    let mut lines = rendered(&executor.commands.borrow());
    let ownership = lines.remove(1);
    assert!(ownership.starts_with(&format!("podman exec --user 0:0 {container_id} sh -c")));
    assert!(ownership.contains("chown -R"));
    assert!(ownership.ends_with(&format!("/var/lib/hel/workers/{session}/hel.private.next")));
    assert_eq!(
        lines,
        vec![
            format!(
                "podman cp {} {container_id}:/var/lib/hel/workers/{session}/hel.private.next",
                fixture.worker_binary.display()
            ),
            format!(
                "podman exec {container_id} mv -f /var/lib/hel/workers/{session}/hel.private.next /var/lib/hel/workers/{session}/hel.private"
            ),
            format!(
                "podman exec {container_id} chmod 700 /var/lib/hel/workers/{session}/hel.private"
            ),
        ]
    );
}

#[test]
fn podman_worker_start_and_upgrade_use_each_containers_recorded_identity() {
    let session = "26262626262626262626262626262626";
    let source = tempfile::NamedTempFile::new().unwrap();
    std::fs::write(source.path(), stamped_worker(b"replacement"))
        .expect("write a stamped replacement worker");
    let local_name = targets::resource_name(session).unwrap();
    let ssh = SshTarget {
        destination: "user@example.test".into(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let locators = [
        (
            "local",
            targets::TargetLocator::LocalPodman {
                borrowed_from: None,
                container_id: local_name.clone(),
                workspace_storage: Default::default(),
            },
        ),
        (
            "ssh",
            targets::TargetLocator::SshPodman {
                borrowed_from: None,
                ssh,
                container_id: local_name.clone(),
                workspace_storage: Default::default(),
            },
        ),
    ];

    for (kind, locator) in locators {
        let start = start_worker_command(&locator, "/var/lib/hel/workers/session");
        let start_text = format!("{} {}", start.program, start.args.join(" "));
        assert!(
            !start_text.contains("--user"),
            "{kind} worker start must inherit the configured container user: {start_text}"
        );

        let upgrade = super::upgrade::worker_binary_upload_plan(
            &locator,
            session,
            &WorkerInstall::Host(source.path().to_path_buf()),
            &format!("/var/lib/hel/workers/{session}/hel.private"),
            (kind == "ssh").then_some(".private-host-worker/hel"),
        )
        .unwrap();
        let commands = rendered(&upgrade.commands);
        let ownership = commands
            .iter()
            .find(|command| command.contains("chown -R"))
            .expect("the upload owner is normalized");
        assert!(
            ownership.contains("--user") && ownership.contains("0:0"),
            "{kind} ownership normalization still needs container root: {ownership}"
        );
        for command in commands.iter().filter(|command| command.contains("exec ")) {
            if !command.contains("chown -R") {
                assert!(
                    !command.contains("--user"),
                    "{kind} worker promotion must inherit the configured user: {command}"
                );
            }
        }
    }
}

/// Runs a default bridge script with `launcher` in the target's home and no
/// harness on PATH. Returns the script's stdout and stderr.
#[cfg(unix)]
fn run_default_bridge(
    harness: mj_core::config::HarnessKind,
    launcher: &str,
    script: &str,
) -> (String, String) {
    use std::os::unix::fs::PermissionsExt;
    let home = tempfile::tempdir().unwrap();
    let bin = home.path().join("fake-bin");
    std::fs::create_dir_all(&bin).unwrap();
    let executable = home.path().join(launcher);
    std::fs::create_dir_all(executable.parent().unwrap()).unwrap();
    std::fs::write(&executable, script).unwrap();
    std::fs::set_permissions(&executable, std::fs::Permissions::from_mode(0o755)).unwrap();
    let (command, arguments) = bridge_launch(harness, ExecutionPolicy::ConfiguredApprovals);
    let mut process = std::process::Command::new(command);
    process
        .args(arguments)
        .env_clear()
        .env("HOME", home.path())
        .env("PATH", format!("{}:/usr/bin:/bin", bin.display()));
    let output = mj_core::subprocess::run_with_input(&mut process, &[]).unwrap();
    assert!(output.status.success(), "bridge script failed: {output:?}");
    (
        String::from_utf8(output.stdout).unwrap(),
        String::from_utf8(output.stderr).unwrap(),
    )
}

/// dsh-acp reads the staged AGENTS.md from DSH_ACP_DATA_DIR itself. The launch
/// clears DSH_ACP_SYSTEM_PROMPT so a value from the target's login shell cannot
/// deliver the same instructions a second time, and a launch without a staged
/// home refuses rather than let dsh-acp keep its sessions in the repository it
/// runs in.
#[cfg(unix)]
#[test]
fn dsh_launch_uses_native_agents_md_without_duplicate_system_prompt() {
    use mj_core::harness_runtime::DSH_ACP_VERSION;

    let root = tempfile::tempdir().unwrap();
    let bin = root.path().join("fake-bin");
    std::fs::create_dir_all(&bin).unwrap();
    let script = format!(
        "#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'dsh-acp {DSH_ACP_VERSION}\\n'; exit 0; fi\nprintf '%s|%s|%s|%s' \"$*\" \"$DSH_ACP_SYSTEM_PROMPT\" \"$DSH_ACP_DATA_DIR\" \"$DSH_ACP_DSH_HOME\"\n"
    );
    mj_core::test_hooks::install_fake_command(&bin, "dsh-acp", &script);
    mj_core::test_hooks::install_fake_command(
        &bin,
        "node",
        "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.21.0; fi\nexit 0\n",
    );
    let staged = root.path().join("staged");
    std::fs::create_dir_all(&staged).unwrap();
    let instructions =
        "Keep durable results in the repository.\n\nQuote \"this\", `not this`, $HOME and 'that'.";
    std::fs::write(staged.join("AGENTS.md"), format!("{instructions}\n")).unwrap();
    let launch = |data_dir: Option<&Path>| {
        let mut process = std::process::Command::new(bin.join("dsh-acp"));
        let mut environment = BTreeMap::new();
        if let Some(data_dir) = data_dir {
            environment.insert(
                "DSH_ACP_DATA_DIR".to_owned(),
                data_dir.display().to_string(),
            );
        }
        let launch_environment = mj_core::harness_runtime::dsh_launch_environment(&environment)?;
        process
            .env_clear()
            .env("HOME", root.path())
            .env("PATH", format!("{}:/usr/bin:/bin", bin.display()))
            .env("DSH_ACP_SYSTEM_PROMPT", "from the login shell")
            .envs(environment)
            .envs(launch_environment);
        Ok::<_, anyhow::Error>(mj_core::subprocess::run_with_input(&mut process, &[]).unwrap())
    };

    let output = launch(Some(&staged)).unwrap();
    assert!(output.status.success(), "{output:?}");
    assert_eq!(
        String::from_utf8(output.stdout).unwrap(),
        format!("||{}|{}/dsh-home", staged.display(), staged.display())
    );

    // The native loader accepts instruction files up to 1 MiB. Mjolnir checks
    // the staged file first so an oversized file names the profile's own file
    // before a session launches rather than failing later in dsh-acp.
    let home = root.path().join("profile");
    std::fs::create_dir_all(&home).unwrap();
    let own = home.join("AGENTS.md");
    let profile = mj_core::config::HarnessProfile {
        environment: BTreeMap::from([("DEEPSEEK_API_KEY".to_owned(), "sk-dummy".to_owned())])
            .into(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Dsh, home.clone())
    };
    let refusal = |error: anyhow::Error| {
        let refusal = mj_core::refusal::Refusal::of(&error).expect("a refusal for the client");
        assert_eq!(refusal.kind(), mj_core::refusal::RefusalKind::Precondition);
        let message = refusal.message().to_owned();
        assert!(
            message.starts_with("profile \"dsh\": ")
                && message.contains(&own.display().to_string()),
            "{message}"
        );
        message
    };

    // The largest native instruction file starts, and one byte more is
    // refused before the launch.
    let limit = mj_core::harness_runtime::DSH_ACP_INSTRUCTIONS_LIMIT;
    let largest = "é".repeat(limit / 2);
    assert_eq!(largest.len(), limit);
    std::fs::write(&own, &largest).unwrap();
    profile.ensure_ready("dsh").unwrap();
    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        &staged,
    )
    .unwrap();
    profile
        .ensure_staged_instructions_deliverable("dsh", &staged)
        .unwrap();
    let output = launch(Some(&staged)).unwrap();
    assert!(output.status.success(), "{:?}", output.status);
    assert_eq!(
        String::from_utf8(output.stdout).unwrap(),
        format!("||{}|{}/dsh-home", staged.display(), staged.display())
    );
    std::fs::write(&own, format!("{largest}x")).unwrap();
    // Hard-won: DSH campaign 2026-10-23: one byte too many reached the user only as relay noise naming the staged copy
    let message = refusal(profile.ensure_ready("dsh").unwrap_err());
    assert!(
        message.contains(&format!("is {} bytes", limit + 1))
            && message.contains(&format!("at most {limit} bytes"))
            && message.ends_with("Shorten the file by at least 1 byte."),
        "{message}"
    );
    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        &staged,
    )
    .unwrap();
    let message = refusal(
        profile
            .ensure_staged_instructions_deliverable("dsh", &staged)
            .unwrap_err(),
    );
    assert!(
        message.contains(&format!("is {} bytes", limit + 1))
            && message.contains(&format!("at most {limit} bytes")),
        "{message}"
    );

    // Mjolnir's note about a container can take a file the profile alone
    // could load over the limit; the staged file is refused before it travels.
    let within = limit - 10;
    std::fs::write(&own, "x".repeat(within)).unwrap();
    profile.ensure_ready("dsh").unwrap();
    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        &staged,
    )
    .unwrap();
    append_hel_target_environment(
        HarnessKind::Dsh,
        &staged,
        &targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: "container".into(),
            workspace_storage: Default::default(),
        },
    )
    .unwrap();
    let total = within + "\n\n".len() + MJ_CONTAINER_ENVIRONMENT.len();
    let message = refusal(
        profile
            .ensure_staged_instructions_deliverable("dsh", &staged)
            .unwrap_err(),
    );
    assert!(
        message.contains(&format!("is {within} bytes"))
            && message.contains(&format!(
                "with the {} bytes Mjolnir adds to describe",
                total - within
            ))
            && message.contains(&format!("would be {total} bytes"))
            && message.contains(&format!("at least {} bytes", total - limit)),
        "{message}"
    );

    // Hard-won: DSH campaign 2026-10-23: invalid instructions reached the user
    // as relay noise instead of a refusal naming the profile's file.
    std::fs::write(&own, b"\xff\xfeK\0e\0e\0p\0\n\0").unwrap();
    let message = refusal(profile.ensure_ready("dsh").unwrap_err());
    assert!(
        message.contains("is not UTF-8 text (line 1 has"),
        "{message}"
    );

    // Hard-won: c330ea5f2: a directory AGENTS.md passed readiness but failed
    // when dsh-acp opened the session.
    std::fs::remove_file(&own).unwrap();
    std::fs::create_dir(&own).unwrap();
    let message = refusal(profile.ensure_ready("dsh").unwrap_err());
    assert!(
        message.contains("is not a regular file")
            && message.contains("Replace it with a regular file."),
        "{message}"
    );

    std::fs::remove_file(staged.join("AGENTS.md")).unwrap();
    let output = launch(Some(&staged)).unwrap();
    assert!(output.status.success(), "{output:?}");
    assert_eq!(
        String::from_utf8(output.stdout).unwrap(),
        format!("||{}|{}/dsh-home", staged.display(), staged.display())
    );

    assert!(
        launch(None)
            .unwrap_err()
            .to_string()
            .contains("DSH_ACP_DATA_DIR")
    );
}

/// A Kimi launcher's installer lines on stdout reached the ACP transport and
/// broke initialize (#1136). The managed path installs the pinned artifact
/// before launch, so the default bridge starts the ACP server directly.
#[cfg(unix)]
// Hard-won: 2fe3b29: Kimi installer output contaminated ACP stdout
#[test]
fn kimi_default_bridge_starts_installed_acp_with_clean_stdout() {
    let (stdout, stderr) = run_default_bridge(
        mj_core::config::HarnessKind::Kimi,
        ".kimi-code/bin/kimi",
        "#!/bin/sh\nprintf '{\"jsonrpc\":\"2.0\",\"args\":\"%s\"}\\n' \"$*\"\n",
    );
    assert_eq!(stdout, "{\"jsonrpc\":\"2.0\",\"args\":\"acp\"}\n");
    assert!(stderr.is_empty(), "{stderr}");
}

#[cfg(unix)]
#[test]
fn grok_default_bridge_starts_installed_acp_with_clean_stdout() {
    let (stdout, stderr) = run_default_bridge(
        mj_core::config::HarnessKind::Grok,
        ".grok/bin/grok",
        "#!/bin/sh\nprintf '{\"jsonrpc\":\"2.0\",\"args\":\"%s\"}\\n' \"$*\"\n",
    );
    assert_eq!(stdout, "{\"jsonrpc\":\"2.0\",\"args\":\"agent stdio\"}\n");
    assert!(stderr.is_empty(), "{stderr}");
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn a_session_without_project_memory_launches_without_memory() {
    let directory = tempfile::tempdir().unwrap();
    let project = directory.path().join("project");
    std::fs::create_dir_all(&project).unwrap();

    for (index, kind) in [HarnessKind::Claude, HarnessKind::Codex]
        .into_iter()
        .enumerate()
    {
        let session_id = format!("{:032x}", index + 1);
        let worker_root = directory.path().join("workers").join(&session_id);
        let backend = targets::TargetLocator::LocalBare {
            worker_root: worker_root.to_string_lossy().into_owned(),
        };
        let profile = mj_core::config::HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            codex_profile: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            ..mj_core::config::HarnessProfile::new(
                kind,
                directory.path().join(format!("{}-home", kind.id())),
            )
        };
        let launch = |no_project_memory: bool| {
            let mut session = crate::database::test_fixtures::checkpoint_test_session(&session_id);
            session.harness_kind = kind;
            session.last_profile = kind.id().into();
            session.target_template_id = "localhost".into();
            session.project_directory = Some(project.clone());
            session.no_project_memory = no_project_memory;
            worker_launch_config(
                &session,
                &profile,
                None,
                &backend,
                LaunchWorkspace {
                    session_id: &session_id,
                    container: None,
                    parent_worktree: None,
                    owner: None,
                    working_directories: &[],
                },
                &mj_core::state::TargetRuntimeSettings::from(
                    &mj_core::config::TargetTemplate::LocalBare,
                ),
                &mj_core::config::Config::default(),
            )
            .unwrap()
        };

        let (ordinary, ordinary_memory, _) = launch(false);
        assert!(ordinary.project_memory.is_some(), "{kind:?}");
        assert_eq!(ordinary.project_memory, ordinary_memory, "{kind:?}");
        assert!(
            !ordinary
                .environment
                .contains_key(CLAUDE_DISABLE_AUTO_MEMORY_ENV),
            "{kind:?}"
        );

        let (opted_out, opted_out_memory, _) = launch(true);
        assert!(opted_out.project_memory.is_none(), "{kind:?}");
        assert!(opted_out_memory.is_none(), "{kind:?}");
        // Claude's own auto-memory is switched off, and the project's
        // identity still names its transcript directory and tool cache.
        assert_eq!(
            opted_out
                .environment
                .get(CLAUDE_DISABLE_AUTO_MEMORY_ENV)
                .map(String::as_str),
            (kind == HarnessKind::Claude).then_some("1"),
            "{kind:?}"
        );
        assert_eq!(
            opted_out.environment.get("CLAUDE_CODE_PROJECT_DIR_NAME"),
            ordinary.environment.get("CLAUDE_CODE_PROJECT_DIR_NAME"),
            "{kind:?}"
        );
    }
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn project_memory_replica_is_separate_from_controller_attachment_directories() {
    let directory = tempfile::tempdir().unwrap();
    let project = directory.path().join("project");
    std::fs::create_dir_all(&project).unwrap();

    for (index, kind) in HarnessKind::ALL.into_iter().enumerate() {
        let session_id = format!("{:032x}", index + 1);
        let worker_root = directory.path().join("workers").join(&session_id);
        let backend = targets::TargetLocator::LocalBare {
            worker_root: worker_root.to_string_lossy().into_owned(),
        };
        let profile = mj_core::config::HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            codex_profile: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            ..mj_core::config::HarnessProfile::new(
                kind,
                directory.path().join(format!("{}-home", kind.id())),
            )
        };
        let mut session = crate::database::test_fixtures::checkpoint_test_session(&session_id);
        session.harness_kind = kind;
        session.last_profile = kind.id().into();
        session.target_template_id = "localhost".into();
        session.project_directory = Some(project.clone());
        session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: worker_root.clone(),
        }));

        let (launch, memory, _) = worker_launch_config(
            &session,
            &profile,
            None,
            &backend,
            LaunchWorkspace {
                session_id: &session_id,
                container: None,
                parent_worktree: None,
                owner: None,
                working_directories: &[],
            },
            &mj_core::state::TargetRuntimeSettings::from(
                &mj_core::config::TargetTemplate::LocalBare,
            ),
            &mj_core::config::Config::default(),
        )
        .unwrap();
        let memory = memory.expect("a session without the opt-out has project memory");

        assert!(
            !launch.additional_directories.contains(&memory.root),
            "{kind:?} keeps the target-local memory replica out of attachment directories"
        );
        assert_eq!(
            launch.project_memory.as_ref().unwrap().root,
            memory.root,
            "{kind:?} retains its memory replica in the dedicated launch field"
        );
    }
}

// A borrowed child that moves into a subdirectory (or elsewhere) keeps the
// directories it left writable, apart from `additional_directories`: review
// discovery and Muse's single-repository check read that list.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn borrowed_child_working_directory_keeps_left_roots_out_of_additional_directories() {
    let directory = tempfile::tempdir().unwrap();
    let project = directory.path().join("project");
    std::fs::create_dir_all(&project).unwrap();
    let elsewhere = directory.path().join("elsewhere");

    let launch = |kind: HarnessKind, working_directories: &[&Path]| {
        let session_id = "00000000000000000000000000000abc";
        let backend = targets::TargetLocator::LocalBare {
            worker_root: directory
                .path()
                .join("workers")
                .join(session_id)
                .to_string_lossy()
                .into_owned(),
        };
        let profile = mj_core::config::HarnessProfile::new(
            kind,
            directory.path().join(format!("{}-home", kind.id())),
        );
        let mut session = crate::database::test_fixtures::checkpoint_test_session(session_id);
        session.harness_kind = kind;
        session.last_profile = kind.id().into();
        session.target_template_id = "localhost".into();
        session.project_directory = Some(project.clone());
        session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: directory.path().join("workers").join(session_id),
        }));
        worker_launch_config(
            &session,
            &profile,
            None,
            &backend,
            LaunchWorkspace {
                session_id,
                container: None,
                parent_worktree: None,
                owner: None,
                working_directories,
            },
            &mj_core::state::TargetRuntimeSettings::from(
                &mj_core::config::TargetTemplate::LocalBare,
            ),
            &mj_core::config::Config::default(),
        )
        .map(|(launch, _, _)| launch)
    };

    // Nested relative steps keep the owner root and the intermediate one.
    let launched = launch(HarnessKind::Codex, &[Path::new("crates"), Path::new("foo")]).unwrap();
    assert_eq!(launched.cwd, project.join("crates/foo"));
    assert_eq!(
        launched.writable_directories,
        [project.clone(), project.join("crates")]
    );
    assert!(launched.additional_directories.is_empty());

    // An absolute step leaves the owner root behind; a repeated step adds no
    // directory twice.
    let launched = launch(
        HarnessKind::Claude,
        &[elsewhere.as_path(), Path::new("."), Path::new("sub")],
    )
    .unwrap();
    assert_eq!(launched.cwd, elsewhere.join("sub"));
    assert_eq!(
        launched.writable_directories,
        [project.clone(), elsewhere.clone()]
    );
    assert!(launched.additional_directories.is_empty());

    // Muse takes one workspace root, and the preserved ones are not counted
    // among the roots it refuses.
    let launched = launch(HarnessKind::Muse, &[Path::new("crates")]).unwrap();
    assert_eq!(
        launched.writable_directories,
        std::slice::from_ref(&project)
    );

    // A session that did not move owes nothing extra.
    assert!(
        launch(HarnessKind::Codex, &[])
            .unwrap()
            .writable_directories
            .is_empty()
    );
}

/// A catalog cache of the test's own, so the fallback path never touches the
/// daemon's shared one.
#[derive(Default)]
struct IsolatedCatalogCache(std::sync::Mutex<BTreeMap<(String, String), String>>);

impl CatalogCache for IsolatedCatalogCache {
    fn load(&self, profile_id: &str, key: &str) -> Option<String> {
        self.0
            .lock()
            .unwrap()
            .get(&(profile_id.to_owned(), key.to_owned()))
            .cloned()
    }

    fn store(&self, profile_id: &str, key: &str, body: &str) {
        self.0
            .lock()
            .unwrap()
            .insert((profile_id.to_owned(), key.to_owned()), body.to_owned());
    }
}

const ZAI_CONFIG: &str = "model = \"glm-5.3\"\n\
                          model_provider = \"zai\"\n\
                          \n\
                          [model_providers.zai]\n\
                          base_url = \"https://api.z.ai/api/v1\"\n\
                          env_key = \"ZAI_API_KEY\"\n\
                          wire_api = \"responses\"\n";

const ZAI_CATALOG: &str = r#"{"models":[
    {"slug":"glm-5.3","supported_reasoning_levels":["low","high","max"]},
    {"slug":"glm-5.3-flash","supported_reasoning_levels":["low","high","max"]}
]}"#;

fn zai_profile(home: &Path) -> mj_core::config::HarnessProfile {
    std::fs::write(home.join("config.toml"), ZAI_CONFIG).unwrap();
    mj_core::config::HarnessProfile {
        third_party_models: true,
        enabled: true,
        kind: mj_core::config::HarnessKind::Codex,
        home: home.to_path_buf(),
        environment: BTreeMap::from([("ZAI_API_KEY".to_owned(), "coding-plan-key".to_owned())])
            .into(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        codex_profile: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
    }
}

/// `muse serve` never fetches its model list; it reads the list saved under
/// `$XDG_DATA_HOME/muse/model-catalog` and otherwise offers one built-in
/// model. The staged copy must land where the session's Muse looks.
// Hard-won: c80d1f80: Muse sessions offered only Muse's one built-in model.
#[test]
fn staging_a_muse_profile_hands_its_saved_model_list_to_the_session_data_directory() {
    let root = tempfile::tempdir().unwrap();
    let home = root.path().join("muse");
    let saved = home.join(".data/muse/model-catalog/6d657461__p746268.json");
    std::fs::create_dir_all(saved.parent().unwrap()).unwrap();
    std::fs::write(&saved, br#"{"schema_version":2,"rows":[]}"#).unwrap();
    let profile = HarnessProfile {
        ..mj_core::config::HarnessProfile::new(HarnessKind::Muse, home.clone())
    };
    let staged = tempfile::tempdir().unwrap();
    let staged_home = staged.path().join("muse");

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        &staged_home,
    )
    .unwrap();

    let mut environment = BTreeMap::new();
    HarnessKind::Muse.configure_home_environment(&staged_home, &mut environment);
    assert_eq!(
        std::fs::read(
            Path::new(&environment["XDG_DATA_HOME"])
                .join("muse/model-catalog/6d657461__p746268.json")
        )
        .unwrap(),
        std::fs::read(&saved).unwrap()
    );
}

// Hard-won: #1320: a reviewer staged its profile without the provider's model catalog and offered OpenAI's model names
#[test]
fn staging_a_custom_provider_profile_writes_a_catalog_the_session_can_pick_from() {
    let home = tempfile::tempdir().unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = zai_profile(home.path());
    let cache = IsolatedCatalogCache::default();
    let asked = std::cell::RefCell::new(Vec::new());

    // The one staging call every session, reviewer and probe makes.
    stage_profile_with_catalog(
        "glm",
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
        &|url, key| {
            asked.borrow_mut().push((url.to_owned(), key.to_owned()));
            Ok(ZAI_CATALOG.as_bytes().to_vec())
        },
        &cache,
    )
    .unwrap();

    assert_eq!(
        asked.into_inner(),
        vec![(
            "https://api.z.ai/api/v1/models".to_owned(),
            "coding-plan-key".to_owned()
        )],
        "the provider's own key authorizes its catalog fetch"
    );
    let catalog =
        mj_core::codex_catalog::parse(&std::fs::read(staged.path().join("models.json")).unwrap())
            .unwrap();
    assert_eq!(catalog.slugs(), ["glm-5.3", "glm-5.3-flash"]);
    for model in &catalog.models {
        assert_eq!(
            model["auto_review_model_override"],
            serde_json::Value::from("glm-5.3-flash"),
            "Guardian reviews run on the newest flash model"
        );
    }
    // The key is top-level, so Codex reads it, and the user's own lines survive.
    let config = std::fs::read_to_string(staged.path().join("config.toml")).unwrap();
    assert_eq!(
        config.matches("model_catalog_json").count(),
        1,
        "exactly one top-level key names the catalog: {config}"
    );
    assert!(
        config.contains("model_catalog_json = \"models.json\""),
        "{config}"
    );
    for line in ZAI_CONFIG.lines().filter(|line| !line.is_empty()) {
        assert!(config.contains(line), "missing {line:?} in {config}");
    }
    assert_eq!(
        mj_core::codex_provider::codex_provider(staged.path(), None)
            .unwrap()
            .unwrap()
            .model_catalog_json
            .as_deref(),
        Some(Path::new("models.json")),
        "Codex reads the staged catalog as a top-level key"
    );
    // The staged copy is what the session runs from, on every target.
    assert!(
        !home.path().join("models.json").exists(),
        "the user's own profile home stays untouched"
    );
}

/// `codex app-server` refuses `--profile`, so the overlay must already be
/// layered into the staged `config.toml`, deep-merged as `codex -p` merges it,
/// and the overlay's provider must be the one the catalog is fetched from.
/// Codex silently runs without a missing overlay; Mjolnir refuses instead.
#[test]
fn staging_a_codex_profile_overlay_layers_it_over_the_base_configuration() {
    let home = tempfile::tempdir().unwrap();
    let staged = tempfile::tempdir().unwrap();
    let mut profile = zai_profile(home.path());
    profile.codex_profile = Some("ds".to_owned());
    let base = "model = \"gpt-5.5\"\n\n[mcp_servers.base]\ncommand = \"base-server\"\n\n[tui]\nnotifications = true\n";
    std::fs::write(home.path().join("config.toml"), base).unwrap();
    std::fs::write(
        home.path().join("ds.config.toml"),
        format!("{ZAI_CONFIG}\n[mcp_servers.overlay]\ncommand = \"overlay-server\"\n"),
    )
    .unwrap();
    let cache = IsolatedCatalogCache::default();
    let asked = std::cell::RefCell::new(Vec::new());

    profile.ensure_ready("codex-ds").unwrap();
    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    stage_codex_catalog(
        "codex-ds",
        &profile,
        staged.path(),
        &|url, _| {
            asked.borrow_mut().push(url.to_owned());
            Ok(ZAI_CATALOG.as_bytes().to_vec())
        },
        &cache,
    )
    .unwrap();

    assert_eq!(asked.into_inner(), ["https://api.z.ai/api/v1/models"]);
    let config: toml::Table =
        toml::from_str(&std::fs::read_to_string(staged.path().join("config.toml")).unwrap())
            .unwrap();
    assert_eq!(config["model"].as_str(), Some("glm-5.3"), "{config}");
    assert_eq!(config["model_provider"].as_str(), Some("zai"), "{config}");
    assert_eq!(
        config["model_catalog_json"].as_str(),
        Some("models.json"),
        "{config}"
    );
    let servers = config["mcp_servers"].as_table().unwrap();
    assert_eq!(
        servers.keys().collect::<Vec<_>>(),
        ["base", "overlay"],
        "tables merge key by key: {config}"
    );
    assert_eq!(config["tui"]["notifications"].as_bool(), Some(true));
    assert_eq!(
        std::fs::read_to_string(home.path().join("config.toml")).unwrap(),
        base,
        "the user's own configuration stays untouched"
    );

    profile.codex_profile = Some("missing".to_owned());
    let refusal = format!("{:#}", profile.ensure_ready("codex-missing").unwrap_err());
    assert!(refusal.contains("missing.config.toml"), "{refusal}");
    let staged = tempfile::tempdir().unwrap();
    assert!(
        stage_profile(
            &profile,
            &mj_core::skills::SkillSources::for_home(&profile.home),
            staged.path()
        )
        .is_err()
    );
}

// Hard-won: ee59e57: a valid profile catalog key caused validation failure and a duplicate staged key
#[test]
fn a_profile_authored_catalog_is_discarded_and_the_staged_key_replaces_its_own() {
    let home = tempfile::tempdir().unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = deepseek_profile(home.path());
    // A catalog of the profile's own, named the way Codex names one.
    std::fs::write(
        home.path().join("mine.models.json"),
        r#"{"models":[
            {"slug":"deepseek-v4-pro","supported_reasoning_levels":["low","high","max"]},
            {"slug":"deepseek-private","display_name":"DeepSeek Private"}
        ]}"#,
    )
    .unwrap();
    let authored = format!(
        "model_catalog_json = \"mine.models.json\"\n{}",
        std::fs::read_to_string(home.path().join("config.toml")).unwrap()
    );
    std::fs::write(home.path().join("config.toml"), &authored).unwrap();

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    stage_codex_catalog(
        "deepseek",
        &profile,
        staged.path(),
        &|_, _| Ok(DEEPSEEK_LIST.as_bytes().to_vec()),
        &IsolatedCatalogCache::default(),
    )
    .expect("a profile-authored catalog is merged, not refused");

    let catalog =
        mj_core::codex_catalog::parse(&std::fs::read(staged.path().join("models.json")).unwrap())
            .unwrap();
    assert_eq!(
        catalog.slugs(),
        ["deepseek-flash", "deepseek-v4-pro"],
        "the file named by model_catalog_json is ignored; only the provider's list and the profile's models.json shape the staged catalog"
    );
    let config = std::fs::read_to_string(staged.path().join("config.toml")).unwrap();
    assert_eq!(
        config.matches("model_catalog_json").count(),
        1,
        "the staged copy has one key, not a duplicate Codex would reject: {config}"
    );
    assert!(
        config.contains("model_catalog_json = \"models.json\""),
        "{config}"
    );
    assert!(
        !config.contains("mine.models.json"),
        "no staged key points into the profile's own home: {config}"
    );
    assert_eq!(
        std::fs::read_to_string(home.path().join("config.toml")).unwrap(),
        authored,
        "the profile's own file is never modified"
    );
}

#[test]
fn a_failed_catalog_fetch_falls_back_to_the_last_cached_catalog() {
    let home = tempfile::tempdir().unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = zai_profile(home.path());
    let cache = IsolatedCatalogCache::default();

    stage_codex_catalog(
        "glm",
        &profile,
        staged.path(),
        &|_, _| Ok(ZAI_CATALOG.as_bytes().to_vec()),
        &cache,
    )
    .unwrap();
    std::fs::remove_file(staged.path().join("models.json")).unwrap();

    stage_codex_catalog(
        "glm",
        &profile,
        staged.path(),
        &|_, _| bail!("the provider is unreachable"),
        &cache,
    )
    .expect("a provider outage must not block a launch");
    let catalog =
        mj_core::codex_catalog::parse(&std::fs::read(staged.path().join("models.json")).unwrap())
            .unwrap();
    assert_eq!(catalog.slugs(), ["glm-5.3", "glm-5.3-flash"]);

    // With nothing cached for a different provider, the launch fails and
    // says which profile and URL could not be reached.
    let error = stage_codex_catalog(
        "glm",
        &profile,
        staged.path(),
        &|_, _| bail!("the provider is unreachable"),
        &IsolatedCatalogCache::default(),
    )
    .expect_err("no catalog and no cache cannot launch")
    .to_string();
    assert!(error.contains("glm"), "{error}");
    assert!(error.contains("https://api.z.ai/api/v1/models"), "{error}");
}

// Hard-won: 55b8ea7: provider catalog and discovered model rows evicted each other from SQLite
const DEEPSEEK_CONFIG: &str = "model = \"deepseek-v4-pro\"\n\
                               model_provider = \"deepseek\"\n\
                               \n\
                               [model_providers.deepseek]\n\
                               base_url = \"https://api.deepseek.com/v1\"\n\
                               env_key = \"DEEPSEEK_API_KEY\"\n\
                               wire_api = \"responses\"\n";

const DEEPSEEK_LIST: &str = r#"{"object":"list","data":[
    {"id":"deepseek-flash","object":"model","owned_by":"deepseek"},
    {"id":"deepseek-v4-pro","object":"model","owned_by":"deepseek"}
]}"#;

fn deepseek_profile(home: &Path) -> mj_core::config::HarnessProfile {
    std::fs::write(home.join("config.toml"), DEEPSEEK_CONFIG).unwrap();
    mj_core::config::HarnessProfile {
        third_party_models: true,
        enabled: true,
        kind: mj_core::config::HarnessKind::Codex,
        home: home.to_path_buf(),
        environment: BTreeMap::from([("DEEPSEEK_API_KEY".to_owned(), "deepseek-key".to_owned())])
            .into(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        codex_profile: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
    }
}

fn stage_catalog_for(
    profile: &mj_core::config::HarnessProfile,
    body: &str,
    staged: &Path,
) -> Result<mj_core::codex_catalog::CodexCatalog> {
    stage_codex_catalog(
        "deepseek",
        profile,
        staged,
        &|_, _| Ok(body.as_bytes().to_vec()),
        &IsolatedCatalogCache::default(),
    )?;
    mj_core::codex_catalog::parse(&std::fs::read(staged.join("models.json")).unwrap())
}

#[test]
fn a_plain_model_list_becomes_a_catalog_the_profiles_overrides_refine() {
    let home = tempfile::tempdir().unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = deepseek_profile(home.path());
    std::fs::write(
        home.path().join("models.json"),
        r#"{"models":[
            {"slug":"deepseek-v4-pro","supported_reasoning_levels":["low","high"]},
            {"slug":"deepseek-preview","display_name":"DeepSeek Preview"}
        ]}"#,
    )
    .unwrap();

    let catalog = stage_catalog_for(&profile, DEEPSEEK_LIST, staged.path())
        .expect("an OpenAI-format model list stages a catalog");

    assert_eq!(
        catalog.slugs(),
        ["deepseek-flash", "deepseek-v4-pro", "deepseek-preview"],
        "the override adds a model the provider's list omits"
    );
    assert_eq!(
        catalog.models[1]["supported_reasoning_levels"],
        serde_json::json!(["low", "high"]),
        "the override gives the translated entry its reasoning levels"
    );
    assert_eq!(
        catalog.models[0]["auto_review_model_override"],
        serde_json::Value::from("deepseek-flash"),
        "the newest flash model reviews by default"
    );
}

// Hard-won: #1267: an inline `experimental_bearer_token` provider was skipped
// for catalog staging, so no models.json and no guardian reviewer were staged.
#[test]
fn an_inline_token_provider_stages_its_catalog_and_guardian_reviewer() {
    let home = tempfile::tempdir().unwrap();
    let staged = tempfile::tempdir().unwrap();
    std::fs::write(
        home.path().join("config.toml"),
        "model = \"deepseek-flash\"\n\
         model_provider = \"deepseek\"\n\
         \n\
         [model_providers.deepseek]\n\
         base_url = \"https://api.deepseek.com/v1\"\n\
         experimental_bearer_token = \"inline-deepseek-key\"\n\
         wire_api = \"responses\"\n",
    )
    .unwrap();
    // No `env_key` and an empty environment: the key is only in `config.toml`.
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Codex,
            home.path().to_path_buf(),
        )
    };
    let asked = std::cell::RefCell::new(Vec::new());

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    stage_codex_catalog(
        "deepseek-inline",
        &profile,
        staged.path(),
        &|url, key| {
            asked.borrow_mut().push((url.to_owned(), key.to_owned()));
            Ok(DEEPSEEK_LIST.as_bytes().to_vec())
        },
        &IsolatedCatalogCache::default(),
    )
    .unwrap();

    assert_eq!(
        asked.into_inner(),
        vec![(
            "https://api.deepseek.com/v1/models".to_owned(),
            "inline-deepseek-key".to_owned()
        )],
        "the provider's own catalog is fetched with the inline key"
    );
    let catalog =
        mj_core::codex_catalog::parse(&std::fs::read(staged.path().join("models.json")).unwrap())
            .unwrap();
    assert_eq!(
        catalog.models[0]["auto_review_model_override"],
        serde_json::Value::from("deepseek-flash"),
        "the guardian reviewer is stamped for an inline-token profile too"
    );
    let staged_config = std::fs::read_to_string(staged.path().join("config.toml")).unwrap();
    assert!(
        staged_config.contains("model_catalog_json = \"models.json\""),
        "the staged configuration points at the staged catalog: {staged_config}"
    );
    assert!(
        staged_config.contains("experimental_bearer_token = \"inline-deepseek-key\""),
        "the staged home still carries the key the session authenticates with: {staged_config}"
    );
}

#[test]
fn stage_grok_profile_copies_authentication_and_agent_identity() {
    let home = tempfile::tempdir().unwrap();
    std::fs::write(
        home.path().join("auth.json"),
        "{\"https://auth.x.ai::1\":{}}",
    )
    .unwrap();
    std::fs::write(home.path().join("agent_id"), "stable-agent-id").unwrap();
    std::fs::write(home.path().join("config.toml"), "model = \"grok-4.6\"\n").unwrap();
    // Native session storage is checkpointed, never staged.
    std::fs::create_dir(home.path().join("sessions")).unwrap();
    std::fs::write(home.path().join("sessions/session_search.sqlite"), "x").unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Grok,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();

    assert_eq!(
        std::fs::read_to_string(staged.path().join("agent_id")).unwrap(),
        "stable-agent-id"
    );
    assert!(staged.path().join("auth.json").is_file());
    assert!(staged.path().join("config.toml").is_file());
    assert!(!staged.path().join("sessions").exists());
}
#[test]
fn stage_claude_profile_preserves_rollout_identity() {
    let home = tempfile::tempdir().unwrap();
    let identity = r#"{
            "machineID": "stable-machine",
            "userID": "stable-user",
            "cachedGrowthBookFeatures": {
                "tengu_velvet_mallet_fable_5": true
            }
        }"#;
    std::fs::write(home.path().join(".claude.json"), identity).unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();

    assert_eq!(
        std::fs::read_to_string(staged.path().join(".claude.json")).unwrap(),
        identity
    );
}

#[cfg(unix)]
// Hard-won: c607200: symlinked Claude settings and instructions were silently dropped
#[test]
fn stage_claude_profile_follows_symlinked_entries() {
    let outside = tempfile::tempdir().unwrap();
    std::fs::write(outside.path().join("settings.json"), "{\"model\":\"opus\"}").unwrap();
    std::fs::write(outside.path().join("CLAUDE.md"), "# linked instructions\n").unwrap();
    let skills = outside.path().join("skills");
    std::fs::create_dir_all(skills.join("review")).unwrap();
    std::fs::write(skills.join("review/SKILL.md"), "review skill\n").unwrap();
    // A dangling link inside a copied tree must not fail staging.
    std::os::unix::fs::symlink(outside.path().join("missing"), skills.join("dangling.md")).unwrap();

    let home = tempfile::tempdir().unwrap();
    std::os::unix::fs::symlink(
        outside.path().join("settings.json"),
        home.path().join("settings.json"),
    )
    .unwrap();
    std::os::unix::fs::symlink(
        outside.path().join("CLAUDE.md"),
        home.path().join("CLAUDE.md"),
    )
    .unwrap();
    std::os::unix::fs::symlink(&skills, home.path().join("skills")).unwrap();

    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();

    for (relative, contents) in [
        ("settings.json", "{\"model\":\"opus\"}"),
        ("CLAUDE.md", "# linked instructions\n"),
        ("skills/review/SKILL.md", "review skill\n"),
    ] {
        let path = staged.path().join(relative);
        let metadata = std::fs::symlink_metadata(&path).unwrap();
        assert!(
            metadata.file_type().is_file(),
            "{relative} should be staged as a regular file"
        );
        assert_eq!(std::fs::read_to_string(&path).unwrap(), contents);
    }
    assert!(!staged.path().join("skills/dangling.md").exists());
}

#[test]
fn staging_reproduces_the_skills_tree_the_sync_will_push() {
    // The launch stage and the credential sync must agree byte for byte:
    // the first reconciliation replaces the whole tree, so a stage the sync
    // does not reproduce would have its managed skills wiped a minute later.
    let home = tempfile::tempdir().unwrap();
    std::fs::create_dir_all(home.path().join("skills/review")).unwrap();
    std::fs::write(home.path().join("skills/review/SKILL.md"), "review skill\n").unwrap();
    std::fs::create_dir_all(home.path().join("skills/mj")).unwrap();
    std::fs::write(home.path().join("skills/mj/SKILL.md"), "the user's own\n").unwrap();

    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    stage_managed_skills(
        profile.kind,
        staged.path(),
        mj_core::skills::SkillsScope::Localhost,
    )
    .unwrap();

    let expected = mj_core::skills::session_skills(
        profile.kind,
        home.path(),
        mj_core::skills::SkillsArchiveFormat::Gzip,
        mj_core::skills::SkillsScope::Localhost,
    )
    .unwrap();
    let installed = mj_core::skills::collect_skills(profile.kind, staged.path()).unwrap();
    assert_eq!(installed.fingerprint(), expected.fingerprint());
    assert_eq!(installed, expected);
    assert_eq!(
        std::fs::read_to_string(staged.path().join("skills/review/SKILL.md")).unwrap(),
        "review skill\n"
    );
    assert_ne!(
        std::fs::read_to_string(staged.path().join("skills/mj/SKILL.md")).unwrap(),
        "the user's own\n"
    );
}

#[test]
fn isolated_profile_staging_removes_the_host_cli_skill_and_matches_sync() {
    for kind in HarnessKind::ALL {
        let home = tempfile::tempdir().unwrap();
        let directory = mj_core::skills::mj_skill_directory(kind);
        let mj = home.path().join(&directory);
        std::fs::create_dir_all(mj.join("references")).unwrap();
        std::fs::write(mj.join("SKILL.md"), "old mj").unwrap();
        std::fs::write(mj.join("references/old.md"), "old reference").unwrap();
        let other = home
            .path()
            .join(kind.synced_skill_dirs()[0])
            .join("review/SKILL.md");
        std::fs::create_dir_all(other.parent().unwrap()).unwrap();
        std::fs::write(&other, "review").unwrap();
        let mut profile = zai_profile(home.path());
        profile.kind = kind;
        let stage = tempfile::tempdir().unwrap();
        stage_profile(
            &profile,
            &mj_core::skills::SkillSources::for_home(&profile.home),
            stage.path(),
        )
        .unwrap();
        stage_managed_skills(kind, stage.path(), mj_core::skills::SkillsScope::Isolated).unwrap();
        assert!(!stage.path().join(&directory).exists(), "{kind:?}");
        let installed = mj_core::skills::collect_skills(kind, stage.path()).unwrap();
        let expected = mj_core::skills::session_skills(
            kind,
            home.path(),
            mj_core::skills::SkillsArchiveFormat::Gzip,
            mj_core::skills::SkillsScope::Isolated,
        )
        .unwrap();
        assert_eq!(installed, expected, "{kind:?}");
        assert_eq!(
            std::fs::read(stage.path().join(other.strip_prefix(home.path()).unwrap())).unwrap(),
            b"review"
        );
    }
}

/// Claude Code provisions `skills/synced/` from the user's claude.ai account,
/// and keeps `skills/.trash/`, in whatever home it runs from, the session's
/// included; the Codex CLI does the same with its built-in skills in
/// `skills/.system/`. Launch leaves these to the harness rather than copying
/// them into every session (4 MB of them for Claude on the launch host).
#[test]
fn staging_leaves_harness_owned_skills_to_the_harness() {
    use mj_core::config::HarnessKind;
    for kind in HarnessKind::ALL {
        let owned: &[&str] = match kind {
            HarnessKind::Claude => &[
                "skills/synced/.bucket-org_user",
                "skills/synced/org_user/manifest.json",
                "skills/synced/org_user/docx/SKILL.md",
                "skills/.trash/1789646711611/pdf/SKILL.md",
            ],
            HarnessKind::Codex => &[
                "skills/.system/.codex-system-skills.marker",
                "skills/.system/imagegen/SKILL.md",
            ],
            HarnessKind::Kimi
            | HarnessKind::Grok
            | HarnessKind::Muse
            | HarnessKind::MuseNative
            | HarnessKind::OpenCode
            | HarnessKind::Dsh
            | HarnessKind::Antigravity
            | HarnessKind::Mcode => &[],
        };
        let home = tempfile::tempdir().unwrap();
        let skill = format!("{}/review/SKILL.md", kind.synced_skill_dirs()[0]);
        for relative in std::iter::once(skill.as_str()).chain(owned.iter().copied()) {
            let path = home.path().join(relative);
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            std::fs::write(path, format!("{relative}\n")).unwrap();
        }

        let staged = tempfile::tempdir().unwrap();
        let profile = mj_core::config::HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            codex_profile: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            ..mj_core::config::HarnessProfile::new(kind, home.path().to_path_buf())
        };

        stage_profile(
            &profile,
            &mj_core::skills::SkillSources::for_home(&profile.home),
            staged.path(),
        )
        .unwrap();
        stage_managed_skills(
            profile.kind,
            staged.path(),
            mj_core::skills::SkillsScope::Localhost,
        )
        .unwrap();

        assert_eq!(
            std::fs::read_to_string(staged.path().join(&skill)).unwrap(),
            format!("{skill}\n"),
            "{kind:?}"
        );
        for path in kind.harness_owned_skill_paths() {
            assert!(
                owned
                    .iter()
                    .any(|relative| relative.starts_with(&format!("{path}/"))),
                "no test file under {kind:?} {path}"
            );
            assert!(!staged.path().join(path).exists(), "{kind:?} {path}");
        }
        for relative in owned {
            assert!(
                !staged.path().join(relative).exists(),
                "{kind:?} {relative}"
            );
        }
        let expected = mj_core::skills::session_skills(
            profile.kind,
            home.path(),
            mj_core::skills::SkillsArchiveFormat::Gzip,
            mj_core::skills::SkillsScope::Localhost,
        )
        .unwrap();
        let installed = mj_core::skills::collect_skills(profile.kind, staged.path()).unwrap();
        assert_eq!(installed, expected, "{kind:?}");
    }
}

/// Launch finding R4-8: a profile home linked `skills/tufte-viz` from
/// elsewhere, and the linked skill held a 2.2 MB demo. Staging copied both
/// through the link; the session's worker then failed every skills poll on the
/// large file, and the sync's own copy of the home did not read through the
/// link at all. Stage and sync now agree, so the first sync neither fails nor
/// removes the linked skill. A large file that compresses under the per-file
/// limit is part of both archives; an incompressible file stays staged but is not synced.
#[cfg(unix)]
// Hard-won: 17a0618: a linked oversized skill made worker sync fail repeatedly
#[test]
fn staging_and_sync_agree_on_linked_and_oversized_skills() {
    let outside = tempfile::tempdir().unwrap();
    std::fs::create_dir_all(outside.path().join("viz/demos")).unwrap();
    std::fs::write(outside.path().join("viz/SKILL.md"), "viz skill\n").unwrap();
    std::fs::write(
        outside.path().join("viz/demos/sunspot-pretty.html"),
        "<tr><td>1749-01</td><td>96.7</td></tr>\n".repeat(60_000),
    )
    .unwrap();
    let mut incompressible =
        vec![0; usize::try_from(mj_core::skills::MAX_SKILLS_FILE_BYTES).unwrap() + 200_000];
    getrandom::fill(&mut incompressible).unwrap();
    std::fs::write(outside.path().join("viz/demos/large.bin"), incompressible).unwrap();
    let home = tempfile::tempdir().unwrap();
    std::fs::create_dir_all(home.path().join("skills/review")).unwrap();
    std::fs::write(home.path().join("skills/review/SKILL.md"), "review skill\n").unwrap();
    std::os::unix::fs::symlink(outside.path().join("viz"), home.path().join("skills/viz")).unwrap();

    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    stage_managed_skills(
        profile.kind,
        staged.path(),
        mj_core::skills::SkillsScope::Localhost,
    )
    .unwrap();

    let expected = mj_core::skills::session_skills(
        profile.kind,
        home.path(),
        mj_core::skills::SkillsArchiveFormat::Gzip,
        mj_core::skills::SkillsScope::Localhost,
    )
    .unwrap();
    assert!(staged.path().join("skills/viz/demos/large.bin").is_file());
    let installed = mj_core::skills::collect_skills(profile.kind, staged.path()).unwrap();
    assert_eq!(installed, expected);
    assert!(
        expected
            .entries()
            .iter()
            .any(|entry| entry.path == "skills/viz/SKILL.md"),
        "the linked skill is part of the canonical tree"
    );
    assert!(
        expected
            .entries()
            .iter()
            .any(|entry| entry.path == "skills/viz/demos/sunspot-pretty.html"),
        "the large page compresses under the limit and is part of both sides"
    );
    assert!(
        !expected
            .entries()
            .iter()
            .any(|entry| entry.path == "skills/viz/demos/large.bin"),
        "the oversized file is left out of both sides"
    );
}

#[cfg(unix)]
#[test]
fn stage_claude_profile_skips_dangling_allowlist_symlinks() {
    let outside = tempfile::tempdir().unwrap();
    let home = tempfile::tempdir().unwrap();
    std::os::unix::fs::symlink(
        outside.path().join("missing"),
        home.path().join("CLAUDE.md"),
    )
    .unwrap();
    std::fs::write(home.path().join("settings.json"), "{}").unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();

    assert!(!staged.path().join("CLAUDE.md").exists());
    assert!(staged.path().join("settings.json").is_file());
}

/// `[jev] enabled = false` reaches the worker as its launch environment and
/// takes the Jev key out of both the worker's and the harness's environment.
#[test]
fn the_jev_switch_reaches_the_worker_and_removes_the_key() {
    let home = tempfile::tempdir().unwrap();
    let profile = zai_profile(home.path());
    let session_id = "0123456789abcdef0123456789abcdef";
    let workspace = targets::new_container_workspace(session_id).unwrap();
    let bundle = crate::database::test_fixtures::local_bundle(Path::new("/src/project"));
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: targets::resource_name(session_id).unwrap(),
        workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
    };
    let template = mj_core::config::TargetTemplate::LocalPodman {
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let mut session = crate::database::test_fixtures::checkpoint_test_session(session_id);
    session.harness_kind = HarnessKind::Codex;
    session.last_profile = "glm".into();
    session.project_directory = None;
    session.container_workspace = Some(workspace.clone());
    let mut launch = worker_launch_config(
        &session,
        &profile,
        Some(&bundle),
        &locator,
        LaunchWorkspace {
            session_id,
            container: Some(&workspace),
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &mj_core::state::TargetRuntimeSettings::from(&template),
        &mj_core::config::Config::default(),
    )
    .unwrap()
    .0;
    let mut on = launch.clone();
    apply_jev_settings(&mut on, &Default::default());
    assert_eq!(on.target_environment, launch.target_environment);
    assert_eq!(on.environment, launch.environment);

    use mj_core::config::{EnvironmentValue, JevConfig, SecretResolver, with_secret_resolver};
    let resolver = SecretResolver::fixed(
        Default::default(),
        [("FASTINO".into(), "personal-key".into())].into(),
    );
    let mut config = JevConfig {
        enabled: true,
        fastino_key: Some(EnvironmentValue::FromSecret("FASTINO".into())),
    };
    with_secret_resolver(resolver, || apply_jev_settings(&mut launch, &config));
    assert_eq!(
        launch
            .target_environment
            .get(mj_core::jev::FASTINO_KEY_ENVIRONMENT)
            .map(String::as_str),
        Some("personal-key")
    );
    assert!(
        !launch
            .environment
            .contains_key(mj_core::jev::FASTINO_KEY_ENVIRONMENT)
    );

    config.enabled = false;
    apply_jev_settings(&mut launch, &config);
    for environment in [&launch.target_environment, &launch.environment] {
        assert!(!environment.contains_key(mj_core::jev::FASTINO_KEY_ENVIRONMENT));
        assert_eq!(
            environment.get(mj_core::jev::DISABLED_ENVIRONMENT),
            Some(&"1".to_owned())
        );
    }
}

#[test]
fn installing_the_build_cache_places_marked_session_mbx_shims_on_the_session_path() {
    #[derive(Default)]
    struct RecordingExecutor {
        commands: std::sync::Mutex<Vec<String>>,
    }

    impl RecordingExecutor {
        fn commands(&self) -> Vec<String> {
            self.commands.lock().unwrap().clone()
        }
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
            self.commands.lock().unwrap().push(format!(
                "{} {}",
                command.program,
                command.args.join(" ")
            ));
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    let executor = RecordingExecutor::default();
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "hel-session".into(),
        workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
    };

    install_mbx_shims(
        &executor,
        &locator,
        "/home/hel/.hel/worker",
        Path::new("/home/hel/.hel/worker/mbx"),
    )
    .unwrap();

    let commands = executor.commands();
    let shim = commands
        .iter()
        .find(|line| line.contains("MBX_CARGO_SHIM_MODE=1"))
        .expect("the supported mbx Cargo launcher is written in the container");
    assert!(
        shim.contains("MBX_CARGO_SHIM_PATH=$(command -v \"$0\")"),
        "{shim}"
    );
    assert!(shim.contains("# mjolnir-mbx-shim"), "{shim}");
    assert!(
        shim.matches("exec '/home/hel/.hel/worker/mbx' \"$@\"")
            .count()
            == 2,
        "both wrappers execute the session's private mbx: {shim}"
    );
    assert!(!commands.iter().any(|line| line.contains(" cp ")));
    assert!(
        commands.iter().all(|line| !line.contains(".mjolnir")),
        "nothing refers to the shared cache mount: {commands:#?}"
    );
}

#[test]
fn container_mbx_version_must_match_the_staged_copy_before_shim_installation() {
    #[derive(Default)]
    struct VersionExecutor {
        commands: std::sync::Mutex<Vec<String>>,
    }

    impl CommandExecutor for VersionExecutor {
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
            self.commands.lock().unwrap().push(format!(
                "{} {}",
                command.program,
                command.args.join(" ")
            ));
            Ok(CommandOutput {
                status: 0,
                stdout: b"mbx 1.23.0".to_vec(),
                stderr: Vec::new(),
            })
        }
    }

    let executor = VersionExecutor::default();
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "hel-session".into(),
        workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
    };
    let error = verify_mbx_binary(
        &executor,
        &locator,
        Path::new("/var/lib/hel/workers/session/mbx"),
        "1.22.0",
    )
    .unwrap_err();
    assert!(error.to_string().contains("container reports mbx 1.23.0"));
    let commands = executor.commands.lock().unwrap();
    assert_eq!(commands.len(), 1);
    assert!(
        commands[0].contains("podman exec hel-session /var/lib/hel/workers/session/mbx --version")
    );
}
/// A Codex profile whose `auth.json` records this `auth_mode`, and whose own
/// environment sets an API key.
fn codex_login_profile(home: &Path, auth_mode: &str) -> mj_core::config::HarnessProfile {
    std::fs::write(
        home.join("auth.json"),
        serde_json::json!({"auth_mode": auth_mode, "OPENAI_API_KEY": null}).to_string(),
    )
    .unwrap();
    mj_core::config::HarnessProfile {
        third_party_models: true,
        enabled: true,
        kind: HarnessKind::Codex,
        home: home.to_path_buf(),
        environment: BTreeMap::from([
            ("OPENAI_API_KEY".to_owned(), "sk-svcacct-profile".to_owned()),
            ("PROFILE_SETTING".to_owned(), "kept".to_owned()),
        ])
        .into(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        codex_profile: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
    }
}

/// The launch config of one session of `profile` on this machine, in its own
/// container, and as a sub-agent child in its parent's container. Every target
/// sets `CODEX_API_KEY` and `OPENAI_BASE_URL` in its own environment.
fn launches_on_every_target(
    profile: &mj_core::config::HarnessProfile,
) -> Vec<(&'static str, mj_core::worker_launch::WorkerLaunchConfig)> {
    let parent_id = "0123456789abcdef0123456789abcdef";
    let child_id = "1123456789abcdef0123456789abcdef";
    let parent_workspace = targets::new_container_workspace(parent_id).unwrap();
    let bundle = crate::database::test_fixtures::local_bundle(Path::new("/src/project"));
    let container = mj_core::config::TargetTemplate::LocalPodman {
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let with_target_keys = |template: &mj_core::config::TargetTemplate| {
        let mut settings = mj_core::state::TargetRuntimeSettings::from(template);
        settings
            .environment
            .insert("CODEX_API_KEY".into(), "sk-target".into());
        settings.environment.insert(
            "OPENAI_BASE_URL".into(),
            "https://example.invalid/v1".into(),
        );
        settings
    };

    let project = tempfile::tempdir().unwrap();
    let mut local = crate::database::test_fixtures::checkpoint_test_session(parent_id);
    local.target_template_id = "localhost".into();
    local.project_directory = Some(project.path().to_path_buf());
    let local_root = format!("/home/me/.local/share/hel/workers/{parent_id}");
    local.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: local_root.clone().into(),
    }));
    let localhost = worker_launch_config(
        &local,
        profile,
        None,
        &targets::TargetLocator::LocalBare {
            worker_root: local_root,
        },
        LaunchWorkspace {
            session_id: parent_id,
            container: None,
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &with_target_keys(&mj_core::config::TargetTemplate::LocalBare),
        &mj_core::config::Config::default(),
    )
    .unwrap()
    .0;

    let mut parent = crate::database::test_fixtures::checkpoint_test_session(parent_id);
    parent.project_directory = None;
    parent.container_workspace = Some(parent_workspace.clone());
    let in_container = worker_launch_config(
        &parent,
        profile,
        Some(&bundle),
        &targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: targets::resource_name(parent_id).unwrap(),
            workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
        },
        LaunchWorkspace {
            session_id: parent_id,
            container: Some(&parent_workspace),
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &with_target_keys(&container),
        &mj_core::config::Config::default(),
    )
    .unwrap()
    .0;

    let mut child = crate::database::test_fixtures::checkpoint_test_session(child_id);
    child.project_directory = None;
    child.container_workspace = Some(parent_workspace.clone());
    let as_child = worker_launch_config(
        &child,
        profile,
        Some(&bundle),
        &targets::TargetLocator::LocalPodman {
            borrowed_from: Some(parent_id.into()),
            container_id: targets::resource_name(parent_id).unwrap(),
            workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
        },
        LaunchWorkspace {
            session_id: parent_id,
            container: Some(&parent_workspace),
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &with_target_keys(&container),
        &mj_core::config::Config::default(),
    )
    .unwrap()
    .0;
    vec![
        ("localhost", localhost),
        ("container", in_container),
        ("sub-agent", as_child),
    ]
}

#[test]
fn cpu_accounting_follows_container_placement_in_launch_config() {
    use mj_core::cpu_usage::CpuAccountingMode;
    let home = tempfile::tempdir().unwrap();
    let profile = codex_login_profile(home.path(), "chatgpt");
    for (target, launch) in launches_on_every_target(&profile) {
        let expected = match target {
            "localhost" => CpuAccountingMode::ProcessTree,
            "container" => CpuAccountingMode::Container,
            "sub-agent" => CpuAccountingMode::Container,
            _ => unreachable!(),
        };
        assert_eq!(launch.cpu_accounting, expected, "{target}");
    }
}

#[test]
fn podman_harnesses_inherit_container_home_and_claude_gets_the_sandbox_marker() {
    let home = tempfile::tempdir().unwrap();
    let codex = codex_login_profile(home.path(), "chatgpt");
    for (target, launch) in launches_on_every_target(&codex) {
        if target == "localhost" {
            assert!(!launch.environment.contains_key("HOME"));
            assert!(
                !launch
                    .environment
                    .contains_key(mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH)
            );
            continue;
        }
        assert!(!launch.target_environment.contains_key("HOME"), "{target}");
        assert!(!launch.environment.contains_key("HOME"), "{target}");
        assert_eq!(
            launch
                .target_environment
                .get(mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH)
                .map(String::as_str),
            Some("/home/hel/.gitconfig"),
            "{target}"
        );
        assert_eq!(
            launch
                .environment
                .get(mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH)
                .map(String::as_str),
            Some("/home/hel/.gitconfig"),
            "{target}"
        );
        assert!(!launch.environment.contains_key("IS_SANDBOX"), "{target}");
    }

    let claude = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(HarnessKind::Claude, home.path().to_path_buf())
    };
    for (target, launch) in launches_on_every_target(&claude) {
        if target == "localhost" {
            assert!(!launch.environment.contains_key("IS_SANDBOX"));
            continue;
        }
        assert!(!launch.environment.contains_key("HOME"), "{target}");
        assert_eq!(
            launch
                .environment
                .get(mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH)
                .map(String::as_str),
            Some("/home/hel/.gitconfig"),
            "{target}"
        );
        assert_eq!(launch.environment["IS_SANDBOX"], "1", "{target}");
    }

    // Hard-won: review of a13f351: Docker sessions on the root default image got no sandbox marker, so Claude refused to start.
    let parent_id = "0123456789abcdef0123456789abcdef";
    let workspace = targets::new_container_workspace(parent_id).unwrap();
    let mut session = crate::database::test_fixtures::checkpoint_test_session(parent_id);
    session.project_directory = None;
    session.container_workspace = Some(workspace.clone());
    let docker = mj_core::config::TargetTemplate::LocalDocker {
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: mj_core::config::DEFAULT_SESSION_IMAGE.to_owned(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let launch = worker_launch_config(
        &session,
        &claude,
        Some(&crate::database::test_fixtures::local_bundle(Path::new(
            "/src/project",
        ))),
        &targets::TargetLocator::LocalDocker {
            container_id: targets::resource_name(parent_id).unwrap(),
            borrowed_from: None,
        },
        LaunchWorkspace {
            session_id: parent_id,
            container: Some(&workspace),
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &mj_core::state::TargetRuntimeSettings::from(&docker),
        &mj_core::config::Config::default(),
    )
    .unwrap()
    .0;
    assert_eq!(launch.environment["IS_SANDBOX"], "1");
}

#[test]
fn a_cached_container_launch_pins_the_recorded_target_root_and_container_policy() {
    let home = tempfile::tempdir().unwrap();
    let profile = codex_login_profile(home.path(), "chatgpt");
    let session_id = "0123456789abcdef0123456789abcdef";
    let workspace = targets::new_container_workspace(session_id).unwrap();
    let docker = mj_core::config::TargetTemplate::LocalDocker {
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: mj_core::config::DEFAULT_SESSION_IMAGE.to_owned(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    // The root lies in the cache directory, so nothing extra is mounted, yet
    // the container still names it.
    for target_root in ["/srv/cache/views", "/mnt/slow/targets"] {
        let mut session = crate::database::test_fixtures::checkpoint_test_session(session_id);
        session.project_directory = None;
        session.container_workspace = Some(workspace.clone());
        session.build_cache = Some(mj_core::state::SessionBuildCache {
            host: "local".into(),
            directory: "/srv/cache".into(),
            max_size: None,
            target_root: Some(target_root.into()),
        });
        let launch = worker_launch_config(
            &session,
            &profile,
            Some(&crate::database::test_fixtures::local_bundle(Path::new(
                "/src/project",
            ))),
            &targets::TargetLocator::LocalDocker {
                container_id: targets::resource_name(session_id).unwrap(),
                borrowed_from: None,
            },
            LaunchWorkspace {
                session_id,
                container: Some(&workspace),
                parent_worktree: None,
                owner: None,
                working_directories: &[],
            },
            &mj_core::state::TargetRuntimeSettings::from(&docker),
            &mj_core::config::Config::default(),
        )
        .unwrap()
        .0;
        let environment = &launch.target_environment;
        assert_eq!(environment["MBX_TARGET_ROOT"], target_root);
        assert_eq!(environment["MBX_CACHE_DIR"], "/srv/cache");
        // One container-scoped snapshot, never a worker directory's.
        assert_eq!(environment["MJ_MBX_CONFIG_DIR"], "/var/lib/hel/mbx-config");
    }
}

#[test]
fn only_localhost_harnesses_receive_the_owning_daemons_configuration_paths() {
    let home = tempfile::tempdir().unwrap();
    let profile = codex_login_profile(home.path(), "chatgpt");
    for (target, launch) in launches_on_every_target(&profile) {
        if target == "localhost" {
            assert_eq!(
                launch.environment["MJ_CONFIG_DIR"],
                std::path::absolute(mj_core::config::ConfigLayout::current().root())
                    .unwrap()
                    .to_string_lossy()
            );
            assert_eq!(
                launch.environment["MJ_DATA_DIR"],
                std::path::absolute(DataLayout::current().root())
                    .unwrap()
                    .to_string_lossy()
            );
            assert_eq!(
                launch.environment.get("MJ_INSTANCE"),
                mj_core::config::instance_name().as_ref()
            );
        } else {
            for name in ["MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE"] {
                assert!(!launch.environment.contains_key(name), "{target}: {name}");
            }
        }
    }
}

/// #1160: eleven Codex children of a ChatGPT profile died on their first
/// request, some with a service-account API key the ChatGPT backend rejected.
/// A ChatGPT profile's harness environment carries no such key on any target,
/// and the launch tells the worker to remove the same variables from the
/// target's own login environment, which only the worker sees.
// Hard-won: c4e2838: shipped ChatGPT Codex children failed when an inherited API key reached chatgpt.com
#[test]
fn a_chatgpt_codex_launch_carries_no_api_key_on_any_target() {
    let home = tempfile::tempdir().unwrap();
    let profile = codex_login_profile(home.path(), "chatgpt");
    for (target, launch) in launches_on_every_target(&profile) {
        for name in mj_core::config::CODEX_CREDENTIAL_ENVIRONMENT {
            assert!(
                !launch.environment.contains_key(name),
                "{target}: the harness environment still sets {name}"
            );
        }
        assert_eq!(
            launch.excluded_environment,
            mj_core::config::CODEX_CREDENTIAL_ENVIRONMENT.map(str::to_owned),
            "{target}: the worker is not told what to remove"
        );
        assert_eq!(launch.environment["PROFILE_SETTING"], "kept", "{target}");
    }
}

/// A Codex profile that signs in with an API key keeps the variables that
/// carry it, whether `codex login --with-api-key` stored it or a custom
/// provider names it.
#[test]
fn an_api_key_codex_launch_keeps_its_key_on_every_target() {
    let home = tempfile::tempdir().unwrap();
    let fresh = mj_core::config::HarnessProfile::new(HarnessKind::Codex, home.path().to_owned());
    for (target, launch) in launches_on_every_target(&fresh) {
        assert_eq!(
            launch.environment.get("CODEX_API_KEY").map(String::as_str),
            Some("sk-target"),
            "{target}"
        );
        assert!(launch.excluded_environment.is_empty(), "{target}");
    }

    let home = tempfile::tempdir().unwrap();
    let profile = codex_login_profile(home.path(), "apikey");
    for (target, launch) in launches_on_every_target(&profile) {
        assert_eq!(
            launch.environment["OPENAI_API_KEY"], "sk-svcacct-profile",
            "{target}"
        );
        assert_eq!(launch.environment["CODEX_API_KEY"], "sk-target", "{target}");
        assert!(launch.excluded_environment.is_empty(), "{target}");
    }

    let home = tempfile::tempdir().unwrap();
    let profile = zai_profile(home.path());
    for (target, launch) in launches_on_every_target(&profile) {
        assert_eq!(
            launch.environment["ZAI_API_KEY"], "coding-plan-key",
            "{target}"
        );
        assert_eq!(launch.environment["CODEX_API_KEY"], "sk-target", "{target}");
        assert!(launch.excluded_environment.is_empty(), "{target}");
    }
}

#[test]
fn claude_provider_switches_control_keychain_staging_and_oauth() {
    use mj_accounts::claude_login::fake::FakeKeychain;
    use mj_core::config::HarnessHost;

    let home = tempfile::tempdir().unwrap();
    let profile =
        mj_core::config::HarnessProfile::new(HarnessKind::Claude, home.path().join("claude"));
    let staged = home.path().join("staged");
    std::fs::create_dir(&staged).unwrap();
    for (name, value, uses_oauth) in [
        ("ANTHROPIC_AUTH_TOKEN", "target-key", false),
        ("ANTHROPIC_API_KEY", "target-key", false),
        ("ANTHROPIC_API_KEY", " ", true),
        (mj_core::credentials::CLAUDE_OAUTH_TOKEN_ENV, " 	 ", true),
        ("CLAUDE_CODE_USE_VERTEX", "1", false),
        ("CLAUDE_CODE_USE_FOUNDRY", "1", false),
        ("CLAUDE_CODE_USE_BEDROCK", "false", true),
    ] {
        let environment = BTreeMap::from([
            (
                HarnessKind::Claude.home_env().to_owned(),
                staged.display().to_string(),
            ),
            (name.to_owned(), value.to_owned()),
        ]);
        let keychain = FakeKeychain::holding(br#"{"claudeAiOauth":{"accessToken":"keychain","refreshToken":"keychain-refresh","expiresAt":100}}"#);
        stage_claude_keychain_login(
            &profile,
            HarnessHost::MacOs,
            &staged,
            &environment,
            &keychain,
        )
        .unwrap();
        assert_eq!(
            mj_core::credentials::claude_oauth_login_path(&environment).is_some(),
            uses_oauth,
            "{name}={value} runtime OAuth"
        );
        assert_eq!(
            !keychain.calls().is_empty(),
            uses_oauth,
            "{name}={value} Keychain staging"
        );
    }
}

// Hard-won: #1385: selecting AWS_PROFILE did not provision credentials into isolated workers.
#[test]
fn a_bedrock_codex_launch_passes_aws_settings_to_every_target() {
    let home = tempfile::tempdir().unwrap();
    std::fs::write(
        home.path().join("config.toml"),
        "model = \"global.openai.gpt-6-luna\"\n\
         model_provider = \"amazon-bedrock-runtime\"\n\
         [model_providers.amazon-bedrock-runtime.aws]\n\
         region = \"us-east-1\"\n",
    )
    .unwrap();
    let aws_environment = BTreeMap::from([
        ("AWS_REGION".to_owned(), "us-east-1".to_owned()),
        ("AWS_DEFAULT_REGION".to_owned(), "us-east-1".to_owned()),
        ("AWS_PROFILE".to_owned(), "bedrock".to_owned()),
        (
            "AWS_CONFIG_FILE".to_owned(),
            "/home/hel/.aws/config".to_owned(),
        ),
        (
            "AWS_SHARED_CREDENTIALS_FILE".to_owned(),
            "/home/hel/.aws/credentials".to_owned(),
        ),
        ("AWS_EC2_METADATA_DISABLED".to_owned(), "false".to_owned()),
    ]);
    let profile = mj_core::config::HarnessProfile {
        environment: aws_environment.clone().into(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };

    for (target, launch) in launches_on_every_target(&profile) {
        for (name, value) in &aws_environment {
            assert_eq!(
                launch.environment.get(name),
                Some(value),
                "{target}: {name}"
            );
        }
        for name in mj_core::config::CODEX_CREDENTIAL_ENVIRONMENT {
            assert!(
                !launch.environment.contains_key(name),
                "{target}: inherited OpenAI key {name}"
            );
        }
        assert_eq!(
            launch.excluded_environment,
            mj_core::config::CODEX_CREDENTIAL_ENVIRONMENT.map(str::to_owned),
            "{target}"
        );
    }

    // A profile without its own target credential source must use the
    // controller-provisioned process provider in each isolated staged home.
    for kind in [HarnessKind::Claude, HarnessKind::Codex] {
        let mut profile = profile.clone();
        profile.kind = kind;
        profile.environment = BTreeMap::from([
            ("AWS_PROFILE".into(), "bedrock".into()),
            ("AWS_REGION".into(), "us-east-1".into()),
            ("CLAUDE_CODE_USE_BEDROCK".into(), " On ".into()),
        ])
        .into();
        for (target, launch) in launches_on_every_target(&profile) {
            let isolated = target != "localhost";
            assert_eq!(
                launch.environment.contains_key("AWS_CONFIG_FILE"),
                isolated,
                "{target}"
            );
            if isolated {
                assert_eq!(
                    launch.environment["AWS_CONFIG_FILE"],
                    mj_core::target_path::text(&mj_core::target_path::join(
                        &launch.harness_home,
                        Path::new("aws-config")
                    ))
                );
            }
        }
    }
}

/// #1160: a sub-agent child in its parent's container on a remote machine
/// runs from a staged home of its own, named after the child, and the
/// launch tells its worker which file there holds the login. That file is
/// where a credential sync push lands, so a login refreshed by `mj login`
/// reaches the child and not its parent's home.
#[test]
fn a_child_in_a_remote_container_takes_its_login_in_its_own_staged_home() {
    let home = tempfile::tempdir().unwrap();
    let profile = codex_login_profile(home.path(), "chatgpt");
    let parent_id = "0123456789abcdef0123456789abcdef";
    let child_id = "1123456789abcdef0123456789abcdef";
    let parent_workspace = targets::new_container_workspace(parent_id).unwrap();
    let bundle = crate::database::test_fixtures::local_bundle(Path::new("/src/project"));
    let mut child = crate::database::test_fixtures::checkpoint_test_session(child_id);
    child.last_profile = "codex4".into();
    child.project_directory = None;
    child.container_workspace = Some(parent_workspace.clone());
    let template = mj_core::config::TargetTemplate::SshPodman {
        ssh: mj_core::config::SshConnection {
            host: "morannon".into(),
            user: None,
            identity_file: None,
            extra_args: Vec::new(),
            os: Default::default(),
        },
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "ghcr.io/brokkai/mjolnir/session-base:latest".to_owned(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };

    let (launch, _, target_home) = worker_launch_config(
        &child,
        &profile,
        Some(&bundle),
        &targets::TargetLocator::SshPodman {
            borrowed_from: Some(parent_id.into()),
            ssh: SshTarget {
                destination: "morannon".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            container_id: "c".repeat(64),
            workspace_storage: Default::default(),
        },
        LaunchWorkspace {
            session_id: parent_id,
            container: Some(&parent_workspace),
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &mj_core::state::TargetRuntimeSettings::from(&template),
        &mj_core::config::Config::default(),
    )
    .unwrap();

    assert_eq!(launch.harness_home, PathBuf::from(&target_home));
    assert_eq!(
        launch
            .environment
            .get(mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH)
            .map(String::as_str),
        Some("/home/hel/.gitconfig")
    );
    assert_eq!(
        launch.harness_home,
        PathBuf::from(format!("/var/lib/hel/profiles/{child_id}")),
        "the child's staged home is its own, not its parent's"
    );
    assert_eq!(launch.environment["CODEX_HOME"], target_home);
    assert_eq!(launch.authentication_marker.as_deref(), Some("auth.json"));
    assert_eq!(
        launch.cwd,
        PathBuf::from(format!("/workspace/{parent_id}/project")),
        "the child works in its parent's checkout"
    );
}

#[test]
fn a_custom_provider_session_carries_its_key_and_runs_from_a_private_home() {
    let project = tempfile::tempdir().unwrap();
    let home = tempfile::tempdir().unwrap();
    let profile = zai_profile(home.path());
    let mut session = crate::database::test_fixtures::checkpoint_test_session("session-glm");
    session.harness_kind = HarnessKind::Codex;
    session.last_profile = "glm".into();
    session.target_template_id = "localhost".into();
    session.project_directory = Some(project.path().to_path_buf());
    session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: "/home/me/.local/share/hel/workers/session-glm".into(),
    }));

    let (launch, _, target_home) = worker_launch_config(
        &session,
        &profile,
        None,
        &targets::TargetLocator::LocalBare {
            worker_root: "/home/me/.local/share/hel/workers/session-glm".into(),
        },
        LaunchWorkspace {
            session_id: &session.id,
            container: None,
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &mj_core::state::TargetRuntimeSettings::from(&mj_core::config::TargetTemplate::LocalBare),
        &mj_core::config::Config::default(),
    )
    .unwrap();

    assert_eq!(launch.environment["ZAI_API_KEY"], "coding-plan-key");
    assert_eq!(launch.environment["CODEX_HOME"], target_home);
    assert_eq!(
        target_home, "/home/me/.local/share/hel/workers/session-glm/profile",
        "the session runs from the staged copy, not the user's profile home"
    );
    assert_eq!(
        launch.authentication_marker.as_deref(),
        Some("config.toml"),
        "the worker checks the Codex configuration, not a ChatGPT auth file"
    );
    // Guardian still applies: a raw local target keeps configured approvals.
    assert_eq!(
        launch.execution_policy,
        ExecutionPolicy::ConfiguredApprovals
    );
    assert_eq!(launch.environment["INITIAL_AGENT_MODE"], "agent");
}

fn staged_muse_settings(body: &str) -> (tempfile::TempDir, PathBuf) {
    let staged = tempfile::tempdir().unwrap();
    let path = staged.path().join("settings.json");
    std::fs::write(&path, body).unwrap();
    (staged, path)
}

// Hard-won: a24070f: Muse launches failed when staged settings retained the shipped :auto-review profile.
// Both policies stage `:ask-me`. Unconstrained Muse additionally runs
// `allowAll` approvals with auto-review off (plus `--disable-sandbox`), so
// no permission requests are emitted and the staged profile never matters.
#[test]
fn muse_staged_settings_replace_the_auto_review_profile_under_every_policy() {
    for (policy, profile) in [
        (ExecutionPolicy::Unconstrained, ":ask-me"),
        (ExecutionPolicy::ConfiguredApprovals, ":ask-me"),
    ] {
        let (staged, path) = staged_muse_settings(
            r#"{
                "schema_version": 1,
                "provider": "anthropic",
                "model": "muse-1",
                "tui": {"theme": "dark"},
                "permissions": {"schema_version": 1, "default_profile": ":auto-review"}
            }"#,
        );

        apply_staged_execution_setting(HarnessKind::Muse, policy, staged.path()).unwrap();

        let document: serde_json::Value =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert_eq!(document["provider"], "anthropic");
        assert_eq!(document["model"], "muse-1");
        assert_eq!(document["tui"]["theme"], "dark");
        assert_eq!(document["schema_version"], 1);
        assert_eq!(document["permissions"]["schema_version"], 1);
        assert_eq!(
            document["permissions"]["default_profile"], profile,
            "{policy:?}"
        );
    }
}

/// A raw local target keeps configured approvals for Muse: muse-acp's
/// auto-review is its guardian, and Muse keeps its sandbox.
// Hard-won: 4a9dcb5: raw local Muse sessions used a permission profile Muse serve refused
#[test]
fn raw_local_muse_launches_with_guardian_approvals() {
    let project = tempfile::tempdir().unwrap();
    let mut session = crate::database::test_fixtures::checkpoint_test_session("session-muse");
    session.harness_kind = HarnessKind::Muse;
    session.last_profile = "muse".into();
    session.target_template_id = "localhost".into();
    session.project_directory = Some(project.path().to_path_buf());
    session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: "/home/me/.local/share/hel/workers/session-muse".into(),
    }));
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(HarnessKind::Muse, PathBuf::from("/profiles/muse"))
    };

    let (launch, _, _) = worker_launch_config(
        &session,
        &profile,
        None,
        &targets::TargetLocator::LocalBare {
            worker_root: "/home/me/.local/share/hel/workers/session-muse".into(),
        },
        LaunchWorkspace {
            session_id: &session.id,
            container: None,
            parent_worktree: None,
            owner: None,
            working_directories: &[],
        },
        &mj_core::state::TargetRuntimeSettings::from(&mj_core::config::TargetTemplate::LocalBare),
        &mj_core::config::Config::default(),
    )
    .unwrap();

    assert_eq!(
        launch.execution_policy,
        ExecutionPolicy::ConfiguredApprovals
    );
    assert_eq!(launch.environment["MUSE_APPROVAL_MODE"], "promptUnmatched");
    assert!(!launch.environment.contains_key("MUSE_SERVE_ARGS"));
}

#[test]
fn stage_kimi_profile_preserves_device_identity() {
    let home = tempfile::tempdir().unwrap();
    std::fs::write(home.path().join("config.toml"), "default_model = \"k3\"\n").unwrap();
    std::fs::write(home.path().join("device_id"), "stable-device-id").unwrap();
    std::fs::create_dir(home.path().join("credentials")).unwrap();
    std::fs::write(
        home.path().join("credentials/kimi-code.json"),
        "{\"access_token\":\"secret\"}",
    )
    .unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Kimi,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();

    assert_eq!(
        std::fs::read_to_string(staged.path().join("device_id")).unwrap(),
        "stable-device-id"
    );
    assert!(staged.path().join("credentials/kimi-code.json").is_file());
}
#[test]
fn staged_kimi_profile_binds_history_tools_to_the_target_runtime() {
    let home = tempfile::tempdir().unwrap();
    let original = serde_json::json!({
        "mcpServers": {
            "user-server": {
                "command": "user-mcp",
                "args": ["serve"]
            }
        },
        "userSetting": true
    });
    let original_body = serde_json::to_vec_pretty(&original).unwrap();
    std::fs::write(home.path().join("mcp.json"), &original_body).unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Kimi,
            home.path().to_path_buf(),
        )
    };
    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: Some("/var/lib/hel/workers/session/control.sock".into()),
        project_key: "project".into(),
        root: "/var/lib/hel/profiles/session/projects/project/memory".into(),
        baseline_root: PathBuf::new(),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::HarnessProfile,
    };

    configure_kimi_history_mcp(
        staged.path(),
        "/var/lib/hel/workers/session",
        memory.history_socket.as_deref(),
    )
    .unwrap();

    let configured: serde_json::Value =
        serde_json::from_slice(&std::fs::read(staged.path().join("mcp.json")).unwrap()).unwrap();
    assert_eq!(configured["userSetting"], true);
    assert_eq!(
        configured["mcpServers"]["user-server"]["command"],
        "user-mcp"
    );
    assert_eq!(
        configured["mcpServers"]["mj-memory"],
        serde_json::json!({
            "transport": "stdio",
            "command": "/var/lib/hel/workers/session/hel",
            "args": [
                "worker",
                "memory-mcp",
                "--history-socket",
                "/var/lib/hel/workers/session/control.sock"
            ],
            "runtime_id": "local"
        })
    );
    assert_eq!(
        std::fs::read(home.path().join("mcp.json")).unwrap(),
        original_body,
        "the controller-side Kimi profile must remain unchanged"
    );
}

#[test]
fn staged_kimi_history_mcp_resolves_ssh_paths_from_target_home() {
    let staged = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: Some(".local/share/hel/workers/session/control.sock".into()),
        project_key: "project".into(),
        root: ".local/share/hel/profiles/session/projects/project/memory".into(),
        baseline_root: PathBuf::new(),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::HarnessProfile,
    };

    configure_kimi_history_mcp(
        staged.path(),
        ".local/share/hel/workers/session",
        memory.history_socket.as_deref(),
    )
    .unwrap();

    let configured: serde_json::Value =
        serde_json::from_slice(&std::fs::read(staged.path().join("mcp.json")).unwrap()).unwrap();
    let server = &configured["mcpServers"]["mj-memory"];
    assert_eq!(server["command"], "sh");
    assert_eq!(server["runtime_id"], "local");
    assert_eq!(
        server["args"],
        serde_json::json!([
            "-c",
            "exec \"$HOME/$1\" worker memory-mcp --history-socket \"$HOME/$2\"",
            "mj-memory",
            ".local/share/hel/workers/session/hel",
            ".local/share/hel/workers/session/control.sock"
        ])
    );
}
#[test]
fn kimi_guidance_uses_agents_md_without_mutating_the_system_override() {
    let home = tempfile::tempdir().unwrap();
    let system_override = "# Custom Kimi system prompt\n";
    std::fs::write(home.path().join("SYSTEM.md"), system_override).unwrap();
    let staged = tempfile::tempdir().unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Kimi,
            home.path().to_path_buf(),
        )
    };

    stage_profile(
        &profile,
        &mj_core::skills::SkillSources::for_home(&profile.home),
        staged.path(),
    )
    .unwrap();
    append_hel_target_environment(
        profile.kind,
        staged.path(),
        &targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: "container".into(),
            workspace_storage: Default::default(),
        },
    )
    .unwrap();

    assert_eq!(
        std::fs::read_to_string(staged.path().join("AGENTS.md")).unwrap(),
        MJ_CONTAINER_ENVIRONMENT
    );
    assert_eq!(
        std::fs::read_to_string(staged.path().join("SYSTEM.md")).unwrap(),
        system_override
    );
    assert!(!home.path().join("AGENTS.md").exists());
    assert_eq!(
        std::fs::read_to_string(home.path().join("SYSTEM.md")).unwrap(),
        system_override
    );
}

#[test]
fn container_attachment_guidance_matches_engine_permissions_and_harness_instruction_files() {
    struct MountExecutor;
    impl CommandExecutor for MountExecutor {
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
            assert_eq!(command.purpose, "inspect session container storage");
            assert!(command.args.iter().any(|arg| arg == "{{json .Mounts}}"));
            Ok(CommandOutput {
                status: 0,
                // Recorded from a disposable Podman container with ro/O/rw
                // mounts; only host paths have been normalized.
                stdout: include_bytes!("../../tests/fixtures/container-attachment-mounts.json")
                    .to_vec(),
                stderr: Vec::new(),
            })
        }
    }
    let attachments = [
        ("/reference", targets::MountAccess::Ro),
        ("/scratch", targets::MountAccess::Cow),
        ("/shared", targets::MountAccess::Rw),
    ]
    .map(|(destination, access)| targets::AdditionalMount {
        source: "/host/external".into(),
        destination: destination.into(),
        access,
    });
    let mut output = String::new();
    for (name, target, attachments) in [
        (
            "Podman",
            targets::TargetLocator::LocalPodman {
                borrowed_from: None,
                container_id: "container".into(),
                workspace_storage: Default::default(),
            },
            attachments.to_vec(),
        ),
        (
            "Docker with a downgraded overlay",
            targets::TargetLocator::LocalDocker {
                borrowed_from: None,
                container_id: "container".into(),
            },
            vec![targets::AdditionalMount {
                access: targets::MountAccess::Cow,
                ..attachments[0].clone()
            }],
        ),
        (
            "Apple container",
            targets::TargetLocator::AppleContainer {
                borrowed_from: None,
                container_id: "container".into(),
            },
            attachments.to_vec(),
        ),
        (
            "Container without external attachments",
            targets::TargetLocator::LocalDocker {
                borrowed_from: None,
                container_id: "container".into(),
            },
            Vec::new(),
        ),
    ] {
        let storage =
            targets::inspect_container_storage(&target, &attachments, &MountExecutor).unwrap();
        let mut expected = None;
        for harness in HarnessKind::ALL {
            let staged = tempfile::tempdir().unwrap();
            append_hel_target_environment(harness, staged.path(), &target).unwrap();
            append_container_storage_guidance(
                harness,
                staged.path(),
                &target,
                None,
                storage.managed_temporary_volume,
                &storage.attachments,
            )
            .unwrap();
            let text =
                std::fs::read_to_string(staged.path().join(harness.agent_instructions_file()))
                    .unwrap();
            if let Some(expected) = &expected {
                assert_eq!(&text, expected, "{harness:?}");
            } else {
                output.push_str(&format!("=== {name} ===\n{text}\n"));
                expected = Some(text);
            }
        }
    }
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "container-attachment-instructions",
        &output,
    );
}

#[test]
fn project_memory_replicas_are_session_private() {
    let key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef";
    assert_eq!(
        project_memory_replica_slug(key, "session-a"),
        "hel-0123456789abcdef-session-a"
    );
    assert_ne!(
        project_memory_replica_slug(key, "session-a"),
        project_memory_replica_slug(key, "session-b")
    );
}

/// Returns a fixed digest line for every command and records what it ran,
/// so a remote refresh can be driven without a real ssh host.
struct DigestExecutor {
    installed_line: String,
    commands: RefCell<Vec<CommandSpec>>,
}

impl CommandExecutor for DigestExecutor {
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
        Ok(CommandOutput {
            status: 0,
            stdout: self.installed_line.clone().into_bytes(),
            stderr: Vec::new(),
        })
    }
}

// The SshBare worker_root guard requires the workspace to end in the exact
// session ID, so build the locator around the session under test.
fn ssh_bare_locator(session_id: &str) -> targets::TargetLocator {
    targets::TargetLocator::SshBare {
        worker_id: None,
        ssh: SshTarget {
            destination: "user@host.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: format!("/srv/mj/{session_id}"),
    }
}

#[test]
fn remote_upgrade_prepares_managed_harness_without_touching_running_worker() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("hel");
    std::fs::write(&source, stamped_worker(b"managed harness worker")).unwrap();
    let session = "session-remote";
    let executor = DigestExecutor {
        installed_line: String::new(),
        commands: RefCell::new(Vec::new()),
    };
    let launch = WorkerLaunchConfig {
        parked_move: None,
        accepted_reload_operation_id: None,
        cpu_accounting: Default::default(),
        no_github_credentials: false,
        github_subscribe: false,
        oracle: false,
        orchestrator: false,
        orchestrators_enabled: false,
        initial_commands: Vec::new(),
        reviewer_launch: None,
        mcp_servers: Vec::new(),
        subagents: mj_core::subagent::SubagentPolicy::Native,
        handback_tool: false,
        subagent_kind: None,
        agent_mailboxes_enabled: true,
        subtle_subagents: true,
        initial_model: None,
        review_capture: false,
        review_trigger: Default::default(),
        goal_resume_request: Default::default(),
        target_environment: Default::default(),
        seed_image_environment: false,
        run_mode: Default::default(),
        suspend_capture: None,
        session_id: session.into(),
        harness: HarnessKind::Codex,
        harness_home: PathBuf::new(),
        authentication_marker: None,
        bridge_command: "ignored".into(),
        bridge_args: Vec::new(),
        harness_runtime: HarnessRuntimePolicy::Managed,
        environment: Default::default(),
        excluded_environment: Vec::new(),
        cwd: "/srv/mj/session-remote/project".into(),
        additional_directories: Vec::new(),
        writable_directories: Vec::new(),
        native_session_id: None,
        project_memory: None,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        claude_permission_mode: Default::default(),
        mjolnir_guardian: true,
        observe_policy: None,
    };

    // A host of its own, so no other test has claimed this store's collection.
    let locator = targets::TargetLocator::SshBare {
        worker_id: None,
        ssh: SshTarget {
            destination: "managed-harness-upgrade@host.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: format!("/srv/mj/{session}"),
    };
    prepare_managed_harness_for_upgrade(
        &executor,
        &locator,
        session,
        &WorkerInstall::Host(source),
        &launch,
    )
    .unwrap();

    let commands = executor.commands.borrow();
    let purposes = commands
        .iter()
        .map(|command| command.purpose.as_str())
        .collect::<Vec<_>>();
    assert_eq!(
        purposes,
        vec![
            "clear managed harness preparation staging",
            "create managed harness preparation staging",
            "remove stale private worker staging",
            "link shared Mjolnir worker into session",
            "stage managed harness launch configuration",
            "prepare exact managed harness",
            "remove managed harness preparation staging",
        ]
    );
    assert!(commands.iter().all(|command| {
        !command.purpose.contains("stop Mjolnir worker")
            && !command.purpose.contains("start Mjolnir worker")
            && !command
                .purpose
                .contains("install the current Mjolnir worker binary")
    }));
    let prepare = commands
        .iter()
        .find(|command| command.purpose == "prepare exact managed harness")
        .unwrap();
    let rendered = format!("{} {}", prepare.program, prepare.args.join(" "));
    assert!(rendered.contains("worker' 'prepare-harness' '--config'"));
}

#[test]
fn local_upgrade_preflight_uses_current_binary_and_preserves_launch_policy() {
    struct ConfigRecordingExecutor {
        command: RefCell<Option<CommandSpec>>,
        launch: RefCell<Option<WorkerLaunchConfig>>,
    }

    impl CommandExecutor for ConfigRecordingExecutor {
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
            let config_path = command
                .args
                .get(3)
                .context("local prepare command did not include its config path")?;
            *self.command.borrow_mut() = Some(command.clone());
            *self.launch.borrow_mut() = Some(WorkerLaunchConfig::read(Path::new(config_path))?);
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    struct FailingExecutor {
        purposes: RefCell<Vec<String>>,
    }

    impl CommandExecutor for FailingExecutor {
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
            self.purposes.borrow_mut().push(command.purpose.clone());
            Err(anyhow::anyhow!("managed harness installation failed"))
        }
    }

    let executor = ConfigRecordingExecutor {
        command: RefCell::new(None),
        launch: RefCell::new(None),
    };
    let launch = WorkerLaunchConfig {
        parked_move: None,
        accepted_reload_operation_id: None,
        cpu_accounting: Default::default(),
        no_github_credentials: false,
        github_subscribe: false,
        oracle: false,
        orchestrator: false,
        orchestrators_enabled: false,
        initial_commands: Vec::new(),
        reviewer_launch: None,
        mcp_servers: Vec::new(),
        subagents: mj_core::subagent::SubagentPolicy::Native,
        handback_tool: false,
        subagent_kind: None,
        agent_mailboxes_enabled: true,
        subtle_subagents: true,
        initial_model: None,
        review_capture: false,
        review_trigger: Default::default(),
        goal_resume_request: Default::default(),
        target_environment: Default::default(),
        seed_image_environment: false,
        run_mode: Default::default(),
        suspend_capture: None,
        session_id: "session-local".into(),
        harness: HarnessKind::Codex,
        harness_home: PathBuf::new(),
        authentication_marker: None,
        bridge_command: "ignored".into(),
        bridge_args: Vec::new(),
        harness_runtime: HarnessRuntimePolicy::Managed,
        environment: BTreeMap::from([("CODEX_HOME".into(), "/configured/profile/home".into())]),
        excluded_environment: Vec::new(),
        cwd: "/workspace/project".into(),
        additional_directories: Vec::new(),
        writable_directories: Vec::new(),
        native_session_id: None,
        project_memory: None,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        claude_permission_mode: Default::default(),
        mjolnir_guardian: true,
        observe_policy: None,
    };
    let locator = targets::TargetLocator::LocalBare {
        worker_root: "/worker/session-local".into(),
    };

    prepare_managed_harness_for_upgrade(
        &executor,
        &locator,
        "session-local",
        &WorkerInstall::Host("/controller/hel".into()),
        &launch,
    )
    .unwrap();

    {
        let command = executor.command.borrow();
        let command = command.as_ref().unwrap();
        assert_eq!(command.purpose, "prepare exact managed harness");
        assert_eq!(command.program, "/controller/hel");
        assert_eq!(
            &command.args[..3],
            ["worker", "prepare-harness", "--config"]
        );
        assert!(!command.args[3].contains("/worker/session-local"));
    }

    let prepared = executor.launch.borrow();
    let prepared = prepared.as_ref().unwrap();
    assert_eq!(
        prepared.environment.get("CODEX_HOME").map(String::as_str),
        Some("/configured/profile/home")
    );
    assert_eq!(
        prepared.execution_policy,
        ExecutionPolicy::ConfiguredApprovals
    );

    let failing = FailingExecutor {
        purposes: RefCell::new(Vec::new()),
    };
    let error = prepare_managed_harness_for_upgrade(
        &failing,
        &locator,
        "session-local",
        &WorkerInstall::Host("/controller/hel".into()),
        &launch,
    )
    .unwrap_err();
    assert!(
        error
            .to_string()
            .contains("managed harness installation failed")
    );
    assert_eq!(
        failing.purposes.borrow().as_slice(),
        ["prepare exact managed harness"]
    );
}

// Hard-won: 5461a2c: recovery kept relaunching an incompatible remote worker that could not start

#[test]
fn a_remote_worker_with_a_mismatched_binary_is_replaced_before_restart() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("worker");
    std::fs::write(&source, stamped_worker(b"fresh musl worker")).unwrap();
    let executor = DigestExecutor {
        installed_line: format!("{}  /root/hel\n", "0".repeat(64)),
        commands: RefCell::new(Vec::new()),
    };
    let replaced = replace_target_worker_binary_if_stale(
        &executor,
        &ssh_bare_locator("session-remote"),
        "session-remote",
        &CommandSpec::new("true", Vec::<String>::new()),
        &source,
    )
    .unwrap();
    assert!(replaced, "a stale remote binary must be replaced");
    assert!(
        executor.commands.borrow().len() > 1,
        "the digest probe must be followed by replacement commands"
    );
}

#[test]
fn a_remote_recovery_plan_defers_binary_refresh_to_the_recovery_task() {
    let locator = ssh_bare_locator("session-remote");
    let refresh = worker_binary_refresh_plan(&locator, "session-remote")
        .unwrap()
        .expect("a remote target now gets a binary refresh");
    match refresh {
        WorkerBinaryRefresh::Deferred(remote) => {
            assert_eq!(remote.session_id, "session-remote");
            assert_eq!(remote.locator, locator);
        }
        WorkerBinaryRefresh::Prepared(_) => {
            panic!("a remote target must defer, not prepare, its binary refresh")
        }
    }
}

/// A daemon pins its worker sources once, at startup. A pin that no longer
/// names a file must send the lookup back to resolution rather than failing
/// every session until someone restarts the daemon (#1068).
// Hard-won: 924190f: a cache reaper removed a pinned worker source and sessions failed until restart
#[test]
fn a_pinned_worker_source_whose_file_is_gone_is_resolved_again() {
    let present = PathBuf::from("/pinned/hel");
    let exists = |path: &Path| path == present;

    let live = Ok(WorkerBinaryAvailability::Local {
        path: present.clone(),
        source: "pinned".into(),
    });
    assert!(
        pinned_source_is_usable(&live, &exists),
        "a pin that still names a file is used as it stands"
    );

    let reaped = Ok(WorkerBinaryAvailability::Local {
        path: PathBuf::from("/reaped/build/hel"),
        source: "pinned".into(),
    });
    assert!(
        !pinned_source_is_usable(&reaped, &exists),
        "a pin whose build directory was removed must be resolved again"
    );

    let remote = Ok(WorkerBinaryAvailability::Remote {
        url: "https://example.invalid/hel".into(),
        sha256: "a".repeat(64),
        triple: "x86_64-unknown-linux-musl".into(),
    });
    assert!(
        pinned_source_is_usable(&remote, &exists),
        "a remote source is a URL and does not stop existing"
    );

    let never_pinned: Result<WorkerBinaryAvailability> = Err(anyhow::anyhow!(
        "no Linux worker for x86_64-unknown-linux-musl"
    ));
    assert!(
        !pinned_source_is_usable(&never_pinned, &exists),
        "a source that never resolved must be tried again, not repeated back"
    );
}

/// A fixture harness home shaped like a real one: the login and settings a
/// session needs, next to native history, logs, caches and the skills the
/// harness maintains itself. Each entry is `(home-relative path, whether a
/// staged home gets it)`.
fn fixture_home_entries(kind: HarnessKind) -> &'static [(&'static str, bool)] {
    match kind {
        HarnessKind::Codex => &[
            ("auth.json", true),
            ("config.toml", true),
            ("AGENTS.md", true),
            ("skills/review/SKILL.md", true),
            (
                "sessions/2026/09/25/rollout-2026-09-25T09-00-00-native.jsonl",
                false,
            ),
            ("history.jsonl", false),
            ("session_index.jsonl", false),
            ("state_5.sqlite", false),
            ("logs_2.sqlite", false),
            ("thread_history_1.sqlite", false),
            ("models_cache.json", false),
            ("shell_snapshots/snapshot.sh", false),
            (
                "projects/hel-0123456789abcdef-0123456789abcdef0123456789abcdef/memory/MEMORY.md",
                false,
            ),
            ("skills/.system/imagegen/SKILL.md", false),
        ],
        HarnessKind::Claude => &[
            (".credentials.json", true),
            (".claude.json", true),
            ("settings.json", true),
            ("CLAUDE.md", true),
            ("skills/review/SKILL.md", true),
            ("projects/-home-me-app/native.jsonl", false),
            ("history.jsonl", false),
            ("todos/native.json", false),
            ("shell-snapshots/snapshot.sh", false),
            ("statsig/cache", false),
            ("skills/synced/account/SKILL.md", false),
        ],
        HarnessKind::Kimi => &[
            ("credentials/kimi-code.json", true),
            ("config.toml", true),
            ("device_id", true),
            ("skills/review/SKILL.md", true),
            ("sessions/native/context.jsonl", false),
            ("session_index.jsonl", false),
            ("user-history/history.jsonl", false),
            ("logs/kimi.log", false),
            ("workspaces.json", false),
            ("telemetry/events.json", false),
        ],
        HarnessKind::Grok => &[
            ("auth.json", true),
            ("config.toml", true),
            ("agent_id", true),
            ("skills/review/SKILL.md", true),
            ("sessions/native/session_search.sqlite", false),
            ("active_sessions.json", false),
            ("logs/grok.log", false),
            ("models_cache.json", false),
            ("memory-v2/store.json", false),
        ],
        HarnessKind::Muse | HarnessKind::MuseNative => &[
            ("auth.json", true),
            ("settings.json", true),
            ("trust.json", true),
            ("skills/review/SKILL.md", true),
            ("cache/models.json", false),
            ("logs/muse.log", false),
        ],
        // OpenCode 2's login is a row of its database, which also holds every
        // session; staging exports the row and leaves the database behind.
        HarnessKind::OpenCode => &[
            ("opencode.json", true),
            ("AGENTS.md", true),
            ("skills/review/SKILL.md", true),
            (".data/opencode/auth.json", false),
            (".data/opencode/opencode.db", false),
            (".data/opencode/opencode.db-wal", false),
            (".data/opencode/log/opencode.log", false),
            (".data/opencode/repos/native", false),
        ],
        HarnessKind::Antigravity => &[
            ("antigravity-cli/antigravity-oauth-token", true),
            ("antigravity-cli/settings.json", true),
            ("config/projects/default-cli-project.json", true),
            ("AGENTS.md", true),
            ("skills/review/SKILL.md", true),
            ("antigravity-cli/conversations/old.db", false),
            ("settings.json", false),
        ],
        HarnessKind::Mcode => &[
            ("config.yaml", true),
            ("preferences/mcode-region.json", true),
            ("AGENTS.md", true),
            ("skills/review/SKILL.md", true),
            ("sessions/native/session.json", false),
            ("auth/prod/en/mcode-public/auth.json", false),
        ],
        // dsh-acp keeps only its sessions, written atomically through a
        // temporary file beside each record.
        HarnessKind::Dsh => &[
            ("dsh-home/profiles/sdk/cordis.patch.yml", true),
            ("dsh-home/cordis.patch.yml", false),
            ("AGENTS.md", true),
            ("skills/review/SKILL.md", true),
            ("sessions/dsh-0123.json", false),
            ("sessions/.dsh-0123.4567.tmp", false),
        ],
    }
}

/// Every regular file under `root`, as `/`-separated relative paths.
fn files_under(root: &Path) -> std::collections::BTreeSet<String> {
    let mut files = std::collections::BTreeSet::new();
    let mut pending = vec![root.to_path_buf()];
    while let Some(directory) = pending.pop() {
        for entry in std::fs::read_dir(&directory).unwrap() {
            let path = entry.unwrap().path();
            if path.is_dir() {
                pending.push(path);
            } else {
                let relative = path.strip_prefix(root).unwrap();
                files.insert(
                    relative
                        .components()
                        .map(|part| part.as_os_str().to_string_lossy().into_owned())
                        .collect::<Vec<_>>()
                        .join("/"),
                );
            }
        }
    }
    files
}

/// A staged home is what a session runs from on every target, this machine
/// included. It gets exactly the login and settings the session needs, so the
/// harness is signed in, and none of the profile home's native history, logs
/// or caches.
#[test]
fn a_staged_home_gets_the_login_and_settings_and_no_native_history() {
    for kind in HarnessKind::ALL {
        let home = tempfile::tempdir().unwrap();
        let staged = tempfile::tempdir().unwrap();
        for (path, _) in fixture_home_entries(kind) {
            let path = home.path().join(path);
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            std::fs::write(&path, br#"{"fixture":true}"#).unwrap();
        }
        if kind == HarnessKind::OpenCode {
            write_opencode_database(
                &home.path().join(".data/opencode/opencode.db"),
                "sk-fixture",
            );
        }
        let profile = mj_core::config::HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            codex_profile: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            ..mj_core::config::HarnessProfile::new(kind, home.path().to_path_buf())
        };

        stage_profile(
            &profile,
            &mj_core::skills::SkillSources::for_home(&profile.home),
            staged.path(),
        )
        .unwrap();

        let mut expected = fixture_home_entries(kind)
            .iter()
            .filter(|(_, staged)| *staged)
            .map(|(path, _)| (*path).to_owned())
            .collect::<std::collections::BTreeSet<_>>();
        if kind == HarnessKind::Mcode {
            let config = std::fs::read_to_string(staged.path().join("config.yaml")).unwrap();
            assert!(config.contains("minimaxModelSource: minimax_api_key"));
            assert!(config.contains("${MINIMAX_API_KEY}"));
            assert!(config.contains("defaultModel: minimax_api/MiniMax-M4"));
        }
        if kind == HarnessKind::OpenCode {
            expected.insert(kind.credential_file_name().to_owned());
            let logins: serde_json::Value = serde_json::from_slice(
                &std::fs::read(staged.path().join(kind.credential_file_name())).unwrap(),
            )
            .unwrap();
            assert_eq!(
                logins,
                serde_json::json!([{
                    "id": "cred_fixture",
                    "integrationID": "deepseek",
                    "label": "DeepSeek",
                    "active": true,
                    "value": {"type": "key", "key": "sk-fixture"},
                }])
            );
        }
        assert_eq!(files_under(staged.path()), expected, "{kind:?}");
        // A harness that reads an API key from its environment has no login.
        assert_eq!(
            mj_core::config::harness_authentication_marker(kind, staged.path()).is_file(),
            kind.api_key_variable().is_none(),
            "{kind:?} is signed in from its staged home"
        );
    }
}

/// A local session's project-memory replica lands in its staged home and goes
/// with the session. Closing the session removes the staged home with the
/// replica inside, both for a harness staged under the worker root and for
/// Muse, whose root lies under the data directory. The profile home it was
/// staged from keeps its login and gains no `projects/` directory.
#[cfg(unix)]
#[test]
fn closing_a_local_session_removes_its_staged_home_and_memory_replica() {
    use crate::test_isolation::{IsolatedTest, test_name};

    const CHILD: &str = "MJ_CLOSE_REMOVES_REPLICA_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "closing_a_local_session_removes_its_staged_home_and_memory_replica",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }

    let directory = tempfile::tempdir().unwrap();
    let project = directory.path().join("project");
    std::fs::create_dir_all(&project).unwrap();
    for (index, kind) in [HarnessKind::Codex, HarnessKind::Kimi, HarnessKind::Muse]
        .into_iter()
        .enumerate()
    {
        let session_id = format!("{:032x}", index + 1);
        let home = directory.path().join(format!("{}-home", kind.id()));
        let profile = mj_core::config::HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            codex_profile: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            ..mj_core::config::HarnessProfile::new(kind, home.clone())
        };
        let marker = profile.authentication_marker();
        std::fs::create_dir_all(marker.parent().unwrap()).unwrap();
        std::fs::write(&marker, login_bytes(kind, 1)).unwrap();
        let worker_root = directory.path().join("workers").join(&session_id);
        let locator = targets::TargetLocator::LocalBare {
            worker_root: worker_root.to_string_lossy().into_owned(),
        };
        let mut session = crate::database::test_fixtures::checkpoint_test_session(&session_id);
        session.harness_kind = kind;
        session.last_profile = kind.id().into();
        session.target_template_id = "localhost".into();
        session.project_directory = Some(project.clone());
        session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: worker_root.clone(),
        }));
        let (_, memory, target_home) = worker_launch_config(
            &session,
            &profile,
            None,
            &locator,
            LaunchWorkspace {
                session_id: &session_id,
                container: None,
                parent_worktree: None,
                owner: None,
                working_directories: &[],
            },
            &mj_core::state::TargetRuntimeSettings::from(
                &mj_core::config::TargetTemplate::LocalBare,
            ),
            &mj_core::config::Config::default(),
        )
        .unwrap();
        let memory = memory.expect("a session without the opt-out has project memory");
        let target_home = PathBuf::from(target_home);
        assert!(memory.root.starts_with(&target_home), "{kind:?}");

        // Stage and install as `prepare_worker_files` does on this machine.
        let canonical = canonical_memory_root(&memory.project_key);
        let state = mj_core::project_memory::read_canonical_state(&canonical).unwrap();
        let mut tree = state.tree.clone();
        tree.files
            .insert("/MEMORY.md".into(), "- a remembered fact\n".into());
        assert_eq!(
            mj_core::project_memory::commit_canonical(&canonical, &state, &session_id, &tree, None)
                .unwrap(),
            mj_core::project_memory::SwapOutcome::Swapped
        );
        let stage = tempfile::tempdir().unwrap();
        stage_profile(
            &profile,
            &mj_core::skills::SkillSources::for_home(&profile.home),
            stage.path(),
        )
        .unwrap();
        let seed_stage = tempfile::tempdir().unwrap();
        let seed = seed_stage.path().join("seed");
        stage_memory_seed(&memory, &seed).unwrap();
        std::fs::create_dir_all(&worker_root).unwrap();
        for entry in std::fs::read_dir(stage.path()).unwrap() {
            let entry = entry.unwrap();
            copy_profile_entry(&entry.path(), &target_home.join(entry.file_name())).unwrap();
        }
        // Seeding happens in the worker, after profile installation.
        copy_profile_entry(&seed, &memory.root).unwrap();
        assert!(memory.root.join("MEMORY.md").is_file(), "{kind:?}");

        targets::close_plan(&locator, &session_id)
            .unwrap()
            .execute(&targets::ProcessExecutor, &ControlWorker)
            .unwrap();

        assert!(!memory.root.exists(), "{kind:?}: the replica goes");
        assert!(!target_home.exists(), "{kind:?}: the staged home goes");
        assert!(!worker_root.exists(), "{kind:?}");
        assert!(marker.is_file(), "{kind:?}: the profile keeps its login");
        assert!(!home.join("projects").exists(), "{kind:?}");
        assert!(
            canonical.join("MEMORY.md").is_file(),
            "the canonical project memory outlives the session"
        );
    }
}

#[test]
fn staged_claude_mailbox_hook_merges_and_restages_without_duplicates() {
    let stage = tempfile::tempdir().unwrap();
    let path = stage.path().join("settings.json");
    let user_hook = serde_json::json!({
        "hooks": [{"type": "command", "command": "user-hook"}]
    });
    std::fs::write(
        &path,
        serde_json::to_vec(&serde_json::json!({
            "model": "opus",
            "permissions": {"deny": ["WebFetch"]},
            "hooks": {
                "PostToolBatch": [user_hook.clone()],
                "PreToolUse": [{"hooks": [{"type": "command", "command": "before-tool"}]}]
            }
        }))
        .unwrap(),
    )
    .unwrap();

    let remote_root = ".local/share/hel/workers/session";
    configure_claude_mailbox_hook(stage.path(), remote_root).unwrap();
    let first = std::fs::read(&path).unwrap();
    configure_claude_mailbox_hook(stage.path(), remote_root).unwrap();
    assert_eq!(std::fs::read(&path).unwrap(), first);

    let settings: serde_json::Value = serde_json::from_slice(&first).unwrap();
    assert_eq!(settings["model"], "opus");
    assert_eq!(
        settings["permissions"]["deny"],
        serde_json::json!(["WebFetch"])
    );
    let groups = settings["hooks"]["PostToolBatch"].as_array().unwrap();
    assert_eq!(groups[0], user_hook);
    let mailbox_hooks = groups
        .iter()
        .flat_map(|group| group["hooks"].as_array().into_iter().flatten())
        .filter(|hook| {
            hook["command"]
                .as_str()
                .is_some_and(|command| command.starts_with("MJOLNIR_MAILBOX_HOOK=1 "))
        })
        .collect::<Vec<_>>();
    assert_eq!(mailbox_hooks.len(), 1);
    assert_eq!(
        mailbox_hooks[0]["command"],
        format!(
            "MJOLNIR_MAILBOX_HOOK=1 {} worker mailbox-hook --socket {} --event PostToolBatch",
            mj_core::targets::posix_quote(&format!("{remote_root}/hel")),
            mj_core::targets::posix_quote(&format!("{remote_root}/control.sock"))
        )
    );
    assert_eq!(
        mailbox_hooks[0]["timeout"],
        mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS
    );

    configure_claude_mailbox_hook(stage.path(), "/worker path/session").unwrap();
    let restaged: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
    let updated_commands = restaged["hooks"]["PostToolBatch"]
        .as_array()
        .unwrap()
        .iter()
        .flat_map(|group| group["hooks"].as_array().into_iter().flatten())
        .filter_map(|hook| hook["command"].as_str())
        .filter(|command| command.starts_with("MJOLNIR_MAILBOX_HOOK=1 "))
        .collect::<Vec<_>>();
    assert_eq!(updated_commands.len(), 1);
    assert!(updated_commands[0].contains("'/worker path/session/control.sock'"));
}

#[cfg(unix)]
mod container_runtime {
    use super::*;
    use mj_core::harness_runtime::{CODEX_ACP_PACKAGE, npm_bridge};
    use mj_worker::worker_runtime::{
        AcpSupervisorSpec, PreparedHarnessLaunch, prepare_harness_launch,
    };
    use std::os::unix::fs::{PermissionsExt, symlink};

    fn executable(path: &Path, body: &str) {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, body).unwrap();
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
    }

    fn package(root: &Path, name: &str, version: &str) -> PathBuf {
        let package = root.join("node_modules").join(name);
        let command = package.join("bin/cli");
        executable(
            &command,
            &format!("#!/bin/sh\nprintf '%s\\n' '{name} {version}'\n"),
        );
        std::fs::write(
            package.join("package.json"),
            serde_json::json!({"name": name, "version": version}).to_string(),
        )
        .unwrap();
        command
    }

    fn installed_bridge(root: &Path, harness: HarnessKind) -> PathBuf {
        let bridge = npm_bridge(harness).unwrap();
        let command = package(root, bridge.package, bridge.version);
        if harness == HarnessKind::Codex {
            let provider = package(
                root,
                "@openai/codex",
                mj_core::harness_runtime::CODEX_CLI_VERSION,
            );
            std::fs::rename(&provider, provider.with_file_name("codex.js")).unwrap();
        } else {
            package(root, "@anthropic-ai/claude-agent-sdk", "test-sdk");
        }
        let bin = root.join("node_modules/.bin");
        std::fs::create_dir_all(&bin).unwrap();
        symlink(
            format!("../{}/bin/cli", bridge.package),
            bin.join(bridge.command),
        )
        .unwrap();
        command
    }

    fn container_launch(root: &Path, harness: HarnessKind) -> WorkerLaunchConfig {
        let profile_home = root.join("profile");
        std::fs::create_dir_all(&profile_home).unwrap();
        let mut profile = codex_login_profile(&profile_home, "chatgpt");
        profile.kind = harness;
        let mut launch = launches_on_every_target(&profile)
            .into_iter()
            .find(|(target, _)| *target == "container")
            .unwrap()
            .1;
        assert_eq!(launch.harness_runtime, HarnessRuntimePolicy::Ambient);
        launch.cwd = root.to_path_buf();
        let bin = root.join("node_modules/.bin");
        executable(
            &bin.join("node"),
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.22.1; fi\n",
        );
        for command in ["npm", "npx"] {
            executable(
                &bin.join(command),
                "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.6.2; fi\n",
            );
        }
        launch
            .environment
            .insert("PATH".into(), bin.display().to_string());
        launch.environment.insert(
            "XDG_CACHE_HOME".into(),
            root.join("cache").display().to_string(),
        );
        launch.environment.insert(
            "CODEX_PATH".into(),
            root.join("node_modules/@openai/codex/bin/codex.js")
                .display()
                .to_string(),
        );
        launch
    }

    async fn prepare(launch: &WorkerLaunchConfig) -> PreparedHarnessLaunch {
        prepare_harness_launch(
            launch.harness,
            launch.harness_runtime,
            launch.execution_policy,
            AcpSupervisorSpec::from(launch),
        )
        .await
        .unwrap()
    }

    #[tokio::test]
    async fn container_runtime_freezes_relative_path_and_provider_selection() {
        let temp = tempfile::tempdir().unwrap();
        let bridge = installed_bridge(temp.path(), HarnessKind::Codex);
        let mut launch = container_launch(temp.path(), HarnessKind::Codex);
        launch
            .environment
            .insert("PATH".into(), "node_modules/.bin".into());
        launch.environment.insert(
            "CODEX_PATH".into(),
            "node_modules/@openai/codex/bin/codex.js".into(),
        );
        let prepared = prepare(&launch).await;
        assert_eq!(prepared.spec.command, bridge.canonicalize().unwrap());
        assert!(Path::new(&prepared.spec.environment["CODEX_PATH"]).is_absolute());
        let link = temp.path().join("node_modules/.bin/codex-acp");
        std::fs::remove_file(&link).unwrap();
        symlink("/bin/false", &link).unwrap();
        // Execute the prepared spec: changing PATH's link cannot redirect it.
        let mut command = tokio::process::Command::new(&prepared.spec.command);
        command
            .args(&prepared.spec.args)
            .env_clear()
            .envs(&prepared.spec.environment)
            .current_dir(&prepared.spec.cwd);
        let output =
            mj_core::subprocess::run_bounded(&mut command, 1024, std::time::Duration::from_secs(5))
                .await
                .unwrap();
        assert!(output.status.success());
        assert_eq!(
            String::from_utf8(output.stdout).unwrap().trim(),
            format!("{CODEX_ACP_PACKAGE} {CODEX_ACP_VERSION}")
        );
    }

    #[test]
    fn container_runtime_prepares_before_startup_and_preserves_the_live_worker_on_upgrade_failure()
    {
        use targets::TargetLocator;
        struct PreparationExecutor {
            commands: RefCell<Vec<CommandSpec>>,
            fail_prepare: bool,
        }
        impl CommandExecutor for PreparationExecutor {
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
                if self.fail_prepare
                    && command.purpose == "prepare exact container harness before worker upgrade"
                {
                    bail!("test preparation connection failed");
                }
                Ok(CommandOutput {
                    status: 0,
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                })
            }
        }
        let temp = tempfile::tempdir().unwrap();
        let session = mj_core::state::new_session_id().unwrap();
        let container_id = targets::resource_name(&session).unwrap();
        let ssh = SshTarget {
            destination: "user@host.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        };
        let locators = [
            TargetLocator::LocalDocker {
                container_id: container_id.clone(),
                borrowed_from: None,
            },
            TargetLocator::LocalPodman {
                container_id: container_id.clone(),
                workspace_storage: Default::default(),
                borrowed_from: None,
            },
            TargetLocator::AppleContainer {
                container_id: container_id.clone(),
                borrowed_from: None,
            },
            TargetLocator::SshDocker {
                container_id: container_id.clone(),
                ssh: ssh.clone(),
                borrowed_from: None,
            },
            TargetLocator::SshPodman {
                container_id,
                ssh,
                workspace_storage: Default::default(),
                borrowed_from: None,
            },
        ];
        let launch = container_launch(temp.path(), HarnessKind::Codex);
        let worker = temp.path().join("worker");
        std::fs::write(&worker, stamped_worker(b"new worker")).unwrap();
        for locator in locators {
            let root = targets::worker_root(&locator, &session).unwrap();
            let executor = PreparationExecutor {
                commands: RefCell::new(Vec::new()),
                fail_prepare: false,
            };
            prepare_installed_managed_harness(&executor, &locator, &root, &launch).unwrap();
            let commands = executor.commands.borrow();
            assert_eq!(commands.len(), 1);
            assert!(commands[0].args.join(" ").contains("prepare-harness"));
            drop(commands);
            for fail_prepare in [false, true] {
                let executor = PreparationExecutor {
                    commands: RefCell::new(Vec::new()),
                    fail_prepare,
                };
                let result = prepare_managed_harness_for_upgrade(
                    &executor,
                    &locator,
                    &session,
                    &WorkerInstall::Host(worker.clone()),
                    &launch,
                );
                assert_eq!(result.is_err(), fail_prepare);
                let commands = executor.commands.borrow();
                let prepare = commands
                    .iter()
                    .find(|command| {
                        command.purpose == "prepare exact container harness before worker upgrade"
                    })
                    .unwrap();
                assert!(prepare.args.join(" ").contains("harness-prepare-"));
                let stage = commands
                    .iter()
                    .find(|command| {
                        command.purpose == "stage container harness launch configuration"
                    })
                    .unwrap();
                assert!(stage.args.join(" ").contains("harness-prepare-"));
                for command in commands.iter() {
                    let rendered = command.args.join(" ");
                    assert!(!rendered.contains(&format!("'{root}/hel'")));
                    assert!(!rendered.contains(&format!("'{root}/launch.json'")));
                    assert!(!command.args.contains(&format!("{root}/hel")));
                    assert!(!command.args.contains(&format!("{root}/launch.json")));
                    assert!(!rendered.contains("control.sock"));
                    assert!(!rendered.contains("kill"));
                }
                assert_eq!(
                    commands
                        .iter()
                        .any(|command| command.purpose
                            == "remove container harness preparation staging"),
                    !fail_prepare
                );
            }
        }
    }
}

#[cfg(unix)]
#[test]
fn installed_digest_matches_bytes_on_linux_and_darwin_with_quoted_paths() {
    let directory = tempfile::tempdir().unwrap();
    // macOS ships shasum but not GNU sha256sum. Exercise the Linux command
    // shape there through the native digest tool as well.
    if cfg!(target_os = "macos") {
        mj_core::test_hooks::install_fake_command(
            directory.path(),
            "sha256sum",
            "#!/bin/sh\nexec /usr/bin/shasum -a 256 \"$@\"\n",
        );
    }
    let file = directory.path().join("worker's bytes");
    std::fs::write(&file, vec![0x5a; 128 * 1024]).unwrap();
    let expected = mj_core::worker_launch::worker_executable_digest(&file).unwrap();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: directory.path().to_string_lossy().into_owned(),
    };
    for os in ["Linux", "Darwin"] {
        mj_core::test_hooks::install_fake_command(
            directory.path(),
            "uname",
            &format!("#!/bin/sh\necho {os}\n"),
        );
        let mut command =
            installed_file_digest_command(&locator, &file.to_string_lossy(), "digest test");
        command.env.insert(
            "PATH".into(),
            format!("{}:/usr/bin:/bin", directory.path().display()),
        );
        let output = ProcessExecutor.execute(&command).unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert_eq!(
            String::from_utf8(output.stdout)
                .unwrap()
                .split_whitespace()
                .next(),
            Some(expected.as_str())
        );
    }
}

#[test]
fn fixed_delegation_guidance_is_private_exact_and_idempotent() {
    use mj_core::subagent::SubagentPolicy;
    for harness in [
        HarnessKind::Claude,
        HarnessKind::Codex,
        HarnessKind::Dsh,
        HarnessKind::OpenCode,
    ] {
        let home = tempfile::tempdir().unwrap();
        let source = home.path().join(harness.agent_instructions_file());
        std::fs::write(&source, "User instructions without final newline").unwrap();
        for policy in [
            SubagentPolicy::Native,
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
            SubagentPolicy::None,
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ] {
            for offers_subtle in [true, false] {
                let stage = tempfile::tempdir().unwrap();
                let destination = stage.path().join(harness.agent_instructions_file());
                copy_profile_entry(&source, &destination).unwrap();
                append_subagent_policy(harness, stage.path(), &policy, 9, offers_subtle).unwrap();
                append_subagent_policy(harness, stage.path(), &policy, 9, offers_subtle).unwrap();
                let actual = std::fs::read_to_string(&destination).unwrap();
                let expected = if matches!(policy, SubagentPolicy::Mjolnir { .. }) {
                    format!(
                        "User instructions without final newline\n\n{}",
                        mj_core::subagent::delegation_policy(9, offers_subtle)
                    )
                } else {
                    "User instructions without final newline".into()
                };
                assert_eq!(actual, expected);
                assert!(!actual.contains("$N"));
                assert!(!actual.contains("$TASK_TYPES"));
                assert_eq!(
                    actual.contains("task_type"),
                    offers_subtle && matches!(policy, SubagentPolicy::Mjolnir { .. })
                );
            }
            assert_eq!(
                std::fs::read_to_string(&source).unwrap(),
                "User instructions without final newline"
            );
        }
    }
}

/// RCL-3: a restart re-hashed and re-copied every unchanged worker, which took
/// 30 s for one debug build on a busy disk. An unchanged source is now
/// recognised from its path, size, mtime, inode and ctime.
// Hard-won: 8b62e1b: rehashing unchanged worker sources delayed daemon startup by tens of seconds
// Hard-won: daemon heap profile: resolving an unchanged pinned copy still rescanned the executable.
#[test]
fn an_unchanged_worker_source_is_not_read_again_when_pinning() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("worker");
    std::fs::write(&source, stamped_worker(&vec![7_u8; 4 << 20])).unwrap();
    let cache = directory.path().join("cache");

    let first = copy_worker_source_to_cache(&source, &cache).unwrap();
    verify_worker_build_indexed(&cache, &source).unwrap();
    assert_eq!(indexed_pinned_worker(&cache, &first), Some(first.clone()));
    verify_worker_build_indexed(&cache, &first).unwrap();

    // Damage the pinned copy without changing its length. A pin that read
    // the source or re-hashed the copy would notice; the indexed one does not.
    std::fs::write(
        &first,
        vec![0_u8; std::fs::metadata(&source).unwrap().len() as usize],
    )
    .unwrap();
    assert!(indexed_pinned_worker(&cache, &first).is_none());
    assert!(verify_worker_build_indexed(&cache, &first).is_err());
    assert_eq!(copy_worker_source_to_cache(&source, &cache).unwrap(), first);
    verify_worker_build_indexed(&cache, &source).unwrap();

    // A rewritten source (new size or mtime) is read and checked in full.
    std::fs::write(&source, b"legacy worker").unwrap();
    assert!(verify_worker_build_indexed(&cache, &source).is_err());
    assert!(copy_worker_source_to_cache(&source, &cache).is_err());
}

#[test]
fn a_missing_pinned_copy_or_index_falls_back_to_a_full_pin() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("worker");
    std::fs::write(&source, stamped_worker(b"bytes")).unwrap();
    let cache = directory.path().join("cache");
    let first = copy_worker_source_to_cache(&source, &cache).unwrap();
    std::fs::remove_file(&first).unwrap();
    assert_eq!(copy_worker_source_to_cache(&source, &cache).unwrap(), first);
    verify_worker_build(&first).unwrap();
    std::fs::remove_dir_all(cache.join("index")).unwrap();
    assert_eq!(copy_worker_source_to_cache(&source, &cache).unwrap(), first);
}

/// Installing links the login file to the profile's own, and installing again
/// over that link, with or without sharing, never writes the stage's copy
/// through it into the profile's login.
#[cfg(unix)]
#[test]
fn installing_a_local_stage_links_the_login_and_never_writes_through_an_earlier_link() {
    let profile = tempfile::tempdir().unwrap();
    let profile_login = profile.path().join("auth.json");
    std::fs::write(&profile_login, "profile login").unwrap();
    let stage = tempfile::tempdir().unwrap();
    std::fs::write(stage.path().join("auth.json"), "staged copy").unwrap();
    std::fs::write(stage.path().join("config.toml"), "staged config").unwrap();
    let worker = tempfile::tempdir().unwrap();
    let home = worker.path().join("profile");
    std::fs::create_dir_all(&home).unwrap();
    let login = SharedLogin {
        name: "auth.json",
        file: profile_login.clone(),
    };

    for _ in 0..2 {
        install_local_profile_stage(stage.path(), &home, Some(&login)).unwrap();
        assert_eq!(
            std::fs::read_link(home.join("auth.json")).unwrap(),
            profile_login
        );
        assert_eq!(
            std::fs::read_to_string(&profile_login).unwrap(),
            "profile login"
        );
        assert_eq!(
            std::fs::read_to_string(home.join("config.toml")).unwrap(),
            "staged config"
        );
    }

    install_local_profile_stage(stage.path(), &home, None).unwrap();
    let installed = home.join("auth.json");
    assert!(
        !std::fs::symlink_metadata(&installed)
            .unwrap()
            .file_type()
            .is_symlink()
    );
    assert_eq!(std::fs::read_to_string(&installed).unwrap(), "staged copy");
    assert_eq!(
        std::fs::read_to_string(&profile_login).unwrap(),
        "profile login"
    );
}

#[test]
fn refreshing_profile_configuration_clears_every_aws_file_including_the_scope_record() {
    let executor = SshHostExecutor::default();
    install::clear_profile_configuration(
        &executor,
        &targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: "c".repeat(64),
            workspace_storage: Default::default(),
        },
        "0123456789abcdef0123456789abcdef",
        "/home/agent/.codex",
        HarnessKind::Codex,
    )
    .unwrap();
    let commands = executor.commands.borrow();
    let script = commands
        .last()
        .unwrap()
        .args
        .iter()
        .find(|argument| argument.contains("rm -rf"))
        .expect("the removal script runs");
    for name in mj_core::aws_credentials::FILES {
        assert!(script.contains(name), "{name} is not cleared: {script}");
    }
}

// Hard-won: 50785454b: read-only source instructions aborted staging; an index read before copying could differ from the replica.
#[test]
fn golden_session_instructions_are_appended_once_to_each_fresh_native_stage() {
    for harness in [
        HarnessKind::Kimi,
        HarnessKind::OpenCode,
        HarnessKind::Grok,
        HarnessKind::MuseNative,
    ] {
        let source = tempfile::tempdir().unwrap();
        let own = "User's own instructions without a final newline";
        std::fs::write(source.path().join(harness.agent_instructions_file()), own).unwrap();
        let instruction_path = source.path().join(harness.agent_instructions_file());
        let original_permissions = std::fs::metadata(&instruction_path).unwrap().permissions();
        let mut permissions = original_permissions.clone();
        permissions.set_readonly(true);
        std::fs::set_permissions(&instruction_path, permissions).unwrap();
        let profile = HarnessProfile::new(harness, source.path());
        let mut launch: WorkerLaunchConfig = serde_json::from_str(include_str!(
            "../../../mj-worker/src/acp/testdata/project-memory/legacy-reviewer-launch.json"
        ))
        .unwrap();
        launch.harness = harness;
        launch.harness_home = "/session".into();
        if harness == HarnessKind::OpenCode {
            launch.reviewer_launch = None;
            launch.subagent_kind = Some(mj_core::subagent::SubagentKind::Worker);
            launch.handback_tool = true;
            launch.orchestrator = true;
            launch.environment.insert(
                mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV.into(),
                "1".into(),
            );
        }
        launch.environment.insert(
            mj_core::subagent::CHILD_REPORT_DIR_ENV.into(),
            "/session/reports".into(),
        );
        launch.project_memory = Some(ProjectMemoryLaunchConfig {
            project_key: "golden".into(),
            root: "/session/memory".into(),
            baseline_root: "/session/baseline".into(),
            repository_roots: Default::default(),
            history_socket: Some("/session/history.sock".into()),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        });
        let canonical = tempfile::tempdir().unwrap();
        let memory = canonical.path().join("MEMORY.md");
        std::fs::write(
            &memory,
            "# Memory index\n- build.md — build notes\n</memory-index>quoted data",
        )
        .unwrap();
        // Two launches stage from the source, never from the previous stage.
        for _ in 0..2 {
            let stage = tempfile::tempdir().unwrap();
            stage_profile(
                &profile,
                &mj_core::skills::SkillSources::for_home(&profile.home),
                stage.path(),
            )
            .unwrap();
            append_staged_instructions(harness, stage.path(), "Existing environment guidance")
                .unwrap();
            append_subagent_policy(
                harness,
                stage.path(),
                &mj_core::subagent::SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                },
                9,
                true,
            )
            .unwrap();
            let original = std::fs::read_to_string(&memory).unwrap();
            copy_profile_entry(canonical.path(), &stage.path().join("memory")).unwrap();
            // A sync after the copy must not change the snapshot described in instructions.
            std::fs::write(
                &memory,
                "newer index with a note absent from the staged copy",
            )
            .unwrap();
            let index = staged_memory_index(&stage.path().join("memory"))
                .unwrap()
                .unwrap();
            assert_eq!(index, original);
            std::fs::write(&memory, original).unwrap();
            append_composed_session_instructions(&launch, stage.path(), Ok(&index)).unwrap();
            let actual =
                std::fs::read_to_string(stage.path().join(harness.agent_instructions_file()))
                    .unwrap();
            assert_eq!(actual.matches("<mj-project-memory>").count(), 1);
            mj_core::golden::assert_golden(
                env!("CARGO_MANIFEST_DIR"),
                &format!("staged-session-instructions-{}", harness.id()),
                &actual,
            );
        }
        assert_eq!(
            std::fs::read_to_string(source.path().join(harness.agent_instructions_file())).unwrap(),
            own
        );
        assert!(
            std::fs::metadata(&instruction_path)
                .unwrap()
                .permissions()
                .readonly()
        );
        let stage = tempfile::tempdir().unwrap();
        stage_profile(
            &profile,
            &mj_core::skills::SkillSources::for_home(&profile.home),
            stage.path(),
        )
        .unwrap();
        append_composed_session_instructions(
            &launch,
            stage.path(),
            Err("index <unavailable> & unreadable"),
        )
        .unwrap();
        let actual =
            std::fs::read_to_string(stage.path().join(harness.agent_instructions_file())).unwrap();
        assert!(actual.contains("index unavailable: index &lt;unavailable&gt; &amp; unreadable"));
        assert!(actual.contains(mj_core::project_memory::MEMORY_GUIDANCE));
        // Permit cleanup on platforms whose read-only attribute prevents removal.
        std::fs::set_permissions(&instruction_path, original_permissions).unwrap();
    }
}

#[test]
fn session_state_instructions_are_appended_once_for_every_harness() {
    let text = mj_core::session_keep::SESSION_STATE_INSTRUCTIONS;
    assert!(text.contains("## Keeping your work across suspend and move"));
    assert!(text.contains("$MJ_KEEP_DIR"));
    assert!(text.contains("Git-ignored files are never kept."));
    for harness in mj_core::config::HarnessKind::ALL {
        let stage = tempfile::tempdir().unwrap();
        let path = stage.path().join(harness.agent_instructions_file());
        std::fs::write(&path, "existing\n").unwrap();
        append_session_state_instructions(harness, stage.path()).unwrap();
        append_session_state_instructions(harness, stage.path()).unwrap();
        let actual = std::fs::read_to_string(&path).unwrap();
        assert!(actual.starts_with("existing\n"), "{harness:?}");
        assert_eq!(
            actual
                .matches("## Keeping your work across suspend and move")
                .count(),
            1,
            "{harness:?}\n{actual}"
        );
        assert!(actual.contains(text), "{harness:?}");
    }
}

#[test]
fn worker_url_override_precedes_build_pin_and_validates_checksum() {
    const CASE: &str = "MJ_TEST_WORKER_URL_BUILD_PIN";
    let Ok(case) = std::env::var(CASE) else {
        for case in ["valid", "missing", "malformed"] {
            let directory = tempfile::tempdir().unwrap();
            let mut test = IsolatedTest::new(test_name(
                module_path!(),
                "worker_url_override_precedes_build_pin_and_validates_checksum",
            ))
            .isolated_store(directory.path())
            .env(CASE, case)
            .env_remove("MJ_WORKER_BINARY")
            .env_remove("MJ_WORKER_DIR")
            .env("MJ_WORKER_URL", "https://example.invalid/{target}")
            .env_remove("MJ_WORKER_SHA256");
            if case != "missing" {
                test = test.env(
                    "MJ_WORKER_SHA256",
                    if case == "valid" {
                        "a".repeat(64)
                    } else {
                        "invalid".into()
                    },
                );
            }
            test.run();
        }
        return;
    };
    let directory = tempfile::tempdir().unwrap();
    let cache = directory.path().join("cache");
    let source = directory.path().join("source");
    std::fs::write(&source, stamped_worker(b"cached worker")).unwrap();
    WorkerBinarySourceSnapshot::capture(&cache, |_, _| {
        Ok(WorkerBinaryAvailability::Local {
            path: source.clone(),
            source: "installed".into(),
        })
    });
    let result = super::binary_source::worker_binary_prerequisite_with_cache(
        "x86_64",
        WorkerBinaryRequirement::PortableLinux,
        &directory.path().join("missing-controller"),
        &|p| p.is_file(),
        &verify_worker_build,
        Some(&cache),
    );
    match case.as_str() {
        "valid" => assert!(
            matches!(result.unwrap(), WorkerBinaryAvailability::Remote { sha256, .. } if sha256 == "a".repeat(64))
        ),
        "missing" => assert!(
            format!("{:#}", result.unwrap_err())
                .contains("MJ_WORKER_URL requires MJ_WORKER_SHA256")
        ),
        "malformed" => assert!(result.is_err()),
        _ => panic!("unknown test case"),
    }
}

/// Records every command with its input, and answers `--version` as the
/// container would.
struct MbxStagingRecorder {
    commands: std::sync::Mutex<Vec<CommandSpec>>,
    container_version: &'static str,
}

impl MbxStagingRecorder {
    fn new(container_version: &'static str) -> Self {
        Self {
            commands: Default::default(),
            container_version,
        }
    }

    fn lines(&self) -> Vec<String> {
        self.commands
            .lock()
            .unwrap()
            .iter()
            .map(|command| format!("{} {}", command.program, command.args.join(" ")))
            .collect()
    }
}

impl CommandExecutor for MbxStagingRecorder {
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
        _input: &mut (dyn std::io::Read + Send),
    ) -> Result<CommandOutput> {
        self.execute(command)
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.commands.lock().unwrap().push(command.clone());
        let line = format!("{} {}", command.program, command.args.join(" "));
        let stdout = if line.contains("--version") {
            format!("mbx {}", self.container_version).into_bytes()
        } else {
            Vec::new()
        };
        Ok(CommandOutput {
            status: 0,
            stdout,
            stderr: Vec::new(),
        })
    }
}

const SESSION_WORKER_ROOT: &str = "/var/lib/hel/workers/0123456789abcdef0123456789abcdef";

#[cfg(target_os = "linux")]
fn ssh_podman_locator() -> targets::TargetLocator {
    targets::TargetLocator::SshPodman {
        ssh: SshTarget {
            destination: "builder@container-host.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        container_id: "hel-session".into(),
        workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
        borrowed_from: None,
    }
}

#[test]
fn a_local_container_mbx_is_copied_checked_and_only_then_published() {
    let executor = MbxStagingRecorder::new("1.30.0");
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "hel-session".into(),
        workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
    };

    let installed = stage_container_mbx(
        &executor,
        &locator,
        SESSION_WORKER_ROOT,
        Path::new("/home/dev/.local/bin/mbx"),
        "1.30.0",
    )
    .unwrap();

    assert_eq!(installed, Path::new(SESSION_WORKER_ROOT).join("mbx"));
    let lines = executor.lines();
    let staged = lines[0]
        .split_whitespace()
        .last()
        .unwrap()
        .strip_prefix("hel-session:")
        .unwrap()
        .to_owned();
    assert!(
        staged.starts_with(&format!("{SESSION_WORKER_ROOT}/.mbx.mj-mbx-")),
        "{staged}"
    );
    assert!(
        lines[0].starts_with("podman cp /home/dev/.local/bin/mbx "),
        "{lines:#?}"
    );
    assert!(lines[1].contains("chown"), "{lines:#?}");
    assert!(
        lines[2].ends_with(&format!("chmod 755 {staged}")),
        "{lines:#?}"
    );
    assert!(
        lines[3].ends_with(&format!("hel-session {staged} --version")),
        "{lines:#?}"
    );
    assert!(
        lines[4].ends_with(&format!(
            "mv -f -- {staged} {installed}",
            installed = installed.display()
        )),
        "the executable is verified before it takes the stable path: {lines:#?}"
    );
    assert_eq!(lines.len(), 5, "{lines:#?}");
}

#[test]
fn a_container_mbx_that_reports_another_version_never_replaces_the_stable_path() {
    let executor = MbxStagingRecorder::new("1.29.0");
    let locator = targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "hel-session".into(),
        workspace_storage: targets::PodmanWorkspaceLocator::ContainerLayer,
    };

    let error = stage_container_mbx(
        &executor,
        &locator,
        SESSION_WORKER_ROOT,
        Path::new("/home/dev/.local/bin/mbx"),
        "1.30.0",
    )
    .unwrap_err();

    assert!(
        error.to_string().contains("container reports mbx 1.29.0"),
        "{error:#}"
    );
    let lines = executor.lines();
    assert!(
        lines
            .iter()
            .all(|line| !line.contains("'mv'") && !line.contains(" mv ")),
        "{lines:#?}"
    );
    let last = lines.last().unwrap();
    assert!(
        last.contains("rm") && last.contains(".mbx.mj-mbx-"),
        "the failed staging file is removed: {lines:#?}"
    );
    assert!(!last.contains("/home/dev/.local/bin/mbx"), "{last}");
}

#[test]
fn reload_candidate_install_and_cleanup_leave_live_files_intact() {
    // The target is POSIX even when the controller runs on Windows. Verify
    // its cleanup boundary without using the controller's host filesystem.
    let target_root = "/var/lib/hel/workers/test-session";
    let target = targets::TargetLocator::LocalBare {
        worker_root: target_root.into(),
    };
    let recorder = MbxStagingRecorder::new("unused");
    for unsafe_id in ["..", "/", "", "../worker", "a/b", "a\\b"] {
        assert!(remove_reload_candidate(&recorder, &target, target_root, unsafe_id).is_err());
    }
    assert!(recorder.commands.lock().unwrap().is_empty());
    remove_reload_candidate(&recorder, &target, target_root, "candidate").unwrap();
    let commands = recorder.commands.lock().unwrap();
    assert_eq!(commands.len(), 1);
    assert_eq!(commands[0].program, "rm");
    assert_eq!(
        commands[0].args,
        [
            "-rf",
            "--",
            "/var/lib/hel/workers/test-session/reload-candidates/candidate"
        ]
    );
    drop(commands);

    // A real LocalBare worker runs POSIX commands and is not a Windows target.
    #[cfg(unix)]
    check_local_reload_candidate_files();
}

#[cfg(unix)]
fn check_local_reload_candidate_files() {
    let dir = tempfile::tempdir().unwrap();
    let root = dir.path().join("test-session");
    let home = dir.path().join("home");
    let stage = dir.path().join("stage");
    for path in [&root, &home, &stage] {
        std::fs::create_dir_all(path).unwrap();
    }
    for name in ["launch.json", "ownership.json"] {
        std::fs::write(root.join(name), "live").unwrap();
    }
    std::fs::write(home.join("config.toml"), "live profile").unwrap();
    std::fs::write(stage.join("config.toml"), "candidate profile").unwrap();
    let launch = dir.path().join("launch.json");
    let manifest = dir.path().join("manifest.json");
    std::fs::write(&launch, "candidate").unwrap();
    std::fs::write(dir.path().join("peer.json"), "peer").unwrap();
    std::fs::write(&manifest, "manifest").unwrap();
    let root_text = root.to_str().unwrap();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: root_text.into(),
    };
    install_reload_candidate(
        &ProcessExecutor,
        &locator,
        "test-session",
        root_text,
        "candidate",
        &manifest,
        StagedWorkerProfile {
            launch: &launch,
            ownership: &launch,
            profile: &stage,
            shared_login: None,
            shared_paths: &[],
        },
    )
    .unwrap();
    let candidate = root.join("reload-candidates/candidate");
    for name in [
        "launch.json",
        "ownership.json",
        "peer.json",
        "manifest.json",
        "profile/config.toml",
    ] {
        assert!(candidate.join(name).is_file(), "{name}");
    }
    for name in ["launch.json", "ownership.json"] {
        assert_eq!(std::fs::read(root.join(name)).unwrap(), b"live");
    }
    assert_eq!(
        std::fs::read(home.join("config.toml")).unwrap(),
        b"live profile"
    );
    remove_reload_candidate(&ProcessExecutor, &locator, root_text, "candidate").unwrap();
    assert!(!candidate.exists());
    assert_eq!(std::fs::read(root.join("launch.json")).unwrap(), b"live");
}

/// An SSH container host that is a directory on this machine. Its `ssh`
/// commands run their remote line in a real shell, and its `podman` is a
/// script that treats this machine as the container, with `/var/lib/hel`
/// standing at `hel`. Every `podman` call is logged.
#[cfg(target_os = "linux")]
struct SshContainerHost {
    _root: tempfile::TempDir,
    hel: PathBuf,
    home: PathBuf,
    worker_root: PathBuf,
    reviewer_config_root: PathBuf,
    host_mbx: PathBuf,
    log: PathBuf,
    path: String,
    commands: std::sync::Mutex<Vec<CommandSpec>>,
}

#[cfg(target_os = "linux")]
const FAKE_PODMAN: &str = r#"#!/bin/sh
nl='
'
line=podman
for a; do
    case "$a" in *"$nl"*) a='<script>' ;; esac
    line="$line $a"
done
printf '%s\n' "${line# }" | sed 's/^podman //' >> "$FAKE_LOG"
n=$#
while [ "$n" -gt 0 ]; do
    a=$1
    shift
    case "$a" in /var/lib/hel/*) a=$FAKE_HEL/${a#/var/lib/hel/} ;; esac
    set -- "$@" "$a"
    n=$((n - 1))
done
verb=$1
shift
case "$verb" in
    cp) exec cp -- "$1" "${2#*:}" ;;
    exec)
        while :; do
            case "$1" in
                -i) shift ;;
                --user) shift 2 ;;
                *) break ;;
            esac
        done
        shift
        HOME=$FAKE_HOME exec "$@"
        ;;
    *) echo "fake podman: unexpected $verb" >&2; exit 97 ;;
esac
"#;

#[cfg(target_os = "linux")]
impl SshContainerHost {
    fn new(mbx_version: &str) -> Self {
        use std::os::unix::fs::PermissionsExt;

        let root = tempfile::tempdir().unwrap();
        // The fake `podman` is exec'd by the code under test, and its name is
        // looked up on `PATH`. Never exec a file this multi-threaded test just
        // wrote: a concurrent fork keeps it busy (ETXTBSY), and the shell then
        // falls through to the real `podman`.
        let fake_bin = root.path().join("fake-bin");
        std::fs::create_dir_all(&fake_bin).unwrap();
        mj_core::test_hooks::install_script_only_fake(&fake_bin, "podman", FAKE_PODMAN);
        // The host `mbx` is data: the code under test copies it.
        let host_mbx = root.path().join("host/bin/mbx");
        std::fs::create_dir_all(host_mbx.parent().unwrap()).unwrap();
        std::fs::write(&host_mbx, format!("#!/bin/sh\necho 'mbx {mbx_version}'\n")).unwrap();
        std::fs::set_permissions(&host_mbx, std::fs::Permissions::from_mode(0o755)).unwrap();
        let worker_root = root
            .path()
            .join("hel/workers/0123456789abcdef0123456789abcdef");
        std::fs::create_dir_all(worker_root.join("bin")).unwrap();
        std::fs::create_dir_all(root.path().join("home")).unwrap();
        Self {
            hel: root.path().join("hel"),
            home: root.path().join("home"),
            reviewer_config_root: root.path().join("reviewer-xdg"),
            log: root.path().join("podman.log"),
            path: format!("{}:/usr/bin:/bin", fake_bin.display()),
            worker_root,
            host_mbx,
            _root: root,
            commands: Default::default(),
        }
    }

    fn stage(
        &self,
        configuration: &str,
        host_mbx: Option<(&str, &str)>,
    ) -> Result<SshContainerMbx> {
        stage_ssh_container_mbx(
            self,
            &ssh_podman_locator(),
            &self.worker_root.to_string_lossy(),
            configuration,
            std::slice::from_ref(&self.reviewer_config_root),
            host_mbx.map(|(program, version)| HostMbx {
                program: if program.is_empty() {
                    &self.host_mbx
                } else {
                    Path::new(program)
                },
                version,
            }),
        )
    }

    fn podman_calls(&self) -> Vec<String> {
        std::fs::read_to_string(&self.log)
            .unwrap_or_default()
            .lines()
            .map(str::to_owned)
            .collect()
    }

    fn staging_files(&self) -> Vec<String> {
        std::fs::read_dir(&self.worker_root)
            .unwrap()
            .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
            .filter(|name| name.starts_with(".mbx.mj-"))
            .collect()
    }
}

#[cfg(target_os = "linux")]
impl CommandExecutor for SshContainerHost {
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

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.commands.lock().unwrap().push(command.clone());
        assert_eq!(command.program, "ssh", "{command:?}");
        let mut shell = CommandSpec::new("/bin/sh", ["-c", command.args.last().unwrap().as_str()]);
        shell.clear_env = true;
        for (name, value) in [
            ("PATH", self.path.as_str()),
            ("HOME", &self.home.to_string_lossy()),
            ("FAKE_HOME", &self.home.to_string_lossy()),
            ("FAKE_HEL", &self.hel.to_string_lossy()),
            ("FAKE_LOG", &self.log.to_string_lossy()),
        ] {
            shell.env.insert(name.into(), value.into());
        }
        if let Some(input) = command.sensitive_stdin() {
            shell = shell.with_sensitive_stdin(input.to_vec());
        }
        targets::ProcessExecutor.execute(&shell)
    }
}

#[cfg(target_os = "linux")]
const MBX_POLICY: &str = "# secret-policy-marker\n[gc]\nmax_total_size = '50GB'\n\n";

#[cfg(target_os = "linux")]
#[test]
fn an_ssh_container_stages_its_policy_and_mbx_in_one_host_command() {
    use std::os::unix::fs::PermissionsExt;

    let host = SshContainerHost::new("1.30.0");
    let installed = host.stage(MBX_POLICY, Some(("", "1.30.0"))).unwrap();

    let published = host.worker_root.join("mbx");
    assert_eq!(installed, SshContainerMbx::Installed(published.clone()));
    // One round trip, and the policy rode its stdin rather than its arguments.
    let commands = host.commands.lock().unwrap();
    assert_eq!(commands.len(), 1, "{commands:#?}");
    assert_eq!(commands[0].sensitive_stdin(), Some(MBX_POLICY.as_bytes()));
    assert!(
        commands[0]
            .args
            .iter()
            .all(|argument| !argument.contains("secret-policy-marker")),
        "{:?}",
        commands[0].args
    );
    drop(commands);

    let snapshot = host.hel.join("mbx-config/config.toml");
    assert_eq!(std::fs::read_to_string(&snapshot).unwrap(), MBX_POLICY);
    assert_eq!(
        std::fs::metadata(&snapshot).unwrap().permissions().mode() & 0o777,
        0o600
    );
    for link in [
        host.home.join(".config/mbx/config.toml"),
        host.reviewer_config_root.join("mbx/config.toml"),
    ] {
        assert_eq!(std::fs::read_link(&link).unwrap(), snapshot);
    }
    assert_eq!(
        std::fs::metadata(&published).unwrap().permissions().mode() & 0o777,
        0o755
    );
    for name in ["cargo", "mbx"] {
        let launcher = std::fs::read_to_string(host.worker_root.join("bin").join(name)).unwrap();
        assert!(launcher.contains("# mjolnir-mbx-shim"), "{launcher}");
        assert!(
            launcher.contains(&format!("exec '{}' \"$@\"", published.display())),
            "{launcher}"
        );
    }
    assert!(
        host.staging_files().is_empty(),
        "{:?}",
        host.staging_files()
    );
    // The executable is copied, checked, and only then published.
    let calls = host.podman_calls();
    let position = |needle: &str| {
        calls
            .iter()
            .position(|call| call.contains(needle))
            .unwrap_or_else(|| panic!("no podman call with {needle:?}: {calls:#?}"))
    };
    assert!(position("cp ") < position("--version"), "{calls:#?}");
    assert!(position("--version") < position("mv -f --"), "{calls:#?}");
}

#[cfg(target_os = "linux")]
#[test]
fn a_legacy_private_mbx_keeps_its_executable_and_only_gets_the_policy_link() {
    let host = SshContainerHost::new("1.30.0");
    let legacy = host.worker_root.join("bin/mbx");
    std::fs::write(&legacy, "legacy copied mbx executable").unwrap();

    let result = host.stage(MBX_POLICY, Some(("", "1.30.0"))).unwrap();

    assert_eq!(result, SshContainerMbx::Legacy);
    assert_eq!(
        std::fs::read(&legacy).unwrap(),
        b"legacy copied mbx executable"
    );
    assert!(!host.worker_root.join("mbx").exists());
    let snapshot = host.hel.join("mbx-config/config.toml");
    assert_eq!(std::fs::read_to_string(&snapshot).unwrap(), MBX_POLICY);
    assert_eq!(
        std::fs::read_link(host.home.join(".config/mbx/config.toml")).unwrap(),
        snapshot
    );
    assert!(
        host.podman_calls()
            .iter()
            .all(|call| !call.starts_with("cp ")),
        "no executable was copied: {:#?}",
        host.podman_calls()
    );
}

#[cfg(target_os = "linux")]
#[test]
fn a_host_without_mbx_still_stages_the_policy_and_reports_it_missing() {
    let host = SshContainerHost::new("1.30.0");

    let result = host.stage(MBX_POLICY, None).unwrap();

    assert_eq!(result, SshContainerMbx::HostMbxUnavailable);
    assert_eq!(
        std::fs::read_to_string(host.hel.join("mbx-config/config.toml")).unwrap(),
        MBX_POLICY
    );
    assert!(!host.worker_root.join("mbx").exists());
    assert!(
        host.podman_calls()
            .iter()
            .all(|call| !call.starts_with("cp "))
    );
}

#[cfg(target_os = "linux")]
#[test]
fn a_staged_mbx_of_another_version_fails_visibly_and_leaves_no_file_behind() {
    let host = SshContainerHost::new("1.30.0");

    let error = host.stage(MBX_POLICY, Some(("", "1.31.0"))).unwrap_err();

    let message = format!("{error:#}");
    assert!(
        message.contains("verify the staged mbx inside the session container failed"),
        "{message}"
    );
    assert!(
        message.contains("the container reports mbx 1.30.0, but the staged binary is mbx 1.31.0"),
        "{message}"
    );
    assert!(!host.worker_root.join("mbx").exists(), "never published");
    assert!(
        host.staging_files().is_empty(),
        "the staging file was removed: {:?}",
        host.staging_files()
    );
    assert!(!host.worker_root.join("bin/cargo").exists(), "no launchers");
    assert!(
        host.podman_calls()
            .iter()
            .all(|call| !call.contains("mv -f --"))
    );
}

#[cfg(target_os = "linux")]
#[test]
fn a_failed_copy_names_its_step_and_the_hosts_own_executable_is_untouched() {
    let host = SshContainerHost::new("1.30.0");

    let error = host
        .stage(MBX_POLICY, Some(("/nonexistent/host/mbx", "1.30.0")))
        .unwrap_err();

    let message = format!("{error:#}");
    assert!(
        message.contains("copy the host mbx into the session container failed"),
        "{message}"
    );
    assert!(host.staging_files().is_empty());
    assert!(host.host_mbx.exists());
}

#[test]
fn stage_secondary_profile_uses_layered_canonical_skills() {
    use mj_core::skills::{SkillSources, SkillsArchiveFormat, SkillsScope};
    let root = tempfile::tempdir().unwrap();
    let shared = root.path().join(".agents/skills");
    let canonical = root.path().join(".claude");
    let secondary = root.path().join(".claude2");
    let staged = root.path().join("staged");
    for (path, content) in [
        (shared.join("same/old"), "old"),
        (shared.join("shared/file"), "shared"),
        (canonical.join("skills/same/new"), "canonical"),
        (secondary.join("skills/wrong/file"), "wrong"),
    ] {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, content).unwrap();
    }
    let profile =
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, secondary);
    let sources = SkillSources::layered(shared, canonical);
    stage_profile(&profile, &sources, &staged).unwrap();
    let expected = mj_core::skills::session_skills_from_sources(
        profile.kind,
        &sources,
        SkillsArchiveFormat::Gzip,
        SkillsScope::Isolated,
    )
    .unwrap();
    let actual = mj_core::skills::session_skills(
        profile.kind,
        &staged,
        SkillsArchiveFormat::Gzip,
        SkillsScope::Isolated,
    )
    .unwrap();
    assert_eq!(expected, actual);
    assert!(!staged.join("skills/wrong").exists());
    assert!(!staged.join("skills/same/old").exists());
}

#[cfg(unix)]
#[test]
fn layered_staging_preserves_executable_scripts_and_large_override() {
    use mj_core::skills::{SkillSources, SkillsArchiveFormat, SkillsScope};
    use std::os::unix::fs::PermissionsExt;
    let root = tempfile::tempdir().unwrap();
    let shared = root.path().join("shared");
    let home = root.path().join("canonical");
    let secondary = root.path().join("claude2");
    let staged = root.path().join("staged");
    for path in [
        shared.join("common/run"),
        home.join("skills/private/run"),
        shared.join("viz/shared"),
    ] {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(&path, b"script").unwrap();
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
    }
    let asset = home.join("skills/viz/demos/large.bin");
    std::fs::create_dir_all(asset.parent().unwrap()).unwrap();
    let mut bytes = vec![0; mj_core::skills::MAX_SKILLS_FILE_BYTES as usize + 200_000];
    getrandom::fill(&mut bytes).unwrap();
    std::fs::write(asset, bytes).unwrap();
    let profile =
        mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, secondary);
    let sources = SkillSources::layered(shared, home);
    stage_profile(&profile, &sources, &staged).unwrap();
    for path in ["skills/common/run", "skills/private/run"] {
        assert_ne!(
            std::fs::metadata(staged.join(path))
                .unwrap()
                .permissions()
                .mode()
                & 0o111,
            0
        );
    }
    assert!(staged.join("skills/viz/demos/large.bin").is_file());
    assert!(!staged.join("skills/viz/shared").exists());
    let expected = mj_core::skills::session_skills_from_sources(
        profile.kind,
        &sources,
        SkillsArchiveFormat::Gzip,
        SkillsScope::Isolated,
    )
    .unwrap();
    let installed = mj_core::skills::collect_skills(profile.kind, &staged).unwrap();
    assert_eq!(installed, expected);
}

#[cfg(unix)]
#[test]
fn layered_skills_cycle_stops_at_source_root() {
    use mj_core::skills::{SkillSources, SkillsArchiveFormat, SkillsScope};
    for shared_layer in [true, false] {
        let root = tempfile::tempdir().unwrap();
        let shared = root.path().join("shared");
        let home = root.path().join("home");
        let staged = root.path().join("staged");
        let layer = if shared_layer {
            shared.clone()
        } else {
            home.join("skills")
        };
        std::fs::create_dir_all(layer.join("first")).unwrap();
        std::fs::create_dir_all(layer.join("sibling")).unwrap();
        std::fs::write(layer.join("first/file"), b"first").unwrap();
        std::fs::write(layer.join("sibling/file"), b"sibling").unwrap();
        std::os::unix::fs::symlink(&layer, layer.join("first/back")).unwrap();
        let profile = mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            root.path().join("secondary"),
        );
        let sources = SkillSources::layered(&shared, &home);
        stage_profile(&profile, &sources, &staged).unwrap();
        assert!(!staged.join("skills/first/back/sibling").exists());
        let expected = mj_core::skills::session_skills_from_sources(
            profile.kind,
            &sources,
            SkillsArchiveFormat::Gzip,
            SkillsScope::Isolated,
        )
        .unwrap();
        assert_eq!(
            mj_core::skills::collect_skills(profile.kind, &staged).unwrap(),
            expected
        );
    }
}

#[test]
fn staging_and_sync_skip_non_directory_skill_roots() {
    use mj_core::skills::{SkillSources, SkillsArchiveFormat, SkillsScope};
    for shared_is_file in [true, false] {
        for symlink in [false, true] {
            if symlink && !cfg!(unix) {
                continue;
            }
            let root = tempfile::tempdir().unwrap();
            let shared = root.path().join("shared");
            let home = root.path().join("home");
            let staged = root.path().join("staged");
            std::fs::create_dir_all(&home).unwrap();
            let (file_root, valid_root) = if shared_is_file {
                (shared.clone(), home.join("skills"))
            } else {
                (home.join("skills"), shared.clone())
            };
            std::fs::create_dir_all(valid_root.join("skill")).unwrap();
            std::fs::write(valid_root.join("skill/file"), b"valid").unwrap();
            if symlink {
                #[cfg(unix)]
                {
                    let target = root.path().join("file-target");
                    std::fs::write(&target, b"not a directory").unwrap();
                    std::os::unix::fs::symlink(target, &file_root).unwrap();
                }
            } else {
                std::fs::write(&file_root, b"not a directory").unwrap();
            }
            let profile = mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Claude,
                root.path().join("secondary"),
            );
            let sources = SkillSources::layered(shared, home);
            stage_profile(&profile, &sources, &staged).unwrap();
            let expected = mj_core::skills::session_skills_from_sources(
                profile.kind,
                &sources,
                SkillsArchiveFormat::Gzip,
                SkillsScope::Isolated,
            )
            .unwrap();
            assert_eq!(expected.entries().len(), 1);
            assert_eq!(
                mj_core::skills::collect_skills(profile.kind, &staged).unwrap(),
                expected
            );
        }
    }
}

// macOS filesystems reject non-UTF-8 names with EILSEQ, so the names this test
// needs can only exist where the platform allows arbitrary bytes.
#[cfg(all(unix, not(target_os = "macos")))]
#[test]
fn non_utf8_skill_names_stage_and_sync_without_blocking_valid_skills() {
    use mj_core::skills::{SkillSources, SkillsArchiveFormat, SkillsScope};
    use std::os::unix::ffi::OsStringExt;
    let root = tempfile::tempdir().unwrap();
    let shared = root.path().join("shared");
    let home = root.path().join("home");
    let staged = root.path().join("staged");
    let bad = std::ffi::OsString::from_vec(b"bad-\xff".to_vec());
    std::fs::create_dir_all(shared.join("valid")).unwrap();
    std::fs::write(shared.join("valid/file"), b"valid").unwrap();
    std::fs::write(shared.join("valid").join(&bad), b"nested").unwrap();
    std::fs::write(shared.join(&bad), b"shared").unwrap();
    std::fs::create_dir_all(home.join("skills")).unwrap();
    std::fs::write(home.join("skills").join(&bad), b"harness").unwrap();
    let profile = mj_core::config::HarnessProfile::new(
        mj_core::config::HarnessKind::Claude,
        root.path().join("secondary"),
    );
    let sources = SkillSources::layered(&shared, &home);
    stage_profile(&profile, &sources, &staged).unwrap();
    assert_eq!(
        std::fs::read(staged.join("skills").join(&bad)).unwrap(),
        b"harness"
    );
    assert!(staged.join("skills/valid").join(&bad).is_file());
    let expected = mj_core::skills::session_skills_from_sources(
        profile.kind,
        &sources,
        SkillsArchiveFormat::Gzip,
        SkillsScope::Isolated,
    )
    .unwrap();
    assert_eq!(expected.entries().len(), 1);
    assert_eq!(
        mj_core::skills::collect_skills(profile.kind, &staged).unwrap(),
        expected
    );
}
