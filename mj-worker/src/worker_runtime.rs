//! Target-side daemon and stdio proxy for the durable ACP relay protocol.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};

use mj_core::config::HarnessKind;

#[cfg(unix)]
mod project_memory;
pub mod reload_commit;
mod root_owner;
pub use root_owner::{ExitRecordGate, RootLockProbe, WorkerRootOwner};

pub use mj_core::relay::{WORKER_EXIT_FILE, WORKER_PID_FILE, WORKER_STARTUP_FILE};

pub(crate) fn supports_worker_integrations() -> bool {
    cfg!(unix)
}

/// Record which startup step this worker is on, in `worker-startup.json` in
/// the worker root.
///
/// A detached worker's only channel before it binds its control socket is its
/// root directory, and its log stays empty until something logs at `warn`.
/// Without this file a controller waiting for the socket cannot tell a worker
/// that is still making progress from one that died without a word: both look
/// like a directory with nothing in it. Every step is appended, so the record
/// also says how long each step took, and the login-environment re-exec shows
/// up as a second `start`.
///
/// Best effort by design: a breadcrumb must never be the reason a worker fails
/// to start.
pub fn record_startup_step(root: &Path, step: &str) {
    if !root.is_dir() {
        return;
    }
    let path = root.join(WORKER_STARTUP_FILE);
    let at = chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true);
    let mut steps = std::fs::read(&path)
        .ok()
        .and_then(|bytes| serde_json::from_slice::<serde_json::Value>(&bytes).ok())
        .and_then(|record| record.get("steps").cloned())
        .and_then(|steps| serde_json::from_value::<Vec<serde_json::Value>>(steps).ok())
        .unwrap_or_default();
    // A worker that somehow restarted many times would otherwise grow this
    // file without end.
    if steps.len() >= 64 {
        steps.drain(..steps.len() - 63);
    }
    steps.push(serde_json::json!({"step": step, "at": at}));
    static PROCESS_BIRTH: std::sync::OnceLock<Option<String>> = std::sync::OnceLock::new();
    let process_birth = PROCESS_BIRTH.get_or_init(|| {
        mj_core::subprocess::process_birth_identity(std::process::id())
            .map_err(|error| {
                mj_core::diagnostic_stderr!("Mjolnir: could not record process identity: {error:#}")
            })
            .ok()
    });
    let record = serde_json::json!({
        "step": step,
        "at": at,
        "pid": std::process::id(),
        "process_birth": process_birth,
        "version": env!("CARGO_PKG_VERSION"),
        "steps": steps,
    });
    match serde_json::to_vec_pretty(&record) {
        Ok(bytes) => {
            if let Err(error) = mj_core::config::atomic_write(&path, &bytes) {
                mj_core::diagnostic_stderr!(
                    "Mjolnir: could not record startup step {step}: {error}"
                );
            }
        }
        Err(error) => {
            mj_core::diagnostic_stderr!("Mjolnir: could not serialize startup step {step}: {error}")
        }
    }
}

/// Record the preparation error alongside the last startup breadcrumb. The
/// worker stays alive after this point, so its exit record cannot carry the
/// failure that the daemon needs to explain a failed launch.
pub fn record_startup_failure(root: &Path, step: &str, error: &str) {
    if !root.is_dir() {
        return;
    }
    let path = root.join(WORKER_STARTUP_FILE);
    let mut record = std::fs::read(&path)
        .ok()
        .and_then(|bytes| serde_json::from_slice::<serde_json::Value>(&bytes).ok())
        .filter(serde_json::Value::is_object)
        .unwrap_or_else(|| serde_json::json!({}));
    let bounded_error: String = error.chars().take(8_192).collect();
    record["failure"] = serde_json::json!({
        "step": step,
        "error": bounded_error,
        "at": chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true),
    });
    match serde_json::to_vec_pretty(&record) {
        Ok(bytes) => {
            if let Err(write_error) = mj_core::config::atomic_write(&path, &bytes) {
                mj_core::diagnostic_stderr!(
                    "Mjolnir: could not record startup failure at {step}: {write_error}"
                );
            }
        }
        Err(write_error) => {
            mj_core::diagnostic_stderr!(
                "Mjolnir: could not serialize startup failure at {step}: {write_error}"
            );
        }
    }
}

// The launch descriptions and MCP shapes both sides of the relay share live in
// the foundation. The runtime and its submodules keep naming them here.
#[cfg(unix)]
use mj_core::worker_launch::ProjectMemoryLaunchConfig;
use mj_core::worker_launch::WorkerLaunchConfig;

pub(crate) const GITHUB_CLI_BIN_ENV: &str = "MJ_GITHUB_CLI_BIN";
// Highest precedence first. All launcher PATH consumers use this contract.
// Git wrappers precede MJ_MBX_BIN so resumed workers shadow any legacy `gh`/
// `slopcop` wrappers left in `<worker_root>/bin` before Git setup isolation.
pub(super) const LAUNCHER_BIN_ENVS: [&str; 3] = [
    "MJ_BUILD_TOOL_BIN",
    GITHUB_CLI_BIN_ENV,
    mj_core::worker_launch::SESSION_MBX_BIN_ENV,
];

pub(super) fn launcher_path_shell() -> String {
    let mut script = String::from("mj_prefix=\n");
    for name in LAUNCHER_BIN_ENVS {
        script.push_str(&format!("if [ -n \"${{{name}:-}}\" ]; then case \"$mj_prefix:\" in *:\"${{{name}}}\":*|\"${{{name}}}\":*) ;; *) mj_prefix=${{mj_prefix:+$mj_prefix:}}${{{name}}} ;; esac; fi\n"));
    }
    let condition = LAUNCHER_BIN_ENVS
        .iter()
        .map(|name| {
            format!("{{ [ -z \"${{{name}:-}}\" ] || [ \"$mj_entry\" != \"${{{name}}}\" ]; }}")
        })
        .collect::<Vec<_>>()
        .join(" && ");
    script.push_str(&r#"if [ -n "$mj_prefix" ]; then
    case ":${PATH:-}:" in
        ":${mj_prefix}:"*) ;;
        *)
            mj_path=
            mj_path_set=
            if [ -n "${PATH:-}" ]; then
                mj_rest=${PATH}
                while :; do
                    case "$mj_rest" in
                        *:*) mj_entry=${mj_rest%%:*}; mj_rest=${mj_rest#*:}; mj_more=yes ;;
                        *) mj_entry=$mj_rest; mj_more= ;;
                    esac
                    if @FILTER@; then
                        if [ -n "$mj_path_set" ]; then mj_path=$mj_path:$mj_entry; else mj_path=$mj_entry; fi
                        mj_path_set=yes
                    fi
                    [ -n "$mj_more" ] || break
                done
            fi
            PATH=$mj_prefix${mj_path_set:+:$mj_path}
            export PATH
            ;;
    esac
fi
unset mj_prefix mj_path mj_path_set mj_rest mj_entry mj_more
"#.replace("@FILTER@", &condition));
    script
}

pub(crate) fn github_cli_login_shell_command(command: &str) -> String {
    format!(
        "{}unset {GITHUB_CLI_BIN_ENV} GH_TOKEN GITHUB_TOKEN; {command}",
        launcher_path_shell()
    )
}

#[cfg(unix)]
fn restore_mbx_launcher(
    root: &std::path::Path,
    home: Option<&std::path::Path>,
    environment: &mut std::collections::BTreeMap<String, String>,
) -> anyhow::Result<()> {
    use mj_core::worker_launch::SESSION_MBX_BIN_ENV;
    if !environment.contains_key(SESSION_MBX_BIN_ENV)
        && environment.contains_key("MBX_SHIMS_DIR")
        && root.join("bin").is_dir()
    {
        environment.insert(
            SESSION_MBX_BIN_ENV.into(),
            root.join("bin").to_string_lossy().into_owned(),
        );
    }
    if let Some(bin) = environment
        .get(SESSION_MBX_BIN_ENV)
        .filter(|bin| !bin.is_empty())
    {
        let old = environment.get("PATH").cloned().unwrap_or_default();
        let mut bin = std::path::PathBuf::from(bin);
        if !bin.is_absolute() {
            bin = home
                .filter(|home| home.is_absolute())
                .map(|home| home.join(&bin))
                .unwrap_or_else(|| root.join("bin"));
            bin = std::path::absolute(bin)?;
        }
        environment.insert(
            SESSION_MBX_BIN_ENV.into(),
            bin.to_string_lossy().into_owned(),
        );
        let mut entries = vec![bin.clone()];
        if !old.is_empty() {
            entries.extend(std::env::split_paths(&old).filter(|p| p != &bin));
        }
        let path = std::env::join_paths(entries)?;
        environment.insert("PATH".into(), path.to_string_lossy().into_owned());
    }
    Ok(())
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AcpSupervisorSpec {
    pub command: PathBuf,
    pub args: Vec<String>,
    pub environment: std::collections::BTreeMap<String, String>,
    /// Variables removed from the bridge's environment after the login
    /// environment is merged in, as the launch description names them.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub excluded_environment: Vec<String>,
    pub cwd: PathBuf,
    /// Shared advisory lock the supervisor holds for the complete lifetime of
    /// a managed harness process tree.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub harness_lease: Option<PathBuf>,
    /// Shared advisory lock the supervisor holds for the managed Node.js
    /// runtime used by this ACP process tree.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub node_lease: Option<PathBuf>,
}

impl From<&WorkerLaunchConfig> for AcpSupervisorSpec {
    fn from(config: &WorkerLaunchConfig) -> Self {
        let mut excluded_environment = config.excluded_environment.clone();
        excluded_environment.push(mj_core::jev::FASTINO_KEY_ENVIRONMENT.into());
        if config.no_github_credentials {
            for name in mj_core::credentials::GITHUB_AUTHENTICATION_ENVIRONMENT {
                if !excluded_environment.iter().any(|excluded| {
                    if cfg!(windows) {
                        excluded.eq_ignore_ascii_case(name)
                    } else {
                        excluded == name
                    }
                }) {
                    excluded_environment.push(name.into());
                }
            }
        }
        Self {
            command: config.bridge_command.clone(),
            args: config.bridge_args.clone(),
            environment: config.environment.clone(),
            excluded_environment,
            cwd: config.cwd.clone(),
            harness_lease: None,
            node_lease: None,
        }
    }
}

impl AcpSupervisorSpec {
    pub fn read(path: &Path) -> Result<Self> {
        let body = std::fs::read(path)
            .with_context(|| format!("read ACP supervisor spec {}", path.display()))?;
        serde_json::from_slice(&body)
            .with_context(|| format!("parse ACP supervisor spec {}", path.display()))
    }

    pub(crate) fn write_spec(&self, path: &Path) -> Result<()> {
        let body = serde_json::to_vec_pretty(self)?;
        mj_core::config::atomic_write(path, &body)
    }
}

/// Remove the variables a launch excludes from the harness environment it is
/// about to write into a bridge spec, and say once, at info, which of them the
/// target had set. `environment` is the merged session environment, login
/// environment included; `overrides` is what the spec carries.
#[cfg(unix)]
pub(crate) fn exclude_from_harness_environment(
    harness: mj_core::config::HarnessKind,
    excluded: &[String],
    environment: &std::collections::BTreeMap<String, String>,
    overrides: &mut std::collections::BTreeMap<String, String>,
) {
    let present = excluded
        .iter()
        .filter(|name| environment.contains_key(*name) || overrides.contains_key(*name))
        .map(String::as_str)
        .collect::<Vec<_>>();
    if !present.is_empty() {
        tracing::info!(
            harness = harness.display_name(),
            removed = present.join(", "),
            "removed API key settings from the harness environment: this profile signs in with ChatGPT and must not fall back to an API key"
        );
    }
    for name in excluded {
        overrides.remove(name);
    }
}

/// Applies a target's execution policy to the harness environment.
///
/// This is worker behaviour, so it lives here rather than with the foundation
/// type it edits. It is a free function because Rust only allows an inherent
/// method on [`WorkerLaunchConfig`] in the crate that defines it.
#[cfg(unix)]
pub(crate) fn enforce_execution_policy(config: &mut WorkerLaunchConfig) -> Result<()> {
    config
        .harness
        .configure_execution_environment(config.execution_policy, &mut config.environment)?;
    Ok(())
}

/// Environment variable codex-acp reads as its startup configuration.
#[cfg(unix)]
const CODEX_CONFIG_ENV: &str = "CODEX_CONFIG";

/// Pin the selectors a harness can only take before it opens a session into
/// the bridge's environment.
///
/// This is the one place that knows what a harness needs pre-start. Claude
/// takes its model in the ACP `session/new` and `session/load` request, which
/// [`crate::acp`] builds from the same accepted configuration at every bridge
/// launch; Codex has no such field and takes it here instead. Kimi, Grok and
/// Muse need nothing before the handshake: the worker restores their accepted
/// selectors on the live session once it is open.
///
/// Codex derives a resumed thread's turn context from the launch request, not
/// from what the thread recorded, and codex-acp sends the profile's provider
/// but never a model. A resume therefore opens on the `model` in the profile's
/// `config.toml` — and Codex reports that as a mismatch ("This session was
/// recorded with X but is resuming with Y") before the worker can restore the
/// accepted selector after the handshake. `CODEX_CONFIG` is the only pre-start
/// channel codex-acp exposes for this; the model cannot travel in the ACP
/// request, the way Claude's `claudeCode.options.model` does.
///
/// Keys already in `CODEX_CONFIG` are kept, and only `model` is written: mode
/// and permission keys set here would be discarded, because codex-acp merges
/// this configuration ahead of the policy keys it derives from the target.
///
/// The accepted reasoning effort is deliberately not pinned. Codex does not
/// warn about it, and the worker restores it on the live session once the
/// handshake completes, so pinning it here would only risk changing the
/// effort the resumed thread starts on.
///
/// `model` is [`crate::acp::LaunchSpec::startup_model`]: the accepted model,
/// or for a new session the one it was created for, so a new thread also
/// starts on its own model rather than the profile default (issue 1217).
#[cfg(unix)]
pub(crate) fn pin_accepted_bridge_selectors(
    harness: HarnessKind,
    environment: &mut std::collections::BTreeMap<String, String>,
    model: Option<&str>,
) -> Result<()> {
    if harness != HarnessKind::Codex {
        return Ok(());
    }
    let Some(model) = model else {
        return Ok(());
    };
    let mut config = match environment.get(CODEX_CONFIG_ENV) {
        None => serde_json::Map::new(),
        Some(existing) => serde_json::from_str::<serde_json::Value>(existing)
            .ok()
            .and_then(|value| match value {
                serde_json::Value::Object(map) => Some(map),
                _ => None,
            })
            .with_context(|| {
                format!("{CODEX_CONFIG_ENV} must be a JSON object to restore this session's model")
            })?,
    };
    config.insert("model".to_owned(), model.into());
    environment.insert(
        CODEX_CONFIG_ENV.to_owned(),
        serde_json::Value::Object(config).to_string(),
    );
    Ok(())
}

#[cfg(unix)]
mod discovery;
#[cfg(unix)]
pub(crate) use mj_harness_install::harness_install as harness;
#[cfg(unix)]
pub use mj_harness_install::harness_install::ManagedHarness;

#[cfg(unix)]
mod gh_rules;
#[cfg(unix)]
pub(crate) mod harness_launch;
#[cfg(unix)]
mod json_gh_rules;
#[cfg(unix)]
pub(crate) use json_gh_rules::opencode_reviewer_environment;
#[cfg(unix)]
mod git_sandbox;
#[cfg(unix)]
mod project_tools;
#[cfg(unix)]
mod shell_environment;
#[cfg(unix)]
mod tool_cache;
#[cfg(unix)]
pub use discovery::discover_profile_config;
#[cfg(unix)]
pub use harness_launch::{PreparedHarnessLaunch, prepare_harness_launch};
#[cfg(not(unix))]
pub async fn discover_profile_config(
    _spec: mj_core::worker_launch::ProfileProbeSpec,
) -> anyhow::Result<mj_core::worker_launch::ProfileConfig> {
    anyhow::bail!("profile discovery requires a Unix worker host")
}

#[cfg(unix)]
pub(crate) mod daemon_presence;
pub(crate) mod guardian_endpoint;
#[cfg(unix)]
mod history;
#[cfg(unix)]
pub(crate) mod peer_client;
#[cfg(unix)]
pub(crate) mod review_capture;
#[cfg(unix)]
pub(crate) mod subagents;
#[cfg(unix)]
mod unix;
#[cfg(all(test, unix))]
pub(crate) use unix::SharedCredentials;
#[cfg(unix)]
pub use unix::{HarnessReload, HarnessReloadTransition};

#[cfg(not(unix))]
pub fn lead_process_group() {}

/// Where this relay's harness keeps its home, resolved solely from the launch
/// config. Credential and skills requests carry no path, so a caller cannot
/// steer a read or write outside the session's harness home.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CredentialEndpoint {
    pub no_github_credentials: bool,
    pub harness: HarnessKind,
    /// The session's harness home; skills trees sync under it.
    pub home: PathBuf,
    pub marker: PathBuf,
}

#[cfg(unix)]
fn credential_endpoint(
    config: &WorkerLaunchConfig,
) -> std::result::Result<CredentialEndpoint, String> {
    let home = if config.harness_home.as_os_str().is_empty() {
        // A config persisted before the home was stated outright. Those
        // releases always set the harness home variable.
        let key = config.harness.home_env();
        let value = config.environment.get(key).ok_or_else(|| {
            format!(
                "worker launch config has no harness home and no {key} entry, so it cannot locate harness credentials"
            )
        })?;
        config.harness.home_from_environment(value)
    } else {
        config.harness_home.clone()
    };
    let marker = match config.authentication_marker.as_deref() {
        Some(name) => home.join(name),
        // Configs persisted before the controller stated the marker.
        None => mj_core::config::harness_authentication_marker(config.harness, &home),
    };
    Ok(CredentialEndpoint {
        no_github_credentials: config.no_github_credentials,
        harness: config.harness,
        home: home.clone(),
        marker,
    })
}

#[cfg(unix)]
fn resolve_relative_harness_home(config: &mut WorkerLaunchConfig, base: &Path) {
    if config.harness.nested_home()
        && let Some(value) = config.environment.get_mut("XDG_DATA_HOME")
        && Path::new(value).is_relative()
    {
        *value = base.join(&*value).to_string_lossy().into_owned();
    }
    let key = config.harness.home_env();
    if let Some(value) = config.environment.get_mut(key) {
        let path = Path::new(value);
        if path.is_relative() {
            *value = base.join(path).to_string_lossy().into_owned();
        }
    }
    if config.harness_home.is_relative() && !config.harness_home.as_os_str().is_empty() {
        config.harness_home = base.join(&config.harness_home);
    }
    for key in ["AWS_SHARED_CREDENTIALS_FILE", "AWS_CONFIG_FILE"] {
        if let Some(value) = config.environment.get_mut(key) {
            let path = Path::new(value);
            if path.is_relative() {
                *value = base.join(path).to_string_lossy().into_owned();
            }
        }
    }
    for directory in &mut config.writable_directories {
        if directory.is_relative() {
            *directory = base.join(&*directory);
        }
    }
    if let Some(memory) = config.project_memory.as_mut() {
        if let Some(socket) = memory.history_socket.as_mut()
            && socket.is_relative()
        {
            *socket = base.join(&*socket);
        }
        if memory.root.is_relative() {
            let relative_root = memory.root.clone();
            memory.root = base.join(&relative_root);
            for directory in &mut config.additional_directories {
                if directory == &relative_root {
                    *directory = memory.root.clone();
                }
            }
        }
        if memory.baseline_root.as_os_str().is_empty() {
            memory.baseline_root = memory
                .root
                .parent()
                .unwrap_or_else(|| Path::new("."))
                .join(".hel-memory-baseline");
        }
        if memory.baseline_root.is_relative() {
            memory.baseline_root = base.join(&memory.baseline_root);
        }
    }
}

#[cfg(unix)]
fn reviewer_workspace_directories(config: &WorkerLaunchConfig) -> Vec<PathBuf> {
    let memory_root = config
        .project_memory
        .as_ref()
        .map(|memory| memory.root.as_path());
    config
        .additional_directories
        .iter()
        .filter(|directory| memory_root.is_none_or(|root| directory.as_path() != root))
        .cloned()
        .collect()
}

/// The directories one ACP session may write, as the bridge receives them:
/// the launch's workspace roots, a borrowed child's preserved owner roots
/// (`writable_directories`, absent for Muse, which takes a single root), and
/// the project-memory replica.
#[cfg(unix)]
fn acp_additional_directories(config: &WorkerLaunchConfig) -> Vec<PathBuf> {
    let mut directories = config.additional_directories.clone();
    if config.harness != HarnessKind::Muse {
        for directory in &config.writable_directories {
            if directory != &config.cwd && !directories.contains(directory) {
                directories.push(directory.clone());
            }
        }
    }
    if !matches!(config.harness, HarnessKind::Claude | HarnessKind::Muse)
        && let Some(memory) = &config.project_memory
        && !directories.contains(&memory.root)
    {
        directories.push(memory.root.clone());
    }
    directories
}

/// [`acp_additional_directories`] plus the tool-cache directories the session
/// environment names. The ACP launch and the harness's own sandbox profile
/// both start from this one list, so they cannot disagree.
#[cfg(unix)]
fn acp_session_directories(
    config: &WorkerLaunchConfig,
    environment: &std::collections::BTreeMap<String, String>,
) -> Vec<PathBuf> {
    let mut directories = acp_additional_directories(config);
    tool_cache::extend_writable_directories(config.harness, environment, &mut directories);
    directories
}

#[cfg(unix)]
fn resolve_relative_worker_root(root: PathBuf, base: &Path) -> PathBuf {
    if root.is_relative() {
        base.join(root)
    } else {
        root
    }
}

#[cfg(unix)]
pub use unix::{
    SESSION_SETUP_GUIDANCE, attach_session_git_environment, configure_github_cli,
    lead_process_group, prepare_managed_harness, proxy, run_acp_supervisor, run_daemon,
    run_daemon_owned, seed_container_github_token,
};

#[cfg(unix)]
pub(crate) use unix::PreparationGate;

#[cfg(all(test, unix))]
pub(crate) use unix::{KimiTaskMonitor, record_runtime_event, run_relay_coordinator_with_verdict};
#[cfg(all(test, unix))]
pub(crate) use unix::{QuiesceAttempt, try_accept_quiesce};

#[cfg(not(unix))]
pub async fn run_daemon(
    _root: std::path::PathBuf,
    _config: WorkerLaunchConfig,
) -> anyhow::Result<()> {
    anyhow::bail!("target workers require Unix")
}

#[cfg(not(unix))]
pub async fn run_daemon_owned(
    _owner: &WorkerRootOwner,
    _config: WorkerLaunchConfig,
) -> anyhow::Result<()> {
    anyhow::bail!("target workers require Unix")
}

#[cfg(not(unix))]
pub async fn proxy(_root: std::path::PathBuf) -> anyhow::Result<()> {
    anyhow::bail!("target workers require Unix")
}

#[cfg(not(unix))]
pub async fn prepare_managed_harness(_config: WorkerLaunchConfig) -> anyhow::Result<()> {
    anyhow::bail!("managed target harnesses require Unix")
}

#[cfg(not(unix))]
pub async fn run_acp_supervisor(_spec: AcpSupervisorSpec) -> anyhow::Result<()> {
    anyhow::bail!("ACP supervision requires Unix")
}

#[cfg(test)]
mod startup_record_tests {
    use super::*;

    /// The controller reads this file to decide whether a worker that has not
    /// answered yet is still making progress, so the latest step and the order
    /// of the steps are the two things that must hold.
    #[test]
    fn the_startup_record_names_the_latest_step_and_keeps_the_order() {
        let root = tempfile::tempdir().unwrap();
        record_startup_step(root.path(), "start");
        record_startup_step(root.path(), "login-environment");
        record_startup_step(root.path(), "bind-socket");

        let record: serde_json::Value =
            serde_json::from_slice(&std::fs::read(root.path().join(WORKER_STARTUP_FILE)).unwrap())
                .unwrap();

        assert_eq!(record["step"], "bind-socket");
        assert_eq!(record["pid"], std::process::id());
        let steps: Vec<String> = record["steps"]
            .as_array()
            .unwrap()
            .iter()
            .map(|step| step["step"].as_str().unwrap().to_owned())
            .collect();
        assert_eq!(steps, ["start", "login-environment", "bind-socket"]);
        assert!(
            record["steps"][0]["at"]
                .as_str()
                .is_some_and(|at| !at.is_empty()),
            "every step carries when it happened: {record}"
        );
    }

    /// A breadcrumb must never be the reason a worker fails to start, so a
    /// root that is not there is silently skipped.
    #[test]
    fn recording_a_step_without_a_root_is_silent() {
        record_startup_step(
            std::path::Path::new("/definitely/not/a/worker/root"),
            "start",
        );
    }
}

#[cfg(all(test, unix))]
pub(crate) mod relay_tests;

#[cfg(unix)]
pub(crate) mod util_mcp;
