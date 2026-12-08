use super::*;
use std::sync::atomic::{AtomicUsize, Ordering};

#[cfg(unix)]
use std::os::unix::fs::MetadataExt;

fn source(root: &Path, name: &str) -> PathBuf {
    let path = root.join(name);
    let mut bytes = vec![b'x'; 256 * 1024];
    bytes.extend_from_slice(name.as_bytes());
    bytes.extend_from_slice(mj_core::worker_build::worker_build_stamp().as_bytes());
    std::fs::write(&path, bytes).unwrap();
    path
}

fn target(root: &Path, id: &str) -> targets::TargetLocator {
    let root = root.join(id);
    std::fs::create_dir_all(&root).unwrap();
    targets::TargetLocator::LocalBare {
        worker_root: root.to_string_lossy().into_owned(),
    }
}

fn install(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    id: &str,
    source: &Path,
) {
    install_worker_binary(
        executor,
        locator,
        id,
        &WorkerInstall::Host(source.to_owned()),
        "hel",
    )
    .unwrap();
}

#[derive(Default)]
struct Transfers(AtomicUsize);
impl CommandExecutor for Transfers {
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

    fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
        if command.purpose == "stage replacement Mjolnir worker" {
            self.0.fetch_add(1, Ordering::Relaxed);
        }
        targets::ProcessExecutor.execute(command)
    }
}

#[cfg(unix)]
#[test]
fn concurrent_sessions_share_one_verified_upload_and_swaps_leave_other_links_unchanged() {
    let temp = tempfile::tempdir().unwrap();
    let first = "11111111111111111111111111111111";
    let second = "22222222222222222222222222222222";
    let a = target(temp.path(), first);
    let b = target(temp.path(), second);
    let old = source(temp.path(), "old");
    let new = source(temp.path(), "new");
    let executor = Transfers::default();
    let others: Vec<_> = (0..2)
        .map(|n| {
            let id = format!("{n:032}");
            (target(temp.path(), &id), id)
        })
        .collect();
    std::thread::scope(|scope| {
        scope.spawn(|| install(&executor, &a, first, &old));
        scope.spawn(|| install(&executor, &b, second, &old));
        for (locator, id) in &others {
            scope.spawn(|| install(&executor, locator, id, &old));
        }
    });
    // A repeated install and a normal promotion can both name the inode that
    // is already installed. Plain mv reports these two hard links as an error.
    install(&executor, &a, first, &old);
    let staged = super::super::upgrade::stage_worker_binary_for_upgrade(
        &executor,
        &a,
        first,
        &WorkerInstall::Host(old.clone()),
    )
    .unwrap();
    let owner =
        crate::database::test_fixtures::worker_test_permit(first, "test current worker promotion")
            .unwrap()
            .unwrap();
    staged.install(&owner).unwrap();
    drop(staged);
    drop(owner);
    let a_path = temp.path().join(first).join("hel");
    let b_path = temp.path().join(second).join("hel");
    let digest = mj_core::worker_launch::worker_executable_digest(&old).unwrap();
    let cached = store_root(&a, first).unwrap().join(digest).join("hel");
    assert_eq!(executor.0.load(Ordering::Relaxed), 1);
    assert_eq!(
        a_path.metadata().unwrap().ino(),
        b_path.metadata().unwrap().ino()
    );
    assert_eq!(
        a_path.metadata().unwrap().ino(),
        cached.metadata().unwrap().ino()
    );
    // Initial install, not just upgrade promotion, must replace the directory
    // entry when the old executable shares its inode with another session.
    let profile = temp.path().join("empty-profile");
    std::fs::create_dir(&profile).unwrap();
    let config = temp.path().join("config");
    std::fs::write(&config, b"{}").unwrap();
    std::fs::write(temp.path().join("peer.json"), b"{}").unwrap();
    install_worker_files(
        &executor,
        &a,
        first,
        a_path.parent().unwrap().to_str().unwrap(),
        &temp.path().join("profile").to_string_lossy(),
        &WorkerInstall::Host(new.clone()),
        &config,
        &config,
        &profile,
        None,
        &[],
    )
    .unwrap();
    assert_eq!(
        std::fs::read(&a_path).unwrap(),
        std::fs::read(&new).unwrap()
    );
    assert_eq!(
        std::fs::read(&b_path).unwrap(),
        std::fs::read(&old).unwrap()
    );
    assert_eq!(
        std::fs::read(&cached).unwrap(),
        std::fs::read(&old).unwrap()
    );
    std::fs::remove_dir_all(b_path.parent().unwrap()).unwrap();
    assert!(cached.exists(), "session teardown removed the shared entry");
}

// A gate wait inside `WithoutDeadline` must not end at the wrapped executor's
// deadline: queueing behind another upload does not count against a timeout.
// A real cancellation still ends it.
// Hard-won: #1550: staging time consumed the caller's deadline, so the following stop never ran
#[test]
fn a_gate_wait_outlasts_the_callers_deadline_but_not_a_cancel() {
    let temp = tempfile::tempdir().unwrap();
    let id = "66666666666666666666666666666666";
    let locator = target(temp.path(), id);
    let store = store_root(&locator, id).unwrap();
    let gate = store_gate(&locator, store.to_str().unwrap());
    let held = gate.try_lock("holder", "test hold").expect("a free gate");
    let caller = targets::CancellableProcessExecutor::with_timeout(Duration::from_secs(1));
    let waiter_done = std::sync::atomic::AtomicBool::new(false);
    let (ready, waiting) = std::sync::mpsc::sync_channel(0);
    std::thread::scope(|scope| {
        let waiter = scope.spawn(|| {
            ready.send(()).unwrap();
            let result = lock_gate(&caller, &gate, id, "wait behind the holder").map(|_| ());
            waiter_done.store(true, Ordering::SeqCst);
            result
        });
        waiting.recv().unwrap();
        std::thread::sleep(Duration::from_millis(1500));
        assert!(
            !waiter_done.load(Ordering::SeqCst),
            "the wait ended at the caller's deadline"
        );
        drop(held);
        waiter
            .join()
            .unwrap()
            .expect("the wait proceeds once the gate frees");
    });

    // The control command gets the budget that staging did not use. A later
    // long command still times out: dropping the scope really resumes it.
    let control = targets::CommandSpec::new("sh", ["-c", "sleep 0.2; printf stopped"])
        .purpose("stop worker after staging");
    let output = caller.execute(&control).expect("stop still has its budget");
    assert_eq!(output.status, 0);
    assert_eq!(output.stdout, b"stopped");
    let long = targets::CommandSpec::new("sh", ["-c", "sleep 30"]);
    let error = caller.execute(&long).unwrap_err();
    assert!(error.to_string().contains("timed out"), "{error:#}");

    // A real cancellation ends the wait.
    let cancelled = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let canceller = targets::CancellableProcessExecutor::new(cancelled.clone());
    let held = gate.try_lock("holder", "test hold").expect("a free gate");
    std::thread::scope(|scope| {
        let waiter = scope.spawn(|| {
            lock_gate(
                &targets::WithoutDeadline::new(&canceller),
                &gate,
                id,
                "wait behind the holder",
            )
            .map(|_| ())
        });
        std::thread::sleep(Duration::from_millis(100));
        cancelled.store(true, Ordering::SeqCst);
        assert!(waiter.join().unwrap().is_err());
    });
    drop(held);
    assert!(
        canceller
            .execute(&control)
            .unwrap_err()
            .to_string()
            .contains("cancelled")
    );
    assert!(
        targets::WithoutDeadline::new(&canceller)
            .execute(&control)
            .unwrap_err()
            .to_string()
            .contains("cancelled")
    );
    // Cancellation also interrupts a running staging command while paused.
    cancelled.store(false, Ordering::SeqCst);
    std::thread::scope(|scope| {
        scope.spawn(|| {
            std::thread::sleep(Duration::from_millis(100));
            cancelled.store(true, Ordering::SeqCst);
        });
        let error = targets::WithoutDeadline::new(&canceller)
            .execute(&long)
            .unwrap_err();
        assert!(error.to_string().contains("cancelled"), "{error:#}");
    });
}

// Hard-won: #1577: the upgrade deadline killed a slow worker upload, and the next session restarted it from zero
#[test]
fn a_slow_worker_byte_stream_outlives_the_operation_deadline_but_short_commands_keep_it() {
    // Record which commands consume the operation deadline.
    struct Expired(std::cell::RefCell<Vec<String>>);
    impl CommandExecutor for Expired {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn execute_without_deadline(
            &self,
            command: &CommandSpec,
        ) -> anyhow::Result<targets::CommandOutput> {
            panic!(
                "only the byte stream may ignore the deadline: {}",
                command.purpose
            )
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<targets::CommandOutput> {
            let mut bytes = Vec::new();
            input.read_to_end(&mut bytes)?;
            assert_eq!(bytes, vec![b'x'; 128 * 1024]);
            self.0
                .borrow_mut()
                .push(format!("untimed {}", command.purpose));
            Ok(targets::CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
        fn execute(&self, command: &CommandSpec) -> anyhow::Result<targets::CommandOutput> {
            self.0
                .borrow_mut()
                .push(format!("timed {}", command.purpose));
            Ok(targets::CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let file = temp.path().join("worker");
    std::fs::write(&file, vec![b'x'; 128 * 1024]).unwrap();
    let locator = targets::TargetLocator::SshBare {
        ssh: SshTarget {
            destination: "user@example.test".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: "workspace".into(),
        worker_id: None,
    };
    let executor = Expired(Default::default());
    transfer_binary(&executor, &locator, "session", &file, "store/.upload/hel").unwrap();
    assert_eq!(
        *executor.0.borrow(),
        ["untimed stage replacement Mjolnir worker"]
    );
}

#[cfg(unix)]
#[test]
fn store_collection_reclaims_only_old_unlinked_entries_and_corruption_is_replaced_privately() {
    let temp = tempfile::tempdir().unwrap();
    let id = "33333333333333333333333333333333";
    let locator = target(temp.path(), id);
    let bytes = source(temp.path(), "worker");
    install(&targets::ProcessExecutor, &locator, id, &bytes);
    let root = store_root(&locator, id).unwrap();
    let digest = mj_core::worker_launch::worker_executable_digest(&bytes).unwrap();
    let linked = root.join(&digest).join("hel");
    let unlinked = root.join("a".repeat(64)).join("hel");
    let young = root.join("b".repeat(64)).join("hel");
    let abandoned = root.join(".upload-abandoned");
    std::fs::create_dir(&abandoned).unwrap();
    std::fs::write(abandoned.join("hel.next"), b"partial").unwrap();
    for path in [&unlinked, &young] {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, b"unused").unwrap();
    }
    execute_checked(
        &targets::ProcessExecutor,
        CommandSpec::new(
            "touch",
            [
                "-t",
                "200001010000",
                linked.to_str().unwrap(),
                unlinked.to_str().unwrap(),
                abandoned.to_str().unwrap(),
            ],
        ),
    )
    .unwrap();
    collect(
        &targets::ProcessExecutor,
        &locator,
        root.to_str().unwrap(),
        None,
    )
    .unwrap();
    assert!(linked.exists());
    assert!(!unlinked.exists());
    assert!(!abandoned.exists());
    assert!(young.exists());
    // An old transport-cache entry may have no session links just before an
    // installer needs it. Collection must preserve that in-progress build.
    std::fs::remove_file(temp.path().join(id).join("hel")).unwrap();
    let cached = Transfers::default();
    install(&cached, &locator, id, &bytes);
    assert_eq!(cached.0.load(Ordering::Relaxed), 0);
    // Simulate external corruption via replacement; a repair must not write
    // through any existing inode or trust an unchecked content-addressed name.
    std::fs::remove_file(&linked).unwrap();
    std::fs::write(&linked, b"corrupt").unwrap();
    let executor = Transfers::default();
    install(&executor, &locator, id, &bytes);
    assert_eq!(
        std::fs::read(&linked).unwrap(),
        std::fs::read(&bytes).unwrap()
    );
    assert_eq!(executor.0.load(Ordering::Relaxed), 1);
}

#[cfg(target_os = "linux")]
#[test]
fn cross_filesystem_link_uses_private_copy_without_changing_existing_links() {
    let temp = tempfile::tempdir().unwrap();
    let other = tempfile::tempdir_in("/dev/shm").unwrap();
    assert_ne!(
        temp.path().metadata().unwrap().dev(),
        other.path().metadata().unwrap().dev()
    );
    let id = "44444444444444444444444444444444";
    // The session root may be a mount while its sibling store is on the host
    // filesystem. A symlink reproduces that boundary without mount privileges.
    std::os::unix::fs::symlink(other.path(), temp.path().join(id)).unwrap();
    let locator = targets::TargetLocator::LocalBare {
        worker_root: temp.path().join(id).to_string_lossy().into_owned(),
    };
    let bytes = source(temp.path(), "worker");
    install(&targets::ProcessExecutor, &locator, id, &bytes);
    let installed = other.path().join("hel");
    assert_eq!(
        std::fs::read(installed).unwrap(),
        std::fs::read(&bytes).unwrap()
    );
}

#[test]
fn a_filesystem_without_hard_links_still_installs_verified_private_copies() {
    struct NoLinks {
        bin: PathBuf,
    }
    impl CommandExecutor for NoLinks {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            let mut command = command.clone();
            command.env.insert(
                "PATH".into(),
                format!("{}:{}", self.bin.display(), std::env::var("PATH").unwrap()),
            );
            targets::ProcessExecutor.execute(&command)
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let bin = temp.path().join("bin");
    std::fs::create_dir(&bin).unwrap();
    mj_core::test_hooks::install_fake_command(&bin, "ln", "#!/bin/sh\nexit 1\n");
    let id = "66666666666666666666666666666666";
    let locator = target(temp.path(), id);
    let bytes = source(temp.path(), "worker");
    install(&NoLinks { bin }, &locator, id, &bytes);
    assert_eq!(
        std::fs::read(temp.path().join(id).join("hel")).unwrap(),
        std::fs::read(bytes).unwrap()
    );
}

// Hard-won: 7f871fd03: the wait deadline expired during setup before the installer reached the held store gate.
#[test]
fn a_waiting_installer_observes_cancellation_without_cancelling_the_store_owner() {
    use std::sync::mpsc;
    struct HeldUpload {
        reached: mpsc::Sender<()>,
        release: std::sync::Mutex<mpsc::Receiver<()>>,
    }
    impl CommandExecutor for HeldUpload {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            if command.purpose == "stage replacement Mjolnir worker" {
                self.reached.send(()).unwrap();
                // Keep the original deadlock watchdog, but fail on expiry:
                // never release the gate as though the waiter had finished.
                self.release
                    .lock()
                    .unwrap()
                    .recv_timeout(Duration::from_secs(10))
                    .expect("cancellation test waiter did not finish before the deadlock watchdog");
            }
            targets::ProcessExecutor.execute(command)
        }
    }
    #[derive(Default)]
    struct CancelAtWait(OnceLock<targets::CancellableProcessExecutor>);
    impl CommandExecutor for CancelAtWait {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            self.0
                .get()
                .map_or_else(mj_core::targets::DeadlinePause::none, |executor| {
                    executor.pause_deadline()
                })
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            match self.0.get() {
                Some(executor) => executor.execute(command),
                None => targets::ProcessExecutor.execute(command),
            }
        }

        fn cancellation_requested(&self) -> bool {
            self.0.get().is_some_and(|executor| executor.is_cancelled())
        }

        fn stage_started(&self, stage: targets::ProvisionStage) {
            if stage == targets::ProvisionStage::WaitingForWorkerStore {
                // Cancel only once queued, without racing setup or a clock.
                self.0.get_or_init(|| {
                    targets::CancellableProcessExecutor::new(Arc::new(
                        std::sync::atomic::AtomicBool::new(true),
                    ))
                });
            }
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let first = "77777777777777777777777777777777";
    let second = "88888888888888888888888888888888";
    let a = target(temp.path(), first);
    let b = target(temp.path(), second);
    let bytes = source(temp.path(), "worker");
    let (reached_tx, reached_rx) = mpsc::channel();
    let (release_tx, release_rx) = mpsc::channel();
    let owner = HeldUpload {
        reached: reached_tx,
        release: std::sync::Mutex::new(release_rx),
    };
    std::thread::scope(|scope| {
        // Drop the sender on a setup panic too, so scope can join the owner.
        let release = release_tx;
        let owner_bytes = &bytes;
        let running = scope.spawn(move || install(&owner, &a, first, owner_bytes));
        // If setup fails, dropping the owner's sender wakes this receive.
        reached_rx.recv().unwrap();
        let executor = CancelAtWait::default();
        let result = install_worker_binary(
            &executor,
            &b,
            second,
            &WorkerInstall::Host(bytes.clone()),
            "hel",
        );
        release.send(()).unwrap();
        running.join().unwrap();
        assert!(
            result
                .unwrap_err()
                .to_string()
                .contains("cancelled while wait to publish a worker build")
        );
        assert!(temp.path().join(first).join("hel").exists());
        assert!(!temp.path().join(second).join("hel").exists());
    });
}

#[test]
fn published_builds_install_without_waiting_on_each_other_or_on_an_upload_or_collection() {
    use std::sync::mpsc;
    struct Overlap {
        published_digest: String,
        expected: usize,
        arrived: AtomicUsize,
        overlapped: AtomicUsize,
        collects: AtomicUsize,
        reached: std::sync::Mutex<mpsc::Sender<()>>,
        release: std::sync::Mutex<mpsc::Receiver<()>>,
    }
    impl CommandExecutor for Overlap {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            match command.purpose.as_str() {
                // Another build's upload stays in flight for the whole test.
                "stage replacement Mjolnir worker" => {
                    self.reached.lock().unwrap().send(()).unwrap();
                    let _ = self
                        .release
                        .lock()
                        .unwrap()
                        .recv_timeout(Duration::from_secs(20));
                }
                // Every link of the published build must be in flight at once;
                // serialized installs would leave each one alone here until its
                // deadline.
                "link shared Mjolnir worker into session"
                    if command
                        .args
                        .iter()
                        .any(|arg| arg.contains(&self.published_digest)) =>
                {
                    self.arrived.fetch_add(1, Ordering::SeqCst);
                    let deadline = Instant::now() + Duration::from_secs(10);
                    while self.arrived.load(Ordering::SeqCst) < self.expected
                        && Instant::now() < deadline
                    {
                        std::thread::sleep(Duration::from_millis(5));
                    }
                    if self.arrived.load(Ordering::SeqCst) >= self.expected {
                        self.overlapped.fetch_add(1, Ordering::SeqCst);
                    }
                }
                "collect unused Mjolnir worker binaries" => {
                    self.collects.fetch_add(1, Ordering::SeqCst);
                }
                _ => {}
            }
            targets::ProcessExecutor.execute(command)
        }
    }
    const SESSIONS: usize = 6;
    let temp = tempfile::tempdir().unwrap();
    let published = source(temp.path(), "published");
    let uploading = source(temp.path(), "uploading");
    let seed = "cccccccccccccccccccccccccccccccc";
    install(
        &targets::ProcessExecutor,
        &target(temp.path(), seed),
        seed,
        &published,
    );
    let sessions: Vec<_> = (0..SESSIONS)
        .map(|n| {
            let id = format!("d{n:031}");
            (target(temp.path(), &id), id)
        })
        .collect();
    let uploader = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee";
    let uploader_target = target(temp.path(), uploader);
    let (reached_tx, reached_rx) = mpsc::channel();
    let (release_tx, release_rx) = mpsc::channel();
    let executor = Overlap {
        published_digest: mj_core::worker_launch::worker_executable_digest(&published).unwrap(),
        expected: SESSIONS,
        arrived: AtomicUsize::new(0),
        overlapped: AtomicUsize::new(0),
        collects: AtomicUsize::new(0),
        reached: std::sync::Mutex::new(reached_tx),
        release: std::sync::Mutex::new(release_rx),
    };
    std::thread::scope(|scope| {
        let upload = scope.spawn(|| install(&executor, &uploader_target, uploader, &uploading));
        reached_rx.recv_timeout(Duration::from_secs(5)).unwrap();
        let installs: Vec<_> = sessions
            .iter()
            .map(|(locator, id)| scope.spawn(|| install(&executor, locator, id, &published)))
            .collect();
        for install in installs {
            install.join().unwrap();
        }
        // The upload is still held: nobody queued behind it.
        let _ = release_tx.send(());
        upload.join().unwrap();
    });
    assert_eq!(executor.overlapped.load(Ordering::SeqCst), SESSIONS);
    // Only the upload collects; cached installs skip while it owns the store.
    assert_eq!(executor.collects.load(Ordering::SeqCst), 1);
}

// Hard-won: shared-store review: a foreign collector can unlink a fallback source before cp opens it.
#[test]
fn fallback_reuploads_a_source_retired_between_link_and_copy_but_preserves_other_errors() {
    struct RetiringCopy {
        bin: PathBuf,
        transfers: AtomicUsize,
    }
    impl CommandExecutor for RetiringCopy {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            if command.purpose == "stage replacement Mjolnir worker" {
                self.transfers.fetch_add(1, Ordering::Relaxed);
            }
            let mut command = command.clone();
            command.env.insert(
                "PATH".into(),
                format!("{}:{}", self.bin.display(), std::env::var("PATH").unwrap()),
            );
            targets::ProcessExecutor.execute(&command)
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let id = "99999999999999999999999999999999";
    let locator = target(temp.path(), id);
    let bytes = source(temp.path(), "worker");
    install(&targets::ProcessExecutor, &locator, id, &bytes);
    std::fs::remove_file(temp.path().join(id).join("hel")).unwrap();
    let bin = temp.path().join("bin");
    std::fs::create_dir(&bin).unwrap();
    mj_core::test_hooks::install_fake_command(&bin, "ln", "#!/bin/sh\nexit 1\n");
    // Emulate the other collector after the shell has checked source existence,
    // immediately before cp opens it. Subsequent retries use real cp.
    mj_core::test_hooks::install_fake_command(
        &bin,
        "cp",
        &format!(
            r#"#!/bin/sh
case "$2" in */worker-binaries/*/hel)
    if [ ! -f '{marker}' ]; then
        touch '{marker}'
        rm -f -- "$2"
    fi;;
esac
exec /bin/cp "$@"
"#,
            marker = temp.path().join("retired").display()
        ),
    );
    let executor = RetiringCopy {
        bin: bin.clone(),
        transfers: AtomicUsize::new(0),
    };
    install(&executor, &locator, id, &bytes);
    assert_eq!(executor.transfers.load(Ordering::Relaxed), 1);
    assert_eq!(
        std::fs::read(temp.path().join(id).join("hel")).unwrap(),
        std::fs::read(&bytes).unwrap()
    );
    // A failing copy with its source still present must fail, not retry uploads.
    mj_core::test_hooks::install_fake_command(&bin, "cp", "#!/bin/sh\nexit 1\n");
    let error = install_worker_binary(&executor, &locator, id, &WorkerInstall::Host(bytes), "hel")
        .unwrap_err();
    assert!(
        error.to_string().contains("install shared Mjolnir worker"),
        "{error:#}"
    );
    assert_eq!(executor.transfers.load(Ordering::Relaxed), 1);
}

// Hard-won: shared-store review: SIGKILL skips shell EXIT traps and used to leak a permanent store reference.
#[test]
fn killed_store_pins_are_swept_on_the_next_install_while_live_pins_survive() {
    struct KillLink;
    impl CommandExecutor for KillLink {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            let mut command = command.clone();
            if command.purpose == "link shared Mjolnir worker into session" {
                command.args[1] = command.args[1].replace(
                    "# The private link pins",
                    "kill -KILL $$\n# The private link pins",
                );
            }
            targets::ProcessExecutor.execute(&command)
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    let locator = target(temp.path(), id);
    let bytes = source(temp.path(), "worker");
    let root = temp.path().join(id);
    let error = install_worker_binary(
        &KillLink,
        &locator,
        id,
        &WorkerInstall::Host(bytes.clone()),
        "hel",
    )
    .unwrap_err();
    assert!(
        error.to_string().contains("install shared Mjolnir worker"),
        "{error:#}"
    );
    let stale: Vec<_> = std::fs::read_dir(&root)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .filter(|path| {
            path.file_name()
                .unwrap()
                .to_string_lossy()
                .starts_with("hel.store-")
        })
        .collect();
    assert_eq!(stale.len(), 1);
    assert_eq!(stale[0].metadata().unwrap().nlink(), 2);
    let live_name = "hel.store-live";
    let live = super::super::upgrade::LiveStaging::register_and_sweep(
        &targets::ProcessExecutor,
        &locator,
        id,
        root.to_str().unwrap(),
        live_name,
    )
    .unwrap();
    assert!(!stale[0].exists());
    let digest = mj_core::worker_launch::worker_executable_digest(&bytes).unwrap();
    let cached = store_root(&locator, id).unwrap().join(digest).join("hel");
    let live_path = root.join(live_name);
    std::fs::hard_link(&cached, &live_path).unwrap();
    install(&targets::ProcessExecutor, &locator, id, &bytes);
    assert!(
        live_path.exists(),
        "the next install swept a registered pin"
    );
    drop(live);
    install(&targets::ProcessExecutor, &locator, id, &bytes);
    assert!(!live_path.exists());
    assert_eq!(cached.metadata().unwrap().nlink(), 2);
}

// Hard-won: shared-store review: copying capacity was required even when a cached hard link needed no bytes.
#[test]
fn cached_installs_collect_and_link_on_full_targets_but_uploads_and_fallback_copies_are_refused() {
    use crate::test_isolation::{IsolatedTest, test_name};
    if std::env::var_os("MJ_WORKER_STORE_CAPACITY_CHILD").is_none() {
        let temp = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), "cached_installs_collect_and_link_on_full_targets_but_uploads_and_fallback_copies_are_refused"))
            .isolated_store(temp.path()).env("MJ_WORKER_STORE_CAPACITY_CHILD", "1").run();
        return;
    }
    let temp = tempfile::tempdir().unwrap();
    let id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
    let locator = target(temp.path(), id);
    let bytes = source(temp.path(), "worker");
    let other = source(temp.path(), "new");
    install(&targets::ProcessExecutor, &locator, id, &bytes);
    let store = store_root(&locator, id).unwrap();
    let garbage = store.join("c".repeat(64)).join("hel");
    std::fs::create_dir_all(garbage.parent().unwrap()).unwrap();
    std::fs::write(&garbage, b"unused").unwrap();
    execute_checked(
        &targets::ProcessExecutor,
        CommandSpec::new("touch", ["-t", "200001010000", garbage.to_str().unwrap()]),
    )
    .unwrap();
    let mut sample = crate::target_storage::test_storage_sample("local", 0, 0);
    sample.filesystems.truncate(1);
    sample.filesystems[0].paths = vec![temp.path().to_string_lossy().into_owned()];
    crate::target_storage::record_samples(&[sample], 1);
    // The first install above claimed this interval's collection.
    let _ = std::fs::remove_file(store.join(".collected"));
    let executor = Transfers::default();
    install(&executor, &locator, id, &bytes);
    let profile = temp.path().join("empty-profile");
    std::fs::create_dir(&profile).unwrap();
    let config = temp.path().join("config");
    std::fs::write(&config, b"{}").unwrap();
    std::fs::write(temp.path().join("peer.json"), b"{}").unwrap();
    install_worker_files(
        &executor,
        &locator,
        id,
        temp.path().join(id).to_str().unwrap(),
        temp.path().join("profile").to_str().unwrap(),
        &WorkerInstall::Host(bytes.clone()),
        &config,
        &config,
        &profile,
        None,
        &[],
    )
    .unwrap();
    super::super::upgrade::replace_target_worker_binary_if_stale(
        &executor,
        &locator,
        id,
        &CommandSpec::new("true", Vec::<String>::new()),
        &bytes,
    )
    .unwrap();
    let prepared = super::super::upgrade::stage_worker_binary_for_upgrade(
        &executor,
        &locator,
        id,
        &WorkerInstall::Host(bytes.clone()),
    )
    .unwrap();
    drop(prepared);
    assert!(!garbage.exists(), "capacity refusal skipped collection");
    assert_eq!(executor.0.load(Ordering::Relaxed), 0);
    let error = install_worker_binary(&executor, &locator, id, &WorkerInstall::Host(other), "hel")
        .unwrap_err();
    assert!(crate::target_storage::is_storage_full(&error), "{error:#}");
    struct NoLinks;
    impl CommandExecutor for NoLinks {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            if command.purpose == "link shared Mjolnir worker into session" {
                return Ok(targets::CommandOutput {
                    status: 76,
                    stdout: vec![],
                    stderr: vec![],
                });
            }
            targets::ProcessExecutor.execute(command)
        }
    }
    let error = install_worker_binary(&NoLinks, &locator, id, &WorkerInstall::Host(bytes), "hel")
        .unwrap_err();
    assert!(crate::target_storage::is_storage_full(&error), "{error:#}");
}

/// A wait behind a held gate is its own stage, open from the first failed
/// attempt until the gate is taken, so a lifecycle watching for stalls can
/// tell a queue from a stuck command. A free gate reports nothing.
#[test]
fn a_wait_behind_a_held_store_gate_is_reported_as_a_queue_stage() {
    #[derive(Default)]
    struct Stages(Mutex<Vec<(bool, targets::ProvisionStage)>>);
    impl CommandExecutor for Stages {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            unreachable!("waiting for a gate runs no command: {command:?}");
        }
        fn stage_started(&self, stage: targets::ProvisionStage) {
            self.0.lock().unwrap().push((true, stage));
        }
        fn stage_finished(&self, stage: targets::ProvisionStage) {
            self.0.lock().unwrap().push((false, stage));
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let locator = target(temp.path(), "33333333333333333333333333333333");
    let gate = store_gate(&locator, "queue-stage-test");
    let stages = Stages::default();
    drop(lock_gate(&stages, &gate, "free", "take a free gate").unwrap());
    assert!(stages.0.lock().unwrap().is_empty());

    let held = gate.try_lock("holder", "hold the gate").unwrap();
    std::thread::scope(|scope| {
        let waiter = scope.spawn(|| {
            drop(lock_gate(&stages, &gate, "waiter", "wait for the gate").unwrap());
        });
        while stages.0.lock().unwrap().is_empty() {
            std::thread::sleep(Duration::from_millis(5));
        }
        assert_eq!(
            *stages.0.lock().unwrap(),
            vec![(true, targets::ProvisionStage::WaitingForWorkerStore)],
            "the stage is open while the gate is held"
        );
        drop(held);
        waiter.join().unwrap();
    });
    assert_eq!(
        *stages.0.lock().unwrap(),
        vec![
            (true, targets::ProvisionStage::WaitingForWorkerStore),
            (false, targets::ProvisionStage::WaitingForWorkerStore)
        ]
    );
}

// Hard-won: #1626: concurrent publication after a failed ln misclassified missing source as no hard-link support
#[cfg(unix)]
#[test]
fn concurrent_publication_after_initial_link_miss_hard_links_instead_of_copying() {
    use std::os::unix::fs::PermissionsExt;

    struct WithPathPrefix {
        bin_dir: PathBuf,
        copy_calls: AtomicUsize,
    }

    impl CommandExecutor for WithPathPrefix {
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

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            if command.purpose == "link shared Mjolnir worker into session" {
                if command.args.last().map(String::as_str) == Some("copy") {
                    self.copy_calls.fetch_add(1, Ordering::Relaxed);
                }
                let mut wrapped = command.clone();
                let current_path = std::env::var("PATH").unwrap_or_default();
                wrapped.env.insert(
                    "PATH".into(),
                    format!("{}:{current_path}", self.bin_dir.display()),
                );
                return targets::ProcessExecutor.execute(&wrapped);
            }
            targets::ProcessExecutor.execute(command)
        }
    }

    let temp = tempfile::tempdir().unwrap();
    let id_race = "44444444444444444444444444444444";
    let locator_race = target(temp.path(), id_race);
    let binary = source(temp.path(), "worker-race");
    let digest = mj_core::worker_launch::worker_executable_digest(&binary).unwrap();
    let cached = store_root(&locator_race, id_race)
        .unwrap()
        .join(&digest)
        .join("hel");

    // Wrapper `ln`: on the first call, let real `ln` fail on the missing source,
    // then publish the source before returning the failure so the script's
    // post-failure existence check sees it present. Subsequent calls use real `ln`.
    let race_bin = temp.path().join("race-bin");
    std::fs::create_dir(&race_bin).unwrap();
    let marker = temp.path().join("ln-first-call");
    let real_ln = "/bin/ln";
    let real_ln = if Path::new(real_ln).exists() {
        real_ln
    } else {
        "/usr/bin/ln"
    };
    let race_ln = race_bin.join("ln");
    std::fs::write(
        &race_ln,
        format!(
            "#!/bin/sh\n\
             if [ ! -e '{marker}' ]; then\n\
                 : > '{marker}'\n\
                 '{real_ln}' \"$@\" 2>/dev/null\n\
                 status=$?\n\
                 mkdir -p -- '{cached_dir}'\n\
                 cp -- '{binary}' '{cached}'\n\
                 exit $status\n\
             fi\n\
             exec '{real_ln}' \"$@\"\n",
            marker = marker.display(),
            cached_dir = cached.parent().unwrap().display(),
            binary = binary.display(),
            cached = cached.display(),
        ),
    )
    .unwrap();
    std::fs::set_permissions(&race_ln, std::fs::Permissions::from_mode(0o755)).unwrap();

    let race_exec = WithPathPrefix {
        bin_dir: race_bin,
        copy_calls: AtomicUsize::new(0),
    };
    install(&race_exec, &locator_race, id_race, &binary);

    let dest_race = temp.path().join(id_race).join("hel");
    assert_eq!(
        race_exec.copy_calls.load(Ordering::Relaxed),
        0,
        "concurrent publication should hard-link on retry instead of copying"
    );
    assert_eq!(
        dest_race.metadata().unwrap().ino(),
        cached.metadata().unwrap().ino(),
        "installed worker must share the published store inode"
    );

    // Genuine no-hard-link fallback: `ln` always fails even though the source is present.
    let id_nolink = "55555555555555555555555555555555";
    let locator_nolink = target(temp.path(), id_nolink);
    let nolink_bin = temp.path().join("nolink-bin");
    std::fs::create_dir(&nolink_bin).unwrap();
    let nolink_ln = nolink_bin.join("ln");
    std::fs::write(&nolink_ln, "#!/bin/sh\nexit 1\n").unwrap();
    std::fs::set_permissions(&nolink_ln, std::fs::Permissions::from_mode(0o755)).unwrap();

    let nolink_exec = WithPathPrefix {
        bin_dir: nolink_bin,
        copy_calls: AtomicUsize::new(0),
    };
    install(&nolink_exec, &locator_nolink, id_nolink, &binary);

    let dest_nolink = temp.path().join(id_nolink).join("hel");
    assert_eq!(
        nolink_exec.copy_calls.load(Ordering::Relaxed),
        1,
        "genuine hard-link failure must still fall back to copy"
    );
    assert_ne!(
        dest_nolink.metadata().unwrap().ino(),
        cached.metadata().unwrap().ino(),
        "copied fallback must have its own inode"
    );
    assert_eq!(
        std::fs::read(&dest_nolink).unwrap(),
        std::fs::read(&binary).unwrap()
    );
}

#[test]
fn ssh_container_script_reuses_verified_pins_heals_corruption_and_cleans_failed_copies() {
    use crate::test_isolation::{IsolatedTest, test_name};
    if std::env::var_os("MJ_SSH_CONTAINER_STORE_CHILD").is_none() {
        let temp = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "ssh_container_script_reuses_verified_pins_heals_corruption_and_cleans_failed_copies",
        ))
        .isolated_store(temp.path())
        .env("MJ_SSH_CONTAINER_STORE_CHILD", "1")
        .run();
        return;
    }

    use std::os::unix::fs::PermissionsExt;
    struct ShellHost {
        root: PathBuf,
        calls: AtomicUsize,
    }
    impl CommandExecutor for ShellHost {
        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            assert!(command.ssh_gzip_stdin);
            let mut local = CommandSpec::new("sh", ["-c", command.args.last().unwrap()]);
            local.cwd = Some(self.root.clone());
            local
                .env
                .insert("HOME".into(), self.root.display().to_string());
            local.env.insert(
                "PATH".into(),
                format!("{}:/usr/bin:/bin", self.root.join("bin").display()),
            );
            targets::ProcessExecutor.execute_with_stdin(&local, input)
        }
        fn execute_without_deadline(
            &self,
            command: &CommandSpec,
        ) -> Result<targets::CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> targets::DeadlinePause {
            targets::DeadlinePause::none()
        }

        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            self.calls.fetch_add(1, Ordering::Relaxed);
            let mut local = CommandSpec::new("sh", ["-c", command.args.last().unwrap()]);
            local.cwd = Some(self.root.clone());
            local
                .env
                .insert("HOME".into(), self.root.display().to_string());
            local.env.insert(
                "PATH".into(),
                format!("{}:/usr/bin:/bin", self.root.join("bin").display()),
            );
            targets::ProcessExecutor.execute(&local)
        }
    }
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path();
    std::fs::create_dir(root.join("bin")).unwrap();
    // These commands run inside the simulated Linux container even when the
    // controller running this fixture is macOS.
    let sha256 = if cfg!(target_os = "macos") {
        "/usr/bin/shasum -a 256"
    } else {
        "/usr/bin/sha256sum"
    };
    for (name, body) in [
        ("podman", "#!/bin/sh\ncase $1 in exec) shift; if [ \"$1\" = --user ]; then shift 2; fi; shift; exec \"$@\";; cp) cp -- \"$2\" \"${3#*:}\" || exit $?; [ ! -e \"$HOME/fail-cp\" ];; *) exit 1;; esac\n".to_owned()),
        ("uname", "#!/bin/sh\n[ \"$1\" = -s ] || exit 1\nprintf 'Linux\\n'\n".to_owned()),
        ("sha256sum", format!("#!/bin/sh\necho hash >> '{}'\nexec {sha256} \"$@\"\n", root.join("hashes").display())),
    ] {
        let path = root.join("bin").join(name);
        std::fs::write(&path, body).unwrap();
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
    }
    if cfg!(target_os = "macos") {
        let stat = root.join("bin/stat");
        std::fs::write(
            &stat,
            "#!/bin/sh\nif [ \"$1\" = -c ] && [ \"$2\" = '%u:%g' ] && [ \"$3\" = -- ]; then shift 3; exec /usr/bin/stat -f '%u:%g' \"$@\"; fi\nexec /usr/bin/stat \"$@\"\n",
        )
        .unwrap();
        std::fs::set_permissions(stat, std::fs::Permissions::from_mode(0o755)).unwrap();
        mj_core::test_hooks::install_fake_command(
            &root.join("bin"),
            "chown",
            "#!/bin/sh\nif [ \"$1\" = -R ] && [ \"$3\" = -- ]; then owner=$2; shift 3; exec /usr/sbin/chown -R -- \"$owner\" \"$@\"; fi\nexec /usr/sbin/chown \"$@\"\n",
        );
    }
    let id = "cccccccccccccccccccccccccccccccc";
    let locator = targets::TargetLocator::SshPodman {
        ssh: SshTarget {
            destination: "fake".into(),
            ssh_args: vec![],
            os: Default::default(),
        },
        container_id: targets::resource_name(id).unwrap(),
        borrowed_from: None,
        workspace_storage: Default::default(),
    };
    let binary = source(root, "binary");
    let digest = mj_core::worker_launch::worker_executable_digest(&binary).unwrap();
    let host_dir = root
        .join(".local/share/hel/workers/worker-binaries")
        .join(&digest);
    std::fs::create_dir_all(&host_dir).unwrap();
    std::fs::copy(&binary, host_dir.join("hel")).unwrap();
    let store = root.join("container-store").display().to_string();
    let destination = root.join("hel").display().to_string();
    let temporary = root.join("pin").display().to_string();
    let executor = ShellHost {
        root: root.into(),
        calls: AtomicUsize::new(0),
    };
    for expected in [1, 2] {
        install_ssh_container(
            &executor,
            &locator,
            id,
            &binary,
            &destination,
            &temporary,
            &store,
            &digest,
        )
        .unwrap();
        assert_eq!(
            std::fs::read(&destination).unwrap(),
            std::fs::read(&binary).unwrap()
        );
        assert_eq!(executor.calls.load(Ordering::Relaxed), expected);
        assert_eq!(
            std::fs::read_to_string(root.join("hashes"))
                .unwrap()
                .lines()
                .count(),
            expected
        );
    }
    // The cold copy's active upload can trigger collection. A clean warm
    // one-build store must skip it once that staging directory is gone.
    let _ = std::fs::remove_file(Path::new(&store).join(".collected"));
    install_ssh_container(
        &executor,
        &locator,
        id,
        &binary,
        &destination,
        &temporary,
        &store,
        &digest,
    )
    .unwrap();
    assert!(!Path::new(&store).join(".collected").exists());
    let abandoned = Path::new(&store).join(".upload-abandoned");
    std::fs::create_dir(&abandoned).unwrap();
    std::fs::write(abandoned.join("hel"), vec![0; 256 * 1024]).unwrap();
    execute_checked(
        &targets::ProcessExecutor,
        CommandSpec::new("touch", ["-t", "200001010000", abandoned.to_str().unwrap()]),
    )
    .unwrap();
    install_ssh_container(
        &executor,
        &locator,
        id,
        &binary,
        &destination,
        &temporary,
        &store,
        &digest,
    )
    .unwrap();
    assert!(!abandoned.exists());
    std::fs::remove_file(Path::new(&store).join(".collected")).unwrap();
    let stale = Path::new(&store).join("d".repeat(64)).join("hel");
    std::fs::create_dir_all(stale.parent().unwrap()).unwrap();
    std::fs::write(&stale, b"unused").unwrap();
    execute_checked(
        &targets::ProcessExecutor,
        CommandSpec::new("touch", ["-t", "200001010000", stale.to_str().unwrap()]),
    )
    .unwrap();
    install_ssh_container(
        &executor,
        &locator,
        id,
        &binary,
        &destination,
        &temporary,
        &store,
        &digest,
    )
    .unwrap();
    assert!(!stale.exists());
    assert!(Path::new(&store).join(".collected").exists());
    for corrupt_host in [false, true] {
        std::fs::write(format!("{store}/{digest}/hel"), b"corrupt").unwrap();
        if corrupt_host {
            std::fs::write(host_dir.join("hel"), b"corrupt host").unwrap();
        }
        install_ssh_container(
            &executor,
            &locator,
            id,
            &binary,
            &destination,
            &temporary,
            &store,
            &digest,
        )
        .unwrap();
        assert_eq!(
            std::fs::read(&destination).unwrap(),
            std::fs::read(&binary).unwrap()
        );
        assert_eq!(
            std::fs::read(host_dir.join("hel")).unwrap(),
            std::fs::read(&binary).unwrap()
        );
    }
    std::fs::remove_file(format!("{store}/{digest}/hel")).unwrap();
    std::fs::write(root.join("fail-cp"), b"").unwrap();
    assert!(
        install_ssh_container(
            &executor,
            &locator,
            id,
            &binary,
            &destination,
            &temporary,
            &store,
            &digest
        )
        .is_err()
    );
    assert!(std::fs::read_dir(&store).unwrap().all(|entry| {
        !entry
            .unwrap()
            .file_name()
            .to_string_lossy()
            .starts_with(".upload-")
    }));
    std::fs::remove_file(root.join("fail-cp")).unwrap();
    std::fs::hard_link(&destination, format!("{store}/{digest}/hel")).unwrap();
    let mut sample = crate::target_storage::test_storage_sample(
        &crate::target_storage::storage_host(&locator),
        0,
        0,
    );
    sample.filesystems.truncate(1);
    sample.filesystems[0].paths = vec![targets::storage::normalize_target_path(
        targets::storage::ContainerStorage::Podman.path(),
        sample.home.as_deref(),
    )];
    crate::target_storage::record_samples(&[sample], 1);
    install_ssh_container(
        &executor,
        &locator,
        id,
        &binary,
        &destination,
        &temporary,
        &store,
        &digest,
    )
    .unwrap();
    std::fs::remove_file(format!("{store}/{digest}/hel")).unwrap();
    let error = install_ssh_container(
        &executor,
        &locator,
        id,
        &binary,
        &destination,
        &temporary,
        &store,
        &digest,
    )
    .unwrap_err();
    assert!(crate::target_storage::is_storage_full(&error), "{error:#}");
}

#[test]
fn image_install_collects_a_single_leftover_host_binary() {
    let temp = tempfile::tempdir().unwrap();
    let id = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee";
    let locator = target(temp.path(), id);
    let binary = source(temp.path(), "binary");
    install(&targets::ProcessExecutor, &locator, id, &binary);
    let store = store_root(&locator, id).unwrap();
    let digest = mj_core::worker_launch::worker_executable_digest(&binary).unwrap();
    let cached = store.join(digest).join("hel");
    execute_checked(
        &targets::ProcessExecutor,
        CommandSpec::new("touch", ["-t", "200001010000", cached.to_str().unwrap()]),
    )
    .unwrap();
    let destination = temp.path().join(id).join("hel");
    install_binary_at(
        &targets::ProcessExecutor,
        &locator,
        id,
        None,
        destination.to_str().unwrap(),
        None,
    )
    .unwrap();
    assert_eq!(
        std::fs::read_link(destination).unwrap(),
        Path::new(IMAGE_WORKER)
    );
    assert!(!cached.exists());
    assert!(store.join(".collected").exists());
}
