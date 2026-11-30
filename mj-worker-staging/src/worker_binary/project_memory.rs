use super::*;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

/// Claude Code's switch for its auto-memory directory and memory reminder.
pub const CLAUDE_DISABLE_AUTO_MEMORY_ENV: &str = "CLAUDE_CODE_DISABLE_AUTO_MEMORY";

pub fn project_memory_launch(
    session: &mj_core::state::SessionRecord,
    checkout: &mj_core::state::Checkout<'_>,
    bundle: Option<&ProjectBundle>,
    workspace: &(String, Vec<String>),
    target_profile_home: &str,
    parent_worktree: Option<&mj_core::state::ManagedWorktree>,
    pinned_key: Option<&str>,
) -> Result<ProjectMemoryLaunchConfig> {
    // A sub-agent works in its owner's checkout. For an isolated owner that is
    // the owner's own clone, not the project, so the child takes the owner's
    // checkout for its identity and shares the owner's memory (R10-4).
    let project_key = if let Some(project) = &session.project {
        project.memory_identity()?.key()?
    } else if let Some(key) = pinned_key {
        key.to_owned()
    } else {
        ProjectMemoryIdentity::for_legacy_session(session, checkout, bundle, parent_worktree)?
            .key()?
    };
    let replica_slug = project_memory_replica_slug(&project_key, &session.id);
    let project_root = mj_core::target_path::join(
        Path::new(target_profile_home),
        &Path::new("projects").join(replica_slug),
    );
    let root = mj_core::target_path::join(&project_root, Path::new("memory"));
    let baseline_root =
        mj_core::target_path::join(&project_root, Path::new(".hel-memory-baseline"));
    let mut repository_roots = std::collections::BTreeMap::new();
    if let Some(bundle) = bundle {
        let target_roots =
            std::iter::once(workspace.0.as_str()).chain(workspace.1.iter().map(String::as_str));
        let repositories = std::iter::once(bundle.primary().context("bundle primary is missing")?)
            .chain(
                bundle
                    .repositories
                    .iter()
                    .filter(|repository| repository.id != bundle.primary_repo),
            );
        repository_roots.extend(
            repositories
                .zip(target_roots)
                .map(|(repository, root)| (repository.id.clone(), PathBuf::from(root))),
        );
    }
    Ok(ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key,
        root,
        baseline_root,
        repository_roots,
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    })
}

pub fn project_memory_replica_slug(project_key: &str, session_id: &str) -> String {
    format!("hel-{}-{session_id}", &project_key[..16])
}

pub fn project_memory_mcp_delivery(
    harness: mj_core::config::HarnessKind,
    target: &targets::TargetLocator,
) -> ProjectMemoryMcpDelivery {
    if harness == mj_core::config::HarnessKind::Kimi
        && !matches!(target, targets::TargetLocator::LocalBare { .. })
    {
        ProjectMemoryMcpDelivery::HarnessProfile
    } else {
        ProjectMemoryMcpDelivery::Acp
    }
}

pub fn canonical_memory_root(project_key: &str) -> PathBuf {
    DataLayout::current()
        .projects_dir()
        .join(project_key)
        .join("memory")
}

pub fn stage_memory_seed(memory: &ProjectMemoryLaunchConfig, seed: &Path) -> Result<()> {
    let snapshot =
        mj_core::project_memory::read_canonical(&canonical_memory_root(&memory.project_key))?;
    // An empty snapshot still needs a directory to transfer to the worker.
    std::fs::create_dir_all(seed)?;
    mj_core::project_memory::render_memory_tree(seed, &snapshot, false)?;
    Ok(())
}

/// Read the canonical-memory snapshot already copied into this launch's stage.
pub fn staged_memory_index(seed: &Path) -> Result<Option<String>> {
    mj_core::project_memory::ProjectMemoryStore::new(seed).startup_index()
}

/// Transfer the seed independently of the profile overlay.
pub fn install_memory_seed(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    seed: &Path,
    destination: &Path,
) -> Result<()> {
    static STAGING_COUNTER: AtomicU64 = AtomicU64::new(0);

    let mut archive = tar::Builder::new(Vec::new());
    archive.append_dir_all(".", seed)?;
    let bytes = archive.into_inner()?;
    let counter = STAGING_COUNTER.fetch_add(1, Ordering::Relaxed);
    let nonce = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos();
    let staging_name = format!(
        ".memory-seed-stage-{}-{counter}-{nonce}",
        std::process::id()
    );
    // The sweep below is race-free by construction: every production caller runs
    // under the per-session exclusive `worker_lifecycle` owner, and `parent` is a
    // session-private replica directory (`hel-<project>-<session_id>`), so no
    // concurrent transfer can be using a sibling staging directory here.
    let command = targets::command_on_locator(
        mj_core::targets::SshTrafficClass::Bulk,
        locator,
        session_id,
        vec![
            "sh".into(),
            "-c".into(),
            r#"set -e
umask 077
case "$1" in
    */*) parent=${1%/*}; [ -n "$parent" ] || parent=/ ;;
    *) parent=. ;;
esac
mkdir -p -- "$parent"
for stale in "${parent%/}"/.memory-seed-stage-* "${parent%/}"/.memory-seed-stage.*; do
    [ -e "$stale" ] || [ -L "$stale" ] || continue
    rm -rf -- "$stale"
done
tmp="${parent%/}/$2"
mkdir -- "$tmp"
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
tar -xf - -C "$tmp"
rm -rf -- "$1"
mv -- "$tmp" "$1"
trap - EXIT HUP INT TERM"#
                .into(),
            "mj-memory-seed".into(),
            destination.to_string_lossy().into_owned(),
            staging_name,
        ],
        "install project memory seed",
    )?;
    let output = executor.execute_with_stdin(&command, &mut bytes.as_slice())?;
    targets::checked_command_output(&command, output)?;
    Ok(())
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::sync::{Mutex, mpsc};

    enum Transfer {
        Paused {
            reached: mpsc::Sender<()>,
            release: Mutex<mpsc::Receiver<()>>,
        },
        Truncated,
    }

    struct LocalTransfer(Transfer);

    impl CommandExecutor for LocalTransfer {
        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            targets::ProcessExecutor.execute(command)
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

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            match &self.0 {
                Transfer::Truncated => {
                    let mut bytes = Vec::new();
                    input.read_to_end(&mut bytes)?;
                    bytes.truncate(128 * 1024);
                    targets::ProcessExecutor.execute_with_stdin(command, &mut bytes.as_slice())
                }
                Transfer::Paused { reached, release } => {
                    struct PausedRead<'a> {
                        input: &'a mut (dyn Read + Send),
                        reached: &'a mpsc::Sender<()>,
                        release: &'a Mutex<mpsc::Receiver<()>>,
                        sent: usize,
                        paused: bool,
                    }
                    impl Read for PausedRead<'_> {
                        fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
                            if self.sent >= 128 * 1024 && !self.paused {
                                self.paused = true;
                                self.reached.send(()).unwrap();
                                let _ = self.release.lock().unwrap().recv();
                            }
                            let read = self.input.read(buf)?;
                            self.sent += read;
                            Ok(read)
                        }
                    }
                    targets::ProcessExecutor.execute_with_stdin(
                        command,
                        &mut PausedRead {
                            input,
                            reached,
                            release,
                            sent: 0,
                            paused: false,
                        },
                    )
                }
            }
        }
    }

    #[test]
    fn seed_transfer_publishes_only_after_extraction_and_cleans_corrupt_tar() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(seed.join("note.md"), vec![b'x'; 512 * 1024]).unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };
        let (reached, waiting) = mpsc::channel();
        let (release, released) = mpsc::channel();
        let executor = LocalTransfer(Transfer::Paused {
            reached,
            release: Mutex::new(released),
        });
        struct ReleaseOnDrop(Option<mpsc::Sender<()>>);
        impl ReleaseOnDrop {
            fn release(&mut self) {
                if let Some(tx) = self.0.take() {
                    let _ = tx.send(());
                }
            }
        }
        impl Drop for ReleaseOnDrop {
            fn drop(&mut self) {
                self.release();
            }
        }
        std::thread::scope(|scope| {
            let mut release = ReleaseOnDrop(Some(release));
            let work = scope.spawn(|| {
                install_memory_seed(&executor, &locator, "session-1", &seed, &destination)
            });
            if waiting.recv_timeout(Duration::from_secs(10)).is_err() {
                release.release();
                panic!("seed transfer did not reach its gate: {:?}", work.join());
            }
            assert_eq!(
                std::fs::read_to_string(destination.join("old.md")).unwrap(),
                "old"
            );
            assert!(!destination.join("note.md").exists());
            release.release();
            work.join().unwrap().unwrap();
        });
        assert_eq!(
            std::fs::read(destination.join("note.md")).unwrap().len(),
            512 * 1024
        );
        assert!(!destination.join("old.md").exists());
        let error = install_memory_seed(
            &LocalTransfer(Transfer::Truncated),
            &locator,
            "session-1",
            &seed,
            &destination,
        );
        assert!(error.is_err());
        assert_eq!(
            std::fs::read(destination.join("note.md")).unwrap().len(),
            512 * 1024
        );
        assert!(std::fs::read_dir(&parent).unwrap().all(|entry| {
            !entry
                .unwrap()
                .file_name()
                .to_string_lossy()
                .starts_with(".memory-seed-stage")
        }));
    }

    #[test]
    fn install_memory_seed_sweeps_abandoned_staging_directories() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(seed.join("nested")).unwrap();
        std::fs::write(seed.join("note.md"), "new").unwrap();
        std::fs::write(seed.join("nested/deep.md"), "deep").unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        for stale in [
            ".memory-seed-stage-1234-0-5678",
            ".memory-seed-stage.deadbeef",
        ] {
            let partial = parent.join(stale).join("nested");
            std::fs::create_dir_all(&partial).unwrap();
            std::fs::write(partial.join("partial.md"), vec![b'x'; 1024]).unwrap();
        }
        let memory = parent.join("memory");
        std::fs::create_dir_all(memory.join("topic")).unwrap();
        std::fs::write(memory.join("index.md"), "keep").unwrap();
        std::fs::write(memory.join("topic/topic.md"), "keep topic").unwrap();
        let baseline = parent.join(".hel-memory-baseline");
        std::fs::create_dir_all(baseline.join("topic")).unwrap();
        std::fs::write(baseline.join("index.md"), "keep baseline").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };

        install_memory_seed(
            &targets::ProcessExecutor,
            &locator,
            "session-1",
            &seed,
            &destination,
        )
        .unwrap();

        assert_eq!(
            std::fs::read_to_string(destination.join("note.md")).unwrap(),
            "new"
        );
        assert_eq!(
            std::fs::read_to_string(destination.join("nested/deep.md")).unwrap(),
            "deep"
        );
        assert!(!destination.join("old.md").exists());
        assert_eq!(
            std::fs::read_to_string(memory.join("index.md")).unwrap(),
            "keep"
        );
        assert_eq!(
            std::fs::read_to_string(memory.join("topic/topic.md")).unwrap(),
            "keep topic"
        );
        assert_eq!(
            std::fs::read_to_string(baseline.join("index.md")).unwrap(),
            "keep baseline"
        );
        let mut names = std::fs::read_dir(&parent)
            .unwrap()
            .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
            .collect::<Vec<_>>();
        names.sort();
        assert_eq!(
            names,
            vec![
                ".hel-memory-baseline".to_owned(),
                ".hel-memory-seed".to_owned(),
                "memory".to_owned(),
            ]
        );
    }
}
