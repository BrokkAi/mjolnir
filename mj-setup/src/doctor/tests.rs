use std::cell::RefCell;
use std::path::PathBuf;

use anyhow::anyhow;

use super::*;
use crate::targets::CommandOutput;

struct FakeExecutor {
    commands: RefCell<Vec<CommandSpec>>,
    responses: RefCell<Vec<Result<CommandOutput>>>,
}

impl FakeExecutor {
    fn new(responses: impl IntoIterator<Item = Result<CommandOutput>>) -> Self {
        Self {
            commands: RefCell::new(vec![]),
            responses: RefCell::new(responses.into_iter().collect()),
        }
    }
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
        self.commands.borrow_mut().push(command.clone());
        self.responses.borrow_mut().remove(0)
    }
}

/// Answers every command with a plain failure, for a whole-run test whose
/// subject is the reporting rather than any external tool.
struct AlwaysFailingExecutor;

impl CommandExecutor for AlwaysFailingExecutor {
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
            status: 1,
            stdout: vec![],
            stderr: vec![],
        })
    }
}

fn output(stdout: impl AsRef<[u8]>) -> CommandOutput {
    CommandOutput {
        status: 0,
        stdout: stdout.as_ref().to_vec(),
        stderr: vec![],
    }
}

fn failed(stderr: impl AsRef<[u8]>) -> CommandOutput {
    CommandOutput {
        status: 1,
        stdout: vec![],
        stderr: stderr.as_ref().to_vec(),
    }
}

// Hard-won: #1266: a working Claude Bedrock profile was reported as needing subscription login.
const ROOTLESS_DOCKER_INFO: &[u8] = br#"{"ServerVersion":"27.5.1","OSType":"linux","CgroupDriver":"systemd","CgroupVersion":"2","SecurityOptions":["name=rootless"],"CpuCfsQuota":false,"MemoryLimit":true}"#;

#[test]
fn golden_doctor_reports_external_aws_ssh_docker_and_podman_observations() {
    let ssh = RuntimeSshTarget {
        destination: "dev@docker.example.test".to_owned(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let docker = FakeExecutor::new([
        Ok(output(b"")),
        Ok(output(ROOTLESS_DOCKER_INFO)),
        Ok(output(
            br#"[{"Id":"sha256:0123456789abcdef","RepoTags":["ghcr.io/example/dev:1.2.3"],"Config":{"Labels":{"org.brokk.mjolnir.worker-build":"2.0.0+aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}]"#,
        )),
    ]);
    let docker_check = ssh_docker_check(
        "remote-docker",
        &ssh,
        "ghcr.io/example/dev:1.2.3",
        &docker,
        false,
    );
    let local_docker =
        local_docker_runtime_check(&FakeExecutor::new([Ok(output(ROOTLESS_DOCKER_INFO))]));
    let docker_commands = docker.commands.borrow();
    assert_eq!(docker_commands.len(), 3);
    assert!(
        docker_commands
            .iter()
            .all(|command| command.program == "ssh")
    );
    assert_eq!(
        docker_commands[0].args.last().map(String::as_str),
        Some("'true'")
    );
    assert!(
        docker_commands[1]
            .args
            .last()
            .is_some_and(|command| command.contains("'docker' 'info' '--format'"))
    );
    assert!(
        docker_commands[2]
            .args
            .last()
            .is_some_and(|command| command.contains("'docker' 'image' 'inspect'"))
    );
    drop(docker_commands);

    // A Nitro host reports the memory pool reserved for sandboxes; a host with
    // no pool is told how to get one.
    let nitro_ssh = RuntimeSshTarget {
        destination: "ec2-user@nitro.example.test".to_owned(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let nitro_report = |pool: u64| {
        format!(
            r#"{{"engine_version":"2.70.0","state_format":1,"firecracker_version":"1.18.0","crane_path":"/usr/local/bin/crane","crane_version":"v0.20.3","architecture":"x86_64","kernel_version":"6.18.56-126.188.amzn2023","memory_pool_total_mib":{pool},"memory_pool_free_mib":{free},"slots_in_use":1,"slots_total":80,"cpus":16}}"#,
            free = pool.saturating_sub(4098)
        )
    };
    let mut nitro_config = Config::default();
    let base = "ghcr.io/example/dev:1.2.3";
    let present = "ghcr.io/example/present:1";
    let missing = "ghcr.io/example/missing:1";
    for (id, image) in [("available", present), ("unavailable", missing)] {
        nitro_config.bundles.insert(
            id.into(),
            mj_core::config::ProjectBundle {
                primary_repo: "app".into(),
                repositories: vec![],
            },
        );
        nitro_config.images.bundles.insert(
            id.into(),
            BTreeMap::from([("linux/amd64".into(), image.into())]),
        );
    }
    for id in ["nitro-ready", "nitro-fresh", "nitro-no-pool"] {
        nitro_config.targets.insert(
            id.into(),
            TargetTemplate::SshNitro {
                ssh: mj_core::config::SshConnection {
                    host: "nitro.example.test".into(),
                    user: Some("ec2-user".into()),
                    identity_file: None,
                    extra_args: vec![],
                    os: Default::default(),
                },
                container: container(base),
            },
        );
    }
    let nitro = FakeExecutor::new([
        Ok(output(b"")),
        Ok(output(nitro_report(49152).as_bytes())),
        Ok(output(b"sha256:0123456789abcdef\n")),
        Ok(output(b"sha256:9876543210fedcba\n")),
        Ok(failed("ghcr.io/example/missing:1: image not known")),
    ]);
    let nitro_check = ssh_nitro_check(&nitro_config, "nitro-ready", &nitro_ssh, &nitro, false);
    let nitro_commands = nitro.commands.borrow();
    assert_eq!(nitro_commands.len(), 5);
    assert!(
        nitro_commands
            .iter()
            .all(|command| command.program == "ssh")
    );
    // The engine runs as root from the installed worker, whose path comes
    // from one constant, and the verbs reach it unchanged.
    for (command, verbs) in [
        (&nitro_commands[1], "'info' '--format' 'json'"),
        (&nitro_commands[2], "'ghcr.io/example/dev:1.2.3'"),
        (&nitro_commands[3], "'ghcr.io/example/present:1'"),
        (&nitro_commands[4], "'ghcr.io/example/missing:1'"),
    ] {
        let remote = command.args.last().unwrap();
        assert!(remote.contains("exec sudo -n \"$HOME/.local/share/hel/microvm/hel\" microvm"));
        assert!(
            remote.ends_with(verbs) || remote.contains(verbs),
            "{remote}"
        );
    }
    drop(nitro_commands);
    let no_pool = FakeExecutor::new([Ok(output(b"")), Ok(output(nitro_report(0).as_bytes()))]);
    let nitro_missing_engine = FakeExecutor::new([
        Ok(output(b"")),
        Ok(failed(
            "sh: 1: exec: /home/ec2-user/.local/share/hel/microvm/hel: not found",
        )),
    ]);
    let nitro_missing_engine_check = ssh_nitro_check(
        &nitro_config,
        "nitro-fresh",
        &nitro_ssh,
        &nitro_missing_engine,
        false,
    );
    let nitro_no_pool_check =
        ssh_nitro_check(&nitro_config, "nitro-no-pool", &nitro_ssh, &no_pool, false);

    let podman = FakeExecutor::new([Ok(output(
        b"keys.used=174\nkeys.quota=200\nkeys.max=1000\ninotify.max_user_instances=8192\nmaxstartups=10:30:100\n",
    ))]);
    let podman_check = ssh_podman_limits_check("remote-podman", &ssh, &podman);
    let podman_commands = podman.commands.borrow();
    assert_eq!(podman_commands[0].purpose, "read ssh-podman host limits");
    assert_eq!(podman_commands[0].program, "ssh");
    assert!(
        podman_commands[0].args.last().is_some_and(
            |script| script.contains("/proc/key-users") && script.contains("maxstartups")
        )
    );
    drop(podman_commands);

    let missing_ssh = FakeExecutor::new([Err(anyhow!(std::io::Error::new(
        std::io::ErrorKind::NotFound,
        "ssh executable is unavailable",
    )))]);
    let missing_ssh_check = ssh_podman_limits_check("missing-ssh", &ssh, &missing_ssh);
    let mut config = Config::default();
    config.subagents.max_concurrent = 3;
    config.profiles.insert(
        "disabled-reviewer".to_owned(),
        HarnessProfile {
            enabled: false,
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Codex,
                PathBuf::from("/home/example/.codex"),
            )
        },
    );
    let subagent_checks = subagent_policy_checks(Ok(&config));
    let mut checks = vec![
        docker_check,
        local_docker,
        nitro_check,
        nitro_missing_engine_check,
        nitro_no_pool_check,
        podman_check,
        missing_ssh_check,
    ];
    checks.extend(subagent_checks);

    // External Git distributions vary their version suffixes. Exercise the
    // complete report, including failures, rather than just the parser.
    for response in [
        Ok(output("git version 2.25.1\n")),
        Ok(output("git version 2.39.4\n")),
        Ok(output("git version 2.39.5\n")),
        Ok(output("git version 2.39.5 (Apple Git-154)\n")),
        Ok(output("git version 2.47.1.windows.1\n")),
        Ok(output("unexpected version output\n")),
        Ok(failed("Git installation is broken")),
        Err(anyhow!("git executable is unavailable")),
    ] {
        let executor = FakeExecutor::new([response]);
        checks.extend(git_checks(Err(ConfigGap::Missing), &executor));
        let commands = executor.commands.borrow();
        assert_eq!(commands[0].program, "git");
        assert_eq!(commands[0].args, ["--version"]);
    }
    let mut git_ssh = ssh_connection();
    git_ssh.extra_args = vec!["-o".into(), "StrictHostKeyChecking=accept-new".into()];
    let remote_git = config_with([(
        "builder",
        TargetTemplate::SshBare {
            ssh: git_ssh,
            permissions: mj_core::config::PermissionMode::Yolo,
            workspace_prefix: mj_core::config::DEFAULT_WORKSPACE_PREFIX.into(),
        },
    )]);
    let executor = FakeExecutor::new([
        Ok(output("git version 2.43.0\n")),
        Ok(output("git version 2.25.1\n")),
    ]);
    let git_checks = git_checks(Ok(&remote_git), &executor);
    assert!(!all_ready(&git_checks));
    assert_eq!(git_checks[1].id, "git.ssh-bare.builder");
    let json = serde_json::to_value(&git_checks).unwrap();
    assert_eq!(json[1]["status"], "fixable");
    assert!(json[1]["remediation"].as_str().unwrap().contains("2.39.5"));
    let commands = executor.commands.borrow();
    assert_eq!(commands[1].program, "ssh");
    assert_eq!(&commands[1].args[..2], ["-o", "StrictHostKeyChecking=yes"]);
    assert!(
        commands[1]
            .args
            .last()
            .unwrap()
            .ends_with("'git' '--version'")
    );
    drop(commands);
    checks.extend(git_checks);

    let home = tempfile::tempdir().unwrap();
    let claude = HarnessProfile {
        environment: [
            ("CLAUDE_CODE_USE_BEDROCK".to_owned(), "1".to_owned()),
            ("AWS_PROFILE".to_owned(), "example-bedrock".to_owned()),
            ("AWS_REGION".to_owned(), "us-east-1".to_owned()),
        ]
        .into_iter()
        .collect(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Claude, home.path().to_path_buf())
    };
    assert!(crate::harness_auth::harness_is_authenticated_with_executor(
        &claude,
        &FakeExecutor::new([]),
    ));
    assert!(
        login_command(&claude)
            .unwrap_err()
            .to_string()
            .contains("AWS credential chain")
    );
    assert!(!claude.auth_scheme().uses_native_login_file());
    assert_eq!(claude.credential_expiry(b"{}"), None);
    assert_eq!(claude.credential_freshness(b"{}"), None);
    let aws = FakeExecutor::new([
        Ok(output(br#"{"Account":"123456789012"}"#)),
        Ok(failed(b"Unable to locate credentials")),
        Err(anyhow!("aws executable is unavailable")),
    ]);
    config.profiles.insert("bedrock".to_owned(), claude.clone());
    for _ in 0..3 {
        checks.extend(
            harness_checks(Ok(&config), &aws)
                .into_iter()
                .filter(|check| check.id == "harness.bedrock"),
        );
    }
    for command in aws.commands.borrow().iter() {
        assert_eq!(command.program, "aws");
        assert_eq!(
            command.args,
            ["sts", "get-caller-identity", "--output", "json"]
        );
        assert_eq!(command.env, claude.environment.resolved().clone());
    }
    // A disabled Bedrock switch still uses Claude's native login.
    let mut native = claude;
    native
        .environment
        .insert("CLAUDE_CODE_USE_BEDROCK".to_owned(), "0".to_owned());
    assert!(native.auth_scheme().uses_native_login_file());
    let (program, arguments) = login_command(&native).unwrap();
    assert_eq!(program, "claude");
    assert_eq!(arguments, ["auth", "login"]);
    assert_eq!(profile_quota_source(&native), "Claude subscription quota");

    // A machine no runtime runs on is asked what it could run, each SSH
    // host in one call: one runs a worker and Docker, one does not answer,
    // one can run nothing Mjolnir supports, and an EC2 template is checked
    // against AWS as a launch checks it.
    let mut machines = Config::default();
    for (id, host) in [
        ("builder", "builder.example.test"),
        ("laptop", "laptop.example.test"),
        ("pi", "pi.example.test"),
    ] {
        machines.machines.insert(
            mj_core::config::MachineId::new(id).unwrap(),
            mj_core::config::Machine::Ssh {
                ssh: mj_core::config::SshConnection {
                    host: host.into(),
                    user: Some("dev".into()),
                    identity_file: None,
                    extra_args: vec![],
                    os: Default::default(),
                },
                workspace_prefix: mj_core::config::DEFAULT_WORKSPACE_PREFIX.into(),
                build_cache: None,
            },
        );
    }
    machines.machines.insert(
        mj_core::config::MachineId::new("spot").unwrap(),
        mj_core::config::Machine::AwsEc2 {
            aws_profile: None,
            region: "us-east-2".into(),
            launch_template: "lt-0123456789abcdef0".into(),
            launch_template_version: None,
            ssh_user: "ubuntu".into(),
            address_source: Default::default(),
            identity_file: None,
            ssh_args: vec![],
        },
    );
    let podman_missing = crate::targets::ssh_podman_probe_fixture(&[(
        "version",
        127,
        "",
        "sh: 1: podman: not found",
    )]);
    let probes = FakeExecutor::new([
        // builder
        Ok(output(crate::setup::machine_probe_fixture(&[
            ("platform", 0, b"Linux x86_64\n", ""),
            ("podman", 0, &podman_missing, ""),
            (
                "docker",
                0,
                br#"{"ServerVersion":"27.5.1","OSType":"linux"}"#,
                "",
            ),
        ]))),
        // laptop
        Ok(CommandOutput {
            status: 255,
            stdout: vec![],
            stderr: b"Host key verification failed.".to_vec(),
        }),
        // pi
        Ok(output(crate::setup::machine_probe_fixture(&[
            ("platform", 0, b"Linux riscv64\n", ""),
            ("podman", 0, &podman_missing, ""),
            (
                "docker",
                127,
                b"",
                "bash: line 1: docker: command not found",
            ),
        ]))),
    ]);
    checks.extend(machine_runtime_checks(Ok(&machines), &probes));
    assert!(probes.responses.borrow().is_empty());
    assert_eq!(
        probes
            .commands
            .borrow()
            .iter()
            .map(|command| command.program.as_str())
            .collect::<Vec<_>>(),
        ["ssh", "ssh", "ssh"],
        "one SSH call per host"
    );

    for response in [
        Ok(failed("sudo: a password is required")),
        Ok(output("maxsessions 10\nmaxstartups 10:30:100\n")),
        Ok(output("maxsessions 200\nmaxstartups 100:30:300\n")),
        Ok(output("maxsessions 1000\nmaxstartups 10:30:100\n")),
        Ok(output("maxsessions 10\nmaxstartups 500:10:1000\n")),
        Ok(output(
            "maxsessions 200\nmaxstartups 100:30:300\nusedns yes\n",
        )),
    ] {
        checks.push(sshd::check("remote", &ssh, &FakeExecutor::new([response])));
    }

    let foreign = if std::env::consts::ARCH == "aarch64" {
        "linux/amd64"
    } else {
        "linux/arm64"
    };
    let config_path = home.path().join("project-images.toml");
    std::fs::write(
        &config_path,
        format!(
            r#"version = {version}
[bundles.assigned]
primary_repo = "app"
[[bundles.assigned.repositories]]
id = "app"
github = "BrokkAi/mjolnir"
destination = "app"
[images.bundles.assigned]
"{foreign}" = "registry.example.test/project:foreign"
[targets.native]
kind = "podman"
"#,
            version = mj_core::config::CONFIG_VERSION
        ),
    )
    .unwrap();
    let assigned = Config::load_from(&config_path).unwrap();
    // Hard-won: 536fd7df7: doctor warned about foreign-platform images on a native target with no platform key.
    checks.extend(
        worker_binary_checks(Ok(&assigned))
            .into_iter()
            .filter(|check| check.id.starts_with("worker.native.assigned.")),
    );

    for check in &mut checks {
        check.detail = check
            .detail
            .replace(
                &home.path().to_string_lossy().to_string(),
                "/profiles/claude-bedrock",
            )
            // The running build's worker identity changes with every commit.
            .replace(mj_core::worker_build::worker_build_id(), "<this build>");
    }

    let mut rendered = Vec::new();
    render_human(&checks, &mut rendered).expect("render doctor checks");
    let rendered = String::from_utf8(rendered).expect("doctor output is UTF-8");
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "doctor-external-runtime-checks",
        &rendered,
    );
}

fn container(image: &str) -> ContainerTemplate {
    ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: image.to_owned(),
        pull_policy: Default::default(),
        platform: None,
        cpus: None,
        memory: None,
        memory_hard_limit: None,
        environment: Default::default(),
        workspace_storage: Default::default(),
    }
}

fn ssh_connection() -> mj_core::config::SshConnection {
    mj_core::config::SshConnection {
        host: "example.test".into(),
        user: Some("dev".into()),
        identity_file: None,
        extra_args: vec![],
        os: Default::default(),
    }
}

// Hard-won: 43be5270: doctor treated a newer config as invalid TOML and advised replacing it.
#[test]
fn doctor_tells_the_user_to_update_rather_than_replace_a_newer_builds_config() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    std::fs::write(
        &path,
        format!(
            "version = {}\n\n[targets.localhost]\nkind = \"local-bare\"\n",
            mj_core::config::CONFIG_VERSION + 1
        ),
    )
    .unwrap();

    let (config, checks) = configuration_checks(&path);

    assert_eq!(
        config.err(),
        Some(ConfigGap::NewerVersion(mj_core::config::CONFIG_VERSION + 1))
    );
    let check = checks.iter().find(|check| check.id == "config").unwrap();
    assert_eq!(check.status, CheckStatus::Fixable);
    assert!(check.detail.contains("newer Mjolnir"), "{}", check.detail);
    let remediation = check.remediation.as_deref().unwrap_or_default();
    assert!(remediation.contains("Update Mjolnir"), "{remediation}");
    assert!(!remediation.contains("mj setup"), "{remediation}");
}

/// Sessions start from a plain project directory without any bundle, so a
/// configuration with an enabled profile and no bundle is complete.
// Hard-won: 9a0c1c2b: doctor incorrectly failed valid project-directory sessions when no saved bundle existed.
#[test]
fn a_config_without_a_bundle_is_ready_for_sessions() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let profile = HarnessProfile {
        ..mj_core::config::HarnessProfile::new(
            HarnessKind::Codex,
            directory.path().join("codex-home"),
        )
    };
    Config {
        profiles: [("work".to_owned(), profile)].into_iter().collect(),
        ..Config::default()
    }
    .save_to(&path)
    .unwrap();

    let (_, checks) = configuration_checks(&path);

    let check = checks
        .iter()
        .find(|check| check.id == "config.session-prerequisites")
        .unwrap();
    assert_eq!(check.status, CheckStatus::Ready, "{check:?}");
    assert!(all_ready(&checks));
}

#[test]
fn a_config_without_an_enabled_profile_cannot_start_sessions() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    Config::default().save_to(&path).unwrap();

    let (_, checks) = configuration_checks(&path);

    let check = checks
        .iter()
        .find(|check| check.id == "config.session-prerequisites")
        .unwrap();
    assert_eq!(check.status, CheckStatus::Fixable);
    assert!(check.detail.contains("profile"), "{}", check.detail);
    assert!(!check.detail.contains("bundle"), "{}", check.detail);
}

/// With no config.toml, doctor said "Fix config.toml, then rerun `mj doctor
/// --json`" for two checks, although there was no file to fix and a person
/// reading the report does not need `--json` (launch finding R14-3,
/// reverify-14 cli/020). Those checks now say how to write the first
/// configuration, and a broken file's checks point at plain `mj doctor`.
// Hard-won: 2eb56a91: missing config was called invalid and remediation pointed to a nonexistent file and --json.
#[test]
fn checks_waiting_for_a_config_say_how_to_get_one_without_json() {
    let directory = tempfile::tempdir().unwrap();
    let missing = directory.path().join("config.toml");
    let run = |path: &Path| {
        run_with_config_path(
            path,
            &AlwaysFailingExecutor,
            ApplePlatform::Linux,
            DoctorOptions { smoke: false },
        )
    };
    let find = |checks: &[DoctorCheck], id: &str| {
        checks
            .iter()
            .find(|check| check.id == id)
            .unwrap_or_else(|| panic!("{id} is reported"))
            .clone()
    };

    let checks = run(&missing);
    for check in &checks {
        let text = format!(
            "{} {}",
            check.detail,
            check.remediation.as_deref().unwrap_or_default()
        );
        assert!(
            !text.contains("Fix config.toml")
                && !text.contains("config.toml is valid")
                && !text.contains("--json"),
            "{} advises fixing a file that does not exist: {text}",
            check.id
        );
    }
    for id in ["harness.profiles", "worker.containers"] {
        let check = find(&checks, id);
        assert_eq!(check.status, CheckStatus::Fixable, "{id}");
        let remediation = check.remediation.unwrap_or_default();
        assert!(
            remediation.contains("Run `mj`")
                && remediation.contains("add an agent profile")
                && remediation.contains("rerun `mj doctor`"),
            "{id}: {remediation}"
        );
    }

    let invalid = directory.path().join("invalid.toml");
    std::fs::write(&invalid, "version = \n").unwrap();
    let checks = run(&invalid);
    for id in ["harness.profiles", "worker.containers"] {
        assert_eq!(
            find(&checks, id).remediation.as_deref(),
            Some("Fix config.toml, then rerun `mj doctor`."),
            "{id}"
        );
    }
}

/// A newer build's configuration is the one case doctor cannot read and the
/// user cannot repair in the file, so no check in the run may send them to fix
/// TOML; the checks that depend on a configuration skip and say why.
// Hard-won: a8ec1783: a newer config produced contradictory advice to fix the TOML instead of update Mjolnir.
#[test]
fn a_newer_builds_config_never_asks_the_user_to_fix_config_toml() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let newer = mj_core::config::CONFIG_VERSION + 1;
    std::fs::write(
        &path,
        format!("version = {newer}\n\n[targets.localhost]\nkind = \"local-bare\"\n"),
    )
    .unwrap();

    let checks = run_with_config_path(
        &path,
        &AlwaysFailingExecutor,
        ApplePlatform::Linux,
        DoctorOptions { smoke: false },
    );

    for check in &checks {
        let text = format!(
            "{} {}",
            check.detail,
            check.remediation.as_deref().unwrap_or_default()
        );
        assert!(
            !text.contains("config.toml is valid") && !text.contains("Fix config.toml"),
            "{} advises fixing a config that is not broken: {text}",
            check.id
        );
    }
    for id in [
        "harness.profiles",
        "runtime.podman",
        "runtime.docker",
        "worker.containers",
    ] {
        let check = checks
            .iter()
            .find(|check| check.id == id)
            .unwrap_or_else(|| panic!("{id} is reported"));
        assert_eq!(check.status, CheckStatus::Unsupported, "{id}");
        assert_eq!(check.remediation, None, "{id}");
        assert!(
            check
                .detail
                .contains(&format!("newer Mjolnir (config version {newer}")),
            "{id}: {}",
            check.detail
        );
    }
}

fn config_with(targets: impl IntoIterator<Item = (&'static str, TargetTemplate)>) -> Config {
    Config {
        targets: targets
            .into_iter()
            .map(|(id, target)| (id.to_owned(), target))
            .collect(),
        ..Config::default()
    }
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
)]
fn doctor_accepts_older_shared_container_host_mbx() {
    let config = config_with([
        (
            "podman",
            TargetTemplate::LocalPodman {
                container: container("ubuntu:24.04"),
            },
        ),
        (
            "docker",
            TargetTemplate::LocalDocker {
                container: container("ubuntu:24.04"),
            },
        ),
    ]);
    let executor = FakeExecutor::new([
        Ok(output("Linux x86_64")),
        Ok(output("/usr/local/bin/mbx\nmbx 1.15.0")),
    ]);

    let checks = build_cache_checks(Ok(&config), &executor);

    assert_eq!(checks.len(), 1);
    let check = &checks[0];
    assert_eq!(check.id, "build-cache.local");
    assert_eq!(check.status, CheckStatus::Ready);
    assert!(check.detail.contains("1.15.0"));
    assert!(
        check
            .detail
            .contains("compatible with the shared build cache")
    );
    assert!(!check.detail.contains("1.30.0"));
    assert!(check.detail.contains("docker, podman"));
    assert_eq!(executor.commands.borrow().len(), 2);
    assert!(
        all_ready(&checks),
        "an optional cache warning preserves doctor's exit status"
    );

    let json = serde_json::to_value(check).unwrap();
    assert_eq!(json["status"], "ready");
    let mut human = Vec::new();
    render_human(&checks, &mut human).unwrap();
    let human = String::from_utf8(human).unwrap();
    assert!(human.contains("ready Build cache on local"));
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
)]
fn doctor_distinguishes_compatible_absent_and_uncheckable_host_mbx() {
    let config = config_with([(
        "podman",
        TargetTemplate::LocalPodman {
            container: container("ubuntu:24.04"),
        },
    )]);
    for (response, expected_status, expected_text) in [
        (
            Ok(output("/usr/local/bin/mbx\nmbx 1.22.0")),
            CheckStatus::Ready,
            "compatible",
        ),
        (
            Ok(failed("")),
            CheckStatus::Warning,
            "run without the shared build cache",
        ),
        (
            Err(anyhow!("probe timed out")),
            CheckStatus::Warning,
            "probe timed out",
        ),
    ] {
        let executor = FakeExecutor::new([Ok(output("Linux x86_64")), response]);
        let checks = build_cache_checks(Ok(&config), &executor);
        assert_eq!(checks.len(), 1);
        assert_eq!(checks[0].status, expected_status);
        assert!(checks[0].detail.contains(expected_text), "{:?}", checks[0]);
    }
}

/// Launch finding R5-3: doctor and first-run setup gave a missing Docker the raw
/// error chain ("run docker for check Docker daemon: No such file or
/// directory (os error 2)"). They now say it is not installed and how to
/// fix that.
// Hard-won: 028b8327: Docker absence produced inconsistent raw error chains instead of the shared not-installed sentence.
#[test]
fn a_missing_docker_is_reported_as_not_installed() {
    let executor = FakeExecutor::new([Err(anyhow::Error::new(std::io::Error::from(
        std::io::ErrorKind::NotFound,
    ))
    .context("run docker for check Docker daemon"))]);

    let check = local_docker_runtime_check(&executor);

    assert_eq!(check.status, CheckStatus::Fixable);
    assert_eq!(check.detail, "Docker is not installed on this host.");
    assert!(
        check
            .remediation
            .as_deref()
            .is_some_and(|remediation| remediation.starts_with("Install Docker")),
        "{:?}",
        check.remediation
    );
}

/// The dashboard lists the built-in `docker` target (and downloads its image)
/// without any configured Docker target. Doctor checks the same target set:
/// it probes Docker and the image for the built-in target, and when Docker
/// is missing it reports the built-in target as unavailable, not as a fault.
// Hard-won: ecc10219: doctor omitted the built-in Docker target that the dashboard already listed and checked.
#[test]
fn docker_checks_cover_the_built_in_docker_target_the_dashboard_lists() {
    let executor = FakeExecutor::new([
        Ok(output(ROOTLESS_DOCKER_INFO)),
        Ok(output(b"image metadata\n")),
    ]);
    let checks = docker_checks(Ok(&Config::default()), &executor, false);
    assert_eq!(
        checks
            .iter()
            .map(|check| (check.id.as_str(), check.status))
            .collect::<Vec<_>>(),
        vec![
            ("runtime.docker", CheckStatus::Warning),
            ("runtime.docker.image.docker", CheckStatus::Ready)
        ]
    );

    let missing_image = FakeExecutor::new([
        Ok(output(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#)),
        Ok(failed(b"")),
    ]);
    let checks = docker_checks(Ok(&Config::default()), &missing_image, false);
    assert_eq!(
        checks[1].status,
        CheckStatus::Warning,
        "the dashboard downloads a built-in target's image itself: {}",
        checks[1].detail
    );

    let checks = docker_checks(Ok(&Config::default()), &AlwaysFailingExecutor, false);
    assert_eq!(checks.len(), 1);
    assert_eq!(checks[0].status, CheckStatus::Unsupported);
    assert!(
        checks[0].detail.contains("built-in `docker` target"),
        "{}",
        checks[0].detail
    );
    assert!(all_ready(&checks));

    let configured = config_with([(
        "docker",
        TargetTemplate::LocalDocker {
            container: container("ghcr.io/example/dev:1"),
        },
    )]);
    let checks = docker_checks(Ok(&configured), &AlwaysFailingExecutor, false);
    assert_eq!(
        checks[0].status,
        CheckStatus::Fixable,
        "a target the user configured is still a fault to fix"
    );
    assert!(checks[0].remediation.is_some());
    assert!(!all_ready(&checks));

    let available = FakeExecutor::new([
        Ok(output(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#)),
        Ok(output(b"image metadata\n")),
        Ok(output(b"image metadata\n")),
    ]);
    let checks = docker_checks(Ok(&configured), &available, false);
    assert!(
        checks
            .iter()
            .all(|check| check.status == CheckStatus::Ready),
        "{checks:?}"
    );
    assert!(all_ready(&checks));
}

/// Launch finding R3-3: a Setup save once wrote the built-in `[targets.docker]`
/// and `[targets.podman]` blocks into config.toml, and doctor then reported a
/// missing engine as a fault to fix. A block identical to the built-in target
/// is still the built-in target.
// Hard-won: f15ebc51: Setup saved an unchanged built-in target and doctor wrongly treated it as user configured.
#[test]
fn a_target_block_identical_to_a_built_in_is_still_treated_as_built_in() {
    let written = config_with([
        (
            "docker",
            TargetTemplate::LocalDocker {
                container: container(mj_core::config::DEFAULT_SESSION_IMAGE),
            },
        ),
        (
            "podman",
            TargetTemplate::LocalPodman {
                container: container(mj_core::config::DEFAULT_SESSION_IMAGE),
            },
        ),
    ]);
    let docker = docker_checks(Ok(&written), &AlwaysFailingExecutor, false);
    assert_eq!(docker.len(), 1);
    assert_eq!(
        docker[0].status,
        CheckStatus::Unsupported,
        "{}",
        docker[0].detail
    );
    assert!(docker[0].detail.contains("built-in `docker` target"));
    #[cfg(target_os = "macos")]
    let platform = ApplePlatform::Macos {
        architecture: "aarch64".into(),
        major_version: 26,
    };
    #[cfg(not(target_os = "macos"))]
    let platform = ApplePlatform::Linux;
    let podman = podman_checks(Ok(&written), &AlwaysFailingExecutor, false, &platform);
    assert_eq!(podman.len(), 1);
    assert_eq!(
        podman[0].status,
        CheckStatus::Unsupported,
        "{}",
        podman[0].detail
    );

    let missing_image = FakeExecutor::new([
        Ok(output(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#)),
        Ok(failed(b"")),
    ]);
    let checks = docker_checks(Ok(&written), &missing_image, false);
    assert_eq!(
        checks[1].status,
        CheckStatus::Warning,
        "{}",
        checks[1].detail
    );
}

// Hard-won: ecc10219: doctor omitted the built-in Podman target that the dashboard already listed and checked.
#[cfg(not(target_os = "macos"))]
#[test]
fn podman_checks_cover_the_built_in_podman_target() {
    let checks = podman_checks(
        Ok(&Config::default()),
        &AlwaysFailingExecutor,
        false,
        &ApplePlatform::Linux,
    );
    assert_eq!(checks.len(), 1);
    assert_eq!(checks[0].status, CheckStatus::Unsupported);
    assert!(
        checks[0].detail.contains("built-in `podman` target"),
        "{}",
        checks[0].detail
    );
}

/// Docker Desktop's daemon runs in a VM that cannot overlay host
/// directories, so the smoke test checks the read-only attachment sessions
/// get there instead of failing on the overlay mount (#1152).
#[cfg(target_os = "linux")]
// Hard-won: 3921dfb5: Docker Desktop smoke failed OverlayFS on a VM share and the smoke path lacked read-only attachment support.
#[test]
fn docker_desktop_smoke_verifies_the_read_only_attachment() {
    let executor = FakeExecutor::new([
        Ok(output(b"Docker Desktop 4.40.0 (187762)\n")),
        Ok(output(b"created\n")),
        Ok(output(b"ok\n")),
        Ok(output(b"removed\n")),
    ]);

    let check = docker_image_check("docker", "ubuntu:24.04", &executor, true);

    assert_eq!(check.status, CheckStatus::Ready, "{}", check.detail);
    assert!(
        check
            .detail
            .contains("read-only attachment smoke test passed")
    );
    let commands = executor.commands.borrow();
    assert_eq!(
        commands
            .iter()
            .filter(|command| command.args.first().is_some_and(|arg| arg == "version"))
            .count(),
        1
    );
    assert!(commands.iter().all(|command| {
        !command
            .args
            .iter()
            .any(|arg| arg.starts_with("type=overlay"))
    }));
    let probe = commands
        .iter()
        .find(|command| command.args.first().map(String::as_str) == Some("exec"))
        .expect("smoke probe");
    assert!(probe.args.last().unwrap().contains("! printf"));
}

/// A requested smoke test that fails is a fault even for the built-in
/// `docker` target, so `mj doctor --smoke` exits non-zero (#1152).
// Hard-won: 3921dfb5: a failed requested Docker smoke test on the built-in target incorrectly left doctor exit status successful.
#[test]
fn failed_smoke_test_of_a_builtin_target_stays_fixable() {
    let failed = DoctorCheck::fixable(
        "runtime.docker.image.docker",
        "Docker image for target docker",
        "Disposable run/exec/remove smoke test failed",
        "Fix the configured image or Docker runtime",
    );
    let config = Config::default().with_local_targets();

    let smoke = builtin_image_check(Ok(&config), "docker", failed.clone(), true);
    let presence = builtin_image_check(Ok(&config), "docker", failed, false);

    assert_eq!(smoke.status, CheckStatus::Fixable);
    assert_eq!(presence.status, CheckStatus::Warning);
}

#[test]
fn host_limits_say_a_drop_in_may_override_an_unread_max_startups() {
    let limits = parse_host_limits(b"keys.used=10\nkeys.quota=4096\nmaxstartups.unreadable=1\n");

    assert!(limits.max_startups_unreadable);
    assert!(!limits.keyring_is_under_pressure());
    let sentence = limits.max_startups_sentence();
    assert!(sentence.contains("unreadable drop-in"), "{sentence}");
    assert!(!sentence.contains("10:30"), "{sentence}");

    let readable_default = parse_host_limits(b"keys.used=10\nkeys.quota=4096\n");
    assert!(!readable_default.max_startups_unreadable);
    assert_eq!(
        readable_default.max_startups_sentence(),
        "sshd MaxStartups is not set in sshd_config, so sshd's default applies."
    );

    let explicit = parse_host_limits(b"maxstartups=10:30:60\n");
    assert_eq!(
        explicit.max_startups_sentence(),
        "sshd MaxStartups is 10:30:60."
    );

    let empty = parse_host_limits(b"");
    assert!(empty.is_empty());
}

// Hard-won: #1019: SSH Podman provisioning failed under load as the host keyring quota filled without a useful warning.
#[test]
fn host_limits_report_pressure_when_keys_reach_the_quota() {
    let limits = parse_host_limits(b"keys.used=3300\nkeys.quota=4096\n");

    assert!(limits.keyring_is_under_pressure());
    assert!(
        limits
            .keyring_sentence("dev@example.test")
            .contains("3300 of its 4096")
    );
}

// Hard-won: #1540: mj-made EC2 hosts kept Ubuntu's inotify default, and tests
// starting file watchers failed with EMFILE at about 30 containers.
#[test]
fn host_limits_warn_when_inotify_instances_are_low() {
    let low = parse_host_limits(b"keys.used=10\nkeys.quota=4096\ninotify.max_user_instances=128\n");
    assert_eq!(low.inotify_max_user_instances, Some(128));
    assert!(
        low.inotify_sentence("dev@example.test").contains("is 128"),
        "{}",
        low.inotify_sentence("dev@example.test")
    );
    let executor = FakeExecutor::new([Ok(output(
        b"keys.used=10\nkeys.quota=4096\ninotify.max_user_instances=128\nmaxstartups=10:30:100\n",
    ))]);
    let check = ssh_podman_limits_check(
        "remote-podman",
        &RuntimeSshTarget::from(&ssh_connection()),
        &executor,
    );
    assert_eq!(check.status, CheckStatus::Warning);
    assert!(
        check.detail.contains("Too many open files"),
        "{}",
        check.detail
    );
    assert!(
        check
            .remediation
            .as_deref()
            .is_some_and(|remediation| remediation.contains("8192")),
        "{:?}",
        check.remediation
    );

    let healthy = parse_host_limits(b"inotify.max_user_instances=8192\n");
    assert!(
        !healthy
            .inotify_max_user_instances
            .is_some_and(|max| max < INOTIFY_INSTANCES_HEALTHY)
    );
}

#[test]
fn ssh_podman_checks_skip_host_limits_when_the_host_is_unreachable() {
    let executor = FakeExecutor::new([Ok(failed(
        b"dev@example.test: Permission denied (publickey).",
    ))]);
    let config = config_with([(
        "remote",
        TargetTemplate::SshPodman {
            ssh: ssh_connection(),
            container: container("ubuntu:24.04"),
        },
    )]);

    let checks = ssh_podman_checks(Ok(&config), &executor, false);

    assert_eq!(checks.len(), 1);
    assert_eq!(checks[0].id, "runtime.ssh-podman.remote");
    assert_eq!(checks[0].status, CheckStatus::Fixable);
    assert_eq!(executor.commands.borrow().len(), 1);
}

fn ssh_bare_config() -> Config {
    config_with([(
        "builder",
        TargetTemplate::SshBare {
            ssh: mj_core::config::SshConnection {
                host: "example.test".into(),
                user: Some("dev".into()),
                identity_file: Some(PathBuf::from("/home/dev/.ssh/id_ed25519")),
                extra_args: vec![],
                os: Default::default(),
            },
            permissions: mj_core::config::PermissionMode::Yolo,
            workspace_prefix: PathBuf::from(".local/share/hel/workspaces"),
        },
    )])
}

fn rootless_podman_info() -> String {
    serde_json::json!({
        "host": {
            "security": { "rootless": true },
            "serviceIsRemote": false,
            "idMappings": {
                "uidmap": [
                    { "container_id": 0, "host_id": 1000, "size": 1 },
                    { "container_id": 1, "host_id": 100000, "size": 65536 },
                ],
                "gidmap": [
                    { "container_id": 0, "host_id": 1000, "size": 1 },
                    { "container_id": 1, "host_id": 100000, "size": 65536 },
                ],
            },
        }
    })
    .to_string()
}

fn ssh_podman_probe_executor(linger: (i32, &str, &str)) -> FakeExecutor {
    let info = rootless_podman_info();
    let probes = crate::targets::ssh_podman_probe_fixture(&[
        ("version", 0, "podman version 5.4.2\n", ""),
        ("info", 0, &info, ""),
        ("linger", linger.0, linger.1, linger.2),
    ]);
    FakeExecutor::new([Ok(output(b"")), Ok(output(probes))])
}

/// Known enabled, known disabled and unverified user lingering are distinct
/// durability states for a remote Podman worker.
#[test]
fn ssh_podman_check_explains_when_durability_cannot_be_verified() {
    let ssh = RuntimeSshTarget::from(&ssh_connection());

    let ready_executor = ssh_podman_probe_executor((0, "yes\n", ""));
    let (ready, _) = ssh_podman_check("remote", &ssh, "ubuntu:24.04", &ready_executor, false);
    assert_eq!(ready.id, "runtime.ssh-podman.remote");
    assert_eq!(ready.title, "Remote Podman for target remote");
    assert_eq!(ready.status, CheckStatus::Ready);
    assert!(ready.detail.contains("Remote rootless Podman 5.4.2"));
    assert!(ready.detail.contains("dev@example.test"));
    let commands = ready_executor.commands.borrow();
    assert_eq!(commands.len(), 2);
    assert_eq!(commands[0].args.last().unwrap(), "'true'");
    for command in commands.iter().skip(1) {
        assert_eq!(command.program, "ssh");
        assert!(command.args.contains(&"dev@example.test".to_owned()));
    }
    assert!(
        commands[1]
            .args
            .last()
            .unwrap()
            .contains("loginctl show-user")
    );

    let disabled_executor = ssh_podman_probe_executor((0, "no\n", ""));
    let (disabled, _) = ssh_podman_check("remote", &ssh, "ubuntu:24.04", &disabled_executor, false);
    assert_eq!(disabled.status, CheckStatus::Warning);
    assert!(all_ready(std::slice::from_ref(&disabled)));
    assert!(disabled.detail.contains("Podman 5.4.2 is available"));
    assert!(disabled.detail.contains("last SSH connection closes"));
    assert!(
        disabled
            .remediation
            .as_deref()
            .unwrap()
            .contains("sudo loginctl enable-linger")
    );

    let unknown_executor = ssh_podman_probe_executor((127, "", "sh: loginctl: not found\n"));
    let (unknown, _) = ssh_podman_check("remote", &ssh, "ubuntu:24.04", &unknown_executor, false);
    assert_eq!(unknown.status, CheckStatus::Warning);
    assert!(all_ready(std::slice::from_ref(&unknown)));
    assert!(unknown.detail.contains("durability check is unavailable"));
    assert!(unknown.detail.contains("may not use systemd"));
    assert!(unknown.detail.contains("cannot verify"));
    let remediation = unknown.remediation.as_deref().unwrap();
    assert!(remediation.contains("service manager"));
    assert!(!remediation.contains("sudo loginctl enable-linger"));
}

/// Permission denied on the SSH connection probe stops dependent Podman
/// probes and reports the shared SSH remediation.
#[test]
fn ssh_podman_check_reports_the_shared_ssh_remediation_before_probing_podman() {
    let executor = FakeExecutor::new([Ok(failed(
        b"dev@example.test: Permission denied (publickey).",
    ))]);

    let (check, _) = ssh_podman_check(
        "remote",
        &RuntimeSshTarget::from(&ssh_connection()),
        "ubuntu:24.04",
        &executor,
        false,
    );

    assert_eq!(check.status, CheckStatus::Fixable);
    assert_eq!(
        check.remediation.as_deref(),
        Some("Install your public key on the host with `ssh-copy-id dev@example.test`.")
    );
    assert_eq!(executor.commands.borrow().len(), 1);
}

/// precision-3260 had 0 B free for its user while `df` showed ~23 GB "free"
/// behind ext4's root reserve. Doctor says so plainly, with the reserve.
// Hard-won: 540c9202: a real full-root incident caused repeated worker replacement attempts while users saw only unreachable.
#[test]
fn storage_check_reports_a_full_disk_and_its_root_reserve() {
    let full = output(
        b"home=/home/dev\n\
storage=0\t491134172\t467026656\t/\t.local/share/hel/workers\n\
storage=41943040\t976762584\t900000000\t/home/dev/Projects\t/home/dev/Projects\n\
cpu.percent=3\nmemory.current=1\nmemory.max=2\nlogical.cores=8\n",
    );
    let roomy = output(b"home=/home/dev\nstorage=41943040\t491134172\t100000000\t/\t/tmp\n");
    let executor = FakeExecutor::new([Ok(full)]);
    let checks = storage_checks(Ok(&ssh_bare_config()), &executor);
    assert_eq!(checks.len(), 1);
    assert_eq!(checks[0].id, "storage.ssh:example.test");
    assert_eq!(checks[0].status, CheckStatus::Fixable);
    assert_eq!(
        checks[0].detail,
        "Disk full on /: /: 0 B free, 24.69 GB reserved for root (full); \
/home/dev/Projects: 42.95 GB free, 35.66 GB reserved for root. \
Mjolnir refuses writes there, and sessions that write there wait instead of restarting."
    );
    // The probe measures the paths Mjolnir writes to on that host.
    let probe = executor.commands.borrow()[0].clone();
    let remote = probe.args.last().unwrap();
    for path in [
        ".local/share/hel/workers",
        ".local/share/hel/profiles",
        ".cache/mjolnir",
        ".cache/mbx",
        "/tmp",
    ] {
        assert!(remote.contains(path), "{path} in {remote}");
    }

    let executor = FakeExecutor::new([Ok(roomy)]);
    let checks = storage_checks(Ok(&ssh_bare_config()), &executor);
    assert_eq!(checks[0].status, CheckStatus::Ready, "{}", checks[0].detail);
}

// Hard-won: 9ef0cd60: a timed-out SSH probe was wrongly diagnosed as a missing OpenSSH installation.
#[test]
fn ssh_bare_check_probe_timeout_recommends_checking_the_host_is_reachable() {
    let executor = FakeExecutor::new([Err(anyhow::Error::new(CommandTimedOut {
        program: "ssh".into(),
        purpose: "verify SSH connectivity".into(),
        timeout: std::time::Duration::from_secs(15),
    }))]);

    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &executor);

    assert_eq!(checks[0].status, CheckStatus::Fixable);
    let remediation = checks[0].remediation.as_deref().unwrap();
    assert!(
        remediation.contains("example.test is up and reachable"),
        "{remediation}"
    );
    assert!(!remediation.contains("openssh-client"), "{remediation}");
    assert!(
        checks[0]
            .detail
            .contains("did not answer within 15 seconds"),
        "{}",
        checks[0].detail
    );
}

// Hard-won: 9ef0cd60: OpenSSH connection-timeout output was wrongly diagnosed as a missing client instead of an unreachable host.
#[test]
fn ssh_bare_check_connect_timeout_recommends_checking_the_host_is_reachable() {
    let executor = FakeExecutor::new([Ok(failed(
        b"ssh: connect to host example.test port 22: Connection timed out",
    ))]);

    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &executor);

    let remediation = checks[0].remediation.as_deref().unwrap();
    assert!(
        remediation.contains("example.test is up and reachable"),
        "{remediation}"
    );
}

/// A host-key mismatch offers key installation only with a fingerprint check.
#[test]
fn ssh_bare_check_host_key_failure_recommends_keyscan_with_a_fingerprint_caution() {
    let executor = FakeExecutor::new([Ok(failed(
        b"Host key verification failed.\nNo ECDSA host key is known for example.test",
    ))]);

    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &executor);

    assert_eq!(checks[0].status, CheckStatus::Fixable);
    let remediation = checks[0].remediation.as_deref().unwrap();
    assert!(
        remediation.contains("ssh-keyscan -H example.test >> ~/.ssh/known_hosts"),
        "{remediation}"
    );
    assert!(
        remediation.contains("Verify the fingerprint"),
        "{remediation}"
    );
}

/// An unrecognized SSH result stays visible instead of being misreported as
/// a known reachability or installation problem.
#[test]
fn ssh_bare_check_falls_back_to_quoting_an_unrecognized_ssh_failure() {
    let executor = FakeExecutor::new([Ok(failed(
        b"kex_exchange_identification: read: Connection reset by peer",
    ))]);

    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &executor);

    let remediation = checks[0].remediation.as_deref().unwrap();
    assert!(
        remediation.contains("Connection reset by peer"),
        "{remediation}"
    );
    assert!(
        remediation.contains("Run `ssh dev@example.test true` by hand"),
        "{remediation}"
    );
}

/// An untyped launch failure must not turn into incorrect OpenSSH install
/// advice.
#[test]
fn ssh_bare_check_other_launch_failure_falls_back_to_running_ssh_by_hand() {
    let executor = FakeExecutor::new([Err(anyhow!(
        "operation cancelled while verify SSH connectivity"
    ))]);

    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &executor);

    assert_eq!(checks[0].status, CheckStatus::Fixable);
    let remediation = checks[0].remediation.as_deref().unwrap();
    assert!(
        remediation.contains("Run `ssh dev@example.test true` by hand"),
        "{remediation}"
    );
    assert!(!remediation.contains("openssh-client"), "{remediation}");
}

/// Image checks must stop when the host's Podman preflight is unsupported.
#[cfg(not(target_os = "macos"))]
#[test]
fn image_checks_are_skipped_when_the_host_podman_preflight_fails() {
    let executor = FakeExecutor::new([Ok(output(b"")), Ok(output(b"podman version 3.4.7\n"))]);
    let config = config_with([(
        "podman",
        TargetTemplate::LocalPodman {
            container: container("ubuntu:24.04"),
        },
    )]);

    let checks = podman_checks(Ok(&config), &executor, false, &ApplePlatform::Linux);

    assert_eq!(checks.len(), 1);
    assert_eq!(checks[0].id, "runtime.podman");

    let info = rootless_podman_info();
    let mut responses = vec![
        Ok(output(b"podman version 5.4.2\n")),
        Ok(output(info.as_bytes())),
    ];
    responses.extend([Ok(output(b"")), Ok(failed(b"")), Ok(output(b""))]);
    let executor = FakeExecutor::new(responses);
    let config = config_with([
        (
            "alpha",
            TargetTemplate::LocalPodman {
                container: container("ubuntu:24.04"),
            },
        ),
        (
            "beta",
            TargetTemplate::LocalPodman {
                container: container("ghcr.io/example/dev:1"),
            },
        ),
    ]);
    let checks = podman_checks(Ok(&config), &executor, false, &ApplePlatform::Linux);
    assert_eq!(
        checks
            .iter()
            .map(|check| check.id.as_str())
            .collect::<Vec<_>>(),
        vec![
            "runtime.podman",
            "runtime.podman.image.alpha",
            "runtime.podman.image.beta",
            "runtime.podman.image.podman"
        ]
    );
    assert_eq!(checks[1].status, CheckStatus::Ready);
    assert_eq!(checks[2].status, CheckStatus::Fixable);
    assert_eq!(checks[3].status, CheckStatus::Ready);
}

/// With no target blocks in config.toml, the dashboard still offers the
/// built-in `podman` target, and doctor's engine and image checks cover it;
/// the worker-binary checks said "No container target is configured" and the
/// freshness check for Linux targets was missing (launch finding R5-2). A
/// built-in target whose engine is unavailable needs no worker.
// Hard-won: 435bf565: doctor omitted worker and architecture checks for a ready built-in target absent from config.toml.
#[cfg(not(target_os = "macos"))]
#[test]
fn worker_checks_cover_a_built_in_target_whose_engine_is_ready() {
    let engines = [
        DoctorCheck::ready(
            "runtime.podman",
            "Rootless Podman",
            "Podman 5.7.0 has a valid rootless UID map.",
        ),
        DoctorCheck::unsupported(
            "runtime.docker",
            "Docker",
            "Docker is not available, so the built-in `docker` target is marked unavailable.",
        ),
    ];

    let offered = offered_targets(&Config::default(), &engines);

    let ids = worker_binary_checks(Ok(&offered))
        .into_iter()
        .map(|check| check.id)
        .collect::<Vec<_>>();
    assert_eq!(ids, ["worker.podman"]);
    assert_eq!(
        container_worker_architectures(Ok(&offered)),
        [normalized_worker_architecture(std::env::consts::ARCH)]
    );

    let configured = config_with([(
        "pd",
        TargetTemplate::LocalPodman {
            container: container("example.test/own:latest"),
        },
    )]);
    let engines = [DoctorCheck::unsupported(
        "runtime.podman",
        "Rootless Podman",
        "Podman is not installed.",
    )];
    let offered = offered_targets(&configured, &engines);
    let ids = worker_binary_checks(Ok(&offered))
        .into_iter()
        .map(|check| check.id)
        .collect::<Vec<_>>();
    assert_eq!(ids, ["worker.pd"]);
}

/// Settings opens with `prefix+s`; F7 is not bound, so no fix may send the
/// user there, and every fix names the key the configuration binds.
// Hard-won: 0f46ecf5: doctor fixes named F7 even though Settings is opened with the configured prefix and s.
#[test]
fn settings_fixes_name_the_bound_settings_key() {
    let directory = tempfile::tempdir().unwrap();
    let missing = directory.path().join("missing.toml");
    let (_, checks) = configuration_checks(&missing);
    let empty = Config::default();
    let executor = FakeExecutor::new([]);
    let checks = checks
        .into_iter()
        .chain(harness_checks(Ok(&empty), &executor))
        .collect::<Vec<_>>();
    for check in &checks {
        let remediation = check.remediation.as_deref().unwrap_or_default();
        assert!(!remediation.contains("F7"), "{remediation}");
    }
    assert!(
        checks
            .iter()
            .filter_map(|check| check.remediation.as_deref())
            .all(|fix| !fix.contains("Settings") || fix.contains("ctrl+b s")),
        "{checks:?}"
    );
}

/// An installed user has no repository checkout, so the Podman fix links the
/// published guide, and the human report prints the fix once, not also inside
/// the detail.
// Hard-won: 527f018a: installed users were sent to a repository docs path and the Podman fix was printed twice.
#[cfg(unix)]
#[test]
fn session_environment_reports_node_paths_and_installs_missing_with_curl() {
    let home = tempfile::tempdir().unwrap();
    let bin = home.path().join("tools");
    std::fs::create_dir_all(&bin).unwrap();
    for name in ["node", "npm", "npx"] {
        std::fs::write(bin.join(name), b"").unwrap();
    }
    let environment = BTreeMap::from([("PATH".to_owned(), bin.to_string_lossy().into_owned())]);

    let ready = session_environment_check_from(
        Path::new("/bin/zsh"),
        &environment,
        Duration::from_millis(1200),
    );
    assert_eq!(ready.status, CheckStatus::Ready, "{ready:?}");
    assert!(
        ready
            .detail
            .contains("zsh as an interactive login shell (1200 ms)"),
        "{}",
        ready.detail
    );
    assert!(
        ready.detail.contains(bin.join("node").to_str().unwrap()),
        "{}",
        ready.detail
    );

    std::fs::remove_file(bin.join("npm")).unwrap();
    let warning = session_environment_check_from(
        Path::new("/bin/zsh"),
        &environment,
        Duration::from_millis(1200),
    );
    assert_eq!(warning.status, CheckStatus::Warning, "{warning:?}");
    assert!(warning.detail.contains("has no npm,"), "{}", warning.detail);
    assert!(
        warning.detail.contains("it has no curl"),
        "{}",
        warning.detail
    );
    assert!(
        warning
            .remediation
            .as_deref()
            .unwrap_or_default()
            .contains("Node.js 22"),
        "{warning:?}"
    );

    std::fs::write(bin.join("curl"), b"").unwrap();
    let managed = session_environment_check_from(
        Path::new("/bin/zsh"),
        &environment,
        Duration::from_millis(1200),
    );
    assert_eq!(managed.status, CheckStatus::Ready, "{managed:?}");
    assert!(
        managed.detail.contains("will install its pinned Node.js"),
        "{}",
        managed.detail
    );

    std::fs::remove_file(bin.join("npx")).unwrap();
    let two = session_environment_check_from(
        Path::new("/bin/zsh"),
        &environment,
        Duration::from_millis(1200),
    );
    assert!(two.detail.contains("has no npm and npx."), "{}", two.detail);
}

#[test]
fn macos_doctor_reports_podman_unsupported_without_running_it() {
    let executor = FakeExecutor::new([]);
    let platform = ApplePlatform::Macos {
        architecture: "aarch64".into(),
        major_version: 26,
    };
    let check = local_podman_runtime_check(&executor, &platform);
    assert_eq!(check.status, CheckStatus::Unsupported);
    assert!(check.detail.contains("use Apple container or Docker"));
    assert!(executor.commands.borrow().is_empty());
}

#[cfg(not(target_os = "macos"))]
#[test]
fn missing_podman_names_its_fix_once_and_links_the_published_guide() {
    for response in [
        Err(anyhow!("No such file or directory (os error 2)")),
        Ok(failed(b"podman: command not found")),
    ] {
        let check =
            local_podman_runtime_check(&FakeExecutor::new([response]), &ApplePlatform::Linux);
        assert_eq!(check.status, CheckStatus::Fixable);
        let remediation = check.remediation.as_deref().unwrap();
        let mut human = Vec::new();
        render_human(std::slice::from_ref(&check), &mut human).unwrap();
        let human = String::from_utf8(human).unwrap();
        assert!(!human.contains("docs/PODMAN.md"), "{human}");
        assert!(
            remediation.contains("https://mjolnir.brokk.ai/podman/"),
            "{remediation}"
        );
        assert_eq!(human.matches("sudo apt install").count(), 1, "{human}");
    }
}

/// The README and the quickstart list five agents. The check that says none
/// was found named four and left out Muse Code, which discovery does look
/// for (launch finding R13-12).
// Hard-won: caf9d80a: setup and doctor omitted Muse from their supported-agent list despite discovering it.
#[test]
fn missing_harness_homes_name_every_supported_agent() {
    let check = harness_discovery_check_from(&[], false, "ctrl+b s");

    assert_eq!(
        check.detail,
        "No Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, Antigravity, or MiniMax Code home was found in the default or environment-overridden locations."
    );
}

#[test]
fn a_worker_rebuilt_after_the_daemon_started_is_reported_as_changed() {
    let directory = tempfile::tempdir().unwrap();
    let worker = directory.path().join("mj-worker");
    std::fs::write(&worker, b"worker").unwrap();
    let started_at = "2026-09-17T23:48:36Z";
    let started: SystemTime = chrono::DateTime::parse_from_rfc3339(started_at)
        .unwrap()
        .into();
    let file = std::fs::File::options().write(true).open(&worker).unwrap();

    file.set_times(std::fs::FileTimes::new().set_modified(started - Duration::from_secs(60)))
        .unwrap();
    assert!(
        !worker_changed_since_daemon_start(&worker, started_at).unwrap(),
        "a worker older than the daemon is the one that daemon pinned"
    );

    file.set_times(std::fs::FileTimes::new().set_modified(started + Duration::from_secs(60)))
        .unwrap();
    assert!(
        worker_changed_since_daemon_start(&worker, started_at).unwrap(),
        "a worker rebuilt after the daemon started is not the one it serves"
    );
}

// Hard-won: d7afd671: setup instructions rejected supported Podman 4.0 releases.
#[test]
fn linux_instructions_embed_podman_postconditions_and_doctor_loop() {
    let instructions = setup_instructions(InstructionsPlatform::Linux);
    assert!(instructions.contains("mj doctor --json"));
    assert!(instructions.contains("mj doctor --json --smoke"));
    assert!(instructions.contains("podman info --format json"));
    assert!(instructions.contains("Podman **4.0.0 or newer**"));
    assert!(instructions.contains("kind = \"docker\""));
    assert!(instructions.contains("--opt type=overlay"));
}

// Hard-won: 592318d8: setup instructions used the old product name and misstated local-bare prerequisites.
#[test]
fn setup_instructions_name_mjolnir_and_the_local_bare_prerequisites() {
    for platform in [InstructionsPlatform::Linux, InstructionsPlatform::Macos] {
        let instructions = setup_instructions(platform);
        assert!(!instructions.contains("Hel"), "{instructions}");
        assert!(instructions.contains("## Local bare runtime"));
        assert!(instructions.contains("installs its own pinned Node.js"));
        assert!(instructions.ends_with('\n'));
        assert!(!instructions.contains("](#"), "{instructions}");
        assert!(!instructions.contains("keep-id:uid=,"));
        assert!(!instructions.contains("Disposable EC2"));
        assert!(instructions.contains("installs its own pinned Node.js"));
    }
    let macos = setup_instructions(InstructionsPlatform::Macos);
    assert!(!macos.contains("podman"), "{macos}");
    assert!(macos.contains("Docker Desktop") && macos.contains("Apple container"));
}

/// Releases before this one wrote Mjolnir's own refs into user repositories
/// and could leave a scratch index behind. Doctor tells the user what is there
/// and how to remove it, and changes nothing itself.
// Hard-won: #1065: interrupted review captures left large refs and scratch indexes in the user’s repository.
// Hard-won: #1542: doctor cleanup must retain the managed base's GC root.
#[test]
fn review_leftovers_are_reported_and_left_alone() {
    use crate::controller::test_support::{committed_repository, test_git};
    let repository = committed_repository();
    let git_dir = repository.path().join(".git");
    std::fs::create_dir_all(git_dir.join("refs/hel/worktrees/gone")).unwrap();
    std::fs::write(git_dir.join("refs/hel/review-capture"), "a".repeat(41)).unwrap();
    std::fs::write(
        git_dir.join("refs/hel/worktrees/gone/review-baseline"),
        "c".repeat(41),
    )
    .unwrap();
    std::fs::write(
        git_dir.join("packed-refs"),
        format!("{} refs/hel/review-baseline\n", "b".repeat(40)),
    )
    .unwrap();
    std::fs::create_dir_all(git_dir.join("refs/mj")).unwrap();
    std::fs::write(git_dir.join("refs/mj/review-baseline"), "d".repeat(41)).unwrap();
    let mut packed = std::fs::read_to_string(git_dir.join("packed-refs")).unwrap();
    packed.push_str(&format!("{} refs/mj/reviewed/tree\n", "e".repeat(40)));
    std::fs::write(git_dir.join("packed-refs"), packed).unwrap();
    let base_ref = mj_core::targets::HistoryCutoff::BASE_REF;
    std::fs::write(git_dir.join(base_ref), "f".repeat(41)).unwrap();
    std::fs::write(git_dir.join(format!("{base_ref}-extra")), "e".repeat(41)).unwrap();
    let mut packed = std::fs::read_to_string(git_dir.join("packed-refs")).unwrap();
    packed.push_str(&format!("{} {base_ref}\n", "f".repeat(40)));
    std::fs::write(git_dir.join("packed-refs"), packed).unwrap();
    let scratch = git_dir.join("hel-review-index-AbCdEf");
    std::fs::write(&scratch, b"scratch").unwrap();

    let residue = crate::doctor::review_residue(repository.path());

    assert_eq!(
        residue.refs,
        [
            "refs/hel/review-baseline",
            "refs/hel/review-capture",
            "refs/hel/worktrees/gone/review-baseline",
            "refs/mj/base",
            "refs/mj/base-extra",
            "refs/mj/review-baseline",
            "refs/mj/reviewed/tree"
        ]
    );
    // Both markers are required; an incomplete managed marker is residue too.
    test_git(repository.path(), &["config", "mj.remoteWorkspace", "true"]);
    assert_eq!(
        crate::doctor::review_residue(repository.path()).refs,
        residue.refs
    );
    test_git(
        repository.path(),
        &["config", "mj.baseCommit", &"f".repeat(40)],
    );
    let managed = crate::doctor::review_residue(repository.path());
    assert_eq!(
        managed.refs,
        residue
            .refs
            .iter()
            .filter(|name| *name != base_ref)
            .cloned()
            .collect::<Vec<_>>()
    );
    assert!(
        git_dir.join(base_ref).exists(),
        "doctor leaves the managed pin alone"
    );
    // Packed-only base pins obey the same ownership rule.
    std::fs::remove_file(git_dir.join(base_ref)).unwrap();
    assert_eq!(
        crate::doctor::review_residue(repository.path()).refs,
        managed.refs
    );
    test_git(
        repository.path(),
        &["config", "mj.remoteWorkspace", "false"],
    );
    assert_eq!(
        crate::doctor::review_residue(repository.path()).refs,
        residue.refs
    );
    assert_eq!(residue.scratch_indexes, std::slice::from_ref(&scratch));
    assert!(
        scratch.is_file() && git_dir.join("refs/hel/review-capture").is_file(),
        "doctor reports; it never removes anything from a user's repository"
    );
    assert_eq!(
        std::fs::read_to_string(git_dir.join("refs/hel/review-capture")).unwrap(),
        "a".repeat(41)
    );
    assert_eq!(std::fs::read_to_string(&scratch).unwrap(), "scratch");

    let clean = tempfile::tempdir().unwrap();
    std::fs::create_dir_all(clean.path().join(".git/refs/heads")).unwrap();
    let clean_residue = crate::doctor::review_residue(clean.path());
    assert!(clean_residue.refs.is_empty());
    assert!(clean_residue.scratch_indexes.is_empty());
}

/// R2-6: every running session's own managed clone holds
/// `refs/hel/review-baseline`, and doctor reported each one as left in a
/// repository Mjolnir does not own. A managed checkout is Mjolnir's working
/// state, and a repository a live session works in has its refs in use.
// Hard-won: c69618f4: doctor reported active sessions’ managed refs as user-owned leftover residue and failed.
#[test]
fn review_leftovers_skip_managed_checkouts_and_repositories_in_use() {
    use crate::controller::test_support::checkpoint_test_session;
    use mj_core::state::{
        ManagedCheckoutKind, ManagedWorktree, ManagedWorktreeTarget, SessionState,
    };
    use std::path::PathBuf;

    let project = PathBuf::from("/srv/project");
    let managed = |id: &str, kind: ManagedCheckoutKind, state: SessionState| {
        let directory = match kind {
            ManagedCheckoutKind::Clone => "clones",
            ManagedCheckoutKind::Worktree => "worktrees",
        };
        let root = project.join(".mj").join(directory).join(id);
        let mut session = checkpoint_test_session(id);
        session.state = state;
        session.project_directory = Some(root.clone());
        session.managed_worktree = Some(Box::new(ManagedWorktree {
            kind,
            source_project_directory: project.clone(),
            source_repository: project.clone(),
            worktree_root: root,
            branch: format!("mj/{id}"),
            target: ManagedWorktreeTarget::Local,
            base_commit: None,
        }));
        session
    };
    let running_clone = managed("a1", ManagedCheckoutKind::Clone, SessionState::Running);
    let stopped_clone = managed("b2", ManagedCheckoutKind::Clone, SessionState::Stopped);
    let mut live_bare = checkpoint_test_session("c3");
    live_bare.project_directory = Some(PathBuf::from("/home/me/live"));
    let mut stopped_bare = checkpoint_test_session("d4");
    stopped_bare.state = SessionState::Stopped;
    stopped_bare.project_directory = Some(PathBuf::from("/home/me/stopped"));

    let sessions = [&running_clone, &stopped_clone, &live_bare, &stopped_bare];
    let repositories = crate::doctor::review_residue_repositories(
        [project.clone(), PathBuf::from("/srv/other/.mj/clones/e5/")],
        &sessions,
    );
    assert_eq!(
        repositories,
        [PathBuf::from("/home/me/stopped"), project.clone()],
        "only repositories a person works in by hand, and not while a live session uses them"
    );

    // A linked worktree shares its refs with the repository it came from, so
    // a live worktree session keeps that repository out of the report.
    let running_worktree = managed("f6", ManagedCheckoutKind::Worktree, SessionState::Running);
    let repositories =
        crate::doctor::review_residue_repositories([project.clone()], &[&running_worktree]);
    assert!(repositories.is_empty(), "{repositories:?}");
}

// Hard-won: 871a4d9b: one unresolved profile credential stopped the whole config and daemon upgrade instead of a per-profile readiness refusal.
#[test]
fn doctor_reports_a_profile_or_target_that_cannot_start_with_the_fix() {
    let directory = tempfile::tempdir().unwrap();
    let home = directory.path().join("deepseek");
    std::fs::create_dir(&home).unwrap();
    std::fs::write(
        home.join("config.toml"),
        "model_provider = \"deepseek\"\n\n[model_providers.deepseek]\n\
         base_url = \"https://api.deepseek.com\"\nwire_api = \"responses\"\nenv_key = \"MJ_TEST_UNSET_PROVIDER_KEY\"\n",
    )
    .unwrap();
    let dsh = directory.path().join("dsh");
    std::fs::create_dir(&dsh).unwrap();
    let limit = mj_core::harness_runtime::DSH_ACP_INSTRUCTIONS_LIMIT;
    std::fs::write(dsh.join("AGENTS.md"), "x".repeat(limit + 1)).unwrap();
    let config_path = directory.path().join("config.toml");
    std::fs::write(
        &config_path,
        format!(
            "version = {}\n\n[profiles.deepseek]\nkind = \"codex\"\nhome = {:?}\n\n\
             [profiles.dsh]\nkind = \"dsh\"\nhome = {:?}\n\n\
             [profiles.dsh.environment]\nDEEPSEEK_API_KEY = \"sk-dummy\"\n\n\
             [targets.boxed]\nkind = \"podman\"\nimage = \"example\"\n\n\
             [targets.boxed.environment]\nTOKEN = {{ from_secret = \"TOKEN\" }}\n",
            mj_core::config::CONFIG_VERSION,
            home.to_string_lossy(),
            dsh.to_string_lossy()
        ),
    )
    .unwrap();
    // The configuration loads even though neither can start.
    let config = Config::load_from(&config_path).unwrap();

    let profiles = harness_checks(Ok(&config), &AlwaysFailingExecutor);
    let profile = profiles
        .iter()
        .find(|check| check.id == "harness.deepseek")
        .expect("the profile is reported");
    assert_eq!(profile.status, CheckStatus::Fixable);
    assert!(
        profile
            .detail
            .contains("export MJ_TEST_UNSET_PROVIDER_KEY and run `mj daemon restart`"),
        "{}",
        profile.detail
    );
    // Hard-won: DSH campaign 2026-10-23: doctor reported a DSH profile ready while its AGENTS.md could not be loaded
    let dsh_check = profiles
        .iter()
        .find(|check| check.id == "harness.dsh")
        .expect("the DSH profile is reported");
    assert_eq!(dsh_check.status, CheckStatus::Fixable);
    assert!(
        dsh_check.detail.contains(&format!(
            "{} is {} bytes, but dsh-acp loads at most {limit} bytes",
            dsh.join("AGENTS.md").display(),
            limit + 1
        )),
        "{}",
        dsh_check.detail
    );

    let target = secret_checks(Ok(&config), &config_path)
        .into_iter()
        .find(|check| check.id == "targets.boxed.environment")
        .expect("the target is reported");
    assert_eq!(target.status, CheckStatus::Fixable);
    assert!(
        target.detail.contains("TOKEN = { from_secret"),
        "{}",
        target.detail
    );
}

#[test]
fn doctor_reports_an_inline_token_provider_as_usage_priced() {
    let home = tempfile::tempdir().unwrap();
    std::fs::write(
        home.path().join("config.toml"),
        "model_provider = \"deepseek\"\n[model_providers.deepseek]\n\
         base_url = \"https://api.deepseek.com/v1\"\nwire_api = \"responses\"\n\
         experimental_bearer_token = \"inline-key\"\n",
    )
    .unwrap();
    let profile = HarnessProfile {
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };
    assert_eq!(
        profile_quota_source(&profile),
        "pay-per-use through api.deepseek.com, counted as 100% left when choosing a sub-agent's profile"
    );
}

#[test]
fn doctor_points_plain_text_credentials_at_the_secrets_file_and_checks_its_mode() {
    use mj_core::config::{Environment, EnvironmentValue, SecretResolver, with_secret_resolver};

    let directory = tempfile::tempdir().unwrap();
    let config_path = directory.path().join("config.toml");
    let secrets = directory.path().join(mj_core::config::SECRETS_FILE);
    let mut config = Config::default();
    let mut literal = Environment::new();
    literal.insert("ZAI_API_KEY".into(), "plain".into());
    literal.insert("PATH".into(), "/usr/bin".into());
    config.profiles.insert(
        "plain".into(),
        HarnessProfile {
            environment: literal,
            ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, "/profiles/plain")
        },
    );
    let referenced = with_secret_resolver(
        SecretResolver::fixed(
            Default::default(),
            [("ZAI_API_KEY".to_owned(), "stored".to_owned())].into(),
        ),
        || {
            Environment::from_sources(
                [(
                    "ZAI_API_KEY".to_owned(),
                    EnvironmentValue::FromSecret("ZAI_API_KEY".into()),
                )]
                .into(),
            )
        },
    );
    config.profiles.insert(
        "referenced".into(),
        HarnessProfile {
            environment: referenced,
            ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, "/profiles/referenced")
        },
    );
    let mut target = container("ghcr.io/example/agent:latest");
    target.environment.insert("GH_TOKEN".into(), "plain".into());
    config.targets.insert(
        "podman".into(),
        TargetTemplate::LocalPodman { container: target },
    );

    let checks = secret_checks(Ok(&config), &config_path);
    let ids: Vec<&str> = checks.iter().map(|check| check.id.as_str()).collect();
    assert_eq!(
        ids,
        ["profiles.plain.secrets", "targets.podman.secrets"],
        "{checks:#?}"
    );
    assert!(
        checks
            .iter()
            .all(|check| check.status == CheckStatus::Warning)
    );
    let remediation = checks[0].remediation.as_deref().unwrap();
    assert!(
        remediation.contains("from_secret") && remediation.contains(&secrets.display().to_string()),
        "{remediation}"
    );
    assert!(checks[0].detail.contains("ZAI_API_KEY") && !checks[0].detail.contains("PATH"));

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::write(&secrets, "ZAI_API_KEY = \"stored\"\n").unwrap();
        std::fs::set_permissions(&secrets, std::fs::Permissions::from_mode(0o644)).unwrap();
        let file_check = secret_checks(Ok(&config), &config_path).remove(0);
        assert_eq!(file_check.id, "secrets.file");
        assert_eq!(file_check.status, CheckStatus::Warning);
        assert!(
            file_check
                .remediation
                .as_deref()
                .unwrap()
                .contains("chmod 600")
        );
        std::fs::set_permissions(&secrets, std::fs::Permissions::from_mode(0o600)).unwrap();
        let file_check = secret_checks(Ok(&config), &config_path).remove(0);
        assert_eq!(file_check.status, CheckStatus::Ready, "{file_check:?}");
    }
}

/// The remote Apple container check runs every probe on the far side of SSH,
/// and its failure names the one thing that is missing (a running daemon)
/// rather than an unreachable host.
#[cfg(target_arch = "x86_64")]
#[test]
fn remote_apple_without_platform_requires_an_arm_worker() {
    let mut config = Config::default();
    config.targets.insert(
        "mac-apple".into(),
        serde_json::from_value(serde_json::json!({
            "kind": "ssh-apple-container",
            "host": "mac.test",
            "image": "example.invalid/agent:latest"
        }))
        .unwrap(),
    );
    assert_eq!(container_worker_architectures(Ok(&config)), ["aarch64"]);
}

#[test]
fn remote_apple_container_check_reports_a_stopped_daemon_and_a_present_image() {
    let ssh = RuntimeSshTarget {
        destination: "dev@mac.example.test".to_owned(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let ready = FakeExecutor::new([
        Ok(output(b"")),
        Ok(output(b"Darwin arm64\n")),
        Ok(output(b"26.1\n")),
        Ok(output(b"container 1.2.3\n")),
        Ok(output(br#"{"status":"running"}"#)),
        Ok(output(b"")),
    ]);
    let check = ssh_apple_container_check(
        "mac-apple",
        &ssh,
        "example.invalid/agent:latest",
        &ready,
        false,
    );
    assert_eq!(check.status, CheckStatus::Ready);
    assert_eq!(check.id, "runtime.ssh-apple-container.mac-apple");
    assert!(check.detail.contains("1.2.3"), "{}", check.detail);
    assert!(check.detail.contains("present"), "{}", check.detail);
    assert!(
        ready
            .commands
            .borrow()
            .iter()
            .all(|command| command.program == "ssh")
    );

    let stopped = FakeExecutor::new([
        Ok(output(b"")),
        Ok(output(b"Darwin arm64\n")),
        Ok(output(b"26.1\n")),
        Ok(output(b"container 1.2.3\n")),
        Ok(CommandOutput {
            status: 1,
            stdout: br#"{"status":"unregistered"}"#.to_vec(),
            stderr: Vec::new(),
        }),
    ]);
    let check = ssh_apple_container_check(
        "mac-apple",
        &ssh,
        "example.invalid/agent:latest",
        &stopped,
        false,
    );
    assert_eq!(check.status, CheckStatus::Warning);
    assert!(
        check.detail.contains("service is stopped"),
        "{}",
        check.detail
    );
    assert!(check.remediation.is_none());
    assert_eq!(stopped.commands.borrow().len(), 5);
    assert!(
        stopped.commands.borrow()[4]
            .args
            .last()
            .unwrap()
            .ends_with("'status' '--format' 'json'")
    );
}

#[test]
fn apple_container_doctor_smoke_starts_stopped_services_before_creating_a_container() {
    use mj_controller::test_isolation::{IsolatedTest, test_name};

    const CHILD: &str = "MJ_TEST_APPLE_CONTAINER_DOCTOR_SMOKE";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "apple_container_doctor_smoke_starts_stopped_services_before_creating_a_container",
        ))
        .env(CHILD, "1")
        .env("MJ_INSTANCE", "apple-container-doctor-smoke")
        .isolated_store(root.path())
        .run();
        return;
    }

    let ssh = RuntimeSshTarget {
        destination: "dev@mac.example.test".into(),
        ssh_args: vec![],
        os: Default::default(),
    };
    let platform = ApplePlatform::Macos {
        architecture: "arm64".into(),
        major_version: 27,
    };
    let image = "example.invalid/apple-smoke:1";
    for remote in [false, true] {
        let stopped = CommandOutput {
            status: 1,
            stdout: br#"{"status":"unregistered"}"#.to_vec(),
            stderr: vec![],
        };
        let remote_probes = remote
            .then(|| {
                [
                    Ok(output(b"")),
                    Ok(output(b"Darwin arm64")),
                    Ok(output(b"27.0.1")),
                ]
            })
            .into_iter()
            .flatten();
        let executor = FakeExecutor::new(remote_probes.chain([
            Ok(output(b"container 1.7.0")),
            Ok(stopped.clone()),
            Ok(stopped),
            Ok(output(b"")),
            Ok(output(br#"{"status":"running"}"#)),
            Ok(output(b"")),
            Ok(output(b"")),
            Ok(output(b"")),
        ]));
        let check = if remote {
            ssh_apple_container_check("mac", &ssh, image, &executor, true)
        } else {
            apple_container_check(&platform, &executor, true, image.into())
        };
        assert_eq!(check.status, CheckStatus::Ready, "{check:?}");
        let commands = executor.commands.borrow();
        let purposes = commands
            .iter()
            .map(|command| command.purpose.as_str())
            .collect::<Vec<_>>();
        assert_eq!(
            &purposes[usize::from(remote) * 3 + 2..usize::from(remote) * 3 + 5],
            [
                "check Apple container runtime",
                "start Apple container runtime",
                "check Apple container runtime",
            ],
        );
        assert!(executor.responses.borrow().is_empty());
    }
}

/// A host that does not answer has one problem, not two: its GitHub check
/// waits for the SSH check to pass, and then runs on the host under the same
/// strict host-key checking.
#[test]
fn ssh_bare_github_check_runs_only_on_a_reachable_host() {
    let unreachable = FakeExecutor::new([Ok(failed(
        b"ssh: connect to host example.test port 22: Connection timed out",
    ))]);
    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &unreachable);
    assert_eq!(
        checks
            .iter()
            .map(|check| check.id.as_str())
            .collect::<Vec<_>>(),
        ["runtime.ssh-bare.builder"]
    );

    let reachable = FakeExecutor::new([
        Ok(output(b"")),
        // Git on the host rewrites neither SSH spelling, so SSH decides.
        Ok(output(b"git@github.com:octocat/hello-world.git")),
        Ok(output(b"ssh://git@github.com/octocat/hello-world.git")),
        Ok(failed(
            b"Hi octocat! You've successfully authenticated, but GitHub does not provide shell access.",
        )),
    ]);
    let checks = ssh_bare_checks(Ok(&ssh_bare_config()), &reachable);
    assert_eq!(checks[1].id, "github.ssh-bare.builder");
    assert_eq!(checks[1].status, CheckStatus::Ready);
    let commands = reachable.commands.borrow();
    assert_eq!(&commands[3].args[..2], ["-o", "StrictHostKeyChecking=yes"]);
    assert!(
        commands[3]
            .args
            .last()
            .unwrap()
            .contains("'StrictHostKeyChecking=yes' '-o' 'ConnectTimeout=5' 'git@github.com'"),
        "{:?}",
        commands[3].args
    );
}

// Hard-won: e32a6aeef: the default localhost target, not saved in config.toml, got no GitHub check.
#[test]
fn the_default_local_target_gets_a_github_check() {
    if !crate::targets::HOST_RUNS_WORKERS {
        return;
    }
    let checks = local_bare_github_checks(Ok(&Config::default()), &AlwaysFailingExecutor);
    assert_eq!(
        checks
            .iter()
            .map(|check| check.id.as_str())
            .collect::<Vec<_>>(),
        ["github.local-bare.localhost"]
    );
}

#[test]
fn golden_doctor_reports_what_aws_credentials_bedrock_sessions_receive() {
    let home = tempfile::tempdir().unwrap();
    let profile = |role: Option<mj_core::config::AwsRoleConfig>| HarnessProfile {
        environment: [
            ("CLAUDE_CODE_USE_BEDROCK".to_owned(), "1".to_owned()),
            ("AWS_PROFILE".to_owned(), "work".to_owned()),
        ]
        .into_iter()
        .collect(),
        aws: role,
        ..mj_core::config::HarnessProfile::new(HarnessKind::Claude, home.path().to_path_buf())
    };
    let role = mj_core::config::AwsRoleConfig {
        role_arn: "arn:aws:iam::123456789012:role/mj-bedrock".into(),
        session_policy: None,
        session_policy_arns: Vec::new(),
        duration_seconds: None,
        source_identity: false,
    };
    let containers: BTreeMap<String, TargetTemplate> = [(
        "podman".to_owned(),
        TargetTemplate::LocalPodman {
            container: container("ghcr.io/example/dev:1"),
        },
    )]
    .into_iter()
    .collect();
    let local_only: BTreeMap<String, TargetTemplate> =
        [("localhost".to_owned(), TargetTemplate::LocalBare)]
            .into_iter()
            .collect();
    let recorded = crate::aws_assume_role::test_fixtures::ASSUME_ROLE;
    let granted = {
        let mut output: serde_json::Value = serde_json::from_str(recorded).unwrap();
        output["Credentials"]["Expiration"] = "2099-01-01T00:00:00+00:00".into();
        serde_json::to_vec(&output).unwrap()
    };
    let denied = crate::aws_assume_role::test_fixtures::ACCESS_DENIED;

    let mut checks = Vec::new();
    // No role: sessions on the container target get the host's credentials.
    checks.extend(aws_scope_check(
        "bedrock",
        &profile(None),
        &containers,
        &AlwaysFailingExecutor,
    ));
    // No role, but only raw local sessions, which read the host's files anyway.
    assert!(
        aws_scope_check(
            "bedrock",
            &profile(None),
            &local_only,
            &AlwaysFailingExecutor
        )
        .is_empty()
    );
    // A role the host's login can assume.
    let ok = FakeExecutor::new([Ok(output(&granted))]);
    checks.extend(aws_scope_check(
        "bedrock",
        &profile(Some(role.clone())),
        &containers,
        &ok,
    ));
    let probe = ok.commands.borrow();
    let name = probe[0]
        .args
        .windows(2)
        .find(|args| args[0] == "--role-session-name")
        .map(|args| args[1].clone())
        .unwrap();
    assert!(
        name.strip_prefix("mj-").is_some_and(|id| id.len() == 32
            && id
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))),
        "{name}"
    );
    drop(probe);
    // A role the host's login cannot assume.
    let refused = FakeExecutor::new([Ok(failed(denied))]);
    checks.extend(aws_scope_check(
        "bedrock",
        &profile(Some(role.clone())),
        &containers,
        &refused,
    ));
    // A role on a profile that only runs raw local sessions has no effect.
    checks.extend(aws_scope_check(
        "bedrock",
        &profile(Some(role.clone())),
        &local_only,
        &AlwaysFailingExecutor,
    ));
    let mixed_role = role;

    let mixed: BTreeMap<String, TargetTemplate> = [
        (
            "podman".to_owned(),
            TargetTemplate::LocalPodman {
                container: container("ghcr.io/example/dev:1"),
            },
        ),
        ("localhost".to_owned(), TargetTemplate::LocalBare),
        (
            "own-identity".to_owned(),
            TargetTemplate::LocalDocker {
                container: ContainerTemplate {
                    environment: [("AWS_PROFILE".to_owned(), "team".to_owned())]
                        .into_iter()
                        .collect(),
                    ..container("ghcr.io/example/dev:1")
                },
            },
        ),
    ]
    .into_iter()
    .collect();
    let granted_again = FakeExecutor::new([Ok(output(&granted))]);
    checks.extend(aws_scope_check(
        "bedrock",
        &profile(Some(mixed_role)),
        &mixed,
        &granted_again,
    ));

    // A table on a profile that does not use the AWS chain has no effect;
    // sessions run, and doctor says so.
    let not_bedrock = HarnessProfile {
        aws: Some(mj_core::config::AwsRoleConfig {
            role_arn: "arn:aws:iam::123456789012:role/mj-bedrock".into(),
            session_policy: None,
            session_policy_arns: Vec::new(),
            duration_seconds: None,
            source_identity: false,
        }),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Claude, home.path().to_path_buf())
    };
    checks.extend(aws_scope_check(
        "claude",
        &not_bedrock,
        &containers,
        &AlwaysFailingExecutor,
    ));

    // A role on a Codex profile whose provider configuration cannot be read:
    // unknown is not "not Bedrock", so doctor asks the same question launch and
    // the sync do, and reports the read error instead of dismissing the role.
    let unreadable = tempfile::tempdir().unwrap();
    std::fs::write(
        unreadable.path().join("config.toml"),
        "model_provider = [unterminated",
    )
    .unwrap();
    let unreadable_profile = HarnessProfile {
        aws: Some(mj_core::config::AwsRoleConfig {
            role_arn: "arn:aws:iam::123456789012:role/mj-bedrock".into(),
            session_policy: None,
            session_policy_arns: Vec::new(),
            duration_seconds: None,
            source_identity: false,
        }),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, unreadable.path().to_path_buf())
    };
    checks.extend(aws_scope_check(
        "codex-bedrock",
        &unreadable_profile,
        &containers,
        &AlwaysFailingExecutor,
    ));

    let mut rendered = Vec::new();
    render_human(&checks, &mut rendered).expect("render doctor checks");
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "doctor-aws-scope-checks",
        &String::from_utf8(rendered).unwrap(),
    );
}

#[test]
fn golden_doctor_retired_harness_sessions() {
    use mj_controller::test_isolation::{IsolatedTest, test_name};
    use mj_store::database::{self, test_fixtures};

    const CHILD: &str = "MJ_TEST_RETIRED_HARNESS_DOCTOR";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "golden_doctor_retired_harness_sessions",
        ))
        .env(CHILD, "1")
        .env("MJ_INSTANCE", "retired-harness-doctor")
        .isolated_store(root.path())
        .run();
        return;
    }

    assert!(retired_harness_sessions_check().is_none());
    let _writer = database::install_isolated_test_writer();
    let mut session = test_fixtures::checkpoint_test_session("retired-session");
    session.target_template_id = "remote-podman".into();
    database::save_session(&session).unwrap();
    assert!(retired_harness_sessions_check().is_none());
    test_fixtures::retire_test_harness(&session.id).unwrap();

    let mut rendered = Vec::new();
    render_human(&[retired_harness_sessions_check().unwrap()], &mut rendered).unwrap();
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "doctor-retired-harness-sessions",
        std::str::from_utf8(&rendered).unwrap(),
    );
}
