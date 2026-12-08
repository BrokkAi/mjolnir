use std::cell::RefCell;
use std::collections::BTreeMap;
use std::path::PathBuf;
use std::time::{Duration, Instant};

use anyhow::Result;

use crate::targets::image_refresh_plan;

use crate::controller::Controller;
use mj_core::config::{
    Config, ContainerTemplate as ConfigContainer, ProjectBundle, ProjectRepository, SshConnection,
    TargetTemplate,
};
use mj_core::state::State;

use crate::targets::unwrapped_remote_line;
use crate::targets::{
    self, CommandExecutor, CommandOutput, CommandSpec, ContainerTemplate, ImageHost, RefreshWhen,
};

use super::*;

#[test]
fn provisioning_uses_accepted_fetch_and_push_settings_after_the_catalog_changes() {
    struct NoProbe;
    impl CommandExecutor for NoProbe {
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
            panic!(
                "accepted source must not be recomputed: {}",
                command.purpose
            );
        }
    }
    let mut session = crate::database::test_session("accepted-project", "saved");
    session.project = Some(
        mj_core::repository::ProjectBundleSnapshot {
            bundle: ProjectBundle {
                primary_repo: "original-repository-id".into(),
                repositories: vec![ProjectRepository {
                    id: "original-repository-id".into(),
                    github: None,
                    local: Some("/removed/checkout".into()),
                    destination: "original-layout".into(),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
            identities: BTreeMap::from([(
                "original-repository-id".into(),
                mj_core::repository::RepositoryIdentity::Github("acme".into(), "app".into()),
            )]),
            network_sources: BTreeMap::from([(
                "original-repository-id".into(),
                mj_core::remote_git::NetworkGitSource {
                    fetch_url: "https://github.com/acme/app.git".into(),
                    push_urls: vec![
                        "git@github.com:developer/app.git".into(),
                        "ssh://mirror.example/app.git".into(),
                    ],
                },
            )]),
            plain_directories: Default::default(),
        }
        .into(),
    );
    let spec = backend_session_bundle(&session, &Config::default(), &NoProbe).unwrap();
    assert_eq!(spec.primary, "original-layout");
    assert_eq!(
        spec.repositories[0].url.as_deref(),
        Some("https://github.com/acme/app.git")
    );
    assert_eq!(
        spec.repositories[0].push_urls,
        vec![
            "git@github.com:developer/app.git",
            "ssh://mirror.example/app.git"
        ]
    );
}

/// A fake executor that fails the SSH probe a fixed number of times.
struct SshProbeExecutor {
    failures_remaining: RefCell<u32>,
    attempts: RefCell<u32>,
    cancel_after: Option<u32>,
}
impl SshProbeExecutor {
    fn new(failures: u32) -> Self {
        Self {
            failures_remaining: RefCell::new(failures),
            attempts: RefCell::new(0),
            cancel_after: None,
        }
    }
}
impl CommandExecutor for SshProbeExecutor {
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
        *self.attempts.borrow_mut() += 1;
        let mut remaining = self.failures_remaining.borrow_mut();
        if *remaining == 0 {
            return Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            });
        }
        *remaining -= 1;
        Ok(CommandOutput {
            status: 255,
            stdout: Vec::new(),
            stderr: b"ssh: connect to host 10.0.0.1 port 22: Connection refused\n".to_vec(),
        })
    }

    fn cancellation_requested(&self) -> bool {
        self.cancel_after
            .is_some_and(|limit| *self.attempts.borrow() >= limit)
    }
}
fn ssh_probe_spec() -> CommandSpec {
    CommandSpec::new("ssh", ["host", "true"]).purpose("wait for EC2 SSH availability")
}
/// A virtual clock advanced only by the injected sleep hook.
fn virtual_clock() -> (std::rc::Rc<std::cell::Cell<Instant>>, Instant) {
    let start = Instant::now();
    (std::rc::Rc::new(std::cell::Cell::new(start)), start)
}
#[test]
fn ssh_readiness_wait_succeeds_after_failed_probes() {
    let executor = SshProbeExecutor::new(3);
    let (clock, _) = virtual_clock();
    let sleep_clock = clock.clone();
    wait_for_ssh_ready(
        &executor,
        &ssh_probe_spec(),
        Duration::from_secs(300),
        {
            let clock = clock.clone();
            move || clock.get()
        },
        move |delay| sleep_clock.set(sleep_clock.get() + delay),
    )
    .expect("the wait succeeds once SSH answers");
    assert_eq!(*executor.attempts.borrow(), 4);
}
#[test]
fn ssh_readiness_wait_gives_up_at_the_deadline_and_reports_the_last_error() {
    let executor = SshProbeExecutor::new(u32::MAX);
    let (clock, _) = virtual_clock();
    let sleep_clock = clock.clone();
    let error = wait_for_ssh_ready(
        &executor,
        &ssh_probe_spec(),
        Duration::from_secs(30),
        {
            let clock = clock.clone();
            move || clock.get()
        },
        move |delay| sleep_clock.set(sleep_clock.get() + delay),
    )
    .expect_err("the wait stops at the deadline");
    let message = error.to_string();
    assert!(message.contains("timed out after 30s"), "{message}");
    assert!(message.contains("Connection refused"), "{message}");
}
#[test]
fn ssh_readiness_wait_stops_when_cancellation_is_requested() {
    let mut executor = SshProbeExecutor::new(u32::MAX);
    executor.cancel_after = Some(2);
    let (clock, _) = virtual_clock();
    let sleep_clock = clock.clone();
    let error = wait_for_ssh_ready(
        &executor,
        &ssh_probe_spec(),
        Duration::from_secs(300),
        {
            let clock = clock.clone();
            move || clock.get()
        },
        move |delay| sleep_clock.set(sleep_clock.get() + delay),
    )
    .expect_err("the wait stops when cancelled");
    assert!(error.to_string().contains("cancelled"), "{error}");
    assert_eq!(*executor.attempts.borrow(), 2);
}

#[test]
fn github_token_is_inherited_only_by_managed_containers() {
    let mut podman = targets::TargetTemplate::LocalPodman(ContainerTemplate {
        gpus: None,
        shm_size: None,
        build_cache: None,
        image: "dev:1".into(),
        pull_policy: Default::default(),
        extra_run_args: vec![],
        workspace_storage: Default::default(),
    });
    assert!(configure_github_token_environment(&mut podman));
    let targets::TargetTemplate::LocalPodman(container) = podman else {
        unreachable!()
    };
    assert!(
        container
            .extra_run_args
            .windows(2)
            .any(|arguments| arguments == ["--env", "GH_TOKEN"])
    );
    assert!(
        !container
            .extra_run_args
            .iter()
            .any(|argument| argument.contains("github-token"))
    );

    let mut bare = targets::TargetTemplate::LocalBare;
    assert!(!configure_github_token_environment(&mut bare));
    assert_eq!(bare, targets::TargetTemplate::LocalBare);
    assert_eq!(
        crate::github_credential::usable_github_token("  token-value\n"),
        Some("token-value")
    );
    assert_eq!(
        crate::github_credential::usable_github_token("not a token"),
        None
    );

    let mut bundle = targets::ProjectBundleSpec {
        primary: "app".into(),
        repositories: vec![targets::RepositorySpec {
            url: Some("git@github.com:example/app.git".into()),
            push_urls: vec![
                "git@github.com:fork/app.git".into(),
                "git://github.com/legacy/app.git".into(),
                "ssh://git@example.test/app.git".into(),
            ],
            destination: "app".into(),
            git_ref: None,
            reference: None,
            history_cutoff: None,
        }],
    };
    use_github_https_urls(&mut bundle);
    assert_eq!(
        bundle.repositories[0].url.as_deref(),
        Some("https://github.com/example/app.git")
    );
    assert_eq!(
        bundle.repositories[0].push_urls,
        [
            "https://github.com/fork/app.git",
            "https://github.com/legacy/app.git",
            "ssh://git@example.test/app.git"
        ]
    );
}

/// A value that came from a reference must not reach the engine at all: the
/// engine records `--env` in the container's configuration, and `sudo` (a
/// sandbox's engine runs under it) logs every command line. Referenced values
/// reach the worker through `launch.json` instead.
#[test]
fn a_container_launch_gives_the_engine_only_literal_environment_entries() {
    use mj_core::config::{Environment, EnvironmentValue, SecretResolver, with_secret_resolver};
    let resolver = SecretResolver::fixed(
        BTreeMap::new(),
        BTreeMap::from([("stored".to_owned(), "sk-secret-value".to_owned())]),
    );
    let mut container = container_target("dev:1", Default::default());
    container.build_cache = Some(mj_core::config::TargetBuildCache {
        remote: Some("s3://test-build-cache/mbx".into()),
        remote_region: Some("us-east-1".into()),
        max_total_size: Some("20GiB".into()),
        ..Default::default()
    });
    container.environment = with_secret_resolver(resolver, || {
        Environment::from_sources(BTreeMap::from([
            (
                "API_KEY".to_owned(),
                EnvironmentValue::FromSecret("stored".to_owned()),
            ),
            (
                "MODE".to_owned(),
                EnvironmentValue::Literal("fast".to_owned()),
            ),
        ]))
    });
    let template = TargetTemplate::SshNitro {
        ssh: SshConnection {
            host: "ec2.example.test".into(),
            user: None,
            identity_file: None,
            extra_args: vec![],
            os: Default::default(),
        },
        container: container.clone(),
    };
    let target = backend_target(&template, None, ContainerOverrides::default()).unwrap();
    let session_id = "0123456789abcdef";
    let bundle = targets::ProjectBundleSpec {
        primary: "app".into(),
        repositories: vec![targets::RepositorySpec {
            url: Some("https://example.test/app.git".into()),
            push_urls: vec![],
            destination: "app".into(),
            git_ref: None,
            reference: None,
            history_cutoff: None,
        }],
    };
    let accepted: ProjectBundle = serde_json::from_value(serde_json::json!({
        "primary_repo": "app",
        "repositories": [
            {"id":"tools", "github":"acme/tools", "destination":"tools", "mbx_namespace":"-Cache/tools"},
            {"id":"app", "github":"https://github.com/Acme/App.git", "destination":"app"},
            {"id":"alias", "github":"Acme/App", "destination":"alias"},
            {"id":"local", "local":"/repo", "destination":"local"}
        ]
    })).unwrap();
    use super::super::provisioning::{NitroBuildCache, nitro_build_cache};
    let NitroBuildCache::Remote(mbx_remote) =
        nitro_build_cache(&template, Some(&accepted)).unwrap()
    else {
        panic!("the Nitro target and accepted bundle should enable the remote");
    };
    let plan = targets::provision_plan_named(
        &target,
        session_id,
        "test-instance",
        &bundle,
        &[],
        None,
        &targets::resource_name(session_id).unwrap(),
        targets::ProvisionOptions {
            nitro_mbx_remote: Some(&mbx_remote),
            ..Default::default()
        },
    )
    .unwrap();
    assert_eq!(
        container_environment(&container, ContainerOverrides::default()),
        ["--env", "MODE=fast"]
    );
    let run = plan
        .commands
        .iter()
        .find(|command| command.creates_target)
        .unwrap();
    let line = run.args.last().unwrap();
    assert!(!line.contains("sk-secret-value"), "{line}");
    assert!(!line.contains("API_KEY"), "{line}");
    assert!(line.contains("'--env' 'MODE=fast'"), "{line}");
    assert!(
        line.contains("'--mbx-remote' 's3://test-build-cache/mbx'"),
        "{line}"
    );
    assert!(line.contains("'--mbx-remote-region=us-east-1'"), "{line}");
    assert!(line.contains("'--mbx-cache-budget=20GiB'"), "{line}");
    assert!(
        line.contains("'--mbx-namespace=Acme/App' '--mbx-namespace=-Cache/tools'"),
        "{line}"
    );
    assert_eq!(line.matches("'--mbx-namespace=").count(), 2, "{line}");
    assert!(!line.contains("MBX_REMOTE_"), "{line}");
    assert!(!run.env.keys().any(|name| name.starts_with("MBX_REMOTE_")));
    assert_eq!(run.sensitive_stdin(), None);
}

fn container_target(image: &str, pull_policy: mj_core::config::ImagePullPolicy) -> ConfigContainer {
    ConfigContainer {
        gpus: None,
        shm_size: None,
        memory_hard_limit: None,
        build_cache: None,
        image: image.into(),
        pull_policy,
        platform: None,
        cpus: None,
        memory: None,
        environment: Default::default(),
        workspace_storage: Default::default(),
    }
}

// Hard-won: 8c5355ea19ec: auto-policy images were skipped, leaving first Create to download them
#[test]
fn the_image_refresh_plan_covers_every_configured_container_image_except_never() {
    use mj_core::config::ImagePullPolicy;

    let mut config = Config::default();
    config.targets.insert(
        "podman".into(),
        TargetTemplate::LocalPodman {
            container: container_target("ghcr.io/example/dev:latest", ImagePullPolicy::Auto),
        },
    );
    // The same image on the same host, named by a second target.
    config.targets.insert(
        "podman-again".into(),
        TargetTemplate::LocalPodman {
            container: container_target("ghcr.io/example/dev:latest", ImagePullPolicy::Auto),
        },
    );
    config.targets.insert(
        "ssh".into(),
        TargetTemplate::SshPodman {
            ssh: SshConnection {
                host: "builder.example.test".into(),
                user: Some("dev".into()),
                identity_file: Some(PathBuf::from("/home/dev/.ssh/builder")),
                extra_args: Vec::new(),
                os: Default::default(),
            },
            container: ConfigContainer {
                platform: Some("linux/amd64".into()),
                ..container_target("ghcr.io/example/dev:latest", ImagePullPolicy::Auto)
            },
        },
    );
    config.targets.insert(
        "docker".into(),
        TargetTemplate::LocalDocker {
            container: container_target("ghcr.io/example/dev:1.2.3", ImagePullPolicy::Newer),
        },
    );
    config.targets.insert(
        "pinned".into(),
        TargetTemplate::LocalPodman {
            container: container_target(
                "ghcr.io/example/dev@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                ImagePullPolicy::Auto,
            ),
        },
    );
    // Apple's engine joins the startup download like every other engine.
    config.targets.insert(
        "apple".into(),
        TargetTemplate::AppleContainer {
            container: container_target("ghcr.io/example/dev:1.2.3", ImagePullPolicy::Auto),
        },
    );
    config.targets.insert(
        "ssh-apple".into(),
        TargetTemplate::SshAppleContainer {
            ssh: SshConnection {
                host: "mac.example.test".into(),
                user: Some("dev".into()),
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            container: container_target("ghcr.io/example/dev:latest", ImagePullPolicy::Auto),
        },
    );
    // An explicit `never` is the one way to keep an image out of the plan.
    config.targets.insert(
        "never".into(),
        TargetTemplate::LocalDocker {
            container: container_target("ghcr.io/example/offline:latest", ImagePullPolicy::Never),
        },
    );
    // Two targets sharing one image on one host, wanting it at different
    // freshness: one download, on the more eager schedule.
    config.targets.insert(
        "merge-missing".into(),
        TargetTemplate::LocalDocker {
            container: container_target("ghcr.io/example/shared:2", ImagePullPolicy::Missing),
        },
    );
    config.targets.insert(
        "merge-newer".into(),
        TargetTemplate::LocalDocker {
            container: container_target("ghcr.io/example/shared:2", ImagePullPolicy::Newer),
        },
    );

    let plan = image_refresh_plan(&config, config.targets.keys().map(String::as_str), None).pulls;
    assert_eq!(
        plan.len(),
        7,
        "expected one refresh per host, image and platform: {plan:?}"
    );

    let entry = |host: &ImageHost, image: &str| {
        plan.iter()
            .find(|refresh| &refresh.host == host && refresh.image == image)
            .unwrap_or_else(|| panic!("no refresh for {image} on {}: {plan:?}", host.label()))
    };

    let local = entry(&ImageHost::LocalPodman, "ghcr.io/example/dev:latest");
    assert_eq!(local.when, RefreshWhen::Always);
    assert_eq!(local.pull.program, "podman");
    assert_eq!(local.pull.args, ["pull", "ghcr.io/example/dev:latest"]);
    assert_eq!(local.prune.args, ["image", "prune", "-f"]);
    assert_eq!(
        local.image_id.args,
        [
            "image",
            "inspect",
            "--format",
            "{{.Id}}",
            "ghcr.io/example/dev:latest"
        ]
    );

    let docker = entry(&ImageHost::LocalDocker, "ghcr.io/example/dev:1.2.3");
    assert_eq!(docker.when, RefreshWhen::Always);
    assert_eq!(docker.pull.program, "docker");
    assert_eq!(docker.pull.args, ["pull", "ghcr.io/example/dev:1.2.3"]);
    assert_eq!(docker.prune.args, ["image", "prune", "-f"]);

    // A versioned tag and a digest pin only need the host to have a copy.
    let apple = entry(&ImageHost::AppleContainer, "ghcr.io/example/dev:1.2.3");
    assert_eq!(apple.when, RefreshWhen::WhenAbsent);
    assert_eq!(apple.pull.program, "container");
    assert_eq!(
        apple.pull.args,
        ["image", "pull", "ghcr.io/example/dev:1.2.3"]
    );
    assert_eq!(apple.prune.program, "container");
    assert_eq!(apple.prune.args, ["image", "prune"]);
    let remote_apple = plan
        .iter()
        .find(|refresh| matches!(refresh.host, ImageHost::SshAppleContainer(_)))
        .expect("the remote Apple host is refreshed over SSH");
    assert_eq!(remote_apple.prune.program, "ssh");
    assert!(
        remote_apple
            .prune
            .args
            .contains(&"dev@mac.example.test".to_owned())
    );
    assert_eq!(
        remote_apple
            .prune
            .args
            .last()
            .map(|arg| unwrapped_remote_line(arg)),
        Some("'container' 'image' 'prune'")
    );
    let pinned = plan
        .iter()
        .find(|refresh| refresh.image.contains("sha256:"))
        .expect("a digest pin is still downloaded once when absent");
    assert_eq!(pinned.when, RefreshWhen::WhenAbsent);

    assert!(
        !plan.iter().any(|refresh| refresh.image.contains("offline")),
        "a never policy was downloaded in the background: {plan:?}"
    );

    let shared = entry(&ImageHost::LocalDocker, "ghcr.io/example/shared:2");
    assert_eq!(
        shared.when,
        RefreshWhen::Always,
        "the more eager of two targets sharing an image wins"
    );

    let ssh = plan
        .iter()
        .find(|refresh| matches!(refresh.host, ImageHost::SshPodman(_)))
        .expect("the SSH host is refreshed over its own connection");
    assert_eq!(ssh.when, RefreshWhen::Always);
    assert_eq!(ssh.pull.program, "ssh");
    // The identity file and destination come from the same builder
    // provisioning uses.
    assert!(ssh.pull.args.contains(&"/home/dev/.ssh/builder".to_owned()));
    assert!(
        ssh.pull
            .args
            .contains(&"dev@builder.example.test".to_owned())
    );
    assert_eq!(
        ssh.pull.args.last().map(|arg| unwrapped_remote_line(arg)),
        Some("'podman' 'pull' '--platform=linux/amd64' 'ghcr.io/example/dev:latest'")
    );
    assert_eq!(
        ssh.prune.args.last().map(|arg| unwrapped_remote_line(arg)),
        Some("'podman' 'image' 'prune' '-f'")
    );
}
#[test]
fn ssh_docker_image_refresh_runs_docker_on_the_configured_host() {
    use mj_core::config::ImagePullPolicy;

    let mut config = Config::default();
    config.targets.insert(
        "docker".into(),
        TargetTemplate::SshDocker {
            ssh: SshConnection {
                host: "builder.example.test".into(),
                user: Some("dev".into()),
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            container: ConfigContainer {
                gpus: None,
                shm_size: None,
                memory_hard_limit: None,
                build_cache: None,
                image: "ghcr.io/example/dev:latest".into(),
                pull_policy: ImagePullPolicy::Auto,
                platform: Some("linux/amd64".into()),
                cpus: None,
                memory: None,
                environment: Default::default(),
                workspace_storage: Default::default(),
            },
        },
    );

    let refresh = image_refresh_plan(&config, config.targets.keys().map(String::as_str), None)
        .pulls
        .pop()
        .expect("refresh plan");
    assert_eq!(
        refresh.host,
        ImageHost::SshDocker(SshTarget::from(
            match config.targets.get("docker").unwrap() {
                TargetTemplate::SshDocker { ssh, .. } => ssh,
                _ => unreachable!(),
            }
        ))
    );
    assert_eq!(refresh.pull.program, "ssh");
    assert_eq!(
        refresh
            .pull
            .args
            .last()
            .map(|arg| unwrapped_remote_line(arg)),
        Some("'docker' 'pull' '--platform=linux/amd64' 'ghcr.io/example/dev:latest'")
    );
    assert_eq!(
        refresh
            .prune
            .args
            .last()
            .map(|arg| unwrapped_remote_line(arg)),
        Some("'docker' 'image' 'prune' '-f'")
    );
    assert_eq!(refresh.when, RefreshWhen::Always);
}

#[test]
fn deployment_capacity_groups_local_and_same_host_targets() {
    let container = || ConfigContainer {
        gpus: None,
        shm_size: None,
        memory_hard_limit: None,
        build_cache: None,
        image: "dev:1".into(),
        pull_policy: Default::default(),
        platform: None,
        cpus: None,
        memory: None,
        environment: Default::default(),
        workspace_storage: Default::default(),
    };
    let ssh = |host: &str| SshConnection {
        host: host.into(),
        user: Some("builder".into()),
        identity_file: None,
        extra_args: Vec::new(),
        os: Default::default(),
    };
    let config = Config {
        images: Default::default(),
        mcp: Default::default(),
        keys: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        subagents: Default::default(),
        version: mj_core::config::CONFIG_VERSION,
        sessions_side: Default::default(),
        sidebar_size: Default::default(),
        advanced: Default::default(),
        notify: Default::default(),
        spinner: Default::default(),
        theme: Default::default(),
        phone: Default::default(),
        daemon: Default::default(),
        github: Default::default(),
        guardian: Default::default(),
        review: Default::default(),
        sessionwiki: Default::default(),
        legacy_startup: (),
        default_targets: Default::default(),
        disabled_targets: Default::default(),
        machines: Default::default(),
        profiles: BTreeMap::new(),
        bundles: BTreeMap::new(),
        targets: BTreeMap::from([
            (
                "apple".into(),
                TargetTemplate::AppleContainer {
                    container: container(),
                },
            ),
            (
                "local".into(),
                TargetTemplate::LocalPodman {
                    container: container(),
                },
            ),
            (
                "bare".into(),
                TargetTemplate::SshBare {
                    ssh: ssh("builder"),
                    permissions: mj_core::config::PermissionMode::Yolo,
                    workspace_prefix: ".local/share/hel/workspaces".into(),
                },
            ),
            (
                "remote-container".into(),
                TargetTemplate::SshPodman {
                    ssh: ssh("builder"),
                    container: container(),
                },
            ),
            (
                "alias".into(),
                TargetTemplate::SshBare {
                    ssh: ssh("builder-alias"),
                    permissions: mj_core::config::PermissionMode::Yolo,
                    workspace_prefix: ".local/share/hel/workspaces".into(),
                },
            ),
        ]),
    };
    let controller = Controller {
        config,
        state: State::default(),
    };

    let targets = controller.deployment_capacity_targets();

    assert_eq!(targets.len(), 3);
    let local = targets.iter().find(|target| target.id == "local").unwrap();
    assert_eq!(local.target_ids, ["apple", "local"]);
    let builder = targets
        .iter()
        .find(|target| target.id == "ssh:builder")
        .unwrap();
    assert_eq!(builder.target_ids, ["bare", "remote-container"]);
    assert_eq!(builder.probes.len(), 1);
    assert!(
        targets
            .iter()
            .any(|target| target.id == "ssh:builder-alias")
    );
}

// Hard-won: #1494: the disabled bare sibling `mj ec2 create` registers made a Nitro host admit against physical RAM less the reserve.
#[test]
fn nitro_host_with_only_a_disabled_sibling_samples_its_sandbox_pool() {
    let ssh = SshConnection {
        host: "nitro".into(),
        user: Some("ec2-user".into()),
        identity_file: None,
        extra_args: Vec::new(),
        os: Default::default(),
    };
    let mut config = Config {
        targets: BTreeMap::from([
            (
                "nitro".into(),
                TargetTemplate::SshNitro {
                    ssh: ssh.clone(),
                    container: ConfigContainer {
                        gpus: None,
                        shm_size: None,
                        memory_hard_limit: None,
                        build_cache: None,
                        image: "dev:1".into(),
                        pull_policy: Default::default(),
                        platform: None,
                        cpus: None,
                        memory: None,
                        environment: Default::default(),
                        workspace_storage: Default::default(),
                    },
                },
            ),
            (
                "nitro-raw".into(),
                TargetTemplate::SshBare {
                    ssh,
                    permissions: mj_core::config::PermissionMode::Guardian,
                    workspace_prefix: ".local/share/mjolnir/workspaces".into(),
                },
            ),
        ]),
        disabled_targets: ["nitro-raw".to_owned()].into(),
        ..Config::default()
    };
    let samples_pool = |config: &Config| {
        let controller = Controller {
            config: config.clone(),
            state: State::default(),
        };
        let targets = controller.deployment_capacity_targets();
        let [host] = targets.as_slice() else {
            panic!("one host expected: {targets:?}");
        };
        assert_eq!(host.target_ids, ["nitro", "nitro-raw"]);
        let [probe] = host.probes.as_slice() else {
            panic!("one probe expected: {:?}", host.probes);
        };
        probe.args.last().unwrap().contains("microvm.info=")
    };
    assert!(samples_pool(&config));
    // An enabled bare sibling runs sessions on the host's own memory.
    config.disabled_targets.clear();
    assert!(!samples_pool(&config));
}
struct PreflightExecutor {
    outputs: RefCell<Vec<CommandOutput>>,
    notices: RefCell<Vec<String>>,
}
impl CommandExecutor for PreflightExecutor {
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
        Ok(self.outputs.borrow_mut().remove(0))
    }

    fn notify_notice(&self, notice: &str) {
        self.notices.borrow_mut().push(notice.to_owned());
    }
}

#[test]
fn ssh_apple_container_launch_preflight_starts_the_service_after_connectivity() {
    let template = TargetTemplate::SshAppleContainer {
        ssh: SshConnection {
            host: "mac.example.test".into(),
            user: None,
            identity_file: None,
            extra_args: vec![],
            os: Default::default(),
        },
        container: container_target("ubuntu:24.04", Default::default()),
    };
    let response = |status, stdout: &[u8]| CommandOutput {
        status,
        stdout: stdout.to_vec(),
        stderr: vec![],
    };
    let executor = PreflightExecutor {
        outputs: RefCell::new(vec![
            response(0, b""),
            response(1, br#"{"status":"unregistered"}"#),
            response(0, b""),
            response(0, br#"{"status":"running"}"#),
        ]),
        notices: RefCell::new(vec![]),
    };
    preflight_target(&template, &executor, TargetCheck::Launch).unwrap();
    assert!(executor.outputs.borrow().is_empty());
}

// Hard-won: d7afd671: the old preflight rejected Podman 4.0 despite root-default sessions no longer needing keep-id.
#[test]
fn local_podman_preflight_failures_explain_the_problem_and_offer_retry() {
    let template = TargetTemplate::LocalPodman {
        container: ConfigContainer {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "ubuntu:24.04".into(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let executor = PreflightExecutor {
        outputs: RefCell::new(vec![CommandOutput {
            status: 0,
            stdout: b"podman version 3.4.7\n".to_vec(),
            stderr: vec![],
        }]),
        notices: RefCell::new(vec![]),
    };

    let error = preflight_target(&template, &executor, TargetCheck::Launch)
        .unwrap_err()
        .to_string();
    assert!(error.contains("Retry launch"));
    #[cfg(target_os = "macos")]
    assert!(error.contains(mj_targets::targets::PODMAN_UNSUPPORTED_ON_MACOS));
    #[cfg(not(target_os = "macos"))]
    assert!(error.contains("Podman 4.0.0"));
}

// Hard-won: d7afd671: the old preflight rejected Podman 4.0 despite root-default sessions no longer needing keep-id.
#[test]
fn ssh_podman_preflight_failures_name_the_destination_and_offer_retry() {
    let template = TargetTemplate::SshPodman {
        ssh: SshConnection {
            host: "example.test".into(),
            user: Some("dev".into()),
            identity_file: None,
            extra_args: vec![],
            os: Default::default(),
        },
        container: ConfigContainer {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "ubuntu:24.04".into(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let executor = PreflightExecutor {
        outputs: RefCell::new(vec![CommandOutput {
            status: 0,
            stdout: crate::targets::ssh_podman_probe_fixture(&[(
                "version",
                0,
                "podman version 3.4.7\n",
                "",
            )]),
            stderr: vec![],
        }]),
        notices: RefCell::new(vec![]),
    };

    let error = verify_target(&template, &executor, TargetCheck::Launch)
        .unwrap_err()
        .to_string();
    assert!(error.contains("Retry launch"));
    assert!(error.contains("dev@example.test"));
    assert!(error.contains("Podman 4.0.0"));
}

// Hard-won: 69e2f7a632ab: launch and move repeated slow remote container checks on multiple wizard pages
#[test]
fn launch_preflight_checks_only_reachability_for_ssh_container_targets() {
    struct Recording(RefCell<Vec<CommandSpec>>);
    impl CommandExecutor for Recording {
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
            self.0.borrow_mut().push(command.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: vec![],
                stderr: vec![],
            })
        }
    }
    let ssh = SshConnection {
        host: "example.test".into(),
        user: Some("dev".into()),
        identity_file: None,
        extra_args: vec![],
        os: Default::default(),
    };
    let container = ConfigContainer {
        gpus: None,
        shm_size: None,
        memory_hard_limit: None,
        build_cache: None,
        image: "ubuntu:24.04".into(),
        pull_policy: Default::default(),
        platform: None,
        cpus: None,
        memory: None,
        environment: Default::default(),
        workspace_storage: Default::default(),
    };
    for template in [
        TargetTemplate::SshPodman {
            ssh: ssh.clone(),
            container: container.clone(),
        },
        TargetTemplate::SshDocker { ssh, container },
    ] {
        let executor = Recording(RefCell::default());

        preflight_target(&template, &executor, TargetCheck::Launch).unwrap();

        let commands = executor.0.borrow();
        assert_eq!(commands.len(), 1, "{template:?}");
        assert_eq!(commands[0].purpose, "verify SSH connectivity");
        assert!(
            !commands[0]
                .args
                .iter()
                .any(|arg| arg.contains("podman") || arg.contains("docker")),
            "{:?}",
            commands[0].args
        );
    }
}

/// F-7: an executor that behaves like a host without Docker. Running the
/// program fails the way `std::process::Command` does when it is not on PATH.
struct NoDockerExecutor;

impl CommandExecutor for NoDockerExecutor {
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
        if command.program == "docker" {
            return Err(
                anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::NotFound)).context(
                    format!("run {} for {}", command.program, "check Docker daemon"),
                ),
            );
        }
        Ok(CommandOutput {
            status: 1,
            stdout: Vec::new(),
            stderr: b"engine stopped".to_vec(),
        })
    }
}

/// Launch finding R5-3: the session wizard said "local Docker is not ready.
/// Start Docker or fix the proble…" for an engine that is not installed. Its
/// check now leads with the words the launch options use.
///
/// Launch finding R6-3: the wizard's row then ended "…then Retry launch."
/// before anything was launched. The wizard's check now says what to do
/// without it; a launch that fails the same check still says it, next to the
/// failure dialog's Retry launch button.
// Hard-won: 028b83276375: missing Docker errors disagreed across launch surfaces and buried the cause
#[test]
fn the_wizard_says_docker_is_not_installed_in_the_launch_options_words() {
    let template = TargetTemplate::LocalDocker {
        container: mj_core::config::ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            build_cache: None,
            image: "example.invalid/dev:latest".into(),
            pull_policy: Default::default(),
            platform: None,
            cpus: None,
            memory: None,
            environment: Default::default(),
            workspace_storage: Default::default(),
        },
    };
    let controller = Controller {
        config: Config {
            targets: BTreeMap::from([("docker".to_owned(), template.clone())]),
            ..Config::default()
        },
        state: State::default(),
    };
    let before_launch = controller
        .check_target_readiness("docker", &NoDockerExecutor)
        .unwrap_err()
        .to_string();
    assert_eq!(
        before_launch,
        "Docker is not installed on this host. Install Docker or choose another target."
    );
    let launch = preflight_target(&template, &NoDockerExecutor, TargetCheck::Launch)
        .unwrap_err()
        .to_string();
    assert_eq!(
        launch,
        "Docker is not installed on this host. Install Docker or choose another target, then Retry launch."
    );
}

#[test]
fn deployment_capacity_targets_ignore_bare_session_churn() {
    use mj_core::state::{SessionState, TargetLocator};
    for local in [false, true] {
        for prefix in [".local/share/hel/workspaces", "/"] {
            let template = if local {
                TargetTemplate::LocalBare
            } else {
                TargetTemplate::SshBare {
                    ssh: SshConnection {
                        host: "builder".into(),
                        user: None,
                        identity_file: None,
                        extra_args: Vec::new(),
                        os: Default::default(),
                    },
                    permissions: mj_core::config::PermissionMode::Yolo,
                    workspace_prefix: prefix.into(),
                }
            };
            let mut controller = Controller {
                config: Config {
                    targets: BTreeMap::from([("bare".into(), template)]),
                    ..Config::default()
                },
                state: State::default(),
            };
            let session = |id: &str, workspace: &str| {
                let mut record = crate::database::test_session(id, "raw");
                record.target_template_id = "bare".into();
                record.state = SessionState::Running;
                record.project_directory = Some(workspace.into());
                record.target = Some(Box::new(if local {
                    TargetLocator::LocalBare {
                        worker_root: mj_core::config::DataLayout::current().worker_root(id),
                    }
                } else {
                    TargetLocator::SshBare {
                        host: "builder".into(),
                        workspace: workspace.into(),
                        worker_id: Some(id.into()),
                    }
                }));
                record
            };
            for id in ["s1", "s2", "external"] {
                controller
                    .state
                    .environment_owners
                    .insert(id.into(), id.into());
            }
            let baseline = controller.deployment_capacity_targets();
            let paths = [
                format!("{prefix}/nested/mount"),
                "/mnt/data/repo/.mj/clones/s1/".into(),
                "/mnt/data/repo/.mj/worktrees/s2".into(),
                " /mnt/other/project with whitespace ".into(),
            ];
            for (index, path) in paths.iter().enumerate() {
                let id = format!("session-{index}");
                controller
                    .state
                    .environment_owners
                    .insert(id.clone(), id.clone());
                controller
                    .state
                    .sessions
                    .insert(id.clone(), session(&id, path));
            }
            let active = controller.deployment_capacity_targets();
            assert_ne!(baseline, active);
            assert!(baseline[0].same_schedule_identity(&active[0]));
            for record in controller.state.sessions.values() {
                let storage = mj_core::targets::storage::session_storage_paths(
                    record.target.as_ref().unwrap(),
                    &record.id,
                    record.project_directory.as_deref(),
                );
                for path in storage.all() {
                    if local {
                        assert!(
                            active[0]
                                .local_storage_paths
                                .iter()
                                .any(|known| known == path),
                            "{path:?}"
                        );
                    } else {
                        assert!(
                            active[0].probes[0]
                                .args
                                .iter()
                                .any(|arg| arg.contains(path)),
                            "{path:?}"
                        );
                    }
                }
            }
            let records: Vec<_> = controller.state.sessions.values().cloned().collect();
            controller.state.sessions.clear();
            for record in records.into_iter().rev() {
                controller.state.sessions.insert(record.id.clone(), record);
            }
            assert_eq!(active, controller.deployment_capacity_targets());
            for id in controller
                .state
                .sessions
                .keys()
                .cloned()
                .collect::<Vec<_>>()
            {
                controller.state.sessions.get_mut(&id).unwrap().state = SessionState::Stopped;
            }
            assert_eq!(baseline, controller.deployment_capacity_targets());
            let mut changed = active[0].clone();
            let identity = changed.stable_identity.as_mut().unwrap();
            if local {
                identity.local_template_paths.push("/new/template".into());
            } else {
                identity.connections[0].2.push("/new/template".into());
            }
            assert!(!active[0].same_schedule_identity(&changed));
            if !local {
                let mut changed = active[0].clone();
                changed.stable_identity.as_mut().unwrap().connections[0].1 ^= true;
                assert!(!active[0].same_schedule_identity(&changed));
                let mut changed = active[0].clone();
                changed.stable_identity.as_mut().unwrap().connections[0]
                    .0
                    .destination = "other".into();
                assert!(!active[0].same_schedule_identity(&changed));
            }
            let mut fleet = active[0].clone();
            fleet.stable_identity = None;
            fleet.kind = targets::DeploymentCapacityKind::AwsFleet;
            let mut changed = fleet.clone();
            changed
                .probes
                .push(CommandSpec::new("new-instance", Vec::<String>::new()));
            assert!(!fleet.same_schedule_identity(&changed));
        }
    }
}

#[test]
fn backend_target_forwards_gpu_and_shm_settings() {
    let mut container = container_target("dev:1", Default::default());
    container.gpus = Some("0,2".into());
    container.shm_size = Some("16g".into());
    let target = backend_target(
        &TargetTemplate::LocalPodman { container },
        None,
        ContainerOverrides::default(),
    )
    .unwrap();
    let targets::TargetTemplate::LocalPodman(runtime) = target else {
        panic!("expected Podman target")
    };
    assert_eq!(runtime.gpus.as_deref(), Some("0,2"));
    assert_eq!(runtime.shm_size.as_deref(), Some("16g"));
}
