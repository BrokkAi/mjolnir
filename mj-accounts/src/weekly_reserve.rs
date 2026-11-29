//! Cross-role weekly quota reservation: the Milestone 1 measurement
//! foundation. This module calibrates empirical weekly subscription budgets
//! from measured `quota_history` consumption paired with priced
//! `session_turn_usage` API-USD, computes uncensored hourly group demand
//! rates from the rolling bucket cache, and defines the core plan types the
//! Milestone 2 reserve solver fills in.

use std::collections::{BTreeMap, BTreeSet};

use mj_client::quota::{PaidCredits, ProfileQuota, QuotaBilling};
use mj_core::acp::SessionConfigChoice;
use mj_core::config::{HarnessKind, model_matches_scope};
use mj_core::model_catalog::{self, ModelOffer};
use mj_core::usage::{HOUR_MS, hour_start_ms};

use crate::database::HourlyRoleDemandBucket;
use crate::power_ranking::PowerRankingSnapshot;
use crate::profile_scheduler::RESERVE_FLOOR_PCT;
use crate::quota_telemetry::effective_weekly_budget_usd;

/// A unique physical weekly subscription allowance: one real provider account
/// plus an optional model-scoped window (such as Antigravity's scoped weekly
/// buckets).
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub struct PoolIdentity {
    /// Hashed provider account id, or a coalesced reset/reading key, else the
    /// profile id when the account cannot be identified.
    pub account_key: String,
    pub model_scope: Option<String>,
}

/// The exact sorted set of pools a protected role (or merged group of
/// protected roles) is eligible to draw from.
pub type ProtectedGroupKey = BTreeSet<PoolIdentity>;

/// Whether a role has a paid fallback (flexible, steered away from reserved
/// quota) or is subscription-only (protected, drawing against its own
/// reserved share). Decided once at telemetry refresh, never from a draw's
/// surviving candidates.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub enum RoleReserveMembership {
    Flexible,
    Protected(ProtectedGroupKey),
}

/// The quota reserved on one pool, in weekly percentage points, split by the
/// protected group it was reserved for.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct PoolReserveAllocation {
    pub total_reserved_pct: f64,
    pub by_group_pct: BTreeMap<ProtectedGroupKey, f64>,
}

#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub enum ReserveSolveStatus {
    #[default]
    SkippedNoProtectedDemand,
    Solved {
        pivots: usize,
        solve_micros: u64,
    },
    Failed {
        reason: String,
    },
}

/// The refresh-time cross-role reserve plan the draw path consults. Produced
/// outside the telemetry write lock and swapped in atomically.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct CrossRoleReservePlan {
    pub computed_at_epoch_seconds: i64,
    pub safety_factor_k: f64,
    pub status: ReserveSolveStatus,
    pub profile_to_pool: BTreeMap<(String, Option<String>), PoolIdentity>,
    pub role_membership: BTreeMap<String, RoleReserveMembership>,
    pub reviewer_leg_membership: BTreeMap<String, RoleReserveMembership>,
    /// The synthetic membership of each active pinned session, keyed by
    /// session id. A draw for that session uses it before its role's entry so
    /// a Move onto a peer stays inside the session's own pinned reserve.
    pub pinned_session_membership: BTreeMap<String, RoleReserveMembership>,
    pub pools: BTreeMap<PoolIdentity, PoolReserveAllocation>,
    pub empirical_budgets: BTreeMap<(String, Option<u32>), f64>,
    pub connected_shortfalls_usd: Vec<(Vec<ProtectedGroupKey>, f64)>,
}

impl CrossRoleReservePlan {
    /// The reserve a draw must leave untouched on `pool`. A flexible caller
    /// respects every group's reserve; a protected caller may draw against
    /// its own group's share but respects every other group's.
    pub fn reserve_against(&self, pool: &PoolIdentity, caller: &RoleReserveMembership) -> f64 {
        let Some(allocation) = self.pools.get(pool) else {
            return 0.0;
        };
        match caller {
            RoleReserveMembership::Flexible => allocation.total_reserved_pct,
            RoleReserveMembership::Protected(group) => (allocation.total_reserved_pct
                - allocation.by_group_pct.get(group).copied().unwrap_or(0.0))
            .max(0.0),
        }
    }

    /// The physical pool one profile's `(profile_id, model_scope)` window
    /// belongs to, as resolved at refresh. `None` means the profile has no
    /// mapped weekly pool and carries no reserve.
    pub fn pool_identity_for_profile(
        &self,
        profile_id: &str,
        model_scope: Option<&str>,
    ) -> Option<PoolIdentity> {
        self.profile_to_pool
            .get(&(profile_id.to_owned(), model_scope.map(str::to_owned)))
            .cloned()
    }

    /// Every profile whose window belongs to the same physical pool as
    /// `profile_id`, sorted and deduplicated. A profile with no mapped pool
    /// stands alone, so callers can always sum its placements.
    pub fn pool_member_profiles<'a>(
        &'a self,
        profile_id: &'a str,
        model_scope: Option<&str>,
    ) -> Vec<&'a str> {
        let Some(pool) = self
            .profile_to_pool
            .get(&(profile_id.to_owned(), model_scope.map(str::to_owned)))
        else {
            return vec![profile_id];
        };
        let mut members: Vec<&str> = self
            .profile_to_pool
            .iter()
            .filter(|(_, member_pool)| *member_pool == pool)
            .map(|((member, _), _)| member.as_str())
            .collect();
        members.sort_unstable();
        members.dedup();
        members
    }
}

/// The rolling reservation horizon: one weekly allowance cycle.
pub const HORIZON_HOURS: f64 = 168.0;

/// Safety multiplier on measured protected demand, locked from the Milestone
/// 1 stationary multi-day P80–P85 actual-over-forecast measurement. Applied
/// per group as `k_eff(G)` (see [`build_cross_role_reserve_plan`]).
pub const DEFAULT_SAFETY_FACTOR_K: f64 = 1.50;

/// Two same-harness weekly readings whose reset epochs differ by at most this
/// many seconds (provider jitter) and whose remaining percentages agree are
/// treated as one physical account when no stable account id is exposed.
pub const COALESCE_RESET_TOLERANCE_SECONDS: i64 = 120;
/// See [`COALESCE_RESET_TOLERANCE_SECONDS`]; in percentage points.
pub const COALESCE_REMAINING_TOLERANCE_PCT: f64 = 0.5;

/// Hard bound on total simplex pivots across both stages of one solve, set
/// from measurement rather than guesswork. Measured on 2026-11-28 by this
/// module's benchmarks (`seventeen_pool_real_topology_benchmark` and
/// `randomized_stress_benchmark`): the real 17-pool production topology
/// solves in 120 pivots, and the worst of 1,000 deterministic randomized
/// instances (5–17 pools, 1–5 overlapping groups) takes 707 pivots. The cap
/// carries ~28x headroom over that observed maximum; cycling is already
/// impossible once the Bland fallback engages.
pub const MAX_SIMPLEX_PIVOTS: usize = 20_000;

/// After this many consecutive degenerate pivots the entering-variable rule
/// switches from Dantzig's most-negative reduced cost to Bland's smallest
/// index, which cannot cycle.
const DEGENERATE_BLAND_THRESHOLD: usize = 16;

/// A configured model choice for one role. `harness` is `None` when the
/// choice may run on any harness that offers the model, so every eligible
/// pool participates in classification and paid-fallback checks. `effort` is
/// the configured effort a profile must be known to serve, when one is set.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ReserveRoleChoice {
    pub harness: Option<HarnessKind>,
    pub model: String,
    pub effort: Option<String>,
}

/// One configured role and its ordered choices. `reviewer` carries one choice
/// per configured reviewer leg.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ReserveRoleInput {
    pub role: String,
    pub choices: Vec<ReserveRoleChoice>,
}

/// One enabled profile with its advertised models and latest quota report,
/// as far as reserve planning reads it.
#[derive(Debug, Clone, PartialEq)]
pub struct ReserveProfileInput {
    pub profile_id: String,
    pub harness: HarnessKind,
    pub may_consume_credits: bool,
    /// Advertised model choices from profile discovery, preserving launch
    /// values and display names so aliases resolve through `model_catalog`.
    pub models: Vec<SessionConfigChoice>,
    /// Known effort values keyed by launch value. An absent value means the
    /// profile's efforts for that model are unknown; an empty vec means a
    /// completed discovery found none.
    pub model_efforts: BTreeMap<String, Vec<String>>,
    /// The latest quota report, when the daemon has one.
    pub report: Option<ProfileQuota>,
}

/// One physical subscription account's weekly allowance as the LP sees it:
/// merged across every configured profile that shares the login.
#[derive(Debug, Clone, PartialEq)]
pub struct PhysicalPool {
    pub identity: PoolIdentity,
    /// The configured profiles sharing this account, sorted.
    pub member_profiles: Vec<String>,
    pub harness: HarnessKind,
    /// Union of the member profiles' advertised choices, deduplicated by
    /// `(value, name)`.
    pub models: Vec<SessionConfigChoice>,
    pub monthly_price_usd: Option<u32>,
    /// Hours until the weekly reset, cycle-aligned into `(0, 168]`.
    pub reset_hours: f64,
    /// Whether the reset time came from a real provider reading (so the
    /// post-reset refill is credited), as opposed to an undated window.
    pub has_known_future_reset: bool,
    /// Remaining percentage of the current cycle, with elapsed resets
    /// accounted as a fresh 100%.
    pub remaining_pct: f64,
}

/// The physical-pool view of the configured profiles: one pool per real
/// account, plus the `(profile_id, model_scope) -> PoolIdentity` map the draw
/// path and demand attribution share.
#[derive(Debug, Clone, Default)]
pub struct PhysicalPoolResolution {
    pub pools: Vec<PhysicalPool>,
    pub profile_to_pool: BTreeMap<(String, Option<String>), PoolIdentity>,
}

/// A window's remaining percentage from either representation the provider
/// reports.
fn window_remaining_pct(window: &mj_client::quota::QuotaWindow) -> Option<f64> {
    if let (Some(used), Some(limit)) = (window.used, window.limit)
        && limit > 0
    {
        let remaining = limit.saturating_sub(used);
        return Some((100.0 * remaining as f64 / limit as f64).clamp(0.0, 100.0));
    }
    window.remaining_percent.map(f64::from)
}

/// One profile's weekly reading before physical-account merging.
struct PoolReading {
    profile_id: String,
    model_scope: Option<String>,
    harness: HarnessKind,
    identity_hash: Option<String>,
    /// Cycle-aligned remaining percentage: a window whose reset already passed
    /// reads as a fresh 100%, exactly as `profile_scheduler`'s
    /// `evaluate_applying_windows` treats elapsed resets. Coalescing compares
    /// this value, since profiles sharing a login reset together.
    remaining_pct: f64,
    resets_at: Option<i64>,
    reset_hours: f64,
    has_known_future_reset: bool,
    monthly_price_usd: Option<u32>,
    models: Vec<SessionConfigChoice>,
}

/// Map every enabled subscription profile's `(profile_id, model_scope)` with
/// a known `WindowKind::Long` weekly reading to a physical pool. Profiles
/// sharing a provider login (via `account_identity_hash`, or the same-harness
/// reset/reading coalescing fallback when the harness exposes no stable id)
/// collapse into ONE pool so capacity and refills are never double-counted.
/// Windows with unknown remaining supply are excluded from the returned
/// `pools` (they contribute no LP capacity) but still map to an identity so
/// the draw path resolves them consistently.
pub fn resolve_physical_pools(
    profiles: &[ReserveProfileInput],
    now_seconds: i64,
) -> PhysicalPoolResolution {
    let mut readings: Vec<PoolReading> = Vec::new();
    let mut unknown: Vec<(String, Option<String>, HarnessKind, Option<String>)> = Vec::new();
    let mut seen: BTreeSet<(String, Option<String>)> = BTreeSet::new();
    for profile in profiles {
        let Some(report) = profile.report.as_ref() else {
            continue;
        };
        if report.billing_class() != QuotaBilling::Subscription {
            continue;
        }
        for window in &report.windows {
            if crate::quota_telemetry::WindowKind::from_window(window)
                != crate::quota_telemetry::WindowKind::Long
                || !window.is_weekly_or_longer()
            {
                continue;
            }
            let key = (profile.profile_id.clone(), window.model_scope.clone());
            if !seen.insert(key.clone()) {
                continue;
            }
            let Some(remaining_pct) = window_remaining_pct(window) else {
                unknown.push((
                    profile.profile_id.clone(),
                    window.model_scope.clone(),
                    profile.harness,
                    report.account_identity_hash.clone(),
                ));
                continue;
            };
            let reset = window.resets_at_epoch_seconds;
            let (reset_hours, has_known_future_reset, remaining_pct) = match reset {
                Some(reset) if reset > now_seconds => {
                    let hours = (reset - now_seconds) as f64 / 3600.0;
                    (hours.clamp(0.0, HORIZON_HOURS), true, remaining_pct)
                }
                Some(reset) => {
                    // Elapsed reset: cycle-align into `(0, 168]` exactly like
                    // `profile_scheduler.rs`'s elapsed-reset branch. A window
                    // stale past one full duration keeps the full horizon as
                    // its time left; the scheduler never extrapolates further
                    // unobserved resets, and neither does the reserve.
                    let duration = window
                        .duration_seconds
                        .filter(|d| *d > 0)
                        .unwrap_or(604_800);
                    let next_reset = reset.saturating_add(duration);
                    let hours = if now_seconds < next_reset {
                        (next_reset - now_seconds) as f64 / 3600.0
                    } else {
                        HORIZON_HOURS
                    };
                    (hours.clamp(0.0, HORIZON_HOURS), true, 100.0)
                }
                None => (HORIZON_HOURS, false, remaining_pct),
            };
            readings.push(PoolReading {
                profile_id: profile.profile_id.clone(),
                model_scope: window.model_scope.clone(),
                harness: profile.harness,
                identity_hash: report.account_identity_hash.clone(),
                remaining_pct,
                resets_at: reset,
                reset_hours,
                has_known_future_reset,
                monthly_price_usd: report.monthly_price_usd,
                models: profile.models.clone(),
            });
        }
    }

    // Fallback coalescing: union-find over readings without a stable account
    // id, linking same-harness, same-scope readings whose resets agree within
    // the provider jitter tolerance and whose remaining percentages match.
    let n = readings.len();
    let mut parent: Vec<usize> = (0..n).collect();
    fn find(parent: &mut [usize], mut x: usize) -> usize {
        while parent[x] != x {
            parent[x] = parent[parent[x]];
            x = parent[x];
        }
        x
    }
    for a in 0..n {
        if readings[a].identity_hash.is_some() {
            continue;
        }
        for b in (a + 1)..n {
            if readings[b].identity_hash.is_some() {
                continue;
            }
            let (ra, rb) = (&readings[a], &readings[b]);
            let agree = ra.harness == rb.harness
                && ra.model_scope == rb.model_scope
                && match (ra.resets_at, rb.resets_at) {
                    (Some(sa), Some(sb)) => (sa - sb).abs() <= COALESCE_RESET_TOLERANCE_SECONDS,
                    _ => false,
                }
                && (ra.remaining_pct - rb.remaining_pct).abs() <= COALESCE_REMAINING_TOLERANCE_PCT;
            if agree {
                let (fa, fb) = (find(&mut parent, a), find(&mut parent, b));
                if fa != fb {
                    parent[fa.max(fb)] = fa.min(fb);
                }
            }
        }
    }

    let mut resolution = PhysicalPoolResolution::default();
    let mut pool_index: BTreeMap<(String, Option<String>), usize> = BTreeMap::new();
    // The canonical member of a coalesced class is its minimum profile id, so
    // the coalesced key is stable across refreshes.
    let mut canonical_of_class: BTreeMap<usize, String> = BTreeMap::new();
    for (index, reading) in readings.iter().enumerate() {
        let root = find(&mut parent, index);
        let entry = canonical_of_class
            .entry(root)
            .or_insert_with(|| reading.profile_id.clone());
        if reading.profile_id < *entry {
            *entry = reading.profile_id.clone();
        }
    }
    for (index, reading) in readings.iter().enumerate() {
        let account_key = match &reading.identity_hash {
            Some(hash) => format!("acct:{hash}"),
            None => {
                let root = find(&mut parent, index);
                let class_size = (0..n)
                    .filter(|&other| find(&mut parent, other) == root)
                    .count();
                if class_size > 1 {
                    format!(
                        "coalesced:{:?}:{}",
                        reading.harness,
                        canonical_of_class
                            .get(&root)
                            .cloned()
                            .unwrap_or_else(|| reading.profile_id.clone())
                    )
                } else {
                    format!("profile:{}", reading.profile_id)
                }
            }
        };
        let identity = PoolIdentity {
            account_key: account_key.clone(),
            model_scope: reading.model_scope.clone(),
        };
        resolution.profile_to_pool.insert(
            (reading.profile_id.clone(), reading.model_scope.clone()),
            identity.clone(),
        );
        let slot = pool_index.entry((account_key, reading.model_scope.clone()));
        let pool_index_value = *slot.or_insert_with(|| {
            resolution.pools.push(PhysicalPool {
                identity,
                member_profiles: Vec::new(),
                harness: reading.harness,
                models: Vec::new(),
                monthly_price_usd: reading.monthly_price_usd,
                reset_hours: reading.reset_hours,
                has_known_future_reset: reading.has_known_future_reset,
                remaining_pct: reading.remaining_pct,
            });
            resolution.pools.len() - 1
        });
        let pool = &mut resolution.pools[pool_index_value];
        pool.member_profiles.push(reading.profile_id.clone());
        for model in &reading.models {
            if !pool
                .models
                .iter()
                .any(|existing| existing.value == model.value && existing.name == model.name)
            {
                pool.models.push(model.clone());
            }
        }
        // The canonical (minimum) member profile's reading decides the pool's
        // capacity figures; members of one physical account report the same
        // allowance, so any member would do, but the minimum keeps refreshes
        // deterministic.
        if reading.profile_id
            == pool
                .member_profiles
                .iter()
                .min()
                .cloned()
                .unwrap_or_default()
        {
            pool.reset_hours = reading.reset_hours;
            pool.has_known_future_reset = reading.has_known_future_reset;
            pool.remaining_pct = reading.remaining_pct;
            pool.monthly_price_usd = reading.monthly_price_usd;
        }
    }
    for pool in &mut resolution.pools {
        pool.member_profiles.sort();
        pool.models.sort_by(|a, b| {
            (a.value.as_str(), a.name.as_str()).cmp(&(b.value.as_str(), b.name.as_str()))
        });
    }
    // Unknown-supply windows still resolve to an identity (the hashed account
    // when known, else the profile itself) without entering the LP pools.
    for (profile_id, model_scope, _harness, identity_hash) in unknown {
        let account_key = match identity_hash {
            Some(hash) => format!("acct:{hash}"),
            None => format!("profile:{profile_id}"),
        };
        resolution
            .profile_to_pool
            .entry((profile_id, model_scope.clone()))
            .or_insert(PoolIdentity {
                account_key,
                model_scope,
            });
    }
    resolution
}

/// One physical account's measured weekly consumption over the 7-day
/// coverage window, paired with the API-USD its completed turns price to.
#[derive(Debug, Clone, PartialEq)]
pub struct EmpiricalBudgetInput {
    pub provider_name: String,
    pub monthly_price_usd: Option<u32>,
    /// Weekly percentage points consumed over the covered window.
    pub consumed_pct: f64,
    pub priced_usd: f64,
    pub priced_turns: u64,
    pub unpriced_turns: u64,
}

/// The pooled empirical weekly budget of one `(provider, plan_price)` group:
/// the API-USD one account buys with 100% of its weekly allowance.
#[derive(Debug, Clone, PartialEq)]
pub struct EmpiricalBudgetCalibration {
    pub accounts: usize,
    pub consumed_pct: f64,
    pub priced_usd: f64,
    pub adjusted_usd: f64,
    pub priced_turn_coverage: f64,
    pub empirical_weekly_budget_usd: f64,
}

/// Below this many pooled weekly percentage points the consumption-to-USD
/// ratio is too noisy to calibrate from, and the group falls back to the
/// static `power_ranking` weekly budget.
pub const EMPIRICAL_MIN_CONSUMED_PCT: f64 = 20.0;

/// Pool every physical account's measured weekly consumption and priced
/// API-USD across accounts sharing `(provider_name, monthly_price_usd)`. A
/// group calibrates only with at least 20 pooled percentage points consumed,
/// positive priced USD, and at least 90% priced turns (scaled to all turns);
/// otherwise it is omitted so callers fall back to the `power_ranking`
/// weekly budget.
pub fn calibrate_empirical_weekly_budgets(
    inputs: &[EmpiricalBudgetInput],
) -> BTreeMap<(String, Option<u32>), EmpiricalBudgetCalibration> {
    #[derive(Default)]
    struct Pool {
        accounts: usize,
        consumed_pct: f64,
        priced_usd: f64,
        priced_turns: u64,
        unpriced_turns: u64,
    }
    let mut pools: BTreeMap<(String, Option<u32>), Pool> = BTreeMap::new();
    for input in inputs {
        let pool = pools
            .entry((input.provider_name.clone(), input.monthly_price_usd))
            .or_default();
        pool.accounts += 1;
        pool.consumed_pct += input.consumed_pct;
        pool.priced_usd += input.priced_usd;
        pool.priced_turns += input.priced_turns;
        pool.unpriced_turns += input.unpriced_turns;
    }
    let mut calibrations = BTreeMap::new();
    for (key, pool) in pools {
        let total_turns = pool.priced_turns.saturating_add(pool.unpriced_turns);
        let covered = pool.priced_turns.saturating_mul(10) >= total_turns.saturating_mul(9);
        if pool.consumed_pct < EMPIRICAL_MIN_CONSUMED_PCT
            || pool.priced_usd <= 0.0
            || pool.priced_turns == 0
            || !covered
        {
            continue;
        }
        let adjusted_usd = pool.priced_usd * (total_turns as f64 / pool.priced_turns as f64);
        let budget = adjusted_usd / (pool.consumed_pct / 100.0);
        if !(budget.is_finite() && budget > 0.0) {
            continue;
        }
        calibrations.insert(
            key,
            EmpiricalBudgetCalibration {
                accounts: pool.accounts,
                consumed_pct: pool.consumed_pct,
                priced_usd: pool.priced_usd,
                adjusted_usd,
                priced_turn_coverage: pool.priced_turns as f64 / total_turns.max(1) as f64,
                empirical_weekly_budget_usd: budget,
            },
        );
    }
    calibrations
}

/// Fewer uncensored hours than this makes a window's censored-hour exclusion
/// unreliable, so the rate falls back to the full window.
pub const UNCENSORED_MIN_HOURS_24H: usize = 6;
/// See [`UNCENSORED_MIN_HOURS_24H`]; the 7-day window needs a fuller day.
pub const UNCENSORED_MIN_HOURS_7D: usize = 24;

/// A protected group's measured hourly demand in API-USD over the trailing
/// 24 hours and 7 days, excluding censored hours (in which every pool of the
/// group sat at 0% remaining, so observed demand reflects starvation rather
/// than the true arrival rate).
#[derive(Debug, Clone, Copy, PartialEq)]
pub struct GroupDemandRates {
    pub rate_24h: f64,
    pub rate_7d: f64,
    pub uncensored_hours_24h: usize,
    pub uncensored_hours_7d: usize,
    /// The window had too few uncensored hours, so the rate uses the full
    /// window, censored hours included.
    pub censored_fallback_24h: bool,
    pub censored_fallback_7d: bool,
}

/// Price a window's turns: at or above 90% priced-turn coverage the priced
/// sample scales to all turns; below it unpriced turns price at the category
/// fallback mean instead of counting as zero.
fn coverage_adjusted_usd(
    priced_usd: f64,
    priced_turns: u64,
    unpriced_turns: u64,
    fallback_mean_turn_usd: f64,
) -> f64 {
    let total_turns = priced_turns.saturating_add(unpriced_turns);
    if total_turns == 0 {
        return 0.0;
    }
    if priced_turns.saturating_mul(10) >= total_turns.saturating_mul(9) {
        priced_usd * (total_turns as f64 / priced_turns as f64)
    } else {
        priced_usd + fallback_mean_turn_usd * unpriced_turns as f64
    }
}

/// Compute a protected group's uncensored hourly demand rates from its
/// hourly buckets. `censored_hours` holds the clock-hour starts in which all
/// of the group's pools were at 0% remaining; those hours are excluded from
/// both the demand sum and the hour denominator, unless that leaves too few
/// hours (6 for 24h, 24 for 7d), in which case the full window is used.
pub fn compute_uncensored_group_rates(
    buckets: &[HourlyRoleDemandBucket],
    censored_hours: &BTreeSet<i64>,
    now_ms: i64,
    fallback_mean_turn_usd: f64,
) -> GroupDemandRates {
    let current_hour = hour_start_ms(now_ms);
    let rate = |window_hours: i64, min_uncensored: usize| {
        let window_start = current_hour - (window_hours - 1) * HOUR_MS;
        let uncensored = (0..window_hours)
            .map(|n| window_start + n * HOUR_MS)
            .filter(|hour| !censored_hours.contains(hour))
            .count();
        let fallback = uncensored < min_uncensored;
        let mut priced_usd = 0.0;
        let mut priced_turns = 0u64;
        let mut unpriced_turns = 0u64;
        for bucket in buckets {
            if !(window_start..=current_hour).contains(&bucket.hour_start_ms) {
                continue;
            }
            if !fallback && censored_hours.contains(&bucket.hour_start_ms) {
                continue;
            }
            priced_usd += bucket.priced_usd;
            priced_turns += bucket.priced_turns;
            unpriced_turns += bucket.unpriced_turns;
        }
        let usd = coverage_adjusted_usd(
            priced_usd,
            priced_turns,
            unpriced_turns,
            fallback_mean_turn_usd,
        );
        let hours = if fallback {
            window_hours as usize
        } else {
            uncensored
        };
        (usd / hours as f64, uncensored, fallback)
    };
    let (rate_24h, uncensored_hours_24h, censored_fallback_24h) =
        rate(24, UNCENSORED_MIN_HOURS_24H);
    let (rate_7d, uncensored_hours_7d, censored_fallback_7d) = rate(168, UNCENSORED_MIN_HOURS_7D);
    GroupDemandRates {
        rate_24h,
        rate_7d,
        uncensored_hours_24h,
        uncensored_hours_7d,
        censored_fallback_24h,
        censored_fallback_7d,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn input(
        provider: &str,
        price: Option<u32>,
        consumed_pct: f64,
        priced_usd: f64,
        priced_turns: u64,
        unpriced_turns: u64,
    ) -> EmpiricalBudgetInput {
        EmpiricalBudgetInput {
            provider_name: provider.into(),
            monthly_price_usd: price,
            consumed_pct,
            priced_usd,
            priced_turns,
            unpriced_turns,
        }
    }

    fn bucket(
        hour_start_ms: i64,
        priced_usd: f64,
        priced_turns: u64,
        unpriced_turns: u64,
    ) -> HourlyRoleDemandBucket {
        HourlyRoleDemandBucket {
            hour_start_ms,
            profile_id: Some("codex".into()),
            role: "reviewer".into(),
            model: Some("gpt-6.2-sol".into()),
            pinned_session_id: None,
            priced_usd,
            priced_turns,
            unpriced_turns,
        }
    }

    #[test]
    fn empirical_budgets_pool_accounts_and_enforce_floors() {
        // Two same-tier accounts pool: 20 pooled points at exactly the floor,
        // 190 of 200 turns priced (95% coverage) scales the priced sample.
        let calibrations = calibrate_empirical_weekly_budgets(&[
            input("openai", Some(200), 12.0, 540.0, 90, 10),
            input("openai", Some(200), 8.0, 400.0, 100, 0),
            // A different plan price pools separately and misses the 20-point
            // floor, so it is omitted.
            input("openai", Some(500), 19.9, 900.0, 100, 0),
            // Below 90% priced turns: omitted, falls back to power_ranking.
            input("google", None, 50.0, 100.0, 50, 50),
            // No priced USD at all: omitted.
            input("xai", None, 30.0, 0.0, 10, 0),
        ]);
        assert_eq!(calibrations.len(), 1);
        let pooled = &calibrations[&("openai".to_owned(), Some(200))];
        assert_eq!(pooled.accounts, 2);
        assert_eq!(pooled.consumed_pct, 20.0);
        assert_eq!(pooled.priced_usd, 940.0);
        let adjusted = 940.0 * (200.0 / 190.0);
        assert!((pooled.adjusted_usd - adjusted).abs() < 1e-9);
        assert!((pooled.priced_turn_coverage - 0.95).abs() < 1e-9);
        assert!((pooled.empirical_weekly_budget_usd - adjusted / 0.20).abs() < 1e-9);
    }

    #[test]
    fn empirical_budgets_scale_at_exactly_ninety_percent_coverage() {
        // 9 of 10 turns priced is exactly the 90% floor: the priced sample
        // scales by total/priced rather than falling back.
        let calibrations =
            calibrate_empirical_weekly_budgets(&[input("moonshot", None, 25.0, 90.0, 9, 1)]);
        let pooled = &calibrations[&("moonshot".to_owned(), None)];
        assert!((pooled.adjusted_usd - 100.0).abs() < 1e-9);
        assert!((pooled.empirical_weekly_budget_usd - 400.0).abs() < 1e-9);
    }

    #[test]
    fn uncensored_rates_exclude_starved_hours() {
        let now_ms = HOUR_MS * 500_000;
        let current_hour = hour_start_ms(now_ms);
        let mut buckets = Vec::new();
        let mut censored = BTreeSet::new();
        // Last 24 hours: 10 live hours at $10, 14 starved hours at $100.
        for n in 0..24i64 {
            let hour = current_hour - n * HOUR_MS;
            if n < 10 {
                buckets.push(bucket(hour, 10.0, 1, 0));
            } else {
                buckets.push(bucket(hour, 100.0, 1, 0));
                censored.insert(hour);
            }
        }
        // Earlier in the week: $5 live hours, $50 starved hours.
        for n in 24..168i64 {
            let hour = current_hour - n * HOUR_MS;
            if n % 2 == 0 {
                buckets.push(bucket(hour, 5.0, 1, 0));
            } else {
                buckets.push(bucket(hour, 50.0, 1, 0));
                censored.insert(hour);
            }
        }
        let rates = compute_uncensored_group_rates(&buckets, &censored, now_ms, 1.0);
        assert_eq!(rates.uncensored_hours_24h, 10);
        assert!(!rates.censored_fallback_24h);
        // Starved hours neither add their $100 demand nor count in the
        // denominator, so the rate stays the true $10 per live hour.
        assert!((rates.rate_24h - 10.0).abs() < 1e-9);
        assert_eq!(rates.uncensored_hours_7d, 10 + 72);
        assert!(!rates.censored_fallback_7d);
        let expected_7d = (10.0 * 10.0 + 72.0 * 5.0) / 82.0;
        assert!((rates.rate_7d - expected_7d).abs() < 1e-9);
    }

    #[test]
    fn uncensored_rates_fall_back_to_full_window_when_mostly_starved() {
        let now_ms = HOUR_MS * 500_000;
        let current_hour = hour_start_ms(now_ms);
        let mut buckets = Vec::new();
        let mut censored = BTreeSet::new();
        for n in 0..24i64 {
            let hour = current_hour - n * HOUR_MS;
            if n < 4 {
                // Only 4 live hours: below the 6-hour floor for the 24h rate.
                buckets.push(bucket(hour, 12.0, 1, 0));
            } else {
                buckets.push(bucket(hour, 60.0, 1, 0));
                censored.insert(hour);
            }
        }
        let rates = compute_uncensored_group_rates(&buckets, &censored, now_ms, 1.0);
        assert_eq!(rates.uncensored_hours_24h, 4);
        assert!(rates.censored_fallback_24h);
        let expected = (4.0 * 12.0 + 20.0 * 60.0) / 24.0;
        assert!((rates.rate_24h - expected).abs() < 1e-9);
    }

    #[test]
    fn uncensored_rates_price_unpriced_turns_below_ninety_percent() {
        let now_ms = HOUR_MS * 500_000;
        let current_hour = hour_start_ms(now_ms);
        let buckets = (0..10i64)
            .map(|n| bucket(current_hour - n * HOUR_MS, 5.0, 5, 45))
            .collect::<Vec<_>>();
        let rates = compute_uncensored_group_rates(&buckets, &BTreeSet::new(), now_ms, 0.5);
        // 10% priced coverage: priced $5 + 45 unpriced turns at $0.50 each,
        // spread over the 24-hour and 168-hour windows.
        assert!((rates.rate_24h - 275.0 / 24.0).abs() < 1e-9);
        assert!((rates.rate_7d - 275.0 / 168.0).abs() < 1e-9);
    }

    #[test]
    fn uncensored_rates_scale_priced_sample_at_ninety_percent() {
        let now_ms = HOUR_MS * 500_000;
        let current_hour = hour_start_ms(now_ms);
        let buckets = (0..10i64)
            .map(|n| bucket(current_hour - n * HOUR_MS, 9.0, 9, 1))
            .collect::<Vec<_>>();
        let rates = compute_uncensored_group_rates(&buckets, &BTreeSet::new(), now_ms, 0.5);
        // 90% coverage: the $9 priced sample scales to all 10 turns ($10),
        // spread over the 24-hour window.
        assert!((rates.rate_24h - 100.0 / 24.0).abs() < 1e-9);
    }

    #[test]
    fn reserve_against_splits_caller_ownership() {
        let pool_a = PoolIdentity {
            account_key: "account-a".into(),
            model_scope: None,
        };
        let pool_b = PoolIdentity {
            account_key: "account-b".into(),
            model_scope: None,
        };
        let group: ProtectedGroupKey = BTreeSet::from([pool_a.clone(), pool_b.clone()]);
        let other_group: ProtectedGroupKey = BTreeSet::from([PoolIdentity {
            account_key: "account-c".into(),
            model_scope: None,
        }]);
        let mut plan = CrossRoleReservePlan::default();
        plan.pools.insert(
            pool_a.clone(),
            PoolReserveAllocation {
                total_reserved_pct: 30.0,
                by_group_pct: BTreeMap::from([(group.clone(), 12.0)]),
            },
        );
        assert_eq!(
            plan.reserve_against(&pool_a, &RoleReserveMembership::Flexible),
            30.0
        );
        assert_eq!(
            plan.reserve_against(&pool_a, &RoleReserveMembership::Protected(group)),
            18.0
        );
        assert_eq!(
            plan.reserve_against(
                &pool_a,
                &RoleReserveMembership::Protected(other_group.clone())
            ),
            30.0
        );
        assert_eq!(
            plan.reserve_against(&pool_b, &RoleReserveMembership::Flexible),
            0.0
        );
    }
}

/// One LP pool: a physical account's weekly allowance with its refill.
#[derive(Debug, Clone, PartialEq)]
pub struct ReserveLpPool {
    pub identity: PoolIdentity,
    /// Hours until the weekly reset, clamped to `[0, 168]`.
    pub reset_hours: f64,
    /// Current-cycle headroom in percentage points (remaining minus the 1%
    /// floor, floored at zero).
    pub current_cap: f64,
    /// Post-reset prorated refill in percentage points.
    pub next_cap: f64,
    /// Weekly percentage points one API-USD of demand burns on this pool.
    pub pct_per_usd: f64,
}

/// One LP group: a protected role (or merged roles) and the pools it may
/// draw from.
#[derive(Debug, Clone, PartialEq)]
pub struct ReserveLpGroup {
    pub key: ProtectedGroupKey,
    /// 1.0 for single-provider groups, 0.95 for multi-provider
    /// subscription-only groups (see the plan's Decision Log).
    pub priority_weight: f64,
    /// Indices into the pools slice this group may draw from.
    pub pool_indices: Vec<usize>,
}

/// What a solve produced. On `Failed` the allocations are always empty:
/// uncertified reserves are never published.
#[derive(Debug, Clone, Default)]
pub struct ReserveSolveOutcome {
    pub status: ReserveSolveStatus,
    pub allocations: BTreeMap<PoolIdentity, PoolReserveAllocation>,
    pub connected_shortfalls_usd: Vec<(Vec<ProtectedGroupKey>, f64)>,
    /// `(stage1, stage2)` maximum of the primal, dual and duality-gap
    /// residuals, for diagnostics and tests.
    pub certificate_residuals: Option<(f64, f64)>,
}

const LP_EPS: f64 = 1e-10;
/// Residual tolerance for the primal/dual/strong-duality certificate checked
/// after both stages. Any solve missing it is discarded.
const CERT_TOLERANCE: f64 = 1e-7;

fn pivot(tab: &mut [Vec<f64>], basis: &mut [usize], i: usize, j: usize) {
    let scale = tab[i][j];
    for v in &mut tab[i] {
        *v /= scale;
    }
    let row = tab[i].clone();
    for (k, r) in tab.iter_mut().enumerate() {
        if k == i {
            continue;
        }
        let q = r[j];
        if q.abs() > 1e-15 {
            for (a, b) in r.iter_mut().zip(row.iter()) {
                *a -= q * b;
            }
        }
    }
    basis[i] = j;
}

/// Run the primal simplex method over a tableau whose last row holds reduced
/// costs. Dantzig's most-negative reduced cost chooses the entering variable;
/// after [`DEGENERATE_BLAND_THRESHOLD`] consecutive degenerate pivots the rule
/// switches to Bland's smallest index, which terminates without cycling. The
/// leaving variable is always the smallest-basis-index row among ratio ties.
fn optimize(tab: &mut [Vec<f64>], basis: &mut [usize], pivots: &mut usize) -> Result<(), String> {
    let mut degenerate_streak = 0usize;
    let mut bland = false;
    loop {
        let width = tab[0].len();
        let objective = tab.last().expect("objective row");
        let entering = if bland {
            objective[..width - 1].iter().position(|v| *v < -LP_EPS)
        } else {
            objective[..width - 1]
                .iter()
                .enumerate()
                .filter(|(_, v)| **v < -LP_EPS)
                .min_by(|a, b| a.1.total_cmp(b.1))
                .map(|(j, _)| j)
        };
        let Some(j) = entering else {
            return Ok(());
        };
        let mut leaving: Option<(f64, usize, usize)> = None;
        for (i, row) in tab[..tab.len() - 1].iter().enumerate() {
            let a = row[j];
            if a > LP_EPS {
                let theta = row[width - 1] / a;
                let replace = match leaving {
                    None => true,
                    Some((best_theta, best_basis, _)) => {
                        theta < best_theta - 1e-12
                            || ((theta - best_theta).abs() <= 1e-12 && basis[i] < best_basis)
                    }
                };
                if replace {
                    leaving = Some((theta, basis[i], i));
                }
            }
        }
        let Some((theta, _, i)) = leaving else {
            return Err("simplex is unbounded".to_owned());
        };
        pivot(tab, basis, i, j);
        *pivots += 1;
        if *pivots >= MAX_SIMPLEX_PIVOTS {
            return Err(format!("simplex exceeded {MAX_SIMPLEX_PIVOTS} pivots"));
        }
        degenerate_streak = if theta <= 1e-12 {
            degenerate_streak + 1
        } else {
            0
        };
        if degenerate_streak >= DEGENERATE_BLAND_THRESHOLD {
            bland = true;
        }
    }
}

/// Write the negated objective `c` into the tableau's last row, canonicalized
/// against the current basis.
fn set_objective(tab: &mut [Vec<f64>], basis: &[usize], c: &[f64]) {
    let mut objective: Vec<f64> = c.iter().map(|v| -v).collect();
    objective.push(0.0);
    for (i, &j) in basis.iter().enumerate() {
        let q = objective[j];
        if q.abs() > 1e-15 {
            let row = tab[i].clone();
            for (a, b) in objective.iter_mut().zip(row.iter()) {
                *a -= q * b;
            }
        }
    }
    let last = tab.len() - 1;
    tab[last] = objective;
}

/// The primal/dual/strong-duality residuals of the current basis against the
/// original `max c.x, A.x <= b, x >= 0` formulation. `slack_cols` maps each
/// constraint row to its slack column, whose reduced cost is the dual value.
fn certificate(
    tab: &[Vec<f64>],
    basis: &[usize],
    a: &[Vec<f64>],
    b: &[f64],
    c: &[f64],
    n: usize,
    slack_cols: &[usize],
) -> Result<(Vec<f64>, f64), String> {
    let width = tab[0].len();
    let objective = &tab[tab.len() - 1];
    let mut x = vec![0.0; n];
    for (i, &j) in basis.iter().enumerate() {
        if j < n {
            x[j] = tab[i][width - 1];
        }
    }
    let y: Vec<f64> = slack_cols.iter().map(|&col| objective[col]).collect();
    let mut residual = 0.0f64;
    for v in &x {
        residual = residual.max(-*v);
    }
    for (row, bb) in a.iter().zip(b) {
        let lhs: f64 = row.iter().zip(x.iter()).map(|(a, v)| a * v).sum();
        residual = residual.max(lhs - bb);
    }
    for v in &y {
        residual = residual.max(-*v);
    }
    for (j, cj) in c.iter().enumerate() {
        let lhs: f64 = a.iter().zip(y.iter()).map(|(row, y)| row[j] * y).sum();
        residual = residual.max(cj - lhs);
    }
    let primal_obj: f64 = c.iter().zip(x.iter()).map(|(c, v)| c * v).sum();
    let dual_obj: f64 = b.iter().zip(y.iter()).map(|(b, v)| b * v).sum();
    residual = residual.max((primal_obj - dual_obj).abs());
    if !residual.is_finite() || !x.iter().all(|v| v.is_finite()) || !y.iter().all(|v| v.is_finite())
    {
        return Err("non-finite value in simplex certificate".to_owned());
    }
    if residual >= CERT_TOLERANCE {
        return Err(format!("simplex certificate residual {residual:e}"));
    }
    Ok((x, residual))
}

/// Solve the certified two-stage volume-over-horizon-with-refills LP, ported
/// from the reference prototype `.mj/agents/915d7fde717e2fae0af46e87ac627305/weekly_lp.py`.
///
/// Stage 1 maximizes priority-weighted served demand subject to per-interval
/// demand bounds and pre/post-reset pool capacities. Stage 2 warm-starts from
/// the Stage 1 basis, preserves its optimum, and minimizes the maximum
/// current-cycle pool utilization (with a 1e-4 sum-of-utilizations
/// tie-breaker) so reserves spread evenly across peer accounts. Both stages
/// are certified: primal feasibility, dual feasibility, and a strong-duality
/// gap below 1e-7, or the solve fails and publishes nothing.
///
/// `demand(group, t_start, t_end)` is the group's API-USD demand over one
/// horizon interval.
pub fn solve_weekly_reserve_lp(
    pools: &[ReserveLpPool],
    groups: &[ReserveLpGroup],
    demand: &dyn Fn(usize, f64, f64) -> f64,
) -> ReserveSolveOutcome {
    solve_weekly_reserve_lp_inner(
        pools,
        groups,
        demand,
        #[cfg(test)]
        false,
    )
}

fn solve_weekly_reserve_lp_inner(
    pools: &[ReserveLpPool],
    groups: &[ReserveLpGroup],
    demand: &dyn Fn(usize, f64, f64) -> f64,
    #[cfg(test)] sabotage_certificate: bool,
) -> ReserveSolveOutcome {
    let started = std::time::Instant::now();
    let fail = |reason: String| {
        tracing::warn!(reason, "weekly cross-role reserve solve failed");
        ReserveSolveOutcome {
            status: ReserveSolveStatus::Failed { reason },
            ..ReserveSolveOutcome::default()
        }
    };
    let mut pivots = 0usize;
    match solve_lp_stages(
        pools,
        groups,
        demand,
        &mut pivots,
        #[cfg(test)]
        sabotage_certificate,
    ) {
        Ok((allocations, connected_shortfalls_usd, certificate_residuals)) => ReserveSolveOutcome {
            status: ReserveSolveStatus::Solved {
                pivots,
                solve_micros: started.elapsed().as_micros() as u64,
            },
            allocations,
            connected_shortfalls_usd,
            certificate_residuals: Some(certificate_residuals),
        },
        Err(reason) => fail(reason),
    }
}

#[allow(clippy::type_complexity)]
fn solve_lp_stages(
    pools: &[ReserveLpPool],
    groups: &[ReserveLpGroup],
    demand: &dyn Fn(usize, f64, f64) -> f64,
    pivots: &mut usize,
    #[cfg(test)] sabotage_certificate: bool,
) -> Result<
    (
        BTreeMap<PoolIdentity, PoolReserveAllocation>,
        Vec<(Vec<ProtectedGroupKey>, f64)>,
        (f64, f64),
    ),
    String,
> {
    // Sorted distinct breakpoints `{0, resets..., 168}` into K intervals.
    let mut times: Vec<f64> = vec![0.0, HORIZON_HOURS];
    for pool in pools {
        let reset = pool.reset_hours.clamp(0.0, HORIZON_HOURS);
        if !times.contains(&reset) {
            times.push(reset);
        }
    }
    times.sort_by(f64::total_cmp);
    let intervals = times.len() - 1;

    // Decision variables x[group, pool, interval] in API-USD served.
    let mut keys: Vec<(usize, usize, usize)> = Vec::new();
    for (g, group) in groups.iter().enumerate() {
        for &p in &group.pool_indices {
            for j in 0..intervals {
                keys.push((g, p, j));
            }
        }
    }
    let n = keys.len();
    if n == 0 {
        // Nothing to allocate (no protected group has an LP pool): every
        // group's demand is a shortfall.
        let mut shortfalls = Vec::new();
        for component in connected_components(groups, pools) {
            let total_demand: f64 = component
                .iter()
                .map(|&g| {
                    (0..intervals)
                        .map(|j| demand(g, times[j], times[j + 1]))
                        .sum::<f64>()
                })
                .sum();
            if total_demand > 1e-6 {
                shortfalls.push((
                    component
                        .iter()
                        .map(|&g| groups[g].key.clone())
                        .collect::<Vec<_>>(),
                    total_demand,
                ));
            }
        }
        return Ok((BTreeMap::new(), shortfalls, (0.0, 0.0)));
    }
    let m0 = groups.len() * intervals + 2 * pools.len();

    let mut a: Vec<Vec<f64>> = Vec::with_capacity(m0);
    let mut b: Vec<f64> = Vec::with_capacity(m0);
    for (g, _) in groups.iter().enumerate() {
        for j in 0..intervals {
            a.push(
                keys.iter()
                    .map(|&(gg, _, jj)| f64::from(gg == g && jj == j))
                    .collect(),
            );
            b.push(demand(g, times[j], times[j + 1]));
        }
    }
    let pre_reset = |p: usize, j: usize| times[j + 1] <= pools[p].reset_hours + LP_EPS;
    for (p, pool) in pools.iter().enumerate() {
        for (before, cap) in [(true, pool.current_cap), (false, pool.next_cap)] {
            a.push(
                keys.iter()
                    .map(|&(_, pp, j)| {
                        if pp == p && pre_reset(p, j) == before {
                            pool.pct_per_usd
                        } else {
                            0.0
                        }
                    })
                    .collect(),
            );
            b.push(cap);
        }
    }
    let c: Vec<f64> = keys
        .iter()
        .map(|&(g, _, _)| groups[g].priority_weight)
        .collect();

    // The all-slack basis is immediately feasible: every constraint is `<=`
    // with a non-negative right-hand side.
    let mut tab: Vec<Vec<f64>> = a
        .iter()
        .enumerate()
        .map(|(i, row)| {
            let mut full = row.clone();
            full.extend((0..m0).map(|k| f64::from(i == k)));
            full.push(b[i]);
            full
        })
        .collect();
    let mut basis: Vec<usize> = (n..n + m0).collect();
    tab.push(vec![0.0; n + m0 + 1]);
    let mut c_padded = c.clone();
    c_padded.extend(std::iter::repeat_n(0.0, m0));
    set_objective(&mut tab, &basis, &c_padded);
    optimize(&mut tab, &mut basis, pivots)?;
    let (x, residual1) = certificate(
        &tab,
        &basis,
        &a,
        &b,
        &c,
        n,
        &(n..n + m0).collect::<Vec<_>>(),
    )?;
    let optimum: f64 = c.iter().zip(x.iter()).map(|(c, v)| c * v).sum();

    // Stage 2: append z and one minimax row per active pool, warm-started
    // from the Stage 1 optimal basis.
    let active: Vec<usize> = (0..pools.len())
        .filter(|&p| pools[p].current_cap > 1e-9)
        .collect();
    let extra = 1 + active.len();
    let z = n + m0;
    let first_slack = z + 1;
    for row in tab.iter_mut() {
        let rhs = row.pop().expect("row has rhs");
        row.extend(std::iter::repeat_n(0.0, 1 + extra));
        row.push(rhs);
    }
    let mut objective2 = vec![0.0; n + m0 + 1 + extra];
    objective2[z] = -1.0;
    let mut rows: Vec<Vec<f64>> = Vec::with_capacity(extra);
    let mut bs: Vec<f64> = Vec::with_capacity(extra);
    // Preserve the Stage 1 optimum: `-sum w*x <= -optimum + 1e-9`.
    rows.push(c.iter().map(|v| -v).chain(std::iter::once(0.0)).collect());
    bs.push(-optimum + 1e-9);
    for &p in &active {
        let pool = &pools[p];
        let load: Vec<f64> = keys
            .iter()
            .map(|&(_, pp, j)| {
                if pp == p && pre_reset(p, j) {
                    pool.pct_per_usd / pool.current_cap
                } else {
                    0.0
                }
            })
            .collect();
        rows.push(load.iter().copied().chain(std::iter::once(-1.0)).collect());
        bs.push(0.0);
        for (k, v) in load.iter().enumerate() {
            objective2[k] -= 1e-4 * v;
        }
    }
    // Canonicalize the new rows against the warm basis and append them with
    // their own slacks.
    for (k, (row, bb)) in rows.iter().zip(bs.iter()).enumerate() {
        let mut full: Vec<f64> = row[..n].to_vec();
        full.extend(std::iter::repeat_n(0.0, m0));
        full.push(row[n]);
        full.extend((0..extra).map(|i| f64::from(i == k)));
        full.push(*bb);
        for (i, &j) in basis.iter().enumerate() {
            let q = full[j];
            if q.abs() > 1e-15 {
                let tab_row = tab[i].clone();
                for (v, t) in full.iter_mut().zip(tab_row.iter()) {
                    *v -= q * t;
                }
            }
        }
        let insert_at = tab.len() - 1;
        tab.insert(insert_at, full);
        basis.push(first_slack + k);
    }
    // z can satisfy every violated minimax inequality in one pivot at the
    // pool with the maximum current-cycle load.
    let width = tab[0].len();
    let most_violated = (m0 + 1..m0 + extra)
        .filter(|&i| tab[i][width - 1] < -LP_EPS)
        .min_by(|&a, &b| tab[a][width - 1].total_cmp(&tab[b][width - 1]));
    if let Some(i) = most_violated {
        pivot(&mut tab, &mut basis, i, z);
        *pivots += 1;
        if *pivots >= MAX_SIMPLEX_PIVOTS {
            return Err(format!("simplex exceeded {MAX_SIMPLEX_PIVOTS} pivots"));
        }
    }
    let warm_min = tab[..tab.len() - 1]
        .iter()
        .map(|row| row[width - 1])
        .fold(f64::INFINITY, f64::min);
    if warm_min < -CERT_TOLERANCE {
        return Err(format!("warm-start basis infeasible (rhs {warm_min:e})"));
    }
    set_objective(&mut tab, &basis, &objective2);
    optimize(&mut tab, &mut basis, pivots)?;

    // Explicit Stage 2 certificate: z is not contiguous with the original x
    // in the tableau, so rebuild the expanded formulation directly.
    let mut a2: Vec<Vec<f64>> = a
        .iter()
        .map(|row| row.iter().copied().chain(std::iter::once(0.0)).collect())
        .collect();
    a2.extend(rows.iter().cloned());
    let b2: Vec<f64> = b.iter().copied().chain(bs.iter().copied()).collect();
    let c2: Vec<f64> = objective2[..n]
        .iter()
        .copied()
        .chain(std::iter::once(objective2[z]))
        .collect();
    let mut values = vec![0.0; n + 1];
    for (i, &j) in basis.iter().enumerate() {
        if j < n {
            values[j] = tab[i][width - 1];
        } else if j == z {
            values[n] = tab[i][width - 1];
        }
    }
    let dual: Vec<f64> = (n..n + m0)
        .chain(first_slack..first_slack + extra)
        .map(|col| tab[tab.len() - 1][col])
        .collect();
    let mut residual2 = 0.0f64;
    for v in &values {
        residual2 = residual2.max(-*v);
    }
    for (row, bb) in a2.iter().zip(b2.iter()) {
        let lhs: f64 = row.iter().zip(values.iter()).map(|(a, v)| a * v).sum();
        residual2 = residual2.max(lhs - bb);
    }
    for v in &dual {
        residual2 = residual2.max(-*v);
    }
    for (j, cj) in c2.iter().enumerate() {
        let lhs: f64 = a2.iter().zip(dual.iter()).map(|(row, y)| row[j] * y).sum();
        residual2 = residual2.max(cj - lhs);
    }
    let primal_obj: f64 = c2.iter().zip(values.iter()).map(|(c, v)| c * v).sum();
    let dual_obj: f64 = b2.iter().zip(dual.iter()).map(|(b, v)| b * v).sum();
    residual2 = residual2.max((primal_obj - dual_obj).abs());
    #[cfg(test)]
    if sabotage_certificate {
        residual2 = CERT_TOLERANCE;
    }
    if !residual2.is_finite()
        || !values.iter().all(|v| v.is_finite())
        || !dual.iter().all(|v| v.is_finite())
    {
        return Err("non-finite value in stage-2 certificate".to_owned());
    }
    if residual2 >= CERT_TOLERANCE {
        return Err(format!("stage-2 certificate residual {residual2:e}"));
    }

    // Extract per-group reserves against the current cycle, and each group's
    // total served demand, in one pass over the decision variables.
    let mut allocated_pct: Vec<BTreeMap<usize, f64>> = vec![BTreeMap::new(); pools.len()];
    let mut served: Vec<f64> = vec![0.0; groups.len()];
    for (index, &(g, p, j)) in keys.iter().enumerate() {
        served[g] += values[index];
        if pre_reset(p, j) {
            *allocated_pct[p].entry(g).or_default() += pools[p].pct_per_usd * values[index];
        }
    }
    let mut allocations: BTreeMap<PoolIdentity, PoolReserveAllocation> = BTreeMap::new();
    for (p, pool) in pools.iter().enumerate() {
        let mut allocation = PoolReserveAllocation::default();
        for (g, allocated) in &allocated_pct[p] {
            if *allocated > 0.0 {
                let allocated = allocated.clamp(0.0, pool.current_cap);
                allocation
                    .by_group_pct
                    .insert(groups[*g].key.clone(), allocated);
                allocation.total_reserved_pct += allocated;
            }
        }
        allocation.total_reserved_pct = allocation.total_reserved_pct.clamp(0.0, pool.current_cap);
        allocations.insert(pool.identity.clone(), allocation);
    }

    // Connected-component shortfalls: groups overlapping through shared pools
    // report one combined shortfall rather than arbitrary per-group splits.
    let mut shortfalls = Vec::new();
    for component in connected_components(groups, pools) {
        let total_demand: f64 = component
            .iter()
            .map(|&g| {
                (0..intervals)
                    .map(|j| demand(g, times[j], times[j + 1]))
                    .sum::<f64>()
            })
            .sum();
        let total_served: f64 = component.iter().map(|&g| served[g]).sum();
        let shortfall = total_demand - total_served;
        if shortfall > 1e-6 {
            shortfalls.push((
                component
                    .iter()
                    .map(|&g| groups[g].key.clone())
                    .collect::<Vec<_>>(),
                shortfall,
            ));
        }
    }
    Ok((allocations, shortfalls, (residual1, residual2)))
}

/// Union-find over groups that share at least one pool.
fn connected_components(groups: &[ReserveLpGroup], pools: &[ReserveLpPool]) -> Vec<Vec<usize>> {
    let n = groups.len();
    let mut parent: Vec<usize> = (0..n).collect();
    fn find(parent: &mut [usize], mut x: usize) -> usize {
        while parent[x] != x {
            parent[x] = parent[parent[x]];
            x = parent[x];
        }
        x
    }
    let mut owner: BTreeMap<&PoolIdentity, usize> = BTreeMap::new();
    for (g, group) in groups.iter().enumerate() {
        for &p in &group.pool_indices {
            let identity = &pools[p].identity;
            if let Some(&other) = owner.get(identity) {
                let (fa, fb) = (find(&mut parent, g), find(&mut parent, other));
                if fa != fb {
                    parent[fa.max(fb)] = fa.min(fb);
                }
            } else {
                owner.insert(identity, g);
            }
        }
    }
    let mut components: BTreeMap<usize, Vec<usize>> = BTreeMap::new();
    for g in 0..n {
        components.entry(find(&mut parent, g)).or_default().push(g);
    }
    components.into_values().collect()
}

/// The provider name an empirical budget is pooled under for the subscription
/// harnesses, matching `PowerRankingSnapshot` and
/// `QuotaProvider::display_name`. Usage-priced harnesses (dsh, OpenCode) never
/// carry subscription pools, so they map to `None`.
pub(crate) fn provider_name_for_harness(harness: HarnessKind) -> Option<&'static str> {
    match harness {
        HarnessKind::Codex => Some("OpenAI"),
        HarnessKind::Claude => Some("Anthropic"),
        HarnessKind::Antigravity => Some("Google"),
        HarnessKind::Grok => Some("xAI"),
        HarnessKind::Kimi => Some("Moonshot"),
        _ => None,
    }
}

/// Whether the credits a subscription profile reports are usable paid funds
/// (positive, unlimited, or explicitly confirmed available).
fn credits_positive(credits: &PaidCredits) -> bool {
    match credits {
        PaidCredits::Limited(balance) => balance
            .as_f64()
            .is_some_and(|balance| balance.is_finite() && balance > 0.0),
        PaidCredits::Unlimited | PaidCredits::Available => true,
    }
}

/// Whether the profile is a globally eligible paid fallback: usage-priced by
/// report or harness, or a windowless subscription allowed to spend usable
/// credits. A subscription that still carries included windows is a
/// subscription pool, not a paid fallback: the scheduler must drain the
/// included balance before it may divert load onto credits, so a
/// subscription-only role keeps its protection.
fn profile_is_paid_fallback(profile: &ReserveProfileInput) -> bool {
    let billing = profile.report.as_ref().map_or_else(
        || mj_client::quota::harness_billing(profile.harness),
        |report| report.billing_class(),
    );
    match billing {
        QuotaBilling::Usage => true,
        QuotaBilling::Subscription => {
            profile.may_consume_credits
                && profile.report.as_ref().is_some_and(|report| {
                    report.windows.is_empty()
                        && report.paid_credits.as_ref().is_some_and(credits_positive)
                })
        }
        QuotaBilling::Unknown => false,
    }
}

/// A choice without an explicit harness applies to every harness offering it.
fn choice_matches_harness(harness: HarnessKind, choice: &ReserveRoleChoice) -> bool {
    choice.harness.is_none_or(|wanted| wanted == harness)
}

/// One pool's launch value for an already resolved choice identity, when the
/// pool runs an allowed harness, advertises the model, and its scoped weekly
/// window covers either the identity or the launch value.
fn pool_offers_choice(
    pool: &PhysicalPool,
    choice: &ReserveRoleChoice,
    identity: &str,
) -> Option<ModelOffer> {
    if !choice_matches_harness(pool.harness, choice) {
        return None;
    }
    let offer = model_catalog::offer(&pool.models, identity, &choice.model)?;
    let scope_matches = pool.identity.model_scope.as_deref().is_none_or(|scope| {
        model_matches_scope(identity, scope) || model_matches_scope(&offer.value, scope)
    });
    scope_matches.then_some(offer)
}

fn pool_matches_choice(pool: &PhysicalPool, choice: &ReserveRoleChoice, identity: &str) -> bool {
    pool_offers_choice(pool, choice, identity).is_some()
}

/// A profile is eligible for a role choice when it runs an allowed harness,
/// advertises the resolved model identity, and is known to serve the
/// configured effort. Unknown efforts (no completed discovery for the launch
/// value) stay eligible, matching the server's subagent selection; a known
/// list, including an empty one meaning no efforts, must contain the request.
fn profile_offers_choice(
    profile: &ReserveProfileInput,
    choice: &ReserveRoleChoice,
    identity: &str,
) -> Option<ModelOffer> {
    if !choice_matches_harness(profile.harness, choice) {
        return None;
    }
    let offer = model_catalog::offer(&profile.models, identity, &choice.model)?;
    if let Some(requested) = choice.effort.as_deref()
        && let Some(known) = profile.model_efforts.get(&offer.value)
        && !known.iter().any(|effort| effort == requested)
    {
        return None;
    }
    Some(offer)
}

/// The API-USD one account buys with 100% of a pool's weekly allowance:
/// the empirical pooled calibration when it exists for the pool's
/// `(provider, plan price)`, otherwise the `power_ranking` weekly budget
/// scaled by the plan price. `None` excludes the pool from LP supply.
fn pool_weekly_budget_usd(
    pool: &PhysicalPool,
    empirical_budgets: &BTreeMap<(String, Option<u32>), f64>,
    power_ranking: &PowerRankingSnapshot,
) -> Option<f64> {
    if let Some(provider) = provider_name_for_harness(pool.harness)
        && let Some(budget) = empirical_budgets.get(&(provider.to_owned(), pool.monthly_price_usd))
        && budget.is_finite()
        && *budget > 0.0
    {
        return Some(*budget);
    }
    let positive = |v: &f64| v.is_finite() && *v > 0.0;
    // A pool may advertise aliases whose launch values have no benchmark, so
    // fall back across its choices to the first priced identity. A model with
    // only API pricing has no weekly budget, which must not stop the search
    // before a later model that has one.
    pool.models.iter().find_map(|choice| {
        let lookup =
            power_ranking.lookup(&model_catalog::choice_model_id(choice), None, pool.harness)?;
        let p_eff = pool
            .monthly_price_usd
            .filter(|price| *price > 0)
            .map(f64::from)
            .or(lookup.plan_usd_per_month.filter(positive))
            .unwrap_or(200.0);
        effective_weekly_budget_usd(lookup.weekly_budget_usd, p_eff, lookup.plan_usd_per_month)
    })
}

/// A role's protection decision plus the model its historical demand is
/// scaled to.
struct RoleResolution {
    role: String,
    membership: RoleReserveMembership,
    /// The role's eligible subscription pools, even when it is `Flexible`.
    /// Legacy pin detection uses them to tell a still-configured primary pool
    /// from one the current config no longer offers.
    eligible_pools: ProtectedGroupKey,
    target_harness: Option<HarnessKind>,
    target_model: Option<String>,
}

/// Classify one role's choices: `Protected` with the exact pool set when at
/// least one eligible subscription pool exists and no globally eligible paid
/// fallback does, else `Flexible`. Decided once here from global config and
/// live reports, never from a draw's surviving candidates. With
/// `delegation_only`, only pools and profiles whose harness receives
/// Mjolnir's delegation tools can serve the role.
fn resolve_role(
    role: &str,
    choices: &[ReserveRoleChoice],
    all_choices: &[SessionConfigChoice],
    pools: &[PhysicalPool],
    profiles: &[ReserveProfileInput],
    delegation_only: bool,
) -> RoleResolution {
    let harness_allowed =
        |harness: HarnessKind| !delegation_only || harness.supports_delegation_tools();
    let resolved: Vec<(String, &ReserveRoleChoice)> = choices
        .iter()
        .map(|choice| (model_catalog::model_id(all_choices, &choice.model), choice))
        .collect();
    let profile_by_id: BTreeMap<&str, &ReserveProfileInput> = profiles
        .iter()
        .map(|profile| (profile.profile_id.as_str(), profile))
        .collect();
    // A pool is eligible only when at least one of its member profiles can
    // actually serve the choice. Pools advertise the union of their members'
    // models, so this keeps one effort (and harness) rule for subscription
    // pools and paid fallbacks alike.
    let eligible: ProtectedGroupKey = pools
        .iter()
        .filter(|pool| {
            harness_allowed(pool.harness)
                && resolved.iter().any(|(identity, choice)| {
                    pool_matches_choice(pool, choice, identity)
                        && pool.member_profiles.iter().any(|member| {
                            profile_by_id.get(member.as_str()).is_some_and(|profile| {
                                profile_offers_choice(profile, choice, identity).is_some()
                            })
                        })
                })
        })
        .map(|pool| pool.identity.clone())
        .collect();
    let has_paid_fallback = profiles
        .iter()
        .filter(|profile| harness_allowed(profile.harness))
        .any(|profile| {
            resolved.iter().any(|(identity, choice)| {
                profile_offers_choice(profile, choice, identity).is_some()
            }) && profile_is_paid_fallback(profile)
        });
    let membership = if !eligible.is_empty() && !has_paid_fallback {
        RoleReserveMembership::Protected(eligible.clone())
    } else {
        RoleReserveMembership::Flexible
    };
    let target_harness = resolved.first().and_then(|(identity, choice)| {
        choice
            .harness
            .or_else(|| {
                pools
                    .iter()
                    .find(|pool| {
                        harness_allowed(pool.harness) && pool_matches_choice(pool, choice, identity)
                    })
                    .map(|pool| pool.harness)
            })
            .or_else(|| {
                profiles
                    .iter()
                    .find(|profile| {
                        harness_allowed(profile.harness)
                            && profile_offers_choice(profile, choice, identity).is_some()
                    })
                    .map(|profile| profile.harness)
            })
    });
    RoleResolution {
        role: role.to_owned(),
        membership,
        eligible_pools: eligible,
        target_harness,
        target_model: resolved.first().map(|(identity, _)| identity.clone()),
    }
}

/// The benchmark ratio a historical turn's API-USD is scaled by when the
/// role's configured model differs from the model the turn ran on: both
/// models priced by `power_ranking`, clamped to `[0.25, 4.0]`.
fn benchmark_scale(
    power_ranking: &PowerRankingSnapshot,
    target: Option<(&str, HarnessKind)>,
    source_model: Option<&str>,
    source_harness: HarnessKind,
) -> f64 {
    let (Some((target_model, target_harness)), Some(source_model)) = (target, source_model) else {
        return 1.0;
    };
    let bench = |model: &str, harness: HarnessKind| {
        power_ranking
            .lookup(model, None, harness)
            .as_ref()
            .and_then(crate::profile_scheduler::benchmark_task_usd)
    };
    let normalized_target = mj_core::usage::pricing::normalize_model(target_model);
    let normalized_source = mj_core::usage::pricing::normalize_model(source_model);
    if normalized_target == normalized_source {
        return 1.0;
    }
    match (
        bench(target_model, target_harness),
        bench(source_model, source_harness),
    ) {
        (Some(target), Some(source)) => (target / source).clamp(0.25, 4.0),
        _ => 1.0,
    }
}

/// Build the refresh-time cross-role reserve plan. All inputs are resolved by
/// the caller (telemetry refresh) so this function is pure and testable; it
/// never touches the store, the network, or the telemetry lock.
///
/// Roles (`primary` covering `primary` + `orchestrator`, `reviewer` split by
/// configured leg model, `brief_writer`, `oracle`, `straightforward`,
/// `subtle`) are classified once as `Flexible` or `Protected(exact pool
/// set)`. `orchestrator` shares `[subagents].primary`'s choices but resolves
/// only over harnesses that receive delegation tools, so a non-delegating
/// paid peer cannot strip protection from its subscription pools. Active
/// `primary`/`orchestrator` sessions pinned to a subscription profile outside
/// the eligible primary pools get a synthetic protected group over their
/// same-provider Move peer set, and their turns are excluded from
/// `Configured(primary)` demand. Each protected group's uncensored demand
/// rate (`max(rate_24h, rate_7d)` times `k_eff(G)`) feeds the certified
/// two-stage LP; groups with zero demand are skipped.
#[allow(clippy::too_many_arguments)]
pub fn build_cross_role_reserve_plan(
    roles: &[ReserveRoleInput],
    profiles: &[ReserveProfileInput],
    power_ranking: &PowerRankingSnapshot,
    demand_buckets: &[HourlyRoleDemandBucket],
    censored_hours: &BTreeMap<(String, Option<String>), BTreeSet<i64>>,
    empirical_budgets: &BTreeMap<(String, Option<u32>), f64>,
    pinned_sessions: &BTreeMap<String, (String, Option<String>)>,
    fallback_mean_turn_usd: f64,
    now_seconds: i64,
) -> CrossRoleReservePlan {
    // Every resolution below uses the same catalog the server uses to pick a
    // subagent model, so an alias advertised by discovery names one identity.
    let all_choices: Vec<SessionConfigChoice> = profiles
        .iter()
        .flat_map(|profile| profile.models.iter().cloned())
        .collect();
    let resolution = resolve_physical_pools(profiles, now_seconds);
    let pools = &resolution.pools;
    let pool_by_identity: BTreeMap<&PoolIdentity, usize> = pools
        .iter()
        .enumerate()
        .map(|(index, pool)| (&pool.identity, index))
        .collect();
    let budgets: Vec<Option<f64>> = pools
        .iter()
        .map(|pool| pool_weekly_budget_usd(pool, empirical_budgets, power_ranking))
        .collect();
    let harness_by_profile: BTreeMap<&str, HarnessKind> = profiles
        .iter()
        .map(|profile| (profile.profile_id.as_str(), profile.harness))
        .collect();

    // Role classification. `reviewer` splits by configured leg model; every
    // leg is resolved as a single-choice role so one cooled peer cannot drop
    // a protected leg to Flexible at draw time.
    let mut role_membership: BTreeMap<String, RoleReserveMembership> = BTreeMap::new();
    let mut reviewer_leg_membership: BTreeMap<String, RoleReserveMembership> = BTreeMap::new();
    let mut resolutions: Vec<RoleResolution> = Vec::new();
    for input in roles {
        if input.role == "reviewer" {
            let mut legs: Vec<RoleResolution> = input
                .choices
                .iter()
                .map(|choice| {
                    resolve_role(
                        "reviewer",
                        std::slice::from_ref(choice),
                        &all_choices,
                        pools,
                        profiles,
                        false,
                    )
                })
                .collect();
            for (choice, leg) in input.choices.iter().zip(legs.iter()) {
                let Some(identity) = leg.target_model.clone() else {
                    continue;
                };
                // A draw may name the leg by its resolved identity, its
                // configured spelling, or the launch value of any profile
                // offering it; all must find this leg.
                reviewer_leg_membership.insert(identity.clone(), leg.membership.clone());
                reviewer_leg_membership.insert(choice.model.clone(), leg.membership.clone());
                for profile in profiles {
                    if let Some(offer) = profile_offers_choice(profile, choice, &identity) {
                        reviewer_leg_membership.insert(offer.value, leg.membership.clone());
                    }
                }
            }
            // With one leg (or identical legs) the role-level membership is
            // that leg's; otherwise draws look legs up by configured model.
            let identical = legs
                .iter()
                .map(|leg| &leg.membership)
                .collect::<BTreeSet<_>>();
            if identical.len() == 1 && !legs.is_empty() {
                role_membership.insert("reviewer".to_owned(), legs[0].membership.clone());
            }
            resolutions.append(&mut legs);
        } else {
            let resolved = resolve_role(
                &input.role,
                &input.choices,
                &all_choices,
                pools,
                profiles,
                false,
            );
            if input.role == "primary" {
                // `orchestrator` uses `[subagents].primary` (config.rs), but
                // only a harness that receives delegation tools can run
                // orchestrator turns.
                let orchestrator_resolved = resolve_role(
                    "orchestrator",
                    &input.choices,
                    &all_choices,
                    pools,
                    profiles,
                    true,
                );
                role_membership.insert(
                    "orchestrator".to_owned(),
                    orchestrator_resolved.membership.clone(),
                );
                resolutions.push(orchestrator_resolved);
            }
            role_membership.insert(input.role.clone(), resolved.membership.clone());
            resolutions.push(resolved);
        }
    }
    let primary_membership = role_membership
        .get("primary")
        .cloned()
        .unwrap_or(RoleReserveMembership::Flexible);
    let orchestrator_membership = role_membership
        .get("orchestrator")
        .cloned()
        .unwrap_or(RoleReserveMembership::Flexible);
    // Every pool the configured primary choices can still reach, whether the
    // role is protected or made flexible by a paid fallback. A primary session
    // already running on one of these is not a legacy pin.
    let primary_eligible_pools: ProtectedGroupKey = resolutions
        .iter()
        .filter(|resolution| resolution.role == "primary" || resolution.role == "orchestrator")
        .flat_map(|resolution| resolution.eligible_pools.iter().cloned())
        .collect();

    // Synthetic pinned groups: an active primary/orchestrator session on a
    // subscription profile disjoint from the pools the current primary
    // configuration can still reach reserves across its same-provider Move
    // peer set (every enabled subscription pool of that harness offering the
    // session's model).
    let mut pinned_groups: BTreeMap<
        String,
        (ProtectedGroupKey, Option<String>, Option<HarnessKind>),
    > = BTreeMap::new();
    for (session_id, (profile_id, model)) in pinned_sessions {
        let Some(profile) = profiles
            .iter()
            .find(|profile| &profile.profile_id == profile_id)
        else {
            continue;
        };
        let model = model
            .clone()
            .or_else(|| profile.models.first().map(model_catalog::choice_model_id));
        let Some(session_model) = model else {
            continue;
        };
        let session_identity = model_catalog::model_id(&all_choices, &session_model);
        // Only the pools scoped to the pinned session's own model can hold its
        // reserve. A profile serving several scoped pools (Antigravity's
        // Gemini and Claude/GPT allowances) must not hide a pinned model
        // behind a pool that belongs to the current primary role.
        let session_profile_pools: BTreeSet<PoolIdentity> = pools
            .iter()
            .filter(|pool| {
                pool.member_profiles.contains(profile_id)
                    && pool.identity.model_scope.as_deref().is_none_or(|scope| {
                        model_matches_scope(&session_identity, scope)
                            || model_matches_scope(&session_model, scope)
                    })
            })
            .map(|pool| pool.identity.clone())
            .collect();
        if session_profile_pools.is_empty()
            || !session_profile_pools.is_disjoint(&primary_eligible_pools)
        {
            continue;
        }
        let session_choice = ReserveRoleChoice {
            harness: Some(profile.harness),
            model: session_model.clone(),
            effort: None,
        };
        let peer_set: ProtectedGroupKey = pools
            .iter()
            .filter(|pool| pool_matches_choice(pool, &session_choice, &session_identity))
            .map(|pool| pool.identity.clone())
            .collect();
        let peer_set = if peer_set.is_empty() {
            session_profile_pools
        } else {
            peer_set
        };
        pinned_groups.insert(
            session_id.clone(),
            (peer_set, Some(session_identity), Some(profile.harness)),
        );
    }

    // Attribute hourly demand to protected groups, scaling each turn's
    // API-USD to the role's configured model.
    let mut group_buckets: BTreeMap<ProtectedGroupKey, Vec<HourlyRoleDemandBucket>> =
        BTreeMap::new();
    for bucket in demand_buckets {
        let source_harness = bucket
            .profile_id
            .as_deref()
            .and_then(|id| harness_by_profile.get(id).copied());
        let mut attribute = |key: &ProtectedGroupKey,
                             target: Option<(&str, HarnessKind)>,
                             bucket: &HourlyRoleDemandBucket| {
            let scale = benchmark_scale(
                power_ranking,
                target,
                bucket.model.as_deref(),
                source_harness
                    .or(target.map(|(_, harness)| harness))
                    .unwrap_or(HarnessKind::Codex),
            );
            let mut scaled = bucket.clone();
            scaled.priced_usd *= scale;
            group_buckets.entry(key.clone()).or_default().push(scaled);
        };
        match bucket.role.as_str() {
            "primary" | "orchestrator" => {
                if let Some(session_id) = bucket.pinned_session_id.as_deref()
                    && let Some((key, model, harness)) = pinned_groups.get(session_id)
                {
                    let target = model.as_deref().zip(*harness);
                    attribute(key, target, bucket);
                    continue;
                }
                let (membership, role) = if bucket.role == "orchestrator" {
                    (&orchestrator_membership, "orchestrator")
                } else {
                    (&primary_membership, "primary")
                };
                if let RoleReserveMembership::Protected(key) = membership {
                    let target = resolutions
                        .iter()
                        .find(|resolution| resolution.role == role)
                        .and_then(|resolution| {
                            resolution
                                .target_model
                                .as_deref()
                                .zip(resolution.target_harness)
                        });
                    attribute(key, target, bucket);
                }
            }
            "reviewer" => {
                // Every configured reviewer leg participates, paid or
                // subscription: demand that belongs to a usage-priced leg
                // must never inflate a subscription leg's reserve.
                let reviewer_legs: Vec<&RoleResolution> = resolutions
                    .iter()
                    .filter(|resolution| resolution.role == "reviewer")
                    .collect();
                // The target model to scale by, keyed by protected group so a
                // turn is attributed at most once even when two legs share a
                // provider or pool group.
                let mut matched_targets: BTreeMap<
                    ProtectedGroupKey,
                    (Option<String>, Option<HarnessKind>),
                > = BTreeMap::new();
                if reviewer_legs.len() == 1 {
                    let leg = reviewer_legs[0];
                    if let RoleReserveMembership::Protected(key) = &leg.membership {
                        matched_targets
                            .insert(key.clone(), (leg.target_model.clone(), leg.target_harness));
                    }
                } else if !reviewer_legs.is_empty() {
                    let bucket_identity = bucket
                        .model
                        .as_deref()
                        .map(|model| model_catalog::model_id(&all_choices, model));
                    let matches_model = |leg: &RoleResolution| {
                        let (Some(identity), Some(target)) =
                            (bucket_identity.as_deref(), leg.target_model.as_deref())
                        else {
                            return false;
                        };
                        target == identity
                            || model_catalog::normalize_model(target)
                                == model_catalog::normalize_model(identity)
                            || bucket
                                .model
                                .as_deref()
                                .is_some_and(|raw| target.eq_ignore_ascii_case(raw))
                    };
                    let mut matching: Vec<&RoleResolution> = reviewer_legs
                        .iter()
                        .copied()
                        .filter(|leg| matches_model(leg))
                        .collect();
                    if matching.is_empty() {
                        // No leg matched by model: split by provider, across
                        // paid and protected legs alike.
                        let bucket_provider = bucket
                            .model
                            .as_deref()
                            .and_then(model_catalog::model_provider);
                        if let Some(provider) = bucket_provider {
                            matching = reviewer_legs
                                .iter()
                                .copied()
                                .filter(|leg| {
                                    leg.target_model
                                        .as_deref()
                                        .and_then(model_catalog::model_provider)
                                        .as_ref()
                                        == Some(&provider)
                                })
                                .collect();
                        }
                    }
                    // A turn matching only flexible leg(s) is paid demand and
                    // adds nothing to any protected group; a turn whose
                    // provider matches both a flexible and a protected leg
                    // conservatively attributes to the protected leg.
                    let matched = !matching.is_empty();
                    for leg in matching {
                        if let RoleReserveMembership::Protected(key) = &leg.membership {
                            matched_targets
                                .entry(key.clone())
                                .or_insert_with(|| (leg.target_model.clone(), leg.target_harness));
                        }
                    }
                    if !matched {
                        // A turn that matches no configured leg at all is
                        // conservatively attributed to every protected leg.
                        for leg in &reviewer_legs {
                            if let RoleReserveMembership::Protected(key) = &leg.membership {
                                matched_targets.entry(key.clone()).or_insert_with(|| {
                                    (leg.target_model.clone(), leg.target_harness)
                                });
                            }
                        }
                    }
                }
                for (key, (model, harness)) in &matched_targets {
                    attribute(key, model.as_deref().zip(*harness), bucket);
                }
            }
            role => {
                if let Some(RoleReserveMembership::Protected(key)) = role_membership.get(role) {
                    let target = resolutions
                        .iter()
                        .find(|resolution| resolution.role == role)
                        .and_then(|resolution| {
                            resolution
                                .target_model
                                .as_deref()
                                .zip(resolution.target_harness)
                        });
                    attribute(key, target, bucket);
                }
            }
        }
    }
    // Pinned groups with no historical turns still reserve nothing, but a
    // pinned group must exist in the LP when its session has demand.
    for (key, _, _) in pinned_groups.values() {
        group_buckets.entry(key.clone()).or_default();
    }

    // Per-pool censored hours: any member profile reading 0% that hour means
    // the physical account was exhausted.
    let pool_censored: BTreeMap<PoolIdentity, BTreeSet<i64>> = pools
        .iter()
        .map(|pool| {
            let hours = pool
                .member_profiles
                .iter()
                .flat_map(|profile_id| {
                    censored_hours
                        .get(&(profile_id.clone(), pool.identity.model_scope.clone()))
                        .into_iter()
                        .flatten()
                        .copied()
                })
                .collect();
            (pool.identity.clone(), hours)
        })
        .collect();

    let now_ms = now_seconds.saturating_mul(1000);
    let mut lp_pools: Vec<ReserveLpPool> = Vec::new();
    let mut lp_index_of: BTreeMap<usize, usize> = BTreeMap::new();
    for (index, pool) in pools.iter().enumerate() {
        let Some(budget) = budgets[index] else {
            continue;
        };
        lp_index_of.insert(index, lp_pools.len());
        lp_pools.push(ReserveLpPool {
            identity: pool.identity.clone(),
            reset_hours: pool.reset_hours,
            current_cap: (pool.remaining_pct - RESERVE_FLOOR_PCT).max(0.0),
            next_cap: if pool.has_known_future_reset {
                (100.0 - RESERVE_FLOOR_PCT)
                    * ((HORIZON_HOURS - pool.reset_hours).max(0.0) / HORIZON_HOURS)
            } else {
                0.0
            },
            pct_per_usd: 100.0 / budget,
        });
    }

    let mut lp_groups: Vec<ReserveLpGroup> = Vec::new();
    let mut rates: Vec<f64> = Vec::new();
    for (key, buckets) in &group_buckets {
        // An hour is censored for the group when every pool was exhausted.
        let mut censored_iter = key.iter();
        let censored = match censored_iter.next() {
            None => BTreeSet::new(),
            Some(first) => {
                let mut hours = pool_censored.get(first).cloned().unwrap_or_default();
                for pool in censored_iter {
                    let pool_hours = pool_censored.get(pool).cloned().unwrap_or_default();
                    hours = hours.intersection(&pool_hours).copied().collect();
                }
                hours
            }
        };
        let group_rates =
            compute_uncensored_group_rates(buckets, &censored, now_ms, fallback_mean_turn_usd);
        let uninflated = group_rates.rate_24h.max(group_rates.rate_7d);
        if !uninflated.is_finite() || uninflated <= 0.0 {
            continue;
        }
        let total_budget: f64 = key
            .iter()
            .filter_map(|identity| pool_by_identity.get(identity))
            .filter_map(|&index| budgets[index])
            .sum();
        let share = if total_budget > 0.0 {
            (uninflated * HORIZON_HOURS) / total_budget
        } else {
            0.0
        };
        let k_eff = if share >= 1.0 {
            1.0
        } else if share > 0.0 {
            DEFAULT_SAFETY_FACTOR_K.min(0.95 / share).max(1.0)
        } else {
            DEFAULT_SAFETY_FACTOR_K
        };
        let providers: BTreeSet<&str> = key
            .iter()
            .filter_map(|identity| pool_by_identity.get(identity))
            .filter_map(|&index| provider_name_for_harness(pools[index].harness))
            .collect();
        let pool_indices: Vec<usize> = key
            .iter()
            .filter_map(|identity| pool_by_identity.get(identity).copied())
            .filter_map(|index| lp_index_of.get(&index).copied())
            .collect();
        lp_groups.push(ReserveLpGroup {
            key: key.clone(),
            priority_weight: if providers.len() > 1 { 0.95 } else { 1.0 },
            pool_indices,
        });
        rates.push(uninflated * k_eff);
    }

    let mut plan = CrossRoleReservePlan {
        computed_at_epoch_seconds: now_seconds,
        safety_factor_k: DEFAULT_SAFETY_FACTOR_K,
        status: ReserveSolveStatus::SkippedNoProtectedDemand,
        profile_to_pool: resolution.profile_to_pool.clone(),
        role_membership,
        reviewer_leg_membership,
        pinned_session_membership: pinned_groups
            .iter()
            .map(|(session_id, (key, _, _))| {
                (
                    session_id.clone(),
                    RoleReserveMembership::Protected(key.clone()),
                )
            })
            .collect(),
        pools: BTreeMap::new(),
        empirical_budgets: empirical_budgets.clone(),
        connected_shortfalls_usd: Vec::new(),
    };
    if lp_groups.is_empty() {
        return plan;
    }
    let outcome = solve_weekly_reserve_lp(&lp_pools, &lp_groups, &|group, t_start, t_end| {
        rates[group] * (t_end - t_start)
    });
    plan.status = outcome.status.clone();
    if matches!(outcome.status, ReserveSolveStatus::Solved { .. }) {
        plan.pools = outcome.allocations;
        plan.connected_shortfalls_usd = outcome.connected_shortfalls_usd;
    }
    plan
}

#[cfg(test)]
mod reserve_lp_tests {
    use super::*;
    use mj_client::quota::{API_LABEL, QuotaWindow};

    fn identity(name: &str) -> PoolIdentity {
        PoolIdentity {
            account_key: name.into(),
            model_scope: None,
        }
    }

    fn lp_pool(name: &str, reset_hours: f64, remaining_pct: f64, budget_usd: f64) -> ReserveLpPool {
        ReserveLpPool {
            identity: identity(name),
            reset_hours,
            current_cap: (remaining_pct - RESERVE_FLOOR_PCT).max(0.0),
            next_cap: (100.0 - RESERVE_FLOOR_PCT)
                * ((HORIZON_HOURS - reset_hours).max(0.0) / HORIZON_HOURS),
            pct_per_usd: 100.0 / budget_usd,
        }
    }

    fn group(names: &[&str], pools: &[ReserveLpPool], priority_weight: f64) -> ReserveLpGroup {
        let pool_indices = names
            .iter()
            .map(|name| {
                pools
                    .iter()
                    .position(|pool| pool.identity.account_key == *name)
                    .expect("pool exists")
            })
            .collect();
        ReserveLpGroup {
            key: names.iter().map(|name| identity(name)).collect(),
            priority_weight,
            pool_indices,
        }
    }

    fn constant_demand(rates: &[f64]) -> impl Fn(usize, f64, f64) -> f64 + '_ {
        move |group, t_start, t_end| rates[group] * (t_end - t_start)
    }

    #[test]
    fn staggered_reset_parity_with_reference_prototype() {
        // The certified reference fixture from weekly_lp.py: A = 2% @ 12h,
        // B = 80% @ 100h, demand 1 USD/hour for the first 100 hours.
        let pool_a = ReserveLpPool {
            current_cap: 1.0,
            next_cap: 99.0 * 88.0 / 168.0,
            ..lp_pool("A", 12.0, 2.0, 100.0)
        };
        let pool_b = ReserveLpPool {
            current_cap: 79.0,
            next_cap: 0.0,
            ..lp_pool("B", 100.0, 80.0, 100.0)
        };
        let pools = vec![pool_a, pool_b];
        let groups = vec![group(&["A", "B"], &pools, 1.0)];
        let demand = |_: usize, t_start: f64, t_end: f64| {
            (100.0f64.min(t_end) - 100.0f64.min(t_start)).max(0.0)
        };
        let outcome = solve_weekly_reserve_lp(&pools, &groups, &demand);
        assert!(
            matches!(outcome.status, ReserveSolveStatus::Solved { .. }),
            "{:?}",
            outcome.status
        );
        let (stage1, stage2) = outcome.certificate_residuals.expect("certificates");
        assert!(stage1 < 1e-7, "stage-1 residual {stage1:e}");
        assert!(stage2 < 1e-7, "stage-2 residual {stage2:e}");
        let reserved_a = outcome.allocations[&identity("A")].total_reserved_pct;
        let reserved_b = outcome.allocations[&identity("B")].total_reserved_pct;
        assert!(
            (reserved_a - 0.601786).abs() < 1e-5,
            "A reserves {reserved_a}"
        );
        assert!(
            (reserved_b - 47.541071).abs() < 1e-5,
            "B reserves {reserved_b}"
        );
    }

    #[test]
    fn seventeen_pool_real_topology_benchmark() {
        // The production shape from the plan: 6 Codex + 7 Claude + 2 Gemini +
        // 1 Grok + 1 Kimi pools with staggered resets and 4 overlapping
        // groups. Measured on this host (debug profile): see test output.
        let mut pools = Vec::new();
        let codex = [12.0, 36.0, 60.0, 84.0, 108.0, 132.0];
        let claude = [18.0, 36.0, 54.0, 72.0, 90.0, 120.0, 150.0];
        let remaining = [0.0, 10.0, 25.0, 51.0, 0.0, 80.0];
        for (i, (&reset, &remaining)) in codex.iter().zip(remaining.iter()).enumerate() {
            pools.push(lp_pool(&format!("codex{i}"), reset, remaining, 1545.7));
        }
        for (i, &reset) in claude.iter().enumerate() {
            pools.push(lp_pool(
                &format!("claude{i}"),
                reset,
                5.0 + 12.0 * i as f64,
                2145.2,
            ));
        }
        pools.push(lp_pool("gemini", 30.0, 62.0, 1097.8));
        pools.push(lp_pool("gemini2", 90.0, 41.0, 1097.8));
        pools.push(lp_pool("grok", 60.0, 94.0, 472.2));
        pools.push(lp_pool("kimi", 100.0, 67.0, 96.9));
        let codex_names: Vec<&str> = (0..6).map(|_| "").collect();
        let _ = codex_names;
        let groups = vec![
            group(
                &["codex0", "codex1", "codex2", "codex3", "codex4", "codex5"],
                &pools,
                1.0,
            ),
            group(
                &[
                    "claude0", "claude1", "claude2", "claude3", "claude4", "claude5", "claude6",
                ],
                &pools,
                1.0,
            ),
            group(&["gemini", "gemini2"], &pools, 1.0),
            group(&["codex0", "codex1", "grok", "kimi"], &pools, 0.95),
        ];
        let rates = [12.0, 25.0, 8.0, 2.0];
        let outcome = solve_weekly_reserve_lp(&pools, &groups, &constant_demand(&rates));
        let ReserveSolveStatus::Solved {
            pivots,
            solve_micros,
        } = outcome.status
        else {
            panic!("solve failed: {:?}", outcome.status);
        };
        let (stage1, stage2) = outcome.certificate_residuals.expect("certificates");
        assert!(
            stage1 < 1e-7 && stage2 < 1e-7,
            "residuals {stage1:e}/{stage2:e}"
        );
        println!(
            "17-pool topology: pivots={pivots} solve_micros={solve_micros} residuals={stage1:e}/{stage2:e}"
        );
    }

    /// Deterministic xorshift64* so the stress run is reproducible.
    struct Rng(u64);

    impl Rng {
        fn next(&mut self) -> u64 {
            let mut x = self.0;
            x ^= x >> 12;
            x ^= x << 25;
            x ^= x >> 27;
            self.0 = x;
            x.wrapping_mul(0x2545_F491_4F6C_DD1D)
        }

        fn f64(&mut self) -> f64 {
            (self.next() >> 11) as f64 / (1u64 << 53) as f64
        }

        fn range(&mut self, low: usize, high: usize) -> usize {
            low + (self.next() as usize % (high - low + 1))
        }
    }

    #[test]
    fn randomized_stress_benchmark() {
        let mut rng = Rng(0x5eed_5eed_5eed_5eed);
        let mut max_pivots = 0usize;
        let mut max_micros = 0u64;
        let mut max_residual = 0.0f64;
        for instance in 0..1000 {
            let pool_count = rng.range(5, 17);
            let pools: Vec<ReserveLpPool> = (0..pool_count)
                .map(|p| {
                    let reset = rng.f64() * HORIZON_HOURS;
                    let remaining = rng.f64() * 100.0;
                    let budget = 100.0 + rng.f64() * 2900.0;
                    lp_pool(&format!("p{p}"), reset, remaining, budget)
                })
                .collect();
            let group_count = rng.range(1, 5);
            let groups: Vec<ReserveLpGroup> = (0..group_count)
                .map(|g| {
                    // A nonempty random subset of pools.
                    let mut names: Vec<String> = (0..pool_count)
                        .filter(|_| rng.f64() < 0.55)
                        .map(|p| format!("p{p}"))
                        .collect();
                    if names.is_empty() {
                        names.push(format!("p{}", rng.range(0, pool_count - 1)));
                    }
                    let refs: Vec<&str> = names.iter().map(String::as_str).collect();
                    let weight = if g == group_count - 1 && rng.f64() < 0.4 {
                        0.95
                    } else {
                        1.0
                    };
                    group(&refs, &pools, weight)
                })
                .collect();
            let rates: Vec<f64> = (0..group_count).map(|_| rng.f64() * 50.0).collect();
            let outcome = solve_weekly_reserve_lp(&pools, &groups, &constant_demand(&rates));
            let ReserveSolveStatus::Solved {
                pivots,
                solve_micros,
            } = outcome.status
            else {
                panic!("instance {instance} failed to solve: {:?}", outcome.status);
            };
            let (stage1, stage2) = outcome.certificate_residuals.expect("certificates");
            let residual = stage1.max(stage2);
            assert!(residual < 1e-7, "instance {instance} residual {residual:e}");
            max_pivots = max_pivots.max(pivots);
            max_micros = max_micros.max(solve_micros);
            max_residual = max_residual.max(residual);
        }
        println!(
            "randomized stress (1000 instances): max_pivots={max_pivots} max_micros={max_micros} max_residual={max_residual:e} MAX_SIMPLEX_PIVOTS={MAX_SIMPLEX_PIVOTS}"
        );
        assert!(max_pivots < MAX_SIMPLEX_PIVOTS);
    }

    #[test]
    fn a_failed_certificate_publishes_empty_reserves() {
        let pools = vec![lp_pool("a", 24.0, 80.0, 1000.0)];
        let groups = vec![group(&["a"], &pools, 1.0)];
        let outcome =
            solve_weekly_reserve_lp_inner(&pools, &groups, &|_, t0, t1| 10.0 * (t1 - t0), true);
        assert!(
            matches!(outcome.status, ReserveSolveStatus::Failed { .. }),
            "{:?}",
            outcome.status
        );
        assert!(outcome.allocations.is_empty());
        assert!(outcome.connected_shortfalls_usd.is_empty());
    }

    fn week_window(
        remaining: Option<u8>,
        resets_at: Option<i64>,
        scope: Option<&str>,
    ) -> QuotaWindow {
        QuotaWindow {
            label: "Week".into(),
            remaining_percent: remaining,
            duration_seconds: Some(7 * 86_400),
            model_scope: scope.map(str::to_owned),
            used: None,
            limit: None,
            resets: None,
            resets_at_epoch_seconds: resets_at,
        }
    }

    fn measured_window(used: i64, limit: i64, resets_at: i64) -> QuotaWindow {
        QuotaWindow {
            used: Some(used),
            limit: Some(limit),
            ..week_window(None, Some(resets_at), None)
        }
    }

    fn report(
        profile_id: &str,
        harness: HarnessKind,
        windows: Vec<QuotaWindow>,
        identity_hash: Option<&str>,
        price: Option<u32>,
    ) -> ProfileQuota {
        ProfileQuota {
            monthly_price_usd: price,
            paid_credits: None,
            banked_resets: None,
            profile_id: profile_id.into(),
            harness,
            windows,
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: 9_999_000,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
            account_identity_hash: identity_hash.map(str::to_owned),
        }
    }

    fn choice(value: &str, name: &str) -> SessionConfigChoice {
        SessionConfigChoice {
            value: value.into(),
            name: name.into(),
            description: None,
        }
    }

    fn sub_profile(
        profile_id: &str,
        harness: HarnessKind,
        models: &[&str],
        windows: Vec<QuotaWindow>,
        identity_hash: Option<&str>,
        price: Option<u32>,
    ) -> ReserveProfileInput {
        ReserveProfileInput {
            profile_id: profile_id.into(),
            harness,
            may_consume_credits: false,
            models: models.iter().map(|m| choice(m, m)).collect(),
            model_efforts: BTreeMap::new(),
            report: Some(report(profile_id, harness, windows, identity_hash, price)),
        }
    }

    fn api_profile(profile_id: &str, harness: HarnessKind, models: &[&str]) -> ReserveProfileInput {
        let mut priced = sub_profile(profile_id, harness, models, Vec::new(), None, None);
        priced.report.as_mut().expect("report").extra = Some(API_LABEL.into());
        priced
    }

    fn role(name: &str, choices: &[(&str, HarnessKind)]) -> ReserveRoleInput {
        ReserveRoleInput {
            role: name.into(),
            choices: choices
                .iter()
                .map(|&(model, harness)| ReserveRoleChoice {
                    harness: Some(harness),
                    model: model.into(),
                    effort: None,
                })
                .collect(),
        }
    }

    /// A role whose configured model may run on any harness offering it.
    fn role_any(name: &str, models: &[&str]) -> ReserveRoleInput {
        ReserveRoleInput {
            role: name.into(),
            choices: models
                .iter()
                .map(|model| ReserveRoleChoice {
                    harness: None,
                    model: (*model).into(),
                    effort: None,
                })
                .collect(),
        }
    }

    #[test]
    fn shared_login_reports_coalesce_into_one_physical_pool() {
        let now = 10_000_000;
        let reset = now + 3 * 86_400;
        let profiles = ["codex", "codex-review_arms_rql", "codex-review_arms_rql-2"].map(|id| {
            sub_profile(
                id,
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![week_window(Some(0), Some(reset), None)],
                Some("deadbeef"),
                Some(200),
            )
        });
        let resolution = resolve_physical_pools(&profiles, now);
        assert_eq!(resolution.pools.len(), 1);
        let pool = &resolution.pools[0];
        assert_eq!(pool.identity.account_key, "acct:deadbeef");
        assert_eq!(pool.member_profiles.len(), 3);
        // One pool means the account's refill is credited exactly once.
        for id in ["codex", "codex-review_arms_rql", "codex-review_arms_rql-2"] {
            assert_eq!(
                resolution.profile_to_pool[&(id.to_owned(), None)],
                pool.identity
            );
        }
    }

    #[test]
    fn same_reset_and_reading_coalesce_without_an_account_id() {
        let now = 10_000_000;
        let reset = now + 86_400;
        let profiles = vec![
            sub_profile(
                "codex-a",
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![measured_window(597, 1000, reset)],
                None,
                Some(200),
            ),
            // 40.0% remaining within 0.5 points and 60s of codex-a.
            sub_profile(
                "codex-b",
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![week_window(Some(40), Some(reset + 60), None)],
                None,
                Some(200),
            ),
            // Same harness but a reset hours away: a different account.
            sub_profile(
                "codex-c",
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![week_window(Some(40), Some(reset + 3600), None)],
                None,
                Some(200),
            ),
            // A different harness never coalesces with a Codex reading.
            sub_profile(
                "claude-a",
                HarnessKind::Claude,
                &["claude-opus-5-5"],
                vec![measured_window(597, 1000, reset)],
                None,
                Some(200),
            ),
        ];
        let resolution = resolve_physical_pools(&profiles, now);
        assert_eq!(resolution.pools.len(), 3);
        let coalesced = resolution
            .pools
            .iter()
            .find(|pool| pool.identity.account_key == "coalesced:Codex:codex-a")
            .expect("coalesced pool");
        assert_eq!(coalesced.member_profiles, ["codex-a", "codex-b"]);
        for (id, key) in [
            ("codex-c", "profile:codex-c"),
            ("claude-a", "profile:claude-a"),
        ] {
            assert_eq!(
                resolution.profile_to_pool[&(id.to_owned(), None)].account_key,
                key
            );
        }
    }

    const TEST_NOW: i64 = 86_400 * 100_000;

    fn demand_bucket(
        role: &str,
        profile: &str,
        model: &str,
        hour_start: i64,
        usd: f64,
        pinned: Option<&str>,
    ) -> HourlyRoleDemandBucket {
        HourlyRoleDemandBucket {
            hour_start_ms: hour_start,
            profile_id: Some(profile.into()),
            role: role.into(),
            model: Some(model.into()),
            pinned_session_id: pinned.map(str::to_owned),
            priced_usd: usd,
            priced_turns: 1,
            unpriced_turns: 0,
        }
    }

    /// Hourly buckets of `usd_per_hour` spread over the trailing `hours`.
    fn spread_buckets(
        role: &str,
        profile: &str,
        model: &str,
        usd_per_hour: f64,
        hours: i64,
        pinned: Option<&str>,
    ) -> Vec<HourlyRoleDemandBucket> {
        let current_hour = TEST_NOW * 1000;
        (0..hours)
            .map(|n| {
                demand_bucket(
                    role,
                    profile,
                    model,
                    current_hour - n * HOUR_MS,
                    usd_per_hour,
                    pinned,
                )
            })
            .collect()
    }

    fn budgets(entries: &[(&str, Option<u32>, f64)]) -> BTreeMap<(String, Option<u32>), f64> {
        entries
            .iter()
            .map(|(provider, price, budget)| (((*provider).to_owned(), *price), *budget))
            .collect()
    }

    #[test]
    fn shortage_week_reserves_openai_fully_for_subscription_only_roles() {
        let codex = ["codex", "codex2", "codex3", "codex4", "codex5", "codex6"];
        let resets = [12, 24, 48, 72, 144, 96];
        let remaining = [0u8, 10, 0, 0, 51, 0];
        let mut profiles: Vec<ReserveProfileInput> = codex
            .iter()
            .zip(resets.iter())
            .zip(remaining.iter())
            .map(|((&id, &reset_hours), &rem)| {
                sub_profile(
                    id,
                    HarnessKind::Codex,
                    &["gpt-6.1-terra"],
                    vec![week_window(
                        Some(rem),
                        Some(TEST_NOW + reset_hours * 3600),
                        None,
                    )],
                    Some(&format!("hash-{id}")),
                    Some(200),
                )
            })
            .collect();
        profiles.push(sub_profile(
            "kimi",
            HarnessKind::Kimi,
            &["kimi-k3.1-pro"],
            vec![week_window(Some(67), Some(TEST_NOW + 120 * 3600), None)],
            None,
            None,
        ));
        profiles.push(api_profile("dsh", HarnessKind::Dsh, &["deepseek-flash"]));
        profiles.push(sub_profile(
            "grok",
            HarnessKind::Grok,
            &["grok-4.7"],
            vec![week_window(Some(80), Some(TEST_NOW + 144 * 3600), None)],
            None,
            None,
        ));
        let roles = vec![
            role("primary", &[("gpt-6.1-terra", HarnessKind::Codex)]),
            role("reviewer", &[("gpt-6.1-terra", HarnessKind::Codex)]),
            role(
                "straightforward",
                &[
                    ("gpt-6.1-terra", HarnessKind::Codex),
                    ("grok-4.7", HarnessKind::Grok),
                ],
            ),
            role(
                "subtle",
                &[
                    ("kimi-k3.1-pro", HarnessKind::Kimi),
                    ("deepseek-flash", HarnessKind::Dsh),
                    ("gpt-6.1-terra", HarnessKind::Codex),
                ],
            ),
        ];
        // Reviewer demand of $50/hour over the whole week: the pre-refill
        // demand (12h * $50 = $600) exceeds the $590 the two live accounts
        // hold, so the current cycles reserve fully.
        let buckets = spread_buckets("reviewer", "codex5", "gpt-6.1-terra", 50.0, 168, None);
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &budgets(&[("OpenAI", Some(200), 1000.0), ("xAI", None, 500.0)]),
            &BTreeMap::new(),
            0.5,
            TEST_NOW,
        );
        assert!(
            matches!(plan.status, ReserveSolveStatus::Solved { .. }),
            "{:?}",
            plan.status
        );
        let codex_group: ProtectedGroupKey = codex
            .iter()
            .map(|id| PoolIdentity {
                account_key: format!("acct:hash-{id}"),
                model_scope: None,
            })
            .collect();
        assert_eq!(
            plan.role_membership["subtle"],
            RoleReserveMembership::Flexible
        );
        for role in ["primary", "orchestrator", "reviewer"] {
            assert_eq!(
                plan.role_membership[role],
                RoleReserveMembership::Protected(codex_group.clone()),
                "{role}"
            );
        }
        let sf_group = plan.role_membership["straightforward"].clone();
        let RoleReserveMembership::Protected(sf_key) = &sf_group else {
            panic!("straightforward must be protected");
        };
        assert!(sf_key.is_superset(&codex_group));
        assert!(sf_key.contains(&PoolIdentity {
            account_key: "profile:grok".into(),
            model_scope: None,
        }));

        let pool_of = |id: &str| plan.pool_identity_for_profile(id, None).expect(id);
        let codex5 = pool_of("codex5");
        let codex2 = pool_of("codex2");
        let grok = pool_of("grok");
        // The two live accounts reserve their full current cycles.
        let reserved5 = plan.pools[&codex5].total_reserved_pct;
        let reserved2 = plan.pools[&codex2].total_reserved_pct;
        assert!(
            (reserved5 - 50.0).abs() < 1e-6,
            "codex5 reserve {reserved5}"
        );
        assert!((reserved2 - 9.0).abs() < 1e-6, "codex2 reserve {reserved2}");
        // Flexible subtle sees every point of the OpenAI reserve; the
        // protected group sees none of its own.
        assert_eq!(
            plan.reserve_against(&codex5, &RoleReserveMembership::Flexible),
            reserved5
        );
        assert_eq!(
            plan.reserve_against(&codex2, &RoleReserveMembership::Flexible),
            reserved2
        );
        assert_eq!(
            plan.reserve_against(
                &codex5,
                &RoleReserveMembership::Protected(codex_group.clone())
            ),
            0.0
        );
        // straightforward steers onto grok: no reserve there against its own
        // group, and the whole OpenAI reserve against it on codex pools.
        assert_eq!(plan.reserve_against(&grok, &sf_group), 0.0);
        assert_eq!(plan.reserve_against(&codex5, &sf_group), reserved5);
        // A shortage this deep reports a connected-component shortfall.
        assert!(!plan.connected_shortfalls_usd.is_empty());
    }

    #[test]
    fn healthy_week_reserves_only_the_inflated_reviewer_share() {
        let codex = ["codex", "codex2", "codex3", "codex4", "codex5"];
        let mut profiles: Vec<ReserveProfileInput> = codex
            .iter()
            .map(|&id| {
                sub_profile(
                    id,
                    HarnessKind::Codex,
                    &["gpt-6.1-terra"],
                    vec![week_window(Some(80), Some(TEST_NOW + 144 * 3600), None)],
                    Some(&format!("hash-{id}")),
                    Some(200),
                )
            })
            .collect();
        profiles.push(sub_profile(
            "kimi",
            HarnessKind::Kimi,
            &["kimi-k3.1-pro"],
            vec![week_window(Some(67), Some(TEST_NOW + 120 * 3600), None)],
            None,
            None,
        ));
        profiles.push(api_profile("dsh", HarnessKind::Dsh, &["deepseek-flash"]));
        let roles = vec![
            role("primary", &[("gpt-6.1-terra", HarnessKind::Codex)]),
            role("reviewer", &[("gpt-6.1-terra", HarnessKind::Codex)]),
            role(
                "subtle",
                &[
                    ("kimi-k3.1-pro", HarnessKind::Kimi),
                    ("deepseek-flash", HarnessKind::Dsh),
                ],
            ),
        ];
        // Reviewer at ~11% of the 5-account $5,000 pool: $550/week evenly.
        let usd_per_hour = 550.0 / 168.0;
        let buckets = spread_buckets(
            "reviewer",
            "codex5",
            "gpt-6.1-terra",
            usd_per_hour,
            168,
            None,
        );
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &budgets(&[("OpenAI", Some(200), 1000.0)]),
            &BTreeMap::new(),
            0.5,
            TEST_NOW,
        );
        assert!(
            matches!(plan.status, ReserveSolveStatus::Solved { .. }),
            "{:?}",
            plan.status
        );
        assert!(plan.connected_shortfalls_usd.is_empty());
        // k_eff = 1.5 at an 11% share: the pool reserves ~16.5% spread evenly
        // across the five equal accounts, leaving >60% surplus for subtle.
        for id in codex {
            let pool = plan.pool_identity_for_profile(id, None).expect(id);
            let reserved = plan.pools[&pool].total_reserved_pct;
            assert!(
                (13.0..=17.0).contains(&reserved),
                "{id} reserves {reserved}%"
            );
            assert!(80.0 - 1.0 - reserved > 60.0, "{id} surplus");
            assert_eq!(
                plan.reserve_against(&pool, &RoleReserveMembership::Flexible),
                reserved
            );
        }
    }

    #[test]
    fn pinned_legacy_session_reserves_its_move_peer_set() {
        let mut profiles = vec![
            sub_profile(
                "gemini",
                HarnessKind::Antigravity,
                &["gemini-4-neon"],
                vec![week_window(
                    Some(80),
                    Some(TEST_NOW + 144 * 3600),
                    Some("gemini"),
                )],
                Some("hash-gemini"),
                None,
            ),
            sub_profile(
                "gemini2",
                HarnessKind::Antigravity,
                &["gemini-4-neon"],
                vec![week_window(
                    Some(80),
                    Some(TEST_NOW + 144 * 3600),
                    Some("gemini"),
                )],
                Some("hash-gemini2"),
                None,
            ),
            sub_profile(
                "codex5",
                HarnessKind::Codex,
                &["gpt-6.1-sol"],
                vec![week_window(Some(80), Some(TEST_NOW + 144 * 3600), None)],
                Some("hash-codex5"),
                Some(200),
            ),
        ];
        let roles = vec![
            role("primary", &[("gpt-6.1-sol", HarnessKind::Codex)]),
            role("reviewer", &[("gpt-6.1-sol", HarnessKind::Codex)]),
        ];
        // The legacy orchestrator's turns stay out of Configured(primary):
        // $200 pinned to gemini, $100 of ordinary primary demand on codex.
        let mut buckets = spread_buckets(
            "orchestrator",
            "gemini",
            "gemini-4-neon",
            200.0 / 168.0,
            168,
            Some("session-legacy"),
        );
        buckets.extend(spread_buckets(
            "primary",
            "codex5",
            "gpt-6.1-sol",
            100.0 / 168.0,
            168,
            None,
        ));
        let pinned = BTreeMap::from([(
            "session-legacy".to_owned(),
            ("gemini".to_owned(), Some("gemini-4-neon".to_owned())),
        )]);
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &budgets(&[("Google", None, 1000.0), ("OpenAI", Some(200), 1000.0)]),
            &pinned,
            0.5,
            TEST_NOW,
        );
        assert!(
            matches!(plan.status, ReserveSolveStatus::Solved { .. }),
            "{:?}",
            plan.status
        );
        // The pinned group covers the same-provider Move peer set.
        let gemini_pool = PoolIdentity {
            account_key: "acct:hash-gemini".into(),
            model_scope: Some("gemini".into()),
        };
        let gemini2_pool = PoolIdentity {
            account_key: "acct:hash-gemini2".into(),
            model_scope: Some("gemini".into()),
        };
        let pinned_group: ProtectedGroupKey =
            BTreeSet::from([gemini_pool.clone(), gemini2_pool.clone()]);
        // k_eff = 1.5 at a 10% share: $300 of demand, of which the pre-reset
        // 144/168 share ($257.14) reserves against the current cycles, split
        // evenly over the two equal Gemini accounts (12.857 points each).
        for pool in [&gemini_pool, &gemini2_pool] {
            let reserved = plan.pools[pool].total_reserved_pct;
            assert!(
                (reserved - 12.857).abs() < 0.05,
                "{pool:?} reserves {reserved}"
            );
            assert_eq!(
                plan.reserve_against(
                    pool,
                    &RoleReserveMembership::Protected(pinned_group.clone())
                ),
                0.0
            );
        }
        // Configured(primary) keeps only its own $100 -> $150 -> 12.857% of
        // the single codex pool's current cycle, unpolluted by the legacy
        // session's $200.
        let codex_pool = plan
            .pool_identity_for_profile("codex5", None)
            .expect("codex5");
        let reserved = plan.pools[&codex_pool].total_reserved_pct;
        assert!(
            (reserved - 12.857).abs() < 0.05,
            "codex5 reserves {reserved}"
        );
        profiles.clear();
    }

    // Hard-won: ac0842d: a configured model was pinned to one harness, so an
    // alias offered by two harnesses left one of its pools unprotected and a
    // paid fallback on another harness looked subscription-only.
    #[test]
    fn aliases_resolve_across_harnesses_and_paid_fallbacks_stay_flexible() {
        let reset = TEST_NOW + 144 * 3600;
        let profiles = vec![
            ReserveProfileInput {
                profile_id: "claude".into(),
                harness: HarnessKind::Claude,
                may_consume_credits: false,
                models: vec![choice("opus", "Claude Opus 5.5")],
                model_efforts: BTreeMap::new(),
                report: Some(report(
                    "claude",
                    HarnessKind::Claude,
                    vec![week_window(Some(80), Some(reset), None)],
                    Some("hash-claude"),
                    Some(200),
                )),
            },
            ReserveProfileInput {
                profile_id: "agy".into(),
                harness: HarnessKind::Antigravity,
                may_consume_credits: false,
                models: vec![choice("claude-opus-5-5", "Claude Opus 5.5")],
                model_efforts: BTreeMap::new(),
                report: Some(report(
                    "agy",
                    HarnessKind::Antigravity,
                    vec![week_window(Some(80), Some(reset), None)],
                    Some("hash-agy"),
                    None,
                )),
            },
            sub_profile(
                "codex",
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![week_window(Some(80), Some(reset), None)],
                Some("hash-codex"),
                Some(200),
            ),
            api_profile("opencode", HarnessKind::OpenCode, &["gpt-6.1-terra"]),
        ];
        let roles = vec![
            role_any("subtle", &["gpt-6.1-terra"]),
            role_any("oracle", &["claude-opus-5-5"]),
            ReserveRoleInput {
                role: "reviewer".into(),
                choices: vec![ReserveRoleChoice {
                    harness: None,
                    model: "Claude Opus 5.5".into(),
                    effort: None,
                }],
            },
        ];
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &[],
            &BTreeMap::new(),
            &BTreeMap::new(),
            &BTreeMap::new(),
            0.5,
            TEST_NOW,
        );
        let both: ProtectedGroupKey = BTreeSet::from([
            PoolIdentity {
                account_key: "acct:hash-claude".into(),
                model_scope: None,
            },
            PoolIdentity {
                account_key: "acct:hash-agy".into(),
                model_scope: None,
            },
        ]);
        assert_eq!(
            plan.role_membership["oracle"],
            RoleReserveMembership::Protected(both.clone())
        );
        for key in ["Claude Opus 5.5", "claude-opus-5-5", "opus"] {
            assert_eq!(
                plan.reviewer_leg_membership.get(key),
                Some(&RoleReserveMembership::Protected(both.clone())),
                "{key}"
            );
        }
        assert_eq!(
            plan.role_membership["subtle"],
            RoleReserveMembership::Flexible,
            "an OpenCode paid fallback must make the role flexible"
        );
    }

    // Hard-won: ac0842d: a usage-priced reviewer leg's turns were added to the
    // only protected reviewer leg because that leg was the sole protected key.
    #[test]
    fn paid_reviewer_legs_do_not_inflate_protected_reviewer_reserves() {
        let profiles = vec![
            sub_profile(
                "codex",
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![week_window(Some(80), Some(TEST_NOW + 144 * 3600), None)],
                Some("hash-codex"),
                Some(200),
            ),
            api_profile("dsh", HarnessKind::Dsh, &["deepseek-flash"]),
        ];
        let roles = vec![role(
            "reviewer",
            &[
                ("gpt-6.1-terra", HarnessKind::Codex),
                ("deepseek-flash", HarnessKind::Dsh),
            ],
        )];
        let build = |buckets: &[HourlyRoleDemandBucket]| {
            build_cross_role_reserve_plan(
                &roles,
                &profiles,
                PowerRankingSnapshot::baseline(),
                buckets,
                &BTreeMap::new(),
                &budgets(&[("OpenAI", Some(200), 1000.0)]),
                &BTreeMap::new(),
                0.5,
                TEST_NOW,
            )
        };
        let codex_pool = PoolIdentity {
            account_key: "acct:hash-codex".into(),
            model_scope: None,
        };
        let paid_turns = spread_buckets("reviewer", "dsh", "deepseek-flash", 100.0, 168, None);
        let plan = build(&paid_turns);
        assert!(
            plan.pools
                .get(&codex_pool)
                .is_none_or(|allocation| allocation.total_reserved_pct == 0.0),
            "paid reviewer demand must not reserve the Codex reviewer pool: {:?}",
            plan.pools.get(&codex_pool)
        );
        let protected_turns =
            spread_buckets("reviewer", "codex", "gpt-6.1-terra", 100.0, 168, None);
        let plan = build(&protected_turns);
        assert!(
            plan.pools[&codex_pool].total_reserved_pct > 0.0,
            "Codex reviewer demand must still reserve its own pool"
        );
    }

    /// A role whose single model choice may run on any harness offering it.
    fn role_with_effort(name: &str, model: &str, effort: Option<&str>) -> ReserveRoleInput {
        ReserveRoleInput {
            role: name.into(),
            choices: vec![ReserveRoleChoice {
                harness: None,
                model: model.into(),
                effort: effort.map(str::to_owned),
            }],
        }
    }

    // Hard-won: a1d2df9: a paid fallback that cannot serve the configured
    // effort still made a subscription-only role Flexible.
    #[test]
    fn a_paid_fallback_without_the_configured_effort_keeps_the_role_protected() {
        let reset = TEST_NOW + 5 * 86_400;
        let mut dsh = api_profile("dsh", HarnessKind::Dsh, &["gpt-6.1-terra"]);
        dsh.model_efforts.insert(
            "gpt-6.1-terra".into(),
            vec!["low".to_owned(), "medium".to_owned()],
        );
        let profiles = vec![
            sub_profile(
                "codex",
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                vec![week_window(Some(50), Some(reset), None)],
                Some("hash-codex"),
                Some(200),
            ),
            dsh,
        ];
        let codex_pool = PoolIdentity {
            account_key: "acct:hash-codex".into(),
            model_scope: None,
        };
        let plan_for = |effort: Option<&str>| {
            build_cross_role_reserve_plan(
                &[role_with_effort("primary", "gpt-6.1-terra", effort)],
                &profiles,
                PowerRankingSnapshot::baseline(),
                &[],
                &BTreeMap::new(),
                &BTreeMap::new(),
                &BTreeMap::new(),
                0.5,
                TEST_NOW,
            )
        };
        assert_eq!(
            plan_for(Some("xhigh")).role_membership["primary"],
            RoleReserveMembership::Protected(BTreeSet::from([codex_pool.clone()])),
            "a paid fallback with no xhigh effort is not a paid fallback"
        );
        for effort in [Some("medium"), None] {
            assert_eq!(
                plan_for(effort).role_membership["primary"],
                RoleReserveMembership::Flexible,
                "{effort:?} is served by the paid fallback"
            );
        }
    }

    // Hard-won: d1711baa8: a subscription with included weekly windows was
    // treated as a paid fallback, draining no subscription balance and
    // stripping protection from a subscription-only role.
    #[test]
    fn included_subscription_windows_keep_credits_from_flexing_a_role() {
        let reset = TEST_NOW + 144 * 3600;
        let codex_pool = PoolIdentity {
            account_key: "acct:hash-codex".into(),
            model_scope: None,
        };
        let credit_profile = |profile_id: &str, windows: Vec<QuotaWindow>| {
            let mut profile = sub_profile(
                profile_id,
                HarnessKind::Codex,
                &["gpt-6.1-terra"],
                windows,
                Some("hash-codex"),
                Some(200),
            );
            profile.may_consume_credits = true;
            profile.report.as_mut().expect("report").paid_credits = Some(PaidCredits::Unlimited);
            profile
        };
        let subscription = sub_profile(
            "codex-sub",
            HarnessKind::Codex,
            &["gpt-6.1-terra"],
            vec![week_window(Some(80), Some(reset), None)],
            Some("hash-codex"),
            Some(200),
        );
        let buckets = spread_buckets("primary", "codex-sub", "gpt-6.1-terra", 50.0, 168, None);
        let plan_for = |profiles: &[ReserveProfileInput]| {
            build_cross_role_reserve_plan(
                &[role("primary", &[("gpt-6.1-terra", HarnessKind::Codex)])],
                profiles,
                PowerRankingSnapshot::baseline(),
                &buckets,
                &BTreeMap::new(),
                &budgets(&[("OpenAI", Some(200), 1000.0)]),
                &BTreeMap::new(),
                0.5,
                TEST_NOW,
            )
        };
        let included = plan_for(&[credit_profile(
            "codex-sub",
            vec![week_window(Some(40), Some(reset), None)],
        )]);
        assert_eq!(
            included.role_membership["primary"],
            RoleReserveMembership::Protected(BTreeSet::from([codex_pool.clone()])),
            "a subscription with included windows stays protected despite usable credits"
        );
        assert!(
            included.pools[&codex_pool].total_reserved_pct > 0.0,
            "the protected role still reserves its own demand"
        );
        let credit_only = credit_profile("codex-credit", Vec::new());
        assert_eq!(
            plan_for(&[subscription.clone(), credit_only]).role_membership["primary"],
            RoleReserveMembership::Flexible,
            "a windowless credit-only profile is still a paid fallback"
        );
        let usage = api_profile("codex-api", HarnessKind::Codex, &["gpt-6.1-terra"]);
        assert_eq!(
            plan_for(&[subscription, usage]).role_membership["primary"],
            RoleReserveMembership::Flexible,
            "a usage-priced profile is still a paid fallback"
        );
    }

    // Hard-won: d1711baa8: `orchestrator` copied primary's membership
    // wholesale, so a paid non-delegating choice made the orchestrator
    // Flexible even though it can only run on the delegating subscription
    // harness.
    #[test]
    fn orchestrator_resolves_only_over_delegation_capable_harnesses() {
        let profiles = vec![
            api_profile("kimi-paid", HarnessKind::Kimi, &["kimi-k3.1-pro"]),
            sub_profile(
                "agy",
                HarnessKind::Antigravity,
                &["gemini-4-neon"],
                vec![week_window(Some(80), Some(TEST_NOW + 144 * 3600), None)],
                Some("hash-agy"),
                None,
            ),
        ];
        let roles = vec![role(
            "primary",
            &[
                ("kimi-k3.1-pro", HarnessKind::Kimi),
                ("gemini-4-neon", HarnessKind::Antigravity),
            ],
        )];
        let buckets = spread_buckets(
            "orchestrator",
            "agy",
            "gemini-4-neon",
            200.0 / 168.0,
            168,
            None,
        );
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &budgets(&[("Google", None, 1000.0)]),
            &BTreeMap::new(),
            0.5,
            TEST_NOW,
        );
        let agy_pool = PoolIdentity {
            account_key: "acct:hash-agy".into(),
            model_scope: None,
        };
        assert_eq!(
            plan.role_membership["primary"],
            RoleReserveMembership::Flexible,
            "the usage-priced Kimi choice makes primary paid-flexible"
        );
        assert_eq!(
            plan.role_membership["orchestrator"],
            RoleReserveMembership::Protected(BTreeSet::from([agy_pool.clone()])),
            "orchestrator can only run on the delegating Antigravity harness"
        );
        assert!(
            plan.pools[&agy_pool].total_reserved_pct > 0.0,
            "orchestrator turns reserve the Antigravity subscription"
        );
    }

    // Hard-won: d1711baa8: eligible primary pools came only from a Protected
    // membership, so a flexible primary made every active primary session on
    // a still-configured subscription pool look like a legacy pin.
    #[test]
    fn legacy_pin_detection_keeps_pools_the_current_primary_still_offers() {
        let reset = TEST_NOW + 144 * 3600;
        let profiles = vec![
            api_profile("dsh", HarnessKind::Dsh, &["deepseek-flash"]),
            sub_profile(
                "codex",
                HarnessKind::Codex,
                &["gpt-6.1-sol"],
                vec![week_window(Some(80), Some(reset), None)],
                Some("hash-codex"),
                Some(200),
            ),
            sub_profile(
                "agy",
                HarnessKind::Antigravity,
                &["gemini-4-neon"],
                vec![week_window(Some(80), Some(reset), None)],
                Some("hash-agy"),
                None,
            ),
        ];
        let roles = vec![role(
            "primary",
            &[
                ("deepseek-flash", HarnessKind::Dsh),
                ("gpt-6.1-sol", HarnessKind::Codex),
            ],
        )];
        let mut buckets = spread_buckets(
            "primary",
            "codex",
            "gpt-6.1-sol",
            100.0 / 168.0,
            168,
            Some("session-primary"),
        );
        buckets.extend(spread_buckets(
            "orchestrator",
            "agy",
            "gemini-4-neon",
            200.0 / 168.0,
            168,
            Some("session-legacy"),
        ));
        let pinned = BTreeMap::from([
            (
                "session-primary".to_owned(),
                ("codex".to_owned(), Some("gpt-6.1-sol".to_owned())),
            ),
            (
                "session-legacy".to_owned(),
                ("agy".to_owned(), Some("gemini-4-neon".to_owned())),
            ),
        ]);
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &budgets(&[("OpenAI", Some(200), 1000.0), ("Google", None, 1000.0)]),
            &pinned,
            0.5,
            TEST_NOW,
        );
        let codex_pool = PoolIdentity {
            account_key: "acct:hash-codex".into(),
            model_scope: None,
        };
        let agy_pool = PoolIdentity {
            account_key: "acct:hash-agy".into(),
            model_scope: None,
        };
        assert_eq!(
            plan.role_membership["primary"],
            RoleReserveMembership::Flexible
        );
        assert!(
            !plan
                .pinned_session_membership
                .contains_key("session-primary"),
            "a primary session on a still-offered pool is not a legacy pin"
        );
        assert!(
            plan.pools
                .get(&codex_pool)
                .is_none_or(|allocation| allocation.total_reserved_pct == 0.0),
            "the primary session on Codex must reserve none of its own pool"
        );
        assert_eq!(
            plan.pinned_session_membership["session-legacy"],
            RoleReserveMembership::Protected(BTreeSet::from([agy_pool.clone()])),
            "a session on a pool the config no longer offers stays pinned"
        );
        assert!(
            plan.pools[&agy_pool].total_reserved_pct > 0.0,
            "the legacy Antigravity session still reserves its own pool"
        );
    }

    // Hard-won: a1d2df9: a pool's first advertised model with API-only pricing
    // stopped the weekly-budget search, excluding the pool from LP supply.
    #[test]
    fn a_pool_finds_a_weekly_budget_past_a_model_with_only_api_pricing() {
        let reset = TEST_NOW + 5 * 86_400;
        // `muse-ember-1.0` sorts first and has an API rate but no weekly
        // subscription budget; the `opus` alias sorts after it and resolves to
        // a model that does have one.
        let profiles = vec![ReserveProfileInput {
            profile_id: "claude".into(),
            harness: HarnessKind::Claude,
            may_consume_credits: false,
            models: vec![
                choice("muse-ember-1.0", "Muse Ember 1.0"),
                choice("opus", "Claude Opus 5.5"),
            ],
            model_efforts: BTreeMap::new(),
            report: Some(report(
                "claude",
                HarnessKind::Claude,
                vec![week_window(Some(100), Some(reset), None)],
                Some("hash-claude"),
                Some(200),
            )),
        }];
        let roles = vec![role("primary", &[("Claude Opus 5.5", HarnessKind::Claude)])];
        let buckets = spread_buckets("primary", "claude", "claude-opus-5-5", 20.0, 168, None);
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &BTreeMap::new(),
            &BTreeMap::new(),
            0.5,
            TEST_NOW,
        );
        assert!(
            matches!(plan.status, ReserveSolveStatus::Solved { .. }),
            "{:?}",
            plan.status
        );
        let pool = plan
            .pool_identity_for_profile("claude", None)
            .expect("claude pool");
        assert!(
            plan.pools[&pool].total_reserved_pct > 0.0,
            "the pool with a valid weekly budget must still be reserved"
        );
    }

    // Hard-won: ac0842d: a pinned orchestrator was excluded whenever any pool
    // of its profile overlapped the current primary, dropping its own reserve.
    #[test]
    fn pinned_session_scopes_select_only_its_own_model_pools() {
        let reset = TEST_NOW + 144 * 3600;
        let profiles = vec![ReserveProfileInput {
            profile_id: "agy".into(),
            harness: HarnessKind::Antigravity,
            may_consume_credits: false,
            models: vec![
                choice("gpt-6.1-sol", "GPT-6.1 Sol"),
                choice("gemini-4-neon", "Gemini 4 Neon"),
            ],
            model_efforts: BTreeMap::new(),
            report: Some(report(
                "agy",
                HarnessKind::Antigravity,
                vec![
                    week_window(Some(80), Some(reset), Some("claude,gpt")),
                    week_window(Some(80), Some(reset), Some("gemini,!argon")),
                ],
                Some("hash-agy"),
                None,
            )),
        }];
        let roles = vec![role_any("primary", &["gpt-6.1-sol"])];
        let pinned = BTreeMap::from([(
            "session-gemini".to_owned(),
            ("agy".to_owned(), Some("gemini-4-neon".to_owned())),
        )]);
        let mut buckets = spread_buckets(
            "orchestrator",
            "agy",
            "gemini-4-neon",
            200.0 / 168.0,
            168,
            Some("session-gemini"),
        );
        buckets.extend(spread_buckets(
            "primary",
            "agy",
            "gpt-6.1-sol",
            100.0 / 168.0,
            168,
            None,
        ));
        let build = |buckets: &[HourlyRoleDemandBucket], pinned| {
            build_cross_role_reserve_plan(
                &roles,
                &profiles,
                PowerRankingSnapshot::baseline(),
                buckets,
                &BTreeMap::new(),
                &budgets(&[("Google", None, 1000.0)]),
                pinned,
                0.5,
                TEST_NOW,
            )
        };
        let plan = build(&buckets, &pinned);
        let gpt_pool = PoolIdentity {
            account_key: "acct:hash-agy".into(),
            model_scope: Some("claude,gpt".into()),
        };
        let gemini_pool = PoolIdentity {
            account_key: "acct:hash-agy".into(),
            model_scope: Some("gemini,!argon".into()),
        };
        assert_eq!(
            plan.role_membership["primary"],
            RoleReserveMembership::Protected(BTreeSet::from([gpt_pool.clone()])),
            "only the claude,gpt scope offers the configured primary model"
        );
        assert_eq!(
            plan.pinned_session_membership["session-gemini"],
            RoleReserveMembership::Protected(BTreeSet::from([gemini_pool.clone()])),
            "the pinned Gemini orchestrator reserves its own scoped pool"
        );
        assert!(
            plan.pools[&gemini_pool].total_reserved_pct > 0.0,
            "the pinned session's Gemini turns reserve the Gemini scope"
        );
        let primary_only =
            spread_buckets("primary", "agy", "gpt-6.1-sol", 100.0 / 168.0, 168, None);
        let baseline = build(&primary_only, &BTreeMap::new());
        assert!(
            (plan.pools[&gpt_pool].total_reserved_pct
                - baseline.pools[&gpt_pool].total_reserved_pct)
                .abs()
                < 1e-9,
            "the pinned orchestrator's turns must not be folded into primary"
        );
    }

    #[test]
    fn antigravity_scoped_pools_are_isolated_and_unknown_supply_adds_no_capacity() {
        let profiles = vec![
            sub_profile(
                "agy",
                HarnessKind::Antigravity,
                &["gemini-4-neon", "argon-1"],
                vec![
                    week_window(Some(80), Some(TEST_NOW + 144 * 3600), Some("gemini,!argon")),
                    week_window(Some(50), Some(TEST_NOW + 144 * 3600), Some("argon")),
                ],
                Some("hash-agy"),
                None,
            ),
            // A weekly reading with unknown remaining contributes no LP
            // capacity but still resolves to an identity.
            sub_profile(
                "kimi2",
                HarnessKind::Kimi,
                &["kimi-k3.1-pro"],
                vec![week_window(None, None, None)],
                None,
                None,
            ),
        ];
        let roles = vec![
            role("primary", &[("argon-1", HarnessKind::Antigravity)]),
            role("reviewer", &[("gemini-4-neon", HarnessKind::Antigravity)]),
        ];
        let mut buckets = spread_buckets("primary", "agy", "argon-1", 100.0 / 168.0, 168, None);
        buckets.extend(spread_buckets(
            "reviewer",
            "agy",
            "gemini-4-neon",
            200.0 / 168.0,
            168,
            None,
        ));
        let plan = build_cross_role_reserve_plan(
            &roles,
            &profiles,
            PowerRankingSnapshot::baseline(),
            &buckets,
            &BTreeMap::new(),
            &budgets(&[("Google", None, 1000.0)]),
            &BTreeMap::new(),
            0.5,
            TEST_NOW,
        );
        assert!(
            matches!(plan.status, ReserveSolveStatus::Solved { .. }),
            "{:?}",
            plan.status
        );
        let gemini_pool = PoolIdentity {
            account_key: "acct:hash-agy".into(),
            model_scope: Some("gemini,!argon".into()),
        };
        let argon_pool = PoolIdentity {
            account_key: "acct:hash-agy".into(),
            model_scope: Some("argon".into()),
        };
        // The reviewer reserves only on the gemini scope (k=1.5, $300 of
        // weekly demand, of which the pre-reset 144/168 share reserves 25.7
        // points), the primary only on the argon scope ($150 -> 12.86 points
        // of the 49-point cap).
        let reserved_gemini = plan.pools[&gemini_pool].total_reserved_pct;
        let reserved_argon = plan.pools[&argon_pool].total_reserved_pct;
        assert!(
            (reserved_gemini - 25.714).abs() < 0.05,
            "gemini scope reserves {reserved_gemini}"
        );
        assert!(
            (reserved_argon - 12.857).abs() < 0.05,
            "argon scope reserves {reserved_argon}"
        );
        // The unknown kimi weekly window adds no LP pool and no reserve.
        let kimi_pool = plan
            .pool_identity_for_profile("kimi2", None)
            .expect("kimi2 identity");
        assert!(!plan.pools.contains_key(&kimi_pool));
        assert_eq!(
            plan.reserve_against(&kimi_pool, &RoleReserveMembership::Flexible),
            0.0
        );
    }
}
