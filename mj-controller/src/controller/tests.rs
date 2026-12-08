use mj_core::targets::SshTrafficClass;
use std::path::Path;

use crate::targets::ProcessExecutor;
use mj_core::config::{
    Config, ContainerTemplate as ConfigContainer, HarnessKind, HarnessProfile, ProjectBundle,
    ProjectRepository, TargetTemplate,
};
use mj_core::path_completion::{CompletionHost, CompletionKind};
use mj_core::state::{State, TargetLocator};

use super::test_support::{IsolatedTest, test_name};
use super::*;

/// Persist the fixture records and read their bindings from the environment ledger.
fn save_fixture_state(controller: &mut Controller) {
    crate::database::save_state(&controller.state).unwrap();
    controller.state.environment_owners = crate::database::load_state().unwrap().environment_owners;
}

fn save_fixture_session(controller: &mut Controller, session: SessionRecord) {
    crate::database::save_session(&session).unwrap();
    let owner = crate::database::session_environment_owner(&session.id)
        .unwrap()
        .expect("saving a session binds it to an environment");
    controller
        .state
        .environment_owners
        .insert(session.id.clone(), owner);
    controller
        .state
        .sessions
        .insert(session.id.clone(), session);
}

/// One profile, one bundle with nothing checked out locally, and one
/// container target, which is all `register_session_with_resources` reads.
fn registration_config() -> Config {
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
        "podman".into(),
        TargetTemplate::LocalPodman {
            container: ConfigContainer {
                gpus: None,
                shm_size: None,
                memory_hard_limit: None,
                build_cache: None,
                image: "example.invalid/hel-test:latest".into(),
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

/// A controller whose only configuration is one target template.
fn completion_controller(target_id: &str, target: &str) -> Controller {
    let target: TargetTemplate = serde_json::from_str(target).unwrap();
    let mut config = Config::default();
    config.targets.insert(target_id.into(), target);
    Controller {
        config,
        state: State::default(),
    }
}

/// Answers a remote home probe and one completion listing, and records every
/// remote command it was asked to run.
struct CompletionExecutor {
    home: &'static str,
    listing: &'static str,
    seen: std::cell::RefCell<Vec<String>>,
}

impl CompletionExecutor {
    fn new(home: &'static str, listing: &'static str) -> Self {
        Self {
            home,
            listing,
            seen: std::cell::RefCell::new(Vec::new()),
        }
    }

    fn scripts(&self) -> Vec<String> {
        self.seen.borrow().clone()
    }
}

impl CommandExecutor for CompletionExecutor {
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
        assert_eq!(command.program, "ssh");
        let script = command.args.last().unwrap().clone();
        self.seen.borrow_mut().push(script.clone());
        let stdout = if script.contains("$HOME") {
            self.home.as_bytes().to_vec()
        } else {
            self.listing.as_bytes().to_vec()
        };
        Ok(targets::CommandOutput {
            status: 0,
            stdout,
            stderr: Vec::new(),
        })
    }
}

/// A host that must never be asked to run anything.
struct UnusedExecutor;

impl CommandExecutor for UnusedExecutor {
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
        panic!("a local completion ran {}", command.program);
    }
}

#[test]
fn remote_completion_preserves_home_shorthand_and_trailing_separator() {
    let controller = completion_controller(
        "remote",
        r#"{"kind":"ssh-podman","host":"builder-shorthand","image":"test"}"#,
    );
    let executor =
        CompletionExecutor::new("/remote", "/remote/cache/alpha/\n/remote/cache/alpine/\n");

    let completion = controller
        .complete_path(
            &CompletionHost::Target("remote".into()),
            "~/cache/",
            CompletionKind::Directories,
            &executor,
        )
        .unwrap();

    assert_eq!(completion.candidates, ["~/cache/alpha/", "~/cache/alpine/"]);
    assert_eq!(completion.insert.as_deref(), Some("~/cache/alp"));
    assert!(!completion.truncated);
    assert!(
        executor.scripts()[1].contains("'/remote/cache/'"),
        "{:?}",
        executor.scripts()
    );
}

#[test]
fn bare_ssh_target_completes_over_ssh() {
    let controller = completion_controller(
        "remote",
        r#"{"kind":"ssh-bare","host":"builder-bare","permissions":"guardian"}"#,
    );
    let executor = CompletionExecutor::new("/remote", "/srv/projects/\n");

    let completion = controller
        .complete_path(
            &CompletionHost::Target("remote".into()),
            "/srv/pr",
            CompletionKind::Directories,
            &executor,
        )
        .unwrap();

    assert_eq!(completion.candidates, ["/srv/projects/"]);
    let scripts = executor.scripts();
    assert_eq!(scripts.len(), 1, "an absolute path needs no home probe");
    assert!(scripts[0].contains("ls -d --"), "{scripts:?}");
}

#[test]
fn golden_path_completion() {
    let mut output = String::new();
    let directory = tempfile::tempdir().unwrap();
    std::fs::create_dir(directory.path().join("projects")).unwrap();
    let root = directory.path().to_string_lossy().into_owned();
    let prefix = format!("{root}/pro");

    for (label, target) in [
        ("local-bare", r#"{"kind":"local-bare"}"#),
        (
            "ec2",
            r#"{"kind":"aws-ec2","region":"us-east-1","launch_template":"lt-1","ssh_user":"ubuntu"}"#,
        ),
    ] {
        let controller = completion_controller("host", target);
        let completion = controller
            .complete_path(
                &CompletionHost::Target("host".into()),
                &prefix,
                CompletionKind::Directories,
                &UnusedExecutor,
            )
            .unwrap();
        // The root as it appears inside a JSON string, where a Windows `\` is
        // escaped.
        let escaped_root = serde_json::to_string(&root).unwrap();
        let response = serde_json::to_string_pretty(&completion)
            .unwrap()
            .replace(escaped_root.trim_matches('"'), "/fixture");
        output.push_str(&format!(
            "=== POST /api/v1/paths/complete: {label} (JSON) ===\n{response}\n\n"
        ));
    }
    output.pop();

    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "path-completion", &output);
}

#[test]
fn machine_host_completes_files_for_any_kind() {
    let machine: mj_core::config::Machine =
        serde_json::from_str(r#"{"kind":"ssh","host":"builder-machine"}"#).unwrap();
    let controller = Controller {
        config: Config::default(),
        state: State::default(),
    };
    let executor = CompletionExecutor::new("/remote", "/srv/keys/\n/srv/key.pub\n");

    let completion = controller
        .complete_path(
            &CompletionHost::Machine(Box::new(machine)),
            "/srv/key",
            CompletionKind::Any,
            &executor,
        )
        .unwrap();

    assert_eq!(completion.candidates, ["/srv/key.pub", "/srv/keys/"]);
    assert!(
        executor.scripts()[0].contains("ls -dp --"),
        "{:?}",
        executor.scripts()
    );
}

#[test]
fn remote_home_is_probed_once_per_host() {
    let controller = completion_controller(
        "remote",
        r#"{"kind":"ssh-bare","host":"builder-home-once","permissions":"guardian"}"#,
    );
    let executor = CompletionExecutor::new("/remote", "/remote/cache/alpha/\n");

    for _ in 0..2 {
        controller
            .complete_path(
                &CompletionHost::Target("remote".into()),
                "~/cache/",
                CompletionKind::Directories,
                &executor,
            )
            .unwrap();
    }

    let probes = executor
        .scripts()
        .iter()
        .filter(|script| script.contains("$HOME"))
        .count();
    assert_eq!(probes, 1, "{:?}", executor.scripts());
}

#[test]
fn more_than_fifty_matches_are_truncated() {
    let directory = tempfile::tempdir().unwrap();
    for index in 0..60 {
        std::fs::create_dir(directory.path().join(format!("project-{index:03}"))).unwrap();
    }
    let controller = completion_controller("host", r#"{"kind":"local-bare"}"#);

    let completion = controller
        .complete_path(
            &CompletionHost::Target("host".into()),
            &format!("{}/pro", directory.path().display()),
            CompletionKind::Directories,
            &UnusedExecutor,
        )
        .unwrap();

    assert_eq!(completion.candidates.len(), 50);
    assert!(completion.truncated);
    assert_eq!(
        completion.insert.as_deref(),
        Some(format!("{}/project-0", directory.path().display()).as_str())
    );
}

/// A directory whose first fifty names share a prefix the rest do not: this is
/// `/tmp` on a busy machine, where the dotfiles fill the shown list. Inserting
/// their prefix would narrow the field to those dotfiles and make every other
/// entry unreachable, so nothing shared is left to insert.
#[test]
fn the_shared_prefix_comes_from_every_match_not_from_the_shown_fifty() {
    let directory = tempfile::tempdir().unwrap();
    for index in 0..50 {
        std::fs::create_dir(directory.path().join(format!(".cache-{index:03}"))).unwrap();
    }
    for index in 0..10 {
        std::fs::create_dir(directory.path().join(format!("project-{index:03}"))).unwrap();
    }
    let controller = completion_controller("host", r#"{"kind":"local-bare"}"#);

    let completion = controller
        .complete_path(
            &CompletionHost::Target("host".into()),
            &format!("{}/", directory.path().display()),
            CompletionKind::Directories,
            &UnusedExecutor,
        )
        .unwrap();

    assert!(completion.truncated);
    assert_eq!(completion.candidates.len(), 50);
    assert!(
        completion
            .candidates
            .iter()
            .all(|candidate| candidate.contains("/.cache-")),
        "the shown list is the dotfiles: {:?}",
        completion.candidates
    );
    assert_eq!(
        completion.insert, None,
        "the sixty matches share only the directory the user already typed"
    );
}

#[test]
fn remote_path_resolution_uses_login_home_without_evaluating_suffix() {
    struct HomeExecutor {
        status: i32,
        home: &'static str,
    }
    impl CommandExecutor for HomeExecutor {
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
            assert_eq!(command.program, "ssh");
            let script = command.args.last().unwrap();
            assert!(!script.contains("touch"));
            assert!(script.contains("$HOME"));
            Ok(targets::CommandOutput {
                status: self.status,
                stdout: self.home.as_bytes().to_vec(),
                stderr: b"home lookup failed".to_vec(),
            })
        }
    }
    // A resolved home is cached per host, so each case names its own host.
    fn target(host: &str) -> TargetTemplate {
        serde_json::from_str(&format!(
            r#"{{"kind":"ssh-bare","host":"{host}","permissions":"guardian"}}"#
        ))
        .unwrap()
    }
    let path = Path::new("~/資料/$(touch nope)");
    assert_eq!(
        resolve_target_input_path(
            &target("builder-home-ok"),
            path,
            &HomeExecutor {
                status: 0,
                home: "/remote user"
            }
        )
        .unwrap(),
        Path::new("/remote user/資料/$(touch nope)")
    );
    assert!(
        resolve_target_input_path(
            &target("builder-home-failed"),
            path,
            &HomeExecutor {
                status: 1,
                home: "/remote"
            }
        )
        .unwrap_err()
        .to_string()
        .contains("home lookup failed")
    );
    assert!(
        resolve_target_input_path(
            &target("builder-home-empty"),
            path,
            &HomeExecutor {
                status: 0,
                home: ""
            }
        )
        .is_err()
    );
    assert!(
        resolve_target_input_path(
            &target("builder-home-relative"),
            path,
            &HomeExecutor {
                status: 0,
                home: "relative"
            }
        )
        .is_err()
    );
}

#[test]
fn bundle_creation_combines_sources_with_first_primary_and_stable_collisions() {
    let mut config = Config::default();
    let sources = vec!["example/app".into(), "other/app".into()];

    let bundle_id = create_bundle_from_sources_in_config(&mut config, &sources).unwrap();
    let bundle = &config.bundles[&bundle_id];
    assert_eq!(bundle_id, "app");
    assert_eq!(bundle.primary_repo, "app");
    assert_eq!(
        bundle
            .repositories
            .iter()
            .map(|repository| repository.id.as_str())
            .collect::<Vec<_>>(),
        ["app", "app-2"]
    );
    assert_eq!(
        bundle
            .repositories
            .iter()
            .map(|repository| repository.destination.to_string_lossy().into_owned())
            .collect::<Vec<_>>(),
        ["app".to_owned(), "app-2".to_owned()]
    );
    assert_eq!(
        bundle.repositories[0].github.as_deref(),
        Some("example/app")
    );
    assert_eq!(bundle.repositories[1].github.as_deref(), Some("other/app"));
}

#[test]
fn bundle_creation_combines_local_and_github_sources_and_rejects_local_aliases() {
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("app");
    let output = mj_core::subprocess::run_capturing_stdout(
        std::process::Command::new("git").arg("init").arg(&root),
    )
    .unwrap();
    assert!(output.status.success(), "{output:?}");
    let nested = root.join("nested");
    fs::create_dir(&nested).unwrap();
    let mut config = Config::default();
    let sources = vec![root.to_str().unwrap().into(), "example/shared".into()];
    let id = create_bundle_from_sources_in_config(&mut config, &sources).unwrap();
    let bundle = &config.bundles[&id];
    assert_eq!(
        bundle.primary().unwrap().local,
        Some(root.canonicalize().unwrap())
    );
    assert_eq!(
        bundle.repositories[1].github.as_deref(),
        Some("example/shared")
    );
    let before = config.clone();
    let aliases = vec![
        root.to_str().unwrap().into(),
        nested.to_str().unwrap().into(),
    ];
    let error = create_bundle_from_sources_in_config(&mut config, &aliases).unwrap_err();
    assert!(
        error.to_string().contains("duplicate repository source"),
        "{error:#}"
    );
    assert_eq!(config, before);
}

#[test]
fn directory_discovery_keeps_the_saved_transport_for_an_existing_identity() {
    let mut config = Config::default();
    let saved =
        create_quick_bundle_in_config(&mut config, "ssh://git@github.com/BrokkAi/hel.git").unwrap();
    let before = config.clone();
    let discovered = add_project_sources(
        &mut config,
        &["https://github.com/BrokkAi/hel.git".into()],
        true,
    )
    .unwrap();
    assert_eq!(discovered, saved);
    assert_eq!(config, before);
}

// Hard-won: 85ee0a63d: matching a network identity silently reused a different SSH login.
#[test]
fn project_selection_refuses_a_different_ssh_login_on_the_same_identity() {
    let mut config = Config::default();
    let saved = create_quick_bundle_in_config(&mut config, "alice@git.example:hel.git").unwrap();
    let before = config.clone();
    for discovered in [false, true] {
        let error =
            add_project_sources(&mut config, &["bob@git.example:hel.git".into()], discovered)
                .unwrap_err();
        let refusal = mj_core::refusal::Refusal::of(&error).unwrap();
        assert!(refusal.message().contains(&saved));
        assert!(refusal.message().contains("alice"));
        assert_eq!(config, before);
    }
}

#[test]
fn selecting_a_linked_checkout_reuses_identity_and_retains_its_push_settings() {
    let checkout = super::test_support::committed_repository();
    let worktree_parent = tempfile::tempdir().unwrap();
    let worktree = worktree_parent.path().join("linked");
    let git = |path: &Path, args: &[&str]| {
        let mut command = CommandSpec::new("git", args.iter().copied());
        command.cwd = Some(path.to_owned());
        let output = ProcessExecutor.execute(&command).unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    };
    git(
        checkout.path(),
        &["remote", "add", "origin", "https://github.com/acme/app.git"],
    );
    git(
        checkout.path(),
        &[
            "remote",
            "set-url",
            "--push",
            "origin",
            "git@github.com:main-owner/app.git",
        ],
    );
    git(
        checkout.path(),
        &[
            "worktree",
            "add",
            "-q",
            "-b",
            "feature",
            worktree.to_str().unwrap(),
        ],
    );
    git(
        checkout.path(),
        &["config", "extensions.worktreeConfig", "true"],
    );
    git(
        &worktree,
        &[
            "config",
            "--worktree",
            "remote.origin.pushurl",
            "git@github.com:feature-owner/app.git",
        ],
    );
    let mut config = Config::default();
    let main_id =
        create_quick_bundle_in_config(&mut config, checkout.path().to_str().unwrap()).unwrap();
    let linked_id =
        create_quick_bundle_in_config(&mut config, worktree.join("nested").to_str().unwrap())
            .unwrap();
    assert_eq!(linked_id, main_id);
    assert_eq!(config.bundles.len(), 1);
    let source = config.bundles[&linked_id].primary().unwrap();
    assert_eq!(
        source.local.as_deref(),
        Some(worktree.canonicalize().unwrap().as_path())
    );
    let resolved = mj_core::remote_git::resolve_repository(source, &ProcessExecutor).unwrap();
    assert_eq!(resolved.fetch_url, "https://github.com/acme/app.git");
    assert!(
        resolved
            .push_urls
            .contains(&"git@github.com:feature-owner/app.git".to_owned())
    );
}

#[test]
fn bundle_creation_rejects_duplicate_normalized_sources_atomically() {
    let mut config = Config::default();
    let before = config.clone();
    let sources = vec![
        "example/app".into(),
        "https://github.com/EXAMPLE/APP.git".into(),
    ];

    let error = create_bundle_from_sources_in_config(&mut config, &sources).unwrap_err();
    assert!(error.to_string().contains("duplicate repository source"));
    assert_eq!(config, before);
}

#[test]
fn bundle_creation_validates_every_source_before_mutating_config() {
    let mut config = Config::default();
    let before = config.clone();
    let invalid_directory = tempfile::tempdir().unwrap();
    let sources = vec![
        "example/app".into(),
        invalid_directory.path().to_string_lossy().into_owned(),
    ];

    let error = create_bundle_from_sources_in_config(&mut config, &sources).unwrap_err();
    assert!(error.to_string().contains("not a Git repository"));
    assert_eq!(config, before);
}

#[test]
fn bundle_creation_reuses_an_exact_source_set_and_rejects_obsolete_pins() {
    let mut config = Config::default();
    config.bundles.insert(
        "all".into(),
        ProjectBundle {
            primary_repo: "app".into(),
            repositories: vec![
                ProjectRepository {
                    id: "app".into(),
                    github: Some("example/app".into()),
                    local: None,
                    destination: "app".into(),
                    git_ref: None,
                    mbx_namespace: None,
                },
                ProjectRepository {
                    id: "shared".into(),
                    github: Some("example/shared".into()),
                    local: None,
                    destination: "shared".into(),
                    git_ref: None,
                    mbx_namespace: None,
                },
            ],
        },
    );

    let one_source = vec!["example/app".into()];
    let created = create_bundle_from_sources_in_config(&mut config, &one_source).unwrap();
    assert_eq!(created, "app");
    assert_eq!(config.bundles[&created].repositories.len(), 1);
    assert_eq!(
        create_bundle_from_sources_in_config(&mut config, &one_source).unwrap(),
        "app"
    );

    let exact_sources = vec!["example/app".into(), "example/shared".into()];
    assert_eq!(
        create_bundle_from_sources_in_config(&mut config, &exact_sources).unwrap(),
        "all"
    );
    assert_eq!(config.bundles.len(), 2);
    config.bundles.get_mut("all").unwrap().repositories[0].git_ref = Some("release".into());
    let before = config.clone();
    let error = create_bundle_from_sources_in_config(&mut config, &exact_sources).unwrap_err();
    assert!(format!("{error:#}").contains("git_ref is no longer supported"));
    assert_eq!(config, before);
}

const STALE_CONFIGURED_REPOSITORY_CHILD: &str = "MJ_TEST_STALE_CONFIGURED_REPOSITORY_CHILD";

// Hard-won: #1226: an unreadable local repository in another bundle aborted source lookup.
#[test]
fn bundle_creation_skips_unreadable_configured_repositories() {
    if std::env::var_os(STALE_CONFIGURED_REPOSITORY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "bundle_creation_skips_unreadable_configured_repositories",
        ))
        .env(STALE_CONFIGURED_REPOSITORY_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }

    let stale_local = tempfile::tempdir().unwrap();
    let mut config = Config::default();
    config.bundles.insert(
        "a-stale".into(),
        ProjectBundle {
            primary_repo: "stale".into(),
            repositories: vec![ProjectRepository {
                id: "stale".into(),
                github: None,
                local: Some(stale_local.path().to_owned()),
                destination: "stale".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    config.bundles.insert(
        "z-existing".into(),
        ProjectBundle {
            primary_repo: "existing".into(),
            repositories: vec![ProjectRepository {
                id: "existing".into(),
                github: Some("owner/existing".into()),
                local: None,
                destination: "existing".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );

    let reused =
        create_bundle_from_sources_in_config(&mut config, &["owner/existing".into()]).unwrap();
    assert_eq!(reused, "z-existing");

    let created =
        create_bundle_from_sources_in_config(&mut config, &["owner/new-project".into()]).unwrap();
    assert_eq!(created, "new-project");
    assert_eq!(
        config.bundles[&created]
            .primary()
            .unwrap()
            .github
            .as_deref(),
        Some("owner/new-project")
    );

    config.save().unwrap();
    let invalid_local = tempfile::tempdir().unwrap();
    let error = create_bundle_from_sources(&[invalid_local.path().to_string_lossy().into_owned()])
        .unwrap_err();
    assert!(
        matches!(&error, QuickBundleFailure::InvalidSource(_)),
        "{error}"
    );
    assert!(
        error.to_string().contains("not a Git repository"),
        "{error}"
    );
}

fn launch_options(additional_mounts: Vec<AdditionalMount>) -> SessionLaunchOptions {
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
        additional_mounts,
        resource_allocation: None,
        project_directory: None,
        session_title_override: None,
    }
}

#[test]
fn github_credentials_creation_default_is_resolved_once_and_children_can_opt_out() {
    const MARKER: &str = "MJ_TEST_GITHUB_CREDENTIALS_CHOICE";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "github_credentials_creation_default_is_resolved_once_and_children_can_opt_out",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let mut accepted = Vec::new();
    for (global_default, explicit, expected) in [
        (true, false, false),
        (true, true, true),
        (false, false, true),
    ] {
        controller.config.github.session_credentials = global_default;
        let mut options = launch_options(Vec::new());
        options.no_github_credentials = explicit;
        let id = controller
            .register_session_with_resources("codex", "project", "podman", "credentials", options)
            .unwrap();
        assert_eq!(
            controller.state.sessions[&id].no_github_credentials,
            expected
        );
        accepted.push((id, expected));
    }
    controller.config.github.session_credentials = true;
    controller.state = crate::database::load_state().unwrap();
    for (id, expected) in &accepted {
        assert_eq!(
            controller.state.sessions[id].no_github_credentials,
            *expected
        );
    }
    let parent_id = &accepted[0].0;
    let parent = controller.state.sessions.get_mut(parent_id).unwrap();
    parent.state = SessionState::Running;
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    parent.target = Some(Box::new(TargetLocator::LocalPodman {
        container_id: "credential-test-container".into(),
        workspace_storage: Default::default(),
        borrowed_from: None,
    }));
    crate::database::save_session(parent).unwrap();
    let child_id = controller
        .register_subagent(super::subagents::RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: true,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: parent_id.clone(),
            task_name: "without credentials".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            fast_mode: false,
            working_directory: PathBuf::new(),
            initial_prompt: "Inspect the source".into(),
            request_key: "credential-child".into(),
            report_root: None,
            category: "straightforward".into(),
        })
        .unwrap()
        .child_session_id;
    let restored = crate::database::load_state().unwrap();
    assert!(restored.sessions[&child_id].no_github_credentials);
    assert!(!restored.sessions[parent_id].no_github_credentials);
}

// Hard-won: f0f32ab19: an explicitly requested oracle was silently absent from the worker launch.
#[test]
fn registration_turns_unavailable_explicit_oracle_off_with_a_notice() {
    const MARKER: &str = "MJ_TEST_ORACLE_REGISTRATION_NOTICE";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_turns_unavailable_explicit_oracle_off_with_a_notice",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let implicit = controller
        .register_session_reporting_review(
            "codex",
            "project",
            "podman",
            "implicit no model",
            launch_options(Vec::new()),
        )
        .unwrap();
    assert!(implicit.oracle_notice.is_none());
    assert!(crate::database::load_state().unwrap().sessions[&implicit.id].oracle);
    assert_eq!(
        controller.state.last_oracle_choices.get(
            &mj_core::config::QuotaProvider::OpenAI
                .launch_preference_key()
                .unwrap()
        ),
        Some(&true)
    );
    let mut no_model = launch_options(Vec::new());
    no_model.oracle = Some(true);
    let registration = controller
        .register_session_reporting_review("codex", "project", "podman", "no model", no_model)
        .unwrap();
    assert!(
        registration
            .oracle_notice
            .unwrap()
            .contains("no oracle model is configured")
    );
    assert!(!crate::database::load_state().unwrap().sessions[&registration.id].oracle);
    controller.config.profiles.get_mut("codex").unwrap().kind = HarnessKind::Muse;
    let mut muse_oracle = launch_options(Vec::new());
    muse_oracle.provider_key = mj_core::config::QuotaProvider::Meta.launch_preference_key();
    muse_oracle.oracle = Some(true);
    muse_oracle.oracle_choice = Some(mj_core::config::SubagentChoice {
        model: "advisor".into(),
        effort: None,
    });
    let registration = controller
        .register_session_reporting_review("codex", "project", "podman", "muse oracle", muse_oracle)
        .unwrap();
    assert!(registration.oracle_notice.is_none());
    let stored = &crate::database::load_state().unwrap().sessions[&registration.id];
    assert!(stored.oracle);
    assert_eq!(stored.oracle_choice.as_ref().unwrap().model, "advisor");
}

#[test]
fn registration_allows_disabled_profile_but_rejects_retired_target() {
    const MARKER: &str = "MJ_TEST_DISABLED_PROFILE_REGISTRATION";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_allows_disabled_profile_but_rejects_retired_target",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut config = registration_config();
    config.profiles.get_mut("codex").unwrap().enabled = false;
    let mut controller = Controller {
        config,
        state: State::default(),
    };

    let id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "disabled",
            launch_options(Vec::new()),
        )
        .unwrap();
    assert!(controller.state.sessions.contains_key(&id));
    assert!(controller.config.enabled_profile("codex").is_none());
    controller.state.sessions.clear();
    controller.config.targets.insert("retired-ec2".into(), serde_json::from_value(serde_json::json!({
        "kind": "aws-ec2", "region": "us-east-1", "launch_template": "lt-old", "ssh_user": "ubuntu"
    })).unwrap());
    let error = controller
        .register_session_with_resources(
            "codex",
            "project",
            "retired-ec2",
            "retired",
            launch_options(Vec::new()),
        )
        .unwrap_err();
    assert!(
        error
            .to_string()
            .contains(mj_core::config::LEGACY_EC2_TARGET_NOTICE)
    );
    assert!(controller.state.sessions.is_empty());
}

#[test]
fn registration_rejects_a_base_it_cannot_honour() {
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };

    let mut options = launch_options(Vec::new());
    options.base = Some("   ".into());
    let error = controller
        .register_session_with_resources("codex", "project", "podman", "blank", options)
        .unwrap_err();
    assert!(error.to_string().contains("`base` must not be empty"));

    // Without a worktree there is nowhere to apply the base: the session runs
    // in the selected directory as it stands.
    let mut options = launch_options(Vec::new());
    options.base = Some("HEAD~1".into());
    options.create_managed_worktree = Some(false);
    let error = controller
        .register_session_with_resources("codex", "project", "podman", "no worktree", options)
        .unwrap_err();
    assert!(
        error
            .to_string()
            .contains("requires a managed worktree or a bundle session")
    );

    assert!(controller.state.sessions.is_empty());
}

#[test]
fn muse_registration_rejects_more_than_one_workspace_root_before_persisting() {
    let mut config = registration_config();
    config.profiles.get_mut("codex").unwrap().kind = HarnessKind::Muse;
    let second = config.bundles["project"].repositories[0].clone();
    config
        .bundles
        .get_mut("project")
        .unwrap()
        .repositories
        .push(mj_core::config::ProjectRepository {
            id: "second".into(),
            destination: "second".into(),
            ..second
        });
    let mut controller = Controller {
        config,
        state: State::default(),
    };

    let error = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "unsupported",
            launch_options(Vec::new()),
        )
        .unwrap_err();

    assert!(error.to_string().contains("one workspace root"));
    assert!(controller.state.sessions.is_empty());
}

#[test]
fn registration_rejects_a_start_commit_it_cannot_honour() {
    for case in ["short_sha", "bad_branch", "raw", "no_isolated_workspace"] {
        let mut controller = Controller {
            config: registration_config(),
            state: State::default(),
        };
        controller
            .config
            .targets
            .insert("local".into(), TargetTemplate::LocalBare);
        let mut options = launch_options(Vec::new());
        options.at = Some("a".repeat(40));
        options.branch = Some("town/run-123".into());
        let target = if case == "raw" { "local" } else { "podman" };
        let expected = match case {
            "short_sha" => {
                options.at = Some("abcdef0".into());
                "`at` must be a full nonzero commit object ID"
            }
            "bad_branch" => {
                options.branch = Some("HEAD".into());
                "`branch`"
            }
            "raw" => {
                options.project_directory = Some(PathBuf::from("/project"));
                "requires a bundle-backed session"
            }
            "no_isolated_workspace" => {
                options.create_managed_worktree = Some(false);
                "`at` requires an isolated workspace"
            }
            _ => unreachable!(),
        };
        let error = controller
            .register_session_with_resources("codex", "project", target, "exact", options)
            .unwrap_err();
        assert!(format!("{error:#}").contains(expected), "{case}: {error:#}");
        assert!(controller.state.sessions.is_empty());
    }
}

// Hard-won: d81795bc9: creation probed Git separately and forgot to record a
// plain local project, leaving a session whose bundle ID described nothing.
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
#[test]
fn registration_records_a_plain_local_directory_as_its_project() {
    const MARKER: &str = "MJ_TEST_PLAIN_PROJECT_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_records_a_plain_local_directory_as_its_project",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let workspace = tempfile::tempdir().unwrap();
    let expected = std::fs::canonicalize(workspace.path()).unwrap();
    let mut config = registration_config();
    config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    config.review.reviewers = vec![mj_core::config::SubagentChoice {
        model: "gpt-6-astra".into(),
        effort: None,
    }];
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    // A session that asked for review off already has it, so registration
    // reports no change for the caller to announce.
    let mut options = launch_options(Vec::new());
    options.project_directory = Some(workspace.path().to_owned());
    options.review = Some(mj_core::config::SessionReview::Off);
    let explicit = controller
        .register_session_reporting_review("codex", "project", "local", "plain", options)
        .unwrap();
    assert!(explicit.review_notice.is_none());

    let mut options = launch_options(Vec::new());
    options.project_directory = Some(workspace.path().to_owned());
    let registration = controller
        .register_session_reporting_review("codex", "project", "local", "plain", options)
        .unwrap();
    assert_eq!(
        registration.review_notice,
        Some(mj_core::review::settings::PLAIN_DIRECTORY_REVIEW_OFF)
    );
    let id = registration.id;

    let stored = &controller.state.sessions[&id];
    // The automatic rule is not stored as the user's choice.
    assert_eq!(stored.review, None);
    assert_eq!(stored.project_directory.as_deref(), Some(workspace.path()));
    assert!(stored.managed_worktree.is_none());
    let project = stored.project.as_ref().expect("plain project was recorded");
    assert!(project.primary_is_plain_directory());
    assert_eq!(
        project.bundle.repositories[0].local.as_deref(),
        Some(expected.as_path())
    );
    project.key().unwrap();
    controller.config.review.reviewers.clear();
    let mut options = launch_options(Vec::new());
    options.project_directory = Some(workspace.path().to_owned());
    options.review = Some(mj_core::config::SessionReview::Push { reviewers: None });
    let no_reviewers = controller
        .register_session_reporting_review("codex", "project", "local", "plain", options)
        .unwrap();
    assert_eq!(
        no_reviewers.review_notice,
        Some(mj_core::review::settings::NO_REVIEWERS_REVIEW_OFF)
    );
    assert_eq!(
        controller.state.sessions[&no_reviewers.id].review,
        Some(Box::new(mj_core::config::SessionReview::Push {
            reviewers: None
        }))
    );
    // The record is also a plain directory, so the launch rule keeps review
    // off for it however the global list changes.
    assert_eq!(
        controller
            .state
            .effective_review_config(&controller.config.review, &no_reviewers.id)
            .trigger(),
        mj_core::config::ReviewTrigger::Off
    );

    // The API shape `{"mode":"turn","reviewers":[]}` is an explicitly empty
    // list; it gets the same treatment even with a global list present.
    controller.config.review.reviewers = vec![mj_core::config::SubagentChoice {
        model: "gpt-6-astra".into(),
        effort: None,
    }];
    let mut options = launch_options(Vec::new());
    options.project_directory = Some(workspace.path().to_owned());
    options.review =
        Some(serde_json::from_str(r#"{"mode":"turn","reviewers":[]}"#).expect("API review shape"));
    let empty_list = controller
        .register_session_reporting_review("codex", "project", "local", "plain", options)
        .unwrap();
    assert_eq!(
        empty_list.review_notice,
        Some(mj_core::review::settings::NO_REVIEWERS_REVIEW_OFF)
    );
    assert_eq!(
        controller.state.sessions[&empty_list.id].review,
        Some(Box::new(
            serde_json::from_str(r#"{"mode":"turn","reviewers":[]}"#).unwrap()
        ))
    );
}

#[test]
fn registration_with_a_start_commit_stores_an_exact_checkout_of_the_primary_repository() {
    const MARKER: &str = "MJ_TEST_START_COMMIT_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_with_a_start_commit_stores_an_exact_checkout_of_the_primary_repository",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut config = registration_config();
    // A second repository that is not the primary one: `at` must not pick it.
    let bundle = config.bundles.get_mut("project").unwrap();
    let mut second = bundle.repositories[0].clone();
    second.id = "second".into();
    second.github = Some("owner/second".into());
    second.destination = PathBuf::from("second");
    bundle.repositories.insert(0, second);
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let at = "0123456789abcdef0123456789abcdef01234567";
    let id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "start commit",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                at: Some(at.to_uppercase()),
                branch: Some("town/run-1".into()),
                ..launch_options(Vec::new())
            },
        )
        .unwrap();
    let stored = crate::database::load_state().unwrap().sessions[&id].clone();
    assert_eq!(
        stored.checkout,
        Some(Box::new(mj_core::remote_git::ExactCheckout {
            repository_id: "project".into(),
            commit: at.into(),
            branch: Some("town/run-1".into()),
            no_later_history: false,
        }))
    );
    // The checkout owns the branch, and the base is left to default to `at`.
    assert_eq!((stored.launch_base, stored.launch_branch), (None, None));
    assert_eq!(
        controller.state.sessions[&id].start_selection(),
        mj_core::state::StartSelection {
            at: Some(at.into()),
            branch: Some("town/run-1".into()),
            base: Some(at.into()),
            no_later_history: false,
        }
    );

    let id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "start commit with base",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                at: Some(at.into()),
                base: Some("v1.0".into()),
                ..launch_options(Vec::new())
            },
        )
        .unwrap();
    let stored = &crate::database::load_state().unwrap().sessions[&id];
    assert_eq!(
        stored.start_selection(),
        mj_core::state::StartSelection {
            at: Some(at.into()),
            branch: None,
            base: Some("v1.0".into()),
            no_later_history: false,
        }
    );
}

#[test]
fn registration_without_later_history_records_a_cutoff_and_refuses_what_it_cannot_honor() {
    const MARKER: &str = "MJ_TEST_NO_LATER_HISTORY_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_without_later_history_records_a_cutoff_and_refuses_what_it_cannot_honor",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let at = "0123456789abcdef0123456789abcdef01234567";
    let base = "89abcdef0123456789abcdef0123456789abcdef";
    let mut register = |options: SessionLaunchOptions| {
        controller.register_session_with_resources(
            "codex",
            "project",
            "podman",
            "without later history",
            options,
        )
    };
    let refusal = |result: Result<String>, expected: &str| {
        let error = result.unwrap_err();
        assert!(format!("{error:#}").contains(expected), "{error:#}");
    };
    refusal(
        register(SessionLaunchOptions {
            oracle: None,
            oracle_choice: None,
            no_later_history: true,
            ..launch_options(Vec::new())
        }),
        "`no_later_history` requires `at`",
    );
    // A name would have to resolve against remote refs the workspace lacks.
    refusal(
        register(SessionLaunchOptions {
            oracle: None,
            oracle_choice: None,
            at: Some(at.into()),
            base: Some("origin/main".into()),
            no_later_history: true,
            ..launch_options(Vec::new())
        }),
        "`base` must be a full commit object ID",
    );

    let id = register(SessionLaunchOptions {
        oracle: None,
        oracle_choice: None,
        at: Some(at.to_uppercase()),
        base: Some(base.to_uppercase()),
        branch: Some("review/run-1".into()),
        no_later_history: true,
        ..launch_options(Vec::new())
    })
    .unwrap();
    let stored = crate::database::load_state().unwrap().sessions[&id].clone();
    assert_eq!(
        stored.checkout,
        Some(Box::new(mj_core::remote_git::ExactCheckout {
            repository_id: "project".into(),
            commit: at.into(),
            branch: Some("review/run-1".into()),
            no_later_history: true,
        }))
    );
    assert_eq!(stored.launch_base.as_deref(), Some(base));
    assert!(stored.start_selection().no_later_history);
    assert_eq!(
        super::backend::session_history_cutoff(&stored).unwrap(),
        Some(crate::targets::HistoryCutoff {
            head: at.into(),
            base: Some(base.into()),
        })
    );

    // Any other repository in the bundle would start with its whole history.
    let bundle = controller.config.bundles.get_mut("project").unwrap();
    let mut second = bundle.repositories[0].clone();
    second.id = "second".into();
    second.github = Some("owner/second".into());
    second.destination = PathBuf::from("second");
    bundle.repositories.push(second);
    let error = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "without later history",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                at: Some(at.into()),
                no_later_history: true,
                ..launch_options(Vec::new())
            },
        )
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("single-repository bundle"),
        "{error:#}"
    );
}

/// MJ_DATA_DIR is process-global, so every test that reaches the
/// controller database runs in an exact child with its own data directory.
/// An executor that fails the test if anything is run: a refused operation
/// must say so before it probes or changes the target.
struct NothingMayRun;

impl CommandExecutor for NothingMayRun {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        false
    }

    fn execute_without_deadline(
        &self,
        command: &CommandSpec,
    ) -> Result<mj_core::targets::CommandOutput> {
        self.execute(command)
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &CommandSpec,
        _input: &mut (dyn std::io::Read + Send),
    ) -> Result<mj_core::targets::CommandOutput> {
        self.execute(command)
    }

    fn execute(&self, command: &CommandSpec) -> Result<mj_core::targets::CommandOutput> {
        panic!("a refused operation ran {}", command.purpose)
    }
}

fn windows_target_config() -> Config {
    let mut config = registration_config();
    config.targets.insert(
        "winbox".into(),
        TargetTemplate::SshBare {
            ssh: mj_core::config::SshConnection {
                host: "win.test".into(),
                user: None,
                identity_file: None,
                extra_args: Vec::new(),
                os: mj_core::config::SshHostOs::Windows,
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: ".local/share/hel/workspaces".into(),
        },
    );
    config
}

#[tokio::test]
async fn checkpoint_suspend_resume_and_move_are_refused_for_a_windows_target_before_anything_runs()
{
    let config = windows_target_config();
    let windows_id = "11111111111111111111111111111111";
    let posix_id = "22222222222222222222222222222222";
    let mut state = State::default();
    for (id, target) in [(windows_id, "winbox"), (posix_id, "podman")] {
        let mut session = crate::database::test_fixtures::checkpoint_test_session(id);
        session.target_template_id = target.into();
        session.target_runtime = Some(
            mj_core::state::TargetRuntimeSettings::from(&config.targets[target].clone()).into(),
        );
        state.sessions.insert(id.to_owned(), session);
    }
    let mut controller = Controller { config, state };
    let refused = |result: Result<()>, operation: &str| {
        let error = result.unwrap_err().to_string();
        assert!(
            error.ends_with(&format!(
                "{operation} is not yet supported on Windows targets"
            )),
            "{operation}: {error}"
        );
    };
    // The session runs on a Windows host.
    refused(
        controller
            .suspend_preflight(windows_id, true, false, false, &NothingMayRun)
            .map(drop),
        "checkpoint and suspend",
    );
    refused(
        controller
            .resume_session_controlled(
                windows_id,
                "codex",
                "podman",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &NothingMayRun,
            )
            .await
            .map(drop),
        "resume",
    );
    // The destination of a resume or Move is one.
    refused(
        controller
            .resume_session_controlled(
                posix_id,
                "codex",
                "winbox",
                SessionResumeOptions {
                    additional_mounts: None,
                    resource_allocation: None,
                    discard_queue: false,
                },
                &NothingMayRun,
            )
            .await
            .map(drop),
        "resume",
    );
    refused(
        controller.ensure_supported_on_windows_target(posix_id, Some("winbox"), "move"),
        "move",
    );
    assert!(
        controller
            .ensure_supported_on_windows_target(posix_id, Some("podman"), "move")
            .is_ok()
    );
}

#[test]
fn a_managed_clone_on_a_windows_target_is_refused_when_the_session_is_registered() {
    const MARKER: &str = "MJ_TEST_WINDOWS_MANAGED_CLONE";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "a_managed_clone_on_a_windows_target_is_refused_when_the_session_is_registered",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: windows_target_config(),
        state: State::default(),
    };
    let error = controller
        .register_session_with_resources(
            "codex",
            "",
            "winbox",
            "windows session",
            SessionLaunchOptions {
                create_managed_worktree: Some(true),
                project_directory: Some(PathBuf::from(r"C:\Users\dev\repo")),
                ..launch_options(Vec::new())
            },
        )
        .unwrap_err()
        .to_string();
    assert!(error.contains("#1791"), "{error}");
    // `branch` and `base` pick a starting revision only a managed clone has.
    for (branch, base) in [(Some("topic"), None), (None, Some("main"))] {
        let error = controller
            .register_session_with_resources(
                "codex",
                "",
                "winbox",
                "windows session",
                SessionLaunchOptions {
                    branch: branch.map(str::to_owned),
                    base: base.map(str::to_owned),
                    project_directory: Some(PathBuf::from(r"C:\Users\dev\repo")),
                    ..launch_options(Vec::new())
                },
            )
            .unwrap_err()
            .to_string();
        assert!(
            error.contains("cannot choose its starting revision"),
            "{branch:?} {base:?}: {error}"
        );
    }
    assert!(controller.state.sessions.is_empty());
}

// A harness whose launcher needs a POSIX shell is refused before any session
// record exists, not when the worker would start.
#[test]
fn a_harness_with_no_windows_launch_is_refused_when_the_session_is_registered() {
    const MARKER: &str = "MJ_TEST_WINDOWS_HARNESS";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "a_harness_with_no_windows_launch_is_refused_when_the_session_is_registered",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut config = windows_target_config();
    for (id, kind) in [
        ("opencode", HarnessKind::OpenCode),
        ("dsh", HarnessKind::Dsh),
        ("antigravity", HarnessKind::Antigravity),
    ] {
        config.profiles.insert(
            id.into(),
            mj_core::config::HarnessProfile::new(kind, PathBuf::from("/home/dev/.harness")),
        );
    }
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    for id in ["opencode", "dsh", "antigravity"] {
        let error = controller
            .register_session_with_resources(
                id,
                "",
                "winbox",
                "windows session",
                SessionLaunchOptions {
                    project_directory: Some(PathBuf::from(r"C:\Users\dev\repo")),
                    ..launch_options(Vec::new())
                },
            )
            .unwrap_err()
            .to_string();
        assert!(
            error.contains("not yet supported on Windows targets"),
            "{id}: {error}"
        );
    }
    assert!(controller.state.sessions.is_empty());
}

fn run_registration_child(marker: &str, test: &str, data_directory: &Path) {
    IsolatedTest::new(format!("controller::tests::{test}"))
        .env(marker, "1")
        .env("MJ_DATA_DIR", data_directory)
        .env("MJ_CONFIG_DIR", data_directory)
        .run();
}

#[test]
fn registration_saves_the_initial_task_before_provisioning() {
    const MARKER: &str = "MJ_TEST_INITIAL_TASK_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_saves_the_initial_task_before_provisioning",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let prompt = format!(
        "Initial task\n{}\n\tPreserve indentation and λ",
        "x".repeat(70_000)
    );
    let mut options = launch_options(Vec::new());
    options.initial_prompt = Some(prompt.clone());
    let id = controller
        .register_session_with_resources("codex", "project", "podman", "fresh task", options)
        .unwrap();
    let saved = crate::database::load_state().unwrap();
    assert_eq!(saved.sessions[&id].draft_input, prompt);
    assert_eq!(saved.sessions[&id].state, SessionState::Provisioning);
    crate::database::test_fixtures::seed_session_draft_input(&id, "a newer draft").unwrap();
    crate::database::clear_session_draft_input_if_matches(&id, &prompt).unwrap();
    assert_eq!(
        crate::database::load_state().unwrap().sessions[&id].draft_input,
        "a newer draft"
    );
    crate::database::clear_session_draft_input_if_matches(&id, "a newer draft").unwrap();
    assert!(
        crate::database::load_state().unwrap().sessions[&id]
            .draft_input
            .is_empty()
    );
}

const UNPERSISTABLE_SESSION_CHILD: &str = "MJ_TEST_UNPERSISTABLE_SESSION_CHILD";

#[test]
fn removing_a_saved_project_keeps_accepted_session_definitions() {
    const CHILD: &str = "MJ_TEST_MISSING_BUNDLE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            CHILD,
            "removing_a_saved_project_keeps_accepted_session_definitions",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let bundle = controller.config.bundles["project"].clone();
    controller
        .config
        .bundles
        .insert("other".into(), bundle.clone());
    controller.config.save().unwrap();
    let affected = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "affected",
            launch_options(Vec::new()),
        )
        .unwrap();
    let healthy = controller
        .register_session_with_resources(
            "codex",
            "other",
            "podman",
            "healthy",
            launch_options(Vec::new()),
        )
        .unwrap();
    controller.config.bundles.remove("project");
    controller.config.save().unwrap();
    let loaded = Controller::load().unwrap();
    assert_eq!(loaded.state.sessions.len(), 2);
    assert!(
        loaded.state.sessions[&healthy]
            .configuration_issue(&loaded.config)
            .is_none()
    );
    let issue = loaded.reconnect_command(&affected).unwrap_err().to_string();
    assert!(issue.contains("session has no target"), "{issue}");
    assert!(
        loaded.state.sessions[&affected]
            .configuration_issue(&loaded.config)
            .is_none()
    );
    assert_eq!(
        loaded.state.sessions[&affected]
            .project
            .as_ref()
            .unwrap()
            .bundle,
        bundle
    );
    // Loading must not turn a configuration problem into a persisted lifecycle failure.
    assert_eq!(
        loaded.state.sessions[&affected],
        controller.state.sessions[&affected]
    );
    Config::update(|config| {
        config.bundles.insert("project".into(), bundle);
        Ok(())
    })
    .unwrap();
    let repaired = Controller::load().unwrap();
    assert!(
        repaired.state.sessions[&affected]
            .configuration_issue(&repaired.config)
            .is_none()
    );
}

const CONFIG_ID_RENAME_CHILD: &str = "MJ_TEST_CONFIG_ID_RENAME_CHILD";

#[test]
fn configuration_id_rename_rewrites_durable_session_references() {
    use mj_core::subagent::SubagentPolicy;

    if std::env::var_os(CONFIG_ID_RENAME_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            CONFIG_ID_RENAME_CHILD,
            "configuration_id_rename_rewrites_durable_session_references",
            directory.path(),
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    controller.config.save().unwrap();
    controller
        .state
        .last_oracle_choices
        .insert("codex".into(), false);
    let mut options = launch_options(Vec::new());
    options.oracle_choice = Some(mj_core::config::SubagentChoice {
        model: "advisor".into(),
        effort: None,
    });
    let session_id = controller
        .register_session_with_resources("codex", "project", "podman", "rename references", options)
        .unwrap();
    let key = mj_core::config::QuotaProvider::OpenAI
        .launch_preference_key()
        .unwrap();
    assert!(controller.state.sessions[&session_id].oracle);
    assert_eq!(
        controller
            .state
            .remembered_oracle_choice_for("codex", Some(&key)),
        Some(true)
    );

    controller
        .rename_profile_id("codex", "codex-renamed")
        .unwrap();
    let state = crate::database::load_state().unwrap();
    assert_eq!(state.last_oracle_choices.get(&key), Some(&true));
    assert_eq!(
        state.last_subagent_policies.get(&key),
        Some(&SubagentPolicy::Native)
    );
    assert!(!state.last_oracle_choices.contains_key("codex-renamed"));
    assert!(
        !controller
            .state
            .last_subagent_policies
            .contains_key("codex")
    );
    // Hard-won: #1370: a runtime switched off came back on under its new name.
    let (_, ()) = Config::update(|config| {
        config.disabled_targets.insert("podman".into());
        Ok(())
    })
    .unwrap();
    controller
        .rename_target_id("podman", "podman-renamed")
        .unwrap();

    let loaded = Controller::load().unwrap();
    let session = &loaded.state.sessions[&session_id];
    assert_eq!(session.last_profile, "codex-renamed");
    assert_eq!(session.target_template_id, "podman-renamed");
    assert!(loaded.config.profiles.contains_key("codex-renamed"));
    assert!(loaded.config.targets.contains_key("podman-renamed"));
    assert!(loaded.config.enabled_target("podman-renamed").is_none());
    assert!(!config_rename_journal_path().exists());
}

const BUILT_IN_TARGET_RENAME_RECOVERY_CHILD: &str = "MJ_TEST_BUILT_IN_TARGET_RENAME_RECOVERY_CHILD";

// Hard-won: f161f18e76a0: recovering a rename of built-in localhost refused to start the daemon.
#[test]
fn rename_recovery_finishes_after_a_built_in_target_was_renamed_away() {
    if std::env::var_os(BUILT_IN_TARGET_RENAME_RECOVERY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            BUILT_IN_TARGET_RENAME_RECOVERY_CHILD,
            "rename_recovery_finishes_after_a_built_in_target_was_renamed_away",
            directory.path(),
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    // The crash landed after the config replacement: the file already holds
    // the new id and no longer holds `localhost`, which the standard local
    // targets would otherwise supply again.
    let mut config = registration_config();
    config
        .targets
        .insert("local-renamed".into(), TargetTemplate::LocalBare);
    config.save().unwrap();
    write_config_rename_journal(&ConfigRenameJournal {
        kind: ConfigRenameKind::Target,
        old_id: "localhost".into(),
        new_id: "local-renamed".into(),
    })
    .unwrap();

    assert!(Controller::recover_config_id_rename().unwrap());

    let loaded = Config::load().unwrap();
    assert_eq!(
        loaded.targets.get("local-renamed"),
        Some(&TargetTemplate::LocalBare)
    );
    assert!(!config_rename_journal_path().exists());
}

// Hard-won: 91163d55803f: a failed session write left an unpersisted phantom in the live controller.
#[test]
fn a_session_the_database_rejects_is_never_left_in_memory() {
    if std::env::var_os(UNPERSISTABLE_SESSION_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            UNPERSISTABLE_SESSION_CHILD,
            "a_session_the_database_rejects_is_never_left_in_memory",
            directory.path(),
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    // The store has to be healthy enough to open before it can reject a
    // write: this test is about a write the database refuses, not about a
    // store that cannot be opened at all, which now fails earlier and
    // louder when the writer is installed. The first registration builds
    // the schema the second one then loses.
    controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "first",
            launch_options(Vec::new()),
        )
        .expect("a healthy store registers a session");
    rusqlite::Connection::open(crate::database::database_path())
        .unwrap()
        .execute_batch("DROP TABLE sessions")
        .unwrap();

    let error = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "unpersistable",
            launch_options(Vec::new()),
        )
        .expect_err("a store that rejects the write cannot register a session");
    assert!(
        format!("{error:#}").contains("sessions"),
        "unexpected error: {error:#}"
    );
    assert_eq!(
        controller.state.sessions.len(),
        1,
        "a session the database never accepted stayed in controller memory"
    );
    assert!(
        controller
            .state
            .sessions
            .values()
            .all(|session| session.title != "unpersistable"),
        "the rejected session is the one that stayed"
    );
}

const MOUNT_HISTORY_FAILURE_CHILD: &str = "MJ_TEST_MOUNT_HISTORY_FAILURE_CHILD";

const CONTAINER_SIZE_HISTORY_CHILD: &str = "MJ_TEST_CONTAINER_SIZE_HISTORY_CHILD";

const CONTAINER_MOUNT_SOURCE_CHILD: &str = "MJ_TEST_CONTAINER_MOUNT_SOURCE_CHILD";

/// Launch finding J-24: Container settings accepted a mount whose host
/// directory did not exist, and Docker then created it, owned by root, when
/// the container was recreated. A new attached directory is checked where the
/// container will read it when the settings are saved, and the refusal names
/// the path.
// Hard-won: 768b3599aa7d: Docker created a missing bind source as a root-owned host directory.
#[test]
fn container_settings_refuse_a_new_mount_whose_source_does_not_exist() {
    if std::env::var_os(CONTAINER_MOUNT_SOURCE_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            CONTAINER_MOUNT_SOURCE_CHILD,
            "container_settings_refuse_a_new_mount_whose_source_does_not_exist",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "mounts",
            launch_options(Vec::new()),
        )
        .unwrap();
    let mount = |source: &Path| targets::AdditionalMount {
        source: source.to_path_buf(),
        destination: "/mnt/extra".into(),
        access: targets::MountAccess::Ro,
    };
    let scratch = tempfile::tempdir().unwrap();
    let missing = scratch.path().join("nonexistent-r3");

    let error = controller
        .update_session_container_settings(
            &id,
            None,
            vec![mount(&missing)],
            Some(Vec::new()),
            &ProcessExecutor,
        )
        .unwrap_err();
    assert!(
        format!("{error:#}").contains(&missing.display().to_string()),
        "{error:#}"
    );
    assert!(controller.state.sessions[&id].additional_mounts.is_empty());
    assert!(
        crate::database::load_state().unwrap().sessions[&id]
            .additional_mounts
            .is_empty()
    );
    assert!(!missing.exists(), "the check must not create the directory");

    let present = scratch.path().join("present");
    std::fs::create_dir(&present).unwrap();
    controller
        .update_session_container_settings(
            &id,
            None,
            vec![mount(&present)],
            Some(Vec::new()),
            &ProcessExecutor,
        )
        .unwrap();
    // A directory already attached is not checked again, so a size change
    // still saves after it has gone away; the check is for what is added.
    std::fs::remove_dir(&present).unwrap();
    controller
        .update_session_container_settings(
            &id,
            Some(SessionResourceAllocation::Container {
                cpus: 2,
                memory_bytes: 4 << 30,
            }),
            vec![mount(&present)],
            Some(Vec::new()),
            &ProcessExecutor,
        )
        .unwrap();
}

#[test]
fn registration_remembers_launch_size_but_session_overrides_do_not_replace_it() {
    if std::env::var_os(CONTAINER_SIZE_HISTORY_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            CONTAINER_SIZE_HISTORY_CHILD,
            "registration_remembers_launch_size_but_session_overrides_do_not_replace_it",
            directory.path(),
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let mut options = launch_options(Vec::new());
    options.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 12,
        memory_bytes: 48 * 1024 * 1024 * 1024,
    });
    // Provisioning uses the same allocation registration remembers for the host.
    let id = controller
        .register_session_with_resources("codex", "project", "podman", "sized", options)
        .unwrap();
    let record = &controller.state.sessions[&id];
    let targets::TargetTemplate::LocalPodman(container) = backend::backend_target(
        &controller.config.targets["podman"],
        record.resource_allocation.as_ref(),
        backend::ContainerOverrides::for_session(record),
    )
    .unwrap() else {
        panic!("a podman target");
    };
    assert!(container.extra_run_args.contains(&"--cpus=12".to_owned()));
    assert!(
        container
            .extra_run_args
            .contains(&format!("--memory={}", 48_u64 << 30))
    );
    let expected = HostContainerSize {
        cpus: 12,
        memory_bytes: 48 * 1024 * 1024 * 1024,
    };
    assert_eq!(controller.state.container_sizes["local"], expected);
    assert_eq!(
        crate::database::load_state().unwrap().container_sizes["local"],
        expected
    );

    controller
        .update_session_container_settings(
            &id,
            Some(SessionResourceAllocation::Container {
                cpus: 2,
                memory_bytes: 4 << 30,
            }),
            Vec::new(),
            Some(Vec::new()),
            &ProcessExecutor,
        )
        .unwrap();
    assert_eq!(
        crate::database::load_state().unwrap().container_sizes["local"],
        expected
    );
}

// Hard-won: 91163d55803f: a failed mount-history write incorrectly failed an otherwise persisted session.
#[test]
fn a_failed_mount_history_write_does_not_fail_the_registered_session() {
    if std::env::var_os(MOUNT_HISTORY_FAILURE_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MOUNT_HISTORY_FAILURE_CHILD,
            "a_failed_mount_history_write_does_not_fail_the_registered_session",
            directory.path(),
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    // The first registration builds the schema this test then breaks.
    controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "first",
            launch_options(Vec::new()),
        )
        .expect("a healthy store registers a session");
    let database = crate::database::database_path();
    rusqlite::Connection::open(&database)
        .unwrap()
        .execute_batch("DROP TABLE mount_history")
        .unwrap();

    let id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "attached",
            launch_options(vec![AdditionalMount {
                source: PathBuf::from("/host/models"),
                destination: PathBuf::from("/mnt/models"),
                access: crate::targets::MountAccess::Cow,
            }]),
        )
        .expect("a suggestion list that cannot be written must not fail a registration");

    let stored: i64 = rusqlite::Connection::open(&database)
        .unwrap()
        .query_row(
            "SELECT count(*) FROM sessions WHERE session_id = ?1",
            [&id],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(stored, 1, "the registered session was not committed");
    assert!(
        controller.state.mount_history.is_empty(),
        "controller memory remembered mount sources the database never stored"
    );
}

#[test]
fn controller_store_lock_excludes_a_second_process_owner() {
    let directory = tempfile::tempdir().unwrap();
    let first = ControllerStoreGuard::acquire_at(directory.path()).unwrap();
    run_controller_lock_probe(directory.path(), true);
    drop(first);
    run_controller_lock_probe(directory.path(), false);
}

#[test]
fn controller_lock_is_free_does_not_create_or_validate_identity() {
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("absent");
    assert!(ControllerStoreGuard::lock_is_free_at(&root).unwrap());
    assert!(!root.exists());

    std::fs::create_dir(&root).unwrap();
    let layout = mj_core::config::DataLayout::at(&root);
    std::fs::write(layout.instance_identity(), b"invalid identity").unwrap();
    let file = std::fs::File::create(layout.controller_lock()).unwrap();
    assert!(ControllerStoreGuard::lock_is_free_at(&root).unwrap());
    file.try_lock().unwrap();
    assert!(!ControllerStoreGuard::lock_is_free_at(&root).unwrap());
    file.unlock().unwrap();
    assert!(ControllerStoreGuard::lock_is_free_at(&root).unwrap());
    assert_eq!(
        std::fs::read(layout.instance_identity()).unwrap(),
        b"invalid identity"
    );
}

// A corrupt or unreadable ownership identity must stop the controller from
// starting. Replacing it would orphan every worker stamped with the old value.
#[test]
fn controller_store_guard_fails_closed_on_a_corrupt_instance_identity() {
    let directory = tempfile::tempdir().unwrap();
    let identity =
        mj_core::config::DataLayout::at(directory.path().to_path_buf()).instance_identity();
    for corrupt in [&b"../escape"[..], b"", b"two words", &[0xff, 0xfe]] {
        std::fs::write(&identity, corrupt).unwrap();
        let error = ControllerStoreGuard::acquire_at(directory.path())
            .expect_err("a corrupt identity must fail the acquisition");
        assert!(
            format!("{error:#}").contains(&identity.display().to_string()),
            "the error must name the file: {error:#}"
        );
        assert_eq!(std::fs::read(&identity).unwrap(), corrupt, "left untouched");
    }
    // A directory where the file belongs is unreadable, not absent.
    std::fs::remove_file(&identity).unwrap();
    std::fs::create_dir(&identity).unwrap();
    let error = ControllerStoreGuard::acquire_at(directory.path()).unwrap_err();
    assert!(
        format!("{error:#}").contains("instance-identity"),
        "{error:#}"
    );
}

// The data store holds every session record; it must not be traversable by
// other local users (#1409).
#[cfg(unix)]
#[test]
fn a_new_controller_data_directory_is_owner_only() {
    use std::os::unix::fs::PermissionsExt;

    let parent = tempfile::tempdir().unwrap();
    let directory = parent.path().join("store");
    let _guard = ControllerStoreGuard::acquire_at(&directory).unwrap();
    let mode = std::fs::metadata(&directory).unwrap().permissions().mode();
    assert_eq!(mode & 0o777, 0o700);
}
fn run_controller_lock_probe(directory: &Path, expect_locked: bool) {
    IsolatedTest::new("controller::tests::controller_store_lock_subprocess_probe")
        .env("MJ_CONTROLLER_LOCK_PROBE", directory)
        .env(
            "MJ_CONTROLLER_LOCK_EXPECTED",
            if expect_locked { "locked" } else { "available" },
        )
        .run();
}
#[test]
fn controller_store_lock_subprocess_probe() {
    let Some(directory) = std::env::var_os("MJ_CONTROLLER_LOCK_PROBE") else {
        return;
    };
    let expected = std::env::var("MJ_CONTROLLER_LOCK_EXPECTED").unwrap();
    let acquired = ControllerStoreGuard::acquire_at(Path::new(&directory));
    match expected.as_str() {
        "locked" => {
            let error = acquired.expect_err("a second process acquired the controller store");
            assert!(error.to_string().contains("another Mjolnir controller"));
        }
        "available" => {
            acquired.expect("released controller store stayed locked");
        }
        value => panic!("unexpected lock probe expectation {value:?}"),
    }
}
/// A relaunch rewrites `launch.json`. It must carry the session's delegation
/// choice, or the new worker never serves the sub-agent socket (#1067).
// Hard-won: 7f8ae32394f7: a relaunched worker lost sub-agent socket settings and refused child requests.
#[test]
fn a_relaunch_config_keeps_the_sessions_subagent_tools() {
    const MARKER: &str = "MJ_TEST_RELAUNCH_SUBAGENT_TOOLS_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "a_relaunch_config_keeps_the_sessions_subagent_tools",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    let mut options = launch_options(Vec::new());
    options.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    let id = controller
        .register_session_with_resources("codex", "project", "podman", "delegating", options)
        .unwrap();
    let backend = crate::targets::TargetLocator::LocalPodman {
        borrowed_from: None,
        container_id: crate::targets::resource_name(&id).unwrap(),
        workspace_storage: Default::default(),
    };

    let relaunch = controller
        .current_worker_launch_config(&id, &backend)
        .unwrap();

    assert!(relaunch.subagents.uses_mjolnir());
}

/// R10-4: the Mjolnir sub-agents of an isolated session were given a project
/// memory keyed by their parent's clone (`<project>/.mj/clones/<parent>`),
/// not by the project, so their first prompt carried an empty memory index
/// while the parent had the project's memory. A child must read the memory
/// its parent reads, and its writes must reconcile into the same canonical
/// store.
// Hard-won: 1023368e708e: isolated-session children received an empty project-memory index.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_subagent_of_an_isolated_session_shares_its_parents_project_memory() {
    const MARKER: &str = "MJ_TEST_SUBAGENT_PROJECT_MEMORY_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "a_subagent_of_an_isolated_session_shares_its_parents_project_memory",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let project = tempfile::tempdir().unwrap();
    let mut config = registration_config();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let parent_id = "0123456789abcdef0123456789abcdef";
    let clone = project.path().join(".mj/clones").join(parent_id);
    std::fs::create_dir_all(&clone).unwrap();
    let mut parent = super::test_support::checkpoint_test_session(parent_id);
    parent.target_template_id = "localhost".into();
    parent.project_directory = Some(clone.clone());
    parent.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        source_project_directory: project.path().to_path_buf(),
        source_repository: project.path().to_path_buf(),
        worktree_root: clone.clone(),
        branch: "master".into(),
        target: mj_core::state::ManagedWorktreeTarget::Local,
        base_commit: None,
    }));
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    let parent_root = mj_core::config::DataLayout::current().worker_root(parent_id);
    parent.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: parent_root.clone(),
    }));
    controller
        .state
        .sessions
        .insert(parent_id.to_owned(), parent);
    save_fixture_state(&mut controller);

    let child = controller
        .register_subagent(super::subagents::RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: parent_id.to_owned(),
            task_name: "Review calc.py".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            fast_mode: false,
            working_directory: PathBuf::new(),
            initial_prompt: "Review calc.py".into(),
            request_key: "review-calc".into(),
            report_root: Some("/reports".into()),
            category: "straightforward".into(),
        })
        .unwrap();
    let child_id = child.child_session_id.clone();
    let group_id = child.startup_group_id();
    let initial = crate::database::load_startup_group(&child_id, &group_id).unwrap();
    assert!(matches!(
        serde_json::from_str::<crate::database::StartupStep>(&initial.last().unwrap().step_json).unwrap(),
        crate::database::StartupStep::ApiPrompt { text } if text == child.initial_prompt
    ));
    // A previous daemon could have committed registration but crashed before
    // writing input. Recovery restores the same brief without rewriting a
    // group that a retry already supplied, even if defaults changed meanwhile.
    rusqlite::Connection::open(crate::database::database_path())
        .unwrap()
        .execute("DELETE FROM startup_steps WHERE session_id=?1", [&child_id])
        .unwrap();
    super::recover_registered_subagent_startup(&child, false).unwrap();
    assert_eq!(
        crate::database::load_startup_group(&child_id, &group_id).unwrap(),
        initial
    );
    super::recover_registered_subagent_startup(&child, true).unwrap();
    assert_eq!(
        crate::database::load_startup_group(&child_id, &group_id).unwrap(),
        initial
    );
    // The child is told its own directory under the parent's report root, and
    // the store remembers it for the parent's wait.
    let report_dir = format!("/reports/{child_id}");
    assert!(
        child.initial_prompt.contains(&report_dir),
        "{}",
        child.initial_prompt
    );
    assert_eq!(
        crate::database::load_subagent_report(&child_id)
            .unwrap()
            .report_dir,
        Some(report_dir)
    );
    // The child records no checkout of its own: it works in its parent's
    // clone, which `State::checkout` derives from the parent's descriptor.
    assert_eq!(controller.state.sessions[&child_id].project_directory, None);
    assert_eq!(
        controller
            .state
            .checkout(&child_id)
            .unwrap()
            .project_directory()
            .as_deref(),
        Some(clone.as_path()),
        "the child works in its parent's clone"
    );

    // Writes reconcile into the parent's canonical store.
    assert_eq!(
        controller
            .project_memory_sync_target(&child_id)
            .unwrap()
            .unwrap()
            .canonical_root,
        controller
            .project_memory_sync_target(parent_id)
            .unwrap()
            .unwrap()
            .canonical_root,
    );
    // The child's worker is handed the parent's memory identity.
    let memory_key = |controller: &Controller, id: &str, root: PathBuf| {
        controller
            .current_worker_launch_config(
                id,
                &targets::TargetLocator::LocalBare {
                    worker_root: root.to_string_lossy().into_owned(),
                },
            )
            .unwrap()
            .project_memory
            .expect("Codex receives project memory")
            .project_key
    };
    let child_root = mj_core::config::DataLayout::current().worker_root(&child_id);
    assert_eq!(
        memory_key(&controller, &child_id, child_root),
        memory_key(&controller, parent_id, parent_root),
    );
}

/// A restore deletes the worker's command receipts, so the history decides
/// whether a child's assignment is sent again. A prompt that was only queued
/// never ran and is still delivered; one that started is not.
// Hard-won: #1535: a Restart re-sent a finished sub-agent's assignment and froze its view.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn a_launch_delivers_a_childs_assignment_only_until_its_history_shows_it_started() {
    use super::worker_binary::LaunchHistory;
    use mj_core::archive::{
        CanonicalExecutionState, CanonicalQueuedPrompt, CanonicalSessionSnapshot,
        CanonicalSessionState, CanonicalTranscriptBody, CanonicalTranscriptItem,
    };
    const MARKER: &str = "MJ_TEST_CHILD_ASSIGNMENT_ONCE_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "a_launch_delivers_a_childs_assignment_only_until_its_history_shows_it_started",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut config = registration_config();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let parent_id = "0123456789abcdef0123456789abcdef";
    let project = tempfile::tempdir().unwrap();
    let clone = project.path().join(".mj/clones").join(parent_id);
    std::fs::create_dir_all(&clone).unwrap();
    let mut parent = super::test_support::checkpoint_test_session(parent_id);
    parent.target_template_id = "localhost".into();
    parent.project_directory = Some(clone.clone());
    parent.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        kind: mj_core::state::ManagedCheckoutKind::Clone,
        source_project_directory: project.path().to_path_buf(),
        source_repository: project.path().to_path_buf(),
        worktree_root: clone,
        branch: "master".into(),
        target: mj_core::state::ManagedWorktreeTarget::Local,
        base_commit: None,
    }));
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    let parent_root = mj_core::config::DataLayout::current().worker_root(parent_id);
    parent.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: parent_root,
    }));
    controller
        .state
        .sessions
        .insert(parent_id.to_owned(), parent);
    save_fixture_state(&mut controller);
    let child = controller
        .register_subagent(super::subagents::RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: parent_id.to_owned(),
            task_name: "Review calc.py".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            fast_mode: false,
            working_directory: PathBuf::new(),
            initial_prompt: "Review calc.py".into(),
            request_key: "review-calc".into(),
            report_root: None,
            category: "straightforward".into(),
        })
        .unwrap();
    let child_id = child.child_session_id.clone();
    let prompt_id = crate::database::startup_step_id(&child.startup_group_id(), "prompt");
    let backend = targets::TargetLocator::LocalBare {
        worker_root: mj_core::config::DataLayout::current()
            .worker_root(&child_id)
            .to_string_lossy()
            .into_owned(),
    };
    let snapshot = |transcript: Vec<CanonicalTranscriptItem>,
                    queued: Vec<CanonicalQueuedPrompt>| {
        CanonicalSessionSnapshot {
            uncertain_steering: None,
            pending_prompt_context: None,
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            native_use_evidence: None,
            event_frontier: transcript.len() as u64,
            event_frontier_digest: "0".repeat(64),
            session: CanonicalSessionState {
                execution: CanonicalExecutionState::Idle,
                last_activity_at_ms: None,
                session_title: None,
                configuration: Default::default(),
            },
            transcript,
            queued_prompts: queued,
            mailbox: None,
        }
    };
    let assignment_item = CanonicalTranscriptItem {
        stable_id: format!("user:{prompt_id}"),
        position: 1,
        latest_content_event_ordinal: None,
        created_at_ms: 0,
        last_changed_at_ms: 0,
        body: CanonicalTranscriptBody::User {
            content: vec![serde_json::json!({"type": "text", "text": "Review calc.py"})],
        },
    };
    let queued_assignment = CanonicalQueuedPrompt {
        command_id: prompt_id.clone(),
        kind: Default::default(),
        content: vec![serde_json::json!({"type": "text", "text": "Review calc.py"})],
        queued_at_ms: 0,
    };
    let initial_command_ids = |history: LaunchHistory<'_>| {
        controller
            .session_launch_config(&child_id, &backend, history)
            .unwrap()
            .0
            .initial_commands
            .into_iter()
            .map(|command| command.command_id)
            .collect::<Vec<_>>()
    };

    // Queued at the checkpoint but never started: the assignment is still owed.
    let queued_only = snapshot(Vec::new(), vec![queued_assignment]);
    let owed = initial_command_ids(LaunchHistory::Restored(&queued_only));
    assert_eq!(owed.last(), Some(&prompt_id), "{owed:?}");
    // Never started, and nothing queued either (a discarded queue).
    let empty = snapshot(Vec::new(), Vec::new());
    assert_eq!(initial_command_ids(LaunchHistory::Restored(&empty)), owed);
    assert_eq!(initial_command_ids(LaunchHistory::Stored), owed);

    // Started: the conversation holds the assignment, so nothing is re-sent.
    let started = snapshot(vec![assignment_item], Vec::new());
    assert!(initial_command_ids(LaunchHistory::Restored(&started)).is_empty());
    // Hard-won: 6f0f854: live-cut recovery must retain the startup delivery fact across
    // the archive format and the fresh relay created by a later resume.
    for (case, delivered) in [
        ("queued", false),
        ("removed", false),
        ("interrupted", true),
        ("completed", true),
    ] {
        use mj_core::relay::{
            RelayCommand, RelayCommandOutcome, RelayRequest, RelayRequestEnvelope,
            RelayResponseBody,
        };
        let directory = tempfile::tempdir().unwrap();
        let original = controller
            .session_launch_config(&child_id, &backend, LaunchHistory::Stored)
            .unwrap()
            .0;
        let brief = original.initial_commands.last().unwrap().clone();
        let mut initial = vec![brief.clone()];
        if !delivered {
            // Startup's selector occupies dispatch, keeping its brief queued.
            initial.insert(
                0,
                mj_core::worker_launch::InitialWorkerCommand {
                    command_id: "test-selector".into(),
                    command: RelayCommand::SetConfig {
                        key: "model".into(),
                        value: "test-model".into(),
                    },
                    optional: false,
                },
            );
        }
        let mut relay = mj_worker::relay::DurableRelay::open_for_harness(
            directory.path(),
            &child_id,
            "test",
            HarnessKind::Codex,
            &initial,
        )
        .unwrap();
        if case == "removed" {
            let response = relay.handle(RelayRequestEnvelope {
                request_id: "remove-startup-brief".into(),
                protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                request: RelayRequest::Submit {
                    command_id: "remove-startup-brief".into(),
                    command: RelayCommand::RemoveQueuedPrompt {
                        queued_command_id: prompt_id.clone(),
                    },
                },
            });
            assert!(
                matches!(response.body, RelayResponseBody::Ok { .. }),
                "{:?}",
                response.body
            );
        } else if delivered {
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert!(
                claimed
                    .iter()
                    .any(|command| command.command_id == prompt_id)
            );
            if case == "interrupted" {
                relay
                    .record_command_interrupted(
                        &prompt_id,
                        mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                        "interrupted after start",
                    )
                    .unwrap();
            } else if case == "completed" {
                relay
                    .record_command_completed(
                        &prompt_id,
                        RelayCommandOutcome::Prompt {
                            stop_reason: "end_turn".into(),
                            diagnostic: None,
                            usage: None,
                            work_facts: None,
                        },
                    )
                    .unwrap();
            }
        }
        let cut = if delivered {
            relay.live_session_baseline().unwrap()
        } else {
            // A live cut waits for startup's selector to finish while it
            // holds the queue, so the brief is still queued at the cut.
            let mut cut = relay.reserve_live_baseline();
            assert!(cut.try_recv().is_err(), "{case}");
            let claimed = relay.claim_pending_commands(true).unwrap();
            assert_eq!(claimed.len(), 1, "{case}");
            assert_eq!(claimed[0].command_id, "test-selector");
            relay
                .record_command_completed("test-selector", RelayCommandOutcome::Configured)
                .unwrap();
            cut.try_recv().unwrap().unwrap()
        };
        let mut projection =
            mj_transcript::projection::materialized_session_from_live_baseline(&cut).unwrap();
        assert_eq!(
            projection
                .transcript
                .iter()
                .any(|item| item.stable_id == format!("user:{prompt_id}")),
            delivered,
            "{case}"
        );
        if delivered {
            assert!(projection.transcript[0].position < projection.transcript[1].position);
            assert_eq!(cut.delivered_initial_prompts[0].command, brief.command);
            let expected_content = brief
                .command
                .prompt_blocks()
                .unwrap()
                .iter()
                .map(|block| serde_json::to_value(block).unwrap())
                .collect::<Vec<_>>();
            assert!(matches!(&projection.transcript[0].body,
                mj_core::state::TranscriptBody::User { content }
                    if *content == expected_content));
        }
        // Suspend settles the live turn before it writes the canonical archive.
        projection.execution = mj_core::state::MaterializedExecutionState::Idle;
        projection.active_turn = None;
        let canonical =
            mj_transcript::projection::canonical_session_from_materialized(&projection).unwrap();
        let mut input = super::test_support::checkpoint_archive_input(
            &child_id,
            canonical.event_frontier,
            Vec::new(),
            Vec::new(),
        );
        input.canonical_session = canonical;
        let archive = super::test_support::write_checkpoint_archive_input(
            directory.path(),
            &child_id,
            &input,
        );
        let restored = mj_checkpoint::archive::read_archive_verified(&archive.archive_path)
            .unwrap()
            .canonical_session()
            .unwrap();
        // A resume that discards the queue must still deliver an unstarted brief.
        let launch = controller
            .session_launch_config(&child_id, &backend, LaunchHistory::Restored(&restored))
            .unwrap()
            .0;
        assert_eq!(
            launch
                .initial_commands
                .iter()
                .any(|command| command.command_id == prompt_id),
            !delivered,
            "{case}"
        );
        let fresh = directory.path().join("resumed-worker");
        let mut resumed = mj_worker::relay::DurableRelay::open_for_harness(
            &fresh,
            &child_id,
            "test",
            HarnessKind::Codex,
            &launch.initial_commands,
        )
        .unwrap();
        let mut deliveries = 0;
        // Complete the finite startup prefix, then prove a reopen submits none.
        loop {
            let claimed = resumed.claim_pending_commands(true).unwrap();
            if claimed.is_empty() {
                break;
            }
            for command in claimed {
                if command.command_id == prompt_id {
                    deliveries += 1;
                    resumed
                        .record_command_completed(
                            &command.command_id,
                            RelayCommandOutcome::Prompt {
                                stop_reason: "end_turn".into(),
                                diagnostic: None,
                                usage: None,
                                work_facts: None,
                            },
                        )
                        .unwrap();
                } else {
                    resumed
                        .record_command_completed(
                            &command.command_id,
                            RelayCommandOutcome::Configured,
                        )
                        .unwrap();
                }
            }
        }
        assert_eq!(deliveries, usize::from(!delivered), "{case}");
        let frontier = resumed.latest_ordinal();
        drop(resumed);
        let mut reopened = mj_worker::relay::DurableRelay::open_for_harness(
            &fresh,
            &child_id,
            "test",
            HarnessKind::Codex,
            &launch.initial_commands,
        )
        .unwrap();
        assert_eq!(reopened.latest_ordinal(), frontier, "{case}");
        assert!(
            reopened.claim_pending_commands(true).unwrap().is_empty(),
            "{case}"
        );
    }
    rusqlite::Connection::open(crate::database::database_path())
        .unwrap()
        .execute_batch(&format!(
            "INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES ('{child_id}');
             INSERT INTO materialized_transcript_items(session_id, stable_id, position,
                 created_at_ms, last_changed_at_ms, body_json)
             VALUES ('{child_id}', 'user:{prompt_id}', 1, 0, 0, '{{\"kind\":\"user\",\"content\":[]}}');"
        ))
        .unwrap();
    assert!(initial_command_ids(LaunchHistory::Stored).is_empty());
}

/// `mj new --no-project-memory --no-github-events` is per session: the session and
/// its children inherit both flags. Project memory is absent while peer
/// messaging remains available regardless of the GitHub target opt-out.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
)]
fn a_subagent_of_an_opted_out_session_gets_no_project_memory_and_no_github_events() {
    const MARKER: &str = "MJ_TEST_SUBAGENT_OPT_OUT_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "a_subagent_of_an_opted_out_session_gets_no_project_memory_and_no_github_events",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let project = tempfile::tempdir().unwrap();
    let mut config = registration_config();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mailboxes = true;
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let session = |id: &str, opted_out: bool| {
        let mut session = super::test_support::checkpoint_test_session(id);
        session.target_template_id = "localhost".into();
        session.project_directory = Some(project.path().to_path_buf());
        session.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        });
        session.target = Some(Box::new(TargetLocator::LocalBare {
            worker_root: mj_core::config::DataLayout::current().worker_root(id),
        }));
        session.no_project_memory = opted_out;
        session.no_github_events = opted_out;
        session.no_github_credentials = opted_out;
        session
    };
    let opted_out_id = "0123456789abcdef0123456789abcdef";
    let ordinary_id = "fedcba9876543210fedcba9876543210";
    for (id, opted_out) in [(opted_out_id, true), (ordinary_id, false)] {
        controller
            .state
            .sessions
            .insert(id.to_owned(), session(id, opted_out));
    }
    save_fixture_state(&mut controller);

    let child_id = controller
        .register_subagent(super::subagents::RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: opted_out_id.to_owned(),
            task_name: "Review calc.py".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            fast_mode: false,
            working_directory: PathBuf::new(),
            initial_prompt: "Review calc.py".into(),
            request_key: "review-calc".into(),
            report_root: Some("/reports".into()),
            category: "straightforward".into(),
        })
        .unwrap()
        .child_session_id;
    assert!(controller.state.sessions[&child_id].no_project_memory);
    assert!(controller.state.sessions[&child_id].no_github_events);
    assert!(controller.state.sessions[&child_id].no_github_credentials);
    assert!(
        crate::database::read_durable_session_record(&child_id)
            .unwrap()
            .unwrap()
            .no_github_credentials
    );

    let launch = |controller: &Controller, id: &str| {
        controller
            .current_worker_launch_config(
                id,
                &targets::TargetLocator::LocalBare {
                    worker_root: mj_core::config::DataLayout::current()
                        .worker_root(id)
                        .to_string_lossy()
                        .into_owned(),
                },
            )
            .unwrap()
    };
    for id in [opted_out_id, child_id.as_str()] {
        let launch = launch(&controller, id);
        assert!(launch.project_memory.is_none(), "{id}");
        assert!(launch.agent_mailboxes_enabled, "{id}");
        assert!(launch.no_github_credentials, "{id}");
        assert_eq!(
            controller.project_memory_sync_target(id).unwrap(),
            None,
            "{id}"
        );
    }
    let ordinary = launch(&controller, ordinary_id);
    assert!(ordinary.project_memory.is_some());
    assert!(!ordinary.no_github_credentials);
    assert_eq!(ordinary.agent_mailboxes_enabled, mailboxes);
    assert!(
        controller
            .project_memory_sync_target(ordinary_id)
            .unwrap()
            .is_some()
    );
}

fn durable_remote_template(host: &str) -> TargetTemplate {
    serde_json::from_value(serde_json::json!({
        "kind": "ssh-podman", "host": host, "user": "builder",
        "identity_file": "/keys/original key", "extra_args": ["-p", "2222"],
        "image": "test", "environment": {"TARGET_SETTING": "original"}
    }))
    .unwrap()
}

#[derive(Default)]
struct DurableTargetExecutor {
    commands: std::sync::Mutex<Vec<CommandSpec>>,
    fail: std::sync::atomic::AtomicBool,
}

impl CommandExecutor for DurableTargetExecutor {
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
        self.commands.lock().unwrap().push(command.clone());
        Ok(targets::CommandOutput {
            status: if self.fail.load(std::sync::atomic::Ordering::Relaxed) {
                255
            } else {
                0
            },
            stdout: Vec::new(),
            stderr: b"test connection unavailable".to_vec(),
        })
    }
}

/// Launch finding R3-7 (a leftover of J-21): after a machine's `extra_args`
/// changed and `mj daemon restart`, running SSH-bare sessions reconnected
/// their relays with the ssh options recorded when they were provisioned,
/// until each was resumed. The relay the daemon starts on recovery follows the
/// machine's current options; only where the worker lives stays as recorded.
// Hard-won: 1110352dea43: daemon recovery restarted SSH relays with stale provisioning-time options.
#[test]
fn a_recovered_ssh_relay_uses_the_machines_current_ssh_options() {
    let ssh_bare = |host: &str, extra_args: &[&str]| -> TargetTemplate {
        serde_json::from_value(serde_json::json!({
            "kind": "ssh-bare", "host": host, "user": "ubuntu", "extra_args": extra_args,
            "permissions": "guardian",
        }))
        .unwrap()
    };
    let mut session =
        super::test_support::checkpoint_test_session("0123456789abcdef0123456789abcdef");
    session.target_template_id = "ec2".into();
    session.target_runtime = Some((&ssh_bare("ec2.test", &["-o", "ServerAliveCountMax=3"])).into());
    session.target = Some(Box::new(TargetLocator::SshBare {
        host: "ec2.test".into(),
        workspace: ".local/share/hel/workspaces/0123456789abcdef0123456789abcdef".into(),
        worker_id: None,
    }));
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    let relay_with = |controller: &mut Controller, template: TargetTemplate| {
        controller.config.targets.insert("ec2".into(), template);
        controller.reconnect_command(&session.id).unwrap()
    };

    let relay = relay_with(
        &mut controller,
        ssh_bare("ec2.test", &["-o", "ServerAliveInterval=15"]),
    );
    assert!(
        relay.args.contains(&"ServerAliveInterval=15".to_owned()),
        "{relay:?}"
    );
    assert!(
        !relay.args.contains(&"ServerAliveCountMax=3".to_owned()),
        "{relay:?}"
    );
    // It still runs as one counted session on the machine's shared
    // connection, so the daemon places it on a ControlPath shard.
    let shared = relay
        .ssh_session
        .as_ref()
        .expect("a shared-connection session");
    assert!(
        shared
            .target
            .ssh_args
            .contains(&"ServerAliveInterval=15".to_owned())
    );

    // A machine that now names another host is not where this worker lives;
    // the relay keeps the recorded access.
    let relay = relay_with(
        &mut controller,
        ssh_bare("elsewhere.test", &["-o", "ServerAliveInterval=15"]),
    );
    assert!(
        relay.args.contains(&"ServerAliveCountMax=3".to_owned()),
        "{relay:?}"
    );
    assert!(
        relay.args.iter().any(|arg| arg.contains("ec2.test")),
        "{relay:?}"
    );
}

#[test]
fn saved_target_survives_config_removal_restart_and_failed_cleanup() {
    const MARKER: &str = "MJ_TEST_DURABLE_TARGET_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "saved_target_survives_config_removal_restart_and_failed_cleanup",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    controller
        .config
        .targets
        .insert("podman".into(), durable_remote_template("original.test"));
    let id = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "durable target",
            SessionLaunchOptions {
                oracle: None,
                oracle_choice: None,
                // Set at creation, since a lifecycle transition does not own
                // this column (see `update_lifecycle_fields`); this test
                // reloads the controller before registering a child, and the
                // child registration below needs the parent's own choice.
                subagents: Some(mj_core::subagent::SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                }),
                ..launch_options(Vec::new())
            },
        )
        .unwrap();
    let runtime = crate::database::load_state().unwrap().sessions[&id]
        .target_runtime
        .clone()
        .unwrap();
    assert_eq!(runtime.environment["TARGET_SETTING"], "original");
    assert!(
        controller.state.sessions[&id].target.is_none(),
        "access is durable before creating a resource"
    );
    let record = controller.state.sessions.get_mut(&id).unwrap();
    record.state = SessionState::Running;
    record.target = Some(Box::new(TargetLocator::SshPodman {
        host: "original.test".into(),
        container_id: targets::resource_name(&id).unwrap(),
        workspace_storage: Default::default(),
        borrowed_from: None,
    }));
    controller.persist_session_state(&id).unwrap();
    controller.config.targets.clear();
    controller.config.save().unwrap();
    let mut controller = Controller::load().unwrap();
    let executor = DurableTargetExecutor::default();
    let original_backend = controller
        .session_export_layout(&id, &executor)
        .unwrap()
        .backend;
    let launch = controller
        .current_worker_launch_config(&id, &original_backend)
        .unwrap();
    assert_eq!(launch.environment["TARGET_SETTING"], "original");
    controller
        .config
        .targets
        .insert("podman".into(), durable_remote_template("replacement.test"));
    controller.config.save().unwrap();
    controller.reload().unwrap();
    let backend = controller
        .session_export_layout(&id, &executor)
        .unwrap()
        .backend;
    assert_eq!(backend, original_backend);
    // The branch-export worker command uses the same resolved destination as checkpoint/bundle export.
    let command = targets::command_on_locator(
        SshTrafficClass::Control,
        &backend,
        &id,
        vec!["hel".into(), "worker".into(), "push-branch".into()],
        "branch export",
    )
    .unwrap();
    executor.execute(&command).unwrap();
    let child = controller
        .register_subagent(super::subagents::RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: id.clone(),
            task_name: "child".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            fast_mode: false,
            working_directory: "/workspace/project".into(),
            initial_prompt: "test child".into(),
            request_key: "durable-child".into(),
            report_root: None,
            category: "straightforward".into(),
        })
        .unwrap();
    assert_eq!(
        controller.state.sessions[&child.child_session_id]
            .target_runtime
            .as_ref(),
        Some(&runtime)
    );
    crate::controller::test_support::worker_test_scope(&child.child_session_id, || {
        controller.force_destroy_session(
            &child.child_session_id,
            &executor,
            BranchDisposition::Keep,
        )
    })
    .unwrap();
    assert!(controller.state.sessions.contains_key(&id));
    let commands = executor.commands.lock().unwrap();
    assert!(
        commands
            .iter()
            .all(|command| !command.args.last().unwrap().contains("'podman' 'rm'")),
        "borrowed cleanup must retain the parent container"
    );
    drop(commands);
    executor
        .fail
        .store(true, std::sync::atomic::Ordering::Relaxed);
    assert!(
        crate::controller::test_support::worker_test_scope(&id, || controller
            .stop_subagent(&id, &executor))
        .is_err()
    );
    let saved = crate::database::load_state().unwrap();
    assert_eq!(saved.sessions[&id].target_runtime.as_ref(), Some(&runtime));
    assert!(saved.sessions[&id].target.is_some());
    executor
        .fail
        .store(false, std::sync::atomic::Ordering::Relaxed);
    crate::controller::test_support::worker_test_scope(&id, || {
        controller.force_destroy_session(&id, &executor, BranchDisposition::Keep)
    })
    .unwrap();
    assert!(
        !crate::database::load_state()
            .unwrap()
            .sessions
            .contains_key(&id)
    );
    let commands = executor.commands.lock().unwrap();
    assert!(
        commands
            .iter()
            .any(|command| command.args.last().unwrap().contains("rm"))
    );
    for command in commands.iter() {
        assert_eq!(command.program, "ssh");
        assert!(
            command.args.contains(&"builder@original.test".to_owned()),
            "{command:?}"
        );
        assert!(
            command.args.contains(&"/keys/original key".to_owned()),
            "{command:?}"
        );
        assert!(
            command.args.windows(2).any(|pair| pair == ["-p", "2222"]),
            "{command:?}"
        );
    }
}

#[test]
fn legacy_access_backfills_before_reload_and_refuses_an_unrecoverable_host() {
    const MARKER: &str = "MJ_TEST_TARGET_BACKFILL_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "legacy_access_backfills_before_reload_and_refuses_an_unrecoverable_host",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    controller
        .config
        .targets
        .insert("podman".into(), durable_remote_template("original.test"));
    let mut session =
        super::test_support::checkpoint_test_session("0123456789abcdef0123456789abcdef");
    session.target = Some(Box::new(TargetLocator::SshPodman {
        host: "original.test".into(),
        container_id: "original-container".into(),
        workspace_storage: Default::default(),
        borrowed_from: None,
    }));
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    save_fixture_state(&mut controller);
    let mut edited = controller.config.clone();
    edited.targets.clear();
    edited.save().unwrap();
    controller.reload().unwrap();
    let saved = crate::database::load_state().unwrap().sessions[&session.id]
        .target_runtime
        .clone()
        .unwrap();
    assert_eq!(
        saved,
        mj_core::state::TargetRuntimeSettings::from(&durable_remote_template("original.test"))
            .into()
    );
    let replacement =
        mj_core::state::TargetRuntimeSettings::from(&durable_remote_template("different.test"));
    assert_eq!(
        crate::database::backfill_target_runtime(&session.id, "podman", &replacement).unwrap(),
        Some(saved),
        "backfill must return the winning snapshot without overwriting it"
    );
    controller = Controller::load().unwrap();
    controller
        .session_export_layout(&session.id, &UnusedExecutor)
        .unwrap();
    // Simulate a pre-upgrade remote record whose template was already removed.
    session.id = "abcdef0123456789abcdef0123456789".into();
    save_fixture_session(&mut controller, session.clone());
    let error = controller
        .session_export_layout(&session.id, &UnusedExecutor)
        .err()
        .unwrap();
    let refusal = mj_core::refusal::Refusal::of(&error).unwrap();
    assert_eq!(refusal.kind(), mj_core::refusal::RefusalKind::Precondition);
    assert!(refusal.message().contains(&session.id));
    assert!(refusal.message().contains("podman"));
    assert!(
        crate::controller::test_support::worker_test_scope(&session.id, || controller
            .stop_subagent(&session.id, &UnusedExecutor))
        .is_err()
    );
    assert!(
        crate::database::load_state()
            .unwrap()
            .sessions
            .contains_key(&session.id)
    );
    controller
        .config
        .targets
        .insert("podman".into(), durable_remote_template("different.test"));
    assert!(
        controller
            .session_export_layout(&session.id, &UnusedExecutor)
            .is_err()
    );
    // A legacy local locator is self-contained even with no template.
    let local = controller.state.sessions.get_mut(&session.id).unwrap();
    local.target = Some(Box::new(TargetLocator::LocalDocker {
        container_id: "local-container".into(),
        borrowed_from: None,
    }));
    controller.config.targets.clear();
    controller
        .session_export_layout(&session.id, &UnusedExecutor)
        .unwrap();
}

/// Revision 160 leaves SSH placements without a machine. Loading the daemon
/// state fills each from the machine its target template names, fills local
/// placements by kind, and leaves a placement whose template was removed
/// unknown rather than guessing a host. So does one whose template now names
/// another host than the placement recorded.
#[test]
fn load_fills_placement_machines_from_surviving_templates_only() {
    const MARKER: &str = "MJ_TEST_PLACEMENT_MACHINE_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "load_fills_placement_machines_from_surviving_templates_only",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut config = registration_config();
    for (machine, host) in [("builder", "builder.test"), ("other", "other.test")] {
        let TargetTemplate::SshPodman { ssh, .. } = durable_remote_template(host) else {
            unreachable!("the fixture is an ssh-podman template")
        };
        config.machines.insert(
            mj_core::config::MachineId::new(machine).unwrap(),
            mj_core::config::Machine::Ssh {
                ssh,
                workspace_prefix: mj_core::config::DEFAULT_WORKSPACE_PREFIX.into(),
                build_cache: None,
            },
        );
    }
    config
        .targets
        .insert("podman".into(), durable_remote_template("builder.test"));
    // Repointed after the placement below was made on builder.test.
    config
        .targets
        .insert("repointed".into(), durable_remote_template("other.test"));
    config.save().unwrap();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let placements = [
        (
            "0123456789abcdef0123456789abcde1",
            "local-docker",
            TargetLocator::LocalDocker {
                container_id: "local-container".into(),
                borrowed_from: None,
            },
            Some("local"),
        ),
        (
            "0123456789abcdef0123456789abcde2",
            "podman",
            TargetLocator::SshPodman {
                host: "builder.test".into(),
                container_id: "kept-container".into(),
                workspace_storage: Default::default(),
                borrowed_from: None,
            },
            Some("builder"),
        ),
        (
            "0123456789abcdef0123456789abcde3",
            "removed",
            TargetLocator::SshPodman {
                host: "removed.test".into(),
                container_id: "removed-container".into(),
                workspace_storage: Default::default(),
                borrowed_from: None,
            },
            None,
        ),
        (
            "0123456789abcdef0123456789abcde4",
            "repointed",
            TargetLocator::SshPodman {
                host: "builder.test".into(),
                container_id: "repointed-container".into(),
                workspace_storage: Default::default(),
                borrowed_from: None,
            },
            None,
        ),
    ];
    for (id, template, target, _) in &placements {
        let mut session = super::test_support::checkpoint_test_session(id);
        session.target_template_id = (*template).into();
        session.target = Some(Box::new(target.clone()));
        // The access settings recorded when the placement was made, on the
        // host its locator names.
        if let TargetLocator::SshPodman { host, .. } = target {
            session.target_runtime = Some((&durable_remote_template(host)).into());
        }
        // These rows are what revision 160 leaves: placements with no machine.
        session.machine_id = None;
        controller
            .state
            .sessions
            .insert(session.id.clone(), session);
    }
    save_fixture_state(&mut controller);
    let machines = |state: &State| {
        placements
            .iter()
            .map(|(id, ..)| {
                state.sessions[*id]
                    .machine_id
                    .as_ref()
                    .map(|machine| machine.as_str().to_owned())
            })
            .collect::<Vec<_>>()
    };
    let expected: Vec<Option<String>> = placements
        .iter()
        .map(|(_, _, _, machine)| machine.map(str::to_owned))
        .collect();

    let mut loaded = Controller::load().unwrap();
    assert_eq!(machines(&loaded.state), [None, None, None, None]);
    loaded.prepare_persisted_sessions().unwrap();
    assert_eq!(machines(&loaded.state), expected);
    assert_eq!(
        machines(&crate::database::load_state().unwrap()),
        expected,
        "the filled machines are stored, not only held in memory"
    );
    // Environment retirement reads the machine back from the lease.
    for ((id, ..), machine) in placements.iter().zip(&expected) {
        let environment = crate::database::session_environment(id).unwrap().unwrap();
        assert_eq!(
            environment
                .placement
                .machine_id
                .as_ref()
                .map(|machine| machine.as_str().to_owned()),
            *machine
        );
        let workers = crate::database::environment_workers(&environment.id).unwrap();
        assert_eq!(
            workers
                .iter()
                .map(|worker| worker
                    .machine_id
                    .as_ref()
                    .map(|machine| machine.as_str().to_owned()))
                .collect::<Vec<_>>(),
            std::slice::from_ref(machine)
        );
    }
    // The environment's worker leases follow the same rule as the sessions.
    let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    let mut statement = connection
        .prepare("SELECT worker_session_id, machine_id FROM environment_workers ORDER BY worker_session_id")
        .unwrap();
    let workers: Vec<(String, Option<String>)> = statement
        .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
        .unwrap()
        .collect::<rusqlite::Result<_>>()
        .unwrap();
    assert_eq!(
        workers,
        placements
            .iter()
            .zip(&expected)
            .map(|((id, ..), machine)| ((*id).to_owned(), machine.clone()))
            .collect::<Vec<_>>()
    );
}

#[test]
fn target_backfill_does_not_block_reload_after_a_concurrent_deletion() {
    const MARKER: &str = "MJ_TEST_TARGET_BACKFILL_DELETE_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "target_backfill_does_not_block_reload_after_a_concurrent_deletion",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State::default(),
    };
    controller.config.save().unwrap();
    let session = super::test_support::checkpoint_test_session("deleted-session");
    crate::database::save_session(&session).unwrap();
    let runtime = mj_core::state::TargetRuntimeSettings::from(&controller.config.targets["podman"]);
    assert!(
        crate::database::backfill_target_runtime(&session.id, "retargeted-name", &runtime)
            .unwrap()
            .is_none()
    );
    controller
        .state
        .sessions
        .insert(session.id.clone(), session.clone());
    crate::database::delete_session(&session.id).unwrap();
    controller.reload().unwrap();
    assert!(!controller.state.sessions.contains_key(&session.id));
}

/// Test-and-fix C-8: a running daemon whose configuration file gained an
/// entry it could not use answered `mj new` with an opaque 500. The reason is
/// the person's to fix, so it must travel as a refusal. (A missing secret no
/// longer stops the load at all; its profile refuses instead.)
// Hard-won: 31b14d516871: an unusable live config surfaced as an opaque HTTP 500 instead of a refusal.
#[test]
fn a_configuration_that_cannot_load_is_a_refusal_not_an_internal_failure() {
    const MARKER: &str = "MJ_TEST_UNLOADABLE_CONFIG_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        std::fs::write(
            directory.path().join("config.toml"),
            format!(
                "version = {}\n\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n\
                 [profiles.codex.environment]\nFAKE_TOKEN = {{ from_secret = \"\" }}\n",
                mj_core::config::CONFIG_VERSION
            ),
        )
        .unwrap();
        run_registration_child(
            MARKER,
            "a_configuration_that_cannot_load_is_a_refusal_not_an_internal_failure",
            directory.path(),
        );
        return;
    }
    let error = Controller::load().err().expect("the config cannot load");
    let refusal = mj_core::refusal::Refusal::of(&error).expect("the failure is a refusal");
    assert!(
        refusal.message().contains("from_secret names nothing"),
        "{}",
        refusal.message()
    );
    assert_eq!(refusal.kind(), mj_core::refusal::RefusalKind::Precondition);
}

#[test]
fn registration_defaults_to_native_instead_of_the_last_session() {
    use mj_core::subagent::SubagentPolicy;
    const MARKER: &str = "MJ_TEST_PROFILE_SUBAGENT_DEFAULT_CHILD";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "registration_defaults_to_native_instead_of_the_last_session",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut controller = Controller {
        config: registration_config(),
        state: State {
            operator_presence: Default::default(),
            last_subagent_policies: std::collections::BTreeMap::from([(
                "codex".into(),
                SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                },
            )]),
            ..Default::default()
        },
    };
    let native = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "native",
            launch_options(Vec::new()),
        )
        .unwrap();
    assert_eq!(
        controller.state.sessions[&native].subagents,
        Some(SubagentPolicy::Native)
    );
    let fixed = SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    };
    let mut mjolnir_options = launch_options(Vec::new());
    mjolnir_options.subagents = Some(fixed.clone());
    let single = controller
        .register_session_with_resources("codex", "project", "podman", "mjolnir", mjolnir_options)
        .unwrap();
    assert_eq!(
        controller.state.sessions[&single].subagents,
        Some(fixed.clone())
    );
    let mut override_options = launch_options(Vec::new());
    override_options.subagents = Some(SubagentPolicy::Native);
    let overridden = controller
        .register_session_with_resources("codex", "project", "podman", "override", override_options)
        .unwrap();
    assert_eq!(
        controller.state.sessions[&overridden].subagents,
        Some(SubagentPolicy::Native)
    );
    let mut disabled_options = launch_options(Vec::new());
    disabled_options.subagents = Some(SubagentPolicy::None);
    let disabled = controller
        .register_session_with_resources("codex", "project", "podman", "disabled", disabled_options)
        .unwrap();
    assert_eq!(
        controller.state.sessions[&disabled].subagents,
        Some(SubagentPolicy::None)
    );
    assert_eq!(
        crate::database::load_state().unwrap().sessions[&native].subagents,
        Some(SubagentPolicy::Native)
    );
    let mut after = controller.config.clone();
    after.subagents.straightforward = vec![mj_core::config::SubagentChoice {
        model: "next".into(),
        effort: None,
    }];
    controller
        .state
        .validate_setup_update(&controller.config, &after)
        .unwrap();
    after.save().unwrap();
    controller.reload().unwrap();
    assert_eq!(
        controller.state.sessions[&native].subagents,
        Some(SubagentPolicy::Native)
    );
    assert_eq!(controller.state.sessions[&single].subagents, Some(fixed));
    assert_eq!(
        controller.state.sessions[&disabled].subagents,
        Some(SubagentPolicy::None)
    );
    let new_session = controller
        .register_session_with_resources(
            "codex",
            "project",
            "podman",
            "new default",
            launch_options(Vec::new()),
        )
        .unwrap();
    assert_eq!(
        controller.state.sessions[&new_session].subagents,
        Some(SubagentPolicy::Native)
    );
    let mut legacy = controller.state.sessions[&native].clone();
    legacy.subagents = Some(SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    crate::database::save_resumed_session(&legacy, None).unwrap();
    let restarted = Controller::load().unwrap();
    assert_eq!(
        restarted.state.sessions[&native].subagents,
        Some(SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None
        })
    );
    assert_eq!(
        restarted.state.sessions[&single].subagents,
        Some(SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None
        })
    );
}

// Hard-won: 10e9fd277: managed children could not register their requested reviewer sessions.
#[test]
#[cfg_attr(windows, ignore = "local bare target fixture")]
fn reviewer_children_use_the_resolved_profile_without_delegation_policy_or_capacity() {
    const MARKER: &str = "MJ_TEST_REVIEWER_CHILD_REGISTRATION";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "reviewer_children_use_the_resolved_profile_without_delegation_policy_or_capacity",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let project = tempfile::tempdir().unwrap();
    let mut config = registration_config();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    config.subagents.max_concurrent = 0;
    config.subagents.oracle = vec![mj_core::config::SubagentChoice {
        model: "oracle-model".into(),
        effort: Some("high".into()),
    }];
    let profile = config.profiles["codex"].clone();
    config.profiles.insert("resolved-reviewer".into(), profile);
    let parent_id = "0123456789abcdef0123456789abcdef";
    let mut parent = super::test_support::checkpoint_test_session(parent_id);
    parent.target_template_id = "localhost".into();
    parent.project_directory = Some(project.path().to_path_buf());
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Native);
    parent.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: mj_core::config::DataLayout::current().worker_root(parent_id),
    }));
    let mut controller = Controller {
        config,
        state: Default::default(),
    };
    controller.state.sessions.insert(parent_id.into(), parent);
    save_fixture_state(&mut controller);
    let mut launch = controller
        .reviewer_launch_config(parent_id, "resolved-reviewer", 0, &[])
        .unwrap();
    launch.model = Some("resolved-model".into());
    launch.effort = Some("high".into());
    let request = RegisterSubagentRequest {
        spawn_worktree: None,
        no_github_credentials: false,
        kind: mj_core::subagent::SubagentKind::Reviewer,
        orchestrator: false,
        reviewer_launch: Some(launch.clone()),
        parent_session_id: parent_id.into(),
        task_name: "review".into(),
        profile_id: "resolved-reviewer".into(),
        model: launch.model.clone(),
        effort: launch.effort.clone(),
        fast_mode: false,
        working_directory: Default::default(),
        initial_prompt: "Review and hand back JSON".into(),
        request_key: "same-request".into(),
        report_root: None,
        category: "reviewer".into(),
    };
    let child = controller.register_subagent(request.clone()).unwrap();
    assert_eq!(
        controller.register_subagent(request).unwrap(),
        child,
        "registration is idempotent"
    );
    assert_eq!(child.kind, mj_core::subagent::SubagentKind::Reviewer);
    // A reviewer carries no project memory even though its parent does: the
    // staged profile then holds none (#1580, memory was 99.96% of its upload).
    assert!(
        !controller.state.sessions[parent_id].no_project_memory
            && controller.state.sessions[&child.child_session_id].no_project_memory
    );
    assert_eq!(child.profile_id, "resolved-reviewer");
    assert_eq!(child.model.as_deref(), Some("resolved-model"));
    assert!(child.handback_tool);
    assert_eq!(
        crate::database::load_subagent_report(&child.child_session_id)
            .unwrap()
            .report_dir,
        None
    );
    // Review is on, so the launch files show who may request it.
    controller.config.review = mj_core::config::ReviewConfig::legacy_default();
    let worker_root = mj_core::config::DataLayout::current().worker_root(&child.child_session_id);
    let worker_launch = controller
        .current_worker_launch_config(
            &child.child_session_id,
            &targets::TargetLocator::LocalBare {
                worker_root: worker_root.to_string_lossy().into_owned(),
            },
        )
        .unwrap();
    assert_eq!(worker_launch.reviewer_launch.as_ref(), Some(&launch));
    assert_eq!(worker_launch.execution_policy, launch.execution_policy);
    assert_eq!(worker_launch.initial_model, launch.model);
    assert!(!worker_launch.review_capture);
    assert!(
        !worker_launch.review_tools(),
        "a reviewer never requests review"
    );
    assert_eq!(
        worker_launch.subagent_mcp_role(),
        Some(mj_core::subagent::SubagentMcpRole::Child)
    );
    assert!(
        !worker_launch
            .environment
            .contains_key(mj_core::subagent::CHILD_REPORT_DIR_ENV)
    );
    assert!(
        worker_launch
            .harness_home
            .to_string_lossy()
            .contains(&child.child_session_id)
    );
    let oracle = controller
        .register_subagent(RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Oracle,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: parent_id.into(),
            task_name: "oracle".into(),
            profile_id: "resolved-reviewer".into(),
            model: Some("oracle-model".into()),
            effort: Some("high".into()),
            fast_mode: false,
            working_directory: Default::default(),
            initial_prompt: "Question:\nWhich option?".into(),
            request_key: "oracle-first".into(),
            report_root: Some("/reports".into()),
            category: "oracle".into(),
        })
        .unwrap();
    assert_eq!(
        oracle.initial_prompt,
        format!(
            "Your report directory is /reports/{}.\n\n{}\n\nQuestion:\nWhich option?",
            oracle.child_session_id,
            mj_core::subagent::READ_ONLY_TASK_SCOPE,
        )
    );
    assert_eq!(oracle.model.as_deref(), Some("oracle-model"));
    assert_eq!(oracle.effort.as_deref(), Some("high"));
    assert!(oracle.handback_tool);
    let oracle_launch = controller
        .current_worker_launch_config(
            &oracle.child_session_id,
            &targets::TargetLocator::LocalBare {
                worker_root: mj_core::config::DataLayout::current()
                    .worker_root(&oracle.child_session_id)
                    .to_string_lossy()
                    .into_owned(),
            },
        )
        .unwrap();
    assert!(
        !oracle_launch.review_tools(),
        "the oracle never requests review"
    );
    let oracle_session = &controller.state.sessions[&oracle.child_session_id];
    assert_eq!(
        oracle_session.subagents,
        Some(mj_core::subagent::SubagentPolicy::None)
    );
    assert!(!oracle_session.oracle);
    let muse_parent_id = "fedcba9876543210fedcba9876543210";
    let mut muse_parent = controller.state.sessions[parent_id].clone();
    muse_parent.id = muse_parent_id.into();
    muse_parent.harness_kind = HarnessKind::Kimi;
    muse_parent.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: mj_core::config::DataLayout::current().worker_root(muse_parent_id),
    }));
    save_fixture_session(&mut controller, muse_parent);
    let mut muse_profile = controller.config.profiles["resolved-reviewer"].clone();
    muse_profile.kind = HarnessKind::Muse;
    controller
        .config
        .profiles
        .insert("oracle-muse".into(), muse_profile);
    let muse_oracle = controller
        .register_subagent(RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Oracle,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: muse_parent_id.into(),
            task_name: "oracle".into(),
            profile_id: "oracle-muse".into(),
            model: Some("muse-model".into()),
            effort: None,
            fast_mode: false,
            working_directory: Default::default(),
            initial_prompt: "Question:\nWhy?".into(),
            request_key: "muse-oracle".into(),
            report_root: Some("/reports".into()),
            category: "oracle".into(),
        })
        .unwrap();
    assert!(!muse_oracle.handback_tool);
    assert!(muse_oracle.initial_prompt.ends_with("Question:\nWhy?"));
    assert!(
        muse_oracle
            .initial_prompt
            .contains("Your report directory is /reports/")
    );
    controller
        .state
        .sessions
        .get_mut(&oracle.child_session_id)
        .unwrap()
        .state = SessionState::Running;
    controller.config.subagents.max_concurrent = 1;
    controller
        .ensure_subagent_slot_available(parent_id, None)
        .unwrap();
    // The reviewer holds processes but consumes no ordinary delegation slot.
    controller
        .state
        .sessions
        .get_mut(&child.child_session_id)
        .unwrap()
        .state = SessionState::Running;
    controller
        .ensure_subagent_slot_available(parent_id, None)
        .unwrap();
    let parent = controller.state.sessions.get_mut(parent_id).unwrap();
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    let worker = controller
        .register_subagent(RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            parent_session_id: parent_id.into(),
            task_name: "ordinary child".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            fast_mode: false,
            working_directory: Default::default(),
            initial_prompt: "work".into(),
            request_key: "same-request".into(),
            report_root: None,
            category: "straightforward".into(),
        })
        .unwrap();
    assert_ne!(
        worker.child_session_id, child.child_session_id,
        "kind belongs to the idempotent key"
    );
    // An ordinary sub-agent is neither offered the review tools nor push-gated.
    let ordinary_launch = controller
        .current_worker_launch_config(
            &worker.child_session_id,
            &targets::TargetLocator::LocalBare {
                worker_root: mj_core::config::DataLayout::current()
                    .worker_root(&worker.child_session_id)
                    .to_string_lossy()
                    .into_owned(),
            },
        )
        .unwrap();
    assert!(!ordinary_launch.review_tools());
    assert!(!ordinary_launch.review_gate());
    let child_record = controller
        .state
        .sessions
        .get_mut(&worker.child_session_id)
        .unwrap();
    child_record.state = SessionState::Running;
    child_record.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    crate::database::save_session(child_record).unwrap();
    let request = RegisterSubagentRequest {
        spawn_worktree: None,
        no_github_credentials: false,
        kind: mj_core::subagent::SubagentKind::Reviewer,
        orchestrator: false,
        reviewer_launch: Some(launch),
        parent_session_id: worker.child_session_id.clone(),
        task_name: "child's review".into(),
        profile_id: "resolved-reviewer".into(),
        model: None,
        effort: None,
        fast_mode: false,
        working_directory: Default::default(),
        initial_prompt: "Review the child's commits".into(),
        request_key: "nested-review".into(),
        report_root: None,
        category: "reviewer".into(),
    };
    let nested = controller.register_subagent(request.clone()).unwrap();
    assert_eq!(nested.parent_session_id, worker.child_session_id);
    assert_eq!(
        crate::database::load_subagent(&nested.child_session_id)
            .unwrap()
            .unwrap()
            .parent_session_id,
        worker.child_session_id
    );
    let error = controller
        .register_subagent(RegisterSubagentRequest {
            spawn_worktree: None,
            no_github_credentials: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            orchestrator: false,
            reviewer_launch: None,
            ..request
        })
        .unwrap_err();
    assert!(
        error
            .to_string()
            .contains("sub-agent sessions cannot spawn their own sub-agents"),
        "{error:#}"
    );
    controller
        .state
        .subagents
        .get_mut(&worker.child_session_id)
        .unwrap()
        .parent_session_id = nested.child_session_id.clone();
    assert!(
        controller
            .state
            .validate_subagent(&nested.child_session_id)
            .unwrap_err()
            .to_string()
            .contains("cycle")
    );
}

#[test]
#[cfg_attr(windows, ignore = "local bare target fixture")]
fn ordinary_children_get_no_review_tools_when_the_parent_reviews() {
    const MARKER: &str = "MJ_TEST_CHILD_EFFECTIVE_REVIEW";
    if std::env::var_os(MARKER).is_none() {
        let directory = tempfile::tempdir().unwrap();
        run_registration_child(
            MARKER,
            "ordinary_children_get_no_review_tools_when_the_parent_reviews",
            directory.path(),
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let project = tempfile::tempdir().unwrap();
    let mut config = registration_config();
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    // Global review is off; the parent enables it with a session selection.
    config.review = mj_core::config::ReviewConfig::default();
    let mut controller = Controller {
        config,
        state: State::default(),
    };
    let parent_id = "0123456789abcdef0123456789abcdef";
    let mut parent = super::test_support::checkpoint_test_session(parent_id);
    parent.target_template_id = "localhost".into();
    parent.project_directory = Some(project.path().to_path_buf());
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    parent.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: mj_core::config::DataLayout::current().worker_root(parent_id),
    }));
    parent.review = Some(Box::new(mj_core::config::SessionReview::Push {
        reviewers: Some(vec![mj_core::config::SubagentChoice {
            model: "review-model".into(),
            effort: None,
        }]),
    }));
    controller.state.sessions.insert(parent_id.into(), parent);
    save_fixture_state(&mut controller);

    let register_worker = |controller: &mut Controller, request_key: &str| {
        controller
            .register_subagent(RegisterSubagentRequest {
                spawn_worktree: None,
                no_github_credentials: false,
                kind: mj_core::subagent::SubagentKind::Worker,
                orchestrator: false,
                reviewer_launch: None,
                parent_session_id: parent_id.into(),
                task_name: request_key.into(),
                profile_id: "codex".into(),
                model: None,
                effort: None,
                fast_mode: false,
                working_directory: PathBuf::new(),
                initial_prompt: "work".into(),
                request_key: request_key.into(),
                report_root: None,
                category: "straightforward".into(),
            })
            .unwrap()
    };
    let child = register_worker(&mut controller, "review-enabled");
    let launch = controller
        .current_worker_launch_config(
            &child.child_session_id,
            &targets::TargetLocator::LocalBare {
                worker_root: mj_core::config::DataLayout::current()
                    .worker_root(&child.child_session_id)
                    .to_string_lossy()
                    .into_owned(),
            },
        )
        .unwrap();
    assert!(
        !launch.review_tools(),
        "a sub-agent never requests review, whatever its parent's choice"
    );
}

/// Where a session's harness profile lives on each kind of target.
mod profile_homes {
    use crate::targets::*;

    const SESSION: &str = "018f9dd2-a3b4-7c8d-9000-123456789abc";

    /// Which profile directory belongs to one session, and so may be deleted when
    /// its harness is replaced in place. Every session owns one, on every target.
    #[test]
    fn removable_profile_root_names_a_per_session_profile_directory_for_every_harness() {
        use crate::controller::removable_profile_root;
        use mj_core::config::{HarnessKind, HarnessProfile};

        let profile = |kind: HarnessKind, home: &str| HarnessProfile {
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
            ..mj_core::config::HarnessProfile::new(kind, std::path::PathBuf::from(home))
        };
        let worker_root = format!("/var/lib/hel/workers/{SESSION}");
        let local = TargetLocator::LocalBare {
            worker_root: worker_root.clone(),
        };
        let container = TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: resource_name(SESSION).unwrap(),
            workspace_storage: Default::default(),
        };

        // Every harness without a nested home runs from a staged copy under the
        // worker root on this machine, macOS included, and never from the profile
        // home itself.
        for (kind, home) in [
            (HarnessKind::Claude, "/home/dev/.claude"),
            (HarnessKind::Codex, "/home/dev/.codex"),
            (HarnessKind::Kimi, "/home/dev/.kimi-code"),
            (HarnessKind::Grok, "/home/dev/.grok"),
        ] {
            assert_eq!(
                removable_profile_root(&local, SESSION, &profile(kind, home)),
                format!("{worker_root}/profile"),
                "{kind:?}"
            );
        }
        // A harness with an XDG-nested home owns a per-session root under the
        // data directory, and the whole root is removable, not just the named
        // directory inside it.
        for (kind, home) in [
            (HarnessKind::Muse, "/home/dev/.muse"),
            (HarnessKind::OpenCode, "/home/dev/.config/opencode"),
        ] {
            let root = removable_profile_root(&local, SESSION, &profile(kind, home));
            assert_eq!(
                root,
                mj_core::config::DataLayout::current()
                    .profiles_dir()
                    .join(SESSION)
                    .to_string_lossy()
                    .into_owned(),
                "{kind:?}"
            );
            assert!(!root.ends_with(kind.id()), "{kind:?}: {root}");
        }

        for kind in [
            HarnessKind::Claude,
            HarnessKind::Codex,
            HarnessKind::Muse,
            HarnessKind::OpenCode,
        ] {
            assert_eq!(
                removable_profile_root(&container, SESSION, &profile(kind, "/home/dev/.codex")),
                format!("/var/lib/hel/profiles/{SESSION}"),
                "{kind:?} stages its own profile home inside a container"
            );
        }
    }

    /// Installing a staged profile copies it over `target_profile_home`, so that
    /// home must never be the profile home itself: the files would land on the
    /// user's own harness configuration, and teardown, which removes only what
    /// `removable_profile_root` names, would leave them there.
    #[test]
    fn a_session_never_runs_from_the_profile_home_itself() {
        use crate::targets::target_profile_home;
        use mj_core::config::{HarnessKind, HarnessProfile};

        let profile = |kind: HarnessKind, home: &str| HarnessProfile {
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
            ..mj_core::config::HarnessProfile::new(kind, std::path::PathBuf::from(home))
        };
        let local = TargetLocator::LocalBare {
            worker_root: format!("/var/lib/hel/workers/{SESSION}"),
        };
        let container = TargetLocator::LocalPodman {
            borrowed_from: None,
            container_id: resource_name(SESSION).unwrap(),
            workspace_storage: Default::default(),
        };

        for locator in [&local, &container] {
            for (kind, home) in [
                (HarnessKind::Claude, "/home/dev/.claude"),
                (HarnessKind::Codex, "/home/dev/.codex"),
                (HarnessKind::Kimi, "/home/dev/.kimi-code"),
                (HarnessKind::Grok, "/home/dev/.grok"),
                (HarnessKind::Muse, "/home/dev/.config/muse"),
                (HarnessKind::OpenCode, "/home/dev/.config/opencode"),
            ] {
                let target = target_profile_home(locator, SESSION, &profile(kind, home));
                assert_ne!(target, home, "{kind:?} on {}", locator.kind_name());
            }
        }
    }
}

// Hard-won: 7a9a7ec: rename released the config lock before migrating session rows.
#[test]
fn profile_rename_holds_configuration_through_reference_migration() {
    mj_core::test_hooks::enable_test_hooks();
    const NAME: &str = "profile_rename_holds_configuration_through_reference_migration";
    const CHILD: &str = "MJ_PROFILE_RENAME_LOCK_CHILD";
    if std::env::var_os(CHILD).is_none() {
        for kind in ["profile", "target"] {
            let root = tempfile::tempdir().unwrap();
            let hooks = root.path().join("hooks");
            std::fs::create_dir(&hooks).unwrap();
            IsolatedTest::new(test_name(module_path!(), NAME))
                .env(CHILD, "1")
                .env("MJ_RENAME_LOCK_KIND", kind)
                .isolated_store(root.path())
                .env(
                    "MJ_TEST_HOOK",
                    "config_replacement_before_reference_migration",
                )
                .env("MJ_TEST_HOOK_DIR", &hooks)
                .env("MJ_CHAOS_ISOLATED", "1")
                .run();
        }
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let config = registration_config();
    config.save().unwrap();
    let profile = std::env::var("MJ_RENAME_LOCK_KIND").as_deref() == Ok("profile");
    let mut record = super::test_support::checkpoint_test_session("renaming-session");
    record.target_template_id = "podman".into();
    crate::database::save_session(&record).unwrap();
    let mut controller = Controller {
        config,
        state: crate::database::load_state().unwrap(),
    };
    let hooks = std::path::PathBuf::from(std::env::var_os("MJ_TEST_HOOK_DIR").unwrap());
    let reached = hooks.join("config_replacement_before_reference_migration.reached");
    let continuation = hooks.join("config_replacement_before_reference_migration.continue");
    let renaming = std::thread::spawn(move || {
        if profile {
            controller.rename_profile_id("codex", "renamed")
        } else {
            controller.rename_target_id("podman", "renamed")
        }
    });
    let observed = (0..1000).any(|_| {
        if reached.exists() {
            return true;
        }
        std::thread::sleep(std::time::Duration::from_millis(5));
        false
    });
    let (ready, started) = std::sync::mpsc::channel();
    let (result, received) = std::sync::mpsc::channel();
    let reading = std::thread::spawn(move || {
        ready.send(()).unwrap();
        let (config, _owner) = Config::load_locked().unwrap();
        let record = crate::database::read_durable_session_record("renaming-session")
            .unwrap()
            .unwrap();
        let observation = if profile {
            (
                config.profiles.contains_key(&record.last_profile),
                record.last_profile,
            )
        } else {
            (
                config.targets.contains_key(&record.target_template_id),
                record.target_template_id,
            )
        };
        result.send(observation).unwrap();
    });
    started.recv().unwrap();
    let premature = received.recv_timeout(std::time::Duration::from_millis(100));
    // Release and join both owners before assertions, even if the regression returns.
    std::fs::write(continuation, b"continue").unwrap();
    renaming.join().unwrap().unwrap();
    reading.join().unwrap();
    assert!(observed, "rename never reached its save/migrate boundary");
    assert!(
        premature.is_err(),
        "a dependent reader entered before reference migration"
    );
    let (consistent, profile) = received.recv().unwrap();
    assert!(consistent);
    assert_eq!(profile, "renamed");
}
