//! Claude Code quota polling, OAuth renewal, and `/usage` parsing.
//!
//! The Claude ACP agent exposes token usage over ACP, but the subscription
//! quota shown by Claude Code lives behind its local `/usage` command.  Keep
//! this module independent from the UI state machine so the parser can be
//! tested against captured command output without spawning `claude`.

use std::collections::{BTreeSet, HashMap};
use std::fmt;
use std::path::PathBuf;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use mj_core::credentials::{
    Admission, GrantFacts, RefreshDecision, RefreshRule, Refusal, exchange_renewed,
    refresh_decision, refresh_due_at, refresh_token_fingerprint,
};
use serde_json::Value;

use crate::targets::{CancellableProcessExecutor, CommandExecutor, CommandOutput, CommandSpec};

const USAGE_TIMEOUT: Duration = Duration::from_secs(20);
/// How long macOS lets Claude Code's own `/usage` run. It is the bound the
/// whole check ran under before the login exchange stopped sharing it.
const CLI_USAGE_TIMEOUT: Duration = Duration::from_secs(60);
const USAGE_URL: &str = "https://api.anthropic.com/api/oauth/usage";
// The reset-grant endpoint uses the CLI surface to determine eligibility.
const USAGE_USER_AGENT: &str = "claude-cli/2.1.283 (external, cli)";

/// Quota-row copy when the stored Claude OAuth access token is past `expiresAt`.
pub const LOGIN_EXPIRED: &str = "login expired";

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ClaudeUsageReport {
    pub monthly_price_usd: Option<u32>,
    pub paid_credits: Option<mj_client::quota::PaidCredits>,
    pub banked_resets: Option<u64>,
    pub five_hour: Option<ClaudeUsageWindow>,
    pub week: Option<ClaudeUsageWindow>,
    pub scoped_weeks: Vec<(String, ClaudeUsageWindow)>,
    /// PII-free hash of the Anthropic account behind the OAuth login, when the
    /// profile endpoint was read, used to coalesce profiles sharing a login.
    pub account_identity_hash: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ClaudeUsageWindow {
    pub remaining_percent: u8,
    pub duration_seconds: Option<i64>,
    /// Text following `reset` in Claude Code output, without the word itself.
    pub reset_context: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ClaudeUsageError {
    TimedOut,
    NotSignedIn,
    LoginExpired,
    Refresh(String),
    /// The provider refused the refresh token: HTTP 400, 401 or 403 from the
    /// exchange, or Claude Code's warning that the token was consumed. The
    /// same token is not sent again until the stored login changes.
    RefreshRefused(RefusalKind, String),
    Query(String),
    Parse,
    /// The endpoint answered 429. The delay is what `Retry-After` asked for,
    /// when it said.
    RateLimited(Option<Duration>),
}

impl fmt::Display for ClaudeUsageError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::TimedOut => write!(f, "claude /usage timed out"),
            Self::NotSignedIn => write!(f, "Claude Code is not signed in"),
            Self::LoginExpired => write!(f, "{LOGIN_EXPIRED}"),
            Self::Refresh(error) | Self::RefreshRefused(_, error) => {
                write!(f, "refresh Claude login: {error}")
            }
            Self::Query(error) => write!(f, "query Claude usage: {error}"),
            Self::Parse => write!(f, "could not parse claude /usage output"),
            Self::RateLimited(_) => write!(f, "rate limited"),
        }
    }
}

/// How the provider refused a refresh token.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RefusalKind {
    /// The token exchange answered this HTTP status: 400, 401 or 403. The
    /// status alone does not say why (a spent or revoked grant, and a rejected
    /// client ID, answer alike).
    Http(u16),
    /// The exchange succeeded and the organization's sign-in policy refused the
    /// new login, which consumed the refresh token.
    SignInPolicy,
}

/// Whether the usage query asks the CLI directly: macOS, where the login lives
/// in the Keychain.
const fn queries_through_cli() -> bool {
    cfg!(target_os = "macos")
}

/// Whether a usage query or grant renewal for the profile at `home` can
/// resolve the `claude` program: always where the query goes through the CLI,
/// otherwise only with a stored login that has a refresh token (the one
/// renewal that needs the CLI; without one, `query_with_runtime` and
/// `refresh_grant_if_due` finish without it). Reads the login file.
#[cfg(unix)]
pub(crate) fn runs_cli(home: &std::path::Path) -> bool {
    queries_through_cli()
        || std::fs::read(home.join(".credentials.json"))
            .ok()
            .and_then(|bytes| serde_json::from_slice::<Value>(&bytes).ok())
            .is_some_and(|credentials| oauth_has_refresh_token(&credentials))
}

/// Query the same OAuth usage endpoint as Claude Code's interactive `/usage`,
/// except on macOS, where Claude Code is asked directly.
///
/// The endpoint is authenticated with the access token from the profile home's
/// `.credentials.json`. On macOS that file does not exist: Claude Code keeps
/// the credentials in the Keychain, where only Claude Code itself reads them.
/// The API has no token to send there, so its print-mode `/usage` output is
/// the only quota macOS can report.
pub async fn query(
    home: PathBuf,
    environment: HashMap<String, String>,
) -> Result<ClaudeUsageReport, ClaudeUsageError> {
    if queries_through_cli() {
        // Master's behaviour, unchanged: the CLI runs with no check of the slot's
        // refusal record, so inside Claude Code's own 5-minute refresh window it
        // is a second refresher (#1861).
        let program = ClaudeLauncher::Managed.locate(&environment).await?;
        let executor = Arc::new(CancellableProcessExecutor::with_timeout(CLI_USAGE_TIMEOUT));
        let _cancel = executor.cancel_on_drop();
        let mut report = query_cli_with(environment, executor.clone(), program).await?;
        let source = LoginSource::Keychain {
            lock_marker: home.join(".credentials.json"),
            security: executor,
        };
        match source.read().await {
            Ok(credentials) => report.monthly_price_usd = monthly_price_usd(&credentials),
            Err(error) => tracing::warn!(%error, "Claude subscription price unavailable"),
        }
        return Ok(report);
    }
    // The login exchange runs under no deadline of mj's and survives this
    // future being dropped: see `run_claude_refresh`.
    let executor = Arc::new(crate::targets::ProcessExecutor);
    query_with_runtime(
        home,
        environment,
        USAGE_URL,
        executor,
        ClaudeLauncher::Managed,
    )
    .await
}

/// Where a host renewal gets its `claude`.
#[derive(Debug, Clone)]
pub enum ClaudeLauncher {
    /// This host's Claude Code, or the pinned installation prepared by the
    /// same resolver as bare workers.
    Managed,
    /// A program chosen by the caller (tests).
    #[doc(hidden)]
    Program(PathBuf),
}

type ClaudeProgram = crate::quota_harness::QuotaProgram;

impl ClaudeLauncher {
    /// Resolve the program, installing the pinned Claude Code when this host
    /// has none yet. A failure says why no `claude` can run, so it is
    /// reported on every renewal that needs it.
    async fn locate(
        &self,
        environment: &HashMap<String, String>,
    ) -> Result<ClaudeProgram, ClaudeUsageError> {
        match self {
            Self::Program(command) => Ok(ClaudeProgram {
                command: crate::quota_harness::command_text(command)
                    .map_err(|error| ClaudeUsageError::Refresh(error.to_string()))?,
                environment: HashMap::new(),
                _installation: None,
            }),
            Self::Managed => {
                crate::quota_harness::locate(mj_core::config::HarnessKind::Claude, environment)
                    .await
                    .map_err(|error| ClaudeUsageError::Refresh(format!("{error:#}")))
            }
        }
    }
}

/// Admit one login renewal, which the daemon's handoff waits for once it has
/// begun: Anthropic spends the refresh token before `claude auth login`
/// persists the new one, so the exchange must not be cut short. Refused while
/// a handoff is waiting; the next daemon redoes the renewal from the file.
fn admit_renewal(
    gate: &Arc<crate::upgrade::Gate>,
) -> Result<crate::upgrade::Work, ClaudeUsageError> {
    gate.enter_unless_draining("Claude login renewal")
        .map_err(|error| ClaudeUsageError::Refresh(format!("{error:#}")))
}

/// Read the quota out of Claude Code's own `/usage` output.
async fn query_cli_with(
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    program: ClaudeProgram,
) -> Result<ClaudeUsageReport, ClaudeUsageError> {
    let output = run_claude_usage(environment, executor, "read Claude usage", program)
        .await
        .map_err(ClaudeUsageError::Query)?;
    // Claude Code reports a missing login on stdout and exits zero, so both
    // streams are read before the status is judged.
    let text = format!(
        "{}{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
    // A report that parses is the answer. Classifying first would let the
    // free-form sections below the windows decide the result: a skill or MCP
    // server whose name happens to contain "unauthorized" is not a login
    // failure.
    if output.status == 0
        && let Some(report) = parse_cli_usage(&text)
    {
        return Ok(report);
    }
    if is_authentication_error(&text) {
        return Err(ClaudeUsageError::NotSignedIn);
    }
    if output.status != 0 {
        return Err(ClaudeUsageError::Query(format!(
            "claude /usage exited with status {}",
            output.status
        )));
    }
    Err(ClaudeUsageError::Parse)
}

#[cfg(test)]
async fn query_with(
    home: PathBuf,
    environment: HashMap<String, String>,
    usage_url: &str,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
) -> Result<ClaudeUsageReport, ClaudeUsageError> {
    query_with_runtime(
        home,
        environment,
        usage_url,
        executor,
        ClaudeLauncher::Program(PathBuf::from("claude")),
    )
    .await
}

async fn query_with_runtime(
    home: PathBuf,
    environment: HashMap<String, String>,
    usage_url: &str,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    launcher: ClaudeLauncher,
) -> Result<ClaudeUsageReport, ClaudeUsageError> {
    let client = reqwest::Client::builder()
        .timeout(USAGE_TIMEOUT)
        .build()
        .map_err(|error| ClaudeUsageError::Query(error.to_string()))?;
    // The slot's owner reads the stored login: it alone classifies it, so a
    // sign-out seen here ends the refusal record, and a read that fails keeps
    // it. It also renews a login that expired, so the probe acts only on what
    // the owner returned.
    let found = renew_login(
        &LoginSource::File { home: home.clone() },
        Reason::Usage {
            rejected_token: None,
        },
        mj_core::clock::epoch_millis(),
        environment.clone(),
        executor.clone(),
        &launcher,
        crate::upgrade::gate(),
    )
    .await?;
    // Whether this probe has already spent the refresh token: the owner's own
    // answer, so the retry below can exchange only when it has not.
    let (credentials, exchanged) = match found {
        Found::Renewed {
            by_this_call,
            credentials,
        } => (credentials, by_this_call),
        Found::Current { credentials, .. } | Found::NotRefreshable { credentials } => {
            (credentials, false)
        }
        Found::NotSignedIn => return Err(ClaudeUsageError::NotSignedIn),
        // Expired and nothing to renew it with: no request to the endpoint.
        Found::Expired => return Err(ClaudeUsageError::LoginExpired),
        Found::Deferred => {
            return Err(ClaudeUsageError::Refresh(
                "the login renewal waits for the daemon handoff".into(),
            ));
        }
        Found::Refused(kind) => {
            return Err(ClaudeUsageError::RefreshRefused(
                kind,
                kind.describe().to_owned(),
            ));
        }
    };
    // The login the owner returned is used as it is: if its token has expired
    // meanwhile, the endpoint's 401 or 403 says so, and the retry renews at
    // most once per probe.
    let token = stored_access_token(&credentials)?;
    match query_api(&client, usage_url, token, &credentials).await {
        Err(ClaudeUsageError::LoginExpired)
            if !exchanged && oauth_has_refresh_token(&credentials) =>
        {
            refresh_and_retry(
                &client,
                usage_url,
                home,
                environment,
                executor,
                Some(token.to_owned()),
                launcher,
            )
            .await
        }
        result => result,
    }
}

async fn query_api(
    client: &reqwest::Client,
    usage_url: &str,
    token: &str,
    credentials: &Value,
) -> Result<ClaudeUsageReport, ClaudeUsageError> {
    let mut url = reqwest::Url::parse(usage_url)
        .map_err(|error| ClaudeUsageError::Query(error.to_string()))?;
    url.query_pairs_mut().append_pair("cedar_ember", "1");
    let payload = query_oauth_json(client, url, token, USAGE_TIMEOUT, None).await?;
    let mut report = parse_api_usage(&payload).ok_or(ClaudeUsageError::Parse)?;
    report.monthly_price_usd = monthly_price_usd(credentials);
    if let Some(extra) = payload
        .get("extra_usage")
        .filter(|extra| extra.get("is_enabled").and_then(Value::as_bool) == Some(true))
    {
        let (account_identity_hash, credits) =
            query_paid_credits(client, usage_url, token, extra).await;
        report.account_identity_hash = account_identity_hash;
        match credits {
            Ok(credits) => report.paid_credits = Some(credits),
            Err(error) => tracing::warn!(%error, "Claude paid-credit balance unavailable"),
        }
    }
    Ok(report)
}

async fn query_oauth_json(
    client: &reqwest::Client,
    url: reqwest::Url,
    token: &str,
    timeout: Duration,
    organization: Option<&str>,
) -> Result<Value, ClaudeUsageError> {
    let mut request = client
        .get(url)
        .timeout(timeout)
        .header(reqwest::header::USER_AGENT, USAGE_USER_AGENT)
        .bearer_auth(token)
        .header("anthropic-beta", "oauth-2025-04-20")
        .header("anthropic-version", "2023-06-01");
    if let Some(organization) = organization {
        request = request.header("x-organization-uuid", organization);
    }
    let response = request.send().await.map_err(|error| {
        if error.is_timeout() {
            ClaudeUsageError::TimedOut
        } else {
            ClaudeUsageError::Query(error.to_string())
        }
    })?;
    if matches!(response.status().as_u16(), 401 | 403) {
        return Err(ClaudeUsageError::LoginExpired);
    }
    if response.status() == reqwest::StatusCode::TOO_MANY_REQUESTS {
        return Err(ClaudeUsageError::RateLimited(
            crate::quota::retry_after_header(response.headers()),
        ));
    }
    if !response.status().is_success() {
        return Err(ClaudeUsageError::Query(format!(
            "HTTP {}",
            response.status()
        )));
    }
    response
        .json()
        .await
        .map_err(|error| ClaudeUsageError::Query(error.to_string()))
}

/// The wallet balance plus the account identity from the profile answer. The
/// identity is returned whenever the profile read succeeded, even if the
/// wallet read failed afterwards.
async fn query_paid_credits(
    client: &reqwest::Client,
    usage_url: &str,
    token: &str,
    extra: &Value,
) -> (
    Option<String>,
    Result<mj_client::quota::PaidCredits, ClaudeUsageError>,
) {
    let invalid = || ClaudeUsageError::Query("invalid paid-credit balance or spending cap".into());
    let mut url = match reqwest::Url::parse(usage_url) {
        Ok(url) => url,
        Err(_) => return (None, Err(invalid())),
    };
    url.set_path("/api/oauth/profile");
    url.set_query(None);
    let profile =
        match query_oauth_json(client, url.clone(), token, Duration::from_secs(5), None).await {
            Ok(profile) => profile,
            Err(error) => return (None, Err(error)),
        };
    let account_identity_hash = ["/account/uuid", "/organization/uuid", "/account/email"]
        .iter()
        .find_map(|path| profile.pointer(path).and_then(Value::as_str))
        .filter(|id| !id.trim().is_empty())
        .map(|id| {
            mj_client::quota::hash_account_identity(mj_core::config::HarnessKind::Claude, id)
        });
    let result = async {
        let organization = profile
            .pointer("/organization/uuid")
            .and_then(Value::as_str)
            .filter(|id| !id.is_empty())
            .ok_or_else(invalid)?;
        url.set_path("/api/oauth/organizations/");
        url.path_segments_mut()
            .map_err(|_| invalid())?
            .pop_if_empty()
            .push(organization)
            .push("prepaid")
            .push("credits");
        let wallet = query_oauth_json(
            client,
            url,
            token,
            Duration::from_secs(5),
            Some(organization),
        )
        .await?;
        let mut balance = wallet
            .get("amount")
            .and_then(Value::as_f64)
            .ok_or_else(invalid)?;
        if let Some(limit) = extra.get("monthly_limit").filter(|value| !value.is_null()) {
            let limit = limit.as_f64().ok_or_else(invalid)?;
            let used = extra
                .get("used_credits")
                .and_then(Value::as_f64)
                .ok_or_else(invalid)?;
            balance = balance.min(limit - used);
        } else if extra.get("monthly_limit").is_none() {
            return Err(invalid());
        }
        if let (Some(spend), Some(funds)) = (
            extra.get("currency").and_then(Value::as_str),
            wallet.get("currency").and_then(Value::as_str),
        ) && !spend.eq_ignore_ascii_case(funds)
        {
            return Err(ClaudeUsageError::Query(
                "paid-credit currencies disagree".into(),
            ));
        }
        mj_client::quota::PaidCredits::limited(balance).ok_or_else(invalid)
    }
    .await;
    (account_identity_hash, result)
}

async fn refresh_and_retry(
    client: &reqwest::Client,
    usage_url: &str,
    home: PathBuf,
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    rejected_token: Option<String>,
    launcher: ClaudeLauncher,
) -> Result<ClaudeUsageReport, ClaudeUsageError> {
    // The usage query renews through the same owner as the daemon's scheduled
    // check: one function per login slot may spend this refresh token.
    let source = LoginSource::File { home: home.clone() };
    let found = renew_login(
        &source,
        Reason::Usage {
            rejected_token: rejected_token.as_deref(),
        },
        mj_core::clock::epoch_millis(),
        environment,
        executor,
        &launcher,
        crate::upgrade::gate(),
    )
    .await?;
    let credentials = match found {
        Found::Renewed { credentials, .. } => credentials,
        // Not due after all: another process replaced the login first.
        Found::Current { credentials, .. } => credentials,
        Found::NotSignedIn => return Err(ClaudeUsageError::NotSignedIn),
        Found::NotRefreshable { .. } | Found::Expired => {
            return Err(ClaudeUsageError::Refresh(
                "the login has no refresh token to renew".into(),
            ));
        }
        Found::Deferred => {
            return Err(ClaudeUsageError::Refresh(
                "the login renewal waits for the daemon handoff".into(),
            ));
        }
        Found::Refused(kind) => {
            return Err(ClaudeUsageError::RefreshRefused(
                kind,
                kind.describe().to_owned(),
            ));
        }
    };
    let token = stored_access_token(&credentials)
        .map_err(|error| ClaudeUsageError::Refresh(error.to_string()))?;
    query_api(client, usage_url, token, &credentials).await
}

pub use mj_core::credentials::CLAUDE_GRANT_REFRESH_LEAD as GRANT_REFRESH_LEAD;

/// When a login expiring at `expires_at_ms` is due for renewal.
pub fn grant_due_at(expires_at_ms: i64) -> i64 {
    refresh_due_at(
        claude_refresh_rule(),
        &GrantFacts {
            refreshable: true,
            expires_at_ms: Some(expires_at_ms),
            lifetime_ms: None,
            refusal: Refusal::None,
            access_present: true,
            refresh_fingerprint: None,
            refused_fingerprint: None,
        },
    )
    .unwrap_or(i64::MAX)
}

fn claude_refresh_rule() -> RefreshRule {
    mj_core::config::HarnessKind::Claude
        .refresh_rule()
        .expect("Claude logins are refreshed ahead of expiry")
}

/// What [`refresh_grant_if_due`] found.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GrantRefresh {
    /// Nothing to refresh: no login here, or it carries no refresh token.
    NotRefreshable,
    /// Enough lifetime remains. The login becomes due at this epoch time.
    Current { due_at_ms: i64 },
    /// Due, but a daemon handoff is waiting. The renewal did not start; the
    /// next daemon decides again from the file.
    Deferred,
    /// The provider refused this login's refresh token, now or on an earlier
    /// check. It is not sent again until the stored login changes.
    Refused { kind: RefusalKind },
    /// The login was renewed, by this call or by another daemon that held the
    /// native lock first. `expires_at_ms` is the new expiry.
    Renewed {
        by_this_call: bool,
        expires_at_ms: Option<i64>,
    },
}

pub struct GrantRefreshTrigger<'a> {
    pub now_ms: i64,
    /// Identity of the access token used by the authentication-failed turn.
    pub rejected_logins: &'a BTreeSet<String>,
}

/// Renew the profile's login when refused or when less than
/// [`GRANT_REFRESH_LEAD`] remains, under the native locks with a reread, so only
/// one of several daemons sharing the home exchanges the refresh token. This
/// is the grant's only refresher: copies handed to harnesses carry no refresh
/// token. The decision does not consult the usage API's rate-limit hold, which
/// covers usage requests only.
pub async fn refresh_grant_if_due(
    source: LoginSource,
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    launcher: &ClaudeLauncher,
    gate: &Arc<crate::upgrade::Gate>,
    trigger: GrantRefreshTrigger<'_>,
) -> Result<GrantRefresh, ClaudeUsageError> {
    let found = renew_login(
        &source,
        Reason::Scheduled {
            rejected_logins: trigger.rejected_logins,
        },
        trigger.now_ms,
        environment,
        executor,
        launcher,
        gate,
    )
    .await?;
    Ok(match found {
        Found::NotSignedIn | Found::NotRefreshable { .. } | Found::Expired => {
            GrantRefresh::NotRefreshable
        }
        Found::Current { due_at_ms, .. } => GrantRefresh::Current { due_at_ms },
        Found::Deferred => GrantRefresh::Deferred,
        Found::Refused(kind) => GrantRefresh::Refused { kind },
        Found::Renewed {
            by_this_call,
            credentials,
        } => GrantRefresh::Renewed {
            by_this_call,
            expires_at_ms: credentials.get("claudeAiOauth").and_then(oauth_expires_at),
        },
    })
}

/// Why a renewal is asked for: it sets the rule and the evidence of refusal.
#[derive(Clone, Copy)]
enum Reason<'a> {
    /// The daemon's scheduled check: due ahead of expiry, or when a session's
    /// turn was refused on this login.
    Scheduled {
        rejected_logins: &'a BTreeSet<String>,
    },
    /// A usage request found the login expired or refused.
    Usage { rejected_token: Option<&'a str> },
}

/// What the renewal owner found.
enum Found {
    /// The login is confirmed missing: a sign-out, which ends the slot's
    /// refusal record.
    NotSignedIn,
    /// This process cannot renew the login (no refresh token, or no expiry to
    /// go by) and its access token has not expired. It is the login as the
    /// owner read it.
    NotRefreshable {
        credentials: Value,
    },
    /// The login holds no refresh token and its access token has expired, by
    /// the one expiry rule ([`oauth_access_token`]): nothing can renew it, and
    /// it is no use to ask the endpoint.
    Expired,
    Current {
        due_at_ms: i64,
        credentials: Value,
    },
    Deferred,
    Renewed {
        by_this_call: bool,
        credentials: Value,
    },
    Refused(RefusalKind),
}

impl RefusalKind {
    /// What the usage error and the log say, without anything the provider sent.
    pub fn describe(self) -> &'static str {
        match self {
            Self::Http(400) => "the provider refused the refresh token (HTTP 400)",
            Self::Http(401) => "the provider refused the refresh token (HTTP 401)",
            Self::Http(_) => "the provider refused the refresh token (HTTP 403)",
            Self::SignInPolicy => {
                "the provider's sign-in policy refused the renewed login, which consumed the refresh token"
            }
        }
    }
}

/// A login slot: who may renew it, and the one record of it. The record is the
/// refresh token the provider refused, and how; it lives in this process's
/// memory, so a restarted daemon (an upgrade that fixed a client ID, say) tries
/// once more and records it again.
#[derive(Default)]
struct Slot {
    /// Held by whoever is renewing. An owned guard moves into the blocking
    /// work that runs `claude auth login`, so the renewal outlives a caller
    /// that is dropped, and its outcome is recorded before the slot is free.
    owner: Arc<tokio::sync::Mutex<()>>,
    record: std::sync::Mutex<Record>,
}

/// The refusal record, with a version that grows on every change. A reader
/// that observes the stored login snapshots the version first and may change
/// the record afterwards only if the version is still the one it saw: an
/// observation that another change overtook (a refusal recorded for a newer
/// login while this read was in flight) cannot change the record. The lock is
/// held for the snapshot and the compare-and-change, never across a read of
/// the login.
#[derive(Default)]
struct Record {
    refused: Option<(u64, RefusalKind)>,
    version: u64,
}

impl Slot {
    fn version(&self) -> u64 {
        self.record.lock().expect("slot record poisoned").version
    }

    /// The refusal as it stands now: the token and how it was refused, read
    /// together so an answer built from it agrees with itself.
    fn refused(&self) -> Option<(u64, RefusalKind)> {
        self.record.lock().expect("slot record poisoned").refused
    }

    /// Set the record, whatever it was: for the exchange's own outcome and for
    /// tests. Every change bumps the version.
    fn set_refused(&self, refused: Option<(u64, RefusalKind)>) {
        let mut record = self.record.lock().expect("slot record poisoned");
        record.refused = refused;
        record.version += 1;
    }

    /// A login confirmed missing ends the record, if nothing changed it since
    /// `seen`, the version before the read.
    fn end_record_on_sign_out(&self, seen: u64) {
        let mut record = self.record.lock().expect("slot record poisoned");
        if record.version == seen && record.refused.is_some() {
            record.refused = None;
            record.version += 1;
        }
    }

    /// A changed login is not the one that was refused: the record ends, if
    /// nothing changed it since `seen`, the version before the read.
    fn end_record_if_login_changed(&self, seen: u64, current: Option<u64>) {
        let mut record = self.record.lock().expect("slot record poisoned");
        if record.version == seen
            && record
                .refused
                .is_some_and(|(refused, _)| Some(refused) != current)
        {
            record.refused = None;
            record.version += 1;
        }
    }

    /// What the exchange left: a refusal is recorded against the token that was
    /// spent, a success ends the record, and a failure that is not a refusal
    /// (a network error, a server error) leaves it as it was.
    fn record(&self, output: &anyhow::Result<CommandOutput>, spent: Option<u64>) {
        let Ok(output) = output else { return };
        match refresh_outcome(output) {
            Ok(()) => self.set_refused(None),
            Err(ClaudeUsageError::RefreshRefused(kind, _)) => {
                self.set_refused(spent.map(|fingerprint| (fingerprint, kind)));
            }
            Err(_) => {}
        }
    }
}

type Slots = std::sync::Mutex<HashMap<PathBuf, Arc<Slot>>>;

static SLOTS: OnceLock<Slots> = OnceLock::new();

/// The slot's record, keyed by the canonical directory of its credential file,
/// the one `lock_slot` names: two profile ids on one home share it. Holding
/// its lock is holding the slot's renewal: the daemon has one place that can
/// spend a Claude refresh token, whichever path asked.
async fn slot_record(source: &LoginSource) -> Result<Arc<Slot>, ClaudeUsageError> {
    let marker = source.marker();
    let directory = marker.parent().map(PathBuf::from).unwrap_or_default();
    let canonical = tokio::fs::canonicalize(&directory)
        .await
        .unwrap_or(directory);
    let key = mj_core::credentials::lock_slot(mj_core::config::HarnessKind::Claude, &canonical)
        .map(|spec| spec.home)
        .unwrap_or(canonical);
    let mut slots = SLOTS
        .get_or_init(Default::default)
        .lock()
        .expect("login slots poisoned");
    Ok(slots.entry(key).or_default().clone())
}

/// The slot's only renewer: finds the slot, then [`renew_slot`] does the work.
async fn renew_login(
    source: &LoginSource,
    reason: Reason<'_>,
    now_ms: i64,
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    launcher: &ClaudeLauncher,
    gate: &Arc<crate::upgrade::Gate>,
) -> Result<Found, ClaudeUsageError> {
    // `now_ms` was sampled by the caller just before this call: the time since
    // is counted from here, so a wait for the slot is counted too.
    let started = std::time::Instant::now();
    let slot = slot_record(source).await?;
    renew_slot(
        &slot,
        source,
        reason,
        Clock { now_ms, started },
        environment,
        executor,
        launcher,
        gate,
    )
    .await
}

/// The caller's reading of the clock, and how long ago it was taken.
#[derive(Clone, Copy)]
struct Clock {
    now_ms: i64,
    started: std::time::Instant,
}

impl Clock {
    /// Now, by the caller's clock plus the time since it was read.
    fn now(&self) -> i64 {
        self.now_ms
            .saturating_add(i64::try_from(self.started.elapsed().as_millis()).unwrap_or(i64::MAX))
    }
}

/// The one owner of exchange decisions: all callers, the scheduled check and
/// the usage query, go through here. It reads the stored login and decides
/// with no exclusive hold; only a verdict that needs an exchange (due, and not
/// refused) takes the slot, then the native locks, rereads, decides again under
/// them, exchanges, and records the outcome. A read that needs no exchange does
/// not wait for a renewal that is running: a probe that finds a valid access
/// token uses it, which is as good as it was when that renewal began.
#[allow(clippy::too_many_arguments)]
async fn renew_slot(
    slot: &Arc<Slot>,
    source: &LoginSource,
    reason: Reason<'_>,
    clock: Clock,
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    launcher: &ClaudeLauncher,
    gate: &Arc<crate::upgrade::Gate>,
) -> Result<Found, ClaudeUsageError> {
    let rule = match reason {
        Reason::Scheduled { .. } => claude_refresh_rule(),
        Reason::Usage { .. } => RefreshRule::AT_EXPIRY,
    };
    // Whether this process could spend the login, and when it is due. A
    // refresh token the login lacks, or (for the scheduled check) an expiry it
    // does not name, leaves nothing to renew.
    let facts = |credentials: &Value, at_ms: i64, refused: Option<u64>| -> GrantFacts {
        let expires_at_ms = credentials.get("claudeAiOauth").and_then(oauth_expires_at);
        let token = oauth_access_token(credentials, at_ms).ok();
        let access_refused = match reason {
            Reason::Scheduled { rejected_logins } => token.is_some_and(|token| {
                rejected_logins.contains(&mj_core::credentials::credential_fingerprint(
                    token.as_bytes(),
                ))
            }),
            Reason::Usage { rejected_token } => token.is_none() || token == rejected_token,
        };
        GrantFacts {
            refreshable: oauth_has_refresh_token(credentials)
                && (expires_at_ms.is_some() || matches!(reason, Reason::Usage { .. })),
            expires_at_ms,
            lifetime_ms: None,
            refusal: if access_refused {
                Refusal::Refused
            } else {
                Refusal::None
            },
            access_present: credentials
                .pointer("/claudeAiOauth/accessToken")
                .and_then(Value::as_str)
                .is_some_and(|token| !token.is_empty()),
            refresh_fingerprint: exchange_fingerprint(credentials),
            refused_fingerprint: refused,
        }
    };
    // The record's own short lock covers its changes; the exclusive hold is
    // for exchanging. The version is taken before the read: what this read saw
    // may change the record only if nothing else has since. A login confirmed
    // missing is a sign-out: the record of its refusal ends with it. A read
    // that merely failed keeps the record, because the refused token may still
    // be stored.
    let seen = slot.version();
    let credentials = match source.read_stored().await? {
        Some(credentials) => credentials,
        None => {
            slot.end_record_on_sign_out(seen);
            return Ok(Found::NotSignedIn);
        }
    };
    // Every decision is judged at the moment of the read it uses, after any
    // wait for the slot and for the locks.
    let first_ms = clock.now();
    slot.end_record_if_login_changed(
        seen,
        facts(&credentials, first_ms, None).refresh_fingerprint,
    );
    // One read of the record serves the decision and the answer built from it.
    let record = slot.refused();
    let refusal_kind =
        |record: Option<(u64, RefusalKind)>| record.map_or(RefusalKind::Http(0), |(_, kind)| kind);
    let first = facts(
        &credentials,
        first_ms,
        record.map(|(fingerprint, _)| fingerprint),
    );
    match refresh_decision(rule, &first, first_ms, Admission::Open, None) {
        RefreshDecision::Wait { due_at_ms: None } => {
            return Ok(unrenewable(credentials, first_ms));
        }
        RefreshDecision::Wait {
            due_at_ms: Some(due_at_ms),
        } => {
            return Ok(Found::Current {
                due_at_ms,
                credentials,
            });
        }
        RefreshDecision::Refused => return Ok(Found::Refused(refusal_kind(record))),
        // A usage request takes a login it can use as it finds it.
        RefreshDecision::Reuse => {
            return Ok(Found::Renewed {
                by_this_call: false,
                credentials,
            });
        }
        RefreshDecision::Lock => {}
        RefreshDecision::Defer(_) | RefreshDecision::Exchange => {
            return Err(ClaudeUsageError::Refresh(
                "the renewal decision skipped the lock".into(),
            ));
        }
    }
    // An exchange is needed: now the exclusive hold, for the rest of the step.
    let ownership = slot.owner.clone().lock_owned().await;
    // Find a runnable `claude` first: with none, say so on every attempt
    // rather than strip copies nothing can renew.
    let program = launcher.locate(&environment).await?;
    // Admission covers the exchange only, from here until the new login is
    // persisted (it moves into the subprocess's thread with the locks). A
    // waiting handoff is not delayed by a renewal that has not begun.
    let admission = match admit_renewal(gate) {
        Ok(admission) => admission,
        Err(error) => {
            tracing::debug!(%error, "deferring the Claude login renewal until after the daemon handoff");
            // The gate refused: the decision names the deferral.
            return match refresh_decision(rule, &first, clock.now(), Admission::Draining, None) {
                RefreshDecision::Defer(_) => Ok(Found::Deferred),
                _ => Err(error),
            };
        }
    };
    let locks = source.lock().await?;
    let seen = slot.version();
    let Some(active) = source.read_stored().await? else {
        // Signed out while this check waited for the lock.
        slot.end_record_on_sign_out(seen);
        return Ok(Found::NotSignedIn);
    };
    // The waits for the slot and for the lock took time: the reread login is
    // judged at the moment it was read, not at the moment the check began, and
    // a renewal that held the slot meanwhile may have changed it.
    let locked_ms = clock.now();
    slot.end_record_if_login_changed(seen, facts(&active, locked_ms, None).refresh_fingerprint);
    let record = slot.refused();
    let locked = facts(
        &active,
        locked_ms,
        record.map(|(fingerprint, _)| fingerprint),
    );
    match refresh_decision(rule, &first, locked_ms, Admission::Open, Some(&locked)) {
        RefreshDecision::Wait { .. } => return Ok(unrenewable(active, locked_ms)),
        // Another daemon or Claude Code renewed it while this one waited.
        RefreshDecision::Reuse => {
            return Ok(Found::Renewed {
                by_this_call: false,
                credentials: active,
            });
        }
        RefreshDecision::Refused => return Ok(Found::Refused(refusal_kind(record))),
        RefreshDecision::Exchange => {}
        RefreshDecision::Lock | RefreshDecision::Defer(_) => {
            return Err(ClaudeUsageError::Refresh(
                "the renewal decision did not follow the lock".into(),
            ));
        }
    }
    let spent = locked.refresh_fingerprint;
    // The slot and the native locks move into the renewal task, which keeps
    // them through the reread and the outcome; admission goes to the exchange
    // subprocess alone and ends when it is reaped.
    let renewal = Renewal {
        _locks: locks,
        _ownership: ownership,
        slot: Arc::clone(slot),
        spent,
        program,
    };
    match renew_locked(active, source, environment, executor, renewal, admission).await {
        Ok(credentials) => Ok(Found::Renewed {
            by_this_call: true,
            credentials,
        }),
        // The provider refused the token; the exchange already recorded it.
        Err(ClaudeUsageError::RefreshRefused(kind, error)) if spent.is_some() => {
            tracing::warn!(%error, "the provider refused the Claude refresh token; it is not sent again until the login changes");
            Ok(Found::Refused(kind))
        }
        Err(error) => Err(error),
    }
}

/// Where the login a renewal works on is kept, and how Claude Code is told to
/// find it. Built from [`mj_core::config::HarnessKind::login_store`].
#[derive(Clone)]
pub enum LoginSource {
    /// `<home>/.credentials.json`, with `CLAUDE_CONFIG_DIR` pointing at `home`.
    File { home: PathBuf },
    /// The macOS Keychain item every profile shares. `claude auth login` must
    /// run with `CLAUDE_CONFIG_DIR` unset, which is the only way it writes
    /// that item. `lock_marker` is the credential file under `~/.claude`
    /// whose directory carries the locks Claude Code itself takes; `security`
    /// reads the item.
    Keychain {
        lock_marker: PathBuf,
        security: Arc<dyn CommandExecutor + Send + Sync>,
    },
}

impl LoginSource {
    /// Where the Claude profile at `home` keeps its login on this host, for the
    /// scheduled renewal. A Keychain login names its slot by the credential
    /// file under `~/.claude`, whatever profile asked.
    pub fn of_profile(home: &std::path::Path) -> Result<Self, ClaudeUsageError> {
        match mj_core::config::HarnessKind::Claude
            .login_store(mj_core::config::HarnessHost::current(), home)
        {
            mj_core::config::HarnessLoginStore::MacKeychain => Ok(Self::Keychain {
                lock_marker: mj_core::config::HarnessLoginStore::MacKeychain
                    .lock_marker()
                    .map_err(|error| {
                        ClaudeUsageError::Refresh(format!(
                            "could not find where Claude Code locks the Keychain login: {error:#}"
                        ))
                    })?,
                // `security` can wait on a Keychain prompt; the same bound as
                // the other host lookups. A login exchange runs under no
                // deadline.
                security: Arc::new(crate::targets::BoundedProcessExecutor::new(
                    crate::harness_auth::KEYCHAIN_READ_TIMEOUT,
                )),
            }),
            mj_core::config::HarnessLoginStore::File { .. } => Ok(Self::File {
                home: home.to_path_buf(),
            }),
        }
    }

    /// The credential file whose directory names the slot and carries its locks.
    fn marker(&self) -> PathBuf {
        match self {
            Self::File { home } => home.join(".credentials.json"),
            Self::Keychain { lock_marker, .. } => lock_marker.clone(),
        }
    }

    /// Take the native refresh locks every writer of this login takes.
    async fn lock(&self) -> Result<mj_core::credentials::CredentialWriteGuard, ClaudeUsageError> {
        mj_core::credentials::CredentialWriteGuard::acquire(
            mj_core::config::HarnessKind::Claude,
            &self.marker(),
        )
        .await
        .map_err(|error| ClaudeUsageError::Refresh(error.to_string()))
    }

    /// The login as it is stored, told apart from a login that could not be
    /// read: `None` only when it is confirmed missing (no credential file, or
    /// no Keychain item), which is a sign-out. A read that failed, an unreadable
    /// Keychain or a document that does not parse is an error: the stored login
    /// may be there still. A Keychain that cannot be read is never "not signed
    /// in" either: a renewal spends the refresh token, and one started on a
    /// login that merely could not be read would lose the grant.
    async fn read_stored(&self) -> Result<Option<Value>, ClaudeUsageError> {
        let not_json =
            || ClaudeUsageError::Refresh("the stored Claude login is not valid JSON".into());
        match self {
            Self::File { home } => match tokio::fs::read(home.join(".credentials.json")).await {
                Ok(bytes) => serde_json::from_slice(&bytes)
                    .map(Some)
                    .map_err(|_| not_json()),
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
                Err(error) => Err(ClaudeUsageError::Refresh(format!(
                    "could not read the stored Claude login: {:?}",
                    error.kind()
                ))),
            },
            Self::Keychain { security, .. } => {
                let security = Arc::clone(security);
                let login = mj_core::runtime::spawn_blocking(move || {
                    crate::harness_auth::read_claude_keychain_login(&*security)
                })
                .await
                .map_err(|error| ClaudeUsageError::Refresh(format!("worker failed: {error}")))?
                .map_err(|error| ClaudeUsageError::Refresh(format!("{error:#}")))?;
                match login {
                    crate::harness_auth::KeychainLogin::Missing => Ok(None),
                    crate::harness_auth::KeychainLogin::Unreadable { status } => {
                        Err(ClaudeUsageError::Refresh(format!(
                            "the macOS Keychain could not be read (security exited with status {status}); unlock it and the renewal will be retried"
                        )))
                    }
                    crate::harness_auth::KeychainLogin::Present(bytes) => {
                        serde_json::from_slice(&bytes)
                            .map(Some)
                            .map_err(|_| not_json())
                    }
                }
            }
        }
    }

    /// The login as it is now; a login that is not there is "not signed in".
    async fn read(&self) -> Result<Value, ClaudeUsageError> {
        self.read_stored()
            .await?
            .ok_or(ClaudeUsageError::NotSignedIn)
    }

    /// Set the variables `claude auth login` needs to find this login.
    fn configure_environment(&self, environment: &mut HashMap<String, String>) {
        match self {
            Self::File { home } => {
                environment.insert(
                    "CLAUDE_CONFIG_DIR".into(),
                    home.to_string_lossy().into_owned(),
                );
            }
            Self::Keychain { .. } => {
                environment.remove("CLAUDE_CONFIG_DIR");
            }
        }
    }

    /// Point a Keychain renewal at the item the daemon reads and writes. An
    /// inherited `CLAUDE_CONFIG_DIR` would rename the item, and a `USER` from
    /// the profile's environment would change its account (Claude Code names
    /// the account after `USER`): either way the renewed login would land
    /// where nothing reads it, after the old refresh token was spent.
    fn confine_command(&self, command: &mut CommandSpec) {
        if matches!(self, Self::Keychain { .. }) {
            command.env.remove("CLAUDE_CONFIG_DIR");
            command.env_remove.push("CLAUDE_CONFIG_DIR".into());
            command.env_remove.retain(|name| name != "USER");
            command.env.insert(
                "USER".into(),
                crate::harness_auth::claude_keychain_account(),
            );
        }
    }
}

/// What `claude auth login` is sent for a stored login, in the form the
/// command receives it. One function builds it, for the command and for the
/// fingerprint, so the two cannot disagree.
struct ExchangeRequest {
    refresh_token: String,
    /// The scopes joined as the command takes them.
    scopes: String,
    /// An empty client ID selects Claude's default and overrides an ambient ID
    /// belonging to another account's automation; an omitted one is the same
    /// value.
    client_id: String,
}

impl ExchangeRequest {
    fn of(credentials: &Value) -> Result<Self, ClaudeUsageError> {
        let oauth = &credentials["claudeAiOauth"];
        let refresh_token = oauth["refreshToken"]
            .as_str()
            .filter(|token| !token.is_empty())
            .ok_or_else(|| ClaudeUsageError::Refresh("stored refresh token is missing".into()))?;
        let scopes = oauth["scopes"]
            .as_array()
            .filter(|scopes| !scopes.is_empty())
            .and_then(|scopes| scopes.iter().map(Value::as_str).collect::<Option<Vec<_>>>())
            .filter(|scopes| scopes.iter().all(|scope| !scope.is_empty()))
            .ok_or_else(|| {
                ClaudeUsageError::Refresh("stored OAuth scopes are missing or invalid".into())
            })?;
        Ok(Self {
            refresh_token: refresh_token.to_owned(),
            scopes: scopes.join(" "),
            client_id: oauth["clientId"].as_str().unwrap_or_default().to_owned(),
        })
    }

    /// The variables the command carries them in.
    fn environment(&self) -> [(&'static str, &str); 3] {
        [
            ("CLAUDE_CODE_OAUTH_REFRESH_TOKEN", &self.refresh_token),
            ("CLAUDE_CODE_OAUTH_SCOPES", &self.scopes),
            ("CLAUDE_CODE_OAUTH_CLIENT_ID", &self.client_id),
        ]
    }

    /// The slot's refusal record is keyed on this, so "the stored login
    /// changed" covers any change that alters what the exchange sends (a
    /// corrected `clientId` with the same token) and nothing that does not.
    fn fingerprint(&self) -> u64 {
        refresh_token_fingerprint(
            &self
                .environment()
                .map(|(name, value)| format!("{name}={value}"))
                .join("\0"),
        )
    }
}

fn exchange_fingerprint(credentials: &Value) -> Option<u64> {
    ExchangeRequest::of(credentials)
        .ok()
        .map(|request| request.fingerprint())
}

/// The owner's answer for a login nothing can renew: expired, or not.
fn unrenewable(credentials: Value, at_ms: i64) -> Found {
    if oauth_has_refresh_token(&credentials)
        || !matches!(
            oauth_access_token(&credentials, at_ms),
            Err(ClaudeUsageError::LoginExpired)
        )
    {
        Found::NotRefreshable { credentials }
    } else {
        Found::Expired
    }
}

/// What one login renewal holds from before its first lock until its result is
/// fixed: the native locks and the slot's ownership. The handoff admission is
/// not here: it covers only the exchange subprocess (`run_claude_refresh`).
struct Renewal {
    _locks: mj_core::credentials::CredentialWriteGuard,
    /// The slot's ownership, released last: after the outcome is recorded.
    _ownership: tokio::sync::OwnedMutexGuard<()>,
    slot: Arc<Slot>,
    /// The fingerprint of the refresh token the exchange spends.
    spent: Option<u64>,
    program: ClaudeProgram,
}

/// Run `claude auth login` with the stored refresh token and return the
/// credentials it left, failing when the access token did not change.
///
/// Deciding (done by the caller), exchanging, rereading the stored login and
/// recording the outcome are one serialized step: a task that owns the slot, the
/// native locks and the admission through all of them, and lets go only after
/// the result is fixed, so the value returned is always the reread made under
/// the lock, never a read after it was released. That task also runs to its
/// end if the caller is dropped.
async fn renew_locked(
    active: Value,
    source: &LoginSource,
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    renewal: Renewal,
    admission: crate::upgrade::Work,
) -> Result<Value, ClaudeUsageError> {
    let source = source.clone();
    mj_core::runtime::spawn(async move {
        renew_under_lock(active, &source, environment, executor, renewal, admission).await
    })
    .await
    .map_err(|error| ClaudeUsageError::Refresh(format!("worker failed: {error}")))?
}

async fn renew_under_lock(
    active: Value,
    source: &LoginSource,
    mut environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    renewal: Renewal,
    admission: crate::upgrade::Work,
) -> Result<Value, ClaudeUsageError> {
    let before = active
        .pointer("/claudeAiOauth/accessToken")
        .and_then(Value::as_str)
        .map(str::to_owned);
    source.configure_environment(&mut environment);
    let renewal = Arc::new(renewal);
    let refresh_error =
        run_claude_refresh(active, source, environment, executor, &renewal, admission)
            .await
            .err();
    // Still holding the slot and the locks: what the exchange produced is read
    // before anything else can replace it.
    let outcome = judge_renewed_login(source, before.as_deref(), refresh_error).await;
    drop(renewal);
    outcome
}

/// What the stored login says about the exchange that just ran.
async fn judge_renewed_login(
    source: &LoginSource,
    before: Option<&str>,
    refresh_error: Option<ClaudeUsageError>,
) -> Result<Value, ClaudeUsageError> {
    let credentials = match source.read().await {
        Ok(credentials) => credentials,
        Err(error) => return Err(refresh_error.unwrap_or(error)),
    };
    let token = match oauth_access_token(&credentials, mj_core::clock::epoch_millis()) {
        Ok(token) => token,
        Err(error) => {
            return Err(refresh_error.unwrap_or_else(|| {
                ClaudeUsageError::Refresh(format!(
                    "Claude auth login left no usable access token: {error}"
                ))
            }));
        }
    };
    if !exchange_renewed(before, token) {
        return Err(refresh_error.unwrap_or_else(|| {
            ClaudeUsageError::Refresh("Claude auth login did not renew the access token".to_owned())
        }));
    }
    Ok(credentials)
}

async fn run_claude_usage(
    environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    purpose: &'static str,
    program: ClaudeProgram,
) -> Result<CommandOutput, String> {
    let mut command = CommandSpec::new(
        program.command.clone(),
        ["-p", "/usage", "--no-session-persistence"],
    )
    .purpose(purpose);
    command.env.extend(environment);
    command.env.extend(program.environment.clone());
    mj_core::runtime::spawn_blocking(move || {
        let _program = program;
        executor.execute(&command)
    })
    .await
    .map_err(|error| format!("worker failed: {error}"))?
    .map_err(|error| error.to_string())
}

async fn run_claude_refresh(
    credentials: Value,
    source: &LoginSource,
    mut environment: HashMap<String, String>,
    executor: Arc<dyn CommandExecutor + Send + Sync>,
    renewal: &Arc<Renewal>,
    admission: crate::upgrade::Work,
) -> Result<(), ClaudeUsageError> {
    let request = ExchangeRequest::of(&credentials)?;
    for (name, value) in request.environment() {
        environment.insert(name.into(), value.to_owned());
    }
    let program = &renewal.program;
    let mut command = CommandSpec::new(program.command.clone(), ["auth", "login"]);
    command.env.extend(environment);
    command.env.extend(program.environment.clone());
    source.confine_command(&mut command);
    command.purpose = "refresh Claude login".to_owned();
    command.sensitive_output = true;
    // Once the child starts it runs to its own end. Anthropic spends the
    // refresh token on the first request, so a kill (a mj deadline, or the
    // caller being dropped) before the new login is written loses the grant.
    // Claude Code bounds its own network steps: the token request
    // (`fn(30000, ...)` in `Npe`, CC 2.1.321) and the profile lookup after it
    // (`fn(1e4, ...)`) each time out. The executor therefore has no deadline
    // and no cancellation, and the lock wait is counted apart
    // (`CLAUDE_REFRESH_LOCK_WAIT`).
    let renewal = Arc::clone(renewal);
    let output = mj_core::runtime::spawn_blocking(move || {
        // Keep the locks and the installation until the executor has reaped its
        // child, even if the async caller is cancelled while this thread is
        // still running. The handoff admission covers this subprocess alone:
        // it ends here, because the reread that follows (on macOS a `security`
        // call that can wait on a Keychain prompt) is not bounded daemon work
        // and the next daemon can repeat it. A handoff finishing then leaves
        // the in-memory record behind with the old daemon; the new one starts
        // with none and rereads the stored login.
        let admission = admission;
        let output = executor.execute(&command);
        // Record the outcome here, still holding the locks and the slot, so it
        // is recorded whether or not anyone is still waiting for it.
        renewal.slot.record(&output, renewal.spent);
        drop(admission);
        output
    })
    .await;
    let output = output
        .map_err(|error| ClaudeUsageError::Refresh(format!("worker failed: {error}")))?
        .map_err(|error| ClaudeUsageError::Refresh(error.to_string()))?;
    successful_refresh_output(output)
}

fn successful_refresh_output(output: CommandOutput) -> Result<(), ClaudeUsageError> {
    refresh_outcome(&output)
}

fn refresh_outcome(output: &CommandOutput) -> Result<(), ClaudeUsageError> {
    if output.status == 0 {
        Ok(())
    } else {
        let category = [output.stderr.as_slice(), output.stdout.as_slice()]
            .into_iter()
            .find_map(claude_refresh_failure_category);
        let detail = category
            .map(|category| format!(": {}", category.text))
            .unwrap_or_default();
        let message = format!(
            "Claude auth login exited with status {}{detail}",
            output.status,
        );
        Err(match category.and_then(|category| category.refusal) {
            Some(kind) => ClaudeUsageError::RefreshRefused(kind, message),
            None => ClaudeUsageError::Refresh(message),
        })
    }
}

/// What Claude Code's failed `auth login` said, as fixed text.
#[derive(Clone, Copy)]
struct FailureCategory {
    text: &'static str,
    /// Set when the provider refused the refresh token: it is not retried.
    refusal: Option<RefusalKind>,
}

/// Classify a failed refresh-token login by its output. Claude Code 2.1.326
/// (the pin) writes `Couldn't log in: ${error.message}`; for the provider's
/// 4xx answers the message is `Request failed with status code N`, whatever the
/// OAuth error code (a spent grant and a rejected client ID alike), which it
/// does not print. Only 400, 401 and 403 are refusals; a 5xx, DNS or connection
/// failure is retried at the interval. A host-installed CLI that is older
/// prints `Login failed: ` or `AxiosError: ` in front of the same messages, and
/// is read alike. The one grant-specific text is the
/// warning appended when the exchange worked and the organization refused the
/// new login. Evidence: `.agents/docs/login-model/claude-refresh-failure-output.md`.
fn claude_refresh_failure_category(bytes: &[u8]) -> Option<FailureCategory> {
    // Axios can also dump request bodies containing tokens: never return
    // captured text. Match complete status messages so token text or e.g. 4010
    // is not a status.
    let http = |status, text| FailureCategory {
        text,
        refusal: Some(RefusalKind::Http(status)),
    };
    let network = |text| FailureCategory {
        text,
        refusal: None,
    };
    for line in String::from_utf8_lossy(bytes).lines().map(str::trim) {
        match ["Couldn't log in: ", "Login failed: ", "AxiosError: "]
            .into_iter()
            .find_map(|prefix| line.strip_prefix(prefix))
        {
            Some("Request failed with status code 400") => {
                return Some(http(400, "HTTP 400 rejection"));
            }
            Some("Request failed with status code 401") => {
                return Some(http(401, "HTTP 401 rejection"));
            }
            Some("Request failed with status code 403") => {
                return Some(http(403, "HTTP 403 rejection"));
            }
            Some(message)
                if message.starts_with("getaddrinfo ENOTFOUND ")
                    || message.starts_with("getaddrinfo EAI_AGAIN ") =>
            {
                return Some(network("DNS lookup failure"));
            }
            Some(message) if message.starts_with("connect ECONNREFUSED ") => {
                return Some(network("network connection refused"));
            }
            _ => {}
        }
        // Native auth login appends this fixed warning after a post-exchange
        // policy refusal. The surrounding organization details stay private.
        if line
            == "The refresh token in CLAUDE_CODE_OAUTH_REFRESH_TOKEN was used for this attempt and cannot be used again; issue a new one to retry."
        {
            return Some(FailureCategory {
                text: "native sign-in policy refusal after token exchange",
                refusal: Some(RefusalKind::SignInPolicy),
            });
        }
    }
    None
}

/// The login's access token, whatever its expiry: the decision about expiry
/// belongs to the renewal owner and the endpoint.
fn stored_access_token(credentials: &Value) -> Result<&str, ClaudeUsageError> {
    credentials
        .pointer("/claudeAiOauth/accessToken")
        .and_then(Value::as_str)
        .filter(|token| !token.is_empty())
        .ok_or(ClaudeUsageError::NotSignedIn)
}

fn oauth_access_token(credentials: &Value, now_ms: i64) -> Result<&str, ClaudeUsageError> {
    let token = stored_access_token(credentials)?;
    let oauth = &credentials["claudeAiOauth"];
    if oauth_expires_at(oauth).is_some_and(|expires_at| expires_at <= now_ms) {
        return Err(ClaudeUsageError::LoginExpired);
    }
    Ok(token)
}

fn oauth_expires_at(oauth: &Value) -> Option<i64> {
    let value = oauth.get("expiresAt")?;
    value
        .as_i64()
        .or_else(|| value.as_u64().and_then(|ms| i64::try_from(ms).ok()))
        .or_else(|| value.as_str()?.parse().ok())
}

fn oauth_has_refresh_token(credentials: &Value) -> bool {
    credentials
        .pointer("/claudeAiOauth/refreshToken")
        .and_then(Value::as_str)
        .is_some_and(|token| !token.is_empty())
}

/// Monthly list prices, deliberately independent of the advertised usage
/// multipliers: Max's weekly allowance does not scale with its five-hour one.
fn monthly_price_usd(credentials: &Value) -> Option<u32> {
    match credentials
        .pointer("/claudeAiOauth/rateLimitTier")?
        .as_str()?
    {
        "default_claude_max_5x" => Some(100),
        "default_claude_max_20x" => Some(200),
        "default_claude_pro" => Some(20),
        _ => None,
    }
}

fn parse_api_usage(payload: &Value) -> Option<ClaudeUsageReport> {
    let mut five_hour = None;
    let mut week = None;
    let mut scoped_weeks = Vec::new();

    if let Some(limits) = payload.get("limits").and_then(Value::as_array) {
        for limit in limits {
            let Some(kind) = limit.get("kind").and_then(Value::as_str) else {
                continue;
            };
            let Some(mut window) = api_window(limit, "percent") else {
                continue;
            };
            match kind {
                "session" => {
                    window.duration_seconds = Some(5 * 60 * 60);
                    five_hour = Some(window);
                }
                "weekly_all" => {
                    window.duration_seconds = Some(7 * 24 * 60 * 60);
                    week = Some(window);
                }
                "weekly_scoped" => {
                    if let Some(scope) = api_scope_name(limit) {
                        window.duration_seconds = Some(7 * 24 * 60 * 60);
                        scoped_weeks.push((scope, window));
                    }
                }
                _ => {}
            }
        }
    } else {
        five_hour = payload
            .get("five_hour")
            .filter(|value| !value.is_null())
            .and_then(|value| api_window(value, "utilization"));
        if let Some(mut window) = payload
            .get("seven_day")
            .filter(|value| !value.is_null())
            .and_then(|value| api_window(value, "utilization"))
        {
            window.duration_seconds = Some(7 * 24 * 60 * 60);
            week = Some(window);
        }
        if let Some(mut window) = payload
            .get("seven_day_fable")
            .filter(|value| !value.is_null())
            .and_then(|value| api_window(value, "utilization"))
        {
            window.duration_seconds = Some(7 * 24 * 60 * 60);
            scoped_weeks.push(("fable".to_owned(), window));
        }
    }

    (five_hour.is_some()
        || week.is_some()
        || !scoped_weeks.is_empty()
        || payload
            .pointer("/extra_usage/is_enabled")
            .and_then(Value::as_bool)
            == Some(true))
    .then(|| ClaudeUsageReport {
        monthly_price_usd: None,
        paid_credits: None,
        banked_resets: parse_banked_resets(payload, mj_core::clock::epoch_millis() / 1000),
        five_hour,
        week,
        scoped_weeks,
        account_identity_hash: None,
    })
}

fn parse_banked_resets(payload: &Value, now: i64) -> Option<u64> {
    let block = payload
        .get("cedar_ember")
        .filter(|value| !value.is_null())?;
    let parsed = (|| {
        if !block.get("eligible")?.as_bool()? {
            return Some(0);
        }
        let mut total = 0_u64;
        for grant in block.get("grants")?.as_array()? {
            let remaining = grant.get("resets_left")?.as_u64()?;
            let timestamp = |key| -> Option<Option<i64>> {
                match grant.get(key).filter(|value| !value.is_null()) {
                    None => Some(None),
                    Some(value) => chrono::DateTime::parse_from_rfc3339(value.as_str()?)
                        .ok()
                        .map(|date| Some(date.timestamp())),
                }
            };
            if timestamp("starts_at")?.is_some_and(|start| start > now)
                || timestamp("ends_at")?.is_some_and(|end| end <= now)
            {
                continue;
            }
            // A banked reset can require reaching a limit before use.
            // `usable_now` is not the balance of unused resets.
            total = total.checked_add(remaining)?;
        }
        Some(total)
    })();
    if parsed.is_none() {
        tracing::warn!("Claude usage returned malformed reset-grant metadata");
    }
    parsed
}

fn api_window(value: &Value, percent_key: &str) -> Option<ClaudeUsageWindow> {
    let used = value.get(percent_key)?.as_f64()?;
    let used = used.round().clamp(0.0, 100.0) as u8;
    Some(ClaudeUsageWindow {
        remaining_percent: 100 - used,
        duration_seconds: None,
        reset_context: value
            .get("resets_at")
            .and_then(Value::as_str)
            .map(str::to_owned),
    })
}

/// Scrape `claude -p /usage` for the two windows the quota row shows.
///
/// The command prints one line per window, each naming its own percentage:
///
/// ```text
/// Current session: 6% used · resets Sep 18 at 6:20pm (Europe/Paris)
/// Current week (all models): 30% used · resets Sep 20 at 1:59pm (Europe/Paris)
/// Current week (Fable): 40% used · resets Sep 20 at 2pm (Europe/Paris)
/// ```
///
/// The sections below those quote unrelated percentages ("57% of your usage
/// was at >150k context", "Top skills: /code-review 3%"), so only a line whose
/// label is one of the windows is read, and only when the number is followed
/// by `used`. A percentage that means something else is worth reporting as
/// unparsed rather than reporting backwards.
fn parse_cli_usage(output: &str) -> Option<ClaudeUsageReport> {
    let mut five_hour = None;
    let mut week = None;
    let mut scoped_weeks = Vec::new();

    for line in strip_ansi(output).lines() {
        let Some((label, rest)) = line.split_once(':') else {
            continue;
        };
        let label = label.trim().to_ascii_lowercase();
        if label != "current session" && !label.starts_with("current week") {
            continue;
        }
        let Some(mut window) = cli_window(rest) else {
            continue;
        };
        if label == "current session" {
            window.duration_seconds = Some(5 * 60 * 60);
            five_hour = Some(window);
        } else if label == "current week (all models)" || label == "current week" {
            window.duration_seconds = Some(7 * 24 * 60 * 60);
            week = Some(window);
        } else {
            let Some(scope) = label
                .strip_prefix("current week (")
                .and_then(|label| label.strip_suffix(')'))
            else {
                continue;
            };
            window.duration_seconds = Some(7 * 24 * 60 * 60);
            scoped_weeks.push((scope.to_owned(), window));
        }
    }

    (five_hour.is_some() || week.is_some() || !scoped_weeks.is_empty()).then_some(
        ClaudeUsageReport {
            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            five_hour,
            week,
            scoped_weeks,
            account_identity_hash: None,
        },
    )
}

/// One window from the text after a `/usage` line's label.
fn cli_window(rest: &str) -> Option<ClaudeUsageWindow> {
    let (used, tail) = rest.trim_start().split_once('%')?;
    let used: f64 = used.trim().parse().ok()?;
    if !tail.trim_start().starts_with("used") {
        return None;
    }
    Some(ClaudeUsageWindow {
        remaining_percent: 100 - (used.round().clamp(0.0, 100.0) as u8),
        duration_seconds: None,
        reset_context: tail
            .split_once("resets ")
            .map(|(_, context)| context.trim().to_owned())
            .filter(|context| !context.is_empty()),
    })
}

/// Claude Code paints `/usage` for a terminal, so its output can carry SGR
/// escapes even in print mode.
fn strip_ansi(input: &str) -> String {
    let mut output = String::with_capacity(input.len());
    let mut characters = input.chars();
    while let Some(character) = characters.next() {
        if character != '\u{1b}' {
            output.push(character);
            continue;
        }
        // CSI sequences end at their final byte; anything else ends at the
        // next character.
        if characters.next() == Some('[') {
            for character in characters.by_ref() {
                if character.is_ascii_alphabetic() {
                    break;
                }
            }
        }
    }
    output
}

fn is_authentication_error(detail: &str) -> bool {
    let lower = detail.to_ascii_lowercase();
    [
        "not logged in",
        "not signed in",
        "unauthenticated",
        "unauthorized",
        "please log in",
        "please login",
        "invalid api key",
    ]
    .iter()
    .any(|needle| lower.contains(needle))
}

fn api_scope_name(value: &Value) -> Option<String> {
    value
        .pointer("/scope/model/display_name")
        .and_then(Value::as_str)
        .map(str::to_ascii_lowercase)
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::extract::State;
    use axum::http::{HeaderMap, StatusCode};
    use axum::routing::get;
    use axum::{Json, Router};
    use std::sync::Mutex;

    /// Captured verbatim from `claude -p /usage --no-session-persistence`.
    const CLI_USAGE: &str = "\
You are currently using your subscription to power your Claude Code usage

Current session: 6% used · resets Sep 18 at 6:20pm (Europe/Paris)
Current week (all models): 30% used · resets Sep 20 at 1:59pm (Europe/Paris)
Current week (Fable): 40% used · resets Sep 20 at 2pm (Europe/Paris)

What's contributing to your limits usage?
Approximate, based on local sessions on this machine — does not include other devices or claude.ai. Behaviors are independent characteristics, not a breakdown.

Last 24h · 2108 requests · 13 sessions
  57% of your usage was at >150k context
  41% of your usage was while 4+ sessions ran in parallel
  31% of your usage came from subagent-heavy sessions
  Top skills: /code-review 3%
  Top MCP servers: claude-in-chrome 1%

Last 7d · 5966 requests · 78 sessions
  52% of your usage was at >150k context
  28% of your usage came from subagent-heavy sessions
  28% of your usage was while 4+ sessions ran in parallel
  Top skills: /code-review 2%
  Top subagents: Explore 2%, Plan 1%
  Top MCP servers: claude-in-chrome 2%
";

    #[test]
    fn banked_resets_count_unspent_grants_without_requiring_immediate_use() {
        let payload = serde_json::json!({"cedar_ember": {"eligible": true, "grants": [
            {"resets_left": 1, "usable_now": false, "use_requires_limit": true},
            {"resets_left": 2, "starts_at": "1970-01-01T00:01:40Z", "ends_at": "1970-01-01T00:03:20Z"},
            {"resets_left": 5, "ends_at": "1970-01-01T00:01:40Z"},
            {"resets_left": 7, "starts_at": "1970-01-01T00:03:20Z"}
        ]}});
        assert_eq!(super::parse_banked_resets(&payload, 100), Some(3));
        assert_eq!(
            super::parse_banked_resets(
                &serde_json::json!({"cedar_ember": {"eligible": false}}),
                100
            ),
            Some(0)
        );
        assert_eq!(
            super::parse_banked_resets(
                &serde_json::json!({"cedar_ember": {"eligible": true, "grants": []}}),
                100
            ),
            Some(0)
        );
    }

    #[test]
    fn unknown_reset_metadata_does_not_discard_claude_usage() {
        for block in [
            serde_json::Value::Null,
            serde_json::json!({}),
            serde_json::json!({"eligible": true}),
            serde_json::json!({"eligible": true, "grants": [{"resets_left": -1}]}),
            serde_json::json!({"eligible": true, "grants": [{"resets_left": "1"}]}),
            serde_json::json!({"eligible": true, "grants": [{"resets_left": 1, "ends_at": "invalid"}]}),
        ] {
            let report = super::parse_api_usage(&serde_json::json!({
                "five_hour": {"utilization": 25}, "cedar_ember": block
            }))
            .unwrap();
            assert_eq!(report.banked_resets, None);
            assert_eq!(report.five_hour.unwrap().remaining_percent, 75);
        }
    }
    #[test]
    fn cli_usage_reports_both_windows_and_the_binding_weekly_limit() {
        let report = parse_cli_usage(CLI_USAGE).expect("the captured output parses");

        let five_hour = report.five_hour.expect("session window");
        assert_eq!(five_hour.remaining_percent, 94);
        assert_eq!(
            five_hour.reset_context.as_deref(),
            Some("Sep 18 at 6:20pm (Europe/Paris)")
        );
        // The all-models limit remains distinct from the Fable limit.
        let week = report.week.expect("weekly window");
        assert_eq!(week.remaining_percent, 70);
        assert_eq!(
            week.reset_context.as_deref(),
            Some("Sep 20 at 1:59pm (Europe/Paris)")
        );
        assert_eq!(report.scoped_weeks.len(), 1);
        assert_eq!(report.scoped_weeks[0].0, "fable");
        assert_eq!(report.scoped_weeks[0].1.remaining_percent, 60);
        assert_eq!(report.scoped_weeks[0].1.duration_seconds, Some(604_800));
    }

    #[test]
    fn api_usage_keeps_all_and_scoped_weekly_windows_separate() {
        let report = parse_api_usage(&serde_json::json!({
            "limits": [
                {"kind": "weekly_all", "percent": 30},
                {"kind": "weekly_scoped", "scope": {"model": {"display_name": "Fable"}}, "percent": 40},
                {"kind": "weekly_scoped", "scope": {"model": {"display_name": "Mythos"}}, "percent": 50}
            ]
        })).unwrap();
        assert_eq!(report.week.unwrap().remaining_percent, 70);
        assert_eq!(report.scoped_weeks.len(), 2);
        assert_eq!(report.scoped_weeks[0].0, "fable");
        assert_eq!(report.scoped_weeks[0].1.remaining_percent, 60);
        assert_eq!(report.scoped_weeks[1].0, "mythos");

        let legacy = parse_api_usage(&serde_json::json!({
            "seven_day": {"utilization": 25},
            "seven_day_fable": {"utilization": 100}
        }))
        .unwrap();
        assert_eq!(legacy.week.unwrap().remaining_percent, 75);
        assert_eq!(legacy.scoped_weeks[0].0, "fable");
        assert_eq!(legacy.scoped_weeks[0].1.remaining_percent, 0);
    }

    /// The later sections are full of percentages that are not quota.
    #[test]
    fn cli_usage_ignores_percentages_that_are_not_a_window() {
        let report = parse_cli_usage(
            "Last 24h · 2108 requests · 13 sessions\n  \
             57% of your usage was at >150k context\n  \
             Top skills: /code-review 3%\n",
        );
        assert_eq!(report, None);
    }

    #[test]
    fn cli_usage_survives_terminal_colouring() {
        let coloured = "\u{1b}[1mCurrent session:\u{1b}[0m \u{1b}[32m6% used\u{1b}[0m · resets Sep 18 at 6:20pm\n";
        let report = parse_cli_usage(coloured).expect("coloured output parses");
        assert_eq!(report.five_hour.unwrap().remaining_percent, 94);
    }

    /// A window whose number stops meaning "used" must read as unparsed
    /// rather than as its own complement.
    #[test]
    fn cli_usage_refuses_a_percentage_it_cannot_interpret() {
        assert_eq!(
            parse_cli_usage("Current session: 6% left · resets Sep 18 at 6:20pm\n"),
            None
        );
    }

    // Hard-won: #1485: discarded native failures hid the reason while raw Axios output can expose tokens.
    // The messages are what Claude Code 2.1.326, the pin, prints
    // (`.agents/docs/login-model/claude-refresh-failure-output.md`); the refusals
    // are #1832. Only HTTP 400, 401, 403 and the consumed-token warning refuse.
    #[test]
    fn refresh_failure_categories_never_disclose_native_output() {
        let cases = [
            (
                "Couldn't log in: Request failed with status code 400",
                ": HTTP 400 rejection",
                Some(RefusalKind::Http(400)),
            ),
            (
                "Couldn't log in: Request failed with status code 401",
                ": HTTP 401 rejection",
                Some(RefusalKind::Http(401)),
            ),
            (
                "Couldn't log in: Request failed with status code 403",
                ": HTTP 403 rejection",
                Some(RefusalKind::Http(403)),
            ),
            (
                "Couldn't log in: getaddrinfo ENOTFOUND private.example",
                ": DNS lookup failure",
                None,
            ),
            (
                "Couldn't log in: getaddrinfo EAI_AGAIN private.example",
                ": DNS lookup failure",
                None,
            ),
            (
                "Couldn't log in: connect ECONNREFUSED 127.0.0.1:8443",
                ": network connection refused",
                None,
            ),
            (
                "Private organization refused sign-in\nThe refresh token in CLAUDE_CODE_OAUTH_REFRESH_TOKEN was used for this attempt and cannot be used again; issue a new one to retry.",
                ": native sign-in policy refusal after token exchange",
                Some(RefusalKind::SignInPolicy),
            ),
            (
                "Couldn't log in: Request failed with status code 4010",
                "",
                None,
            ),
            (
                "Couldn't log in: provider sent private response 401",
                "",
                None,
            ),
            ("Couldn't log in: unknown private failure", "", None),
            // A server error is retried, not a refusal.
            (
                "Couldn't log in: Request failed with status code 500",
                "",
                None,
            ),
            (
                "Couldn't log in: Request failed with status code 503",
                "",
                None,
            ),
            // The prefixes of older CLIs, which the launcher prefers when
            // they are installed on the host.
            (
                "Login failed: Request failed with status code 400",
                ": HTTP 400 rejection",
                Some(RefusalKind::Http(400)),
            ),
            (
                "AxiosError: Request failed with status code 403",
                ": HTTP 403 rejection",
                Some(RefusalKind::Http(403)),
            ),
        ];
        for (message, category, refusal) in cases {
            // Simulate Axios's token-bearing request dump and independent
            // stdout, including arbitrary bytes that must never be echoed.
            let mut stderr = format!(
                "{message}\nconfig: {{data: '{{\"refresh_token\":\"SECRET_REFRESH\"}}', headers: {{Authorization: 'Bearer SECRET_ACCESS'}}}}\n"
            )
            .into_bytes();
            stderr.extend_from_slice(b"\xffFAILED_STDERR_SENTINEL");
            for stderr_first in [true, false] {
                let sentinel = b"FAILED_STDOUT_SENTINEL".to_vec();
                let (stdout, stderr) = if stderr_first {
                    (sentinel, stderr.clone())
                } else {
                    (stderr.clone(), sentinel)
                };
                let error = successful_refresh_output(CommandOutput {
                    status: 7,
                    stdout,
                    stderr,
                })
                .unwrap_err();
                let text = format!("Claude auth login exited with status 7{category}");
                assert_eq!(
                    error,
                    match refusal {
                        Some(kind) => ClaudeUsageError::RefreshRefused(kind, text),
                        None => ClaudeUsageError::Refresh(text),
                    },
                    "classification must return only fixed text for {message:?}"
                );
            }
        }
        assert!(
            successful_refresh_output(CommandOutput {
                status: 0,
                stdout: b"Couldn't log in: Request failed with status code 401".to_vec(),
                stderr: b"SECRET_SUCCESS_SENTINEL".to_vec(),
            })
            .is_ok()
        );
    }

    #[derive(Clone)]
    struct RefreshExecutor {
        home: PathBuf,
        replacement: Option<Value>,
        status: i32,
        commands: Arc<Mutex<Vec<CommandSpec>>>,
    }

    impl CommandExecutor for RefreshExecutor {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            assert_eq!(command.args, ["auth", "login"]);
            assert_eq!(
                command.env["CLAUDE_CONFIG_DIR"],
                self.home.to_string_lossy()
            );
            assert!(self.home.join(".oauth_refresh.lock").is_dir());
            let mut legacy_path = self.home.canonicalize().unwrap().into_os_string();
            legacy_path.push(".lock");
            assert!(PathBuf::from(legacy_path).is_dir());
            self.commands.lock().unwrap().push(command.clone());
            if let Some(replacement) = &self.replacement {
                std::fs::write(
                    self.home.join(".credentials.json"),
                    serde_json::to_vec(replacement)?,
                )?;
            }
            Ok(CommandOutput {
                status: self.status,
                stdout: b"Approximate local usage".to_vec(),
                stderr: Vec::new(),
            })
        }
    }

    /// A `claude auth login` that fails with `stderr` and counts its starts.
    #[derive(Clone)]
    struct FailingLogin {
        stderr: &'static str,
        starts: Arc<Mutex<Vec<String>>>,
    }

    impl CommandExecutor for FailingLogin {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            self.starts
                .lock()
                .unwrap()
                .push(command.env["CLAUDE_CODE_OAUTH_REFRESH_TOKEN"].clone());
            Ok(CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: self.stderr.as_bytes().to_vec(),
            })
        }
    }

    fn login_due_in_an_hour(refresh: &str) -> Value {
        let mut login = credentials(
            "access-1",
            Some(refresh),
            mj_core::clock::epoch_millis() + 3_600_000,
        );
        login["claudeAiOauth"]["scopes"] = serde_json::json!(["user:inference"]);
        login
    }

    /// #1832: the provider's refusal of a refresh token (HTTP 400, 401 or 403)
    /// stops every path that could spend it, until the stored login changes.
    /// The scheduled check and the usage query renew through one owner per login
    /// slot, and two homes that are one directory are one slot.
    #[cfg(unix)]
    #[tokio::test]
    async fn a_refused_refresh_token_stops_every_renewal_path_until_the_login_changes() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        std::fs::create_dir(&home).unwrap();
        let alias = root.path().join("alias");
        std::os::unix::fs::symlink(&home, &alias).unwrap();
        let write = |refresh: &str| {
            std::fs::write(
                home.join(".credentials.json"),
                serde_json::to_vec(&login_due_in_an_hour(refresh)).unwrap(),
            )
            .unwrap();
        };
        write("refresh-1");
        let executor = FailingLogin {
            stderr: "Couldn't log in: Request failed with status code 400\n",
            starts: Arc::default(),
        };
        let gate = Arc::new(crate::upgrade::Gate::default());
        let launcher = ClaudeLauncher::Program(PathBuf::from("claude"));
        let none = BTreeSet::new();
        let client = reqwest::Client::new();
        let scheduled = |home: &std::path::Path| {
            refresh_grant_if_due(
                LoginSource::File {
                    home: home.to_path_buf(),
                },
                HashMap::new(),
                Arc::new(executor.clone()),
                &launcher,
                &gate,
                GrantRefreshTrigger {
                    now_ms: mj_core::clock::epoch_millis(),
                    rejected_logins: &none,
                },
            )
        };
        let usage = |home: &std::path::Path| {
            refresh_and_retry(
                &client,
                "http://127.0.0.1:1/usage",
                home.to_path_buf(),
                HashMap::new(),
                Arc::new(executor.clone()),
                Some("access-1".into()),
                launcher.clone(),
            )
        };
        let refused = GrantRefresh::Refused {
            kind: RefusalKind::Http(400),
        };
        // The first path to see the refusal records it; the exchange ran once.
        assert_eq!(scheduled(&home).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 1);
        // The scheduled check, the usage query and the same home under another
        // name send nothing.
        assert_eq!(scheduled(&home).await.unwrap(), refused);
        assert_eq!(scheduled(&alias).await.unwrap(), refused);
        let error = usage(&home).await.unwrap_err();
        assert!(
            matches!(
                error,
                ClaudeUsageError::RefreshRefused(RefusalKind::Http(400), _)
            ),
            "{error:?}"
        );
        assert!(matches!(
            usage(&alias).await.unwrap_err(),
            ClaudeUsageError::RefreshRefused(..)
        ));
        assert_eq!(executor.starts.lock().unwrap().len(), 1);
        // A different login is a different refresh token: it is tried.
        write("refresh-2");
        assert_eq!(scheduled(&home).await.unwrap(), refused);
        assert_eq!(*executor.starts.lock().unwrap(), ["refresh-1", "refresh-2"]);
    }

    /// Wait for something another thread does, for at most 10 s, and fail
    /// naming it: a regression then fails the test instead of hanging it.
    async fn wait_until(what: &str, mut done: impl FnMut() -> bool) {
        tokio::time::timeout(Duration::from_secs(10), async {
            while !done() {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap_or_else(|_| panic!("{what}"));
    }

    /// Releases a parked fake renewal on every exit, a failed assertion
    /// included: a blocking worker left waiting would hang runtime shutdown
    /// instead of letting the test fail.
    struct Release(Arc<(Mutex<bool>, std::sync::Condvar)>);

    impl Drop for Release {
        fn drop(&mut self) {
            *self.0.0.lock().unwrap_or_else(|error| error.into_inner()) = true;
            self.0.1.notify_all();
        }
    }

    /// A `claude auth login` that waits to be released before it fails.
    #[derive(Clone)]
    struct GatedLogin {
        stderr: &'static str,
        released: Arc<(Mutex<bool>, std::sync::Condvar)>,
        starts: Arc<Mutex<Vec<String>>>,
    }

    impl CommandExecutor for GatedLogin {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            self.starts
                .lock()
                .unwrap()
                .push(command.env["CLAUDE_CODE_OAUTH_REFRESH_TOKEN"].clone());
            let (open, signal) = &*self.released;
            let mut open = open.lock().unwrap();
            while !*open {
                open = signal.wait(open).unwrap();
            }
            Ok(CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: self.stderr.as_bytes().to_vec(),
            })
        }
    }

    /// #1832: the renewal owner outlives a caller that is dropped. `claude auth
    /// login` keeps running and holding the native locks, and the refusal it
    /// meets is recorded by the work itself, so the next check sends nothing.
    #[tokio::test]
    async fn a_cancelled_caller_does_not_lose_the_refusal_its_exchange_meets() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&login_due_in_an_hour("refresh-1")).unwrap(),
        )
        .unwrap();
        let executor = GatedLogin {
            stderr: "Couldn't log in: Request failed with status code 400\n",
            released: Arc::default(),
            starts: Arc::default(),
        };
        let renew = |executor: GatedLogin| {
            let home = home.path().to_path_buf();
            async move {
                refresh_grant_if_due(
                    LoginSource::File { home },
                    HashMap::new(),
                    Arc::new(executor),
                    &ClaudeLauncher::Program(PathBuf::from("claude")),
                    &Arc::new(crate::upgrade::Gate::default()),
                    GrantRefreshTrigger {
                        now_ms: mj_core::clock::epoch_millis(),
                        rejected_logins: &BTreeSet::new(),
                    },
                )
                .await
            }
        };
        let release = Release(executor.released.clone());
        let caller = mj_core::runtime::spawn(renew(executor.clone()));
        wait_until("the fake renewal never started", || {
            !executor.starts.lock().unwrap().is_empty()
        })
        .await;
        // The caller is dropped while the exchange runs.
        caller.abort();
        assert!(caller.await.unwrap_err().is_cancelled());
        // The exchange still runs, then meets the refusal.
        drop(release);
        // The next check waits for the slot, finds the refusal recorded, and
        // sends nothing.
        let found = tokio::time::timeout(Duration::from_secs(10), renew(executor.clone()))
            .await
            .unwrap()
            .unwrap();
        assert_eq!(
            found,
            GrantRefresh::Refused {
                kind: RefusalKind::Http(400)
            }
        );
        assert_eq!(*executor.starts.lock().unwrap(), ["refresh-1"]);
    }

    /// A `claude auth login` that writes a login which expires soon, waits to
    /// be released, and on later starts writes a login good for an hour.
    #[derive(Clone)]
    struct ExpiringLogin {
        home: PathBuf,
        released: Arc<(Mutex<bool>, std::sync::Condvar)>,
        starts: Arc<Mutex<Vec<String>>>,
    }

    impl CommandExecutor for ExpiringLogin {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            let first = {
                let mut starts = self.starts.lock().unwrap();
                starts.push(command.env["CLAUDE_CODE_OAUTH_REFRESH_TOKEN"].clone());
                starts.len() == 1
            };
            let now = mj_core::clock::epoch_millis();
            let login = if first {
                credentials("second", Some("refresh-2"), now + 150)
            } else {
                credentials("third", Some("refresh-3"), now + 3_600_000)
            };
            std::fs::write(
                self.home.join(".credentials.json"),
                serde_json::to_vec(&login)?,
            )?;
            if first {
                let (open, signal) = &*self.released;
                let mut open = open.lock().unwrap();
                while !*open {
                    open = signal.wait(open).unwrap();
                }
            }
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    /// A usage request that waited for the slot while another renewal held it
    /// judges the login it then reads by the clock after the wait. The renewal
    /// left a login that expired during the wait: a clock read before the wait
    /// would call it current and send an expired token.
    #[tokio::test]
    async fn a_usage_request_judges_the_login_by_the_clock_after_waiting_for_the_slot() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("old", Some("refresh-1"), 1)).unwrap(),
        )
        .unwrap();
        let executor = ExpiringLogin {
            home: home.path().to_path_buf(),
            released: Arc::default(),
            starts: Arc::default(),
        };
        let release = Release(executor.released.clone());
        let holder = {
            let home = home.path().to_path_buf();
            let executor = executor.clone();
            mj_core::runtime::spawn(async move {
                refresh_grant_if_due(
                    LoginSource::File { home },
                    HashMap::new(),
                    Arc::new(executor),
                    &ClaudeLauncher::Program(PathBuf::from("claude")),
                    &Arc::new(crate::upgrade::Gate::default()),
                    GrantRefreshTrigger {
                        now_ms: mj_core::clock::epoch_millis(),
                        rejected_logins: &BTreeSet::new(),
                    },
                )
                .await
            })
        };
        wait_until("the fake renewal never started", || {
            !executor.starts.lock().unwrap().is_empty()
        })
        .await;
        let (usage_url, server_state, server) = spawn_usage_server(false).await;
        let client = reqwest::Client::new();
        let request = refresh_and_retry(
            &client,
            &usage_url,
            home.path().to_path_buf(),
            HashMap::new(),
            Arc::new(executor.clone()),
            Some("second".into()),
            ClaudeLauncher::Program(PathBuf::from("claude")),
        );
        tokio::pin!(request);
        // The endpoint refused the holder's login ("second"), so the request
        // needs an exchange and waits for the slot long enough for that login
        // to expire.
        let waited = tokio::time::timeout(Duration::from_millis(400), &mut request)
            .await
            .is_err();
        drop(release);
        assert!(waited, "the usage request did not wait for the slot");
        request.await.unwrap();
        // The holder's own check fails: the login it wrote expired meanwhile.
        assert!(holder.await.unwrap().is_err());
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer third"]
        );
        assert_eq!(*executor.starts.lock().unwrap(), ["refresh-1", "refresh-2"]);
        server.abort();
    }

    /// A read that needs no exchange does not wait for the exclusive renewal:
    /// a scheduled renewal is parked inside its exchange, and a usage probe on
    /// a login whose access token is still valid answers at once with it.
    #[tokio::test]
    async fn a_probe_on_a_valid_login_does_not_wait_for_a_running_renewal() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&login_due_in_an_hour("refresh-1")).unwrap(),
        )
        .unwrap();
        let executor = GatedLogin {
            stderr: "Couldn't log in: Request failed with status code 400\n",
            released: Arc::default(),
            starts: Arc::default(),
        };
        let release = Release(executor.released.clone());
        let holder = {
            let (home, executor) = (home.path().to_path_buf(), executor.clone());
            mj_core::runtime::spawn(async move {
                refresh_grant_if_due(
                    LoginSource::File { home },
                    HashMap::new(),
                    Arc::new(executor),
                    &ClaudeLauncher::Program(PathBuf::from("claude")),
                    &Arc::new(crate::upgrade::Gate::default()),
                    GrantRefreshTrigger {
                        now_ms: mj_core::clock::epoch_millis(),
                        rejected_logins: &BTreeSet::new(),
                    },
                )
                .await
            })
        };
        wait_until("the fake renewal never started", || {
            !executor.starts.lock().unwrap().is_empty()
        })
        .await;
        let (usage_url, server_state, server) = spawn_usage_server(false).await;
        tokio::time::timeout(
            Duration::from_secs(10),
            query_with(
                home.path().to_path_buf(),
                HashMap::new(),
                &usage_url,
                Arc::new(executor.clone()),
            ),
        )
        .await
        .expect("the probe waited for the running renewal")
        .unwrap();
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer access-1"]
        );
        drop(release);
        assert!(matches!(
            holder.await.unwrap(),
            Ok(GrantRefresh::Refused { .. })
        ));
        server.abort();
    }

    /// The Keychain, which parks the third read: the one after the exchange.
    struct ParkedReread {
        mac: Arc<FakeMac>,
        reads: Mutex<u32>,
        parked: std::sync::atomic::AtomicBool,
        released: Arc<(Mutex<bool>, std::sync::Condvar)>,
    }

    impl CommandExecutor for ParkedReread {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            if command.program == "security" {
                let read = {
                    let mut reads = self.reads.lock().unwrap();
                    *reads += 1;
                    *reads
                };
                if read == 3 {
                    self.parked.store(true, std::sync::atomic::Ordering::SeqCst);
                    let (open, signal) = &*self.released;
                    let mut open = open.lock().unwrap();
                    while !*open {
                        open = signal.wait(open).unwrap();
                    }
                }
            }
            self.mac.execute(command)
        }
    }

    /// Upgrade admission covers the exchange subprocess alone: while the
    /// reread after it is parked (on macOS a `security` call that can wait on a
    /// Keychain prompt), nothing holds the daemon's handoff.
    #[tokio::test]
    async fn admission_ends_when_the_exchange_is_reaped_not_after_the_reread() {
        let directory = tempfile::tempdir().unwrap();
        let mac = fake_mac(directory.path(), 0, ONE_HOUR_MS);
        let parked = Arc::new(ParkedReread {
            mac: mac.clone(),
            reads: Mutex::new(0),
            parked: std::sync::atomic::AtomicBool::new(false),
            released: Arc::default(),
        });
        let release = Release(parked.released.clone());
        let gate = Arc::new(crate::upgrade::Gate::default());
        let renewal = {
            let (gate, parked, mac) = (gate.clone(), parked.clone(), mac.clone());
            let marker = directory.path().join(".credentials.json");
            mj_core::runtime::spawn(async move {
                refresh_grant_if_due(
                    LoginSource::Keychain {
                        lock_marker: marker,
                        security: parked,
                    },
                    HashMap::new(),
                    mac,
                    &ClaudeLauncher::Program(PathBuf::from("claude")),
                    &gate,
                    GrantRefreshTrigger {
                        now_ms: mj_core::clock::epoch_millis(),
                        rejected_logins: &BTreeSet::new(),
                    },
                )
                .await
            })
        };
        wait_until("the reread after the exchange never began", || {
            parked.parked.load(std::sync::atomic::Ordering::SeqCst)
        })
        .await;
        assert_eq!(mac.claude_runs.lock().unwrap().len(), 1, "exchanged");
        assert!(
            gate.active_labels().is_empty(),
            "{:?}",
            gate.active_labels()
        );
        drop(release);
        assert!(matches!(
            renewal.await.unwrap().unwrap(),
            GrantRefresh::Renewed {
                by_this_call: true,
                ..
            }
        ));
    }

    /// The Keychain, which finishes its first read and then holds the reader
    /// before it returns: the reader's observation goes stale while it waits.
    /// `held_answer` is what that read saw, or the fake's own login when none.
    struct HeldRead {
        mac: Arc<FakeMac>,
        held_answer: Option<CommandOutput>,
        reads: Mutex<u32>,
        parked: std::sync::atomic::AtomicBool,
        released: Arc<(Mutex<bool>, std::sync::Condvar)>,
    }

    impl CommandExecutor for HeldRead {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            let first = {
                let mut reads = self.reads.lock().unwrap();
                *reads += 1;
                *reads == 1
            };
            let answer = match (&self.held_answer, first) {
                (Some(answer), true) => answer.clone(),
                _ => self.mac.execute(command)?,
            };
            if first {
                self.parked.store(true, std::sync::atomic::Ordering::SeqCst);
                let (open, signal) = &*self.released;
                let mut open = open.lock().unwrap();
                while !*open {
                    open = signal.wait(open).unwrap();
                }
            }
            Ok(answer)
        }
    }

    /// A `claude auth login` the provider refuses (HTTP 400), counting its
    /// starts; the Keychain reads go to the fake.
    struct RefusingMac {
        mac: Arc<FakeMac>,
        exchanges: Mutex<u32>,
    }

    impl CommandExecutor for RefusingMac {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            if command.program == "security" {
                return self.mac.execute(command);
            }
            *self.exchanges.lock().unwrap() += 1;
            Ok(CommandOutput {
                status: 1,
                stdout: Vec::new(),
                stderr: b"Couldn't log in: Request failed with status code 400\n".to_vec(),
            })
        }
    }

    /// A reader that observed the stored login before another caller recorded
    /// a refusal for the login that replaced it must not end that refusal when
    /// it resumes: its observation is stale. The record's version is what
    /// tells it so. Both stale observations are tried: of the login it read
    /// (A), and of the login being missing.
    #[tokio::test]
    async fn a_stale_read_cannot_end_a_newer_refusal() {
        for stale_read_is_absence in [false, true] {
            let directory = tempfile::tempdir().unwrap();
            let mac = fake_mac(directory.path(), 0, ONE_HOUR_MS);
            let held = Arc::new(HeldRead {
                mac: mac.clone(),
                held_answer: stale_read_is_absence.then(|| CommandOutput {
                    status: 44,
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                }),
                reads: Mutex::new(0),
                parked: std::sync::atomic::AtomicBool::new(false),
                released: Arc::default(),
            });
            let release = Release(held.released.clone());
            let refusing = Arc::new(RefusingMac {
                mac: mac.clone(),
                exchanges: Mutex::new(0),
            });
            let marker = directory.path().join(".credentials.json");
            let check = |security: Arc<dyn CommandExecutor + Send + Sync>| {
                let (marker, refusing) = (marker.clone(), refusing.clone());
                async move {
                    refresh_grant_if_due(
                        LoginSource::Keychain {
                            lock_marker: marker,
                            security,
                        },
                        HashMap::new(),
                        refusing,
                        &ClaudeLauncher::Program(PathBuf::from("claude")),
                        &Arc::new(crate::upgrade::Gate::default()),
                        GrantRefreshTrigger {
                            now_ms: mj_core::clock::epoch_millis(),
                            rejected_logins: &BTreeSet::new(),
                        },
                    )
                    .await
                }
            };
            // The reader reads and is held.
            let reader = mj_core::runtime::spawn(check(held.clone()));
            wait_until("the held read never began", || {
                held.parked.load(std::sync::atomic::Ordering::SeqCst)
            })
            .await;
            // The login it did not see replaces the one it read, and another
            // caller has it refused.
            *mac.login.lock().unwrap() = Some(credentials(
                "access-b",
                Some("refresh-b"),
                mj_core::clock::epoch_millis() + ONE_HOUR_MS,
            ));
            let refused = GrantRefresh::Refused {
                kind: RefusalKind::Http(400),
            };
            assert_eq!(check(mac.clone()).await.unwrap(), refused);
            assert_eq!(*refusing.exchanges.lock().unwrap(), 1);
            // The reader resumes with its stale observation and changes nothing.
            drop(release);
            let _ = reader.await.unwrap();
            // The refusal stands: the next check sends nothing.
            assert_eq!(check(mac.clone()).await.unwrap(), refused);
            assert_eq!(
                *refusing.exchanges.lock().unwrap(),
                1,
                "stale absence: {stale_read_is_absence}"
            );
        }
    }

    /// A scheduled check of the slot at `home`.
    async fn slot_check(
        home: &std::path::Path,
        executor: &FailingLogin,
    ) -> Result<GrantRefresh, ClaudeUsageError> {
        refresh_grant_if_due(
            LoginSource::File {
                home: home.to_path_buf(),
            },
            HashMap::new(),
            Arc::new(executor.clone()),
            &ClaudeLauncher::Program(PathBuf::from("claude")),
            &Arc::new(crate::upgrade::Gate::default()),
            GrantRefreshTrigger {
                now_ms: mj_core::clock::epoch_millis(),
                rejected_logins: &BTreeSet::new(),
            },
        )
        .await
    }

    /// #1832: the refusal ends with a login that is confirmed missing. The
    /// person signs out after the refusal; signing in again with the same
    /// refresh token is tried, because the record ended with the sign-out. A
    /// read that merely fails keeps the refusal, because the refused token may
    /// still be stored: nothing is sent when the login is readable again.
    #[tokio::test]
    async fn a_sign_out_ends_the_refusal_and_a_failed_read_keeps_it() {
        let home = tempfile::tempdir().unwrap();
        let marker = home.path().join(".credentials.json");
        std::fs::write(
            &marker,
            serde_json::to_vec(&login_due_in_an_hour("refresh-1")).unwrap(),
        )
        .unwrap();
        let executor = FailingLogin {
            stderr: "Couldn't log in: Request failed with status code 400\n",
            starts: Arc::default(),
        };
        let refused = GrantRefresh::Refused {
            kind: RefusalKind::Http(400),
        };
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        // The file cannot be read (here a directory stands in its place): the
        // stored login may be there still, so the refusal stays.
        let saved = std::fs::read(&marker).unwrap();
        std::fs::remove_file(&marker).unwrap();
        std::fs::create_dir(&marker).unwrap();
        assert!(slot_check(home.path(), &executor).await.is_err());
        // Not valid JSON is a failed read too.
        std::fs::remove_dir(&marker).unwrap();
        std::fs::write(&marker, b"{not json").unwrap();
        assert!(slot_check(home.path(), &executor).await.is_err());
        // The person's login is back, still refused, with nothing sent again.
        std::fs::write(&marker, &saved).unwrap();
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 1);
        // The login is confirmed missing: the refusal ends.
        std::fs::remove_file(&marker).unwrap();
        assert!(matches!(
            slot_check(home.path(), &executor).await,
            Ok(GrantRefresh::NotRefreshable)
        ));
        // The same refresh token signed in again is tried.
        std::fs::write(&marker, &saved).unwrap();
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 2);
        // The same refresh token with a corrected client ID is another
        // exchange: one new attempt, and then it waits again.
        let mut corrected: Value = serde_json::from_slice(&saved).unwrap();
        corrected["claudeAiOauth"]["clientId"] = "corrected-client".into();
        std::fs::write(&marker, serde_json::to_vec(&corrected).unwrap()).unwrap();
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 3);
        // An omitted client ID and an empty one send the same request: the
        // rewrite is not a change.
        corrected["claudeAiOauth"]
            .as_object_mut()
            .unwrap()
            .remove("clientId");
        std::fs::write(&marker, serde_json::to_vec(&corrected).unwrap()).unwrap();
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 4);
        corrected["claudeAiOauth"]["clientId"] = "".into();
        std::fs::write(&marker, serde_json::to_vec(&corrected).unwrap()).unwrap();
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 4);
        // The usage probe is the only one to see a sign-out between scheduled
        // checks: it reads the login through the same owner, which ends the
        // record, so the restored grant is tried once.
        std::fs::remove_file(&marker).unwrap();
        let probed = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            "http://127.0.0.1:1/unused",
            Arc::new(executor.clone()),
        )
        .await;
        assert!(
            matches!(probed, Err(ClaudeUsageError::NotSignedIn)),
            "{probed:?}"
        );
        std::fs::write(&marker, serde_json::to_vec(&corrected).unwrap()).unwrap();
        assert_eq!(slot_check(home.path(), &executor).await.unwrap(), refused);
        assert_eq!(executor.starts.lock().unwrap().len(), 5);
    }

    /// A server error, a DNS failure or a refused connection is not the
    /// provider refusing the token: the next check tries it again.
    #[tokio::test]
    async fn a_transient_renewal_failure_is_retried() {
        for stderr in [
            "Couldn't log in: Request failed with status code 503\n",
            "Couldn't log in: getaddrinfo ENOTFOUND api.anthropic.com\n",
            "Couldn't log in: connect ECONNREFUSED 127.0.0.1:443\n",
        ] {
            let home = tempfile::tempdir().unwrap();
            std::fs::write(
                home.path().join(".credentials.json"),
                serde_json::to_vec(&login_due_in_an_hour("refresh-1")).unwrap(),
            )
            .unwrap();
            let executor = FailingLogin {
                stderr,
                starts: Arc::default(),
            };
            for _ in 0..2 {
                let error = refresh_grant_if_due(
                    LoginSource::File {
                        home: home.path().to_path_buf(),
                    },
                    HashMap::new(),
                    Arc::new(executor.clone()),
                    &ClaudeLauncher::Program(PathBuf::from("claude")),
                    &Arc::new(crate::upgrade::Gate::default()),
                    GrantRefreshTrigger {
                        now_ms: mj_core::clock::epoch_millis(),
                        rejected_logins: &BTreeSet::new(),
                    },
                )
                .await
                .unwrap_err();
                assert!(matches!(error, ClaudeUsageError::Refresh(_)), "{error:?}");
            }
            assert_eq!(executor.starts.lock().unwrap().len(), 2, "{stderr}");
        }
    }

    #[derive(Clone)]
    struct UsageServerState {
        reject_first: bool,
        authorizations: Arc<Mutex<Vec<String>>>,
    }

    async fn test_usage(
        State(state): State<UsageServerState>,
        axum::extract::Query(query): axum::extract::Query<HashMap<String, String>>,
        headers: HeaderMap,
    ) -> (StatusCode, Json<Value>) {
        assert_eq!(query.get("cedar_ember").map(String::as_str), Some("1"));
        assert!(!query.contains_key("skip_spend"));
        assert_eq!(
            headers.get(reqwest::header::USER_AGENT).unwrap(),
            USAGE_USER_AGENT
        );
        let authorization = headers
            .get(reqwest::header::AUTHORIZATION)
            .and_then(|value| value.to_str().ok())
            .unwrap_or_default()
            .to_owned();
        let mut authorizations = state.authorizations.lock().unwrap();
        let reject = state.reject_first && authorizations.is_empty();
        authorizations.push(authorization);
        drop(authorizations);
        if reject {
            return (StatusCode::UNAUTHORIZED, Json(serde_json::json!({})));
        }
        (
            StatusCode::OK,
            Json(serde_json::json!({
                "five_hour": {"utilization": 25.0, "resets_at": "2026-08-23T00:00:00Z"},
                "seven_day": {"utilization": 40.0, "resets_at": "2026-08-29T00:00:00Z"},
                "cedar_ember": {"eligible": true, "grants": [{"resets_left": 1}]}
            })),
        )
    }

    async fn spawn_usage_server(
        reject_first: bool,
    ) -> (String, UsageServerState, mj_core::runtime::JoinHandle<()>) {
        let state = UsageServerState {
            reject_first,
            authorizations: Arc::new(Mutex::new(Vec::new())),
        };
        let app = Router::new()
            .route("/usage", get(test_usage))
            .with_state(state.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let server = mj_core::runtime::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        (format!("http://{address}/usage"), state, server)
    }

    fn credentials(token: &str, refresh: Option<&str>, expires_at: i64) -> Value {
        let mut oauth = serde_json::json!({
            "accessToken": token,
            "expiresAt": expires_at,
            "scopes": ["user:profile", "user:inference"],
        });
        if let Some(refresh) = refresh {
            oauth["refreshToken"] = Value::String(refresh.to_owned());
        }
        serde_json::json!({"claudeAiOauth": oauth})
    }

    #[tokio::test]
    async fn paid_usage_reads_wallet_and_respects_enabled_status_and_spending_cap() {
        use mj_client::quota::PaidCredits;
        for (funds, cap, spent, enabled, wallet_status, expected) in [
            (1200, Some(2000), 500, true, StatusCode::OK, Some(1200.0)),
            (5000, Some(2000), 500, true, StatusCode::OK, Some(1500.0)),
            (5000, Some(2000), 2100, true, StatusCode::OK, Some(0.0)),
            (5000, None, 500, true, StatusCode::OK, Some(5000.0)),
            (0, Some(2000), 500, true, StatusCode::OK, Some(0.0)),
            (5000, Some(2000), 500, false, StatusCode::OK, None),
            (5000, Some(2000), 500, true, StatusCode::FORBIDDEN, None),
        ] {
            let wallet_reads = Arc::new(std::sync::atomic::AtomicUsize::new(0));
            let reads = wallet_reads.clone();
            let app = Router::new()
                .route("/usage", get(move || async move { Json(serde_json::json!({
                    "five_hour": {"utilization": 100},
                    "extra_usage": {"is_enabled": enabled, "monthly_limit": cap, "used_credits": spent, "currency": "USD"}
                })) }))
                .route("/api/oauth/profile", get(|headers: HeaderMap| async move {
                    assert_eq!(headers["authorization"], "Bearer test-token");
                    Json(serde_json::json!({"organization": {"uuid": "test-org"}}))
                }))
                .route("/api/oauth/organizations/test-org/prepaid/credits", get(move |headers: HeaderMap| {
                    let reads = reads.clone();
                    async move {
                        reads.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                        assert_eq!(headers["authorization"], "Bearer test-token");
                        assert_eq!(headers["x-organization-uuid"], "test-org");
                        (wallet_status, Json(serde_json::json!({"amount": funds, "currency": "USD"})))
                    }
                }));
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            let address = listener.local_addr().unwrap();
            let task =
                mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
            let report = query_api(
                &reqwest::Client::new(),
                &format!("http://{address}/usage"),
                "test-token",
                &serde_json::json!({}),
            )
            .await
            .unwrap();
            task.abort();
            assert_eq!(report.five_hour.unwrap().remaining_percent, 0);
            assert_eq!(report.paid_credits, expected.and_then(PaidCredits::limited));
            // The profile answer carries the organization, so the identity
            // hash is present exactly when the wallet read happened.
            assert_eq!(
                report.account_identity_hash,
                enabled.then(|| {
                    mj_client::quota::hash_account_identity(
                        mj_core::config::HarnessKind::Claude,
                        "test-org",
                    )
                })
            );
            assert_eq!(
                wallet_reads.load(std::sync::atomic::Ordering::SeqCst),
                usize::from(enabled)
            );
        }
    }

    #[tokio::test]
    async fn account_identity_prefers_the_account_uuid_and_never_stores_it_raw() {
        let app = Router::new()
            .route("/usage", get(move || async move { Json(serde_json::json!({
                "five_hour": {"utilization": 50},
                "extra_usage": {"is_enabled": true, "monthly_limit": 2000, "used_credits": 0, "currency": "USD"}
            })) }))
            .route("/api/oauth/profile", get(|| async move {
                Json(serde_json::json!({
                    "account": {"uuid": "acct-uuid-1", "email": "owner@example.com"},
                    "organization": {"uuid": "org-uuid-1"}
                }))
            }))
            .route("/api/oauth/organizations/org-uuid-1/prepaid/credits", get(|| async move {
                Json(serde_json::json!({"amount": 500, "currency": "USD"}))
            }));
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let task =
            mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });

        let report = query_api(
            &reqwest::Client::new(),
            &format!("http://{address}/usage"),
            "test-token",
            &serde_json::json!({}),
        )
        .await
        .unwrap();
        task.abort();

        let hash = report
            .account_identity_hash
            .expect("the profile answer identifies the account");
        assert_eq!(
            hash,
            mj_client::quota::hash_account_identity(
                mj_core::config::HarnessKind::Claude,
                "acct-uuid-1",
            )
        );
        assert!(!hash.contains("acct-uuid-1"));
        assert!(!hash.contains("owner@example.com"));
    }

    async fn usage_status_only(
        status: StatusCode,
        retry_after: Option<&'static str>,
    ) -> (String, mj_core::runtime::JoinHandle<()>) {
        let app = Router::new().route(
            "/usage",
            get(move || async move {
                let mut headers = HeaderMap::new();
                if let Some(value) = retry_after {
                    headers.insert("retry-after", value.parse().unwrap());
                }
                (status, headers)
            }),
        );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let server = mj_core::runtime::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        (format!("http://{address}/usage"), server)
    }

    #[tokio::test]
    async fn a_429_is_a_rate_limit_that_carries_the_servers_retry_after() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials(
                "token",
                None,
                mj_core::clock::epoch_millis() + 3_600_000,
            ))
            .unwrap(),
        )
        .unwrap();
        for (header, expected) in [
            (Some("120"), Some(Duration::from_secs(120))),
            (None, None),
            (Some("not a delay"), None),
        ] {
            let (url, server) = usage_status_only(StatusCode::TOO_MANY_REQUESTS, header).await;
            let executor = RefreshExecutor {
                home: home.path().to_path_buf(),
                replacement: None,
                status: 0,
                commands: Arc::new(Mutex::new(Vec::new())),
            };
            let error = query_with(
                home.path().to_path_buf(),
                HashMap::new(),
                &url,
                Arc::new(executor),
            )
            .await
            .unwrap_err();
            assert_eq!(error, ClaudeUsageError::RateLimited(expected), "{header:?}");
            assert_eq!(error.to_string(), "rate limited");
            server.abort();
        }
    }

    /// A probe exchanges at most once: when the owner renewed an expired login
    /// for it and the endpoint still answers 403, the usage error is returned
    /// and the replacement refresh token is left alone.
    #[tokio::test]
    async fn a_probe_that_renewed_the_login_does_not_exchange_again_on_a_403() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("old", Some("refresh"), 1)).unwrap(),
        )
        .unwrap();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let executor = RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: Some(credentials(
                "fresh",
                Some("rotated"),
                mj_core::clock::epoch_millis() + 3_600_000,
            )),
            status: 0,
            commands: commands.clone(),
        };
        let (url, server) = usage_status_only(StatusCode::FORBIDDEN, None).await;
        let error = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &url,
            Arc::new(executor),
        )
        .await
        .unwrap_err();
        assert_eq!(error, ClaudeUsageError::LoginExpired);
        assert_eq!(commands.lock().unwrap().len(), 1);
        server.abort();
    }

    /// An expired login with no refresh token is reported as expired by the
    /// owner, whatever the endpoint would say: the probe sends no request.
    #[tokio::test]
    async fn an_expired_login_without_a_refresh_token_asks_the_endpoint_nothing() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("expired", None, 1)).unwrap(),
        )
        .unwrap();
        let (url, server_state, server) = spawn_usage_server(false).await;
        let executor = RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: None,
            status: 0,
            commands: Arc::new(Mutex::new(Vec::new())),
        };
        let error = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &url,
            Arc::new(executor),
        )
        .await
        .unwrap_err();
        assert_eq!(error, ClaudeUsageError::LoginExpired);
        assert!(server_state.authorizations.lock().unwrap().is_empty());
        server.abort();
    }

    // Hard-won: 958aba5ce: successful /usage stopped renewing expired OAuth tokens.
    #[tokio::test]
    async fn expired_login_exchanges_its_refresh_token_without_starting_a_session() {
        let home = tempfile::tempdir().unwrap();
        let path = home.path().join(".credentials.json");
        let mut old = credentials("old", Some("refresh"), 1);
        old["claudeAiOauth"]["rateLimitTier"] = "default_claude_max_5x".into();
        old["claudeAiOauth"]["clientId"] = "custom-client".into();
        std::fs::write(&path, serde_json::to_vec(&old).unwrap()).unwrap();
        let mut fresh = credentials(
            "fresh",
            Some("rotated"),
            mj_core::clock::epoch_millis() + 60_000,
        );
        fresh["claudeAiOauth"]["rateLimitTier"] = "default_claude_max_20x".into();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let executor = RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: Some(fresh),
            status: 0,
            commands: commands.clone(),
        };
        let (usage_url, server_state, server) = spawn_usage_server(false).await;
        let mut environment = HashMap::from([(
            "CLAUDE_CONFIG_DIR".to_owned(),
            home.path().to_string_lossy().into_owned(),
        )]);

        let report = query_with(
            home.path().to_path_buf(),
            environment.clone(),
            &usage_url,
            Arc::new(executor),
        )
        .await
        .unwrap();

        assert_eq!(report.monthly_price_usd, Some(200));
        assert_eq!(report.banked_resets, Some(1));
        assert_eq!(report.five_hour.unwrap().remaining_percent, 75);
        let commands = commands.lock().unwrap();
        assert_eq!(commands.len(), 1);
        assert_eq!(commands[0].args, ["auth", "login"]);
        environment.insert("CLAUDE_CODE_OAUTH_REFRESH_TOKEN".into(), "refresh".into());
        environment.insert(
            "CLAUDE_CODE_OAUTH_SCOPES".into(),
            "user:profile user:inference".into(),
        );
        environment.insert("CLAUDE_CODE_OAUTH_CLIENT_ID".into(), "custom-client".into());
        assert_eq!(commands[0].env, environment.into_iter().collect());
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer fresh"]
        );
        server.abort();
    }

    #[tokio::test]
    async fn authoritative_rejection_refreshes_once_and_retries_with_new_credentials() {
        let home = tempfile::tempdir().unwrap();
        let fresh_expiry = mj_core::clock::epoch_millis() + 60_000;
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("old", Some("refresh"), fresh_expiry)).unwrap(),
        )
        .unwrap();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let executor = RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: Some(credentials("fresh", Some("rotated"), fresh_expiry)),
            status: 0,
            commands: commands.clone(),
        };
        let (usage_url, server_state, server) = spawn_usage_server(true).await;

        query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &usage_url,
            Arc::new(executor),
        )
        .await
        .unwrap();

        let commands = commands.lock().unwrap();
        assert_eq!(commands.len(), 1);
        assert_eq!(commands[0].env["CLAUDE_CODE_OAUTH_CLIENT_ID"], "");
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer old", "Bearer fresh"]
        );
        server.abort();
    }

    struct BlockedRefreshExecutor {
        inner: RefreshExecutor,
        started: Mutex<Option<tokio::sync::oneshot::Sender<()>>>,
        finish: Mutex<std::sync::mpsc::Receiver<()>>,
    }

    impl CommandExecutor for BlockedRefreshExecutor {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            if let Some(started) = self.started.lock().unwrap().take() {
                let _ = started.send(());
            }
            self.finish
                .lock()
                .unwrap()
                .recv_timeout(Duration::from_secs(10))?;
            self.inner.execute(command)
        }
    }

    #[tokio::test]
    async fn concurrent_quota_readers_reuse_the_token_renewed_under_claudes_lock() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("old", Some("refresh"), 1)).unwrap(),
        )
        .unwrap();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        let (finish_tx, finish_rx) = std::sync::mpsc::channel();
        let executor = Arc::new(BlockedRefreshExecutor {
            inner: RefreshExecutor {
                home: home.path().to_path_buf(),
                replacement: Some(credentials(
                    "fresh",
                    Some("rotated"),
                    mj_core::clock::epoch_millis() + 60_000,
                )),
                status: 0,
                commands: commands.clone(),
            },
            started: Mutex::new(Some(started_tx)),
            finish: Mutex::new(finish_rx),
        });
        let (usage_url, server_state, server) = spawn_usage_server(false).await;
        let first_home = home.path().to_path_buf();
        let first_url = usage_url.clone();
        let first_executor = executor.clone();
        let first = mj_core::runtime::spawn(async move {
            query_with(first_home, HashMap::new(), &first_url, first_executor).await
        });
        tokio::time::timeout(Duration::from_secs(10), started_rx)
            .await
            .expect("the fake renewal never started")
            .unwrap();
        let second = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &usage_url,
            executor,
        );
        // Poll the second reader while the first remains inside its exchange.
        tokio::pin!(second);
        assert!(
            tokio::time::timeout(Duration::from_millis(150), &mut second)
                .await
                .is_err()
        );
        finish_tx.send(()).unwrap();
        first.await.unwrap().unwrap();
        second.await.unwrap();
        assert_eq!(commands.lock().unwrap().len(), 1);
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer fresh", "Bearer fresh"]
        );
        server.abort();
    }

    /// A usage request that the API refused finds, on its first read, a valid
    /// replacement login: one without a refresh token, and one with a refresh
    /// token but no expiry. It uses it as it finds it; nothing is exchanged.
    #[tokio::test]
    async fn a_usage_request_uses_a_valid_replacement_on_its_first_read() {
        let access_only = credentials("fresh", None, mj_core::clock::epoch_millis() + 60_000);
        let mut no_expiry = credentials("fresh", Some("refresh"), 0);
        no_expiry["claudeAiOauth"]
            .as_object_mut()
            .unwrap()
            .remove("expiresAt");
        for replacement in [access_only, no_expiry] {
            let home = tempfile::tempdir().unwrap();
            std::fs::write(
                home.path().join(".credentials.json"),
                serde_json::to_vec(&replacement).unwrap(),
            )
            .unwrap();
            let commands = Arc::new(Mutex::new(Vec::new()));
            let (usage_url, server_state, server) = spawn_usage_server(false).await;
            refresh_and_retry(
                &reqwest::Client::new(),
                &usage_url,
                home.path().to_path_buf(),
                HashMap::new(),
                Arc::new(RefreshExecutor {
                    home: home.path().to_path_buf(),
                    replacement: None,
                    status: 0,
                    commands: commands.clone(),
                }),
                // The token the API refused, before the replacement.
                Some("old".into()),
                ClaudeLauncher::Program(PathBuf::from("claude")),
            )
            .await
            .unwrap();
            assert!(commands.lock().unwrap().is_empty());
            assert_eq!(
                server_state.authorizations.lock().unwrap().as_slice(),
                ["Bearer fresh"]
            );
            server.abort();
        }
    }

    /// A usage request found the login expired and waits for the native lock.
    /// Meanwhile another writer replaces it with a valid login that holds no
    /// refresh token. The request uses it: nothing is exchanged, and the probe
    /// does not fail.
    #[tokio::test]
    async fn a_usage_request_uses_a_valid_replacement_that_cannot_refresh() {
        let home = tempfile::tempdir().unwrap();
        let marker = home.path().join(".credentials.json");
        std::fs::write(
            &marker,
            serde_json::to_vec(&credentials("old", Some("refresh"), 1)).unwrap(),
        )
        .unwrap();
        let held = mj_core::credentials::CredentialWriteGuard::acquire(
            mj_core::config::HarnessKind::Claude,
            &marker,
        )
        .await
        .unwrap();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let executor = Arc::new(RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: None,
            status: 0,
            commands: commands.clone(),
        });
        let (usage_url, server_state, server) = spawn_usage_server(false).await;
        let query = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &usage_url,
            executor,
        );
        tokio::pin!(query);
        assert!(
            tokio::time::timeout(Duration::from_millis(300), &mut query)
                .await
                .is_err(),
            "the request waits for the native lock"
        );
        std::fs::write(
            &marker,
            serde_json::to_vec(&credentials(
                "fresh",
                None,
                mj_core::clock::epoch_millis() + 60_000,
            ))
            .unwrap(),
        )
        .unwrap();
        drop(held);
        query.await.unwrap();
        assert!(commands.lock().unwrap().is_empty());
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer fresh"]
        );
        server.abort();
    }

    #[tokio::test]
    async fn cancelling_a_quota_reader_keeps_its_refresh_lock_until_the_child_finishes() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("old", Some("refresh"), 1)).unwrap(),
        )
        .unwrap();
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        let (finish_tx, finish_rx) = std::sync::mpsc::channel();
        let executor = Arc::new(BlockedRefreshExecutor {
            inner: RefreshExecutor {
                home: home.path().to_path_buf(),
                replacement: None,
                status: 1,
                commands: Arc::new(Mutex::new(Vec::new())),
            },
            started: Mutex::new(Some(started_tx)),
            finish: Mutex::new(finish_rx),
        });
        let path = home.path().to_path_buf();
        let task = mj_core::runtime::spawn(async move {
            query_with(path, HashMap::new(), "http://127.0.0.1:1/unused", executor).await
        });
        tokio::time::timeout(Duration::from_secs(10), started_rx)
            .await
            .expect("the fake renewal never started")
            .unwrap();
        task.abort();
        assert!(task.await.unwrap_err().is_cancelled());
        let lock = home.path().join(".oauth_refresh.lock");
        assert!(
            lock.is_dir(),
            "the cancelled wait still has a running child"
        );
        finish_tx.send(()).unwrap();
        tokio::time::timeout(Duration::from_secs(5), async {
            while lock.exists() {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
    }

    // Hard-won: 85b96a6d5: full-suite load could delay lock acquisition past the test's 150ms wait.
    #[tokio::test]
    async fn a_legacy_claude_lock_delays_refresh_and_the_waiter_rereads_the_renewed_token() {
        let home = tempfile::tempdir().unwrap();
        let path = home.path().join(".credentials.json");
        std::fs::write(
            &path,
            serde_json::to_vec(&credentials("old", Some("refresh"), 1)).unwrap(),
        )
        .unwrap();
        let mut legacy = home.path().canonicalize().unwrap().into_os_string();
        legacy.push(".lock");
        let legacy = PathBuf::from(legacy);
        std::fs::create_dir(&legacy).unwrap();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let executor = Arc::new(RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: None,
            status: 0,
            commands: commands.clone(),
        });
        let (url, state, server) = spawn_usage_server(false).await;
        let query = query_with(home.path().to_path_buf(), HashMap::new(), &url, executor);
        tokio::pin!(query);
        let lock = home.path().join(".oauth_refresh.lock");
        tokio::time::timeout(Duration::from_secs(5), async {
            tokio::select! {
                _ = &mut query => panic!("quota reader finished while the legacy lock was held"),
                () = async {
                    while !lock.is_dir() {
                        tokio::time::sleep(Duration::from_millis(10)).await;
                    }
                } => {}
            }
        })
        .await
        .expect("quota reader did not acquire its first refresh lock");
        assert!(
            tokio::time::timeout(Duration::from_millis(150), &mut query)
                .await
                .is_err()
        );
        assert!(commands.lock().unwrap().is_empty());
        assert!(lock.is_dir());
        std::fs::write(
            &path,
            serde_json::to_vec(&credentials(
                "fresh",
                Some("rotated"),
                mj_core::clock::epoch_millis() + 60_000,
            ))
            .unwrap(),
        )
        .unwrap();
        std::fs::remove_dir(legacy).unwrap();
        query.await.unwrap();
        assert!(commands.lock().unwrap().is_empty());
        assert_eq!(
            state.authorizations.lock().unwrap().as_slice(),
            ["Bearer fresh"]
        );
        server.abort();
    }

    // Hard-won: 958aba5ce: a successful CLI exit did not prove that credentials were renewed.
    #[tokio::test]
    async fn successful_cli_without_token_renewal_is_reported_as_a_refresh_failure() {
        for expires_at in [1, mj_core::clock::epoch_millis() + 60_000] {
            let home = tempfile::tempdir().unwrap();
            std::fs::write(
                home.path().join(".credentials.json"),
                serde_json::to_vec(&credentials("old", Some("refresh"), expires_at)).unwrap(),
            )
            .unwrap();
            let executor = Arc::new(RefreshExecutor {
                home: home.path().to_path_buf(),
                replacement: None,
                status: 0,
                commands: Arc::new(Mutex::new(Vec::new())),
            });
            let (url, _, server) = spawn_usage_server(true).await;
            let error = query_with(home.path().to_path_buf(), HashMap::new(), &url, executor)
                .await
                .unwrap_err();
            assert!(matches!(error, ClaudeUsageError::Refresh(_)), "{error}");
            assert!(!home.path().join(".oauth_refresh.lock").exists());
            server.abort();
        }
    }

    #[tokio::test]
    async fn valid_credentials_query_authoritative_usage_without_launching_claude() {
        let home = tempfile::tempdir().unwrap();
        let commands = Arc::new(Mutex::new(Vec::new()));
        let executor = Arc::new(RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: None,
            status: 0,
            commands: commands.clone(),
        });
        let (usage_url, server_state, server) = spawn_usage_server(false).await;
        // Real OAuth tier metadata must survive the HTTP query, including a
        // plan change between polls. Unknown plans must not invent a price.
        for (tier, expected) in [
            ("default_claude_max_5x", Some(100)),
            ("default_claude_max_20x", Some(200)),
            ("default_claude_pro", Some(20)),
            ("future-plan", None),
        ] {
            let mut login = credentials(
                "current",
                Some("refresh"),
                mj_core::clock::epoch_millis() + 60_000,
            );
            login["claudeAiOauth"]["rateLimitTier"] = tier.into();
            std::fs::write(
                home.path().join(".credentials.json"),
                serde_json::to_vec(&login).unwrap(),
            )
            .unwrap();
            let report = query_with(
                home.path().to_path_buf(),
                HashMap::new(),
                &usage_url,
                executor.clone(),
            )
            .await
            .unwrap();
            assert_eq!(report.monthly_price_usd, expected);
        }
        assert!(commands.lock().unwrap().is_empty());
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer current"; 4]
        );
        server.abort();
    }

    #[tokio::test]
    async fn failed_refresh_of_a_rejected_token_is_not_mislabeled_login_expired() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials(
                "rejected",
                Some("refresh"),
                mj_core::clock::epoch_millis() + 60_000,
            ))
            .unwrap(),
        )
        .unwrap();
        let executor = RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: None,
            status: 1,
            commands: Arc::new(Mutex::new(Vec::new())),
        };
        let (usage_url, server_state, server) = spawn_usage_server(true).await;

        let error = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &usage_url,
            Arc::new(executor),
        )
        .await
        .unwrap_err();

        assert!(matches!(error, ClaudeUsageError::Refresh(_)));
        assert_eq!(
            server_state.authorizations.lock().unwrap().as_slice(),
            ["Bearer rejected"]
        );
        server.abort();
    }

    #[tokio::test]
    async fn failed_cli_is_accepted_when_credentials_were_refreshed_concurrently() {
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".credentials.json"),
            serde_json::to_vec(&credentials("old", Some("refresh"), 1)).unwrap(),
        )
        .unwrap();
        let executor = RefreshExecutor {
            home: home.path().to_path_buf(),
            replacement: Some(credentials(
                "fresh",
                Some("rotated"),
                mj_core::clock::epoch_millis() + 60_000,
            )),
            status: 1,
            commands: Arc::new(Mutex::new(Vec::new())),
        };
        let (usage_url, _, server) = spawn_usage_server(false).await;

        let report = query_with(
            home.path().to_path_buf(),
            HashMap::new(),
            &usage_url,
            Arc::new(executor),
        )
        .await
        .unwrap();

        assert_eq!(report.week.unwrap().remaining_percent, 60);
        server.abort();
    }

    #[test]
    fn expired_oauth_access_token_is_login_expired() {
        let credentials = serde_json::json!({
            "claudeAiOauth": {
                "accessToken": "sk-ant-oat01-test",
                "expiresAt": 1_000
            }
        });
        assert_eq!(
            oauth_access_token(&credentials, 1_001),
            Err(ClaudeUsageError::LoginExpired)
        );
        assert_eq!(
            oauth_access_token(&credentials, 1_000),
            Err(ClaudeUsageError::LoginExpired)
        );
    }

    #[test]
    fn current_oauth_access_token_is_usable() {
        let credentials = serde_json::json!({
            "claudeAiOauth": {
                "accessToken": "sk-ant-oat01-test",
                "expiresAt": 2_000
            }
        });
        assert_eq!(
            oauth_access_token(&credentials, 1_999).expect("token"),
            "sk-ant-oat01-test"
        );
    }
    /// A macOS Keychain and the `claude` that writes it, in one fake: `security`
    /// answers with the stored login, `claude auth login` swaps in the renewed
    /// one. It checks what a Keychain renewal must look like to Claude Code:
    /// no `CLAUDE_CONFIG_DIR`, and the `~/.claude` locks held.
    struct FakeMac {
        login: Mutex<Option<Value>>,
        security_status: i32,
        renewed: Value,
        /// The directory Claude Code takes its refresh locks under.
        lock_home: PathBuf,
        claude_runs: Mutex<Vec<CommandSpec>>,
    }

    impl CommandExecutor for FakeMac {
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

        fn execute(&self, command: &CommandSpec) -> anyhow::Result<CommandOutput> {
            if command.program == "security" {
                assert_eq!(command.args[0], "find-generic-password");
                assert_eq!(command.args[1], "-a");
                assert_eq!(command.args[3..], ["-s", "Claude Code-credentials", "-w"]);
                return Ok(CommandOutput {
                    status: self.security_status,
                    stdout: self
                        .login
                        .lock()
                        .unwrap()
                        .as_ref()
                        .map(|login| serde_json::to_vec(login).unwrap())
                        .unwrap_or_default(),
                    stderr: Vec::new(),
                });
            }
            assert_eq!(command.args, ["auth", "login"]);
            assert!(!command.env.contains_key("CLAUDE_CONFIG_DIR"));
            assert!(command.env_remove.contains(&"CLAUDE_CONFIG_DIR".to_owned()));
            assert_eq!(
                command.env.get("USER"),
                Some(&crate::harness_auth::claude_keychain_account()),
                "the renewal writes the account the daemon reads"
            );
            assert!(self.lock_home.join(".oauth_refresh.lock").is_dir());
            self.claude_runs.lock().unwrap().push(command.clone());
            *self.login.lock().unwrap() = Some(self.renewed.clone());
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    fn fake_mac(
        directory: &std::path::Path,
        security_status: i32,
        expires_in_ms: i64,
    ) -> Arc<FakeMac> {
        let now = mj_core::clock::epoch_millis();
        Arc::new(FakeMac {
            login: Mutex::new(Some(credentials(
                "access-1",
                Some("refresh-1"),
                now + expires_in_ms,
            ))),
            security_status,
            renewed: credentials("access-2", Some("refresh-2"), now + 8 * 3_600_000),
            lock_home: directory.canonicalize().unwrap(),
            claude_runs: Mutex::new(Vec::new()),
        })
    }

    fn keychain_source(directory: &std::path::Path, mac: &Arc<FakeMac>) -> LoginSource {
        LoginSource::Keychain {
            lock_marker: directory.join(".credentials.json"),
            security: mac.clone(),
        }
    }

    const ONE_HOUR_MS: i64 = 3_600_000;

    async fn renew_keychain_login(
        source: LoginSource,
        mac: &Arc<FakeMac>,
        rejected_login: Option<&str>,
    ) -> Result<GrantRefresh, ClaudeUsageError> {
        // An ambient `CLAUDE_CONFIG_DIR`, as a profile's own environment may
        // set, must not reach the renewal.
        // Nor may a `USER` from that environment, which would move the
        // renewed login to another Keychain account.
        let environment = HashMap::from([
            ("CLAUDE_CONFIG_DIR".to_owned(), "/elsewhere".to_owned()),
            ("USER".to_owned(), "someone-else".to_owned()),
        ]);
        refresh_grant_if_due(
            source,
            environment,
            mac.clone(),
            &ClaudeLauncher::Program(PathBuf::from("claude")),
            &Arc::new(crate::upgrade::Gate::default()),
            GrantRefreshTrigger {
                now_ms: mj_core::clock::epoch_millis(),
                rejected_logins: &rejected_login.into_iter().map(str::to_owned).collect(),
            },
        )
        .await
    }

    /// #1491: a Keychain login is renewed through the Keychain as the source,
    /// under the locks Claude Code takes for `~/.claude`, with
    /// `CLAUDE_CONFIG_DIR` unset so `claude auth login` writes the item the
    /// sessions' copies come from; the next look finds it current.
    #[tokio::test]
    async fn a_due_keychain_login_is_renewed_with_no_config_dir_under_the_lock() {
        let directory = tempfile::tempdir().unwrap();
        let mac = fake_mac(directory.path(), 0, ONE_HOUR_MS);

        let first = renew_keychain_login(keychain_source(directory.path(), &mac), &mac, None)
            .await
            .unwrap();
        assert!(
            matches!(
                first,
                GrantRefresh::Renewed {
                    by_this_call: true,
                    ..
                }
            ),
            "{first:?}"
        );
        {
            let runs = mac.claude_runs.lock().unwrap();
            assert_eq!(runs.len(), 1);
            assert_eq!(runs[0].env["CLAUDE_CODE_OAUTH_REFRESH_TOKEN"], "refresh-1");
        }
        assert!(!directory.path().join(".oauth_refresh.lock").exists());

        let second = renew_keychain_login(keychain_source(directory.path(), &mac), &mac, None)
            .await
            .unwrap();
        assert!(matches!(second, GrantRefresh::Current { .. }), "{second:?}");
        assert_eq!(mac.claude_runs.lock().unwrap().len(), 1);
    }

    /// #1491: profiles on one Mac share the Keychain item. A renewal that waits
    /// for another's lock rereads the item under it, finds it renewed, and
    /// spends no second refresh token.
    #[tokio::test]
    async fn a_waiting_keychain_renewal_follows_the_one_that_held_the_lock() {
        let directory = tempfile::tempdir().unwrap();
        let mac = fake_mac(directory.path(), 0, ONE_HOUR_MS);
        let held = mj_core::credentials::CredentialWriteGuard::acquire(
            mj_core::config::HarnessKind::Claude,
            &directory.path().join(".credentials.json"),
        )
        .await
        .unwrap();
        let follower = mj_core::runtime::spawn({
            let (source, mac) = (keychain_source(directory.path(), &mac), mac.clone());
            async move { renew_keychain_login(source, &mac, None).await }
        });
        tokio::time::sleep(Duration::from_millis(150)).await;
        assert!(!follower.is_finished(), "the lock is held");
        // The holder finishes its renewal, then lets go.
        *mac.login.lock().unwrap() = Some(mac.renewed.clone());
        drop(held);

        let outcome = follower.await.unwrap().unwrap();
        assert!(
            matches!(
                outcome,
                GrantRefresh::Renewed {
                    by_this_call: false,
                    ..
                }
            ),
            "{outcome:?}"
        );
        assert!(mac.claude_runs.lock().unwrap().is_empty());
    }

    // A delayed refusal must adopt the login another daemon renewed under the lock.
    #[tokio::test]
    async fn a_refused_unexpired_keychain_login_is_reread_under_the_native_lock() {
        let directory = tempfile::tempdir().unwrap();
        let mac = fake_mac(directory.path(), 0, 7 * ONE_HOUR_MS);
        let refused = mj_core::credentials::claude_access_token_fingerprint(
            &serde_json::to_vec(mac.login.lock().unwrap().as_ref().unwrap()).unwrap(),
        )
        .unwrap();
        let held = mj_core::credentials::CredentialWriteGuard::acquire(
            mj_core::config::HarnessKind::Claude,
            &directory.path().join(".credentials.json"),
        )
        .await
        .unwrap();
        let source = keychain_source(directory.path(), &mac);
        let follower = mj_core::runtime::spawn({
            let (mac, refused) = (mac.clone(), refused.clone());
            async move { renew_keychain_login(source, &mac, Some(&refused)).await }
        });
        tokio::time::sleep(Duration::from_millis(150)).await;
        assert!(
            !follower.is_finished(),
            "even an unexpired refusal must take the native lock"
        );
        *mac.login.lock().unwrap() = Some(mac.renewed.clone());
        drop(held);
        assert!(matches!(
            follower.await.unwrap().unwrap(),
            GrantRefresh::Renewed {
                by_this_call: false,
                ..
            }
        ));
        assert!(mac.claude_runs.lock().unwrap().is_empty());
    }

    /// #1491: a Keychain that cannot be read (locked) is not a missing login.
    /// The exchange spends the single-use refresh token, so none may start
    /// while the result could not be read back; the failure is reported.
    #[tokio::test]
    async fn a_locked_keychain_starts_no_renewal() {
        let directory = tempfile::tempdir().unwrap();
        let mac = fake_mac(directory.path(), 36, ONE_HOUR_MS);

        let error = renew_keychain_login(keychain_source(directory.path(), &mac), &mac, None)
            .await
            .unwrap_err();

        assert!(
            matches!(&error, ClaudeUsageError::Refresh(message) if message.contains("Keychain")),
            "{error}"
        );
        assert!(mac.claude_runs.lock().unwrap().is_empty());
        // And no login in the Keychain is simply nothing to renew.
        let absent = fake_mac(directory.path(), 44, ONE_HOUR_MS);
        let outcome =
            renew_keychain_login(keychain_source(directory.path(), &absent), &absent, None)
                .await
                .unwrap();
        assert_eq!(outcome, GrantRefresh::NotRefreshable);
    }
}
