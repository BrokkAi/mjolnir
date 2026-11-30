# Unblock dead or cancelled-Move sessions stuck in Closing (#1709)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This document must be maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

When an in-place Move (the only Move type sub-agents can run) is cancelled while `in_place_expected_store_id` is absent, Move startup recovery currently exits with `"in-place Move was cancelled; dispatch hold released"` without setting `queue_admission_finished = true`. The Move remains `Cancelled` and unresolved forever. Every subsequent close attempt hits `settle_superseded_move_for_close`, which refuses with `UnsealedMoveSource` (`Suspension could not establish a sealed Move checkpoint. Resume the session to repair its runtime, then retry suspension...`), while background worker recovery is suppressed every thirty seconds and a parent orchestrator cannot hand back. A second dead end occurs when a fenced cancelled in-place Move's worker dies (recovery currently requires an already-live connection), and a third occurs when a parent repeatedly closes a session already in `Error` with an unresolved Move, cycling `Error → Closing → Error` while receiving `Resume` guidance that a parent agent cannot invoke over MCP.

After this change, Move recovery resolves an unfenced cancelled in-place Move after reopening admission on a reachable live worker or proving that the worker is dead, without starting a worker, converging already-stuck `#1709` rows in one daemon restart. Only a matching Close marker permits automatic Close recovery; every other Move-owned `Closing` row becomes `Error` with its placement retained, even when legacy consent exists. For fenced cancelled in-place Moves whose worker died, one shared Move-owned reconciliation function handles both startup recovery (without launching workers on down targets) and Close (reopening the relay checkpoint-only under Close's held admission to verify and release the hold). Cross-target Moves keep `#1542`'s strict unsealed-source protection unchanged, and repeated closes on an already-`Error` session preflight the Move gate before writing `Closing`, returning actionable guidance (including telling a parent agent that it can hand back now and naming the verified user recovery command `mj resume`).


## Progress

- [x] (2026-11-30 13:55Z) Completed initial codebase reconnaissance of Move, Close, failure publication, startup recovery, and `#1542` decisions.
- [x] (2026-11-30 14:15Z) Incorporated MJ Advisor's review and live-incident log findings (`.mj/agents/7a4333f329d867095940a7c6da9d19dd/plan-review.md`) and verified code paths against `HEAD` (`91a4916b9`).
- [x] (2026-11-30 14:28Z) Split in-place dispatch-hold ownership redesign (lost-ack fence clearing + actor fresh-connect orphan retry) into separate follow-up issue `#1722` and updated ExecPlan to v3 addressing all MJ Advisor v2 review items.
- [x] (2026-11-30) Milestone 1: Resolve unfenced cancelled in-place Moves in Move recovery without starting a worker, after verifying admission safety, fixing the live `#1709` incident and converging already-stuck database rows in one restart.
- [x] (2026-11-30) Milestone 2: Extract shared Move-owned fenced-cancellation reconciliation (`reconcile_cancelled_in_place_move`) shared by startup recovery (`allow_checkpoint_only_reopen = false`) and Close (`allow_checkpoint_only_reopen = true`), keeping `#1542` cross-target protection unchanged.
- [x] (2026-11-30) Milestone 3: Preflight repeated closes on `Error` sessions before writing `Closing`, surface verified user recovery (`mj resume`) and parent handback guidance, add hard-won `#1709` and end-to-end recovery regressions, and validate touched crates.
- [x] (2026-11-30) Round-1 review fixes: reopen or safely verify unfenced subagent admission, retain committed destination launch on checkpoint-only reopen, and recheck legacy close ownership after lifecycle admission.
- [x] (2026-11-30) Round-2 review fix (superseded in round 4): require a matching Close marker or persisted Suspend consent before teardown after Move recovery; settle bare Move-owned Closing rows to Error without retiring their placement.
- [x] (2026-11-30) Round-3 review fixes: atomically publish in-place cancellation with its Closing disposition, and refuse checkpoint-only worker reopen while any pending reload record exists.
- [x] (2026-11-30) Round-4 review: remove deferred legacy Close recovery; only an exact Close marker retains ownership, and skip ineligible Error children before parent-suspension preflight.
- [x] (2026-11-30) Round-5 review: reject a foreign installed launch before checkpoint-only restart, preserve an existing unclaimed launch, and settle fenced Move-owned Closing failures to Error without removing the fence.






## Surprises & Discoveries

- Observation: A legacy in-place Move could leave a session in `Closing` without a Close marker. Round 4 eliminates ambiguous legacy-consent recovery: any such Move-owned row becomes Error and keeps its target until an explicit action.
  Evidence: `in_place_move_outcome_requires_durable_close_authority` and the two `stuck_cancelled_in_place_move` scenarios.

- Observation: Subagent admission can already be durably closed before the Move records its dispatch fence, and a failed hold can also leave it closed. An unfenced cancellation therefore needs to reopen the reachable worker's admission or prove the worker dead before resolving. A failed reopen preserves the fence when the hold request itself fails.
  Evidence: `reopen_unfenced_move_admission`, `cancelled_unfenced_move_reopens_live_subagent_admission`, and `cancelled_unfenced_move_alive_unreachable_keeps_move_unresolved`.

- Observation: An installed destination `launch.json` may be the only surviving proof of the committed reload and its AWS environment; generating a source launch during checkpoint-only restart destroys that proof. Close retains an installed launch with no Move owner or a matching owner, changing only its run mode, and refuses a foreign owner. The real-worker regression covers both destination AWS profile and absent profile.
  Evidence: `restart_worker_for_checkpoint_only_with_launch` and `fenced_dead_worker_in_place_move_close`.

- Observation: Checking a legacy close before lifecycle admission allowed a completed Resume to be closed by stale automatic recovery. Round 4 removes that deferred legacy Close path entirely.
  Evidence: `mj-daemon/src/daemon/session_move.rs` and the explicit Close marker routing.

- Observation: Startup excludes a Move-owned `Closing` session from its initial interrupted-close list, so resolving the Move alone does not complete close in that restart. Only Close-owned operations with an exact marker now continue suspension automatically; Move-owned rows settle to Error. A checkpoint-only relay also has no sub-agent tools, so reconciliation skips reopening sub-agent admission when its relay status reports checkpoint-only.
  Evidence: `mj-daemon/src/daemon/session_move.rs`, `mj-controller/src/controller/move_session.rs`, and the two isolated daemon regressions.

- Observation: `finish_move_result_with_subagent_recovery` ultimately sends a successful Move result through `finish_move_result`, which changes its phase to `Completed` and clears its error. A reconciliation that has resolved a cancellation must avoid returning ordinary success through that outcome path if the durable result is to remain `Cancelled`. Its failure path only sets `fail_closing_source` for cross-target Moves, so returning an error alone cannot guarantee an in-place `Closing` session transitions to `Error`.
  Evidence: `mj-controller/src/controller/move_session.rs:2535-2557, 3263-3270`.

- Observation: Live daemon logs from the `#1709` incident (`mj-daemon-20261126T2012...` and `...T2049...`, confirmed by MJ Advisor) show `session move did not finish ... phase="recovering the move" cancelled=true error=in-place Move was cancelled; dispatch hold released` at every daemon start, followed by 30-second worker-recovery suppression lines. The child was `kind=worker, category=subtle` (sub-agents can only Move in place, `mj-controller/src/controller/move_session.rs:1949-1960`), and the 19:53 log showed the worker was already unreachable before any hold was requested (`"Move will recover the unavailable source without its harness"`).
  Evidence: In `mj-controller/src/controller/move_session.rs:2870-2932`, when `cancellation_requested` is set and `in_place_expected_store_id` is `Some(_)`, recovery releases the hold, sets `queue_admission_finished = true`, and saves. When `in_place_expected_store_id` is `None`, it bails with the exact same message without setting `queue_admission_finished = true` or saving, leaving the Move `Cancelled` and unresolved forever.

- Observation: Redesigning in-place dispatch-hold ownership (`in_place_expected_store_id` clear on lost-ack hold RPC at `move_session.rs:3775-3780`, `classify_orphaned_in_place_move_hold` at `mj-session-runtime/src/session_manager/move_ownership.rs:21-52`, and fresh-connect orphan retry at `actor.rs:2218-2378`) inside `#1709` would risk regressing reconnect cleanup of fenced holds whose cancel-time release failed, because nothing currently re-triggers Move-owned hold release on worker reconnect.
  Evidence: Reviewed with MJ Advisor (`move_ownership.rs:27-46`, `session_move.rs:888-900`); split cleanly into `#1722` so `#1709` stays minimal, safe, and focused.

- Observation: Modern in-place Moves do not write `SessionState::Closing` (`mj-controller/src/controller/move_session.rs:3618-3622`), and on the prepared borrower close path (`close_subagent_request` at `mj-daemon/src/daemon/close.rs:1102-1133`) the Move gate fails *before* `CloseRoute::Borrower` ever publishes `Closing` (`mj-controller/src/controller/lifecycle/subagent.rs:35-51`).
  Evidence: Verified against `mj-controller/src/controller/move_session.rs:3618-3622` and `mj-daemon/src/daemon/close.rs:1102-1259`.

- Observation: From `SessionState::Error` with an unresolved unsealed Move (`!operation.queue_admission_started`), `mj resume` (`mj-controller/src/controller/resume.rs:2015-2037`) repairs the retained environment in place (`repair_existing_environment` → `release_settled_in_place_hold` in `mj-controller/src/controller/resume/repair.rs:134-173` for plain holds), and `mj-daemon/src/daemon/resume.rs:255-265` then marks `operation.phase = MovePhase::Cancelled` and `operation.queue_admission_finished = true`. Once a child is in `Error` (and pending finish settles), `SessionState::has_live_worker` (`mj-core/src/state.rs:934`) excludes `Error`, so the parent orchestrator can already hand back.
  Evidence: Direct inspection of `mj-controller/src/controller/resume.rs:2015-2040`, `mj-controller/src/controller/resume/repair.rs:134-173`, `mj-daemon/src/daemon/resume.rs:255-265`, and `mj-core/src/state.rs:934`.


## Decision Log

- Decision: Check the installed launch's Move owner before restart and retain the installed launch when it has no owner or matches. Publish fenced recovery failures through the guarded outcome transaction, including the interrupted-reload early return.
  Rationale: Restart must not overwrite another Move's committed launch, and an unresolved fenced Move without an exact Close marker must not leave the session stuck in Closing.
  Date/Author: 2026-11-30 / User (round-5 review)

- Decision: Supersede the round-2 legacy-consent rule. Only `close_requested_operation_id == operation_id` grants automatic Close ownership; all other Move-owned Closing rows settle to Error and clear closing consent. Remove the deferred legacy Close recovery path. Parent suspension skips an ineligible child before any Move reconciliation.
  Rationale: The user approved the simpler single-owner rule, which eliminates the deferred recovery race and keeps source environments until an explicit Close or Resume.
  Date/Author: 2026-11-30 / User (round-4 review)

- Decision: Save a resolved cancelled in-place Move and its unconsented Closing-to-Error disposition in the existing outcome transaction. Before a dead worker is reopened checkpoint-only, reject any pending reload record, including a record belonging to another operation or one that cannot be decoded.
  Rationale: A crash between separate Move and session writes could grant a later startup unintended Suspend authority. Worker startup rolls pending reloads forward before inspecting run mode, so a checkpoint-only restart cannot safely proceed while a record is present.
  Date/Author: 2026-11-30 / Parent (round-3 review)

- Decision (superseded by round 4): A matching `close_requested_operation_id` grants modern Close ownership. Without it, `closing_consent` grants legacy accepted Suspend authority only while the session is Closing; a resolved Move-owned Closing row with neither must become Error and retain its environment. Automatic recovery rereads consent and the exact resolved Move under lifecycle admission, never replacing missing consent with defaults.
  Rationale: A legacy Move itself could leave Closing without a Suspend request, and a future startup must not interpret that state as authorization to tear down the source.
  Date/Author: 2026-11-30 / Parent (round-2 review)

- Decision: Supersede the earlier no-lease unfenced recovery rule: when subagent admission may exist, reopen it through a live relay or prove the worker dead before resolving. Preserve a matching committed destination launch across checkpoint-only restart, and authorize deferred legacy suspension only after lifecycle admission.
  Rationale: Round-1 review found that the earlier rule could strand admission, overwrite the only committed destination launch, or close a session already resumed by a person.
  Date/Author: 2026-11-30 / Parent (round-1 review)

- Decision: Split in-place dispatch-hold ownership redesign (lost-ack fence preservation, `classify_orphaned_in_place_move_hold` gating, reconnect trigger, and Resume permit threading) into dedicated issue `#1722`, leaving existing plain-hold orphan cleanup behavior intact in `#1709`.
  Rationale: Guarding `classify_orphaned_in_place_move_hold` on a fence without also adding a Move-owned reconnect trigger would regress reconnect cleanup of plain holds whose cancel-time release failed, stranding queued prompts until daemon restart or close. Tracking that full design in `#1722` keeps `#1709` small, safe, and free of speculative machinery for an unobserved cut.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Make Milestone 1 worker-free (requiring no live worker): resolve a cancelled unfenced in-place Move when `in_place_expected_store_id.is_none()`, `!operation.in_place_harness_restarted`, and target check confirms no `committed_in_place_launch`; if `committed_in_place_launch` fails to read the target (target unreachable), leave the Move unresolved and settle close to `NeedsRepair` → `Error` keeping every placement rather than leaving a stuck `Closing`.
  Rationale: Makes Milestone 1 independently verifiable without launching or leasing a worker (note `committed_in_place_launch` reads files on the target via the executor, so it is worker-free rather than target-free). If the target is unreachable, failing cleanly to `Error` still prevents any stuck `Closing` deadlock while preserving placements. Known limit: if a lost-ack initial hold RPC cleared a fence on an otherwise reachable worker, that leftover plain hold behaves exactly as it does today (cleaned by `classify_orphaned_in_place_move_hold` on reconnect, tracked for single-owner redesign in `#1722`).
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: In Milestone 2, pass `allow_checkpoint_only_reopen: true` from Close only, and `allow_checkpoint_only_reopen: false` from startup Move recovery.
  Rationale: Startup recovery must not launch worker processes on targets that may be down, and nothing is blocked until someone explicitly closes or resumes the session. Close already owns reopening a dead worker's relay checkpoint-only under its held `&SessionAdmission`.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Keep `#1542` cross-target Move protection completely unchanged (no seal = `Error` with every placement kept; never retire destinations or resolve cross-target Moves before the verified checkpoint / `Stopped` transaction), and keep `close.rs:1169-1192`'s rollback for refused `Running` closes unchanged.
  Rationale: Cross-target Moves are top-level only and were not involved in `#1709`. Preserving `#1542`'s invariants avoids breaking any cross-target safety test or turning refused `Running` closes into `Error`.
  Date/Author: 2026-11-30 / Parent

- Decision: Preflight repeated close on an already-`Error` session by running the Move gate itself under session admission before calling `persist_suspension_intent`, returning any refusal directly without transitioning `Error → Closing → Error`, and naming the verified user step (`mj resume` with the current profile and target; note that a parent orchestrator can hand back once the child is in `Error`).
  Rationale: Eliminates the state-flipping loop cleanly without inventing a new stored flag, preserves close attempts that can now succeed, and gives both human users and parent agents concrete actions that actually work.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Do not add a SQLite schema migration for `#1709`.
  Rationale: All required fields (`session_moves.phase`, `queue_admission_started`, `queue_admission_finished`, `in_place_expected_store_id`, `in_place_harness_restarted`, `recovery_session`, `close_requested_operation_id`) already exist.
  Date/Author: 2026-11-30 / Parent


## Outcomes & Retrospective

Round-5 validation: the controller Move suite passed 75 tests including foreign-launch refusal; both store ownership tests passed. Both ignored real-worker daemon tests passed, including fenced recovery retaining its placement and fence while settling to Error in all three scenarios. Four-crate clippy, workspace formatting, and `git diff --check` passed; no temporary-root test workers remained.

Round-4 validation: the store outcome filter passed 2 tests covering exact, missing, and stale markers with and without consent; the controller Move suite passed 74 tests. Parent Error-child skip, repeated Error/Resume/Close, and cross-target protection each passed. Both real-worker in-place tests passed, including the exact-marker and no-marker startup scenarios. Four-crate clippy, workspace formatting, and `git diff --check` passed; no temporary-root test workers remained.

Round-3 validation: the controller Move suite passed 74 tests, including direct reconciliation without a later finish call and pending-reload refusal for both another operation and corrupt JSON. The store outcome filter passed 2 tests, the admitted recovery test passed, and both real-worker in-place tests passed, including fenced destination-profile cases that observe Error before explicit close. Four-crate clippy, workspace formatting, and `git diff --check` passed; no temporary-root test workers remained.

Round-2 validation: the store outcome filter passed 2 tests (seven authority cases), the controller Move suite passed 72 tests, the post-admission no-op, repeated Error/Resume/Close, and cross-target regressions each passed, and the two real-worker tests passed all three scenarios apiece. Four-crate clippy and workspace formatting passed; the final process audit found no temporary-root test workers.

Round-2 introduced a legacy-consent authority distinction; round 4 supersedes it with the exact-marker rule. Move-owned rows without an exact marker become Error, clear consent, and preserve their targets until explicit action.

Round-1 review fixes are validated: the controller Move suite passed 72 tests; the unfenced filter passed 4; the real-worker fenced test passed its plain, destination-AWS, and no-AWS scenarios; one-restart recovery, repeated Error/Resume/Close, post-admission ownership, and cross-target protection each passed. Four-crate clippy and workspace formatting checks passed, and no temporary-root test workers remained.

All three milestones are implemented and validated. Cancelled in-place Moves reconcile through one Move-owned path; an unfenced safe cancellation resolves without a worker, and Close alone can reopen a dead fenced relay checkpoint-only. Legacy Move-owned Closing rows without an exact Close marker become Error without teardown, regardless of legacy consent. Error-state close now preflights the Move before writing Closing; parent close and message failures identify the human recovery step and the handback consequence. Cross-target unsealed-source protection is unchanged.

The targeted controller Move suite passed 70 tests; the two unfenced tests passed, the two real-worker daemon regressions passed individually, the repeated Error/Resume/Close regression passed, the cross-target regression passed, and the store ownership test passed. Four-crate clippy and formatting checks passed. Real-worker tests remain ignored for ordinary local runs, matching the existing worker-dependent test; the daemon CI lane explicitly builds a test-stamped worker and runs them. Their cleanup guards stop workers on early unwind, and the final process audit found no temporary-root test workers.


## Context and Orientation

Mjolnir splits session management into a control plane (`mj-daemon` and `mj-controller`, backed by SQLite in `mj-store`) and one data-plane worker process per session (`mj-worker`, owning the coding harness and an append-only relay journal). A **Move** (`MoveOperation` in `mj-core/src/state/session_move.rs:370, 665-899`, persisted in `session_moves` via `mj-store/src/database/session_move.rs`) transfers a top-level session to another target (**cross-target Move**) or reloads a session's profile/credentials on its existing target (**in-place Move**; sub-agents can only Move in place per `mj-controller/src/controller/move_session.rs:1949-1960`).

An in-place Move records a durable **fence** (`operation.in_place_expected_store_id`) before asking the worker to hold dispatch (`mj-controller/src/controller/move_session.rs:3734-3772`), records `operation.in_place_harness_restarted` when the harness restarts, and records a durable committed launch (`committed_in_place_launch`, read by recovery in `move_session.rs:2823-2932`) when a reload commits. A Move row is **resolved** (`MoveOperation::is_resolved`) when `phase == MovePhase::Completed`, or when `phase == MovePhase::Cancelled && !queue_admission_started && queue_admission_finished`.

In `Controller::recover_move_managed_controlled` (`mj-controller/src/controller/move_session.rs:2802-2932`), lines 2870–2932 handle an in-place Move with `cancellation_requested`:
- When `operation.in_place_expected_store_id` is `Some(expected_store_id)`, recovery leases the live worker, checks its store ID and reload state, calls checked hold release (`mj-worker/src/relay/commands.rs:835-904`), clears the fence, sets `queue_admission_finished = true`, and saves the resolved Move.
- When `operation.in_place_expected_store_id` is `None`, recovery currently returns `Err(anyhow!("in-place Move was cancelled; dispatch hold released"))` **without** setting `queue_admission_finished = true` or saving. The Move stays `Cancelled` and unresolved indefinitely.

When Close or Suspend runs (`mj-daemon/src/daemon/close.rs:1200-1255`), `suspend_with_loaded_controller` invokes `Controller::settle_superseded_move_for_close` (`mj-controller/src/controller/move_session.rs:1241-1290`) before choosing `CloseRoute::Owner` or `CloseRoute::Borrower`. Any unresolved `Cancelled` Move with `!queue_admission_started` and `recovery_session == None` hits line 1260 and returns `LifecycleFailureReason::UnsealedMoveSource` (`mj-session-types/src/lib.rs:151-163`), preventing ordinary close from reaching its dead-worker paths (`mj-controller/src/controller/lifecycle/subagent.rs:35-119` for borrowed children and `mj-controller/src/controller/lifecycle.rs:2475-2514` `reopen_closing_relay_without_harness` for workspace owners).

Meanwhile, calling ordinary close on an already-`Error` session with an unresolved Move (`mj-daemon/src/daemon/close.rs:579-597`) calls `persist_suspension_intent` (`mj-store/src/database/sessions.rs:1364-1393`), which rewrites `Error → Closing` and stamps `close_requested_operation_id`; the Move gate then refuses with `UnsealedMoveSource` and failure handling restores `Error`, looping endlessly.


## Plan of Work

Work proceeds in three small, independently verifiable milestones.

### Milestone 1: Worker-free resolution of unfenced cancelled in-place Moves in Move recovery

The goal of Milestone 1 is to fix the exact live `#1709` bug inside Move recovery without requiring a live worker, so already-stuck rows converge in one daemon restart whenever the target is reachable (and settle cleanly to `Error` instead of stuck `Closing` if the target itself cannot be read).

In `mj-controller/src/controller/move_session.rs:2870-2932`, fix the `None` branch for a cancelled in-place Move (`operation.is_in_place()`, `cancellation_requested` or `phase == MovePhase::Cancelled`, `!is_resolved()`, `in_place_expected_store_id.is_none()`):
- Inspect `operation.in_place_expected_store_id.is_none()`, `!operation.in_place_harness_restarted`, and `committed_in_place_launch` (which checks target files through the executor without leasing or starting a worker).
- When all three confirm no fence, no restarted harness, and no committed launch, resolve the Move directly: set `operation.phase = MovePhase::Cancelled`, `operation.queue_admission_finished = true`, update `operation.updated_at` and an accurate `operation.error` (stating that the unfenced in-place Move was cancelled before holding or committing, never falsely claiming `"dispatch hold released"`), and save the resolved Move atomically. Do not lease or start a worker in this branch. Once resolved, ordinary close sees no unresolved Move and proceeds cleanly down `close_route` (including dead-worker handling in `lifecycle/subagent.rs:35-119` and `lifecycle.rs:2475-2514`).
- If `in_place_harness_restarted` is `true`, `committed_in_place_launch` finds a committed launch, or reading `committed_in_place_launch` fails because the target is unreachable, do **not** resolve the Move: keep every placement and return `NeedsRepair` so close transitions cleanly to `Error` (never leaving a stuck `Closing`).
- Known limit (tracked in `#1722`): if a rare lost-ack hold RPC cleared a fence on a still-running worker before crashing, any leftover plain hold continues to be released by `classify_orphaned_in_place_move_hold` on reconnect just as today.

Verify Milestone 1 with a controller/daemon test seeding an already-stuck `#1709` database row (`Closing` + `Cancelled` unresolved in-place Move with `in_place_expected_store_id = None`, `!in_place_harness_restarted`, no `committed_in_place_launch`, tested both with and without `close_requested_operation_id` and with no live worker) and asserting that one daemon restart resolves the Move and converges cleanly without repeating `"in-place Move was cancelled; dispatch hold released"` or 30-second worker-recovery suppression.

### Milestone 2: Shared Move-owned fenced-cancellation reconciliation with Close-only checkpoint-only reopen

The goal of Milestone 2 is to resolve a fenced cancelled in-place Move (`in_place_expected_store_id.is_some()`) even when its worker has died, while keeping startup recovery worker-launch-free and keeping cross-target Moves strictly under `#1542`.

In `mj-controller/src/controller/move_session.rs`, extract the cancelled in-place reconciliation logic (`move_session.rs:2870-2932`, including Milestone 1's worker-free unfenced branch) into one Move-owned method `Controller::reconcile_cancelled_in_place_move(session_admission, session_id, executor, allow_checkpoint_only_reopen)` returning `Result<InPlaceMoveReconciliation>` (`Resolved` or `NeedsRepair(LifecycleFailureReason)`):
- **Startup Move recovery (`recover_move_managed_controlled`)** calls `reconcile_cancelled_in_place_move(..., allow_checkpoint_only_reopen = false)`: unfenced eligible Moves resolve immediately without touching a worker; fenced Moves try to lease an already-running worker to verify `store_id` / `reload_phase` and run checked hold release (`mj-worker/src/relay/commands.rs:835-904`), never starting workers on targets that may be down.
- **Close (`settle_superseded_move_for_close`, `move_session.rs:1241-1290`)** calls `reconcile_cancelled_in_place_move(..., allow_checkpoint_only_reopen = true)` ONLY for an unresolved cancelled **in-place** Move with `!queue_admission_started` and `recovery_session.is_none()`:
  - When fenced and the live worker is unreachable, use the existing checkpoint-only relay reopening helpers (`mj-controller/src/controller/checkpoint/relay.rs:185-216`, `mj-controller/src/controller/lifecycle.rs:2475-2514` `reopen_closing_relay_without_harness`, `mj-controller/src/controller/lifecycle/subagent.rs:63-119`) under Close's already-held `&SessionAdmission`.
  - Query relay status (`mj-worker/src/relay/requests.rs:172-177, 205-215`) on that reopened checkpoint-only relay, verify `store_id`, `operation_id`, and `reload_phase`, execute checked hold release (`commands.rs:835-904`) if pre-commit/plain, adopt via the existing committed-reload path if committed, clear `in_place_expected_store_id`, set `queue_admission_finished = true`, save the resolved Move, and return `InPlaceMoveReconciliation::Resolved`. `settle_superseded_move_for_close` then returns `Ok(false)` so ordinary close runs and captures a verified checkpoint (or synchronizes/retires a borrowed child's relay).
  - If checkpoint-only reopen fails, `store_id` mismatches, or reload state is ambiguous, preserve all placements and return `InPlaceMoveReconciliation::NeedsRepair(LifecycleFailureReason::UnsealedMoveSource)`.
- **Cross-target Moves (`!operation.is_in_place()`)**: keep `#1542` untouched — when `recovery_session.is_none()`, `settle_superseded_move_for_close` still returns `Err(LifecycleFailureReason::UnsealedMoveSource.into())` immediately without retiring destinations or resolving the Move before `Stopped`.

Verify Milestone 2 by confirming `suspend_superseding_move_before_worker_install_settles_the_source` (`mj-daemon/src/daemon/tests.rs:8880+`) passes unchanged, while a new test with a fenced cancelled in-place Move whose worker died reconciles via checkpoint-only reopen on `close`, resolves the Move, completes close cleanly, and unblocks parent handback.

### Milestone 3: Preflight repeated `Error` closes before writing `Closing`, verified recovery guidance, and validation

The goal of Milestone 3 is to break the `Error → Closing → Error` cycle on repeated close of a session with an unresolvable Move and give both parents and human users accurate, tested recovery instructions.

1. **Preflight before `persist_suspension_intent` (`mj-daemon/src/daemon/close.rs:570-600`)**: When `start_suspend_session_origin` runs under session admission and observes `session.state == SessionState::Error` with an unresolved Move, run the Move gate *before* calling `persist_suspension_intent`:
   - For a cross-target Move with `phase == MovePhase::Cancelled && !is_resolved() && !queue_admission_started && recovery_session.is_none()`, refuse immediately with `LifecycleFailureReason::UnsealedMoveSource` without writing `Closing` or modifying `close_requested_operation_id`.
   - For an in-place Move in that state, run `reconcile_cancelled_in_place_move(..., allow_checkpoint_only_reopen = true)` under the held admission: if it returns `Resolved`, proceed directly into `persist_suspension_intent` and ordinary close; if it returns `NeedsRepair(reason)`, refuse immediately with zero state change (leaving the session in `Error`, never cycling `Error → Closing → Error`).
   - Leave `close.rs:1169-1192`'s rollback for refused `Running` closes untouched.
2. **Verified, caller-appropriate guidance (`mj-session-types/src/lib.rs:151-168`, `mj-daemon/src/server_runtime/api/subagent_input.rs:44-65`, `mj-daemon/src/server_runtime/api.rs`)**:
   - Keep `UnsealedMoveSource`'s user-facing guidance pointing to the verified recovery step: `mj resume` with the session's current profile and target (which repairs the environment via `resume.rs:2015-2037` and resolves the pre-queue Move at `mj-daemon/src/daemon/resume.rs:255-265`, after which `close` succeeds), or `mj destroy --session <id>` if discarding uncaptured work.
   - When a parent agent's `close` or `send_message` hits a child in `Error` with an unresolved unsealed Move, include a plain line telling the parent that **the child is already in `Error` and no longer blocks parent handback**, and that a human user must run `mj resume` (or `mj destroy`) on the child session rather than having the parent retry `close` in a loop.
3. **Hard-won regressions and end-to-end recovery proof (`mj-daemon/src/daemon/tests.rs`)**:
   - `// Hard-won: #1709: Cancelled unfenced in-place Move stayed unresolved forever and blocked sub-agent close and parent handback`: seed an already-stuck `#1709` row (both with and without `close_requested_operation_id`) with no live worker, restart the isolated daemon, assert convergence in one restart and successful parent handback.
   - Fenced dead-worker cancelled in-place Move regression: persist `in_place_expected_store_id`, hold dispatch on a real worker, stop/kill the worker, cancel the Move, call parent `close`, assert checkpoint-only reopen verifies and releases the hold, resolves the Move, completes close, and unblocks parent handback; also verify startup recovery (`allow_checkpoint_only_reopen = false`) does *not* launch a worker for that fenced dead-worker row.
   - Repeated `Error` close + verified `resume` recovery test: trigger `UnsealedMoveSource` on an `Error` session, call `close` again and assert `state` stays `Error` (never cycles through `Closing`), assert the parent can hand back immediately, then execute the documented `resume` step (`mj-controller/src/controller/resume.rs:2015-2037` + `mj-daemon/src/daemon/resume.rs:255-265`) and assert `resume` succeeds, resolves the Move, and allows a subsequent `close` to succeed.


## Concrete Steps

Run Cargo tests outside the restricted sandbox with normal build storage. The two real-worker daemon regressions require a matching test-stamped worker. Each test filter below must match at least one test and pass with zero failures.

    cargo test -p brokk-mj-controller move_session
    cargo test -p brokk-mj-controller cancelled_unfenced_move
    MJ_WORKER_INPUTS_ID=0000000000000000000000000000000000000000 cargo build -p brokk-mj-worker --bin mj-worker
    MJ_WORKER_BINARY="$PWD/target/debug/mj-worker" cargo test -p brokk-mj-daemon stuck_cancelled_in_place_move -- --ignored
    MJ_WORKER_BINARY="$PWD/target/debug/mj-worker" cargo test -p brokk-mj-daemon fenced_dead_worker_in_place_move_close -- --ignored
    cargo test -p brokk-mj-daemon repeated_error_close_preserves_error_and_resume_repairs
    cargo test -p brokk-mj-daemon parent_suspension_skips_error_owned_child_without_reconciling_move
    cargo test -p brokk-mj-daemon suspend_superseding_move_before_worker_install_settles_the_source
    cargo test -p brokk-mj-store in_place_move_outcome_does_not_fail_a_close_owned_row
    cargo clippy -p brokk-mj-controller -p brokk-mj-daemon -p brokk-mj-store -p brokk-mj-session-types --all-targets -- -D warnings
    cargo fmt -p brokk-mj-controller -p brokk-mj-daemon -p brokk-mj-store -p brokk-mj-session-types -- --check

The `cancelled_unfenced_move` filter runs the dead-worker, unreachable-target, live-admission reopen, and alive-but-unreachable regressions. The fenced dead-worker test covers the ordinary hold as well as committed destination launches with and without `AWS_PROFILE`.


## Validation and Acceptance

Acceptance is verified by observable behavior:
1. Seeding an already-stuck `#1709` row and restarting resolves the Move in one restart without launching a worker. An exact Close marker continues the accepted Close to `Stopped`; without that marker, the session becomes `Error` with its target and journal retained until an explicit Close or Resume. Both cases cease blocking parent handback.
2. Killing a worker while a fenced cancelled in-place Move holds dispatch leaves startup recovery (`allow_checkpoint_only_reopen = false`) without launching a worker, while parent `close` (`allow_checkpoint_only_reopen = true`) reopens the relay checkpoint-only under Close's admission, verifies and releases the hold, resolves the Move, completes close, and unblocks parent handback.
3. `suspend_superseding_move_before_worker_install_settles_the_source` (`mj-daemon/src/daemon/tests.rs:8880+`) passes unchanged, proving `#1542`'s cross-target unsealed-source protection is untouched.
4. Repeatedly calling `close` on an `Error` session with an unresolved unsealed Move returns the refusal without changing `state` to `Closing`, reports that a parent can hand back now, and running the documented `resume` step from that state succeeds, resolves the Move, and allows a subsequent `close` to succeed.


## Idempotence and Recovery

Every Move resolution update uses a compare-operation-ID SQLite transaction (`resolve_cancelled_move_for_close_with` / `save_move_outcome`), and checked hold release (`mj-worker/src/relay/commands.rs:835-904`) is idempotent on `(store_id, operation_id, reload_phase)`. Repeating startup recovery or replaying `close` after a crash at any point converges cleanly without double-retiring environments or losing work. No schema migration is introduced, so binary rollback stays fully compatible.


## Artifacts and Notes

Verified source pointers (`HEAD` `91a4916b9`):
- `mj-controller/src/controller/move_session.rs:1241-1290` (`settle_superseded_move_for_close`), `:1949-1960` (sub-agents move in-place only), `:2802-2932` (`recover_move_managed_controlled` — exact `#1709` unfenced `None` bail-out), `:3618-3622` (in-place Moves do not write `Closing`)
- `mj-worker/src/relay/commands.rs:835-904` (checked hold release), `:1593-1605` (checkpoint-only permitted commands)
- `mj-controller/src/controller/checkpoint/relay.rs:185-216`, `mj-controller/src/controller/lifecycle.rs:2475-2514` (`reopen_closing_relay_without_harness`), `mj-controller/src/controller/lifecycle/subagent.rs:35-119`
- `mj-controller/src/controller/resume.rs:2015-2040`, `mj-controller/src/controller/resume/repair.rs:134-173`, `mj-daemon/src/daemon/resume.rs:255-265`
- `mj-daemon/src/daemon/close.rs:579-597, 1102-1259`, `mj-store/src/database/sessions.rs:1364-1464`, `mj-session-types/src/lib.rs:151-168`, `mj-daemon/src/server_runtime/api/subagent_input.rs:44-65`
- Follow-up issue for single-owner in-place hold lifecycle (lost-ack fence preservation & reconnect orphan release): `#1722`


## Interfaces and Dependencies

In `mj-controller/src/controller/move_session.rs`, extract one Move-owned reconciliation function shared by `recover_move_managed_controlled` (passing `allow_checkpoint_only_reopen = false`) and `settle_superseded_move_for_close` / `start_suspend_session_origin` preflight (passing `allow_checkpoint_only_reopen = true`):

    pub enum InPlaceMoveReconciliation {
        Resolved,
        NeedsRepair(mj_session_types::LifecycleFailureReason),
    }

    pub async fn reconcile_cancelled_in_place_move(
        &mut self,
        session_admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        allow_checkpoint_only_reopen: bool,
    ) -> Result<InPlaceMoveReconciliation>

---

Revision note (2026-11-30, v3): Addressed all six MJ Advisor v2 review findings: split in-place dispatch-hold ownership redesign (lost-ack fence clear + `classify_orphaned_in_place_move_hold` + actor reconnect retry) out into `#1722` to avoid regressing reconnect hold release; made Milestone 1 strictly worker-free from durable Move facts (`in_place_expected_store_id.is_none() && !in_place_harness_restarted && committed_in_place_launch.is_none()`); specified Close-only `allow_checkpoint_only_reopen = true` and aligned prose with signature; dropped the vague Move-owned `Closing` item since modern in-place Moves do not write `Closing`; defined Milestone 3 preflight concretely as running the Move gate before `persist_suspension_intent`; verified and named `mj resume` + parent handback readiness as the tested recovery path; and tightened validation commands to named tests + touched-crate clippy.
