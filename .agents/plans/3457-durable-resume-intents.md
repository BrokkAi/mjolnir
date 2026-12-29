# Durable Resume Intents for Accepted Retained-Environment Repairs

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document lives at `.agents/plans/3457-durable-resume-intents.md` and must be maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

When a user (or an automatic parent-resume / idle-child wake) resumes a session whose retained environment needs in-place repair or reopening—such as restarting a missing worker, recovering missing parent relay state, restoring a missing checkout while a live parent finishes its turn, recreating a removed retained container, or reopening a kept stopped container—the daemon acknowledges acceptance immediately so the CLI does not hit its 120-second request timeout and the dashboard's Quit command stays responsive. Before this change, that early acknowledgment had no durable record in SQLite: if the daemon handed off during an upgrade or restarted while worker preparation or repair was running, the next daemon saw an ordinary `Error` session and silently dropped the accepted Resume.

After this change, every accepted retained-environment Resume repair persists a compact durable intent row in SQLite (`session_resume_intents`, schema revision 252) before acceptance is signaled to the caller and before any preparation pass or repair side effect runs. Across daemon handoffs and restarts, the next daemon automatically resumes the exact accepted operation under the same lifecycle join key and finishes it, yields to a later cancellation or Destroy, or settles a real terminal failure—without duplicating queue-clear commands over newer prompts, without silently accepting a pre-recovery parent worker after checkout restoration, and without leaving stale intent rows behind.

You can observe this working in isolated Go tests under `go/internal/store`, `go/internal/controller`, and `go/internal/daemon`: a daemon stopped immediately after accepting a retained-environment Resume (during worker preparation, during checkout recovery's busy-parent wait, after kept-target reopen, or before `Running` publication) starts a second `RuntimeState` against the same SQLite store, finishes the repair to `Running` with the requested workspace and swapped worker boot, preserves prompts queued after an already-applied clear, and leaves zero rows in `session_resume_intents` on a third startup.

## Progress

- [x] (2026-12-29 18:05Z) Completed read-only audit of all retained-environment Resume early-acceptance paths, `BeginResumableWork`/`EndResumableWork` windows, client timeouts, and Move/Destroy/Cancel interactions; confirmed Option A (deferring acceptance) cannot satisfy the responsiveness and unbounded busy-parent-wait invariants, so Option B (durable `session_resume_intents` row) is required.
- [x] (2026-12-29 18:20Z) Consulted blind architectural advisor (`ask_oracle`) and finalized schema revision 251 (breaking), single `acceptRepair` boundary, atomic kept-reopen insertion, deterministic clear-queue command ID, post-checkout boot-swap obligation, outer lifecycle finalization, and startup recovery ordering.
- [x] (2026-12-29) Milestone 1: Add SQLite schema revision 251 (`session_resume_intents`, breaking compatibility floor), CRUD helpers, atomic kept-reopen/connected/destroy/full-restore integration, and isolated 250-to-251 migration and compatibility tests in `go/internal/store`.
- [x] (2026-12-29) Milestone 2: Collapse controller early-accept sites into one fallible `acceptRepair` boundary, wire deterministic clear-queue command IDs, persist and honor the post-checkout pre-recovery boot-swap obligation (fixing drain-lapse handling in `restartWorkerAfterCheckoutRecovery`), and align `recoverRemovedResumeContainer` shutdown interruption semantics in `go/internal/controller`.
- [x] (2026-12-29) Milestone 3: Wire outer lifecycle finalization, cancellation/Destroy serialization, `post_running` parent child-fan-out continuation, and startup recovery (including dormant `AwaitsWorkerReload` Move coordination and `lifecycleOwned` registration) in `go/internal/daemon`.
- [ ] Milestone 4: Capture unfixed reproduction log (`repro-unfixed.log`), add all end-to-end handoff/replay/cancellation/migration falsification regressions, run full fast gates, produce `s4/audit.md` and `s4/prototype.patch` in detached worktree `../wt-3457-s4`, and pass parent audit, before-push review, and full non-race suites.
  - [x] (2026-12-29) Reproduction captured; all 11 scenarios have regressions; fast gates and focused `-race` pass; `s4/audit.md` and `s4/prototype.patch` produced.
  - [x] (2026-12-29) Parent line-by-line audit of the prototype; six audit fixes requested (see Decision Log).
  - [x] (2026-12-29) Audit fixes applied and validated; parent delta check clean. #3256 has not landed, so this slice keeps revision 251.
  - [x] (2026-12-29) Applied onto `origin/master` d76d760615 (still at revision 250). Startup recovery also excludes sessions owned by Resume recovery from Create recovery, and `TestSchemaResumeIntentMigration` compares against `schemaVersion` and `minimumCompatibleVersion` so later revisions do not break it.
  - [x] (2026-12-29) Committed as 200148b3e3. Review round 1 found four defects introduced by the slice: an owed checkout swap ran after recovery-source selection; an identical retry was refused by a restored Move queue hold; the checkout-swap admission wait ignored cancellation; the intent was retired before the work after Running publication finished. All four are being fixed (Decision Log).
  - [x] (2026-12-29) Round 2 fixes committed as 3e600ab07d. Review round 2 found that the swap boot was written before checkout publication but read as proof of it, and that a post_running child replay skipped finishResume.
  - [x] (2026-12-29) Round 3 fixes committed as 573546df5c. Review round 3 found that a handoff or crash between the target's checkout publication and the daemon's checkout_published write lost the publication fact, and that a dead parent skipped parent-data recovery. Check-in approved making the target's receipt and ready marker the owner of publication (Decision Log).
  - [x] (2026-12-29) Merged origin/master (which took rev 251 for #3256) and sequenced resumeIntentRevision as breaking schema revision 252.
  - [ ] Round 4 fixes, review, full non-race suites, merge and push (remaining).

## Surprises & Discoveries

- Observation: Five retained-environment Resume paths acknowledge early before slow work, not four: alongside live/missing worker (`repairExistingEnvironment`), missing parent data (`recoverMissingParentData`), missing checkout (`recoverMissingCheckout`), and kept-target reopen (`ReopenKeptEnvironment`), `recoverRemovedResumeContainer` (`go/internal/controller/controller_container_upgrade.go:475-489`) also accepts early at `controller_resume_session.go:478` and currently writes a generic `Error` even on shutdown interruption.
  Evidence: Read-only audit of `go/internal/controller/controller_resume_session.go:287-495` and `controller_container_upgrade.go:475-489` on `origin/master` `d1c8a91598`.
- Observation: `restartWorkerAfterCheckoutRecovery` (`go/internal/controller/controller_worker_restart.go:348-433`) can wait indefinitely in a 1-second loop for a live parent turn to finish, and calls `UpgradeActivityUnlessDraining` at line 384 which refuses during a transient drain that may lapse without restarting the daemon.
  Evidence: `go/internal/controller/controller_worker_restart.go:348-390` and `go/internal/core/upgrade.go:565-587`.
- Observation (corrected after review round 2): While `resume-checkout-recovery.json` exists in the worker root, `probeResumeCheckout` reports `present=false`, so throughout the `repairing` phase a checkout recovery classifies as `CheckoutMissing`, whether the old parent or a replacement is live. Directory presence is no proof of publication either, because the worker renames checkouts one at a time and then relinks them. Only success of `restore-checkpoint --missing-checkout` proves publication, so the intent records it in a guarded transition from `repairing` to `checkout_published` once that command and `EndResumableWork` succeed. (The original observation, that a probe classifies the session as `LiveWorker` despite a partial receipt, was wrong.)
  Evidence: `go/internal/controller/controller_environment.go:1148-1152,1876-1880`, `go/internal/worker/checkpoint.go:160-227`, and `go/internal/controller/controller_resume_repair.go:1273-1290` (receipt removed only after Running).
- Observation: A simple `UpdatedAt` equality guard cannot protect against stale intents because the repair itself updates session rows; similarly, `StoppedForShutdown()` alone conflates shutdown cleanup of a user's cancellation with genuine shutdown interruption, whereas `cancelledForShutdown()` alone misses a committed kept-target reopen.
  Evidence: `go/internal/daemon/daemon.go:148-175,961-984` and `go/internal/daemon/daemon_lifecycle.go:1365-1435`.

- Observation: `core.ResumeSessionRequest` does not exist; the request type is `client.ResumeSessionRequest` (`go/internal/client/daemon.go:965`). Importing `client` from `store` closes an import cycle in test builds (`client` tests -> `worker` -> `buildcache` -> `store`), so `SessionResumeIntent` carries the request as opaque JSON and the daemon owns encoding and decoding.
  Evidence: vet failure on all three GOOS before the change; `go/internal/store/database_session_resume.go`, `go/internal/daemon/daemon_resume.go`.
- Observation: A removed retained container can be repaired while the session row still says `Running` (disconnected), so a `Running` row does not mean an accepted repair finished. Startup no longer retires `repairing` intents because the session is `Running`; every surviving intent replays, an accepted replay skips the fresh-admission eligibility decisions in the daemon, and the controller's per-pass classification decides. Fixing this exposed that the controller's workspace preflight (`validateResumableSessionWorkspaceAssignment` in `go/internal/store/database_workspaces.go`, called from `go/internal/controller/controller_resume_session.go`) refused even an unchanged workspace on a `Running` session; the controller now runs it only for a fresh Resume that changes the workspace, and the publishing transaction still validates the destination.
  Evidence: `TestAcceptedRetainedResumeOfDisconnectedRunningSession`.
- Observation: After an in-place Move adopts its destination profile, the stored original request names the source profile. Replay keeps the request for the join key and the person's choices (`DiscardQueue`, workspace rebind) and takes placement from the session record.
  Evidence: `TestReplayedResumeAfterInPlaceMoveAdoption`.
- Observation: A live parent worker from a root with no startup record has no `LaunchID`. Checkout recovery records a fixed sentinel boot identity for it, so it is still swapped once idle, while every replacement boot (which writes a startup record) differs. Only a worker that is still starting without a record is refused, as a transient state.
  Evidence: `go/internal/controller/controller_resume_intent.go` (`recordCheckoutSwapOwed`, `liveParentBoot`).
- Observation: The controller reads replay state (`ReopenedKept`, `CheckoutSwapBootID`) from the stored row rather than from daemon-supplied options; one `CommitGrant` callback serves both the intent insert and the kept reopen.
  Evidence: `go/internal/controller/controller_resume_intent.go`, `go/internal/store/database_session_resume.go`.
- Observation: Classifying an `Error` session with a stopped owned container can start that container before the acceptance grant (`TargetAvailability` with `StartIfStopped`). This predates the slice and makes no durable change; it is left as is.
  Evidence: `go/internal/controller/controller_environment.go:946-976`, `go/internal/targets/targets_recovery.go:354-357`.

## Decision Log

- Decision: Persist accepted retained-environment Resume repairs in a dedicated STRICT SQLite table `session_resume_intents` (schema revision 252) rather than deferring client acknowledgment past preparation and repair windows (Option A) or overloading `session_create_intents` / `session_restart_intents` / `worker_restart_intents`.
  Rationale: Deferring acknowledgment stalls `mj resume` (120s HTTP timeout), blocks dashboard Quit on minutes-long uploads or unbounded busy-parent waits, and reverses the documented asynchronous admission contract. Existing intent tables model different state machines (`Provisioning`/`Disconnected` create, stop/recreate Restart, single-pass worker boot without workspace/queue/subagent semantics). One small intent table keyed by `session_id` keeps single ownership of "retained repair unfinished".
  Date/Author: 2026-12-29 / Parent orchestrator (following blind oracle review).
- Decision: Classify schema revision 252 (`resumeIntentRevision`) as breaking by raising `schema_compatibility.minimum_compatible_version` to 252.
  Rationale: Unlike `session_create_intents` (which only applies to `Provisioning`/`Disconnected`), a session with a retained Resume intent sits in `Error` with its retained target—a state an older unaware daemon can validly repair, cancel, or re-enter later. Leaving an orphaned `session_resume_intents` row (for example with `DiscardQueue=true`) across an older daemon's edits could cause a newer daemon to discard newer prompts on later startup. Per `AGENTS.md` schema rules, uncertainty about older-writer safety requires a breaking floor bump. No worker or transport protocol epoch changes are needed because the table is daemon-local.
  Date/Author: 2026-12-29 / Parent orchestrator (following blind oracle review).
- Decision: Keep EC2 host-replacement Resume, live-Running no-ops, and full-restore `AcceptResumedSession` out of `session_resume_intents`.
  Rationale: EC2 replacement already has its own detached-source eligibility check, retry owner, and clean rollback signal (`replacementResumeHandedOff`). Full restores already transition atomically to `Provisioning` via `AcceptResumedSession`. Live-Running no-ops perform no durable repair. Keeping `session_resume_intents` scoped strictly to accepted retained-environment repairs avoids competing owners.
  Date/Author: 2026-12-29 / Parent orchestrator.
- Decision: Tie retirement of `session_resume_intents` directly to the `markSessionWorkerConnectedInWorkspaceTo` transaction (advancing to `post_running` only when parent `ResumeWithParent` child fan-out remains, then deleting after the postlude), and handle failure/cancel retirement at the outer `daemon_lifecycle.go` completion boundary.
  Rationale: Retiring on worker boot launch is too early (the daemon may still crash before publishing `Running` and rebinding the workspace). Retiring inside a controller `defer` misses `prepareBetweenPasses` failures, cancellation while waiting for foreground re-entry, and outer lifecycle shutdown classification.
  Date/Author: 2026-12-29 / Parent orchestrator.

- Decision: Store `phase` and `origin` without SQLite `CHECK(... IN ...)` constraints; validate both in Go (`validSessionResumeIntentKinds`). Keep `CHECK(reopened_kept IN (0, 1))`, which is a boolean, not an evolving enum.
  Rationale: `AGENTS.md` forbids evolving enums in `CHECK` constraints so that a new value never forces a table rebuild. Revision 252 is unpushed, so its migration can still change.
  Date/Author: 2026-12-29 / Parent orchestrator (audit of the Phase 1 prototype).
- Decision: Register `session_resume_intents` in the store's table inventories (workspace export and migrate blockers); retire an intent in the writes that supersede it (`saveSuspensionIntent`, `saveLostIfNoCheckpointWith`) and at startup when the session is `Stopped`, `Parked` or `Lost`; exclude sessions owned by Resume recovery from Restart recovery; clear a recorded checkout swap boot when the parent is no longer alive.
  Rationale: A committed intent never legitimately coexists with `Stopped`, `Parked` or `Lost`, because `ReopenKeptEnvironment` moves `Stopped` to `Error` in the transaction that inserts it; replaying it after a later Suspend would resume over the person's newer choice. One recovery owner per session.
  Date/Author: 2026-12-29 / Parent orchestrator (audit of the Phase 1 prototype).

- Running publication now advances session_resume_intents to post_running for every origin (instead of deleting on parent/auto_suspended or skipping post-publication repair on replay), so FinishWorkerRestart and finishParentRecoveryNotice survive a crash between Running publication and outer lifecycle retirement.
  Date/Author: 2026-12-29 / Parent orchestrator (review round 1 of commit 200148b3e3).

- Record checkout publication in a single guarded transition from repairing to checkout_published (with the pre-command parent boot ID, or NULL if no live parent) only after restore-checkpoint --missing-checkout and EndResumableWork succeed, rather than writing CheckoutSwapBootID before publication. Both the live path and checkout_published replays share one continuation before source selection.
  Date/Author: 2026-12-29 / Parent orchestrator (review round 2 of commit 3e600ab07d, after a blind oracle consult).
- Replay of a post_running intent always runs finishResume; fanOut gates only the resumption of descendants.
  Date/Author: 2026-12-29 / Parent orchestrator (review round 2).

- Target-owned checkout publication via the existing receipt and .mj-checkouts-restored ready marker: before source selection or repository preflight, a replaying checkout-missing pass that finds a structurally valid resume-checkout-recovery.json with a matching .mj-checkouts-restored marker skips source selection, re-runs idempotent restore-checkpoint --missing-checkout, probes liveParentBoot after EndResumableWork (safe while still in repairing because no replacement has launched), records checkout_published, and enters continuePublishedCheckout. Dead parents route to recoverMissingParentData, and finishParentRecoveryNotice completes receipt/staging cleanup using the receipt key and ready marker even if the recovery source disappeared or changed after publication.
  Date/Author: 2026-12-29 / Parent orchestrator (review round 3 check-in of commit 573546df5c).

## Outcomes & Retrospective

Phase 1 (2026-12-29): all four milestones are implemented as an unstaged prototype on `d1c8a91598`. The reproduction test fails on the unmodified base and passes after the change. Schema revision is 251 with a breaking floor of 251. Remaining: parent audit, before-push review and full non-race suites. To be completed again once Slice 4 lands on `origin/master`.

## Context and Orientation

Mjolnir's control plane is the Go daemon (`go/internal/daemon`) sitting over lifecycle orchestration (`go/internal/controller`) and durable SQLite persistence (`go/internal/store`). Workers (`mj-worker`, one per session) run the agent harness and own the relay journal; the daemon holds no agent state that cannot be rebuilt from SQLite and live workers. Automatic daemon upgrades ("handoff") wait only for short daemon-owned work holding upgrade admission (`core.UpgradeActivity`), cancel long-running resumable work wrapped in `BeginResumableWork`/`EndResumableWork` (or `prepareBetweenPasses`), and rely on the replacement daemon to resume any already-accepted work from SQLite at startup.

Today, SQLite (`go/internal/store/database.go`, `go/internal/store/database_schema.go`) is at schema revision 250 (`rollbackReasonRevision`). It already stores durable intents for session creation (`session_create_intents` in `go/internal/store/database_session_create.go`), session restart and container upgrade (`session_restart_intents` in `go/internal/store/database_session_restart.go`), worker restart (`worker_restart_intents` in `go/internal/store/worker_lifecycle.go`), and Move (`move_operations`), and recovers them during daemon bootstrap in `go/internal/daemon/daemon_process_run.go:821-913` before starting the HTTP API.

Resuming a session enters through `go/internal/daemon/daemon_resume.go:635-960`. The daemon constructs a lifecycle join key from the canonical `core.ResumeSessionRequest` (plus `fromParent`/`fromAutoSuspended` origin flags), admits the lifecycle task via `admitLifecycleMode`, and invokes `Controller.ResumeSessionWithConfirmedLoss` -> `resumeSessionWithOriginUnderPermit` (`go/internal/controller/controller_resume_session.go:245-495`). For a full restore from checkpoint onto a new environment, `store.AcceptResumedSession` (`:1244-1255`) persists `Provisioning` before signaling `accept()`. For an existing retained environment—or a kept stopped environment reopened via `store.ReopenKeptEnvironment` (`go/internal/store/database_environments.go:900-966`)—the controller currently signals `accept()` in memory at lines 297, 412, 415, 459, 472, 478, and 494, and then either returns `*lifecyclePreparation` (`prep.Request`) so `daemon_lifecycle.go:1832-1848` (`prepareBetweenPasses`) can download/stage binaries outside foreground admission, or enters `BeginResumableWork`/`EndResumableWork` windows inside `go/internal/controller/controller_resume_repair.go`, `go/internal/controller/controller_worker_restart.go`, and `go/internal/controller/controller_container_upgrade.go`.

When a daemon handoff interrupts any of those windows, the client has already received an accepted reply, `daemon_lifecycle.go:1425-1432` only treats `replacementResumeHandedOff` as handed off, and the replacement daemon has no durable record to continue the repair.

## Plan of Work

### Milestone 1: Durable Resume Intent Schema and Store Primitives (`go/internal/store`)

In `go/internal/store/database.go`, define `const resumeIntentRevision int64 = sourceStateRevision + 1` (revision 252) and advance `const schemaVersion int64 = resumeIntentRevision`.

In `go/internal/store/database_schema.go`, add the migration block for `version < resumeIntentRevision` inside a `BEGIN IMMEDIATE` transaction that:
- Raises `schema_compatibility.minimum_compatible_version` to `resumeIntentRevision` (`252`).
- Creates `session_resume_intents`:

      CREATE TABLE IF NOT EXISTS session_resume_intents (
          session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
          operation_id TEXT NOT NULL,
          phase TEXT NOT NULL,
          binding_environment_id TEXT NOT NULL,
          origin TEXT NOT NULL,
          reopened_kept INTEGER NOT NULL CHECK(reopened_kept IN (0, 1)),
          request_json TEXT NOT NULL,
          checkout_swap_boot_id TEXT,
          created_at TEXT NOT NULL,
          updated_at TEXT NOT NULL
      ) STRICT;

- Records `resumeIntentRevision` in `schema_migrations` and sets `PRAGMA user_version = 252`.

Create `go/internal/store/database_session_resume.go` (matching the structure of `database_session_create.go` and `database_session_restart.go`) providing:
- Typed constants and structs: `SessionResumePhase` (`repairing`, `checkout_published`, `post_running`), `SessionResumeOrigin` (`ordinary`, `parent`, `auto_suspended`), and `SessionResumeIntent` carrying `SessionID`, `OperationID`, `Phase`, `BindingEnvironmentID`, `Origin`, `ReopenedKept`, `Request` (`core.ResumeSessionRequest`), and `CheckoutSwapBootID` (`*string`).
- `AcceptSessionResumeIntent(intent SessionResumeIntent, grant func() bool) error`: runs in `TransactionImmediate` on the serialized database writer. Verifies the session still exists, is not archived or `Destroying`, and its current `environment_bindings.environment_id` equals `intent.BindingEnvironmentID`. If no row exists for `session_id`, checks `grant()` (rolling back with `core.OperationCancelled` if false) and inserts the row. If a row already exists with the exact same `operation_id` and `binding_environment_id`, verifies idempotently and succeeds without overwriting `phase`, `reopened_kept`, or `checkout_swap_boot_id`. If a row exists with a different `operation_id`, returns a conflict error.
- `LoadSessionResumeIntents() ([]SessionResumeIntent, error)` and `LoadSessionResumeIntent(sessionID string) (*SessionResumeIntent, error)` for bootstrap and per-pass verification.
- `RecordSessionResumeCheckoutSwapBoot(sessionID, operationID string, bootID *string) error`: updates `checkout_swap_boot_id` only for matching `(session_id, operation_id)` in phase `repairing`.
- `AdvanceSessionResumeIntentPostRunning(tx *Transaction, sessionID, operationID string) error` and `DeleteSessionResumeIntent(sessionID, operationID string) error` (plus `deleteSessionResumeIntentWith(tx *Transaction, sessionID string, operationID *string) error`): deletes or advances only matching `(session_id, operation_id)` when `operationID != nil`, or unconditionally for `session_id` when a superseding operation (`BeginSessionDestroy`, `AcceptResumedSession`) takes ownership.

Update existing transactional boundaries in `go/internal/store`:
- `ReopenKeptEnvironment` (`go/internal/store/database_environments.go:900-966`): accept an optional `*SessionResumeIntent` (with `ReopenedKept: true`, `BindingEnvironmentID: environment.ID` verified against `*bound`) and insert it inside the same `TransactionImmediate` before `grant()` and `tx.Commit()`. If `grant()` returns false, both the `Stopped -> Error` reopen and the Resume intent roll back atomically.
- `markSessionWorkerConnectedInWorkspaceTo` / `markSessionWorkerConnectedWith` (`go/internal/store/database_sessions.go:4580-4635`): accept optional resume-intent settlement parameters `(resumeOperationID *string, keepPostRunning bool)` so publishing `Running` (and rebinding the workspace) atomically either deletes `(session_id, operation_id)` or advances its `phase` to `'post_running'` in the exact same SQLite commit.
- `BeginSessionDestroy` (`go/internal/store/database_environments.go:1329-1352`) and `AcceptResumedSession` (in `go/internal/store/database_sessions.go`): delete any `session_resume_intents` row for `session_id` inside the same transaction so a superseding Destroy or full-restore transition never leaves a stale repair intent behind.

Add isolated store tests (in `go/internal/store/database_session_resume_test.go` and the existing migration fixture tests) verifying 251-to-252 forward migration, rejection by a reader checking `minimum_compatible_version < 252`, idempotent re-acceptance, atomic rollback on denied `grant`, atomic kept-reopen + intent commit, atomic settlement on `Running` publication and `BeginSessionDestroy`, and cascade delete on session removal.

### Milestone 2: Single Controller Acceptance Boundary and Replay-Safe Repairs (`go/internal/controller`)

Extend the resume execution options carried into `resumeSessionWithOriginUnderPermit` (`go/internal/controller/controller_resume_session.go`) with the durable operation context (`operationID`, `origin`, `hasPostRunningChildren`, and whether this pass is replaying an existing intent with `reopenedKept` / `checkoutSwapBootID`). Keep existing public signatures clean by extending the existing internal resume option struct rather than adding parallel entry points.

Collapse the five retained-environment early-accept sites at `controller_resume_session.go:412, 415, 459, 472, 478, 494` into one fallible helper `acceptRepair(...) error`:
- Called strictly AFTER all synchronous refusal and ownership checks for that branch and BEFORE the first `prep.Request` return, awaiting-Move settlement, or host/store repair side effect (preserving the ordering where an awaiting-reload Move must settle before continuing).
- Persists or verifies the `session_resume_intents` row via `store.AcceptSessionResumeIntent(intent, canAccept)` (where `canAccept` atomically checks that the lifecycle has not been cancelled and records that acceptance is durable before returning true). If `AcceptSessionResumeIntent` returns an error (including cancellation), return that error immediately WITHOUT calling `accept()` and WITHOUT starting work. Only after durable persistence succeeds does `acceptRepair` signal `accept()`.
- For a kept stopped environment (`controller_resume_session.go:287-327`), pass the intent directly into `store.ReopenKeptEnvironment` (with `ReopenedKept: true`), and signal `accept()` only after `ReopenKeptEnvironment` commits. When replaying an intent whose `ReopenedKept` is true (so the session is now in `Error` rather than `Stopped`), restore the committed-control state, in-place-only restriction, and single-lease staging without attempting a second `Stopped -> Error` reopen.
- Reclassify the exact bound retained environment under the permit on every pass. If the binding disappeared or changed to a different environment ID (for example after an out-of-band reclamation), refuse/fail cleanly rather than falling through to a fresh placement, destructive cleanup, or failed-create retry.
- Preserve existing in-place Move destination profile adoption (`controller_resume_repair.go:348-393`): do not reissue the original source profile after an in-place Move has already adopted its destination.

Fix the three replay/interruption hazards in the controller:
1. **Deterministic clear-queue command ID:** Derive one stable clear-queue command ID from `(sessionID, operationID)` and use it across live relay clear (`controller_resume_repair.go:429-448,572-585`) and checkout/offline restart clear (`controller_worker_restart.go:344-377,1397-1418,1508-1511`). The relay journal deduplicates by command ID (`core/relay_dispatch_machine.go:1303-1311`), so replaying after a handoff does not erase prompts submitted after the first clear took effect. Keep existing seed behavior when reconstructing a genuinely missing journal.
2. **Post-checkout pre-recovery boot-swap obligation:** Before publishing the restored checkout on disk when an existing live parent boot is still busy (`controller_resume_repair.go:2083-2117`), record that old boot's identity (its `operation_id` / launch-fence identity) via `store.RecordSessionResumeCheckoutSwapBoot(sessionID, operationID, &oldBootID)`. On replay (even though the checkout now exists on disk and classification sees `LiveWorker`), if `intent.CheckoutSwapBootID != nil`:
   - If the live worker still matches `*intent.CheckoutSwapBootID`, do NOT accept it as healthy or clear the recovery receipt; enter `restartWorkerAfterCheckoutRecovery` to finish waiting for that old boot to become idle and swap it under the existing swap admission.
   - If a replacement boot with a different identity is already live (or once the replacement boot is durably launched), clear `checkout_swap_boot_id` and reattach to the replacement.
   - In `restartParentAfterCheckoutRecoveryAttempt` (`controller_worker_restart.go:384`), replace the one-shot `UpgradeActivityUnlessDraining` refusal (which permanently aborts if a transient drain later lapses without shutdown) with admission that waits for the drain to lapse or close (or retries after lapse while holding no other upgrade activity), respecting daemon shutdown and user cancellation cleanly.
3. **Removed-container shutdown symmetry:** In `recoverRemovedResumeContainer` (`controller_container_upgrade.go:475-489`), apply the same shutdown/handoff interruption decision as `settleRepairFailure` (`controller_resume_repair.go:643-657`) so daemon handoff/shutdown does not overwrite `LastError` with a generic error, and ensure slow container recreation runs inside a resumable work boundary so handoff is never blocked for minutes.

Pass `resumeOperationID` and `keepPostRunning` into `markSessionWorkerConnectedInWorkspaceTo` so the `Running` transition atomically retires the intent or transitions it to `post_running`.

### Milestone 3: Outer Lifecycle Finalization, Cancellation Serialization, and Startup Recovery (`go/internal/daemon`)

In `go/internal/daemon/daemon_lifecycle.go` and `go/internal/daemon/daemon_resume.go`:
- Give every Resume lifecycle task a durable `operationID` from its lifecycle reference (reused across passes and across daemon restarts from the loaded `SessionResumeIntent.OperationID`).
- Track the active durable `resumeIntent` operation ID on the active lifecycle entry (mirroring `restartIntent` at `daemon_lifecycle.go:1350-1375`).
- Serialize user cancellation against first intent insertion: the `grant` callback passed into `AcceptSessionResumeIntent` / `ReopenKeptEnvironment` runs under the owner lock (or checks and latches `control` atomically) so a concurrent user cancel either wins before the row commits (preventing insertion and pass-2 recreation) or sees the committed row and retires it before acknowledging cancellation. Keep committed kept-reopen cancellation rules (`GrantCommit`) intact.
- At the outer `run` completion boundary in `daemon_lifecycle.go:1346-1435` (before `completeLifecycle` and result publication):
  - Determine whether a genuine handoff/shutdown stopped the repair while `resumeIntent` is still persisted (`!cancelled && !cancelledForFailure && !deadHostInterrupted && (stopped || shutdownCancel || handoffRefused)`, remembering that a person's cancel, real failure, Destroy preemption, or confirmed dead host always wins over later shutdown cleanup!).
  - When handed off with a live `resumeIntent`: set `handedOff = true`, KEEP the `session_resume_intents` row intact, and suppress spurious failure notices (preserving the existing `replacementResumeHandedOff` behavior for EC2 replacement).
  - When NOT handed off (genuine terminal failure, user cancel, or clean completion where `post_running` finished): delete `(session_id, operation_id)` from `session_resume_intents` before releasing lifecycle ownership so failed or cancelled work never replays on future restarts.
- Support `phase == SessionResumePhasePostRunning`: when a parent Resume has already published `Running` and moved drafts, a handoff during `daemon_resume.go:922-951,972-1040` replays ONLY the post-publication child fan-out and postlude (never re-running repair or `DiscardQueue`), then deletes `(session_id, operation_id)`.
- For `fromParent` (`ResumeWithParent`) children: each child whose own Resume was accepted owns its own `session_resume_intents` row. When recovering a child intent whose `ReopenedKept == true` (now in `Error`), do NOT apply the fresh `Stopped`-only eligibility gate (`daemon_resume.go:701-730`) and do NOT trigger a top-level parent fan-out from a child continuation. Leave unaccepted children to the parent's normal selection rules.

In `go/internal/daemon/daemon_process_run.go:821-913` (and a clean `recoverResumes` helper in `go/internal/daemon/daemon_resume.go`):
- Load `session_resume_intents` during bootstrap before competing lifecycle recovery, retained/startup cleanups, and HTTP API admission.
- Partition intents before launching recovery:
  - Skip sessions in `skipReplay` (adding them to `lifecycleOwned` as existing recovery does).
  - Retire stale intents cleanly (with a visible log/settled state, never failing daemon startup) if the session is archived, `Destroying`, `Closing`, `DestroyedWithDataLoss`, already `Running` with `phase == repairing` and no `checkout_swap_boot_id`, or whose environment binding no longer matches `binding_environment_id`.
  - **Dormant `AwaitsWorkerReload` Move coordination:** Before calling `recoverMoves` (`daemon_session_move.go:974-1032`), check whether any loaded `session_resume_intents` row pairs with an inactive `AwaitsWorkerReload` Move row for the same session. Exclude those paired dormant Move rows from `recoverMoves` so only the accepted Resume owns that session (running its existing awaiting-reload Move reconciliation and preserving Move queue holds) rather than launching two competing owners or dropping the Resume. Leave active cross-target Moves, active queue/fences, and `MayRetireAfterExplicitResume` rules untouched.
- Register every surviving Resume intent into `lifecycleOwned` and the daemon's lifecycle registry with its original join key (derived from the stored `Request` + `Origin`), already-settled acceptance watch, durable `OperationID`, and committed-control semantics when `ReopenedKept == true`. Do not wait for remote target I/O during bootstrap.

### Milestone 4: Falsification Tests and Validation (`go/internal/store`, `go/internal/controller`, `go/internal/daemon`)

Before applying edits, capture a reproduction test (`repro-unfixed.log`) demonstrating that on `origin/master` `d1c8a91598`, stopping a daemon right after an accepted `prep.Request` strands the retained-environment Resume in `Error` on the next daemon.

After implementation, add focused regression tests (extending the isolated latch harness in `go/internal/controller/controller_checkout_handoff_test.go:48-99,298-340` plus daemon startup recovery and store migration tests) covering every scenario:
1. Handoff immediately after accepted `prep.Request` (missing worker / retained repair): fast receipt and gate closure, second `RuntimeState` finishes to `Running` with the requested workspace, zero rows left on third startup.
2. Handoff during checkout recovery's busy-parent wait: old pre-recovery boot is still live after checkout publication -> second daemon does NOT blindly accept the old boot; once the old boot becomes idle it swaps to a replacement boot; second subtest verifies reattaching when the replacement boot was already launched with the same checkout receipt.
3. Handoff after worker boot launch before `Running` publication: second daemon settles to `Running` and retires the intent.
4. Deterministic clear-queue command ID: live relay accepts clear-queue, handoff interrupts before readiness, a newer prompt is queued before replay, replay preserves the newer prompt while completing Resume.
5. Lapsed upgrade drain during `restartWorkerAfterCheckoutRecovery`: transient drain lapses without shutdown -> repair resumes and finishes instead of stalling or failing permanently.
6. Cancellation races: user Cancel racing first intent insertion (row never committed, work stopped) and Cancel during pass two / between passes (row retired before ack, third startup does nothing).
7. Committed kept-target reopen (including a `ResumeWithParent` child reopened to `Error` and interrupted before `Running`, plus parent `post_running` child fan-out surviving handoff without rerunning repair/discard).
8. Destroy preemption: `BeginSessionDestroy` preempts/waits and atomically retires any `session_resume_intents` row; next startup does not replay Resume.
9. Dormant `AwaitsWorkerReload` Move paired with an accepted Resume intent: startup routes the pair to Resume reconciliation without launching two owners or losing Move queue holds.
10. Removed retained container (`recoverRemovedResumeContainer`): shutdown interruption preserves state without writing a generic `LastError` and replays on next daemon.
11. Isolated SQLite migration test (rev 251 -> 252) and older-daemon compatibility refusal test.

## Concrete Steps

Execute all Phase 1 work in a detached scratch worktree `../wt-3457-s4` based at freshly fetched `origin/master`, leaving all edits unstaged until parent line-by-line audit. Run all Go checks from the worktree root in the clean UTC environment (`env -u BASH_ENV -u GIT_CONFIG_COUNT -u GIT_CONFIG_PARAMETERS GIT_CONFIG_GLOBAL=/dev/null TZ=UTC` with `harness-git-*` stripped from `PATH` and `which git == /usr/bin/git`).

Fast validation commands:

    go/scripts/go-dev build ./...
    gofmt -l go/
    git diff --check
    env -u CGO_ENABLED GOOS=linux   go/scripts/go-dev vet ./...
    env -u CGO_ENABLED GOOS=darwin  go/scripts/go-dev vet ./...
    env -u CGO_ENABLED GOOS=windows go/scripts/go-dev vet ./...
    env -u CGO_ENABLED GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c -o /tmp/3457-s4-store.test.exe ./internal/store && rm -f /tmp/3457-s4-store.test.exe
    env -u CGO_ENABLED GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c -o /tmp/3457-s4-controller.test.exe ./internal/controller && rm -f /tmp/3457-s4-controller.test.exe
    env -u CGO_ENABLED GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c -o /tmp/3457-s4-daemon.test.exe ./internal/daemon && rm -f /tmp/3457-s4-daemon.test.exe
    go -C go/scripts/l10ncheck run . ../..
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 -run '<focused-regex>' ./internal/store ./internal/controller ./internal/daemon

Full non-race validation (Phase 2 only, run once in a single `subtle` worker with `-timeout=0` and no shell timeout):

    go/scripts/go-dev test -count=1 -timeout=0 ./internal/core ./internal/store ./internal/controller ./internal/daemon ./internal/l10n

## Validation and Acceptance

Acceptance requires all of the following observable outcomes:
- The unfixed reproduction test fails on pristine `origin/master` because the second daemon leaves the session in `Error` after handoff during `prep.Request`, and passes after the change with the session reaching `Running` and `session_resume_intents` empty.
- All 11 falsification test scenarios above pass in both non-race and `-race` modes with zero `t.Skip` additions.
- Forward migration from revision 251 to revision 252 succeeds on an isolated SQLite fixture, `PRAGMA user_version` is 252, `schema_compatibility.minimum_compatible_version` is 252, and an older-version compatibility check rejects the migrated database.
- `go-dev build ./...`, 3-OS `go-dev vet ./...`, Windows amd64 `test -c` for touched packages, scoped `golangci-lint` (0 issues), check-only `l10ncheck`, and full non-race suites (`core`, `store`, `controller`, `daemon`, `l10n`) all pass with zero failures and zero new skips.

## Idempotence and Recovery

Every SQLite migration statement uses `IF NOT EXISTS` inside `BEGIN IMMEDIATE` and updates `schema_migrations`, `schema_compatibility`, and `PRAGMA user_version` atomically. `AcceptSessionResumeIntent` is idempotent for identical `(session_id, operation_id, binding_environment_id)` across repeated passes and daemon restarts. Every retirement deletes strictly by `(session_id, operation_id)` except superseding terminal transitions (`BeginSessionDestroy`, `AcceptResumedSession`, and `ON DELETE CASCADE`), so a stale goroutine from an earlier pass can never delete a newer operation's row. If Phase 1 fails mid-way, discarding `../wt-3457-s4` leaves the main checkout untouched.

## Artifacts and Notes

Phase 1 evidence is stored under the orchestrator's report directory in `s4/`:
- `s4/repro-unfixed.log`: unfixed failure demonstrating dropped accepted repair across daemon handoff.
- `s4/audit.md`: exact file:line map of all changed symbols, schema/migration verification, invariants and edge cases, validation table, and exact draft commit message ending `Fixes #3457`.
- `s4/prototype.patch`: complete unstaged diff against `origin/master` (excluding `mise.lock` and any `*.test*` binaries), verified with `git apply --check`.

## Interfaces and Dependencies

In `go/internal/store/database.go`:

    const resumeIntentRevision int64 = rollbackReasonRevision + 1
    const schemaVersion int64 = resumeIntentRevision

In `go/internal/store/database_session_resume.go`:

    type SessionResumePhase string

    const (
        SessionResumePhaseRepairing   SessionResumePhase = "repairing"
        SessionResumePhaseCheckoutPublished SessionResumePhase = "checkout_published"
        SessionResumePhasePostRunning SessionResumePhase = "post_running"
    )

    type SessionResumeOrigin string

    const (
        SessionResumeOriginOrdinary      SessionResumeOrigin = "ordinary"
        SessionResumeOriginParent        SessionResumeOrigin = "parent"
        SessionResumeOriginAutoSuspended SessionResumeOrigin = "auto_suspended"
    )

    type SessionResumeIntent struct {
        SessionID            string
        OperationID          string
        Phase                SessionResumePhase
        BindingEnvironmentID string
        Origin               SessionResumeOrigin
        ReopenedKept         bool
        Request              core.ResumeSessionRequest
        CheckoutSwapBootID   *string
    }

    func AcceptSessionResumeIntent(intent SessionResumeIntent, grant func() bool) error
    func LoadSessionResumeIntents() ([]SessionResumeIntent, error)
    func LoadSessionResumeIntent(sessionID string) (*SessionResumeIntent, error)
    func RecordSessionResumeCheckoutSwapBoot(sessionID, operationID string, bootID *string) error
    func DeleteSessionResumeIntent(sessionID, operationID string) error

In `go/internal/store/database_environments.go`:

    func ReopenKeptEnvironment(session *core.SessionRecord, resumeIntent *SessionResumeIntent, grant func() bool) error

In `go/internal/controller/controller_resume_session.go`:

    // Single fallible acceptance boundary for retained-environment repairs,
    // replacing the five scattered early accept() calls in
    // resumeSessionWithOriginUnderPermit.
    acceptRepair := func(...) error

In `go/internal/daemon/daemon_resume.go`:

    func (r *RuntimeState) recoverResumes(ctx context.Context, intents []store.SessionResumeIntent, moveOperations []core.MoveOperation, skipReplay map[string]struct{}) (recoveredResumes, error)

## Revision Note

- 2026-12-29: Initial ExecPlan authored by the parent orchestrator after read-only reconnaissance and blind oracle consultation on `origin/master` `d1c8a91598`.
