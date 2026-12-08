//! Harness credential interpretation and convergence.
//!
//! Hel clones a profile's harness credentials into every session's isolated
//! home. Rotating OAuth refresh tokens make those copies diverge: the first
//! copy to refresh invalidates the grant every other copy still holds. This
//! module owns the one interpretation of credential files Hel has, plus the
//! background service that reconciles the controller-side canonical copy with
//! each live session's copy in both directions.
//!
//! The same reconcile loop also pushes each profile's synced skills trees
//! (see `skills`) into live sessions. Skills are not secrets and do not
//! rotate, so they converge in one direction only: the canonical home wins.
//!
//! Credential bytes travel only in worker request and response frames. They
//! never enter the durable event stream or a checkpoint archive. Fingerprints
//! and freshness timestamps are not secret and may appear in logs.

pub mod custody_machine;
mod delivery_machine;
mod locking;
pub use delivery_machine::{
    CompletionFacts, CurrentTarget, Deferral, DeliveryChange, EntryUpdate, IntentFacts, LoginEnd,
    LoginReply, LoginStep, LoginView, PinnedReading, RecordFacts, RefusalEvidence, RetryDecision,
    RetryFacts, Stamped, TargetAdmission, TargetFacts, delivery_entry_update, desired_login,
    locked_evidence, login_step, ownerless_admission, refusal_verdict, retry_intent, retry_owner,
    session_admission, session_copy_action, target_admission,
};
mod refresh_machine;
pub use locking::{
    CLAUDE_REFRESH_LOCK_WAIT, CredentialInstall, CredentialWriteGuard,
    install_credentials_if_newer, install_session_credentials,
};
pub use refresh_machine::{
    Admission, CLAUDE_GRANT_REFRESH_LEAD, DeferReason, GrantFacts, InstallOutcome, InstallPolicy,
    LockSpec, LockStep, LockWait, NativeLocking, RefreshDecision, RefreshRule, Refusal,
    RenewalState, exchange_renewed, install_outcome, lock_slot, needs_grant_task, refresh_decision,
    refresh_due_at, refresh_token_fingerprint, renewal_wake,
};

use crate::hex::lower_hex;
use std::collections::{BTreeMap, BTreeSet, HashMap, VecDeque};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use agent_client_protocol::v1::schema::{ContentBlock, SessionUpdate};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use tokio::sync::{mpsc, watch};

use crate::config::{AuthScheme, HarnessKind, HarnessProfile, harness_authentication_marker};
use crate::diagnostic::TurnDiagnostic;
use crate::regular_file::RegularFile;
use crate::relay::{RelayCommandOutcome, RelayEvent, RelayObservation};
use crate::targets::CommandSpec;

/// Credential files are small JSON or YAML documents. The cap keeps a hostile or
/// corrupt worker from making the controller buffer an arbitrary payload.
pub const MAX_CREDENTIAL_BYTES: usize = 1024 * 1024;

/// GitHub tokens are opaque but small. Keeping a separate, tight bound avoids
/// treating the live CLI credential as a general-purpose secret transport.
pub const MAX_GITHUB_TOKEN_BYTES: usize = 4 * 1024;

/// How often the coordinator reconciles every profile with its live sessions.
pub const SYNC_INTERVAL: Duration = Duration::from_secs(60);

pub fn credential_fingerprint(bytes: &[u8]) -> String {
    lower_hex(Sha256::digest(bytes))
}

/// How Claude is configured to authenticate outside its native login.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ClaudeEnvironmentAuth {
    Token(&'static str),
    Bedrock,
    ExternalProvider,
}

/// Whether a Claude Code boolean setting is on. Claude Code interprets the
/// trimmed value case-insensitively.
pub fn claude_environment_flag(
    environment: &std::collections::BTreeMap<String, String>,
    name: &str,
) -> bool {
    environment.get(name).is_some_and(|value| {
        matches!(
            value.trim().to_ascii_lowercase().as_str(),
            "1" | "true" | "yes" | "on"
        )
    })
}

pub fn claude_environment_auth(
    environment: &std::collections::BTreeMap<String, String>,
) -> Option<ClaudeEnvironmentAuth> {
    let enabled = |name| claude_environment_flag(environment, name);
    if enabled("CLAUDE_CODE_USE_BEDROCK") {
        return Some(ClaudeEnvironmentAuth::Bedrock);
    }
    if enabled("CLAUDE_CODE_USE_VERTEX") || enabled("CLAUDE_CODE_USE_FOUNDRY") {
        return Some(ClaudeEnvironmentAuth::ExternalProvider);
    }
    [
        CLAUDE_OAUTH_TOKEN_ENV,
        "ANTHROPIC_API_KEY",
        "ANTHROPIC_AUTH_TOKEN",
    ]
    .into_iter()
    .find(|&name| {
        environment
            .get(name)
            .is_some_and(|value| !value.trim().is_empty())
    })
    .map(ClaudeEnvironmentAuth::Token)
}

/// The staged OAuth login for a launch using native OAuth.
pub fn claude_oauth_login_path(
    environment: &std::collections::BTreeMap<String, String>,
) -> Option<PathBuf> {
    if claude_environment_auth(environment).is_some() {
        return None;
    }
    let home = Path::new(environment.get(HarnessKind::Claude.home_env())?);
    Some(crate::config::harness_authentication_marker(
        HarnessKind::Claude,
        home,
    ))
}

/// Identity of the access token itself. Stripping a refresh token or rewriting
/// the JSON cannot authorize recovery of a prompt that used the same login.
pub fn claude_access_token_fingerprint(bytes: &[u8]) -> Option<String> {
    let login: serde_json::Value = serde_json::from_slice(bytes).ok()?;
    let token = login.pointer("/claudeAiOauth/accessToken")?.as_str()?;
    (!token.is_empty()).then(|| credential_fingerprint(token.as_bytes()))
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubTokenSnapshot {
    pub present: bool,
    pub fingerprint: String,
}

impl GithubTokenSnapshot {
    pub fn absent() -> Self {
        Self {
            present: false,
            fingerprint: String::new(),
        }
    }

    pub fn of(token: &str) -> Self {
        Self {
            present: true,
            fingerprint: credential_fingerprint(token.as_bytes()),
        }
    }
}

/// One reading of an opaque single-line secret, shared by every token file Hel
/// stores so the limits and the rejections cannot drift apart.
pub(crate) fn validate_opaque_token<'a>(
    label: &str,
    limit: usize,
    bytes: &'a [u8],
) -> Result<&'a str> {
    if bytes.is_empty() {
        bail!("{label} is empty");
    }
    if bytes.len() > limit {
        bail!("{label} is above the {limit} byte limit");
    }
    let token = std::str::from_utf8(bytes)
        .with_context(|| format!("{label} is not valid UTF-8"))?
        .trim();
    if token.is_empty() || token.chars().any(char::is_whitespace) {
        bail!("{label} must be non-empty and contain no whitespace");
    }
    Ok(token)
}

/// A token file must be a real file. Following a symbolic link would let
/// whatever created it choose where the secret is read from or written to.
pub(crate) fn refuse_symlinked_token(label: &str, path: &Path) -> Result<()> {
    if std::fs::symlink_metadata(path).is_ok_and(|metadata| metadata.file_type().is_symlink()) {
        bail!("{label} destination {} is a symbolic link", path.display());
    }
    Ok(())
}

pub fn validate_github_token(bytes: &[u8]) -> Result<&str> {
    validate_opaque_token("GitHub token", MAX_GITHUB_TOKEN_BYTES, bytes)
}

pub fn read_github_token(path: &Path) -> Result<(GithubTokenSnapshot, Option<String>)> {
    refuse_symlinked_token("GitHub token", path)?;
    match crate::regular_file::read_regular_file(path)
        .with_context(|| format!("read GitHub token {}", path.display()))?
    {
        RegularFile::Bytes(bytes) => {
            let token = validate_github_token(&bytes)?.to_owned();
            Ok((GithubTokenSnapshot::of(&token), Some(token)))
        }
        RegularFile::Absent => Ok((GithubTokenSnapshot::absent(), None)),
        RegularFile::NotRegular => {
            bail!("GitHub token {} is not a regular file", path.display())
        }
    }
}

pub fn write_github_token(path: &Path, bytes: &[u8]) -> Result<GithubTokenSnapshot> {
    let token = validate_github_token(bytes)?;
    refuse_symlinked_token("GitHub token", path)?;
    let mut body = token.as_bytes().to_vec();
    body.push(b'\n');
    crate::config::atomic_write_existing(path, &body)?;
    Ok(GithubTokenSnapshot::of(token))
}

pub fn remove_github_token(path: &Path) -> Result<()> {
    refuse_symlinked_token("GitHub token", path)?;
    match std::fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => Err(error).with_context(|| format!("remove GitHub token {}", path.display())),
    }
}

/// Claude setup tokens are opaque and single-line, like the GitHub token.
pub const MAX_CLAUDE_OAUTH_TOKEN_BYTES: usize = 4 * 1024;

/// The variable Claude Code reads a long-lived OAuth token from. It takes
/// precedence over the `/login` credentials file and is honoured by the Agent
/// SDK, so a worker started with it never touches the rotating grant.
pub const CLAUDE_OAUTH_TOKEN_ENV: &str = "CLAUDE_CODE_OAUTH_TOKEN";

/// Where a profile's long-lived Claude setup token lives on the controller.
///
/// It sits beside the configuration rather than inside the profile home, so
/// profile staging never copies it into a session home or a container.
pub fn claude_oauth_token_path(profile_id: &str) -> PathBuf {
    crate::config::ConfigLayout::current()
        .profiles_dir()
        .join(profile_id)
        .join("claude-oauth-token")
}

pub fn validate_claude_oauth_token(bytes: &[u8]) -> Result<&str> {
    validate_opaque_token("Claude setup token", MAX_CLAUDE_OAUTH_TOKEN_BYTES, bytes)
}

/// The stored setup token, or `None` when the profile has none.
pub fn read_claude_oauth_token(path: &Path) -> Result<Option<String>> {
    refuse_symlinked_token("Claude setup token", path)?;
    match crate::regular_file::read_regular_file(path)
        .with_context(|| format!("read Claude setup token {}", path.display()))?
    {
        RegularFile::Bytes(bytes) => Ok(Some(validate_claude_oauth_token(&bytes)?.to_owned())),
        RegularFile::Absent => Ok(None),
        RegularFile::NotRegular => {
            bail!(
                "Claude setup token {} is not a regular file",
                path.display()
            )
        }
    }
}

pub fn write_claude_oauth_token(path: &Path, bytes: &[u8]) -> Result<()> {
    let token = validate_claude_oauth_token(bytes)?;
    refuse_symlinked_token("Claude setup token", path)?;
    let directory = path
        .parent()
        .filter(|parent| !parent.as_os_str().is_empty())
        .context("Claude setup token path has no directory")?;
    crate::config::create_directories_durably(directory, true)?;
    let mut body = token.as_bytes().to_vec();
    body.push(b'\n');
    crate::config::atomic_write_existing(path, &body)
}

/// Epoch milliseconds describing how current a credential copy is. Higher wins
/// when two copies of the same grant differ.
///
/// Key structure confirmed against real files on a developer machine:
/// * Claude `~/.claude/.credentials.json`: `{ "claudeAiOauth": { "accessToken",
///   "refreshToken", "expiresAt", "refreshTokenExpiresAt", "scopes",
///   "subscriptionType", "rateLimitTier" } }`. `expiresAt` is a 13-digit
///   number, so already epoch milliseconds.
/// * Codex `~/.codex/auth.json`: `{ "auth_mode", "tokens": { "access_token",
///   "refresh_token", "id_token", "account_id" }, "last_refresh" }`.
///   `last_refresh` is an RFC3339 string with fractional seconds and a `Z`
///   suffix.
/// * Kimi `~/.kimi-code/credentials/kimi-code.json`: `{ "access_token",
///   "refresh_token", "expires_at", "expires_in", "scope", "token_type" }`.
///   `expires_at` is a 10-digit number, so epoch seconds.
/// * Grok `~/.grok/auth.json`: an object keyed by `"<issuer>::<uuid>"`, each
///   value holding `{ "key", "refresh_token", "expires_at", ... }`.
///   `expires_at` is an RFC3339 string with nanosecond precision and a `Z`
///   suffix. A file may hold several grants, so the latest expiry wins.
///
/// Anything unparseable is `None` rather than a guess.
pub fn credential_freshness(kind: HarnessKind, bytes: &[u8]) -> Option<i64> {
    kind.credential_freshness_ms(&serde_json::from_slice(bytes).ok()?)
}

/// Epoch milliseconds at which the stored access token stops working, for the
/// harnesses Hel can refresh ahead of that deadline.
///
/// This is not [`credential_freshness`]. Freshness orders two copies of the
/// same grant; expiry says when the grant runs out. Claude states the same
/// number for both, but Codex orders copies by `last_refresh` and expires by
/// the `exp` claim of the access token in `tokens.access_token`. Grok has no
/// proactive-refresh path, so it reports nothing here.
///
/// Anything unparseable is `None` rather than a guess.
pub fn credential_expiry(kind: HarnessKind, bytes: &[u8]) -> Option<i64> {
    kind.credential_expiry_ms(&serde_json::from_slice(bytes).ok()?)
}

impl HarnessKind {
    /// Whether the credential copies this host hands to a harness process omit
    /// the refresh token, so the daemon stays the grant's only refresher.
    ///
    /// Claude Code refreshes five minutes before `expiresAt`, under a lock that
    /// covers only its own config directory. Every copy that carries the
    /// rotating single-use refresh token can therefore spend it, and a refresh
    /// inside a copy nobody pulls back leaves the host holding a spent token
    /// (#1490). Without the key, Claude Code never refreshes or writes the file
    /// and rereads a replaced one by modification time.
    ///
    /// The same on every host. Where the host's own login lives is
    /// [`HarnessKind::login_store`]'s business (on macOS it is the Keychain,
    /// which the sync reads and the refresher renews); the copies are files
    /// either way.
    pub fn copies_omit_refresh_token(self) -> bool {
        self == Self::Claude
    }
}

/// The bytes of a Claude credential copy without `claudeAiOauth.refreshToken`.
/// The key is removed, never set to `""`, which Claude Code reads as "login
/// ended"; an existing `""` is left alone. Callers decide whether a copy is
/// stripped ([`HarnessKind::copies_omit_refresh_token`]). Other harnesses, and
/// a document that is not Claude's JSON shape, are unchanged.
pub fn credential_copy_for_harness(kind: HarnessKind, bytes: &[u8]) -> std::borrow::Cow<'_, [u8]> {
    use std::borrow::Cow;

    if !credential_holds_refresh_token(kind, bytes) {
        return Cow::Borrowed(bytes);
    }
    let Ok(mut json) = serde_json::from_slice::<serde_json::Value>(bytes) else {
        return Cow::Borrowed(bytes);
    };
    let Some(oauth) = json
        .get_mut("claudeAiOauth")
        .and_then(serde_json::Value::as_object_mut)
    else {
        return Cow::Borrowed(bytes);
    };
    oauth.remove("refreshToken");
    match serde_json::to_vec(&json) {
        Ok(stripped) => Cow::Owned(stripped),
        Err(_) => Cow::Borrowed(bytes),
    }
}

/// Whether a Claude credential carries a refresh token its holder could
/// spend. An empty string is the "login ended" marker, not a token. Other
/// harnesses report none here.
pub fn credential_holds_refresh_token(kind: HarnessKind, bytes: &[u8]) -> bool {
    kind == HarnessKind::Claude
        && serde_json::from_slice::<serde_json::Value>(bytes)
            .ok()
            .and_then(|json| {
                json.pointer("/claudeAiOauth/refreshToken")
                    .and_then(serde_json::Value::as_str)
                    .map(|token| !token.is_empty())
            })
            .unwrap_or(false)
}

/// Muse's Meta login records its access-token expiry in epoch seconds. A
/// refresh moves it forward, so it both orders copies and says when the login
/// runs out. A stored API key has none.
fn muse_login_expiry_ms(json: &serde_json::Value) -> Option<i64> {
    json.pointer("/providers/meta/expires_at")?
        .as_i64()?
        .checked_mul(1000)
}

impl HarnessKind {
    /// Read [`credential_freshness`] out of this harness's own credential JSON.
    pub fn credential_freshness_ms(self, json: &serde_json::Value) -> Option<i64> {
        match self {
            Self::Antigravity => {
                chrono::DateTime::parse_from_rfc3339(json.get("token")?.get("expiry")?.as_str()?)
                    .ok()
                    .map(|expiry| expiry.timestamp_millis())
            }
            Self::Claude => json.get("claudeAiOauth")?.get("expiresAt")?.as_i64(),
            Self::Codex => {
                let last_refresh = json.get("last_refresh")?.as_str()?;
                chrono::DateTime::parse_from_rfc3339(last_refresh)
                    .ok()
                    .map(|refreshed| refreshed.timestamp_millis())
            }
            Self::Kimi => json
                .get("expires_at")?
                .as_i64()
                .and_then(|seconds| seconds.checked_mul(1000)),
            Self::Muse | Self::MuseNative => muse_login_expiry_ms(json),
            Self::Grok => json
                .as_object()?
                .values()
                .filter_map(|grant| {
                    let expires_at = grant.get("expires_at")?.as_str()?;
                    chrono::DateTime::parse_from_rfc3339(expires_at)
                        .ok()
                        .map(|expiry| expiry.timestamp_millis())
                })
                .max(),
            // OpenCode's logins live in its database, which no copy orders,
            // and DSH has no login.
            Self::OpenCode | Self::Dsh | Self::Mcode => None,
        }
    }

    /// Read [`credential_expiry`] out of this harness's own credential JSON.
    pub fn credential_expiry_ms(self, json: &serde_json::Value) -> Option<i64> {
        match self {
            Self::Claude => json.get("claudeAiOauth")?.get("expiresAt")?.as_i64(),
            Self::Codex => jwt_expiry_millis(json.get("tokens")?.get("access_token")?.as_str()?),
            Self::Kimi => json
                .get("expires_at")?
                .as_i64()
                .and_then(|seconds| seconds.checked_mul(1000)),
            Self::Muse | Self::MuseNative => muse_login_expiry_ms(json),
            // None of these has a proactive-refresh path, so none reports an
            // expiry Hel would act on: each refreshes its own tokens on demand.
            Self::Grok | Self::OpenCode | Self::Dsh | Self::Antigravity | Self::Mcode => None,
        }
    }

    /// The harness CLI's own interactive login command.
    ///
    /// Verified against the locally installed CLIs with `--help`: `codex
    /// login`, `claude auth login` (there is no bare `claude login`), `kimi
    /// login`, `grok login`, `muse login`, and `opencode auth login`.
    pub fn native_login_command(self) -> (String, Vec<String>) {
        let arguments = match self {
            Self::Claude => vec!["auth".to_owned(), "login".to_owned()],
            Self::OpenCode => vec!["auth".to_owned(), "login".to_owned()],
            Self::Codex | Self::Kimi | Self::Grok | Self::Muse | Self::MuseNative => {
                vec!["login".to_owned()]
            }
            // dsh-acp has no login; its profiles authenticate with an API
            // key, so `login_command` refuses before this is reached.
            Self::Dsh | Self::Mcode => Vec::new(),
            Self::Antigravity => vec!["acp".into(), "--login".into(), "--disable-telemetry".into()],
        };
        (self.cli_binary_name().to_owned(), arguments)
    }
}

/// The `exp` claim of a JWT, in epoch milliseconds.
///
/// Only the payload is read, and only for its expiry. The signature is the
/// issuer's business; Hel never accepts the token on anyone's behalf, so there
/// is nothing here for a forged claim to unlock beyond an early refresh.
fn jwt_expiry_millis(token: &str) -> Option<i64> {
    use base64::Engine as _;

    let payload = token.split('.').nth(1)?;
    let decoded = base64::engine::general_purpose::URL_SAFE_NO_PAD
        .decode(payload)
        .ok()?;
    let claims: serde_json::Value = serde_json::from_slice(&decoded).ok()?;
    claims.get("exp")?.as_i64()?.checked_mul(1000)
}

/// Reject anything that is not a plausible credential document before it
/// replaces a canonical file or lands in a session home.
pub fn validate_credential_payload(_kind: HarnessKind, bytes: &[u8]) -> Result<()> {
    if bytes.is_empty() {
        bail!("credential payload is empty");
    }
    if bytes.len() > MAX_CREDENTIAL_BYTES {
        bail!(
            "credential payload is {} bytes, above the {MAX_CREDENTIAL_BYTES} byte limit",
            bytes.len()
        );
    }
    let text = std::str::from_utf8(bytes).context("credential payload is not valid UTF-8")?;
    serde_json::from_str::<serde_json::Value>(text).context("credential payload is not JSON")?;
    Ok(())
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub enum LoginStatus {
    /// A credential the harness can start from is present.
    SignedIn,
    /// A credential is present but its recorded expiry has passed. The harness
    /// may still refresh it on the next turn.
    Expired,
    /// This profile uses a harness login and no credential is present.
    SignedOut,
    /// This profile authenticates without an interactive harness login.
    NotRequired(String),
    /// The status could not be read, or the harness keeps it somewhere this
    /// process cannot inspect.
    Unknown(String),
}

impl LoginStatus {
    /// Short text for a settings row, without a trailing period.
    pub fn label(&self) -> &str {
        match self {
            Self::SignedIn => "signed in",
            Self::Expired => "credential expired",
            Self::SignedOut => "signed out",
            Self::NotRequired(detail) | Self::Unknown(detail) => detail,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CredentialSnapshot {
    pub present: bool,
    pub fingerprint: String,
    pub freshness_epoch_ms: Option<i64>,
}

impl CredentialSnapshot {
    pub fn absent() -> Self {
        Self {
            present: false,
            fingerprint: String::new(),
            freshness_epoch_ms: None,
        }
    }

    pub fn of(kind: HarnessKind, bytes: &[u8]) -> Self {
        Self {
            present: true,
            fingerprint: credential_fingerprint(bytes),
            freshness_epoch_ms: credential_freshness(kind, bytes),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SyncAction {
    /// Install the canonical copy into the session.
    Push,
    /// Adopt the session's copy as canonical.
    Pull,
    /// The copies already agree, or nothing can be decided.
    None,
}

/// Decide which way a profile's canonical copy and one session's copy converge.
///
/// When both sides are present, differ, and neither reports freshness, Hel
/// refuses to guess: file modification times are not a reliable proxy for grant
/// age across a container boundary.
pub fn reconcile(canonical: &CredentialSnapshot, session: &CredentialSnapshot) -> SyncAction {
    match (canonical.present, session.present) {
        (false, false) => SyncAction::None,
        (true, false) => SyncAction::Push,
        (false, true) => SyncAction::Pull,
        (true, true) => {
            if canonical.fingerprint == session.fingerprint {
                return SyncAction::None;
            }
            match (canonical.freshness_epoch_ms, session.freshness_epoch_ms) {
                (Some(canonical), Some(session)) if canonical > session => SyncAction::Push,
                (Some(canonical), Some(session)) if session > canonical => SyncAction::Pull,
                (Some(_), Some(_)) => SyncAction::None,
                (Some(_), None) => SyncAction::Push,
                (None, Some(_)) => SyncAction::Pull,
                (None, None) => SyncAction::None,
            }
        }
    }
}

/// Read a credential file, treating "not there" as a snapshot rather than an
/// error. A directory, FIFO or unreadable file is an error worth surfacing.
pub fn read_credential_file(
    kind: HarnessKind,
    path: &Path,
) -> Result<(CredentialSnapshot, Vec<u8>)> {
    match crate::regular_file::read_regular_file(path)
        .with_context(|| format!("read credentials {}", path.display()))?
    {
        RegularFile::Bytes(bytes) => Ok((CredentialSnapshot::of(kind, &bytes), bytes)),
        RegularFile::Absent => Ok((CredentialSnapshot::absent(), Vec::new())),
        RegularFile::NotRegular => {
            bail!("credentials {} are not a regular file", path.display())
        }
    }
}

/// Replace a credential file without exposing a partial write or widening its
/// permissions. Refuses a symlinked destination so a compromised session home
/// cannot redirect the write.
pub fn write_credential_file(kind: HarnessKind, path: &Path, bytes: &[u8]) -> Result<()> {
    validate_credential_payload(kind, bytes)?;
    refuse_symlinked_token("credential", path)?;
    if let Some(parent) = path
        .parent()
        .filter(|parent| !parent.as_os_str().is_empty())
    {
        std::fs::create_dir_all(parent).with_context(|| format!("create {}", parent.display()))?;
        // Restrict the directory before syncing it: the sync opens it for
        // reading, which a directory left without read permission (mode 0300,
        // say) would refuse.
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(parent, std::fs::Permissions::from_mode(0o700))
                .with_context(|| format!("restrict permissions on {}", parent.display()))?;
        }
        crate::config::make_path_durable(parent)?;
    }
    // `atomic_write` creates the temporary file with mode 0600 and renames it
    // over the destination, so the installed file is never world-readable.
    crate::config::atomic_write(path, bytes)
}

/// Full-phrase markers that a harness rejected the session's credentials.
/// Kept tight on purpose: a false positive costs one redundant sync and one
/// notice, but a noisy list would train operators to ignore both.
const AUTH_FAILURE_PHRASES: [&str; 9] = [
    "oauth session expired and could not be refreshed",
    "please run /login",
    "authorization grant is invalid",
    // Codex, when its refresh token is rejected (R14-1): "Your access token
    // could not be refreshed. Please log out and sign in again."
    "access token could not be refreshed",
    "log out and sign in again",
    // OpenAI, when it refuses an API key (#1160): "401 Unauthorized:
    // Incorrect API key provided: sk-...".
    "incorrect api key provided",
    // Kimi, when its stored OAuth token is refused (#1132): "Stored token for
    // \"kimi-code\" was rejected; re-login required." Its error name,
    // `OAuthUnauthorizedError`, is an identifier below.
    "re-login required",
    // Hel's own marker for a turn the bridge failed with ACP `auth_required`.
    // The bridge's wording ("Authentication required") is too generic to match.
    "acp auth_required",
    // Codex ACP can refuse workspace routing while loading a parked session.
    "workspace routing discovery unauthorized (401)",
];

/// Machine-readable authentication errors must be complete identifiers. This
/// avoids treating paths such as `authentication_error_status_code` as auth
/// failures while still recognizing the codes in JSON and diagnostics.
const AUTH_FAILURE_IDENTIFIERS: [&str; 3] = [
    "authentication_error",
    "invalid_grant",
    "oauthunauthorizederror",
];

fn contains_ascii_identifier(text: &str, identifier: &str) -> bool {
    text.match_indices(identifier).any(|(start, _)| {
        let end = start + identifier.len();
        let is_identifier_byte = |byte: u8| byte.is_ascii_alphanumeric() || byte == b'_';
        let starts_at_boundary = start == 0 || !is_identifier_byte(text.as_bytes()[start - 1]);
        let ends_at_boundary = end == text.len() || !is_identifier_byte(text.as_bytes()[end]);
        starts_at_boundary && ends_at_boundary
    })
}

fn contains_auth_failure_signature(text: &str) -> bool {
    let normalized = text.to_ascii_lowercase();
    AUTH_FAILURE_PHRASES
        .iter()
        .any(|phrase| normalized.contains(phrase))
        || AUTH_FAILURE_IDENTIFIERS
            .iter()
            .any(|identifier| contains_ascii_identifier(&normalized, identifier))
}

pub fn auth_failure_signature(_kind: HarnessKind, text: &str) -> bool {
    contains_auth_failure_signature(text)
}

/// [`auth_failure_signature`] for text whose harness is not known, such as a
/// failed turn's recorded reason.
pub fn text_reports_auth_failure(text: &str) -> bool {
    contains_auth_failure_signature(text)
}

/// Error kinds a harness names beside a failed turn when the provider
/// rejected its login. Codex sends `codexErrorInfo: "unauthorized"` (R14-1),
/// and a turn's diagnostic keeps that kind as its code. Matched against the
/// code only, never against free text, where "401 Unauthorized" is common.
const AUTH_FAILURE_ERROR_KINDS: [&str; 1] = [crate::diagnostic::AUTH_FAILURE_KIND];

/// Whether a failed turn's diagnostic says the provider rejected the
/// session's login: by its error kind, or by an auth failure phrase in its
/// message. A usage limit is never one, as in the worker's warning label.
pub fn turn_diagnostic_reports_auth_failure(diagnostic: &TurnDiagnostic) -> bool {
    if diagnostic.is_usage_limit() {
        return false;
    }
    diagnostic.code.as_deref().is_some_and(|code| {
        code == agent_client_protocol::ErrorCode::AUTH_REQUIRED.to_string()
            || AUTH_FAILURE_ERROR_KINDS
                .iter()
                .any(|kind| code.eq_ignore_ascii_case(kind))
    }) || contains_auth_failure_signature(&diagnostic.message)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CredentialSyncReason {
    AuthenticationFailure,
    EmptyPromptResponse,
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CredentialSyncSignal {
    pub ordinal: u64,
    pub reason: CredentialSyncReason,
    /// Hash of the access token the failed turn used (the turn diagnostic's
    /// `login_fingerprint`). `None` when the failure carries none: a warning,
    /// a worker that predates the field, or a harness without a token hash.
    // Never serialized: an older client's copy of this struct denies unknown
    // fields and would fail to decode the session view. The daemon passes it
    // in-process only.
    #[serde(skip)]
    pub login_fingerprint: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CredentialSyncCause {
    pub session_id: String,
    pub ordinal: u64,
    pub reason: CredentialSyncReason,
    /// The failed turn's access-token hash, as in [`CredentialSyncSignal`].
    pub login_fingerprint: Option<String>,
}

impl CredentialSyncCause {
    pub fn for_failed_turn(
        session_id: &str,
        turn: &crate::state::MaterializedTurnOutcome,
    ) -> Option<Self> {
        crate::subagent::turn_failed_on_login(turn).then(|| Self {
            session_id: session_id.to_owned(),
            ordinal: turn.completed_ordinal,
            reason: CredentialSyncReason::AuthenticationFailure,
            login_fingerprint: turn
                .diagnostic
                .as_ref()
                .and_then(|diagnostic| diagnostic.login_fingerprint.clone()),
        })
    }
}

/// Runs `read` while holding the native lock every writer of the profile's
/// login takes (the renewer holds it for its whole exchange with the
/// provider), so a renewal in progress finishes first and `read` sees the login
/// it wrote. `None` when the lock could not be taken within `lock_wait`: the
/// answer is unknown, never a reading of a login that is about to change.
///
/// Async, because taking the locks itself queues blocking work: waiting for
/// them from a blocking-pool thread could starve the pool. `read` runs on the
/// blocking pool with the lock held.
pub async fn read_login_under_native_lock<T: Send + 'static>(
    kind: HarnessKind,
    store: &crate::config::HarnessLoginStore,
    lock_wait: Duration,
    read: impl FnOnce() -> T + Send + 'static,
) -> Option<T> {
    let marker = match store.lock_marker() {
        Ok(marker) => marker,
        Err(error) => {
            tracing::warn!(%error, "could not find the login's lock directory");
            return None;
        }
    };
    match CredentialWriteGuard::acquire_within(kind, &marker, lock_wait).await {
        Ok(guard) => crate::runtime::spawn_blocking(move || {
            let value = read();
            drop(guard);
            value
        })
        .await
        .inspect_err(|error| tracing::warn!(%error, "the locked login read stopped"))
        .ok(),
        Err(error) => {
            tracing::info!(%error, "could not take the login lock; the login's identity is unknown");
            None
        }
    }
}

/// What an authentication failure means, decided once against the profile's
/// current login (#1547). Every consumer (the push, the refusal, the notice)
/// reads this answer instead of comparing logins on its own snapshot.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AuthenticationVerdict {
    /// The failed token is no longer the profile's: the login was renewed
    /// under the session. The current login is pushed and the turn retries.
    LoginRenewed,
    /// The failed token is still the profile's current one: the provider
    /// refused the current login.
    CurrentLoginRefused,
    /// Either side's token identity is missing. Never grounds for a refusal.
    Unknown,
}

/// Is the access token that failed still the profile's current access token?
pub fn classify_authentication_failure(
    failed_token: Option<&str>,
    current_token: Option<&str>,
) -> AuthenticationVerdict {
    match (failed_token, current_token) {
        (Some(failed), Some(current)) if failed == current => {
            AuthenticationVerdict::CurrentLoginRefused
        }
        (Some(_), Some(_)) => AuthenticationVerdict::LoginRenewed,
        _ => AuthenticationVerdict::Unknown,
    }
}

/// The failed turn's access-token hash, when this event is a failed prompt.
pub fn relay_event_login_fingerprint(event: &RelayEvent) -> Option<String> {
    match &event.observation {
        RelayObservation::CommandCompleted {
            outcome:
                RelayCommandOutcome::Prompt {
                    diagnostic: Some(diagnostic),
                    ..
                },
            ..
        } if turn_diagnostic_reports_auth_failure(diagnostic) => {
            diagnostic.login_fingerprint.clone()
        }
        _ => None,
    }
}

/// Detect a reason for immediate credential reconciliation only in relay
/// observations originating from the harness: its warnings, its agent text,
/// and the diagnostic of a turn it failed. Durable prompt commands are
/// deliberately excluded, so user text cannot trigger a sync.
///
/// The failed turn counts on its own because the worker leaves out a warning
/// that only repeats the harness's last agent message (R14-1).
pub fn relay_event_credential_sync_reason(event: &RelayEvent) -> Option<CredentialSyncReason> {
    match &event.observation {
        RelayObservation::CommandCompleted {
            outcome:
                RelayCommandOutcome::Prompt {
                    diagnostic: Some(diagnostic),
                    ..
                },
            ..
        } if turn_diagnostic_reports_auth_failure(diagnostic) => {
            Some(CredentialSyncReason::AuthenticationFailure)
        }
        RelayObservation::Warning { message } if contains_auth_failure_signature(message) => {
            Some(CredentialSyncReason::AuthenticationFailure)
        }
        RelayObservation::Warning { message }
            if message.contains(crate::acp::PROMPT_EMPTY_RESPONSE_MARKER) =>
        {
            Some(CredentialSyncReason::EmptyPromptResponse)
        }
        RelayObservation::SessionUpdate { update } => match update.as_ref() {
            SessionUpdate::AgentMessageChunk(chunk) => match &chunk.content {
                ContentBlock::Text(text) if contains_auth_failure_signature(&text.text) => {
                    Some(CredentialSyncReason::AuthenticationFailure)
                }
                _ => None,
            },
            // A bridge's typed failure record, here one that arrived outside a
            // turn; a failed turn's record reaches the turn's diagnostic.
            SessionUpdate::SessionInfoUpdate(update) => {
                crate::diagnostic::SessionFailure::from_meta(update.meta.as_ref())
                    .filter(|failure| {
                        turn_diagnostic_reports_auth_failure(&TurnDiagnostic::from_session_failure(
                            failure,
                        ))
                    })
                    .map(|_| CredentialSyncReason::AuthenticationFailure)
            }
            _ => None,
        },
        _ => None,
    }
}

pub fn events_report_auth_failure(_kind: HarnessKind, events: &[RelayEvent]) -> bool {
    events.iter().any(|event| {
        relay_event_credential_sync_reason(event)
            == Some(CredentialSyncReason::AuthenticationFailure)
    })
}

/// Build the harness's own interactive login command for a profile.
///
/// Verified against the locally installed CLIs with `--help`: `codex login`,
/// `claude auth login` (there is no bare `claude login`), `kimi login`,
/// `grok login`, and `muse login`.
///
pub fn login_command(profile: &HarnessProfile) -> Result<(String, Vec<String>)> {
    match profile.auth_scheme() {
        AuthScheme::ApiKey { env_key } => bail!(
            "this profile authenticates with the {env_key} API key, from its `environment` entry or the environment Mjolnir started with, so it has no interactive login"
        ),
        AuthScheme::InlineApiKey => bail!(
            "this profile inlines its provider API key in its Codex `config.toml`, so it has no interactive login"
        ),
        AuthScheme::AwsCredentialChain => bail!(
            "this profile authenticates with the AWS credential chain, so it has no interactive login"
        ),
        AuthScheme::NoAuthentication => {
            bail!("this profile's built-in provider does not require an interactive login")
        }
        AuthScheme::NativeLogin | AuthScheme::NativeLoginStore => {}
    }
    Ok(native_login_command(profile))
}

/// The harness CLI's own login command, ignoring how the profile actually
/// authenticates.
///
/// Setup discovery uses this to find an installed CLI before any profile
/// exists, where "this profile needs no login" is not a useful answer: it only
/// wants the program name to run `--version` against.
pub fn native_login_command(profile: &HarnessProfile) -> (String, Vec<String>) {
    let (command, mut args) = profile.kind.native_login_command();
    args.extend(profile.kind.home_cli_args(&profile.home));
    (command, args)
}

/// One live session the coordinator may reconcile with its profile.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CredentialSyncTarget {
    pub session_id: String,
    pub profile_id: String,
    pub harness: HarnessKind,
    /// Controller-side canonical home for the profile.
    pub profile_home: PathBuf,
    /// Canonical user skills sources on the controller host.
    pub skill_sources: crate::skills::SkillSources,
    /// True when the profile has no harness login file to synchronize. Such a
    /// profile has no credential file to exchange with the session, so only
    /// skills and the GitHub token are reconciled.
    pub skips_login_file_sync: bool,
    /// Host AWS chain provisioned into this isolated session, when selected.
    pub aws_credentials: Option<crate::aws_credentials::AwsCredentialSource>,
    /// Local sessions use their host login unless a session credential is configured.
    pub sync_github_token: bool,
    /// Controller-owned source for this session's GitHub credential. Included
    /// in target identity so a reload invalidates obsolete reconciliation.
    pub github: crate::config::GithubConfig,
    /// Target-derived availability of the host CLI skill.
    pub skills_scope: crate::skills::SkillsScope,
    /// Reconnect command for the session's worker proxy.
    pub spec: CommandSpec,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CredentialSyncAction {
    /// The canonical copy replaced the session's copy.
    Pushed,
    /// The session's fresher copy became canonical.
    Pulled,
    /// The canonical skills trees replaced the session's trees. Skills sync
    /// is push-only: the controller-side profile home stays authoritative.
    SkillsPushed,
    /// The controller's current GitHub token replaced the session copy.
    GithubTokenPushed,
    /// A stale session token was removed because the controller has none.
    GithubTokenRemoved,
    /// The controller's AWS credentials replaced the session's. This is not a
    /// harness login: a worker holding a rejected login has nothing to retry
    /// with after it.
    AwsCredentialsPushed,
    /// The session's AWS credentials were withdrawn, because the profile
    /// requires role-scoped credentials and none could be issued.
    AwsCredentialsRemoved,
    /// The host's slopcop login replaced the session copy.
    SlopcopLoginPushed,
    /// The session copy was removed because the host is signed out.
    SlopcopLoginRemoved,
}

/// The independent steps of one session's sync. Each fails on its own, and a
/// result can say that a step is fine again only if it checked that step.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum SyncStep {
    /// Not a step: the session's whole sync failed (its connection, say)
    /// before any step ran. Reported without a step.
    Session,
    /// AWS credentials, renewed by the session's own task.
    Aws,
    HarnessLogin,
    Skills,
    GithubToken,
    Slopcop,
}

/// One step that failed while the others ran.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StepFailure {
    pub step: SyncStep,
    /// What failed, beginning with the step's name.
    pub detail: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CredentialSyncOutcome {
    pub session_id: String,
    /// Hash of the access token in the profile's login as this sync read it
    /// (Claude only). With the failed turn's hash it decides what an
    /// authentication failure means; see [`classify_authentication_failure`].
    pub current_access_token: Option<String>,
    /// The snapshot that initially matched the failing session without any
    /// credential mutation. Refusal evidence must refer to this observation,
    /// never to a later reading of the profile's login.
    pub unchanged_login: Option<CredentialSnapshot>,
    /// Every action taken for the session, or why the reconcile failed. An
    /// empty action list means the copies already agreed.
    pub outcome: std::result::Result<Vec<CredentialSyncAction>, String>,
    /// Steps of the sync that failed while the others ran, such as the AWS
    /// credentials. `outcome` then still lists what the other steps did, so
    /// their work is counted and reported.
    pub step_failures: Vec<StepFailure>,
}

impl CredentialSyncOutcome {
    /// The step failures as one line, for a log or a test.
    pub fn failure_text(&self) -> Option<String> {
        (!self.step_failures.is_empty()).then(|| {
            self.step_failures
                .iter()
                .map(|failure| failure.detail.as_str())
                .collect::<Vec<_>>()
                .join("; ")
        })
    }
}

/// Reported to the UI loops only when something happened: an action was taken,
/// a session failed, or an on-demand sync finished with nothing to do.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CredentialSyncResult {
    pub profile_id: String,
    /// Session event that asked for an immediate sync, when any.
    pub trigger: Option<CredentialSyncCause>,
    /// The whole reconcile stopped before it could report per-session
    /// outcomes. Kept separate so the failure is reported, never dropped.
    pub failure: Option<String>,
    /// The result covers only the sessions in `outcomes` (one session's AWS
    /// renewal), not the whole profile: a failure it does not mention is not
    /// thereby over.
    pub partial: bool,
    pub outcomes: Vec<CredentialSyncOutcome>,
}

impl CredentialSyncResult {
    /// What the triggering authentication failure meant, from the profile's
    /// login as this sync read it. `None` when the sync was not triggered by
    /// an authentication failure or did not reach the triggering session.
    pub fn authentication_verdict(&self) -> Option<AuthenticationVerdict> {
        let cause = self.trigger.as_ref()?;
        if cause.reason != CredentialSyncReason::AuthenticationFailure {
            return None;
        }
        let reached = self
            .outcomes
            .iter()
            .find(|outcome| outcome.session_id == cause.session_id)?;
        Some(classify_authentication_failure(
            cause.login_fingerprint.as_deref(),
            reached.current_access_token.as_deref(),
        ))
    }

    pub fn pushed_to(&self, session_id: &str) -> bool {
        self.outcomes.iter().any(|outcome| {
            outcome.session_id == session_id
                && outcome
                    .outcome
                    .as_ref()
                    .is_ok_and(|actions| actions.contains(&CredentialSyncAction::Pushed))
        })
    }

    /// Every failure, with the step it belongs to (`None` for a session whose
    /// whole sync failed).
    pub fn failures(&self) -> impl Iterator<Item = (&str, Option<SyncStep>, &str)> {
        self.outcomes.iter().flat_map(|outcome| {
            let whole = outcome
                .outcome
                .as_ref()
                .err()
                .map(|detail| (outcome.session_id.as_str(), None, detail.as_str()));
            let steps = outcome.step_failures.iter().map(|failure| {
                (
                    outcome.session_id.as_str(),
                    (failure.step != SyncStep::Session).then_some(failure.step),
                    failure.detail.as_str(),
                )
            });
            whole.into_iter().chain(steps)
        })
    }

    /// Sessions that took at least one action of any kind.
    pub fn actions(&self) -> usize {
        self.outcomes
            .iter()
            .filter(|outcome| {
                outcome
                    .outcome
                    .as_ref()
                    .is_ok_and(|actions| !actions.is_empty())
            })
            .count()
    }

    /// Sessions whose harness credentials were pushed or pulled.
    pub fn credential_sessions(&self) -> usize {
        self.count_actions(|action| {
            matches!(
                action,
                CredentialSyncAction::Pushed | CredentialSyncAction::Pulled
            )
        })
    }

    /// Sessions whose skills trees were replaced.
    pub fn skills_sessions(&self) -> usize {
        self.count_actions(|action| action == CredentialSyncAction::SkillsPushed)
    }

    pub fn github_token_pushed_sessions(&self) -> usize {
        self.count_actions(|action| action == CredentialSyncAction::GithubTokenPushed)
    }

    pub fn github_token_removed_sessions(&self) -> usize {
        self.count_actions(|action| action == CredentialSyncAction::GithubTokenRemoved)
    }

    pub fn slopcop_login_pushed_sessions(&self) -> usize {
        self.count_actions(|action| action == CredentialSyncAction::SlopcopLoginPushed)
    }

    pub fn slopcop_login_removed_sessions(&self) -> usize {
        self.count_actions(|action| action == CredentialSyncAction::SlopcopLoginRemoved)
    }

    fn count_actions(&self, wanted: impl Fn(CredentialSyncAction) -> bool) -> usize {
        self.outcomes
            .iter()
            .filter(|outcome| {
                outcome
                    .outcome
                    .as_ref()
                    .is_ok_and(|actions| actions.iter().copied().any(&wanted))
            })
            .count()
    }
}

/// Profiles whose own stored login the provider has refused.
///
/// The credential sync is what learns it: a session reported an auth failure,
/// the sync reached that session, and the profile's copy was no fresher than
/// the session's, so there was nothing to push that could help.
///
/// A Claude refusal is recorded for exactly one access token: the failed
/// turn's token, and only when it is still the profile's current token
/// ([`classify_authentication_failure`]). It ends when the profile's token
/// differs, so a renewal, `mj login`, or a fresher copy pulled from another
/// session clears it, and a failure of an older token never records one.
/// Other harnesses report no token identity, so their refusal still holds
/// while the whole login file is unchanged.
#[derive(Debug, Default)]
pub struct RejectedLogins {
    profiles: std::collections::BTreeMap<String, (HarnessKind, PathBuf, LoginFingerprint)>,
    failures: BTreeMap<String, BTreeMap<u64, LoginFailure>>,
    deliveries: BTreeMap<String, LoginDelivery>,
    /// What a worker read back from a rejected install, by session. A fact
    /// about one login on one target, apart from the delivery entry: a new
    /// generation of the same target replaces the entry and keeps this.
    rejections: BTreeMap<String, InstallRejection>,
    held_logins: BTreeMap<String, WorkerView>,
    /// The one copy of the targets the coordinator consumed last: what every
    /// pass takes its targets from and what every entry change is judged
    /// against. `None` before the first.
    published: Option<Arc<TargetPublication>>,
}

/// One consumed publication of the credential targets, indexed by session.
/// Each session's stamp is the generation at which its target took its present
/// value; it carries over a publication that leaves the target unchanged.
#[derive(Debug)]
pub struct TargetPublication {
    generation: u64,
    /// In published order.
    targets: Vec<CredentialSyncTarget>,
    /// Each session's position in `targets` and its stamp.
    sessions: HashMap<String, (usize, u64)>,
}

impl TargetPublication {
    /// Targets no coordinator consumed (a pass run directly): generation 0.
    pub fn unpublished(targets: Vec<CredentialSyncTarget>) -> Self {
        Self::stamped(0, targets, |_| 0)
    }

    fn stamped(
        generation: u64,
        targets: Vec<CredentialSyncTarget>,
        stamp: impl Fn(&CredentialSyncTarget) -> u64,
    ) -> Self {
        let sessions = targets
            .iter()
            .enumerate()
            .map(|(position, target)| (target.session_id.clone(), (position, stamp(target))))
            .collect();
        Self {
            generation,
            targets,
            sessions,
        }
    }

    pub fn generation(&self) -> u64 {
        self.generation
    }

    pub fn targets(&self) -> &[CredentialSyncTarget] {
        &self.targets
    }

    /// A target of this publication as a pass holds it. A target the
    /// publication does not list (a test's) is at generation 0.
    pub fn pass_target_of<'a>(&self, target: &'a CredentialSyncTarget) -> PassTarget<'a> {
        PassTarget {
            target,
            generation: self
                .sessions
                .get(&target.session_id)
                .map_or(0, |(_, stamp)| *stamp),
        }
    }

    /// The session's target and stamp, when it is in this publication.
    pub fn pass_target(&self, session_id: &str) -> Option<PassTarget<'_>> {
        let (position, generation) = *self.sessions.get(session_id)?;
        Some(PassTarget {
            target: &self.targets[position],
            generation,
        })
    }
}

/// A target as a pass holds it: the target and the generation it was taken at.
#[derive(Clone, Copy, Debug)]
pub struct PassTarget<'a> {
    pub target: &'a CredentialSyncTarget,
    pub generation: u64,
}

impl<'a> PassTarget<'a> {
    /// A target of no consumed publication.
    pub fn unpublished(target: &'a CredentialSyncTarget) -> Self {
        Self {
            target,
            generation: 0,
        }
    }

    fn stamped(&self) -> Stamped<'a, CredentialSyncTarget> {
        Stamped {
            target: self.target,
            generation: self.generation,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LoginFingerprint {
    AccessToken(String),
    File(String),
}

impl LoginFingerprint {
    pub fn read_file(kind: HarnessKind, marker: &Path) -> Result<Option<Self>> {
        let (snapshot, bytes) = read_credential_file(kind, marker)?;
        if !snapshot.present {
            return Ok(None);
        }
        Ok(if kind == HarnessKind::Claude {
            claude_access_token_fingerprint(&bytes).map(Self::AccessToken)
        } else {
            Some(Self::File(snapshot.fingerprint))
        })
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum LoginFailureVerdict {
    Deciding,
    Refused,
    Renewed,
    /// The login was renewed and the worker still owes the retry, and the new
    /// login is arriving or already held: its next prompt ends this failure.
    RetryOwed,
    Unrefused {
        reason: String,
    },
}

#[derive(Debug)]
struct LoginFailure {
    profile_id: String,
    fingerprint: Option<String>,
    conclusion: Option<LoginConclusion>,
}

#[derive(Debug)]
enum LoginConclusion {
    Refused(LoginFingerprint),
    Delivered { renewed: bool },
    Renewed,
    Unrefused(String),
}

impl LoginConclusion {
    fn verdict(&self) -> LoginFailureVerdict {
        match self {
            Self::Refused(_) => LoginFailureVerdict::Refused,
            Self::Delivered { renewed: true } | Self::Renewed => LoginFailureVerdict::Renewed,
            Self::Delivered { renewed: false } => LoginFailureVerdict::Unrefused {
                reason: "credential reconciliation refreshed this session's login".into(),
            },
            Self::Unrefused(reason) => LoginFailureVerdict::Unrefused {
                reason: reason.clone(),
            },
        }
    }
}

impl LoginFailure {
    fn matches(&self, profile_id: &str, cause: &CredentialSyncCause) -> bool {
        self.profile_id == profile_id && self.fingerprint == cause.login_fingerprint
    }
}

/// The current profile login's delivery to a live session.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum LoginDeliveryState {
    Pending,
    Concluded { reason: String },
}

impl LoginDeliveryState {
    fn worker_holds_current_login() -> Self {
        Self::Concluded {
            reason: "worker reports holding the current login".into(),
        }
    }
}

/// What a connected worker's latest publication carried. A worker that never
/// reports a login (older than protocol 69, or its credential read failed)
/// still publishes, with `held` unknown.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct WorkerPublication<'a> {
    pub held: Option<&'a str>,
    /// The rejected login the worker still owes a retry for.
    pub retry_intent: Option<&'a str>,
    /// The relay ordinal the published view had applied.
    pub observed_through: u64,
}

impl<'a> WorkerPublication<'a> {
    pub fn new(
        held: Option<&'a str>,
        retry_intent: Option<&'a str>,
        observed_through: u64,
    ) -> Self {
        Self {
            held,
            retry_intent,
            observed_through,
        }
    }
}

/// A registry entry exists exactly while the worker is connected and has
/// published since it connected; "nothing published yet" is the absent entry,
/// and "published without a login" is `held: None`. The two never share a
/// representation.
#[derive(Debug)]
struct WorkerView {
    profile_id: String,
    held: Option<String>,
    retry_intent: Option<String>,
    observed_through: u64,
}

#[derive(Debug)]
struct LoginDelivery {
    target: CredentialSyncTarget,
    /// The generation `target` was taken at.
    generation: u64,
    fingerprint: String,
    state: LoginDeliveryState,
}

/// A worker that read back a different login already tried this one. The same
/// requested login is not reinstalled unless the held copy changes.
#[derive(Debug)]
struct InstallRejection {
    target: CredentialSyncTarget,
    fingerprint: String,
    read_back: CredentialSnapshot,
}

impl RejectedLogins {
    pub fn delivery_state(&self, profile_id: &str, session_id: &str) -> Option<LoginDeliveryState> {
        let delivery = self.deliveries.get(session_id)?;
        (delivery.target.profile_id == profile_id).then(|| delivery.state.clone())
    }

    /// The worker's latest acknowledged login, from the same registry that
    /// decides if delivery is pending.
    pub fn held_login_fingerprint(&self, profile_id: &str, session_id: &str) -> Option<&str> {
        let held = self.held_logins.get(session_id)?;
        (held.profile_id == profile_id)
            .then_some(held.held.as_deref())
            .flatten()
    }

    /// The coordinator consumed a publication of the credential targets. It
    /// is the only way the registry learns whose session each is, and the one
    /// copy passes take their targets from.
    pub fn consume_targets(
        &mut self,
        targets: Vec<CredentialSyncTarget>,
    ) -> Arc<TargetPublication> {
        let previous = self.published.as_deref();
        let generation = previous.map_or(1, |previous| previous.generation + 1);
        // A session whose target is the one the previous publication held keeps
        // its stamp; any other, including one that left and came back, takes
        // the new generation.
        let publication = Arc::new(TargetPublication::stamped(generation, targets, |target| {
            previous
                .and_then(|previous| previous.pass_target(&target.session_id))
                .filter(|held| held.target == target)
                .map_or(generation, |held| held.generation)
        }));
        self.published = Some(publication.clone());
        publication
    }

    /// Whether `pass` may make `change` to its session's entry:
    /// [`delivery_entry_update`], the one rule.
    fn may_change(&self, change: DeliveryChange, pass: &PassTarget<'_>) -> bool {
        let current = match &self.published {
            None => CurrentTarget::Unknown,
            Some(published) => published
                .pass_target(&pass.target.session_id)
                .map_or(CurrentTarget::NotTarget, |current| {
                    CurrentTarget::Target(current.stamped())
                }),
        };
        let entry = self
            .deliveries
            .get(&pass.target.session_id)
            .map(|delivery| Stamped {
                target: &delivery.target,
                generation: delivery.generation,
            });
        delivery_entry_update(change, entry, current, pass.stamped()) == EntryUpdate::Replace
    }

    pub fn start_delivery(&mut self, pass: &PassTarget<'_>, fingerprint: &str) {
        if !self.may_change(DeliveryChange::Register, pass) {
            return;
        }
        let target = pass.target;
        let state = if self.held_login_fingerprint(&target.profile_id, &target.session_id)
            == Some(fingerprint)
        {
            LoginDeliveryState::worker_holds_current_login()
        } else {
            LoginDeliveryState::Pending
        };
        // The rejection stays while the login and the target are the ones it
        // was recorded for, whatever the generation, and goes when either
        // changes or the worker holds the login.
        let kept = state == LoginDeliveryState::Pending
            && self
                .rejections
                .get(&target.session_id)
                .is_some_and(|rejection| {
                    rejection.target == *target && rejection.fingerprint == fingerprint
                });
        if !kept {
            self.rejections.remove(&target.session_id);
        } else if let Some(delivery) = self.deliveries.get_mut(&target.session_id)
            && delivery.target == *target
            && delivery.fingerprint == fingerprint
        {
            // The entry follows the new generation and keeps its state.
            delivery.generation = pass.generation;
            return;
        }
        self.put_delivery(pass, fingerprint, state);
    }

    /// The pass has no login to deliver to this session (the profile syncs no
    /// login file). The session's entry is replaced even when it belongs to
    /// another profile the session has left, so a wait that reads it for that
    /// profile ends.
    pub fn settle_delivery(&mut self, pass: &PassTarget<'_>, reason: String) {
        if self.may_change(DeliveryChange::Register, pass) {
            self.rejections.remove(&pass.target.session_id);
            self.put_delivery(pass, "", LoginDeliveryState::Concluded { reason });
        }
    }

    /// A pass records what became of its install: two writes with different
    /// owners. The delivery status goes to the pass's own entry only; an entry
    /// that is no longer the pass's is left alone. The worker's read-back, when
    /// it rejected the install, is a fact about one login on one target, so it
    /// is kept unless the consumed publication gives the session another
    /// target, whatever the generation or whose entry it is now: a pass that
    /// registered a new generation before the reply arrived, or a session that
    /// is out of the list when the reply arrives and comes back unchanged,
    /// still does not send the login again. The caller checked that
    /// `fingerprint` is the profile's current login.
    pub fn conclude_delivery(
        &mut self,
        pass: &PassTarget<'_>,
        fingerprint: &str,
        state: LoginDeliveryState,
        read_back: Option<CredentialSnapshot>,
    ) {
        if let Some(read_back) = read_back
            && self.is_not_retargeted(pass.target)
        {
            self.rejections.insert(
                pass.target.session_id.clone(),
                InstallRejection {
                    target: pass.target.clone(),
                    fingerprint: fingerprint.to_owned(),
                    read_back,
                },
            );
        }
        if self.may_change(DeliveryChange::Conclude, pass) {
            self.put_delivery(pass, fingerprint, state);
        }
    }

    /// The consumed publication does not give this target's session another
    /// target. A session that is not in it has no target to contradict this
    /// one, and may come back with it unchanged.
    fn is_not_retargeted(&self, target: &CredentialSyncTarget) -> bool {
        self.published.as_ref().is_none_or(|published| {
            published
                .pass_target(&target.session_id)
                .is_none_or(|current| current.target == target)
        })
    }

    fn put_delivery(
        &mut self,
        pass: &PassTarget<'_>,
        fingerprint: &str,
        state: LoginDeliveryState,
    ) {
        self.deliveries.insert(
            pass.target.session_id.clone(),
            LoginDelivery {
                target: pass.target.clone(),
                generation: pass.generation,
                fingerprint: fingerprint.to_owned(),
                state,
            },
        );
    }

    /// Replaces the entry whatever it is, at generation 0. Production changes
    /// an entry only through the methods above; this is for fixtures.
    pub fn record_delivery(
        &mut self,
        target: &CredentialSyncTarget,
        fingerprint: &str,
        state: LoginDeliveryState,
        read_back: Option<CredentialSnapshot>,
    ) {
        self.rejections.remove(&target.session_id);
        if let Some(read_back) = read_back {
            self.rejections.insert(
                target.session_id.clone(),
                InstallRejection {
                    target: target.clone(),
                    fingerprint: fingerprint.to_owned(),
                    read_back,
                },
            );
        }
        self.put_delivery(&PassTarget::unpublished(target), fingerprint, state);
    }

    pub fn delivery_mismatch(
        &self,
        target: &CredentialSyncTarget,
        fingerprint: &str,
        held: &CredentialSnapshot,
    ) -> bool {
        self.rejections
            .get(&target.session_id)
            .is_some_and(|rejection| {
                rejection.target == *target
                    && rejection.fingerprint == fingerprint
                    && rejection.read_back == *held
            })
    }

    /// Publish and acknowledge under the same registry lock that registers
    /// deliveries. A report that arrives first is evidence for the next one.
    ///
    /// The worker's retry intent and the ordinal its view had applied arrive
    /// with the held login, from the one published view, so the hold's inputs
    /// (held login, retry intent, delivery state) share this registry's lock.
    pub fn observe_worker(
        &mut self,
        profile_id: &str,
        session_id: &str,
        publication: Option<WorkerPublication<'_>>,
    ) {
        // No publication: the worker disconnected or the actor retired.
        let Some(publication) = publication else {
            self.held_logins.remove(session_id);
            return;
        };
        self.held_logins.insert(
            session_id.to_owned(),
            WorkerView {
                profile_id: profile_id.to_owned(),
                held: publication.held.map(str::to_owned),
                retry_intent: publication.retry_intent.map(str::to_owned),
                observed_through: publication.observed_through,
            },
        );
        if let Some(fingerprint) = publication.held
            && let Some(delivery) = self.deliveries.get_mut(session_id)
            && delivery.target.profile_id == profile_id
            && delivery.fingerprint == fingerprint
            && delivery.state == LoginDeliveryState::Pending
        {
            delivery.state = LoginDeliveryState::worker_holds_current_login();
        }
    }

    pub fn retain_held_logins(&mut self, mut keep: impl FnMut(&str) -> bool) {
        self.held_logins.retain(|id, _| keep(id));
    }

    pub fn retain_deliveries(&mut self, mut exists: impl FnMut(&str) -> bool) {
        self.deliveries.retain(|id, _| exists(id));
        self.rejections.retain(|id, _| exists(id));
        self.retain_held_logins(exists);
    }

    /// The pass could not read the profile's login. A pass for the session's
    /// current target at its current generation registers first, readable or
    /// not: it records that on its own entry, keeping what the entry saved (a
    /// rejected install); and when the entry is not its own (the session left
    /// the list and came back, at a new generation) it replaces it with a
    /// concluded one, so a wait on the old entry ends.
    pub fn unreadable_delivery(&mut self, pass: &PassTarget<'_>, reason: String) {
        if self.may_change(DeliveryChange::Conclude, pass) {
            if let Some(delivery) = self.deliveries.get_mut(&pass.target.session_id) {
                delivery.state = LoginDeliveryState::Concluded { reason };
            }
        } else if self.may_change(DeliveryChange::Register, pass) {
            self.put_delivery(pass, "", LoginDeliveryState::Concluded { reason });
        }
    }

    /// A pass records on its own entry that its delivery ended, keeping what
    /// the entry saved (a rejected install). An entry that is no longer the
    /// pass's is left alone.
    pub fn end_delivery(
        &mut self,
        pass: &PassTarget<'_>,
        fingerprint: Option<&str>,
        reason: String,
    ) {
        if !self.may_change(DeliveryChange::Conclude, pass) {
            return;
        }
        if let Some(delivery) = self.deliveries.get_mut(&pass.target.session_id)
            && fingerprint.is_none_or(|fingerprint| delivery.fingerprint == fingerprint)
        {
            delivery.state = LoginDeliveryState::Concluded { reason };
        }
    }

    /// The poller accepted a reconciliation for this failure. A later turn
    /// supersedes it even when the worker used the same token for both.
    pub fn accept(&mut self, profile_id: &str, cause: &CredentialSyncCause) {
        if cause.reason == CredentialSyncReason::AuthenticationFailure {
            self.failures
                .entry(cause.session_id.clone())
                .or_default()
                .entry(cause.ordinal)
                .or_insert_with(|| LoginFailure {
                    profile_id: profile_id.to_owned(),
                    fingerprint: cause.login_fingerprint.clone(),
                    conclusion: None,
                });
        }
    }

    /// An authentication event can arrive as both a relay signal and a
    /// completed turn. Both have the same ordinal.
    pub fn was_accepted(&self, session_id: &str, ordinal: u64) -> bool {
        self.failures
            .get(session_id)
            .is_some_and(|session| session.contains_key(&ordinal))
    }

    /// A preceding failure cannot be used to report a later turn. Warnings
    /// after a terminal failure have their own ordinals and leave it intact.
    pub fn supersede(&mut self, session_id: &str, ordinal: u64) {
        if let std::collections::btree_map::Entry::Occupied(mut session) =
            self.failures.entry(session_id.to_owned())
        {
            session.get_mut().retain(|previous, _| *previous >= ordinal);
            if session.get().is_empty() {
                session.remove();
            }
        }
    }

    /// A sync finishing after removal cannot revive a retired decision.
    pub fn retain_failures(&mut self, mut keep: impl FnMut(&str) -> bool) {
        self.failures.retain(|id, _| keep(id));
        self.retain_deliveries(keep);
    }

    /// Take in one finished sync of a configured profile.
    pub fn observe(&mut self, result: &CredentialSyncResult, profile: &HarnessProfile) {
        self.conclude(result, Some(profile));
    }

    /// Record the reconciliation's own observation. A notice describes that
    /// observation, while a later projection revalidates a refusal against
    /// the login the profile holds then.
    pub fn conclude(
        &mut self,
        result: &CredentialSyncResult,
        profile: Option<&HarnessProfile>,
    ) -> Option<LoginFailureVerdict> {
        let cause = result
            .trigger
            .as_ref()
            .filter(|cause| cause.reason == CredentialSyncReason::AuthenticationFailure)?;
        let conclusion = Self::sync_conclusion(result, cause, profile);
        if let (Some(profile), LoginConclusion::Refused(identity)) = (profile, &conclusion) {
            let entry = (
                profile.kind,
                harness_authentication_marker(profile.kind, &profile.home),
                identity.clone(),
            );
            if self.profiles.get(&result.profile_id) != Some(&entry) {
                tracing::info!(
                    profile_id = %result.profile_id,
                    session_id = %cause.session_id,
                    "credential reconciliation found the profile's login refused"
                );
                self.profiles.insert(result.profile_id.clone(), entry);
            }
        }
        let failure = self
            .failures
            .get_mut(&cause.session_id)
            .and_then(|session| session.get_mut(&cause.ordinal))
            .filter(|failure| failure.matches(&result.profile_id, cause))?;
        let verdict = conclusion.verdict();
        failure.conclusion = Some(conclusion);
        Some(verdict)
    }

    fn sync_conclusion(
        result: &CredentialSyncResult,
        cause: &CredentialSyncCause,
        profile: Option<&HarnessProfile>,
    ) -> LoginConclusion {
        let unrefused = |reason: &str| LoginConclusion::Unrefused(reason.to_owned());
        if let Some(detail) = &result.failure {
            return unrefused(detail);
        }
        let Some(profile) = profile else {
            return unrefused("the profile is no longer configured");
        };
        if profile.kind.keeps_logins_in_database() {
            return unrefused("this profile stores its login in a database");
        }
        // Only targets using a login file can return login evidence. Reading
        // the profile again here would check a different login or config.
        let Some(reached) = result
            .outcomes
            .iter()
            .find(|outcome| outcome.session_id == cause.session_id)
        else {
            return unrefused("credential reconciliation did not reach this session");
        };
        let actions = match &reached.outcome {
            Ok(actions) => actions,
            Err(detail) => return unrefused(detail),
        };
        if let Some(failure) = reached
            .step_failures
            .iter()
            .find(|failure| matches!(failure.step, SyncStep::HarnessLogin | SyncStep::Session))
        {
            return unrefused(&failure.detail);
        }
        let verdict = classify_authentication_failure(
            cause.login_fingerprint.as_deref(),
            reached.current_access_token.as_deref(),
        );
        if actions.iter().any(|action| {
            matches!(
                action,
                CredentialSyncAction::Pushed | CredentialSyncAction::Pulled
            )
        }) {
            return LoginConclusion::Delivered {
                renewed: profile.kind == HarnessKind::Claude
                    && verdict == AuthenticationVerdict::LoginRenewed,
            };
        }
        if profile.kind == HarnessKind::Claude && verdict == AuthenticationVerdict::LoginRenewed {
            return LoginConclusion::Renewed;
        }
        let Some(snapshot) = reached
            .unchanged_login
            .as_ref()
            .filter(|snapshot| snapshot.present)
        else {
            return unrefused("credential reconciliation found no unchanged login");
        };
        if profile.kind != HarnessKind::Claude {
            return LoginConclusion::Refused(LoginFingerprint::File(snapshot.fingerprint.clone()));
        }
        match &cause.login_fingerprint {
            Some(token) if verdict == AuthenticationVerdict::CurrentLoginRefused => {
                LoginConclusion::Refused(LoginFingerprint::AccessToken(token.clone()))
            }
            _ => unrefused("credential reconciliation could not identify the failed login"),
        }
    }

    /// The one verdict on a failed turn. The worker's held login, its retry
    /// intent and the delivery state are all read from this registry, which
    /// records them under one lock, so a delivery conclusion is never paired
    /// with an older view. No evidence for the session is unknown, never a
    /// hold; `actor_connected` says evidence is on its way.
    pub fn failure_verdict(
        &self,
        profile_id: &str,
        cause: &CredentialSyncCause,
        current: Option<&LoginFingerprint>,
        actor_connected: bool,
    ) -> LoginFailureVerdict {
        let Some(failure) = self
            .failures
            .get(&cause.session_id)
            .and_then(|session| session.get(&cause.ordinal))
            .filter(|failure| failure.matches(profile_id, cause))
        else {
            return LoginFailureVerdict::Unrefused {
                reason: "credential reconciliation has no result for this turn".into(),
            };
        };
        delivery_machine::hold_verdict(&delivery_machine::HoldFacts {
            failed: failure.fingerprint.as_deref(),
            conclusion: failure.conclusion.as_ref(),
            delivery: self.delivery_state(profile_id, &cause.session_id),
            view: self
                .held_logins
                .get(&cause.session_id)
                .map(|view| delivery_machine::ViewFacts {
                    observed_through: view.observed_through,
                    same_profile: view.profile_id == profile_id,
                    held: view.held.as_deref(),
                    retry_intent: view.retry_intent.as_deref(),
                }),
            actor_connected,
            cause_ordinal: cause.ordinal,
            current,
        })
    }

    pub fn wake_verdict(
        &self,
        staged: &LoginFingerprint,
        current: Option<&LoginFingerprint>,
    ) -> LoginFailureVerdict {
        delivery_machine::staged_login_verdict(staged, current)
    }

    /// Why a new session on this profile would fail to sign in, while its
    /// login is still the one the provider refused.
    pub fn refusal(&self, profile_id: &str) -> Option<String> {
        let (kind, marker, refused) = self.profiles.get(profile_id)?;
        // This only re-checks a refusal that a reconciliation already
        // established, and its callers run on async threads, so it reads the
        // login without waiting for the native lock: during a renewal it can
        // only keep a refusal a moment longer, never create one.
        let current = LoginFingerprint::read_file(*kind, marker).ok().flatten();
        let refused_now =
            self.wake_verdict(refused, current.as_ref()) == LoginFailureVerdict::Refused;
        refused_now.then(|| crate::subagent::login_invalid_reason(profile_id))
    }
}

#[derive(Debug, Clone)]
pub struct SyncTrigger {
    pub profile_id: String,
    pub cause: Option<CredentialSyncCause>,
}

/// Handle the UI loops keep. Publishing targets and asking for an immediate
/// sync are both non-blocking.
#[derive(Clone)]
pub struct CredentialSyncHandle {
    pub targets: Arc<watch::Sender<Vec<CredentialSyncTarget>>>,
    pub triggers: mpsc::UnboundedSender<SyncTrigger>,
}

impl CredentialSyncHandle {
    pub fn set_targets(&self, targets: Vec<CredentialSyncTarget>) {
        if *self.targets.borrow() != targets {
            self.targets.send_replace(targets);
        }
    }

    /// Reconcile one profile now instead of waiting for the next cycle.
    pub fn sync_profile_now(&self, profile_id: &str, cause: Option<CredentialSyncCause>) -> bool {
        if let Err(error) = self.triggers.send(SyncTrigger {
            profile_id: profile_id.to_owned(),
            cause,
        }) {
            tracing::debug!(
                %profile_id,
                %error,
                "credential sync request dropped because its coordinator stopped"
            );
            return false;
        }
        true
    }
}

pub fn profiles_with_targets(targets: &[CredentialSyncTarget]) -> Vec<String> {
    let mut profiles = BTreeSet::new();
    for target in targets {
        profiles.insert(target.profile_id.clone());
    }
    profiles.into_iter().collect()
}

pub fn enqueue(queue: &mut VecDeque<SyncTrigger>, trigger: SyncTrigger) {
    if trigger.cause.is_none()
        && queue
            .iter()
            .any(|queued| queued.profile_id == trigger.profile_id)
    {
        return;
    }
    queue.push_back(trigger);
}

/// Authentication variables understood by GitHub CLI on github.com and enterprise hosts.
pub const GITHUB_AUTHENTICATION_ENVIRONMENT: [&str; 4] = [
    "GH_TOKEN",
    "GITHUB_TOKEN",
    "GH_ENTERPRISE_TOKEN",
    "GITHUB_ENTERPRISE_TOKEN",
];

/// A credential-free launch removes these after environment composition.
pub fn remove_github_authentication_environment(
    environment: &mut std::collections::BTreeMap<String, String>,
) {
    environment.retain(|key, _| {
        !GITHUB_AUTHENTICATION_ENVIRONMENT.iter().any(|name| {
            if cfg!(windows) {
                key.eq_ignore_ascii_case(name)
            } else {
                key == name
            }
        })
    });
}

#[cfg(test)]
mod tests;

/// Copied native logins which may rotate a grant in a staged home.
/// Paths come from the harness configuration; database exports are push-only.
pub fn copied_login_relative_path(kind: HarnessKind) -> Option<&'static Path> {
    match kind {
        HarnessKind::OpenCode | HarnessKind::Dsh => None,
        _ => Some(Path::new(kind.credential_file_name())),
    }
}

pub fn harvestable_login_bytes(kind: HarnessKind, bytes: &[u8]) -> Result<bool> {
    if copied_login_relative_path(kind).is_none() {
        return Ok(false);
    }
    validate_credential_payload(kind, bytes)?;
    Ok(!kind.copies_omit_refresh_token() || credential_holds_refresh_token(kind, bytes))
}

/// Read only a copied regular file, never a shared login or linked home.
pub fn read_copied_login(kind: HarnessKind, home: &Path) -> Result<Option<Vec<u8>>> {
    let Some(relative) = copied_login_relative_path(kind) else {
        return Ok(None);
    };
    let mut path = home.to_owned();
    let mut components = std::iter::once(None)
        .chain(relative.components().map(Some))
        .peekable();
    while let Some(component) = components.next() {
        if let Some(component) = component {
            path.push(component);
        }
        match std::fs::symlink_metadata(&path) {
            Ok(metadata) if metadata.file_type().is_symlink() => return Ok(None),
            Ok(metadata) if components.peek().is_some() && !metadata.is_dir() => return Ok(None),
            Ok(metadata) if components.peek().is_none() && !metadata.is_file() => return Ok(None),
            Ok(_) => (),
            Err(error)
                if matches!(
                    error.kind(),
                    std::io::ErrorKind::NotFound | std::io::ErrorKind::NotADirectory
                ) =>
            {
                return Ok(None);
            }
            Err(error) => return Err(error.into()),
        }
    }
    // The walk above already skipped anything that was not a regular file, or a
    // component that was not a directory; a path swapped since then is skipped
    // the same way.
    match crate::regular_file::read_regular_file(&path) {
        Ok(RegularFile::Bytes(bytes)) => Ok(Some(bytes)),
        Ok(RegularFile::Absent | RegularFile::NotRegular) => Ok(None),
        Err(error) if error.kind() == std::io::ErrorKind::NotADirectory => Ok(None),
        Err(error) => Err(error.into()),
    }
}

/// A retired source must still hold a refresh grant when its harness strips
/// grants from ordinary copies. Destination copies may legitimately be stripped.
pub fn read_harvestable_copied_login(kind: HarnessKind, home: &Path) -> Result<Option<Vec<u8>>> {
    let Some(bytes) = read_copied_login(kind, home)? else {
        return Ok(None);
    };
    Ok(harvestable_login_bytes(kind, &bytes)?.then_some(bytes))
}

/// Daemon-owned authority for one Move's copied source login.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PendingRetiredLogin {
    pub operation_id: String,
    pub source_profile_id: String,
    pub harness_kind: HarnessKind,
    pub store_id: String,
}

/// Secret, connection-only retired login. Never put this in relay observations.
#[derive(Clone, PartialEq, Serialize, Deserialize)]
pub struct RetiredLoginSnapshot {
    pub id: String,
    pub profile_id: String,
    pub harness: HarnessKind,
    pub store_id: String,
    pub login_relative_path: PathBuf,
    #[serde(with = "retired_login_base64")]
    pub bytes: Vec<u8>,
}

impl std::fmt::Debug for RetiredLoginSnapshot {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("RetiredLoginSnapshot")
            .field("id", &self.id)
            .field("profile_id", &self.profile_id)
            .field("harness", &self.harness)
            .finish_non_exhaustive()
    }
}

// Two MiB raw plus JSON metadata expands to at most about 2.7 MiB in
// base64, leaving ample envelope room under the documented 8 MiB relay frame.
pub const RETIRED_LOGIN_PAGE_RAW_BYTES: usize = crate::relay::MAX_FRAME_BYTES / 4;

mod retired_login_base64 {
    use base64::{Engine as _, engine::general_purpose::STANDARD};
    use serde::{Deserialize, Deserializer, Serializer};
    pub fn serialize<S: Serializer>(bytes: &[u8], serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&STANDARD.encode(bytes))
    }
    pub fn deserialize<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Vec<u8>, D::Error> {
        STANDARD
            .decode(String::deserialize(deserializer)?)
            .map_err(serde::de::Error::custom)
    }
}
