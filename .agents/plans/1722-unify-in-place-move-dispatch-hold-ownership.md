# Unify in-place Move dispatch-hold ownership around the Move controller (#1722)

This ExecPlan is a living document maintained in accordance with `.agents/PLANS.md`. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

## Purpose / Big Picture

An in-place Move switches a running session's harness profile or account on the same target without recreating the container or losing the workspace. Before staging or restarting the harness, the Move asks the session's worker relay to install a "dispatch hold" that pauses queued prompts and automatic steering until the Move either completes or cancels.

Today, several ownership gaps around that dispatch hold can strand a live session or leave its credential synchronization permanently fenced:

First, if the daemon loses the reply to the hold RPC (due to transport death, timeout, decode error, or a worker `Internal` error from snapshot persistence after in-memory commit), the Move controller unconditionally clears the durable store fence (`in_place_expected_store_id`) on the first attempt. The Move then ends as `Failed` without a retry handle while the worker may still hold dispatch, blocking queued prompts and refusing every subsequent Move because a foreign operation ID still owns the hold.

Second, the Move controller's own recovery (`recover_move_managed_controlled`) runs only at daemon startup and skips inactive fenced rows (`Failed`/`Cancelled`). At runtime, if a cancel-time hold release fails (leaving `Capturing` or `Cancelled` + fence) or a `DispatchReleased` hold release fails, nothing triggers Move recovery while the daemon stays up. Retrying a `DispatchReleased` in-place Move skips the in-place block (`queue_admission_started == true`) and falls into the cross-target suspend path; startup recovery of `DispatchReleased` leaves the process-local `PendingQueue` hold active; and a recreated worker with a changed `store_id` leaves a fenced Move impossible to settle because retry and cancel both bail on mismatch. Neither the TUI nor the CLI offers a way to cancel a dormant fenced Move once its lifecycle has exited.

Third, the session actor's orphaned-hold cleanup (`classify_orphaned_in_place_move_hold` and `reopen_subagent_admission_after_move`) releases plain inactive holds even when the matching Move still carries a store fence — leaving the fence behind — and runs only once on a fresh worker connection, silently dropping repair when the admission gate is busy.

Fourth, `mj resume` on an `Error` session does not reconcile a matching fenced in-place Move through the Move controller (leaving fences and closed sub-agent admission behind, or failing to settle committed/started/`FailedAfterCommit` reloads), `mj-daemon/src/daemon/resume.rs` unconditionally marks non-queue-started Moves `Cancelled` + `queue_admission_finished = true` without checking `awaits_worker_reload()` or `is_resolved()`, and full-restore Resume branches (`Absent`, `Stopped`, `Lost`) can leave dead fences on sessions that become `Lost` or move to a fresh store.

After this change, the Move controller is the single owner of every active or fenced in-place Move (`op.is_active() || op.awaits_worker_reload()`). Lost hold replies stay fenced and retry cleanly under the same operation ID; a daemon-local runtime trigger drives `recover_move_managed_controlled` on startup, on each fresh worker connection (with exponential backoff across timeout-reconnect cycles), and on explicit dormant cancel (exposed in the TUI Move-recovery dialog and via `mj move --cancel`); store-id mismatches settle cleanly instead of stranding the session; `mj resume` reconciles matching in-place Moves through the controller's own reconciliation path (and retires dead fences on full restore); and the session actor handles only unfenced worker-side holds and sub-agent admission with event-driven gate-release and `Event::Returned` retry. An unrelated foreign started hold (no matching Move record) remains out of scope and is kept untouched.

## Progress

- [x] (2026-11-30 21:27Z) Completed read-only reconnaissance across `move_session.rs`, `commands.rs`, `move_ownership.rs`, `actor.rs`, `resume/repair.rs`, `daemon/resume.rs`, `session_move.rs`, and existing Move/actor tests on `be613182c`.
- [x] (2026-11-30 21:35Z) Authored initial Option A ExecPlan and sent it to MJ Advisor for review.
- [x] (2026-11-30 22:05Z) Received MJ Advisor first-pass review and three independent verification reports; rewrote ExecPlan to Option B and sent for second pass.
- [x] (2026-11-30 22:16Z) Received MJ Advisor second-pass approval ("the Option B structure is right. Fix five things before implementing; the rest are simplifications") and folded all five must-fixes and simplifications into this ExecPlan (verified `git blame` on `move_session.rs:3025` from `6b63b36c4`).
- [x] (2026-11-30 22:31Z) Milestone 1: Controller fixes and CLI `interrupted` output — lost-ack hold fence preservation, `DispatchReleased` retry + `PendingQueue` release via `save_move_outcome`/`save_in_place_move_outcome`, store-mismatch settlement (no dead-end refusal), generalized `reconcile_in_place_move_on_relay` (with `Committed` wait, `FailedAfterCommit` settlement, and inactive fenced `Failed` support), and CLI `interrupted` recovery text. Verified: `cargo test -p brokk-mj-controller move_session::` (75 passed) and `cargo test -p brokk-mj-daemon controller_tests::move_session::` (11 passed).
- [x] (2026-12-01 00:19Z) Milestone 2: Daemon runtime trigger, startup `awaits_worker_reload()` coverage, and dormant cancel (`ManagedSessionView::connection_generation` assigned per fresh `StandaloneSession::connect`, fresh-connect dedup recorded only after `admit_lifecycle` succeeds + `reconnect_delay` backoff, TUI `RecoverMove` "Cancel move" button, CLI `mj move --cancel`, and `ControllerAction::Cancel`). Verified: `cargo test -p brokk-mj-tui dialogs` (39 passed), plus the daemon/CLI builds.
- [x] (2026-12-01 00:19Z) Milestone 3: Session actor simplification — `op.is_active() || op.awaits_worker_reload()` Move ownership in `classify_orphaned_in_place_move_hold`, and gate-release / `Event::Returned` retry for unfenced hold/admission repair. Verified: `cargo test -p brokk-mj-session-runtime` (292 passed, including the new gate-busy actor test).
- [x] (2026-12-01 00:19Z) Milestone 4: Resume integration — controller-side `reconcile_in_place_move_for_repair` routed by row state (settling `committed_in_place_failure` before profile staging, reconciling `awaits_worker_reload()`, preserving unfenced `Failed` cleanup), full-restore dead-fence retirement (`Completed` for `DispatchReleased`, `Cancelled` otherwise), and `!operation.awaits_worker_reload() && !operation.is_resolved()` guard in `daemon/resume.rs`. Verified: `cargo test -p brokk-mj-controller resume::` (46 passed) and `repair_settles_a_failed_after_commit_fenced_hold` (new).
- [x] (2026-12-01 00:55Z) Follow-up audit fixes: the admitted recovery lifecycle reloads the `MoveOperation` and no-ops when the row changed or settled; the completion watcher falls back to `load_move_operation` when the committed feed is absent; `maybe_recover_fenced_in_place_move` returns `Result<bool>` and a person's forced dormant cancel reports an admission refusal (new test `dormant_cancel_reports_a_refused_forced_recovery`); the legacy-tolerant sub-agent reopen is one shared helper in `move_session.rs`. Re-verified: controller `move_session::` 83, daemon `controller_tests::move_session::` 11, `fenced_recovery_tests::` 5, `daemon::tests::` 214, clippy on both crates, fmt.
- [x] (2026-12-01 09:30Z) In-place Move state unification: the four flat fields (`in_place_expected_store_id`, `in_place_held_command_ids`, `in_place_harness_restarted`, `in_place_destination_committed`) are now one `InPlaceMoveState` enum (`Unfenced` → `HoldingDispatch` → `DestinationCommitted` → `HandoffComplete` → `SettledOnDestination`) with single-owner predicates and transitions. The flat JSON/disk schema is preserved by a private `MoveOperationWire` (`deny_unknown_fields`, so legacy `"handoff"` rows still fall back to `LegacyMoveOperation`) and a borrowed serializer; all call sites use the state predicates/transitions. Also fixed two audit bugs: cancellation SQL now parenthesizes `(phase IN (...) OR fenced-failed ...)` so a cancel cannot cross sessions, and a settled cancellation flows through the shared Move-result epilogue so both durable and in-memory errors are cleared. `cancel_move_lifecycle` resolves its target once (running Move or stored row) with the expected-ID check gated on a dormant session. Verified: core `session_move` 4, store `session_move` 20, controller `move_session::` 87, controller `resume::` 46, daemon `fenced_recovery_tests::` 12, daemon `controller_tests::move_session::` 11, daemon `owner::` 7, TUI `resume::` 45 + 1 ignored, clippy/fmt.
- [x] (2026-12-01 03:10Z) Round-3 review fixes: cross-harness destination commits are owned by SQLite (`MoveOperation::in_place_destination_committed`) and persisted before worker files/`launch.json` are replaced, so a crash before the transcript handoff survives a recreated store; repair's transient local flag is gone and `started`/cancel/retry checks read the durable field. Omitted-ID `cancel_move_lifecycle` resolves one target operation before the SQLite write and carries it through lifecycle cancel, the re-read, and forced recovery. `request_move_cancellation_for` now covers a fenced in-place `Failed` row (active phases unchanged; unfenced/cross-target failures untouched). A fenced cancellation settled by reconciliation now reports the `cancelled` outcome with its message but does not run the Move-failure bookkeeping. Verified: store `session_move` 20, controller `move_session::` 87, controller `resume::` 46, daemon `fenced_recovery_tests::` 12, daemon `controller_tests::move_session::` 11, clippy/fmt.
- [x] (2026-12-01 02:30Z) Round-2 review fixes: repair now reads the committed destination from disk before restaging a dead worker (`committed_in_place_failure`/`committed_in_place_launch` errors propagate), applies the destination profile and launch, records `in_place_harness_restarted` durably for same-harness repairs (local `committed_destination_before_repair` for cross-harness), and `started` honours that fact when the journal was recreated. `InPlaceMoveReconciliation::FailedAfterCommit` is distinct so a live relay's failed replacement harness makes Resume fail with its own message instead of `Running`. Repair's no-Move-row path still releases an orphaned hold and reopens admission. Forced dormant recovery is pinned to the operation that the cancel validated. Verified: controller `move_session::` 86 and `resume::` 46, daemon `fenced_recovery_tests::` 10, `controller_tests::move_session::` 11, `daemon::tests::` 214, plus clippy/fmt.
- [x] (2026-12-01 01:20Z) Round-1 review fixes (all 3 findings): dedicated `POST /sessions/{id}/move/cancel` + `cancel_move` client/daemon/CLI/TUI wiring (a stale dialog names its `operation_id`; an unrelated Resume/Restart/Suspend is never cancelled); `FencedMoveRecoveryState` backoff wakeup (`pending_generation`/`wakeup_armed`, one timer) so a fresh connection arriving during backoff retries at the deadline; targeted `move_has_close_request` PK lookup plus pre-SQLite coalescing via `has_fenced_in_place_move(session_id, generation)`/`in_flight_generation`. Verified: store `session_move` 19, daemon `fenced_recovery_tests::` 9, `daemon::tests::` 214, `controller_tests::move_session::` 11, controller `move_session::` 83, TUI `dialogs` 39, workspace clippy, fmt.
- [x] (2026-12-01 00:35Z) Milestone 5: Behavioral regression tests, clippy/fmt. Tests: lost hold reply / post-commit `Internal` / pre-commit refusal, `DispatchReleased` retry + queue-hold clear, recreated-store settlement (dispatch/cancel/active), `repair_settles_a_failed_after_commit_fenced_hold`, daemon trigger dedup/backoff/refused-admission/startup-inactive/dormant-cancel, and the actor gate-busy-then-free repair. Final gates: `cargo clippy` on the eight crates with `--all-targets -- -D warnings` passed; `cargo fmt --all -- --check` clean; `cargo test -p brokk-mj-controller move_session::` 83 passed, `resume::` 46 passed, `staged_in_place_tests::` 27 passed; `cargo test -p brokk-mj-daemon controller_tests::move_session::` 11 passed, `fenced_recovery_tests::` 4 passed, `daemon::tests::` 214 passed; `cargo test -p brokk-mj-session-runtime` 292 passed; `cargo test -p brokk-mj-tui dialogs` 39 passed; `cargo test -p brokk-mjolnir` 316 passed plus 3 pre-existing `daemon_startup` environment failures reproduced identically on `40e6a6bb8` (argv[0], sandbox HOME, API-token fixture). Commit, integrated review, and push are delegated to the parent.

## Surprises & Discoveries

- Observation: `mj-worker/src/relay/commands.rs:708-714` commits `self.snapshot.in_place_move_hold = Some(...)` in memory before calling `self.persist_snapshot()?`, and `mj-worker/src/relay/requests.rs:61-71` turns any outer `anyhow::Error` from `persist_snapshot()` into `RelayResponseBody::Error { code: RelayErrorCode::Internal, retryable: true }`. Rolling back memory on persist error is unsafe because `atomic_write_with_parent` (`mj-core/src/config/loading.rs:677-679`) renames the file before fsyncing the parent directory, so an error can follow a visible write; if memory were cleared, `release_in_place_move_dispatch` with no in-memory hold returns `Ok` without persisting (`commands.rs:904`), resurrecting the hold on restart.
  Evidence: `mj-worker/src/relay/commands.rs:644-718, 904`; `mj-core/src/config/loading.rs:677-679`.

- Observation: Retrying an interrupted `DispatchReleased` in-place Move skips the entire in-place branch in `execute_move` because `if !operation.queue_admission_started` (`move_session.rs:3793`) guards all in-place logic, and `DispatchReleased` sets `queue_admission_started = true` at line 4366. Execution falls into the cross-target tail at `4441`, which stops borrowed children and calls `suspend_session_for_move`.
  Evidence: `mj-controller/src/controller/move_session.rs:3793, 4365-4368, 4441-4492`.

- Observation: Startup recovery sets process-local `PendingQueue` via `restore_move_queue_hold` (`daemon/session_move.rs:534`, `move_session.rs:118-123`) for a `DispatchReleased` row (`queue_admission_started && !queue_admission_finished`). When the recovery lifecycle finishes, `MoveMutationGuard::drop` degrades `ExecutingQueue` back to `PendingQueue`, and neither `save_move_outcome` nor `save_in_place_move_outcome` clears it — leaving `move_refuses_command` refusing prompts with `"session is moving"`.
  Evidence: `mj-controller/src/controller/move_session.rs:118-123`; `mj-session-runtime/src/session_manager/move_ownership.rs:112-151`; `mj-daemon/src/daemon/lifecycle.rs:701-703`.

- Observation: `store_id` is assigned once when a relay snapshot has none (`mj-worker/src/relay.rs:1112-1118`). A `store_id` mismatch proves the relay state was recreated, so the Move's old hold no longer exists and the live snapshot is authoritative. Checking `git log -S "cannot cancel in-place Move: relay store changed"` confirmed `move_session.rs:3025` came from `6b63b36c4` (#1673) with no test requiring refusal; refusing on mismatch strands the fence permanently (blocking retry at `3991`, cancel at `3025`, Resume, and migration preflight at `mj-store/src/database/migrate.rs:440-453`).
  Evidence: `git log -S "cannot cancel in-place Move: relay store changed"`; `mj-controller/src/controller/move_session.rs:3025, 3141-3160, 3991-3994`.

- Observation: `op_updated_at` cannot be part of the daemon trigger's dedup key because every failed Move attempt rewrites `updated_at` (`move_session.rs:2529`) and the returning lease immediately republishes `connected: true` (`actor.rs:569-581`), which would spin-loop. Meanwhile, `connected` stays `true` across a lease return and reconnect. Adding a `connection_generation: u64` counter on `ManagedSessionView` incremented strictly on fresh `StandaloneSession::connect` uniquely identifies each fresh connection so automatic recovery triggers once per `(operation_id, connection_generation)`, plus `reconnect_delay` backoff across timeout-abandon-reconnect cycles.
  Evidence: `mj-client/src/session.rs:36-41`; `mj-session-runtime/src/session_manager/actor.rs:569-581, 2219-2251`.

- Observation: `mj-tui` (`mj-tui/src/dialogs/render.rs:111-121`, `mj-tui/src/dialogs.rs:2027-2034`) and `mj-cli` (`MoveArgs`, `mj-cli/src/main.rs:397-445`) have no dormant-cancel surface today (TUI only cancels a visible running operation; CLI only cancels via Ctrl-C while `mj move` waits). Adding `"Cancel move"` to `Confirmation::RecoverMove` for `awaits_worker_reload()` rows and `--cancel` to `mj move` makes dormant cancel directly reachable by users.
  Evidence: `mj-tui/src/dialogs/render.rs:111-121`; `mj-tui/src/dialogs.rs:2027-2034`; `mj-cli/src/main.rs:397-445`.

- Observation: `repair_existing_environment` (`repair.rs:269-306`) re-stages `self.state.sessions[session_id].last_profile` when restarting a dead or preparation-failed worker. If a fenced `FailedAfterCommit` reload failed before `settle_in_place_reload_failure` ran, `last_profile` still names the source profile; checking `committed_in_place_failure` before line 269 settles `last_profile` to the destination before staging the replacement worker.
  Evidence: `mj-controller/src/controller/resume/repair.rs:202-312`.

- Observation: `mj-cli/src/main.rs:2126-2129` hardcodes `"Move for {} will continue after daemon upgrade."` for every `"interrupted"` `MoveOutcome`, ignoring `outcome.recovery` and `outcome.error`.
  Evidence: `mj-cli/src/main.rs:2126-2129`.

- Observation: The actor's fresh-connection repair must stay inside `sync_actor_connection_reads`: the existing lost-admission-open-reply tests call `sync_actor_connection` directly and require the repair to run before the connection is published. A deferral (`GateBusy`) therefore travels to the actor through the Tick's `deferred_repair`, and a later successful sync must not clear an armed wait.
  Evidence: `mj-session-runtime/src/session_manager/actor.rs` (`sync_actor_connection_reads`, `Event::RepairGateReady`); `session_manager/tests.rs::reconnect_retries_*_after_lost_open_reply`, `unfenced_hold_waits_for_a_busy_gate_then_releases_and_reopens_admission`.

- Observation: `RuntimeState::move_test_runtime` (and `test_runtime_state_with_manager`) drops its `WorkerUpgradeCoordinator`, whose `Drop` closes the shared `RecoveryGate`. A `GateBusy(Closed)` repair therefore must keep serving the connection instead of ending the actor; otherwise every `move_test_runtime`-based controller test loses its relay actor.
  Evidence: `mj-daemon/src/worker_upgrade.rs` (`impl Drop for WorkerUpgradeCoordinator`); `mj-daemon/src/daemon/session_move.rs::move_test_runtime`; `Event::RepairGateReady` in `actor.rs`.

- Observation: four independent in-place fields let callers assemble inconsistent beats (a hold with a committed destination but no handoff, or a released fence with a retained store). `InPlaceMoveState` makes the stage one value; the wire mapping is the only place the legacy flat fields exist, and `deny_unknown_fields` on the wire keeps the legacy-fallback contract.
  Evidence: `mj-core/src/state/session_move.rs`; `MoveOperationWire`/`MoveOperationSerialize`; `in_place_state_tests`.

- Observation: SQL `OR` bound looser than the session predicate, so the fenced-failed arm of a cancellation matched rows in other sessions. The phase predicate is now one parenthesized group in both branches.
  Evidence: `request_move_cancellation_for`; `request_move_cancellation_covers_a_fenced_failed_move` (second session).

- Observation: an early return for a settled cancellation skipped the shared result epilogue, leaving the in-memory session with a stale Move failure. The settled branch now produces the outcome tuple and falls through the single epilogue.
  Evidence: `finish_move_result`; `in_place_move_cancelled_after_started_settles_destination_and_installs_recent_handoff`.

- Observation: `launch.json` is not a durable record of a committed destination once a worker is replaced; only SQLite survives the replacement and a daemon crash before the cross-harness handoff. `in_place_destination_committed` records the disk-observed commit before any worker file is written, and `started` reads it even with no hold and no matching launch.
  Evidence: `MoveOperation::in_place_destination_committed`; `repair_existing_environment`; `cross_harness_commit_survives_worker_replacement_and_a_daemon_restart`.

- Observation: a fenced `Failed` in-place Move still owns the worker's hold, so a cancellation must mark that row or recovery legitimately settles through the failure branch. The phase predicate now includes exactly that shape, and a settled fenced cancellation returns a typed success marker so the failure bookkeeper does not republish it as a Move failure.
  Evidence: `request_move_cancellation_for`; `SettledMoveCancellation`; `dormant_fenced_failed_move_cancel_settles_cancelled`.

- Observation: an omitted-ID cancel must resolve its target once. Reading the row for the durable write and then letting the lifecycle choose the running Move lets a replacement be cancelled by a decision made about the previous Move.
  Evidence: `cancel_move_lifecycle`'s `target_operation_id`; `cancel_move_without_an_id_binds_to_the_move_it_saw`.

- Observation: a committed destination is durable on disk even when the database still names the source, so repair must treat `launch.json` (and its `accepted_reload_operation_id`) as authoritative before it overwrites the worker's profile. Same-harness repairs can then record `in_place_harness_restarted` durably; a cross-harness handoff only becomes true after the prompt context is installed on the relay, so the local `committed_destination_before_repair` flag bridges that interval.
  Evidence: `mj-controller/src/controller/resume/repair.rs`; `reconcile_in_place_move_on_relay`'s `started`; tests `repair_applies_a_committed_destination_before_restaging`, `repair_applies_a_committed_destination_with_a_recreated_store`.

- Observation: a settled `FailedAfterCommit` is not a ready worker. Reporting it through `Resolved` let Resume clear `last_error` and publish `Running`; the distinct variant makes the repair return the harness failure, keep the settled destination in `Error`, and preserve its message.
  Evidence: `InPlaceMoveReconciliation::FailedAfterCommit`; `repair_settles_a_failed_after_commit_fenced_hold`.

- Observation: an orphaned dispatch hold can outlive its Move row, and Resume's early return left queued prompts blocked. The no-row path now shares the same release/reopen cleanup as a settled unfenced Move.
  Evidence: `reconcile_in_place_move_for_repair`; `repair_releases_an_orphaned_hold_without_a_move_row`.

- Observation: the forced dormant recovery used whichever Move was current, not necessarily the one the cancel request validated. `maybe_recover_fenced_in_place_move` now takes the expected operation id, refuses a replacement without touching its recovery entry, and `clear_fenced_move_recovery_for` keeps backoff state scoped to the same operation.
  Evidence: `mj-daemon/src/daemon/session_move.rs`; `forced_recovery_refuses_a_stale_move_operation`.

- Observation: the generic lifecycle-cancel route cannot carry a Move scope: an older daemon would ignore an added query parameter and cancel whatever owns the session. A dedicated `POST /sessions/{id}/move/cancel` makes an older daemon fail with 404 instead, and the daemon checks the running lifecycle kind plus `ActiveLifecycle::move_operation_id` before any SQLite write.
  Evidence: `mj-server/src/server/api/terminal_operations.rs`, `mj-client/src/http/terminal_operations.rs::cancel_move`, `mj-daemon/src/daemon/views.rs::request_lifecycle_cancel`, `session_move.rs::cancel_move_lifecycle`; tests `move_cancel_leaves_an_unrelated_lifecycle_running`, `move_cancel_refuses_a_stale_{running,dormant}_move`.

- Observation: a dispatch hold can keep a reconnected relay quiet, so a fresh connection that arrives during the recovery backoff would wait for an update that may never come. The recovery state now remembers `pending_generation` and arms exactly one timer for `next_allowed_at`; the timer retries with the newest connection unless the entry was settled or reset.
  Evidence: `session_move.rs::arm_fenced_move_wakeup`; test `fenced_recovery_wakes_at_the_backoff_deadline`.

- Observation: close intent never needed the whole Move table. `move_has_close_request(session_id, operation_id)` is a single primary-key lookup, and the connected-update feed coalesces on `(operation_id, phase, cancellation_requested)` plus `last_admitted_generation`/`in_flight_generation`/armed backoff before any SQLite access.
  Evidence: `mj-store/src/database/session_move.rs::move_has_close_request`; `session_move.rs::has_fenced_in_place_move`; `mj-daemon/src/daemon/continuation.rs`.

- Observation: `admit_lifecycle` returns before the recovery work runs, so a cancellation or another settlement can land in between. The lifecycle now reloads the row inside `run_move_controller_work` and returns an `unchanged` no-op when the operation id changed or the fence is already settled; a forced (dormant cancel) admission refusal is an error rather than a success claim.
  Evidence: `mj-daemon/src/daemon/session_move.rs::maybe_recover_fenced_in_place_move`, `cancel_lifecycle_or_dormant_move`; test `dormant_cancel_reports_a_refused_forced_recovery`.

- Observation: `request_move_cancellation`'s SQL covers active phases (`capturing` … `dispatch_released`) but not `failed`. Dormant cancel of an unfenced/fenced `Failed` row still starts controller recovery (the forced trigger does not depend on the flag), and the failed-row reconciliation settles the fence as `Failed` rather than rewriting the phase.
  Evidence: `mj-store/src/database/session_move.rs::request_move_cancellation`; `mj-daemon/src/daemon/session_move.rs::cancel_lifecycle_or_dormant_move`.

## Decision Log

- Decision: Adopt Option B — make the Move controller (`recover_move_managed_controlled` and `reconcile_in_place_move_on_relay`) the sole writer and settlement owner of every active or fenced in-place Move (`op.is_active() || op.awaits_worker_reload()`), driven at runtime by a daemon-local trigger with zero `mj-store` CAS writer and zero cross-crate actor-to-daemon channel.
  Rationale: Option A's actor CAS could not reproduce `finish_move_result` side effects (clearing `MOVE_FAILURE_PREFIX` in `sessions.last_error`, key cleanup, retired-login draining, candidate cleanup) or wake on dormant cancel, whereas `continuation.rs` already receives every `SessionManagerUpdate` and starts Move lifecycles.
  Date/Author: 2026-11-30 / Parent (MJ Advisor review)

- Decision: Trigger automatic fenced Move recovery on exactly three events — daemon startup, fresh worker connection (`ManagedSessionView::connection_generation` incremented only on `StandaloneSession::connect`), and explicit dormant cancel — recording the attempt `(operation_id, connection_generation)` only *after* `admit_lifecycle` succeeds (letting `admit_lifecycle` be the single running-lifecycle check), and spacing consecutive failed automatic attempts for the same operation with `reconnect_delay` backoff (reset on `phase` or `cancellation_requested` change). Drop any lifecycle-finish trigger and drop attempt seeding.
  Rationale: Prevents both spin loops on returned-lease views (`op_updated_at` changes on failure) and suppressed retries on genuine reconnects, ensures a refused admission never burns the retry, and bounds timeout-abandon-reconnect cycles with backoff.
  Date/Author: 2026-11-30 / Parent (MJ Advisor second pass)

- Decision: Settle rather than refuse on `store_id` mismatch: `DispatchReleased` completes (releasing only if the live snapshot carries this operation's hold against the live `store_id`), cancel/`Failed` reconcile treats the hold as absent and decides `started` from `committed_in_place_launch`, and recovery of an active non-cancelled row on mismatch settles as `Failed` through the same reconcile instead of calling `execute_move`. Do NOT block `mj restart` on `awaits_worker_reload()`.
  Rationale: A recreated relay gets a fresh `store_id`, proving the old hold is gone; refusing strands the fence forever and blocks migration preflight. Allowing `mj restart` preserves the user's escape hatch, and the next connection settles the resulting `store_id` mismatch automatically.
  Date/Author: 2026-11-30 / Parent (MJ Advisor second pass)

- Decision: Keep `hold_rpc_error_proves_not_held` allow-listing only `RelayRejected` with `InvalidRequest | InvalidState | IncompatibleProtocol`, leave `mj-worker/src/relay/commands.rs:708-714` untouched, and skip reopening sub-agent admission on ambiguous hold errors.
  Rationale: All pre-commit worker refusals use those three codes; `Internal` happens after rename in `atomic_write_with_parent`, so worker memory rollback could desync disk from memory and resurrect the hold after restart.
  Date/Author: 2026-11-30 / Parent (MJ Advisor review)

- Decision: Route `mj resume` by what the Move row needs (`DispatchReleased` -> complete, `awaits_worker_reload()` -> fenced reconcile, unfenced active/cancel-requested -> unfenced cancel reconcile, unfenced `Failed` -> classifier cleanup only), settle `committed_in_place_failure` before re-staging a dead/failed worker in `repair_existing_environment`, keep `daemon/resume.rs:255-265` guarded by `!operation.awaits_worker_reload() && !operation.is_resolved()`, and keep `retire_dead_in_place_move_after_full_restore` recording `Completed` for `DispatchReleased` and `Cancelled` otherwise. Keep unrelated foreign started holds out of scope (preserving `repair_releases_settled_failed_hold_but_keeps_unsettled_started_hold`).
  Rationale: Avoids failing Resume on unfenced `Failed` rows or breaking `daemon/resume.rs` resolution of unfenced failed in-place rows, ensures `FailedAfterCommit` settles `last_profile` before worker restart so final repaired state is `Running` on destination with `last_error = None`, and avoids marking post-commit `DispatchReleased` rows as `Cancelled` on full restore.
  Date/Author: 2026-11-30 / Parent (MJ Advisor second pass)

- Decision: Keep actor repair minimal — `classify_orphaned_in_place_move_hold` uses `op.is_active() || op.awaits_worker_reload()` (removing the dead `DispatchReleased` arm of `settled`), actor retries only on `WaitingForGate(RefusalCause)` and `Event::Returned` (no `WaitingForRelayChange` or `RetryAfterBackoff`), and `KeepUnsettled` continues reopening sub-agent admission.
  Rationale: Once fenced and `DispatchReleased` holds are Move-owned, the actor only releases plain or settled unfenced holds (never `ReloadInProgress`), and blocking admission on out-of-scope foreign `KeepUnsettled` holds would strand sub-agents with no owner.
  Date/Author: 2026-11-30 / Parent (MJ Advisor second pass)

- Decision: Expose dormant cancel in both `mj-tui` (`Confirmation::RecoverMove` button `"Cancel move"` when `operation.awaits_worker_reload()` and `!operation.queue_admission_started`) and `mj-cli` (`mj move --cancel`), keeping the cancel order write-flag-first then `request_lifecycle_cancel` then dormant recovery, and reporting clearly when dormant cancel on `DispatchReleased` completes the Move rather than cancelling it.
  Rationale: Makes dormant cancel reachable from both interactive and scripted surfaces without inventing a new daemon protocol when `cancel_lifecycle` already exists.
  Date/Author: 2026-11-30 / Parent (MJ Advisor second pass)

## Outcomes & Retrospective

Implemented and validated. The Move controller is now the single owner of every
active or fenced in-place Move. Lost hold replies keep the durable fence and the
same operation retries; `DispatchReleased` retries finish the idempotent release
without suspending the source and clear the process-local queue hold; recreated
relay stores settle cleanly (dispatch completes, cancelled/active fenced rows
settle as `Cancelled`/`Failed` using the committed launch); a daemon-local
trigger with per-connection dedup and reconnect backoff drives recovery on fresh
worker connections and explicit dormant cancel, exposed in the TUI and
`mj move --cancel`; Resume settles committed/failed/started fenced holds and
retires dead fences on full restore; and the actor only touches unfenced
worker-side holds, waits for gate release, and retries on returned leases.

One deviation from the literal plan text: fresh-connection repair remains inside
`sync_actor_connection_reads` (the existing lost-admission-reply tests call it
directly), with the `GateBusy` cause threaded through the Tick to the actor's
`repair_waiting`. The dead-fence retirement's `DispatchReleased` case records
`Completed`; everything else records `Cancelled`.

## Context and Orientation

Mjolnir's control plane spans six crates in dependency order:

1. `mj-core`: `mj-core/src/state/session_move.rs` defines `MoveOperation`, `MovePhase`, `is_resolved()` (lines 797–802), `awaits_worker_reload()` (lines 855–857: `in_place && !is_resolved() && in_place_expected_store_id.is_some()`), `offers_retry()` (lines 874–878), `holds_source_environment()` (lines 884–886), and `is_active()` (lines 888–900, covering `Capturing` through `DispatchReleased`). `mj-core/src/recovery_gate.rs` defines `RecoveryGate` with `try_start`, `enter_foreground`, `subscribe`, and `wait_for_background_release` (lines 807–833). `wait_for_background_release` waits for every blocker of `BackgroundWork::WorkerObservation` and must never be awaited while holding a `WorkerPermit`.

2. `mj-client`: `mj-client/src/session.rs:36-41` defines `ManagedSessionView` (in-memory view published by `SessionActor` to subscribers including `continuation.rs`).

3. `mj-session-runtime`: `mj-session-runtime/src/session_manager/move_ownership.rs` defines `classify_orphaned_in_place_move_hold` (lines 21–52), `set_move_queue_hold` (lines 91–110), `MoveMutationGuard` (lines 112–151, reserved for every Move lifecycle at `mj-daemon/src/daemon/lifecycle.rs:701-703`), and `move_refuses_command` (lines 153–165). `mj-session-runtime/src/session_manager/actor.rs` runs `SessionActor`, calling `reopen_subagent_admission_after_move` (lines 2281–2403) only inside `if connection.is_none()` at line 2222. The actor's main `tokio::select!` loop (lines 432–470) handles `Event::Returned` (lines 556–613), `Event::OwnerChanged` (lines 457–463, armed only for `recovery_waiting`), and `Event::Tick` (lines 627–730).

4. `mj-controller`:
   - `mj-controller/src/controller/move_session.rs` owns all Move mutations: `restore_move_queue_hold` (lines 118–123), `finish_move_result` (lines 2478–2690), `save_in_place_move_outcome` (lines 2915–2938), `reconcile_cancelled_in_place_move` (lines 2940–3089), `recover_move_managed_controlled` (lines 3091–3179, plus unreachable `DispatchReleased` arm at lines 3467–3492), and `execute_move` (lines 3784–4440, with `if !operation.queue_admission_started` at line 3793, fence write + hold RPC at lines 3999–4028, `Committed` wait at lines 4056–4081, `DispatchReleased` commit + release at lines 4365–4375, and post-hold failure settlement at lines 4378–4421).
   - `mj-controller/src/controller/resume/repair.rs` defines `release_settled_in_place_hold` (lines 134–173) and `repair_existing_environment` (lines 176–344, called from `resume.rs:2036`, `recover_missing_parent_data` at `repair.rs:551`, and `recover_missing_checkout` at `repair.rs:1334`). `mj-controller/src/controller/container_upgrade.rs:24` (`reconnect_legacy_restart`) also calls `release_settled_in_place_hold`. Full-restore Resume paths (`Absent`, `Stopped`, `Lost`) live in `mj-controller/src/controller/resume.rs`.

5. `mj-daemon`:
   - `mj-daemon/src/daemon/session_move.rs:533-630` (`recover_moves`) runs startup Move recovery (currently skipping `!operation.is_active() && owner.is_none()` at line 558).
   - `mj-daemon/src/daemon/continuation.rs:515-575` receives every `SessionManagerUpdate` and holds `Arc<RuntimeState>`.
   - `mj-daemon/src/daemon/terminal_operations.rs:427-441` (`terminal_cancel_lifecycle`), `mj-daemon/src/daemon/views.rs:135-172` (`cancel_lifecycle_with_intent` / `cancel_lifecycle_if_active`), and `mj-daemon/src/server_runtime/run.rs:401-420` (`ControllerAction::Cancel`) handle cancellation.
   - `mj-daemon/src/daemon/resume.rs:255-265` resolves non-queue-started Moves after Resume.

6. `mj-tui` and `mj-cli`:
   - `mj-tui/src/dialogs/render.rs:111-121`, `mj-tui/src/dialogs.rs:2027-2034`, and `mj-cli/src/dashboard/actions.rs:1526-1638` implement `Confirmation::RecoverMove`.
   - `mj-cli/src/main.rs:397-445` (`MoveArgs`) and `2115-2145` (`print_move_human`) implement `mj move`.

A "store fence" means `MoveOperation::in_place_expected_store_id == Some(store_id)`. A "plain hold" means an `InPlaceMoveHold` with `!hold.harness_restarted && hold.reload_phase.is_none()`.

## Plan of Work

### Milestone 1: Controller fixes and CLI `interrupted` output

Goal: Make the Move controller's hold, retry, cancellation, `DispatchReleased`, and store-mismatch settlement paths complete and consistent, without modifying `mj-worker/src/relay/commands.rs`.

1. **Lost-ack hold RPC classification (`mj-controller/src/controller/move_session.rs:4005-4028`):**
   - Add `fn hold_rpc_error_proves_not_held(error: &anyhow::Error) -> bool` returning `true` only when `error.downcast_ref::<crate::worker_client::RelayRejected>()` has code `InvalidRequest`, `InvalidState`, or `IncompatibleProtocol`.
   - On `hold_in_place_move_dispatch` error: only reopen sub-agent admission and clear `in_place_expected_store_id` / `in_place_held_command_ids` when `hold_rpc_error_proves_not_held(&err)` (and `reopened.is_ok() && !had_prior_expected_store_id && !operation.in_place_harness_restarted`). On ambiguous errors (`Internal`, `RelayTransportDead`, timeout, decode error), keep the fence and leave sub-agent admission closed so `finish_move_result` (`2522–2538`) returns `"interrupted"` with `awaits_worker_reload() == true`.

2. **Centralize process-local queue hold cleanup (`mj-controller/src/controller/move_session.rs`):**
   - Call `restore_move_queue_hold(operation)` inside `save_in_place_move_outcome` (`2915–2938`), inside `finish_move_result` right after `save_move_outcome` (`2652–2656`), and after saving `operation` in `finish_in_place_dispatch_released_on_relay` and `retire_dead_in_place_move_after_full_restore`. Any transition to `queue_admission_finished = true` (or `!queue_admission_started`) clears `PendingQueue` before `MoveMutationGuard` drops.

3. **Extract `finish_in_place_dispatch_released_on_relay` and fix `DispatchReleased` retry & mismatch (`mj-controller/src/controller/move_session.rs`):**
   - Implement `pub(in crate::controller) async fn finish_in_place_dispatch_released_on_relay(&mut self, operation: &mut MoveOperation, conn: &mut StandaloneSession) -> Result<()>`:
     - Inspect live `status = conn.client.status().await?` (or fresh `conn.snapshot()`). Let `live_store_id = status.store_id.as_deref()`.
     - Decide whether to send `release_in_place_move_dispatch`:
       - If `operation.in_place_expected_store_id.as_deref() == live_store_id` and `live_store_id` is `Some(store_id)`: call idempotent `conn.client.release_in_place_move_dispatch(&operation.operation_id, store_id).await?` (preserves idempotent release on both sides of the crash boundary, matching `controller_tests/move_session.rs:1299`).
       - Else if `status.in_place_move_hold.as_ref().is_some_and(|h| h.operation_id == operation.operation_id)` and `live_store_id` is `Some(store_id)`: release against the live `store_id`.
       - Else (`store_id` mismatched and the recreated store has no hold for this operation): skip the release RPC and proceed to complete.
     - Reopen sub-agent admission (`conn.set_subagent_admission(true).await`, tolerating legacy `InvalidRequest` as in `actor.rs:2392-2400`) when `self.source_has_request_queue(&id)`.
     - Best-effort `drain_retired_logins` (same warning pattern as `4422–4428`).
     - Set `operation.phase = MovePhase::Completed`, `operation.in_place_expected_store_id = None`, `operation.in_place_held_command_ids.clear()`, `operation.queue_admission_finished = true`, `operation.updated_at = now()`, save via `save_move_operation(operation)?`, and call `restore_move_queue_hold(operation)`.
   - Route user retries of `DispatchReleased`: in `execute_move` BEFORE `if !operation.queue_admission_started` (`3793`), if `operation.in_place && operation.phase == MovePhase::DispatchReleased`, lease `source_relay` if not already held, call `finish_in_place_dispatch_released_on_relay(operation, conn).await?`, and return `Ok(())` so `finish_move_result` clears `MOVE_FAILURE_PREFIX` in `sessions.last_error`.
   - Route `recover_move_managed_controlled`'s `DispatchReleased` branch (`3132–3162`) through `finish_in_place_dispatch_released_on_relay`.
   - Delete the unreachable cross-target `MovePhase::DispatchReleased` arm at `3467–3492`.

4. **Extract `reconcile_in_place_move_on_relay` with `Committed` wait, store-mismatch settlement, and `Failed` support (`mj-controller/src/controller/move_session.rs:2940-3179`):**
   - Extract the `InPlaceReloadPhase::Committed` wait loop (`4056–4081`) into `wait_for_committed_in_place_reload(conn, operation_id, executor) -> Result<RelayOperationalState>`.
   - Factor the connected-relay fenced settlement (`3024–3081`) into `pub(in crate::controller) async fn reconcile_in_place_move_on_relay(&mut self, operation: &mut MoveOperation, conn: &mut StandaloneSession, executor: &(impl CommandExecutor + Sync), terminal_phase: MovePhase) -> Result<InPlaceMoveReconciliation>`:
     - Wait via `wait_for_committed_in_place_reload` if a matching hold is in `InPlaceReloadPhase::Committed`.
     - Check `store_matches = status.store_id.as_deref() == Some(expected_store_id.as_str())`:
       - If `store_matches`: require any live hold to belong to `operation.operation_id`; inspect `hold`.
       - If `!store_matches`: treat `hold` as `None` (the recreated relay store proves the old hold no longer exists) and fall through to `committed_in_place_launch` (`3039–3040`) to determine `started`, skipping `release_in_place_move_dispatch_checked` (unless the live store unexpectedly carries this operation's hold, in which case release against `live_store_id`).
     - If `hold.reload_phase` is `FailedAfterCommit { message }`: call `settle_in_place_reload_failure` (which sets `session` to destination `Error` and clears the fence), then release the settled hold unchecked (`release_in_place_move_dispatch_checked(&operation.operation_id, &live_store_id, None).await?`), reopen sub-agent admission if `reopen_admission`, and return `Ok(InPlaceMoveReconciliation::Resolved { message })` (Wait: verify callers — in `reconcile_cancelled_in_place_move` / `recover_move_managed_controlled` this reports the reload failure message, and in Resume `repair_existing_environment` the subsequent `mark_worker_connected` publishes the repaired worker as `Running` on the destination with `last_error = None`!).
     - For plain or `Started` (or mismatch-treated-as-no-hold): apply destination if `started`, call `release_in_place_move_dispatch_checked` when `store_matches` (or live hold matches), reopen admission if `reopen_admission`, drain retired logins if `started`, clear `pending_retired_login` if `!started`, clear `in_place_expected_store_id` & `in_place_held_command_ids`, set `operation.phase = terminal_phase`, set `operation.queue_admission_finished = true` when `terminal_phase == MovePhase::Cancelled`, and persist via `self.save_in_place_move_outcome(operation)?` (which calls `restore_move_queue_hold`).
   - In `recover_move_managed_controlled` (`3163–3179`):
     - If `operation.cancellation_requested || operation.phase == MovePhase::Cancelled`: reconcile with `MovePhase::Cancelled`.
     - Else if `operation.phase == MovePhase::Failed && operation.awaits_worker_reload()`: reconcile with `MovePhase::Failed` (without re-executing the Move).
     - Else (active non-cancelled fenced Move): lease the relay; if `operation.in_place_expected_store_id` is `Some(recorded)` and the live relay's `store_id` differs from `recorded`, settle as `MovePhase::Failed` through `reconcile_in_place_move_on_relay` instead of falling into `execute_move` (which can only bail at `3991`). Otherwise continue into `execute_move` as today.

5. **CLI `interrupted` human output (`mj-cli/src/main.rs:2126-2129`):**
   - For `"interrupted"`: if `outcome.error.is_some() || outcome.recovery.is_some()`, print `"Move interrupted for {} (operation {}){}{}"` including error and recovery guidance; fall back to `"Move for {} will continue after daemon upgrade. (operation {})"` only when both are `None`.

### Milestone 2: Daemon runtime recovery trigger, startup coverage, and dormant cancel

Goal: Drive `recover_move_managed_controlled` on startup, fresh worker connection, and dormant cancel, with zero retry loops and reachable TUI + CLI cancel surfaces.

1. **Per-connection identity on `ManagedSessionView` (`mj-client/src/session.rs:36-41`, `mj-session-runtime/src/session_manager/actor.rs`):**
   - Add `pub connection_generation: u64` to `ManagedSessionView` (default `0`).
   - In `run_session_actor`, track `connection_generation: u64 = 0`. Increment `connection_generation = connection_generation.wrapping_add(1).max(1)` strictly when `sync_actor_connection_reads` creates a fresh `StandaloneSession::connect(target)` (`actor.rs:2219-2251`). Pass `connection_generation` into every `ManagedSessionView` published for that connection (including `Event::Returned` and `Event::Policy` without incrementing it!).

2. **Startup recovery (`mj-daemon/src/daemon/session_move.rs:536-565`):**
   - Update line 558 to `if !operation.is_active() && !operation.awaits_worker_reload() && owner.is_none() { continue; }` so startup recovery settles inactive fenced rows (`Failed`/`Cancelled`) too.

3. **Daemon runtime trigger (`mj-daemon/src/daemon/session_move.rs`, `mj-daemon/src/daemon/continuation.rs`):**
   - On `RuntimeState`, add `fenced_move_recovery: Mutex<BTreeMap<String, FencedMoveRecoveryState>>` tracking:
     - `operation_id: String`
     - `phase: MovePhase`
     - `cancellation_requested: bool`
     - `last_admitted_generation: Option<u64>`
     - `consecutive_failures: u32`
     - `next_allowed_at: Option<tokio::time::Instant>`
   - Implement `RuntimeState::maybe_recover_fenced_in_place_move(self: &Arc<Self>, session_id: &str, connection_generation: Option<u64>, force: bool)`:
     - Inspect committed state (`self.owner()`): load `op = committed.moves.get(session_id)` and `session_state`.
     - If `op` is absent or neither `op.awaits_worker_reload()` nor `(op.in_place && op.phase == MovePhase::DispatchReleased)`: remove any entry in `fenced_move_recovery` for `session_id` and return.
     - If `move_recovery_owner(session_state, close_requested) == Some(MoveRecoveryOwner::Close)`: return.
     - Under `fenced_move_recovery` lock (without mutating yet!):
       - If entry exists for `session_id` with different `operation_id`, `phase`, or `cancellation_requested`, reset `consecutive_failures = 0`, `next_allowed_at = None`, `last_admitted_generation = None`.
       - If `!force`:
         - Require `let Some(gen) = connection_generation.filter(|&g| g != 0)` (fresh connected view only).
         - If `entry.last_admitted_generation == Some(gen)`: return (at most one automatic attempt per `(operation_id, connection_generation)`).
         - If `entry.next_allowed_at.is_some_and(|at| tokio::time::Instant::now() < at)`: return (backoff between consecutive timeout-reconnect failures).
     - Acquire deferrable upgrade admission `let Ok(guard) = mj_controller::upgrade::gate().enter_unless_draining("in-place Move recovery") else { return; }`.
     - Call `self.admit_lifecycle(session_id, LifecycleKind::Move, LifecycleStart { origin: Automatic, request_key: None, control: None, phase, move_operation_id: Some(op.operation_id.clone()), deferrable_admission: Some(guard), holds_through_drain: false, resume_workspace_id: None }, ...)` — letting `admit_lifecycle` be the single running-lifecycle check!
     - **Only if `admit_lifecycle` returns `Ok(result)`**: record `last_admitted_generation = connection_generation` (updating `operation_id`, `phase`, `cancellation_requested`) in `fenced_move_recovery`. When the spawned supervisor finishes `wait_lifecycle_result(result)`:
       - If outcome is `"completed"` or the Move row is now resolved / no longer fenced: clear `fenced_move_recovery` entry for `session_id`.
       - Otherwise (failed / interrupted): increment `consecutive_failures` and set `next_allowed_at = Some(Instant::now() + fenced_recovery_backoff(consecutive_failures))` (using the same exponential backoff schedule as actor `reconnect_delay`).
   - Wire into `mj-daemon/src/daemon/continuation.rs` (`spawn_with_gate`): whenever a `SessionManagerUpdate` arrives with `view.connected && view.connection_generation != 0`, call `state.maybe_recover_fenced_in_place_move(&id, Some(view.connection_generation), false)`. (Do NOT add a lifecycle-finish trigger or seeding.)

4. **Dormant cancel in daemon + TUI + CLI:**
   - Add `RuntimeState::cancel_lifecycle_or_dormant_move(self: &Arc<Self>, session_id: &str) -> Result<CancelOutcome>` (distinguishing `CancelledActive`, `StartedDormantCancel`, `CompletingDispatchReleased`, `NotRunning`):
     - Keep today's order: persist `request_move_cancellation(session_id)` FIRST (inside `spawn_blocking`), then check `cancel_lifecycle_if_active(session_id)`.
     - If active: return `Ok(CancelOutcome::CancelledActive)`.
     - If no active lifecycle: load `load_move_operation(session_id)?`; if `op.in_place && op.phase == MovePhase::DispatchReleased` -> clear backoff/dedup for `session_id`, admit forced Move recovery (`maybe_recover_fenced_in_place_move(session_id, None, true)`), return `Ok(CancelOutcome::CompletingDispatchReleased)`.
     - Else if `op.awaits_worker_reload()` (and not `MoveRecoveryOwner::Close`) -> clear backoff/dedup for `session_id`, admit forced Move recovery, return `Ok(CancelOutcome::StartedDormantCancel)`.
     - Else: return `Ok(CancelOutcome::NotRunning)`.
   - Wire `terminal_cancel_lifecycle` (`mj-daemon/src/daemon/terminal_operations.rs:427-441`) and `ControllerAction::Cancel` (`mj-daemon/src/server_runtime/run.rs:401-420`) through `cancel_lifecycle_or_dormant_move`. On `CompletingDispatchReleased`, push/return a clear message/notice stating that the Move already committed dispatch release and is completing rather than cancelling.
   - **TUI (`mj-tui/src/dialogs/render.rs:111-121`, `mj-tui/src/dialogs.rs:2027-2034`, `mj-cli/src/dashboard/actions.rs`):** In `Confirmation::RecoverMove { operation }`, when `operation.awaits_worker_reload() && !operation.queue_admission_started`, include a `"Cancel move"` button (`DashboardAction::CancelMove { session_id }`) that calls `daemon.cancel_lifecycle(session_id)` and sets an appropriate status notice.
   - **CLI (`mj-cli/src/main.rs:397-445`):** Add `--cancel` to `MoveArgs` (conflicting with destination/profile/target change options) that connects to the daemon, calls `cancel_lifecycle(session_id)`, and prints the outcome cleanly.

### Milestone 3: Session actor simplification and event-driven retry

Goal: Keep the session actor strictly focused on unfenced worker-side holds and sub-agent admission reopen, with gate-release and `Event::Returned` retry and zero DB writes.

1. **Classifier (`mj-session-runtime/src/session_manager/move_ownership.rs:21-52`):**
   - Simplify line 28 to `if owner.is_some_and(|op| op.is_active() || op.awaits_worker_reload()) { return OwnedByActiveMove; }`.
   - Remove the now-dead `MovePhase::DispatchReleased` arm from `settled` (`34`, leaving `op.phase == MovePhase::Completed` and settled `FailedAfterCommit`).
   - Result: any active or fenced matching Move is Move-owned; the actor never releases a hold while a fence exists.

2. **Actor repair retry (`mj-session-runtime/src/session_manager/actor.rs`):**
   - In `reopen_subagent_admission_after_move` (`2281–2403`):
     - Update `move_active` (`2338–2340`) to `current_move.as_ref().is_some_and(|op| op.in_place && (op.is_active() || op.awaits_worker_reload()))`. Keep reopening sub-agent admission on `KeepUnsettled` (unrelated foreign hold).
     - Return `Result<AdmissionRepairOutcome>` with `Done { worker_mutated: bool }` or `GateBusy(RefusalCause)`.
     - On transport/timeout errors during `release_in_place_move_dispatch_checked` (not a `RelayRejected`), return `Err(error)` so the actor drops the unusable connection and reconnects cleanly instead of keeping a dead connection.
     - Ensure any `WorkerPermit` is dropped before returning `GateBusy`.
   - In `run_session_actor`:
     - Track `repair_waiting: Option<RefusalCause>` and subscribe `repair_owner_changes = updates.session_gate.subscribe()`.
     - Add `Event::RepairGateReady(bool)` to the inner `tokio::select!`, armed when `repair_waiting.is_some() && connection.is_some()`, awaiting `updates.session_gate.wait_for_background_release(&target.session_id, BackgroundWork::WorkerObservation, &mut repair_owner_changes)` (for `SessionHeld`) or `crate::upgrade::gate().wait_after_draining()` (for `DaemonDraining`).
     - On `Event::RepairGateReady(ready)`: clear `repair_waiting`; if `ready` and `connection` is `Some`, run `reopen_subagent_admission_after_move` (re-arming `repair_waiting` if `GateBusy`, publishing refreshed snapshot if `worker_mutated`, or dropping `connection = None` and scheduling immediate reconnect on `Err`).
     - On `Event::Returned(Some(_))`: after restoring `connection`, if `connection` is `Some`, run `reopen_subagent_admission_after_move` (arming `repair_waiting` on `GateBusy`, publishing refreshed snapshot if `worker_mutated`); if `connection` is `None`, clear `repair_waiting = None`.

### Milestone 4: Resume integration (and leaving Restart unblocked)

Goal: Reconcile matching in-place Moves through the controller on `mj resume`, retire dead fences on full restore, and guard `daemon/resume.rs:255-265` without blocking `mj restart`.

1. **Pre-staging `FailedAfterCommit` check and post-attach reconciliation (`mj-controller/src/controller/resume/repair.rs`, `mj-controller/src/controller/container_upgrade.rs`):**
   - Near the top of `repair_existing_environment` (before re-staging a dead or failed worker at line 269): if `load_move_operation(session_id)?` is `Some(mut op)` with `op.awaits_worker_reload()`, probe `self.committed_in_place_failure(&op, executor)`: if `Some(failure)`, call `self.settle_in_place_reload_failure(&mut op, failure)?` immediately so the subsequent worker restart stages the committed destination profile rather than the old source profile.
   - Replace `release_settled_in_place_hold` with `reconcile_in_place_move_for_repair(&mut self, session_id: &str, relay: &mut StandaloneSession, executor: &(impl CommandExecutor + Sync)) -> Result<ManagedSessionSnapshot>`:
     - Sync `relay` and load `current_move = crate::database::load_move_operation(session_id)?`.
     - Route strictly by what the row needs:
       1. `op.in_place && op.phase == MovePhase::DispatchReleased`: call `self.finish_in_place_dispatch_released_on_relay(&mut op, relay).await?` (handles mismatch cleanly per Milestone 1).
       2. `op.awaits_worker_reload()`: call `self.reconcile_in_place_move_on_relay(&mut op, relay, executor, MovePhase::Cancelled).await?` (waits on `Committed`, settles `FailedAfterCommit` + releases hold unchecked, applies destination for `Started`, releases plain hold, settles `store_id` mismatch via `committed_in_place_launch`, clears fence, reopens sub-agent admission). For `FailedAfterCommit`, the subsequent `mark_worker_connected` publishes the final repaired session as `SessionState::Running` on the destination profile with `last_error = None` and `operation.phase = MovePhase::Failed`, `in_place_expected_store_id = None`.
       3. Unfenced (`!op.awaits_worker_reload()`) AND `op.in_place && !op.is_resolved() && (op.is_active() || op.cancellation_requested)`: run the existing unfenced cancellation check (`!op.in_place_harness_restarted && committed_in_place_launch.is_none()`), clear `pending_retired_login`, reopen sub-agent admission on `relay`, mark `Cancelled` + `queue_admission_finished = true`, save via `save_in_place_move_outcome`.
       4. Unfenced `Failed`, `Completed`, non-in-place, or absent: run the existing unfenced `classify_orphaned_in_place_move_hold` release (preserving `repair_releases_settled_failed_hold_but_keeps_unsettled_started_hold` for unrelated foreign holds) and reopen sub-agent admission on `relay` when `self.source_has_request_queue(session_id)`.
     - Resync `relay` if mutated and return the fresh snapshot.
   - Call `reconcile_in_place_move_for_repair` from both `repair_existing_environment` (`repair.rs:308`) and `reconnect_legacy_restart` (`container_upgrade.rs:24`).

2. **Full-restore Resume branches (`mj-controller/src/controller/resume.rs`):**
   - Add `retire_dead_in_place_move_after_full_restore(session_id: &str, reason: &str) -> Result<()>` called after full-restore provisioning (`Absent` with checkpoint, `Stopped`, `Lost`) and when an `Absent` session with no checkpoint transitions to `Lost`:
     - If `load_move_operation(session_id)?` is `Some(mut op)` with `op.in_place && !op.is_resolved()`: clear `in_place_expected_store_id` & `in_place_held_command_ids`, clear `pending_retired_login`, set `phase = MovePhase::Completed` + `error = None` if `op.phase == MovePhase::DispatchReleased` else `MovePhase::Cancelled` + `error = Some(reason.into())`, set `queue_admission_finished = true`, save, and call `restore_move_queue_hold(&op)`.
   - Keep `RetainedContainerMissing` routing through `reconcile_in_place_move_for_repair` on its restarted worker rather than blindly clearing (since retained mounts may hold a committed launch).

3. **Post-Resume daemon write (`mj-daemon/src/daemon/resume.rs:255-265`):**
   - Guard with `if let Some(mut operation) = load_move_operation(&session_id)? && !operation.queue_admission_started && !operation.awaits_worker_reload() && !operation.is_resolved()`. Unfenced `Failed` in-place Moves and cross-target Moves continue resolving cleanly, while controller-reconciled in-place rows (already `is_resolved()`) and any fenced row are never clobbered.

4. **Leave `mj-daemon/src/daemon/restart.rs:241-247` unblocked:**
   - Do not add `awaits_worker_reload()` refusal to `restart.rs`; Restart remains the user's escape hatch and Milestone 1's store-mismatch settlement automatically cleans up on the next connection.

### Milestone 5: Focused behavioral regression tests, lint/fmt, review, and CI

Add only behavioral tests covering real failure modes (no tests restating code tables):

1. **Lost `HoldInPlaceMoveDispatch` reply & post-commit `Internal` error (`mj-controller/src/controller/move_session/tests.rs` + `mj-worker/src/stand_in_relay.rs`):** Stand-in drops the hold reply once or returns `RelayErrorCode::Internal`; assert Move returns `"interrupted"`, keeps `in_place_expected_store_id`, leaves sub-agent admission closed, and retry reuses the same `operation_id` and completes; assert pre-commit `InvalidState` / `InvalidRequest` clears the fence and reopens admission.
2. **`DispatchReleased` user retry, recovery, `PendingQueue`, and store mismatch (`mj-controller/src/controller/move_session/tests.rs` / `mj-daemon/src/controller_tests/move_session.rs`):**
   - Retrying an interrupted `DispatchReleased` in-place Move routes to `finish_in_place_dispatch_released_on_relay` (does NOT suspend), clears `MOVE_FAILURE_PREFIX` in `sessions.last_error`, clears `move_has_pending_queue` / `move_owns_session`, and lets prompts submit.
   - Store-id mismatch: assert `DispatchReleased` completes, and assert both a cancelled fenced row and an active non-cancelled fenced row settle cleanly (deciding `started` from `committed_in_place_launch`) rather than refusing.
3. **Daemon runtime trigger, backoff, startup inactive fenced row, and dormant cancel (`mj-daemon/src/daemon/tests.rs`):**
   - Failed Move does NOT auto-retry on the returned-lease `connected: true` view; a fresh worker connection (`connection_generation` incremented) DOES trigger recovery once; a refused `admit_lifecycle` does NOT burn the generation slot; repeated timeout-reconnect failures back off.
   - Startup recovery settles an inactive fenced `Failed`/`Cancelled` row without re-executing the Move.
   - Dormant cancel (`terminal_cancel_lifecycle` and `ControllerAction::Cancel`) starts recovery for a dormant fenced Move, and reports completion (not cancellation) for a dormant `DispatchReleased` Move.
4. **Actor gate-busy then free and `awaits_worker_reload()` ownership (`mj-session-runtime/src/session_manager/tests.rs` / `mj-daemon/src/controller_tests/move_session.rs`):**
   - Unfenced orphaned plain hold while `SessionAdmission` is held -> actor keeps connection and defers (`repair_waiting`); dropping `SessionAdmission` immediately releases the hold and reopens `subagent-admission.json`.
   - Matching fenced inactive plain hold -> actor classifies `OwnedByActiveMove` and does not touch the hold.
5. **Resume over each hold state (`mj-controller/src/controller/move_session/tests.rs` + `mj-daemon/src/daemon/tests.rs`):**
   - `Error` session with matching fenced plain hold, `Started` hold, `Committed` hold transitioning to `Started`, `FailedAfterCommit` hold (asserting final repaired session is `Running` on destination with `last_error = None`, Move `Failed`, fence cleared, hold gone, admission reopened), and unfenced `Failed` row (asserting Resume still resolves it via `daemon/resume.rs`).
   - Existing `repair_releases_settled_failed_hold_but_keeps_unsettled_started_hold` passes unchanged.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/1cf08d284cceddee0b7aa509b82df7c1`:

1. Milestone 1 validation:
   - `cargo test -p brokk-mj-controller move_session::`
   - `cargo test -p brokk-mj-daemon controller_tests::move_session::`
2. Milestone 2 validation:
   - `cargo test -p brokk-mj-daemon daemon::tests::` (targeted Move/cancel/recovery filters)
   - `cargo test -p brokk-mj-tui dialogs` and `cargo test -p brokk-mjolnir` (CLI Move flag/output checks)
3. Milestone 3 validation:
   - `cargo test -p brokk-mj-session-runtime`
   - `cargo test -p brokk-mj-daemon controller_tests::move_session::`
4. Milestone 4 validation:
   - `cargo test -p brokk-mj-controller resume::`
   - `cargo test -p brokk-mj-controller move_session::`
   - `cargo test -p brokk-mj-daemon daemon::tests::` (targeted Resume/fenced-close filters)
5. Final gate:
   - `cargo clippy -p brokk-mj-core -p brokk-mj-client -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon -p brokk-mj-tui -p brokk-mjolnir --all-targets -- -D warnings`
   - `cargo fmt --all -- --check`
   - Commit directly to `master`, call `request_review`, address/override findings per policy, push to `origin/master`, and check `gh run list --branch master --workflow CI --limit 3`.

## Validation and Acceptance

Acceptance requires every behavioral test in Milestone 5 to fail on `be613182c` (or cover a previously broken path) and pass after implementation, with zero regressions in existing test suites, clean `clippy --all-targets -- -D warnings`, clean `cargo fmt --all -- --check`, clean pre-push review, and green CI on `origin/master`.

## Idempotence and Recovery

No SQLite schema migration or relay wire-protocol bump is required; `mj-worker/src/relay/commands.rs` is untouched. Every Move recovery lifecycle and worker release RPC is idempotent across restarts and handoffs; the daemon runtime trigger admits recovery with deferrable upgrade admission so daemon handoff cancels it cleanly and the replacement daemon's startup recovery finishes it. Rolling back is a clean `git revert`.

## Artifacts and Notes

- Initial recon report: `.mj/agents/6eb1f9923b3de4aaa4a756fe2941699d/recon-1722.md`.
- Implementation and validation notes (2026-12-01): `.mj/agents/c3a204ead7b8606c4be8b4b6efcb28c6/implementation-report.md`.
- MJ Advisor first-pass and second-pass reviews (2026-11-30) and three independent verification reports; all findings reflected in `Surprises & Discoveries`, `Decision Log`, and `Plan of Work`.

## Interfaces and Dependencies

In `mj-client/src/session.rs`:

    pub struct ManagedSessionView {
        pub attention: mj_core::attention::SessionAttention,
        pub snapshot: Option<ManagedSessionSnapshot>,
        pub connected: bool,
        pub connection_generation: u64,
        pub error: Option<ViewError>,
    }

In `mj-controller/src/controller/move_session.rs`:

    fn hold_rpc_error_proves_not_held(error: &anyhow::Error) -> bool;

    pub(in crate::controller) async fn finish_in_place_dispatch_released_on_relay(
        &mut self,
        operation: &mut MoveOperation,
        conn: &mut crate::session_manager::StandaloneSession,
    ) -> Result<()>;

    pub(in crate::controller) async fn reconcile_in_place_move_on_relay(
        &mut self,
        operation: &mut MoveOperation,
        conn: &mut crate::session_manager::StandaloneSession,
        executor: &(impl CommandExecutor + Sync),
        terminal_phase: MovePhase,
    ) -> Result<InPlaceMoveReconciliation>;

In `mj-daemon/src/daemon/session_move.rs`:

    pub(super) enum CancelLifecycleOutcome {
        CancelledActive,
        StartedDormantCancel,
        CompletingDispatchReleased,
        NotRunning,
    }

    pub(super) fn maybe_recover_fenced_in_place_move(
        self: &Arc<Self>,
        session_id: &str,
        connection_generation: Option<u64>,
        force: bool,
    );

    pub async fn cancel_lifecycle_or_dormant_move(
        self: &Arc<Self>,
        session_id: &str,
    ) -> Result<CancelLifecycleOutcome>;

---

**Revision Note (2026-11-30, Revision 2):** Folded MJ Advisor's second-pass review into the Option B ExecPlan: replaced the `op_updated_at` dedup key and lifecycle-finish seeding with `ManagedSessionView::connection_generation` + `reconnect_delay` backoff recorded only after `admit_lifecycle` succeeds; changed `store_id` mismatch handling from refusal to settlement (verified `move_session.rs:3025` via `git log -S` as a `6b63b36c4` guard with no refusal test); routed Resume repair by row state (settling `committed_in_place_failure` before worker restart and keeping `daemon/resume.rs` guarded by `!awaits_worker_reload() && !is_resolved()`); added dormant-cancel surfaces in TUI `RecoverMove` and CLI `mj move --cancel` while leaving `mj restart` unblocked; simplified actor cleanup by dropping `WaitingForRelayChange`, keeping `KeepUnsettled` admission reopen, and reducing the classifier to `op.is_active() || op.awaits_worker_reload()`; and centralized `restore_move_queue_hold` in `save_move_outcome`/`save_in_place_move_outcome`.
