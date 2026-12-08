//! Exact harness versions used by Mjolnir-managed installations.
//!
//! Installation lives in `brokk-mj-harness-install`. This module holds shared
//! pin metadata and managed-install paths and manifests so the controller
//! and worker agree on installations.

use std::collections::BTreeMap;
use std::ffi::OsStr;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};

use crate::config::HarnessKind;

pub const MANIFEST_FILE: &str = "mj-harness.json";
pub const BAKED_HARNESS_ROOT: &str = "/opt/mj-harnesses";
pub const BAKED_NODE_MANIFEST_FILE: &str = "mj-node.json";

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BakedNodeManifest {
    schema: u32,
    version: String,
}

impl BakedNodeManifest {
    pub fn current() -> Self {
        Self {
            schema: 1,
            version: NODE_VERSION.to_owned(),
        }
    }
}

pub fn baked_node_manifest_matches(path: &Path, version: &str) -> Result<bool> {
    let file = path.join(BAKED_NODE_MANIFEST_FILE);
    let body = match std::fs::read(&file) {
        Ok(body) => body,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(false),
        Err(error) => return Err(error).with_context(|| format!("read {}", file.display())),
    };
    Ok(serde_json::from_slice::<BakedNodeManifest>(&body)
        .is_ok_and(|manifest| manifest.schema == 1 && manifest.version == version))
}

pub fn baked_harness_install_dir(root: &Path, harness: HarnessKind) -> PathBuf {
    managed_harness_install_dir(&root.join("harnesses"), harness)
}

pub fn baked_node_install_dir(root: &Path, folder: &str) -> PathBuf {
    root.join("node").join(folder)
}

pub const LEASE_FILE: &str = ".lease";
pub const CODEX_CLI_ENTRYPOINT: &str = "node_modules/.bin/codex";
const MANAGED_RUNTIMES_DIR: &str = "mjolnir";
const MANAGED_HARNESSES_DIR: &str = "harnesses";
const MANAGED_NODE_DIR: &str = "node";

/// The exact Node.js release Mjolnir installs when the target has no
/// compatible runtime. Keep this in lockstep with `mj-harness-install/assets/node/runtime.json`.
pub const NODE_VERSION: &str = "24.22.1";
pub const NODE_MINIMUM_VERSION: &str = "22.0.0";
pub const DSH_ACP_MINIMUM_NODE_VERSION: &str = "24.9.0";

/// Keep in lockstep with `mj-harness-install/assets/mise/runtime.json`. Static musl binary hashes:
/// https://github.com/jdx/mise/releases/download/v2026.11.9/SHASUMS256.txt
pub const MISE_VERSION: &str = "2026.11.9";

/// The install receipt written by the worker and checked by managed clients.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ManagedHarnessManifest {
    schema: u32,
    harness: HarnessKind,
    install_id: String,
}

impl ManagedHarnessManifest {
    pub fn for_harness(harness: HarnessKind) -> Self {
        Self::for_install(harness, pin(harness).install_id)
    }

    pub fn for_install(harness: HarnessKind, install_id: &str) -> Self {
        Self {
            schema: 1,
            harness,
            install_id: install_id.to_owned(),
        }
    }
}

/// Resolve the shared managed-harness cache root from the target environment.
///
/// A non-empty `XDG_CACHE_HOME` takes precedence over `HOME/.cache`; the
/// resulting base must be absolute on every target.
pub fn managed_harness_cache_root(
    xdg_cache_home: Option<&OsStr>,
    home: Option<&OsStr>,
) -> Result<PathBuf> {
    Ok(managed_cache_base(xdg_cache_home, home)?.join(MANAGED_HARNESSES_DIR))
}

/// Resolve the cache directory that holds Mjolnir's pinned Node.js releases.
pub fn managed_node_cache_root(
    xdg_cache_home: Option<&OsStr>,
    home: Option<&OsStr>,
) -> Result<PathBuf> {
    Ok(managed_cache_base(xdg_cache_home, home)?.join(MANAGED_NODE_DIR))
}

fn managed_cache_base(xdg_cache_home: Option<&OsStr>, home: Option<&OsStr>) -> Result<PathBuf> {
    let base = match xdg_cache_home.filter(|path| !path.is_empty()) {
        Some(path) => PathBuf::from(path),
        None => PathBuf::from(
            home.filter(|path| !path.is_empty())
                .context("managed harness installation needs HOME or XDG_CACHE_HOME")?,
        )
        .join(".cache"),
    };
    if !base.is_absolute() {
        bail!(
            "managed harness cache root must be absolute: {}",
            base.display()
        );
    }
    Ok(base.join(MANAGED_RUNTIMES_DIR))
}

/// Resolve the pinned install directory under a managed-harness cache root.
pub fn managed_harness_install_dir(cache_root: &Path, harness: HarnessKind) -> PathBuf {
    cache_root.join(harness.id()).join(pin(harness).install_id)
}

/// Check that an installation carries the receipt for the current harness pin.
/// Missing and malformed receipts are incomplete installs; other read failures
/// are returned with their path for diagnostics.
pub fn managed_harness_manifest_matches(
    path: &Path,
    harness: HarnessKind,
    install_id: &str,
) -> Result<bool> {
    let manifest_path = path.join(MANIFEST_FILE);
    let body = match std::fs::read(&manifest_path) {
        Ok(body) => body,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(false),
        Err(error) => {
            return Err(error).with_context(|| {
                format!("read managed harness manifest {}", manifest_path.display())
            });
        }
    };
    let manifest: ManagedHarnessManifest = match serde_json::from_slice(&body) {
        Ok(manifest) => manifest,
        Err(_) => return Ok(false),
    };
    Ok(manifest == ManagedHarnessManifest::for_install(harness, install_id))
}

pub const CODEX_ACP_PACKAGE: &str = "@brokkai/codex-acp";
pub const CODEX_ACP_VERSION: &str = "1.15.1";
pub const CODEX_CLI_VERSION: &str = "0.170.0";
pub const CLAUDE_ACP_VERSION: &str = "0.108.0";
pub const CLAUDE_CLI_VERSION: &str = "2.1.326";
pub const KIMI_VERSION: &str = "2.6.3";
pub const GROK_VERSION: &str = "1.0.89";
pub const MUSE_ACP_PACKAGE: &str = "@brokkai/muse-acp";
pub const MUSE_ACP_VERSION: &str = "0.28.0";
pub const MUSE_VERSION: &str = "1.4.28-R10562.1";
pub const OPENCODE_VERSION: &str = "2.2.7";
pub const DSH_ACP_VERSION: &str = "0.8.2";
pub const DSH_ACP_PACKAGE: &str = "@brokkai/dsh-acp";
// Do not upgrade past 1.5.16 until https://github.com/google-antigravity/antigravity-cli/issues/1890 is fixed.
pub const ANTIGRAVITY_VERSION: &str = "1.5.16";

pub const fn harness_node_minimum_version(kind: HarnessKind) -> &'static str {
    match kind {
        HarnessKind::Dsh => DSH_ACP_MINIMUM_NODE_VERSION,
        // @minimax-ai/code 0.8.2 requires 22.19+ and excludes Node 23 and 27+.
        HarnessKind::Mcode => "22.19.0",
        _ => NODE_MINIMUM_VERSION,
    }
}

pub fn node_version_is_at_least(version: &str, minimum: &str) -> bool {
    fn components(version: &str) -> Option<(u64, u64, u64)> {
        let version = version.trim().trim_start_matches('v');
        let mut parts = version.split('.');
        let mut component = || {
            parts
                .next()
                .unwrap_or("0")
                .split('-')
                .next()?
                .parse::<u64>()
                .ok()
        };
        Some((component()?, component()?, component()?))
    }
    components(version)
        .zip(components(minimum))
        .is_some_and(|(version, minimum)| version >= minimum)
}

/// A shell expression that succeeds when `node` meets `minimum`.
pub fn node_version_check_script(minimum: &str) -> String {
    node_version_check_for_script("node", minimum)
}

/// A shell expression that succeeds when `executable` meets `minimum`.
pub fn node_version_check_for_script(executable: &str, minimum: &str) -> String {
    let mut parts = minimum.split('.');
    let major = parts.next().and_then(|part| part.parse::<u64>().ok());
    let minor = parts.next().and_then(|part| part.parse::<u64>().ok());
    let (major, minor) = major
        .zip(minor)
        .expect("Node minimum versions start with numeric major and minor versions");
    format!(
        "{executable} -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > {major} || (major === {major} && minor >= {minor}) ? 0 : 1)'"
    )
}

/// The shell commands that start OpenCode's ACP server with the executable
/// named by `$opencode`, for the managed install and the container fallback
/// alike.
///
/// OpenCode 2 keeps its logins in its database, which a session home starts
/// without, so the commands first import the logins staging wrote into the
/// home ([`HarnessKind::credential_file_name`]). `auth import` adds only the
/// entries the database lacks, so a relaunch imports nothing again, and
/// `--standalone` keeps it off any OpenCode background service. Its report
/// goes to standard error because standard output is the ACP stream, and a
/// failed import fails the launch rather than starting a session without
/// the logins.
pub fn opencode_acp_script() -> String {
    let kind = HarnessKind::OpenCode;
    format!(
        "logins=\"${{{config}:?}}/{id}/{logins}\"; if [ -f \"$logins\" ]; then \"$opencode\" auth import --standalone \"$logins\" >&2 || exit; fi; exec \"$opencode\" {acp}",
        config = kind.home_env(),
        id = kind.id(),
        logins = kind.credential_file_name(),
        acp = kind
            .bridge_args(crate::config::ExecutionPolicy::ConfiguredApprovals)
            .join(" "),
    )
}

/// The most bytes dsh-acp reads from one instruction file.
pub const DSH_ACP_INSTRUCTIONS_LIMIT: usize = 1024 * 1024;

/// Why dsh-acp cannot load an instruction file.
/// The controller refuses a session for any of these before it launches anything
/// ([`crate::config::HarnessProfile::ensure_ready`]).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum UndeliverableDshInstructions {
    /// The path exists but is not a regular file.
    NotRegularFile,
    /// The file has more bytes than [`DSH_ACP_INSTRUCTIONS_LIMIT`].
    TooLong { bytes: u64 },
    /// The file is not UTF-8, and dsh-acp refuses instruction files that are
    /// not. `line` is the line with the first byte that is not.
    NotUtf8 { line: usize },
}

/// Whether dsh-acp can load the instruction file at `path`. Like dsh-acp,
/// this reads only a regular file.
pub fn undeliverable_dsh_instructions(
    path: &Path,
) -> std::io::Result<Option<UndeliverableDshInstructions>> {
    let metadata = match std::fs::metadata(path) {
        Ok(metadata) if metadata.is_file() => metadata,
        Ok(_) => return Ok(Some(UndeliverableDshInstructions::NotRegularFile)),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(error) => return Err(error),
    };
    let too_long = |bytes: u64| {
        (bytes > DSH_ACP_INSTRUCTIONS_LIMIT as u64)
            .then_some(UndeliverableDshInstructions::TooLong { bytes })
    };
    if let Some(problem) = too_long(metadata.len()) {
        return Ok(Some(problem));
    }
    let contents = std::fs::read(path)?;
    if let Some(problem) = too_long(contents.len() as u64) {
        return Ok(Some(problem));
    }
    Ok(std::str::from_utf8(&contents).err().map(|error| {
        let before = &contents[..error.valid_up_to()];
        UndeliverableDshInstructions::NotUtf8 {
            line: before.iter().filter(|&&byte| byte == b'\n').count() + 1,
        }
    }))
}

/// The native DSH state directory beneath dsh-acp's data directory.
pub const DSH_HOME_DIRECTORY: &str = "dsh-home";

/// The profile-home-relative path of DSH's SDK composition patch, the file
/// Mjolnir stages into sessions and discovery reads.
pub const DSH_SDK_PROFILE_PATCH_PATH: &str = "dsh-home/profiles/sdk/cordis.patch.yml";

/// The home-level patch layer DSH applies over every profile's composition.
pub const DSH_HOME_PATCH_FILE: &str = "cordis.patch.yml";

/// The DSH base-bundle rows that provide native sub-agents, their tools, the
/// identity prompt and the delegation features built on them. DSH loads them
/// for every profile, so a session that must not delegate natively removes
/// them with [`dsh_native_subagents_patch`]. The ids are the pinned DSH
/// base bundle's; `tests/e2e/dsh_native_subagent_patch.py` checks them against
/// the pinned dsh-acp installation.
pub const DSH_NATIVE_SUBAGENT_PLUGIN_ROWS: &[&str] = &[
    "subagent",
    "agent-team",
    "tool-agent-team",
    "subagent-spawn-in-process",
    "subagent-fork-in-process",
    "tool-subagent-control",
    "tool-subagent",
    "tool-subagent-fork",
    "workflow-ptc",
    "tool-workflow",
];

/// The DSH home patch for one launch. `suppress_native_subagents` comes from
/// the session's effective delegation policy ([`crate::subagent::SubagentPolicy::suppresses_native`]),
/// so this file applies exactly the decision the harness-neutral launchers
/// make. A native session gets an empty patch rather than no file, so a
/// retained home cannot keep an older launch's suppression.
pub fn dsh_native_subagents_patch(suppress_native_subagents: bool) -> String {
    if !suppress_native_subagents {
        return "[]\n".to_owned();
    }
    let mut patch = String::from(
        "# Mjolnir suppresses DSH's own delegation plugins for this session.\n\
         # The ids are the pinned DSH base bundle's native-delegation rows.\n",
    );
    for id in DSH_NATIVE_SUBAGENT_PLUGIN_ROWS {
        patch.push_str(&format!("- id: {id}\n  disabled: true\n"));
    }
    patch
}

pub fn dsh_launch_environment(
    environment: &BTreeMap<String, String>,
) -> Result<BTreeMap<String, String>> {
    let data = environment
        .get(HarnessKind::Dsh.home_env())
        .filter(|value| !value.is_empty())
        .ok_or_else(|| {
            anyhow::anyhow!(
                "Mjolnir requires DSH_ACP_DATA_DIR to keep dsh-acp sessions outside the workspace"
            )
        })?;
    Ok(BTreeMap::from([
        (
            "DSH_ACP_DSH_HOME".into(),
            crate::target_path::text(&crate::target_path::join(
                Path::new(data),
                Path::new(DSH_HOME_DIRECTORY),
            )),
        ),
        ("DSH_ACP_SYSTEM_PROMPT".into(), String::new()),
    ]))
}

fn legacy_dsh_home_script() -> String {
    let kind = HarnessKind::Dsh;
    format!(
        "if [ -z \"${{{data}:-}}\" ]; then echo 'Mjolnir requires {data} to keep dsh-acp sessions outside the workspace' >&2; exit 1; fi; DSH_ACP_DSH_HOME=\"${{{data}}}/{home}\"; export DSH_ACP_DSH_HOME; DSH_ACP_SYSTEM_PROMPT=; export DSH_ACP_SYSTEM_PROMPT; exec \"$@\"",
        data = kind.home_env(),
        home = DSH_HOME_DIRECTORY,
    )
}

/// Split `major.minor.patch` into numbers. Any further components are
/// ignored; a missing or non-numeric component (a prerelease such as
/// `0.9.0-rc.1` included) makes the version unparsable.
fn parse_dsh_acp_version(version: &str) -> Option<(u64, u64, u64)> {
    let mut parts = version.split('.');
    Some((
        parts.next()?.parse().ok()?,
        parts.next()?.parse().ok()?,
        parts.next()?.parse().ok()?,
    ))
}

/// The pinned release, the oldest a target's own `dsh-acp` may be: earlier
/// patch releases of the same minor carry defects the pin fixes (0.8.0 fails
/// every turn longer than 180 s).
fn dsh_acp_required_version() -> (u64, u64, u64) {
    parse_dsh_acp_version(DSH_ACP_VERSION).expect("DSH_ACP_VERSION is numeric major.minor.patch")
}

/// Whether `dsh-acp --version` output names a release at least as new as
/// [`DSH_ACP_VERSION`]. Unparsable output is unsupported.
pub fn dsh_acp_version_supported(version_output: &str) -> bool {
    version_output
        .strip_prefix("dsh-acp ")
        .and_then(|version| parse_dsh_acp_version(version.trim()))
        .is_some_and(|version| version >= dsh_acp_required_version())
}

fn dsh_acp_version_supported_script_for((major, minor, patch): (u64, u64, u64)) -> String {
    format!(
        "{{ reported=\"$(dsh-acp --version 2>/dev/null)\" || reported=; case \"$reported\" in 'dsh-acp '*.*.*) reported=\"${{reported#dsh-acp }}\" ;; *) reported= ;; esac; found_major=\"${{reported%%.*}}\"; rest=\"${{reported#*.}}\"; found_minor=\"${{rest%%.*}}\"; rest=\"${{rest#*.}}\"; found_patch=\"${{rest%%.*}}\"; case \"$found_major\" in ''|*[!0-9]*) found_major= ;; esac; case \"$found_minor\" in ''|*[!0-9]*) found_minor= ;; esac; case \"$found_patch\" in ''|*[!0-9]*) found_patch= ;; esac; [ -n \"$found_major\" ] && [ -n \"$found_minor\" ] && [ -n \"$found_patch\" ] && {{ [ \"$found_major\" -gt {major} ] || {{ [ \"$found_major\" -eq {major} ] && {{ [ \"$found_minor\" -gt {minor} ] || {{ [ \"$found_minor\" -eq {minor} ] && [ \"$found_patch\" -ge {patch} ]; }}; }}; }}; }}; }}",
    )
}

fn dsh_acp_launch_script_for_version(version: &str, include_baked: bool) -> Option<String> {
    let required @ (major, minor, patch) = parse_dsh_acp_version(version)?;
    if version != format!("{major}.{minor}.{patch}") {
        return None;
    }
    let node_check = node_version_check_script(DSH_ACP_MINIMUM_NODE_VERSION);
    let baked_check = if include_baked {
        let baked = Path::new(BAKED_HARNESS_ROOT)
            .join(MANAGED_HARNESSES_DIR)
            .join(HarnessKind::Dsh.id())
            .join(format!("dsh-acp-{version}"))
            .join("dsh-acp");
        let baked = crate::target_path::text(&baked);
        format!(
            "elif [ -x '{}' ] && command -v node >/dev/null 2>&1 && {node_check}; then set -- '{}'; ",
            baked, baked
        )
    } else {
        String::new()
    };
    Some(format!(
        concat!(
            "if command -v dsh-acp >/dev/null 2>&1 && command -v node >/dev/null 2>&1 && {node_check} && {version_supported}; then ",
            "set -- dsh-acp; ",
            "{baked_check}",
            "elif command -v node >/dev/null 2>&1 && {node_check} && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then ",
            "set -- npx -y {package}@{version}; ",
            "else echo 'Mjolnir requires dsh-acp {version} or newer with Node.js {node_minimum}+; install or upgrade dsh-acp, Node.js, npm, and npx in the target environment' >&2; exit 127; fi; ",
            "{script}"
        ),
        baked_check = baked_check,
        node_check = node_check,
        node_minimum = DSH_ACP_MINIMUM_NODE_VERSION,
        version_supported = dsh_acp_version_supported_script_for(required),
        package = DSH_ACP_PACKAGE,
        version = version,
        script = legacy_dsh_home_script(),
    ))
}

/// The shell launcher used by container targets when Mjolnir's worker has not
/// replaced it with a managed installation. Workers also use this value to
/// distinguish the built-in fallback from a custom launch command.
pub fn fallback_launch(
    harness: HarnessKind,
    policy: crate::config::ExecutionPolicy,
) -> (String, Vec<String>) {
    match harness {
        HarnessKind::Mcode => ("mcode".into(), vec!["acp".into()]),
        HarnessKind::Antigravity => {
            let flag = harness.launch_flag_for(policy).unwrap_or("");
            ("sh".into(), vec!["-c".into(), format!("if command -v agy >/dev/null 2>&1; then agy=agy; elif [ -x \"$HOME/.local/bin/agy\" ]; then agy=\"$HOME/.local/bin/agy\"; else echo 'Antigravity requires agy installed on this target (PATH or ~/.local/bin/agy)' >&2; exit 127; fi; exec \"$agy\" acp --gemini-dir \"$MJ_ANTIGRAVITY_HOME\" --disable-telemetry {flag}")])
        }
        HarnessKind::MuseNative => {
            let acp = harness.bridge_args(policy).join(" ");
            (
                "sh".into(),
                vec![
                    "-c".into(),
                    format!(
                        "if command -v muse >/dev/null 2>&1; then exec muse {acp}; elif [ -x \"$HOME/.local/bin/muse\" ]; then exec \"$HOME/.local/bin/muse\" {acp}; else echo 'Mjolnir needs Muse Code on PATH or a Mjolnir-managed installation' >&2; exit 127; fi"
                    ),
                ],
            )
        }
        HarnessKind::Codex | HarnessKind::Claude | HarnessKind::Muse => {
            let bridge = npm_bridge(harness).expect("npm harness has a bridge");
            (
                "sh".into(),
                vec!["-c".into(), bridge.bootstrap_script()],
            )
        }
        HarnessKind::Dsh => (
            "sh".into(),
            vec!["-c".into(), dsh_acp_launch_script_for_version(DSH_ACP_VERSION, true)
                .expect("DSH_ACP_VERSION is numeric major.minor.patch")],
        ),
        HarnessKind::Kimi => (
            "sh".into(),
            vec![
                "-c".into(),
                "if command -v kimi >/dev/null 2>&1; then exec kimi acp; elif [ -x \"$HOME/.kimi-code/bin/kimi\" ]; then exec \"$HOME/.kimi-code/bin/kimi\" acp; else echo 'Mjolnir needs compatible Kimi Code on PATH or a Mjolnir-managed installation' >&2; exit 127; fi".into(),
            ],
        ),
        HarnessKind::Grok => {
            let acp = harness.bridge_args(policy).join(" ");
            (
                "sh".into(),
                vec![
                    "-c".into(),
                    format!(
                        "if command -v grok >/dev/null 2>&1; then exec grok {acp}; elif [ -x \"$GROK_HOME/bin/grok\" ]; then exec \"$GROK_HOME/bin/grok\" {acp}; elif [ -x \"$HOME/.grok/bin/grok\" ]; then exec \"$HOME/.grok/bin/grok\" {acp}; else echo 'Mjolnir needs compatible Grok Build on PATH or a Mjolnir-managed installation' >&2; exit 127; fi"
                    ),
                ],
            )
        }
        HarnessKind::OpenCode => (
            "sh".into(),
            vec![
                "-c".into(),
                format!(
                    "if command -v opencode >/dev/null 2>&1; then opencode=opencode; elif [ -x \"$HOME/.opencode/bin/opencode\" ]; then opencode=\"$HOME/.opencode/bin/opencode\"; else echo 'Mjolnir needs compatible OpenCode on PATH or a Mjolnir-managed installation' >&2; exit 127; fi; {}",
                    opencode_acp_script()
                ),
            ],
        ),

    }
}

/// The command that starts `harness`'s ACP server on a Windows host, which has
/// no `sh`: the harness's own executable, found on `PATH` (`Ambient`), with the
/// arguments it takes everywhere.
///
/// Every harness is named, so a new one has to be decided here. A harness whose
/// POSIX launcher does more than start the server is refused: it would start
/// without that setup.
pub fn windows_ambient_launch(
    harness: HarnessKind,
    policy: crate::config::ExecutionPolicy,
) -> anyhow::Result<(String, Vec<String>)> {
    let args = || {
        harness
            .bridge_args(policy)
            .into_iter()
            .map(str::to_owned)
            .collect::<Vec<_>>()
    };
    match harness {
        HarnessKind::Codex | HarnessKind::Claude | HarnessKind::Muse => {
            let bridge = npm_bridge(harness).expect("npm harness has a bridge");
            Ok((bridge.command.to_owned(), Vec::new()))
        }
        HarnessKind::Kimi => Ok(("kimi".into(), args())),
        HarnessKind::Grok => Ok(("grok".into(), args())),
        HarnessKind::MuseNative => Ok(("muse".into(), args())),
        HarnessKind::Mcode => Ok(("mcode".into(), args())),
        // OpenCode 2 needs `opencode auth import --standalone` before `opencode acp`.
        HarnessKind::OpenCode => anyhow::bail!(
            "OpenCode sessions are not yet supported on Windows targets: its launcher imports the login before it starts"
        ),
        // agy takes `--gemini-dir` as an absolute path, which a staged home is not.
        HarnessKind::Antigravity => anyhow::bail!(
            "Antigravity sessions are not yet supported on Windows targets: its launcher needs an absolute home directory"
        ),
        // dsh-acp's launcher sets its home, system prompt and version check.
        HarnessKind::Dsh => anyhow::bail!(
            "DSH sessions are not yet supported on Windows targets: its launcher prepares its home and checks its version"
        ),
    }
}

/// Whether a persisted launch description is the one Mjolnir generated for
/// this harness, rather than a command supplied by a caller.
pub fn is_fallback_launch(
    harness: HarnessKind,
    policy: crate::config::ExecutionPolicy,
    command: &Path,
    args: &[String],
) -> bool {
    let (expected_command, expected_args) = fallback_launch(harness, policy);
    (command == Path::new(&expected_command) && args == expected_args)
        || (harness == HarnessKind::Dsh && is_dsh_fallback_launch(command, args))
}

/// Recognize generated DSH launch scripts from current and prior pin releases
/// so upgraded workers replace saved launch descriptions with the new pin
/// while leaving custom shell wrappers untouched.
fn is_dsh_fallback_launch(command: &Path, args: &[String]) -> bool {
    if command != Path::new("sh") || args.len() != 2 || args[0] != "-c" {
        return false;
    }
    let marker = format!("set -- npx -y {DSH_ACP_PACKAGE}@");
    let Some((_, rest)) = args[1].split_once(&marker) else {
        return false;
    };
    let Some((version, _)) = rest.split_once(';') else {
        return false;
    };
    const V2_76: &str = "if command -v dsh-acp >/dev/null 2>&1 && command -v node >/dev/null 2>&1 && node -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1)' && { reported=\"$(dsh-acp --version 2>/dev/null)\" || reported=; case \"$reported\" in 'dsh-acp '*) reported=\"${reported#dsh-acp }\" ;; *) reported= ;; esac; major=\"${reported%%.*}\"; rest=\"${reported#*.}\"; minor=\"${rest%%.*}\"; case \"$major\" in ''|*[!0-9]*) major= ;; esac; case \"$minor\" in ''|*[!0-9]*) minor= ;; esac; [ -n \"$major\" ] && [ -n \"$minor\" ] && { [ \"$major\" -gt 0 ] || { [ \"$major\" -eq 0 ] && [ \"$minor\" -ge 8 ]; }; }; }; then set -- dsh-acp; elif [ -x '/opt/mj-harnesses/harnesses/dsh/dsh-acp-0.8.0/dsh-acp' ] && command -v node >/dev/null 2>&1 && node -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1)'; then set -- '/opt/mj-harnesses/harnesses/dsh/dsh-acp-0.8.0/dsh-acp'; elif command -v node >/dev/null 2>&1 && node -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1)' && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then set -- npx -y @brokkai/dsh-acp@0.8.0; else echo 'Mjolnir requires dsh-acp 0.8.0 or newer with Node.js 24.9.0+; install or upgrade dsh-acp, Node.js, npm, and npx in the target environment' >&2; exit 127; fi; if [ -z \"${DSH_ACP_DATA_DIR:-}\" ]; then echo 'Mjolnir requires DSH_ACP_DATA_DIR to keep dsh-acp sessions outside the workspace' >&2; exit 1; fi; DSH_ACP_DSH_HOME=\"${DSH_ACP_DATA_DIR}/dsh-home\"; export DSH_ACP_DSH_HOME; DSH_ACP_SYSTEM_PROMPT=; export DSH_ACP_SYSTEM_PROMPT; exec \"$@\"";
    if let Some((0, minor @ 4..=8, patch)) = parse_dsh_acp_version(version)
        && (minor < 8 || patch == 0)
    {
        let baked = V2_76.replace("0.8.0", version).replace(
            "[ \"$minor\" -ge 8 ]",
            &format!("[ \"$minor\" -ge {minor} ]"),
        );
        if args[1] == baked {
            return true;
        }
        // Earlier pre-image releases used a nested PATH check and did not
        // yet require a Node version probe or an isolated DSH home.
        if minor <= 7 {
            let gate_start = baked.find("{ reported=\"").expect("legacy version gate");
            let gate_end = baked
                .find("; then set -- dsh-acp;")
                .expect("legacy gate end");
            let gate = &baked[gate_start..gate_end];
            let home = legacy_dsh_home_script();
            let old_home = home.replace(
                "DSH_ACP_DSH_HOME=\"${DSH_ACP_DATA_DIR}/dsh-home\"; export DSH_ACP_DSH_HOME; ",
                "",
            );
            for suffix in [home, old_home] {
                let expected = format!(
                    "if command -v dsh-acp >/dev/null 2>&1; then if {gate}; then set -- dsh-acp; elif command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then set -- npx -y {DSH_ACP_PACKAGE}@{version}; else echo 'Mjolnir requires dsh-acp {version} or newer to load AGENTS.md; upgrade it or install Node.js 22+, npm, and npx to use the pinned release' >&2; exit 127; fi; elif command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then set -- npx -y {DSH_ACP_PACKAGE}@{version}; else echo 'Mjolnir needs dsh-acp or Node.js, npm, and npx on PATH; install one in the target environment' >&2; exit 127; fi; {suffix}"
                );
                if args[1] == expected {
                    return true;
                }
            }
        }
        if let (Some(start), Some(end)) = (
            baked.find("elif [ -x '/opt/mj-harnesses/"),
            baked.find("elif command -v node"),
        ) {
            let mut pre_baked = baked.clone();
            pre_baked.replace_range(start..end, "");
            if args[1] == pre_baked {
                return true;
            }
        }
    }
    parse_dsh_acp_version(version).is_some_and(|version| version >= (0, 8, 1))
        && [true, false].into_iter().any(|include_baked| {
            dsh_acp_launch_script_for_version(version, include_baked)
                .is_some_and(|expected| args[1] == expected)
        })
}

/// The built-in npm launcher, selected on the worker before ACP startup.
#[derive(Clone, Copy)]
pub struct NpmBridge {
    pub command: &'static str,
    pub package: &'static str,
    pub version: &'static str,
}

pub const fn npm_bridge(kind: HarnessKind) -> Option<NpmBridge> {
    match kind {
        HarnessKind::Codex => Some(NpmBridge {
            command: "codex-acp",
            package: CODEX_ACP_PACKAGE,
            version: CODEX_ACP_VERSION,
        }),
        HarnessKind::Claude => Some(NpmBridge {
            command: "claude-agent-acp",
            package: "@agentclientprotocol/claude-agent-acp",
            version: CLAUDE_ACP_VERSION,
        }),
        HarnessKind::Dsh => Some(NpmBridge {
            command: "dsh-acp",
            package: DSH_ACP_PACKAGE,
            version: DSH_ACP_VERSION,
        }),
        // The npm package carries the adapter only; the native Muse server
        // keeps its own verified download.
        HarnessKind::Muse => Some(NpmBridge {
            command: "muse-acp",
            package: MUSE_ACP_PACKAGE,
            version: MUSE_ACP_VERSION,
        }),
        _ => None,
    }
}

/// Whether preparing this harness may need Node.js, npm, and npx.
///
/// Kimi, Grok, and OpenCode install and launch native executables.
/// Codex, Claude, Muse, and DSH install npm packages or adapters.
pub const fn harness_uses_node_runtime(kind: HarnessKind) -> bool {
    matches!(
        kind,
        HarnessKind::Codex
            | HarnessKind::Claude
            | HarnessKind::Muse
            | HarnessKind::Dsh
            | HarnessKind::Mcode
    )
}

impl NpmBridge {
    pub fn matches_launcher(&self, command: &std::path::Path, args: &[String]) -> bool {
        (command == std::path::Path::new(self.command) && args.is_empty())
            || self.is_legacy_launcher(command, args)
    }

    /// Keep launch descriptions usable by older workers, including reviewers on
    /// a busy worker that cannot upgrade yet. New workers resolve this before ACP.
    pub fn bootstrap_script(&self) -> String {
        self.script_for_version(self.version)
    }

    /// Recognize persisted launch descriptions from before worker-side selection.
    /// Match the entire generated script; arbitrary shell wrappers stay custom.
    pub fn is_legacy_launcher(&self, command: &std::path::Path, args: &[String]) -> bool {
        if command != std::path::Path::new("sh") || args.len() != 2 || args[0] != "-c" {
            return false;
        }
        let Some((_, version)) = args[1].rsplit_once(&format!("exec npx -y {}@", self.package))
        else {
            return false;
        };
        if version.is_empty()
            || !version
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || b".-+".contains(&byte))
        {
            return false;
        }
        args[1] == self.script_for_version(version)
    }

    fn script_for_version(&self, version: &str) -> String {
        let check = if self.package == CODEX_ACP_PACKAGE {
            format!(
                " && [ \"$(codex-acp --version 2>/dev/null)\" = \"{} {version}\" ]",
                self.package
            )
        } else {
            String::new()
        };
        let node_check = "if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1 || ! command -v npx >/dev/null 2>&1; then echo 'Mjolnir needs Node.js, npm, and npx on PATH; install Node in the target environment' >&2; exit 127; fi";
        format!(
            "if command -v {command} >/dev/null 2>&1{check}; then exec {command}; fi; {node_check}; exec npx -y {package}@{version}",
            command = self.command,
            package = self.package,
        )
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HarnessPin {
    /// Identity of the installed content, and the directory name under the
    /// harness cache. Change it whenever the installed bytes change, including
    /// a change to the harness asset `package.json`, or when receipts from
    /// earlier packaging no longer establish that an installation is usable.
    pub install_id: &'static str,
    pub display_version: &'static str,
    pub entrypoint: &'static str,
    pub cli_entrypoint: &'static str,
}

pub const fn pin(kind: HarnessKind) -> HarnessPin {
    match kind {
        HarnessKind::Mcode => HarnessPin {
            install_id: "mcode-0.8.2",
            display_version: "MiniMax Code 0.8.2",
            entrypoint: "node_modules/.bin/mcode",
            cli_entrypoint: "node_modules/.bin/mcode",
        },
        HarnessKind::Antigravity => HarnessPin {
            install_id: "antigravity-1.5.16",
            display_version: ANTIGRAVITY_VERSION,
            entrypoint: "bin/agy",
            cli_entrypoint: "bin/agy",
        },
        HarnessKind::Muse => HarnessPin {
            install_id: "muse-acp-0.28.0_muse-1.4.28-R10562.1",
            display_version: "muse-acp 0.28.0 + Muse Code 1.4.28-R10562.1",
            entrypoint: "bin/muse",
            cli_entrypoint: "bin/muse",
        },
        HarnessKind::MuseNative => HarnessPin {
            install_id: "muse-native-1.4.28-R10562.1",
            display_version: "Muse Code 1.4.28-R10562.1 (native ACP)",
            entrypoint: "bin/muse",
            cli_entrypoint: "bin/muse",
        },
        HarnessKind::Codex => HarnessPin {
            // pkg2: require a runnable CLI even when npm reports success.
            install_id: "brokkai-codex-acp-1.15.1_codex-0.170.0_pkg2",
            display_version: "@brokkai/codex-acp 1.15.1 + codex 0.170.0",
            entrypoint: "node_modules/.bin/codex-acp",
            cli_entrypoint: CODEX_CLI_ENTRYPOINT,
        },
        HarnessKind::Claude => HarnessPin {
            // pkg2 approved the native install script. pkg3 requires the
            // installed CLI to run before issuing a receipt.
            install_id: "claude-agent-acp-0.108.0_claude-2.1.326_pkg3",
            display_version: "claude-agent-acp 0.108.0 + Claude Code 2.1.326",
            entrypoint: "node_modules/.bin/claude-agent-acp",
            cli_entrypoint: "node_modules/.bin/claude",
        },
        HarnessKind::Kimi => HarnessPin {
            install_id: "kimi-2.6.3",
            display_version: "Kimi Code 2.6.3",
            entrypoint: "bin/kimi",
            cli_entrypoint: "bin/kimi",
        },
        HarnessKind::Grok => HarnessPin {
            install_id: "grok-1.0.89",
            display_version: "Grok 1.0.89",
            entrypoint: "bin/grok",
            cli_entrypoint: "bin/grok",
        },
        HarnessKind::OpenCode => HarnessPin {
            install_id: "opencode-2.2.7",
            display_version: "OpenCode 2.2.7",
            entrypoint: "opencode",
            cli_entrypoint: "opencode",
        },
        HarnessKind::Dsh => HarnessPin {
            install_id: "dsh-acp-0.8.2_pkg2",
            display_version: "dsh-acp 0.8.2",
            entrypoint: "node_modules/.bin/dsh-acp",
            cli_entrypoint: "node_modules/.bin/dsh-acp",
        },
    }
}
/// Legacy receipt shapes retained to decode journals and events from shipped releases.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RuntimeProvenance {
    ManagedInstallation,
    TargetInstallation,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuntimeComponent {
    pub name: String,
    pub version: Option<String>,
    pub sha256: Option<String>,
}

/// Historical runtime identity; new workers no longer inspect installations.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuntimeIdentity {
    pub id: Option<String>,
    pub harness: HarnessKind,
    pub platform: String,
    pub provenance: RuntimeProvenance,
    pub components: Vec<RuntimeComponent>,
    pub unavailable_reason: Option<String>,
}

/// One immutable initialization, identified by its position in the worker journal.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuntimeReceipt {
    #[serde(flatten)]
    pub identity: RuntimeIdentity,
    pub event_ordinal: u64,
    pub observed_at_ms: i64,
}

#[cfg(test)]
mod tests {
    use super::*;

    // A Windows host has no `sh`: every harness either launches its own
    // executable with the arguments it takes everywhere, or is refused by name.
    #[test]
    fn every_harness_has_a_shell_free_windows_launch_or_a_clear_refusal() {
        use crate::config::ExecutionPolicy::{ConfiguredApprovals, Unconstrained};
        let mut refused = Vec::new();
        for harness in HarnessKind::ALL {
            for policy in [ConfiguredApprovals, Unconstrained] {
                match windows_ambient_launch(harness, policy) {
                    Ok((command, args)) => {
                        assert_ne!(command, "sh", "{harness:?}");
                        let expected: Vec<String> = if let Some(bridge) = npm_bridge(harness) {
                            assert_eq!(command, bridge.command);
                            Vec::new()
                        } else {
                            harness
                                .bridge_args(policy)
                                .into_iter()
                                .map(str::to_owned)
                                .collect()
                        };
                        assert_eq!(args, expected, "{harness:?}");
                    }
                    Err(error) => {
                        assert!(
                            error.to_string().contains("not yet supported on Windows"),
                            "{harness:?}: {error}"
                        );
                        refused.push(harness);
                    }
                }
            }
        }
        refused.dedup();
        assert_eq!(
            refused,
            [
                HarnessKind::OpenCode,
                HarnessKind::Dsh,
                HarnessKind::Antigravity
            ]
        );
    }

    #[test]
    fn native_muse_fallback_runs_the_muse_acp_subcommand() {
        for (policy, flag) in [
            (crate::config::ExecutionPolicy::ConfiguredApprovals, ""),
            (
                crate::config::ExecutionPolicy::Unconstrained,
                " --disable-sandbox",
            ),
        ] {
            let (command, args) = fallback_launch(HarnessKind::MuseNative, policy);
            assert_eq!(command, "sh");
            let script = &args[1];
            assert!(
                script.contains(&format!("exec muse acp --trust-workspace{flag};")),
                "{script}"
            );
            assert!(is_fallback_launch(
                HarnessKind::MuseNative,
                policy,
                Path::new(&command),
                &args
            ));
            assert!(!is_fallback_launch(
                HarnessKind::MuseNative,
                policy,
                Path::new("muse"),
                &["acp".into()]
            ));
        }
    }

    #[test]
    fn dsh_fallback_recognizes_previous_generated_scripts() {
        for version in ["0.8.1", "0.8.2", "0.9.0", "1.0.0"] {
            for baked in [false, true] {
                let script = dsh_acp_launch_script_for_version(version, baked).unwrap();
                assert!(is_dsh_fallback_launch(
                    Path::new("sh"),
                    &["-c".into(), script]
                ));
            }
        }
        assert!(!is_dsh_fallback_launch(
            Path::new("sh"),
            &["-c".into(), "exec custom-dsh".into()]
        ));
    }

    #[test]
    fn dsh_fallback_is_compatible_with_previous_workers() {
        let policy = crate::config::ExecutionPolicy::ConfiguredApprovals;
        let (command, args) = fallback_launch(HarnessKind::Dsh, policy);
        // Generated by dsh_acp_launch_script() at 34676cee7.
        let shipped = include_str!("../tests/fixtures/dsh_acp_0_8_2_launch.sh");
        assert_eq!(DSH_ACP_VERSION, "0.8.2");
        assert_eq!(command, "sh");
        assert_eq!(args, ["-c".to_owned(), shipped.to_owned()]);
        assert!(is_fallback_launch(
            HarnessKind::Dsh,
            policy,
            Path::new(&command),
            &args
        ));
    }

    #[test]
    fn dsh_fallback_recognizes_shipped_0_7_0_script() {
        let policy = crate::config::ExecutionPolicy::ConfiguredApprovals;
        // Generated by dsh_acp_launch_script() at 1a0c672ec.
        let saved = include_str!("../tests/fixtures/dsh_acp_0_7_0_launch.sh");
        assert!(is_fallback_launch(
            HarnessKind::Dsh,
            policy,
            Path::new("sh"),
            &["-c".into(), saved.into()]
        ));
        assert!(!is_fallback_launch(
            HarnessKind::Dsh,
            policy,
            Path::new("sh"),
            &["-c".into(), format!("{saved}; exec custom")]
        ));
    }

    #[test]
    fn managed_cache_root_prefers_xdg_and_falls_back_when_it_is_empty() {
        // `temp_dir` is absolute on every target; a hardcoded Unix-style
        // `/custom-cache` is relative on Windows and trips the absolute-path
        // guard the function promises on all platforms.
        let xdg = std::env::temp_dir().join("mj-xdg-cache");
        let home = std::env::temp_dir().join("mj-home");
        let xdg_root = managed_harness_cache_root(Some(xdg.as_os_str()), Some(home.as_os_str()))
            .expect("absolute XDG cache root");
        assert_eq!(
            xdg_root,
            xdg.join(MANAGED_RUNTIMES_DIR).join(MANAGED_HARNESSES_DIR)
        );

        let home_root = managed_harness_cache_root(Some(OsStr::new("")), Some(home.as_os_str()))
            .expect("HOME fallback");
        assert_eq!(
            home_root,
            home.join(".cache")
                .join(MANAGED_RUNTIMES_DIR)
                .join(MANAGED_HARNESSES_DIR)
        );
        let node_root = managed_node_cache_root(Some(xdg.as_os_str()), Some(home.as_os_str()))
            .expect("managed Node cache root");
        assert_eq!(
            node_root,
            xdg.join(MANAGED_RUNTIMES_DIR).join(MANAGED_NODE_DIR)
        );

        assert!(
            managed_harness_cache_root(Some(OsStr::new("relative-cache")), Some(home.as_os_str()))
                .is_err(),
            "a relative XDG cache root stays rejected on every target"
        );
    }

    #[test]
    fn managed_manifest_rejects_a_different_install_id() {
        let temp = tempfile::tempdir().expect("tempdir");
        let install = managed_harness_install_dir(temp.path(), HarnessKind::Codex);
        std::fs::create_dir_all(&install).expect("create install");
        assert!(
            !managed_harness_manifest_matches(
                &install,
                HarnessKind::Codex,
                pin(HarnessKind::Codex).install_id
            )
            .expect("missing manifest")
        );

        let manifest = ManagedHarnessManifest::for_harness(HarnessKind::Codex);
        std::fs::write(
            install.join(MANIFEST_FILE),
            serde_json::to_vec(&manifest).expect("serialize manifest"),
        )
        .expect("write manifest");
        assert!(
            managed_harness_manifest_matches(
                &install,
                HarnessKind::Codex,
                pin(HarnessKind::Codex).install_id
            )
            .expect("matching manifest")
        );
        assert!(
            !managed_harness_manifest_matches(&install, HarnessKind::Codex, "other-install")
                .expect("different install id")
        );
    }
}
