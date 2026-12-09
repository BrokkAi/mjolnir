//! Host-only test for importing and natively resuming a vanilla Claude rollout.
//!
//! It is intentionally ignored: it needs a signed-in `claude`, a container
//! runtime, and a session image. Run it through
//! `scripts/test-import-e2e.sh` on the host.

mj_core::enable_test_fixtures_on_startup!();

use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::Duration;

use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
use mj_checkpoint::archive::read_archive_verified;
use mj_core::config::{
    CONFIG_VERSION, Config, ContainerTemplate, HarnessKind, HarnessProfile, ProjectBundle,
    ProjectRepository, TargetTemplate,
};
use mj_core::state::{MaterializedSession, SessionState, State, TranscriptBody};

use mj_controller::controller::Controller;
use mj_controller::session_manager::{StandaloneSession, new_command_id};
use mj_core::relay::RelayCommand;

/// The owner capability the daemon hands the controller for a lifecycle
/// operation. These cases drive the controller without a daemon, as its own
/// fixtures do, so each close takes it from a gate of its own.
async fn session_admission(
    session_id: &str,
) -> anyhow::Result<mj_controller::recovery_gate::SessionAdmission> {
    let gate = std::sync::Arc::new(mj_controller::recovery_gate::RecoveryGate::default());
    Ok(mj_controller::recovery_gate::SessionAdmission::Foreground(
        gate.enter_foreground(
            session_id,
            "import test close",
            mj_controller::recovery_gate::LifecycleOrigin::Person,
            &std::sync::atomic::AtomicBool::new(false),
            &mj_controller::targets::ProcessExecutor,
        )
        .await?,
    ))
}

fn mj_binary() -> PathBuf {
    if let Some(path) = std::env::var_os("CARGO_BIN_EXE_mj") {
        return PathBuf::from(path);
    }
    fallback_mj_binary(&std::env::current_exe().expect("resolve current test executable"))
}

fn fallback_mj_binary(test_executable: &Path) -> PathBuf {
    let mut path = test_executable.to_owned();
    path.pop();
    if path.file_name().is_some_and(|name| name == "deps") {
        path.pop();
    }
    path.join("mj")
}

#[test]
#[ignore = "requires a signed-in Claude, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_claude_session_resumes_natively() {
    tokio::runtime::Runtime::new()
        .unwrap()
        .block_on(imported_claude_session_resumes_natively_async())
        .unwrap();
}

async fn imported_claude_session_resumes_natively_async() -> anyhow::Result<()> {
    let root = required_path("MJ_IMPORT_E2E_ROOT");
    let claude_home = required_path("CLAUDE_CONFIG_DIR");
    let repository = std::env::var("MJ_IMPORT_E2E_REPOSITORY")?;
    let image = std::env::var("MJ_IMPORT_E2E_IMAGE")?;
    let scratch = root.join("scratch");
    if scratch.exists() {
        fs::remove_dir_all(&scratch)?;
    }
    fs::create_dir_all(&root)?;
    run(Command::new("git")
        .args([
            "clone",
            &format!("https://github.com/{repository}.git"),
            "scratch",
        ])
        .current_dir(&root))?;
    run(Command::new("claude")
        .args([
            "-p",
            "append a line to notes.md and remember the word zanzibar",
        ])
        .current_dir(&scratch)
        .env("CLAUDE_CONFIG_DIR", &claude_home))?;

    let mut config = Config {
        images: Default::default(),
        mcp: Default::default(),
        keys: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        subagents: Default::default(),
        version: CONFIG_VERSION,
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
        profiles: BTreeMap::from([(
            "claude-e2e".into(),
            HarnessProfile {
                ..mj_core::config::HarnessProfile::new(HarnessKind::Claude, claude_home)
            },
        )]),
        bundles: BTreeMap::new(),
        targets: BTreeMap::from([(
            "podman".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image,
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    };
    config.bundles.insert(
        "scratch".into(),
        ProjectBundle {
            primary_repo: "scratch".into(),
            repositories: vec![ProjectRepository {
                id: "scratch".into(),
                github: Some(repository),
                local: None,
                destination: "scratch".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    config.save()?;
    mj_controller::database::save_state(&State::default())?;
    create_workspace()?;

    let output = Command::new(mj_binary())
        .args(["import", "claude", "--latest", "--bundle", "scratch"])
        .env("CLAUDE_CONFIG_DIR", &config.profiles["claude-e2e"].home)
        .output()?;
    assert!(
        output.status.success(),
        "mj import failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );

    let state = mj_controller::database::load_state()?;
    let (session_id, imported) = state.sessions.iter().next().unwrap();
    assert_eq!(imported.state, SessionState::Stopped);
    let checkpoint = imported.checkpoint.as_ref().unwrap();
    let archive = read_archive_verified(&checkpoint.archive_path)?;
    assert_eq!(
        archive.manifest.session.native_session_id,
        imported.native_session_id.clone().unwrap()
    );
    let canonical = archive.canonical_session()?;
    assert!(!canonical.transcript.is_empty());

    let mut controller = Controller::load()?;
    let materialized = controller
        .resume_session_with_options(session_id, "claude-e2e", "podman", None, None)
        .await?;
    exercise_resumed_session(
        &controller,
        session_id,
        &materialized,
        ResumeExercise {
            expected_native_session_id: &archive.manifest.session.native_session_id,
            archived_frontier: canonical.event_frontier,
            prompt: "what word did I ask you to remember?",
            expected_reply: "zanzibar",
            attempts: 60,
            case_sensitive: false,
        },
    )
    .await?;
    controller
        .suspend_session(&session_admission(session_id).await?, session_id)
        .await?;
    let final_state = mj_controller::database::load_state()?;
    let checkpoint = final_state.sessions[session_id]
        .checkpoint
        .as_ref()
        .unwrap();
    read_archive_verified(&checkpoint.archive_path)?;
    Ok(())
}

#[test]
#[ignore = "requires a signed-in Kimi Code, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_kimi_session_resumes_natively() {
    tokio::runtime::Runtime::new()
        .unwrap()
        .block_on(imported_kimi_session_resumes_natively_async())
        .unwrap();
}

async fn imported_kimi_session_resumes_natively_async() -> anyhow::Result<()> {
    let kimi_home = required_path("KIMI_CODE_HOME");
    let native_session_id = std::env::var("MJ_IMPORT_E2E_KIMI_SESSION")?;
    let repository = std::env::var("MJ_IMPORT_E2E_KIMI_REPOSITORY")?;
    let image = std::env::var("MJ_IMPORT_E2E_IMAGE")?;
    let config = Config {
        images: Default::default(),
        mcp: Default::default(),
        keys: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        subagents: Default::default(),
        version: CONFIG_VERSION,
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
        profiles: BTreeMap::from([(
            "kimi-e2e".into(),
            HarnessProfile {
                ..mj_core::config::HarnessProfile::new(HarnessKind::Kimi, kimi_home.clone())
            },
        )]),
        bundles: BTreeMap::from([(
            "kimi-source".into(),
            ProjectBundle {
                primary_repo: "kimi-source".into(),
                repositories: vec![ProjectRepository {
                    id: "kimi-source".into(),
                    github: Some(repository),
                    local: None,
                    destination: "kimi-source".into(),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        )]),
        targets: BTreeMap::from([(
            "podman".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image,
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    };
    config.save()?;
    mj_controller::database::save_state(&State::default())?;
    create_workspace()?;

    let output = Command::new(mj_binary())
        .args([
            "import",
            "kimi",
            "--session",
            &native_session_id,
            "--bundle",
            "kimi-source",
        ])
        .env("KIMI_CODE_HOME", &kimi_home)
        .output()?;
    assert!(
        output.status.success(),
        "mj import failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );

    let state = mj_controller::database::load_state()?;
    let (session_id, imported) = state.sessions.iter().next().unwrap();
    assert_eq!(imported.state, SessionState::Stopped);
    let checkpoint = imported.checkpoint.as_ref().unwrap();
    let archive = read_archive_verified(&checkpoint.archive_path)?;
    assert_eq!(
        archive.manifest.session.native_session_id,
        imported.native_session_id.clone().unwrap()
    );
    let canonical = archive.canonical_session()?;

    let mut controller = Controller::load()?;
    let materialized = controller
        .resume_session_with_options(session_id, "kimi-e2e", "podman", None, None)
        .await?;
    exercise_resumed_session(
        &controller,
        session_id,
        &materialized,
        ResumeExercise {
            expected_native_session_id: &archive.manifest.session.native_session_id,
            archived_frontier: canonical.event_frontier,
            prompt: "Reply exactly KIMI_NATIVE_RESUME_OK.",
            expected_reply: "KIMI_NATIVE_RESUME_OK",
            attempts: 120,
            case_sensitive: true,
        },
    )
    .await?;
    controller
        .suspend_session(&session_admission(session_id).await?, session_id)
        .await?;
    let final_state = mj_controller::database::load_state()?;
    read_archive_verified(
        &final_state.sessions[session_id]
            .checkpoint
            .as_ref()
            .unwrap()
            .archive_path,
    )?;
    Ok(())
}

#[test]
#[ignore = "requires a signed-in Grok Build, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_grok_session_resumes_natively() {
    tokio::runtime::Runtime::new()
        .unwrap()
        .block_on(imported_grok_session_resumes_natively_async())
        .unwrap();
}

async fn imported_grok_session_resumes_natively_async() -> anyhow::Result<()> {
    let grok_home = required_path("GROK_HOME");
    let native_session_id = std::env::var("MJ_IMPORT_E2E_GROK_SESSION")?;
    let repository = std::env::var("MJ_IMPORT_E2E_GROK_REPOSITORY")?;
    let image = std::env::var("MJ_IMPORT_E2E_IMAGE")?;
    let config = Config {
        images: Default::default(),
        mcp: Default::default(),
        keys: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        subagents: Default::default(),
        version: CONFIG_VERSION,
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
        profiles: BTreeMap::from([(
            "grok-e2e".into(),
            HarnessProfile {
                ..mj_core::config::HarnessProfile::new(HarnessKind::Grok, grok_home.clone())
            },
        )]),
        bundles: BTreeMap::from([(
            "grok-source".into(),
            ProjectBundle {
                primary_repo: "grok-source".into(),
                repositories: vec![ProjectRepository {
                    id: "grok-source".into(),
                    github: Some(repository),
                    local: None,
                    destination: "grok-source".into(),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        )]),
        targets: BTreeMap::from([(
            "podman".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image,
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    };
    config.save()?;
    mj_controller::database::save_state(&State::default())?;
    create_workspace()?;

    let output = Command::new(mj_binary())
        .args([
            "import",
            "grok",
            "--session",
            &native_session_id,
            "--bundle",
            "grok-source",
        ])
        .env("GROK_HOME", &grok_home)
        .output()?;
    assert!(
        output.status.success(),
        "mj import failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );

    let state = mj_controller::database::load_state()?;
    let (session_id, imported) = state.sessions.iter().next().unwrap();
    assert_eq!(imported.state, SessionState::Stopped);
    let checkpoint = imported.checkpoint.as_ref().unwrap();
    let archive = read_archive_verified(&checkpoint.archive_path)?;
    assert_eq!(
        archive.manifest.session.native_session_id,
        imported.native_session_id.clone().unwrap()
    );
    let canonical = archive.canonical_session()?;

    let mut controller = Controller::load()?;
    let materialized = controller
        .resume_session_with_options(session_id, "grok-e2e", "podman", None, None)
        .await?;
    exercise_resumed_session(
        &controller,
        session_id,
        &materialized,
        ResumeExercise {
            expected_native_session_id: &archive.manifest.session.native_session_id,
            archived_frontier: canonical.event_frontier,
            prompt: "Reply exactly GROK_NATIVE_RESUME_OK.",
            expected_reply: "GROK_NATIVE_RESUME_OK",
            attempts: 120,
            case_sensitive: true,
        },
    )
    .await?;
    controller
        .suspend_session(&session_admission(session_id).await?, session_id)
        .await?;
    let final_state = mj_controller::database::load_state()?;
    read_archive_verified(
        &final_state.sessions[session_id]
            .checkpoint
            .as_ref()
            .unwrap()
            .archive_path,
    )?;
    Ok(())
}

struct ResumeExercise<'a> {
    expected_native_session_id: &'a str,
    archived_frontier: u64,
    prompt: &'a str,
    expected_reply: &'a str,
    attempts: usize,
    case_sensitive: bool,
}

async fn exercise_resumed_session(
    controller: &Controller,
    session_id: &str,
    materialized: &MaterializedSession,
    exercise: ResumeExercise<'_>,
) -> anyhow::Result<()> {
    let new_system_messages = materialized.transcript.iter().filter_map(|item| {
        if item.position <= exercise.archived_frontier {
            return None;
        }
        let TranscriptBody::System { text } = &item.body else {
            return None;
        };
        Some(text.as_str())
    });
    let messages = new_system_messages.collect::<Vec<_>>();
    // A native resume records no note of its own; a harness that started a
    // fresh session instead notes "harness session started", and a failure
    // to resume natively is a warning.
    assert!(
        !messages.iter().any(|message| *message == "harness session started"
            || message.starts_with("warning:")),
        "resume messages: {messages:?}"
    );

    let command = controller.reconnect_command(session_id)?;
    let mut relay = StandaloneSession::connect_command(&command, session_id).await?;
    let snapshot = relay.sync().await?;
    assert_eq!(
        snapshot.operational.native_session_id.as_deref(),
        Some(exercise.expected_native_session_id)
    );
    let before_prompt = snapshot.materialized.applied_event_ordinal;
    relay
        .submit(
            new_command_id("import-e2e-prompt")?,
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new(
                    exercise.prompt.to_owned(),
                ))],
            },
        )
        .await?;

    let mut reply = String::new();
    for _ in 0..exercise.attempts {
        tokio::time::sleep(Duration::from_secs(1)).await;
        let snapshot = relay.sync().await?;
        reply = agent_text_after(&snapshot.materialized, before_prompt);
        let found = if exercise.case_sensitive {
            reply.contains(exercise.expected_reply)
        } else {
            reply
                .to_ascii_lowercase()
                .contains(&exercise.expected_reply.to_ascii_lowercase())
        };
        if found {
            return Ok(());
        }
    }
    anyhow::bail!(
        "reply did not contain {:?}: {reply}",
        exercise.expected_reply
    )
}

fn agent_text_after(materialized: &MaterializedSession, after_ordinal: u64) -> String {
    materialized
        .transcript
        .iter()
        .filter(|item| item.position > after_ordinal)
        .filter_map(|item| match &item.body {
            TranscriptBody::Agent { chunks, .. } => chunks
                .iter()
                .find_map(|chunk| chunk.pointer("/content/text")?.as_str()),
            _ => None,
        })
        .collect::<Vec<_>>()
        .join("")
}

/// A fresh store lists no workspace (the default one appears once it holds a
/// session), and `mj import` needs one, as a person's first `mj` makes.
fn create_workspace() -> anyhow::Result<()> {
    run(Command::new(mj_binary()).args(["workspaces", "create", "import-e2e"]))
}

fn required_path(name: &str) -> PathBuf {
    PathBuf::from(std::env::var_os(name).unwrap_or_else(|| panic!("{name} is required")))
}

fn run(command: &mut Command) -> anyhow::Result<()> {
    let output = command.output()?;
    anyhow::ensure!(
        output.status.success(),
        "{:?} failed: {}",
        command,
        String::from_utf8_lossy(&output.stderr)
    );
    Ok(())
}

#[test]
#[ignore = "requires a signed-in Codex, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_codex_session_resumes_natively() {
    tokio::runtime::Runtime::new()
        .unwrap()
        .block_on(imported_codex_session_resumes_natively_async())
        .unwrap();
}

async fn imported_codex_session_resumes_natively_async() -> anyhow::Result<()> {
    let codex_home = required_path("CODEX_HOME");
    let native_session_id = std::env::var("MJ_IMPORT_E2E_CODEX_SESSION")?;
    let repository = std::env::var("MJ_IMPORT_E2E_CODEX_REPOSITORY")?;
    let image = std::env::var("MJ_IMPORT_E2E_IMAGE")?;
    let config = Config {
        images: Default::default(),
        mcp: Default::default(),
        keys: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        subagents: Default::default(),
        version: CONFIG_VERSION,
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
        profiles: BTreeMap::from([(
            "codex-e2e".into(),
            HarnessProfile {
                ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, codex_home.clone())
            },
        )]),
        bundles: BTreeMap::from([(
            "codex-source".into(),
            ProjectBundle {
                primary_repo: "codex-source".into(),
                repositories: vec![ProjectRepository {
                    id: "codex-source".into(),
                    github: Some(repository),
                    local: None,
                    destination: "codex-source".into(),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        )]),
        targets: BTreeMap::from([(
            "podman".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image,
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    };
    config.save()?;
    mj_controller::database::save_state(&State::default())?;
    create_workspace()?;

    let output = Command::new(mj_binary())
        .args([
            "import",
            "codex",
            "--session",
            &native_session_id,
            "--bundle",
            "codex-source",
        ])
        .env("CODEX_HOME", &codex_home)
        .output()?;
    assert!(
        output.status.success(),
        "mj import failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );

    let state = mj_controller::database::load_state()?;
    let (session_id, imported) = state.sessions.iter().next().unwrap();
    assert_eq!(imported.state, SessionState::Stopped);
    let checkpoint = imported.checkpoint.as_ref().unwrap();
    let archive = read_archive_verified(&checkpoint.archive_path)?;
    assert_eq!(
        archive.manifest.session.native_session_id,
        imported.native_session_id.clone().unwrap()
    );
    let canonical = archive.canonical_session()?;

    let mut controller = Controller::load()?;
    let materialized = controller
        .resume_session_with_options(session_id, "codex-e2e", "podman", None, None)
        .await?;
    exercise_resumed_session(
        &controller,
        session_id,
        &materialized,
        ResumeExercise {
            expected_native_session_id: &archive.manifest.session.native_session_id,
            archived_frontier: canonical.event_frontier,
            prompt: "Reply exactly CODEX_NATIVE_RESUME_OK.",
            expected_reply: "CODEX_NATIVE_RESUME_OK",
            attempts: 120,
            case_sensitive: true,
        },
    )
    .await?;
    controller
        .suspend_session(&session_admission(session_id).await?, session_id)
        .await?;
    let final_state = mj_controller::database::load_state()?;
    read_archive_verified(
        &final_state.sessions[session_id]
            .checkpoint
            .as_ref()
            .unwrap()
            .archive_path,
    )?;
    Ok(())
}
