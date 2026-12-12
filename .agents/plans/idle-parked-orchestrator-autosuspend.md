# Automatic 24-hour suspend for idle parked orchestrators

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Standalone orchestrators are managed sub-agent sessions that own their own environment (for example a Podman or Docker container, SSH host workspace, or EC2 target) rather than borrowing their parent session's container. When an orchestrator finishes a turn, Mjolnir parks it: the worker process stops, but the container stays on disk so the parent can wake it quickly or inspect files. When long-running parent leads accumulate dozens of finished orchestrators over days without calling `close`, those parked containers can consume hundreds of gigabytes of storage.

After this change, Mjolnir's daemon automatically suspends any environment-owning sub-agent that has sat in the `parked` state for 24 hours, checkpointing its committed and tracked Git state and tearing down its container just like `mj suspend`. Auto-suspend never discards unignored untracked files: if Git preflight refuses (for example because of untracked files, a dirty submodule, or an in-progress rebase), the container stays parked untouched and Mjolnir sends one deduplicated mailbox message to the parent explaining why it could not suspend and advising the parent to call `close` manually if finished. Otherwise, auto-suspend is transparent to the parent: `list_agents` still shows the orchestrator as parked and finished (not omitted as closed), calling `send_message` transparently resumes the orchestrator from its checkpoint and delivers the message (just like waking a parked child), explicit `close` promotes it to a permanent close without re-checkpointing, and suspending/resuming the parent does not eagerly boot old auto-suspended orchestrators.

To see it working, run the focused Go test suites in `go/internal/core`, `go/internal/store`, `go/internal/controller`, and `go/internal/daemon` covering the state machine, store atomic guards, mailbox SQL/Go filters, race-hook falsifications (message/close/restart mid-auto-suspend), untracked-file parent notification, and parent suspend/resume with auto-suspended children.

## Progress

- [x] (2026-12-12 06:58Z) Completed read-only codebase mapping of orchestrator parking, suspend/close lifecycle, mailbox delivery, daemon sweepers, and parent notification mechanisms, plus oracle design review.
- [x] (2026-12-12 07:05Z) Authored ExecPlan `.agents/plans/idle-parked-orchestrator-autosuspend.md`.
- [x] (2026-12-12 07:13Z) Milestone 1: Implemented core types, predicates, child-life/status machines, mailbox rendering, and store persistence/outbox filters with focused tests.
- [x] (2026-12-12 07:30Z) Milestone 2: Implemented controller `parked_at` recording, atomic `BeginSubagentUnpark` clear in `database_worker_restart.go`, lifecycle admission isolation, `suspendInvocationIdleParked`, `closeOrchestrator` promoted status, and the daemon idle-parked sweeper with deduplicated parent notification and backoff.
- [x] (2026-12-12 07:52Z) Milestone 3: Implemented transparent parent wake/resume (`ChildParkSnapshot`, `UnparkSubagent`, guarded `resumeAutoSuspendedChild`, `deliverSubagentInput`, `deliverMailboxEventWithMachine`), `list_agents` transparency with pending-mail override, `fetch`/`read_remote` guidance, and race/recovery/mailbox/listing integration tests.
- [x] (2026-12-12 07:57Z) Milestone 4: Passed focused tests across `core`, `store`, `controller`, and `daemon`, `gofmt`, `go build ./...`, `GOOS=darwin go vet ./...`, `GOOS=windows go vet ./...`, `golangci-lint run ./...` (0 issues), and `sumcheck`; committed `94c25e391`.
- [x] (2026-12-12 08:35Z) Round 1 review & full-package validation: Full tests for `core`, `store`, `controller`, and `daemon` passed; fixed `l10ncheck` catalog entries and both Round 1 review findings (per-session concurrent auto-suspend goroutines so a hung target cannot block others, and 24h blocked recheck while deduplicating parent notices); committed `6953e6ebf`.
- [x] (2026-12-12 08:56Z) Round 2 review fixes: aligned mailbox wake slot admission parity with parked wakes (`daemon_resume.go`), unified `notificationChildren`/`reportParent`/`childWakeErrorObserved` with `ChildParkSnapshot` auto-suspend observations (`server_runtime_api.go`, `daemon_record_index.go`), and switched the transactional borrower check in `saveSuspensionIntent` to `core.SessionState.IsActive()` (`database_sessions.go`); committed `48e4ebcee`.
- [x] (2026-12-12 10:28Z) Round 3 check-in (`keep_transparent_fix_structurally`) & structural fixes: moved mailbox `DeliveryEffectUnpark` off `processPending` into a mailbox-scoped per-recipient background job (`mailboxWakeRunner` with completion-timed `core.BackoffDelay` cooldown, dedup, pruning, and shutdown join), made refusal notices transactional (`store.EnqueueIdleAutoSuspendBlockedNotice` reusing `verifyIdleParkedEpisodeWith`), finalized `close_kind`/`auto_suspended` before `updateLifecycleFields` pruning and aligned unanswered child-question preservation/forwarding/reconciliation with `core.CanReceiveChildWorkWithAutoSuspend`, and extended post-restart refusal rollback fallback in `daemon_close.go`; committed `7e2d511e4`.
- [x] (2026-12-12 10:44Z) Round 4 review fixes: applied the 30-minute `startDeadline` context to `CancelOrWaitIdleAutoSuspend` and `unparkChild` in `deliverSubagentInput` (`server_runtime_api_subagent_input.go`), and added one-shot `ready` pacing release on `mailboxWakeRunner` so completed wakes retry delivery immediately on the targeted pass (`daemon_mailbox_delivery.go`).

## Surprises & Discoveries

- Observation: `lifecycleKindSuspend` is not an `isTeardown()` kind (`go/internal/daemon/daemon.go:502`), so `daemon_lifecycle.go:758` does not pre-commit a suspend on a parked owner. However, `UnparkSubagent` uses `runLifecycle` (`lifecycleKindUnpark`), which has `LifecycleOriginAutomatic`, not `LifecycleOriginPerson` (`daemon_subagent_park.go:327`, `daemon_lifecycle.go:156-169`).
  Evidence: `core.MoveMachineAdmit` refuses contending automatic operations rather than cancelling them (`core/state_move_machine.go:731`). Therefore, parent input routing cannot rely on `ContendedAdmissionCancelAutomaticAndWait` from `UnparkSubagent`; it must explicitly cancel an uncommitted idle auto-suspend operation under the runtime owner lock and wait for its result before re-observing state.

- Observation: `core.AdmitJoin` ignores `sameRequest` for child closes, allowing a resumable suspend request to join any in-flight suspend (`core/state_move_machine.go:360`, `daemon/daemon.go:786`).
  Evidence: Without excluding idle auto-suspend from joining, a parent cascade suspend (`suspendInvocationParent`, which passes `DiscardUntracked: ConsentAny`) could join an idle auto-suspend (empty consent) and fail on untracked files instead of completing the parent cascade.

- Observation: `persistsCloseKind(SessionStateClosing)` is false (`store/database_sessions.go:1674`), so `sessions.close_kind` is NULL while a session is `closing`. On crash recovery, `daemon_close.go:562,816` and `store/database_sessions.go:2534` infer permanent close for any subagent with `close_kind IS NULL` and `resume_with_parent = 0`.
  Evidence: Recording `auto_suspended: true` in `subagent_sessions.record_json` atomically inside `SaveSuspensionIntentWithOriginsWithCommit` ensures crash recovery knows the interrupted `closing` was a resumable auto-suspend (`CloseKindSuspend`, `cascadeOwned = false`) rather than a permanent close.

- Observation: Both the SQL pre-filter (`store/database_mailbox.go:706`) and the Go post-filter (`store/database_mailbox.go:750-759`) exclude `stopped` resumable rows from deliverable mailbox sweeps, and `enqueueMailboxEventWithAttempt` (`store/database_mailbox.go:443-483`) rejects fresh parent messages to `closing` or `stopped` sessions inside its writer transaction.
  Evidence: Updating all three sites consistently for `auto_suspended` children (while keeping unmarked, manually closed, and `unpark=0` rows cold) makes mailbox wake/resume survive daemon restarts without weakening fences for manually closed sessions.

- Observation: `SubagentMetadata.ApplyTo` writes metadata fields back onto a fresh DB `SubagentRecord` during snapshot saves (`core/subagent.go:1661`, `store/database_state_io.go:681-706`), and `saveResumedSessionInEnvironmentTo` is also used for rollback and Move settlement (`store/database_sessions.go:1473,1497`).
  Evidence: `AutoSuspended` and `ParkedAt` must be projected read-only by `SubagentMetadataFrom` and never overwritten by `ApplyTo`, and must only be cleared on actual resume to `SessionStateRunning`, actual rollback to `SessionStateParked`, or superseding permanent close (`CloseKindClose`).

- Observation: `BeginSubagentUnpark` transitions `state='parked'` to `state='running'` directly inside `beginWorkerRestartFor` (`store/database_worker_restart.go:93-108`) rather than calling `SaveLifecycleSession`.
  Evidence: Clearing `$.auto_suspended` and `$.parked_at` atomically inside `beginWorkerRestartFor` when `unpark` is true closes the crash window without a separate controller write and ensures a failed retryable wake resets the 24-hour idle timer cleanly.

- Observation: `TestSpawnOrchestratorCloseClearsResumeForAnAlreadyStoppedOwner` (`daemon/daemon_tests_suspend_test.go:934-978`) expects `closeOrchestrator` to return `status: "already_stopped"` when closing a stopped child with `ResumeWithParent = true` (suspended with its parent, not auto-suspended).
  Evidence: Setting `alreadyClosed = (record.State == SessionStateStopped && !IsAutoSuspendedChild(...))` inside `SaveSuspensionIntentWithOriginsWithCommitPromoted` preserves `already_stopped` for parent-suspended and already-closed children while returning `closed` when closing a transparently auto-suspended child.

- Observation: `transitionParkedForCloseWith` only invokes its `commit` callback for borrowers (`store/database_sessions.go:2344-2356`), so for an owning child an idle auto-suspend cancelled at `suspendBeforeEnqueueTestHook` still committed `state='closing'` and `auto_suspended=true`.
  Evidence: Invoking `commit()` inside `saveSuspensionIntent` strictly for the `episode != nil` idle-parked branch (after all eligibility checks and before writing `auto_suspended`/`Closing`) atomically arbitrates cancellation against commit while leaving ordinary person-initiated suspends untouched; `runtimeStateCommitClose` is already idempotent when called again in `stopSubagentsBeforeClose`.

- Observation: When a committed parked-child checkpoint fails, `parkQuiescentSession` calls `store.SaveCheckpointRollback` (`controller_lifecycle.go:2326`) to restore `Parked` and updates `sessions.updated_at = now()` before `daemon_close.go`'s `suspendAdmitted` fallback check runs.
  Evidence: Clearing `$.auto_suspended` directly inside `store.SaveCheckpointRollback` (and inside `SaveFailedClose` when transitioning to `Error`) plus materializing `$.parked_at = currentEpisode` in `SaveIdleParkedSuspensionIntentWithCommit` guarantees both `auto_suspended` clearance and exact `core.ParkedSince` episode preservation across all rollback paths, including historical parked rows without an initial `parked_at`.

## Decision Log

- Decision: Store `auto_suspended` (bool, `omitempty`) and `parked_at` (optional RFC3339 string, `omitempty`) in `subagent_sessions.record_json` instead of adding new SQLite columns or a new `close_kind` enum variant.
  Rationale: Avoids a database schema migration and keeps every existing `close_kind` SQL/Go predicate intact. `parked_at` gives an exact 24h parked duration unaffected by session renames or rollbacks (falling back to `sessions.updated_at` for historical parked rows) and doubles as a stable park-episode identifier. Requiring explicit `close_kind = 'suspend'` together with `auto_suspended = true` avoids conflicting with `core.RecipientDispositionOf` for legacy `close_kind IS NULL` stopped children.
  Date/Author: 2026-12-12 / Antigravity (confirmed with Oracle).

- Decision: Keep auto-suspend strictly non-destructive for unignored untracked files (`core.SuspendConsent{}` with empty `DiscardUntracked`) and notify the parent once per park episode via durable mailbox outbox (`Source: "mjolnir"`, `MailboxEventBodyPlainText`, `Wake: true`, `Unpark: false`).
  Rationale: Directly fulfills the user's policy: tell the parent when an orchestrator cannot be auto-suspended and advise closing it manually if finished. Using `mailbox_outbox` with a deterministic episode key (`subagent-auto-suspend-blocked-<sha256>`) provides restart-safe deduplication without extra tables. If the parent is temporarily suspended, retry with backoff instead of suppressing permanently so the notice is not lost.
  Date/Author: 2026-12-12 / Antigravity (per user instruction and Oracle review).

- Decision: Keep `fetch` and `read_remote` non-mutating on auto-suspended orchestrators (returning clear guidance to use `send_message` or `mj resume`), and keep transparent resume scoped to parent messaging (`send_message` to own child).
  Rationale: `fetch` and `read_remote` are declared read-only; resuming an orchestrator container without submitting a prompt has no judged turn completion to trigger re-parking. Scoping transparent resume to the parent satisfies the user's requirement while keeping the blast radius small and existing peer authorization intact.
  Date/Author: 2026-12-12 / Antigravity (confirmed with Oracle).

- Decision: Skip auto-suspending a parked orchestrator if any borrower/descendant in its environment is active or has queued startup/mailbox work, and keep `cascadeOwned = false` for idle auto-suspend (including on recovery).
  Rationale: `Parked` only certifies the orchestrator's own worker; a peer could wake a borrowed depth-2 worker later. Checking descendants atomically inside the suspend-intent transaction ensures timer-driven housekeeping never kills live or queued descendant work.
  Date/Author: 2026-12-12 / Antigravity (per Oracle review).

## Outcomes & Retrospective

Implemented automatic 24-hour suspend for idle parked environment-owning sub-agents (standalone orchestrators) without any SQLite schema migration or wire protocol changes.

- **What was achieved:** Parked environment-owning sub-agents record an atomic `parked_at` episode in `subagent_sessions.record_json` (falling back to `sessions.updated_at` for historical parked rows). After 24 hours parked, the supervised daemon sweeper launches eligible orchestrator suspensions independently (tracking in-flight sessions so one hung target cannot stall others or subsequent sweeps) with empty `DiscardUntracked` consent, skipping active or queued borrowers, Windows targets, and upgrade-draining windows. When preflight refuses (e.g., untracked files or git blockers), the container stays parked untouched and Mjolnir sends one deduplicated `Mjolnir:` mailbox notice to the parent advising manual `close` if finished (retrying later if the parent is temporarily suspended), while still allowing periodic rechecks (every 24h or after daemon restart) to suspend automatically if the blocker is resolved in place without re-notifying. Otherwise, auto-suspend is marked durably with `close_kind='suspend'` and `auto_suspended=true` (`resume_with_parent=false`) and is transparent to the parent: `list_agents` keeps it visible as parked/finished (with pending-mail override), `send_message` and mailbox outbox delivery transparently wake/resume it with slot and close-race guards, `close` promotes it to permanent `close_kind='close'` (`status: "closed"`), `fetch`/`read_remote` give clear resume guidance, and parent suspend/resume does not eagerly boot old auto-suspended orchestrators.
- **What we caught early:** Oracle review and barrier-hook tests exposed three subtle races before commit—uncommitted idle auto-suspend committing despite cancellation (`saveSuspensionIntent` now invokes `commit()` for the idle-parked branch), `SaveCheckpointRollback` leaving `auto_suspended=true` after controller `parkQuiescentSession` rollback (now cleared atomically in `SaveCheckpointRollback` and `SaveFailedClose`), and `BeginSubagentUnpark` bypassing `SaveLifecycleSession` (now clearing `parked_at`/`auto_suspended` atomically in `beginWorkerRestartFor`).
- **Remaining limitations:** Live Podman/Docker end-to-end container restore latency was not benchmarked in this change; `fetch`/`read_remote` remain non-mutating and direct callers to `send_message` or `mj resume`; Windows targets are skipped until Windows suspend is implemented.

## Context and Orientation

Mjolnir's Go implementation lives under `go/`. The four packages involved in this change are:

- `go/internal/core`: Pure domain types and state machines (no I/O or clocks). Key files: `subagent.go` (`SubagentRecord`, `SubagentMetadata`, deterministic report/event keys), `state.go` (`SessionRecord`, `StateState`, `CanSuspendOwnedChild`), `state_child_park_machine.go` (`ChildLife`, `ChildLifeOf`), `state_move_machine.go` (`CloseKind`, `RecipientDispositionOf`, `AdmitJoin`, `MoveMachineAdmit`), `subagent_status.go` (`SubagentStatusFor`, `InputStatus`), and `mailbox.go` (`MailboxEvent`, `DescribeMailboxEvent`).
- `go/internal/store`: SQLite persistence and committed-state cache (`database_sessions.go`, `database_mailbox.go`, `database_committed.go`, `database_state_io.go`). Tables used are `sessions` (including `state`, `close_kind`, `updated_at`), `subagent_sessions` (whose `record_json` stores `core.SubagentRecord` and whose triggers automatically refresh `StateState.Subagents` in `database_committed.go`), `environments` / `environment_bindings`, and `mailbox_outbox`.
- `go/internal/controller`: Target-level lifecycle operations (`controller_subagent_park.go` for `ParkSubagentWorker`/`UnparkSubagentWorker`, `controller_lifecycle.go` for `PreflightOriginDeltaSuspension` and `SuspendSessionManagedControlledReserved`).
- `go/internal/daemon`: The long-running control plane (`daemon.go`, `daemon_lifecycle.go`, `daemon_close.go`, `daemon_resume.go`, `daemon_subagent_park.go`, `daemon_mailbox_delivery.go`, `daemon_process_run.go`, `server_runtime_api.go`, `server_runtime_api_subagent_input.go`, `server_runtime_api_a1_execute.go`).

Key terms used throughout this plan:
- **Environment-owning sub-agent (standalone orchestrator)**: A session present in `subagent_sessions` whose `environment_bindings` row points to an `environments` row with `owner_session_id = session_id` (checked by `StateState.OwnsEnvironment(id)` and `StateState.Subagents.ContainsKey(id)`). Borrowed workers share their parent's environment and are never candidates for idle auto-suspend.
- **Park episode**: One uninterrupted stay of a sub-agent in `SessionStateParked`, identified by `SubagentRecord.ParkedAt` (set when `ParkSubagentWorker` saves `Parked`) or falling back to `SessionRecord.UpdatedAt` for historical rows written before `ParkedAt` existed.
- **Auto-suspended child**: An environment-owning sub-agent that the 24-hour idle sweeper suspended, durably marked by `sessions.state = 'stopped'`, `sessions.close_kind = 'suspend'`, `subagent_sessions.record_json.auto_suspended = true`, and `resume_with_parent = false`. While its checkpoint/teardown or deferred cleanup is in flight (`state IN ('closing', 'destroying')`, `close_kind != 'close'`, `auto_suspended = true`), it is **auto-suspending**.

## Plan of Work

### Milestone 1: Core State Machines and Store Persistence

Extend `go/internal/core` with the single authoritative definitions for auto-suspended state, park episodes, recovery close-kind resolution, child life/status projection, and Mjolnir plain-text mailbox rendering. Extend `go/internal/store` with atomic park-timestamp writing, atomic idle-parked suspension intent with eligibility and descendant guards, permanent-close/resume/rollback cleanup of `auto_suspended` and `parked_at`, and mailbox enqueue/deliverable-query support for wake-enabled auto-suspended children.

Files to modify:
- `go/internal/core/subagent.go`: Add `ParkedAt *string` and `AutoSuspended bool` to `SubagentRecord` and read-only projection onto `SubagentMetadata` (`SubagentMetadataFrom` copies both; `ApplyTo` must not touch either). Add `IsAutoSuspendedChild`, `IsAutoSuspendingChild`, `CanReceiveChildWorkWithAutoSuspend`, `ParkedSince`, `RecoverySubagentCloseKind`, `SubagentAutoSuspendBlockedKey`, and `SubagentAutoSuspendBlockedMessage`.
- `go/internal/core/state_child_park_machine.go`: Add `ChildLifeAutoSuspending` and `ChildLifeAutoSuspended`. Add `ChildLifeOfWithAutoSuspend` (keep `ChildLifeOf` delegating to it). Update `WantsWake()` to return true for `ChildLifeParked`, `ChildLifeParking`, and `ChildLifeAutoSuspended`. Add `IsTransparentlyParked()` returning true for `ChildLifeParked`, `ChildLifeAutoSuspending`, and `ChildLifeAutoSuspended`.
- `go/internal/core/subagent_status.go`: Add `AutoSuspended` / `TransparentlyParked` awareness to `SubagentStatusFor` (via a clean helper or overload so existing callers remain uncluttered) and `InputStatus` so auto-suspended/auto-suspending children compute their finished status (`completed`/`failed`/`interrupted`) instead of `stopped`/`stopping`, and pending parent messages override their status to `running`.
- `go/internal/core/mailbox.go`: In `DescribeMailboxEvent`, treat `event.Source == "mjolnir"` in `MailboxEventBodyPlainText` the same as `"review"` and `"project-tools"` so daemon-authored `Mjolnir:` notices render cleanly without an `"External event:"` prefix.
- `go/internal/store/database_sessions.go`:
  - Add `SaveParkedSubagentSession(session *core.SessionRecord, parkedAt string) error` to atomically save `state='parked'`, lifecycle fields, and `record_json.parked_at` in one transaction.
  - Add `ClearSubagentParkedAt(childSessionID string) error` (and clear `$.parked_at` + `$.auto_suspended` atomically in `markSessionWorkerConnectedWith`, `saveResumedSessionInEnvironmentTo` strictly when `session.State == core.SessionStateRunning`, and `SaveLifecycleSession` when `session.State == core.SessionStateRunning`).
  - Add `ErrIdleParkedNotEligible` and `SaveIdleParkedSuspensionIntentWithCommit(...)` (sharing the transaction helper with `SaveSuspensionIntentWithOriginsWithCommit`) that inside the IMMEDIATE transaction verifies `state == 'parked'`, `target != nil`, owned environment + subagent row, matching park episode (`COALESCE(parked_at, updated_at)`), idle queues (`requireIdleQueues`), and no active or queued borrowers/descendants in the same environment; then transitions `Parked -> Closing`, sets `record_json.auto_suspended = true`, clears `resume_with_parent`, and keeps `closeKind = CloseKindSuspend`.
  - Update `SaveSuspensionIntentWithOriginsWithCommit` to return whether the session was already permanently closed (or an explicit `SaveSuspensionIntentResult`) so `closeOrchestrator` can derive `"closed"` vs `"already_stopped"` atomically from the writer without racing a pre-read.
  - Update ALL permanent-close writers (`SaveSuspensionIntentWithOriginsWithCommit`, `SaveLifecycleSessionWithCloseKind`, `RecordPermanentChildCloseIntentWithCommit`, `PromoteDurableCloseKindIfClosing`, `settleCloseKindWith`) to remove `$.auto_suspended` and `$.parked_at` whenever `CloseKindClose` is persisted.
  - Update `settleCloseKind` (`database_sessions.go:2534`) to consult `auto_suspended` alongside `resume_with_parent` via `core.RecoverySubagentCloseKind`.
  - Update `RollbackSuspensionAcceptance` (and add `RollbackAutoSuspendedClosing`) so rolling back an uncommitted/failed auto-suspend from `closing` restores `parked` with its original `updated_at` and removes `$.auto_suspended` while preserving `$.parked_at`.
- `go/internal/store/database_mailbox.go`:
  - Add `safeAutoSuspendedSQL` alongside `safeResumeWithParentSQL`.
  - Add `AutoSuspended bool` to `ActorSubmissionSnapshot` (populated in `ActorSubmissionCheck` and `mailboxRecipientSnapshot`).
  - In `enqueueMailboxEventWithAttempt`: for fresh `MailboxEventBodyParentMessage` (`!isSession`) with `unpark == true`, allow enqueuing when the target is auto-suspended (`state='stopped' && close_kind='suspend' && auto_suspended`) or auto-suspending (`state IN ('closing','destroying') && COALESCE(close_kind,'') <> 'close' && auto_suspended`).
  - In `deliverableMailboxEvents`: update BOTH the SQL pre-filter and the Go post-filter so `o.unpark <> 0 && state == 'stopped' && close_kind == 'suspend' && auto_suspended` is actionable, while `closing`/`destroying` with `auto_suspended` is held (not delivered to checkpoint-only workers and not pruned).

Acceptance for Milestone 1: focused tests in `go/internal/core` and `go/internal/store` pass (`go/scripts/go-dev test ./internal/core ./internal/store -run <filter> -count=1`), proving every predicate, atomic guard, permanent-close clearance, recovery settlement, and SQL+Go mailbox filter control case.

### Milestone 2: Controller Park Timestamp and Daemon Idle-Parked Auto-Suspend Sweeper

Wire exact `parked_at` capture into `ParkSubagentWorker`, isolate idle auto-suspend lifecycle admission so it never joins or gets joined by parent/manual closes and respects `inputRouting` and upgrade draining, implement `suspendInvocationIdleParked` and recovery close-kind unity in `daemon_close.go`, and add the supervised daemon sweeper in `go/internal/daemon/daemon_idle_parked_suspend.go`.

Files to modify/create:
- `go/internal/controller/controller_subagent_park.go`: Use `store.SaveParkedSubagentSession(&record, record.UpdatedAt)` when parking; clear `parked_at` on unpark transition to running.
- `go/internal/daemon/daemon.go` & `go/internal/daemon/daemon_lifecycle.go`:
  - Add `idleAutoSuspend bool` on `lifecycleStart` and `activeLifecycle`.
  - Never allow `idleAutoSuspend` to be joined (`isJoinable()` returns false when `a.idleAutoSuspend`) and never allow an incoming `idleAutoSuspend` to join any existing lifecycle or start while `owner.inputRouting[sessionID] > 0`, any `owner.lifecycleIntents[sessionID]` is queued, or any `owner.lifecycle[sessionID]` is running (return typed `idleAutoSuspendDeferred`).
  - Wire `deferrableAdmission` `"idle parked orchestrator auto-suspend"` so upgrade draining refuses starting new idle auto-suspends atomically under the upgrade gate.
  - Add `CancelOrWaitIdleAutoSuspend(ctx, sessionID)` under `runtimeStateOwner`: if an `idleAutoSuspend` lifecycle is running for `sessionID`, cancel it if `!active.control.isCommitted()`, clone its result watch, release the owner lock, await completion (respecting `ctx`), remove completed lifecycle, and return so callers re-observe fresh state.
- `go/internal/daemon/daemon_close.go`:
  - Add `suspendInvocationIdleParked` and `startIdleParkedSuspend(ctx, sessionID, episode)`.
  - Use `core.RecoverySubagentCloseKind` in both `startSuspendSessionOrigin` (`:562`) and `suspendOriginWork` (`:816`), and preserve `cascadeOwned = false` for `suspendInvocationIdleParked` and for recovery when `snapshot.AutoSuspended` is true.
  - Run `PreflightOriginDeltaSuspension` and `RecordOriginDeltaSuspendAcceptance` for `suspendInvocationIdleParked` with empty `core.SuspendConsent{}` (yielding upgrade admission).
  - Use `SaveIdleParkedSuspensionIntentWithCommit` for `suspendInvocationIdleParked`, returning a typed `idleAutoSuspendSkipped` (non-error) when `ErrIdleParkedNotEligible` fires.
  - On pre-commit acceptance failure or `suspendAdmitted` rollback (`!pending && durable.State == SessionStateClosing`), roll back cleanly with `RollbackAutoSuspendedClosing` (clearing `auto_suspended`, restoring `parked` and `updated_at`, preserving `parked_at`). Never clear `auto_suspended` on `SuspendPending`, `DeferredCleanup` (`Destroying`), or shutdown.
  - Update `closeOrchestrator` (`:1265-1348`) to derive `"closed"` vs `"already_stopped"` from the durable writer's promotion result.
- `go/internal/daemon/daemon_idle_parked_suspend.go` (new) & `go/internal/daemon/daemon_process_run.go`:
  - Supervised sweeper loop (default threshold `24 * time.Hour`, default interval `5 * time.Minute`, injectable clock/threshold/interval for tests), started with other daemon background services and joined on shutdown.
  - Iterates eligible parked environment-owning sub-agents sequentially. Skips Windows targets (logged at DEBUG once per episode, since neither suspend nor manual close is supported on Windows targets yet).
  - Checks `store.MailboxEventExists(blockedKey)` before running preflight so previously notified episodes skip immediately even across daemon restarts.
  - On actionable suspend refusal (excluding queued-work / draining / cancellation / eligibility skips), inspects parent disposition: if parent is live (`running`/`disconnected`/`parked`), enqueues deterministic `MailboxEventBodyPlainText` (`Source: "mjolnir"`, `Wake: true`, `Unpark: false`); if parent is temporarily suspended/resumable, backs off so the notice is delivered when the parent returns; if parent is permanently closed/destroyed, suppresses for that episode.
  - On transient infrastructure failures, applies exponential backoff (15m to 24h) keyed on `(sessionID, episode)` and logs WARN once per escalation without notifying the parent.

Acceptance for Milestone 2: focused tests in `go/internal/controller` and `go/internal/daemon` verify park timestamp capture, non-joining isolation, uncommitted cancellation on input, preflight refusal parent notification + restart dedup + suspended-parent retry, transient backoff, and active-borrower skip.

### Milestone 3: Transparent Parent Wake/Resume, `list_agents`, `fetch`/`read_remote`, and Race Tests

Complete the parent-facing transparency so an auto-suspended orchestrator behaves like a parked orchestrator for `send_message`, `list_agents`, `close`, and parent suspend/resume, while `fetch`/`read_remote` give clear guidance.

Files to modify:
- `go/internal/daemon/daemon_subagent_park.go`:
  - Update `ChildParkSnapshot` to read `record`, durable `CloseKinds`, `Subagents.Get(child).AutoSuspended`, `subagentParkRunning`, and `inProgressCloseKind` under a single owner lock and return `ChildLifeOfWithAutoSuspend(...)`.
  - Update `UnparkSubagent(ctx, childID)` to wait out any in-flight park AND call `CancelOrWaitIdleAutoSuspend(ctx, childID)`, then re-observe `ChildParkSnapshot`: dispatch `ChildLifeParked` to `runLifecycle(lifecycleKindUnpark, ...)` and `ChildLifeAutoSuspended` directly to `resumeAutoSuspendedChild(ctx, childID)` (never nested).
- `go/internal/daemon/daemon_resume.go`:
  - Add `resumeAutoSuspendedChild(ctx, childID)` which checks `EnsureSubagentSlotAvailable(parentID, &childID)` and starts a guarded `startResumeSession` (`fromAutoSuspended: true`) that re-verifies durable `IsAutoSuspendedChild` inside the resume lifecycle lock before restoring, refusing if a racing `close` promoted it to `CloseKindClose` and returning `Done` if already running/attached.
- `go/internal/daemon/server_runtime_api_subagent_input.go` & `go/internal/daemon/server_runtime_api.go`:
  - In `deliverSubagentInput`: after `HoldChildInput(child)`, call `a.exports.CancelOrWaitIdleAutoSuspend(ctx, child)`, then observe `ChildParkSnapshot`. Refuse only true closing (`life == core.ChildLifeClosing`, not `ChildLifeAutoSuspending`/`ChildLifeAutoSuspended`). If `life == core.ChildLifeAutoSuspending` (e.g., deferred cleanup in flight), wait/poll cleanly until settled to `ChildLifeAutoSuspended`, then let `life.WantsWake()` trigger `unparkChild` (which invokes `UnparkSubagent` -> guarded resume) and deliver! Preserve existing `peerBypass`, `mailboxRouteExists`, and already-accepted retry paths so retries never spuriously wake.
  - Keep `unparkChild` enforcing slot availability and waiting for attach + native readiness after `UnparkSubagent` returns.
- `go/internal/daemon/daemon_mailbox_delivery.go`:
  - In `deliverMailboxEventWithMachine`: if `life == core.ChildLifeAutoSuspending`, hold pending (never submit to a checkpoint-only worker). When `life == core.ChildLifeAutoSuspended` and `unparkParked == true`, `life.WantsWake()` triggers `DeliveryEffectUnpark` -> `state.UnparkSubagent` -> guarded resume!
- `go/internal/daemon/server_runtime_api_a1_execute.go` & `go/internal/daemon/server_runtime_api.go`:
  - Update `list_agents` (`hideDefault`, `subagentStatus`, `inputs.Status`, `markParkedObserved`, `markPromptable`) to use the single observed `ChildLife` (`IsTransparentlyParked()`), keeping auto-suspended/auto-suspending orchestrators visible as parked with their finished status (and `"running"` when a message is pending).
  - Update `executeFetch` / `executeReadRemote` (`server_runtime_api.go:3112-3123`) so when `record.Target == nil` and the child is auto-suspended, the refusal clearly states the orchestrator was auto-suspended while idle and can be resumed with `send_message` (or `mj resume`).
- Comprehensive race/integration tests in `go/internal/daemon/daemon_idle_parked_suspend_test.go` (covering every falsification scenario from the Oracle review: `suspendBeforeEnqueue` + `suspendAfterClosing` hooks with concurrent `send_message`, concurrent `close`, daemon restart mid-`closing`, seeded cold-daemon outbox wake + controls, deferred cleanup `Destroying` preservation, failed resume rollback preservation, real untracked file notification + restart dedup + suspended parent retry, surviving borrowed child skip, and parent suspend/resume with auto-suspended children).

### Milestone 4: Validation, Review, and Push

Run focused package tests (`go/scripts/go-dev test`), `go/scripts/go-dev vet`, `GOOS=darwin go vet ./...`, `GOOS=windows go vet ./...`, `gofmt -l`, and `golangci-lint run ./...` from `go/`. Update this ExecPlan's `Progress` and `Outcomes & Retrospective`, commit all changes cleanly to `master`, request review via `request_review`, address any review findings, and push to `origin/master`.
