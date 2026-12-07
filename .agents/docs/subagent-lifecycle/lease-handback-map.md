# Workspace borrowing, IdleWorkspaceLease and handback settlement: reconnaissance map

Read-only. Repository at master `a5c3c52c5`. "Confirmed" = I read the code at the cited line. "Likely"/"possible" = inferred.
Paths are repo-relative. Line numbers are from this checkout.

---------------------------------------------------------------------------------------------------

## 0. Summary of the three protocols

1. **Borrowing.** A "borrower" is a sub-agent session whose `environment_bindings` row points at its parent's environment (`state.environment_owners[child] != child`). It runs a worker inside the parent's container and edits the parent's checkout. Registration is one SQLite writer transaction. A second, in-memory RwLock (`borrower_registration_gates`, keyed by workspace owner) lets suspend-blocker repair exclude registration. The RwLock is the only thing that binds the "enumerate borrowers" decision to the "mutate checkout" decision, and it exists only in daemon memory.
2. **IdleWorkspaceLease.** A connection-scoped, worker-side barrier (a `BeginCheckpoint` command) plus the session actor's exclusive relay connection plus a `WorkerPermit` derived from a per-session `SessionAdmission`. Nothing about the lease is durable. The lease is released by dropping the connection (worker cancels the barrier on EOF). Callers write their own durable intents (worker restart intent, container upgrade, Parked record) while holding it.
3. **Handback settlement.** There are two routes for a child's handback text (worker-local into the relay journal, or daemon queue into SQLite) and two routes for the finish report to the parent (worker-local peer socket with a `LocalFinishReceipt`, or daemon outbox). The "told exactly once" fact is the pair (`mailbox_outbox.event_key` UNIQUE, `subagent_sessions.record_json.reported_finish`) written in one SQLite transaction by `enqueue_subagent_reports_with_locally_reported`. Parking is gated on that marker.

`wait` no longer exists as a tool. `list_agents` is a read-only, non-durable projection.

---------------------------------------------------------------------------------------------------

## 1. Borrower registration

### 1.1 What a borrower is (confirmed)
- `State::borrowed_members(owner)` (`mj-core/src/state.rs:3131`): ids in `environment_owners` with owner == `owner_id`, id != owner, and `environment_owner_id(id).is_some()` (session record exists).
- `State::active_borrowers(owner)` (`state.rs:3143`): `borrowed_members` filtered by `sessions[id].state.is_active()`. `is_active` (`state.rs:918`) includes `Provisioning, StartupCleanup, Running, Disconnected, Checkpointing, Closing, Destroying, Parked, Error`.
- Orchestrators own their environment (`owns_environment == true`), so they are not borrowers of their parent; their own children borrow *their* environment. `direct_owned_child_ids` / `suspendable_owned_child_ids` (`state.rs:3156-3179`) are the owner-side sets.
- The workspace owner of any session: `State::workspace_owner(id)` (`state.rs:3277`), from `environment_owners` (loaded from `environment_bindings`).

### 1.2 Registration path (confirmed)
`RuntimeState::start_subagent_session` (`mj-daemon/src/daemon/create.rs:395`), reviewers via `ControllerReviewEnvironment::register_child` (`mj-daemon/src/review_host/controller_environment.rs:187`):

1. `activity("subagent admission")` (daemon handoff admission; refused when draining).
2. If not an orchestrator: `borrower_registration_gate(parent)` (`mj-daemon/src/daemon/state.rs:299`) returns `Arc<RwLock<()>>` for the workspace owner, from a `BTreeMap<String, Weak<RwLock<()>>>`. Take **`try_read()`**; failure -> refusal "Cannot start a sub-agent while suspend blockers are being repaired on its workspace." (non-blocking; a refusal, not a wait). Guard held until after `finish_subagent_registration`.
3. `blocking(...)`: `Controller::load()` (snapshot from SQLite), idempotent replay via `lookup_subagent_request(parent, request_key)` (returns `(existing, needs_provisioning, registered_here=false)`), else `prepare_subagent_report_root` (**external I/O on the target, before any durable write**), then `Controller::register_subagent_inner` (`mj-controller/src/controller/subagents.rs:297`).
4. `register_subagent_inner` reads from the in-memory `Controller` snapshot: parent record, parent harness, `ensure_parent_may_delegate`, parent `state.is_active()` and `target.is_some()`, `validate_subagent_parent` (depth-2 rules), profile readiness. Builds `SessionRecord` (state `Provisioning`, borrowed locator from parent target) and `SubagentRecord`. Calls `manager.register_starting_blocking(child_id)` **before** the durable write (a daemon-memory registration), then the store write, then `registration.publish()`.
5. Durable commit, `register_subagent_with_startup_admitted` (`mj-store/src/database/sessions.rs:235`), one `BEGIN IMMEDIATE` transaction: 
   - `admit(committed_state, relation)`: `ensure_subagent_slot_available` (`subagents.rs:622`) for `Worker` kind (cap = `config.subagents.max_concurrent`; counts `active_borrowers(owner)` of kind Worker plus owned orchestrators, filtered by `has_live_worker`). Reads the writer's cached committed state, not the transaction.
   - parent `sessions.state` re-read inside the tx; `can_receive_child_work()` (`state.rs:935`: Provisioning/Running/Disconnected/Checkpointing/Parked).
   - `ensure_container_parent_available` for borrowers (`session_restart.rs`): parent's environment must be Active (this is the durable "admission closed" for retiring environments).
   - oracle uniqueness (`OracleAlreadyLive`).
   - `insert_session_with_parent` (binds child to the parent's *current* environment id; `rebind_borrower` at `environments.rs:499` re-binds to the parent's environment if it changed), `insert_create_intent`, `record_child_accounting`, `subagent_sessions` row, startup deliveries (initial prompt), report dir.
   This is **one durable crash point** for registration: before commit nothing exists; after, child + relation + first prompt + environment binding all exist together.
6. After commit, in memory: `environment_owners.insert`, `sessions.insert`, `subagents.insert` in the local `Controller`.
7. `finish_subagent_registration` -> `start_registered_subagent`: `reload_controller()` (publish to daemon snapshot), queue first startup delivery, admit the provisioning lifecycle. On failure after registration: `fail_unstarted_subagent` moves the child to `Error`. On a daemon crash between step 5 and the lifecycle taking over, recovery is by `recover_registered_subagent_startup` (`subagents.rs:665`) and the startup-delivery rows.

### 1.3 Serialization (3cd915963) (confirmed)
`resolve_suspend_blockers` (`mj-daemon/src/daemon/close.rs:160`) runs in a spawned task:
1. `activity_unless_draining("resolve suspend blockers")`.
2. `try_enter_foreground(parent)` (no wait, no preemption; refuses on any holder or draining).
3. `borrower_registration_gate(parent).try_write()`; failure refuses "a sub-agent is starting".
4. `reload_controller()` (so reviewers registered directly in the store are seen).
5. Enumerate `active_borrowers(parent)` from the daemon snapshot, sort, drop parent id. For each: `try_enter_foreground(borrower)` (**refuse** on busy). Read `session_record(borrower)` only *after* holding its admission.
6. Concurrent (`join_all`) `acquire_suspend_blocker_lease` (`close.rs:25`) per target. Only `state == Running && target.is_some()` gets an `IdleWorkspaceLease::acquire` (5 s `wait_for_session`, 30 s lease). `Parked`, stopped, `None`-target borrower: no lease; the foreground admission alone fences unpark. A borrower in `Provisioning`, `Disconnected`, `Checkpointing`, `Closing`, `Error`-with-target: refused with a message naming the borrower (parent path has its own text).
7. On any failure: release already-acquired leases, drop admissions, return the first error.
8. `process_probe(60 s)`: `Controller::load()?.resolve_suspend_blockers` (git index flag clearing, worktree relocation on the target; **external effects, not durable in SQLite**).
9. Release all leases (`ReleaseCheckpoint` + wait for barrier gone, 30 s timeout each), drop admissions, recompute `preflight.interrupting` and `children_not_handed_back` from published verdicts.

Fixed-point claim in `ca6fa2a7f` ("walking active_borrowers in sorted order until a fixed point") is **no longer in the code**: 3cd915963 replaced the walk with a single enumeration under the write guard. The RwLock is what makes one pass sufficient (confirmed from code; the commit text of ca6fa2a7f is superseded).

### 1.4 Interleavings and holes (confirmed unless marked)
| Actor | Step it can interleave at | Outcome today |
|---|---|---|
| Registration (`try_read`) vs remediation (`try_write`) | any | Whichever arrives second is **refused** (not queued). Both are spurious-refusal sources under contention; neither can wait. |
| Orchestrator registration | never takes gate | Correct: owns its environment, is not a borrower of the owner whose checkout is repaired. But an orchestrator's *own* children borrow the orchestrator's environment and take the gate keyed by the orchestrator id (via `workspace_owner(parent)`). Remediation of the top-level parent does not include them; **possible gap** if remediation of the parent can touch the orchestrator's checkout (it should not; they are separate environments). |
| Child `unpark` (Parked -> Running) | during remediation | Blocked by the child's foreground admission held for the whole remediation (confirmed for enumerated borrowers). Not blocked for a child that was *not* `active` at enumeration (e.g. Stopped child later resumed): resume of a stopped child goes through lifecycle admission and `ensure_subagent_slot_available`, not through the gate. **Possible**: a Resume of a Stopped borrower during remediation is not fenced by the RwLock (check `resume`/`unpark` call sites for gate use; I found none). |
| Daemon crash during remediation | step 8 | Leases die with the daemon connection (worker cancels barriers on EOF); git edits half-applied; no durable record of "remediation in progress". The probe is bounded to 60 s and is retried by the user. |
| Daemon handoff | steps 1-9 | The task holds `activity_unless_draining` for the whole duration, up to 30 s (lease) + 60 s (probe) + 30 s (release). AGENTS.md says admission waits must take seconds. 60 s matches the ForceDestroy bound but the lease acquisition (30 s each, concurrent) is an extra bound. **Open question.** |
| `try_enter_foreground` on a borrower held by an unrelated background holder | step 5 | Remediation is refused with a message naming the holders; no wait. |
| File upload (`write_workspace_file`, `api.rs:5166`) | any | Takes `enter_foreground(session)` + `IdleWorkspaceLease::acquire` for **only the written session**. If the session is a borrower, the shared checkout is also written by the parent and other borrowers; **nothing fences them**. Confirmed: no borrower-registration gate and no sibling leases. **Possible defect/gap** (the same race b398b2d6a fixed for suspend repair). |

### 1.5 Facts with more than one owner (borrowing)
1. **"May a new borrower attach?"**: decided by (a) in-memory `borrower_registration_gate` (remediation exclusion); (b) the writer transaction's `can_receive_child_work` on parent state; (c) `ensure_container_parent_available` / environment phase `Active` (durable retirement fence; `begin_environment_retirement` "closing admission and selecting the writers are one serialized decision"); (d) slot cap against `committed_state()` (not the tx); (e) `Controller::load()` snapshot checks in step 4 (stale by construction; the tx re-checks only (b)-(d)); (f) the parent's worker-side `mutating_admission_open` flag (`SetSubagentAdmission`, `mj-worker/src/worker_runtime/subagents.rs:1299, 2304, 2583`, set by Move) which refuses `Spawn` at the worker before the daemon sees it. (a) and (f) are not durable-state-derived; (a) is lost on daemon restart by design.
2. **"Is this session a live borrower?"**: three predicates: `is_active` (`active_borrowers`), `can_receive_child_work` (registration), `has_live_worker` (slot count, `stop_borrowed_workers` input, `subagents_occupy_container` uses `target.is_some()`). Close/suspend (`stop_borrowed_workers`, `close.rs:808`) reads `active_borrowers` twice from two different snapshots (daemon in-memory controller at 814, then fresh `Controller::load()` at 826-831); borrowers registered between are in the second set but have `Liveness::Unknown`.
3. **"Borrower cap"**: `ensure_subagent_slot_available` is called from registration (in tx admit, on `committed_state()`), `unpark_child` (`api.rs:2450`, on `Controller::load()`), and the spawn tool path; each reads a different snapshot.

---------------------------------------------------------------------------------------------------

## 2. IdleWorkspaceLease and the idle predicate

### 2.1 Structure (confirmed, `mj-controller/src/controller/checkpoint/workspace_lease.rs`)
```
IdleWorkspaceLease {
  lease: ManagedSessionLease,      // actor-owned relay connection, exclusive; Drop = drop connection (barrier cancelled) + tell actor to reconnect
  command_id: String,              // the barrier's command id
  harness, replacement: WorkerReplacement{AutomaticUpgrade|Other},
  ready_cursor: RelayCursor,       // from checkpoint_ready
  _worker_owner: WorkerPermit,     // in-memory capability from SessionAdmission (Foreground | Background)
}
```
Two constructors, which **differ in how idleness is decided**:

**A. `acquire_for_replacement` / `acquire_for_upgrade`** (`:35`). Callers: worker_restart (upgrade `worker_restart.rs:442`, swap `:694`), container_upgrade (`:89`), subagent_park (`:235`).
1. `WorkerPermit::acquire(session_id, admission)` (in-memory; fails if admission is not this session's or ended).
2. `timeout(30 s)` over: `handle.lease_idle_connection(harness, replacement, admission)` -> actor `ActorCommand::Lease{mode: IdleReplacement}` (`mj-session-runtime/src/session_manager/actor.rs:2088`): refuses on reviewer tasks, on `lifecycle.is_leased()` (logs an error), syncs the connection, **actor-side `safe_to_replace_for` on the actor's synced snapshot** (`:2158`); on false replies `SessionNotIdle` (mapped to `Ok(None)`); cancels reviewer tails, `stop_observing`, hands over the connection and marks the actor leased.
3. `reserve_connection_for_upgrade` (`:72`, a nested 30 s timeout): controller-side `safe_to_replace_for` (3rd evaluation); then either `ReserveIdle` (protocol >= 21, no preparation failure, no legacy goal) or `BeginCheckpoint` + poll loop (25 ms sleep) with a `sync()` each round, `checkpoint_barrier_is_ready`, `validate_checkpoint_barrier_snapshot` (barrier id and ready cursor; `last_harness_turn_started_ordinal > cursor` -> `CheckpointDeferred`), clear barrier flag in the snapshot copy, **`safe_to_replace_for` again** (4th). Legacy-goal path confirms with `ReserveIdle` under the same command id afterwards.
   - Worker side of `ReserveIdle` (`mj-worker/src/relay/requests.rs:870`): `safe_to_replace(harness)` (always `WorkerReplacement::Other`) **and** no `active_monitors` **and** no `reviewer_admissions`, else `IdleReservation{ordinal: None}`; a repeated command id confirms an accepted barrier without re-checking idle.
4. Callers then call `reserved_snapshot()` / `verify_for_upgrade()` (`:166-227`): `sync()`, barrier ready and cursor unchanged, `validate`, barrier flag cleared, **`safe_to_replace_for` (5th)**; **queued prompts count** here (a prompt queued behind the barrier makes it false).

**B. `acquire`** (`:234`): for file writes (`api.rs:5194`) and suspend-blocker repair (`close.rs:50`). `lease_connection` (Normal mode: **no actor-side idle pre-check**, no reviewer refusal), `sync`, controller-side `ensure!(safe_to_replace(harness))`, `BeginCheckpoint` (not `ReserveIdle`; so **no worker-side atomic idle check and no monitor/reviewer check**), poll until ready, with `ensure!(!has_work_in_flight())` each round, then `verify()` which **clears `queued_prompts`** before `safe_to_replace` (queued prompts behind the barrier are tolerated). `release()` submits `ReleaseCheckpoint` and waits for the barrier id to vanish (30 s).

So B and A use different predicates, different atomicity (observed idle + barrier admitted after earlier-started commands settle vs worker-atomic reserve), and different treatment of queued prompts.

### 2.2 The idle predicate: every evaluation site (confirmed)
Core: `mj_core::activity::safe_to_replace_for(facts, harness, replacement)` (`mj-core/src/activity.rs:708`) = `is_quiet(facts)` (i.e. `quiet_at(...).is_yes()`, **reads the wall clock** via `crate::clock::epoch_millis()`; `turn_imminent` depends on `now_ms`) and `replacement_provider_blocker` (Codex needs `goal_synchronized`; Kimi needs `background_work_known == Some(true)`; Antigravity, and `AutomaticUpgrade` for legacy Antigravity).
`RelayOperationalState::facts()` (`mj-core/src/relay/snapshot.rs:1316`) is the single translation from snapshot to facts. It does **not** include `pending_mailbox_events`, review-open, or reviewer admissions.

Evaluation sites:
1. Actor lease pre-check (`actor.rs:2158`), on the actor's last synced snapshot.
2. `reserve_connection_for_upgrade` start (`workspace_lease.rs:78`).
3. Worker `ReserveIdle` (`requests.rs:874`): uses `safe_to_replace` (Other) plus monitors/reviewers.
4. `reserve_connection_for_upgrade` loop (`:133`).
5. `verify_reserved_snapshot` (`:225`).
6. `acquire` (B): `:245`, `:283` (`has_work_in_flight`), `:302` (`verify`).
7. Worker suspend-busy predicate (`requests.rs:1120-1227`, `SuspendBusyReason`): a *separate* list (monitors, review, other barrier, running turn/retry/steering/auth retry/session setup/kimi settlements/goal/turn imminent, background tasks, queued prompts, undelivered mailbox, quiet) that calls `safe_to_replace_for(Other)` only as `UnknownBackgroundWork`. Suspend slice, noted here only because it is the third idle definition.
8. Daemon background policy (`mj-daemon/src/daemon/snapshot.rs:424`): advisory (`quiet`, `idle_replacement_blockers` for logging and the decision to try an upgrade).
9. `replacement_blockers` (`activity.rs:769`): a **second, hand-maintained** list of reasons that "must equal exactly `!safe_to_replace`" (docstring says "Empty exactly when ... true"). Not enforced by construction.

### 2.3 What each lease user writes while holding it (crash points)
- **Worker upgrade** (`worker_restart.rs:353-`): preparation (download/stage) under background admission; `widen_for_swap` (wait for slot); `WorkerPermit`; `container_upgrade_owns_target` check; `worker_restart_machine::admission(false, intent_exists)`; `activity_unless_draining("worker swap")`; lease; `reserved_snapshot`; **durable `begin_worker_restart` (intent, phase Prepared)** -> `install_staged_worker_binary` -> `advance_worker_restart(Swapping)` -> `stop_worker_after_target_recovery` -> start (phase AwaitingReadiness via `before_start_worker`) -> connect -> `wait_for_native_session` -> `adopt_replacement_native_session` -> `finish_worker_restart`. V4 (`worker_restart_machine.rs`) decides admission/pre_stop/launch/recovery; the lease is **outside** V4. A daemon crash after the barrier but before `begin_worker_restart` leaves nothing (barrier cancelled by EOF). After `begin`, V4 recovery owns it.
- **Swap/restart** (`replace_session_worker_for`, `:640-`): same shape, with `interrupt` pre-step using `lease_connection` + `CancelTurn` + 5 s poll *outside* any barrier, then lease.
- **Container upgrade** (`container_upgrade.rs:66-139`): loop; lease (Other), `protocol >= 21` ensure, `verify_for_upgrade`, `commit()` closure (durable ownership commit), stop worker, copy control state, replace container, restore, start worker, finish. Resumable-work begin/end brackets around the swap.
- **Park** (`subagent_park.rs:190-301`): `run_admitted(admission)`, `verify_cached_target`, lease (Other), `reserved_snapshot` (**second** idle check), optional quota-assessment recheck against the leased snapshot, `stop_worker_after_target_recovery` (external), `remove_daemon_return_notice`, `harvest_parked_login`, **durable `adopt_native_session_id` then `save_lifecycle_session(Parked)`** (two writes; a crash between leaves `Running` with a dead worker; recovery then reconnects/restarts), wait for the manager to drop the session (50 ms poll, `PARK_RELEASE_TIMEOUT`, warns and proceeds), drop lease. Park decision logic is the other child's slice.
- **`restart_worker_after_checkout_recovery`** (`:260`): uses `reserve_connection_for_upgrade` + `verify_reserved_connection` on a **standalone connection it opened itself**, bypassing the actor lease and `WorkerPermit`-via-lease (but holds `activity_unless_draining`). A distinct path to the same worker-side reservation.
- **Suspend-blocker repair** and **file write**: see 1.3, 5194. Durable writes: none in SQLite (git/FS only).

### 2.4 Concurrent actors against the lease (confirmed unless marked)
- **Prompt submission by another client**: not rejected. The actor queues prompts while leased and forwards on release (`handle.rs:163`). Direct worker clients (peer socket, other attached clients) are held by the worker barrier (`BeginCheckpoint` queues, doesn't start). A prompt that lands behind a replacement barrier makes `verify_reserved_snapshot` false (A) but is tolerated by `verify()` (B).
- **Child local finish -> parent peer mailbox** (`spawn_local_finish`, `subagents.rs:2100`): reaches the *parent's worker socket* directly, bypassing the daemon and the parent's `SessionAdmission`. With the parent barrier held it queues in the parent's journal. `facts()` ignores pending mail, so an upgrade/restart/park lease can be granted while a wake event is pending; the journal preserves it (confirmed that upgrade keeps the relay journal). **Possible**: container-upgrade/Move paths that *copy* control state must carry `pending_mailbox_events` (covered by `1616-pending-mail-in-checkpoints.md`).
- **Daemon handoff**: new `activity_unless_draining` calls are refused; existing leases finish. Leases never persist across a daemon restart.
- **Worker crash**: lease holds a connection; `sync` errors; the actor reconnects after drop. Barrier state across a *worker* restart (journal replay) is not read by the lease; callers treat the error as a failure. **Likely** that the barrier is not persisted as active across restart (needs the relay model; belongs to the relay plan).
- **Move / Suspend / Restart / Destroy** of the same session: the lease requires `SessionAdmission` (foreground or background) from the per-session `RecoveryGate`; `lifecycle.is_leased()` in the actor rejects a second lease ("session already has a lifecycle operation", logged as an error: the gate should have made that impossible). Move's `admit` (V1) decides which lifecycle request wins; the lease itself carries no Move knowledge. `container_upgrade_owns_target` and `load_worker_restart` are read **without** a lock between the check and `begin_worker_restart`; the store's `borrowed_move_and_container_upgrade_are_transactionally_exclusive` test (`session_move.rs:1363`) shows the exclusion is meant to be in the store.
- **Parent vs. borrower**: a lease on the parent does not fence borrowers (only suspend-blocker repair acquires borrower leases). Worker upgrade/restart of a *parent's worker* leaves running children in the container (they are separate processes), but `restart_worker_after_checkout_recovery`'s notice says "accepted work and children are kept".

### 2.5 Facts with more than one owner (lease)
1. **"Is the worker idle for replacement?"**: nine evaluation sites (2.2), two atomicity regimes (A vs B), three treatments of queued prompts, a hand-maintained `replacement_blockers` twin, and a wall-clock read inside the predicate.
2. **"Who owns the worker right now?"**: `SessionAdmission` (gate), `WorkerPermit` (task-local), actor `lifecycle.active_lease`, and the worker's barrier id; the actor treats a second lease as a logged internal error.
3. **"Is a worker restart in progress?"**: `worker_restart_intents` table (V4 `admission`) and `container_upgrade_owns_target` (separate table) are both read, in two statements, before `begin_worker_restart`.

---------------------------------------------------------------------------------------------------

## 3. Handback settlement and parent acceptance

### 3.1 The chain, step by step (confirmed)

**Worker (child), under the relay owner lock**
- W0. Per-event tracker `LocalTurnReport` (`mj-worker/src/relay/reporting.rs:32-221`): start position, steer target, last assistant segment. In memory; rebuilt from `hot_events` on restart (`rebuild_local_turn`). A turn whose start left the retained window is unreportable locally.
- W1. Handback tool, local route `try_local_handback` (`mj-worker/src/worker_runtime/subagents.rs:1966`), only for a *plain borrowed worker* (`handback_tool && Worker && !orchestrator && !oracle && has parent`):
  1. `cached_result(request_id)` -> replay same answer.
  2. A request already in the daemon queue stays on the daemon route.
  3. `effective_review_open()` (relay `review_open` or pending local review requests) -> fall through to the daemon (`checked:false`).
  4. Under `relay.write`: `spoil_checkpoint_cut()` (cancels a ready checkpoint cut for this barrier), Claude turn open, **`originating_command_id()`** (the running turn). None -> "no turn is running".
  5. `validate_handback_message`; `check_handback` (classifier gate; may bounce; slow check delivers unchecked, `8ad2f6a1d`).
  6. Re-check review open; then `record_local_handback` (`reporting.rs:444`) under **one** relay write: review-open or pending review request -> `ReviewOpen` (fall through, `checked:true`); same carried turn already in `recorded_handbacks` -> `AlreadyDelivered`; else `submit_command(RecordLocalHandback)`. 
  7. `RecordLocalHandback` applies in one relay transition (`mj-core/src/relay/snapshot/commands.rs:559`, `mj-worker/src/relay/commands.rs:2198`; 698dc8d81): push into `recorded_handbacks` (cap 32; dedup by carried root), `settle_handback_quota` clears `retry_at_ms/reset_at_ms` for the answered turn, and, if the handback answers the current assessment turn, **terminalizes queued `QuotaRetry` prompts** (ordinal form `retry_ordinal == assessment.completed_ordinal`, and the legacy Move form `QuotaRetry(operation_id)` when an in-place hold exists), reported as `QueueChanged{removed_command_ids}`.
- W2. Turn end: `prompt_local_finish` / `autonomous_local_finish` -> `reportable_local_finish` (`reporting.rs:313`), pure on `(snapshot, tracker, arguments)` but reads `self.close_pending()`, `active_hook_lease`, `kimi_task_settlements_pending`. Refuses (daemon owns the report) when: not idle, queued prompts, active prompt, hook lease, any `wake` pending mailbox event, goal running, close pending, review open, not a clean `Finished` stop, diagnostic present, unsubmitted capacity retry / retry assessment / unsubmitted quota recovery, Kimi settlement pending, `handback_tool && no recorded handback for this turn` (daemon owes a reminder), `resumed_message_id` without a handback, empty mailbox-wake turn. Sets `pending_local_finish` (**not journaled**). Consumed after the transition by `take_reportable_local_finish` (`unix/dispatch.rs:1207, 2365`) -> `deliver_local_finish`.
- W3. `spawn_local_finish` (`subagents.rs:2100`): plain worker with parent, no pending local review requests, `try_enter_quiesce_mutation` (refuses silently when quiescing; commit 918e65366 holds this guard through delivery and receipt). Builds `SubagentFinishedReport` (`build_completed_worker_report`), key `subagent_report_key(parent, child, Turn{start_position, completed_ordinal, "completed"})`, `after_event_keys` = newest unconfirmed send order (persisted endpoint state). Spawns a task: `submit_peer_mailbox_to_parent` -> `submit_peer_mailbox_with_commit` (`peer_client.rs:300-412`): hello, `before_submit()` (persist route and uncertainty), `SubmitPeerMailbox`. Outcomes: `Accepted{ordinal}`, `ExplicitFallback{target_refused}`, `LostAck`. Only `Accepted` continues: `confirm_parent_predecessors` (persist endpoint state) then `record_local_finish` (journal `RecordLocalFinish{LocalFinishReceipt{completed_ordinal, command_id, event_key, identity, parent_accepted_ordinal}}`; dedup by `completed_ordinal`; cap 32). **`LostAck` and refusal are not retried here**: the daemon owes the report.
  - Crash windows: (a) worker crash after the parent accepted and before `record_local_finish` journals -> receipt lost; (b) crash before submit -> nothing sent; (c) parent accepted + receipt journaled -> daemon sees `locally_reported_finishes`.

**Daemon**
- D1. `sync_child_handbacks_from_view` (`mj-daemon/src/daemon/delegation.rs:917`) copies the worker's `recorded_handbacks` into SQLite (`sync_subagent_handbacks` -> `insert_subagent_handback_in`, `mj-store/src/database/sessions.rs:921`: per-carried-root idempotent in `subagent_turn_handbacks`; `subagent_handbacks` holds the latest with a turn-order guard that compares `session_turn_usage.completed_ordinal` or the active turn).
- D2. Daemon-route handback (`api.rs:2343`): loads relation (`handback_tool`), review state must be `Closed` (`Open`/`Unknown` -> refusal), orchestrator with active children -> refusal, validates message, picks the turn (prepared `turn_target`, live snapshot active turn, or store), `record_subagent_handback` (**one transaction**, idempotent per carried root, returns `recorded`).
- D3. `settle_child` (`delegation.rs:975`), called when the child's turn end is observed. Decision cascade (this is the pure-function candidate): reviewer -> review host; `noticed_turn > completed_ordinal` -> Settled; `review_open` -> AwaitingReview; orchestrator with active children -> AwaitingChildren; `handback_queued` (daemon queue owns an unexecuted handback) -> AwaitingHandback; if `noticed_turn != completed_ordinal || is_handback_reminder(command)`: `remind_subagent_to_hand_back` (`api.rs:3464`) computes `report_state(...)` (pure, `mj-core/src/subagent.rs:1809`) and may send a `HandbackReminder`/`HoldFollowUp` prompt under a deterministic command id (`handback_reminder_command_id(ordinal)`), then durable `record_handback_reminder` / `record_handback_reminder_failed`; `FollowUpSent` / `Held{recheck}` return; then durable **`mark_subagent_turn_noticed`** (writes `record_json.delivered_turn`); then `reconcile_child_report` (below); `Told` -> `park_waits_for_parent_turn` -> else `park_subagent` (lease, 2.3).
- D4. `reconcile_children` (`api.rs:3090`) per child: reviewer/closing/stopping/review-open/orchestrator-active -> `NotNews`; handback queued -> `NotFinished`; `reported_finish == identity` -> `Reported`; else `ready`. For `ready` completed plain workers: reads the child's live relay snapshot `locally_reported_finishes` (receipt must match `completed_ordinal`, `identity`, and `event_key == subagent_report_key(parent, child, identity)` and carry `parent_accepted_ordinal`) -> `confirmed`; else if the worker's protocol >= colocated-P2P and `unanswered_event_keys` non-empty -> `peer_delivery_possible`.
- D5. **The settlement transaction** `enqueue_subagent_reports_with_locally_reported` (`mj-store/src/database/delegation.rs:415`), one SQLite transaction: failed-delivery notices first (key per request); for each ready finish: skip if `reported_finish == identity` or a pre-#1459 folded marker told it; filter `unanswered_event_keys` already advised; then
  - **confirmed + no unanswered**: insert an *already-accepted* `mailbox_outbox` row (`accepted_ordinal = parent_accepted_ordinal`, `ON CONFLICT DO NOTHING`), set `reported_finish = identity`; skipped if `newer` (marker's completed ordinal > this) or `already_enqueued`;
  - otherwise key = correction key (`subagent_unanswered_correction_key`) when unanswered keys remain and (confirmed or peer-possible), else plain `subagent_report_key`; skipped if `newer` or either key already in the outbox; else `enqueue_mailbox_event_with` (pending row) and set `reported_finish`.
  Then `notify_mailbox_outbox_changed`. **The marker and the outbox row commit atomically**; this is the "exactly once" fact on the daemon side.
- D6. Delivery of a pending row to the parent's worker (`mailbox_outbox` drainer; mailbox plan M1/M2). Acceptance sets `accepted_at/accepted_command_id/accepted_ordinal`.
- D7. Park gate: `park_waits_for_parent_turn` (`api.rs:3706`) is true only if the child's worker still has live processes for this ordinal (`liveness.alive > 0`), the parent record is `Running`, `load_report_mail` finds the row (key by `reported_finish`, correction key first), and `report_turn_ended` (`api.rs:3875`) is false: `latest_ordinal >= accepted_ordinal`, key not in `undelivered_mailbox_event_keys`, parent execution Idle, no active turn, no queued prompts. Then `ParkAfterParentTurn{parent}` (retried on the parent's turn end).

### 3.2 "Settled exactly once": the owners today
1. **Per-turn handback text**: worker `recorded_handbacks` (relay journal, dedup by carried root, window 32) **and** SQLite `subagent_turn_handbacks` (unique by carried root). Synced worker -> SQLite by D1. **Daemon route writes only SQLite**; **local route writes only the journal**. The route chosen per request is decided by `effective_review_open` + "request already queued" + `plain_borrowed_worker`. *Possible divergence*: first handback goes to the daemon route (review open), review closes, a retry with a **new request id** goes local (the worker checks only its own `recorded_handbacks`, which lacks the daemon-recorded one) -> two different messages for one turn; SQLite keeps whichever is recorded first (D1 skips), the journal keeps its own, and `reportable_local_finish` would use the journal's message. Not found in tests; needs a model or a read of `check_handback`/"already delivered" handling to rule out.
2. **Per-finish "parent told"**: `reported_finish` marker (SQLite record_json) + outbox row (SQLite) [authoritative for daemon], the parent's relay `delivered_mailbox_event_keys` / `pending_mailbox_events` (key dedup, retention `RELAY_RETRY_ID_RETENTION`), and the child's journal `locally_reported_finishes` (window 32). The local route's event key equals the daemon plain key by construction (`subagent_report_key`), so a daemon enqueue after a lost receipt re-offers the **same key** to the parent; whether the parent drops, rejects, or double-delivers it is the mailbox model's domain (`snapshot/commands.rs:588` `bail!("mailbox event key was queued more than once")` for `DeliverMailboxEvent`; peer submit has its own path). The correction key exists only to carry unanswered-message details that a plain-key duplicate would drop.
3. **Per-turn "child noticed"**: `noticed_turn` (stored as `delivered_turn`) lives in the same `record_json` as `reported_finish`. `mark_subagent_turn_noticed` (`sessions.rs:317`) does a read-modify-write of the whole JSON: `load_subagent` and the `UPDATE` both run inside one `submit_database_write` closure (the serialized writer), so it cannot overwrite a concurrent `reported_finish` update (confirmed). The settlement transaction does the same (reads and writes the relation inside the writer). `set_subagent_resume_with_parent` uses `json_set` instead. Three different update styles on one JSON blob; a mutant "load outside the writer" would lose `reported_finish` updates.
4. **"Has the child handed back?"**: `has_handed_back` (pure, `subagent.rs:2273`, used by `subagent_has_handed_back` for stopped-children notices and `/handed_back` API) vs. `report_state`+marker in `settle_child` vs. runtime verdict `unfinished` (`verdicts.rs:34`, used by suspend preflight and dashboards). `has_handed_back` reduces to `report_state`, so (1) and (2) agree by construction; the verdict one is a separate computation.
5. **"Is the child finished/what is its state?"**: `subagent_status` (`api.rs:4021`) is already pure over `(record, summary, start, closing, ChildProgress)`; `finish_identity` (`api.rs:~3980`) derives the identity; the wait/list/notification paths share it.

### 3.3 `wait` and `list_agents` (confirmed)
- `wait_agents` and `await_children` are decode-only legacy actions; the daemon answers `{"status":"reports_arrive_as_messages","next_action": REPORT_NOTIFICATION_NEXT_ACTION}` and arms nothing (`api.rs:2288`). There is no wait state to model. A parent learns of a finish only by the mailbox event (wakes an idle parent).
- `list_agents` (`api.rs:2094`) is non-durable; reads the parent's queue snapshot (may be unavailable: `queue_status: "unavailable"`), `list_subagent_details` (SQLite), `child_snapshots` (store + live start tracker), projection records, and computes `state` through `subagent_status` with `ChildProgress::unknown` for children it has no snapshot for. It reports state, not reports ("the mailbox carries reports"). It also surfaces `waiting_on` for `Held`, `provisioning_stages`, `parked`, `promptable`. It filters `kind == Worker`. Not a decision point for settlement; it can disagree transiently with D5 (a finished child reads `completed` before its report row exists).

---------------------------------------------------------------------------------------------------

## 4. What V1 and V4 already decide

- **V1 `mj-core/src/state/move_machine.rs`**: `LifecycleRequest::ChildHandback` (`:548`) is **produced from `LifecycleKind::Park`** (`mj-daemon/src/daemon/lifecycle.rs:110`), i.e. the child's *park* operation after handback, not the settlement of the handback. `admit` (`:585`) only distinguishes `identical -> Join`, `!person -> Refuse`, first `ForceDestroy|StopSubagent` by a person -> `Preempt`, automatic-and-uncommitted active -> `CancelAutomaticAndWait`, else `Wait`. A `Park` request is `person: false`, so it is **Refused** when another lifecycle is active ("A coordinator's finished-child park declines instead of preempting", `AdmissionMode::HousekeepingPark`). `lifecycle_allowed_with_pending_move_queue` excludes Park. `child_handback_superseded_continuation` (`:900`) and `quota_recovery_is_current` (`:908`) decide the quota-continuation vs handback interaction in Move (uses `recorded_handbacks` from the worker snapshot: the same field this slice's W1 writes). V1 does **not** cover: settlement, parent acceptance, borrower registration, leases, `safe_to_replace_for`.
- **V4 `worker_restart_machine.rs`**: `admission` (Move owns source / existing intent), `launch`, `pre_stop`, `step`, `recovery`, `native_session_accepted`. All begin **after** the lease is held and the intent is written; `snapshot_readiness` shares readiness facts. Catalogue #33 (`8043956a3`, idle goals as intent) is a change inside `safe_to_replace_for` / ReserveIdle protocol 60, not in V4. The plan's decision (`model-checked-move.md:61`) is to *compose* `safe_to_replace_for` without editing `workspace_lease.rs`. This slice's model can take the lease as an abstract `Idle{ok|busy}` oracle backed by the same pure `activity::safe_to_replace_for`, and put `workspace_lease` decisions in a new pure module that V4 and park both call.
- Delivery machine `mj-core/src/mailbox/delivery_machine.rs` (OutboxRow, RowEvent, RowDecision) already owns the outbox row dispositions (Accepted/Failed/Discarded/Reoffer/BeginAttempt/Uncertain/Pruned). The settlement transaction (D5) inserts rows in the `accepted` state directly with raw SQL (`delegation.rs:519`), bypassing that machine: **a second writer of outbox row state** (flag).

---------------------------------------------------------------------------------------------------

## 5. Proposed pure-function boundary (a)

Two modules, both in `mj-core`, no I/O, no clock (take `now_ms`):

### 5.1 `mj-core/src/state/borrow_machine.rs` (borrowers and workspace lease)

```rust
// State: what is true about one workspace owner. Derivable from durable image + in-memory gate.
pub struct WorkspaceState {
    pub owner: Id,
    pub environment_phase: Phase,            // Active | Retiring | Reclaimed   (durable)
    pub parent_state: SessionState,          // durable
    pub borrowers: BTreeMap<Id, Borrower>,   // durable: {state, kind(worker|reviewer|oracle), parked?}
    pub live_worker_cap: usize,
    pub registration_gate: Gate,             // in-memory: Open | Registering(n) | Remediating   (lost on crash by design)
    pub leases: BTreeMap<Id, Lease>,         // in-memory: none | Held{kind: Replacement|Upgrade|Workspace, barrier}
    pub admissions: BTreeMap<Id, Admission>, // in-memory: per-session foreground/background holder
}
pub enum Event {
    RegisterRequested{child, kind, orchestrator, request_key},
    RegisterCommitted{child},  RegisterRefused{why},
    RemediateRequested{owner}, LeaseGranted{id, kind}, LeaseRefused{id, reason}, RemediationDone,
    BorrowerStateChanged{id, state},   // unpark, park, stop, error, destroy (from other machines)
    GateReleased{..}, DaemonCrash, DaemonHandoffClosed,
}
pub enum Effect { WriteRegistration{..}, AcquireGate(Read|Write), TryForeground(id), AcquireLease(id, kind), ReleaseLease(id), RunRemediation, Refuse(Why), Reload }
pub fn step(state, event, now_ms) -> (state, Vec<Effect>)
pub fn admit_registration(durable: &WorkspaceDurable, gate: Gate) -> Result<(), Why>   // one place for 1.5 (1)
pub fn borrowers_to_fence(durable: &WorkspaceDurable) -> Vec<(Id, FenceKind)>         // replaces active_borrowers + per-state match in close.rs:25
pub fn recover(image: &DurableImage) -> WorkspaceState   // gate and leases empty; borrowers from environment_bindings + subagent_sessions + sessions.state
```
Production call sites: `register_subagent_inner` (`subagents.rs:297`) and the `admit` closure (`sessions.rs:235`), `start_subagent_session` (`create.rs:395`), `register_child` (`controller_environment.rs:187`), `resolve_suspend_blockers` and `acquire_suspend_blocker_lease` (`close.rs:25,160`), `ensure_subagent_slot_available` (`subagents.rs:622`), `unpark_child` (`api.rs:2440`), `write_workspace_file` (`api.rs:5166`, to add sibling fencing if the model shows the race), `stop_borrowed_workers` (`close.rs:808`).

### 5.2 Idle reservation as a pure decision: `mj-core/src/activity.rs` (extend) + `mj-core/src/state/lease_machine.rs`

```rust
// One idle predicate with a reason, evaluated against facts + an explicit instant.
pub enum IdleVerdict { Idle, Busy(BusyReason) }                  // BusyReason replaces replacement_blockers' hand list
pub fn idle_for(facts: &ActivityFacts, ctx: IdleContext, now_ms: i64) -> IdleVerdict
pub struct IdleContext { harness, replacement, queued_prompts_tolerated: bool, monitors: usize, reviewer_admissions: usize, review_open: bool, barrier_ours: Option<CommandId> }
// safe_to_replace_for(..) = matches!(idle_for(..), Idle); replacement_blockers(..) = reason list; both derived, never separate

pub enum LeaseState { None, Acquiring{..}, Reserved{command_id, ready_cursor}, Verified, Released, Lost }
pub enum LeaseEvent { ActorRefusedNotIdle, ConnectionGranted, ReserveIdle(Ok|Refused|LostReply), BarrierReady(cursor), BarrierCancelled, SnapshotAfter{facts, cursor}, ConnectionDropped, WorkerCrash, Release }
pub enum LeaseEffect { SendReserveIdle|SendBeginCheckpoint|Sync|ReleaseCheckpoint|DropConnection }
pub fn lease_step(state, event, flavor: A|B, now_ms) -> (LeaseState, Vec<LeaseEffect>)
```
Production call sites: `workspace_lease.rs` (`acquire_for_replacement`, `reserve_connection_for_upgrade`, `verify_reserved_snapshot`, `acquire`, `verify`), actor Lease handler (`actor.rs:2158`), worker `ReserveIdle` (`requests.rs:870`) and `SuspendBusyReason` fallback (`requests.rs:1183`), daemon policy (`snapshot.rs:424`).

### 5.3 `mj-core/src/state/handback_machine.rs` (child finish settlement)

```rust
// Worker half (runs under the relay lock; replaces reportable_local_finish's inline conditions)
pub struct LocalTurnFacts { snapshot_summary: {idle, queued, active_prompt, hook_lease, wake_mail, goal_running, close_pending, review_open, capacity_retry_unsubmitted, retry_assessment, quota_recovery_unsubmitted, kimi_pending}, completion: {stop_reason, diagnostic?}, handback_for_turn: Option<..>, handback_tool, resumed_message_id, mailbox_wake_empty }
pub fn local_finish_decision(f: &LocalTurnFacts) -> LocalFinish { Report{source: Handback|LastMessage} | DeferToDaemon(Reason) }
pub fn record_local_handback(state: &HandbackJournal, req: Handback, review_open: bool) -> (HandbackJournal, LocalHandbackRecord, QuotaSideEffects)   // folds RecordLocalHandback + settle_handback_quota + QuotaRetry terminalization
pub fn peer_finish_step(state: PeerFinishState, outcome: PeerOutcome{Accepted(ord)|Refused|LostAck|Quiescing}) -> (PeerFinishState, Vec<PeerEffect>)  // RecordLocalFinish only after Accepted

// Daemon half (called from settle_child / reconcile_children / enqueue_*)
pub struct ChildFinishImage { relation: {handback_tool, orchestrator, kind, noticed_turn, reported_finish}, report: SubagentReport, last_turn: Option<TurnOutcome>, liveness: Liveness, in_flight: Vec<CommandId>, review: Open|Closed|Unknown, queued_handback: bool, orchestrator_active_children: bool, outbox: {plain_key_row?, correction_key_row?}, receipt: Option<LocalFinishReceipt>, parent: {state, accepted_ordinal?, ended_turn: bool} }
pub enum ChildEffect { Remind(cmd), HoldFollowUp(cmd, kind), RecordReminderFailed, MarkNoticed(ordinal), EnqueueReport{key, identity, accepted: Option<ordinal>}, Wait(reason), RetryPark, ParkAfterParentTurn, Park, Settled }
pub fn settle_child_step(img: &ChildFinishImage, now_ms: i64) -> Vec<ChildEffect>       // replaces the cascade at delegation.rs:975-1163 and ChildDisposition in api.rs:3108-3147
pub fn settlement_plan(img: &ChildFinishImage, identity: &FinishIdentity) -> SettlementPlan {Skip(Reason) | InsertAccepted{ord} | InsertPending{key: Plain|Correction}}   // the body of enqueue_subagent_reports_with_locally_reported
pub fn recover(durable: &DurableChildImage) -> Vec<ChildEffect>                          // what the next daemon owes each child: reminder, marker, enqueue, park retry
```
`report_state`, `has_handed_back`, `awaiting_prompt`, `failed_turn`, `subagent_status`/`finish_identity` already exist as pure functions and stay as inputs. Production call sites: `delegation.rs:975` (`settle_child`), `api.rs:3090` (`reconcile_children`), `api.rs:3464` (`remind_subagent_to_hand_back`), `api.rs:3706` (`park_waits_for_parent_turn`) and `3875` (`report_turn_ended`), `mj-store/src/database/delegation.rs:415`, worker `reporting.rs:313,444,476`, `subagents.rs:1966,2100`, `peer_client.rs:300`.

The model composes: (borrow + lease) with V1 `admit` and V4 `launch`/`recovery`; handback machine with the delivery machine (`OutboxRow`, `RowEvent`) so that settlement's accepted-row insert becomes a `RowEvent::Accepted`-equivalent through `delivery_machine` rather than raw SQL.

### 5.4 Environment for the Stateright model
Daemon crash between: (1) step 5/6 of registration; (2) `begin_worker_restart` and `advance_worker_restart`; (3) `adopt_native_session_id` and `save_lifecycle_session(Parked)`; (4) `mark_subagent_turn_noticed` and the settlement transaction; (5) outbox insert and delivery. Worker crash between peer acceptance and `record_local_finish`; worker crash with a barrier held. Handoff closing admission while remediation or a swap holds `activity`. Lost replies: `ReserveIdle`, `SubmitPeerMailbox` (`LostAck`), `ReleaseCheckpoint`. Concurrent: registration vs remediation, unpark vs remediation, Move/Suspend/Restart/Destroy vs park, parent turn end vs park gate, handback retry with a new request id, review open/close, quiesce. Retention windows as explicit bounded maps (32, `RELAY_RETRY_ID_RETENTION`).

---------------------------------------------------------------------------------------------------

## 6. Candidate properties (b)

**Safety**
- S1 Registration exclusion: no borrower enters the enumerated set of a running remediation after enumeration; no remediation edit starts while any borrower registration holds the gate.
- S2 Fence completeness: while remediation mutates the checkout, every active borrower and the parent are in `Leased(barrier)` or `Parked(foreground admission held)`; none has a running turn.
- S3 Lease exclusivity: at most one lease per session; a lease implies a held admission; a lease is never held by two operations.
- S4 Lease idleness: from a barrier-ready cursor until `finish_replacement`, no turn, tool call or background work started on the leased worker (cut not spoiled), unless the lease failed (`Lost`).
- S5 Lease is ephemeral: after any crash (daemon or connection), the barrier is cancelled and no durable state says a lease is held.
- S6 No worker stop without a recorded intent: `stop_worker` happens only after `begin_worker_restart` (V4) or the container commit (and parked-state write follows the stop; crash between has a recovery).
- S7 One idle verdict: `safe_to_replace_for`, `replacement_blockers`, worker `ReserveIdle` and actor pre-check agree for identical inputs (structural: single function with reasons).
- S8 Handback uniqueness: at most one handback text per (child, carried turn) is *used* as the report, across routes and restarts.
- S9 Settlement exactly once: for each (parent, child, finish identity) at most one outbox row (plain or correction, never both) and `reported_finish` covers an identity iff a row exists for it; the pair commits atomically.
- S10 Monotone marker: `reported_finish.completed_ordinal` never decreases; `noticed_turn` never decreases.
- S11 Parent hears once: the parent's journal delivers a given finish key at most once (modulo window), whether it arrived by peer or by outbox.
- S12 No park before told: a child is parked only if `reported_finish` covers its last completed ordinal (or the ending is `NotNews`), and, if processes are alive, only after the parent turn that received the report ended.
- S13 Local finish never reports a turn the daemon should judge: if `handback_tool` and no handback recorded, or any promoted work exists, or review open, no peer delivery.
- S14 Quota handback atomicity: after `RecordLocalHandback` for the assessed turn, no queued `QuotaRetry` for that turn remains and no timed recovery deadline remains.
- S15 Receipt implies acceptance: `LocalFinishReceipt` with `parent_accepted_ordinal` exists only if the parent accepted that key.
- S16 Slot accounting: live workers per owner never exceed the cap, including concurrent registrations and unparks (cap check and insert in one decision).

**Liveness** (terminal-state + no-cycle style used in the earlier plans)
- L1 Every finished plain child eventually has its finish told (marker + row) or is declared `NotNews`, assuming the daemon eventually runs reconcile and the parent is not permanently closing.
- L2 A handback `AwaitingHandback`/`AwaitingReview`/`Held` state eventually resolves (daemon crash does not strand it: recovery recomputes from durable image).
- L3 Remediation, upgrade and park leases are released on every exit path (drop on error, cancellation, handoff); no lease outlives its operation.
- L4 Every registration either commits with its first prompt or leaves nothing; a committed `Provisioning` child eventually starts or becomes `Error` and frees its slot.
- L5 A park that returned `Busy`/`RetryPark` is retried and ends (backoff or a state change), or the child is superseded by a newer turn.

---------------------------------------------------------------------------------------------------

## 7. Mutant seeds (past fixes that are protocol mistakes in this slice)
(fixing commit in brackets; "needs verify" = from the log subject only)
1. Remediation checks published verdicts instead of holding the worker barrier; prompt starts during git flag clearing [b398b2d6a].
2. Remediation does not fence borrowers; borrower prompt races worktree relocation [ca6fa2a7f].
3. Borrower registers after enumeration (no write/read gate) [3cd915963].
4. Borrower leases acquired serially so handoff admission is held for the sum of timeouts [3cd915963] (timing; maybe a resource-bound property only).
5. `ReserveIdle` refuses saved goal; idle goal counted as work in flight [8043956a3].
6. Confirm an accepted legacy barrier with its own command shape [70fd2d39c].
7. Handback and Move quota continuation: queued `QuotaRetry` left after handback; stale deadline [698dc8d81, 76a100a9f, 2985bdd6b].
8. Local finish receipt without parent acceptance ordinal wedges or bypasses the park gate [af2aa9f25].
9. Unanswered message report deduplicated against the plain local key [af2aa9f25].
10. Local finish admission not held through delivery and receipt; quiescing worker exits after accepting [918e65366, 43fbdb9be].
11. Parked child unparked during remediation (not a separate commit; the foreground admission on parked borrowers is the guard); keep as a mutant "drop the parked-borrower admission".
12. Settlement writes marker and row in separate transactions (hypothetical, mirrors the "finished_report_outbox_and_marker_commit_or_roll_back_together" store test).
13. `mark_subagent_turn_noticed` read outside the writer (hypothetical, pins the serialization).
14. Park uses observed idle after reservation without the `reserved_snapshot` re-check (hypothetical).

---------------------------------------------------------------------------------------------------

## 8. Open questions (c)

1. **Scope of the lease model.** Treat the worker's barrier/ReserveIdle protocol as an abstract oracle (idle ∈ {yes,no} at reservation time, then `Spoiled` events), or pull the worker's relay barrier states into this model? The relay plan (`model-checked-relay-and-mailbox.md`) models dispatch; does it expose barrier accept/ready/cancel? (Likely yes for R1; not verified.)
2. **File upload fencing.** `write_workspace_file` leases only its own session. Is the shared-checkout race with siblings real in production, and should the borrowing model include it as a known defect to fix (`#` issue) or as accepted?
3. **Two lease flavors (A vs B).** Should B (`acquire`) move to `ReserveIdle` semantics (worker-atomic idle) so there is one predicate? The queued-prompt tolerance in `verify()` vs refusal in `verify_reserved_snapshot` is deliberate-looking but undocumented.
4. **Wall clock in `is_quiet`.** `safe_to_replace_for` reads `epoch_millis()` through `quiet_at`. The pure boundary needs `now_ms` threaded through; many callers (actor, worker, daemon policy). Acceptable churn?
5. **Remediation handoff bound.** Remediation holds `activity_unless_draining` for up to 30 s lease + 60 s probe + release. AGENTS.md wants seconds and "safe to stop" work not to hold admission. Does remediation qualify as restartable (git flag changes are idempotent?) and so should not hold admission, or is the 60 s ForceDestroy-style bound intended?
6. **Registration refused vs waited.** Both gate sides are `try_*` and refuse. Intentional ("never leave the user stuck" vs refusal text)? A model property "registration eventually succeeds when no remediation runs" holds either way; "no spurious refusal" does not.
7. **Handback route divergence** (3.2 item 1): is a second handback for a turn after a daemon-route handback (new request id, review now closed) reachable? Needs either a test or a model scenario. If reachable, who should be the single owner (worker journal or SQLite)?
8. **Outbox accepted-row insert** (`delegation.rs:519`) bypasses `delivery_machine`. Should the model drive it through `RowEvent::Accepted` (change production) or treat the settlement as a trusted atomic write (record in plan)?
9. **LostAck of the peer submit.** `spawn_local_finish` never resubmits; the daemon later enqueues the same plain key. Is this exactly-once by the parent's key dedup (retention window `RELAY_RETRY_ID_RETENTION`) or can the parent deliver twice after the key ages out? Needs the mailbox model's retention semantics.
10. **Parked-then-resumed Stopped borrower during remediation** (1.4): Resume path and the registration gate. Confirm by reading `resume` and lifecycle admission whether a Stopped borrower can become active mid-remediation (I found no gate use).
11. **Overlap with the other slice (park/unpark/close/startup rejection).** Boundary items I noted but did not map: park decision after `Told` (`park_subagent_worker`), `stop_borrowed_workers`, `harvest_parked_login`, unpark's slot admission, `fail_subagent_start_worker`, `LifecycleKind::Park` mapping in V1 (`lifecycle.rs:110`). Suggest the plan assign `settle_child_step` (reminder/hold/notice/enqueue) to this slice and `Park`/`Unpark` outcome states to that one, joined at `ChildEffect::Park`.
12. **Quiescence guard in `spawn_local_finish`** silently skips local delivery. Is the daemon's `reconcile` guaranteed to run afterward for a quiescing worker (suspend/close), or can the finish be dropped when the parent is also closing (`parent_closing -> NotNews`)? (Likely benign: closing parent gets the stopped-children notice, but verify.)
