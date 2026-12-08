//! Quota data and display helpers shared by Mjolnir's control surfaces.

use std::collections::{BTreeMap, BTreeSet};

use serde::{Deserialize, Serialize};

pub use mj_core::config::AntigravityQuotaPool;
use mj_core::config::HarnessKind;

/// Label used when a harness is billed by API usage rather than a subscription.
pub const API_LABEL: &str = "API";

/// Label used when a harness never shares its quota with any client, so there
/// is no reading to take and none is missing.
pub const NOT_REPORTED_LABEL: &str = "n/a";

/// Label used when the subscription is active but no usage window is open and
/// the provider reports no usage at all until the next request opens one, so
/// even the long window is unknown. Muse's quota endpoint does this.
pub const IDLE_LABEL: &str = "idle";

pub fn antigravity_pool_of_window(window: &QuotaWindow) -> Option<AntigravityQuotaPool> {
    window
        .model_scope
        .as_deref()
        .and_then(AntigravityQuotaPool::of_scope)
}

/// The length of a weekly allowance, in seconds: the longest stretch over which
/// consumption of one weekly window is a single cycle.
pub const WEEKLY_PERIOD_SECONDS: i64 = 7 * 24 * 60 * 60;

/// Reserve floor in percentage points shared by scheduling, auto-expiry, and UI eligibility.
pub const RESERVE_FLOOR_PCT: f64 = 1.0;

/// A quota window reported by a harness.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct QuotaWindow {
    pub label: String,
    pub remaining_percent: Option<u8>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub duration_seconds: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    /// Model-name fragments sharing this allowance, separated by commas. A
    /// fragment written with a leading `!` leaves out models containing it.
    pub model_scope: Option<String>,
    pub used: Option<i64>,
    pub limit: Option<i64>,
    pub resets: Option<String>,
    #[serde(default)]
    pub resets_at_epoch_seconds: Option<i64>,
}

impl QuotaWindow {
    pub fn applies_to_model(&self, model: &str) -> bool {
        self.model_scope
            .as_deref()
            .is_none_or(|scope| mj_core::config::model_matches_scope(model, scope))
    }

    /// Whether this window spans a seven-day allowance, regardless of model scope.
    pub fn has_weekly_period_duration(&self) -> bool {
        match self.duration_seconds {
            Some(seconds) => seconds == WEEKLY_PERIOD_SECONDS,
            None => {
                let label = if self.model_scope.is_some() {
                    self.label
                        .split_once(" (")
                        .map_or(self.label.as_str(), |(label, _)| label)
                } else {
                    &self.label
                };
                matches!(
                    label.to_ascii_lowercase().as_str(),
                    "week" | "weekly" | "7d"
                )
            }
        }
    }

    /// Whether this is an unscoped seven-day allowance. A declared duration
    /// decides (exactly seven days, whatever the label); only a window with no
    /// duration falls back on a week label, so a monthly or model-scoped
    /// window is never read as a week.
    pub fn is_weekly_period(&self) -> bool {
        self.model_scope.is_none() && self.has_weekly_period_duration()
    }

    /// Whether this allowance spans a week or longer, including model-scoped labels.
    pub fn is_weekly_or_longer(&self) -> bool {
        let label = if self.model_scope.is_some() {
            self.label
                .split_once(" (")
                .map_or(self.label.as_str(), |(label, _)| label)
        } else {
            &self.label
        };
        is_weekly_quota_window(label)
            || self
                .duration_seconds
                .is_some_and(|seconds| seconds >= WEEKLY_PERIOD_SECONDS)
    }

    /// Exact remaining percentage before display rounding, preferring
    /// `(used, limit)` over the integer `remaining_percent`.
    pub fn remaining_pct(&self) -> Option<f64> {
        if let (Some(used), Some(limit)) = (self.used, self.limit)
            && limit > 0
        {
            let rem = limit.saturating_sub(used);
            return Some((100.0 * rem as f64 / limit as f64).clamp(0.0, 100.0));
        }
        self.remaining_percent.map(f64::from)
    }
}

/// What the daemon publishes about quota. The daemon is the only process that
/// asks a provider for quota; every surface reads this instead.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct QuotaSnapshot {
    /// Profiles pinned as preferred for load balancing until weekly quota reaches the reserve floor.
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    pub preferred_profiles: BTreeSet<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub quota_projections: Vec<mj_core::usage::ProfileQuotaProjection>,
    /// The latest report for each enabled profile.
    pub reports: BTreeMap<String, ProfileQuota>,
    /// Profiles the daemon is asking a provider about right now.
    pub probing: BTreeSet<String>,
    /// Probe cycles the daemon has finished. A surface that asked for a
    /// refresh remembers the value it saw and knows the refresh is over when
    /// this grows.
    pub cycles: u64,
    /// Why the weekly cross-role reserve solver produced no protection, when
    /// it failed. `None` while reserves are healthy or skipped. Additive wire
    /// field: older clients ignore it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reserve_solver_error: Option<String>,
}

/// The quota report shown for one harness profile.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProfileQuota {
    /// Monthly USD list price used as a subscription capacity proxy.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub monthly_price_usd: Option<u32>,
    /// Paid extra usage, independent of included quota and banked resets.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub paid_credits: Option<PaidCredits>,
    /// Unused provider-granted resets, absent when the provider cannot report them.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub banked_resets: Option<u64>,
    pub profile_id: String,
    pub harness: HarnessKind,
    pub windows: Vec<QuotaWindow>,
    pub extra: Option<String>,
    pub error: Option<String>,
    pub refreshed_at_epoch_seconds: u64,
    /// The provider answered 429 (too many requests): the daemon will not
    /// probe this profile again before this time. The windows, when there are
    /// any, are the last good reading, and `refreshed_at_epoch_seconds` is
    /// when it was taken.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rate_limited_until_epoch_seconds: Option<u64>,
    /// With a hold: when the daemon next asks the provider, one regular
    /// interval after the refused attempt or the end of the hold, whichever is
    /// later. Readers that predate it fall back to the hold's end.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub next_check_at_epoch_seconds: Option<u64>,
    /// SHA-256 hex of `(harness, provider_account_id)` when the harness exposes
    /// a stable account identifier, used to deduplicate shared logins across
    /// multiple configured profiles without storing PII.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub account_identity_hash: Option<String>,
}

/// Hash a provider account identifier into the PII-free key
/// [`ProfileQuota::account_identity_hash`] carries. The raw identifier is
/// normalized (trimmed, lowercased) before hashing so two readings of the
/// same account always agree, and only the digest is ever stored.
pub fn hash_account_identity(harness: HarnessKind, raw_id: &str) -> String {
    use sha2::{Digest, Sha256};
    let mut hash = Sha256::new();
    hash.update(format!("{harness:?}\0{}", raw_id.trim().to_ascii_lowercase()).as_bytes());
    mj_core::hex::lower_hex(hash.finalize())
}

/// Provider-native paid funds usable after included subscription quota ends.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", content = "balance", rename_all = "snake_case")]
pub enum PaidCredits {
    /// Remaining funds, constrained by any applicable spending cap.
    Limited(serde_json::Number),
    /// The provider explicitly reports unrestricted paid usage.
    Unlimited,
    /// The provider confirms funds but does not disclose their amount.
    Available,
}

impl PaidCredits {
    pub fn limited(balance: f64) -> Option<Self> {
        serde_json::Number::from_f64(balance.max(0.0))
            .filter(|_| balance.is_finite())
            .map(Self::Limited)
    }
}

/// Actionable refusal text shared by profile, doctor, and session views.
pub fn refused_login_message(profile_id: &str) -> String {
    format!("login refused; automatic renewal failed; run `mj login --profile {profile_id}`")
}

/// What the person sees when the provider refused a refresh token and the
/// daemon stopped sending it: the cause as far as it is known (an HTTP 4xx
/// answer says nothing more), and what to do.
pub fn renewal_refused_message(profile_id: &str, status: Option<u16>) -> String {
    match status {
        Some(status) => format!(
            "automatic renewal was refused by the provider (HTTP {status}); sign in again with `mj login --profile {profile_id}`"
        ),
        None => format!(
            "automatic renewal was refused by the provider's sign-in policy; sign in again with `mj login --profile {profile_id}`"
        ),
    }
}

impl ProfileQuota {
    /// The primary seven-day allowance used for weekly pace and tank summaries.
    /// Prefers an unscoped weekly window; for Antigravity (which only reports
    /// model-scoped pools), falls back to the `gemini`-scoped weekly window.
    pub fn primary_weekly_window(&self) -> Option<&QuotaWindow> {
        if let Some(window) = self.windows.iter().find(|window| window.is_weekly_period()) {
            return Some(window);
        }
        if self.harness == HarnessKind::Antigravity {
            return self.windows.iter().find(|window| {
                window.has_weekly_period_duration()
                    && antigravity_pool_of_window(window) == Some(AntigravityQuotaPool::Gemini)
            });
        }
        None
    }

    /// True when the profile's weekly allowance is at or below
    /// [`RESERVE_FLOOR_PCT`] with its reset still ahead (or unknown).
    ///
    /// Uses the unscoped weekly window when present; for Antigravity (which
    /// reports model-scoped pools, already filtered to the profile's
    /// configured pools when surfaced), checks that at least one weekly window
    /// is present and every weekly window is at or below the floor.
    pub fn primary_weekly_at_floor(&self, now_seconds: i64) -> bool {
        let window_at_floor = |window: &QuotaWindow| {
            !window
                .resets_at_epoch_seconds
                .is_some_and(|reset| reset <= now_seconds)
                && window
                    .remaining_pct()
                    .is_some_and(|rem| rem <= RESERVE_FLOOR_PCT)
        };
        if let Some(window) = self.windows.iter().find(|window| window.is_weekly_period()) {
            return window_at_floor(window);
        }
        if self.harness == HarnessKind::Antigravity {
            let mut weekly = self
                .windows
                .iter()
                .filter(|window| window.has_weekly_period_duration())
                .peekable();
            return weekly.peek().is_some() && weekly.all(window_at_floor);
        }
        false
    }

    /// What people see of an Antigravity report: only the windows of `pools`,
    /// the pools the profile uses. The stored report keeps every pool for
    /// selection and quota recovery. Other harnesses are unchanged.
    pub fn retain_antigravity_pools(&mut self, pools: &[AntigravityQuotaPool]) {
        if self.harness == HarnessKind::Antigravity {
            self.windows.retain(|window| {
                antigravity_pool_of_window(window).is_none_or(|pool| pools.contains(&pool))
            });
        }
    }

    /// A display projection of one pool; the original report retains all scopes
    /// for model selection and quota recovery.
    pub fn for_antigravity_pool(&self, pool: AntigravityQuotaPool) -> Self {
        let mut report = self.clone();
        report
            .windows
            .retain(|window| antigravity_pool_of_window(window) == Some(pool));
        for window in &mut report.windows {
            window.model_scope = None;
        }
        report
    }

    /// A window's name in text that lists a whole report: an Antigravity
    /// window also names its pool, as in `Week (Ge)`.
    pub fn window_label(&self, window: &QuotaWindow) -> String {
        match antigravity_pool_of_window(window) {
            Some(pool) if self.harness == HarnessKind::Antigravity => {
                format!("{} ({})", window.label, pool.label())
            }
            _ => window.label.clone(),
        }
    }

    /// Billing mode inferred from the daemon's cached report.
    pub fn billing_class(&self) -> QuotaBilling {
        if self.error.is_some() {
            QuotaBilling::Unknown
        } else if self.is_usage_priced() {
            QuotaBilling::Usage
        } else if !self.windows.is_empty() || self.paid_credits.is_some() {
            QuotaBilling::Subscription
        } else {
            QuotaBilling::Unknown
        }
    }

    /// Billing of a profile on `harness` given its last report, if any. A
    /// report that classifies the profile decides; otherwise the harness may
    /// decide on its own (see [`harness_billing`]).
    pub fn billing_for(harness: HarnessKind, report: Option<&Self>) -> QuotaBilling {
        match report.map_or(QuotaBilling::Unknown, Self::billing_class) {
            QuotaBilling::Unknown => harness_billing(harness),
            billing => billing,
        }
    }

    /// After a refused check: when the daemon checks again. A daemon that
    /// predates `next_check_at_epoch_seconds` checks again when the hold ends.
    pub fn next_check_at(&self) -> Option<u64> {
        let until = self.rate_limited_until_epoch_seconds?;
        Some(self.next_check_at_epoch_seconds.unwrap_or(until).max(until))
    }

    /// `quota check refused · next in N min` from a refused check until the
    /// next one runs. The provider refused the check, not the account; the
    /// windows beside it are the last good reading.
    pub fn rate_limit_label(&self, now: u64) -> Option<String> {
        let next = self.next_check_at().filter(|next| *next > now)?;
        Some(format!(
            "quota check refused · next in {} min",
            (next - now).div_ceil(60)
        ))
    }

    /// The refused-check label when there is no good reading behind it, so the
    /// label stands in for the reading. With a good reading, the reading is
    /// shown and the label is a note beside it.
    pub fn refused_check_without_reading(&self, now: u64) -> Option<String> {
        self.error.as_ref()?;
        self.rate_limit_label(now)
    }

    pub fn weekly_window(&self) -> Option<&QuotaWindow> {
        self.windows
            .iter()
            .find(|window| window.model_scope.is_none() && is_weekly_quota_window(&window.label))
    }

    pub fn five_hour_window(&self) -> Option<&QuotaWindow> {
        self.windows
            .iter()
            .find(|window| window.model_scope.is_none() && is_short_quota_window(&window.label))
    }

    /// Claude's model-specific Fable weekly allowance, when the provider
    /// reports the canonical seven-day scoped window.
    pub fn fable_weekly_window(&self) -> Option<&QuotaWindow> {
        if self.harness != HarnessKind::Claude {
            return None;
        }
        self.windows.iter().find(|window| {
            window.model_scope.as_deref() == Some("fable")
                && window.duration_seconds == Some(WEEKLY_PERIOD_SECONDS)
        })
    }

    /// The window that best represents this profile at a glance. Prefer a
    /// long-running allowance, then the short rolling window, then any other
    /// provider-defined window. Kimi plans without a weekly or monthly pool
    /// still have a usable rolling limit and must not read as unavailable.
    pub fn summary_window(&self) -> Option<&QuotaWindow> {
        self.weekly_window()
            .or_else(|| self.five_hour_window())
            .or_else(|| {
                self.windows
                    .iter()
                    .find(|window| window.model_scope.is_none())
            })
    }

    /// Whether the report says the profile is usage-priced: an API-billed
    /// harness has no subscription window to fill, so it reports the API label
    /// in place of one rather than inventing a percentage.
    pub fn is_usage_priced(&self) -> bool {
        self.error.is_none() && self.windows.is_empty() && self.extra.as_deref() == Some(API_LABEL)
    }

    /// Whether the report says the harness never shares its quota. OpenCode
    /// neither publishes an allowance nor reads one from its providers, so the
    /// profile reads `n/a` rather than as a failed probe.
    pub fn is_not_reported(&self) -> bool {
        self.error.is_none()
            && self.windows.is_empty()
            && self.extra.as_deref() == Some(NOT_REPORTED_LABEL)
    }

    /// Whether the report says the subscription is idle with nothing to read:
    /// no window is open, and the provider withholds every window until the
    /// next request opens one.
    pub fn is_idle_without_reading(&self) -> bool {
        self.error.is_none() && self.windows.is_empty() && self.extra.as_deref() == Some(IDLE_LABEL)
    }

    /// What a report without windows shows in place of a reading: `API` for a
    /// usage-priced profile, `n/a` for a harness that never shares its quota,
    /// `idle` for a subscription whose provider reports nothing while idle.
    pub fn windowless_label(&self) -> Option<&'static str> {
        if self.is_usage_priced() {
            Some(API_LABEL)
        } else if self.is_not_reported() {
            Some(NOT_REPORTED_LABEL)
        } else if self.is_idle_without_reading() {
            Some(IDLE_LABEL)
        } else {
            None
        }
    }

    pub fn five_hour_projects_exhaustion(&self) -> bool {
        self.five_hour_window().is_some_and(|window| {
            projects_exhaustion_before_reset(window, self.refreshed_at_epoch_seconds)
        })
    }

    pub fn compact(&self) -> String {
        if let Some(error) = &self.error {
            return quota_error_label(error);
        }
        let mut seen_resets = std::collections::BTreeSet::new();
        let has_long_window = self
            .windows
            .iter()
            .any(|window| !is_short_quota_window(&window.label));
        let mut parts = self
            .windows
            .iter()
            .filter(|window| {
                !is_short_quota_window(&window.label)
                    || !has_long_window
                    || projects_exhaustion_before_reset(window, self.refreshed_at_epoch_seconds)
            })
            .map(|window| {
                let usage = match (window.remaining_percent, window.used, window.limit) {
                    (Some(remaining), _, _) => format!("{remaining}% left"),
                    (_, Some(used), Some(limit)) => format!("{used}/{limit}"),
                    _ => "available".to_string(),
                };
                let label = self.window_label(window);
                match window
                    .resets
                    .as_ref()
                    .filter(|reset| seen_resets.insert((*reset).clone()))
                {
                    Some(reset) => format!("{label} {usage}, resets {reset}"),
                    None => format!("{label} {usage}"),
                }
            })
            .collect::<Vec<_>>();
        if let Some(extra) = &self.extra {
            parts.push(extra.clone());
        }
        if parts.is_empty() {
            "no quota windows reported".to_string()
        } else {
            parts.join(" · ")
        }
    }

    pub fn error_label(&self) -> Option<String> {
        self.error.as_deref().map(quota_error_label)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum QuotaBilling {
    Usage,
    Subscription,
    Unknown,
}

/// Billing a harness implies when no report classifies the profile. OpenCode
/// authenticates with API keys and reports no allowance, and dsh-acp talks to
/// DeepSeek's API, so both are billed per use. Other harnesses are unknown
/// until a report says.
pub fn harness_billing(harness: HarnessKind) -> QuotaBilling {
    match harness {
        HarnessKind::OpenCode | HarnessKind::Dsh => QuotaBilling::Usage,
        _ => QuotaBilling::Unknown,
    }
}

fn quota_error_label(error: &str) -> String {
    // This is the stable user-facing marker emitted by the Claude usage
    // adapter. Keep the display contract independent of the controller crate.
    if error.starts_with("login refused;") {
        "login required".to_owned()
    } else if error == "login expired" {
        error.to_string()
    } else if error.starts_with("rate limited") {
        // The provider is throttling the usage endpoint, which is not the same
        // as the quota being unknown for good.
        "rate limited".to_string()
    } else {
        "unavailable".to_string()
    }
}

/// The dashboard's long-window column. A harness billed monthly rather than
/// weekly belongs in the same column; the label itself names the real period.
fn is_weekly_quota_window(label: &str) -> bool {
    matches!(
        label.to_ascii_lowercase().as_str(),
        "week" | "weekly" | "7d" | "month" | "monthly"
    )
}

fn is_short_quota_window(label: &str) -> bool {
    matches!(
        label.to_ascii_lowercase().as_str(),
        "5h" | "5-hour" | "5 hour"
    )
}

/// Whether this window is on course to run out before it resets.
#[must_use]
pub fn projects_exhaustion(window: &QuotaWindow, now: u64) -> bool {
    projects_exhaustion_before_reset(window, now)
}

fn projects_exhaustion_before_reset(window: &QuotaWindow, now: u64) -> bool {
    const FIVE_HOURS_SECONDS: i64 = 5 * 60 * 60;
    let Some(reset) = window.resets_at_epoch_seconds else {
        return false;
    };
    let Ok(now) = i64::try_from(now) else {
        return false;
    };
    let remaining_time = reset - now;
    let elapsed = FIVE_HOURS_SECONDS - remaining_time;
    if remaining_time <= 0 || elapsed <= 0 || elapsed >= FIVE_HOURS_SECONDS {
        return false;
    }
    if let (Some(used), Some(limit)) = (window.used, window.limit)
        && limit > 0
    {
        return i128::from(used.clamp(0, limit)) * i128::from(FIVE_HOURS_SECONDS)
            > i128::from(limit) * i128::from(elapsed);
    }
    window
        .remaining_percent
        .is_some_and(|remaining| i64::from(100 - remaining) * FIVE_HOURS_SECONDS > 100 * elapsed)
}

/// Which existing TUI countdown convention applies to a quota window.
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ResetCountdownStyle {
    #[default]
    Long,
    FiveHour,
}

impl QuotaWindow {
    /// Whether this is the provider's short rolling five-hour window.
    pub fn is_five_hour(&self) -> bool {
        is_short_quota_window(&self.label)
    }

    pub fn reset_countdown_style(&self) -> ResetCountdownStyle {
        if self.is_five_hour() {
            ResetCountdownStyle::FiveHour
        } else {
            ResetCountdownStyle::Long
        }
    }

    pub fn reset_display(&self, now: u64, banked_resets: Option<u64>) -> String {
        format_quota_reset(
            now,
            self.resets_at_epoch_seconds,
            self.resets.as_deref(),
            self.reset_countdown_style(),
            banked_resets,
        )
    }
}

impl ProfileQuota {
    /// Only the long quota window carries the account's banked reset balance.
    pub fn banked_resets_for_window(&self, window: &QuotaWindow) -> Option<u64> {
        self.banked_resets.filter(|_| {
            self.weekly_window()
                .is_some_and(|weekly| weekly.label == window.label)
        })
    }
}

/// Render a reset time and its optional banked balance. The browser equivalent
/// is checked against the same examples in quota/reset_display_cases.json.
pub fn format_quota_reset(
    now: u64,
    reset: Option<i64>,
    fallback: Option<&str>,
    style: ResetCountdownStyle,
    banked_resets: Option<u64>,
) -> String {
    let mut display = match reset {
        Some(reset) => match style {
            ResetCountdownStyle::Long => quota_reset_countdown(now, reset),
            ResetCountdownStyle::FiveHour => five_hour_quota_reset_countdown(now, reset),
        },
        None => fallback.unwrap_or_default().to_owned(),
    };
    if let Some(count) = banked_resets.filter(|count| *count > 0) {
        if !display.is_empty() {
            display.push(' ');
        }
        display.push_str(&format!("[{count}]"));
    }
    display
}

pub fn quota_reset_countdown(now: u64, reset_at_epoch_seconds: i64) -> String {
    let Ok(reset) = u64::try_from(reset_at_epoch_seconds) else {
        return "now".into();
    };
    let remaining = reset.saturating_sub(now);
    if remaining == 0 {
        return "now".into();
    }

    const MINUTE: u64 = 60;
    const HOUR: u64 = 60 * MINUTE;
    const DAY: u64 = 24 * HOUR;
    if remaining >= DAY {
        let days = remaining / DAY;
        let hours = remaining % DAY / HOUR;
        format!("{days}d {hours}h")
    } else if remaining >= HOUR {
        let hours = remaining / HOUR;
        let minutes = remaining % HOUR / MINUTE;
        // Under ten hours the minutes decide whether to wait, so show them.
        if hours < 10 && minutes > 0 {
            format!("{hours}h {minutes}m")
        } else {
            format!("{hours}h")
        }
    } else if remaining >= MINUTE {
        format!("{}m", remaining / MINUTE)
    } else {
        "<1m".into()
    }
}

pub fn five_hour_quota_reset_countdown(now: u64, reset_at_epoch_seconds: i64) -> String {
    let Ok(reset) = u64::try_from(reset_at_epoch_seconds) else {
        return "now".into();
    };
    let remaining = reset.saturating_sub(now);
    if remaining == 0 {
        "now".into()
    } else if remaining < 60 {
        "<1m".into()
    } else if remaining < 60 * 60 {
        format!("{}m", remaining / 60)
    } else {
        let hours = remaining / (60 * 60);
        let minutes = remaining % (60 * 60) / 60;
        format!("{hours}h {minutes}m")
    }
}

/// Fill only missing reset data; fresh usage values always win. An
/// Antigravity pool is the same allowance whichever of its scopes a reading
/// carries, so a cached reading never returns beside a fresh one.
pub fn merge_reset_windows(windows: &mut Vec<QuotaWindow>, cached: &[QuotaWindow]) -> bool {
    let mut restored = false;
    for old in cached {
        let old_pool = antigravity_pool_of_window(old);
        if let Some(window) = windows.iter_mut().find(|w| {
            w.label.eq_ignore_ascii_case(&old.label)
                && (w.model_scope == old.model_scope
                    || old_pool.is_some() && antigravity_pool_of_window(w) == old_pool)
        }) {
            if window.resets_at_epoch_seconds.is_none() && old.resets_at_epoch_seconds.is_some() {
                window.resets_at_epoch_seconds = old.resets_at_epoch_seconds;
                window.resets = old.resets.clone();
                restored = true;
            }
        } else {
            windows.push(old.clone());
            restored |= old.resets_at_epoch_seconds.is_some();
        }
    }
    restored
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn quota_snapshot_accepts_older_wire_data_and_round_trips_preferences() {
        let legacy = serde_json::json!({"reports": {}, "probing": [], "cycles": 7});
        let mut snapshot: QuotaSnapshot = serde_json::from_value(legacy).unwrap();
        assert!(snapshot.preferred_profiles.is_empty());
        assert!(
            serde_json::to_value(&snapshot)
                .unwrap()
                .get("preferred_profiles")
                .is_none()
        );
        snapshot.preferred_profiles.insert("pinned".into());
        let wire = serde_json::to_value(&snapshot).unwrap();
        assert_eq!(wire["preferred_profiles"], serde_json::json!(["pinned"]));
        assert_eq!(
            serde_json::from_value::<QuotaSnapshot>(wire).unwrap(),
            snapshot
        );
    }

    #[test]
    fn reset_display_matches_shared_browser_cases() {
        #[derive(Deserialize)]
        struct Case {
            name: String,
            now: u64,
            reset: Option<i64>,
            fallback: Option<String>,
            style: ResetCountdownStyle,
            banked_resets: Option<u64>,
            expected: String,
        }
        let cases: Vec<Case> =
            serde_json::from_str(include_str!("quota/reset_display_cases.json")).unwrap();
        for case in cases {
            assert_eq!(
                format_quota_reset(
                    case.now,
                    case.reset,
                    case.fallback.as_deref(),
                    case.style,
                    case.banked_resets
                ),
                case.expected,
                "{}",
                case.name
            );
        }
    }

    #[test]
    fn a_refused_check_reads_as_minutes_until_the_next_check_and_ends_with_it() {
        let mut quota: ProfileQuota = serde_json::from_value(serde_json::json!({
            "profile_id": "claude", "harness": "claude", "windows": [],
            "extra": null, "error": null, "refreshed_at_epoch_seconds": 0,
            "rate_limited_until_epoch_seconds": 1000 + 15 * 60
        }))
        .unwrap();
        assert_eq!(
            quota.rate_limit_label(1000).as_deref(),
            Some("quota check refused · next in 15 min")
        );
        assert_eq!(
            quota.rate_limit_label(1000 + 15 * 60 - 1).as_deref(),
            Some("quota check refused · next in 1 min")
        );
        assert_eq!(quota.rate_limit_label(1000 + 15 * 60), None);
        // A short hold inside the regular interval: the label lasts until the
        // next check, not until the hold ends.
        quota.rate_limited_until_epoch_seconds = Some(1000 + 60);
        quota.next_check_at_epoch_seconds = Some(1000 + 10 * 60);
        assert_eq!(
            quota.rate_limit_label(1000 + 61).as_deref(),
            Some("quota check refused · next in 9 min")
        );
        assert_eq!(quota.rate_limit_label(1000 + 10 * 60), None);
        quota.rate_limited_until_epoch_seconds = None;
        assert_eq!(quota.next_check_at(), None);
        assert!(
            serde_json::to_value(&quota)
                .unwrap()
                .get("rate_limited_until_epoch_seconds")
                .is_none()
        );
    }

    #[test]
    fn account_identity_hashes_normalize_and_keep_no_raw_identifier() {
        let first = hash_account_identity(HarnessKind::Codex, "User@Example.com ");
        let second = hash_account_identity(HarnessKind::Codex, "user@example.com");
        assert_eq!(first, second);
        assert!(first.chars().all(|ch| ch.is_ascii_hexdigit()));
        assert!(!first.contains("user@example.com"));
        // The harness is part of the key: a shared identifier string on two
        // providers never coalesces accounts that are not shared.
        assert_ne!(
            first,
            hash_account_identity(HarnessKind::Claude, "user@example.com")
        );
        // Older reports without the field still decode, and `None` stays
        // out of the serialized form.
        let quota: ProfileQuota = serde_json::from_value(serde_json::json!({
            "profile_id": "codex", "harness": "codex", "windows": [],
            "extra": null, "error": null, "refreshed_at_epoch_seconds": 0
        }))
        .unwrap();
        assert_eq!(quota.account_identity_hash, None);
        assert!(
            serde_json::to_value(&quota)
                .unwrap()
                .get("account_identity_hash")
                .is_none()
        );
    }

    #[test]
    fn old_quota_reports_decode_without_a_banked_balance() {
        let quota: ProfileQuota = serde_json::from_value(serde_json::json!({
            "profile_id": "claude", "harness": "claude", "windows": [{
                "label": "Week", "remaining_percent": 75, "used": null,
                "limit": null, "resets": null, "resets_at_epoch_seconds": null
            }],
            "extra": null, "error": null, "refreshed_at_epoch_seconds": 0
        }))
        .unwrap();
        assert_eq!(quota.banked_resets, None);
        assert_eq!(quota.paid_credits, None);
        assert_eq!(quota.windows[0].duration_seconds, None);
        assert_eq!(quota.windows[0].model_scope, None);
        assert!(
            serde_json::to_value(&quota)
                .unwrap()
                .get("banked_resets")
                .is_none()
        );
    }
}
