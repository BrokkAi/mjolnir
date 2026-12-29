# Durable Rollback Decisions for Suspend, Close, and Cross-Target Move

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository keeps its ExecPlan rules in `.agents/PLANS.md`. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When a Mjolnir daemon stops a running or parked session to suspend, close, or move it across targets, a refusal or cancellation can require rolling back and restoring the original worker. Today, that rollback decision is written to a target-side JSON file (`suspend-restart.json`), sometimes without holding daemon upgrade admission (during yielded stop polling), and is skipped for parked sessions or written before the session is marked `Closing`. If the daemon restarts or hands off during the rollback window, or if a target read or stop wait fails on a pinned Move recovery, the replacement daemon can forget the first rollback reason, advance into capture/publication, leave the source stopped, or publish a terminal Move failure beside an unsettled `Closing` session.

After this change, SQLite is the single authoritative owner of every rollback decision: `sessions.closing_consent` owns ordinary Suspend/Close rollbacks (with a breaking schema revision 250 so older builds cannot erase the reason field), and active cross-target `MoveOperation.Error` paired with durable `Closing` state owns cross-target Move source-capture rollbacks. Every rollback decision is persisted once while holding daemon upgrade admission, before yielding for stop waits, probes, or barrier cleanup, and remains discoverable and retryable through one shared predicate until the source session is durably restored. Production code stops writing `suspend-restart.json`, while keeping matched legacy reads and cleanup so an in-flight pre-upgrade rollback still settles cleanly. A developer can observe the change by running the new migration, controller, and Move recovery tests, which fail before the change and pass after.

## Progress

- [x] (2026-12-28 22:59Z) Completed read-only reconnaissance across schema, `closing_consent`, `suspend-restart.json`, rollback entries, Move recovery/finalization, and ordinary close settlement (`s3/unified-recon.md`).
- [x] (2026-12-28 23:16Z) Reproduced five failures against revision 246, including the pre-Closing relay refusal, failed source cut and pinned legacy veto.
- [x] (2026-12-29 00:22Z) Phase 1: Prototyped schema revision 247, admission-safe durable rollback writers/readers, unified `MoveAwaitsSourceStopReconciliation`, copy-before-save cut fixes, legacy `suspend-restart.json` writer retirement (keeping matched legacy reader + cleanup), and focused regression tests in `../wt-3457-s3`.
- [x] (2026-12-29 00:22Z) Phase 1 validation: Verified red-before-fix (`repro-unfixed.log`), green-after-fix, build, `gofmt`, 3-OS `vet`, scoped `golangci-lint`, check-only `l10ncheck`, and focused `-race` suites with zero skips; hand back for parent audit.
- [x] (2026-12-29 00:42Z) Addressed the audit of pre-Closing refusals and stale parked identity, then reran static checks, Windows test compilation and the controller race suite.
- [x] (2026-12-29) Rebased onto `origin/master` 2f0216cde2. Upstream took revision 247 for `decisionArtifactsRevision`, so `rollbackReasonRevision` is now 248 and its migration runs after the decision-artifacts migration.
- [x] (2026-12-29) Merged `origin/master` 75ca033070. Upstream took compatible revisions 248 (`pendingFormRevision`) and 249 (`finishReportIndexRevision`), so `rollbackReasonRevision` is now 250 and its migration runs last.
- [ ] Phase 2: Commit on clean `master` (`Refs #3457` or `Fixes #3457` per remaining scope of #3457), pass before-push code review and full non-race suites, and land on `origin/master`.

## Surprises & Discoveries

- Observation (2026-12-29 00:42Z): A stale running acceptance can survive failed cleanup followed by parking, and cannot identify a parked Move on handoff. The existing acceptance policy now clears an unstarted stale identity. A non-Move rejection outside Closing precedes any worker stop and only needs to clear unstarted acceptance.
  Evidence: TestRecoverMoveParkedBeforeClosing and TestSuspendRecoveryBeforeClosing failed on the initial prototype and passed after correction.

- Observation (2026-12-29 00:22Z): Closing uses the session state and the Move decision for its intent. The separate close_kind column is only persisted in Destroying and Stopped, as specified by store/database_sessions.go:1810.

- Observation (2026-12-28 23:04Z): A pinned pre-upgrade Move can have a matching restart file but no SQLite veto. If the first post-upgrade target read fails, the planned predicate sees both a pin and no decision. Finalization can then publish failure before the legacy reason can be promoted. Recording the read failure as the winning veto would also lose the original reason.
  Evidence: controller_lifecycle.go:3796–3808 returns on load error, controller_move_session_recover.go:64–79 passes it to controller_move_session_finish.go:163–193,290 and daemon_session_move.go:109–123 cannot retry a pinned Move without a recorded decision under the proposed rule. Resolved by the readable first probe decision below.

- Observation (2026-12-28 23:04Z): The consent record uses *core.SuspendConsent and map[string]core.AcceptedOrigin (database_sessions.go:2202–2206). Keep these types.

- Observation: An earlier attempt (Slice 3a) recorded Move rollback reasons on `MoveOperation.Error` alone before unifying the `Closing` transition and finalizer predicate.
  Evidence: Round 1 and Round 2 reviews plus blind oracle consultation showed three structural gaps when Move rollback recording was split ahead of unified Slice 3: (1) `MoveAwaitsSourceStopReconciliation` excluded pinned generations, so a wait/probe failure during pinned rollback published a terminal Move failure beside an unsettled `Closing` session; (2) pre-Closing rollbacks (preflight refusal and relay replacement refusal before `prepareCheckpointStop`) wrote `MoveOperation.Error` while the session still said `Running`, causing unpinned recovery to fail without restoring the worker; and (3) `recoverMoveFinalCapture` and `suspendSessionControlledWithManager` mutated `RecoverySession` in place before `SaveMoveSourceCut` committed.

## Decision Log

- Decision: Require a readable first target probe for legacy restart and refusal promotion. A pinned pre-250 Move whose first probe fails retains the current terminal failure behavior.
  Rationale: Treating an unreadable record as a veto could displace the actual refusal. The one-time upgrade window ends when a readable legacy veto is promoted or a new controller commits a veto directly.
  Date/Author: 2026-12-28 / parent orchestrator.

- Decision: Land unified durable rollback decisions and retire the `suspend-restart.json` production writer in one coherent Slice 3 rather than splitting Move recording from ordinary close and writer retirement.
  Rationale: Keeping `suspend-restart.json` writes active alongside SQLite would preserve dual ownership, target I/O under upgrade admission, and the unadmitted write inside `waitForStopOutcome`. Folding schema revision 250, single-owner SQLite writes, the unified pending-reconciliation predicate, and writer retirement into one slice eliminates every split-brain edge case by construction.
  Date/Author: 2026-12-28 / parent orchestrator.

- Decision: Make schema revision 250 a breaking bump (raising `schema_compatibility` floor from 247 to 250).
  Rationale: All typed `closing_consent` writers (`saveClosingConsentRecord` in `go/internal/store/database_sessions.go`) rewrite the entire JSON column; an older binary writing cancellation or accepted origins would silently drop the new `rollback_reason` field.
  Date/Author: 2026-12-28 / parent orchestrator.

- Decision: Keep `cancel_requested` as the sole boolean veto flag in `closingConsentRecord`, adding optional `rollback_reason` alongside it, with first-writer-wins semantics and explicit ownership return for rollback callers.
  Rationale: Every existing boolean reader (`LoadClosingCancelRequested`, `saveSuspendedSessionWith`) routes consistently without adding a second predicate. Returning the winning reason and whether ownership held lets rollback callers detect lost ownership instead of treating silent no-ops as durable commits, while keeping external user cancellation's benign stale no-op unchanged.
  Date/Author: 2026-12-28 / parent orchestrator.

- Decision: For cross-target Move source-capture rollbacks that owe stop or relaunch before `prepareCheckpointStop` persists `Closing`, atomically persist `MoveOperation.Error` (first writer wins) and transition the session into `Closing` from its expected source state in one SQLite transaction, and never revive a row that already left `Closing`.
  Rationale: `MoveOperation.Error` alone cannot distinguish a pre-Closing failure that owes source restoration from a post-settlement failure. Pairing `Error` with durable `Closing` lets every recovery path apply one rule: "active source-owned `Capturing` + `Closing` + recorded veto without a committed `RecoverySession` owes restoration until settled."
  Date/Author: 2026-12-28 / parent orchestrator.

## Outcomes & Retrospective

(2026-12-29 00:42Z) The audited prototype passed the expanded 32-case focused run and 43 controller race cases, with no skips. The stop poll records on readmission, then uses the shutdown-only worker wait with a non-nil restart reason.

(2026-12-29 00:22Z) Phase 1 produced an unstaged prototype in the detached worktree. All five baseline failures are covered by the passing focused run (29 cases). Race runs passed for core (36), store (89), and controller (41) without skips. The build, gofmt, three vet targets, scoped lint, localization check and both Windows test compilations passed. Phase 2 remains with the parent.

(2026-12-28 23:16Z) A pinned pre-250 Move still fails terminally if its first target probe fails before a legacy decision is readable. Once promoted, the durable veto survives target read failures.

## Context and Orientation

Mjolnir's daemon (control plane) runs lifecycle operations in `go/internal/controller` and `go/internal/daemon`, backed by SQLite in `go/internal/store` and pure state-machine predicates in `go/internal/core`. Long-running target operations yield daemon upgrade admission (`BeginResumableWork`) and reacquire it (`EndResumableWork`) before mutating durable state so daemon upgrades never stall on slow target I/O and never leave partial mutations behind.

Key files and roles (relative to repository root):

- `go/internal/store/database.go` and `go/internal/store/database_schema.go`: SQLite schema revision constants (`schemaVersion`, currently 249 `finishReportIndexRevision` with compatibility floor 247) and forward migrations (`unconfirmedResizeRevision` at rev 245 is the template for a breaking migration).
- `go/internal/store/database_schema_test.go`: Schema migration and compatibility tests (`minimumCompatibleVersion`, `rewindSchemaMetadata`, `TestClosingCancelForwardMigration`, `TestUnconfirmedResizeForwardMigration`, `TestSchemaEc2DestroyRequestsCompatibleMigration`).
- `go/internal/store/database_sessions.go`: Owns `sessions.closing_consent` JSON (`closingConsentRecord`, `decodeClosingConsent`, `saveClosingConsentRecord`, `RecordClosingCancelRequested`, `LoadClosingCancelRequested`, `saveSuspensionIntent`, `transitionParkedForCloseWith`) and `SaveCheckpointRollback`.
- `go/internal/store/database_session_move.go`: Owns `MoveOperation` persistence (`SaveMoveSourceCut`, `SaveMoveOutcome`, `saveMoveOperationWith`, `RecordParkedMoveAttempt`, Move rollback recording).
- `go/internal/core/state_source_cut_machine.go`: Owns the single predicate `MoveAwaitsSourceStopReconciliation` and `AfterReconciledSourceStop`.
- `go/internal/controller/controller_lifecycle.go`: Owns `prepareCheckpointStop`, `rollbackFinalCapture`, `takeFinalCheckpoint`, `suspendSessionControlledWithManager`, `restartAfterRefusedOriginDelta`, `restartRetainedMoveSource`, `recoverInterruptedCloseAdmitted`, and `recoverMoveFinalCapture`.
- `go/internal/controller/controller_lifecycle_origin_delta.go`: Owns `originDeltaSuspendLoad`, `loadMoveSuspend`, `loadClosingCancellation`, `recordRestart` (to be retired from production), `clearAfterRestart`, `waitForStop`, and `waitForStopOutcome`.
- `go/internal/controller/controller_move_session_recover.go`, `controller_move_session_finish.go`, `controller_move_session_prepare.go`, `controller_move_session_execute.go`, and `go/internal/daemon/daemon_session_move.go`: Own Move recovery dispatch, finalization (`finishMoveResult`), admission (`PrepareMoveSessionControlled`), unsettled-Move lookup (`currentUnsettledMove`), and backoff retry (`armMoveRetry`, `retryUnsettledMove`).

## Plan of Work

1. **Schema revision 250 (breaking).** In `go/internal/store/database.go`, add `rollbackReasonRevision` (250, `finishReportIndexRevision + 1`) as `schemaVersion`. In `go/internal/store/database_schema.go`, append a breaking `BEGIN IMMEDIATE` migration after revision 249 (following `unconfirmedResizeRevision` at 245) that raises `schema_compatibility` to 250, records the migration timestamp in `schema_migrations`, and sets `user_version = 250`. Update `go/internal/store/database_schema_test.go` (`minimumCompatibleVersion`, `rewindSchemaMetadata` for revisions 247-249, and forward/refusal tests for 249/247 -> 250/250 while keeping `TestSchemaEc2DestroyRequestsCompatibleMigration` and the decision-artifacts migration test intact).

2. **Durable rollback owners in SQLite.**
   - In `go/internal/store/database_sessions.go`, add an optional `RollbackReason string` (`json:"rollback_reason,omitempty"`) to `closingConsentRecord`. Update `saveClosingConsentRecord` and all callers (`saveSuspensionIntent`, `RecordClosingAcceptedOriginsIfUnset`, `RecordClosingCancelRequested`) so existing `RollbackReason` is preserved across updates. Add a first-writer-wins rollback recorder (and loader returning both cancel flag and optional reason) that sets `CancelRequested = true`, sets `RollbackReason` if currently empty, and returns `(winningReason string, owned bool, err error)` so rollback callers know whether they still own the `Closing` session; preserve `RecordClosingCancelRequested`'s benign stale no-op for external cancellation clicks. Keep legacy `CancelRequested == true && RollbackReason == ""` mapping to `cancellationReason` at read time.
   - In `go/internal/store/database_session_move.go`, provide an atomic helper for source-owned active `Capturing` cross-target Moves (`RecoveryEntrySourceOwned`, retaining source environment) that records the first non-empty `MoveOperation.Error` and, when invoked from a pre-Closing entry that owes source stop/relaunch, transitions the session from its expected source state (`Running`, `Disconnected`, `Parked`, or `Checkpointing`) into `Closing` (with matching close intent) in the same SQLite transaction — refusing to revive a row that has already left `Closing` or moved on, and returning the winning reason and ownership result. Never conflate historical `RecordParkedMoveAttempt` errors outside source-owned `Capturing` + `Closing`.

3. **Single source-stop reconciliation predicate and copy-before-save fixes.**
   - In `go/internal/core/state_source_cut_machine.go`, extend `MoveAwaitsSourceStopReconciliation` (taking the minimal explicit inputs it needs, e.g., `hasRollbackDecision bool` alongside `hasSuspendGeneration`) so a source-owned `Capturing` + `Closing` Move with no committed `RecoverySession` and no checkpoint awaits reconciliation whenever `!hasSuspendGeneration || hasRollbackDecision`. Update all three production callers (`finishMoveResult`, `PrepareMoveSessionControlled`, `currentUnsettledMove`) and the state-machine model tests so dispatch, finalization, admission, and `daemon_session_move.go` backoff retries agree on one predicate while retaining the suspend generation pin.
   - In `go/internal/controller/controller_lifecycle.go`, fix both source-cut save sites (`suspendSessionControlledWithManager` around line 2427 and `recoverMoveFinalCapture` around line 3843) to build `SaveMoveSourceCut` on a copy of the operation so a failed save never mutates `RecoverySession` or clears artifacts in memory.

4. **Admission-safe decision writes and retirement of the `suspend-restart.json` production writer.**
   - Remove production writes to `suspend-restart.json` (`recordRestart` in `go/internal/controller/controller_lifecycle_origin_delta.go`). Keep matched legacy read (`originDeltaSuspendLoad` / `loadMoveSuspend`) and cleanup (`allSuspendWireFiles` / `clearAfterRestart`) so in-flight files from an older daemon are still honored and cleaned up; move legacy file writing to a test-only helper in `_test.go`.
   - Ensure every rollback decision is committed **while holding daemon upgrade admission** before yielding for stop waits, probes, `StopWorker`, or barrier cleanup:
     - Never treat a failed `EndResumableWork` as permission to write (`suspendResumableWork`, `takeFinalCheckpoint`).
     - In `waitForStop` / `waitForStopOutcome` (`controller_lifecycle_origin_delta.go`), remove the unadmitted write during polling; return cancellation/outcome to the caller so the caller readmits (`EndResumableWork`) before recording any controller-only decision (or reads daemon's already-admitted SQLite cancellation) and yields again if waiting continues.
     - Remove the `Parked` skip in `restartAfterRefusedOriginDelta` so parked sessions record their durable rollback veto too.
     - Commit accepted preflight refusals before `waitForStop` (`controller_lifecycle.go:2330`), commit `rollbackFinalCapture` decisions before barrier cleanup (`controller_lifecycle.go:807`), and for pre-Closing Move rollbacks that owe stop/relaunch (including `prepareMoveSourceCheckpoint` relay replacement refusal where the old harness may already be gone), use the atomic pre-Closing `Error` + `Closing` transition.
   - Align all recovery readers (`recoverInterruptedCloseAdmitted` pinned and unpinned, `prepareCheckpointStop` hydration after `attempt.restart` reset, `recoverMoveFinalCapture` pinned Move recovery, and `recoverMoveSourceStop` / `probeUnsealedSourceStop` unpinned Move recovery):
     - Always check durable SQLite rollback state first so an unreachable target never hides an already-committed veto.
     - When a matched legacy `suspend-restart.json` or pinned Move `receipt.Error` is observed without a durable SQLite veto yet, promote that veto into the durable SQLite owner once readmitted before any further wait.
     - Keep `Destroying` bypassing close rollback vetoes, and keep legacy sealed relay authority separate from affirmative rollback.

## Concrete Steps

All commands run from the detached scratch worktree `../wt-3457-s3` (in Phase 1) or main checkout (in Phase 2) with clean environment (`env -u BASH_ENV -u GIT_CONFIG_COUNT -u GIT_CONFIG_PARAMETERS GIT_CONFIG_GLOBAL=/dev/null TZ=UTC`, stripping `harness-git-*` and any broken `mise/shims` from `PATH`, verifying `python3 --version` succeeds):

    go/scripts/go-dev build ./...
    gofmt -l go/internal/core go/internal/store go/internal/controller go/internal/daemon
    env -u CGO_ENABLED GOOS=linux go/scripts/go-dev vet ./...
    env -u CGO_ENABLED GOOS=darwin go/scripts/go-dev vet ./...
    env -u CGO_ENABLED GOOS=windows go/scripts/go-dev vet ./...
    (cd go && golangci-lint run ./internal/core ./internal/store ./internal/controller ./internal/daemon)
    go -C go/scripts/l10ncheck run . ../..
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 -timeout=0 -v ./internal/core -run 'Test.*SourceCut|Test.*Move'
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 -timeout=0 -v ./internal/store -run 'Test.*Schema|Test.*Closing|Test.*Rollback|Test.*Move'
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 -timeout=0 -v ./internal/controller -run 'TestLifecycleRecovers|TestSuspendRecovers|TestRecoverMove|TestSuspendRecords|TestSuspendRecovery|TestCancelledLegacySuspend|TestACrossTargetMoveCapture'

In Phase 2, run the full non-race suites via a `subtle` worker (`-timeout=0`) on `./internal/core`, `./internal/store`, `./internal/controller`, and `./internal/daemon`.

## Validation and Acceptance

Before the production edits (against unmodified `origin/master`), the new regression tests must fail (`repro-unfixed.log`), demonstrating:

1. Schema migration: 249/247 -> 250/250 forward upgrade succeeds and revision 249 refuses to open a 250 store.
2. Ordinary close & parked rollback durability: a recorded rollback reason (for both running and parked sessions, pinned and unpinned) survives handoff after interrupting before settlement, without any `suspend-restart.json` file written on the target, and preserves the first recorded reason across retries.
3. Cross-target Move pinned and pre-Closing rollback durability:
   - Pinned Move rollback encountering a failed probe or stop wait through `RecoverMoveManagedControlled` stays active in `Capturing` with the pin and original `Error` intact (not published `Failed`), and a subsequent recovery restores the source harness/Parked state and releases the source with no destination created.
   - Pre-Closing Move refusal (preflight / relay-replacement `UnsealedSuspendRefusal`) persists `Closing` + `Error` atomically so post-handoff recovery restores the source worker instead of abandoning it.
   - Copy-before-save cut failure does not mutate `RecoverySession` or break `MoveAwaitsSourceStopReconciliation`.
4. Legacy compatibility: a pre-upgrade `suspend-restart.json` seeded by a test-only helper is still read, promoted to SQLite on readmission, honored, and cleaned up.

After the change, all new and existing focused `-race` tests pass with zero skips, all static gates pass, and in Phase 2 the full non-race suites pass with zero failures.

## Idempotence and Recovery

Every SQLite rollback write uses first-writer-wins semantics and explicit ownership checks inside transactions, so re-running recovery after any crash or daemon handoff is idempotent and preserves the original rollback reason. `SaveCheckpointRollback` atomically clears closing state, releases held Move sources, and deletes the suspend generation. If Phase 1 needs adjustment before Phase 2, all edits live unstaged in `../wt-3457-s3` while `master` stays clean.

## Artifacts and Notes

- Parent reconnaissance: `s3/unified-recon.md` and `s3/oracle-notes.md` in the orchestrator's report directory (at base `8cc32e3a56`).
- Phase 1 outputs in `s3/`: `audit.md`, `repro-unfixed.log`, `prototype.patch` (verified via `git apply --check` on clean `master`, excluding `mise.lock`).

## Interfaces and Dependencies

In `go/internal/store/database.go` and `go/internal/store/database_schema.go`:

    rollbackReasonRevision = 250 // breaking bump; raises schema_compatibility floor to 250

In `go/internal/store/database_sessions.go`:

    type closingConsentRecord struct {
        RollbackReason  string                         `json:"rollback_reason,omitempty"`
        CancelRequested bool                           `json:"cancel_requested,omitempty"`
        Consent         *core.SuspendConsent           `json:"consent"`
        AcceptedOrigins map[string]core.AcceptedOrigin `json:"accepted_origins,omitempty"`
    }

In `go/internal/core/state_source_cut_machine.go`:

    // MoveAwaitsSourceStopReconciliation returns true for a source-owned Capturing+Closing
    // Move with no committed RecoverySession and no checkpoint when either no suspend
    // generation is pinned OR a durable rollback decision is recorded.
