use super::*;
use mj_core::path_completion::{CompletionKind, ssh_completions};
use mj_core::targets::SshTrafficClass;
use std::cell::RefCell;
#[cfg(unix)]
use std::os::unix::fs::PermissionsExt;
use std::sync::{Barrier, Mutex};
use std::{
    collections::BTreeSet,
    path::Path,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

const SESSION: &str = "018f9dd2-a3b4-7c8d-9000-123456789abc";

/// A child that reads its stdin to end of file, as the checkpoint export
/// worker does, only exits once the write end of the pipe is closed. Every
/// executor that streams stdin has to close it after the last chunk.
fn assert_streams_to_eof(executor: &dyn CommandExecutor) {
    let payload = vec![b'x'; 256 * 1024];
    let mut input = std::io::Cursor::new(payload.clone());
    let started = std::time::Instant::now();

    let output = executor
        .execute_with_stdin(
            &CommandSpec::new("sh", ["-c", "cat"]).purpose("echo a stream read to eof"),
            &mut input,
        )
        .unwrap();

    assert_eq!(output.status, 0);
    assert_eq!(output.stdout, payload);
    assert!(output.stderr.is_empty());
    assert!(started.elapsed() < Duration::from_secs(2));
}

#[test]
#[cfg_attr(windows, ignore = "#1297: runs sh, du or touch on the controller")]
fn process_executor_completes_a_stream_against_a_child_that_reads_to_eof() {
    assert_streams_to_eof(&ProcessExecutor);
}

#[test]
#[cfg_attr(windows, ignore = "#1297: runs sh, du or touch on the controller")]
fn cancellable_executor_completes_a_stream_against_a_child_that_reads_to_eof() {
    assert_streams_to_eof(&CancellableProcessExecutor::new(Arc::new(AtomicBool::new(
        false,
    ))));
}

#[cfg(unix)]
#[test]
fn cancellable_executor_drains_large_stdout_and_stderr_concurrently() {
    let output = CancellableProcessExecutor::with_timeout(Duration::from_secs(5))
            .execute(
                &CommandSpec::new(
                    "sh",
                    [
                        "-c",
                        "head -c 131072 /dev/zero | tr '\\000' x; head -c 131072 /dev/zero | tr '\\000' y >&2",
                    ],
                )
                .purpose("emit large command output"),
            )
            .unwrap();

    assert_eq!(output.status, 0);
    assert_eq!(output.stdout, vec![b'x'; 128 * 1024]);
    assert_eq!(output.stderr, vec![b'y'; 128 * 1024]);
}

fn bundle() -> ProjectBundleSpec {
    ProjectBundleSpec {
        primary: "app".to_owned(),
        repositories: vec![
            RepositorySpec {
                url: Some("git@github.com:example/app.git".to_owned()),
                push_urls: Vec::new(),
                destination: "app".to_owned(),
                git_ref: None,
                reference: None,
                history_cutoff: None,
            },
            RepositorySpec {
                url: Some("https://github.com/example/lib.git".to_owned()),
                push_urls: Vec::new(),
                destination: "libs/lib".to_owned(),
                git_ref: None,
                reference: None,
                history_cutoff: None,
            },
        ],
    }
}

fn ssh() -> SshTarget {
    SshTarget {
        destination: "dev@example.test".to_owned(),
        ssh_args: vec!["-o".to_owned(), "BatchMode=yes".to_owned()],
        os: Default::default(),
    }
}

pub(super) struct PodmanPreflightExecutor {
    pub(super) seen: RefCell<Vec<CommandSpec>>,
    outputs: RefCell<Vec<CommandOutput>>,
}

impl PodmanPreflightExecutor {
    pub(super) fn with_outputs(outputs: impl IntoIterator<Item = CommandOutput>) -> Self {
        Self {
            seen: RefCell::new(vec![]),
            outputs: RefCell::new(outputs.into_iter().collect()),
        }
    }
}

impl CommandExecutor for PodmanPreflightExecutor {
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
        self.seen.borrow_mut().push(command.clone());
        Ok(self.outputs.borrow_mut().remove(0))
    }
}

pub(super) fn podman_output(stdout: impl AsRef<[u8]>) -> CommandOutput {
    CommandOutput {
        status: 0,
        stdout: stdout.as_ref().to_vec(),
        stderr: vec![],
    }
}

#[test]
fn apple_container_status_and_start_follow_the_cli_exit_and_json_contract() {
    const RUNNING: &[u8] = br#"{"client":{"appName":"container","build":"release","commit":"unspecified","version":"1.7.0"},"host":{"architecture":"arm64","cpus":8,"operatingSystem":"Version 27.0.1 (Build 26A434)"},"paths":{"appRoot":"/Users/jonathan/Library/Application Support/com.apple.container/","installRoot":"/opt/homebrew/Cellar/container/1.7.0/"},"resources":{"containersRunning":0,"containersTotal":0,"images":2},"server":{"appName":"container-apiserver","build":"release","commit":"unspecified","version":"1.7.0"},"status":"running"}"#;
    let stopped = CommandOutput {
        status: 1,
        stdout: br#"{"status":"unregistered"}"#.to_vec(),
        stderr: vec![],
    };
    let broken = CommandOutput {
        status: 64,
        stdout: vec![],
        stderr: b"Error: Unknown option --format".to_vec(),
    };
    let remote = ssh();
    for host in [None, Some(&remote)] {
        let commands = |executor: &PodmanPreflightExecutor| {
            executor
                .seen
                .borrow()
                .iter()
                .map(|command| {
                    if let Some(ssh) = host {
                        assert_eq!(command.program, "ssh");
                        assert_eq!(command.args[command.args.len() - 2], ssh.destination);
                        unwrapped_remote_line(command.args.last().unwrap()).replace('\'', "")
                    } else {
                        format!("{} {}", command.program, command.args.join(" "))
                    }
                })
                .collect::<Vec<_>>()
        };
        let observe = PodmanPreflightExecutor::with_outputs([stopped.clone(), broken.clone()]);
        assert!(matches!(
            apple_container_runtime_status(host, &observe).unwrap(),
            AppleContainerStatus::Stopped { .. }
        ));
        assert_eq!(
            apple_container_runtime_status(host, &observe).unwrap(),
            AppleContainerStatus::Broken {
                status: 64,
                detail: "Error: Unknown option --format".into(),
            }
        );
        let broken_install = PodmanPreflightExecutor::with_outputs([broken.clone()]);
        let error = ensure_apple_container_runtime(host, &broken_install).unwrap_err();
        assert!(error.to_string().contains("status 64"));
        assert_eq!(
            commands(&broken_install),
            ["container system status --format json"]
        );

        let start = PodmanPreflightExecutor::with_outputs([
            stopped.clone(),
            podman_output(b""),
            podman_output(RUNNING),
        ]);
        assert_eq!(
            ensure_apple_container_runtime(host, &start).unwrap(),
            AppleContainerRuntime::Started
        );
        assert_eq!(
            commands(&start),
            [
                "container system status --format json",
                "container system start --enable-kernel-install",
                "container system status --format json",
            ]
        );
    }
    let unreachable = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 255,
        stdout: vec![],
        stderr: b"ssh: Connection closed".to_vec(),
    }]);
    assert!(apple_container_runtime_status(Some(&remote), &unreachable).is_err());
}

#[test]
fn a_waiter_for_the_apple_container_gate_stops_when_cancelled() {
    use std::sync::mpsc;

    struct WaitingExecutor {
        cancelled: Arc<AtomicBool>,
        first_check: Mutex<Option<mpsc::Sender<()>>>,
    }
    impl CommandExecutor for WaitingExecutor {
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
            panic!("a cancelled waiter must not run the Apple container CLI")
        }

        fn cancellation_requested(&self) -> bool {
            if let Some(first_check) = self
                .first_check
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .take()
            {
                first_check.send(()).unwrap();
            }
            self.cancelled.load(Ordering::Acquire)
        }
    }

    let gate_guard = super::preflight::apple_container_runtime_gate()
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    let cancelled = Arc::new(AtomicBool::new(false));
    let (checked_tx, checked_rx) = mpsc::channel();
    let executor = WaitingExecutor {
        cancelled: cancelled.clone(),
        first_check: Mutex::new(Some(checked_tx)),
    };
    let (result_tx, result_rx) = mpsc::channel();
    let waiter = std::thread::spawn(move || {
        let result = ensure_apple_container_runtime(None, &executor);
        result_tx.send(result).unwrap();
    });

    checked_rx
        .recv_timeout(Duration::from_secs(1))
        .expect("the waiter did not begin checking cancellation");
    std::thread::sleep(Duration::from_millis(25));
    cancelled.store(true, Ordering::Release);
    let result = result_rx
        .recv_timeout(Duration::from_millis(500))
        .expect("cancellation did not release the gate waiter");
    drop(gate_guard);
    waiter.join().unwrap();

    assert!(
        result
            .unwrap_err()
            .to_string()
            .contains("cancelled while waiting")
    );
}

/// A `podman info --format json` result with the fields the preflight reads.
fn podman_info_json(
    rootless: bool,
    service_is_remote: bool,
    uid_map: &[(u64, u64, u64)],
) -> String {
    let map = |map: &[(u64, u64, u64)]| {
        map.iter()
            .map(|(container_id, host_id, size)| {
                serde_json::json!({
                    "container_id": container_id,
                    "host_id": host_id,
                    "size": size,
                })
            })
            .collect::<Vec<_>>()
    };
    serde_json::json!({
        "host": {
            "security": { "rootless": rootless },
            "serviceIsRemote": service_is_remote,
            "idMappings": {
                "uidmap": map(uid_map),
                "gidmap": map(uid_map),
            },
        }
    })
    .to_string()
}

fn rootless_podman_info() -> String {
    podman_info_json(true, false, &[(0, 1000, 1), (1, 100000, 65536)])
}

fn rootless_machine_info() -> String {
    podman_info_json(true, true, &[(0, 1000, 1), (1, 100000, 65536)])
}

fn rootful_podman_info() -> String {
    podman_info_json(false, false, &[(0, 0, 1), (1, 100000, 65536)])
}

fn podman_inspection(status: &str, session_id: &str, managed: &str) -> CommandOutput {
    podman_output(
        serde_json::to_vec(&serde_json::json!([{
            "Id": "0123456789abcdef",
            "Config": {
                "Labels": {
                    (MANAGED_LABEL): managed,
                    (SESSION_LABEL): session_id,
                }
            },
            "State": { "Status": status },
        }]))
        .unwrap(),
    )
}

/// Launch finding R3-11: with no `podman` on PATH, Setup said "Postcondition
/// `podman --version` succeeds with Podman 4.0.0 or newer could not be
/// checked: run podman for check Podman version". It now says, in plain
/// words, which command could not run, what it would have checked, and why.
// Hard-won: eea74e3f: Setup and doctor hid why a missing Podman check could not run.
#[test]
fn a_missing_podman_is_reported_as_a_command_that_could_not_run() {
    struct NoPodman;
    impl CommandExecutor for NoPodman {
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
            Err(anyhow::Error::new(std::io::Error::from(
                std::io::ErrorKind::NotFound,
            )))
            .with_context(|| format!("run {} for {}", command.program, command.purpose))
        }
    }
    let error = verify_podman(PodmanHost::Local, &NoPodman).unwrap_err();
    assert_eq!(
        failed_podman_postcondition(&error),
        Some(PodmanPostcondition::Version)
    );
    let error = error.to_string();
    assert!(!error.contains("Postcondition"), "{error}");
    assert!(!error.contains("run podman for"), "{error}");
    assert!(
        error.contains(
            "could not run `podman --version` to check that Podman 4.0.0 or newer is installed"
        ),
        "{error}"
    );
    assert!(
        error.contains("`podman` is not installed or not on PATH"),
        "{error}"
    );
}

#[cfg(target_os = "macos")]
#[test]
fn local_podman_preflight_refuses_macos_without_running_podman() {
    let executor = PodmanPreflightExecutor::with_outputs([]);
    let error = verify_local_podman(&executor).unwrap_err();
    assert!(error.is::<PodmanUnsupportedOnMacos>());
    assert!(executor.seen.borrow().is_empty());
}

#[test]
fn podman_preflight_reports_a_rootful_podman_as_not_rootless() {
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(b"podman version 5.4.2\n"),
        podman_output(rootful_podman_info()),
    ]);

    let error = verify_podman(PodmanHost::Local, &executor).unwrap_err();

    assert_eq!(
        failed_podman_postcondition(&error),
        Some(PodmanPostcondition::Rootless)
    );
    let error = error.to_string();
    assert!(
        error.contains("Postcondition Podman is rootless"),
        "{error}"
    );
    assert!(error.contains("reports rootful mode"), "{error}");
    assert!(
        error.contains("Run Mjolnir as the ordinary user"),
        "{error}"
    );
    assert!(
        !error.contains("Podman on macOS always uses a Linux VM"),
        "{error}"
    );
}

#[test]
fn podman_preflight_reports_an_incomplete_uid_map() {
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(b"podman version 5.4.2\n"),
        podman_output(podman_info_json(true, false, &[(0, 1000, 1)])),
    ]);

    let error = verify_podman(PodmanHost::Local, &executor).unwrap_err();

    assert_eq!(
        failed_podman_postcondition(&error),
        Some(PodmanPostcondition::UidMap)
    );
    let error = error.to_string();
    assert!(error.contains("maps container UIDs 0 and 1"), "{error}");
    assert!(error.contains("UID map 0:1000:1"), "{error}");
}

#[cfg(not(target_os = "macos"))]
#[test]
fn podman_preflight_rejects_a_remote_client_on_a_linux_host() {
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(b"podman version 5.4.2\n"),
        podman_output(rootless_machine_info()),
    ]);

    let error = verify_podman(PodmanHost::Local, &executor).unwrap_err();

    assert_eq!(
        failed_podman_postcondition(&error),
        Some(PodmanPostcondition::Remote)
    );
    assert!(error.to_string().contains("uses a local engine"), "{error}");
}

#[test]
fn podman_preflight_reports_unparsable_info() {
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(b"podman version 5.4.2\n"),
        podman_output(b"not json\n"),
    ]);

    let error = verify_podman(PodmanHost::Local, &executor).unwrap_err();

    assert_eq!(
        failed_podman_postcondition(&error),
        Some(PodmanPostcondition::Info)
    );
    assert!(error.to_string().contains("unparsable output"), "{error}");
}

/// Launch finding R5-3: on a host without Docker, doctor and Setup said
/// "Docker preflight failed: run `docker info` as the user running Mjolnir:
/// run docker for check Docker daemon: No such file or directory (os error
/// 2)". Each case now has one plain sentence: not installed (in the words
/// the launch options use), not running, or not answering.
// Hard-won: 028b8327: Setup, doctor, and the wizard gave conflicting local Docker errors.
#[test]
fn docker_preflight_says_in_one_sentence_why_docker_cannot_run_sessions() {
    struct NoDocker;
    impl CommandExecutor for NoDocker {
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
            Err(anyhow::Error::new(std::io::Error::from(
                std::io::ErrorKind::NotFound,
            )))
            .with_context(|| format!("run {} for {}", command.program, command.purpose))
        }
    }
    let error = verify_local_docker(&NoDocker).unwrap_err();
    assert_eq!(error.to_string(), "Docker is not installed on this host.");
    assert_eq!(
        error.downcast_ref::<DockerUnavailable>(),
        Some(&DockerUnavailable::NotInstalled)
    );

    let stopped = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: br#"{"ServerVersion":"","OSType":"","MemoryLimit":false}"#.to_vec(),
        stderr: b"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n".to_vec(),
    }]);
    let error = verify_local_docker(&stopped).unwrap_err();
    assert!(matches!(
        error.downcast_ref::<DockerUnavailable>(),
        Some(DockerUnavailable::NotRunning { .. })
    ));
    let error = error.to_string();
    assert!(
        error.starts_with("Docker is installed, but its daemon is not running."),
        "{error}"
    );
    assert!(error.contains("unix:///var/run/docker.sock"), "{error}");

    let refused = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: br#"{"ServerVersion":"","OSType":"","MemoryLimit":false}"#.to_vec(),
        stderr: b"permission denied while trying to connect to the Docker daemon socket\n".to_vec(),
    }]);
    let error = verify_local_docker(&refused).unwrap_err();
    assert!(matches!(
        error.downcast_ref::<DockerUnavailable>(),
        Some(DockerUnavailable::NotAnswering { status: 1, .. })
    ));
    let error = error.to_string();
    assert!(
        error.starts_with(
            "Docker did not answer its check on this host: `docker info` exited with status 1: permission denied"
        ),
        "{error}"
    );
}

#[test]
fn docker_preflight_distinguishes_unenforceable_limits_from_unknown_capabilities() {
    use CgroupLimit::{Cpu, Memory};
    for (driver, version, rootless, capabilities, expected) in [
        (
            "systemd",
            "2",
            true,
            r#"{"CpuCfsQuota":false,"CpuCfsPeriod":true,"MemoryLimit":true}"#,
            &[Cpu][..],
        ),
        (
            "systemd",
            "2",
            true,
            r#"{"CpuCfsQuota":true,"CpuCfsPeriod":true,"MemoryLimit":false}"#,
            &[Memory],
        ),
        (
            "systemd",
            "2",
            true,
            r#"{"CpuCfsPeriod":false,"MemoryLimit":false}"#,
            &[Cpu, Memory],
        ),
        (
            "none",
            "2",
            false,
            r#"{"CpuCfsQuota":false,"CpuCfsPeriod":false,"MemoryLimit":false}"#,
            &[Cpu, Memory],
        ),
        (
            "none",
            "1",
            false,
            r#"{"CpuCfsQuota":false,"CpuCfsPeriod":false,"MemoryLimit":false}"#,
            &[Cpu, Memory],
        ),
        ("none", "2", false, "{}", &[]),
        (
            "systemd",
            "2",
            true,
            r#"{"CpuCfsQuota":"false","MemoryLimit":null}"#,
            &[],
        ),
        (
            "systemd",
            "2",
            false,
            r#"{"CpuCfsQuota":false,"MemoryLimit":false}"#,
            &[],
        ),
        (
            "cgroupfs",
            "1",
            true,
            r#"{"CpuCfsQuota":false,"MemoryLimit":false}"#,
            &[],
        ),
    ] {
        let mut info: serde_json::Value = serde_json::from_str(capabilities).unwrap();
        info["ServerVersion"] = "27.5.1".into();
        info["OSType"] = "linux".into();
        info["CgroupDriver"] = driver.into();
        info["CgroupVersion"] = version.into();
        if rootless {
            info["SecurityOptions"] =
                serde_json::json!(["name=seccomp,profile=builtin", "name=rootless"]);
        }
        let executor = PodmanPreflightExecutor::with_outputs([podman_output(info.to_string())]);
        let preflight = verify_local_docker(&executor).unwrap();
        assert_eq!(preflight.cgroups.unenforceable_limits, expected, "{info}");
        assert_eq!(preflight.warnings.is_empty(), expected.is_empty(), "{info}");
        for warning in preflight.warnings {
            assert!(warning.detail.starts_with("Rootless Docker"));
            assert_eq!(
                warning.remediation.contains("Enable cgroup v2"),
                version == "1"
            );
            assert!(warning.remediation.contains("Delegate=pids memory cpu"));
        }
    }
}

#[test]
fn podman_preflight_rejects_unsupported_version_with_upgrade_remediation() {
    let executor =
        PodmanPreflightExecutor::with_outputs([podman_output(b"podman version 3.4.7\n")]);

    let error = verify_podman(PodmanHost::Local, &executor)
        .unwrap_err()
        .to_string();
    assert!(error.contains("Podman 4.0.0 or newer"));
    assert!(error.contains("apt install -y podman uidmap"));
    assert!(error.contains(PODMAN_DOCUMENTATION_URL));
}

/// The uid mapping used by session containers is Podman's rootless default,
/// so every supported 4.x release passes the version preflight.
#[test]
fn podman_preflight_accepts_supported_four_series_releases() {
    for version in ["4.0.0", "4.0.3", "4.2.0", "4.3.0"] {
        let executor = PodmanPreflightExecutor::with_outputs([
            podman_output(format!("podman version {version}\n").as_bytes()),
            podman_output(rootless_podman_info()),
        ]);
        assert_eq!(
            verify_podman(PodmanHost::Local, &executor).unwrap().version,
            version,
            "Podman {version}"
        );
    }
}

/// Stand in for the remote host: one batched command, framed exactly as the
/// remote script prints it.
fn batched_ssh_probes(probes: &[(&str, i32, &str, &str)]) -> CommandOutput {
    CommandOutput {
        status: 0,
        stdout: ssh_podman_probe_fixture(probes),
        stderr: vec![],
    }
}

fn passing_ssh_probes(linger: (i32, &'static str, &'static str)) -> CommandOutput {
    let info = rootless_podman_info();
    batched_ssh_probes(&[
        ("version", 0, "podman version 5.4.2\n", ""),
        ("info", 0, &info, ""),
        ("linger", linger.0, linger.1, linger.2),
    ])
}

// Hard-won: 024dc021: four SSH round trips added 2.27 seconds to each remote session.
#[test]
fn ssh_podman_preflight_runs_every_probe_in_one_noninteractive_ssh_command() {
    let executor = PodmanPreflightExecutor::with_outputs([passing_ssh_probes((0, "yes\n", ""))]);

    let preflight = verify_ssh_podman(&ssh(), &executor).unwrap();

    assert_eq!(preflight.version, "5.4.2");
    let seen = executor.seen.borrow();
    assert_eq!(seen.len(), 1);
    let command = &seen[0];
    assert_eq!(command.program, "ssh");
    assert!(command.args.contains(&"BatchMode=yes".to_owned()));
    assert!(command.args.contains(&"ConnectTimeout=3".to_owned()));
    assert!(command.args.contains(&"dev@example.test".to_owned()));
    let remote = command.args.last().unwrap();
    assert!(remote.contains("'sh' '-c'"));
    assert!(!remote.contains("'-lc'"));
    assert!(remote.contains("podman --version"));
    assert!(remote.contains("podman info --format json"));
    assert!(remote.contains("loginctl show-user"));
    assert!(preflight.warnings.is_empty());
}

#[test]
fn ssh_podman_preflight_warns_when_remote_user_lingering_is_disabled() {
    let executor = PodmanPreflightExecutor::with_outputs([passing_ssh_probes((0, "no\n", ""))]);

    let preflight = verify_ssh_podman(&ssh(), &executor).unwrap();

    assert_eq!(preflight.warnings.len(), 1);
    let warning = &preflight.warnings[0];
    assert!(
        warning
            .detail
            .contains("lingering is disabled on dev@example.test")
    );
    assert!(warning.detail.contains("last SSH connection closes"));
    assert!(warning.remediation.contains("sudo loginctl enable-linger"));
}

#[test]
fn ssh_podman_preflight_warns_when_linger_check_is_unavailable() {
    let executor = PodmanPreflightExecutor::with_outputs([passing_ssh_probes((
        127,
        "",
        "sh: loginctl: not found\n",
    ))]);

    let preflight = verify_ssh_podman(&ssh(), &executor).unwrap();

    assert_eq!(preflight.warnings.len(), 1);
    let warning = &preflight.warnings[0];
    assert!(warning.detail.contains("durability check is unavailable"));
    assert!(warning.detail.contains("`loginctl` was not found"));
    assert!(warning.detail.contains("may not use systemd"));
    assert!(warning.detail.contains("Mjolnir cannot verify"));
    assert!(!warning.detail.contains("Hel"));
    assert!(warning.remediation.contains("service manager"));
}

#[test]
fn ssh_podman_preflight_refuses_darwin_and_remote_linux_engines() {
    let mac = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[(
        "platform", 0, "Darwin\n", "",
    )])]);
    assert!(
        verify_ssh_podman(&ssh(), &mac)
            .unwrap_err()
            .is::<PodmanUnsupportedOnMacos>()
    );

    let linux = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[
        ("platform", 0, "Linux\n", ""),
        ("version", 0, "podman version 6.1.4\n", ""),
        ("info", 0, &rootless_machine_info(), ""),
    ])]);
    let error = verify_ssh_podman(&ssh(), &linux).unwrap_err();
    assert_eq!(
        failed_podman_postcondition(&error),
        Some(PodmanPostcondition::Remote)
    );
}

#[test]
fn ssh_podman_preflight_reports_an_unreachable_host_separately_from_podman() {
    let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 255,
        stdout: vec![],
        stderr: b"ssh: connect to host example.test port 22: Connection timed out".to_vec(),
    }]);

    let error = verify_ssh_podman(&ssh(), &executor)
        .unwrap_err()
        .to_string();

    assert!(error.contains("SSH could not run the probes on dev@example.test"));
    assert!(error.contains("Connection timed out"));
    assert!(!error.contains("Podman 4.0.0"));
}

#[test]
fn ssh_podman_preflight_rejects_an_unusable_destination_without_running_ssh() {
    let executor = PodmanPreflightExecutor::with_outputs([]);
    let target = SshTarget {
        destination: "--oProxyCommand=touch /tmp/pwn".to_owned(),
        ssh_args: vec![],
        os: Default::default(),
    };

    let error = verify_ssh_podman(&target, &executor)
        .unwrap_err()
        .to_string();

    assert!(error.contains("SSH destination is unusable"));
    assert!(executor.seen.borrow().is_empty());
}

#[test]
fn ssh_podman_preflight_reports_each_failing_batched_probe() {
    let missing_podman = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[(
        "version",
        127,
        "",
        "sh: podman: not found",
    )])]);
    let error = verify_ssh_podman(&ssh(), &missing_podman)
        .unwrap_err()
        .to_string();
    assert!(error.contains("Remote Podman preflight failed on dev@example.test"));
    assert!(error.contains("Podman 4.0.0 or newer"));
    assert!(
        error.contains("Podman reported: sh: podman: not found"),
        "{error}"
    );

    let rootful = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[
        ("version", 0, "podman version 5.4.2\n", ""),
        ("info", 0, &rootful_podman_info(), ""),
    ])]);
    let error = verify_ssh_podman(&ssh(), &rootful).unwrap_err().to_string();
    assert!(
        error.contains("Postcondition Podman is rootless was not met"),
        "{error}"
    );
    assert!(error.contains("On dev@example.test: Run Mjolnir as the ordinary user"));

    let uid_map = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[
        ("version", 0, "podman version 5.4.2\n", ""),
        (
            "info",
            0,
            &podman_info_json(true, false, &[(0, 1000, 1)]),
            "",
        ),
    ])]);
    let error = verify_ssh_podman(&ssh(), &uid_map).unwrap_err().to_string();
    assert!(
        error.contains("maps container UIDs 0 and 1 was not met"),
        "{error}"
    );
    assert!(error.contains("On dev@example.test: Install UID-map helpers"));

    let info_failed = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[
        ("version", 0, "podman version 5.4.2\n", ""),
        ("info", 1, "", "cannot find newuidmap executable"),
    ])]);
    let error = verify_ssh_podman(&ssh(), &info_failed)
        .unwrap_err()
        .to_string();
    assert!(
        error.contains("Podman reported: cannot find newuidmap executable"),
        "{error}"
    );
    assert!(error.contains("apt install -y uidmap"));
}

#[test]
fn ssh_podman_preflight_reports_unparsable_batched_output_as_a_transport_failure() {
    for stdout in [
        b"".to_vec(),
        b"nothing framed here\n".to_vec(),
        // Truncated mid-probe: the version block never closes.
        {
            let mut truncated =
                ssh_podman_probe_fixture(&[("version", 0, "podman version 5.4.2\n", "")]);
            truncated.truncate(40);
            truncated
        },
    ] {
        let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
            status: 0,
            stdout,
            stderr: b"broken pipe".to_vec(),
        }]);

        let error = verify_ssh_podman(&ssh(), &executor)
            .unwrap_err()
            .to_string();

        assert!(
            error.contains("SSH could not run the probes on dev@example.test"),
            "{error}"
        );
        assert!(error.contains("unparsable output"), "{error}");
    }
}

#[test]
fn ssh_podman_preflight_warns_when_the_linger_value_is_unrecognized() {
    let unrecognized =
        PodmanPreflightExecutor::with_outputs([passing_ssh_probes((0, "maybe\n", ""))]);
    let warnings = verify_ssh_podman(&ssh(), &unrecognized).unwrap().warnings;
    assert_eq!(warnings.len(), 1);
    assert!(
        warnings[0]
            .detail
            .contains("unrecognized Linger value \"maybe\""),
        "{}",
        warnings[0].detail
    );

    let failed = PodmanPreflightExecutor::with_outputs([passing_ssh_probes((
        1,
        "",
        "Failed to connect to bus\n",
    ))]);
    let warnings = verify_ssh_podman(&ssh(), &failed).unwrap().warnings;
    assert_eq!(warnings.len(), 1);
    assert!(
        warnings[0]
            .detail
            .contains("`loginctl` exited with status 1: Failed to connect to bus"),
        "{}",
        warnings[0].detail
    );

    // Output that ends after the Podman probes still yields a usable target.
    let missing = PodmanPreflightExecutor::with_outputs([batched_ssh_probes(&[
        ("version", 0, "podman version 5.4.2\n", ""),
        ("info", 0, &rootless_podman_info(), ""),
    ])]);
    let warnings = verify_ssh_podman(&ssh(), &missing).unwrap().warnings;
    assert_eq!(warnings.len(), 1);
    assert!(
        warnings[0]
            .detail
            .contains("durability check is unavailable")
    );
}

#[test]
fn batched_preflight_parser_keeps_multiline_and_noisy_probe_output() {
    let stdout = ssh_podman_probe_fixture(&[
        (
            "version",
            0,
            "podman version 5.4.2\n",
            "warning: one\nwarning: two\n",
        ),
        ("info", 3, "{\n  \"host\": {}\n}\n", "no trailing newline"),
    ]);

    let probes = parse_podman_probe_output(&stdout);

    assert_eq!(probes.len(), 2);
    let version = &probes["version"];
    assert_eq!(version.status, 0);
    assert_eq!(
        String::from_utf8_lossy(&version.stdout).trim(),
        "podman version 5.4.2"
    );
    assert_eq!(
        String::from_utf8_lossy(&version.stderr).trim(),
        "warning: one\nwarning: two"
    );
    let info = &probes["info"];
    assert_eq!(info.status, 3);
    assert_eq!(String::from_utf8_lossy(&info.stdout).lines().count(), 3);
    assert_eq!(
        String::from_utf8_lossy(&info.stderr).trim(),
        "no trailing newline"
    );
}

#[cfg(unix)]
#[test]
fn the_shared_preflight_probe_helper_frames_large_noisy_output_from_a_real_shell() {
    // Both streams exceed a pipe buffer, so a helper that wrote all of one
    // before reading the other would deadlock here.
    let script = format!(
        "{}probe big sh -c 'i=0; while [ $i -lt 4000 ]; do echo \"line $i of stdout padding padding\"; echo \"line $i of stderr padding padding\" >&2; i=$((i+1)); done; exit 7'\nprobe after true\nexit 0\n",
        PROBE_HELPER_SH
    );
    let output = ProcessExecutor
        .execute(&CommandSpec::new("sh", ["-c", &script]))
        .unwrap();
    assert_eq!(output.status, 0);
    assert!(output.stdout.len() > 64 * 1024, "{}", output.stdout.len());

    let probes = parse_framed_probes(&output.stdout, DEFAULT_PROBE_FRAMES);

    let big = &probes["big"];
    assert_eq!(big.status, 7);
    let stdout = String::from_utf8_lossy(&big.stdout);
    let stderr = String::from_utf8_lossy(&big.stderr);
    assert_eq!(stdout.lines().count(), 4000);
    assert_eq!(stderr.lines().count(), 4000);
    assert_eq!(
        stdout.lines().last(),
        Some("line 3999 of stdout padding padding")
    );
    assert_eq!(
        stderr.lines().last(),
        Some("line 3999 of stderr padding padding")
    );
    assert_eq!(probes["after"].status, 0);
    // The Podman preflight is this helper plus its own probes.
    assert!(SSH_PODMAN_PREFLIGHT_SCRIPT.starts_with(&format!("\n{PROBE_HELPER_SH}")));
}

#[test]
fn managed_resource_identity_args_build_container_labels() {
    let instance = "test-instance";
    assert_eq!(
        managed_resource_identity_args(ManagedResourceKind::Container, SESSION, instance),
        vec![
            "--label".to_owned(),
            "dev.mj.session=018f9dd2-a3b4-7c8d-9000-123456789abc".to_owned(),
            "--label".to_owned(),
            "dev.mj.managed=true".to_owned(),
            "--label".to_owned(),
            format!("dev.mj.instance={instance}"),
        ]
    );
}

#[test]
fn container_template_ownership_errors_name_mjolnir() {
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".to_owned(),
        pull_policy: ImagePullPolicy::Auto,
        extra_run_args: vec!["--label=dev.mj.managed=false".to_owned()],
        workspace_storage: Default::default(),
    };

    let error = validate_container_template(&template)
        .unwrap_err()
        .to_string();
    assert_eq!(
        error,
        "container template may not override Mjolnir ownership labels"
    );
}

#[test]
fn podman_target_recovery_uses_the_exact_local_or_remote_container() {
    let name = resource_name(SESSION).unwrap();
    let local = target_recovery_plan(
        &TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name.clone(),
            workspace_storage: Default::default(),
        },
        SESSION,
    )
    .unwrap()
    .unwrap();
    assert_eq!(local.exists.program, "sh");
    assert_eq!(local.exists.args.last().unwrap(), &name);
    assert!(local.exists.args[1].contains("podman_resource_exists container \"$1\""));
    assert_eq!(local.inspect.args, ["container", "inspect", name.as_str()]);
    assert_eq!(local.start.args, ["start", name.as_str()]);

    let remote = target_recovery_plan(
        &TargetLocator::SshPodman {
            borrowed_from: None,
            ssh: ssh(),
            container_id: name.clone(),
            workspace_storage: Default::default(),
        },
        SESSION,
    )
    .unwrap()
    .unwrap();
    assert_eq!(remote.exists.program, "ssh");
    let remote_exists = unwrapped_remote_line(remote.exists.args.last().unwrap());
    assert!(remote_exists.contains("podman_resource_exists container"));
    assert!(remote_exists.ends_with(&format!("'mj-podman-exists' '{name}'")));
    assert_eq!(remote.inspect.program, "ssh");
    assert_eq!(
        unwrapped_remote_line(remote.inspect.args.last().unwrap()),
        format!("'podman' 'container' 'inspect' '{name}'")
    );
    assert_eq!(
        unwrapped_remote_line(remote.start.args.last().unwrap()),
        format!("'podman' 'start' '{name}'")
    );
}

#[test]
fn stopped_owned_podman_target_is_started_and_reinspected() {
    let name = resource_name(SESSION).unwrap();
    let plan = target_recovery_plan(
        &TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name,
            workspace_storage: Default::default(),
        },
        SESSION,
    )
    .unwrap();
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(""),
        podman_inspection("exited", SESSION, "true"),
        podman_output("container-id\n"),
        podman_inspection("running", SESSION, "true"),
    ]);

    assert_eq!(
        ensure_recovery_target_running(&executor, plan.as_ref()).unwrap(),
        TargetRecoveryOutcome::Started
    );
    let seen = executor.seen.borrow();
    assert_eq!(seen.len(), 4);
    assert_eq!(seen[0].purpose, "check for Mjolnir session container");
    assert_eq!(seen[1].purpose, "inspect Mjolnir session container");
    assert_eq!(seen[2].purpose, "start stopped Mjolnir session container");
    assert_eq!(seen[3].purpose, "inspect Mjolnir session container");
}

#[test]
fn running_podman_target_is_not_started() {
    let plan = TargetRecoveryPlan {
        exists: CommandSpec::new("exists", std::iter::empty::<&str>()),
        inspect: CommandSpec::new("inspect", std::iter::empty::<&str>()),
        start: CommandSpec::new("start", std::iter::empty::<&str>()),
        session_id: SESSION.into(),
    };
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(""),
        podman_inspection("running", SESSION, "true"),
    ]);

    assert_eq!(
        ensure_recovery_target_running(&executor, Some(&plan)).unwrap(),
        TargetRecoveryOutcome::AlreadyRunning
    );
    assert_eq!(executor.seen.borrow().len(), 2);
}

#[test]
fn missing_podman_target_is_reported_without_inspection_or_start() {
    let plan = TargetRecoveryPlan {
        exists: CommandSpec::new("exists", std::iter::empty::<&str>()),
        inspect: CommandSpec::new("inspect", std::iter::empty::<&str>()),
        start: CommandSpec::new("start", std::iter::empty::<&str>()),
        session_id: SESSION.into(),
    };
    let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: Vec::new(),
        stderr: Vec::new(),
    }]);

    assert_eq!(
        ensure_recovery_target_running(&executor, Some(&plan)).unwrap(),
        TargetRecoveryOutcome::Missing
    );
    assert_eq!(executor.seen.borrow().len(), 1);
}

#[test]
fn unsafe_podman_target_states_and_ownership_never_start() {
    for (status, session, managed, expected) in [
        ("paused", SESSION, "true", "paused"),
        ("stopping", SESSION, "true", "stopping"),
        ("exited", "another-session", "true", "another session"),
        ("exited", SESSION, "false", "Mjolnir does not own"),
    ] {
        let plan = TargetRecoveryPlan {
            exists: CommandSpec::new("exists", std::iter::empty::<&str>()),
            inspect: CommandSpec::new("inspect", std::iter::empty::<&str>()),
            start: CommandSpec::new("start", std::iter::empty::<&str>()),
            session_id: SESSION.into(),
        };
        let executor = PodmanPreflightExecutor::with_outputs([
            podman_output(""),
            podman_inspection(status, session, managed),
        ]);

        let error = ensure_recovery_target_running(&executor, Some(&plan))
            .unwrap_err()
            .to_string();
        assert!(error.contains(expected), "{error}");
        assert_eq!(executor.seen.borrow().len(), 2);
    }
}

#[test]
fn podman_target_must_still_be_running_after_start() {
    let plan = TargetRecoveryPlan {
        exists: CommandSpec::new("exists", std::iter::empty::<&str>()),
        inspect: CommandSpec::new("inspect", std::iter::empty::<&str>()),
        start: CommandSpec::new("start", std::iter::empty::<&str>()),
        session_id: SESSION.into(),
    };
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output(""),
        podman_inspection("exited", SESSION, "true"),
        podman_output("container-id\n"),
        podman_inspection("exited", SESSION, "true"),
    ]);

    let error = ensure_recovery_target_running(&executor, Some(&plan))
        .unwrap_err()
        .to_string();
    assert!(error.contains("after start"), "{error}");
}

#[test]
fn podman_inspect_or_start_failures_stop_recovery() {
    let plan = TargetRecoveryPlan {
        exists: CommandSpec::new("exists", std::iter::empty::<&str>()).purpose("check test target"),
        inspect: CommandSpec::new("inspect", std::iter::empty::<&str>())
            .purpose("inspect test target"),
        start: CommandSpec::new("start", std::iter::empty::<&str>()).purpose("start test target"),
        session_id: SESSION.into(),
    };
    let inspect_failed = PodmanPreflightExecutor::with_outputs([
        podman_output(""),
        CommandOutput {
            status: 125,
            stdout: Vec::new(),
            stderr: b"storage unavailable".to_vec(),
        },
    ]);
    let error = ensure_recovery_target_running(&inspect_failed, Some(&plan))
        .unwrap_err()
        .to_string();
    assert!(
        error.contains("inspect container session target"),
        "{error}"
    );
    assert_eq!(inspect_failed.seen.borrow().len(), 2);

    let start_failed = PodmanPreflightExecutor::with_outputs([
        podman_output(""),
        podman_inspection("exited", SESSION, "true"),
        CommandOutput {
            status: 1,
            stdout: Vec::new(),
            stderr: b"start refused".to_vec(),
        },
    ]);
    let error = ensure_recovery_target_running(&start_failed, Some(&plan))
        .unwrap_err()
        .to_string();
    assert!(error.contains("start confirmed stopped"), "{error}");
    assert_eq!(start_failed.seen.borrow().len(), 3);
}

#[test]
fn podman_plan_uses_owned_name_label_and_argv_clones() {
    let plan = provision_plan(
        &TargetTemplate::LocalPodman(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec!["--cpus=4".to_owned()],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    let name = resource_name(SESSION).unwrap();
    assert_eq!(plan.commands[0].program, "sh");
    assert!(
        plan.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["--name", &name])
    );
    let identity =
        managed_resource_identity_args(ManagedResourceKind::Container, SESSION, "test-instance");
    assert!(
        plan.commands[0]
            .args
            .windows(identity.len())
            .any(|args| args == identity)
    );
    let clone = plan
        .commands
        .iter()
        .find(|command| command.purpose == "clone app")
        .unwrap();
    assert_eq!(&clone.args[..4], ["exec", "-i", name.as_str(), "git"]);
    assert!(clone.args.contains(&"--".to_owned()));
    assert!(clone.args.contains(&"/workspace/app".to_owned()));
    let bootstrap = plan
        .commands
        .iter()
        .find(|command| command.purpose == "install Git")
        .unwrap();
    assert!(bootstrap.args.last().unwrap().contains("command -v git"));
    assert!(bootstrap.args.last().unwrap().contains("gh --version"));
    assert!(
        bootstrap
            .args
            .last()
            .unwrap()
            .contains("gh auth git-credential")
    );
}

#[test]
fn podman_volume_workspace_is_per_session_and_mounted_for_local_and_ssh_targets() {
    let container = ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".to_owned(),
        pull_policy: ImagePullPolicy::Auto,
        extra_run_args: vec![],
        workspace_storage: PodmanWorkspaceStorage::PodmanVolume,
    };
    let local = provision_plan(
        &TargetTemplate::LocalPodman(container.clone()),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    let volume = format!("{}-workspace", resource_name(SESSION).unwrap());
    let create = &local.commands[0];
    assert_eq!(create.program, "sh");
    assert!(create.args[1].contains("podman volume create"));
    assert!(create.args[1].contains("podman volume rm --force"));
    assert!(create.args.contains(&volume));
    assert!(
        create
            .args
            .contains(&format!("{volume}:{CONTAINER_WORKSPACE}:rw,U"))
    );

    let other =
        podman_workspace_locator(&container, "118f9dd2-a3b4-7c8d-9000-123456789abc").unwrap();
    assert_ne!(
        other,
        PodmanWorkspaceLocator::Volume {
            name: volume.clone()
        }
    );

    let remote = provision_plan(
        &TargetTemplate::SshPodman {
            ssh: ssh(),
            container,
        },
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    let remote = remote.commands[0].args.last().unwrap();
    assert!(remote.contains("podman volume create"));
    assert!(remote.contains(&volume));
    assert!(remote.contains("/workspace:rw,U"));
}

/// Every container plan for one session, keyed by engine, so the workspace a
/// plan clones into and mounts can be checked the same way for all of them.
fn container_plans_for(workspace: Option<&Path>) -> Vec<(&'static str, CommandPlan)> {
    let container = |storage: PodmanWorkspaceStorage| ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".to_owned(),
        pull_policy: ImagePullPolicy::Auto,
        extra_run_args: vec![],
        workspace_storage: storage,
    };
    let host_helper = PodmanWorkspaceStorage::HostHelper {
        root: "/srv/mj-workspaces".to_owned(),
        helper: vec!["/opt/mj-helper".to_owned()],
    };
    [
        (
            "local podman volume",
            TargetTemplate::LocalPodman(container(PodmanWorkspaceStorage::PodmanVolume)),
        ),
        (
            "local podman host path",
            TargetTemplate::LocalPodman(container(host_helper.clone())),
        ),
        (
            "local docker",
            TargetTemplate::LocalDocker(container(Default::default())),
        ),
        (
            "apple container",
            TargetTemplate::AppleContainer(container(Default::default())),
        ),
        (
            "ssh podman volume",
            TargetTemplate::SshPodman {
                ssh: ssh(),
                container: container(PodmanWorkspaceStorage::PodmanVolume),
            },
        ),
        (
            "ssh docker",
            TargetTemplate::SshDocker {
                ssh: ssh(),
                container: container(Default::default()),
            },
        ),
    ]
    .into_iter()
    .map(|(engine, template)| {
        (
            engine,
            provision_plan(
                &template,
                SESSION,
                "test-instance",
                &bundle(),
                &[],
                workspace,
            )
            .unwrap(),
        )
    })
    .collect()
}

/// Both plan shapes in one string: a local plan carries its argv, and an SSH
/// plan carries one quoted command line.
fn command_text(command: &CommandSpec) -> String {
    format!("{} {}", command.program, command.args.join(" "))
}

#[test]
fn container_plans_clone_and_mount_under_the_session_workspace() {
    let workspace = new_container_workspace(SESSION).unwrap();
    assert_eq!(workspace, Path::new("/workspace").join(SESSION));
    for (engine, plan) in container_plans_for(Some(&workspace)) {
        let clone = plan
            .commands
            .iter()
            .find(|command| command.purpose == "clone app")
            .unwrap_or_else(|| panic!("{engine} plan clones the bundle"));
        let clone = command_text(clone);
        assert!(
            clone.contains(&format!("/workspace/{SESSION}/app")),
            "{engine}: {clone}"
        );
        assert!(!clone.contains(" /workspace/app"), "{engine}: {clone}");
        let create = command_text(&plan.commands[0]);
        if engine.contains("podman") {
            assert!(
                create.contains(&format!(":/workspace/{SESSION}:rw")),
                "{engine}: {create}"
            );
        }
    }
}

#[test]
fn a_session_without_a_recorded_container_workspace_keeps_the_shared_one() {
    for (engine, plan) in container_plans_for(None) {
        let clone = command_text(
            plan.commands
                .iter()
                .find(|command| command.purpose == "clone app")
                .unwrap_or_else(|| panic!("{engine} plan clones the bundle")),
        );
        assert!(clone.contains("/workspace/app"), "{engine}: {clone}");
        assert!(
            !clone.contains(&format!("/workspace/{SESSION}")),
            "{engine}: {clone}"
        );
        let create = command_text(&plan.commands[0]);
        if engine.contains("podman") {
            assert!(create.contains(":/workspace:rw"), "{engine}: {create}");
        }
    }
}

#[test]
fn podman_host_helper_creates_the_exact_workspace_before_launch() {
    let root = "/srv/mj-workspaces";
    let helper = vec![
        "sudo".to_owned(),
        "-n".to_owned(),
        "/opt/mj-helper".to_owned(),
    ];
    let plan = provision_plan(
        &TargetTemplate::LocalPodman(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: PodmanWorkspaceStorage::HostHelper {
                root: root.to_owned(),
                helper,
            },
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    let resource = format!("{}-workspace", resource_name(SESSION).unwrap());
    let create = &plan.commands[0];
    assert!(create.args[1].contains("'/opt/mj-helper' create \"$resource\""));
    assert!(create.args[1].contains("'/opt/mj-helper' destroy \"$resource\""));
    assert!(
        create
            .args
            .contains(&format!("{root}/{resource}:/workspace:rw"))
    );
}

// Hard-won: 15867df0: GitHub tokens were exposed in container argv.
#[test]
#[cfg_attr(windows, ignore = "#1297: runs sh, du or touch on the controller")]
fn container_secret_is_streamed_without_entering_local_command_arguments() {
    let secret = "github-token-that-must-not-reach-argv";
    let target = TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".to_owned(),
        pull_policy: ImagePullPolicy::Auto,
        extra_run_args: vec!["--env".to_owned(), "GH_TOKEN".to_owned()],
        workspace_storage: Default::default(),
    });
    let mut plan = CommandPlan {
        description: "exercise secret launcher".to_owned(),
        commands: vec![
            CommandSpec::new("sh", ["-c", "printf %s \"$GH_TOKEN\""])
                .purpose("read inherited secret")
                .creates_target(),
        ],
    };

    plan.provide_target_environment_secret(&target, "GH_TOKEN", secret)
        .unwrap();

    let command = &plan.commands[0];
    assert_eq!(command.program, "sh");
    assert!(
        !command
            .args
            .iter()
            .any(|argument| argument.contains(secret))
    );
    assert!(!format!("{command:?}").contains(secret));
    assert!(format!("{command:?}").contains("<redacted>"));
    assert!(!serde_json::to_string(command).unwrap().contains(secret));
    let output = plan.execute(&ProcessExecutor).unwrap();
    assert_eq!(output[0].stdout, secret.as_bytes());
}

// Hard-won: 15867df0: GitHub tokens were exposed in container argv.
#[test]
fn container_secret_is_streamed_without_entering_remote_ssh_arguments() {
    let secret = "remote-github-token-that-must-not-reach-argv";
    let target = TargetTemplate::SshPodman {
        ssh: ssh(),
        container: ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec!["--env".to_owned(), "GH_TOKEN".to_owned()],
            workspace_storage: Default::default(),
        },
    };
    let mut plan = provision_plan(&target, SESSION, "test-instance", &bundle(), &[], None).unwrap();

    plan.provide_target_environment_secret(&target, "GH_TOKEN", secret)
        .unwrap();

    let command = plan
        .commands
        .iter()
        .find(|command| command.creates_target)
        .unwrap();
    assert_eq!(command.program, "ssh");
    assert!(command.args.last().unwrap().contains("read -r GH_TOKEN"));
    assert!(command.args.last().unwrap().contains("'--env' 'GH_TOKEN'"));
    assert!(
        !command
            .args
            .iter()
            .any(|argument| argument.contains(secret))
    );
    assert!(!format!("{command:?}").contains(secret));
    assert!(format!("{command:?}").contains("<redacted>"));
    assert!(!serde_json::to_string(command).unwrap().contains(secret));
}

#[test]
fn podman_plan_only_marks_per_repository_clone_commands_for_parallel_execution() {
    let plan = provision_plan(
        &TargetTemplate::LocalPodman(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();

    let bootstrap = plan
        .commands
        .iter()
        .find(|command| command.purpose == "install Git")
        .unwrap();
    assert_eq!(bootstrap.parallel_group, None);

    let mkdir = plan
        .commands
        .iter()
        .find(|command| command.purpose == "create bundle workspace")
        .unwrap();
    assert_eq!(mkdir.parallel_group, None);

    let clone_app = plan
        .commands
        .iter()
        .find(|command| command.purpose == "clone app")
        .unwrap();
    let clone_lib = plan
        .commands
        .iter()
        .find(|command| command.purpose == "clone libs/lib")
        .unwrap();
    assert!(clone_app.parallel_group.is_some());
    assert_eq!(clone_app.parallel_group, clone_lib.parallel_group);
}

// Hard-won: 9805bf67: Podman workers accumulated zombie children after turns.
#[test]
fn podman_containers_reap_zombies_and_apple_containers_keep_their_defaults() {
    let podman = provision_plan(
        &TargetTemplate::LocalPodman(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    assert!(
        podman.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["run", "--init"])
    );

    let remote = provision_plan(
        &TargetTemplate::SshPodman {
            ssh: ssh(),
            container: ContainerTemplate {
                gpus: None,
                shm_size: None,
                build_cache: None,
                image: "dev:1".to_owned(),
                pull_policy: ImagePullPolicy::Auto,
                extra_run_args: vec![],
                workspace_storage: Default::default(),
            },
        },
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    assert!(
        remote.commands[0]
            .args
            .last()
            .unwrap()
            .contains("'podman' 'run' '--init'")
    );

    let apple = provision_plan(
        &TargetTemplate::AppleContainer(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
    )
    .unwrap();
    assert_eq!(apple.commands[0].args[0], "run");
    assert!(!apple.commands[0].args.contains(&"--init".to_owned()));
}

/// `never` means never, including the daemon's own background download.
#[test]
fn a_never_policy_is_not_pre_pulled() {
    assert!(
        image_refresh(
            ImageHost::LocalPodman,
            "ghcr.io/example/dev:latest",
            None,
            ImagePullPolicy::Never,
        )
        .is_none(),
        "a never policy asked for no background download"
    );
}

/// Apple's `container` CLI spells both commands differently from Podman and
/// Docker: `image pull` rather than `pull`, no `--format` on `image inspect`,
/// no `--platform` (it runs native images only), and no `-f` on `image prune`.
// Hard-won: 8c5355ea: Auto images left first Create waiting for a background download.
#[test]
fn an_apple_container_image_refresh_uses_the_container_cli() {
    let refresh = image_refresh(
        ImageHost::AppleContainer,
        "ghcr.io/example/dev:latest",
        Some("linux/arm64"),
        ImagePullPolicy::Auto,
    )
    .expect("an apple container image is downloaded in the background");

    assert_eq!(refresh.host.label(), "apple container");
    assert_eq!(refresh.pull.program, "container");
    assert_eq!(
        refresh.pull.args,
        ["image", "pull", "ghcr.io/example/dev:latest"]
    );
    assert_eq!(refresh.image_id.program, "container");
    assert_eq!(
        refresh.image_id.args,
        ["image", "inspect", "ghcr.io/example/dev:latest"]
    );
    assert_eq!(refresh.prune.program, "container");
    assert_eq!(refresh.prune.args, ["image", "prune"]);
}

/// A launch never waits on a registry under the default policy. The daemon
/// refreshes remote `:latest` images in the background instead, so a session
/// starts from whatever the host already has.
// Hard-won: 49a5b3e9: default image refreshes delayed session startup by minutes.
#[test]
fn an_automatic_pull_policy_never_pulls_during_a_launch() {
    for engine in ["podman", "docker"] {
        for image in [
            "ghcr.io/example/dev:latest",
            "ghcr.io/example/dev",
            "ghcr.io/example/dev:1.2.3",
            "localhost/example/dev:latest",
            "local/example:latest",
            "ghcr.io/example/dev@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        ] {
            let args = container_run_args(
                engine,
                &ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    build_cache: None,
                    image: image.to_owned(),
                    pull_policy: ImagePullPolicy::Auto,
                    extra_run_args: vec![],
                    workspace_storage: Default::default(),
                },
                "container-name",
                SESSION,
                "test-instance",
                &[],
                None,
                "/workspace",
                true,
            )
            .unwrap();
            let pull = args
                .iter()
                .find(|argument| argument.starts_with("--pull="))
                .map(String::as_str);
            // Podman spells "use the cached image" as no flag at all; Docker
            // needs the flag.
            let expected = if engine == "podman" {
                None
            } else {
                Some("--pull=missing")
            };
            assert_eq!(
                pull, expected,
                "unexpected {engine} pull policy for {image}"
            );
        }
    }
}

/// A configured policy is a decision about launches, and it survives.
#[test]
fn an_explicit_newer_pull_policy_still_pulls_during_a_launch() {
    for image in ["ghcr.io/example/dev:latest", "ghcr.io/example/dev:1.2.3"] {
        let args = container_run_args(
            "podman",
            &ContainerTemplate {
                gpus: None,
                shm_size: None,
                build_cache: None,
                image: image.to_owned(),
                pull_policy: ImagePullPolicy::Newer,
                extra_run_args: vec![],
                workspace_storage: Default::default(),
            },
            "container-name",
            SESSION,
            "test-instance",
            &[],
            None,
            "/workspace",
            true,
        )
        .unwrap();
        assert!(
            args.contains(&"--pull=newer".to_owned()),
            "explicit newer policy lost for {image}: {args:?}"
        );
    }
}

#[test]
fn explicit_podman_pull_policy_overrides_image_tag_defaults() {
    for (policy, expected) in [
        (ImagePullPolicy::Always, "--pull=always"),
        (ImagePullPolicy::Newer, "--pull=newer"),
        (ImagePullPolicy::Missing, ""),
        (ImagePullPolicy::Never, "--pull=never"),
    ] {
        let args = container_run_args(
            "podman",
            &ContainerTemplate {
                gpus: None,
                shm_size: None,
                build_cache: None,
                image: "ghcr.io/example/dev:1.2.3".to_owned(),
                pull_policy: policy,
                extra_run_args: vec![],
                workspace_storage: Default::default(),
            },
            "container-name",
            SESSION,
            "test-instance",
            &[],
            None,
            "/workspace",
            true,
        )
        .unwrap();
        assert_eq!(
            args.iter()
                .find(|argument| argument.starts_with("--pull="))
                .map(String::as_str)
                .unwrap_or_default(),
            expected
        );
    }
}

#[test]
fn docker_pull_policy_uses_supported_digest_aware_run_modes() {
    for (policy, expected) in [
        (ImagePullPolicy::Always, "--pull=always"),
        (ImagePullPolicy::Newer, "--pull=always"),
        (ImagePullPolicy::Missing, "--pull=missing"),
        (ImagePullPolicy::Never, "--pull=never"),
    ] {
        let args = container_run_args(
            "docker",
            &ContainerTemplate {
                gpus: None,
                shm_size: None,
                build_cache: None,
                image: "ghcr.io/example/dev:1.2.3".to_owned(),
                pull_policy: policy,
                extra_run_args: vec![],
                workspace_storage: Default::default(),
            },
            "container-name",
            SESSION,
            "test-instance",
            &[],
            None,
            "/workspace",
            true,
        )
        .unwrap();
        assert!(args.contains(&expected.to_owned()), "{args:?}");
        assert!(!args.contains(&"--pull=newer".to_owned()), "{args:?}");
    }
}

/// New rootless Podman containers store uid 0 as their configured user and
/// pin HOME to the image's reference home. Podman exec then uses the recorded
/// identity, including the original image user in legacy containers.
#[test]
fn podman_containers_use_root_in_the_default_namespace() {
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ghcr.io/example/dev:1.2.3".to_owned(),
        pull_policy: ImagePullPolicy::Missing,
        extra_run_args: vec![],
        workspace_storage: Default::default(),
    };
    let podman = container_run_args(
        "podman",
        &template,
        "container-name",
        SESSION,
        "test-instance",
        &[],
        None,
        "/workspace",
        true,
    )
    .unwrap();
    assert!(podman.windows(2).any(|pair| pair == ["--user", "0:0"]));
    assert!(podman.contains(&"--cap-add=PERFMON".to_owned()));
    assert!(
        podman
            .windows(2)
            .any(|pair| pair == ["--security-opt", "label=disable"]),
        "SELinux would deny the unlabeled host cache and workspace mounts: {podman:?}"
    );
    assert!(
        podman
            .windows(2)
            .any(|pair| pair == ["--env", "HOME=/home/hel"])
    );
    assert!(
        !podman
            .iter()
            .any(|argument| argument.starts_with("--userns"))
    );

    for engine in ["docker", "container"] {
        let args = container_run_args(
            engine,
            &template,
            "container-name",
            SESSION,
            "test-instance",
            &[],
            None,
            "/workspace",
            true,
        )
        .unwrap();
        assert!(
            !args.iter().any(|argument| argument.starts_with("--userns")),
            "{engine} must keep its own user namespace"
        );
        assert!(!args.contains(&"0:0".to_owned()), "{engine}: {args:?}");
        assert!(
            !args.iter().any(|argument| argument == "label=disable"),
            "{engine} does not need Podman's SELinux adjustment: {args:?}"
        );
        assert!(!args.contains(&"--cap-add=PERFMON".to_owned()));
    }
}

#[test]
fn podman_exec_uses_the_container_recorded_user() {
    let podman = container_exec("podman", "container-name", ["id"]);
    assert_eq!(podman.args, ["exec", "-i", "container-name", "id"]);
    let docker = container_exec("docker", "container-name", ["id"]);
    assert_eq!(docker.args, ["exec", "-i", "container-name", "id"]);
}

#[test]
fn podman_additional_mounts_use_copy_on_write_overlay_volumes() {
    let mounts = [
        AdditionalMount {
            source: PathBuf::from("/host/cache"),
            destination: PathBuf::from("/mnt/cache"),
            access: crate::targets::MountAccess::Cow,
        },
        AdditionalMount {
            source: PathBuf::from("/host/models"),
            destination: PathBuf::from("/mnt/models"),
            access: crate::targets::MountAccess::Ro,
        },
        AdditionalMount {
            source: PathBuf::from("/host/build-cache"),
            destination: PathBuf::from("/mnt/build-cache"),
            access: crate::targets::MountAccess::Rw,
        },
    ];
    let plan = provision_plan(
        &TargetTemplate::LocalPodman(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &mounts,
        None,
    )
    .unwrap();

    assert!(
        plan.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/host/cache:/mnt/cache:O"])
    );
    assert!(
        plan.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/host/models:/mnt/models:ro"])
    );
    assert!(
        plan.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/host/build-cache:/mnt/build-cache:rw"])
    );
}

#[test]
fn additional_mounts_keep_the_legacy_shape_unless_read_write() {
    let parse = |json: &str| {
        serde_json::from_str::<AdditionalMount>(json)
            .unwrap()
            .access
    };
    assert_eq!(
        parse(r#"{"source":"/a","destination":"/b","read_only":true}"#),
        crate::targets::MountAccess::Ro
    );
    assert_eq!(
        parse(r#"{"source":"/a","destination":"/b","read_only":false}"#),
        crate::targets::MountAccess::Cow
    );
    assert_eq!(
        parse(r#"{"source":"/a","destination":"/b"}"#),
        crate::targets::MountAccess::Cow
    );

    let mount = |access| AdditionalMount {
        source: PathBuf::from("/a"),
        destination: PathBuf::from("/b"),
        access,
    };
    // Older builds reject unknown fields, so only read-write may add one.
    assert_eq!(
        serde_json::to_value(mount(crate::targets::MountAccess::Ro)).unwrap(),
        serde_json::json!({"source": "/a", "destination": "/b", "read_only": true})
    );
    assert_eq!(
        serde_json::to_value(mount(crate::targets::MountAccess::Cow)).unwrap(),
        serde_json::json!({"source": "/a", "destination": "/b", "read_only": false})
    );
    let read_write = mount(crate::targets::MountAccess::Rw);
    let json = serde_json::to_string(&read_write).unwrap();
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&json).unwrap(),
        serde_json::json!({"source": "/a", "destination": "/b", "read_only": false, "access": "rw"})
    );
    assert_eq!(
        serde_json::from_str::<AdditionalMount>(&json).unwrap(),
        read_write
    );
}

#[test]
fn docker_additional_mounts_use_managed_overlay_and_read_only_bind_volumes() {
    let mounts = [
        AdditionalMount {
            source: PathBuf::from("/host/cache"),
            destination: PathBuf::from("/mnt/cache"),
            access: crate::targets::MountAccess::Cow,
        },
        AdditionalMount {
            source: PathBuf::from("/host/models"),
            destination: PathBuf::from("/mnt/models"),
            access: crate::targets::MountAccess::Ro,
        },
        AdditionalMount {
            source: PathBuf::from("/host/build-cache"),
            destination: PathBuf::from("/mnt/build-cache"),
            access: crate::targets::MountAccess::Rw,
        },
    ];
    let plan = provision_plan(
        &TargetTemplate::LocalDocker(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &mounts,
        None,
    )
    .unwrap();

    let create = &plan.commands[0];
    let name = resource_name(SESSION).unwrap();
    let volume = format!("{name}-mount-0");
    assert_eq!(create.program, "sh");
    assert!(create.creates_target);
    assert!(create.args[1].contains("docker volume create"));
    assert!(create.args[1].contains("--opt type=overlay"));
    assert!(create.args[1].contains("lowerdir=$source,upperdir=$upper,workdir=$work"));
    assert!(create.args[1].contains("refusing foreign Docker volume"));
    assert!(create.args.contains(&"/host/cache".to_owned()));
    assert!(create.args.contains(&volume));
    assert!(
        create
            .args
            .windows(2)
            .any(|args| { args == ["--volume", format!("{volume}:/mnt/cache").as_str()] })
    );
    assert!(
        create
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/host/models:/mnt/models:ro"])
    );
    // A read-write mount is a plain bind: no overlay volume is created for it.
    assert!(
        create
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/host/build-cache:/mnt/build-cache"])
    );
    // The overlay script reads its own leading arguments and then one
    // `ordinal source volume` triple per copy-on-write attachment, up to the
    // `--` separator. Only the copy-on-write source is handed to it.
    let separator = create
        .args
        .iter()
        .position(|argument| argument == "--")
        .expect("the overlay script separates its arguments from the run command");
    assert_eq!(
        &create.args[2..7],
        [
            "hel-docker-run",
            SESSION,
            name.as_str(),
            "ubuntu:24.04",
            "missing"
        ]
    );
    assert_eq!(
        &create.args[8..separator],
        ["0", "/host/cache", volume.as_str()]
    );
    assert!(create.args.contains(&"--pull=missing".to_owned()));
    assert!(create.args.contains(&"--init".to_owned()));

    let clone = plan
        .commands
        .iter()
        .find(|command| command.purpose == "clone app")
        .unwrap();
    assert_eq!(clone.program, "docker");
    assert_eq!(&clone.args[..4], ["exec", "-i", name.as_str(), "git"]);
}

#[test]
fn filesystem_probe_answers_positionally_and_reaches_the_podman_host() {
    let executor = PodmanPreflightExecutor::with_outputs([podman_output(b"ext4\nnfs\n")]);
    let paths = [PathBuf::from("/host/cache"), PathBuf::from("/host/models")];

    assert_eq!(
        probe_filesystem_types(None, &paths, &executor).unwrap(),
        vec!["ext4".to_owned(), "nfs".to_owned()]
    );
    let seen = executor.seen.borrow();
    assert_eq!(seen[0].program, "sh");
    assert_eq!(seen[0].args[0], "-c");
    assert_eq!(seen[0].args[3..], ["/host/cache", "/host/models"]);

    let remote = PodmanPreflightExecutor::with_outputs([podman_output(b"ext4\nnfs\n")]);
    probe_filesystem_types(Some(&ssh()), &paths, &remote).unwrap();
    let seen = remote.seen.borrow();
    assert_eq!(seen[0].program, "ssh");
    assert!(
        seen[0].args.last().is_some_and(|remote| {
            unwrapped_remote_line(remote).starts_with("'sh' '-c' ")
                && remote.ends_with("'hel-filesystem' '/host/cache' '/host/models'")
        }),
        "{:?}",
        seen[0].args
    );
}

/// macOS output, recorded from `df -P` and `mount`, where device names and
/// mount points carry spaces and `%`, names share prefixes, and one point is
/// mounted twice. Every awkward case lands in one run of the real script.
// Hard-won: #1330: a `%` in a macOS mount point cut the mount point short and lost its filesystem.
// Hard-won: #1330: macOS `/bin/sh`, bash 3.2, could not parse the probe's `case` patterns inside `$(...)`.
#[cfg(unix)]
#[test]
fn macos_filesystem_probe_reads_awkward_mount_points_from_df_and_mount() {
    use std::os::unix::fs::PermissionsExt;

    let bin = tempfile::tempdir().unwrap();
    let tool = |name: &str, body: &str| {
        let path = bin.path().join(name);
        std::fs::write(&path, format!("#!/bin/sh\n{body}")).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
    };
    tool("uname", "echo Darwin\n");
    tool(
        "mount",
        r#"cat <<'EOF'
/dev/disk3s1s1 on / (apfs, sealed, local, read-only, journaled)
devfs on /dev (devfs, local, nobrowse)
/dev/disk3s5 on /System/Volumes/Data (apfs, local, journaled, nobrowse, protect, root data)
map auto_home on /System/Volumes/Data/home (autofs, automounted, nobrowse)
//builder@nas._smb._tcp.local/My Share on /Volumes/My Share (smbfs, nodev, nosuid, mounted by builder)
/dev/disk5s1 on /Volumes/My Share 2 (exfat, local, nodev, nosuid, noowners)
/dev/disk6s1 on /Volumes/50% done (hfs, local, journaled)
map -fstab on /Volumes/stack (autofs, automounted)
nas:/export on /Volumes/stack (nfs, nodev, nosuid, mounted by builder)
EOF
"#,
    );
    tool(
        "df",
        r#"echo 'Filesystem                              512-blocks      Used Available Capacity  Mounted on'
case $3 in
    /Users/*) echo '/dev/disk3s5                             965595304 773624968 154366136    84%    /System/Volumes/Data' ;;
    '/Volumes/My Share 2'/*) echo '/dev/disk5s1  1000 100 900  10%    /Volumes/My Share 2' ;;
    '/Volumes/My Share'/*) echo '//builder@nas._smb._tcp.local/My Share  1000 100 900  10%    /Volumes/My Share' ;;
    '/Volumes/50% done'/*) echo '/dev/disk6s1  1000 500 500  50%    /Volumes/50% done' ;;
    /Volumes/stack/*) echo 'nas:/export  1000 100 900  10%    /Volumes/stack' ;;
    /nowhere/*) echo 'ghost  1000 100 900  10%    /nowhere' ;;
    *) echo '/dev/disk3s1s1  1000 100 900  10%    /' ;;
esac
"#,
    );
    let probe = |paths: &[&str]| {
        let mut command = CommandSpec::new(
            "/bin/sh",
            [
                "-c",
                super::preflight::FILESYSTEM_TYPES_SCRIPT,
                "hel-filesystem",
            ]
            .into_iter()
            .chain(paths.iter().copied()),
        )
        .purpose("test macOS filesystem probe");
        let path = std::env::var("PATH").unwrap();
        command
            .env
            .insert("PATH".into(), format!("{}:{path}", bin.path().display()));
        ProcessExecutor.execute(&command).unwrap()
    };

    let output = probe(&[
        "/Users/builder/.cache/mjolnir/build",
        "/Volumes/My Share/models",
        "/Volumes/My Share 2/scratch",
        "/Volumes/50% done/cache",
        "/Volumes/stack/data",
        "/opt/tools",
    ]);
    assert_eq!(
        String::from_utf8_lossy(&output.stdout),
        "apfs\nsmbfs\nexfat\nhfs\nnfs\napfs\n",
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );

    // A mount point `mount` does not list fails visibly instead of guessing.
    let output = probe(&["/nowhere/cache"]);
    assert_ne!(output.status, 0);
    assert!(
        String::from_utf8_lossy(&output.stderr)
            .contains("mount lists no filesystem holding /nowhere/cache"),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
}

/// The probe asks the host's own tools, whose output differs by platform:
/// macOS `stat` cannot name a filesystem, so there it reads `df` and `mount`.
#[cfg(unix)]
#[test]
fn filesystem_probe_names_this_hosts_filesystems_in_order() {
    let root = tempfile::tempdir().unwrap();
    let spaced = root.path().join("a directory with spaces");
    std::fs::create_dir(&spaced).unwrap();
    let paths = [root.path().to_path_buf(), spaced];

    let filesystems =
        probe_filesystem_types(None, &paths, &crate::targets::ProcessExecutor).unwrap();

    assert_eq!(filesystems.len(), 2, "{filesystems:?}");
    assert!(
        filesystems
            .iter()
            .all(|filesystem| !filesystem.is_empty() && !filesystem.contains(char::is_whitespace)),
        "{filesystems:?}"
    );
    assert_eq!(filesystems[0], filesystems[1]);
}

#[test]
fn filesystem_probe_rejects_a_partial_or_failed_answer() {
    let short = PodmanPreflightExecutor::with_outputs([podman_output(b"ext4\n")]);
    let error = probe_filesystem_types(
        None,
        &[PathBuf::from("/host/cache"), PathBuf::from("/host/models")],
        &short,
    )
    .unwrap_err()
    .to_string();
    assert!(
        error.contains("named 1 filesystems for 2 directories"),
        "{error}"
    );

    let failed = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: Vec::new(),
        stderr: b"stat: cannot read file system information".to_vec(),
    }]);
    let error = probe_filesystem_types(None, &[PathBuf::from("/host/cache")], &failed)
        .unwrap_err()
        .to_string();
    assert!(
        error.contains("cannot read file system information"),
        "{error}"
    );
}

#[test]
fn apple_additional_mounts_use_read_only_bind_fallback() {
    let mounts = [AdditionalMount {
        source: PathBuf::from("/Users/me/assets"),
        destination: PathBuf::from("/mnt/assets"),
        access: crate::targets::MountAccess::Cow,
    }];
    let plan = provision_plan(
        &TargetTemplate::AppleContainer(ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".to_owned(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        }),
        SESSION,
        "test-instance",
        &bundle(),
        &mounts,
        None,
    )
    .unwrap();

    let run = plan
        .commands
        .iter()
        .find(|command| command.creates_target)
        .unwrap();
    assert!(run.args.windows(2).any(|args| {
        args == [
            "--mount",
            "type=bind,source=/Users/me/assets,target=/mnt/assets,readonly",
        ]
    }));
}

#[test]
fn apple_pull_policy_prepares_mutable_and_pinned_images() {
    for (policy, expected_args) in [
        (
            ImagePullPolicy::Always,
            Some(vec!["image", "pull", "ghcr.io/example/dev:1"]),
        ),
        (
            ImagePullPolicy::Newer,
            Some(vec!["image", "pull", "ghcr.io/example/dev:1"]),
        ),
        (
            ImagePullPolicy::Never,
            Some(vec!["image", "inspect", "ghcr.io/example/dev:1"]),
        ),
        (ImagePullPolicy::Missing, None),
    ] {
        let commands = apple_image_prepare_commands(&ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ghcr.io/example/dev:1".to_owned(),
            pull_policy: policy,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        });
        assert_eq!(
            commands
                .first()
                .map(|command| { command.args.iter().map(String::as_str).collect::<Vec<_>>() }),
            expected_args
        );
    }
}

#[test]
fn apple_cleanup_confirms_absence_by_the_exact_provisioned_container_id() {
    let container_id = resource_name(SESSION).unwrap();
    let locator = TargetLocator::AppleContainer {
        borrowed_from: None,
        container_id: container_id.clone(),
    };
    let still_live = PodmanPreflightExecutor::with_outputs([podman_output(format!(
        "unrelated-id\n{container_id}\n"
    ))]);

    assert!(!cleanup_target_is_confirmed_absent(&locator, SESSION, &still_live).unwrap());
    assert_eq!(
        still_live.seen.borrow()[0].args,
        ["list", "--all", "--quiet"]
    );

    let absent = PodmanPreflightExecutor::with_outputs([podman_output("unrelated-id\n")]);
    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &absent).unwrap());

    let failed = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: Vec::new(),
        stderr: b"service unavailable".to_vec(),
    }]);
    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &failed).is_err());
}

#[test]
fn docker_cleanup_confirmation_distinguishes_live_absent_and_unreachable() {
    let locator = TargetLocator::LocalDocker {
        borrowed_from: None,
        container_id: resource_name(SESSION).unwrap(),
    };
    let live = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: vec![],
        stderr: vec![],
    }]);
    assert!(!cleanup_target_is_confirmed_absent(&locator, SESSION, &live).unwrap());
    assert!(live.seen.borrow()[0].args[1].contains("then exit 1"));

    let absent = PodmanPreflightExecutor::with_outputs([podman_output("")]);
    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &absent).unwrap());

    let unreachable = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 2,
        stdout: vec![],
        stderr: b"daemon unavailable".to_vec(),
    }]);
    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &unreachable).is_err());
}

#[test]
fn podman_cleanup_confirmation_checks_container_and_workspace_storage() {
    let name = resource_name(SESSION).unwrap();
    let volume = format!("{name}-workspace");
    let locator = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: name,
        workspace_storage: PodmanWorkspaceLocator::Volume {
            name: volume.clone(),
        },
    };
    let live = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: vec![],
        stderr: vec![],
    }]);
    assert!(!cleanup_target_is_confirmed_absent(&locator, SESSION, &live).unwrap());
    let command = &live.seen.borrow()[0];
    assert_eq!(command.program, "sh");
    assert!(command.args[1].contains("podman_resource_exists container"));
    assert!(command.args[1].contains("podman_resource_exists volume"));
    assert!(command.args.contains(&volume));

    let absent = PodmanPreflightExecutor::with_outputs([podman_output("")]);
    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &absent).unwrap());

    let unreachable = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 2,
        stdout: vec![],
        stderr: b"daemon unavailable".to_vec(),
    }]);
    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &unreachable).is_err());
}

#[test]
fn remote_podman_cleanup_confirmation_uses_the_recorded_helper_resource() {
    let name = resource_name(SESSION).unwrap();
    let resource = format!("{name}-workspace");
    let locator = TargetLocator::SshPodman {
        borrowed_from: None,
        ssh: ssh(),
        container_id: name,
        workspace_storage: PodmanWorkspaceLocator::HostPath {
            path: format!("/srv/mj-workspaces/{resource}"),
            helper: vec!["sudo".into(), "-n".into(), "/opt/mj-helper".into()],
            resource: resource.clone(),
        },
    };
    let absent = PodmanPreflightExecutor::with_outputs([podman_output("")]);

    assert!(cleanup_target_is_confirmed_absent(&locator, SESSION, &absent).unwrap());
    let command = &absent.seen.borrow()[0];
    assert_eq!(command.program, "ssh");
    let remote = command.args.last().unwrap();
    assert!(remote.contains("'/opt/mj-helper'"));
    assert!(remote.contains("status"));
    assert!(remote.contains(&resource));
}

#[test]
fn setup_smoke_test_removes_a_container_after_a_failed_exec() {
    let executor = FakeExecutor {
        seen: RefCell::new(vec![]),
        fail_at: Some(1),
    };

    assert!(
        run_setup_smoke_test(
            &TargetTemplate::AppleContainer(ContainerTemplate {
                gpus: None,
                shm_size: None,
                build_cache: None,
                image: "ubuntu:24.04".to_owned(),
                pull_policy: ImagePullPolicy::Auto,
                extra_run_args: vec![],
                workspace_storage: Default::default(),
            }),
            "setup-123",
            &executor,
        )
        .is_err()
    );
    assert_eq!(executor.seen.borrow().len(), 3);
    assert_eq!(executor.seen.borrow()[2].args[0], "rm");
}

#[cfg(target_os = "linux")]
#[test]
fn host_capacity_counts_zfs_arc_above_its_minimum_as_available_memory() {
    let directory = tempfile::tempdir().unwrap();
    fs::write(
        directory.path().join("meminfo"),
        "MemTotal: 1000 kB\nMemAvailable: 400 kB\nSwapTotal: 10 kB\nSwapFree: 8 kB\n",
    )
    .unwrap();
    let sample = || {
        ProcessExecutor
            .execute(
                &CommandSpec::new(
                    "sh",
                    [
                        "-c".to_owned(),
                        HOST_RESOURCE_USAGE_SCRIPT.to_owned(),
                        "sh".to_owned(),
                        directory.path().to_string_lossy().into_owned(),
                    ],
                )
                .purpose("test host available-memory accounting"),
            )
            .unwrap()
    };

    let without_arc = sample();
    assert_eq!(without_arc.status, 0);
    let values = parse_key_values(&without_arc.stdout);
    assert_eq!(values["memory.current"], "614400");
    assert_eq!(values["memory.max"], "1024000");

    let arcstats = directory.path().join("spl/kstat/zfs");
    fs::create_dir_all(&arcstats).unwrap();
    fs::write(arcstats.join("arcstats"), "c_min 4 102400\nsize 4 409600\n").unwrap();

    let with_arc = sample();
    assert_eq!(with_arc.status, 0);
    let values = parse_key_values(&with_arc.stdout);
    assert_eq!(values["memory.current"], "307200");
    assert_eq!(values["memory.max"], "1024000");
}

/// The host probe measures storage and still samples CPU and memory: the
/// storage loop must not leave its paths where the resource script reads
/// its optional /proc override.
// Hard-won: 540c9202: full-disk hosts stopped workers while recovery retried writes endlessly.
#[cfg(target_os = "linux")]
#[test]
fn host_capacity_probe_measures_storage_beside_cpu_and_memory() {
    let directory = tempfile::tempdir().unwrap();
    let ssh = SshTarget {
        destination: "host".into(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let remote = ssh_host_capacity_command(
        &ssh,
        &[
            directory
                .path()
                .join("missing")
                .to_string_lossy()
                .into_owned(),
            ".cache/mjolnir".into(),
        ],
    );
    // Run the remote words locally rather than over SSH.
    let words = remote.args.last().unwrap().clone();
    let output = ProcessExecutor
        .execute(&CommandSpec::new("sh", ["-c", &words]).purpose("test host probe"))
        .unwrap();
    assert_eq!(
        output.status,
        0,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let usage = parse_host_capacity(&output.stdout, "host").unwrap();
    assert!(usage.memory_total_bytes > 0);
    assert!(!usage.storage.is_empty());
    assert!(usage.storage[0].filesystems[0].total_bytes > 0);
    assert!(!usage.memory_pool);

    // A Nitro host appends the engine's report, and the pool replaces host RAM
    // as the total. The engine and `sudo` are stand-ins that record nothing:
    // the point is the line the probe adds and how it is read.
    let home = tempfile::tempdir().unwrap();
    let engine = home.path().join(mj_core::targets::MICROVM_ENGINE_WORKER);
    std::fs::create_dir_all(engine.parent().unwrap()).unwrap();
    std::fs::write(
        &engine,
        "#!/bin/sh\nprintf '{\\n \"engine_version\":\"2.70.0\",\"state_format\":1,\"firecracker_version\":\"1.18.0\",\"kernel_version\":\"6.18.56\",\\n \"memory_pool_total_mib\":49152,\"memory_pool_free_mib\":45054,\"slots_in_use\":1,\"slots_total\":80,\"cpus\":16}\\n'\n",
    )
    .unwrap();
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&engine, std::fs::Permissions::from_mode(0o755)).unwrap();
    let fakes = tempfile::tempdir().unwrap();
    mj_core::test_hooks::install_fake_command(
        fakes.path(),
        "sudo",
        "#!/bin/sh\nshift\nexec \"$@\"\n",
    );
    let nitro = ssh_nitro_host_capacity_command(&ssh, &[".cache/mjolnir".into()]);
    let mut probe =
        CommandSpec::new("sh", ["-c", nitro.args.last().unwrap()]).purpose("test Nitro host probe");
    probe
        .env
        .insert("HOME".into(), home.path().display().to_string());
    probe.env.insert(
        "PATH".into(),
        format!("{}:/usr/bin:/bin", fakes.path().display()),
    );
    let output = ProcessExecutor.execute(&probe).unwrap();
    assert_eq!(
        output.status,
        0,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let usage = parse_host_capacity(&output.stdout, "host").unwrap();
    assert!(usage.memory_pool);
    assert_eq!(usage.memory_total_bytes, 49152 << 20);
    assert_eq!(usage.memory_used_bytes, 4098 << 20);
}

#[test]
fn ssh_directory_check_quotes_the_source_and_distinguishes_missing() {
    let exists = FakeExecutor {
        seen: RefCell::new(vec![]),
        fail_at: None,
    };
    assert!(ssh_directory_exists(&ssh(), Path::new("/srv/user's data"), &exists).unwrap());
    let command = &exists.seen.borrow()[0];
    assert_eq!(command.program, "ssh");
    let remote_command = command.args.last().unwrap();
    assert!(unwrapped_remote_line(remote_command).starts_with("'test' '-d' "));
    assert!(remote_command.contains("'/srv/user'\\''s data'"));

    let missing = FakeExecutor {
        seen: RefCell::new(vec![]),
        fail_at: Some(0),
    };
    assert!(!ssh_directory_exists(&ssh(), Path::new("/missing"), &missing).unwrap());
}

/// Runs what ssh would hand the remote login shell, on this machine.
#[cfg(unix)]
struct LoopbackSsh {
    seen: RefCell<Vec<CommandSpec>>,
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
        self.seen.borrow_mut().push(command.clone());
        assert_eq!(command.program, "ssh");
        let remote = command.args.last().unwrap().clone();
        ProcessExecutor.execute(&CommandSpec::new("sh", ["-c".to_owned(), remote]))
    }
}

#[cfg(unix)]
#[test]
fn bare_project_validation_asks_one_question_and_tells_the_answers_apart() {
    let git = |directory: &Path, args: &[&str]| {
        let status = std::process::Command::new("git")
            .arg("-C")
            .arg(directory)
            .args(["-c", "user.name=T", "-c", "user.email=t@example.test"])
            .args(args)
            .status()
            .unwrap();
        assert!(status.success(), "{args:?}");
    };
    let root = tempfile::tempdir().unwrap();
    let project = root.path().join("user's project");
    std::fs::create_dir(&project).unwrap();
    git(&project, &["init", "-q"]);
    let validate = |path: &Path| {
        let executor = LoopbackSsh {
            seen: RefCell::new(vec![]),
        };
        let result = validate_bare_project_directory(&ssh(), path, &executor);
        assert_eq!(executor.seen.borrow().len(), 1, "{}", path.display());
        result
    };
    // A repository without a commit has no HEAD, and says so.
    let error = validate(&project).unwrap_err();
    assert!(
        error.to_string().contains("has no valid Git HEAD"),
        "{error:#}"
    );
    assert!(mj_core::refusal::Refusal::of(&error).is_none());
    git(
        &project,
        &["commit", "-q", "--allow-empty", "-m", "initial"],
    );
    validate(&project).unwrap();
    // A plain directory exists but is not a repository.
    let plain = root.path().join("plain");
    std::fs::create_dir(&plain).unwrap();
    assert!(
        validate(&plain)
            .unwrap_err()
            .to_string()
            .contains("has no valid Git HEAD")
    );
    // A path that is missing, or is a file, is the caller's to correct.
    std::fs::write(root.path().join("file"), "").unwrap();
    for path in [root.path().join("missing"), root.path().join("file")] {
        let error = validate(&path).unwrap_err();
        let refusal = mj_core::refusal::Refusal::of(&error).expect("a refusal");
        assert_eq!(refusal.kind(), mj_core::refusal::RefusalKind::Unusable);
        assert!(
            refusal
                .message()
                .contains("does not exist or is not a directory"),
            "{}",
            refusal.message()
        );
    }

    // The missing-directory status alone, without its sentinel, and ssh's own
    // status 255 are not a missing directory.
    for (status, stderr) in [(44, "fatal: odd\n"), (255, "Connection refused\n")] {
        let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
            status,
            stdout: vec![],
            stderr: stderr.as_bytes().to_vec(),
        }]);
        let error = validate_bare_project_directory(&ssh(), Path::new("/srv/project"), &executor)
            .unwrap_err();
        assert!(
            mj_core::refusal::Refusal::of(&error).is_none(),
            "{status}: {error:#}"
        );
        if status == 255 {
            assert!(
                error.to_string().contains("remote directory check failed"),
                "{error:#}"
            );
        }
    }
}

/// Launch finding R3-6: a host-key refusal during `mj new --target <ssh>`
/// reached the CLI as "500 ... the daemon log records the reason under
/// reference ...". The caller gets ssh's own words and what to do, as a
/// refusal (a 4xx), and the sentence names no host.
// Hard-won: 1afbc63f: SSH host-key refusal surfaced to callers only as an opaque server error.
#[test]
fn a_host_key_refusal_at_the_remote_directory_check_tells_the_caller_what_to_do() {
    let refused = |stderr: &str| {
        let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
            status: 255,
            stdout: vec![],
            stderr: stderr.as_bytes().to_vec(),
        }]);
        validate_bare_project_directory(&ssh(), Path::new("/srv/project"), &executor).unwrap_err()
    };
    let error = refused(
        "No ED25519 host key is known for 203.0.113.9 and you have requested strict checking.\r\nHost key verification failed.\r\n",
    );
    let refusal = mj_core::refusal::Refusal::of(&error)
        .expect("a host-key refusal is a reason the caller may see, not a log reference");
    assert_eq!(refusal.kind(), mj_core::refusal::RefusalKind::Precondition);
    let message = refusal.message();
    assert!(
        message.contains("Host key verification failed"),
        "{message}"
    );
    assert!(message.contains("known_hosts"), "{message}");
    assert!(
        message.contains("-o StrictHostKeyChecking=accept-new"),
        "{message}"
    );
    assert!(!message.contains("203.0.113.9"), "{message}");
    // The daemon log keeps ssh's full text.
    assert!(format!("{error:#}").contains("203.0.113.9"), "{error:#}");

    let changed = refused(
        "@@@@@@@@\r\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\r\nHost key verification failed.\r\n",
    );
    let message = mj_core::refusal::Refusal::of(&changed)
        .unwrap()
        .message()
        .to_owned();
    assert!(message.contains("ssh-keygen -R"), "{message}");

    // Any other ssh failure stays internal.
    let other = refused("ssh: connect to host example.test port 22: Connection refused\r\n");
    assert!(mj_core::refusal::Refusal::of(&other).is_none(), "{other:#}");
}

/// Launch finding R6-5: the host-key refusal said the key "is not in
/// ~/.ssh/known_hosts" when the machine's extra_args pointed ssh at another
/// file with `UserKnownHostsFile` (cli/006). It now names the file the
/// options name, and says "the known_hosts file ssh uses" when a config file
/// of the machine's own may name one.
// Hard-won: 8e3ea78d: host-key refusal advice named the wrong known_hosts file.
#[test]
fn a_host_key_refusal_names_the_known_hosts_file_ssh_was_told_to_use() {
    const UNKNOWN: &str = "No ED25519 host key is known for 203.0.113.9 and you have requested strict checking.\r\nHost key verification failed.\r\n";
    const CHANGED: &str = "@@@@@@@@\r\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\r\nHost key verification failed.\r\n";
    let refusal = |extra_args: &[&str], stderr: &str| {
        let mut target = ssh();
        target.ssh_args = extra_args
            .iter()
            .map(|arg| (*arg).to_owned())
            .chain(target.ssh_args)
            .collect();
        let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
            status: 255,
            stdout: vec![],
            stderr: stderr.as_bytes().to_vec(),
        }]);
        let error = validate_bare_project_directory(&target, Path::new("/srv/project"), &executor)
            .unwrap_err();
        mj_core::refusal::Refusal::of(&error)
            .expect("a host-key refusal reaches the caller")
            .message()
            .to_owned()
    };

    // Nothing in the options names a file, so ssh uses its default.
    let message = refusal(&[], UNKNOWN);
    assert!(message.contains("not in ~/.ssh/known_hosts"), "{message}");

    for args in [
        &[
            "-o",
            "UserKnownHostsFile=/lab/r6-known_hosts",
            "-o",
            "StrictHostKeyChecking=yes",
        ][..],
        &["-oUserKnownHostsFile=/lab/r6-known_hosts"][..],
        &["-o", "userknownhostsfile /lab/r6-known_hosts"][..],
    ] {
        let message = refusal(args, UNKNOWN);
        assert!(
            message.contains("not in /lab/r6-known_hosts"),
            "{args:?}: {message}"
        );
        assert!(
            !message.contains("~/.ssh/known_hosts"),
            "{args:?}: {message}"
        );
        let message = refusal(args, CHANGED);
        assert!(
            message.contains("saved in /lab/r6-known_hosts"),
            "{args:?}: {message}"
        );
        assert!(
            message.contains("`ssh-keygen -f /lab/r6-known_hosts -R`"),
            "{args:?}: {message}"
        );
    }

    // Several files: ssh reads them all and adds keys to the first.
    let several = ["-o", "UserKnownHostsFile=/lab/a /lab/b"];
    let message = refusal(&several, UNKNOWN);
    assert!(message.contains("not in /lab/a or /lab/b"), "{message}");
    let message = refusal(&several, CHANGED);
    assert!(message.contains("`ssh-keygen -f /lab/a -R`"), "{message}");

    // A config file of the machine's own may name any file.
    let message = refusal(&["-F", "/lab/ssh_config"], UNKNOWN);
    assert!(
        message.contains("not in the known_hosts file ssh uses"),
        "{message}"
    );
    assert!(!message.contains("~/.ssh/known_hosts"), "{message}");
}

#[test]
fn ssh_any_kind_lists_files_and_marks_directories() {
    let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 0,
        stdout: "/srv/projects/\n/srv/prompts.txt\n/srv/pr\u{FFFD}x/\n/srv/projects/nested/\n"
            .as_bytes()
            .to_vec(),
        stderr: vec![],
    }]);

    let matches = ssh_completions(&ssh(), "/srv/pr", CompletionKind::Any, &executor).unwrap();

    assert_eq!(matches, vec!["/srv/projects/", "/srv/prompts.txt"]);
    assert!(
        executor.seen.borrow()[0]
            .args
            .last()
            .unwrap()
            .contains("ls -dp -- '/srv/pr'* 2>/dev/null")
    );
}

/// Provisioning has to know exactly when its target came into existence,
/// because every step after that owes the target's teardown on failure.
#[test]
fn every_provisioning_plan_names_the_command_that_creates_its_target() {
    let container = ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".to_owned(),
        pull_policy: ImagePullPolicy::Auto,
        extra_run_args: vec![],
        workspace_storage: Default::default(),
    };
    let creating = [
        (
            TargetTemplate::LocalPodman(container.clone()),
            "start session container",
        ),
        (
            TargetTemplate::LocalDocker(container.clone()),
            "start session container",
        ),
        (
            TargetTemplate::AppleContainer(container.clone()),
            "start session container",
        ),
        (
            TargetTemplate::SshPodman {
                ssh: ssh(),
                container,
            },
            "start remote Podman container",
        ),
        (
            TargetTemplate::SshBare {
                ssh: ssh(),
                workspace_prefix: "/srv/hel".to_owned(),
            },
            "create SSH session workspace",
        ),
    ];
    for (template, purpose) in creating {
        let plan =
            provision_plan(&template, SESSION, "test-instance", &bundle(), &[], None).unwrap();
        assert_eq!(
            plan.description,
            format!("provision Mjolnir session {SESSION}")
        );
        let (creation, remainder) = plan.split_at_target_creation().unwrap();

        assert_eq!(creation.commands.last().unwrap().purpose, purpose);
        assert_eq!(
            creation
                .commands
                .iter()
                .filter(|command| command.creates_target)
                .count(),
            1
        );
        assert!(
            !remainder
                .commands
                .iter()
                .any(|command| command.creates_target)
        );
        assert_eq!(
            creation.commands.len() + remainder.commands.len(),
            plan.commands.len()
        );
        // Cloning a bundle happens against a target that already exists.
        assert!(
            remainder
                .commands
                .iter()
                .any(|command| command.purpose.starts_with("clone "))
        );
    }

    // An existing project directory is never created, so nothing about it
    // can leak.
    assert!(
        provision_bare_project_plan(&TargetTemplate::LocalBare, SESSION, "/srv/project")
            .unwrap()
            .split_at_target_creation()
            .is_none()
    );
}

#[test]
fn legacy_ec2_close_uses_recorded_id() {
    let close = close_plan(
        &TargetLocator::AwsEc2 {
            profile: "work".to_owned(),
            region: "us-east-2".to_owned(),
            instance_id: "i-0123456789abcdef0".to_owned(),
            ssh: ssh(),
            workspace: format!(".local/share/hel/workspaces/{SESSION}"),
        },
        SESSION,
    )
    .unwrap();
    assert_eq!(
        close.scripts()[0].args.last().unwrap(),
        "i-0123456789abcdef0"
    );
}

#[test]
fn aws_clone_receives_github_token_on_stdin_only() {
    let locator = TargetLocator::AwsEc2 {
        profile: "work".to_owned(),
        region: "us-east-2".to_owned(),
        instance_id: "i-0123456789abcdef0".to_owned(),
        ssh: ssh(),
        workspace: format!(".local/share/hel/workspaces/{SESSION}"),
    };
    let token = "ghs_secret-token";
    let mut repositories = bundle();
    repositories.repositories[0].url = Some("https://github.com/example/app.git".into());
    let plan = provision_on_locator_plan(&locator, SESSION, &repositories, Some(token)).unwrap();
    let clones = plan
        .commands
        .iter()
        .filter(|command| command.purpose.starts_with("clone "))
        .collect::<Vec<_>>();
    assert!(!clones.is_empty());
    for command in clones {
        let remote = command.args.last().unwrap();
        assert!(unwrapped_remote_line(remote).starts_with("'sh' '-c' 'IFS= read -r GH_TOKEN"));
        assert!(remote.contains("'credential.https://github.com.helper=' '-c' 'credential.https://github.com.helper=!f()"));
        assert!(remote.contains("'git' '-c'") && remote.contains("'clone'"));
        assert!(!format!("{command:?}").contains(token));
    }

    let plan = provision_on_locator_plan(&locator, SESSION, &bundle(), None).unwrap();
    assert!(
        plan.commands
            .iter()
            .filter(|command| command.purpose.starts_with("clone "))
            .all(|command| {
                unwrapped_remote_line(command.args.last().unwrap()).starts_with("'git' 'clone'")
            })
    );
}

// Hard-won: 6dbb3ac44: withholding worker credentials also removed private-checkout authentication.
#[test]
fn checkout_authentication_uses_real_git_without_persisting_the_token() {
    let directory = tempfile::tempdir().unwrap();
    let home = directory.path().to_string_lossy().into_owned();
    let config = directory.path().join(".gitconfig");
    let original = "[credential \"https://github.com\"]\nhelper = \"!f() { echo username=old; echo password=old; }; f\"\n";
    std::fs::write(&config, original).unwrap();
    let token = "checkout-only-secret";
    let (args, mut input) = clone_with_github_token(
        vec!["git".into(), "credential".into(), "fill".into()],
        token,
    );
    input.extend_from_slice(b"protocol=https\nhost=github.com\n\n");
    let mut command = CommandSpec::new(&args[0], args[1..].to_vec()).with_sensitive_stdin(input);
    command.clear_env = true;
    command.env.extend([
        ("PATH".into(), std::env::var("PATH").unwrap()),
        ("HOME".into(), home),
        (
            "GIT_CONFIG_GLOBAL".into(),
            config.to_string_lossy().into_owned(),
        ),
        ("GIT_CONFIG_NOSYSTEM".into(), "1".into()),
        ("GIT_TERMINAL_PROMPT".into(), "0".into()),
    ]);
    let output = ProcessExecutor.execute(&command).unwrap();
    assert_eq!(
        output.status,
        0,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(
        String::from_utf8(output.stdout)
            .unwrap()
            .contains(&format!("password={token}"))
    );
    assert_eq!(std::fs::read_to_string(config).unwrap(), original);
    assert!(!format!("{command:?}").contains(token));

    let mut bundle = bundle();
    bundle.repositories[0].url = Some("https://github.com/example/app.git".into());
    bundle.repositories[1].url = Some("https://example.invalid/non-github.git".into());
    let commands = clone_commands(&bundle, "/workspace", Some(token), |args| {
        CommandSpec::new(&args[0], args[1..].to_vec())
    });
    let clone = |purpose: &str| {
        commands
            .iter()
            .find(|command| command.purpose == purpose)
            .unwrap()
    };
    assert_eq!(
        clone("clone app").sensitive_stdin(),
        Some(b"checkout-only-secret\n".as_slice())
    );
    assert!(clone("clone libs/lib").sensitive_stdin().is_none());
}

fn cutoff_bundle(reference: Option<&str>) -> ProjectBundleSpec {
    let mut bundle = bundle();
    bundle.repositories.truncate(1);
    bundle.repositories[0].reference = reference.map(str::to_owned);
    bundle.repositories[0].history_cutoff = Some(HistoryCutoff {
        head: "a".repeat(40),
        base: Some("b".repeat(40)),
    });
    bundle
}

#[test]
fn a_history_cutoff_initializes_and_fetches_by_object_id_instead_of_cloning() {
    let commands = clone_commands(&cutoff_bundle(None), "/workspace", None, |args| {
        CommandSpec::new(args[0].clone(), args[1..].to_vec())
    });
    let argv = commands
        .iter()
        .map(|command| {
            std::iter::once(command.program.as_str())
                .chain(command.args.iter().map(String::as_str))
                .collect::<Vec<_>>()
                .join(" ")
        })
        .collect::<Vec<_>>();
    let head = "a".repeat(40);
    let base = "b".repeat(40);
    assert_eq!(
        argv,
        [
            "mkdir -p /workspace".to_owned(),
            "git init --quiet -- /workspace/app".to_owned(),
            format!(
                "git -C /workspace/app fetch --quiet --no-tags -- git@github.com:example/app.git {head} {base}:refs/mj/base"
            ),
            format!("git -C /workspace/app checkout --quiet --detach {head}"),
        ]
    );
    // The steps depend on each other, so none of them joins a parallel batch.
    assert!(
        commands
            .iter()
            .all(|command| command.parallel_group.is_none())
    );
    assert!(
        commands[1..]
            .iter()
            .all(|command| command.stage == Some(ProvisionStage::Cloning))
    );

    let commands = clone_commands(
        &cutoff_bundle(Some("/run/hel/git-cache/key.git")),
        "/workspace",
        None,
        |args| CommandSpec::new(args[0].clone(), args[1..].to_vec()),
    );
    let argv = commands
        .iter()
        .map(|c| {
            std::iter::once(c.program.as_str())
                .chain(c.args.iter().map(String::as_str))
                .collect::<Vec<_>>()
                .join(" ")
        })
        .collect::<Vec<_>>();
    assert_eq!(argv, [
        "mkdir -p /workspace".to_owned(),
        "git -c safe.directory=/run/hel/git-cache/key.git clone --quiet --no-tags --no-checkout --shared -- /run/hel/git-cache/key.git /workspace/app".to_owned(),
        "git -C /workspace/app remote remove origin".to_owned(),
        format!("git -C /workspace/app update-ref refs/mj/base {base}"),
        format!("git -C /workspace/app checkout --quiet --detach {head}"),
    ]);
}

#[test]
fn aws_cutoff_fetch_receives_github_token_on_stdin_only() {
    let locator = TargetLocator::AwsEc2 {
        profile: "work".to_owned(),
        region: "us-east-2".to_owned(),
        instance_id: "i-0123456789abcdef0".to_owned(),
        ssh: ssh(),
        workspace: format!(".local/share/hel/workspaces/{SESSION}"),
    };
    let token = "ghs_secret-token";
    let mut repositories = cutoff_bundle(None);
    repositories.repositories[0].url = Some("https://github.com/example/app.git".into());
    let plan = provision_on_locator_plan(&locator, SESSION, &repositories, Some(token)).unwrap();
    let with_token = plan
        .commands
        .iter()
        .filter(|command| command.args.last().unwrap().contains("GH_TOKEN"))
        .collect::<Vec<_>>();
    assert_eq!(with_token.len(), 1, "{:#?}", plan.commands);
    assert!(with_token[0].purpose.starts_with("fetch app history"));
    assert!(!format!("{:?}", plan.commands).contains(token));
    repositories.repositories[0].reference = Some("/run/hel/git-cache/key.git".into());
    let cached = provision_on_locator_plan(&locator, SESSION, &repositories, Some(token)).unwrap();
    assert!(
        cached
            .commands
            .iter()
            .all(|command| !command.args.last().unwrap().contains("GH_TOKEN"))
    );
}

#[test]
fn tilde_workspace_prefix_becomes_home_relative() {
    // Remote commands are single-quoted, so a literal "~" would name a
    // real directory instead of the login home.
    let template = TargetTemplate::SshBare {
        ssh: ssh(),
        workspace_prefix: "~/hel".into(),
    };
    assert_eq!(
        workspace_for(&template, SESSION).unwrap(),
        format!("hel/{SESSION}")
    );

    for degenerate in ["~", "~/"] {
        let template = TargetTemplate::SshBare {
            ssh: ssh(),
            workspace_prefix: degenerate.into(),
        };
        assert!(
            workspace_for(&template, SESSION).is_err(),
            "prefix {degenerate:?} must be rejected"
        );
    }
}

#[test]
fn shell_arguments_are_single_quoted_at_ssh_boundary() {
    let hostile = "repo'; touch /tmp/pwned; echo '";
    let command = ssh_command(
        SshTrafficClass::Control,
        &ssh(),
        ["git", "clone", "--", hostile],
    );
    assert_eq!(
        unwrapped_remote_line(command.args.last().unwrap()),
        "'git' 'clone' '--' 'repo'\\''; touch /tmp/pwned; echo '\\'''"
    );
}

#[test]
fn bare_project_plan_leaves_project_validation_to_dialog_and_launch() {
    let local =
        provision_bare_project_plan(&TargetTemplate::LocalBare, SESSION, "/home/me/project")
            .unwrap();
    assert_eq!(
        local.description,
        format!("provision Mjolnir session {SESSION}")
    );
    assert!(local.commands.is_empty());

    let template = TargetTemplate::SshBare {
        ssh: ssh(),
        workspace_prefix: ".local/share/hel/workspaces".into(),
    };
    let provision = provision_bare_project_plan(&template, SESSION, "/srv/project").unwrap();
    let commands = provision
        .commands
        .iter()
        .map(|command| command.args.last().unwrap().as_str())
        .collect::<Vec<_>>();
    assert!(commands.is_empty());

    let locator = TargetLocator::SshBare {
        worker_id: None,
        ssh: ssh(),
        workspace: format!(".local/share/hel/workspaces/{SESSION}"),
    };
    let close = close_plan(&locator, SESSION).unwrap();
    assert!(
        !close.scripts()[0]
            .args
            .last()
            .unwrap()
            .contains("/srv/project")
    );
}

/// A leaked daemon that survives teardown recreates the root it is asked
/// to forget, so the kill has to be part of the same cleanup command.
// Hard-won: 2e7f5ec9: a detached worker recreated the root after close and broke resume.
#[test]
fn bare_cleanup_stops_the_recorded_worker_before_removing_its_root() {
    let worker_root = format!("/var/lib/hel/workers/{SESSION}");
    let local = close_plan(
        &TargetLocator::LocalBare {
            worker_root: worker_root.clone(),
        },
        SESSION,
    )
    .unwrap();
    let remote = close_plan(
        &TargetLocator::SshBare {
            worker_id: None,
            ssh: ssh(),
            workspace: format!(".local/share/hel/workspaces/{SESSION}"),
        },
        SESSION,
    )
    .unwrap();

    assert_eq!(
        remote.scripts()[0].purpose,
        "stop the remote Mjolnir worker and remove exact SSH session workspace and runtime state"
    );

    for script in [
        local.scripts()[0].args[1].clone(),
        remote.scripts()[0].args.last().unwrap().clone(),
    ] {
        let stop = script
            .find("worker stop --kill --root")
            .expect("cleanup stops the worker through its installed binary");
        let remove = script.find("rm -rf").expect("cleanup removes the root");
        assert!(stop < remove, "the worker must die before its root does");
        assert!(script.contains("--kill"), "retirement kills at once");
        assert!(!script.contains("pkill"));
    }
    assert!(
        remote.scripts()[0]
            .args
            .last()
            .unwrap()
            .contains(&format!(".local/share/hel/workers/{SESSION}")),
    );
}

/// Resume reuses a bare target's worker root, so anything left writing
/// there and any stale relay state has to go before the restore seeds it.
// Hard-won: 2e7f5ec9: closing a bare session left stale relay state that broke the next resume.
#[test]
fn resume_cleanup_clears_relay_state_only_for_reused_bare_roots() {
    let local = clear_relay_state_plan(
        &TargetLocator::LocalBare {
            worker_root: format!("/var/lib/hel/workers/{SESSION}"),
        },
        SESSION,
    )
    .unwrap()
    .expect("raw localhost reuses its worker root")
    .scripts()[0]
        .clone();
    assert_eq!(
        local.purpose,
        "stop a leaked local Mjolnir worker and clear its relay state"
    );
    let script = &local.args[1];
    assert!(script.contains("worker stop --root"));
    assert!(script.contains(&format!(
        "rm -rf -- '/var/lib/hel/workers/{SESSION}/relay-state.json' \
             '/var/lib/hel/workers/{SESSION}/relay-journal'"
    )));

    assert!(script.contains(&format!("'/var/lib/hel/workers/{SESSION}/relay.db'")));

    let remote = clear_relay_state_plan(
        &TargetLocator::SshBare {
            worker_id: None,
            ssh: ssh(),
            workspace: format!(".local/share/hel/workspaces/{SESSION}"),
        },
        SESSION,
    )
    .unwrap()
    .expect("an SSH host reuses its worker root")
    .scripts()[0]
        .clone();
    assert_eq!(
        remote.purpose,
        "stop a leaked remote Mjolnir worker and clear its relay state"
    );
    assert!(remote.args.last().unwrap().contains(&format!(
        ".local/share/hel/workers/{SESSION}/relay-state.json"
    )));

    // Containers and instances are rebuilt from nothing on resume.
    assert!(
        clear_relay_state_plan(
            &TargetLocator::LocalPodman {
                borrowed_from: None,
                container_id: resource_name(SESSION).unwrap(),
                workspace_storage: Default::default(),
            },
            SESSION,
        )
        .unwrap()
        .is_none()
    );
}

/// A fresh restore into a reused local worker root must not write through a
/// staged home that is a link to a profile home, so the cleanup before it
/// unlinks one. A staged home of the session's own is left for the install to
/// overwrite, and the profile home is never touched.
// Hard-won: 1eefcdfc: restore through a staged-home symlink could overwrite the user's profile.
#[cfg(unix)]
#[test]
fn resume_cleanup_unlinks_a_linked_staged_home_and_keeps_a_real_one() {
    let directory = tempfile::tempdir().unwrap();
    let profile_home = directory.path().join(".codex");
    std::fs::create_dir_all(profile_home.join("sessions")).unwrap();
    std::fs::write(profile_home.join("auth.json"), "{}").unwrap();
    for linked in [true, false] {
        let worker_root = directory
            .path()
            .join(if linked { "linked" } else { "staged" })
            .join(SESSION);
        std::fs::create_dir_all(&worker_root).unwrap();
        let staged_home = worker_root.join("profile");
        if linked {
            std::os::unix::fs::symlink(&profile_home, &staged_home).unwrap();
        } else {
            std::fs::create_dir_all(&staged_home).unwrap();
            std::fs::write(staged_home.join("auth.json"), "{}").unwrap();
        }

        let cleanup = clear_relay_state_plan(
            &TargetLocator::LocalBare {
                worker_root: worker_root.to_string_lossy().into_owned(),
            },
            SESSION,
        )
        .unwrap()
        .unwrap()
        .scripts()[0]
            .clone();
        let output = ProcessExecutor.execute(&cleanup).unwrap();

        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        if linked {
            assert!(std::fs::symlink_metadata(&staged_home).is_err());
        } else {
            assert!(staged_home.join("auth.json").is_file());
        }
        assert!(profile_home.join("auth.json").is_file());
        assert!(profile_home.join("sessions").is_dir());
    }
}

/// An in-place harness replacement keeps the environment, so the reset has to
/// take the old harness out of it: its daemon, its relay state, the installed
/// worker files, and its per-session profile home.
#[test]
fn in_place_worker_reset_plan_stops_daemon_clears_relay_state_and_old_profile_home() {
    let local_root = format!("/var/lib/hel/workers/{SESSION}");
    let local = in_place_worker_reset_plan(
        &TargetLocator::LocalBare {
            worker_root: local_root.clone(),
        },
        SESSION,
        &format!("{local_root}/profile"),
    )
    .unwrap()
    .scripts()[0]
        .clone();
    assert_eq!(
        local.purpose,
        "reset the worker root for an in-place harness replacement"
    );
    assert_eq!(local.stage, Some(ProvisionStage::Syncing));
    assert_eq!(local.program, "sh");
    let script = &local.args[1];
    assert!(script.contains("worker stop --root"), "{script}");
    assert!(
        script.contains(&format!(
            "rm -rf -- '{local_root}/relay-state.json' '{local_root}/relay-journal'"
        )),
        "{script}"
    );
    assert!(script.contains(&format!("'{local_root}/relay.db'")));
    let unlinked = format!(
        "rm -f -- '{local_root}/hel' '{local_root}/launch.json' '{local_root}/ownership.json'"
    );
    assert!(script.contains(&unlinked), "{script}");
    assert!(
        script.contains(&format!("rm -rf -- '{local_root}/profile'")),
        "{script}"
    );
    assert!(
        script.contains(&format!("mkdir -p -- '{local_root}'")),
        "{script}"
    );

    let remote = in_place_worker_reset_plan(
        &TargetLocator::SshBare {
            worker_id: None,
            ssh: ssh(),
            workspace: format!(".local/share/hel/workspaces/{SESSION}"),
        },
        SESSION,
        &format!(".local/share/hel/profiles/{SESSION}"),
    )
    .unwrap()
    .scripts()[0]
        .clone();
    assert_eq!(remote.program, "ssh");
    let remote_script = remote.args.last().unwrap();
    assert!(
        remote_script.contains(&format!(
            ".local/share/hel/workers/{SESSION}/ownership.json"
        )),
        "{remote_script}"
    );
    assert!(
        remote_script.contains(&format!(".local/share/hel/profiles/{SESSION}")),
        "{remote_script}"
    );

    // Unlike the bare-target relay cleanup, a container gets the same reset:
    // the container itself survives an in-place swap.
    let container_id = resource_name(SESSION).unwrap();
    let container = in_place_worker_reset_plan(
        &TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: container_id.clone(),
            workspace_storage: Default::default(),
        },
        SESSION,
        &format!("/var/lib/hel/profiles/{SESSION}"),
    )
    .unwrap()
    .scripts()[0]
        .clone();
    assert_eq!(container.program, "podman");
    assert_eq!(
        container.args[..4],
        [
            "exec".to_owned(),
            "-i".to_owned(),
            container_id,
            "sh".to_owned()
        ]
    );
    let container_script = container.args.last().unwrap();
    assert!(
        container_script.contains(&format!("rm -rf -- '/var/lib/hel/profiles/{SESSION}'")),
        "{container_script}"
    );
}

/// A session an earlier release started from a profile home has a link where
/// its staged home would be. Replacing its harness in place removes the link
/// and never the profile home it points at.
#[cfg(unix)]
#[test]
fn in_place_reset_unlinks_a_linked_profile_home_without_following_it() {
    let directory = tempfile::tempdir().unwrap();
    let profile_home = directory.path().join(".codex");
    std::fs::create_dir_all(profile_home.join("sessions")).unwrap();
    std::fs::write(profile_home.join("auth.json"), "{}").unwrap();
    let worker_root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&worker_root).unwrap();
    std::os::unix::fs::symlink(&profile_home, worker_root.join("profile")).unwrap();
    let worker_root = worker_root.to_string_lossy().into_owned();

    let reset = in_place_worker_reset_plan(
        &TargetLocator::LocalBare {
            worker_root: worker_root.clone(),
        },
        SESSION,
        &format!("{worker_root}/profile"),
    )
    .unwrap()
    .scripts()[0]
        .clone();
    let output = ProcessExecutor.execute(&reset).unwrap();

    assert_eq!(
        output.status,
        0,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(std::fs::symlink_metadata(format!("{worker_root}/profile")).is_err());
    assert!(profile_home.join("auth.json").is_file());
    assert!(profile_home.join("sessions").is_dir());
}

#[test]
fn podman_cleanup_ignores_an_already_absent_container() {
    let name = resource_name(SESSION).unwrap();
    let local = close_plan(
        &TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name.clone(),
            workspace_storage: Default::default(),
        },
        SESSION,
    )
    .unwrap();
    assert_eq!(local.scripts()[0].program, "sh");
    let local_script = &local.scripts()[0].args[1];
    assert!(local_script.contains("podman rm --force --ignore"));
    assert_eq!(local.scripts()[0].args.last().unwrap(), SESSION);
    assert_eq!(
        local.scripts()[2].purpose,
        "remove Podman session Git cache snapshot"
    );
    assert_eq!(
        local.scripts()[2].stage,
        Some(ProvisionStage::CleaningCache)
    );

    let remote = close_plan(
        &TargetLocator::SshPodman {
            borrowed_from: None,
            ssh: ssh(),
            container_id: name,
            workspace_storage: Default::default(),
        },
        SESSION,
    )
    .unwrap();
    // Over SSH the whole removal is one command; its script holds every step.
    assert_eq!(remote.scripts().len(), 1);
    let script = remote.scripts()[0].args.last().unwrap();
    assert!(script.contains("podman rm --force --ignore"));
    assert!(script.contains(&format!(".cache/mjolnir/git/sessions/{SESSION}")));
}

/// The SSH removal is one command, and each step still runs only if the one
/// before it succeeded: a container that is not this session's is refused
/// before any volume or cache is touched, and the failure names the step.
#[cfg(unix)]
#[test]
fn an_ssh_podman_cleanup_runs_in_one_command_and_stops_at_a_refused_container() {
    let name = resource_name(SESSION).unwrap();
    let workspace = format!("{name}-workspace");
    let temporary = format!("{name}-tmp");
    let locator = TargetLocator::SshPodman {
        borrowed_from: None,
        ssh: ssh(),
        container_id: name.clone(),
        workspace_storage: PodmanWorkspaceLocator::Volume {
            name: workspace.clone(),
        },
    };
    let plan = podman_cleanup_plan(&locator, SESSION, true).unwrap();
    assert_eq!(plan.commands.len(), 1);
    assert_eq!(plan.commands[0].program, "ssh");
    // The remote command line, run from the host's home as SSH runs it.
    let line = format!("cd \"$HOME\" && {}", plan.commands[0].args.last().unwrap());
    let remote = CommandSpec::new("sh", ["-c", line.as_str()]);

    for (owner, refused) in [(SESSION, false), ("someone-else", true)] {
        let environment = fake_ssh_podman_environment();
        let home = environment.path().join("home");
        let state = home.join("fake-podman");
        std::fs::write(state.join("container"), &name).unwrap();
        std::fs::write(state.join("volumes"), format!("{workspace}\n{temporary}\n")).unwrap();
        let cache = home.join(format!(".cache/mjolnir/git/sessions/{SESSION}"));
        std::fs::create_dir_all(&cache).unwrap();

        let output = execute_with_fake_docker(
            &environment,
            &remote,
            &[
                ("FAKE_SESSION", owner),
                ("FAKE_TMP_VOLUME", temporary.as_str()),
            ],
        );
        let invocations = fake_podman_invocations(&environment);
        let removed = |prefix: &str| invocations.iter().position(|line| line.starts_with(prefix));
        if refused {
            let error = mj_core::targets::checked_command_output(&plan.commands[0], output)
                .unwrap_err()
                .to_string();
            assert!(
                error
                    .contains("remove exact stopped Podman session container failed with status 2")
                    && error.contains("refusing to operate on a Podman container"),
                "{error}"
            );
            assert_eq!(removed("volume rm"), None, "{invocations:#?}");
            assert!(state.join("container").exists());
            assert!(cache.exists(), "the Git cache survives a refused removal");
            assert_eq!(
                std::fs::read_to_string(state.join("volumes")).unwrap(),
                format!("{workspace}\n{temporary}\n")
            );
        } else {
            mj_core::targets::checked_command_output(&plan.commands[0], output).unwrap();
            let container = removed("rm --force --ignore").expect("container removed");
            let volume_removals: Vec<_> = invocations
                .iter()
                .enumerate()
                .filter(|(_, line)| line.starts_with("volume rm"))
                .collect();
            assert_eq!(volume_removals.len(), 2, "{invocations:#?}");
            assert!(volume_removals.iter().all(|(index, _)| *index > container));
            assert!(volume_removals[0].1.ends_with(&workspace));
            assert!(volume_removals[1].1.ends_with(&temporary));
            assert!(!state.join("container").exists());
            assert!(!cache.exists());
        }
    }
}

#[test]
fn podman_cleanup_removes_container_before_workspace_storage() {
    let name = resource_name(SESSION).unwrap();
    let volume = format!("{name}-workspace");
    let plan = close_plan(
        &TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name,
            workspace_storage: PodmanWorkspaceLocator::Volume {
                name: volume.clone(),
            },
        },
        SESSION,
    )
    .unwrap();

    assert_eq!(plan.scripts().len(), 4);
    assert_eq!(
        plan.scripts()[0].stage,
        Some(ProvisionStage::RemovingContainer)
    );
    assert_eq!(
        plan.scripts()[1].stage,
        Some(ProvisionStage::RemovingStorage)
    );
    assert_eq!(
        plan.scripts()[2].stage,
        Some(ProvisionStage::RemovingStorage)
    );
    assert_eq!(plan.scripts()[3].stage, Some(ProvisionStage::CleaningCache));
    assert!(plan.scripts()[1].args.contains(&volume));
    assert!(plan.scripts()[1].args[1].contains("dev.mj.session"));
}

#[test]
fn podman_quiesce_stops_and_confirms_the_owned_container_without_removing_it() {
    let name = resource_name(SESSION).unwrap();
    let plan = quiesce_plan(
        &TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name,
            workspace_storage: Default::default(),
        },
        SESSION,
    )
    .unwrap()
    .unwrap();
    let command = &plan.commands[0];
    assert_eq!(command.stage, Some(ProvisionStage::StoppingTarget));
    assert!(command.args[1].contains("podman stop --time 0 --ignore"));
    assert!(command.args[1].contains(".State.Running"));
    assert!(!command.args[1].contains("podman rm"));
}

// Hard-won: 770a4e74c: exec could not stop writers in an existing stopped container.
#[cfg(unix)]
#[test]
fn container_retirement_uses_the_engine_and_retains_files_until_cleanup() {
    let root = tempfile::tempdir().unwrap();
    let bin = root.path().join("bin");
    std::fs::create_dir_all(&bin).unwrap();
    let script = r#"#!/bin/sh
set -eu
state=$MJ_ENGINE_TEST_ROOT
[ ! -e "$state/unavailable" ] || exit 17
printf '%s\n' "$*" >>"$state/commands"
case $1 in
    container)
        case $* in
            *State.Running*) cat "$state/running" ;;
            *) printf 'true|%s\n' "$MJ_ENGINE_TEST_SESSION" ;;
        esac ;;
    list) if [ "$(cat "$state/running")" = true ]; then printf '%s\n' "$MJ_ENGINE_TEST_CONTAINER"; fi ;;
    stop) printf 'false\n' >"$state/running" ;;
    *) exit 99 ;;
esac
"#;
    for engine in ["docker", "container"] {
        mj_core::test_hooks::install_fake_command(&bin, engine, script);
    }
    let container_id = resource_name(SESSION).unwrap();
    for target in [
        TargetLocator::LocalDocker {
            borrowed_from: None,
            container_id: container_id.clone(),
        },
        TargetLocator::AppleContainer {
            borrowed_from: None,
            container_id: container_id.clone(),
        },
    ] {
        for running in [false, true] {
            std::fs::write(root.path().join("running"), running.to_string()).unwrap();
            let mut plan = stop_container_plan(&target, SESSION).unwrap().unwrap();
            for command in &mut plan.commands {
                command.env.insert(
                    "PATH".into(),
                    format!(
                        "{}:{}",
                        bin.display(),
                        std::env::var("PATH").unwrap_or_default()
                    ),
                );
                command.env.insert(
                    "MJ_ENGINE_TEST_ROOT".into(),
                    root.path().display().to_string(),
                );
                command
                    .env
                    .insert("MJ_ENGINE_TEST_SESSION".into(), SESSION.into());
                command
                    .env
                    .insert("MJ_ENGINE_TEST_CONTAINER".into(), container_id.clone());
            }
            std::fs::write(
                root.path().join("worker-files"),
                "retain until every writer stops",
            )
            .unwrap();
            plan.execute(&ProcessExecutor).unwrap();
            assert_eq!(
                std::fs::read_to_string(root.path().join("running"))
                    .unwrap()
                    .trim(),
                "false"
            );
            assert!(root.path().join("worker-files").exists());
            std::fs::write(root.path().join("unavailable"), "offline").unwrap();
            assert!(
                plan.execute(&ProcessExecutor).is_err(),
                "an unavailable engine cannot prove termination"
            );
            std::fs::remove_file(root.path().join("unavailable")).unwrap();
        }
    }
    assert!(
        !std::fs::read_to_string(root.path().join("commands"))
            .unwrap()
            .lines()
            .any(|line| line.starts_with("exec "))
    );
}

#[test]
fn docker_cleanup_removes_container_then_volumes_then_overlay_backing_files() {
    let name = resource_name(SESSION).unwrap();
    let close = close_plan(
        &TargetLocator::LocalDocker {
            borrowed_from: None,
            container_id: name,
        },
        SESSION,
    )
    .unwrap();
    let command = &close.scripts()[0];
    assert_eq!(command.program, "sh");
    let script = &command.args[1];
    let remove_container = script.find("docker rm --force").unwrap();
    let list_volumes = script.find("docker volume ls").unwrap();
    let remove_volumes = script.find("docker volume rm --force").unwrap();
    let remove_overlay = script.find(".cache/mjolnir/docker-overlays").unwrap();
    assert!(remove_container < list_volumes);
    assert!(list_volumes < remove_volumes);
    assert!(remove_volumes < remove_overlay);
    assert!(script.contains("if [ \"$status\" -eq 0 ]"));
    assert!(script.contains("label=dev.mj.managed=true"));
    assert!(script.contains("label=dev.mj.session=$2"));
    assert!(script.contains("true|$2"));
    assert!(script.contains("refusing to remove a Docker container Mjolnir does not own"));
}

#[cfg(unix)]
fn fake_docker_environment() -> tempfile::TempDir {
    let root = tempfile::tempdir().unwrap();
    let bin = root.path().join("bin");
    let home = root.path().join("home");
    let state = home.join("fake-docker");
    std::fs::create_dir_all(&bin).unwrap();
    std::fs::create_dir_all(&state).unwrap();
    mj_core::test_hooks::install_fake_command(
        &bin,
        "docker",
        r#"#!/bin/sh
set -eu
state="$HOME/fake-docker"
mkdir -p "$state"
printf '%s\n' "$*" >>"$state/invocations"
case "${1-}" in
container)
    case ${2-} in inspect|exists) ;; ls)
        # The engine's listing: ID and name of each container.
        if [ -f "$state/container-labels" ]; then
            printf 'fakeid %s\n' "$(cat "$state/container-name" 2>/dev/null || true)"
        fi
        exit 0 ;; *) exit 2 ;; esac
    for argument do name=$argument; done
    case $name in *-mount-init) labels=helper-labels ;; *) labels=container-labels ;; esac
    [ -f "$state/$labels" ] || exit 1
    cat "$state/$labels"
    ;;
exec)
    [ "${FAKE_DOCKER_FAIL_EXEC:-0}" = 1 ] && exit 45
    [ "${2-}" = --user ] && { [ "${3-}" = 0 ] || [ "${3-}" = 0:0 ]; }
    touch "$state/tmp-initialized"
    ;;
info)
    exit 0
    ;;
rm)
    [ "${FAKE_DOCKER_FAIL_RM:-0}" = 1 ] && exit 42
    for argument do name=$argument; done
    case $name in *-mount-init) labels=helper-labels ;; *) labels=container-labels ;; esac
    rm -f "$state/$labels"
    ;;
run)
    name=
    while [ "$#" -gt 0 ]; do
        if [ "$1" = --name ]; then
            name=$2
            shift 2
        else
            shift
        fi
    done
    case $name in
    *-mount-init)
        printf 'true|%s\n' "${FAKE_DOCKER_SESSION:-}" >"$state/helper-labels"
        [ "${FAKE_DOCKER_FAIL_INIT:-0}" = 1 ] && exit 44
        ;;

    *)
        printf '%s' "$name" >"$state/container-name"
        printf 'true|%s\n' "${FAKE_DOCKER_SESSION:-}" >"$state/container-labels"
        [ "${FAKE_DOCKER_FAIL_RUN:-0}" = 1 ] && exit 125
        ;;
    esac
    exit 0
    ;;
volume)
    case "${2-}" in
    exists)
        [ -f "$state/volumes" ] || exit 1
        grep -Fx "$3" "$state/volumes" >/dev/null
        ;;
    ls)
        [ -f "$state/volumes" ] && cat "$state/volumes" || true
        ;;
    inspect)
        volume=
        formatted=false
        format=''
        shift 2
        while [ "$#" -gt 0 ]; do
            if [ "$1" = --format ]; then
                formatted=true
                format=$2
                shift 2
            else
                volume=$1
                shift
            fi
        done
        [ -n "$volume" ]
        [ -f "$state/volumes" ]
        grep -Fx "$volume" "$state/volumes" >/dev/null
        if [ "$formatted" = true ]; then
            case $format in
            *Mountpoint*) printf '/daemon/volumes/%s/_data\n' "$volume" ;;
            *attachment-backing*) case $volume in *-backing) echo true ;; *) echo '<no value>' ;; esac ;;
            *)
                if [ "$volume" = "${FAKE_DOCKER_FOREIGN_VOLUME:-}" ]; then
                    echo 'true|someone-else'
                else
                    printf 'true|%s\n' "${FAKE_DOCKER_SESSION:-}"
                fi
                ;;
            esac
        fi
        ;;
    create)
        volume=
        for argument do volume=$argument; done
        [ -n "$volume" ]
        touch "$state/volumes"
        if ! grep -Fx "$volume" "$state/volumes" >/dev/null 2>&1; then
            printf '%s\n' "$volume" >>"$state/volumes"
        fi
        printf '%s\n' "$volume"
        ;;
    rm)
        [ "${FAKE_DOCKER_FAIL_VOLUME_RM:-0}" = 1 ] && exit 43
        for argument do volume=$argument; done
        grep -Fxv "$volume" "$state/volumes" >"$state/remaining" || true
        mv "$state/remaining" "$state/volumes"
        ;;
    *)
        exit 2
        ;;
    esac
    ;;
*)
    exit 2
    ;;
esac
"#,
    );
    root
}

#[cfg(unix)]
fn execute_with_fake_docker(
    environment: &tempfile::TempDir,
    command: &CommandSpec,
    extra_env: &[(&str, &str)],
) -> CommandOutput {
    let mut command = command.clone();
    let home = environment.path().join("home");
    let bin = environment.path().join("bin");
    let path = std::env::var("PATH").unwrap_or_default();
    command
        .env
        .insert("HOME".to_owned(), home.to_string_lossy().into_owned());
    command.env.insert(
        "PATH".to_owned(),
        format!("{}:{path}", bin.to_string_lossy()),
    );
    for &(key, value) in extra_env {
        command.env.insert(key.to_owned(), value.to_owned());
    }
    ProcessExecutor.execute(&command).unwrap()
}

#[cfg(unix)]
fn fake_temporary_storage_environment() -> tempfile::TempDir {
    let environment = fake_docker_environment();
    mj_core::test_hooks::install_fake_command(
        &environment.path().join("bin"),
        "podman",
        "#!/bin/sh\nexec docker \"$@\"\n",
    );
    environment
}

#[cfg(unix)]
fn temporary_storage_launch(engine: &str, name: &str, mounts: &[AdditionalMount]) -> CommandSpec {
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        image: "fake:image".to_owned(),
        pull_policy: ImagePullPolicy::Never,
        extra_run_args: Vec::new(),
        workspace_storage: PodmanWorkspaceStorage::PodmanVolume,
        build_cache: None,
    };
    match engine {
        "podman" => podman_container_run(
            &template,
            name,
            SESSION,
            "test-instance",
            mounts,
            None,
            "/workspace",
        ),
        "docker" => docker_container_run(
            &template,
            name,
            SESSION,
            "test-instance",
            mounts,
            "/workspace",
        ),
        _ => unreachable!(),
    }
    .unwrap()
}

#[cfg(unix)]
fn temporary_storage_locator(engine: &str, name: &str) -> TargetLocator {
    match engine {
        "podman" => TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name.to_owned(),
            workspace_storage: PodmanWorkspaceLocator::Volume {
                name: format!("{name}-workspace"),
            },
        },
        "docker" => TargetLocator::LocalDocker {
            borrowed_from: None,
            container_id: name.to_owned(),
        },
        _ => unreachable!(),
    }
}

#[cfg(unix)]
#[test]
fn native_temporary_storage_is_initialized_and_cleanup_is_repeatable() {
    for engine in ["podman", "docker"] {
        let environment = fake_temporary_storage_environment();
        let name = resource_name(SESSION).unwrap();
        let command = temporary_storage_launch(engine, &name, &[]);
        let state = environment.path().join("home/fake-docker");
        let env = [("FAKE_DOCKER_SESSION", SESSION)];
        let output = execute_with_fake_docker(&environment, &command, &env);
        assert_eq!(
            output.status,
            0,
            "{engine}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert!(state.join("tmp-initialized").exists());
        assert!(
            std::fs::read_to_string(state.join("volumes"))
                .unwrap()
                .lines()
                .any(|volume| volume == format!("{name}-tmp"))
        );

        let close = close_plan(&temporary_storage_locator(engine, &name), SESSION).unwrap();
        for _ in 0..2 {
            for command in close.scripts() {
                let output = execute_with_fake_docker(&environment, command, &env);
                assert_eq!(
                    output.status,
                    0,
                    "{engine}: {}",
                    String::from_utf8_lossy(&output.stderr)
                );
            }
        }
        assert!(!state.join("container-labels").exists());
        assert_eq!(std::fs::read_to_string(state.join("volumes")).unwrap(), "");
        let invocations = std::fs::read_to_string(state.join("invocations")).unwrap();
        assert!(invocations.contains("chown 0:0 /tmp; chmod 1777 /tmp"));
        let uses_recorded_podman_user =
            engine == "podman" && invocations.contains(&format!("exec {name} sh -c"));
        let uses_explicit_docker_user = engine == "docker" && invocations.contains("exec --user 0");
        assert!(
            uses_recorded_podman_user || uses_explicit_docker_user,
            "{engine}: {invocations}"
        );
        assert!(
            invocations.find("rm --force").unwrap()
                < invocations.find("volume rm --force").unwrap()
        );
    }
}

#[test]
fn temporary_storage_guidance_uses_the_actual_container_mount() {
    let name = resource_name(SESSION).unwrap();
    let locator = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: name.clone(),
        workspace_storage: Default::default(),
    };
    for (mount, expected) in [
        (
            serde_json::json!([{"Name": format!("{name}-tmp"), "Destination": "/tmp", "RW": true}]),
            true,
        ),
        (serde_json::json!([]), false),
        (
            serde_json::json!([{"Name": "custom-volume", "Destination": "/tmp", "RW": true}]),
            false,
        ),
    ] {
        let executor = PodmanPreflightExecutor::with_outputs([podman_output(mount.to_string())]);
        assert_eq!(
            inspect_container_storage(&locator, &[], &executor)
                .unwrap()
                .managed_temporary_volume,
            expected
        );
    }
    let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 1,
        stdout: Vec::new(),
        stderr: b"container unavailable".to_vec(),
    }]);
    assert!(
        inspect_container_storage(&locator, &[], &executor)
            .unwrap_err()
            .to_string()
            .contains("container unavailable")
    );
}

#[cfg(unix)]
#[test]
fn failed_launch_removes_temporary_storage_only_after_container_removal() {
    for engine in ["podman", "docker"] {
        for (failure, status) in [("FAKE_DOCKER_FAIL_RUN", 125), ("FAKE_DOCKER_FAIL_EXEC", 45)] {
            for retain_container in [false, true] {
                let environment = fake_temporary_storage_environment();
                let name = resource_name(SESSION).unwrap();
                let command = temporary_storage_launch(engine, &name, &[]);
                let output = execute_with_fake_docker(
                    &environment,
                    &command,
                    &[
                        ("FAKE_DOCKER_SESSION", SESSION),
                        (failure, "1"),
                        (
                            "FAKE_DOCKER_FAIL_RM",
                            if retain_container { "1" } else { "0" },
                        ),
                    ],
                );
                assert_eq!(
                    output.status,
                    status,
                    "{engine}: {}",
                    String::from_utf8_lossy(&output.stderr)
                );
                let state = environment.path().join("home/fake-docker");
                assert_eq!(state.join("container-labels").exists(), retain_container);
                let volumes = std::fs::read_to_string(state.join("volumes")).unwrap();
                assert_eq!(
                    volumes
                        .lines()
                        .any(|volume| volume == format!("{name}-tmp")),
                    retain_container
                );
                if retain_container {
                    assert!(String::from_utf8_lossy(&output.stderr).contains("retained"));
                    assert!(
                        !std::fs::read_to_string(state.join("invocations"))
                            .unwrap()
                            .contains("volume rm")
                    );
                } else {
                    assert!(volumes.is_empty(), "{engine}: {volumes}");
                }
            }
        }
    }
}

#[cfg(unix)]
#[test]
fn temporary_storage_refuses_foreign_volumes_during_launch_and_cleanup() {
    for engine in ["podman", "docker"] {
        let environment = fake_temporary_storage_environment();
        let name = resource_name(SESSION).unwrap();
        let volume = format!("{name}-tmp");
        let state = environment.path().join("home/fake-docker");
        std::fs::write(state.join("volumes"), format!("{volume}\n")).unwrap();
        let env = [
            ("FAKE_DOCKER_SESSION", SESSION),
            ("FAKE_DOCKER_FOREIGN_VOLUME", volume.as_str()),
        ];
        let output = execute_with_fake_docker(
            &environment,
            &temporary_storage_launch(engine, &name, &[]),
            &env,
        );
        assert_ne!(output.status, 0);
        assert!(String::from_utf8_lossy(&output.stderr).contains("foreign"));
        assert!(!state.join("container-labels").exists());
        assert!(
            !std::fs::read_to_string(state.join("invocations"))
                .unwrap()
                .lines()
                .any(|line| line.starts_with("run "))
        );
        let close = close_plan(&temporary_storage_locator(engine, &name), SESSION).unwrap();
        let failure = close
            .scripts()
            .iter()
            .map(|command| execute_with_fake_docker(&environment, command, &env))
            .find(|output| output.status != 0)
            .unwrap();
        assert!(String::from_utf8_lossy(&failure.stderr).contains("foreign"));
        assert_eq!(
            std::fs::read_to_string(state.join("volumes")).unwrap(),
            format!("{volume}\n")
        );
    }
}

#[cfg(unix)]
#[test]
fn an_explicit_tmp_attachment_is_not_replaced_or_reinitialized() {
    for engine in ["podman", "docker"] {
        let environment = fake_temporary_storage_environment();
        let name = resource_name(SESSION).unwrap();
        let mount = AdditionalMount {
            source: "/host/scratch".into(),
            destination: "/tmp".into(),
            access: MountAccess::Ro,
        };
        let output = execute_with_fake_docker(
            &environment,
            &temporary_storage_launch(engine, &name, &[mount]),
            &[("FAKE_DOCKER_SESSION", SESSION)],
        );
        assert_eq!(
            output.status,
            0,
            "{engine}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        let state = environment.path().join("home/fake-docker");
        assert!(!state.join("tmp-initialized").exists());
        let volumes = std::fs::read_to_string(state.join("volumes")).unwrap_or_default();
        assert!(!volumes.contains(&format!("{name}-tmp")));
    }
}

#[cfg(unix)]
#[test]
fn retiring_a_podman_generation_preserves_the_destination_temporary_volume() {
    let environment = fake_temporary_storage_environment();
    let name = resource_name(SESSION).unwrap();
    let destination = move_resource_name(SESSION, "tmp-destination").unwrap();
    let state = environment.path().join("home/fake-docker");
    let env = [("FAKE_DOCKER_SESSION", SESSION)];
    let output = execute_with_fake_docker(
        &environment,
        &temporary_storage_launch("podman", &name, &[]),
        &env,
    );
    assert_eq!(output.status, 0);
    let destination_volume = format!("{destination}-tmp");
    let mut volumes = std::fs::read_to_string(state.join("volumes")).unwrap();
    volumes.push_str(&format!("{destination_volume}\n"));
    std::fs::write(state.join("volumes"), volumes).unwrap();
    let close =
        retire_move_target_plan(&temporary_storage_locator("podman", &name), SESSION).unwrap();
    for command in close.scripts() {
        let output = execute_with_fake_docker(&environment, command, &env);
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }
    assert_eq!(
        std::fs::read_to_string(state.join("volumes")).unwrap(),
        format!("{destination_volume}\n")
    );
}

#[cfg(unix)]
#[test]
#[ignore = "requires a cached session-base image and a host that permits perf; optionally set MJ_PERF_TEST_HOST for SSH"]
fn podman_session_container_can_record_perf_samples() {
    assert!(
        mj_core::config::instance_name().is_some(),
        "use MJ_INSTANCE=perfmon-regression"
    );
    let ssh = std::env::var("MJ_PERF_TEST_HOST")
        .ok()
        .map(|destination| SshTarget {
            destination,
            ssh_args: vec!["-o".into(), "BatchMode=yes".into()],
            os: Default::default(),
        });
    let session = mj_core::state::new_session_id().unwrap();
    let name = resource_name(&session).unwrap();
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        image: "ghcr.io/brokkai/mjolnir/session-base:latest".into(),
        pull_policy: ImagePullPolicy::Never,
        extra_run_args: vec![],
        workspace_storage: PodmanWorkspaceStorage::ContainerLayer,
        build_cache: None,
    };
    let locator = match &ssh {
        Some(ssh) => TargetLocator::SshPodman {
            ssh: ssh.clone(),
            container_id: name.clone(),
            workspace_storage: PodmanWorkspaceLocator::ContainerLayer,
            borrowed_from: None,
        },
        None => TargetLocator::LocalPodman {
            container_id: name.clone(),
            workspace_storage: PodmanWorkspaceLocator::ContainerLayer,
            borrowed_from: None,
        },
    };
    let result = (|| -> Result<()> {
        execute_checked(
            &ProcessExecutor,
            &podman_container_run(
                &template,
                &name,
                &session,
                "test-instance",
                &[],
                ssh.as_ref(),
                "/workspace",
            )?,
        )?;
        let script = r#"set -eu
work='i=0; while [ "$i" -lt 500000 ]; do i=$((i+1)); done'
perf stat -- sh -c "$work"
perf record -q -F 99 -g -o /tmp/mj-perf.data -- sh -c "$work"
perf script -i /tmp/mj-perf.data > /tmp/mj-perf.txt
test -s /tmp/mj-perf.txt
"#;
        execute_checked(
            &ProcessExecutor,
            &locator_command(
                SshTrafficClass::Control,
                &locator,
                vec!["sh".into(), "-c".into(), script.into()],
            ),
        )?;
        Ok(())
    })();
    for command in close_plan(&locator, &session).unwrap().scripts() {
        execute_checked(&ProcessExecutor, command).unwrap();
    }
    result.unwrap();
}

#[cfg(unix)]
#[test]
#[ignore = "requires rootless Podman with runc installed, a cached session-base image, and MJ_INSTANCE=tmp1212"]
fn podman_temporary_volume_is_native_and_writable_by_root_in_default_namespace() {
    assert_eq!(mj_core::config::instance_name().as_deref(), Some("tmp1212"));
    let runc_conf = tempfile::NamedTempFile::new().unwrap();
    std::fs::write(runc_conf.path(), "[engine]\nruntime = \"runc\"\n").unwrap();
    let runtimes = [
        None,
        // Hard-won: #1246: Podman passed `nocopy` to runc, which rejects options on bind mounts.
        Some(runc_conf.path()),
    ];
    for (runtime_conf, storage) in runtimes.into_iter().flat_map(|conf| {
        [
            PodmanWorkspaceStorage::ContainerLayer,
            PodmanWorkspaceStorage::PodmanVolume,
        ]
        .map(|storage| (conf, storage))
    }) {
        let with_runtime = |mut command: CommandSpec| {
            if let Some(conf) = runtime_conf {
                command.env.insert(
                    "CONTAINERS_CONF_OVERRIDE".to_owned(),
                    conf.to_string_lossy().into_owned(),
                );
            }
            command
        };
        if runtime_conf.is_some() {
            let info = ProcessExecutor
                .execute(&with_runtime(CommandSpec::new(
                    "podman",
                    ["info", "--format", "{{.Host.OCIRuntime.Name}}"],
                )))
                .unwrap();
            assert_eq!(String::from_utf8_lossy(&info.stdout).trim(), "runc");
        }
        let session = mj_core::state::new_session_id().unwrap();
        let name = resource_name(&session).unwrap();
        let template = ContainerTemplate {
            gpus: None,
            shm_size: None,
            image: "ghcr.io/brokkai/mjolnir/session-base:latest".to_owned(),
            pull_policy: ImagePullPolicy::Never,
            extra_run_args: vec![],
            workspace_storage: storage,
            build_cache: None,
        };
        let locator = TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: name.clone(),
            workspace_storage: podman_workspace_locator_named(&template, &name).unwrap(),
        };
        let result = (|| -> Result<()> {
            execute_checked(
                &ProcessExecutor,
                &with_runtime(podman_container_run(
                    &template,
                    &name,
                    &session,
                    "test-instance",
                    &[],
                    None,
                    "/workspace",
                )?),
            )?;
            let script = "set -eu; test \"$(id -u)\" = 0; test \"$(id -g)\" = 0; test \"$(stat -c %a /tmp)\" = 1777; test \"$(stat -c %u /tmp)\" = 0; test \"$(stat -f -c %T /tmp)\" != overlayfs; awk '$5 == \"/tmp\" { print; found=1 } END { exit !found }' /proc/self/mountinfo; dd if=/dev/zero of=/tmp/payload bs=131072 count=2 status=none; test \"$(stat -c %s /tmp/payload)\" = 262144";
            execute_checked(
                &ProcessExecutor,
                &with_runtime(container_exec("podman", &name, ["sh", "-c", script])),
            )?;
            ensure!(
                inspect_container_storage(&locator, &[], &ProcessExecutor)?
                    .managed_temporary_volume,
                "managed temporary mount is missing"
            );
            Ok(())
        })();
        let cleanup = close_plan(&locator, &session).unwrap();
        for command in cleanup.scripts() {
            execute_checked(&ProcessExecutor, &with_runtime(command.clone())).unwrap();
        }
        result.unwrap();
        assert!(cleanup_target_is_confirmed_absent(&locator, &session, &ProcessExecutor).unwrap());
    }
}

/// An agent walks a build's parent chain and kills it, which reaches the
/// container's PID 1. The container must survive, and its stop signal must be
/// one PID 1 cannot ignore, or every stop and removal waits out the grace
/// period. The stop signal is checked rather than timed: a loaded host makes
/// removal slow either way.
// Hard-won: #1303: an agent's kill of PID 1 stopped the session container
#[cfg(unix)]
#[test]
#[ignore = "requires rootless Podman and a cached session-base image"]
fn podman_session_container_survives_signals_sent_to_pid_1() {
    let session = mj_core::state::new_session_id().unwrap();
    let name = resource_name(&session).unwrap();
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        image: "ghcr.io/brokkai/mjolnir/session-base:latest".to_owned(),
        pull_policy: ImagePullPolicy::Never,
        extra_run_args: vec![],
        workspace_storage: Default::default(),
        build_cache: None,
    };
    let locator = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: name.clone(),
        workspace_storage: podman_workspace_locator_named(&template, &name).unwrap(),
    };
    let inspect = |name: &str, format: &str| -> String {
        let output = ProcessExecutor
            .execute(&CommandSpec::new(
                "podman",
                ["inspect", name, "--format", format],
            ))
            .unwrap();
        String::from_utf8_lossy(&output.stdout).trim().to_owned()
    };
    let result = (|| -> Result<()> {
        execute_checked(
            &ProcessExecutor,
            &podman_container_run(
                &template,
                &name,
                &session,
                "test-instance",
                &[],
                None,
                "/workspace",
            )?,
        )?;
        let stop_signal = inspect(&name, "{{.Config.StopSignal}}");
        ensure!(
            matches!(stop_signal.as_str(), "SIGKILL" | "KILL" | "9"),
            "stop signal is {stop_signal:?}; stop and removal would wait out the grace period"
        );
        for signal in ["TERM", "HUP"] {
            execute_checked(
                &ProcessExecutor,
                &container_exec("podman", &name, ["sh", "-c", &format!("kill -{signal} 1")]),
            )?;
            std::thread::sleep(Duration::from_secs(2));
            let state = inspect(&name, "{{.State.Status}}");
            ensure!(
                state == "running",
                "container is {state:?} after kill -{signal} 1"
            );
        }
        Ok(())
    })();
    let cleanup = close_plan(&locator, &session).unwrap();
    for command in cleanup.scripts() {
        execute_checked(&ProcessExecutor, command).unwrap();
    }
    result.unwrap();
    assert!(cleanup_target_is_confirmed_absent(&locator, &session, &ProcessExecutor).unwrap());
}

#[cfg(unix)]
fn seed_docker_cleanup_state(environment: &tempfile::TempDir, name: &str) {
    let home = environment.path().join("home");
    let state = home.join("fake-docker");
    let overlay = home.join(".cache/mjolnir/docker-overlays").join(name);
    let clone_cache = home.join(".cache/mjolnir/git/sessions").join(SESSION);
    std::fs::create_dir_all(&overlay).unwrap();
    std::fs::create_dir_all(&clone_cache).unwrap();
    std::fs::write(overlay.join(".hel-session"), format!("{SESSION}\n")).unwrap();
    std::fs::write(state.join("container-labels"), format!("true|{SESSION}\n")).unwrap();
    std::fs::write(state.join("volumes"), "mj-volume-one\nmj-volume-two\n").unwrap();
    assert_eq!(
        std::fs::read_to_string(overlay.join(".hel-session")).unwrap(),
        format!("{SESSION}\n")
    );
    assert_eq!(
        std::fs::read_to_string(state.join("container-labels")).unwrap(),
        format!("true|{SESSION}\n")
    );
}

#[cfg(unix)]
#[test]
fn docker_cleanup_preserves_owned_state_when_container_removal_fails() {
    let environment = fake_docker_environment();
    let name = resource_name(SESSION).unwrap();
    seed_docker_cleanup_state(&environment, &name);
    let home = environment.path().join("home");
    let state = home.join("fake-docker");
    let overlay = home.join(".cache/mjolnir/docker-overlays").join(&name);
    let clone_cache = home.join(".cache/mjolnir/git/sessions").join(SESSION);
    let close = close_plan(
        &TargetLocator::LocalDocker {
            borrowed_from: None,
            container_id: name,
        },
        SESSION,
    )
    .unwrap();

    let output = execute_with_fake_docker(
        &environment,
        &close.scripts()[0],
        &[("FAKE_DOCKER_FAIL_RM", "1")],
    );
    assert_ne!(output.status, 0);
    assert!(
        overlay.exists(),
        "overlay was removed after container removal failed"
    );
    assert!(
        clone_cache.exists(),
        "clone cache was removed after container removal failed"
    );
    assert_eq!(
        std::fs::read_to_string(state.join("container-labels")).unwrap(),
        format!("true|{SESSION}\n")
    );
    assert_eq!(
        std::fs::read_to_string(state.join("volumes")).unwrap(),
        "mj-volume-one\nmj-volume-two\n"
    );
}

#[cfg(unix)]
#[test]
fn docker_overlay_run_rollback_removes_owned_mj_directory_after_run_failure() {
    let environment = fake_docker_environment();
    let name = resource_name(SESSION).unwrap();
    let home = environment.path().join("home");
    let state = home.join("fake-docker");
    let lower = tempfile::tempdir().unwrap();
    std::fs::write(lower.path().join("original.txt"), b"lower\n").unwrap();
    let command = docker_container_run(
        &ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "fake:image".to_owned(),
            pull_policy: ImagePullPolicy::Never,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        },
        &name,
        SESSION,
        "test-instance",
        &[AdditionalMount {
            source: lower.path().to_path_buf(),
            destination: PathBuf::from("/mnt/cache"),
            access: crate::targets::MountAccess::Cow,
        }],
        "/workspace",
    )
    .unwrap();

    let output = execute_with_fake_docker(
        &environment,
        &command,
        &[
            ("FAKE_DOCKER_FAIL_RUN", "1"),
            ("FAKE_DOCKER_SESSION", SESSION),
        ],
    );
    assert_eq!(
        output.status,
        125,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(
        !home
            .join(".cache/mjolnir/docker-overlays")
            .join(&name)
            .exists(),
        "failed Docker run left its owned overlay backing directory"
    );
    assert!(!state.join("container-labels").exists());
    assert_eq!(std::fs::read_to_string(state.join("volumes")).unwrap(), "");
    let invocations = std::fs::read_to_string(state.join("invocations")).unwrap();
    assert!(invocations.contains(&format!("--label dev.mj.session={SESSION}")));
    assert!(invocations.contains("--label dev.mj.managed=true"));
}

#[test]
fn close_rejects_broad_or_mismatched_targets() {
    let broad = TargetLocator::SshBare {
        worker_id: None,
        ssh: ssh(),
        workspace: ".local/share/hel/workspaces".to_owned(),
    };
    assert!(close_plan(&broad, SESSION).is_err());
    let mismatch = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: "hel-someone-abcdef".to_owned(),
        workspace_storage: Default::default(),
    };
    assert!(close_plan(&mismatch, SESSION).is_err());
    let root = TargetLocator::SshBare {
        worker_id: None,
        ssh: ssh(),
        workspace: "/".to_owned(),
    };
    assert!(close_plan(&root, SESSION).is_err());
}

#[test]
fn bundle_rejects_traversal_and_duplicate_destinations() {
    let mut invalid = bundle();
    invalid.repositories[0].destination = "../escape".to_owned();
    assert!(invalid.validate().is_err());
    let mut duplicate = bundle();
    duplicate.repositories[1].destination = "app".to_owned();
    assert!(duplicate.validate().is_err());
}

struct FakeExecutor {
    seen: RefCell<Vec<CommandSpec>>,
    fail_at: Option<usize>,
}

struct StageRecordingExecutor {
    events: RefCell<Vec<(ProvisionStage, bool)>>,
    active: RefCell<BTreeSet<ProvisionStage>>,
    fail: bool,
}

impl CommandExecutor for StageRecordingExecutor {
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
        assert!(
            self.active.borrow().contains(&ProvisionStage::RecoveryCopy),
            "controlled recovery work must run inside its stage scope"
        );
        if self.fail {
            anyhow::bail!("controlled recovery work failed")
        }
        Ok(CommandOutput {
            status: 0,
            stdout: Vec::new(),
            stderr: Vec::new(),
        })
    }

    fn stage_started(&self, stage: ProvisionStage) {
        self.active.borrow_mut().insert(stage.clone());
        self.events.borrow_mut().push((stage, true));
    }

    fn stage_finished(&self, stage: ProvisionStage) {
        assert!(
            self.active.borrow_mut().remove(&stage),
            "stage finished without a matching start"
        );
        self.events.borrow_mut().push((stage, false));
    }
}

#[test]
fn scoped_stage_reports_completion_after_controlled_success() {
    let executor = StageRecordingExecutor {
        events: RefCell::new(Vec::new()),
        active: RefCell::new(BTreeSet::new()),
        fail: false,
    };
    {
        let _stage = ProvisionStageGuard::new(&executor, ProvisionStage::RecoveryCopy);
        executor
            .execute(&CommandSpec::new("capture", std::iter::empty::<String>()))
            .unwrap();
        assert!(
            executor
                .active
                .borrow()
                .contains(&ProvisionStage::RecoveryCopy)
        );
    }
    assert!(executor.active.borrow().is_empty());
    assert_eq!(
        executor.events.into_inner(),
        vec![
            (ProvisionStage::RecoveryCopy, true),
            (ProvisionStage::RecoveryCopy, false)
        ]
    );
}

#[test]
fn scoped_stage_reports_completion_after_controlled_error() {
    let executor = StageRecordingExecutor {
        events: RefCell::new(Vec::new()),
        active: RefCell::new(BTreeSet::new()),
        fail: true,
    };
    let result = {
        let _stage = ProvisionStageGuard::new(&executor, ProvisionStage::RecoveryCopy);
        executor.execute(&CommandSpec::new("capture", std::iter::empty::<String>()))
    };
    assert!(result.is_err());
    assert!(executor.active.borrow().is_empty());
    assert_eq!(
        executor.events.into_inner(),
        vec![
            (ProvisionStage::RecoveryCopy, true),
            (ProvisionStage::RecoveryCopy, false)
        ]
    );
}

impl CommandExecutor for FakeExecutor {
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
        let index = self.seen.borrow().len();
        self.seen.borrow_mut().push(command.clone());
        Ok(CommandOutput {
            status: i32::from(self.fail_at == Some(index)),
            stdout: vec![],
            stderr: b"failure".to_vec(),
        })
    }
}

#[test]
fn executor_stops_at_first_failed_command() {
    let executor = FakeExecutor {
        seen: RefCell::new(vec![]),
        fail_at: Some(1),
    };
    let plan = CommandPlan {
        description: "test".to_owned(),
        commands: vec![
            CommandSpec::new("one", std::iter::empty::<String>()).purpose("one"),
            CommandSpec::new("two", std::iter::empty::<String>()).purpose("two"),
            CommandSpec::new("three", std::iter::empty::<String>()).purpose("three"),
        ],
    };
    assert!(plan.execute(&executor).is_err());
    assert_eq!(executor.seen.borrow().len(), 2);
}

/// A `Sync` counterpart to [`FakeExecutor`], usable with
/// [`CommandPlan::execute_concurrent`].
struct SyncFakeExecutor {
    seen: Mutex<Vec<CommandSpec>>,
    fail_at: Option<usize>,
}

impl CommandExecutor for SyncFakeExecutor {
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
        let mut seen = self.seen.lock().unwrap();
        let index = seen.len();
        seen.push(command.clone());
        Ok(CommandOutput {
            status: i32::from(self.fail_at == Some(index)),
            stdout: vec![],
            stderr: b"failure".to_vec(),
        })
    }
}

/// Blocks every command on a barrier sized to the batch, so this only
/// returns if [`CommandPlan::execute_concurrent`] actually starts the
/// whole batch before any command in it completes.
struct BarrierExecutor {
    seen: Mutex<Vec<CommandSpec>>,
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
        self.seen.lock().unwrap().push(command.clone());
        self.barrier.wait();
        Ok(CommandOutput {
            status: 0,
            stdout: vec![],
            stderr: vec![],
        })
    }
}

#[test]
fn grouped_commands_run_concurrently() {
    let plan = CommandPlan {
        description: "test".to_owned(),
        commands: vec![
            CommandSpec::new("one", std::iter::empty::<String>())
                .purpose("one")
                .parallel_group(7),
            CommandSpec::new("two", std::iter::empty::<String>())
                .purpose("two")
                .parallel_group(7),
            CommandSpec::new("three", std::iter::empty::<String>())
                .purpose("three")
                .parallel_group(7),
        ],
    };
    let executor = BarrierExecutor {
        seen: Mutex::new(vec![]),
        barrier: Barrier::new(3),
    };

    let outputs = plan.execute_concurrent(&executor).unwrap();

    assert_eq!(outputs.len(), 3);
    assert_eq!(executor.seen.into_inner().unwrap().len(), 3);
}

/// Fails "first" slowly and "third" immediately, so a plan-order failure
/// report (rather than a completion-order one) can only pick "first".
struct OrderSensitiveFailureExecutor {
    seen: Mutex<Vec<CommandSpec>>,
}

impl CommandExecutor for OrderSensitiveFailureExecutor {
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
        self.seen.lock().unwrap().push(command.clone());
        match command.purpose.as_str() {
            "first" => {
                std::thread::sleep(Duration::from_millis(50));
                Ok(CommandOutput {
                    status: 1,
                    stdout: vec![],
                    stderr: b"first failed".to_vec(),
                })
            }
            "third" => Ok(CommandOutput {
                status: 1,
                stdout: vec![],
                stderr: b"third failed".to_vec(),
            }),
            _ => Ok(CommandOutput {
                status: 0,
                stdout: vec![],
                stderr: vec![],
            }),
        }
    }
}

#[test]
fn batch_failure_reports_the_first_in_plan_order_failure_and_blocks_later_commands() {
    let plan = CommandPlan {
        description: "test".to_owned(),
        commands: vec![
            CommandSpec::new("a", std::iter::empty::<String>())
                .purpose("first")
                .parallel_group(3),
            CommandSpec::new("b", std::iter::empty::<String>())
                .purpose("second")
                .parallel_group(3),
            CommandSpec::new("c", std::iter::empty::<String>())
                .purpose("third")
                .parallel_group(3),
            CommandSpec::new("d", std::iter::empty::<String>()).purpose("fourth"),
        ],
    };
    let executor = OrderSensitiveFailureExecutor {
        seen: Mutex::new(vec![]),
    };

    let error = plan.execute_concurrent(&executor).unwrap_err();

    assert!(
        error.to_string().starts_with("first failed with status 1"),
        "expected the plan-order failure (\"first\"), got: {error}"
    );
    let seen = executor.seen.into_inner().unwrap();
    assert_eq!(
        seen.len(),
        3,
        "the whole failing batch starts even though it fails"
    );
    assert!(
        !seen.iter().any(|command| command.purpose == "fourth"),
        "a command after a failed batch must not start"
    );
}

#[test]
fn failure_before_a_batch_prevents_the_batch_from_starting() {
    let plan = CommandPlan {
        description: "test".to_owned(),
        commands: vec![
            CommandSpec::new("gate", std::iter::empty::<String>()).purpose("gate"),
            CommandSpec::new("a", std::iter::empty::<String>())
                .purpose("batch-a")
                .parallel_group(9),
            CommandSpec::new("b", std::iter::empty::<String>())
                .purpose("batch-b")
                .parallel_group(9),
        ],
    };
    let executor = SyncFakeExecutor {
        seen: Mutex::new(vec![]),
        fail_at: Some(0),
    };

    assert!(plan.execute_concurrent(&executor).is_err());
    assert_eq!(
        executor.seen.into_inner().unwrap().len(),
        1,
        "a batch must not start once an earlier command has already failed"
    );
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
fn cancellable_executor_terminates_a_running_process() {
    let cancelled = Arc::new(AtomicBool::new(false));
    let executor = CancellableProcessExecutor::new(cancelled.clone());
    let cancel = std::thread::spawn(move || {
        std::thread::sleep(Duration::from_millis(50));
        cancelled.store(true, Ordering::Release);
    });
    let started = std::time::Instant::now();
    let error = executor
        .execute(&CommandSpec::new("sh", ["-c", "sleep 30"]).purpose("test cancellable process"))
        .unwrap_err();
    cancel.join().unwrap();
    assert!(error.to_string().contains("operation cancelled"));
    assert!(started.elapsed() < Duration::from_secs(2));
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
fn cancellable_executor_enforces_its_inline_deadline() {
    let executor = CancellableProcessExecutor::with_timeout(Duration::from_millis(50));
    let started = std::time::Instant::now();

    let error = executor
        .execute(
            &CommandSpec::new("sh", ["-c", "sleep 30"]).purpose("test bounded process execution"),
        )
        .unwrap_err();

    assert_eq!(
        error.to_string(),
        "timed out after 0.05 s while test bounded process execution"
    );
    assert!(started.elapsed() < Duration::from_secs(2));
}

#[test]
#[cfg_attr(windows, ignore = "#1297: runs sh, du or touch on the controller")]
fn bounded_executor_times_out_naming_the_probe_and_still_runs_the_next_one() {
    let executor = BoundedProcessExecutor::new(Duration::from_secs(1));
    let started = std::time::Instant::now();

    let error = executor
        .execute(&CommandSpec::new("sh", ["-c", "sleep 30"]).purpose("check a wedged prerequisite"))
        .unwrap_err();

    assert!(started.elapsed() < Duration::from_secs(5));
    let message = error.to_string();
    assert!(message.contains("`sh`"), "{message}");
    assert!(
        message.contains("check a wedged prerequisite"),
        "the timeout must name the probe that hung: {message}"
    );
    let timed_out = error
        .downcast_ref::<CommandTimedOut>()
        .expect("a probe timeout is a typed CommandTimedOut so callers can tell it apart");
    assert_eq!(timed_out.purpose, "check a wedged prerequisite");

    // Each command gets its own deadline, so one hung probe does not
    // cancel every probe that follows it.
    let output = executor
        .execute(&CommandSpec::new("sh", ["-c", "printf ready"]).purpose("check the next one"))
        .unwrap();
    assert_eq!(output.status, 0);
    assert_eq!(output.stdout, b"ready");
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
fn cancellable_executor_interrupts_a_blocked_stdin_pipe() {
    let cancelled = Arc::new(AtomicBool::new(false));
    let executor = CancellableProcessExecutor::new(cancelled.clone());
    let cancel = std::thread::spawn(move || {
        std::thread::sleep(Duration::from_millis(50));
        cancelled.store(true, Ordering::Release);
    });
    let mut input = std::io::Cursor::new(vec![0_u8; 16 * 1024 * 1024]);
    let started = std::time::Instant::now();

    let error = executor
        .execute_with_stdin(
            &CommandSpec::new("sh", ["-c", "sleep 30"])
                .purpose("test cancellation while streaming"),
            &mut input,
        )
        .unwrap_err();

    cancel.join().unwrap();
    assert!(error.to_string().contains("operation cancelled"));
    assert!(started.elapsed() < Duration::from_secs(2));
}

#[test]
fn bootstrap_probes_at_remote_container_boundary() {
    let plan = bootstrap_probe_plan(
        ExecutionBoundary::SshContainer {
            engine: "podman",
            ssh: &ssh(),
            container_id: "abcdef012345",
        },
        HarnessProbe {
            executable: "codex",
            version_args: &["--version"],
            bridge_executable: Some("codex-acp"),
        },
    )
    .unwrap();
    assert_eq!(plan.commands.len(), 3);
    assert!(
        plan.commands[0]
            .args
            .last()
            .unwrap()
            .contains("'podman' 'exec' '-i' 'abcdef012345' 'codex' '--version'")
    );
}

fn ssh_docker_template() -> TargetTemplate {
    TargetTemplate::SshDocker {
        ssh: ssh(),
        container: ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "ubuntu:24.04".into(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        },
    }
}

#[test]
fn ssh_docker_provisions_overlay_mounts_and_streams_secret_without_local_docker() {
    let template = ssh_docker_template();
    let mount = AdditionalMount {
        source: PathBuf::from("/srv/source with 'quotes'"),
        destination: PathBuf::from("/mnt/source"),
        access: crate::targets::MountAccess::Cow,
    };
    let mut plan = provision_plan(
        &template,
        SESSION,
        "test-instance",
        &bundle(),
        &[mount],
        None,
    )
    .unwrap();
    assert!(plan.commands.iter().all(|command| command.program == "ssh"));
    let create = &plan.commands[0];
    assert!(create.creates_target);
    let remote = create.args.last().unwrap();
    assert!(remote.contains("docker volume create"));
    assert!(remote.contains("--pull=missing"));
    assert!(remote.contains(&posix_quote("/srv/source with 'quotes'")));
    assert!(!remote.contains("podman"), "{remote}");
    plan.provide_target_environment_secret(&template, "MJ_TEST_SECRET", "secret-value")
        .unwrap();
    let create = &plan.commands[0];
    assert!(!create.args.iter().any(|arg| arg.contains("secret-value")));
    assert!(!format!("{create:?}").contains("secret-value"));
    assert!(
        create
            .args
            .last()
            .unwrap()
            .contains("read -r MJ_TEST_SECRET")
    );
}

fn ssh_apple_container_template() -> TargetTemplate {
    TargetTemplate::SshAppleContainer {
        ssh: ssh(),
        container: ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "example.invalid/agent:latest".into(),
            pull_policy: ImagePullPolicy::Auto,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        },
    }
}

/// Apple's runtime keeps its VM disk image on the host that runs it, so a
/// remote session is the local one with every command sent over SSH, and
/// nothing is run here.
#[test]
fn ssh_apple_container_provisions_with_container_run_over_ssh_only() {
    let template = ssh_apple_container_template();
    let plan = provision_plan(&template, SESSION, "test-instance", &bundle(), &[], None).unwrap();
    assert!(!plan.commands.is_empty());
    assert!(plan.commands.iter().all(|command| command.program == "ssh"));
    let create = plan
        .commands
        .iter()
        .find(|command| command.creates_target)
        .expect("a command creates the container");
    let remote = create.args.last().unwrap();
    assert!(remote.contains("'container' 'run'"), "{remote}");
    assert!(!remote.contains("podman"), "{remote}");
    assert!(!remote.contains("docker"), "{remote}");
    assert_eq!(plan.commands[0].program, "ssh");
}

#[test]
fn ssh_apple_container_closes_the_container_and_snapshot_over_ssh() {
    let locator = TargetLocator::SshAppleContainer {
        borrowed_from: None,
        ssh: ssh(),
        container_id: resource_name(SESSION).unwrap(),
    };
    let plan = close_plan(&locator, SESSION).unwrap();
    let command = &plan.scripts()[0];
    assert_eq!(command.program, "ssh");
    let remote = command.args.last().unwrap();
    assert!(remote.contains("container rm --force"), "{remote}");
    // Hard-won: 946dc3fc0: the close script called `container` inside `sh -c` without the Mac's system PATH.
    assert!(
        remote.starts_with("'/bin/sh' '-c' ") && remote.contains("path_helper"),
        "the close script runs under the Mac's system PATH: {remote}"
    );
    assert!(
        remote.contains("git/sessions/$2"),
        "removing the shared cache names the session snapshot: {remote}"
    );
    assert!(
        remote.contains(&format!(" '{SESSION}' ")),
        "the session id the snapshot is named after is passed to the script: {remote}"
    );
}

#[test]
fn ssh_apple_container_absence_is_confirmed_on_the_remote_host() {
    let locator = TargetLocator::SshAppleContainer {
        borrowed_from: None,
        ssh: ssh(),
        container_id: resource_name(SESSION).unwrap(),
    };
    let executor = PodmanPreflightExecutor::with_outputs([podman_output("")]);
    assert!(
        cleanup_target_is_confirmed_absent(&locator, SESSION, &executor).unwrap(),
        "no listed container means the target is absent"
    );
    assert_eq!(executor.seen.borrow()[0].program, "ssh");
    assert_eq!(
        executor.seen.borrow()[0].args.last().unwrap(),
        &mj_core::targets::remote_command_line(&[
            "container".into(),
            "list".into(),
            "--all".into(),
            "--quiet".into(),
        ])
    );

    let executor = PodmanPreflightExecutor::with_outputs([podman_output(format!(
        "{}\n",
        resource_name(SESSION).unwrap()
    ))]);
    assert!(
        !cleanup_target_is_confirmed_absent(&locator, SESSION, &executor).unwrap(),
        "a listed container means the target is still present"
    );
}

#[test]
fn ssh_apple_container_smoke_runs_and_removes_a_disposable_container_remotely() {
    let plan = setup_smoke_plan(&ssh_apple_container_template(), SESSION).unwrap();
    assert!(plan.commands.iter().all(|command| command.program == "ssh"));
    assert!(
        plan.commands.iter().any(|command| command
            .args
            .last()
            .unwrap()
            .contains("'container' 'run'"))
    );
    assert!(
        plan.commands.iter().any(|command| command
            .args
            .last()
            .unwrap()
            .contains("'container' 'rm'"))
    );
}

#[test]
fn ssh_docker_darwin_smoke_uses_a_read_only_home_directory_attachment() {
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output("Darwin\n"),
        podman_output("/Users/dev/.mj-docker-overlay-smoke-test123\n"),
        podman_output(""),
        podman_output(""),
        podman_output(""),
        podman_output(""),
        podman_output(""),
    ]);
    let mode = run_setup_smoke_test(&ssh_docker_template(), SESSION, &executor).unwrap();
    assert!(matches!(mode, Some(DockerAttachmentMode::ReadOnly { .. })));
    let seen = executor.seen.borrow();
    assert_eq!(seen.len(), 7);
    let command = |index: usize| seen[index].args.last().unwrap();
    assert!(command(0).contains("uname -s"));
    assert!(command(1).contains("$HOME/.mj-docker-overlay-smoke-"));
    assert!(!command(1).contains("/tmp"));
    assert!(
        command(2)
            .contains("/Users/dev/.mj-docker-overlay-smoke-test123:/mnt/hel-overlay-smoke:ro")
    );
    assert!(command(3).contains("! printf"));
    assert!(
        command(6).contains("rm")
            && command(6).contains("/Users/dev/.mj-docker-overlay-smoke-test123")
    );
}

#[test]
fn ssh_docker_smoke_attempts_cleanup_after_probe_failure_and_preserves_lower_on_cleanup_failure() {
    let fail = || CommandOutput {
        status: 1,
        stdout: vec![],
        stderr: b"injected failure".to_vec(),
    };
    let executor = PodmanPreflightExecutor::with_outputs([
        podman_output("Linux\nDocker Engine - Community\n"),
        podman_output("/tmp/mj-docker-overlay-smoke.test123\n"),
        podman_output(""),
        fail(),
        fail(),
    ]);
    let error = run_setup_smoke_test(&ssh_docker_template(), SESSION, &executor).unwrap_err();
    assert!(format!("{error:#}").contains("cleanup also failed"));
    let seen = executor.seen.borrow();
    assert_eq!(seen.len(), 5);
    assert!(seen[4].args.last().unwrap().contains("docker rm --force"));
    assert!(
        !seen
            .iter()
            .any(|command| command.args.last().unwrap().starts_with("'rm'"))
    );
}

#[test]
fn ssh_docker_absence_does_not_hide_unavailable_daemon() {
    let locator = TargetLocator::SshDocker {
        borrowed_from: None,
        ssh: ssh(),
        container_id: resource_name(SESSION).unwrap(),
    };
    for (status, expected) in [(0, Some(true)), (1, Some(false)), (2, None)] {
        let executor = PodmanPreflightExecutor::with_outputs([CommandOutput {
            status,
            stdout: vec![],
            stderr: vec![],
        }]);
        let result = cleanup_target_is_confirmed_absent(&locator, SESSION, &executor);
        assert_eq!(result.ok(), expected);
        assert_eq!(executor.seen.borrow()[0].program, "ssh");
    }
}

#[cfg(unix)]
#[test]
fn docker_attachment_init_failure_stops_helper_and_removes_backing_storage() {
    let environment = fake_docker_environment();
    let name = resource_name(SESSION).unwrap();
    let command = docker_container_run(
        &ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "fake:image".to_owned(),
            pull_policy: ImagePullPolicy::Never,
            extra_run_args: vec![],
            workspace_storage: Default::default(),
        },
        &name,
        SESSION,
        "test-instance",
        &[AdditionalMount {
            source: PathBuf::from("/macOS/private temp/source"),
            destination: PathBuf::from("/mnt/cache"),
            access: crate::targets::MountAccess::Cow,
        }],
        "/workspace",
    )
    .unwrap();
    let output = execute_with_fake_docker(
        &environment,
        &command,
        &[
            ("FAKE_DOCKER_FAIL_INIT", "1"),
            ("FAKE_DOCKER_SESSION", SESSION),
        ],
    );
    assert_eq!(
        output.status,
        44,
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let state = environment.path().join("home/fake-docker");
    assert!(!state.join("helper-labels").exists());
    assert!(!state.join("container-labels").exists());
    assert_eq!(std::fs::read_to_string(state.join("volumes")).unwrap(), "");
}

#[cfg(unix)]
#[test]
#[ignore = "requires a running Docker daemon and cached session-base image"]
fn docker_vm_attachment_shares_source_isolates_writes_and_cleans_up() {
    let source = docker_overlay_smoke_directory(cfg!(target_os = "macos")).unwrap();
    let session = format!(
        "vm-test-{}",
        source
            .path()
            .file_name()
            .unwrap()
            .to_string_lossy()
            .trim_start_matches('.')
    );
    let name = resource_name(&session).unwrap();
    let payload = vec![b'x'; 256 * 1024];
    std::fs::write(source.path().join("payload"), &payload).unwrap();
    // Exercise the image's default user without assuming its UID equals macOS's.
    std::fs::set_permissions(source.path(), std::fs::Permissions::from_mode(0o777)).unwrap();
    std::fs::set_permissions(
        source.path().join("payload"),
        std::fs::Permissions::from_mode(0o666),
    )
    .unwrap();
    std::os::unix::fs::symlink("payload", source.path().join("link")).unwrap();
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ghcr.io/brokkai/mjolnir/session-base:latest".to_owned(),
        pull_policy: ImagePullPolicy::Never,
        extra_run_args: vec![],
        workspace_storage: Default::default(),
    };
    let result = (|| -> Result<()> {
        let create = docker_container_run(
            &template,
            &name,
            &session,
            "test-instance",
            &[AdditionalMount {
                source: source.path().to_owned(),
                destination: PathBuf::from("/mnt/source"),
                access: crate::targets::MountAccess::Cow,
            }],
            "/workspace",
        )?;
        execute_checked(&ProcessExecutor, &create)?;
        // A file added after launch must remain visible: this is a shared lower,
        // not a copied snapshot.
        std::fs::write(source.path().join("after-launch"), b"shared")?;
        execute_checked(
            &ProcessExecutor,
            &container_exec(
                "docker",
                &name,
                [
                    "sh",
                    "-c",
                    "test \"$(wc -c </mnt/source/payload)\" -eq 262144 && test \"$(cat /mnt/source/after-launch)\" = shared && test -L /mnt/source/link && test \"$(readlink /mnt/source/link)\" = payload && printf changed >/mnt/source/payload && touch /mnt/source/created",
                ],
            ),
        )?;
        ensure!(
            std::fs::read(source.path().join("payload"))? == payload,
            "original data changed"
        );
        ensure!(
            !source.path().join("created").exists(),
            "container wrote into source"
        );
        Ok(())
    })();
    let close = close_plan(
        &TargetLocator::LocalDocker {
            borrowed_from: None,
            container_id: name,
        },
        &session,
    )
    .unwrap();
    for command in close.scripts() {
        execute_checked(&ProcessExecutor, command).unwrap();
    }
    result.unwrap();
    for kind in ["container", "volume"] {
        let output = ProcessExecutor
            .execute(&CommandSpec::new(
                "docker",
                [
                    kind,
                    "ls",
                    "--quiet",
                    "--filter",
                    &format!("label=dev.mj.session={session}"),
                ],
            ))
            .unwrap();
        assert_eq!(output.status, 0);
        assert!(
            output.stdout.is_empty(),
            "leftover {kind}: {}",
            String::from_utf8_lossy(&output.stdout)
        );
    }
    run_setup_smoke_test(
        &TargetTemplate::LocalDocker(template),
        &format!("smoke-{session}"),
        &ProcessExecutor,
    )
    .unwrap();
}

#[cfg(unix)]
#[test]
fn docker_cleanup_retains_backing_volume_when_overlay_removal_fails() {
    let environment = fake_docker_environment();
    let name = resource_name(SESSION).unwrap();
    seed_docker_cleanup_state(&environment, &name);
    let state = environment.path().join("home/fake-docker");
    // List the backing first to prove cleanup follows dependencies, not ls order.
    std::fs::write(
        state.join("volumes"),
        "mj-volume-backing\nmj-volume-overlay\n",
    )
    .unwrap();
    let close = close_plan(
        &TargetLocator::LocalDocker {
            borrowed_from: None,
            container_id: name,
        },
        SESSION,
    )
    .unwrap();
    let output = execute_with_fake_docker(
        &environment,
        &close.scripts()[0],
        &[("FAKE_DOCKER_FAIL_VOLUME_RM", "1")],
    );
    assert_eq!(output.status, 43);
    let invocations = std::fs::read_to_string(state.join("invocations")).unwrap();
    assert!(invocations.contains("volume rm --force mj-volume-overlay"));
    assert!(!invocations.contains("volume rm --force mj-volume-backing"));
    assert_eq!(
        std::fs::read_to_string(state.join("volumes")).unwrap(),
        "mj-volume-backing\nmj-volume-overlay\n"
    );
}

const BORROWED_CHILD: &str = "018f9dd2-a3b4-7c8d-9000-ffffffffffff";

fn borrowed_child_locator() -> TargetLocator {
    TargetLocator::LocalPodman {
        borrowed_from: Some(SESSION.to_owned()),
        container_id: resource_name(SESSION).unwrap(),
        workspace_storage: Default::default(),
    }
}

// Hard-won: #1580: project-memory frames on the Control master blocked every other session's relay RPCs
#[test]
fn project_memory_relay_rides_the_bulk_lane_while_the_live_relay_stays_on_control() {
    // The lane is the only difference: both connect to the same worker proxy.
    let ssh_locators = [
        TargetLocator::SshBare {
            worker_id: None,
            ssh: ssh(),
            workspace: format!(".local/share/hel/workspaces/{SESSION}"),
        },
        TargetLocator::SshPodman {
            borrowed_from: None,
            ssh: ssh(),
            container_id: resource_name(SESSION).unwrap(),
            workspace_storage: Default::default(),
        },
    ];
    for locator in ssh_locators {
        let live = reconnect_plan(&locator, SESSION)
            .unwrap()
            .commands
            .remove(0);
        let mut memory = project_memory_relay_command(&locator, SESSION).unwrap();
        assert_eq!(
            live.ssh_session.as_ref().map(|request| request.class),
            Some(SshTrafficClass::Control)
        );
        assert_eq!(
            memory.ssh_session.as_ref().map(|request| request.class),
            Some(SshTrafficClass::Bulk)
        );
        memory.ssh_session = live.ssh_session.clone();
        assert_eq!(memory, live);
    }
    // A target without SSH has no lane; the same worker proxy is used.
    let local = TargetLocator::LocalBare {
        worker_root: format!("/var/lib/hel/workers/{SESSION}"),
    };
    assert_eq!(
        project_memory_relay_command(&local, SESSION).unwrap(),
        reconnect_plan(&local, SESSION).unwrap().commands.remove(0)
    );
}

#[test]
fn whole_target_plans_refuse_a_borrowed_container() {
    let locator = borrowed_child_locator();
    for error in [
        close_plan(&locator, BORROWED_CHILD).unwrap_err(),
        quiesce_plan(&locator, BORROWED_CHILD).unwrap_err(),
    ] {
        assert!(
            format!("{error:#}").contains("borrowed from another session"),
            "unexpected error: {error:#}"
        );
    }
}

#[test]
fn target_recovery_of_a_borrowed_container_belongs_to_the_owning_session() {
    // A child must not restart the container it borrows, but reporting no
    // plan is not a failure: its own liveness probe and worker restart still
    // have to run.
    assert!(
        target_recovery_plan(&borrowed_child_locator(), BORROWED_CHILD)
            .unwrap()
            .is_none()
    );
}

#[test]
fn per_worker_plans_accept_a_borrowed_container_and_leave_it_alone() {
    let locator = borrowed_child_locator();

    reconnect_plan(&locator, BORROWED_CHILD).expect("a child reconnects through its parent");

    let cleanup = borrowed_worker_cleanup_plan(&locator, BORROWED_CHILD).unwrap();
    assert_eq!(cleanup.scripts().len(), 1);
    let script = cleanup.scripts()[0]
        .args
        .iter()
        .find(|argument| argument.contains("rm -rf"))
        .expect("the cleanup runs a removal script");
    assert!(script.contains(&format!("/var/lib/hel/workers/{BORROWED_CHILD}")));
    assert!(script.contains(&format!("/var/lib/hel/profiles/{BORROWED_CHILD}")));
    assert!(!script.contains(".local/share/hel/profiles/"));
    assert!(
        !script.contains(&format!("/var/lib/hel/workers/{SESSION}")),
        "a child must never remove its parent's worker root: {script}"
    );
    assert!(
        !script.contains("podman rm") && !script.contains("docker rm"),
        "a child must never remove the borrowed container: {script}"
    );
    let ssh_locator = TargetLocator::SshBare {
        ssh: ssh(),
        workspace: format!(".local/share/hel/workspaces/{SESSION}"),
        worker_id: Some(BORROWED_CHILD.into()),
    };
    let cleanup = borrowed_worker_cleanup_plan(&ssh_locator, BORROWED_CHILD).unwrap();
    let command = cleanup.scripts()[0].args.last().unwrap();
    let removal = command
        .lines()
        .find(|line| line.contains("rm -rf --"))
        .unwrap();
    assert!(removal.contains(&format!(".local/share/hel/workers/{BORROWED_CHILD}")));
    assert!(removal.contains(&format!(".local/share/hel/profiles/{BORROWED_CHILD}")));
    assert!(!removal.contains(SESSION));
    assert!(!removal.contains("workspaces"));
    assert!(!removal.contains("/var/lib/hel/profiles/"));
}

#[test]
fn move_destination_generations_have_independent_container_and_volume_ownership() {
    let container = ContainerTemplate {
        gpus: None,
        shm_size: None,
        image: "test:latest".into(),
        pull_policy: ImagePullPolicy::Auto,
        extra_run_args: Vec::new(),
        workspace_storage: PodmanWorkspaceStorage::PodmanVolume,
        build_cache: None,
    };
    let source_name = resource_name(SESSION).unwrap();
    let destination_name = move_resource_name(SESSION, "move-one").unwrap();
    let source_storage = podman_workspace_locator(&container, SESSION).unwrap();
    let destination_storage =
        podman_workspace_locator_named(&container, &destination_name).unwrap();
    assert_ne!(source_storage, destination_storage);
    let plan = provision_plan_named(
        &TargetTemplate::LocalPodman(container),
        SESSION,
        "test-instance",
        &bundle(),
        &[],
        None,
        &destination_name,
        ProvisionOptions::default(),
    )
    .unwrap();
    assert!(plan.commands[0].args.contains(&destination_name));
    assert!(!plan.commands[0].args.contains(&source_name));
    let locator = TargetLocator::LocalPodman {
        container_id: destination_name.clone(),
        workspace_storage: destination_storage,
        borrowed_from: None,
    };
    verify_locator(&locator, SESSION).unwrap();
    assert!(verify_locator(&locator, "other-session").is_err());
    let cleanup = retire_move_target_plan(&locator, SESSION).unwrap();
    assert!(
        cleanup
            .scripts()
            .iter()
            .all(|command| command.stage != Some(ProvisionStage::CleaningCache))
    );
    assert!(cleanup.scripts()[0].args.contains(&destination_name));
    assert!(!cleanup.scripts()[0].args.contains(&source_name));
}

// Hard-won: #1508: a failed process probe was reported as worker death, allowing duplicate boots.
#[cfg(unix)]
#[test]
fn worker_liveness_does_not_report_death_when_the_probe_fails() {
    use std::os::unix::fs::PermissionsExt;
    let workers = tempfile::tempdir().unwrap();
    let root = workers.path().join("0123456789abcdef");
    std::fs::create_dir(&root).unwrap();
    // The root has a `hel`, so a worker could have run there.
    std::fs::write(root.join("hel"), "").unwrap();
    // The staged control worker is what answers: it proves it serves the
    // subcommand (`--help`), then its probe fails.
    let control = std::path::PathBuf::from(control_worker_path(root.to_str().unwrap()));
    std::fs::create_dir_all(control.parent().unwrap()).unwrap();
    std::fs::write(
        &control,
        "#!/bin/sh\ncase \"$*\" in *--help*) exit 0 ;; esac\nprintf 'cannot open the worker lock\\n' >&2\nexit 71\n",
    )
    .unwrap();
    std::fs::set_permissions(&control, std::fs::Permissions::from_mode(0o700)).unwrap();
    let output = std::process::Command::new("sh")
        .args([
            "-c",
            worker_daemon_liveness_script(root.to_str().unwrap()).unstaged_script(),
        ])
        .output()
        .unwrap();
    assert_eq!(output.status.code(), Some(71));
    assert!(output.stdout.is_empty(), "{output:?}");

    // A control worker that was never staged is reported, never read as death.
    std::fs::remove_file(&control).unwrap();
    let output = std::process::Command::new("sh")
        .args([
            "-c",
            worker_daemon_liveness_script(root.to_str().unwrap()).unstaged_script(),
        ])
        .output()
        .unwrap();
    assert_eq!(output.status.code(), Some(WORKER_CONTROL_UNSTAGED_STATUS));
    assert!(output.stdout.is_empty(), "{output:?}");
}

#[cfg(unix)]
#[test]
#[ignore = "requires rootless Podman and cached session-base image"]
fn podman_quiesce_and_remove_succeed_when_dead_exec_conmon_causes_stop_timeout() {
    struct ContainerGuard(String);
    impl Drop for ContainerGuard {
        fn drop(&mut self) {
            let command = CommandSpec::new("podman", ["rm", "--force", "--ignore", &self.0]);
            let _ = ProcessExecutor.execute_cleanup(&command);
        }
    }

    let session = mj_core::state::new_session_id().unwrap();
    let name = resource_name(&session).unwrap();
    let _guard = ContainerGuard(name.clone());

    let run = ProcessExecutor
        .execute(&CommandSpec::new(
            "podman",
            [
                "run",
                "-d",
                "--name",
                &name,
                "--label",
                "dev.mj.managed=true",
                "--label",
                &format!("dev.mj.session={session}"),
                "ghcr.io/brokkai/mjolnir/session-base:latest",
                "sleep",
                "300",
            ],
        ))
        .unwrap();
    assert_eq!(run.status, 0, "{}", String::from_utf8_lossy(&run.stderr));
    let cid = String::from_utf8_lossy(&run.stdout).trim().to_owned();

    let exec = ProcessExecutor
        .execute(&CommandSpec::new(
            "podman",
            ["exec", "-d", &name, "sleep", "300"],
        ))
        .unwrap();
    assert_eq!(exec.status, 0, "{}", String::from_utf8_lossy(&exec.stderr));
    let exec_id = String::from_utf8_lossy(&exec.stdout).trim().to_owned();

    // Give conmon a moment to register, then kill the exec session's conmon
    // and its exec'd process so Podman hits readExecExitCode()'s 5s timeout.
    std::thread::sleep(std::time::Duration::from_millis(500));
    let ps = ProcessExecutor
        .execute(&CommandSpec::new("ps", ["-eo", "pid,comm,args"]))
        .unwrap();
    assert_eq!(ps.status, 0);
    let exec_conmon = String::from_utf8_lossy(&ps.stdout)
        .lines()
        .find(|line| {
            let mut parts = line.split_whitespace();
            let _pid = parts.next();
            let comm = parts.next();
            comm == Some("conmon")
                && line.contains(&cid)
                && line.contains(&exec_id)
                && line.contains(" -e ")
        })
        .and_then(|line| line.split_whitespace().next())
        .expect("exec conmon pid")
        .to_owned();
    let kill_conmon = ProcessExecutor
        .execute(&CommandSpec::new("kill", ["-9", &exec_conmon]))
        .unwrap();
    assert_eq!(kill_conmon.status, 0);

    let kill_exec_proc = ProcessExecutor
        .execute(&CommandSpec::new(
            "podman",
            [
                "exec",
                &name,
                "sh",
                "-c",
                "for p in $(pgrep sleep); do [ \"$p\" != 1 ] && kill -9 \"$p\"; done",
            ],
        ))
        .unwrap();
    assert_eq!(kill_exec_proc.status, 0);

    let locator = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: name.clone(),
        workspace_storage: Default::default(),
    };

    let quiesce = quiesce_plan(&locator, &session).unwrap().unwrap();
    let outputs = quiesce.execute(&ProcessExecutor).unwrap();
    let stderr = String::from_utf8_lossy(&outputs[0].stderr);
    assert!(
        stderr.contains("timed out waiting for file"),
        "expected Podman's exec-exit timeout warning on stderr, got: {stderr}"
    );
    let running = ProcessExecutor
        .execute(&CommandSpec::new(
            "podman",
            [
                "container",
                "inspect",
                "--format",
                "{{.State.Running}}",
                &name,
            ],
        ))
        .unwrap();
    assert_eq!(running.status, 0);
    assert_eq!(String::from_utf8_lossy(&running.stdout).trim(), "false");

    let cleanup = podman_cleanup_plan(&locator, &session, false).unwrap();
    let remove_output = mj_core::targets::checked_command_output(
        &cleanup.commands[0],
        ProcessExecutor.execute(&cleanup.commands[0]).unwrap(),
    )
    .unwrap();
    assert_eq!(remove_output.status, 0);
    let exists = ProcessExecutor
        .execute(&CommandSpec::new("podman", ["container", "exists", &name]))
        .unwrap();
    assert_eq!(exists.status, 1, "container should be absent after removal");
}

/// A `podman` that records what it is asked and answers the way the creation
/// script needs: volumes it created, the image's presence, and the mounts of
/// the container.
#[cfg(unix)]
fn fake_ssh_podman_environment() -> tempfile::TempDir {
    let root = tempfile::tempdir().unwrap();
    let bin = root.path().join("bin");
    std::fs::create_dir_all(&bin).unwrap();
    std::fs::create_dir_all(root.path().join("home/fake-podman")).unwrap();
    mj_core::test_hooks::install_fake_command(
        &bin,
        "podman",
        r#"#!/bin/sh
set -eu
state="$HOME/fake-podman"
printf '%s\n' "$*" >>"$state/invocations"
last=
for argument do last=$argument; done
case "${1-}" in
image)
    case "${FAKE_IMAGE:-present}" in
    present) exit 0 ;;
    absent) exit 1 ;;
    *) echo "engine unavailable" >&2; exit 125 ;;
    esac
    ;;
info)
    exit 0
    ;;
volume)
    case "${2-}" in
    inspect)
        grep -Fx "$last" "$state/volumes" >/dev/null 2>&1 || exit 1
        if [ "$last" = "${FAKE_FOREIGN_VOLUME:-}" ]; then
            echo 'true|someone-else'
        else
            printf 'true|%s\n' "$FAKE_SESSION"
        fi
        ;;
    ls)
        cat "$state/volumes" 2>/dev/null || true
        ;;
    create)
        printf '%s\n' "$last" >>"$state/volumes"
        echo "$last"
        ;;
    rm)
        { grep -Fxv "$last" "$state/volumes" || true; } >"$state/remaining"
        mv "$state/remaining" "$state/volumes"
        ;;
    esac
    ;;
container)
    case "$*" in
    'container ls'*)
        # The engine's listing: ID and name of each container.
        if [ -f "$state/container" ]; then
            printf 'fakeid %s\n' "$(cat "$state/container")"
        fi
        ;;
    *Mounts*)
        printf '[{"Type":"volume","Name":"%s","Destination":"/tmp","RW":true}]\n' "$FAKE_TMP_VOLUME"
        ;;
    *)
        [ -f "$state/container" ] || exit 1
        printf 'true|%s\n' "$FAKE_SESSION"
        ;;
    esac
    ;;
run)
    name=
    while [ "$#" -gt 0 ]; do
        if [ "$1" = --name ]; then name=$2; fi
        shift
    done
    printf '%s' "$name" >"$state/container"
    echo fake-container-id
    ;;
rm)
    rm -f "$state/container"
    ;;
exec)
    case "$*" in
    *'id -u'*) printf '1000:1000' ;;
    *mkdir*) if [ "${FAKE_FAIL_HOME:-0}" = 1 ]; then exit 46; fi ;;
    *HOME*) printf '/home/dev/' ;;
    esac
    ;;
esac
"#,
    );
    root
}

/// The creation command of an SSH Podman session as the host's shell runs it,
/// without the SSH hop.
#[cfg(unix)]
fn run_ssh_podman_creation(
    environment: &tempfile::TempDir,
    name: &str,
    gate: crate::image_pull_gate::LaunchImageGate,
    extra_env: &[(&str, &str)],
) -> CommandOutput {
    let template = ContainerTemplate {
        gpus: None,
        shm_size: None,
        image: "fake:image".to_owned(),
        pull_policy: ImagePullPolicy::Missing,
        extra_run_args: Vec::new(),
        workspace_storage: PodmanWorkspaceStorage::PodmanVolume,
        build_cache: None,
    };
    let command = podman_container_run_gated(
        &template,
        name,
        SESSION,
        "test-instance",
        &[],
        Some(&ssh()),
        "/workspace",
        gate,
    )
    .unwrap();
    assert_eq!(command.program, "ssh");
    let remote = CommandSpec::new("sh", ["-c", command.args.last().unwrap().as_str()]);
    let tmp = format!("{name}-tmp");
    let mut env = vec![("FAKE_SESSION", SESSION), ("FAKE_TMP_VOLUME", tmp.as_str())];
    env.extend_from_slice(extra_env);
    execute_with_fake_docker(environment, &remote, &env)
}

#[cfg(unix)]
fn fake_podman_invocations(environment: &tempfile::TempDir) -> Vec<String> {
    std::fs::read_to_string(environment.path().join("home/fake-podman/invocations"))
        .unwrap_or_default()
        .lines()
        .map(str::to_owned)
        .collect()
}

/// One SSH command creates the container, makes its HOME exist, and reports
/// its mounts, without the engine round trips that only re-check what the
/// script just did (`podman info`, and `volume inspect` after `volume
/// create`).
#[cfg(unix)]
#[test]
fn an_ssh_podman_creation_initializes_home_and_reports_mounts_in_one_command() {
    let environment = fake_ssh_podman_environment();
    let name = resource_name(SESSION).unwrap();
    let output = run_ssh_podman_creation(
        &environment,
        &name,
        crate::image_pull_gate::LaunchImageGate::Exclusive,
        &[],
    );
    assert_eq!(
        output.status,
        0,
        "{} {:#?}",
        String::from_utf8_lossy(&output.stderr),
        fake_podman_invocations(&environment)
    );
    let invocations = fake_podman_invocations(&environment);
    let position = |prefix: &str| {
        invocations
            .iter()
            .position(|line| line.starts_with(prefix))
            .unwrap_or_else(|| panic!("no `{prefix}` in {invocations:#?}"))
    };
    assert!(
        !invocations.iter().any(|line| line == "info"),
        "{invocations:#?}"
    );
    let counted = |prefix: &str| {
        invocations
            .iter()
            .filter(|line| line.starts_with(prefix))
            .count()
    };
    assert_eq!(
        counted("volume inspect"),
        4,
        "an identity check before and after each volume is created"
    );
    assert_eq!(counted("volume create"), 2);
    assert!(position("run ") < position("exec --user 0"));
    assert!(position("exec --user 0") < position("container inspect --format {{json .Mounts}}"));
    assert_eq!(
        invocations.last().unwrap(),
        &format!("container inspect --format {{{{json .Mounts}}}} {name}")
    );

    // The first line is still the container id, and the mounts answer the
    // storage questions a launch asks later without another engine call.
    assert_eq!(
        String::from_utf8_lossy(&output.stdout).lines().next(),
        Some("fake-container-id")
    );
    let observed = creation_observation(&output).expect("the script reports the mounts");
    let locator = TargetLocator::SshPodman {
        ssh: ssh(),
        container_id: name.clone(),
        workspace_storage: PodmanWorkspaceLocator::Volume {
            name: format!("{name}-workspace"),
        },
        borrowed_from: None,
    };
    let executor = PodmanPreflightExecutor::with_outputs([]);
    let storage =
        inspect_container_storage_observed(&locator, &[], Some(&observed), &executor).unwrap();
    assert!(storage.managed_temporary_volume);
    assert!(executor.seen.borrow().is_empty());
}

/// A volume that already exists but is not this session's is never adopted,
/// even though the script no longer re-reads the identity of volumes it just
/// created.
#[cfg(unix)]
#[test]
fn an_ssh_podman_creation_refuses_a_foreign_workspace_volume() {
    let environment = fake_ssh_podman_environment();
    let name = resource_name(SESSION).unwrap();
    let foreign = format!("{name}-workspace");
    let state = environment.path().join("home/fake-podman");
    std::fs::write(state.join("volumes"), format!("{foreign}\n")).unwrap();
    let output = run_ssh_podman_creation(
        &environment,
        &name,
        crate::image_pull_gate::LaunchImageGate::Exclusive,
        &[("FAKE_FOREIGN_VOLUME", foreign.as_str())],
    );
    assert_ne!(output.status, 0);
    assert!(String::from_utf8_lossy(&output.stderr).contains("refusing foreign Podman volume"));
    assert!(
        !fake_podman_invocations(&environment)
            .iter()
            .any(|line| line.starts_with("run ")),
        "no container may start on a foreign volume"
    );
    assert_eq!(
        std::fs::read_to_string(state.join("volumes")).unwrap(),
        format!("{foreign}\n"),
        "the foreign volume survives; only the volume this script made is removed"
    );
}

/// Another process can create a volume of the same name between the script's
/// failed `volume inspect` and its `volume create`; the engine then succeeds
/// without applying the labels. The script must read the identity back, for the
/// workspace volume and the temporary volume alike.
#[cfg(unix)]
#[test]
fn an_ssh_podman_creation_refuses_a_volume_created_by_someone_else_during_the_race() {
    let name = resource_name(SESSION).unwrap();
    for (volume, message) in [
        (
            format!("{name}-workspace"),
            "Podman volume {volume} does not carry the expected Mjolnir identity",
        ),
        (
            format!("{name}-tmp"),
            "refusing foreign podman temporary volume {volume}",
        ),
    ] {
        let environment = fake_ssh_podman_environment();
        // The volume is absent when the script first looks, and carries
        // someone else's labels once the script's `volume create` returns.
        let output = run_ssh_podman_creation(
            &environment,
            &name,
            crate::image_pull_gate::LaunchImageGate::Exclusive,
            &[("FAKE_FOREIGN_VOLUME", volume.as_str())],
        );
        assert_ne!(output.status, 0, "{volume}");
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert!(
            stderr.contains(&message.replace("{volume}", &volume)),
            "{stderr}"
        );
        assert!(
            !fake_podman_invocations(&environment)
                .iter()
                .any(|line| line.starts_with("run ")),
            "no container may start on {volume}"
        );
    }
}

/// HOME initialization is part of creation: when it fails, the container and
/// the volumes the script made are removed, as for a failed start.
#[cfg(unix)]
#[test]
fn a_failed_home_initialization_rolls_back_the_ssh_podman_creation() {
    let environment = fake_ssh_podman_environment();
    let name = resource_name(SESSION).unwrap();
    let output = run_ssh_podman_creation(
        &environment,
        &name,
        crate::image_pull_gate::LaunchImageGate::Exclusive,
        &[("FAKE_FAIL_HOME", "1")],
    );
    assert_eq!(output.status, 46);
    assert!(creation_observation(&output).is_none());
    let state = environment.path().join("home/fake-podman");
    assert!(
        !state.join("container").exists(),
        "the container is removed"
    );
    assert_eq!(std::fs::read_to_string(state.join("volumes")).unwrap(), "");
}

/// A creation that may not download its image reports an absent image before
/// it creates anything, and tells that apart from the engine failing.
#[cfg(unix)]
#[test]
fn a_creation_that_may_not_pull_reports_an_absent_image_before_creating_anything() {
    use crate::image_pull_gate::{LaunchImageGate, image_is_missing};
    let name = resource_name(SESSION).unwrap();

    let environment = fake_ssh_podman_environment();
    let absent = run_ssh_podman_creation(
        &environment,
        &name,
        LaunchImageGate::SharedPullOnMiss,
        &[("FAKE_IMAGE", "absent")],
    );
    assert!(image_is_missing(&absent), "{absent:?}");
    assert_eq!(
        fake_podman_invocations(&environment),
        ["image exists fake:image"],
        "nothing may be created for an absent image"
    );

    let environment = fake_ssh_podman_environment();
    let broken = run_ssh_podman_creation(
        &environment,
        &name,
        LaunchImageGate::SharedPullOnMiss,
        &[("FAKE_IMAGE", "broken")],
    );
    assert_eq!(broken.status, 125);
    assert!(!image_is_missing(&broken));
    assert!(String::from_utf8_lossy(&broken.stderr).contains("engine unavailable"));

    let environment = fake_ssh_podman_environment();
    let present =
        run_ssh_podman_creation(&environment, &name, LaunchImageGate::SharedPullOnMiss, &[]);
    assert_eq!(present.status, 0);
    let invocations = fake_podman_invocations(&environment);
    let run = invocations
        .iter()
        .find(|line| line.starts_with("run "))
        .unwrap();
    assert!(run.contains("--pull=never"), "{run}");
}

/// Runs an SSH command's remote line in a local shell whose `PATH` holds the
/// test's fake `podman`, and records the commands and notices.
#[cfg(unix)]
struct LocalShellExecutor<'a> {
    environment: &'a tempfile::TempDir,
    env: Vec<(&'static str, String)>,
    seen: RefCell<Vec<CommandSpec>>,
    notices: RefCell<Vec<String>>,
}

#[cfg(unix)]
impl CommandExecutor for LocalShellExecutor<'_> {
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
        self.seen.borrow_mut().push(command.clone());
        let remote = CommandSpec::new("sh", ["-c", command.args.last().unwrap().as_str()]);
        let env = self
            .env
            .iter()
            .map(|(key, value)| (*key, value.as_str()))
            .collect::<Vec<_>>();
        Ok(execute_with_fake_docker(self.environment, &remote, &env))
    }

    fn notify_notice(&self, notice: &str) {
        self.notices.borrow_mut().push(notice.to_owned());
    }
}

/// A launch on an SSH Podman host asks one SSH command whether the host is
/// reachable and which cgroup limits its engine can enforce. The answers come
/// through the real probe script, so a failing `podman info` stays distinct
/// from a failing connection, and the engine is asked on every launch.
#[cfg(unix)]
#[test]
fn the_ssh_podman_launch_preflight_asks_one_command_and_keeps_the_engines_failures_apart() {
    let environment = tempfile::tempdir().unwrap();
    let bin = environment.path().join("bin");
    std::fs::create_dir_all(&bin).unwrap();
    std::fs::create_dir_all(environment.path().join("home")).unwrap();
    mj_core::test_hooks::install_fake_command(
        &bin,
        "podman",
        r#"#!/bin/sh
[ "$*" = "info --format json" ] || exit 2
if [ -n "${FAKE_INFO_FAILS:-}" ]; then
    echo "$FAKE_INFO_FAILS" >&2
    exit 125
fi
printf '%s\n' "$FAKE_INFO"
"#,
    );
    let executor = |env: Vec<(&'static str, String)>| LocalShellExecutor {
        environment: &environment,
        env,
        seen: RefCell::new(Vec::new()),
        notices: RefCell::new(Vec::new()),
    };
    let host = ImageHost::SshPodman(ssh());
    let requested = |_: CgroupLimit| true;

    // Delegation without cpu and memory: the limits are dropped and reported.
    let delegated = executor(vec![(
        "FAKE_INFO",
        r#"{"host":{"cgroupVersion":"v2","cgroupControllers":["pids"]}}"#.to_owned(),
    )]);
    let cgroups = verify_ssh_podman_launch(&ssh(), &delegated).unwrap();
    assert_eq!(delegated.seen.borrow().len(), 1);
    assert_eq!(
        delegated.seen.borrow()[0].args[..4],
        ["-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes"]
    );
    let dropped = unenforceable_container_limits(&host, Some(cgroups), requested, &delegated);
    assert_eq!(dropped, [CgroupLimit::Cpu, CgroupLimit::Memory]);
    assert_eq!(delegated.seen.borrow().len(), 1, "the report is reused");
    assert!(delegated.notices.borrow()[0].contains("cannot enforce session cpu and memory"));

    // The engine fails: the launch keeps its limits and says why, after one
    // command, not two.
    let failing = executor(vec![(
        "FAKE_INFO_FAILS",
        "cannot connect to podman".to_owned(),
    )]);
    let cgroups = verify_ssh_podman_launch(&ssh(), &failing).unwrap();
    let dropped = unenforceable_container_limits(&host, Some(cgroups), requested, &failing);
    assert!(dropped.is_empty());
    assert_eq!(failing.seen.borrow().len(), 1);
    let notices = failing.notices.borrow();
    assert!(
        notices[0].contains("Could not read cgroup capabilities")
            && notices[0]
                .contains("`podman info` failed with status 125: cannot connect to podman"),
        "{notices:?}"
    );

    // ssh itself fails: the reachability message, not an engine one.
    let unreachable = PodmanPreflightExecutor::with_outputs([CommandOutput {
        status: 255,
        stdout: Vec::new(),
        stderr: b"Host key verification failed.".to_vec(),
    }]);
    let error = verify_ssh_podman_launch(&ssh(), &unreachable).unwrap_err();
    assert_eq!(
        error.to_string(),
        "SSH connectivity test failed for dev@example.test with status 255: Host key verification failed."
    );
}

// Hard-won: #1708: Podman returned exit 1 for a broken rootless namespace and live sessions were discarded.
#[cfg(unix)]
#[test]
fn podman_runtime_failure_is_not_resource_absence() {
    const ID: &str = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef";
    let root = tempfile::tempdir().unwrap();
    let bin = root.path().join("bin");
    std::fs::create_dir_all(&bin).unwrap();
    // `exists` always answers 1 and `info` always passes: the namespace has
    // recovered between the calls a health-check-after-the-fact design makes.
    // Only the single listing, which fails when the engine cannot answer, may
    // decide presence.
    mj_core::test_hooks::install_fake_command(
        &bin,
        "podman",
        r#"#!/bin/sh
printf '%s\n' "$*" >>"$MJ_PODMAN_TEST_LOG"
n=$MJ_PODMAN_TEST_NAME
case "$1 $2" in
    'container exists'|'volume exists') exit 1 ;;
    'info ') exit 0 ;;
    'container ls'|'volume ls')
        case $MJ_PODMAN_TEST_MODE in
            broken)
                echo 'invalid internal status: could not find any running process' >&2
                exit 1 ;;
            live)
                if [ "$2" = ls ] && [ "$1" = container ]; then
                    printf '%s other,%s\n' "$MJ_PODMAN_TEST_ID" "$n"
                else
                    printf '%s\n%s-tmp\n' "$n-workspace" "$n"
                fi ;;
            sibling)
                if [ "$1" = container ]; then
                    printf '%s %s-move-0123456789abcdef\n' "$MJ_PODMAN_TEST_ID" "$n"
                else
                    printf '%s-workspace-old\n' "$n"
                fi ;;
        esac
        exit 0 ;;
    'container inspect')
        case "$*" in
            *State.Running*) echo false ;;
            *) printf 'true|%s\n' "$MJ_PODMAN_TEST_SESSION" ;;
        esac
        exit 0 ;;
    'volume inspect') printf 'true|%s\n' "$MJ_PODMAN_TEST_SESSION"; exit 0 ;;
    'stop '*|'rm '*|'volume rm') exit 0 ;;
    *) echo 'unexpected Podman test invocation' >&2; exit 90 ;;
esac
"#,
    );
    let name = resource_name(SESSION).unwrap();
    let locator = TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: name.clone(),
        workspace_storage: PodmanWorkspaceLocator::Volume {
            name: format!("{name}-workspace"),
        },
    };
    let recovery = target_recovery_plan(&locator, SESSION).unwrap().unwrap();
    let absence = super::cleanup::podman_absence_command(
        None,
        &name,
        match &locator {
            TargetLocator::LocalPodman {
                workspace_storage, ..
            } => workspace_storage,
            _ => unreachable!(),
        },
        SESSION,
    );
    let quiesce = quiesce_plan(&locator, SESSION).unwrap().unwrap();
    let cleanup = podman_cleanup_plan(&locator, SESSION, false).unwrap();
    let calls = root.path().join("calls");
    let run = |command: &CommandSpec, mode: &str| {
        let mut command = command.clone();
        command
            .env
            .insert("PATH".into(), format!("{}:/usr/bin:/bin", bin.display()));
        for (key, value) in [
            ("MJ_PODMAN_TEST_LOG", calls.display().to_string()),
            ("MJ_PODMAN_TEST_SESSION", SESSION.into()),
            ("MJ_PODMAN_TEST_NAME", name.clone()),
            ("MJ_PODMAN_TEST_ID", ID.into()),
            ("MJ_PODMAN_TEST_MODE", mode.into()),
        ] {
            command.env.insert(key.into(), value);
        }
        ProcessExecutor.execute(&command).unwrap().status
    };
    let log = || std::fs::read_to_string(&calls).unwrap_or_default();
    let cleanup_statuses =
        |mode: &str| -> Vec<i32> { cleanup.commands.iter().map(|c| run(c, mode)).collect() };

    // A failed listing is unknown everywhere, including post-stop/remove
    // verification and the storage steps, and nothing is removed.
    assert_eq!(run(&recovery.exists, "broken"), 125);
    assert_eq!(run(&absence, "broken"), 2);
    assert_ne!(run(&quiesce.commands[0], "broken"), 0);
    assert!(cleanup_statuses("broken").iter().any(|status| *status != 0));
    assert!(!log().lines().any(|line| {
        line.starts_with("volume rm") || line.starts_with("rm ") || line.starts_with("stop ")
    }));

    // The listing shows live resources while `exists` still says 1 and `info`
    // is healthy: they are present, whether the locator is the name or an ID.
    assert_eq!(run(&recovery.exists, "live"), 0);
    let mut by_id = recovery.exists.clone();
    *by_id.args.last_mut().unwrap() = ID[..12].to_owned();
    assert_eq!(run(&by_id, "live"), 0);
    assert_eq!(run(&absence, "live"), 1);
    assert_eq!(run(&quiesce.commands[0], "live"), 0);
    assert_ne!(
        run(&cleanup.commands[0], "live"),
        0,
        "the fake keeps listing the container after rm"
    );
    // Storage steps remove only volumes the listing shows, after an owner check.
    assert!(cleanup.commands.len() > 2);
    for command in &cleanup.commands[1..] {
        assert_eq!(run(command, "live"), 0);
    }
    assert!(log().lines().any(|line| line.starts_with("volume rm")));

    // A sibling generation (`<name>-move-…`) is not this container.
    assert_eq!(run(&recovery.exists, "sibling"), 1);
    assert_eq!(run(&absence, "sibling"), 0);

    // Healthy and truly absent is accepted.
    assert_eq!(run(&recovery.exists, "empty"), 1);
    assert_eq!(run(&absence, "empty"), 0);
    assert_eq!(run(&quiesce.commands[0], "empty"), 0);
    assert!(cleanup_statuses("empty").iter().all(|status| *status == 0));
}

#[test]
fn host_bare_cleanup_only_removes_owned_roots_and_rejects_unsafe_paths() {
    let worker = format!("/old/data/workers/{SESSION}");
    let profile = format!("/old/data/profiles/{SESSION}");
    let locator = TargetLocator::SshHostBare {
        ssh: ssh(),
        data_root: "/old/data".into(),
    };
    let plan = close_plan(&locator, SESSION).unwrap();
    let script = plan.scripts()[0].args.last().unwrap();
    let deletion = script
        .lines()
        .find(|line| line.starts_with("rm -rf -- "))
        .unwrap();
    assert_eq!(
        deletion.replace("'\\''", "'"),
        format!(
            "rm -rf -- {} {}",
            posix_quote(&worker),
            posix_quote(&profile)
        )
    );
    assert!(script.find("worker stop --kill --root").unwrap() < script.find("rm -rf --").unwrap());
    assert!(!script.contains("/srv/project"));
    assert!(
        reconnect_plan(&locator, SESSION).unwrap().commands[0]
            .args
            .last()
            .unwrap()
            .contains(&format!("{worker}/hel"))
    );
    assert_eq!(workspace_root(&locator, None, SESSION), worker);
    for invalid in ["relative", "/", "/old/../escape"] {
        let bad = TargetLocator::SshHostBare {
            ssh: ssh(),
            data_root: invalid.into(),
        };
        assert!(close_plan(&bad, SESSION).is_err());
    }
    #[cfg(unix)]
    {
        use std::os::unix::ffi::OsStringExt;
        let bad = TargetLocator::SshHostBare {
            ssh: ssh(),
            data_root: std::ffi::OsString::from_vec(b"/old/\xff".to_vec()).into(),
        };
        assert!(close_plan(&bad, SESSION).is_err());
    }
}

#[test]
fn container_gpu_and_shm_engine_arguments() {
    for engine in ["podman", "docker"] {
        for gpus in ["all", "0,2"] {
            let template = ContainerTemplate {
                image: "test:1".into(),
                pull_policy: ImagePullPolicy::Missing,
                extra_run_args: vec![],
                workspace_storage: Default::default(),
                build_cache: None,
                gpus: Some(gpus.into()),
                shm_size: Some("16g".into()),
            };
            let args = container_run_args(
                engine,
                &template,
                "container-name",
                SESSION,
                "test-instance",
                &[],
                None,
                "/workspace",
                true,
            )
            .unwrap();
            let expected = container::container_gpu_args(
                engine,
                &mj_core::config::parse_container_gpus(gpus).unwrap(),
            )
            .unwrap();
            assert!(
                args.windows(expected.len())
                    .any(|window| window == expected)
            );
            assert!(
                args.windows(2)
                    .any(|window| window == ["--shm-size", "17179869184"])
            );
            assert!(
                container_run_args(
                    "container",
                    &template,
                    "container-name",
                    SESSION,
                    "test-instance",
                    &[],
                    None,
                    "/workspace",
                    true
                )
                .is_err()
            );
        }
    }
    use mj_core::config::parse_container_gpus;
    let all = parse_container_gpus("all").unwrap();
    let selected = parse_container_gpus("0,2").unwrap();
    assert_eq!(
        container::container_gpu_args("podman", &all).unwrap(),
        [
            "--device",
            "nvidia.com/gpu=all",
            "--label",
            "dev.mj.container-gpus=all"
        ]
    );
    assert_eq!(
        container::container_gpu_args("podman", &selected).unwrap(),
        [
            "--device",
            "nvidia.com/gpu=0",
            "--device",
            "nvidia.com/gpu=2",
            "--label",
            "dev.mj.container-gpus=0,2"
        ]
    );
    assert_eq!(
        container::container_gpu_args("docker", &selected).unwrap(),
        [
            "--gpus",
            "\"device=0,2\"",
            "--label",
            "dev.mj.container-gpus=0,2"
        ]
    );
    assert_eq!(
        container::container_shm_size_args("docker", 1024).unwrap(),
        ["--shm-size", "1024"]
    );
    assert!(container::container_gpu_args("container", &all).is_err());
    assert!(container::container_shm_size_args("docker", 0).is_err());
    assert!(
        mj_core::targets::cdi_gpu_remediation_hint("CDI: nvidia.com/gpu not found")
            .contains("nvidia-ctk")
    );
    assert_eq!(mj_core::targets::cdi_gpu_remediation_hint("unrelated"), "");
}
