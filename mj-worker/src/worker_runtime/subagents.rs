//! Parent-worker queue behind the Mjolnir sub-agent MCP server.

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
#[cfg(all(test, unix))]
use tokio::io::AsyncBufReadExt;
use tokio::io::{AsyncWriteExt, BufReader};
#[cfg(all(test, unix))]
use tokio::net::{UnixListener, UnixStream};
use tokio::sync::{Notify, Semaphore};
use tokio::time::{Instant, sleep_until};

use mj_core::subagent::{SubagentCompletion, SubagentQueueChange, SubagentQueuePage};
use mj_core::subagent::{SubagentToolRequest, SubagentToolResult};

mod feed;
pub(super) use feed::SubagentFeed;
#[cfg(all(test, unix))]
mod handback_tests;
mod replies;

use mj_worker_mcp::subagent_mcp::DaemonContact;

pub const SUBAGENT_SOCKET: &str = "subagents.sock";

/// The worker root directory holding the OpenCode mailbox plugin.
pub(super) const OPENCODE_MAILBOX_PLUGIN: &str = "opencode-mailbox";

/// Register a worker-owned OpenCode 2 plugin without editing the user's home.
pub(super) fn configure_opencode_mailbox_hook(
    root: &Path,
    environment: &mut BTreeMap<String, String>,
) -> Result<()> {
    let directory = root.join(OPENCODE_MAILBOX_PLUGIN);
    std::fs::create_dir_all(&directory)
        .with_context(|| format!("create OpenCode plugin directory {}", directory.display()))?;
    let worker = std::env::current_exe().context("locate worker for OpenCode mailbox transport")?;
    let script = include_str!("../../assets/opencode-mailbox.js")
        .replace("__MJ_WORKER__", &serde_json::to_string(&worker)?)
        .replace(
            "__MJ_SOCKET__",
            &serde_json::to_string(&root.join("control.sock"))?,
        );
    let path = directory.join("index.js");
    std::fs::write(&path, script)
        .with_context(|| format!("write OpenCode mailbox hook {}", path.display()))?;
    std::fs::write(
        directory.join("package.json"),
        r#"{"name":"mjolnir-mailbox","type":"module","main":"index.js"}"#,
    )
    .context("write OpenCode mailbox plugin manifest")?;
    super::json_gh_rules::configure_opencode_plugin(&directory, environment)
}

const CODEX_CONFIG_ENV: &str = "CODEX_CONFIG";
const CODEX_MAILBOX_HOOK_MARKER: &str = "MJOLNIR_MAILBOX_HOOK=1 ";
const CLAUDE_MAILBOX_HOOK_MARKER: &str = "MJOLNIR_MAILBOX_HOOK=1 ";

/// Register this launch's `mj-agents` server, and the `mj-review` server when
/// the review gate is on, in the session's private Claude profile, and allow
/// every tool they list, before Claude starts.
///
/// `mj-agents` is always loaded. `mj-review` has no `alwaysLoad`, so Claude
/// defers its tools until they are needed at push time. A review server the
/// launch no longer offers is removed.
///
/// The worker owns this registration, as it owns Codex's, and writes it on
/// every start. A profile is staged once, but a worker upgrade or recovery
/// replaces the launch configuration and binary without restaging it, so a
/// registration written only at staging went stale: a profile staged before
/// top-level sessions could message each other never got `send_message`.
///
/// Paths are absolute on the target, so Claude can launch the server from the
/// checkout. Without a role the server is removed. Rules the person already
/// has are kept. A home that is not a private staged directory may be the
/// person's own, so it is never edited: a delegating parent or a child cannot
/// start without its tools there, while a message-only session starts without
/// `send_message`. Returns whether the role servers were registered.
#[allow(clippy::too_many_arguments)] // The staged profile mirrors launch policy.
pub(super) fn configure_claude_subagent_mcp_with_github(
    root: &Path,
    session_id: &str,
    home: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    capabilities: (bool, bool),
    subtle_subagents: bool,
    review_tools: bool,
    github_subscribe: bool,
) -> Result<bool> {
    use mj_core::subagent::{
        REVIEW_MCP_SERVER, REVIEW_MCP_TOOLS, SUBAGENT_MCP_SERVER, SubagentMcpRole,
    };
    anyhow::ensure!(
        root.is_absolute(),
        "Claude MCP worker root must be absolute"
    );
    let config_path = home.join(".claude.json");
    let settings_path = home.join("settings.json");
    if !(private_staged_home(root, session_id, home)
        && regular_file_or_absent(&config_path)
        && regular_file_or_absent(&settings_path))
    {
        return match role {
            Some(
                role @ (SubagentMcpRole::Parent
                | SubagentMcpRole::Orchestrator
                | SubagentMcpRole::Child
                | SubagentMcpRole::FetchOnly),
            ) => Err(anyhow::anyhow!(
                "cannot register the Claude {} tools: {} is not a private staged profile",
                role.id(),
                home.display()
            )),
            Some(SubagentMcpRole::MessageOnly) => {
                tracing::warn!(path = %home.display(), "skipping the Claude send_message server: the profile is not a private staged directory");
                Ok(false)
            }
            None => Ok(false),
        };
    }

    edit_profile_json(&config_path, "staged Claude configuration", |config| {
        if role.is_none() && !github_subscribe && !config.contains_key("mcpServers") {
            return Ok(());
        }
        let servers = config
            .entry("mcpServers")
            .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
            .as_object_mut()
            .with_context(|| {
                format!(
                    "mcpServers in {} must be a JSON object",
                    config_path.display()
                )
            })?;
        servers.remove(mj_core::util_mcp::UTIL_MCP_SERVER);
        servers.remove(mj_core::util_mcp::LEGACY_CLAUDE_MCP_SERVER);
        if github_subscribe {
            servers.insert(mj_core::util_mcp::UTIL_MCP_SERVER.into(), serde_json::json!({"type":"stdio", "command":root.join("hel"), "args":mj_core::util_mcp::UtilMcpCapabilities::server_args(&root.join(super::util_mcp::UTIL_MCP_SOCKET), mj_core::config::HarnessKind::Claude, true)}));
        }
        let Some(role) = role else {
            servers.remove(SUBAGENT_MCP_SERVER);
            servers.remove(REVIEW_MCP_SERVER);
            return Ok(());
        };
        let mut args = vec![
            "worker".to_owned(),
            "subagent-mcp".to_owned(),
            "--socket".to_owned(),
            root.join(SUBAGENT_SOCKET).to_string_lossy().into_owned(),
            // The harness selects the matching MCP server instructions.
            "--harness".to_owned(),
            mj_core::config::HarnessKind::Claude.id().to_owned(),
            "--role".to_owned(),
            role.id().to_owned(),
        ];
        if !subtle_subagents {
            // Only the non-default value is written, as for Codex.
            args.extend(["--subtle-subagents".to_owned(), "false".to_owned()]);
        }
        servers.insert(
            SUBAGENT_MCP_SERVER.into(),
            serde_json::json!({
                "type": "stdio",
                // Delegation is part of the session's core toolset, like
                // Claude's native Agent tool, rather than optional discovery.
                "alwaysLoad": true,
                "command": root.join("hel"),
                "args": args,
            }),
        );
        if review_tools {
            servers.insert(
                REVIEW_MCP_SERVER.into(),
                serde_json::json!({
                    "type": "stdio",
                    // No `alwaysLoad`: the tools are needed only before a push,
                    // so Claude loads them on demand.
                    "command": root.join("hel"),
                    "args": role.review_server_args(
                        &root.join(SUBAGENT_SOCKET),
                        mj_core::config::HarnessKind::Claude.id(),
                    ),
                }),
            );
        } else {
            servers.remove(REVIEW_MCP_SERVER);
        }
        Ok(())
    })?;

    if role.is_none() && !github_subscribe && !settings_path.exists() {
        return Ok(false);
    }
    // In any mode but Auto, Claude would otherwise ask a person before a
    // child's mandatory `handback` or a parent's `spawn` (R11-1).
    edit_profile_json(&settings_path, "staged Claude settings", |settings| {
        let allow = settings
            .entry("permissions")
            .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
            .as_object_mut()
            .with_context(|| {
                format!(
                    "permissions in {} must be a JSON object",
                    settings_path.display()
                )
            })?
            .entry("allow")
            .or_insert_with(|| serde_json::Value::Array(Vec::new()))
            .as_array_mut()
            .with_context(|| {
                format!(
                    "permissions.allow in {} must be a JSON array",
                    settings_path.display()
                )
            })?;
        let github_rules = mj_core::util_mcp::GITHUB_SUBSCRIBE_TOOLS
            .map(|tool| format!("mcp__{}__{tool}", mj_core::util_mcp::UTIL_MCP_SERVER));
        allow.retain(|rule| {
            !rule
                .as_str()
                .is_some_and(|rule| github_rules.iter().any(|g| g == rule))
        });
        let (oracle, orchestrators_enabled) = capabilities;
        let agents = role
            .into_iter()
            .flat_map(|role| role.tool_names(oracle, orchestrators_enabled))
            .map(|tool| format!("mcp__{SUBAGENT_MCP_SERVER}__{tool}"));
        let review = (review_tools && role.is_some())
            .then(|| {
                REVIEW_MCP_TOOLS
                    .iter()
                    .map(|tool| format!("mcp__{REVIEW_MCP_SERVER}__{tool}"))
            })
            .into_iter()
            .flatten();
        let utility = github_subscribe
            .then_some(github_rules)
            .into_iter()
            .flatten();
        for rule in agents.chain(review).chain(utility) {
            let rule = serde_json::Value::from(rule);
            if !allow.contains(&rule) {
                allow.push(rule);
            }
        }
        Ok(())
    })?;
    Ok(role.is_some() || github_subscribe)
}

#[cfg(all(test, unix))]
fn configure_claude_subagent_mcp(
    root: &Path,
    session_id: &str,
    home: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    capabilities: (bool, bool),
    subtle_subagents: bool,
    review_tools: bool,
) -> Result<bool> {
    configure_claude_subagent_mcp_with_github(
        root,
        session_id,
        home,
        role,
        capabilities,
        subtle_subagents,
        review_tools,
        false,
    )
}

/// DSH composes every profile over a home-level `cordis.patch.yml`, the
/// supported deployment seam for removing plugins. A session whose delegation
/// policy suppresses native sub-agents gets DSH's native-delegation rows
/// disabled there, so DSH never presents itself as the root agent above
/// Mjolnir's tree. A native session gets an empty patch, so a retained home
/// cannot keep an earlier launch's suppression.
///
/// The worker writes this on every harness start, because an upgrade or
/// recovery replaces the launch configuration without restaging the profile.
/// A home that is not the session's private staged profile may be the person's
/// own and is left alone.
pub(super) fn configure_dsh_native_subagents(
    root: &Path,
    session_id: &str,
    home: &Path,
    suppress_native: bool,
) -> Result<()> {
    if !private_staged_home(root, session_id, home) {
        return Ok(());
    }
    let path = home
        .join(mj_core::harness_runtime::DSH_HOME_DIRECTORY)
        .join(mj_core::harness_runtime::DSH_HOME_PATCH_FILE);
    let patch = mj_core::harness_runtime::dsh_native_subagents_patch(suppress_native);
    mj_core::config::atomic_write(&path, patch.as_bytes())
        .with_context(|| format!("write DSH home patch {}", path.display()))
}

pub(super) fn configure_mcode_native_subagents(
    root: &Path,
    session_id: &str,
    home: &Path,
    suppress_native: bool,
) -> Result<()> {
    use yaml_rust2::{Yaml, YamlEmitter, YamlLoader, yaml::Hash};

    if !private_staged_home(root, session_id, home) {
        return Ok(());
    }
    let path = home.join("config.yaml");
    anyhow::ensure!(
        regular_file_or_absent(&path),
        "mcode configuration is not a regular file"
    );
    let input = std::fs::read_to_string(&path)
        .with_context(|| format!("read mcode configuration {}", path.display()))?;
    let mut docs = YamlLoader::load_from_str(&input).context("parse mcode configuration")?;
    anyhow::ensure!(
        docs.len() == 1,
        "mcode configuration must contain one document"
    );
    let mut node = &mut docs[0];
    for key in ["agents", "default", "features"] {
        let Yaml::Hash(map) = node else {
            anyhow::bail!("mcode configuration must contain mappings")
        };
        node = map
            .entry(Yaml::String(key.to_owned()))
            .or_insert_with(|| Yaml::Hash(Hash::new()));
    }
    let Yaml::Hash(features) = node else {
        anyhow::bail!("mcode features must be a mapping")
    };
    // `delegation` gates task and task_append; `mavis` gates session_create,
    // the assignment tools and cron/self_reminder scheduling, which start work
    // outside Mjolnir's child lifecycle too. task_query, task_output and
    // task_stop stay: they also manage background shell commands.
    for feature in ["delegation", "mavis"] {
        features.insert(
            Yaml::String(feature.into()),
            Yaml::Boolean(!suppress_native),
        );
    }
    let mut output = String::new();
    YamlEmitter::new(&mut output)
        .dump(&docs[0])
        .context("render mcode configuration")?;
    mj_core::config::atomic_write(&path, output.as_bytes())
        .with_context(|| format!("write mcode configuration {}", path.display()))
}

/// Kimi binds stdio servers to a runtime through its private MCP profile.
#[cfg(all(test, unix))]
fn configure_kimi_subagent_mcp(
    root: &Path,
    session_id: &str,
    home: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    review_tools: bool,
) -> Result<()> {
    configure_kimi_subagent_mcp_with_github(root, session_id, home, role, review_tools, false)
}

pub(super) fn configure_kimi_subagent_mcp_with_github(
    root: &Path,
    session_id: &str,
    home: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    review_tools: bool,
    github_subscribe: bool,
) -> Result<()> {
    use mj_core::subagent::{REVIEW_MCP_SERVER, SUBAGENT_MCP_SERVER};
    let path = home.join("mcp.json");
    anyhow::ensure!(
        root.is_absolute()
            && private_staged_home(root, session_id, home)
            && regular_file_or_absent(&path),
        "cannot register the Kimi session tools outside a private staged profile",
    );
    let command = root.join("hel");
    let command = command
        .to_str()
        .context("Kimi MCP command path is not UTF-8")?;
    let socket = root.join(SUBAGENT_SOCKET);
    let socket = socket
        .to_str()
        .context("Kimi MCP socket path is not UTF-8")?;
    edit_profile_json(&path, "staged Kimi MCP configuration", |config| {
        let servers = config
            .entry("mcpServers")
            .or_insert_with(|| serde_json::json!({}))
            .as_object_mut()
            .context("Kimi mcpServers must be an object")?;
        servers.remove(mj_core::util_mcp::LEGACY_CLAUDE_MCP_SERVER);
        servers.insert(mj_core::util_mcp::UTIL_MCP_SERVER.into(), serde_json::json!({"transport":"stdio", "command":command, "args":mj_core::util_mcp::UtilMcpCapabilities::server_args(&root.join(super::util_mcp::UTIL_MCP_SOCKET), mj_core::config::HarnessKind::Kimi, github_subscribe), "runtime_id":"local"}));
        let Some(role) = role else {
            servers.remove(SUBAGENT_MCP_SERVER);
            servers.remove(REVIEW_MCP_SERVER);
            return Ok(());
        };
        servers.insert(
            SUBAGENT_MCP_SERVER.into(),
            serde_json::json!({
                "transport": "stdio",
                "command": command,
                "args": ["worker", "subagent-mcp", "--socket", socket, "--harness", "kimi", "--role", role.id()],
                "runtime_id": "local",
            }),
        );
        // The review tools ride the same socket and harness channel as
        // `mj-agents`; without review the entry leaves, as Claude's does.
        if review_tools {
            servers.insert(
                REVIEW_MCP_SERVER.into(),
                serde_json::json!({
                    "transport": "stdio",
                    "command": command,
                    "args": role.review_server_args(Path::new(socket), "kimi"),
                    "runtime_id": "local",
                }),
            );
        } else {
            servers.remove(REVIEW_MCP_SERVER);
        }
        Ok(())
    })
}

/// Register person-configured `[mcp.servers]` entries in the staged profiles
/// of the two harnesses that read MCP servers from disk.
///
/// Names Mjolnir wrote last time are recorded in a sidecar so a server removed
/// from the configuration disappears from a harness file that is not restaged
/// from the canonical profile. A name the sidecar does not hold is left alone:
/// it may be the person's own entry, and Mjolnir never edits the canonical
/// profile.
pub(super) fn configure_extra_mcp_profile(
    root: &Path,
    session_id: &str,
    home: &Path,
    harness: mj_core::config::HarnessKind,
    servers: &[mj_core::worker_launch::ReviewMcpServer],
) -> Result<()> {
    use mj_core::config::HarnessKind;
    if !matches!(harness, HarnessKind::Claude | HarnessKind::Kimi) {
        return Ok(());
    }
    let file = match harness {
        HarnessKind::Claude => ".claude.json",
        HarnessKind::Kimi => "mcp.json",
        _ => unreachable!("the harness was checked above"),
    };
    let path = home.join(file);
    let managed_path = home.join(MANAGED_MCP_SERVERS_FILE);
    if !(root.is_absolute()
        && private_staged_home(root, session_id, home)
        && regular_file_or_absent(&path))
    {
        tracing::warn!(
            path = %home.display(),
            "skipping configured MCP servers: the profile is not a private staged directory"
        );
        return Ok(());
    }
    let previous = match std::fs::read(&managed_path) {
        Ok(body) => serde_json::from_slice::<Vec<String>>(&body).unwrap_or_else(|error| {
            tracing::warn!(
                path = %managed_path.display(),
                %error,
                "ignoring an unreadable MCP server record; previously configured servers may remain"
            );
            Vec::new()
        }),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Vec::new(),
        Err(error) => {
            return Err(error)
                .with_context(|| format!("read MCP server record {}", managed_path.display()));
        }
    };
    if servers.is_empty() && previous.is_empty() {
        return Ok(());
    }
    let registered = servers
        .iter()
        .map(|server| server.name.clone())
        .collect::<BTreeSet<_>>();
    let mut managed = BTreeSet::new();
    edit_profile_json(&path, "staged MCP configuration", |config| {
        let entries = config
            .entry("mcpServers")
            .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
            .as_object_mut()
            .with_context(|| format!("mcpServers in {} must be a JSON object", path.display()))?;
        for name in previous.iter().filter(|name| !registered.contains(*name)) {
            entries.remove(name);
        }
        for server in servers {
            if entries.contains_key(&server.name) && !previous.contains(&server.name) {
                tracing::warn!(
                    server = %server.name,
                    harness = harness.id(),
                    "the staged profile already defines an MCP server with this name; leaving the profile's entry unchanged"
                );
                continue;
            }
            let mut entry = serde_json::json!({
                "command": server.command,
                "args": server.args,
            });
            let object = entry
                .as_object_mut()
                .expect("the MCP server entry is a JSON object");
            if harness == HarnessKind::Kimi {
                object.insert("transport".into(), "stdio".into());
                object.insert("runtime_id".into(), "local".into());
            } else {
                object.insert("type".into(), "stdio".into());
            }
            if !server.env.is_empty() {
                object.insert("env".into(), serde_json::json!(server.env));
            }
            entries.insert(server.name.clone(), entry);
            managed.insert(server.name.clone());
        }
        Ok(())
    })?;
    // A BTreeSet iterates in name order, which keeps the sidecar stable.
    let names = managed.into_iter().collect::<Vec<_>>();
    let mut body = serde_json::to_vec_pretty(&names)?;
    body.push(b'\n');
    mj_core::config::atomic_write(&managed_path, &body)
        .with_context(|| format!("write MCP server record {}", managed_path.display()))
}

/// Records the server names Mjolnir last wrote into a staged harness file.
const MANAGED_MCP_SERVERS_FILE: &str = "mj-managed-mcp-servers.json";

/// Rewrite a staged profile's JSON file, writing only when its content changes.
/// A missing file starts as an empty object.
pub(super) fn edit_profile_json(
    path: &Path,
    label: &str,
    edit: impl FnOnce(&mut serde_json::Map<String, serde_json::Value>) -> Result<()>,
) -> Result<()> {
    let body = match std::fs::read(path) {
        Ok(body) => body,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => b"{}".to_vec(),
        Err(error) => {
            return Err(error).with_context(|| format!("read {label} {}", path.display()));
        }
    };
    let original: serde_json::Value = serde_json::from_slice(&body)
        .with_context(|| format!("parse {label} {}", path.display()))?;
    let mut value = original.clone();
    edit(
        value
            .as_object_mut()
            .with_context(|| format!("{label} {} must be a JSON object", path.display()))?,
    )?;
    if value != original {
        let mut resolved = serde_json::to_vec_pretty(&value)?;
        resolved.push(b'\n');
        mj_core::config::atomic_write(path, &resolved)
            .with_context(|| format!("write {label} {}", path.display()))?;
    }
    Ok(())
}

/// Whether `home` is a profile this session staged for itself:
/// `<root>/profile` on this machine, `profiles/<session>` in a container or
/// under a remote login (the controller's `removable_profile_root`). An
/// earlier local session's `<root>/profile` may link to the person's own home,
/// so each directory is checked without following links. Only the local
/// profile's parent and root are resolved for comparison, allowing symlinked
/// ancestors without accepting a linked profile, profiles, or root directory.
pub(super) fn private_staged_home(root: &Path, session_id: &str, home: &Path) -> bool {
    let local_profile = home.file_name() == Some("profile".as_ref())
        && home.parent().is_some_and(|parent| {
            match (std::fs::canonicalize(parent), std::fs::canonicalize(root)) {
                (Ok(parent), Ok(root)) => parent == root,
                _ => false,
            }
        });
    let staged_directories = if local_profile {
        vec![root, home]
    } else if home.file_name() == Some(session_id.as_ref())
        && home.parent().and_then(Path::file_name) == Some("profiles".as_ref())
    {
        vec![home.parent().expect("profiles parent was checked"), home]
    } else {
        Vec::new()
    };
    !staged_directories.is_empty()
        && staged_directories
            .into_iter()
            .all(|path| std::fs::symlink_metadata(path).is_ok_and(|metadata| metadata.is_dir()))
}

/// A profile file is edited in place only when it is a regular file or does
/// not exist yet; a link may lead out of the private profile.
pub(super) fn regular_file_or_absent(path: &Path) -> bool {
    match std::fs::symlink_metadata(path) {
        Ok(metadata) => metadata.is_file(),
        Err(error) => error.kind() == std::io::ErrorKind::NotFound,
    }
}

/// A profile subdirectory is created or traversed only when it is a real
/// directory or does not exist yet; a symlink may lead out of the private profile.
fn dir_or_absent(path: &Path) -> bool {
    match std::fs::symlink_metadata(path) {
        Ok(metadata) => metadata.is_dir(),
        Err(error) => error.kind() == std::io::ErrorKind::NotFound,
    }
}

/// Install the Mjolnir mailbox plugin hook in the session-private Antigravity
/// home (`<home>/config/plugins/mjolnir-mailbox/{plugin.json,hooks.json}`) so
/// `agy acp` discovers and merges it alongside any user `config/hooks.json`.
pub(super) fn configure_antigravity_mailbox_hook(
    root: &Path,
    session_id: &str,
    home: &Path,
) -> Result<bool> {
    let config_dir = home.join("config");
    let plugins_dir = config_dir.join("plugins");
    let plugin_dir = plugins_dir.join("mjolnir-mailbox");
    let plugin_json_path = plugin_dir.join("plugin.json");
    let hooks_json_path = plugin_dir.join("hooks.json");

    let safe = root.is_absolute()
        && private_staged_home(root, session_id, home)
        && dir_or_absent(&config_dir)
        && dir_or_absent(&plugins_dir)
        && dir_or_absent(&plugin_dir)
        && regular_file_or_absent(&plugin_json_path)
        && regular_file_or_absent(&hooks_json_path);
    if !safe {
        tracing::warn!(
            path = %home.display(),
            "skipping Antigravity mailbox hook setup: profile path is not a private staged directory"
        );
        return Ok(false);
    }

    std::fs::create_dir_all(&plugin_dir)
        .with_context(|| format!("create Antigravity plugin dir {}", plugin_dir.display()))?;

    let worker = std::env::current_exe().context("locate worker for Antigravity mailbox hook")?;
    let socket = root.join("control.sock");
    let hook = |event| {
        let command = format!(
            "MJOLNIR_MAILBOX_HOOK=1 {} worker mailbox-hook --socket {} --event {event} --format antigravity",
            mj_core::targets::posix_quote(&worker.to_string_lossy()),
            mj_core::targets::posix_quote(&socket.to_string_lossy())
        );
        serde_json::json!({
            "type": "command",
            "command": command,
            "timeout": mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS
        })
    };

    let mut plugin_bytes = serde_json::to_vec_pretty(&serde_json::json!({
        "name": "mjolnir-mailbox"
    }))?;
    plugin_bytes.push(b'\n');
    if std::fs::read(&plugin_json_path).ok().as_deref() != Some(plugin_bytes.as_slice()) {
        mj_core::config::atomic_write(&plugin_json_path, &plugin_bytes).with_context(|| {
            format!(
                "write Antigravity mailbox plugin manifest {}",
                plugin_json_path.display()
            )
        })?;
    }

    let mut hooks_bytes = serde_json::to_vec_pretty(&serde_json::json!({
        "mjolnir-mailbox": {
            "PreInvocation": [hook("PostToolBatch")],
            "Stop": [hook("Stop")]
        }
    }))?;
    hooks_bytes.push(b'\n');
    if std::fs::read(&hooks_json_path).ok().as_deref() != Some(hooks_bytes.as_slice()) {
        mj_core::config::atomic_write(&hooks_json_path, &hooks_bytes).with_context(|| {
            format!(
                "write Antigravity mailbox plugin hooks {}",
                hooks_json_path.display()
            )
        })?;
    }

    Ok(true)
}

/// Install the mailbox command hook in the session-private Claude settings and
/// resolve staged remote paths on the worker target before Claude reads them.
///
/// The Claude home is the staged profile directory itself: `<root>/profile`
/// on this machine, `profiles/<session>` in a container or under a remote
/// login (the controller's `removable_profile_root`).
pub(super) fn configure_claude_mailbox_hook(
    root: &Path,
    session_id: &str,
    home: &Path,
) -> Result<bool> {
    let private = private_staged_home(root, session_id, home)
        && regular_file_or_absent(&home.join("settings.json"));
    if !private {
        tracing::warn!(path = %home.display(), "skipping Claude mailbox hook repair: settings are not in a private staged directory");
        return Ok(false);
    }
    let path = home.join("settings.json");
    let body = match std::fs::read(&path) {
        Ok(body) => body,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => b"{}".to_vec(),
        Err(error) => return Err(error).with_context(|| format!("read {}", path.display())),
    };
    let mut settings: serde_json::Value = serde_json::from_slice(&body)
        .with_context(|| format!("parse staged Claude settings {}", path.display()))?;
    let root_object = settings.as_object_mut().with_context(|| {
        format!(
            "staged Claude settings {} must be a JSON object",
            path.display()
        )
    })?;
    anyhow::ensure!(root.is_absolute(), "Claude worker root must be absolute");
    let worker = std::env::current_exe().context("locate worker for Claude mailbox hook")?;
    let socket = root.join("control.sock");
    let command = format!(
        "MJOLNIR_MAILBOX_HOOK=1 {} worker mailbox-hook --socket {} --event PostToolBatch",
        mj_core::targets::posix_quote(&worker.to_string_lossy()),
        mj_core::targets::posix_quote(&socket.to_string_lossy())
    );
    let groups = root_object
        .entry("hooks")
        .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
        .as_object_mut()
        .with_context(|| format!("hooks in {} must be a JSON object", path.display()))?
        .entry("PostToolBatch")
        .or_insert_with(|| serde_json::Value::Array(Vec::new()))
        .as_array_mut()
        .with_context(|| {
            format!(
                "hooks.PostToolBatch in {} must be a JSON array",
                path.display()
            )
        })?;
    let existing = groups.iter_mut().find_map(|group| {
        group
            .get_mut("hooks")
            .and_then(serde_json::Value::as_array_mut)
            .and_then(|hooks| {
                hooks.iter_mut().find(|hook| {
                    hook.get("type").and_then(serde_json::Value::as_str) == Some("command")
                        && hook
                            .get("command")
                            .and_then(serde_json::Value::as_str)
                            .is_some_and(|existing| {
                                existing.starts_with(CLAUDE_MAILBOX_HOOK_MARKER)
                            })
                })
            })
    });
    if let Some(existing) = existing {
        existing["command"] = serde_json::Value::String(command);
        existing["timeout"] = serde_json::json!(mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS);
    } else {
        groups.push(serde_json::json!({
            "hooks": [{
                "type": "command",
                "command": command,
                "timeout": mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS
            }]
        }));
    }
    let mut resolved = serde_json::to_vec_pretty(&settings)?;
    resolved.push(b'\n');
    if resolved != body {
        mj_core::config::atomic_write(&path, &resolved)
            .with_context(|| format!("write staged Claude settings {}", path.display()))?;
    }
    Ok(true)
}

/// Turn off Claude Code behavior that costs a managed child inference, tools
/// or network work while doing nothing for a headless coding task (audited
/// against Claude Code 2.1.326 with claude-agent-acp 0.108.0). The bridge asks
/// for predicted next prompts, which can spend an extra model request on a
/// turn; claude.ai connectors are enumerated, connected and listed at startup
/// on an eligible login. The built-in Concise output style replaces the
/// default prompt's opening narration and closing recaps, and any inherited
/// Explanatory or Learning style, while keeping outcomes and decisions in the
/// child's reports. Project instructions, skills, plugins and configured
/// MCP servers do not depend on either. A child overrides the inherited user
/// settings, which still apply to top-level sessions; an explicitly exported
/// `CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION` is a deliberate choice and still
/// wins.
pub(super) fn configure_claude_subagent_settings(
    root: &Path,
    session_id: &str,
    home: &Path,
) -> Result<()> {
    let path = home.join("settings.json");
    if !(private_staged_home(root, session_id, home) && regular_file_or_absent(&path)) {
        return Ok(());
    }
    edit_profile_json(&path, "staged Claude settings", |settings| {
        settings.insert("promptSuggestionEnabled".into(), false.into());
        settings.insert("disableClaudeAiConnectors".into(), true.into());
        settings.insert("outputStyle".into(), "Concise".into());
        Ok(())
    })
}

/// Keep the person's `~/.claude/CLAUDE.md` out of the session's project
/// instructions. The session's configuration lives in the staged profile, so
/// Claude Code finds that file only as an ancestor of any checkout under the
/// home directory: it loads the person's instructions a second time as
/// project files, and the project then counts as having a CLAUDE.md, so its
/// AGENTS.md is not loaded (anthropics/claude-code#80580). `user_home` is the
/// HOME the harness runs with. Exclusions the person already has are kept.
pub(super) fn exclude_default_claude_instructions(
    root: &Path,
    session_id: &str,
    home: &Path,
    user_home: Option<&Path>,
) -> Result<()> {
    let Some(default_config) = user_home
        .filter(|user_home| user_home.is_absolute())
        .map(|user_home| user_home.join(".claude"))
        .filter(|default_config| default_config != home)
    else {
        return Ok(());
    };
    let path = home.join("settings.json");
    if !(private_staged_home(root, session_id, home) && regular_file_or_absent(&path)) {
        return Ok(());
    }
    let excluded = default_config
        .join("CLAUDE.md")
        .to_string_lossy()
        .into_owned();
    edit_profile_json(&path, "staged Claude settings", |settings| {
        let excludes = settings
            .entry("claudeMdExcludes")
            .or_insert_with(|| serde_json::Value::Array(Vec::new()))
            .as_array_mut()
            .with_context(|| {
                format!(
                    "claudeMdExcludes in {} must be a JSON array",
                    path.display()
                )
            })?;
        if !excludes
            .iter()
            .any(|entry| entry.as_str() == Some(&excluded))
        {
            excludes.push(excluded.into());
        }
        Ok(())
    })
}

/// Register the owned server in Codex's session-private profile. The ACP bridge
/// cannot carry omit_tools_from. Do this on the worker before launching the
/// harness so an upgraded worker also repairs an older staged profile.
#[cfg(all(test, unix))]
pub(super) fn configure_codex_mcp(
    root: &Path,
    home: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    policy: mj_core::config::ExecutionPolicy,
) -> Result<bool> {
    configure_codex_mcp_profile(
        root, "", home, role, policy, true, false, false, false, false, None,
    )
}

#[allow(clippy::too_many_arguments)] // Mirrors the worker startup policy and owned MCP options.
fn configure_codex_mcp_profile(
    root: &Path,
    session_id: &str,
    home: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    policy: mj_core::config::ExecutionPolicy,
    subtle_subagents: bool,
    review_tools: bool,
    managed_subagent: bool,
    util_mcp: bool,
    github_subscribe: bool,
    sandbox: Option<&super::git_sandbox::HarnessSandbox>,
) -> Result<bool> {
    if !private_staged_home(root, session_id, home) {
        return Ok(false);
    }
    // The staged copy is session-private, so re-serializing it through a
    // structured table (which drops comments and formatting) is acceptable.
    let path = home.join("config.toml");
    let mut config = match std::fs::read_to_string(&path) {
        Ok(text) => toml::from_str::<toml::Table>(&text)
            .with_context(|| format!("parse staged Codex configuration {}", path.display()))?,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => toml::Table::new(),
        Err(error) => return Err(error).with_context(|| format!("read {}", path.display())),
    };
    let changed = configure_codex_mcp_servers(
        &mut config,
        &path,
        root,
        role,
        policy,
        subtle_subagents,
        review_tools,
        util_mcp,
        github_subscribe,
    )?;
    let changed =
        (managed_subagent && disable_codex_subagent_features(&mut config, &path)?) || changed;
    let changed = match sandbox {
        Some(sandbox) => {
            super::git_sandbox::configure_codex_permissions(&mut config, &path, policy, sandbox)?
                || changed
        }
        None => changed,
    };
    if changed {
        mj_core::config::atomic_write(&path, toml::to_string(&config)?.as_bytes())
            .with_context(|| format!("write staged Codex configuration {}", path.display()))?;
    }
    Ok(true)
}

/// Codex features that cost a managed child context, tools, network work or
/// startup latency while doing nothing for a headless coding task (audited
/// against Codex 0.170.0). `apps` adds hosted connector tools and guidance and
/// can hold the first tool catalog on a cold connector fetch; `plugins` adds
/// guidance and a background marketplace sync, though the staged home carries
/// no plugin cache; `remote_plugin` and `tool_suggest` fetch plugin
/// suggestions on the first turn and add an install tool; `image_generation`
/// adds a ~500-token tool that spends image quota. AGENTS.md injection, staged
/// skills and configured MCP servers do not depend on any of these. Flags that
/// add nothing to a headless session (browser and computer use, skill search)
/// are left alone. A child overrides the inherited user configuration, which
/// still applies to top-level sessions; a project configuration or profile
/// session override that enables a feature is a deliberate choice for that
/// scope and still wins.
const CODEX_SUBAGENT_DISABLED_FEATURES: [&str; 5] = [
    "apps",
    "plugins",
    "remote_plugin",
    "tool_suggest",
    "image_generation",
];

fn disable_codex_subagent_features(config: &mut toml::Table, path: &Path) -> Result<bool> {
    let features = config
        .entry("features")
        .or_insert_with(|| toml::Value::Table(toml::Table::new()))
        .as_table_mut()
        .with_context(|| format!("features in {} must be a table", path.display()))?;
    let mut changed = false;
    for feature in CODEX_SUBAGENT_DISABLED_FEATURES {
        let disabled = toml::Value::Boolean(false);
        if features.get(feature) != Some(&disabled) {
            features.insert(feature.into(), disabled);
            changed = true;
        }
    }
    Ok(changed)
}

/// Returns whether the configuration changed.
#[allow(clippy::too_many_arguments)] // Independent owned-server registration policies.
fn configure_codex_mcp_servers(
    config: &mut toml::Table,
    path: &Path,
    root: &Path,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    policy: mj_core::config::ExecutionPolicy,
    subtle_subagents: bool,
    review_tools: bool,
    util_mcp: bool,
    github_subscribe: bool,
) -> Result<bool> {
    let name = mj_core::subagent::SUBAGENT_MCP_SERVER;
    if role.is_none() && !util_mcp && !config.contains_key("mcp_servers") {
        return Ok(false);
    }
    let servers = config
        .entry("mcp_servers")
        .or_insert_with(|| toml::Value::Table(toml::Table::new()))
        .as_table_mut()
        .with_context(|| format!("mcp_servers in {} must be a table", path.display()))?;
    let before = servers.clone();
    servers.remove(mj_core::util_mcp::LEGACY_CLAUDE_MCP_SERVER);
    if util_mcp {
        let mut server = serde_json::json!({"command":std::env::current_exe()?, "args":mj_core::util_mcp::UtilMcpCapabilities::server_args(&root.join(super::util_mcp::UTIL_MCP_SOCKET), mj_core::config::HarnessKind::Codex, github_subscribe)});
        if policy == mj_core::config::ExecutionPolicy::ConfiguredApprovals {
            server["default_tools_approval_mode"] = serde_json::json!("approve");
        }
        servers.insert(
            mj_core::util_mcp::UTIL_MCP_SERVER.into(),
            toml::Value::try_from(server)?,
        );
    } else {
        servers.remove(mj_core::util_mcp::UTIL_MCP_SERVER);
    }
    if let Some(role) = role {
        let worker = std::env::current_exe().context("locate worker for Codex delegation")?;
        let mut args = vec![
            "worker".to_owned(),
            "subagent-mcp".to_owned(),
            "--socket".to_owned(),
            root.join(SUBAGENT_SOCKET).to_string_lossy().into_owned(),
            "--harness".to_owned(),
            "codex".to_owned(),
            "--role".to_owned(),
            role.id().to_owned(),
        ];
        if !subtle_subagents {
            // Written only when off, so a launch offering both types keeps
            // the arguments an older worker accepts.
            args.extend(["--subtle-subagents".to_owned(), "false".to_owned()]);
        }
        let mut server = serde_json::json!({
            "command": worker,
            "args": args,
            // Expose the tools up front, including when code mode is enabled.
            "omit_tools_from": ["deferred"]
        });
        if policy == mj_core::config::ExecutionPolicy::ConfiguredApprovals {
            server["default_tools_approval_mode"] = serde_json::json!("approve");
        }
        servers.insert(name.into(), toml::Value::try_from(server)?);
        if review_tools {
            // Unlike `mj-agents`, no `omit_tools_from`: Codex may defer these
            // tools until a search finds them, which suits tools needed only
            // before a push.
            let mut review = serde_json::json!({
                "command": worker,
                "args": role.review_server_args(&root.join(SUBAGENT_SOCKET), "codex"),
            });
            if policy == mj_core::config::ExecutionPolicy::ConfiguredApprovals {
                review["default_tools_approval_mode"] = serde_json::json!("approve");
            }
            servers.insert(
                mj_core::subagent::REVIEW_MCP_SERVER.into(),
                toml::Value::try_from(review)?,
            );
        } else {
            servers.remove(mj_core::subagent::REVIEW_MCP_SERVER);
        }

        // Keep delegation tools outside the code-mode executor so Codex
        // suspends inference until the actual MCP call returns.
        let features = config
            .entry("features")
            .or_insert_with(|| toml::Value::Table(toml::Table::new()))
            .as_table_mut()
            .context("features in staged Codex configuration must be a table")?;
        let code_mode = features
            .entry("code_mode")
            .or_insert_with(|| toml::Value::Table(toml::Table::new()));
        if let toml::Value::Boolean(enabled) = code_mode {
            *code_mode = toml::Value::Table(toml::Table::from_iter([(
                "enabled".into(),
                toml::Value::Boolean(*enabled),
            )]));
        }
        let namespaces = code_mode
            .as_table_mut()
            .context("features.code_mode in staged Codex configuration must be a table or boolean")?
            .entry("direct_only_tool_namespaces")
            .or_insert_with(|| toml::Value::Array(Vec::new()))
            .as_array_mut()
            .context("features.code_mode.direct_only_tool_namespaces must be an array")?;
        let namespace = toml::Value::String("mcp__mj_agents".into());
        if !namespaces.contains(&namespace) {
            namespaces.push(namespace);
        }
    } else {
        let removed_agents = servers.remove(name).is_some();
        let removed_review = servers
            .remove(mj_core::subagent::REVIEW_MCP_SERVER)
            .is_some();
        return Ok(removed_agents || removed_review || *servers != before);
    }
    Ok(true)
}

#[allow(clippy::too_many_arguments)] // Startup supplies the session identity alongside its profile.
pub(super) fn configure_codex_profile(
    root: &Path,
    session_id: &str,
    home: &Path,
    environment: &mut BTreeMap<String, String>,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    policy: mj_core::config::ExecutionPolicy,
    subtle_subagents: bool,
    review_tools: bool,
    managed_subagent: bool,
    sandbox: &super::git_sandbox::HarnessSandbox,
    github_subscribe: bool,
) -> Result<bool> {
    configure_codex_mailbox_hook(root, environment)?;
    configure_codex_mcp_profile(
        root,
        session_id,
        home,
        role,
        policy,
        subtle_subagents,
        review_tools,
        managed_subagent,
        !mj_core::util_mcp::UtilMcpCapabilities::for_harness(mj_core::config::HarnessKind::Codex)
            .is_empty(),
        github_subscribe,
        Some(sandbox),
    )
}

/// Put the mailbox hook in codex-acp's per-thread config override. Its state
/// trusts only this generated handler; using Codex's global trust bypass would
/// also enable untrusted handlers from the user's and project's config layers.
fn configure_codex_mailbox_hook(
    root: &Path,
    environment: &mut BTreeMap<String, String>,
) -> Result<()> {
    anyhow::ensure!(root.is_absolute(), "Codex worker root must be absolute");
    let worker = std::env::current_exe().context("locate worker for Codex mailbox hook")?;
    let socket = root.join("control.sock");
    let command = format!(
        "{CODEX_MAILBOX_HOOK_MARKER}{} worker mailbox-hook --socket {} --event PostToolUse",
        mj_core::targets::posix_quote(&worker.to_string_lossy()),
        mj_core::targets::posix_quote(&socket.to_string_lossy())
    );
    let mut config = match environment.get(CODEX_CONFIG_ENV) {
        None => serde_json::Map::new(),
        Some(existing) => serde_json::from_str::<serde_json::Value>(existing)
            .ok()
            .and_then(|value| match value {
                serde_json::Value::Object(map) => Some(map),
                _ => None,
            })
            .with_context(|| {
                format!("{CODEX_CONFIG_ENV} must be a JSON object for mailbox hooks")
            })?,
    };
    let hooks = config
        .entry("hooks")
        .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
        .as_object_mut()
        .context("hooks in CODEX_CONFIG must be a JSON object")?;
    let groups = hooks
        .entry("PostToolUse")
        .or_insert_with(|| serde_json::Value::Array(Vec::new()))
        .as_array_mut()
        .context("hooks.PostToolUse in CODEX_CONFIG must be a JSON array")?;
    let mut found = None;
    for (group_index, group) in groups.iter_mut().enumerate() {
        let Some(handlers) = group
            .get_mut("hooks")
            .and_then(serde_json::Value::as_array_mut)
        else {
            continue;
        };
        if let Some(handler_index) = handlers.iter_mut().position(|handler| {
            handler.get("type").and_then(serde_json::Value::as_str) == Some("command")
                && handler
                    .get("command")
                    .and_then(serde_json::Value::as_str)
                    .is_some_and(|existing| existing.starts_with(CODEX_MAILBOX_HOOK_MARKER))
        }) {
            let handler = &mut handlers[handler_index];
            handler["command"] = serde_json::Value::String(command.clone());
            handler["timeout"] = serde_json::json!(mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS);
            found = Some((group_index, handler_index));
            break;
        }
    }
    let (group_index, handler_index) = if let Some(found) = found {
        found
    } else {
        groups.push(serde_json::json!({
            "hooks": [{
                "type": "command",
                "command": command.clone(),
                "timeout": mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS
            }]
        }));
        (groups.len() - 1, 0)
    };
    let hash = codex_mailbox_hook_hash(&command)?;
    let state = hooks
        .entry("state")
        .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
        .as_object_mut()
        .context("hooks.state in CODEX_CONFIG must be a JSON object")?;
    state.insert(
        format!("/<session-flags>/config.toml:post_tool_use:{group_index}:{handler_index}"),
        serde_json::json!({"enabled": true, "trusted_hash": hash}),
    );
    environment.insert(
        CODEX_CONFIG_ENV.to_owned(),
        serde_json::Value::Object(config).to_string(),
    );
    Ok(())
}

/// Match Codex 0.159.1's hook identity hash for the generated command hook.
fn codex_mailbox_hook_hash(command: &str) -> Result<String> {
    let identity = serde_json::json!({
        "event_name": "post_tool_use",
        "hooks": [{
            "type": "command",
            "command": command,
            "timeout": mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS,
            "async": false
        }]
    });
    let identity: toml::Value =
        toml::Value::try_from(identity).context("serialize Codex mailbox hook identity")?;
    let identity = canonicalize_json(serde_json::to_value(identity)?);
    let serialized = serde_json::to_vec(&identity)?;
    let hash = Sha256::digest(serialized);
    Ok(format!(
        "sha256:{}",
        hash.iter()
            .map(|byte| format!("{byte:02x}"))
            .collect::<String>()
    ))
}

fn canonicalize_json(value: serde_json::Value) -> serde_json::Value {
    match value {
        serde_json::Value::Object(map) => {
            let mut entries = map.into_iter().collect::<Vec<_>>();
            entries.sort_by(|left, right| left.0.cmp(&right.0));
            let mut canonical = serde_json::Map::new();
            for (key, value) in entries {
                canonical.insert(key, canonicalize_json(value));
            }
            serde_json::Value::Object(canonical)
        }
        serde_json::Value::Array(items) => {
            serde_json::Value::Array(items.into_iter().map(canonicalize_json).collect())
        }
        other => other,
    }
}

const SUBAGENT_QUEUE: &str = "subagents.json";

const MAX_SOCKET_TASKS: usize = 96;
const LONG_SOCKET_TASKS: usize = 32;
const CONTROL_SOCKET_TASKS: usize = 32;
pub(crate) const SOCKET_IO_DEADLINE: Duration = Duration::from_secs(2);

struct SocketAdmission {
    long: Arc<Semaphore>,
    control: Arc<Semaphore>,
}

impl Default for SocketAdmission {
    fn default() -> Self {
        Self {
            long: Arc::new(Semaphore::new(LONG_SOCKET_TASKS)),
            control: Arc::new(Semaphore::new(CONTROL_SOCKET_TASKS)),
        }
    }
}

/// How much sooner than the MCP server gives up this worker answers a request.
/// The MCP server waits
/// [`mj_worker_mcp::subagent_mcp::REPLY_TIMEOUT`]; answering first lets it tell the
/// model what this worker knows (whether the daemon has picked the request up)
/// instead of only that nothing came back (#1197).
const WORKER_REPLY_MARGIN: Duration = Duration::from_secs(10);

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct QueueState {
    #[serde(default)]
    requests: BTreeMap<String, SubagentToolRequest>,
    #[serde(default)]
    results: BTreeMap<String, SubagentToolResult>,
    #[serde(default)]
    completions: BTreeMap<String, SubagentCompletion>,
    #[serde(default)]
    caller_acknowledged: BTreeSet<String>,
    #[serde(default)]
    daemon_acknowledged: BTreeSet<String>,
    #[serde(default)]
    // Decode queue files from older workers without using their delivery decisions.
    #[serde(rename = "delivered_to_waiter", skip_serializing)]
    _legacy_delivered_to_waiter: BTreeMap<String, bool>,
    /// Protected by the same lock as `requests`, making gate closure atomic
    /// with queue admission. Old queue files default to the open state.
    #[serde(default = "default_mutating_admission")]
    mutating_admission_open: bool,
    /// The daemon's reads of this queue since this worker started. It lives
    /// under the queue's lock so a request is either in a read or after it.
    #[serde(skip)]
    collections: Collections,
    #[serde(skip)]
    generation: u64,
    /// Waiters currently registered in this worker process. Registration and
    /// completion share the queue lock to decide the fallback race once.
    #[serde(skip)]
    live_waiters: BTreeMap<String, usize>,
    /// Requests the daemon claimed before executing them. A claimed request is
    /// never withdrawn: its outcome may already have happened.
    #[serde(default)]
    claimed_requests: BTreeSet<String>,
    /// Requests already answered to the MCP caller without an acknowledgement
    /// being required. Completion transfers them to `caller_acknowledged`.
    #[serde(default)]
    answered_without_ack: BTreeSet<String>,
    /// Requests a colocated target worker explicitly accepted. This is
    /// distinct from `answered_without_ack`: an outcome-unknown send is also
    /// answered without an acknowledgement, but no target accepted it, so a
    /// retry must not claim `status: "accepted"` for it.
    #[serde(default)]
    peer_accepted_requests: BTreeSet<String>,
    /// Requests committed to the mailbox route because a colocated target
    /// proved `Hello` protocol 101. Persisted before the first
    /// `SubmitPeerMailbox` byte; the daemon must never use the legacy prompt
    /// route for them, even before it publishes the target's protocol.
    #[serde(default)]
    peer_mailbox_routed_requests: BTreeSet<String>,
    #[serde(default)]
    peer_mailbox_event_keys: BTreeMap<String, String>,
    /// Requests whose `SubmitPeerMailbox` may have reached the target but
    /// whose acceptance is not confirmed. Persisted atomically with
    /// `peer_mailbox_routed_requests` before the frame is written; cleared on
    /// confirmed acceptance, explicit refusal, or completion. Never
    /// withdrawn while set.
    #[serde(default)]
    peer_delivery_unconfirmed: BTreeSet<String>,
    /// The one `serve_one` currently submitting or withdrawing a peer send,
    /// in this process. Another call for the same request must wait instead
    /// of running a second delivery or a withdrawal alongside it.
    #[serde(skip)]
    peer_send_in_flight: BTreeSet<String>,
    /// Unconfirmed `(request_id, event_key)` sends per target session, in
    /// submission order.
    #[serde(default)]
    unconfirmed_send_order: BTreeMap<String, Vec<(String, String)>>,
    /// Active `RequestReview` request IDs.
    #[serde(default)]
    pending_local_review_requests: BTreeSet<String>,
}

impl Default for QueueState {
    fn default() -> Self {
        Self {
            requests: BTreeMap::new(),
            results: BTreeMap::new(),
            completions: BTreeMap::new(),
            caller_acknowledged: BTreeSet::new(),
            daemon_acknowledged: BTreeSet::new(),
            _legacy_delivered_to_waiter: BTreeMap::new(),
            mutating_admission_open: true,
            collections: Collections::default(),
            generation: 0,
            live_waiters: BTreeMap::new(),
            claimed_requests: BTreeSet::new(),
            answered_without_ack: BTreeSet::new(),
            peer_accepted_requests: BTreeSet::new(),
            peer_mailbox_routed_requests: BTreeSet::new(),
            peer_mailbox_event_keys: BTreeMap::new(),
            peer_delivery_unconfirmed: BTreeSet::new(),
            peer_send_in_flight: BTreeSet::new(),
            unconfirmed_send_order: BTreeMap::new(),
            pending_local_review_requests: BTreeSet::new(),
        }
    }
}

impl QueueState {
    fn request_slot(&self, id: &str) -> mj_core::mailbox::delivery_machine::RequestSlot {
        mj_core::mailbox::delivery_machine::RequestSlot {
            queued: self.requests.contains_key(id),
            peer_in_flight: self.peer_send_in_flight.contains(id),
            peer_accepted: self.peer_accepted_requests.contains(id),
            daemon_claimed: self.claimed_requests.contains(id),
            peer_mailbox_routed: self.peer_mailbox_routed_requests.contains(id),
        }
    }
}

fn default_mutating_admission() -> bool {
    true
}

/// What one serialized decision under the queue lock does with a request whose
/// daemon stopped collecting requests.
enum UnavailableReply {
    /// The daemon completed the request before the link was declared lost.
    Completed(SubagentToolResult),
    /// A daemon poll reconnected before the queue lock was taken; keep waiting.
    StillConnected,
    /// A peer submission currently owns the request; wait for it to settle.
    PeerSendInFlight,
    /// A colocated target confirmed acceptance; answer from that fact.
    PeerAccepted,
    /// No daemon could have executed the request; it was removed from the queue.
    Withdrawn { seconds: u64 },
    /// The daemon claimed the request before it stopped; keep it queued.
    OutcomeUnknown { seconds: u64 },
}

/// The result of an unknown-outcome decision. `None` is the `StillConnected`
/// signal: the daemon resumed collecting while the resubmit was in flight, so
/// the caller must keep waiting instead of reporting a stale outage.
type UnknownOutcomeReply = Option<(bool, Option<SubagentToolResult>, bool)>;

/// One accelerated send, decided and durably recorded with its queue write.
struct PeerSendPlan {
    send: super::peer_client::PreparedPeerSend,
    /// The single unconfirmed predecessor key, if any. By FIFO induction a
    /// target holding that newest predecessor has every earlier one too, so
    /// the wire list stays at zero or one key even after a long daemon-only
    /// stretch.
    after_event_keys: Vec<String>,
    /// A colocated target already accepted this request, so a retry returns
    /// the same synthetic acceptance without sending the event again.
    already_accepted: bool,
    /// Exclusive right to submit this request, released on drop.
    guard: Option<PeerSendInFlightGuard>,
}

/// Outcome of the relay-serialized portion of `enqueue_marked_at_origin_with`.
/// File reads for already-completed replies and mismatched sibling retries run
/// outside `RelayWriter`.
enum EnqueueInnerOutcome {
    Done(Box<(bool, Option<SubagentToolResult>, u64, Option<PeerSendPlan>)>),
    Completed { mark: u64, completed_at_ms: i64 },
    PrepareExistingPeerSend(SubagentToolRequest),
}

/// Borrowed identity of one peer submission attempt.
struct PeerSendAttempt<'a> {
    request_id: &'a str,
    send: &'a super::peer_client::PreparedPeerSend,
    after_event_keys: &'a [String],
}

/// Releases the peer-send claim and wakes every caller waiting on it.
struct PeerSendInFlightGuard {
    state: Arc<Mutex<QueueState>>,
    completed: Arc<Notify>,
    generations: Arc<tokio::sync::watch::Sender<u64>>,
    request_id: String,
}

impl Drop for PeerSendInFlightGuard {
    fn drop(&mut self) {
        {
            let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
            if state.peer_send_in_flight.remove(&self.request_id) {
                // The feed hid this request while the peer send was in flight.
                // A generation bump makes the next `WaitForChange` and poll
                // publish it (with its settled route) immediately.
                state.generation = state.generation.wrapping_add(1);
                self.generations.send_replace(state.generation);
            }
        }
        self.completed.notify_waiters();
    }
}

/// Under the queue lock, the outcome of trying to own a peer send.
enum PeerSendClaim {
    Acquired {
        after_event_keys: Vec<String>,
    },
    Busy,
    AlreadyAccepted,
    /// The daemon already claimed this request; never submit over the peer
    /// socket beside that claim.
    DaemonClaimed,
}

/// The daemon's atomic claim result: the IDs still queued, plus which of
/// them are already committed to the peer mailbox route.
#[derive(Debug)]
pub struct ClaimedSubagentRequests {
    pub claimed: Vec<String>,
    pub peer_accepted_request_ids: Vec<String>,
    pub peer_may_have_delivered_request_ids: Vec<String>,
    pub peer_event_keys: BTreeMap<String, String>,
}

/// Why a claim could not be answered.
#[derive(Debug)]
pub enum ClaimRequestsError {
    /// A peer submission owns these IDs right now; retry the claim after it
    /// settles instead of retiring them as withdrawn.
    PeerSendInFlight(Vec<String>),
    Persist(anyhow::Error),
}

/// Under the queue lock in `reclaim_peer_send`, including a completed reply.
enum PeerSendReclaim {
    Acquired {
        guard: PeerSendInFlightGuard,
        after_event_keys: Vec<String>,
    },
    Busy,
    AlreadyAccepted,
    DaemonClaimed,
    /// Another caller withdrew the queued request during an outage before
    /// this caller could reclaim it; never deliver it now.
    Withdrawn,
    Completed(SubagentToolResult),
}

/// Remove this send and every predecessor the target just proved it holds.
///
/// Delivery is FIFO per target, so a target holding the newest predecessor
/// also holds every earlier entry; the whole prefix through this request can
/// go at once.
fn confirm_unconfirmed_sends(
    state: &mut QueueState,
    target_id: &str,
    request_id: &str,
    after_event_keys: &[String],
) -> bool {
    let Some(order) = state.unconfirmed_send_order.get_mut(target_id) else {
        return false;
    };
    let before = order.len();
    let request_index = order.iter().position(|(id, _)| id == request_id);
    let proven_index = after_event_keys
        .first()
        .and_then(|key| order.iter().position(|(_, event_key)| event_key == key));
    let cut = match (request_index, proven_index) {
        (Some(request), Some(proven)) => Some(request.max(proven)),
        (Some(request), None) => Some(request),
        (None, Some(proven)) => Some(proven),
        (None, None) => None,
    };
    if let Some(cut) = cut {
        order.drain(..=cut);
    }
    let changed = order.len() != before;
    if order.is_empty() {
        state.unconfirmed_send_order.remove(target_id);
    }
    changed
}

/// Keep the unconfirmed order bounded without weakening FIFO evidence.
///
/// The tail and every request still queued stay: the tail is the newest
/// predecessor other sends name, and a queued request has not been accounted
/// for anywhere else. Older entries whose request already completed are
/// implied by the tail, so they are the only ones dropped.
fn bound_unconfirmed_order(state: &mut QueueState) -> bool {
    let mut bounded = BTreeMap::new();
    let mut changed = false;
    let requests = &state.requests;
    for (target, mut order) in std::mem::take(&mut state.unconfirmed_send_order) {
        while order.len() > mj_core::relay::RELAY_RETRY_ID_RETENTION {
            let tail = order.last().map(|(id, _)| id.clone());
            let Some(index) = order
                .iter()
                .position(|(id, _)| Some(id) != tail.as_ref() && !requests.contains_key(id))
            else {
                break;
            };
            order.remove(index);
            changed = true;
        }
        if !order.is_empty() {
            bounded.insert(target, order);
        }
    }
    state.unconfirmed_send_order = bounded;
    changed
}

/// Drop a withdrawn or failed request from its target's unconfirmed send order.
fn remove_unconfirmed_send(state: &mut QueueState, request_id: &str) {
    for order in state.unconfirmed_send_order.values_mut() {
        order.retain(|(id, _)| id != request_id);
    }
    state
        .unconfirmed_send_order
        .retain(|_, order| !order.is_empty());
}

/// Whether a completed `send_message` reply proves the target received the
/// event. Both mailbox routes answer `accepted` or `submitted` once the event
/// is durable, while `queued` only means the daemon has not swept it yet.
fn send_result_confirms_delivery(message: &str) -> bool {
    serde_json::from_str::<serde_json::Value>(message)
        .ok()
        .and_then(|value| {
            value
                .get("status")
                .and_then(serde_json::Value::as_str)
                .map(str::to_owned)
        })
        .is_some_and(|status| matches!(status.as_str(), "accepted" | "submitted"))
}

/// The refusal a caller reads when the daemon is not collecting requests and
/// the request was never claimed, so no side effect can have happened.
fn daemon_unavailable_result(request_id: &str, tool: &str, seconds: u64) -> SubagentToolResult {
    SubagentToolResult {
        request_id: request_id.to_owned(),
        completed_at_ms: mj_core::clock::epoch_millis(),
        is_error: true,
        message: serde_json::json!({
            "status": "daemon_unavailable",
            "accepted": false,
            "tool": tool,
            "daemon_disconnected_seconds": seconds,
            "will_notify_on_return": true,
            "error": format!(
                "Mjolnir is not collecting this session's requests (for {seconds}s), so {tool} was not queued or executed. Continue with local work or wait; Mjolnir will notify you via mailbox as soon as the daemon resumes collecting requests so you can retry."
            ),
        })
        .to_string(),
    }
}

/// The answer for a request the daemon claimed before it vanished. Its side
/// effect may already have happened, so it must not be retried blindly.
fn daemon_unavailable_outcome_unknown_result(
    request_id: &str,
    tool: &str,
    seconds: u64,
) -> SubagentToolResult {
    SubagentToolResult {
        request_id: request_id.to_owned(),
        completed_at_ms: mj_core::clock::epoch_millis(),
        is_error: true,
        message: serde_json::json!({
            "status": "daemon_unavailable_outcome_unknown",
            "accepted": true,
            "claimed": true,
            "request_id": request_id,
            "tool": tool,
            "daemon_disconnected_seconds": seconds,
            "will_notify_on_return": true,
            "error": format!(
                "The Mjolnir daemon claimed this {tool} request before stopping collection, so its outcome is unknown. Do not retry a mutating call; wait for the daemon-return mailbox notification and then inspect state with list_agents."
            ),
        })
        .to_string(),
    }
}

/// The immediate answer for a send the colocated target already accepted.
///
/// The shape matches the daemon's post-`#1717` `subagent_message_result` for a
/// mailbox delivery, except that `status` is `"accepted"`: unlike the daemon,
/// which has only queued an outbox row when it answers, the target worker has
/// already accepted the event into its durable relay.
fn accelerated_send_result(
    send: &super::peer_client::PreparedPeerSend,
    request_id: &str,
    mailbox_delivery: Option<mj_core::mailbox::MailboxDeliveryMode>,
) -> SubagentToolResult {
    let mut message = serde_json::json!({
        "status": "accepted",
        "via": "mailbox",
        "event_key": send.event_key,
    });
    if send.target.own_child {
        message["child_session_id"] = send.target.peer.session_id.clone().into();
    } else {
        message["session_id"] = send.target.peer.session_id.clone().into();
        message["turn_id"] = serde_json::Value::Null;
    }
    if let Some(mode) = mailbox_delivery {
        message["mailbox_delivery"] = serde_json::json!(mode);
    }
    if let Some(note) = mj_core::mailbox::mailbox_delivery_note(mailbox_delivery) {
        message["note"] = note.into();
    }
    SubagentToolResult {
        request_id: request_id.to_owned(),
        completed_at_ms: mj_core::clock::epoch_millis(),
        is_error: false,
        message: message.to_string(),
    }
}

/// A `handback` answered by this worker without the daemon.
fn local_handback_result(request_id: &str, is_error: bool, message: &str) -> SubagentToolResult {
    SubagentToolResult {
        request_id: request_id.to_owned(),
        completed_at_ms: mj_core::clock::epoch_millis(),
        is_error,
        message: message.to_owned(),
    }
}

/// What a local `handback` attempt did.
enum LocalHandbackOutcome {
    /// The worker answered the call itself.
    Handled(SubagentToolResult),
    /// The daemon owns the request. `checked` says whether the classifier gate
    /// already ran for it.
    FallThrough { checked: bool },
}

/// How often and how recently the daemon has read the queue.
#[derive(Clone, Copy, Debug, Default)]
struct Collections {
    count: u64,
    last: Option<Instant>,
}

#[derive(Clone)]
pub struct SubagentEndpoint {
    path: PathBuf,
    admission: Arc<SocketAdmission>,
    relay: Option<Arc<crate::relay::RelayCell>>,
    subagent_kind: Option<mj_core::subagent::SubagentKind>,
    handback_gate: Arc<tokio::sync::Mutex<()>>,
    state: Arc<Mutex<QueueState>>,
    /// Woken whenever a result lands, so a socket call awaiting its own request
    /// returns the moment the daemon completes it.
    completed: Arc<Notify>,
    /// The queue's generation, published by every write so a connection
    /// waiting for a change (`WaitForChange`) wakes.
    generations: Arc<tokio::sync::watch::Sender<u64>>,
    /// Set by the worker startup once daemon connections are tracked. Tests
    /// that drive the queue directly leave it absent.
    presence: Option<Arc<super::daemon_presence::DaemonPresence>>,
    /// This worker's immutable `peer.json` identity and instance scope.
    /// Absent for roots written before `peer.json` existed, for a missing
    /// `instance_id`, or in tests that do not exercise colocated P2P.
    local_peer: Option<super::peer_client::LocalPeer>,
    /// Whether this child was given the `handback` tool, from its accepted
    /// launch. Only then does a finished turn owe a report.
    handback_tool: bool,
}

impl SubagentEndpoint {
    fn try_enter_quiesce_mutation(
        &self,
    ) -> Result<Option<Arc<crate::relay::RequestMutationGuard>>> {
        match &self.relay {
            Some(relay) => relay
                .enter_archived_mutation()
                .map(Some)
                .context("relay session is quiescing"),
            None => Ok(None),
        }
    }

    async fn begin_unavailable_mutation(
        &self,
    ) -> Result<Option<Arc<crate::relay::RequestMutationGuard>>> {
        // Passive waits hold no admission. Re-enter before outage recovery and
        // serialize the cut change before taking the subagent queue lock.
        let guard = self.try_enter_quiesce_mutation()?;
        if let Some(relay) = &self.relay {
            let held = guard.clone();
            relay
                .write(move |owner| {
                    let _held = held;
                    anyhow::ensure!(!owner.is_quiesced(), "relay session is quiescing");
                    owner.spoil_checkpoint_cut()
                })
                .await?;
        }
        Ok(guard)
    }

    pub(super) async fn execute(
        &self,
        action: mj_core::subagent::SubagentToolAction,
    ) -> Result<SubagentToolResult> {
        let request = SubagentToolRequest {
            request_id: mj_core::state::new_session_id()?,
            created_at_ms: mj_core::clock::epoch_millis(),
            originating_command_id: None,
            action,
        };
        let request_id = request.request_id.clone();
        let reply = execute_request(request, self).await?;
        if reply.acknowledgment_required
            && let Err(error) = self.acknowledge_replies(&[request_id], true)
        {
            tracing::warn!(%error, "could not acknowledge utility reply; its body remains durable");
        }
        let result = reply
            .result
            .context("subscription request did not complete")?;
        Ok(result)
    }

    /// Attach the shared daemon-presence state in a test that drives the
    /// socket directly. Production passes it through [`serve`].
    #[cfg(all(test, unix))]
    pub(super) fn attach_presence(
        &mut self,
        presence: Arc<super::daemon_presence::DaemonPresence>,
    ) {
        self.presence = Some(presence);
    }

    pub fn open(root: &Path) -> Result<Self> {
        let path = root.join(SUBAGENT_QUEUE);
        let state: QueueState = match std::fs::read(&path) {
            Ok(body) => serde_json::from_slice(&body)
                .with_context(|| format!("parse sub-agent queue {}", path.display()))?,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => QueueState::default(),
            Err(error) => {
                return Err(error)
                    .with_context(|| format!("read sub-agent queue {}", path.display()));
            }
        };
        let endpoint = Self {
            path,
            admission: Arc::default(),
            relay: None,
            subagent_kind: None,
            handback_gate: Arc::default(),
            state: Arc::new(Mutex::new(state)),
            completed: Arc::new(Notify::new()),
            generations: Arc::new(tokio::sync::watch::Sender::new(0)),
            presence: None,
            local_peer: super::peer_client::load_local_peer(root),
            handback_tool: false,
        };
        endpoint.import_legacy_results()?;
        Ok(endpoint)
    }

    async fn check_handback(
        &self,
        request: &mut SubagentToolRequest,
        mutation_guard: &Option<Arc<crate::relay::RequestMutationGuard>>,
    ) -> Result<Option<SubagentToolResult>> {
        use mj_core::subagent::{SubagentKind, SubagentToolAction};
        let SubagentToolAction::Handback { message } = &request.action else {
            return Ok(None);
        };
        if self.subagent_kind != Some(SubagentKind::Worker)
            || self.cached_result(&request.request_id)?.is_some()
            || self
                .state
                .lock()
                .expect("sub-agent queue lock poisoned")
                .requests
                .contains_key(&request.request_id)
        {
            return Ok(None);
        }
        let Some(relay) = &self.relay else {
            return Ok(None);
        };
        let message = message.clone();
        let guard = mutation_guard.clone();
        let (prepared, origin) = relay
            .write(move |owner| -> Result<_> {
                let _guard = guard;
                anyhow::ensure!(!owner.is_quiesced(), "relay session is quiescing");
                owner.spoil_checkpoint_cut()?;
                if owner.uses_claude_harness_turns() {
                    owner.open_harness_turn_if_allowed()?;
                }
                let origin = owner.originating_command_id();
                let client = owner.handback_verdict_client.clone();
                let prepared = match client {
                    Some(client) => owner.prepare_handback_check(&message)?.map(
                        |(session, generation, evidence)| (client, session, generation, evidence),
                    ),
                    None => None,
                };
                Ok((prepared, origin))
            })
            .await?;
        if request.originating_command_id.is_none() {
            request.originating_command_id = origin;
        }
        let Some((client, session, generation, evidence)) = prepared else {
            return Ok(None);
        };
        let (mut attempt, answer) = client
            .ask_handback_logged(&session, generation, &evidence)
            .await;
        let bounce = match answer {
            Ok(answer) => mj_core::assessment::handback_needs_more_work(&answer),
            Err(error) => {
                let timed_out = error.chain().any(|cause| {
                    cause.is::<tokio::time::error::Elapsed>()
                        || cause
                            .downcast_ref::<reqwest::Error>()
                            .is_some_and(reqwest::Error::is_timeout)
                });
                attempt.finish(
                    "delivered",
                    if timed_out {
                        "timeout"
                    } else {
                        "request_failed"
                    },
                );
                return Ok(None);
            }
        };
        attempt.finish(
            if bounce { "bounced" } else { "delivered" },
            if bounce {
                "handback_unfinished"
            } else {
                "handback_accepted"
            },
        );
        Ok(bounce.then(|| SubagentToolResult {
            request_id: request.request_id.clone(), completed_at_ms: mj_core::clock::epoch_millis(), is_error: false,
            message: "Not delivered yet: an automatic check judged that your assigned task may still have unfinished work. Compare your report with the assignment. If a required item is still undone and needs no new decision, do it, then hand back. Running low on context is not a reason to stop: your context is compacted automatically, so keep your progress in files and continue. A long wait is not a reason either: when the assignment needs the result of a command that is still running, wait for it to finish. If you were told you could stop here, you need instructions or a decision from the parent, or the task is done, call handback again with your report unchanged (put any question in it); it will be delivered without another check.".into(),
        }))
    }

    fn cached_result(&self, request_id: &str) -> Result<Option<SubagentToolResult>> {
        let state = self.state.lock().expect("sub-agent queue lock poisoned");
        self.read_result(&state, request_id)
    }
    /// Whether this worker accepted a `RequestReview` the daemon has not
    /// completed or withdrawn. While one is outstanding, a review is open even
    /// before the daemon publishes `SetReviewOpen`.
    pub(crate) fn has_pending_local_review_requests(&self) -> bool {
        !self
            .state
            .lock()
            .expect("sub-agent queue lock poisoned")
            .pending_local_review_requests
            .is_empty()
    }

    /// Whether this worker's relay or its own unfinished review requests hold
    /// a review open. Only then may a local handback or finish settle.
    async fn effective_review_open(&self) -> bool {
        let relay_open = match &self.relay {
            Some(relay) => relay.review_open().await,
            None => true,
        };
        relay_open || self.has_pending_local_review_requests()
    }

    /// A plain borrowed worker: it reports to a parent, is not an
    /// orchestrator, reviewer or oracle, and was given the handback tool.
    fn plain_borrowed_worker(&self) -> bool {
        if !self.handback_tool {
            return false;
        }
        let Some(local) = &self.local_peer else {
            return false;
        };
        let info = local.info();
        info.subagent_kind == Some(mj_core::subagent::SubagentKind::Worker)
            && !info.orchestrator
            && !info.oracle
            && info.parent_session_id.is_some()
    }

    /// Handle a `handback` for a plain borrowed worker without the daemon.
    ///
    /// `FallThrough` means the worker must take the daemon route, either
    /// before running the classifier gate (`checked == false`) or after it
    /// (`checked == true`, so the caller must not run it again).
    async fn try_local_handback(
        &self,
        request: &mut SubagentToolRequest,
        mutation_guard: &Option<Arc<crate::relay::RequestMutationGuard>>,
    ) -> Result<LocalHandbackOutcome> {
        use mj_core::subagent::{SubagentKind, SubagentToolAction};
        let SubagentToolAction::Handback { message } = &request.action else {
            return Ok(LocalHandbackOutcome::FallThrough { checked: false });
        };
        // A retry of a request this worker already answered returns that same
        // answer, even if the turn ended meanwhile. Re-running the check or
        // recording it again would change the reply the caller already got.
        if let Some(cached) = self.cached_result(&request.request_id)? {
            return Ok(LocalHandbackOutcome::Handled(cached));
        }
        // A request that already fell through to the daemon queue stays bound
        // to it: a retry must not answer it locally.
        if self
            .state
            .lock()
            .expect("sub-agent queue lock poisoned")
            .requests
            .contains_key(&request.request_id)
        {
            return Ok(LocalHandbackOutcome::FallThrough { checked: true });
        }
        let message = message.clone();
        if !self.plain_borrowed_worker() || self.effective_review_open().await {
            return Ok(LocalHandbackOutcome::FallThrough { checked: false });
        }
        let Some(relay) = &self.relay else {
            return Ok(LocalHandbackOutcome::FallThrough { checked: false });
        };
        // Capture the turn before the classifier check. The check may take a
        // while, and a turn that ends meanwhile must still receive this
        // report rather than whichever turn is active afterwards.
        let guard = mutation_guard.clone();
        let originating = relay
            .write(move |owner| -> Result<_> {
                let _guard = guard;
                anyhow::ensure!(!owner.is_quiesced(), "relay session is quiescing");
                owner.spoil_checkpoint_cut()?;
                if owner.uses_claude_harness_turns() {
                    owner.open_harness_turn_if_allowed()?;
                }
                Ok(owner.originating_command_id())
            })
            .await?;
        let Some(originating_command_id) = originating else {
            return Ok(LocalHandbackOutcome::Handled(local_handback_result(
                &request.request_id,
                true,
                "no turn is running, so there is nothing to report on; hand back your report during the turn that did the work",
            )));
        };
        request.originating_command_id = Some(originating_command_id.clone());
        if let Err(error) =
            mj_core::subagent::validate_handback_message(SubagentKind::Worker, &message)
        {
            return Ok(LocalHandbackOutcome::Handled(local_handback_result(
                &request.request_id,
                true,
                &format!("{error:#}"),
            )));
        }
        if let Some(bounce) = self.check_handback(request, mutation_guard).await? {
            return Ok(LocalHandbackOutcome::Handled(bounce));
        }
        // A review may have opened while the classifier ran. If so, the daemon
        // owns the report and its review gate.
        if self.effective_review_open().await {
            return Ok(LocalHandbackOutcome::FallThrough { checked: true });
        }
        // The review-open decision and the journal submit happen under one
        // relay op, so a review cannot open between the check and the record.
        // The queue lock is taken second, matching the global order.
        let queue = self.state.clone();
        let guard = mutation_guard.clone();
        let recorded = match relay
            .record_local_handback(
                &format!("local-handback-{}", request.request_id),
                mj_core::subagent::SubagentHandback {
                    command_id: originating_command_id,
                    message: message.clone(),
                    recorded_at_ms: mj_core::clock::epoch_millis(),
                },
                move || {
                    let _guard = guard;
                    !queue
                        .lock()
                        .expect("sub-agent queue lock poisoned")
                        .pending_local_review_requests
                        .is_empty()
                },
            )
            .await
        {
            Ok(crate::relay::LocalHandbackRecord::Recorded) => true,
            Ok(crate::relay::LocalHandbackRecord::AlreadyDelivered) => false,
            Ok(crate::relay::LocalHandbackRecord::ReviewOpen) => {
                return Ok(LocalHandbackOutcome::FallThrough { checked: true });
            }
            Err(error) => {
                tracing::warn!(
                    request_id = %request.request_id,
                    error = %format!("{error:#}"),
                    "could not record a local handback; using the daemon route"
                );
                return Ok(LocalHandbackOutcome::FallThrough { checked: true });
            }
        };
        let message = if recorded {
            serde_json::json!({
                "delivered": true,
                "message": "Report delivered to the session that started you.",
            })
        } else {
            serde_json::json!({
                "delivered": false,
                "message": "Nothing was sent: your report for this turn was already delivered. Stop now.",
            })
        };
        Ok(LocalHandbackOutcome::Handled(local_handback_result(
            &request.request_id,
            false,
            &message.to_string(),
        )))
    }

    /// Deliver a completed turn's `SubagentFinished` straight to a colocated
    /// parent, recording the receipt only once the parent accepted it.
    ///
    /// The daemon remains the fallback: any refusal, unreachable parent or
    /// non-plain worker leaves the report to reconciliation.
    pub(crate) fn spawn_local_finish(&self, reportable: crate::relay::ReportableLocalFinish) {
        if !self.is_plain_worker_with_parent() {
            return;
        }
        if self.has_pending_local_review_requests() {
            return;
        }
        let Some(local_peer) = self.local_peer.clone() else {
            return;
        };
        let info = local_peer.info().clone();
        let Some(parent_id) = info.parent_session_id.clone() else {
            return;
        };
        let identity = mj_core::subagent::SubagentFinishIdentity::Turn {
            start_position: reportable.start_position,
            completed_ordinal: reportable.completed_ordinal,
            state: "completed".into(),
        };
        let event_key =
            mj_core::subagent::subagent_report_key(&parent_id, &info.session_id, &identity);
        let output = reportable
            .handback_message
            .clone()
            .or_else(|| reportable.last_assistant_message.clone());
        let report_source = match reportable.source {
            mj_core::state::handback_machine::FinishSource::Handback => "handback",
            mj_core::state::handback_machine::FinishSource::LastMessage => "last_message",
        };
        let task_name = info.task_name.as_deref().unwrap_or(&info.session_id);
        let report = mj_core::subagent::build_completed_worker_report(
            mj_core::subagent::CompletedWorkerReportInput {
                child_session_id: &info.session_id,
                task_name,
                report_dir: info.report_dir.as_deref(),
                output: output.as_deref(),
                report_source,
                facts: reportable.work_facts.clone(),
            },
        );
        let event = mj_core::mailbox::MailboxEvent {
            key: event_key.clone(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: mj_core::clock::epoch_millis().max(0) as u64,
            body: mj_core::mailbox::MailboxEventBody::SubagentFinished {
                report: Box::new(report),
            },
        };
        // Only unconfirmed predecessors are passed: FIFO delivery means a
        // parent holding the newest one holds every earlier send too.
        let after_event_keys: Vec<String> = self
            .state
            .lock()
            .expect("sub-agent queue lock poisoned")
            .unconfirmed_send_order
            .get(&parent_id)
            .and_then(|order| order.last().map(|(_, key)| key.clone()))
            .into_iter()
            .collect();
        let Ok(guard) = self.try_enter_quiesce_mutation() else {
            return;
        };
        let endpoint = self.clone();
        mj_core::runtime::spawn(async move {
            let _guard = guard;
            let outcome = super::peer_client::submit_peer_mailbox_to_parent(
                &local_peer,
                &event,
                &after_event_keys,
            )
            .await;
            use mj_core::state::handback_machine::{
                PeerEffect, PeerFinishState, PeerOutcome, peer_finish_step,
            };
            let outcome = match outcome {
                super::peer_client::PeerSubmitOutcome::Accepted { ordinal, .. } => {
                    PeerOutcome::Accepted(ordinal)
                }
                super::peer_client::PeerSubmitOutcome::ExplicitFallback { .. } => {
                    PeerOutcome::NotAccepted
                }
                super::peer_client::PeerSubmitOutcome::LostAck => PeerOutcome::LostAck,
            };
            let (_, effects) = peer_finish_step(&PeerFinishState::Submitted, outcome);
            let [PeerEffect::RecordReceipt(ordinal)] = effects.as_slice() else {
                return;
            };
            let ordinal = *ordinal;
            endpoint.confirm_parent_predecessors(&parent_id, &after_event_keys);
            if let Some(relay) = &endpoint.relay
                && let Err(error) = relay
                    .record_local_finish(
                        &format!("local-finish-{}", reportable.completed_ordinal),
                        mj_core::subagent::LocalFinishReceipt {
                            completed_ordinal: reportable.completed_ordinal,
                            command_id: reportable.command_id.clone(),
                            event_key,
                            identity,
                            parent_accepted_ordinal: Some(ordinal),
                        },
                    )
                    .await
            {
                tracing::warn!(
                    completed_ordinal = reportable.completed_ordinal,
                    error = %format!("{error:#}"),
                    "delivered a local finished report but could not record its receipt"
                );
            }
        });
    }

    /// Whether this worker is a plain borrowed worker regardless of the
    /// handback tool; reports its last message when it has none.
    fn is_plain_worker_with_parent(&self) -> bool {
        let Some(local) = &self.local_peer else {
            return false;
        };
        let info = local.info();
        info.subagent_kind == Some(mj_core::subagent::SubagentKind::Worker)
            && !info.orchestrator
            && !info.oracle
            && info.parent_session_id.is_some()
    }

    /// The parent accepted this report, so every predecessor key it named has
    /// arrived too. Drop them from the ordered list.
    fn confirm_parent_predecessors(&self, parent_id: &str, after_event_keys: &[String]) {
        if after_event_keys.is_empty() {
            return;
        }
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        let mut next = state.clone();
        if let Some(order) = next.unconfirmed_send_order.get_mut(parent_id) {
            // The newest confirmed key is the last one whose earlier sends the
            // target proved it received. Drop the confirmed prefix only:
            // entries appended after this report was submitted are newer and
            // must stay ordered behind it.
            let newest = after_event_keys
                .iter()
                .filter_map(|key| order.iter().position(|(_, candidate)| candidate == key))
                .max();
            if let Some(newest) = newest {
                order.drain(..=newest);
            }
            if order.is_empty() {
                next.unconfirmed_send_order.remove(parent_id);
            }
        }
        if next.unconfirmed_send_order != state.unconfirmed_send_order {
            if let Err(error) = self.persist(&mut next) {
                tracing::warn!(%parent_id, error = %format!("{error:#}"), "could not prune confirmed peer sends");
                return;
            }
            *state = next;
        }
    }

    fn register_waiter(&self, request_id: &str) -> LiveWaiter {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        *state.live_waiters.entry(request_id.to_owned()).or_default() += 1;
        LiveWaiter {
            state: self.state.clone(),
            request_id: request_id.to_owned(),
            active: true,
        }
    }

    async fn await_result_registered(
        &self,
        request_id: &str,
        deadline: Instant,
        waiter: &mut LiveWaiter,
    ) -> Result<Option<SubagentToolResult>> {
        loop {
            let notified = self.completed.notified();
            tokio::pin!(notified);
            notified.as_mut().enable();
            if let Some(result) = self.cached_result(request_id)? {
                waiter.finish();
                return Ok(Some(result));
            }
            tokio::select! {
                _ = &mut notified => {}
                _ = sleep_until(deadline) => return waiter.finish_and_take_result(self),
            }
        }
    }

    #[cfg(test)]
    pub fn snapshot(&self) -> (Vec<SubagentToolRequest>, Vec<SubagentToolResult>) {
        let state = self.state.lock().expect("sub-agent queue lock poisoned");
        (
            state.requests.values().cloned().collect(),
            state
                .completions
                .keys()
                .filter_map(|id| self.read_result(&state, id).unwrap())
                .collect(),
        )
    }

    #[cfg(all(test, unix))]
    fn record_collection(&self) {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        state.collections.count += 1;
        state.collections.last = Some(Instant::now());
    }

    /// Serialize an admission change with every enqueue and persist it before
    /// reporting success. A request that raced the close is either already in
    /// `requests` for the controller to drain, or is rejected by that enqueue.
    pub fn set_mutating_admission(&self, open: bool) -> Result<()> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        if state.mutating_admission_open == open {
            return Ok(());
        }
        let mut next = state.clone();
        next.mutating_admission_open = open;
        self.persist(&mut next)?;
        *state = next;
        Ok(())
    }

    /// Whether the daemon has read the queue after the read numbered `mark`,
    /// and how long ago it last read it.
    fn daemon_contact(&self, mark: u64) -> DaemonContact {
        let collections = self
            .state
            .lock()
            .expect("sub-agent queue lock poisoned")
            .collections;
        DaemonContact {
            picked_up: collections.count > mark,
            last_collected_seconds_ago: collections.last.map(|last| last.elapsed().as_secs()),
        }
    }

    #[cfg(test)]
    pub fn enqueue(&self, request: SubagentToolRequest) -> Result<Option<SubagentToolResult>> {
        self.enqueue_marked(request).map(|(_, result, _)| result)
    }

    /// Queue `request`. Also return any result already recorded for it, and
    /// the number of daemon reads that happened before it joined the queue.
    #[cfg(test)]
    fn enqueue_marked(
        &self,
        request: SubagentToolRequest,
    ) -> Result<(bool, Option<SubagentToolResult>, u64)> {
        self.enqueue_marked_at_origin(request, None)
    }

    #[cfg(test)]
    fn enqueue_marked_at_origin(
        &self,
        request: SubagentToolRequest,
        captured_origin: Option<String>,
    ) -> Result<(bool, Option<SubagentToolResult>, u64)> {
        let (accepted, result, mark, _) =
            self.enqueue_marked_at_origin_with(request, captured_origin, None)?;
        Ok((accepted, result, mark))
    }

    fn peer_send_guard(&self, request_id: &str) -> PeerSendInFlightGuard {
        PeerSendInFlightGuard {
            state: self.state.clone(),
            completed: self.completed.clone(),
            generations: self.generations.clone(),
            request_id: request_id.to_owned(),
        }
    }

    /// Claim the one peer-send slot for `request_id` under the queue lock.
    fn claim_peer_send_locked(
        &self,
        state: &mut QueueState,
        request_id: &str,
        target_id: &str,
    ) -> Result<PeerSendClaim> {
        use mj_core::mailbox::delivery_machine::{PeerClaim, claim_peer};
        match claim_peer(state.request_slot(request_id)) {
            PeerClaim::AlreadyAccepted => return Ok(PeerSendClaim::AlreadyAccepted),
            PeerClaim::DaemonClaimed => return Ok(PeerSendClaim::DaemonClaimed),
            PeerClaim::Busy => return Ok(PeerSendClaim::Busy),
            PeerClaim::Acquire => {
                state.peer_send_in_flight.insert(request_id.to_owned());
            }
        }
        // The single newest predecessor. FIFO delivery means a target holding
        // it also holds every earlier entry, so one key is enough.
        let after_event_keys = state
            .unconfirmed_send_order
            .get(target_id)
            .and_then(
                |order| match order.iter().position(|(id, _)| id == request_id) {
                    Some(0) => None,
                    Some(index) => Some(order[index - 1].1.clone()),
                    None => order.last().map(|(_, event_key)| event_key.clone()),
                },
            )
            .into_iter()
            .collect();
        Ok(PeerSendClaim::Acquired { after_event_keys })
    }

    /// Try to take over a peer send another call owned, after it releases.
    fn reclaim_peer_send(
        &self,
        request_id: &str,
        send: &super::peer_client::PreparedPeerSend,
    ) -> Result<PeerSendReclaim> {
        let claim = {
            let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
            if let Some(result) = self.read_result(&state, request_id)? {
                return Ok(PeerSendReclaim::Completed(result));
            }
            // A sibling caller may have withdrawn this request while we waited
            // on the peer slot; never deliver a withdrawn send.
            if !mj_core::mailbox::delivery_machine::reclaim_withdrawn_request(
                state.requests.contains_key(request_id),
            ) {
                return Ok(PeerSendReclaim::Withdrawn);
            }
            self.claim_peer_send_locked(&mut state, request_id, &send.target.peer.session_id)?
        };
        // The guard's Drop takes the queue lock, so it is constructed only
        // after this lock is released.
        Ok(match claim {
            PeerSendClaim::Acquired { after_event_keys } => PeerSendReclaim::Acquired {
                guard: self.peer_send_guard(request_id),
                after_event_keys,
            },
            PeerSendClaim::Busy => PeerSendReclaim::Busy,
            PeerSendClaim::AlreadyAccepted => PeerSendReclaim::AlreadyAccepted,
            PeerSendClaim::DaemonClaimed => PeerSendReclaim::DaemonClaimed,
        })
    }

    /// Admit `request`, and in the same queue write decide this send's
    /// unconfirmed predecessor keys and whether it may accelerate locally.
    ///
    /// The durable request and its ordering entry land under one lock and one
    /// `subagents.json` write, so a sender crash can neither lose the queued
    /// request nor leave an accelerated send without its ordering record.
    /// Read-only reply and sibling peer file reads stay off `RelayWriter`.
    fn enqueue_marked_at_origin_with(
        &self,
        request: SubagentToolRequest,
        captured_origin: Option<String>,
        incoming_peer_send: Option<super::peer_client::PreparedPeerSend>,
    ) -> Result<(bool, Option<SubagentToolResult>, u64, Option<PeerSendPlan>)> {
        let request_id = request.request_id.clone();
        let (early_reply, mismatched_existing) = {
            let state = self.state.lock().expect("sub-agent queue lock poisoned");
            let mark = state.collections.count;
            if state.completions.contains_key(&request_id) {
                (Some((mark, self.read_result(&state, &request_id)?)), None)
            } else if let Some(existing) = state.requests.get(&request_id)
                && (existing.action != request.action
                    || existing.created_at_ms != request.created_at_ms)
            {
                (None, Some(existing.clone()))
            } else {
                (None, None)
            }
        };
        if let Some((mark, Some(result))) = early_reply {
            return Ok((true, Some(result), mark, None));
        }
        let mut existing_peer_send = mismatched_existing.map(|existing| {
            let prepared = self.prepare_peer_send(&existing);
            (existing.action, existing.created_at_ms, prepared)
        });
        loop {
            let outcome = if let Some(relay) = self.relay.clone() {
                let this = self.clone();
                let req = request.clone();
                let origin = captured_origin.clone();
                let incoming = incoming_peer_send.clone();
                let existing = existing_peer_send.clone();
                relay.write_blocking(move |relay| {
                    anyhow::ensure!(!relay.is_quiesced(), "relay session is quiescing");
                    this.enqueue_marked_at_origin_inner(
                        Some(relay),
                        req,
                        origin,
                        incoming,
                        existing,
                    )
                })?
            } else {
                self.enqueue_marked_at_origin_inner(
                    None,
                    request.clone(),
                    captured_origin.clone(),
                    incoming_peer_send.clone(),
                    existing_peer_send.clone(),
                )?
            };
            match outcome {
                EnqueueInnerOutcome::Done(result) => return Ok(*result),
                EnqueueInnerOutcome::Completed {
                    mark,
                    completed_at_ms,
                } => {
                    let state = self.state.lock().expect("sub-agent queue lock poisoned");
                    let result =
                        self.read_result(&state, &request_id)?
                            .unwrap_or_else(|| SubagentToolResult {
                                request_id: request_id.clone(),
                                completed_at_ms,
                                is_error: true,
                                message: "This request already completed and its reply was acknowledged; the reply body has been retired. Do not repeat the operation.".into(),
                            });
                    return Ok((true, Some(result), mark, None));
                }
                EnqueueInnerOutcome::PrepareExistingPeerSend(existing) => {
                    let prepared = self.prepare_peer_send(&existing);
                    existing_peer_send = Some((existing.action, existing.created_at_ms, prepared));
                }
            }
        }
    }

    fn enqueue_marked_at_origin_inner(
        &self,
        mut relay: Option<&mut crate::relay::DurableRelay>,
        mut request: SubagentToolRequest,
        captured_origin: Option<String>,
        incoming_peer_send: Option<super::peer_client::PreparedPeerSend>,
        existing_peer_send: Option<(
            mj_core::subagent::SubagentToolAction,
            i64,
            Option<super::peer_client::PreparedPeerSend>,
        )>,
    ) -> Result<EnqueueInnerOutcome> {
        // RelayWriter owns admission before the queue lock; the relay commit
        // precedes the durable subagents.json write.
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        let mark = state.collections.count;
        if let Some(receipt) = state.completions.get(&request.request_id) {
            return Ok(EnqueueInnerOutcome::Completed {
                mark,
                completed_at_ms: receipt.completed_at_ms,
            });
        }
        let request_id = request.request_id.clone();
        // A repeated request ID stays bound to the original queued operation,
        // never to a different target or action carried by the incoming call.
        let existing = state.requests.get(&request_id);
        let incoming_matches = existing.is_some_and(|old| {
            old.action == request.action && old.created_at_ms == request.created_at_ms
        });
        let prepared_matches = existing.zip(existing_peer_send.as_ref()).is_some_and(
            |(old, (action, created_at_ms, _))| {
                old.action == *action && old.created_at_ms == *created_at_ms
            },
        );
        let effective_peer_send = match mj_core::mailbox::delivery_machine::bind_request(
            existing.is_some(),
            incoming_matches,
            prepared_matches,
        ) {
            mj_core::mailbox::delivery_machine::RequestBinding::Incoming => incoming_peer_send,
            mj_core::mailbox::delivery_machine::RequestBinding::PreparedOriginal => {
                existing_peer_send.expect("matched preparation").2
            }
            mj_core::mailbox::delivery_machine::RequestBinding::PrepareOriginal => {
                return Ok(EnqueueInnerOutcome::PrepareExistingPeerSend(
                    existing.expect("existing request").clone(),
                ));
            }
        };
        let mut next = state.clone();
        let mut changed = false;
        // A retry of a request already accepted before the gate closed is not
        // a new admission. Keep it attached to the original queued operation.
        if !state.requests.contains_key(&request_id) {
            if next.requests.len()
                + next.completions.len().saturating_sub(
                    next.caller_acknowledged
                        .intersection(&next.daemon_acknowledged)
                        .count(),
                )
                >= mj_core::relay::RELAY_RETRY_ID_RETENTION
            {
                return Ok(EnqueueInnerOutcome::Done(Box::new((false, Some(SubagentToolResult {
                    request_id: request.request_id,
                    completed_at_ms: mj_core::clock::epoch_millis(), is_error: true,
                    message: "Sub-agent request was not accepted: outstanding replies must be acknowledged before more work can be queued.".into(),
                }), mark, None))));
            }
            if request.action.mutates_child_state() && !state.mutating_admission_open {
                return Ok(EnqueueInnerOutcome::Done(Box::new((false, Some(SubagentToolResult {
                    request_id: request.request_id,
                    completed_at_ms: mj_core::clock::epoch_millis(),
                    is_error: true,
                    message: "Sub-agent request was not accepted: this session is replacing its harness (Move). Retry after the Move finishes.".into(),
                }), mark, None))));
            }
            if let Some(relay) = &mut relay {
                // A report is harness work, like output or an autonomous spawn.
                // The MCP socket can deliver it before the adapter's tool-call
                // update, so it opens the turn itself (#1450). Only an admitted
                // request opens one: a retry or a refusal must not.
                if matches!(
                    request.action,
                    mj_core::subagent::SubagentToolAction::Handback { .. }
                ) && relay.uses_claude_harness_turns()
                {
                    relay.open_harness_turn_if_allowed()?;
                }
                // Only the socket handler supplies a worker-captured origin.
                // Never trust an originating_command_id carried in a request.
                request.originating_command_id =
                    captured_origin.or_else(|| relay.originating_command_id());
            }
            // A review request makes the worker's own review state hold a
            // review open until the daemon completes or the request is
            // withdrawn. Persisted with the request in the same queue write.
            if matches!(
                request.action,
                mj_core::subagent::SubagentToolAction::RequestReview { .. }
            ) {
                next.pending_local_review_requests
                    .insert(request_id.clone());
            }
            next.requests.entry(request_id.clone()).or_insert(request);
            changed = true;
        }
        let mut acquired_peer_send = false;
        let peer_plan = if let Some(send) = effective_peer_send {
            if matches!(
                mj_core::mailbox::delivery_machine::claim_peer(next.request_slot(&request_id)),
                mj_core::mailbox::delivery_machine::PeerClaim::AlreadyAccepted
            ) {
                // A target already accepted this request. A retry returns that
                // same answer and must not add a second ordering entry or send
                // the event again. An outcome-unknown request is deliberately
                // not in this set: its retry must resubmit.
                Some(PeerSendPlan {
                    send,
                    after_event_keys: Vec::new(),
                    already_accepted: true,
                    guard: None,
                })
            } else if matches!(
                mj_core::mailbox::delivery_machine::claim_peer(next.request_slot(&request_id)),
                mj_core::mailbox::delivery_machine::PeerClaim::DaemonClaimed
            ) {
                // The daemon owns this request now; it must execute through
                // the mailbox route the worker published, never beside a peer
                // submission.
                None
            } else {
                let target_id = send.target.peer.session_id.clone();
                // Record the send in FIFO order before claiming it, so the
                // claim reads the one predecessor immediately before it.
                let order = next
                    .unconfirmed_send_order
                    .entry(target_id.clone())
                    .or_default();
                if !order.iter().any(|(id, _)| id == &request_id) {
                    order.push((request_id.clone(), send.event_key.clone()));
                    changed = true;
                }
                changed |= bound_unconfirmed_order(&mut next);
                match self.claim_peer_send_locked(&mut next, &request_id, &target_id)? {
                    PeerSendClaim::Acquired { after_event_keys } => {
                        acquired_peer_send = true;
                        Some(PeerSendPlan {
                            send,
                            after_event_keys,
                            already_accepted: false,
                            guard: None,
                        })
                    }
                    PeerSendClaim::Busy => Some(PeerSendPlan {
                        send,
                        after_event_keys: Vec::new(),
                        already_accepted: false,
                        guard: None,
                    }),
                    PeerSendClaim::AlreadyAccepted => Some(PeerSendPlan {
                        send,
                        after_event_keys: Vec::new(),
                        already_accepted: true,
                        guard: None,
                    }),
                    PeerSendClaim::DaemonClaimed => None,
                }
            }
        } else {
            None
        };
        if (changed
            || peer_plan
                .as_ref()
                .is_some_and(|plan| !plan.already_accepted))
            && let Some(relay) = &mut relay
        {
            relay.spoil_checkpoint_cut()?;
        }
        if changed {
            self.persist(&mut next)?;
        }
        // The in-flight claim is process-local, so commit it even when no
        // durable field changed.
        *state = next;
        drop(state);
        // Construct guards only after releasing the queue lock: their Drop
        // takes it again.
        let mut peer_plan = peer_plan;
        if acquired_peer_send && let Some(plan) = peer_plan.as_mut() {
            plan.guard = Some(self.peer_send_guard(&request_id));
        }
        Ok(EnqueueInnerOutcome::Done(Box::new((
            true, None, mark, peer_plan,
        ))))
    }

    /// Durably record that the daemon claimed `request_ids` before executing
    /// them, and answer which ones are still in this worker's queue.
    ///
    /// The claim is persisted before the reply, so a worker restart cannot
    /// turn a claimed request into an unclaimed one that is later withdrawn.
    ///
    /// The same lock serializes the claim with `peer_send_in_flight`: while a
    /// peer submission owns an ID, the claim is refused as retryable instead
    /// of claiming a request the accelerator may already have delivered. The
    /// reply also carries the mailbox-routed IDs atomically with the claim, so
    /// the daemon never needs a possibly stale queue snapshot to choose the
    /// route.
    pub fn claim_requests(
        &self,
        request_ids: &[String],
    ) -> std::result::Result<ClaimedSubagentRequests, ClaimRequestsError> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        use mj_core::mailbox::delivery_machine::{DaemonClaim, claim_daemon};
        let in_flight = request_ids
            .iter()
            .filter(|id| claim_daemon(state.request_slot(id)) == DaemonClaim::Retry)
            .cloned()
            .collect::<Vec<_>>();
        if !in_flight.is_empty() {
            return Err(ClaimRequestsError::PeerSendInFlight(in_flight));
        }
        let mut next = state.clone();
        let mut claimed = Vec::new();
        for id in request_ids {
            if matches!(
                claim_daemon(next.request_slot(id)),
                DaemonClaim::Claim { .. }
            ) {
                next.claimed_requests.insert(id.clone());
                claimed.push(id.clone());
            }
        }
        let peer_accepted_request_ids = claimed
            .iter()
            .filter(|id| {
                matches!(
                    claim_daemon(next.request_slot(id)),
                    DaemonClaim::Claim { mailbox: true }
                )
            })
            .cloned()
            .collect();
        let peer_may_have_delivered_request_ids = claimed
            .iter()
            .filter(|id| {
                next.peer_accepted_requests.contains(*id)
                    || next.peer_delivery_unconfirmed.contains(*id)
            })
            .cloned()
            .collect();
        let peer_event_keys = claimed
            .iter()
            .filter_map(|id| {
                next.peer_mailbox_event_keys
                    .get(id)
                    .map(|key| (id.clone(), key.clone()))
            })
            .collect();
        if next.claimed_requests != state.claimed_requests {
            self.persist(&mut next)
                .map_err(ClaimRequestsError::Persist)?;
            *state = next;
        }
        Ok(ClaimedSubagentRequests {
            claimed,
            peer_accepted_request_ids,
            peer_may_have_delivered_request_ids,
            peer_event_keys,
        })
    }

    /// Durably commit this request to the mailbox route before the first
    /// `SubmitPeerMailbox` byte is written. The caller holds the peer-send
    /// guard, so no daemon claim can race this write.
    fn commit_peer_mailbox_route(&self, request_id: &str, event_key: &str) -> Result<()> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        anyhow::ensure!(
            state.requests.contains_key(request_id),
            "sub-agent request {request_id} is no longer queued"
        );
        let mut next = state.clone();
        let mut changed = next
            .peer_mailbox_routed_requests
            .insert(request_id.to_owned());
        changed |= next.peer_delivery_unconfirmed.insert(request_id.to_owned());
        changed |= next
            .peer_mailbox_event_keys
            .insert(request_id.to_owned(), event_key.to_owned())
            .as_deref()
            != Some(event_key);
        if changed {
            self.persist(&mut next)?;
            *state = next;
        }
        Ok(())
    }

    /// The target explicitly refused the submit, so no delivery is pending.
    /// The mailbox route stays committed for the daemon's catch-up.
    fn clear_peer_delivery_unconfirmed(&self, request_id: &str) -> Result<()> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        let mut next = state.clone();
        if next.peer_delivery_unconfirmed.remove(request_id) {
            self.persist(&mut next)?;
            *state = next;
        }
        Ok(())
    }

    /// Answer from a confirmed peer acceptance, rebuilding the synthetic
    /// reply from the still-queued request when possible.
    fn peer_accepted_reply(&self, request_id: &str) -> Result<Option<SubagentToolResult>> {
        let request = self
            .state
            .lock()
            .expect("sub-agent queue lock poisoned")
            .requests
            .get(request_id)
            .cloned();
        let Some(request) = request else {
            return Ok(None);
        };
        let Some(send) = self.prepare_peer_send(&request) else {
            return Ok(None);
        };
        Ok(Some(accelerated_send_result(&send, request_id, None)))
    }

    /// Whether this worker already holds the request (queued or completed).
    fn request_known(&self, request_id: &str) -> Result<bool> {
        let state = self.state.lock().expect("sub-agent queue lock poisoned");
        Ok(state.requests.contains_key(request_id) || state.completions.contains_key(request_id))
    }

    /// Decide once, under the queue lock, who answers a caller whose daemon
    /// stopped collecting requests.
    ///
    /// A completed request is returned as a normal result. An unclaimed
    /// request is withdrawn atomically, because no side effect can have run.
    /// A claimed request is answered as outcome-unknown and kept: the daemon
    /// may still execute it, so its later completion must be able to retire
    /// the caller's receipt without another acknowledgement.
    fn answer_unavailable(
        &self,
        request_id: &str,
        tool: &str,
        presence: &super::daemon_presence::DaemonPresence,
    ) -> Result<UnavailableReply> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        if state.completions.contains_key(request_id) {
            let result = self
                .read_result(&state, request_id)?
                .context("a completed request has a durable reply")?;
            return Ok(UnavailableReply::Completed(result));
        }
        // The wait that woke this decision ran before this lock. A poll that
        // started meanwhile owns the queue and has already proven the daemon
        // is collecting, so wait again instead of withdrawing or guessing.
        // Reading presence under the queue lock serializes this decision with
        // the poll: a request visible to `feed.poll` can never be withdrawn.
        if !presence.is_queue_unavailable_now() {
            return Ok(UnavailableReply::StillConnected);
        }
        // An in-flight peer submission may already have reached the target.
        // Never withdraw beside it; its owner releases this slot before any
        // withdrawal decision of its own, and the caller waits for that.
        if state.peer_send_in_flight.contains(request_id) {
            return Ok(UnavailableReply::PeerSendInFlight);
        }
        // A confirmed acceptance answers the caller even if no completion
        // arrived. A request that may have been delivered but was never
        // confirmed is outcome-unknown, never a withdrawal.
        if state.peer_accepted_requests.contains(request_id) {
            return Ok(UnavailableReply::PeerAccepted);
        }
        let seconds = presence.queue_unavailable_seconds();
        let claimed = state.claimed_requests.contains(request_id);
        let answered = state.answered_without_ack.contains(request_id);
        let delivery_unconfirmed = state.peer_delivery_unconfirmed.contains(request_id);
        if claimed || answered || delivery_unconfirmed {
            if !answered {
                let mut next = state.clone();
                next.answered_without_ack.insert(request_id.to_owned());
                self.persist(&mut next)?;
                *state = next;
            }
            // Claimed before the daemon stopped: keep it queued, and wake the
            // agent with outcome-unknown guidance rather than "retry now".
            presence.arm_unknown_outcome_tool(tool);
            return Ok(UnavailableReply::OutcomeUnknown { seconds });
        }
        let mut next = state.clone();
        let removed = next.requests.remove(request_id).is_some();
        remove_unconfirmed_send(&mut next, request_id);
        let removed_route = next.peer_mailbox_routed_requests.remove(request_id);
        next.peer_mailbox_event_keys.remove(request_id);
        let removed_unconfirmed = next.peer_delivery_unconfirmed.remove(request_id);
        let removed_review = next.pending_local_review_requests.remove(request_id);
        if removed
            || removed_route
            || removed_unconfirmed
            || removed_review
            || next.unconfirmed_send_order != state.unconfirmed_send_order
        {
            self.persist(&mut next)?;
            *state = next;
        }
        drop(state);
        self.completed.notify_waiters();
        presence.arm_blocked_tool(tool, true, false);
        Ok(UnavailableReply::Withdrawn { seconds })
    }

    /// Decide after the target explicitly refused an idempotent resubmit.
    ///
    /// The caller still holds the peer-send guard, so this must ignore that
    /// guard and make one atomic decision: a completion wins; a reconnected
    /// daemon resumes waiting; a confirmed acceptance answers; an already
    /// claimed/answered or previously uncertain delivery is outcome-unknown;
    /// otherwise the target proved it never accepted the event, so the
    /// request, its ordering entry, and its committed mailbox route can all be
    /// withdrawn together.
    fn answer_unavailable_after_target_refusal(
        &self,
        request_id: &str,
        tool: &str,
        presence: &super::daemon_presence::DaemonPresence,
    ) -> Result<UnavailableReply> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        if state.completions.contains_key(request_id) {
            let result = self
                .read_result(&state, request_id)?
                .context("a completed request has a durable reply")?;
            return Ok(UnavailableReply::Completed(result));
        }
        if !presence.is_queue_unavailable_now() {
            return Ok(UnavailableReply::StillConnected);
        }
        if state.peer_accepted_requests.contains(request_id) {
            return Ok(UnavailableReply::PeerAccepted);
        }
        let seconds = presence.queue_unavailable_seconds();
        let claimed = state.claimed_requests.contains(request_id);
        let answered = state.answered_without_ack.contains(request_id);
        // A retry refusal cannot resolve an earlier lost acknowledgement.
        let mut next = state.clone();
        let mut changed = false;
        if claimed || answered || next.peer_delivery_unconfirmed.contains(request_id) {
            changed |= next.answered_without_ack.insert(request_id.to_owned());
            if changed {
                self.persist(&mut next)?;
                *state = next;
            }
            presence.arm_unknown_outcome_tool(tool);
            return Ok(UnavailableReply::OutcomeUnknown { seconds });
        }
        let removed = next.requests.remove(request_id).is_some();
        remove_unconfirmed_send(&mut next, request_id);
        let removed_route = next.peer_mailbox_routed_requests.remove(request_id);
        next.peer_mailbox_event_keys.remove(request_id);
        let removed_review = next.pending_local_review_requests.remove(request_id);
        if changed
            || removed
            || removed_route
            || removed_review
            || next.unconfirmed_send_order != state.unconfirmed_send_order
        {
            self.persist(&mut next)?;
            *state = next;
        }
        drop(state);
        self.completed.notify_waiters();
        presence.arm_blocked_tool(tool, true, false);
        Ok(UnavailableReply::Withdrawn { seconds })
    }

    /// Resolve a `send_message` target to a colocated sibling this worker may
    /// reach directly, with the event and deterministic key it would carry.
    fn prepare_peer_send(
        &self,
        request: &SubagentToolRequest,
    ) -> Option<super::peer_client::PreparedPeerSend> {
        let local = self.local_peer.as_ref()?;
        let mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id,
            message,
        } = &request.action
        else {
            return None;
        };
        local.prepare_send_message(
            child_session_id,
            &request.request_id,
            message,
            request.created_at_ms,
        )
    }

    /// Try the colocated accelerator, waiting for any concurrent call that
    /// already owns this request instead of submitting or withdrawing beside
    /// it.
    async fn run_peer_send(
        &self,
        request_id: &str,
        mut plan: PeerSendPlan,
        mut mutation_guard: Option<Arc<crate::relay::RequestMutationGuard>>,
        tool_name: &str,
        deadline: Instant,
        waiter: &mut LiveWaiter,
    ) -> Result<(bool, Option<SubagentToolResult>, bool)> {
        loop {
            let (guard, after_event_keys) = match plan.guard.take() {
                Some(guard) => (guard, plan.after_event_keys.clone()),
                None => match self.reclaim_peer_send(request_id, &plan.send)? {
                    PeerSendReclaim::Acquired {
                        guard,
                        after_event_keys,
                    } => (guard, after_event_keys),
                    PeerSendReclaim::Busy => {
                        if !self
                            .wait_for_peer_send_release(request_id, deadline)
                            .await?
                        {
                            let result = waiter.finish_and_take_result(self)?;
                            let acknowledgment_required = result.is_some();
                            return Ok((true, result, acknowledgment_required));
                        }
                        continue;
                    }
                    PeerSendReclaim::AlreadyAccepted => {
                        waiter.finish();
                        return Ok((
                            true,
                            Some(accelerated_send_result(&plan.send, request_id, None)),
                            false,
                        ));
                    }
                    PeerSendReclaim::DaemonClaimed => {
                        drop(mutation_guard.take());
                        return self
                            .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                            .await;
                    }
                    PeerSendReclaim::Withdrawn => {
                        waiter.finish();
                        let seconds = self
                            .presence
                            .as_ref()
                            .map_or(0, |presence| presence.queue_unavailable_seconds());
                        return Ok((
                            false,
                            Some(daemon_unavailable_result(request_id, tool_name, seconds)),
                            false,
                        ));
                    }
                    PeerSendReclaim::Completed(result) => {
                        waiter.finish();
                        return Ok((true, Some(result), true));
                    }
                },
            };
            let prior_unconfirmed = self
                .state
                .lock()
                .expect("sub-agent queue lock poisoned")
                .peer_delivery_unconfirmed
                .contains(request_id);
            let attempt = PeerSendAttempt {
                request_id,
                send: &plan.send,
                after_event_keys: &after_event_keys,
            };
            let outcome = super::peer_client::submit_peer_mailbox_with_commit(
                &attempt.send.target,
                &attempt.send.event,
                attempt.after_event_keys,
                || self.commit_peer_mailbox_route(request_id, &attempt.send.event_key),
            )
            .await;
            match outcome {
                Ok(super::peer_client::PeerSubmitOutcome::Accepted {
                    mailbox_delivery, ..
                }) => {
                    return self.finish_accepted_peer_send(
                        attempt.request_id,
                        attempt.send,
                        attempt.after_event_keys,
                        mailbox_delivery,
                        waiter,
                    );
                }
                Ok(super::peer_client::PeerSubmitOutcome::ExplicitFallback {
                    target_refused: true,
                }) => {
                    // A refusal cannot disprove an earlier unconfirmed send.
                    if !prior_unconfirmed {
                        self.clear_peer_delivery_unconfirmed(request_id)?;
                    }
                    drop(guard);
                    drop(mutation_guard.take());
                    return self
                        .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                        .await;
                }
                Ok(super::peer_client::PeerSubmitOutcome::ExplicitFallback {
                    target_refused: false,
                }) => {
                    // Connect or hello failed before commit: ordinary fallback.
                    drop(guard);
                    drop(mutation_guard.take());
                    return self
                        .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                        .await;
                }
                Ok(super::peer_client::PeerSubmitOutcome::LostAck) => {
                    // The durable route and uncertainty were persisted before
                    // the write, so drop the guard now: the daemon must be free
                    // to claim and complete this request through the mailbox
                    // route while this call passively waits.
                    drop(guard);
                    drop(mutation_guard.take());
                    return self
                        .wait_after_lost_peer_ack(&attempt, tool_name, deadline, waiter)
                        .await;
                }
                Err(error) => {
                    // The route commitment could not be persisted, so the
                    // submit frame was never written. Keep the daemon route.
                    tracing::warn!(
                        request_id,
                        error = %format!("{error:#}"),
                        "could not commit a colocated peer mailbox route; falling back to the daemon"
                    );
                    drop(guard);
                    drop(mutation_guard.take());
                    return self
                        .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                        .await;
                }
            }
        }
    }

    /// Decide who answers the caller after the target confirmed the event.
    ///
    /// One queue-lock acquisition both prunes the sends the target just
    /// proved it holds and decides whether a real completion already exists.
    /// A fast daemon completion wins; otherwise the caller is answered here
    /// and `answered_without_ack` transfers the receipt when the daemon's
    /// catch-up eventually completes the queued request.
    fn finish_accepted_peer_send(
        &self,
        request_id: &str,
        send: &super::peer_client::PreparedPeerSend,
        after_event_keys: &[String],
        mailbox_delivery: Option<mj_core::mailbox::MailboxDeliveryMode>,
        waiter: &mut LiveWaiter,
    ) -> Result<(bool, Option<SubagentToolResult>, bool)> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        let mut next = state.clone();
        let mut changed = confirm_unconfirmed_sends(
            &mut next,
            &send.target.peer.session_id,
            request_id,
            after_event_keys,
        );
        if next.completions.contains_key(request_id) {
            changed |= next.peer_delivery_unconfirmed.remove(request_id);
            if changed {
                self.persist(&mut next)?;
                *state = next;
            }
            let result = self
                .read_result(&state, request_id)?
                .context("a completed request has a durable reply")?;
            LiveWaiter::remove_from(&mut waiter.active, request_id, &mut state);
            return Ok((true, Some(result), true));
        }
        if next.answered_without_ack.insert(request_id.to_owned()) {
            changed = true;
        }
        if next.peer_accepted_requests.insert(request_id.to_owned()) {
            changed = true;
        }
        if next.peer_delivery_unconfirmed.remove(request_id) {
            changed = true;
        }
        changed |= bound_unconfirmed_order(&mut next);
        if changed {
            self.persist(&mut next)?;
            *state = next;
        }
        LiveWaiter::remove_from(&mut waiter.active, request_id, &mut state);
        Ok((
            true,
            Some(accelerated_send_result(send, request_id, mailbox_delivery)),
            false,
        ))
    }

    /// Answer an accelerated send whose target outcome cannot be confirmed.
    ///
    /// The request stays queued for the returning daemon and is recorded as
    /// answered without an acknowledgement, so its later completion retires
    /// the caller's receipt instead of leaking it into the admission bound.
    ///
    /// `None` means the daemon reconnected while the resubmit was in flight.
    /// The presence check runs under the queue lock, which serializes it with
    /// the daemon's poll: a poll that has just reconnected owns the request,
    /// so the caller must keep waiting instead of reporting a stale outage.
    fn finish_unknown_outcome(
        &self,
        request_id: &str,
        tool_name: &str,
        presence: &super::daemon_presence::DaemonPresence,
        waiter: &mut LiveWaiter,
    ) -> Result<UnknownOutcomeReply> {
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        if let Some(result) = self.read_result(&state, request_id)? {
            LiveWaiter::remove_from(&mut waiter.active, request_id, &mut state);
            return Ok(Some((true, Some(result), true)));
        }
        if !presence.is_queue_unavailable_now() {
            return Ok(None);
        }
        let seconds = presence.queue_unavailable_seconds();
        let mut next = state.clone();
        let changed = next.answered_without_ack.insert(request_id.to_owned());
        if changed {
            self.persist(&mut next)?;
            *state = next;
        }
        LiveWaiter::remove_from(&mut waiter.active, request_id, &mut state);
        presence.arm_unknown_outcome_tool(tool_name);
        Ok(Some((
            true,
            Some(daemon_unavailable_outcome_unknown_result(
                request_id, tool_name, seconds,
            )),
            false,
        )))
    }

    /// Wait for the daemon after a lost target ACK.
    ///
    /// A lost ACK is not a refusal: the target may have accepted the event.
    /// Before any withdrawal, the exact same `command_id` is resubmitted
    /// once, so the target's Layer-1 dedup decides. Only an explicit target
    /// refusal permits withdrawal; an unreachable target keeps the request and
    /// reports an unknown outcome.
    async fn wait_after_lost_peer_ack(
        &self,
        attempt: &PeerSendAttempt<'_>,
        tool_name: &str,
        deadline: Instant,
        waiter: &mut LiveWaiter,
    ) -> Result<(bool, Option<SubagentToolResult>, bool)> {
        let request_id = attempt.request_id;
        let Some(presence) = self.presence.clone() else {
            return self
                .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                .await;
        };
        enum Action {
            Continue,
            Accepted,
            Unknown,
            Withdrawn,
            WaitRelease,
            Resubmit,
        }
        loop {
            let (action, mut quiesce_guard) = tokio::select! {
                biased;
                result = self.await_result_registered(request_id, deadline, waiter) => {
                    let result = result?;
                    let acknowledgment_required = result.is_some();
                    return Ok((true, result, acknowledgment_required));
                }
                _ = presence.wait_until_queue_unavailable() => {
                    let quiesce_guard = match self.begin_unavailable_mutation().await {
                        Ok(guard) => guard,
                        Err(error) => { waiter.finish(); return Err(error); }
                    };
                    let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
                    if let Some(result) = self.read_result(&state, request_id)? {
                        LiveWaiter::remove_from(&mut waiter.active, request_id, &mut state);
                        return Ok((true, Some(result), true));
                    }
                    let action = if !state.requests.contains_key(request_id) {
                        Action::Withdrawn
                    } else if !presence.is_queue_unavailable_now() {
                        Action::Continue
                    } else if state.peer_accepted_requests.contains(request_id) {
                        Action::Accepted
                    } else if state.claimed_requests.contains(request_id)
                        || state.answered_without_ack.contains(request_id)
                    {
                        Action::Unknown
                    } else if state.peer_send_in_flight.contains(request_id) {
                        Action::WaitRelease
                    } else {
                        Action::Resubmit
                    };
                    (action, quiesce_guard)
                }
            };
            match action {
                Action::Continue => continue,
                Action::Accepted => {
                    waiter.finish();
                    return self.unavailable_peer_accepted_reply(request_id, tool_name, &presence);
                }
                Action::Unknown => {
                    match self.finish_unknown_outcome(request_id, tool_name, &presence, waiter)? {
                        Some(reply) => return Ok(reply),
                        None => continue,
                    }
                }
                Action::Withdrawn => {
                    waiter.finish();
                    let seconds = presence.queue_unavailable_seconds();
                    return Ok((
                        false,
                        Some(daemon_unavailable_result(request_id, tool_name, seconds)),
                        false,
                    ));
                }
                Action::WaitRelease => {
                    drop(quiesce_guard.take());
                    if !self
                        .wait_for_peer_send_release(request_id, deadline)
                        .await?
                    {
                        let result = waiter.finish_and_take_result(self)?;
                        let acknowledgment_required = result.is_some();
                        return Ok((true, result, acknowledgment_required));
                    }
                    continue;
                }
                Action::Resubmit => {}
            }

            // Re-check and take the slot only after the queue lock is
            // released; another caller may have settled it meanwhile.
            let (guard, after_event_keys) = match self
                .reclaim_peer_send(request_id, attempt.send)?
            {
                PeerSendReclaim::Acquired {
                    guard,
                    after_event_keys,
                } => (guard, after_event_keys),
                PeerSendReclaim::Busy => {
                    drop(quiesce_guard.take());
                    if !self
                        .wait_for_peer_send_release(request_id, deadline)
                        .await?
                    {
                        let result = waiter.finish_and_take_result(self)?;
                        let acknowledgment_required = result.is_some();
                        return Ok((true, result, acknowledgment_required));
                    }
                    continue;
                }
                PeerSendReclaim::DaemonClaimed => {
                    match self.finish_unknown_outcome(request_id, tool_name, &presence, waiter)? {
                        Some(reply) => return Ok(reply),
                        None => continue,
                    }
                }
                PeerSendReclaim::Withdrawn => {
                    waiter.finish();
                    let seconds = presence.queue_unavailable_seconds();
                    return Ok((
                        false,
                        Some(daemon_unavailable_result(request_id, tool_name, seconds)),
                        false,
                    ));
                }
                PeerSendReclaim::AlreadyAccepted => {
                    waiter.finish();
                    return self.unavailable_peer_accepted_reply(request_id, tool_name, &presence);
                }
                PeerSendReclaim::Completed(result) => {
                    waiter.finish();
                    return Ok((true, Some(result), true));
                }
            };
            let resubmit = PeerSendAttempt {
                request_id,
                send: attempt.send,
                after_event_keys: &after_event_keys,
            };
            let outcome = super::peer_client::submit_peer_mailbox_with_commit(
                &resubmit.send.target,
                &resubmit.send.event,
                resubmit.after_event_keys,
                || self.commit_peer_mailbox_route(request_id, &resubmit.send.event_key),
            )
            .await;
            match outcome {
                Ok(super::peer_client::PeerSubmitOutcome::Accepted {
                    mailbox_delivery, ..
                }) => {
                    return self.finish_accepted_peer_send(
                        resubmit.request_id,
                        resubmit.send,
                        resubmit.after_event_keys,
                        mailbox_delivery,
                        waiter,
                    );
                }
                Ok(super::peer_client::PeerSubmitOutcome::ExplicitFallback {
                    target_refused: true,
                }) => {
                    // The explicit refusal proves the target never accepted
                    // the event. Decide atomically while still holding the
                    // resubmit guard, then release it.
                    let reply = self.answer_unavailable_after_target_refusal(
                        request_id, tool_name, &presence,
                    )?;
                    drop(guard);
                    match reply {
                        UnavailableReply::StillConnected => {
                            drop(quiesce_guard.take());
                            return self
                                .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                                .await;
                        }
                        UnavailableReply::Completed(result) => {
                            waiter.finish();
                            return Ok((true, Some(result), true));
                        }
                        UnavailableReply::PeerAccepted => {
                            waiter.finish();
                            return self
                                .unavailable_peer_accepted_reply(request_id, tool_name, &presence);
                        }
                        UnavailableReply::PeerSendInFlight => {
                            drop(quiesce_guard.take());
                            // The decision runs while this call holds the
                            // guard, so it cannot report our own claim.
                            return self
                                .wait_for_daemon_result(request_id, tool_name, deadline, waiter)
                                .await;
                        }
                        UnavailableReply::Withdrawn { seconds } => {
                            waiter.finish();
                            return Ok((
                                false,
                                Some(daemon_unavailable_result(request_id, tool_name, seconds)),
                                false,
                            ));
                        }
                        UnavailableReply::OutcomeUnknown { seconds } => {
                            waiter.finish();
                            return Ok((
                                true,
                                Some(daemon_unavailable_outcome_unknown_result(
                                    request_id, tool_name, seconds,
                                )),
                                false,
                            ));
                        }
                    }
                }
                // The target may still hold the first attempt, or may have
                // restarted after accepting it. Nothing here proves the send
                // did not happen, so it must never be withdrawn.
                Ok(super::peer_client::PeerSubmitOutcome::ExplicitFallback {
                    target_refused: false,
                })
                | Ok(super::peer_client::PeerSubmitOutcome::LostAck)
                | Err(_) => {
                    let reply =
                        self.finish_unknown_outcome(request_id, tool_name, &presence, waiter)?;
                    drop(guard);
                    match reply {
                        Some(reply) => return Ok(reply),
                        None => continue,
                    }
                }
            }
        }
    }

    fn unavailable_peer_accepted_reply(
        &self,
        request_id: &str,
        tool_name: &str,
        presence: &super::daemon_presence::DaemonPresence,
    ) -> Result<(bool, Option<SubagentToolResult>, bool)> {
        let seconds = presence.queue_unavailable_seconds();
        Ok(match self.peer_accepted_reply(request_id)? {
            Some(result) => (true, Some(result), false),
            // The request is no longer in the queue, so the synthetic shape
            // cannot be rebuilt. The acceptance is still not a withdrawal.
            None => (
                true,
                Some(daemon_unavailable_outcome_unknown_result(
                    request_id, tool_name, seconds,
                )),
                false,
            ),
        })
    }

    /// Wait until no `serve_one` owns the peer send for `request_id`, or a
    /// completion/acceptance settles it. Returns false at the deadline.
    ///
    /// The `completed` notification is enabled *before* the state check so a
    /// release between the check and the await cannot be lost.
    async fn wait_for_peer_send_release(
        &self,
        request_id: &str,
        deadline: Instant,
    ) -> Result<bool> {
        loop {
            let notified = self.completed.notified();
            tokio::pin!(notified);
            notified.as_mut().enable();
            {
                let state = self.state.lock().expect("sub-agent queue lock poisoned");
                if !state.peer_send_in_flight.contains(request_id)
                    || !state.requests.contains_key(request_id)
                    || state.completions.contains_key(request_id)
                    || state.peer_accepted_requests.contains(request_id)
                {
                    return Ok(true);
                }
            }
            tokio::select! {
                _ = &mut notified => {}
                _ = sleep_until(deadline) => return Ok(false),
            }
        }
    }

    /// Wait for a daemon completion, withdrawing only when the presence state
    /// machine says collection stopped and no daemon could have claimed it.
    async fn wait_for_daemon_result(
        &self,
        request_id: &str,
        tool_name: &str,
        deadline: Instant,
        waiter: &mut LiveWaiter,
    ) -> Result<(bool, Option<SubagentToolResult>, bool)> {
        let Some(presence) = &self.presence else {
            let result = self
                .await_result_registered(request_id, deadline, waiter)
                .await?;
            let acknowledgment_required = result.is_some();
            return Ok((true, result, acknowledgment_required));
        };
        loop {
            tokio::select! {
                biased;
                result = self.await_result_registered(request_id, deadline, waiter) => {
                    let result = result?;
                    let acknowledgment_required = result.is_some();
                    return Ok((true, result, acknowledgment_required));
                }
                _ = presence.wait_until_queue_unavailable() => {
                    let quiesce_guard = match self.begin_unavailable_mutation().await {
                        Ok(guard) => guard,
                        Err(error) => { waiter.finish(); return Err(error); }
                    };
                    match self.answer_unavailable(request_id, tool_name, presence)? {
                        // A poll reconnected before the queue lock was taken;
                        // keep the ordinary wait.
                        UnavailableReply::StillConnected => continue,
                        UnavailableReply::PeerSendInFlight => {
                            drop(quiesce_guard);
                            if !self
                                .wait_for_peer_send_release(request_id, deadline)
                                .await?
                            {
                                let result = waiter.finish_and_take_result(self)?;
                                let acknowledgment_required = result.is_some();
                                return Ok((true, result, acknowledgment_required));
                            }
                            continue;
                        }
                        UnavailableReply::PeerAccepted => {
                            waiter.finish();
                            return self.unavailable_peer_accepted_reply(
                                request_id,
                                tool_name,
                                presence,
                            );
                        }
                        UnavailableReply::Completed(result) => {
                            waiter.finish();
                            return Ok((true, Some(result), true));
                        }
                        UnavailableReply::Withdrawn { seconds } => {
                            waiter.finish();
                            return Ok((
                                false,
                                Some(daemon_unavailable_result(request_id, tool_name, seconds)),
                                false,
                            ));
                        }
                        UnavailableReply::OutcomeUnknown { seconds } => {
                            waiter.finish();
                            return Ok((
                                true,
                                Some(daemon_unavailable_outcome_unknown_result(
                                    request_id, tool_name, seconds,
                                )),
                                false,
                            ));
                        }
                    }
                }
            }
        }
    }

    pub fn complete(&self, result: SubagentToolResult) -> Result<bool> {
        self.complete_with(result, false)
    }

    /// Complete a request this worker answered without ever queueing it for
    /// the daemon (today, a locally settled `handback`).
    ///
    /// Such a reply needs no daemon acknowledgement: the daemon never saw the
    /// request and must not be asked to retire a receipt for it, or a long
    /// outage of local handbacks fills the 512-slot admission bound.
    pub fn complete_local(&self, result: SubagentToolResult) -> Result<bool> {
        self.complete_with(result, true)
    }

    fn complete_with(&self, result: SubagentToolResult, daemon_acknowledged: bool) -> Result<bool> {
        let request_id = result.request_id.clone();
        let mut state = self.state.lock().expect("sub-agent queue lock poisoned");
        if state.completions.contains_key(&request_id) {
            return Ok(true);
        }
        let delivered = state.live_waiters.get(&request_id).copied().unwrap_or(0) > 0;
        self.store_result_with(&mut state, result, daemon_acknowledged)?;
        drop(state);
        self.completed.notify_waiters();
        Ok(delivered)
    }

    fn store_result_with(
        &self,
        state: &mut QueueState,
        result: SubagentToolResult,
        daemon_acknowledged: bool,
    ) -> Result<()> {
        let request_id = result.request_id.clone();
        let mut next = state.clone();
        // A local reply was never admitted, so the daemon never saw it and
        // never needs to acknowledge it. If it were queued, keep the ordinary
        // receipt path.
        let never_queued = !next.requests.contains_key(&request_id);
        next.requests.remove(&request_id);
        next.claimed_requests.remove(&request_id);
        next.pending_local_review_requests.remove(&request_id);
        // A caller answered without an acknowledgement (an accelerated send or
        // an outcome-unknown refusal) never returns to acknowledge the reply.
        // Transfer that receipt now so the reply retires normally once the
        // daemon acknowledges its page, instead of leaking into the 512-slot
        // admission bound.
        next.peer_accepted_requests.remove(&request_id);
        next.peer_mailbox_routed_requests.remove(&request_id);
        next.peer_mailbox_event_keys.remove(&request_id);
        next.peer_delivery_unconfirmed.remove(&request_id);
        if next.answered_without_ack.remove(&request_id) {
            next.caller_acknowledged.insert(request_id.clone());
        }
        let unconfirmed = next
            .unconfirmed_send_order
            .values()
            .any(|order| order.iter().any(|(id, _)| id == &request_id));
        if result.is_error || (unconfirmed && send_result_confirms_delivery(&result.message)) {
            remove_unconfirmed_send(&mut next, &request_id);
        }
        self.write_result(&result)?;
        next.completions
            .insert(request_id.clone(), SubagentCompletion::from(&result));
        if daemon_acknowledged && never_queued {
            // No page will ever carry this completion to the daemon.
            next.daemon_acknowledged.insert(request_id.clone());
        }
        self.retire_receipts(&mut next)?;
        self.persist(&mut next)?;
        *state = next;
        Ok(())
    }

    fn persist(&self, state: &mut QueueState) -> Result<()> {
        let _mutation_guard = self.try_enter_quiesce_mutation()?;
        let body = serde_json::to_vec_pretty(state)?;
        mj_core::config::atomic_write(&self.path, &body)
            .with_context(|| format!("write sub-agent queue {}", self.path.display()))?;
        state.generation = state.generation.wrapping_add(1);
        // The writer still holds the queue lock, so a woken waiter reads the
        // queue after this write is committed.
        self.generations.send_replace(state.generation);
        Ok(())
    }

    /// Changes after every write to the queue.
    pub(in crate::worker_runtime) fn generations(&self) -> tokio::sync::watch::Receiver<u64> {
        self.generations.subscribe()
    }
}

struct LiveWaiter {
    state: Arc<Mutex<QueueState>>,
    request_id: String,
    active: bool,
}

impl LiveWaiter {
    /// End the waiter and inspect its result under the same lock used by
    /// `complete`, so timeout and completion have one serialized winner.
    fn finish_and_take_result(
        &mut self,
        endpoint: &SubagentEndpoint,
    ) -> Result<Option<SubagentToolResult>> {
        let state_ref = self.state.clone();
        let request_id = self.request_id.clone();
        let mut state = state_ref.lock().expect("sub-agent queue lock poisoned");
        Self::remove_from(&mut self.active, &request_id, &mut state);
        endpoint.read_result(&state, &request_id)
    }

    fn finish(&mut self) {
        let state_ref = self.state.clone();
        let request_id = self.request_id.clone();
        let mut state = state_ref.lock().expect("sub-agent queue lock poisoned");
        Self::remove_from(&mut self.active, &request_id, &mut state);
    }

    fn remove_from(active: &mut bool, request_id: &str, state: &mut QueueState) {
        if !*active {
            return;
        }
        if let Some(waiters) = state.live_waiters.get_mut(request_id) {
            *waiters -= 1;
            if *waiters == 0 {
                state.live_waiters.remove(request_id);
            }
        }
        *active = false;
    }
}

impl Drop for LiveWaiter {
    fn drop(&mut self) {
        self.finish();
    }
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    #[tokio::test]
    async fn subscribe_endpoint_shares_queue_completion_and_acknowledgement() {
        let root = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(root.path()).unwrap();
        let mut updates = endpoint.generations();
        let caller = endpoint.clone();
        let pending = mj_core::runtime::spawn(async move {
            caller
                .execute(mj_core::subagent::SubagentToolAction::SubscribeGithub {
                    target: Some("#42".into()),
                    query: None,
                    follow: false,
                })
                .await
        });
        updates.changed().await.unwrap();
        let requests = endpoint.snapshot().0;
        assert_eq!(requests.len(), 1);
        assert!(
            matches!(&requests[0].action, mj_core::subagent::SubagentToolAction::SubscribeGithub { target: Some(target), .. } if target == "#42")
        );
        let request_id = requests[0].request_id.clone();
        endpoint
            .claim_requests(std::slice::from_ref(&request_id))
            .unwrap();
        endpoint
            .complete(SubagentToolResult {
                request_id,
                completed_at_ms: mj_core::clock::epoch_millis(),
                is_error: false,
                message: "{}".into(),
            })
            .unwrap();
        assert_eq!(pending.await.unwrap().unwrap().message, "{}");
    }

    #[tokio::test]
    async fn quiescence_preserves_in_process_utility_reply_after_daemon_completion() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(
                root.path(),
                "018f9dd2-a3b4-7c8d-9000-123456789abc",
                "test",
            )
            .unwrap(),
        ));
        let mut endpoint = SubagentEndpoint::open(root.path()).unwrap();
        endpoint.relay = Some(relay.clone());
        let mut updates = endpoint.generations();
        let caller = endpoint.clone();
        let pending = mj_core::runtime::spawn(async move {
            caller
                .execute(mj_core::subagent::SubagentToolAction::SubscribeGithub {
                    target: Some("#42".into()),
                    query: None,
                    follow: false,
                })
                .await
        });
        updates.changed().await.unwrap();
        let id = endpoint.snapshot().0[0].request_id.clone();
        endpoint.claim_requests(std::slice::from_ref(&id)).unwrap();
        endpoint
            .complete(SubagentToolResult {
                request_id: id.clone(),
                completed_at_ms: 1,
                is_error: false,
                message: "{}".into(),
            })
            .unwrap();
        {
            let _feed_guard = relay.mutation_gate.try_enter().unwrap();
            endpoint
                .acknowledge_replies(std::slice::from_ref(&id), false)
                .unwrap();
        }
        relay.mutation_gate.state.lock().unwrap().quiesced = true;
        assert_eq!(pending.await.unwrap().unwrap().message, "{}");
        {
            let state = endpoint.state.lock().unwrap();
            assert!(!state.caller_acknowledged.contains(&id));
            assert!(state.daemon_acknowledged.contains(&id));
            assert!(endpoint.result_path(&id).exists());
            let before = std::fs::read(&endpoint.path).unwrap();
            let mut changed = state.clone();
            changed.caller_acknowledged.insert(id.clone());
            assert!(endpoint.persist(&mut changed).is_err());
            assert_eq!(std::fs::read(&endpoint.path).unwrap(), before);
        }
        use tokio::io::AsyncWriteExt;
        let (mut client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let mut body = serde_json::to_vec(&serde_json::json!({"acknowledge_result": id})).unwrap();
        body.push(b'\n');
        client.write_all(&body).await.unwrap();
        assert!(served.await.unwrap().is_err());
        assert!(endpoint.result_path(&id).exists());
    }

    #[test]
    fn configure_codex_util_mcp_independent_registration() {
        use mj_core::{config::ExecutionPolicy, subagent::SubagentMcpRole};
        let root = tempfile::tempdir().unwrap();
        let mut config = toml::Table::new();
        for role in [Some(SubagentMcpRole::Parent), None] {
            configure_codex_mcp_servers(
                &mut config,
                &root.path().join("config.toml"),
                root.path(),
                role,
                ExecutionPolicy::ConfiguredApprovals,
                true,
                true,
                true,
                false,
            )
            .unwrap();
            let server = &config["mcp_servers"]["mj-util"];
            assert_eq!(
                server["default_tools_approval_mode"].as_str(),
                Some("approve")
            );
            assert!(server.get("omit_tools_from").is_none());
            assert_eq!(
                server["args"].clone().try_into::<Vec<String>>().unwrap(),
                mj_core::util_mcp::UtilMcpCapabilities::server_args(
                    &root
                        .path()
                        .join(crate::worker_runtime::util_mcp::UTIL_MCP_SOCKET),
                    mj_core::config::HarnessKind::Codex,
                    false
                )
            );
        }
        configure_codex_mcp_servers(
            &mut config,
            &root.path().join("config.toml"),
            root.path(),
            None,
            ExecutionPolicy::ConfiguredApprovals,
            true,
            true,
            false,
            false,
        )
        .unwrap();
        assert!(config["mcp_servers"].get("mj-util").is_none());
    }

    #[test]
    fn configure_kimi_util_mcp_independent_registration() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        for role in [Some(mj_core::subagent::SubagentMcpRole::Parent), None] {
            configure_kimi_subagent_mcp(root.path(), "session", &home, role, true).unwrap();
            let config: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join("mcp.json")).unwrap()).unwrap();
            assert_eq!(config["mcpServers"]["mj-util"]["transport"], "stdio");
            assert_eq!(config["mcpServers"]["mj-util"]["runtime_id"], "local");
            assert_eq!(
                config["mcpServers"].get("mj-agents").is_some(),
                role.is_some()
            );
            assert_eq!(
                config["mcpServers"].get("mj-review").is_some(),
                role.is_some()
            );
        }
    }

    #[test]
    fn subscribe_profiles_remove_legacy_registration_and_pass_gate() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        std::fs::write(
            home.join("mcp.json"),
            r#"{"mcpServers":{"mj-claude":{"command":"old"}}}"#,
        )
        .unwrap();
        configure_kimi_subagent_mcp_with_github(root.path(), "session", &home, None, false, true)
            .unwrap();
        let kimi: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("mcp.json")).unwrap()).unwrap();
        assert!(kimi["mcpServers"].get("mj-claude").is_none());
        assert!(
            kimi["mcpServers"]["mj-util"]["args"]
                .as_array()
                .unwrap()
                .contains(&serde_json::json!("--github-subscribe"))
        );
        let mut config: toml::Table =
            toml::from_str("[mcp_servers.mj-claude]\ncommand = 'old'\n").unwrap();
        configure_codex_mcp_servers(
            &mut config,
            &home.join("config.toml"),
            root.path(),
            None,
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            true,
            false,
            true,
            true,
        )
        .unwrap();
        assert!(config["mcp_servers"].get("mj-claude").is_none());
        assert!(
            config["mcp_servers"]["mj-util"]["args"]
                .as_array()
                .unwrap()
                .iter()
                .any(|arg| arg.as_str() == Some("--github-subscribe"))
        );
        config["mcp_servers"]
            .as_table_mut()
            .unwrap()
            .insert("mj-claude".into(), toml::Value::Table(toml::Table::new()));
        configure_codex_mcp_servers(
            &mut config,
            &home.join("config.toml"),
            root.path(),
            None,
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            true,
            false,
            false,
            false,
        )
        .unwrap();
        assert!(config["mcp_servers"].get("mj-claude").is_none());
        assert!(config["mcp_servers"].get("mj-util").is_none());
    }

    // Hard-won: #1473: OpenCode must retain each message before acknowledging the relay lease.
    #[test]
    fn opencode_mailbox_plugin_retains_before_ack_and_deduplicates_retries() {
        use std::os::unix::fs::PermissionsExt;

        let root = tempfile::tempdir().unwrap();
        let mut environment = BTreeMap::from([(
            "OPENCODE_CONFIG_CONTENT".into(),
            "{ // keep user plugins\n\"plugins\": [\"user-plugin\"], \"permissions\": [] }".into(),
        )]);
        configure_opencode_mailbox_hook(root.path(), &mut environment).unwrap();
        let once = environment.clone();
        configure_opencode_mailbox_hook(root.path(), &mut environment).unwrap();
        assert_eq!(environment, once);
        assert!(environment["OPENCODE_CONFIG_CONTENT"].contains("user-plugin"));
        let transport = root.path().join("transport.mjs");
        std::fs::write(
            &transport,
            r##"#!/usr/bin/env node
import { createConnection } from "node:net";
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", chunk => input += chunk);
process.stdin.on("end", () => {
  const connection = createConnection(process.argv.at(-1));
  let reply = "";
  connection.setEncoding("utf8");
  connection.on("connect", () => connection.write(JSON.stringify({
    request_id: "test", protocol_version: 1, request: JSON.parse(input),
  }) + "\n"));
  connection.on("data", chunk => reply += chunk);
  connection.on("end", () => {
    if (reply) process.stdout.write(JSON.stringify(JSON.parse(reply).payload));
    else process.exitCode = 1;
  });
});
"##,
        )
        .unwrap();
        std::fs::set_permissions(&transport, std::fs::Permissions::from_mode(0o755)).unwrap();
        let plugin_path = root.path().join("opencode-mailbox/index.js");
        let script = std::fs::read_to_string(&plugin_path).unwrap().replace(
            &serde_json::to_string(&std::env::current_exe().unwrap()).unwrap(),
            &serde_json::to_string(&transport).unwrap(),
        );
        std::fs::write(&plugin_path, script).unwrap();
        let mut command = std::process::Command::new("node");
        command
            .args(["--input-type=module", "-"])
            .env("MJ_HOOK_PLUGIN", plugin_path)
            .env("MJ_HOOK_SOCKET", root.path().join("control.sock"));
        let output = mj_core::subprocess::run_with_input(
            &mut command,
            br#"
import assert from "node:assert/strict";
import { createServer } from "node:net";
import { pathToFileURL } from "node:url";
const plugin = (await import(pathToFileURL(process.env.MJ_HOOK_PLUGIN))).default;
const retained = new Map();
const first = {key: "oracle", text: "mailbox:" + "\u754c\u{1f680}".repeat(20 * 1024)};
const second = {key: "child", text: "second message"};
let contexts = [first];
let drains = 0;
let acknowledgements = 0;
let rejectRetention = true;
let loseAcknowledgement = true;
const server = createServer(connection => {
  let input = "";
  connection.setEncoding("utf8");
  connection.on("data", chunk => {
    input += chunk;
    if (!input.includes("\n")) return;
    const request = JSON.parse(input.slice(0, input.indexOf("\n")));
    let payload;
    if (request.request.method === "drain_mailbox") {
      drains++;
      payload = {type: "mailbox_drained", data: {lease_id: "lease-" + drains, contexts}};
    } else {
      assert.equal(request.request.method, "ack_mailbox");
      assert.ok(contexts.every(context => [...retained.values()].includes(context.text)),
        "every message must already be retained when the relay is acknowledged");
      acknowledgements++;
      if (loseAcknowledgement) {
        loseAcknowledgement = false;
        connection.end();
        return;
      }
      payload = {type: "mailbox_acknowledged", data: {acknowledged: true}};
    }
    connection.end(JSON.stringify({request_id: request.request_id,
      protocol_version: request.protocol_version, result: "ok", payload}) + "\n");
  });
});
await new Promise(resolve => server.listen(process.env.MJ_HOOK_SOCKET, resolve));
let hook;
let disposed = false;
try {
  const cleanup = await plugin.setup({
    session: {
      get: async ({sessionID}) => ({parentID: sessionID === "native-child" ? "lead" : undefined}),
      synthetic: async ({id, text, delivery, resume}) => {
        assert.equal(delivery, "steer");
        assert.equal(resume, false);
        if (rejectRetention) {
          rejectRetention = false;
          throw new Error("retention failed");
        }
        if (retained.has(id)) assert.equal(retained.get(id), text);
        retained.set(id, text);
      },
    },
    tool: {hook: async (name, callback) => {
      assert.equal(name, "execute.after");
      hook = callback;
      return {dispose: () => {disposed = true}};
    }},
  });
  const event = {sessionID: "lead", status: "completed", result: {content: "tool output", output: {ok: true}}};
  await assert.rejects(hook(event), /retention failed/);
  assert.equal(acknowledgements, 0);
  await assert.rejects(hook(event), /mailbox request exited/);
  assert.equal(retained.size, 1);
  // An expired unacknowledged lease can include newer events on retry.
  contexts = [first, second];
  await hook(event);
  assert.equal(retained.size, 2);
  assert.deepEqual(event.result, {content: "tool output", output: {ok: true}});
  const child = {sessionID: "native-child", status: "completed", result: {content: "child output"}};
  await hook(child);
  assert.equal(drains, 3);
  assert.equal(acknowledgements, 2);
  await cleanup();
  assert.ok(disposed);
} finally {
  await new Promise(resolve => server.close(resolve));
}
console.log("OpenCode durable mailbox bridge passed");
"#,
        )
        .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert_eq!(
            String::from_utf8(output.stdout).unwrap().trim(),
            "OpenCode durable mailbox bridge passed"
        );
    }

    #[test]
    fn a_kimi_reviewer_registers_handback_in_its_private_runtime_profile() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        std::fs::write(
            home.join("mcp.json"),
            br#"{"mcpServers":{"existing":{"command":"keep"}}}"#,
        )
        .unwrap();
        configure_kimi_subagent_mcp(
            root.path(),
            "reviewer",
            &home,
            Some(mj_core::subagent::SubagentMcpRole::Child),
            false,
        )
        .unwrap();
        let config: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("mcp.json")).unwrap()).unwrap();
        assert_eq!(config["mcpServers"]["existing"]["command"], "keep");
        assert!(config["mcpServers"].get("mj-review").is_none());
        let server = &config["mcpServers"]["mj-agents"];
        assert_eq!(server["runtime_id"], "local");
        assert_eq!(server["transport"], "stdio");
        assert_eq!(server["command"], root.path().join("hel").to_str().unwrap());
        assert_eq!(
            server["args"],
            serde_json::json!([
                "worker",
                "subagent-mcp",
                "--socket",
                root.path().join(SUBAGENT_SOCKET),
                "--harness",
                "kimi",
                "--role",
                "child"
            ])
        );
        let outside = tempfile::tempdir().unwrap();
        assert!(
            configure_kimi_subagent_mcp(
                root.path(),
                "reviewer",
                outside.path(),
                Some(mj_core::subagent::SubagentMcpRole::Child),
                false,
            )
            .is_err()
        );
    }

    #[test]
    fn a_kimi_primary_with_review_registers_and_retires_the_review_server() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        let role = mj_core::subagent::SubagentMcpRole::MessageOnly;
        configure_kimi_subagent_mcp(root.path(), "primary", &home, Some(role), true).unwrap();
        let config: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("mcp.json")).unwrap()).unwrap();
        let server = &config["mcpServers"]["mj-review"];
        assert_eq!(server["runtime_id"], "local");
        assert_eq!(server["transport"], "stdio");
        assert_eq!(
            server["args"],
            serde_json::json!([
                "worker",
                "subagent-mcp",
                "--socket",
                root.path().join(SUBAGENT_SOCKET),
                "--harness",
                "kimi",
                "--review-server"
            ])
        );
        // A later launch without review removes the registration again.
        configure_kimi_subagent_mcp(root.path(), "primary", &home, Some(role), false).unwrap();
        let config: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("mcp.json")).unwrap()).unwrap();
        assert!(config["mcpServers"].get("mj-review").is_none());
        assert!(config["mcpServers"].get("mj-agents").is_some());
    }

    use mj_core::subagent::SubagentToolAction;

    // Hard-won: a602a316a: a symlinked data ancestor disabled Claude messaging and native steering.
    #[cfg(unix)]
    #[test]
    fn claude_profile_repair_accepts_symlinked_ancestors_with_different_path_spellings() {
        use mj_core::subagent::SubagentMcpRole;

        let temp = tempfile::tempdir().unwrap();
        let data = temp.path().join("data");
        let alias = temp.path().join("data-link");
        let staged_root = data.join("workers/session");
        std::fs::create_dir_all(staged_root.join("profile")).unwrap();
        std::os::unix::fs::symlink(&data, &alias).unwrap();
        let alias_root = alias.join("workers/session");
        let owner = super::super::WorkerRootOwner::acquire(&alias_root).unwrap();
        let canonical_root = owner.root();

        for (root, home) in [
            (canonical_root, alias_root.join("profile")),
            (alias_root.as_path(), canonical_root.join("profile")),
        ] {
            std::fs::write(home.join(".claude.json"), b"{}").unwrap();
            std::fs::write(home.join("settings.json"), b"{}").unwrap();
            configure_claude_subagent_mcp(
                root,
                "session",
                &home,
                Some(SubagentMcpRole::MessageOnly),
                (true, true),
                true,
                false,
            )
            .unwrap();
            assert!(configure_claude_mailbox_hook(root, "session", &home).unwrap());

            let config: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join(".claude.json")).unwrap()).unwrap();
            assert_eq!(
                config["mcpServers"]["mj-agents"]["command"],
                serde_json::json!(root.join("hel"))
            );
            let settings: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join("settings.json")).unwrap())
                    .unwrap();
            assert_eq!(
                settings["permissions"]["allow"],
                serde_json::json!([
                    "mcp__mj-agents__send_message",
                    "mcp__mj-agents__fetch",
                    "mcp__mj-agents__ask_oracle"
                ])
            );
            let command = settings["hooks"]["PostToolBatch"][0]["hooks"][0]["command"]
                .as_str()
                .unwrap();
            assert!(command.ends_with(&format!(
                "--socket {} --event PostToolBatch",
                mj_core::targets::posix_quote(&root.join("control.sock").to_string_lossy())
            )));
        }
    }

    // Hard-won: 3c8973b87: the check expected <root>/profile/.claude, so it refused every real Claude home and steering was never offered.
    #[test]
    fn claude_mailbox_hook_resolves_the_worker_socket_and_preserves_profile_settings() {
        let worker_root = tempfile::tempdir().unwrap();
        let staged_home = worker_root.path().join("profile");
        std::fs::create_dir_all(&staged_home).unwrap();
        let remote_root = ".local/share/hel/workers/session";
        let path = staged_home.join("settings.json");
        let user_hook = serde_json::json!({
            "hooks": [{"type": "command", "command": "user-hook"}]
        });
        let relative_command = format!(
            "MJOLNIR_MAILBOX_HOOK=1 {} worker mailbox-hook --socket {} --event PostToolBatch",
            mj_core::targets::posix_quote(&format!("{remote_root}/hel")),
            mj_core::targets::posix_quote(&format!("{remote_root}/control.sock"))
        );
        std::fs::write(
            &path,
            serde_json::to_vec(&serde_json::json!({
                "model": "opus",
                "hooks": {
                    "PostToolBatch": [
                        user_hook.clone(),
                        {"hooks": [{
                            "type": "command",
                            "command": relative_command,
                            "timeout": 10
                        }]}
                    ]
                }
            }))
            .unwrap(),
        )
        .unwrap();

        assert!(
            configure_claude_mailbox_hook(worker_root.path(), "session", &staged_home).unwrap()
        );
        let first = std::fs::read(&path).unwrap();
        assert!(
            configure_claude_mailbox_hook(worker_root.path(), "session", &staged_home).unwrap()
        );
        assert_eq!(std::fs::read(&path).unwrap(), first);

        let settings: serde_json::Value = serde_json::from_slice(&first).unwrap();
        assert_eq!(settings["model"], "opus");
        let groups = settings["hooks"]["PostToolBatch"].as_array().unwrap();
        assert_eq!(groups[0], user_hook);
        let mailbox_hooks = groups
            .iter()
            .flat_map(|group| group["hooks"].as_array().into_iter().flatten())
            .filter(|hook| {
                hook["command"]
                    .as_str()
                    .is_some_and(|command| command.starts_with(CLAUDE_MAILBOX_HOOK_MARKER))
            })
            .collect::<Vec<_>>();
        assert_eq!(mailbox_hooks.len(), 1);
        assert_eq!(
            mailbox_hooks[0]["timeout"],
            mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS
        );
        let worker = std::env::current_exe().unwrap();
        let expected_command = format!(
            "{CLAUDE_MAILBOX_HOOK_MARKER}{} worker mailbox-hook --socket {} --event PostToolBatch",
            mj_core::targets::posix_quote(&worker.to_string_lossy()),
            mj_core::targets::posix_quote(
                &worker_root.path().join("control.sock").to_string_lossy()
            )
        );
        assert_eq!(mailbox_hooks[0]["command"], expected_command);

        std::fs::write(&path, br#"{"model":"opus"}"#).unwrap();
        assert!(
            configure_claude_mailbox_hook(worker_root.path(), "session", &staged_home).unwrap()
        );
        let repaired: serde_json::Value =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert_eq!(repaired["model"], "opus");
        assert!(
            repaired["hooks"]["PostToolBatch"][0]["hooks"][0]["command"]
                .as_str()
                .unwrap()
                .starts_with(CLAUDE_MAILBOX_HOOK_MARKER)
        );

        // An earlier local session ran from the person's own home, and its
        // staged path links there. Neither path may be edited.
        let source_home = tempfile::tempdir().unwrap();
        let source_settings = source_home.path().join("settings.json");
        std::fs::write(&source_settings, br#"{"user":"source"}"#).unwrap();
        let legacy_root = tempfile::tempdir().unwrap();
        let linked_home = legacy_root.path().join("profile");
        std::os::unix::fs::symlink(source_home.path(), &linked_home).unwrap();
        for home in [source_home.path(), linked_home.as_path()] {
            assert!(!configure_claude_mailbox_hook(legacy_root.path(), "session", home).unwrap());
        }
        assert_eq!(
            std::fs::read(source_settings).unwrap(),
            br#"{"user":"source"}"#
        );
    }

    // Hard-won: 3c8973b87: a remote profile outside the worker root kept its home-relative hook command.
    #[test]
    fn claude_mailbox_hook_repairs_a_remote_profile_outside_the_worker_root() {
        let login = tempfile::tempdir().unwrap();
        let root = login.path().join(".local/share/hel/workers/worker-7");
        let home = login.path().join(".local/share/hel/profiles/session-7");
        std::fs::create_dir_all(&root).unwrap();
        std::fs::create_dir_all(&home).unwrap();
        // The controller wrote a home-relative command, which Claude would
        // run from the checkout.
        std::fs::write(
            home.join("settings.json"),
            br#"{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 '.local/share/hel/workers/worker-7/hel' worker mailbox-hook"}]}]}}"#,
        )
        .unwrap();

        assert!(configure_claude_mailbox_hook(&root, "session-7", &home).unwrap());
        let settings: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("settings.json")).unwrap()).unwrap();
        let command = settings["hooks"]["PostToolBatch"][0]["hooks"][0]["command"]
            .as_str()
            .unwrap();
        let socket = root.join("control.sock");
        assert!(command.ends_with(&format!(
            "--socket {} --event PostToolBatch",
            mj_core::targets::posix_quote(&socket.to_string_lossy())
        )));

        // Another session's profile, or one that is not under `profiles`, is
        // not this session's.
        assert!(!configure_claude_mailbox_hook(&root, "session-8", &home).unwrap());
        let elsewhere = login.path().join("session-7");
        std::fs::create_dir(&elsewhere).unwrap();
        assert!(!configure_claude_mailbox_hook(&root, "session-7", &elsewhere).unwrap());
    }

    #[test]
    fn claude_child_settings_exclude_the_default_instructions_and_drop_noise_once() {
        let login = tempfile::tempdir().unwrap();
        let root = login.path().join("worker");
        let home = root.join("profile");
        std::fs::create_dir_all(&home).unwrap();
        std::fs::write(
            home.join("settings.json"),
            br#"{"model":"opus","claudeMdExcludes":["/work/CLAUDE.md"],"promptSuggestionEnabled":true,"outputStyle":"Explanatory"}"#,
        )
        .unwrap();

        for _ in 0..2 {
            exclude_default_claude_instructions(&root, "session", &home, Some(login.path()))
                .unwrap();
            configure_claude_subagent_settings(&root, "session", &home).unwrap();
        }
        let settings: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("settings.json")).unwrap()).unwrap();
        assert_eq!(
            settings,
            serde_json::json!({
                "model": "opus",
                "claudeMdExcludes": [
                    "/work/CLAUDE.md",
                    login.path().join(".claude/CLAUDE.md"),
                ],
                // The child overrides the person's explicit setting.
                "promptSuggestionEnabled": false,
                "disableClaudeAiConnectors": true,
                "outputStyle": "Concise",
            })
        );

        // A home that is not this session's staged profile is never edited.
        let own = login.path().join(".claude");
        std::fs::create_dir_all(&own).unwrap();
        exclude_default_claude_instructions(&root, "session", &own, Some(login.path())).unwrap();
        configure_claude_subagent_settings(&root, "session", &own).unwrap();
        assert!(!own.join("settings.json").exists());
    }

    // Hard-won: #1302: a nested staging link allowed writes to the source profile.
    #[test]
    fn claude_mailbox_repair_rejects_nested_symlinks() {
        let root = tempfile::tempdir().unwrap();
        let outside = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::os::unix::fs::symlink(outside.path(), &home).unwrap();
        let path = outside.path().join("settings.json");
        // Check both missing hooks and a hook that the startup repair would refresh.
        for settings in [br#"{}"#.as_slice(), br#"{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 old"}]}]}}"#.as_slice()] {
            std::fs::write(&path, settings).unwrap();
            assert!(!configure_claude_mailbox_hook(root.path(), "session", &home).unwrap());
            assert_eq!(std::fs::read(&path).unwrap(), settings);
        }
        std::fs::remove_file(&home).unwrap();
        std::fs::create_dir(&home).unwrap();
        std::os::unix::fs::symlink(&path, home.join("settings.json")).unwrap();
        let before = std::fs::read(&path).unwrap();
        assert!(!configure_claude_mailbox_hook(root.path(), "session", &home).unwrap());
        assert_eq!(std::fs::read(&path).unwrap(), before);

        // A root that is itself a link stays unsafe, even when the home is
        // spelled through the real directory. Unrelated profiles stay unsafe.
        std::fs::remove_file(home.join("settings.json")).unwrap();
        let linked_root = outside.path().join("worker-link");
        std::os::unix::fs::symlink(root.path(), &linked_root).unwrap();
        let unrelated_home = outside.path().join("profile");
        std::fs::create_dir(&unrelated_home).unwrap();
        for (root, home) in [
            (linked_root.as_path(), home.clone()),
            (linked_root.as_path(), linked_root.join("profile")),
            (root.path(), unrelated_home),
        ] {
            for name in ["settings.json", ".claude.json"] {
                std::fs::write(home.join(name), b"{}").unwrap();
            }
            assert!(!configure_claude_mailbox_hook(root, "session", &home).unwrap());
            configure_claude_subagent_mcp(
                root,
                "session",
                &home,
                Some(mj_core::subagent::SubagentMcpRole::MessageOnly),
                (true, true),
                true,
                false,
            )
            .unwrap();
            for name in ["settings.json", ".claude.json"] {
                assert_eq!(std::fs::read(home.join(name)).unwrap(), b"{}");
            }
        }
    }

    #[test]
    fn codex_thread_mailbox_hook_preserves_overrides_and_trusts_only_its_handler() {
        let worker_root = tempfile::tempdir().unwrap();
        let user_hook = serde_json::json!({
            "hooks": [{"type": "command", "command": "user-hook"}]
        });
        let mut environment = BTreeMap::from([(
            CODEX_CONFIG_ENV.to_owned(),
            serde_json::json!({
                "model": "session-model",
                "hooks": {"PostToolUse": [user_hook.clone()]}
            })
            .to_string(),
        )]);

        configure_codex_mailbox_hook(worker_root.path(), &mut environment).unwrap();
        let first = environment[CODEX_CONFIG_ENV].clone();
        configure_codex_mailbox_hook(worker_root.path(), &mut environment).unwrap();
        assert_eq!(environment[CODEX_CONFIG_ENV], first);

        let config: serde_json::Value = serde_json::from_str(&first).unwrap();
        assert_eq!(config["model"], "session-model");
        let groups = config["hooks"]["PostToolUse"].as_array().unwrap();
        assert_eq!(groups[0], user_hook);
        assert_eq!(groups.len(), 2);
        let hook = &groups[1]["hooks"][0];
        assert_eq!(hook["type"], "command");
        assert_eq!(hook["timeout"], mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS);
        let worker = std::env::current_exe().unwrap();
        let socket = worker_root.path().join("control.sock");
        let expected_command = format!(
            "{CODEX_MAILBOX_HOOK_MARKER}{} worker mailbox-hook --socket {} --event PostToolUse",
            mj_core::targets::posix_quote(&worker.to_string_lossy()),
            mj_core::targets::posix_quote(&socket.to_string_lossy())
        );
        assert_eq!(hook["command"], expected_command);
        let expected_hash = codex_mailbox_hook_hash(&expected_command).unwrap();
        let state = &config["hooks"]["state"]["/<session-flags>/config.toml:post_tool_use:1:0"];
        assert_eq!(state["enabled"], true);
        assert_eq!(state["trusted_hash"], expected_hash);
        assert_eq!(config["hooks"]["state"].as_object().unwrap().len(), 1);
        assert!(config.get("bypass_hook_trust").is_none());
    }

    #[test]
    fn mailbox_hooks_replace_old_handlers_and_preserve_user_handlers() {
        let claude_root = tempfile::tempdir().unwrap();
        let claude_home = claude_root.path().join("profile");
        std::fs::create_dir_all(&claude_home).unwrap();
        let claude_settings_path = claude_home.join("settings.json");
        std::fs::write(
            &claude_settings_path,
            serde_json::to_vec(&serde_json::json!({
                "hooks": {"PostToolBatch": [{"hooks": [
                    {"type": "command", "command": "user-hook"},
                    {"type": "command", "command": "MJOLNIR_MAILBOX_HOOK=1 old-worker worker mailbox-hook"}
                ]}]}
            }))
            .unwrap(),
        )
        .unwrap();
        configure_claude_mailbox_hook(claude_root.path(), "session", &claude_home).unwrap();
        let claude: serde_json::Value =
            serde_json::from_slice(&std::fs::read(claude_settings_path).unwrap()).unwrap();
        let claude_hooks = claude["hooks"]["PostToolBatch"][0]["hooks"]
            .as_array()
            .unwrap();
        assert_eq!(claude_hooks.len(), 2);
        assert_eq!(claude_hooks[0]["command"], "user-hook");
        assert!(
            claude_hooks[1]["command"]
                .as_str()
                .unwrap()
                .starts_with(CLAUDE_MAILBOX_HOOK_MARKER)
        );

        let codex_root = tempfile::tempdir().unwrap();
        let user_hook = serde_json::json!({
            "hooks": [{"type": "command", "command": "user-hook"}]
        });
        let mut environment = BTreeMap::from([(
            CODEX_CONFIG_ENV.to_owned(),
            serde_json::json!({
                "hooks": {
                    "PostToolUse": [user_hook.clone(), {"hooks": [
                        {"type": "command", "command": "MJOLNIR_MAILBOX_HOOK=1 old-worker worker mailbox-hook"}
                    ]}],
                    "state": {
                        "/<session-flags>/config.toml:post_tool_use:1:0": {"enabled": true}
                    }
                }
            })
            .to_string(),
        )]);
        configure_codex_mailbox_hook(codex_root.path(), &mut environment).unwrap();
        let codex: serde_json::Value =
            serde_json::from_str(&environment[CODEX_CONFIG_ENV]).unwrap();
        let groups = codex["hooks"]["PostToolUse"].as_array().unwrap();
        assert_eq!(groups.len(), 2);
        assert_eq!(groups[0], user_hook);
        assert!(
            groups[1]["hooks"][0]["command"]
                .as_str()
                .unwrap()
                .starts_with(CODEX_MAILBOX_HOOK_MARKER)
        );
        assert_eq!(codex["hooks"]["state"].as_object().unwrap().len(), 1);
    }

    #[tokio::test]
    async fn claude_delegation_launches_from_a_checkout_after_remote_profile_repair() {
        use mj_core::subagent::SubagentMcpRole;
        use std::os::unix::fs::PermissionsExt;

        for (role, old_root) in [
            (SubagentMcpRole::Parent, ".local/share/hel/profiles/session"),
            (SubagentMcpRole::Parent, ".local/share/hel/workers/session"),
            (SubagentMcpRole::Child, "/previous-target/workers/session"),
            (
                SubagentMcpRole::MessageOnly,
                "/previous-target/workers/session",
            ),
        ] {
            let temp = tempfile::tempdir_in("/tmp").expect("short sub-agent socket directory");
            let root = temp.path().join("worker with spaces");
            let home = root.join("profile");
            let checkout = temp.path().join("checkout");
            for directory in [&root, &home, &checkout] {
                std::fs::create_dir(directory).unwrap();
            }
            let worker = root.join("hel");
            std::fs::write(
                &worker,
                r#"#!/usr/bin/env python3
import socket, sys
assert sys.argv[1:3] == ['worker', 'subagent-mcp']
assert sys.argv[sys.argv.index('--harness') + 1] == 'claude'
with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
    connection.connect(sys.argv[sys.argv.index('--socket') + 1])
    assert connection.recv(64) == b'connected'
print(sys.argv[sys.argv.index('--role') + 1])
"#,
            )
            .unwrap();
            std::fs::set_permissions(&worker, std::fs::Permissions::from_mode(0o700)).unwrap();
            // A registration an earlier controller staged with home-relative
            // paths from another target.
            let original = serde_json::json!({
                "userSetting": "retained",
                "mcpServers": {
                    "user-server": {"command": "user-tool"},
                    "mj-agents": {
                        "type": "stdio",
                        "alwaysLoad": true,
                        "command": Path::new(old_root).join("hel"),
                        "args": ["worker", "subagent-mcp", "--socket",
                                 Path::new(old_root).join(SUBAGENT_SOCKET),
                                 "--harness", "claude", "--role", "parent"]
                    }
                }
            });
            let path = home.join(".claude.json");
            std::fs::write(&path, serde_json::to_vec(&original).unwrap()).unwrap();
            let configure = || {
                configure_claude_subagent_mcp(
                    &root,
                    "session",
                    &home,
                    Some(role),
                    (true, true),
                    true,
                    false,
                )
            };
            configure().unwrap();
            let first = std::fs::read(&path).unwrap();
            configure().unwrap();
            assert_eq!(std::fs::read(&path).unwrap(), first);
            let config: serde_json::Value = serde_json::from_slice(&first).unwrap();
            assert_eq!(config["userSetting"], original["userSetting"]);
            assert_eq!(
                config["mcpServers"]["user-server"],
                original["mcpServers"]["user-server"]
            );
            let server = &config["mcpServers"]["mj-agents"];
            assert_eq!(server["alwaysLoad"], true);
            let socket = UnixListener::bind(root.join(SUBAGENT_SOCKET)).unwrap();
            let mut command = tokio::process::Command::new(server["command"].as_str().unwrap());
            command
                .args(
                    server["args"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(|arg| arg.as_str().unwrap()),
                )
                .current_dir(&checkout);
            let (output, ()) = tokio::join!(
                mj_core::subprocess::run_bounded(&mut command, 64 * 1024, Duration::from_secs(10)),
                async {
                    let (mut connection, _) =
                        tokio::time::timeout(Duration::from_secs(10), socket.accept())
                            .await
                            .unwrap()
                            .unwrap();
                    connection.write_all(b"connected").await.unwrap();
                }
            );
            let output = output.unwrap();
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stderr)
            );
            assert_eq!(String::from_utf8(output.stdout).unwrap().trim(), role.id());
        }
    }

    #[test]
    fn configured_mcp_servers_replace_only_the_entries_mjolnir_wrote() {
        use mj_core::config::HarnessKind;
        use mj_core::worker_launch::ReviewMcpServer;
        let server = |name: &str| ReviewMcpServer {
            name: name.into(),
            command: "npx".into(),
            args: vec!["-y".into()],
            env: BTreeMap::from([("MCP_KEY".into(), "value".into())]),
        };
        for (harness, file) in [
            (HarnessKind::Claude, ".claude.json"),
            (HarnessKind::Kimi, "mcp.json"),
        ] {
            let root = tempfile::tempdir().unwrap();
            let home = root.path().join("profile");
            std::fs::create_dir(&home).unwrap();
            std::fs::write(
                home.join(file),
                br#"{"mcpServers":{"person":{"command":"keep"}}}"#,
            )
            .unwrap();
            configure_extra_mcp_profile(
                root.path(),
                "session",
                &home,
                harness,
                &[server("context7")],
            )
            .unwrap();
            let config: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join(file)).unwrap()).unwrap();
            assert_eq!(config["mcpServers"]["person"]["command"], "keep");
            assert_eq!(config["mcpServers"]["context7"]["command"], "npx");
            assert_eq!(config["mcpServers"]["context7"]["env"]["MCP_KEY"], "value");
            if harness == HarnessKind::Kimi {
                assert_eq!(config["mcpServers"]["context7"]["transport"], "stdio");
                assert_eq!(config["mcpServers"]["context7"]["runtime_id"], "local");
            } else {
                assert_eq!(config["mcpServers"]["context7"]["type"], "stdio");
            }

            // A later configuration replaces the record instead of leaving
            // the removed server behind, and the person's entry survives.
            configure_extra_mcp_profile(
                root.path(),
                "session",
                &home,
                harness,
                &[server("playwright")],
            )
            .unwrap();
            let config: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join(file)).unwrap()).unwrap();
            assert!(config["mcpServers"].get("context7").is_none(), "{config}");
            assert_eq!(config["mcpServers"]["playwright"]["command"], "npx");
            assert_eq!(config["mcpServers"]["person"]["command"], "keep");

            configure_extra_mcp_profile(root.path(), "session", &home, harness, &[]).unwrap();
            let config: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join(file)).unwrap()).unwrap();
            assert_eq!(config["mcpServers"].as_object().unwrap().len(), 1);
            assert_eq!(config["mcpServers"]["person"]["command"], "keep");
        }
    }

    // Hard-won: adc0d368: an upgraded worker failed preparation on a profile staged without the message-only server.
    // Hard-won: f9a3130c: a profile staged before message-only sessions kept no send_message through every upgrade.
    #[test]
    fn a_message_only_session_gets_send_message_on_a_profile_staged_without_it() {
        use mj_core::subagent::SubagentMcpRole;
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        // What a controller from before message-only sessions staged: other
        // servers, no `mj-agents`, and no rule for it.
        let path = home.join(".claude.json");
        std::fs::write(&path, br#"{"mcpServers":{"other":{"command":"x"}}}"#).unwrap();
        configure_claude_subagent_mcp(
            root.path(),
            "session",
            &home,
            Some(SubagentMcpRole::MessageOnly),
            (true, true),
            true,
            false,
        )
        .unwrap();
        let config: serde_json::Value =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert_eq!(config["mcpServers"]["other"]["command"], "x");
        let args = config["mcpServers"]["mj-agents"]["args"]
            .as_array()
            .unwrap();
        let role = args.iter().position(|arg| arg == "--role").unwrap() + 1;
        assert_eq!(args[role], "message_only");
        let settings: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("settings.json")).unwrap()).unwrap();
        assert_eq!(
            settings["permissions"]["allow"],
            serde_json::json!([
                "mcp__mj-agents__send_message",
                "mcp__mj-agents__fetch",
                "mcp__mj-agents__ask_oracle"
            ])
        );

        // Losing the role removes the server; the person's servers stay.
        configure_claude_subagent_mcp(
            root.path(),
            "session",
            &home,
            None,
            (true, true),
            true,
            false,
        )
        .unwrap();
        let config: serde_json::Value =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert!(config["mcpServers"].get("mj-agents").is_none());
        assert_eq!(config["mcpServers"]["other"]["command"], "x");

        // A session with no role writes nothing it did not already have.
        let bare = tempfile::tempdir().unwrap();
        let bare_home = bare.path().join("profile");
        std::fs::create_dir(&bare_home).unwrap();
        configure_claude_subagent_mcp(
            bare.path(),
            "session",
            &bare_home,
            None,
            (true, true),
            true,
            false,
        )
        .unwrap();
        assert!(!bare_home.join(".claude.json").exists());
        assert!(!bare_home.join("settings.json").exists());
    }

    /// Launch finding R11-1: a Claude child on a model without Auto mode ran
    /// in Accept edits, and Claude asked a person before it would run the
    /// child's own `handback`, so the child could not report without one. The
    /// settings allow every tool the role's `mj-agents` server lists, whatever
    /// the mode, and keep the person's own settings and rules.
    // Hard-won: 91244ea: a Claude child asked the person for permission before its own handback
    #[test]
    fn the_claude_profile_allows_its_own_sub_agent_tools() {
        use mj_core::subagent::SubagentMcpRole;
        let profile = || {
            let root = tempfile::tempdir().unwrap();
            std::fs::create_dir(root.path().join("profile")).unwrap();
            root
        };
        let configure = |root: &tempfile::TempDir, role, subtle| {
            let home = root.path().join("profile");
            configure_claude_subagent_mcp(
                root.path(),
                "session",
                &home,
                Some(role),
                (true, true),
                subtle,
                false,
            )
            .unwrap();
            let settings: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join("settings.json")).unwrap())
                    .unwrap();
            let config: serde_json::Value =
                serde_json::from_slice(&std::fs::read(home.join(".claude.json")).unwrap()).unwrap();
            let allow: Vec<String> = settings["permissions"]["allow"]
                .as_array()
                .unwrap()
                .iter()
                .map(|rule| rule.as_str().unwrap().to_owned())
                .collect();
            (settings, config, allow)
        };

        // Children can hand back and fetch without asking the person.
        let root = profile();
        std::fs::write(
            root.path().join("profile/settings.json"),
            r#"{"model":"opus","permissions":{"allow":["Bash(ls:*)"],"deny":["WebFetch"]}}"#,
        )
        .unwrap();
        let (settings, _, allow) = configure(&root, SubagentMcpRole::Child, true);
        assert_eq!(
            allow,
            [
                "Bash(ls:*)",
                "mcp__mj-agents__handback",
                "mcp__mj-agents__fetch",
                "mcp__mj-agents__send_message"
            ]
        );
        assert_eq!(
            settings["permissions"]["deny"],
            serde_json::json!(["WebFetch"])
        );
        assert_eq!(settings["model"], "opus");

        // A parent delegates without asking; a rule the person already has is
        // kept once, in its place.
        let root = profile();
        std::fs::write(
            root.path().join("profile/settings.json"),
            r#"{"permissions":{"allow":["mcp__mj-agents__wait"]}}"#,
        )
        .unwrap();
        let (_, config, allow) = configure(&root, SubagentMcpRole::Parent, true);
        assert!(
            !config["mcpServers"]["mj-agents"]["args"]
                .as_array()
                .unwrap()
                .contains(&serde_json::json!("--subtle-subagents")),
            "the default stays off the command line"
        );
        assert_eq!(allow[0], "mcp__mj-agents__wait");
        assert_eq!(
            allow
                .iter()
                .filter(|rule| *rule == "mcp__mj-agents__wait")
                .count(),
            1,
            "{allow:?}"
        );
        for tool in [
            "spawn_worker",
            "spawn_orchestrator",
            "list_agents",
            "list_targets",
            "send_message",
            "close",
            "fetch",
        ] {
            assert!(
                allow.contains(&format!("mcp__mj-agents__{tool}")),
                "{tool}: {allow:?}"
            );
        }
        assert!(
            !allow.iter().any(|rule| rule.ends_with("__handback")),
            "a parent has no handback: {allow:?}"
        );

        // With only the straightforward type configured, the parent's server
        // is told so and offers no task type.
        let root = profile();
        let (_, config, _) = configure(&root, SubagentMcpRole::Parent, false);
        let args = config["mcpServers"]["mj-agents"]["args"]
            .as_array()
            .unwrap();
        assert_eq!(
            args[args.len() - 2..],
            [
                serde_json::json!("--subtle-subagents"),
                serde_json::json!("false")
            ]
        );
    }

    // Hard-won: 5fc951f2e: skipped shared-home registration must report tools unavailable.
    #[cfg(unix)]
    #[test]
    fn the_claude_registration_never_edits_a_profile_that_may_be_the_persons_own() {
        use mj_core::subagent::SubagentMcpRole;
        let root = tempfile::tempdir().unwrap();
        let own = tempfile::tempdir().unwrap();
        std::fs::write(own.path().join(".claude.json"), b"{}").unwrap();
        // An earlier local session linked its profile to the person's home.
        std::os::unix::fs::symlink(own.path(), root.path().join("profile")).unwrap();
        let home = root.path().join("profile");
        for role in [SubagentMcpRole::Parent, SubagentMcpRole::Child] {
            assert!(
                configure_claude_subagent_mcp(
                    root.path(),
                    "session",
                    &home,
                    Some(role),
                    (true, true),
                    true,
                    false
                )
                .is_err(),
                "{role:?} cannot start without its tools"
            );
        }
        assert!(
            !configure_claude_subagent_mcp(
                root.path(),
                "session",
                &home,
                Some(SubagentMcpRole::MessageOnly),
                (true, true),
                true,
                false,
            )
            .unwrap()
        );
        assert_eq!(
            std::fs::read(own.path().join(".claude.json")).unwrap(),
            b"{}"
        );
        assert!(!own.path().join("settings.json").exists());

        // Invalid JSON in a private profile is reported, not replaced.
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        for broken in ["{", "[]", r#"{"mcpServers":[]}"#] {
            std::fs::write(home.join(".claude.json"), broken).unwrap();
            assert!(
                configure_claude_subagent_mcp(
                    root.path(),
                    "session",
                    &home,
                    Some(SubagentMcpRole::MessageOnly),
                    (true, true),
                    true,
                    false
                )
                .is_err()
            );
            assert_eq!(
                std::fs::read_to_string(home.join(".claude.json")).unwrap(),
                broken
            );
        }
    }

    // Hard-won: #1287: direct exposure still allowed blocking waits inside code-mode exec cells.
    #[test]
    fn codex_delegation_profile_preserves_other_servers_and_handles_upgrades_and_disable() {
        use mj_core::config::ExecutionPolicy;
        use mj_core::subagent::SubagentMcpRole;
        for role in [
            SubagentMcpRole::Parent,
            SubagentMcpRole::Parent,
            SubagentMcpRole::MessageOnly,
            SubagentMcpRole::Child,
        ] {
            for policy in [
                ExecutionPolicy::ConfiguredApprovals,
                ExecutionPolicy::Unconstrained,
            ] {
                let root = tempfile::tempdir().unwrap();
                let home = root.path().join("profile");
                std::fs::create_dir(&home).unwrap();
                let path = home.join("config.toml");
                let rules = home.join("rules");
                std::fs::create_dir(&rules).unwrap();
                let user_rule = "prefix_rule(pattern=[\"git\"], decision=\"prompt\")\n";
                std::fs::write(rules.join("user.rules"), user_rule).unwrap();
                let original = r#"
model = "parent-model"
[features]
hooks = true
apps = true
[features.code_mode]
enabled = false
excluded_tool_namespaces = ["mcp__user_hidden"]
direct_only_tool_namespaces = ["mcp__user_direct"]
[mcp_servers.user-server]
command = "user-tool"
omit_tools_from = ["direct"]
[mcp_servers.mj-agents]
url = "https://obsolete.invalid"
enabled = false
"#;
                std::fs::write(&path, original).unwrap();
                let worker = std::env::current_exe().unwrap();
                let socket = root.path().join(SUBAGENT_SOCKET);
                assert!(configure_codex_mcp(root.path(), &home, Some(role), policy).unwrap());
                let first = std::fs::read_to_string(&path).unwrap();
                assert!(configure_codex_mcp(root.path(), &home, Some(role), policy).unwrap());
                assert_eq!(std::fs::read_to_string(&path).unwrap(), first);
                assert_eq!(
                    std::fs::read_to_string(rules.join("user.rules")).unwrap(),
                    user_rule
                );
                let config: toml::Value = toml::from_str(&first).unwrap();
                let original: toml::Value = toml::from_str(original).unwrap();
                assert_eq!(config["model"], original["model"]);
                assert_eq!(config["features"]["hooks"], original["features"]["hooks"]);
                // A top-level session keeps the user's features.
                assert_eq!(config["features"]["apps"].as_bool(), Some(true));
                assert!(config["features"].get("plugins").is_none());
                let code_mode = &config["features"]["code_mode"];
                assert_eq!(code_mode["enabled"].as_bool(), Some(false));
                assert_eq!(
                    code_mode["excluded_tool_namespaces"],
                    original["features"]["code_mode"]["excluded_tool_namespaces"]
                );
                assert_eq!(
                    code_mode["direct_only_tool_namespaces"].as_array().unwrap(),
                    &vec![
                        toml::Value::String("mcp__user_direct".into()),
                        toml::Value::String("mcp__mj_agents".into())
                    ]
                );
                assert_eq!(
                    config["mcp_servers"]["user-server"],
                    original["mcp_servers"]["user-server"]
                );
                let server = &config["mcp_servers"]["mj-agents"];
                assert_eq!(server["command"].as_str(), worker.to_str());
                assert_eq!(
                    server["omit_tools_from"].as_array().unwrap(),
                    &vec![toml::Value::String("deferred".into())]
                );
                assert!(server.get("url").is_none());
                assert!(server.get("enabled").is_none());
                let args: Vec<_> = server["args"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|arg| arg.as_str().unwrap())
                    .collect();
                assert_eq!(
                    args,
                    [
                        "worker",
                        "subagent-mcp",
                        "--socket",
                        socket.to_str().unwrap(),
                        "--harness",
                        "codex",
                        "--role",
                        role.id()
                    ]
                );
                assert_eq!(
                    server
                        .get("default_tools_approval_mode")
                        .and_then(toml::Value::as_str),
                    (policy == ExecutionPolicy::ConfiguredApprovals).then_some("approve")
                );
                if role == SubagentMcpRole::Child {
                    let child = || {
                        configure_codex_mcp_profile(
                            root.path(),
                            "",
                            &home,
                            Some(role),
                            policy,
                            true,
                            false,
                            true,
                            false,
                            false,
                            None,
                        )
                        .unwrap()
                    };
                    assert!(child());
                    let staged = std::fs::read_to_string(&path).unwrap();
                    assert!(child());
                    assert_eq!(std::fs::read_to_string(&path).unwrap(), staged);
                    let config: toml::Value = toml::from_str(&staged).unwrap();
                    // The child overrides even the user's explicit setting.
                    for feature in CODEX_SUBAGENT_DISABLED_FEATURES {
                        assert_eq!(config["features"][feature].as_bool(), Some(false));
                    }
                    assert_eq!(config["features"]["hooks"].as_bool(), Some(true));
                    assert_eq!(
                        config["mcp_servers"]["user-server"],
                        original["mcp_servers"]["user-server"]
                    );
                }
                assert!(configure_codex_mcp(root.path(), &home, None, policy).unwrap());
                let disabled: toml::Value =
                    toml::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
                assert!(disabled["mcp_servers"].get("mj-agents").is_none());
                assert_eq!(
                    std::fs::read_to_string(rules.join("user.rules")).unwrap(),
                    user_rule
                );
                assert_eq!(
                    disabled["mcp_servers"]["user-server"],
                    original["mcp_servers"]["user-server"]
                );
            }
        }
    }

    #[test]
    fn codex_delegation_profile_handles_missing_and_invalid_configuration() {
        use mj_core::config::ExecutionPolicy;
        use mj_core::subagent::SubagentMcpRole;
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        let path = home.join("config.toml");
        let configure =
            |role| configure_codex_mcp(root.path(), &home, role, ExecutionPolicy::Unconstrained);
        configure(None).unwrap();
        assert!(!path.exists());
        configure(Some(SubagentMcpRole::Child)).unwrap();
        let config: toml::Value = toml::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(
            config["mcp_servers"]["mj-agents"]["omit_tools_from"][0].as_str(),
            Some("deferred")
        );
        assert_eq!(
            config["features"]["code_mode"]["direct_only_tool_namespaces"][0].as_str(),
            Some("mcp__mj_agents")
        );
        for enabled in [false, true] {
            std::fs::write(&path, format!("[features]\ncode_mode = {enabled}\n")).unwrap();
            configure(Some(SubagentMcpRole::Parent)).unwrap();
            let config: toml::Value =
                toml::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
            assert_eq!(
                config["features"]["code_mode"]["enabled"].as_bool(),
                Some(enabled)
            );
            assert_eq!(
                config["features"]["code_mode"]["direct_only_tool_namespaces"][0].as_str(),
                Some("mcp__mj_agents")
            );
        }
        for broken in [
            "[",
            "mcp_servers = 3",
            "features = 3",
            "[features]\ncode_mode = 3",
            "[features.code_mode]\ndirect_only_tool_namespaces = 3",
        ] {
            std::fs::write(&path, broken).unwrap();
            assert!(configure(Some(SubagentMcpRole::Parent)).is_err());
            assert_eq!(std::fs::read_to_string(&path).unwrap(), broken);
        }
        let remote = root.path().join("profiles/session");
        std::fs::create_dir_all(&remote).unwrap();
        for policy in [
            ExecutionPolicy::ConfiguredApprovals,
            ExecutionPolicy::Unconstrained,
        ] {
            for role in [
                None,
                Some(SubagentMcpRole::Parent),
                Some(SubagentMcpRole::MessageOnly),
                Some(SubagentMcpRole::Child),
            ] {
                assert!(
                    configure_codex_mcp_profile(
                        root.path(),
                        "session",
                        &remote,
                        role,
                        policy,
                        true,
                        false,
                        false,
                        false,
                        false,
                        None,
                    )
                    .unwrap()
                );
            }
        }
        assert!(
            !configure_codex_mcp_profile(
                root.path(),
                "different-session",
                &remote,
                None,
                ExecutionPolicy::ConfiguredApprovals,
                true,
                false,
                false,
                false,
                false,
                None,
            )
            .unwrap()
        );
    }

    // Hard-won: a602a316a5: a linked profiles parent let private-profile writes reach a source profile.
    #[test]
    fn legacy_codex_homes_stay_on_acp_without_writing_the_users_profile() {
        use mj_core::config::ExecutionPolicy;
        use mj_core::subagent::SubagentMcpRole;
        let root = tempfile::tempdir().unwrap();
        let source = tempfile::tempdir().unwrap();
        let path = source.path().join("config.toml");
        let original = "model = \"original\"\n";
        std::fs::write(&path, original).unwrap();
        let configure = |home: &Path, role| {
            configure_codex_mcp(
                root.path(),
                home,
                role,
                ExecutionPolicy::ConfiguredApprovals,
            )
        };
        assert!(!configure(source.path(), Some(SubagentMcpRole::Parent)).unwrap());
        let staged = root.path().join("profile");
        std::os::unix::fs::symlink(source.path(), &staged).unwrap();
        for home in [source.path(), staged.as_path()] {
            for role in [
                Some(SubagentMcpRole::Parent),
                Some(SubagentMcpRole::Child),
                None,
            ] {
                assert!(!configure(home, role).unwrap());
                assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
                assert!(!source.path().join("rules").exists());
            }
        }
        std::fs::remove_file(&staged).unwrap();
        std::fs::create_dir(&staged).unwrap();
        assert!(!configure(source.path(), Some(SubagentMcpRole::Parent)).unwrap());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
        assert!(configure(&staged, Some(SubagentMcpRole::Parent)).unwrap());
        assert!(staged.join("config.toml").is_file());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), original);
        assert!(!source.path().join("rules").exists());

        let source_session = source.path().join("session");
        std::fs::create_dir(&source_session).unwrap();
        let source_config = source_session.join("config.toml");
        std::fs::write(&source_config, original).unwrap();
        let profiles = root.path().join("profiles");
        std::os::unix::fs::symlink(source.path(), &profiles).unwrap();
        let remote_home = profiles.join("session");
        for role in [
            None,
            Some(SubagentMcpRole::Parent),
            Some(SubagentMcpRole::Child),
        ] {
            assert!(!private_staged_home(root.path(), "session", &remote_home));
            assert!(
                !configure_codex_mcp_profile(
                    root.path(),
                    "session",
                    &remote_home,
                    role,
                    ExecutionPolicy::ConfiguredApprovals,
                    true,
                    false,
                    false,
                    false,
                    false,
                    None,
                )
                .unwrap()
            );
            assert_eq!(std::fs::read_to_string(&source_config).unwrap(), original);
            assert!(!source_session.join("rules").exists());
        }

        // A link above the real profiles directory still names a private home.
        std::fs::remove_file(&profiles).unwrap();
        std::fs::create_dir_all(&remote_home).unwrap();
        let ancestor = source.path().join("worker-alias");
        std::os::unix::fs::symlink(root.path(), &ancestor).unwrap();
        assert!(private_staged_home(
            root.path(),
            "session",
            &ancestor.join("profiles/session")
        ));
    }

    fn request(id: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::ListAgents,
        }
    }

    fn spawn_request(id: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::Spawn {
                spawn_worktree: None,
                no_github_credentials: false,
                task_name: "upgrade-probe".into(),
                instructions: "do the work".into(),
                task_type: mj_core::subagent::SubagentTaskType::default(),
                working_directory: PathBuf::new(),
                context: None,
                files: Vec::new(),
            },
        }
    }

    #[test]
    fn closed_mutation_admission_rejects_changes_but_keeps_observations_open() {
        let root = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(root.path()).unwrap();
        assert!(endpoint.state.lock().unwrap().mutating_admission_open);
        endpoint.set_mutating_admission(false).unwrap();
        let reopened = SubagentEndpoint::open(root.path()).unwrap();
        assert!(!reopened.state.lock().unwrap().mutating_admission_open);

        let mutations = [
            SubagentToolAction::Spawn {
                spawn_worktree: None,
                no_github_credentials: false,
                task_type: mj_core::subagent::SubagentTaskType::Straightforward,
                task_name: "task".into(),
                instructions: "work".into(),

                working_directory: PathBuf::new(),
                context: None,
                files: Vec::new(),
            },
            SubagentToolAction::SendInput {
                child_session_id: "child".into(),
                message: "continue".into(),
            },
            SubagentToolAction::SendMessage {
                child_session_id: "child".into(),
                message: "note".into(),
            },
            SubagentToolAction::SpawnOrchestrator {
                no_github_credentials: false,
                task_name: "coordinate".into(),
                instructions: "delegate the work".into(),
                target: None,
                repos: None,
            },
            SubagentToolAction::CloseAgent {
                child_session_id: "child".into(),
            },
        ];
        for (index, action) in mutations.into_iter().enumerate() {
            let mut request = request(&format!("mutation-{index}"));
            request.action = action;
            let (accepted, result, _) = reopened.enqueue_marked(request).unwrap();
            assert!(!accepted);
            assert!(result.unwrap().is_error);
        }
        for (id, action) in [
            ("list", SubagentToolAction::ListAgents),
            ("wait", SubagentToolAction::LegacyWaitAgents),
        ] {
            let mut request = request(id);
            request.action = action;
            let (accepted, result, _) = reopened.enqueue_marked(request).unwrap();
            assert!(accepted);
            assert_eq!(result, None);
        }
        let (queued, _) = reopened.snapshot();
        assert_eq!(queued.len(), 2);
        reopened.set_mutating_admission(true).unwrap();
        let mut request = request("reopened");
        request.action = SubagentToolAction::SendMessage {
            child_session_id: "child".into(),
            message: "note".into(),
        };
        assert!(reopened.enqueue_marked(request).unwrap().0);
    }

    #[test]
    fn accepted_mutation_retry_remains_attached_after_admission_closes() {
        let root = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(root.path()).unwrap();
        let mut accepted = request("accepted-before-close");
        accepted.action = SubagentToolAction::CloseAgent {
            child_session_id: "child".into(),
        };
        assert!(endpoint.enqueue_marked(accepted.clone()).unwrap().0);
        endpoint.set_mutating_admission(false).unwrap();

        let (admitted, result, _) = endpoint.enqueue_marked(accepted).unwrap();
        assert!(admitted);
        assert!(result.is_none());
        let (queued, _) = endpoint.snapshot();
        assert_eq!(queued.len(), 1);
        assert_eq!(queued[0].request_id, "accepted-before-close");

        let mut new_request = request("new-after-close");
        new_request.action = SubagentToolAction::CloseAgent {
            child_session_id: "child".into(),
        };
        let (admitted, result, _) = endpoint.enqueue_marked(new_request).unwrap();
        assert!(!admitted);
        assert!(result.unwrap().is_error);
    }

    #[test]
    fn admission_stamps_worker_turn_and_replay_cannot_retarget_it() {
        use crate::relay::test_support::{prompt, submit_relay};
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "session-123", "test").unwrap(),
        ));
        relay.write_blocking(move |owner| {
            owner
                .record_observation(mj_core::relay::RelayObservation::SessionConfigured {
                    config_options: vec![],
                })
                .unwrap();
            submit_relay(owner, "original-turn", prompt("first"));
            owner.claim_pending_commands(true).unwrap();
        });
        let mut endpoint = SubagentEndpoint::open(root.path()).unwrap();
        endpoint.relay = Some(relay.clone());
        let mut report = request("handback-request");
        report.action = SubagentToolAction::Handback {
            message: "original report".into(),
        };
        report.originating_command_id = Some("untrusted-forged-turn".into());
        endpoint.enqueue(report.clone()).unwrap();
        relay.write_blocking(move |owner| {
            owner
                .record_command_completed(
                    "original-turn",
                    mj_core::relay::RelayCommandOutcome::Prompt {
                        work_facts: None,
                        stop_reason: "end_turn".into(),
                        usage: None,
                        diagnostic: None,
                    },
                )
                .unwrap();
            submit_relay(owner, "replacement-turn", prompt("second"));
            owner.claim_pending_commands(true).unwrap();
        });
        endpoint.enqueue(report).unwrap();
        let pending = SubagentEndpoint::open(root.path()).unwrap().snapshot().0;
        assert_eq!(pending.len(), 1);
        assert_eq!(
            pending[0].originating_command_id.as_deref(),
            Some("original-turn")
        );
    }

    // Hard-won: #1450: a handback from a Monitor-woken turn was refused for lack of a turn id.
    #[test]
    fn handback_admission_owns_the_harness_turn_in_either_order() {
        for opened in [false, true] {
            let root = tempfile::tempdir().unwrap();
            let relay = Arc::new(crate::relay::RelayCell::new(
                crate::relay::DurableRelay::open(root.path(), "session-123", "test").unwrap(),
            ));
            relay.write_blocking(move |owner| {
                owner.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
                owner
                    .record_observation(mj_core::relay::RelayObservation::SessionConfigured {
                        config_options: vec![],
                    })
                    .unwrap();
                if opened {
                    owner.open_harness_turn_if_allowed().unwrap();
                }
            });
            let mut endpoint = SubagentEndpoint::open(root.path()).unwrap();
            endpoint.relay = Some(relay.clone());
            let mut report = request("harness-handback");
            report.action = SubagentToolAction::Handback {
                message: "report".into(),
            };
            endpoint.enqueue(report).unwrap();
            let expected = relay.read_blocking(|owner| owner.originating_command_id().unwrap());
            assert!(expected.starts_with("harness-turn-"));
            assert_eq!(
                endpoint.snapshot().0[0].originating_command_id.as_deref(),
                Some(expected.as_str())
            );
        }
    }

    #[test]
    fn failed_persistence_never_publishes_admission_or_completion() {
        let root = tempfile::tempdir().unwrap();
        let mut endpoint = SubagentEndpoint::open(root.path()).unwrap();
        let valid = endpoint.path.clone();
        endpoint.path = root.path().to_path_buf(); // Atomic rename cannot replace a directory.
        assert!(endpoint.enqueue(request("failed-admission")).is_err());
        assert!(endpoint.snapshot().0.is_empty());
        endpoint.path = valid;
        endpoint.enqueue(request("accepted-request")).unwrap();
        endpoint.path = root.path().to_path_buf();
        assert!(endpoint.complete(done("accepted-request")).is_err());
        let (pending, results) = endpoint.snapshot();
        assert_eq!(pending.len(), 1);
        assert!(results.is_empty());
    }

    #[test]
    fn legacy_queue_delivery_bits_decode_without_affecting_completions() {
        let queue: QueueState = serde_json::from_value(serde_json::json!({
            "delivered_to_waiter": {"old-wait": false},
            "requests": {"old-wait": {"request_id":"old-wait", "created_at_ms":1, "action":{"action":"wait_agents"}}}
        })).unwrap();
        assert_eq!(
            queue.requests["old-wait"].action,
            SubagentToolAction::LegacyWaitAgents
        );
        assert!(
            serde_json::to_value(queue)
                .unwrap()
                .get("delivered_to_waiter")
                .is_none()
        );
    }

    #[test]
    fn queue_survives_reopen_and_returns_cached_completion_idempotently() {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        assert_eq!(endpoint.enqueue(request("request-1")).unwrap(), None);
        assert_eq!(endpoint.snapshot().0, vec![request("request-1")]);

        let result = SubagentToolResult {
            request_id: "request-1".into(),
            completed_at_ms: 2,
            is_error: false,
            message: "done".into(),
        };
        endpoint.complete(result.clone()).unwrap();

        let reopened = SubagentEndpoint::open(directory.path()).unwrap();
        assert!(reopened.snapshot().0.is_empty());
        assert_eq!(
            reopened.enqueue(request("request-1")).unwrap(),
            Some(result)
        );

        let legacy_request = serde_json::json!({
            "originating_command_id":null,
            "request_id":"legacy-message",
            "created_at_ms":1,
            "action":{"action":"send_message","params":{
                "child_session_id":"child","message":"continue"
            }}
        });
        let cached_alias = serde_json::json!({
            "originating_command_id":null,
            "request_id":"cached-input",
            "created_at_ms":2,
            "action":{"action":"send_input","params":{
                "child_session_id":"child","message":"continue through the cached alias"
            }}
        });
        std::fs::write(
            directory.path().join(SUBAGENT_QUEUE),
            serde_json::to_vec(&serde_json::json!({
                "requests":{
                    "legacy-message":legacy_request,
                    "cached-input":cached_alias
                }
            }))
            .unwrap(),
        )
        .unwrap();
        let legacy_queue = SubagentEndpoint::open(directory.path()).unwrap();
        let requests = legacy_queue.snapshot().0;
        assert_eq!(
            requests
                .iter()
                .find(|request| request.request_id == "legacy-message")
                .unwrap()
                .action,
            SubagentToolAction::SendMessage {
                child_session_id: "child".into(),
                message: "continue".into(),
            }
        );
        assert_eq!(
            requests
                .iter()
                .find(|request| request.request_id == "cached-input")
                .unwrap()
                .action,
            SubagentToolAction::SendInput {
                child_session_id: "child".into(),
                message: "continue through the cached alias".into(),
            }
        );
    }

    fn done(id: &str) -> SubagentToolResult {
        SubagentToolResult {
            request_id: id.into(),
            completed_at_ms: 2,
            is_error: false,
            message: "done".into(),
        }
    }

    #[tokio::test]
    async fn send_input_acknowledges_storage_without_completing_the_request() {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        let mut input = request("input-1");
        input.action = SubagentToolAction::SendInput {
            child_session_id: "starting-child".into(),
            message: "x".repeat(128 * 1024),
        };
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        write
            .write_all(format!("{}\n", serde_json::to_string(&input).unwrap()).as_bytes())
            .await
            .unwrap();
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(2),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .unwrap()
        .unwrap();
        served.await.unwrap().unwrap();
        let reply: serde_json::Value = serde_json::from_str(&line).unwrap();
        assert_eq!(reply["acknowledgment_required"], false);
        let payload: serde_json::Value =
            serde_json::from_str(reply["result"]["message"].as_str().unwrap()).unwrap();
        assert_eq!(payload["status"], "queued");
        assert_eq!(payload["child_session_id"], "starting-child");
        assert!(payload.get("turn_id").is_none());
        let reopened = SubagentEndpoint::open(directory.path()).unwrap();
        assert_eq!(reopened.snapshot(), (vec![input.clone()], vec![]));
        assert_eq!(reopened.enqueue(input.clone()).unwrap(), None);
        let completed = done("input-1");
        reopened.complete(completed.clone()).unwrap();
        assert_eq!(
            SubagentEndpoint::open(directory.path())
                .unwrap()
                .enqueue(input)
                .unwrap(),
            Some(completed)
        );
    }

    // Hard-won: 131223a: sub-agent MCP calls returned accepted placeholders instead of their daemon result.
    #[tokio::test]
    async fn a_socket_waiter_is_registered_before_the_request_becomes_visible() {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        let (mut client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let mut body = serde_json::to_vec(&request("r1")).unwrap();
        body.push(b'\n');
        client.write_all(&body).await.unwrap();
        tokio::time::timeout(Duration::from_secs(2), async {
            while !endpoint
                .snapshot()
                .0
                .iter()
                .any(|request| request.request_id == "r1")
            {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert_eq!(
            endpoint.state.lock().unwrap().live_waiters.get("r1"),
            Some(&1),
            "a daemon may complete immediately once it sees the queued request"
        );
        assert!(endpoint.complete(done("r1")).unwrap());
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(2),
            BufReader::new(&mut client).read_line(&mut line),
        )
        .await
        .unwrap()
        .unwrap();
        served.await.unwrap().unwrap();
        let reply: SocketReply = serde_json::from_str(&line).unwrap();
        assert_eq!(reply.result, Some(done("r1")));
    }

    /// #1197: the MCP server gives up after `REPLY_TIMEOUT`. This worker
    /// answers first, and says whether the daemon
    /// has read the queue since the request joined it; a read before the
    /// request does not count.
    // Hard-won: dfd2e32: a stalled daemon launched a queued child after the parent had moved on.
    #[tokio::test(start_paused = true)]
    async fn an_unanswered_request_is_answered_here_with_whether_the_daemon_picked_it_up() {
        use tokio::io::{AsyncWriteExt, BufReader};

        for daemon_reads_it in [false, true] {
            let directory = tempfile::tempdir_in("/tmp").expect("short control socket directory");
            let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
            endpoint.record_collection();
            let socket = directory.path().join("test.sock");
            let listener = UnixListener::bind(&socket).unwrap();
            let served = mj_core::runtime::spawn({
                let endpoint = endpoint.clone();
                async move {
                    let (stream, _) = listener.accept().await.unwrap();
                    serve_one(stream, endpoint).await.unwrap();
                }
            });

            let mut client = UnixStream::connect(&socket).await.unwrap();
            let mut body = serde_json::to_vec(&request("r-list")).unwrap();
            body.push(b'\n');
            client.write_all(&body).await.unwrap();
            client.flush().await.unwrap();
            let started = Instant::now();
            while endpoint.snapshot().0.is_empty() {
                tokio::task::yield_now().await;
            }
            if daemon_reads_it {
                endpoint.record_collection();
            }

            let mut line = String::new();
            BufReader::new(&mut client)
                .read_line(&mut line)
                .await
                .unwrap();
            served.await.unwrap();
            assert!(
                started.elapsed() < mj_worker_mcp::subagent_mcp::REPLY_TIMEOUT,
                "the worker must answer before the MCP server gives up, took {:?}",
                started.elapsed()
            );
            let reply: serde_json::Value = serde_json::from_str(line.trim()).unwrap();
            assert_eq!(reply["accepted"], true, "{reply}");
            assert!(reply.get("result").is_none(), "{reply}");
            let contact: DaemonContact = serde_json::from_value(reply["daemon"].clone()).unwrap();
            assert_eq!(contact.picked_up, daemon_reads_it, "{reply}");
            assert!(contact.last_collected_seconds_ago.is_some(), "{reply}");
        }
    }

    async fn start_call(
        endpoint: &SubagentEndpoint,
        request: SubagentToolRequest,
    ) -> (
        mj_core::runtime::JoinHandle<Result<()>>,
        tokio::net::unix::OwnedReadHalf,
        tokio::net::unix::OwnedWriteHalf,
    ) {
        use tokio::io::AsyncWriteExt;
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        let mut body = serde_json::to_vec(&request).unwrap();
        body.push(b'\n');
        write.write_all(&body).await.unwrap();
        (served, read, write)
    }

    async fn read_reply(read: tokio::net::unix::OwnedReadHalf) -> serde_json::Value {
        use tokio::io::AsyncBufReadExt;
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(2),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .unwrap()
        .unwrap();
        serde_json::from_str(line.trim()).unwrap()
    }

    async fn wait_queued(endpoint: &SubagentEndpoint, request_id: &str) {
        while !endpoint
            .snapshot()
            .0
            .iter()
            .any(|request| request.request_id == request_id)
        {
            tokio::task::yield_now().await;
        }
    }

    fn refusal_payload(reply: &serde_json::Value) -> serde_json::Value {
        serde_json::from_str(
            reply["result"]["message"]
                .as_str()
                .expect("a refusal carries the structured payload"),
        )
        .unwrap()
    }

    /// The daemon has been silent for the whole grace, so a daemon-only call
    /// is refused in 0 ms without joining `requests`, and one durable incident
    /// records what was deferred.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_refuses_an_unavailable_queue_before_enqueue() {
        use super::super::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};

        let directory = tempfile::tempdir().unwrap();
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.presence = Some(presence);
        tokio::time::advance(Duration::from_secs(45)).await;

        let (served, read, _write) = start_call(&endpoint, request("refused")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], false, "{reply}");
        assert_eq!(reply["acknowledgment_required"], false, "{reply}");
        let payload = refusal_payload(&reply);
        assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
        assert_eq!(payload["tool"], "list_agents", "{payload}");
        assert_eq!(payload["accepted"], false, "{payload}");
        assert!(
            payload["daemon_disconnected_seconds"].as_u64().unwrap() >= 45,
            "{payload}"
        );
        assert_eq!(payload["will_notify_on_return"], true, "{payload}");
        assert!(
            payload["error"]
                .as_str()
                .unwrap()
                .contains("was not queued or executed"),
            "{payload}"
        );
        assert!(endpoint.snapshot().0.is_empty(), "nothing was queued");
        assert!(directory.path().join(DAEMON_RETURN_NOTICE_FILE).exists());
    }

    /// A 30-second daemon restart stays transparent; a request is withdrawn
    /// only after the whole 45-second grace, and its send/review bookkeeping
    /// leaves with it.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_withdraws_an_unclaimed_request_only_after_the_grace() {
        use super::super::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};

        let directory = tempfile::tempdir().unwrap();
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.presence = Some(presence);
        let (served, read, _write) = start_call(&endpoint, request("withdraw-me")).await;
        wait_queued(&endpoint, "withdraw-me").await;
        {
            let mut state = endpoint.state.lock().unwrap();
            state
                .unconfirmed_send_order
                .entry("child".into())
                .or_default()
                .push(("withdraw-me".into(), "event".into()));
            state
                .pending_local_review_requests
                .insert("withdraw-me".into());
        }

        tokio::time::advance(Duration::from_secs(30)).await;
        assert!(
            !served.is_finished(),
            "a routine 30 s restart must not withdraw a request"
        );
        tokio::time::advance(Duration::from_secs(15)).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], false, "{reply}");
        let payload = refusal_payload(&reply);
        assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
        assert!(
            payload["daemon_disconnected_seconds"].as_u64().unwrap() >= 45,
            "{payload}"
        );
        assert!(
            endpoint.snapshot().0.is_empty(),
            "the request was withdrawn"
        );
        let state = endpoint.state.lock().unwrap();
        assert!(state.unconfirmed_send_order.is_empty());
        assert!(state.pending_local_review_requests.is_empty());
        assert!(state.answered_without_ack.is_empty());
        assert!(directory.path().join(DAEMON_RETURN_NOTICE_FILE).exists());
    }

    /// A routine daemon upgrade takes up to 35 seconds and must stay
    /// invisible at the worker: a daemon-only call admitted while the link is
    /// down completes normally after the reconnect, and nothing arms a return
    /// notice or journals a wake.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_keeps_a_thirty_second_upgrade_transparent_at_the_worker() {
        use super::super::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};
        use crate::relay::{DurableRelay, RelayCell};

        let directory = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(directory.path(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "test")
                .unwrap(),
        ));
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.relay = Some(relay.clone());
        endpoint.presence = Some(presence.clone());
        let (served, read, _write) = start_call(&endpoint, spawn_request("upgrading")).await;
        wait_queued(&endpoint, "upgrading").await;

        // Opening SQLite plus recovery plus SSH connect takes 10–35 s.
        tokio::time::advance(Duration::from_secs(30)).await;
        tokio::task::yield_now().await;
        assert!(
            !served.is_finished(),
            "a 30 s routine restart must keep the caller waiting"
        );

        let (wake, mut wake_events) = tokio::sync::mpsc::channel(1);
        let connection = presence.connect();
        super::super::unix::daemon_queue_resumed(
            &Some(presence.clone()),
            Some(connection.connection_id()),
            true,
            &relay,
            &wake,
        )
        .await;
        endpoint.complete(done("upgrading")).unwrap();
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], true, "{reply}");
        assert_eq!(reply["acknowledgment_required"], true, "{reply}");
        assert_eq!(
            reply["result"]["request_id"], "upgrading",
            "the caller receives the real completion, not a refusal: {reply}"
        );
        assert!(
            wake_events.try_recv().is_err(),
            "a transparent upgrade must not journal a return wake"
        );
        assert!(!directory.path().join(DAEMON_RETURN_NOTICE_FILE).exists());
        assert!(
            relay
                .read(|owner| owner.pending_mailbox_events().is_empty())
                .await
        );
    }

    /// A controller connection that stays open but sends nothing (a half-open
    /// SSH proxy) is detected at the grace boundary. The unclaimed call is
    /// withdrawn, the next call refuses immediately, and reconnecting drains
    /// both refused tools in one coalesced wake.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_withdraws_through_a_half_open_link_and_wakes_once_on_return() {
        use super::super::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};

        let directory = tempfile::tempdir().unwrap();
        let relay = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(
                directory.path(),
                "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                "test",
            )
            .unwrap(),
        ));
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        // The connection stays open; only heartbeats are missing.
        let connection = presence.connect();
        presence.queue_drained(connection.connection_id());
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.relay = Some(relay.clone());
        endpoint.presence = Some(presence.clone());
        let (served, read, _write) = start_call(&endpoint, spawn_request("half-open")).await;
        wait_queued(&endpoint, "half-open").await;

        tokio::time::advance(Duration::from_secs(44)).await;
        // No yield before this check: yielding lets the paused runtime jump to
        // the only pending timer, which is the grace boundary itself.
        assert!(
            !served.is_finished(),
            "44 s of silence is still inside the grace"
        );
        tokio::time::advance(Duration::from_secs(1)).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        let payload = refusal_payload(&reply);
        assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
        assert_eq!(payload["tool"], "spawn_worker", "{payload}");
        assert_eq!(payload["accepted"], false, "{payload}");
        let notice_file = directory.path().join(DAEMON_RETURN_NOTICE_FILE);
        let notice: super::super::daemon_presence::DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&notice_file).unwrap()).unwrap();
        assert_eq!(
            notice.blocked_tools,
            BTreeSet::from(["spawn_worker".to_owned()])
        );

        // A second daemon-only call is refused before it joins the queue, so
        // it never waits out another grace period.
        let (served, read, _write) = start_call(&endpoint, request("list-now")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert!(
            !endpoint
                .snapshot()
                .0
                .iter()
                .any(|request| request.request_id == "list-now"),
            "a refused call never joins the durable queue"
        );
        let payload = refusal_payload(&reply);
        assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
        assert_eq!(payload["tool"], "list_agents", "{payload}");
        let notice: super::super::daemon_presence::DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&notice_file).unwrap()).unwrap();
        assert_eq!(
            notice.blocked_tools,
            BTreeSet::from(["list_agents".to_owned(), "spawn_worker".to_owned()]),
            "both refused tools belong to one incident"
        );

        // One drain takes the whole incident and journals one wake.
        let (wake, mut wake_events) = tokio::sync::mpsc::channel(1);
        let reconnected = presence.connect();
        super::super::unix::daemon_queue_resumed(
            &Some(presence.clone()),
            Some(reconnected.connection_id()),
            true,
            &relay,
            &wake,
        )
        .await;
        assert!(!notice_file.exists(), "the flushed incident is removed");
        assert!(wake_events.try_recv().is_ok(), "the dispatcher was poked");
        let returned = relay
            .read(|owner| {
                owner
                    .pending_mailbox_events()
                    .iter()
                    .filter(|event| event.key.starts_with("daemon-returned-"))
                    .cloned()
                    .collect::<Vec<_>>()
            })
            .await;
        assert_eq!(returned.len(), 1);
        let mj_core::mailbox::MailboxEventBody::PlainText { text } = &returned[0].body else {
            panic!("the return wake is plain text");
        };
        assert!(
            text.contains("spawn_worker") && text.contains("list_agents"),
            "{text}"
        );
        assert!(text.contains("can now be retried"), "{text}");

        // A second drain cannot journal the taken incident again.
        super::super::unix::daemon_queue_resumed(
            &Some(presence.clone()),
            Some(reconnected.connection_id()),
            true,
            &relay,
            &wake,
        )
        .await;
        assert!(wake_events.try_recv().is_err());
        assert_eq!(
            relay
                .read(|owner| owner
                    .pending_mailbox_events()
                    .iter()
                    .filter(|event| event.key.starts_with("daemon-returned-"))
                    .count())
                .await,
            1
        );
    }

    /// A request behind a healthy connected daemon's busy lane is never
    /// withdrawn: the ordinary 110-second worker wait still applies.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_keeps_waiting_behind_a_connected_busy_lane() {
        use super::super::daemon_presence::DaemonPresence;

        let directory = tempfile::tempdir().unwrap();
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        let queue = presence.connect();
        presence.queue_drained(queue.connection_id());
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.presence = Some(presence.clone());
        let (served, read, _write) = start_call(&endpoint, request("busy-lane")).await;
        wait_queued(&endpoint, "busy-lane").await;

        // The observer keeps refreshing its live connection while the
        // daemon's busy lane holds the request. Five 15-second steps prove
        // the 60-second mark is crossed, not merely approached.
        for _ in 0..5 {
            tokio::time::advance(Duration::from_secs(15)).await;
            presence.queue_wait_seen(queue.connection_id());
            presence.request_seen(queue.connection_id());
            tokio::task::yield_now().await;
            assert!(
                !served.is_finished(),
                "a fresh connected link must keep today's wait for lane queueing"
            );
            assert!(
                endpoint
                    .snapshot()
                    .0
                    .iter()
                    .any(|request| request.request_id == "busy-lane"),
                "an unclaimed request behind a connected lane stays queued past 60 s"
            );
        }
        assert!(!presence.is_queue_unavailable_now());
        endpoint.complete(done("busy-lane")).unwrap();
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["result"]["request_id"], "busy-lane", "{reply}");
        assert_eq!(reply["acknowledgment_required"], true, "{reply}");
    }

    /// The queue wait can wake just before a daemon poll takes the queue
    /// lock. The serialized decision must then observe that live poll and keep
    /// waiting instead of withdrawing a request the daemon is already reading.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_keeps_waiting_when_a_poll_reconnects_before_withdrawal() {
        use super::super::daemon_presence::DaemonPresence;

        let directory = tempfile::tempdir().unwrap();
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.attach_presence(presence.clone());
        endpoint.enqueue(request("still-connected")).unwrap();
        tokio::time::advance(Duration::from_secs(45)).await;
        assert!(presence.is_queue_unavailable_now());

        // The daemon's poll started between the wait waking and this decision.
        let poll = presence.connect();
        presence.queue_poll_started(poll.connection_id());
        let reply = endpoint
            .answer_unavailable("still-connected", "list_agents", &presence)
            .unwrap();
        assert!(matches!(reply, UnavailableReply::StillConnected));
        let state = endpoint.state.lock().unwrap();
        assert!(state.requests.contains_key("still-connected"));
        assert!(!state.answered_without_ack.contains("still-connected"));
        assert!(!state.claimed_requests.contains("still-connected"));
    }

    /// A claimed request survives a worker restart, is never withdrawn, and
    /// its outcome-unknown answer transfers the caller receipt so the reply
    /// retires once the daemon acknowledges it.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_never_withdraws_a_claimed_request_and_retires_its_receipt() {
        use super::super::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};

        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint.enqueue(request("claimed")).unwrap();
        let claims = endpoint.claim_requests(&["claimed".into()]).unwrap();
        assert_eq!(claims.claimed, ["claimed"]);
        assert!(claims.peer_accepted_request_ids.is_empty());
        drop(endpoint);
        let mut endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        assert!(
            endpoint
                .state
                .lock()
                .unwrap()
                .claimed_requests
                .contains("claimed"),
            "a claim is durable across a worker restart"
        );
        let relay = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(
                directory.path(),
                "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                "test",
            )
            .unwrap(),
        ));
        endpoint.relay = Some(relay.clone());
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            Duration::from_secs(45),
        ));
        endpoint.presence = Some(presence.clone());
        tokio::time::advance(Duration::from_secs(45)).await;

        let (served, read, _write) = start_call(&endpoint, request("claimed")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], true, "{reply}");
        assert_eq!(reply["acknowledgment_required"], false, "{reply}");
        let payload = refusal_payload(&reply);
        assert_eq!(
            payload["status"], "daemon_unavailable_outcome_unknown",
            "{payload}"
        );
        assert_eq!(payload["accepted"], true, "{payload}");
        assert_eq!(payload["claimed"], true, "{payload}");
        assert_eq!(payload["request_id"], "claimed", "{payload}");
        assert!(
            endpoint
                .snapshot()
                .0
                .iter()
                .any(|request| request.request_id == "claimed"),
            "a claimed request stays queued for the returning daemon"
        );
        assert!(
            endpoint
                .state
                .lock()
                .unwrap()
                .answered_without_ack
                .contains("claimed")
        );
        // The return notice says the outcome is unknown, not that the call is
        // safe to blind-retry.
        let notice_file = directory.path().join(DAEMON_RETURN_NOTICE_FILE);
        let notice: super::super::daemon_presence::DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&notice_file).unwrap()).unwrap();
        assert!(notice.blocked_tools.is_empty());
        assert_eq!(
            notice.unknown_outcome_tools,
            BTreeSet::from(["list_agents".to_owned()])
        );
        assert!(notice.needs_subagent_queue);

        endpoint.complete(done("claimed")).unwrap();
        {
            let state = endpoint.state.lock().unwrap();
            assert!(state.caller_acknowledged.contains("claimed"));
            assert!(!state.answered_without_ack.contains("claimed"));
            assert!(state.claimed_requests.is_empty());
        }
        endpoint
            .acknowledge_replies(&["claimed".into()], false)
            .unwrap();
        assert!(
            !endpoint.result_path("claimed").exists(),
            "the receipt retires once both acknowledgements are present"
        );

        // The returning daemon delivers exactly one coalesced wake and its
        // file is removed only after that wake is journaled.
        let (wake, mut wake_events) = tokio::sync::mpsc::channel(1);
        let reconnected = presence.connect();
        super::super::unix::daemon_queue_resumed(
            &Some(presence.clone()),
            Some(reconnected.connection_id()),
            true,
            &relay,
            &wake,
        )
        .await;
        assert!(!notice_file.exists());
        assert!(wake_events.try_recv().is_ok());
        relay
            .read(move |owner| {
                let returned = owner
                    .pending_mailbox_events()
                    .iter()
                    .filter(|event| event.key.starts_with("daemon-returned-"))
                    .collect::<Vec<_>>();
                assert_eq!(returned.len(), 1);
                let mj_core::mailbox::MailboxEventBody::PlainText { text } = &returned[0].body
                else {
                    panic!("the return wake is plain text");
                };
                assert!(text.contains("list_agents"), "{text}");
                assert!(text.contains("outcome is unknown"), "{text}");
            })
            .await;
        super::super::unix::daemon_queue_resumed(
            &Some(presence.clone()),
            Some(reconnected.connection_id()),
            true,
            &relay,
            &wake,
        )
        .await;
        assert!(wake_events.try_recv().is_err());
    }

    mod peer_accelerator {
        use super::*;
        use crate::worker_runtime::daemon_presence::{
            ConnectionPresence, DAEMON_RETURN_NOTICE_FILE, DaemonPresence,
        };
        use crate::worker_runtime::peer_client::test_support::{
            CHILD_ID, INSTANCE, PARENT_ID, PeerStep, REVIEWER_ID, TestPeer, WorkerPair, delayed,
        };
        use crate::worker_runtime::peer_client::{self, PeerSubmitOutcome};
        use mj_core::mailbox::{MailboxDeliveryMode, MailboxEventBody, Sender};

        fn send_request(request_id: &str, target: &str, text: &str) -> SubagentToolRequest {
            SubagentToolRequest {
                originating_command_id: None,
                request_id: request_id.into(),
                created_at_ms: 7,
                action: SubagentToolAction::SendMessage {
                    child_session_id: target.into(),
                    message: text.into(),
                },
            }
        }

        fn reply_payload(reply: &serde_json::Value) -> serde_json::Value {
            serde_json::from_str(
                reply["result"]["message"]
                    .as_str()
                    .expect("a message reply carries its structured payload"),
            )
            .unwrap()
        }

        fn unavailable(root: &Path) -> Arc<DaemonPresence> {
            // Zero grace: the daemon was already down before the send.
            Arc::new(DaemonPresence::open_with_grace(root, Duration::ZERO))
        }

        fn connected(root: &Path) -> (Arc<DaemonPresence>, ConnectionPresence) {
            let presence = Arc::new(DaemonPresence::open_with_grace(
                root,
                Duration::from_secs(45),
            ));
            let connection = presence.connect();
            presence.queue_drained(connection.connection_id());
            (presence, connection)
        }

        /// Simulate the daemon's catch-up delivery of an already-queued
        /// request, and consume the attempt it produces on the test target.
        async fn deliver_event_to_target(
            endpoint: &SubagentEndpoint,
            peer: &mut TestPeer,
            request_id: &str,
            text: &str,
        ) {
            let send = endpoint
                .local_peer
                .as_ref()
                .unwrap()
                .prepare_send_message(CHILD_ID, request_id, text, 7)
                .unwrap();
            let outcome = peer_client::submit_peer_mailbox(&send.target, &send.event, &[]).await;
            assert!(
                matches!(outcome, PeerSubmitOutcome::Accepted { .. }),
                "daemon catch-up delivery must be accepted: {outcome:?}"
            );
            assert_eq!(peer.next_attempt().await.event_key, send.event_key);
        }

        fn set_checkpoint_barrier(peer: &TestPeer) {
            peer.relay.write_blocking(|relay| {
                crate::relay::test_support::submit_relay(
                    relay,
                    "barrier-command-1",
                    mj_core::relay::RelayCommand::BeginCheckpoint {
                        reason: Some("test barrier".into()),
                        preserves_uncertain_steering: false,
                    },
                );
                relay.claim_pending_commands(true).unwrap();
                assert_eq!(
                    relay.operational_state().checkpoint_barrier.as_deref(),
                    Some("barrier-command-1")
                );
            });
        }

        #[tokio::test]
        async fn quiescence_direct_peer_send_spoils_cut_and_holds_admission() {
            let pair = WorkerPair::new(INSTANCE);
            let (step, release) = delayed();
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, vec![step]).await;
            let relay = Arc::new(crate::relay::RelayCell::new(
                crate::relay::DurableRelay::open(&pair.parent_root, PARENT_ID, "test").unwrap(),
            ));
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.relay = Some(relay.clone());
            endpoint.presence = Some(unavailable(&pair.parent_root));
            let cut = relay
                .write(|relay| {
                    crate::relay::test_support::ready_checkpoint(relay, "barrier-command-1")
                })
                .await;
            let (served, read, _write) =
                start_call(&endpoint, send_request("cut-send", CHILD_ID, "hello")).await;
            peer.next_attempt().await;
            let (sender, receiver) = crate::runtime_event_channel::channel(1);
            let event_gate = receiver.gate.as_ref().unwrap().clone();
            let mutation_gate = relay.mutation_gate.clone();
            let event = event_gate.clone();
            let gate = mutation_gate.clone();
            let checkout = pair.parent_root.clone();
            let refusal = relay
                .write(move |relay| {
                    super::super::super::unix::try_accept_quiesce(
                        relay,
                        &event,
                        &gate,
                        mj_core::relay::RelayRequest::RequestQuiesce {
                            operation: "op".into(),
                            checkout,
                            child_sessions: vec![],
                            barrier_command_id: "barrier-command-1".into(),
                            expected: cut,
                        },
                    )
                })
                .await;
            let super::super::super::unix::QuiesceAttempt::Answer(body, None) = refusal else {
                panic!("spoiled cut must be refused")
            };
            assert!(matches!(
                *body,
                mj_core::relay::RelayResponseBody::Error {
                    error: mj_core::relay::RelayProtocolError {
                        code: mj_core::relay::RelayErrorCode::InvalidState,
                        ..
                    }
                }
            ));
            let new_cut = relay
                .write(|relay| {
                    relay
                        .cancel_checkpoint_barrier_on_disconnect("barrier-command-1")
                        .unwrap();
                    crate::relay::test_support::ready_checkpoint(relay, "barrier-command-2")
                })
                .await;
            let test_gate = mutation_gate.clone();
            let checkout = pair.parent_root.clone();
            let check_event_gate = event_gate.clone();
            let check_cut = new_cut.clone();
            let result = relay
                .write(move |relay| {
                    super::super::super::unix::try_accept_quiesce(
                        relay,
                        &check_event_gate,
                        &test_gate,
                        mj_core::relay::RelayRequest::RequestQuiesce {
                            operation: "op".into(),
                            checkout,
                            child_sessions: vec![],
                            barrier_command_id: "barrier-command-2".into(),
                            expected: check_cut,
                        },
                    )
                })
                .await;
            assert!(matches!(
                result,
                super::super::super::unix::QuiesceAttempt::DrainMore
            ));
            release.send(()).unwrap();
            let reply = read_reply(read).await;
            assert_eq!(reply["accepted"], true);
            served.await.unwrap().unwrap();
            let test_gate = mutation_gate.clone();
            let checkout = pair.parent_root.clone();
            let recheck = relay
                .write(move |relay| {
                    super::super::super::unix::try_accept_quiesce(
                        relay,
                        &event_gate,
                        &test_gate,
                        mj_core::relay::RelayRequest::RequestQuiesce {
                            operation: "op".into(),
                            checkout,
                            child_sessions: vec![],
                            barrier_command_id: "barrier-command-2".into(),
                            expected: new_cut,
                        },
                    )
                })
                .await;
            let super::super::super::unix::QuiesceAttempt::Answer(body, None) = recheck else {
                panic!("fresh cut crossed by an in-flight peer send must be refused")
            };
            assert!(matches!(
                *body,
                mj_core::relay::RelayResponseBody::Error {
                    error: mj_core::relay::RelayProtocolError {
                        code: mj_core::relay::RelayErrorCode::InvalidState,
                        ..
                    }
                }
            ));
            assert!(
                !pair
                    .parent_root
                    .join(mj_core::worker_suspend::REQUEST)
                    .exists()
            );
            assert_eq!(mutation_gate.state.lock().unwrap().in_flight, 0);
            mutation_gate.state.lock().unwrap().quiesced = true;
            assert!(
                execute_request(send_request("after", CHILD_ID, "no"), &endpoint)
                    .await
                    .is_err()
            );
            drop(sender);
            peer.shutdown();
        }

        /// Parent -> own borrowed child over the sibling's real `control.sock`
        /// with no daemon collecting at all.
        #[tokio::test]
        async fn colocated_send_message_accelerates_to_own_child_with_no_daemon() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-1", CHILD_ID, "keep going")).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();

            assert_eq!(reply["accepted"], true, "{reply}");
            assert_eq!(reply["acknowledgment_required"], false, "{reply}");
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "accepted", "{payload}");
            assert_eq!(payload["via"], "mailbox", "{payload}");
            assert_eq!(payload["event_key"], "subagent-message-request-1");
            assert_eq!(payload["child_session_id"], CHILD_ID);
            assert!(payload.get("turn_id").is_none(), "{payload}");
            {
                let state = endpoint.state.lock().unwrap();
                assert!(
                    state.requests.contains_key("request-1"),
                    "the durable request stays for the daemon's catch-up"
                );
                assert!(state.answered_without_ack.contains("request-1"));
                assert!(state.completions.is_empty());
                assert!(
                    state.unconfirmed_send_order.is_empty(),
                    "the accepted send confirms itself"
                );
            }
            let attempt = peer.next_attempt().await;
            assert_eq!(attempt.event_key, "subagent-message-request-1");
            assert!(attempt.after_event_keys.is_empty());
            assert_eq!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys,
                vec!["subagent-message-request-1"],
                "the target is woken exactly once"
            );
            peer.shutdown();
        }

        /// Own borrowed child -> parent, with the session-message event shape
        /// the daemon also uses.
        #[tokio::test]
        async fn colocated_send_message_accelerates_to_the_parent_with_no_daemon() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, Vec::new()).await;
            let mut endpoint = SubagentEndpoint::open(&pair.child_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.child_root));

            let (served, read, _write) = start_call(
                &endpoint,
                send_request("request-2", PARENT_ID, "report ready"),
            )
            .await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();

            assert_eq!(reply["accepted"], true, "{reply}");
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "accepted", "{payload}");
            assert_eq!(payload["event_key"], "session-message-request-2");
            assert_eq!(payload["session_id"], PARENT_ID);
            assert_eq!(payload["turn_id"], serde_json::Value::Null);
            assert!(payload.get("child_session_id").is_none(), "{payload}");
            let attempt = peer.next_attempt().await;
            assert_eq!(
                attempt.event.body,
                MailboxEventBody::SessionMessage {
                    from: Sender::Session {
                        id: CHILD_ID.into(),
                        title: format!("task-{CHILD_ID}"),
                    },
                    text: "report ready".into(),
                }
            );
            peer.shutdown();
        }

        /// A fast daemon completion owns the caller even when the accelerator
        /// accepted first: no receipt is leaked, and the real result wins.
        #[tokio::test]
        async fn fast_daemon_completion_wins_over_the_accelerator() {
            let pair = WorkerPair::new(INSTANCE);
            let (step, release) = delayed();
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, vec![step]).await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-3", CHILD_ID, "keep going")).await;
            let _attempt = peer.next_attempt().await;
            endpoint.complete(done("request-3")).unwrap();
            release.send(()).unwrap();

            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply["accepted"], true, "{reply}");
            assert_eq!(reply["acknowledgment_required"], true, "{reply}");
            assert_eq!(reply["result"]["request_id"], "request-3", "{reply}");
            assert_eq!(reply["result"]["message"], "done", "{reply}");
            let state = endpoint.state.lock().unwrap();
            assert!(
                state.answered_without_ack.is_empty(),
                "a real completion answers the caller; no synthetic receipt"
            );
            assert!(state.unconfirmed_send_order.is_empty());
            assert!(state.completions.contains_key("request-3"));
        }

        /// A lost target ACK resubmits the exact same `command_id`; the
        /// target's Layer-1 ledger returns Accepted without a second wake.
        #[tokio::test]
        async fn lost_peer_ack_resubmits_the_same_command_without_double_delivery() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(
                pair.child_root.clone(),
                CHILD_ID,
                vec![PeerStep::AcceptThenDrop],
            )
            .await;
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-4", CHILD_ID, "keep going")).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "accepted", "{payload}");
            assert_eq!(reply["acknowledgment_required"], false, "{reply}");

            let first = peer.next_attempt().await;
            let second = peer.next_attempt().await;
            assert_eq!(
                first.command_id, second.command_id,
                "the resubmit must reuse the deterministic command_id"
            );
            assert_eq!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys,
                vec![first.event_key],
                "the accepted first attempt is not delivered twice"
            );
            let state = endpoint.state.lock().unwrap();
            assert!(state.requests.contains_key("request-4"));
            assert!(state.answered_without_ack.contains("request-4"));
            peer.shutdown();
        }

        /// When the resubmit cannot prove acceptance, the send is reported as
        /// an unknown outcome and never withdrawn.
        #[tokio::test]
        async fn unconfirmable_lost_peer_ack_reports_unknown_without_withdrawing() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(
                pair.child_root.clone(),
                CHILD_ID,
                vec![PeerStep::AcceptThenDrop, PeerStep::DropConnection],
            )
            .await;
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-5", CHILD_ID, "keep going")).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply["accepted"], true, "{reply}");
            assert_eq!(reply["acknowledgment_required"], false, "{reply}");
            let payload = reply_payload(&reply);
            assert_eq!(
                payload["status"], "daemon_unavailable_outcome_unknown",
                "{payload}"
            );
            assert_eq!(payload["claimed"], true, "{payload}");
            assert_eq!(payload["request_id"], "request-5", "{payload}");

            {
                let state = endpoint.state.lock().unwrap();
                assert!(
                    state.requests.contains_key("request-5"),
                    "an unconfirmable send is never withdrawn"
                );
                assert!(state.answered_without_ack.contains("request-5"));
                assert!(state.claimed_requests.is_empty());
                assert_eq!(
                    state.unconfirmed_send_order.get(CHILD_ID).map(Vec::len),
                    Some(1),
                    "the uncertain send keeps its ordering place"
                );
            }
            let notice: serde_json::Value = serde_json::from_slice(
                &std::fs::read(pair.parent_root.join(DAEMON_RETURN_NOTICE_FILE)).unwrap(),
            )
            .unwrap();
            assert_eq!(
                notice["unknown_outcome_tools"],
                serde_json::json!(["send_message"])
            );

            let first = peer.next_attempt().await;
            let second = peer.next_attempt().await;
            assert_eq!(first.command_id, second.command_id);
            assert_eq!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys,
                vec![first.event_key]
            );
            peer.shutdown();
        }

        /// A target that accepted the frame and then vanished cannot be
        /// resubmitted, so the send stays queued as an unknown outcome.
        #[tokio::test]
        async fn lost_peer_ack_after_target_vanished_reports_unknown() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn_once(
                pair.child_root.clone(),
                CHILD_ID,
                vec![PeerStep::AcceptThenDrop],
            )
            .await;
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));

            let (served, read, _write) = start_call(
                &endpoint,
                send_request("request-10", CHILD_ID, "keep going"),
            )
            .await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            let payload = reply_payload(&reply);
            assert_eq!(
                payload["status"], "daemon_unavailable_outcome_unknown",
                "{payload}"
            );
            assert_eq!(reply["accepted"], true, "{reply}");
            {
                let state = endpoint.state.lock().unwrap();
                assert!(state.requests.contains_key("request-10"));
                assert!(state.answered_without_ack.contains("request-10"));
                assert!(!state.claimed_requests.contains("request-10"));
            }
            let attempt = peer.next_attempt().await;
            assert_eq!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys,
                vec![attempt.event_key],
                "the first attempt was accepted exactly once"
            );
            peer.no_attempt().await;
            peer.shutdown();
        }

        /// A refusal of a resubmit cannot resolve the first lost acknowledgement.
        #[tokio::test]
        async fn explicit_resubmit_refusal_preserves_the_lost_ack_send() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(
                pair.child_root.clone(),
                CHILD_ID,
                vec![PeerStep::DropConnection],
            )
            .await;
            set_checkpoint_barrier(&peer);
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-6", CHILD_ID, "keep going")).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply["accepted"], true, "{reply}");
            let payload = reply_payload(&reply);
            assert_eq!(
                payload["status"], "daemon_unavailable_outcome_unknown",
                "{payload}"
            );
            {
                let state = endpoint.state.lock().unwrap();
                assert!(state.requests.contains_key("request-6"));
                assert!(state.peer_delivery_unconfirmed.contains("request-6"));
                assert!(state.answered_without_ack.contains("request-6"));
            }
            assert_eq!(
                peer.next_attempt().await.command_id,
                peer.next_attempt().await.command_id
            );
            peer.shutdown();
        }

        /// Ordering across routes: a barriered message stays unconfirmed; a
        /// later peer send is refused until its exact predecessor reaches the
        /// target, then both are pruned from the unconfirmed order.
        #[tokio::test]
        async fn peer_order_waits_for_predecessors_and_prunes_them() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            set_checkpoint_barrier(&peer);
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            let (presence, _connection) = connected(&pair.parent_root);
            endpoint.presence = Some(presence);

            for (request_id, text) in [("message-1", "first"), ("message-2", "second")] {
                let (served, read, _write) =
                    start_call(&endpoint, send_request(request_id, CHILD_ID, text)).await;
                let attempt = peer.next_attempt().await;
                assert!(matches!(
                    attempt.after_event_keys.first().map(String::as_str),
                    None | Some("subagent-message-message-1")
                ));
                // The daemon route completes it while the target is held.
                endpoint.complete(done(request_id)).unwrap();
                let reply = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(reply["acknowledgment_required"], true, "{reply}");
            }
            {
                let state = endpoint.state.lock().unwrap();
                let order = &state.unconfirmed_send_order[CHILD_ID];
                assert_eq!(
                    order
                        .iter()
                        .map(|(_, event_key)| event_key.as_str())
                        .collect::<Vec<_>>(),
                    vec!["subagent-message-message-1", "subagent-message-message-2"]
                );
            }

            peer.relay
                .write(|relay| relay.cancel_checkpoint_barrier_on_disconnect("barrier-command-1"))
                .await
                .unwrap();
            assert!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .checkpoint_barrier
                    .is_none()
            );
            deliver_event_to_target(&endpoint, &mut peer, "message-1", "first").await;

            // Message 3 still cannot overtake message 2, which never reached
            // the target, so the daemon keeps the ordering.
            let (served, read, _write) =
                start_call(&endpoint, send_request("message-3", CHILD_ID, "third")).await;
            let third = peer.next_attempt().await;
            assert_eq!(
                third.after_event_keys,
                vec!["subagent-message-message-2".to_owned()],
                "the single newest predecessor stands for the whole prefix"
            );
            endpoint.complete(done("message-3")).unwrap();
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply["acknowledgment_required"], true, "{reply}");

            deliver_event_to_target(&endpoint, &mut peer, "message-2", "second").await;
            deliver_event_to_target(&endpoint, &mut peer, "message-3", "third").await;

            let (served, read, _write) =
                start_call(&endpoint, send_request("message-4", CHILD_ID, "fourth")).await;
            let fourth = peer.next_attempt().await;
            assert_eq!(
                fourth.after_event_keys,
                vec!["subagent-message-message-3".to_owned()]
            );
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply["acknowledgment_required"], false, "{reply}");
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "accepted", "{payload}");
            let state = endpoint.state.lock().unwrap();
            assert!(
                state.unconfirmed_send_order.is_empty(),
                "all proven predecessors and this send are pruned"
            );
            peer.shutdown();
        }

        fn queued_result(id: &str) -> SubagentToolResult {
            SubagentToolResult {
                request_id: id.into(),
                completed_at_ms: 2,
                is_error: false,
                message: serde_json::json!({"status":"queued","via":"mailbox"}).to_string(),
            }
        }

        /// Twenty daemon-routed sends that completed as `queued` must not
        /// permanently lock out the accelerator: one newest predecessor is
        /// enough, and an accepted send prunes the whole prefix.
        #[tokio::test]
        async fn twenty_queued_daemon_sends_do_not_lock_out_the_accelerator() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            set_checkpoint_barrier(&peer);
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            let (presence, _connection) = connected(&pair.parent_root);
            endpoint.presence = Some(presence);

            for index in 1..=20 {
                let request_id = format!("queued-{index}");
                let (served, read, _write) = start_call(
                    &endpoint,
                    send_request(&request_id, CHILD_ID, "queued while parked"),
                )
                .await;
                let attempt = peer.next_attempt().await;
                let expected = if index == 1 {
                    Vec::new()
                } else {
                    vec![format!("subagent-message-queued-{}", index - 1)]
                };
                assert_eq!(attempt.after_event_keys, expected, "send {index}");
                endpoint.complete(queued_result(&request_id)).unwrap();
                let reply = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(reply["acknowledgment_required"], true, "{reply}");
            }
            {
                let state = endpoint.state.lock().unwrap();
                assert_eq!(state.unconfirmed_send_order[CHILD_ID].len(), 20);
                assert!(state.peer_accepted_requests.is_empty());
            }

            peer.relay
                .write(|relay| relay.cancel_checkpoint_barrier_on_disconnect("barrier-command-1"))
                .await
                .unwrap();
            // The daemon's catch-up reaches the 20th event; by FIFO the target
            // holds everything before it.
            deliver_event_to_target(&endpoint, &mut peer, "queued-20", "queued while parked").await;

            let (served, read, _write) = start_call(
                &endpoint,
                send_request("after-outage", CHILD_ID, "now live"),
            )
            .await;
            let attempt = peer.next_attempt().await;
            assert_eq!(
                attempt.after_event_keys,
                vec!["subagent-message-queued-20".to_owned()]
            );
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply_payload(&reply)["status"], "accepted");
            let state = endpoint.state.lock().unwrap();
            assert!(
                state.unconfirmed_send_order.is_empty(),
                "the whole 20-entry prefix is pruned"
            );
            peer.shutdown();
        }

        /// Two concurrent calls for one request ID must not submit twice or
        /// withdraw while the first submission is still in flight.
        #[tokio::test]
        async fn concurrent_identical_send_submits_once_and_never_withdraws() {
            let pair = WorkerPair::new(INSTANCE);
            let (step, release) = delayed();
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, vec![step]).await;
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            // The daemon is already unavailable, so the old code's withdrawal
            // check is live for the second caller while the first is blocked.
            endpoint.presence = Some(unavailable(&pair.parent_root));
            let request = send_request("same-request", CHILD_ID, "keep going");

            let (first_served, first_read, _first_write) =
                start_call(&endpoint, request.clone()).await;
            assert_eq!(
                peer.next_attempt().await.event_key,
                "subagent-message-same-request"
            );

            let (second_served, second_read, _second_write) = start_call(&endpoint, request).await;
            tokio::time::sleep(Duration::from_millis(100)).await;
            {
                let state = endpoint.state.lock().unwrap();
                assert!(
                    state.peer_send_in_flight.contains("same-request"),
                    "the first caller still owns the submission"
                );
                assert!(
                    state.requests.contains_key("same-request"),
                    "the waiting caller must never withdraw the request"
                );
                assert!(!state.answered_without_ack.contains("same-request"));
            }
            // No second submit while the first is in flight.
            peer.no_attempt().await;

            release.send(()).unwrap();
            let first = read_reply(first_read).await;
            first_served.await.unwrap().unwrap();
            let second = read_reply(second_read).await;
            second_served.await.unwrap().unwrap();

            assert_eq!(first["acknowledgment_required"], false, "{first}");
            assert_eq!(second["acknowledgment_required"], false, "{second}");
            assert_eq!(reply_payload(&first)["status"], "accepted");
            assert_eq!(reply_payload(&second)["status"], "accepted");
            {
                let state = endpoint.state.lock().unwrap();
                assert!(state.peer_accepted_requests.contains("same-request"));
                assert!(state.answered_without_ack.contains("same-request"));
                assert!(!state.peer_send_in_flight.contains("same-request"));
            }
            peer.no_attempt().await;
            peer.shutdown();
        }

        /// A caller retrying an already-accelerated request gets the same
        /// synthetic answer without a second submit or ordering entry.
        #[tokio::test]
        async fn retried_accelerated_send_returns_the_same_answer_without_resending() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            let request = send_request("request-7", CHILD_ID, "keep going");

            let (served, read, _write) = start_call(&endpoint, request.clone()).await;
            let first = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply_payload(&first)["status"], "accepted");
            assert_eq!(
                peer.next_attempt().await.event_key,
                "subagent-message-request-7"
            );

            let (served, read, _write) = start_call(&endpoint, request).await;
            let retried = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply_payload(&retried)["status"], "accepted", "{retried}");
            assert_eq!(retried["acknowledgment_required"], false, "{retried}");
            peer.no_attempt().await;
            let state = endpoint.state.lock().unwrap();
            assert_eq!(state.requests.len(), 1);
            assert!(state.unconfirmed_send_order.is_empty());
            assert!(state.peer_accepted_requests.contains("request-7"));
            peer.shutdown();
        }

        /// A retry of an outcome-unknown send must not claim acceptance unless
        /// a target actually confirms the idempotent resubmit.
        #[tokio::test]
        async fn retried_outcome_unknown_send_claims_acceptance_only_when_target_confirms() {
            // The target vanished after a post-write accept, so no retry can
            // confirm it while it stays unreachable.
            {
                let pair = WorkerPair::new(INSTANCE);
                let mut peer = TestPeer::spawn_once(
                    pair.child_root.clone(),
                    CHILD_ID,
                    vec![PeerStep::AcceptThenDrop],
                )
                .await;
                let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
                endpoint.presence = Some(unavailable(&pair.parent_root));
                let request = send_request("unknown-retry", CHILD_ID, "keep going");

                let (served, read, _write) = start_call(&endpoint, request.clone()).await;
                let first = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(
                    reply_payload(&first)["status"],
                    "daemon_unavailable_outcome_unknown"
                );
                assert!(
                    peer.next_attempt()
                        .await
                        .event_key
                        .ends_with("unknown-retry")
                );
                assert!(
                    endpoint
                        .state
                        .lock()
                        .unwrap()
                        .peer_accepted_requests
                        .is_empty()
                );

                let (served, read, _write) = start_call(&endpoint, request).await;
                let retried = read_reply(read).await;
                served.await.unwrap().unwrap();
                let payload = reply_payload(&retried);
                assert_eq!(
                    payload["status"], "daemon_unavailable_outcome_unknown",
                    "a retry of an unknown outcome must not claim acceptance: {payload}"
                );
                assert_eq!(retried["acknowledgment_required"], false, "{retried}");
                peer.no_attempt().await;
                let state = endpoint.state.lock().unwrap();
                assert!(state.peer_accepted_requests.is_empty());
                assert!(state.answered_without_ack.contains("unknown-retry"));
                assert!(state.requests.contains_key("unknown-retry"));
                drop(state);
                peer.shutdown();
            }

            // The target recovers and its Layer-1 dedup confirms the same
            // command ID, so the retry may report acceptance.
            {
                let pair = WorkerPair::new(INSTANCE);
                let mut peer = TestPeer::spawn(
                    pair.child_root.clone(),
                    CHILD_ID,
                    vec![
                        PeerStep::AcceptThenDrop,
                        PeerStep::DropConnection,
                        PeerStep::Relay,
                    ],
                )
                .await;
                let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
                endpoint.presence = Some(unavailable(&pair.parent_root));
                let request = send_request("recovered-retry", CHILD_ID, "keep going");

                let (served, read, _write) = start_call(&endpoint, request.clone()).await;
                let first = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(
                    reply_payload(&first)["status"],
                    "daemon_unavailable_outcome_unknown"
                );
                assert!(
                    !endpoint
                        .state
                        .lock()
                        .unwrap()
                        .peer_accepted_requests
                        .contains("recovered-retry")
                );
                assert_eq!(
                    peer.next_attempt().await.command_id,
                    peer.next_attempt().await.command_id
                );

                let (served, read, _write) = start_call(&endpoint, request).await;
                let retried = read_reply(read).await;
                served.await.unwrap().unwrap();
                let payload = reply_payload(&retried);
                assert_eq!(payload["status"], "accepted", "{payload}");
                assert_eq!(retried["acknowledgment_required"], false, "{retried}");
                assert_eq!(
                    peer.next_attempt().await.event_key,
                    "subagent-message-recovered-retry"
                );
                {
                    let state = endpoint.state.lock().unwrap();
                    assert!(state.peer_accepted_requests.contains("recovered-retry"));
                    assert!(state.answered_without_ack.contains("recovered-retry"));
                }
                assert_eq!(
                    peer.relay
                        .read(|relay| relay.operational_state())
                        .await
                        .undelivered_mailbox_event_keys,
                    vec!["subagent-message-recovered-retry"],
                    "the idempotent retry confirms the accepted event exactly once"
                );
                peer.shutdown();
            }
        }

        /// A daemon poll that reconnects while the resubmit is in flight makes
        /// the unknown-outcome decision resume waiting instead of arming a
        /// stale outage notice.
        #[tokio::test(start_paused = true)]
        async fn reconnected_daemon_prevents_a_stale_unknown_outcome() {
            let pair = WorkerPair::new(INSTANCE);
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            let presence = Arc::new(DaemonPresence::open_with_grace(
                &pair.parent_root,
                Duration::from_secs(45),
            ));
            endpoint.presence = Some(presence.clone());
            endpoint.enqueue(request("still-running")).unwrap();
            let mut waiter = endpoint.register_waiter("still-running");
            tokio::time::advance(Duration::from_secs(45)).await;
            assert!(presence.is_queue_unavailable_now());
            // The resubmit took long enough for the daemon to reconnect and
            // start polling again.
            let connection = presence.connect();
            presence.queue_drained(connection.connection_id());
            assert!(!presence.is_queue_unavailable_now());

            let reply = endpoint
                .finish_unknown_outcome("still-running", "send_message", &presence, &mut waiter)
                .unwrap();
            assert!(
                reply.is_none(),
                "a fresh poll must resume the ordinary wait"
            );
            let state = endpoint.state.lock().unwrap();
            assert!(!state.answered_without_ack.contains("still-running"));
            assert!(state.requests.contains_key("still-running"));
            drop(state);
            assert!(
                !pair.parent_root.join(DAEMON_RETURN_NOTICE_FILE).exists(),
                "no stale outage notice may be armed"
            );
        }

        /// The daemon's claim and the peer-send slot are one serialized
        /// decision: while a peer submission owns an ID the claim is a
        /// retryable refusal, and after it settles the claim returns the
        /// committed mailbox route atomically.
        #[test]
        fn claim_is_refused_during_a_peer_send_and_returns_the_route_after() {
            use mj_core::relay::{RelayErrorCode, RelayResponseBody, RelayResponsePayload};

            let pair = WorkerPair::new(INSTANCE);
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint
                .enqueue(send_request("claimed-during-send", CHILD_ID, "keep going"))
                .unwrap();
            let send = endpoint
                .local_peer
                .as_ref()
                .unwrap()
                .prepare_send_message(CHILD_ID, "claimed-during-send", "keep going", 7)
                .unwrap();
            let guard = match endpoint
                .reclaim_peer_send("claimed-during-send", &send)
                .unwrap()
            {
                PeerSendReclaim::Acquired { guard, .. } => guard,
                _ => panic!("expected the peer slot"),
            };
            endpoint
                .commit_peer_mailbox_route("claimed-during-send", &send.event_key)
                .unwrap();

            let direct = endpoint
                .claim_requests(&["claimed-during-send".into()])
                .unwrap_err();
            assert!(matches!(
                direct,
                ClaimRequestsError::PeerSendInFlight(ref ids)
                    if ids == &vec!["claimed-during-send".to_owned()]
            ));
            assert!(
                !endpoint
                    .state
                    .lock()
                    .unwrap()
                    .claimed_requests
                    .contains("claimed-during-send"),
                "a refused claim must not mutate the queue"
            );
            let body = crate::worker_runtime::unix::claim_subagent_requests_body(
                Some(&endpoint),
                &["claimed-during-send".into()],
                mj_core::relay::RELAY_PROTOCOL_VERSION,
            );
            match body {
                RelayResponseBody::Error { error } => {
                    assert_eq!(error.code, RelayErrorCode::InvalidState);
                    assert!(error.retryable, "the dispatcher must retry the claim");
                }
                other => panic!("expected a retryable refusal: {other:?}"),
            }
            drop(guard);

            let claims = endpoint
                .claim_requests(&["claimed-during-send".into()])
                .unwrap();
            assert_eq!(claims.claimed, ["claimed-during-send"]);
            assert_eq!(
                claims.peer_event_keys.get("claimed-during-send"),
                Some(&send.event_key)
            );
            let stored: QueueState = serde_json::from_slice(
                &std::fs::read(pair.parent_root.join(SUBAGENT_QUEUE)).unwrap(),
            )
            .unwrap();
            assert_eq!(
                stored.peer_mailbox_event_keys.get("claimed-during-send"),
                Some(&send.event_key)
            );
            assert_eq!(
                claims.peer_accepted_request_ids,
                ["claimed-during-send"],
                "the committed route travels with the claim"
            );
            let body = crate::worker_runtime::unix::claim_subagent_requests_body(
                Some(&endpoint),
                &["claimed-during-send".into()],
                mj_core::relay::RELAY_PROTOCOL_VERSION,
            );
            let old = crate::worker_runtime::unix::claim_subagent_requests_body(
                Some(&endpoint),
                &["claimed-during-send".into()],
                mj_core::relay::RELAY_PEER_DELIVERY_EVIDENCE_PROTOCOL - 1,
            );
            assert!(
                !serde_json::to_string(&old)
                    .unwrap()
                    .contains("peer_may_have_delivered_request_ids")
            );
            assert!(
                serde_json::to_string(&body)
                    .unwrap()
                    .contains("peer_may_have_delivered_request_ids")
            );
            assert!(
                !serde_json::to_string(&old)
                    .unwrap()
                    .contains("peer_event_keys")
            );
            assert!(
                serde_json::to_string(&body)
                    .unwrap()
                    .contains(&send.event_key)
            );
            endpoint
                .clear_peer_delivery_unconfirmed("claimed-during-send")
                .unwrap();
            let refused = endpoint
                .claim_requests(&["claimed-during-send".into()])
                .unwrap();
            assert_eq!(refused.peer_accepted_request_ids, ["claimed-during-send"]);
            assert!(refused.peer_may_have_delivered_request_ids.is_empty());
            match body {
                RelayResponseBody::Ok {
                    payload:
                        RelayResponsePayload::SubagentRequestsClaimed {
                            claimed,
                            peer_accepted_request_ids,
                            ..
                        },
                } => {
                    assert_eq!(claimed, ["claimed-during-send"]);
                    assert_eq!(peer_accepted_request_ids, ["claimed-during-send"]);
                }
                other => panic!("expected an atomic claim reply: {other:?}"),
            }
            endpoint
                .complete(SubagentToolResult {
                    request_id: "claimed-during-send".into(),
                    completed_at_ms: 1,
                    is_error: false,
                    message: "done".into(),
                })
                .unwrap();
            let stored: QueueState = serde_json::from_slice(
                &std::fs::read(pair.parent_root.join(SUBAGENT_QUEUE)).unwrap(),
            )
            .unwrap();
            assert!(
                !stored
                    .peer_mailbox_event_keys
                    .contains_key("claimed-during-send")
            );
        }

        #[tokio::test]
        async fn refused_retry_preserves_prior_lost_ack_evidence() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(
                pair.child_root.clone(),
                CHILD_ID,
                vec![PeerStep::AcceptThenDrop, PeerStep::Refuse],
            )
            .await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            let request = send_request("lost-then-refused", CHILD_ID, "keep going");
            endpoint.enqueue(request.clone()).unwrap();
            let send = endpoint
                .local_peer
                .as_ref()
                .unwrap()
                .prepare_send_message(CHILD_ID, "lost-then-refused", "keep going", 7)
                .unwrap();
            let first = peer_client::submit_peer_mailbox_with_commit(
                &send.target,
                &send.event,
                &[],
                || endpoint.commit_peer_mailbox_route("lost-then-refused", &send.event_key),
            )
            .await
            .unwrap();
            assert_eq!(first, PeerSubmitOutcome::LostAck);
            let (served, read, _write) = start_call(&endpoint, request).await;
            peer.next_attempt().await;
            peer.next_attempt().await;
            let claim = tokio::time::timeout(Duration::from_secs(10), async {
                loop {
                    match endpoint.claim_requests(&["lost-then-refused".into()]) {
                        Ok(claim) => break claim,
                        Err(ClaimRequestsError::PeerSendInFlight(_)) => {
                            tokio::task::yield_now().await
                        }
                        Err(error) => panic!("unexpected claim error: {error:?}"),
                    }
                }
            })
            .await
            .unwrap();
            assert_eq!(
                claim.peer_may_have_delivered_request_ids,
                ["lost-then-refused"]
            );
            assert!(
                endpoint
                    .state
                    .lock()
                    .unwrap()
                    .peer_delivery_unconfirmed
                    .contains("lost-then-refused")
            );
            endpoint.complete(done("lost-then-refused")).unwrap();
            let _ = read_reply(read).await;
            served.await.unwrap().unwrap();
            peer.shutdown();
        }

        #[tokio::test]
        async fn first_peer_refusal_clears_unconfirmed_delivery() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer =
                TestPeer::spawn(pair.child_root.clone(), CHILD_ID, vec![PeerStep::Refuse]).await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            let (served, read, _write) =
                start_call(&endpoint, send_request("first-refusal", CHILD_ID, "hello")).await;
            peer.next_attempt().await;
            let claim = tokio::time::timeout(Duration::from_secs(10), async {
                loop {
                    match endpoint.claim_requests(&["first-refusal".into()]) {
                        Ok(claim) => break claim,
                        Err(ClaimRequestsError::PeerSendInFlight(_)) => {
                            tokio::task::yield_now().await
                        }
                        Err(error) => panic!("unexpected claim error: {error:?}"),
                    }
                }
            })
            .await
            .unwrap();
            assert_eq!(claim.peer_accepted_request_ids, ["first-refusal"]);
            assert!(claim.peer_may_have_delivered_request_ids.is_empty());
            endpoint.complete(done("first-refusal")).unwrap();
            let _ = read_reply(read).await;
            served.await.unwrap().unwrap();
            peer.shutdown();
        }

        /// Once the daemon claimed a request, a retry never takes the peer slot
        /// or submits over the peer socket.
        #[tokio::test]
        async fn daemon_claimed_request_is_not_submitted_over_the_peer_socket() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));
            let request = send_request("daemon-first", CHILD_ID, "keep going");
            endpoint.enqueue(request.clone()).unwrap();
            let claims = endpoint.claim_requests(&["daemon-first".into()]).unwrap();
            assert_eq!(claims.claimed, ["daemon-first"]);

            let (served, read, _write) = start_call(&endpoint, request).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(
                reply_payload(&reply)["status"],
                "daemon_unavailable_outcome_unknown"
            );
            peer.no_attempt().await;
            let state = endpoint.state.lock().unwrap();
            assert!(!state.peer_send_in_flight.contains("daemon-first"));
            assert!(state.requests.contains_key("daemon-first"));
            assert!(
                !state
                    .unconfirmed_send_order
                    .values()
                    .flatten()
                    .any(|(id, _)| id == "daemon-first"),
                "a daemon-claimed request never joins the peer ordering"
            );
            peer.shutdown();
        }

        /// A sender crash after the target accepted the submit leaves the
        /// durable route and uncertainty behind. After restart the daemon sees
        /// the mailbox route, and an outage retry is outcome-unknown instead of
        /// a withdrawal.
        #[tokio::test]
        async fn a_crashed_sender_keeps_the_mailbox_route_and_never_withdraws() {
            let pair = WorkerPair::new(INSTANCE);
            let peer = TestPeer::spawn_once(
                pair.child_root.clone(),
                CHILD_ID,
                vec![PeerStep::AcceptThenDrop],
            )
            .await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint
                .enqueue(send_request("crash-route", CHILD_ID, "keep going"))
                .unwrap();
            let send = endpoint
                .local_peer
                .as_ref()
                .unwrap()
                .prepare_send_message(CHILD_ID, "crash-route", "keep going", 7)
                .unwrap();
            let outcome = peer_client::submit_peer_mailbox_with_commit(
                &send.target,
                &send.event,
                &[],
                || endpoint.commit_peer_mailbox_route("crash-route", &send.event_key),
            )
            .await
            .unwrap();
            assert_eq!(outcome, PeerSubmitOutcome::LostAck);
            drop(endpoint);
            peer.shutdown();

            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            {
                let state = endpoint.state.lock().unwrap();
                assert!(state.peer_accepted_requests.is_empty());
                assert!(state.peer_send_in_flight.is_empty());
                assert!(state.peer_mailbox_routed_requests.contains("crash-route"));
                assert!(state.peer_delivery_unconfirmed.contains("crash-route"));
            }
            let mut feed = SubagentFeed::default();
            let page = feed.poll(Some(&endpoint), None).unwrap();
            assert_eq!(
                page.peer_accepted_request_ids,
                vec!["crash-route".to_owned()],
                "the committed mailbox route survives the crash"
            );

            endpoint.presence = Some(unavailable(&pair.parent_root));
            let (served, read, _write) = start_call(
                &endpoint,
                send_request("crash-route", CHILD_ID, "keep going"),
            )
            .await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(
                reply_payload(&reply)["status"],
                "daemon_unavailable_outcome_unknown",
                "an unconfirmed delivery is never withdrawn: {reply}"
            );
            {
                let state = endpoint.state.lock().unwrap();
                assert!(state.requests.contains_key("crash-route"));
                assert!(state.peer_mailbox_routed_requests.contains("crash-route"));
            }

            let claims = endpoint.claim_requests(&["crash-route".into()]).unwrap();
            assert_eq!(claims.claimed, ["crash-route"]);
            assert_eq!(claims.peer_accepted_request_ids, ["crash-route"]);
        }

        /// On a single-threaded runtime, a waiter that finds the peer slot in
        /// flight must yield rather than spin while the daemon is unavailable.
        #[tokio::test]
        async fn waiting_for_the_daemon_yields_while_a_peer_send_is_in_flight() {
            use std::sync::atomic::{AtomicBool, Ordering};

            let pair = WorkerPair::new(INSTANCE);
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(Arc::new(DaemonPresence::open_with_grace(
                &pair.parent_root,
                Duration::ZERO,
            )));
            endpoint
                .enqueue(send_request("peer-busy", CHILD_ID, "keep going"))
                .unwrap();
            let send = endpoint
                .local_peer
                .as_ref()
                .unwrap()
                .prepare_send_message(CHILD_ID, "peer-busy", "keep going", 7)
                .unwrap();
            endpoint
                .commit_peer_mailbox_route("peer-busy", &send.event_key)
                .unwrap();
            let guard = match endpoint.reclaim_peer_send("peer-busy", &send).unwrap() {
                PeerSendReclaim::Acquired { guard, .. } => guard,
                _ => panic!("expected the peer slot"),
            };
            let mut waiter = endpoint.register_waiter("peer-busy");
            let yielded = Arc::new(AtomicBool::new(false));
            let flag = yielded.clone();
            mj_core::runtime::spawn(async move {
                tokio::time::sleep(Duration::from_millis(50)).await;
                flag.store(true, Ordering::SeqCst);
            });
            std::thread::spawn(move || {
                std::thread::sleep(std::time::Duration::from_millis(200));
                drop(guard);
            });
            let deadline = Instant::now() + Duration::from_secs(2);
            let reply = tokio::time::timeout(
                Duration::from_secs(5),
                endpoint.wait_for_daemon_result("peer-busy", "send_message", deadline, &mut waiter),
            )
            .await
            .expect("the waiter must not starve the runtime")
            .unwrap();
            assert!(
                yielded.load(Ordering::SeqCst),
                "another task must run while the peer slot is in flight"
            );
            assert!(
                reply.1.expect("an outcome-unknown reply").is_error,
                "an unconfirmed delivery must not be withdrawn"
            );
        }

        /// Cross-instance roots, short prefixes, reviewers, oracles, and
        /// older-protocol siblings all fall through to the daemon. With the
        /// daemon already unavailable they fail fast and cleanly.
        #[tokio::test]
        async fn non_colocated_targets_fall_through_and_fail_fast() {
            // A short prefix never resolves locally: the daemon must apply its
            // global ambiguity check.
            {
                let pair = WorkerPair::new(INSTANCE);
                let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
                endpoint.presence = Some(unavailable(&pair.parent_root));
                let (served, read, _write) = start_call(
                    &endpoint,
                    send_request("short", &CHILD_ID[..16], "keep going"),
                )
                .await;
                let reply = read_reply(read).await;
                served.await.unwrap().unwrap();
                let payload = reply_payload(&reply);
                assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
                assert!(endpoint.state.lock().unwrap().requests.is_empty());
            }

            // A sibling created by another Mjolnir instance shares the host
            // but not this queue's ordering scope.
            {
                let pair = WorkerPair::new(INSTANCE);
                crate::worker_runtime::peer_client::test_support::write_worker_identity(
                    &pair.child_root,
                    CHILD_ID,
                    Some(PARENT_ID),
                    Some(mj_core::subagent::SubagentKind::Worker),
                    false,
                    "another-instance",
                );
                let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
                endpoint.presence = Some(unavailable(&pair.parent_root));
                let (served, read, _write) =
                    start_call(&endpoint, send_request("cross", CHILD_ID, "keep going")).await;
                let reply = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(reply_payload(&reply)["status"], "daemon_unavailable");
                assert!(endpoint.state.lock().unwrap().requests.is_empty());
            }

            // Reviewer children and this session's own oracle are never a
            // peer mailbox target.
            for (id, kind, oracle) in [
                (
                    REVIEWER_ID,
                    mj_core::subagent::SubagentKind::Reviewer,
                    false,
                ),
                (
                    "cccccccccccccccccccccccccccccccc",
                    mj_core::subagent::SubagentKind::Oracle,
                    true,
                ),
            ] {
                let pair = WorkerPair::new(INSTANCE);
                crate::worker_runtime::peer_client::test_support::write_worker_identity(
                    &pair.temporary.path().join(id),
                    id,
                    Some(PARENT_ID),
                    Some(kind),
                    oracle,
                    INSTANCE,
                );
                let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
                endpoint.presence = Some(unavailable(&pair.parent_root));
                let (served, read, _write) =
                    start_call(&endpoint, send_request("special", id, "keep going")).await;
                let reply = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(reply_payload(&reply)["status"], "daemon_unavailable");
            }

            // A sibling on an older relay protocol refuses the hello before
            // any submit frame, which is a safe fallback.
            {
                let pair = WorkerPair::new(INSTANCE);
                let mut peer = TestPeer::spawn(
                    pair.child_root.clone(),
                    CHILD_ID,
                    vec![PeerStep::IncompatibleProtocol],
                )
                .await;
                let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
                endpoint.presence = Some(unavailable(&pair.parent_root));
                let (served, read, _write) =
                    start_call(&endpoint, send_request("old", CHILD_ID, "keep going")).await;
                let reply = read_reply(read).await;
                served.await.unwrap().unwrap();
                assert_eq!(reply["accepted"], false, "{reply}");
                assert_eq!(reply_payload(&reply)["status"], "daemon_unavailable");
                peer.no_attempt().await;
                peer.shutdown();
            }
        }

        /// Daemon catch-up: the claim and completion retire the accelerated
        /// caller's receipt, and the target's Layer-1 dedup means no second
        /// turn starts.
        #[tokio::test]
        async fn daemon_catch_up_completes_an_accelerated_send_without_a_receipt_leak() {
            let pair = WorkerPair::new(INSTANCE);
            let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-8", CHILD_ID, "keep going")).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            assert_eq!(reply_payload(&reply)["status"], "accepted");
            assert_eq!(
                peer.next_attempt().await.event_key,
                "subagent-message-request-8"
            );

            let claims = endpoint.claim_requests(&["request-8".into()]).unwrap();
            assert_eq!(claims.claimed, ["request-8"]);
            endpoint.complete(done("request-8")).unwrap();
            {
                let state = endpoint.state.lock().unwrap();
                assert!(
                    state.caller_acknowledged.contains("request-8"),
                    "a completion of an answered-without-ack request supplies the receipt"
                );
                assert!(!state.answered_without_ack.contains("request-8"));
                assert!(state.claimed_requests.is_empty());
                assert!(state.requests.is_empty());
            }
            endpoint
                .acknowledge_replies(&["request-8".into()], false)
                .unwrap();
            assert!(
                !endpoint.result_path("request-8").exists(),
                "the receipt retires once the daemon acknowledges its page"
            );

            // The daemon's catch-up delivery submits the same deterministic
            // command id; the target dedups it instead of waking twice.
            deliver_event_to_target(&endpoint, &mut peer, "request-8", "keep going").await;
            assert_eq!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys,
                vec!["subagent-message-request-8"]
            );
            peer.shutdown();
        }

        /// The synthetic reply's note and delivery mode mirror the daemon's
        /// post-`#1717` result for a turn-boundary mailbox delivery.
        #[tokio::test]
        async fn accelerated_reply_matches_the_daemon_delivery_boundary_shape() {
            let pair = WorkerPair::new(INSTANCE);
            let peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            peer.relay
                .write(|relay| relay.set_mailbox_delivery_mode(MailboxDeliveryMode::TurnBoundary))
                .await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();

            let (served, read, _write) =
                start_call(&endpoint, send_request("request-9", CHILD_ID, "keep going")).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "accepted", "{payload}");
            assert_eq!(payload["mailbox_delivery"], "turn_boundary", "{payload}");
            assert_eq!(
                payload["note"],
                "If the recipient is working, delivery is deferred until its current turn ends."
            );
            peer.shutdown();
        }

        /// Reusing a request ID that already names another queued operation
        /// stays bound to the original queued target/action and never delivers
        /// to a different sibling.
        #[tokio::test]
        async fn repeated_request_id_stays_bound_to_original_queued_target() {
            const CHILD_B_ID: &str = "11111111111111111111111111111111";

            let pair = WorkerPair::new(INSTANCE);
            let child_b_root = pair.parent_root.parent().unwrap().join(CHILD_B_ID);
            crate::worker_runtime::peer_client::test_support::write_worker_identity(
                &child_b_root,
                CHILD_B_ID,
                Some(PARENT_ID),
                Some(mj_core::subagent::SubagentKind::Worker),
                false,
                INSTANCE,
            );

            let peer_a = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            let peer_b = TestPeer::spawn(child_b_root, CHILD_B_ID, Vec::new()).await;
            let endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();

            // Case 1: an already-queued send to child A, retried with the same
            // request ID pointing at child B, must deliver only to child A.
            endpoint
                .enqueue(send_request("shared-id", CHILD_ID, "for child A"))
                .unwrap();
            let (served, read, _write) = start_call(
                &endpoint,
                send_request("shared-id", CHILD_B_ID, "for child B"),
            )
            .await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "accepted", "{payload}");
            assert_eq!(payload["child_session_id"], CHILD_ID, "{payload}");
            assert_eq!(
                peer_a
                    .relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys,
                vec!["subagent-message-shared-id"]
            );
            assert!(
                peer_b
                    .relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys
                    .is_empty(),
                "child B must never receive an event for a request ID bound to child A"
            );

            // Case 2: an already-queued non-send operation (ListAgents),
            // retried with a send targeting child B, must stay bound to the
            // original daemon-only operation and never contact child B.
            endpoint
                .enqueue(SubagentToolRequest {
                    originating_command_id: None,
                    request_id: "list-id".into(),
                    created_at_ms: 7,
                    action: SubagentToolAction::ListAgents,
                })
                .unwrap();
            let (served_list, read_list, _write_list) = start_call(
                &endpoint,
                send_request("list-id", CHILD_B_ID, "must not deliver"),
            )
            .await;
            tokio::task::yield_now().await;
            endpoint.complete(done("list-id")).unwrap();
            let list_reply = read_reply(read_list).await;
            served_list.await.unwrap().unwrap();
            assert_eq!(list_reply["result"]["message"], "done", "{list_reply}");
            assert!(
                peer_b
                    .relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys
                    .is_empty(),
                "child B must never receive an event for a request ID bound to ListAgents"
            );

            peer_a.shutdown();
            peer_b.shutdown();
        }

        /// When one caller withdraws a request during an outage, a concurrent
        /// waiter that had seen the peer slot busy must observe the withdrawal
        /// instead of reclaiming and delivering the withdrawn send.
        #[tokio::test]
        async fn withdrawn_send_is_never_reclaimed_by_a_concurrent_waiter() {
            let pair = WorkerPair::new(INSTANCE);
            let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
            endpoint.presence = Some(unavailable(&pair.parent_root));

            let req = send_request("withdrawn-race", CHILD_ID, "do not deliver after withdraw");
            let prepared = endpoint.prepare_peer_send(&req).unwrap();
            // Simulate caller 1 having enqueued and acquired the peer slot,
            // while caller 2 queues behind it in `run_peer_send` (Busy).
            let (accepted, cached, _, plan1) = endpoint
                .enqueue_marked_at_origin_with(req.clone(), None, Some(prepared.clone()))
                .unwrap();
            assert!(accepted && cached.is_none());
            let guard1 = plan1.expect("caller 1 owns slot").guard.expect("guard");

            let (served2, read2, _write2) = start_call(&endpoint, req).await;
            // Let caller 2 reach `wait_for_peer_send_release` before caller 1
            // withdraws the request.
            for _ in 0..10 {
                tokio::task::yield_now().await;
            }

            // Caller 1 fell back before writing, released its guard, and
            // withdrew the request during the outage.
            drop(guard1);
            let withdrawn = endpoint
                .answer_unavailable(
                    "withdrawn-race",
                    "send_message",
                    endpoint.presence.as_ref().unwrap(),
                )
                .unwrap();
            assert!(matches!(withdrawn, UnavailableReply::Withdrawn { .. }));

            // Even if the peer comes online immediately after withdrawal,
            // caller 2 must see `Withdrawn` and never deliver the message.
            let peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
            let reply2 = read_reply(read2).await;
            served2.await.unwrap().unwrap();
            assert_eq!(reply2["accepted"], false, "{reply2}");
            assert_eq!(
                reply_payload(&reply2)["status"],
                "daemon_unavailable",
                "{reply2}"
            );
            assert!(
                peer.relay
                    .read(|relay| relay.operational_state())
                    .await
                    .undelivered_mailbox_event_keys
                    .is_empty(),
                "a withdrawn send must never be delivered after a caller was told it was safe to retry"
            );
            peer.shutdown();
        }
    }
}

#[derive(Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct SocketReply {
    accepted: bool,
    #[serde(default)]
    acknowledgment_required: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    result: Option<SubagentToolResult>,
    /// Set only when `result` is absent.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    daemon: Option<DaemonContact>,
}

pub(super) fn open_endpoint(
    root: &Path,
    relay: Arc<crate::relay::RelayCell>,
    subagent_kind: Option<mj_core::subagent::SubagentKind>,
    handback_tool: bool,
    presence: Option<Arc<super::daemon_presence::DaemonPresence>>,
) -> Result<SubagentEndpoint> {
    let mut endpoint = SubagentEndpoint::open(root)?;
    endpoint.presence = presence;
    endpoint.relay = Some(relay);
    endpoint.subagent_kind = subagent_kind;
    endpoint.handback_tool = handback_tool;
    Ok(endpoint)
}

pub(super) fn serve(
    runtime: &tokio::runtime::Handle,
    root: &Path,
    endpoint: &SubagentEndpoint,
) -> Result<SubagentSocketGuard> {
    let path = root.join(SUBAGENT_SOCKET);
    let _ = std::fs::remove_file(&path);
    let _entered = runtime.enter();
    let (listener, socket) = mj_core::local_sockets::bind_owned_local_listener(&path)
        .with_context(|| format!("bind sub-agent socket {}", path.display()))?;
    let service = endpoint.clone();
    let task = mj_core::runtime::spawn_on(runtime, async move {
        let mut tasks = tokio::task::JoinSet::new();
        loop {
            tokio::select! {
                finished = tasks.join_next(), if !tasks.is_empty() => {
                    if let Some(Err(error)) = finished {
                        tracing::error!(%error, "sub-agent socket task panicked");
                    }
                }
                accepted = listener.accept_pending(), if tasks.len() < MAX_SOCKET_TASKS => {
                    let pending = match accepted {
                        Ok(pending) => pending,
                        Err(error) => {
                            tracing::warn!(%error, "sub-agent socket accept failed");
                            tokio::time::sleep(Duration::from_millis(100)).await;
                            continue;
                        }
                    };
                    let service = service.clone();
                    tasks.spawn(async move {
                        let stream = match pending.finish().await { Ok(stream) => stream, Err(error) => { tracing::warn!(%error, "sub-agent socket authentication failed"); return; } };
                        if let Err(error) = serve_one(stream, service).await {
                            tracing::warn!(error = %format!("{error:#}"), "sub-agent MCP dispatch failed");
                        }
                    });
                }
            }
        }
    });
    Ok(SubagentSocketGuard {
        task,
        socket: Some(socket),
    })
}

pub(super) struct SubagentSocketGuard {
    task: mj_core::runtime::JoinHandle<()>,
    socket: Option<mj_core::local_sockets::SocketGuard>,
}

impl Drop for SubagentSocketGuard {
    fn drop(&mut self) {
        self.task.abort();
        self.socket.take();
    }
}

async fn serve_one(
    stream: impl Into<mj_core::local_sockets::LocalStream>,
    endpoint: SubagentEndpoint,
) -> Result<()> {
    let (read, mut write) = stream.into().into_split();
    let mut reader = BufReader::new(read);
    let line = tokio::time::timeout(
        SOCKET_IO_DEADLINE,
        super::unix::read_bounded_line(&mut reader, mj_core::relay::RELAY_COMMAND_BYTE_BUDGET),
    )
    .await
    .context("sub-agent request read timed out")??
    .context("sub-agent request ended before a frame")?;
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum SocketRequest {
        Acknowledge { acknowledge_result: String },
        Tool(SubagentToolRequest),
    }
    let request = match serde_json::from_str(&line).context("parse sub-agent request")? {
        SocketRequest::Tool(request) => request,
        SocketRequest::Acknowledge { acknowledge_result } => {
            endpoint.acknowledge_replies(&[acknowledge_result], true)?;
            return write_reply(
                &mut write,
                SocketReply {
                    accepted: true,
                    acknowledgment_required: false,
                    result: None,
                    daemon: None,
                },
            )
            .await;
        }
    };
    let reply = execute_request(request, &endpoint).await?;
    write_reply(&mut write, reply).await
}

async fn execute_request(
    mut request: SubagentToolRequest,
    endpoint: &SubagentEndpoint,
) -> Result<SocketReply> {
    // Enqueue and direct peer delivery share one admission with the cut.
    // Even read-only tools persist a request in the daemon queue.
    let mutation_guard = endpoint.try_enter_quiesce_mutation()?;
    // Origin attribution belongs to this worker, never to the socket caller.
    request.originating_command_id = None;
    let lane = if matches!(
        request.action,
        mj_core::subagent::SubagentToolAction::Spawn { .. }
            | mj_core::subagent::SubagentToolAction::SpawnOrchestrator { .. }
    ) {
        &endpoint.admission.long
    } else {
        &endpoint.admission.control
    };
    let Ok(_admission) = lane.clone().try_acquire_owned() else {
        let body = SocketReply { accepted: false, acknowledgment_required: false, result: Some(SubagentToolResult {
            request_id: request.request_id, completed_at_ms: mj_core::clock::epoch_millis(),
            is_error: true, message: "Sub-agent request was not accepted: this operation's queue is full; retry later.".into(),
        }), daemon: None };
        return Ok(body);
    };
    let request_id = request.request_id.clone();
    let deadline_budget = mj_worker_mcp::subagent_mcp::REPLY_TIMEOUT - WORKER_REPLY_MARGIN;
    let queued_input = match &request.action {
        mj_core::subagent::SubagentToolAction::SendInput { child_session_id, .. } => {
            Some(SubagentToolResult {
                request_id: request_id.clone(),
                completed_at_ms: mj_core::clock::epoch_millis(),
                is_error: false,
                message: serde_json::json!({
                    "request_id": request_id,
                    "child_session_id": child_session_id,
                    "status": "queued",
                    "next_action": "Input is stored, not yet confirmed delivered. Use list_agents to check delivery; do not resend it."
                }).to_string(),
            })
        }
        _ => None,
    };
    let started = Instant::now();
    // Register before durable enqueue: the daemon can collect and complete a
    // request as soon as the queue write becomes visible.
    let mut waiter = queued_input
        .is_none()
        .then(|| endpoint.register_waiter(&request_id));
    // The gate makes an in-flight check the only decision for the child's
    // assignment, so concurrent handbacks wait until that check completes.
    let handback_gate = matches!(
        request.action,
        mj_core::subagent::SubagentToolAction::Handback { .. }
    )
    .then(|| endpoint.handback_gate.clone());
    let handback_guard = match &handback_gate {
        Some(gate) => Some(gate.lock().await),
        None => None,
    };
    // A plain borrowed worker answers its own handback: its parent is a
    // colocated sibling, and the report is durable in this worker's relay.
    let mut handback_checked = false;
    if matches!(
        request.action,
        mj_core::subagent::SubagentToolAction::Handback { .. }
    ) {
        match endpoint
            .try_local_handback(&mut request, &mutation_guard)
            .await?
        {
            LocalHandbackOutcome::Handled(result) => {
                endpoint.complete_local(result.clone())?;
                drop(handback_guard);
                return Ok(SocketReply {
                    accepted: true,
                    acknowledgment_required: true,
                    result: Some(result),
                    daemon: None,
                });
            }
            LocalHandbackOutcome::FallThrough { checked } => handback_checked = checked,
        }
    }
    // The optional classifier fails open after five seconds.
    if !handback_checked
        && let Some(result) = endpoint
            .check_handback(&mut request, &mutation_guard)
            .await?
    {
        endpoint.complete(result)?;
    }
    // Only a request this worker has not already seen can be refused before
    // admission: a retry of an accepted request must still reach its queue.
    let tool_name = request.action.tool_name();
    // A send to a colocated sibling can complete without the daemon, so it
    // must not be refused up front just because collection stopped. Every
    // other action keeps the immediate daemon-unavailable refusal.
    let peer_send = endpoint.prepare_peer_send(&request);
    if peer_send.is_none()
        && !endpoint.request_known(&request_id)?
        && let Some(presence) = &endpoint.presence
        && let Some(seconds) = presence.check_or_arm_queue_unavailable(tool_name)
    {
        return Ok(SocketReply {
            accepted: false,
            acknowledgment_required: false,
            result: Some(daemon_unavailable_result(&request_id, tool_name, seconds)),
            daemon: None,
        });
    }
    let captured_origin = request.originating_command_id.take();
    let (accepted, queued, mark, peer_plan) =
        endpoint.enqueue_marked_at_origin_with(request, captured_origin, peer_send)?;
    drop(handback_guard);
    if !accepted {
        return Ok(SocketReply {
            accepted: false,
            acknowledgment_required: false,
            result: queued,
            daemon: None,
        });
    }
    let (accepted, result, acknowledgment_required) = match queued {
        Some(cached) => (true, Some(cached), true),
        None if queued_input.is_some() => (true, queued_input, false),
        None => match peer_plan {
            // A target already accepted this request; answer this retry from
            // that fact without sending the event a second time.
            Some(plan) if plan.already_accepted => {
                waiter
                    .as_mut()
                    .expect("a waiting request has a waiter")
                    .finish();
                (
                    true,
                    Some(accelerated_send_result(&plan.send, &request_id, None)),
                    false,
                )
            }
            Some(plan) => {
                endpoint
                    .run_peer_send(
                        &request_id,
                        plan,
                        mutation_guard,
                        tool_name,
                        started + deadline_budget,
                        waiter.as_mut().expect("a waiting request has a waiter"),
                    )
                    .await?
            }
            None => {
                drop(mutation_guard);
                endpoint
                    .wait_for_daemon_result(
                        &request_id,
                        tool_name,
                        started + deadline_budget,
                        waiter.as_mut().expect("a waiting request has a waiter"),
                    )
                    .await?
            }
        },
    };
    // Without a result, say whether the daemon has picked the request up: a
    // daemon that is restarting or stalled otherwise looks the same as a slow
    // action, and the model should act differently on the two.
    let daemon = result.is_none().then(|| endpoint.daemon_contact(mark));
    Ok(SocketReply {
        accepted,
        acknowledgment_required,
        result,
        daemon,
    })
}

async fn write_reply(
    write: &mut mj_core::local_sockets::LocalWriteHalf,
    reply: SocketReply,
) -> Result<()> {
    let mut body = serde_json::to_vec(&reply)?;
    body.push(b'\n');
    tokio::time::timeout(SOCKET_IO_DEADLINE, async {
        write
            .write_all(&body)
            .await
            .context("answer sub-agent request")?;
        write.flush().await.context("flush sub-agent response")
    })
    .await
    .context("sub-agent response write timed out")?
}

#[cfg(all(test, unix))]
mod review_gate_tests {
    use super::*;
    use mj_core::subagent::SubagentMcpRole;

    const REVIEW_RULES: [&str; 3] = [
        "mcp__mj-review__request_review",
        "mcp__mj-review__override_review",
        "mcp__mj-review__set_baseline",
    ];

    fn staged_profile() -> (tempfile::TempDir, PathBuf) {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        (root, home)
    }

    fn claude_files(home: &Path) -> (serde_json::Value, Vec<String>) {
        let config: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join(".claude.json")).unwrap()).unwrap();
        let settings: serde_json::Value =
            serde_json::from_slice(&std::fs::read(home.join("settings.json")).unwrap()).unwrap();
        let allow = settings["permissions"]["allow"]
            .as_array()
            .unwrap()
            .iter()
            .map(|rule| rule.as_str().unwrap().to_owned())
            .collect();
        (config, allow)
    }

    fn codex_servers(home: &Path) -> toml::Table {
        let config: toml::Table =
            toml::from_str(&std::fs::read_to_string(home.join("config.toml")).unwrap()).unwrap();
        config["mcp_servers"].as_table().unwrap().clone()
    }

    fn string_args(server: &serde_json::Value) -> Vec<&str> {
        server["args"]
            .as_array()
            .unwrap()
            .iter()
            .map(|arg| arg.as_str().unwrap())
            .collect()
    }

    #[test]
    fn claude_private_profile_subscribe_is_deferred_and_cleans_stale_servers() {
        let (root, home) = staged_profile();
        std::fs::write(
            home.join(".claude.json"),
            r#"{"mcpServers":{"mj-claude":{"command":"old"}}}"#,
        )
        .unwrap();
        assert!(
            configure_claude_subagent_mcp_with_github(
                root.path(),
                "session",
                &home,
                None,
                (false, false),
                true,
                false,
                true
            )
            .unwrap()
        );
        let (config, allow) = claude_files(&home);
        let servers = &config["mcpServers"];
        assert!(servers.get("mj-claude").is_none());
        assert!(servers["mj-util"].get("alwaysLoad").is_none());
        assert!(string_args(&servers["mj-util"]).contains(&"--github-subscribe"));
        for tool in mj_core::util_mcp::GITHUB_SUBSCRIBE_TOOLS {
            assert!(allow.contains(&format!("mcp__mj-util__{tool}")), "{tool}");
        }
        assert!(
            !configure_claude_subagent_mcp_with_github(
                root.path(),
                "session",
                &home,
                None,
                (false, false),
                true,
                false,
                false
            )
            .unwrap()
        );
        let (config, allow) = claude_files(&home);
        assert!(config["mcpServers"].get("mj-util").is_none());
        for tool in mj_core::util_mcp::GITHUB_SUBSCRIBE_TOOLS {
            assert!(!allow.contains(&format!("mcp__mj-util__{tool}")), "{tool}");
        }
    }

    // Hard-won: 32d96d199: review registration required granting the delegation role.
    #[test]
    fn the_review_server_is_registered_for_every_role_when_the_launch_offers_review_tools() {
        for role in [
            SubagentMcpRole::Parent,
            SubagentMcpRole::Child,
            SubagentMcpRole::MessageOnly,
            SubagentMcpRole::FetchOnly,
        ] {
            for tools in [false, true] {
                let expected = tools;
                let (root, home) = staged_profile();
                configure_claude_subagent_mcp(
                    root.path(),
                    "session",
                    &home,
                    Some(role),
                    (true, true),
                    true,
                    tools,
                )
                .unwrap();
                let (config, allow) = claude_files(&home);
                let servers = &config["mcpServers"];
                // Delegation tools stay always loaded and carry no review state.
                assert_eq!(servers["mj-agents"]["alwaysLoad"], true);
                let agents = string_args(&servers["mj-agents"]);
                assert!(!agents.contains(&"--review-gate"));
                assert!(!agents.contains(&"--review-server"));
                assert!(!allow.iter().any(|rule| rule.ends_with("__request_review")
                    && rule.starts_with("mcp__mj-agents__")));
                assert_eq!(
                    servers.get("mj-review").is_some(),
                    expected,
                    "{role} {tools}"
                );
                for rule in REVIEW_RULES {
                    assert_eq!(allow.iter().any(|allowed| allowed == rule), expected);
                }
                if expected {
                    let review = &servers["mj-review"];
                    assert_eq!(review["type"], "stdio");
                    // No alwaysLoad: Claude defers these tools until needed.
                    assert!(review.get("alwaysLoad").is_none());
                    assert_eq!(
                        review["command"],
                        serde_json::json!(root.path().join("hel"))
                    );
                    let socket_path = root.path().join(SUBAGENT_SOCKET);
                    let mut expected_args = vec![
                        "worker",
                        "subagent-mcp",
                        "--socket",
                        socket_path.to_str().unwrap(),
                        "--harness",
                        "claude",
                        "--review-server",
                    ];
                    // Only a managed child names its role, for its instructions.
                    if matches!(role, SubagentMcpRole::Child | SubagentMcpRole::FetchOnly) {
                        expected_args.extend(["--role", role.id()]);
                    }
                    assert_eq!(string_args(review), expected_args);
                }

                for policy in [
                    mj_core::config::ExecutionPolicy::ConfiguredApprovals,
                    mj_core::config::ExecutionPolicy::Unconstrained,
                ] {
                    configure_codex_mcp_profile(
                        root.path(),
                        "",
                        &home,
                        Some(role),
                        policy,
                        true,
                        tools,
                        false,
                        false,
                        false,
                        None,
                    )
                    .unwrap();
                    let servers = codex_servers(&home);
                    let agents: Vec<_> = servers["mj-agents"]["args"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(|arg| arg.as_str().unwrap())
                        .collect();
                    assert!(!agents.contains(&"--review-gate"));
                    assert!(!agents.contains(&"--review-server"));
                    assert_eq!(
                        servers.contains_key("mj-review"),
                        expected,
                        "{role} {tools}"
                    );
                    if expected {
                        let review = &servers["mj-review"];
                        let args: Vec<_> = review["args"]
                            .as_array()
                            .unwrap()
                            .iter()
                            .map(|arg| arg.as_str().unwrap())
                            .collect();
                        let socket_path = root.path().join(SUBAGENT_SOCKET);
                        let mut expected_args = vec![
                            "worker",
                            "subagent-mcp",
                            "--socket",
                            socket_path.to_str().unwrap(),
                            "--harness",
                            "codex",
                            "--review-server",
                        ];
                        if matches!(role, SubagentMcpRole::Child | SubagentMcpRole::FetchOnly) {
                            expected_args.extend(["--role", role.id()]);
                        }
                        assert_eq!(args, expected_args);
                        // Codex may defer these tools; mj-agents opts out of that.
                        assert!(review.get("omit_tools_from").is_none());
                        assert!(servers["mj-agents"].get("omit_tools_from").is_some());
                        assert_eq!(
                            review.get("default_tools_approval_mode").is_some(),
                            policy == mj_core::config::ExecutionPolicy::ConfiguredApprovals
                        );
                    }
                }
            }
        }
    }

    /// A profile staged by the previous build lists the review tools under
    /// `mj-agents`. The next worker start rewrites it, whatever the gate says.
    #[test]
    fn a_profile_staged_with_review_tools_under_mj_agents_is_upgraded_on_start() {
        let (root, home) = staged_profile();
        let socket = root.path().join(SUBAGENT_SOCKET);
        std::fs::write(
            home.join(".claude.json"),
            serde_json::json!({"mcpServers":{
                "other":{"command":"x"},
                "mj-agents":{"type":"stdio","alwaysLoad":true,"command":root.path().join("hel"),
                    "args":["worker","subagent-mcp","--socket",socket,"--role","parent","--review-gate"]}
            }})
            .to_string(),
        )
        .unwrap();
        std::fs::write(
            home.join("settings.json"),
            r#"{"permissions":{"allow":["mcp__mj-agents__request_review","mcp__mj-agents__override_review"]}}"#,
        )
        .unwrap();
        std::fs::write(
            home.join("config.toml"),
            format!(
                "[mcp_servers.mj-agents]\ncommand = \"/old/hel\"\nargs = [\"worker\", \"subagent-mcp\", \"--socket\", \"{}\", \"--role\", \"parent\", \"--review-gate\"]\n",
                socket.display()
            ),
        )
        .unwrap();

        configure_claude_subagent_mcp(
            root.path(),
            "session",
            &home,
            Some(SubagentMcpRole::Parent),
            (true, true),
            true,
            true,
        )
        .unwrap();
        let (config, allow) = claude_files(&home);
        assert_eq!(config["mcpServers"]["other"]["command"], "x");
        assert!(!string_args(&config["mcpServers"]["mj-agents"]).contains(&"--review-gate"));
        assert!(config["mcpServers"]["mj-review"].is_object());
        for rule in REVIEW_RULES {
            assert!(allow.iter().any(|allowed| allowed == rule));
        }

        configure_codex_mcp_profile(
            root.path(),
            "",
            &home,
            Some(SubagentMcpRole::Parent),
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            true,
            true,
            false,
            false,
            false,
            None,
        )
        .unwrap();
        let servers = codex_servers(&home);
        assert!(
            !servers["mj-agents"]["args"]
                .as_array()
                .unwrap()
                .iter()
                .any(|arg| arg.as_str() == Some("--review-gate"))
        );
        assert!(servers.contains_key("mj-review"));

        // Turning the gate off, or losing the role, removes the review server.
        configure_claude_subagent_mcp(
            root.path(),
            "session",
            &home,
            Some(SubagentMcpRole::Parent),
            (true, true),
            true,
            false,
        )
        .unwrap();
        let (config, _) = claude_files(&home);
        assert!(config["mcpServers"].get("mj-review").is_none());
        assert!(config["mcpServers"]["mj-agents"].is_object());
        configure_codex_mcp_profile(
            root.path(),
            "",
            &home,
            Some(SubagentMcpRole::Parent),
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            true,
            false,
            false,
            false,
            false,
            None,
        )
        .unwrap();
        let servers = codex_servers(&home);
        assert!(!servers.contains_key("mj-review"));
        assert!(servers.contains_key("mj-agents"));

        configure_claude_subagent_mcp(
            root.path(),
            "session",
            &home,
            Some(SubagentMcpRole::Parent),
            (true, true),
            true,
            true,
        )
        .unwrap();
        configure_claude_subagent_mcp(
            root.path(),
            "session",
            &home,
            None,
            (true, true),
            true,
            true,
        )
        .unwrap();
        let (config, _) = claude_files(&home);
        assert!(config["mcpServers"].get("mj-review").is_none());
        assert!(config["mcpServers"].get("mj-agents").is_none());
        assert_eq!(config["mcpServers"]["other"]["command"], "x");
        configure_codex_mcp_profile(
            root.path(),
            "",
            &home,
            Some(SubagentMcpRole::Parent),
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            true,
            true,
            false,
            false,
            false,
            None,
        )
        .unwrap();
        configure_codex_mcp_profile(
            root.path(),
            "",
            &home,
            None,
            mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            true,
            true,
            false,
            false,
            false,
            None,
        )
        .unwrap();
        let servers = codex_servers(&home);
        assert!(servers.is_empty(), "{servers:?}");
    }

    #[test]
    fn configure_antigravity_mailbox_hook_writes_and_protects_private_plugin() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("profile");
        std::fs::create_dir_all(&home).unwrap();

        assert!(configure_antigravity_mailbox_hook(root.path(), "session-1", &home).unwrap());

        let plugin_dir = home.join("config/plugins/mjolnir-mailbox");
        let plugin_json: serde_json::Value =
            serde_json::from_slice(&std::fs::read(plugin_dir.join("plugin.json")).unwrap())
                .unwrap();
        assert_eq!(
            plugin_json,
            serde_json::json!({ "name": "mjolnir-mailbox" })
        );

        let hooks_json: serde_json::Value =
            serde_json::from_slice(&std::fs::read(plugin_dir.join("hooks.json")).unwrap()).unwrap();
        for (hook_name, event) in [("PreInvocation", "PostToolBatch"), ("Stop", "Stop")] {
            let hook = &hooks_json["mjolnir-mailbox"][hook_name][0];
            assert_eq!(hook["type"], "command");
            assert_eq!(hook["timeout"], mj_core::mailbox::MAILBOX_HOOK_TIMEOUT_SECS);
            let command = hook["command"].as_str().unwrap();
            assert!(command.starts_with("MJOLNIR_MAILBOX_HOOK=1 "), "{command}");
            assert!(
                command.contains("worker mailbox-hook --socket ")
                    && command.contains(&format!("--event {event} --format antigravity")),
                "{command}"
            );
        }

        // Stale worker path in hooks.json is overwritten on re-run.
        std::fs::write(
            plugin_dir.join("hooks.json"),
            r#"{"mjolnir-mailbox":{"PreInvocation":[{"type":"command","command":"stale"}]}}"#,
        )
        .unwrap();
        assert!(configure_antigravity_mailbox_hook(root.path(), "session-1", &home).unwrap());
        let refreshed: serde_json::Value =
            serde_json::from_slice(&std::fs::read(plugin_dir.join("hooks.json")).unwrap()).unwrap();
        assert_eq!(refreshed, hooks_json);

        // Refuses non-private home.
        let elsewhere = tempfile::tempdir().unwrap();
        assert!(
            !configure_antigravity_mailbox_hook(root.path(), "session-1", elsewhere.path())
                .unwrap()
        );

        #[cfg(unix)]
        {
            // Refuses symlinked plugin file.
            let outside = tempfile::tempdir().unwrap();
            let target_file = outside.path().join("target.json");
            std::fs::write(&target_file, "{}").unwrap();
            std::fs::remove_file(plugin_dir.join("hooks.json")).unwrap();
            std::os::unix::fs::symlink(&target_file, plugin_dir.join("hooks.json")).unwrap();
            assert!(!configure_antigravity_mailbox_hook(root.path(), "session-1", &home).unwrap());

            // Refuses symlinked plugin directory.
            std::fs::remove_dir_all(&plugin_dir).unwrap();
            let outside_dir = outside.path().join("plugin-dir");
            std::fs::create_dir_all(&outside_dir).unwrap();
            std::os::unix::fs::symlink(&outside_dir, &plugin_dir).unwrap();
            assert!(!configure_antigravity_mailbox_hook(root.path(), "session-1", &home).unwrap());
        }
    }
}

#[cfg(all(test, unix))]
mod local_report_tests {
    use super::*;
    use crate::relay::RelayCell;
    use crate::relay::test_support::{prompt, submit_relay};
    use crate::worker_runtime::peer_client::test_support::{
        CHILD_ID, INSTANCE, PARENT_ID, TestPeer, WorkerPair,
    };
    use mj_core::subagent::{SubagentKind, SubagentToolAction};

    fn handback_request(id: &str, message: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::Handback {
                message: message.into(),
            },
        }
    }

    fn child_endpoint(pair: &WorkerPair) -> (SubagentEndpoint, Arc<RelayCell>) {
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(&pair.child_root, CHILD_ID, "test").unwrap(),
        ));
        let mut endpoint = SubagentEndpoint::open(&pair.child_root).unwrap();
        endpoint.relay = Some(relay.clone());
        endpoint.subagent_kind = Some(SubagentKind::Worker);
        endpoint.handback_tool = true;
        (endpoint, relay)
    }

    fn start_turn(relay: &Arc<RelayCell>, command_id: &str, text: &str) {
        let command_id = command_id.to_owned();
        let text = text.to_owned();
        relay.write_blocking(move |owner| {
            submit_relay(owner, &command_id, prompt(&text));
            owner.claim_pending_commands(true).unwrap();
            assert_eq!(
                owner.originating_command_id().as_deref(),
                Some(command_id.as_str()),
                "{command_id} must be the running turn"
            );
        });
    }

    fn finish_turn(relay: &Arc<RelayCell>, command_id: &str) {
        let command_id = command_id.to_owned();
        relay.write_blocking(move |relay| {
            relay
                .record_command_completed(
                    &command_id,
                    mj_core::relay::RelayCommandOutcome::Prompt {
                        stop_reason: "end_turn".into(),
                        usage: None,
                        diagnostic: None,
                        work_facts: None,
                    },
                )
                .unwrap()
        });
    }

    async fn start_call(
        endpoint: &SubagentEndpoint,
        request: SubagentToolRequest,
    ) -> (
        mj_core::runtime::JoinHandle<Result<()>>,
        tokio::net::unix::OwnedReadHalf,
        tokio::net::unix::OwnedWriteHalf,
    ) {
        use tokio::io::AsyncWriteExt;
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        let mut body = serde_json::to_vec(&request).unwrap();
        body.push(b'\n');
        write.write_all(&body).await.unwrap();
        (served, read, write)
    }

    async fn read_reply(read: tokio::net::unix::OwnedReadHalf) -> serde_json::Value {
        use tokio::io::AsyncBufReadExt;
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(5),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .expect("the worker answers")
        .unwrap();
        serde_json::from_str(line.trim()).unwrap()
    }

    fn reply_json(reply: &serde_json::Value) -> serde_json::Value {
        serde_json::from_str(
            reply["result"]["message"]
                .as_str()
                .expect("the result carries a message"),
        )
        .expect("handback replies are JSON")
    }

    #[tokio::test]
    async fn a_plain_borrowed_child_records_a_handback_locally_with_the_daemon_shape() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt", "do the work");

        let (served, read, _write) =
            start_call(&endpoint, handback_request("report-1", "done")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], true, "{reply}");
        assert_eq!(reply["acknowledgment_required"], true, "{reply}");
        assert_eq!(
            reply_json(&reply),
            serde_json::json!({
                "delivered": true,
                "message": "Report delivered to the session that started you.",
            })
        );
        relay
            .read(move |owner| {
                assert_eq!(owner.recorded_handbacks().len(), 1);
                assert_eq!(owner.recorded_handbacks()[0].command_id, "turn-1-prompt");
                assert_eq!(owner.recorded_handbacks()[0].message, "done");
            })
            .await;
        let (queued, _) = endpoint.snapshot();
        assert!(
            queued.is_empty(),
            "a local handback never reaches the daemon queue"
        );

        // A second report for the same carried turn is refused without
        // recording a second row.
        let (served, read, _write) =
            start_call(&endpoint, handback_request("report-2", "again")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(
            reply_json(&reply),
            serde_json::json!({
                "delivered": false,
                "message": "Nothing was sent: your report for this turn was already delivered. Stop now.",
            })
        );
        assert_eq!(
            relay.read(|relay| relay.recorded_handbacks().len()).await,
            1
        );
    }

    #[tokio::test]
    async fn each_turn_keeps_its_own_report() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt", "first");
        let (served, read, _write) =
            start_call(&endpoint, handback_request("report-1", "one")).await;
        read_reply(read).await;
        served.await.unwrap().unwrap();
        finish_turn(&relay, "turn-1-prompt");

        start_turn(&relay, "turn-2-prompt", "second");
        let (served, read, _write) =
            start_call(&endpoint, handback_request("report-2", "two")).await;
        read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(
            relay
                .read(|owner| owner
                    .recorded_handbacks()
                    .iter()
                    .map(|handback| handback.command_id.clone())
                    .collect::<Vec<_>>())
                .await,
            ["turn-1-prompt", "turn-2-prompt"],
            "Turn 2 must not clobber Turn 1"
        );
    }

    #[tokio::test]
    async fn a_handback_without_a_running_turn_is_answered_here() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        let (served, read, _write) =
            start_call(&endpoint, handback_request("report-1", "done")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["result"]["is_error"], true, "{reply}");
        assert_eq!(
            reply["result"]["message"],
            "no turn is running, so there is nothing to report on; hand back your report during the turn that did the work"
        );
        assert!(
            relay
                .read(|relay| relay.recorded_handbacks().is_empty())
                .await
        );
        assert!(endpoint.snapshot().0.is_empty());
    }

    #[tokio::test]
    async fn an_invalid_handback_is_rejected_here() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt", "do the work");
        let (served, read, _write) =
            start_call(&endpoint, handback_request("report-1", "   ")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["result"]["is_error"], true, "{reply}");
        assert!(
            reply["result"]["message"]
                .as_str()
                .is_some_and(|message| message.contains("a report cannot be empty")),
            "{reply}"
        );
        assert!(
            relay
                .read(|relay| relay.recorded_handbacks().is_empty())
                .await
        );
        assert!(endpoint.snapshot().0.is_empty());
    }

    #[tokio::test]
    async fn an_open_review_and_a_pending_review_request_fall_through_to_the_daemon() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt", "do the work");
        relay
            .write(move |owner| {
                submit_relay(
                    owner,
                    "review-open-turn",
                    crate::relay::RelayCommand::SetReviewOpen { open: true },
                );
            })
            .await;
        let (served, _read, _write) =
            start_call(&endpoint, handback_request("report-1", "done")).await;
        wait_for_queued(&endpoint, "report-1").await;
        served.abort();

        // Closing the review is not enough while a `RequestReview` of this
        // worker is still unfinished.
        relay
            .write(move |owner| {
                submit_relay(
                    owner,
                    "review-closed-turn",
                    crate::relay::RelayCommand::SetReviewOpen { open: false },
                );
            })
            .await;
        endpoint
            .enqueue(SubagentToolRequest {
                originating_command_id: None,
                request_id: "review-request".into(),
                created_at_ms: 2,
                action: SubagentToolAction::RequestReview {
                    paths: Vec::new(),
                    default_base: false,
                },
            })
            .unwrap();
        assert!(endpoint.has_pending_local_review_requests());

        let (served, _read, _write) =
            start_call(&endpoint, handback_request("report-2", "done")).await;
        wait_for_queued(&endpoint, "report-2").await;
        served.abort();

        endpoint
            .complete(SubagentToolResult {
                request_id: "review-request".into(),
                completed_at_ms: 3,
                is_error: false,
                message: "{}".into(),
            })
            .unwrap();
        assert!(!endpoint.has_pending_local_review_requests());
    }

    async fn wait_for_queued(endpoint: &SubagentEndpoint, request_id: &str) {
        for _ in 0..200 {
            if endpoint
                .snapshot()
                .0
                .iter()
                .any(|request| request.request_id == request_id)
            {
                return;
            }
            tokio::task::yield_now().await;
        }
        panic!("{request_id} never reached the daemon queue");
    }

    #[test]
    fn request_review_pending_ids_survive_a_reopen_and_clear_on_completion() {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint
            .enqueue(SubagentToolRequest {
                originating_command_id: None,
                request_id: "review-request".into(),
                created_at_ms: 1,
                action: SubagentToolAction::RequestReview {
                    paths: Vec::new(),
                    default_base: false,
                },
            })
            .unwrap();
        assert!(endpoint.has_pending_local_review_requests());
        let reopened = SubagentEndpoint::open(directory.path()).unwrap();
        assert!(
            reopened.has_pending_local_review_requests(),
            "the pending review request is durable"
        );
        reopened
            .complete(SubagentToolResult {
                request_id: "review-request".into(),
                completed_at_ms: 2,
                is_error: false,
                message: "{}".into(),
            })
            .unwrap();
        assert!(!reopened.has_pending_local_review_requests());
    }

    fn reportable() -> crate::relay::ReportableLocalFinish {
        crate::relay::ReportableLocalFinish {
            source: mj_core::state::handback_machine::FinishSource::Handback,
            start_position: 3,
            completed_ordinal: 7,
            command_id: "turn-1-prompt".into(),
            handback_message: Some("the report".into()),
            last_assistant_message: None,
            work_facts: mj_core::work_facts::WorkFacts::unavailable("test"),
        }
    }

    async fn wait_for_receipt(endpoint: &SubagentEndpoint, ordinal: u64) {
        for _ in 0..200 {
            let recorded = endpoint.relay.as_ref().is_some_and(|relay| {
                relay.read_blocking(move |relay| {
                    relay
                        .locally_reported_finishes()
                        .iter()
                        .any(|receipt| receipt.completed_ordinal == ordinal)
                })
            });
            if recorded {
                return;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        panic!("the local finish receipt was never recorded");
    }

    #[tokio::test]
    async fn quiescence_local_finish_holds_admission_through_peer_and_receipt() {
        use crate::worker_runtime::peer_client::test_support::delayed;
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        let (step, release) = delayed();
        let mut parent = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, vec![step]).await;
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        endpoint.spawn_local_finish(reportable());
        let attempt = parent.next_attempt().await;
        let (_events, receiver) = crate::runtime_event_channel::channel(1);
        let event_gate = receiver.gate.as_ref().unwrap().clone();
        let mutation_gate = relay.mutation_gate.clone();
        let checkout = pair.child_root.clone();
        let request = mj_core::relay::RelayRequest::RequestQuiesce {
            operation: "operation".into(),
            checkout,
            child_sessions: vec![],
            barrier_command_id: "barrier-1".into(),
            expected: cut,
        };
        let event = event_gate.clone();
        let gate = mutation_gate.clone();
        let next = request.clone();
        assert!(matches!(
            relay
                .write(move |state| super::super::unix::try_accept_quiesce(
                    state, &event, &gate, next
                ))
                .await,
            super::super::unix::QuiesceAttempt::DrainMore
        ));
        let (writer_started, writer_ready) = tokio::sync::oneshot::channel();
        let (writer_release, writer_wait) = std::sync::mpsc::channel();
        relay.write_detached(move |_| {
            let _ = writer_started.send(());
            writer_wait.recv().unwrap();
        });
        writer_ready.await.unwrap();
        release.send(()).unwrap();
        let key = attempt.event_key;
        tokio::time::timeout(Duration::from_secs(5), async {
            loop {
                let key = key.clone();
                if parent
                    .relay
                    .read(move |state| {
                        state
                            .operational_state()
                            .undelivered_mailbox_event_keys
                            .contains(&key)
                    })
                    .await
                {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert!(
            mutation_gate.state.lock().unwrap().in_flight > 0,
            "receipt is still waiting for the relay writer"
        );
        writer_release.send(()).unwrap();
        wait_for_receipt(&endpoint, 7).await;
        tokio::time::timeout(Duration::from_secs(5), async {
            while mutation_gate.state.lock().unwrap().in_flight != 0 {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        let event = event_gate.clone();
        let gate = mutation_gate.clone();
        let decision = relay
            .write(move |state| {
                super::super::unix::try_accept_quiesce(state, &event, &gate, request)
            })
            .await;
        assert!(matches!(
            decision,
            super::super::unix::QuiesceAttempt::Answer(_, None)
        ));
        mutation_gate.state.lock().unwrap().quiesced = true;
        relay
            .write(|state| state.set_quiesced_operation(Some("operation".into())))
            .await;
        endpoint.spawn_local_finish(reportable());
        parent.no_attempt().await;
        parent.shutdown();
    }

    #[tokio::test]
    async fn a_plain_child_delivers_a_completed_report_and_records_the_receipt() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, _relay) = child_endpoint(&pair);
        let mut parent = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, Vec::new()).await;
        endpoint.spawn_local_finish(reportable());
        let attempt = parent.next_attempt().await;
        let identity = mj_core::subagent::SubagentFinishIdentity::Turn {
            start_position: 3,
            completed_ordinal: 7,
            state: "completed".into(),
        };
        assert_eq!(
            attempt.event_key,
            mj_core::subagent::subagent_report_key(PARENT_ID, CHILD_ID, &identity)
        );
        assert_eq!(attempt.event.source, "mjolnir");
        assert!(attempt.event.wake);
        let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &attempt.event.body
        else {
            panic!("expected a SubagentFinished report");
        };
        assert_eq!(report.child_session_id, CHILD_ID);
        assert_eq!(report.state, "completed");
        assert!(report.finished);
        assert_eq!(report.output.as_deref(), Some("the report"));
        assert_eq!(report.report_source.as_deref(), Some("handback"));
        assert!(report.facts.is_some());
        wait_for_receipt(&endpoint, 7).await;
        let receipt = endpoint
            .relay
            .as_ref()
            .unwrap()
            .read(|relay| relay.locally_reported_finishes().last().cloned().unwrap())
            .await;
        assert_eq!(
            receipt.parent_accepted_ordinal,
            Some(1),
            "the parent relay's acceptance ordinal becomes the parent-side receipt"
        );
        assert_eq!(receipt.event_key, attempt.event_key);
        parent.shutdown();
    }

    #[tokio::test]
    async fn an_unconfirmed_predecessor_is_passed_and_pruned_once_accepted() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, _relay) = child_endpoint(&pair);
        let mut parent = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, Vec::new()).await;
        let predecessor = "subagent-message-req-1".to_owned();
        endpoint
            .state
            .lock()
            .unwrap()
            .unconfirmed_send_order
            .insert(
                PARENT_ID.to_owned(),
                vec![("req-1".to_owned(), predecessor.clone())],
            );

        // The parent has not received the earlier message, so it refuses; the
        // child must not record a receipt for a report that was not delivered.
        endpoint.spawn_local_finish(reportable());
        let attempt = parent.next_attempt().await;
        assert_eq!(
            attempt.after_event_keys.as_slice(),
            std::slice::from_ref(&predecessor)
        );
        assert!(
            endpoint
                .state
                .lock()
                .unwrap()
                .unconfirmed_send_order
                .contains_key(PARENT_ID),
            "a refused submit confirms nothing"
        );

        // Deliver the earlier message to the parent, then try again.
        let earlier = mj_core::mailbox::MailboxEvent {
            key: predecessor.clone(),
            source: "session_message".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session {
                    id: CHILD_ID.into(),
                    title: "child".into(),
                },
                text: "earlier".into(),
            },
        };
        let predecessor_for_command = predecessor.clone();
        parent
            .relay
            .write(move |relay| {
                relay.handle(mj_core::relay::RelayRequestEnvelope {
                    request_id: "earlier".into(),
                    protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                    request: mj_core::relay::RelayRequest::SubmitPeerMailbox {
                        command_id: mj_core::mailbox::mailbox_command_id(&predecessor_for_command),
                        event: earlier,
                        after_event_keys: Vec::new(),
                    },
                })
            })
            .await;
        endpoint.spawn_local_finish(reportable());
        let attempt = parent.next_attempt().await;
        assert_eq!(
            attempt.after_event_keys.as_slice(),
            std::slice::from_ref(&predecessor)
        );
        wait_for_receipt(&endpoint, 7).await;
        assert!(
            endpoint
                .state
                .lock()
                .unwrap()
                .unconfirmed_send_order
                .is_empty(),
            "acceptance confirms the predecessor"
        );
        parent.shutdown();
    }

    #[tokio::test]
    async fn an_oracle_child_never_delivers_a_local_finish() {
        let pair = WorkerPair::new(INSTANCE);
        let oracle_root = pair
            .parent_root
            .parent()
            .unwrap()
            .join(crate::worker_runtime::peer_client::test_support::ORACLE_ID);
        crate::worker_runtime::peer_client::test_support::write_worker_identity(
            &oracle_root,
            crate::worker_runtime::peer_client::test_support::ORACLE_ID,
            Some(PARENT_ID),
            Some(SubagentKind::Oracle),
            true,
            INSTANCE,
        );
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(
                &oracle_root,
                crate::worker_runtime::peer_client::test_support::ORACLE_ID,
                "test",
            )
            .unwrap(),
        ));
        let mut endpoint = SubagentEndpoint::open(&oracle_root).unwrap();
        endpoint.relay = Some(relay);
        endpoint.subagent_kind = Some(SubagentKind::Oracle);
        let mut parent = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, Vec::new()).await;
        endpoint.spawn_local_finish(reportable());
        parent.no_attempt().await;
        parent.shutdown();
    }
}

#[cfg(all(test, unix))]
mod local_handback_retry_tests {
    use super::*;
    use crate::relay::RelayCell;
    use crate::relay::test_support::{prompt, submit_relay};
    use crate::worker_runtime::peer_client::test_support::{CHILD_ID, INSTANCE, WorkerPair};
    use mj_core::subagent::{SubagentKind, SubagentToolAction};

    fn handback_request(id: &str, message: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::Handback {
                message: message.into(),
            },
        }
    }

    fn child_endpoint(pair: &WorkerPair) -> (SubagentEndpoint, Arc<RelayCell>) {
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(&pair.child_root, CHILD_ID, "test").unwrap(),
        ));
        let mut endpoint = SubagentEndpoint::open(&pair.child_root).unwrap();
        endpoint.relay = Some(relay.clone());
        endpoint.subagent_kind = Some(SubagentKind::Worker);
        endpoint.handback_tool = true;
        (endpoint, relay)
    }

    fn start_turn(relay: &Arc<RelayCell>, command_id: &str) {
        let command_id = command_id.to_owned();
        relay.write_blocking(move |owner| {
            submit_relay(owner, &command_id, prompt("do the work"));
            owner.claim_pending_commands(true).unwrap();
            assert!(owner.originating_command_id().is_some());
        });
    }

    fn finish_turn(relay: &Arc<RelayCell>, command_id: &str) {
        let command_id = command_id.to_owned();
        relay.write_blocking(move |relay| {
            relay
                .record_command_completed(
                    &command_id,
                    mj_core::relay::RelayCommandOutcome::Prompt {
                        stop_reason: "end_turn".into(),
                        usage: None,
                        diagnostic: None,
                        work_facts: None,
                    },
                )
                .unwrap()
        });
    }

    async fn call(endpoint: &SubagentEndpoint, request: SubagentToolRequest) -> serde_json::Value {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt};
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        let mut body = serde_json::to_vec(&request).unwrap();
        body.push(b'\n');
        write.write_all(&body).await.unwrap();
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(5),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .expect("the worker answers")
        .unwrap();
        served.await.unwrap().unwrap();
        serde_json::from_str(line.trim()).unwrap()
    }

    fn reply_json(reply: &serde_json::Value) -> serde_json::Value {
        serde_json::from_str(reply["result"]["message"].as_str().unwrap()).unwrap()
    }

    /// A retried request id returns the reply the caller already got, even
    /// after the turn ended; it never records a second handback or reports
    /// that no turn is running.
    #[tokio::test]
    async fn retrying_a_completed_handback_returns_the_original_reply() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt");
        let first = call(&endpoint, handback_request("report-1", "done")).await;
        assert_eq!(
            reply_json(&first),
            serde_json::json!({
                "delivered": true,
                "message": "Report delivered to the session that started you.",
            })
        );
        finish_turn(&relay, "turn-1-prompt");
        let retried = call(&endpoint, handback_request("report-1", "done")).await;
        assert_eq!(reply_json(&retried), reply_json(&first));
        assert_eq!(
            relay.read(|relay| relay.recorded_handbacks().len()).await,
            1
        );
    }

    /// A handback that already fell through to the daemon queue keeps that
    /// binding: a retry must not answer it locally when the review closes.
    // Hard-won: 47391324352: fixed yields let the test inspect the queue before insertion.
    #[tokio::test]
    async fn a_queued_handback_retry_stays_with_the_daemon_queue() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt");
        relay
            .write(move |owner| {
                submit_relay(
                    owner,
                    "review-open-turn",
                    crate::relay::RelayCommand::SetReviewOpen { open: true },
                );
            })
            .await;
        {
            use tokio::io::AsyncWriteExt;
            let (client, server) = UnixStream::pair().unwrap();
            let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
            let (_read, mut write) = client.into_split();
            let mut body = serde_json::to_vec(&handback_request("report-1", "done")).unwrap();
            body.push(b'\n');
            write.write_all(&body).await.unwrap();
            tokio::time::timeout(Duration::from_secs(5), async {
                while !endpoint
                    .snapshot()
                    .0
                    .iter()
                    .any(|request| request.request_id == "report-1")
                {
                    tokio::task::yield_now().await;
                }
            })
            .await
            .expect("the handback reaches the daemon queue");
            served.abort();
            let _ = served.await;
        }
        relay
            .write(move |owner| {
                submit_relay(
                    owner,
                    "review-closed-turn",
                    crate::relay::RelayCommand::SetReviewOpen { open: false },
                );
            })
            .await;
        // Poll the retry through admission until it waits for the daemon.
        // The gate is held through the local decision and enqueue, so an
        // unlocked gate and a registered waiter establish that boundary.
        let retry = execute_request(handback_request("report-1", "done"), &endpoint);
        tokio::pin!(retry);
        let polled = std::future::poll_fn(|cx| {
            std::task::Poll::Ready(std::future::Future::poll(retry.as_mut(), cx))
        })
        .await;
        assert!(polled.is_pending(), "the retry must wait for the daemon");
        assert!(endpoint.handback_gate.try_lock().is_ok());
        assert_eq!(
            endpoint.state.lock().unwrap().live_waiters.get("report-1"),
            Some(&1)
        );
        let (queued, completions) = endpoint.snapshot();
        assert!(
            queued
                .iter()
                .any(|request| request.request_id == "report-1")
        );
        assert!(
            !completions
                .iter()
                .any(|result| result.request_id == "report-1")
        );
        assert!(
            relay
                .read(|relay| relay.recorded_handbacks().is_empty())
                .await
        );

        endpoint
            .complete(SubagentToolResult {
                request_id: "report-1".into(),
                completed_at_ms: 1,
                is_error: false,
                message: "daemon reply".into(),
            })
            .unwrap();
        let reply = tokio::time::timeout(Duration::from_secs(5), retry)
            .await
            .expect("the retry receives the daemon reply")
            .unwrap();
        assert_eq!(reply.result.unwrap().message, "daemon reply");
    }

    /// The review-open decision and the journal submit happen under one relay
    /// op, so no review can open between them.
    #[tokio::test]
    async fn the_local_handback_record_checks_review_open_under_the_relay_lock() {
        let pair = WorkerPair::new(INSTANCE);
        let (_endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt");
        let handback = || mj_core::subagent::SubagentHandback {
            command_id: "turn-1-prompt".into(),
            message: "done".into(),
            recorded_at_ms: 1,
        };
        assert_eq!(
            relay
                .record_local_handback("local-handback-review", handback(), || true)
                .await
                .unwrap(),
            crate::relay::LocalHandbackRecord::ReviewOpen,
            "a pending review request prevents the record"
        );
        assert!(
            relay
                .read(|relay| relay.recorded_handbacks().is_empty())
                .await
        );
        relay
            .write(move |owner| {
                submit_relay(
                    owner,
                    "review-open-turn",
                    crate::relay::RelayCommand::SetReviewOpen { open: true },
                );
            })
            .await;
        assert_eq!(
            relay
                .record_local_handback("local-handback-review", handback(), || false)
                .await
                .unwrap(),
            crate::relay::LocalHandbackRecord::ReviewOpen,
            "the relay's own review_open prevents the record"
        );
        relay
            .write(move |owner| {
                submit_relay(
                    owner,
                    "review-closed-turn",
                    crate::relay::RelayCommand::SetReviewOpen { open: false },
                );
            })
            .await;
        assert_eq!(
            relay
                .record_local_handback("local-handback-review", handback(), || false)
                .await
                .unwrap(),
            crate::relay::LocalHandbackRecord::Recorded
        );
        assert_eq!(
            relay
                .record_local_handback("local-handback-review-2", handback(), || false)
                .await
                .unwrap(),
            crate::relay::LocalHandbackRecord::AlreadyDelivered
        );
        assert_eq!(
            relay.read(|relay| relay.recorded_handbacks().len()).await,
            1
        );
    }
}

#[cfg(all(test, unix))]
mod local_handback_receipt_tests {
    use super::*;
    use crate::relay::RelayCell;
    use crate::relay::test_support::{prompt, submit_relay};
    use crate::worker_runtime::peer_client::test_support::{
        CHILD_ID, INSTANCE, PARENT_ID, TestPeer, WorkerPair,
    };
    use mj_core::subagent::{SubagentKind, SubagentToolAction};

    fn child_endpoint(pair: &WorkerPair) -> (SubagentEndpoint, Arc<RelayCell>) {
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(&pair.child_root, CHILD_ID, "test").unwrap(),
        ));
        let mut endpoint = SubagentEndpoint::open(&pair.child_root).unwrap();
        endpoint.relay = Some(relay.clone());
        endpoint.subagent_kind = Some(SubagentKind::Worker);
        endpoint.handback_tool = true;
        (endpoint, relay)
    }

    fn start_turn(relay: &Arc<RelayCell>, command_id: &str) {
        let command_id = command_id.to_owned();
        relay.write_blocking(move |owner| {
            submit_relay(owner, &command_id, prompt("do the work"));
            owner.claim_pending_commands(true).unwrap();
            assert!(owner.originating_command_id().is_some());
        });
    }

    async fn request(
        endpoint: &SubagentEndpoint,
        request: SubagentToolRequest,
    ) -> serde_json::Value {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt};
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        let mut body = serde_json::to_vec(&request).unwrap();
        body.push(b'\n');
        write.write_all(&body).await.unwrap();
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(5),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .expect("the worker answers")
        .unwrap();
        served.await.unwrap().unwrap();
        serde_json::from_str(line.trim()).unwrap()
    }

    async fn acknowledge(endpoint: &SubagentEndpoint, request_id: &str) {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt};
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        let mut body = serde_json::to_vec(&serde_json::json!({
            "acknowledge_result": request_id,
        }))
        .unwrap();
        body.push(b'\n');
        write.write_all(&body).await.unwrap();
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(5),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .expect("the worker acknowledges")
        .unwrap();
        served.await.unwrap().unwrap();
    }

    fn handback_request(id: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::Handback {
                message: "done".into(),
            },
        }
    }

    /// Local handbacks never reach the daemon, so the daemon never
    /// acknowledges them. Their receipts must still retire on the caller's
    /// acknowledgement, or a long outage fills the 512-slot admission bound
    /// and refuses later work.
    #[tokio::test]
    async fn local_handbacks_retire_without_daemon_acknowledgements() {
        let pair = WorkerPair::new(INSTANCE);
        let (endpoint, relay) = child_endpoint(&pair);
        start_turn(&relay, "turn-1-prompt");
        let count = mj_core::relay::RELAY_RETRY_ID_RETENTION + 1;
        for index in 0..count {
            let request_id = format!("local-report-{index:04}");
            let reply = request(&endpoint, handback_request(&request_id)).await;
            assert_eq!(reply["accepted"], true, "{reply}");
            acknowledge(&endpoint, &request_id).await;
        }
        let (queued, completed) = endpoint.snapshot();
        assert!(queued.is_empty());
        assert!(
            completed.len() <= mj_core::relay::RELAY_RETRY_ID_RETENTION,
            "acknowledged local receipts are evictable, not stuck at {}",
            completed.len()
        );

        // A later send is still admitted: the admission bound no longer
        // counts receipts no daemon will ever acknowledge.
        let parent = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, Vec::new()).await;
        let send = SubagentToolRequest {
            originating_command_id: None,
            request_id: "send-after-outage".into(),
            created_at_ms: 1,
            action: SubagentToolAction::SendMessage {
                child_session_id: PARENT_ID.into(),
                message: "keep going".into(),
            },
        };
        let reply = request(&endpoint, send).await;
        assert_eq!(reply["accepted"], true, "{reply}");
        let payload: serde_json::Value =
            serde_json::from_str(reply["result"]["message"].as_str().unwrap()).unwrap();
        assert_eq!(payload["status"], "accepted", "{reply}");
        parent.shutdown();
    }
}

/// Real-time integration tests for the colocated lifecycle. Every side here is
/// the production implementation over real Unix sockets: two relay cells, two
/// `SubagentEndpoint`s, two `control.sock` servers, and the staged
/// `peer.json`/`ownership.json` identities. The daemon side is driven through
/// its own protocol entry points, not a mock, so the test proves the pieces
/// agree rather than that a stub was called.
#[cfg(all(test, unix))]
mod colocated_lifecycle_tests {
    use super::*;
    use crate::relay::test_support::{prompt, submit_relay};
    use crate::relay::{DurableRelay, RelayCell, RelayCommandOutcome};
    use crate::worker_runtime::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};
    use crate::worker_runtime::peer_client::test_support::{
        CHILD_ID, INSTANCE, PARENT_ID, WorkerPair,
    };
    use crate::worker_runtime::peer_client::{PeerTarget, submit_peer_mailbox};
    use crate::worker_runtime::unix::{ConnectionRuntime, serve_client_with_memory};
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
    use mj_core::subagent::{SubagentKind, SubagentToolAction};
    use tokio::sync::mpsc;

    fn done(id: &str) -> SubagentToolResult {
        SubagentToolResult {
            request_id: id.into(),
            completed_at_ms: 2,
            is_error: false,
            message: "done".into(),
        }
    }

    fn handback_request(id: &str, message: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::Handback {
                message: message.into(),
            },
        }
    }

    fn send_request(id: &str, target: &str, text: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::SendMessage {
                child_session_id: target.into(),
                message: text.into(),
            },
        }
    }

    fn request(id: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::ListAgents,
        }
    }

    fn spawn_request(id: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::Spawn {
                spawn_worktree: None,
                no_github_credentials: false,
                task_name: "colocated-probe".into(),
                instructions: "do the work".into(),
                task_type: mj_core::subagent::SubagentTaskType::default(),
                working_directory: PathBuf::new(),
                context: None,
                files: Vec::new(),
            },
        }
    }

    fn review_request(id: &str) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms: 1,
            action: SubagentToolAction::RequestReview {
                paths: Vec::new(),
                default_base: false,
            },
        }
    }

    fn start_turn(relay: &Arc<RelayCell>, command_id: &str) {
        let command_id = command_id.to_owned();
        relay.write_blocking(move |owner| {
            submit_relay(owner, &command_id, prompt("do the work"));
            owner.claim_pending_commands(true).unwrap();
            assert_eq!(
                owner.originating_command_id().as_deref(),
                Some(command_id.as_str())
            );
        });
    }

    fn finish_turn(
        relay: &Arc<RelayCell>,
        command_id: &str,
    ) -> crate::relay::ReportableLocalFinish {
        let command_id = command_id.to_owned();
        relay.write_blocking(move |owner| {
            owner
                .record_command_completed(
                    &command_id,
                    RelayCommandOutcome::Prompt {
                        stop_reason: "end_turn".into(),
                        usage: None,
                        diagnostic: None,
                        work_facts: None,
                    },
                )
                .unwrap();
            owner
                .take_reportable_local_finish()
                .expect("a clean handback turn reports locally")
        })
    }

    fn finished_reports(relay: &Arc<RelayCell>) -> Vec<mj_core::mailbox::SubagentFinishedReport> {
        relay.read_blocking(|relay| {
            relay
                .pending_mailbox_events()
                .iter()
                .filter_map(|event| match &event.body {
                    MailboxEventBody::SubagentFinished { report } => Some(report.as_ref().clone()),
                    _ => None,
                })
                .collect()
        })
    }

    fn pending_key(relay: &Arc<RelayCell>, key: &str) -> bool {
        let key = key.to_owned();
        relay.read_blocking(move |relay| {
            relay
                .pending_mailbox_events()
                .iter()
                .any(|event| event.key == key)
        })
    }

    async fn wait_until(what: &str, mut condition: impl FnMut() -> bool) {
        // A hang detector, not a latency assertion: a loaded macOS CI runner
        // runs this whole package's tests in one process.
        let deadline = tokio::time::Instant::now() + Duration::from_secs(15);
        while !condition() {
            assert!(
                tokio::time::Instant::now() < deadline,
                "timed out waiting for {what}"
            );
            tokio::time::sleep(Duration::from_millis(2)).await;
        }
    }

    async fn start_call(
        endpoint: &SubagentEndpoint,
        request: SubagentToolRequest,
    ) -> (
        mj_core::runtime::JoinHandle<Result<()>>,
        tokio::net::unix::OwnedReadHalf,
        tokio::net::unix::OwnedWriteHalf,
    ) {
        use tokio::io::AsyncWriteExt;
        let (client, server) = UnixStream::pair().unwrap();
        let served = mj_core::runtime::spawn(serve_one(server, endpoint.clone()));
        let (read, mut write) = client.into_split();
        let mut body = serde_json::to_vec(&request).unwrap();
        body.push(b'\n');
        write.write_all(&body).await.unwrap();
        (served, read, write)
    }

    async fn read_reply(read: tokio::net::unix::OwnedReadHalf) -> serde_json::Value {
        use tokio::io::AsyncBufReadExt;
        let mut line = String::new();
        tokio::time::timeout(
            Duration::from_secs(5),
            BufReader::new(read).read_line(&mut line),
        )
        .await
        .expect("the worker answers")
        .unwrap();
        serde_json::from_str(line.trim()).unwrap()
    }

    fn reply_payload(reply: &serde_json::Value) -> serde_json::Value {
        serde_json::from_str(
            reply["result"]["message"]
                .as_str()
                .expect("the reply carries a message"),
        )
        .unwrap()
    }

    /// Serve one worker root's production `control.sock` protocol.
    fn serve_root(
        root: &Path,
        relay: Arc<RelayCell>,
        endpoint: SubagentEndpoint,
        presence: Arc<DaemonPresence>,
    ) -> mj_core::runtime::JoinHandle<Result<()>> {
        let listener = UnixListener::bind(root.join("control.sock")).unwrap();
        mj_core::runtime::spawn(async move {
            let (wake, wake_receiver) = mpsc::channel(8);
            let (fatal, fatal_receiver) = mpsc::channel(8);
            let _keep_alive = (wake_receiver, fatal_receiver);
            loop {
                let (stream, _) = listener.accept().await?;
                let relay = relay.clone();
                let endpoint = endpoint.clone();
                let presence = presence.clone();
                let wake = wake.clone();
                let fatal = fatal.clone();
                mj_core::runtime::spawn(async move {
                    let runtime = ConnectionRuntime {
                        subagents: Some(endpoint),
                        presence: Some(presence),
                        ..Default::default()
                    };
                    // A peer or daemon connection ending is not this test's
                    // subject; the caller observes its effects directly.
                    let _ = serve_client_with_memory(
                        stream,
                        relay,
                        wake,
                        Err("no credentials".into()),
                        runtime,
                        fatal,
                    )
                    .await;
                });
            }
        })
    }

    fn child_target(pair: &WorkerPair) -> PeerTarget {
        let peer: mj_core::worker_launch::WorkerPeerInfo = serde_json::from_slice(
            &std::fs::read(
                pair.child_root
                    .join(mj_core::worker_launch::WORKER_PEER_FILE),
            )
            .unwrap(),
        )
        .unwrap();
        PeerTarget {
            root: pair.child_root.clone(),
            peer,
            own_child: true,
        }
    }

    /// Milestone 5 scenario 1: a parent and its own borrowed child keep
    /// working while the daemon is absent, then catch up when it returns.
    #[tokio::test]
    async fn offline_colocated_lifecycle_reports_locally_and_recovers_on_daemon_return() {
        let pair = WorkerPair::new(INSTANCE);
        let parent_relay = Arc::new(RelayCell::new(
            DurableRelay::open(&pair.parent_root, PARENT_ID, "test").unwrap(),
        ));
        let child_relay = Arc::new(RelayCell::new(
            DurableRelay::open(&pair.child_root, CHILD_ID, "test").unwrap(),
        ));
        let parent_presence = Arc::new(DaemonPresence::open_with_grace(
            &pair.parent_root,
            Duration::from_millis(80),
        ));
        let child_presence = Arc::new(DaemonPresence::open_with_grace(
            &pair.child_root,
            Duration::from_millis(80),
        ));
        let mut parent = SubagentEndpoint::open(&pair.parent_root).unwrap();
        parent.relay = Some(parent_relay.clone());
        parent.presence = Some(parent_presence.clone());
        let mut child = SubagentEndpoint::open(&pair.child_root).unwrap();
        child.relay = Some(child_relay.clone());
        child.presence = Some(child_presence.clone());
        child.subagent_kind = Some(SubagentKind::Worker);
        child.handback_tool = true;
        let parent_server = serve_root(
            &pair.parent_root,
            parent_relay.clone(),
            parent.clone(),
            parent_presence.clone(),
        );
        let child_server = serve_root(
            &pair.child_root,
            child_relay.clone(),
            child.clone(),
            child_presence.clone(),
        );

        // Turn 1: handback is handled locally, and the completed turn's
        // SubagentFinished crosses the real parent control socket.
        start_turn(&child_relay, "turn-1-prompt");
        let (served, read, _write) =
            start_call(&child, handback_request("report-1", "turn one done")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], true, "{reply}");
        let finish = finish_turn(&child_relay, "turn-1-prompt");
        child.spawn_local_finish(finish);
        wait_until("the parent receives Turn 1's finish", || {
            finished_reports(&parent_relay).len() == 1
        })
        .await;
        let reports = finished_reports(&parent_relay);
        assert_eq!(reports[0].output.as_deref(), Some("turn one done"));
        assert_eq!(reports[0].state, "completed");
        wait_until("the child records the parent's acceptance ordinal", || {
            child_relay.read_blocking(|relay| {
                relay
                    .locally_reported_finishes()
                    .iter()
                    .any(|receipt| receipt.parent_accepted_ordinal.is_some())
            })
        })
        .await;

        // Parent -> child message while no daemon drains either queue.
        let (served, read, _write) =
            start_call(&parent, send_request("message-1", CHILD_ID, "keep going")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        let payload = reply_payload(&reply);
        assert!(
            matches!(payload["status"].as_str(), Some("accepted" | "queued")),
            "{payload}"
        );
        assert_eq!(payload["via"], "mailbox", "{payload}");
        wait_until("the child receives the parent's message", || {
            pending_key(&child_relay, "subagent-message-message-1")
        })
        .await;

        // Turn 2: the child's next completed turn is reported locally too.
        start_turn(&child_relay, "turn-2-prompt");
        let (served, read, _write) =
            start_call(&child, handback_request("report-2", "turn two done")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["accepted"], true, "{reply}");
        let finish = finish_turn(&child_relay, "turn-2-prompt");
        child.spawn_local_finish(finish);
        wait_until("the parent receives Turn 2's finish", || {
            finished_reports(&parent_relay).len() == 2
        })
        .await;
        assert_eq!(
            finished_reports(&parent_relay)
                .iter()
                .map(|report| report.output.as_deref())
                .collect::<Vec<_>>(),
            [Some("turn one done"), Some("turn two done")]
        );

        // Daemon-only calls fail cleanly once the 80 ms grace expires, and
        // leave no ghost requests behind.
        tokio::time::sleep(Duration::from_millis(120)).await;
        for (id, request, tool) in [
            ("daemon-list", request("daemon-list"), "list_agents"),
            (
                "daemon-spawn",
                spawn_request("daemon-spawn"),
                "spawn_worker",
            ),
            (
                "daemon-review",
                review_request("daemon-review"),
                "request_review",
            ),
        ] {
            let (served, read, _write) = start_call(&parent, request).await;
            let reply = read_reply(read).await;
            served.await.unwrap().unwrap();
            let payload = reply_payload(&reply);
            assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
            assert_eq!(payload["tool"], tool, "{payload}");
            assert_eq!(payload["accepted"], false, "{payload}");
            assert_eq!(payload["will_notify_on_return"], true, "{payload}");
            assert!(
                !parent
                    .snapshot()
                    .0
                    .iter()
                    .any(|queued| queued.request_id == id),
                "{tool} left a ghost request"
            );
        }
        let mut history = super::super::history::HistoryEndpoint::default();
        history.set_presence(parent_presence.clone());
        let error = history
            .query(mj_core::history::HistoryQuery::SearchHistory {
                query: "needle".into(),
                session_ids: None,
                session_id: None,
                role: None,
                order: None,
                limit: 20,
                context_messages: 0,
                max_chars: 16_000,
                cursor: None,
            })
            .await
            .unwrap_err();
        assert!(
            error
                .downcast_ref::<mj_core::history::HistoryDaemonUnavailable>()
                .is_some(),
            "{error:#}"
        );
        assert!(history.requests().is_empty(), "no ghost history query");

        // Reconnecting drains both queues and journals exactly one wake that
        // names every deferred tool; the notice file is removed with it.
        let notice_file = pair.parent_root.join(DAEMON_RETURN_NOTICE_FILE);
        assert!(notice_file.exists());
        // Keep the fake daemon's short presence lease alive through recovery.
        // A runnable task prevents Tokio from auto-advancing the paused clock
        // while the real socket and relay operations make progress.
        tokio::time::pause();
        let clock_guard = mj_core::runtime::spawn(async {
            loop {
                tokio::task::yield_now().await;
            }
        });
        let (wake, mut wake_events) = mpsc::channel(1);
        let connection = parent_presence.connect();
        super::super::unix::daemon_queue_resumed(
            &Some(parent_presence.clone()),
            Some(connection.connection_id()),
            true,
            &parent_relay,
            &wake,
        )
        .await;
        super::super::unix::daemon_queue_resumed(
            &Some(parent_presence.clone()),
            Some(connection.connection_id()),
            false,
            &parent_relay,
            &wake,
        )
        .await;
        assert!(!notice_file.exists());
        assert!(wake_events.try_recv().is_ok());
        let returned = parent_relay
            .read(|owner| {
                owner
                    .pending_mailbox_events()
                    .iter()
                    .filter(|event| event.key.starts_with("daemon-returned-"))
                    .cloned()
                    .collect::<Vec<_>>()
            })
            .await;
        assert_eq!(returned.len(), 1, "one coalesced wake");
        let MailboxEventBody::PlainText { text } = &returned[0].body else {
            panic!("the return wake is plain text");
        };
        for tool in [
            "list_agents",
            "spawn_worker",
            "request_review",
            "search_history",
        ] {
            assert!(text.contains(tool), "the wake names {tool}: {text}");
        }

        // A retried daemon-only call now reaches the daemon.
        let (served, read, _write) = start_call(&parent, request("retry-list")).await;
        let deadline = std::time::Instant::now() + Duration::from_secs(15);
        while !parent
            .snapshot()
            .0
            .iter()
            .any(|queued| queued.request_id == "retry-list")
        {
            assert!(
                !served.is_finished(),
                "the retried call was refused before queuing"
            );
            assert!(
                std::time::Instant::now() < deadline,
                "timed out waiting for the retried call is queued"
            );
            tokio::task::yield_now().await;
        }
        parent.complete(done("retry-list")).unwrap();
        clock_guard.abort();
        tokio::time::resume();
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        assert_eq!(reply["result"]["request_id"], "retry-list", "{reply}");

        parent_server.abort();
        child_server.abort();
    }

    /// Milestone 5 scenario 2: the daemon claimed a mutating call and then
    /// vanished. The caller gets the unknown-outcome answer, the request stays
    /// durable, and the returning daemon completes it with no leaked slot.
    #[tokio::test]
    async fn a_claimed_spawn_recovers_when_the_daemon_vanishes() {
        let pair = WorkerPair::new(INSTANCE);
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(&pair.parent_root, PARENT_ID, "test").unwrap(),
        ));
        let presence = Arc::new(DaemonPresence::open_with_grace(
            &pair.parent_root,
            Duration::from_millis(80),
        ));
        let mut endpoint = SubagentEndpoint::open(&pair.parent_root).unwrap();
        endpoint.relay = Some(relay.clone());
        endpoint.presence = Some(presence.clone());
        endpoint.enqueue(spawn_request("claimed-spawn")).unwrap();
        endpoint.claim_requests(&["claimed-spawn".into()]).unwrap();

        tokio::time::sleep(Duration::from_millis(120)).await;
        let (served, read, _write) = start_call(&endpoint, spawn_request("claimed-spawn")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        let payload = reply_payload(&reply);
        assert_eq!(
            payload["status"], "daemon_unavailable_outcome_unknown",
            "{payload}"
        );
        assert_eq!(payload["accepted"], true, "{payload}");
        assert_eq!(payload["claimed"], true, "{payload}");
        {
            let state = endpoint.state.lock().unwrap();
            assert!(state.requests.contains_key("claimed-spawn"));
            assert!(state.claimed_requests.contains("claimed-spawn"));
            assert!(state.answered_without_ack.contains("claimed-spawn"));
        }
        let notice_file = pair.parent_root.join(DAEMON_RETURN_NOTICE_FILE);
        let notice: super::super::daemon_presence::DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&notice_file).unwrap()).unwrap();
        assert_eq!(
            notice.unknown_outcome_tools,
            BTreeSet::from(["spawn_worker".to_owned()])
        );

        let (wake, mut wake_events) = mpsc::channel(1);
        let connection = presence.connect();
        super::super::unix::daemon_queue_resumed(
            &Some(presence.clone()),
            Some(connection.connection_id()),
            true,
            &relay,
            &wake,
        )
        .await;
        assert!(wake_events.try_recv().is_ok());
        assert!(!notice_file.exists());

        endpoint.complete(done("claimed-spawn")).unwrap();
        endpoint
            .acknowledge_replies(&["claimed-spawn".into()], false)
            .unwrap();
        {
            let state = endpoint.state.lock().unwrap();
            assert!(state.requests.is_empty());
            assert!(state.claimed_requests.is_empty());
            assert!(state.answered_without_ack.is_empty());
            assert!(state.caller_acknowledged.contains("claimed-spawn"));
        }
        assert!(
            !endpoint.result_path("claimed-spawn").exists(),
            "the receipt retires and leaves no leaked slot"
        );
    }

    /// Milestone 5 scenario 3: a message the daemon queued for a parked child
    /// must arrive before a peer message may overtake it, even across the two
    /// routes.
    #[tokio::test]
    async fn a_peer_message_waits_for_the_daemon_queued_predecessor() {
        let pair = WorkerPair::new(INSTANCE);
        let child_relay = Arc::new(RelayCell::new(
            DurableRelay::open(&pair.child_root, CHILD_ID, "test").unwrap(),
        ));
        let child_presence = Arc::new(DaemonPresence::open_with_grace(
            &pair.child_root,
            Duration::from_millis(80),
        ));
        let mut child = SubagentEndpoint::open(&pair.child_root).unwrap();
        child.relay = Some(child_relay.clone());
        child.presence = Some(child_presence.clone());
        child.subagent_kind = Some(SubagentKind::Worker);
        let child_server = serve_root(
            &pair.child_root,
            child_relay.clone(),
            child.clone(),
            child_presence,
        );
        let presence = Arc::new(DaemonPresence::open_with_grace(
            &pair.parent_root,
            Duration::from_millis(80),
        ));
        let mut parent = SubagentEndpoint::open(&pair.parent_root).unwrap();
        parent.presence = Some(presence.clone());

        // The daemon queued message-1 for the parked child and the parent has
        // not confirmed it: exactly what `unconfirmed_send_order` records.
        {
            let mut state = parent.state.lock().unwrap();
            state.unconfirmed_send_order.insert(
                CHILD_ID.to_owned(),
                vec![("message-1".into(), "subagent-message-message-1".into())],
            );
        }
        tokio::time::sleep(Duration::from_millis(120)).await;
        let (served, read, _write) =
            start_call(&parent, send_request("message-2", CHILD_ID, "second")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        let payload = reply_payload(&reply);
        assert_eq!(payload["status"], "daemon_unavailable", "{payload}");
        assert!(
            !pending_key(&child_relay, "subagent-message-message-2"),
            "message-2 must not overtake message-1"
        );

        // The daemon's catch-up delivers message-1 over the same real socket.
        let target = child_target(&pair);
        let first = MailboxEvent {
            key: "subagent-message-message-1".into(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: 1,
            body: MailboxEventBody::ParentMessage {
                text: "first".into(),
            },
        };
        assert!(matches!(
            submit_peer_mailbox(&target, &first, &[]).await,
            crate::worker_runtime::peer_client::PeerSubmitOutcome::Accepted { .. }
        ));
        wait_until("message-1 reaches the child", || {
            pending_key(&child_relay, "subagent-message-message-1")
        })
        .await;

        // The daemon confirmed its predecessor; a retry of the peer message
        // now carries it and the target accepts both in order.
        parent
            .state
            .lock()
            .unwrap()
            .unconfirmed_send_order
            .remove(CHILD_ID);
        let (served, read, _write) =
            start_call(&parent, send_request("message-2", CHILD_ID, "second")).await;
        let reply = read_reply(read).await;
        served.await.unwrap().unwrap();
        let payload = reply_payload(&reply);
        assert_eq!(payload["status"], "accepted", "{payload}");
        assert_eq!(payload["event_key"], "subagent-message-message-2");
        let keys = child_relay
            .read(|child| {
                child
                    .pending_mailbox_events()
                    .iter()
                    .skip_while(|event| event.key != "subagent-message-message-1")
                    .map(|event| event.key.clone())
                    .collect::<Vec<_>>()
            })
            .await;
        assert_eq!(
            keys,
            ["subagent-message-message-1", "subagent-message-message-2"],
            "message-2 is accepted strictly after its predecessor"
        );
        child_server.abort();
    }
}
