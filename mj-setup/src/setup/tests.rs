use std::cell::RefCell;
use std::fs;

use super::*;
use crate::targets::CommandOutput;
use anyhow::Result;

#[test]
fn an_api_key_codex_profile_is_authenticated_by_its_configuration_file() {
    let home = tempfile::tempdir().unwrap();
    let executor = FakeExecutor::succeeds();
    let profile = HarnessProfile {
        environment: [("ZAI_API_KEY".to_owned(), "key".to_owned())]
            .into_iter()
            .collect(),
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };

    assert!(
        !harness_is_authenticated_with_executor(&profile, &executor),
        "an empty home is not set up"
    );
    fs::write(
        home.path().join("config.toml"),
        "model = \"glm-5.3\"\n\
         model_provider = \"zai\"\n\
         [model_providers.zai]\n\
         base_url = \"https://api.z.ai/api/v1\"\n\
         env_key = \"ZAI_API_KEY\"\n\
         wire_api = \"responses\"\n",
    )
    .unwrap();
    assert!(
        harness_is_authenticated_with_executor(&profile, &executor),
        "the key lives in the profile environment, so the configuration is the proof"
    );
    assert!(
        !home.path().join("auth.json").exists(),
        "no ChatGPT login is involved"
    );
}

struct FakeExecutor {
    commands: RefCell<Vec<CommandSpec>>,
    statuses: Vec<i32>,
}

impl FakeExecutor {
    fn succeeds() -> Self {
        Self {
            commands: RefCell::new(vec![]),
            statuses: vec![0, 0, 0],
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
        let index = self.commands.borrow().len();
        self.commands.borrow_mut().push(command.clone());
        Ok(CommandOutput {
            status: self.statuses.get(index).copied().unwrap_or(0),
            stdout: b"available".to_vec(),
            stderr: b"failed".to_vec(),
        })
    }
}

struct RuntimeProbeExecutor {
    commands: RefCell<Vec<CommandSpec>>,
    outputs: RefCell<Vec<Result<CommandOutput>>>,
}

impl RuntimeProbeExecutor {
    fn new(outputs: impl IntoIterator<Item = CommandOutput>) -> Self {
        Self {
            commands: RefCell::new(vec![]),
            outputs: RefCell::new(outputs.into_iter().map(Ok).collect()),
        }
    }
}

impl CommandExecutor for RuntimeProbeExecutor {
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
        if self.outputs.borrow().is_empty() {
            anyhow::bail!("no canned output for {}", command.program);
        }
        self.outputs.borrow_mut().remove(0)
    }
}

fn ok(stdout: &[u8]) -> CommandOutput {
    CommandOutput {
        status: 0,
        stdout: stdout.to_vec(),
        stderr: vec![],
    }
}

fn failed(stderr: &[u8]) -> CommandOutput {
    CommandOutput {
        status: 1,
        stdout: vec![],
        stderr: stderr.to_vec(),
    }
}

#[cfg(not(target_os = "macos"))]
fn podman_info(rootless: bool) -> CommandOutput {
    let json = serde_json::json!({
        "host": {
            "security": { "rootless": rootless },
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
    .to_string();
    ok(json.as_bytes())
}

#[test]
fn discovers_default_and_overridden_homes_with_authentication_markers() {
    let directory = tempfile::tempdir().unwrap();
    let home = directory.path().join("home");
    let codex = home.join(".codex");
    let kimi = home.join(".kimi-code");
    let grok = home.join(".grok");
    let claude = directory.path().join("claude-override");
    fs::create_dir_all(&codex).unwrap();
    fs::create_dir_all(kimi.join("credentials")).unwrap();
    fs::create_dir_all(&grok).unwrap();
    fs::create_dir_all(&claude).unwrap();
    fs::write(codex.join("auth.json"), "{}").unwrap();
    fs::write(codex.join("ds.config.toml"), "model = \"deepseek-v5\"\n").unwrap();
    // `codex --profile` refuses a name with a dot, so this is not an overlay.
    fs::write(codex.join("a.b.config.toml"), "").unwrap();
    fs::write(kimi.join("credentials/kimi-code.json"), "{}").unwrap();
    fs::write(grok.join("auth.json"), "{}").unwrap();
    fs::write(claude.join(".credentials.json"), "{}").unwrap();

    let executor = FakeExecutor::succeeds();
    let homes = discover_harness_homes_with_executor(
        Some(&home),
        [(HarnessKind::Claude, claude.clone())],
        &executor,
    );

    assert_eq!(homes.len(), 5);
    // On a Mac the Keychain is the only Claude login (#1491): a home holding
    // just a `.credentials.json` is not signed in there.
    for home in &homes {
        let keychain_only = home.kind == HarnessKind::Claude && cfg!(target_os = "macos");
        assert_eq!(home.authenticated, !keychain_only, "{home:?}");
    }
    let codex_profiles = homes
        .iter()
        .filter(|home| home.path == codex)
        .map(|home| home.codex_profile.as_deref())
        .collect::<Vec<_>>();
    assert_eq!(codex_profiles, [None, Some("ds")]);
    assert!(homes.iter().any(|home| home.path == claude));
    assert!(homes.iter().any(|home| home.path == kimi));
    assert!(
        homes
            .iter()
            .any(|home| home.path == grok && home.kind == HarnessKind::Grok)
    );
}

#[test]
fn an_installed_harness_is_offered_before_its_first_login() {
    let directory = tempfile::tempdir().unwrap();
    let executor = FakeExecutor {
        commands: RefCell::new(Vec::new()),
        statuses: vec![1, 1, 1, 1, 1, 0, 1, 1, 1],
    };
    let mut homes = Vec::new();

    discover_installed_harnesses(
        Some(directory.path()),
        &BTreeMap::new(),
        &mut homes,
        &executor,
        |_| false,
    );

    assert_eq!(
        homes,
        [DiscoveredHome {
            kind: HarnessKind::OpenCode,
            path: directory.path().join(".config/opencode"),
            conventional: true,
            codex_profile: None,
            authenticated: false,
        }]
    );
    assert!(
        executor
            .commands
            .borrow()
            .iter()
            .any(|command| command.program == "opencode")
    );
}

// Hard-won: 1bc3cfe43: dsh-acp harness detection keyed off the dsh-acp bridge
// and ~/.dsh-acp, so a machine with DeepSeek's own CLI installed was never
// detected: the bridge is installed on demand and proves nothing about a
// DeepSeek installation.
#[test]
fn an_installed_dsh_is_offered_before_its_first_login() {
    let directory = tempfile::tempdir().unwrap();
    let executor = FakeExecutor {
        commands: RefCell::new(Vec::new()),
        statuses: vec![1, 1, 1, 1, 1, 1, 0, 1, 1],
    };
    let mut homes = Vec::new();

    discover_installed_harnesses(
        Some(directory.path()),
        &BTreeMap::new(),
        &mut homes,
        &executor,
        |_| false,
    );

    assert_eq!(
        homes,
        [DiscoveredHome {
            kind: HarnessKind::Dsh,
            path: directory.path().join(".dsh"),
            conventional: true,
            codex_profile: None,
            authenticated: false,
        }]
    );
    let commands = executor.commands.borrow();
    let dsh_probes = commands
        .iter()
        .filter(|command| command.program == "dsh")
        .count();
    assert_eq!(dsh_probes, 1, "the probe keys off DeepSeek's own CLI");
    assert!(
        commands.iter().all(|command| command.program != "dsh-acp"),
        "the dsh-acp bridge is installed on demand and is not a detection signal"
    );
}

#[test]
fn a_deepseek_api_key_offers_dsh_without_a_cli_or_home() {
    let directory = tempfile::tempdir().unwrap();
    for (key, kind, leaf, cli) in [
        ("DEEPSEEK_API_KEY", HarnessKind::Dsh, ".dsh", "dsh"),
        ("MINIMAX_API_KEY", HarnessKind::Mcode, ".minimax", "mcode"),
    ] {
        let executor = FakeExecutor {
            commands: RefCell::new(Vec::new()),
            statuses: vec![1; HarnessKind::ALL.len()],
        };
        let mut homes = Vec::new();

        discover_installed_harnesses(
            Some(directory.path()),
            &BTreeMap::new(),
            &mut homes,
            &executor,
            |candidate| candidate == key,
        );

        assert_eq!(
            homes,
            [DiscoveredHome {
                kind,
                path: directory.path().join(leaf),
                conventional: true,
                codex_profile: None,
                authenticated: true,
            }]
        );
        assert!(
            executor
                .commands
                .borrow()
                .iter()
                .all(|command| command.program != cli),
            "the key alone is enough; no installed CLI is required"
        );
    }
}

#[test]
fn a_dsh_home_is_discovered_in_deepseek_clis_conventional_location() {
    let directory = tempfile::tempdir().unwrap();
    let home = directory.path().join("home");
    let dsh = home.join(".dsh");
    fs::create_dir_all(&dsh).unwrap();
    let executor = FakeExecutor::succeeds();

    let homes = discover_harness_homes_with_executor(Some(&home), [], &executor);

    assert_eq!(homes.len(), 1);
    assert_eq!(homes[0].kind, HarnessKind::Dsh);
    assert_eq!(homes[0].path, dsh);
}

#[cfg(target_os = "macos")]
#[test]
fn claude_keychain_marks_the_default_home_authenticated_without_a_marker() {
    let directory = tempfile::tempdir().unwrap();
    let home = directory.path().join("home");
    let claude = home.join(".claude");
    fs::create_dir_all(&claude).unwrap();
    let executor = RuntimeProbeExecutor::new([ok(
        br#"{"claudeAiOauth":{"accessToken":"access","refreshToken":"refresh"}}"#,
    )]);

    let homes = discover_harness_homes_with_executor(Some(&home), [], &executor);

    assert_eq!(
        homes,
        vec![DiscoveredHome {
            kind: HarnessKind::Claude,
            path: claude.clone(),
            conventional: true,
            codex_profile: None,
            authenticated: true,
        }]
    );
    let commands = executor.commands.borrow();
    assert_eq!(commands.len(), 1);
    assert_eq!(commands[0].program, "security");
    assert_eq!(
        commands[0].args,
        [
            "find-generic-password",
            "-a",
            &claude_keychain_account(),
            "-s",
            "Claude Code-credentials",
            "-w"
        ]
    );
    assert!(commands[0].env.is_empty());
}

#[test]
fn claude_status_checks_a_custom_home_without_a_marker() {
    let directory = tempfile::tempdir().unwrap();
    let claude = directory.path().join("claude-custom");
    fs::create_dir_all(&claude).unwrap();
    // Where CLAUDE_CONFIG_DIR scopes a home, the CLI answers for that home.
    // On macOS every home shares one Keychain item, so the Keychain is the
    // only thing worth asking and the CLI would only report the default
    // profile back.
    let on_macos = cfg!(target_os = "macos");
    let executor = RuntimeProbeExecutor::new([if on_macos {
        ok(br#"{"claudeAiOauth":{"accessToken":"access","refreshToken":"refresh"}}"#)
    } else {
        ok(br#"{"loggedIn":true,"authMethod":"claude.ai"}"#)
    }]);

    let homes = discover_harness_homes_with_executor(
        None,
        [(HarnessKind::Claude, claude.clone())],
        &executor,
    );

    assert_eq!(
        homes,
        vec![DiscoveredHome {
            kind: HarnessKind::Claude,
            path: claude.clone(),
            conventional: false,
            codex_profile: None,
            authenticated: true,
        }]
    );
    let commands = executor.commands.borrow();
    assert_eq!(commands.len(), 1);
    if on_macos {
        assert_eq!(commands[0].program, "security");
        assert!(commands[0].env.is_empty(), "{:?}", commands[0].env);
    } else {
        assert_eq!(commands[0].program, "claude");
        assert_eq!(commands[0].args, ["auth", "status", "--json"]);
        assert_eq!(
            commands[0].env.get("CLAUDE_CONFIG_DIR"),
            Some(&claude.to_string_lossy().into_owned())
        );
    }
}

#[test]
fn claude_credential_evidence_requires_a_nonempty_login_secret() {
    assert!(claude_credentials_contain_login(
        br#"{"claudeAiOauth":{"refreshToken":"refresh"}}"#
    ));
    assert!(!claude_credentials_contain_login(
        br#"{"claudeAiOauth":{"refreshToken":"  "}}"#
    ));
    assert!(!claude_credentials_contain_login(b"not json"));
}

#[test]
fn golden_setup_origin_discovery() {
    use std::fmt::Write as _;

    let mut out = String::new();
    for (label, remotes, fetch) in [
        (
            "origin and a fork",
            "fork\norigin\n",
            "https://github.com/BrokkAi/hel.git",
        ),
        (
            "sole SSH remote",
            "upstream\n",
            "ssh://git@git.example.com/team/hel.git",
        ),
        (
            "HTTP credentials",
            "origin\n",
            "https://name:password@git.example.com/team/hel.git?ref=1#clone",
        ),
        ("relative remote", "origin\n", "mirror/hel.git"),
        ("ambiguous remotes", "fork\nupstream\n", ""),
    ] {
        let output = if remotes.lines().any(|remote| remote == "origin") {
            vec![ok(fetch.as_bytes())]
        } else {
            vec![
                failed(b"No such remote 'origin'"),
                ok(remotes.as_bytes()),
                ok(fetch.as_bytes()),
            ]
        };
        let executor = RuntimeProbeExecutor::new(output);
        let project =
            mj_core::local_git::discover_project_source(Path::new("/work/hel"), &executor);
        let (repository, stripped) = project
            .map(|(source, stripped)| (Some(source), stripped))
            .unwrap_or_default();
        let summary = mj_client::daemon::FirstRunSetupReport {
            agents: Vec::new(),
            repository,
        }
        .summary();
        writeln!(out, "=== {label} ===").unwrap();
        if stripped {
            writeln!(out, "{}", mj_core::remote_git::HTTP_USERINFO_REMOVED).unwrap();
        }
        writeln!(out, "{}", summary.join(" ")).unwrap();
        for command in executor.commands.borrow().iter() {
            writeln!(out, "git {}", command.args.join(" ")).unwrap();
        }
    }

    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "setup-origin-discovery", &out);
}

// Hard-won: 3294e8360: a Warning runtime check hid a working runtime from the pickers
#[cfg(not(target_os = "macos"))]
#[test]
fn podman_without_delegated_cpu_cgroup_is_a_warning_but_still_usable() {
    let mut info: serde_json::Value = serde_json::from_slice(&podman_info(true).stdout).unwrap();
    info["host"]["cgroupVersion"] = "v2".into();
    info["host"]["cgroupControllers"] = serde_json::json!(["memory", "pids"]);
    let executor = RuntimeProbeExecutor::new([
        ok(b"podman version 5.4.2\n"),
        ok(info.to_string().as_bytes()),
        ok(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#),
    ]);
    let runtimes = probe_local_runtimes(&executor, &ApplePlatform::Linux);
    let podman = runtimes
        .iter()
        .find(|runtime| runtime.kind == RuntimeKind::Podman)
        .unwrap();
    assert_eq!(podman.status, CheckStatus::Warning);
    assert!(podman.usable());
}

#[cfg(not(target_os = "macos"))]
#[test]
fn runtime_probe_requires_podman_rootless_preflight_on_linux() {
    let executor = RuntimeProbeExecutor::new([
        ok(b"podman version 5.4.2\n"),
        podman_info(true),
        ok(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#),
    ]);
    let runtimes = probe_local_runtimes(&executor, &ApplePlatform::Linux);

    assert_eq!(runtimes.len(), 2);
    assert_eq!(executor.commands.borrow()[0].program, "podman");
    assert_eq!(executor.commands.borrow()[0].args, ["--version"]);
    assert_eq!(
        executor.commands.borrow()[1].args,
        ["info", "--format", "json"]
    );
    assert_eq!(executor.commands.borrow()[2].program, "docker");
    assert!(runtimes.iter().all(|runtime| runtime.usable()));
}

#[test]
fn macos_setup_skips_podman_and_keeps_platform_gated_runtimes_out() {
    for (architecture, major_version) in [("aarch64", 15), ("x86_64", 26)] {
        let executor =
            RuntimeProbeExecutor::new([ok(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#)]);
        let runtimes = probe_local_runtimes(
            &executor,
            &ApplePlatform::Macos {
                architecture: architecture.into(),
                major_version,
            },
        );
        assert_eq!(executor.commands.borrow().len(), 1);
        assert_eq!(executor.commands.borrow()[0].program, "docker");

        let podman = runtimes
            .iter()
            .find(|runtime| runtime.kind == RuntimeKind::Podman)
            .unwrap();
        assert_eq!(podman.status, CheckStatus::Unsupported);
        assert!(!podman.usable());

        let apple = runtimes
            .iter()
            .find(|runtime| runtime.kind == RuntimeKind::AppleContainer)
            .unwrap();
        assert_eq!(apple.status, CheckStatus::Unsupported);
        assert!(!apple.usable());
        assert!(apple.remediation.is_none());
    }
}

#[test]
fn supported_macos_setup_observes_apple_container_without_starting_it() {
    let platform = ApplePlatform::Macos {
        architecture: "aarch64".into(),
        major_version: 26,
    };
    let executor = RuntimeProbeExecutor::new([
        ok(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#),
        ok(b"container version 1\n"),
        ok(br#"{"status":"running"}"#),
    ]);
    let runtimes = probe_local_runtimes(&executor, &platform);
    let apple = runtimes
        .iter()
        .find(|runtime| runtime.kind == RuntimeKind::AppleContainer)
        .unwrap();
    assert!(apple.usable());
    assert_eq!(executor.commands.borrow().len(), 3);

    for (output, status, usable) in [
        (
            CommandOutput {
                status: 1,
                stdout: br#"{"status":"unregistered"}"#.to_vec(),
                stderr: vec![],
            },
            CheckStatus::Warning,
            true,
        ),
        (
            CommandOutput {
                status: 64,
                stdout: b"unexpected Apple CLI output".to_vec(),
                stderr: b"Error: Unknown option --format".to_vec(),
            },
            CheckStatus::Fixable,
            false,
        ),
    ] {
        let executor = RuntimeProbeExecutor::new([
            ok(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#),
            ok(b"container version 1.7.0\n"),
            output,
        ]);
        let apple = probe_local_runtimes(&executor, &platform)
            .into_iter()
            .find(|runtime| runtime.kind == RuntimeKind::AppleContainer)
            .unwrap();
        assert_eq!(apple.status, status);
        assert_eq!(apple.usable(), usable);
        let commands = executor.commands.borrow();
        assert_eq!(commands.len(), 3);
        assert_eq!(commands[2].args, ["system", "status", "--format", "json"]);
        if !usable {
            assert!(apple.detail.contains("unexpected Apple CLI output"));
            assert!(apple.detail.contains("Error: Unknown option --format"));
        }
    }

    let missing =
        RuntimeProbeExecutor::new([ok(br#"{"ServerVersion":"29.0.1","OSType":"linux"}"#)]);
    missing.outputs.borrow_mut().push(Err(
        std::io::Error::from(std::io::ErrorKind::NotFound).into()
    ));
    let runtimes = probe_local_runtimes(&missing, &platform);
    let apple = runtimes
        .iter()
        .find(|runtime| runtime.kind == RuntimeKind::AppleContainer)
        .unwrap();
    assert_eq!(apple.status, CheckStatus::Fixable);
    assert!(
        apple
            .remediation
            .as_deref()
            .unwrap()
            .contains("official signed package")
    );
}

const SSH_CONFIG_FIXTURE: &str = r#"
# Personal hosts
Host *
ServerAliveInterval 60

Host builder build.example.com
HostName build.example.com
User dev

Host bastion
  HostName 10.0.0.1
  IdentityFile ~/.ssh/id_ed25519

Host prod-*
User deploy

Host !staging *.internal
User deploy

Host builder
Compression yes
"#;

#[test]
fn ssh_config_parsing_keeps_concrete_aliases_and_drops_pattern_blocks() {
    let aliases = ssh_config_aliases(SSH_CONFIG_FIXTURE);

    assert_eq!(
        aliases,
        vec!["builder", "build.example.com", "bastion"],
        "wildcard, negated, and duplicate entries must not appear"
    );
}

#[test]
fn ssh_config_parsing_returns_nothing_for_a_config_of_only_wildcards() {
    assert!(
        ssh_config_aliases(
            "Host *
  User dev
"
        )
        .is_empty()
    );
    assert!(ssh_config_aliases("").is_empty());
}
