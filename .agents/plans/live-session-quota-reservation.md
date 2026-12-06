# Reserve the expected remaining quota use of every live session at each placement

Status (2026-12-06): stopped, not shipped. Backtests showed that counting live sessions' future spend does not strand work less often than the existing scheduler, so the code was discarded and the scheduler on `master` is unchanged. See `Outcomes & Retrospective`.

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document must be maintained in accordance with `.agents/PLANS.md` (path from the repository root).


## Purpose / Big Picture

Mjolnir runs many agent sessions at once and chooses, for each new session, which subscription login ("profile") it runs on. A profile's subscription has quota windows: a 5-hour window and a weekly window, each of which resets at a known time. When a window runs out, every session on that profile stops mid-task. This plan calls that being stranded.

Today the chooser (the "profile scheduler") checks whether the new task can finish, but it does not reserve what the sessions already running on a profile will still spend. A session placed more than a few minutes ago stops being reserved as soon as the quota meter has taken two readings since its start. After that, it is counted only through the pool's measured burn rate over the new task's expected runtime. So the scheduler can keep placing work on a profile whose running work alone will exhaust it before the window resets, and everyone on that profile is stranded together.

After this change, at every placement decision the scheduler re-estimates, for each live session on the candidate's quota pool, how much it is expected to spend before that window resets, given the session's category and how long it has already been running. It subtracts the sum from the pool's headroom. A pool whose running work is projected to exhaust it then ranks below paid API and other providers, so new work goes elsewhere when anything else exists. When no other candidate exists, the scheduler still places the work there; "always place" is the rule the user confirmed on 2026-12-05.

You can see it working in three ways. First, the new scheduler tests show a pool with long-running live sessions demoted after the meter has caught up, where the old code kept it in the safe tier. Second, a backtest against a copy of the live store reports, for historical placement decisions, how close the predicted remaining spend of live sessions is to what they actually spent. Third, the daemon log line for each placement decision shows a new `committed_pct` field for the binding window.


## Progress

- [x] (2026-12-06 00:32Z) Mapped scheduler inputs, decision call sites, live-state predicates and tests (child report `.mj/agents/93a68cf965a2ae263c776066b8b50807/map.md`).
- [x] (2026-12-06 00:32Z) Preliminary measurement of per-session cost shape and candidate predictors on a copy of the live store (child report `.mj/agents/a8d9bf975e269809378126b1e41c72dc/analysis.md`); partial because its pricing covered only about 25% of turns.
- [x] (2026-12-06 00:32Z) Wrote this ExecPlan.
- [x] (2026-12-06 02:10Z) Tracking issue #1771 filed and labeled `agent-in-progress`.
- [x] (2026-12-06 02:10Z) Milestone 1: `SessionState::may_consume_quota`, the shared category function, the `live_quota_sessions` builder exposed through `ExportRuntime` and `SubagentBackend`, the finished-session sample loader shared with calibration, and `RemainingSpendCurves` (hourly grid, 0 to 192 hours). Remaining from Milestone 1, folded into Milestone 3: survivor threshold 100, model precedence, the pinned-session loop as a filter over the builder, and a batched category lookup.
- [x] (2026-12-06 02:10Z) Milestone 2 (prototype): backtest run on a scratch copy; promotion criterion met on approximate profile attribution; `N = 100` chosen. Results in `Artifacts and Notes`.
- [x] (2026-12-06 04:05Z) Milestone 3: serialized live-session draw under the controller lock, commit after record creation, time-split committed term with `profile_since` metering, in-flight draws always unmetered, weekly overlap rule, `binding_committed_pct` in decisions and logs, removal of `committed_pending` and `record_placement`, compatible `sessions.profile_since` migration, and lifecycle, overlap, race and move tests (commit f97b6386b).
- [x] (2026-12-06 04:40Z) Merged origin/master: upstream took schema revision 183, so `PROFILE_SINCE_REVISION` is 184; workspace check, focused tests, clippy and fmt pass.
- [x] (2026-12-06 05:10Z) Milestone 4 isolated check on 82d4bc6e6 (`lsr-test` instance, report `.mj/agents/e985c80e10849a70c719868814670917/m4.md`): fresh store migrated 0 to 184; both placements chose `codex` on its weekly window (31% left) and `committed_pct` rose from 0.0972% (parent live) to 0.0988% with the first child live; test sessions destroyed and daemon stopped.
- [x] (2026-12-06) Review rounds 1 and 2 fixed (commits b785847e4, 3ecbefe05). Round 3 found two more defects of the same kind, which triggered the design check-in; the user approved one formula (Decision Log, "design check-in after review round 3").
- [x] (2026-12-06) Milestone 5a: the formula passed the backtest on dated windows at every horizon (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m5a.md`; numbers in `Artifacts and Notes`).
- [x] (2026-12-06) Milestone 5b: mapped every spawn path (`.mj/agents/0d9b66446680e959c9dc48c8b875e834/map5b.md`); provisional entries need a committed-state publication refactor, so the existing handover stays (Decision Log).
- [x] (2026-12-06) Milestone 5c implemented (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m5c.md`): workspace check, clippy, fmt and focused tests pass.
- [x] (2026-12-06) Review round 4 fixes implemented (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m5d.md`).
- [x] (2026-12-06) Review round 5 fixed (c561ef0cb). Round 6 found three more defects of the same kinds, which triggered a second design check-in (Decision Log, "design check-in after review round 6").
- [x] (2026-12-06) Milestone 5e: dead reckoning lost to the formula on mean absolute error in all eight dated buckets, and k was unstable (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m5e.md`). Harness map (`.mj/agents/c6e2f93f0e32fd6cb949554766b8410e/inband-usage.md`): Claude's `rate_limit_event` (utilization per window) reaches the worker but the daemon projection keeps only `cost`; Codex's `account/rateLimits/updated` stays inside our bridge; neither harness reports billed tokens mid-turn. How often Claude's event fires is unknown (store search found none, `.mj/agents/b9af1e21b69e20c52413bad2834f018f/cadence.md`); the CLI bundle likely rate-limits it to one per 30 seconds.
- [x] (2026-12-06) Milestone 5f (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m5f.md`): the branch and running-sessions-only gave identical tiers in all 9,864 candidate-window scores, including 3,189 with a session stopped since the reading. Against reconstructed master the result was inconclusive (false safe 24 vs 30, false unsafe 266 vs 232, both concentrated in two profiles); the Dec 4–6 test period had only 2 real run-outs on chosen profiles.
- [x] (2026-12-06) Milestone 5g: over Nov 28 to Dec 6, running sessions only and master each rated a profile safe just before 7 of 12 observed exhaustion episodes (one different episode each way). Under the rule set before the results, running sessions only does not ship.
- [x] (2026-12-06) With the user: keep master's scheduler, discard the code commits, close #1771 and #1772, and file the in-band meter readings as a separate issue.
- [x] (2026-12-06) Review and push: not applicable; the code was discarded and only this plan was pushed.


## Surprises & Discoveries

- Observation: There is no single owner for "this session may still spend quota". Three predicates answer it differently: the weekly reserve's pinned-session loop uses a state whitelist (`mj-daemon/src/daemon/delegation.rs:291-297`), the category calibration loader uses `sessions.state IN ('stopped','error','lost')` (`mj-store/src/database/usage.rs:1178-1190`), and the placement loader uses only a 90-minute creation-time window with no state filter (`mj-store/src/database/usage.rs:903-974`).
  Evidence: child map `.mj/agents/93a68cf965a2ae263c776066b8b50807/map.md`, section "Notable predicate split".

- Observation: The calibration loader excludes `Parked`, which is the normal end state of a Mjolnir sub-agent (`mj-core/src/state.rs:45-70`: "A Mjolnir sub-agent whose turn ended and whose parent was told"). Category means are therefore computed from a subset of finished children. This plan fixes the population as a consequence of having one predicate.
  Evidence: `mj-store/src/database/usage.rs:1178-1190`.

- Observation: Per-session cost is heavy-tailed, so a session that has run longer is expected to spend more, not less. A memoryless "category mean minus spend so far" estimate predicts worst.
  Evidence (measured on 1,298 fully priced completed subtle sessions, selection-biased sample): mean $2.29, p50 $0.62, p90 $5.28, p99 $27.66. Expected remaining spend given spend so far s: $4.61 at s = $1, $8.71 at s = $5, $9.89 at s = $10. Exploratory profile-summed mean absolute error at a 1-hour horizon: mean minus spend $8.72, age-conditioned $3.07, age and spend $3.11, recent-hour rate $2.28; at 5 hours: $12.28, $10.12, $9.77, $9.06.

- Observation: Priced per-turn usage (`session_turn_usage`) is written when a turn completes, so "spend so far" for a live session lags by the length of its current turn. Age is always known exactly.
  Evidence: child map section 3.

- Observation: Historical per-profile placement cannot be rebuilt exactly. `session_turn_selections` has a profile per turn but 345,763 of 349,822 rows lack a start time, and 489 retained sessions ran on more than one profile; `sessions.last_profile` is only the current profile.
  Evidence: Milestone 2 report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m2.md`.

- Observation: Measuring lifetime to the last completed turn and including `Parked` sessions shortens the local p90 runtimes considerably. That makes `h` in the runway gate shorter, and the committed reservation covers the rest.
  Evidence (scratch copy, old query using `updated_at` and stopped/error/lost only, then new): primary 10.66 h to 6.23 h (n=860); orchestrator 55.06 h to 30.00 h (n=577); straightforward 2.21 h to 1.47 h (n=865); subtle 3.55 h to 2.48 h (n=994); oracle had no old observation, now 10.66 h (n=23, below the 200-sample switchover); reviewer and brief_writer have no data.

- Observation: The earlier design deliberately removed an in-flight reservation. `.agents/plans/generalized-subagents-and-value-load-balancing.md` (Decision Log, the entry beginning "Replace EWMA velocity") replaced `n_inflight * 0.5 * b_p90` with the trailing-60-minute burn rate because summing a p90 cost over 12 to 90 placements over-reserved by about 5 to 10 times, and because online USD-to-percent calibration is biased when several daemons share one login. This plan sums means, not p90, and does not use online calibration (see Decision Log).


## Decision Log

- Decision: Re-estimate at each decision instead of fixing a per-session reservation at spawn time.
  Rationale: The quota meter already records what each session has spent, so the reservation must cover only what is not yet spent. A fixed total would need to be decremented as the session spends, and the per-turn spend record lags. Re-estimating from current state has no balance to drift, no release to miss on some exit path, and no expiry to tune; finished sessions simply drop out of the next sum. The user chose this on 2026-12-05.
  Date/Author: 2026-12-05, user and parent agent.

- Decision: Keep "always place". When every candidate is unsafe, the scheduler still places the work on the best-ranked one; this plan changes ranking only.
  Rationale: User decision on 2026-12-05: "'always place' is the correct rule, no f/u needed".
  Date/Author: 2026-12-05, user.

- Decision: Condition the estimate on the session's category and age, not on its spend so far.
  Rationale: In the preliminary backtest, age conditioning was as good as age plus spend (1-hour error $3.07 against $3.11; 5-hour $10.12 against $9.77), and both beat the memoryless estimate. Spend so far is only known at turn completion and would need a per-draw pricing query; age needs nothing but the creation time. Milestone 2 checks this choice with the repository's own pricing before it is wired in.
  Date/Author: 2026-12-06, parent agent.

- Decision: Split the horizon by time instead of attributing measured burn to sessions. The existing term `v_60m * h`, where `h = min(new task's p90 runtime, time to reset)`, keeps covering all metered spend during the next `h` hours. A live session whose burn the meter already sees ("metered") is reserved only for its expected spend from `h` until reset. A session the meter cannot yet see (created after the window's second-to-last clean reading, or any session when the reset has elapsed or the window has no trailing interval) is reserved from now until reset.
  Rationale: The alternative, subtracting our sessions' attributed recent rate from `v_60m` and keeping the remainder for other daemons and outside use, needs a USD-to-percent conversion of recent spend and per-turn spend that lags. Both are known sources of error (shared logins; completed-turn-only usage). The time split needs neither. It reduces exactly to today's behavior for sessions the meter cannot see yet, so the existing burst protection is kept unchanged.
  Date/Author: 2026-12-06, parent agent.

- Decision: Count every live session, including top-level primary and orchestrator sessions, not only sub-agents.
  Rationale: The user's concern is that new work strands everyone on the pool, and primaries are part of everyone. Their idle periods are part of the historical samples, so their age-conditioned expected spend already reflects idleness on average.
  Date/Author: 2026-12-06, parent agent.

- Decision: On weekly windows, where the cross-role weekly reserve also estimates future demand of protected roles, deduct `max(R_g, C_g)` for each protected group `g` instead of `R_g + C_g`. Here `R_g` is that group's reserve on the pool and `C_g` is the committed reservation of live sessions in that group. Live sessions of flexible roles and of the caller's own group are deducted in full.
  Rationale: Both numbers estimate the same future demand. Adding them counts the live protected sessions twice. The cross-role reserve is a multi-day forecast with a 1.5 safety factor, and the live-session term is the committed part of it, so the larger of the two is the better single estimate.
  Date/Author: 2026-12-06, parent agent.

- Decision: Liveness is read from the daemon's controller state at decision time through one new predicate, `SessionState::may_consume_quota`, which is true for `Provisioning`, `Running`, `Disconnected` and `Checkpointing`. The weekly reserve's pinned-session loop and the finished-sample loader use the same predicate (finished means "does not may_consume_quota").
  Rationale: AGENTS.md requires one owner per fact. The controller is the owner of session lifecycle state. `Parked`, `Stopped`, `Closing`, `Destroying`, `StartupCleanup`, `Lost`, `Error` and `DestroyedWithDataLoss` sessions run no harness turn and spend nothing. A parked child that its parent wakes becomes `Running` and is counted again at the next decision.
  Date/Author: 2026-12-06, parent agent.

- Decision: Sum means, scaled per session by the existing model-specific placement cost, and convert to window percent with the existing `mean_burn_for_window_pct`.
  Rationale: Summing means over many sessions is unbiased; summing p90 was the earlier over-reservation. Reusing the existing model scaling and conversion keeps one pricing path.
  Date/Author: 2026-12-06, parent agent.


- Decision: Measure a session's lifetime from creation to its last completed turn everywhere, including the existing `CategoryBurnStats::runway_duration_hours`, instead of to `sessions.updated_at`.
  Rationale: `updated_at` moves on any record change such as parking or stopping, so it overstated runtimes. One definition serves both the calibration and the curves.
  Date/Author: 2026-12-06, parent agent.

- Decision: Accept the Milestone 2 backtest with approximate profile attribution (current `last_profile`) and choose `N = 100`.
  Rationale: The estimator does not use the profile; the profile only groups sessions into per-profile sums, and only 489 sessions changed profile. The margins are large: 5-hour bias -12.4% against the -20% limit, 5-hour error $13.82 against $25.57 for today's reservation, and the share of decisions under-predicted by more than half falls from 67% to 24%. `N` = 10, 30 and 100 differ by under 2% in 5-hour error; 100 is lowest. Reconstructing history exactly would not change the decision.
  Date/Author: 2026-12-06, parent agent.

- Decision: A live session's model is its operational effective model once the worker has reported one, and otherwise the model requested at spawn (sub-agent metadata). The weekly reserve's pinned-session map becomes a filter (top-level and orchestrator sessions) over the same `live_quota_sessions` output instead of a separate loop.
  Rationale: The operational configuration is the owner of what a running session actually uses; before the worker reports it, the requested model is the best current fact. One builder removes the second enumeration of live sessions.
  Date/Author: 2026-12-06, parent agent.

- Decision: Read the live sessions and make the draw inside one serialized section. Every draw site holds the daemon's controller lock (`RuntimeState::owner()`, a `std::sync::Mutex`) while it builds the live-session list from memory and calls `draw_and_reserve`, which takes the telemetry store's lock inside. Every spawn commits its reservation only after its session record exists in controller state. The live-session builder is therefore synchronous and reads only memory, so a child's task category must be in memory: carry `SubagentRecord::task_type` into the in-memory sub-agent state rather than reading `subagent_accounting` per draw. `committed_pending` is deleted.
  Rationale: Milestone 3 found a race in the original instruction to build the list before taking the store lock. Draw A reads the controller; draw B then creates its record and commits, which removes it from `in_flight`; A takes the store lock and sees B in neither place. The cause is two snapshots taken at different times. Holding the controller lock across the read and the decision makes the snapshots one: B's record creation needs the same lock, so A sees B either as a record or as an in-flight draw, because B commits only after its record exists. Lock order is controller then store, and it cannot invert: the store's lock is private to `mj-accounts`, and its critical sections never call daemon code. The alternative, generation tickets that keep committed entries until older draws finish, adds state, cleanup on every exit path, and a second source of live-session facts. The serialized section adds none of these.
  Date/Author: 2026-12-06, parent agent, from the Milestone 3 report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m3.md`.

- Decision: "Metered" means the session has been running on its current profile since at or before the window's second-to-last clean reading. It is decided from `profile_since`, the time the session started on its current `last_profile`, not from `created_at`; age for the spend curve still comes from `created_at`. In-flight reservations are always unmetered. The code that changes `last_profile` (quota move and in-place resume with a profile switch) sets `profile_since` in the same mutation and persists it.
  Rationale: Review of Milestone 3 found that a session moved onto a pool counted as already visible in that pool's meter because it was created long ago, so only its tail after `h` was reserved. Bulk moves off an exhausted pool onto one destination are the case this feature exists for. A profile rename (`mj-controller/src/controller.rs:1548`) does not change the account and leaves `profile_since` alone.
  Date/Author: 2026-12-06, parent agent.

- Decision: Persist `profile_since` as one nullable `sessions` column, set at creation and wherever `last_profile` changes because the session moved or switched profile on resume; a profile rename leaves it unchanged; NULL reads as `created_at`. The migration adds the column only and is classified compatible: older daemons ignore it, their inserts leave NULL, and their profile changes leave it NULL or older than the change, so a session they moved counts as already metered on the destination until that meter's next two readings, a few minutes. This supersedes an earlier same-day ruling that stored a (profile, time) pair and treated a mismatch as unmetered.
  Rationale: `session_moves` rows are reaped after completion (`mj-store/src/database/session_move.rs:687`), so no existing durable fact records when a session moved. Every case where the single column reads wrong, including a legacy NULL row moved by an older daemon, which the pair also missed, needs an older daemon writing after this migration, which AGENTS.md treats as an unsupported downgrade ("do not add compatibility or diagnostic machinery solely to handle running an older binary against state left by a newer one"). The effect is transient, because the meter catches up within minutes. The pair added code and protected nothing that matters, and a trigger would add more.
  Date/Author: 2026-12-06, parent agent.

- Decision (review round 1): Reserve all spend the meter has not observed and the measured burn rate will not cover. For each window, let the observation point `o` be the second-to-last clean reading, or now minus `HISTORY_LOOKBACK_SECONDS` (90 minutes, the existing lookback) when there is none, and let `c` be the current cycle's start when the reset has elapsed. Each session contributes its expected spend from a start time `s` until the reset: `s` = now for an in-flight draw; `s` = now + `h` for a live session the meter already sees; otherwise `s = max(spending_since, o, c)`. "Sees" keeps its meaning: live, `spending_since <= o`, `h > 0`, a trailing interval present and the reset not elapsed. A finished session (one that does not `may_consume_quota`) still counts when `spending_since > o`, because the reported remaining quota predates its spend; the live-session builder therefore also returns finished sessions whose `spending_since` falls within the last `HISTORY_LOOKBACK_SECONDS`. The expected spend is conditioned on the session being alive at `min(s, now)`.
  Rationale: Reviewer 2 found that a child that finishes or parks before the next quota reading dropped out at once, so neither its reservation nor its spend was counted, while the old placement accounting kept it until the meter caught up. This rule restores that protection, and for a fresh placement it reduces to the old full reservation. The 90-minute bound on finished sessions is the lookback the old durable placements used.
  Date/Author: 2026-12-06, parent agent, from review of 82d4bc6e6.

- Decision (review round 1): Rename `profile_since` to `spending_since` (column and field; revision 184 is unreleased) and set it whenever a session starts spending on its profile: at creation, on a profile change, and on every transition into a state that `may_consume_quota` (waking a parked child, resuming a stopped session), whether or not the profile changed.
  Rationale: Reviewer 1 found that a parked child woken on the same profile kept its old time and counted as already seen by the meter, though it spent nothing while parked; same-profile resumes after a suspend had the same problem. The fact the gate needs is "spending on this profile continuously since", not "on this profile since".
  Date/Author: 2026-12-06, parent agent, from review of 82d4bc6e6.

- Decision (review round 1): A preferred (pinned) pool is demoted to tier 4 when its weekly window's committed reservation alone exhausts it (`remaining - floor - committed - new_burn < 0`). Preferred pools still skip weekly pacing by burn rate and cross-role reserves, as the preferred-profile feature intends ("drain to the floor").
  Rationale: Reviewer 1 found that a preferred pool stayed in the safe tier while its live sessions were forecast to use its whole weekly balance. Counting committed spend as already drained keeps the preference's meaning (use it down to the floor) while not stranding work already running there. Placement still never refuses.
  Date/Author: 2026-12-06, parent agent, from review of 82d4bc6e6.

- Decision (review round 2): An in-flight spawn and the session record it creates share one identity known before the draw (for sub-agents, `request_key`, now generated before the selection), and the draw drops an in-flight entry whose identity matches a live session, so a spawn is charged exactly once between record creation and commit. This supersedes the Milestone 3 acceptance of a brief double count.
  Rationale: Reviewer 1 showed the double count can push a healthy subscription below paid API during bursts of concurrent spawns. An identity generated once before the draw makes the dedupe exact without the controller calling into the store.
  Scope: implemented for worker, orchestrator and oracle spawns, matching the store's existing child identity `(parent_session_id, SubagentKind::request_key(request_key))`. Top-level sessions and reviewer/brief-writer legs keep an anonymous in-flight entry until commit: their identities are allocated after selection (`mj-controller/src/controller.rs:1266`; `mj-review-host/src/review_host/persist.rs:138`), and moving them would change the `CreateSessionRequest` wire type or thread keys through review preparation. Those paths can over-reserve, never under-reserve, for the seconds between record creation and commit; top-level creation is rarely concurrent and reviewer legs are small.
  Date/Author: 2026-12-06, parent agent, from review of b785847e4.

- Decision (review round 2): A preferred pool is demoted to tier 4 when its weekly window's full margin, `remaining - floor - committed - new_burn - v_60m * h`, is negative. This supersedes the round-1 rule that tested only `remaining - floor - committed - new_burn`. Preferred pools still skip the cross-role reserve and keep their sort priority and weight.
  Rationale: For sessions the meter already sees, the next `h` hours are carried by the burn-rate term, not by `committed`, so the round-1 test missed them (reviewer 1). The preferred-profile feature (commit 5909dc541) was designed to drain a pinned profile to the floor by bypassing weekly runway pacing; with work already running counted as drained, the pool still drains to the floor but stops taking new work while running work is projected to exhaust it.
  Date/Author: 2026-12-06, parent agent, from review of b785847e4.

- Decision (review round 2): Fill a missing `SubagentMetadata::task_type` once at state load from `load_subagent_category` (accounting row, then latest turn selection) instead of defaulting to `straightforward`.
  Rationale: `SubagentRecord::task_type` was added on 2026-12-04, so children created before it can still be running, and the quota-move path used to recover their category this way (reviewer 1). Doing it at load keeps the draw free of SQLite reads.
  Date/Author: 2026-12-06, parent agent, from review of b785847e4.

- Decision (review round 2, overridden finding): Do not reserve a moved session's unobserved spend on its source profile.
  Rationale: The previous placement accounting did not either (placements were attributed by current profile). It is one case of a gap the design accepts for every session: spend between the meter's observation point and now by a session that began spending before that point and has since left the pool. Covering it needs per-profile spending-segment history for an effect that lasts minutes, and quota moves leave sources that are already near exhaustion.
  Date/Author: 2026-12-06, parent agent, from review of b785847e4.

- Decision: Windows without a known reset time ("undated") are now gated against the live sessions' full remaining expected spend (horizon infinity); before, only the 1% reserve floor applied to them.
  Rationale: Without a reset time, all of a session's remaining spend falls in the current window as far as the scheduler can know. That is the conservative reading and follows from the horizon rule.
  Date/Author: 2026-12-06, parent agent.

- Decision: Sub-agent categories are carried in memory as a serde-skipped `SubagentMetadata::task_type` restored from the durable `SubagentRecord`; `record_placement` and `committed_pending` are deleted; `durable_placements` remains only to rebuild the active Google subscription after a restart, because the previous account may have no live session.
  Rationale: Implementation outcome of the serialized-draw decision; the field is skipped on the wire so older control surfaces that reject unknown fields are unaffected.
  Date/Author: 2026-12-06, parent agent, from `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m3.md`.

- Decision (design check-in after review round 3): Replace the per-session split between meter and forecast with one formula, subject to the Milestone 5 backtest. For each window, let `t_b` be the last clean reading (or the current cycle's start when the reset has elapsed since it), and let the burn rate `v` be measured over the existing trailing intervals. Then:

      ours     = sum over our sessions on the pool: E[spend from max(t_b, arrival) until reset | alive at that time]
      ours_v   = sum over our sessions on the pool, over exactly the intervals that produced v:
                 E[spend in (max(interval start, arrival), interval end)] / (sum of interval hours)
      other    = max(0, v - ours_v)          (0 when the reset has elapsed or there is no trailing interval)
      rem_eff  = remaining - floor - ours - new task's E[spend now until reset]
      required = other * (now - t_b + h)

  `arrival` is when the session last started spending on this pool: its creation, its move onto the pool, or its last transition into a state that `may_consume_quota`. It is the persisted `sessions.spending_since` (migration 184 stays; NULL reads as `created_at`). A pending in-flight entry arrives at its own draw. The weekly overlap rule `max(R_g, C_g)` applies to `ours` as before. Preferred pools are demoted to tier 4 when `rem_eff - required < 0`. Finished, parked and moved-away sessions are not in the list: their recent spend stays in `other` until the measurement intervals move past it.
  Supersedes: the time split (entry beginning "Split the horizon by time"), the round-1 start-time rule and finished-session tracking, the round-2 overridden move-source finding (now covered by `other`), and the round-2 preferred-pool test (same intent, new terms). An earlier version of this entry kept arrival in memory only and removed migration 184; Milestone 5c found that every committed publication rebuilds `SessionRecord` from SQLite (`mj-store/src/database/committed.rs:404-441`, installed by `RuntimeState::owner`, `mj-daemon/src/daemon/owner.rs:857`), so a value set in memory by the separately loaded controller that performs a move or wake never reaches the decision. The record, written in the same mutation as the transition, is the one owner of arrival. Inferring it by comparing published snapshots was rejected: a park and a wake between two publications would show no transition.
  Rationale: Three review rounds found six defects at the boundary between "the burn rate covers this session" and "the forecast covers this session", because adding two estimates that both include our sessions forces a per-session decision about which covers what. Subtracting the forecast's own estimate of our share from the measured rate needs no such decision: a session that arrived after an interval has no forecast inside it, so it subtracts nothing. This avoids the two objections in the time-split entry: it does not use recorded dollar spend, which lags to turn completion, and it does not fit a dollar-to-percent ratio online. Conversion and model errors mostly cancel: with steady load, `ours_v * h` is about the near-term part of `ours`, so the total reduces to `v * h` plus the tail, which is today's reservation plus the tail. Every unknown (no arrival time, a session no longer listed) leaves more in `other`, so errors go toward reserving more and clear within the measurement intervals. The user approved this direction on 2026-12-06, with the backtest first and option 1 (today's reservation plus a tail term) as the fallback if it fails.
  Date/Author: 2026-12-06, user and parent agent.

- Decision (design check-in after review round 3, revised after Milestone 5b): Keep the existing spawn handover: the draw runs under the controller lock, the spawn's pending entry stays in the telemetry store until commit after the session record exists, and the draw drops a pending entry whose spawn identity or session id matches a listed session (`build_snapshot` in `quota_telemetry.rs`). The live-session builder filters by `may_consume_quota` before building any session facts.
  Supersedes: the same day's earlier ruling that each placement add a provisional entry to controller state, removed in the mutation that inserts the session record.
  Rationale: Milestone 5b (`.mj/agents/0d9b66446680e959c9dc48c8b875e834/map5b.md`) found that ruling needs a refactor of committed-state publication. Registrations mutate a separately loaded controller, and any `RuntimeState::owner()` call installs the newly committed row (`owner.rs:857`, `557-567`), so the record can appear before the spawning code regains control. An atomic swap would need the store commit, the publication and the token handover to be one serialized operation across worker, orchestrator, oracle, top-level and review registration paths. The existing handover is already exact for sub-agent spawns and quota moves (a move's pending entry replaces that session's listed entry, so it counts on the destination only), was reviewed in round 3 without findings, and errs only toward a few seconds of double count for top-level and review-leg spawns. The structural fix is tracked in #1772. The round-3 lock-held scan came from the finished-session lookback, which the formula entry above removes, not from the handover.
  Date/Author: 2026-12-06, parent agent.

- Decision (review round 4): Four refinements of the formula, all fixed.
  1. A session whose spending on the pool began after `t_b` is counted even if it has stopped since, with `E[spend from arrival until reset | alive at arrival]`, until a reading newer than its arrival exists. The live-session builder therefore also returns sessions that no longer `may_consume_quota` but whose `spending_since` falls within `HISTORY_LOOKBACK_SECONDS`; it checks state and that timestamp before building any other fact. Stopped sessions do not enter `ours_v`, so their measured rate stays in `other`.
  2. A running session's spend is split at now: `E[spend from start until now | alive at start] + E[spend from now until reset | alive now, current age]`.
  3. A quota move scores its candidate with the moving session's current age, not age zero, so the draw and the pending entry it leaves behind agree.
  4. The live list is built inside the telemetry store's critical section, after the controller owner re-reads the committed state, so retiring a reservation (which takes the store lock, and happens only after its record is committed) cannot fall between the list and the draw. Lock order stays controller then store.
  Rationale: (1) reviewer 1 found that a child that starts and stops between two readings is in neither the reported balance, the burn rate nor the list, while the previous placement accounting kept it until the meter caught up; the earlier entry's claim that a departed session's spend stays in `other` holds only for sessions the measured intervals covered. (2) reviewer 2: conditioning only at the reading ignores that a running session is known to be alive now, which lowers the forecast of a heavy-tailed session. (3) reviewer 1: the draw scored an age-zero task while the pending entry used the real age. (4) reviewer 2: the list was read under the controller lock but reservation retirement takes only the store lock, so a spawn could be retired after the list was read and before the draw; this makes that interleaving impossible rather than unlikely.
  Date/Author: 2026-12-06, parent agent, from review of 3b579c8c0.

- Decision (review round 5): Three refinements, all fixed. (1) A stopped session reserves only its expected spend from its start until now; only a running session reserves spend after now. (2) In the weekly overlap rule, a protected group's `C_g` counts only its sessions' future spend (from now until reset), because the cross-role reserve forecasts demand from now on; unobserved past spend comes out of the balance in full. (3) The live-session builder's filter reads a NULL `spending_since` as `created_at`, through the same helper as the session facts, so sessions created just before the upgrade and stopped since are kept.
  Rationale: reviewer 2 (1): a finished child kept reserving its forecast until the reset; reviewer 1 (2): a protected child that ran and stopped between readings lowered its role's reserve though it has no future demand; reviewer 1 (3): the filter and the builder interpreted NULL differently.
  Date/Author: 2026-12-06, parent agent, from review of 999da7ef4.
- Decision (design check-in after review round 6): Do not patch the round-6 findings. Backtest a "dead reckoning" design first (Milestone 5e), then choose between it and running sessions only (option 2). In dead reckoning, our own recorded per-turn spend is the real-time signal and the meter is a periodic correction: remaining now = remaining at the last reading − k × our measured spend since that reading − c × elapsed time. k (%/$) and c (outside use, %/h) are fitted per login and window from meter rises against our measured spend. Only sessions running now are forecast, each from its last usage report. Everything before now is measured and everything after now is forecast, so stopped sessions, moves and the split of the meter between our use and outside use need no special cases.
  Rationale: rounds 4 to 6 found the same two kinds of defect: stopped sessions (the code records when a session starts spending but not when it stops) and moves (the moving session is both an existing session and the candidate). Both come from using the last meter reading as the boundary between measured and forecast spend. The meter cannot be read more often: `QUOTA_REFRESH_INTERVAL` is 10 minutes and faster polling gets 429 responses. Per-turn token usage with profile and completion time is already stored (`session_turn_usage`, `session_turn_selections`). The user asked for one consistent policy and approved the backtest.
  Date/Author: 2026-12-06, parent agent, with the user.
- Decision (after Milestone 5e): Drop dead reckoning. The meter, including its trailing velocity, is the only reliable signal; fresher readings should come from in-band provider data rather than from an estimate built on our own spend. Before choosing between the current branch and running sessions only, run the decision backtest (5f), because 5a never sampled the time between readings and did not score decisions.
  Rationale: in 5e our own spend explained under 30% of meter variation out of sample on most logins (negative for Codex and Gemini), k moved by up to 80% between training and test, and a fitted constant outside-use rate under-predicted weekly rises by about 60%. The user asked whether running sessions only is actually better than master; 5a shows better average accuracy at reading times but a slightly higher rate of predicting less than half the real rise.
  Date/Author: 2026-12-06, parent agent, with the user.
- Decision (after Milestone 5f): Drop the stopped-session handling whatever policy ships; it changed no rating in 5f. Repeat the decision replay over the whole history (5g) before choosing between running sessions only and master. Rule, set before the results: ship running sessions only if it has fewer "rated safe, then ran out" cases than master, counted by run-out episode, with the advantage not confined to one profile; bring a rise of more than 20% in "rated unsafe, had room" to the user. Otherwise keep master, close #1771 with the findings, and file the in-band meter readings separately.
  Rationale: 5f could not separate running sessions only from master because its test period had almost no exhaustion, which is the condition the feature exists for.
  Date/Author: 2026-12-06, parent agent, with the user.
- Decision (after Milestone 5g): Do not ship. Keep master's scheduler unchanged and discard the code commits from this work (they were never pushed, so migration 184 `sessions.spending_since` never reached any store outside isolated test instances). Close #1771 with the findings. Close #1772 as not planned, because its double count exists only in this work's handover between a pending entry and the session record. File a separate issue for reading the provider's own usage figures from normal API traffic.
  Rationale: the pre-set rule required fewer exhaustion episodes walked into than master; both had 7 of 12. Running sessions only forecast better (5-hour error 12.6 against 30.3 points) and wrongly rated 5-hour windows unsafe far less often (2 of 15 unsafe calls against 42 of 57), but a wrong unsafe rating only moves work to another login in the same pool. The user agreed and did not want the code kept.
  Date/Author: 2026-12-06, parent agent, with the user.

## Outcomes & Retrospective

Not shipped. The scheduler on `master` is unchanged.

What was built and then discarded: a reservation of every live session's forecast spend until the window resets, using survival-conditioned spend curves by task category, a persisted arrival time per session, a live-session list built inside the telemetry store's critical section, and a weekly overlap rule. Six review rounds kept finding defects in two places: sessions that stopped since the last meter reading, and sessions being moved between profiles. Both live in the gap between the last reading and now.

What the backtests showed, on a scratch copy of the live store (the child reports cited in `Progress` were not kept in the repository; the numbers below are the record):

- 5a, forecast error at reading times: the formula beat master in every dated bucket (5-hour window, 1 hour ahead: mean absolute error 2.46 against 6.91 percentage points).
- 5e, dead reckoning from our own recorded spend between readings: worse than the formula in all eight buckets. Our spend explained under 30% of meter movement out of sample on most logins and less than nothing on Codex and Gemini, and the fitted %/$ conversion moved by up to 80% between training and test. Quota cannot be accounted for locally; most movement comes from outside our records.
- 5f, decisions at real placement times, Dec 4 to 6: the full branch and "running sessions only" gave identical ratings in all 9,864 candidate-window scores, including 3,189 with a session stopped since the reading, so the stopped-session handling never changed a decision. Against master the period had too little exhaustion to decide.
- 5g, decisions with rolling training, Nov 28 to Dec 6: of 12 exhaustion episodes with a placement leading into them, master and running sessions only each rated the profile safe beforehand for 7 (one different episode each way). Rows: 39 against 42 false safe, 475 against 433 false unsafe.

Lessons:

- Better forecasts did not give better decisions. Most exhaustion came from demand neither policy could see, so the size of the reservation was not the limiting factor.
- A decision backtest at real placement times, between readings, should come before implementation. The first backtest sampled only reading times, which is exactly where the branch and its simpler variant agree and where the review findings could not occur.
- The remaining direction is fresher meter readings. The Claude Agent SDK's `rate_limit_event` carries `utilization` per window and reaches the worker, but the daemon's transcript projection keeps only `cost` from a usage update; Codex's `account/rateLimits/updated` stops inside our Codex bridge. How often Claude's event fires is unknown (the CLI bundle likely limits it to one per 30 seconds per window). This is tracked in a separate issue.


## Context and Orientation

This section explains the parts of the repository the work touches. All paths are relative to the repository root.

A "profile" is one configured login for one model provider (for example `claude3` or `codex5`). Several profiles can share one real provider account; the code calls the shared allowance a "physical pool". `CrossRoleReservePlan::pool_member_profiles` in `mj-accounts/src/weekly_reserve.rs` returns the profiles that share a pool. A "window" is one quota allowance with a reset time: `WindowKind::Short5h` for the 5-hour window and `WindowKind::Long` for the weekly one (`mj-accounts/src/quota_telemetry.rs:51-64`). Some windows are "model-scoped", meaning only certain models draw from them; a placement charges a scoped window only when its model belongs to the scope (`mj_core::config::model_matches_scope`).

A "category" is the kind of work a session does: `primary` (a top-level session a person drives), `orchestrator`, `straightforward` and `subtle` (sub-agent task types), `reviewer`, `brief_writer` and `oracle`. `default_category_burn_stats` (`mj-accounts/src/quota_telemetry.rs:103-137`) holds measured defaults for each category's mean cost in API dollars (`mean_api_usd`) and its p90 runtime (`runway_duration_hours`). Local observations replace the defaults once a category has 200 finished samples (`LOCAL_CATEGORY_SWITCHOVER_MIN_SAMPLES`).

The scheduler lives in `mj-accounts/src/profile_scheduler.rs`. `prepare_scored_pools` scores each candidate pool and gives it a tier: 0 is a safe subscription, 1 is unknown quota, 2 is paid API or overage credit, 3 is a subscription that fails the 5-hour check, and 4 is a subscription that fails the weekly check or a cross-role reserve. Candidates are sorted by tier first, so a pool in tier 3 or 4 is chosen only when nothing better exists (`order_scheduled_candidates_by_draw_with_decision`, around lines 384-503). The scheduler never refuses; an unsafe pool is still chosen when it is the only one.

The check this plan changes is the "runway gate" in `prepare_scored_pools`, around `mj-accounts/src/profile_scheduler.rs:1094-1170`. For each window of a candidate pool it computes:

    reserved = sum of burn(placement_cost(p)) over qualifying placements p on the pool's member profiles
    new_burn = burn(cand_est_usd)
    rem_eff  = remaining_pct - RESERVE_FLOOR_PCT - reserved - new_burn
    required = v_60m * min(category runway_duration_hours, t_left_hours)     (only when t_left_hours > 0)
    margin   = rem_eff - required; margin < 0 demotes the pool to tier 3 (5-hour) or tier 4 (weekly)

`burn(usd)` converts dollars to window percent with `mean_burn_for_window_pct` (`quota_telemetry.rs:157-190`): weekly percent is 100 times dollars over the profile's effective weekly dollar budget, and 5-hour percent multiplies that by a measured 5-hour-to-weekly ratio. `v_60m` is the pool's trailing 60-minute burn rate in percent per hour, measured from the quota meter (`WindowTelemetry::trailing_60m_pct_per_hour`); it is forced to 0 when the window's reset has already passed. A "clean reading" is a quota meter sample the telemetry accepts; `second_to_last_clean_ts` is the time of the second-to-last one.

"Qualifying placements" (`QuotaTelemetrySnapshot::qualifying_placements`, `quota_telemetry.rs:306-327`) are placements created after `second_to_last_clean_ts`, or within the last 90 minutes when there is no such reading, and not before the window's current cycle start. Placements come from three sources merged in `QuotaTelemetryStoreInner::build_snapshot` (`quota_telemetry.rs:1614-1642`): `durable_placements`, loaded every refresh from SQLite by `load_recent_placements_since` (`mj-store/src/database/usage.rs:903-974`, sessions created in the last 90 minutes with no state filter); `committed_pending`, placements committed since the last refresh; and `in_flight`, draws that have chosen a profile but whose spawn has not yet committed or failed. `in_flight` entries are created and removed under the store's write lock in `draw_and_reserve_inner` (`quota_telemetry.rs:1887-1990`), so two concurrent draws see each other. That is the burst protection, and it stays.

Every production placement goes through `QuotaTelemetryStore::draw_and_reserve` or `draw_and_reserve_for_session`. The call sites are `mj-server/src/server/api/subagents.rs` (around lines 408, 579 and 1055: new top-level sessions, sub-agents, reviewers, brief writers and oracles, through the server's `backend` trait) and `mj-daemon/src/daemon/continuation/quota.rs:442-500` (moving an existing session to another profile when its quota runs low). `mj-daemon` depends on `mj-server`, and the server reaches daemon state through its `backend` trait.

The daemon's in-memory controller state (`controller.state.sessions`, records of type `SessionRecord` in `mj-core/src/state.rs`) owns each session's lifecycle `state` (`SessionState`, `mj-core/src/state.rs:45`), `last_profile` (the profile it currently runs on) and `created_at`. Sub-agents also have `controller.state.subagents` entries (`SubagentMetadata`, `mj-core/src/subagent.rs:1089`) with `kind`, `model`, `effort`, `created_at` and an `orchestrator` flag. A sub-agent's task category (`straightforward` or `subtle`) is stored in SQLite; the quota-move code reads it with `stored_child_category` and maps sessions to categories at `mj-daemon/src/daemon/continuation/quota.rs:457-474`. A top-level session's model comes from its operational configuration, as the weekly reserve's pinned-session loop does at `mj-daemon/src/daemon/delegation.rs:308-319`.

The telemetry store is refreshed by `spawn_quota_telemetry_refresh` (`mj-daemon/src/daemon/delegation.rs:240-280`) every 10 minutes, on new quota readings and on demand, and loads category observations hourly (`quota_telemetry.rs:2384-2410`, SQL in `mj-store/src/database/usage.rs:1172-1235`). Priced per-turn usage lives in `session_turn_usage` and is written when a turn completes. The functions that price it are used by `load_hourly_role_demand_buckets` and the category loader in `mj-store/src/database/usage.rs`.

The cross-role weekly reserve (`mj-accounts/src/weekly_reserve.rs`) reserves weekly quota on each pool for "protected" roles, meaning roles with no paid fallback, based on a forecast of their demand until each account's reset. `CrossRoleReservePlan::reserve_against(pool, caller)` returns the reserve a caller must leave untouched: the whole reserve for a flexible caller, and the reserve minus its own group's share for a protected caller. `PoolReserveAllocation::by_group_pct` holds the per-group shares. `QuotaTelemetrySnapshot::resolve_caller_membership` (`quota_telemetry.rs:365-404`) decides which group a category, model or pinned session belongs to.


## Plan of Work

The work has four milestones. Milestone 1 adds the new pieces without changing any decision. Milestone 2 is a prototype that measures the estimator with the repository's own pricing before anything depends on it. Milestone 3 changes the runway gate and deletes what becomes unused. Milestone 4 validates in an isolated instance and ships.


### Milestone 1: one liveness predicate, live sessions, and remaining-spend curves

In `mj-core/src/state.rs`, add `pub const fn may_consume_quota(self) -> bool` to `SessionState`, true exactly for `Provisioning`, `Running`, `Disconnected` and `Checkpointing`. Its doc comment says it is the single answer to "may this session still spend provider quota" and that a woken `Parked` child becomes `Running`. Replace the whitelist in the pinned-session loop at `mj-daemon/src/daemon/delegation.rs:291-297` with a call to it.

Add a live-session type in `mj-accounts/src/quota_telemetry.rs` that replaces `RecentPlacement` as the scheduler's unit of reservation:

    pub struct LiveSession {
        pub session_id: Option<String>,   // None only for an in-flight draw that has no session yet
        pub profile_id: String,
        pub category: String,
        pub model: Option<String>,
        pub effort: Option<String>,
        pub created_at_epoch_seconds: i64,
    }

Add one builder in the daemon that lists every session whose controller state `may_consume_quota()`, with `last_profile`, `created_at`, model and effort (from `SubagentMetadata` for sub-agents and from operational configuration for top-level sessions, as `delegation.rs:308-319` does), and category. Category resolution must be one function shared with the quota-move path: extract the mapping at `mj-daemon/src/daemon/continuation/quota.rs:457-474` (orchestrator, oracle and reviewer by kind; stored accounting category for other sub-agents; `primary` for top-level sessions) and call it from both places. If per-child category lookups are slow, batch them into one query; do not add a second mapping. Expose the builder to `mj-server` through its `backend` trait so all draw call sites use it. The pinned-session loop in `delegation.rs` should become a filter over the same builder's output (top-level and orchestrator sessions) rather than a separate loop.

In `mj-store/src/database/usage.rs`, extend the category observation loader so that, for each finished session, it returns the session's category, model, effort, creation time and its priced turns as `(completed_at, usd)` pairs, using the existing pricing functions. "Finished" is defined by `!SessionState::may_consume_quota()`, parsed in Rust from the stored state, not by a separate SQL list. The existing per-category mean and duration statistics must be derived from the same samples, so there is one population. This intentionally adds `Parked` sessions to the calibration population (see Surprises & Discoveries). Keep the existing per-category sample bound `LOCAL_CATEGORY_MAX_SAMPLES`; it exists to bound refresh cost.

Add `RemainingSpendCurves` in `mj-accounts/src/quota_telemetry.rs`, built off-lock at the hourly category refresh and stored in the snapshot behind an `Arc`. For a category `c` with sample set `S` (finished sessions), let `C_s(t)` be session `s`'s cumulative priced dollars from turns completed within `t` hours of its creation and `D_s` its lifetime (creation to last completed turn). For age `a` and horizon `u`:

    M_c(a, u) = average over s in S with D_s > a of ( C_s(a + u) - C_s(a) )
    expected_spend(c, a, x, y) = M_c(a, y) - M_c(a, x)     for 0 <= x <= y, in dollars

`expected_spend` answers "how much will a session of category `c` that is `a` hours old spend between `x` and `y` hours from now", averaged over sessions that lived at least that long. Precompute `M_c` on a fixed grid of ages and horizons covering 0 to 8 days, using piecewise-constant lookup in age (the largest grid age not above `a`) and linear interpolation in horizon; `y = infinity` means the rest of the session's life. An age bucket is usable only if it has at least `N` surviving samples; older ages use the oldest usable bucket. Milestone 2 chooses `N` from the backtest and records it here. When a category has fewer than `LOCAL_CATEGORY_SWITCHOVER_MIN_SAMPLES` samples, use a memoryless prior built from the category's existing `CategoryBurnStats`: with mean cost `m` and mean lifetime `tau = runway_duration_hours / ln(10)` (the defaults hold a p90 runtime, and an exponential distribution's p90 is `tau * ln 10`), `expected_spend = m * (exp(-x / tau) - exp(-y / tau))`, independent of age. This prior is the cold-start counterpart of the existing defaults, not a fallback for a failure.

At the end of Milestone 1 the code builds, the new loader is exercised by an integration test against the real store schema (sessions in `parked`, `running` and `stopped` states; only the non-running ones are returned as samples, and their turns are priced), and no scheduler decision changes.


### Milestone 2 (prototype): backtest the estimator with real pricing

This milestone is a prototype. Its code is not committed; its results are recorded in this plan.

Copy only the needed tables from the live store (the default instance's `mj.sqlite3`; the session shell exports `MJ_DATA_DIR`) into a scratch database outside the repository, together with `schema_migrations` and `user_version`. Never run `.backup` or `VACUUM INTO` against the live store, and keep each read short. Write a temporary `#[ignore]` test in `mj-accounts` that reads the scratch database path from an environment variable, builds `RemainingSpendCurves` from sessions that finished before a cutoff, and replays every sub-agent creation after the cutoff as a decision point. At each decision point, for each profile, take the sessions that were live then (created before, last turn after) and compare the predicted sum of `expected_spend(c, a, 0, y)` against the realized spend of those same sessions over the next `y` hours, for `y` = 1, 5 and 24 hours. Report bias and mean absolute error of the per-profile sums, and the share of decision points where realized spend exceeded the prediction by more than $5 and by more than 50%. Compare with what today's code reserves for the same sessions (the category mean for sessions created within the lookback, nothing otherwise). Run it for `N` in {10, 30, 100} and pick the `N` with the lowest 5-hour error.

Promotion criterion: the age-conditioned sum must have lower 5-hour error than today's reservation and must not be biased low by more than 20% at 5 hours. If it is, stop and record the evidence in this plan before changing the estimator; do not tune the gate to hide it. Delete the temporary test before committing. Record the numbers, `N`, sample sizes and the share of turns priced in `Surprises & Discoveries` and `Artifacts and Notes`.


### Milestone 3: the committed reservation in the runway gate

Change the draw API so the caller passes the live sessions: `draw_and_reserve` and `draw_and_reserve_for_session` take `live: &[LiveSession]`, built by the Milestone 1 builder immediately before the draw. Build the list before taking the store's write lock. The snapshot used by the draw contains these sessions plus one `LiveSession` per entry in `in_flight` (with `session_id` `None` and age 0), deduplicated by session id.

In the runway gate, replace `reserved` with `committed`. For each window evaluation `ev` of a candidate pool:

    h      = min(cat_stats.runway_duration_hours, ev.t_left_hours)  if ev.t_left_hours > 0, else 0
    to     = ev.t_left_hours if > 0, else infinity
    for each live session i on the pool's member profiles whose model is in ev's scope:
        metered_i = h > 0 and not ev.reset_elapsed and the window has a trailing interval
                    and created_i <= second_to_last_clean_ts
        from_i    = h if metered_i else 0
        committed += burn( scale_i * expected_spend(category_i, age_i, from_i, to) )
    rem_eff = remaining_pct - RESERVE_FLOOR_PCT - committed - new_burn
    required = v_60m * h  (unchanged)

`scale_i` is the existing `placement_cost` closure (`profile_scheduler.rs:1022-1045`) applied to session `i`, divided by its category's mean cost, so model-specific cell costs carry over. Sessions that started before the window's current cycle are no longer excluded: their future spend falls in the current cycle. When the reset has elapsed, `v_60m` is already 0, so every session is unmetered and reserved from now.

On `WindowKind::Long` windows, apply the overlap rule from the Decision Log. Split `committed` by each session's reserve group using `resolve_caller_membership(category_i, [model_i], session_id_i)`. Then replace the separate `cross_role_reserve` subtraction with `sum over protected groups g other than the caller's own of max(R_g, C_g)`, plus `C` for flexible-role sessions and for the caller's own group, where `R_g` comes from `PoolReserveAllocation::by_group_pct` for the pool. Keep the existing behavior that a pool demoted only by the cross-role reserve is marked `cross_role_reserved`.

Add `committed_pct` for the binding window to `PlacementDecision` and to the draw log line in `draw_and_reserve_inner`, next to the existing binding fields.

Then delete what no reservation reads any more: `reserved_pct`, the reservation use of `qualifying_placements`, and `committed_pending` if nothing else needs it. `durable_placements` and `load_recent_placements_since` are still used to reconstruct the active Google subscription after a restart (`profile_scheduler.rs:1430-1460`); keep them for that only if that use cannot read the live sessions instead, and say which in the Decision Log. Verify at each draw call site that the spawned session's record exists in controller state before `PlacementReservation::commit` runs. If a call site commits earlier, move the commit after record creation rather than keeping `committed_pending` as a second path.

Tests (follow AGENTS.md "Which tests to add"; these are tricky-condition tests on session lifecycle and staleness):

- `live_session_tail_stays_reserved_after_the_meter_catches_up`: a pool with several metered `subtle` sessions aged 2 hours, a fresh meter reading, and remaining quota that the old gate passed. The new gate demotes the pool, and the draw picks a peer or paid candidate.
- `parked_session_stops_reserving_at_the_next_decision`: the same session in `Parked` state contributes nothing; changing it back to `Running` restores the reservation. Drive the state through `SessionState`, not a hand-set flag.
- `protected_live_sessions_are_not_counted_twice_against_the_weekly_reserve`: on a weekly window with a protected-group reserve `R_g` and live protected sessions with committed `C_g < R_g`, a flexible caller's deduction equals `R_g`, not `R_g + C_g`.
- Keep `burst_placements_on_stale_reading_trip_runway_gate_and_divert_to_peer`, `draw_and_reserve_serializes_concurrent_draws_releases_on_drop_and_dedups_refresh` and `an_in_flight_draw_counts_against_a_peer_profiles_shared_pool_reserve` passing; adapt their setup to live sessions where needed. Update `elapsed_reset_excludes_prior_placements_and_retains_burst_across_stale_window` to the new rule that live sessions started before the reset still count for their future spend.
- `protected_roles_stay_drawable_in_tier_four_during_shortage` must still pass: always place.


### Milestone 4: isolated validation and delivery

Build and run the daemon in an isolated test instance, spawn two `straightforward` sub-agents, and confirm that the placement log lines show `committed_pct` greater than zero for the second spawn's binding window. Then stop the instance's daemon. Commit, request review, and push to `origin/master` per AGENTS.md.


### Milestone 5: one formula and one list (redesign after review round 3)

The formula and the provisional-entry rule are in the Decision Log ("design check-in after review round 3").

5a, backtest (prototype, not committed). On a scratch copy of the live store (same copying rules as Milestone 2), replay quota readings from `quota_history` after a training cutoff. At each reading `t_b` of each profile window, build our sessions on that profile from the store (as in Milestone 2: created before, last completed turn after; profile from `last_profile`; arrival = creation), compute `v` with the production velocity code, and predict the meter's rise over `(t_b, t_b + H)` for H = 1 hour, the category p90 runtime of `straightforward` and `subtle`, and 5 hours (capped at the reset) two ways: today's (`v * H` plus the mean cost of placements in the existing lookback) and the formula's (`ours` restricted to `(t_b, t_b + H)` plus `other * H`). Convert dollars to percent with the production `mean_burn_for_window_pct` and the profile's configured pricing. Compare with the realized rise from the next readings, excluding intervals that cross a reset. Report bias, mean absolute error, the share under-predicted by more than half, sample counts, and how often `other` was clamped at zero. Promotion criterion: at each H, the formula's mean absolute error is at most 10% above today's and its bias is not below -20%. If it fails, record the evidence here and fall back to option 1 (today's reservation plus a tail term from `h` to reset).

5b, map (read-only). For every draw site (sub-agent spawns, top-level sessions, review legs, quota moves and in-place resumes), find where the draw runs, where the session record is inserted into controller state, and whether a provisional entry can be added under the controller lock at the draw and removed in the record-insertion mutation and on every failure path. Report the design with file and line references, and any path that cannot carry it.

5c, implement from 5a and 5b. Remove the start-time rule and the finished-session lookback; keep the persisted `spending_since` as arrival and the spawn handover, as revised in the Decision Log. Expose the intervals behind `v` from `WindowTelemetry` so `ours_v` uses exactly those intervals. Keep the spend curves, the calibration population fix, `may_consume_quota`, the in-memory `task_type` and its legacy fill, `committed_pct` logging, and the weekly overlap rule. Rewrite the Milestone 3 and review-round tests for the new rule; add a test that a flat meter still reserves our sessions in full, and a test that a session moved off a pool keeps its recent spend in `other` there.

5e, dead-reckoning backtest (prototype, not committed), on the 5a scratch copy with the same training cutoff, observations, horizons and reset cap. Price each completed turn in dollars and attribute it to its turn's profile. Per login and window, fit Δmeter between consecutive clean readings = k × our spend in the interval + c × hours on the training period. Predict the rise from `t_b` to `t + H` as k × measured spend in `[t_b, t]` + k × the forecast of sessions running at `t` (from each session's last usage report) + c × `(t + H − t_b)`, and compare with today's estimate and the 5a formula. Also report the error from the measured part alone for gaps of about 10 minutes, 1 hour and 6 hours, the spend still inside unfinished turns at observation times, and how stable k is between training and test. In parallel, map per harness whether mid-turn usage and in-band rate-limit data reach the worker. Decide with the user: dead reckoning if it is clearly better and k is stable, otherwise running sessions only.

5f, decision backtest (prototype, not committed). 5a predicted only at reading times, where the current branch and "running sessions only" agree, and it measured forecast error rather than decisions. At each placement after the training cutoff, with the state as of the latest reading before it, score every candidate profile with master's scorer, the branch scorer, and the branch scorer given only sessions running at the placement time. Compare each window's safe or unsafe rating with whether the candidate's meter reached the floor or was rate limited before the placed session finished or the window reset (adding the placed session's own cost for candidates it did not land on). Report false-safe and false-unsafe rates, whether each policy's best tier held a candidate that lasted, forecast error at placement times and at 2, 5 and 9 minutes after readings, and how often and how correctly the branch and running-only policies disagree.

5g, the 5f replay over the whole history. Train the spend curves for each test day only on sessions finished before that day. Attribute profiles from recorded turn selections where they exist, else the current profile, and report results split by attribution source. Count false-safe and false-unsafe ratings by run-out episode (a contiguous stretch at or below the floor on one profile window) as well as by row, with a per-day table. Apply the rule in the Decision Log ("after Milestone 5f").


## Concrete Steps

All commands run from the repository root.

Milestone 1 and 3 checks, on the dev profile:

    cargo test -p mj-core state
    cargo test -p mj-store usage
    cargo test -p mj-accounts quota_telemetry
    cargo test -p mj-accounts profile_scheduler
    cargo test -p brokk-mj-worker-runtime --no-run    (only if mj-core's public types changed shape)
    cargo clippy -p mj-core -p mj-store -p mj-accounts -p mj-server -p mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

Check that each filtered `cargo test` reports a nonzero number of tests run; Cargo reports success when a filter matches nothing.

Milestone 2 scratch copy (adapt table names to what the loader reads; never point at the live file for writes):

    sqlite3 -readonly "$MJ_DATA_DIR/mj.sqlite3" "ATTACH '/var/tmp/lsr-backtest.sqlite3' AS s; CREATE TABLE s.sessions AS SELECT * FROM sessions; ..."
    MJ_BACKTEST_STORE=/var/tmp/lsr-backtest.sqlite3 cargo test -p mj-accounts remaining_spend_backtest -- --ignored --nocapture

Milestone 4 isolated instance (clear the session shell's default-instance overrides on every call):

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID cargo run -p mj-cli -- --instance lsr-test daemon start
    ... spawn two straightforward sub-agents in that instance ...
    grep committed_pct <the lsr-test instance's daemon log>

Safe-tier placement decisions are logged at DEBUG, so start the test daemon with debug logging to see them. Example from Milestone 4:

    DEBUG quota placement decision category="straightforward" chosen_profile=codex reason=SafeSubscription binding_window=Some(Long) binding_remaining_pct=Some(31.0) committed_pct=Some(0.09876893913183403)
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID cargo run -p mj-cli -- --instance lsr-test daemon stop


## Validation and Acceptance

The change is accepted when all of the following hold. The three new scheduler tests fail on the current code and pass after Milestone 3; the first one is the user-visible behavior: a pool whose live work will exhaust it is no longer ranked safe after the meter catches up. The existing burst, concurrency, shared-pool and always-place tests still pass. The Milestone 2 backtest meets its promotion criterion, and its numbers are recorded in this plan. In the isolated instance, the second of two consecutive spawns logs a positive `committed_pct` for the first spawn's live session.


## Idempotence and Recovery

All code steps are ordinary edits and can be repeated. The backtest reads only a scratch copy; delete `/var/tmp/lsr-backtest.sqlite3` when done. The isolated instance is disposable; stop its daemon when finished and verify the process exited. No database schema change is planned. If one turns out to be needed (for example, an index for the sample loader), it must be classified as compatible or breaking per AGENTS.md and recorded in the Decision Log first.


## Artifacts and Notes

Preliminary measurement (child report `.mj/agents/a8d9bf975e269809378126b1e41c72dc/analysis.md`), selection-biased and partly priced:

    subtle, completed, fully priced: n=1298 mean $2.29 p50 $0.62 p90 $5.28 p99 $27.66 max $64.91
    E[X - s | X > s]: s=$1 -> $4.61 (n=476); s=$5 -> $8.71 (n=139); s=$10 -> $9.89 (n=72)
    profile-summed MAE      1h      5h      24h
      mean minus spend     $8.72  $12.28  $19.33
      age                  $3.07  $10.12  $20.57
      age and spend        $3.11   $9.77  $18.17
      recent-hour rate     $2.28   $9.06  $41.00

Milestone 2 backtest (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m2.md`, prototype source `backtest.rs` there). 4,932 finished priced samples; training cutoff at the two-thirds completion quantile (2,858 training samples after the 1,000-per-category bound); 5,045 sub-agent creations replayed; 56,210 profile/decision evaluations; profile from current `last_profile`; today's reservation approximated by the 90-minute lookback. Columns: bias in USD, mean absolute error in USD, bias as share of realized, share under-predicted by more than $5, share under-predicted by more than 50%.

    N=100  1h   -3.23   4.90  -32.7%  28.6%  40.8%
    N=100  5h   -4.17  13.82  -12.4%  35.2%  23.9%
    N=100 24h   11.43  30.05  +19.7%  24.6%  11.4%
    N=30   5h   -4.06  14.07  -12.1%  36.1%  24.8%
    N=10   5h   -5.57  13.92  -16.6%  38.6%  27.1%
    today  1h    2.81  11.97  +28.4%  29.8%  43.4%
    today  5h  -20.95  25.57  -62.3%  65.4%  67.2%
    today 24h  -45.39  47.75  -78.1%  75.9%  78.6%

The new estimate under-predicts the first hour by about a third. In the gate, that first stretch is covered by the measured burn rate for metered sessions, so this bias falls mostly on sessions the meter cannot see yet, where today's code also reserves only the category mean.


Milestone 5a backtest (report `.mj/agents/6ab1d2816c9b622d0a701e9e1a4e8d99/m5a.md`, source `m5a-backtest.rs` there). Read-only copy of `quota_history` (79,192 readings, 2026-11-03 to 2026-12-06) and session tables; curves trained on 2,882 sessions before 2026-12-04 09:47 UTC (p90: straightforward 1.655 h, subtle 6.522 h). Each later clean reading with a trailing interval is a prediction point; the horizon is capped at the reset; the target is the meter's rise to the last clean reading at or before the cap. Production velocity, interval and conversion code; the candidate's model is resolved through the model catalog, as production does. Bias and mean absolute error in quota percentage points ("today" is `v * H` plus the mean cost of placements in the lookback):

    window   H (h)  n     today bias / MAE   formula bias / MAE   formula bias %
    weekly   1.00   5859  0.514 / 0.806      0.052 / 0.465         7.9%
    weekly   1.66   5689  0.536 / 0.936      0.065 / 0.615         6.6%
    weekly   5.00   5041  0.591 / 1.989      0.063 / 1.698         1.9%
    weekly   6.52   4795  0.598 / 2.569      0.010 / 2.254         0.2%
    5-hour   1.00    830  5.316 / 6.911      0.272 / 2.457         6.4%
    5-hour   1.66    739  5.726 / 8.093      0.069 / 3.395         1.1%
    5-hour   5.00    676  5.011 / 10.192    -1.376 / 6.438       -10.8%   (median effective horizon 2.17 h after the reset cap)

`other` was clamped at zero (forecast rate above the measured rate) in 11% of weekly and 8 to 10% of 5-hour observations, with a mean excess of 0.18 and 2.13 points per hour respectively. The share of observations under-predicted by more than half rose slightly (weekly 1 h: 9.4% to 13.5%; 5-hour 1 h: 10.5% to 11.7%), because the formula removes today's systematic over-prediction. Limits: profile and candidate identity are reconstructed, not historical; shared logins are not separated; observations five minutes apart are correlated. A conversion with no fitted 5-hour/weekly ratio or no ranked weekly budget yields zero forecast, on `master` and on this branch alike; this milestone does not change that.


## Interfaces and Dependencies

No new crates or libraries. At the end of Milestone 3 these exist:

In `mj-core/src/state.rs`:

    impl SessionState { pub const fn may_consume_quota(self) -> bool }

In `mj-accounts/src/quota_telemetry.rs`:

    pub struct LiveSession { session_id: Option<String>, profile_id: String, category: String,
                             model: Option<String>, effort: Option<String>, created_at_epoch_seconds: i64 }
    pub struct RemainingSpendCurves { .. }
    impl RemainingSpendCurves {
        pub fn expected_spend_usd(&self, category: &str, age_hours: f64, from_hours: f64, to_hours: f64) -> f64;
    }

`QuotaTelemetrySnapshot` carries `live_sessions: BTreeMap<String /* profile_id */, Vec<LiveSession>>` and `remaining_spend: Arc<RemainingSpendCurves>`, replacing `recent_placements` for reservation purposes. `QuotaTelemetryStore::draw_and_reserve` and `draw_and_reserve_for_session` take `live: &[LiveSession]`. `PlacementDecision` gains `binding_committed_pct: Option<f64>`.

In the daemon, one builder (name it `live_quota_sessions`) returns `Vec<LiveSession>` from controller state, and the server's `backend` trait exposes it to `mj-server/src/server/api/subagents.rs`.

Revision note (2026-12-06 02:10Z): Recorded Milestone 1 completion and the Milestone 2 backtest; added decisions on lifetime measurement, accepting approximate profile attribution with N = 100, and model precedence with a single live-session builder; added the p90 runtime shift and the attribution limit to Surprises & Discoveries. Reason: Milestone 1 and 2 results arrived and settled these choices before Milestone 3.

Revision note (2026-12-06 04:05Z): Milestone 3 and its review fixes completed; recorded the move metering, undated-window and `profile_since` storage decisions (the single-column ruling supersedes the same-day pair ruling); renumbered the migration to 184 after upstream took 183. Reason: implementation and review results.
