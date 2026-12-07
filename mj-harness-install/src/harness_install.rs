//! Exact, target-local harness installations, including container fallbacks.

use std::collections::BTreeMap;
use std::ffi::OsStr;
use std::fs::{File, OpenOptions};
use std::path::{Path, PathBuf};
#[cfg(test)]
use std::process::Command;
use std::time::{Duration, Instant};

use anyhow::{Context, Result, anyhow, bail, ensure};
use mj_core::config::{ExecutionPolicy, HarnessKind};
use mj_core::file_lock::FileLock;
use mj_core::harness_runtime::{
    GROK_VERSION, HarnessPin, KIMI_VERSION, LEASE_FILE, MANIFEST_FILE, ManagedHarnessManifest,
    NODE_MINIMUM_VERSION, NODE_VERSION, harness_node_minimum_version, harness_uses_node_runtime,
    managed_harness_cache_root, managed_harness_install_dir, managed_harness_manifest_matches,
    managed_node_cache_root, node_version_is_at_least, npm_bridge, pin,
};
use mj_core::remove_tree::{self, RemoveOutcome};
use mj_core::worker_launch::HarnessRuntimePolicy;

/// Report a best-effort tree removal without failing the caller. These caches
/// and staging trees are collected again by the next install or sweep, so a
/// tree that still has entries is left for that pass.
fn warn_leftover_tree(path: &Path, what: &str, result: std::io::Result<RemoveOutcome>) {
    match result {
        Ok(RemoveOutcome::Removed) => {}
        Ok(RemoveOutcome::Leftovers { path }) => tracing::warn!(
            path = %path.display(),
            "could not empty {what}; the next sweep will retry"
        ),
        Err(error) => tracing::warn!(
            path = %path.display(),
            %error,
            "could not remove {what}"
        ),
    }
}

const INSTALL_LOCK_FILE: &str = ".install.lock";
const INSTALL_LOCK_TIMEOUT: Duration = Duration::from_secs(15 * 60);
// Bounds a harness command that hangs, including version probes; a slow
// container start must not fail preparation, and the user can cancel it.
const HARNESS_COMMAND_TIMEOUT: Duration = Duration::from_secs(10 * 60);
const MANAGED_INSTALL_TIMEOUT: Duration = Duration::from_secs(15 * 60);
use crate::runtime_manifests::NODE_DIST_URL as DEFAULT_NODE_DIST_URL;
const ARTIFACT_DOWNLOAD_TIMEOUT: Duration = Duration::from_secs(10 * 60);
const MAX_ARTIFACT_BYTES: u64 = 512 * 1024 * 1024;
const MAX_ARTIFACT_REDIRECTS: usize = 10;

const CODEX_PACKAGE_JSON: &[u8] = include_bytes!("../assets/harnesses/codex/package.json");
const CODEX_PACKAGE_LOCK: &[u8] = include_bytes!("../assets/harnesses/codex/package-lock.json");
const CLAUDE_PACKAGE_JSON: &[u8] = include_bytes!("../assets/harnesses/claude/package.json");
const CLAUDE_PACKAGE_LOCK: &[u8] = include_bytes!("../assets/harnesses/claude/package-lock.json");
const MCODE_PACKAGE_JSON: &[u8] = include_bytes!("../assets/harnesses/mcode/package.json");
const MCODE_PACKAGE_LOCK: &[u8] = include_bytes!("../assets/harnesses/mcode/package-lock.json");
const DSH_PACKAGE_JSON: &[u8] = include_bytes!("../assets/harnesses/dsh/package.json");
const DSH_PACKAGE_LOCK: &[u8] = include_bytes!("../assets/harnesses/dsh/package-lock.json");

#[derive(Debug)]
pub struct ManagedHarness {
    pub command: PathBuf,
    pub args: Vec<String>,
    pub environment: BTreeMap<String, String>,
    /// The installed harness executable itself. For an adapter that is launched
    /// through a shell bootstrap, this is the native harness or ACP binary the
    /// bootstrap would exec; login fallbacks use it directly.
    pub entrypoint: PathBuf,
    /// The harness command-line program installed beside an ACP adapter.
    pub cli_entrypoint: PathBuf,
    pub lease_path: Option<PathBuf>,
    pub cache_root: Option<PathBuf>,
    _lease: Option<FileLock>,
    _managed_node: Option<ManagedNodeRuntime>,
}

/// A shared managed Node.js installation leased for the lifetime of an ACP
/// process. The lease prevents a corrupt-cache repair from replacing files
/// beneath a live session.
#[derive(Debug)]
pub struct ManagedNodeRuntime {
    path: PathBuf,
    lease_path: Option<PathBuf>,
    _lease: Option<FileLock>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum ManagedNodeHealth {
    Missing,
    Usable,
    Unusable(String),
}

impl ManagedNodeHealth {
    fn unusable_reason(&self) -> Option<&str> {
        match self {
            Self::Unusable(reason) => Some(reason),
            Self::Missing | Self::Usable => None,
        }
    }
}

impl ManagedNodeRuntime {
    pub fn path(&self) -> &Path {
        &self.path
    }

    pub fn lease_path(&self) -> Option<&Path> {
        self.lease_path.as_deref()
    }
}

pub fn spawn_gc_on(
    runtime: &tokio::runtime::Handle,
    root: PathBuf,
    harness: HarnessKind,
) -> mj_core::runtime::JoinHandle<()> {
    mj_core::runtime::spawn_on(runtime, async move {
        let mut interval = tokio::time::interval(std::time::Duration::from_secs(30));
        interval.tick().await;
        loop {
            interval.tick().await;
            let root = root.clone();
            let result = mj_core::runtime::spawn_blocking(move || {
                collect_obsolete_installs(&root.join(harness.id()), pin(harness).install_id)
            })
            .await;
            match result {
                Ok(Ok(())) => {}
                Ok(Err(error)) => {
                    tracing::warn!(%error, harness = harness.id(), "managed harness garbage collection failed");
                }
                Err(error) => {
                    tracing::error!(%error, harness = harness.id(), "managed harness garbage collection task failed");
                    return;
                }
            }
        }
    })
}

/// The launch [`locate`] selected for one harness.
#[derive(Debug)]
pub struct Located {
    pub command: PathBuf,
    pub args: Vec<String>,
    /// Variables the launch adds to the harness environment.
    pub environment: BTreeMap<String, String>,
    /// The harness or ACP executable the launch runs, when Mjolnir chose it.
    /// `None` for a target's own launch command, whose programs Mjolnir does
    /// not name.
    pub entrypoint: Option<PathBuf>,
    /// The harness command-line program beside that executable, under the
    /// same condition.
    pub cli_entrypoint: Option<PathBuf>,
    /// The managed installation the launch runs, which holds its lease.
    /// Always `None` under [`HarnessRuntimePolicy::Image`].
    pub managed: Option<ManagedHarness>,
}

impl Located {
    fn managed(managed: ManagedHarness) -> Self {
        Self {
            command: managed.command.clone(),
            args: managed.args.clone(),
            environment: managed.environment.clone(),
            entrypoint: Some(managed.entrypoint.clone()),
            cli_entrypoint: Some(managed.cli_entrypoint.clone()),
            managed: Some(managed),
        }
    }

    fn unchosen(command: &Path, args: &[String]) -> Self {
        Self {
            command: command.to_path_buf(),
            args: args.to_vec(),
            environment: BTreeMap::new(),
            entrypoint: None,
            cli_entrypoint: None,
            managed: None,
        }
    }
}

/// Select the harness launch for `policy`. This is the one place that decides
/// where a harness comes from; sessions, the model-discovery probe, `mj login`
/// and quota checks all ask it.
///
/// `environment` is already resolved: worker callers include the account's
/// login environment, while interactive login callers pass their terminal
/// environment. This function never starts a login shell. `command` and `args`
/// are the launch the controller described. A command
/// that is not Mjolnir's built-in launch ([`mj_core::harness_runtime::fallback_launch`]
/// or a bare npm bridge name) is the profile's own and is kept as given.
///
/// - [`HarnessRuntimePolicy::Managed`] runs the managed installation.
/// - [`HarnessRuntimePolicy::Ambient`] runs the target's bridge when it is
///   present and compatible, and otherwise the managed installation.
/// - [`HarnessRuntimePolicy::Image`] runs the image's pinned programs. A
///   missing or incompatible one is an error; nothing is installed and no
///   managed cache is consulted.
pub async fn locate(
    policy: HarnessRuntimePolicy,
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    command: &Path,
    args: &[String],
    environment: &BTreeMap<String, String>,
) -> Result<Located> {
    let bridge = npm_bridge(harness).filter(|bridge| bridge.matches_launcher(command, args));
    let built_in = bridge.is_some()
        || mj_core::harness_runtime::is_fallback_launch(harness, execution_policy, command, args);
    if matches!(harness, HarnessKind::Antigravity | HarnessKind::Dsh) && !built_in {
        return Ok(Located::unchosen(command, args));
    }
    let bridge = if built_in {
        npm_bridge(harness)
    } else {
        bridge
    };
    match policy {
        HarnessRuntimePolicy::Image if built_in => {
            locate_in_image(harness, execution_policy, environment).await
        }
        HarnessRuntimePolicy::Image => Ok(Located::unchosen(command, args)),
        HarnessRuntimePolicy::Managed => {
            resolve_with_environment(harness, execution_policy, environment)
                .await
                .map(Located::managed)
        }
        HarnessRuntimePolicy::Ambient if !built_in => Ok(Located::unchosen(command, args)),
        HarnessRuntimePolicy::Ambient if harness == HarnessKind::Antigravity => {
            if let Some(program) =
                crate::program_path::find_antigravity_program(environment).await?
                && antigravity_matches_pin(&program, environment).await?
            {
                return Ok(Located {
                    command: program.clone(),
                    args: native_acp_args(harness, execution_policy, environment)?,
                    environment: BTreeMap::from([(
                        "AGY_CLI_DISABLE_AUTO_UPDATE".into(),
                        "true".into(),
                    )]),
                    entrypoint: Some(program.clone()),
                    cli_entrypoint: Some(program),
                    managed: None,
                });
            }
            resolve_with_environment(harness, execution_policy, environment)
                .await
                .map(Located::managed)
        }
        HarnessRuntimePolicy::Ambient => {
            if let Some(bridge) = bridge {
                let search = environment.clone();
                let selected = mj_core::runtime::spawn_blocking(move || {
                    find_command(Path::new(bridge.command), &search)
                })
                .await
                .context("find target bridge task failed")?;
                let selected = match selected {
                    Err(error) if is_not_found(&error) => {
                        tracing::info!(harness = harness.id(), error = %format_args!("{error:#}"),
                            "target bridge disappeared during selection");
                        None
                    }
                    result => result?,
                };
                if let Some(selected) = selected
                    && compatible_bridge(harness, bridge, &selected, environment, policy).await?
                {
                    let mut located = Located::unchosen(&selected, &[]);
                    if harness == HarnessKind::Dsh {
                        located.environment =
                            mj_core::harness_runtime::dsh_launch_environment(environment)?;
                        located.entrypoint = Some(selected.clone());
                        located.cli_entrypoint = Some(selected);
                    }
                    return Ok(located);
                }
                tracing::info!(
                    harness = harness.id(),
                    "target bridge is missing or incompatible; preparing the pinned installation"
                );
            } else {
                let search = environment.clone();
                let available = mj_core::runtime::spawn_blocking(move || {
                    target_native_harness_is_available(harness, &search)
                })
                .await
                .context("find target-native harness task failed")??;
                if available {
                    return Ok(Located::unchosen(command, args));
                }
                tracing::info!(
                    harness = harness.id(),
                    "installing the pinned harness in the target instead of relying on missing image-provided tools"
                );
            }
            resolve_with_environment(harness, execution_policy, environment)
                .await
                .map(Located::managed)
        }
    }
}

fn native_acp_args(
    harness: HarnessKind,
    policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
) -> Result<Vec<String>> {
    let mut args: Vec<String> = harness
        .bridge_args(policy)
        .into_iter()
        .map(str::to_owned)
        .collect();
    args.extend(harness.home_cli_args_from_environment(environment)?);
    Ok(args)
}

async fn antigravity_matches_pin(
    program: &Path,
    environment: &BTreeMap<String, String>,
) -> Result<bool> {
    let mut command = tokio::process::Command::new(program);
    command
        .arg("--version")
        .env_clear()
        .envs(environment)
        .env("AGY_CLI_DISABLE_AUTO_UPDATE", "true");
    let output = mj_core::subprocess::capture(&mut command)
        .await
        .context("check target agy version")?;
    Ok(output.status.success()
        && String::from_utf8_lossy(&output.stdout).trim()
            == mj_core::harness_runtime::ANTIGRAVITY_VERSION)
}

/// The image's own programs for `harness`, by the names older daemon images
/// provided on `PATH`: the ACP bridge, the native harness the launch runs, and
/// the harness's command-line program.
fn image_programs(harness: HarnessKind) -> (&'static str, &'static str, &'static str) {
    match harness {
        HarnessKind::Codex => ("codex-acp", "codex-acp", "codex"),
        HarnessKind::Claude => ("claude-agent-acp", "claude-agent-acp", "claude"),
        HarnessKind::Muse => ("muse-acp", "muse", "muse"),
        HarnessKind::MuseNative => ("muse", "muse", "muse"),
        HarnessKind::Kimi => ("kimi", "kimi", "kimi"),
        HarnessKind::Grok => ("grok", "grok", "grok"),
        HarnessKind::OpenCode => ("opencode", "opencode", "opencode"),
        HarnessKind::Antigravity => ("agy", "agy", "agy"),
        HarnessKind::Dsh => ("dsh-acp", "dsh-acp", "dsh-acp"),
        HarnessKind::Mcode => ("mcode", "mcode", "mcode"),
    }
}

async fn locate_in_image(
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
) -> Result<Located> {
    let (bridge_name, entry_name, cli_name) = image_programs(harness);
    let missing = |name: &str| {
        anyhow!(
            "the daemon's image does not provide {name} for {}; this launch spec requires the harness bundled in the daemon image",
            harness.display_name()
        )
    };
    let search = environment.clone();
    let names = [bridge_name, entry_name, cli_name];
    let found = mj_core::runtime::spawn_blocking(move || {
        names
            .iter()
            .map(|name| find_command(Path::new(name), &search))
            .collect::<Result<Vec<_>>>()
    })
    .await
    .context("find the image's harness programs task failed")??;
    let [bridge, entrypoint, cli] =
        <[Option<PathBuf>; 3]>::try_from(found).expect("three programs were looked up");
    let bridge = bridge.ok_or_else(|| missing(bridge_name))?;
    let entrypoint = entrypoint.ok_or_else(|| missing(entry_name))?;
    let cli = cli.ok_or_else(|| missing(cli_name))?;
    if let Some(npm) = npm_bridge(harness)
        && !compatible_bridge(
            harness,
            npm,
            &bridge,
            environment,
            HarnessRuntimePolicy::Image,
        )
        .await?
    {
        bail!(
            "the daemon's image carries an incompatible bridge {} for {}; it needs {} {}",
            bridge.display(),
            harness.display_name(),
            npm.package,
            npm.version
        );
    }
    let (command, args) = match harness {
        HarnessKind::Codex | HarnessKind::Claude | HarnessKind::Muse | HarnessKind::Dsh => {
            (bridge, Vec::new())
        }
        // OpenCode imports the session's staged logins before its ACP server
        // starts, as the managed launch does.
        HarnessKind::OpenCode => (
            PathBuf::from("sh"),
            vec![
                "-c".to_owned(),
                format!(
                    "opencode=\"$1\"; {}",
                    mj_core::harness_runtime::opencode_acp_script()
                ),
                "mj-opencode".to_owned(),
                bridge.to_string_lossy().into_owned(),
            ],
        ),
        HarnessKind::Antigravity => {
            ensure!(
                antigravity_matches_pin(&bridge, environment).await?,
                "the daemon's image must provide agy {} for this launch spec",
                mj_core::harness_runtime::ANTIGRAVITY_VERSION
            );
            (
                bridge,
                native_acp_args(harness, execution_policy, environment)?,
            )
        }
        HarnessKind::Kimi | HarnessKind::Grok | HarnessKind::Mcode | HarnessKind::MuseNative => (
            bridge,
            native_acp_args(harness, execution_policy, environment)?,
        ),
    };
    Ok(Located {
        command,
        args,
        environment: if harness == HarnessKind::Dsh {
            mj_core::harness_runtime::dsh_launch_environment(environment)?
        } else if harness == HarnessKind::Antigravity {
            BTreeMap::from([("AGY_CLI_DISABLE_AUTO_UPDATE".into(), "true".into())])
        } else {
            BTreeMap::new()
        },
        entrypoint: Some(entrypoint),
        cli_entrypoint: Some(cli),
        managed: None,
    })
}

/// Check the selected bridge version where worker-side protocol handling
/// requires the exact pin.
async fn compatible_bridge(
    harness: HarnessKind,
    bridge: mj_core::harness_runtime::NpmBridge,
    selected: &Path,
    environment: &BTreeMap<String, String>,
    policy: HarnessRuntimePolicy,
) -> Result<bool> {
    if !matches!(
        harness,
        HarnessKind::Codex | HarnessKind::Claude | HarnessKind::Dsh
    ) {
        return Ok(true);
    }
    // The version probe needs no session or home files. Use a stable cwd so
    // a missing HOME cannot look like a missing executable or interpreter.
    let cwd = Path::new("/");
    let mut probe = tokio::process::Command::new(selected);
    probe
        .arg("--version")
        .current_dir(cwd)
        .env_clear()
        .envs(environment);
    let mut spawned = false;
    let output = mj_core::subprocess::run_bounded_observed(
        &mut probe,
        64 * 1024,
        HARNESS_COMMAND_TIMEOUT,
        |_| spawned = true,
    )
    .await
    .with_context(|| {
        format!(
            "check installed {} bridge version at {} in working directory {}",
            harness.display_name(),
            selected.display(),
            cwd.display()
        )
    });
    let output = match output {
        Err(error)
            if policy == HarnessRuntimePolicy::Ambient && !spawned && is_not_found(&error) =>
        {
            tracing::info!(error = %format_args!("{error:#}"), "target bridge could not start");
            return Ok(false);
        }
        result => result?,
    };
    if harness == HarnessKind::Dsh {
        return Ok(output.status.success()
            && mj_core::harness_runtime::dsh_acp_version_supported(&String::from_utf8_lossy(
                &output.stdout,
            )));
    }
    let expected = if harness == HarnessKind::Claude {
        bridge.version.to_owned()
    } else {
        format!("{} {}", bridge.package, bridge.version)
    };
    Ok(output.status.success()
        && String::from_utf8_lossy(&output.stdout).trim_end_matches('\n') == expected)
}

fn is_not_found(error: &anyhow::Error) -> bool {
    error
        .downcast_ref::<std::io::Error>()
        .is_some_and(|cause| cause.kind() == std::io::ErrorKind::NotFound)
}

/// Whether the target carries the native harness its built-in launch script
/// looks for.
fn target_native_harness_is_available(
    harness: HarnessKind,
    environment: &BTreeMap<String, String>,
) -> Result<bool> {
    let home = environment.get("HOME").map(Path::new);
    let command = match harness {
        HarnessKind::Kimi => "kimi",
        HarnessKind::Grok => "grok",
        HarnessKind::OpenCode => "opencode",
        HarnessKind::MuseNative => "muse",
        HarnessKind::Codex
        | HarnessKind::Claude
        | HarnessKind::Muse
        | HarnessKind::Dsh
        | HarnessKind::Antigravity
        | HarnessKind::Mcode => {
            return Ok(false);
        }
    };
    if !environment.contains_key("PATH") {
        return Ok(false);
    }
    if find_command(Path::new(command), environment)?.is_some() {
        return Ok(true);
    }
    let home_suffix = match harness {
        HarnessKind::Kimi => Some(Path::new(".kimi-code/bin/kimi")),
        HarnessKind::OpenCode => Some(Path::new(".opencode/bin/opencode")),
        HarnessKind::MuseNative => Some(Path::new(".local/bin/muse")),
        _ => None,
    };
    if let (Some(home), Some(suffix)) = (home, home_suffix)
        && entrypoint_is_executable(&home.join(suffix))
    {
        return Ok(true);
    }
    if harness == HarnessKind::Grok {
        for home in [
            environment
                .get("GROK_HOME")
                .filter(|value| !value.is_empty())
                .map(PathBuf::from),
            home.map(|home| home.join(".grok")),
        ]
        .into_iter()
        .flatten()
        {
            if entrypoint_is_executable(&home.join("bin/grok")) {
                return Ok(true);
            }
        }
    }
    Ok(false)
}

/// The executable `command` names on the environment's `PATH`, canonicalized.
pub fn find_command(
    command: &Path,
    environment: &BTreeMap<String, String>,
) -> Result<Option<PathBuf>> {
    let Some(selected) = find_command_path(command, environment)? else {
        return Ok(None);
    };
    let selected = std::path::absolute(&selected)
        .with_context(|| format!("make runtime command {} absolute", selected.display()))?;
    selected
        .canonicalize()
        .map(Some)
        .with_context(|| format!("resolve selected runtime command {}", selected.display()))
}

/// [`find_command`] without resolving symbolic links.
pub fn find_command_path(
    command: &Path,
    environment: &BTreeMap<String, String>,
) -> Result<Option<PathBuf>> {
    let selected = if command.is_absolute() {
        command.to_path_buf()
    } else {
        ensure!(
            command.components().count() == 1,
            "relative runtime command is ambiguous"
        );
        let selected = std::env::split_paths(
            environment
                .get("PATH")
                .context("runtime PATH is unavailable")?,
        )
        .map(|directory| directory.join(command))
        .find(|path| entrypoint_is_executable(path));
        let Some(selected) = selected else {
            return Ok(None);
        };
        selected
    };
    if !entrypoint_is_executable(&selected) {
        return Ok(None);
    }
    Ok(Some(selected))
}

#[cfg(test)]
fn resolve_at(
    root: &Path,
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
) -> Result<ManagedHarness> {
    tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .context("build managed harness test runtime")?
        .block_on(resolve_at_async(
            root,
            harness,
            execution_policy,
            environment,
        ))
}

/// Install or reuse the exact managed harness for `kind` from a fully
/// resolved environment. It does not start the account's login shell; the
/// caller already merged the login environment into `environment`.
async fn resolve_with_environment(
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
) -> Result<ManagedHarness> {
    match managed_harness_cache_root(
        environment.get("XDG_CACHE_HOME").map(OsStr::new),
        environment.get("HOME").map(OsStr::new),
    ) {
        Ok(root) => resolve_at_async(&root, harness, execution_policy, environment).await,
        Err(cache_error) => {
            let mut environment = environment.clone();
            let mut managed_node = if harness_uses_node_runtime(harness) {
                ensure_node_runtime_for(harness, &mut environment).await?
            } else {
                None
            };
            match try_baked_harness(harness, execution_policy, &environment, &mut managed_node)? {
                Some(baked) => Ok(baked),
                None => Err(cache_error),
            }
        }
    }
}

async fn resolve_at_async(
    root: &Path,
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
) -> Result<ManagedHarness> {
    let mut environment = environment.clone();
    let mut managed_node = if harness_uses_node_runtime(harness) {
        ensure_node_runtime_for(harness, &mut environment).await?
    } else {
        None
    };
    let selected = pin(harness);
    let install = managed_harness_install_dir(root, harness);
    if !complete_install(&install, harness, selected)?
        && let Some(baked) =
            try_baked_harness(harness, execution_policy, &environment, &mut managed_node)?
    {
        return Ok(baked);
    }
    let harness_root = root.join(harness.id());
    std::fs::create_dir_all(&harness_root)
        .with_context(|| format!("create managed {} cache", harness.display_name()))?;
    let install_lock = open_lock(&harness_root.join(INSTALL_LOCK_FILE))?;
    let install_lock = lock_file(install_lock, false, "managed harness installer").await?;
    remove_abandoned_staging(&harness_root)?;

    let install = managed_harness_install_dir(root, harness);
    if !complete_install(&install, harness, selected)? {
        if let Some(baked) =
            try_baked_harness(harness, execution_policy, &environment, &mut managed_node)?
        {
            drop(install_lock);
            return Ok(baked);
        }
        if install.exists() {
            let lease = open_lock(&install.join(LEASE_FILE))?;
            let _lease = match lease.try_lock() {
                Ok(()) => FileLock::new(lease),
                Err(std::fs::TryLockError::WouldBlock) => bail!(
                    "managed harness repair deferred: {} is still in use",
                    install.display()
                ),
                Err(std::fs::TryLockError::Error(error)) => {
                    return Err(error).context("lock invalid managed harness for repair");
                }
            };
            set_aside_incomplete(&harness_root, &install, "managed harness")?;
        }
        install_into(&harness_root, &install, harness, selected, &environment).await?;
    }
    gc_harness_root(&harness_root, selected.install_id)?;

    let lease_path = install.join(LEASE_FILE);
    let lease = open_lock(&lease_path)?;
    let lease = lock_file(lease, true, "managed harness lease").await?;
    drop(install_lock);

    build_managed_harness(
        &install,
        harness,
        execution_policy,
        &environment,
        managed_node,
        Some(lease_path),
        Some(root.to_path_buf()),
        Some(lease),
    )
}

fn try_baked_harness(
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
    managed_node: &mut Option<ManagedNodeRuntime>,
) -> Result<Option<ManagedHarness>> {
    let Some(root) = baked_harness_store_root(environment) else {
        return Ok(None);
    };
    let baked = mj_core::harness_runtime::baked_harness_install_dir(&root, harness);
    if !complete_install(&baked, harness, pin(harness))? {
        return Ok(None);
    }
    build_managed_harness(
        &baked,
        harness,
        execution_policy,
        environment,
        managed_node.take(),
        None,
        None,
        None,
    )
    .map(Some)
}

#[allow(clippy::too_many_arguments)]
fn build_managed_harness(
    install: &Path,
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    environment: &BTreeMap<String, String>,
    managed_node: Option<ManagedNodeRuntime>,
    lease_path: Option<PathBuf>,
    cache_root: Option<PathBuf>,
    lease: Option<FileLock>,
) -> Result<ManagedHarness> {
    let selected = pin(harness);
    let mut launch_environment = BTreeMap::new();
    if harness == HarnessKind::Dsh {
        launch_environment.extend(mj_core::harness_runtime::dsh_launch_environment(
            environment,
        )?);
    }
    if managed_node.is_some() {
        launch_environment.insert(
            "PATH".into(),
            environment
                .get("PATH")
                .cloned()
                .context("managed Node runtime did not produce PATH")?,
        );
    }
    // The managed Muse install provides only the native server; the adapter
    // itself comes from its pinned npm package.
    if harness == HarnessKind::Muse {
        launch_environment.insert(
            "MUSE_CLI".into(),
            install
                .join(selected.entrypoint)
                .to_string_lossy()
                .into_owned(),
        );
    }
    let cli_entrypoint = install.join(selected.cli_entrypoint);
    // Point each bridge at the separately pinned CLI.
    let cli_override = match harness {
        HarnessKind::Codex => Some("CODEX_PATH"),
        HarnessKind::Claude => Some("CLAUDE_CODE_EXECUTABLE"),
        _ => None,
    };
    if let Some(variable) = cli_override {
        launch_environment.insert(
            variable.into(),
            cli_entrypoint.to_string_lossy().into_owned(),
        );
    }
    // The pinned installation is not the release channel, so its downloader
    // must never fetch a replacement under a running session.
    if harness == HarnessKind::OpenCode {
        launch_environment.insert("OPENCODE_DISABLE_AUTOUPDATE".into(), "1".into());
    }
    if harness == HarnessKind::Antigravity {
        launch_environment.insert("AGY_CLI_DISABLE_AUTO_UPDATE".into(), "true".into());
    }
    // Muse launches its adapter the way the other npm bridges do: the target's
    // own `muse-acp` when present, otherwise npx fetches the pinned package.
    let (command, args) = if harness == HarnessKind::Muse
        && entrypoint_is_executable(&install.join("node_modules/.bin/muse-acp"))
    {
        (install.join("node_modules/.bin/muse-acp"), Vec::new())
    } else if harness == HarnessKind::Muse {
        let bridge = npm_bridge(harness).expect("Muse installs its adapter from npm");
        (
            PathBuf::from("sh"),
            vec!["-c".to_owned(), bridge.bootstrap_script()],
        )
    } else if harness == HarnessKind::OpenCode {
        // OpenCode imports the session's staged logins before its ACP server
        // starts; the script replaces itself with the pinned executable.
        (
            PathBuf::from("sh"),
            vec![
                "-c".to_owned(),
                format!(
                    "opencode=\"$1\"; {}",
                    mj_core::harness_runtime::opencode_acp_script()
                ),
                "mj-opencode".to_owned(),
                install
                    .join(selected.entrypoint)
                    .to_string_lossy()
                    .into_owned(),
            ],
        )
    } else {
        (
            install.join(selected.entrypoint),
            native_acp_args(harness, execution_policy, environment)?,
        )
    };
    Ok(ManagedHarness {
        command,
        args,
        environment: launch_environment,
        entrypoint: install.join(selected.entrypoint),
        cli_entrypoint,
        lease_path,
        cache_root,
        _lease: lease,
        _managed_node: managed_node,
    })
}

async fn lock_file(file: File, shared: bool, purpose: &str) -> Result<FileLock> {
    let started = Instant::now();
    let cancellation = mj_core::subprocess::preparation_cancellation();
    loop {
        if cancellation.is_cancelled() {
            return Err(mj_core::subprocess::PreparationCancelled.into());
        }
        let result = if shared {
            file.try_lock_shared()
        } else {
            file.try_lock()
        };
        match result {
            Ok(()) => return Ok(FileLock::new(file)),
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error).with_context(|| format!("lock {purpose}"));
            }
            Err(std::fs::TryLockError::WouldBlock) => {}
        }
        if started.elapsed() >= INSTALL_LOCK_TIMEOUT {
            bail!(
                "timed out after {} seconds waiting to lock {purpose}",
                INSTALL_LOCK_TIMEOUT.as_secs()
            );
        }
        tokio::select! {
            _ = tokio::time::sleep(Duration::from_millis(25)) => {},
            _ = cancellation.cancelled() => return Err(mj_core::subprocess::PreparationCancelled.into()),
        }
    }
}

/// Delete the staging and set-aside directories earlier installers and repairs
/// left in `harness_root`. The caller holds the install lock, so no installer
/// is still writing into them. A directory that will not go is reported and
/// retried by the next resolution; it must not block a launch, because
/// nothing but this sweep ever looks at it.
fn remove_abandoned_staging(harness_root: &Path) -> Result<()> {
    // Collect before deleting: unlinking during the streaming readdir shifts
    // offsets on fuse-overlayfs and can skip later abandoned installs.
    let entries = std::fs::read_dir(harness_root)
        .with_context(|| format!("scan managed harness staging in {}", harness_root.display()))?
        .collect::<std::result::Result<Vec<_>, _>>()?;
    for entry in entries {
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if !name.starts_with(".install-") || !entry.file_type()?.is_dir() {
            continue;
        }
        let path = entry.path();
        warn_leftover_tree(
            &path,
            "abandoned harness staging",
            remove_tree::remove_dir_all(&path),
        );
    }
    Ok(())
}

/// Take an unusable installation out of the way so a fresh one can be
/// published at `install`. The caller holds the install lock and the
/// installation's exclusive lease, so no session runs from it and no installer
/// writes into it. The directory is renamed to a unique sibling that
/// [`remove_abandoned_staging`] owns, then deleted; `rename` is atomic, so
/// nothing else that still names `install` (an older release's collector, for
/// one) can reach the tree being deleted. A directory that cannot be deleted
/// now is left for the next sweep.
fn set_aside_incomplete(parent: &Path, install: &Path, what: &str) -> Result<()> {
    let aside = tempfile::Builder::new()
        .prefix(".install-abandoned-")
        .tempdir_in(parent)
        .with_context(|| format!("create set-aside directory in {}", parent.display()))?
        .keep();
    std::fs::rename(install, &aside).with_context(|| {
        format!(
            "set aside incomplete {what} {} as {}",
            install.display(),
            aside.display()
        )
    })?;
    warn_leftover_tree(
        &aside,
        &format!("incomplete {what}"),
        remove_tree::remove_dir_all(&aside),
    );
    Ok(())
}

async fn install_into(
    harness_root: &Path,
    final_path: &Path,
    harness: HarnessKind,
    selected: HarnessPin,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    let staging = tempfile::Builder::new()
        .prefix(".install-")
        .tempdir_in(harness_root)
        .with_context(|| format!("create staging directory in {}", harness_root.display()))?;
    match harness {
        HarnessKind::Codex => {
            install_npm(
                staging.path(),
                CODEX_PACKAGE_JSON,
                CODEX_PACKAGE_LOCK,
                harness,
                environment,
            )
            .await?
        }
        HarnessKind::Claude => {
            install_npm(
                staging.path(),
                CLAUDE_PACKAGE_JSON,
                CLAUDE_PACKAGE_LOCK,
                harness,
                environment,
            )
            .await?
        }
        HarnessKind::Kimi => install_kimi(staging.path(), environment).await?,
        HarnessKind::Grok => install_grok(staging.path(), environment).await?,
        HarnessKind::Muse | HarnessKind::MuseNative => {
            install_muse_binary(staging.path(), environment).await?
        }
        HarnessKind::OpenCode => install_opencode(staging.path(), environment).await?,
        HarnessKind::Antigravity => install_antigravity(staging.path(), environment).await?,
        HarnessKind::Mcode => {
            install_npm(
                staging.path(),
                MCODE_PACKAGE_JSON,
                MCODE_PACKAGE_LOCK,
                harness,
                environment,
            )
            .await?
        }
        HarnessKind::Dsh => {
            install_npm(
                staging.path(),
                DSH_PACKAGE_JSON,
                DSH_PACKAGE_LOCK,
                harness,
                environment,
            )
            .await?
        }
    }
    relativize_internal_links(staging.path(), staging.path())?;
    let installing = || format!("install managed {} package", harness.display_name());
    validate_entrypoint(staging.path(), selected, harness).with_context(installing)?;
    if matches!(
        harness,
        HarnessKind::Codex | HarnessKind::Claude | HarnessKind::Dsh
    ) {
        let cli = staging.path().join(selected.cli_entrypoint);
        let mut probe = tokio::process::Command::new(&cli);
        probe
            .arg("--version")
            .current_dir(staging.path())
            .env_clear()
            .envs(environment);
        run_bounded_checked(
            &mut probe,
            &format!(
                "verify pinned {} CLI {} after npm package installation",
                harness.display_name(),
                cli.display()
            ),
            HARNESS_COMMAND_TIMEOUT,
        )
        .await?;
    }
    open_lock(&staging.path().join(LEASE_FILE))?;
    let manifest = ManagedHarnessManifest::for_install(harness, selected.install_id);
    let body = serde_json::to_vec_pretty(&manifest)?;
    // The receipt goes in before the rename: a published directory is always
    // complete, so nothing can observe or collect a half-installed tree.
    mj_core::config::atomic_write(&staging.path().join(MANIFEST_FILE), &body)?;
    let staging_path = staging.keep();
    match std::fs::rename(&staging_path, final_path) {
        Ok(()) => validate_entrypoint(final_path, selected, harness)
            .context("validate relocated managed harness"),
        Err(error) if final_path.exists() => {
            warn_leftover_tree(
                &staging_path,
                "losing harness staging",
                remove_tree::remove_dir_all(&staging_path),
            );
            if complete_install(final_path, harness, selected)? {
                Ok(())
            } else {
                Err(error)
                    .with_context(|| format!("publish managed harness {}", final_path.display()))
            }
        }
        Err(error) => {
            Err(error).with_context(|| format!("publish managed harness {}", final_path.display()))
        }
    }
}

/// Installer-generated absolute links inside staging must survive its rename.
/// Do not follow directory links or rewrite links to external tools.
fn relativize_internal_links(root: &Path, directory: &Path) -> Result<()> {
    // Replacing links while the parent readdir is streaming can shift offsets on
    // fuse-overlayfs; snapshot this level first.
    let entries = std::fs::read_dir(directory)?.collect::<std::result::Result<Vec<_>, _>>()?;
    for entry in entries {
        let path = entry.path();
        let kind = entry.file_type()?;
        if kind.is_dir() {
            relativize_internal_links(root, &path)?;
        } else if kind.is_symlink() {
            let target = std::fs::read_link(&path)?;
            if target.is_absolute()
                && let Ok(target) = target.strip_prefix(root)
            {
                let parent = directory.strip_prefix(root)?;
                let mut relative = PathBuf::new();
                for _ in parent.components() {
                    relative.push("..");
                }
                relative.push(target);
                std::fs::remove_file(&path)?;
                std::os::unix::fs::symlink(relative, &path)
                    .with_context(|| format!("relocate managed harness link {}", path.display()))?;
            }
        }
    }
    Ok(())
}

async fn install_npm(
    staging: &Path,
    package_json: &[u8],
    package_lock: &[u8],
    harness: HarnessKind,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    std::fs::write(staging.join("package.json"), package_json)
        .context("write managed harness package.json")?;
    std::fs::write(staging.join("package-lock.json"), package_lock)
        .context("write managed harness package-lock.json")?;
    let npm_cache = tempfile::Builder::new()
        .prefix(".install-npm-cache-")
        .tempdir_in(staging.parent().unwrap_or(staging))?;
    let mut command = tokio::process::Command::new("npm");
    command
        .args(["ci", "--omit=dev", "--no-audit", "--no-fund", "--cache"])
        .arg(npm_cache.path())
        .current_dir(staging)
        .env_clear()
        .envs(environment)
        .env("npm_config_cache", npm_cache.path());
    run_bounded_checked(
        &mut command,
        "install exact managed npm harness",
        MANAGED_INSTALL_TIMEOUT,
    )
    .await?;
    let mut npm_environment = environment.clone();
    npm_environment.insert(
        "npm_config_cache".into(),
        npm_cache.path().to_string_lossy().into_owned(),
    );
    verify_install_scripts_ran(staging, harness, &npm_environment).await
}

/// npm 12 and later refuse dependency install scripts unless the package is
/// listed in the root `allowScripts` field. A refused script is only a warning,
/// so report it before probing the CLI, which may still be the package's
/// "not installed" stub.
async fn verify_install_scripts_ran(
    staging: &Path,
    harness: HarnessKind,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    let mut command = tokio::process::Command::new("npm");
    command
        .args(["install-scripts", "ls", "--json"])
        .current_dir(staging)
        .env_clear()
        .envs(environment);
    let output =
        mj_core::subprocess::run_bounded(&mut command, 1024 * 1024, HARNESS_COMMAND_TIMEOUT)
            .await
            .context("read managed harness install-script status")?;
    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    if !output.status.success() {
        // npm versions that do not gate install scripts have no such command.
        if stderr.contains("Unknown command") || stdout.contains("Unknown command") {
            return Ok(());
        }
        return Err(anyhow!(
            "read managed harness install-script status failed: {}",
            output_summary(&output)
        ));
    }
    let pending =
        pending_install_scripts(&stdout).context("read managed harness install-script status")?;
    if pending.is_empty() {
        return Ok(());
    }
    bail!(
        "managed {} npm package installation skipped install scripts for {} because the bundled allowScripts policy did not approve them",
        harness.display_name(),
        pending.join(", "),
    )
}

/// Collect the `pkg@version` keys npm reports as waiting for approval.
fn pending_install_scripts(stdout: &str) -> Result<Vec<String>> {
    let status: serde_json::Value = serde_json::from_str(stdout)?;
    let groups = match &status {
        serde_json::Value::Object(object) => object
            .get("allowScripts")
            .and_then(serde_json::Value::as_array)
            .cloned()
            .unwrap_or_default(),
        serde_json::Value::Array(groups) => groups.clone(),
        _ => bail!("unexpected install-script status"),
    };
    let mut pending = Vec::new();
    for changes in groups
        .iter()
        .filter_map(|group| group.get("changes").and_then(serde_json::Value::as_array))
    {
        for change in changes {
            if change.get("change").and_then(serde_json::Value::as_str) == Some("pending")
                && let Some(key) = change.get("key").and_then(serde_json::Value::as_str)
            {
                pending.push(key.to_owned());
            }
        }
    }
    Ok(pending)
}

/// The Linux artifacts are static musl builds, verified to have no ELF program
/// interpreter. They run on glibc and musl targets regardless of the worker's
/// own compilation target. Metadata acquisition also verified Google's SHA-512.
async fn install_antigravity(staging: &Path, environment: &BTreeMap<String, String>) -> Result<()> {
    let metadata = crate::runtime_manifests::manifest("antigravity")?;
    install_antigravity_from_metadata(staging, environment, &metadata).await
}

async fn install_antigravity_from_metadata(
    staging: &Path,
    environment: &BTreeMap<String, String>,
    metadata: &serde_json::Value,
) -> Result<()> {
    ensure!(
        metadata["version"] == mj_core::harness_runtime::ANTIGRAVITY_VERSION,
        "Antigravity download metadata does not match the managed runtime pin"
    );
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let artifact = crate::runtime_manifests::artifact_from_metadata("antigravity", metadata, &key)?;
    let archive = staging.join("agy.tar.gz");
    download_verified_async(
        artifact.url.as_str(),
        &archive,
        artifact.sha256.as_str(),
        environment,
    )
    .await?;
    let bin = staging.join("bin");
    std::fs::create_dir_all(&bin)?;
    let executable = bin.join("agy");
    let archive_for_extract = archive.clone();
    let output = executable.clone();
    let cancellation = mj_core::subprocess::preparation_cancellation();
    mj_core::runtime::spawn_blocking(move || {
        extract_archive_file(
            &archive_for_extract,
            Path::new("antigravity"),
            &output,
            &cancellation,
        )
    })
    .await
    .context("Antigravity extraction task failed")??;
    std::fs::remove_file(archive)?;
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(executable, std::fs::Permissions::from_mode(0o755))?;
    Ok(())
}

/// Install the native Muse server a managed Muse session drives, for either
/// ACP adapter. The `@brokkai/muse-acp` adapter comes from its pinned npm
/// package and carries the adapter only; the `muse` executable keeps its own
/// verified download. The native adapter runs that executable directly.
async fn install_muse_binary(staging: &Path, environment: &BTreeMap<String, String>) -> Result<()> {
    use mj_core::harness_runtime::MUSE_VERSION;
    let metadata: serde_json::Value = crate::runtime_manifests::manifest("muse")?;
    anyhow::ensure!(
        metadata["muse_version"] == MUSE_VERSION,
        "Muse download metadata does not match the managed runtime pin"
    );
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let artifact = crate::runtime_manifests::artifact_from_metadata("muse", &metadata, &key)?;
    let bin = staging.join("bin");
    std::fs::create_dir_all(&bin)?;
    let url = artifact.url;
    let muse = bin.join("muse");
    download_verified_async(&url, &muse, &artifact.sha256, environment).await?;
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&muse, std::fs::Permissions::from_mode(0o755))?;
    Ok(())
}

/// Install the pinned OpenCode release from the per-platform npm package its
/// official installer downloads. OpenCode 2 publishes no other archive: each
/// `@opencode/cli-<target>` tarball holds the executable at
/// `package/bin/opencode`.
async fn install_opencode(staging: &Path, environment: &BTreeMap<String, String>) -> Result<()> {
    use mj_core::harness_runtime::OPENCODE_VERSION;
    let metadata: serde_json::Value = crate::runtime_manifests::manifest("opencode")?;
    anyhow::ensure!(
        metadata["version"] == OPENCODE_VERSION,
        "OpenCode download metadata does not match the managed runtime pin"
    );
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let artifact = crate::runtime_manifests::artifact_from_metadata("opencode", &metadata, &key)?;
    let file = "opencode.tgz";
    let url = artifact.url;
    let archive = staging.join(file);
    download_verified_async(&url, &archive, &artifact.sha256, environment).await?;
    let entrypoint = staging.join("opencode");
    let archive_for_extract = archive.clone();
    let entrypoint_for_extract = entrypoint.clone();
    let cancellation = mj_core::subprocess::preparation_cancellation();
    mj_core::runtime::spawn_blocking(move || {
        extract_archive_file(
            &archive_for_extract,
            Path::new("package/bin/opencode"),
            &entrypoint_for_extract,
            &cancellation,
        )
    })
    .await
    .context("OpenCode extraction task failed")??;
    std::fs::remove_file(&archive)?;
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&entrypoint, std::fs::Permissions::from_mode(0o755))?;
    Ok(())
}

/// Extraction runs on a blocking thread that cancellation cannot interrupt, so
/// the installer awaits it and it checks `cancellation` between entries (and
/// between chunks of one file): staging and the install lock are released only
/// after the writer has stopped. One entry or chunk is written to completion.
fn extract_archive_file(
    archive: &Path,
    wanted: &Path,
    destination: &Path,
    cancellation: &tokio_util::sync::CancellationToken,
) -> Result<()> {
    let archive_file =
        File::open(archive).with_context(|| format!("open archive {}", archive.display()))?;
    let decoder = flate2::read::GzDecoder::new(archive_file);
    let mut tar_archive = tar::Archive::new(decoder);
    let archive_name = archive.to_path_buf();
    for entry in tar_archive
        .entries()
        .with_context(|| format!("read archive {}", archive_name.display()))?
    {
        if cancellation.is_cancelled() {
            return Err(
                anyhow::Error::from(mj_core::subprocess::PreparationCancelled)
                    .context("while extracting"),
            );
        }
        let mut entry =
            entry.with_context(|| format!("read archive {}", archive_name.display()))?;
        let path = entry
            .path()
            .with_context(|| format!("read entry path in {}", archive_name.display()))?
            .into_owned();
        if path == wanted {
            anyhow::ensure!(
                entry.header().entry_type().is_file(),
                "archive entry {} is not a regular file",
                wanted.display()
            );
            entry.unpack(destination).with_context(|| {
                format!("extract {} to {}", wanted.display(), destination.display())
            })?;
            return Ok(());
        }
    }
    bail!(
        "archive {} did not contain {}",
        archive_name.display(),
        wanted.display()
    )
}

async fn download_verified_async(
    url: &str,
    destination: &Path,
    expected: &str,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    let cancellation = mj_core::subprocess::preparation_cancellation();
    if cancellation.is_cancelled() {
        return Err(mj_core::subprocess::PreparationCancelled.into());
    }
    let work = async {
        download_verified_inner(url, destination, environment).await?;
        // Hashing reads the whole artifact; keep it off the async workers,
        // which also serve the daemon's clients. It only reads, so a
        // cancellation that abandons it is safe.
        let path = destination.to_owned();
        let actual = mj_core::runtime::spawn_blocking(move || mj_core::hex::file_sha256(&path))
            .await
            .context("hash downloaded artifact task failed")??;
        anyhow::ensure!(
            actual == expected,
            "harness runtime checksum mismatch for {}: expected {expected}, got {actual}",
            destination.display()
        );
        Ok(())
    };
    let result = tokio::select! {
        result = work => result,
        _ = cancellation.cancelled() => Err(anyhow::Error::from(mj_core::subprocess::PreparationCancelled)),
    };
    if result.is_err() {
        let _ = std::fs::remove_file(destination);
    }
    result
}

async fn download_verified_inner(
    url: &str,
    destination: &Path,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    let parsed = url::Url::parse(url).with_context(|| format!("parse artifact URL {url:?}"))?;
    anyhow::ensure!(
        artifact_url_is_allowed(&parsed),
        "artifact downloads require HTTPS: {url}"
    );
    let _ = rustls::crypto::ring::default_provider().install_default();
    let mut builder = reqwest::Client::builder()
        .user_agent(concat!("mj/", env!("CARGO_PKG_VERSION")))
        .connect_timeout(Duration::from_secs(30))
        .timeout(ARTIFACT_DOWNLOAD_TIMEOUT)
        .https_only(!cfg!(test))
        .redirect(artifact_redirect_policy());
    for name in ["HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"] {
        if let Some(proxy) = environment.get(name).filter(|value| !value.is_empty()) {
            let mut proxy = reqwest::Proxy::all(proxy)
                .with_context(|| format!("configure artifact download proxy from {name}"))?;
            if let Some(no_proxy) = environment
                .get("NO_PROXY")
                .or_else(|| environment.get("no_proxy"))
                .and_then(|value| reqwest::NoProxy::from_string(value))
            {
                proxy = proxy.no_proxy(Some(no_proxy));
            }
            builder = builder.proxy(proxy);
            break;
        }
    }
    let client = builder.build().context("build artifact HTTP client")?;
    let mut response = client
        .get(url)
        .send()
        .await
        // reqwest's errors carry the final URL after redirects, which can be a
        // signed URL with a token in its query; `url` is our validated one.
        .map_err(reqwest::Error::without_url)
        .with_context(|| format!("request artifact {url}"))?
        .error_for_status()
        .map_err(reqwest::Error::without_url)
        .with_context(|| format!("download artifact {url}"))?;
    if response
        .content_length()
        .is_some_and(|length| length > MAX_ARTIFACT_BYTES)
    {
        bail!(
            "artifact {url} is larger than the {} byte download limit",
            MAX_ARTIFACT_BYTES
        );
    }
    let mut file = tokio::fs::File::create(destination)
        .await
        .with_context(|| format!("create artifact file {}", destination.display()))?;
    let mut received = 0u64;
    while let Some(chunk) = response
        .chunk()
        .await
        .map_err(reqwest::Error::without_url)
        .with_context(|| format!("read artifact {url}"))?
    {
        received = received.saturating_add(chunk.len() as u64);
        anyhow::ensure!(
            received <= MAX_ARTIFACT_BYTES,
            "artifact {url} exceeded the {} byte download limit",
            MAX_ARTIFACT_BYTES
        );
        tokio::io::AsyncWriteExt::write_all(&mut file, &chunk)
            .await
            .with_context(|| format!("write artifact file {}", destination.display()))?;
    }
    tokio::io::AsyncWriteExt::flush(&mut file)
        .await
        .with_context(|| format!("flush artifact file {}", destination.display()))?;
    anyhow::ensure!(received > 0, "artifact {url} was empty");
    Ok(())
}

fn artifact_url_is_allowed(url: &url::Url) -> bool {
    url.scheme() == "https"
        || (cfg!(test)
            && url.scheme() == "http"
            && url.host().is_some_and(|host| match host {
                url::Host::Ipv4(address) => address.is_loopback(),
                url::Host::Ipv6(address) => address.is_loopback(),
                url::Host::Domain(host) => host.eq_ignore_ascii_case("localhost"),
            }))
}

fn artifact_redirect_policy() -> reqwest::redirect::Policy {
    reqwest::redirect::Policy::custom(|attempt| {
        if attempt.previous().len() >= MAX_ARTIFACT_REDIRECTS {
            return attempt.error("too many artifact download redirects");
        }
        if !artifact_url_is_allowed(attempt.url()) {
            return attempt.error("artifact download redirected away from HTTPS");
        }
        attempt.follow()
    })
}

/// Select a Node.js runtime for an ACP launch.
///
/// A compatible `node`, `npm`, and `npx` already on PATH are retained
/// unchanged. Otherwise the exact pinned Node.js distribution is installed in
/// Mjolnir's shared cache and prepended to PATH for this launch. `Ok(None)`
/// means the system runtime was retained; `Ok(Some(path))` names the managed
/// installation.
/// Use the image's mise or atomically publish the verified static Linux pin.
/// The install lock serializes workers sharing the same image cache.
pub async fn ensure_mise_runtime(environment: &BTreeMap<String, String>) -> Result<PathBuf> {
    if let Some(command) = find_command_path(Path::new("mise"), environment)? {
        return Ok(command);
    }
    ensure!(
        std::env::consts::OS == "linux",
        "mise has no managed runtime for {}",
        std::env::consts::OS
    );
    let artifact = crate::session_image::pinned_mise(std::env::consts::ARCH)?;
    let root = managed_harness_cache_root(
        environment.get("XDG_CACHE_HOME").map(OsStr::new),
        environment.get("HOME").map(OsStr::new),
    )?
    .parent()
    .context("managed cache has no parent")?
    .join("mise");
    std::fs::create_dir_all(&root)?;
    let _lock = lock_file(
        open_lock(&root.join(INSTALL_LOCK_FILE))?,
        false,
        "managed mise installer",
    )
    .await?;
    let install = root.join(mj_core::harness_runtime::MISE_VERSION);
    let executable = install.join("mise");
    if entrypoint_is_executable(&executable) {
        return Ok(executable);
    }
    let staging = tempfile::Builder::new()
        .prefix(".install-")
        .tempdir_in(&root)?;
    let downloaded = staging.path().join("mise");
    download_verified_async(&artifact.url, &downloaded, &artifact.sha256, environment).await?;
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&downloaded, std::fs::Permissions::from_mode(0o755))?;
    std::fs::create_dir_all(&install)?;
    std::fs::rename(downloaded, &executable).context("publish managed mise executable")?;
    Ok(executable)
}

pub async fn ensure_node_runtime(
    environment: &mut BTreeMap<String, String>,
) -> Result<Option<ManagedNodeRuntime>> {
    ensure_node_runtime_with_minimum(environment, NODE_MINIMUM_VERSION).await
}

pub async fn ensure_node_runtime_for(
    harness: HarnessKind,
    environment: &mut BTreeMap<String, String>,
) -> Result<Option<ManagedNodeRuntime>> {
    ensure_node_runtime_with_range(
        environment,
        harness_node_minimum_version(harness),
        (harness == HarnessKind::Mcode).then_some(27),
        (harness == HarnessKind::Mcode).then_some(23),
    )
    .await
}

fn baked_harness_store_root(environment: &BTreeMap<String, String>) -> Option<PathBuf> {
    #[cfg(test)]
    {
        environment
            .get("MJ_TEST_BAKED_HARNESS_ROOT")
            .filter(|v| !v.is_empty())
            .map(PathBuf::from)
    }
    #[cfg(not(test))]
    {
        let _ = environment;
        Some(PathBuf::from(mj_core::harness_runtime::BAKED_HARNESS_ROOT))
    }
}

fn baked_node_dir(
    environment: &BTreeMap<String, String>,
    metadata: &serde_json::Value,
) -> Result<Option<PathBuf>> {
    let Some(root) = baked_harness_store_root(environment) else {
        return Ok(None);
    };
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let Some(target) = metadata["platforms"][key]["target"].as_str() else {
        return Ok(None);
    };
    Ok(Some(mj_core::harness_runtime::baked_node_install_dir(
        &root,
        &format!("node-v{NODE_VERSION}-{target}"),
    )))
}

fn baked_node_is_usable(path: &Path, minimum: &str, metadata: &serde_json::Value) -> Result<bool> {
    if !mj_core::harness_runtime::baked_node_manifest_matches(path, NODE_VERSION)?
        || !node_version_is_at_least(NODE_VERSION, minimum)
        || !["node", "npm", "npx"]
            .iter()
            .all(|name| entrypoint_is_executable(&path.join("bin").join(name)))
    {
        return Ok(false);
    }
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    Ok(ensure_node_artifact_platform(&metadata["platforms"][key]).is_ok())
}

async fn ensure_node_runtime_with_minimum(
    environment: &mut BTreeMap<String, String>,
    minimum_version: &str,
) -> Result<Option<ManagedNodeRuntime>> {
    ensure_node_runtime_with_range(environment, minimum_version, None, None).await
}

async fn ensure_node_runtime_with_range(
    environment: &mut BTreeMap<String, String>,
    minimum_version: &str,
    maximum_major_exclusive: Option<u64>,
    excluded_major: Option<u64>,
) -> Result<Option<ManagedNodeRuntime>> {
    let metadata: serde_json::Value = crate::runtime_manifests::manifest("node")?;
    let baked = baked_node_dir(environment, &metadata)?;
    if let Some(baked) = &baked {
        let first = environment
            .get("PATH")
            .and_then(|path| std::env::split_paths(path).next());
        if first == Some(baked.join("bin"))
            && baked_node_is_usable(baked, minimum_version, &metadata)?
        {
            return Ok(None);
        }
    }
    if system_node_is_compatible_with_maximum(
        environment,
        minimum_version,
        maximum_major_exclusive,
        excluded_major,
    )
    .await
    {
        return Ok(None);
    }
    let root = match managed_node_cache_root(
        environment.get("XDG_CACHE_HOME").map(OsStr::new),
        environment.get("HOME").map(OsStr::new),
    ) {
        Ok(root) => root,
        Err(cache_error) => {
            if let Some(baked) = baked
                && baked_node_is_usable(&baked, minimum_version, &metadata)?
            {
                prepend_path(environment, &baked.join("bin"))?;
                return Ok(Some(ManagedNodeRuntime {
                    path: baked,
                    lease_path: None,
                    _lease: None,
                }));
            }
            return Err(cache_error);
        }
    };

    if let Some(baked) = baked {
        let cached = root.join(baked.file_name().context("baked Node folder")?);
        if managed_node_health(&cached, environment, minimum_version).await?
            != ManagedNodeHealth::Usable
            && baked_node_is_usable(&baked, minimum_version, &metadata)?
        {
            prepend_path(environment, &baked.join("bin"))?;
            return Ok(Some(ManagedNodeRuntime {
                path: baked,
                lease_path: None,
                _lease: None,
            }));
        }
    }
    install_managed_node(&root, environment, &metadata, minimum_version)
        .await
        .map(Some)
}

#[cfg(test)]
async fn ensure_node_runtime_from_metadata(
    root: &Path,
    environment: &mut BTreeMap<String, String>,
    metadata: &serde_json::Value,
) -> Result<Option<ManagedNodeRuntime>> {
    if system_node_is_compatible(environment, NODE_MINIMUM_VERSION).await {
        return Ok(None);
    }
    install_managed_node(root, environment, metadata, NODE_MINIMUM_VERSION)
        .await
        .map(Some)
}

async fn install_managed_node(
    root: &Path,
    environment: &mut BTreeMap<String, String>,
    metadata: &serde_json::Value,
    minimum_version: &str,
) -> Result<ManagedNodeRuntime> {
    anyhow::ensure!(
        metadata["version"] == NODE_VERSION,
        "Node.js download metadata does not match the managed runtime pin"
    );
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let platform = metadata["platforms"]
        .get(&key)
        .with_context(|| format!("Node.js does not have a managed runtime for {key}"))?;
    let artifact = crate::runtime_manifests::artifact_from_metadata("node", metadata, &key)?;
    let target = &artifact.target;
    let folder = format!("node-v{NODE_VERSION}-{target}");
    let install = root.join(&folder);
    ensure_node_artifact_platform(platform)?;

    std::fs::create_dir_all(root)
        .with_context(|| format!("create managed Node.js cache {}", root.display()))?;
    let install_lock = open_lock(&root.join(INSTALL_LOCK_FILE))?;
    let install_lock = lock_file(install_lock, false, "managed Node.js installer").await?;
    remove_abandoned_staging(root)?;

    let cached = managed_node_health(&install, environment, minimum_version).await?;
    if cached != ManagedNodeHealth::Usable {
        if let Some(baked) = baked_node_dir(environment, metadata)?
            && baked_node_is_usable(&baked, minimum_version, metadata)?
        {
            drop(install_lock);
            prepend_path(environment, &baked.join("bin"))?;
            return Ok(ManagedNodeRuntime {
                path: baked,
                lease_path: None,
                _lease: None,
            });
        }
        if install.exists() {
            let lease = open_lock(&install.join(LEASE_FILE))?;
            let _lease = match lease.try_lock() {
                Ok(()) => FileLock::new(lease),
                Err(std::fs::TryLockError::WouldBlock) => bail!(
                    "managed Node.js repair deferred: {} is still in use; the cached installation is unusable: {}",
                    install.display(),
                    cached
                        .unusable_reason()
                        .unwrap_or("the installation is missing or incomplete")
                ),
                Err(std::fs::TryLockError::Error(error)) => {
                    return Err(error).context("lock invalid managed Node.js for repair");
                }
            };
            set_aside_incomplete(root, &install, "managed Node.js")?;
        }

        let staging = tempfile::Builder::new()
            .prefix(".install-")
            .tempdir_in(root)
            .with_context(|| format!("create Node.js staging directory in {}", root.display()))?;
        let file = &artifact.filename;
        let archive = staging.path().join(file);
        let url = node_distribution_url(environment, file)?;
        download_verified_async(&url, &archive, &artifact.sha256, environment).await?;
        let staging_root = staging.path().to_path_buf();
        let folder_for_extract = folder.clone();
        let cancellation = mj_core::subprocess::preparation_cancellation();
        mj_core::runtime::spawn_blocking(move || {
            extract_node_archive(&archive, &staging_root, &folder_for_extract, &cancellation)
        })
        .await
        .context("Node.js extraction task failed")??;
        let extracted = staging.path().join(&folder);
        if let ManagedNodeHealth::Unusable(reason) =
            managed_node_health(&extracted, environment, minimum_version).await?
        {
            bail!("downloaded Node.js archive is not usable: {reason}");
        } else if !extracted.is_dir() {
            bail!(
                "downloaded Node.js archive did not contain {}",
                extracted.display()
            );
        }
        open_lock(&extracted.join(LEASE_FILE))?;
        match std::fs::rename(&extracted, &install) {
            Ok(()) => {}
            Err(error) if install.exists() => {
                if let ManagedNodeHealth::Unusable(reason) =
                    managed_node_health(&install, environment, minimum_version).await?
                {
                    return Err(error).context(format!(
                        "publish managed Node.js {}: {reason}",
                        install.display()
                    ));
                }
            }
            Err(error) => {
                return Err(error)
                    .with_context(|| format!("publish managed Node.js {}", install.display()));
            }
        }
    }
    let lease_path = install.join(LEASE_FILE);
    let lease = open_lock(&lease_path)?;
    let lease = lock_file(lease, true, "managed Node.js lease").await?;
    gc_node_root(root, &folder)?;
    drop(install_lock);

    let bin = install.join("bin");
    prepend_path(environment, &bin)?;
    Ok(ManagedNodeRuntime {
        path: install,
        lease_path: Some(lease_path),
        _lease: Some(lease),
    })
}

fn gc_node_root(root: &Path, keep: &str) -> Result<()> {
    // Collect first so deleting an obsolete install cannot hide a later entry
    // from this scan on fuse-overlayfs.
    let entries = std::fs::read_dir(root)
        .with_context(|| format!("scan managed Node.js cache {}", root.display()))?
        .collect::<std::result::Result<Vec<_>, _>>()?;
    for entry in entries {
        let name = entry.file_name();
        let Some(name) = name.to_str() else {
            continue;
        };
        if name == keep || name.starts_with('.') || !entry.file_type()?.is_dir() {
            continue;
        }
        let lease = match open_lock(&entry.path().join(LEASE_FILE)) {
            Ok(lease) => lease,
            Err(error) => {
                tracing::warn!(%error, path = %entry.path().display(), "could not inspect obsolete managed Node.js");
                continue;
            }
        };
        match lease.try_lock() {
            Ok(()) => {
                let _lease = FileLock::new(lease);
                let path = entry.path();
                warn_leftover_tree(
                    &path,
                    "obsolete managed Node.js",
                    remove_tree::remove_dir_all(&path),
                );
            }
            Err(std::fs::TryLockError::WouldBlock) => {}
            Err(std::fs::TryLockError::Error(error)) => {
                tracing::warn!(%error, path = %entry.path().display(), "could not lock obsolete managed Node.js");
            }
        }
    }
    Ok(())
}

fn node_distribution_url(environment: &BTreeMap<String, String>, file: &str) -> Result<String> {
    // The first setting present wins, even when empty: an explicitly empty
    // NODEJS_ORG_MIRROR selects the official distribution over an inherited
    // NVM_NODEJS_ORG_MIRROR.
    let configured = ["NODEJS_ORG_MIRROR", "NVM_NODEJS_ORG_MIRROR"]
        .into_iter()
        .find_map(|name| Some((name, environment.get(name)?.as_str())))
        .filter(|(_, value)| !value.is_empty());
    let (setting, base) = configured.unwrap_or(("the default mirror", DEFAULT_NODE_DIST_URL));
    // Errors name the setting and the rule, never any part of the URL: a
    // rejected value can hold credentials anywhere (a missing "https://" turns
    // "user:secret@host" into a scheme and path), and these errors reach the
    // daemon log.
    let parsed = url::Url::parse(base).map_err(|error| {
        anyhow!("{setting} is not a valid Node.js download mirror URL: {error}")
    })?;
    anyhow::ensure!(
        artifact_url_is_allowed(&parsed),
        "{setting} must name an HTTPS Node.js download mirror"
    );
    anyhow::ensure!(
        parsed.username().is_empty()
            && parsed.password().is_none()
            && parsed.query().is_none()
            && parsed.fragment().is_none(),
        "{setting} must be a plain HTTPS base URL without credentials, a query, or a fragment"
    );
    Ok(format!(
        "{}/v{NODE_VERSION}/{file}",
        base.trim_end_matches('/')
    ))
}

fn ensure_node_artifact_platform(platform: &serde_json::Value) -> Result<()> {
    let Some(interpreter) = platform
        .get("interpreter")
        .and_then(serde_json::Value::as_str)
    else {
        return Ok(());
    };
    anyhow::ensure!(
        Path::new(interpreter).is_file(),
        "Mjolnir's pinned Node.js for this target is a glibc build, but the required program interpreter {interpreter} is missing. Install a supported Node.js with npm and npx on the target PATH"
    );
    Ok(())
}

#[cfg(test)]
async fn system_node_is_compatible(
    environment: &BTreeMap<String, String>,
    minimum_version: &str,
) -> bool {
    system_node_is_compatible_with_maximum(environment, minimum_version, None, None).await
}

async fn system_node_is_compatible_with_maximum(
    environment: &BTreeMap<String, String>,
    minimum_version: &str,
    maximum_major_exclusive: Option<u64>,
    excluded_major: Option<u64>,
) -> bool {
    if crate::program_path::find_program_on_path("node", environment.get("PATH").map(OsStr::new))
        .is_none()
    {
        return false;
    }
    let output = match bounded_env_output(
        tokio::process::Command::new("node")
            .arg("--version")
            .current_dir("/"),
        environment,
    )
    .await
    {
        Ok(output) => output,
        Err(error) => {
            tracing::warn!(
                %error,
                "system Node.js exists but its version probe failed; using Mjolnir's managed runtime"
            );
            return false;
        }
    };
    let version = String::from_utf8_lossy(&output.stdout);
    let major = version
        .trim()
        .trim_start_matches('v')
        .split('.')
        .next()
        .and_then(|part| part.parse::<u64>().ok());
    if !output.status.success()
        || maximum_major_exclusive.is_some_and(|maximum| major.is_none_or(|major| major >= maximum))
        || excluded_major.is_some_and(|excluded| major == Some(excluded))
        || !node_version_is_at_least(
            String::from_utf8_lossy(&output.stdout).trim(),
            minimum_version,
        )
    {
        if !output.status.success() {
            tracing::warn!(
                status = %output.status,
                "system Node.js exists but its version probe exited unsuccessfully; using Mjolnir's managed runtime"
            );
        }
        return false;
    }
    for command in ["npm", "npx"] {
        if crate::program_path::find_program_on_path(
            command,
            environment.get("PATH").map(OsStr::new),
        )
        .is_none()
        {
            return false;
        }
        let output = match bounded_env_output(
            tokio::process::Command::new(command)
                .arg("--version")
                .current_dir("/"),
            environment,
        )
        .await
        {
            Ok(output) => output,
            Err(error) => {
                tracing::warn!(
                    command,
                    %error,
                    "system Node.js companion command exists but its probe failed; using Mjolnir's managed runtime"
                );
                return false;
            }
        };
        if !output.status.success() {
            tracing::warn!(
                command,
                status = %output.status,
                "system Node.js companion command exited unsuccessfully; using Mjolnir's managed runtime"
            );
            return false;
        }
    }
    true
}

async fn managed_node_health(
    install: &Path,
    environment: &BTreeMap<String, String>,
    minimum_version: &str,
) -> Result<ManagedNodeHealth> {
    if !install.exists() {
        return Ok(ManagedNodeHealth::Missing);
    }
    if !install.is_dir() {
        return Ok(ManagedNodeHealth::Unusable(format!(
            "{} is not a directory",
            install.display()
        )));
    }
    let bin = install.join("bin");
    if let Some(name) = ["node", "npm", "npx"].into_iter().find(|name| {
        let path = bin.join(name);
        !entrypoint_is_executable(&path)
    }) {
        return Ok(ManagedNodeHealth::Unusable(format!(
            "{} is missing or not executable",
            bin.join(name).display()
        )));
    };
    let mut probe_environment = environment.clone();
    prepend_path(&mut probe_environment, &bin)?;
    let mut node = tokio::process::Command::new(bin.join("node"));
    node.arg("--version");
    let output = match bounded_env_output(&mut node, &probe_environment).await {
        Ok(output) => output,
        Err(error) => {
            // A probe cut short by cancellation says nothing about the
            // install, which the caller would otherwise remove.
            if mj_core::subprocess::is_preparation_cancelled(&error) {
                return Err(error);
            }
            return Ok(ManagedNodeHealth::Unusable(format!(
                "node --version could not run: {error:#}"
            )));
        }
    };
    let version = String::from_utf8_lossy(&output.stdout);
    let version = version.trim();
    if !output.status.success() {
        return Ok(ManagedNodeHealth::Unusable(format!(
            "node --version exited with {}",
            output.status
        )));
    }
    if !node_version_is_at_least(version, minimum_version) {
        return Ok(ManagedNodeHealth::Unusable(format!(
            "node reports unsupported version {version:?}"
        )));
    }
    for name in ["npm", "npx"] {
        let mut command = tokio::process::Command::new(bin.join(name));
        command.arg("--version");
        let output = match bounded_env_output(&mut command, &probe_environment).await {
            Ok(output) => output,
            Err(error) => {
                if mj_core::subprocess::is_preparation_cancelled(&error) {
                    return Err(error);
                }
                return Ok(ManagedNodeHealth::Unusable(format!(
                    "{name} --version could not run: {error:#}"
                )));
            }
        };
        if !output.status.success() {
            return Ok(ManagedNodeHealth::Unusable(format!(
                "{name} --version exited with {}",
                output.status
            )));
        }
    }
    Ok(ManagedNodeHealth::Usable)
}

async fn bounded_env_output(
    command: &mut tokio::process::Command,
    environment: &BTreeMap<String, String>,
) -> Result<std::process::Output> {
    command.env_clear().envs(environment);
    mj_core::subprocess::run_bounded(command, 64 * 1024, HARNESS_COMMAND_TIMEOUT)
        .await
        .context("probe Node.js runtime")
}

fn prepend_path(environment: &mut BTreeMap<String, String>, bin: &Path) -> Result<()> {
    let existing = environment
        .get("PATH")
        .into_iter()
        .flat_map(|path| std::env::split_paths(path))
        .collect::<Vec<_>>();
    if existing.first().is_some_and(|first| first == bin) {
        return Ok(());
    }
    let path = std::iter::once(bin.to_path_buf()).chain(existing);
    let path = std::env::join_paths(path)
        .context("construct managed Node.js PATH")?
        .into_string()
        .map_err(|_| anyhow::anyhow!("managed Node.js PATH is not UTF-8"))?;
    environment.insert("PATH".into(), path);
    Ok(())
}

/// Test-only synchronization with the Node.js extractor: a test registers a
/// callback for a directory, and the extractor calls it before each entry it
/// unpacks under that directory.
#[cfg(test)]
mod extraction_hooks {
    use std::path::{Path, PathBuf};
    use std::sync::{Arc, Mutex};

    type Hook = Arc<dyn Fn(usize) + Send + Sync>;
    static HOOKS: Mutex<Vec<(PathBuf, Hook)>> = Mutex::new(Vec::new());

    pub(super) fn register(root: &Path, hook: impl Fn(usize) + Send + Sync + 'static) {
        HOOKS
            .lock()
            .unwrap()
            .push((root.to_path_buf(), Arc::new(hook)));
    }

    pub(super) fn entry_reached(destination: &Path, index: usize) {
        let hook = HOOKS
            .lock()
            .unwrap()
            .iter()
            .find(|(root, _)| destination.starts_with(root))
            .map(|(_, hook)| hook.clone());
        if let Some(hook) = hook {
            hook(index);
        }
    }
}

/// Unpacks entry by entry (what `Archive::unpack` does) so cancellation can
/// stop it between entries; see [`extract_archive_file`].
fn extract_node_archive(
    archive: &Path,
    destination: &Path,
    folder: &str,
    cancellation: &tokio_util::sync::CancellationToken,
) -> Result<()> {
    let archive = File::open(archive)
        .with_context(|| format!("open Node.js archive {}", archive.display()))?;
    let decoder = flate2::read::GzDecoder::new(archive);
    let mut archive = tar::Archive::new(decoder);
    std::fs::create_dir_all(destination)
        .with_context(|| format!("create {}", destination.display()))?;
    // As `Archive::unpack` does: directory entries (which carry no data) are
    // applied last, deepest first, so a read-only directory's mode is set only
    // after its contents exist. `unpack_in` creates missing parents itself.
    let mut directories = Vec::new();
    for (index, entry) in archive
        .entries()
        .context("read Node.js archive")?
        .enumerate()
    {
        #[cfg(test)]
        extraction_hooks::entry_reached(destination, index);
        #[cfg(not(test))]
        let _ = index;
        if cancellation.is_cancelled() {
            return Err(
                anyhow::Error::from(mj_core::subprocess::PreparationCancelled)
                    .context("while extracting"),
            );
        }
        let mut entry = entry.context("read Node.js archive entry")?;
        if entry.header().entry_type() == tar::EntryType::Directory {
            directories.push(entry);
            continue;
        }
        entry
            .unpack_in(destination)
            .with_context(|| format!("extract Node.js archive into {}", destination.display()))?;
    }
    directories.sort_by(|a, b| b.path_bytes().cmp(&a.path_bytes()));
    for mut directory in directories {
        directory
            .unpack_in(destination)
            .with_context(|| format!("extract Node.js archive into {}", destination.display()))?;
    }
    let extracted = destination.join(folder);
    anyhow::ensure!(
        extracted.is_dir(),
        "Node.js archive did not extract the expected directory {}",
        extracted.display()
    );
    Ok(())
}

async fn install_kimi(staging: &Path, environment: &BTreeMap<String, String>) -> Result<()> {
    let metadata: serde_json::Value = crate::runtime_manifests::manifest("kimi")?;
    install_kimi_from_metadata(staging, environment, &metadata).await
}

async fn install_kimi_from_metadata(
    staging: &Path,
    environment: &BTreeMap<String, String>,
    metadata: &serde_json::Value,
) -> Result<()> {
    anyhow::ensure!(
        metadata["version"] == KIMI_VERSION,
        "Kimi Code download metadata does not match the managed runtime pin"
    );
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let artifact = crate::runtime_manifests::artifact_from_metadata("kimi", metadata, &key)?;
    let filename = &artifact.filename;
    let destinations = [
        format!(
            "{}/{KIMI_VERSION}/{filename}",
            kimi_artifact_base(environment).trim_end_matches('/')
        ),
        crate::runtime_manifests::kimi_fallback_url(filename),
    ];
    let bin = staging.join("bin");
    std::fs::create_dir_all(&bin)?;
    let entrypoint = bin.join("kimi");
    download_verified_first_async(&destinations, &entrypoint, &artifact.sha256, environment)
        .await?;
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&entrypoint, std::fs::Permissions::from_mode(0o755))?;
    Ok(())
}

async fn install_grok(staging: &Path, environment: &BTreeMap<String, String>) -> Result<()> {
    let metadata: serde_json::Value = crate::runtime_manifests::manifest("grok")?;
    install_grok_from_metadata(staging, environment, &metadata).await
}

async fn install_grok_from_metadata(
    staging: &Path,
    environment: &BTreeMap<String, String>,
    metadata: &serde_json::Value,
) -> Result<()> {
    anyhow::ensure!(
        metadata["version"] == GROK_VERSION,
        "Grok download metadata does not match the managed runtime pin"
    );
    let key = format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH);
    let artifact = crate::runtime_manifests::artifact_from_metadata("grok", metadata, &key)?;
    let filename = &artifact.filename;
    let destinations = [
        format!(
            "{}/{filename}",
            grok_artifact_base(environment).trim_end_matches('/')
        ),
        artifact.url.clone(),
    ];
    let archive = staging.join(filename);
    download_verified_first_async(&destinations, &archive, &artifact.sha256, environment).await?;
    let bin = staging.join("bin");
    std::fs::create_dir_all(&bin)?;
    let entrypoint = bin.join("grok");
    let archive_for_extract = archive.clone();
    let entrypoint_for_extract = entrypoint.clone();
    let cancellation = mj_core::subprocess::preparation_cancellation();
    mj_core::runtime::spawn_blocking(move || {
        extract_zstd_file(&archive_for_extract, &entrypoint_for_extract, &cancellation)
    })
    .await
    .context("Grok extraction task failed")??;
    std::fs::remove_file(&archive)?;
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&entrypoint, std::fs::Permissions::from_mode(0o755))?;
    std::os::unix::fs::symlink("grok", bin.join("agent"))
        .context("create managed Grok agent launcher")?;
    Ok(())
}

/// Copies in chunks so cancellation lands within one chunk; see
/// [`extract_archive_file`].
fn extract_zstd_file(
    archive: &Path,
    destination: &Path,
    cancellation: &tokio_util::sync::CancellationToken,
) -> Result<()> {
    let input =
        File::open(archive).with_context(|| format!("open Grok archive {}", archive.display()))?;
    let mut decoder = ruzstd::decoding::StreamingDecoder::new(std::io::BufReader::new(input))
        .map_err(|error| anyhow!("read Grok archive {}: {error}", archive.display()))?;
    let mut output = File::create(destination)
        .with_context(|| format!("create Grok executable {}", destination.display()))?;
    let mut chunk = vec![0_u8; 1 << 20];
    loop {
        if cancellation.is_cancelled() {
            return Err(
                anyhow::Error::from(mj_core::subprocess::PreparationCancelled)
                    .context("while extracting"),
            );
        }
        let count = std::io::Read::read(&mut decoder, &mut chunk)
            .with_context(|| format!("read Grok archive {}", archive.display()))?;
        if count == 0 {
            return Ok(());
        }
        std::io::Write::write_all(&mut output, &chunk[..count])
            .with_context(|| format!("extract Grok executable to {}", destination.display()))?;
    }
}

fn kimi_artifact_base(environment: &BTreeMap<String, String>) -> String {
    #[cfg(test)]
    if let Some(base) = environment.get("MJ_TEST_KIMI_ARTIFACT_BASE") {
        return base.clone();
    }
    #[cfg(not(test))]
    let _ = environment;
    crate::runtime_manifests::KIMI_PRIMARY_BASE.to_owned()
}

fn grok_artifact_base(environment: &BTreeMap<String, String>) -> String {
    #[cfg(test)]
    if let Some(base) = environment.get("MJ_TEST_GROK_ARTIFACT_BASE") {
        return base.clone();
    }
    #[cfg(not(test))]
    let _ = environment;
    crate::runtime_manifests::GROK_PRIMARY_BASE.to_owned()
}

async fn download_verified_first_async(
    urls: &[String],
    destination: &Path,
    expected: &str,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    let mut failures = Vec::new();
    for url in urls {
        match download_verified_async(url, destination, expected, environment).await {
            Ok(()) => return Ok(()),
            Err(error) => failures.push(format!("{url}: {error:#}")),
        }
    }
    bail!(
        "could not download a verified managed runtime from any configured source: {}",
        failures.join("; ")
    )
}

async fn run_bounded_checked(
    command: &mut tokio::process::Command,
    operation: &str,
    timeout: Duration,
) -> Result<()> {
    let output = mj_core::subprocess::run_bounded(command, 4 * 1024 * 1024, timeout)
        .await
        .with_context(|| operation.to_owned())?;
    if output.status.success() {
        Ok(())
    } else {
        Err(anyhow!("{operation} failed: {}", output_summary(&output)))
    }
}

fn output_summary(output: &std::process::Output) -> String {
    let stderr = String::from_utf8_lossy(&output.stderr);
    let stdout = String::from_utf8_lossy(&output.stdout);
    let detail = if stderr.trim().is_empty() {
        stdout.trim()
    } else {
        stderr.trim()
    };
    let tail = detail
        .chars()
        .rev()
        .take(4_000)
        .collect::<String>()
        .chars()
        .rev()
        .collect::<String>();
    format!("{} ({tail})", output.status)
}

#[cfg(test)]
fn download_verified(
    url: &str,
    destination: &Path,
    expected: &str,
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .context("build managed harness test runtime")?
        .block_on(download_verified_async(
            url,
            destination,
            expected,
            environment,
        ))
}

#[cfg(test)]
fn apply_environment(command: &mut Command, environment: &BTreeMap<String, String>) {
    command.env_clear().envs(environment);
}

#[cfg(test)]
fn run_checked(command: &mut Command, operation: &str) -> Result<()> {
    let output =
        mj_core::subprocess::run_with_input(command, &[]).with_context(|| operation.to_owned())?;
    if output.status.success() {
        Ok(())
    } else {
        Err(anyhow!("{operation} failed: {}", output_summary(&output)))
    }
}

fn complete_install(path: &Path, harness: HarnessKind, selected: HarnessPin) -> Result<bool> {
    if !managed_harness_manifest_matches(path, harness, selected.install_id)? {
        return Ok(false);
    }
    Ok(validate_entrypoint(path, selected, harness).is_ok())
}

fn validate_entrypoint(path: &Path, selected: HarnessPin, harness: HarnessKind) -> Result<()> {
    let cli = (selected.cli_entrypoint != selected.entrypoint).then_some(selected.cli_entrypoint);
    // Grok's launcher also needs the separate agent executable.
    let agent = (harness == HarnessKind::Grok).then_some("bin/agent");
    for entry in std::iter::once(selected.entrypoint).chain(cli).chain(agent) {
        let entrypoint = path.join(entry);
        if !entrypoint_is_executable(&entrypoint) {
            bail!(
                "{} installer did not create executable {}",
                harness.display_name(),
                entrypoint.display()
            );
        }
    }
    Ok(())
}

pub fn entrypoint_is_executable(path: &Path) -> bool {
    let Ok(metadata) = std::fs::metadata(path) else {
        return false;
    };
    use std::os::unix::fs::PermissionsExt;
    metadata.is_file() && metadata.permissions().mode() & 0o111 != 0
}

fn open_lock(path: &Path) -> Result<File> {
    let mut options = OpenOptions::new();
    options.create(true).read(true).write(true);
    use std::os::unix::fs::OpenOptionsExt;
    options.mode(0o600);
    options
        .open(path)
        .with_context(|| format!("open managed harness lock {}", path.display()))
}

/// Collect the obsolete installations in `harness_root` under the install
/// lock, the same lock that publishes and repairs them, so a collector never
/// removes an installation another process is publishing. It skips the pass
/// when an installer holds the lock; the next tick collects.
fn collect_obsolete_installs(harness_root: &Path, keep_install_id: &str) -> Result<()> {
    if !harness_root.is_dir() {
        return Ok(());
    }
    let lock = open_lock(&harness_root.join(INSTALL_LOCK_FILE))?;
    match lock.try_lock() {
        Ok(()) => {
            let _lock = FileLock::new(lock);
            gc_harness_root(harness_root, keep_install_id)
        }
        Err(std::fs::TryLockError::WouldBlock) => Ok(()),
        Err(std::fs::TryLockError::Error(error)) => {
            Err(error).context("lock managed harness installer for collection")
        }
    }
}

/// The caller holds the install lock for `root`.
fn gc_harness_root(root: &Path, keep_install_id: &str) -> Result<()> {
    // Collect first so deleting an obsolete install cannot hide a later entry
    // from this scan on fuse-overlayfs.
    let entries = std::fs::read_dir(root)
        .with_context(|| format!("scan managed harness cache {}", root.display()))?
        .collect::<std::result::Result<Vec<_>, _>>()?;
    for entry in entries {
        let name = entry.file_name();
        let Some(name) = name.to_str() else {
            continue;
        };
        if name == keep_install_id || name.starts_with('.') || !entry.file_type()?.is_dir() {
            continue;
        }
        let lease_path = entry.path().join(LEASE_FILE);
        let lease = match open_lock(&lease_path) {
            Ok(lease) => lease,
            Err(error) => {
                tracing::warn!(%error, path = %entry.path().display(), "could not inspect obsolete managed harness");
                continue;
            }
        };
        match lease.try_lock() {
            Ok(()) => {
                let _lease = FileLock::new(lease);
                let path = entry.path();
                warn_leftover_tree(
                    &path,
                    "obsolete managed harness",
                    remove_tree::remove_dir_all(&path),
                );
            }
            Err(std::fs::TryLockError::WouldBlock) => {}
            Err(std::fs::TryLockError::Error(error)) => {
                tracing::warn!(%error, path = %entry.path().display(), "could not lock obsolete managed harness");
            }
        }
    }
    Ok(())
}

pub fn acquire_supervisor_lease(path: &Path) -> Result<FileLock> {
    let lease = open_lock(path)?;
    lease
        .lock_shared()
        .with_context(|| format!("lease managed harness for supervisor {}", path.display()))?;
    Ok(FileLock::new(lease))
}

#[cfg(test)]
mod tests {
    use std::sync::{Arc, Barrier};

    use super::*;

    #[test]
    fn npm_lockfiles_match_bridge_pins() {
        for (kind, package, lock) in [
            (HarnessKind::Codex, CODEX_PACKAGE_JSON, CODEX_PACKAGE_LOCK),
            (
                HarnessKind::Claude,
                CLAUDE_PACKAGE_JSON,
                CLAUDE_PACKAGE_LOCK,
            ),
            (HarnessKind::Dsh, DSH_PACKAGE_JSON, DSH_PACKAGE_LOCK),
        ] {
            let package: serde_json::Value = serde_json::from_slice(package).unwrap();
            let lock: serde_json::Value = serde_json::from_slice(lock).unwrap();
            let bridge = npm_bridge(kind).unwrap();
            for document in [&package, &lock["packages"][""]] {
                assert_eq!(document["dependencies"][bridge.package], bridge.version);
            }
            assert_eq!(
                lock["packages"][format!("node_modules/{}", bridge.package)]["version"],
                bridge.version
            );
        }
    }

    // Hard-won: c330ea5f2: a pre-0.4 dsh-acp silently received no staged instructions.
    #[test]
    fn dsh_selection_rejects_old_ambient_bridges_and_keeps_custom_wrappers() {
        let root = tempfile::tempdir().unwrap();
        let baked = root.path().join("baked");
        let mut environment = fake_node_tools(root.path(), &root.path().join("installs"));
        environment.insert(
            "DSH_ACP_DATA_DIR".into(),
            root.path().join("data").display().to_string(),
        );
        environment.insert(
            "MJ_TEST_BAKED_HARNESS_ROOT".into(),
            baked.display().to_string(),
        );
        environment.insert(
            "XDG_CACHE_HOME".into(),
            root.path().join("cache").display().to_string(),
        );
        let pin = pin(HarnessKind::Dsh);
        complete_fake(
            &baked.join("harnesses/dsh"),
            HarnessKind::Dsh,
            pin.install_id,
            pin.entrypoint,
        );
        let baked_entry =
            mj_core::harness_runtime::baked_harness_install_dir(&baked, HarnessKind::Dsh)
                .join(pin.entrypoint);
        let ambient = root.path().join("bin/dsh-acp");
        let fixture =
            Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/bridge-version.sh");
        std::os::unix::fs::symlink(fixture, &ambient).unwrap();
        let policy = ExecutionPolicy::ConfiguredApprovals;
        let (command, args) = mj_core::harness_runtime::fallback_launch(HarnessKind::Dsh, policy);
        let locate_dsh = |runtime_policy, environment: &BTreeMap<String, String>| {
            run_async(locate(
                runtime_policy,
                HarnessKind::Dsh,
                policy,
                Path::new(&command),
                &args,
                environment,
            ))
        };
        for version in ["0.3.0", "0.8.0", "0.8.2"] {
            environment.insert(
                "MJ_TEST_BRIDGE_VERSION".into(),
                format!("dsh-acp {version}"),
            );
            let located = locate_dsh(HarnessRuntimePolicy::Ambient, &environment).unwrap();
            assert_eq!(
                located.command,
                if version == "0.8.2" {
                    ambient.canonicalize().unwrap()
                } else {
                    baked_entry.clone()
                }
            );
            assert!(located.args.is_empty());
            assert_eq!(located.environment["DSH_ACP_SYSTEM_PROMPT"], "");
            assert_eq!(
                located.environment["DSH_ACP_DSH_HOME"],
                root.path().join("data/dsh-home").display().to_string()
            );
        }
        assert_eq!(
            locate_dsh(HarnessRuntimePolicy::Managed, &environment)
                .unwrap()
                .command,
            baked_entry
        );
        let image = locate_dsh(HarnessRuntimePolicy::Image, &environment).unwrap();
        assert_eq!(image.command, ambient.canonicalize().unwrap());
        assert_eq!(image.environment["DSH_ACP_SYSTEM_PROMPT"], "");
        assert!(image.args.is_empty());
        let bridge = npm_bridge(HarnessKind::Dsh).unwrap();
        for (cmd, argv) in [
            ("dsh-acp", vec![]),
            ("sh", vec!["-c".into(), bridge.bootstrap_script()]),
        ] {
            for runtime_policy in [
                HarnessRuntimePolicy::Managed,
                HarnessRuntimePolicy::Ambient,
                HarnessRuntimePolicy::Image,
            ] {
                let located = run_async(locate(
                    runtime_policy,
                    HarnessKind::Dsh,
                    policy,
                    Path::new(cmd),
                    &argv,
                    &environment,
                ))
                .unwrap();
                assert_ne!(located.command, Path::new("sh"));
                assert!(located.args.is_empty());
            }
        }
        let mut missing = environment.clone();
        missing.remove("DSH_ACP_DATA_DIR");
        assert!(
            run_async(locate(
                HarnessRuntimePolicy::Image,
                HarnessKind::Dsh,
                policy,
                Path::new(&command),
                &args,
                &missing
            ))
            .unwrap_err()
            .to_string()
            .contains("DSH_ACP_DATA_DIR")
        );
        for runtime_policy in [
            HarnessRuntimePolicy::Managed,
            HarnessRuntimePolicy::Ambient,
            HarnessRuntimePolicy::Image,
        ] {
            let custom = vec!["-c".into(), "exec custom-dsh".into()];
            let result = run_async(locate(
                runtime_policy,
                HarnessKind::Dsh,
                policy,
                Path::new("sh"),
                &custom,
                &environment,
            ))
            .unwrap();
            assert_eq!(result.args, custom);
        }
    }

    #[tokio::test]
    async fn collected_writable_harness_uses_baked_after_waiting_for_installer_lock() {
        use std::future::Future as _;
        use std::task::Poll;
        let root = tempfile::tempdir().unwrap();
        let cache = root.path().join("cache");
        let baked = root.path().join("baked");
        let kind = HarnessKind::OpenCode;
        let selected = pin(kind);
        for parent in [&cache, &baked.join("harnesses")] {
            complete_fake(
                &parent.join(kind.id()),
                kind,
                selected.install_id,
                selected.entrypoint,
            );
        }
        let install = managed_harness_install_dir(&cache, kind);
        let lock = open_lock(&cache.join(kind.id()).join(INSTALL_LOCK_FILE)).unwrap();
        lock.lock().unwrap();
        let lock = FileLock::new(lock);
        let environment = BTreeMap::from([(
            "MJ_TEST_BAKED_HARNESS_ROOT".into(),
            baked.display().to_string(),
        )]);
        let mut resolving = Box::pin(resolve_at_async(
            &cache,
            kind,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        ));
        // With no Node preparation on this path, the first pending poll is the
        // held installer lock, after the complete writable cache was checked.
        std::future::poll_fn(|cx| {
            assert!(resolving.as_mut().poll(cx).is_pending());
            Poll::Ready(())
        })
        .await;
        std::fs::remove_dir_all(&install).unwrap();
        drop(lock);
        let managed = resolving.await.unwrap();
        assert_eq!(
            managed.entrypoint,
            mj_core::harness_runtime::baked_harness_install_dir(&baked, kind)
                .join(selected.entrypoint)
        );
        assert!(managed.lease_path.is_none());
        assert!(managed.cache_root.is_none());
        assert!(!install.exists());
    }

    #[test]
    fn baked_harnesses_preserve_writable_cache_and_launch_overrides() {
        let root = tempfile::tempdir().unwrap();
        let cache = root.path().join("cache");
        let baked = root.path().join("baked");
        let mut environment = fake_node_tools(root.path(), &root.path().join("installs"));
        environment.insert(
            "HOME".into(),
            root.path().join("home").display().to_string(),
        );
        environment.insert(
            "MJ_TEST_BAKED_HARNESS_ROOT".into(),
            baked.display().to_string(),
        );
        environment.insert(
            "XDG_CACHE_HOME".into(),
            root.path().join("xdg").display().to_string(),
        );
        let runtime = tokio::runtime::Runtime::new().unwrap();
        environment.insert(
            HarnessKind::Antigravity.home_env().into(),
            root.path().join("agy-home").display().to_string(),
        );
        environment.insert(
            "DSH_ACP_DATA_DIR".into(),
            root.path().join("dsh-home").display().to_string(),
        );
        for (kind, variable) in [
            (HarnessKind::Dsh, "DSH_ACP_DSH_HOME"),
            (HarnessKind::Codex, "CODEX_PATH"),
            (HarnessKind::Claude, "CLAUDE_CODE_EXECUTABLE"),
            (HarnessKind::Muse, "MUSE_CLI"),
            (HarnessKind::OpenCode, "OPENCODE_DISABLE_AUTOUPDATE"),
            (HarnessKind::Antigravity, "AGY_CLI_DISABLE_AUTO_UPDATE"),
        ] {
            let selected = pin(kind);
            complete_fake(
                &baked.join("harnesses").join(kind.id()),
                kind,
                selected.install_id,
                selected.entrypoint,
            );
            let dir = mj_core::harness_runtime::baked_harness_install_dir(&baked, kind);
            std::fs::remove_file(dir.join(LEASE_FILE)).unwrap();
            if kind == HarnessKind::Muse {
                executable(
                    &dir.join("node_modules/.bin/muse-acp"),
                    "#!/bin/sh\nexit 0\n",
                );
            }
            let (command, args) = mj_core::harness_runtime::fallback_launch(
                kind,
                ExecutionPolicy::ConfiguredApprovals,
            );
            for policy in [HarnessRuntimePolicy::Managed, HarnessRuntimePolicy::Ambient] {
                let located = runtime
                    .block_on(locate(
                        policy,
                        kind,
                        ExecutionPolicy::ConfiguredApprovals,
                        Path::new(&command),
                        &args,
                        &environment,
                    ))
                    .unwrap();
                assert_eq!(located.entrypoint, Some(dir.join(selected.entrypoint)));
                assert!(located.managed.unwrap().lease_path.is_none());
            }
            let managed = runtime
                .block_on(resolve_at_async(
                    &cache,
                    kind,
                    ExecutionPolicy::ConfiguredApprovals,
                    &environment,
                ))
                .unwrap();
            assert_eq!(managed.entrypoint, dir.join(selected.entrypoint));
            assert!(managed.environment.contains_key(variable));
            assert!(managed.lease_path.is_none());
            assert!(managed.cache_root.is_none());
            assert!(!cache.exists());
            assert!(!root.path().join("xdg").exists());
            assert!(!dir.join(LEASE_FILE).exists());
            if kind == HarnessKind::Muse {
                assert_eq!(managed.command, dir.join("node_modules/.bin/muse-acp"));
            }
            for relative in [false, true] {
                let mut no_cache = environment.clone();
                no_cache.remove("HOME");
                no_cache.remove("XDG_CACHE_HOME");
                if relative {
                    no_cache.insert("XDG_CACHE_HOME".into(), "relative-cache".into());
                }
                let resolved = runtime
                    .block_on(resolve_with_environment(
                        kind,
                        ExecutionPolicy::ConfiguredApprovals,
                        &no_cache,
                    ))
                    .unwrap();
                assert_eq!(resolved.entrypoint, dir.join(selected.entrypoint));
                assert!(resolved.lease_path.is_none());
                assert!(resolved.cache_root.is_none());
                no_cache.remove("MJ_TEST_BAKED_HARNESS_ROOT");
                let error = runtime
                    .block_on(resolve_with_environment(
                        kind,
                        ExecutionPolicy::ConfiguredApprovals,
                        &no_cache,
                    ))
                    .unwrap_err();
                assert!(
                    error.to_string().contains(if relative {
                        "must be absolute"
                    } else {
                        "HOME or XDG_CACHE_HOME"
                    }),
                    "{error:#}"
                );
            }
            complete_fake(
                &cache.join(kind.id()),
                kind,
                selected.install_id,
                selected.entrypoint,
            );
            let writable = runtime
                .block_on(resolve_at_async(
                    &cache,
                    kind,
                    ExecutionPolicy::ConfiguredApprovals,
                    &environment,
                ))
                .unwrap();
            assert_eq!(
                writable.entrypoint,
                managed_harness_install_dir(&cache, kind).join(selected.entrypoint)
            );
            assert!(writable.lease_path.is_some());
            drop(writable);
            let cached = managed_harness_install_dir(&cache, kind);
            std::fs::remove_file(cached.join(MANIFEST_FILE)).unwrap();
            let fallback = runtime
                .block_on(resolve_at_async(
                    &cache,
                    kind,
                    ExecutionPolicy::ConfiguredApprovals,
                    &environment,
                ))
                .unwrap();
            assert_eq!(fallback.entrypoint, dir.join(selected.entrypoint));
            assert!(fallback.lease_path.is_none());
            assert!(fallback.cache_root.is_none());
            assert!(!cached.join(MANIFEST_FILE).exists());
            std::fs::remove_dir_all(&cache).unwrap();
            if kind == HarnessKind::Codex {
                std::fs::write(
                    dir.join(MANIFEST_FILE),
                    serde_json::to_vec(&ManagedHarnessManifest::for_install(kind, "stale"))
                        .unwrap(),
                )
                .unwrap();
                let fallback = runtime
                    .block_on(resolve_at_async(
                        &cache,
                        kind,
                        ExecutionPolicy::ConfiguredApprovals,
                        &environment,
                    ))
                    .unwrap();
                assert!(fallback.lease_path.is_some());
                assert_eq!(
                    fallback.entrypoint,
                    managed_harness_install_dir(&cache, kind).join(selected.entrypoint)
                );
                drop(fallback);
                std::fs::remove_dir_all(&cache).unwrap();
            }
        }
    }

    #[test]
    fn npm_cache_is_temporary_on_success_and_failure() {
        let root = tempfile::tempdir().unwrap();
        let staging = root.path().join("staging");
        std::fs::create_dir(&staging).unwrap();
        let bin = root.path().join("bin");
        executable(
            &bin.join("npm"),
            r#"#!/bin/sh
case "$npm_config_cache" in */.install-npm-cache-*) ;; *) exit 72 ;; esac
mkdir -p "$npm_config_cache/_cacache"
if [ "$1" = install-scripts ]; then
    echo "$npm_config_cache" >> "$MJ_CACHE_RECEIPT"
    echo '{"allowScripts":[]}'
    exit 0
fi
[ "$1" = ci ] && [ "$5" = --cache ] && [ "$6" = "$npm_config_cache" ] || exit 71
echo "$npm_config_cache" > "$MJ_CACHE_RECEIPT"
exit "$MJ_NPM_STATUS"
"#,
        );
        let runtime = tokio::runtime::Runtime::new().unwrap();
        for status in ["0", "1"] {
            let environment = BTreeMap::from([
                ("PATH".into(), format!("{}:/usr/bin:/bin", bin.display())),
                (
                    "MJ_CACHE_RECEIPT".into(),
                    root.path().join("receipt").display().to_string(),
                ),
                ("MJ_NPM_STATUS".into(), status.into()),
                (
                    "npm_config_cache".into(),
                    root.path().join("wrong-cache").display().to_string(),
                ),
            ]);
            let result = runtime.block_on(install_npm(
                &staging,
                b"{}",
                b"{}",
                HarnessKind::Codex,
                &environment,
            ));
            assert_eq!(result.is_ok(), status == "0");
            let used = std::fs::read_to_string(root.path().join("receipt")).unwrap();
            assert!(used.contains(".install-npm-cache-"));
            let paths: Vec<_> = used.lines().collect();
            assert_eq!(paths.len(), if status == "0" { 2 } else { 1 });
            assert!(paths.iter().all(|path| *path == paths[0]));
            assert!(!Path::new(paths[0]).exists());
            assert!(!root.path().join("wrong-cache").exists());
        }
    }

    #[test]
    fn baked_node_receipt_and_path_skip_subprocesses_and_writes() {
        let root = tempfile::tempdir().unwrap();
        let metadata = crate::runtime_manifests::manifest("node").unwrap();
        let mut environment = BTreeMap::from([
            (
                "MJ_TEST_BAKED_HARNESS_ROOT".into(),
                root.path().display().to_string(),
            ),
            (
                "HOME".into(),
                root.path().join("unused-home").display().to_string(),
            ),
        ]);
        let Some(baked) = baked_node_dir(&environment, &metadata).unwrap() else {
            return;
        };
        std::fs::create_dir_all(baked.join("bin")).unwrap();
        for name in ["node", "npm", "npx"] {
            let path = baked.join("bin").join(name);
            std::fs::write(&path, "#!/bin/sh\nexit 99\n").unwrap();
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o555)).unwrap();
        }
        std::fs::write(
            baked.join(mj_core::harness_runtime::BAKED_NODE_MANIFEST_FILE),
            serde_json::to_vec(&mj_core::harness_runtime::BakedNodeManifest::current()).unwrap(),
        )
        .unwrap();
        environment.insert(
            "PATH".into(),
            root.path().join("missing").display().to_string(),
        );
        let runtime = tokio::runtime::Runtime::new().unwrap();
        let selected = runtime
            .block_on(ensure_node_runtime_with_minimum(
                &mut environment,
                NODE_MINIMUM_VERSION,
            ))
            .unwrap()
            .unwrap();
        assert_eq!(selected.path(), baked);
        assert!(selected.lease_path().is_none());
        let old_bin = root.path().join("old-node");
        executable(&old_bin.join("node"), "#!/bin/sh\necho v18.0.0\n");
        environment.insert("PATH".into(), old_bin.display().to_string());
        let replacement = runtime
            .block_on(ensure_node_runtime_with_minimum(
                &mut environment,
                NODE_MINIMUM_VERSION,
            ))
            .unwrap()
            .unwrap();
        assert_eq!(replacement.path(), baked);

        assert!(
            runtime
                .block_on(ensure_node_runtime_with_minimum(
                    &mut environment,
                    NODE_MINIMUM_VERSION
                ))
                .unwrap()
                .is_none()
        );
        assert!(!root.path().join("unused-home").exists());
        assert!(!baked.join(LEASE_FILE).exists());
        for relative in [false, true] {
            let mut no_cache = environment.clone();
            no_cache.remove("HOME");
            no_cache.remove("XDG_CACHE_HOME");
            no_cache.insert(
                "PATH".into(),
                root.path().join("missing").display().to_string(),
            );
            if relative {
                no_cache.insert("XDG_CACHE_HOME".into(), "relative-cache".into());
            }
            let selected = runtime
                .block_on(ensure_node_runtime_with_minimum(
                    &mut no_cache,
                    NODE_MINIMUM_VERSION,
                ))
                .unwrap()
                .unwrap();
            assert_eq!(selected.path(), baked);
            assert!(selected.lease_path().is_none());
            no_cache.remove("MJ_TEST_BAKED_HARNESS_ROOT");
            no_cache.insert(
                "PATH".into(),
                root.path().join("missing").display().to_string(),
            );
            let error = runtime
                .block_on(ensure_node_runtime_with_minimum(
                    &mut no_cache,
                    NODE_MINIMUM_VERSION,
                ))
                .unwrap_err();
            assert!(
                error.to_string().contains(if relative {
                    "must be absolute"
                } else {
                    "HOME or XDG_CACHE_HOME"
                }),
                "{error:#}"
            );
        }
        environment.insert(
            "XDG_CACHE_HOME".into(),
            root.path().join("writable").display().to_string(),
        );
        let cached_root = managed_node_cache_root(
            environment.get("XDG_CACHE_HOME").map(OsStr::new),
            environment.get("HOME").map(OsStr::new),
        )
        .unwrap();
        let cached = cached_root.join(baked.file_name().unwrap());
        std::fs::create_dir_all(&cached).unwrap();
        environment.insert(
            "PATH".into(),
            root.path().join("missing").display().to_string(),
        );
        let fallback = runtime
            .block_on(ensure_node_runtime_with_minimum(
                &mut environment,
                NODE_MINIMUM_VERSION,
            ))
            .unwrap()
            .unwrap();
        assert_eq!(fallback.path(), baked);
        assert!(fallback.lease_path().is_none());
        assert!(!cached.join("bin").exists());
        assert!(!cached.join(LEASE_FILE).exists());
        runtime.block_on(async {
            use std::future::Future as _;
            use std::task::Poll;
            let lock = open_lock(&cached_root.join(INSTALL_LOCK_FILE)).unwrap();
            lock.lock().unwrap();
            let lock = FileLock::new(lock);
            let mut installing = Box::pin(install_managed_node(
                &cached_root,
                &mut environment,
                &metadata,
                NODE_MINIMUM_VERSION,
            ));
            std::future::poll_fn(|cx| {
                assert!(installing.as_mut().poll(cx).is_pending());
                Poll::Ready(())
            })
            .await;
            std::fs::remove_dir_all(&cached).unwrap();
            drop(lock);
            let node = installing.await.unwrap();
            assert_eq!(node.path(), baked);
            assert!(node.lease_path().is_none());
            assert!(!cached.exists());
        });
        assert!(!baked_node_is_usable(&baked, "99.0.0", &metadata).unwrap());
        let mut missing_interpreter = metadata.clone();
        missing_interpreter["platforms"][current_node_platform()]["interpreter"] = root
            .path()
            .join("missing-interpreter")
            .display()
            .to_string()
            .into();
        assert!(!baked_node_is_usable(&baked, NODE_MINIMUM_VERSION, &missing_interpreter).unwrap());
        std::fs::write(
            baked.join(mj_core::harness_runtime::BAKED_NODE_MANIFEST_FILE),
            "{}",
        )
        .unwrap();
        assert!(!baked_node_is_usable(&baked, NODE_MINIMUM_VERSION, &metadata).unwrap());
    }

    #[test]
    #[ignore = "downloads the pinned Grok artifact into a disposable cache"]
    fn grok_real_install_launches_from_final_directory() {
        let parent =
            Path::new(env!("CARGO_MANIFEST_DIR")).join("../target/grok-install-validation");
        std::fs::create_dir_all(&parent).unwrap();
        let temp = tempfile::tempdir_in(parent).unwrap();
        let environment = crate::login_environment::discover().unwrap();
        let managed = resolve_at(
            temp.path(),
            HarnessKind::Grok,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        )
        .unwrap();
        for path in [
            managed.command.clone(),
            managed.command.with_file_name("agent"),
        ] {
            let mut command = Command::new(path);
            command.arg("--version");
            apply_environment(&mut command, &environment);
            run_checked(&mut command, "verify relocated Grok launcher").unwrap();
        }
    }

    #[test]
    #[ignore = "downloads the pinned Kimi artifact into a disposable cache"]
    fn kimi_real_install_launches_from_final_directory() {
        let parent =
            Path::new(env!("CARGO_MANIFEST_DIR")).join("../target/kimi-install-validation");
        std::fs::create_dir_all(&parent).unwrap();
        let temp = tempfile::tempdir_in(parent).unwrap();
        let environment = crate::login_environment::discover().unwrap();
        let managed = resolve_at(
            temp.path(),
            HarnessKind::Kimi,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        )
        .unwrap();
        let mut command = Command::new(&managed.command);
        command.arg("--version");
        apply_environment(&mut command, &environment);
        run_checked(&mut command, "verify relocated Kimi executable").unwrap();
    }

    #[test]
    fn direct_kimi_artifact_installs_the_pinned_executable() {
        let temp = tempfile::tempdir().unwrap();
        let body = b"#!/bin/sh\necho kimi-fixture\n".to_vec();
        let server = ArtifactServer::serve(body.clone());
        let fixture = temp.path().join("kimi-artifact");
        std::fs::write(&fixture, &body).unwrap();
        let mut metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/kimi/runtime.json")).unwrap();
        metadata["platforms"][current_node_platform()]["sha256"] =
            serde_json::Value::String(mj_core::hex::file_sha256(&fixture).unwrap());
        let environment =
            BTreeMap::from([("MJ_TEST_KIMI_ARTIFACT_BASE".to_owned(), server.url.clone())]);
        let staging = temp.path().join("staging");
        std::fs::create_dir_all(&staging).unwrap();

        run_async(install_kimi_from_metadata(
            &staging,
            &environment,
            &metadata,
        ))
        .unwrap();

        // The installed file was just written by this process, so it runs
        // through `/bin/sh` rather than being exec'd: see `install_fake_command`
        // on ETXTBSY.
        let launcher = staging.join("bin/kimi");
        assert!(entrypoint_is_executable(&launcher));
        let output =
            mj_core::subprocess::run_with_input(Command::new("/bin/sh").arg(&launcher), &[])
                .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, b"kimi-fixture\n");
    }

    #[test]
    fn direct_grok_artifact_installs_relocatable_launchers() {
        let temp = tempfile::tempdir().unwrap();
        let body = b"#!/bin/sh\necho grok-fixture\n";
        let compressed = ruzstd::encoding::compress_to_vec(
            &body[..],
            ruzstd::encoding::CompressionLevel::Fastest,
        );
        let server = ArtifactServer::serve(compressed.clone());
        let fixture = temp.path().join("grok-artifact.zst");
        std::fs::write(&fixture, &compressed).unwrap();
        let mut metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/grok/runtime.json")).unwrap();
        metadata["platforms"][current_node_platform()]["sha256"] =
            serde_json::Value::String(mj_core::hex::file_sha256(&fixture).unwrap());
        let environment =
            BTreeMap::from([("MJ_TEST_GROK_ARTIFACT_BASE".to_owned(), server.url.clone())]);
        let staging = temp.path().join("staging");
        let relocated = temp.path().join("relocated");
        std::fs::create_dir_all(&staging).unwrap();

        run_async(install_grok_from_metadata(
            &staging,
            &environment,
            &metadata,
        ))
        .unwrap();
        std::fs::rename(&staging, &relocated).unwrap();

        // The launchers were just written by this process, so they run through
        // `/bin/sh` rather than being exec'd: see `install_fake_command` on
        // ETXTBSY. `sh` still opens `agent` through its relative link.
        for launcher in ["grok", "agent"] {
            let path = relocated.join("bin").join(launcher);
            if launcher == "agent" {
                assert_eq!(std::fs::read_link(&path).unwrap(), Path::new("grok"));
            } else {
                assert!(path.is_file());
            }
            assert!(entrypoint_is_executable(&path));
            let output =
                mj_core::subprocess::run_with_input(Command::new("/bin/sh").arg(&path), &[])
                    .unwrap();
            assert!(output.status.success());
            assert_eq!(output.stdout, b"grok-fixture\n");
        }
    }

    #[test]
    fn antigravity_archive_is_verified_before_extracting_the_native_entrypoint() {
        let temp = tempfile::tempdir().unwrap();
        let archive = temp.path().join("fixture.tar.gz");
        let body = b"#!/bin/sh\nprintf 'agy-fixture\\n'\n";
        let encoder = flate2::write::GzEncoder::new(
            File::create(&archive).unwrap(),
            flate2::Compression::default(),
        );
        let mut builder = tar::Builder::new(encoder);
        let mut header = tar::Header::new_gnu();
        header.set_size(body.len() as u64);
        header.set_mode(0o755);
        header.set_cksum();
        builder
            .append_data(&mut header, "antigravity", &body[..])
            .unwrap();
        builder.into_inner().unwrap().finish().unwrap();
        let server = ArtifactServer::serve(std::fs::read(&archive).unwrap());
        let mut metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/antigravity/runtime.json")).unwrap();
        metadata["platforms"][current_node_platform()]["url"] = server.url.clone().into();
        metadata["platforms"][current_node_platform()]["sha256"] =
            mj_core::hex::file_sha256(&archive).unwrap().into();
        let staging = temp.path().join("install");
        std::fs::create_dir(&staging).unwrap();
        run_async(install_antigravity_from_metadata(
            &staging,
            &BTreeMap::new(),
            &metadata,
        ))
        .unwrap();
        // Just extracted by this process, so it runs through `/bin/sh` rather
        // than being exec'd: see `install_fake_command` on ETXTBSY.
        let entrypoint = staging.join("bin/agy");
        assert!(entrypoint_is_executable(&entrypoint));
        let output =
            mj_core::subprocess::run_with_input(Command::new("/bin/sh").arg(&entrypoint), &[])
                .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, b"agy-fixture\n");
        let failed = temp.path().join("failed");
        std::fs::create_dir(&failed).unwrap();
        metadata["platforms"][current_node_platform()]["sha256"] = "0".repeat(64).into();
        let error = run_async(install_antigravity_from_metadata(
            &failed,
            &BTreeMap::new(),
            &metadata,
        ))
        .unwrap_err();
        assert!(error.to_string().contains("checksum mismatch"));
        assert!(!failed.join("agy.tar.gz").exists());
        assert!(!failed.join("bin/agy").exists());
    }

    // Hard-won: #1520: Antigravity bypassed managed preparation and failed on empty targets.
    #[test]
    fn antigravity_runtime_policies_resolve_one_pinned_cli_and_preserve_the_account() {
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("account with spaces");
        let cache = temp.path().join("cache");
        let root = cache.join("mjolnir/harnesses/antigravity");
        let selected = pin(HarnessKind::Antigravity);
        std::fs::create_dir_all(&root).unwrap();
        complete_fake(
            &root,
            HarnessKind::Antigravity,
            selected.install_id,
            selected.entrypoint,
        );
        let managed_path = root.join(selected.install_id).join(selected.entrypoint);
        let tools = temp.path().join("tools");
        std::fs::create_dir(&tools).unwrap();
        let environment = BTreeMap::from([
            ("HOME".into(), temp.path().to_string_lossy().into_owned()),
            (
                "XDG_CACHE_HOME".into(),
                cache.to_string_lossy().into_owned(),
            ),
            ("PATH".into(), tools.to_string_lossy().into_owned()),
            (
                "MJ_ANTIGRAVITY_HOME".into(),
                home.to_string_lossy().into_owned(),
            ),
        ]);
        let policy = ExecutionPolicy::Unconstrained;
        let (command, args) =
            mj_core::harness_runtime::fallback_launch(HarnessKind::Antigravity, policy);
        let resolve = |runtime| {
            run_async(locate(
                runtime,
                HarnessKind::Antigravity,
                policy,
                Path::new(&command),
                &args,
                &environment,
            ))
        };
        let missing = resolve(HarnessRuntimePolicy::Ambient).unwrap();
        assert_eq!(missing.command, managed_path);
        assert!(missing.managed.is_some());
        assert_eq!(missing.environment["AGY_CLI_DISABLE_AUTO_UPDATE"], "true");
        assert!(
            missing
                .args
                .windows(2)
                .any(|pair| pair == ["--gemini-dir", home.to_str().unwrap()])
        );
        assert!(
            missing
                .args
                .iter()
                .any(|arg| arg == "--dangerously-skip-permissions")
        );
        let ambient = tools.join("agy");
        // Lookup canonicalizes executable symlinks; use a real script rather
        // than the shared fake-command dispatcher's symlink.
        std::fs::write(
            &ambient,
            format!(
                "#!/bin/sh\n[ \"$AGY_CLI_DISABLE_AUTO_UPDATE\" = true ] || exit 23\necho {}\n",
                mj_core::harness_runtime::ANTIGRAVITY_VERSION
            ),
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&ambient, std::fs::Permissions::from_mode(0o755)).unwrap();
        let matching = resolve(HarnessRuntimePolicy::Ambient).unwrap();
        // Canonical, like the lookup: macOS keeps temporary directories under
        // the /var -> /private/var link.
        assert_eq!(matching.command, ambient.canonicalize().unwrap());
        assert!(matching.managed.is_none());
        let managed = resolve(HarnessRuntimePolicy::Managed).unwrap();
        assert_eq!(managed.command, managed_path);
        std::fs::write(&ambient, "#!/bin/sh\necho 0.0.0\n").unwrap();
        assert_eq!(
            resolve(HarnessRuntimePolicy::Ambient).unwrap().command,
            managed_path
        );
        assert!(
            resolve(HarnessRuntimePolicy::Image)
                .unwrap_err()
                .to_string()
                .contains("image must provide agy")
        );
        let custom = run_async(locate(
            HarnessRuntimePolicy::Managed,
            HarnessKind::Antigravity,
            policy,
            Path::new("/custom/agy"),
            &[],
            &environment,
        ))
        .unwrap();
        assert_eq!(custom.command, Path::new("/custom/agy"));
        assert!(custom.managed.is_none());
    }

    #[tokio::test]
    #[ignore = "downloads the pinned Antigravity artifact into an isolated cache"]
    async fn antigravity_real_install_is_concurrent_reusable_and_keeps_its_lease() {
        let temp = tempfile::tempdir().unwrap();
        let environment = BTreeMap::from([
            ("HOME".into(), temp.path().to_string_lossy().into_owned()),
            (
                "XDG_CACHE_HOME".into(),
                temp.path().join("cache").to_string_lossy().into_owned(),
            ),
            (
                "MJ_ANTIGRAVITY_HOME".into(),
                temp.path()
                    .join("login with spaces")
                    .to_string_lossy()
                    .into_owned(),
            ),
        ]);
        let policy = ExecutionPolicy::ConfiguredApprovals;
        let (command, args) =
            mj_core::harness_runtime::fallback_launch(HarnessKind::Antigravity, policy);
        let resolve = || {
            locate(
                HarnessRuntimePolicy::Managed,
                HarnessKind::Antigravity,
                policy,
                Path::new(&command),
                &args,
                &environment,
            )
        };
        let (first, second) = tokio::join!(resolve(), resolve());
        let first = first.unwrap();
        let second = second.unwrap();
        assert_eq!(first.command, second.command);
        let mut probe = tokio::process::Command::new(&first.command);
        probe.arg("--version").envs(&first.environment);
        let output = mj_core::subprocess::capture(&mut probe).await.unwrap();
        assert!(output.status.success());
        assert_eq!(
            String::from_utf8_lossy(&output.stdout).trim(),
            mj_core::harness_runtime::ANTIGRAVITY_VERSION
        );
        let managed = first.managed.as_ref().unwrap();
        let root = managed.cache_root.as_ref().unwrap().join("antigravity");
        gc_harness_root(&root, "a-newer-pin").unwrap();
        assert!(first.command.exists());
        let third = resolve().await.unwrap();
        assert_eq!(third.command, first.command);
        let executable = first.command.clone();
        drop(first);
        drop(second);
        drop(third);
        gc_harness_root(&root, "a-newer-pin").unwrap();
        assert!(!executable.exists());
    }

    #[test]
    fn archive_extraction_selects_only_the_expected_regular_file() {
        let temp = tempfile::tempdir().unwrap();
        let archive = temp.path().join("opencode.tgz");
        let encoder = flate2::write::GzEncoder::new(
            File::create(&archive).unwrap(),
            flate2::Compression::default(),
        );
        let mut builder = tar::Builder::new(encoder);
        for (path, body) in [
            ("package/bin/opencode", "#!/bin/sh\necho ok\n"),
            ("package/unrelated", "must not be extracted\n"),
        ] {
            let mut header = tar::Header::new_gnu();
            header.set_size(body.len() as u64);
            header.set_mode(0o755);
            header.set_cksum();
            builder
                .append_data(&mut header, path, body.as_bytes())
                .unwrap();
        }
        builder.into_inner().unwrap().finish().unwrap();
        let destination = temp.path().join("opencode");

        extract_archive_file(
            &archive,
            Path::new("package/bin/opencode"),
            &destination,
            &tokio_util::sync::CancellationToken::new(),
        )
        .unwrap();

        assert_eq!(
            std::fs::read(&destination).unwrap(),
            b"#!/bin/sh\necho ok\n"
        );
        assert!(!temp.path().join("package/unrelated").exists());
    }

    #[test]
    fn link_relocation_preserves_relative_and_external_links_without_following_them() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join("staging");
        executable(&root.join("bin/tool"), "#!/bin/sh\nexit 0\n");
        let external = temp.path().join("external");
        std::fs::create_dir(&external).unwrap();
        std::os::unix::fs::symlink("tool", root.join("bin/relative")).unwrap();
        std::os::unix::fs::symlink(&external, root.join("external")).unwrap();
        std::os::unix::fs::symlink(root.join("bin/tool"), external.join("untouched")).unwrap();
        relativize_internal_links(&root, &root).unwrap();
        assert_eq!(
            std::fs::read_link(root.join("bin/relative")).unwrap(),
            Path::new("tool")
        );
        assert_eq!(std::fs::read_link(root.join("external")).unwrap(), external);
        assert_eq!(
            std::fs::read_link(external.join("untouched")).unwrap(),
            root.join("bin/tool")
        );
    }

    #[test]
    fn invalid_install_is_not_removed_while_leased() {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let selected = pin(HarnessKind::Grok);
        let install = cache.join("grok").join(selected.install_id);
        complete_fake(
            &cache.join("grok"),
            HarnessKind::Grok,
            selected.install_id,
            "bin/grok",
        );
        executable(&install.join("bin/agent"), "#!/bin/sh\nexit 0\n");
        let lease = acquire_supervisor_lease(&install.join(LEASE_FILE)).unwrap();
        std::fs::remove_file(install.join("bin/grok")).unwrap();
        let error = resolve_at(
            &cache,
            HarnessKind::Grok,
            ExecutionPolicy::ConfiguredApprovals,
            &BTreeMap::new(),
        )
        .unwrap_err();
        assert!(error.to_string().contains("repair deferred"));
        assert!(install.exists());
        drop(lease);
    }

    #[test]
    fn pending_install_scripts_names_packages_npm_blocked() {
        // Recorded from npm 12.0.2, which blocks dependency install scripts
        // unless the root package lists them in allowScripts.
        let recorded = r#"{"allowScripts":[{"name":"esbuild","changes":[{"key":"esbuild@0.25.0","change":"pending"}]}]}"#;
        assert_eq!(
            pending_install_scripts(recorded).unwrap(),
            vec!["esbuild@0.25.0"]
        );
        assert!(
            pending_install_scripts(r#"{"allowScripts":[]}"#)
                .unwrap()
                .is_empty()
        );
        assert!(pending_install_scripts("not json").is_err());
    }

    #[test]
    fn node_pin_matches_runtime_metadata() {
        let metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/node/runtime.json"))
                .expect("parse Node.js runtime metadata");
        assert_eq!(metadata["version"], NODE_VERSION);
    }

    #[test]
    fn kimi_pin_matches_runtime_metadata() {
        use mj_core::harness_runtime::KIMI_VERSION;

        let metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/kimi/runtime.json"))
                .expect("parse Kimi runtime metadata");
        assert_eq!(metadata["version"], KIMI_VERSION);
        assert!(metadata["platforms"][current_node_platform()]["sha256"].is_string());
    }

    #[test]
    fn grok_pin_matches_runtime_metadata() {
        use mj_core::harness_runtime::GROK_VERSION;

        let metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/grok/runtime.json"))
                .expect("parse Grok runtime metadata");
        assert_eq!(metadata["version"], GROK_VERSION);
        assert!(metadata["platforms"][current_node_platform()]["sha256"].is_string());
    }

    #[test]
    fn node_download_uses_a_validated_https_mirror() {
        let file = format!("node-v{NODE_VERSION}-linux-x64.tar.gz");
        let empty = BTreeMap::new();
        assert_eq!(
            node_distribution_url(&empty, &file).unwrap(),
            format!("https://nodejs.org/dist/v{NODE_VERSION}/{file}")
        );

        let environment = BTreeMap::from([(
            "NVM_NODEJS_ORG_MIRROR".into(),
            "https://mirror.example/node/".into(),
        )]);
        assert_eq!(
            node_distribution_url(&environment, &file).unwrap(),
            format!("https://mirror.example/node/v{NODE_VERSION}/{file}")
        );

        // An explicitly empty NODEJS_ORG_MIRROR clears the inherited NVM one.
        let environment = BTreeMap::from([
            ("NODEJS_ORG_MIRROR".into(), String::new()),
            (
                "NVM_NODEJS_ORG_MIRROR".into(),
                "https://nvm.example/node".into(),
            ),
        ]);
        assert_eq!(
            node_distribution_url(&environment, &file).unwrap(),
            format!("https://nodejs.org/dist/v{NODE_VERSION}/{file}")
        );

        let environment = BTreeMap::from([
            (
                "NVM_NODEJS_ORG_MIRROR".into(),
                "https://nvm.example/node".into(),
            ),
            (
                "NODEJS_ORG_MIRROR".into(),
                "https://mjolnir.example/node/".into(),
            ),
        ]);
        assert_eq!(
            node_distribution_url(&environment, &file).unwrap(),
            format!("https://mjolnir.example/node/v{NODE_VERSION}/{file}")
        );

        for mirror in [
            "http://mirror.example/node",
            "https://user:secret@mirror.example/node",
            "https://mirror.example/node?token=secret",
            "http://user:secret@mirror.example/node",
            "not a url secret",
            "user:secret@mirror.example/node",
        ] {
            let environment = BTreeMap::from([("NODEJS_ORG_MIRROR".into(), mirror.into())]);
            let Err(error) = node_distribution_url(&environment, &file) else {
                panic!("{mirror:?} was accepted");
            };
            // The daemon logs this error, so it must not echo the secret.
            let message = format!("{error:#}");
            assert!(
                message.contains("NODEJS_ORG_MIRROR") && !message.contains("secret"),
                "{message}"
            );
        }
    }

    #[test]
    fn linux_node_artifact_requires_its_program_interpreter() {
        let metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/node/runtime.json")).unwrap();
        let mut platform = metadata["platforms"][current_node_platform()].clone();
        platform["interpreter"] = serde_json::Value::String(
            "/definitely/missing/mjolnir-node-program-interpreter".into(),
        );
        let error = ensure_node_artifact_platform(&platform).unwrap_err();
        assert!(error.to_string().contains("required program interpreter"));
        assert!(error.to_string().contains("Install a supported Node.js"));
    }

    #[test]
    fn muse_pin_matches_runtime_metadata() {
        use mj_core::harness_runtime::{MUSE_ACP_PACKAGE, MUSE_ACP_VERSION, MUSE_VERSION};
        let metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/muse/runtime.json"))
                .expect("parse Muse runtime metadata");
        assert_eq!(metadata["muse_version"], MUSE_VERSION);
        let bridge = mj_core::harness_runtime::npm_bridge(HarnessKind::Muse)
            .expect("Muse installs its adapter from npm");
        assert_eq!(bridge.package, MUSE_ACP_PACKAGE);
        assert_eq!(bridge.version, MUSE_ACP_VERSION);
        let selected = pin(HarnessKind::Muse);
        assert_eq!(
            selected.install_id,
            format!("muse-acp-{MUSE_ACP_VERSION}_muse-{MUSE_VERSION}")
        );
        assert_eq!(
            selected.display_version,
            format!("muse-acp {MUSE_ACP_VERSION} + Muse Code {MUSE_VERSION}")
        );
        let native = pin(HarnessKind::MuseNative);
        assert_eq!(
            native.install_id,
            format!("muse-native-{MUSE_VERSION}"),
            "the native adapter installs only the pinned Muse binary"
        );
        assert_eq!(
            native.display_version,
            format!("Muse Code {MUSE_VERSION} (native ACP)")
        );
        assert_eq!(native.entrypoint, "bin/muse");
        assert_eq!(native.cli_entrypoint, "bin/muse");
        assert!(mj_core::harness_runtime::npm_bridge(HarnessKind::MuseNative).is_none());
    }

    #[test]
    fn checksum_failure_removes_the_downloaded_artifact() {
        let temp = tempfile::tempdir().unwrap();
        let server = ArtifactServer::serve(b"corrupted".to_vec());
        let environment = BTreeMap::new();
        let output = temp.path().join("download");
        let error = download_verified(
            &format!("{}/muse", server.url),
            &output,
            &"0".repeat(64),
            &environment,
        )
        .unwrap_err();
        assert!(error.to_string().contains("checksum mismatch"));
        assert!(!output.exists());
    }

    #[test]
    #[ignore = "installs the pinned Muse runtime from its publisher"]
    fn muse_real_install_is_verified_concurrent_and_reusable() {
        let parent =
            Path::new(env!("CARGO_MANIFEST_DIR")).join("../target/muse-integration-inspect");
        std::fs::create_dir_all(&parent).unwrap();
        let temp = tempfile::tempdir_in(parent).unwrap();
        // The adapter runs through npx, so resolution also locates the managed
        // Node cache, which needs a cache base of its own.
        let environment = BTreeMap::from([
            ("HOME".into(), temp.path().to_string_lossy().into_owned()),
            (
                "XDG_CACHE_HOME".into(),
                temp.path().join("cache").to_string_lossy().into_owned(),
            ),
        ]);
        std::thread::scope(|scope| {
            let first = scope.spawn(|| {
                resolve_at(
                    temp.path(),
                    HarnessKind::Muse,
                    ExecutionPolicy::ConfiguredApprovals,
                    &environment,
                )
                .unwrap()
            });
            let second = scope.spawn(|| {
                resolve_at(
                    temp.path(),
                    HarnessKind::Muse,
                    ExecutionPolicy::ConfiguredApprovals,
                    &environment,
                )
                .unwrap()
            });
            let first = first.join().unwrap();
            let second = second.join().unwrap();
            assert_eq!(first.command, second.command);
            assert_eq!(first.command, PathBuf::from("sh"));
            let bridge = npm_bridge(HarnessKind::Muse).unwrap();
            assert_eq!(first.args, vec!["-c".to_owned(), bridge.bootstrap_script()]);
            let mut muse = Command::new(&first.environment["MUSE_CLI"]);
            muse.arg("--version");
            run_checked(&mut muse, "verify installed Muse executable").unwrap();
            assert!(entrypoint_is_executable(Path::new(
                &first.environment["MUSE_CLI"]
            )));
        });
    }
    fn executable(path: &Path, body: &str) {
        let parent = path.parent().unwrap();
        std::fs::create_dir_all(parent).unwrap();
        mj_core::test_hooks::install_fake_command(
            parent,
            path.file_name().unwrap().to_str().unwrap(),
            body,
        );
    }

    fn complete_fake(root: &Path, harness: HarnessKind, install_id: &str, entrypoint: &str) {
        let install = root.join(install_id);
        std::fs::create_dir_all(&install).unwrap();
        executable(&install.join(entrypoint), "#!/bin/sh\nexit 0\n");
        let selected = pin(harness);
        if entrypoint == selected.entrypoint && selected.cli_entrypoint != entrypoint {
            executable(
                &install.join(selected.cli_entrypoint),
                "#!/bin/sh\nexit 0\n",
            );
        }
        open_lock(&install.join(LEASE_FILE)).unwrap();
        let body =
            serde_json::to_vec_pretty(&ManagedHarnessManifest::for_install(harness, install_id))
                .unwrap();
        mj_core::config::atomic_write(&install.join(MANIFEST_FILE), &body).unwrap();
    }

    fn fake_node_tools(root: &Path, installs: &Path) -> BTreeMap<String, String> {
        let bin = root.join("bin");
        executable(
            &bin.join("node"),
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.22.1; fi\n",
        );
        executable(
            &bin.join("npx"),
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.6.2; fi\n",
        );
        executable(
            &bin.join("npm"),
            &format!(
                r#"#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo 12.0.0; exit 0; fi
if [ "$1" = install-scripts ]; then printf '{{"allowScripts":[]}}'; exit 0; fi
printf x >> '{}'
mkdir -p node_modules/.bin
if grep -q 'mjolnir-managed-codex' package.json; then
    bridge={codex_bridge}
    cli={codex_cli}
else
    bridge={claude_bridge}
    cli={claude_cli}
fi
printf '#!/bin/sh\nexit 0\n' > "$bridge.script"
cat > "$cli.script" <<'CLI'
#!/bin/sh
if [ "$1" != --version ]; then exit 2; fi
if [ -n "$MJ_TEST_CLI_PROBES" ]; then printf x >> "$MJ_TEST_CLI_PROBES"; fi
if [ -n "$MJ_TEST_CLI_MISSING_NATIVE" ]; then
    echo 'missing native platform package' >&2
    exit 1
fi
echo 'installed CLI version'
CLI
ln -s '{dispatcher}' "$bridge"
ln -s '{dispatcher}' "$cli"
"#,
                installs.display(),
                dispatcher = mj_core::test_hooks::fake_command_dispatcher().display(),
                codex_bridge = pin(HarnessKind::Codex).entrypoint,
                codex_cli = pin(HarnessKind::Codex).cli_entrypoint,
                claude_bridge = pin(HarnessKind::Claude).entrypoint,
                claude_cli = pin(HarnessKind::Claude).cli_entrypoint,
            ),
        );
        BTreeMap::from([(
            "PATH".to_owned(),
            format!("{}:/usr/bin:/bin", bin.display()),
        )])
    }

    fn fake_node_archive(root: &Path) -> (PathBuf, serde_json::Value) {
        fake_node_archive_with_filler(root, 0)
    }

    /// The fake Node.js archive plus `filler` one-byte files, so extraction
    /// takes long enough for a test to cancel it midway.
    fn fake_node_archive_with_filler(root: &Path, filler: usize) -> (PathBuf, serde_json::Value) {
        let (key, target) = match (std::env::consts::OS, std::env::consts::ARCH) {
            ("linux", "x86_64") => ("linux-x86_64", "linux-x64"),
            ("linux", "aarch64") => ("linux-aarch64", "linux-arm64"),
            ("macos", "x86_64") => ("macos-x86_64", "darwin-x64"),
            ("macos", "aarch64") => ("macos-aarch64", "darwin-arm64"),
            (os, arch) => panic!("managed Node.js test has no artifact for {os}-{arch}"),
        };
        let archive = root.join(format!("node-v{NODE_VERSION}-{target}.tar.gz"));
        let encoder = flate2::write::GzEncoder::new(
            File::create(&archive).unwrap(),
            flate2::Compression::default(),
        );
        let mut builder = tar::Builder::new(encoder);
        let root = format!("node-v{NODE_VERSION}-{target}");
        // The installer runs `node`, `npm` and `npx` as soon as it has
        // unpacked them, and no test may exec a file its own process has just
        // written: see `install_fake_command` on ETXTBSY. So every program in
        // the archive is a link that ends at the checked-in dispatcher, and
        // its behaviour is a `.script` beside the name the installer runs,
        // which only `/bin/sh` reads.
        for (name, body) in [
            ("node", format!("#!/bin/sh\necho v{NODE_VERSION}\n")),
            ("npm", "#!/bin/sh\necho 11.6.2\n".to_owned()),
            ("npx", "#!/bin/sh\necho 11.6.2\n".to_owned()),
        ] {
            let mut header = tar::Header::new_gnu();
            header.set_size(body.len() as u64);
            header.set_mode(0o644);
            header.set_cksum();
            builder
                .append_data(
                    &mut header,
                    format!("{root}/bin/{name}.script"),
                    body.as_bytes(),
                )
                .unwrap();
        }
        let dispatcher = mj_core::test_hooks::script_only_fake_dispatcher();
        // As in a real archive, `npm` and `npx` reach their program through a
        // relative link into `lib`.
        for (path, link) in [
            (format!("{root}/bin/node"), dispatcher.clone()),
            (
                format!("{root}/lib/node_modules/npm/bin/npm-cli.js"),
                dispatcher,
            ),
            (
                format!("{root}/bin/npm"),
                PathBuf::from("../lib/node_modules/npm/bin/npm-cli.js"),
            ),
            (
                format!("{root}/bin/npx"),
                PathBuf::from("../lib/node_modules/npm/bin/npm-cli.js"),
            ),
        ] {
            let mut header = tar::Header::new_gnu();
            header.set_entry_type(tar::EntryType::Symlink);
            header.set_mode(0o777);
            header.set_size(0);
            // `append_link` also records a link target too long for the header.
            builder.append_link(&mut header, path, link).unwrap();
        }
        for index in 0..filler {
            let mut header = tar::Header::new_gnu();
            header.set_size(1);
            header.set_mode(0o644);
            header.set_cksum();
            builder
                .append_data(&mut header, format!("{root}/lib/filler/{index}"), &b"x"[..])
                .unwrap();
        }
        builder.into_inner().unwrap().finish().unwrap();
        let digest = mj_core::hex::file_sha256(&archive).unwrap();
        let mut metadata: serde_json::Value =
            serde_json::from_str(include_str!("../assets/node/runtime.json")).unwrap();
        metadata["platforms"][key]["sha256"] = serde_json::Value::String(digest);
        (archive, metadata)
    }

    struct ArtifactServer {
        url: String,
        server: Arc<tiny_http::Server>,
        thread: Option<std::thread::JoinHandle<()>>,
    }

    impl ArtifactServer {
        fn serve(body: Vec<u8>) -> Self {
            let server = Arc::new(tiny_http::Server::http("127.0.0.1:0").unwrap());
            let address = server.server_addr().to_ip().unwrap();
            let task_server = Arc::clone(&server);
            let body = Arc::new(body);
            let thread = std::thread::spawn(move || {
                for request in task_server.incoming_requests() {
                    let response = tiny_http::Response::from_data((*body).clone());
                    request.respond(response).unwrap();
                }
            });
            Self {
                url: format!("http://{address}"),
                server,
                thread: Some(thread),
            }
        }
    }

    impl Drop for ArtifactServer {
        fn drop(&mut self) {
            self.server.unblock();
            if let Some(thread) = self.thread.take() {
                thread.join().unwrap();
            }
        }
    }

    fn fake_node_server(
        archive: &Path,
        root: &Path,
    ) -> (ArtifactServer, PathBuf, BTreeMap<String, String>) {
        let tools = root.join("tools");
        std::fs::create_dir_all(&tools).unwrap();
        let body = std::fs::read(archive).unwrap();
        let server = ArtifactServer::serve(body);
        let mirror = server.url.clone();
        (
            server,
            tools.clone(),
            BTreeMap::from([
                ("PATH".to_owned(), tools.to_string_lossy().into_owned()),
                ("NODEJS_ORG_MIRROR".to_owned(), mirror),
            ]),
        )
    }

    #[test]
    fn ambient_native_launches_use_target_tools_and_keep_custom_commands() {
        let tools = tempfile::tempdir().unwrap();
        for command in ["kimi", "grok", "opencode", "muse"] {
            mj_core::test_hooks::install_fake_command(tools.path(), command, "#!/bin/sh\nexit 0\n");
        }
        let environment = BTreeMap::from([(
            "PATH".to_owned(),
            tools.path().to_string_lossy().into_owned(),
        )]);
        for harness in [
            HarnessKind::Kimi,
            HarnessKind::Grok,
            HarnessKind::OpenCode,
            HarnessKind::MuseNative,
        ] {
            assert!(
                target_native_harness_is_available(harness, &environment).unwrap(),
                "{} should reuse its target-provided executable",
                harness.display_name()
            );
            assert!(
                !target_native_harness_is_available(harness, &BTreeMap::new()).unwrap(),
                "{} should fall back when its executable is absent",
                harness.display_name()
            );
            let (command, args) =
                mj_core::harness_runtime::fallback_launch(harness, ExecutionPolicy::Unconstrained);
            let located = run_async(locate(
                HarnessRuntimePolicy::Ambient,
                harness,
                ExecutionPolicy::Unconstrained,
                Path::new(&command),
                &args,
                &environment,
            ))
            .unwrap();
            assert!(located.managed.is_none());
            assert_eq!(located.command, Path::new(&command));
        }
        for (harness, command, args) in [
            (
                HarnessKind::Kimi,
                PathBuf::from("/opt/custom-kimi"),
                Vec::new(),
            ),
            (
                HarnessKind::Dsh,
                PathBuf::from("sh"),
                vec!["-c".into(), "exec custom-dsh".into()],
            ),
        ] {
            let located = run_async(locate(
                HarnessRuntimePolicy::Ambient,
                harness,
                ExecutionPolicy::Unconstrained,
                &command,
                &args,
                &BTreeMap::new(),
            ))
            .unwrap();
            assert!(
                located.managed.is_none() && located.command == command && located.args == args,
                "{}'s launch must be kept as given",
                harness.display_name()
            );
        }
    }

    #[test]
    fn managed_native_muse_runs_the_pinned_binary_with_acp_args() {
        let temp = tempfile::tempdir().unwrap();
        let cache_home = temp.path().join("cache");
        let cache = managed_harness_cache_root(Some(cache_home.as_os_str()), None).unwrap();
        let selected = pin(HarnessKind::MuseNative);
        complete_fake(
            &cache.join(HarnessKind::MuseNative.id()),
            HarnessKind::MuseNative,
            selected.install_id,
            selected.entrypoint,
        );
        let environment = BTreeMap::from([
            (
                "XDG_CACHE_HOME".to_owned(),
                cache_home.to_string_lossy().into_owned(),
            ),
            (
                "HOME".to_owned(),
                temp.path().join("home").to_string_lossy().into_owned(),
            ),
        ]);
        let managed = run_async(resolve_at_async(
            &cache,
            HarnessKind::MuseNative,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        ))
        .unwrap();
        let install = cache
            .join(HarnessKind::MuseNative.id())
            .join(selected.install_id);
        assert_eq!(managed.command, install.join("bin/muse"));
        assert_eq!(managed.args, ["acp", "--trust-workspace"]);
        assert!(
            !managed.environment.contains_key("MUSE_CLI"),
            "the native adapter runs the executable directly, not through muse-acp"
        );
    }

    // Hard-won: #1477: upgrading a retained container's worker left its older Claude bridge in use.
    #[test]
    fn an_older_container_claude_bridge_selects_the_managed_pin_without_replacing_it() {
        let temp = tempfile::tempdir().unwrap();
        let cache_home = temp.path().join("cache");
        let cache = managed_harness_cache_root(Some(cache_home.as_os_str()), None).unwrap();
        let selected = pin(HarnessKind::Claude);
        let root = cache.join(HarnessKind::Claude.id());
        complete_fake(
            &root,
            HarnessKind::Claude,
            selected.install_id,
            selected.entrypoint,
        );
        let install = root.join(selected.install_id);
        let mut environment = fake_node_tools(temp.path(), &temp.path().join("unused"));
        environment.insert(
            "XDG_CACHE_HOME".into(),
            cache_home.to_string_lossy().into_owned(),
        );
        environment.insert("HOME".into(), temp.path().to_string_lossy().into_owned());
        let image_bridge = temp.path().join("bin/claude-agent-acp");
        let probe = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/bridge-version.sh");
        std::os::unix::fs::symlink(&probe, &image_bridge).unwrap();
        environment.insert("MJ_TEST_BRIDGE_VERSION".into(), "0.99.0".into());
        let (command, args) = mj_core::harness_runtime::fallback_launch(
            HarnessKind::Claude,
            ExecutionPolicy::ConfiguredApprovals,
        );
        let located = run_async(locate(
            HarnessRuntimePolicy::Ambient,
            HarnessKind::Claude,
            ExecutionPolicy::ConfiguredApprovals,
            Path::new(&command),
            &args,
            &environment,
        ))
        .unwrap();
        assert!(located.managed.is_some());
        assert_eq!(located.command, install.join(selected.entrypoint));
        assert_eq!(
            located.environment["CLAUDE_CODE_EXECUTABLE"],
            install.join(selected.cli_entrypoint).to_string_lossy(),
        );
        assert_eq!(std::fs::read_link(&image_bridge).unwrap(), probe);
        drop(located);

        environment.insert(
            "MJ_TEST_BRIDGE_VERSION".into(),
            npm_bridge(HarnessKind::Claude).unwrap().version.into(),
        );
        let located = run_async(locate(
            HarnessRuntimePolicy::Ambient,
            HarnessKind::Claude,
            ExecutionPolicy::ConfiguredApprovals,
            Path::new(&command),
            &args,
            &environment,
        ))
        .unwrap();
        assert!(located.managed.is_none());
        assert_eq!(located.command, image_bridge.canonicalize().unwrap());
    }

    // Hard-won: #1392: an ambient bridge selected from PATH could fail to spawn with ENOENT.
    #[test]
    fn an_unspawnable_ambient_bridge_selects_the_managed_pin() {
        let temp = tempfile::tempdir().unwrap();
        let cache_home = temp.path().join("cache");
        let cache = managed_harness_cache_root(Some(cache_home.as_os_str()), None).unwrap();
        let installs = temp.path().join("installs");
        let mut environment = fake_node_tools(temp.path(), &installs);
        environment.insert("XDG_CACHE_HOME".into(), cache_home.display().to_string());
        environment.insert(
            "HOME".into(),
            temp.path().join("absent-home").display().to_string(),
        );
        let harness = HarnessKind::Codex;
        let bridge = npm_bridge(harness).unwrap();
        environment.insert(
            "MJ_TEST_BRIDGE_VERSION".into(),
            format!("{} {}", bridge.package, bridge.version),
        );
        let approvals = ExecutionPolicy::ConfiguredApprovals;
        let (command, args) = mj_core::harness_runtime::fallback_launch(harness, approvals);
        let launcher = temp.path().join("bin/codex-acp");
        let fixtures = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures");
        let locate = |policy| {
            run_async(locate(
                policy,
                harness,
                approvals,
                Path::new(&command),
                &args,
                &environment,
            ))
        };

        std::os::unix::fs::symlink(fixtures.join("bridge-version.sh"), &launcher).unwrap();
        executable(&temp.path().join("bin/codex"), "#!/bin/sh\nexit 0\n");
        let located = locate(HarnessRuntimePolicy::Image).unwrap();
        assert_eq!(located.command, launcher.canonicalize().unwrap());

        std::fs::remove_file(&launcher).unwrap();
        std::os::unix::fs::symlink(fixtures.join("bridge-missing-interpreter.sh"), &launcher)
            .unwrap();
        let error = locate(HarnessRuntimePolicy::Image).unwrap_err();
        let cause = error.downcast_ref::<std::io::Error>().unwrap();
        assert_eq!(cause.kind(), std::io::ErrorKind::NotFound);
        let message = format!("{error:#}");
        assert!(
            message.contains(&launcher.canonicalize().unwrap().display().to_string()),
            "{message}"
        );
        assert!(message.contains("working directory /:"), "{message}");
        assert!(message.contains(&cause.to_string()), "{message}");
        assert!(!cache.exists());

        let located = locate(HarnessRuntimePolicy::Ambient).unwrap();
        let install = managed_harness_install_dir(&cache, harness);
        assert!(located.managed.is_some());
        assert_eq!(located.command, install.join(pin(harness).entrypoint));
        assert_eq!(std::fs::read(&installs).unwrap(), b"x");
    }

    /// The daemon container's only harness source is its image: a missing
    /// program is an error naming the image, a complete image is used as is,
    /// and neither case touches a managed cache under `HOME`.
    #[test]
    fn image_harnesses_never_fall_back_to_a_managed_install() {
        use std::os::unix::fs::PermissionsExt;
        let home = tempfile::tempdir().unwrap();
        let tools = tempfile::tempdir().unwrap();
        let environment = |path: &Path| {
            BTreeMap::from([
                (
                    "HOME".to_owned(),
                    home.path().to_string_lossy().into_owned(),
                ),
                ("PATH".to_owned(), path.to_string_lossy().into_owned()),
                (
                    "MJ_ANTIGRAVITY_HOME".to_owned(),
                    home.path().to_string_lossy().into_owned(),
                ),
                (
                    "DSH_ACP_DATA_DIR".to_owned(),
                    home.path().to_string_lossy().into_owned(),
                ),
            ])
        };
        for harness in HarnessKind::ALL {
            let (command, args) =
                mj_core::harness_runtime::fallback_launch(harness, ExecutionPolicy::Unconstrained);
            let error = run_async(locate(
                HarnessRuntimePolicy::Image,
                harness,
                ExecutionPolicy::Unconstrained,
                Path::new(&command),
                &args,
                &environment(tools.path()),
            ))
            .unwrap_err();
            assert!(
                format!("{error:#}").contains("the daemon's image does not provide"),
                "{}: {error:#}",
                harness.display_name()
            );
        }
        let codex = npm_bridge(HarnessKind::Codex).unwrap();
        let versions = [
            (
                "agy",
                mj_core::harness_runtime::ANTIGRAVITY_VERSION.to_owned(),
            ),
            ("codex-acp", format!("{} {}", codex.package, codex.version)),
            (
                "claude-agent-acp",
                mj_core::harness_runtime::CLAUDE_ACP_VERSION.to_owned(),
            ),
            (
                "dsh-acp",
                format!("dsh-acp {}", mj_core::harness_runtime::DSH_ACP_VERSION),
            ),
        ];
        for harness in HarnessKind::ALL {
            let (bridge, entry, cli) = image_programs(harness);
            for name in [bridge, entry, cli] {
                let version = versions
                    .iter()
                    .find(|(program, _)| *program == name)
                    .map_or(String::new(), |(_, version)| version.clone());
                // Real files: lookup canonicalizes, which would turn a
                // dispatcher symlink into the dispatcher itself.
                let program = tools.path().join(name);
                std::fs::write(&program, format!("#!/bin/sh\necho '{version}'\n")).unwrap();
                std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
            }
        }
        for harness in HarnessKind::ALL {
            let (command, args) =
                mj_core::harness_runtime::fallback_launch(harness, ExecutionPolicy::Unconstrained);
            let located = run_async(locate(
                HarnessRuntimePolicy::Image,
                harness,
                ExecutionPolicy::Unconstrained,
                Path::new(&command),
                &args,
                &environment(tools.path()),
            ))
            .unwrap_or_else(|error| panic!("{}: {error:#}", harness.display_name()));
            assert!(located.managed.is_none());
            if harness == HarnessKind::Antigravity {
                assert_eq!(located.environment["AGY_CLI_DISABLE_AUTO_UPDATE"], "true");
                assert!(
                    located
                        .args
                        .windows(2)
                        .any(|pair| pair == ["--gemini-dir", home.path().to_str().unwrap()])
                );
            }
            assert!(
                located
                    .cli_entrypoint
                    .as_deref()
                    .is_some_and(|cli| cli.starts_with(tools.path().canonicalize().unwrap())),
                "{} must use the image's CLI",
                harness.display_name()
            );
        }
        assert!(
            !home.path().join(".cache").exists(),
            "the image source must not create a managed cache"
        );
    }

    fn run_async<F: std::future::Future>(future: F) -> F::Output {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(future)
    }

    #[test]
    fn compatible_system_node_is_reused_without_downloading() {
        let temp = tempfile::tempdir().unwrap();
        let mut environment = fake_node_tools(temp.path(), &temp.path().join("unused"));
        environment.insert(
            "XDG_CACHE_HOME".into(),
            temp.path().join("cache").to_string_lossy().into_owned(),
        );
        let original_path = environment["PATH"].clone();

        let runtime = run_async(ensure_node_runtime(&mut environment)).unwrap();

        assert!(runtime.is_none());
        assert_eq!(environment["PATH"], original_path);
        assert!(!temp.path().join("cache/mjolnir/node").exists());
    }

    #[test]
    fn system_node_probe_does_not_use_a_project_dependent_shim() {
        let temp = tempfile::tempdir().unwrap();
        let environment = fake_node_tools(temp.path(), &temp.path().join("unused"));
        let tools = temp.path().join("bin");
        executable(
            &tools.join("node"),
            &format!(
                "#!/bin/sh\n[ \"$PWD\" = '{}' ] || exit 1\necho v24.22.1\n",
                std::env::current_dir().unwrap().display()
            ),
        );
        assert!(!run_async(system_node_is_compatible(
            &environment,
            harness_node_minimum_version(HarnessKind::Dsh)
        )));
    }

    #[test]
    fn dsh_does_not_reuse_node_22_for_its_pinned_npm_package() {
        let temp = tempfile::tempdir().unwrap();
        let environment = fake_node_tools(temp.path(), &temp.path().join("unused"));
        let tools = temp.path().join("bin");
        executable(
            &tools.join("node"),
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v22.22.0; fi\n",
        );

        assert!(run_async(system_node_is_compatible(
            &environment,
            NODE_MINIMUM_VERSION
        )));
        assert!(!run_async(system_node_is_compatible(
            &environment,
            harness_node_minimum_version(HarnessKind::Dsh)
        )));
    }

    #[test]
    fn mcode_node_probe_obeys_the_pinned_packages_engine_range() {
        let temp = tempfile::tempdir().unwrap();
        let environment = fake_node_tools(temp.path(), &temp.path().join("unused"));
        for (version, expected) in [
            ("22.18.0", false),
            ("22.19.0", true),
            ("23.0.0", false),
            ("24.0.0", true),
            ("26.0.0", true),
            ("27.0.0", false),
        ] {
            executable(
                &temp.path().join("bin/node"),
                &format!("#!/bin/sh\necho v{version}\n"),
            );
            assert_eq!(
                run_async(system_node_is_compatible_with_maximum(
                    &environment,
                    harness_node_minimum_version(HarnessKind::Mcode),
                    Some(27),
                    Some(23)
                )),
                expected,
                "Node {version}"
            );
        }
    }

    #[test]
    fn missing_node_is_downloaded_verified_and_prepended_once() {
        let temp = tempfile::tempdir().unwrap();
        let (archive, metadata) = fake_node_archive(temp.path());
        let (_server, _tools, mut environment) = fake_node_server(&archive, temp.path());
        environment.insert(
            "XDG_CACHE_HOME".into(),
            temp.path().join("cache").to_string_lossy().into_owned(),
        );
        let root = temp.path().join("node");

        let runtime = run_async(ensure_node_runtime_from_metadata(
            &root,
            &mut environment,
            &metadata,
        ))
        .unwrap()
        .expect("missing Node.js selects the managed installation");
        let install = runtime.path().to_path_buf();
        assert_eq!(
            install.file_name().unwrap().to_string_lossy(),
            format!("node-v{NODE_VERSION}-{}", environment_target())
        );
        for name in ["node", "npm", "npx"] {
            assert!(install.join("bin").join(name).is_file());
        }
        assert_eq!(
            std::env::split_paths(&environment["PATH"]).next(),
            Some(install.join("bin"))
        );
        drop(runtime);

        let first_path = environment["PATH"].clone();
        let runtime = run_async(install_managed_node(
            &root,
            &mut environment,
            &metadata,
            NODE_MINIMUM_VERSION,
        ))
        .unwrap();
        assert_eq!(runtime.path(), install);
        assert_eq!(environment["PATH"], first_path);
        assert!(std::fs::read_dir(&root).unwrap().all(|entry| {
            !entry
                .unwrap()
                .file_name()
                .to_string_lossy()
                .starts_with(".install-")
        }));
    }

    // The extraction runs on a blocking thread, so the installer must await it:
    // staging and the install lock are released only after its writer stopped.
    #[test]
    fn cancelling_node_extraction_stops_the_writer_before_staging_is_released() {
        let temp = tempfile::tempdir().unwrap();
        let (archive, metadata) = fake_node_archive_with_filler(temp.path(), 30_000);
        let (_server, _tools, mut environment) = fake_node_server(&archive, temp.path());
        environment.insert(
            "XDG_CACHE_HOME".into(),
            temp.path().join("cache").to_string_lossy().into_owned(),
        );
        let root = temp.path().join("node");
        let folder = format!("node-v{NODE_VERSION}-{}", environment_target());
        let staged = |root: &Path| {
            std::fs::read_dir(root)
                .into_iter()
                .flatten()
                .map(|entry| entry.unwrap().path())
                .filter(|path| {
                    path.file_name()
                        .unwrap()
                        .to_string_lossy()
                        .starts_with(".install-")
                })
                .collect::<Vec<_>>()
        };

        // The extractor stops at entry 100, with 29,900 entries still to
        // unpack, until the test has cancelled: cancellation then lands
        // mid-extraction however the threads are scheduled.
        let (reached_tx, reached_rx) = std::sync::mpsc::channel::<()>();
        let (resume_tx, resume_rx) = std::sync::mpsc::channel::<()>();
        let resume_rx = std::sync::Mutex::new(resume_rx);
        // The hook pauses the first extraction under `root` only: the later
        // install that proves the cache is repaired must run unhindered. The
        // wait is bounded so a broken test fails instead of hanging.
        let paused = std::sync::atomic::AtomicBool::new(false);
        extraction_hooks::register(&root, move |index| {
            if index == 100 && !paused.swap(true, std::sync::atomic::Ordering::SeqCst) {
                reached_tx.send(()).unwrap();
                resume_rx
                    .lock()
                    .unwrap()
                    .recv_timeout(Duration::from_secs(60))
                    .expect("the test never resumed the paused extractor");
            }
        });
        let mut cancelled_environment = environment.clone();
        let error = run_async(async {
            let token = tokio_util::sync::CancellationToken::new();
            let install = mj_core::subprocess::with_preparation_cancellation(
                token.clone(),
                install_managed_node(
                    &root,
                    &mut cancelled_environment,
                    &metadata,
                    NODE_MINIMUM_VERSION,
                ),
            );
            tokio::pin!(install);
            loop {
                tokio::select! {
                    result = &mut install => panic!("install ended before extraction paused: {:?}", result.err()),
                    () = tokio::time::sleep(Duration::from_millis(1)) => {}
                }
                if reached_rx.try_recv().is_ok() {
                    break;
                }
            }
            token.cancel();
            resume_tx.send(()).unwrap();
            match install.await {
                Err(error) => error,
                Ok(_) => panic!("a cancelled install must fail"),
            }
        });
        assert!(
            format!("{error:#}").contains("while extracting"),
            "cancellation did not land during extraction: {error:#}"
        );
        assert!(staged(&root).is_empty(), "staging outlived the install");
        assert!(!root.join(&folder).exists(), "cancelled install published");

        let runtime = run_async(install_managed_node(
            &root,
            &mut environment,
            &metadata,
            NODE_MINIMUM_VERSION,
        ))
        .unwrap();
        assert!(runtime.path().join("bin/node").is_file());
    }

    // A probe cut short by cancellation is not evidence that the cached Node.js
    // is broken: the installer must report the cancellation and keep the cache.
    #[test]
    fn cancelling_the_cached_node_probe_keeps_the_cache() {
        let temp = tempfile::tempdir().unwrap();
        let (_archive, metadata) = fake_node_archive(temp.path());
        let root = temp.path().join("node");
        let install = root.join(format!("node-v{NODE_VERSION}-{}", environment_target()));
        let started = temp.path().join("probe-started");
        executable(
            &install.join("bin/node"),
            &format!("#!/bin/sh\n: > '{}'\nexec sleep 300\n", started.display()),
        );
        for name in ["npm", "npx"] {
            executable(&install.join("bin").join(name), "#!/bin/sh\nexit 0\n");
        }
        open_lock(&install.join(LEASE_FILE)).unwrap();
        let mut environment = BTreeMap::from([("PATH".to_owned(), "/usr/bin:/bin".to_owned())]);

        let error = run_async(async {
            let token = tokio_util::sync::CancellationToken::new();
            let call = mj_core::subprocess::with_preparation_cancellation(
                token.clone(),
                install_managed_node(&root, &mut environment, &metadata, NODE_MINIMUM_VERSION),
            );
            tokio::pin!(call);
            let mut waited = 0;
            while !started.exists() {
                assert!(waited < 500, "the cached Node.js probe never started");
                waited += 1;
                tokio::select! {
                    result = &mut call => panic!("call ended before the probe ran: {:?}", result.err()),
                    () = tokio::time::sleep(Duration::from_millis(20)) => {}
                }
            }
            token.cancel();
            match call.await {
                Err(error) => error,
                Ok(_) => panic!("a cancelled call must fail"),
            }
        });
        assert!(
            mj_core::subprocess::is_preparation_cancelled(&error),
            "not a cancellation: {error:#}"
        );
        assert!(
            entrypoint_is_executable(&install.join("bin/node")),
            "cancellation removed the cached Node.js"
        );
        assert!(
            std::fs::read_dir(&root).unwrap().all(|entry| {
                let name = entry.unwrap().file_name().to_string_lossy().into_owned();
                !name.starts_with(".install-")
            }),
            "cancellation left set-aside or staging directories"
        );
    }

    #[test]
    fn unsupported_system_node_is_replaced_with_the_managed_runtime() {
        let temp = tempfile::tempdir().unwrap();
        let (archive, metadata) = fake_node_archive(temp.path());
        let (_server, tools, mut environment) = fake_node_server(&archive, temp.path());
        executable(
            &tools.join("node"),
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v20.19.0; fi\n",
        );
        for command in ["npm", "npx"] {
            executable(
                &tools.join(command),
                "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.6.2; fi\n",
            );
        }

        let runtime = run_async(ensure_node_runtime_from_metadata(
            &temp.path().join("node"),
            &mut environment,
            &metadata,
        ))
        .unwrap()
        .expect("Node.js 20 selects the managed installation");

        assert_eq!(
            std::env::split_paths(&environment["PATH"]).next(),
            Some(runtime.path().join("bin"))
        );
    }

    #[test]
    fn corrupt_cached_node_is_repaired_from_the_verified_archive() {
        let temp = tempfile::tempdir().unwrap();
        let (archive, metadata) = fake_node_archive(temp.path());
        let (_server, _tools, mut environment) = fake_node_server(&archive, temp.path());
        let root = temp.path().join("node");
        let install = root.join(format!("node-v{NODE_VERSION}-{}", environment_target()));
        for name in ["node", "npm", "npx"] {
            executable(
                &install.join("bin").join(name),
                "#!/definitely/missing/mjolnir-node-program-interpreter\nexit 1\n",
            );
        }
        open_lock(&install.join(LEASE_FILE)).unwrap();

        let runtime = run_async(install_managed_node(
            &root,
            &mut environment,
            &metadata,
            NODE_MINIMUM_VERSION,
        ))
        .unwrap();

        assert_eq!(runtime.path(), install);
        let output =
            mj_core::subprocess::run_with_input(&mut Command::new(install.join("bin/node")), &[])
                .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, format!("v{NODE_VERSION}\n").as_bytes());
    }

    #[test]
    fn managed_node_checksum_failure_never_publishes_an_install() {
        let temp = tempfile::tempdir().unwrap();
        let (archive, mut metadata) = fake_node_archive(temp.path());
        let (_server, _tools, mut environment) = fake_node_server(&archive, temp.path());
        metadata["platforms"][current_node_platform()]["sha256"] =
            serde_json::Value::String("0".repeat(64));
        let root = temp.path().join("node");

        let error = run_async(install_managed_node(
            &root,
            &mut environment,
            &metadata,
            NODE_MINIMUM_VERSION,
        ))
        .unwrap_err();

        assert!(error.to_string().contains("checksum mismatch"), "{error:#}");
        assert!(
            std::fs::read_dir(&root).unwrap().all(|entry| {
                !entry
                    .unwrap()
                    .file_name()
                    .to_string_lossy()
                    .starts_with("node-v")
            }),
            "a corrupt download must not leave a final Node.js install"
        );
    }

    #[test]
    fn concurrent_first_use_publishes_one_managed_node_install() {
        let temp = tempfile::tempdir().unwrap();
        let (archive, metadata) = fake_node_archive(temp.path());
        let (_server, _tools, environment) = fake_node_server(&archive, temp.path());
        let root = temp.path().join("node");
        let barrier = Arc::new(Barrier::new(2));
        let threads = (0..2)
            .map(|_| {
                let root = root.clone();
                let metadata = metadata.clone();
                let environment = environment.clone();
                let barrier = barrier.clone();
                std::thread::spawn(move || {
                    let mut environment = environment;
                    barrier.wait();
                    run_async(install_managed_node(
                        &root,
                        &mut environment,
                        &metadata,
                        NODE_MINIMUM_VERSION,
                    ))
                    .unwrap()
                })
            })
            .collect::<Vec<_>>();
        let runtimes = threads
            .into_iter()
            .map(|thread| thread.join().unwrap())
            .collect::<Vec<_>>();

        assert_eq!(runtimes[0].path(), runtimes[1].path());
        assert!(
            std::fs::read_dir(&root).unwrap().all(|entry| {
                !entry
                    .unwrap()
                    .file_name()
                    .to_string_lossy()
                    .starts_with(".install-")
            }),
            "concurrent installers must not leave abandoned staging"
        );
    }

    fn current_node_platform() -> &'static str {
        match (std::env::consts::OS, std::env::consts::ARCH) {
            ("linux", "x86_64") => "linux-x86_64",
            ("linux", "aarch64") => "linux-aarch64",
            ("macos", "x86_64") => "macos-x86_64",
            ("macos", "aarch64") => "macos-aarch64",
            (os, arch) => panic!("managed Node.js test has no artifact for {os}-{arch}"),
        }
    }

    fn environment_target() -> &'static str {
        match current_node_platform() {
            "linux-x86_64" => "linux-x64",
            "linux-aarch64" => "linux-arm64",
            "macos-x86_64" => "darwin-x64",
            "macos-aarch64" => "darwin-arm64",
            _ => unreachable!(),
        }
    }

    // Hard-won: #1605: npm success could publish a receipt for a CLI missing its native package.
    #[test]
    fn npm_install_retries_after_the_pinned_cli_cannot_run() {
        for harness in [HarnessKind::Codex, HarnessKind::Claude] {
            let temp = tempfile::tempdir().unwrap();
            let cache = temp.path().join("cache");
            let installs = temp.path().join("installs");
            let probes = temp.path().join("probes");
            let mut environment = fake_node_tools(temp.path(), &installs);
            environment.insert("MJ_TEST_CLI_MISSING_NATIVE".into(), "1".into());
            environment.insert("MJ_TEST_CLI_PROBES".into(), probes.display().to_string());
            let install = managed_harness_install_dir(&cache, harness);
            let resolve = |environment: &BTreeMap<String, String>| {
                resolve_at(
                    &cache,
                    harness,
                    ExecutionPolicy::ConfiguredApprovals,
                    environment,
                )
            };

            let error = resolve(&environment).unwrap_err();
            let message = format!("{error:#}");
            for detail in [
                harness.display_name(),
                pin(harness).cli_entrypoint,
                "npm package installation",
                "missing native platform package",
            ] {
                assert!(message.contains(detail), "{message}");
            }
            assert!(!install.exists());
            assert_eq!(std::fs::read(&installs).unwrap(), b"x");
            assert_eq!(std::fs::read(&probes).unwrap(), b"x");

            environment.remove("MJ_TEST_CLI_MISSING_NATIVE");
            let managed = resolve(&environment).unwrap();
            assert!(install.join(MANIFEST_FILE).is_file());
            assert_eq!(
                managed.cli_entrypoint,
                install.join(pin(harness).cli_entrypoint)
            );
            assert_eq!(std::fs::read(&installs).unwrap(), b"xx");
            assert_eq!(std::fs::read(&probes).unwrap(), b"xx");

            environment.insert("MJ_TEST_CLI_MISSING_NATIVE".into(), "1".into());
            assert_eq!(resolve(&environment).unwrap().command, managed.command);
            assert_eq!(std::fs::read(&installs).unwrap(), b"xx");
            assert_eq!(std::fs::read(&probes).unwrap(), b"xx");
        }
    }

    #[test]
    fn concurrent_first_use_publishes_one_complete_install() {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let install_counter = temp.path().join("installs");
        let environment = fake_node_tools(temp.path(), &install_counter);
        let barrier = Arc::new(Barrier::new(2));

        let threads = (0..2)
            .map(|_| {
                let cache = cache.clone();
                let environment = environment.clone();
                let barrier = barrier.clone();
                std::thread::spawn(move || {
                    barrier.wait();
                    resolve_at(
                        &cache,
                        HarnessKind::Codex,
                        ExecutionPolicy::ConfiguredApprovals,
                        &environment,
                    )
                    .unwrap()
                })
            })
            .collect::<Vec<_>>();
        let resolved = threads
            .into_iter()
            .map(|thread| thread.join().unwrap())
            .collect::<Vec<_>>();

        assert_eq!(std::fs::read(&install_counter).unwrap(), b"x");
        assert_eq!(resolved[0].command, resolved[1].command);
        assert!(resolved[0].command.is_absolute());
        assert!(resolved[0].command.exists());
    }

    #[test]
    fn first_use_removes_staging_abandoned_by_a_killed_installer() {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let harness_root = cache.join(HarnessKind::Codex.id());
        let abandoned = harness_root.join(".install-killed");
        std::fs::create_dir_all(&abandoned).unwrap();
        std::fs::write(abandoned.join("partial-download"), b"incomplete").unwrap();
        let install_counter = temp.path().join("installs");
        let environment = fake_node_tools(temp.path(), &install_counter);

        let managed = resolve_at(
            &cache,
            HarnessKind::Codex,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        )
        .unwrap();

        assert!(!abandoned.exists());
        assert!(managed.command.exists());
    }

    // Cancelling a background preparation (the daemon's quota prewarm, #1595)
    // must stop npm's whole process group and publish nothing, and a later
    // installation must complete from the same cache.
    #[test]
    fn cancelling_an_install_stops_npm_and_leaves_a_cache_the_next_install_completes() {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let install_counter = temp.path().join("installs");
        let environment = fake_node_tools(temp.path(), &install_counter);
        let pid_file = temp.path().join("npm-child.pid");
        executable(
            &temp.path().join("bin/npm"),
            &format!(
                "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 12.0.0; exit 0; fi\nsleep 300 &\necho $! > '{}'\nwait\n",
                pid_file.display()
            ),
        );

        let error = run_async(async {
            let token = tokio_util::sync::CancellationToken::new();
            let install = mj_core::subprocess::with_preparation_cancellation(
                token.clone(),
                resolve_at_async(
                    &cache,
                    HarnessKind::Codex,
                    ExecutionPolicy::ConfiguredApprovals,
                    &environment,
                ),
            );
            tokio::pin!(install);
            // The shell creates the file before it writes the PID, so wait for
            // a complete one, and fail if it never appears.
            let mut waited = 0;
            while std::fs::read_to_string(&pid_file)
                .ok()
                .and_then(|text| text.trim().parse::<u32>().ok())
                .is_none()
            {
                assert!(waited < 500, "npm never recorded its child's PID");
                waited += 1;
                tokio::select! {
                    result = &mut install => panic!("install ended before npm started: {result:?}"),
                    () = tokio::time::sleep(Duration::from_millis(20)) => {}
                }
            }
            token.cancel();
            install.await.unwrap_err()
        });
        assert!(format!("{error:#}").contains("cancelled"), "{error:#}");

        let child = std::fs::read_to_string(&pid_file)
            .unwrap()
            .trim()
            .parse::<u32>()
            .expect("the test waited for a complete PID")
            .to_string();
        // `kill -0` also succeeds on a zombie, which has already stopped
        // running. Ask `ps` for the process state: no output (gone) or `Z`
        // means it is not running, whether or not anything reaped it.
        let alive = || {
            let output = std::process::Command::new("ps")
                .args(["-o", "stat=", "-p", &child])
                .stderr(std::process::Stdio::null())
                .output()
                .unwrap();
            let state = String::from_utf8_lossy(&output.stdout);
            let state = state.trim();
            !state.is_empty() && !state.starts_with('Z')
        };
        for _ in 0..100 {
            if !alive() {
                break;
            }
            std::thread::sleep(Duration::from_millis(50));
        }
        assert!(!alive(), "npm's child outlived the cancelled install");
        let published = std::fs::read_dir(cache.join(HarnessKind::Codex.id()))
            .unwrap()
            .map(|entry| entry.unwrap().file_name().into_string().unwrap())
            .filter(|name| !name.starts_with(".install"))
            .collect::<Vec<_>>();
        assert!(
            published.is_empty(),
            "cancelled install published {published:?}"
        );

        let environment = fake_node_tools(temp.path(), &install_counter);
        let managed = resolve_at(
            &cache,
            HarnessKind::Codex,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        )
        .unwrap();
        assert!(managed.command.exists());
    }

    // Hard-won: #1434: repairing an incomplete install deleted it in place and
    // failed with ENOTEMPTY while an older release's collector recreated files in it.
    #[test]
    fn repair_of_an_incomplete_install_survives_a_writer_in_the_old_directory() {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let install = managed_harness_install_dir(&cache, HarnessKind::Codex);
        let install_counter = temp.path().join("installs");
        let environment = fake_node_tools(temp.path(), &install_counter);
        // A tree with many entries and no receipt: what a collector that
        // removed half of a fresh installation leaves behind.
        for index in 0..200 {
            let directory = install.join(format!("node_modules/package-{index}"));
            std::fs::create_dir_all(&directory).unwrap();
            std::fs::write(directory.join("index.js"), b"partial").unwrap();
        }
        let stop = std::sync::atomic::AtomicBool::new(false);

        let managed = std::thread::scope(|scope| {
            // The older collector opens `.lease` with create on every pass.
            let writer = scope.spawn(|| {
                while !stop.load(std::sync::atomic::Ordering::Relaxed) {
                    let _ = open_lock(&install.join(LEASE_FILE));
                    let _ = std::fs::write(install.join("late-file"), b"late");
                }
            });
            let managed = resolve_at(
                &cache,
                HarnessKind::Codex,
                ExecutionPolicy::ConfiguredApprovals,
                &environment,
            );
            stop.store(true, std::sync::atomic::Ordering::Relaxed);
            writer.join().unwrap();
            managed.unwrap()
        });

        assert!(managed.command.exists());
        assert!(complete_install(&install, HarnessKind::Codex, pin(HarnessKind::Codex)).unwrap());
        assert!(!install.join("node_modules/package-0").exists());
    }

    // Hard-won: #1434: a directory the repair could not delete failed the launch.
    #[test]
    fn repair_proceeds_when_the_set_aside_tree_cannot_be_deleted() {
        use std::os::unix::fs::PermissionsExt;
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let install = managed_harness_install_dir(&cache, HarnessKind::Codex);
        let locked = install.join("locked");
        std::fs::create_dir_all(&locked).unwrap();
        std::fs::write(locked.join("file"), b"partial").unwrap();
        std::fs::set_permissions(&locked, std::fs::Permissions::from_mode(0o500)).unwrap();
        // Root ignores directory permissions, so deletion would succeed.
        let can_delete_anyway = std::fs::remove_file(locked.join("file")).is_ok();
        if !can_delete_anyway {
            let install_counter = temp.path().join("installs");
            let environment = fake_node_tools(temp.path(), &install_counter);
            let managed = resolve_at(
                &cache,
                HarnessKind::Codex,
                ExecutionPolicy::ConfiguredApprovals,
                &environment,
            )
            .unwrap();
            assert!(managed.command.exists());
            assert!(!install.join("locked").exists());
        }
        // Allow the temporary directory to be removed.
        for entry in std::fs::read_dir(cache.join(HarnessKind::Codex.id())).unwrap() {
            let leftover = entry.unwrap().path().join("locked");
            if leftover.exists() {
                std::fs::set_permissions(&leftover, std::fs::Permissions::from_mode(0o700))
                    .unwrap();
            }
        }
    }

    // Hard-won: #1434: the collector removed a newer installation while its installer held the lock.
    #[test]
    fn collector_leaves_installations_alone_while_an_installer_holds_the_lock() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join("codex");
        std::fs::create_dir_all(&root).unwrap();
        complete_fake(&root, HarnessKind::Codex, "newer", "bin/bridge");
        let installer = lock_file_blocking(&root.join(INSTALL_LOCK_FILE));

        collect_obsolete_installs(&root, "older").unwrap();
        assert!(root.join("newer").exists());

        drop(installer);
        collect_obsolete_installs(&root, "older").unwrap();
        assert!(!root.join("newer").exists());
    }

    fn lock_file_blocking(path: &Path) -> FileLock {
        let file = open_lock(path).unwrap();
        file.lock().unwrap();
        FileLock::new(file)
    }

    #[test]
    fn obsolete_install_waits_for_the_last_shared_lease() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join("codex");
        std::fs::create_dir_all(&root).unwrap();
        complete_fake(&root, HarnessKind::Codex, "old", "bin/bridge");
        complete_fake(&root, HarnessKind::Codex, "current", "bin/bridge");

        let old_lease = acquire_supervisor_lease(&root.join("old").join(LEASE_FILE)).unwrap();
        gc_harness_root(&root, "current").unwrap();
        assert!(root.join("old").exists());

        drop(old_lease);
        gc_harness_root(&root, "current").unwrap();
        assert!(!root.join("old").exists());
        assert!(root.join("current").exists());
    }

    // Hard-won: dfc33b0e9: an unrelated fork extended a released installation lease.
    #[test]
    fn released_managed_install_is_collected_while_an_unrelated_child_waits_to_exec() {
        use std::io::{Read, Write};
        use std::os::fd::AsRawFd;
        use std::os::unix::net::UnixStream;
        use std::os::unix::process::CommandExt;

        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let selected = pin(HarnessKind::Grok);
        let root = cache.join(HarnessKind::Grok.id());
        std::fs::create_dir_all(&root).unwrap();
        complete_fake(
            &root,
            HarnessKind::Grok,
            selected.install_id,
            selected.entrypoint,
        );
        executable(
            &root.join(selected.install_id).join("bin/agent"),
            "#!/bin/sh\nexit 0\n",
        );
        let managed = resolve_at(
            &cache,
            HarnessKind::Grok,
            ExecutionPolicy::ConfiguredApprovals,
            &BTreeMap::new(),
        )
        .unwrap();
        let install = managed
            .lease_path
            .as_ref()
            .unwrap()
            .parent()
            .unwrap()
            .to_path_buf();
        let (mut parent, forked) = UnixStream::pair().unwrap();
        parent
            .set_read_timeout(Some(Duration::from_secs(10)))
            .unwrap();
        let parent_fd = parent.as_raw_fd();
        let unrelated = std::thread::spawn(move || {
            let fd = forked.as_raw_fd();
            let mut command = Command::new("/usr/bin/true");
            // SAFETY: only async-signal-safe close/read/write run after fork.
            // Closing the peer ensures unwinding the parent releases the child.
            unsafe {
                command.pre_exec(move || {
                    libc::close(parent_fd);
                    let mut byte = 1_u8;
                    if libc::write(fd, (&byte as *const u8).cast(), 1) != 1 {
                        return Err(std::io::Error::last_os_error());
                    }
                    if libc::read(fd, (&mut byte as *mut u8).cast(), 1) < 0 {
                        return Err(std::io::Error::last_os_error());
                    }
                    Ok(())
                });
            }
            mj_core::subprocess::run_capturing_stdout(&mut command)
                .unwrap()
                .status
        });
        parent.read_exact(&mut [0]).unwrap();
        drop(managed);
        let collected = gc_harness_root(&root, "a-different-install");
        let exists = install.exists();
        // Reap the child before asserting, including when collection fails.
        parent.write_all(&[1]).unwrap();
        assert!(unrelated.join().unwrap().success());
        collected.unwrap();
        assert!(
            !exists,
            "released install was still considered in use before exec"
        );
    }

    #[test]
    fn supervisor_lease_closes_the_worker_shutdown_gap() {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let selected = pin(HarnessKind::Codex);
        let root = cache.join(HarnessKind::Codex.id());
        std::fs::create_dir_all(&root).unwrap();
        complete_fake(
            &root,
            HarnessKind::Codex,
            selected.install_id,
            selected.entrypoint,
        );
        let environment = fake_node_tools(temp.path(), &temp.path().join("unused"));
        let managed = resolve_at(
            &cache,
            HarnessKind::Codex,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        )
        .unwrap();
        let supervisor = acquire_supervisor_lease(managed.lease_path.as_ref().unwrap()).unwrap();
        let lease_path = managed.lease_path.clone().unwrap();
        drop(managed);

        let exclusive = open_lock(&lease_path).unwrap();
        assert!(matches!(
            exclusive.try_lock(),
            Err(std::fs::TryLockError::WouldBlock)
        ));
        drop(supervisor);
        exclusive
            .try_lock()
            .expect("supervisor lease released immediately");
        let _exclusive = FileLock::new(exclusive);
    }

    #[test]
    fn a_complete_cache_hit_does_not_execute_the_entrypoint() {
        for harness in [HarnessKind::Codex, HarnessKind::Claude] {
            check_complete_cache_hit(harness);
        }
    }

    fn check_complete_cache_hit(harness: HarnessKind) {
        let temp = tempfile::tempdir().unwrap();
        let cache = temp.path().join("cache");
        let selected = pin(harness);
        let root = cache.join(harness.id());
        std::fs::create_dir_all(&root).unwrap();
        complete_fake(&root, harness, selected.install_id, selected.entrypoint);
        let install = root.join(selected.install_id);
        let marker = temp.path().join("executed");
        for entry in [selected.entrypoint, selected.cli_entrypoint] {
            executable(
                &install.join(entry),
                &format!("#!/bin/sh\ntouch '{}'\n", marker.display()),
            );
        }
        let environment = fake_node_tools(temp.path(), &temp.path().join("unused"));

        let managed = resolve_at(
            &cache,
            harness,
            ExecutionPolicy::ConfiguredApprovals,
            &environment,
        )
        .unwrap();

        assert!(!marker.exists());
        let provider_env = match harness {
            HarnessKind::Codex => "CODEX_PATH",
            HarnessKind::Claude => "CLAUDE_CODE_EXECUTABLE",
            _ => unreachable!(),
        };
        let cli = install.join(selected.cli_entrypoint);
        let expected_provider = cli.to_string_lossy().into_owned();
        assert_eq!(
            managed.environment.get(provider_env),
            Some(&expected_provider)
        );
        std::fs::remove_file(cli).unwrap();
        assert!(
            !complete_install(&install, harness, selected).unwrap(),
            "a complete cache must contain the pinned CLI"
        );
    }
}
