use super::*;
use crate::targets::{CommandOutput, CommandSpec};
use mj_core::config::DEFAULT_WORKSPACE_PREFIX;

fn ssh_machine(host: &str) -> Machine {
    Machine::Ssh {
        ssh: SshConnection {
            host: host.to_owned(),
            user: Some("dev".to_owned()),
            identity_file: None,
            extra_args: vec![],
            os: Default::default(),
        },
        workspace_prefix: DEFAULT_WORKSPACE_PREFIX.into(),
        build_cache: None,
    }
}

fn found(kind: RuntimeKind, status: CheckStatus) -> RuntimeProbe {
    RuntimeProbe {
        kind,
        status,
        detail: String::new(),
        remediation: None,
    }
}

/// What a probe of `machine` found: a worker platform and Docker, no Podman.
fn answered(machine_id: &str, machine: &Machine) -> MachineProbe {
    MachineProbe {
        machine_id: mj_core::config::MachineId::new(machine_id).unwrap(),
        machine: machine.clone(),
        outcome: MachineProbeOutcome::Answered(vec![
            found(RuntimeKind::Bare, CheckStatus::Ready),
            found(RuntimeKind::Podman, CheckStatus::Fixable),
            found(RuntimeKind::Docker, CheckStatus::Ready),
        ]),
    }
}

/// The probe runs outside the configuration lock and the decision inside it,
/// so what a probe found reaches the file only for a machine that is still
/// the host that was probed, only for the kinds it does not run yet, and
/// only once however many clients probe it.
#[test]
fn probed_runtimes_are_added_once_and_only_to_the_machine_that_was_probed() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let builder = ssh_machine("builder.example.test");
    let moved = ssh_machine("moved.example.test");
    let busy = ssh_machine("busy.example.test");
    Config::update_to(&path, |config| {
        config
            .machines
            .insert(MachineId::new("builder").unwrap(), builder.clone());
        config
            .machines
            .insert(MachineId::new("moved").unwrap(), moved.clone());
        config
            .machines
            .insert(MachineId::new("busy").unwrap(), busy.clone());
        // An existing runtime takes the id the bare runtime would like.
        config
            .targets
            .insert("builder".into(), TargetTemplate::LocalBare);
        Ok(())
    })
    .unwrap();
    let probes = [
        answered("builder", &builder),
        answered("moved", &moved),
        answered("busy", &busy),
    ];

    // While they were probed, one machine moved to another host and another
    // gained its Podman runtime from a different client, which it keeps.
    Config::update_to(&path, |config| {
        config.machines.insert(
            MachineId::new("moved").unwrap(),
            ssh_machine("elsewhere.example.test"),
        );
        let (id, podman) = machine_runtime("busy", &busy, RuntimeKind::Podman).unwrap();
        config.targets.insert(id, podman);
        Ok(())
    })
    .unwrap();

    let added = add_machine_runtimes(&path, &probes, &|| false).unwrap();
    assert_eq!(
        added
            .into_iter()
            .map(|(machine, runtimes)| (machine, runtimes.into_keys().collect()))
            .collect::<BTreeMap<_, Vec<_>>>(),
        BTreeMap::from([
            (
                mj_core::config::MachineId::new("builder").unwrap(),
                vec!["builder-2".to_owned(), "builder-docker".to_owned()]
            ),
            (
                mj_core::config::MachineId::new("busy").unwrap(),
                vec!["busy".to_owned(), "busy-docker".to_owned()]
            ),
        ])
    );
    let text = std::fs::read_to_string(&path).unwrap();
    for (id, kind) in [("builder-2", "bare"), ("builder-docker", "docker")] {
        let table = text
            .split(&format!("[targets.{id}]\n"))
            .nth(1)
            .unwrap_or_else(|| panic!("{id} is written:\n{text}"));
        let table = table.split("\n[").next().unwrap();
        assert!(table.contains(&format!("kind = \"{kind}\"")), "{table}");
        assert!(table.contains("machine = \"builder\""), "{table}");
    }
    let config = Config::load_from(&path).unwrap();
    assert_eq!(
        config
            .machine_runtimes(&mj_core::config::MachineId::new("moved").unwrap())
            .count(),
        0
    );
    assert_eq!(
        config
            .machine_runtimes(&mj_core::config::MachineId::new("busy").unwrap())
            .map(|(id, _)| id)
            .collect::<Vec<_>>(),
        ["busy", "busy-docker", "busy-podman"]
    );

    // A second client's probe of the same machine adds nothing and leaves
    // the file as it is.
    assert!(
        add_machine_runtimes(&path, &probes, &|| false)
            .unwrap()
            .is_empty()
    );
    assert_eq!(std::fs::read_to_string(&path).unwrap(), text);
}

/// A remote host played by this machine's own `sh`: the SSH command's remote
/// command line runs locally with stub programs first on `PATH`, so the real
/// batch script, its quoting and its framing are what is tested.
#[cfg(unix)]
struct ShellHost {
    stubs: tempfile::TempDir,
    ssh_calls: std::cell::Cell<usize>,
}

#[cfg(unix)]
impl ShellHost {
    fn new(stubs: &[(&str, &str)]) -> Self {
        use std::os::unix::fs::PermissionsExt;
        let directory = tempfile::tempdir().unwrap();
        for (name, body) in stubs {
            let path = directory.path().join(name);
            std::fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
        }
        Self {
            stubs: directory,
            ssh_calls: Default::default(),
        }
    }
}

#[cfg(unix)]
impl CommandExecutor for ShellHost {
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
        self.ssh_calls.set(self.ssh_calls.get() + 1);
        let remote = command.args.last().unwrap();
        let mut local = CommandSpec::new("/bin/sh", ["-c", remote.as_str()]);
        local.env.insert(
            "PATH".into(),
            format!("{}:/usr/bin:/bin", self.stubs.path().display()),
        );
        crate::targets::ProcessExecutor.execute(&local)
    }
}

/// A machine is probed with one SSH call whose answers every runtime check
/// reads, even when one probe's output is far larger than a pipe buffer: the
/// probes after it are still framed and judged.
#[cfg(unix)]
#[test]
fn one_ssh_call_answers_every_runtime_check_including_a_stopped_apple_container() {
    let mac = ShellHost::new(&[
        ("uname", "echo 'Darwin  aarch64'"),
        ("podman", r#"touch "${0%/*}/podman-invoked"; exit 1"#),
        // Keep the later Apple results visible after more than a pipe buffer.
        (
            "docker",
            r#"i=0; while [ $i -lt 2048 ]; do printf '%050d\n' $i >&2; i=$((i+1)); done
echo '{"ServerVersion":"27.3.1","OSType":"linux"}'"#,
        ),
        ("sw_vers", "echo 26.1"),
        (
            "container",
            r#"case "$*" in --version) echo 'container 1.2.3';; 'system status --format json') echo '{"status":"unregistered"}'; exit 1;; *) exit 64;; esac"#,
        ),
    ]);
    let probe = probe_machine(
        &mj_core::config::MachineId::new("mac").unwrap(),
        &ssh_machine("mac.example.test"),
        &mac,
    )
    .unwrap();
    assert_eq!(mac.ssh_calls.get(), 1, "the machine is asked once");
    let status = |kind| {
        probe
            .usable()
            .chain(probe.rejected())
            .find(|runtime| runtime.kind == kind)
            .map(|runtime| (runtime.status, runtime.detail.clone()))
            .unwrap()
    };
    assert_eq!(status(RuntimeKind::Bare).0, CheckStatus::Ready);
    assert_eq!(status(RuntimeKind::Podman).0, CheckStatus::Unsupported);
    assert!(!mac.stubs.path().join("podman-invoked").exists());
    let docker = status(RuntimeKind::Docker);
    assert_eq!(
        docker,
        (CheckStatus::Ready, "Docker 27.3.1 is available.".into())
    );
    let apple = status(RuntimeKind::AppleContainer);
    assert_eq!(apple.0, CheckStatus::Warning, "{}", apple.1);
    assert!(apple.1.contains("starts it automatically"), "{}", apple.1);
    let (id, target) = probe
        .runtimes()
        .into_iter()
        .find(|(_, target)| matches!(target, TargetTemplate::SshAppleContainer { .. }))
        .expect("the runtime resolves to a target on that machine");
    assert_eq!(id, "mac-apple-container");
    assert_eq!(
        mj_core::config::runtime_kind_name(&target),
        "apple-container"
    );
}

/// A Linux host is told why it cannot run Apple container, and is never
/// asked for a `container` command it cannot have.
#[cfg(unix)]
#[test]
fn a_linux_machine_is_never_asked_for_apple_container() {
    let asked = tempfile::tempdir().unwrap();
    let marker = asked.path().join("asked");
    let linux = ShellHost::new(&[
        ("uname", "echo 'Linux x86_64'"),
        ("container", &format!("touch '{}'", marker.display())),
        ("sw_vers", &format!("touch '{}'", marker.display())),
    ]);
    let probe = probe_machine(
        &mj_core::config::MachineId::new("builder").unwrap(),
        &ssh_machine("builder.example.test"),
        &linux,
    )
    .unwrap();
    let rejected = probe
        .rejected()
        .find(|runtime| runtime.kind == RuntimeKind::AppleContainer)
        .expect("a Linux host is told why it cannot run Apple container");
    assert_eq!(rejected.status, CheckStatus::Unsupported);
    assert!(
        rejected.detail.contains("macOS only"),
        "{}",
        rejected.detail
    );
    assert!(!marker.exists(), "a Linux host ran a container command");
}

/// When SSH itself fails, the one call's failure is classified as the
/// connectivity check always classified it.
#[test]
fn a_machine_whose_ssh_fails_is_unreachable_with_the_ssh_error() {
    struct Refused(Option<&'static str>);
    impl CommandExecutor for Refused {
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
            match self.0 {
                Some(stderr) => Ok(CommandOutput {
                    status: 255,
                    stdout: vec![],
                    stderr: stderr.as_bytes().to_vec(),
                }),
                None => Err(anyhow::Error::new(mj_core::targets::CommandTimedOut {
                    program: "ssh".into(),
                    purpose: "verify SSH connectivity".into(),
                    timeout: std::time::Duration::from_secs(15),
                })),
            }
        }
    }
    for (stderr, expected_detail, expected_answered_nothing) in [
        (
            Some("ssh: connect to host nas port 22: Connection refused\n"),
            "Connection refused",
            false,
        ),
        (
            Some("Permission denied (publickey)."),
            "Permission denied",
            false,
        ),
        (
            Some("Host key verification failed."),
            "Host key verification failed",
            false,
        ),
        (Some("Connection timed out"), "Connection timed out", true),
        (
            Some("ssh: connect to host nas port 22: Operation timed out"),
            "Operation timed out",
            true,
        ),
        // Hard-won: bd97f0dc1: a stalled check on a reachable host read as "did not answer"
        (None, "did not finish within 15 seconds", false),
    ] {
        let probe = probe_machine(
            &mj_core::config::MachineId::new("nas").unwrap(),
            &ssh_machine("nas"),
            &Refused(stderr),
        )
        .unwrap();
        let MachineProbeOutcome::Unreachable {
            detail,
            answered_nothing,
            ..
        } = probe.outcome
        else {
            panic!("{:?}", probe.outcome);
        };
        assert!(detail.contains(expected_detail), "{detail}");
        assert_eq!(answered_nothing, expected_answered_nothing, "{detail}");
    }
}

/// A Windows machine is never probed for runtimes: the POSIX batch would only be
/// refused, and it runs a bare harness alone.
#[test]
fn a_windows_machine_is_not_probed_for_runtimes() {
    struct Forbidden;
    impl CommandExecutor for Forbidden {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn execute_without_deadline(&self, _: &CommandSpec) -> Result<CommandOutput> {
            panic!("a Windows machine runs no probe")
        }
        fn execute_with_stdin_without_deadline(
            &self,
            _: &CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            panic!("a Windows machine runs no probe")
        }
        fn execute(&self, _: &CommandSpec) -> Result<CommandOutput> {
            panic!("a Windows machine runs no probe")
        }
    }
    let Machine::Ssh {
        mut ssh,
        workspace_prefix,
        build_cache,
    } = ssh_machine("win.example.test")
    else {
        unreachable!()
    };
    ssh.os = mj_core::config::SshHostOs::Windows;
    let machine = Machine::Ssh {
        ssh,
        workspace_prefix,
        build_cache,
    };
    assert!(
        probe_machine(
            &mj_core::config::MachineId::new("win").unwrap(),
            &machine,
            &Forbidden
        )
        .is_none()
    );
}
