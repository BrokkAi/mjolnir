use std::collections::BTreeMap;

use crate::controller::test_support::{IsolatedTest, test_name};
use std::sync::Mutex;

use mj_core::config::{
    Config, ContainerTemplate as ConfigContainer, HarnessKind, HarnessProfile, ProjectBundle,
    ProjectRepository, SshConnection,
};
use mj_core::state::{SessionRecord, SessionState, State, TargetLocator};

use crate::targets::{self, AdditionalMount, ContainerTemplate, ProjectBundleSpec, SshTarget};

use crate::controller::SessionLaunchOptions;

use super::*;
use crate::controller::backend::{TargetCheck, preflight_target};

/// Answers the filesystem probe, and records every notice provisioning
/// reported while it ran.
struct ProbeExecutor {
    answer: std::result::Result<&'static str, &'static str>,
    notices: Mutex<Vec<String>>,
}

impl ProbeExecutor {
    fn answering(answer: &'static str) -> Self {
        Self {
            answer: Ok(answer),
            notices: Mutex::new(Vec::new()),
        }
    }

    fn failing(stderr: &'static str) -> Self {
        Self {
            answer: Err(stderr),
            notices: Mutex::new(Vec::new()),
        }
    }
}

impl CommandExecutor for ProbeExecutor {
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
            command.purpose, "probe mount source filesystem",
            "only the probe may run here"
        );
        Ok(match self.answer {
            Ok(filesystem) => CommandOutput {
                status: 0,
                stdout: format!("{filesystem}\n").into_bytes(),
                stderr: Vec::new(),
            },
            Err(stderr) => CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: stderr.as_bytes().to_vec(),
            },
        })
    }

    fn notify_notice(&self, notice: &str) {
        self.notices.lock().unwrap().push(notice.to_owned());
    }
}

fn podman_target() -> targets::TargetTemplate {
    targets::TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".into(),
        pull_policy: Default::default(),
        extra_run_args: Vec::new(),
        workspace_storage: Default::default(),
    })
}

fn probe_bundle() -> ProjectBundleSpec {
    ProjectBundleSpec {
        primary: "app".into(),
        repositories: vec![crate::targets::RepositorySpec {
            url: Some("https://github.com/example/app.git".into()),
            push_urls: Vec::new(),
            destination: "app".into(),
            git_ref: None,
            reference: None,
            history_cutoff: None,
        }],
    }
}

fn ssh_docker_registration_config() -> Config {
    let mut config = Config::default();
    config.profiles.insert(
        "codex".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Codex,
                PathBuf::from("/home/dev/.codex"),
            )
        },
    );
    config.bundles.insert(
        "project".into(),
        ProjectBundle {
            primary_repo: "project".into(),
            repositories: vec![ProjectRepository {
                id: "project".into(),
                github: Some("owner/project".into()),
                local: None,
                destination: PathBuf::from("project"),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    config.targets.insert(
        "docker".into(),
        TargetTemplate::SshDocker {
            ssh: SshConnection {
                host: "builder".into(),
                user: Some("agent".into()),
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            container: ConfigContainer {
                gpus: None,
                shm_size: None,
                memory_hard_limit: None,
                build_cache: None,
                image: "failimage:never".into(),
                pull_policy: Default::default(),
                platform: None,
                cpus: None,
                memory: None,
                environment: Default::default(),
                workspace_storage: Default::default(),
            },
        },
    );
    config
}

// Hard-won: d64ca35d9: cross-target Move provisioned from the session's old checkpoint after capturing a new snapshot.
#[test]
fn move_provisioning_uses_the_captured_manifest_without_a_session_checkpoint() {
    use crate::controller::test_support::{
        checkpoint_test_session, write_network_checkpoint_archive,
    };

    const NAME: &str = "move_provisioning_uses_the_captured_manifest_without_a_session_checkpoint";
    const CHILD: &str = "MJ_TEST_MOVE_PROVISION_MANIFEST";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), NAME))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "move-provision-manifest")
            .env(
                "MJ_WORKER_BINARY",
                mj_core::worker_build::test_worker_executable(),
            )
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let checkpoint = write_network_checkpoint_archive(directory.path(), PROVISIONED_SESSION, 0);
    let manifest = mj_checkpoint::archive::verify_archive_streaming(&checkpoint.archive_path)
        .unwrap()
        .manifest;
    let mut session = checkpoint_test_session(PROVISIONED_SESSION);
    session.state = SessionState::Provisioning;
    session.target_template_id = "docker".into();
    session.last_profile = "codex".into();
    session.target = None;
    session.checkpoint = None;
    let config = ssh_docker_registration_config();
    config.save().unwrap();
    crate::database::save_session(&session).unwrap();
    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(session.id.clone(), session.id.clone())]
                .into_iter()
                .collect(),
            sessions: [(session.id.clone(), session)].into_iter().collect(),
            ..State::default()
        },
    };

    let executor = RecordingExecutor::failing("verify SSH connectivity");
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            PROVISIONED_SESSION,
            controller.provision_session_with_failure_disposition(
                PROVISIONED_SESSION,
                &executor,
                None,
                ProvisioningFailureDisposition::Preserve,
                RepositorySeed::Restore(Some(&manifest)),
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("SSH connectivity test failed"),
        "{error:#}"
    );
}

/// Answers the Docker platform query as Docker Desktop and the host
/// filesystem probe as ext4, which alone would keep the overlay.
struct DockerDesktopExecutor;

impl CommandExecutor for DockerDesktopExecutor {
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
        let stdout = match command.program.as_str() {
            "docker" => "Docker Desktop 4.40.0 (187762)\n",
            "ssh" if command.purpose == "identify the SSH Docker host and daemon platform" => {
                assert!(command.args.last().unwrap().contains("uname -s"));
                "Darwin\n"
            }
            "ssh" if command.purpose == "validate remote directory" => "",
            other => panic!("unexpected command {other}"),
        };
        Ok(CommandOutput {
            status: 0,
            stdout: stdout.as_bytes().to_vec(),
            stderr: Vec::new(),
        })
    }
}

// Hard-won: 3921dfb5: Docker Desktop did not preserve attachment access modes or report the read-only mount
#[test]
fn docker_desktop_attachments_are_mounted_read_only_and_reported() {
    let docker = targets::TargetTemplate::LocalDocker(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".into(),
        pull_policy: Default::default(),
        extra_run_args: Vec::new(),
        workspace_storage: Default::default(),
    });
    let mut mounts = vec![
        AdditionalMount {
            source: PathBuf::from("/Users/dev/project"),
            destination: PathBuf::from("/mnt/project"),
            access: crate::targets::MountAccess::Cow,
        },
        AdditionalMount {
            source: PathBuf::from("/Users/dev/scratch"),
            destination: PathBuf::from("/mnt/scratch"),
            access: crate::targets::MountAccess::Rw,
        },
    ];

    let notices = enforce_overlay_capable_mounts(&docker, &mut mounts, &DockerDesktopExecutor);

    assert_eq!(mounts[0].access, targets::MountAccess::Ro);
    assert_eq!(mounts[1].access, targets::MountAccess::Rw);
    assert_eq!(notices.len(), 1);
    assert!(
        notices[0].starts_with("Mounted /Users/dev/project read-only: Docker runs in a VM"),
        "{notices:?}"
    );
}

#[test]
fn mac_container_attachments_agree_in_mount_editor_and_launch_plan() {
    let source = tempfile::tempdir().unwrap();
    let mut config = ssh_docker_registration_config();
    let TargetTemplate::SshDocker { ssh, container } = config.targets["docker"].clone() else {
        unreachable!()
    };
    config.targets.insert(
        "local-apple".into(),
        TargetTemplate::AppleContainer {
            container: container.clone(),
        },
    );
    config.targets.insert(
        "remote-apple".into(),
        TargetTemplate::SshAppleContainer { ssh, container },
    );
    let controller = super::super::Controller {
        config,
        state: Default::default(),
    };
    let executor = DockerDesktopExecutor;
    for (id, expected) in [
        ("docker", "Docker runs in a VM"),
        (
            "local-apple",
            "Apple container does not support copy-on-write directory overlays",
        ),
        (
            "remote-apple",
            "Apple container does not support copy-on-write directory overlays",
        ),
    ] {
        let reason = controller
            .validate_mount_source(id, source.path(), &executor)
            .unwrap()
            .expect("the editor should explain why it disables copy-on-write");
        assert!(reason.starts_with(expected), "{id}: {reason}");

        let mut mounts = [
            AdditionalMount {
                source: source.path().to_owned(),
                destination: PathBuf::from("/mnt/project"),
                access: targets::MountAccess::Cow,
            },
            AdditionalMount {
                source: source.path().to_owned(),
                destination: PathBuf::from("/mnt/scratch"),
                access: targets::MountAccess::Rw,
            },
        ];
        let target =
            backend_target(&controller.config.targets[id], None, Default::default()).unwrap();
        let notices = enforce_overlay_capable_mounts(&target, &mut mounts, &executor);
        assert_eq!(notices.len(), 1, "{id}: {notices:?}");
        assert!(notices[0].contains(&reason), "{id}: {notices:?}");
        assert_eq!(mounts[0].access, targets::MountAccess::Ro);
        assert_eq!(mounts[1].access, targets::MountAccess::Rw);
    }
}

#[test]
fn a_source_that_cannot_overlay_is_mounted_read_only_and_reported() {
    let executor = ProbeExecutor::answering("nfs");
    let mut mounts = vec![AdditionalMount {
        source: PathBuf::from("/nfs/share"),
        destination: PathBuf::from("/mnt/share"),
        access: crate::targets::MountAccess::Cow,
    }];

    let notices = enforce_overlay_capable_mounts(&podman_target(), &mut mounts, &executor);

    assert_eq!(mounts[0].access, targets::MountAccess::Ro);
    assert_eq!(notices.len(), 1);
    assert!(
        notices[0].contains(
            "Mounted /nfs/share read-only: the overlay is unreliable on nfs (network filesystem)"
        ),
        "{notices:?}"
    );
    let plan = targets::provision_plan(
        &podman_target(),
        "0123456789abcdef0123456789abcdef",
        "test-instance",
        &probe_bundle(),
        &mounts,
        None,
    )
    .unwrap();
    assert!(
        plan.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/nfs/share:/mnt/share:ro"]),
        "{:?}",
        plan.commands[0].args
    );
}

#[test]
fn a_probe_that_cannot_answer_keeps_the_overlay_and_says_so() {
    let executor = ProbeExecutor::failing("stat: cannot read file system information");
    let mut mounts = vec![AdditionalMount {
        source: PathBuf::from("/host/cache"),
        destination: PathBuf::from("/mnt/cache"),
        access: crate::targets::MountAccess::Cow,
    }];

    let notices = enforce_overlay_capable_mounts(&podman_target(), &mut mounts, &executor);

    assert_eq!(mounts[0].access, targets::MountAccess::Cow);
    assert_eq!(notices.len(), 1);
    assert!(
        notices[0].contains("keep the copy-on-write overlay")
            && notices[0].contains("cannot read file system information"),
        "{notices:?}"
    );
    let plan = targets::provision_plan(
        &podman_target(),
        "0123456789abcdef0123456789abcdef",
        "test-instance",
        &probe_bundle(),
        &mounts,
        None,
    )
    .unwrap();
    assert!(
        plan.commands[0]
            .args
            .windows(2)
            .any(|args| args == ["--volume", "/host/cache:/mnt/cache:O"]),
        "{:?}",
        plan.commands[0].args
    );
}

fn podman_target_with_image(image: &str) -> targets::TargetTemplate {
    targets::TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: image.into(),
        pull_policy: Default::default(),
        extra_run_args: Vec::new(),
        workspace_storage: Default::default(),
    })
}

#[test]
fn podman_session_runs_as_root_without_image_user_probing_or_keep_id() {
    let target = podman_target_with_image("ghcr.io/example/root-session:1");
    let plan = targets::provision_plan(
        &target,
        "0123456789abcdef0123456789abcdef",
        "test-instance",
        &probe_bundle(),
        &[],
        None,
    )
    .unwrap();
    let run_args = &plan.commands[0].args;
    assert!(
        run_args.windows(2).any(|pair| pair == ["--user", "0:0"]),
        "{:?}",
        run_args
    );
    assert!(
        run_args
            .windows(2)
            .any(|pair| pair == ["--env", "HOME=/home/hel"]),
        "{:?}",
        run_args
    );
    assert!(
        !run_args
            .iter()
            .any(|argument| argument.starts_with("--userns")),
        "{:?}",
        run_args
    );
}

#[test]
fn credential_free_container_creation_omits_runtime_token_environment() {
    let environment = BTreeMap::<String, String>::from([
        ("GH_TOKEN".into(), "runtime-secret".into()),
        ("GITHUB_TOKEN".into(), "runtime-secret".into()),
        ("GH_ENTERPRISE_TOKEN".into(), "runtime-secret".into()),
        ("NON_SECRET_SETTING".into(), "keep".into()),
    ]);
    let template: mj_core::config::TargetTemplate = serde_json::from_value(serde_json::json!({
        "kind":"local-podman", "image":"test-image", "environment":environment,
    }))
    .unwrap();
    let mut session = crate::controller::test_support::checkpoint_test_session(
        "0123456789abcdef0123456789abcdef",
    );
    session.no_github_credentials = true;
    let target =
        backend_target(&template, None, ContainerOverrides::for_session(&session)).unwrap();
    let plan = targets::provision_plan_named(
        &target,
        &session.id,
        "test-instance",
        &probe_bundle(),
        &[],
        None,
        &targets::resource_name(&session.id).unwrap(),
        targets::ProvisionOptions {
            github_token: Some("checkout-secret"),
            ..Default::default()
        },
    )
    .unwrap();
    let run_args = &plan.commands[0].args;
    assert!(run_args.iter().all(|arg| !arg.contains("runtime-secret")));
    assert!(run_args.iter().any(|arg| arg == "NON_SECRET_SETTING=keep"));
    for command in &plan.commands {
        let input = command.sensitive_stdin();
        if command.purpose.starts_with("clone ") {
            assert_eq!(input, Some(b"checkout-secret\n".as_slice()));
        } else {
            assert!(input.is_none());
        }
    }
    assert!(!format!("{plan:?}").contains("checkout-secret"));
}

const SSH_DOCKER_FAILURE_CHILD: &str = "MJ_TEST_SSH_DOCKER_FAILURE_CHILD";

#[test]
fn stale_worker_fails_before_any_container_is_created() {
    const CHILD: &str = "MJ_STALE_WORKER_PROVISION_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let worker = directory.path().join("stale-worker");
        std::fs::write(&worker, b"legacy worker without a build stamp").unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "stale_worker_fails_before_any_container_is_created",
        ))
        .isolated_store(directory.path())
        .env("MJ_INSTANCE", "issue-1138-provision")
        .env(CHILD, "1")
        .env("MJ_WORKER_BINARY", worker)
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let config = ssh_docker_registration_config();
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let session = controller
        .register_session_with_resources(
            "codex",
            "project",
            "docker",
            "stale worker",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                remember_launch_choices: true,
                provider_key: mj_core::config::QuotaProvider::OpenAI.launch_preference_key(),
                oracle_default: true,
                subagent_preference: crate::database::SubagentPreferenceWrite::Replace,
                remember_container_size: true,
                review: None,
                no_project_memory: false,
                no_github_events: false,
                no_github_credentials: false,
                notifications_ignored: true,
                workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
                create_managed_worktree: None,
                at: None,
                branch: None,
                base: None,
                no_later_history: false,
                subagents: None,
                initial_prompt: None,
                additional_mounts: Vec::new(),
                resource_allocation: None,
                project_directory: None,
                session_title_override: None,
            },
        )
        .unwrap();
    assert!(
        controller
            .state
            .sessions
            .get(&session)
            .unwrap()
            .notifications_ignored
    );
    let executor = RecordingExecutor::failing("no target command should run");
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            &session,
            controller.provision_session_with_failure_disposition(
                &session,
                &executor,
                None,
                ProvisioningFailureDisposition::Discard,
                RepositorySeed::ConfiguredBundle,
            ),
        ))
        .unwrap_err();
    let detail = format!("{error:#}");
    assert!(
        detail.contains("stale-worker") && detail.contains("missing worker build stamp"),
        "{detail}"
    );
    assert!(
        detail.contains(mj_core::worker_build::worker_build_id()),
        "{detail}"
    );
    assert!(executor.commands().is_empty(), "{:?}", executor.commands());
    assert!(controller.state.sessions[&session].target.is_none());
}

#[test]
fn failed_ssh_docker_preflight_retains_durable_error_record() {
    if std::env::var_os(SSH_DOCKER_FAILURE_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test = "failed_ssh_docker_preflight_retains_durable_error_record";
        IsolatedTest::new(test_name(module_path!(), test))
            .env(
                "MJ_WORKER_BINARY",
                mj_core::worker_build::test_worker_executable(),
            )
            .env(SSH_DOCKER_FAILURE_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .env("MJ_CONFIG_DIR", directory.path())
            .run();
        return;
    }

    let _writer = crate::database::install_isolated_test_writer();
    let config = ssh_docker_registration_config();
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let session_id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "docker",
            "failed image",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                remember_launch_choices: true,
                provider_key: mj_core::config::QuotaProvider::OpenAI.launch_preference_key(),
                oracle_default: true,
                subagent_preference: crate::database::SubagentPreferenceWrite::Replace,
                remember_container_size: true,
                review: None,
                no_project_memory: false,
                no_github_events: false,
                no_github_credentials: false,
                notifications_ignored: false,
                at: None,
                branch: None,
                base: None,
                no_later_history: false,
                subagents: None,
                create_managed_worktree: None,
                initial_prompt: None,
                workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
                additional_mounts: Vec::new(),
                resource_allocation: None,
                project_directory: None,
                session_title_override: None,
            },
        )
        .unwrap();
    assert!(
        crate::database::load_state()
            .unwrap()
            .sessions
            .contains_key(&session_id)
    );

    let executor = RecordingExecutor::failing("verify SSH connectivity");
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            &session_id,
            controller.provision_session_with_failure_disposition(
                &session_id,
                &executor,
                None,
                ProvisioningFailureDisposition::Discard,
                RepositorySeed::ConfiguredBundle,
            ),
        ))
        .unwrap_err();
    let reported = format!("{error:#}");
    assert!(
        reported.contains("SSH connectivity test failed"),
        "{reported}"
    );
    assert!(
        executor
            .commands()
            .iter()
            .any(|argv| argv.first().is_some_and(|program| program == "ssh")
                && argv.last().is_some_and(|remote| remote == "'true'")),
        "the fake preflight did not run: {:?}",
        executor.commands()
    );
    let retained = &controller.state.sessions[&session_id];
    assert_eq!(retained.state, SessionState::Error);
    assert!(retained.target.is_none());

    let reloaded = Controller::load().unwrap();
    let retained = &reloaded.state.sessions[&session_id];
    assert_eq!(retained.state, SessionState::Error);
    assert!(retained.target.is_none());
    assert!(retained.last_error.is_some());
}

/// A sub-agent create has no waiter, so a failure that happens before the
/// first command has to land in the child's own record.
#[test]
fn subagent_placement_failure_keeps_unverifiable_cleanup_pending() {
    if std::env::var_os(SSH_DOCKER_FAILURE_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test = "subagent_placement_failure_keeps_unverifiable_cleanup_pending";
        IsolatedTest::new(test_name(module_path!(), test))
            .env(SSH_DOCKER_FAILURE_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .env("MJ_CONFIG_DIR", directory.path())
            .run();
        return;
    }

    let _writer = crate::database::install_isolated_test_writer();
    // The shape `register_subagent` produced before borrowing was
    // recorded: the parent's container with no owner, which no child can
    // verify.
    let (mut controller, child_id) =
        startup_cleanup_fixture_on(false, |_| mj_core::state::TargetLocator::SshDocker {
            host: "builder".into(),
            container_id: targets::resource_name(PROVISIONED_SESSION).unwrap(),
            borrowed_from: None,
        });
    let record = controller.state.sessions.get_mut(&child_id).unwrap();
    record.state = SessionState::Provisioning;
    record.target_template_id = "docker".into();
    crate::database::save_lifecycle_session(record).unwrap();

    let executor = RecordingExecutor::succeeding();
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            &child_id,
            controller.run_create(&child_id, &executor, false, false, || Ok(()), &|| false),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("refusing cleanup: container locator"),
        "unexpected error: {error:#}"
    );
    assert!(
        executor.commands().is_empty(),
        "placement failed, so nothing should have run: {:?}",
        executor.commands()
    );

    for record in [
        controller.state.sessions[&child_id].clone(),
        Controller::load().unwrap().state.sessions[&child_id].clone(),
    ] {
        assert_eq!(record.state, SessionState::StartupCleanup);
        assert!(
            record
                .last_error
                .as_deref()
                .is_some_and(|error| error.starts_with("sub-agent startup failed:")),
            "unexpected durable error: {:?}",
            record.last_error
        );
    }
}

/// A child that fails to stop owns its live slot across reopening the store.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn failed_startup_cleanup_retains_capacity_and_resumes_without_relaunching() {
    const MARKER: &str = "MJ_TEST_PENDING_STARTUP_CLEANUP";
    let name = "failed_startup_cleanup_retains_capacity_and_resumes_without_relaunching";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), name))
            .env(MARKER, "1")
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, child_id) = startup_cleanup_fixture(false);
    let stop = RecordingExecutor::failing("stop Mjolnir worker daemon");
    assert!(
        crate::controller::test_support::worker_test_scope(&child_id, || controller
            .finish_failed_startup_controlled(&child_id, &stop, true))
        .is_err()
    );
    assert_eq!(
        stop.commands().len(),
        1,
        "a failed stop must not reinstall or relaunch anything"
    );
    let mut recovered = Controller::load().unwrap();
    let child = &recovered.state.sessions[&child_id];
    assert_eq!(child.state, SessionState::StartupCleanup);
    assert!(!child.archived);
    assert!(
        child
            .last_error
            .as_deref()
            .unwrap()
            .contains("fixture launch failed")
    );
    assert!(!crate::session_manager::session_target_is_pollable(child));
    assert!(
        recovered
            .ensure_subagent_slot_available(PROVISIONED_SESSION, None)
            .is_err()
    );
    let stop = DurableStateAtCleanup {
        session_id: child_id.clone(),
        seen: Mutex::new(Vec::new()),
    };
    crate::controller::test_support::worker_test_scope(&child_id, || {
        recovered.cleanup_failed_startup_controlled(&child_id, &stop)
    })
    .unwrap();
    assert!(
        stop.seen
            .lock()
            .unwrap()
            .iter()
            .all(|(state, _)| *state == SessionState::StartupCleanup)
    );
    let recovered = Controller::load().unwrap();
    let child = &recovered.state.sessions[&child_id];
    assert_eq!(child.state, SessionState::Error);
    assert!(child.archived);
    recovered
        .ensure_subagent_slot_available(PROVISIONED_SESSION, None)
        .unwrap();
    assert_eq!(
        crate::database::load_usage_tree(PROVISIONED_SESSION)
            .unwrap()
            .unwrap()
            .sessions
            .len(),
        2
    );
}

struct CancelledLaunch;
impl CommandExecutor for CancelledLaunch {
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
        bail!("operation cancelled")
    }
    fn cancellation_requested(&self) -> bool {
        true
    }
}

#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn a_cancelled_child_launch_still_stops_with_an_independent_executor() {
    const MARKER: &str = "MJ_TEST_CANCELLED_CHILD_CLEANUP";
    let name = "a_cancelled_child_launch_still_stops_with_an_independent_executor";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), name))
            .env(MARKER, "1")
            .env(
                "MJ_WORKER_BINARY",
                mj_core::worker_build::test_worker_executable(),
            )
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, child_id) = startup_cleanup_fixture(false);
    let record = controller.state.sessions.get_mut(&child_id).unwrap();
    record.state = SessionState::Provisioning;
    crate::database::save_lifecycle_session(record).unwrap();
    // A launch the daemon's shutdown stopped is not a failure: the record and
    // the worker stay as they are for the next daemon (create intent).
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            &child_id,
            controller.run_create(
                &child_id,
                &CancelledLaunch,
                false,
                false,
                || Ok(()),
                &|| true,
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("the Mjolnir daemon stopped during this launch"),
        "{error:#}"
    );
    assert_eq!(
        Controller::load().unwrap().state.sessions[&child_id].state,
        SessionState::Provisioning
    );
    // A launch cancelled by anything else fails, and its cleanup still runs.
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            &child_id,
            controller.run_create(
                &child_id,
                &CancelledLaunch,
                false,
                false,
                || Ok(()),
                &|| false,
            ),
        ))
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("operation cancelled"),
        "{error:#}"
    );
    let controller = Controller::load().unwrap();
    let record = &controller.state.sessions[&child_id];
    assert_eq!(
        record.state,
        SessionState::Error,
        "cleanup used a fresh executor despite launch cancellation: {record:?}"
    );
    assert!(record.archived);
    let cause = record.last_error.as_deref().unwrap();
    assert!(
        cause.starts_with("sub-agent startup failed: operation cancelled"),
        "{cause}"
    );
    controller
        .ensure_subagent_slot_available(PROVISIONED_SESSION, None)
        .unwrap();
}

#[cfg(unix)]
#[test]
fn failed_owned_child_startup_retires_its_environment_and_keeps_the_relation() {
    const NAME: &str = "failed_owned_child_startup_retires_its_environment_and_keeps_the_relation";
    const MARKER: &str = "MJ_TEST_OWNED_CHILD_CLEANUP";
    if std::env::var_os(MARKER).is_none() {
        let dir = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), NAME))
            .env(MARKER, "1")
            .isolated_store(dir.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, child_id) = startup_cleanup_fixture(true);
    let stop = RecordingExecutor::succeeding();
    crate::controller::test_support::worker_test_scope(&child_id, || {
        controller.cleanup_failed_startup_controlled(&child_id, &stop)
    })
    .unwrap();
    let durable = Controller::load().unwrap();
    let child = &durable.state.sessions[&child_id];
    assert_eq!(child.state, SessionState::Error);
    assert!(child.archived && child.target.is_none());
    assert!(
        child
            .last_error
            .as_deref()
            .unwrap()
            .contains("fixture launch failed")
    );
    assert_eq!(
        durable.state.subagents[&child_id].parent_session_id,
        PROVISIONED_SESSION
    );
    assert_eq!(
        crate::database::session_environment(&child_id)
            .unwrap()
            .unwrap()
            .phase,
        crate::database::EnvironmentPhase::Reclaimed
    );
    assert!(durable.state.sessions[PROVISIONED_SESSION].target.is_some());
}

fn startup_cleanup_fixture(owns_environment: bool) -> (Controller, String) {
    startup_cleanup_fixture_on(owns_environment, |id| TargetLocator::LocalBare {
        worker_root: mj_core::config::DataLayout::current()
            .root()
            .to_path_buf()
            .join(id),
    })
}

/// A parent and its failed child, each placed by `target`. A local bare
/// worker root is a POSIX path a Windows controller cannot record, so a test
/// that must run there places the sessions in a container.
fn startup_cleanup_fixture_on(
    owns_environment: bool,
    target: impl Fn(&str) -> TargetLocator,
) -> (Controller, String) {
    let mut config = ssh_docker_registration_config();
    config
        .targets
        .insert("podman".into(), TargetTemplate::LocalBare);
    config.subagents.max_concurrent = 1;
    config.save().unwrap();
    let mut parent = crate::controller::test_support::checkpoint_test_session(PROVISIONED_SESSION);
    parent.project_directory = Some(mj_core::config::DataLayout::current().root().to_path_buf());
    parent.target = Some(Box::new(target(PROVISIONED_SESSION)));
    crate::database::save_session(&parent).unwrap();
    let child_id = "fedcba9876543210fedcba9876543210";
    let mut child = crate::controller::test_support::checkpoint_test_session(child_id);
    child.state = SessionState::StartupCleanup;
    child.last_error = Some("fixture launch failed".into());
    child.project_directory = Some(mj_core::config::DataLayout::current().root().to_path_buf());
    child.target = Some(Box::new(target(child_id)));
    crate::database::register_subagent_with_startup(
        &child,
        &mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: child_id.into(),
            parent_session_id: PROVISIONED_SESSION.into(),
            task_name: "failed child".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            initial_prompt: "inspect".into(),
            request_key: "cleanup-test".into(),
            created_at: now(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: true,
            orchestrator: false,
        },
        Vec::new(),
        None,
        None,
        owns_environment,
    )
    .unwrap();
    (
        Controller {
            config,
            state: crate::database::load_state().unwrap(),
        },
        child_id.into(),
    )
}

#[test]
fn failed_node_preflight_retains_error_before_provisioning() {
    if std::env::var_os(SSH_DOCKER_FAILURE_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test = "failed_node_preflight_retains_error_before_provisioning";
        IsolatedTest::new(test_name(module_path!(), test))
            .env(
                "MJ_WORKER_BINARY",
                mj_core::worker_build::test_worker_executable(),
            )
            .env(SSH_DOCKER_FAILURE_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .env("MJ_CONFIG_DIR", directory.path())
            .run();
        return;
    }

    let _writer = crate::database::install_isolated_test_writer();
    let mut config = ssh_docker_registration_config();
    config.targets.insert(
        "docker".into(),
        TargetTemplate::SshBare {
            ssh: SshConnection {
                host: "builder".into(),
                user: Some("agent".into()),
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: PathBuf::from(".local/share/hel/workspaces"),
        },
    );
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let session_id = controller
        .register_session_with_executor(
            "codex",
            "project",
            "docker",
            "missing Node",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                remember_launch_choices: true,
                provider_key: mj_core::config::QuotaProvider::OpenAI.launch_preference_key(),
                oracle_default: true,
                subagent_preference: crate::database::SubagentPreferenceWrite::Replace,
                remember_container_size: true,
                review: None,
                no_project_memory: false,
                no_github_events: false,
                no_github_credentials: false,
                notifications_ignored: false,
                at: None,
                branch: None,
                base: None,
                no_later_history: false,
                subagents: None,
                create_managed_worktree: None,
                initial_prompt: None,
                workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
                additional_mounts: Vec::new(),
                resource_allocation: None,
                project_directory: Some("/srv/project".into()),
                session_title_override: None,
            },
            &RawRegistrationExecutor,
        )
        .unwrap()
        .id;
    assert!(
        crate::database::load_state()
            .unwrap()
            .sessions
            .contains_key(&session_id)
    );

    let executor = RecordingExecutor::failing("preflight managed harness Node.js");
    let error =
        futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
            &session_id,
            controller.provision_session_with_failure_disposition(
                &session_id,
                &executor,
                None,
                ProvisioningFailureDisposition::Discard,
                RepositorySeed::ConfiguredBundle,
            ),
        ))
        .unwrap_err();
    let reported = format!("{error:#}");
    assert!(
        reported.contains("use a target where Mjolnir's managed runtime can run"),
        "{reported}"
    );
    assert!(
        !executor
            .created_target
            .load(std::sync::atomic::Ordering::Relaxed),
        "preflight must fail before provisioning"
    );
    let retained = &controller.state.sessions[&session_id];
    assert_eq!(retained.state, SessionState::Error);
    assert!(retained.target.is_none());

    let reloaded = Controller::load().unwrap();
    let retained = &reloaded.state.sessions[&session_id];
    assert_eq!(retained.state, SessionState::Error);
    assert!(retained.target.is_none());
    assert!(retained.last_error.is_some());
}

#[test]
fn failed_new_worker_start_retains_session_only_after_target_cleanup() {
    let session_id = "0123456789abcdef0123456789abcdef";
    let mut session = SessionRecord {
        published_mirror_at_ms: None,
        lifecycle_generation_pinned: false,
        oracle_choice: None,
        oracle: true,
        notifications_ignored: false,
        project: None,
        target_runtime: Some((&serde_json::from_str::<TargetTemplate>(
            r#"{"kind":"ssh-bare","host":"builder","user":"original","permissions":"yolo","workspace_prefix":"workspaces"}"#
        ).unwrap()).into()),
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
        id: session_id.into(),
        title: "new session".into(),
        harness_kind: mj_core::config::HarnessKind::Kimi,
        last_profile: "kimi".into(),
        staged_aws_profile: None,
        bundle_id: "raw-project".into(),
        project_directory: Some("/srv/project".into()),
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "remote".into(),
        resource_allocation: None,
        additional_mounts: Vec::new(),
        state: SessionState::Disconnected,
        target: Some(Box::new(TargetLocator::SshBare {
            host: "builder".into(),
            workspace: format!(".local/share/hel/workspaces/{session_id}").into(),
            worker_id: None,
        })),
        native_session_id: None,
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
    let runtime = session.target_runtime.clone();
    let mut cleaned = State::default();
    cleaned.sessions.insert(session_id.into(), session.clone());

    let original = "create ACP session: Authentication required
ACP bridge stderr:
initialize ACP bridge: invalid_grant";
    let recorded = format!("worker bootstrap failed: {original}");
    let home = tempfile::tempdir().unwrap();
    let mut config = mj_core::config::Config::default();
    config.profiles.insert(
        "kimi".into(),
        mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Kimi,
            home.path().to_owned(),
        ),
    );
    let failure_text = launch_failure_text(&config, "kimi", original, "retry the launch");
    let failure = apply_failed_new_session_rollback(&mut cleaned, session_id, &failure_text, None);

    let retained = &cleaned.sessions[session_id];
    assert_eq!(retained.state, SessionState::Error);
    assert!(retained.target.is_none());
    assert_eq!(retained.last_error.as_deref(), Some(recorded.as_str()));
    assert!(failure.to_string().contains("failed session retained"));

    session.state = SessionState::Disconnected;
    let mut cleanup_failed = State::default();
    cleanup_failed.sessions.insert(session_id.into(), session);
    let auth_error = format!(
        "create ACP session ({}): Authentication required",
        mj_core::acp::PROMPT_AUTH_REQUIRED_MARKER
    );
    let failure_text = launch_failure_text(&config, "kimi", &auth_error, "retry the launch");
    let failure = apply_failed_new_session_rollback(
        &mut cleanup_failed,
        session_id,
        &failure_text,
        Some("ssh unavailable".into()),
    );
    let retained = cleanup_failed.sessions.get(session_id).unwrap();
    assert_eq!(retained.state, SessionState::StartupCleanup);
    assert!(retained.target.is_some());
    assert_eq!(retained.target_runtime, runtime);
    assert!(failure.to_string().contains("cleanup"));
    assert!(failure.to_string().contains("mj login --profile kimi"));
    assert_eq!(
        retained.last_error.as_deref(),
        Some(format!("worker bootstrap failed: {failure}").as_str()),
    );
}

/// Stands in for the target cleanup, and records what the store said about
/// the session each time a cleanup command ran.
struct DurableStateAtCleanup {
    session_id: String,
    seen: Mutex<Vec<(SessionState, Option<String>)>>,
}

impl CommandExecutor for DurableStateAtCleanup {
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
        let stored = crate::database::load_state()?
            .sessions
            .remove(&self.session_id)
            .context("the session record is gone")?;
        self.seen
            .lock()
            .unwrap()
            .push((stored.state, stored.last_error));
        Ok(CommandOutput {
            status: 0,
            stdout: Vec::new(),
            stderr: Vec::new(),
        })
    }
}

/// R2-2: `mj daemon restart` while a new session was starting left it
/// disconnected for good. The stopping daemon cancels the launch, and the
/// rollback removes the worker and its files before it records the failure.
/// That removal can outlast the daemon's shutdown, so the daemon exited with
/// the record still saying "provisioned, worker not attached yet", and every
/// later daemon reconnected to a worker that no longer existed. The failure
/// has to be on record before anything the record points at is removed.
// Hard-won: 5f732831: rollback removed the target before recording the startup failure state
#[test]
fn a_failed_launch_is_recorded_before_its_target_is_removed() {
    const CHILD: &str = "MJ_TEST_LAUNCH_ROLLBACK_ORDER_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "a_failed_launch_is_recorded_before_its_target_is_removed",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }

    let _writer = crate::database::install_isolated_test_writer();
    let mut config = ssh_docker_registration_config();
    config.targets.insert(
        "remote".into(),
        TargetTemplate::SshBare {
            ssh: SshConnection {
                host: "builder".into(),
                user: Some("agent".into()),
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: PathBuf::from(".local/share/hel/workspaces"),
        },
    );
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let session_id = controller
        .register_session_with_executor(
            "codex",
            "project",
            "remote",
            "cancelled launch",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                remember_launch_choices: true,
                provider_key: mj_core::config::QuotaProvider::OpenAI.launch_preference_key(),
                oracle_default: true,
                subagent_preference: crate::database::SubagentPreferenceWrite::Replace,
                remember_container_size: true,
                review: None,
                no_project_memory: false,
                no_github_events: false,
                no_github_credentials: false,
                notifications_ignored: false,
                at: None,
                branch: None,
                base: None,
                no_later_history: false,
                subagents: None,
                create_managed_worktree: None,
                initial_prompt: None,
                workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
                additional_mounts: Vec::new(),
                resource_allocation: None,
                project_directory: Some("/srv/project".into()),
                session_title_override: None,
            },
            &RawRegistrationExecutor,
        )
        .unwrap()
        .id;
    // Provisioning has finished: the record names its target, and the worker
    // has not attached yet.
    apply_new_session_provisioning_result(
        &mut controller.state,
        &session_id,
        Ok(TargetLocator::SshBare {
            host: "builder".into(),
            workspace: format!(".local/share/hel/workspaces/{session_id}").into(),
            worker_id: None,
        }),
    )
    .unwrap();
    controller.persist_session_state(&session_id).unwrap();

    let cleanup = DurableStateAtCleanup {
        session_id: session_id.clone(),
        seen: Mutex::new(Vec::new()),
    };
    crate::controller::test_support::worker_test_scope(&session_id, || {
        controller.rollback_failed_new_session_with(
            &session_id,
            anyhow::anyhow!("operation cancelled while connecting to the worker relay"),
            &cleanup,
        )
    })
    .unwrap();

    let seen = cleanup.seen.into_inner().unwrap();
    assert!(!seen.is_empty(), "the rollback removes the target");
    for (state, last_error) in seen {
        assert_eq!(
            state,
            SessionState::StartupCleanup,
            "the target was removed while the record still said {state:?}"
        );
        assert!(
            last_error
                .as_deref()
                .is_some_and(|error| error.contains("operation cancelled")),
            "the record says why the launch failed: {last_error:?}"
        );
    }
    let reloaded = Controller::load().unwrap();
    let retained = &reloaded.state.sessions[&session_id];
    assert_eq!(retained.state, SessionState::Error);
    assert!(retained.target.is_none());

    struct RefuseStop(Mutex<usize>);
    impl CommandExecutor for RefuseStop {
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
            *self.0.lock().unwrap() += 1;
            bail!("target stop failed");
        }
    }
    let checkout = PathBuf::from("/srv/project/.mj/clones").join(&session_id);
    let record = controller.state.sessions.get_mut(&session_id).unwrap();
    record.target = Some(Box::new(TargetLocator::SshBare {
        host: "builder".into(),
        workspace: format!(".local/share/hel/workspaces/{session_id}").into(),
        worker_id: None,
    }));
    record.project_directory = Some(checkout.clone());
    record.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        source_project_directory: "/srv/project".into(),
        source_repository: "/srv/project".into(),
        worktree_root: checkout,
        branch: "main".into(),
        target: mj_core::state::ManagedWorktreeTarget::Local,
        base_commit: None,
    }));
    controller.persist_session_state(&session_id).unwrap();
    let refused = RefuseStop(Mutex::new(0));
    crate::controller::test_support::worker_test_scope(&session_id, || {
        controller.rollback_failed_new_session_with(
            &session_id,
            anyhow::anyhow!("launch failed"),
            &refused,
        )
    })
    .unwrap();
    assert_eq!(
        *refused.0.lock().unwrap(),
        1,
        "failed stop must prevent checkout cleanup"
    );
    let reloaded = Controller::load().unwrap();
    assert_eq!(
        reloaded.state.sessions[&session_id].state,
        SessionState::StartupCleanup
    );
    assert!(
        reloaded.state.sessions[&session_id]
            .managed_worktree
            .is_some()
    );
}
#[test]
fn launch_failure_is_persisted_separately_from_session_state() {
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let detail = format!(
        "specific startup cause\n{}\nstderr tail survives",
        "x".repeat(MAX_LAUNCH_DIAGNOSTIC_BYTES)
    );

    let path = persist_launch_failure_to(directory.path(), session_id, &detail).unwrap();
    let saved = std::fs::read_to_string(path).unwrap();

    assert!(saved.contains("specific startup cause"));
    assert!(saved.contains("launch diagnostic truncated"));
    assert!(saved.contains("stderr tail survives"));
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            std::fs::metadata(directory.path())
                .unwrap()
                .permissions()
                .mode()
                & 0o777,
            0o700
        );
    }
}

// Hard-won: be5abcca: launch errors lost their actionable SSH cause and diagnostic file
#[test]
fn noting_a_launch_failure_writes_the_diagnostic_and_returns_the_reason() {
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let error = anyhow::anyhow!("connect worker").context("Connection closed by 10.0.0.1 port 22");

    let detail = note_new_session_launch_failure_in(directory.path(), session_id, &error);

    assert!(
        detail.contains("Connection closed by 10.0.0.1 port 22"),
        "the returned reason keeps the underlying error text"
    );
    assert!(
        detail.contains("full diagnostic saved to"),
        "the reason points at the saved diagnostic"
    );
    let saved = std::fs::read_to_string(
        directory
            .path()
            .join(format!("{session_id}-launch-error.txt")),
    )
    .unwrap();
    assert!(saved.contains("Connection closed by 10.0.0.1 port 22"));
    // The file a person opens is headed with the product's name, not the
    // internal "Hel" (launch finding R13-9).
    assert!(
        saved.starts_with(&format!(
            "Mjolnir session launch failure\nsession: {session_id}\n"
        )),
        "{saved}"
    );
}
#[test]
fn podman_inherited_git_settings_use_global_scope_for_every_saved_user() {
    let ssh = SshTarget {
        destination: "worker@example.test".into(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let podman_targets = [
        targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: "abcdef012345".into(),
            workspace_storage: Default::default(),
        },
        targets::TargetLocator::SshPodman {
            borrowed_from: None,
            ssh,
            container_id: "abcdef012347".into(),
            workspace_storage: Default::default(),
        },
    ];
    for locator in &podman_targets {
        let commands = inherited_git_setting_commands(
            locator,
            "018f9dd2-a3b4-7c8d-9000-123456789abc",
            BTreeMap::from([("user.email".into(), "agent@example.test".into())]),
        )
        .unwrap();
        assert_eq!(commands.len(), 1);
        let args = commands[0].args.join("\n");
        assert!(args.contains("--global"), "{args}");
        assert!(!args.contains("--system"), "{args}");
        assert!(!args.contains("id -u"), "{args}");
        assert!(args.contains("user.email"), "{args}");
        assert!(args.contains("agent@example.test"), "{args}");
    }
}

#[test]
fn inherited_git_settings_target_only_isolated_workers() {
    let ssh = SshTarget {
        destination: "worker@example.test".into(),
        ssh_args: vec!["-p".into(), "2222".into()],
        os: Default::default(),
    };
    let ephemeral = [
        targets::TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: "abcdef012345".into(),
            workspace_storage: Default::default(),
        },
        targets::TargetLocator::AppleContainer {
            borrowed_from: None,
            container_id: "abcdef012346".into(),
        },
        targets::TargetLocator::AwsEc2 {
            profile: "default".into(),
            region: "us-east-1".into(),
            instance_id: "i-1234567890abcdef0".into(),
            ssh: ssh.clone(),
            workspace: ".local/share/hel/workspaces/018f9dd2-a3b4-7c8d-9000-123456789abc".into(),
        },
        targets::TargetLocator::SshPodman {
            borrowed_from: None,
            ssh: ssh.clone(),
            container_id: "abcdef012347".into(),
            workspace_storage: Default::default(),
        },
    ];
    for locator in &ephemeral {
        assert!(inherits_controller_git_settings(locator));
        let commands = inherited_git_setting_commands(
            locator,
            "018f9dd2-a3b4-7c8d-9000-123456789abc",
            BTreeMap::from([("user.name".into(), "- Agent O'Brien 日本語".into())]),
        )
        .unwrap();
        assert_eq!(commands.len(), 1);
        assert!(
            commands[0]
                .args
                .iter()
                .any(|argument| argument.contains("user.name"))
        );
        assert!(
            commands[0]
                .args
                .iter()
                .any(|argument| argument.contains("Agent") && argument.contains("日本語"))
        );
        if matches!(
            locator,
            targets::TargetLocator::LocalPodman { .. } | targets::TargetLocator::SshPodman { .. }
        ) {
            assert!(commands[0].args.join("\n").contains("--global"));
            assert!(!commands[0].args.join("\n").contains("--system"));
        } else {
            assert!(commands[0].args.join("\n").contains("--global"));
        }
    }

    let persistent = targets::TargetLocator::SshBare {
        worker_id: None,
        ssh,
        workspace: "/srv/hel/018f9dd2-a3b4-7c8d-9000-123456789abc".into(),
    };
    let local = targets::TargetLocator::LocalBare {
        worker_root: "/var/lib/hel/workers/018f9dd2-a3b4-7c8d-9000-123456789abc".into(),
    };
    assert!(!inherits_controller_git_settings(&persistent));
    assert!(!inherits_controller_git_settings(&local));
    assert!(
        inherited_git_setting_commands(
            &persistent,
            "018f9dd2-a3b4-7c8d-9000-123456789abc",
            BTreeMap::from([("user.name".into(), "Agent".into())]),
        )
        .unwrap()
        .is_empty()
    );
}

#[test]
fn raw_ssh_targets_select_permissions_and_ssh_podman_is_unconstrained() {
    let ssh = mj_core::config::SshConnection {
        host: "builder".into(),
        user: None,
        identity_file: None,
        extra_args: Vec::new(),
        os: Default::default(),
    };
    let guardian = TargetTemplate::SshBare {
        ssh: ssh.clone(),
        permissions: mj_core::config::PermissionMode::Guardian,
        workspace_prefix: ".local/share/hel/workspaces".into(),
    };
    let podman = TargetTemplate::SshPodman {
        ssh: ssh.clone(),
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "example.invalid/agent:latest".into(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let yolo = TargetTemplate::SshBare {
        ssh,
        permissions: mj_core::config::PermissionMode::Yolo,
        workspace_prefix: ".local/share/hel/workspaces".into(),
    };

    assert_eq!(
        TargetTemplate::LocalBare.execution_policy(),
        mj_core::config::ExecutionPolicy::ConfiguredApprovals
    );
    assert_eq!(
        guardian.execution_policy(),
        mj_core::config::ExecutionPolicy::ConfiguredApprovals
    );
    assert_eq!(
        podman.execution_policy(),
        mj_core::config::ExecutionPolicy::Unconstrained
    );
    assert_eq!(
        yolo.execution_policy(),
        mj_core::config::ExecutionPolicy::Unconstrained
    );
}

const PROVISIONED_SESSION: &str = "0123456789abcdef0123456789abcdef";

/// Records every command a plan runs, and fails the one whose purpose it
/// was told to fail.
struct RecordingExecutor {
    failing_purpose: String,
    commands: Mutex<Vec<Vec<String>>>,
    created_target: std::sync::atomic::AtomicBool,
}

impl RecordingExecutor {
    fn failing(purpose: impl Into<String>) -> Self {
        Self {
            failing_purpose: purpose.into(),
            commands: Mutex::new(Vec::new()),
            created_target: std::sync::atomic::AtomicBool::new(false),
        }
    }

    fn succeeding() -> Self {
        Self::failing(String::new())
    }

    fn commands(&self) -> Vec<Vec<String>> {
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
        let mut argv = vec![command.program.clone()];
        argv.extend(command.args.clone());
        self.commands.lock().unwrap().push(argv);
        if command.creates_target {
            self.created_target
                .store(true, std::sync::atomic::Ordering::Relaxed);
        }
        Ok(CommandOutput {
            status: i32::from(command.purpose == self.failing_purpose),
            stdout: if command.purpose == "detect target platform" {
                b"Linux x86_64\n".to_vec()
            } else {
                Vec::new()
            },
            stderr: b"the step failed".to_vec(),
        })
    }
}

fn container_targets() -> Vec<targets::TargetTemplate> {
    let container = ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".into(),
        pull_policy: Default::default(),
        extra_run_args: Vec::new(),
        workspace_storage: Default::default(),
    };
    vec![
        targets::TargetTemplate::LocalPodman(container.clone()),
        targets::TargetTemplate::AppleContainer(container.clone()),
        targets::TargetTemplate::SshPodman {
            ssh: SshTarget {
                destination: "dev@example.test".into(),
                ssh_args: vec!["-o".into(), "BatchMode=yes".into()],
                os: Default::default(),
            },
            container,
        },
    ]
}

// Hard-won: cf8163f1: failed post-create provisioning leaked its container and masked the original error
#[test]
fn a_failure_after_the_container_exists_removes_it_and_keeps_the_original_error() {
    let name = targets::resource_name(PROVISIONED_SESSION).unwrap();
    for target in container_targets() {
        let plan = targets::provision_plan(
            &target,
            PROVISIONED_SESSION,
            "test-instance",
            &probe_bundle(),
            &[],
            None,
        )
        .unwrap();
        let executor = RecordingExecutor::failing("clone app");

        let error = provision_target(&plan, &target, PROVISIONED_SESSION, &executor, |_| {
            unreachable!("locator discovery must not run after a failed plan")
        })
        .unwrap_err();

        let reported = format!("{error:#}");
        assert!(reported.contains("clone app failed"), "{reported}");
        assert!(reported.contains("cleanup succeeded"), "{reported}");
        // Remote commands reach the target posix-quoted.
        let removal = executor
            .commands()
            .into_iter()
            .map(|arguments| arguments.join(" ").replace('\'', ""))
            .find(|command| command.contains("rm --force") && command.contains(&name))
            .expect("cleanup removes the exact provisioned container");
        assert!(removal.contains("rm --force"), "{removal}");
        assert!(removal.contains(&name), "{removal}");
    }
}

#[test]
fn target_creation_returns_repository_setup_without_running_it() {
    let target = podman_target();
    let plan = targets::provision_plan(
        &target,
        PROVISIONED_SESSION,
        "test-instance",
        &probe_bundle(),
        &[],
        None,
    )
    .unwrap();
    let executor = RecordingExecutor::succeeding();

    let (_, repositories) =
        provision_target_creation(&plan, &target, PROVISIONED_SESSION, &executor, |_| {
            Ok(TargetLocator::LocalPodman {
                borrowed_from: None,
                container_id: targets::resource_name(PROVISIONED_SESSION)?,
                workspace_storage: Default::default(),
            })
        })
        .unwrap();

    assert_eq!(executor.commands().len(), 1, "only podman run may execute");
    assert!(
        repositories
            .commands
            .iter()
            .any(|command| command.purpose == "clone app")
    );
}

#[test]
fn a_target_whose_creation_failed_is_never_torn_down() {
    for target in container_targets() {
        let plan = targets::provision_plan(
            &target,
            PROVISIONED_SESSION,
            "test-instance",
            &probe_bundle(),
            &[],
            None,
        )
        .unwrap();
        let creation = plan.split_at_target_creation().unwrap().0;
        let executor =
            RecordingExecutor::failing(creation.commands.last().unwrap().purpose.clone());

        let error = provision_target(&plan, &target, PROVISIONED_SESSION, &executor, |_| {
            unreachable!("locator discovery must not run after a failed plan")
        })
        .unwrap_err();

        let reported = format!("{error:#}");
        assert!(!reported.contains("cleanup"), "{reported}");
        assert_eq!(
            executor.commands().len(),
            creation.commands.len(),
            "a failed creation must not run a separate controller cleanup command"
        );
    }
}

// Hard-won: cf8163f1: undiscoverable created target was left orphaned after provisioning failure
#[test]
fn a_target_whose_locator_cannot_be_discovered_is_removed_again() {
    let target = podman_target();
    let plan = targets::provision_plan(
        &target,
        PROVISIONED_SESSION,
        "test-instance",
        &probe_bundle(),
        &[],
        None,
    )
    .unwrap();
    let executor = RecordingExecutor::succeeding();

    let error = provision_target(&plan, &target, PROVISIONED_SESSION, &executor, |_| {
        bail!("the container never reported an address")
    })
    .unwrap_err();

    let reported = format!("{error:#}");
    assert!(reported.contains("never reported an address"), "{reported}");
    assert!(reported.contains("cleanup succeeded"), "{reported}");
    let removal = executor
        .commands()
        .into_iter()
        .map(|arguments| arguments.join(" "))
        .find(|command| command.contains("podman rm --force --ignore"))
        .expect("cleanup removes the provisioned Podman container");
    assert!(removal.contains("podman rm --force --ignore"), "{removal}");
}

/// A raw project directory is the user's own: provisioning it creates
/// nothing that a failure could leak.
#[test]
fn a_bare_project_failure_removes_nothing() {
    let target = targets::TargetTemplate::LocalBare;
    let plan =
        targets::provision_bare_project_plan(&target, PROVISIONED_SESSION, "/srv/project").unwrap();
    let executor = RecordingExecutor::succeeding();

    let error = provision_target(&plan, &target, PROVISIONED_SESSION, &executor, |_| {
        bail!("the worker root was unreadable")
    })
    .unwrap_err();

    assert!(!format!("{error:#}").contains("cleanup"));
    assert!(executor.commands().is_empty());
}

/// Which sub-agent start failures may be tried again. A second start is safe
/// only when the first worker never published a control socket: it then owns
/// no relay, no journal and no harness, so nothing can be duplicated.
#[test]
fn only_a_worker_that_never_started_is_retried() {
    use crate::controller::readiness::WorkerStartupFailure;

    let pre_socket = anyhow::anyhow!("connect refused").context(WorkerStartupFailure {
        reached_socket: false,
    });
    assert!(subagent_start_is_retryable(&pre_socket));

    let after_socket = anyhow::anyhow!("connect refused").context(WorkerStartupFailure {
        reached_socket: true,
    });
    assert!(
        !subagent_start_is_retryable(&after_socket),
        "a worker that published its socket may own durable state"
    );

    let unmarked = anyhow::anyhow!("installing the worker binary failed");
    assert!(
        !subagent_start_is_retryable(&unmarked),
        "a failure that is not a startup wait says nothing about what it left behind"
    );

    let refused = anyhow::anyhow!("connect refused")
        .context(WorkerStartupFailure {
            reached_socket: false,
        })
        .context(mj_core::refusal::Refusal::precondition(
            "turn review cannot cover /work",
        ));
    assert!(
        !subagent_start_is_retryable(&refused),
        "a refusal names a precondition a second attempt would meet the same way"
    );

    let cancelled = anyhow::anyhow!("operation cancelled while connecting to the worker relay")
        .context(WorkerStartupFailure {
            reached_socket: false,
        });
    assert!(
        !subagent_start_is_retryable(&cancelled),
        "a cancelled operation was not asked to keep going"
    );
}

struct RawRegistrationExecutor;
impl CommandExecutor for RawRegistrationExecutor {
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
        let stdout = match command.purpose.as_str() {
            "resolve project repository and checkout" => "/srv/project\n/srv/project/.git\n",
            "list project remotes" => "",
            purpose => panic!("unexpected registration probe: {purpose}"),
        };
        Ok(CommandOutput {
            status: 0,
            stdout: stdout.as_bytes().to_vec(),
            stderr: Vec::new(),
        })
    }
}

/// A child that has to queue for a container start slot shows the wait as its
/// own stage, from the first moment it waits until it is admitted; a child
/// that finds a free slot reports nothing.
#[tokio::test]
async fn waiting_for_a_container_start_slot_is_its_own_stage_until_admission() {
    #[derive(Default)]
    struct StageRecorder {
        events: Mutex<Vec<(bool, targets::ProvisionStage)>>,
    }

    impl CommandExecutor for StageRecorder {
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
            unreachable!("waiting for a start slot runs no commands: {command:?}");
        }

        fn stage_started(&self, stage: targets::ProvisionStage) {
            self.events.lock().unwrap().push((true, stage));
        }

        fn stage_finished(&self, stage: targets::ProvisionStage) {
            self.events.lock().unwrap().push((false, stage));
        }
    }

    let gate = std::sync::Arc::new(tokio::sync::Semaphore::new(1));
    let free = StageRecorder::default();
    let permit = admit_container_start(&gate, &free)
        .await
        .expect("a free slot");
    assert!(free.events.lock().unwrap().is_empty());

    let queued = std::sync::Arc::new(StageRecorder::default());
    let waiter = {
        let (gate, queued) = (gate.clone(), queued.clone());
        mj_core::runtime::spawn(
            async move { admit_container_start(&gate, &*queued).await.is_some() },
        )
    };
    while queued.events.lock().unwrap().is_empty() {
        tokio::task::yield_now().await;
    }
    assert_eq!(
        *queued.events.lock().unwrap(),
        vec![(true, targets::ProvisionStage::WaitingForStartSlot)],
        "the stage is open while the child waits"
    );
    drop(permit);
    assert!(waiter.await.unwrap(), "admitted once the slot is free");
    assert_eq!(
        *queued.events.lock().unwrap(),
        vec![
            (true, targets::ProvisionStage::WaitingForStartSlot),
            (false, targets::ProvisionStage::WaitingForStartSlot)
        ],
        "the stage closes on admission"
    );
}

#[test]
fn provisioning_reports_the_pull_stage_from_the_wait_until_the_pull_work_returns() {
    #[derive(Default)]
    struct StageRecorder {
        stages: Mutex<Vec<targets::ProvisionStage>>,
        finished: Mutex<Vec<targets::ProvisionStage>>,
        notices: Mutex<Vec<String>>,
    }

    impl CommandExecutor for StageRecorder {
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
            unreachable!("waiting for an image runs no commands: {command:?}");
        }

        fn stage_started(&self, stage: targets::ProvisionStage) {
            self.stages.lock().unwrap().push(stage);
        }

        fn stage_finished(&self, stage: targets::ProvisionStage) {
            self.finished.lock().unwrap().push(stage);
        }

        fn notify_notice(&self, notice: &str) {
            self.notices.lock().unwrap().push(notice.to_owned());
        }
    }

    // Its own image, so a concurrent test cannot hold this lock.
    let image = "ghcr.io/example/pull-stage:latest";
    let target = targets::TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: image.to_owned(),
        pull_policy: mj_core::config::ImagePullPolicy::Auto,
        extra_run_args: Vec::new(),
        workspace_storage: Default::default(),
    });

    // Hard-won: 9c928ddc2: the pull stage closed before the work that pulls
    // the image ran, so a long first pull counted as a stalled Create.
    let quiet = StageRecorder::default();
    crate::image_pull_gate::with_image_ready(&target, &quiet, || {
        assert_eq!(
            *quiet.stages.lock().unwrap(),
            vec![targets::ProvisionStage::PullingImage],
            "the stage is open while the work that pulls runs"
        );
        assert!(quiet.finished.lock().unwrap().is_empty());
        Ok(())
    })
    .expect("nothing is downloading, so the work runs straight away");
    assert_eq!(
        *quiet.finished.lock().unwrap(),
        vec![targets::ProvisionStage::PullingImage]
    );
    assert!(
        quiet.notices.lock().unwrap().is_empty(),
        "a launch with nothing to wait for said {:?}",
        quiet.notices.lock().unwrap()
    );

    let lock = crate::image_pull_gate::image_pull_mutex(&targets::ImageHost::LocalPodman, image);
    let started = std::sync::Arc::new(std::sync::Barrier::new(2));
    let downloader = {
        let lock = lock.clone();
        let started = started.clone();
        std::thread::spawn(move || {
            let guard = crate::image_pull_gate::hold_image_pull(&lock, || false, || {}).unwrap();
            started.wait();
            std::thread::sleep(std::time::Duration::from_millis(300));
            drop(guard);
        })
    };
    started.wait();

    let waiting = StageRecorder::default();
    crate::image_pull_gate::with_image_ready(&target, &waiting, || {
        assert_eq!(
            *waiting.finished.lock().unwrap(),
            vec![targets::ProvisionStage::WaitingForImagePull],
            "the queue stage closes before pull work starts"
        );
        Ok(())
    })
    .expect("the launch proceeds once the download finishes");
    assert_eq!(
        *waiting.stages.lock().unwrap(),
        vec![
            targets::ProvisionStage::WaitingForImagePull,
            targets::ProvisionStage::PullingImage
        ]
    );
    let notices = waiting.notices.lock().unwrap();
    assert!(
        notices
            .iter()
            .any(|notice| notice.contains("Waiting for image") && notice.contains(image)),
        "{notices:?}"
    );
    downloader.join().expect("the download thread finishes");
}

#[derive(Default)]
struct CgroupExecutor {
    responses: std::cell::RefCell<Vec<CommandOutput>>,
    probes: std::cell::RefCell<Vec<CommandSpec>>,
    notices: std::cell::RefCell<Vec<String>>,
}

impl CgroupExecutor {
    fn answering(stdout: serde_json::Value) -> Self {
        Self {
            responses: std::cell::RefCell::new(vec![CommandOutput {
                status: 0,
                stdout: stdout.to_string().into_bytes(),
                stderr: Vec::new(),
            }]),
            ..Default::default()
        }
    }
}

impl CommandExecutor for CgroupExecutor {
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
        self.probes.borrow_mut().push(command.clone());
        Ok(self.responses.borrow_mut().remove(0))
    }

    fn notify_notice(&self, notice: &str) {
        self.notices.borrow_mut().push(notice.to_owned());
    }
}

fn limited_podman_target() -> targets::TargetTemplate {
    targets::TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".into(),
        pull_policy: Default::default(),
        extra_run_args: vec!["--cpus=4".into(), "--memory=8589934592".into()],
        workspace_storage: Default::default(),
    })
}

fn container_run_args(target: &targets::TargetTemplate) -> Vec<String> {
    targets::provision_plan(
        target,
        "0123456789abcdef0123456789abcdef",
        "test-instance",
        &probe_bundle(),
        &[],
        None,
    )
    .unwrap()
    .commands[0]
        .args
        .clone()
}

// The `host` object of `podman info` on a default openSUSE Tumbleweed, whose
// `user@.service` drop-in sets `Delegate=`: runc failed every session
// container with `openat2 .../memory.swap.max: no such file or directory`.
#[test]
fn limits_a_rootless_podman_host_cannot_enforce_are_dropped_and_reported() {
    let mut target = limited_podman_target();
    let executor = CgroupExecutor::answering(serde_json::json!({
        "cgroupManager": "systemd",
        "cgroupVersion": "v2",
        "cgroupControllers": ["pids"],
    }));

    enforce_cgroup_capable_limits(&mut target, None, &executor);
    let notices = executor.notices.borrow();

    let args = container_run_args(&target);
    assert!(
        !args
            .iter()
            .any(|arg| arg.starts_with("--cpus") || arg.starts_with("--memory")),
        "{args:?}"
    );
    assert!(args.iter().any(|arg| arg.starts_with("--pids-limit=")));
    assert_eq!(notices.len(), 1);
    assert!(
        notices[0].contains("cannot enforce session cpu and memory limits")
            && notices[0].contains("Delegate=pids memory cpu"),
        "{notices:?}"
    );

    // A host that does not report its controllers is unknown, not empty.
    let mut target = limited_podman_target();
    let executor = CgroupExecutor::answering(serde_json::json!({ "cgroupVersion": "v2" }));
    enforce_cgroup_capable_limits(&mut target, None, &executor);
    assert!(executor.notices.borrow().is_empty());
    let args = container_run_args(&target);
    assert!(args.contains(&"--cpus=4".to_owned()), "{args:?}");
    assert!(args.contains(&"--memory=8589934592".to_owned()), "{args:?}");
}

#[test]
fn docker_cgroup_limits_reuse_local_preflight_and_probe_ssh_once() {
    let info = serde_json::json!({
        "ServerVersion": "27.5.1",
        "OSType": "linux",
        "SecurityOptions": ["name=rootless"],
        "CgroupDriver": "systemd",
        "CgroupVersion": "2",
        "CpuCfsPeriod": false,
        "MemoryLimit": true,
    });
    let targets::TargetTemplate::LocalPodman(container) = limited_podman_target() else {
        unreachable!()
    };
    let ssh = SshTarget {
        destination: "dev@docker.example.test".into(),
        ssh_args: Vec::new(),
        os: Default::default(),
    };
    let config = mj_core::config::TargetTemplate::LocalDocker {
        container: ConfigContainer {
            gpus: None,
            shm_size: None,
            image: container.image.clone(),
            memory_hard_limit: None,
            build_cache: None,
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };

    let mut local = targets::TargetTemplate::LocalDocker(container.clone());
    let local_executor = CgroupExecutor::answering(info.clone());
    let capabilities = preflight_target(&config, &local_executor, TargetCheck::Launch).unwrap();
    enforce_cgroup_capable_limits(&mut local, capabilities, &local_executor);
    let mut remote = targets::TargetTemplate::SshDocker { ssh, container };
    let remote_executor = CgroupExecutor::answering(info);
    enforce_cgroup_capable_limits(&mut remote, None, &remote_executor);
    let local_probes = local_executor.probes.borrow();
    assert_eq!(local_probes.len(), 1);
    assert_eq!(local_probes[0].args, ["info", "--format", "{{json .}}"]);
    let remote_probes = remote_executor.probes.borrow();
    assert_eq!(remote_probes.len(), 1);
    assert_eq!(remote_probes[0].program, "ssh");
    assert!(
        remote_probes[0]
            .args
            .last()
            .unwrap()
            .contains("'docker' 'info' '--format' '{{json .}}'")
    );
    for (target, executor) in [(&local, &local_executor), (&remote, &remote_executor)] {
        let args = &target.image_host().unwrap().1.extra_run_args;
        assert_eq!(args, &["--memory=8589934592"]);
        let notices = executor.notices.borrow();
        assert_eq!(notices.len(), 1);
        assert!(notices[0].contains("Rootless Docker cannot enforce session cpu limits"));
    }
    assert!(remote_executor.notices.borrow()[0].contains("On dev@docker.example.test"));
}

/// A held real Git checkout overlaps file staging. Harness preflight waits for
/// the published checkout, and a preflight failure rolls back after both lanes.
#[cfg(unix)]
// Hard-won: 8a928a08b: harness preflight inspected an unfinished checkout.
#[tokio::test]
async fn managed_checkout_overlaps_payload_and_finishes_before_failed_launch_cleanup() {
    const NAME: &str =
        "managed_checkout_overlaps_payload_and_finishes_before_failed_launch_cleanup";
    const CHILD: &str = "MJ_TEST_CHECKOUT_PAYLOAD_OVERLAP";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), NAME))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "checkout-payload-overlap")
            .env(
                "MJ_WORKER_BINARY",
                mj_core::test_hooks::fake_worker_dispatcher(),
            )
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let source = crate::controller::test_support::committed_repository();
    let root = source.path().canonicalize().unwrap();
    let home = mj_core::config::DataLayout::current()
        .root()
        .to_path_buf()
        .join("codex-home");
    std::fs::create_dir_all(&home).unwrap();
    let mut config = Config::default();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    config.profiles.insert(
        "codex".into(),
        HarnessProfile::new(HarnessKind::Codex, home),
    );
    config.save().unwrap();
    let mut record =
        crate::controller::test_support::raw_session_on("localhost", root.to_str().unwrap());
    record.state = SessionState::Provisioning;
    record.target = None;
    record.native_session_id = None;
    record.create_managed_worktree = Some(true);
    record.no_project_memory = true;
    record.oracle = false;
    crate::database::save_session(&record).unwrap();
    let mut controller = Controller::load().unwrap();

    struct OverlapExecutor {
        checkout_started: std::sync::mpsc::Sender<()>,
        await_checkout: Mutex<std::sync::mpsc::Receiver<()>>,
        preparation_started: std::sync::mpsc::Sender<()>,
        await_preparation: Mutex<std::sync::mpsc::Receiver<()>>,
        checkout_finished: std::sync::atomic::AtomicBool,
        checkout: PathBuf,
    }
    impl CommandExecutor for OverlapExecutor {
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
            let bound = std::time::Duration::from_secs(20);
            match command.purpose.as_str() {
                "select managed clone starting branch" => {
                    self.checkout_started.send(())?;
                    self.await_preparation
                        .lock()
                        .unwrap()
                        .recv_timeout(bound)
                        .context("worker file staging did not overlap checkout")?;
                    let result = targets::ProcessExecutor.execute(command);
                    self.checkout_finished
                        .store(true, std::sync::atomic::Ordering::Release);
                    result
                }
                "install local worker ownership marker" => {
                    self.await_checkout
                        .lock()
                        .unwrap()
                        .recv_timeout(bound)
                        .context("checkout did not overlap worker file staging")?;
                    self.preparation_started.send(())?;
                    targets::ProcessExecutor.execute(command)
                }
                "prepare exact managed harness before worker startup" => {
                    assert!(
                        self.checkout.is_dir(),
                        "harness preflight needs the published checkout"
                    );
                    assert!(
                        self.checkout_finished
                            .load(std::sync::atomic::Ordering::Acquire)
                    );
                    bail!("injected harness preflight failure")
                }
                "start detached Mjolnir worker" => panic!("a failed setup must not start a worker"),
                _ => targets::ProcessExecutor.execute(command),
            }
        }
        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            targets::ProcessExecutor.execute_with_stdin(command, input)
        }
    }
    let (checkout_started, await_checkout) = std::sync::mpsc::channel();
    let (preparation_started, await_preparation) = std::sync::mpsc::channel();
    let executor = OverlapExecutor {
        checkout_started,
        await_checkout: Mutex::new(await_checkout),
        preparation_started,
        await_preparation: Mutex::new(await_preparation),
        checkout_finished: std::sync::atomic::AtomicBool::new(false),
        checkout: root.join(".mj/clones").join(&record.id),
    };
    let error = crate::controller::test_support::worker_test_scope_async(&record.id, async {
        controller
            .run_create(
                &record.id,
                &executor,
                false,
                false,
                || panic!("failed setup cannot commit"),
                &|| false,
            )
            .await
    })
    .await
    .unwrap_err();
    assert!(
        format!("{error:#}").contains("injected harness preflight failure"),
        "{error:#}"
    );
    assert!(
        executor
            .checkout_finished
            .load(std::sync::atomic::Ordering::Acquire)
    );
    assert_eq!(
        Controller::load().unwrap().state.sessions[&record.id].state,
        SessionState::Error
    );
    let checkout = root.join(".mj/clones").join(&record.id);
    assert!(
        !checkout.exists(),
        "rollback must remove the completed checkout"
    );
    assert!(!checkout.with_extension("provisioning").exists());
    assert!(
        root.join("nested/file.txt").is_file(),
        "source remains intact"
    );
}

/// Answers every command with success and a home directory. Like the real
/// executor, it refuses to start a command once cancelled and stops a running
/// one; it holds the cache cleanup's container listing until released.
struct GitCacheGcExecutor {
    purposes: std::sync::Arc<Mutex<Vec<String>>>,
    listing_started: std::sync::Arc<std::sync::atomic::AtomicBool>,
    release_listing: std::sync::Arc<std::sync::atomic::AtomicBool>,
    cancel: tokio_util::sync::CancellationToken,
}

impl CommandExecutor for GitCacheGcExecutor {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        self.cancel.is_cancelled()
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
        use std::sync::atomic::Ordering;
        if self.cancel.is_cancelled() {
            bail!("operation cancelled");
        }
        self.purposes.lock().unwrap().push(command.purpose.clone());
        if command.purpose == "find live container Git cache snapshots" {
            self.listing_started.store(true, Ordering::Release);
            while !self.release_listing.load(Ordering::Acquire) {
                if self.cancel.is_cancelled() {
                    bail!("operation cancelled");
                }
                std::thread::sleep(std::time::Duration::from_millis(5));
            }
        }
        Ok(CommandOutput {
            status: 0,
            stdout: b"/home/test".to_vec(),
            stderr: Vec::new(),
        })
    }
}

/// The deferred cleanup is restartable background work: it holds no handoff
/// admission, a handoff cancels it at once, and a handoff already draining
/// does not start it.
#[tokio::test]
async fn the_git_cache_cleanup_holds_no_admission_and_a_handoff_cancels_it() {
    use std::sync::atomic::{AtomicBool, Ordering};
    let purposes = Arc::new(Mutex::new(Vec::new()));
    let listing_started = Arc::new(AtomicBool::new(false));
    let release_listing = Arc::new(AtomicBool::new(false));
    let executor = {
        let (purposes, started, release) = (
            purposes.clone(),
            listing_started.clone(),
            release_listing.clone(),
        );
        move |cancel| GitCacheGcExecutor {
            purposes: purposes.clone(),
            listing_started: started.clone(),
            release_listing: release.clone(),
            cancel,
        }
    };
    let target = targets::TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "ubuntu:24.04".to_owned(),
        pull_policy: Default::default(),
        extra_run_args: Vec::new(),
        workspace_storage: Default::default(),
    });
    let mut bundle = ProjectBundleSpec {
        primary: "app".to_owned(),
        repositories: vec![targets::RepositorySpec {
            url: Some("https://github.com/example/app.git".to_owned()),
            push_urls: Vec::new(),
            destination: "app".to_owned(),
            git_ref: None,
            reference: None,
            history_cutoff: None,
        }],
    };
    let mut prepared = git_cache::prepare(
        &target,
        "session-12345678",
        &mut bundle,
        &mut Vec::new(),
        None,
        None,
        &executor(tokio_util::sync::CancellationToken::new()),
    )
    .unwrap()
    .expect("the fake host has Git");
    let gc = prepared.pending_gc.take().unwrap();
    let wait_for_listing = || async {
        while !listing_started.load(Ordering::Acquire) {
            tokio::time::sleep(std::time::Duration::from_millis(5)).await;
        }
    };
    let reset = || {
        purposes.lock().unwrap().clear();
        listing_started.store(false, Ordering::Release);
        release_listing.store(false, Ordering::Release);
    };

    // Running to completion: holds no admission, so a handoff is not delayed.
    reset();
    let gate = Arc::new(mj_core::upgrade::Gate::default());
    let task = defer_git_cache_gc(&gate, gc.clone(), executor.clone()).expect("an open gate");
    wait_for_listing().await;
    assert!(gate.active_labels().is_empty());
    release_listing.store(true, Ordering::Release);
    task.await.unwrap();
    assert_eq!(
        *purposes.lock().unwrap(),
        [
            "find live container Git cache snapshots",
            "prune the container host Git cache"
        ]
    );

    // A handoff cancels the running cleanup before its second command,
    // whether it is waiting (draining) or has closed admission, and closing
    // is not held back by the cleanup.
    for close in [false, true] {
        reset();
        let gate = Arc::new(mj_core::upgrade::Gate::default());
        let task = defer_git_cache_gc(&gate, gc.clone(), executor.clone()).unwrap();
        wait_for_listing().await;
        if close {
            assert!(
                gate.try_close(),
                "the cleanup does not hold the handoff back"
            );
        } else {
            gate.begin_draining();
        }
        task.await.unwrap();
        assert_eq!(
            *purposes.lock().unwrap(),
            ["find live container Git cache snapshots"],
            "the cancelled cleanup must not reach the prune"
        );
    }

    // A handoff already draining does not start it at all.
    reset();
    let gate = Arc::new(mj_core::upgrade::Gate::default());
    gate.begin_draining();
    assert!(defer_git_cache_gc(&gate, gc, executor).is_none());
    assert!(purposes.lock().unwrap().is_empty());
}

#[test]
fn provisioning_permission_changes_respect_target_ownership() {
    const CHILD: &str = "MJ_PROVISION_PERMISSION_CHANGE_TEST";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "provisioning_permission_changes_respect_target_ownership",
        ))
        .env(CHILD, "1")
        .env(
            "MJ_WORKER_BINARY",
            mj_core::worker_build::test_worker_executable(),
        )
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    for container in [false, true] {
        let mut config = ssh_docker_registration_config();
        if !container {
            config.targets.insert(
                "docker".into(),
                serde_json::from_str(
                    r#"{"kind":"ssh-bare","host":"builder","permissions":"yolo"}"#,
                )
                .unwrap(),
            );
        }
        let mut session =
            crate::controller::test_support::checkpoint_test_session(PROVISIONED_SESSION);
        session.state = SessionState::Provisioning;
        session.target_template_id = "docker".into();
        session.last_profile = "codex".into();
        session.target = None;
        session.target_runtime = Some(
            mj_core::state::TargetRuntimeSettings::from_template_with_guardian(
                &config.targets["docker"],
                &config.guardian,
            )
            .into(),
        );
        if container {
            config.guardian.container_permissions = mj_core::config::PermissionMode::Guardian;
        } else {
            config.targets.insert(
                "docker".into(),
                serde_json::from_str(
                    r#"{"kind":"ssh-bare","host":"builder","permissions":"guardian"}"#,
                )
                .unwrap(),
            );
        }
        crate::database::save_session(&session).unwrap();
        let mut controller = Controller {
            config,
            state: State {
                environment_owners: [(session.id.clone(), session.id.clone())]
                    .into_iter()
                    .collect(),
                sessions: [(session.id.clone(), session)].into_iter().collect(),
                ..State::default()
            },
        };
        let executor = RecordingExecutor::failing("verify SSH connectivity");
        let error =
            futures::executor::block_on(crate::controller::test_support::worker_test_scope_async(
                PROVISIONED_SESSION,
                controller.provision_session_with_failure_disposition(
                    PROVISIONED_SESSION,
                    &executor,
                    None,
                    ProvisioningFailureDisposition::Preserve,
                    RepositorySeed::Restore(None),
                ),
            ))
            .unwrap_err();
        let detail = format!("{error:#}");
        if container {
            assert!(
                !detail.contains("target access settings changed"),
                "{detail}"
            );
        } else {
            assert!(
                detail.contains("target access settings changed before provisioning"),
                "{detail}"
            );
        }
    }
}
