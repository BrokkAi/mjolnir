use mj_core::config::HarnessKind;
use serde_json::json;

use super::*;
use crate::database::test_fixtures::test_git as git;
use mj_checkpoint::archive::*;
use std::cell::RefCell;

use mj_checkpoint::archive::{
    CanonicalExecutionState, CanonicalQueuedCommandKind, CanonicalQueuedPrompt,
    CanonicalSessionState, CanonicalTranscriptItem,
};
use mj_core::targets::CommandOutput;

const SESSION: &str = "018f9dd2-a3b4-7c8d-9000-123456789abc";

const NATIVE: &str = "0190aabb-ccdd-7eef-9000-abcdef012345";

fn ssh() -> crate::targets::SshTarget {
    crate::targets::SshTarget {
        destination: "dev@example.test".into(),
        ssh_args: vec!["-p".into(), "2222".into()],
        os: Default::default(),
    }
}

fn locators() -> Vec<TargetLocator> {
    let name = mj_core::targets::resource_name(SESSION).unwrap();
    vec![
        TargetLocator::LocalBare {
            worker_root: format!("/var/lib/hel/workers/{SESSION}"),
        },
        TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name.clone(),
            workspace_storage: Default::default(),
        },
        TargetLocator::AppleContainer {
            borrowed_from: None,
            container_id: name.clone(),
        },
        TargetLocator::AwsEc2 {
            profile: "default".into(),
            region: "us-east-1".into(),
            instance_id: "i-0123456789abcdef0".into(),
            ssh: ssh(),
            workspace: format!("~/hel/{SESSION}"),
        },
        TargetLocator::SshBare {
            worker_id: None,
            ssh: ssh(),
            workspace: format!("~/hel/{SESSION}"),
        },
        TargetLocator::SshPodman {
            borrowed_from: None,
            ssh: ssh(),
            container_id: name,
            workspace_storage: Default::default(),
        },
    ]
}

fn fixture(temp: &Path) -> (CheckpointExportSpec, PathBuf) {
    let worker_root = temp.join("worker").join(SESSION);
    fs::create_dir_all(&worker_root).unwrap();
    let harness_home = temp.join("codex");
    let native = harness_home.join("sessions/2026/08/09");
    fs::create_dir_all(&native).unwrap();
    fs::write(native.join(format!("rollout-{NATIVE}.jsonl")), b"native").unwrap();
    let workspace = temp.join("workspace");
    let repository = workspace.join("app");
    fs::create_dir_all(&repository).unwrap();
    git(&repository, &["init"]);
    git(&repository, &["config", "user.email", "hel@example.test"]);
    git(&repository, &["config", "user.name", "Hel Test"]);
    fs::write(repository.join("README.md"), b"hello").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-m", "base"]);
    git(
        &repository,
        &[
            "remote",
            "add",
            "origin",
            "https://github.com/example/app.git",
        ],
    );
    let base = git(&repository, &["rev-parse", "HEAD"]);
    let output = worker_root.join("source.hel.zip");
    (
        CheckpointExportSpec {
            consent: Default::default(),
            report_directories: None,
            protocol_version: CHECKPOINT_EXPORT_PROTOCOL_VERSION,
            session: SessionManifest {
                id: SESSION.into(),
                title: "test".into(),
                harness_kind: HarnessKind::Codex,
                profile_id: "codex-1".into(),
                native_session_id: NATIVE.into(),
                created_at: "2026-08-09T00:00:00Z".into(),
                checkpointed_at: "2026-08-09T00:01:00Z".into(),
                hel_version: "0.1.0".into(),
                relay_version: "0.1.0".into(),
                adapter_version: "test".into(),
            },
            target: TargetManifest {
                template_id: "local".into(),
                target_kind: "podman".into(),
                details: Default::default(),
            },
            bundle: BundleManifest {
                id: "bundle".into(),
                primary_repository: "app".into(),
            },
            relay_root: worker_root,
            harness_home,
            workspace_root: workspace,
            repositories: vec![CheckpointRepositorySpec {
                id: "app".into(),
                relative_destination: "app".into(),
                capture: CheckpointRepositoryCapture::DeltaFrom { base_commit: base },
                origin_override: None,
            }],
            canonical_session: CanonicalSessionSnapshot {
                uncertain_steering: None,
                pending_prompt_context: None,
                command_ledger: None,
                assessment_state: None,
                notification_stack: None,
                native_use_evidence: None,
                event_frontier: 1,
                event_frontier_digest: "a".repeat(64),
                session: CanonicalSessionState {
                    execution: CanonicalExecutionState::Idle,
                    last_activity_at_ms: Some(1),
                    session_title: Some("test".into()),
                    configuration: Default::default(),
                },
                transcript: vec![CanonicalTranscriptItem {
                    stable_id: "user-1".into(),
                    position: 1,
                    latest_content_event_ordinal: None,
                    created_at_ms: 1,
                    last_changed_at_ms: 1,
                    body: CanonicalTranscriptBody::User {
                        content: vec![json!({"type": "text", "text": "hello"})],
                    },
                }],
                queued_prompts: vec![CanonicalQueuedPrompt {
                    command_id: "queued-1".into(),
                    kind: CanonicalQueuedCommandKind::Prompt,
                    content: vec![json!({"type": "text", "text": "next"})],
                    queued_at_ms: 2,
                }],
                mailbox: None,
            },
            output_path: output.clone(),
        },
        output,
    )
}

struct CopyExecutor {
    source: PathBuf,
    calls: RefCell<usize>,
}
impl CommandExecutor for CopyExecutor {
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
        *self.calls.borrow_mut() += 1;
        fs::copy(
            &self.source,
            command.args.last().context("missing destination")?,
        )?;
        Ok(CommandOutput {
            status: 0,
            stdout: vec![],
            stderr: vec![],
        })
    }
}

struct SshDockerTransferExecutor {
    archive: Vec<u8>,
    commands: RefCell<Vec<CommandSpec>>,
    fail_download: bool,
    fail_staging_cleanup: bool,
}

impl SshDockerTransferExecutor {
    fn new(archive: Vec<u8>) -> Self {
        Self {
            archive,
            commands: RefCell::new(Vec::new()),
            fail_download: false,
            fail_staging_cleanup: false,
        }
    }
}

impl CommandExecutor for SshDockerTransferExecutor {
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
        let remote = command.args.last().map(String::as_str).unwrap_or_default();
        if command.program == "scp" {
            if self.fail_download {
                return Ok(CommandOutput {
                    status: 23,
                    stdout: Vec::new(),
                    stderr: b"scp unavailable".to_vec(),
                });
            }
            fs::write(
                command
                    .args
                    .last()
                    .context("missing local checkpoint path")?,
                &self.archive,
            )?;
        }
        if command.program == "ssh"
            && remote.contains("'rm' '-f' '--' '.local/share/hel/transfers/")
            && self.fail_staging_cleanup
        {
            return Ok(CommandOutput {
                status: 19,
                stdout: Vec::new(),
                stderr: b"staging cleanup unavailable".to_vec(),
            });
        }
        // The staging command reports the host's `$HOME` on stdout.
        let stdout = if command.purpose == "stage remote container checkpoint" {
            b"MJ_REMOTE_HOME=/home/dev\n".to_vec()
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

fn ssh_docker_locator() -> TargetLocator {
    TargetLocator::SshDocker {
        borrowed_from: None,
        ssh: ssh(),
        container_id: mj_core::targets::resource_name(SESSION).unwrap(),
    }
}

#[test]
fn export_and_transfer_only_gate_after_local_verification() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, source) = fixture(temp.path());
    let target = export_checkpoint(&spec).unwrap();
    assert_eq!(target.event_frontier, 1);
    assert_eq!(
        target.event_frontier_digest,
        spec.canonical_session.event_frontier_digest
    );
    let destination = temp.path().join("controller/session.hel.zip");
    let locator = &locators()[0];
    let gate = CheckpointTransfer {
        locator,
        session_id: SESSION,
        operation_id: "test-transfer",
        remote_archive: "/var/lib/hel/workers/source.hel.zip",
        destination: &destination,
        expected_sha256: &target.sha256,
        expected_event_frontier: 1,
        expected_event_frontier_digest: &spec.canonical_session.event_frontier_digest,
    }
    .execute(&CopyExecutor {
        source,
        calls: RefCell::new(0),
    })
    .unwrap();
    assert!(gate.teardown_allowed());
    assert_eq!(gate.event_frontier(), 1);
    assert_eq!(
        gate.event_frontier_digest(),
        spec.canonical_session.event_frontier_digest
    );
    assert_eq!(
        read_archive_verified(&destination).unwrap().archive_sha256,
        gate.sha256()
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn local_checkpoint_transfer_and_cleanup_accept_native_paths() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join(
        "Library/Application Support/mjolnir/instances/mac-checkpoint-1154/資料's $(literal)",
    );
    let (spec, source) = fixture(&root);
    let target = export_checkpoint(&spec).unwrap();
    let destination = root.join("controller/session.hel.zip");
    let locator = TargetLocator::LocalBare {
        worker_root: spec.relay_root.to_string_lossy().into_owned(),
    };
    let transfer = CheckpointTransfer {
        locator: &locator,
        session_id: SESSION,
        operation_id: "mac-checkpoint-1154",
        remote_archive: source.to_str().unwrap(),
        destination: &destination,
        expected_sha256: &target.sha256,
        expected_event_frontier: 1,
        expected_event_frontier_digest: &spec.canonical_session.event_frontier_digest,
    };
    let gate = transfer.execute(&crate::targets::ProcessExecutor).unwrap();
    assert_eq!(fs::read(&destination).unwrap(), fs::read(&source).unwrap());
    assert_eq!(
        read_archive_verified(&destination).unwrap().archive_sha256,
        target.sha256
    );
    transfer
        .cleanup_plan(&gate)
        .unwrap()
        .execute(&crate::targets::ProcessExecutor)
        .unwrap();
    assert!(!source.exists());
    assert!(destination.exists());

    let spec_path = root.join("checkpoint spec.json");
    let command = export_command(&locator, SESSION, spec_path.to_str().unwrap()).unwrap();
    assert_eq!(command.args.last().unwrap(), spec_path.to_str().unwrap());
    let invalid = format!("{}/../source.hel.zip", spec.relay_root.display());
    let error = transfer_plan(&locator, SESSION, &invalid, &destination, "staging")
        .unwrap_err()
        .to_string();
    assert!(error.contains(&invalid), "{error}");
}

// Host-bare checkpoints stage to an ASCII path so ordinary SCP never checks quoted basenames.
#[test]
fn host_bare_checkpoint_paths_preserve_spaces_and_unicode_over_ssh() {
    let locator = TargetLocator::SshHostBare {
        ssh: ssh(),
        data_root: "/source home/資料".into(),
    };
    let path = format!("/source home/資料/workers/{SESSION}/quote's.zip");
    let staging = format!(".local/share/hel/transfers/{SESSION}-operation.hel.zip");
    let temp = tempfile::tempdir().unwrap();
    let destination = temp.path().join("destination");
    let plan = transfer_plan(&locator, SESSION, &path, &destination, &staging).unwrap();
    assert_eq!(plan.commands.len(), 2);
    assert_eq!(plan.commands[0].program, "ssh");
    let stage = plan.commands[0].args.last().unwrap();
    assert!(stage.contains(&mj_core::targets::posix_quote(&path)));
    assert!(stage.contains("ln -f --") && stage.contains("cp -f --"));
    let scp = &plan.commands[1];
    assert_eq!(scp.program, "scp");
    assert!(!scp.args.iter().any(|arg| arg == "-O" || arg.contains('\'')));
    assert!(
        scp.args
            .iter()
            .any(|arg| arg.ends_with(&format!(":{staging}")))
    );
    let executor = SshDockerTransferExecutor::new(Vec::new());
    cleanup_host_staging(&locator, &staging, &executor).unwrap();
    assert!(
        executor.commands.borrow()[0]
            .args
            .last()
            .unwrap()
            .contains(&format!("'rm' '-f' '--' '{staging}'"))
    );
    let destination = temp.path().join("checkpoint.zip");
    let transfer = CheckpointTransfer {
        locator: &locator,
        session_id: SESSION,
        operation_id: "operation",
        remote_archive: &path,
        destination: &destination,
        expected_sha256: &"0".repeat(64),
        expected_event_frontier: 1,
        expected_event_frontier_digest: &"a".repeat(64),
    };
    assert_eq!(transfer.host_staging_path().unwrap().unwrap(), staging);
    let source = temp.path().join("source");
    fs::write(&source, b"archive bytes").unwrap();
    let sha256 = checkpoint_sha256(&source).unwrap();
    let successful = CheckpointTransfer {
        expected_sha256: &sha256,
        ..transfer
    };
    let executor = SshDockerTransferExecutor::new(b"archive bytes".to_vec());
    successful.execute(&executor).unwrap();
    assert!(
        executor
            .commands
            .borrow()
            .iter()
            .any(|command| command.purpose == "remove remote checkpoint staging")
    );
    for fail_download in [false, true] {
        let mut executor = SshDockerTransferExecutor::new(b"not the expected archive".to_vec());
        executor.fail_download = fail_download;
        assert!(successful.execute(&executor).is_err());
        assert!(
            executor
                .commands
                .borrow()
                .iter()
                .any(|command| command.purpose == "remove remote checkpoint staging")
        );
    }
    let mut executor = SshDockerTransferExecutor::new(Vec::new());
    executor.fail_download = true;
    assert!(
        successful
            .execute_retaining_host_staging(&executor)
            .is_err()
    );
    assert!(
        executor
            .commands
            .borrow()
            .iter()
            .any(|command| command.purpose == "remove remote checkpoint staging")
    );
    for invalid in ["/source/../bad", "/source/line\nbreak", "relative"] {
        assert!(
            transfer_plan(
                &locator,
                SESSION,
                invalid,
                Path::new("/tmp/destination"),
                "safe-stage"
            )
            .is_err()
        );
    }
}

#[test]
fn transfer_rejects_a_target_checksum_mismatch() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, source) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let destination = temp.path().join("controller/session.hel.zip");
    let unexpected_sha256 = "b".repeat(64);

    let error = CheckpointTransfer {
        locator: &locators()[0],
        session_id: SESSION,
        operation_id: "test-transfer",
        remote_archive: "/var/lib/hel/workers/source.hel.zip",
        destination: &destination,
        expected_sha256: &unexpected_sha256,
        expected_event_frontier: 1,
        expected_event_frontier_digest: &spec.canonical_session.event_frontier_digest,
    }
    .execute(&CopyExecutor {
        source,
        calls: RefCell::new(0),
    })
    .unwrap_err();

    assert!(format!("{error:#}").contains("checkpoint checksums differ"));
    assert!(!destination.exists());
}

#[test]
fn ssh_docker_failed_hash_cleans_host_staging_but_preserves_container_archive() {
    let temp = tempfile::tempdir().unwrap();
    let destination = temp.path().join("controller/session.hel.zip");
    let executor = SshDockerTransferExecutor::new(vec![b'x'; 128 * 1024]);
    let error = CheckpointTransfer {
        locator: &ssh_docker_locator(),
        session_id: SESSION,
        operation_id: "test-transfer",
        remote_archive: "/var/lib/hel/workers/source.hel.zip",
        destination: &destination,
        expected_sha256: &"0".repeat(64),
        expected_event_frontier: 1,
        expected_event_frontier_digest: &"a".repeat(64),
    }
    .execute(&executor)
    .unwrap_err();

    assert!(format!("{error:#}").contains("checkpoint checksums differ"));
    assert!(!destination.exists());
    let commands = executor.commands.borrow();
    assert!(commands.iter().any(|command| {
        command.program == "ssh"
            && command.args.last().is_some_and(|remote| {
                remote.contains("'rm' '-f' '--' '.local/share/hel/transfers/")
            })
    }));
    assert!(!commands.iter().any(|command| {
        command
            .args
            .last()
            .is_some_and(|remote| remote.contains("'docker' 'exec'"))
    }));
}

#[test]
fn ssh_docker_download_and_staging_cleanup_errors_keep_the_original_failure() {
    let temp = tempfile::tempdir().unwrap();
    let destination = temp.path().join("controller/session.hel.zip");
    let mut executor = SshDockerTransferExecutor::new(vec![b'x'; 128 * 1024]);
    executor.fail_download = true;
    executor.fail_staging_cleanup = true;
    let error = CheckpointTransfer {
        locator: &ssh_docker_locator(),
        session_id: SESSION,
        operation_id: "test-transfer",
        remote_archive: "/var/lib/hel/workers/source.hel.zip",
        destination: &destination,
        expected_sha256: &"0".repeat(64),
        expected_event_frontier: 1,
        expected_event_frontier_digest: &"a".repeat(64),
    }
    .execute(&executor)
    .unwrap_err();

    let text = format!("{error:#}");
    assert!(text.contains("download target checkpoint"), "{text}");
    assert!(text.contains("scp unavailable"), "{text}");
    assert!(
        text.contains("clean target checkpoint host staging also failed")
            && text.contains("staging cleanup unavailable"),
        "{text}"
    );
    let commands = executor.commands.borrow();
    assert!(commands.iter().any(|command| {
        command.program == "ssh"
            && command.args.last().is_some_and(|remote| {
                remote.contains("'rm' '-f' '--' '.local/share/hel/transfers/")
            })
    }));
    assert!(!commands.iter().any(|command| {
        command
            .args
            .last()
            .is_some_and(|remote| remote.contains("'docker' 'exec'"))
    }));
}

#[test]
fn overlapping_remote_transfers_keep_their_own_bytes_and_cleanup() {
    use std::collections::BTreeMap;
    use std::sync::{Condvar, Mutex};
    use std::time::Duration;

    #[derive(Default)]
    struct Staging {
        files: BTreeMap<String, Vec<u8>>,
        copies: usize,
        first_cleaned: bool,
    }
    struct InterleavedExecutor<'a> {
        staging: &'a (Mutex<Staging>, Condvar),
        archive: &'a [u8],
        first: bool,
    }
    impl CommandExecutor for InterleavedExecutor<'_> {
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
            let (mutex, changed) = self.staging;
            let remote = command.args.last().unwrap();
            // Fixture paths contain no quotes or spaces. Inspect the final
            // remote argument, so a shared staging path really collides.
            let remote_path = || {
                remote
                    .rsplit(' ')
                    .next()
                    .unwrap()
                    .trim_matches('\'')
                    .to_owned()
            };
            match command.purpose.as_str() {
                "stage remote container checkpoint" => {
                    let mut state = mutex.lock().unwrap();
                    state.files.insert(remote_path(), self.archive.to_vec());
                    state.copies += 1;
                    changed.notify_all();
                }
                "download remote container checkpoint over SSH" => {
                    let (state, timeout) = changed
                        .wait_timeout_while(
                            mutex.lock().unwrap(),
                            Duration::from_secs(5),
                            |state| state.copies < 2 || (!self.first && !state.first_cleaned),
                        )
                        .unwrap();
                    ensure!(!timeout.timed_out(), "interleaved transfer stalled");
                    let source = command.args[command.args.len() - 2]
                        .split_once(':')
                        .unwrap()
                        .1;
                    let bytes = state
                        .files
                        .get(source)
                        .context("other transfer removed staging")?;
                    fs::write(remote, bytes)?;
                }
                "remove remote checkpoint staging" => {
                    let mut state = mutex.lock().unwrap();
                    state.files.remove(&remote_path());
                    if self.first {
                        state.first_cleaned = true;
                        changed.notify_all();
                    }
                }
                purpose => bail!("unexpected transfer command: {purpose}"),
            }
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    for locator in [locators().pop().unwrap(), ssh_docker_locator()] {
        let directory = tempfile::tempdir().unwrap();
        let staging = (Mutex::new(Staging::default()), Condvar::new());
        let first = vec![b'a'; 192 * 1024];
        let second = vec![b'b'; 256 * 1024];
        std::thread::scope(|scope| {
            let run = |operation, bytes: &[u8], is_first| {
                let source = directory.path().join(format!("{operation}-source.zip"));
                fs::write(&source, bytes).unwrap();
                let destination = directory.path().join(format!("{operation}-verified.zip"));
                let digest = checkpoint_sha256(&source).unwrap();
                let gate = CheckpointTransfer {
                    locator: &locator,
                    session_id: SESSION,
                    operation_id: operation,
                    remote_archive: &format!("/workers/{operation}.zip"),
                    destination: &destination,
                    expected_sha256: &digest,
                    expected_event_frontier: 1,
                    expected_event_frontier_digest: &"a".repeat(64),
                }
                .execute(&InterleavedExecutor {
                    staging: &staging,
                    archive: bytes,
                    first: is_first,
                })
                .unwrap();
                assert_eq!(fs::read(gate.archive_path()).unwrap(), bytes);
                assert_eq!(gate.sha256(), digest);
            };
            let first_run = scope.spawn(move || run("first", &first, true));
            let second_run = scope.spawn(move || run("second", &second, false));
            first_run.join().unwrap();
            second_run.join().unwrap();
        });
        assert!(staging.0.lock().unwrap().files.is_empty());
    }
}

#[test]
fn corrupt_or_truncated_transfer_preserves_previous_checkpoint_and_reports_evidence() {
    let temp = tempfile::tempdir().unwrap();
    let source = temp.path().join("source.zip");
    let original = vec![b'a'; 192 * 1024];
    fs::write(&source, &original).unwrap();
    let expected_sha256 = checkpoint_sha256(&source).unwrap();
    let mut corrupt = original.clone();
    corrupt[80 * 1024] = b'b';
    for bytes in [corrupt, original[..1024].to_vec()] {
        let downloaded = temp.path().join("download.zip");
        fs::write(&downloaded, &bytes).unwrap();
        let actual_sha256 = checkpoint_sha256(&downloaded).unwrap();
        let destination = temp.path().join("previous.zip");
        fs::write(&destination, b"previous verified checkpoint").unwrap();
        let error = CheckpointTransfer {
            locator: &ssh_docker_locator(),
            session_id: SESSION,
            operation_id: "failed-export",
            remote_archive: "/workers/failed-export.zip",
            destination: &destination,
            expected_sha256: &expected_sha256,
            expected_event_frontier: 1,
            expected_event_frontier_digest: &"a".repeat(64),
        }
        .execute(&SshDockerTransferExecutor::new(bytes.clone()))
        .unwrap_err();
        let detail = format!("{error:#}");
        for expected in [
            "complete checkpoint archive",
            SESSION,
            "failed-export",
            &expected_sha256,
            &actual_sha256,
            &format!("downloaded_bytes={}", bytes.len()),
            "target archive retained at /workers/failed-export.zip",
            "retry a fresh export",
        ] {
            assert!(
                detail.contains(expected),
                "missing {expected:?} from {detail}"
            );
        }
        assert_eq!(
            fs::read(&destination).unwrap(),
            b"previous verified checkpoint"
        );
        assert_eq!(fs::read(&source).unwrap(), original);
    }
}

#[test]
fn retained_host_staging_is_one_staging_command_and_survives_only_until_failure() {
    let temp = tempfile::tempdir().unwrap();
    let archive = vec![b'z'; 160 * 1024];
    let source = temp.path().join("source.zip");
    fs::write(&source, &archive).unwrap();
    let digest = checkpoint_sha256(&source).unwrap();
    let locator = ssh_docker_locator();
    let frontier_digest = "a".repeat(64);
    fn transfer<'a>(
        locator: &'a TargetLocator,
        frontier_digest: &'a str,
        destination: &'a Path,
        expected: &'a str,
    ) -> CheckpointTransfer<'a> {
        CheckpointTransfer {
            locator,
            session_id: SESSION,
            operation_id: "retain-1",
            remote_archive: "/var/lib/hel/workers/source.hel.zip",
            destination,
            expected_sha256: expected,
            expected_event_frontier: 1,
            expected_event_frontier_digest: frontier_digest,
        }
    }
    let staging = format!(".local/share/hel/transfers/{SESSION}-retain-1.hel.zip");
    let is_removal = |command: &CommandSpec| {
        command.program == "ssh"
            && command
                .args
                .last()
                .is_some_and(|remote| remote.contains(&format!("'rm' '-f' '--' '{staging}'")))
    };

    // Success keeps the staging file, reports `$HOME`, and needs exactly one
    // SSH session plus the download before verification.
    let executor = SshDockerTransferExecutor::new(archive.clone());
    let destination = temp.path().join("controller/kept.hel.zip");
    let (verified, retained) = transfer(&locator, &frontier_digest, &destination, &digest)
        .execute_retaining_host_staging(&executor)
        .unwrap();
    assert_eq!(verified.sha256(), digest);
    assert_eq!(fs::read(&destination).unwrap(), archive);
    assert_eq!(
        retained,
        Some(RetainedHostStaging {
            staging_path: staging.clone(),
            remote_home: Some("/home/dev".to_owned()),
        })
    );
    assert_eq!(
        transfer(&locator, &frontier_digest, &destination, &digest)
            .host_staging_path()
            .unwrap()
            .unwrap(),
        staging
    );
    let commands = executor.commands.borrow();
    assert_eq!(
        commands
            .iter()
            .map(|command| command.purpose.as_str())
            .collect::<Vec<_>>(),
        [
            "stage remote container checkpoint",
            "download remote container checkpoint over SSH"
        ]
    );
    let stage = commands[0].args.last().unwrap();
    assert!(
        stage.contains("MJ_REMOTE_HOME=") && stage.contains("mkdir -p"),
        "{stage}"
    );
    drop(commands);

    // A checksum mismatch removes the retained file and leaves nothing behind.
    let executor = SshDockerTransferExecutor::new(archive.clone());
    let rejected = temp.path().join("controller/rejected.hel.zip");
    let error = transfer(&locator, &frontier_digest, &rejected, &"0".repeat(64))
        .execute_retaining_host_staging(&executor)
        .unwrap_err();
    assert!(format!("{error:#}").contains("checkpoint checksums differ"));
    assert!(!host_staging_may_remain(&error));
    assert!(!rejected.exists());
    assert_eq!(
        executor
            .commands
            .borrow()
            .iter()
            .filter(|c| is_removal(c))
            .count(),
        1
    );

    // When that removal fails too, the caller is told the file may remain.
    let mut executor = SshDockerTransferExecutor::new(archive.clone());
    executor.fail_staging_cleanup = true;
    let error = transfer(&locator, &frontier_digest, &rejected, &"0".repeat(64))
        .execute_retaining_host_staging(&executor)
        .unwrap_err();
    assert!(host_staging_may_remain(&error), "{error:#}");
    assert!(format!("{error:#}").contains("checkpoint checksums differ"));

    // The ordinary entry point still removes staging before it returns.
    let executor = SshDockerTransferExecutor::new(archive);
    let plain = temp.path().join("controller/plain.hel.zip");
    transfer(&locator, &frontier_digest, &plain, &digest)
        .execute(&executor)
        .unwrap();
    assert_eq!(
        executor
            .commands
            .borrow()
            .iter()
            .filter(|c| is_removal(c))
            .count(),
        1
    );
}

#[cfg(unix)]
#[test]
fn staging_command_runs_in_a_real_shell_and_reports_the_remote_home() {
    use std::os::unix::fs::PermissionsExt;

    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("home");
    let shims = temp.path().join("shims");
    fs::create_dir_all(&home).unwrap();
    fs::create_dir_all(&shims).unwrap();
    // A container engine whose `cp container:path destination` writes 128 KiB.
    let engine = shims.join("docker");
    fs::write(
        &engine,
        "#!/bin/sh\n[ \"$1\" = cp ] || exit 2\nhead -c 131072 /dev/zero > \"$3\"\n",
    )
    .unwrap();
    fs::set_permissions(&engine, fs::Permissions::from_mode(0o700)).unwrap();
    let staging = remote_staging_path(SESSION, "real-shell").unwrap();
    let plan = transfer_plan(
        &ssh_docker_locator(),
        SESSION,
        "/var/lib/hel/workers/source.hel.zip",
        &temp.path().join("local.zip"),
        &staging,
    )
    .unwrap();
    assert_eq!(plan.commands.len(), 2);
    let remote = plan.commands[0].args.last().unwrap();
    let output = std::process::Command::new("sh")
        .args(["-c", &format!("cd \"$HOME\" && {remote}")])
        .env("HOME", &home)
        .env("PATH", format!("{}:/usr/bin:/bin", shims.display()))
        .output()
        .unwrap();
    assert!(output.status.success(), "{output:?}");
    assert_eq!(
        String::from_utf8_lossy(&output.stdout),
        format!("MJ_REMOTE_HOME={}\n", home.display())
    );
    assert_eq!(fs::metadata(home.join(&staging)).unwrap().len(), 131072);
}

/// The export, pack, and restore specs carry paths and the whole conversation;
/// they cross SSH gzipped, and the path form of export, which sends no stdin,
/// does not.
#[test]
fn export_and_restore_stream_their_spec_gzipped_over_ssh() {
    for locator in locators() {
        for command in [
            export_stdin_command(&locator, SESSION).unwrap(),
            restore_stdin_command(&locator, SESSION).unwrap(),
        ] {
            assert!(command.ssh_gzip_stdin, "{locator:?}: {:?}", command.args);
            assert!(!command.ssh_gzip_stdout);
            assert!(
                command.args.iter().any(|arg| arg.contains("--spec")),
                "{:?}",
                command.args
            );
        }
        let pack = pack_stdin_command(&locator, SESSION).unwrap();
        assert!(pack.ssh_gzip_stdin, "{locator:?}: {:?}", pack.args);
        assert!(!pack.ssh_gzip_stdout);
        assert!(
            !export_command(&locator, SESSION, "/spec.json")
                .unwrap()
                .ssh_gzip_stdin
        );
    }
}
