//! Trailing-60-minute quota burn velocity, durable placement reservations, and
//! category burn statistics for the unified runway gate.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::{Arc, RwLock};

use mj_client::quota::{ProfileQuota, QuotaWindow, WEEKLY_PERIOD_SECONDS};
use mj_core::usage::model_catalog::ModelCatalogs;
use mj_core::usage::pricing::normalize_model;
use mj_core::usage::{HOUR_MS, hour_start_ms};

use crate::database::{
    CellCostKey, CellCostObservation, HourlyRoleDemandBucket, canonical_observed_category,
    load_hourly_role_demand_buckets,
};
use crate::profile_scheduler::{
    benchmark_task_usd, calibrated_prior_scale, cell_prior_usd, shrink_cell_cost_usd,
};

/// Tolerance for reset-deadline jitter before an interval is treated as a
/// shifted deadline (Codex / Antigravity) and dropped from velocity.
const RESET_SHIFT_TOLERANCE_SECONDS: i64 = 120;

/// Trailing window over which clean `quota_history` intervals are integrated.
const VELOCITY_WINDOW_SECONDS: i64 = 60 * 60;

/// Lookback window loaded from `quota_history` so the first clean reading
/// before the 60-minute boundary is included.
pub const HISTORY_LOOKBACK_SECONDS: u64 = 90 * 60;

/// Ratio history spans seven days. Re-logins that change the cache identity
/// isolate immediately. Plan-tier changes with the same identity blend until
/// the older readings age out.
pub const RATIO_LOOKBACK_SECONDS: u64 = 7 * 24 * 60 * 60;
const RATIO_REHYDRATE_INTERVAL_SECONDS: i64 = 60 * 60;

/// Default reservation lookback when only a single clean reading exists.
const SINGLE_READING_RESERVATION_LOOKBACK_SECONDS: i64 = 10 * 60;

/// Minimum completed sessions with `category` populated before replacing the
/// measured default burn/duration constants with local SQLite observations.
pub const LOCAL_CATEGORY_SWITCHOVER_MIN_SAMPLES: usize = 200;

/// Maximum recent completed sessions inspected per category during the hourly
/// background refresh.
pub const LOCAL_CATEGORY_MAX_SAMPLES: usize = 1000;

/// Maximum priced terminal sessions retained per category, model and effort.
pub const LOCAL_CELL_MAX_SAMPLES: usize = 500;

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum WindowKind {
    Short5h,
    Long,
}

impl WindowKind {
    pub fn from_window(window: &QuotaWindow) -> Self {
        if window.is_five_hour() {
            Self::Short5h
        } else {
            Self::Long
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct WindowKey {
    pub profile_id: String,
    pub cache_identity: String,
    pub window_kind: WindowKind,
    pub model_scope: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct WindowTelemetry {
    pub trailing_60m_pct_per_hour: f64,
    pub second_to_last_clean_ts: Option<i64>,
    pub five_hour_to_weekly_ratio: Option<f64>,
    pub has_trailing_interval: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RecentPlacement {
    pub category: String,
    pub model: Option<String>,
    pub effort: Option<String>,
    pub created_at_epoch_seconds: i64,
}

#[derive(Debug, Clone, PartialEq)]
pub struct CategoryBurnStats {
    pub mean_api_usd: f64,
    pub runway_duration_hours: f64,
    pub local_sample_count: usize,
}

/// Measured category burn defaults from the 2026-11-21 live-store empirical
/// analysis (180,417 turns / 50,192 children; `c4ecd0f90d14c80a4f0d25104e36eebe/report.md`),
/// with conservative initial defaults for unmeasured categories (`oracle`,
/// `orchestrator`, `primary`). Replaced per category once `N >= 200` local
/// completed sessions accumulate.
pub fn default_category_burn_stats(category: &str) -> CategoryBurnStats {
    match category {
        "straightforward" => CategoryBurnStats {
            mean_api_usd: 0.12,
            runway_duration_hours: 71.0 / 60.0,
            local_sample_count: 0,
        },
        "subtle" => CategoryBurnStats {
            mean_api_usd: 3.47,
            runway_duration_hours: 166.0 / 60.0,
            local_sample_count: 0,
        },
        "reviewer" | "brief_writer" => CategoryBurnStats {
            mean_api_usd: 0.22,
            runway_duration_hours: 6.0 / 60.0,
            local_sample_count: 0,
        },
        "oracle" => CategoryBurnStats {
            mean_api_usd: 0.50,
            runway_duration_hours: 15.0 / 60.0,
            local_sample_count: 0,
        },
        "supervisor" | "orchestrator" | "primary" => CategoryBurnStats {
            mean_api_usd: 5.00,
            runway_duration_hours: 180.0 / 60.0,
            local_sample_count: 0,
        },
        _ => CategoryBurnStats {
            mean_api_usd: 0.50,
            runway_duration_hours: 1.0,
            local_sample_count: 0,
        },
    }
}

/// Scale the benchmark weekly budget to the profile's monthly plan price.
pub fn effective_weekly_budget_usd(
    weekly_budget_usd: Option<f64>,
    p_eff: f64,
    plan_usd_per_month: Option<f64>,
) -> Option<f64> {
    let weekly_budget = weekly_budget_usd.filter(|v| v.is_finite() && *v > 0.0)?;
    let plan_price = plan_usd_per_month
        .filter(|v| v.is_finite() && *v > 0.0)
        .unwrap_or(200.0);
    let scale = if p_eff.is_finite() && p_eff > 0.0 {
        p_eff / plan_price
    } else {
        1.0
    };
    let effective_budget = weekly_budget * scale;
    (effective_budget.is_finite() && effective_budget > 0.0).then_some(effective_budget)
}

/// Convert a task's USD cost into weekly quota percentage points.
pub fn mean_burn_weekly_pct(
    mean_api_usd: f64,
    weekly_budget_usd: Option<f64>,
    p_eff: f64,
    plan_usd_per_month: Option<f64>,
) -> f64 {
    effective_weekly_budget_usd(weekly_budget_usd, p_eff, plan_usd_per_month)
        .map_or(0.0, |budget| (100.0 * mean_api_usd / budget).max(0.0))
}

/// Convert a weekly percentage burn into a 5-hour percentage burn when the
/// profile has an observed `five_hour_to_weekly_ratio`. When no paired ratio
/// is observed, returns `0.0` so the 5h runway gate relies on
/// `v_5h * min(d_category, t_5h_left)`.
pub fn mean_burn_for_window_pct(
    mean_api_usd: f64,
    window_kind: WindowKind,
    weekly_budget_usd: Option<f64>,
    p_eff: f64,
    plan_usd_per_month: Option<f64>,
    five_hour_to_weekly_ratio: Option<f64>,
) -> f64 {
    let weekly_pct =
        mean_burn_weekly_pct(mean_api_usd, weekly_budget_usd, p_eff, plan_usd_per_month);
    match window_kind {
        WindowKind::Long => weekly_pct,
        WindowKind::Short5h => {
            match five_hour_to_weekly_ratio.filter(|r| r.is_finite() && *r > 0.0) {
                Some(ratio) => weekly_pct * ratio,
                None => 0.0,
            }
        }
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct PaidSpillCounters {
    pub total_draws: u64,
    pub empty_draws: u64,
    pub empty_draws_by_category: BTreeMap<String, u64>,
    pub unsafe_sub_fallback: u64,
    pub unsafe_sub_fallback_by_category: BTreeMap<String, u64>,
    pub paid_spill_5h_unsafe: u64,
    pub paid_spill_weekly_unsafe: u64,
    /// Paid spills whose binding reason was a cross-role reserve holding a
    /// subscription pool below Tier 2, not the role's own weekly runway.
    pub sub_cross_role_reserved: u64,
    pub paid_spill_exhausted_or_absent: u64,
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct QuotaTelemetrySnapshot {
    pub projections: Vec<mj_core::usage::ProfileQuotaProjection>,
    pub paid_spill_counters: PaidSpillCounters,
    pub windows: BTreeMap<WindowKey, WindowTelemetry>,
    pub recent_placements: BTreeMap<String, Vec<RecentPlacement>>,
    pub category_stats: BTreeMap<String, CategoryBurnStats>,
    pub cell_costs: BTreeMap<CellCostKey, CellCostObservation>,
    /// The refresh-time cross-role weekly reserve plan. Empty until the first
    /// refresh, which leaves every draw with zero reserve.
    pub weekly_reserves: Arc<crate::weekly_reserve::CrossRoleReservePlan>,
    /// Currently active Google (Antigravity) subscription profile ID.
    ///
    /// Cautious interpretation of Google's TOS against load balancing across
    /// multiple subscriptions: pool Google's total weight against other
    /// providers, but draw from only one Google subscription until it is gone.
    /// Hopefully temporary if Google's TOS clarifies.
    pub active_google_profile: Option<String>,
}

impl QuotaTelemetrySnapshot {
    pub fn category_stats(&self, category: &str) -> CategoryBurnStats {
        self.category_stats
            .get(category)
            .cloned()
            .unwrap_or_else(|| default_category_burn_stats(category))
    }

    pub fn cell_cost_observation(
        &self,
        category: &str,
        model: &str,
        effort: Option<&str>,
    ) -> Option<CellCostObservation> {
        let mut key = CellCostKey {
            category: canonical_observed_category(category)
                .unwrap_or(category)
                .to_owned(),
            model: normalize_model(model.trim()),
            effort: None,
        };
        let mut total = CellCostObservation {
            total_api_usd: 0.0,
            sample_count: 0,
        };
        let mut add = |obs: &CellCostObservation| {
            total.total_api_usd += obs.total_api_usd;
            total.sample_count += obs.sample_count;
        };
        if let Some(effort) = normalized_cell_effort(effort) {
            if let Some(obs) = self.cell_costs.get(&key) {
                add(obs);
            }
            key.effort = Some(effort);
            if let Some(obs) = self.cell_costs.get(&key) {
                add(obs);
            }
        } else {
            for (_, obs) in self
                .cell_costs
                .range(key.clone()..)
                .take_while(|(cell, _)| cell.category == key.category && cell.model == key.model)
            {
                add(obs);
            }
        }
        (total.sample_count > 0).then_some(total)
    }

    pub fn window_telemetry(
        &self,
        profile_id: &str,
        cache_identity: Option<&str>,
        window_kind: WindowKind,
        model_scope: Option<&str>,
    ) -> Option<&WindowTelemetry> {
        if let Some(identity) = cache_identity {
            let key = WindowKey {
                profile_id: profile_id.to_owned(),
                cache_identity: identity.to_owned(),
                window_kind,
                model_scope: model_scope.map(str::to_owned),
            };
            // Exact match on `(profile_id, cache_identity)`: never mix history
            // from a superseded login identity.
            return self.windows.get(&key);
        }
        // Fallback match by `(profile_id, window_kind, model_scope)` only when
        // callers do not carry `cache_identity`.
        self.windows.iter().find_map(|(k, v)| {
            (k.profile_id == profile_id
                && k.window_kind == window_kind
                && k.model_scope.as_deref() == model_scope)
                .then_some(v)
        })
    }

    pub fn qualifying_placements(
        &self,
        profile_id: &str,
        second_to_last_clean_ts: Option<i64>,
        min_inclusive_ts: Option<i64>,
        now_seconds: i64,
    ) -> impl Iterator<Item = &RecentPlacement> + use<'_> {
        self.recent_placements
            .get(profile_id)
            .into_iter()
            .flatten()
            .filter(move |placement| {
                second_to_last_clean_ts.map_or_else(
                    || {
                        placement.created_at_epoch_seconds
                            >= now_seconds.saturating_sub(HISTORY_LOOKBACK_SECONDS as i64)
                    },
                    |cutoff| placement.created_at_epoch_seconds > cutoff,
                ) && min_inclusive_ts
                    .is_none_or(|floor| placement.created_at_epoch_seconds >= floor)
            })
    }

    /// Sum `mean_burn_pct(placement.category, window_kind)` over placements on
    /// `profile_id` created strictly after `second_to_last_clean_ts` (or all
    /// recent placements if `second_to_last_clean_ts` is `None`).
    #[allow(clippy::too_many_arguments)]
    pub fn reserved_pct(
        &self,
        profile_id: &str,
        window_kind: WindowKind,
        second_to_last_clean_ts: Option<i64>,
        weekly_budget_usd: Option<f64>,
        p_eff: f64,
        plan_usd_per_month: Option<f64>,
        five_hour_to_weekly_ratio: Option<f64>,
        now_seconds: i64,
    ) -> f64 {
        self.qualifying_placements(profile_id, second_to_last_clean_ts, None, now_seconds)
            .map(|placement| {
                let stats = self.category_stats(&placement.category);
                mean_burn_for_window_pct(
                    stats.mean_api_usd,
                    window_kind,
                    weekly_budget_usd,
                    p_eff,
                    plan_usd_per_month,
                    five_hour_to_weekly_ratio,
                )
            })
            .sum()
    }

    /// The caller role's protection status, decided at refresh time and looked
    /// up by pinned session, then role (and configured model for split
    /// reviewer legs). Never derived from the candidates that survived this
    /// draw: a cooled peer must not make a flexible role look protected or a
    /// protected reviewer look flexible.
    pub fn resolve_caller_membership(
        &self,
        category: &str,
        candidate_models: &[&str],
        session_id: Option<&str>,
    ) -> crate::weekly_reserve::RoleReserveMembership {
        use crate::weekly_reserve::RoleReserveMembership;
        if let Some(session_id) = session_id
            && let Some(membership) = self
                .weekly_reserves
                .pinned_session_membership
                .get(session_id)
        {
            return membership.clone();
        }
        let canonical = canonical_observed_category(category).unwrap_or(category);
        if canonical == "reviewer" {
            let lookup = |model: &str| {
                if let Some(membership) = self.weekly_reserves.reviewer_leg_membership.get(model) {
                    return Some(membership.clone());
                }
                let wanted = mj_core::model_catalog::normalize_model(model);
                self.weekly_reserves
                    .reviewer_leg_membership
                    .iter()
                    .find(|(leg, _)| mj_core::model_catalog::normalize_model(leg) == wanted)
                    .map(|(_, membership)| membership.clone())
            };
            for model in candidate_models {
                if let Some(membership) = lookup(model) {
                    return membership;
                }
            }
            return self
                .weekly_reserves
                .role_membership
                .get("reviewer")
                .cloned()
                .unwrap_or(RoleReserveMembership::Flexible);
        }
        self.weekly_reserves
            .role_membership
            .get(canonical)
            .cloned()
            .unwrap_or(RoleReserveMembership::Flexible)
    }

    /// Weekly percentage points the caller must leave untouched on the physical
    /// pool behind `(profile_id, model_scope)`. `0.0` when the plan does not
    /// map the profile or reserves nothing there.
    pub fn cross_role_reserve_pct(
        &self,
        profile_id: &str,
        model_scope: Option<&str>,
        caller: &crate::weekly_reserve::RoleReserveMembership,
    ) -> f64 {
        let Some(pool_id) = self
            .weekly_reserves
            .profile_to_pool
            .get(&(profile_id.to_owned(), model_scope.map(str::to_owned)))
        else {
            return 0.0;
        };
        self.weekly_reserves.reserve_against(pool_id, caller)
    }

    /// Why the cross-role reserve solver produced no protection, when it
    /// failed. Surfaced by `mj quota` so a solver failure is never silent.
    pub fn reserve_solver_error(&self) -> Option<&str> {
        match &self.weekly_reserves.status {
            crate::weekly_reserve::ReserveSolveStatus::Failed { reason } => Some(reason),
            crate::weekly_reserve::ReserveSolveStatus::SkippedNoProtectedDemand
            | crate::weekly_reserve::ReserveSolveStatus::Solved { .. } => None,
        }
    }
}

pub(crate) fn normalized_cell_effort(effort: Option<&str>) -> Option<String> {
    effort
        .map(str::trim)
        .filter(|e| !e.is_empty())
        .map(str::to_ascii_lowercase)
}

/// Extract usage percentage in `[0.0, 100.0]` from a `QuotaWindow`:
/// `100.0 * used / limit` when both `used` and `limit > 0`, else
/// `100.0 - remaining_percent`.
fn window_used_pct(window: &QuotaWindow) -> Option<f64> {
    if let (Some(used), Some(limit)) = (window.used, window.limit)
        && limit > 0
    {
        return Some((100.0 * used as f64 / limit as f64).clamp(0.0, 100.0));
    }
    window
        .remaining_percent
        .map(|rem| (100.0 - f64::from(rem)).clamp(0.0, 100.0))
}

#[derive(Debug, Clone)]
struct SamplePoint {
    ts: i64,
    used_pct: f64,
    resets_at: Option<i64>,
}

/// Compute `WindowTelemetry` entries for one `(profile_id, cache_identity)`
/// from raw `quota_history` rows (in any order).
pub fn compute_window_telemetry(
    profile_id: &str,
    cache_identity: &str,
    history: &[ProfileQuota],
    now_seconds: i64,
) -> BTreeMap<WindowKey, WindowTelemetry> {
    let clean = clean_history(history);

    let cutoff = now_seconds.saturating_sub(VELOCITY_WINDOW_SECONDS);

    // Group clean samples by (window_kind, model_scope).
    let mut series: BTreeMap<(WindowKind, Option<String>), Vec<SamplePoint>> = BTreeMap::new();
    for row in &clean {
        let ts = i64::try_from(row.refreshed_at_epoch_seconds).unwrap_or(i64::MAX);
        for window in &row.windows {
            let Some(used_pct) = window_used_pct(window) else {
                continue;
            };
            let kind = WindowKind::from_window(window);
            let scope = window.model_scope.clone();
            series.entry((kind, scope)).or_default().push(SamplePoint {
                ts,
                used_pct,
                resets_at: window.resets_at_epoch_seconds,
            });
        }
    }

    let mut sums_by_scope = BTreeMap::new();
    accumulate_ratio_deltas(&clean, None, &mut sums_by_scope);

    let mut out = BTreeMap::new();
    for ((window_kind, model_scope), points) in series {
        let second_to_last_clean_ts = match points.len() {
            0 => None,
            1 => Some(
                points[0]
                    .ts
                    .saturating_sub(SINGLE_READING_RESERVATION_LOOKBACK_SECONDS),
            ),
            n => Some(points[n - 2].ts),
        };

        let mut sum_delta_used = 0.0;
        let mut sum_delta_hours = 0.0;
        for pair in points.windows(2) {
            let (prev, cur) = (&pair[0], &pair[1]);
            // Only integrate intervals whose end lies within the trailing 60 minutes.
            if cur.ts < cutoff {
                continue;
            }
            if is_corrupted_interval(
                prev.ts,
                cur.ts,
                prev.used_pct,
                cur.used_pct,
                prev.resets_at,
                cur.resets_at,
            ) {
                continue;
            }
            sum_delta_used += cur.used_pct - prev.used_pct;
            sum_delta_hours += (cur.ts - prev.ts) as f64 / 3600.0;
        }
        let trailing_60m_pct_per_hour = if sum_delta_hours > 0.0 {
            (sum_delta_used / sum_delta_hours).max(0.0)
        } else {
            0.0
        };

        let five_hour_to_weekly_ratio = ratio_for_scope(&sums_by_scope, &model_scope);

        out.insert(
            WindowKey {
                profile_id: profile_id.to_owned(),
                cache_identity: cache_identity.to_owned(),
                window_kind,
                model_scope,
            },
            WindowTelemetry {
                trailing_60m_pct_per_hour,
                has_trailing_interval: sum_delta_hours > 0.0,
                second_to_last_clean_ts,
                five_hour_to_weekly_ratio,
            },
        );
    }
    out
}

fn clean_history(history: &[ProfileQuota]) -> Vec<&ProfileQuota> {
    let mut clean: Vec<&ProfileQuota> = history
        .iter()
        .filter(|row| row.error.is_none() && !row.windows.is_empty())
        .collect();
    clean.sort_by_key(|row| row.refreshed_at_epoch_seconds);
    clean
}

fn accumulate_ratio_deltas(
    clean: &[&ProfileQuota],
    min_cur_ts_exclusive: Option<i64>,
    sums_by_scope: &mut BTreeMap<Option<String>, (f64, f64)>,
) -> Option<i64> {
    for pair in clean.windows(2) {
        let (prev, cur) = (pair[0], pair[1]);
        let prev_ts = i64::try_from(prev.refreshed_at_epoch_seconds).unwrap_or(i64::MAX);
        let cur_ts = i64::try_from(cur.refreshed_at_epoch_seconds).unwrap_or(i64::MAX);
        if cur_ts <= prev_ts || min_cur_ts_exclusive.is_some_and(|min| cur_ts <= min) {
            continue;
        }
        // Match windows by (kind, model_scope) between prev and cur.
        let mut short_deltas: BTreeMap<Option<String>, f64> = BTreeMap::new();
        let mut long_deltas: BTreeMap<Option<String>, f64> = BTreeMap::new();
        for cur_w in &cur.windows {
            let Some(cur_used) = window_used_pct(cur_w) else {
                continue;
            };
            let kind = WindowKind::from_window(cur_w);
            let Some(prev_w) = prev.windows.iter().find(|pw| {
                WindowKind::from_window(pw) == kind && pw.model_scope == cur_w.model_scope
            }) else {
                continue;
            };
            let Some(prev_used) = window_used_pct(prev_w) else {
                continue;
            };
            if is_corrupted_interval(
                prev_ts,
                cur_ts,
                prev_used,
                cur_used,
                prev_w.resets_at_epoch_seconds,
                cur_w.resets_at_epoch_seconds,
            ) {
                continue;
            }
            let delta = cur_used - prev_used;
            let deltas = match kind {
                WindowKind::Short5h => &mut short_deltas,
                WindowKind::Long => &mut long_deltas,
            };
            deltas.insert(cur_w.model_scope.clone(), delta);
        }
        for (scope, d_5h) in &short_deltas {
            if let Some(d_long) = long_deltas.get(scope).or_else(|| long_deltas.get(&None))
                && (*d_5h > 0.0 || *d_long > 0.0)
            {
                let entry = sums_by_scope.entry(scope.clone()).or_default();
                entry.0 += *d_5h;
                entry.1 += *d_long;
            }
        }
    }
    clean
        .last()
        .map(|row| i64::try_from(row.refreshed_at_epoch_seconds).unwrap_or(i64::MAX))
}

fn ratio_for_scope(
    sums_by_scope: &BTreeMap<Option<String>, (f64, f64)>,
    scope: &Option<String>,
) -> Option<f64> {
    sums_by_scope
        .get(scope)
        .or_else(|| sums_by_scope.get(&None))
        .and_then(|(num, den)| (*den > 0.0 && *num > 0.0).then_some(*num / *den))
}

fn is_corrupted_interval(
    prev_ts: i64,
    cur_ts: i64,
    prev_used: f64,
    cur_used: f64,
    prev_reset: Option<i64>,
    cur_reset: Option<i64>,
) -> bool {
    if cur_ts <= prev_ts {
        return true;
    }
    if cur_used < prev_used {
        return true;
    }
    if let (Some(pr), Some(cr)) = (prev_reset, cur_reset)
        && (cr - pr).abs() > RESET_SHIFT_TOLERANCE_SECONDS
    {
        return true;
    }
    false
}

/// One enabled account whose weekly consumption a report asks for.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct QuotaUsageProfile {
    pub profile_id: String,
    /// The identity the daemon's quota poller currently probes this profile
    /// under; `None` before its first publication, when nothing is attributable.
    pub cache_identity: Option<String>,
    pub monthly_price_usd: Option<u32>,
}

/// The usage-report entry for one enabled profile, from its poller publication
/// (`None` before its first). Profiles known to be usage-priced or without any
/// quota to report have no allowance to consume, so they are left out and never
/// count as quota the user holds.
pub fn quota_usage_profile(
    profile_id: &str,
    publication: Option<&crate::quota::QuotaReportPublication>,
) -> Option<QuotaUsageProfile> {
    let report = publication.and_then(|publication| {
        publication
            .last_good
            .as_ref()
            .or(publication.report.as_ref())
    });
    if report.is_some_and(|report| report.is_usage_priced() || report.is_not_reported()) {
        return None;
    }
    Some(QuotaUsageProfile {
        profile_id: profile_id.to_owned(),
        cache_identity: publication.map(|publication| publication.cache_identity.clone()),
        monthly_price_usd: report.and_then(|report| report.monthly_price_usd),
    })
}

/// Each profile's unscoped weekly quota consumed in the inclusive intervals,
/// read from `quota_history`. Blocking: one bracketing read per profile. A
/// profile with no identity, no measurable weekly reading or an unreadable
/// history yields `None` (a failed read is logged). An empty selection is zero.
pub fn weekly_quota_usage(
    profiles: Vec<QuotaUsageProfile>,
    intervals: &[(i64, i64)],
) -> Vec<mj_core::usage::ProfileQuotaUsage> {
    weekly_quota_usage_with_loader(profiles, intervals, |identity, profile, start, end| {
        crate::database::load_quota_history_bracketing(
            identity,
            profile,
            start,
            end,
            WEEKLY_PERIOD_SECONDS as u64,
            has_weekly_reading,
        )
    })
}

fn weekly_quota_usage_with_loader(
    profiles: Vec<QuotaUsageProfile>,
    intervals: &[(i64, i64)],
    load: impl Fn(&str, &str, u64, u64) -> anyhow::Result<Vec<ProfileQuota>>,
) -> Vec<mj_core::usage::ProfileQuotaUsage> {
    let spans: Vec<_> = intervals
        .iter()
        .map(|&(start, end)| weekly_usage_span(start, end))
        .collect();
    profiles
        .into_iter()
        .map(|profile| {
            let consumption = if spans.is_empty() {
                Some((
                    WeeklyConsumption {
                        basis_points: 0,
                        partial: false,
                    },
                    0,
                ))
            } else {
                profile.cache_identity.as_deref().and_then(|identity| {
                    let since = spans.first()?.0;
                    let until = spans.last()?.1;
                    let bounds = u64::try_from(since).ok().zip(u64::try_from(until).ok())?;
                    match load(identity, &profile.profile_id, bounds.0, bounds.1) {
                        Ok(history) => weekly_consumption_with_coverage(&history, &spans),
                        Err(error) => {
                            tracing::warn!(
                                profile_id = %profile.profile_id,
                                error = %format!("{error:#}"),
                                "could not read the stored quota probes for the usage report"
                            );
                            None
                        }
                    }
                })
            };
            mj_core::usage::ProfileQuotaUsage {
                profile: profile.profile_id,
                consumed_basis_points: consumption.map(|(consumption, _)| consumption.basis_points),
                partial: consumption.is_some_and(|(consumption, _)| consumption.partial),
                covered_seconds: consumption.and_then(|(_, covered)| u64::try_from(covered).ok()),
                monthly_price_usd: profile.monthly_price_usd,
            }
        })
        .collect()
}

/// A report span in whole seconds, `since` inclusive and `until` exclusive,
/// from the report's millisecond bounds, whose `until_ms` is inclusive: a
/// completed hour ends at `HH:59:59.999`, and its last second must count.
fn weekly_usage_span(since_ms: i64, until_ms: i64) -> (i64, i64) {
    (
        since_ms.div_euclid(1000),
        until_ms.div_euclid(1000).saturating_add(1),
    )
}

/// The primary weekly reading of a successful probe: the one interpretation
/// both the history reader's edge search and the measurement use. A reading
/// whose own reset time has passed describes no live weekly window (the
/// provider has not yet reported the next one), so it is not a reading.
fn weekly_reading(probe: &ProfileQuota) -> Option<SamplePoint> {
    if probe.error.is_some() {
        return None;
    }
    let window = probe.primary_weekly_window()?;
    sample_for_window(probe, window)
}

fn sample_for_window(probe: &ProfileQuota, window: &QuotaWindow) -> Option<SamplePoint> {
    if probe.error.is_some() {
        return None;
    }
    let ts = i64::try_from(probe.refreshed_at_epoch_seconds).unwrap_or(i64::MAX);
    if window
        .resets_at_epoch_seconds
        .is_some_and(|reset| reset <= ts)
    {
        return None;
    }
    Some(SamplePoint {
        ts,
        used_pct: window_used_pct(window)?,
        resets_at: window.resets_at_epoch_seconds,
    })
}

/// Whether the probe carries a weekly reading the measurement can use.
pub fn has_weekly_reading(probe: &ProfileQuota) -> bool {
    weekly_reading(probe).is_some()
}

/// Weekly quota consumed over a span and whether the probes covered all of it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct WeeklyConsumption {
    /// 10,000 is all of one weekly allowance.
    pub basis_points: u64,
    /// Some of the span could not be measured: it lies before the first
    /// reading or after the last, or it is an interval that could not be read.
    pub partial: bool,
}

/// Weekly quota consumed over `since..until` (epoch seconds, `until`
/// exclusive), estimated from the probes around and inside the span.
/// - Consecutive probes that both read the unscoped weekly window give the
///   used-percent growth between them; an interval crossing a span edge counts
///   in proportion to the part inside, as if use were even, which can over- or
///   under-count that edge.
/// - A probe whose own reset time has passed is no reading (`weekly_reading`),
///   so a counter left standing after its deadline is never an endpoint.
/// - When the weekly deadline fell inside the interval (the old deadline is at
///   or before the later probe) and the next deadline is later, only the later
///   reading counts, spread from the old deadline to that probe. What was used
///   before the reset is lost, so that part of the span is not covered.
/// - Intervals that cannot be read as use count for nothing and are not
///   covered: a deadline that moved without elapsing (provider jitter), a fall
///   in use with no reset, and probes more than one weekly period apart, which
///   hide whole allowance cycles.
/// - Nothing is extrapolated before the first reading or past the last, so a
///   span ending now is partial.
///
/// `partial` is true unless every second of the span lies in a measured
/// interval. `None` when no interval overlapping the span could be measured,
/// which is not the same as measuring zero use.
pub fn weekly_consumption(
    history: &[ProfileQuota],
    since: i64,
    until: i64,
) -> Option<WeeklyConsumption> {
    weekly_consumption_in_spans(history, &[(since, until)])
}

fn weekly_consumption_in_spans(
    history: &[ProfileQuota],
    spans: &[(i64, i64)],
) -> Option<WeeklyConsumption> {
    weekly_consumption_with_coverage(history, spans).map(|(c, _)| c)
}

fn weekly_consumption_with_coverage(
    history: &[ProfileQuota],
    spans: &[(i64, i64)],
) -> Option<(WeeklyConsumption, i64)> {
    consumption_with_coverage(history, spans, weekly_reading)
}

/// `(consumed percentage points, covered seconds, measured intervals)`, where
/// each interval is in epoch seconds.
type WeeklyIntervalCoverage = (f64, i64, Vec<(i64, i64)>);

/// 7-day weekly percentage points consumed over `spans`, with the intervals
/// whose probes actually measured them. Each interval is the probe pair's
/// `(from, to)` clipped to the span, so a caller can pair demand booked in an
/// hour with the time the account was observed.
fn weekly_consumption_with_intervals(
    history: &[ProfileQuota],
    scope: Option<&str>,
    spans: &[(i64, i64)],
) -> Option<WeeklyIntervalCoverage> {
    let intervals = measured_intervals(history, spans, |report| {
        sample_for_window(report, weekly_window_for_scope(report, scope)?)
    });
    let covered: i64 = intervals
        .iter()
        .map(|interval| interval.end - interval.start)
        .sum();
    (covered > 0).then(|| {
        (
            intervals
                .iter()
                .map(|interval| interval.used_pct)
                .sum::<f64>(),
            covered,
            intervals
                .iter()
                .map(|interval| (interval.start, interval.end))
                .collect(),
        )
    })
}

/// One probe pair's measured interval, clipped to the measured spans, and the
/// share of that pair's use falling inside it.
struct MeasuredInterval {
    start: i64,
    end: i64,
    used_pct: f64,
}

/// Every interval between consecutive probes whose use can be measured,
/// clipped to `spans`. This is the only implementation of the interval
/// validation both the weekly measurement and the empirical calibration use:
/// a deadline that moved without elapsing, a fall in use with no reset, probes
/// more than one weekly period apart, and an unreadable reset split all reject
/// an interval here.
fn measured_intervals(
    history: &[ProfileQuota],
    spans: &[(i64, i64)],
    reading: impl Fn(&ProfileQuota) -> Option<SamplePoint>,
) -> Vec<MeasuredInterval> {
    let mut readings: Vec<SamplePoint> = history.iter().filter_map(reading).collect();
    readings.sort_by_key(|reading| reading.ts);
    let mut intervals = Vec::new();
    for pair in readings.windows(2) {
        let (prev, cur) = (&pair[0], &pair[1]);
        if cur.ts <= prev.ts || cur.ts - prev.ts > WEEKLY_PERIOD_SECONDS {
            continue;
        }
        let (from, used) = match (prev.resets_at, cur.resets_at) {
            (Some(old), Some(new)) if (new - old).abs() > RESET_SHIFT_TOLERANCE_SECONDS => {
                // A reset happened between the probes only if the old deadline
                // (after the earlier probe, which `weekly_reading` ensures)
                // fell by the later one; otherwise the use cannot be split.
                if old > cur.ts {
                    continue;
                }
                (old, cur.used_pct)
            }
            _ if cur.used_pct < prev.used_pct => continue,
            _ => (prev.ts, cur.used_pct - prev.used_pct),
        };
        if cur.ts <= from {
            continue;
        }
        for &(since, until) in spans {
            let start = from.max(since);
            let end = cur.ts.min(until);
            if end <= start {
                continue;
            }
            intervals.push(MeasuredInterval {
                start,
                end,
                used_pct: used * (end - start) as f64 / (cur.ts - from) as f64,
            });
        }
    }
    intervals
}

fn consumption_with_coverage(
    history: &[ProfileQuota],
    spans: &[(i64, i64)],
    reading: impl Fn(&ProfileQuota) -> Option<SamplePoint>,
) -> Option<(WeeklyConsumption, i64)> {
    let duration: i64 = spans
        .iter()
        .map(|&(since, until)| until.saturating_sub(since).max(0))
        .sum();
    if duration == 0 {
        return None;
    }
    let intervals = measured_intervals(history, spans, reading);
    let covered: i64 = intervals
        .iter()
        .map(|interval| interval.end - interval.start)
        .sum();
    let consumed_pct: f64 = intervals.iter().map(|interval| interval.used_pct).sum();
    (covered > 0).then(|| {
        (
            WeeklyConsumption {
                basis_points: (consumed_pct * 100.0).round() as u64,
                partial: covered < duration,
            },
            covered,
        )
    })
}

/// Seconds of `[start, end)` covered by `intervals`, which
/// [`measured_intervals`] emits in ascending start order. Overlaps are merged
/// defensively and the result is clamped to the requested span.
fn measured_overlap_seconds(intervals: &[(i64, i64)], start: i64, end: i64) -> i64 {
    let mut covered = 0i64;
    let mut cursor = start;
    for &(from, until) in intervals {
        let from = from.max(cursor);
        let until = until.min(end);
        if until > from {
            covered += until - from;
            cursor = until;
        }
    }
    covered.clamp(0, end.saturating_sub(start).max(0))
}

/// The advertised catalog shapes that decide how a turn prices, keyed by
/// profile: each choice's launch value and resolved identity, sorted and
/// deduplicated. A change to any of them can reprice demand already cached.
fn catalog_fingerprint(catalogs: &ModelCatalogs) -> BTreeMap<String, Vec<(String, String)>> {
    catalogs
        .0
        .iter()
        .map(|(profile_id, choices)| {
            let mut pairs: Vec<(String, String)> = choices
                .iter()
                .map(|choice| {
                    (
                        choice.value.clone(),
                        mj_core::model_catalog::choice_model_id(choice),
                    )
                })
                .collect();
            pairs.sort();
            pairs.dedup();
            (profile_id.clone(), pairs)
        })
        .collect()
}

/// Rolling 168-hour in-memory cache of hourly role-demand buckets, refreshed
/// incrementally off the telemetry write lock. The first refresh loads the
/// trailing seven days; later refreshes reload from the previous clock hour
/// through now, which also backfills any missed refresh gap, and replace
/// those hour keys.
#[derive(Debug, Clone, Default)]
pub struct RoleDemandCache {
    pub hours: BTreeMap<i64, Vec<HourlyRoleDemandBucket>>,
    pub last_full_load_epoch_seconds: Option<i64>,
    /// When the last successful refresh finished; `None` until the first one.
    pub last_refresh_epoch_seconds: Option<i64>,
    /// The catalog fingerprint the cached hours were priced with. A different
    /// fingerprint relights aliases, so the whole window must be reloaded.
    pub last_catalog_fingerprint: Option<BTreeMap<String, Vec<(String, String)>>>,
}

#[derive(Debug, Clone, Default)]
struct RatioLedger {
    sums_by_scope: BTreeMap<Option<String>, (f64, f64)>,
    last_clean_ts: Option<i64>,
    hydrated_at: i64,
}

impl RatioLedger {
    fn accumulate(&mut self, history: &[ProfileQuota]) {
        let observed_max_ts = accumulate_ratio_deltas(
            &clean_history(history),
            self.last_clean_ts,
            &mut self.sums_by_scope,
        );
        self.last_clean_ts = self.last_clean_ts.max(observed_max_ts);
    }

    fn ratio_for_scope(&self, scope: &Option<String>) -> Option<f64> {
        ratio_for_scope(&self.sums_by_scope, scope)
    }
}

/// The daemon inputs the off-lock cross-role reserve refresh needs besides the
/// per-profile `quota_history` it loads itself.
pub struct ReserveRefreshInputs<'a> {
    pub config: &'a mj_core::config::Config,
    /// Each profile's newest advertised model list.
    pub advertised_models: &'a BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>>,
    /// Known effort values per profile and model launch value; an absent model
    /// or profile means efforts are unknown, an empty list that none exist.
    pub advertised_efforts: &'a BTreeMap<String, BTreeMap<String, Vec<String>>>,
    pub power_ranking: &'a crate::power_ranking::PowerRankingSnapshot,
    /// Active top-level and orchestrator sessions mapped to
    /// `(profile_id, current model)`.
    pub pinned_sessions: &'a BTreeMap<String, (String, Option<String>)>,
    /// Reports used for reserve planning. Unlike the projection reports, these
    /// keep a schedulable `last_good` during a transient probe error and keep
    /// profiles whose windows are empty (API-billed), so neither disappears
    /// from the plan while the scheduler can still draw it.
    pub reserve_reports: &'a [(String, String, ProfileQuota)],
}

/// A weekly reading older than this no longer describes a censored hour: the
/// account may have reset in the gap, so the hour stays uncensored.
const MAX_CENSORED_READING_AGE_SECONDS: i64 = 6 * 3600;

/// Load each profile's 7-day `quota_history` exactly once, shared by the
/// projection forecast and the empirical weekly-budget calibration. Reserve
/// reports can name profiles the projections have no report for, so the union
/// of both report sets is loaded.
fn load_report_histories(
    reports: &[(String, String, ProfileQuota)],
    reserve_reports: &[(String, String, ProfileQuota)],
    now: i64,
    load_history: &mut impl FnMut(&str, &str, u64) -> anyhow::Result<Vec<ProfileQuota>>,
) -> anyhow::Result<BTreeMap<String, Vec<ProfileQuota>>> {
    let since = u64::try_from(now)
        .unwrap_or(0)
        .saturating_sub(RATIO_LOOKBACK_SECONDS);
    let mut histories: BTreeMap<String, Vec<ProfileQuota>> = BTreeMap::new();
    for (profile_id, identity, _) in reports.iter().chain(reserve_reports) {
        if histories.contains_key(profile_id) {
            continue;
        }
        histories.insert(
            profile_id.clone(),
            load_history(identity, profile_id, since)?,
        );
    }
    Ok(histories)
}

/// The weekly window a `(profile, model_scope)` pool reads its balance from.
fn weekly_window_for_scope<'a>(
    report: &'a ProfileQuota,
    scope: Option<&str>,
) -> Option<&'a QuotaWindow> {
    report.windows.iter().find(|window| {
        WindowKind::from_window(window) == WindowKind::Long
            && window.model_scope.as_deref() == scope
            && window.is_weekly_or_longer()
    })
}

/// Hours in the trailing week whose end had a fresh weekly reading at
/// 0% remaining, keyed by `(profile_id, model_scope)`.
fn check_censored_hours(
    resolution: &crate::weekly_reserve::PhysicalPoolResolution,
    histories: &BTreeMap<String, Vec<ProfileQuota>>,
    now: i64,
) -> BTreeMap<(String, Option<String>), BTreeSet<i64>> {
    let current_hour = hour_start_ms(now.saturating_mul(1000));
    let mut censored = BTreeMap::new();
    for (profile_id, scope) in resolution.profile_to_pool.keys() {
        let Some(history) = histories.get(profile_id) else {
            continue;
        };
        let mut readings: Vec<(i64, f64, Option<i64>)> = history
            .iter()
            .filter_map(|probe| {
                let window = weekly_window_for_scope(probe, scope.as_deref())?;
                let sample = sample_for_window(probe, window)?;
                Some((
                    sample.ts,
                    (100.0 - sample.used_pct).clamp(0.0, 100.0),
                    sample.resets_at,
                ))
            })
            .collect();
        readings.sort_by_key(|(ts, _, _)| *ts);
        if readings.is_empty() {
            continue;
        }
        let mut hours = BTreeSet::new();
        for back in 0..168i64 {
            let hour = current_hour.saturating_sub(back * HOUR_MS);
            let hour_end = (hour + HOUR_MS - 1) / 1000;
            let latest = readings.iter().rev().find(|(ts, _, reset)| {
                *ts <= hour_end
                    && hour_end - *ts <= MAX_CENSORED_READING_AGE_SECONDS
                    && reset.is_none_or(|reset| reset > hour_end)
            });
            if latest.is_some_and(|(_, remaining, _)| *remaining <= 0.0) {
                hours.insert(hour);
            }
        }
        if !hours.is_empty() {
            censored.insert((profile_id.clone(), scope.clone()), hours);
        }
    }
    censored
}

/// The configured roles the reserve planner classifies. A configured model
/// choice carries no harness: every harness offering that model participates,
/// so classification sees all eligible pools and paid fallbacks.
fn reserve_roles(config: &mj_core::config::Config) -> Vec<crate::weekly_reserve::ReserveRoleInput> {
    use crate::weekly_reserve::{ReserveRoleChoice, ReserveRoleInput};
    let mut roles = Vec::new();
    let mut push = |role: &str, choices: &[mj_core::config::SubagentChoice]| {
        let choices: Vec<ReserveRoleChoice> = choices
            .iter()
            .filter_map(|choice| {
                let model = choice.model.trim();
                if model.is_empty() {
                    return None;
                }
                Some(ReserveRoleChoice {
                    harness: None,
                    model: model.to_owned(),
                    effort: choice
                        .effort
                        .as_deref()
                        .map(str::trim)
                        .filter(|effort| !effort.is_empty())
                        .map(str::to_owned),
                })
            })
            .collect();
        if !choices.is_empty() {
            roles.push(ReserveRoleInput {
                role: role.to_owned(),
                choices,
            });
        }
    };
    push("primary", &config.subagents.primary);
    push("straightforward", &config.subagents.straightforward);
    push("subtle", &config.subagents.subtle);
    push("oracle", &config.subagents.oracle);
    push("reviewer", &config.review.reviewers);
    if let Some(choice) = config
        .review
        .brief_writer
        .as_ref()
        .and_then(|writer| writer.choice())
    {
        push("brief_writer", std::slice::from_ref(&choice));
    }
    roles
}

/// Enabled profiles with the model lists and live reports the planner reads.
fn reserve_profiles(
    config: &mj_core::config::Config,
    advertised_models: &BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>>,
    advertised_efforts: &BTreeMap<String, BTreeMap<String, Vec<String>>>,
    reports: &[(String, String, ProfileQuota)],
) -> Vec<crate::weekly_reserve::ReserveProfileInput> {
    let report_by_profile: BTreeMap<&str, &ProfileQuota> = reports
        .iter()
        .map(|(profile_id, _, report)| (profile_id.as_str(), report))
        .collect();
    config
        .profiles
        .iter()
        .filter(|(_, profile)| profile.enabled)
        .map(|(profile_id, profile)| {
            // Discovery is authoritative once it exists; before that the
            // profile's configured allow-list stands in. Both honor the
            // profile's own offer restrictions (Antigravity's third-party
            // toggle and model scope exclusions). Preserve the advertised
            // choice so aliases resolve through the shared model catalog.
            let offer = profile.model_offer();
            let mut models: Vec<mj_core::acp::SessionConfigChoice> =
                match advertised_models.get(profile_id) {
                    Some(choices) => choices
                        .iter()
                        .filter(|choice| offer.allows(&choice.value))
                        .cloned()
                        .collect(),
                    None => profile
                        .models
                        .iter()
                        .filter(|model| offer.allows(model))
                        .map(|model| mj_core::acp::SessionConfigChoice {
                            value: model.clone(),
                            name: model.clone(),
                            description: None,
                        })
                        .collect(),
                };
            models.sort_by(|a, b| {
                (a.value.as_str(), a.name.as_str()).cmp(&(b.value.as_str(), b.name.as_str()))
            });
            models.dedup_by(|a, b| a.value == b.value && a.name == b.name);
            crate::weekly_reserve::ReserveProfileInput {
                profile_id: profile_id.clone(),
                harness: profile.kind,
                may_consume_credits: profile.load_balancing_may_consume_credits,
                models,
                model_efforts: advertised_efforts
                    .get(profile_id)
                    .cloned()
                    .unwrap_or_default(),
                report: report_by_profile
                    .get(profile_id.as_str())
                    .map(|r| (*r).clone()),
            }
        })
        .collect()
}

/// One [`EmpiricalBudgetInput`] per physical pool: the account's measured
/// 7-day consumption (deduplicated across the profiles sharing the login) and
/// the API-USD of the turns booked while those probes were measuring it.
fn empirical_budget_inputs(
    resolution: &crate::weekly_reserve::PhysicalPoolResolution,
    histories: &BTreeMap<String, Vec<ProfileQuota>>,
    demand_buckets: &[HourlyRoleDemandBucket],
    now: i64,
) -> Vec<crate::weekly_reserve::EmpiricalBudgetInput> {
    use crate::weekly_reserve::{EmpiricalBudgetInput, provider_name_for_harness};
    let span = [(now.saturating_sub(7 * 24 * 3600), now)];
    resolution
        .pools
        .iter()
        .filter_map(|pool| {
            let provider_name = provider_name_for_harness(pool.harness)?;
            // Members of one physical account report the same allowance, so
            // the best-covered member measures it once instead of double
            // counting. That member's measured intervals also decide which
            // hours of demand priced against it: a late-starting profile's
            // earlier turns were never observed by its probes.
            let (consumed_pct, _covered, intervals) = pool
                .member_profiles
                .iter()
                .filter_map(|profile_id| {
                    let history = histories.get(profile_id)?;
                    weekly_consumption_with_intervals(
                        history,
                        pool.identity.model_scope.as_deref(),
                        &span,
                    )
                })
                .max_by(|left, right| {
                    left.1
                        .cmp(&right.1)
                        .then_with(|| left.0.total_cmp(&right.0))
                })?;
            // Attribute each turn to at most the one scoped pool its model
            // belongs to. Summing by profile alone would count one
            // Antigravity profile's USD on every scoped pool. Partial hours at
            // a measured edge count pro rata, and turn ratios stay fractional
            // until the pool is summed so a partial hour never rounds to zero.
            let (mut priced_usd, mut priced_turns, mut unpriced_turns) = (0.0, 0.0f64, 0.0f64);
            for bucket in demand_buckets {
                let Some(profile_id) = bucket.profile_id.as_deref() else {
                    continue;
                };
                if !pool
                    .member_profiles
                    .iter()
                    .any(|member| member == profile_id)
                {
                    continue;
                }
                if let Some(scope) = pool.identity.model_scope.as_deref()
                    && !bucket
                        .model
                        .as_deref()
                        .is_some_and(|model| mj_core::config::model_matches_scope(model, scope))
                {
                    continue;
                }
                let hour_start = bucket.hour_start_ms.div_euclid(1000);
                let overlap = measured_overlap_seconds(
                    &intervals,
                    hour_start,
                    hour_start.saturating_add(3600),
                );
                if overlap == 0 {
                    continue;
                }
                let fraction = overlap as f64 / 3600.0;
                priced_usd += bucket.priced_usd * fraction;
                priced_turns += bucket.priced_turns as f64 * fraction;
                unpriced_turns += bucket.unpriced_turns as f64 * fraction;
            }
            Some(EmpiricalBudgetInput {
                provider_name: provider_name.to_owned(),
                monthly_price_usd: pool.monthly_price_usd,
                consumed_pct,
                priced_usd,
                priced_turns: priced_turns.round() as u64,
                unpriced_turns: unpriced_turns.round() as u64,
            })
        })
        .collect()
}

/// A category fallback for turns the catalog cannot price: the mean of the
/// observed category means, else the primary default.
fn fallback_mean_turn_usd(snapshot: &QuotaTelemetrySnapshot) -> f64 {
    let mut sum = 0.0;
    let mut count = 0usize;
    for stats in snapshot.category_stats.values() {
        if stats.mean_api_usd.is_finite() && stats.mean_api_usd > 0.0 {
            sum += stats.mean_api_usd;
            count += 1;
        }
    }
    if count > 0 {
        sum / count as f64
    } else {
        default_category_burn_stats("primary").mean_api_usd
    }
}

/// Solve the cross-role reserve plan from the histories and demand buckets the
/// caller already loaded. Purely functional and entirely off the write lock.
fn compute_cross_role_reserve_plan(
    reserve_reports: &[(String, String, ProfileQuota)],
    histories: &BTreeMap<String, Vec<ProfileQuota>>,
    demand_buckets: &[HourlyRoleDemandBucket],
    request: ReserveRefreshInputs<'_>,
    snapshot: &QuotaTelemetrySnapshot,
    now: i64,
) -> crate::weekly_reserve::CrossRoleReservePlan {
    use crate::weekly_reserve::{
        build_cross_role_reserve_plan, calibrate_empirical_weekly_budgets, resolve_physical_pools,
    };
    let profiles = reserve_profiles(
        request.config,
        request.advertised_models,
        request.advertised_efforts,
        reserve_reports,
    );
    let resolution = resolve_physical_pools(&profiles, now);
    let empirical_inputs = empirical_budget_inputs(&resolution, histories, demand_buckets, now);
    let empirical_budgets = calibrate_empirical_weekly_budgets(&empirical_inputs)
        .into_iter()
        .map(|(key, calibration)| (key, calibration.empirical_weekly_budget_usd))
        .collect();
    let censored_hours = check_censored_hours(&resolution, histories, now);
    let roles = reserve_roles(request.config);
    build_cross_role_reserve_plan(
        &roles,
        &profiles,
        request.power_ranking,
        demand_buckets,
        &censored_hours,
        &empirical_budgets,
        request.pinned_sessions,
        fallback_mean_turn_usd(snapshot),
        now,
    )
}

/// Rebuild the stamped projections from already-loaded histories, attaching the
/// plan's per-pool weekly reserve when a pool has one.
fn build_stamped_projections(
    snapshot: &QuotaTelemetrySnapshot,
    reports: &[(String, String, ProfileQuota)],
    histories: &BTreeMap<String, Vec<ProfileQuota>>,
    now: i64,
    reserves: Option<&crate::weekly_reserve::CrossRoleReservePlan>,
) -> Vec<StampedQuotaProjection> {
    let no_history = Vec::new();
    let mut projections = Vec::new();
    for (profile_id, identity, report) in reports {
        let history = histories.get(profile_id).unwrap_or(&no_history);
        let primary_weekly = report.primary_weekly_window();
        for window in &report.windows {
            let Some(remaining_f64) =
                window_used_pct(window).map(|used| (100.0 - used).clamp(0.0, 100.0))
            else {
                continue;
            };
            let remaining_percent = remaining_f64.round() as u8;
            let kind = WindowKind::from_window(window);
            let observed_at = i64::try_from(report.refreshed_at_epoch_seconds)
                .unwrap_or(now)
                .min(now);
            let max_reading_age = match kind {
                WindowKind::Short5h => HISTORY_LOOKBACK_SECONDS as i64,
                WindowKind::Long => 6 * 3600,
            };
            let stale_reading = now.saturating_sub(observed_at) > max_reading_age;
            let observed = if stale_reading {
                None
            } else {
                match kind {
                    WindowKind::Short5h => snapshot
                        .window_telemetry(
                            profile_id,
                            Some(identity),
                            kind,
                            window.model_scope.as_deref(),
                        )
                        .filter(|w| w.has_trailing_interval)
                        .map(|w| w.trailing_60m_pct_per_hour),
                    WindowKind::Long => {
                        let rate = |seconds, min_coverage| {
                            consumption_with_coverage(
                                history,
                                &[(now.saturating_sub(seconds), now)],
                                |report| {
                                    let matching = report.windows.iter().find(|w| {
                                        WindowKind::from_window(w) == WindowKind::Long
                                            && w.model_scope == window.model_scope
                                            && w.label == window.label
                                    })?;
                                    sample_for_window(report, matching)
                                },
                            )
                            .filter(|(_, covered)| *covered >= min_coverage)
                            .map(|(value, covered)| {
                                value.basis_points as f64 / 100.0 / (covered as f64 / 3600.0)
                            })
                        };
                        match (rate(24 * 3600, 6 * 3600), rate(7 * 86400, 12 * 3600)) {
                            (Some(a), Some(b)) => Some(a.max(b)),
                            (a, b) => a.or(b),
                        }
                    }
                }
            };
            // Anchor sustainable pace and projected exhaustion to the balance
            // observation timestamp so a reused `last_good` reading never
            // drifts its predicted exhaustion forward on later ticks.
            let sustainable = (!stale_reading)
                .then_some(window.resets_at_epoch_seconds)
                .flatten()
                .filter(|reset| *reset > now && *reset > observed_at)
                .map(|reset| remaining_f64 / ((reset - observed_at) as f64 / 3600.0));
            let raw_pace = observed
                .zip(sustainable)
                .filter(|(_, s)| *s > 0.0)
                .map(|(o, s)| o / s);
            let raw_exhaustion = observed
                .filter(|o| *o > 0.0 && raw_pace.is_some_and(|p| p > 1.0))
                .map(|o| observed_at.saturating_add((remaining_f64 / o * 3600.0).round() as i64));
            let (pace, exhaustion) = if raw_exhaustion.is_some_and(|t| t <= now) {
                (None, None)
            } else {
                (raw_pace, raw_exhaustion)
            };
            let reserved_percent = if kind == WindowKind::Long && window.is_weekly_or_longer() {
                reserves
                    .and_then(|plan| {
                        let pool = plan
                            .profile_to_pool
                            .get(&(profile_id.clone(), window.model_scope.clone()))?;
                        plan.pools.get(pool)
                    })
                    .map(|allocation| allocation.total_reserved_pct.round().clamp(0.0, 100.0) as u8)
                    .filter(|percent| *percent > 0)
            } else {
                None
            };
            projections.push(StampedQuotaProjection {
                cache_identity: identity.clone(),
                refreshed_at_epoch_seconds: report.refreshed_at_epoch_seconds,
                projection: mj_core::usage::ProfileQuotaProjection {
                    profile_id: profile_id.clone(),
                    window_label: report.window_label(window),
                    is_short_window: kind == WindowKind::Short5h,
                    is_weekly_window: Some(
                        primary_weekly.is_some_and(|primary| std::ptr::eq(primary, window)),
                    ),
                    remaining_percent,
                    resets_at_epoch_seconds: window.resets_at_epoch_seconds,
                    observed_pct_per_hour: observed,
                    sustainable_pct_per_hour: sustainable,
                    pace_ratio: pace,
                    projected_exhaustion_epoch_seconds: exhaustion,
                    reserved_percent,
                },
            });
        }
    }
    projections
}

#[derive(Debug, Clone, PartialEq)]
struct StampedQuotaProjection {
    cache_identity: String,
    refreshed_at_epoch_seconds: u64,
    projection: mj_core::usage::ProfileQuotaProjection,
}

struct PendingReservation {
    profile_id: String,
    placement: RecentPlacement,
    decision: Option<crate::profile_scheduler::PlacementDecision>,
    /// Provisional Google subscription profile claimed by this in-flight draw.
    /// Concurrent draws see it immediately; abandoning the reservation without
    /// `commit` rolls back automatically to `committed_google_profile`.
    google_profile: Option<String>,
}

#[derive(Default)]
struct QuotaTelemetryStoreInner {
    projections: Vec<StampedQuotaProjection>,
    paid_spill_counters: PaidSpillCounters,
    windows: BTreeMap<WindowKey, WindowTelemetry>,
    ratio_ledgers: BTreeMap<(String, String), RatioLedger>,
    durable_placements: BTreeMap<String, Vec<RecentPlacement>>,
    category_stats: BTreeMap<String, CategoryBurnStats>,
    cell_costs: BTreeMap<CellCostKey, CellCostObservation>,
    role_demand: RoleDemandCache,
    weekly_reserves: Arc<crate::weekly_reserve::CrossRoleReservePlan>,
    committed_google_profile: Option<String>,
    next_reservation_id: u64,
    in_flight: BTreeMap<u64, PendingReservation>,
    committed_pending: BTreeMap<(String, String), (String, RecentPlacement)>,
}

impl QuotaTelemetryStoreInner {
    fn active_google_profile(&self) -> Option<String> {
        self.in_flight
            .values()
            .rev()
            .find_map(|pending| pending.google_profile.clone())
            .or_else(|| self.committed_google_profile.clone())
    }

    fn google_profile_has_known_remaining_quota(&self, profile_id: &str) -> bool {
        let acct = crate::profile_scheduler::google_account_key(profile_id, &self.weekly_reserves);
        let mut saw_long = false;
        let mut any_long_live = false;
        let mut any_short_live = false;
        for entry in &self.projections {
            if crate::profile_scheduler::google_account_key(
                &entry.projection.profile_id,
                &self.weekly_reserves,
            ) != acct
            {
                continue;
            }
            let live = f64::from(entry.projection.remaining_percent)
                > crate::profile_scheduler::RESERVE_FLOOR_PCT;
            if entry.projection.is_short_window {
                any_short_live |= live;
            } else {
                saw_long = true;
                any_long_live |= live;
            }
        }
        if saw_long {
            any_long_live
        } else {
            any_short_live
        }
    }

    fn build_snapshot(&self) -> QuotaTelemetrySnapshot {
        let mut recent_placements = self.durable_placements.clone();
        for (profile_id, placement) in self.committed_pending.values() {
            recent_placements
                .entry(profile_id.clone())
                .or_default()
                .push(placement.clone());
        }
        for pending in self.in_flight.values() {
            recent_placements
                .entry(pending.profile_id.clone())
                .or_default()
                .push(pending.placement.clone());
        }
        QuotaTelemetrySnapshot {
            projections: self
                .projections
                .iter()
                .map(|entry| entry.projection.clone())
                .collect(),
            paid_spill_counters: self.paid_spill_counters.clone(),
            windows: self.windows.clone(),
            recent_placements,
            category_stats: self.category_stats.clone(),
            cell_costs: self.cell_costs.clone(),
            weekly_reserves: self.weekly_reserves.clone(),
            active_google_profile: self.active_google_profile(),
        }
    }
}

/// RAII handle for a tentative in-flight placement reservation created
/// atomically during `QuotaTelemetryStore::draw_and_reserve`.
///
/// Dropping without calling [`Self::commit`] releases the reservation
/// immediately so failed spawns/switches never leak reserved burn.
pub struct PlacementReservation {
    store: QuotaTelemetryStore,
    reservation_id: u64,
    committed: std::sync::atomic::AtomicBool,
}

impl std::fmt::Debug for PlacementReservation {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("PlacementReservation")
            .field("reservation_id", &self.reservation_id)
            .field(
                "committed",
                &self.committed.load(std::sync::atomic::Ordering::Relaxed),
            )
            .finish()
    }
}

impl PlacementReservation {
    /// Promote this tentative reservation to a committed placement. Passing
    /// `Some(session_id)` enables exact deduplication on `refresh_from_store`.
    pub fn commit(&self, session_id: Option<String>) {
        if self
            .committed
            .swap(true, std::sync::atomic::Ordering::AcqRel)
        {
            return;
        }
        let mut guard = self
            .store
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        if let Some(pending) = guard.in_flight.remove(&self.reservation_id) {
            guard.paid_spill_counters.total_draws += 1;
            if let Some(decision) = pending.decision {
                use crate::profile_scheduler::PlacementDecisionReason;
                match decision.reason {
                    PlacementDecisionReason::PaidSpill {
                        sub_5h_unsafe,
                        sub_weekly_unsafe,
                        sub_cross_role_reserved,
                        sub_exhausted_or_absent,
                    } => {
                        guard.paid_spill_counters.paid_spill_5h_unsafe +=
                            u64::from(sub_5h_unsafe > 0);
                        guard.paid_spill_counters.paid_spill_weekly_unsafe +=
                            u64::from(sub_weekly_unsafe > 0);
                        guard.paid_spill_counters.sub_cross_role_reserved +=
                            u64::from(sub_cross_role_reserved > 0);
                        guard.paid_spill_counters.paid_spill_exhausted_or_absent += u64::from(
                            sub_exhausted_or_absent > 0
                                || (sub_5h_unsafe == 0
                                    && sub_weekly_unsafe == 0
                                    && sub_cross_role_reserved == 0),
                        );
                    }
                    PlacementDecisionReason::UnsafeSubscriptionFallback => {
                        guard.paid_spill_counters.unsafe_sub_fallback += 1;
                        *guard
                            .paid_spill_counters
                            .unsafe_sub_fallback_by_category
                            .entry(pending.placement.category.clone())
                            .or_default() += 1;
                    }
                    PlacementDecisionReason::SafeSubscription
                    | PlacementDecisionReason::UnknownQuota => {}
                }
            }
            if let Some(google_profile) = pending.google_profile {
                guard.committed_google_profile = Some(google_profile);
            }
            let key = (
                session_id.unwrap_or_else(|| format!("__unkeyed-{}", self.reservation_id)),
                pending.profile_id.clone(),
            );
            guard
                .committed_pending
                .insert(key, (pending.profile_id, pending.placement));
        }
    }
}

impl Drop for PlacementReservation {
    fn drop(&mut self) {
        if !self.committed.load(std::sync::atomic::Ordering::Acquire) {
            let mut guard = self
                .store
                .inner
                .write()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            guard.in_flight.remove(&self.reservation_id);
        }
    }
}

/// Shared, cheaply cloneable handle to the daemon's current
/// `QuotaTelemetrySnapshot`.
#[derive(Clone, Default)]
pub struct QuotaTelemetryStore {
    inner: Arc<RwLock<QuotaTelemetryStoreInner>>,
}

impl QuotaTelemetryStore {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn snapshot(&self) -> QuotaTelemetrySnapshot {
        self.inner
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .build_snapshot()
    }

    /// The current weekly cross-role reserve solver failure, when protection
    /// is inactive. A cheap read for the quota status feed.
    pub fn reserve_solver_error(&self) -> Option<String> {
        let guard = self
            .inner
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        match &guard.weekly_reserves.status {
            crate::weekly_reserve::ReserveSolveStatus::Failed { reason } => Some(reason.clone()),
            crate::weekly_reserve::ReserveSolveStatus::SkippedNoProtectedDemand
            | crate::weekly_reserve::ReserveSolveStatus::Solved { .. } => None,
        }
    }

    /// Return only projections whose `(cache_identity, refreshed_at_epoch_seconds)`
    /// matches the caller's currently published balance reading for that profile.
    pub fn projections_matching(
        &self,
        stamps: &BTreeMap<String, (String, u64)>,
    ) -> Vec<mj_core::usage::ProfileQuotaProjection> {
        self.inner
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .projections
            .iter()
            .filter(|entry| {
                stamps.get(&entry.projection.profile_id).is_some_and(
                    |(cache_identity, refreshed_at)| {
                        *cache_identity == entry.cache_identity
                            && *refreshed_at == entry.refreshed_at_epoch_seconds
                    },
                )
            })
            .map(|entry| entry.projection.clone())
            .collect()
    }

    /// Atomically snapshot telemetry, draw/order `candidates`, and reserve
    /// `candidates[0]` in-flight under a single short synchronous lock.
    pub fn draw_and_reserve<T: AsRef<crate::profile_scheduler::ScheduledCandidate>>(
        &self,
        candidates: &mut Vec<T>,
        placement: crate::profile_scheduler::Placement,
        category: Option<&str>,
        ranking_anchor: Option<&str>,
        power_ranking: &crate::power_ranking::PowerRankingSnapshot,
        now_seconds: i64,
    ) -> anyhow::Result<Option<PlacementReservation>> {
        self.draw_and_reserve_inner(
            candidates,
            placement,
            category,
            ranking_anchor,
            power_ranking,
            now_seconds,
            None,
        )
    }

    /// Draw and reserve for a known session, so a pinned session's own
    /// synthetic reserve group applies to its quota Move.
    #[allow(clippy::too_many_arguments)]
    pub fn draw_and_reserve_for_session<T: AsRef<crate::profile_scheduler::ScheduledCandidate>>(
        &self,
        candidates: &mut Vec<T>,
        placement: crate::profile_scheduler::Placement,
        category: Option<&str>,
        ranking_anchor: Option<&str>,
        power_ranking: &crate::power_ranking::PowerRankingSnapshot,
        now_seconds: i64,
        session_id: &str,
    ) -> anyhow::Result<Option<PlacementReservation>> {
        self.draw_and_reserve_inner(
            candidates,
            placement,
            category,
            ranking_anchor,
            power_ranking,
            now_seconds,
            Some(session_id),
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn draw_and_reserve_inner<T: AsRef<crate::profile_scheduler::ScheduledCandidate>>(
        &self,
        candidates: &mut Vec<T>,
        placement: crate::profile_scheduler::Placement,
        category: Option<&str>,
        ranking_anchor: Option<&str>,
        power_ranking: &crate::power_ranking::PowerRankingSnapshot,
        now_seconds: i64,
        session_id: Option<&str>,
    ) -> anyhow::Result<Option<PlacementReservation>> {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let current_active_google = guard.active_google_profile();
        let input_had_active_google = current_active_google.as_deref().is_some_and(|active| {
            let active_acct =
                crate::profile_scheduler::google_account_key(active, &guard.weekly_reserves);
            candidates.iter().any(|cand| {
                cand.as_ref().harness == mj_core::config::HarnessKind::Antigravity
                    && crate::profile_scheduler::google_account_key(
                        &cand.as_ref().profile_id,
                        &guard.weekly_reserves,
                    ) == active_acct
            })
        });
        let snapshot = guard.build_snapshot();
        let ctx = crate::profile_scheduler::SchedulingContext {
            placement,
            category,
            ranking_anchor,
            telemetry: &snapshot,
            power_ranking,
            now_seconds,
            session_id,
        };
        let decision =
            crate::profile_scheduler::draw_scheduled_candidates_with_decision(candidates, &ctx)?;
        let cat_key = category.unwrap_or("primary");
        if let Some(decision) = &decision {
            use crate::profile_scheduler::PlacementDecisionReason;
            match &decision.reason {
                PlacementDecisionReason::PaidSpill { .. }
                | PlacementDecisionReason::UnsafeSubscriptionFallback => {
                    tracing::info!(
                        category = cat_key,
                        chosen_profile = %decision.chosen_profile,
                        chosen_tier = decision.chosen_tier,
                        reason = ?decision.reason,
                        estimated_cost_usd = ?decision.estimated_cost_usd,
                        binding_profile = ?decision.binding_profile,
                        binding_window = ?decision.binding_window,
                        binding_remaining_pct = ?decision.binding_remaining_pct,
                        "quota placement decision"
                    );
                }
                _ => {
                    tracing::debug!(
                        category = cat_key,
                        chosen_profile = %decision.chosen_profile,
                        chosen_tier = decision.chosen_tier,
                        reason = ?decision.reason,
                        estimated_cost_usd = ?decision.estimated_cost_usd,
                        binding_profile = ?decision.binding_profile,
                        binding_window = ?decision.binding_window,
                        binding_remaining_pct = ?decision.binding_remaining_pct,
                        "quota placement decision"
                    );
                }
            }
        } else {
            guard.paid_spill_counters.total_draws += 1;
            guard.paid_spill_counters.empty_draws += 1;
            *guard
                .paid_spill_counters
                .empty_draws_by_category
                .entry(cat_key.to_owned())
                .or_default() += 1;
            tracing::info!(
                category = cat_key,
                "quota placement decision: no eligible candidate"
            );
        }
        let Some(first) = candidates.first() else {
            return Ok(None);
        };
        // Tentatively bind the chosen Google subscription to this in-flight
        // reservation so concurrent draws share it and an abandoned reservation
        // rolls back on drop. When another Google account is already latched
        // and was merely absent from this request's candidate subset while
        // still holding known remaining quota, keep the existing latch instead
        // of oscillating across disjoint subsets.
        let google_profile = if first.as_ref().harness == mj_core::config::HarnessKind::Antigravity
            && decision.as_ref().is_none_or(|d| d.chosen_tier != 2)
        {
            let chosen_id = first.as_ref().profile_id.as_str();
            let preserve_existing = current_active_google.as_deref().is_some_and(|active| {
                let active_acct =
                    crate::profile_scheduler::google_account_key(active, &guard.weekly_reserves);
                let chosen_acct =
                    crate::profile_scheduler::google_account_key(chosen_id, &guard.weekly_reserves);
                active_acct != chosen_acct
                    && !input_had_active_google
                    && guard.google_profile_has_known_remaining_quota(active)
            });
            (!preserve_existing).then(|| chosen_id.to_owned())
        } else {
            None
        };
        let reservation_id = guard.next_reservation_id;
        guard.next_reservation_id = guard.next_reservation_id.saturating_add(1);
        guard.in_flight.insert(
            reservation_id,
            PendingReservation {
                profile_id: first.as_ref().profile_id.clone(),
                placement: RecentPlacement {
                    category: cat_key.to_owned(),
                    model: Some(first.as_ref().model.clone()),
                    effort: first.as_ref().effort.clone(),
                    created_at_epoch_seconds: now_seconds,
                },
                decision,
                google_profile,
            },
        );
        Ok(Some(PlacementReservation {
            store: self.clone(),
            reservation_id,
            committed: std::sync::atomic::AtomicBool::new(false),
        }))
    }

    pub fn replace_windows(&self, windows: BTreeMap<WindowKey, WindowTelemetry>) {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.windows = windows;
    }

    pub fn replace_recent_placements(&self, placements: BTreeMap<String, Vec<RecentPlacement>>) {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.durable_placements = placements;
    }

    pub fn record_placement(
        &self,
        profile_id: &str,
        category: &str,
        created_at_epoch_seconds: i64,
    ) {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let id = guard.next_reservation_id;
        guard.next_reservation_id = guard.next_reservation_id.saturating_add(1);
        guard.committed_pending.insert(
            (format!("__recorded-{id}"), format!("__recorded-{id}")),
            (
                profile_id.to_owned(),
                RecentPlacement {
                    category: category.to_owned(),
                    model: None,
                    effort: None,
                    created_at_epoch_seconds,
                },
            ),
        );
    }

    pub fn record_committed_placement(
        &self,
        session_id: &str,
        profile_id: &str,
        category: &str,
        created_at_epoch_seconds: i64,
    ) {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.committed_pending.insert(
            (session_id.to_owned(), profile_id.to_owned()),
            (
                profile_id.to_owned(),
                RecentPlacement {
                    category: category.to_owned(),
                    model: None,
                    effort: None,
                    created_at_epoch_seconds,
                },
            ),
        );
    }

    pub fn replace_cell_costs(&self, cell_costs: BTreeMap<CellCostKey, CellCostObservation>) {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.cell_costs = cell_costs;
    }

    pub fn replace_category_stats(&self, stats: BTreeMap<String, CategoryBurnStats>) {
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.category_stats = stats;
    }

    /// Recompute `windows` and `durable_placements` from SQLite for the given
    /// `(profile_id, cache_identity)` pairs. Safe to call on the 10-minute
    /// quota poller background task (never on the spawn hot path).
    ///
    /// Deduplicates `committed_pending` by `(session_id, profile_id)` against the loaded
    /// SQLite rows so a placement committed concurrently with a refresh is
    /// never double-counted.
    pub fn refresh_projections(
        &self,
        reports: &[(String, String, ProfileQuota)],
        now: i64,
    ) -> anyhow::Result<()> {
        self.refresh_projections_with_loader(
            reports,
            now,
            crate::database::load_quota_history_since,
        )
    }

    pub fn refresh_projections_with_loader(
        &self,
        reports: &[(String, String, ProfileQuota)],
        now: i64,
        mut load_history: impl FnMut(&str, &str, u64) -> anyhow::Result<Vec<ProfileQuota>>,
    ) -> anyhow::Result<()> {
        let snapshot = self.snapshot();
        let histories = load_report_histories(reports, &[], now, &mut load_history)?;
        let projections = build_stamped_projections(&snapshot, reports, &histories, now, None);
        self.inner
            .write()
            .unwrap_or_else(|e| e.into_inner())
            .projections = projections;
        Ok(())
    }

    /// Refresh quota projections and the cross-role weekly reserve plan from
    /// one 7-day `quota_history` load per profile. The SQLite reads, empirical
    /// calibration, censored-hour detection, and LP solve all run before the
    /// write lock; only the final pointer swap of both results takes it.
    ///
    /// `reports` drives the published projections (the same input
    /// [`Self::refresh_projections`] takes). `request.reserve_reports` drives
    /// pool/reserve planning and may include schedulable `last_good` readings
    /// and API-billed profiles with empty windows.
    pub fn refresh_projections_and_reserves(
        &self,
        reports: &[(String, String, ProfileQuota)],
        now: i64,
        request: ReserveRefreshInputs<'_>,
    ) -> anyhow::Result<()> {
        self.refresh_projections_and_reserves_with_loaders(
            reports,
            now,
            request,
            crate::database::load_quota_history_since,
            load_hourly_role_demand_buckets,
        )
    }

    fn refresh_projections_and_reserves_with_loaders(
        &self,
        reports: &[(String, String, ProfileQuota)],
        now: i64,
        request: ReserveRefreshInputs<'_>,
        mut load_history: impl FnMut(&str, &str, u64) -> anyhow::Result<Vec<ProfileQuota>>,
        mut load_demand: impl FnMut(
            i64,
            i64,
            &ModelCatalogs,
        ) -> anyhow::Result<Vec<HourlyRoleDemandBucket>>,
    ) -> anyhow::Result<()> {
        let previous = self
            .inner
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .weekly_reserves
            .clone();
        let snapshot = self.snapshot();
        let histories =
            load_report_histories(reports, request.reserve_reports, now, &mut load_history)?;

        // Hourly role demand: an incremental 2-hour tail reload after the
        // first full 168-hour load. A failed read keeps the cached buckets.
        let catalogs = ModelCatalogs(request.advertised_models.clone());
        if let Err(error) =
            self.refresh_role_demand_buckets_with_loader(&catalogs, now, &mut load_demand)
        {
            tracing::warn!(
                %error,
                "role demand refresh failed; keeping the cached hourly buckets"
            );
        }
        let demand_buckets: Vec<HourlyRoleDemandBucket> = self
            .role_demand_cache()
            .hours
            .values()
            .flatten()
            .cloned()
            .collect();

        let plan = compute_cross_role_reserve_plan(
            request.reserve_reports,
            &histories,
            &demand_buckets,
            request,
            &snapshot,
            now,
        );
        let projections =
            build_stamped_projections(&snapshot, reports, &histories, now, Some(&plan));

        if let crate::weekly_reserve::ReserveSolveStatus::Failed { reason } = &plan.status {
            tracing::warn!(
                reason,
                "weekly cross-role reserve solver failed; no weekly reserve is enforced (fail-open)"
            );
        }
        // The union of both plans: a reserve that drops to zero or disappears
        // entirely is a change worth logging too.
        let max_delta = plan
            .pools
            .keys()
            .chain(previous.pools.keys())
            .map(|pool| {
                let before = previous
                    .pools
                    .get(pool)
                    .map_or(0.0, |allocation| allocation.total_reserved_pct);
                let after = plan
                    .pools
                    .get(pool)
                    .map_or(0.0, |allocation| allocation.total_reserved_pct);
                (after - before).abs()
            })
            .fold(0.0f64, f64::max);
        if max_delta >= 2.0 || !plan.connected_shortfalls_usd.is_empty() {
            let reserved: Vec<_> = plan
                .pools
                .iter()
                .filter(|(_, allocation)| allocation.total_reserved_pct > 0.0)
                .map(|(pool, allocation)| {
                    (
                        pool.account_key.clone(),
                        pool.model_scope.clone(),
                        allocation.total_reserved_pct,
                    )
                })
                .collect();
            tracing::info!(
                status = ?plan.status,
                safety_factor_k = plan.safety_factor_k,
                changed_by_pct = max_delta,
                pools_with_reserve = reserved.len(),
                reserved = ?reserved,
                connected_shortfalls_usd = ?plan.connected_shortfalls_usd,
                empirical_budgets = ?plan.empirical_budgets,
                paid_spill_counters = ?snapshot.paid_spill_counters,
                "weekly cross-role reserve refreshed"
            );
        }

        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.projections = projections;
        guard.weekly_reserves = Arc::new(plan);
        Ok(())
    }

    pub fn refresh_from_store(
        &self,
        profiles: &[(String, String)],
        now_seconds: i64,
    ) -> anyhow::Result<()> {
        self.refresh_from_store_with_loaders(
            profiles,
            now_seconds,
            crate::database::load_quota_history_since,
            crate::database::load_recent_placements_since,
        )
    }

    fn refresh_from_store_with_loaders(
        &self,
        profiles: &[(String, String)],
        now_seconds: i64,
        mut load_history: impl FnMut(&str, &str, u64) -> anyhow::Result<Vec<ProfileQuota>>,
        load_placements: impl FnOnce(i64) -> anyhow::Result<Vec<crate::database::RecentPlacementRow>>,
    ) -> anyhow::Result<()> {
        let refresh_plan: BTreeMap<_, _> = {
            let guard = self
                .inner
                .read()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            profiles
                .iter()
                .map(|key| {
                    let incremental = guard.ratio_ledgers.get(key).filter(|ledger| {
                        now_seconds >= ledger.hydrated_at
                            && now_seconds.saturating_sub(ledger.hydrated_at)
                                < RATIO_REHYDRATE_INTERVAL_SECONDS
                    });
                    (key.clone(), incremental.cloned())
                })
                .collect()
        };

        let now = u64::try_from(now_seconds).unwrap_or(0);
        let since_90m = now.saturating_sub(HISTORY_LOOKBACK_SECONDS);
        let since_7d = now.saturating_sub(RATIO_LOOKBACK_SECONDS);
        let mut all_windows = BTreeMap::new();
        let mut ratio_ledgers = BTreeMap::new();
        for ((profile_id, cache_identity), incremental) in refresh_plan {
            let (ledger, history_90m) = if let Some(mut ledger) = incremental {
                let history = load_history(&cache_identity, &profile_id, since_90m)?;
                ledger.accumulate(&history);
                (ledger, history)
            } else {
                let mut history = load_history(&cache_identity, &profile_id, since_7d)?;
                let mut ledger = RatioLedger {
                    hydrated_at: now_seconds,
                    ..RatioLedger::default()
                };
                ledger.accumulate(&history);
                history.retain(|row| row.refreshed_at_epoch_seconds >= since_90m);
                (ledger, history)
            };
            let mut computed =
                compute_window_telemetry(&profile_id, &cache_identity, &history_90m, now_seconds);
            for (key, telemetry) in &mut computed {
                telemetry.five_hour_to_weekly_ratio = ledger.ratio_for_scope(&key.model_scope);
            }
            for scope in ledger.sums_by_scope.keys() {
                if let Some(ratio) = ledger.ratio_for_scope(scope) {
                    computed
                        .entry(WindowKey {
                            profile_id: profile_id.clone(),
                            cache_identity: cache_identity.clone(),
                            window_kind: WindowKind::Short5h,
                            model_scope: scope.clone(),
                        })
                        .or_insert(WindowTelemetry {
                            five_hour_to_weekly_ratio: Some(ratio),
                            ..WindowTelemetry::default()
                        });
                }
            }
            all_windows.extend(computed);
            ratio_ledgers.insert((profile_id, cache_identity), ledger);
        }
        let placements_since = now_seconds.saturating_sub(HISTORY_LOOKBACK_SECONDS as i64);
        let rows = load_placements(placements_since)?;
        self.publish_store_refresh(all_windows, rows, placements_since, Some(ratio_ledgers));
        Ok(())
    }

    pub fn apply_store_refresh(
        &self,
        all_windows: BTreeMap<WindowKey, WindowTelemetry>,
        rows: Vec<crate::database::RecentPlacementRow>,
        placements_since: i64,
    ) {
        self.publish_store_refresh(all_windows, rows, placements_since, None);
    }

    fn publish_store_refresh(
        &self,
        all_windows: BTreeMap<WindowKey, WindowTelemetry>,
        rows: Vec<crate::database::RecentPlacementRow>,
        placements_since: i64,
        ratio_ledgers: Option<BTreeMap<(String, String), RatioLedger>>,
    ) {
        let mut seen: BTreeMap<(String, String), i64> = BTreeMap::new();
        let mut durable_placements: BTreeMap<String, Vec<RecentPlacement>> = BTreeMap::new();
        for row in rows {
            seen.entry((row.session_id, row.profile_id.clone()))
                .and_modify(|timestamp| *timestamp = (*timestamp).max(row.created_at_epoch_seconds))
                .or_insert(row.created_at_epoch_seconds);
            durable_placements
                .entry(row.profile_id)
                .or_default()
                .push(RecentPlacement {
                    category: row.category,
                    model: row.model,
                    effort: row.effort,
                    created_at_epoch_seconds: row.created_at_epoch_seconds,
                });
        }
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard
            .committed_pending
            .retain(|(session_id, profile_id), (_, placement)| {
                placement.created_at_epoch_seconds >= placements_since
                    && seen
                        .get(&(session_id.clone(), profile_id.clone()))
                        .is_none_or(|row_ts| {
                            *row_ts < placement.created_at_epoch_seconds.saturating_sub(60)
                        })
            });
        guard.windows = all_windows;
        guard.durable_placements = durable_placements;
        if let Some(ratio_ledgers) = ratio_ledgers {
            guard.ratio_ledgers = ratio_ledgers;
        }
    }

    /// Lazily refresh local category burn observations from SQLite (startup +
    /// hourly background task; never on the 10-minute poll or spawn hot path).
    pub fn refresh_category_stats_from_store(&self) -> anyhow::Result<()> {
        let observed = crate::database::load_category_burn_observations(
            LOCAL_CATEGORY_SWITCHOVER_MIN_SAMPLES,
            LOCAL_CATEGORY_MAX_SAMPLES,
        )?;
        let stats = observed
            .into_iter()
            .map(|(category, obs)| {
                (
                    category,
                    CategoryBurnStats {
                        mean_api_usd: obs.mean_api_usd,
                        runway_duration_hours: obs.p90_duration_hours,
                        local_sample_count: obs.sample_count,
                    },
                )
            })
            .collect();
        let cell_costs = crate::database::load_cell_cost_observations(LOCAL_CELL_MAX_SAMPLES)?;
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        guard.category_stats = stats;
        guard.cell_costs = cell_costs;
        Ok(())
    }

    /// A snapshot of the rolling hourly role-demand cache.
    pub fn role_demand_cache(&self) -> RoleDemandCache {
        self.inner
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .role_demand
            .clone()
    }

    /// Refresh the rolling 168-hour role-demand cache from SQLite. The SQLite
    /// load runs outside the telemetry write lock; only the hour-key swap
    /// takes it. The first refresh loads `[now - 168h, now]`; later refreshes
    /// reload from the previous successful refresh's clock hour through now,
    /// replacing those hour keys and so backfilling a failed-refresh gap.
    pub fn refresh_role_demand_buckets(
        &self,
        catalogs: &ModelCatalogs,
        now_seconds: i64,
    ) -> anyhow::Result<()> {
        self.refresh_role_demand_buckets_with_loader(
            catalogs,
            now_seconds,
            load_hourly_role_demand_buckets,
        )
    }

    pub fn refresh_role_demand_buckets_with_loader(
        &self,
        catalogs: &ModelCatalogs,
        now_seconds: i64,
        mut load: impl FnMut(i64, i64, &ModelCatalogs) -> anyhow::Result<Vec<HourlyRoleDemandBucket>>,
    ) -> anyhow::Result<()> {
        let (last_refresh, last_fingerprint) = {
            let guard = self
                .inner
                .read()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            (
                guard.role_demand.last_refresh_epoch_seconds,
                guard.role_demand.last_catalog_fingerprint.clone(),
            )
        };
        let fingerprint = catalog_fingerprint(catalogs);
        let now_ms = now_seconds.saturating_mul(1000);
        let current_hour = hour_start_ms(now_ms);
        let horizon_start = current_hour.saturating_sub(168 * HOUR_MS);
        // A missing clock (first run), a clock that stepped backwards, a gap
        // reaching the 168-hour horizon, or a changed catalog cannot be
        // repaired by a tail reload; reload the whole window instead. A
        // relit alias reprices turns cached hours earlier.
        let full_load = last_fingerprint.as_ref() != Some(&fingerprint)
            || last_refresh.is_none_or(|last_ts| {
                now_seconds < last_ts
                    || hour_start_ms(last_ts.saturating_mul(1000)).saturating_sub(HOUR_MS)
                        <= horizon_start
            });
        let tail_start = last_refresh.map(|last_ts| {
            hour_start_ms(last_ts.saturating_mul(1000))
                .saturating_sub(HOUR_MS)
                .min(current_hour.saturating_sub(HOUR_MS))
        });
        let since_ms = if full_load {
            now_ms.saturating_sub(168 * HOUR_MS)
        } else {
            tail_start.unwrap_or_else(|| current_hour.saturating_sub(HOUR_MS))
        };
        let buckets = load(since_ms, now_ms, catalogs)?;
        let mut guard = self
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let cache = &mut guard.role_demand;
        if full_load {
            cache.hours.clear();
            cache.last_full_load_epoch_seconds = Some(now_seconds);
        } else {
            // Replace every reloaded hour wholesale so a retracted or
            // repriced turn never lingers beside its correction, and insert
            // the gap hours a failed refresh missed.
            let tail_start = tail_start.unwrap_or_else(|| current_hour.saturating_sub(HOUR_MS));
            cache
                .hours
                .retain(|hour, _| *hour < tail_start || *hour > current_hour);
        }
        for bucket in buckets {
            cache
                .hours
                .entry(bucket.hour_start_ms)
                .or_default()
                .push(bucket);
        }
        cache.hours.retain(|hour, _| *hour >= horizon_start);
        cache.last_refresh_epoch_seconds = Some(now_seconds);
        cache.last_catalog_fingerprint = Some(fingerprint);
        Ok(())
    }

    pub fn log_cell_cost_estimates(
        &self,
        power_ranking: &crate::power_ranking::PowerRankingSnapshot,
    ) {
        let (cell_costs, category_stats) = {
            let guard = self
                .inner
                .read()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            (guard.cell_costs.clone(), guard.category_stats.clone())
        };
        let mut categories = BTreeMap::<_, Vec<_>>::new();
        for (key, obs) in &cell_costs {
            if obs.sample_count == 0 {
                continue;
            }
            // Stored cells have no harness. Find a benchmark through the normal
            // lookup, including its fallback to untagged rows.
            let bench = mj_core::config::HarnessKind::ALL
                .into_iter()
                .find_map(|harness| {
                    power_ranking
                        .lookup(&key.model, key.effort.as_deref(), harness)
                        .as_ref()
                        .and_then(benchmark_task_usd)
                });
            categories
                .entry(key.category.as_str())
                .or_default()
                .push((key, obs, bench));
        }
        for (category, cells) in categories {
            let default_usd = category_stats.get(category).map_or_else(
                || default_category_burn_stats(category).mean_api_usd,
                |stats| stats.mean_api_usd,
            );
            let prior_scale = calibrated_prior_scale(
                default_usd,
                cells
                    .iter()
                    .filter_map(|(_, obs, bench)| bench.map(|b| (b, Some(*obs)))),
            );
            for (key, obs, bench) in cells {
                let prior_usd = cell_prior_usd(bench, prior_scale, default_usd);
                tracing::debug!(
                    category,
                    model = %key.model,
                    effort = ?key.effort,
                    n = obs.sample_count,
                    observed_mean_usd = obs.total_api_usd / obs.sample_count as f64,
                    prior_usd,
                    estimate_usd = shrink_cell_cost_usd(Some(obs), prior_usd),
                    "local empirical cell cost"
                );
            }
        }
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn cell_cost_observation_matches_unknown_effort_and_aggregates_none_effort() {
        let mut snapshot = QuotaTelemetrySnapshot::default();
        for (effort, total_api_usd, sample_count) in [
            (None, 2.0, 1),
            (Some("high"), 6.0, 3),
            (Some("low"), 10.0, 5),
        ] {
            snapshot.cell_costs.insert(
                CellCostKey {
                    category: "orchestrator".into(),
                    model: "grok-4.7".into(),
                    effort: effort.map(str::to_owned),
                },
                CellCostObservation {
                    total_api_usd,
                    sample_count,
                },
            );
        }
        assert_eq!(
            snapshot.cell_cost_observation(" Supervisor ", " x-ai/grok-4.7 ", Some(" HIGH ")),
            Some(CellCostObservation {
                total_api_usd: 8.0,
                sample_count: 4
            }),
        );
        assert_eq!(
            snapshot.cell_cost_observation("orchestrator", "grok-4.7", None),
            Some(CellCostObservation {
                total_api_usd: 18.0,
                sample_count: 9
            }),
        );
    }

    use super::*;
    use mj_core::config::HarnessKind;

    fn sample_report(
        profile_id: &str,
        ts: u64,
        remaining_5h: Option<(u8, Option<i64>)>,
        remaining_week: Option<(u8, Option<i64>)>,
    ) -> ProfileQuota {
        let mut windows = Vec::new();
        if let Some((rem, reset)) = remaining_5h {
            windows.push(QuotaWindow {
                label: "5-hour".into(),
                remaining_percent: Some(rem),
                duration_seconds: Some(5 * 3600),
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: reset,
            });
        }
        if let Some((rem, reset)) = remaining_week {
            windows.push(QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(rem),
                duration_seconds: Some(7 * 86_400),
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: reset,
            });
        }
        ProfileQuota {
            account_identity_hash: None,

            profile_id: profile_id.into(),
            harness: HarnessKind::Claude,
            monthly_price_usd: Some(200),
            paid_credits: None,
            banked_resets: None,
            windows,
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: ts,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        }
    }

    #[test]
    fn weekly_projection_requires_measured_coverage_and_uses_seven_day_rate() {
        const NOW: i64 = 1_000_000;
        let row = |time: i64, remaining: u8| {
            sample_report("p", time as u64, None, Some((remaining, Some(NOW + 86400))))
        };
        let current = row(NOW, 20);
        let store = QuotaTelemetryStore::new();
        let reports = vec![("p".to_string(), "id".to_string(), current)];
        // Two readings over one hour cannot establish either weekly rate.
        let sparse = vec![row(NOW - 3600, 30), row(NOW, 20)];
        store
            .refresh_projections_with_loader(&reports, NOW, |_, _, _| Ok(sparse.clone()))
            .unwrap();
        assert_eq!(store.snapshot().projections[0].observed_pct_per_hour, None);
        // A high final-hour rate must not be extrapolated across the week.
        let covered = vec![row(NOW - 24 * 3600, 44), row(NOW - 3600, 30), row(NOW, 20)];
        store
            .refresh_projections_with_loader(&reports, NOW, |_, _, _| Ok(covered.clone()))
            .unwrap();
        let projection = &store.snapshot().projections[0];
        assert!(!projection.is_short_window);
        assert_eq!(projection.is_weekly_window, Some(true));
        assert!((projection.observed_pct_per_hour.unwrap() - 1.0).abs() < 1e-9);
        assert!((projection.pace_ratio.unwrap() - 1.2).abs() < 1e-9);

        // A scoped window must use its own rate, not the shared week's rate.
        let scoped_row = |at, shared, scoped| {
            let mut report = row(at, shared);
            let mut window = report.windows[0].clone();
            window.label = "Week (scoped)".into();
            window.model_scope = Some("opus".into());
            window.remaining_percent = Some(scoped);
            report.windows.push(window);
            report
        };
        let history = vec![scoped_row(NOW - 24 * 3600, 44, 80), scoped_row(NOW, 20, 68)];
        let reports = vec![("p".to_owned(), "id".to_owned(), history[1].clone())];
        store
            .refresh_projections_with_loader(&reports, NOW, |_, _, _| Ok(history.clone()))
            .unwrap();
        let both = sample_report(
            "p",
            NOW as u64,
            Some((70, Some(NOW + 3600))),
            Some((50, Some(NOW + 86400))),
        );
        store
            .refresh_projections_with_loader(&[("p".into(), "id".into(), both)], NOW, |_, _, _| {
                Ok(Vec::new())
            })
            .unwrap();
        let kinds: Vec<_> = store
            .snapshot()
            .projections
            .iter()
            .map(|p| p.is_short_window)
            .collect();
        assert_eq!(kinds, vec![true, false]);
        assert_eq!(
            store
                .snapshot()
                .projections
                .iter()
                .map(|p| p.is_weekly_window)
                .collect::<Vec<_>>(),
            vec![Some(false), Some(true)]
        );
        let mut daily = sample_report("p", NOW as u64, None, Some((50, None)));
        daily.windows[0].duration_seconds = Some(86_400);
        daily.windows[0].label = "Daily".into();
        store
            .refresh_projections_with_loader(&[("p".into(), "id".into(), daily)], NOW, |_, _, _| {
                Ok(Vec::new())
            })
            .unwrap();
        assert_eq!(
            store.snapshot().projections[0].is_weekly_window,
            Some(false)
        );
        store
            .refresh_projections_with_loader(&reports, NOW, |_, _, _| Ok(history.clone()))
            .unwrap();
        let projections = store.snapshot().projections;
        assert_eq!(projections[1].is_weekly_window, Some(false));
        assert!((projections[0].observed_pct_per_hour.unwrap() - 1.0).abs() < 1e-9);
        assert!((projections[1].observed_pct_per_hour.unwrap() - 0.5).abs() < 1e-9);
    }

    #[test]
    fn stale_last_good_anchors_exhaustion_and_stamp_matching_drops_mismatched_readings() {
        const OBSERVED_AT: i64 = 1_000_000;
        let reset = OBSERVED_AT + 10 * 3600;
        let row = |time: i64, remaining: u8| {
            sample_report("p", time as u64, None, Some((remaining, Some(reset))))
        };
        // 10% left at OBSERVED_AT with 5%/hr over the prior 10h -> exhausts at OBSERVED_AT + 2h.
        let history = vec![row(OBSERVED_AT - 10 * 3600, 60), row(OBSERVED_AT, 10)];
        let stale_report = vec![("p".to_string(), "acct-a".to_string(), history[1].clone())];
        let store = QuotaTelemetryStore::new();

        // 30m later, exhaustion stays anchored to OBSERVED_AT + 2h (never pushed to now + 2h).
        let thirty_min_later = OBSERVED_AT + 1800;
        store
            .refresh_projections_with_loader(&stale_report, thirty_min_later, |_, _, _| {
                Ok(history.clone())
            })
            .unwrap();
        let proj = &store.snapshot().projections[0];
        assert_eq!(
            proj.projected_exhaustion_epoch_seconds,
            Some(OBSERVED_AT + 2 * 3600)
        );
        // Only the exact (cache_identity, refreshed_at) stamp matches.
        assert_eq!(
            store
                .projections_matching(&BTreeMap::from([(
                    "p".into(),
                    ("acct-a".into(), OBSERVED_AT as u64)
                )]))
                .len(),
            1
        );
        assert!(
            store
                .projections_matching(&BTreeMap::from([(
                    "p".into(),
                    ("acct-a".into(), (OBSERVED_AT + 600) as u64)
                )]))
                .is_empty()
        );
        assert!(
            store
                .projections_matching(&BTreeMap::from([(
                    "p".into(),
                    ("acct-b".into(), OBSERVED_AT as u64)
                )]))
                .is_empty()
        );

        // 3h later (past OBSERVED_AT + 2h), the stale forecast is suppressed rather than drifted.
        let three_hours_later = OBSERVED_AT + 3 * 3600;
        store
            .refresh_projections_with_loader(&stale_report, three_hours_later, |_, _, _| {
                Ok(history.clone())
            })
            .unwrap();
        let stale_proj = &store.snapshot().projections[0];
        assert_eq!(stale_proj.projected_exhaustion_epoch_seconds, None);
        assert_eq!(stale_proj.pace_ratio, None);

        // Count-based headroom below 0.5% (rounds to 0% for display) must keep
        // fractional headroom in forecast math instead of dropping the warning.
        let count_row = |time: i64, used: i64| {
            let mut r = sample_report("p", time as u64, None, Some((0, Some(reset))));
            r.windows[0].remaining_percent = None;
            r.windows[0].used = Some(used);
            r.windows[0].limit = Some(1000);
            r
        };
        let count_history = vec![
            count_row(OBSERVED_AT - 10 * 3600, 900),
            count_row(OBSERVED_AT, 998),
        ];
        store
            .refresh_projections_with_loader(
                &[("p".into(), "acct-a".into(), count_history[1].clone())],
                OBSERVED_AT,
                |_, _, _| Ok(count_history.clone()),
            )
            .unwrap();
        let frac = &store.snapshot().projections[0];
        assert_eq!(frac.remaining_percent, 0);
        assert!(frac.sustainable_pct_per_hour.unwrap() > 0.0);
        assert!(frac.pace_ratio.unwrap() > 1.0);
        assert!(frac.projected_exhaustion_epoch_seconds.is_some());

        // Antigravity forecasts include the pool name from `ProfileQuota::window_label`.
        let mut agy = sample_report("agy", OBSERVED_AT as u64, None, Some((20, Some(reset))));
        agy.harness = mj_core::config::HarnessKind::Antigravity;
        agy.windows[0].model_scope = Some("gemini".into());
        store
            .refresh_projections_with_loader(
                &[("agy".into(), "acct-agy".into(), agy.clone())],
                OBSERVED_AT,
                |_, _, _| Ok(vec![agy.clone()]),
            )
            .unwrap();
        assert_eq!(store.snapshot().projections[0].window_label, "Week (Ge)");
    }

    #[test]
    fn dropped_paid_reservation_does_not_increment_paid_spill_counters() {
        use crate::profile_scheduler::{CandidateQuota, Placement, ScheduledCandidate};
        let store = QuotaTelemetryStore::new();
        let ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let paid = ScheduledCandidate {
            profile_id: "dsf".into(),
            harness: mj_core::config::HarnessKind::Dsh,
            model: "deepseek-v4".into(),
            effort: None,
            quota: CandidateQuota::UsagePriced,
            may_consume_credits: false,
            cache_identity: None,
        };

        let mut candidates = vec![paid.clone()];
        let dropped = store
            .draw_and_reserve(
                &mut candidates,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                1_000,
            )
            .unwrap()
            .unwrap();
        drop(dropped);
        let after_drop = store.snapshot().paid_spill_counters;
        assert_eq!(after_drop.total_draws, 0);
        assert_eq!(after_drop.paid_spill_exhausted_or_absent, 0);

        let mut candidates = vec![paid];
        let accepted = store
            .draw_and_reserve(
                &mut candidates,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                1_001,
            )
            .unwrap()
            .unwrap();
        accepted.commit(Some("sess-1".into()));
        // Repeated commits stay idempotent.
        accepted.commit(Some("sess-1".into()));
        let after_commit = store.snapshot().paid_spill_counters;
        assert_eq!(after_commit.total_draws, 1);
        assert_eq!(after_commit.paid_spill_exhausted_or_absent, 1);
    }

    #[test]
    fn weekly_consumption_clips_spans_and_never_turns_unmeasurable_into_zero() {
        const T: i64 = 1_000_000;
        let week = |at: i64, used: u8, reset: Option<i64>| {
            sample_report("p1", (T + at) as u64, None, Some((100 - used, reset)))
        };
        let steady = Some(T + 500_000);
        let history = vec![
            week(0, 10, steady),
            week(3600, 20, steady),
            week(7200, 20, steady),
            week(10_800, 30, steady),
        ];
        // (basis points, partial)
        let measure = |history: &[ProfileQuota], since: i64, until: i64| {
            weekly_consumption(history, T + since, T + until)
                .map(|consumption| (consumption.basis_points, consumption.partial))
        };
        // Half of the first 10-point step and half of the last: 10%, with every
        // second of the span inside a measured interval.
        assert_eq!(measure(&history, 1800, 9000), Some((1000, false)));
        // A selected hour inside an idle interval measured no growth, not an
        // unknown.
        assert_eq!(measure(&history, 3600, 7200), Some((0, false)));
        let gaps = vec![
            week(0, 10, steady),
            week(3600, 20, steady),
            week(7200, 30, steady),
            week(10_800, 40, steady),
        ];
        let spans = [(T, T + 3600), (T + 7200, T + 10_800)];
        assert_eq!(
            weekly_consumption_in_spans(&gaps, &spans),
            Some(WeeklyConsumption {
                basis_points: 2000,
                partial: false
            })
        );
        assert_eq!(measure(&gaps, 0, 10_800), Some((3000, false)));
        // A probe interval crossing the artificial boundary between adjacent
        // selected hours covers both; it must not create a partial marker.
        let crossing_boundary = vec![week(0, 10, steady), week(7200, 30, steady)];
        assert_eq!(
            weekly_consumption_in_spans(&crossing_boundary, &[(T, T + 3600), (T + 3600, T + 7200)]),
            Some(WeeklyConsumption {
                basis_points: 2000,
                partial: false
            })
        );
        assert_eq!(
            weekly_consumption_in_spans(
                &crossing_boundary,
                &[(T, T + 3600), (T + 7200, T + 10_800)]
            ),
            Some(WeeklyConsumption {
                basis_points: 1000,
                partial: true
            })
        );
        let empty = weekly_quota_usage(
            vec![QuotaUsageProfile {
                profile_id: "p1".into(),
                cache_identity: None,
                monthly_price_usd: None,
            }],
            &[],
        );
        assert_eq!(empty[0].consumed_basis_points, Some(0));
        assert_eq!(empty[0].covered_seconds, Some(0));
        let profile = || {
            vec![QuotaUsageProfile {
                profile_id: "p1".into(),
                cache_identity: Some("id".into()),
                monthly_price_usd: None,
            }]
        };
        let get = |spans: &[(i64, i64)]| {
            weekly_quota_usage_with_loader(profile(), spans, |_, _, _, _| Ok(history.clone()))
        };
        assert_eq!(
            get(&[((T + 1800) * 1000, (T + 9000) * 1000 - 1)])[0].covered_seconds,
            Some(7200)
        );
        assert_eq!(
            get(&[((T - 1800) * 1000, (T + 3600) * 1000 - 1)])[0].covered_seconds,
            Some(3600)
        );
        assert_eq!(
            get(&[((T - 10000) * 1000, (T - 5000) * 1000 - 1)])[0].covered_seconds,
            None
        );

        assert_eq!(
            weekly_consumption_with_coverage(&history, &[(T + 1800, T + 9000)])
                .unwrap()
                .1,
            7200
        );
        assert_eq!(
            weekly_consumption_with_coverage(&history, &[(T - 1800, T + 3600)])
                .unwrap()
                .1,
            3600
        );
        assert!(weekly_consumption_with_coverage(&history, &[(T - 10000, T - 5000)]).is_none());
        assert!(!empty[0].partial);
        // Spans no probe pair covers are unknown, whichever side they fall on.
        assert_eq!(measure(&history, -10_000, -5_000), None);
        assert_eq!(measure(&history, 20_000, 30_000), None);
        // A span running past either end of the readings measures what they
        // cover and says it is partial: here the first and the last interval.
        assert_eq!(measure(&history, -1800, 3600), Some((1000, true)));
        assert_eq!(measure(&history, 9000, 20_000), Some((500, true)));
        // A failed probe inside an interval carries no reading, so the
        // interval spans it.
        let mut failed = sample_report("p1", (T + 1800) as u64, None, None);
        failed.error = Some("provider down".into());
        failed.windows.clear();
        let bridged = vec![week(0, 10, steady), failed, week(3600, 20, steady)];
        assert_eq!(measure(&bridged, 0, 3600), Some((1000, false)));

        // The weekly window reset at T+3000: the 5-point reading at T+4000 was
        // used after it, and the 90 before it is not attributable to any span.
        let reset = Some(T + 3000);
        let after_reset = Some(T + 3000 + 604_800);
        let crossing = vec![week(0, 90, reset), week(4000, 5, after_reset)];
        assert_eq!(measure(&crossing, 0, 4000), Some((500, true)));
        assert_eq!(measure(&crossing, 3500, 4000), Some((250, false)));
        assert_eq!(measure(&crossing, 0, 3000), None);
        // A counter left standing after its own deadline is no reading: it
        // cannot end an interval, so only the use before it is measured and
        // the elapsed part of the span is partial; with nothing before it,
        // nothing is measurable.
        let stale = vec![week(4000, 40, reset), week(8000, 5, after_reset)];
        assert_eq!(measure(&stale, 4000, 8000), None);
        let standing = vec![
            week(0, 10, reset),
            week(2000, 15, reset),
            week(4000, 20, reset),
        ];
        assert_eq!(measure(&standing, 0, 4000), Some((500, true)));
        assert_eq!(measure(&standing, 3000, 4000), None);
        // Probes more than one weekly period apart hide whole cycles, so the
        // interval between them is not interpolated.
        let week_s = WEEKLY_PERIOD_SECONDS;
        let far = Some(T + 3 * week_s);
        let apart = vec![week(0, 10, far), week(week_s + 1, 40, far)];
        assert_eq!(measure(&apart, 0, week_s + 1), None);
        let exactly = vec![week(0, 10, far), week(week_s, 40, far)];
        assert_eq!(measure(&exactly, 0, week_s), Some((3000, false)));
        // The report's span ends at an inclusive millisecond: a completed
        // hour's last second counts, so a probe pair across the next hour's
        // start still measures it.
        let hour_ms = 3_600_000;
        let hour_start_ms = (T * 1000).div_euclid(hour_ms) * hour_ms + hour_ms;
        let (since, until) = weekly_usage_span(hour_start_ms, hour_start_ms + hour_ms - 1);
        assert_eq!(
            (since, until),
            (hour_start_ms / 1000, hour_start_ms / 1000 + 3600)
        );
        let last_second = vec![
            sample_report("p1", (until - 1) as u64, None, Some((90, steady))),
            sample_report("p1", until as u64, None, Some((80, steady))),
        ];
        assert_eq!(
            weekly_consumption(&last_second, since, until)
                .map(|consumption| (consumption.basis_points, consumption.partial)),
            Some((1000, true))
        );

        // A deadline that moved before it elapsed is provider jitter, and a
        // fall in use with the same deadline is a top-up: neither is use.
        let jitter = vec![week(0, 10, steady), week(3600, 20, Some(T + 500_900))];
        assert_eq!(measure(&jitter, 0, 3600), None);
        let top_up = vec![week(0, 20, steady), week(3600, 10, steady)];
        assert_eq!(measure(&top_up, 0, 3600), None);
        // An unreadable interval beside a readable one leaves the span
        // partial and keeps the readable part's use.
        let mixed = vec![
            week(0, 10, steady),
            week(3600, 20, Some(T + 500_900)),
            week(7200, 25, Some(T + 500_900)),
        ];
        assert_eq!(measure(&mixed, 0, 7200), Some((500, true)));

        // Only the unscoped weekly allowance counts: a 5-hour window, a
        // model-scoped weekly window or a month window is another allowance,
        // and a probe carrying only those is no reading at the span's edge.
        let five_hour = vec![
            sample_report("p1", T as u64, Some((90, steady)), None),
            sample_report("p1", (T + 3600) as u64, Some((80, steady)), None),
        ];
        assert_eq!(measure(&five_hour, 0, 3600), None);
        assert!(!five_hour.iter().any(has_weekly_reading));
        let mut scoped = week(0, 10, steady);
        scoped.windows[0].model_scope = Some("fable".into());
        assert!(!has_weekly_reading(&scoped));
        assert_eq!(measure(&[scoped, week(3600, 20, steady)], 0, 3600), None);
        let mut monthly = vec![week(0, 10, steady), week(3600, 20, steady)];
        for probe in &mut monthly {
            probe.windows[0].label = "Month".into();
            probe.windows[0].duration_seconds = None;
        }
        assert_eq!(measure(&monthly, 0, 3600), None);
        assert!(has_weekly_reading(&week(0, 10, steady)));
    }

    #[test]
    fn corrupted_intervals_do_not_produce_negative_or_inflated_velocity() {
        let now = 1_000_000i64;
        let reset = now + 4 * 3600;
        let history = vec![
            // Valid step: 10% -> 16% (+6% in 30 min = 12 %/hr)
            sample_report("p1", (now - 3600) as u64, None, Some((90, Some(reset)))),
            sample_report("p1", (now - 1800) as u64, None, Some((84, Some(reset)))),
            // Corrupted top-up: used drops 16% -> 4% (remaining jumps 84% -> 96%)
            sample_report("p1", (now - 1200) as u64, None, Some((96, Some(reset)))),
            // Corrupted shifted deadline (> 120s shift): reset jumps by +600s
            sample_report(
                "p1",
                (now - 600) as u64,
                None,
                Some((80, Some(reset + 600))),
            ),
            // Valid step after shift: 20% -> 22% (+2% in 10 min = 12 %/hr)
            sample_report("p1", now as u64, None, Some((78, Some(reset + 600)))),
        ];
        let telemetry = compute_window_telemetry("p1", "id1", &history, now);
        let key = WindowKey {
            profile_id: "p1".into(),
            cache_identity: "id1".into(),
            window_kind: WindowKind::Long,
            model_scope: None,
        };
        let wt = telemetry.get(&key).expect("long window telemetry");
        // Sum of valid deltas: 6% + 2% = 8% over 0.5h + (1/6)h = 2/3h => 12.0 %/hr
        assert!(
            (wt.trailing_60m_pct_per_hour - 12.0).abs() < 1e-6,
            "expected 12.0 %/hr, got {}",
            wt.trailing_60m_pct_per_hour
        );
        assert_eq!(wt.second_to_last_clean_ts, Some(now - 600));
    }

    #[test]
    fn five_hour_to_weekly_ratio_includes_zero_weekly_delta_pairs_and_excludes_resets() {
        let start = 1_000_000;
        let history = [
            (100, 100),
            (95, 100),
            (90, 100),
            (86, 99),
            (100, 97),
            (94, 100),
        ]
        .into_iter()
        .enumerate()
        .map(|(i, (short, week))| {
            sample_report(
                "p1",
                start + i as u64 * 600,
                Some((short, None)),
                Some((week, None)),
            )
        })
        .collect::<Vec<_>>();
        let telemetry = compute_window_telemetry("p1", "id1", &history, start as i64 + 3000);
        let key = WindowKey {
            profile_id: "p1".into(),
            cache_identity: "id1".into(),
            window_kind: WindowKind::Short5h,
            model_scope: None,
        };
        let ratio = telemetry[&key].five_hour_to_weekly_ratio.unwrap();
        assert!((ratio - 14.0).abs() < 1e-6, "got {ratio}");
    }

    #[test]
    fn ratio_ledger_persists_across_idle_window_avoids_double_counting_and_rehydrates_hourly() {
        let store = QuotaTelemetryStore::new();
        let t0 = 1_000_000u64;
        let seven_days_ago = t0 - RATIO_LOOKBACK_SECONDS;
        let two_days_ago = t0 - 2 * 86_400;
        let key = WindowKey {
            profile_id: "p1".into(),
            cache_identity: "id1".into(),
            window_kind: WindowKind::Short5h,
            model_scope: None,
        };
        let profile = (key.profile_id.clone(), key.cache_identity.clone());
        let report =
            |ts, short, week| sample_report("p1", ts, Some((short, None)), Some((week, None)));
        let history = [
            report(seven_days_ago, 100, 100),
            report(seven_days_ago + 600, 85, 99),
            report(two_days_ago, 100, 100),
            report(two_days_ago + 600, 95, 99),
            report(t0 + 100, 100, 100),
            report(t0 + 300, 95, 100),
            report(t0 + 900, 90, 99),
            report(t0 + 1500, 90, 98),
        ];

        let refresh = |elapsed, lookback, profiles: &[(String, String)]| {
            let now = t0 + elapsed;
            let mut loads = 0;
            store
                .refresh_from_store_with_loaders(
                    profiles,
                    now as i64,
                    |identity, profile_id, since| {
                        loads += 1;
                        assert_eq!(
                            (profile_id, identity),
                            (profiles[0].0.as_str(), profiles[0].1.as_str())
                        );
                        assert_eq!(since, now - lookback);
                        Ok(history
                            .iter()
                            .filter(|row| {
                                let ts = row.refreshed_at_epoch_seconds;
                                identity == "id1" && (since..=now).contains(&ts)
                            })
                            .cloned()
                            .collect())
                    },
                    |_| Ok(Vec::new()),
                )
                .unwrap();
            assert_eq!(loads, 1, "duplicate profiles must share a single refresh");
            store.snapshot()
        };

        let profiles = std::slice::from_ref(&profile);
        let snapshot = refresh(0, RATIO_LOOKBACK_SECONDS, profiles);
        let short = &snapshot.windows[&key];
        assert_eq!(short.five_hour_to_weekly_ratio, Some(10.0));
        assert_eq!(short.trailing_60m_pct_per_hour, 0.0);
        assert_eq!(short.second_to_last_clean_ts, None);

        let snapshot = refresh(
            600,
            HISTORY_LOOKBACK_SECONDS,
            &[profile.clone(), profile.clone()],
        );
        assert_eq!(snapshot.windows[&key].five_hour_to_weekly_ratio, Some(12.5));

        let snapshot = refresh(1200, HISTORY_LOOKBACK_SECONDS, profiles);
        assert_eq!(snapshot.windows[&key].five_hour_to_weekly_ratio, Some(10.0));

        // The oldest pair has aged out. The latest step advanced only the week.
        let snapshot = refresh(3600, RATIO_LOOKBACK_SECONDS, profiles);
        assert_eq!(snapshot.windows[&key].five_hour_to_weekly_ratio, Some(5.0));

        let new_profile = ("p1".into(), "id2".into());
        let snapshot = refresh(
            3610,
            RATIO_LOOKBACK_SECONDS,
            std::slice::from_ref(&new_profile),
        );
        assert!(snapshot.windows.is_empty());
        let guard = store.inner.read().unwrap();
        assert_eq!(
            guard.ratio_ledgers.keys().collect::<Vec<_>>(),
            vec![&new_profile]
        );
    }

    #[test]
    fn draw_and_reserve_serializes_concurrent_draws_releases_on_drop_and_dedups_refresh() {
        use crate::power_ranking::PowerRankingSnapshot;
        use crate::profile_scheduler::{CandidateQuota, Placement, ScheduledCandidate};
        use crate::quota::QuotaWindow;
        use mj_core::config::HarnessKind;

        let store = QuotaTelemetryStore::new();
        let now = 1_700_000_000;
        let ranking = PowerRankingSnapshot::baseline();

        let make_cand = move |id: &str, pct: u8| ScheduledCandidate {
            profile_id: id.into(),
            harness: HarnessKind::Codex,
            model: "gpt-5.4".into(),
            effort: Some("high".into()),
            may_consume_credits: false,
            quota: CandidateQuota::Subscription {
                monthly_price_usd: Some(200),
                windows: vec![QuotaWindow {
                    label: "weekly".into(),
                    remaining_percent: Some(pct),
                    resets_at_epoch_seconds: Some(now + 7 * 86400),
                    duration_seconds: Some(7 * 86400),
                    model_scope: None,
                    used: None,
                    limit: None,
                    resets: None,
                }],
                paid_credits: None,
                refreshed_at_epoch_seconds: (now - 60) as u64,
            },
            cache_identity: Some(id.into()),
        };

        // 1. Uncommitted reservation is released immediately on Drop.
        {
            let mut cands = vec![make_cand("p1", 80)];
            let reservation = store
                .draw_and_reserve(
                    &mut cands,
                    Placement::Child,
                    Some("subtle"),
                    None,
                    ranking,
                    now,
                )
                .unwrap()
                .expect("reservation");
            assert_eq!(store.snapshot().recent_placements["p1"].len(), 1);
            drop(reservation);
        }
        assert!(
            store
                .snapshot()
                .recent_placements
                .get("p1")
                .is_none_or(Vec::is_empty),
            "dropped reservation must be released immediately"
        );

        // 2. Concurrent draws serialize atomically and spill to peer once p1 is saturated.
        let barrier = Arc::new(std::sync::Barrier::new(2));
        let mut handles = Vec::new();
        for _ in 0..2 {
            let store = store.clone();
            let barrier = barrier.clone();
            handles.push(std::thread::spawn(move || {
                let mut cands = vec![make_cand("p1", 3), make_cand("p2", 80)];
                barrier.wait();
                let res = store
                    .draw_and_reserve(
                        &mut cands,
                        Placement::Child,
                        Some("subtle"),
                        None,
                        PowerRankingSnapshot::baseline(),
                        now,
                    )
                    .unwrap()
                    .expect("reservation");
                (cands[0].profile_id.clone(), res)
            }));
        }
        let results: Vec<_> = handles.into_iter().map(|h| h.join().unwrap()).collect();
        let chosen: Vec<_> = results.iter().map(|(p, _)| p.as_str()).collect();
        assert_eq!(chosen.len(), 2);
        // Commit one with a real session_id and verify refresh deduplicates it.
        let (first_profile, first_res) = results.into_iter().next().unwrap();
        first_res.commit(Some("sess-dedup-1".into()));
        assert_eq!(store.snapshot().recent_placements[&first_profile].len(), 1);

        // 3. apply_store_refresh with the same session_id never double-counts.
        store.apply_store_refresh(
            BTreeMap::new(),
            vec![crate::database::RecentPlacementRow {
                session_id: "sess-dedup-1".into(),
                profile_id: first_profile.clone(),
                category: "subtle".into(),
                model: None,
                effort: None,
                created_at_epoch_seconds: now,
            }],
            now - 3600,
        );
        assert_eq!(
            store.snapshot().recent_placements[&first_profile].len(),
            1,
            "committed_pending entry must be deduplicated by session_id on refresh"
        );

        // A Move's destination reservation survives rows that still describe
        // its source, and rows with an older session creation timestamp.
        let moved = QuotaTelemetryStore::new();
        let mut candidates = vec![make_cand("profile-b", 80)];
        moved
            .draw_and_reserve(
                &mut candidates,
                Placement::Child,
                Some("primary"),
                None,
                ranking,
                now,
            )
            .unwrap()
            .unwrap()
            .commit(Some("moved-session".into()));
        for (profile_id, created_at_epoch_seconds) in
            [("profile-a", now - 30), ("profile-b", now - 3600)]
        {
            moved.apply_store_refresh(
                BTreeMap::new(),
                vec![crate::database::RecentPlacementRow {
                    session_id: "moved-session".into(),
                    profile_id: profile_id.into(),
                    category: "primary".into(),
                    model: None,
                    effort: None,
                    created_at_epoch_seconds,
                }],
                now - 7200,
            );
            assert_eq!(
                moved.snapshot().recent_placements["profile-b"].len(),
                if profile_id == "profile-b" { 2 } else { 1 },
                "destination reservation must survive source or older destination history"
            );
        }
        moved.apply_store_refresh(
            BTreeMap::new(),
            vec![crate::database::RecentPlacementRow {
                session_id: "moved-session".into(),
                profile_id: "profile-b".into(),
                category: "primary".into(),
                model: None,
                effort: None,
                created_at_epoch_seconds: now,
            }],
            now - 7200,
        );
        assert_eq!(moved.snapshot().recent_placements["profile-b"].len(), 1);
    }

    #[test]
    fn antigravity_primary_weekly_window_prefers_gemini_scope() {
        let now = 1_795_860_635_i64;
        let reset = now + 4 * 86_400;
        let antigravity_probe =
            |ts: u64, gemini_scope: &str, gemini_rem: u8, claude_rem: u8| ProfileQuota {
                account_identity_hash: None,

                monthly_price_usd: None,
                paid_credits: None,
                banked_resets: None,
                profile_id: "gemini".into(),
                harness: mj_core::config::HarnessKind::Antigravity,
                windows: vec![
                    QuotaWindow {
                        label: "Week".into(),
                        remaining_percent: Some(claude_rem),
                        duration_seconds: Some(WEEKLY_PERIOD_SECONDS),
                        model_scope: Some("claude".into()),
                        used: None,
                        limit: None,
                        resets: None,
                        resets_at_epoch_seconds: Some(reset),
                    },
                    QuotaWindow {
                        label: "Week".into(),
                        remaining_percent: Some(gemini_rem),
                        duration_seconds: Some(WEEKLY_PERIOD_SECONDS),
                        model_scope: Some(gemini_scope.into()),
                        used: None,
                        limit: None,
                        resets: None,
                        resets_at_epoch_seconds: Some(reset),
                    },
                    QuotaWindow {
                        label: "5H".into(),
                        remaining_percent: Some(95),
                        duration_seconds: Some(18_000),
                        model_scope: Some(gemini_scope.into()),
                        used: None,
                        limit: None,
                        resets: None,
                        resets_at_epoch_seconds: Some(now + 3 * 3600),
                    },
                ],
                extra: None,
                error: None,
                refreshed_at_epoch_seconds: ts,
                rate_limited_until_epoch_seconds: None,
                next_check_at_epoch_seconds: None,
            };
        for scope in ["gemini", "gemini,!argon"] {
            let history = vec![
                antigravity_probe((now - 3600) as u64, scope, 80, 90),
                antigravity_probe(now as u64, scope, 70, 50),
            ];
            assert!(has_weekly_reading(&history[0]));
            let (usage, covered) =
                weekly_consumption_with_coverage(&history, &[(now - 3600, now)]).unwrap();
            assert_eq!(usage.basis_points, 1_000);
            assert_eq!(covered, 3600);

            let store = QuotaTelemetryStore::new();
            store
                .refresh_projections_with_loader(
                    &[("gemini".into(), "id-gemini".into(), history[1].clone())],
                    now,
                    |_, _, _| Ok(history.clone()),
                )
                .unwrap();
            let projections = store.snapshot().projections;
            let gemini_week = projections
                .iter()
                .find(|p| p.window_label == "Week (Ge)")
                .expect("Week (Ge) projection");
            let claude_week = projections
                .iter()
                .find(|p| p.window_label.starts_with("Week") && p.window_label != "Week (Ge)")
                .expect("claude weekly projection");
            let gemini_5h = projections
                .iter()
                .find(|p| p.window_label == "5H (Ge)")
                .expect("5H (Ge) projection");
            assert_eq!(gemini_week.is_weekly_window, Some(true));
            assert_eq!(claude_week.is_weekly_window, Some(false));
            assert_eq!(gemini_5h.is_weekly_window, Some(false));
        }
    }

    fn demand_bucket(
        hour_start_ms: i64,
        role: &str,
        priced_usd: f64,
        priced_turns: u64,
    ) -> HourlyRoleDemandBucket {
        HourlyRoleDemandBucket {
            hour_start_ms,
            profile_id: Some("codex".into()),
            role: role.into(),
            model: Some("gpt-6.2-sol".into()),
            pinned_session_id: None,
            priced_usd,
            priced_turns,
            unpriced_turns: 0,
        }
    }

    #[test]
    fn role_demand_cache_full_load_tail_refresh_and_eviction() {
        let catalogs = ModelCatalogs::default();
        let hour = HOUR_MS * 500_000; // an exact clock-hour boundary, in ms
        let now_seconds = hour / 1000 + 600; // ten minutes into the hour
        let store = QuotaTelemetryStore::new();
        let mut calls: Vec<(i64, i64)> = Vec::new();

        // The first refresh loads the whole trailing 168 hours.
        store
            .refresh_role_demand_buckets_with_loader(&catalogs, now_seconds, |since, until, _| {
                calls.push((since, until));
                Ok(vec![
                    demand_bucket(hour - 200 * HOUR_MS, "subtle", 5.0, 1), // too old: evicted
                    demand_bucket(hour - 167 * HOUR_MS, "subtle", 3.0, 1),
                    demand_bucket(hour - HOUR_MS, "subtle", 2.0, 1),
                ])
            })
            .unwrap();
        assert_eq!(
            calls,
            [(now_seconds * 1000 - 168 * HOUR_MS, now_seconds * 1000)]
        );
        let cache = store.role_demand_cache();
        assert!(cache.last_full_load_epoch_seconds.is_some());
        assert_eq!(
            cache.hours.keys().copied().collect::<Vec<_>>(),
            [hour - 167 * HOUR_MS, hour - HOUR_MS]
        );

        // A later refresh reloads only the trailing two hours, replacing the
        // previous hour when a late turn lands in it.
        let later_seconds = now_seconds + 600;
        store
            .refresh_role_demand_buckets_with_loader(&catalogs, later_seconds, |since, until, _| {
                calls.push((since, until));
                Ok(vec![
                    demand_bucket(hour - HOUR_MS, "subtle", 2.0, 1),
                    demand_bucket(hour - HOUR_MS, "reviewer", 1.0, 1), // the late turn
                    demand_bucket(hour, "subtle", 0.5, 1),
                ])
            })
            .unwrap();
        assert_eq!(calls[1], (hour - HOUR_MS, later_seconds * 1000));
        let cache = store.role_demand_cache();
        assert_eq!(
            cache.hours.keys().copied().collect::<Vec<_>>(),
            [hour - 167 * HOUR_MS, hour - HOUR_MS, hour]
        );
        let previous_hour = &cache.hours[&(hour - HOUR_MS)];
        assert_eq!(previous_hour.len(), 2);
        assert!(
            previous_hour
                .iter()
                .any(|bucket| bucket.role == "reviewer" && bucket.priced_turns == 1)
        );

        // Once the hour 167 hours back ages past the 168-hour cutoff, it is
        // evicted while newer hours stay.
        let evict_seconds = (hour - 167 * HOUR_MS) / 1000 + 169 * 3600;
        store
            .refresh_role_demand_buckets_with_loader(&catalogs, evict_seconds, |_, _, _| {
                Ok(Vec::new())
            })
            .unwrap();
        let cache = store.role_demand_cache();
        assert!(!cache.hours.contains_key(&(hour - 167 * HOUR_MS)));
        assert!(
            cache
                .hours
                .keys()
                .all(|key| *key >= hour_start_ms(evict_seconds * 1000) - 168 * HOUR_MS)
        );
    }

    fn reserve_refresh_report(
        profile: &str,
        harness: HarnessKind,
        remaining: u8,
        reset: i64,
        price: Option<u32>,
        identity: Option<&str>,
        now: i64,
    ) -> ProfileQuota {
        ProfileQuota {
            account_identity_hash: identity.map(str::to_owned),
            paid_credits: None,
            monthly_price_usd: price,
            banked_resets: None,
            profile_id: profile.into(),
            harness,
            windows: vec![QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(remaining),
                duration_seconds: Some(7 * 86_400),
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(reset),
            }],
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: now as u64,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        }
    }

    fn reserve_probe(ts: i64, remaining: u8, reset: i64) -> ProfileQuota {
        ProfileQuota {
            account_identity_hash: None,
            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            profile_id: "probe".into(),
            harness: HarnessKind::Codex,
            windows: vec![QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(remaining),
                duration_seconds: Some(7 * 86_400),
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(reset),
            }],
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: u64::try_from(ts).unwrap(),
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        }
    }

    fn reserve_demand_bucket(
        hour_start_ms: i64,
        profile: &str,
        priced_usd: f64,
        priced_turns: u64,
        unpriced_turns: u64,
    ) -> HourlyRoleDemandBucket {
        HourlyRoleDemandBucket {
            hour_start_ms,
            profile_id: Some(profile.into()),
            role: "primary".into(),
            model: Some("gpt-6.1-terra".into()),
            pinned_session_id: None,
            priced_usd,
            priced_turns,
            unpriced_turns,
        }
    }

    fn demand_loader(
        buckets: Vec<HourlyRoleDemandBucket>,
    ) -> impl FnMut(i64, i64, &ModelCatalogs) -> anyhow::Result<Vec<HourlyRoleDemandBucket>> {
        move |since, until, _| {
            Ok(buckets
                .iter()
                .filter(|bucket| (since..=until).contains(&bucket.hour_start_ms))
                .cloned()
                .collect())
        }
    }

    #[test]
    fn refresh_projections_and_reserves_pools_shared_logins_and_excludes_censored_hours() {
        let now = 1_700_000_000i64;
        let current_hour = hour_start_ms(now * 1000);
        let reset = now + 5 * 86_400;
        let mut config = mj_core::config::Config::default();
        for (id, kind, enabled) in [
            ("codex", HarnessKind::Codex, true),
            ("codex-review", HarnessKind::Codex, true),
            ("kimi", HarnessKind::Kimi, true),
            ("dsh", HarnessKind::Dsh, true),
        ] {
            let mut profile = mj_core::config::HarnessProfile::new(kind, format!("/home/{id}"));
            profile.enabled = enabled;
            config.profiles.insert(id.into(), profile);
        }
        config.subagents.primary = vec![mj_core::config::SubagentChoice {
            model: "gpt-6.1-terra".into(),
            effort: None,
        }];
        config.subagents.subtle = vec![
            mj_core::config::SubagentChoice {
                model: "kimi-k3".into(),
                effort: None,
            },
            mj_core::config::SubagentChoice {
                model: "deepseek-flash".into(),
                effort: None,
            },
        ];
        let advertised: BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>> = [
            ("codex", "gpt-6.1-terra"),
            ("codex-review", "gpt-6.1-terra"),
            ("kimi", "kimi-k3"),
            ("dsh", "deepseek-flash"),
        ]
        .into_iter()
        .map(|(profile, model)| {
            (
                profile.to_owned(),
                vec![mj_core::acp::SessionConfigChoice {
                    value: model.into(),
                    name: model.into(),
                    description: None,
                }],
            )
        })
        .collect();
        let reports = vec![
            (
                "codex".to_owned(),
                "identity-codex".to_owned(),
                reserve_refresh_report(
                    "codex",
                    HarnessKind::Codex,
                    50,
                    reset,
                    Some(200),
                    Some("shared-login"),
                    now,
                ),
            ),
            (
                "codex-review".to_owned(),
                "identity-codex-review".to_owned(),
                reserve_refresh_report(
                    "codex-review",
                    HarnessKind::Codex,
                    50,
                    reset,
                    Some(200),
                    Some("shared-login"),
                    now,
                ),
            ),
            (
                "kimi".to_owned(),
                "identity-kimi".to_owned(),
                reserve_refresh_report(
                    "kimi",
                    HarnessKind::Kimi,
                    70,
                    now + 3 * 86_400,
                    None,
                    None,
                    now,
                ),
            ),
        ];
        // Both profiles sharing the login report the same 40 points of weekly
        // consumption over the trailing week.
        let clean_history = || {
            vec![
                reserve_probe(now - 7 * 86_400, 90, reset),
                reserve_probe(now, 50, reset),
            ]
        };
        let kimi_history = || {
            vec![
                reserve_probe(now - 7 * 86_400, 100, now + 3 * 86_400),
                reserve_probe(now, 70, now + 3 * 86_400),
            ]
        };
        // $400 booked on `codex` and $200 on `codex-review` over the 24
        // completed hours, all against one shared login: the summed USD pairs
        // with ONE 40-point weekly consumption. 600 / 0.40 = 1500 USD per 100%.
        // The current, still-running hour is outside the measured interval.
        let mut uniform_demand = Vec::new();
        for back in 1..=24 {
            let hour = current_hour - back * HOUR_MS;
            uniform_demand.push(reserve_demand_bucket(hour, "codex", 400.0 / 24.0, 1, 0));
            uniform_demand.push(reserve_demand_bucket(
                hour,
                "codex-review",
                200.0 / 24.0,
                1,
                0,
            ));
        }
        let loader_calls = std::cell::Cell::new(0usize);
        let store = QuotaTelemetryStore::new();
        let power_ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let pinned = BTreeMap::new();
        store
            .refresh_projections_and_reserves_with_loaders(
                &reports,
                now,
                ReserveRefreshInputs {
                    config: &config,
                    advertised_models: &advertised,
                    advertised_efforts: &BTreeMap::new(),
                    power_ranking,
                    pinned_sessions: &pinned,
                    reserve_reports: &reports,
                },
                |_, profile, _| {
                    loader_calls.set(loader_calls.get() + 1);
                    Ok(match profile {
                        "codex" | "codex-review" => clean_history(),
                        _ => kimi_history(),
                    })
                },
                demand_loader(uniform_demand),
            )
            .unwrap();
        assert_eq!(
            loader_calls.get(),
            3,
            "one shared 7-day load per profile, never double-loaded"
        );
        let snapshot = store.snapshot();
        let plan = &snapshot.weekly_reserves;
        let empirical_budget = plan
            .empirical_budgets
            .get(&("OpenAI".to_owned(), Some(200)))
            .copied()
            .expect("OpenAI empirical budget");
        assert!(
            (empirical_budget - 1500.0).abs() < 0.01,
            "the shared login contributes one 40-point consumption and the summed USD: {empirical_budget}"
        );
        let codex_pool = plan
            .profile_to_pool
            .get(&("codex".to_owned(), None))
            .expect("codex pool")
            .clone();
        assert_eq!(
            &codex_pool,
            plan.profile_to_pool
                .get(&("codex-review".to_owned(), None))
                .expect("shared pool")
        );
        let reserved_pct = plan.pools[&codex_pool].total_reserved_pct;
        assert!(
            reserved_pct >= 40.0,
            "protected demand fills the pool: {reserved_pct}"
        );
        let reserved_projection = snapshot
            .projections
            .iter()
            .find(|projection| {
                projection.profile_id == "codex" && projection.is_weekly_window == Some(true)
            })
            .expect("codex weekly projection");
        assert_eq!(
            reserved_projection.reserved_percent,
            Some(reserved_pct.round() as u8)
        );

        // A paid draw from the reserve-blocked Codex pool records the new
        // cross-role spill reason.
        use crate::profile_scheduler::Placement;
        let mut candidates = vec![
            crate::profile_scheduler::ScheduledCandidate {
                profile_id: "codex".into(),
                harness: HarnessKind::Codex,
                model: "gpt-6.1-terra".into(),
                effort: None,
                quota: crate::profile_scheduler::CandidateQuota::Subscription {
                    monthly_price_usd: Some(200),
                    windows: vec![QuotaWindow {
                        label: "Week".into(),
                        remaining_percent: Some(50),
                        duration_seconds: Some(7 * 86_400),
                        model_scope: None,
                        used: None,
                        limit: None,
                        resets: None,
                        resets_at_epoch_seconds: Some(reset),
                    }],
                    paid_credits: None,
                    refreshed_at_epoch_seconds: now as u64,
                },
                may_consume_credits: false,
                cache_identity: Some("identity-codex".into()),
            },
            crate::profile_scheduler::ScheduledCandidate {
                profile_id: "dsh".into(),
                harness: HarnessKind::Dsh,
                model: "deepseek-flash".into(),
                effort: None,
                quota: crate::profile_scheduler::CandidateQuota::UsagePriced,
                may_consume_credits: false,
                cache_identity: None,
            },
        ];
        store
            .draw_and_reserve(
                &mut candidates,
                Placement::Child,
                Some("subtle"),
                None,
                power_ranking,
                now,
            )
            .unwrap()
            .expect("a paid fallback is drawable")
            .commit(None);
        let counters = store.snapshot().paid_spill_counters;
        assert_eq!(counters.sub_cross_role_reserved, 1);
        assert_eq!(counters.paid_spill_weekly_unsafe, 0);
        assert_eq!(counters.paid_spill_exhausted_or_absent, 0);

        // A censored trailing window: the account read 0% for five hours and
        // then 20% after a reset. Demand booked in the 0% hours must not
        // inflate the protected rate. Low priced-turn coverage skips empirical
        // calibration here, so the reserve stays far below the pool's cap and
        // a censoring failure would be visible.
        let censored_history = || {
            let mut probes = vec![reserve_probe(now - 7 * 86_400, 10, reset)];
            for back in (2..=6).rev() {
                probes.push(reserve_probe(
                    current_hour / 1000 - back * 3600 + 60,
                    0,
                    reset,
                ));
            }
            probes.push(reserve_probe(current_hour / 1000 - 3600 + 60, 10, reset));
            probes
        };
        let quiet_demand: Vec<_> = (0..24)
            .map(|back| reserve_demand_bucket(current_hour - back * HOUR_MS, "codex", 0.1, 1, 0))
            .collect();
        let spike_demand: Vec<_> = (0..24)
            .map(|back| {
                let in_censored = (2..=6).contains(&back);
                reserve_demand_bucket(
                    current_hour - back * HOUR_MS,
                    "codex",
                    if in_censored { 5_000.0 } else { 0.1 },
                    1,
                    0,
                )
            })
            .collect();
        let mut quiet_reserved: Option<f64> = None;
        for (demand, label) in [(quiet_demand, "quiet"), (spike_demand, "censored spike")] {
            // A fresh store forces a full 168-hour demand load so the two runs
            // share no cached hourly buckets.
            let fresh = QuotaTelemetryStore::new();
            fresh
                .refresh_projections_and_reserves_with_loaders(
                    &reports,
                    now,
                    ReserveRefreshInputs {
                        config: &config,
                        advertised_models: &advertised,
                        advertised_efforts: &BTreeMap::new(),
                        power_ranking,
                        pinned_sessions: &pinned,
                        reserve_reports: &reports,
                    },
                    |_, _, _| Ok(censored_history()),
                    demand_loader(demand),
                )
                .unwrap();
            let reserved = fresh.snapshot().weekly_reserves.pools[&codex_pool].total_reserved_pct;
            match quiet_reserved {
                None => {
                    assert!(
                        reserved < 10.0,
                        "the quiet reserve must stay below the cap, got {reserved}"
                    );
                    quiet_reserved = Some(reserved);
                }
                Some(quiet) => assert!(
                    (reserved - quiet).abs() < 1.0,
                    "{label}: 5,000 USD booked in censored hours must not inflate the reserve \
                     (quiet {quiet}, spike {reserved})"
                ),
            }
        }
    }
    fn scoped_choice(model: &str) -> mj_core::acp::SessionConfigChoice {
        mj_core::acp::SessionConfigChoice {
            value: model.into(),
            name: model.into(),
            description: None,
        }
    }

    fn scoped_weekly_probe(
        profile: &str,
        harness: HarnessKind,
        remaining: u8,
        reset: i64,
        scope: &str,
        ts: i64,
    ) -> ProfileQuota {
        ProfileQuota {
            account_identity_hash: None,
            paid_credits: None,
            monthly_price_usd: Some(200),
            banked_resets: None,
            profile_id: profile.into(),
            harness,
            windows: vec![QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(remaining),
                duration_seconds: Some(7 * 86_400),
                model_scope: Some(scope.into()),
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(reset),
            }],
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: u64::try_from(ts).unwrap(),
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        }
    }

    #[test]
    fn empirical_budget_inputs_attribute_usd_to_exactly_one_scoped_pool() {
        let now = 1_700_000_000i64;
        let reset = now + 5 * 86_400;
        let mut config = mj_core::config::Config::default();
        let mut profile =
            mj_core::config::HarnessProfile::new(HarnessKind::Antigravity, "/home/agy");
        profile.enabled = true;
        config.profiles.insert("agy".into(), profile);
        let advertised: BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>> =
            BTreeMap::from([(
                "agy".to_owned(),
                vec![
                    scoped_choice("gemini-4-neon"),
                    scoped_choice("gemini-4-argon"),
                ],
            )]);
        let combined = |remaining: u8, ts: i64| {
            let mut probe = scoped_weekly_probe(
                "agy",
                HarnessKind::Antigravity,
                remaining,
                reset,
                "gemini,!argon",
                ts,
            );
            probe.windows.push(QuotaWindow {
                model_scope: Some("argon,g1-pro".into()),
                ..probe.windows[0].clone()
            });
            probe
        };
        let histories = BTreeMap::from([(
            "agy".to_owned(),
            vec![combined(90, now - 7 * 86_400), combined(50, now)],
        )]);
        let reports = vec![(
            "agy".to_owned(),
            "identity-agy".to_owned(),
            combined(50, now),
        )];
        // The 24 completed hours lie inside the measured week; the current
        // hour is still running and was never measured.
        let demand_buckets: Vec<HourlyRoleDemandBucket> = (1..=24)
            .flat_map(|back| {
                let hour = hour_start_ms(now * 1000) - back * HOUR_MS;
                [
                    HourlyRoleDemandBucket {
                        model: Some("gemini-4-neon".into()),
                        ..reserve_demand_bucket(hour, "agy", 10.0, 1, 0)
                    },
                    HourlyRoleDemandBucket {
                        model: Some("gemini-4-argon".into()),
                        ..reserve_demand_bucket(hour, "agy", 5.0, 1, 0)
                    },
                ]
            })
            .collect();
        let profiles = reserve_profiles(&config, &advertised, &BTreeMap::new(), &reports);
        let resolution = crate::weekly_reserve::resolve_physical_pools(&profiles, now);
        assert_eq!(resolution.pools.len(), 2, "one pool per scoped window");
        let inputs = empirical_budget_inputs(&resolution, &histories, &demand_buckets, now);
        let usd_by_scope: BTreeMap<Option<String>, f64> = resolution
            .pools
            .iter()
            .zip(&inputs)
            .map(|(pool, input)| (pool.identity.model_scope.clone(), input.priced_usd))
            .collect();
        assert_eq!(
            usd_by_scope[&Some("gemini,!argon".to_owned())],
            240.0,
            "Gemini turns price only on the Gemini-scoped pool"
        );
        assert_eq!(
            usd_by_scope[&Some("argon,g1-pro".to_owned())],
            120.0,
            "Argon turns price only on the Argon-scoped pool"
        );
        assert_eq!(
            inputs.iter().map(|input| input.priced_usd).sum::<f64>(),
            360.0,
            "the profile's USD is counted once, never once per pool"
        );
    }

    #[test]
    fn reserve_reports_keep_transient_last_good_and_api_empty_windows() {
        use crate::weekly_reserve::RoleReserveMembership;
        let now = 1_700_000_000i64;
        let reset = now + 5 * 86_400;
        let mut config = mj_core::config::Config::default();
        for (id, kind) in [
            ("claude", HarnessKind::Claude),
            ("codex", HarnessKind::Codex),
            ("codex-api", HarnessKind::Codex),
        ] {
            let mut profile = mj_core::config::HarnessProfile::new(kind, format!("/home/{id}"));
            profile.enabled = true;
            config.profiles.insert(id.into(), profile);
        }
        config.subagents.primary = vec![mj_core::config::SubagentChoice {
            model: "claude-opus-5-5".into(),
            effort: None,
        }];
        config.subagents.subtle = vec![mj_core::config::SubagentChoice {
            model: "gpt-6.1-terra".into(),
            effort: None,
        }];
        let advertised: BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>> = [
            ("claude", "claude-opus-5-5"),
            ("codex", "gpt-6.1-terra"),
            ("codex-api", "gpt-6.1-terra"),
        ]
        .into_iter()
        .map(|(id, model)| (id.to_owned(), vec![scoped_choice(model)]))
        .collect();
        // The projection reports are empty: every pool below comes from a
        // reserve report alone (a transient-error `last_good` and an API
        // profile whose windows are empty).
        let mut api_report =
            reserve_refresh_report("codex-api", HarnessKind::Codex, 0, reset, None, None, now);
        api_report.windows.clear();
        api_report.extra = Some(mj_client::quota::API_LABEL.into());
        let reserve_reports = vec![
            (
                "claude".to_owned(),
                "identity-claude".to_owned(),
                reserve_refresh_report(
                    "claude",
                    HarnessKind::Claude,
                    50,
                    reset,
                    Some(200),
                    None,
                    now,
                ),
            ),
            (
                "codex".to_owned(),
                "identity-codex".to_owned(),
                reserve_refresh_report(
                    "codex",
                    HarnessKind::Codex,
                    50,
                    reset,
                    Some(200),
                    None,
                    now,
                ),
            ),
            (
                "codex-api".to_owned(),
                "identity-codex-api".to_owned(),
                api_report,
            ),
        ];
        let demand_buckets: Vec<HourlyRoleDemandBucket> = (0..24)
            .map(|back| HourlyRoleDemandBucket {
                model: Some("claude-opus-5-5".into()),
                ..reserve_demand_bucket(
                    hour_start_ms(now * 1000) - back * HOUR_MS,
                    "claude",
                    20.0,
                    1,
                    0,
                )
            })
            .collect();
        let power_ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let pinned = BTreeMap::new();
        let plan = compute_cross_role_reserve_plan(
            &reserve_reports,
            &BTreeMap::new(),
            &demand_buckets,
            ReserveRefreshInputs {
                config: &config,
                advertised_models: &advertised,
                advertised_efforts: &BTreeMap::new(),
                power_ranking,
                pinned_sessions: &pinned,
                reserve_reports: &reserve_reports,
            },
            &QuotaTelemetrySnapshot::default(),
            now,
        );
        let claude_pool = plan
            .profile_to_pool
            .get(&("claude".to_owned(), None))
            .expect("a reserve-only report still forms a physical pool")
            .clone();
        assert!(
            plan.pools[&claude_pool].total_reserved_pct > 0.0,
            "its protected demand still reserves quota"
        );
        assert!(
            plan.profile_to_pool
                .contains_key(&("codex".to_owned(), None)),
            "the shared Codex subscription stays in the plan"
        );
        assert_eq!(
            plan.role_membership.get("subtle"),
            Some(&RoleReserveMembership::Flexible),
            "an API-billed profile with empty windows is still a paid fallback"
        );
    }

    // Hard-won: ac0842d: a reviewer configured by display name or identity
    // resolved for planning but not for the draw's membership lookup.
    #[test]
    fn reviewer_alias_membership_matches_identity_and_launch_values() {
        use crate::weekly_reserve::RoleReserveMembership;
        use std::sync::Arc;

        let now = 1_700_000_000i64;
        let reset = now + 5 * 86_400;
        let mut config = mj_core::config::Config::default();
        for (id, kind) in [
            ("claude", HarnessKind::Claude),
            ("agy", HarnessKind::Antigravity),
        ] {
            let mut profile = mj_core::config::HarnessProfile::new(kind, format!("/home/{id}"));
            profile.enabled = true;
            config.profiles.insert(id.into(), profile);
        }
        config.review.reviewers = vec![mj_core::config::SubagentChoice {
            model: "Claude Opus 5.5".into(),
            effort: None,
        }];
        let advertised: BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>> =
            BTreeMap::from([
                (
                    "claude".to_owned(),
                    vec![mj_core::acp::SessionConfigChoice {
                        value: "opus".into(),
                        name: "Claude Opus 5.5".into(),
                        description: None,
                    }],
                ),
                (
                    "agy".to_owned(),
                    vec![mj_core::acp::SessionConfigChoice {
                        value: "claude-opus-5-5".into(),
                        name: "Claude Opus 5.5".into(),
                        description: None,
                    }],
                ),
            ]);
        let reports = vec![
            (
                "claude".to_owned(),
                "identity-claude".to_owned(),
                reserve_refresh_report(
                    "claude",
                    HarnessKind::Claude,
                    80,
                    reset,
                    Some(200),
                    None,
                    now,
                ),
            ),
            (
                "agy".to_owned(),
                "identity-agy".to_owned(),
                reserve_refresh_report("agy", HarnessKind::Antigravity, 80, reset, None, None, now),
            ),
        ];
        let power_ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let pinned = BTreeMap::new();
        let plan = compute_cross_role_reserve_plan(
            &reports,
            &BTreeMap::new(),
            &[],
            ReserveRefreshInputs {
                config: &config,
                advertised_models: &advertised,
                advertised_efforts: &BTreeMap::new(),
                power_ranking,
                pinned_sessions: &pinned,
                reserve_reports: &reports,
            },
            &QuotaTelemetrySnapshot::default(),
            now,
        );
        let both = crate::weekly_reserve::ProtectedGroupKey::from([
            plan.profile_to_pool[&("claude".to_owned(), None)].clone(),
            plan.profile_to_pool[&("agy".to_owned(), None)].clone(),
        ]);
        assert_eq!(
            plan.reviewer_leg_membership.get("Claude Opus 5.5"),
            Some(&RoleReserveMembership::Protected(both.clone()))
        );
        let snapshot = QuotaTelemetrySnapshot {
            weekly_reserves: Arc::new(plan),
            ..Default::default()
        };
        for model in ["opus", "claude-opus-5-5", "Claude Opus 5.5"] {
            assert_eq!(
                snapshot.resolve_caller_membership("reviewer", &[model], None),
                RoleReserveMembership::Protected(both.clone()),
                "{model}"
            );
        }
    }

    // Hard-won: ac0842d: a failed demand refresh left a permanent hole because
    // the next refresh reloaded only the trailing two hours.
    #[test]
    fn role_demand_cache_backfills_a_failed_refresh_gap() {
        use std::cell::{Cell, RefCell};

        let catalogs = ModelCatalogs::default();
        let hour = HOUR_MS * 500_000;
        let first_seconds = hour / 1000 + 600;
        let store = QuotaTelemetryStore::new();
        let calls: RefCell<Vec<(i64, i64)>> = RefCell::new(Vec::new());
        let fail = Cell::new(false);
        let mut load = |since: i64, until: i64, _: &ModelCatalogs| {
            calls.borrow_mut().push((since, until));
            if fail.get() {
                anyhow::bail!("simulated SQLite failure");
            }
            let mut buckets = Vec::new();
            let mut current = hour_start_ms(since);
            while current <= until {
                buckets.push(demand_bucket(current, "subtle", 5.0, 1));
                current = current.saturating_add(HOUR_MS);
            }
            Ok(buckets)
        };
        store
            .refresh_role_demand_buckets_with_loader(&catalogs, first_seconds, &mut load)
            .unwrap();
        assert_eq!(calls.borrow().len(), 1);
        assert_eq!(
            store.role_demand_cache().last_refresh_epoch_seconds,
            Some(first_seconds)
        );

        let failed_seconds = first_seconds + 2 * 3600;
        fail.set(true);
        assert!(
            store
                .refresh_role_demand_buckets_with_loader(&catalogs, failed_seconds, &mut load)
                .is_err(),
            "the simulated load must fail"
        );
        assert_eq!(
            store.role_demand_cache().last_refresh_epoch_seconds,
            Some(first_seconds),
            "a failed refresh must not advance the clock"
        );

        let recovered_seconds = first_seconds + 6 * 3600;
        fail.set(false);
        store
            .refresh_role_demand_buckets_with_loader(&catalogs, recovered_seconds, &mut load)
            .unwrap();
        assert_eq!(
            calls.borrow().last(),
            Some(&(
                hour_start_ms(first_seconds * 1000).saturating_sub(HOUR_MS),
                recovered_seconds * 1000,
            )),
            "recovery reloads from the last successful hour through now"
        );
        let cache = store.role_demand_cache();
        assert_eq!(cache.last_refresh_epoch_seconds, Some(recovered_seconds));
        let recovered_hour = hour_start_ms(recovered_seconds * 1000);
        for back in 0..=6 {
            let expected = recovered_hour.saturating_sub(back * HOUR_MS);
            assert!(
                cache.hours.contains_key(&expected),
                "missing backfilled hour {back}: {expected}"
            );
        }

        // A steady-state poll only reloads the previous hour and now.
        let steady_seconds = recovered_seconds + 600;
        store
            .refresh_role_demand_buckets_with_loader(&catalogs, steady_seconds, &mut load)
            .unwrap();
        assert_eq!(
            calls.borrow().last(),
            Some(&(
                recovered_hour.saturating_sub(HOUR_MS),
                steady_seconds * 1000,
            ))
        );
    }

    // Hard-won: a1d2df9: a refreshed catalog relit an alias, but cached hours
    // kept the unpriced demand they were priced with before discovery.
    #[test]
    fn role_demand_cache_reloads_fully_when_the_catalog_changes() {
        use std::cell::RefCell;

        let store = QuotaTelemetryStore::new();
        let hour = HOUR_MS * 500_000;
        let first_seconds = hour / 1000 + 600;
        let calls: RefCell<Vec<(i64, i64)>> = RefCell::new(Vec::new());
        let empty = ModelCatalogs::default();
        store
            .refresh_role_demand_buckets_with_loader(&empty, first_seconds, |since, until, _| {
                calls.borrow_mut().push((since, until));
                // The alias is unknown to the empty catalog, so the turn is
                // cached with no price.
                Ok(vec![demand_bucket(
                    hour - 167 * HOUR_MS,
                    "reviewer",
                    0.0,
                    1,
                )])
            })
            .unwrap();
        assert_eq!(calls.borrow()[0].0, first_seconds * 1000 - 168 * HOUR_MS);
        assert_eq!(
            store.role_demand_cache().hours[&(hour - 167 * HOUR_MS)][0].priced_usd,
            0.0
        );

        // Discovery now advertises `opus` -> "Claude Opus 5.5". The cached
        // window must be reloaded whole, not just its trailing two hours.
        let populated = ModelCatalogs(BTreeMap::from([(
            "claude".to_owned(),
            vec![mj_core::acp::SessionConfigChoice {
                value: "opus".into(),
                name: "Claude Opus 5.5".into(),
                description: None,
            }],
        )]));
        let later_seconds = first_seconds + 600;
        store
            .refresh_role_demand_buckets_with_loader(
                &populated,
                later_seconds,
                |since, until, _| {
                    calls.borrow_mut().push((since, until));
                    Ok(vec![demand_bucket(
                        hour - 167 * HOUR_MS,
                        "reviewer",
                        12.5,
                        1,
                    )])
                },
            )
            .unwrap();
        assert_eq!(
            calls.borrow()[1],
            (later_seconds * 1000 - 168 * HOUR_MS, later_seconds * 1000),
            "a catalog change reloads the full 168-hour window"
        );
        assert_eq!(
            store.role_demand_cache().hours[&(hour - 167 * HOUR_MS)][0].priced_usd,
            12.5,
            "the repriced hour replaces the cached one"
        );

        // An unchanged catalog is an ordinary tail refresh again.
        let steady_seconds = later_seconds + 600;
        store
            .refresh_role_demand_buckets_with_loader(
                &populated,
                steady_seconds,
                |since, until, _| {
                    calls.borrow_mut().push((since, until));
                    Ok(Vec::new())
                },
            )
            .unwrap();
        assert_eq!(
            calls.borrow()[2],
            (
                hour_start_ms(later_seconds * 1000).saturating_sub(HOUR_MS),
                steady_seconds * 1000,
            )
        );
    }

    #[test]
    fn empirical_budget_inputs_pair_demand_only_with_measured_intervals() {
        use crate::weekly_reserve::calibrate_empirical_weekly_budgets;

        let now = hour_start_ms(1_700_000_000_000) / 1000;
        let reset = now + 5 * 86_400;
        let mut config = mj_core::config::Config::default();
        let mut profile = mj_core::config::HarnessProfile::new(HarnessKind::Codex, "/home/late");
        profile.enabled = true;
        config.profiles.insert("late".into(), profile);
        let advertised: BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>> =
            BTreeMap::from([("late".to_owned(), vec![scoped_choice("gpt-6.1-terra")])]);
        let reports = vec![(
            "late".to_owned(),
            "identity-late".to_owned(),
            reserve_refresh_report("late", HarnessKind::Codex, 75, reset, Some(200), None, now),
        )];
        // The account's probes only start two days ago and measured 25 points
        // of use there.
        let histories = BTreeMap::from([(
            "late".to_owned(),
            vec![
                reserve_probe(now - 2 * 86_400, 100, reset),
                reserve_probe(now, 75, reset),
            ],
        )]);
        // The 7 completed days: the newest 48 hourly buckets lie inside the
        // measured intervals, the older 120 lie before the first probe.
        let mut demand_buckets = Vec::new();
        for back in 1..=48 {
            demand_buckets.push(reserve_demand_bucket(
                now * 1000 - back * HOUR_MS,
                "late",
                400.0 / 48.0,
                1,
                0,
            ));
        }
        for back in 49..=168 {
            demand_buckets.push(reserve_demand_bucket(
                now * 1000 - back * HOUR_MS,
                "late",
                1000.0 / 120.0,
                1,
                0,
            ));
        }
        let profiles = reserve_profiles(&config, &advertised, &BTreeMap::new(), &reports);
        let resolution = crate::weekly_reserve::resolve_physical_pools(&profiles, now);
        assert_eq!(resolution.pools.len(), 1);
        let inputs = empirical_budget_inputs(&resolution, &histories, &demand_buckets, now);
        assert_eq!(inputs.len(), 1);
        assert!(
            (inputs[0].consumed_pct - 25.0).abs() < 1e-9,
            "measured consumption: {}",
            inputs[0].consumed_pct
        );
        assert!(
            (inputs[0].priced_usd - 400.0).abs() < 1e-6,
            "only the demand inside the measured intervals pairs with the 25 points: {}",
            inputs[0].priced_usd
        );
        let calibration = calibrate_empirical_weekly_budgets(&inputs);
        let budget = calibration[&("OpenAI".to_owned(), Some(200))].empirical_weekly_budget_usd;
        assert!(
            (budget - 1600.0).abs() < 1e-6,
            "400 USD over 25 measured points buys 1600, never 5600: {budget}"
        );
    }

    /// Install the refresh-time reserve plan the LP produces in production.
    fn install_reserve_plan(
        store: &QuotaTelemetryStore,
        plan: crate::weekly_reserve::CrossRoleReservePlan,
    ) {
        store
            .inner
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .weekly_reserves = Arc::new(plan);
    }

    fn reserve_plan_for_shared_pool(
        profiles: &[&str],
        pool: &crate::weekly_reserve::PoolIdentity,
        reserved_pct: f64,
    ) -> crate::weekly_reserve::CrossRoleReservePlan {
        use crate::weekly_reserve::{
            CrossRoleReservePlan, PoolReserveAllocation, ProtectedGroupKey, RoleReserveMembership,
        };
        let group = ProtectedGroupKey::from([pool.clone()]);
        CrossRoleReservePlan {
            profile_to_pool: profiles
                .iter()
                .map(|profile| ((profile.to_string(), None), pool.clone()))
                .collect(),
            role_membership: BTreeMap::from([(
                "subtle".to_owned(),
                RoleReserveMembership::Flexible,
            )]),
            pools: BTreeMap::from([(
                pool.clone(),
                PoolReserveAllocation {
                    total_reserved_pct: reserved_pct,
                    by_group_pct: BTreeMap::from([(group, reserved_pct)]),
                },
            )]),
            ..Default::default()
        }
    }

    fn draw_candidate(
        profile_id: &str,
        harness: HarnessKind,
        model: &str,
        quota: crate::profile_scheduler::CandidateQuota,
    ) -> crate::profile_scheduler::ScheduledCandidate {
        crate::profile_scheduler::ScheduledCandidate {
            profile_id: profile_id.into(),
            harness,
            model: model.into(),
            effort: None,
            quota,
            may_consume_credits: false,
            cache_identity: Some(format!("identity-{profile_id}")),
        }
    }

    fn subscription_week(remaining: u8, resets_at: Option<i64>) -> QuotaWindow {
        QuotaWindow {
            label: "Week".into(),
            remaining_percent: Some(remaining),
            duration_seconds: Some(7 * 86_400),
            model_scope: None,
            used: None,
            limit: None,
            resets: None,
            resets_at_epoch_seconds: resets_at,
        }
    }

    // Hard-won: a1d2df9: profiles sharing one physical account kept separate
    // placement ledgers, so a peer's in-flight draw did not stop the next draw
    // from spending into the account's cross-role reserve.
    #[test]
    fn an_in_flight_draw_counts_against_a_peer_profiles_shared_pool_reserve() {
        use crate::profile_scheduler::{CandidateQuota, Placement};

        let now = 1_700_000_000i64;
        let reset = now + 6 * 86_400;
        let pool = crate::weekly_reserve::PoolIdentity {
            account_key: "acct:codex".into(),
            model_scope: None,
        };
        let store = QuotaTelemetryStore::new();
        install_reserve_plan(
            &store,
            reserve_plan_for_shared_pool(&["codex", "codex-alias"], &pool, 10.0),
        );
        let ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let codex_subscription = |profile: &str| {
            draw_candidate(
                profile,
                HarnessKind::Codex,
                "gpt-6.1-terra",
                CandidateQuota::Subscription {
                    monthly_price_usd: Some(100),
                    windows: vec![subscription_week(12, Some(reset))],
                    paid_credits: None,
                    refreshed_at_epoch_seconds: now as u64,
                },
            )
        };
        // OpenCode has no benchmark row for DeepSeek Flash, so it contributes
        // no cell to the prior scale: one `subtle` turn stays a ~0.78% burn.
        let paid = draw_candidate(
            "opencode",
            HarnessKind::OpenCode,
            "deepseek-flash",
            CandidateQuota::UsagePriced,
        );

        // 12% remaining, a 10% reserve and the 1% floor leave 1% unreserved:
        // the first draw fits at Tier 0 and is held in flight.
        let mut first = vec![codex_subscription("codex")];
        let held = store
            .draw_and_reserve(
                &mut first,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                now,
            )
            .unwrap()
            .expect("a reservable candidate");
        assert_eq!(
            first[0].profile_id, "codex",
            "the shared pool is a safe subscription draw"
        );

        // The held draw belongs to `codex` and spends the same physical
        // account, so scoring `codex-alias` must charge it and leave the
        // reserve short instead of drawing into it.
        let mut second = vec![codex_subscription("codex-alias"), paid];
        let reservation = store
            .draw_and_reserve(
                &mut second,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                now,
            )
            .unwrap()
            .expect("a reservable candidate");
        assert_eq!(
            second[0].profile_id, "opencode",
            "the peer's in-flight draw blocks the reserve"
        );
        reservation.commit(None);
        let counters = store.snapshot().paid_spill_counters;
        assert_eq!(counters.sub_cross_role_reserved, 1);
        drop(held);
    }

    // Hard-won: a1d2df9: an undated weekly window skipped the pending-burn
    // accounting entirely, so it enforced no cross-role reserve at all.
    #[test]
    fn an_undated_weekly_window_still_enforces_the_reserve_after_pending_burn() {
        use crate::profile_scheduler::{CandidateQuota, Placement};

        let now = 1_700_000_000i64;
        let pool = crate::weekly_reserve::PoolIdentity {
            account_key: "acct:codex".into(),
            model_scope: None,
        };
        let store = QuotaTelemetryStore::new();
        install_reserve_plan(
            &store,
            reserve_plan_for_shared_pool(&["codex"], &pool, 10.0),
        );
        // One `subtle` turn is estimated at ~5% of the weekly budget, above the
        // 4% left unreserved by 15% remaining, a 10% reserve and the 1% floor.
        store.replace_category_stats(BTreeMap::from([(
            "subtle".to_owned(),
            CategoryBurnStats {
                mean_api_usd: 22.2,
                runway_duration_hours: 1.0,
                local_sample_count: 200,
            },
        )]));
        let ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let mut candidates = vec![
            draw_candidate(
                "codex",
                HarnessKind::Codex,
                "gpt-6.1-terra",
                CandidateQuota::Subscription {
                    monthly_price_usd: Some(100),
                    windows: vec![subscription_week(15, None)],
                    paid_credits: None,
                    refreshed_at_epoch_seconds: now as u64,
                },
            ),
            draw_candidate(
                "opencode",
                HarnessKind::OpenCode,
                "deepseek-flash",
                CandidateQuota::UsagePriced,
            ),
        ];
        let reservation = store
            .draw_and_reserve(
                &mut candidates,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                now,
            )
            .unwrap()
            .expect("a reservable candidate");
        assert_eq!(
            candidates[0].profile_id, "opencode",
            "the incoming burn exceeds the unreserved surplus"
        );
        reservation.commit(None);
        let counters = store.snapshot().paid_spill_counters;
        assert_eq!(counters.sub_cross_role_reserved, 1);
        assert_eq!(
            counters.paid_spill_weekly_unsafe, 0,
            "the reserve, not the pool's own runway, blocks the draw"
        );
    }

    #[test]
    fn draw_and_reserve_latches_active_google_account_across_scopes_roles_and_rollover() {
        use crate::profile_scheduler::{CandidateQuota, Placement};
        use crate::weekly_reserve::{
            CrossRoleReservePlan, PoolIdentity, PoolReserveAllocation, ProtectedGroupKey,
            ReserveSolveStatus, RoleReserveMembership,
        };
        use mj_core::config::HarnessKind;

        let now = 1_000_000;
        let ranking = crate::power_ranking::PowerRankingSnapshot::baseline();
        let store = QuotaTelemetryStore::new();
        let pool1 = PoolIdentity {
            account_key: "acct:agy-1".into(),
            model_scope: Some("gemini,!argon".into()),
        };
        let pool2 = PoolIdentity {
            account_key: "acct:agy-2".into(),
            model_scope: Some("gemini,!argon".into()),
        };
        let reviewer_group: ProtectedGroupKey = BTreeSet::from([pool1.clone(), pool2.clone()]);
        let mut plan = CrossRoleReservePlan {
            computed_at_epoch_seconds: now,
            status: ReserveSolveStatus::Solved {
                pivots: 1,
                solve_micros: 1,
            },
            ..Default::default()
        };
        plan.role_membership
            .insert("subtle".into(), RoleReserveMembership::Flexible);
        plan.reviewer_leg_membership.insert(
            "gemini-4-neon".into(),
            RoleReserveMembership::Protected(reviewer_group.clone()),
        );
        plan.profile_to_pool.insert(
            ("agy-1".into(), Some("gemini,!argon".into())),
            pool1.clone(),
        );
        plan.profile_to_pool.insert(
            ("agy-2".into(), Some("gemini,!argon".into())),
            pool2.clone(),
        );
        plan.pools.insert(pool1, PoolReserveAllocation::default());
        plan.pools.insert(
            pool2,
            PoolReserveAllocation {
                total_reserved_pct: 40.0,
                by_group_pct: BTreeMap::from([(reviewer_group, 40.0)]),
            },
        );
        install_reserve_plan(&store, plan);

        let agy_window = |rem: u8, reset: i64, scope: &str| crate::quota::QuotaWindow {
            label: "Week".into(),
            remaining_percent: Some(rem),
            duration_seconds: Some(7 * 86_400),
            model_scope: Some(scope.into()),
            used: None,
            limit: None,
            resets: None,
            resets_at_epoch_seconds: Some(reset),
        };
        let make_agy =
            |id: &str, model: &str, gem_rem: u8, gem_reset: i64, cl_rem: u8, cl_reset: i64| {
                draw_candidate(
                    id,
                    HarnessKind::Antigravity,
                    model,
                    CandidateQuota::Subscription {
                        monthly_price_usd: Some(200),
                        windows: vec![
                            agy_window(gem_rem, gem_reset, "gemini,!argon"),
                            agy_window(cl_rem, cl_reset, "claude,gpt"),
                        ],
                        paid_credits: None,
                        refreshed_at_epoch_seconds: now as u64,
                    },
                )
            };

        // 1. Cold start: both subs are at 100%, agy-2's earliest reset is sooner,
        //    so Draw 1 picks agy-2 and latches `active_google_account`.
        let mut draw1 = vec![
            make_agy(
                "agy-1",
                "gemini-4-neon",
                100,
                now + 5 * 86_400,
                100,
                now + 3 * 86_400,
            ),
            make_agy(
                "agy-2",
                "gemini-4-neon",
                100,
                now + 2 * 86_400,
                100,
                now + 6 * 86_400,
            ),
        ];
        let r1 = store
            .draw_and_reserve(
                &mut draw1,
                Placement::Child,
                Some("reviewer"),
                None,
                ranking,
                now,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(draw1[0].profile_id, "agy-2");
        assert_eq!(
            store.snapshot().active_google_profile.as_deref(),
            Some("agy-2")
        );

        // 2. Immediate cross-scope draw (Claude, 1s later before any quota poll)
        //    stays on latched agy-2 even though agy-1's Claude window resets sooner.
        let mut draw2 = vec![
            make_agy(
                "agy-1",
                "claude-opus-5-5",
                100,
                now + 5 * 86_400,
                100,
                now + 3 * 86_400,
            ),
            make_agy(
                "agy-2",
                "claude-opus-5-5",
                100,
                now + 2 * 86_400,
                100,
                now + 6 * 86_400,
            ),
        ];
        let r2 = store
            .draw_and_reserve(
                &mut draw2,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                now + 1,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(draw2[0].profile_id, "agy-2");
        r1.commit(None);
        r2.commit(None);

        // 3. When latched agy-2 drops into its cross-role reserve (35% < 40%),
        //    subtle spills to paid dsh without opening untouched agy-1 or
        //    clearing the latch on agy-2.
        let mut draw3 = vec![
            make_agy(
                "agy-1",
                "gemini-4-neon",
                100,
                now + 5 * 86_400,
                100,
                now + 5 * 86_400,
            ),
            make_agy(
                "agy-2",
                "gemini-4-neon",
                35,
                now + 2 * 86_400,
                100,
                now + 6 * 86_400,
            ),
            draw_candidate(
                "dsh",
                HarnessKind::Dsh,
                "gemini-4-neon",
                CandidateQuota::UsagePriced,
            ),
        ];
        let r3 = store
            .draw_and_reserve(
                &mut draw3,
                Placement::Child,
                Some("subtle"),
                None,
                ranking,
                now + 2,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(draw3[0].profile_id, "dsh");
        assert_eq!(
            store.snapshot().active_google_profile.as_deref(),
            Some("agy-2")
        );
        r3.commit(None);

        // 3b. A candidate subset that omits active agy-2 while projections
        //     still show agy-2 has usable quota serves from agy-1 without
        //     overwriting the committed latch on agy-2.
        store
            .inner
            .write()
            .unwrap()
            .projections
            .push(StampedQuotaProjection {
                cache_identity: "id-agy-2".into(),
                refreshed_at_epoch_seconds: now as u64,
                projection: mj_core::usage::ProfileQuotaProjection {
                    profile_id: "agy-2".into(),
                    window_label: "Week".into(),
                    is_short_window: false,
                    is_weekly_window: Some(true),
                    remaining_percent: 80,
                    resets_at_epoch_seconds: Some(now + 2 * 86_400),
                    observed_pct_per_hour: None,
                    sustainable_pct_per_hour: None,
                    pace_ratio: None,
                    projected_exhaustion_epoch_seconds: None,
                    reserved_percent: None,
                },
            });
        let mut subset_draw = vec![make_agy(
            "agy-1",
            "gemini-4-neon",
            100,
            now + 5 * 86_400,
            100,
            now + 5 * 86_400,
        )];
        let r_sub = store
            .draw_and_reserve(
                &mut subset_draw,
                Placement::Child,
                Some("reviewer"),
                None,
                ranking,
                now + 2,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(subset_draw[0].profile_id, "agy-1");
        r_sub.commit(None);
        assert_eq!(
            store.snapshot().active_google_profile.as_deref(),
            Some("agy-2"),
            "a subset draw omitting a still-live active Google account must preserve the latch"
        );

        // 3c. An abandoned (dropped without commit) rollover reservation must
        //     roll back the provisional latch to the last committed account.
        let mut abandoned_draw = vec![
            make_agy(
                "agy-1",
                "gemini-4-neon",
                100,
                now + 5 * 86_400,
                100,
                now + 5 * 86_400,
            ),
            make_agy(
                "agy-2",
                "gemini-4-neon",
                1,
                now + 2 * 86_400,
                100,
                now + 6 * 86_400,
            ),
        ];
        let r_abandoned = store
            .draw_and_reserve(
                &mut abandoned_draw,
                Placement::Child,
                Some("reviewer"),
                None,
                ranking,
                now + 3,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(abandoned_draw[0].profile_id, "agy-1");
        assert_eq!(
            store.snapshot().active_google_profile.as_deref(),
            Some("agy-1"),
            "concurrent draws see the in-flight rollover while pending"
        );
        drop(r_abandoned);
        assert_eq!(
            store.snapshot().active_google_profile.as_deref(),
            Some("agy-2"),
            "dropping an uncommitted reservation must restore the last committed account"
        );

        // 4. Once agy-2 hits the 1% floor and commits, draws roll over to agy-1 and latch it.
        let mut draw4 = vec![
            make_agy(
                "agy-1",
                "gemini-4-neon",
                100,
                now + 5 * 86_400,
                100,
                now + 5 * 86_400,
            ),
            make_agy(
                "agy-2",
                "gemini-4-neon",
                1,
                now + 2 * 86_400,
                100,
                now + 6 * 86_400,
            ),
        ];
        let r4 = store
            .draw_and_reserve(
                &mut draw4,
                Placement::Child,
                Some("reviewer"),
                None,
                ranking,
                now + 3,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(draw4[0].profile_id, "agy-1");
        assert_eq!(
            store.snapshot().active_google_profile.as_deref(),
            Some("agy-1")
        );
        r4.commit(None);

        // 5. After agy-2 resets back to 100%, draws remain locked on agy-1.
        let mut draw5 = vec![
            make_agy(
                "agy-1",
                "gemini-4-neon",
                60,
                now + 5 * 86_400,
                100,
                now + 5 * 86_400,
            ),
            make_agy(
                "agy-2",
                "gemini-4-neon",
                100,
                now + 7 * 86_400,
                100,
                now + 7 * 86_400,
            ),
        ];
        let r5 = store
            .draw_and_reserve(
                &mut draw5,
                Placement::Child,
                Some("reviewer"),
                None,
                ranking,
                now + 4,
            )
            .unwrap()
            .expect("reservation");
        assert_eq!(draw5[0].profile_id, "agy-1");
        r5.commit(None);
    }
}
