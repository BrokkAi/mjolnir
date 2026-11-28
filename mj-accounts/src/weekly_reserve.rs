//! Cross-role weekly quota reservation: the Milestone 1 measurement
//! foundation. This module calibrates empirical weekly subscription budgets
//! from measured `quota_history` consumption paired with priced
//! `session_turn_usage` API-USD, computes uncensored hourly group demand
//! rates from the rolling bucket cache, and defines the core plan types the
//! Milestone 2 reserve solver fills in.

use std::collections::{BTreeMap, BTreeSet};

use mj_core::usage::{HOUR_MS, hour_start_ms};

use crate::database::HourlyRoleDemandBucket;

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
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RoleReserveMembership {
    Flexible,
    Protected(ProtectedGroupKey),
}

/// The quota reserved on one pool, in weekly percentage points, split by the
/// protected group it was reserved for.
#[derive(Debug, Clone, Default)]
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
#[derive(Debug, Clone, Default)]
pub struct CrossRoleReservePlan {
    pub computed_at_epoch_seconds: i64,
    pub safety_factor_k: f64,
    pub status: ReserveSolveStatus,
    pub profile_to_pool: BTreeMap<(String, Option<String>), PoolIdentity>,
    pub role_membership: BTreeMap<String, RoleReserveMembership>,
    pub reviewer_leg_membership: BTreeMap<String, RoleReserveMembership>,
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
