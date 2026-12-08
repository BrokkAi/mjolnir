//! Select the concrete executable before starting a harness.

use anyhow::{Context, Result};
use mj_core::config::{ExecutionPolicy, HarnessKind};
#[cfg(unix)]
use mj_core::harness_runtime::harness_uses_node_runtime;
use mj_core::worker_launch::HarnessRuntimePolicy;
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

use super::{AcpSupervisorSpec, harness};

fn env_key_matches(a: &str, b: &str) -> bool {
    if cfg!(windows) {
        a.eq_ignore_ascii_case(b)
    } else {
        a == b
    }
}

pub(super) fn remove_env_key(environment: &mut BTreeMap<String, String>, name: &str) {
    environment.retain(|key, _| !env_key_matches(key, name));
}

pub(super) fn apply_env_overrides(
    environment: &mut BTreeMap<String, String>,
    overrides: &BTreeMap<String, String>,
) {
    for (name, value) in overrides {
        let key = environment
            .keys()
            .find(|key| env_key_matches(key, name))
            .cloned()
            .unwrap_or_else(|| name.clone());
        remove_env_key(environment, name);
        environment.insert(key, value.clone());
    }
}

pub(crate) fn supervisor_environment(
    spec: &AcpSupervisorSpec,
    inherited: &BTreeMap<String, String>,
) -> BTreeMap<String, String> {
    let mut environment = inherited.clone();
    apply_env_overrides(&mut environment, &spec.environment);
    for name in &spec.excluded_environment {
        remove_env_key(&mut environment, name);
    }
    environment
}

#[cfg(unix)]
async fn launch_environment(
    overrides: &BTreeMap<String, String>,
) -> Result<BTreeMap<String, String>> {
    mj_harness_install::login_environment::with_overrides(overrides).await
}
#[cfg(windows)]
async fn launch_environment(_: &BTreeMap<String, String>) -> Result<BTreeMap<String, String>> {
    Ok(std::env::vars().collect())
}

/// Refresh the accepted model and the temporary-directory record for the
/// session bridge that is about to start.
pub(crate) fn finalize_session_bridge(launch: &crate::acp::LaunchSpec) -> Result<()> {
    let Some(path) = &launch.bridge_spec_path else {
        return Ok(());
    };
    let root = path
        .parent()
        .context("ACP supervisor spec needs a worker root")?;
    let mut spec = AcpSupervisorSpec::read(path)?;
    let before = spec.environment.clone();
    let model = launch.startup_model();
    super::pin_accepted_bridge_selectors(launch.harness, &mut spec.environment, model.as_deref())?;
    if spec.environment != before {
        spec.write_spec(path)?;
    }

    let environment = supervisor_environment(&spec, &launch.environment);
    let names = if cfg!(windows) {
        &["TMP", "TEMP", "USERPROFILE"][..]
    } else {
        &["TMPDIR"][..]
    };
    let directory = names
        .iter()
        .find_map(|&name| {
            environment
                .get(name)
                .filter(|value| !value.is_empty())
                .map(PathBuf::from)
        })
        .unwrap_or_else(default_temp_directory);
    let directory = if directory.is_absolute() {
        directory
    } else {
        // The supervisor applies its spec's cwd from its own launch directory.
        std::path::absolute(&launch.cwd)?
            .join(&spec.cwd)
            .join(directory)
    };
    let text = directory
        .to_str()
        .context("session temporary directory is not UTF-8")?;
    mj_core::config::atomic_write(&root.join("session-temp-dir"), text.as_bytes())
        .context("record the session temporary directory")
}

fn default_temp_directory() -> PathBuf {
    #[cfg(target_vendor = "apple")]
    {
        use std::os::unix::ffi::OsStringExt as _;

        let name = libc::_CS_DARWIN_USER_TEMP_DIR;
        // SAFETY: A null buffer with length zero asks for the required size.
        let length = unsafe { libc::confstr(name, std::ptr::null_mut(), 0) };
        if length > 0 {
            let mut bytes = vec![0_u8; length];
            // SAFETY: The buffer is writable for exactly length bytes.
            let written = unsafe { libc::confstr(name, bytes.as_mut_ptr().cast(), length) };
            if (1..=length).contains(&written) {
                bytes.truncate(written - 1);
                return PathBuf::from(std::ffi::OsString::from_vec(bytes));
            }
        }
    }
    if cfg!(windows) {
        PathBuf::from(r"C:\Windows\Temp")
    } else if cfg!(target_os = "android") {
        PathBuf::from("/data/local/tmp")
    } else {
        PathBuf::from("/tmp")
    }
}

/// Keep this preparation alive until the supervisor holds its installation lease.
pub struct PreparedHarnessLaunch {
    pub spec: AcpSupervisorSpec,
    pub(crate) environment: BTreeMap<String, String>,
    pub(crate) managed: Option<harness::ManagedHarness>,
    pub(crate) managed_node: Option<harness::ManagedNodeRuntime>,
}

pub async fn prepare_harness_launch(
    harness: HarnessKind,
    policy: HarnessRuntimePolicy,
    execution_policy: ExecutionPolicy,
    spec: AcpSupervisorSpec,
) -> Result<PreparedHarnessLaunch> {
    prepare_harness_launch_inner(harness, policy, execution_policy, spec, true).await
}

pub(super) async fn prepare_harness_private_launch(
    harness: HarnessKind,
    policy: HarnessRuntimePolicy,
    execution_policy: ExecutionPolicy,
    spec: AcpSupervisorSpec,
) -> Result<PreparedHarnessLaunch> {
    prepare_harness_launch_inner(harness, policy, execution_policy, spec, false).await
}

async fn prepare_harness_launch_inner(
    harness: HarnessKind,
    policy: HarnessRuntimePolicy,
    execution_policy: ExecutionPolicy,
    mut spec: AcpSupervisorSpec,
    link_cache: bool,
) -> Result<PreparedHarnessLaunch> {
    if !cfg!(unix) && policy == HarnessRuntimePolicy::Managed {
        anyhow::bail!(concat!(
            "managed harness installation is not yet supported on Windows workers; ",
            "install the harness on PATH and run with Ambient policy"
        ));
    }
    remove_env_key(&mut spec.environment, mj_core::jev::FASTINO_KEY_ENVIRONMENT);
    let mut environment = launch_environment(&spec.environment).await?;
    super::exclude_from_harness_environment(
        harness,
        &spec.excluded_environment,
        &environment,
        &mut spec.environment,
    );
    for name in &spec.excluded_environment {
        remove_env_key(&mut spec.environment, name);
    }
    apply_env_overrides(&mut environment, &spec.environment);
    remove_env_key(&mut environment, mj_core::jev::FASTINO_KEY_ENVIRONMENT);
    for name in &spec.excluded_environment {
        remove_env_key(&mut environment, name);
    }
    if let Some((name, path)) = environment
        .iter()
        .find(|(name, _)| env_key_matches(name, "PATH"))
        .map(|(name, path)| (name.clone(), path.clone()))
    {
        let cwd = std::path::absolute(&spec.cwd)?;
        let path = std::env::join_paths(
            std::env::split_paths(&path)
                // Windows ignores empty PATH entries; they must not expose cwd.
                .filter(|entry| !cfg!(windows) || !entry.as_os_str().is_empty())
                .map(|entry| {
                    if entry.is_absolute() {
                        entry
                    } else {
                        cwd.join(entry)
                    }
                }),
        )?
        .into_string()
        .map_err(|_| anyhow::anyhow!("runtime PATH is not UTF-8"))?;
        remove_env_key(&mut environment, &name);
        environment.insert(name.clone(), path.clone());
        remove_env_key(&mut spec.environment, &name);
        spec.environment.insert(name, path);
    }
    prepare_platform_launch(
        harness,
        policy,
        execution_policy,
        spec,
        environment,
        link_cache,
    )
    .await
}

#[cfg(unix)]
async fn prepare_platform_launch(
    harness: HarnessKind,
    policy: HarnessRuntimePolicy,
    execution_policy: ExecutionPolicy,
    mut spec: AcpSupervisorSpec,
    mut environment: BTreeMap<String, String>,
    link_cache: bool,
) -> Result<PreparedHarnessLaunch> {
    if link_cache {
        link_build_cache_configuration(&environment).await?;
    }
    // The image's harnesses bring their own Node.js; only a source that may
    // install prepares Mjolnir's.
    let managed_node = if policy.may_install() && needs_node_runtime(harness, &environment).await? {
        let node = harness::ensure_node_runtime_for(harness, &mut environment)
            .await
            .with_context(|| format!("prepare Node.js for {}", harness.display_name()))?;
        if let Some(node) = &node {
            spec.node_lease = node.lease_path().map(Path::to_path_buf);
            spec.environment.insert(
                "PATH".into(),
                environment
                    .get("PATH")
                    .cloned()
                    .context("managed Node.js runtime did not produce PATH")?,
            );
        }
        node
    } else {
        None
    };
    let (prepared_spec, prepared_environment) =
        mj_core::runtime::spawn_blocking(move || -> Result<_> {
            let before = environment.clone();
            super::tool_cache::prepare(&spec.cwd, &mut environment)?;
            spec.environment.extend(
                environment
                    .iter()
                    .filter(|(name, value)| before.get(*name) != Some(*value))
                    .map(|(name, value)| (name.clone(), value.clone())),
            );
            Ok((spec, environment))
        })
        .await
        .context("build cache preparation task failed")??;
    spec = prepared_spec;
    environment = prepared_environment;
    let located = harness::locate(
        policy,
        harness,
        execution_policy,
        &spec.command,
        &spec.args,
        &environment,
    )
    .await
    .with_context(|| format!("prepare {}", harness.display_name()))?;
    spec.command = located.command;
    spec.args = located.args;
    spec.environment.extend(located.environment.clone());
    environment.extend(located.environment);
    let managed = located.managed;
    if let Some(managed) = &managed {
        spec.harness_lease = managed.lease_path.clone();
    }
    let (spec, environment) = mj_core::runtime::spawn_blocking(move || -> Result<_> {
        let command = if spec.command.is_relative() && spec.command.components().count() > 1 {
            spec.cwd.join(&spec.command)
        } else {
            spec.command.clone()
        };
        spec.command = resolve_command(&command, &environment)?;
        // Freeze the explicit provider selection as well as the bridge.
        if harness == HarnessKind::Codex
            && let Some(provider) = environment
                .get("CODEX_PATH")
                .filter(|path| !path.is_empty())
        {
            let provider = Path::new(provider);
            let provider = if provider.is_relative() && provider.components().count() > 1 {
                spec.cwd.join(provider)
            } else {
                provider.to_path_buf()
            };
            if let Some(provider) = find_command(&provider, &environment)? {
                let provider = provider.to_string_lossy().into_owned();
                spec.environment
                    .insert("CODEX_PATH".into(), provider.clone());
                environment.insert("CODEX_PATH".into(), provider);
            }
        }
        Ok((spec, environment))
    })
    .await
    .context("harness executable resolution task failed")??;
    Ok(PreparedHarnessLaunch {
        spec,
        environment,
        managed,
        managed_node,
    })
}

#[cfg(windows)]
async fn prepare_platform_launch(
    _: HarnessKind,
    _: HarnessRuntimePolicy,
    _: ExecutionPolicy,
    mut spec: AcpSupervisorSpec,
    mut environment: BTreeMap<String, String>,
    _: bool,
) -> Result<PreparedHarnessLaunch> {
    if super::supports_worker_integrations() {
        super::tool_cache::prepare(&spec.cwd, &mut environment)?;
    }
    let requested = if spec.command.is_relative() && spec.command.components().count() > 1 {
        spec.cwd.join(&spec.command)
    } else {
        spec.command.clone()
    };
    spec.command = find_command(&requested, &environment)?
        .with_context(|| format!("harness command {} not found", requested.display()))?;
    Ok(PreparedHarnessLaunch {
        spec,
        environment,
        managed: None,
        managed_node: None,
    })
}

#[cfg(windows)]
pub(super) async fn freeze_node_entrypoints(
    setup: tempfile::TempDir,
    _: &mut PreparedHarnessLaunch,
) -> Result<tempfile::TempDir> {
    Ok(setup)
}
#[cfg(windows)]
pub(super) fn find_command(
    command: &Path,
    environment: &BTreeMap<String, String>,
) -> Result<Option<PathBuf>> {
    if command.components().count() > 1 || command.is_absolute() {
        return Ok(
            mj_harness_install::program_path::is_executable_file(command)
                .then(|| command.to_owned()),
        );
    }
    let path = environment
        .iter()
        .find(|(key, _)| key.eq_ignore_ascii_case("PATH"))
        .map(|(_, value)| std::ffi::OsStr::new(value));
    Ok(mj_harness_install::program_path::find_executable_on_path(
        &command.to_string_lossy(),
        path,
    ))
}
#[cfg(windows)]
pub(super) fn prepare_review_gate(
    _: &mj_core::worker_launch::WorkerLaunchConfig,
) -> Result<Vec<String>> {
    anyhow::bail!("review gate is not yet supported on Windows workers")
}

/// Keep Mjolnir's JavaScript entrypoints independent of project-selected Node
/// shims. Provider launch APIs accept an executable path, so those get a private
/// launcher rather than depending on the bridge's PATH again.
#[cfg(unix)]
pub(super) async fn freeze_node_entrypoints(
    setup: tempfile::TempDir,
    launch: &mut PreparedHarnessLaunch,
) -> Result<tempfile::TempDir> {
    let bridge_uses_node = uses_env_node(&launch.spec.command).await?;
    let mut providers = Vec::new();
    for name in ["CODEX_PATH", "CLAUDE_CODE_EXECUTABLE", "MUSE_CLI"] {
        if let Some(path) = launch.environment.get(name)
            && uses_env_node(Path::new(path)).await?
        {
            providers.push((name, PathBuf::from(path)));
        }
    }
    if !bridge_uses_node && providers.is_empty() {
        return Ok(setup);
    }
    let mut probe = tokio::process::Command::new("node");
    probe
        .args(["-p", "process.execPath"])
        .env_clear()
        .envs(&launch.environment)
        .current_dir("/");
    let output = mj_core::subprocess::capture(&mut probe)
        .await
        .context("resolve bridge Node executable")?;
    anyhow::ensure!(
        output.status.success(),
        "resolve bridge Node executable: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    // process.execPath resolves version-manager shims to the actual interpreter.
    let node = PathBuf::from(String::from_utf8(output.stdout)?.trim());
    anyhow::ensure!(node.is_absolute(), "bridge Node executable is not absolute");
    if bridge_uses_node {
        launch
            .spec
            .args
            .insert(0, launch.spec.command.to_string_lossy().into_owned());
        launch.spec.command = node.clone();
    }
    let (providers, setup) = mj_core::runtime::spawn_blocking(move || -> Result<_> {
        // The blocking writer owns its generation until it finishes, even if
        // preparation stopped waiting for it.
        let root = setup.path().join("node-entrypoints");
        let mut launchers = Vec::new();
        if !providers.is_empty() {
            std::fs::create_dir_all(&root)?;
        }
        for (name, entrypoint) in providers {
            let launcher = root.join(name);
            let quote = mj_core::targets::posix_quote;
            let script = format!(
                "#!/bin/sh\nexec {} {} \"$@\"\n",
                quote(&node.to_string_lossy()),
                quote(&entrypoint.to_string_lossy())
            );
            // The shared writer never holds a writable descriptor in this
            // multithreaded process, so a concurrent fork cannot make the
            // published launcher fail with ETXTBSY.
            super::shell_environment::write_executable(&launcher, &script)?;
            launchers.push((name, launcher));
        }
        Ok((launchers, setup))
    })
    .await
    .context("prepare Node entrypoint launchers")??;
    for (name, launcher) in providers {
        let launcher = launcher.to_string_lossy().into_owned();
        launch.environment.insert(name.into(), launcher.clone());
        launch.spec.environment.insert(name.into(), launcher);
    }
    Ok(setup)
}

#[cfg(unix)]
async fn uses_env_node(path: &Path) -> Result<bool> {
    use tokio::io::AsyncReadExt;
    let file = match tokio::fs::File::open(path).await {
        Ok(file) => file,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(false),
        Err(error) => {
            return Err(error)
                .with_context(|| format!("read runtime entrypoint {}", path.display()));
        }
    };
    // Read just the interpreter prefix, not the JavaScript bundle or ELF body.
    let mut prefix = Vec::new();
    file.take(b"#!/usr/bin/env node\r\n".len() as u64)
        .read_to_end(&mut prefix)
        .await?;
    Ok(prefix.starts_with(b"#!/usr/bin/env node\n")
        || prefix.starts_with(b"#!/usr/bin/env node\r\n"))
}

/// Every Node-using harness needs the runtime even when its adapter is already
/// installed. dsh-acp 0.8 always drives the JavaScript DSH runtime.
#[cfg(unix)]
pub(super) async fn needs_node_runtime(
    harness: HarnessKind,
    _environment: &BTreeMap<String, String>,
) -> Result<bool> {
    Ok(harness_uses_node_runtime(harness))
}

/// Reviewer homes can be created after provisioning. Link their mbx lookup to
/// machine policy too, without changing XDG_CONFIG_HOME for any other program.
pub(super) async fn link_build_cache_configuration(
    environment: &BTreeMap<String, String>,
) -> Result<()> {
    let Some(source) = environment.get("MJ_MBX_CONFIG_DIR") else {
        return Ok(());
    };
    let source = Path::new(source).join("config.toml");
    let root = match environment
        .get("XDG_CONFIG_HOME")
        .filter(|value| !value.is_empty())
    {
        Some(root) => std::path::PathBuf::from(root),
        None => Path::new(
            environment
                .get("HOME")
                .context("mbx configuration needs HOME")?,
        )
        .join(".config"),
    };
    mj_core::runtime::spawn_blocking(move || -> Result<()> {
        // The shared cache is optional. The controller reports why it could not
        // prepare the policy and starts the session without the mbx launchers,
        // so a policy that is absent here must not refuse the harness. Report
        // the OS error rather than calling every failure "missing": a host file
        // the container cannot reach is a different problem from one that was
        // never published.
        let directory = root.join("mbx");
        let destination = directory.join("config.toml");
        match std::fs::metadata(&source) {
            Ok(metadata) if metadata.is_file() => {}
            Ok(_) => {
                remove_stale_configuration_link(&destination, &source);
                tracing::warn!(
                    configuration = %source.display(),
                    "shared machine mbx configuration is not a file; mbx uses its own defaults"
                );
                return Ok(());
            }
            Err(error) => {
                remove_stale_configuration_link(&destination, &source);
                tracing::warn!(
                    configuration = %source.display(),
                    %error,
                    "shared machine mbx configuration is unavailable; mbx uses its own defaults"
                );
                return Ok(());
            }
        }
        std::fs::create_dir_all(&directory).context("create mbx configuration lookup directory")?;
        if std::fs::read_link(&destination).ok().as_ref() == Some(&source) {
            return Ok(());
        }
        let staging = tempfile::tempdir_in(&directory).context("stage mbx configuration link")?;
        let link = staging.path().join("config.toml");
        #[cfg(unix)]
        std::os::unix::fs::symlink(&source, &link).context("link shared mbx configuration")?;
        #[cfg(windows)]
        std::os::windows::fs::symlink_file(&source, &link)
            .context("link shared mbx configuration")?;
        std::fs::rename(link, destination).context("publish mbx configuration link")?;
        Ok(())
    })
    .await
    .context("mbx configuration link task failed")?
}

/// A policy that existed when the home was prepared can disappear, leaving a
/// link to nothing. Remove only Mjolnir's own link; a real file belongs to the
/// user.
fn remove_stale_configuration_link(destination: &Path, source: &Path) {
    if std::fs::read_link(destination).ok().as_deref() != Some(source) {
        return;
    }
    if let Err(error) = std::fs::remove_file(destination) {
        tracing::warn!(
            configuration = %destination.display(),
            %error,
            "could not remove a stale shared mbx configuration link"
        );
    }
}

#[cfg(unix)]
fn resolve_command(command: &Path, environment: &BTreeMap<String, String>) -> Result<PathBuf> {
    find_command(command, environment)?
        .context("runtime command is not executable on the selected PATH")
}

#[cfg(unix)]
pub(super) use harness::find_command;

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    #[tokio::test]
    async fn dsh_node_entrypoint_is_frozen_outside_project_cwd() {
        let root = tempfile::tempdir().unwrap();
        let bin = root.path().join("bin");
        std::fs::create_dir(&bin).unwrap();
        let entry = bin.join("dsh-acp");
        std::fs::write(&entry, "#!/usr/bin/env node\n").unwrap();
        mj_core::test_hooks::install_fake_command(
            &bin,
            "node",
            "#!/bin/sh\n[ \"$PWD\" = / ] || exit 1\necho /opt/node/bin/node\n",
        );
        let mut launch = PreparedHarnessLaunch {
            spec: AcpSupervisorSpec {
                command: entry.clone(),
                args: Vec::new(),
                environment: BTreeMap::new(),
                excluded_environment: Vec::new(),
                cwd: root.path().join("missing-project"),
                harness_lease: None,
                node_lease: None,
            },
            environment: BTreeMap::from([("PATH".into(), bin.display().to_string())]),
            managed: None,
            managed_node: None,
        };
        let setup = tempfile::tempdir().unwrap();
        let _setup = freeze_node_entrypoints(setup, &mut launch).await.unwrap();
        assert_eq!(launch.spec.command, Path::new("/opt/node/bin/node"));
        assert_eq!(launch.spec.args, [entry.display().to_string()]);
    }

    // Hard-won: dsh-acp 0.8 always drives the JavaScript DSH runtime.
    #[tokio::test]
    async fn dsh_always_prepares_a_compatible_node_runtime() {
        assert!(
            needs_node_runtime(HarnessKind::Dsh, &BTreeMap::new())
                .await
                .unwrap(),
            "a missing PATH must select the managed Node fallback, not fail discovery"
        );

        let tools = tempfile::tempdir().unwrap();
        let current = format!(
            "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'dsh-acp {}'; fi\n",
            mj_core::harness_runtime::DSH_ACP_VERSION
        );
        mj_core::test_hooks::install_fake_command(tools.path(), "dsh-acp", &current);
        let environment = BTreeMap::from([(
            "PATH".to_owned(),
            tools.path().to_string_lossy().into_owned(),
        )]);
        assert!(
            needs_node_runtime(HarnessKind::Dsh, &environment)
                .await
                .unwrap(),
            "even a current ambient dsh-acp needs the JavaScript DSH runtime"
        );
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn reviewer_and_primary_homes_read_the_same_replaced_machine_policy() {
        let root = tempfile::tempdir().unwrap();
        let shared = root.path().join("shared");
        std::fs::create_dir(&shared).unwrap();
        let policy = shared.join("config.toml");
        mj_core::config::atomic_write(&policy, b"[target]\nmax_size = '100GiB'\n").unwrap();
        for home in ["primary", "reviewer"] {
            let environment = BTreeMap::from([
                (
                    "MJ_MBX_CONFIG_DIR".into(),
                    shared.to_string_lossy().into_owned(),
                ),
                (
                    "XDG_CONFIG_HOME".into(),
                    root.path().join(home).to_string_lossy().into_owned(),
                ),
            ]);
            link_build_cache_configuration(&environment).await.unwrap();
            assert_eq!(
                environment["XDG_CONFIG_HOME"],
                root.path().join(home).to_string_lossy()
            );
        }
        mj_core::config::atomic_write(&policy, b"[target]\nmax_size = '300GiB'\n").unwrap();
        for home in ["primary", "reviewer"] {
            assert_eq!(
                std::fs::read(root.path().join(home).join("mbx/config.toml")).unwrap(),
                b"[target]\nmax_size = '300GiB'\n"
            );
        }
    }

    // Hard-won: #1849: a sibling test seeded the shared login environment from the session's process, prepending its tool-cache bin to PATH
    #[tokio::test]
    async fn harness_launch_resolves_empty_path_entry_in_bridge_cwd() {
        use std::os::unix::fs::PermissionsExt;
        let worker_cwd = std::env::current_dir().unwrap();
        let other = tempfile::Builder::new()
            .prefix("mj-bridge-")
            .tempfile_in(&worker_cwd)
            .unwrap();
        let name = other
            .path()
            .file_name()
            .unwrap()
            .to_string_lossy()
            .into_owned();
        std::fs::set_permissions(other.path(), std::fs::Permissions::from_mode(0o755)).unwrap();
        let temp = tempfile::tempdir().unwrap();
        // The launch resolves the command through the filesystem, so compare
        // canonical paths: on macOS a tempdir's `/var` is `/private/var`.
        let root = temp.path().canonicalize().unwrap();
        let expected = root.join(&name);
        std::fs::write(&expected, b"#!/bin/sh\n").unwrap();
        std::fs::set_permissions(&expected, std::fs::Permissions::from_mode(0o755)).unwrap();
        let spec = AcpSupervisorSpec {
            command: name.into(),
            args: vec![],
            environment: BTreeMap::from([("PATH".into(), ":/nonexistent".into())]),
            // The process-wide login environment is seeded by whichever test
            // runs first. A seed copied from a Mjolnir session's own process
            // carries MJ_TOOL_CACHE_DIR, which puts the tool cache's bin
            // directory first on PATH. This test checks only the bridge's PATH.
            excluded_environment: vec!["MJ_TOOL_CACHE_DIR".into()],
            cwd: root.clone(),
            harness_lease: None,
            node_lease: None,
        };
        let prepared = prepare_harness_private_launch(
            HarnessKind::Codex,
            HarnessRuntimePolicy::Image,
            ExecutionPolicy::ConfiguredApprovals,
            spec,
        )
        .await
        .unwrap();
        assert_eq!(prepared.spec.command, expected);
        assert_eq!(
            std::env::split_paths(&prepared.environment["PATH"])
                .next()
                .unwrap(),
            root
        );
    }

    // A failed optional cache must not refuse the harness: the controller
    // deliberately starts a session without the shared cache when it cannot
    // verify the in-container mbx copy, but the worker then refused to start
    // because the unpublished policy was absent.
    #[tokio::test]
    async fn a_missing_machine_policy_does_not_refuse_the_harness() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        let missing = root.path().join("missing");
        std::fs::create_dir_all(home.join("mbx")).unwrap();
        std::os::unix::fs::symlink(missing.join("config.toml"), home.join("mbx/config.toml"))
            .unwrap();
        let environment = BTreeMap::from([
            (
                "MJ_MBX_CONFIG_DIR".into(),
                missing.to_string_lossy().into_owned(),
            ),
            (
                "XDG_CONFIG_HOME".into(),
                home.to_string_lossy().into_owned(),
            ),
        ]);
        link_build_cache_configuration(&environment).await.unwrap();
        assert!(!home.join("mbx/config.toml").exists());
    }
}

/// Only a supported primary may enforce the repository's review gate.
pub(super) fn primary_supervisor_spec(
    config: &mj_core::worker_launch::WorkerLaunchConfig,
) -> AcpSupervisorSpec {
    let mut spec = AcpSupervisorSpec::from(config);
    spec.environment.remove("MJ_REVIEW_GATE");
    if config.review_gate() {
        spec.excluded_environment
            .retain(|name| name != "MJ_REVIEW_GATE");
        spec.environment.insert("MJ_REVIEW_GATE".into(), "1".into());
    } else if !spec
        .excluded_environment
        .iter()
        .any(|name| name == "MJ_REVIEW_GATE")
    {
        spec.excluded_environment.push("MJ_REVIEW_GATE".into());
    }
    spec
}

#[cfg(unix)]
pub(super) fn prepare_review_gate(
    launch: &mj_core::worker_launch::WorkerLaunchConfig,
) -> Result<Vec<String>> {
    if !launch.prepares_review() {
        return Ok(Vec::new());
    }
    let mut notices = Vec::new();
    if launch.review_tools() {
        let git = mj_worker_review::capture::BoundedGit::new(
            mj_worker_review::capture::WORKSPACE_STATE_TIMEOUT,
        );
        let _cancel_git = git.cancellation_guard();
        let mut roots = vec![launch.cwd.clone()];
        roots.extend(super::reviewer_workspace_directories(launch));
        for repository in mj_worker_review::capture::discover_repositories(&git, &roots) {
            // Every session that may request review records where its work
            // starts, so its first review covers the commits made after it.
            mj_worker_review::capture::ensure_session_start_head(
                &git,
                &repository,
                &launch.session_id,
            )?;
            // Only a gated primary also holds its pushes to review.
            if !launch.review_gate() {
                continue;
            }
            use mj_worker_review::hook::{HookInstall, install_pre_push_hook};
            let reason = match install_pre_push_hook(&git, &repository) {
                Ok(HookInstall::Installed | HookInstall::Rewritten) => None,
                Ok(HookInstall::RefusedExistingBackup(path)) => {
                    Some(format!("{} already exists", path.display()))
                }
                Ok(HookInstall::RefusedWorkTreeHooksDirectory(path)) => Some(format!(
                    "{} is inside the work tree and is not ignored",
                    path.display()
                )),
                Err(error) => Some(format!("{error:#}")),
            };
            if let Some(reason) = reason {
                notices.push(format!(
                    "Before-push review in {}: {reason}; the gate is not installed.",
                    repository.display()
                ));
            }
        }
    } else {
        notices.push(format!(
            "Before-push review is not available for {}; this session runs without review.",
            launch.harness.display_name()
        ));
    }
    Ok(notices)
}

#[cfg(all(test, windows))]
mod windows_tests {
    use super::*;

    #[tokio::test]
    async fn ambient_path_override_is_case_insensitive_and_resolves_bridge() {
        let root = tempfile::tempdir().unwrap();
        let executable = root.path().join("bin").join("fake-bridge.exe");
        std::fs::create_dir_all(executable.parent().unwrap()).unwrap();
        std::fs::write(&executable, b"test executable").unwrap();
        let mut spec = AcpSupervisorSpec {
            command: "fake-bridge".into(),
            args: Vec::new(),
            environment: BTreeMap::from([
                ("pAtH".into(), ";bin;;".into()),
                (
                    mj_core::jev::FASTINO_KEY_ENVIRONMENT.to_ascii_lowercase(),
                    "secret".into(),
                ),
                ("excluded_api_key".into(), "secret".into()),
            ]),
            excluded_environment: vec!["EXCLUDED_API_KEY".into()],
            cwd: root.path().to_owned(),
            harness_lease: None,
            node_lease: None,
        };
        let prepared = prepare_harness_private_launch(
            HarnessKind::Codex,
            HarnessRuntimePolicy::Ambient,
            ExecutionPolicy::ConfiguredApprovals,
            spec.clone(),
        )
        .await
        .unwrap();
        assert_eq!(
            prepared.spec.command.canonicalize().unwrap(),
            executable.canonicalize().unwrap()
        );
        assert_eq!(
            prepared
                .environment
                .keys()
                .filter(|name| name.eq_ignore_ascii_case("path"))
                .count(),
            1
        );
        for variables in [&prepared.environment, &prepared.spec.environment] {
            let paths: Vec<_> = variables
                .iter()
                .filter(|(key, _)| key.eq_ignore_ascii_case("path"))
                .collect();
            assert_eq!(paths.len(), 1);
            assert_eq!(
                std::env::split_paths(paths[0].1).collect::<Vec<_>>(),
                vec![root.path().join("bin")]
            );
            assert!(!variables.keys().any(|key| {
                key.eq_ignore_ascii_case(mj_core::jev::FASTINO_KEY_ENVIRONMENT)
                    || key.eq_ignore_ascii_case("EXCLUDED_API_KEY")
            }));
        }
        let root_only = root.path().join("root-only.exe");
        std::fs::write(&root_only, b"not on path").unwrap();
        let mut missing = spec.clone();
        missing.command = "root-only".into();
        assert!(
            prepare_harness_private_launch(
                HarnessKind::Codex,
                HarnessRuntimePolicy::Ambient,
                ExecutionPolicy::ConfiguredApprovals,
                missing,
            )
            .await
            .is_err()
        );
        spec.command = "missing-bridge".into();
        let error = prepare_harness_private_launch(
            HarnessKind::Codex,
            HarnessRuntimePolicy::Ambient,
            ExecutionPolicy::ConfiguredApprovals,
            spec,
        )
        .await
        .err()
        .unwrap();
        assert!(format!("{error:#}").contains("missing-bridge"));
    }
}
