# Expired-login automatic failover and bulk profile Move (#1899)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is stored at `.agents/plans/expired-login-failover-and-bulk-move.md` and must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When a subscription profile's login expires (for example, a Claude or Codex account whose refresh token is revoked or requires re-authentication), every active session using that profile stops at its next prompt with "Authentication required" (`auth_required`). Today, two operational gaps remain after `#1899` Slice 1 (`afbbce8481`, which fixed Move session-ID prefixes and parked `--dry-run` checks):

1. There is no bulk command to migrate sessions off a broken or retiring profile, forcing an operator to script one `mj move` per session while manually filtering out unsafe sessions.
2. An expired login does not automatically fail sessions over to another healthy profile the way exhausted quota does, and no profile-level summary states clearly how many sessions are currently blocked on an expired profile.

After this work is complete:

- An operator can run `mj move --from-profile <old> --to-profile <new>` (with `--dry-run`, `--yes`, and `--json`) to preview and move every safely movable session on `<old>` to `<new>` in one command, skipping unsafe sessions with explicit reasons and reporting per-session outcomes cleanly.
- When a session's turn fails with an authentication error and the daemon confirms that the profile's login cannot be refreshed (after giving daemon-owned grant renewal and credential delivery first chance to recover it), Mjolnir automatically moves the session in place to another healthy eligible profile using the same candidate selection and reservation path as automatic quota recovery. When no healthy fallback exists, the daemon surfaces a profile-level expired-login status showing the blocked session count and login action across `mj quota`, `mj status`, TUI, and Web.

## Progress

- [x] (2026-12-29) Landed Slice 1 (`afbbce8481`) addressing Problems 3 and 4 of `#1899` (Move session-ID prefix resolution and parked in-place `--dry-run` fidelity).
- [x] (2026-12-30 15:46Z) Owner selected option `auto_failover_and_bulk_move` on decision card `dec_99fefc2ae3b33ffab68b8aba1294acbe`: treat confirmed expired logins like exhausted quota for automatic failover AND add bulk profile Move.
- [x] (2026-12-30 15:48Z) Completed read-only reconnaissance across `mj move` CLI/API, automatic quota recovery, credential-refresh/delivery state machines, and `QuotaReportPublication`.
- [x] (2026-12-30 15:50Z) Authored this ExecPlan (`.agents/plans/expired-login-failover-and-bulk-move.md`) splitting the remaining work into two independently pushable slices.
- [x] (2026-12-30 20:20Z) Milestone 1 (Slice 1): Bulk profile Move (`mj move --from-profile <old> --to-profile <new>`) landed on `origin/master` in `0dd86c2db3` (final fix `cc3162beaf`).
- [x] (2026-12-31 13:42Z) Milestone 2a (Slice 2a): Confirmed expired-login automatic failover for Claude (`MoveLoginRecovery`, breaking schema revision `255`, relay protocol `137`) landed on `origin/master` in `a548b1e57b` (`1b317865eb`..`4724984363`, schema/upstream merge `cd32695172`).
- [x] (2026-12-31 18:51Z) Milestone 2b (Slice 2b): Profile-level expired-login & unique blocked-session count visibility landed on `origin/master` in `3fe85ee2bd` (`7410edc655`, `a65eceb888`, `844e243885`).
- [x] (2026-12-31 20:19Z) Milestone 2c-1 (Slice 2c-1): Unified Codex ChatGPT token-hash login identity under relay protocol `138` (`RelayCodexTokenIdentityProtocol`), copy-keyed install rejections, and reconciled-copy settlement landed on `origin/master` in `ac97d51aa1` (`55431b7a3f`, `f3220ea637`, `fa7fa4491e`).
- [x] (2027-01-01 07:39Z) Milestone 2c-2 (Slice 2c-2): Widened worker `RetryIntentOf` and expired-login automatic failover to Codex (`CopiesOmitRefreshToken`), added Codex `GrantCauseExpired`, generalized `CheckRecoveryLogin`/`StoredRecoveryAccessToken`, added bounded lock-free Codex `login-observe` startup step and `RelayCodexLoginRetryProtocol` (`139`), and closed `#1899` on `origin/master` in `3555b9337a` (`f9813930bf`..`3555b9337a`).

## Surprises & Discoveries

- Observation: Bulk profile Move requires no new daemon batch lock or batch transaction.
  Evidence: `go/internal/cli/api_client.go:639` (`sessionsInWorkspace(ctx, nil, true)` calling `GET /sessions?all=true`), `client/http_projects.go:94` (`PrepareMoveSession`), and `client/http_terminal_operations.go:464` (`MoveSession`) already enforce per-session admission, re-preparation fingerprint validation, and newly appearing sub-agent checks (`go/internal/controller/controller_move_session_prepare.go:650-745,805`). Orchestrating bulk Move in the CLI over those endpoints avoids holding daemon-wide locks across interactive confirmation while preserving every existing Move safety invariant.
- Observation: A plain authentication failure cannot blindly invoke `startQuotaMove`.
  Evidence: Both `go/internal/core/state_move_machine.go:1090` and `go/internal/core/relay_dispatch_machine.go:1750` guard automatic Move continuation on worker-authorized recovery (`RecoverQuota`). In addition, `daemon/daemon_delegation_policy.go:789-882` drives grant renewal independently of `RejectedLogins.Conclude` (`:1015`), and `accounts/quota.go:358` (`ObserveGrant`) currently marks `LoginError` for any `GrantCheckFailed` after a rejection—even transient failures. Failing over on a transient check failure or before a pending grant renewal delivers its fresh token would unnecessarily move sessions onto another account.
- Observation: `eligibleDestinations` in `daemon_continuation_quota.go:1136-1279` (`prepareQuotaMovePlan`) selects alternate enabled profiles by native continuity, same harness/model, model health, verification holds, and `LoadBalancingMayConsumeCredits` (with `accounts/profile_scheduler.go:293` excluding exhausted/unauthorized overage), without a separate named pool field.
  Evidence: `go/internal/daemon/daemon_continuation_quota.go:1136-1279` and `go/internal/daemon/server_runtime_api.go:1211-1238`. Reusing `prepareQuotaMovePlan` keeps expired-login failover 100% consistent with quota failover's eligibility and load-balancing rules.
- Observation: Two-stage Ctrl-C (waiting for an in-flight Move under `context.WithoutCancel` while stopping future dispatches under a second `batch` context) creates a check-then-send gap in `HttpDaemonClient.send`.
  Evidence: During Slice 1 review rounds 4–5, splitting send-authority from wait-authority across one HTTP request left gaps before dispatch and around handoff replay. Using a single `signal.NotifyContext` for the entire batch (matching single-session `mj move`'s context ownership, without calling session-keyed `CancelLifecycle`) eliminates the race structurally and leaves `go/internal/client/` untouched.
- Observation: `MovePreparation` echoes normalized selection fields (mounts, cleared sizes, destination defaults) when `DroppedSettings` is non-empty, and resuming an unfinished in-place Move to the exact same destination profile (`--to-profile`) is already protected by the same admission guards.
  Evidence: Checking `p.DroppedSettings` before choice checks distinguishes genuine dropped settings from interactive overrides, and resuming a plain unfinished same-profile Move completes cleanly while still refusing active turns, queued prompts, or extra choices. Three pre-existing limitations shared with single-session Move were kept unchanged: `ApiBackend.PrepareMove` local error wrapping, model/effort compatibility validation running at Move admission rather than preview, and `HttpDaemonClient.send` returning a transport error when successor discovery fails after a 503 handoff refusal (safely reported as `ambiguous` with non-zero exit).
- Observation: The worker's existing authentication retry (`core/credentials_delivery_machine.go:341` `RetryIntentOf` + `RetryOwner`) already survives an in-place profile Move and submits exactly once on the new login (and zero times if the login still matches the rejected token), so expired-login failover does not need `RecoverQuota` — instead it needs a new `MoveLoginRecovery` Move purpose (schema `255`) whose idle check permits an owed auth retry while blocking unrelated active work, plus a relay protocol `137` worker-side serialized reload binding check (`OwedBy` checking `HeldLoginFingerprint`).
  Evidence: Verified by `TestAuthenticationRetryContinuesTurnAfterInPlaceProfileMove` in `go/internal/worker/relay_authentication_move_unix_test.go` and implemented across `go/internal/daemon/daemon_continuation_login.go`, `go/internal/core/relay_protocol.go`, `go/internal/worker/relay_requests.go`, and `go/internal/controller/controller_move_session.go`.
- Observation: Slice 2a established four explicit scoped limits and follow-ups for subsequent work:
  1. **Pre-acceptance Move cancellation across daemon restarts:** cancelling an automatic expired-login Move while it waits for the session permit settles the in-memory entry (`daemon_continuation_login.go:961-965`), whereas accepted Move cancellations remain durable; a daemon restart before acceptance could retry the same turn. The same pre-existing pattern exists on the quota path (`daemon_continuation_quota.go:963-1000`). A future structural fix can either persist a cancelled-turn marker or send a relay request to drop the owed retry.
  2. **Codex `RetryIntentOf` and failover:** `core.RetryIntentOf` currently checks `facts.Claude` (and Slice 2a's destination expiry check uses `CheckClaudeRecoveryLogin`); widening `RetryIntentOf` and failover to Codex (`CopiesOmitRefreshToken`) is queued in Milestone 2c alongside `tests/e2e/codex_stripped_credentials.py` coverage.
  3. **Client-facing profile blocked-session count:** Slice 2a tracks blocked sessions inside `daemon_continuation_login.go` and exposes `TerminallyRefused` in `accounts.QuotaReportPublication`, while projecting the blocked-session count and re-login action onto `wiretypes.ProfileQuota`, `mj quota`, `mj status`, `mj doctor`, TUI, and Web is scoped to Milestone 2b.
  4. **Other accepted boundaries:** quota-polling cadence on `TerminallyRefused` stays unchanged; workers on relay protocol `<= 136` keep the existing upgrade boundary until upgraded (verified `AuthenticationRetryIntent` only gates `adjusted.Suspend`, not idle upgrades); and a source `mj login` racing past the worker hold follows dispatch-fence ordering.
- Observation: Slice 2b unified failed-quota display precedence across CLI, TUI, wiretypes, and Web under a single sealed sumtype `wiretypes.QuotaProblem` (`ProfileQuota.Problem(now)`), eliminating four scattered precedence ladders and deleting `RefusedCheckWithoutReading` and unused `RateLimitLabel`.
  Evidence: Pre-existing display behaviors intentionally left outside Slice 2b's scope (not new regressions): refused-check countdown vs plain `login required`, `refreshing` overriding labels during an active probe, `Extra == "n/a"` preceding errors, English `quota.summary` for non-expired-login errors in Web, and TUI quota-pane shortcut actions (users already have Settings -> Profiles -> Sign in and the expired-login notice command).
- Observation: Slice 2c-1 unified Codex ChatGPT login identity to `LoginFingerprintAccessToken` (via `core.LoginIdentity`, respecting `auth_mode: "apikey"` through shared `CodexLoginFromFile` / `codexChatGPTAccessToken`) under relay protocol `138` (`RelayCodexTokenIdentityProtocol`), keyed install rejections by requested copy hash (`LoginCopyFingerprint`) while keeping rejection evidence separate from token acknowledgment, and settled failed deliveries against `SessionSync.reconciledLogin`.
  Evidence: Three pre-existing credential-sync items noted during Round 2 oracle review were intentionally left outside Slice 2c-1: `beginDelivery` reading the profile before taking the registry lock (`sessionruntime/worker_client_credential_sync.go:2913-2915`), `runWork` refreshing after adopting a retired login without registering (`:3137`), and `ConcludeDelivery`'s same-identity guard in `loginInstallMismatch`.
- Observation: Slice 2c-2 widened `RetryIntentOf` and model tests (`ldRetryScenarios` + mutants) to `CopiesOmitRefreshToken()`, removed `holdFacts.claude`/`loginFailure.claude` in favor of one type-driven replacement-login rule in `holdVerdict` and `syncConclusion`, aligned `recoverAuthentication` with `relay.go:1776` on `heldFingerprint()`, added a bounded lock-free revision-guarded `login-observe` preparation step for Codex (keeping other non-Claude harnesses on background observation and keeping `Attach`/`Hello`/`CredentialState`/`Close` responsive), added `CredentialState` `wakeDispatch`, added Codex `GrantCauseExpired`, generalized `CheckRecoveryLogin`/`StoredRecoveryAccessToken`, and gated Codex login-recovery Moves at `RelayCodexLoginRetryProtocol` (`139`).
  Evidence: Four scoped follow-ups were documented rather than expanding Slice 2c-2:
  1. **Single owner for initial login observation across Claude and Codex:** Claude's coordinator reader (`worker/worker_runtime_unix_dispatch.go:574-606`) still dispatches without waiting for its initial read, and unifying Claude and Codex under one startup observation owner (carefully addressing `ClaudeOauthLoginPath` under environment auth) could also allow a newer `observedRevision` to complete a stalled `login-observe` step early (the Round 5 overridden edge).
  2. **Derive top-level login notices from `FailureVerdict`:** `LeveledNotice` (`daemon/pollers_credential_sync.go:240`) currently reads `Conclude`'s conclusion-only verdict rather than `FailureVerdict`, which leaves two edge cases outside this slice: pre-139 Codex workers before automatic idle worker replacement (Round 2 overridden edge) and pushed Codex renewals concluding `Delivered{renewed: false}` (`core/credentials.go:2770`).
  3. **Unusable Codex file identity:** evaluate whether `core.LoginIdentity` should return `nil` for an unusable Codex file (such as `auth_mode: "apikey"` with an empty `OPENAI_API_KEY`; Round 4 overridden edge, bounded by `ValidateCredentialPayload` and the standing rule against defending against manual interference).
  4. **Mid-exchange Codex refusal window:** a wrong `Refused` remains theoretically possible during a daemon Codex renewal exchange (pre-existing on master; Option B's unbounded `.mj-auth.lock` read was declined; readers revalidate and failover also requires terminal grant evidence and worker intent). Start-of-turn token capture in `acp_session.go:2061` is intentionally retained and commented for both Claude and Codex.

## Decision Log

- Decision: Implement both automatic expired-login failover (like exhausted quota) and bulk profile Move (`mj move --from-profile <old> --to-profile <new>`).
  Rationale: Owner selected option `auto_failover_and_bulk_move` on decision card `dec_99fefc2ae3b33ffab68b8aba1294acbe`.
  Date/Author: 2026-12-30 / owner (jbellis) via decision card.
- Decision: Ship Milestone 1 (CLI bulk profile Move) independently before Milestone 2 (daemon expired-login auto-failover and profile-level visibility).
  Rationale: Bulk Move is strictly bounded to CLI orchestration over already-hardened single-Move APIs with zero state-machine or daemon-protocol changes, delivering immediate value cleanly before touching the credential-refresh and quota-recovery state machines.
  Date/Author: 2026-12-30 / orchestrator.
- Decision: Bulk Move only executes non-destructive in-place moves (skipping source recovery, cross-harness, dropped settings, extra interactive choices beyond a profile change, `StopsSubagents`, active interruptions, queued work needing disposition, and stopped/lost sessions requiring Resume), allows resuming an unfinished plain same-profile Move to `<new>` under the same admission guards, uses a single Ctrl-C cancellation context without sending session-keyed `CancelLifecycle`, and never replays ambiguous deliveries automatically.
  Rationale: Bulk automation must never silently interrupt active turns, kill sub-agents, or drop queued prompts; resuming an unfinished plain Move to `<new>` safely finishes the operator's requested migration under the same admission guards, and single-context cancellation avoids check-then-send races while reporting any in-flight Move as `ambiguous` (leaving the daemon to finish it cleanly or letting the operator run `mj move --cancel --session <id>`).
  Date/Author: 2026-12-30 / orchestrator.
- Decision: Expired-login auto-failover must require terminal confirmation that the profile's current login cannot be refreshed (joining daemon grant-renewal outcome with `RejectedLogins.FailureVerdict`) and must use `accounts.QuotaReportPublication` as the single profile-level owner for expired-login state and blocked-session count.
  Rationale: Prevents premature cross-account failover during transient network glitches or while a daemon refresh is already delivering a fresh token, and maintains one owner per fact across quota, status, doctor, TUI, and Web.
  Date/Author: 2026-12-30 / orchestrator.

## Outcomes & Retrospective

- **Milestone 1 (Slice 1 — Bulk profile Move):** Landed on `origin/master` in `0dd86c2db3` (final fix `cc3162beaf`; prior `#1899` prefix/dry-run slice landed in `afbbce8481`). Delivered `mj move --from-profile <old> --to-profile <new> [--dry-run] [--yes] [--json]` with deterministic per-session preview, interactive/non-TTY confirmation, typed precondition refusals in controller Move preparation, single-context Ctrl-C cancellation, full localization across all four Go catalogs, and 6,498 passing tests across `cli`, `controller`, `daemon`, and `l10n` with zero changes to `go/internal/client/`.
- **Milestone 2a (Slice 2a — Confirmed expired-login automatic failover for Claude):** Landed on `origin/master` in `a548b1e57b` (`1b317865eb`..`4724984363`, schema/upstream merge `cd32695172`). Delivered `MoveLoginRecovery` (breaking schema revision `255` above `#2908`'s `254`), relay protocol `137` worker-side serialized reload binding (`OwedBy` + `HeldLoginFingerprint`), consolidated `core.CredentialExpiry` + `CheckClaudeRecoveryLogin` validation at preparation and staging, `ClaudeFoundExpired` terminal outcome, typed unreadable-login / discovery-failure outcomes, comparable `loginDecisionInput` + sealed wait sumtype, and pre-acceptance `ErrOperationCancelled` handling. Validated with clean review on `cd32695172`, 9/9 full non-race Go suites (`accounts`, `controller`, `core`, `daemon`, `l10n`, `sessionruntime`, `store`, `worker`, `workerlaunch`), 27/27 cross-OS `test -c`, `l10ncheck`, `golangci-lint`, and focused `-race` tests.
- **Milestone 2b (Slice 2b — Profile-level expired-login visibility):** Landed on `origin/master` in `3fe85ee2bd` (`7410edc655`, `a65eceb888`, `844e243885`). Delivered `QuotaReportPublication.ExpiredLoginBlockedSessions()`, `ProfileQuota.BlockedSessions` (`omitzero`, no protocol bump), immediate quota publish on `LoginBlocked` count change, sealed `wiretypes.QuotaProblem` / `ProfileQuota.Problem(now)` as the single display precedence owner across `errorText`, CLI `mj quota`, TUI `providerPools`/minimized row, and daemon `ViewerQuota`, per-request localized `ProfileLoginErrors`, and a localized Web expired-login panel with direct `Sign in in Settings` navigation plus secondary terminal command. Validated with clean Round 3 review, all 7 full non-race Go suites (`accounts`, `cli`, `daemon`, `l10n`, `server`, `tui`, `wiretypes`; 6,716 passed, 0 failed), 21/21 cross-OS `test -c`, `l10ncheck`, `golangci-lint`, repo-wide `sumcheck`, and 893/893 Web tests + deterministic dist build.
- **Milestone 2c-1 (Slice 2c-1 — Unified Codex ChatGPT login identity under relay protocol 138):** Landed on `origin/master` in `ac97d51aa1` (`55431b7a3f`, `f3220ea637`, `fa7fa4491e`). Validated with clean Round 3 review, all 6 full non-race Go suites (`accounts`, `core`, `daemon`, `sessionruntime`, `worker`, `workerlaunch`; 0 failures), 18/18 cross-OS `test -c`, `l10ncheck`, `golangci-lint`, and repo-wide `sumcheck`.
- **Milestone 2c-2 (Slice 2c-2 — Codex `RetryIntentOf` & expired-login automatic failover):** Landed on `origin/master` in `3555b9337a` (`f9813930bf`, `bcc5f74a20`, `8343c4c2be`, `6b5eb81c9e`, `3555b9337a`), closing `#1899` (`f9813930bf` ends `Fixes #1899`). Validated with all 7 full non-race Go suites (`accounts` 436, `controller` 2,767, `core` 3,116, `daemon` 2,650, `sessionruntime` 713, `worker` 2,850, `workerlaunch` 21; 12,553 passed, 0 failed), 21/21 cross-OS `test -c`, `l10ncheck`, `golangci-lint`, and repo-wide `sumcheck`. All `#1899` milestones are complete.

## Context and Orientation

Key files for Milestone 1 (bulk profile Move):

- `go/internal/cli/main.go`: `moveArgs` (`:353-420`) parses `mj move` flags; `:1632-1655` and `:1851-1879` build `MoveSelection`, prepare via `POST /api/v1/moves/prepare`, confirm interactively (or with `--yes`), and execute via `POST /api/v1/sessions/{id}/lifecycle/move`.
- `go/internal/cli/api_client.go`: `sessionsInWorkspace(ctx, nil, true)` (`:639`) lists all sessions including sub-agents (`GET /sessions?all=true`); omitting `all=true` omits child sessions (`go/internal/server/server_api_sessions.go:151-184`).
- `go/internal/core/state_session_move.go`: `MovePreparation` fields (`:519-562`) describing `InPlace`, `SourceProfileID`, destination profile, `StopsSubagents`, `Active`, `QueuedCommands`, dropped settings, and recovery/retry flags.
- `go/internal/controller/controller_move_session_prepare.go`: `PrepareMoveSessionControlled` (`:58`) and re-preparation safety checks (`:650-745,805`) verifying unchanged fingerprint, queue, and children before execution.
- `go/internal/daemon/daemon_session_move.go`: `prepareMoveSessionFor` (`:272,400`) and lifecycle admission (`:596,708,749`).

Key files for Milestone 2 (expired-login automatic failover + profile visibility):

- `go/internal/worker/acp_drive.go` (`:2019-2029`), `worker/acp_session.go` (`:2930`), `worker/relay_verdict.go` (`:177-199`): preserves `auth_required` and failed login fingerprint on turn outcomes and publishes current assessments.
- `go/internal/core/credentials.go` (`:2713` `FailureVerdict`), `core/credentials_refresh_machine.go` (`:376` `RefreshDecisionOf`), `core/credentials_delivery_machine.go` (`:461-506`), `core/state_move_machine.go` (`:1090`), `core/relay_dispatch_machine.go` (`:1750`): credential refresh/delivery state machines and worker-authorized automatic Move invariants.
- `go/internal/accounts/quota.go` (`:343-426,725,741`), `accounts/codex_grant.go` (`:38,64`), `accounts/profile_scheduler.go` (`:293`): `QuotaReportPublication`, grant-check outcomes, and profile load-balancing eligibility.
- `go/internal/daemon/daemon_delegation_policy.go` (`:789-882,1015,1037`), `daemon/pollers_quota.go` (`:618-662`), `daemon/pollers_credential_sync.go` (`:245`), `daemon/daemon_continuation.go` (`:184-196,310-344,445-456,524-527`), `daemon/daemon_continuation_quota.go` (`:361-466,602-660,1136-1279`), `daemon/server_runtime_api.go` (`:1190-1238,2393,6190`): daemon credential sync, grant observation, quota failover planning, account holds, and `ProfileLoginErrors`.
- `go/internal/wiretypes/runtime_feed.go` (`:392`), `wiretypes/quota.go` (`:637-718`), `go/internal/cli/api_commands.go` (`:2655,3049,4897`), `go/internal/tui/render_quota_pools.go` (`:780`), `go/internal/daemon/server_runtime_snapshot.go` (`:459`), `web/src/features/quota/QuotaView.tsx` (`:174`): surfaces displaying profile quota and login errors.

## Plan of Work

### Milestone 1 (Slice 1): Bulk profile Move (`mj move --from-profile <old> --to-profile <new>`)

Goal: An operator can migrate all safely movable sessions from one profile to another in a single CLI command, with `--dry-run`, interactive confirmation / `--yes`, structured `--json` output, and clean per-session skip/failure reporting.

1. Extend `moveArgs` in `go/internal/cli/main.go` with `--from-profile <id>` and `--to-profile <id>`. Enforce clean flag validation:
   - `--from-profile` and `--to-profile` must be supplied together and are mutually exclusive with `--session`, `--profile`, `--target`, `--workspace`, `--workspace-id`, `--size`, `--mount`, `--queue`, `--interrupt`, `--discard-untracked`, and other single-session flags that do not apply to safe in-place bulk profile migration.
   - Reject identical `--from-profile` and `--to-profile` IDs with a clear error.
   - Keep `--dry-run`, `--yes`, `--json`, and `--instance` working cleanly in bulk mode.
2. Snapshot candidate sessions once via `sessionsInWorkspace(ctx, nil, true)` (`GET /sessions?all=true`) so both top-level and independently eligible child sessions are inspected. Filter sessions whose current `ProfileID == oldProfile` (ordered deterministically by session ID), and record clear skip reasons for sessions that cannot be moved safely (for example, stopped/lost/archived/error sessions that need Resume or Destroy, or borrowed sub-agents that share a parent environment and cannot switch profile independently).
3. For each candidate session, call `POST /api/v1/moves/prepare` with only `SessionID` and `ProfileID: newProfile`. Inspect the returned `MovePreparation` and classify it as **planned** (safe) ONLY when all of the following hold:
   - Prepared `SourceProfileID == oldProfile` and resolved destination profile equals `newProfile`.
   - Native in-place move (`InPlace == true`, not requiring source recovery, not cross-harness); an unfinished plain Move already targeting `<new>` is allowed to complete under the same admission guards without extra choices.
   - No destructive or interactive choices required: `StopsSubagents == false`, no active turn interruption required (`!Active`), no queued commands needing disposition, no dropped profile settings or other confirmation-gated loss.
   - Otherwise classify the session as **skipped** with a concrete, human-readable reason (including refusal text when `prepare` itself refused, e.g., stopped container or unborrowable owner caught by Slice 1's parked preflight).
4. Preview & confirmation:
   - Under `--dry-run`, print the preview (or single JSON report) and exit 0 without executing any Move.
   - Without `--dry-run`, if zero sessions are planned, print the summary (showing skipped sessions and reasons) and exit 0.
   - Otherwise, print the preview summary (planned vs skipped counts and rows). If `--yes` is not set, prompt once interactively to confirm moving only the planned safe set (refusing cleanly in non-interactive stdin without `--yes`).
5. Execution:
   - Execute each planned preparation via `POST /api/v1/sessions/{id}/lifecycle/move` (leaving destructive acknowledgment flags `false` so controller re-preparation still refuses if the session became active, gained queued prompts, changed profile, or spawned sub-agents since preview!).
   - Continue through the remaining sessions if one session refuses or fails; classify each executed row distinctly as `moved`, `skipped` (if pre-acceptance re-check refused because state changed), `failed`, or `ambiguous` (when transport drops after submission—never blindly replaying an unacknowledged Move!).
   - Stop dispatching new sessions immediately if the command context is cancelled (Ctrl-C), reporting remaining unstarted rows as cancelled/not started.
   - Emit either a crisp human table + summary totals (`planned`, `moved`, `skipped`, `failed`) or one structured `--json` object containing `from_profile`, `to_profile`, `dry_run`, ordered `sessions` rows (`session_id`, `title`, `status`, `reason`, `operation_id`), and `totals`. Exit non-zero if any executed session failed or ended ambiguous.

Proof of Milestone 1: CLI integration tests against a real test daemon (`go/internal/cli` + `go/internal/daemon` HTTP test fixtures) prove: (a) flag validation rejects mixed single/bulk flags and identical profiles; (b) `--dry-run` and `--json` accurately classify idle running, safe parked, stopped, active/queued, sub-agent-holding, and refused sessions without mutating any session; (c) live bulk execution moves all safe sessions (including safe parked sessions) while skipping unsafe ones and surviving a mid-batch refusal caused by a session changing state between preview and execution; (d) non-interactive execution without `--yes` refuses cleanly.

### Milestone 2 (Slice 2): Confirmed expired-login automatic failover and profile-level visibility

Goal: When a profile's login truly expires (confirmed unrenewable after daemon credential refresh settles), affected sessions automatically fail over to another healthy eligible profile using the quota-recovery owner, and every surface shows a profile-level expired-login status with the blocked session count when sessions are waiting on an expired profile.

1. **Terminal expiry vs transient refresh error (`go/internal/accounts/`, `go/internal/daemon/`):**
   - Separate confirmed terminal login expiry (explicit permanent grant refusal such as revoked/invalid refresh token in `accounts/quota.go:725,741` and `accounts/codex_grant.go:38,64`, or confirmed unrenewable current login) from transient check failures in `accounts.QuotaReportPublication`. Never infer expiry from free-form text, missing identity, or stale cached quota.
   - Join daemon grant-renewal outcomes (`daemon_delegation_policy.go:789-882`) with `RejectedLogins.FailureVerdict` (`core/credentials.go:2713`) keyed by `(profileID, rejectedTokenFingerprint, failedTurnOrdinal)`:
     - `Deciding`, `Renewed`, `RetryOwed`, and `Unrefused` NEVER authorize failover; a renewed grant must be delivered to the worker first.
     - Only once both renewal and sync conclude that the current login is terminally unusable (and no newer login has landed in the meantime) does the turn become eligible for automatic expired-login failover.
   - Wake pending evaluation on grant/delivery completion and invalidate immediately on login change, newer turn, Move, or user cancellation. Reconcile from current worker observations after daemon restart.
2. **Reuse the automatic Move owner (`go/internal/core/`, `go/internal/daemon/`):**
   - Factor shared automatic Move candidate planning out of quota-timing-specific helpers in `daemon/daemon_continuation_quota.go` (`prepareQuotaMovePlan`) so both quota exhaustion and confirmed expired-login recovery use ONE candidate planner (`SessionProfileCandidates`, native continuity, same harness/model, `LoadBalancingMayConsumeCredits`, `DrawAndReserveForSession`, and placement/reviewer/effort preservation).
   - Extend worker-authorized recovery in `core/state_move_machine.go:1090` and `core/relay_dispatch_machine.go:1750` (and matching formal model tests!) cleanly for confirmed auth-failure recovery while keeping worker authorization, source fingerprint, cancellation, and goal semantics intact.
   - Exclude confirmed expired/refused profiles across candidate selection (shared refusal predicate between `addCandidate` and `accountHolds` at `daemon/server_runtime_api.go:1190-1238`, even when cached quota still looks non-zero!) so failover never ping-pongs `A → B → A`.
   - When no healthy eligible destination profile exists, record one actionable blocked state without scheduling a pointless quota reset timer, and reconsider automatically if the user logs back into the profile or another eligible profile becomes healthy.
3. **Single owner for profile-level expired-login visibility:**
   - Extend `accounts.QuotaReportPublication` with the confirmed expired-login state, login action guidance (`core.MjCommand("login --profile " + profileID)`), and count of unique sessions currently blocked on that profile's expired login (recomputed from session state on changes and cleared upon Move, recovery, re-login, or supersession).
   - Emit a single transition notice via `daemon_delegation_policy.go:866` when a profile transitions into confirmed expired login with blocked sessions.
   - Render the confirmed expired-login status, blocked session count, and re-login hint clearly across `mj quota` (`cli/api_commands.go:4897`), `mj status` (`cli/api_commands.go:2655,3049`), `mj doctor` (`ProfileLoginErrors`), TUI quota pools (`tui/render_quota_pools.go:780`), and Web QuotaView (`web/src/features/quota/QuotaView.tsx:174`), ensuring compact labels (`wiretypes/quota.go:637-718`) do not strip the blocked-session count or action. Update Go and Web l10n catalogs and rebuild `web` dist if Web strings/UI change.

Proof of Milestone 2: Tests across `go/internal/core`, `go/internal/accounts`, `go/internal/daemon`, `go/internal/cli`, `go/internal/tui`, and `web` prove: (a) concurrent daemon token renewal delivers the fresh token and does NOT trigger cross-account failover; (b) transient grant-check error does NOT trigger failover; (c) confirmed terminal expired login automatically moves the session to a healthy eligible profile and continues the turn, excluding expired profiles from candidate selection; (d) when all eligible destinations are held/expired, the session settles cleanly without a retry loop and `QuotaReportPublication` + `mj quota` + `mj status` + TUI + Web display the expired profile and exact unique blocked session count; (e) re-authenticating or moving clears the blocked count and state, and state survives daemon restart and respects user cancellation.

## Concrete Steps

All commands run from the repository root using a clean UTC environment (`env -u BASH_ENV -u GIT_CONFIG_COUNT -u GIT_CONFIG_PARAMETERS GIT_CONFIG_GLOBAL=/dev/null TZ=UTC`, stripping `harness-git-*` from `PATH`):

    # Static & compile checks
    gofmt -l go/internal/...
    go/scripts/go-dev build ./...
    go/scripts/go-dev vet ./...
    (cd go/scripts/l10ncheck && go run . ../..)

    # Cross-OS compilation checks for touched packages
    GOOS=linux GOARCH=amd64 go/scripts/go-dev test -c -o /dev/null ./internal/cli
    GOOS=darwin GOARCH=amd64 go/scripts/go-dev test -c -o /dev/null ./internal/cli
    GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c -o /dev/null ./internal/cli

    # Focused plain and -race tests (CGO_ENABLED=1 for -race)
    go/scripts/go-dev test -count=1 -v -run '<filter>' ./internal/cli ./internal/daemon

    # Web checks (Milestone 2, if web/ is touched)
    (cd web && npm test && npm run build)

## Validation and Acceptance

Acceptance is met when both milestones pass before-push review, full non-race package suites for every touched package, cross-OS compilation checks, check-only `l10ncheck`, and web tests/build (when Web changes):

1. `mj move --from-profile old --to-profile new --dry-run` lists planned safe moves and skipped unsafe sessions with reasons, and live execution migrates all safe sessions while continuing past per-session refusals without interrupting active turns or sub-agents.
2. A confirmed terminal login expiry automatically fails sessions over to another healthy eligible profile once daemon credential refresh settles, never racing with an in-flight token renewal, and accurately reports profile-level expired status and blocked session count when no fallback is available.

## Idempotence and Recovery

- Milestone 1 bulk Move is safe to re-run: sessions already moved to `<new>` no longer match `--from-profile <old>`, and each remaining session is freshly prepared and verified by controller fingerprint checks before execution. Ambiguous transport outcomes are never auto-replayed.
- Milestone 2 failover persists worker-authorized Move/recovery state durably and reconciles from current worker observations across daemon restarts without duplicating moves or looping across expired profiles.

## Artifacts and Notes

- Reconnaissance report: `.mj/agents/abd0ad811ced66cca56934da52893840/recon.md` (local session report directory).
- Prior Slice 1 of `#1899`: commit `afbbce8481` (Move prefix resolution and parked `--dry-run` fidelity).

## Interfaces and Dependencies

Milestone 1 CLI flags in `go/internal/cli/main.go`:

    mj move --from-profile <old-profile> --to-profile <new-profile> [--dry-run] [--yes] [--json]

Milestone 1 JSON report shape (emitted as one JSON object when `--json` is set in bulk mode):

    type bulkMoveReport struct {
        FromProfile string               `json:"from_profile"`
        ToProfile   string               `json:"to_profile"`
        DryRun      bool                 `json:"dry_run"`
        Sessions    []bulkMoveSessionRow `json:"sessions"`
        Totals      bulkMoveTotals       `json:"totals"`
    }

Milestone 2 reuses `accounts.QuotaReportPublication`, `core.RejectedLogins.FailureVerdict`, `daemon.prepareQuotaMovePlan`, `core/state_move_machine.go`, and `core/relay_dispatch_machine.go` as the single owners of profile health, login refusal verdicts, and automatic Move authorization.
