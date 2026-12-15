# Retire parked sessions when their configured host is removed

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

After `mj ec2 destroy` (or a manual edit to `config.toml`) removes a remote host from configuration, Mjolnir should stop trying to auto-suspend parked sub-agent sessions left on that host and should quietly retire them to `lost`, without generating failure cards, browser-feed clutter, notice floods, or duplicate parent finish reports, and without risking automatic deletion of their records or recovery copies if the host name is later reused. Live configured hosts continue auto-suspending normally, and the user can manually remove existing historical rows with `mj destroy --session <id>`.

After this change, removing a remote host from `config.toml` causes the daemon's existing removed-host watcher to retire parked children on that host to dismissed `lost` (`SessionAttentionInactive`) with `Session target was removed from configuration`, protects those retired records from startup tombstone deletion even if the machine name or SSH host is re-added later, and causes the idle-parked auto-suspend sweeper to skip any unconfigured placement on startup and across config refreshes. Focused store and daemon tests verify all of these behaviors directly.

## Progress

- [x] (2026-12-15 16:02Z) Audited daemon restart logs and inventoried the two destroyed EC2 hosts (`ec2-m8id16-d` and `ec2-p4-meas`: 521 parked child rows, 50 distinct owners failing idle auto-suspend).
- [x] (2026-12-15 17:30Z) Replaced the initial Spot-fencing and `mj ec2 reconcile` design with the minimal removed-host watcher extension after the owner confirmed manual cleanup of existing historical sessions is acceptable.
- [x] (2026-12-15 17:52Z) Completed two-oracle review and incorporated all three accepted safeguards (atomic failure-dismissal receipt, startup `discardLostSession` guard against host-name reuse, and explicit `includeParked` scoping) per owner decision.
- [x] (2026-12-15 18:05Z) Synchronized master, claimed #2097, and implemented the scoped store transition, removed-host watcher, lost-session retention and idle checks.
- [x] (2026-12-15 18:05Z) Added store and daemon regressions. Focused tests, logfmt tests and module-wide lint passed.
- [x] (2026-12-15 18:09Z) Cross-platform vet and targeted race tests passed. Review identified repeated work while a parked session waits for Move recovery. Added a committed Move check at selection and verified that deleting the Move alone resumes observation.
- [x] (2026-12-15 18:16Z) Verified that automatic cleanup of a lost parent preserves its children before and after retirement, including after machine name reuse.
- [x] (2026-12-15 18:20Z) Removed automatic cascading destruction. Startup considers lost children first and retains any parent with surviving children.
- [x] (2026-12-15 18:25Z) Verified that deleting the last child of a lost parent triggers another cleanup attempt without a daemon restart.
- [x] (2026-12-15 20:45Z) Verified that a malformed recent-launch preferences file cannot prevent cleanup after physical loss or deletion of the last child.
- [x] (2026-12-15 20:50Z) Distinguished physical loss from configuration removal in the existing failure facts for lost sessions, including explicit Resume.

## Surprises & Discoveries

- Automatic discard previously called `stopSubagents` before the parent’s final teardown check. A host could disappear while the daemon probed the parent’s clone. Removing the cascade allows each child to pass its own retention checks. Explicit destroy is unchanged.

- Windows preparation starts before lifecycle admission in `startSuspendSessionOriginEpisode`. The sweeper rechecks eligibility there as well as after admission. The final check holds the same configuration lock as the watcher until the idle intent commits.

- Observation: Mjolnir already has an automatic daemon mechanism that detects hosts removed from `config.toml` and transitions affected sessions without auto-deleting them in that call.
  Evidence: `RuntimeState.removedHostObservations` in `go/internal/daemon/daemon_snapshot.go` (lines 57-76) runs on startup and every config refresh via `enqueueRemovedHosts` in `go/internal/daemon/daemon_process_refresher.go` (lines 130-132, 435). It uses `controller.PlacementNoLongerConfigured`, rechecks `controller.RemovedPlacementLoss` under `core.ConfigLoadLocked`, and transitions `running` and `disconnected` sessions while skipping `parked`.

- Observation: Every subsequent daemon startup sweeps all `SessionStateLost` rows through `discardLostSession`, which skips a row only while `PlacementNoLongerConfigured` stays true.
  Evidence: `tombstoneSessionIDs` (`go/internal/daemon/daemon_process.go`, lines 487-495) feeds every `lost` session to `discardLostSession` (`go/internal/daemon/daemon_resume.go`, lines 847-928). If a user recreates a machine with the same `MachineID` or SSH host later, `PlacementNoLongerConfigured` becomes false and the next startup would probe owned clones over SSH and call `tearDownStoppedSession`, potentially deleting records, checkpoints, and mirrors or spamming per-row failure notices. Because config-retired parked rows set `subagent_sessions.parked_host_loss_suppressed = 1` while retaining `Target != nil` (whereas Spot-fenced parked rows clear `Target = nil`), guarding `discardLostSession` and `lifecycleKindDestroyStopped` on `store.LostSessionBlocksDiscard(session.ID)` closes this deletion trap without altering Spot fencing or explicit `mj destroy`.

- Observation: Transitioning a parked child to `lost` without dismissing its recorded failure turns it into a Failed-attention session (`NeedsPerson = true`), creating TUI failure cards and pulling it into the browser feed.
  Evidence: `core.FailureIdentityOf` (`go/internal/core/attention.go`, lines 236-243) flags every `lost` record; `daemon_attention.go` (lines 709-722) maps undismissed failures to `SessionAttentionFailed` and dismissed inactive records to `SessionAttentionInactive`; `tui/notifications_pane.go` (lines 835-848) creates Priority failure cards for unmuted Failed sessions, and `server/server_viewer_wire.go` (lines 139-186) includes `Failed + NeedsPerson` rows in the browser feed. Writing `dismissed_failure_json` with the post-trigger `failure_generation` inside the same SQL transaction (after the `clear_dismissed_failure` trigger in `baseline.sql` lines 881-886 runs on `UPDATE OF state, last_error`) makes retired parked children immediately `SessionAttentionInactive`, with zero cards and zero browser-feed inclusion. Note that `wiretypes/runtime_feed.go` (line 443) still includes unarchived `lost` children in the TUI wire projection as inactive rows until manually destroyed.

- Observation: The schema and delegation finish-delivery gate already support suppressing duplicate parent finish reports when a parked child transitions to `lost`.
  Evidence: `subagent_sessions.parked_host_loss_suppressed` and trigger `clear_parked_host_loss_suppression` exist in `go/internal/store/database_schema.go` (lines 6041-6062). In `go/internal/store/database_delegation.go` (lines 751-765), `needsEc2Gate` is true for any `SessionStateLost` child regardless of whether Spot replacement ran, and `core.Ec2ShouldDeliverChildFinish` blocks delivery whenever `ParkedSuppressed` is true on a `lost` child.

- Observation: Parked children can have published mirrors (306 of the 521 historical rows do), and `hasCheckpointWith` (`go/internal/store/database_session_mirrors.go`, lines 293-296) treats a published mirror as a checkpoint.
  Evidence: Without special-casing `parked` to `lost`, parked children with mirrors would transition to `error` instead of `lost` (diverging from `core.Ec2FenceMemberDecision` in `go/internal/core/state_ec2_replace_machine.go`, lines 354-356).

- Observation: `spawnIdleParkedOrchestratorSuspender` runs `launchSweep` immediately at tick 0 on daemon startup, racing concurrently with startup `enqueueRemovedHosts`, and an owner with parked borrowers can become eligible for idle suspend if its borrowers retire to `lost` before the owner does.
  Evidence: `go/internal/daemon/daemon_idle_parked_suspend.go` (lines 59-68) and `go/internal/daemon/daemon_close.go` (lines 795-805, 1004-1018). Checking `PlacementNoLongerConfigured` in `launchSweep`, on admitted idle-parked entry, and on the refreshed controller just before saving the idle intent closes all three windows.

- Observation: `mj destroy --session <id>` acknowledges acceptance asynchronously, cascades across all logical descendants (not environment peers), and borrowers with unreclaimed environment worker rows can still attempt one SSH `StopWorker` call before the removed-placement fallback.
  Evidence: `go/internal/cli/api_commands.go` (lines 3372-3395), `go/internal/daemon/daemon_resume.go` (lines 1435-1562), and `go/internal/controller/controller_environment.go` (lines 568-601). Also, `PlacementNoLongerConfigured` returns false if `session.MachineID == nil` (`controller_environment.go`, line 923), so any legacy historical rows with nil `machine_id` must be verified during manual cleanup.

## Decision Log

- On 2026-12-15 review identified a race between the last subtree inspection and child destruction. Automatic discard now acts on leaves only. Startup selects only leaves. In `go/internal/daemon/daemon_owner.go`, `recordsChanged` queues a lost parent when its last child disappears. Physical loss uses the same queue. The existing one-second background timer takes the pending set and starts supervised cleanup tasks. This separates cleanup from the target refresher, which also reads recent-launch preferences and can stop a refresh on a preferences error. The startup sweep reconstructs eligible work after a restart.

- On 2026-12-15 the implementation used a single optional extra source state in the shared transaction. Only the removed-host watcher adds parked, only explicit resumption adds error, and the two permissions cannot be combined. The existing database writer connection owns the transaction.

- Decision: Extend the existing removed-host watcher (`removedHostObservations` -> `persistRemovedHost`) to retire `parked` sessions to `lost`, plus skip `PlacementNoLongerConfigured` in the idle-parked auto-suspend sweeper, instead of building EC2 destroy tombstones, generalizing Spot-replacement fencing, or adding `mj ec2 reconcile`.
  Rationale: The owner confirmed manual cleanup of existing historical sessions is acceptable and asked for the simplest clean fix. Reusing the removed-host watcher avoids duplicating the ~500-line Spot replacement CAS fencing machine and handles both `mj ec2 destroy` and manually removed non-EC2 SSH hosts.
  Date/Author: 2026-12-15 / Neon (per owner direction)

- Decision: Incorporate all three Oracle-review safeguards into this plan before implementation: (1) write `dismissed_failure_json` atomically in the same transaction so retired parked children are `SessionAttentionInactive` (no failure cards or browser-feed clutter), (2) guard `discardLostSession` and `lifecycleKindDestroyStopped` so `lost` parked rows with retained targets and `parked_host_loss_suppressed = 1` are never auto-deleted if a host name or IP is later reused, and (3) scope parked retirement to an explicit `includeParked` path (`store.MarkRemovedHostSessionMissingIfCurrent`) called only from `persistRemovedHost`, plus defer unresolved Moves and call `pruneChildMailboxAfterStateWith`.
  Rationale: Both independent oracles identified the host-name-reuse deletion path and the Failed-attention card flood as real defects in the unguarded 30-line draft. Adding these safeguards adds roughly 25 lines, requires zero schema migrations, keeps physical-loss discard and explicit target-loss paths untouched by construction, and leaves Spot fencing's `Target == nil` behavior unchanged. The owner explicitly selected this option in decision `dec_62fa6c87bc16c74095487d895e099900`.
  Date/Author: 2026-12-15 / Owner decision `dec_62fa6c87bc16c74095487d895e099900`

- Decision: Leave retry backoff in `daemon_idle_parked_suspend.go` unchanged, leave `SessionStateClosing` startup recovery (`suspendInvocationRecovery`) unchanged, and keep issue #2097 open until verified on real auto-suspend logs after deployment.
  Rationale: Transient SSH outages on configured hosts should keep existing backoff; an already-durable `Closing` recovery owns its own rollback path and must not be turned into `idleSkipped`.
  Date/Author: 2026-12-15 / Codex & Neon

- Decision: Accept three bounded trade-offs in exchange for avoiding durable EC2 tombstones and group-atomic environment reclamation: (1) destroying a host while the daemon is stopped (or within a 500 ms refresh window) and immediately recreating a new host with the exact same machine name or SSH host is not detected by `PlacementNoLongerConfigured`; (2) environment rows and `Target` remain bound to the `lost` session until explicit `mj destroy` (which requires `Target != nil` so `RemovedPlacementLoss` can skip owner remote teardown); (3) a parked borrower of a still-connected owner on a manually unconfigured host has no independent worker-attachment check and would retire if its machine is removed from `config.toml`.
  Rationale: Keeping `Target` preserves `RemovedPlacementLoss` for manual `mj destroy` and avoids rewriting environment fencing; normal `mj ec2 destroy` removes the host while the daemon is running.
  Date/Author: 2026-12-15 / Neon (refined after Oracle review)

## Outcomes & Retrospective

The isolated daemon test exercised a shared SSH Podman environment. The parked owner and borrower became inactive without notices, and startup cleanup preserved their records and published mirror after machine name reuse. The store tests verified dismissal, finish suppression, oracle settlement and Move deferral. The full store and logfmt suites passed. The daemon suite exposed an unrelated AWS helper fixture failure, reproduced on unchanged master. Sharing the test fixture with the daemon binary fixed the failing test. Existing live sessions were left untouched. Verify the impact on live retry logs after deployment before closing #2097.

## Context and Orientation

A "parked" child session (`core.SessionStateParked`, stored as `"parked"`) is a sub-agent whose turn finished and whose parent already received its report; its worker process has stopped, while its remote workspace (`Target`, `TargetRuntime`, and an `environments` binding) stays allocated so a later `send_message` from the parent can unpark it. Multiple parked children can share one environment (one owner plus zero or more borrowers); both owners and borrowers store the same remote `TargetLocator` (such as `TargetLocatorSshPodman` or `TargetLocatorSshBare`) and `MachineID`.

The idle-parked auto-suspend sweeper lives in `go/internal/daemon/daemon_idle_parked_suspend.go`. Immediately at daemon startup and every five minutes thereafter, `launchSweep` scans active records in `snapshot.indexes.active`, picks parked sub-agent environment owners older than 24 hours, and calls `RuntimeState.startIdleParkedSuspend` in `go/internal/daemon/daemon_close.go` (line 580), which admits the suspend in `suspendOriginWork` (lines 753-816) and persists the idle intent in `SaveIdleParkedSuspensionIntentWithCommit` (lines 1004-1019). When the remote host is gone (for example after `mj ec2 destroy` deleted the machine from `config.toml` and removed its SSH key directory), suspension fails, the session stays `parked`, and the sweeper retries using an in-memory backoff map that resets on every daemon restart.

Separately, Mjolnir detects hosts removed from `config.toml` through `controller.PlacementNoLongerConfigured` (`go/internal/controller/controller_environment.go`, lines 922-963) and `controller.RemovedPlacementLoss` (lines 1401-1416). That predicate returns true only when the session has a non-local `MachineID` and a remote `TargetLocator`, no machine with that `MachineID` exists in `config.Machines`, and no remaining SSH machine in `config.Machines` shares the recorded SSH host (so renaming a machine in `config.toml` does not falsely trigger loss). On startup and every 500 ms config refresh, `go/internal/daemon/daemon_process_refresher.go` (lines 130-132, 435) calls `enqueueRemovedHosts` (`go/internal/daemon/daemon_process.go`, lines 807-812), which polls `RuntimeState.removedHostObservations` (`go/internal/daemon/daemon_snapshot.go`, lines 57-76) and runs `RuntimeState.persistRemovedHost` (`go/internal/daemon/daemon_snapshot.go`, lines 199-298).

`persistRemovedHost` acquires the session's foreground gate (`TryEnterForeground`), verifies no worker is attached (`lossAffectedWorkerIsAttached`), reloads `config.toml` under `core.ConfigLoadLocked`, re-verifies `controller.RemovedPlacementLoss` against the durable session row, and transitions the session in SQLite. Currently, both `removedHostObservations` and `markSessionTargetMissingIfCurrentWithErrorTo` (`go/internal/store/database_sessions.go`, lines 3219-3284) match only `running` and `disconnected`, leaving `parked` children behind. Once a parked child transitions to `lost`, `StateState.CanSuspendOwnedChild` (`go/internal/core/state.go`, lines 4591-4597) returns false, so parent suspend cascades (`suspendOwnedChildren` in `go/internal/daemon/daemon_close.go`, lines 1302-1335, which previously attempted dead parked children and pushed a parent notice on failure) skip the retired child cleanly.

On every daemon startup, `tombstoneSessionIDs` (`go/internal/daemon/daemon_process.go`, lines 487-495) also collects all `lost` sessions and passes each one to `RuntimeState.discardLostSession` (`go/internal/daemon/daemon_resume.go`, lines 847-928), which skips cleanup while `PlacementNoLongerConfigured` is true and otherwise calls `tearDownStoppedSession` (`lifecycleKindDestroyStopped`, lines 1166-1174). Extending that keep-check to cover config-retired parked rows (`session.Target != nil && parked_host_loss_suppressed`) prevents host-name reuse from triggering automatic deletion of retired records or mirrors.

## Plan of Work

### 1. Store transition

In `go/internal/store/database_sessions.go`, route the existing missing-target entry points and `MarkRemovedHostSessionMissingIfCurrent` through `submitTargetMissing`. In `markSessionTargetMissingWith`, check the observed revision and eligible states under an immediate transaction. Defer container upgrades and unresolved Moves. Running and disconnected sessions with recovery copies still become errors. A parked child always becomes lost and keeps its placement and recovery copies.

Call `suppressParkedHostLossWith` before commit to set the existing suppression flag, dismiss the failure using the post-trigger generation via `dismissRecordedFailureWith`, and prune child mailbox state. Keep recipient settlement and API event recording. Use `LostSessionBlocksDiscard` to check whether a session has children or retains both its suppression flag and a target.

### 2. Host observation and startup cleanup

In `go/internal/daemon/daemon_snapshot.go`, include parked records in `removedHostObservations`. Skip parked sessions with unresolved Moves in the committed snapshot on each refresh to avoid repeated write attempts. After admission, attachment inspection and locked configuration recheck, use the removed-host store entry point. Log retirement once instead of pushing a notice for a parked child. Physical loss remains separate.

Record `target_missing` for definitive worker or EC2 evidence and `host_removed` for configuration removal in the same transaction as the loss. Startup and last-child deletion require positive evidence for a lost session retaining a remote target. Older remote losses without that evidence stay available for manual cleanup. Both paths select only leaves. Process pending cleanup on the background policy timer independently of recent-launch preferences.

In `go/internal/daemon/daemon_resume.go`, apply `shouldKeepLostSession` before attachment inspection, clone probing and automatic teardown. Preserve any removed placement and any retired child with a target and suppression flag. Spot fencing clears the target. Explicit destroy uses a separate lifecycle kind.

### 3. Idle suspension

In `go/internal/daemon/daemon_idle_parked_suspend.go` and `daemon_close.go`, reuse `idleParkedPlacementEligible` at selection, before Windows preparation, after admission and before the durable intent. Hold `core.ConfigLoadLocked` through the intent write so cooperating host removals cannot interleave. Return `store.ErrIdleParkedNotEligible` to skip quietly. Leave recovery of existing closing intents unchanged.

### 4. Add focused regression tests

Extend existing test suites rather than building a separate test harness:

- Store test in `go/internal/store` (alongside existing target-missing and delegation tests): verify `MarkRemovedHostSessionMissingIfCurrent` transitions a `parked` sub-agent (both with and without a published mirror or legacy checkpoint) to `SessionStateLost`, sets `parked_host_loss_suppressed = 1`, writes `dismissed_failure_json` matching the post-trigger `failure_generation`, preserves checkpoints/mirrors, suppresses duplicate finish delivery in `store.EnqueueSubagentReportsWithLocallyReported`, settles queued oracle-pool loss via `pruneChildMailboxAfterStateWith`, defers when an unresolved Move exists, and leaves `MarkSessionTargetMissingIfCurrent` (`includeParked = false`) refusing to transition `parked` rows while still transitioning `running` + checkpoint to `SessionStateError`.
- Removed-host daemon test extending `TestRemovedHostObservationPreservesCheckpointAsError` in `go/internal/daemon/daemon_resume_test.go` (lines 1564+): park an owner (with a published mirror) and a borrower on a removed SSH machine, run `enqueueRemovedHosts`, and verify: (a) both transition to `lost` with `parked_host_loss_suppressed = 1`, (b) `Metadata.SessionAttention` for both children is `SessionAttentionInactive` (not `Failed`) and neither gets a surface notice, (c) re-adding the same machine ID in `config.toml` and calling `discardLostSession` leaves both records and the mirror intact with zero teardown or SSH probe, (d) a renamed machine sharing the same SSH host stays `parked`, and (e) a live control session on a configured machine is unaffected.
- Idle-parked sweeper test in `go/internal/daemon/daemon_idle_parked_suspend_test.go` (adapting the pattern around lines 1734-1789): park an idle owner with explicit non-local `MachineID` on a removed machine and verify tick-0 sweep performs zero suspend attempts, zero parent blocked notices, and zero retry entries; also test removing the machine at `suspendPreparedTestHook` between sweep selection and admission and verify clean `idleSkipped`, while keeping configured, renamed, and temporarily unreachable hosts retrying normally.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/ac39e9a2ea85587941802a484f906741`).

First synchronize with `origin/master` before editing code, implement the edits above, and run focused tests with `-count=1`:

    go/scripts/go-dev test -count=1 ./internal/store ./internal/daemon -run 'RemovedHostObservation|MarkSessionTargetMissing|MarkRemovedHostSessionMissing|IdleParked|AutoSuspend|MissingTarget|LateMissingWorkspace|SessionMirrorLoss|DiscardingALost|Ec2DelegationFinish|DismissRecorded'

Run cross-platform vet and logfmt checks:

    (cd go && GOOS=darwin go vet ./internal/store ./internal/daemon)
    (cd go && GOOS=windows go vet ./internal/store ./internal/daemon)
    go/scripts/go-dev test -count=1 ./internal/logfmt
    (cd go && golangci-lint run ./...)

Expect all targeted tests, cross-OS vets, logfmt checks, and linter runs to pass cleanly.

For manual cleanup of the existing historical sessions on the live instance (performed separately if and when the owner authorizes or runs it): first inventory the stale rows' `machine_id` (checking whether any have `machine_id IS NULL`), logical descendant closures, and environment memberships so only wholly approved stale subtrees are targeted; run `mj destroy --session <id>` without overlapping requests; and verify completion and remaining rows afterward (`mj destroy` accepts asynchronously, cascades logical descendants, and borrowers with unreclaimed worker rows may still attempt one SSH `StopWorker` before loss fallback). Destroying the 521 existing rows before restarting onto the new build also avoids a one-time startup burst of concurrent `enqueueRemovedHosts` tasks, though any leftover rows with non-null `machine_id` on unconfigured hosts will retire quietly to dismissed `lost`.

## Validation and Acceptance

Before the code edits, the new removed-host parked test fails because `removedHostObservations` ignores `SessionStateParked`; the new idle-parked sweeper test fails because `launchSweep` attempts to suspend the parked owner on the unconfigured host.

After the code edits:

1. `go/scripts/go-dev test -count=1 ./internal/store ./internal/daemon -run 'RemovedHostObservation|MarkSessionTargetMissing|MarkRemovedHostSessionMissing|IdleParked|AutoSuspend|MissingTarget|LateMissingWorkspace|SessionMirrorLoss|DiscardingALost|Ec2DelegationFinish|DismissRecorded'` passes, including all new regressions.
2. Parked sub-agents (owners and borrowers, with or without published mirrors or checkpoints) on a removed remote host transition to `lost` with `last_error = "Session target was removed from configuration"`, `parked_host_loss_suppressed = 1`, `dismissed_failure_json` matching the post-trigger `failure_generation` (`SessionAttentionInactive` — zero TUI failure cards, zero browser-feed inclusion, zero surface notices), one INFO log line per retired session, preserved history and recovery copies, and no duplicate finish report delivered via `EnqueueSubagentReportsWithLocallyReported`.
3. Re-adding the removed machine name or SSH host in `config.toml` and running `discardLostSession` on startup leaves retired parked rows and their mirrors untouched (no SSH probe, no record deletion, no failure notice).
4. The idle-parked sweeper issues zero suspend attempts and zero SSH calls for unconfigured remote hosts when removal is observed before fresh admission or intent commit (including tick 0 on startup and removal during preparation), while configured hosts (including temporarily unreachable ones and renamed machines sharing the same SSH host) remain `parked` and retain normal auto-suspend retry/backoff behavior.
5. `StateState.CanSuspendOwnedChild` returns false for retired `lost` children, so parent suspend cascades skip them cleanly.

## Idempotence and Recovery

Every edit is idempotent and crash-safe. `removedHostObservations` scans current durable state on every startup and 500 ms refresh; if the daemon stops midway through retiring parked sessions on a removed host, the next startup observes only the remaining `parked` rows. `MarkRemovedHostSessionMissingIfCurrent` uses optimistic locking on `updated_at` and defers unresolved Moves, so repeated calls or concurrent unparks cannot overwrite newer transitions. `shouldKeepLostSession` prevents startup tombstone sweeps from automatically deleting config-retired parked rows even if a host name is later reused; explicit `mj destroy --session <id>` remains the sole deletion path.

## Artifacts and Notes

Baseline from the December 15 daemon restart audit (UTC, through 15:59:49):

    49 distinct failing parked owners on ec2-m8id16-d
     1 distinct failing parked owner on ec2-p4-meas
   521 total parked child records across both destroyed hosts (109 owners, 412 borrowers; 306 with published mirrors)

## Interfaces and Dependencies

No new packages, CLI commands, RPC endpoints, database migrations, or external dependencies are required. This plan adds two small store helpers and reuses existing primitives:

In `go/internal/store/database_sessions.go`:

    func MarkRemovedHostSessionMissingIfCurrent(sessionID string, detail string, updatedAt string, observedUpdatedAt string) (core.SessionState, bool, error)
    func LostSessionBlocksDiscard(id string) (bool, error)

In `go/internal/daemon/daemon_resume.go`:

    func shouldKeepLostSession(loaded *controller.Controller, sessionID string) (bool, error)

Existing primitives reused:

- `controller.PlacementNoLongerConfigured` and `controller.RemovedPlacementLoss` in `go/internal/controller/controller_environment.go`.
- Existing columns `subagent_sessions.parked_host_loss_suppressed` (with trigger `clear_parked_host_loss_suppression`) and `sessions.dismissed_failure_json` / `failure_generation` (with trigger `clear_dismissed_failure`) and `core.FailureIdentity` in `go/internal/core/attention.go`.
- `store.pruneChildMailboxAfterStateWith` in `go/internal/store/database_mailbox.go` and `store.loadMoveOperationWith` in `go/internal/store/database_session_move.go`.
- `RuntimeState.removedHostObservations`, `RuntimeState.persistRemovedHost`, `RuntimeState.discardLostSession`, `idleParkedSuspender.launchSweep`, and `RuntimeState.suspendOriginWork` in `go/internal/daemon`.

Revision note (2026-12-15, v2): Replaced the initial Spot-fencing tombstone and `mj ec2 reconcile` plan with the minimal removed-host watcher extension and idle-sweeper guard after the owner confirmed manual cleanup of existing historical sessions is acceptable.

Revision note (2026-12-15, v3): Incorporated Oracle review findings per owner decision `dec_62fa6c87bc16c74095487d895e099900`: added atomic `dismissed_failure_json` writes so retired parked children become `SessionAttentionInactive` with zero failure cards or browser-feed clutter; added `shouldKeepLostSession` (`Target != nil && parked_host_loss_suppressed`) across `discardLostSession` and `tearDownStoppedSession` to prevent host-name reuse from auto-deleting retired parked rows/mirrors; scoped parked writes to `store.MarkRemovedHostSessionMissingIfCurrent` with unresolved-Move deferral and `pruneChildMailboxAfterStateWith`; added pre-intent `PlacementNoLongerConfigured` recheck in `daemon_close.go`; and corrected delegation helper, parent-cascade, and manual `mj destroy` details.

Revision note (2026-12-15, v4). Updated milestones and results to reflect the implemented transaction, configuration locking, and regression tests.
