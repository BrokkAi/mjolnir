# Park / unpark / close / cascade / startup-rejection protocol map (for #1805)

Read-only recon at master `a5c3c52c5`. "C" = confirmed by reading the code; "L" = likely;
"P" = possible/unverified. Crate note: the code is no longer only in `mj-controller`/`mj-daemon`.
Durable writers live in `mj-store` (`mj-store/src/database/*.rs`), gate/permits in `mj-core/src/recovery_gate.rs`
and `mj-store/src/worker_lifecycle.rs`, the actor in `mj-session-runtime`. Paths below are repo-relative.

Abbreviations: D = `mj-daemon/src/daemon/subagent_park.rs`; K = `mj-controller/src/controller/subagent_park.rs`;
LC = `mj-daemon/src/daemon/lifecycle.rs`; ST = `mj-daemon/src/daemon/state.rs`.

## 0. Actors and shared facts

Actors that can interleave on one child (C):
1. Delegation coordinator (`mj-daemon/src/daemon/delegation.rs`): judges a finished child (`settle_child`), then calls
   `backend.park_subagent` (delegation.rs:1156-1161). Retries `RetryPark`/`Draining` with backoff
   (delegation.rs:763-771). Its `retry`/`noticed`/`parked_behind` maps are in daemon memory.
2. Parent API actions `send_input`/`send_message` (`mj-daemon/src/server_runtime/api/subagent_input.rs:765,901`,
   `api.rs:2440 unpark_child`): unpark then submit.
3. Mailbox delivery (`mj-daemon/src/daemon/mailbox_delivery.rs:590-620`): unpark through
   `delivery_machine::step(RecipientObserved{parked,unpark,moving})`; `HoldParked` when the event has no wake.
4. The startup drain per session (`ST:1327 drain_startup_queue`), which calls `reject_startup` (ST:2308) →
   `fail_subagent_start` (D:165).
5. Person close/destroy of the child, and parent Suspend/Destroy cascades (`close.rs`, `resume.rs`).
6. Session actor (`mj-session-runtime/.../actor.rs`): reconnect, dead-worker recovery, `observe_worker_readiness`
   (actor.rs:3095) → `observe_worker_restart_outcome` (`mj-store/src/worker_lifecycle.rs:76`).
7. Daemon handoff (`mj_controller::upgrade::gate()` draining) and daemon crash.
8. The worker (turns end, accepts input, background tasks write project memory, can crash).
9. Move (`move_session.rs`), which can park/unpark in place (`move_session.rs:4416` calls `unpark_subagent_worker`
   with a destination).

Durable facts (SQLite, `mj-store`): `sessions.state` (`parked`/`running`/`error`/…), `sessions.last_error`
(carries the failed-wake text while `Parked`, `child_wake_error` api.rs:4478), `sessions.native_session_id`,
`worker_restart_intents(session_id, operation_id, target_json, desired_build, phase, staged_aws_profile)`,
`mailbox_outbox(target_session_id, accepted_at, event_key)`, `startup_steps(phase, group_id, accepted_ordinal)`,
`subagent_sessions` (relation, `noticed_turn`, `resume_with_parent`), materialized projection tables
(`load_prompt_acceptance`, `load_config_result`).
In-memory facts: lifecycle registry `owner().lifecycle`, `lifecycle_intents` queue, `close_requested` set,
gate state (`RecoveryGate` busy/reservations/leases/`ProjectMemorySyncSlot`), actor view (`ManagedSessionView`), the
daemon's cached `Controller.state` (reloaded after each lifecycle, LC:1094), the coordinator maps.

## 1. Park (housekeeping path) — decision point list

### 1.1 Coordinator decision (delegation.rs `settle_child`, 960-1162)
Reads: relation (`noticed_turn`, `orchestrator`, `kind`), `ChildSeen` from the actor view (`handback_queued`,
`in_flight`, `liveness`), `review_open`, `orchestrator_active_children_sync` (SQLite), `reconcile_child_report`
(writes report mail + marker, SQLite), `park_waits_for_parent_turn` (api.rs:3706; reads parent record, report mail,
parent actor view). Takes `activity_unless_draining("delegation child park")` (delegation.rs:1153) then calls
`park_subagent`. Outcome maps `Busy → RetryPark`, `Parked|NotRunning → Settled`.
Crash points: before park nothing durable is outstanding except the report mail/marker (already written by
reconcile). A daemon restart loses `retry`/`parked_behind`; the next coordinator re-judges finished children
(L — the plan's "remaining limits" note says a daemon that stops between the completion notice and the park leaves
the child live until its next turn ends; verify whether startup re-judges: `noticed_turn == completed ordinal`
makes `settle_child` skip the nudge and go straight to the park path, so re-judging is probably enough).
Duplicate predicate: "the parent was told" is decided by `reconcile_child_report` (marker), `noticed_turn`, and the
coordinator's `noticed` map.

### 1.2 Admission (LC:319 `admit_lifecycle_mode`, `HousekeepingPark`; entry D:295 → LC:1385 `run_housekeeping_park`)
All under the runtime owner lock (`self.owner()`), one decision (C):
a. `owner.lifecycle_intents` has an entry, or `owner.lifecycle[session]` is running → `ParkDeferred` (LC:347-355).
b. Registry's retained completed result for the session: `completed_other_request` (LC:627); removal deferred until
   all checks pass (LC:781-787).
c. `session_gate.try_enter_foreground(session,"park",origin)` (LC:696-700, gate code `recovery_gate.rs:504`): refuses
   for draining, closed gate, a foreground reservation, background holder (any `BackgroundWork`, including
   `WorkerReplacement`), a relay lease.
d. `mj_controller::database::load_worker_restart(session)?.is_some()` → `ParkDeferred` (LC:701). **Blocking SQLite
   read under the owner lock.** #1744's comment: it cannot move out of the lock until item 1 is fixed.
e. `session_gate.project_memory_sync_slot(session).try_exclusive()` (LC:704-708): refuse if a turn sync holds it; held
   through completion (LC:1287 drops it under the same lock as `complete_lifecycle`).
f. Handoff admission `activity_unless_draining_described("subagent park admission")` (LC:747-752).
g. Lifecycle registry entry inserted (`kind=Park`, origin Automatic, control from `Default`); `lifecycle_starts_committed`
   is false (daemon.rs:565). Then the spawned task skips `enter_foreground` and uses the pre-taken `ForegroundAdmission`
   (LC:878-881).
Note the owner lock is held across all of this including a SQLite read (d) — blocking I/O under a lock.

The non-housekeeping Park path (used by startup failure, `fail_subagent_start`) is `run_lifecycle(…Park…)` →
`start_or_join_lifecycle` → Automatic origin, `AdmissionMode::Replay`, **waits** for the gate: `enter_foreground`
(LC:885-900) *preempts* background holders including a committed `WorkerReplacement` (#1744 item 1). It also fails
fast with "a person's lifecycle request is waiting" (LC:356) if a person queued intent for the session.

### 1.3 The work closure (D:228-317 `stop_idle_subagent`, closure at D:234)
Order (each step is a crash/interleave point):
1. `state.close_is_requested(session)` (in-memory set; `Suspend` Fresh admission inserts it, LC:842-847) → `NotRunning`.
   A person's child close request during a running Park does `CancelAutomaticAndWait` → `request_cancel` succeeds on the
   Park control (LC:454-459; only the person-facing API refuses, `cancelled_only_by_its_owner`, daemon.rs:499), but the Park
   executor is `CancellableProcessExecutor::with_timeout(PARK_TIMEOUT)` (D:267), **not** the control's executor, so the
   cancel flag is ignored. Park always runs to completion (C).
2. `child_has_undelivered_mail(child)` (mj-store/delegation.rs:652): any `mailbox_outbox` row for the child with
   `accepted_at IS NULL AND event_key LIKE 'subagent-message-%'` → `Busy`. (failure variant skips it.)
3. `stop_idle_background_tasks` (D:92-151): reads actor view (`execution == Idle`, no active turn, no queued prompts),
   calls `handle.stop_background_task` for each `can_stop` command. **Side effect that survives a later `Busy`**: tasks
   stopped even if the next step declines the park. Not durable. Project-memory writes by those tasks can land after the
   last sync and before the worker stop (#1744 item 2) — nothing syncs after this.
4. `Controller::load` (fresh cached state) → controller park.

### 1.4 Controller park (K:147-301 `stop_idle_subagent_worker`, inside `worker_lifecycle::run_admitted`)
1. `require(session).verify_cached_target` (reads the durable record), `subagents.contains_key` (cached relation).
2. `session = state.sessions.get(id)` (**cached snapshot taken at closure start**; `session.state != Running → NotRunning`,
   so "is it running" is decided on a snapshot, not re-read under the idle barrier).
3. `manager.wait_for_session(id, 5 s)` (actor must exist).
4. `IdleWorkspaceLease::acquire_for_replacement(admission, handle, harness, Other)` (workspace_lease.rs:34): takes a
   `WorkerPermit` from the admission, leases the actor's connection (`lease_idle_connection` takes the gate's relay lease,
   refuses when the worker is not `safe_to_replace_for`), `ReserveIdle` (or `BeginCheckpoint` legacy) → worker-side
   idle barrier. Returns `None` ⇒ `Busy`. (IdleWorkspaceLease is the other slice's.)
5. `lease.reserved_snapshot()` re-verifies (live `sync()` from the worker; `None` ⇒ `Busy`). **The snapshot is the worker's
   own journal state** (contains `materialized.last_turn_outcome/active_turn/queued_prompts`, `operational.native_session_id`).
6. `quota_ordinal` is always `None` in production (only tests pass `Some`) — dead parameter; candidate for deletion.
7. **Point of no return**: `stop_worker_after_target_recovery` (kills worker process tree).
8. `remove_daemon_return_notice` (FS on target, best effort, only after exit).
9. `harvest_parked_login` (adopt a refreshed native login into profile store; failures only logged).
10. Durable write A: `adopt_native_session_id(session, snapshot.native_session_id)` (if present).
11. Durable write B: `save_lifecycle_session(record)` where `record` is the **clone from step 2** with
    `state=Parked` (or `Error` + `last_error` for failed start). The record is written whole-lifecycle-fields from a stale
    clone; fields that moved since step 2 (e.g. `last_error`) are overwritten — safe only because the worker permit +
    lifecycle serialize writers (P to confirm no writer bypasses them).
12. Wait ≤15 s for the session manager to drop the actor (polls `manager.session()` every 50 ms); on timeout: warn and
    release anyway (a *timeout-as-permission* branch).
13. `drop(lease)`; prompts queued behind the lease are rejected as "session target is changing" (definite non-delivery), so
    `send_input` retries (subagent_input.rs:898-912).

Crash points and what recovery sees (L unless noted):
- after 7, before 11: record says `Running`, worker dead. The actor's dead-worker recovery restarts the worker: the child
  silently un-parks itself; harmless but violates "stopped worker implies parked record". Park gets retried by the
  coordinator at the child's next judged ending.
- between 10 and 11: `native_session_id` written but state still `Running` (two separate transactions, C).
- after 11: `Parked` durable; actor retires on its own once `session_target_is_pollable` is false
  (`mj-session-runtime/.../pollable.rs:33`).

### 1.5 Failed-start variant (`fail_subagent_start_worker`, K:176)
Same function with `failure=Some(cause)`: writes `Error` + `last_error`. Extra branch at K:208-227: if the record is
already `Error` with a target, probe worker liveness and stop it, remove the notice, and return `ParkOutcome::Parked`
**without writing**. `ParkOutcome::Parked` therefore means "worker stopped; record Parked *or* Error" — overloaded name.

## 2. Startup rejection (child whose first prompt was rejected)

### 2.1 Where it starts (C)
`reject_startup` (ST:2308-2345): for the initial child group (`is_initial_child_startup`) waits for any running `Create`
lifecycle (`wait_lifecycle_result`), then `fail_subagent_start`; otherwise just `fail_startup_group`.
Callers:
- **immediate** path: drain sees `StartupRejected` from `run_startup_step` / `observe_worker_startup_step`
  (ST:1559-1575), only when `step.group_id.is_some()`;
- **abandon** path: `abandon_startup_step` (ST:2229-2233), skipped for seeded child startup (ST:2217);
- **deferred** path: persisted `rejecting` row, ST:1629-1648. A grep of non-test writers found no code that now
  writes `rejecting` for a *grouped* step (mj-store/startup.rs:287,380 only touch ungrouped rows), so this branch is
  probably legacy-row only (L). #1431 (f952ffd12) and the reverted #1738 attempts (0132c77e8 reverted by d7cde95e0;
  b350ab3bf reverted by 83bc80b43) are the history.

### 2.2 `fail_subagent_start` (D:165-224)
1. read relation (parent, reviewer?) from the cached controller (owner lock read).
2. `startup_worker_stopped(child)` → reads the *durable* record: terminal ⇒ already stopped (`startup_worker_is_terminal`,
   D:14; `Error` with a target does **not** count as stopped).
3. else `stop_idle_subagent(child, Some(cause))` → `run_lifecycle(Park)` (**non-housekeeping**, may preempt background
   work, no memory slot, no `ParkDeferred`). Outcomes: `Parked` ok; `Busy` ⇒ returns `Ok(false)` (drain proceeds to
   observe the seeded brief; ST:1568 maps `Ok(false) if worker_initial => None`, i.e. marks the step accepted with
   ordinal `None`); `NotRunning` ⇒ `ensure!(startup_worker_stopped)`.
4. `fail_startup_group` (SQLite: all non-final steps of the group → `failed`).
5. reviewer: `report_reviewer_startup_rejection`; else `reconcile_parent_reports(parent)`.
Crash after 3 before 4: record `Error`, steps still `pending/delivering`; drain restarts, sees terminal state,
`observe_worker_startup_step` fails again (`startup_worker_is_terminal`, ST:1738), re-enters reject; step 2 says
terminal-with-target-none or `Error`-with-target → re-stops (K:208 branch) → idempotent (L).

### 2.3 #1744 item 3 — the acceptance-receipt window (C for where, L for effect)
The only "receipt in the daemon projection" check before the stop is `observe_worker_startup_step` (ST:1679-1748): it
reads `load_config_result` (Configure) or `load_prompt_acceptance(session, command)` (ApiPrompt, mj-store/materialized.rs:670)
from SQLite and loops until accepted, rejected, or the record goes terminal. A rejected required `Configure` returns
`StartupRejected` **without ever consulting the brief's receipt** (the worker enforces the same rule itself: required
config failure stops it before the brief, `mj-worker/src/relay.rs:1380 ensure_initial_commands_succeeded`).
Then `fail_subagent_start` → K `stop_idle_subagent_worker` takes the idle reservation. Idle reservation ⇒ "no active turn,
no queued prompt" — a brief that was **accepted and completed** between the projection read and the reservation
leaves the worker idle, so the stop proceeds and the child that did the work is recorded `Error` (and the parent told
"failed start"). The projection can also lag the worker, widening the window. Today `Busy` is the only guard.
Data to fix it already exists: `lease.reserved_snapshot()` returns the worker's own `materialized`
(`last_turn_outcome.command_id`, `active_turn`, `queued_prompts`) at the idle barrier. The brief's command id is
`mj_controller::database::startup_step_id(group_id,"prompt")` (mj-store/startup.rs:726); b350ab3bf's reverted attempt used it.
The failure variant must pass that id (or a "receipts that mean the start succeeded" predicate) into K so the check is
made under the barrier. Pure candidate: `startup_rejection_decision(worker_receipts_at_barrier, group)`.

## 3. Unpark

### 3.1 Triggers (all call `ExportRuntime::unpark_subagent` → `RuntimeState::unpark_subagent`, D:321)
- `send_input`/`send_message` loop (subagent_input.rs:765-790): predicate `record.state == Parked ||
  subagent_park_running(child)`; `unpark_child` api.rs:2440 re-asks the same predicate and also
  `ensure_subagent_slot_available` (cap check on a `Controller::load` snapshot, **outside** any lifecycle/gate; check-then-act).
  Error classification: handoff refusal code ⇒ retry 250 ms; `WakeNotReady` ⇒ retry; other ⇒ fail the delivery.
- mailbox delivery with `unpark_parked` (`mailbox_delivery.rs:595-620`), machine in `mj-core/src/mailbox/delivery_machine.rs:394-404`.
- Move of a parked child (`move_session.rs:4416`, with destination).

### 3.2 Daemon wrapper (D:321-352)
`wait_for_subagent_park` (waits for a Park lifecycle result in the registry, D:368); `session_state == Parked` read from
the owner-lock cached state; `run_lifecycle(Unpark)`. Admission (LC): Automatic origin; `activity_unless_draining("subagent unpark
admission")` (refuses while draining with `HANDOFF_REFUSAL_CODE`); `kind==Unpark` always supersedes a completed result
(LC:634-637); task calls `executor.begin_resumable_work()` then `enter_foreground` (LC:882-899) — admission is **released
while waiting for the gate**, and is re-taken at `end_resumable_work("subagent unpark launch")` (K:671).
`lifecycle_owns_worker_target(Unpark, Parked)` (daemon.rs:538) = true: the actor is told not to poll while the record is `Parked`.
`lifecycle_starts_committed(Unpark)` = false: a person's Destroy/StopSubagent can `Preempt` an Unpark *after* the wake has
committed (record `Running` + intent) — the daemon control has no "committed" notion for the durable wake (C). Cancel after commit ⇒
K:710-775 error path.

### 3.3 Controller unpark (K:576-783), each step
1. owner, `verify_cached_target`, relation present; `state == Running` ⇒ return Ok (idempotent);
   `state != Parked` ⇒ error.
2. If a `worker_restart_intents` row exists: probe liveness must be `"dead"` else error "still has a live worker boot";
   `settle_dead_restart` (SQLite delete). 
3. Prepare: stage profile login, build launch config, `refresh_installed_worker_binary`, `install_launch_config` (target FS,
   long; resumable work, no handoff admission).
4. Container start gate (`provisioning::container_start_gate`), polled with cancellation.
5. `end_resumable_work` re-takes handoff admission (can fail when draining ⇒ child still Parked, no durable change).
6. **Commit point**: `begin_subagent_unpark` (mj-store/worker_restart.rs:19, one tx): `ensure_container_parent_available`,
   `INSERT intent ON CONFLICT DO NOTHING` (`claimed==1` else "another worker replacement already owns"), `UPDATE sessions SET
   state='running', close_kind=NULL, last_error=NULL … WHERE state='parked' AND is subagent` (`==1`), optional destination fields.
7. `start_worker_durably` (spawn; phases `launch()` of the V4 machine, `mj-worker-staging/.../process.rs:504-560`).
8. `begin_resumable_work` (release admission) + `observe_started_worker` (native readiness; minutes).
9. On error: liveness probe; if proved `dead`: `fail_subagent_unpark_with_rollback` (tx: `running→parked`, `last_error=detail`,
   delete intent; or `Error` for working-directory failure); if alive/unknown: return error leaving `Running` + intent for
   the actor (K:710-775).
10. On success: `activate_worker_restart` (tx: publish staged AWS profile, delete intent); reload record.
Then API waits for actor attach + `native_session_is_ready` (api.rs:2480-2500).

Crash points: between 5 and 6: nothing durable. Between 6 and 7: `Running` + `prepared` intent + no worker ⇒ recovery:
`observe_worker_restart_outcome` retires a `Prepared` intent when a snapshot arrives; the actor's normal dead-worker recovery
restarts the worker (L). After 7 before 10: `Running` + live worker + intent; next actor observes readiness
(`worker_restart_machine::step`) and activates (C — this is what durable-subagent-unpark.md designed).
**Gap (L):** a crash after 6 whose worker never becomes ready is recovered as an ordinary `Running` session with a dead worker; the
`Parked` rollback of step 9 happens only in a live daemon. The mailbox/`send_input` retry then delivers into whatever the actor
recovers. The model should state which of {Parked, Running} is the intended terminal when the wake fails across a crash.

## 4. Close of a parked child; parent Suspend/Destroy cascades

- Person `close` of a child: `record_permanent_child_close_intent_with_commit` (mj-store/sessions.rs:1920) in one tx:
  `transition_parked_for_close_with` → if the child does not own its environment: `Parked → Destroying` and `commit()`
  (daemon `commit_close` grants the lifecycle control commit, close.rs:1250-1275 / daemon.rs control); if it owns it
  and `allow_owner_closing`: `Closing`; combine `close_kind`; `set_subagent_resume_with_parent(false)`. Then `suspend_admitted`
  with `previous` record = the `Parked` one; closes without a checkpoint (`has_nothing_to_checkpoint` → `SettleWithoutCheckpoint`, close_route daemon.rs:593).
  Lifecycle ordering: a close queued behind an active Park/Unpark is admitted by `admit()` → `CancelAutomaticAndWait`
  (Park ignores the cancel, Unpark honors it).
- `stop_idle_subagent` rechecks `close_is_requested` first (D:238) — the in-memory set is another owner of "the child is
  closing"; the durable `Closing`/`Destroying` + `close_kind` is the first owner.
- `suspend` preflight: `fix suspend blockers` treats `Parked` as "no worker to lease" (close.rs:68-71).
- Parent Suspend: `stop_subagents_before_close` → `commit_close` → optionally `suspend_owned_children` (owned children:
  `suspendable_owned_child_ids` includes `Parked | has_live_worker`, mj-core/src/state.rs:3166) → `stop_borrowed_workers`
  (close.rs:~798-925): `active_borrowers(parent)` is computed **twice** on different snapshots (once under the owner lock to
  collect liveness, once inside `blocking` after `Controller::load`), `record_stopped_subagents`, then
  `stop_subagents(children, StopSubagent)` → `destroy_indexed_tree` → `Controller::stop_subagent` →
  `destroy_session_with_cleanup`/`stop_target_and_settle` (controller lifecycle.rs:4058). A parked child never starts: the
  teardown plan treats it as borrowed worker cleanup only.
- Parent Destroy: `start_destroy_indexed_tree` (resume.rs:1070-1300): `begin_session_destroy` (SQLite) returns children;
  `stop_subagents_with_loss` fan-out `buffer_unordered(available_parallelism)` (a concurrency cap noted in #1640), then the
  parent.
- StopSubagent/ForceDestroy of a child with a live Unpark: `lifecycle_preempts(person, ForceDestroy|StopSubagent)` true (move_machine.rs:570)
  → `Preempt`: `LifecyclePreemption::begin` cancels it unless committed/teardown (resume.rs:1330). Unpark's durable wake
  intent is **not** `ActiveLifecycle.restart_intent` (that field is only for Restart/UpgradeContainer), so
  `LifecyclePreemption::wait` does not release it (P — verify the destroy's `delete_session` removes the intent row; likely
  by FK cascade, not checked).
- `settle_failed_destroy` (lifecycle.rs:4532) writes `Error` over any active record including `Parked` — another writer of the
  "state" fact.

## 5. Multi-owner facts and duplicate predicates (AGENTS.md "two predicates is a bug")

1. **"Is this child parked / parking?"** asked as `record.state == Parked || subagent_park_running(child)` in subagent_input.rs:765,
   :901, api.rs:2441-2444; `record.state == Parked` alone in mailbox_delivery.rs:607 and D:327; `state == Parked` in
   `transition_parked_for_close_with`; `subagent_has_handed_back` treats `Parked` ⇒ handed back (mj-store/sessions.rs:399);
   wait/list_agents: `parking && Parked` (api.rs:2679). Registry kind check `LifecycleKind::Park` is the only source for "park running".
2. **"Is the worker's lifecycle owned?"** decided by five things in LC:344-710: `lifecycle_intents`, registry `is_running`,
   gate `try_enter_foreground` (busy/reservations/leases/closed/draining), SQLite `worker_restart_intents`, and the
   project-memory slot. Plus `WorkerPermit::acquire` later inside the controller (second ownership check).
3. **"May a new boot intent be written?"** `worker_restart_machine::admission(move_owns_source, existing_intent)` for Restart
   (worker_restart.rs:426) vs. SQL `ON CONFLICT DO NOTHING` + `ensure_container_parent_available` in `begin_subagent_unpark` vs.
   the K:614 liveness probe/`settle_dead_restart`. Unpark does not call the machine's `admission`.
4. **"Is the session reachable / terminal for the actor?"**: `session_target_is_pollable` (excludes Parked, Error, Provisioning…),
   `terminal_for_reconnect` (includes Parked, Stopped), `session_has_ended`, `startup_worker_is_terminal` (D:14), `record_may_be_running`
   (api.rs), `has_live_worker`, `is_active`, `recipient_disposition`/`submission_fence` (move_machine.rs:59-130), mailbox
   `delivery_machine::admit` (mailbox/delivery_machine.rs:215-243). `Parked` is listed in each with different meaning.
5. **"Does the child have input pending?"** `child_has_undelivered_mail` (SQLite outbox, only `subagent-message-%`), the worker idle
   barrier (queued prompts, live), the parent-turn wait `park_waits_for_parent_turn`, and the lease's rejection of prompts
   (`send_input` path bypasses the outbox: it submits directly after unpark).
6. **"Has the parent been told?"** marker (`noticed_turn`), report mail, coordinator `noticed` map, `ReportNudge`.
7. **"Did the brief get accepted?"** projection (`load_prompt_acceptance`), worker `handled_commands`/journal, startup_steps phase
   `accepted`, `start_status` (api.rs `StartStatus`), D:`startup_worker_stopped`.
8. **Writers of `SessionState::Parked`**: Park (K:283), `fail_subagent_unpark(_with_rollback)` (worker_restart.rs:274), `park_quiescent_session` (controller
   lifecycle.rs:2493, a failed *Suspend's* rollback — can apply to any quiescent session), Move rollbacks, `transition_*`. Readers
   assume "Parked ⇒ worker stopped, idle, parent informed"; the Suspend-rollback writer breaks the "parent informed / is a child" part.
9. **`ParkOutcome::Parked`** means Parked *or* Error (failure variant); `Busy` means "worker had work" in the controller and "deferred"
   in D (via `ParkDeferred → Busy`, D:303-309) — three causes conflated (declined by gate, worker busy, undelivered mail).
10. **Cap**: `ensure_subagent_slot_available` counts `has_live_worker()` (includes `Closing`, `Destroying`) from a
    separately loaded snapshot; two concurrent unparks can both pass (L).
11. **Timeouts-as-permission**: park release wait 15 s then "releasing it anyway" (K:285-297); park actor wait 5 s;
    `PARK_TIMEOUT` 120 s executor.

## 6. What V1 (`move_machine.rs`) and V4 (`worker_restart_machine.rs`) already decide

- V1 `move_lifecycle_request(Park) = ChildHandback`, `StopSubagent`, others `Other` (LC:99-113). Decisions that touch parked
  children: `admit()` (join/refuse/preempt/cancel-automatic-and-wait/wait, move_machine.rs:585) — an automatic Park/Unpark
  against any non-identical running lifecycle is **Refuse** (`!person`); a person close against an active Park/Unpark is
  `CancelAutomaticAndWait`; `lifecycle_preempts` = person ∧ {ForceDestroy, StopSubagent}; `preemption_cancels_owner`;
  `lifecycle_allowed_with_pending_move_queue` (ChildHandback and Unpark(`Other`) refused while a Move queue is pending,
  LC:583-588); `completed_receipt_is_superseded` (Unpark always fresh); `recipient_disposition` (`Parked ⇒ Live`) and
  `submission_fence`; `child_handback_superseded_continuation`; `reconciliation_reopens_child_admission`. The Move model
  (`model.rs:182,556,653,1100-1140`) injects `ChildHandback` as an automatic request and checks only Move-side properties.
  The new model should *import* `admit`, `lifecycle_preempts`, `preemption_cancels_owner` rather than re-encode them.
- V4: `Phase` (Prepared→Swapping→AwaitingReadiness), `snapshot_readiness`, `step` (Wait/ActivateIntent/RetireIntent),
  `launch`, `before_start_worker`, `pre_stop`, `admission`, `recovery`. Unpark's boot is exactly a V4 boot except that it also
  flips `Parked → Running` in the same transaction as intent creation (`begin_subagent_unpark`), and its failure path
  (`fail_subagent_unpark`) flips back. V4 does not know about the record's `Parked` state, so "intent exists ⇒ record is Running"
  and "failed wake rolls back to Parked, but only in a live daemon" are new invariants for this model. The mailbox model
  (`delivery_machine.rs:1497-2125`) treats `Life::Parked{unpark}` as an *environment-imposed* state; the new model supplies
  its transitions, and the two compose through `RecipientObserved{parked,unpark}`.

## 7. Open defects (#1744) located

1. Foreground lifecycles preempt a committed `WorkerReplacement`: `RecoveryGate::enter` (foreground, `recovery_gate.rs:481`) cancels
   `busy` background holders; the replacement owner releases before the socket is ready, leaving the durable `worker_restart_intents`
   row with no in-process owner; settled later by `observe_worker_restart_outcome` (`mj-store/src/worker_lifecycle.rs:76`). Park
   (housekeeping) now declines (LC:696-709), Park-for-failed-start (`run_lifecycle(Park)`, LC:885) and Suspend/Restart/Move still preempt.
2. Project-memory writes between last turn sync and Park stop: D:263-265 stops tasks *inside* the admitted park but the park
   path never syncs after K step 7. Worker-side write barrier or a final sync after step 7 is the proposed fix; the memory slot
   (`project_memory_sync_slot`, LC:704) is held but nothing syncs under it.
3. Receipt window: §2.3.
4. Comment: owner-lock SQLite read LC:701 (issue text cited ~616-623; line numbers moved). Safe to move out only after item 1.

## 8. Proposed pure-function boundary

New module `mj-core/src/state/child_lifecycle_machine.rs` (+ `model.rs`), no I/O, no clock. Reuse V1 `admit` etc. by calling them.

```rust
pub struct ChildImage {            // what recover() reads: durable only
    state: SessionState,           // Running | Parked | Error | Closing | Destroying | Stopped
    has_intent: Option<IntentPhase>, // worker_restart_intents row (Prepared|Swapping|AwaitingReadiness)
    close_kind: Option<CloseKind>,
    outbox_unaccepted: bool,       // child_has_undelivered_mail
    brief: BriefReceipt,           // Accepted(ordinal) | Rejected | Unknown   (projection)
    startup_group: GroupPhase,     // Pending|Delivering|Accepted|Failed
    last_error_is_wake_failure: bool,
}
pub struct ChildWorld {            // volatile, per daemon incarnation
    registry: Option<(LifecycleKind, Origin, Committed)>,
    queue_has_person_intent: bool,
    gate: GateFacts{ draining, closed, foreground, background: Option<BackgroundWork>, lease },
    memory_slot_free: bool,
    close_requested: bool,
}
pub struct WorkerFacts {           // observed under the idle barrier
    alive: Liveness{Alive,Dead,Unknown}, idle_reserved: bool, queued_prompts: bool,
    active_turn: bool, brief_receipt: Option<Ordinal>, native_session_id: Option<String>,
}
pub enum Event { ParkRequested{housekeeping}, ParkAdmitted, IdleReserved(WorkerFacts), WorkerStopped,
    WroteNative, WroteParked, ActorReleased{timed_out}, ParkFailed, UnparkRequested{trigger}, UnparkAdmitted, PreparedOk,
    CommitWake, WorkerStarted, Ready, WakeFailed{liveness}, StartupRejected{cause}, CloseRequested, CloseCommitted,
    ParentSuspend, ParentDestroy, DaemonCrash, Handoff, WorkerCrashed, ReplyLost, ... }
pub enum Effect { RefuseDefer, StopBackgroundTasks, ReserveIdle, StopWorker, RemoveReturnNotice, HarvestLogin,
    WriteNativeId, WriteState(SessionState,&LastError), BeginWake(IntentPhase), StartWorker, ActivateIntent,
    RollbackWake, RetireIntent, FailStartupGroup, ReleaseLease, RejectQueuedPrompts, ... }
pub fn step(world: &mut ChildWorld, image: &mut ChildImage, event: Event) -> Vec<Effect>;
pub fn recover(image: &ChildImage, liveness: Liveness) -> Vec<Effect>; // daemon-restart decisions
```

Smaller pure functions that production can call first (low-risk extraction, each replaces an inline predicate):
- `park_admission(ParkAdmissionInput{mode, registry, person_queue, gate, intent_exists, memory_free, draining}) -> Admit|Defer|Refuse` —
  replaces LC:344-360 + 696-710 (one decision, one owner, input assembled once under the owner lock).
- `park_decision(session_state, close_requested, unaccepted_mail, idle: Option<WorkerFacts>, failure: Option<(&BriefReceipt)>) -> Park|Busy|NotRunning|StopForFailure` —
  replaces D:238-255, K:205-257. This is where the #1744 item 3 check lives (`brief receipt at barrier`).
- `park_commit_order() -> [WriteNativeId, WriteState]` — or better a single transaction `park_session(native_id, state)` (one durable write) so the crash window between 10 and 11 disappears.
- `unpark_decision(state, intent, liveness)` → `AlreadyRunning | RetireDeadIntent | RefuseLiveBoot | Begin | Refuse(state)`; replaces K:598-626.
- `wake_failure(liveness, exit_record, move_dest) -> RollbackToParked | MarkError | LeaveForActor`; replaces K:710-775.
- `parked_predicate(state, park_running)`: single named function `ChildLife::of(state, registry)` returning `Running|Parking|Parked|Waking|Closing`,
  used by subagent_input.rs:765,901, api.rs:2441, mailbox_delivery.rs:607, D:327.
- `close_of_parked(record, owns_environment, allow_owner_closing) -> Destroying|Closing|None` (already a pure shape in mj-store/sessions.rs:1878).
- `startup_rejection(group_receipts_at_barrier, worker_facts) -> Stop(cause) | AcceptedInstead(ordinal) | Busy`.

Production call sites: LC:344-360,696-710; D:238-255; K:200-298 (`stop_idle_subagent_worker`), K:586-783 (`unpark_subagent_worker`);
mj-store `begin_subagent_unpark`/`fail_subagent_unpark_with_rollback` (guards stay SQL, decisions come from the pure function);
subagent_input.rs/api.rs/mailbox_delivery.rs (the parked predicate); ST:1559-1575, 1629-1648 and D:165-224 (startup rejection);
close.rs `stop_borrowed_workers` (single snapshot).
Model environment faults: daemon crash between every durable write (K steps 10/11, U steps 6/9/10, D reject step 3/4), worker crash
(any time, including between idle reservation and stop), handoff closing admission at each `activity_unless_draining`/`end_resumable_work`,
lost reply for `ReserveIdle`, `StopWorker`, `Unpark` start, worker replacement in flight (V4 intent present), concurrent person close /
destroy / parent Suspend / Move, `send_input`/mail arriving at each step, a project-memory-writing background task.

## 9. Candidate properties (plain words)

Safety:
S1. No child is both `Parked` and holding a live worker once the daemon is quiescent (the park never leaves a live worker under a `Parked` record).
S2. A worker is never stopped by a park or startup-failure stop while it holds an accepted-but-uncompleted prompt, a queued prompt, or an
    unaccepted outbox message for the child (no lost task). (#1738)
S3. A child whose original brief was accepted and completed is never recorded as a failed start (#1744 item 3).
S4. A `Parked` record never has a `worker_restart_intents` row; a durable intent implies the record is `Running` (or another owner's state) — the single-transaction invariant of `begin_subagent_unpark`.
S5. Two lifecycles/boots never own one child's worker simultaneously (housekeeping Park, Unpark, Restart, Move); a committed `WorkerReplacement` is never
    cancelled by a foreground lifecycle (#1744 item 1) — or, if the design allows it, the orphan is always settled.
S6. Any prompt submitted to a child during a park is either delivered to a worker that is alive after the park, or definitively rejected
    (the caller can resubmit with the same identity); never silently dropped or applied twice.
S7. Handoff admission is never held across worker readiness waits, preparation, recovery copies; it is held across the commit write and worker swap.
S8. Destroy/close of a parked child never starts its worker; Suspend of a parent with parked children yields exactly the same records for them as with live ones.
S9. `max_concurrent` live children is not exceeded (check-then-act race on the cap — expect this to be *found*, then decide).
S10. Project memory: every write by the child made before its worker stopped is synced before `Parked` is recorded (#1744 item 2) — or the gap is documented as a tolerated loss.
S11. A `Parked` write never overwrites a newer lifecycle fact (Closing, Destroying, close_kind) written by another owner.

Liveness (under fairness of the coordinator, actor, and a non-crashing daemon eventually):
L1. A finished, informed, idle child with no pending input is eventually `Parked` (or its deferral reasons end).
L2. An accepted wake eventually yields either a ready worker with intent activated, or the child is back at `Parked` with the failure
    recorded — also across daemon crash (the "gap" in §3.3).
L3. A pending parent message to a `Parked` child is eventually delivered after the unpark, or refused with a durable reason; queued input under
    a drained gate is retained and retried.
L4. Startup rejection with no accepted brief eventually leaves the child stopped, group failed, parent told; with an accepted brief it never leaves a stopped child.
L5. A close of a parked child eventually settles `Stopped`/destroyed, even after a crash between the intent write and the teardown.

Mutants to plant (past defects, from this slice): park without idle reservation; park ignoring unaccepted mail; park preempting a worker
replacement (#1738 before 6d36ecf2c); park without memory slot held; `Parked` written before worker exit; Parked written from stale record
overwriting Closing; unpark commit without intent; unpark preempt after commit without releasing the intent; failed wake not rolling back
`Parked`; startup rejection stopping an accepted brief (#1744-3); `child_has_handed_back` for a failed park; cap bypass.

## 10. Open questions

Q1 (P). Should the model treat `stop_idle_background_tasks` as an effect with an irreversible side effect on `Busy`? It stops tasks even when the park then declines.
Q2 (P). Does destroy of a child mid-Unpark leave an orphaned `worker_restart_intents` row? Not verified; FK cascade on `sessions` delete is likely.
Q3 (L). On crash after `begin_subagent_unpark` with a worker that never becomes ready, the child stays `Running` with a dead worker (actor recovery) rather than rolling back to `Parked`. Intended?
Q4 (C). Park writes `native_session_id` then the lifecycle row in two transactions: is a single transaction acceptable, or does the "lifecycle save doesn't own the column" rule require both?
Q5 (C). The 15 s "release anyway" after writing `Parked` is a timeout-as-permission; what happens to a prompt submitted to an actor that lingers? The lease is dropped regardless.
Q6 (P). Is the deferred `rejecting` startup path (ST:1629) still reachable for new data? If not, the model can omit it and a cleanup can delete it.
Q7 (L). `ParkOutcome` conflates three Busy reasons and two `Parked` meanings; the pure boundary should return a richer enum, with the existing three-value enum derived for callers.
Q8 (P). Is the cap check (`ensure_subagent_slot_available`) expected to be atomic with the wake commit? Today a `Controller::load` snapshot decides.
Q9 (P). `stop_borrowed_workers` computes `active_borrowers` twice on different snapshots; can a child be unparked between them and be missed by the stop list? The durable walk (`list_subagents_among`) probably covers it.
Q10 (C). `quota_ordinal` is unused in production; delete to simplify the boundary.
Q11. Boundary crossings noted, not mapped: borrower registration/`ensure_container_parent_available`, `IdleWorkspaceLease`
     (`workspace_lease.rs`), handback settlement (`settle_child`, `reconcile_child_report`, `ReportNudge`), Move of parked children
     (`move_session.rs` 1914, 3493, 4348, 4416, 6583-6751), mailbox delivery machine.
