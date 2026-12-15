# Oracle Quota Auto-Move, Child In-Place SafeToMove, and Dead-Parked Oracle Replacement

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository keeps its ExecPlan standard at `.agents/PLANS.md`. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Today, three concrete gaps cause sub-agents and read-only advisor ("oracle") sessions to fail visibly when a provider profile runs out of quota even though healthy same-harness or alternate-choice profiles are available:

1. **Oracles never auto-move on quota exhaustion.** Both the worker daemon (`mj-worker`) and the daemon's quota continuation service restrict automatic child quota recovery to ordinary worker sub-agents (`SubagentKindWorker`), excluding oracle sub-agents (`SubagentKindOracle`). When an oracle hits a quota limit, it immediately fails its turn instead of moving in place to another healthy profile of the same harness, and in a multi-oracle pool (`ask_oracle` with multiple configured choices) the exhausted member fails out of the round. Furthermore, managed children never schedule timed quota retries (`RetryAtMs = nil`), yet `daemon_continuation_quota.go` still gates child auto-moves behind `accounts.LongWindowStop`, causing children that hit a 5-hour limit to fail immediately without trying peer profiles.
2. **Managed-child in-place automatic quota Moves are refused whenever background commands exist, and post-hold execution aborts on queued follow-up prompts.** When a worker sub-agent's turn ends on quota while a hosted agent terminal (such as `mbx nextest`) or background task is running, that terminal becomes visible in `BackgroundCommands` at turn end (`worker/relay_background.go:389-397`). Because `core.SafeToMove` ignores its `MovePurpose` parameter and delegates to strict whole-worker `SafeToReplace` (`IdleFor`), `prepareQuotaMove` refuses every healthy destination profile with `Cannot switch profiles automatically: the session has active work or its worker is unavailable`. Refusing the Move protects nothing for a managed child: the child immediately fails its turn and parks, and parking stops those exact background tasks and kills the worker anyway (`daemon/daemon_subagent_park.go:95-157,262-271`). In addition, `executeInPlacePostHold` (`controller/controller_move_session_execute.go:687-690`) evaluates `SafeToMove` without clearing `QueuedPrompts` on its check copy (unlike prepare and unlike the adjacent manual branch), so a queued follow-up prompt captured by `HoldInPlaceMoveDispatch` passes prepare and then aborts execute after taking the hold.
3. **Parked oracles whose profile is exhausted with no healthy same-harness destination fail instead of failing over to another choice.** Mid-turn auto-move is strictly same-harness (`NativeContinuity`). When a parked oracle's stored profile is positively known out of quota (or disabled/removed) and no usable same-harness Move destination exists, a pooled oracle wakes on the dead profile and fails once before retiring, while a single (non-pooled) oracle is never retired on turn failure and keeps waking on the dead profile on every subsequent `ask_oracle` call even when another configured oracle choice (for example, `fable` alongside `codex`) has quota.

After implementing this plan:

- Newly started or unparked oracle workers (`SubagentKindOracle`, both single and pooled) emit `AssessmentActionRecoverQuota` (`Deferred`) on quota exhaustion and are claimed by the daemon's continuation service through one shared `SubagentKind.RecoversQuota()` predicate. When another eligible same-harness profile exists, Mjolnir silently moves the oracle in place, preserves its conversation context, and finishes answering the question without failing the oracle or prematurely settling the pool member. When a reused pooled oracle hands back on a quota-retry turn and suffers a loss transition before ordinary reconciliation, `oraclePoolLossWith` correlates the retry handback back to the current round's dispatch key instead of falsely settling `"the oracle stopped"`. When no eligible same-harness destination exists or pre-commit Move preparation fails, the oracle records an oracle-appropriate fallback notice (`"Ask the oracle again after quota resets."`), settles cleanly, retires if pooled, and parks. (If a committed reload fails after commit and transitions the session to `Error`, pool loss settles `"the oracle stopped"` as designed.)
- Any managed child (`SubagentKindWorker` or `SubagentKindOracle`) attempts automatic in-place Move on both 5-hour and weekly quota stops, with accurate Move reason text that does not falsely claim `"more than five hours away"` on a 5-hour stop.
- Automatic in-place quota Moves for **managed children** tolerate harness-owned background work (`BackgroundCommands`, `ActiveAgentTerminals`, `AntigravityTaskStartedAtMs`, `TaskSettledAtMs`, and unsynchronized Kimi/Antigravity background-task inventory) via one `core.IdleContext` flag (`ToleratesHarnessBackground`), accepting that in-place bridge reload terminates hosted agent terminals and clears harness-owned task state (matching what child parking already does). **Top-level sessions** remain strictly protected by `SafeToReplace` so background builds in top-level sessions are never killed silently; `ActiveUserShells`, active turns, tools in flight, active goals, `Steering.HoldsQueue()`, `HarnessPreparationFailed()`, Codex `!GoalSynchronized`, and foreign `CheckpointBarrier`s remain strictly blocked for all sessions. `executeInPlacePostHold` clears only `QueuedPrompts` (never a foreign `CheckpointBarrier`) on its quota check copy, and whole-worker close barriers (`controller_checkpoint_barrier.go`) call `SafeToReplace` explicitly.
- When `ask_oracle` encounters a `Parked` oracle whose stored profile is positively known exhausted (`IneligibleOutOfQuota` or `ProfileFaultQuotaExhausted`) or disabled/removed and has no usable same-harness Move destination (including Windows targets where Move is unsupported), a pooled oracle skips reusing that unbound parked child so `ResolveOracleSelection` spawns fresh or fails cleanly at dispatch without setting a false `context_lost` notice on failure, and a single oracle reserves a healthy alternate choice first and then performs a guarded parked-only permanent close before registering the fresh oracle with `context_lost: true` (leaving the parked oracle untouched if all choices are exhausted or if a concurrent call already woke it).
- For parked `worker` and `oracle` children where a healthy same-harness profile *does* exist, ordinary `UnparkSubagent` wakes the child, incurs one fast provider 429, and immediately triggers the unified mid-turn auto-move (Milestones 1 and 2)—avoiding a second Move pipeline inside `UnparkSubagent`.

All behaviors are verified deterministically via isolated Go unit and daemon/controller/store/worker tests run with `go/scripts/go-dev test`.

## Progress

- [x] (2026-12-14 16:58Z) Completed read-only reconnaissance across worker, core, store, controller, and daemon packages for oracle quota recovery, parked child waking/moving, and `SafeToMove`.
- [x] (2026-12-14 17:00Z) Authored initial ExecPlan in `.agents/plans/subagent-oracle-quota-automove.md` and ran baseline `internal/core` and `internal/daemon` tests (all green).
- [x] (2026-12-14 17:20Z) Received 3-of-3 oracle reviews (`fable`, `gpt-6.3-astra`, `gpt-6.2-astra`) and verified decisive code findings against `go/internal/`.
- [x] (2026-12-14 17:25Z) Revised ExecPlan based on oracle review: scoped `SafeToMove` background tolerance strictly to managed children, kept `ActiveUserShells` and foreign `CheckpointBarrier` blocking, dropped pre-wake Move inside `UnparkSubagent`, dropped broken default-model effort filter, added reused-pool-member retry handback loss correlation, and hardened ask-time dead-parked oracle replacement.
- [x] (2026-12-14 ~18:30Z) Milestone 2's first worker stopped responding after a daemon restart with production edits done and tests half-written; closed it and started a replacement to review the diff, finish tests, and run Milestone 1's tests. Milestone 3 started in parallel in the linked worktree `.mj/worktrees/m3-dead-parked-oracle` (files disjoint from Milestones 1 and 2; diff to be ported back).
- [x] (2026-12-14 ~18:50Z) Milestone 3 worker stopped after one fix: `dispatchPoolMember` now returns `lost=false` when `ResolveOracleSelection` or `StartSubagent` fails (copied into the main checkout). It flagged that `discoverProfileCandidates` reports per-profile discovery failures in `Unavailable` with a nil error, so an empty `Offered` list does not prove that no destination exists. Asked the user whether to defer the rest of Milestone 3: pooled oracles are already retired after a failed round (`OraclePoolChildren`), so the remaining gap is single (balance-mode) oracles.
- [x] (2026-12-14 ~19:20Z) Milestone 1 implemented and tested (oracle quota recovery through `RecoversQuota`, child moves on 5-hour stops, oracle fallback advice, pooled handback correlation through quota retries). A test fixture was fixed to report a current relay protocol.
- [x] (2026-12-14 ~19:20Z) Milestone 2 implemented and tested at the core decision level (`MovePurposeChildQuotaRetry`, post-hold check clears only `QueuedPrompts`, close barriers on `SafeToReplace`, `CheckpointOnly` rejected for child quota Moves). No daemon-level test with a live background command: the relay fixture cannot keep that state across reopen.
- [x] (2026-12-14 ~19:45Z) Milestone 3 deferred to #2147, except the `context_lost` fix, which landed with Milestone 1. The user was away; deferring was the recommended, reversible default.
- [x] (2026-12-14 ~20:40Z) Review rounds 1-3 (findings in the Decision Log). After round 3 the user chose to push now and fix #2148 next. Merged upstream (one conflict in `prepareQuotaMovePlan`, where upstream had replaced the child lookup with a fuller `childRecord`), reviewed clean, and pushed as a3d009608.
- [x] (2026-12-14 ~22:30Z) Fixed #2148 in 5048efc04, ab7a9e5e0 and c13c9f401. After three review rounds the user chose to push with one known limit (see Decision Log), merged upstream without conflicts, and pushed as 3d76ad700.
- [x] (2026-12-15) Implemented #2147: a single-mode oracle is replaced when shared profile health marks its profile and model out of quota (see Decision Log). Pushed as 9469251e7.

## Surprises & Discoveries

- Observation: Widening `continuationClaim` in `go/internal/daemon/daemon_continuation.go:487` is not enough on its own to enable oracle auto-move.
  Evidence: `go/internal/worker/worker_runtime_unix.go:1959` sets `durableRelay.recoversChildQuota = config.SubagentKind != nil && *config.SubagentKind == core.SubagentKindWorker && !durableRelay.jevDisabled`. Without widening this flag, an oracle's worker calls `suppressChildAssessment()` in `go/internal/worker/relay_verdict.go:226` and never emits a `RecoverQuota` assessment. Already-running older oracle workers continue with their startup flag until parked/unparked or upgraded.

- Observation: Planned in-place harness-bridge reload **kills** hosted agent terminals and clears harness-owned background task tracking.
  Evidence: Verified in `go/internal/worker/acp.go:1727-1730` (`terminals.Shutdown` on bridge retirement: "no terminal from this connection may outlive it"), `go/internal/worker/terminal.go:323-349` (kills live terminal process groups), and `go/internal/worker/worker_runtime_unix_dispatch.go:1903` → `go/internal/worker/relay_background.go:1316-1344` (`retireHarnessProcessState` clears AIR/Kimi/Antigravity tasks and `taskSettledAtMs`). Tolerating `BackgroundCommands` therefore permits terminating harness-hosted background commands—harmless for managed children (whose failure path immediately parks and stops those tasks anyway in `daemon_subagent_park.go:95-157,262-271`), but a regression if enabled for top-level sessions.

- Observation: `ActiveUserShells` must keep blocking in-place quota Moves.
  Evidence: A running user shell is an in-flight `RunUserShell` dispatch (`go/internal/worker/relay_commands.go:2317`), which `effectfulCommandInProgress` counts (`worker/relay_commands.go:2416-2424`), causing `admitInPlaceHarnessRestart` (`worker/relay_commands.go:947-950`) to refuse after the hold is taken and the destination is staged.

- Observation: `HoldInPlaceMoveDispatch` does not own or exclude a foreign `CheckpointBarrier`.
  Evidence: `worker/relay_commands.go:754-784` checks `quiescedOp != nil` (`worker/relay.go:678`) without checking or setting `CheckpointBarrier`, while `BeginCheckpoint` has independent admission/promotion (`worker/relay_commands.go:1912-1933`). Post-hold quota execution (`controller_move_session_execute.go:687-690`) should clear `QueuedPrompts` (which the dispatch hold captures and replays) on its check copy, NOT `CheckpointBarrier`.

- Observation: `ActivityFacts` (`go/internal/core/activity.go:47-117`) uses `PromptStartedAtMs`, `HarnessTurnStartedAtMs`, `ToolsInFlight`, `AntigravityTaskStartedAtMs`, `TaskSettledAtMs`, `BackgroundCommands`, `ActiveAgentTerminals`, `ActiveUserShells`, `BackgroundWorkKnown`, `GoalActive/Running/PendingResume/Decision/Synchronized`, `AcpReady`, `CheckpointOnly`, `CheckpointBarrier`, `CapacityRetryArmed`, and `Execution`. `PreparationFailed` in `IdleFor` (`core/activity.go:892-910`) *relaxes* whole-worker replacement rather than blocking it, so `RelayOperationalState.SafeToMove` must explicitly reject `s.HarnessPreparationFailed()` and `s.Steering != nil && s.Steering.HoldsQueue()` (`core/relay_snapshot.go:445-448`) for quota Moves.

- Observation: `SubagentCandidate.Choices.Efforts` is the profile's default-model catalog, not scoped to the session's model (`daemon/server_runtime_api.go:5896-5906`, `server/server_api_subagents.go:1280-1291`), and `EffectiveSessionConfigFromOperational` returns catalog defaults rather than accepted overrides (`core/acp.go:1563-1600`).
  Evidence: Filtering `eligibleDestinations` on `Choices.Efforts` using effective effort would falsely reject valid destinations. `validatePreservedConfiguration` already validates exact accepted overrides per model during Move preparation/execution and `prepareQuotaMovePlan` already advances to the next candidate on preparation refusal.

- Observation: Putting `admitMoveSession` inside `RuntimeState.UnparkSubagent` creates six structural hazards for marginal benefit (saving one fast 429 before mid-turn auto-move): unconditional `UpgradeActivityDescribed` holding daemon handoff (`daemon/daemon_lifecycle.go:732-739`), failed parked Move leaving `RecoverySession` / `HoldsRetryState()` residue that refuses subsequent Moves on other profiles (`controller/controller_move_session_prepare.go:166-168`), concurrent `UnparkSubagent` races where a stale parked plan can execute as a live Move (`MoveFingerprint` excludes `source.State`), `Outcome == "interrupted"` returning a nil Go error (`controller/controller_move_session_finish.go:90-132`), Windows SSH Moves being unsupported (`controller_move_session_prepare.go:30`), and per-wake capability discovery cost.
  Evidence: Verified across `daemon_lifecycle.go`, `controller_move_session_finish.go`, `controller_move_session_prepare.go`, and `controller_subagent_park.go`.

- Observation: A reused pooled oracle (Round 2+) that hands back on a quota-retry turn (`quota-retry-<ordinal>` or `quota-move-<op>`) and then suffers a child-loss transition before ordinary finish reconciliation can falsely settle `"the oracle stopped"`.
  Evidence: `store/database_oracle_pool.go:409-426` checks `core.ReportAnswers(*command, expectedInput)` and `core.ReportAnswers(*command, *carrier)`, and only falls back to accepting an unmatched handback when `!earlier` (Round 1). `core.CarriedCommand` (`core/continuation.go:45-53`) unwraps only restart continuations (`auto-continue-restart-`), not quota retries.

- Observation: `CloseSubagent` (`daemon/server_runtime_api.go:605`) is a suspend, not a permanent close; permanent child close is `CloseSubagentRequest` (`daemon/daemon_close.go:1469-1533`). Furthermore, `discoverProfileCandidates` omits profiles on transient discovery errors from `Offered`, so "absent from `Offered`" is NOT positive proof of unusable credentials (`daemon/server_runtime_api.go:946-1000`), and `askOraclePool` at `server_runtime_api_oracle_pool.go:79-82,163` returns `earlier` even when `ResolveOracleSelection` fails, which can wrongly emit `"a fresh oracle is answering"` when no oracle started.

- Observation: Removing `latchExclusivity.closePurpose()` in `controller/controller_checkpoint_lease.go:248-253` also requires updating its caller in `controller/controller_lifecycle.go:357`.

- Observation: No code produces a `quota-move-<operation>` command id. An in-place quota Move resumes with `InPlaceContinuationCommandID` when set (children on protocol >= `RelayHeldQuotaRetryProtocol` get `quota-retry-<completed ordinal>`), otherwise `quota-retry-<operation id>`.
  Evidence: `controller.quotaMoveContinuationCommand` and `setChildQuotaMoveCommand` (`controller/controller_move_session.go`). That rule now has one owner, `(*core.MoveOperation).QuotaContinuationCommandID()`, which the controller and `store.oraclePoolHandbackAnswersWith` both call.

- Observation: The Milestone 2 code first let a managed-child quota Move through on a checkpoint-only worker, because `IdleFor` relaxes `CheckpointOnly` for the context it builds. `SafeToMove(MovePurposeChildQuotaRetry)` now rejects `CheckpointOnly` explicitly.

- Observation: The relay test fixture loses hosted-terminal state when a connection is closed and reopened, so a daemon-level test cannot show a hosted agent terminal surviving to the quota Move gates. In that fixture, injecting a queued follow-up changed the continuation frontier, and daemon prepare refused with "quota Move source frontier changed during preparation" (`daemon/daemon_session_move.go:434-439`). Whether the real worker changes `Continuation.UserCommandID` when a prompt is queued is still being checked.

## Decision Log

- Decision: Create one shared predicate `(k SubagentKind) RecoversQuota() bool` in `go/internal/core/subagent.go` returning `true` for `SubagentKindWorker` and `SubagentKindOracle`, and `false` for `SubagentKindReviewer`.
  Rationale: Enforces one owner across worker (`worker_runtime_unix.go:1959`) and daemon (`daemon_continuation.go:487`). Reviewers stay excluded because reviewer retries belong in `review_host`.
  Date/Author: 2026-12-14 / Parent session (confirmed by all 3 oracles).

- Decision: Allow claimed children (`worker` and `oracle`) to attempt automatic quota Move on any quota stop (5-hour or weekly), while keeping `accounts.LongWindowStop` for top-level sessions; fix Move reason text using actual timestamp difference (`resetMs - nowMs > 5h`); attach kind-specific child closing advice (`"Ask the oracle again after quota resets."` vs `"Start a new sub-agent or send again after quota resets."`) on ALL child fallback paths, including early returns and Move-failure fallbacks.
  Rationale: Children never schedule timed retries (`ResetAtMs = nil; RetryAtMs = nil`), so gating child Moves on `LongWindowStop` causes immediate avoidable failures on 5-hour limits. Attaching kind-specific advice across all fallback exits ensures oracles never print `spawn_worker`/`send_message` instructions even after a failed Move or old-protocol fallback.
  Date/Author: 2026-12-14 / Parent session (hardened from Oracles 2 & 3).

- Decision: Drop the proposed effort filter in `eligibleDestinations`.
  Rationale: `SubagentCandidate.Choices.Efforts` is not model-scoped and `EffectiveSessionConfigFromOperational` returns defaults rather than accepted overrides; filtering there would reject valid destinations. Move preparation/execution already validates model-scoped accepted overrides and retries the next candidate on preparation refusal.
  Date/Author: 2026-12-14 / Parent session (adopted from all 3 oracles).

- Decision: Fix `oraclePoolLossWith` (`store/database_oracle_pool.go:409-427`) to correlate `quota-retry-<ordinal>` and `quota-move-<op>` handbacks back to the current round's input/carrier command via `session_turn_usage` and `session_moves` (with a bounded cycle-safe hop loop), without any schema migration.
  Rationale: Prevents false `"the oracle stopped"` settlements when a reused Round 2+ pooled oracle completes a quota-retried turn and then suffers a child-loss transition before ordinary finish reconciliation, while never accepting a stale Round 1 handback.
  Date/Author: 2026-12-14 / Parent session (adopted from Oracles 2 & 3).

- Decision: Scope in-place `SafeToMove` background-work relaxation strictly to **managed children** via a new `MovePurposeChildQuotaRetry` value and one `IdleContext.ToleratesHarnessBackground` flag, keeping top-level `MovePurposeQuotaRetry` strict, keeping `ActiveUserShells` blocking, keeping foreign `CheckpointBarrier` blocking, rejecting `Execution == Closed`, `HarnessPreparationFailed()`, and `Steering.HoldsQueue()` on quota Moves, clearing only `QueuedPrompts` at `controller_move_session_execute.go:687-690`, and switching whole-worker close barriers (`controller_checkpoint_barrier.go`) directly to `SafeToReplace`.
  Rationale: In-place bridge reload kills hosted agent terminals and clears harness-owned task state. For managed children, refusing the Move immediately fails and parks the child (killing those exact tasks anyway), so moving is strictly better; for top-level sessions, silently killing a running build would regress today's behavior. Reusing `IdleFor` via one `IdleContext` flag keeps one single source of truth instead of duplicating activity rules. Keeping `ActiveUserShells` and foreign `CheckpointBarrier` blocking avoids post-hold worker rejection and barrier interference.
  Date/Author: 2026-12-14 / Parent session (adopted from all 3 oracles).

- Decision: Drop pre-wake parked Move inside `RuntimeState.UnparkSubagent`, and keep only the narrow ask-time dead-parked oracle skip/replacement when a parked oracle's profile is **positively exhausted** (or disabled/removed) and no usable same-harness Move destination exists.
  Rationale: With Milestones 1 and 2, parked workers and parked oracles that have a healthy same-harness peer simply wake through the single existing `UnparkSubagent` path, hit one fast 429, and move in place via the single existing `continuation` Move pipeline—avoiding six concurrency, handoff-drain, sealed-Move residue, and Windows SSH bugs. The one case mid-turn continuation cannot solve is a parked oracle with no healthy same-harness destination (e.g., `[fable, codex]` when all Codex profiles are exhausted), which the small ask-time fallback handles cleanly on positive exhaustion only (never discarding context on transient discovery errors or `IneligibleCreditsNotAllowed`).
  Date/Author: 2026-12-14 / Parent session (adopted from Oracle 1 simplification + Oracles 2 & 3 safety fixes).

- Decision: Keep auto-suspended children (`ChildLifeAutoSuspended`) out of scope.
  Rationale: Auto-suspended children resume through `resumeAutoSuspendedChild` rather than `UnparkSubagentWorker` and are tracked separately in `#2097`.
  Date/Author: 2026-12-14 / Parent session.

- Decision: Defer Milestone 3's ask-time replacement of a parked oracle to #2147.
  Rationale: Pooled oracles already stop reusing a member that failed a round (`store.OraclePoolChildren` marks it retired), so after Milestone 1 the remaining gap is single (balance-mode) oracles whose every same-harness profile is exhausted. Closing it needs a new guarded close or a durable retirement fact for single oracles. The first worker stopped on it, and it found that `discoverProfileCandidates` reports discovery failures in `Unavailable` with a nil error, which makes "no destination" hard to prove. The user was asked and was away, so the recommended, reversible default was taken.
  Date/Author: 2026-12-14 / Parent session.

- Decision: Correlate a pooled oracle's quota-retry handback only through `session_turn_usage` and drop the `session_moves` lookup.
  Rationale: Finished Move rows are reaped, so they are not a durable link. Only workers at or after `RelayHeldQuotaRetryProtocol` (102) carry the `RecoversQuota` flag for oracles, and they name each child retry `quota-retry-<completed ordinal>`. Every completed turn keeps its `session_turn_usage` row. A goal-resume continuation still uses the operation id (`setChildQuotaMoveCommand` sets the ordinal id only for prompt continuations), so a pooled oracle resumed that way is not correlated if it is lost before settlement.
  Date/Author: 2026-12-14 / Parent session (from review round 2).

- Decision: Implement #2147 (Milestone 3, revised) by replacing a single-mode oracle when the shared profile health record marks its current profile and model out of quota.
  Rationale: The user wants a simple design that leaves a corner case we can live with. `accounts.ProfileHealth` already owns "this profile and model are out of quota": it marks a pair from finished turns, ends the mark at the provider or quota-report reset or after a doubling backoff, clears it on a later successful turn, and the selectors already skip marked pairs. `askOracle` reads that mark for the oracle `liveOracle` returns, using the oracle's effective model. If the pair is marked and the oracle has not accepted this request, it resolves a fresh selection; if one can start, it registers an oracle that replaces the old one, and otherwise it asks the old oracle. `core.AdmitRegistration` admits a registrant that replaces a live single-mode oracle, and `PreparedSpawn.ReplacesOracle` keeps the replacement across a replay. The old oracle is not closed.
  Earlier version: a daemon-memory note per oracle, set by the quota continuation, plus a profile exclusion in the selector. Three review rounds found that this second copy of the fact went stale after a manual Move or a recovery, and missed notes left by earlier oracles. Replacing it with the existing owner removed that category and 141 lines.
  Accepted corner cases: (1) a quota stop that sets no health mark, such as a bare `quota_limit` without a usage-limit diagnostic, leaves the old oracle reused as before; (2) a replay whose acknowledgement was lost, racing a replacement, can be answered by both oracles; (3) with an unknown reset, the old oracle is woken once more when the health backoff ends.
  Date/Author: 2026-12-14 / Parent session (user: "simple design that leaves a corner case we can live with").

- Decision: Settle a recovering child's quota stop in the daemon when quota recovery is off (#2148), using an answer-only claim.
  Rationale: The worker decides at launch whether to defer a child's quota stop, and the wait holds a deferred child stop until a recovery or fallback is recorded (`sessionruntime/wait_policy.go:333`). So the daemon must answer every deferred child stop even with recovery off. `continuationClaim` stays the only reader of the setting and returns `claimAnswerOnly` for a recovering child that nothing else owns while recovery is off. Pending work remembers the mode it was admitted under and stays valid only while the claim matches that mode. A change in either direction drops it and checks the session again at once, without failure backoff. `prepare(answerOnly)` records the no-retry answer "Automatic quota recovery is off." Automatic quota Move admission checks the setting under the owner lock (`lifecycleStart.automaticQuotaRecovery` in `admitLifecycleLocked`), and every dropped Move plan releases its placement reservation. Two simpler versions were tried and replaced. One mapped an answer-only claim back to `claimAllowed` through a shim. The other claimed children whatever the setting, which let a Move start after recovery was turned off and left a pending provider wait with nothing to wake it. Top-level sessions are unchanged, except that their automatic quota Moves are now also refused at admission when recovery is off.
  Known limit, accepted by the user at the round-3 review check-in: `wait` accepts either answering claim when it records a fresh answer. If recovery toggles after a plan enters the submitting phase, an answer prepared under the old mode is still recorded; for example, a sub-agent can finish with "Automatic quota recovery is off." just after recovery was turned back on. The answer was true when decided, and the parent can ask again. Closing it would mean making the check before the fresh command the admission point and sending a mode mismatch to `recheckAfterClaimChange`.
  Date/Author: 2026-12-14 / Parent session (user chose push-then-fix after round 3 of the first chain and push-as-is after round 3 of the #2148 chain).

- Decision: Treat a follow-up prompt that reaches a quota-stopped child as superseding that turn's quota recovery, as the relay already does, and do not redesign the continuation frontier in this change.
  Rationale: An accepted prompt replaces `ContinuationState` (`core/relay_snapshot_commands.go:658-675`, journaled at `worker/relay_commands.go:1541-1550`), so the daemon prepare frontier check (`daemon/daemon_session_move.go:434-438`) refuses the stale Move. The new prompt then runs, hits the same quota, and its own stop starts a fresh Move: the prior-failure check in `prepare` is keyed to `QuotaCompletedCommandID`, so a new completed turn tries again. The cost is one extra fast quota failure, not a stuck session. A prompt accepted during the dispatch hold no longer aborts the Move at the post-hold gate. The quota retry is then refused as superseded (`isSupersededChildQuotaContinuation`), and the queued prompt replays on the new profile. Keeping the quota-stopped turn's continuation authoritative while follow-ups queue separately would change relay journal semantics for withdrawal, handback, replay and FIFO order, which is out of proportion here.
  Date/Author: 2026-12-14 / Parent session.

## Outcomes & Retrospective

Milestones 1 and 2 landed: oracles move in place to a healthy same-harness profile on a quota stop, managed children move on 5-hour stops too, and a managed child's automatic quota Move no longer waits for harness-owned background work. Milestone 3 was first deferred to #2147 and then built in a simpler form: a single-mode oracle is replaced when shared profile health marks its profile and model out of quota, and three rare corner cases were accepted. A sub-agent whose quota stop arrives after recovery is turned off now gets a no-retry answer instead of hanging (#2148). No daemon-level test runs a child with a live background command through the Move, because the relay fixture cannot keep that state across reopen; the decision table is tested in `core`.

Not yet implemented. Will be updated after implementation, validation, and review.

## Context and Orientation

Mjolnir is a Go program under `go/` with two binaries: `mj` (CLI, TUI, and daemon control plane) and `mj-worker` (one per session, local or remote, owning the agent harness bridge and durable relay journal). Build and test commands run from `go/` using `go/scripts/go-dev test` and `go/scripts/go-dev vet`.

Key terms used in this plan:

- **Daemon** (`go/internal/daemon`): The control plane (`mj daemon-run`) owning the SQLite database (`go/internal/store`), session lifecycle serialization (`owner.lifecycle`), quota polling (`pollers_quota.go`), profile health (`accounts.ProfileHealthShared()`), and sub-agent orchestration (`ApiBackend`).
- **Worker** (`go/internal/worker`): The per-session data plane (`mj-worker`) hosting `DurableRelay` and the ACP harness bridge (Codex, Claude, Muse, Kimi, Antigravity, OpenCode).
- **Sub-agent kinds** (`core.SubagentKind` in `go/internal/core/subagent.go`): `SubagentKindWorker` (`spawn_worker` children, including standalone orchestrators), `SubagentKindOracle` (`ask_oracle` read-only advisors—either one single "balance" oracle or a multi-member "oracle pool"), and `SubagentKindReviewer` (review children managed by `review_host`).
- **Parked child** (`core.SessionStateParked`): An idle sub-agent whose turn finished and was reported to its parent, after which the daemon stopped its worker process. `SessionState.CanReceiveChildWork()` (`go/internal/core/state.go:1254`) returns `true` for `Parked`; sending work calls `RuntimeState.UnparkSubagent` (`go/internal/daemon/daemon_subagent_park.go:380`) to restart the worker.
- **Continuation service** (`go/internal/daemon/daemon_continuation.go` and `daemon_continuation_quota.go`): Watches worker snapshots for turns whose verdict is `AssessmentActionRecoverQuota` (`Deferred`), claims eligible sessions via `continuationClaim`, plans either `planMove` (same-harness in-place Move to another eligible profile) or `planWait` (records a `QuotaRecovery` notice/deadline in the worker via `RelayCommandSetQuotaRecovery`), and executes the plan.
- **In-place Move** (`controller_move_session_prepare.go`, `controller_move_session_execute.go`, `daemon_session_move.go`): A same-target Move on relay protocol >= 93 (`RelayRetiredLoginAndContinuityProtocol`). It takes a worker-side dispatch hold (`HoldInPlaceMoveDispatch`), stages the destination profile's login, sends `RestartHarnessInPlace` to retire the old ACP bridge (calling `terminals.Shutdown` and `retireHarnessProcessState`) and start a new bridge on the destination profile, submits the continuation command (`SubmitFront`, using ordinal ID `quota-retry-<ordinal>` on protocol >= 102 `RelayHeldQuotaRetryProtocol` or `quota-move-<op>` earlier), and releases the hold.
- **SafeToMove / IdleFor** (`go/internal/core/activity.go` and `go/internal/core/relay_snapshot.go`): `ActivityFacts` summarizes execution state, prompt/harness turn timestamps, tools in flight, queued commands, steering, goals, user shells, hosted agent terminals, background commands, Antigravity task timestamps, task settle timestamps, and provider sync flags. `IdleFor` computes strict whole-worker replacement safety (`SafeToReplace`). `SafeToMove` takes a `MovePurpose` and is called at daemon prepare (`daemon_session_move.go:430`), controller prepare (`controller_move_session_prepare.go:563`), and in-place post-hold execute (`controller_move_session_execute.go:688,695`), while whole-worker close barriers (`controller_checkpoint_barrier.go:170,209,254,339`) guard suspending/stopping the entire worker process.

How the pieces fit together:

1. `go/internal/core/subagent.go`, `activity.go`, and `relay_snapshot.go` own the pure predicates (`SubagentKind.RecoversQuota`, `IdleContext`, `IdleFor`, `MovePurpose`, `SafeToMove`).
2. `go/internal/worker/worker_runtime_unix.go:1959` sets `durableRelay.recoversChildQuota`, governing whether `relay_verdict.go:193` emits `AssessmentActionRecoverQuota` (`Deferred`) instead of suppressing the child assessment.
3. `go/internal/store/database_oracle_pool.go` settles pooled oracle members atomically, retires non-completed pooled children, and runs `oraclePoolLossWith` on child loss. `database_sessions.go` owns `ListSubagentDetails`, `RecordPermanentChildCloseIntentWithCommit`, and `OracleAlreadyLive` enforcement via `core.AdmitRegistration`.
4. `go/internal/controller/controller_checkpoint_barrier.go`, `controller_checkpoint_lease.go`, `controller_lifecycle.go`, `controller_move_session_prepare.go`, and `controller_move_session_execute.go` own barrier checks, prepare source-lease checks, and post-hold Move execution.
5. `go/internal/daemon/daemon_continuation.go`, `daemon_continuation_quota.go`, `daemon_session_move.go`, `daemon_close.go`, `server_runtime_api_oracle.go`, and `server_runtime_api_oracle_pool.go` own quota claiming/planning, Move preparation, guarded permanent child close, and `ask_oracle` dispatch.

## Plan of Work

The work is split into three independently verifiable milestones. No database schema migration and no relay protocol version bump are needed.

### Milestone 1: Oracle Automatic Quota Recovery, Child Short-Window Moves, and Pool Loss Retry Correlation

Goal: Enable mid-turn and post-wake automatic quota Moves for `SubagentKindOracle` (single and pooled), allow managed children to auto-move on both 5-hour and weekly quota stops, produce accurate oracle-appropriate fallback notices across every fallback path, and ensure `oraclePoolLossWith` preserves a reused pooled oracle's quota-retry handback if loss beats ordinary finish reconciliation.

Edits:

1. **`go/internal/core/subagent.go`**: Add one shared predicate on `SubagentKind`:

        // RecoversQuota reports whether managed children of this kind participate
        // in automatic quota recovery. Reviewers are excluded because retrying a
        // failed review belongs in the review host.
        func (k SubagentKind) RecoversQuota() bool {
            return k == SubagentKindWorker || k == SubagentKindOracle
        }

2. **`go/internal/worker/worker_runtime_unix.go`**: At line 1959, keep the nil guard and switch the kind check to the shared predicate:

        durableRelay.recoversChildQuota = config.SubagentKind != nil && config.SubagentKind.RecoversQuota() &&
            !durableRelay.jevDisabled

3. **`go/internal/daemon/daemon_continuation.go`**: At line 487 in `continuationClaim`, use the shared predicate:

        (!isChild || child.Kind.RecoversQuota())

4. **`go/internal/daemon/daemon_continuation_quota.go`**:
   - In `prepare` (lines 313–361), capture `childKind *core.SubagentKind` inside the existing `owner` lock read (`if record, found := current.State.Subagents.Get(id); found { kind := record.Kind; childKind = &kind }`) and pass `childKind` inside `quotaMoveShape`. Delete the duplicate owner-lock read in `prepareQuotaMovePlan` (lines 1064–1072).
   - Add one small helper `childQuotaFallbackAdvice(kind *core.SubagentKind) string` returning `" Ask the oracle again after quota resets."` when `kind != nil && *kind == core.SubagentKindOracle`, and `" Start a new sub-agent or send again after quota resets."` otherwise.
   - Ensure every child fallback path includes that kind-specific advice cleanly:
     - Store `childKind *core.SubagentKind` on `planMove` (or append the advice in `prepare` on the early returns at `:570` and `:579` as well as `:596-598`, and in `quotaSchedule` right after appending the Move failure text at `:909` when `planned.childKind != nil`). Checking that order keeps the existing sentence order (`Profile X is out of quota until T.` + `[refusal/failure details]` + `[child/oracle closing advice]`) while covering every fallback path (prior failed Move, old protocol, no destination, and newly failed Move).
   - At line 532, allow children to attempt a Move on short (5-hour) as well as long (weekly) stops:

            if !handedBack && (child || accounts.LongWindowStop(windows, modelName, statedAt, reset, nowMs/1000)) {

   - At lines 1051–1056 in `prepareQuotaMovePlan`, compute the destination Move reason from the actual timestamp difference (`resetMs - nowMs > 5*time.Hour.Milliseconds()`):
     - If `resetMs - nowMs > 5*time.Hour.Milliseconds()`: `"the quota for profile %s resets at %s, more than five hours away"`
     - Else (5-hour or shorter reset): `"the quota for profile %s resets at %s"`
     - If `reset == nil`: `"the quota for profile %s has no known reset time"` (unchanged).
   - Do **not** add an effort filter to `eligibleDestinations` (keep it checking same harness, `NativeContinuity`, `model`, health, and `accounts.Ineligibility`).

5. **`go/internal/store/database_oracle_pool.go`**:
   - In `oraclePoolLossWith` (lines 404–427), replace the direct `core.ReportAnswers` check with a small helper `oraclePoolHandbackAnswersWith(tx Queryer, childID, handbackCmd, expectedInput string, carrier *string) (bool, error)`:
     - Check direct/restart match: `core.ReportAnswers(handbackCmd, expectedInput)` or (`carrier != nil && core.ReportAnswers(handbackCmd, *carrier)`).
     - Otherwise, walk quota-retry ancestry up to 16 hops with a `visited` set starting at `cur := core.CarriedCommand(handbackCmd)`:
       - First, if `rest, ok := strings.CutPrefix(cur, core.GeneratedPromptQuotaRetry.Prefix())` (i.e. `"quota-retry-"`), parse uint64 ordinal `ord` and query `SELECT command_id FROM session_turn_usage WHERE session_id=?1 AND completed_ordinal=?2`.
       - Also (when `session_turn_usage` has no row for that ordinal, or when `cur` is a legacy `quota-move-<op>` ID), query `SELECT operation_json FROM session_moves WHERE session_id=?1` and decode `core.MoveOperation`: if `op.QuotaCompletedCommandID != nil` and (`(op.QuotaContinuationCommandID != nil && *op.QuotaContinuationCommandID == cur)` or `cur == core.QuotaMoveContinuationID(op.OperationID)` or `(op.QuotaCompletedOrdinal != nil && cur == core.GeneratedPromptQuotaRetry.CommandID(*op.QuotaCompletedOrdinal))`), step to `*op.QuotaCompletedCommandID`. (Verify exact `core.MoveOperation` JSON field names and `quotaMoveContinuationCommand` ID format when editing.)
       - Whenever the stepped command matches `expectedInput` or `*carrier` via `core.ReportAnswers`, return `true, nil`.
     - If the chain does not match, keep the existing first-round fallback (`!earlier` at lines 421–426) unchanged.

Milestone 1 proof: Tests in `core`, `worker`, `store`, and `daemon` verify:
- `SubagentKindOracle.RecoversQuota() == true`, `SubagentKindWorker.RecoversQuota() == true`, `SubagentKindReviewer.RecoversQuota() == false`.
- Worker with real `SubagentKindOracle` config emits `AssessmentActionRecoverQuota` (`Deferred`) on usage limit (`TurnEnd == nil`), while `SubagentKindReviewer` still suppresses assessment.
- `continuationClaim` returns `claimAllowed` for `SubagentKindWorker` and `SubagentKindOracle`, and `claimBlocked` for `SubagentKindReviewer`.
- A child (worker or oracle) on a 5-hour quota stop plans `planMove` with non-misleading reason text, while a top-level session on a 5-hour stop still plans `planWait`.
- Oracle fallback notices on no-destination, old-protocol, prior-failed-Move, and newly-failed-Move paths end with `"Ask the oracle again after quota resets."` and never contain `send_message` or `spawn_worker`.
- Pooled oracle end-to-end: (a) successful quota Move keeps the round open (`oraclePoolLossWith` never fires) and settles `completed` on the resumed turn's answer; (b) pre-commit failure / no-destination `planWait` settles the member `failed` with the oracle notice, retires the child, and parks; (c) committed reload failure into `Error` settles `"the oracle stopped"` cleanly via `oraclePoolLossWith`; (d) reused Round 2+ pooled oracle that hands back under `quota-retry-<ordinal>` (and chained retries) and then transitions to `Lost`/`Error` before normal reconciliation settles `completed` with Round 2's handback (never Round 1's stale handback).

### Milestone 2: Child-Only In-Place `SafeToMove`, Post-Hold Queue Consistency, and Close Barrier Strictness

Goal: Allow managed-child automatic in-place quota Moves to succeed when harness-owned background commands or hosted agent terminals are running (fixing the 6-profile refusal cascade on `p3-21563` etc.) and when follow-up prompts are queued behind the dispatch hold, while keeping top-level sessions, manual Moves, user shells, foreign checkpoint barriers, active steering holds, and whole-worker close barriers strictly protected.

Edits:

1. **`go/internal/core/activity.go` and `go/internal/core/relay_snapshot.go`**:
   - Add `MovePurposeChildQuotaRetry` to `core.MovePurpose`:

            const (
                MovePurposeManual MovePurpose = iota
                MovePurposeQuotaRetry
                MovePurposeChildQuotaRetry
            )

   - Add one boolean field `ToleratesHarnessBackground bool` to `core.IdleContext` right next to `QueuedPromptsTolerated` and `BarrierIsOurs` (`core/activity.go:808-855`), plus a builder method `(c IdleContext) ToleratingHarnessBackground() IdleContext`.
   - Inside `IdleFor(facts *ActivityFacts, context *IdleContext, nowMs int64)` (`core/activity.go:876-939`):
     - When `context.ToleratesHarnessBackground` is true, on `adjusted := *facts`:
       - Zero `adjusted.BackgroundCommands = 0`
       - Zero `adjusted.ActiveAgentTerminals = 0`
       - Zero `adjusted.AntigravityTaskStartedAtMs = nil`
       - Zero `adjusted.TaskSettledAtMs = nil`
       - Clear `adjusted.BackgroundWorkKnown = nil` (only so `QuietAt` does not block on `BackgroundWorkKnown == false`)
       - Keep `adjusted.ActiveUserShells`, `adjusted.Execution`, `adjusted.PromptStartedAtMs`, `adjusted.HarnessTurnStartedAtMs`, `adjusted.ToolsInFlight`, `adjusted.QueuedCommands`, `adjusted.GoalRunning`, `adjusted.GoalPendingResume`, `adjusted.GoalDecision`, `adjusted.GoalSynchronized`, `adjusted.AcpReady`, `adjusted.CheckpointOnly`, `adjusted.CheckpointBarrier`, and `adjusted.CapacityRetryArmed` completely intact!
     - In `replacementProviderBlocker(facts, context.Harness, context.Replacement)` (or pass `context`): when `context.ToleratesHarnessBackground` is true, skip the Kimi (`known == nil || !*known`) and Antigravity (`known != nil && !*known`) background-inventory blockers, while keeping the Codex `!facts.GoalSynchronized` blocker!
   - Update `core.SafeToMove(facts *ActivityFacts, harness HarnessKind, purpose MovePurpose) bool` (`core/activity.go:1000-1002`):
     - `MovePurposeManual`: `return SafeToReplace(facts, harness)` (unchanged).
     - `MovePurposeQuotaRetry` (top-level automatic quota Move): reject `facts.Execution == RelayExecutionStateClosed`, then `return SafeToReplace(facts, harness)` (top-level background commands remain protected!).
     - `MovePurposeChildQuotaRetry` (managed-child automatic in-place quota Move): reject `facts.Execution == RelayExecutionStateClosed`, then run `IdleFor(facts, &ctx, EpochMillis()).IsIdle()` with `ctx := NewIdleContext(harness, WorkerReplacementOther).ToleratingHarnessBackground()`.
   - Update `(*RelayOperationalState).SafeToMove(harness HarnessKind, purpose MovePurpose) bool` (`core/relay_snapshot.go:1392-1398`):
     - `MovePurposeManual`: `return s.SafeToReplace(harness)` (unchanged).
     - `MovePurposeQuotaRetry`, `MovePurposeChildQuotaRetry`: explicitly reject `s.HarnessPreparationFailed()` and `s.Steering != nil && s.Steering.HoldsQueue()` (because `IdleFor` treats `PreparationFailed` permissively for whole-worker replacement, and queue-holding steering can block the quota retry prompt after dispatch release), then call `SafeToMove(&facts, harness, purpose)`.
   - Add one shared helper in `go/internal/controller/controller_move_session_decide.go` (or `core`):

            // QuotaMovePurpose selects the MovePurpose for an automatic in-place
            // quota Move: managed children tolerate harness-owned background work
            // (which failing and parking would stop anyway), while top-level
            // sessions keep strict SafeToReplace.
            func QuotaMovePurpose(isSubagent bool) core.MovePurpose {
                if isSubagent {
                    return core.MovePurposeChildQuotaRetry
                }
                return core.MovePurposeQuotaRetry
            }

2. **`go/internal/daemon/daemon_session_move.go`, `go/internal/controller/controller_move_session_prepare.go`, and `go/internal/controller/controller_move_session_execute.go`**:
   - At `daemon_session_move.go:422-430`: when `quota != nil && preparation.InPlace && !preparation.CrossHarness`, use `purpose = controller.QuotaMovePurpose(facts.isSubagent)` (passing whether `sessionID` is in `Subagents` from the existing `facts` owner-lock read in `prepareMoveSessionFor`). Clear `operational.QueuedPrompts = nil` (keep clearing `CheckpointBarrier` ONLY on `MovePurposeManual`? Wait: check existing tests of `prepareMoveSessionFor` with `CheckpointBarrier` first—if no quota test expects a foreign `CheckpointBarrier` to be cleared at prepare, leave `operational.CheckpointBarrier` intact on quota Moves at all three gates so a foreign barrier consistently blocks!).
   - At `controller_move_session_prepare.go:555-563`: match daemon prepare—select `purpose = QuotaMovePurpose(c.State.Subagents.ContainsKey(sessionID))` when `quotaMove != nil && checked.InPlace && !checked.CrossHarness`, and leave `CheckpointBarrier` intact on quota Moves while clearing `QueuedPrompts`.
   - At `controller_move_session_execute.go:687-690`: fix the post-hold quota gate to use a local copy with **only** `QueuedPrompts` cleared (never clearing a foreign `CheckpointBarrier`) and `QuotaMovePurpose(c.State.Subagents.ContainsKey(id))`:

            if operation.QuotaStopReason != nil {
                check := operational
                check.QueuedPrompts = nil
                if !check.SafeToMove(sourceHarness, QuotaMovePurpose(c.State.Subagents.ContainsKey(id))) {
                    return errors.New("automatic quota Move aborted because the session is working")
                }
            }

     Do **not** change `QuotaMoveFingerprint` or protocol-93 ordering; both prepare sites already call `QuotaMoveFingerprint` right after and reject pre-93 workers.

3. **`go/internal/controller/controller_checkpoint_barrier.go`, `controller_checkpoint_lease.go`, and `controller_lifecycle.go`**:
   - At `controller_checkpoint_barrier.go:170,209,254,339`, replace `SafeToMove(harness, purpose)` / `SafeToMove(harness, core.MovePurposeQuotaRetry)` with `SafeToReplace(harness)` (gated on `exclusivity == latchExclusivityQuota` at `:165` and `:206` instead of `exclusivity.closePurpose()`).
   - Remove `latchExclusivity.closePurpose()` from `controller_checkpoint_lease.go:248-253` (or replace with `isQuotaClose() bool { return l == latchExclusivityQuota }`) and update its caller at `controller_lifecycle.go:357` (`quotaMove := exclusivity == latchExclusivityQuota`).

Milestone 2 proof: Unit and integration tests verify:
- `go/internal/core/activity_test.go`:
  - `SafeToMove(facts, harness, MovePurposeChildQuotaRetry)` returns `true` when `BackgroundCommands > 0`, `ActiveAgentTerminals > 0`, `AntigravityTaskStartedAtMs != nil`, `TaskSettledAtMs` is imminent, or Kimi/Antigravity `BackgroundWorkKnown` is `false`/`nil`.
  - `SafeToMove(facts, harness, MovePurposeQuotaRetry)` (top-level), `SafeToMove(facts, harness, MovePurposeManual)`, and `SafeToReplace` remain `false` for all of those background work conditions (preserving top-level protection).
  - `SafeToMove(facts, harness, MovePurposeChildQuotaRetry)` STILL returns `false` for `ActiveUserShells > 0`, `Execution != Idle` (including `Closed`), `PromptStartedAtMs != nil`, `HarnessTurnStartedAtMs != nil`, `len(ToolsInFlight) > 0`, `QueuedCommands > 0`, `GoalRunning`, `GoalPendingResume`, `GoalDecision`, `CheckpointBarrier`, `CheckpointOnly`, `AcpReady == false`, `CapacityRetryArmed`, and Codex `!GoalSynchronized`.
  - `(*RelayOperationalState).SafeToMove` for `MovePurposeChildQuotaRetry` and `MovePurposeQuotaRetry` returns `false` when `HarnessPreparationFailed()` is true or `Steering.HoldsQueue()` is true.
- `go/internal/daemon/controller_tests_move_session_test.go`:
  - A managed child (`SubagentKindWorker`) on a protocol >= 93 worker with a running background command / hosted agent terminal AND a queued follow-up prompt succeeds through `prepareQuotaMove` and `MoveSessionManagedControlledWithAdmission` (while a real worker-side reload test confirms the hosted terminal is terminated cleanly and the resumed turn runs).
  - A top-level session with a running background command is STILL refused by `prepareQuotaMove`.
  - A managed child with a foreign `CheckpointBarrier` held or a live active turn or a running user shell or a pre-93 worker is STILL refused.
- `go/internal/controller/controller_lifecycle_origin_delta_test.go`: `TestCutCheckedQuiescenceRefusalDefersQuotaMove` stays green.

### Milestone 3: Ask-Time Dead-Parked Oracle Fallback (Without Pre-Wake Move Inside `UnparkSubagent`)

Goal: When `ask_oracle` sees a `Parked` oracle whose stored profile is **positively** out of quota (`IneligibleOutOfQuota` or `ProfileFaultQuotaExhausted`) or disabled/removed, AND no usable same-harness Move destination exists (for example, all Codex profiles are exhausted or the target is Windows where Move is unsupported), avoid waking the doomed oracle by skipping reuse in `dispatchPoolMember` (pooled) or conditionally closing-and-replacing in `askOracle` (single, only when another configured choice is eligible). Keep healthy oracles and same-harness-movable oracles on their existing reuse path with zero extra discovery on healthy profiles.

Edits:

1. **Positive-evidence source exhaustion check (`go/internal/daemon/server_runtime_api_oracle.go` or a small `server_runtime_api_oracle_quota.go` helper file in package `daemon`):**
   - Add one focused helper `a.parkedOracleProfileExhaustedWithoutSameHarnessDestination(ctx context.Context, parentID, childID string, relation *core.SubagentRecord) (bool, error)`:
     - Check `config.QuotaRecoveryEnabled()` and `record, found := a.exports.SessionRecord(childID)`; return `(false, nil)` immediately unless `found && record.State == core.SessionStateParked`.
     - Resolve the parked child's effective `model` using the existing `store.ListSubagentDetails(parentID)` + `liveAgentSelection(nil, detail, &record.LastProfile)` rule (if `model == nil`, treat as unknown and return `(false, nil)` — never discard context on unknown model).
     - **Fast positive check BEFORE any multi-profile discovery** (zero cost on healthy oracles, never fires on transient capability errors or `IneligibleCreditsNotAllowed`):
       - Check `profile, exists := config.Profiles[record.LastProfile]`: `disabledOrRemoved := !exists || !profile.Enabled`.
       - Check login refusal / missing required login via the same typed checks as `filterEligibleProfiles` (`rejectedLogins.Refusal` / `MissingNativeLoginReason`)—NOT absence from `Offered`.
       - Check cached quota publication for `record.LastProfile` (`accounts.CandidateQuotaFromPublication` + `accounts.Ineligibility`): `outOfQuota := ineligible && reason == accounts.IneligibleOutOfQuota` (explicitly NOT `IneligibleCreditsNotAllowed`, NOT unknown quota).
       - Check `accounts.ProfileHealthShared().Unhealthy(record.LastProfile, *model, now)`: `healthExhausted := u != nil && u.Fault == accounts.ProfileFaultQuotaExhausted`.
       - If none of `disabledOrRemoved`, login refusal/missing, `outOfQuota`, or `healthExhausted` holds → return `(false, nil)` immediately!
     - If positively unusable, check whether a usable same-harness Move destination exists:
       - If the session's target is Windows (`controller.EnsureSupportedOnWindowsTarget` refuses Move), then no same-harness Move destination is usable → return `(true, nil)`.
       - If `!disabledOrRemoved` (source profile still exists in config so `NativeContinuity` can be evaluated cleanly; note removed Codex profiles lack service identity so same-harness Move is impossible): fetch `SessionProfileCandidates(ctx)` (if discovery fails with a transient error, return `(false, nil)` to preserve context!). Check `eligibleDestinations(&config, record.LastProfile, record.HarnessKind, *model, candidates.Offered, nowSec)`. If any destination exists AND `DrawScheduledCandidates` would produce at least one candidate, return `(false, nil)` so the parked oracle is reused and Milestone 1's mid-turn auto-move switches it in place while preserving its conversation!
       - Otherwise (positively exhausted/disabled/removed AND no usable same-harness Move destination) → return `(true, nil)`.

2. **Pooled oracle (`go/internal/daemon/server_runtime_api_oracle_pool.go`):**
   - Inside `dispatchPoolMember`'s **unbound reuse loop ONLY** (`:134-154`, strictly before `BindOraclePoolMember`; never touching already-registered `:91-115` or already-bound `:117-132` replay paths):
     - If `record.State == core.SessionStateParked`, call `dead, err := a.parkedOracleProfileExhaustedWithoutSameHarnessDestination(ctx, owner, child.Relation.ChildSessionID, &child.Relation)`. If `err != nil`, return `false, oraclePoolError(err)`. If `dead`, `continue` (skip reusing this parked child, letting `dispatchPoolMember` fall through to `ResolveOracleSelection` for `member.Choice`).
   - Fix the pre-existing `context_lost` / `earlier` bug at lines 161–180: return `false` for `lost` when `ResolveOracleSelection` or `StartSubagent` fails (`:163`, `:174`), so `askOraclePool` (`:79-82`) only reports `"An earlier oracle could no longer answer, so its context was lost; a fresh oracle is answering."` when a fresh oracle actually registered!

3. **Single (balance) oracle (`go/internal/daemon/server_runtime_api_oracle.go` and `daemon/daemon_close.go`):**
   - Add a guarded parked-only permanent close helper on `RuntimeState` (`CloseParkedOracleForReplacement(ctx context.Context, childSessionID, parentSessionID, requestID, expectedProfile string) (closed bool, err error)`), adapting `CloseSubagentRequest` (`daemon_close.go:1469-1533`) with:
     - Same `requestID`-keyed idempotency and deferrable `"subagent close admission"` so daemon handoff never blocks and concurrent calls converge cleanly.
     - Inside the serialized close commit (`RecordPermanentChildCloseIntentWithCommit` or a guarded sibling in `store/database_sessions.go`): verify atomically inside the write transaction that:
       1. Session still exists, is `SubagentKindOracle` owned by `parentSessionID`, is still `SessionStateParked`, and `LastProfile == expectedProfile`.
       2. No active Move operation exists on `childSessionID` (`session_moves` not active).
       3. No pending/undelivered recipient mailbox events or active input exist for `childSessionID` (`mailbox_outbox` / `mailbox_delivery_state`).
     - If any precondition fails (a concurrent ask woke it, a Move started, or mail arrived), abort the close without mutating state and return `(false, nil)`.
     - If all preconditions hold, commit the permanent `CloseKindClose` intent and finish `suspendAdmitted` (parked fast path, zero worker launch), returning `(true, nil)`.
   - In `askOracle` (`server_runtime_api_oracle.go:93-192`):
     - Before replacing any parked oracle `oracleID`, check `parentInputAcceptance(ctx, oracleID, request.RequestID)` — if this request was already accepted by `oracleID`, return accepted without replacing.
     - When `liveOracle` returns a `Parked` oracle `oracleID` and `parkedOracleProfileExhaustedWithoutSameHarnessDestination` returns `true`:
       1. Call `ResolveOracleSelection(ctx, a.asSubagentBackend(), primary.LastProfile, choices)` FIRST and hold its `reservation`.
       2. If `ResolveOracleSelection` fails (every configured choice is exhausted everywhere), do **not** close `oracleID` — return the clean selection error immediately (preserving the parked oracle's context for after reset).
       3. If `ResolveOracleSelection` succeeds (for example, `fable` is healthy while all Codex profiles are exhausted), call `CloseParkedOracleForReplacement(ctx, oracleID, primaryID, request.RequestID, oldProfile)`.
       4. If `closed == false` (lost a race to a concurrent wake/ask/Move), release `reservation`, re-check `liveOracle`, and route to `askLiveOracle`.
       5. If `closed == true`, persist `PreparedSpawn` (if `prepared != nil`) and register the fresh oracle with `StartSubagent` using the held selection/reservation. Because an earlier oracle relation exists, `askOracle` (`:181-191`) automatically emits `context_lost: true` and `"The earlier oracle could no longer answer, so its context was lost; a fresh oracle is answering."`
     - On replay with `prepared != nil && prepared.Spawn != nil` (`:93-94`): if `StartSubagent` returns `OracleAlreadyLive` (`:162-170`), check whether the live oracle returned by `liveOracle` is still a `Parked` oracle matching the dead-profile condition with no accepted input for `request.RequestID`; if so, run `CloseParkedOracleForReplacement` and retry `StartSubagent` once before falling back to `askLiveOracle`.

Milestone 3 proof: Tests in `store` and `daemon` verify:
- Positive-evidence check returns `false` on healthy profile, unknown quota, transient capability probe error, and `IneligibleCreditsNotAllowed`; returns `true` only on `IneligibleOutOfQuota`, `ProfileFaultQuotaExhausted`, disabled/removed profile, or refused/missing login when no usable same-harness Move destination exists.
- Pooled oracle: when parked `codex4` member has healthy `codex5` available, `dispatchPoolMember` reuses the parked child (preserving context for Milestone 1 auto-move); when all Codex profiles are exhausted, `dispatchPoolMember` skips reuse, calls `ResolveOracleSelection`, and does NOT set `context_lost` if selection fails.
- Single oracle configured with `[fable, codex]`:
  - Parked on dead `codex4` with healthy `codex5`: reuses parked oracle (preserving context for Milestone 1 auto-move).
  - Parked on dead `codex4` with all Codex exhausted and `fable` healthy: closes dead parked oracle via `CloseParkedOracleForReplacement`, registers fresh `fable` oracle, and returns `context_lost: true`.
  - Parked on dead `codex4` with all choices exhausted: keeps parked oracle intact (not closed) and returns the selection refusal error.
  - Race test: concurrent ask or pending mailbox event on the parked oracle causes `CloseParkedOracleForReplacement` to return `closed=false`, preserving the active oracle and never dropping queued input.
  - Replay test: crash between close and `StartSubagent` (or replay with `PreparedSpawn` set) converges cleanly to the single fresh oracle without bouncing back to the dead parked oracle.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/926c5b7426e0906eafffe21a6223bd1b/go`.

1. Milestone 1 edits and focused verification:

        ./scripts/go-dev test ./internal/core -run 'Test.*SubagentKind' -count=1
        ./scripts/go-dev test ./internal/worker -run 'Test.*(Quota|Oracle|Verdict)' -count=1
        ./scripts/go-dev test ./internal/store -run 'TestOraclePool' -count=1
        ./scripts/go-dev test ./internal/daemon -run 'Test.*(Quota|Claim|Oracle)' -count=1

2. Milestone 2 edits and focused verification:

        ./scripts/go-dev test ./internal/core -run 'Test.*(SafeToMove|SafeToReplace|DurableGoal|IdleFor|ReplacementBlockers)' -count=1
        ./scripts/go-dev test ./internal/controller -run 'Test.*(Quota|Move|Barrier|Quiescence)' -count=1
        ./scripts/go-dev test ./internal/daemon -run 'Test.*(QuotaMove|InPlaceMove)' -count=1

3. Milestone 3 edits and focused verification:

        ./scripts/go-dev test ./internal/store -run 'Test.*(Close|Oracle)' -count=1
        ./scripts/go-dev test ./internal/daemon -run 'Test.*(Oracle|CloseSubagent)' -count=1

4. Full validation (run alongside `request_review` once compilation and focused tests pass):

        ./scripts/go-dev vet ./internal/core ./internal/store ./internal/worker ./internal/controller ./internal/daemon
        GOOS=darwin ./scripts/go-dev vet ./internal/core ./internal/store ./internal/worker ./internal/controller ./internal/daemon
        GOOS=windows ./scripts/go-dev vet ./internal/core ./internal/store ./internal/worker ./internal/controller ./internal/daemon
        golangci-lint run ./internal/core/... ./internal/store/... ./internal/worker/... ./internal/controller/... ./internal/daemon/...
        ./scripts/go-dev test ./internal/core ./internal/store ./internal/controller ./internal/daemon -count=1

## Validation and Acceptance

Every milestone must include new deterministic tests that fail before the change and pass after:

1. **Milestone 1 acceptance:**
   - Real `SubagentKindOracle` worker config produces `Deferred` / `RecoverQuota` on usage limit (`TurnEnd == nil`); `SubagentKindReviewer` still suppresses assessment.
   - `continuationClaim` admits `SubagentKindOracle` and blocks `SubagentKindReviewer`.
   - Managed child (`worker` and `oracle`) on a 5-hour quota stop plans `planMove` with accurate reason text (no `"more than five hours away"`), while top-level 5-hour stop still plans `planWait`.
   - Oracle fallback notices on all fallback exits end with `"Ask the oracle again after quota resets."` and never reference `send_message` or `spawn_worker`.
   - Pooled oracle quota Move stays open through Move and settles `completed` on resumed answer; pre-commit refusal settles `failed` with oracle notice and retires the child; committed reload failure into `Error` settles `"the oracle stopped"`; reused Round 2+ pooled oracle handback on `quota-retry-<ordinal>` (including chained retries) survives a pre-reconcile loss transition and settles `completed` with Round 2's answer while never reviving Round 1's answer.

2. **Milestone 2 acceptance:**
   - `SafeToMove(..., MovePurposeChildQuotaRetry)` allows `BackgroundCommands > 0`, `ActiveAgentTerminals > 0`, `AntigravityTaskStartedAtMs != nil`, imminent `TaskSettledAtMs`, and Kimi/Antigravity unsynchronized `BackgroundWorkKnown`, while `SafeToMove(..., MovePurposeQuotaRetry)` (top-level), `MovePurposeManual`, and `SafeToReplace` keep refusing them.
   - `SafeToMove(..., MovePurposeChildQuotaRetry)` still refuses `ActiveUserShells > 0`, `Execution != Idle` (including `Closed`), active prompt/harness turn, `ToolsInFlight`, `QueuedCommands > 0`, active goal states (`GoalRunning`/`GoalPendingResume`/`GoalDecision`), `CheckpointBarrier`, `CheckpointOnly`, `AcpReady == false`, `CapacityRetryArmed`, Codex `!GoalSynchronized`, `HarnessPreparationFailed()`, and `Steering.HoldsQueue()`.
   - End-to-end managed-child Move with a running background command and a queued follow-up prompt succeeds through `prepareQuotaMove` and `MoveSessionManagedControlledWithAdmission` (protocol >= 93), while top-level with a background command, child with a foreign `CheckpointBarrier`, child with an active user shell, child with a live turn, and pre-93 worker are all refused.
   - `TestCutCheckedQuiescenceRefusalDefersQuotaMove` remains green.

3. **Milestone 3 acceptance:**
   - Positive-exhaustion helper rejects healthy profiles, unknown quota, transient discovery failures, and `IneligibleCreditsNotAllowed`.
   - Pooled oracle skips unbound parked child only on positive exhaustion with no usable same-harness destination, and does not emit `context_lost` when fresh selection fails.
   - Single oracle reuses parked oracle when a same-harness destination exists; reserves alternate choice, runs guarded parked-only permanent close, and registers fresh oracle with `context_lost: true` when all same-harness profiles are exhausted; leaves parked oracle intact when all choices are exhausted; aborts replacement and preserves queued input if a concurrent ask/wake/Move wins the race; converges cleanly on `PreparedSpawn` replay.

## Idempotence and Recovery

- Zero database migrations and zero relay protocol version bumps.
- Oracle mid-turn Moves reuse the existing durable `MoveOperation`, `recoverMoves`, and `maybeRecoverFencedInPlaceMove` paths. Already-running old oracle workers created before upgrade keep existing suppression behavior until parked/unparked or upgraded.
- Child in-place `SafeToMove` keeps `ActiveUserShells`, foreign `CheckpointBarrier`, `Steering.HoldsQueue()`, and worker-side `admitInPlaceHarnessRestart` intact; a pre-commit failure restores the source session cleanly, and a committed failure into `Error` settles pooled oracles via existing `oraclePoolLossWith`.
- Single-oracle replacement reserves a destination before attempting a guarded parked-only close, and releases the reservation on any race loss; the close is `requestID`-keyed and deferrable (`subagent close admission`) so daemon handoff never blocks and retries are idempotent.

## Artifacts and Notes

Reconnaissance maps in `.mj/agents/` of this clone:

- `.mj/agents/91eb7c4b642d03d20f1f1cbf51d5fdf9/oracle-quota-map.md`
- `.mj/agents/1e7a5dd3f2db98f9331594c1b1868788/parked-wake-map.md`
- `.mj/agents/d9fd2fa4eecf962f77c8fc11b2b61120/safe-to-move-map.md`

Oracle ExecPlan reviews in `.mj/agents/` of this clone:

- Oracle 1 (`fable`, xhigh): `.mj/agents/768fe0ad6b36e05a6afd99cfa724e9ca/`
- Oracle 2 (`gpt-6.3-astra`, xhigh): `.mj/agents/f18cfb4606228b93649bde18ae7362b6/`
- Oracle 3 (`gpt-6.2-astra`, xhigh): `.mj/agents/1a691617aa13c9503c89008b28a61517/`

## Interfaces and Dependencies

New or modified cross-package signatures:

In `go/internal/core/subagent.go`:

    func (k SubagentKind) RecoversQuota() bool

In `go/internal/core/activity.go`:

    const (
        MovePurposeManual MovePurpose = iota
        MovePurposeQuotaRetry
        MovePurposeChildQuotaRetry
    )

    // Added to IdleContext:
    // ToleratesHarnessBackground bool
    func (c IdleContext) ToleratingHarnessBackground() IdleContext
    func SafeToMove(facts *ActivityFacts, harness HarnessKind, purpose MovePurpose) bool

In `go/internal/core/relay_snapshot.go`:

    func (s *RelayOperationalState) SafeToMove(harness HarnessKind, purpose MovePurpose) bool

In `go/internal/controller/controller_move_session_decide.go`:

    func QuotaMovePurpose(isSubagent bool) core.MovePurpose

In `go/internal/store/database_sessions.go`:

    func RecordGuardedParkedOracleCloseIntentWithCommit(childSessionID, parentSessionID, expectedProfile string, commit func() error) (core.SessionRecord, bool, error)

In `go/internal/daemon/daemon_close.go`:

    func (r *RuntimeState) CloseParkedOracleForReplacement(ctx context.Context, childSessionID, parentSessionID, requestID, expectedProfile string) (bool, error)

---

### Revision History

- **2026-12-14 (Post-Oracle Review Revision):** Revised all three milestones after 3-of-3 oracle reviews (`fable`, `gpt-6.3-astra`, `gpt-6.2-astra`) identified confirmed bugs in the initial draft: (1) scoped `SafeToMove` background-work tolerance strictly to managed children (`MovePurposeChildQuotaRetry` via one `IdleContext.ToleratesHarnessBackground` flag) because in-place bridge reload kills hosted agent terminals via `terminals.Shutdown`, kept `ActiveUserShells` and foreign `CheckpointBarrier` blocking, added `HarnessPreparationFailed()` / `Steering.HoldsQueue()` / `Execution == Closed` guards, and updated `controller_lifecycle.go:357` alongside `controller_checkpoint_barrier.go`; (2) dropped pre-wake Move inside `UnparkSubagent` (avoiding handoff-drain, sealed-Move residue, concurrent wake race, interrupted nil-error, and Windows SSH bugs) because Milestones 1 and 2 already auto-move woken children after one fast 429; (3) dropped the default-model effort filter in `eligibleDestinations`; (4) added `oraclePoolLossWith` quota-retry handback ancestry correlation for reused Round 2+ pooled oracles; (5) fixed oracle fallback notice coverage across all exit paths; and (6) hardened ask-time dead-parked oracle replacement to require positive exhaustion evidence, fix the pooled `context_lost` false positive on selection failure, and use a guarded parked-only permanent close (`CloseSubagentRequest` pattern) that handles `PreparedSpawn` replay and concurrent wake races.
