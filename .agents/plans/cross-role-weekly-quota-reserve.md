# Cross-Role Weekly Quota Reservation for Subscription-Only Roles

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Today, Mjolnir's automatic profile scheduler (`mj-accounts/src/profile_scheduler.rs`) evaluates each placement against a short single-task runway check and a fixed 1% reserve floor. It does not look ahead over the remaining days before each subscription account's weekly reset, and it does not coordinate quota across roles. As a result, when a provider's subscription pool is projected to run dry before reset (for example, when several OpenAI Codex accounts are already exhausted and only one or two accounts still have remaining weekly quota), a flexible role with cheaper alternatives such as `subtle` (configured with Moonshot `kimi`, usage-priced DeepSeek `dsh`, and OpenAI `gpt-6.1-terra`) continues drawing heavily from OpenAI because OpenAI passes the short single-task runway check and out-weights Moonshot inside the safe subscription tier, while usage-priced DeepSeek (`dsh`) sits strictly behind all safe subscriptions. That drains the remaining OpenAI weekly quota needed by subscription-only roles (`primary`, `orchestrator`, and mandatory `reviewers`) that have no paid API fallback.

After this change, Mjolnir automatically reserves enough current-cycle weekly subscription quota on each underlying physical subscription account to cover projected demand from subscription-only roles (and from active long-lived `primary` or `orchestrator` sessions still pinned to a retired subscription provider) through each account's upcoming reset, taking staggered multi-account refills into account. Flexible roles that have a paid API or overage-credit fallback (such as `subtle` with `dsh`) smoothly taper away as a contended pool approaches its reserve and drop that pool below Paid (Tier 4, behind Tier 0 safe subscriptions like `kimi` and Tier 2 paid APIs like `dsh`) once unreserved surplus reaches zero. Multi-provider subscription-only roles (such as `straightforward` on OpenAI and xAI) automatically steer onto their uncontended subscription provider (`grok`) when OpenAI is needed by single-provider roles (`primary`, `orchestrator`, `reviewers`). In healthy weeks where a provider has ample surplus above its protected demand, flexible roles continue draining expiring subscription quota freely with zero unnecessary paid spend. Operators can verify live reserves and solver health immediately in `mj quota` (which displays `(N% reserved)` beside remaining weekly quota when nonzero, and surfaces any reserve solver failure as a visible warning) and in structured daemon logs showing empirical weekly budgets, per-connected-component shortfall, and per-reason paid spills (`sub_cross_role_reserved`).

## Progress

- [x] (2026-11-28 21:00Z) Diagnosed live `subtle` placement behavior on production host (`codex5/gpt-6.1-terra` absorbing 78% of 24h OpenAI burn while 4 of 6 Codex accounts were exhausted and `kimi`/`dsh` sat idle) and mapped `mj-accounts/src/profile_scheduler.rs`, `mj-accounts/src/quota_telemetry.rs`, `mj-server/src/server/api/subagents.rs`, `mj-daemon/src/daemon/delegation.rs`, `mj-daemon/src/daemon/continuation/quota.rs`, and `mj-store/src/database/usage_report.rs`.
- [x] (2026-11-28 21:12Z) Benchmarked indexed `session_turn_usage` role-demand queries on the live 285,889-row SQLite store (63.5 ms for 24h, 815.2 ms for 7d using existing index `session_turn_usage_completed_time`) and measured empirical API-USD per 100% weekly quota across all subscription providers.
- [x] (2026-11-28 21:16Z) Authored initial self-contained ExecPlan at `.agents/plans/cross-role-weekly-quota-reserve.md` and sent it to MJ Advisor (`91233b0efdd193066e7b4eeb46c8db10`) for review.
- [x] (2026-11-28 21:27Z) Incorporated MJ Advisor review (`91233b0efdd193066e7b4eeb46c8db10`, verdict: "Build it" after fixing 5 section-A items and section-B tightening): real provider account deduplication (not `cache_identity`), refresh-time role-to-group classification (never derived from per-draw filtered candidates), explicit Move policy for flexible children onto reserved accounts (pending user choice between refusing vs allowing Move), out-of-sample + leave-one-account-out calibration backtest, percentile-based `k` selection rule capped below 100% share, 90% priced-turn coverage / 20-point minimum / `COALESCE(s.profile, sess.last_profile)` attribution, censored-hour denominator exclusion, off-lock LP solve with Dantzig+Bland pivot benchmarking, and visible solver-failure status in `mj quota`.
- [x] (2026-11-28 21:44Z) Milestone 1: Implemented indexed `load_hourly_role_demand_buckets` (`mj-store/src/database/usage.rs`, 25 tests passing), rolling 168-hour in-memory `RoleDemandCache` with off-lock 2-hour tail refresh (`mj-accounts/src/quota_telemetry.rs`, 11 tests passing), empirical weekly-budget calibrator and uncensored group rate estimator (`mj-accounts/src/weekly_reserve.rs`, 7 tests passing), and completed out-of-sample / LOO / percentile-`k` calibration on live `mj.sqlite3` (`calibration_report.md`, selecting `DEFAULT_SAFETY_FACTOR_K = 1.50` with per-group cap `if share >= 1.0 { 1.0 } else { k.min(0.95 / share).max(1.0) }`).
- [x] Milestone 2: Implement real account-identity hashing (`ProfileQuota.account_identity_hash`) + same-harness reset/reading fallback coalescing, implement pure-Rust certified two-stage volume-over-horizon-with-refills LP in `mj-accounts/src/weekly_reserve.rs` solved off the telemetry write lock, wire refresh-time reserve computation into `QuotaTelemetryStore` and `mj-daemon/src/daemon/delegation.rs` (plus config reload trigger), enforce refresh-time role-to-group reserves in `mj-accounts/src/profile_scheduler.rs`, fix `continuation/quota.rs` child category lookup and apply user-selected flexible-Move policy, and pass unit/parity/benchmark/integration tests.
- [x] (2026-11-28 22:40Z) Milestone 2 Slice B: unified off-lock `refresh_projections_and_reserves` in `QuotaTelemetryStore` (one 7-day `quota_history` load per profile, shared-login empirical pooling, censored-hour detection, certified LP outside the write lock, `reserved_percent` on projections, structured refresh logs), wired into `spawn_quota_telemetry_refresh` with live config/advertised models/power ranking/pinned sessions plus a `Notify` wake on `install_config`; scheduler reserve taper and Tier 4 demotion with `sub_cross_role_reserved`; child category fidelity in quota Move with Option B.
- [x] (2026-11-28 22:55Z) Milestone 3: additive `ProfileQuotaProjection.reserved_percent`, additive `QuotaSnapshot.reserve_solver_error` published from the reserve plan and rendered by `mj quota` as `(N% reserved)` and a visible solver-failure warning; focused scheduler/telemetry/continuation/CLI tests added; clippy/fmt/targeted suites green.

## Surprises & Discoveries

- Observation: Static benchmark `weekly_budget_usd` values in `mj-accounts/assets/power-ranking-baseline.json` diverge substantially from observed live consumption on several providers, which explained why earlier synthetic replays showed 6x to 14x overdraw errors and mis-estimated reviewer pool share at 75%.
  Evidence: Direct measurement from live `/api/v1/usage/report` on 2026-11-28 comparing measured `quota_history` weekly deltas against measured priced `session_turn_usage` API-USD over the trailing 24 hours:

      Anthropic ($100/mo): 18.0% consumed, $215.99 API -> $1,199.9 / 100% wk (baseline $1,140, 1.05x)
      Anthropic ($200/mo): 69.0% consumed, $1,480.16 API -> $2,145.2 / 100% wk (baseline $2,281, 0.94x)
      OpenAI    ($500/mo): 49.0% consumed, $757.40 API -> $1,545.7 / 100% wk (baseline $2,219 scaled, 0.70x)
      Google    (sub):     49.0% consumed, $537.92 API -> $1,097.8 / 100% wk (baseline $1,647, 0.67x)
      xAI       (sub):      6.0% consumed,  $28.33 API ->   $472.2 / 100% wk (baseline $1,415, 0.33x)
      Moonshot  (sub):     33.0% consumed,  $31.97 API ->    $96.9 / 100% wk (baseline   $297, 0.33x)

- Observation: Actual measured OpenAI role demand in the trailing 24 hours shows `subtle` consuming 78.0% ($590.29) of OpenAI burn while `reviewer` consumed 19.2% ($145.16, or roughly $1,016/week — about 11% of a 6-account Codex Pro pool at $1,546 per account, not 75%).
  Evidence: Live 24h `profile_role_usage` on 2026-11-28: OpenAI total $756.46 (`subtle` $590.29, `reviewer` $145.16, `straightforward` $14.60, `primary` $5.68, `orchestrator` $0.72); DeepSeek `subtle` $30.04; Moonshot `subtle` $31.97; Google `orchestrator` $324.39 + `primary` $211.98 (zero `subtle`).

- Observation: `QuotaRefreshRequest::cache_identity()` (`mj-accounts/src/quota.rs:75-102`) hashes `profile_id` together with harness, environment, and home directory, so it is unique per profile and does NOT identify a shared provider login.
  Evidence: MJ Advisor confirmed in `quota_history` that `codex`, `codex-review_arms_rql`, and `codex-review_arms_rql-2` have three distinct `cache_identity` hashes even though all three report 0% and identical reset epoch `1796303943`. Deduplicating on `cache_identity` would merge nothing and credit that account's refill three times.

- Observation: External (non-Mjolnir) burn over the trailing 7 days is negligible on Codex and Claude $200, and small on `claude5`.
  Evidence: MJ Advisor measured weekly-quota drops in intervals with zero Mjolnir turns over 7 days (`idle_burn.py`): Codex 3 of 478 points (0.6%), Claude $200 0 of 536 points (0%), Claude $100 (`claude5`) 16 of 110 points (14.5%). Where present, external burn shrinks the empirical budget slightly, which errs on the conservative (over-reserving) side.

- Observation: Of 68,551 completed turns in the trailing 7 days, 4,505 have `session_turn_selections.profile IS NULL`, and 4,123 of those (91.5%) are recovered by falling back to `sessions.last_profile`.
  Evidence: Read-only query on live `mj.sqlite3` on 2026-11-28: `(sel_null=0, sess_null=0): 45,925`, `(sel_null=0, sess_null=1): 18,121`, `(sel_null=1, sess_null=0): 4,123`, `(sel_null=1, sess_null=1): 382` (only 0.56% truly unattributed).

- Observation: Live subscription pools frequently hit saturation (0% remaining) across the trailing 7 days, which censors observed role demand if saturated hours are kept in rate denominators.
  Evidence: MJ Advisor measured that `codex`, `codex2`, `codex3`, and `codex4` each burned 93–100 points in 7 days, and five Claude $200 accounts burned 98–100 points. Excluding hours where all pools of a protected group were at 0% prevents starved hours from shrinking the group's measured demand rate.

- Observation: Existing SQLite index `session_turn_usage_completed_time` on `session_turn_usage(json_extract(body, '$.completed_at_ms'), session_id)` already supports fast time-bounded role-demand queries without any SQLite schema migration or full scan of `session_contexts`.
  Evidence: Read-only benchmark on the live 285,889-row `mj.sqlite3` database on 2026-11-28 returned `EXPLAIN QUERY PLAN: SEARCH u USING INDEX session_turn_usage_completed_time (<expr>>? AND <expr><?)` in 63.5 ms for 24 hours and 815.2 ms for 7 days. Incremental 2-hour tail refresh over a 168-hour in-memory hourly ring reduces steady-state 10-minute refresh work to under 10 ms.

- Observation: `mj-daemon/src/daemon/continuation/quota.rs:419-436` currently maps every non-oracle, non-reviewer child session to `"straightforward"` during same-provider quota Move, losing the distinction between `"subtle"` and `"straightforward"`, and `continuation/quota.rs:63-80` only generates same-harness subscription destinations so a Tier 4 fallback would still move a flexible child onto a reserved account unless explicitly blocked.
  Evidence: Direct inspection of `mj-daemon/src/daemon/continuation/quota.rs:63-80,419-436` and `mj-accounts/src/profile_scheduler.rs:432-469`; confirmed by MJ Advisor.

- Observation: Long-lived `primary` and `orchestrator` sessions continue taking turns on their existing profile even after `[subagents].primary` is changed in `config.toml` (for example, active Anthropic and Google orchestrators continued burning after `primary` was switched to `gpt-6.1-sol` at 10:42 CST).
  Evidence: Live 24h turn breakdown showed 3,574 Anthropic orchestrator turns, 1,328 Anthropic primary turns, 585 Google primary turns, and 294 Google orchestrator turns alongside 19 OpenAI primary turns four hours after switching `primary` to OpenAI.

- Observation: Milestone 1 out-of-sample and leave-one-account-out calibration on live `mj.sqlite3` (68,586 7-day turns, 91.16% priced) validated `(provider, plan_price)` pooling on non-shared accounts and directly quantified both the shared-login artifact and model-mix spread.
  Evidence: Leave-one-account-out errors in `.mj/agents/09dbe069dfda6370148908c80e5a76cb/calibration_report.md`: Claude $200 peers (`claude`, `claude3`, `claude6`, `claude7`) fell within `-10.6%` to `+4.9%`; Codex `gpt-6.1-terra`-dominated accounts (`codex`, `codex2`, `codex5`) fell within `-13.9%` to `-2.8%`; Codex `gpt-6.1-sol`/`gpt-6.2-sol`-dominated accounts (`codex3`, `codex4`) showed `+17.5%` to `+44.5%` (reflecting `sol` vs `terra` model mix, still vastly tighter than the earlier 6x–14x replay error); shared-login `codex-review_arms_rql-2` showed `-95.9%` error (36pp drop with $30 attributed turns), directly confirming that physical-account deduplication must pool all profiles sharing a login. Stationary P80–P85 multi-day actual/forecast ratios across OpenAI `reviewer` (8.83% pool share; 24h/48h/72h P80 `1.47–1.89`, P85 `1.58–2.06`) and Google `primary+orchestrator` (P80 `1.37–1.57`, P85 `1.58–1.77`) converge on `k = 1.50`. Post-switch `gpt-6.1-sol` `primary`/`orchestrator` sample was only 1 turn (insufficient to override bounded benchmark scaling).

## Decision Log

- Decision: Scope cross-role weekly reservation strictly to subscription-only (no-paid-fallback) roles plus active long-lived `primary`/`orchestrator` sessions pinned to a retired subscription provider, and solve only the weekly horizon here (keeping 5-hour burst admission separate). Drop the earlier unmeasured-role cold-start prior (zero 7-day demand reserves zero) — explicitly confirmed by user on 2026-11-28.
  Rationale: Directly honors the user's locked protection scope (no Big-M or dollar weights in the LP) and MJ Advisor's guidance to ship cross-role weekly reservation cleanly without coupling it to 5h admission changes. Dropping the cold-start prior avoids reserving quota for configured-but-unused roles like an uninvoked `oracle` (and roles that just moved providers already bring their 7-day cross-provider history with them).
  Date/Author: 2026-11-28 / User + MJ Advisor + Parent agent.

- Decision: Deduplicate physical subscription accounts in the LP using a hashed real provider account identifier (`ProfileQuota.account_identity_hash`, derived from Codex `account/read` and Claude `/api/oauth/profile` without storing PII), with a same-harness fallback that coalesces profiles sharing identical `resets_at_epoch_seconds` (within 120s jitter tolerance) and identical `remaining_pct` across their latest clean weekly readings, rather than using `cache_identity`.
  Rationale: Fixes MJ Advisor's A1 loophole: `cache_identity` hashes `profile_id` and home path, so shared-login profiles (`codex`, `codex-review_arms_rql`, `codex-review_arms_rql-2`) would otherwise have their refills counted multiple times.
  Date/Author: 2026-11-28 / MJ Advisor + Parent agent.

- Decision: Decide each role's protection status (`Flexible` vs `Protected(ProtectedGroupKey)`) once at telemetry refresh from global `Config` and live advertised capabilities, and look it up by role (and configured model for split reviewer legs) at draw time — never deriving `caller_group` from the draw's filtered candidate list.
  Rationale: Fixes MJ Advisor's A2 loophole: if `dsh` and `kimi` are temporarily ineligible/cooled at one draw, deriving from candidates would misclassify `subtle` as protected on Codex and let it drain the reserve; conversely, one cooled Codex account would break exact-set matching for a protected reviewer.
  Date/Author: 2026-11-28 / MJ Advisor + Parent agent.

- Decision: Allow already-running flexible children to complete same-provider quota Move onto Tier 4 reserved peers (`Option B`, confirmed by user on 2026-11-28) while fixing `continuation/quota.rs` to pass the child's real stored category (`subtle` vs `straightforward`) so Tier 4 reserve fallback is logged accurately; all new flexible placements remain strictly steered away from reserved pools onto unreserved subscriptions and paid API.
  Rationale: Resolves MJ Advisor's A3 trade-off per user preference: preserves "do not strand already-running agents" while bounding any leak strictly to pre-existing flexible children that started before the reserve engaged.
  Date/Author: 2026-11-28 / User + MJ Advisor + Parent agent.

- Decision: Calibrate per-account weekly quota capacity empirically from full 7-day pooled `quota_history` weekly consumption paired with `session_turn_usage` API-USD (using `COALESCE(s.profile, sess.last_profile)`), pooled by `(QuotaProvider, monthly_price_usd)`, requiring at least 20.0 weekly percentage points consumed and at least 90% priced turns (scaling by `total_turns / priced_turns` when between 90% and 100%, falling back to `power_ranking` below 20 points or 90% priced turns, with no arbitrary `[0.1x, 10x]` clamp). Validate out-of-sample (fit days 1–4, predict days 5–7) and leave-one-account-out (plus model-mix sensitivity).
  Rationale: Incorporates MJ Advisor's A4 and Section B findings: avoids circular in-sample testing, avoids integer-percent quantization noise on Codex/Kimi, avoids 2x unpriced-turn bias, attributes 91.5% of null-selection turns via `sessions.last_profile`, and avoids a meaningless wide clamp.
  Date/Author: 2026-11-28 / MJ Advisor + Parent agent.

- Decision: Select the safety multiplier `k` using the 80th–90th percentile of observed actual-over-forecast protected burn over multi-day horizons (widened grid up to `2.0`), capped so `k * protected_pool_share < 1.0`, while keeping the calibrated replay as a regression check rather than a Milestone 2 gate. Exclude censored hours (when all pools of a protected group were at 0%) from `rate_24h` and `rate_7d` denominators.
  Rationale: Incorporates MJ Advisor's A5 and censored-demand findings: 6 days of history cannot separate `{1.0..1.25}` in replay noise, the true reviewer share is ~11–30% rather than 75% (so moderate `k` like `1.25–1.5` does not claim the whole pool), and excluding 0%-saturated hours stops starvation from depressing measured demand when protection is needed most.
  Date/Author: 2026-11-28 / MJ Advisor + Parent agent.

- Decision: Group protected roles by their identical eligible subscription pool set `G` (`ProtectedGroupKey = BTreeSet<PoolIdentity>`), assign pinned legacy `primary`/`orchestrator` sessions their same-provider Move peer pool set (not a single profile), solve the two-stage LP completely outside the `QuotaTelemetryStore` write lock using Dantzig's steepest-edge/most-negative reduced-cost pivot rule with Bland fallback on degeneracy, benchmark real 17-pool and randomized solve latency/pivots to set a measured pivot cap, report shortfalls per connected component of overlapping groups, and surface any solver failure visibly in `mj quota`.
  Rationale: Incorporates all remaining MJ Advisor Section B notes: avoids draw-path lock contention, avoids slow Bland-only solving and arbitrary pivot guesses, accurately reflects that a pinned Gemini orchestrator can Move between `gemini` and `gemini2`, avoids arbitrary shortfall splits across overlapping equal-weight groups, and ensures an inactive reserve solver fails visibly rather than silently removing protection. Note known limits explicitly: the `0.95` multi-provider tie-breaker slightly mis-scales USD across providers (acceptable while `straightforward` is ~1.9% of OpenAI burn), protected callers remain drawable in Tier 4 under simultaneous shortage (steered, never blocked), and co-located roles inside one merged group (`primary` + `orchestrator` + `reviewer` on OpenAI-only) have no intra-group priority so `primary` can consume `reviewer`'s share of their shared reserve.
  Date/Author: 2026-11-28 / MJ Advisor + Parent agent.

- Decision: Apply a role's `cross_role_reserve_pct` both as a smooth headroom deduction in Tier 0 `u_long` weighting and as a hard gate in the weekly runway check that demotes reserved pools to Tier 4 (below Tier 2 Paid) with a dedicated `sub_cross_role_reserved` reason counter. Pools with `Unknown` weekly supply contribute `0` capacity to the LP and keep their existing Tier 1 (`Unknown`) scheduling behavior at draw time.
  Rationale: Smooth quadratic tapering prevents cliff-edge oscillation near the reserve boundary while draining expiring surplus in healthy weeks; Tier 4 demotion guarantees flexible roles route to unreserved subscriptions and paid API before touching reserved quota; `Unknown` pools preserve the user's locked `Unknown > Paid` rule without inventing phantom supply.
  Date/Author: 2026-11-28 / Parent agent.

- Decision: Lock `DEFAULT_SAFETY_FACTOR_K = 1.50` from the Milestone 1 stationary multi-day P80–P85 measurement (OpenAI `reviewer` P80 `1.47–1.89`, Google `primary+orchestrator` P80 `1.37–1.57`, P85 `1.58–1.77`), applied per protected group as `k_eff(G) = if share >= 1.0 { 1.0 } else { k.min(0.95 / share).max(1.0) }`.
  Rationale: A naive global cap `1 / max_share` across all providers would deflate `k` below `1.0` whenever any single provider (such as Google at 177% share) is already overloaded at `1.0x`. Applying the `< 0.95 / share` cap per protected group with a `1.0` floor preserves full `1.50x` protection for low-share roles (OpenAI `reviewer` at ~9% reserves ~13.5%, leaving >86% free in normal weeks), prevents a healthy ~74%-share group from claiming 100% through inflation alone (capped at 95%), and never shrinks an already-overloaded >100% group below `1.0x`.
  Date/Author: 2026-11-28 / Parent agent (from Milestone 1 `calibration_report.md`).

- Decision: Keep wire-protocol and schema changes strictly zero-migration and backward-compatible by storing rolling hourly demand in memory (seeded from indexed `session_turn_usage` on startup) and adding only optional `#[serde(default, skip_serializing_if = "Option::is_none")]` fields (`reserved_percent: Option<u8>` on `ProfileQuotaProjection`, `account_identity_hash: Option<String>` on `ProfileQuota`, and optional reserve solver error status on the runtime/quota status view).
  Rationale: Preserves rolling upgrades and zero-downtime daemon handoff with older clients and avoids modifying SQLite tables or `PROTOCOL_VERSION`.
  Date/Author: 2026-11-28 / Parent agent.

## Outcomes & Retrospective

Milestones 2 Slice B and 3 are implemented and validated (2026-11-28). The
telemetry refresh loads each profile's 7-day history once, computes physical
pools, empirical budgets, censored hours, and the certified reserve LP entirely
outside the write lock, and swaps projections plus the `Arc<CrossRoleReservePlan>`
together. The scheduler looks up role protection from that refresh-time plan,
tapers Tier 0 weight by unreserved headroom, demotes reserve-blocked pools below
Paid, and separates `sub_cross_role_reserved` from `sub_weekly_unsafe`. Quota
Move preserves the child's stored `subtle`/`straightforward` category and still
completes onto Tier 4 peers (Option B). `mj quota` shows `(N% reserved)` and the
solver-failure warning only when present, leaving existing goldens unchanged.

Caveats: a profile whose live report is missing contributes no physical pool for
that refresh (its weekly supply stays `Unknown`, exactly as at draw time), and
`active_pinned_sessions` currently derives the current model from the relay
operational `model` config so a session that never published one is mapped with
`model = None` and falls back to the profile's first advertised model.

## Context and Orientation

Mjolnir's daemon (`mj-daemon`) is the control plane that chooses which configured profile and model will run every new session, orchestrator, subagent (`straightforward`, `subtle`, `oracle`), code reviewer (`reviewer`, `brief_writer`), and same-provider quota Move. All production automatic draws converge on one synchronized entry point: `QuotaTelemetryStore::draw_and_reserve` in `mj-accounts/src/quota_telemetry.rs:1039-1131`, which snapshots in-memory telemetry under a write lock, invokes `draw_scheduled_candidates_with_decision` in `mj-accounts/src/profile_scheduler.rs:341-490`, and atomically records an in-flight `PlacementReservation` before releasing the lock.

The relevant crates and modules are:

- `mj-accounts/src/profile_scheduler.rs`: Scores each eligible `(profile_id, model, effort)` candidate into tiers: Tier 0 (safe subscription), Tier 1 (unknown quota), Tier 2 (Unified Paid: usage-priced API such as `dsh` and allowed overage credits, ranked strictly cheapest-first by per-task `est_usd`), Tier 3 (5-hour runway-unsafe subscription), and Tier 4 (weekly runway-unsafe or at/below the 1% `RESERVE_FLOOR_PCT`). Inside Tier 0, candidates are drawn with Efraimidis-Spirakis weighted sampling where weight is `base_capacity * u_long^2 * min(1, u_5h)`. Currently, `weekly_safe` (lines 1051-1124) only checks whether remaining quota minus 1%, recent in-flight placements, and the single incoming task covers `trailing_60m_pct_per_hour * min(runway_duration_hours, t_left_hours)`. Line 1136 explicitly documents that multi-day cross-role reservation is deferred.
- `mj-accounts/src/quota.rs`, `mj-accounts/src/codex_usage.rs`, `mj-accounts/src/claude_usage.rs`, `mj-client/src/quota.rs`: Quota polling and `ProfileQuota`. `codex_usage.rs:186-197` already calls `account/read` on every Codex quota check; `claude_usage.rs:365-370` reads `/api/oauth/profile` (`/organization/uuid` and `/account/uuid`) when querying OAuth profile details. `QuotaRefreshRequest::cache_identity()` (`quota.rs:75-102`) hashes `profile_id` and home path, so it is per-profile and does NOT collapse shared logins.
- `mj-accounts/src/quota_telemetry.rs`: Holds `QuotaTelemetryStore`, which refreshes every 10 minutes and on quota-poller updates from `mj-daemon/src/daemon/delegation.rs:236-309` (`spawn_quota_telemetry_refresh`). It reads `quota_history` via `mj-store` (`crate::database::load_quota_history_since`), computes `WindowTelemetry`, `ProfileQuotaProjection`, and `PaidSpillCounters`, and maintains bounded category and model-cell burn observations refreshed hourly off the draw path.
- `mj-store/src/database/usage_report.rs` and `mj-store/src/database/usage.rs`: `REPORT_TURNS_SQL` (`usage_report.rs:14-21`) queries completed turns from `session_turn_usage` using the existing expression index `session_turn_usage_completed_time` on `json_extract(body, '$.completed_at_ms')`, joined with `session_turn_selections` (primary key `(session_id, command_id)`) and `subagent_accounting` (primary key `child_session_id`), and prices each turn's token usage using `mj_core::usage::model_catalog::ModelCatalogs`. Joining `sessions` by primary key `session_id` recovers `last_profile` for 91.5% of historical turns whose `session_turn_selections.profile` is null.
- `mj-core/src/config.rs`: Defines `Config`, including global role model lists in `config.subagents` (`primary`, `straightforward`, `subtle`, `oracle`; `orchestrator` uses `config.subagents.primary` per `config.rs:911-917`) and `config.review` (`reviewers` mandatory all-of list and `brief_writer`), plus enabled `config.profiles`.
- `mj-server/src/server/api/subagents.rs`: Resolves role choices against discovered profile capabilities (`mj-profile-catalog`) and invokes `draw_and_reserve` for `primary`, `orchestrator`, `subtle`, `straightforward`, `oracle`, `reviewer`, and `brief_writer`.
- `mj-daemon/src/daemon/continuation/quota.rs`: Chooses peer same-provider destination profiles when an active session exhausts its current account's weekly quota. Currently lines 419-436 label non-oracle, non-reviewer child sessions `"straightforward"` instead of reading their stored subagent category (`subtle` vs `straightforward`), and lines 63-80 only offer same-harness subscriptions.
- `mj-core/src/usage/report.rs` and `mj-cli/src/api_commands.rs`: `ProfileQuotaProjection` carries refresh-time weekly and 5-hour forecasts published to `/api/v1/usage/report` and `mj quota`.

Key terms used in this plan:

- **Underlying subscription pool (`PoolIdentity`):** A unique physical weekly subscription allowance identified by `(physical_account_key, Option<model_scope>)`. `physical_account_key` comes from the SHA-256 hash of `(harness, provider_account_id)` (`ProfileQuota.account_identity_hash`) when exposed by the harness, falling back to a same-harness coalesced group key for profiles that share identical `resets_at_epoch_seconds` (within 120s jitter tolerance) and identical `remaining_pct` across their latest clean weekly readings, and finally to `profile_id` when distinct. Including `model_scope` (`WindowKind::Long`'s `model_scope`, such as `Some("gemini,!argon")` on Antigravity or `None` on unscoped weekly windows) isolates distinct scoped weekly buckets.
- **Protected role:** A configured role whose globally eligible candidates include at least one subscription pool and zero paid fallbacks (neither a `UsagePriced` API profile nor a subscription profile with `may_consume_credits == true` and positive/unlimited credits). Also includes a synthetic **pinned legacy role** for active top-level or orchestrator sessions currently running on a subscription provider outside `config.subagents.primary`'s current pool set, whose eligible pool set is that session's same-provider Move peer set.
- **Flexible role:** A configured role that has at least one globally eligible paid fallback (such as `subtle` with `dsh`). Flexible status is decided once at refresh from global `Config` and advertised capabilities, never reversed when a paid peer is temporarily cooled at draw time.
- **Protected group (`ProtectedGroupKey`):** An equivalence class of protected roles that share the exact same sorted set of eligible `PoolIdentity` entries (`BTreeSet<PoolIdentity>`). Grouping merges co-located roles that cannot shift across different providers (such as `primary`, `orchestrator`, and `reviewers` when all three are OpenAI-only) while keeping multi-provider roles (such as `straightforward` on OpenAI + xAI) separate.
- **Censored hour:** An hour in which every pool in a protected group `G` had `remaining_pct == 0` in `quota_history` (or latest bracketing probe). Demand observed during censored hours reflects starvation rather than true arrival rate and is excluded from `G`'s rate denominator.
- **Volume-over-horizon-with-refills LP:** A two-stage linear program solved off the telemetry write lock over a 168-hour (7-day) rolling horizon partitioned at every pool's upcoming weekly reset timestamp. Stage 1 maximizes total weighted protected demand served across the horizon (respecting current-cycle and prorated post-reset capacities); Stage 2 preserves the Stage 1 optimum and minimizes the maximum current-cycle pool utilization (`minimax`) with a `1e-4` sum-of-utilizations tie-breaker, spreading reserves evenly across equal peer accounts.

## Plan of Work

### Milestone 1: Empirical Budget Calibration, Indexed Hourly Role Demand, Out-of-Sample Validation, and `k` Calibration

Build the exact measurement foundation first, verify empirical budget accuracy out-of-sample (avoiding circular in-sample testing), test cross-model benchmark scaling on the real Nov 28 switch, and pick `k` by the percentile rule before enabling reserve enforcement.

First, in `mj-store/src/database/usage.rs`, add a read-only indexed loader `load_hourly_role_demand_buckets(since_ms: i64, until_ms: i64, catalogs: &ModelCatalogs)` (plus `load_hourly_role_demand_buckets_from(path, ...)` for isolated unit tests). Reuse the indexed `session_turn_usage` query shape (`WHERE json_extract(u.body, '$.completed_at_ms') >= ?1 AND json_extract(u.body, '$.completed_at_ms') <= ?2`), joining `session_turn_selections` (PK `(session_id, command_id)`), `subagent_accounting` (PK `child_session_id`), and `sessions` (PK `session_id`) so profile attribution uses `COALESCE(s.profile, sess.last_profile)` (recovering 91.5% of null-selection turns). Turns whose `COALESCE(s.profile, sess.last_profile)` is still null (0.56% of live turns) carry `profile_id: None`, are excluded from empirical weekly-budget calibration, and are still counted toward `Configured(role)` demand. Classify each completed turn into its canonical role (`primary`, `orchestrator`, `reviewer`, `brief_writer`, `oracle`, `subtle`, `straightforward`; treating unknown child worker rows as `subagent`), populate `pinned_session_id: Some(session_id)` ONLY for `primary` and `orchestrator` turns (`None` for all ephemeral children so activeness is decided at solve time without inflating bucket cardinality), price the turn with `ModelCatalogs`, and aggregate into compact `HourlyRoleDemandBucket` records (`hour_start_ms`, `profile_id`, `role`, `model`, `pinned_session_id`, `priced_usd`, `priced_turns`, `unpriced_turns`).

Second, in `mj-accounts/src/quota_telemetry.rs`, add an in-memory rolling 168-hour bucket cache on `QuotaTelemetryStore` (`role_demand_buckets`). On the first refresh after daemon startup, load the trailing 7 days (168 hours, off the hot path in `spawn_blocking`). On subsequent 10-minute refreshes, re-query only the trailing 2 hours (taking under 10 ms), replace those hour keys in memory, and evict buckets older than 168 hours.

Third, add empirical weekly-budget calibration in a new module `mj-accounts/src/weekly_reserve.rs` (wired into `mj-accounts/src/lib.rs`). Over the trailing 7-day coverage window, pair each physical subscription account's measured `quota_history` weekly consumption (in percentage points, using existing `consumption_with_coverage`) with the summed `priced_usd`, `priced_turns`, and `unpriced_turns` across all profiles belonging to that physical account over the exact same covered intervals. Pool `(consumed_pct, priced_usd, priced_turns, unpriced_turns)` across physical accounts sharing `(QuotaProvider, monthly_price_usd)`. Whenever a `(provider, plan_price)` group has at least `20.0` weekly percentage points consumed, `priced_usd > 0.0`, and priced-turn coverage `>= 90%` (`priced_turns * 10 >= (priced_turns + unpriced_turns) * 9`), scale `adjusted_usd = priced_usd * (total_turns / priced_turns)` and set `empirical_weekly_budget_usd = adjusted_usd / (consumed_pct / 100.0)` (no arbitrary `[0.1x, 10x]` clamp — only finite positive sanity check). Otherwise fall back to the existing `SubscriptionPricing::weekly_budget` scaled by plan price (or peer geometric mean if absent). Apply the same `>= 90%` coverage scaling to per-role demand buckets (if a role's priced fraction falls below 90%, fall back to `category_stats.mean_api_usd * unpriced_turns` for its unpriced turns rather than counting them as zero).

Fourth, run a Milestone 1 read-only empirical validation script against a copy of live `mj.sqlite3` (never mutating the live store, saving artifacts in a report directory):

1. **Out-of-sample & leave-one-account-out burn calibration:** Fit `empirical_weekly_budget_usd` on days 1–4 and predict observed `quota_history` weekly consumption on days 5–7; also run leave-one-account-out across same-tier peers (`claude` vs `claude3`, `gemini` vs `gemini2`, `codex5` vs `codex2`) and compare per-account error against model mix to confirm whether per-provider-plan pooling is sufficient.
2. **Nov 28 switch check:** Verify the cross-model benchmark scaling ratio `(bench_usd(m_new) / bench_usd(m_old))` on the actual Nov 28 `opus -> gpt-6.1-sol` switch.
3. **Percentile `k` selection (widened grid up to 2.0):** Excluding censored 0%-saturated hours, measure `actual_protected_burn / forecast_protected_burn` across rolling multi-day horizons (24h, 48h, 72h) and choose `k` as the 80th–90th percentile of that ratio, capped so `k * protected_pool_share < 1.0`. Run the calibrated replay as a regression check (confirming no pathological spill on healthy weeks) and record the chosen `k` and evidence in `Surprises & Discoveries` and `Decision Log`, then proceed immediately into Milestone 2.

### Milestone 2: Physical Account Deduplication, Certified Off-Lock LP, and Refresh-Time Scheduler Enforcement

First, add real physical account identity deduplication so shared-login profiles (`codex`, `codex-review_arms_rql`, `codex-review_arms_rql-2`) never double-count capacity or refills:

- In `mj-client/src/quota.rs`, add `#[serde(default, skip_serializing_if = "Option::is_none")] pub account_identity_hash: Option<String>` to `ProfileQuota` (backward-compatible additive field).
- In `mj-accounts/src/codex_usage.rs`, hash `(HarnessKind::Codex, account_identifier)` from the `account/read` response already fetched at line 189 (checking `/account/accountId`, `/account/id`, `/account/email` in order, SHA-256 hex, zero PII stored) into `ProfileQuota.account_identity_hash`.
- In `mj-accounts/src/claude_usage.rs`, hash `(HarnessKind::Claude, org_uuid_or_account_uuid)` from `/api/oauth/profile` when available into `ProfileQuota.account_identity_hash`.
- In `mj-accounts/src/weekly_reserve.rs`, resolve each enabled profile's `physical_account_key` as `account_identity_hash` when present; otherwise coalesce same-harness profiles whose live `WindowKind::Long` window has the same `model_scope`, the same `resets_at_epoch_seconds` within `120s`, and the same `remaining_pct` across their latest clean reading(s) into a shared deterministic key (`coalesced:{harness}:{min_profile_id}`); otherwise use `profile_id`. Also map every `profile_id -> PoolIdentity` in `CrossRoleReservePlan` so both draw-time lookups and empirical budget pooling operate on the exact same physical pools.

Second, implement the pure-Rust certified two-stage volume-over-horizon-with-refills LP in `mj-accounts/src/weekly_reserve.rs` (zero external crates):

- **Horizon, unknown supply, and capacities:** Set `HORIZON_HOURS = 168.0`. Only pools with a known `WindowKind::Long` reading participate in LP supply; pools with `Unknown` or missing weekly supply contribute `0` capacity to the LP and keep their existing Tier 1 (`Unknown`) behavior at draw time. For every physical pool `p` with a known weekly reading (including currently 0%-remaining accounts with a future reset so upcoming refills are credited accurately):
  - `reset_hours(p) = ((resets_at - now) / 3600.0).clamp(0.0, 168.0)` when a future `resets_at > now` is known (cycle-aligned if elapsed, matching `profile_scheduler.rs:583-610`), else `168.0`.
  - `current_cap(p) = (remaining_pct(p) - RESERVE_FLOOR_PCT).max(0.0)` for intervals ending at or before `reset_hours(p)`.
  - `next_cap(p) = if has_known_future_reset { (100.0 - RESERVE_FLOOR_PCT) * ((HORIZON_HOURS - reset_hours(p)).max(0.0) / 168.0) } else { 0.0 }` for intervals after `reset_hours(p)`.
- **Role discovery, demand partitioning, censored-hour adjustment, and grouping:**
  - From `Config`, discovered advertised models, and live quota publications, enumerate configured roles (`primary` covering `primary` + `orchestrator`, `reviewer` split by leg pool set only when legs differ, `brief_writer`, `oracle`, `straightforward`, `subtle`).
  - Decide `Flexible` vs `Protected` once at refresh from global eligibility: a role is `Protected` iff it has at least one eligible subscription pool and zero globally eligible paid fallbacks (`UsagePriced` or `may_consume_credits` with positive/unlimited credits). Record `role_membership` (and `reviewer_leg_membership` keyed by configured model for split reviewer legs) on `CrossRoleReservePlan`.
  - Partition `primary` and `orchestrator` hourly buckets at solve time using the daemon's live set of active (non-suspended, non-stopped) session IDs and their current profiles: turns whose `pinned_session_id` is currently active on a subscription profile outside `P(primary)` go to a synthetic protected role `Pinned(move_peer_pools)` whose eligible pool set is that session's **same-provider Move peer set** (all enabled subscription pools of that harness offering that session's model, not just the single pinned profile); all remaining `primary`/`orchestrator` turns go to `Configured(primary)` with eligible pools `P(primary)`.
  - For any historical turn on an older model `m_old` when the role's current configured model on target pool `p` is `m_new`, scale the turn's API-USD by `(bench_usd(m_new) / bench_usd(m_old)).clamp(0.25, 4.0)` when both exist in `PowerRankingSnapshot` (1.0 otherwise).
  - Merge protected roles sharing the exact same eligible `BTreeSet<PoolIdentity>` into one `ProtectedGroup`.
  - Compute each group `G`'s uncensored hourly exposure over the trailing 24h and 7d windows by excluding hours where ALL pools in `G` had `remaining_pct == 0` in `quota_history` (requiring at least 6 uncensored hours for `rate_24h` and 24 uncensored hours for `rate_7d`, falling back to full window hours only if every hour was saturated). Set `demand_usd_per_hour(G) = k * rate_24h.max(rate_7d)` where `k` is the Milestone 1 calibrated factor, capped so `k * protected_share < 1.0` against steady-state weekly capacity when `G` does not already exceed 100% uninflated. A group with zero 7-day turns has demand `0.0`.
- **Two-stage simplex with Dantzig+Bland pivoting and explicit certificate:**
  - Stage 1 maximizes `sum_{G, p, j} priority_weight(G) * x[G, p, j]` subject to interval demand bounds `sum_p x[G, p, j] <= demand_usd(G, j)` and pre/post-reset pool capacity bounds `sum_{G, j in cycle} pct_per_usd(p) * x[G, p, j] <= cap(p, cycle)`. Set `priority_weight(G) = 1.0` for single-provider locked groups and `0.95` for multi-provider subscription-only groups (explicitly documented: slightly mis-scales USD across providers for `straightforward`, acceptable at ~1.9% of OpenAI burn; inside a single merged group like `primary`+`orchestrator`+`reviewer` on OpenAI-only, no intra-group priority exists). All constraints are `<=` with non-negative RHS, so the all-slack basis is immediately feasible.
  - Stage 2 warm-starts from the Stage 1 optimal basis, appends optimum preservation (`-sum priority_weight(G) * x <= -optimum + 1e-9`) and minimax current-cycle utilization rows per active pool (`load(p) / current_cap(p) - z <= 0`), and minimizes `z + 1e-4 * sum_p util(p)`.
  - Pivot using Dantzig's most-negative reduced cost rule for speed, automatically switching to Bland's rule after 16 consecutive degenerate (zero-step) pivots to guarantee finite termination without cycling. Benchmark pivot counts and solve latency on the real 17-pool topology plus 1,000 randomized stress instances during Milestone 2, and set `max_pivots` from the measured maximum with a documented headroom factor (never a blind guess).
  - Certify primal feasibility, dual feasibility, and strong duality gap `< 1e-7` after both stages. On any certificate violation, non-finite value, or pivot-limit hit, record `ReserveSolveStatus::Failed { reason }`, log a `tracing::warn!`, and publish empty reserves (which removes weekly protection — **fail-open** for flexible traffic — and is surfaced visibly in `mj quota` in Milestone 3 so it is never silent).
  - Report projected shortfall per **connected component** of overlapping protected groups (`connected_shortfalls_usd`) rather than arbitrary per-group splits among equal-weight overlapping groups.
- **Per-group reserve extraction:**
  - For each pool `p` and group `G` in `p`, `allocated_pct(G, p) = sum_{j: t_{j+1} <= reset(p)} pct_per_usd(p) * x[G, p, j]` clamped to `[0.0, current_cap(p)]`, and `total_reserved_pct(p) = sum_G allocated_pct(G, p)` clamped to `[0.0, current_cap(p)]`.
  - For any draw whose refresh-time membership is `RoleReserveMembership::Flexible`: `reserve_against = total_reserved_pct(p)`.
  - For any draw whose refresh-time membership is `RoleReserveMembership::Protected(g)`: `reserve_against = (total_reserved_pct(p) - allocated_pct(g, p)).max(0.0)`.

Third, wire refresh-time computation completely **outside** the `QuotaTelemetryStore` write lock (`mj-accounts/src/quota_telemetry.rs` and `mj-daemon/src/daemon/delegation.rs`):

- Inside `spawn_quota_telemetry_refresh` (`mj-daemon/src/daemon/delegation.rs:277-306`), run `refresh_weekly_reserves(...)` in `spawn_blocking` alongside `refresh_projections(...)`, passing live `Config`, active quota reports, advertised models, `PowerRankingSnapshot`, and the map of active top-level/orchestrator sessions to their profile ID. Perform all SQLite reads, empirical budget pooling, and LP solving **without** holding `QuotaTelemetryStore::inner`'s write lock; acquire the write lock only for the brief pointer/field swap of `Arc<CrossRoleReservePlan>` so concurrent `draw_and_reserve` calls never stall.
- Also trigger a telemetry refresh when `Config` reloads so role assignment edits take effect within seconds instead of waiting up to 10 minutes.

Fourth, enforce reserves inside `mj-accounts/src/profile_scheduler.rs` and `mj-daemon/src/daemon/continuation/quota.rs`:

- Look up `caller_membership = ctx.telemetry.role_membership(canonical_category, candidates_model_hint)` from the refresh-time `CrossRoleReservePlan` (never inferring protection from the draw's surviving candidates!). For a split reviewer leg, look up by `(canonical_category, leg_model)` so one cooled peer account cannot drop a protected reviewer to `Flexible`.
- For each applying `WindowKind::Long` window `ev` on candidate `cand`, resolve `pool_id` via `CrossRoleReservePlan::pool_identity_for_profile(&cand.profile_id, ev.model_scope.as_deref())`, and look up `cross_role_reserve = plan.reserve_against(&pool_id, caller_membership)`.
- Subtract `cross_role_reserve` from `ev.remaining_pct - RESERVE_FLOOR_PCT` both when computing `u_long` weighting headroom (smooth quadratic taper to 0 as unreserved surplus shrinks) and in the weekly runway check (`rem_eff = ev.remaining_pct - RESERVE_FLOOR_PCT - cross_role_reserve - reserved - new_burn`). When `cross_role_reserve > 0.0` causes a pool that would otherwise pass unreserved weekly checks to fail, demote it to Tier 4 and increment `sub_cross_role_reserved` inside `PlacementDecisionReason::PaidSpill` and `PaidSpillCounters`. Protected roles under simultaneous shortage remain drawable in Tier 4 (steered toward allocated pools, never blocked).
- In `mj-daemon/src/daemon/continuation/quota.rs:419-436`, look up the child's actual stored category (`subtle` vs `straightforward`) from `subagent_accounting` / `SubagentRecord` instead of defaulting all worker children to `"straightforward"`. Apply Jonathan's chosen policy for flexible same-provider Move when all same-harness destinations are in Tier 4 due to cross-role reserve (Option A: refuse Move so the parent respawns onto `kimi`/`dsh`; Option B: allow Tier 4 Move for already-running flexible children and log the reserve leak).

### Milestone 3: Visibility in `mj quota` and Structured Refresh Diagnostics

Make live cross-role reservations and solver health immediately visible to operators without breaking wire compatibility:

- In `mj-core/src/usage/report.rs`, add `#[serde(default, skip_serializing_if = "Option::is_none")] pub reserved_percent: Option<u8>` to `ProfileQuotaProjection`. Populate it during refresh from `total_reserved_pct(pool).round() as u8` when `> 0` (`None` when `0`, preserving existing golden output for unreserved profiles).
- Expose any active `reserve_solver_error: Option<String>` from `CrossRoleReservePlan` alongside quota projections in the runtime/daemon status feed so `mj quota` prints a visible warning line whenever weekly reserve solving failed (never failing silently).
- In `mj-cli/src/api_commands.rs`, append ` ({reserved}% reserved)` right after `{remaining}% left` on weekly windows in `mj quota` when `reserved_percent.is_some_and(|r| r > 0)`, and print the solver warning line when `reserve_solver_error` is present.
- Emit a structured `tracing::info!` summary on telemetry refresh whenever any pool's reserve changes by `>= 2` percentage points, any connected component has nonzero projected shortfall, or the LP solve fails, including per-group uncensored `rate_24h`/`rate_7d`, connected-component shortfalls, empirical vs baseline weekly budgets, solve time and pivot count, and cumulative `PaidSpillCounters` (including `sub_cross_role_reserved`).

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/9103481fa841de038a7b6de95e5589d2`. Run every `cargo test` command outside the restricted sandbox.

Milestone 1 validation:

    cargo test -p brokk-mj-store usage
    cargo test -p brokk-mj-accounts weekly_reserve
    cargo test -p brokk-mj-accounts quota_telemetry

Run the Milestone 1 read-only out-of-sample calibration script (days 1–4 fit -> days 5–7 predict, leave-one-account-out, Nov 28 switch check, and multi-day actual/forecast percentile `k` sweep up to `2.0`) on a copied subset of `mj.sqlite3`, and record results and the selected `k` in `Surprises & Discoveries` and `Decision Log`.

Milestone 2 validation:

    cargo test -p brokk-mj-accounts weekly_reserve
    cargo test -p brokk-mj-accounts profile_scheduler
    cargo test -p brokk-mj-accounts quota_telemetry
    cargo test -p brokk-mj-server subagents
    cargo test -p brokk-mj-daemon delegation
    cargo test -p brokk-mj-daemon continuation::

Milestone 3 and full pre-review validation:

    cargo test -p brokk-mj-core usage
    cargo test -p brokk-mjolnir quota
    cargo clippy -p brokk-mj-core -p brokk-mj-store -p brokk-mj-accounts -p brokk-mj-client -p brokk-mj-server -p brokk-mj-daemon -p brokk-mjolnir --all-targets -- -D warnings
    cargo fmt --all --check

Expected outcomes: all new and existing unit, parity, benchmark, and integration tests pass with zero warnings; `cargo fmt --all --check` exits 0. Commit each validated milestone on `master`, run `request_review`, push to `origin/master`, and install locally via `./scripts/install.sh`.

## Validation and Acceptance

1. **Out-of-sample calibration & `k` selection (Milestone 1):**
   - Fitting `empirical_weekly_budget_usd` on earlier days predicts later-day observed `quota_history` weekly consumption (and leave-one-account-out peer consumption) accurately across OpenAI, Anthropic, Google, Moonshot, and xAI, eliminating the 3x Kimi/Grok and 1.4x–1.5x Codex/Google baseline errors.
   - `load_hourly_role_demand_buckets` recovers null `session_turn_selections.profile` rows via `sessions.last_profile`, runs the incremental 2-hour tail refresh in under 20 ms via `INDEX session_turn_usage_completed_time`, and excludes 0%-saturated censored hours from protected group rate denominators.
   - `k` is documented from the 80th–90th percentile of multi-day actual-over-forecast protected burn ratios capped below 100% pool share.
2. **LP correctness, latency, and physical deduplication (Milestone 2):**
   - Ported Rust LP matches the certified Stage 2 Python reference fixtures (including `A = 2% @ 12h, B = 80% @ 100h`) and 1,000 randomized + real 17-pool topology instances with primal, dual, and duality gap residuals `< 1e-7`, measured solve latency and pivot counts documented in code comments.
   - Shared-login profiles with identical `account_identity_hash` OR identical same-harness weekly reset timestamp and remaining readings (modeled on `codex`, `codex-review_arms_rql`, `codex-review_arms_rql-2`) collapse into one LP pool and never double-count capacity or refills.
   - A synthetic failed-certificate test confirms empty reserves are installed (fail-open), a warning is logged, and `reserve_solver_error` is populated for `mj quota`.
3. **End-to-end routing and loophole resistance (Milestone 2):**
   - **Shortage protection (`subtle` yields to OpenAI reserve):** With `codex5` at 51% (6d to reset), `codex2` at 10%, four other Codex accounts at 0% with staggered resets, `kimi` at 67%, and `dsh` API-billed, `draw_scheduled_candidates_with_decision` places 100% of `subtle` draws on `kimi` (Tier 0) and spills to `dsh` (Tier 2 with `sub_cross_role_reserved > 0`) when `kimi` is 5h-unsafe or exhausted, never touching reserved OpenAI pools; meanwhile `primary`, `orchestrator`, and `reviewer` continue drawing OpenAI in Tier 0.
   - **Cooled-peer loophole immunity:** When `dsh` and `kimi` are temporarily cooled/excluded from a `subtle` draw so only Codex candidates survive, `subtle` STILL looks up `Flexible` from refresh-time `role_membership` and sees Codex in Tier 4 (`CrossRoleReserved`), never masquerading as protected. Conversely, when one Codex account is cooled during a `reviewer` draw, `reviewer` still resolves to its refresh-time protected group and never blocks itself.
   - **Normal-week zero unnecessary paid spend:** When all five unique Codex accounts have 80% remaining and protected `reviewer` demand is ~11% of the pool, each account reserves ~13–18% and leaves >60% unreserved surplus in Tier 0, so `subtle` drains expiring Codex quota with zero paid spill to `dsh`.
   - **Multi-provider protected steering & simultaneous shortage:** With `straightforward = [gpt-6-luna, grok-4.7]`, when Codex is tight and `grok` has surplus, `straightforward` steers onto `grok`; when both Codex and `grok` are simultaneously short, protected callers remain drawable via Tier 4 (never blocked).
   - **Smooth surplus taper:** A pool with small positive surplus above its reserve next to an unreserved peer tapers quadratically in Tier 0 weight.
   - **Pinned legacy orchestrator protection:** An active `primary`/`orchestrator` session pinned to `gemini` after `[subagents].primary` switches to OpenAI reserves across its same-provider Move peer set (`{gemini, gemini2}`), excludes those turns from `Configured(primary)`, and releases the pinned reserve once suspended.
   - **Antigravity scoped window isolation & Unknown supply:** Reserves on `gemini,!argon` apply only to Gemini-pool candidates; pools with `Unknown` weekly supply contribute 0 LP capacity and stay in Tier 1.
   - **Quota Move category fidelity & flexible-Move policy:** A `subtle` child undergoing same-provider quota Move passes `"subtle"` (not `"straightforward"`) and obeys Jonathan's selected flexible-Move policy.
4. **Operator visibility & backward compatibility (Milestone 3):**
   - `mj quota` displays `(N% reserved)` on weekly windows with nonzero reserves, surfaces any `reserve_solver_error` warning prominently, and leaves unreserved outputs and existing goldens unchanged.
   - Older clients ignore additive optional fields cleanly.

## Idempotence and Recovery

This change introduces zero SQLite schema migrations, zero `config.toml` format changes, and zero wire-protocol version bumps. Every hourly demand refresh and LP solve is purely functional and idempotent, runs outside the `QuotaTelemetryStore` write lock, and on solver error degrades cleanly to zero reserves (Stage 1 single-task runway scheduling) while surfacing the error in logs and `mj quota`. Full rollback is a clean `git revert`.

## Artifacts and Notes

Live baseline evidence captured on 2026-11-28 (read-only queries against `/home/jonathan/.local/share/mjolnir/mj.sqlite3` and live `/api/v1/usage/report`):

    Indexed query latency on 285,889-row session_turn_usage:
      24h window:  63.5 ms (EXPLAIN: SEARCH u USING INDEX session_turn_usage_completed_time)
      7d  window: 815.2 ms (EXPLAIN: SEARCH u USING INDEX session_turn_usage_completed_time)

    7d profile nullness on 68,551 turns:
      session_turn_selections.profile present: 64,046 (93.4%)
      recovered via sessions.last_profile:      4,123 ( 6.0%)
      remaining unattributed:                     382 ( 0.6%)

    24h OpenAI role breakdown ($756.46 total, 4 of 6 accounts at 0%, codex2 10%, codex5 51%):
      subtle:          $590.29 (78.0%)
      reviewer:        $145.16 (19.2%, ~11% of 6-account Codex Pro weekly pool)
      straightforward:  $14.60 ( 1.9%)
      primary:           $5.68 ( 0.8%, just switched from opus to gpt-6.1-sol at 10:42 CST)
      orchestrator:      $0.72 ( 0.1%)

    External (zero-turn interval) 7d weekly burn measured by MJ Advisor (idle_burn.py):
      Codex:       3 / 478 pts ( 0.6%)
      Claude $200: 0 / 536 pts ( 0.0%)
      Claude $100: 16 / 110 pts (14.5%, claude5)

    Stage 2 reference prototype:
      .mj/agents/915d7fde717e2fae0af46e87ac627305/weekly_lp.py (max certificate residual 9.98e-11)

## Interfaces and Dependencies

No new external crates are added. All LP solving is pure Rust inside `mj-accounts`.

In `mj-client/src/quota.rs`:

    pub struct ProfileQuota {
        // existing fields unchanged...
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pub account_identity_hash: Option<String>,
    }

In `mj-store/src/database/usage.rs`:

    pub struct HourlyRoleDemandBucket {
        pub hour_start_ms: i64,
        pub profile_id: Option<String>, // COALESCE(s.profile, sess.last_profile)
        pub role: String,
        pub model: Option<String>,
        /// Populated only for `primary` and `orchestrator` turns so active legacy-pinned
        /// sessions can be partitioned at solve time without inflating ephemeral child cardinality.
        pub pinned_session_id: Option<String>,
        pub priced_usd: f64,
        pub priced_turns: u64,
        pub unpriced_turns: u64,
    }

    pub fn load_hourly_role_demand_buckets(
        since_ms: i64,
        until_ms: i64,
        catalogs: &mj_core::usage::model_catalog::ModelCatalogs,
    ) -> anyhow::Result<Vec<HourlyRoleDemandBucket>>;

In `mj-accounts/src/weekly_reserve.rs`:

    #[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
    pub struct PoolIdentity {
        pub account_key: String, // hashed provider account id, or coalesced reset/reading key, else profile_id
        pub model_scope: Option<String>,
    }

    pub type ProtectedGroupKey = std::collections::BTreeSet<PoolIdentity>;

    #[derive(Debug, Clone, PartialEq, Eq)]
    pub enum RoleReserveMembership {
        Flexible,
        Protected(ProtectedGroupKey),
    }

    #[derive(Debug, Clone, Default)]
    pub struct PoolReserveAllocation {
        pub total_reserved_pct: f64,
        pub by_group_pct: std::collections::BTreeMap<ProtectedGroupKey, f64>,
    }

    #[derive(Debug, Clone, PartialEq, Eq)]
    pub enum ReserveSolveStatus {
        SkippedNoProtectedDemand,
        Solved { pivots: usize, solve_micros: u64 },
        Failed { reason: String },
    }

    #[derive(Debug, Clone, Default)]
    pub struct CrossRoleReservePlan {
        pub computed_at_epoch_seconds: i64,
        pub safety_factor_k: f64,
        pub status: ReserveSolveStatus,
        pub profile_to_pool: std::collections::BTreeMap<(String, Option<String>), PoolIdentity>,
        pub role_membership: std::collections::BTreeMap<String, RoleReserveMembership>,
        pub reviewer_leg_membership: std::collections::BTreeMap<String, RoleReserveMembership>,
        pub pools: std::collections::BTreeMap<PoolIdentity, PoolReserveAllocation>,
        pub empirical_budgets: std::collections::BTreeMap<(String, Option<u32>), f64>,
        pub connected_shortfalls_usd: Vec<(Vec<ProtectedGroupKey>, f64)>,
    }

    impl CrossRoleReservePlan {
        pub fn reserve_against(
            &self,
            pool: &PoolIdentity,
            caller: &RoleReserveMembership,
        ) -> f64;
    }

In `mj-accounts/src/profile_scheduler.rs`:

    pub enum PlacementDecisionReason {
        SafeSubscription,
        UnknownQuota,
        PaidSpill {
            sub_5h_unsafe: usize,
            sub_weekly_unsafe: usize,
            sub_cross_role_reserved: usize,
            sub_exhausted_or_absent: usize,
        },
        UnsafeSubscriptionFallback,
    }

In `mj-core/src/usage/report.rs`:

    pub struct ProfileQuotaProjection {
        // existing fields unchanged...
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pub reserved_percent: Option<u8>,
    }

Revision note (2026-11-28): Revised ExecPlan after MJ Advisor (`91233b0efdd193066e7b4eeb46c8db10`) review ("Build it" after five section-A fixes). Replaced `cache_identity` deduplication with hashed real provider account IDs plus same-harness reset/reading coalescing; moved role-to-group and flexible-vs-protected classification strictly to refresh time (eliminating the cooled-peer candidate loophole); surfaced the flexible same-provider Move policy trade-off (`continuation/quota.rs`); replaced the circular 7-day backtest with out-of-sample (days 1–4 -> 5–7) and leave-one-account-out validation; replaced noisy replay `k`-tuning with an 80th–90th percentile multi-day actual/forecast rule capped below 100% pool share; tightened empirical budget thresholds (7-day pool, `>= 20` points, `>= 90%` priced turns with coverage scaling, no `[0.1x, 10x]` clamp, `COALESCE(s.profile, sess.last_profile)`); added censored 0%-hour denominator exclusion, off-lock solving, Dantzig+Bland pivoting with measured pivot caps, connected-component shortfall reporting, same-provider Move peer sets for pinned legacy sessions, explicit `Unknown` supply handling, and visible solver-failure warnings in `mj quota`.
