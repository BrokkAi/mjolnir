//! Harness identity, credentials layout and execution policy.

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, anyhow, bail};
use serde::{Deserialize, Serialize};

use super::{Environment, default_true, is_false, is_true, validate_id};
use crate::codex_provider::{
    BuiltInCodexProvider, CodexProvider, CodexProviderDefinition, CodexProviderKind,
};

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum HarnessKind {
    Codex,
    Claude,
    Kimi,
    Grok,
    Muse,
    /// Muse Code through its own `muse acp` subcommand, instead of the
    /// external `muse-acp` bridge.
    MuseNative,
    OpenCode,
    Dsh,
    Antigravity,
    Mcode,
}

/// The independent subscription pools returned by Antigravity's `/usage`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AntigravityQuotaPool {
    Gemini,
    Claude,
    /// Gemini 4 Argon's weekly allowance. Pro plans report it as its own
    /// group, and an Argon turn draws on it alone; agy says Ultra plans count
    /// Argon in the Gemini pool instead.
    Argon,
}

impl AntigravityQuotaPool {
    pub const ALL: [Self; 3] = [Self::Gemini, Self::Claude, Self::Argon];
    pub const fn label(self) -> &'static str {
        match self {
            Self::Gemini => "Ge",
            Self::Claude => "Cl",
            Self::Argon => "Ar",
        }
    }
    /// The pool's name where there is room for one, as on a quota bar.
    pub const fn name(self) -> &'static str {
        match self {
            Self::Gemini => "Gemini",
            Self::Claude => "Claude & GPT",
            Self::Argon => "Argon",
        }
    }
    /// The start of this pool's bucket ids. Argon's (`gemini-argon-`) also
    /// starts with Gemini's, so a bucket belongs to the longest match.
    pub const fn bucket_prefix(self) -> &'static str {
        match self {
            Self::Gemini => "gemini-",
            Self::Claude => "3p-",
            Self::Argon => "gemini-argon-",
        }
    }
    /// The pool's own scope, which also names it in a profile's settings.
    pub const fn model_scope(self) -> &'static str {
        match self {
            Self::Gemini => "gemini",
            Self::Claude => "claude,gpt",
            // Orchestrator (Argon) is `gemini-pro-orchestrator-g1-pro`. Its
            // turns draw on the Argon bucket, and it hands implementation to
            // Gemini 4 Hydrogen, so Gemini's scope keeps it as well.
            Self::Argon => "argon,g1-pro",
        }
    }
    /// The scope a reading of this pool carries. When the account reports a
    /// separate Argon pool, Gemini 4 Argon draws only on that pool, so
    /// Gemini's allowance leaves it out.
    pub const fn reported_scope(self, separate_argon: bool) -> &'static str {
        match self {
            Self::Gemini if separate_argon => "gemini,!argon",
            _ => self.model_scope(),
        }
    }
    /// The pool whose reading carries `scope`.
    pub fn of_scope(scope: &str) -> Option<Self> {
        Self::ALL
            .into_iter()
            .find(|pool| scope == pool.reported_scope(false) || scope == pool.reported_scope(true))
    }
}

/// True when `model` contains one of the comma-separated scope fragments and
/// none of the fragments written with a leading `!`.
pub fn model_matches_scope(model: &str, scope: &str) -> bool {
    let model = model.to_ascii_lowercase();
    let contains = |fragment: &str| model.contains(&fragment.to_ascii_lowercase());
    let fragments = scope
        .split(',')
        .map(str::trim)
        .filter(|fragment| !fragment.is_empty());
    let mut included = false;
    for fragment in fragments {
        match fragment.strip_prefix('!') {
            Some(excluded) if !excluded.is_empty() && contains(excluded) => return false,
            Some(_) => {}
            None => included |= contains(fragment),
        }
    }
    included
}

/// The models Mjolnir offers from a profile: its `models` allow-list (empty
/// offers everything) minus models in scopes the profile turned off. Built by
/// [`HarnessProfile::model_offer`].
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ModelOffer {
    pub models: Vec<String>,
    pub excluded_scopes: Vec<String>,
}

impl ModelOffer {
    /// Whether this offer leaves every advertised model in place.
    pub fn is_unrestricted(&self) -> bool {
        self.models.is_empty() && self.excluded_scopes.is_empty()
    }

    /// Whether `model` is offered, before the current-model exemption.
    pub fn allows(&self, model: &str) -> bool {
        (self.models.is_empty() || self.models.iter().any(|listed| listed == model))
            && !self.excludes(model)
    }

    /// Whether `model` is in a scope the profile turned off. Only the
    /// current-model exemption in [`crate::worker_launch::ProfileConfig::restricted_to`]
    /// still offers such a model: a session already on it, or a harness whose
    /// own default is in the scope, keeps it until someone switches.
    pub fn excludes(&self, model: &str) -> bool {
        self.excluded_scopes
            .iter()
            .any(|scope| model_matches_scope(model, scope))
    }

    /// Why a profile named `profile` refuses `model`, naming the setting.
    pub fn refusal(&self, profile: &str, model: &str) -> String {
        if self.excludes(model) {
            format!(
                "model {model:?} uses profile {profile:?}'s third-party quota pool, which \
                 `third_party_models = false` turns off"
            )
        } else {
            format!("model {model:?} is hidden by profile {profile:?}'s models setting")
        }
    }
}

/// The operating system of the machine a harness's own CLI runs on, as far as
/// where that harness keeps its login is concerned. See
/// [`HarnessKind::keeps_login_in_home`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HarnessHost {
    MacOs,
    Other,
}

impl HarnessHost {
    /// The machine this process runs on.
    pub const fn current() -> Self {
        if cfg!(target_os = "macos") {
            Self::MacOs
        } else {
            Self::Other
        }
    }
}

/// Where a profile's login lives on the machine that runs its harness's CLI.
/// See [`HarnessKind::login_store`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum HarnessLoginStore {
    /// The login is the file at `marker`.
    File { marker: PathBuf },
    /// The login is the macOS Keychain item [`CLAUDE_KEYCHAIN_SERVICE`], which
    /// every Claude profile there shares because its commands run with
    /// `CLAUDE_CONFIG_DIR` unset, and nothing else: a `.credentials.json` on a
    /// Mac (a profile home's, left by earlier releases, or Claude Code's own
    /// plaintext fallback when its Keychain write fails) is not a login.
    /// Claude Code takes its refresh locks under `~/.claude`; see
    /// [`HarnessLoginStore::lock_marker`].
    MacKeychain,
}

/// The Keychain item Claude Code stores its login in when `CLAUDE_CONFIG_DIR`
/// is unset (CC 2.1.321: a set variable adds `-<sha256(dir)[:8]>`).
pub const CLAUDE_KEYCHAIN_SERVICE: &str = "Claude Code-credentials";

/// The Keychain account Claude Code uses when `$USER` is missing or holds
/// characters outside `[a-zA-Z0-9._-]`.
const CLAUDE_KEYCHAIN_FALLBACK_ACCOUNT: &str = "claude-code-user";

/// The account of Claude Code's Keychain item, by Claude Code's own rule
/// (2.1.321): `$USER` when it is non-empty and made only of
/// `[a-zA-Z0-9._-]`, otherwise a fixed name. Reading and writing with the
/// same account addresses the item Claude Code uses instead of adding a
/// second one.
pub fn claude_keychain_account(user: Option<&str>) -> String {
    match user {
        Some(user)
            if !user.is_empty()
                && user.bytes().all(|byte| {
                    byte.is_ascii_alphanumeric() || matches!(byte, b'.' | b'_' | b'-')
                }) =>
        {
            user.to_owned()
        }
        _ => CLAUDE_KEYCHAIN_FALLBACK_ACCOUNT.to_owned(),
    }
}

impl HarnessLoginStore {
    /// The credential file whose directory carries the locks every writer of
    /// this login takes. For a file that is the file itself. For the Keychain
    /// it is `~/.claude/.credentials.json`: Claude Code derives its lock
    /// directories from its config directory, which is `~/.claude` while the
    /// variable is unset, so Mjolnir's renewals serialize with Claude Code's
    /// own.
    pub fn lock_marker(&self) -> anyhow::Result<PathBuf> {
        match self {
            Self::File { marker } => Ok(marker.clone()),
            Self::MacKeychain => {
                let home = crate::path_input::user_home()
                    .context("the user's home directory is unknown")?;
                Ok(harness_authentication_marker(
                    HarnessKind::Claude,
                    &home.join(HarnessKind::Claude.default_home_leaf()),
                ))
            }
        }
    }
}

/// The target-level execution policy Hel applies independently of the selected
/// harness. Raw targets may preserve configured approvals; isolated targets
/// force full access because their boundary contains the blast radius.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ExecutionPolicy {
    /// Preserve the harness and profile's configured approval behavior.
    ConfiguredApprovals,
    /// Run without sandboxing. Most harnesses also skip approval checks,
    /// Muse included.
    Unconstrained,
}

/// Approval behavior of a target that runs the harness directly on a machine:
/// chosen for a named SSH machine, always `Guardian` on localhost.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum PermissionMode {
    /// Preserve the selected harness profile's approval behavior.
    Guardian,
    /// Run without sandboxing. Most harnesses also skip approval checks,
    /// Muse included.
    Yolo,
}

impl PermissionMode {
    pub const fn execution_policy(self) -> ExecutionPolicy {
        match self {
            Self::Guardian => ExecutionPolicy::ConfiguredApprovals,
            Self::Yolo => ExecutionPolicy::Unconstrained,
        }
    }
}

/// The Claude Code permission mode a Claude profile's sessions run in on
/// targets that keep configured approvals (localhost, guardian SSH).
/// Unconstrained targets always run Claude in bypassPermissions.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum ClaudePermissionMode {
    /// Claude Code's own classifier approves or denies each action.
    #[default]
    Auto,
    /// File edits run without asking; other actions ask.
    AcceptEdits,
    /// Every action that needs permission asks.
    Manual,
}

impl ClaudePermissionMode {
    /// The claude-agent-acp mode id that realizes this choice.
    pub const fn acp_mode(self) -> &'static str {
        match self {
            Self::Auto => "auto",
            Self::AcceptEdits => "acceptEdits",
            Self::Manual => "default",
        }
    }

    pub fn is_auto(&self) -> bool {
        *self == Self::Auto
    }
}

/// A profile's own choices about how its harness realizes an execution
/// policy. The controller reads them from the profile and the worker from its
/// launch config, and both resolve the enforcement through
/// [`HarnessKind::resolve_execution_enforcement`] and the reviewer through
/// [`HarnessKind::mjolnir_guardian_reviews`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ApprovalChoices {
    /// See [`HarnessProfile::claude_permission_mode`].
    pub claude_permission_mode: ClaudePermissionMode,
    /// See [`HarnessProfile::mjolnir_guardian`].
    pub mjolnir_guardian: bool,
}

impl Default for ApprovalChoices {
    fn default() -> Self {
        Self {
            claude_permission_mode: ClaudePermissionMode::default(),
            mjolnir_guardian: true,
        }
    }
}

impl ExecutionPolicy {
    pub const fn is_unconstrained(self) -> bool {
        matches!(self, Self::Unconstrained)
    }
}

/// Harness-specific controls that collectively realize a target-level
/// execution policy. A harness may need more than one launch-time mechanism
/// in addition to an ACP mode.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ExecutionEnforcement {
    label: &'static str,
    acp_mode: Option<&'static str>,
    /// The config option that carries `acp_mode` when the harness keeps it
    /// apart from its Mode selector.
    acp_mode_selector: Option<&'static str>,
    /// A further ACP config option and value the policy requires.
    acp_setting: Option<(&'static str, &'static str)>,
    launch_flag: Option<&'static str>,
    launch_environment: Option<(&'static str, &'static str)>,
    /// A word the policy requires present in, or absent from, a
    /// whitespace-separated argv held in an env var.
    launch_argument: Option<LaunchArgument>,
    /// Value for the ACP `session/new` `_meta.sandbox.enabled` field.
    session_sandbox: Option<bool>,
    /// A value written into a staged profile file before upload.
    staged_setting: Option<StagedSetting>,
}

/// One word of the argv a harness reads from an environment variable. Each
/// policy states whether the word is present, so a map that an earlier policy
/// or the user's own configuration left with it converges to this policy.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LaunchArgument {
    pub variable: &'static str,
    pub word: &'static str,
    pub present: bool,
}

/// Where Mjolnir records its approval of the GitHub CLI (`gh`) for one
/// harness. An agent's issue, pull-request and review work is ordinary session
/// work, so every launch trusts `gh` in the harness's own configuration rather
/// than interrupting the person once per invocation.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GhApproval {
    /// A file the worker edits inside the session's staged profile. The
    /// profile staging allowlist must carry the file (or its parent
    /// directory) from the profile home, so a harness that names a new file
    /// here also adds it there.
    StagedFile(&'static str),
    /// A file the launch writes into the session home itself, because what it
    /// grants depends on the servers and commands that launch offers.
    LaunchFile(&'static str),
    /// The session-open request's own options. Claude Code accepts
    /// `Bash(gh:*)` in `allowedTools` on every new, load and resume request,
    /// so the grant is scoped to the session and no file is edited — including
    /// a home Mjolnir does not own.
    SessionOptions,
    /// A configuration document the launch supplies in this environment
    /// variable, for a harness whose last-read document must carry the rule.
    /// OpenCode takes the last matching permission rule across its documents,
    /// so a rule in the staged file alone is shadowed by a project or profile
    /// document that follows it.
    SessionConfigDocument(&'static str),
    /// The adapter that serves the harness reads this variable from its
    /// environment; the harness itself has no settings key for a command.
    AdapterEnvironment(&'static str),
    /// The harness asks for approval over ACP and reads no configuration of
    /// its own; the worker answers the request.
    AcpRequest,
}

/// A setting the controller writes into a staged harness profile because the
/// harness reads it from disk and no launch-time channel can carry it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StagedSetting {
    /// File inside the staged profile, for example `settings.json`.
    pub file: &'static str,
    /// Object keys walked from the document root to the value's key.
    pub path: &'static [&'static str],
    pub value: &'static str,
    /// Key inserted when absent on the root and on every object created or
    /// traversed along `path`. Muse requires `schema_version: 1` on both.
    pub object_version: Option<(&'static str, u64)>,
}

impl StagedSetting {
    /// Write this setting into a staged document's root object, creating the
    /// objects along `path` and stamping `object_version` where it is missing.
    pub fn apply(&self, root: &mut serde_json::Map<String, serde_json::Value>) -> Result<()> {
        let (key, parents) = self
            .path
            .split_last()
            .context("staged setting path must name a key")?;
        let mut object = root;
        for parent in parents {
            self.stamp_version(object);
            object = object
                .entry(*parent)
                .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
                .as_object_mut()
                .with_context(|| format!("{parent} must be a JSON object"))?;
        }
        self.stamp_version(object);
        object.insert((*key).to_owned(), serde_json::Value::from(self.value));
        Ok(())
    }

    fn stamp_version(&self, object: &mut serde_json::Map<String, serde_json::Value>) {
        if let Some((key, version)) = self.object_version {
            object
                .entry(key)
                .or_insert_with(|| serde_json::Value::from(version));
        }
    }
}

impl ExecutionEnforcement {
    /// ACP selectors reserved for the target's execution policy: the selector
    /// the policy mode lives on, and the policy setting. The mode selector is
    /// the policy's named one when the bridge has it, else its Mode selector
    /// (Muse images before muse-acp 0.10 carry approvals on `mode`). It stays
    /// owned when the bridge does not offer the policy's mode right now, such
    /// as Auto on a model without it, so no other mode can be chosen then.
    pub fn owned_config_keys(
        self,
        options: &[agent_client_protocol::v1::schema::SessionConfigOption],
    ) -> Vec<String> {
        // `mode` resolves the way a SetConfig for it does: the option with
        // that id, else the Mode-category one.
        let mode = self.acp_mode.and_then(|_| {
            self.acp_mode_selector
                .and_then(|selector| {
                    options
                        .iter()
                        .find(|option| option.id.to_string() == selector)
                })
                .or_else(|| crate::acp::find_session_config_option(options, "mode"))
                .map(|option| option.id.to_string())
        });
        mode.into_iter()
            .chain(self.acp_setting.map(|(key, _)| key.to_owned()))
            .collect()
    }

    /// Name reported to the UI for the mode this session runs in.
    pub const fn label(self) -> &'static str {
        self.label
    }

    /// The ACP mode to select after the session opens, when there is one.
    pub const fn acp_mode(self) -> Option<&'static str> {
        self.acp_mode
    }

    /// The config option to select `acp_mode` on, when the bridge offers it.
    /// Without it, the mode goes to the bridge's Mode selector.
    pub const fn acp_mode_selector(self) -> Option<&'static str> {
        self.acp_mode_selector
    }

    /// A further config option and value to select after the mode, when the
    /// policy needs one.
    pub const fn acp_setting(self) -> Option<(&'static str, &'static str)> {
        self.acp_setting
    }

    /// The launch flag to add to the bridge command line, when there is one.
    pub const fn launch_flag(self) -> Option<&'static str> {
        self.launch_flag
    }

    pub const fn launch_environment(self) -> Option<(&'static str, &'static str)> {
        self.launch_environment
    }

    /// An argv word the policy adds to, or removes from, the environment
    /// variable that carries the harness's own command line.
    pub const fn launch_argument(self) -> Option<LaunchArgument> {
        self.launch_argument
    }

    /// What the ACP `session/new` request asks for the harness's own sandbox.
    pub const fn session_sandbox(self) -> Option<bool> {
        self.session_sandbox
    }

    /// A setting the controller writes into the staged profile before upload.
    pub const fn staged_setting(self) -> Option<StagedSetting> {
        self.staged_setting
    }
}

/// An XDG base directory variable's value, when it names an absolute path.
/// XDG requires a relative value to be ignored.
fn absolute_environment_path(name: &str) -> Option<PathBuf> {
    std::env::var_os(name)
        .map(PathBuf::from)
        .filter(|path| path.is_absolute())
}

/// The file inside a harness home that proves the harness is logged in.
///
/// Setup, quota checks, credential sync, and the target-side worker all read
/// the same path, so it is decided here beside [`HarnessKind`] rather than in
/// any one of them.
pub fn harness_authentication_marker(kind: HarnessKind, home: &Path) -> PathBuf {
    home.join(kind.credential_file_name())
}

impl HarnessKind {
    /// Point this harness at `home` through its home variable. Muse and
    /// OpenCode resolve their configuration from `$XDG_CONFIG_HOME/<name>`, so
    /// both are given the parent of their home, with session data under
    /// `.data` beside it.
    ///
    /// Every session and every configuration probe runs from a home Mjolnir
    /// staged for it, on every target and every operating system, so this
    /// always sets the variable.
    pub fn configure_home_environment(
        self,
        home: &Path,
        environment: &mut BTreeMap<String, String>,
    ) {
        let config_root = if self.nested_home() {
            environment.insert(
                "XDG_DATA_HOME".into(),
                crate::target_path::text(&crate::target_path::join(home, Path::new(".data"))),
            );
            home.parent().unwrap_or(home)
        } else {
            home
        };
        environment.insert(
            self.home_env().into(),
            crate::target_path::text(config_root),
        );
        if self == Self::Dsh {
            environment.insert(
                "DSH_ACP_DSH_HOME".into(),
                crate::target_path::text(&crate::target_path::join(
                    home,
                    Path::new(crate::harness_runtime::DSH_HOME_DIRECTORY),
                )),
            );
            environment.insert("DSH_ACP_SYSTEM_PROMPT".into(), String::new());
        }
        if self == Self::Antigravity {
            // The managed pin owns updates, including during login/discovery.
            environment.insert("AGY_CLI_DISABLE_AUTO_UPDATE".into(), "true".into());
        }
        if self == Self::Kimi {
            // Kimi treats a session lock recorded under another hostname, or
            // under a live process with the recorded PID, as held forever.
            // A home survives container replacement (a new hostname) and a
            // killed turn leaves its lock behind, so the lock would refuse
            // every later prompt. One harness owns each staged home, so the
            // lock has no second writer to guard against.
            environment.insert("KIMI_CODE_SESSION_LOCK".into(), "0".into());
        }
    }

    /// Pin global instructions to a session-owned staged copy.
    pub fn configure_staged_home_environment(
        self,
        home: &Path,
        environment: &mut BTreeMap<String, String>,
    ) {
        self.configure_home_environment(home, environment);
        if self == Self::OpenCode {
            // OpenCode replaces its XDG global config root with this override.
            // Both variables must name the session-owned staged profile.
            environment.insert("OPENCODE_CONFIG_DIR".into(), crate::target_path::text(home));
        }
    }

    /// Point this harness's own CLI at a profile's configured home, for the
    /// commands that act on the person's own login rather than on a session:
    /// `mj login`, `claude setup-token`, and quota probes.
    ///
    /// `host` is the machine that runs the command. Where the login does not
    /// live in the home ([`HarnessKind::keeps_login_in_home`]), the variable is
    /// left unset, so the command finds the login and the settings the person
    /// signed in with. Setting it there could only move the command off those
    /// settings. The same holds for the person's own XDG home
    /// ([`HarnessKind::is_own_nested_home`]): the harness already resolves it
    /// with its data directory beside it, and the `<home>/.data` layout of a
    /// staged home would move the login out of the person's own data.
    pub fn configure_profile_home_environment(
        self,
        home: &Path,
        host: HarnessHost,
        environment: &mut BTreeMap<String, String>,
    ) {
        if self.keeps_login_in_home(host) && !self.is_own_nested_home(home) {
            self.configure_home_environment(home, environment);
        }
    }

    /// Whether `home` is the conventional home [`HarnessKind::default_home_leaf`]
    /// names beneath the user's home.
    pub fn is_default_home(self, home: &Path) -> bool {
        crate::path_input::user_home()
            .is_some_and(|user| home == user.join(self.default_home_leaf()))
    }

    /// The profile home Mjolnir creates during managed onboarding. Keeping it
    /// below the configuration directory identifies Mjolnir, rather than the
    /// harness's own installation, as the owner of the login and native data.
    pub fn managed_profile_home(self, profile_id: &str) -> PathBuf {
        self.managed_profile_home_in(super::ConfigLayout::current().root(), profile_id)
    }

    /// [`Self::managed_profile_home`] with an explicit configuration root for
    /// tests and callers that are already operating on another instance.
    pub fn managed_profile_home_in(self, config_root: &Path, profile_id: &str) -> PathBuf {
        super::ConfigLayout::at(config_root)
            .profiles_dir()
            .join(profile_id)
            .join(self.product_leaf())
    }

    /// Canonical user home for this harness with explicit environment inputs.
    pub fn canonical_home_in(
        self,
        user_home: Option<&Path>,
        xdg_config_home: Option<&Path>,
    ) -> Option<PathBuf> {
        if self.nested_home()
            && let Some(root) = xdg_config_home.filter(|p| p.is_absolute())
        {
            return Some(self.home_from_environment(root));
        }
        user_home.map(|home| home.join(self.default_home_leaf()))
    }

    /// Canonical user home for this harness on the current host.
    pub fn canonical_home(self) -> Option<PathBuf> {
        self.canonical_home_in(
            crate::path_input::user_home().as_deref(),
            absolute_environment_path("XDG_CONFIG_HOME").as_deref(),
        )
    }

    /// Whether `home` is the person's own home for a harness with an XDG home
    /// ([`HarnessKind::nested_home`]): `$XDG_CONFIG_HOME/<leaf>`, or
    /// `~/.config/<leaf>` when that variable is unset or relative, as XDG
    /// requires. The leaf is [`HarnessKind::product_leaf`].
    pub fn is_own_nested_home(self, home: &Path) -> bool {
        if !self.nested_home() {
            return false;
        }
        self.canonical_home().as_deref() == Some(home)
    }

    /// Where a harness with an XDG home ([`HarnessKind::nested_home`]) keeps
    /// its data for the home `home`. The person's own home pairs with the
    /// person's own data directory, `$XDG_DATA_HOME/<leaf>` or
    /// `~/.local/share/<leaf>`; any other home is one Mjolnir runs the harness
    /// against, with its data under `<home>/.data/<leaf>`
    /// ([`HarnessKind::configure_home_environment`]). `None` for a harness
    /// whose data lives in its home.
    pub fn nested_data_dir(self, home: &Path) -> Option<PathBuf> {
        if !self.nested_home() {
            return None;
        }
        let staged = || home.join(".data").join(self.product_leaf());
        if !self.is_own_nested_home(home) {
            return Some(staged());
        }
        Some(
            absolute_environment_path("XDG_DATA_HOME")
                .or_else(|| crate::path_input::user_home().map(|user| user.join(".local/share")))
                .map(|data| data.join(self.product_leaf()))
                .unwrap_or_else(staged),
        )
    }

    /// Whether this harness keeps its login inside its home on `host`, so that
    /// pointing [`HarnessKind::home_env`] at a home selects that home's login.
    ///
    /// Claude Code on macOS keeps the login in the Keychain. With
    /// `CLAUDE_CONFIG_DIR` unset the item is `Claude Code-credentials`, so
    /// every profile whose commands run that way shares one item; with the
    /// variable set it looks for an item named after a hash of the directory,
    /// which Mjolnir never creates. A Claude home there holds settings,
    /// history and MCP servers, but not the host's login. A session still runs
    /// from its own staged home there, with a copy of the login staged as a
    /// file; only the commands that act on the person's own home leave the
    /// variable unset ([`HarnessKind::configure_profile_home_environment`]).
    ///
    /// [`HarnessKind::login_store`] is the one place that turns this into a
    /// location; ask it, not this, where a login is.
    pub const fn keeps_login_in_home(self, host: HarnessHost) -> bool {
        !matches!((self, host), (Self::Claude, HarnessHost::MacOs))
    }

    /// Where the login of the profile with home `home` lives on `host`. This
    /// is the one owner of that fact: credential sync, the grant refresher,
    /// staging and the authentication check all ask it.
    pub fn login_store(self, host: HarnessHost, home: &Path) -> HarnessLoginStore {
        if self.keeps_login_in_home(host) {
            HarnessLoginStore::File {
                marker: harness_authentication_marker(self, home),
            }
        } else {
            HarnessLoginStore::MacKeychain
        }
    }

    /// Whether this harness's home is a named subdirectory of the directory
    /// its home variable points at. The XDG layout fixes the leaf name
    /// (`muse`, `opencode`), which is [`HarnessKind::product_leaf`].
    pub const fn nested_home(self) -> bool {
        matches!(self, Self::Muse | Self::MuseNative | Self::OpenCode)
    }

    pub fn home_from_environment(self, value: impl AsRef<Path>) -> PathBuf {
        if self.nested_home() {
            value.as_ref().join(self.product_leaf())
        } else {
            value.as_ref().to_path_buf()
        }
    }

    /// Extra CLI arguments required to point this harness's ACP or login
    /// command at `home`, in addition to [`Self::configure_home_environment`].
    pub fn home_cli_args(self, home: &Path) -> Vec<String> {
        match self {
            Self::Antigravity => vec!["--gemini-dir".into(), crate::target_path::text(home)],
            Self::Codex
            | Self::Claude
            | Self::Kimi
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Dsh
            | Self::Mcode => Vec::new(),
        }
    }

    /// Extra CLI arguments for `self` derived from `environment`, failing if a
    /// harness that requires a CLI home argument is missing its home variable.
    pub fn home_cli_args_from_environment(
        self,
        environment: &BTreeMap<String, String>,
    ) -> Result<Vec<String>> {
        let args = match environment.get(self.home_env()) {
            Some(value) => self.home_cli_args(&self.home_from_environment(value)),
            None => Vec::new(),
        };
        if self == Self::Antigravity && args.is_empty() {
            bail!("Antigravity staged home is missing");
        }
        Ok(args)
    }

    pub const ALL: [Self; 10] = [
        Self::Codex,
        Self::Claude,
        Self::Kimi,
        Self::Grok,
        Self::Muse,
        Self::MuseNative,
        Self::OpenCode,
        Self::Dsh,
        Self::Antigravity,
        Self::Mcode,
    ];

    /// Whether this kind drives the same Muse Code installation as
    /// [`Self::Muse`], through the `muse-acp` bridge or the native
    /// `muse acp` subcommand. Home layout, login, quota, native sessions and
    /// import formats are shared; only the ACP transport differs.
    pub const fn is_muse(self) -> bool {
        matches!(self, Self::Muse | Self::MuseNative)
    }

    /// Whether setup's automatic detection may add a profile for this kind.
    ///
    /// The native Muse adapter shares Muse Code's executable and home with the
    /// bridge adapter, so detecting it too would add a second profile for one
    /// installation on every Muse machine. A native profile is configured
    /// explicitly with `kind = "muse-native"`.
    pub const fn discovered_by_setup(self) -> bool {
        !matches!(self, Self::MuseNative)
    }

    /// The directory name this kind uses under an XDG config or data base.
    /// Both Muse adapters drive the same `muse` installation, so they share
    /// one leaf even though their kind ids differ.
    pub const fn product_leaf(self) -> &'static str {
        match self {
            Self::MuseNative => "muse",
            _ => self.id(),
        }
    }

    /// Environment variable used to isolate this harness's configuration.
    pub const fn home_env(self) -> &'static str {
        match self {
            Self::Codex => "CODEX_HOME",
            Self::Claude => "CLAUDE_CONFIG_DIR",
            Self::Kimi => "KIMI_CODE_HOME",
            Self::Grok => "GROK_HOME",
            Self::Muse | Self::MuseNative => "XDG_CONFIG_HOME",
            Self::OpenCode => "XDG_CONFIG_HOME",
            // Mjolnir gives dsh-acp this data directory and gives the pinned
            // DSH runtime a private `dsh-home` beneath it. Otherwise dsh-acp
            // would keep sessions in `.dsh-acp` under its working directory,
            // and DSH would use the target account's `~/.dsh`.
            Self::Dsh => "DSH_ACP_DATA_DIR",
            Self::Antigravity => "MJ_ANTIGRAVITY_HOME",
            Self::Mcode => "MINIMAX_DATA_DIR",
        }
    }

    /// Directory beneath the user's home the harness uses when `home_env` is
    /// unset. The single source for both setup discovery and import.
    pub const fn default_home_leaf(self) -> &'static str {
        match self {
            Self::Codex => ".codex",
            Self::Claude => ".claude",
            Self::Kimi => ".kimi-code",
            Self::Grok => ".grok",
            Self::Muse => ".config/muse",
            Self::MuseNative => ".config/muse",
            Self::OpenCode => ".config/opencode",
            // DeepSeek's own CLI, `dsh`, keeps its home here. Detection keys
            // off the user's DeepSeek installation; the dsh-acp bridge that
            // serves a session is installed on demand and proves nothing
            // about one.
            Self::Dsh => ".dsh",
            Self::Antigravity => ".gemini",
            Self::Mcode => ".minimax",
        }
    }

    /// The harness-home-relative file that proves the harness is logged in.
    /// Join it onto a home with [`harness_authentication_marker`].
    ///
    /// OpenCode 2 keeps its logins in its database rather than a file
    /// ([`AuthScheme::NativeLoginStore`]); this names the file a staged home
    /// carries them in, the JSON array `opencode auth export` prints, which
    /// every launch imports ([`crate::harness_runtime::opencode_acp_script`]).
    pub const fn credential_file_name(self) -> &'static str {
        match self {
            Self::Codex => "auth.json",
            Self::Claude => ".credentials.json",
            Self::Kimi => "credentials/kimi-code.json",
            Self::Grok => "auth.json",
            Self::Muse => "auth.json",
            Self::MuseNative => "auth.json",
            Self::OpenCode => ".data/opencode/mjolnir-credentials.json",
            // dsh-acp keeps no login: it reads its key from its environment
            // ([`HarnessKind::api_key_variable`]), so every DSH profile
            // authenticates with an API key and nothing that decides a login
            // reads this. No dsh-acp release writes the file.
            Self::Dsh => "auth.json",
            Self::Antigravity => "antigravity-cli/antigravity-oauth-token",
            Self::Mcode => "auth.json",
        }
    }

    /// The Claude Code allow rule for the GitHub CLI.
    pub const CLAUDE_GH_RULE: &str = "Bash(gh:*)";

    /// Where this harness accepts Mjolnir's `gh` approval. See [`GhApproval`]
    /// for how each destination is delivered to a session.
    pub const fn gh_approval(self) -> GhApproval {
        match self {
            // Codex loads every `rules/*.rules` file from its home.
            Self::Codex => GhApproval::StagedFile("rules/mj-gh.rules"),
            Self::Claude => GhApproval::SessionOptions,
            Self::Kimi | Self::Grok => GhApproval::StagedFile("config.toml"),
            // OpenCode merges its configuration documents and takes the last
            // matching permission rule, so the rule is asserted in the
            // document Mjolnir supplies last.
            Self::OpenCode => GhApproval::SessionConfigDocument("OPENCODE_CONFIG_CONTENT"),
            // Muse keeps command prefixes in its adapter, not its settings.
            Self::Muse => GhApproval::AdapterEnvironment("MUSE_ACP_ALLOW_COMMAND_PREFIXES"),
            // The native adapter asks over ACP; the worker answers.
            Self::MuseNative => GhApproval::AcpRequest,
            // agy's Auto mode answers commands from its project's grant file,
            // which the launch stages for the servers it registers.
            Self::Antigravity => GhApproval::LaunchFile("config/projects/default-cli-project.json"),
            // dsh-acp has no configuration of its own; its permission mode is
            // all-or-nothing, so the worker answers its `gh` requests.
            Self::Dsh | Self::Mcode => GhApproval::AcpRequest,
        }
    }

    /// Whether this harness keeps its logins in its own database rather than a
    /// file Mjolnir can copy (OpenCode 2). Staging exports them into the
    /// staged home, the credential sync pushes a changed export to live
    /// sessions, and each launch imports it.
    pub const fn keeps_logins_in_database(self) -> bool {
        matches!(self, Self::OpenCode)
    }

    /// The variable this harness reads its API key from, for a harness that
    /// has no login of its own. Every profile of such a harness authenticates
    /// with [`AuthScheme::ApiKey`].
    pub const fn api_key_variable(self) -> Option<&'static str> {
        match self {
            Self::Dsh => Some("DEEPSEEK_API_KEY"),
            Self::Mcode => Some("MINIMAX_API_KEY"),
            Self::Codex
            | Self::Claude
            | Self::Kimi
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Antigravity => None,
        }
    }

    /// Variables Mjolnir sets on every launch of this harness, each with
    /// where its value comes from instead. A profile's `environment` cannot
    /// set them, because the launch would silently replace the value.
    pub const fn launch_owned_environment(self) -> &'static [(&'static str, &'static str)] {
        match self {
            Self::Dsh => &[
                (
                    "DSH_ACP_DSH_HOME",
                    "native DSH state lives under the profile home",
                ),
                (
                    "DSH_ACP_SYSTEM_PROMPT",
                    "put DSH's instructions in AGENTS.md in the profile home",
                ),
                (
                    "DSH_ACP_PERMISSION_MODE",
                    "the target's permission mode decides it",
                ),
            ],
            Self::Codex
            | Self::Claude
            | Self::Kimi
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Antigravity
            | Self::Mcode => &[],
        }
    }

    /// Whether sessions on this machine can share the profile's own login
    /// file through a link instead of each holding a copy.
    ///
    /// A login that rotates its refresh token on every refresh has one valid
    /// copy at a time, so copies refreshed independently make one another
    /// stale. Codex is built for one file shared by several processes: it
    /// reloads the file before it refreshes and uses a token another process
    /// already saved. It saves by writing a temporary file and renaming it
    /// over `auth.json`, but it first resolves a symlink and renames onto the
    /// link's target, so the link survives (verified at 0.170.0 in
    /// `.agents/docs/login-model/codex-auth-behaviour.md`). A harness that
    /// renamed over the link itself would leave a regular file behind, which
    /// custody then reads as a copy (`login_custody`). Other harnesses are
    /// unverified and keep their copies.
    pub const fn shares_local_login(self) -> bool {
        matches!(self, Self::Codex)
    }

    /// The harness's own command-line program, as found on `PATH`.
    pub const fn cli_binary_name(self) -> &'static str {
        match self {
            Self::Codex => "codex",
            Self::Claude => "claude",
            Self::Kimi => "kimi",
            Self::Grok => "grok",
            Self::Muse => "muse",
            Self::MuseNative => "muse",
            Self::OpenCode => "opencode",
            // DeepSeek's `dsh`, not the dsh-acp bridge Mjolnir installs to
            // serve sessions: a machine carrying the bridge but no DeepSeek
            // installation has nothing to detect.
            Self::Dsh => "dsh",
            Self::Antigravity => "agy",
            Self::Mcode => "mcode",
        }
    }

    /// The project instruction file this harness reads.
    pub const fn agent_instructions_file(self) -> &'static str {
        match self {
            Self::Claude => "CLAUDE.md",
            // dsh-acp reads AGENTS.md from its data directory and workspace
            // roots.
            Self::Codex
            | Self::Kimi
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Dsh
            | Self::Antigravity
            | Self::Mcode => "AGENTS.md",
        }
    }

    /// The profile-home-relative files whose contents decide what profile
    /// discovery reports for this harness. Changing one invalidates a
    /// discovered or failed catalog entry.
    pub const fn catalog_input_paths(self) -> &'static [&'static str] {
        match self {
            Self::Codex => &["config.toml", "models.json"],
            Self::Claude => &["settings.json", ".claude.json"],
            Self::Kimi | Self::Grok => &["config.toml"],
            Self::Muse | Self::MuseNative => &["settings.json"],
            Self::OpenCode => &["opencode.json", "opencode.jsonc"],
            Self::Antigravity => &[
                "antigravity-cli/settings.json",
                "config/projects/default-cli-project.json",
            ],
            Self::Dsh => &[
                crate::harness_runtime::DSH_SDK_PROFILE_PATCH_PATH,
                "AGENTS.md",
            ],
            Self::Mcode => &[],
        }
    }

    /// The harness-home-relative directories Hel keeps in sync for a profile.
    ///
    /// Every harness resolves user skills from a `skills/` directory under its
    /// home, matching the provisioning allowlist the controller stages.
    pub const fn synced_skill_dirs(self) -> &'static [&'static str] {
        match self {
            // DSH reads `.agents/skills`, not the generated `skills/` tree;
            // this tree is staged like every other harness's and stays inert.
            Self::Codex
            | Self::Claude
            | Self::Kimi
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Dsh
            | Self::Antigravity
            | Self::Mcode => &["skills"],
        }
    }

    /// Home-relative paths inside a synced skills directory that the harness
    /// writes and maintains itself. Skills sync neither reads, copies, nor
    /// replaces them.
    ///
    /// Claude Code provisions `skills/synced/<org>_<user>/` from the user's
    /// claude.ai account and re-syncs it on its own; `skills/.trash/` is where
    /// it moves skills it removed. The Codex CLI writes its built-in skills
    /// into `skills/.system/`, with a `.codex-system-skills.marker` file there.
    ///
    /// Kimi, Grok, Muse and OpenCode keep none inside `skills/`. Kimi
    /// registers its built-in skills in memory, Grok caches its bundled skills
    /// under `bundled/skills/`, Muse writes its own under its data directory
    /// (`.data/muse/skills/` in a Mjolnir home), and OpenCode embeds its
    /// built-in skill. DSH reads `.agents/skills`, which Mjolnir does not
    /// manage as part of its generated `skills/` tree.
    pub const fn harness_owned_skill_paths(self) -> &'static [&'static str] {
        match self {
            Self::Claude => &["skills/synced", "skills/.trash"],
            Self::Codex => &["skills/.system"],
            Self::Kimi
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Dsh
            | Self::Antigravity
            | Self::Mcode => &[],
        }
    }

    /// Lowercase stable identifier used in config, storage, and the HTTP API.
    pub const fn id(self) -> &'static str {
        match self {
            Self::Codex => "codex",
            Self::Claude => "claude",
            Self::Kimi => "kimi",
            Self::Grok => "grok",
            Self::Muse => "muse",
            Self::MuseNative => "muse-native",
            Self::OpenCode => "opencode",
            Self::Dsh => "dsh",
            Self::Antigravity => "antigravity",
            Self::Mcode => "mcode",
        }
    }

    /// Product name shown to people.
    pub const fn display_name(self) -> &'static str {
        match self {
            Self::Codex => "Codex",
            Self::Claude => "Claude Code",
            Self::Kimi => "Kimi Code",
            Self::Grok => "Grok Build",
            Self::Muse => "Muse Code",
            Self::MuseNative => "Muse Code (native)",
            Self::OpenCode => "OpenCode",
            Self::Dsh => "DSH",
            Self::Antigravity => "Antigravity",
            Self::Mcode => "MiniMax Code",
        }
    }

    /// How to install this harness's own CLI, as the start of a sentence:
    /// "Install it with `npm install -g @openai/codex` (Node.js 22 or
    /// newer)". `mj login` and launch preflight say it when the CLI is
    /// missing.
    pub fn install_advice(self) -> String {
        match self {
            Self::Codex => {
                "Install it with `npm install -g @openai/codex` (Node.js 22 or newer)".to_owned()
            }
            Self::Claude => "Install it with `npm install -g @anthropic-ai/claude-code`".to_owned(),
            Self::Dsh => {
                "Mjolnir installs the managed @brokkai/dsh-acp package and its pinned DSH runtime"
                    .to_owned()
            }
            Self::MuseNative => {
                "Install Muse Code; the native ACP adapter is its `muse acp` subcommand".to_owned()
            }
            other => format!("Install the {} CLI", other.display_name()),
        }
    }

    /// Every automatically detected harness by product name, in [`Self::ALL`]
    /// order, as a list that ends with "or": "Codex, Claude Code, Kimi Code,
    /// Grok Build, Muse Code, or OpenCode". Messages that say no agent was
    /// found use it, so each one names every agent Mjolnir looks for. The
    /// explicitly configured native Muse adapter is left out.
    pub fn every_display_name_or() -> String {
        let names = Self::ALL
            .into_iter()
            .filter(|kind| kind.discovered_by_setup())
            .map(Self::display_name)
            .collect::<Vec<_>>();
        let (last, rest) = names.split_last().expect("a detected harness exists");
        format!("{}, or {last}", rest.join(", "))
    }

    /// How this harness realizes a target-level execution policy. Configured
    /// approvals preserve harness configuration, except that Codex, Claude,
    /// Muse and Antigravity select their guardian mode explicitly.
    /// Unconstrained targets run every harness without approval checks; only
    /// the sandbox is disabled for Muse, whose profile may opt back into
    /// auto-review.
    pub const fn execution_enforcement(
        self,
        policy: ExecutionPolicy,
    ) -> Option<ExecutionEnforcement> {
        match (self, policy) {
            // Antigravity's guardian is its Auto mode: agy approves workspace
            // edits, runs commands in its terminal sandbox, and has a separate
            // reviewer agent clear or ask about commands that would leave it.
            // Unconstrained targets use Default mode, which has no reviewer,
            // and the flag that approves every request except agy's own
            // system command denylist.
            (Self::Antigravity, policy) => Some(ExecutionEnforcement {
                label: if policy.is_unconstrained() {
                    "default / skip-permissions"
                } else {
                    "auto / guardian"
                },
                acp_mode: Some(if policy.is_unconstrained() {
                    "default"
                } else {
                    "auto"
                }),
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: if policy.is_unconstrained() {
                    Some("--dangerously-skip-permissions")
                } else {
                    None
                },
                launch_environment: None,
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            (Self::Muse, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                // Isolated targets run Muse without permission checks, like
                // OpenCode's `permission = "allow"`: `allowAll` emits no
                // permission requests, so the adapter's client-side
                // auto-review would have nothing to decide, and it stays
                // off. The container remains the isolation boundary, so only
                // the sandbox is off.
                label: "allowAll / no-review / sandbox-off / :ask-me",
                // muse-acp 0.10 puts Default, Read-only, and Plan on `mode`
                // and the approval policy on `approval_mode`. Container images
                // built before it keep the approval policy on `mode`.
                acp_mode: Some("allowAll"),
                acp_mode_selector: Some("approval_mode"),
                acp_setting: Some(("auto_review", "off")),
                launch_flag: None,
                launch_environment: Some(("MUSE_APPROVAL_MODE", "allowAll")),
                launch_argument: Some(LaunchArgument {
                    variable: "MUSE_SERVE_ARGS",
                    word: "--disable-sandbox",
                    present: true,
                }),
                session_sandbox: None,
                staged_setting: Some(StagedSetting {
                    file: "settings.json",
                    path: &["permissions", "default_profile"],
                    value: ":ask-me",
                    object_version: Some(("schema_version", 1)),
                }),
            }),
            // Muse's guardian is muse-acp's auto-review: a read-only Muse
            // reviewer answers each approval, and a failed review denies.
            // `muse serve` refuses Muse's own `:auto-review` profile, so the
            // staged profile asks and the adapter's reviewer answers. The
            // sandbox stays on even when a profile's MUSE_SERVE_ARGS disables it.
            (Self::Muse, ExecutionPolicy::ConfiguredApprovals) => Some(ExecutionEnforcement {
                label: "promptUnmatched / auto-review / :ask-me",
                acp_mode: Some("promptUnmatched"),
                acp_mode_selector: Some("approval_mode"),
                acp_setting: Some(("auto_review", "on")),
                launch_flag: None,
                launch_environment: Some(("MUSE_APPROVAL_MODE", "promptUnmatched")),
                launch_argument: Some(LaunchArgument {
                    variable: "MUSE_SERVE_ARGS",
                    word: "--disable-sandbox",
                    present: false,
                }),
                session_sandbox: None,
                staged_setting: Some(StagedSetting {
                    file: "settings.json",
                    path: &["permissions", "default_profile"],
                    value: ":ask-me",
                    object_version: Some(("schema_version", 1)),
                }),
            }),
            (Self::Codex, ExecutionPolicy::ConfiguredApprovals) => Some(ExecutionEnforcement {
                label: "agent / guardian",
                acp_mode: Some("agent"),
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: None,
                launch_environment: Some(("INITIAL_AGENT_MODE", "agent")),
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            (Self::Codex, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "agent-full-access",
                acp_mode: Some("agent-full-access"),
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: None,
                launch_environment: Some(("INITIAL_AGENT_MODE", "agent-full-access")),
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            // Claude's guardian defaults to its Auto mode; a profile's
            // `claude_permission_mode` picks another.
            (Self::Claude, ExecutionPolicy::ConfiguredApprovals) => Some(
                Self::claude_guardian_enforcement(ClaudePermissionMode::Auto),
            ),
            // dsh-acp records each session's permission policy and keeps it
            // across `session/load`, so the policy is selected on every open:
            // a resumed session, or one moved from a container to a raw
            // target, must not keep an earlier one. `ask` sends every write,
            // command and MCP call to Hel as a permission request.
            (Self::Dsh, ExecutionPolicy::ConfiguredApprovals) => Some(ExecutionEnforcement {
                label: "permission-ask",
                acp_mode: None,
                acp_mode_selector: None,
                acp_setting: Some(("permission_mode", "ask")),
                launch_flag: None,
                launch_environment: None,
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            // Every remaining harness keeps the configuration its user wrote.
            (_, ExecutionPolicy::ConfiguredApprovals) => None,
            (Self::Claude, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "bypassPermissions / sandbox-off",
                acp_mode: Some("bypassPermissions"),
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: None,
                launch_environment: None,
                launch_argument: None,
                session_sandbox: Some(false),
                staged_setting: None,
            }),
            (Self::Kimi, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "auto",
                acp_mode: Some("auto"),
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: None,
                launch_environment: None,
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            (Self::Grok, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "always-approve / sandbox-off",
                acp_mode: None,
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: Some("--always-approve"),
                launch_environment: Some(("GROK_SANDBOX", "off")),
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            // OpenCode reads permission rules from its config file; `allow`
            // is its shorthand for allowing every tool without a prompt.
            (Self::OpenCode, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "permission-allow",
                acp_mode: None,
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: None,
                launch_environment: None,
                launch_argument: None,
                session_sandbox: None,
                staged_setting: Some(StagedSetting {
                    file: "opencode.json",
                    path: &["permission"],
                    value: "allow",
                    object_version: None,
                }),
            }),
            (Self::Mcode, ExecutionPolicy::Unconstrained) => None,
            // `muse acp` exposes the approval policy as its Mode selector and
            // takes the sandbox posture at process start. An isolated target
            // selects Allow all and starts the host with its sandbox off; the
            // host still trusts the workspace so project rules load.
            (Self::MuseNative, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "allowAll / sandbox-off",
                acp_mode: Some("allowAll"),
                acp_mode_selector: None,
                acp_setting: None,
                launch_flag: Some("--disable-sandbox"),
                launch_environment: None,
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
            // dsh-acp has no sandbox to disable; `allow` stops it asking.
            (Self::Dsh, ExecutionPolicy::Unconstrained) => Some(ExecutionEnforcement {
                label: "permission-allow",
                acp_mode: None,
                acp_mode_selector: None,
                acp_setting: Some(("permission_mode", "allow")),
                launch_flag: None,
                launch_environment: None,
                launch_argument: None,
                session_sandbox: None,
                staged_setting: None,
            }),
        }
    }

    /// Claude under configured approvals, in the profile's chosen mode.
    pub const fn claude_guardian_enforcement(mode: ClaudePermissionMode) -> ExecutionEnforcement {
        ExecutionEnforcement {
            label: match mode {
                ClaudePermissionMode::Auto => "auto / guardian",
                ClaudePermissionMode::AcceptEdits => "acceptEdits / guardian",
                ClaudePermissionMode::Manual => "default / guardian",
            },
            acp_mode: Some(mode.acp_mode()),
            acp_mode_selector: None,
            acp_setting: None,
            launch_flag: None,
            launch_environment: None,
            launch_argument: None,
            session_sandbox: None,
            staged_setting: None,
        }
    }

    /// Execution enforcement for `policy`, honoring a Claude profile's
    /// `claude_permission_mode` choice.
    pub fn resolve_execution_enforcement(
        self,
        policy: ExecutionPolicy,
        choices: ApprovalChoices,
    ) -> Option<ExecutionEnforcement> {
        match (self, policy) {
            (Self::Claude, ExecutionPolicy::ConfiguredApprovals) => Some(
                Self::claude_guardian_enforcement(choices.claude_permission_mode),
            ),
            _ => self.execution_enforcement(policy),
        }
    }

    /// Apply the launch environment required to realize `policy`. The
    /// controller writes this into new launch configs, and the worker repeats
    /// it so persisted configs from older Hel versions acquire the same
    /// enforcement after an upgrade.
    pub fn configure_execution_environment(
        self,
        policy: ExecutionPolicy,
        environment: &mut BTreeMap<String, String>,
    ) -> Result<()> {
        let Some(enforcement) = self.execution_enforcement(policy) else {
            return Ok(());
        };
        if let Some(argument) = enforcement.launch_argument() {
            let args = environment
                .get(argument.variable)
                .map(String::as_str)
                .unwrap_or_default();
            let has_word = args.split_whitespace().any(|word| word == argument.word);
            if argument.present && !has_word {
                let args = environment.entry(argument.variable.to_owned()).or_default();
                if !args.is_empty() {
                    args.push(' ');
                }
                args.push_str(argument.word);
            } else if !argument.present && has_word {
                // The harness splits this variable on whitespace without
                // quoting, so rejoining the other words keeps their meaning.
                let rest = args
                    .split_whitespace()
                    .filter(|word| *word != argument.word)
                    .collect::<Vec<_>>()
                    .join(" ");
                if rest.is_empty() {
                    environment.remove(argument.variable);
                } else {
                    environment.insert(argument.variable.to_owned(), rest);
                }
            }
        }
        if let Some((key, value)) = enforcement.launch_environment() {
            environment.insert(key.to_owned(), value.to_owned());
        }
        Ok(())
    }

    /// Whether requests that reach Mjolnir are eligible for its guardian.
    pub fn mjolnir_guardian_reviews(
        self,
        policy: ExecutionPolicy,
        choices: ApprovalChoices,
    ) -> bool {
        policy == ExecutionPolicy::ConfiguredApprovals && choices.mjolnir_guardian
    }

    /// The launch flag the bridge command line carries, if any.
    ///
    pub const fn launch_flag_for(self, policy: ExecutionPolicy) -> Option<&'static str> {
        match self.execution_enforcement(policy) {
            Some(enforcement) => enforcement.launch_flag(),
            None => None,
        }
    }

    /// The file in a staged harness home that holds its MCP server list, for
    /// the harnesses that read that list from disk rather than over ACP.
    pub const fn mcp_config_file(self) -> Option<&'static str> {
        match self {
            Self::Claude => Some(".claude.json"),
            Self::Kimi => Some("mcp.json"),
            Self::Codex
            | Self::Grok
            | Self::Muse
            | Self::MuseNative
            | Self::OpenCode
            | Self::Dsh
            | Self::Antigravity
            | Self::Mcode => None,
        }
    }

    /// Whether this harness receives Mjolnir's delegation tools: a parent's
    /// `spawn` and related tools, and a child's `handback`. Such a harness
    /// gets the subagent choice in the wizards. Claude reads the tools from
    /// its staged profile; Codex, DSH and OpenCode take them over ACP, and
    /// DSH and OpenCode read the delegation policy from their staged
    /// `AGENTS.md`.
    pub const fn supports_delegation_tools(self) -> bool {
        matches!(
            self,
            Self::Claude
                | Self::Codex
                | Self::Dsh
                | Self::OpenCode
                | Self::Antigravity
                | Self::Mcode
                | Self::MuseNative
        )
    }

    /// Whether a session on this harness is offered the review tools, and a
    /// primary one can be held to push review: the `mj-review` server, the
    /// push hook and `MJ_REVIEW_GATE`. Separate from
    /// `supports_delegation_tools`, which OpenCode satisfies without having
    /// the gate.
    pub const fn supports_review_gate(self) -> bool {
        matches!(
            self,
            Self::Claude | Self::Codex | Self::Dsh | Self::Kimi | Self::Antigravity
        )
    }

    /// Whether the harness has sub-agents of its own, which the Native
    /// delegation choice keeps. Antigravity has none that Mjolnir offers, so
    /// Native would do nothing for it. DSH's runtime has its own sub-agents;
    /// Mjolnir removes their plugins unless the session keeps Native.
    pub const fn has_native_subagents(self) -> bool {
        !matches!(self, Self::Antigravity)
    }

    /// The harness-home-relative directories that hold its native session
    /// files, scanned when a checkpoint captures or restores native state.
    pub const fn native_session_dirs(self) -> &'static [&'static str] {
        match self {
            Self::Codex => &["sessions", "archived_sessions"],
            Self::Claude => &["projects", "session-env", "file-history"],
            Self::Kimi | Self::Grok => &["sessions"],
            Self::Muse | Self::MuseNative => &[".data/muse/sessions"],
            Self::OpenCode => &[".data/opencode"],
            Self::Dsh => &["sessions", "dsh-home/sessions"],
            // agy's conversation database and, beside it, the files each
            // conversation owns, such as the full output of a long command.
            Self::Antigravity => &["antigravity-cli/conversations", "antigravity-cli/brain"],
            // MiniMax Code's conversation directories, the database whose
            // session records point mcode at them, and its per-session files.
            Self::Mcode => &["v2/sessions", "v2/sqlite", "sessions"],
        }
    }

    /// Whether this harness's adapter passes on the MCP servers a session
    /// offers only when its `initialize` advertises HTTP MCP. muse-acp forwards
    /// them to Muse only under the host's session MCP grant, advertises HTTP
    /// MCP exactly then, and otherwise drops every server with a log line.
    pub const fn mcp_servers_need_advertised_http(self) -> bool {
        matches!(self, Self::Muse)
    }

    /// Harness-specific arguments that start its ACP stdio server.
    pub fn bridge_args(self, policy: ExecutionPolicy) -> Vec<&'static str> {
        let flag = self.launch_flag_for(policy);
        match self {
            // dsh-acp is an ACP server and nothing else.
            Self::Codex | Self::Claude | Self::Muse | Self::Dsh => Vec::new(),
            Self::Kimi => vec!["acp"],
            // `muse acp` reads project AGENTS.md and rules only in a trusted
            // workspace; Mjolnir's own session instructions arrive through the
            // staged home's user `AGENTS.md`.
            Self::MuseNative => ["acp", "--trust-workspace"]
                .into_iter()
                .chain(flag)
                .collect(),
            Self::Grok => ["agent"].into_iter().chain(flag).chain(["stdio"]).collect(),
            Self::OpenCode | Self::Mcode => vec!["acp"],
            Self::Antigravity => ["acp", "--disable-telemetry"]
                .into_iter()
                .chain(flag)
                .collect(),
        }
    }
}

impl std::str::FromStr for HarnessKind {
    type Err = anyhow::Error;

    fn from_str(value: &str) -> Result<Self> {
        Self::ALL
            .into_iter()
            .find(|kind| kind.id() == value)
            .ok_or_else(|| anyhow!("unknown harness kind {value:?}"))
    }
}

/// The company that meters a profile's allowance, independent of its harness.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
pub enum QuotaProvider {
    Anthropic,
    OpenAI,
    Google,
    XAI,
    Moonshot,
    DeepSeek,
    Zai,
    Meta,
    Other(String),
}

impl QuotaProvider {
    /// A launch preference key in the existing store and feed. Profile IDs
    /// cannot contain a colon, and the serialized provider distinguishes named
    /// companies from custom endpoints with the same display name.
    pub fn launch_preference_key(&self) -> Option<String> {
        if matches!(self, Self::Other(name) if name.ends_with(" (resolving)") || name.ends_with(" (provider unavailable)"))
        {
            return None;
        }
        let provider = serde_json::to_string(self).expect("provider serializes");
        Some(format!("provider:{provider}"))
    }

    pub fn display_name(&self) -> &str {
        match self {
            Self::Anthropic => "Anthropic",
            Self::OpenAI => "OpenAI",
            Self::Google => "Google",
            Self::XAI => "xAI",
            Self::Moonshot => "Moonshot",
            Self::DeepSeek => "DeepSeek",
            Self::Zai => "Z.ai",
            Self::Meta => "Meta",
            Self::Other(name) => name,
        }
    }

    fn from_endpoint(id: &str, endpoint: Option<&str>) -> Self {
        let host = endpoint
            .and_then(|url| url::Url::parse(url).ok())
            .and_then(|url| url.host_str().map(str::to_owned));
        // The endpoint decides when there is one: an unrecognised host (a proxy,
        // OpenRouter, a local server) is its own provider, never the table
        // id's default vendor. Without an endpoint the provider id decides.
        match host {
            Some(host) => Self::recognise(&host).unwrap_or(Self::Other(host)),
            None => Self::recognise(id).unwrap_or_else(|| Self::Other(id.to_owned())),
        }
    }

    fn recognise(value: &str) -> Option<Self> {
        match CodexProviderKind::from_host(value) {
            CodexProviderKind::Zai => return Some(Self::Zai),
            CodexProviderKind::DeepSeek => return Some(Self::DeepSeek),
            CodexProviderKind::Other => {}
        }
        let value = value.to_ascii_lowercase();
        let domain = |suffix: &str| value == suffix || value.ends_with(&format!(".{suffix}"));
        if value == "deepseek" {
            Some(Self::DeepSeek)
        } else if domain("anthropic.com") || value == "anthropic" {
            Some(Self::Anthropic)
        } else if domain("openai.com") || value == "openai" {
            Some(Self::OpenAI)
        } else if domain("googleapis.com")
            || matches!(value.as_str(), "google" | "gemini" | "google-vertex")
        {
            Some(Self::Google)
        } else if domain("meta.ai") || domain("meta.com") || value == "meta" {
            Some(Self::Meta)
        } else if domain("x.ai") || matches!(value.as_str(), "xai" | "grok") {
            Some(Self::XAI)
        } else if domain("moonshot.ai")
            || domain("moonshot.cn")
            || matches!(value.as_str(), "moonshot" | "kimi" | "kimi-for-coding")
        {
            Some(Self::Moonshot)
        } else {
            None
        }
    }
}

/// Where a Codex profile's quota comes from, decided once from its provider
/// configuration. Only Codex's own OpenAI login has ChatGPT rate-limit
/// windows; every other provider must never be probed through that login,
/// or it reports the ChatGPT account's quota as its own.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum CodexQuotaSource {
    /// No `model_provider`, or the built-in `openai` provider.
    ChatGptLogin,
    /// A custom provider whose API key and host Mjolnir can read; its quota
    /// comes from the provider's own endpoint when it publishes one.
    Provider(ProviderCredential),
    /// Any other provider: a local or Bedrock built-in, or a custom provider
    /// whose key Mjolnir cannot read. It has no allowance to report.
    UsagePriced { provider: String },
    /// The profile's Codex configuration could not be read.
    Unreadable(String),
}

impl CodexQuotaSource {
    /// The source for one configured profile. `mj doctor` reads the same
    /// answer to say where each profile's quota comes from.
    pub fn of_profile(profile: &HarnessProfile) -> Self {
        Self::resolve(profile).0
    }

    /// Decide collection and attribution together from the same configuration.
    fn resolve(profile: &HarnessProfile) -> (Self, QuotaProvider) {
        let provider = match profile.codex_provider() {
            Ok(None) => return (Self::ChatGptLogin, QuotaProvider::OpenAI),
            Ok(Some(provider)) => provider,
            Err(error) => {
                tracing::warn!(home = %profile.home.display(), %error, "read quota provider");
                return (
                    Self::Unreadable(format!("{error:#}")),
                    QuotaProvider::Other("Codex (provider unavailable)".into()),
                );
            }
        };
        if provider.uses_codex_login() {
            // The quota collector reads ChatGPT's allowance, even for an API-key
            // login whose launch environment redirects model requests elsewhere.
            return (Self::ChatGptLogin, QuotaProvider::OpenAI);
        }
        let attribution = QuotaProvider::from_endpoint(
            provider.id(),
            provider.custom().map(|custom| custom.base_url.as_str()),
        );
        let source = match (
            provider.custom(),
            profile.codex_provider_api_key_from(&provider),
            provider.host(),
        ) {
            (Some(_), Some(api_key), Some(host)) => Self::Provider(ProviderCredential {
                id: provider.id().to_owned(),
                host,
                api_key,
            }),
            _ => Self::UsagePriced {
                provider: provider.id().to_owned(),
            },
        };
        (source, attribution)
    }
}

/// Where a profile's quota lives when the profile authenticates with an API
/// key against a provider named in its harness configuration.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProviderCredential {
    /// Provider id from the harness configuration, for error messages.
    pub id: String,
    /// Host of the provider's base URL, for example `api.z.ai`.
    pub host: String,
    pub api_key: String,
}

/// Where Muse reads its allowance and refreshes its OAuth login.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MuseQuotaEndpoints {
    pub mint: String,
    pub auth: String,
}

impl MuseQuotaEndpoints {
    /// Muse's own TBH overrides take the profile environment first, then the
    /// daemon environment, exactly as the quota adapter does.
    pub fn of<'a>(environment: impl IntoIterator<Item = (&'a String, &'a String)>) -> Self {
        let environment: BTreeMap<_, _> = environment
            .into_iter()
            .map(|(name, value)| (name.as_str(), value))
            .collect();
        let configured = |name: &str, default: &str| {
            environment
                .get(name)
                .map(|value| (*value).clone())
                .or_else(|| std::env::var(name).ok())
                .unwrap_or_else(|| default.to_owned())
        };
        Self {
            mint: configured("TBH_MINT_BASE_URL", "https://api.meta.ai"),
            auth: configured("TBH_AUTH_BASE_URL", "https://auth.meta.com"),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct HarnessProfile {
    /// Whether Mjolnir may select this profile for new work or probe it.
    #[serde(default = "default_true", skip_serializing_if = "is_true")]
    pub enabled: bool,
    pub kind: HarnessKind,
    /// Controller-side source home. A fresh copy is made for each target.
    pub home: PathBuf,
    /// Passed to the harness and its bridge. An entry may name a secret
    /// instead of holding it; see [`super::Environment`].
    #[serde(default, skip_serializing_if = "Environment::is_empty")]
    pub environment: Environment,
    /// Conservative byte budget for cross-harness transcript compaction.
    /// Bytes avoid pretending Hel has an accurate tokenizer for every model.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub context_window_bytes: Option<usize>,
    /// Which model reviews this profile's escalated actions in Codex's Guardian
    /// mode: `"newest-flash"` (the default when absent) picks the newest flash
    /// model the provider's catalog lists, `"session"` leaves reviews to the
    /// session's own model, and any other value names a catalog slug. Only
    /// meaningful for a Codex profile with a custom model provider, because
    /// Mjolnir generates the catalog only for those.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub guardian_review_model: Option<String>,
    /// Whether load balancing may pick this subscription profile once its
    /// quota for the requested model is gone and only paid credits remain.
    /// Off by default: a profile out of subscription quota is not offered
    /// until the quota resets. Usage-priced profiles are unaffected.
    #[serde(default, skip_serializing_if = "is_false")]
    pub load_balancing_may_consume_credits: bool,
    /// A Codex profile overlay, `<home>/<name>.config.toml`, layered over the
    /// home's `config.toml` as `codex --profile <name>` would layer it. See
    /// [`crate::codex_provider::effective_config`].
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub codex_profile: Option<String>,
    /// Legacy Muse review toggle. It is consumed and ignored because Muse now
    /// follows its runtime's policy like every harness.
    #[serde(default, rename = "muse_auto_review", skip_serializing)]
    pub legacy_muse_auto_review: Option<serde_json::Value>,
    /// The Claude Code permission mode this Claude profile's sessions run in
    /// where the target keeps configured approvals (localhost, guardian
    /// SSH): `"auto"` (the default when absent) lets Claude's classifier
    /// decide each action, `"accept-edits"` runs file edits and asks for the
    /// rest, and `"manual"` asks for every action that needs permission.
    /// Unconstrained targets always bypass permissions. Only valid on a
    /// Claude profile.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_permission_mode: Option<ClaudePermissionMode>,
    /// Whether the Mjolnir guardian answers this profile's tool approvals
    /// where the target keeps configured approvals (localhost, guardian SSH).
    /// On by default. Turn it off to send pending harness approval requests
    /// directly to the person.
    #[serde(default = "default_true", skip_serializing_if = "is_true")]
    pub mjolnir_guardian: bool,
    /// The IAM role Mjolnir assumes for each session of a profile that
    /// authenticates with the AWS credential chain (Bedrock), so the session
    /// gets short-lived credentials limited to that role instead of a copy
    /// of the controller host's credentials. See [`AwsRoleConfig`].
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub aws: Option<super::AwsRoleConfig>,
    /// The models Mjolnir offers from this profile, as exact values from the
    /// profile's advertised catalogue (`openrouter/deepseek/deepseek-v4.1-flash-1017`).
    /// Empty offers everything the harness advertises. Some harnesses, such as
    /// OpenCode on OpenRouter, advertise hundreds of models and ignore their
    /// own allow-lists. The profile's current model is always offered.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub models: Vec<String>,
    /// Whether an Antigravity profile uses its third-party quota pool (the
    /// `3p-` buckets in `agy /usage`), which serves Claude and GPT models.
    /// False offers only Gemini models and hides that pool's quota. Only
    /// valid on an Antigravity profile.
    #[serde(default = "default_true", skip_serializing_if = "is_true")]
    pub third_party_models: bool,
    /// Consume legacy per-profile choices without migrating them to global settings.
    #[serde(default, rename = "subagents", skip_serializing)]
    pub legacy_subagents: Option<serde_json::Value>,
}

/// Inputs that change advertised models and efforts. Session defaults and UI
/// preferences are deliberately absent. Use this projection in every cache.
#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct ProfileDiscoveryInputs {
    pub kind: HarnessKind,
    pub home: PathBuf,
    pub environment: BTreeMap<String, super::secrets::EnvironmentValue>,
    /// The Codex profile overlay, which can change the provider and model.
    /// Absent from the serialized inputs when unset, so the cache keys of
    /// profiles without one are unchanged.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub codex_profile: Option<String>,
    /// The managed installation a probe actually runs. A harness upgrade
    /// changes what it advertises, so a cached catalogue from an older pin
    /// must never answer for this one.
    pub managed_install: &'static str,
    /// The provider keys the profile takes from the environment Mjolnir runs
    /// in, by name: which ones are set decides which providers' models
    /// OpenCode offers. Absent when there are none, so the cache keys of
    /// other profiles are unchanged.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub inherited_environment: Vec<String>,
}

impl ProfileDiscoveryInputs {
    /// Keys one configured profile's entry in every capability cache.
    pub fn capabilities_key(&self, id: &str, enabled: bool) -> String {
        use sha2::{Digest, Sha256};
        let inputs = serde_json::to_vec(&("profile-capabilities-v2", id, enabled, self))
            .expect("profile capability inputs serialize");
        crate::hex::lower_hex(Sha256::digest(inputs))
    }
}

/// The transcript budget a profile without an explicit `context_window_bytes`
/// runs under. It lives beside the setting so compaction and the settings
/// screen read one number.
pub const DEFAULT_CONTEXT_BYTES: usize = 256 * 1024;

/// The `guardian_review_model` value that picks the newest flash model.
pub const GUARDIAN_REVIEW_NEWEST_FLASH: &str = "newest-flash";
/// The `guardian_review_model` value that leaves reviews to the session model.
pub const GUARDIAN_REVIEW_SESSION: &str = "session";

// Compare discovery identities without rewriting the user's configured path.
fn installation_home(path: &Path) -> PathBuf {
    let expanded = crate::path_input::expand_local(path).unwrap_or_else(|_| path.to_path_buf());
    if let Ok(canonical) = std::fs::canonicalize(&expanded) {
        return canonical;
    }

    // Homes that are not present yet still have a stable lexical identity.
    let mut normalized = PathBuf::new();
    for component in expanded.components() {
        match component {
            std::path::Component::CurDir => {}
            std::path::Component::ParentDir => {
                if matches!(
                    normalized.components().next_back(),
                    Some(std::path::Component::Normal(_))
                ) {
                    normalized.pop();
                } else if !normalized.has_root() {
                    normalized.push(component.as_os_str());
                }
            }
            component => normalized.push(component.as_os_str()),
        }
    }
    normalized
}

impl HarnessProfile {
    /// Reads the harness's own provider configuration. Call on a background
    /// task, never from a UI event or render loop.
    pub fn quota_provider(&self) -> QuotaProvider {
        match self.kind {
            // Claude's collector reads Anthropic's fixed OAuth usage endpoint,
            // regardless of the model-request base URL. Bedrock is usage priced
            // and has no subscription allowance to attribute elsewhere.
            HarnessKind::Claude => QuotaProvider::Anthropic,
            HarnessKind::Antigravity => QuotaProvider::Google,
            HarnessKind::Mcode => QuotaProvider::Other("MiniMax".into()),
            HarnessKind::Grok => QuotaProvider::XAI,
            HarnessKind::Kimi => QuotaProvider::Moonshot,
            HarnessKind::Dsh => QuotaProvider::DeepSeek,
            HarnessKind::Muse | HarnessKind::MuseNative => {
                let endpoints = MuseQuotaEndpoints::of(self.environment.resolved());
                QuotaProvider::from_endpoint("meta", Some(&endpoints.mint))
            }
            HarnessKind::Codex => CodexQuotaSource::resolve(self).1,
            HarnessKind::OpenCode => {
                let mut configuration = serde_json::json!({});
                for name in ["opencode.json", "opencode.jsonc"] {
                    if let Ok(text) = std::fs::read_to_string(self.home.join(name))
                        && let Some(value) = opencode_configuration(&text)
                        && let Some(object) = value.as_object()
                    {
                        configuration
                            .as_object_mut()
                            .expect("configuration object")
                            .extend(object.clone());
                    }
                }
                let Some(id) = configuration
                    .get("model")
                    .and_then(serde_json::Value::as_str)
                    .and_then(|model| model.split_once('/'))
                    .map(|(id, _)| id)
                else {
                    return QuotaProvider::Other("OpenCode".into());
                };
                let endpoint = configuration
                    .get("provider")
                    .and_then(|providers| providers.get(id))
                    .and_then(|provider| provider.get("options"))
                    .and_then(|options| options.get("baseURL"))
                    .and_then(serde_json::Value::as_str);
                QuotaProvider::from_endpoint(id, endpoint)
            }
        }
    }

    /// Creates an enabled profile with all optional settings unset.
    pub fn new(kind: HarnessKind, home: impl Into<PathBuf>) -> Self {
        Self {
            enabled: true,
            third_party_models: true,
            kind,
            home: home.into(),
            environment: Default::default(),
            context_window_bytes: None,
            guardian_review_model: None,
            codex_profile: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            models: Default::default(),
            legacy_subagents: None,
        }
    }

    pub fn discovery_inputs(&self) -> ProfileDiscoveryInputs {
        ProfileDiscoveryInputs {
            kind: self.kind,
            home: self.home.clone(),
            environment: self.environment.sources().clone(),
            codex_profile: self.codex_profile.clone(),
            managed_install: crate::harness_runtime::pin(self.kind).install_id,
            inherited_environment: self
                .environment
                .inherited_names()
                .map(str::to_owned)
                .collect(),
        }
    }

    /// Stable identity of configured capabilities, independent of defaults,
    /// refreshed credentials and files the harness writes inside its home.
    /// The managed pin is part of the identity because upgrading it changes
    /// the models and efforts a probe reports.
    pub fn capabilities_key(&self, id: &str) -> String {
        self.discovery_inputs().capabilities_key(id, self.enabled)
    }

    /// Discovery identifies an installation independently of user settings.
    /// Each Codex profile overlay in a home is an installation of its own.
    pub fn same_installation(&self, other: &Self) -> bool {
        self.kind == other.kind
            && installation_home(&self.home) == installation_home(&other.home)
            && self.codex_profile == other.codex_profile
    }

    pub fn home_env(&self) -> &'static str {
        self.kind.home_env()
    }

    pub fn execution_enforcement(&self, policy: ExecutionPolicy) -> Option<ExecutionEnforcement> {
        self.kind
            .resolve_execution_enforcement(policy, self.approval_choices())
    }

    /// This profile's choices about how its harness realizes a policy.
    pub fn approval_choices(&self) -> ApprovalChoices {
        ApprovalChoices {
            claude_permission_mode: self.claude_permission_mode.unwrap_or_default(),
            mjolnir_guardian: self.mjolnir_guardian,
        }
    }

    /// Apply the launch environment for `policy`. The controller writes this
    /// into new launch configs, and the worker repeats it so persisted configs
    /// from older releases acquire the same enforcement after an upgrade.
    pub fn configure_execution_environment(
        &self,
        policy: ExecutionPolicy,
        environment: &mut BTreeMap<String, String>,
    ) -> Result<()> {
        let Some(enforcement) = self.execution_enforcement(policy) else {
            return Ok(());
        };
        if let Some(argument) = enforcement.launch_argument() {
            let args = environment
                .get(argument.variable)
                .map(String::as_str)
                .unwrap_or_default();
            let has_word = args.split_whitespace().any(|word| word == argument.word);
            if argument.present && !has_word {
                let args = environment.entry(argument.variable.to_owned()).or_default();
                if !args.is_empty() {
                    args.push(' ');
                }
                args.push_str(argument.word);
            } else if !argument.present && has_word {
                // The harness splits this variable on whitespace without
                // quoting, so rejoining the other words keeps their meaning.
                let rest = args
                    .split_whitespace()
                    .filter(|word| *word != argument.word)
                    .collect::<Vec<_>>()
                    .join(" ");
                if rest.is_empty() {
                    environment.remove(argument.variable);
                } else {
                    environment.insert(argument.variable.to_owned(), rest);
                }
            }
        }
        if let Some((key, value)) = enforcement.launch_environment() {
            environment.insert(key.to_owned(), value.to_owned());
        }
        Ok(())
    }

    /// The provider named in this profile's Codex configuration, if any.
    /// Always `None` for another harness, or when Codex uses its default.
    pub fn codex_provider(&self) -> Result<Option<CodexProvider>> {
        if self.kind != HarnessKind::Codex {
            return Ok(None);
        }
        crate::codex_provider::codex_provider(&self.home, self.codex_profile.as_deref())
    }

    /// The service this profile's harness sends model requests to.
    pub fn model_service(&self) -> Result<ModelService> {
        if let Some(service) = ModelService::of_harness(self.kind) {
            return Ok(service);
        }
        Ok(match self.codex_provider()? {
            None => ModelService::CodexBuiltIn(BuiltInCodexProvider::OpenAi),
            Some(provider) => match provider.definition {
                CodexProviderDefinition::BuiltIn(built_in) => ModelService::CodexBuiltIn(built_in),
                CodexProviderDefinition::Custom(custom) => {
                    ModelService::CodexCustom(normalized_base_url(&custom.base_url))
                }
            },
        })
    }

    /// The Codex configuration this profile runs with, as staged into every
    /// session home. `None` for another harness, or when there is none.
    pub fn codex_config(&self) -> Result<Option<String>> {
        if self.kind != HarnessKind::Codex {
            return Ok(None);
        }
        crate::codex_provider::effective_config(&self.home, self.codex_profile.as_deref())
    }

    /// How this profile's Codex configuration is named in messages.
    pub fn describe_codex_config(&self) -> String {
        crate::codex_provider::describe_config(&self.home, self.codex_profile.as_deref())
    }

    /// How this profile proves it may talk to its service.
    ///
    /// `ApiKey` means the key is supplied through the named environment
    /// variable from the profile's `environment` map, so there is no
    /// interactive login and no credential file to sync or expire. Bedrock
    /// uses the AWS credential chain; local built-in providers need no login.
    /// `InlineApiKey` is a custom provider that writes its key into its own
    /// `config.toml`; that file is copied into the staged home, so the profile
    /// is just as set up as an `env_key` one and needs no interactive login.
    pub fn auth_scheme(&self) -> AuthScheme {
        if self.kind.keeps_logins_in_database() {
            return AuthScheme::NativeLoginStore;
        }
        if let Some(env_key) = self.kind.api_key_variable() {
            return AuthScheme::ApiKey {
                env_key: env_key.to_owned(),
            };
        }
        if self.kind == HarnessKind::Claude
            && crate::credentials::claude_environment_auth(self.environment.resolved())
                == Some(crate::credentials::ClaudeEnvironmentAuth::Bedrock)
        {
            return AuthScheme::AwsCredentialChain;
        }
        match self.codex_provider() {
            Ok(Some(provider)) if provider.uses_aws_credentials() => AuthScheme::AwsCredentialChain,
            Ok(Some(provider)) if provider.needs_no_authentication() => {
                AuthScheme::NoAuthentication
            }
            Ok(Some(provider)) => match provider.custom() {
                // A custom provider names its key either in an environment
                // variable (`env_key`) or inline in its own `config.toml`
                // (`experimental_bearer_token`); either way there is no
                // interactive login and no credential file to sync or expire.
                Some(custom) => match custom.key() {
                    Some(crate::codex_provider::CodexProviderKey::EnvKey(env_key)) => {
                        AuthScheme::ApiKey {
                            env_key: env_key.to_owned(),
                        }
                    }
                    Some(crate::codex_provider::CodexProviderKey::Inline(_)) => {
                        AuthScheme::InlineApiKey
                    }
                    None => AuthScheme::NativeLogin,
                },
                // The built-in OpenAI provider uses Codex's own login.
                None => AuthScheme::NativeLogin,
            },
            // An unreadable or malformed home is reported where it is read
            // (`ensure_ready`, staging, doctor), not silently here.
            Ok(None) | Err(_) => AuthScheme::NativeLogin,
        }
    }

    /// The API key this Codex profile's custom provider authenticates with,
    /// from the environment variable it names (`env_key`) or the token it
    /// writes into its own `config.toml` (`experimental_bearer_token`).
    ///
    /// `None` when the profile is not a Codex custom-provider profile, or when
    /// it names an `env_key` whose variable has no value. [`Self::ensure_ready`]
    /// reports the missing variable before anything stages the profile.
    pub fn codex_provider_api_key(&self) -> Option<String> {
        let provider = self.codex_provider().ok().flatten()?;
        self.codex_provider_api_key_from(&provider)
    }

    fn codex_provider_api_key_from(&self, provider: &CodexProvider) -> Option<String> {
        match provider.custom()?.key()? {
            crate::codex_provider::CodexProviderKey::EnvKey(env_key) => {
                self.environment.get(env_key).cloned()
            }
            crate::codex_provider::CodexProviderKey::Inline(token) => Some(token.to_owned()),
        }
    }

    /// The file inside this profile's home that proves it is authenticated.
    /// An API-key profile is proven by its Codex `config.toml`, whether the key
    /// lives in the profile environment or inline in that file. A login kept
    /// in the harness's database ([`AuthScheme::NativeLoginStore`]) has no
    /// such file in the profile home; this names where a staged home carries
    /// it.
    pub fn authentication_marker(&self) -> PathBuf {
        match self.auth_scheme() {
            // A harness that reads its key from its environment keeps no file
            // that proves it; its kind's marker names where one would be.
            AuthScheme::ApiKey { .. } if self.kind.api_key_variable().is_some() => {
                harness_authentication_marker(self.kind, &self.home)
            }
            AuthScheme::ApiKey { .. }
            | AuthScheme::InlineApiKey
            | AuthScheme::AwsCredentialChain
            | AuthScheme::NoAuthentication => self.home.join("config.toml"),
            AuthScheme::NativeLogin | AuthScheme::NativeLoginStore => {
                harness_authentication_marker(self.kind, &self.home)
            }
        }
    }

    /// See [`crate::credentials::credential_freshness`]. An API key does not
    /// expire or refresh, so it orders no copies.
    pub fn credential_freshness(&self, bytes: &[u8]) -> Option<i64> {
        match self.auth_scheme() {
            AuthScheme::ApiKey { .. }
            | AuthScheme::InlineApiKey
            | AuthScheme::AwsCredentialChain
            | AuthScheme::NoAuthentication
            | AuthScheme::NativeLoginStore => None,
            AuthScheme::NativeLogin => crate::credentials::credential_freshness(self.kind, bytes),
        }
    }

    /// See [`crate::credentials::credential_expiry`]. An API key has no expiry.
    pub fn credential_expiry(&self, bytes: &[u8]) -> Option<i64> {
        match self.auth_scheme() {
            AuthScheme::ApiKey { .. }
            | AuthScheme::InlineApiKey
            | AuthScheme::AwsCredentialChain
            | AuthScheme::NoAuthentication
            | AuthScheme::NativeLoginStore => None,
            AuthScheme::NativeLogin => crate::credentials::credential_expiry(self.kind, bytes),
        }
    }

    pub(super) fn validate(&self, id: &str) -> Result<()> {
        validate_id("profile", id)?;
        if self.kind.nested_home() {
            let leaf = self.kind.product_leaf();
            let name = self.kind.display_name();
            if self.home.file_name().is_none_or(|part| part != leaf) {
                bail!(
                    "{name} profile {id:?} home must end in /{leaf} (its XDG configuration directory)"
                );
            }
            if self.environment.contains_key("XDG_DATA_HOME") {
                bail!("{name} profile {id:?} must not override its managed XDG_DATA_HOME");
            }
        }
        if self.home.as_os_str().is_empty() {
            bail!("profile {id:?} has an empty home path");
        }
        // The entries as written, so one whose reference did not resolve is
        // checked too.
        let environment = self.environment.sources();
        if environment
            .keys()
            .any(|key| key.trim().is_empty() || key.contains('='))
        {
            bail!("profile {id:?} contains an invalid environment variable name");
        }
        if environment.contains_key(self.kind.home_env()) {
            bail!(
                "profile {id:?} must use `home`, not override {} in `environment`",
                self.kind.home_env()
            );
        }
        for (name, source) in self.kind.launch_owned_environment() {
            if environment.contains_key(*name) {
                bail!("profile {id:?} must not set {name} in `environment`; {source}");
            }
        }
        if self
            .context_window_bytes
            .is_some_and(|bytes| bytes < 32 * 1024)
        {
            bail!("profile {id:?}: `context_window_bytes` must be at least 32768");
        }
        if let Some(name) = self.codex_profile.as_deref() {
            if self.kind != HarnessKind::Codex {
                bail!("profile {id:?}: `codex_profile` applies only to a Codex profile");
            }
            if !crate::codex_provider::is_overlay_name(name) {
                bail!(
                    "profile {id:?}: `codex_profile` {name:?} must be a plain name of ASCII letters, digits, '-' or '_', naming <home>/<name>{}",
                    crate::codex_provider::OVERLAY_SUFFIX
                );
            }
        }
        if let Some(reviewer) = self.guardian_review_model.as_deref() {
            if reviewer.trim().is_empty() {
                bail!(
                    "profile {id:?}: `guardian_review_model` must be {GUARDIAN_REVIEW_NEWEST_FLASH:?}, {GUARDIAN_REVIEW_SESSION:?}, or a model slug from the provider's catalog"
                );
            }
            // Whether a Codex profile names a custom provider is up to its
            // home, which `ensure_ready` reads; another harness never does.
            if self.kind != HarnessKind::Codex {
                bail!(
                    "profile {id:?}: `guardian_review_model` applies only to a Codex profile whose config.toml names a custom model provider, because Mjolnir generates the model catalog only for those"
                );
            }
        }
        if self.claude_permission_mode.is_some() && self.kind != HarnessKind::Claude {
            bail!("profile {id:?}: `claude_permission_mode` applies only to a Claude profile");
        }
        if !self.third_party_models && self.kind != HarnessKind::Antigravity {
            bail!("profile {id:?}: `third_party_models` applies only to an Antigravity profile");
        }
        if let Some(aws) = &self.aws {
            aws.validate(id)?;
        }
        Ok(())
    }

    /// The Antigravity quota pools this profile uses; empty for other harnesses.
    pub fn antigravity_pools(&self) -> Vec<AntigravityQuotaPool> {
        if self.kind != HarnessKind::Antigravity {
            return Vec::new();
        }
        AntigravityQuotaPool::ALL
            .into_iter()
            .filter(|pool| self.third_party_models || *pool != AntigravityQuotaPool::Claude)
            .collect()
    }

    /// The single interpretation of `models` and `third_party_models` that
    /// catalogues, pickers and model refusals share.
    pub fn model_offer(&self) -> ModelOffer {
        ModelOffer {
            models: self.models.clone(),
            excluded_scopes: if self.kind == HarnessKind::Antigravity && !self.third_party_models {
                vec![AntigravityQuotaPool::Claude.model_scope().to_owned()]
            } else {
                Vec::new()
            },
        }
    }

    /// Supply the provider keys this profile's harness reads from its
    /// environment from the environment Mjolnir runs in, as the standalone
    /// harness reads them from its own, unless `environment` sets them.
    /// Workers start harnesses with a cleared environment, so without this an
    /// exported key never reaches the harness. Done once as the configuration
    /// is read, exactly when `{ from_env = ... }` entries resolve.
    ///
    /// For Codex that is the variable its custom provider names (`env_key`),
    /// and for a harness without a login its own key variable
    /// ([`HarnessKind::api_key_variable`]); [`Self::ensure_ready`] reports
    /// either when neither supplies it. For OpenCode it is every provider key
    /// variable OpenCode reads and every variable its configuration
    /// substitutes as `{env:NAME}`.
    pub fn inherit_provider_key(&mut self) {
        // A projection reads no files, and a malformed home is reported by
        // `ensure_ready`.
        if !super::secrets::resolves_values() {
            return;
        }
        if self.kind == HarnessKind::Dsh {
            self.resolve_dsh_key();
            return;
        }
        if let Some(env_key) = self.kind.api_key_variable() {
            self.environment.inherit(env_key);
            return;
        }
        if self.kind == HarnessKind::OpenCode {
            let OpenCodeEnvironment { keys, references } = OpenCodeEnvironment::read(&self.home);
            for name in keys.iter().chain(&references) {
                self.environment.inherit(name);
            }
            return;
        }
        if let Ok(Some(provider)) = self.codex_provider()
            && let Some(env_key) = provider
                .custom()
                .and_then(|custom| custom.env_key.as_deref())
        {
            self.environment.inherit(env_key);
        }
    }

    /// Decide the key a DSH profile authenticates with, first found wins: the
    /// key saved in DSH itself (its home's `.credentials.yaml`), the one in
    /// the environment Mjolnir started with, the one in the DSH home's
    /// `.env`, and last the profile's own `environment` entry, such as a
    /// secret from `secrets.toml`. The first three are DSH's own order, so a
    /// session uses the key the person's `dsh` uses.
    fn resolve_dsh_key(&mut self) {
        let Some(env_key) = self.kind.api_key_variable() else {
            return;
        };
        let home =
            crate::path_input::expand_local(&self.home).unwrap_or_else(|_| self.home.clone());
        // A DSH file Mjolnir cannot use keeps a lower source usable: the
        // session sends only the key, so DSH's own refusal of the file does
        // not stop it. It is the reason when no source has a key.
        let mut problems = Vec::new();
        let mut usable = |found: Result<Option<String>>| match found {
            Ok(key) => key.filter(|key| !key.trim().is_empty()),
            Err(error) => {
                problems.push(format!("{error:#}"));
                None
            }
        };
        let stored = super::dsh_credentials::stored(&home, env_key);
        let account_signed_in = stored.as_ref().is_ok_and(|stored| stored.account_signed_in);
        let key = usable(stored.map(|stored| stored.api_key))
            .or_else(|| usable(Ok(super::secrets::Environment::from_process(env_key))))
            .or_else(|| usable(super::dsh_credentials::dotenv(&home, env_key)));
        if !problems.is_empty() {
            tracing::warn!(home = %home.display(), "DSH credentials: {}", problems.join("; "));
        }
        if let Some(key) = key {
            self.environment.supply(env_key, key);
            return;
        }
        if self.supplies_api_key(env_key) {
            return;
        }
        if account_signed_in {
            problems.push(format!(
                "DSH in {} is signed in to a DeepSeek account but holds no API key; dsh-acp authenticates only with an API key, so save one in DSH's Models settings, or export {env_key} and run `mj daemon restart`",
                home.display()
            ));
        }
        if !problems.is_empty() {
            self.environment.refuse(env_key, problems.join("; "));
        }
    }

    /// The provider keys this OpenCode profile's environment supplies, by
    /// variable name. OpenCode signs in to a provider with any of them
    /// without a stored login, and prefers a stored login when it has both.
    /// Empty for another harness.
    pub fn opencode_environment_logins(&self) -> Vec<String> {
        if self.kind != HarnessKind::OpenCode {
            return Vec::new();
        }
        // OpenCode tests each variable for truth, so an empty one is unset.
        OpenCodeEnvironment::read(&self.home)
            .keys
            .into_iter()
            .filter(|name| {
                self.environment
                    .get(name)
                    .is_some_and(|value| !value.is_empty())
            })
            .collect()
    }

    /// Whether this profile's environment gives the API key variable `env_key`
    /// a value. A blank value is no key.
    pub fn supplies_api_key(&self, env_key: &str) -> bool {
        self.environment
            .get(env_key)
            .is_some_and(|value| !value.trim().is_empty())
    }

    /// Whether a harness can start from this profile: every environment
    /// reference resolved, the harness home's own configuration readable, the
    /// credential that configuration names supplied, and the home's
    /// instruction file one the harness can receive.
    ///
    /// These depend on files and variables outside Mjolnir's config.toml, so
    /// they are not part of [`Config::validate`](super::Config::validate): a
    /// profile that fails here is unusable, while the configuration, the
    /// daemon and every other profile keep working. Everything that starts a
    /// harness from a profile asks this first, and `mj doctor` reports it.
    ///
    /// The failure is a precondition refusal: the person fixes it, so it
    /// travels to the client as the reason rather than as an internal error.
    pub fn ensure_ready(&self, id: &str) -> Result<()> {
        let ready = || -> Result<()> {
            self.environment.ensure_resolved()?;
            let provider = self.codex_provider()?;
            let api_key = match self.kind.api_key_variable() {
                Some(env_key) => Some((self.kind.display_name().to_owned(), env_key)),
                None => provider
                    .as_ref()
                    .and_then(|provider| provider.custom())
                    .and_then(|custom| custom.env_key.as_deref())
                    .map(|env_key| (self.describe_codex_config(), env_key)),
            };
            if let Some((source, env_key)) = api_key
                && !self.supplies_api_key(env_key)
            {
                if self.kind == HarnessKind::Dsh {
                    bail!(
                        "DSH authenticates with {env_key}, which is found neither in DSH's own credentials ({}), the environment Mjolnir started with, {}, nor under [profiles.{id}.environment]; save a key in DSH, export {env_key} and run `mj daemon restart`, or put it in secrets.toml and add `{env_key} = {{ from_secret = \"{env_key}\" }}` under [profiles.{id}.environment]",
                        self.home
                            .join(super::dsh_credentials::CREDENTIALS_FILE)
                            .display(),
                        self.home
                            .join(super::dsh_credentials::DOTENV_FILE)
                            .display(),
                    );
                }
                bail!(
                    "{source} authenticates with {env_key}, which is set neither in the environment Mjolnir started with nor under [profiles.{id}.environment]; export {env_key} and run `mj daemon restart`, or put it in secrets.toml and add `{env_key} = {{ from_secret = \"{env_key}\" }}` under [profiles.{id}.environment]"
                );
            }
            if self.guardian_review_model.is_some()
                && provider
                    .as_ref()
                    .is_none_or(|provider| provider.custom().is_none())
            {
                bail!(
                    "`guardian_review_model` applies only to a Codex profile whose {} names a custom model provider, because Mjolnir generates the model catalog only for those",
                    self.describe_codex_config()
                );
            }
            self.ensure_instructions_deliverable(None)?;
            self.ensure_dsh_profile_patch_valid()
        };
        ready().map_err(|error| profile_refusal(id, &error))
    }

    /// dsh-acp aborts startup on a malformed SDK profile patch, with an error
    /// only its stderr carries. Parse it here so the person is told which
    /// file and line to fix.
    fn ensure_dsh_profile_patch_valid(&self) -> Result<()> {
        if self.kind != HarnessKind::Dsh {
            return Ok(());
        }
        let home =
            crate::path_input::expand_local(&self.home).unwrap_or_else(|_| self.home.clone());
        let path = home.join(crate::harness_runtime::DSH_SDK_PROFILE_PATCH_PATH);
        let unreadable = |error: std::io::Error| {
            anyhow::anyhow!(
                "read DSH profile patch {}: {error}; fix the file's permissions or contents",
                path.display()
            )
        };
        // Look before reading: opening a FIFO would wait for a writer.
        match std::fs::metadata(&path) {
            Ok(metadata) if metadata.is_file() => {}
            Ok(_) => bail!(
                "DSH profile patch {} is not a regular file; replace it with a regular YAML file",
                path.display()
            ),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(error) => return Err(unreadable(error)),
        }
        let text = match std::fs::read_to_string(&path) {
            Ok(text) => text,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(error) => return Err(unreadable(error)),
        };
        if let Err(error) = yaml_rust2::YamlLoader::load_from_str(&text) {
            bail!(
                "DSH profile patch {} is not valid YAML at line {}, column {}: {}; fix the profile configuration",
                path.display(),
                error.marker().line(),
                error.marker().col() + 1,
                error.info()
            );
        }
        Ok(())
    }

    /// Refuse a session whose harness cannot receive the instruction file
    /// staged for it in `staged`. That file is the profile's own file
    /// followed by any notes Mjolnir adds for the session, such as the one
    /// describing a disposable container, so it can be refused when the
    /// profile's file alone, which [`Self::ensure_ready`] checks, is not. The
    /// refusal names the profile's file, the one the person edits, and is the
    /// same kind of refusal.
    pub fn ensure_staged_instructions_deliverable(&self, id: &str, staged: &Path) -> Result<()> {
        self.ensure_instructions_deliverable(Some(staged))
            .map_err(|error| profile_refusal(id, &error))
    }

    /// dsh-acp limits each instruction file it reads
    /// ([`crate::harness_runtime::UndeliverableDshInstructions`]); every
    /// other harness owns its instruction-file validation.
    fn ensure_instructions_deliverable(&self, staged: Option<&Path>) -> Result<()> {
        use crate::harness_runtime::{DSH_ACP_INSTRUCTIONS_LIMIT, UndeliverableDshInstructions};
        if self.kind != HarnessKind::Dsh {
            return Ok(());
        }
        let name = self.kind.agent_instructions_file();
        let own = self.home.join(name);
        let checked = staged.map_or_else(|| own.clone(), |staged| staged.join(name));
        let problem = crate::harness_runtime::undeliverable_dsh_instructions(&checked)
            .with_context(|| format!("read {}", checked.display()))?;
        let own_text = own.display();
        match problem {
            None => Ok(()),
            Some(UndeliverableDshInstructions::NotRegularFile) => bail!(
                "{own_text} is not a regular file, but dsh-acp accepts instructions only from a regular AGENTS.md. Replace it with a regular file."
            ),
            Some(UndeliverableDshInstructions::NotUtf8 { line }) => bail!(
                "{own_text} is not UTF-8 text (line {line} has the first byte that is not), but dsh-acp accepts only UTF-8 instructions. Save the file as UTF-8."
            ),
            Some(UndeliverableDshInstructions::TooLong { bytes }) => {
                let limit = DSH_ACP_INSTRUCTIONS_LIMIT as u64;
                let own_bytes = std::fs::metadata(&own).map_or(0, |metadata| metadata.len());
                let size = match bytes.saturating_sub(own_bytes) {
                    0 => format!("{own_text} is {bytes} bytes"),
                    added => format!(
                        "{own_text} is {own_bytes} bytes, and with the {added} bytes Mjolnir adds to describe this session's environment, DSH's instructions would be {bytes} bytes"
                    ),
                };
                let excess = match bytes - limit {
                    1 => "1 byte".to_owned(),
                    excess => format!("{excess} bytes"),
                };
                bail!(
                    "{size}, but dsh-acp loads at most {limit} bytes from each instruction file. Shorten the file by at least {excess}."
                )
            }
        }
    }
}

/// A profile that cannot start, as the reason its client is given.
fn profile_refusal(id: &str, error: &anyhow::Error) -> anyhow::Error {
    crate::refusal::Refusal::precondition(format!("profile {id:?}: {error:#}")).into()
}

/// The service a profile's harness sends model requests to, as far as
/// Mjolnir tells services apart.
///
/// A native conversation can continue under another profile only on the same
/// service. A Codex thread recorded against OpenAI holds items that only
/// OpenAI interprets, such as encrypted reasoning, and names models that
/// another provider does not offer.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ModelService {
    /// The harness's own service. Mjolnir does not tell services apart within
    /// a harness other than Codex.
    Harness(HarnessKind),
    /// One of Codex's built-in providers. A profile that names no
    /// `model_provider` uses OpenAI.
    CodexBuiltIn(BuiltInCodexProvider),
    /// A Codex custom provider, identified by its base URL. The table name
    /// is each profile's own choice, so two profiles can call one service by
    /// different names.
    CodexCustom(String),
}

impl ModelService {
    /// The service every profile of `kind` uses, when the harness alone
    /// decides it. `None` for Codex, whose profiles each choose a provider.
    pub fn of_harness(kind: HarnessKind) -> Option<Self> {
        (kind != HarnessKind::Codex).then_some(Self::Harness(kind))
    }
}

/// A base URL in the form `url` writes it, without a trailing slash, so
/// spelling differences in the host or a final `/` do not name a different
/// service. Text that is not a URL is compared as written.
fn normalized_base_url(base_url: &str) -> String {
    url::Url::parse(base_url)
        .map_or_else(|_| base_url.to_owned(), |url| url.to_string())
        .trim_end_matches('/')
        .to_owned()
}

/// How a profile proves it may talk to its service.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum AuthScheme {
    /// The harness's own login writes a credential file into the profile home.
    NativeLogin,
    /// The harness's own login keeps its credentials in the harness's own
    /// database, beside the session history in the same file
    /// ([`HarnessKind::keeps_logins_in_database`]). Staging exports them into
    /// each session home, where every launch imports them; the credential
    /// sync pushes a changed export, and the session reloads to import it. A
    /// session's copy is never pulled back.
    NativeLoginStore,
    /// A long-lived API key supplied through this environment variable.
    ApiKey { env_key: String },
    /// A long-lived API key written into the profile's own harness
    /// configuration file, so the staged home carries it.
    InlineApiKey,
    /// The harness obtains AWS credentials from its configured AWS provider chain.
    AwsCredentialChain,
    /// A built-in local provider does not require credentials.
    NoAuthentication,
}

impl AuthScheme {
    pub const fn is_api_key(&self) -> bool {
        matches!(self, Self::ApiKey { .. } | Self::InlineApiKey)
    }

    /// Whether this profile uses the harness's own login file.
    pub const fn uses_native_login_file(&self) -> bool {
        matches!(self, Self::NativeLogin)
    }

    /// Whether the credential sync exchanges this profile's login with its
    /// sessions: a login file both ways, a login database by push.
    pub const fn syncs_login(&self) -> bool {
        matches!(self, Self::NativeLogin | Self::NativeLoginStore)
    }
}

/// The provider key variables the pinned OpenCode reads from its environment:
/// the `env` lists of its bundled models.dev catalog and the variables its
/// built-in plugins register. `scripts/generate-opencode-provider-environment.py`
/// generates it from OpenCode's source when the pin changes.
const OPENCODE_PROVIDER_ENVIRONMENT: &str =
    include_str!("../../assets/opencode-provider-environment.txt");

/// What an OpenCode home reads from its environment, as OpenCode 2 does.
///
/// OpenCode signs in to a provider when one of the provider's key variables
/// is set: those the pinned OpenCode names, and those a provider in the home's
/// own configuration lists under `env`. Its configuration also substitutes
/// `{env:NAME}` anywhere in its text. It reads `opencode.json` and
/// `opencode.jsonc` from its configuration directory and skips, with a
/// warning, a file that is unreadable or not valid JSONC; so does this.
#[derive(Debug)]
struct OpenCodeEnvironment {
    /// The variables OpenCode accepts as a provider's key.
    keys: BTreeSet<String>,
    /// The variables the configuration substitutes.
    references: BTreeSet<String>,
}

// OpenCode uses JSONC with comments and trailing commas, not JavaScript.
fn opencode_configuration(text: &str) -> Option<serde_json::Value> {
    let options = jsonc_parser::ParseOptions {
        allow_comments: true,
        allow_trailing_commas: true,
        allow_loose_object_property_names: false,
        allow_missing_commas: false,
        allow_single_quoted_strings: false,
        allow_hexadecimal_numbers: false,
        allow_unary_plus_numbers: false,
        allow_bare_decimal_point_numbers: false,
        allow_non_finite_numbers: false,
        allow_extended_string_escapes: false,
    };
    jsonc_parser::parse_to_serde_value(text, &options).ok()
}

impl OpenCodeEnvironment {
    fn read(home: &Path) -> Self {
        let mut environment = Self {
            keys: OPENCODE_PROVIDER_ENVIRONMENT
                .lines()
                .filter(|line| !line.is_empty() && !line.starts_with('#'))
                .map(str::to_owned)
                .collect(),
            references: BTreeSet::new(),
        };
        for name in ["opencode.json", "opencode.jsonc"] {
            if let Ok(text) = std::fs::read_to_string(home.join(name)) {
                environment.add_configuration(&text);
            }
        }
        environment
    }

    fn add_configuration(&mut self, text: &str) {
        let Some(configuration) = opencode_configuration(text) else {
            return;
        };
        static REFERENCE: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
            regex::Regex::new(r"\{env:([^}]+)\}").expect("the {env:NAME} pattern is valid")
        });
        self.references.extend(
            REFERENCE
                .captures_iter(text)
                .map(|reference| reference[1].to_owned()),
        );
        let providers = configuration
            .get("provider")
            .and_then(serde_json::Value::as_object);
        for provider in providers
            .into_iter()
            .flat_map(|providers| providers.values())
        {
            let names = provider.get("env").and_then(serde_json::Value::as_array);
            self.keys.extend(
                names
                    .into_iter()
                    .flatten()
                    .filter_map(serde_json::Value::as_str)
                    .map(str::to_owned),
            );
        }
    }
}

/// The variables through which Codex takes a credential other than its own
/// login file, or sends its requests somewhere other than OpenAI.
///
/// Read from the versions Mjolnir pins (codex-acp 1.13.2 with codex 0.156.1):
/// the bridge's API-key login reads `CODEX_API_KEY` and then `OPENAI_API_KEY`;
/// the codex binary lists `OPENAI_API_KEY`, `CODEX_API_KEY` and
/// `CODEX_ACCESS_TOKEN` as the variables it accepts in place of `auth.json`;
/// and `OPENAI_BASE_URL` sets the address of Codex's built-in OpenAI provider.
pub const CODEX_CREDENTIAL_ENVIRONMENT: [&str; 4] = [
    "CODEX_ACCESS_TOKEN",
    "CODEX_API_KEY",
    "OPENAI_API_KEY",
    "OPENAI_BASE_URL",
];

/// How a Codex profile that talks to OpenAI itself signs in.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CodexLogin {
    /// A ChatGPT account: an OAuth grant in `auth.json` that Codex refreshes.
    ChatGpt,
    /// An OpenAI API key that `codex login --with-api-key` stored in
    /// `auth.json`.
    ApiKey,
}

impl HarnessProfile {
    /// How this profile signs in to OpenAI. `None` for another harness and for
    /// providers that do not use Codex's own OpenAI login.
    ///
    /// Codex records the choice as `auth_mode` in `auth.json`: `"apikey"`
    /// after `codex login --with-api-key` and `"chatgpt"` after a ChatGPT
    /// login. A missing file leaves the target free to supply credentials.
    /// An unreadable or unrecognized file still protects a possible ChatGPT
    /// login from inherited API credentials.
    pub fn codex_login(&self) -> Option<CodexLogin> {
        if self.kind != HarnessKind::Codex
            || self
                .codex_provider()
                .ok()
                .flatten()
                .is_some_and(|provider| !provider.uses_codex_login())
        {
            return None;
        }
        use crate::credentials::custody_machine::{LoginFile, codex_login_from_file};
        let bytes = match std::fs::read(harness_authentication_marker(self.kind, &self.home)) {
            Ok(bytes) => bytes,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                return codex_login_from_file(LoginFile::Absent);
            }
            Err(_) => return codex_login_from_file(LoginFile::Unreadable),
        };
        let auth_mode = serde_json::from_slice::<serde_json::Value>(&bytes)
            .ok()
            .and_then(|login| login.get("auth_mode")?.as_str().map(str::to_owned));
        codex_login_from_file(LoginFile::Present {
            auth_mode: auth_mode.as_deref(),
        })
    }

    /// Remove from `environment` every variable this profile's harness must
    /// never see, and return the names of all such variables, present or not.
    ///
    /// A Codex profile that signs in with ChatGPT, or selects a built-in
    /// provider that does not use OpenAI credentials, must not inherit an API
    /// key from its environment. The names travel in the launch description
    /// as well, because the worker adds the target's own login environment
    /// later and has to remove them from that too.
    pub fn exclude_harness_environment(
        &self,
        environment: &mut BTreeMap<String, String>,
    ) -> Vec<String> {
        let built_in_without_openai_auth = self
            .codex_provider()
            .ok()
            .flatten()
            .and_then(|provider| provider.built_in())
            .is_some_and(|provider| !provider.uses_codex_login());
        if self.codex_login() != Some(CodexLogin::ChatGpt) && !built_in_without_openai_auth {
            return Vec::new();
        }
        CODEX_CREDENTIAL_ENVIRONMENT
            .iter()
            .map(|name| {
                environment.remove(*name);
                (*name).to_owned()
            })
            .collect()
    }

    /// Whether this profile's native login file is missing on disk when it is
    /// required to launch a session.
    ///
    /// Codex `AuthScheme::NativeLogin` profiles require `auth.json` at launch
    /// unless an accepted API-key/token environment variable is supplied.
    pub fn missing_native_login_reason(&self, id: &str) -> Option<String> {
        if self.kind != HarnessKind::Codex {
            return None;
        }
        const CODEX_ENV_AUTH_VARS: [&str; 3] =
            ["CODEX_ACCESS_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY"];
        let custody = crate::credentials::custody_machine::copied_login_custody(
            self.kind,
            (&self.auth_scheme()).into(),
        );
        if !crate::credentials::custody_machine::native_login_missing(
            custody,
            self.authentication_marker().is_file(),
            CODEX_ENV_AUTH_VARS
                .iter()
                .any(|name| self.supplies_api_key(name)),
        ) {
            return None;
        }
        Some(format!(
            "Codex login file auth.json is missing; run `mj login --profile {id}`"
        ))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::harness_runtime::pin;

    /// The provider keys are OpenCode's own list, so they must come from the
    /// version Mjolnir runs.
    #[test]
    fn opencode_provider_environment_was_generated_from_the_pinned_opencode() {
        let header = OPENCODE_PROVIDER_ENVIRONMENT
            .lines()
            .next()
            .unwrap_or_default();
        assert!(
            header.starts_with(&format!(
                "# OpenCode {}:",
                crate::harness_runtime::OPENCODE_VERSION
            )),
            "regenerate mj-core/assets/opencode-provider-environment.txt with scripts/generate-opencode-provider-environment.py for the pinned OpenCode; it starts {header:?}"
        );
    }

    // Hard-won: 07c1bee37: cached Muse efforts survived the managed harness upgrade.
    #[test]
    fn a_managed_harness_upgrade_invalidates_discovered_capabilities() {
        let profile = HarnessProfile {
            environment: Environment::default(),
            legacy_subagents: None,
            ..HarnessProfile::new(HarnessKind::Muse, PathBuf::from("/profiles/muse"))
        };
        let inputs = profile.discovery_inputs();
        assert_eq!(inputs.managed_install, pin(HarnessKind::Muse).install_id);
        assert_eq!(
            profile.capabilities_key("muse"),
            inputs.capabilities_key("muse", true)
        );
        let mut upgraded = inputs.clone();
        upgraded.managed_install = "muse-acp-next_muse-next";
        assert_ne!(
            inputs.capabilities_key("muse", true),
            upgraded.capabilities_key("muse", true),
            "a new managed installation advertises new models and efforts"
        );
    }
}
